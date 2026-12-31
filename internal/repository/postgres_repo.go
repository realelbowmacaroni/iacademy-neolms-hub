package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/model"
	sqlmigrations "github.com/realelbowmacaroni/iacademy-neolms-hub/sql"
)

// PostgresRepo implements persistent PostgreSQL 16 storage for scraped LMS
// entities, notion_sync_map, and scrape_runs using pgxpool.
type PostgresRepo struct {
	pool *pgxpool.Pool
}

// Compile-time checks that PostgresRepo satisfies repository interfaces.
var (
	_ SyncStore           = (*PostgresRepo)(nil)
	_ QueryStore          = (*PostgresRepo)(nil)
	_ NotionSyncStore     = (*PostgresRepo)(nil)
	_ DocumentUploadStore = (*PostgresRepo)(nil)
)

// NewPostgresRepo connects to PostgreSQL via pgxpool and verifies connectivity.
func NewPostgresRepo(ctx context.Context, databaseURL string) (*PostgresRepo, error) {
	dsn := strings.TrimSpace(databaseURL)
	if dsn == "" {
		return nil, errors.New("DATABASE_URL must not be empty")
	}

	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return nil, fmt.Errorf("create pgx pool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping postgres: %w", err)
	}
	return &PostgresRepo{pool: pool}, nil
}

// Close releases the underlying pgxpool connections.
func (r *PostgresRepo) Close() {
	if r != nil && r.pool != nil {
		r.pool.Close()
	}
}

// Ping verifies PostgreSQL connectivity using the underlying pgxpool.
func (r *PostgresRepo) Ping(ctx context.Context) error {
	if r == nil || r.pool == nil {
		return errors.New("postgres pool not initialized")
	}
	return r.pool.Ping(ctx)
}

// ListEmbeddedMigrations returns sorted SQL migration filenames from sql/migrations/.
func ListEmbeddedMigrations() ([]string, error) {
	entries, err := fs.ReadDir(sqlmigrations.MigrationsFS, "migrations")
	if err != nil {
		return nil, fmt.Errorf("read embedded migrations: %w", err)
	}
	var names []string
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".sql") {
			continue
		}
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	return names, nil
}

// Migrate applies all pending embedded SQL migrations in lexicographical order,
// recording each applied file in schema_migrations inside a transaction.
func (r *PostgresRepo) Migrate(ctx context.Context) error {
	if _, err := r.pool.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			filename   TEXT PRIMARY KEY,
			applied_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)
	`); err != nil {
		return fmt.Errorf("ensure schema_migrations table: %w", err)
	}

	files, err := ListEmbeddedMigrations()
	if err != nil {
		return err
	}

	for _, name := range files {
		var already bool
		if err := r.pool.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE filename = $1)`,
			name,
		).Scan(&already); err != nil {
			return fmt.Errorf("check migration %s: %w", name, err)
		}
		if already {
			continue
		}

		sqlBytes, err := fs.ReadFile(sqlmigrations.MigrationsFS, path.Join("migrations", name))
		if err != nil {
			return fmt.Errorf("read migration %s: %w", name, err)
		}

		tx, err := r.pool.Begin(ctx)
		if err != nil {
			return fmt.Errorf("begin migration tx %s: %w", name, err)
		}
		if _, err := tx.Exec(ctx, string(sqlBytes)); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("exec migration %s: %w", name, err)
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO schema_migrations (filename) VALUES ($1)`,
			name,
		); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("record migration %s: %w", name, err)
		}
		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("commit migration %s: %w", name, err)
		}
	}
	return nil
}

// LoadEntityHashes loads all stored (entity_type, entity_id) -> content_hash pairs
// across courses, lessons, lesson_sections, and assessments in one query.
func (r *PostgresRepo) LoadEntityHashes(ctx context.Context) (map[model.EntityKey]string, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT 'course'     AS entity_type, id, content_hash FROM courses
		UNION ALL
		SELECT 'lesson'     AS entity_type, id, content_hash FROM lessons
		UNION ALL
		SELECT 'section'    AS entity_type, id, content_hash FROM lesson_sections
		UNION ALL
		SELECT 'assessment' AS entity_type, id, content_hash FROM assessments
	`)
	if err != nil {
		return nil, fmt.Errorf("load entity hashes: %w", err)
	}
	defer rows.Close()

	hashes := make(map[model.EntityKey]string)
	for rows.Next() {
		var entityType, id, hash string
		if err := rows.Scan(&entityType, &id, &hash); err != nil {
			return nil, fmt.Errorf("scan entity hash: %w", err)
		}
		hashes[model.EntityKey{Type: model.EntityType(entityType), ID: id}] = hash
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate entity hashes: %w", err)
	}
	return hashes, nil
}

