package sink

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/model"
	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/repository"
)

const neoIDPropertyName = "NEO ID"

// StudyHubConfig configures StudyHubNotionSink for the Notion "Study Hub" workspace.
type StudyHubConfig struct {
	Token              string
	APIBaseURL         string            // defaults to DefaultNotionAPIBaseURL
	NotionVersion      string            // defaults to DefaultNotionVersion
	LearningTopicsDBID string
	SchoolPlannerDBID  string
	NotesDBID          string
	CourseTemplateID   string
	ActiveSemester     string            // fallback semester label, e.g. "SM 2"
	TermMap            map[string]string // e.g. {"Term1": "SM 1", "Term2": "SM 2"}
	CourseAllowlist    []string          // optional regex patterns to explicitly allow
	CourseDenylist     []string          // optional regex patterns to explicitly exclude
	MaxFileBytes       int64             // defaults to DefaultMaxFileBytes (20 MiB)
	FallbackBaseURL    string            // optional internal URL prefix for oversized file fallback callouts
	HTTPClient         *http.Client      // optional custom HTTP client (e.g. for httptest)
	MaxRetries         int               // defaults to DefaultMaxRetries; negative disables retries
	BaseBackoff        time.Duration     // defaults to DefaultBaseBackoff
}

// StudyHubNotionSink implements SyncSink for the Notion "Study Hub" workspace
// (learning topics, school planner, and notes).
//
// Invariants:
//   - Never modifies Study Hub database schemas or overwrites course templates.
//   - Preflights every target database via GET /v1/databases/{id} to verify the
//     durable `NEO ID` (rich_text) property exists; fails closed with
//     ErrSchemaPreflightFailed and zero writes if missing.
//   - Only writes properties that exist in the Study Hub schemas (+ approved NEO ID):
//     * learning topics: Name, Semester ("SM 1" | "SM 2" | "Self Study"), NEO ID
//     * school planner:  Name, Due Date, learning topics (relation), type (lowercase), Done? (one-way true), NEO ID
//     * notes:           Name, learning topics (relation), Created Date (on create only), NEO ID
//   - Reconciles unmapped pages STRICTLY by `NEO ID` (never by title), preserving
//     manual same-title rows untouched and preventing two distinct NEO entities from
//     ever mapping to the same Notion page ID.
//   - Creates courses with template_id and NO children so Notion duplicates inline views.
//   - Preserves all user-owned properties (Done?, Tags, color code, Module, Self Study,
//     next review, custom covers, manual body notes).
//   - Reconciles live page cover (preserving any existing cover) and Notion-hosted
//     file blocks via durable caption markers `[neolms-doc:<docID>]` and fallback
//     markers `[neolms-oversized:<docID>]`, and recovers expired unattached file_uploads
//     by re-uploading once.
type StudyHubNotionSink struct {
	cfg            StudyHubConfig
	client         *NotionClient
	syncStore      repository.NotionSyncStore
	docUploadStore DocumentUploadStore
	blobStore      repository.BlobStore
	allowlist      []*regexp.Regexp
	denylist       []*regexp.Regexp
	loc            *time.Location
	now            func() time.Time

	// uploadCache caches storageKey -> notion_file_upload_id within the sink instance
	// as a secondary guard alongside DocumentUploadStore.
	uploadCache map[string]string
}

var _ SyncSink = (*StudyHubNotionSink)(nil)

// NewStudyHubNotionSink validates cfg and constructs a StudyHubNotionSink.
// If syncStore also implements DocumentUploadStore (e.g. PostgresRepo), it is
// automatically wired for persistent file upload ID reuse.
func NewStudyHubNotionSink(
	cfg StudyHubConfig,
	syncStore repository.NotionSyncStore,
	blobStore repository.BlobStore,
) (*StudyHubNotionSink, error) {
	if syncStore == nil {
		return nil, errors.New("notion sync store must not be nil")
	}
	if strings.TrimSpace(cfg.LearningTopicsDBID) == "" {
		return nil, errors.New("NOTION_LEARNING_TOPICS_DB_ID must not be empty")
	}
	if strings.TrimSpace(cfg.SchoolPlannerDBID) == "" {
		return nil, errors.New("NOTION_SCHOOL_PLANNER_DB_ID must not be empty")
	}
	if strings.TrimSpace(cfg.NotesDBID) == "" {
		return nil, errors.New("NOTION_NOTES_DB_ID must not be empty")
	}

	if cfg.MaxFileBytes <= 0 {
		cfg.MaxFileBytes = DefaultMaxFileBytes
	}
	if len(cfg.TermMap) == 0 {
		cfg.TermMap = map[string]string{
			"Term1": "SM 1",
			"Term2": "SM 2",
		}
	}
	if strings.TrimSpace(cfg.ActiveSemester) == "" {
		cfg.ActiveSemester = "SM 2"
	}

	allowlist, err := compileFilterPatterns(cfg.CourseAllowlist)
	if err != nil {
		return nil, err
	}
	denylist, err := compileFilterPatterns(cfg.CourseDenylist)
	if err != nil {
		return nil, err
	}

	client, err := NewNotionClient(ClientConfig{
		BaseURL:       cfg.APIBaseURL,
		Token:         cfg.Token,
		NotionVersion: cfg.NotionVersion,
		HTTPClient:    cfg.HTTPClient,
		MaxRetries:    cfg.MaxRetries,
		BaseBackoff:   cfg.BaseBackoff,
	})
	if err != nil {
		return nil, err
	}

	s := &StudyHubNotionSink{
		cfg:         cfg,
		client:      client,
		syncStore:   syncStore,
		blobStore:   blobStore,
		allowlist:   allowlist,
		denylist:    denylist,
		loc:         model.ManilaLocation(),
		now:         func() time.Time { return time.Now().UTC() },
		uploadCache: make(map[string]string),
	}
	if dus, ok := syncStore.(DocumentUploadStore); ok {
		s.docUploadStore = dus
	}
	return s, nil
}

// SetDocumentUploadStore explicitly attaches a DocumentUploadStore for persisting
// lesson_documents.notion_file_upload_id across retries and restarts.
func (s *StudyHubNotionSink) SetDocumentUploadStore(store DocumentUploadStore) {
	s.docUploadStore = store
}

// Name returns "studyhub".
func (s *StudyHubNotionSink) Name() string {
	return "studyhub"
}

