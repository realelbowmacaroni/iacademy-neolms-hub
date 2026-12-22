package sink

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/model"
	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/repository"
)

// inMemorySyncStore implements repository.NotionSyncStore + DocumentUploadStore for tests.
type inMemorySyncStore struct {
	mu       sync.Mutex
	mappings map[model.EntityKey]model.NotionSyncMapping
	uploads  map[string]string
}

func newInMemorySyncStore() *inMemorySyncStore {
	return &inMemorySyncStore{
		mappings: make(map[model.EntityKey]model.NotionSyncMapping),
		uploads:  make(map[string]string),
	}
}

func (s *inMemorySyncStore) UpsertNotionSyncMapping(_ context.Context, m model.NotionSyncMapping) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mappings[model.EntityKey{Type: m.EntityType, ID: m.EntityID}] = m
	return nil
}

func (s *inMemorySyncStore) GetNotionSyncMapping(_ context.Context, entityType model.EntityType, entityID string) (*model.NotionSyncMapping, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.mappings[model.EntityKey{Type: entityType, ID: entityID}]
	if !ok {
		return nil, nil
	}
	cp := m
	return &cp, nil
}

func (s *inMemorySyncStore) ListNotionSyncMappings(_ context.Context, entityType model.EntityType) ([]model.NotionSyncMapping, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []model.NotionSyncMapping
	for _, m := range s.mappings {
		if entityType == "" || m.EntityType == entityType {
			out = append(out, m)
		}
	}
	return out, nil
}

func (s *inMemorySyncStore) SetDocumentNotionFileUploadID(_ context.Context, documentID, uploadID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.uploads[documentID] = uploadID
	return nil
}

func (s *inMemorySyncStore) GetDocumentNotionFileUploadID(_ context.Context, documentID string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.uploads[documentID], nil
}

// fakeNotionPage holds the stateful representation of a page inside fakeNotionServer.
type fakeNotionPage struct {
	ID         string
	DatabaseID string
	TemplateID string
	Properties map[string]any
	Cover      *PageCover
	Children   []any
}

type fakeFileUpload struct {
	ID          string
	Filename    string
	ContentType string
	Data        []byte
	Sent        bool
}

// fakeNotionServer is a stateful httptest.Server emulating Notion's Pages, Blocks, and File Uploads APIs.
type fakeNotionServer struct {
	t      *testing.T
	server *httptest.Server

	mu             sync.Mutex
	nextPageNum    int
	nextUploadNum  int
	pages          map[string]*fakeNotionPage
	uploads        map[string]*fakeFileUpload
	createCalls    int
	updateCalls    int
	appendCalls    int
	uploadCalls    int
	schemaCalls    int
	customHook     func(r *http.Request) (handled bool, status int, body string, headers map[string]string)
}

func newFakeNotionServer(t *testing.T) *fakeNotionServer {
	t.Helper()
	f := &fakeNotionServer{
		t:       t,
		pages:   make(map[string]*fakeNotionPage),
		uploads: make(map[string]*fakeFileUpload),
	}
	f.server = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeNotionServer) resetCounts() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createCalls = 0
	f.updateCalls = 0
	f.appendCalls = 0
	f.uploadCalls = 0
}

