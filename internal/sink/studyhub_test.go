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

const (
	testLearningTopicsDBID = "db-learning-topics"
	testSchoolPlannerDBID  = "db-school-planner"
	testNotesDBID          = "db-notes"
)

// inMemorySyncStore implements repository.NotionSyncStore + DocumentUploadStore for tests.
type inMemorySyncStore struct {
	mu               sync.Mutex
	mappings         map[model.EntityKey]model.NotionSyncMapping
	uploads          map[string]string
	failUpsertHook   func(m model.NotionSyncMapping) error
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
	if s.failUpsertHook != nil {
		if err := s.failUpsertHook(m); err != nil {
			return err
		}
	}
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

// fakeNotionServer is a stateful httptest.Server emulating Notion's Pages, Blocks,
// Database Query, and File Uploads APIs with STRICT live Study Hub schema validation.
type fakeNotionServer struct {
	t      *testing.T
	server *httptest.Server

	mu            sync.Mutex
	nextPageNum   int
	nextUploadNum int
	pages         map[string]*fakeNotionPage
	uploads       map[string]*fakeFileUpload
	createCalls   int
	updateCalls   int
	appendCalls   int
	uploadCalls   int
	queryCalls    int
	schemaCalls   int
	customHook    func(w http.ResponseWriter, r *http.Request) (handled bool)
	afterCreate   func(w http.ResponseWriter, pageID string) (handled bool)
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
	f.queryCalls = 0
}

// validateLiveStudyHubSchema strictly validates properties against the audited
// live Notion Study Hub schemas, returning an error on ANY unknown property,
// wrong property type, or invalid select option.
func validateLiveStudyHubSchema(dbID string, props map[string]any) error {
	type propSpec struct {
		propType string
		options  map[string]bool
	}
	var allowed map[string]propSpec
	switch dbID {
	case testLearningTopicsDBID:
		allowed = map[string]propSpec{
			"Name":     {propType: "title"},
			"Semester": {propType: "select", options: map[string]bool{"SM 1": true, "SM 2": true, "Self Study": true}},
			"Tasks":    {propType: "relation"},
		}
	case testSchoolPlannerDBID:
		allowed = map[string]propSpec{
			"Name":            {propType: "title"},
			"Due Date":        {propType: "date"},
			"learning topics": {propType: "relation"},
			"type": {propType: "select", options: map[string]bool{
				"task": true, "event": true, "study": true, "homework": true,
				"test": true, "quiz": true, "tracking": true,
			}},
			"Done?":      {propType: "checkbox"},
			"color code": {propType: "rich_text"},
			"Module":     {propType: "relation"},
		}
	case testNotesDBID:
		allowed = map[string]propSpec{
			"Name":            {propType: "title"},
			"learning topics": {propType: "relation"},
			"Created Date":    {propType: "date"},
			"Tags":            {propType: "multi_select"},
			"next review":     {propType: "date"},
			"Module":          {propType: "relation"},
		}
	default:
		return fmt.Errorf("unknown database_id %q", dbID)
	}

	for name, rawVal := range props {
		spec, ok := allowed[name]
		if !ok {
			return fmt.Errorf("unknown property %q for database %s", name, dbID)
		}
		m, ok := rawVal.(map[string]any)
		if !ok {
			return fmt.Errorf("property %q value must be an object", name)
		}
		if _, hasType := m[spec.propType]; !hasType {
			return fmt.Errorf("property %q expected type %q, got %v", name, spec.propType, m)
		}
		if spec.propType == "select" && len(spec.options) > 0 {
			selObj, _ := m["select"].(map[string]any)
			optName, _ := selObj["name"].(string)
			if !spec.options[optName] {
				return fmt.Errorf("property %q has invalid select option %q", name, optName)
			}
		}
	}
	return nil
}

func (f *fakeNotionServer) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	hook := f.customHook
	f.mu.Unlock()

	if hook != nil && hook(w, r) {
		return
	}

	// Guard: StudyHubNotionSink must NEVER modify Notion database schemas.
	// Only POST /v1/databases/{id}/query is permitted under /v1/databases/.
	if strings.HasPrefix(r.URL.Path, "/v1/databases/") {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/query") {
			f.handleQueryDatabase(w, r)
			return
		}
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
		if req.Template != nil && len(req.Children) > 0 {
			f.t.Errorf("POST /v1/pages sent both template (%s) and %d children", req.Template.TemplateID, len(req.Children))
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"code":"validation_error","message":"cannot combine template with children"}`))
			return
		}
		if err := validateLiveStudyHubSchema(req.Parent.DatabaseID, req.Properties); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprintf(w, `{"code":"validation_error","message":%q}`, err.Error())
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
		after := f.afterCreate
		f.mu.Unlock()

		if after != nil && after(w, pageID) {
			return
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"id":%q,"url":"https://notion.so/%s"}`, pageID, pageID)

	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/pages/"):
		pageID := strings.TrimPrefix(r.URL.Path, "/v1/pages/")
		f.mu.Lock()
		page, ok := f.pages[pageID]
		f.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"code":"object_not_found","message":"page not found"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(PageRecord{
			ID:         page.ID,
			URL:        "https://notion.so/" + page.ID,
			Cover:      page.Cover,
			Properties: page.Properties,
		})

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
		if err := validateLiveStudyHubSchema(page.DatabaseID, req.Properties); err != nil {
			f.mu.Unlock()
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprintf(w, `{"code":"validation_error","message":%q}`, err.Error())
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

	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/blocks/") && strings.HasSuffix(r.URL.Path, "/children"):
		pageID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/blocks/"), "/children")
		f.mu.Lock()
		page, ok := f.pages[pageID]
		var childrenCopy []any
		if ok {
			childrenCopy = append([]any(nil), page.Children...)
		}
		f.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"results":  childrenCopy,
			"has_more": false,
		})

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