type syncRunState struct {
	preflightDone     map[string]error
	pageOwners        map[string]model.EntityKey
	missingNEOIDPages map[string]bool
}

// Sync reconciles courses, assessments, and lesson sections from snap into Notion's
// Study Hub databases. It preflights target database schemas (requiring `NEO ID`
// rich_text) before writing, continues unaffected entities on per-entity failures,
// and persists notion_sync_map immediately after each write.
func (s *StudyHubNotionSink) Sync(ctx context.Context, snap model.Snapshot, _ model.SnapshotDiff) (SyncReport, error) {
	report := SyncReport{SinkName: s.Name()}

	if err := ctx.Err(); err != nil {
		return report, err
	}

	// Preload ALL existing mappings so we can both resolve learning topics relations
	// AND guarantee two distinct NEO entities never map to the same Notion page ID.
	allMappings, err := s.syncStore.ListNotionSyncMappings(ctx, "")
	if err != nil {
		return report, fmt.Errorf("load existing notion sync mappings: %w", err)
	}

	coursePageIDs := make(map[string]string)
	mappedDBs := make(map[string]bool)
	runState := &syncRunState{
		preflightDone:     make(map[string]error),
		pageOwners:        make(map[string]model.EntityKey, len(allMappings)),
		missingNEOIDPages: make(map[string]bool),
	}
	for _, m := range allMappings {
		if m.NotionPageID == "" {
			continue
		}
		key := model.EntityKey{Type: m.EntityType, ID: m.EntityID}
		if m.EntityType == model.EntityTypeCourse {
			coursePageIDs[m.EntityID] = m.NotionPageID
		}
		if _, exists := runState.pageOwners[m.NotionPageID]; !exists {
			runState.pageOwners[m.NotionPageID] = key
		}
		switch m.EntityType {
		case model.EntityTypeCourse:
			mappedDBs[s.cfg.LearningTopicsDBID] = true
		case model.EntityTypeAssessment:
			mappedDBs[s.cfg.SchoolPlannerDBID] = true
		case model.EntityTypeSection:
			mappedDBs[s.cfg.NotesDBID] = true
		}
	}

	// Preflight ALL THREE target Study Hub databases upfront before ANY Notion
	// write (course/assessment/note create, update, append, or file upload).
	// If any target database is missing the required `NEO ID` rich_text property,
	// fail closed immediately with ErrSchemaPreflightFailed and zero writes.
	for _, dbID := range []string{
		s.cfg.LearningTopicsDBID,
		s.cfg.SchoolPlannerDBID,
		s.cfg.NotesDBID,
	} {
		if err := s.ensureSchemaPreflight(ctx, dbID, runState); err != nil {
			if ctx.Err() != nil {
				return report, ctx.Err()
			}
			return report, err
		}
	}

	// Detect any already-mapped pages whose `NEO ID` property is empty in Notion
	// (e.g. after a database's `NEO ID` column was dropped and recreated, or a cell
	// was cleared manually). Intersecting with runState.pageOwners ignores unmapped
	// manual user rows while ensuring cached-hash skips do not leave mapped pages
	// without durable identity.
	for _, dbID := range []string{
		s.cfg.LearningTopicsDBID,
		s.cfg.SchoolPlannerDBID,
		s.cfg.NotesDBID,
	} {
		if !mappedDBs[dbID] {
			continue
		}
		if err := s.detectMissingNEOIDPages(ctx, dbID, runState); err != nil {
			if ctx.Err() != nil {
				return report, ctx.Err()
			}
			return report, err
		}
	}

	excludedCourses := make(map[string]bool)

	// 1. Sync active-term courses -> learning topics.
	for _, c := range snap.Courses {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		if !shouldSyncCourse(c, s.allowlist, s.denylist) {
			excludedCourses[c.ID] = true
			report.CoursesSkipped++
			continue
		}
		pageID, err := s.syncCourse(ctx, c, runState, &report)
		if pageID != "" {
			coursePageIDs[c.ID] = pageID
		}
		if err != nil {
			if ctx.Err() != nil {
				return report, ctx.Err()
			}
			continue
		}
	}

	// 2. Sync assessments -> school planner.
	for _, a := range snap.Assessments {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		if excludedCourses[a.CourseID] {
			report.AssessmentsSkipped++
			continue
		}
		if err := s.syncAssessment(ctx, a, coursePageIDs[a.CourseID], runState, &report); err != nil {
			if ctx.Err() != nil {
				return report, ctx.Err()
			}
			continue
		}
	}

	// Build lookup indexes for lessons and documents.
	lessonsByID := make(map[string]model.Lesson, len(snap.Lessons))
	for _, l := range snap.Lessons {
		lessonsByID[l.ID] = l
	}
	docsBySectionID := make(map[string][]model.LessonDocument)
	for _, d := range snap.Documents {
		docsBySectionID[d.SectionID] = append(docsBySectionID[d.SectionID], d)
	}

	// 3. Sync lesson sections -> notes (one page per non-assessment_link section).
	for _, sec := range snap.Sections {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		if sec.ContentKind == model.ContentKindAssessmentLink {
			report.NotesSkipped++
			continue
		}
		lesson, hasLesson := lessonsByID[sec.LessonID]
		if hasLesson && excludedCourses[lesson.CourseID] {
			report.NotesSkipped++
			continue
		}
		coursePageID := ""
		lessonTitle := ""
		if hasLesson {
			coursePageID = coursePageIDs[lesson.CourseID]
			lessonTitle = lesson.Title
		}

		if err := s.syncSection(ctx, sec, lessonTitle, coursePageID, docsBySectionID[sec.ID], runState, &report); err != nil {
			if ctx.Err() != nil {
				return report, ctx.Err()
			}
			continue
		}
	}

	if report.HasErrors() {
		return report, fmt.Errorf("%w: %d entity error(s): %s", ErrPartialSync, len(report.Errors), report.ErrorSummary())
	}
	return report, nil
}

