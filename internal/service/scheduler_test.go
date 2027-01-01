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

type fakeSyncRunner struct {
	mu       sync.Mutex
	calls    int
	triggers []model.ScrapeTrigger
	fn       func(ctx context.Context, call int, trigger model.ScrapeTrigger, opts scraper.ScrapeOptions) (SyncResult, error)
}

func (f *fakeSyncRunner) SyncOnceWithTrigger(ctx context.Context, trigger model.ScrapeTrigger, opts scraper.ScrapeOptions) (SyncResult, error) {
	f.mu.Lock()
	f.calls++
	call := f.calls
	f.triggers = append(f.triggers, trigger)
	fn := f.fn
	f.mu.Unlock()

	if fn != nil {
		return fn(ctx, call, trigger, opts)
	}
	return SyncResult{Status: model.ScrapeRunStatusOK}, nil
}

func (f *fakeSyncRunner) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func TestNewSchedulerValidation(t *testing.T) {
	if _, err := NewScheduler(nil, SchedulerOptions{Interval: time.Minute}); err == nil {
		t.Fatalf("expected error for nil runner")
	}
	if _, err := NewScheduler(&fakeSyncRunner{}, SchedulerOptions{Interval: -time.Second}); err == nil {
		t.Fatalf("expected error for negative interval")
	}
}

func TestSchedulerDisabledWhenIntervalZero(t *testing.T) {
	runner := &fakeSyncRunner{}
	sched, err := NewScheduler(runner, SchedulerOptions{
		Interval:      0,
		SyncOnStartup: true,
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	if sched.Enabled() {
		t.Fatalf("Enabled() = true, want false when Interval == 0")
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	sched.Run(ctx)

	if runner.callCount() != 0 {
		t.Fatalf("disabled scheduler invoked runner %d times, want 0", runner.callCount())
	}
	st := sched.Status()
	if st.Enabled || st.Running || st.Interval != 0 {
		t.Fatalf("unexpected disabled status: %+v", st)
	}
}

func TestSchedulerStartupAndPeriodicTicksAndCancellation(t *testing.T) {
	called := make(chan int, 10)
	runner := &fakeSyncRunner{
		fn: func(_ context.Context, call int, _ model.ScrapeTrigger, _ scraper.ScrapeOptions) (SyncResult, error) {
			called <- call
			return SyncResult{Status: model.ScrapeRunStatusOK}, nil
		},
	}

	sched, err := NewScheduler(runner, SchedulerOptions{
		Interval:      20 * time.Millisecond,
		SyncOnStartup: true,
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		sched.Run(ctx)
		close(done)
	}()

	// Wait for startup run + at least one periodic tick.
	for i := 1; i <= 2; i++ {
		select {
		case <-called:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for scheduler run #%d", i)
		}
	}

	st := sched.Status()
	if !st.Enabled || !st.Running || st.LastRunAt == nil || st.NextRunAt == nil || st.LastError != "" {
		t.Fatalf("unexpected running status: %+v", st)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("scheduler did not stop after context cancellation")
	}

	after := sched.Status()
	if after.Running || after.NextRunAt != nil {
		t.Fatalf("unexpected stopped status: %+v", after)
	}

	runner.mu.Lock()
	for i, tr := range runner.triggers {
		if tr != model.ScrapeTriggerSchedule {
			t.Fatalf("trigger[%d] = %q, want %q", i, tr, model.ScrapeTriggerSchedule)
		}
	}
	runner.mu.Unlock()
}

func TestSchedulerSkipsErrSyncInProgressAndClearsTransientErrors(t *testing.T) {
	called := make(chan int, 10)
	runner := &fakeSyncRunner{
		fn: func(_ context.Context, call int, _ model.ScrapeTrigger, _ scraper.ScrapeOptions) (SyncResult, error) {
			defer func() { called <- call }()
			switch call {
			case 1:
				return SyncResult{}, ErrSyncInProgress
			case 2:
				return SyncResult{}, errors.New("temporary failure")
			default:
				return SyncResult{Status: model.ScrapeRunStatusOK}, nil
			}
		},
	}

	sched, err := NewScheduler(runner, SchedulerOptions{
		Interval:      15 * time.Millisecond,
		SyncOnStartup: true,
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		sched.Run(ctx)
		close(done)
	}()

	// Call 1: ErrSyncInProgress should be skipped without setting LastError.
	select {
	case <-called:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for call 1")
	}
	if st := sched.Status(); st.LastError != "" {
		t.Fatalf("LastError after ErrSyncInProgress = %q, want empty", st.LastError)
	}

	// Call 2: transient error should be recorded in LastError.
	select {
	case <-called:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for call 2")
	}
	// Call 3: success should clear LastError.
	select {
	case <-called:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for call 3")
	}

	cancel()
	<-done

	st := sched.Status()
	if st.LastRunAt == nil {
		t.Fatalf("expected LastRunAt to be set")
	}
	if st.LastError != "" {
		t.Fatalf("expected LastError to be cleared after successful tick, got %q", st.LastError)
	}
}