func (f *fakeNotionServer) handleQueryDatabase(w http.ResponseWriter, r *http.Request) {
	dbID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/databases/"), "/query")
	var req struct {
		Filter map[string]any `json:"filter"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)

	f.mu.Lock()
	f.queryCalls++
	var results []PageRecord
	for _, p := range f.pages {
		if p.DatabaseID != dbID {
			continue
		}
		if matchesNotionFilter(p, req.Filter) {
			results = append(results, PageRecord{
				ID:         p.ID,
				URL:        "https://notion.so/" + p.ID,
				Cover:      p.Cover,
				Properties: p.Properties,
			})
		}
	}
	f.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"results":  results,
		"has_more": false,
	})
}

func matchesNotionFilter(p *fakeNotionPage, filter map[string]any) bool {
	if len(filter) == 0 {
		return true
	}
	if andList, ok := filter["and"].([]any); ok {
		for _, sub := range andList {
			if subMap, ok := sub.(map[string]any); ok {
				if !matchesNotionFilter(p, subMap) {
					return false
				}
			}
		}
		return true
	}
	propName, _ := filter["property"].(string)
	if titleFilter, ok := filter["title"].(map[string]any); ok {
		want, _ := titleFilter["equals"].(string)
		return extractFakeTitle(p.Properties[propName]) == want
	}
	if relFilter, ok := filter["relation"].(map[string]any); ok {
		wantID, _ := relFilter["contains"].(string)
		return fakeRelationContains(p.Properties[propName], wantID)
	}
	return true
}

func extractFakeTitle(prop any) string {
	m, ok := prop.(map[string]any)
	if !ok {
		return ""
	}
	arr, ok := m["title"].([]any)
	if !ok || len(arr) == 0 {
		return ""
	}
	first, _ := arr[0].(map[string]any)
	txt, _ := first["text"].(map[string]any)
	content, _ := txt["content"].(string)
	return content
}

func fakeRelationContains(prop any, targetID string) bool {
	m, ok := prop.(map[string]any)
	if !ok {
		return false
	}
	arr, ok := m["relation"].([]any)
	if !ok {
		return false
	}
	for _, item := range arr {
		if obj, ok := item.(map[string]any); ok && obj["id"] == targetID {
			return true
		}
	}
	return false
}

func newTestStudyHubSink(t *testing.T, srv *fakeNotionServer, store *inMemorySyncStore, blobStore repository.BlobStore, mutate func(*StudyHubConfig)) *StudyHubNotionSink {
	t.Helper()
	cfg := StudyHubConfig{
		Token:              "test-notion-token",
		APIBaseURL:         srv.server.URL,
		LearningTopicsDBID: testLearningTopicsDBID,
		SchoolPlannerDBID:  testSchoolPlannerDBID,
		NotesDBID:          testNotesDBID,
		CourseTemplateID:   "tpl-course-1",
		ActiveSemester:     "SM 2",
		TermMap: map[string]string{
			"Term1": "SM 1",
			"Term2": "SM 2",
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
				Category:         "Midterm Exam",
				Title:            "Midterm Practical",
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

func TestStudyHubNotionSink_StrictLiveSchemaEnforcement(t *testing.T) {
	srv := newFakeNotionServer(t)
	client, err := NewNotionClient(ClientConfig{
		BaseURL:     srv.server.URL,
		Token:       "test-token",
		MaxRetries:  -1,
		BaseBackoff: time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewNotionClient: %v", err)
	}

	// Reject unknown property ("NEO URL") on learning topics.
	_, err = client.CreatePage(context.Background(), CreatePageRequest{
		Parent: PageParent{DatabaseID: testLearningTopicsDBID},
		Properties: map[string]any{
			"Name":    notionTitleProp("Bad"),
			"NEO URL": notionURLProp("https://example.com"),
		},
	})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on unknown NEO URL, got %v", err)
	}

	// Reject invalid select option ("SM 3") on learning topics.Semester.
	_, err = client.CreatePage(context.Background(), CreatePageRequest{
		Parent: PageParent{DatabaseID: testLearningTopicsDBID},
		Properties: map[string]any{
			"Name":     notionTitleProp("Bad Sem"),
			"Semester": notionSelectProp("SM 3"),
		},
	})
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on invalid Semester SM 3, got %v", err)
	}

	// Reject uppercase "Type" or "Course" on school planner.
	_, err = client.CreatePage(context.Background(), CreatePageRequest{
		Parent: PageParent{DatabaseID: testSchoolPlannerDBID},
		Properties: map[string]any{
			"Name":   notionTitleProp("Bad Planner"),
			"Type":   notionSelectProp("Quiz"),
			"Course": notionRelationProp("p1"),
		},
	})
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on invalid school planner schema, got %v", err)
	}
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

	// Verify course page: template_id, NO children, Semester=SM 2, curated Wikimedia cover, NO NEO URL prop.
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

	// Verify date-only assessment: homework type, learning topics relation, Done? omitted.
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
	if typ := dateOnlyPage.Properties["type"].(map[string]any)["select"].(map[string]any)["name"]; typ != "homework" {
		t.Fatalf("dropbox assessment type = %v, want homework", typ)
	}
	if !fakeRelationContains(dateOnlyPage.Properties["learning topics"], courseMap.NotionPageID) {
		t.Fatalf("assessment missing learning topics relation to %s", courseMap.NotionPageID)
	}

	// Verify timed submitted exam: +08:00, type="test", Done?: true.
	timedMap, _ := store.GetNotionSyncMapping(context.Background(), model.EntityTypeAssessment, "assess-timed-submitted")
	timedPage := srv.pages[timedMap.NotionPageID]
	timedVal := timedPage.Properties["Due Date"].(map[string]any)["date"].(map[string]any)
	if timedVal["start"] != "2026-06-13T14:30:00+08:00" {
		t.Fatalf("timed start = %v, want 2026-06-13T14:30:00+08:00", timedVal["start"])
	}
	if typ := timedPage.Properties["type"].(map[string]any)["select"].(map[string]any)["name"]; typ != "test" {
		t.Fatalf("exam assessment type = %v, want test", typ)
	}
	if doneVal := timedPage.Properties["Done?"].(map[string]any)["checkbox"]; doneVal != true {
		t.Fatalf("submitted assessment Done? = %v, want true", doneVal)
	}

	// Verify quiz window (start -> end in +08:00, type="quiz").
	quizMap, _ := store.GetNotionSyncMapping(context.Background(), model.EntityTypeAssessment, "assess-quiz")
	quizPage := srv.pages[quizMap.NotionPageID]
	quizDateVal := quizPage.Properties["Due Date"].(map[string]any)["date"].(map[string]any)
	if quizDateVal["start"] != "2026-06-15T09:00:00+08:00" || quizDateVal["end"] != "2026-06-15T11:00:00+08:00" {
		t.Fatalf("quiz Due Date = %+v, want 09:00 -> 11:00 +08:00", quizDateVal)
	}
	if typ := quizPage.Properties["type"].(map[string]any)["select"].(map[string]any)["name"]; typ != "quiz" {
		t.Fatalf("quiz assessment type = %v, want quiz", typ)
	}

	// Verify note page has file_upload cover, learning topics relation, Created Date, and persisted upload IDs.
	secMap, _ := store.GetNotionSyncMapping(context.Background(), model.EntityTypeSection, "sec-1")
	secPage := srv.pages[secMap.NotionPageID]
	if secPage.Cover == nil || secPage.Cover.Type != "file_upload" || secPage.Cover.FileUpload == nil {
		t.Fatalf("expected file_upload cover on notes page, got %+v", secPage.Cover)
	}
	if !fakeRelationContains(secPage.Properties["learning topics"], courseMap.NotionPageID) {
		t.Fatalf("notes page missing learning topics relation to %s", courseMap.NotionPageID)
	}
	if _, hasCreated := secPage.Properties["Created Date"]; !hasCreated {
		t.Fatal("notes page missing Created Date on create")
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
	coursePage.Cover = &PageCover{Type: "external", External: &ExternalFile{URL: "https://example.com/my-custom-cover.jpg"}}

	assessMap, _ := store.GetNotionSyncMapping(context.Background(), model.EntityTypeAssessment, "assess-dateonly")
	assessPage := srv.pages[assessMap.NotionPageID]
	assessPage.Properties["Done?"] = map[string]any{"checkbox": true} // user manually checked Done?
	assessPage.Properties["color code"] = map[string]any{"rich_text": []map[string]any{{"text": map[string]any{"content": "blue"}}}}
	assessPage.Properties["Module"] = map[string]any{"relation": []map[string]any{{"id": "mod-1"}}}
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

	// Verify deadline updated AND user-owned Done?/color code/Module/body preserved!
	gotDue := assessPage.Properties["Due Date"].(map[string]any)["date"].(map[string]any)["start"]
	if gotDue != "2026-05-05T23:59:00+08:00" {
		t.Fatalf("updated Due Date = %v, want 2026-05-05T23:59:00+08:00", gotDue)
	}
	if assessPage.Properties["Done?"].(map[string]any)["checkbox"] != true {
		t.Fatal("user-checked Done? was clobbered!")
	}
	if assessPage.Properties["color code"] == nil || assessPage.Properties["Module"] == nil {
		t.Fatal("user-owned assessment properties were clobbered!")
	}
	if len(assessPage.Children) == 0 {
		t.Fatal("manual assessment body notes were clobbered!")
	}

	// Verify course custom cover preserved!
	if coursePage.Cover.External.URL != "https://example.com/my-custom-cover.jpg" {
		t.Fatalf("course custom cover overwritten: %+v", coursePage.Cover)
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

func TestStudyHubNotionSink_CrashRecoveryFailedMappingUpsert(t *testing.T) {
	srv := newFakeNotionServer(t)
	store := newInMemorySyncStore()
	blobStore, _ := repository.NewLocalBlobStore(t.TempDir())
	snap := buildSyntheticSnapshot(t, blobStore)

	// Fail UpsertNotionSyncMapping for course-cs101 and assess-dateonly AFTER Notion CreatePage succeeds!
	store.failUpsertHook = func(m model.NotionSyncMapping) error {
		if m.EntityID == "course-cs101" || m.EntityID == "assess-dateonly" {
			return errors.New("postgres connection lost")
		}
		return nil
	}

	sink1 := newTestStudyHubSink(t, srv, store, blobStore, nil)
	report1, err := sink1.Sync(context.Background(), snap, model.SnapshotDiff{})
	if !errors.Is(err, ErrPartialSync) || !report1.HasErrors() {
		t.Fatalf("expected ErrPartialSync on upsert failure, got report=%+v err=%v", report1, err)
	}
	pagesAfterRun1 := len(srv.pages)
	if pagesAfterRun1 == 0 {
		t.Fatal("expected pages to have been created in Notion before upsert failure")
	}

	// Simulate process restart with a brand new StudyHubNotionSink instance and restored DB.
	store.failUpsertHook = nil
	srv.resetCounts()
	sink2 := newTestStudyHubSink(t, srv, store, blobStore, nil)

	report2, err := sink2.Sync(context.Background(), snap, model.SnapshotDiff{})
	if err != nil {
		t.Fatalf("recovery Sync failed: %v", err)
	}
	if srv.createCalls != 0 {
		t.Fatalf("recovery createCalls = %d, want 0 (must adopt existing Notion pages via QueryDatabase)", srv.createCalls)
	}
	if len(srv.pages) != pagesAfterRun1 {
		t.Fatalf("total pages grew from %d to %d (duplicate created!)", pagesAfterRun1, len(srv.pages))
	}
	if report2.CoursesUpdated != 1 || report2.AssessmentsUpdated != 1 {
		t.Fatalf("expected adopted course & assessment to reconcile via update, got %+v", report2)
	}
}

func TestStudyHubNotionSink_LostResponseOnCreatePageRecovery(t *testing.T) {
	srv := newFakeNotionServer(t)
	store := newInMemorySyncStore()
	blobStore, _ := repository.NewLocalBlobStore(t.TempDir())

	// Single course snapshot to isolate CreatePage lost-response behavior cleanly.
	snap := model.Snapshot{
		Courses: []model.Course{{
			ID:       "course-cs101",
			RawTitle: "CS101-COURSE-Term2-SY25-26",
			Term:     "Term2-SY25-26",
			IsActive: true,
		}},
	}
	model.NewDiffEngine().StampHashes(&snap)

	// Persist page on server, then drop the TCP connection before returning HTTP response!
	srv.afterCreate = func(w http.ResponseWriter, _ string) bool {
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Errorf("ResponseWriter does not support Hijacker")
			return false
		}
		conn, _, err := hj.Hijack()
		if err == nil {
			_ = conn.Close()
		}
		return true
	}

	sink1 := newTestStudyHubSink(t, srv, store, blobStore, func(c *StudyHubConfig) {
		c.MaxRetries = 3 // Even with retries enabled, non-idempotent POST /v1/pages must NOT blindly retry!
	})
	_, err := sink1.Sync(context.Background(), snap, model.SnapshotDiff{})
	if !errors.Is(err, ErrPartialSync) {
		t.Fatalf("expected ErrPartialSync after lost CreatePage response, got %v", err)
	}
	srv.mu.Lock()
	gotCreateCalls := srv.createCalls
	gotPages := len(srv.pages)
	srv.afterCreate = nil
	srv.mu.Unlock()
	if gotCreateCalls != 1 {
		t.Fatalf("run 1 createCalls = %d, want 1 (must NOT blindly retry POST /v1/pages on transport drop)", gotCreateCalls)
	}
	if gotPages != 1 {
		t.Fatalf("expected exactly 1 page persisted on server, got %d", gotPages)
	}

	// Simulate restart after lost response: sync again with a fresh sink.
	srv.resetCounts()
	sink2 := newTestStudyHubSink(t, srv, store, blobStore, nil)
	report2, err := sink2.Sync(context.Background(), snap, model.SnapshotDiff{})
	if err != nil {
		t.Fatalf("recovery Sync after lost response failed: %v", err)
	}
	srv.mu.Lock()
	gotCreateCalls2 := srv.createCalls
	gotPages2 := len(srv.pages)
	srv.mu.Unlock()
	if gotCreateCalls2 != 0 {
		t.Fatalf("recovery createCalls = %d, want 0 (must adopt via QueryDatabase)", gotCreateCalls2)
	}
	if gotPages2 != 1 {
		t.Fatalf("total pages = %d, want 1 (zero duplicates)", gotPages2)
	}
	if report2.CoursesUpdated != 1 {
		t.Fatalf("expected CoursesUpdated = 1 after adoption, got %+v", report2)
	}
}

func TestStudyHubNotionSink_AmbiguousMatchFailsClosed(t *testing.T) {
	srv := newFakeNotionServer(t)
	store := newInMemorySyncStore()
	blobStore, _ := repository.NewLocalBlobStore(t.TempDir())

	// Seed TWO duplicate pages with the same Name in Notion learning topics.
	dupTitle := map[string]any{"title": []any{map[string]any{"text": map[string]any{"content": "CS101-Term2-SY25-26"}}}}
	srv.pages["dup-1"] = &fakeNotionPage{
		ID:         "dup-1",
		DatabaseID: testLearningTopicsDBID,
		Properties: map[string]any{"Name": dupTitle},
	}
	srv.pages["dup-2"] = &fakeNotionPage{
		ID:         "dup-2",
		DatabaseID: testLearningTopicsDBID,
		Properties: map[string]any{"Name": dupTitle},
	}

	snap := model.Snapshot{
		Courses: []model.Course{{
			ID:       "course-cs101",
			RawTitle: "CS101-Term2-SY25-26",
			Term:     "Term2-SY25-26",
			IsActive: true,
		}},
	}
	model.NewDiffEngine().StampHashes(&snap)

	sink := newTestStudyHubSink(t, srv, store, blobStore, nil)
	report, err := sink.Sync(context.Background(), snap, model.SnapshotDiff{})
	if !errors.Is(err, ErrPartialSync) {
		t.Fatalf("expected ErrPartialSync on ambiguous match, got %v", err)
	}
	if srv.createCalls != 0 {
		t.Fatalf("createCalls = %d, want 0 (must fail closed on ambiguous match)", srv.createCalls)
	}
	if len(srv.pages) != 2 {
		t.Fatalf("pages = %d, want 2 (no duplicate created)", len(srv.pages))
	}
	if !strings.Contains(report.ErrorSummary(), "ambiguous notion page match") {
		t.Fatalf("expected ambiguous match error in report, got %q", report.ErrorSummary())
	}
}

func TestStudyHubNotionSink_FailedAttachRecoveryReusesUploadNoDuplicates(t *testing.T) {
	srv := newFakeNotionServer(t)
	store := newInMemorySyncStore()
	blobStore, _ := repository.NewLocalBlobStore(t.TempDir())

	imgMeta, _ := blobStore.Put(context.Background(), []byte("cover-img"), ".png")
	pdfMeta, _ := blobStore.Put(context.Background(), []byte("%PDF-1.7 slides"), ".pdf")

	snap := model.Snapshot{
		Courses: []model.Course{{
			ID:       "c1",
			RawTitle: "CS301-Term2-SY25-26",
			Term:     "Term2-SY25-26",
			IsActive: true,
		}},
		Lessons: []model.Lesson{{ID: "l1", CourseID: "c1", Title: "Week 1"}},
		Sections: []model.LessonSection{{
			ID:                   "s1",
			LessonID:             "l1",
			Title:                "Lecture 1",
			ContentKind:          model.ContentKindFlowPaperPDF,
			CoverImageStorageKey: imgMeta.StorageKey,
		}},
		Documents: []model.LessonDocument{
			{
				ID:         "doc-img",
				SectionID:  "s1",
				Filename:   "cover.png",
				Source:     model.DocumentSourceInlineImage,
				StorageKey: imgMeta.StorageKey,
				SizeBytes:  imgMeta.SizeBytes,
				SHA256:     imgMeta.SHA256,
			},
		},
	}
	model.NewDiffEngine().StampHashes(&snap)

	// Run 1: Sync section without PDF yet (creates page cleanly with cover).
	sink1 := newTestStudyHubSink(t, srv, store, blobStore, nil)
	if _, err := sink1.Sync(context.Background(), snap, model.SnapshotDiff{}); err != nil {
		t.Fatalf("run 1 Sync: %v", err)
	}

	// Simulate: cover was cleared/missing (failed cover attach) AND a new PDF is added,
	// whose file upload SUCCEEDS but PATCH /v1/blocks/{id}/children FAILS!
	secMap, _ := store.GetNotionSyncMapping(context.Background(), model.EntityTypeSection, "s1")
	srv.pages[secMap.NotionPageID].Cover = nil // simulate cover not attached

	snap.Documents = append(snap.Documents, model.LessonDocument{
		ID:         "doc-pdf",
		SectionID:  "s1",
		Filename:   "lecture1.pdf",
		Source:     model.DocumentSourceFlowPaperPDF,
		StorageKey: pdfMeta.StorageKey,
		SizeBytes:  pdfMeta.SizeBytes,
		SHA256:     pdfMeta.SHA256,
	})
	model.NewDiffEngine().StampHashes(&snap)

	srv.customHook = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/v1/blocks/") && strings.HasSuffix(r.URL.Path, "/children") {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"code":"internal_server_error","message":"append failed"}`))
			return true
		}
		return false
	}

	sink2 := newTestStudyHubSink(t, srv, store, blobStore, nil)
	_, err := sink2.Sync(context.Background(), snap, model.SnapshotDiff{})
	if !errors.Is(err, ErrPartialSync) {
		t.Fatalf("expected ErrPartialSync on AppendBlockChildren failure, got %v", err)
	}
	// PDF upload ID MUST have been persisted even though AppendBlockChildren failed!
	pdfUploadID, _ := store.GetDocumentNotionFileUploadID(context.Background(), "doc-pdf")
	if pdfUploadID == "" {
		t.Fatal("expected doc-pdf upload ID to be persisted before AppendBlockChildren failed")
	}

	// Run 3 (restart & recovery): clear hook, instantiate fresh sink.
	srv.customHook = nil
	srv.resetCounts()
	sink3 := newTestStudyHubSink(t, srv, store, blobStore, nil)
	report3, err := sink3.Sync(context.Background(), snap, model.SnapshotDiff{})
	if err != nil {
		t.Fatalf("run 3 recovery Sync failed: %v", err)
	}
	if srv.uploadCalls != 0 {
		t.Fatalf("recovery uploadCalls = %d, want 0 (both cover and pdf upload IDs must be reused!)", srv.uploadCalls)
	}
	if report3.FilesReused != 2 {
		t.Fatalf("recovery FilesReused = %d, want 2", report3.FilesReused)
	}
	if srv.appendCalls != 1 {
		t.Fatalf("recovery appendCalls = %d, want 1 (missing PDF block must be attached!)", srv.appendCalls)
	}
	// Verify both cover and PDF file block are now present on the live page!
	secPage := srv.pages[secMap.NotionPageID]
	if secPage.Cover == nil || secPage.Cover.Type != "file_upload" {
		t.Fatalf("expected cover to be recovered and attached, got %+v", secPage.Cover)
	}
	rawBlocks, _ := json.Marshal(secPage.Children)
	if !strings.Contains(string(rawBlocks), pdfUploadID) {
		t.Fatalf("expected PDF upload ID %q to be attached in children, got %s", pdfUploadID, string(rawBlocks))
	}

	// Run 4: section title edited -> neither cover nor PDF should be re-uploaded or duplicated!
	childrenAfterRecovery := len(secPage.Children)
	snap.Sections[0].Title = "Lecture 1 (Revised)"
	model.NewDiffEngine().StampHashes(&snap)
	srv.resetCounts()
	if _, err := sink3.Sync(context.Background(), snap, model.SnapshotDiff{}); err != nil {
		t.Fatalf("run 4 Sync failed: %v", err)
	}
	if srv.uploadCalls != 0 || srv.appendCalls != 0 {
		t.Fatalf("run 4 expected 0 uploads and 0 appends, got upload=%d append=%d", srv.uploadCalls, srv.appendCalls)
	}
	if len(secPage.Children) != childrenAfterRecovery {
		t.Fatalf("children grew from %d to %d (duplicate PDF block!)", childrenAfterRecovery, len(secPage.Children))
	}
}

