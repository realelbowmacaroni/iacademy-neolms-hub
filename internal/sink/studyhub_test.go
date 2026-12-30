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
	mu             sync.Mutex
	mappings       map[model.EntityKey]model.NotionSyncMapping
	uploads        map[string]string
	failUpsertHook func(m model.NotionSyncMapping) error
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
	Expired     bool
}

// fakeNotionServer emulates Notion's Databases, Pages, Blocks, and File Uploads APIs:
//   - Strictly validates every POST/PATCH /v1/pages against exact Study Hub schemas (+ NEO ID).
//   - Serves GET /v1/databases/{id} with configurable NEO ID presence for preflight tests.
//   - Enforces the real Notion Retrieving Files contract: attached file_uploads are stored
//     and returned as type="file" with rotating temporary signed URLs (NO file_upload.id).
//   - Supports expiring unattached file_uploads (returning 400 validation_error on attach).
type fakeNotionServer struct {
	t      *testing.T
	server *httptest.Server

	mu              sync.Mutex
	nextPageNum     int
	nextUploadNum   int
	signedURLSeq    int
	pages           map[string]*fakeNotionPage
	uploads         map[string]*fakeFileUpload
	omitNEOIDForDB  map[string]bool
	createCalls     int
	updateCalls     int
	appendCalls     int
	uploadCalls     int
	queryCalls      int
	getDBCalls      int
	schemaMutCalls  int
	customHook      func(w http.ResponseWriter, r *http.Request) (handled bool)
	afterCreate     func(w http.ResponseWriter, pageID string) (handled bool)
	afterAppend     func(w http.ResponseWriter, pageID string) (handled bool)
}

