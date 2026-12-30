package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/model"
	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/repository"
	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/scraper"
	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/sink"
)

type fakeScraper struct {
	mu      sync.Mutex
	snaps   []model.Snapshot
	callIdx int
	blockCh chan struct{}
	started chan struct{}
}

func (f *fakeScraper) VerifySession(context.Context) error                { return nil }
func (f *fakeScraper) Login(context.Context, scraper.LoginOptions) error  { return nil }
func (f *fakeScraper) ScrapeAll(ctx context.Context) (model.Snapshot, error) {
	return f.Scrape(ctx, scraper.ScrapeOptions{})
}
func (f *fakeScraper) ScrapeLessons(ctx context.Context, opts scraper.ScrapeOptions) (model.Snapshot, error) {
	return f.Scrape(ctx, opts)
}

func (f *fakeScraper) Scrape(ctx context.Context, _ scraper.ScrapeOptions) (model.Snapshot, error) {
	if f.started != nil {
		select {
		case f.started <- struct{}{}:
		default:
		}
	}
	if f.blockCh != nil {
		select {
		case <-f.blockCh:
		case <-ctx.Done():
			return model.Snapshot{}, ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.callIdx >= len(f.snaps) {
		return model.Snapshot{}, nil
	}
	snap := f.snaps[f.callIdx]
	f.callIdx++
	return snap, nil
}

func TestSyncServiceStampsHashesAndDiffsAcrossRuns(t *testing.T) {
	due := time.Date(2026, time.May, 15, 23, 59, 0, 0, model.ManilaLocation())
	fs := &fakeScraper{
		snaps: []model.Snapshot{
			{
				Courses: []model.Course{{ID: "1", RawTitle: "CS101-Term2-SY25-26", IsActive: true}},
				Assessments: []model.Assessment{
					{ID: "a1", CourseID: "1", Kind: model.AssessmentKindDropbox, Title: "Lab 1", DueAt: &due, SubmissionStatus: model.SubmissionStatusPending},
				},
			},
			{
				Courses: []model.Course{{ID: "1", RawTitle: "CS101-Term2-SY25-26", IsActive: true}},
				Assessments: []model.Assessment{
					{ID: "a1", CourseID: "1", Kind: model.AssessmentKindDropbox, Title: "Lab 1", DueAt: &due, SubmissionStatus: model.SubmissionStatusSubmitted},
				},
			},
			{
				Courses: []model.Course{{ID: "1", RawTitle: "CS101-Term2-SY25-26", IsActive: true}},
				Assessments: []model.Assessment{
					{ID: "a1", CourseID: "1", Kind: model.AssessmentKindDropbox, Title: "Lab 1", DueAt: &due, SubmissionStatus: model.SubmissionStatusSubmitted},
				},
			},
		},
	}

	svc, err := NewSyncService(fs, model.NewDiffEngine())
	if err != nil {
		t.Fatalf("NewSyncService: %v", err)
	}

	// Run 1: everything is newly added and stamped with ContentHash.
	res1, err := svc.SyncOnce(context.Background(), scraper.ScrapeOptions{})
	if err != nil {
		t.Fatalf("run 1 failed: %v", err)
	}
	if res1.Summary.CoursesAdded != 1 || res1.Summary.AssessmentsAdded != 1 {
		t.Fatalf("run 1 summary = %+v, want 1 course + 1 assessment added", res1.Summary)
	}
	if res1.Snapshot.Courses[0].ContentHash == "" || res1.Snapshot.Assessments[0].ContentHash == "" {
		t.Fatalf("expected non-empty ContentHash after SyncOnce")
	}

	// Run 2: course unchanged, assessment updated (pending -> submitted).
	res2, err := svc.SyncOnce(context.Background(), scraper.ScrapeOptions{})
	if err != nil {
		t.Fatalf("run 2 failed: %v", err)
	}
	if res2.Summary.CoursesAdded != 0 || res2.Summary.CoursesUpdated != 0 || res2.Summary.AssessmentsUpdated != 1 {
		t.Fatalf("run 2 summary = %+v, want 0 course changes and 1 assessment updated", res2.Summary)
	}

	// Run 3: identical snapshot -> zero changes.
	res3, err := svc.SyncOnce(context.Background(), scraper.ScrapeOptions{})
	if err != nil {
		t.Fatalf("run 3 failed: %v", err)
	}
	if res3.Summary.TotalChanges() != 0 {
		t.Fatalf("run 3 TotalChanges = %d, want 0", res3.Summary.TotalChanges())
	}
}

func TestSyncServiceRejectsConcurrentSync(t *testing.T) {
	blockCh := make(chan struct{})
	started := make(chan struct{}, 1)
	fs := &fakeScraper{
		snaps:   []model.Snapshot{{}},
		blockCh: blockCh,
		started: started,
	}

	svc, err := NewSyncService(fs, nil)
	if err != nil {
		t.Fatalf("NewSyncService: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		_, runErr := svc.SyncOnce(context.Background(), scraper.ScrapeOptions{})
		done <- runErr
	}()

	<-started

	if _, err := svc.SyncOnce(context.Background(), scraper.ScrapeOptions{}); !errors.Is(err, ErrSyncInProgress) {
		t.Fatalf("concurrent SyncOnce error = %v, want ErrSyncInProgress", err)
	}

	close(blockCh)
	if err := <-done; err != nil {
		t.Fatalf("first SyncOnce failed: %v", err)
	}
}

type fakeSyncStore struct {
	mu           sync.Mutex
	hashes       map[model.EntityKey]string
	savedCount   int
	nextRunID    int64
	lastStatus   model.ScrapeRunStatus
	lastErrText  string
	lastSummary  model.DiffSummary
}

func (s *fakeSyncStore) LoadEntityHashes(context.Context) (map[model.EntityKey]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[model.EntityKey]string, len(s.hashes))
	for k, v := range s.hashes {
		out[k] = v
	}
	return out, nil
}

func (s *fakeSyncStore) SaveSnapshot(_ context.Context, snap model.Snapshot) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.savedCount++
	if s.hashes == nil {
		s.hashes = make(map[model.EntityKey]string)
	}
	for _, c := range snap.Courses {
		s.hashes[model.EntityKey{Type: model.EntityTypeCourse, ID: c.ID}] = c.ContentHash
	}
	for _, a := range snap.Assessments {
		s.hashes[model.EntityKey{Type: model.EntityTypeAssessment, ID: a.ID}] = a.ContentHash
	}
	return nil
}

func (s *fakeSyncStore) StartScrapeRun(_ context.Context, _ model.ScrapeTrigger, _ time.Time) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextRunID++
	return s.nextRunID, nil
}