// SaveSnapshot atomically upserts all entities in snap inside a single database
// transaction, preserving original first_seen_at timestamps and any existing
// notion_file_upload_id values on documents.
func (r *PostgresRepo) SaveSnapshot(ctx context.Context, snap model.Snapshot) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin save snapshot tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	now := snap.ScrapedAt
	if now.IsZero() {
		now = time.Now().UTC()
	}

	for _, c := range snap.Courses {
		firstSeen := nonZeroTime(c.FirstSeenAt, now)
		lastScraped := nonZeroTime(c.LastScrapedAt, now)
		if _, err := tx.Exec(ctx, `
			INSERT INTO courses (
				id, raw_title, code, term, schedule, url, is_active,
				content_hash, raw_json, first_seen_at, last_scraped_at
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)
			ON CONFLICT (id) DO UPDATE SET
				raw_title       = EXCLUDED.raw_title,
				code            = EXCLUDED.code,
				term            = EXCLUDED.term,
				schedule        = EXCLUDED.schedule,
				url             = EXCLUDED.url,
				is_active       = EXCLUDED.is_active,
				content_hash    = EXCLUDED.content_hash,
				raw_json        = COALESCE(EXCLUDED.raw_json, courses.raw_json),
				last_scraped_at = EXCLUDED.last_scraped_at
		`,
			c.ID, c.RawTitle, c.Code, c.Term, c.Schedule, c.URL, c.IsActive,
			c.ContentHash, nullableJSON(c.RawJSON), firstSeen, lastScraped,
		); err != nil {
			return fmt.Errorf("upsert course %s: %w", c.ID, err)
		}
	}

	for _, l := range snap.Lessons {
		firstSeen := nonZeroTime(l.FirstSeenAt, now)
		lastScraped := nonZeroTime(l.LastScrapedAt, now)
		if _, err := tx.Exec(ctx, `
			INSERT INTO lessons (
				id, course_id, title, position, date_label, section_count, url,
				content_hash, raw_json, first_seen_at, last_scraped_at
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)
			ON CONFLICT (id) DO UPDATE SET
				course_id       = EXCLUDED.course_id,
				title           = EXCLUDED.title,
				position        = EXCLUDED.position,
				date_label      = EXCLUDED.date_label,
				section_count   = EXCLUDED.section_count,
				url             = EXCLUDED.url,
				content_hash    = EXCLUDED.content_hash,
				raw_json        = COALESCE(EXCLUDED.raw_json, lessons.raw_json),
				last_scraped_at = EXCLUDED.last_scraped_at
		`,
			l.ID, l.CourseID, l.Title, l.Position, l.DateLabel, l.SectionCount, l.URL,
			l.ContentHash, nullableJSON(l.RawJSON), firstSeen, lastScraped,
		); err != nil {
			return fmt.Errorf("upsert lesson %s: %w", l.ID, err)
		}
	}

	for _, s := range snap.Sections {
		firstSeen := nonZeroTime(s.FirstSeenAt, now)
		lastScraped := nonZeroTime(s.LastScrapedAt, now)
		linksJSON, err := json.Marshal(nonNilLinks(s.Links))
		if err != nil {
			return fmt.Errorf("marshal links for section %s: %w", s.ID, err)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO lesson_sections (
				id, lesson_id, title, position, url, content_kind,
				linked_assessment_id, body_markdown, links_json,
				cover_image_url, cover_image_storage_key,
				content_hash, raw_json, first_seen_at, last_scraped_at
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15)
			ON CONFLICT (id) DO UPDATE SET
				lesson_id               = EXCLUDED.lesson_id,
				title                   = EXCLUDED.title,
				position                = EXCLUDED.position,
				url                     = EXCLUDED.url,
				content_kind            = EXCLUDED.content_kind,
				linked_assessment_id    = EXCLUDED.linked_assessment_id,
				body_markdown           = EXCLUDED.body_markdown,
				links_json              = EXCLUDED.links_json,
				cover_image_url         = EXCLUDED.cover_image_url,
				cover_image_storage_key = EXCLUDED.cover_image_storage_key,
				content_hash            = EXCLUDED.content_hash,
				raw_json                = COALESCE(EXCLUDED.raw_json, lesson_sections.raw_json),
				last_scraped_at         = EXCLUDED.last_scraped_at
		`,
			s.ID, s.LessonID, s.Title, s.Position, s.URL, string(s.ContentKind),
			s.LinkedAssessmentID, s.BodyMarkdown, linksJSON,
			s.CoverImageURL, s.CoverImageStorageKey,
			s.ContentHash, nullableJSON(s.RawJSON), firstSeen, lastScraped,
		); err != nil {
			return fmt.Errorf("upsert lesson_section %s: %w", s.ID, err)
		}
	}

	for _, d := range snap.Documents {
		discovered := nonZeroTime(d.DiscoveredAt, now)
		if _, err := tx.Exec(ctx, `
			INSERT INTO lesson_documents (
				id, section_id, neo_file_id, filename, source, source_url,
				page_count, storage_key, size_bytes, sha256,
				notion_file_upload_id, discovered_at
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)
			ON CONFLICT (id) DO UPDATE SET
				section_id            = EXCLUDED.section_id,
				neo_file_id           = EXCLUDED.neo_file_id,
				filename              = EXCLUDED.filename,
				source                = EXCLUDED.source,
				source_url            = EXCLUDED.source_url,
				page_count            = COALESCE(EXCLUDED.page_count, lesson_documents.page_count),
				storage_key           = CASE WHEN EXCLUDED.storage_key <> '' THEN EXCLUDED.storage_key ELSE lesson_documents.storage_key END,
				size_bytes            = CASE WHEN EXCLUDED.size_bytes > 0 THEN EXCLUDED.size_bytes ELSE lesson_documents.size_bytes END,
				sha256                = CASE WHEN EXCLUDED.sha256 <> '' THEN EXCLUDED.sha256 ELSE lesson_documents.sha256 END,
				notion_file_upload_id = CASE WHEN EXCLUDED.notion_file_upload_id <> '' THEN EXCLUDED.notion_file_upload_id ELSE lesson_documents.notion_file_upload_id END
		`,
			d.ID, d.SectionID, d.NEOFileID, d.Filename, string(d.Source), d.SourceURL,
			d.PageCount, d.StorageKey, d.SizeBytes, d.SHA256,
			d.NotionFileUploadID, discovered,
		); err != nil {
			return fmt.Errorf("upsert lesson_document %s: %w", d.ID, err)
		}
	}

	for _, a := range snap.Assessments {
		firstSeen := nonZeroTime(a.FirstSeenAt, now)
		lastScraped := nonZeroTime(a.LastScrapedAt, now)
		if _, err := tx.Exec(ctx, `
			INSERT INTO assessments (
				id, course_id, lesson_id, kind, category, title,
				description_markdown, url, opens_at, opens_raw,
				due_at, due_raw, due_has_time, timer_minutes,
				submission_status, submitted_raw,
				content_hash, raw_json, first_seen_at, last_scraped_at
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20)
			ON CONFLICT (id) DO UPDATE SET
				course_id            = EXCLUDED.course_id,
				lesson_id            = EXCLUDED.lesson_id,
				kind                 = EXCLUDED.kind,
				category             = EXCLUDED.category,
				title                = EXCLUDED.title,
				description_markdown = EXCLUDED.description_markdown,
				url                  = EXCLUDED.url,
				opens_at             = EXCLUDED.opens_at,
				opens_raw            = EXCLUDED.opens_raw,
				due_at               = EXCLUDED.due_at,
				due_raw              = EXCLUDED.due_raw,
				due_has_time         = EXCLUDED.due_has_time,
				timer_minutes        = EXCLUDED.timer_minutes,
				submission_status    = EXCLUDED.submission_status,
				submitted_raw        = EXCLUDED.submitted_raw,
				content_hash         = EXCLUDED.content_hash,
				raw_json             = COALESCE(EXCLUDED.raw_json, assessments.raw_json),
				last_scraped_at      = EXCLUDED.last_scraped_at
		`,
			a.ID, a.CourseID, a.LessonID, string(a.Kind), a.Category, a.Title,
			a.DescriptionMarkdown, a.URL, a.OpensAt, a.OpensRaw,
			a.DueAt, a.DueRaw, a.DueHasTime, a.TimerMinutes,
			string(a.SubmissionStatus), a.SubmittedRaw,
			a.ContentHash, nullableJSON(a.RawJSON), firstSeen, lastScraped,
		); err != nil {
			return fmt.Errorf("upsert assessment %s: %w", a.ID, err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit save snapshot tx: %w", err)
	}
	return nil
}

// StartScrapeRun inserts a new running entry in scrape_runs and returns its ID.
func (r *PostgresRepo) StartScrapeRun(ctx context.Context, trigger model.ScrapeTrigger, startedAt time.Time) (int64, error) {
	if trigger == "" {
		trigger = model.ScrapeTriggerManual
	}
	var id int64
	if err := r.pool.QueryRow(ctx, `
		INSERT INTO scrape_runs (trigger, started_at, status)
		VALUES ($1, $2, $3)
		RETURNING id
	`, string(trigger), nonZeroTime(startedAt, time.Now().UTC()), string(model.ScrapeRunStatusRunning)).Scan(&id); err != nil {
		return 0, fmt.Errorf("insert scrape_run: %w", err)
	}
	return id, nil
}

// FinishScrapeRun updates an existing scrape_runs row with final status, summary_json, and error_text.
func (r *PostgresRepo) FinishScrapeRun(
	ctx context.Context,
	id int64,
	status model.ScrapeRunStatus,
	finishedAt time.Time,
	summary model.DiffSummary,
	errText string,
) error {
	summaryBytes, err := json.Marshal(summary)
	if err != nil {
		return fmt.Errorf("marshal scrape_run summary: %w", err)
	}
	if _, err := r.pool.Exec(ctx, `
		UPDATE scrape_runs
		SET finished_at  = $2,
		    status       = $3,
		    summary_json = $4,
		    error_text   = $5
		WHERE id = $1
	`, id, nonZeroTime(finishedAt, time.Now().UTC()), string(status), summaryBytes, errText); err != nil {
		return fmt.Errorf("finish scrape_run %d: %w", id, err)
	}
	return nil
}

// LatestScrapeRun returns the most recent scrape_runs entry, or nil if none exist.
func (r *PostgresRepo) LatestScrapeRun(ctx context.Context) (*model.ScrapeRun, error) {
	var run model.ScrapeRun
	var trigger, status string
	var summaryBytes []byte
	err := r.pool.QueryRow(ctx, `
		SELECT id, trigger, started_at, finished_at, status, summary_json, error_text
		FROM scrape_runs
		ORDER BY started_at DESC, id DESC
		LIMIT 1
	`).Scan(&run.ID, &trigger, &run.StartedAt, &run.FinishedAt, &status, &summaryBytes, &run.ErrorText)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("query latest scrape_run: %w", err)
	}
	run.Trigger = model.ScrapeTrigger(trigger)
	run.Status = model.ScrapeRunStatus(status)
	if len(summaryBytes) > 0 {
		run.SummaryJSON = json.RawMessage(summaryBytes)
	}
	return &run, nil
}

// ListScrapeRuns returns the most recent scrape_runs entries ordered newest-first.
func (r *PostgresRepo) ListScrapeRuns(ctx context.Context, limit int) ([]model.ScrapeRun, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := r.pool.Query(ctx, `
		SELECT id, trigger, started_at, finished_at, status, summary_json, error_text
		FROM scrape_runs
		ORDER BY started_at DESC, id DESC
		LIMIT $1
	`, limit)
	if err != nil {
		return nil, fmt.Errorf("list scrape_runs: %w", err)
	}
	defer rows.Close()

	var out []model.ScrapeRun
	for rows.Next() {
		var run model.ScrapeRun
		var trigger, status string
		var summaryBytes []byte
		if err := rows.Scan(&run.ID, &trigger, &run.StartedAt, &run.FinishedAt, &status, &summaryBytes, &run.ErrorText); err != nil {
			return nil, fmt.Errorf("scan scrape_run: %w", err)
		}
		run.Trigger = model.ScrapeTrigger(trigger)
		run.Status = model.ScrapeRunStatus(status)
		if len(summaryBytes) > 0 {
			run.SummaryJSON = json.RawMessage(summaryBytes)
		}
		out = append(out, run)
	}
	return out, rows.Err()
}

// UpsertNotionSyncMapping inserts or updates a mapping in notion_sync_map.
func (r *PostgresRepo) UpsertNotionSyncMapping(ctx context.Context, m model.NotionSyncMapping) error {
	status := m.SyncStatus
	if status == "" {
		status = model.NotionSyncStatusSynced
	}
	if _, err := r.pool.Exec(ctx, `
		INSERT INTO notion_sync_map (
			entity_type, entity_id, notion_page_id, notion_database_id,
			last_synced_hash, last_synced_at, sync_status, last_error
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
		ON CONFLICT (entity_type, entity_id) DO UPDATE SET
			notion_page_id     = EXCLUDED.notion_page_id,
			notion_database_id = EXCLUDED.notion_database_id,
			last_synced_hash   = EXCLUDED.last_synced_hash,
			last_synced_at     = EXCLUDED.last_synced_at,
			sync_status        = EXCLUDED.sync_status,
			last_error         = EXCLUDED.last_error
	`,
		string(m.EntityType), m.EntityID, m.NotionPageID, m.NotionDatabaseID,
		m.LastSyncedHash, nonZeroTime(m.LastSyncedAt, time.Now().UTC()), string(status), m.LastError,
	); err != nil {
		return fmt.Errorf("upsert notion_sync_map (%s, %s): %w", m.EntityType, m.EntityID, err)
	}
	return nil
}

// GetNotionSyncMapping fetches one mapping from notion_sync_map, returning nil if absent.
func (r *PostgresRepo) GetNotionSyncMapping(ctx context.Context, entityType model.EntityType, entityID string) (*model.NotionSyncMapping, error) {
	var m model.NotionSyncMapping
	var eType, status string
	err := r.pool.QueryRow(ctx, `
		SELECT entity_type, entity_id, notion_page_id, notion_database_id,
		       last_synced_hash, last_synced_at, sync_status, last_error
		FROM notion_sync_map
		WHERE entity_type = $1 AND entity_id = $2
	`, string(entityType), entityID).Scan(
		&eType, &m.EntityID, &m.NotionPageID, &m.NotionDatabaseID,
		&m.LastSyncedHash, &m.LastSyncedAt, &status, &m.LastError,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("get notion_sync_map (%s, %s): %w", entityType, entityID, err)
	}
	m.EntityType = model.EntityType(eType)
	m.SyncStatus = model.NotionSyncStatus(status)
	return &m, nil
}

// ListNotionSyncMappings lists mappings in notion_sync_map (all types if entityType is empty).
func (r *PostgresRepo) ListNotionSyncMappings(ctx context.Context, entityType model.EntityType) ([]model.NotionSyncMapping, error) {
	var (
		rows pgx.Rows
		err  error
	)
	if entityType == "" {
		rows, err = r.pool.Query(ctx, `
			SELECT entity_type, entity_id, notion_page_id, notion_database_id,
			       last_synced_hash, last_synced_at, sync_status, last_error
			FROM notion_sync_map
			ORDER BY entity_type, entity_id
		`)
	} else {
		rows, err = r.pool.Query(ctx, `
			SELECT entity_type, entity_id, notion_page_id, notion_database_id,
			       last_synced_hash, last_synced_at, sync_status, last_error
			FROM notion_sync_map
			WHERE entity_type = $1
			ORDER BY entity_id
		`, string(entityType))
	}
	if err != nil {
		return nil, fmt.Errorf("list notion_sync_map: %w", err)
	}
	defer rows.Close()

	var out []model.NotionSyncMapping
	for rows.Next() {
		var m model.NotionSyncMapping
		var eType, status string
		if err := rows.Scan(
			&eType, &m.EntityID, &m.NotionPageID, &m.NotionDatabaseID,
			&m.LastSyncedHash, &m.LastSyncedAt, &status, &m.LastError,
		); err != nil {
			return nil, fmt.Errorf("scan notion_sync_map: %w", err)
		}
		m.EntityType = model.EntityType(eType)
		m.SyncStatus = model.NotionSyncStatus(status)
		out = append(out, m)
	}
	return out, rows.Err()
}

// ListCourses returns cached courses ordered by active status then raw_title.
func (r *PostgresRepo) ListCourses(ctx context.Context, activeOnly bool) ([]model.Course, error) {
	query := `
		SELECT id, raw_title, code, term, schedule, url, is_active,
		       content_hash, raw_json, first_seen_at, last_scraped_at
		FROM courses
	`
	if activeOnly {
		query += ` WHERE is_active = TRUE`
	}
	query += ` ORDER BY is_active DESC, raw_title ASC`

	rows, err := r.pool.Query(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("list courses: %w", err)
	}
	defer rows.Close()

	return scanCourses(rows)
}

// GetCourse fetches a single cached course by ID, returning ErrNotFound if absent.
func (r *PostgresRepo) GetCourse(ctx context.Context, courseID string) (*model.Course, error) {
	var c model.Course
	var rawBytes []byte
	err := r.pool.QueryRow(ctx, `
		SELECT id, raw_title, code, term, schedule, url, is_active,
		       content_hash, raw_json, first_seen_at, last_scraped_at
		FROM courses
		WHERE id = $1
	`, courseID).Scan(
		&c.ID, &c.RawTitle, &c.Code, &c.Term, &c.Schedule, &c.URL, &c.IsActive,
		&c.ContentHash, &rawBytes, &c.FirstSeenAt, &c.LastScrapedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("course %q: %w", courseID, ErrNotFound)
		}
		return nil, fmt.Errorf("get course %s: %w", courseID, err)
	}
	if len(rawBytes) > 0 {
		c.RawJSON = json.RawMessage(rawBytes)
	}
	return &c, nil
}

func scanCourses(rows pgx.Rows) ([]model.Course, error) {
	var out []model.Course
	for rows.Next() {
		var c model.Course
		var rawBytes []byte
		if err := rows.Scan(
			&c.ID, &c.RawTitle, &c.Code, &c.Term, &c.Schedule, &c.URL, &c.IsActive,
			&c.ContentHash, &rawBytes, &c.FirstSeenAt, &c.LastScrapedAt,
		); err != nil {
			return nil, fmt.Errorf("scan course: %w", err)
		}
		if len(rawBytes) > 0 {
			c.RawJSON = json.RawMessage(rawBytes)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ListLessonsByCourse returns cached lessons for a course ordered by position.
func (r *PostgresRepo) ListLessonsByCourse(ctx context.Context, courseID string) ([]model.Lesson, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT id, course_id, title, position, date_label, section_count, url,
		       content_hash, raw_json, first_seen_at, last_scraped_at
		FROM lessons
		WHERE course_id = $1
		ORDER BY position ASC, id ASC
	`, courseID)
	if err != nil {
		return nil, fmt.Errorf("list lessons for course %s: %w", courseID, err)
	}
	defer rows.Close()

	return scanLessons(rows)
}

// GetLesson fetches a single cached lesson by ID, returning ErrNotFound if absent.
func (r *PostgresRepo) GetLesson(ctx context.Context, lessonID string) (*model.Lesson, error) {
	var l model.Lesson
	var rawBytes []byte
	err := r.pool.QueryRow(ctx, `
		SELECT id, course_id, title, position, date_label, section_count, url,
		       content_hash, raw_json, first_seen_at, last_scraped_at
		FROM lessons
		WHERE id = $1
	`, lessonID).Scan(
		&l.ID, &l.CourseID, &l.Title, &l.Position, &l.DateLabel, &l.SectionCount, &l.URL,
		&l.ContentHash, &rawBytes, &l.FirstSeenAt, &l.LastScrapedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("lesson %q: %w", lessonID, ErrNotFound)
		}
		return nil, fmt.Errorf("get lesson %s: %w", lessonID, err)
	}
	if len(rawBytes) > 0 {
		l.RawJSON = json.RawMessage(rawBytes)
	}
	return &l, nil
}

