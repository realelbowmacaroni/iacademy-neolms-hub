package scraper

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"strings"

	"github.com/chromedp/cdproto/fetch"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/chromedp"

	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/config"
	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/model"
)

const (
	defaultViewportWidth  = 1366
	defaultViewportHeight = 768
	defaultUserAgent      = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
)

var chromiumFallbackNames = []string{
	"chromium",
	"chromium-browser",
	"google-chrome",
	"brave",
	"brave-browser",
}

// ChromeScraper implements Scraper using chromedp driving a local Chromium binary.
type ChromeScraper struct {
	cfg    *config.Config
	policy *model.ReadOnlyPolicy
	logf   func(string, ...any)
}

// Compile-time check that ChromeScraper satisfies Scraper.
var _ Scraper = (*ChromeScraper)(nil)

// NewChromeScraper constructs a ChromeScraper configured from cfg.
func NewChromeScraper(cfg *config.Config) (*ChromeScraper, error) {
	if cfg == nil {
		return nil, errors.New("config must not be nil")
	}
	return &ChromeScraper{
		cfg:    cfg,
		policy: model.NewReadOnlyPolicy(cfg.NEOBaseURL),
		logf:   log.Printf,
	}, nil
}

// ScrapeAll performs a full read-only scrape of NEO LMS.
// Blocks 2-3 will implement course, lesson, document, and assessment extraction.
func (s *ChromeScraper) ScrapeAll(_ context.Context) (model.Snapshot, error) {
	return model.Snapshot{}, ErrNotImplemented
}

// resolveChromiumBin locates an executable Chromium binary, preferring the
// configured path and falling back to PATH lookups for common binary names.
func resolveChromiumBin(configured string) (string, error) {
	configured = strings.TrimSpace(configured)
	if configured != "" {
		if info, err := os.Stat(configured); err == nil && !info.IsDir() {
			return configured, nil
		}
		if found, err := exec.LookPath(configured); err == nil {
			return found, nil
		}
	}

	for _, name := range chromiumFallbackNames {
		if found, err := exec.LookPath(name); err == nil {
			return found, nil
		}
	}

	return "", fmt.Errorf("chromium binary not found (checked CHROMIUM_BIN=%q and PATH for %s)",
		configured, strings.Join(chromiumFallbackNames, ", "))
}

// newBrowserContext creates a single Chromium ExecAllocator + target context
// for one operation, configured with a 1366x768 viewport and desktop Chrome UA.
func (s *ChromeScraper) newBrowserContext(parent context.Context, headed bool) (context.Context, func(), error) {
	bin, err := resolveChromiumBin(s.cfg.ChromiumBin)
	if err != nil {
		return nil, nil, err
	}

	opts := make([]chromedp.ExecAllocatorOption, 0, len(chromedp.DefaultExecAllocatorOptions)+4)
	opts = append(opts, chromedp.DefaultExecAllocatorOptions[:]...)
	opts = append(opts,
		chromedp.ExecPath(bin),
		chromedp.WindowSize(defaultViewportWidth, defaultViewportHeight),
		chromedp.UserAgent(defaultUserAgent),
	)
	if headed {
		opts = append(opts, chromedp.VisibleWindow)
	}

	allocCtx, allocCancel := chromedp.NewExecAllocator(parent, opts...)
	browserCtx, browserCancel := chromedp.NewContext(allocCtx)

	cleanup := func() {
		browserCancel()
		allocCancel()
	}

	// Start the browser bound to browserCtx so per-step timeouts derived from
	// browserCtx do not tear down the browser instance.
	if err := chromedp.Do(browserCtx); err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("start chromium (%s): %w", bin, err)
	}

	if !headed {
		if err := chromedp.Do(browserCtx, chromedp.EmulateViewport(defaultViewportWidth, defaultViewportHeight)); err != nil {
			cleanup()
			return nil, nil, fmt.Errorf("set viewport: %w", err)
		}
	}

	return browserCtx, cleanup, nil
}

// enableReadOnlyGuard enables CDP Fetch interception on browserCtx and blocks
// any request rejected by s.policy.AllowRequest while allowing permitted
// requests (including NEO LMS read-only widget POSTs) to continue.
// Call this ONLY after login has completed (or during read-only session checks).
func (s *ChromeScraper) enableReadOnlyGuard(browserCtx context.Context) error {
	events := chromedp.Events(browserCtx, fetch.RequestPaused)

	if _, err := chromedp.Call(browserCtx, fetch.Enable, fetch.EnableParams{
		Patterns: []*fetch.RequestPattern{{URLPattern: "*"}},
	}); err != nil {
		return fmt.Errorf("enable fetch read-only guard: %w", err)
	}

	go func() {
		for ev, err := range events {
			if err != nil {
				return
			}
			_ = handlePausedRequest(
				s.policy,
				ev,
				func(id fetch.RequestID) error {
					_, callErr := chromedp.Call(browserCtx, fetch.ContinueRequest, fetch.ContinueRequestParams{
						RequestID: id,
					})
					return callErr
				},
				func(id fetch.RequestID, reason network.ErrorReason, policyReason string) error {
					if s.logf != nil {
						s.logf("read-only guard blocked %s %s (%s)", ev.Request.Method, ev.Request.URL, policyReason)
					}
					_, callErr := chromedp.Call(browserCtx, fetch.FailRequest, fetch.FailRequestParams{
						RequestID:   id,
						ErrorReason: reason,
					})
					return callErr
				},
			)
		}
	}()

	return nil
}

// handlePausedRequest evaluates a single paused CDP Fetch request against policy
// and invokes either onContinue or onFail. Separated from CDP transport so it
// can be unit-tested offline.
func handlePausedRequest(
	policy *model.ReadOnlyPolicy,
	ev fetch.EventRequestPaused,
	onContinue func(fetch.RequestID) error,
	onFail func(fetch.RequestID, network.ErrorReason, string) error,
) error {
	if ev.Request == nil {
		return onContinue(ev.RequestID)
	}

	if policy == nil {
		return onContinue(ev.RequestID)
	}

	allowed, reason := policy.AllowRequest(ev.Request.Method, ev.Request.URL)
	if !allowed {
		return onFail(ev.RequestID, network.ErrorReasonBlockedByClient, reason)
	}
	return onContinue(ev.RequestID)
}