func (f *fakeNotionServer) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	hook := f.customHook
	f.mu.Unlock()

	if hook != nil {
		if handled, status, body, headers := hook(r); handled {
			for k, v := range headers {
				w.Header().Set(k, v)
			}
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
			return
		}
	}

	// Guard: StudyHubNotionSink must NEVER modify Notion database schemas.
	if strings.HasPrefix(r.URL.Path, "/v1/databases") {
		f.mu.Lock()
		f.schemaCalls++
		f.mu.Unlock()
		f.t.Errorf("unexpected schema/database mutation call: %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}

	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/v1/pages":
		var req CreatePageRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		// Guard: Notion rejects children when template_id is passed.
		if req.Template != nil && len(req.Children) > 0 {
			f.t.Errorf("POST /v1/pages sent both template (%s) and %d children", req.Template.TemplateID, len(req.Children))
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"code":"validation_error","message":"cannot combine template with children"}`))
			return
		}

		f.mu.Lock()
		f.createCalls++
		f.nextPageNum++
		pageID := fmt.Sprintf("notion-page-%d", f.nextPageNum)
		propsCopy := make(map[string]any, len(req.Properties))
		for k, v := range req.Properties {
			propsCopy[k] = v
		}
		var tplID string
		if req.Template != nil {
			tplID = req.Template.TemplateID
		}
		f.pages[pageID] = &fakeNotionPage{
			ID:         pageID,
			DatabaseID: req.Parent.DatabaseID,
			TemplateID: tplID,
			Properties: propsCopy,
			Cover:      req.Cover,
			Children:   append([]any(nil), req.Children...),
		}
		f.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"id":%q,"url":"https://notion.so/%s"}`, pageID, pageID)

	case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/v1/pages/"):
		pageID := strings.TrimPrefix(r.URL.Path, "/v1/pages/")
		var req UpdatePageRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.updateCalls++
		page, ok := f.pages[pageID]
		if !ok {
			f.mu.Unlock()
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"code":"object_not_found","message":"page not found"}`))
			return
		}
		for k, v := range req.Properties {
			page.Properties[k] = v
		}
		if req.Cover != nil {
			page.Cover = req.Cover
		}
		f.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"id":%q}`, pageID)

	case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/v1/blocks/") && strings.HasSuffix(r.URL.Path, "/children"):
		pageID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/blocks/"), "/children")
		var payload struct {
			Children []any `json:"children"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.appendCalls++
		page, ok := f.pages[pageID]
		if !ok {
			f.mu.Unlock()
			w.WriteHeader(http.StatusNotFound)
			return
		}
		page.Children = append(page.Children, payload.Children...)
		f.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"results":[]}`))

	case r.Method == http.MethodPost && r.URL.Path == "/v1/file_uploads":
		var req CreateFileUploadRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.uploadCalls++
		f.nextUploadNum++
		uploadID := fmt.Sprintf("upload-%d", f.nextUploadNum)
		f.uploads[uploadID] = &fakeFileUpload{
			ID:          uploadID,
			Filename:    req.Filename,
			ContentType: req.ContentType,
		}
		f.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"id":%q,"status":"pending"}`, uploadID)

	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/v1/file_uploads/") && strings.HasSuffix(r.URL.Path, "/send"):
		uploadID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/file_uploads/"), "/send")
		if err := r.ParseMultipartForm(10 << 20); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		file, _, err := r.FormFile("file")
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		data, _ := io.ReadAll(file)
		_ = file.Close()

		f.mu.Lock()
		u, ok := f.uploads[uploadID]
		if !ok {
			f.mu.Unlock()
			w.WriteHeader(http.StatusNotFound)
			return
		}
		u.Data = data
		u.Sent = true
		f.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"id":%q,"status":"uploaded"}`, uploadID)

	default:
		f.t.Errorf("unhandled fake notion request: %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}
}