// ensureSchemaPreflight verifies (once per database per Sync call) that dbID has
// the required durable `NEO ID` rich_text property, failing closed with
// ErrSchemaPreflightFailed and zero writes if absent.
func (s *StudyHubNotionSink) ensureSchemaPreflight(ctx context.Context, dbID string, runState *syncRunState) error {
	if err, checked := runState.preflightDone[dbID]; checked {
		return err
	}
	db, err := s.client.GetDatabase(ctx, dbID)
	if err != nil {
		pfErr := fmt.Errorf("%w: inspect database %s: %w", ErrSchemaPreflightFailed, dbID, err)
		runState.preflightDone[dbID] = pfErr
		return pfErr
	}
	prop, ok := db.Properties[neoIDPropertyName]
	if !ok || prop.Type != "rich_text" {
		pfErr := fmt.Errorf("%w: database %s is missing required rich_text property %q", ErrSchemaPreflightFailed, dbID, neoIDPropertyName)
		runState.preflightDone[dbID] = pfErr
		return pfErr
	}
	runState.preflightDone[dbID] = nil
	return nil
}

// detectMissingNEOIDPages runs one read-only database query for pages with an
// empty `NEO ID` rich_text value and records only those already tracked in
// runState.pageOwners so they bypass the cached-hash skip and heal their NEO ID.
func (s *StudyHubNotionSink) detectMissingNEOIDPages(ctx context.Context, dbID string, runState *syncRunState) error {
	filter := map[string]any{
		"property": neoIDPropertyName,
		"rich_text": map[string]any{
			"is_empty": true,
		},
	}
	pages, err := s.client.QueryDatabase(ctx, dbID, filter)
	if err != nil {
		return fmt.Errorf("query missing %s in database %s: %w", neoIDPropertyName, dbID, err)
	}
	for _, p := range pages {
		if _, mapped := runState.pageOwners[p.ID]; mapped {
			runState.missingNEOIDPages[p.ID] = true
		}
	}
	return nil
}

// verifyPageOwnership ensures no other distinct NEO entity is mapped to pageID.
func (s *StudyHubNotionSink) verifyPageOwnership(pageID string, entityKey model.EntityKey, runState *syncRunState) error {
	if pageID == "" {
		return nil
	}
	if owner, taken := runState.pageOwners[pageID]; taken && owner != entityKey {
		return fmt.Errorf("%w: notion page %s is already mapped to %s:%s (cannot map to %s:%s)",
			ErrDuplicatePageMapping, pageID, owner.Type, owner.ID, entityKey.Type, entityKey.ID)
	}
	return nil
}

// findExistingPageByNEOID queries dbID strictly by the durable `NEO ID` rich_text
// property (never by title):
//   - 0 matches -> ("", nil) — safe to CreatePage (manual same-title rows untouched)
//   - 1 match   -> verifies no other entity owns pageID, then returns (pageID, nil)
//   - >1 match  -> ("", ErrAmbiguousMatch) — fail closed
func (s *StudyHubNotionSink) findExistingPageByNEOID(
	ctx context.Context,
	dbID string,
	entityKey model.EntityKey,
	runState *syncRunState,
) (string, error) {
	neoID := neoEntityID(entityKey.Type, entityKey.ID)
	filter := map[string]any{
		"property": neoIDPropertyName,
		"rich_text": map[string]any{
			"equals": neoID,
		},
	}

	matches, err := s.client.QueryDatabase(ctx, dbID, filter)
	if err != nil {
		return "", fmt.Errorf("query existing page by %s=%q: %w", neoIDPropertyName, neoID, err)
	}

	switch len(matches) {
	case 0:
		return "", nil
	case 1:
		pageID := matches[0].ID
		if err := s.verifyPageOwnership(pageID, entityKey, runState); err != nil {
			return "", err
		}
		return pageID, nil
	default:
		return "", fmt.Errorf("%w: found %d pages with %s=%q in database %s", ErrAmbiguousMatch, len(matches), neoIDPropertyName, neoID, dbID)
	}
}

