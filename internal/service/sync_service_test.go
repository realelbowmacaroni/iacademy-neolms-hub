package service

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/model"
	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/scraper"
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