func newTestStudyHubSink(t *testing.T, srv *fakeNotionServer, store *inMemorySyncStore, blobStore repository.BlobStore, mutate func(*StudyHubConfig)) *StudyHubNotionSink {
	t.Helper()
	cfg := StudyHubConfig{
		Token:              "test-notion-token",
		APIBaseURL:         srv.server.URL,
		LearningTopicsDBID: "db-learning-topics",
		SchoolPlannerDBID:  "db-school-planner",
		NotesDBID:          "db-notes",
		CourseTemplateID:   "tpl-course-1",
		ActiveSemester:     "SM 2",
		TermMap: map[string]string{
			"Term1": "SM 1",
			"Term2": "SM 2",
			"Term3": "SM 3",
		},
		MaxFileBytes:    1024, // small cap for fast oversized fallback tests
		FallbackBaseURL: "https://neolms.tailnet.ts.net",
		MaxRetries:      2,
		BaseBackoff:     5 * time.Millisecond,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	s, err := NewStudyHubNotionSink(cfg, store, blobStore)
	if err != nil {
		t.Fatalf("NewStudyHubNotionSink: %v", err)
	}
	return s
}

func buildSyntheticSnapshot(t *testing.T, blobStore repository.BlobStore) model.Snapshot {
	t.Helper()
	ctx := context.Background()
	loc := model.ManilaLocation()

	imgMeta, err := blobStore.Put(ctx, []byte("fake-png-bytes"), ".png")
	if err != nil {
		t.Fatalf("put cover blob: %v", err)
	}
	pdfMeta, err := blobStore.Put(ctx, []byte("%PDF-1.7 week1 slides"), ".pdf")
	if err != nil {
		t.Fatalf("put pdf blob: %v", err)
	}

	dateOnlyDue := time.Date(2026, 5, 2, 0, 0, 0, 0, loc)
	timedDue := time.Date(2026, 6, 13, 14, 30, 0, 0, loc)
	quizOpens := time.Date(2026, 6, 15, 9, 0, 0, 0, loc)
	quizDue := time.Date(2026, 6, 15, 11, 0, 0, 0, loc)
	timer := 45

	snap := model.Snapshot{
		ScrapedAt: time.Date(2026, 5, 1, 10, 0, 0, 0, loc),
		Courses: []model.Course{
			{
				ID:       "course-cs101",
				RawTitle: "CS101-COURSE-Term2-SY25-26 (SAT-0900)",
				Code:     "CS101",
				Term:     "Term2-SY25-26",
				Schedule: "SAT-0900",
				URL:      "https://iacademy-college.neolms.com/student_class/show/course-cs101",
				IsActive: true,
			},
			{
				ID:       "course-opmanual",
				RawTitle: "Operation Manual 2025",
				Code:     "OPMAN",
				Term:     "",
				URL:      "https://iacademy-college.neolms.com/student_class/show/course-opmanual",
				IsActive: true,
			},
			{
				ID:       "course-gch",
				RawTitle: "GCH - Guidance Counseling Hub",
				Code:     "GCH",
				Term:     "Term2-SY25-26",
				URL:      "https://iacademy-college.neolms.com/student_class/show/course-gch",
				IsActive: true,
			},
			{
				ID:       "course-old",
				RawTitle: "CS100-INTRO-Term1-SY24-25",
				Code:     "CS100",
				Term:     "Term1-SY24-25",
				URL:      "https://iacademy-college.neolms.com/student_class/show/course-old",
				IsActive: false,
			},
		},
		Lessons: []model.Lesson{
			{
				ID:       "lesson-1",
				CourseID: "course-cs101",
				Title:    "1. Week 1 - Foundations",
				Position: 1,
				URL:      "https://iacademy-college.neolms.com/student_lesson/show/course-cs101?lesson_id=lesson-1",
			},
		},
		Sections: []model.LessonSection{
			{
				ID:                   "sec-1",
				LessonID:             "lesson-1",
				Title:                "1.1 Intro Slides",
				Position:             1,
				URL:                  "https://iacademy-college.neolms.com/student_lesson/show/course-cs101?lesson_id=lesson-1&section_id=sec-1",
				ContentKind:          model.ContentKindFlowPaperPDF,
				BodyMarkdown:         "Welcome to CS101.\n\nReview the attached slides.",
				Links:                []model.Link{{Text: "Syllabus", URL: "https://example.edu/syllabus"}},
				CoverImageStorageKey: imgMeta.StorageKey,
			},
			{
				ID:                 "sec-quiz-link",
				LessonID:           "lesson-1",
				Title:              "Quiz 1 Link",
				Position:           2,
				URL:                "https://iacademy-college.neolms.com/student_quiz_assignment/show/assess-quiz",
				ContentKind:        model.ContentKindAssessmentLink,
				LinkedAssessmentID: "assess-quiz",
			},
		},
		Documents: []model.LessonDocument{
			{
				ID:         "doc-img-1",
				SectionID:  "sec-1",
				Filename:   "cover.png",
				Source:     model.DocumentSourceInlineImage,
				StorageKey: imgMeta.StorageKey,
				SizeBytes:  imgMeta.SizeBytes,
				SHA256:     imgMeta.SHA256,
			},
			{
				ID:         "doc-pdf-1",
				SectionID:  "sec-1",
				Filename:   "week1.pdf",
				Source:     model.DocumentSourceFlowPaperPDF,
				StorageKey: pdfMeta.StorageKey,
				SizeBytes:  pdfMeta.SizeBytes,
				SHA256:     pdfMeta.SHA256,
			},
		},
		Assessments: []model.Assessment{
			{
				ID:               "assess-dateonly",
				CourseID:         "course-cs101",
				Kind:             model.AssessmentKindDropbox,
				Category:         "Performance Task",
				Title:            "Lab 1: Shell Basics",
				URL:              "https://iacademy-college.neolms.com/student_dropbox_assignment/show/assess-dateonly",
				DueAt:            &dateOnlyDue,
				DueHasTime:       false,
				SubmissionStatus: model.SubmissionStatusPending,
			},
			{
				ID:               "assess-timed-submitted",
				CourseID:         "course-cs101",
				Kind:             model.AssessmentKindFreeform,
				Category:         "Assignment",
				Title:            "Lab 2: Algorithms",
				URL:              "https://iacademy-college.neolms.com/student_freeform_assignment/show/assess-timed-submitted",
				DueAt:            &timedDue,
				DueHasTime:       true,
				SubmissionStatus: model.SubmissionStatusSubmitted,
			},
			{
				ID:               "assess-quiz",
				CourseID:         "course-cs101",
				Kind:             model.AssessmentKindQuiz,
				Category:         "Quiz",
				Title:            "Quiz 1: Data Structures",
				URL:              "https://iacademy-college.neolms.com/student_quiz_assignment/show/assess-quiz",
				OpensAt:          &quizOpens,
				DueAt:            &quizDue,
				DueHasTime:       true,
				TimerMinutes:     &timer,
				SubmissionStatus: model.SubmissionStatusPending,
			},
			{
				ID:               "assess-opmanual",
				CourseID:         "course-opmanual",
				Kind:             model.AssessmentKindOffline,
				Title:            "Manual Ack",
				SubmissionStatus: model.SubmissionStatusPending,
			},
		},
	}

	model.NewDiffEngine().StampHashes(&snap)
	return snap
}

func TestStudyHubNotionSink_FirstSyncAndIdempotentSecondSync(t *testing.T) {
	srv := newFakeNotionServer(t)
	store := newInMemorySyncStore()
	blobStore, err := repository.NewLocalBlobStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewLocalBlobStore: %v", err)
	}

	sink := newTestStudyHubSink(t, srv, store, blobStore, nil)
	snap := buildSyntheticSnapshot(t, blobStore)

	// --- First sync ---
	report, err := sink.Sync(context.Background(), snap, model.SnapshotDiff{})
	if err != nil {
		t.Fatalf("first Sync: %v", err)
	}
	if report.CoursesCreated != 1 || report.CoursesSkipped != 3 {
		t.Fatalf("courses report = created:%d skipped:%d, want 1/3", report.CoursesCreated, report.CoursesSkipped)
	}
	if report.AssessmentsCreated != 3 || report.AssessmentsSkipped != 1 {
		t.Fatalf("assessments report = created:%d skipped:%d, want 3/1", report.AssessmentsCreated, report.AssessmentsSkipped)
	}
	if report.NotesCreated != 1 || report.NotesSkipped != 1 {
		t.Fatalf("notes report = created:%d skipped:%d, want 1/1", report.NotesCreated, report.NotesSkipped)
	}
	if report.FilesUploaded != 2 {
		t.Fatalf("FilesUploaded = %d, want 2 (cover + pdf)", report.FilesUploaded)
	}
	if srv.schemaCalls != 0 {
		t.Fatalf("schemaCalls = %d, want 0", srv.schemaCalls)
	}

	// Verify course page used template_id, NO children, Semester=SM 2, and public-domain Wikimedia cover.
	courseMap, _ := store.GetNotionSyncMapping(context.Background(), model.EntityTypeCourse, "course-cs101")
	if courseMap == nil || courseMap.NotionPageID == "" {
		t.Fatal("missing course-cs101 mapping")
	}
	coursePage := srv.pages[courseMap.NotionPageID]
	if coursePage.TemplateID != "tpl-course-1" {
		t.Fatalf("course TemplateID = %q, want tpl-course-1", coursePage.TemplateID)
	}
	if len(coursePage.Children) != 0 {
		t.Fatalf("course Children len = %d, want 0", len(coursePage.Children))
	}
	if coursePage.Cover == nil || coursePage.Cover.External == nil ||
		!strings.HasPrefix(coursePage.Cover.External.URL, "https://upload.wikimedia.org/wikipedia/commons/") {
		t.Fatalf("expected curated Wikimedia/NASA public-domain cover, got %+v", coursePage.Cover)
	}
	semProp := coursePage.Properties["Semester"].(map[string]any)["select"].(map[string]any)["name"]
	if semProp != "SM 2" {
		t.Fatalf("Semester = %v, want SM 2", semProp)
	}

	// Verify date-only assessment (no time, Done? omitted).
	dateOnlyMap, _ := store.GetNotionSyncMapping(context.Background(), model.EntityTypeAssessment, "assess-dateonly")
	dateOnlyPage := srv.pages[dateOnlyMap.NotionPageID]
	dateOnlyVal := dateOnlyPage.Properties["Due Date"].(map[string]any)["date"].(map[string]any)
	if dateOnlyVal["start"] != "2026-05-02" {
		t.Fatalf("date-only start = %v, want 2026-05-02", dateOnlyVal["start"])
	}
	if _, hasEnd := dateOnlyVal["end"]; hasEnd {
		t.Fatalf("date-only should not have end, got %v", dateOnlyVal["end"])
	}
	if _, hasDone := dateOnlyPage.Properties["Done?"]; hasDone {
		t.Fatalf("pending assessment must omit Done?, got %v", dateOnlyPage.Properties["Done?"])
	}

	// Verify timed submitted assessment (+08:00, Done?: true).
	timedMap, _ := store.GetNotionSyncMapping(context.Background(), model.EntityTypeAssessment, "assess-timed-submitted")
	timedPage := srv.pages[timedMap.NotionPageID]
	timedVal := timedPage.Properties["Due Date"].(map[string]any)["date"].(map[string]any)
	if timedVal["start"] != "2026-06-13T14:30:00+08:00" {
		t.Fatalf("timed start = %v, want 2026-06-13T14:30:00+08:00", timedVal["start"])
	}
	doneVal := timedPage.Properties["Done?"].(map[string]any)["checkbox"]
	if doneVal != true {
		t.Fatalf("submitted assessment Done? = %v, want true", doneVal)
	}

	// Verify quiz window (start -> end in +08:00).
	quizMap, _ := store.GetNotionSyncMapping(context.Background(), model.EntityTypeAssessment, "assess-quiz")
	quizPage := srv.pages[quizMap.NotionPageID]
	quizDateVal := quizPage.Properties["Due Date"].(map[string]any)["date"].(map[string]any)
	if quizDateVal["start"] != "2026-06-15T09:00:00+08:00" || quizDateVal["end"] != "2026-06-15T11:00:00+08:00" {
		t.Fatalf("quiz Due Date = %+v, want 09:00 -> 11:00 +08:00", quizDateVal)
	}

	// Verify note page has file_upload cover and file block, and upload IDs persisted.
	secMap, _ := store.GetNotionSyncMapping(context.Background(), model.EntityTypeSection, "sec-1")
	secPage := srv.pages[secMap.NotionPageID]
	if secPage.Cover == nil || secPage.Cover.Type != "file_upload" || secPage.Cover.FileUpload == nil {
		t.Fatalf("expected file_upload cover on notes page, got %+v", secPage.Cover)
	}
	if id, _ := store.GetDocumentNotionFileUploadID(context.Background(), "doc-pdf-1"); id == "" {
		t.Fatal("expected doc-pdf-1 notion_file_upload_id to be persisted")
	}

	// --- Second identical sync: ZERO Notion writes ---
	srv.resetCounts()
	report2, err := sink.Sync(context.Background(), snap, model.SnapshotDiff{})
	if err != nil {
		t.Fatalf("second Sync: %v", err)
	}
	if srv.createCalls != 0 || srv.updateCalls != 0 || srv.appendCalls != 0 || srv.uploadCalls != 0 {
		t.Fatalf("expected zero Notion writes on identical second sync, got create=%d update=%d append=%d upload=%d",
			srv.createCalls, srv.updateCalls, srv.appendCalls, srv.uploadCalls)
	}
	if report2.CoursesCreated != 0 || report2.AssessmentsCreated != 0 || report2.NotesCreated != 0 {
		t.Fatalf("expected zero creations on second sync, got %+v", report2)
	}
}