func (s *fakeSyncStore) FinishScrapeRun(_ context.Context, _ int64, status model.ScrapeRunStatus, _ time.Time, summary model.DiffSummary, errText string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastStatus = status
	s.lastSummary = summary
	s.lastErrText = errText
	return nil
}

type failingScraper struct {
	err error
}

func (f *failingScraper) VerifySession(context.Context) error                { return f.err }
func (f *failingScraper) Login(context.Context, scraper.LoginOptions) error  { return f.err }
func (f *failingScraper) ScrapeAll(context.Context) (model.Snapshot, error)  { return model.Snapshot{}, f.err }
func (f *failingScraper) ScrapeLessons(context.Context, scraper.ScrapeOptions) (model.Snapshot, error) {
	return model.Snapshot{}, f.err
}
func (f *failingScraper) Scrape(context.Context, scraper.ScrapeOptions) (model.Snapshot, error) {
	return model.Snapshot{}, f.err
}

func TestSyncServicePreservesCacheOnScrapeError(t *testing.T) {
	store := &fakeSyncStore{
		hashes: map[model.EntityKey]string{
			{Type: model.EntityTypeCourse, ID: "1"}: "existing-good-hash",
		},
	}

	svc, err := NewSyncService(&failingScraper{err: scraper.ErrSessionExpired}, model.NewDiffEngine())
	if err != nil {
		t.Fatalf("NewSyncService: %v", err)
	}
	svc.SetStore(store)

	if _, err := svc.SyncOnce(context.Background(), scraper.ScrapeOptions{}); !errors.Is(err, scraper.ErrSessionExpired) {
		t.Fatalf("SyncOnce error = %v, want ErrSessionExpired", err)
	}
	if store.savedCount != 0 {
		t.Fatalf("SaveSnapshot called %d times on scrape error, want 0 (unmodified cache)", store.savedCount)
	}
	if store.lastStatus != model.ScrapeRunStatusError {
		t.Fatalf("lastStatus = %q, want %q", store.lastStatus, model.ScrapeRunStatusError)
	}
	if store.hashes[model.EntityKey{Type: model.EntityTypeCourse, ID: "1"}] != "existing-good-hash" {
		t.Fatalf("existing cached hash was modified on scrape error")
	}
}

func TestSyncServicePersistsSnapshotAndScrapeRun(t *testing.T) {
	store := &fakeSyncStore{}
	fs := &fakeScraper{
		snaps: []model.Snapshot{
			{Courses: []model.Course{{ID: "1", RawTitle: "CS101"}}},
		},
	}

	svc, err := NewSyncService(fs, model.NewDiffEngine())
	if err != nil {
		t.Fatalf("NewSyncService: %v", err)
	}
	svc.SetStore(store)

	res, err := svc.SyncOnceWithTrigger(context.Background(), model.ScrapeTriggerSchedule, scraper.ScrapeOptions{})
	if err != nil {
		t.Fatalf("SyncOnceWithTrigger: %v", err)
	}
	if res.RunID != 1 {
		t.Fatalf("RunID = %d, want 1", res.RunID)
	}
	if store.savedCount != 1 || store.lastStatus != model.ScrapeRunStatusOK {
		t.Fatalf("store state = (saved=%d, status=%q), want (1, ok)", store.savedCount, store.lastStatus)
	}
}

