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
	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/sink"
)

// ErrSyncInProgress is returned when a sync run is already active on this SyncService.
var ErrSyncInProgress = errors.New("sync already in progress")

// SyncResult is the structured output of a single SyncService.SyncOnce execution.
type SyncResult struct {
	RunID      int64
	Status     model.ScrapeRunStatus
	Snapshot   model.Snapshot
	Diff       model.SnapshotDiff
	Summary    model.DiffSummary
	SinkReport sink.SyncReport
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
	sink       sink.SyncSink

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

// SetSink attaches an optional downstream SyncSink (e.g. StudyHubNotionSink or
// NoopSink). When set, the sink runs strictly AFTER SaveSnapshot commits to
// PostgreSQL so any sink error, partial failure, or cancellation leaves the
// PostgreSQL cache completely intact.
func (s *SyncService) SetSink(syncSink sink.SyncSink) {
	s.sink = syncSink
}

// SyncOnce runs a single mutually-exclusive read-only scrape with a manual trigger.
func (s *SyncService) SyncOnce(ctx context.Context, opts scraper.ScrapeOptions) (SyncResult, error) {
	return s.SyncOnceWithTrigger(ctx, model.ScrapeTriggerManual, opts)
}

// SyncOnceWithTrigger runs a single mutually-exclusive read-only scrape, stamps
// deterministic SHA-256 content hashes onto every scraped entity, computes the
// diff against previous hashes, persists the snapshot atomically when a
// SyncStore is configured, and then runs the configured SyncSink.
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
			s.finishRunSafe(ctx, runID, model.ScrapeRunStatusError, model.DiffSummary{}, err.Error())
			return SyncResult{}, fmt.Errorf("load entity hashes: %w", err)
		}
	}

	snap, err := s.scraper.Scrape(ctx, opts)
	if err != nil {
		if s.store != nil {
			s.finishRunSafe(ctx, runID, model.ScrapeRunStatusError, model.DiffSummary{}, err.Error())
		}
		return SyncResult{}, fmt.Errorf("scrape NEO LMS: %w", err)
	}

	s.diffEngine.StampHashes(&snap)
	diff := s.diffEngine.DiffAgainstHashes(prevHashes, snap)
	summary := diff.Summary()

	if s.store != nil {
		if err := s.store.SaveSnapshot(ctx, snap); err != nil {
			s.finishRunSafe(ctx, runID, model.ScrapeRunStatusError, summary, err.Error())
			return SyncResult{}, fmt.Errorf("save snapshot: %w", err)
		}
	}

	// Snapshot is now safely persisted; update in-memory hashes before invoking
	// the downstream sink so any sink failure never rolls back or corrupts cache state.
	s.lastHashes = collectSnapshotHashes(snap)

	var (
		sinkReport sink.SyncReport
		sinkErr    error
		runStatus  = model.ScrapeRunStatusOK
		errText    string
	)

	if s.sink != nil {
		sinkReport, sinkErr = s.sink.Sync(ctx, snap, diff)
		if sinkErr != nil || sinkReport.HasErrors() {
			// Snapshot already committed to PostgreSQL, so a sink partial/full
			// failure or cancellation is recorded honestly as "partial".
			runStatus = model.ScrapeRunStatusPartial
			errText = formatSinkErrorText(s.sink.Name(), sinkReport, sinkErr)
			if sinkErr == nil {
				sinkErr = fmt.Errorf("sink %s: %w: %s", s.sink.Name(), sink.ErrPartialSync, sinkReport.ErrorSummary())
			} else {
				sinkErr = fmt.Errorf("sink %s: %w", s.sink.Name(), sinkErr)
			}
		}
	}

	finished := time.Now().UTC()
	if s.store != nil {
		if finishErr := s.finishRun(ctx, runID, runStatus, finished, summary, errText); finishErr != nil {
			if sinkErr != nil {
				return SyncResult{
					RunID:      runID,
					Status:     runStatus,
					Snapshot:   snap,
					Diff:       diff,
					Summary:    summary,
					SinkReport: sinkReport,
					StartedAt:  started,
					FinishedAt: finished,
					Duration:   finished.Sub(started),
				}, errors.Join(sinkErr, fmt.Errorf("finish scrape run: %w", finishErr))
			}
			return SyncResult{}, fmt.Errorf("finish scrape run: %w", finishErr)
		}
	}

	res := SyncResult{
		RunID:      runID,
		Status:     runStatus,
		Snapshot:   snap,
		Diff:       diff,
		Summary:    summary,
		SinkReport: sinkReport,
		StartedAt:  started,
		FinishedAt: finished,
		Duration:   finished.Sub(started),
	}
	return res, sinkErr
}

func (s *SyncService) finishRun(ctx context.Context, runID int64, status model.ScrapeRunStatus, finishedAt time.Time, summary model.DiffSummary, errText string) error {
	// Use a detached context with a short timeout if the caller's context was
	// cancelled so scrape_runs is still updated honestly after cancellation.
	finishCtx := ctx
	var cancel context.CancelFunc
	if ctx.Err() != nil {
		finishCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
	}
	return s.store.FinishScrapeRun(finishCtx, runID, status, finishedAt, summary, errText)
}

func (s *SyncService) finishRunSafe(ctx context.Context, runID int64, status model.ScrapeRunStatus, summary model.DiffSummary, errText string) {
	_ = s.finishRun(ctx, runID, status, time.Now().UTC(), summary, errText)
}

func formatSinkErrorText(sinkName string, report sink.SyncReport, err error) string {
	summary := report.ErrorSummary()
	switch {
	case err != nil && summary != "":
		return fmt.Sprintf("sink %s: %v (%s)", sinkName, err, summary)
	case err != nil:
		return fmt.Sprintf("sink %s: %v", sinkName, err)
	case summary != "":
		return fmt.Sprintf("sink %s: %s", sinkName, summary)
	default:
		return fmt.Sprintf("sink %s: unknown error", sinkName)
	}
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