func TestStudyHubNotionSink_ChangedDeadlineAndPreserveManualEdits(t *testing.T) {
	srv := newFakeNotionServer(t)
	store := newInMemorySyncStore()
	blobStore, _ := repository.NewLocalBlobStore(t.TempDir())
	sink := newTestStudyHubSink(t, srv, store, blobStore, nil)
	snap := buildSyntheticSnapshot(t, blobStore)

	if _, err := sink.Sync(context.Background(), snap, model.SnapshotDiff{}); err != nil {
		t.Fatalf("initial Sync: %v", err)
	}

	// Simulate manual user edits in Notion across all 3 databases!
	courseMap, _ := store.GetNotionSyncMapping(context.Background(), model.EntityTypeCourse, "course-cs101")
	coursePage := srv.pages[courseMap.NotionPageID]
	coursePage.Properties["color code"] = map[string]any{"select": map[string]any{"name": "Blue"}}
	coursePage.Properties["Self Study"] = map[string]any{"checkbox": true}
	coursePage.Cover = &PageCover{Type: "external", External: &ExternalFile{URL: "https://example.com/my-custom-cover.jpg"}}

	assessMap, _ := store.GetNotionSyncMapping(context.Background(), model.EntityTypeAssessment, "assess-dateonly")
	assessPage := srv.pages[assessMap.NotionPageID]
	assessPage.Properties["Done?"] = map[string]any{"checkbox": true} // user manually checked Done?
	assessPage.Properties["Tags"] = map[string]any{"multi_select": []map[string]any{{"name": "High Priority"}}}
	assessPage.Properties["Module"] = map[string]any{"select": map[string]any{"name": "Week 1"}}
	assessPage.Children = append(assessPage.Children, map[string]any{"type": "paragraph", "text": "My manual study notes"})

	secMap, _ := store.GetNotionSyncMapping(context.Background(), model.EntityTypeSection, "sec-1")
	secPage := srv.pages[secMap.NotionPageID]
	secPage.Properties["Tags"] = map[string]any{"multi_select": []map[string]any{{"name": "Midterm"}}}
	secPage.Properties["next review"] = map[string]any{"date": map[string]any{"start": "2026-05-10"}}
	secPage.Cover = &PageCover{Type: "external", External: &ExternalFile{URL: "https://example.com/user-note-cover.jpg"}}
	origNoteChildren := len(secPage.Children)

	// Mutate course title, assessment deadline (still pending!), and section title.
	loc := model.ManilaLocation()
	newDue := time.Date(2026, 5, 5, 23, 59, 0, 0, loc)
	snap.Courses[0].RawTitle = "CS101-COURSE-Term2-SY25-26 (SAT-1000)"
	snap.Assessments[0].DueAt = &newDue
	snap.Assessments[0].DueHasTime = true
	snap.Assessments[0].SubmissionStatus = model.SubmissionStatusPending
	snap.Sections[0].Title = "1.1 Intro Slides (Updated)"
	model.NewDiffEngine().StampHashes(&snap)

	srv.resetCounts()
	report, err := sink.Sync(context.Background(), snap, model.SnapshotDiff{})
	if err != nil {
		t.Fatalf("update Sync: %v", err)
	}
	if srv.createCalls != 0 {
		t.Fatalf("createCalls = %d, want 0 (must update in-place, never duplicate)", srv.createCalls)
	}
	if report.CoursesUpdated != 1 || report.AssessmentsUpdated != 1 || report.NotesUpdated != 1 {
		t.Fatalf("expected 1 update each, got %+v", report)
	}

	// Verify deadline updated AND user-owned Done?/Tags/Module/body preserved!
	gotDue := assessPage.Properties["Due Date"].(map[string]any)["date"].(map[string]any)["start"]
	if gotDue != "2026-05-05T23:59:00+08:00" {
		t.Fatalf("updated Due Date = %v, want 2026-05-05T23:59:00+08:00", gotDue)
	}
	if assessPage.Properties["Done?"].(map[string]any)["checkbox"] != true {
		t.Fatal("user-checked Done? was clobbered!")
	}
	if assessPage.Properties["Tags"] == nil || assessPage.Properties["Module"] == nil {
		t.Fatal("user-owned assessment properties were clobbered!")
	}
	if len(assessPage.Children) == 0 {
		t.Fatal("manual assessment body notes were clobbered!")
	}

	// Verify course custom cover and user-owned properties preserved!
	if coursePage.Cover.External.URL != "https://example.com/my-custom-cover.jpg" {
		t.Fatalf("course custom cover overwritten: %+v", coursePage.Cover)
	}
	if coursePage.Properties["color code"] == nil || coursePage.Properties["Self Study"] == nil {
		t.Fatal("user-owned course properties were clobbered!")
	}

	// Verify note custom cover, user-owned properties, and existing children (no duplicate PDFs) preserved!
	if secPage.Cover.External.URL != "https://example.com/user-note-cover.jpg" {
		t.Fatalf("note custom cover overwritten: %+v", secPage.Cover)
	}
	if secPage.Properties["Tags"] == nil || secPage.Properties["next review"] == nil {
		t.Fatal("user-owned note properties were clobbered!")
	}
	if len(secPage.Children) != origNoteChildren {
		t.Fatalf("note children changed from %d to %d (must not duplicate PDF blocks)", origNoteChildren, len(secPage.Children))
	}
	if srv.uploadCalls != 0 {
		t.Fatalf("uploadCalls = %d, want 0 (existing upload IDs must be reused)", srv.uploadCalls)
	}
}

