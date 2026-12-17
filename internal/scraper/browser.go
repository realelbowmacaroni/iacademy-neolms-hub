package scraper

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/chromedp/cdproto/fetch"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/storage"
	"github.com/chromedp/chromedp"

	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/config"
	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/model"
	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/repository"
)

const (
	defaultViewportWidth  = 1366
	defaultViewportHeight = 768
	defaultUserAgent      = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	maxDownloadBytes      = 100 * 1024 * 1024 // 100 MB safety cap
	defaultDownloadTimeout = 60 * time.Second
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
	cfg       *config.Config
	policy    *model.ReadOnlyPolicy
	blobStore repository.BlobStore
	logf      func(string, ...any)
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

// SetBlobStore configures the optional content-addressed BlobStore used to persist
// downloaded FlowPaper PDFs and inline section images.
func (s *ChromeScraper) SetBlobStore(store repository.BlobStore) {
	s.blobStore = store
}

// ScrapeAll performs a full read-only scrape of NEO LMS.
// Currently delegates to ScrapeLessons (Block 3 will add unified assessments).
func (s *ChromeScraper) ScrapeAll(ctx context.Context) (model.Snapshot, error) {
	return s.ScrapeLessons(ctx, ScrapeOptions{})
}

// resolveURL resolves rawHref against the scraper's configured NEOBaseURL.
func (s *ChromeScraper) resolveURL(rawHref string) string {
	return resolveRelativeURL(s.cfg.NEOBaseURL, rawHref)
}

func resolveRelativeURL(baseURL, rawHref string) string {
	trimmed := strings.TrimSpace(rawHref)
	if trimmed == "" {
		return ""
	}
	ref, err := url.Parse(trimmed)
	if err != nil {
		return trimmed
	}
	if ref.IsAbs() {
		return ref.String()
	}
	base, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil {
		return trimmed
	}
	return base.ResolveReference(ref).String()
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

// downloadWithCookies performs a read-only HTTP GET for fileURL using the
// browser's current cookies, capped at maxDownloadBytes (100 MB).
func (s *ChromeScraper) downloadWithCookies(ctx context.Context, browserCtx context.Context, fileURL string) ([]byte, string, error) {
	absURL := s.resolveURL(fileURL)
	parsed, err := url.Parse(absURL)
	if err != nil {
		return nil, "", fmt.Errorf("parse download URL %q: %w", fileURL, err)
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, "", fmt.Errorf("unsupported download URL scheme %q", parsed.Scheme)
	}
	if s.policy != nil {
		if allowed, reason := s.policy.AllowRequest(http.MethodGet, absURL); !allowed {
			return nil, "", fmt.Errorf("read-only policy blocked download %s: %s", absURL, reason)
		}
	}

	cookieCtx, cookieCancel := context.WithTimeout(browserCtx, 10*time.Second)
	res, err := chromedp.Call(cookieCtx, storage.GetCookies, storage.GetCookiesParams{})
	cookieCancel()
	if err != nil {
		return nil, "", fmt.Errorf("read browser cookies for download: %w", err)
	}

	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, "", fmt.Errorf("create cookie jar: %w", err)
	}

	// Group cookies by synthetic scheme+host URL so net/http attaches them accurately.
	byOrigin := make(map[string][]*http.Cookie)
	for _, c := range res.Cookies {
		if c == nil || c.Name == "" || c.Domain == "" {
			continue
		}
		host := strings.TrimPrefix(c.Domain, ".")
		cScheme := "https"
		if !c.Secure && parsed.Scheme == "http" {
			cScheme = "http"
		}
		origin := cScheme + "://" + host + "/"
		byOrigin[origin] = append(byOrigin[origin], &http.Cookie{
			Name:     c.Name,
			Value:    c.Value,
			Path:     c.Path,
			Domain:   c.Domain,
			Secure:   c.Secure,
			HttpOnly: c.HTTPOnly,
		})
	}
	for origin, list := range byOrigin {
		if u, parseErr := url.Parse(origin); parseErr == nil {
			jar.SetCookies(u, list)
		}
	}

	dlCtx, dlCancel := context.WithTimeout(ctx, defaultDownloadTimeout)
	defer dlCancel()

	client := &http.Client{
		Jar:     jar,
		Timeout: defaultDownloadTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			sc := strings.ToLower(req.URL.Scheme)
			if sc != "http" && sc != "https" {
				return fmt.Errorf("blocked redirect to scheme %q", req.URL.Scheme)
			}
			return nil
		},
	}

	req, err := http.NewRequestWithContext(dlCtx, http.MethodGet, absURL, nil)
	if err != nil {
		return nil, "", fmt.Errorf("build download request: %w", err)
	}
	req.Header.Set("User-Agent", defaultUserAgent)

	resp, err := client.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("download %s: %w", absURL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, "", fmt.Errorf("download %s: HTTP %d %s", absURL, resp.StatusCode, resp.Status)
	}

	limited := io.LimitReader(resp.Body, maxDownloadBytes+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		return nil, "", fmt.Errorf("read download body %s: %w", absURL, err)
	}
	if len(data) > maxDownloadBytes {
		return nil, "", fmt.Errorf("download %s exceeded %d byte safety cap", absURL, maxDownloadBytes)
	}

	return data, resp.Header.Get("Content-Type"), nil
}