func (s *StudyHubNotionSink) syncCourse(ctx context.Context, c model.Course, runState *syncRunState, report *SyncReport) (string, error) {
	entityKey := model.EntityKey{Type: model.EntityTypeCourse, ID: c.ID}
	hash := c.ContentHash
	if hash == "" {
		hash = model.HashCourse(c)
	}

	existing, err := s.syncStore.GetNotionSyncMapping(ctx, model.EntityTypeCourse, c.ID)
	if err != nil {
		s.recordError(report, model.EntityTypeCourse, c.ID, "get_mapping", err)
		return "", err
	}

	if existing != nil && existing.NotionPageID != "" {
		if ownErr := s.verifyPageOwnership(existing.NotionPageID, entityKey, runState); ownErr != nil {
			s.recordError(report, model.EntityTypeCourse, c.ID, "verify_mapping", ownErr)
			return "", ownErr
		}
		if existing.SyncStatus == model.NotionSyncStatusSynced &&
			existing.LastSyncedHash == hash &&
			!runState.missingNEOIDPages[existing.NotionPageID] {
			report.CoursesSkipped++
			return existing.NotionPageID, nil
		}
	}

	// Study Hub `learning topics` schema (+ approved NEO ID): Name, Semester, NEO ID.
	props := map[string]any{
		"Name":            notionTitleProp(c.RawTitle),
		"Semester":        notionSelectProp(resolveSemester(c, s.cfg.TermMap, s.cfg.ActiveSemester)),
		neoIDPropertyName: notionRichTextProp(neoEntityID(model.EntityTypeCourse, c.ID)),
	}

	pageID := ""
	if existing != nil {
		pageID = existing.NotionPageID
	}

	// Pre-create reconciliation strictly by NEO ID.
	if pageID == "" {
		foundID, findErr := s.findExistingPageByNEOID(ctx, s.cfg.LearningTopicsDBID, entityKey, runState)
		if findErr != nil {
			s.persistErrorMapping(ctx, model.EntityTypeCourse, c.ID, existing, s.cfg.LearningTopicsDBID, findErr)
			s.recordError(report, model.EntityTypeCourse, c.ID, "reconcile_course", findErr)
			return "", findErr
		}
		if foundID != "" {
			pageID = foundID
			runState.pageOwners[pageID] = entityKey
			existing = &model.NotionSyncMapping{
				EntityType:       model.EntityTypeCourse,
				EntityID:         c.ID,
				NotionPageID:     pageID,
				NotionDatabaseID: s.cfg.LearningTopicsDBID,
				SyncStatus:       model.NotionSyncStatusError,
			}
		}
	}

	if pageID != "" {
		if _, err := s.client.UpdatePage(ctx, pageID, UpdatePageRequest{
			Properties: props,
		}); err != nil {
			s.persistErrorMapping(ctx, model.EntityTypeCourse, c.ID, existing, s.cfg.LearningTopicsDBID, err)
			s.recordError(report, model.EntityTypeCourse, c.ID, "update_course", err)
			return pageID, err
		}
		if err := s.syncStore.UpsertNotionSyncMapping(ctx, model.NotionSyncMapping{
			EntityType:       model.EntityTypeCourse,
			EntityID:         c.ID,
			NotionPageID:     pageID,
			NotionDatabaseID: s.cfg.LearningTopicsDBID,
			LastSyncedHash:   hash,
			LastSyncedAt:     s.now(),
			SyncStatus:       model.NotionSyncStatusSynced,
			LastError:        "",
		}); err != nil {
			s.recordError(report, model.EntityTypeCourse, c.ID, "upsert_mapping", err)
			return pageID, err
		}
		runState.pageOwners[pageID] = entityKey
		delete(runState.missingNEOIDPages, pageID)
		report.CoursesUpdated++
		return pageID, nil
	}

	createReq := CreatePageRequest{
		Parent:     PageParent{DatabaseID: s.cfg.LearningTopicsDBID},
		Properties: props,
		Cover: &PageCover{
			Type:     "external",
			External: &ExternalFile{URL: selectCourseCover(c.ID)},
		},
		// Children MUST remain nil when using template_id so Notion duplicates inline views.
	}
	if tplID := strings.TrimSpace(s.cfg.CourseTemplateID); tplID != "" {
		createReq.Template = &PageTemplate{
			Type:       "template_id",
			TemplateID: tplID,
		}
	}

	page, err := s.client.CreatePage(ctx, createReq)
	if err != nil {
		s.persistErrorMapping(ctx, model.EntityTypeCourse, c.ID, existing, s.cfg.LearningTopicsDBID, err)
		s.recordError(report, model.EntityTypeCourse, c.ID, "create_course", err)
		return "", err
	}
	runState.pageOwners[page.ID] = entityKey

	if err := s.syncStore.UpsertNotionSyncMapping(ctx, model.NotionSyncMapping{
		EntityType:       model.EntityTypeCourse,
		EntityID:         c.ID,
		NotionPageID:     page.ID,
		NotionDatabaseID: s.cfg.LearningTopicsDBID,
		LastSyncedHash:   hash,
		LastSyncedAt:     s.now(),
		SyncStatus:       model.NotionSyncStatusSynced,
		LastError:        "",
	}); err != nil {
		s.recordError(report, model.EntityTypeCourse, c.ID, "upsert_mapping", err)
		return page.ID, err
	}

	report.CoursesCreated++
	return page.ID, nil
}

func (s *StudyHubNotionSink) syncAssessment(ctx context.Context, a model.Assessment, coursePageID string, runState *syncRunState, report *SyncReport) error {
	entityKey := model.EntityKey{Type: model.EntityTypeAssessment, ID: a.ID}
	hash := a.ContentHash
	if hash == "" {
		hash = model.HashAssessment(a)
	}

	existing, err := s.syncStore.GetNotionSyncMapping(ctx, model.EntityTypeAssessment, a.ID)
	if err != nil {
		s.recordError(report, model.EntityTypeAssessment, a.ID, "get_mapping", err)
		return err
	}

	if existing != nil && existing.NotionPageID != "" {
		if ownErr := s.verifyPageOwnership(existing.NotionPageID, entityKey, runState); ownErr != nil {
			s.recordError(report, model.EntityTypeAssessment, a.ID, "verify_mapping", ownErr)
			return ownErr
		}
		if existing.SyncStatus == model.NotionSyncStatusSynced &&
			existing.LastSyncedHash == hash &&
			!runState.missingNEOIDPages[existing.NotionPageID] {
			report.AssessmentsSkipped++
			return nil
		}
	}

	// Study Hub `school planner` schema (+ approved NEO ID): Name, Due Date, learning topics, type, Done?, NEO ID.
	props := map[string]any{
		"Name":            notionTitleProp(a.Title),
		"type":            notionSelectProp(assessmentTypeLabel(a)),
		neoIDPropertyName: notionRichTextProp(neoEntityID(model.EntityTypeAssessment, a.ID)),
	}
	if dueProp := buildAssessmentDueDate(a, s.loc); dueProp != nil {
		props["Due Date"] = dueProp
	}
	if coursePageID != "" {
		props["learning topics"] = notionRelationProp(coursePageID)
	}
	if isAssessmentDone(a.SubmissionStatus) {
		props["Done?"] = notionCheckboxProp(true)
	}

	pageID := ""
	if existing != nil {
		pageID = existing.NotionPageID
	}

	// Pre-create reconciliation strictly by NEO ID.
	if pageID == "" {
		foundID, findErr := s.findExistingPageByNEOID(ctx, s.cfg.SchoolPlannerDBID, entityKey, runState)
		if findErr != nil {
			s.persistErrorMapping(ctx, model.EntityTypeAssessment, a.ID, existing, s.cfg.SchoolPlannerDBID, findErr)
			s.recordError(report, model.EntityTypeAssessment, a.ID, "reconcile_assessment", findErr)
			return findErr
		}
		if foundID != "" {
			pageID = foundID
			runState.pageOwners[pageID] = entityKey
			existing = &model.NotionSyncMapping{
				EntityType:       model.EntityTypeAssessment,
				EntityID:         a.ID,
				NotionPageID:     pageID,
				NotionDatabaseID: s.cfg.SchoolPlannerDBID,
				SyncStatus:       model.NotionSyncStatusError,
			}
		}
	}

	if pageID != "" {
		if _, err := s.client.UpdatePage(ctx, pageID, UpdatePageRequest{
			Properties: props,
		}); err != nil {
			s.persistErrorMapping(ctx, model.EntityTypeAssessment, a.ID, existing, s.cfg.SchoolPlannerDBID, err)
			s.recordError(report, model.EntityTypeAssessment, a.ID, "update_assessment", err)
			return err
		}
		if err := s.syncStore.UpsertNotionSyncMapping(ctx, model.NotionSyncMapping{
			EntityType:       model.EntityTypeAssessment,
			EntityID:         a.ID,
			NotionPageID:     pageID,
			NotionDatabaseID: s.cfg.SchoolPlannerDBID,
			LastSyncedHash:   hash,
			LastSyncedAt:     s.now(),
			SyncStatus:       model.NotionSyncStatusSynced,
			LastError:        "",
		}); err != nil {
			s.recordError(report, model.EntityTypeAssessment, a.ID, "upsert_mapping", err)
			return err
		}
		runState.pageOwners[pageID] = entityKey
		delete(runState.missingNEOIDPages, pageID)
		report.AssessmentsUpdated++
		return nil
	}

	var children []any
	if strings.TrimSpace(a.URL) != "" {
		children = append(children, notionLinkBookmarkBlocks([]model.Link{{Text: "Open in NEO LMS", URL: a.URL}})...)
	}
	if cat := strings.TrimSpace(a.Category); cat != "" {
		children = append(children, notionParagraphBlocks("Category: "+cat)...)
	}
	if a.TimerMinutes != nil && *a.TimerMinutes > 0 {
		children = append(children, notionParagraphBlocks(fmt.Sprintf("Quiz time limit: %d minutes", *a.TimerMinutes))...)
	}
	if strings.TrimSpace(a.DescriptionMarkdown) != "" {
		children = append(children, notionParagraphBlocks(a.DescriptionMarkdown)...)
	}

	page, err := s.client.CreatePage(ctx, CreatePageRequest{
		Parent:     PageParent{DatabaseID: s.cfg.SchoolPlannerDBID},
		Properties: props,
		Children:   children,
	})
	if err != nil {
		s.persistErrorMapping(ctx, model.EntityTypeAssessment, a.ID, existing, s.cfg.SchoolPlannerDBID, err)
		s.recordError(report, model.EntityTypeAssessment, a.ID, "create_assessment", err)
		return err
	}
	runState.pageOwners[page.ID] = entityKey

	if err := s.syncStore.UpsertNotionSyncMapping(ctx, model.NotionSyncMapping{
		EntityType:       model.EntityTypeAssessment,
		EntityID:         a.ID,
		NotionPageID:     page.ID,
		NotionDatabaseID: s.cfg.SchoolPlannerDBID,
		LastSyncedHash:   hash,
		LastSyncedAt:     s.now(),
		SyncStatus:       model.NotionSyncStatusSynced,
		LastError:        "",
	}); err != nil {
		s.recordError(report, model.EntityTypeAssessment, a.ID, "upsert_mapping", err)
		return err
	}

	report.AssessmentsCreated++
	return nil
}