func TestStudyHubNotionSink_PartialFailureRecoveryNoDuplicates(t *testing.T) {
	srv := newFakeNotionServer(t)
	store := newInMemorySyncStore()
	blobStore, _ := repository.NewLocalBlobStore(t.TempDir())
	sink := newTestStudyHubSink(t, srv, store, blobStore, func(c *StudyHubConfig) {
		c.MaxRetries = -1 // fail fast on injected 500
	})
	snap := buildSyntheticSnapshot(t, blobStore)

	// Fail the second file upload (PDF) and the third POST /v1/pages (assess-timed-submitted).
	var fileUploadAttempt, pageCreateAttempt int
	var mu sync.Mutex
	srv.customHook = func(r *http.Request) (bool, int, string, map[string]string) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodPost && r.URL.Path == "/v1/file_uploads" {
			fileUploadAttempt++
			if fileUploadAttempt == 2 {
				return true, http.StatusInternalServerError, `{"code":"internal_server_error","message":"pdf upload boom"}`, nil
			}
		}
		if r.Method == http.MethodPost && r.URL.Path == "/v1/pages" {
			pageCreateAttempt++
			if pageCreateAttempt == 3 {
				return true, http.StatusInternalServerError, `{"code":"internal_server_error","message":"page create boom"}`, nil
			}
		}
		return false, 0, "", nil
	}

	report1, err := sink.Sync(context.Background(), snap, model.SnapshotDiff{})
	if !errors.Is(err, ErrPartialSync) {
		t.Fatalf("expected ErrPartialSync, got %v", err)
	}
	if !report1.HasErrors() || len(report1.Errors) < 2 {
		t.Fatalf("expected >=2 entity errors, got %+v", report1.Errors)
	}

	// Verify failed entities were recorded with sync_status = "error" while keeping any created page ID.
	secMap, _ := store.GetNotionSyncMapping(context.Background(), model.EntityTypeSection, "sec-1")
	if secMap == nil || secMap.NotionPageID == "" || secMap.SyncStatus != model.NotionSyncStatusError {
		t.Fatalf("expected sec-1 mapping to retain NotionPageID with error status, got %+v", secMap)
	}
	failedAssessMap, _ := store.GetNotionSyncMapping(context.Background(), model.EntityTypeAssessment, "assess-timed-submitted")
	if failedAssessMap == nil || failedAssessMap.SyncStatus != model.NotionSyncStatusError {
		t.Fatalf("expected assess-timed-submitted mapping to have error status, got %+v", failedAssessMap)
	}

	// Clear failure injection and run recovery sync!
	srv.customHook = nil
	srv.resetCounts()
	pagesBefore := len(srv.pages)

	report2, err := sink.Sync(context.Background(), snap, model.SnapshotDiff{})
	if err != nil {
		t.Fatalf("recovery Sync failed: %v", err)
	}
	if report2.HasErrors() {
		t.Fatalf("unexpected errors on recovery: %+v", report2.Errors)
	}
	// Only the 1 assessment whose CreatePage failed should be created; sec-1 must be UPDATED (not duplicated)!
	if srv.createCalls != 1 {
		t.Fatalf("recovery createCalls = %d, want 1 (only failed assessment)", srv.createCalls)
	}
	if len(srv.pages) != pagesBefore+1 {
		t.Fatalf("total pages = %d, want %d (no duplicates)", len(srv.pages), pagesBefore+1)
	}
	// Cover image upload must be REUSED (only PDF uploaded on recovery)!
	if srv.uploadCalls != 1 {
		t.Fatalf("recovery uploadCalls = %d, want 1 (cover reused, only PDF uploaded)", srv.uploadCalls)
	}
	if report2.FilesReused != 1 || report2.FilesUploaded != 1 {
		t.Fatalf("recovery files = reused:%d uploaded:%d, want 1/1", report2.FilesReused, report2.FilesUploaded)
	}

	// Confirm both recovered entities are now marked "synced".
	secMapAfter, _ := store.GetNotionSyncMapping(context.Background(), model.EntityTypeSection, "sec-1")
	if secMapAfter.SyncStatus != model.NotionSyncStatusSynced {
		t.Fatalf("sec-1 status after recovery = %q, want synced", secMapAfter.SyncStatus)
	}
}