type fakeSyncSink struct {
	name      string
	fn        func(ctx context.Context, snap model.Snapshot, diff model.SnapshotDiff) (sink.SyncReport, error)
	callCount int
}

func (f *fakeSyncSink) Name() string {
	if f.name == "" {
		return "fake"
	}
	return f.name
}

func (f *fakeSyncSink) Sync(ctx context.Context, snap model.Snapshot, diff model.SnapshotDiff) (sink.SyncReport, error) {
	f.callCount++
	if f.fn != nil {
		return f.fn(ctx, snap, diff)
	}
	return sink.SyncReport{SinkName: f.Name()}, nil
}

type orderedSyncStore struct {
	*fakeSyncStore
	mu     sync.Mutex
	events []string
	// finishCtxErr records ctx.Err() seen inside FinishScrapeRun.
	finishCtxErr error
}

func (s *orderedSyncStore) SaveSnapshot(ctx context.Context, snap model.Snapshot) error {
	s.mu.Lock()
	s.events = append(s.events, "save_snapshot")
	s.mu.Unlock()
	return s.fakeSyncStore.SaveSnapshot(ctx, snap)
}

func (s *orderedSyncStore) FinishScrapeRun(ctx context.Context, id int64, status model.ScrapeRunStatus, finishedAt time.Time, summary model.DiffSummary, errText string) error {
	s.mu.Lock()
	s.events = append(s.events, "finish_run:"+string(status))
	s.finishCtxErr = ctx.Err()
	s.mu.Unlock()
	return s.fakeSyncStore.FinishScrapeRun(ctx, id, status, finishedAt, summary, errText)
}

func TestSyncServiceRunsSinkAfterSnapshotAndReportsOK(t *testing.T) {
	store := &orderedSyncStore{fakeSyncStore: &fakeSyncStore{}}
	fs := &fakeScraper{
		snaps: []model.Snapshot{
			{Courses: []model.Course{{ID: "1", RawTitle: "CS101-Term2-SY25-26", IsActive: true}}},
		},
	}

	sinkStub := &fakeSyncSink{
		name: "studyhub",
		fn: func(_ context.Context, _ model.Snapshot, _ model.SnapshotDiff) (sink.SyncReport, error) {
			store.mu.Lock()
			store.events = append(store.events, "sink_sync")
			store.mu.Unlock()
			return sink.SyncReport{SinkName: "studyhub", CoursesCreated: 1}, nil
		},
	}

	svc, err := NewSyncService(fs, model.NewDiffEngine())
	if err != nil {
		t.Fatalf("NewSyncService: %v", err)
	}
	svc.SetStore(store)
	svc.SetSink(sinkStub)

	res, err := svc.SyncOnce(context.Background(), scraper.ScrapeOptions{})
	if err != nil {
		t.Fatalf("SyncOnce: %v", err)
	}
	if res.Status != model.ScrapeRunStatusOK {
		t.Fatalf("res.Status = %q, want ok", res.Status)
	}
	if res.SinkReport.CoursesCreated != 1 || res.SinkReport.SinkName != "studyhub" {
		t.Fatalf("unexpected SinkReport: %+v", res.SinkReport)
	}
	wantOrder := []string{"save_snapshot", "sink_sync", "finish_run:ok"}
	if len(store.events) != len(wantOrder) {
		t.Fatalf("events = %v, want %v", store.events, wantOrder)
	}
	for i := range wantOrder {
		if store.events[i] != wantOrder[i] {
			t.Fatalf("events[%d] = %q, want %q (all=%v)", i, store.events[i], wantOrder[i], store.events)
		}
	}
}