type preparedDocAttachment struct {
	doc         model.LessonDocument
	block       map[string]any
	uploadID    string
	reused      bool
	isOversized bool
	marker      string
}

func (s *StudyHubNotionSink) syncSection(
	ctx context.Context,
	sec model.LessonSection,
	lessonTitle string,
	coursePageID string,
	docs []model.LessonDocument,
	runState *syncRunState,
	report *SyncReport,
) error {
	entityKey := model.EntityKey{Type: model.EntityTypeSection, ID: sec.ID}
	hash := sectionSyncHash(sec, docs)

	existing, err := s.syncStore.GetNotionSyncMapping(ctx, model.EntityTypeSection, sec.ID)
	if err != nil {
		s.recordError(report, model.EntityTypeSection, sec.ID, "get_mapping", err)
		return err
	}

	if existing != nil && existing.NotionPageID != "" {
		if ownErr := s.verifyPageOwnership(existing.NotionPageID, entityKey, runState); ownErr != nil {
			s.recordError(report, model.EntityTypeSection, sec.ID, "verify_mapping", ownErr)
			return ownErr
		}
		if existing.SyncStatus == model.NotionSyncStatusSynced &&
			existing.LastSyncedHash == hash &&
			!runState.missingNEOIDPages[existing.NotionPageID] {
			report.NotesSkipped++
			return nil
		}
	}

	pageID := ""
	if existing != nil {
		pageID = existing.NotionPageID
	}

	// Pre-create reconciliation strictly by NEO ID.
	if pageID == "" {
		foundID, findErr := s.findExistingPageByNEOID(ctx, s.cfg.NotesDBID, entityKey, runState)
		if findErr != nil {
			s.persistErrorMapping(ctx, model.EntityTypeSection, sec.ID, existing, s.cfg.NotesDBID, findErr)
			s.recordError(report, model.EntityTypeSection, sec.ID, "reconcile_note", findErr)
			return findErr
		}
		if foundID != "" {
			pageID = foundID
			runState.pageOwners[pageID] = entityKey
			existing = &model.NotionSyncMapping{
				EntityType:       model.EntityTypeSection,
				EntityID:         sec.ID,
				NotionPageID:     pageID,
				NotionDatabaseID: s.cfg.NotesDBID,
				SyncStatus:       model.NotionSyncStatusError,
			}
			_ = s.syncStore.UpsertNotionSyncMapping(ctx, *existing)
		}
	}

	// When reconciling an existing/adopted page, inspect live Notion page state
	// (cover + child blocks). Per Notion's Retrieving Files contract, attached files
	// come back as type "file" with rotating signed URLs, so PDFs are matched by
	// durable caption marker `[neolms-doc:<docID>]` and callouts by `[neolms-oversized:<docID>]`.
	var (
		liveCover            *PageCover
		existingFileCaptions []string
		existingCalloutTexts []string
	)
	if pageID != "" {
		livePage, getErr := s.client.GetPage(ctx, pageID)
		if getErr != nil {
			s.persistErrorMapping(ctx, model.EntityTypeSection, sec.ID, existing, s.cfg.NotesDBID, getErr)
			s.recordError(report, model.EntityTypeSection, sec.ID, "get_note_page", getErr)
			return getErr
		}
		liveCover = livePage.Cover

		liveBlocks, listErr := s.client.ListBlockChildren(ctx, pageID)
		if listErr != nil {
			s.persistErrorMapping(ctx, model.EntityTypeSection, sec.ID, existing, s.cfg.NotesDBID, listErr)
			s.recordError(report, model.EntityTypeSection, sec.ID, "list_note_blocks", listErr)
			return listErr
		}
		for _, blk := range liveBlocks {
			if blk.Type == "file" && blk.File != nil {
				existingFileCaptions = append(existingFileCaptions, richTextPlainText(blk.File.Caption))
			}
			if blk.Type == "callout" && blk.Callout != nil {
				existingCalloutTexts = append(existingCalloutTexts, calloutPlainText(blk.Callout))
			}
		}
	}

	hasAttachedDoc := func(marker string) bool {
		for _, capText := range existingFileCaptions {
			if strings.Contains(capText, marker) {
				return true
			}
		}
		return false
	}
	hasFallbackMarker := func(marker string) bool {
		for _, txt := range existingCalloutTexts {
			if strings.Contains(txt, marker) {
				return true
			}
		}
		return false
	}

	// Separate inline cover image doc from PDF/file attachment docs.
	var coverDoc *model.LessonDocument
	var attachmentDocs []model.LessonDocument
	for i := range docs {
		if docs[i].Source == model.DocumentSourceInlineImage {
			if coverDoc == nil {
				d := docs[i]
				coverDoc = &d
			}
			continue
		}
		attachmentDocs = append(attachmentDocs, docs[i])
	}

	var partialErrs []string

	// Cover preservation rule: if an existing/adopted notes page ALREADY has ANY
	// cover (liveCover != nil), preserve it untouched! Only resolve/upload/attach
	// the inline-image cover when creating a new page or when liveCover == nil.
	var (
		pageCover          *PageCover
		coverReused        bool
		coverFallbackBlock map[string]any
		coverFallbackMark  string
	)
	coverStorageKey := sec.CoverImageStorageKey
	if coverStorageKey == "" && coverDoc != nil {
		coverStorageKey = coverDoc.StorageKey
	}
	needCover := coverStorageKey != "" && (pageID == "" || liveCover == nil)
	if needCover {
		uploadID, reused, fallbackBlk, marker, err := s.resolveOrUploadCover(ctx, sec, coverDoc, coverStorageKey, false, report)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			partialErrs = append(partialErrs, fmt.Sprintf("cover upload: %v", err))
			s.recordError(report, model.EntityTypeSection, sec.ID, "upload_cover", err)
		} else if uploadID != "" {
			coverReused = reused
			pageCover = &PageCover{
				Type:       "file_upload",
				FileUpload: &FileUploadRef{ID: uploadID},
			}
		} else if fallbackBlk != nil {
			coverFallbackBlock = fallbackBlk
			coverFallbackMark = marker
		}
	}

	// Resolve or upload PDF/file attachments, skipping any already present on the live page.
	var preparedDocs []preparedDocAttachment
	for _, doc := range attachmentDocs {
		if doc.StorageKey == "" {
			continue
		}
		// If reconciling an existing page and the file is ALREADY attached (matched by
		// durable caption marker), skip completely without re-uploading or duplicating!
		if pageID != "" && hasAttachedDoc(docAttachmentMarker(doc)) {
			continue
		}
		// If oversized and fallback callout is ALREADY present on the page, skip!
		if pageID != "" && doc.SizeBytes > s.cfg.MaxFileBytes && hasFallbackMarker(oversizedFallbackMarker(doc)) {
			continue
		}
		prep, err := s.resolveOrUploadDocument(ctx, doc, false, report)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			partialErrs = append(partialErrs, fmt.Sprintf("file %s: %v", doc.Filename, err))
			s.recordError(report, model.EntityTypeSection, sec.ID, "upload_file", err)
			continue
		}
		if prep.block == nil {
			continue
		}
		if pageID != "" && prep.isOversized && hasFallbackMarker(prep.marker) {
			continue
		}
		preparedDocs = append(preparedDocs, prep)
	}

	// Study Hub `notes` schema (+ approved NEO ID): Name, learning topics, Created Date (create only), NEO ID.
	props := map[string]any{
		"Name":            notionTitleProp(sec.Title),
		neoIDPropertyName: notionRichTextProp(neoEntityID(model.EntityTypeSection, sec.ID)),
	}
	if coursePageID != "" {
		props["learning topics"] = notionRelationProp(coursePageID)
	}

	if pageID != "" {
		updateReq := UpdatePageRequest{
			Properties: props,
		}
		if pageCover != nil && liveCover == nil {
			updateReq.Cover = pageCover
		}

		if _, err := s.client.UpdatePage(ctx, pageID, updateReq); err != nil {
			// Expired unattached cover file_upload recovery: re-upload once and retry UpdatePage.
			if updateReq.Cover != nil && coverReused && isExpiredFileUploadError(err) {
				freshID, _, _, _, reupErr := s.resolveOrUploadCover(ctx, sec, coverDoc, coverStorageKey, true, report)
				if reupErr == nil && freshID != "" {
					updateReq.Cover = &PageCover{Type: "file_upload", FileUpload: &FileUploadRef{ID: freshID}}
					_, err = s.client.UpdatePage(ctx, pageID, updateReq)
				}
			}
			if err != nil {
				s.persistErrorMapping(ctx, model.EntityTypeSection, sec.ID, existing, s.cfg.NotesDBID, err)
				s.recordError(report, model.EntityTypeSection, sec.ID, "update_note", err)
				return err
			}
		}

		// Build blocks to append (cover fallback if missing + missing PDFs/fallbacks).
		var blocksToAppend []any
		if coverFallbackBlock != nil && !hasFallbackMarker(coverFallbackMark) {
			blocksToAppend = append(blocksToAppend, coverFallbackBlock)
		}
		hasReusedDoc := false
		for _, p := range preparedDocs {
			blocksToAppend = append(blocksToAppend, p.block)
			if p.reused {
				hasReusedDoc = true
			}
		}

		if len(blocksToAppend) > 0 {
			if err := s.client.AppendBlockChildren(ctx, pageID, blocksToAppend); err != nil {
				// Expired unattached PDF file_upload recovery: re-upload reused docs once and retry AppendBlockChildren.
				if hasReusedDoc && isExpiredFileUploadError(err) {
					rebuilt, rebuildErr := s.reuploadReusedDocs(ctx, coverFallbackBlock, hasFallbackMarker(coverFallbackMark), preparedDocs, report)
					if rebuildErr == nil && len(rebuilt) > 0 {
						err = s.client.AppendBlockChildren(ctx, pageID, rebuilt)
					}
				}
				if err != nil {
					s.persistErrorMapping(ctx, model.EntityTypeSection, sec.ID, existing, s.cfg.NotesDBID, err)
					s.recordError(report, model.EntityTypeSection, sec.ID, "append_attachments", err)
					return err
				}
			}
		}

		mapping := model.NotionSyncMapping{
			EntityType:       model.EntityTypeSection,
			EntityID:         sec.ID,
			NotionPageID:     pageID,
			NotionDatabaseID: s.cfg.NotesDBID,
			LastSyncedHash:   hash,
			LastSyncedAt:     s.now(),
			SyncStatus:       model.NotionSyncStatusSynced,
			LastError:        "",
		}
		if len(partialErrs) > 0 {
			mapping.SyncStatus = model.NotionSyncStatusError
			if existing != nil {
				mapping.LastSyncedHash = existing.LastSyncedHash
			}
			mapping.LastError = strings.Join(partialErrs, "; ")
		}
		if err := s.syncStore.UpsertNotionSyncMapping(ctx, mapping); err != nil {
			s.recordError(report, model.EntityTypeSection, sec.ID, "upsert_mapping", err)
			return err
		}
		runState.pageOwners[pageID] = entityKey
		if len(partialErrs) == 0 {
			report.NotesUpdated++
		}
		return nil
	}

	// Brand-new notes page: set Created Date and initial body children.
	createdAt := sec.FirstSeenAt
	if createdAt.IsZero() {
		createdAt = s.now()
	}
	props["Created Date"] = notionDateOnlyProp(createdAt, s.loc)

	buildInitialChildren := func(docItems []preparedDocAttachment) []any {
		var ch []any
		if strings.TrimSpace(lessonTitle) != "" {
			ch = append(ch, notionParagraphBlocks("Lesson: "+lessonTitle)...)
		}
		if strings.TrimSpace(sec.URL) != "" {
			ch = append(ch, notionLinkBookmarkBlocks([]model.Link{{Text: "Open in NEO LMS", URL: sec.URL}})...)
		}
		ch = append(ch, notionParagraphBlocks(sec.BodyMarkdown)...)
		ch = append(ch, notionLinkBookmarkBlocks(sec.Links)...)
		if coverFallbackBlock != nil {
			ch = append(ch, coverFallbackBlock)
		}
		for _, p := range docItems {
			ch = append(ch, p.block)
		}
		return ch
	}

	createReq := CreatePageRequest{
		Parent:     PageParent{DatabaseID: s.cfg.NotesDBID},
		Properties: props,
		Cover:      pageCover,
		Children:   buildInitialChildren(preparedDocs),
	}

	page, err := s.client.CreatePage(ctx, createReq)
	if err != nil {
		// Expired unattached file_upload recovery on CreatePage: if any reused cover/doc
		// upload expired before page creation, re-upload once and retry CreatePage.
		hasReusedDoc := false
		for _, p := range preparedDocs {
			if p.reused {
				hasReusedDoc = true
				break
			}
		}
		if (coverReused || hasReusedDoc) && isExpiredFileUploadError(err) {
			refreshed := false
			if coverReused && coverStorageKey != "" {
				if freshID, _, _, _, reupErr := s.resolveOrUploadCover(ctx, sec, coverDoc, coverStorageKey, true, report); reupErr == nil && freshID != "" {
					createReq.Cover = &PageCover{Type: "file_upload", FileUpload: &FileUploadRef{ID: freshID}}
					refreshed = true
				}
			}
			if hasReusedDoc {
				for i := range preparedDocs {
					if preparedDocs[i].reused {
						if freshPrep, reupErr := s.resolveOrUploadDocument(ctx, preparedDocs[i].doc, true, report); reupErr == nil && freshPrep.block != nil {
							preparedDocs[i] = freshPrep
							refreshed = true
						}
					}
				}
				createReq.Children = buildInitialChildren(preparedDocs)
			}
			if refreshed {
				page, err = s.client.CreatePage(ctx, createReq)
			}
		}
		if err != nil {
			s.persistErrorMapping(ctx, model.EntityTypeSection, sec.ID, existing, s.cfg.NotesDBID, err)
			s.recordError(report, model.EntityTypeSection, sec.ID, "create_note", err)
			return err
		}
	}
	runState.pageOwners[page.ID] = entityKey

	mapping := model.NotionSyncMapping{
		EntityType:       model.EntityTypeSection,
		EntityID:         sec.ID,
		NotionPageID:     page.ID,
		NotionDatabaseID: s.cfg.NotesDBID,
		LastSyncedHash:   hash,
		LastSyncedAt:     s.now(),
		SyncStatus:       model.NotionSyncStatusSynced,
		LastError:        "",
	}
	if len(partialErrs) > 0 {
		mapping.SyncStatus = model.NotionSyncStatusError
		mapping.LastSyncedHash = ""
		mapping.LastError = strings.Join(partialErrs, "; ")
	}
	if err := s.syncStore.UpsertNotionSyncMapping(ctx, mapping); err != nil {
		s.recordError(report, model.EntityTypeSection, sec.ID, "upsert_mapping", err)
		return err
	}

	if len(partialErrs) == 0 {
		report.NotesCreated++
	}
	return nil
}