func newFakeNotionServer(t *testing.T) *fakeNotionServer {
	t.Helper()
	f := &fakeNotionServer{
		t:              t,
		pages:          make(map[string]*fakeNotionPage),
		uploads:        make(map[string]*fakeFileUpload),
		omitNEOIDForDB: make(map[string]bool),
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
	f.getDBCalls = 0
}

func (f *fakeNotionServer) expireUpload(uploadID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if u, ok := f.uploads[uploadID]; ok {
		u.Expired = true
	}
}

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
			"NEO ID":   {propType: "rich_text"},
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
			"NEO ID":     {propType: "rich_text"},
		}
	case testNotesDBID:
		allowed = map[string]propSpec{
			"Name":            {propType: "title"},
			"learning topics": {propType: "relation"},
			"Created Date":    {propType: "date"},
			"Tags":            {propType: "multi_select"},
			"next review":     {propType: "date"},
			"Module":          {propType: "relation"},
			"NEO ID":          {propType: "rich_text"},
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

// validateAndMaterializeCover checks that any file_upload cover is valid & unexpired,
// and converts it into a Notion-hosted cover (returned as type="file" on reads).
func (f *fakeNotionServer) validateCoverLocked(c *PageCover) (*PageCover, error) {
	if c == nil {
		return nil, nil
	}
	if c.Type == "file_upload" && c.FileUpload != nil {
		u, ok := f.uploads[c.FileUpload.ID]
		if !ok || !u.Sent || u.Expired {
			return nil, fmt.Errorf("file_upload %q is expired or not found", c.FileUpload.ID)
		}
		// Materialize as hosted Notion file (NO file_upload.id stored on the page!).
		return &PageCover{
			Type: "file",
			File: &HostedFile{
				URL:        fmt.Sprintf("https://prod-files-secure.s3.amazonaws.com/cover/%s", u.Filename),
				ExpiryTime: "2026-12-23T01:00:00.000Z",
			},
		}, nil
	}
	return c, nil
}

// validateAndMaterializeChildren checks all file_upload blocks are valid & unexpired,
// and converts them into Notion-hosted type="file" blocks (NO file_upload.id!).
func (f *fakeNotionServer) validateChildrenLocked(children []any) ([]any, error) {
	if len(children) == 0 {
		return nil, nil
	}
	out := make([]any, 0, len(children))
	for _, ch := range children {
		m, ok := ch.(map[string]any)
		if !ok {
			out = append(out, ch)
			continue
		}
		if m["type"] == "file" {
			fileObj, _ := m["file"].(map[string]any)
			if fileObj != nil && fileObj["type"] == "file_upload" {
				fu, _ := fileObj["file_upload"].(map[string]any)
				uploadID, _ := fu["id"].(string)
				u, exists := f.uploads[uploadID]
				if !exists || !u.Sent || u.Expired {
					return nil, fmt.Errorf("file_upload %q is expired or not found", uploadID)
				}
				// Convert to Notion's real Retrieving Files shape: type="file", rotating signed URL, caption preserved, NO file_upload.id!
				hosted := map[string]any{
					"object": "block",
					"type":   "file",
					"file": map[string]any{
						"type": "file",
						"file": map[string]any{
							"url":         fmt.Sprintf("https://prod-files-secure.s3.amazonaws.com/doc/%s", u.Filename),
							"expiry_time": "2026-12-23T01:00:00.000Z",
						},
						"name":    fileObj["name"],
						"caption": fileObj["caption"],
					},
				}
				out = append(out, hosted)
				continue
			}
		}
		out = append(out, ch)
	}
	return out, nil
}

// renderCoverWithRotatingURL returns a copy of cover with a freshly rotated signed URL
// whenever cover.Type == "file" (simulating Notion's temporary signed URLs).
func (f *fakeNotionServer) renderCoverLocked(c *PageCover) *PageCover {
	if c == nil {
		return nil
	}
	if c.Type == "file" && c.File != nil {
		f.signedURLSeq++
		return &PageCover{
			Type: "file",
			File: &HostedFile{
				URL:        fmt.Sprintf("%s?sig=%d", c.File.URL, f.signedURLSeq),
				ExpiryTime: c.File.ExpiryTime,
			},
		}
	}
	return c
}

func (f *fakeNotionServer) renderChildrenLocked(children []any) []any {
	out := make([]any, 0, len(children))
	for _, ch := range children {
		m, ok := ch.(map[string]any)
		if !ok || m["type"] != "file" {
			out = append(out, ch)
			continue
		}
		fileObj, _ := m["file"].(map[string]any)
		if fileObj != nil && fileObj["type"] == "file" {
			inner, _ := fileObj["file"].(map[string]any)
			baseURL, _ := inner["url"].(string)
			f.signedURLSeq++
			out = append(out, map[string]any{
				"object": "block",
				"type":   "file",
				"file": map[string]any{
					"type": "file",
					"file": map[string]any{
						"url":         fmt.Sprintf("%s?sig=%d", baseURL, f.signedURLSeq),
						"expiry_time": inner["expiry_time"],
					},
					"name":    fileObj["name"],
					"caption": fileObj["caption"],
				},
			})
			continue
		}
		out = append(out, ch)
	}
	return out
}

func (f *fakeNotionServer) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	hook := f.customHook
	f.mu.Unlock()

	if hook != nil && hook(w, r) {
		return
	}

	if strings.HasPrefix(r.URL.Path, "/v1/databases/") {
		if r.Method == http.MethodGet && !strings.HasSuffix(r.URL.Path, "/query") {
			f.handleGetDatabase(w, r)
			return
		}
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/query") {
			f.handleQueryDatabase(w, r)
			return
		}
		f.mu.Lock()
		f.schemaMutCalls++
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
		matCover, err := f.validateCoverLocked(req.Cover)
		if err != nil {
			f.mu.Unlock()
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprintf(w, `{"code":"validation_error","message":%q}`, err.Error())
			return
		}
		matChildren, err := f.validateChildrenLocked(req.Children)
		if err != nil {
			f.mu.Unlock()
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprintf(w, `{"code":"validation_error","message":%q}`, err.Error())
			return
		}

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
			Cover:      matCover,
			Children:   matChildren,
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
		var rec PageRecord
		if ok {
			rec = PageRecord{
				ID:         page.ID,
				URL:        "https://notion.so/" + page.ID,
				Cover:      f.renderCoverLocked(page.Cover),
				Properties: page.Properties,
			}
		}
		f.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"code":"object_not_found","message":"page not found"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(rec)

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
		if req.Cover != nil {
			matCover, err := f.validateCoverLocked(req.Cover)
			if err != nil {
				f.mu.Unlock()
				w.WriteHeader(http.StatusBadRequest)
				_, _ = fmt.Fprintf(w, `{"code":"validation_error","message":%q}`, err.Error())
				return
			}
			page.Cover = matCover
		}
		for k, v := range req.Properties {
			page.Properties[k] = v
		}
		f.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"id":%q}`, pageID)

	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/blocks/") && strings.HasSuffix(r.URL.Path, "/children"):
		pageID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/blocks/"), "/children")
		f.mu.Lock()
		page, ok := f.pages[pageID]
		var rendered []any
		if ok {
			rendered = f.renderChildrenLocked(page.Children)
		}
		f.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"results":  rendered,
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
		matChildren, err := f.validateChildrenLocked(payload.Children)
		if err != nil {
			f.mu.Unlock()
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprintf(w, `{"code":"validation_error","message":%q}`, err.Error())
			return
		}
		page.Children = append(page.Children, matChildren...)
		after := f.afterAppend
		f.mu.Unlock()

		if after != nil && after(w, pageID) {
			return
		}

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

func (f *fakeNotionServer) handleGetDatabase(w http.ResponseWriter, r *http.Request) {
	dbID := strings.TrimPrefix(r.URL.Path, "/v1/databases/")
	f.mu.Lock()
	f.getDBCalls++
	omitNEOID := f.omitNEOIDForDB[dbID]
	f.mu.Unlock()

	props := map[string]DatabasePropertySchema{
		"Name": {Type: "title"},
	}
	if !omitNEOID {
		props["NEO ID"] = DatabasePropertySchema{Type: "rich_text"}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(DatabaseRecord{
		ID:         dbID,
		Properties: props,
	})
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
				Cover:      f.renderCoverLocked(p.Cover),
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
	if rtFilter, ok := filter["rich_text"].(map[string]any); ok {
		if isEmpty, ok := rtFilter["is_empty"].(bool); ok && isEmpty {
			return extractFakeRichText(p.Properties[propName]) == ""
		}
		want, _ := rtFilter["equals"].(string)
		return extractFakeRichText(p.Properties[propName]) == want
	}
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

func extractFakeRichText(prop any) string {
	m, ok := prop.(map[string]any)
	if !ok {
		return ""
	}
	arr, ok := m["rich_text"].([]any)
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
		MaxFileBytes:    1024,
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

func TestStudyHubNotionSink_SchemaPreflightFailsClosedWhenNEOIDMissing(t *testing.T) {
	srv := newFakeNotionServer(t)
	srv.omitNEOIDForDB[testLearningTopicsDBID] = true
	store := newInMemorySyncStore()
	blobStore, _ := repository.NewLocalBlobStore(t.TempDir())
	sink := newTestStudyHubSink(t, srv, store, blobStore, nil)
	snap := buildSyntheticSnapshot(t, blobStore)

	_, err := sink.Sync(context.Background(), snap, model.SnapshotDiff{})
	if !errors.Is(err, ErrSchemaPreflightFailed) {
		t.Fatalf("expected ErrSchemaPreflightFailed, got %v", err)
	}
	if !strings.Contains(err.Error(), testLearningTopicsDBID) || !strings.Contains(err.Error(), "NEO ID") {
		t.Fatalf("expected error to name DB and NEO ID property, got %q", err.Error())
	}
	if srv.createCalls != 0 || srv.updateCalls != 0 || srv.uploadCalls != 0 || len(srv.pages) != 0 {
		t.Fatalf("expected ZERO writes on preflight failure, got create=%d update=%d upload=%d pages=%d",
			srv.createCalls, srv.updateCalls, srv.uploadCalls, len(srv.pages))
	}
}

func TestStudyHubNotionSink_UpfrontPreflightMissingNotesNEOIDProducesZeroWrites(t *testing.T) {
	srv := newFakeNotionServer(t)
	// learning topics and school planner BOTH have NEO ID; ONLY notes is missing it.
	srv.omitNEOIDForDB[testNotesDBID] = true
	store := newInMemorySyncStore()
	blobStore, _ := repository.NewLocalBlobStore(t.TempDir())
	sink := newTestStudyHubSink(t, srv, store, blobStore, nil)
	snap := buildSyntheticSnapshot(t, blobStore)

	_, err := sink.Sync(context.Background(), snap, model.SnapshotDiff{})
	if !errors.Is(err, ErrSchemaPreflightFailed) {
		t.Fatalf("expected ErrSchemaPreflightFailed when notes is missing NEO ID, got %v", err)
	}
	if !strings.Contains(err.Error(), testNotesDBID) || !strings.Contains(err.Error(), "NEO ID") {
		t.Fatalf("expected error to name notes DB and NEO ID, got %q", err.Error())
	}
	if srv.createCalls != 0 || srv.updateCalls != 0 || srv.appendCalls != 0 || srv.uploadCalls != 0 || len(srv.pages) != 0 {
		t.Fatalf("expected ZERO Notion writes across all 3 databases when notes fails upfront preflight, got create=%d update=%d append=%d upload=%d pages=%d",
			srv.createCalls, srv.updateCalls, srv.appendCalls, srv.uploadCalls, len(srv.pages))
	}
}

func TestStudyHubNotionSink_DistinctEntitiesIdenticalNamesSameCourse(t *testing.T) {
	srv := newFakeNotionServer(t)
	store := newInMemorySyncStore()
	blobStore, _ := repository.NewLocalBlobStore(t.TempDir())
	sink := newTestStudyHubSink(t, srv, store, blobStore, nil)

	loc := model.ManilaLocation()
	due1 := time.Date(2026, 5, 10, 0, 0, 0, 0, loc)
	due2 := time.Date(2026, 5, 17, 0, 0, 0, 0, loc)

	snap := model.Snapshot{
		Courses: []model.Course{{
			ID:       "c1",
			RawTitle: "CS101-Term2-SY25-26",
			Term:     "Term2-SY25-26",
			IsActive: true,
		}},
		Lessons: []model.Lesson{{ID: "l1", CourseID: "c1", Title: "Week 1"}},
		Assessments: []model.Assessment{
			{ID: "a1", CourseID: "c1", Kind: model.AssessmentKindDropbox, Title: "Weekly Reflection", DueAt: &due1, SubmissionStatus: model.SubmissionStatusPending},
			{ID: "a2", CourseID: "c1", Kind: model.AssessmentKindDropbox, Title: "Weekly Reflection", DueAt: &due2, SubmissionStatus: model.SubmissionStatusPending},
		},
		Sections: []model.LessonSection{
			{ID: "s1", LessonID: "l1", Title: "Overview", ContentKind: model.ContentKindHTML},
			{ID: "s2", LessonID: "l1", Title: "Overview", ContentKind: model.ContentKindHTML},
		},
	}
	model.NewDiffEngine().StampHashes(&snap)

	report, err := sink.Sync(context.Background(), snap, model.SnapshotDiff{})
	if err != nil {
		t.Fatalf("Sync failed: %v", err)
	}
	if report.AssessmentsCreated != 2 || report.NotesCreated != 2 {
		t.Fatalf("expected 2 separate assessments & 2 separate notes, got %+v", report)
	}

	mA1, _ := store.GetNotionSyncMapping(context.Background(), model.EntityTypeAssessment, "a1")
	mA2, _ := store.GetNotionSyncMapping(context.Background(), model.EntityTypeAssessment, "a2")
	if mA1.NotionPageID == mA2.NotionPageID {
		t.Fatalf("distinct assessments aliased to same page %s", mA1.NotionPageID)
	}
	if got := extractFakeRichText(srv.pages[mA1.NotionPageID].Properties["NEO ID"]); got != "assessment:a1" {
		t.Fatalf("a1 NEO ID = %q, want assessment:a1", got)
	}
	if got := extractFakeRichText(srv.pages[mA2.NotionPageID].Properties["NEO ID"]); got != "assessment:a2" {
		t.Fatalf("a2 NEO ID = %q, want assessment:a2", got)
	}

	mS1, _ := store.GetNotionSyncMapping(context.Background(), model.EntityTypeSection, "s1")
	mS2, _ := store.GetNotionSyncMapping(context.Background(), model.EntityTypeSection, "s2")
	if mS1.NotionPageID == mS2.NotionPageID {
		t.Fatalf("distinct sections aliased to same page %s", mS1.NotionPageID)
	}
}

func TestStudyHubNotionSink_ExistingManualSameTitleRowPreserved(t *testing.T) {
	srv := newFakeNotionServer(t)
	store := newInMemorySyncStore()
	blobStore, _ := repository.NewLocalBlobStore(t.TempDir())
	sink := newTestStudyHubSink(t, srv, store, blobStore, nil)

	// Seed a manual user-created row in `school planner` with the SAME title and NO `NEO ID`.
	manualTitle := map[string]any{"title": []any{map[string]any{"text": map[string]any{"content": "Lab 1: Shell Basics"}}}}
	srv.pages["manual-page-1"] = &fakeNotionPage{
		ID:         "manual-page-1",
		DatabaseID: testSchoolPlannerDBID,
		Properties: map[string]any{
			"Name":  manualTitle,
			"Done?": map[string]any{"checkbox": true},
		},
		Children: []any{map[string]any{"type": "paragraph", "text": "My manual task"}},
	}

	loc := model.ManilaLocation()
	due := time.Date(2026, 5, 2, 0, 0, 0, 0, loc)
	snap := model.Snapshot{
		Assessments: []model.Assessment{{
			ID:               "assess-dateonly",
			CourseID:         "c1",
			Kind:             model.AssessmentKindDropbox,
			Title:            "Lab 1: Shell Basics",
			DueAt:            &due,
			SubmissionStatus: model.SubmissionStatusPending,
		}},
	}
	model.NewDiffEngine().StampHashes(&snap)

	report, err := sink.Sync(context.Background(), snap, model.SnapshotDiff{})
	if err != nil {
		t.Fatalf("Sync failed: %v", err)
	}
	if report.AssessmentsCreated != 1 {
		t.Fatalf("expected synced entity to create its own page, got %+v", report)
	}
	m, _ := store.GetNotionSyncMapping(context.Background(), model.EntityTypeAssessment, "assess-dateonly")
	if m.NotionPageID == "manual-page-1" {
		t.Fatal("synced entity MUST NOT claim a manual same-title row without NEO ID!")
	}
	// Verify manual row is completely untouched (no NEO ID added, Done? still true).
	if _, hasNEOID := srv.pages["manual-page-1"].Properties["NEO ID"]; hasNEOID {
		t.Fatal("manual row was mutated with NEO ID!")
	}
	if srv.pages["manual-page-1"].Properties["Done?"].(map[string]any)["checkbox"] != true {
		t.Fatal("manual row Done? was mutated!")
	}
}

func TestStudyHubNotionSink_DuplicatePageMappingPrevented(t *testing.T) {
	srv := newFakeNotionServer(t)
	store := newInMemorySyncStore()
	blobStore, _ := repository.NewLocalBlobStore(t.TempDir())
	sink := newTestStudyHubSink(t, srv, store, blobStore, nil)

	// Seed a page in Notion owned by assessment:a1, and also pre-map a1 -> shared-page-1 in store.
	srv.pages["shared-page-1"] = &fakeNotionPage{
		ID:         "shared-page-1",
		DatabaseID: testSchoolPlannerDBID,
		Properties: map[string]any{
			"Name":   map[string]any{"title": []any{map[string]any{"text": map[string]any{"content": "Task"}}}},
			"NEO ID": map[string]any{"rich_text": []any{map[string]any{"text": map[string]any{"content": "assessment:a2"}}}},
		},
	}
	_ = store.UpsertNotionSyncMapping(context.Background(), model.NotionSyncMapping{
		EntityType:       model.EntityTypeAssessment,
		EntityID:         "a1",
		NotionPageID:     "shared-page-1",
		NotionDatabaseID: testSchoolPlannerDBID,
		LastSyncedHash:   "h1",
		SyncStatus:       model.NotionSyncStatusSynced,
	})

	snap := model.Snapshot{
		Assessments: []model.Assessment{{
			ID:               "a2",
			CourseID:         "c1",
			Kind:             model.AssessmentKindDropbox,
			Title:            "Task",
			SubmissionStatus: model.SubmissionStatusPending,
		}},
	}
	model.NewDiffEngine().StampHashes(&snap)

	report, err := sink.Sync(context.Background(), snap, model.SnapshotDiff{})
	if !errors.Is(err, ErrPartialSync) {
		t.Fatalf("expected ErrPartialSync when duplicate page mapping detected, got %v", err)
	}
	if !strings.Contains(report.ErrorSummary(), ErrDuplicatePageMapping.Error()) {
		t.Fatalf("expected ErrDuplicatePageMapping in report, got %q", report.ErrorSummary())
	}
	if srv.createCalls != 0 || srv.updateCalls != 0 {
		t.Fatalf("expected 0 writes on duplicate page mapping conflict, got create=%d update=%d", srv.createCalls, srv.updateCalls)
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
	if srv.schemaMutCalls != 0 {
		t.Fatalf("schemaMutCalls = %d, want 0", srv.schemaMutCalls)
	}

	// Verify course page: template_id, NO children, Semester=SM 2, NEO ID, Wikimedia cover.
	courseMap, _ := store.GetNotionSyncMapping(context.Background(), model.EntityTypeCourse, "course-cs101")
	coursePage := srv.pages[courseMap.NotionPageID]
	if coursePage.TemplateID != "tpl-course-1" || len(coursePage.Children) != 0 {
		t.Fatalf("course template=%q children=%d, want tpl-course-1 / 0", coursePage.TemplateID, len(coursePage.Children))
	}
	if got := extractFakeRichText(coursePage.Properties["NEO ID"]); got != "course:course-cs101" {
		t.Fatalf("course NEO ID = %q, want course:course-cs101", got)
	}

	// Verify notes page cover is stored as Notion-hosted type="file" (NOT type="file_upload")!
	secMap, _ := store.GetNotionSyncMapping(context.Background(), model.EntityTypeSection, "sec-1")
	secPage := srv.pages[secMap.NotionPageID]
	if secPage.Cover == nil || secPage.Cover.Type != "file" || secPage.Cover.File == nil || secPage.Cover.FileUpload != nil {
		t.Fatalf("expected Notion-hosted type=file cover without file_upload.id, got %+v", secPage.Cover)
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

func TestStudyHubNotionSink_HostedFileRotatingSignedURLReconciliation(t *testing.T) {
	srv := newFakeNotionServer(t)
	store := newInMemorySyncStore()
	blobStore, _ := repository.NewLocalBlobStore(t.TempDir())
	sink := newTestStudyHubSink(t, srv, store, blobStore, nil)
	snap := buildSyntheticSnapshot(t, blobStore)

	if _, err := sink.Sync(context.Background(), snap, model.SnapshotDiff{}); err != nil {
		t.Fatalf("initial Sync: %v", err)
	}

	// Verify GET /v1/blocks/{id}/children returns rotating signed URLs on type="file" blocks.
	secMap, _ := store.GetNotionSyncMapping(context.Background(), model.EntityTypeSection, "sec-1")
	blocks1, err := sink.client.ListBlockChildren(context.Background(), secMap.NotionPageID)
	if err != nil {
		t.Fatalf("ListBlockChildren 1: %v", err)
	}
	blocks2, err := sink.client.ListBlockChildren(context.Background(), secMap.NotionPageID)
	if err != nil {
		t.Fatalf("ListBlockChildren 2: %v", err)
	}
	var url1, url2 string
	for _, b := range blocks1 {
		if b.Type == "file" && b.File != nil && b.File.File != nil {
			url1 = b.File.File.URL
			if b.File.FileUpload != nil {
				t.Fatal("real Notion file block must NOT expose file_upload.id")
			}
		}
	}
	for _, b := range blocks2 {
		if b.Type == "file" && b.File != nil && b.File.File != nil {
			url2 = b.File.File.URL
		}
	}
	if url1 == "" || url2 == "" || url1 == url2 {
		t.Fatalf("expected rotating temporary signed URLs across reads, got %q and %q", url1, url2)
	}

	// Edit section title so reconciliation runs GetPage + ListBlockChildren against rotating signed URLs.
	origChildren := len(srv.pages[secMap.NotionPageID].Children)
	snap.Sections[0].Title = "1.1 Intro Slides (Title Edit)"
	model.NewDiffEngine().StampHashes(&snap)

	srv.resetCounts()
	if _, err := sink.Sync(context.Background(), snap, model.SnapshotDiff{}); err != nil {
		t.Fatalf("reconcile Sync: %v", err)
	}
	if srv.uploadCalls != 0 || srv.appendCalls != 0 {
		t.Fatalf("expected 0 uploads and 0 appends when PDF already attached via caption marker, got upload=%d append=%d",
			srv.uploadCalls, srv.appendCalls)
	}
	if len(srv.pages[secMap.NotionPageID].Children) != origChildren {
		t.Fatalf("children count changed from %d to %d", origChildren, len(srv.pages[secMap.NotionPageID].Children))
	}
}

func TestStudyHubNotionSink_LostAppendBlockChildrenResponseRecovery(t *testing.T) {
	srv := newFakeNotionServer(t)
	store := newInMemorySyncStore()
	blobStore, _ := repository.NewLocalBlobStore(t.TempDir())
	pdfMeta, _ := blobStore.Put(context.Background(), []byte("%PDF-1.7 lecture"), ".pdf")

	snap := model.Snapshot{
		Courses: []model.Course{{ID: "c1", RawTitle: "CS401-Term2-SY25-26", Term: "Term2-SY25-26", IsActive: true}},
		Lessons: []model.Lesson{{ID: "l1", CourseID: "c1", Title: "Week 1"}},
		Sections: []model.LessonSection{{
			ID:          "s1",
			LessonID:    "l1",
			Title:       "Lecture 1",
			ContentKind: model.ContentKindFlowPaperPDF,
		}},
	}
	model.NewDiffEngine().StampHashes(&snap)

	sink1 := newTestStudyHubSink(t, srv, store, blobStore, nil)
	if _, err := sink1.Sync(context.Background(), snap, model.SnapshotDiff{}); err != nil {
		t.Fatalf("run 1 Sync: %v", err)
	}

	// Add a PDF; server persists AppendBlockChildren then drops TCP connection!
	snap.Documents = []model.LessonDocument{{
		ID:         "doc-lost-append",
		SectionID:  "s1",
		Filename:   "lecture.pdf",
		Source:     model.DocumentSourceFlowPaperPDF,
		StorageKey: pdfMeta.StorageKey,
		SizeBytes:  pdfMeta.SizeBytes,
		SHA256:     pdfMeta.SHA256,
	}}
	model.NewDiffEngine().StampHashes(&snap)

	srv.mu.Lock()
	srv.afterAppend = func(w http.ResponseWriter, _ string) bool {
		hj, ok := w.(http.Hijacker)
		if ok {
			if conn, _, err := hj.Hijack(); err == nil {
				_ = conn.Close()
			}
		}
		return true
	}
	srv.mu.Unlock()

	srv.resetCounts()
	_, err := sink1.Sync(context.Background(), snap, model.SnapshotDiff{})
	if !errors.Is(err, ErrPartialSync) {
		t.Fatalf("expected ErrPartialSync on lost AppendBlockChildren response, got %v", err)
	}
	srv.mu.Lock()
	gotAppendsRun2 := srv.appendCalls
	srv.afterAppend = nil
	srv.mu.Unlock()
	if gotAppendsRun2 != 1 {
		t.Fatalf("run 2 appendCalls = %d, want 1 (non-idempotent AppendBlockChildren must NOT blindly retry)", gotAppendsRun2)
	}

	// Restart with fresh sink: ListBlockChildren sees hosted type="file" block with caption marker -> 0 duplicate blocks/uploads!
	secMap, _ := store.GetNotionSyncMapping(context.Background(), model.EntityTypeSection, "s1")
	childrenBefore := len(srv.pages[secMap.NotionPageID].Children)
	srv.resetCounts()
	sink2 := newTestStudyHubSink(t, srv, store, blobStore, nil)
	if _, err := sink2.Sync(context.Background(), snap, model.SnapshotDiff{}); err != nil {
		t.Fatalf("recovery Sync failed: %v", err)
	}
	if srv.uploadCalls != 0 || srv.appendCalls != 0 {
		t.Fatalf("recovery expected 0 uploads and 0 appends (block already persisted), got upload=%d append=%d",
			srv.uploadCalls, srv.appendCalls)
	}
	if len(srv.pages[secMap.NotionPageID].Children) != childrenBefore {
		t.Fatalf("children grew from %d to %d (duplicate PDF block!)", childrenBefore, len(srv.pages[secMap.NotionPageID].Children))
	}
}

func TestStudyHubNotionSink_ExpiredUnattachedFileUploadRecovery(t *testing.T) {
	srv := newFakeNotionServer(t)
	store := newInMemorySyncStore()
	blobStore, _ := repository.NewLocalBlobStore(t.TempDir())
	pdfMeta, _ := blobStore.Put(context.Background(), []byte("%PDF-1.7 expires"), ".pdf")

	snap := model.Snapshot{
		Courses: []model.Course{{ID: "c1", RawTitle: "CS402-Term2-SY25-26", Term: "Term2-SY25-26", IsActive: true}},
		Lessons: []model.Lesson{{ID: "l1", CourseID: "c1", Title: "Week 1"}},
		Sections: []model.LessonSection{{
			ID:          "s1",
			LessonID:    "l1",
			Title:       "Lecture Expiring Upload",
			ContentKind: model.ContentKindFlowPaperPDF,
		}},
	}
	model.NewDiffEngine().StampHashes(&snap)

	sink1 := newTestStudyHubSink(t, srv, store, blobStore, nil)
	if _, err := sink1.Sync(context.Background(), snap, model.SnapshotDiff{}); err != nil {
		t.Fatalf("run 1 Sync: %v", err)
	}

	// Add PDF, fail AppendBlockChildren so the upload is persisted but unattached.
	snap.Documents = []model.LessonDocument{{
		ID:         "doc-exp",
		SectionID:  "s1",
		Filename:   "expiring.pdf",
		Source:     model.DocumentSourceFlowPaperPDF,
		StorageKey: pdfMeta.StorageKey,
		SizeBytes:  pdfMeta.SizeBytes,
		SHA256:     pdfMeta.SHA256,
	}}
	model.NewDiffEngine().StampHashes(&snap)

	srv.customHook = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/v1/blocks/") {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"code":"internal_server_error","message":"temp fail"}`))
			return true
		}
		return false
	}
	_, err := sink1.Sync(context.Background(), snap, model.SnapshotDiff{})
	if !errors.Is(err, ErrPartialSync) {
		t.Fatalf("expected ErrPartialSync, got %v", err)
	}
	oldUploadID, _ := store.GetDocumentNotionFileUploadID(context.Background(), "doc-exp")
	if oldUploadID == "" {
		t.Fatal("expected doc-exp upload ID to be persisted")
	}

	// Now EXPIRE the unattached file_upload in Notion before recovery!
	srv.customHook = nil
	srv.expireUpload(oldUploadID)
	srv.resetCounts()

	sink2 := newTestStudyHubSink(t, srv, store, blobStore, nil)
	if _, err := sink2.Sync(context.Background(), snap, model.SnapshotDiff{}); err != nil {
		t.Fatalf("recovery Sync with expired upload failed: %v", err)
	}
	if srv.uploadCalls != 1 {
		t.Fatalf("expected exactly 1 re-upload on expired file_upload, got %d", srv.uploadCalls)
	}
	newUploadID, _ := store.GetDocumentNotionFileUploadID(context.Background(), "doc-exp")
	if newUploadID == "" || newUploadID == oldUploadID {
		t.Fatalf("expected fresh upload ID persisted in store, old=%q new=%q", oldUploadID, newUploadID)
	}
	secMap, _ := store.GetNotionSyncMapping(context.Background(), model.EntityTypeSection, "s1")
	rawBlocks, _ := json.Marshal(srv.pages[secMap.NotionPageID].Children)
	if !strings.Contains(string(rawBlocks), "[neolms-doc:doc-exp]") {
		t.Fatalf("expected re-uploaded PDF block with caption marker, got %s", string(rawBlocks))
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
	assessPage.Properties["Done?"] = map[string]any{"checkbox": true}
	assessPage.Properties["color code"] = map[string]any{"rich_text": []map[string]any{{"text": map[string]any{"content": "blue"}}}}
	assessPage.Properties["Module"] = map[string]any{"relation": []map[string]any{{"id": "mod-1"}}}
	assessPage.Children = append(assessPage.Children, map[string]any{"type": "paragraph", "text": "My manual study notes"})

	secMap, _ := store.GetNotionSyncMapping(context.Background(), model.EntityTypeSection, "sec-1")
	secPage := srv.pages[secMap.NotionPageID]
	secPage.Properties["Tags"] = map[string]any{"multi_select": []map[string]any{{"name": "Midterm"}}}
	secPage.Properties["next review"] = map[string]any{"date": map[string]any{"start": "2026-05-10"}}
	secPage.Cover = &PageCover{Type: "external", External: &ExternalFile{URL: "https://example.com/user-note-cover.jpg"}}
	origNoteChildren := len(secPage.Children)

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
		t.Fatalf("createCalls = %d, want 0", srv.createCalls)
	}
	if report.CoursesUpdated != 1 || report.AssessmentsUpdated != 1 || report.NotesUpdated != 1 {
		t.Fatalf("expected 1 update each, got %+v", report)
	}

	gotDue := assessPage.Properties["Due Date"].(map[string]any)["date"].(map[string]any)["start"]
	if gotDue != "2026-05-05T23:59:00+08:00" {
		t.Fatalf("updated Due Date = %v, want 2026-05-05T23:59:00+08:00", gotDue)
	}
	if assessPage.Properties["Done?"].(map[string]any)["checkbox"] != true {
		t.Fatal("user-checked Done? was clobbered!")
	}
	if coursePage.Cover.External.URL != "https://example.com/my-custom-cover.jpg" {
		t.Fatalf("course custom cover overwritten: %+v", coursePage.Cover)
	}
	if secPage.Cover.External.URL != "https://example.com/user-note-cover.jpg" {
		t.Fatalf("note custom cover overwritten: %+v", secPage.Cover)
	}
	if len(secPage.Children) != origNoteChildren || srv.uploadCalls != 0 {
		t.Fatalf("note children=%d (orig=%d) uploadCalls=%d", len(secPage.Children), origNoteChildren, srv.uploadCalls)
	}
}