func TestStudyHubNotionSink_OversizedFileFallback(t *testing.T) {
	srv := newFakeNotionServer(t)
	store := newInMemorySyncStore()
	blobStore, _ := repository.NewLocalBlobStore(t.TempDir())

	// Store a 2 KiB PDF while MaxFileBytes is 512 bytes.
	bigPDF := make([]byte, 2048)
	for i := range bigPDF {
		bigPDF[i] = 'A'
	}
	meta, err := blobStore.Put(context.Background(), bigPDF, ".pdf")
	if err != nil {
		t.Fatalf("put big pdf: %v", err)
	}

	sink := newTestStudyHubSink(t, srv, store, blobStore, func(c *StudyHubConfig) {
		c.MaxFileBytes = 512
		c.FallbackBaseURL = "https://neolms.tailnet.ts.net"
	})

	snap := model.Snapshot{
		Courses: []model.Course{{
			ID:       "c1",
			RawTitle: "CS201-Term2-SY25-26",
			Term:     "Term2-SY25-26",
			IsActive: true,
		}},
		Lessons: []model.Lesson{{ID: "l1", CourseID: "c1", Title: "Week 1"}},
		Sections: []model.LessonSection{{
			ID:          "s1",
			LessonID:    "l1",
			Title:       "Big Deck",
			ContentKind: model.ContentKindFlowPaperPDF,
		}},
		Documents: []model.LessonDocument{{
			ID:         "doc-big",
			SectionID:  "s1",
			Filename:   "huge-slides.pdf",
			Source:     model.DocumentSourceFlowPaperPDF,
			StorageKey: meta.StorageKey,
			SizeBytes:  meta.SizeBytes,
			SHA256:     meta.SHA256,
		}},
	}
	model.NewDiffEngine().StampHashes(&snap)

	report, err := sink.Sync(context.Background(), snap, model.SnapshotDiff{})
	if err != nil {
		t.Fatalf("Sync with oversized file should not fail: %v", err)
	}
	if report.FilesFallback != 1 || report.FilesUploaded != 0 || srv.uploadCalls != 0 {
		t.Fatalf("expected 1 fallback and 0 uploads, got fallback=%d uploaded=%d uploadCalls=%d",
			report.FilesFallback, report.FilesUploaded, srv.uploadCalls)
	}

	secMap, _ := store.GetNotionSyncMapping(context.Background(), model.EntityTypeSection, "s1")
	secPage := srv.pages[secMap.NotionPageID]
	rawChildren, _ := json.Marshal(secPage.Children)
	body := string(rawChildren)
	if !strings.Contains(body, `"type":"callout"`) ||
		!strings.Contains(body, "huge-slides.pdf") ||
		!strings.Contains(body, meta.SHA256) ||
		!strings.Contains(body, "https://neolms.tailnet.ts.net/api/v1/documents/doc-big") {
		t.Fatalf("expected oversized fallback callout with metadata and URL, got %s", body)
	}
}