func (s *StudyHubNotionSink) reuploadReusedDocs(
	ctx context.Context,
	coverFallbackBlock map[string]any,
	coverFallbackAlreadyOnPage bool,
	preparedDocs []preparedDocAttachment,
	report *SyncReport,
) ([]any, error) {
	var rebuilt []any
	if coverFallbackBlock != nil && !coverFallbackAlreadyOnPage {
		rebuilt = append(rebuilt, coverFallbackBlock)
	}
	for _, p := range preparedDocs {
		if p.reused {
			fresh, err := s.resolveOrUploadDocument(ctx, p.doc, true, report)
			if err != nil {
				return nil, err
			}
			if fresh.block != nil {
				rebuilt = append(rebuilt, fresh.block)
			}
		} else if p.block != nil {
			rebuilt = append(rebuilt, p.block)
		}
	}
	return rebuilt, nil
}

func (s *StudyHubNotionSink) resolveOrUploadCover(
	ctx context.Context,
	sec model.LessonSection,
	coverDoc *model.LessonDocument,
	storageKey string,
	forceReupload bool,
	report *SyncReport,
) (uploadID string, reused bool, fallbackBlock map[string]any, fallbackMarker string, err error) {
	if !forceReupload {
		if coverDoc != nil {
			if id, ok := s.lookupExistingUploadID(ctx, *coverDoc); ok {
				report.FilesReused++
				return id, true, nil, "", nil
			}
		} else if id, ok := s.uploadCache[storageKey]; ok && id != "" {
			report.FilesReused++
			return id, true, nil, "", nil
		}
	}

	if s.blobStore == nil {
		return "", false, nil, "", errors.New("blob store is nil; cannot read cover image")
	}

	data, err := s.blobStore.Get(ctx, storageKey)
	if err != nil {
		return "", false, nil, "", fmt.Errorf("read cover blob %s: %w", storageKey, err)
	}

	filename := filepath.Base(storageKey)
	if coverDoc != nil && strings.TrimSpace(coverDoc.Filename) != "" {
		filename = coverDoc.Filename
	}

	if int64(len(data)) > s.cfg.MaxFileBytes {
		doc := model.LessonDocument{
			ID:         sec.ID + "-cover",
			SectionID:  sec.ID,
			Filename:   filename,
			StorageKey: storageKey,
			SizeBytes:  int64(len(data)),
		}
		if coverDoc != nil {
			doc = *coverDoc
		}
		report.FilesFallback++
		return "", false, notionOversizedFallbackBlock(doc, int64(len(data)), s.cfg.MaxFileBytes, s.cfg.FallbackBaseURL), oversizedFallbackMarker(doc), nil
	}

	contentType := detectContentType(filename, "image/png")
	uploadID, err = s.client.UploadFile(ctx, filename, contentType, data)
	if err != nil {
		return "", false, nil, "", err
	}

	s.uploadCache[storageKey] = uploadID
	if coverDoc != nil && s.docUploadStore != nil {
		_ = s.docUploadStore.SetDocumentNotionFileUploadID(ctx, coverDoc.ID, uploadID)
	}
	report.FilesUploaded++
	return uploadID, false, nil, "", nil
}