func TestStudyHubNotionSink_CrashRecoveryFailedMappingUpsert(t *testing.T) {
	srv := newFakeNotionServer(t)
	store := newInMemorySyncStore()
	blobStore, _ := repository.NewLocalBlobStore(t.TempDir())
	snap := buildSyntheticSnapshot(t, blobStore)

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

	store.failUpsertHook = nil
	srv.resetCounts()
	sink2 := newTestStudyHubSink(t, srv, store, blobStore, nil)

	report2, err := sink2.Sync(context.Background(), snap, model.SnapshotDiff{})
	if err != nil {
		t.Fatalf("recovery Sync failed: %v", err)
	}
	if srv.createCalls != 0 || len(srv.pages) != pagesAfterRun1 {
		t.Fatalf("recovery created duplicates: createCalls=%d pages=%d (before=%d)", srv.createCalls, len(srv.pages), pagesAfterRun1)
	}
	if report2.CoursesUpdated != 1 || report2.AssessmentsUpdated != 1 {
		t.Fatalf("expected adopted course & assessment to reconcile via update, got %+v", report2)
	}
}

func TestStudyHubNotionSink_LostResponseOnCreatePageRecovery(t *testing.T) {
	srv := newFakeNotionServer(t)
	store := newInMemorySyncStore()
	blobStore, _ := repository.NewLocalBlobStore(t.TempDir())

	snap := model.Snapshot{
		Courses: []model.Course{{
			ID:       "course-cs101",
			RawTitle: "CS101-COURSE-Term2-SY25-26",
			Term:     "Term2-SY25-26",
			IsActive: true,
		}},
	}
	model.NewDiffEngine().StampHashes(&snap)

	srv.mu.Lock()
	srv.afterCreate = func(w http.ResponseWriter, _ string) bool {
		hj, ok := w.(http.Hijacker)
		if ok {
			if conn, _, err := hj.Hijack(); err == nil {
				_ = conn.Close()
			}
		}
		return true
	}
	srv.mu.Unlock()

	sink1 := newTestStudyHubSink(t, srv, store, blobStore, func(c *StudyHubConfig) {
		c.MaxRetries = 3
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
	if gotCreateCalls != 1 || gotPages != 1 {
		t.Fatalf("run 1 createCalls=%d pages=%d, want 1/1", gotCreateCalls, gotPages)
	}

	srv.resetCounts()
	sink2 := newTestStudyHubSink(t, srv, store, blobStore, nil)
	report2, err := sink2.Sync(context.Background(), snap, model.SnapshotDiff{})
	if err != nil {
		t.Fatalf("recovery Sync failed: %v", err)
	}
	srv.mu.Lock()
	gotCreateCalls2 := srv.createCalls
	gotPages2 := len(srv.pages)
	srv.mu.Unlock()
	if gotCreateCalls2 != 0 || gotPages2 != 1 || report2.CoursesUpdated != 1 {
		t.Fatalf("recovery createCalls=%d pages=%d updated=%d, want 0/1/1", gotCreateCalls2, gotPages2, report2.CoursesUpdated)
	}
}

func TestStudyHubNotionSink_AmbiguousMatchFailsClosed(t *testing.T) {
	srv := newFakeNotionServer(t)
	store := newInMemorySyncStore()
	blobStore, _ := repository.NewLocalBlobStore(t.TempDir())

	dupNEOID := map[string]any{"rich_text": []any{map[string]any{"text": map[string]any{"content": "course:course-cs101"}}}}
	srv.pages["dup-1"] = &fakeNotionPage{
		ID:         "dup-1",
		DatabaseID: testLearningTopicsDBID,
		Properties: map[string]any{"NEO ID": dupNEOID},
	}
	srv.pages["dup-2"] = &fakeNotionPage{
		ID:         "dup-2",
		DatabaseID: testLearningTopicsDBID,
		Properties: map[string]any{"NEO ID": dupNEOID},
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
	if !errors.Is(err, ErrPartialSync) || srv.createCalls != 0 || len(srv.pages) != 2 {
		t.Fatalf("expected fail-closed on ambiguous NEO ID match, err=%v createCalls=%d pages=%d", err, srv.createCalls, len(srv.pages))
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
		Courses: []model.Course{{ID: "c1", RawTitle: "CS301-Term2-SY25-26", Term: "Term2-SY25-26", IsActive: true}},
		Lessons: []model.Lesson{{ID: "l1", CourseID: "c1", Title: "Week 1"}},
		Sections: []model.LessonSection{{
			ID:                   "s1",
			LessonID:             "l1",
			Title:                "Lecture 1",
			ContentKind:          model.ContentKindFlowPaperPDF,
			CoverImageStorageKey: imgMeta.StorageKey,
		}},
		Documents: []model.LessonDocument{{
			ID:         "doc-img",
			SectionID:  "s1",
			Filename:   "cover.png",
			Source:     model.DocumentSourceInlineImage,
			StorageKey: imgMeta.StorageKey,
			SizeBytes:  imgMeta.SizeBytes,
			SHA256:     imgMeta.SHA256,
		}},
	}
	model.NewDiffEngine().StampHashes(&snap)

	sink1 := newTestStudyHubSink(t, srv, store, blobStore, nil)
	if _, err := sink1.Sync(context.Background(), snap, model.SnapshotDiff{}); err != nil {
		t.Fatalf("run 1 Sync: %v", err)
	}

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
	if _, err := sink2.Sync(context.Background(), snap, model.SnapshotDiff{}); !errors.Is(err, ErrPartialSync) {
		t.Fatalf("expected ErrPartialSync, got %v", err)
	}

	srv.customHook = nil
	srv.resetCounts()
	sink3 := newTestStudyHubSink(t, srv, store, blobStore, nil)
	report3, err := sink3.Sync(context.Background(), snap, model.SnapshotDiff{})
	if err != nil {
		t.Fatalf("run 3 recovery Sync failed: %v", err)
	}
	if srv.uploadCalls != 0 || report3.FilesReused != 1 || srv.appendCalls != 1 {
		t.Fatalf("recovery uploadCalls=%d reused=%d appendCalls=%d, want 0/1/1 (cover already recovered on run 2; PDF upload reused)", srv.uploadCalls, report3.FilesReused, srv.appendCalls)
	}
	secPage := srv.pages[secMap.NotionPageID]
	if secPage.Cover == nil || secPage.Cover.Type != "file" {
		t.Fatalf("expected cover recovered as hosted file, got %+v", secPage.Cover)
	}
	rawBlocks, _ := json.Marshal(secPage.Children)
	if !strings.Contains(string(rawBlocks), "[neolms-doc:doc-pdf]") {
		t.Fatalf("expected PDF caption marker in children, got %s", string(rawBlocks))
	}

	// Subsequent title edit -> 0 uploads, 0 appends, 0 duplicates.
	childrenAfter := len(secPage.Children)
	snap.Sections[0].Title = "Lecture 1 (Revised)"
	model.NewDiffEngine().StampHashes(&snap)
	srv.resetCounts()
	if _, err := sink3.Sync(context.Background(), snap, model.SnapshotDiff{}); err != nil {
		t.Fatalf("run 4 Sync failed: %v", err)
	}
	if srv.uploadCalls != 0 || srv.appendCalls != 0 || len(secPage.Children) != childrenAfter {
		t.Fatalf("run 4 upload=%d append=%d children=%d (want 0/0/%d)", srv.uploadCalls, srv.appendCalls, len(secPage.Children), childrenAfter)
	}
}

func TestStudyHubNotionSink_OversizedFileFallbackAndDeduplication(t *testing.T) {
	srv := newFakeNotionServer(t)
	store := newInMemorySyncStore()
	blobStore, _ := repository.NewLocalBlobStore(t.TempDir())

	bigPDF := make([]byte, 2048)
	for i := range bigPDF {
		bigPDF[i] = 'A'
	}
	meta, _ := blobStore.Put(context.Background(), bigPDF, ".pdf")

	sink := newTestStudyHubSink(t, srv, store, blobStore, func(c *StudyHubConfig) {
		c.MaxFileBytes = 512
		c.FallbackBaseURL = "https://neolms.tailnet.ts.net"
	})

	snap := model.Snapshot{
		Courses: []model.Course{{ID: "c1", RawTitle: "CS201-Term2-SY25-26", Term: "Term2-SY25-26", IsActive: true}},
		Lessons: []model.Lesson{{ID: "l1", CourseID: "c1", Title: "Week 1"}},
		Sections: []model.LessonSection{{ID: "s1", LessonID: "l1", Title: "Big Deck", ContentKind: model.ContentKindFlowPaperPDF}},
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
		t.Fatalf("Sync failed: %v", err)
	}
	if report.FilesFallback != 1 || srv.uploadCalls != 0 {
		t.Fatalf("fallback=%d uploadCalls=%d, want 1/0", report.FilesFallback, srv.uploadCalls)
	}

	secMap, _ := store.GetNotionSyncMapping(context.Background(), model.EntityTypeSection, "s1")
	secPage := srv.pages[secMap.NotionPageID]
	childrenBefore := len(secPage.Children)

	snap.Sections[0].Title = "Big Deck (Updated)"
	snap.Sections[0].BodyMarkdown = "Updated summary"
	model.NewDiffEngine().StampHashes(&snap)

	srv.resetCounts()
	if _, err := sink.Sync(context.Background(), snap, model.SnapshotDiff{}); err != nil {
		t.Fatalf("second Sync failed: %v", err)
	}
	if srv.appendCalls != 0 || len(secPage.Children) != childrenBefore {
		t.Fatalf("oversized fallback duplicated: appendCalls=%d children=%d (before=%d)", srv.appendCalls, len(secPage.Children), childrenBefore)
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
		Sections: []model.LessonSection{{ID: "s-orphan", LessonID: "l-orphan", Title: "Orphan Note", ContentKind: model.ContentKindHTML}},
		Assessments: []model.Assessment{{
			ID: "a-orphan", CourseID: "course-missing", Kind: model.AssessmentKindDropbox,
			Title: "Orphan Homework", DueAt: &due, SubmissionStatus: model.SubmissionStatusPending,
		}},
	}
	model.NewDiffEngine().StampHashes(&snap)

	report, err := sink.Sync(context.Background(), snap, model.SnapshotDiff{})
	if err != nil {
		t.Fatalf("Sync failed: %v", err)
	}
	if report.AssessmentsCreated != 1 || report.NotesCreated != 1 {
		t.Fatalf("expected orphan assessment and note to sync, got %+v", report)
	}
	aMap, _ := store.GetNotionSyncMapping(context.Background(), model.EntityTypeAssessment, "a-orphan")
	if _, hasCourse := srv.pages[aMap.NotionPageID].Properties["learning topics"]; hasCourse {
		t.Fatal("expected learning topics relation omitted when unmapped")
	}
}

func TestStudyHubNotionSink_ContextCancellationStopsCleanly(t *testing.T) {
	srv := newFakeNotionServer(t)
	store := newInMemorySyncStore()
	blobStore, _ := repository.NewLocalBlobStore(t.TempDir())
	sink := newTestStudyHubSink(t, srv, store, blobStore, nil)
	snap := buildSyntheticSnapshot(t, blobStore)

	ctx, cancel := context.WithCancel(context.Background())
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
	allow, _ := compileFilterPatterns([]string{"SPECIAL-HUB"})
	deny, _ := compileFilterPatterns([]string{"PE101"})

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

func TestStudyHubNotionSink_RestoresEmptyNEOIDOnMappedPageAfterSchemaRecreate(t *testing.T) {
	srv := newFakeNotionServer(t)
	store := newInMemorySyncStore()
	blobStore, _ := repository.NewLocalBlobStore(t.TempDir())
	sink := newTestStudyHubSink(t, srv, store, blobStore, nil)
	snap := buildSyntheticSnapshot(t, blobStore)

	// 1. Initial sync creates course, assessment, and note with NEO IDs.
	if _, err := sink.Sync(context.Background(), snap, model.SnapshotDiff{}); err != nil {
		t.Fatalf("initial Sync: %v", err)
	}

	secMap, _ := store.GetNotionSyncMapping(context.Background(), model.EntityTypeSection, "sec-1")
	if secMap == nil || secMap.NotionPageID == "" {
		t.Fatal("expected sec-1 mapping after initial sync")
	}

	// Add manual edits on sec-1 (Tags, custom cover, manual body note) AND an
	// unmapped manual row in `notes` that also has an empty NEO ID.
	const customCoverURL = "https://upload.wikimedia.org/wikipedia/commons/manual-custom-cover.jpg"
	srv.mu.Lock()
	secPage := srv.pages[secMap.NotionPageID]
	secPage.Cover = &PageCover{Type: "external", External: &ExternalFile{URL: customCoverURL}}
	secPage.Properties["Tags"] = map[string]any{"multi_select": []map[string]any{{"name": "need to review"}}}
	secPage.Children = append(secPage.Children, map[string]any{
		"object": "block",
		"type":   "paragraph",
		"paragraph": map[string]any{
			"rich_text": []map[string]any{{"type": "text", "text": map[string]any{"content": "manual note survives"}}},
		},
	})
	// Simulate dropping and recreating `NEO ID` on `notes` (existing page loses its NEO ID value).
	delete(secPage.Properties, "NEO ID")
	// Add an unrelated manual note without NEO ID — must remain untouched.
	manualNoteID := "manual-note-empty-neoid"
	srv.pages[manualNoteID] = &fakeNotionPage{
		ID:         manualNoteID,
		DatabaseID: testNotesDBID,
		Properties: map[string]any{
			"Name": map[string]any{"title": []any{map[string]any{"text": map[string]any{"content": "My Manual Study Note"}}}},
		},
	}
	srv.mu.Unlock()

	// 2. Re-sync with IDENTICAL unchanged snapshot (local cached hash still matches!).
	srv.resetCounts()
	rep2, err := sink.Sync(context.Background(), snap, model.SnapshotDiff{})
	if err != nil {
		t.Fatalf("healing Sync: %v", err)
	}
	if rep2.NotesUpdated != 1 || rep2.NotesCreated != 0 {
		t.Fatalf("expected exactly 1 healed note update and 0 creates, got %+v", rep2)
	}
	if rep2.CoursesUpdated != 0 || rep2.AssessmentsUpdated != 0 {
		t.Fatalf("expected intact course/assessment to stay skipped, got %+v", rep2)
	}
	if rep2.FilesUploaded != 0 || srv.uploadCalls != 0 || srv.appendCalls != 0 {
		t.Fatalf("expected zero file re-uploads or duplicate block appends during NEO ID heal, got uploads=%d appends=%d",
			srv.uploadCalls, srv.appendCalls)
	}

	// Verify sec-1 NEO ID was restored AND manual edits (exact Tag value, custom
	// cover, manual paragraph, single PDF block) survived, while manual note stayed untouched.
	srv.mu.Lock()
	healedPage := srv.pages[secMap.NotionPageID]
	healedNEOID := extractFakeRichText(healedPage.Properties["NEO ID"])
	healedCover := healedPage.Cover
	healedTagsRaw := healedPage.Properties["Tags"]
	healedChildren := append([]any(nil), healedPage.Children...)
	manualNoteNEOID := extractFakeRichText(srv.pages[manualNoteID].Properties["NEO ID"])
	srv.mu.Unlock()

	if healedNEOID != "section:sec-1" {
		t.Fatalf("expected healed NEO ID section:sec-1, got %q", healedNEOID)
	}
	if healedCover == nil || healedCover.Type != "external" || healedCover.External == nil || healedCover.External.URL != customCoverURL {
		t.Fatalf("expected manual custom cover preserved, got %+v", healedCover)
	}
	tagsBytes, _ := json.Marshal(healedTagsRaw)
	var parsedTags struct {
		MultiSelect []struct {
			Name string `json:"name"`
		} `json:"multi_select"`
	}
	if err := json.Unmarshal(tagsBytes, &parsedTags); err != nil {
		t.Fatalf("unmarshal Tags: %v", err)
	}
	if len(parsedTags.MultiSelect) != 1 || parsedTags.MultiSelect[0].Name != "need to review" {
		t.Fatalf("expected exact manual Tag [need to review], got %+v", parsedTags.MultiSelect)
	}
	manualParaFound := false
	pdfBlockCount := 0
	for _, ch := range healedChildren {
		b, _ := json.Marshal(ch)
		if strings.Contains(string(b), "manual note survives") {
			manualParaFound = true
		}
		var blk struct {
			Type string `json:"type"`
		}
		_ = json.Unmarshal(b, &blk)
		if blk.Type == "file" || blk.Type == "pdf" {
			pdfBlockCount++
		}
	}
	if !manualParaFound {
		t.Fatal("expected manual paragraph block to survive NEO ID heal")
	}
	if pdfBlockCount != 1 {
		t.Fatalf("expected exactly 1 PDF/file block after NEO ID heal, got %d", pdfBlockCount)
	}
	if manualNoteNEOID != "" {
		t.Fatalf("expected unmapped manual note to remain untouched (empty NEO ID), got %q", manualNoteNEOID)
	}

	// 3. Subsequent identical rerun must return to ZERO Notion writes.
	srv.resetCounts()
	rep3, err := sink.Sync(context.Background(), snap, model.SnapshotDiff{})
	if err != nil {
		t.Fatalf("post-heal rerun Sync: %v", err)
	}
	if srv.createCalls != 0 || srv.updateCalls != 0 || srv.appendCalls != 0 || srv.uploadCalls != 0 {
		t.Fatalf("expected zero Notion writes on post-heal rerun, got create=%d update=%d append=%d upload=%d (rep=%+v)",
			srv.createCalls, srv.updateCalls, srv.appendCalls, srv.uploadCalls, rep3)
	}

	// 4. Remove ONLY the local mapping for sec-1 and re-sync: the healed NEO ID
	// must allow clean adoption of the exact same Notion page with zero duplicates.
	store.mu.Lock()
	delete(store.mappings, model.EntityKey{Type: model.EntityTypeSection, ID: "sec-1"})
	store.mu.Unlock()

	srv.resetCounts()
	rep4, err := sink.Sync(context.Background(), snap, model.SnapshotDiff{})
	if err != nil {
		t.Fatalf("post-heal adoption Sync: %v", err)
	}
	if srv.createCalls != 0 || rep4.NotesCreated != 0 {
		t.Fatalf("expected zero page creations on post-heal adoption, got createCalls=%d rep=%+v", srv.createCalls, rep4)
	}
	if srv.uploadCalls != 0 || srv.appendCalls != 0 {
		t.Fatalf("expected zero file uploads or duplicate block appends on post-heal adoption, got uploads=%d appends=%d",
			srv.uploadCalls, srv.appendCalls)
	}
	adoptedMap, err := store.GetNotionSyncMapping(context.Background(), model.EntityTypeSection, "sec-1")
	if err != nil || adoptedMap == nil {
		t.Fatalf("expected sec-1 mapping to be re-populated on adoption, got map=%+v err=%v", adoptedMap, err)
	}
	if adoptedMap.NotionPageID != secMap.NotionPageID || adoptedMap.SyncStatus != model.NotionSyncStatusSynced {
		t.Fatalf("expected adoption of exact original page %s (synced), got %+v", secMap.NotionPageID, adoptedMap)
	}
}