func TestStudyHubNotionSink_PartialFailureRecoveryNoDuplicates(t *testing.T) {
	srv := newFakeNotionServer(t)
	store := newInMemorySyncStore()
	blobStore, _ := repository.NewLocalBlobStore(t.TempDir())
	sink := newTestStudyHubSink(t, srv, store, blobStore, func(c *StudyHubConfig) {
		c.MaxRetries = -1
	})
	snap := buildSyntheticSnapshot(t, blobStore)

	// Fail the second file upload (PDF) and the third POST /v1/pages (assess-timed-submitted).
	var fileUploadAttempt, pageCreateAttempt int
	var mu sync.Mutex
	srv.customHook = func(w http.ResponseWriter, r *http.Request) bool {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodPost && r.URL.Path == "/v1/file_uploads" {
			fileUploadAttempt++
			if fileUploadAttempt == 2 {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"code":"internal_server_error","message":"pdf upload boom"}`))
				return true
			}
		}
		if r.Method == http.MethodPost && r.URL.Path == "/v1/pages" {
			pageCreateAttempt++
			if pageCreateAttempt == 3 {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"code":"internal_server_error","message":"page create boom"}`))
				return true
			}
		}
		return false
	}

	report1, err := sink.Sync(context.Background(), snap, model.SnapshotDiff{})
	if !errors.Is(err, ErrPartialSync) {
		t.Fatalf("expected ErrPartialSync, got %v", err)
	}
	if !report1.HasErrors() || len(report1.Errors) < 2 {
		t.Fatalf("expected >=2 entity errors, got %+v", report1.Errors)
	}

	secMap, _ := store.GetNotionSyncMapping(context.Background(), model.EntityTypeSection, "sec-1")
	if secMap == nil || secMap.NotionPageID == "" || secMap.SyncStatus != model.NotionSyncStatusError {
		t.Fatalf("expected sec-1 mapping to retain NotionPageID with error status, got %+v", secMap)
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
	if srv.createCalls != 1 {
		t.Fatalf("recovery createCalls = %d, want 1 (only failed assessment)", srv.createCalls)
	}
	if len(srv.pages) != pagesBefore+1 {
		t.Fatalf("total pages = %d, want %d (no duplicates)", len(srv.pages), pagesBefore+1)
	}
	if srv.uploadCalls != 1 {
		t.Fatalf("recovery uploadCalls = %d, want 1 (cover reused, only PDF uploaded)", srv.uploadCalls)
	}
	if report2.FilesReused != 1 || report2.FilesUploaded != 1 {
		t.Fatalf("recovery files = reused:%d uploaded:%d, want 1/1", report2.FilesReused, report2.FilesUploaded)
	}
}

