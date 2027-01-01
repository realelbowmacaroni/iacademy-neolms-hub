package repository

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/model"
)

func TestListEmbeddedMigrations(t *testing.T) {
	files, err := ListEmbeddedMigrations()
	if err != nil {
		t.Fatalf("ListEmbeddedMigrations: %v", err)
	}
	if len(files) == 0 {
		t.Fatalf("expected at least one embedded SQL migration")
	}
	if files[0] != "001_initial_schema.sql" {
		t.Fatalf("first migration = %q, want 001_initial_schema.sql", files[0])
	}
}

func TestNewPostgresRepoRejectsEmptyDSN(t *testing.T) {
	if _, err := NewPostgresRepo(context.Background(), "   "); err == nil {
		t.Fatalf("expected error for empty DATABASE_URL")
	}
}

func TestEscapeILIKEPattern(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"CS101", "CS101"},
		{"100%_complete", `100\%\_complete`},
		{`path\to\file`, `path\\to\\file`},
		{`\%_`, `\\\%\_`},
	}
	for _, tc := range cases {
		if got := escapeILIKEPattern(tc.in); got != tc.want {
			t.Fatalf("escapeILIKEPattern(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestPostgresRepoIntegration exercises migrations, atomic snapshot caching,
// hash loading, notion_sync_map, and scrape_runs against a real PostgreSQL
// instance when TEST_DATABASE_URL is configured.
func TestPostgresRepoIntegration(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("TEST_DATABASE_URL"))
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping live PostgreSQL integration test")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	repo, err := NewPostgresRepo(ctx, dsn)
	if err != nil {
		t.Fatalf("NewPostgresRepo: %v", err)
	}
	defer repo.Close()

	if err := repo.Migrate(ctx); err != nil {
		t.Fatalf("Migrate (1st pass): %v", err)
	}
	if err := repo.Migrate(ctx); err != nil {
		t.Fatalf("Migrate (idempotent 2nd pass): %v", err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	due := now.Add(48 * time.Hour)
	snap := model.Snapshot{
		ScrapedAt: now,
		Courses: []model.Course{
			{ID: "test-c1", RawTitle: "CS101-Term2-SY25-26", Code: "CS101", Term: "Term2-SY25-26", URL: "https://lms.example/student_class/show/test-c1", IsActive: true},
		},
		Lessons: []model.Lesson{
			{ID: "test-l1", CourseID: "test-c1", Title: "Week 1", Position: 1, URL: "https://lms.example/student_lesson/show/test-c1?lesson_id=test-l1"},
		},
		Sections: []model.LessonSection{
			{ID: "test-s1", LessonID: "test-l1", Title: "Intro", Position: 1, URL: "https://lms.example/student_lesson/show/test-c1?lesson_id=test-l1&section_id=test-s1", ContentKind: model.ContentKindHTML, BodyMarkdown: "Hello"},
		},
		Assessments: []model.Assessment{
			{ID: "test-a1", CourseID: "test-c1", Kind: model.AssessmentKindDropbox, Title: "Lab 1", URL: "https://lms.example/student_dropbox_assignment/show/test-a1", DueAt: &due, DueHasTime: true, SubmissionStatus: model.SubmissionStatusPending},
		},
	}

	diff := model.NewDiffEngine()
	diff.StampHashes(&snap)

	runID, err := repo.StartScrapeRun(ctx, model.ScrapeTriggerManual, now)
	if err != nil {
		t.Fatalf("StartScrapeRun: %v", err)
	}
	if err := repo.SaveSnapshot(ctx, snap); err != nil {
		t.Fatalf("SaveSnapshot: %v", err)
	}
	if err := repo.FinishScrapeRun(ctx, runID, model.ScrapeRunStatusOK, time.Now().UTC(), model.DiffSummary{CoursesAdded: 1}, ""); err != nil {
		t.Fatalf("FinishScrapeRun: %v", err)
	}

	hashes, err := repo.LoadEntityHashes(ctx)
	if err != nil {
		t.Fatalf("LoadEntityHashes: %v", err)
	}
	if hashes[model.EntityKey{Type: model.EntityTypeCourse, ID: "test-c1"}] != snap.Courses[0].ContentHash {
		t.Fatalf("loaded course hash mismatch")
	}

	if err := repo.UpsertNotionSyncMapping(ctx, model.NotionSyncMapping{
		EntityType:       model.EntityTypeCourse,
		EntityID:         "test-c1",
		NotionPageID:     "page-1",
		NotionDatabaseID: "db-1",
		LastSyncedHash:   snap.Courses[0].ContentHash,
		SyncStatus:       model.NotionSyncStatusSynced,
	}); err != nil {
		t.Fatalf("UpsertNotionSyncMapping: %v", err)
	}
	gotMap, err := repo.GetNotionSyncMapping(ctx, model.EntityTypeCourse, "test-c1")
	if err != nil || gotMap == nil || gotMap.NotionPageID != "page-1" {
		t.Fatalf("GetNotionSyncMapping = %+v, err=%v", gotMap, err)
	}

	t.Run("AtomicRollbackOnInvalidLessonCourseID", func(t *testing.T) {
		badSnap := model.Snapshot{
			ScrapedAt: now.Add(time.Minute),
			Courses: []model.Course{
				{
					ID:       "test-rollback-c1",
					RawTitle: "ROLLBACK101-Term2-SY25-26",
					Code:     "ROLLBACK101",
					Term:     "Term2-SY25-26",
					URL:      "https://lms.example/student_class/show/test-rollback-c1",
					IsActive: true,
				},
			},
			Lessons: []model.Lesson{
				{
					ID:       "test-rollback-l1",
					CourseID: "nonexistent-course-id",
					Title:    "Orphan Lesson",
					Position: 1,
					URL:      "https://lms.example/student_lesson/show/nonexistent?lesson_id=test-rollback-l1",
				},
			},
		}
		diff.StampHashes(&badSnap)

		if err := repo.SaveSnapshot(ctx, badSnap); err == nil {
			t.Fatalf("expected SaveSnapshot to fail on lesson referencing nonexistent course_id, got nil")
		}

		// Verify the earlier course write in the failed snapshot was rolled back,
		// while previously committed data remains intact.
		courses, err := repo.ListCourses(ctx, false)
		if err != nil {
			t.Fatalf("ListCourses after rollback: %v", err)
		}
		var foundOriginal, foundRolledBack bool
		for _, c := range courses {
			switch c.ID {
			case "test-c1":
				foundOriginal = true
				if c.ContentHash != snap.Courses[0].ContentHash {
					t.Fatalf("previously committed course hash changed: got %q, want %q", c.ContentHash, snap.Courses[0].ContentHash)
				}
			case "test-rollback-c1":
				foundRolledBack = true
			}
		}
		if foundRolledBack {
			t.Fatalf("course test-rollback-c1 was persisted despite SaveSnapshot error; expected atomic rollback")
		}
		if !foundOriginal {
			t.Fatalf("previously committed course test-c1 missing after failed SaveSnapshot")
		}

		afterHashes, err := repo.LoadEntityHashes(ctx)
		if err != nil {
			t.Fatalf("LoadEntityHashes after rollback: %v", err)
		}
		if _, exists := afterHashes[model.EntityKey{Type: model.EntityTypeCourse, ID: "test-rollback-c1"}]; exists {
			t.Fatalf("rolled-back course hash unexpectedly present in LoadEntityHashes")
		}
		if _, exists := afterHashes[model.EntityKey{Type: model.EntityTypeLesson, ID: "test-rollback-l1"}]; exists {
			t.Fatalf("failed lesson hash unexpectedly present in LoadEntityHashes")
		}
		if afterHashes[model.EntityKey{Type: model.EntityTypeCourse, ID: "test-c1"}] != snap.Courses[0].ContentHash {
			t.Fatalf("previously committed course hash mismatch after rollback")
		}
		if afterHashes[model.EntityKey{Type: model.EntityTypeLesson, ID: "test-l1"}] != snap.Lessons[0].ContentHash {
			t.Fatalf("previously committed lesson hash mismatch after rollback")
		}
		if afterHashes[model.EntityKey{Type: model.EntityTypeSection, ID: "test-s1"}] != snap.Sections[0].ContentHash {
			t.Fatalf("previously committed section hash mismatch after rollback")
		}
		if afterHashes[model.EntityKey{Type: model.EntityTypeAssessment, ID: "test-a1"}] != snap.Assessments[0].ContentHash {
			t.Fatalf("previously committed assessment hash mismatch after rollback")
		}
	})

	t.Run("DocumentUpsertRetainsNotionFileUploadID", func(t *testing.T) {
		const (
			docID          = "test-doc-1"
			notionUploadID = "notion-file-upload-abc123"
		)

		pageCount := 12
		initialDocSnap := model.Snapshot{
			ScrapedAt: now.Add(2 * time.Minute),
			Documents: []model.LessonDocument{
				{
					ID:                 docID,
					SectionID:          "test-s1",
					NEOFileID:          "neo-file-101",
					Filename:           "week1-slides.pdf",
					Source:             model.DocumentSourceFlowPaperPDF,
					SourceURL:          "https://lms.example/files/101",
					PageCount:          &pageCount,
					StorageKey:         "pdfs/aa/aabbcc.pdf",
					SizeBytes:          12345,
					SHA256:             "aabbcc112233",
					NotionFileUploadID: notionUploadID,
					DiscoveredAt:       now.Add(2 * time.Minute),
				},
			},
		}
		if err := repo.SaveSnapshot(ctx, initialDocSnap); err != nil {
			t.Fatalf("SaveSnapshot (initial document): %v", err)
		}

		docs, err := repo.ListDocumentsBySection(ctx, "test-s1")
		if err != nil {
			t.Fatalf("ListDocumentsBySection (initial): %v", err)
		}
		var found *model.LessonDocument
		for i := range docs {
			if docs[i].ID == docID {
				found = &docs[i]
				break
			}
		}
		if found == nil {
			t.Fatalf("document %q not found after initial SaveSnapshot", docID)
		}
		if found.NotionFileUploadID != notionUploadID {
			t.Fatalf("initial NotionFileUploadID = %q, want %q", found.NotionFileUploadID, notionUploadID)
		}

		// Re-scrape the same document with an empty incoming NotionFileUploadID.
		rescrapeDocSnap := model.Snapshot{
			ScrapedAt: now.Add(3 * time.Minute),
			Documents: []model.LessonDocument{
				{
					ID:                 docID,
					SectionID:          "test-s1",
					NEOFileID:          "neo-file-101",
					Filename:           "week1-slides-rescraped.pdf",
					Source:             model.DocumentSourceFlowPaperPDF,
					SourceURL:          "https://lms.example/files/101",
					NotionFileUploadID: "",
				},
			},
		}
		if err := repo.SaveSnapshot(ctx, rescrapeDocSnap); err != nil {
			t.Fatalf("SaveSnapshot (re-scrape document with empty NotionFileUploadID): %v", err)
		}

		docsAfter, err := repo.ListDocumentsBySection(ctx, "test-s1")
		if err != nil {
			t.Fatalf("ListDocumentsBySection (after re-scrape): %v", err)
		}
		var foundAfter *model.LessonDocument
		for i := range docsAfter {
			if docsAfter[i].ID == docID {
				foundAfter = &docsAfter[i]
				break
			}
		}
		if foundAfter == nil {
			t.Fatalf("document %q not found after re-scrape SaveSnapshot", docID)
		}
		if foundAfter.NotionFileUploadID != notionUploadID {
			t.Fatalf("NotionFileUploadID after empty-ID re-scrape = %q, want %q", foundAfter.NotionFileUploadID, notionUploadID)
		}
		if foundAfter.Filename != "week1-slides-rescraped.pdf" {
			t.Fatalf("Filename after re-scrape = %q, want %q", foundAfter.Filename, "week1-slides-rescraped.pdf")
		}

		// Explicitly update and read back via DocumentUploadStore methods.
		const updatedUploadID = "notion-file-upload-updated-999"
		if err := repo.SetDocumentNotionFileUploadID(ctx, docID, updatedUploadID); err != nil {
			t.Fatalf("SetDocumentNotionFileUploadID: %v", err)
		}
		gotUploadID, err := repo.GetDocumentNotionFileUploadID(ctx, docID)
		if err != nil {
			t.Fatalf("GetDocumentNotionFileUploadID: %v", err)
		}
		if gotUploadID != updatedUploadID {
			t.Fatalf("GetDocumentNotionFileUploadID = %q, want %q", gotUploadID, updatedUploadID)
		}
		missingUploadID, err := repo.GetDocumentNotionFileUploadID(ctx, "nonexistent-doc-id")
		if err != nil || missingUploadID != "" {
			t.Fatalf("GetDocumentNotionFileUploadID(missing) = (%q, %v), want (\"\", nil)", missingUploadID, err)
		}
	})

	t.Run("QueryStoreReadAndSearch", func(t *testing.T) {
		if err := repo.Ping(ctx); err != nil {
			t.Fatalf("Ping: %v", err)
		}
		if c, err := repo.GetCourse(ctx, "test-c1"); err != nil || c.ID != "test-c1" {
			t.Fatalf("GetCourse(test-c1) = (%+v, %v)", c, err)
		}
		if _, err := repo.GetCourse(ctx, "missing-course"); !errors.Is(err, ErrNotFound) || !errors.Is(err, model.ErrNotFound) {
			t.Fatalf("GetCourse(missing) err = %v, want ErrNotFound", err)
		}
		if l, err := repo.GetLesson(ctx, "test-l1"); err != nil || l.ID != "test-l1" {
			t.Fatalf("GetLesson(test-l1) = (%+v, %v)", l, err)
		}
		if _, err := repo.GetLesson(ctx, "missing-lesson"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("GetLesson(missing) err = %v, want ErrNotFound", err)
		}
		if s, err := repo.GetSection(ctx, "test-s1"); err != nil || s.ID != "test-s1" {
			t.Fatalf("GetSection(test-s1) = (%+v, %v)", s, err)
		}
		if _, err := repo.GetSection(ctx, "missing-section"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("GetSection(missing) err = %v, want ErrNotFound", err)
		}
		if d, err := repo.GetDocument(ctx, "test-doc-1"); err != nil || d.ID != "test-doc-1" {
			t.Fatalf("GetDocument(test-doc-1) = (%+v, %v)", d, err)
		}
		if _, err := repo.GetDocument(ctx, "missing-doc"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("GetDocument(missing) err = %v, want ErrNotFound", err)
		}
		if a, err := repo.GetAssessment(ctx, "test-a1"); err != nil || a.ID != "test-a1" {
			t.Fatalf("GetAssessment(test-a1) = (%+v, %v)", a, err)
		}
		if _, err := repo.GetAssessment(ctx, "missing-assessment"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("GetAssessment(missing) err = %v, want ErrNotFound", err)
		}

		results, err := repo.Search(ctx, "CS101", 10)
		if err != nil {
			t.Fatalf("Search(CS101): %v", err)
		}
		if len(results.Courses) == 0 {
			t.Fatalf("Search(CS101) returned no courses")
		}

		runs, err := repo.ListScrapeRuns(ctx, 5)
		if err != nil {
			t.Fatalf("ListScrapeRuns: %v", err)
		}
		if len(runs) == 0 {
			t.Fatalf("ListScrapeRuns returned empty slice")
		}
	})
}