func TestSyncServicePreservesCacheOnSinkPartialAndFullFailure(t *testing.T) {
	cases := []struct {
		name      string
		sinkFn    func(ctx context.Context, cancel context.CancelFunc) (sink.SyncReport, error)
		wantIsErr error
	}{
		{
			name: "partial_entity_failure",
			sinkFn: func(_ context.Context, _ context.CancelFunc) (sink.SyncReport, error) {
				rep := sink.SyncReport{
					SinkName:       "studyhub",
					CoursesCreated: 1,
					Errors: []sink.EntityError{
						{EntityType: model.EntityTypeAssessment, EntityID: "a1", Operation: "create", Err: "notion 502"},
					},
				}
				return rep, sink.ErrPartialSync
			},
			wantIsErr: sink.ErrPartialSync,
		},
		{
			name: "full_sink_failure",
			sinkFn: func(_ context.Context, _ context.CancelFunc) (sink.SyncReport, error) {
				return sink.SyncReport{SinkName: "studyhub"}, errors.New("notion unavailable")
			},
		},
		{
			name: "context_cancellation_during_sink",
			sinkFn: func(_ context.Context, cancel context.CancelFunc) (sink.SyncReport, error) {
				cancel()
				return sink.SyncReport{SinkName: "studyhub"}, context.Canceled
			},
			wantIsErr: context.Canceled,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &orderedSyncStore{fakeSyncStore: &fakeSyncStore{}}
			fs := &fakeScraper{
				snaps: []model.Snapshot{
					{
						Courses: []model.Course{{ID: "1", RawTitle: "CS101-Term2-SY25-26", IsActive: true}},
						Assessments: []model.Assessment{
							{ID: "a1", CourseID: "1", Kind: model.AssessmentKindDropbox, Title: "Lab 1", SubmissionStatus: model.SubmissionStatusPending},
						},
					},
				},
			}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			sinkStub := &fakeSyncSink{
				name: "studyhub",
				fn: func(ctx context.Context, _ model.Snapshot, _ model.SnapshotDiff) (sink.SyncReport, error) {
					return tc.sinkFn(ctx, cancel)
				},
			}

			svc, err := NewSyncService(fs, model.NewDiffEngine())
			if err != nil {
				t.Fatalf("NewSyncService: %v", err)
			}
			svc.SetStore(store)
			svc.SetSink(sinkStub)

			res, err := svc.SyncOnce(ctx, scraper.ScrapeOptions{})
			if err == nil {
				t.Fatalf("expected error from SyncOnce, got nil")
			}
			if tc.wantIsErr != nil && !errors.Is(err, tc.wantIsErr) {
				t.Fatalf("SyncOnce error = %v, want errors.Is(_, %v)", err, tc.wantIsErr)
			}
			if res.Status != model.ScrapeRunStatusPartial {
				t.Fatalf("res.Status = %q, want partial", res.Status)
			}
			if store.savedCount != 1 {
				t.Fatalf("SaveSnapshot called %d times, want 1 (snapshot persisted before sink)", store.savedCount)
			}
			if store.hashes[model.EntityKey{Type: model.EntityTypeCourse, ID: "1"}] == "" {
				t.Fatalf("expected course hash to remain intact in store after sink failure")
			}
			if store.hashes[model.EntityKey{Type: model.EntityTypeAssessment, ID: "a1"}] == "" {
				t.Fatalf("expected assessment hash to remain intact in store after sink failure")
			}
			if store.lastStatus != model.ScrapeRunStatusPartial {
				t.Fatalf("scrape_runs status = %q, want partial", store.lastStatus)
			}
			if !strings.Contains(store.lastErrText, "studyhub") {
				t.Fatalf("scrape_runs error_text = %q, expected sink name context", store.lastErrText)
			}
			if store.finishCtxErr != nil {
				t.Fatalf("FinishScrapeRun received cancelled context: %v", store.finishCtxErr)
			}
		})
	}
}

// inMemoryFullStore implements SyncStore, NotionSyncStore, and DocumentUploadStore
// for end-to-end SyncService + StudyHubNotionSink tests.
type inMemoryFullStore struct {
	*fakeSyncStore
	mapMu     sync.Mutex
	mappings  map[model.EntityKey]model.NotionSyncMapping
	docUpload map[string]string
}

func newInMemoryFullStore() *inMemoryFullStore {
	return &inMemoryFullStore{
		fakeSyncStore: &fakeSyncStore{},
		mappings:      make(map[model.EntityKey]model.NotionSyncMapping),
		docUpload:     make(map[string]string),
	}
}

func (s *inMemoryFullStore) UpsertNotionSyncMapping(_ context.Context, m model.NotionSyncMapping) error {
	s.mapMu.Lock()
	defer s.mapMu.Unlock()
	s.mappings[model.EntityKey{Type: m.EntityType, ID: m.EntityID}] = m
	return nil
}

func (s *inMemoryFullStore) GetNotionSyncMapping(_ context.Context, entityType model.EntityType, entityID string) (*model.NotionSyncMapping, error) {
	s.mapMu.Lock()
	defer s.mapMu.Unlock()
	m, ok := s.mappings[model.EntityKey{Type: entityType, ID: entityID}]
	if !ok {
		return nil, nil
	}
	cp := m
	return &cp, nil
}

func (s *inMemoryFullStore) ListNotionSyncMappings(_ context.Context, entityType model.EntityType) ([]model.NotionSyncMapping, error) {
	s.mapMu.Lock()
	defer s.mapMu.Unlock()
	var out []model.NotionSyncMapping
	for _, m := range s.mappings {
		if entityType == "" || m.EntityType == entityType {
			out = append(out, m)
		}
	}
	return out, nil
}

func (s *inMemoryFullStore) SetDocumentNotionFileUploadID(_ context.Context, documentID, uploadID string) error {
	s.mapMu.Lock()
	defer s.mapMu.Unlock()
	s.docUpload[documentID] = uploadID
	return nil
}

func (s *inMemoryFullStore) GetDocumentNotionFileUploadID(_ context.Context, documentID string) (string, error) {
	s.mapMu.Lock()
	defer s.mapMu.Unlock()
	return s.docUpload[documentID], nil
}