func (s *StudyHubNotionSink) resolveOrUploadDocument(
	ctx context.Context,
	doc model.LessonDocument,
	forceReupload bool,
	report *SyncReport,
) (preparedDocAttachment, error) {
	if !forceReupload {
		if existingID, ok := s.lookupExistingUploadID(ctx, doc); ok {
			report.FilesReused++
			return preparedDocAttachment{
				doc:      doc,
				block:    notionFileUploadBlock(existingID, doc.Filename, doc),
				uploadID: existingID,
				reused:   true,
			}, nil
		}
	}

	if doc.SizeBytes > s.cfg.MaxFileBytes {
		report.FilesFallback++
		return preparedDocAttachment{
			doc:         doc,
			block:       notionOversizedFallbackBlock(doc, doc.SizeBytes, s.cfg.MaxFileBytes, s.cfg.FallbackBaseURL),
			isOversized: true,
			marker:      oversizedFallbackMarker(doc),
		}, nil
	}

	if s.blobStore == nil {
		return preparedDocAttachment{}, errors.New("blob store is nil; cannot read document")
	}

	data, err := s.blobStore.Get(ctx, doc.StorageKey)
	if err != nil {
		return preparedDocAttachment{}, fmt.Errorf("read document blob %s: %w", doc.StorageKey, err)
	}

	if int64(len(data)) > s.cfg.MaxFileBytes {
		report.FilesFallback++
		return preparedDocAttachment{
			doc:         doc,
			block:       notionOversizedFallbackBlock(doc, int64(len(data)), s.cfg.MaxFileBytes, s.cfg.FallbackBaseURL),
			isOversized: true,
			marker:      oversizedFallbackMarker(doc),
		}, nil
	}

	filename := strings.TrimSpace(doc.Filename)
	if filename == "" {
		filename = filepath.Base(doc.StorageKey)
	}
	contentType := detectContentType(filename, "application/pdf")

	uploadID, err := s.client.UploadFile(ctx, filename, contentType, data)
	if err != nil {
		return preparedDocAttachment{}, err
	}

	if doc.StorageKey != "" {
		s.uploadCache[doc.StorageKey] = uploadID
	}
	if s.docUploadStore != nil && doc.ID != "" {
		_ = s.docUploadStore.SetDocumentNotionFileUploadID(ctx, doc.ID, uploadID)
	}

	report.FilesUploaded++
	return preparedDocAttachment{
		doc:      doc,
		block:    notionFileUploadBlock(uploadID, filename, doc),
		uploadID: uploadID,
		reused:   false,
	}, nil
}