func TestStudyHubNotionSink_OversizedFileFallbackAndDeduplication(t *testing.T) {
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
		!strings.Contains(body, "[neolms-oversized:doc-big]") ||
		!strings.Contains(body, "https://neolms.tailnet.ts.net/api/v1/documents/doc-big") {
		t.Fatalf("expected oversized fallback callout with metadata, marker, and URL, got %s", body)
	}

	// Update section title & body on a subsequent sync -> callout MUST NOT be duplicated!
	childrenBefore := len(secPage.Children)
	snap.Sections[0].Title = "Big Deck (Updated)"
	snap.Sections[0].BodyMarkdown = "Updated summary"
	model.NewDiffEngine().StampHashes(&snap)

	srv.resetCounts()
	if _, err := sink.Sync(context.Background(), snap, model.SnapshotDiff{}); err != nil {
		t.Fatalf("second Sync after section edit failed: %v", err)
	}
	if srv.appendCalls != 0 {
		t.Fatalf("appendCalls = %d, want 0 (oversized fallback callout must be deduplicated)", srv.appendCalls)
	}
	if len(secPage.Children) != childrenBefore {
		t.Fatalf("children grew from %d to %d (duplicate fallback callout!)", childrenBefore, len(secPage.Children))
	}
}

func TestStudyHubNotionSink_MissingCourseMappingHandledGracefully(t *testing.T) {
	srv := newFakeNotionServer(t)
	store := newInMemorySyncStore()
	blobStore, _ := repository.NewLocalBlobStore(t.TempDir())
	sink := newTestStudyHubSink(t, srv, store, blobStore, nil)

	loc := model.ManilaLocation()
	due := time.Date(2026, 5, 10, 0, 0, 0, 0, loc)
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
	if _, hasCourse := aPage.Properties["learning topics"]; hasCourse {
		t.Fatalf("expected learning topics relation to be omitted when unmapped, got %v", aPage.Properties["learning topics"])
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
	srv.customHook = func(_ http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPost && r.URL.Path == "/v1/pages" {
			mu.Lock()
			postPages++
			n := postPages
			mu.Unlock()
			if n >= 2 {
				cancel()
			}
		}
		return false
	}

	_, err := sink.Sync(ctx, snap, model.SnapshotDiff{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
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