func scanLessons(rows pgx.Rows) ([]model.Lesson, error) {
	var out []model.Lesson
	for rows.Next() {
		var l model.Lesson
		var rawBytes []byte
		if err := rows.Scan(
			&l.ID, &l.CourseID, &l.Title, &l.Position, &l.DateLabel, &l.SectionCount, &l.URL,
			&l.ContentHash, &rawBytes, &l.FirstSeenAt, &l.LastScrapedAt,
		); err != nil {
			return nil, fmt.Errorf("scan lesson: %w", err)
		}
		if len(rawBytes) > 0 {
			l.RawJSON = json.RawMessage(rawBytes)
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// ListSectionsByLesson returns cached sections for a lesson ordered by position.
func (r *PostgresRepo) ListSectionsByLesson(ctx context.Context, lessonID string) ([]model.LessonSection, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT id, lesson_id, title, position, url, content_kind,
		       linked_assessment_id, body_markdown, links_json,
		       cover_image_url, cover_image_storage_key,
		       content_hash, raw_json, first_seen_at, last_scraped_at
		FROM lesson_sections
		WHERE lesson_id = $1
		ORDER BY position ASC, id ASC
	`, lessonID)
	if err != nil {
		return nil, fmt.Errorf("list sections for lesson %s: %w", lessonID, err)
	}
	defer rows.Close()

	return scanSections(rows)
}

// GetSection fetches a single cached lesson section by ID, returning ErrNotFound if absent.
func (r *PostgresRepo) GetSection(ctx context.Context, sectionID string) (*model.LessonSection, error) {
	var s model.LessonSection
	var kind string
	var linksBytes, rawBytes []byte
	err := r.pool.QueryRow(ctx, `
		SELECT id, lesson_id, title, position, url, content_kind,
		       linked_assessment_id, body_markdown, links_json,
		       cover_image_url, cover_image_storage_key,
		       content_hash, raw_json, first_seen_at, last_scraped_at
		FROM lesson_sections
		WHERE id = $1
	`, sectionID).Scan(
		&s.ID, &s.LessonID, &s.Title, &s.Position, &s.URL, &kind,
		&s.LinkedAssessmentID, &s.BodyMarkdown, &linksBytes,
		&s.CoverImageURL, &s.CoverImageStorageKey,
		&s.ContentHash, &rawBytes, &s.FirstSeenAt, &s.LastScrapedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("section %q: %w", sectionID, ErrNotFound)
		}
		return nil, fmt.Errorf("get section %s: %w", sectionID, err)
	}
	s.ContentKind = model.ContentKind(kind)
	if len(linksBytes) > 0 {
		_ = json.Unmarshal(linksBytes, &s.Links)
	}
	if len(rawBytes) > 0 {
		s.RawJSON = json.RawMessage(rawBytes)
	}
	return &s, nil
}

func scanSections(rows pgx.Rows) ([]model.LessonSection, error) {
	var out []model.LessonSection
	for rows.Next() {
		var s model.LessonSection
		var kind string
		var linksBytes, rawBytes []byte
		if err := rows.Scan(
			&s.ID, &s.LessonID, &s.Title, &s.Position, &s.URL, &kind,
			&s.LinkedAssessmentID, &s.BodyMarkdown, &linksBytes,
			&s.CoverImageURL, &s.CoverImageStorageKey,
			&s.ContentHash, &rawBytes, &s.FirstSeenAt, &s.LastScrapedAt,
		); err != nil {
			return nil, fmt.Errorf("scan lesson_section: %w", err)
		}
		s.ContentKind = model.ContentKind(kind)
		if len(linksBytes) > 0 {
			_ = json.Unmarshal(linksBytes, &s.Links)
		}
		if len(rawBytes) > 0 {
			s.RawJSON = json.RawMessage(rawBytes)
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// ListDocumentsBySection returns cached documents for a lesson section.
func (r *PostgresRepo) ListDocumentsBySection(ctx context.Context, sectionID string) ([]model.LessonDocument, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT id, section_id, neo_file_id, filename, source, source_url,
		       page_count, storage_key, size_bytes, sha256,
		       notion_file_upload_id, discovered_at
		FROM lesson_documents
		WHERE section_id = $1
		ORDER BY discovered_at ASC, id ASC
	`, sectionID)
	if err != nil {
		return nil, fmt.Errorf("list documents for section %s: %w", sectionID, err)
	}
	defer rows.Close()

	return scanDocuments(rows)
}

// GetDocument fetches a single cached lesson document by ID, returning ErrNotFound if absent.
func (r *PostgresRepo) GetDocument(ctx context.Context, documentID string) (*model.LessonDocument, error) {
	var d model.LessonDocument
	var src string
	err := r.pool.QueryRow(ctx, `
		SELECT id, section_id, neo_file_id, filename, source, source_url,
		       page_count, storage_key, size_bytes, sha256,
		       notion_file_upload_id, discovered_at
		FROM lesson_documents
		WHERE id = $1
	`, documentID).Scan(
		&d.ID, &d.SectionID, &d.NEOFileID, &d.Filename, &src, &d.SourceURL,
		&d.PageCount, &d.StorageKey, &d.SizeBytes, &d.SHA256,
		&d.NotionFileUploadID, &d.DiscoveredAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("document %q: %w", documentID, ErrNotFound)
		}
		return nil, fmt.Errorf("get document %s: %w", documentID, err)
	}
	d.Source = model.DocumentSource(src)
	return &d, nil
}

func scanDocuments(rows pgx.Rows) ([]model.LessonDocument, error) {
	var out []model.LessonDocument
	for rows.Next() {
		var d model.LessonDocument
		var src string
		if err := rows.Scan(
			&d.ID, &d.SectionID, &d.NEOFileID, &d.Filename, &src, &d.SourceURL,
			&d.PageCount, &d.StorageKey, &d.SizeBytes, &d.SHA256,
			&d.NotionFileUploadID, &d.DiscoveredAt,
		); err != nil {
			return nil, fmt.Errorf("scan lesson_document: %w", err)
		}
		d.Source = model.DocumentSource(src)
		out = append(out, d)
	}
	return out, rows.Err()
}

// SetDocumentNotionFileUploadID persists the Notion File Upload ID on a lesson_documents row.
func (r *PostgresRepo) SetDocumentNotionFileUploadID(ctx context.Context, documentID, uploadID string) error {
	if strings.TrimSpace(documentID) == "" {
		return errors.New("documentID must not be empty")
	}
	if _, err := r.pool.Exec(ctx, `
		UPDATE lesson_documents
		SET notion_file_upload_id = $2
		WHERE id = $1
	`, documentID, uploadID); err != nil {
		return fmt.Errorf("set notion_file_upload_id for document %s: %w", documentID, err)
	}
	return nil
}

// GetDocumentNotionFileUploadID returns the persisted Notion File Upload ID for
// a lesson_documents row, or ("", nil) if the document is not found or has no upload ID.
func (r *PostgresRepo) GetDocumentNotionFileUploadID(ctx context.Context, documentID string) (string, error) {
	if strings.TrimSpace(documentID) == "" {
		return "", nil
	}
	var uploadID string
	err := r.pool.QueryRow(ctx, `
		SELECT notion_file_upload_id
		FROM lesson_documents
		WHERE id = $1
	`, documentID).Scan(&uploadID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", nil
		}
		return "", fmt.Errorf("get notion_file_upload_id for document %s: %w", documentID, err)
	}
	return uploadID, nil
}