func validateStudyHubProperties(dbID string, props map[string]any) error {
	allowedSemesters := map[string]bool{"SM 1": true, "SM 2": true, "Self Study": true}
	allowedPlannerTypes := map[string]bool{
		"task": true, "event": true, "study": true, "homework": true,
		"test": true, "quiz": true, "tracking": true,
	}

	var schema map[string]string
	switch dbID {
	case "db-topics":
		schema = map[string]string{
			"Name":     "title",
			"Semester": "select",
			"NEO ID":   "rich_text",
		}
	case "db-planner":
		schema = map[string]string{
			"Name":            "title",
			"Due Date":        "date",
			"learning topics": "relation",
			"type":            "select",
			"Done?":           "checkbox",
			"NEO ID":          "rich_text",
		}
	case "db-notes":
		schema = map[string]string{
			"Name":            "title",
			"learning topics": "relation",
			"Created Date":    "date",
			"NEO ID":          "rich_text",
		}
	default:
		return fmt.Errorf("unknown database_id %q", dbID)
	}

	for propName, rawVal := range props {
		expectedKind, ok := schema[propName]
		if !ok {
			return fmt.Errorf("unknown or non-LMS property %q for database %s", propName, dbID)
		}
		valMap, ok := rawVal.(map[string]any)
		if !ok {
			return fmt.Errorf("property %q must be an object", propName)
		}
		if _, hasKey := valMap[expectedKind]; !hasKey {
			return fmt.Errorf("property %q expected type %q, got %v", propName, expectedKind, valMap)
		}
		if expectedKind == "select" {
			selMap, ok := valMap["select"].(map[string]any)
			if !ok {
				return fmt.Errorf("select property %q must contain select object", propName)
			}
			optName, _ := selMap["name"].(string)
			switch {
			case dbID == "db-topics" && propName == "Semester" && !allowedSemesters[optName]:
				return fmt.Errorf("invalid Semester select option %q", optName)
			case dbID == "db-planner" && propName == "type" && !allowedPlannerTypes[optName]:
				return fmt.Errorf("invalid school planner type select option %q", optName)
			}
		}
	}
	return nil
}

func matchesNotionFilter(props map[string]any, filter map[string]any) bool {
	if andRaw, ok := filter["and"].([]any); ok {
		for _, sub := range andRaw {
			subMap, ok := sub.(map[string]any)
			if !ok || !matchesNotionFilter(props, subMap) {
				return false
			}
		}
		return true
	}
	propName, _ := filter["property"].(string)
	if propName == "" {
		return true
	}
	propVal, ok := props[propName].(map[string]any)
	if rtCond, isRT := filter["rich_text"].(map[string]any); isRT {
		if isEmpty, okEmpty := rtCond["is_empty"].(bool); okEmpty && isEmpty {
			if !ok {
				return true
			}
			return extractRichText(propVal["rich_text"]) == ""
		}
		if !ok {
			return false
		}
		want, _ := rtCond["equals"].(string)
		return extractRichText(propVal["rich_text"]) == want
	}
	if !ok {
		return false
	}
	if titleCond, ok := filter["title"].(map[string]any); ok {
		want, _ := titleCond["equals"].(string)
		return extractRichText(propVal["title"]) == want
	}
	if relCond, ok := filter["relation"].(map[string]any); ok {
		wantID, _ := relCond["contains"].(string)
		relArr, _ := propVal["relation"].([]any)
		for _, item := range relArr {
			if m, ok := item.(map[string]any); ok {
				if id, _ := m["id"].(string); id == wantID {
					return true
				}
			}
		}
		return false
	}
	return true
}

func extractRichText(raw any) string {
	arr, _ := raw.([]any)
	var got strings.Builder
	for _, item := range arr {
		if m, ok := item.(map[string]any); ok {
			if txt, ok := m["text"].(map[string]any); ok {
				if c, ok := txt["content"].(string); ok {
					got.WriteString(c)
				}
			} else if pt, ok := m["plain_text"].(string); ok {
				got.WriteString(pt)
			}
		}
	}
	return got.String()
}

// sanitizeHostedFile transforms file_upload objects into Notion's real
// Retrieving Files hosted contract ("type": "file" with rotating temporary
// signed URLs and NO file_upload.id).
func sanitizeHostedFile(obj map[string]any, seq *int) map[string]any {
	if obj == nil {
		return nil
	}
	t, _ := obj["type"].(string)
	switch t {
	case "file_upload":
		*seq++
		return map[string]any{
			"type": "file",
			"file": map[string]any{
				"url":         fmt.Sprintf("https://prod-files-secure.s3.us-west-2.amazonaws.com/signed-%d?X-Amz-Signature=rot%d", *seq, *seq),
				"expiry_time": time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
			},
		}
	case "pdf", "file":
		inner, _ := obj[t].(map[string]any)
		if inner != nil {
			if innerType, _ := inner["type"].(string); innerType == "file_upload" {
				*seq++
				outInner := map[string]any{
					"type": "file",
					"file": map[string]any{
						"url":         fmt.Sprintf("https://prod-files-secure.s3.us-west-2.amazonaws.com/signed-%d?X-Amz-Signature=rot%d", *seq, *seq),
						"expiry_time": time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
					},
				}
				if capVal, ok := inner["caption"]; ok {
					outInner["caption"] = capVal
				}
				if nameVal, ok := inner["name"]; ok {
					outInner["name"] = nameVal
				}
				return map[string]any{
					"object": "block",
					"type":   t,
					t:        outInner,
				}
			}
		}
	}
	return obj
}

