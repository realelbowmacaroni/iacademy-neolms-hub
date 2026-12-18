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
