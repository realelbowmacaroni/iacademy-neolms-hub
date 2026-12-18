package service

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/model"
	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/scraper"
)

// ErrSyncInProgress is returned when a sync run is already active on this SyncService.
var ErrSyncInProgress = errors.New("sync already in progress")

// SyncResult is the structured output of a single SyncService.SyncOnce execution.
type SyncResult struct {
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

// SyncOnce runs a single mutually-exclusive read-only scrape, stamps deterministic
// SHA-256 content hashes onto every scraped entity, and computes the diff against
// the last known hashes.
func (s *SyncService) SyncOnce(ctx context.Context, opts scraper.ScrapeOptions) (SyncResult, error) {
	if !s.mu.TryLock() {
		return SyncResult{}, ErrSyncInProgress
	}
	defer s.mu.Unlock()

	started := time.Now().UTC()
	snap, err := s.scraper.Scrape(ctx, opts)
	if err != nil {
		return SyncResult{}, fmt.Errorf("scrape NEO LMS: %w", err)
	}

	s.diffEngine.StampHashes(&snap)
	diff := s.diffEngine.DiffAgainstHashes(s.lastHashes, snap)
	s.lastHashes = collectSnapshotHashes(snap)

	finished := time.Now().UTC()
	return SyncResult{
		Snapshot:   snap,
		Diff:       diff,
		Summary:    diff.Summary(),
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