// ListAssessmentsByCourse returns cached assessments for a course ordered by due_at.
func (r *PostgresRepo) ListAssessmentsByCourse(ctx context.Context, courseID string) ([]model.Assessment, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT id, course_id, lesson_id, kind, category, title,
		       description_markdown, url, opens_at, opens_raw,
		       due_at, due_raw, due_has_time, timer_minutes,
		       submission_status, submitted_raw,
		       content_hash, raw_json, first_seen_at, last_scraped_at
		FROM assessments
		WHERE course_id = $1
		ORDER BY due_at ASC NULLS LAST, id ASC
	`, courseID)
	if err != nil {
		return nil, fmt.Errorf("list assessments for course %s: %w", courseID, err)
	}
	defer rows.Close()
	return scanAssessments(rows)
}

// ListUpcomingAssessments returns cached pending/late assessments due at or after since.
func (r *PostgresRepo) ListUpcomingAssessments(ctx context.Context, since time.Time, limit int) ([]model.Assessment, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := r.pool.Query(ctx, `
		SELECT id, course_id, lesson_id, kind, category, title,
		       description_markdown, url, opens_at, opens_raw,
		       due_at, due_raw, due_has_time, timer_minutes,
		       submission_status, submitted_raw,
		       content_hash, raw_json, first_seen_at, last_scraped_at
		FROM assessments
		WHERE due_at IS NOT NULL
		  AND due_at >= $1
		  AND submission_status IN ('pending', 'late')
		ORDER BY due_at ASC, id ASC
		LIMIT $2
	`, since, limit)
	if err != nil {
		return nil, fmt.Errorf("list upcoming assessments: %w", err)
	}
	defer rows.Close()
	return scanAssessments(rows)
}

// GetAssessment fetches a single cached assessment by ID, returning ErrNotFound if absent.
func (r *PostgresRepo) GetAssessment(ctx context.Context, assessmentID string) (*model.Assessment, error) {
	var a model.Assessment
	var kind, status string
	var rawBytes []byte
	err := r.pool.QueryRow(ctx, `
		SELECT id, course_id, lesson_id, kind, category, title,
		       description_markdown, url, opens_at, opens_raw,
		       due_at, due_raw, due_has_time, timer_minutes,
		       submission_status, submitted_raw,
		       content_hash, raw_json, first_seen_at, last_scraped_at
		FROM assessments
		WHERE id = $1
	`, assessmentID).Scan(
		&a.ID, &a.CourseID, &a.LessonID, &kind, &a.Category, &a.Title,
		&a.DescriptionMarkdown, &a.URL, &a.OpensAt, &a.OpensRaw,
		&a.DueAt, &a.DueRaw, &a.DueHasTime, &a.TimerMinutes,
		&status, &a.SubmittedRaw,
		&a.ContentHash, &rawBytes, &a.FirstSeenAt, &a.LastScrapedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("assessment %q: %w", assessmentID, ErrNotFound)
		}
		return nil, fmt.Errorf("get assessment %s: %w", assessmentID, err)
	}
	a.Kind = model.AssessmentKind(kind)
	a.SubmissionStatus = model.SubmissionStatus(status)
	if len(rawBytes) > 0 {
		a.RawJSON = json.RawMessage(rawBytes)
	}
	return &a, nil
}

// Search performs safe parameterized ILIKE search across courses, lessons,
// lesson_sections, assessments, and lesson_documents, capped at limit per entity type.
func (r *PostgresRepo) Search(ctx context.Context, query string, limit int) (model.SearchResults, error) {
	trimmed := strings.TrimSpace(query)
	res := model.SearchResults{
		Query:       trimmed,
		Courses:     []model.Course{},
		Lessons:     []model.Lesson{},
		Sections:    []model.LessonSection{},
		Documents:   []model.LessonDocument{},
		Assessments: []model.Assessment{},
	}
	if trimmed == "" {
		return res, nil
	}
	if limit <= 0 {
		limit = 20
	}
	pattern := "%" + escapeILIKEPattern(trimmed) + "%"

	courseRows, err := r.pool.Query(ctx, `
		SELECT id, raw_title, code, term, schedule, url, is_active,
		       content_hash, raw_json, first_seen_at, last_scraped_at
		FROM courses
		WHERE raw_title ILIKE $1 ESCAPE '\'
		   OR code      ILIKE $1 ESCAPE '\'
		   OR term      ILIKE $1 ESCAPE '\'
		   OR schedule  ILIKE $1 ESCAPE '\'
		ORDER BY is_active DESC, raw_title ASC, id ASC
		LIMIT $2
	`, pattern, limit)
	if err != nil {
		return model.SearchResults{}, fmt.Errorf("search courses: %w", err)
	}
	courses, err := scanCourses(courseRows)
	courseRows.Close()
	if err != nil {
		return model.SearchResults{}, err
	}
	if len(courses) > 0 {
		res.Courses = courses
	}

	lessonRows, err := r.pool.Query(ctx, `
		SELECT id, course_id, title, position, date_label, section_count, url,
		       content_hash, raw_json, first_seen_at, last_scraped_at
		FROM lessons
		WHERE title      ILIKE $1 ESCAPE '\'
		   OR date_label ILIKE $1 ESCAPE '\'
		ORDER BY course_id ASC, position ASC, id ASC
		LIMIT $2
	`, pattern, limit)
	if err != nil {
		return model.SearchResults{}, fmt.Errorf("search lessons: %w", err)
	}
	lessons, err := scanLessons(lessonRows)
	lessonRows.Close()
	if err != nil {
		return model.SearchResults{}, err
	}
	if len(lessons) > 0 {
		res.Lessons = lessons
	}

	sectionRows, err := r.pool.Query(ctx, `
		SELECT id, lesson_id, title, position, url, content_kind,
		       linked_assessment_id, body_markdown, links_json,
		       cover_image_url, cover_image_storage_key,
		       content_hash, raw_json, first_seen_at, last_scraped_at
		FROM lesson_sections
		WHERE title         ILIKE $1 ESCAPE '\'
		   OR body_markdown ILIKE $1 ESCAPE '\'
		ORDER BY lesson_id ASC, position ASC, id ASC
		LIMIT $2
	`, pattern, limit)
	if err != nil {
		return model.SearchResults{}, fmt.Errorf("search sections: %w", err)
	}
	sections, err := scanSections(sectionRows)
	sectionRows.Close()
	if err != nil {
		return model.SearchResults{}, err
	}
	if len(sections) > 0 {
		res.Sections = sections
	}

	assessmentRows, err := r.pool.Query(ctx, `
		SELECT id, course_id, lesson_id, kind, category, title,
		       description_markdown, url, opens_at, opens_raw,
		       due_at, due_raw, due_has_time, timer_minutes,
		       submission_status, submitted_raw,
		       content_hash, raw_json, first_seen_at, last_scraped_at
		FROM assessments
		WHERE title                ILIKE $1 ESCAPE '\'
		   OR category             ILIKE $1 ESCAPE '\'
		   OR description_markdown ILIKE $1 ESCAPE '\'
		ORDER BY due_at ASC NULLS LAST, id ASC
		LIMIT $2
	`, pattern, limit)
	if err != nil {
		return model.SearchResults{}, fmt.Errorf("search assessments: %w", err)
	}
	assessments, err := scanAssessments(assessmentRows)
	assessmentRows.Close()
	if err != nil {
		return model.SearchResults{}, err
	}
	if len(assessments) > 0 {
		res.Assessments = assessments
	}

	docRows, err := r.pool.Query(ctx, `
		SELECT id, section_id, neo_file_id, filename, source, source_url,
		       page_count, storage_key, size_bytes, sha256,
		       notion_file_upload_id, discovered_at
		FROM lesson_documents
		WHERE filename ILIKE $1 ESCAPE '\'
		ORDER BY discovered_at DESC, id ASC
		LIMIT $2
	`, pattern, limit)
	if err != nil {
		return model.SearchResults{}, fmt.Errorf("search documents: %w", err)
	}
	docs, err := scanDocuments(docRows)
	docRows.Close()
	if err != nil {
		return model.SearchResults{}, err
	}
	if len(docs) > 0 {
		res.Documents = docs
	}

	return res, nil
}

// escapeILIKEPattern escapes backslash, percent, and underscore characters so
// user search queries are matched literally inside an ILIKE pattern with ESCAPE '\'.
func escapeILIKEPattern(q string) string {
	r := strings.NewReplacer(
		`\`, `\\`,
		`%`, `\%`,
		`_`, `\_`,
	)
	return r.Replace(q)
}

func scanAssessments(rows pgx.Rows) ([]model.Assessment, error) {
	var out []model.Assessment
	for rows.Next() {
		var a model.Assessment
		var kind, status string
		var rawBytes []byte
		if err := rows.Scan(
			&a.ID, &a.CourseID, &a.LessonID, &kind, &a.Category, &a.Title,
			&a.DescriptionMarkdown, &a.URL, &a.OpensAt, &a.OpensRaw,
			&a.DueAt, &a.DueRaw, &a.DueHasTime, &a.TimerMinutes,
			&status, &a.SubmittedRaw,
			&a.ContentHash, &rawBytes, &a.FirstSeenAt, &a.LastScrapedAt,
		); err != nil {
			return nil, fmt.Errorf("scan assessment: %w", err)
		}
		a.Kind = model.AssessmentKind(kind)
		a.SubmissionStatus = model.SubmissionStatus(status)
		if len(rawBytes) > 0 {
			a.RawJSON = json.RawMessage(rawBytes)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func nonZeroTime(t, fallback time.Time) time.Time {
	if t.IsZero() {
		return fallback
	}
	return t
}

func nullableJSON(raw json.RawMessage) []byte {
	if len(raw) == 0 {
		return nil
	}
	return raw
}

func nonNilLinks(links []model.Link) []model.Link {
	if links == nil {
		return []model.Link{}
	}
	return links
}