func (s *StudyHubNotionSink) lookupExistingUploadID(ctx context.Context, doc model.LessonDocument) (string, bool) {
	if id := strings.TrimSpace(doc.NotionFileUploadID); id != "" {
		return id, true
	}
	if s.docUploadStore != nil && doc.ID != "" {
		if id, err := s.docUploadStore.GetDocumentNotionFileUploadID(ctx, doc.ID); err == nil && strings.TrimSpace(id) != "" {
			return strings.TrimSpace(id), true
		}
	}
	if doc.StorageKey != "" {
		if id, ok := s.uploadCache[doc.StorageKey]; ok && id != "" {
			return id, true
		}
	}
	return "", false
}

func (s *StudyHubNotionSink) persistErrorMapping(
	ctx context.Context,
	entityType model.EntityType,
	entityID string,
	existing *model.NotionSyncMapping,
	dbID string,
	syncErr error,
) {
	pageID := ""
	lastHash := ""
	if existing != nil {
		pageID = existing.NotionPageID
		lastHash = existing.LastSyncedHash
		if existing.NotionDatabaseID != "" {
			dbID = existing.NotionDatabaseID
		}
	}
	_ = s.syncStore.UpsertNotionSyncMapping(ctx, model.NotionSyncMapping{
		EntityType:       entityType,
		EntityID:         entityID,
		NotionPageID:     pageID,
		NotionDatabaseID: dbID,
		LastSyncedHash:   lastHash,
		LastSyncedAt:     s.now(),
		SyncStatus:       model.NotionSyncStatusError,
		LastError:        syncErr.Error(),
	})
}

func (s *StudyHubNotionSink) recordError(report *SyncReport, entityType model.EntityType, entityID, op string, err error) {
	report.Errors = append(report.Errors, EntityError{
		EntityType: entityType,
		EntityID:   entityID,
		Operation:  op,
		Err:        err.Error(),
	})
}