func TestStudyHubNotionSink_MissingCourseMappingHandledGracefully(t *testing.T) {
	srv := newFakeNotionServer(t)
	store := newInMemorySyncStore()
	blobStore, _ := repository.NewLocalBlobStore(t.TempDir())
	sink := newTestStudyHubSink(t, srv, store, blobStore, nil)

	loc := model.ManilaLocation()
	due := time.Date(2026, 5, 10, 0, 0, 0, 0, loc)
	// Snapshot has assessment & section referencing "course-missing" which is NOT in Courses or notion_sync_map.
	snap := model.Snapshot{
		Lessons: []model.Lesson{{ID: "l-orphan", CourseID: "course-missing", Title: "Orphan Lesson"}},
		Sections: []model.LessonSection{{
			ID:          "s-orphan",
			LessonID:    "l-orphan",
			Title:       "Orphan Note",
			ContentKind: model.ContentKindHTML,
		}},
		Assessments: []model.Assessment{{
			ID:               "a-orphan",
			CourseID:         "course-missing",
			Kind:             model.AssessmentKindDropbox,
			Title:            "Orphan Homework",
			DueAt:            &due,
			DueHasTime:       false,
			SubmissionStatus: model.SubmissionStatusPending,
		}},
	}
	model.NewDiffEngine().StampHashes(&snap)

	report, err := sink.Sync(context.Background(), snap, model.SnapshotDiff{})
	if err != nil {
		t.Fatalf("Sync with missing course mapping failed: %v", err)
	}
	if report.AssessmentsCreated != 1 || report.NotesCreated != 1 {
		t.Fatalf("expected orphan assessment and note to still sync, got %+v", report)
	}

	aMap, _ := store.GetNotionSyncMapping(context.Background(), model.EntityTypeAssessment, "a-orphan")
	aPage := srv.pages[aMap.NotionPageID]
	if _, hasCourse := aPage.Properties["Course"]; hasCourse {
		t.Fatalf("expected Course relation to be omitted when unmapped, got %v", aPage.Properties["Course"])
	}
}

