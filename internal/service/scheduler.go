package service

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/model"
	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/scraper"
)

// SyncRunner is the narrow interface invoked by Scheduler on each tick.
// *SyncService satisfies this interface.
type SyncRunner interface {
	SyncOnceWithTrigger(ctx context.Context, trigger model.ScrapeTrigger, opts scraper.ScrapeOptions) (SyncResult, error)
}

var _ SyncRunner = (*SyncService)(nil)

// SchedulerOptions configures background periodic syncing.
type SchedulerOptions struct {
	// Interval is the time between scheduled sync ticks. Zero disables background scheduling.
	Interval time.Duration
	// SyncOnStartup triggers an immediate sync run when Run begins (when Interval > 0).
	SyncOnStartup bool
	// ScrapeOptions are passed to SyncOnceWithTrigger on each scheduled run.
	ScrapeOptions scraper.ScrapeOptions
	// Logf is an optional logger callback for scheduler lifecycle messages.
	Logf func(format string, args ...any)
}

// Scheduler periodically invokes SyncRunner.SyncOnceWithTrigger using
// model.ScrapeTriggerSchedule, gracefully skipping ticks when another sync is
// already in progress and exiting cleanly on context cancellation.
type Scheduler struct {
	runner SyncRunner
	opts   SchedulerOptions

	mu        sync.Mutex
	running   bool
	lastRunAt *time.Time
	nextRunAt *time.Time
	lastError string
}

// NewScheduler constructs a Scheduler for runner with opts.
func NewScheduler(runner SyncRunner, opts SchedulerOptions) (*Scheduler, error) {
	if runner == nil {
		return nil, errors.New("sync runner must not be nil")
	}
	if opts.Interval < 0 {
		return nil, errors.New("scheduler interval must be non-negative")
	}
	return &Scheduler{
		runner: runner,
		opts:   opts,
	}, nil
}

// Enabled reports whether scheduled background sync is enabled (Interval > 0).
func (s *Scheduler) Enabled() bool {
	return s.opts.Interval > 0
}

// Run executes the scheduler loop until ctx is cancelled.
// If Interval == 0 (disabled), Run returns immediately.
func (s *Scheduler) Run(ctx context.Context) {
	if !s.Enabled() {
		return
	}

	s.mu.Lock()
	if s.running {
		s.mu.Unlock()
		return
	}
	s.running = true
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		s.running = false
		s.nextRunAt = nil
		s.mu.Unlock()
	}()

	if s.opts.SyncOnStartup {
		s.executeTick(ctx)
		if ctx.Err() != nil {
			return
		}
	}

	ticker := time.NewTicker(s.opts.Interval)
	defer ticker.Stop()

	s.setNextRunAt(time.Now().UTC().Add(s.opts.Interval))

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.executeTick(ctx)
			if ctx.Err() != nil {
				return
			}
			s.setNextRunAt(time.Now().UTC().Add(s.opts.Interval))
		}
	}
}

func (s *Scheduler) executeTick(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}

	_, err := s.runner.SyncOnceWithTrigger(ctx, model.ScrapeTriggerSchedule, s.opts.ScrapeOptions)
	if err != nil {
		if errors.Is(err, ErrSyncInProgress) {
			if s.opts.Logf != nil {
				s.opts.Logf("scheduler: skipping tick because a sync is already in progress")
			}
			return
		}
		if ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			return
		}
	}

	now := time.Now().UTC()
	s.mu.Lock()
	s.lastRunAt = &now
	if err != nil {
		s.lastError = err.Error()
		if s.opts.Logf != nil {
			s.opts.Logf("scheduler: sync failed: %v", err)
		}
	} else {
		s.lastError = ""
	}
	s.mu.Unlock()
}

func (s *Scheduler) setNextRunAt(t time.Time) {
	s.mu.Lock()
	s.nextRunAt = &t
	s.mu.Unlock()
}

// Status returns a thread-safe snapshot of the scheduler's current state.
func (s *Scheduler) Status() model.SchedulerStatus {
	s.mu.Lock()
	defer s.mu.Unlock()

	st := model.SchedulerStatus{
		Enabled:   s.Enabled(),
		Interval:  s.opts.Interval,
		Running:   s.running,
		LastError: s.lastError,
	}
	if s.lastRunAt != nil {
		t := *s.lastRunAt
		st.LastRunAt = &t
	}
	if s.nextRunAt != nil {
		t := *s.nextRunAt
		st.NextRunAt = &t
	}
	return st
}
