package service

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/model"
	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/repository"
	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/scraper"
)

// ErrSyncInProgress is returned when a sync run is already active on this SyncService.
var ErrSyncInProgress = errors.New("sync already in progress")

// SyncResult is the structured output of a single SyncService.SyncOnce execution.
type SyncResult struct {
	RunID      int64
	Snapshot   model.Snapshot
	Diff       model.SnapshotDiff
	Summary    model.DiffSummary
	StartedAt  time.Time
	FinishedAt time.Time
	Duration   time.Duration
}

// SyncService is the Layer 2 application orchestrator shared by CLI (sync-once),
// scheduler, internal HTTP API (POST /refresh), and MCP endpoints.
type SyncService struct {
	scraper    scraper.Scraper
	diffEngine *model.DiffEngine
	store      repository.SyncStore

	mu         sync.Mutex
	lastHashes map[model.EntityKey]string
}

// NewSyncService constructs a SyncService backed by the given Scraper interface
// and DiffEngine.
func NewSyncService(s scraper.Scraper, diffEngine *model.DiffEngine) (*SyncService, error) {
	if s == nil {
		return nil, errors.New("scraper must not be nil")
	}
	if diffEngine == nil {
		diffEngine = model.NewDiffEngine()
	}
	return &SyncService{
		scraper:    s,
		diffEngine: diffEngine,
		lastHashes: make(map[model.EntityKey]string),
	}, nil
}

// SetStore attaches an optional persistent SyncStore (e.g. PostgresRepo).
// When set, SyncOnce loads previous hashes from the store, persists snapshots
// atomically on success, leaves the cached state untouched on scrape failure,
// and records every attempt in scrape_runs.
func (s *SyncService) SetStore(store repository.SyncStore) {
	s.store = store
}

// SyncOnce runs a single mutually-exclusive read-only scrape with a manual trigger.
func (s *SyncService) SyncOnce(ctx context.Context, opts scraper.ScrapeOptions) (SyncResult, error) {
	return s.SyncOnceWithTrigger(ctx, model.ScrapeTriggerManual, opts)
}

// SyncOnceWithTrigger runs a single mutually-exclusive read-only scrape, stamps
// deterministic SHA-256 content hashes onto every scraped entity, computes the
// diff against previous hashes, and persists the snapshot atomically when a
// SyncStore is configured.
func (s *SyncService) SyncOnceWithTrigger(ctx context.Context, trigger model.ScrapeTrigger, opts scraper.ScrapeOptions) (SyncResult, error) {
	if !s.mu.TryLock() {
		return SyncResult{}, ErrSyncInProgress
	}
	defer s.mu.Unlock()

	if trigger == "" {
		trigger = model.ScrapeTriggerManual
	}
	started := time.Now().UTC()

	var runID int64
	prevHashes := s.lastHashes
	if s.store != nil {
		var err error
		runID, err = s.store.StartScrapeRun(ctx, trigger, started)
		if err != nil {
			return SyncResult{}, fmt.Errorf("start scrape run: %w", err)
		}
		prevHashes, err = s.store.LoadEntityHashes(ctx)
		if err != nil {
			_ = s.store.FinishScrapeRun(ctx, runID, model.ScrapeRunStatusError, time.Now().UTC(), model.DiffSummary{}, err.Error())
			return SyncResult{}, fmt.Errorf("load entity hashes: %w", err)
		}
	}

	snap, err := s.scraper.Scrape(ctx, opts)
	if err != nil {
		if s.store != nil {
			_ = s.store.FinishScrapeRun(ctx, runID, model.ScrapeRunStatusError, time.Now().UTC(), model.DiffSummary{}, err.Error())
		}
		return SyncResult{}, fmt.Errorf("scrape NEO LMS: %w", err)
	}

	s.diffEngine.StampHashes(&snap)
	diff := s.diffEngine.DiffAgainstHashes(prevHashes, snap)
	summary := diff.Summary()

	if s.store != nil {
		if err := s.store.SaveSnapshot(ctx, snap); err != nil {
			_ = s.store.FinishScrapeRun(ctx, runID, model.ScrapeRunStatusError, time.Now().UTC(), summary, err.Error())
			return SyncResult{}, fmt.Errorf("save snapshot: %w", err)
		}
		if err := s.store.FinishScrapeRun(ctx, runID, model.ScrapeRunStatusOK, time.Now().UTC(), summary, ""); err != nil {
			return SyncResult{}, fmt.Errorf("finish scrape run: %w", err)
		}
	}

	s.lastHashes = collectSnapshotHashes(snap)

	finished := time.Now().UTC()
	return SyncResult{
		RunID:      runID,
		Snapshot:   snap,
		Diff:       diff,
		Summary:    summary,
		StartedAt:  started,
		FinishedAt: finished,
		Duration:   finished.Sub(started),
	}, nil
}

func collectSnapshotHashes(snap model.Snapshot) map[model.EntityKey]string {
	hashes := make(map[model.EntityKey]string,
		len(snap.Courses)+len(snap.Lessons)+len(snap.Sections)+len(snap.Assessments))
	for _, c := range snap.Courses {
		hashes[model.EntityKey{Type: model.EntityTypeCourse, ID: c.ID}] = c.ContentHash
	}
	for _, l := range snap.Lessons {
		hashes[model.EntityKey{Type: model.EntityTypeLesson, ID: l.ID}] = l.ContentHash
	}
	for _, sec := range snap.Sections {
		hashes[model.EntityKey{Type: model.EntityTypeSection, ID: sec.ID}] = sec.ContentHash
	}
	for _, a := range snap.Assessments {
		hashes[model.EntityKey{Type: model.EntityTypeAssessment, ID: a.ID}] = a.ContentHash
	}
	return hashes
}