func TestStudyHubNotionSink_ContextCancellationStopsCleanly(t *testing.T) {
	srv := newFakeNotionServer(t)
	store := newInMemorySyncStore()
	blobStore, _ := repository.NewLocalBlobStore(t.TempDir())
	sink := newTestStudyHubSink(t, srv, store, blobStore, nil)
	snap := buildSyntheticSnapshot(t, blobStore)

	ctx, cancel := context.WithCancel(context.Background())
	// Cancel when the second POST /v1/pages arrives (after course-cs101 has been created and persisted).
	var postPages int
	var mu sync.Mutex
	srv.customHook = func(r *http.Request) (bool, int, string, map[string]string) {
		if r.Method == http.MethodPost && r.URL.Path == "/v1/pages" {
			mu.Lock()
			postPages++
			n := postPages
			mu.Unlock()
			if n >= 2 {
				cancel()
			}
		}
		return false, 0, "", nil
	}

	_, err := sink.Sync(ctx, snap, model.SnapshotDiff{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	// Course mapping persisted before cancellation must remain intact.
	courseMap, _ := store.GetNotionSyncMapping(context.Background(), model.EntityTypeCourse, "course-cs101")
	if courseMap == nil || courseMap.NotionPageID == "" {
		t.Fatal("expected already-created course mapping to persist across cancellation")
	}
}

func TestStudyHubNotionSink_AllowlistAndDenylistAndNoopSink(t *testing.T) {
	allow, err := compileFilterPatterns([]string{"SPECIAL-HUB"})
	if err != nil {
		t.Fatalf("compile allowlist: %v", err)
	}
	deny, err := compileFilterPatterns([]string{"PE101"})
	if err != nil {
		t.Fatalf("compile denylist: %v", err)
	}

	cases := []struct {
		name   string
		course model.Course
		want   bool
	}{
		{"active term course", model.Course{ID: "1", RawTitle: "CS101-Term2-SY25-26", Term: "Term2-SY25-26", IsActive: true}, true},
		{"inactive course", model.Course{ID: "2", RawTitle: "CS101-Term2-SY25-26", Term: "Term2-SY25-26", IsActive: false}, false},
		{"operation manual", model.Course{ID: "3", RawTitle: "Operation Manual", IsActive: true}, false},
		{"gch", model.Course{ID: "4", RawTitle: "GCH", Term: "Term2-SY25-26", IsActive: true}, false},
		{"denylisted", model.Course{ID: "5", RawTitle: "PE101-Term2-SY25-26", Code: "PE101", Term: "Term2-SY25-26", IsActive: true}, false},
		{"allowlisted", model.Course{ID: "6", RawTitle: "SPECIAL-HUB", IsActive: true}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := shouldSyncCourse(tc.course, allow, deny); got != tc.want {
				t.Errorf("shouldSyncCourse(%q) = %v, want %v", tc.course.RawTitle, got, tc.want)
			}
		})
	}

	noop := NewNoopSink()
	if noop.Name() != "none" {
		t.Fatalf("NoopSink.Name() = %q, want none", noop.Name())
	}
	rep, err := noop.Sync(context.Background(), model.Snapshot{}, model.SnapshotDiff{})
	if err != nil || rep.SinkName != "none" || rep.HasErrors() {
		t.Fatalf("unexpected NoopSink result: rep=%+v err=%v", rep, err)
	}
}