func TestSyncServiceEndToEndWithStudyHubNotionSink(t *testing.T) {
	type fakePage struct {
		ID         string
		DatabaseID string
		Properties map[string]any
		Cover      map[string]any
		Children   []map[string]any
	}

	var (
		mu              sync.Mutex
		pageSeq         int
		uploadSeq       int
		signedURLSeq    int
		pagesCreated    int
		pagesUpdated    int
		uploadsCreated  int
		failNextPatch   bool
		includeNEOIDCol = true
		pages           = make(map[string]*fakePage)
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/databases/"):
			dbID := strings.TrimPrefix(r.URL.Path, "/v1/databases/")
			props := map[string]any{
				"Name": map[string]any{"type": "title", "title": map[string]any{}},
			}
			if includeNEOIDCol {
				props["NEO ID"] = map[string]any{"type": "rich_text", "rich_text": map[string]any{}}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":         dbID,
				"properties": props,
			})

		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/v1/databases/") && strings.HasSuffix(r.URL.Path, "/query"):
			dbID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/databases/"), "/query")
			var qBody map[string]any
			_ = json.NewDecoder(r.Body).Decode(&qBody)
			filter, _ := qBody["filter"].(map[string]any)
			var results []map[string]any
			for _, p := range pages {
				if p.DatabaseID != dbID {
					continue
				}
				if filter != nil && !matchesNotionFilter(p.Properties, filter) {
					continue
				}
				entry := map[string]any{
					"id":         p.ID,
					"properties": p.Properties,
				}
				if p.Cover != nil {
					entry["cover"] = p.Cover
				}
				results = append(results, entry)
			}
			if results == nil {
				results = []map[string]any{}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"results": results})

		case r.Method == http.MethodPost && r.URL.Path == "/v1/pages":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"message":"invalid json"}`))
				return
			}
			parent, _ := body["parent"].(map[string]any)
			dbID, _ := parent["database_id"].(string)
			props, _ := body["properties"].(map[string]any)
			if err := validateStudyHubProperties(dbID, props); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"message": err.Error()})
				return
			}
			pageSeq++
			pagesCreated++
			id := fmt.Sprintf("notion-page-%d", pageSeq)
			p := &fakePage{
				ID:         id,
				DatabaseID: dbID,
				Properties: props,
			}
			if cov, ok := body["cover"].(map[string]any); ok {
				p.Cover = cov
			}
			if rawChildren, ok := body["children"].([]any); ok {
				for _, ch := range rawChildren {
					if m, ok := ch.(map[string]any); ok {
						p.Children = append(p.Children, m)
					}
				}
			}
			pages[id] = p
			_ = json.NewEncoder(w).Encode(map[string]any{"id": id})

		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/pages/"):
			id := strings.TrimPrefix(r.URL.Path, "/v1/pages/")
			p, ok := pages[id]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"message":"page not found"}`))
				return
			}
			resp := map[string]any{
				"id":         p.ID,
				"properties": p.Properties,
			}
			if p.Cover != nil {
				resp["cover"] = sanitizeHostedFile(p.Cover, &signedURLSeq)
			}
			_ = json.NewEncoder(w).Encode(resp)

		case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/v1/pages/"):
			if failNextPatch {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"message":"simulated notion outage"}`))
				return
			}
			id := strings.TrimPrefix(r.URL.Path, "/v1/pages/")
			p, ok := pages[id]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"message":"page not found"}`))
				return
			}
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"message":"invalid json"}`))
				return
			}
			if props, ok := body["properties"].(map[string]any); ok {
				if err := validateStudyHubProperties(p.DatabaseID, props); err != nil {
					w.WriteHeader(http.StatusBadRequest)
					_ = json.NewEncoder(w).Encode(map[string]any{"message": err.Error()})
					return
				}
				for k, v := range props {
					p.Properties[k] = v
				}
			}
			if cov, ok := body["cover"].(map[string]any); ok {
				p.Cover = cov
			}
			pagesUpdated++
			_ = json.NewEncoder(w).Encode(map[string]any{"id": id})

		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/blocks/") && strings.HasSuffix(r.URL.Path, "/children"):
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/blocks/"), "/children")
			p, ok := pages[id]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"message":"block not found"}`))
				return
			}
			results := make([]map[string]any, 0, len(p.Children))
			for _, ch := range p.Children {
				results = append(results, sanitizeHostedFile(ch, &signedURLSeq))
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"results": results})

		case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/v1/blocks/") && strings.HasSuffix(r.URL.Path, "/children"):
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/blocks/"), "/children")
			p, ok := pages[id]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"message":"block not found"}`))
				return
			}
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err == nil {
				if rawChildren, ok := body["children"].([]any); ok {
					for _, ch := range rawChildren {
						if m, ok := ch.(map[string]any); ok {
							p.Children = append(p.Children, m)
						}
					}
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"results": p.Children})

		case r.Method == http.MethodPost && r.URL.Path == "/v1/file_uploads":
			uploadSeq++
			uploadsCreated++
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":     fmt.Sprintf("notion-upload-%d", uploadSeq),
				"status": "pending",
			})

		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/v1/file_uploads/") && strings.HasSuffix(r.URL.Path, "/send"):
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/file_uploads/"), "/send")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":     id,
				"status": "uploaded",
			})

		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"unexpected route"}`))
		}
	}))
	defer srv.Close()

	blobStore, err := repository.NewLocalBlobStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewLocalBlobStore: %v", err)
	}
	pdfMeta, err := blobStore.Put(context.Background(), []byte("%PDF-1.4 sample content"), ".pdf")
	if err != nil {
		t.Fatalf("blobStore.Put pdf: %v", err)
	}

	store := newInMemoryFullStore()
	studyHubSink, err := sink.NewStudyHubNotionSink(sink.StudyHubConfig{
		Token:              "secret_test",
		APIBaseURL:         srv.URL,
		LearningTopicsDBID: "db-topics",
		SchoolPlannerDBID:  "db-planner",
		NotesDBID:          "db-notes",
		CourseTemplateID:   "tmpl-course",
		ActiveSemester:     "SM 2",
		MaxRetries:         0,
		BaseBackoff:        time.Millisecond,
	}, store, blobStore)
	if err != nil {
		t.Fatalf("NewStudyHubNotionSink: %v", err)
	}

	due1 := time.Date(2026, time.May, 15, 23, 59, 0, 0, model.ManilaLocation())
	due2 := time.Date(2026, time.May, 18, 23, 59, 0, 0, model.ManilaLocation())
	baseSnap := func(due time.Time) model.Snapshot {
		return model.Snapshot{
			Courses: []model.Course{
				{ID: "c1", RawTitle: "CS101-COURSE-Term2-SY25-26", Code: "CS101", Term: "Term2-SY25-26", IsActive: true, URL: "https://lms.example/student_class/show/c1"},
				{ID: "c-manual", RawTitle: "Operation Manual", IsActive: true, URL: "https://lms.example/student_class/show/c-manual"},
			},
			Lessons: []model.Lesson{
				{ID: "l1", CourseID: "c1", Title: "Week 1", Position: 1, URL: "https://lms.example/student_lesson/show/c1?lesson_id=l1"},
			},
			Sections: []model.LessonSection{
				{ID: "s1", LessonID: "l1", Title: "Intro Slides", Position: 1, ContentKind: model.ContentKindFlowPaperPDF, BodyMarkdown: "Lecture overview", URL: "https://lms.example/student_lesson/show/c1?lesson_id=l1&section_id=s1"},
			},
			Documents: []model.LessonDocument{
				{ID: "d1", SectionID: "s1", Filename: "week1.pdf", Source: model.DocumentSourceFlowPaperPDF, StorageKey: pdfMeta.StorageKey, SizeBytes: pdfMeta.SizeBytes, SHA256: pdfMeta.SHA256},
			},
			Assessments: []model.Assessment{
				{ID: "a1", CourseID: "c1", Kind: model.AssessmentKindDropbox, Title: "Lab 1", DueAt: &due, DueHasTime: true, SubmissionStatus: model.SubmissionStatusPending, URL: "https://lms.example/student_dropbox_assignment/show/a1"},
			},
		}
	}

	fs := &fakeScraper{
		snaps: []model.Snapshot{
			baseSnap(due1),
			baseSnap(due1),
			baseSnap(due2),
		},
	}

	svc, err := NewSyncService(fs, model.NewDiffEngine())
	if err != nil {
		t.Fatalf("NewSyncService: %v", err)
	}
	svc.SetStore(store)
	svc.SetSink(studyHubSink)

	// Run 1: initial sync creates 1 active course (skips Operation Manual), 1 assessment, 1 note + uploads PDF.
	res1, err := svc.SyncOnce(context.Background(), scraper.ScrapeOptions{})
	if err != nil {
		t.Fatalf("run 1 failed: %v", err)
	}
	if res1.Status != model.ScrapeRunStatusOK {
		t.Fatalf("run 1 status = %q, want ok", res1.Status)
	}
	if res1.SinkReport.CoursesCreated != 1 || res1.SinkReport.CoursesSkipped != 1 {
		t.Fatalf("run 1 courses = (created=%d, skipped=%d), want (1, 1)", res1.SinkReport.CoursesCreated, res1.SinkReport.CoursesSkipped)
	}
	if res1.SinkReport.AssessmentsCreated != 1 || res1.SinkReport.NotesCreated != 1 || res1.SinkReport.FilesUploaded != 1 {
		t.Fatalf("run 1 sink report = %+v", res1.SinkReport)
	}
	if gotUpload, _ := store.GetDocumentNotionFileUploadID(context.Background(), "d1"); gotUpload == "" {
		t.Fatalf("expected document d1 notion_file_upload_id to be persisted")
	}

	// Run 2: identical snapshot -> zero additional Notion page writes or file uploads.
	res2, err := svc.SyncOnce(context.Background(), scraper.ScrapeOptions{})
	if err != nil {
		t.Fatalf("run 2 failed: %v", err)
	}
	if res2.Status != model.ScrapeRunStatusOK {
		t.Fatalf("run 2 status = %q, want ok", res2.Status)
	}
	mu.Lock()
	createdAfterRun2, updatedAfterRun2, uploadsAfterRun2 := pagesCreated, pagesUpdated, uploadsCreated
	mu.Unlock()
	if createdAfterRun2 != 3 || updatedAfterRun2 != 0 || uploadsAfterRun2 != 1 {
		t.Fatalf("run 2 Notion calls = (created=%d, updated=%d, uploads=%d), want (3, 0, 1)", createdAfterRun2, updatedAfterRun2, uploadsAfterRun2)
	}

	// Run 3: assessment deadline changed, Notion PATCH fails -> Postgres snapshot still persisted, status=partial.
	mu.Lock()
	failNextPatch = true
	mu.Unlock()

	res3, err := svc.SyncOnce(context.Background(), scraper.ScrapeOptions{})
	if !errors.Is(err, sink.ErrPartialSync) {
		t.Fatalf("run 3 error = %v, want errors.Is(_, sink.ErrPartialSync)", err)
	}
	if res3.Status != model.ScrapeRunStatusPartial {
		t.Fatalf("run 3 status = %q, want partial", res3.Status)
	}
	if store.savedCount != 3 {
		t.Fatalf("SaveSnapshot count = %d, want 3 (Postgres cache updated despite sink failure)", store.savedCount)
	}
	if store.lastStatus != model.ScrapeRunStatusPartial {
		t.Fatalf("scrape_runs lastStatus = %q, want partial", store.lastStatus)
	}
	if store.hashes[model.EntityKey{Type: model.EntityTypeAssessment, ID: "a1"}] != res3.Snapshot.Assessments[0].ContentHash {
		t.Fatalf("Postgres cache did not retain updated assessment hash after sink failure")
	}

	// Verify schema preflight fail-closed preserves Postgres cache with zero Notion writes.
	t.Run("SchemaPreflightMissingNEOIDFailsClosedAndPreservesCache", func(t *testing.T) {
		mu.Lock()
		includeNEOIDCol = false
		failNextPatch = false
		beforeCreated := pagesCreated
		mu.Unlock()

		preflightStore := newInMemoryFullStore()
		preflightSink, err := sink.NewStudyHubNotionSink(sink.StudyHubConfig{
			Token:              "secret_test",
			APIBaseURL:         srv.URL,
			LearningTopicsDBID: "db-topics",
			SchoolPlannerDBID:  "db-planner",
			NotesDBID:          "db-notes",
			CourseTemplateID:   "tmpl-course",
			ActiveSemester:     "SM 2",
			MaxRetries:         0,
			BaseBackoff:        time.Millisecond,
		}, preflightStore, blobStore)
		if err != nil {
			t.Fatalf("NewStudyHubNotionSink: %v", err)
		}

		pfFS := &fakeScraper{snaps: []model.Snapshot{baseSnap(due1)}}
		pfSvc, err := NewSyncService(pfFS, model.NewDiffEngine())
		if err != nil {
			t.Fatalf("NewSyncService: %v", err)
		}
		pfSvc.SetStore(preflightStore)
		pfSvc.SetSink(preflightSink)

		res, err := pfSvc.SyncOnce(context.Background(), scraper.ScrapeOptions{})
		if err == nil {
			t.Fatalf("expected schema preflight error when NEO ID property is missing, got nil")
		}
		if res.Status != model.ScrapeRunStatusPartial {
			t.Fatalf("res.Status = %q, want partial", res.Status)
		}
		if preflightStore.savedCount != 1 {
			t.Fatalf("SaveSnapshot count = %d, want 1 (Postgres cache preserved)", preflightStore.savedCount)
		}
		if preflightStore.lastStatus != model.ScrapeRunStatusPartial {
			t.Fatalf("scrape_runs status = %q, want partial", preflightStore.lastStatus)
		}
		mu.Lock()
		afterCreated := pagesCreated
		mu.Unlock()
		if afterCreated != beforeCreated {
			t.Fatalf("expected 0 Notion page writes on failed schema preflight, got %d", afterCreated-beforeCreated)
		}
	})
}
