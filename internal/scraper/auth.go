package scraper

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/storage"
	"github.com/chromedp/chromedp"
)

const (
	defaultVerifyTimeout       = 45 * time.Second
	defaultHeadedLoginTimeout  = 3 * time.Minute
	defaultHeadlessStepTimeout = 30 * time.Second
	headedPollInterval         = 2 * time.Second
)

// loggedInBodyPattern matches markers present on an authenticated NEO LMS user dashboard.
var loggedInBodyPattern = regexp.MustCompile(`(?i)Unread Messages|Unread Notifications|Profile settings|Log out`)

// ErrSessionExpired is returned when saved cookies no longer yield an authenticated session.
var ErrSessionExpired = errors.New("saved NEO LMS session is invalid or expired")

// VerifySession loads persisted cookies from cfg.AuthFile, navigates to
// BASE_URL/user_dashboard under the ReadOnlyPolicy guard, and verifies that
// the page is authenticated.
func (s *ChromeScraper) VerifySession(ctx context.Context) error {
	cookies, err := loadCookies(s.cfg.AuthFile)
	if err != nil {
		return err
	}

	browserCtx, cleanup, err := s.newBrowserContext(ctx, false)
	if err != nil {
		return err
	}
	defer cleanup()

	if err := s.enableReadOnlyGuard(browserCtx); err != nil {
		return err
	}

	verifyCtx, cancel := context.WithTimeout(browserCtx, defaultVerifyTimeout)
	defer cancel()

	if err := loadBrowserCookies(verifyCtx, cookies); err != nil {
		return err
	}

	dashboardURL := s.cfg.NEOBaseURL + "/user_dashboard"
	if err := chromedp.Do(verifyCtx,
		chromedp.Navigate(dashboardURL),
		chromedp.WaitReady(chromedp.CSS("body")),
	); err != nil {
		return fmt.Errorf("navigate to %s: %w", dashboardURL, err)
	}

	// Give client-side redirects / widgets a brief moment to settle.
	if err := chromedp.Do(verifyCtx, chromedp.Sleep(1500*time.Millisecond)); err != nil {
		return err
	}

	ok, currentURL, err := checkPageLoggedIn(verifyCtx)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w (landed on %s)", ErrSessionExpired, currentURL)
	}
	return nil
}

// newAuthedSession opens a single headless Chromium context, attempts to reuse
// saved cookies from cfg.AuthFile at /user_dashboard, and if the session is
// missing or expired:
//   - automatically re-authenticates headlessly when credentials are configured,
//     persisting refreshed cookies to cfg.AuthFile, or
//   - returns ErrSessionExpired when credentials are not configured.
//
// Once authenticated and on /user_dashboard, it enables the ReadOnlyPolicy CDP guard.
func (s *ChromeScraper) newAuthedSession(ctx context.Context) (context.Context, func(), error) {
	browserCtx, cleanup, err := s.newBrowserContext(ctx, false)
	if err != nil {
		return nil, nil, err
	}

	authed := false
	if cookies, loadErr := loadCookies(s.cfg.AuthFile); loadErr == nil {
		verifyCtx, cancel := context.WithTimeout(browserCtx, defaultVerifyTimeout)
		if setErr := loadBrowserCookies(verifyCtx, cookies); setErr == nil {
			dashboardURL := s.cfg.NEOBaseURL + "/user_dashboard"
			navErr := chromedp.Do(verifyCtx,
				chromedp.Navigate(dashboardURL),
				chromedp.WaitReady(chromedp.CSS("body")),
				chromedp.Sleep(1500*time.Millisecond),
			)
			if navErr == nil {
				if ok, _, checkErr := checkPageLoggedIn(verifyCtx); checkErr == nil && ok {
					authed = true
				}
			}
		}
		cancel()
	}

	if !authed {
		if s.cfg.ValidateCredentials() != nil {
			cleanup()
			return nil, nil, ErrSessionExpired
		}
		if s.logf != nil {
			s.logf("saved session missing or expired; re-authenticating headlessly")
		}
		if err := s.performHeadlessLogin(browserCtx, defaultHeadlessStepTimeout); err != nil {
			cleanup()
			return nil, nil, fmt.Errorf("auto re-login: %w", err)
		}
		if err := s.saveBrowserCookies(browserCtx); err != nil {
			cleanup()
			return nil, nil, err
		}
		// Ensure we are positioned on /user_dashboard for subsequent discovery.
		dashCtx, cancel := context.WithTimeout(browserCtx, defaultHeadlessStepTimeout)
		curURL, _ := chromedp.Run(dashCtx, chromedp.Location())
		if !strings.Contains(strings.ToLower(curURL), "/user_dashboard") {
			dashboardURL := s.cfg.NEOBaseURL + "/user_dashboard"
			err = chromedp.Do(dashCtx,
				chromedp.Navigate(dashboardURL),
				chromedp.WaitReady(chromedp.CSS("body")),
				chromedp.Sleep(1500*time.Millisecond),
			)
		}
		cancel()
		if err != nil {
			cleanup()
			return nil, nil, fmt.Errorf("navigate to dashboard after re-login: %w", err)
		}
	}

	if err := s.enableReadOnlyGuard(browserCtx); err != nil {
		cleanup()
		return nil, nil, err
	}

	return browserCtx, cleanup, nil
}

// Login establishes an authenticated NEO LMS session and saves cookies to cfg.AuthFile.
func (s *ChromeScraper) Login(ctx context.Context, opts LoginOptions) error {
	if !opts.Fresh {
		if err := s.VerifySession(ctx); err == nil {
			if s.logf != nil {
				s.logf("existing session in %s is valid; skipping login (pass --fresh to force)", s.cfg.AuthFile)
			}
			return nil
		}
	}

	credsErr := s.cfg.ValidateCredentials()
	useHeaded := opts.Headed || (!s.cfg.Headless && credsErr != nil)
	if useHeaded {
		timeout := opts.Timeout
		if timeout <= 0 {
			timeout = defaultHeadedLoginTimeout
		}
		return s.loginHeaded(ctx, timeout)
	}

	if credsErr != nil {
		return fmt.Errorf("%w: set NEO_USERID and NEO_PASSWORD in .env or environment, or run with --headed for interactive SSO login", credsErr)
	}

	return s.loginHeadless(ctx, opts.Timeout)
}

func (s *ChromeScraper) loginHeaded(ctx context.Context, timeout time.Duration) error {
	browserCtx, cleanup, err := s.newBrowserContext(ctx, true)
	if err != nil {
		return err
	}
	defer cleanup()

	navCtx, navCancel := context.WithTimeout(browserCtx, defaultHeadlessStepTimeout)
	err = chromedp.Do(navCtx,
		chromedp.Navigate(s.cfg.NEOBaseURL),
		chromedp.WaitReady(chromedp.CSS("body")),
	)
	navCancel()
	if err != nil {
		return fmt.Errorf("open %s: %w", s.cfg.NEOBaseURL, err)
	}

	fmt.Printf("\nBrowser opened at %s.\nPlease complete login (e.g. Google SSO) in the browser window.\nWaiting up to %s for /user_dashboard...\n\n",
		s.cfg.NEOBaseURL, timeout.Round(time.Second))

	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(headedPollInterval)
	defer ticker.Stop()

	for {
		checkCtx, checkCancel := context.WithTimeout(browserCtx, 10*time.Second)
		ok, currentURL, checkErr := checkPageLoggedIn(checkCtx)
		checkCancel()

		if checkErr == nil && ok && strings.Contains(strings.ToLower(currentURL), "/user_dashboard") {
			if err := s.enableReadOnlyGuard(browserCtx); err != nil {
				return err
			}
			return s.saveBrowserCookies(browserCtx)
		}

		if time.Now().After(deadline) {
			return fmt.Errorf("timed out after %s waiting for interactive login to reach /user_dashboard", timeout)
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (s *ChromeScraper) loginHeadless(ctx context.Context, timeout time.Duration) error {
	browserCtx, cleanup, err := s.newBrowserContext(ctx, false)
	if err != nil {
		return err
	}
	defer cleanup()

	stepTimeout := timeout
	if stepTimeout <= 0 {
		stepTimeout = defaultHeadlessStepTimeout
	}

	if err := s.performHeadlessLogin(browserCtx, stepTimeout); err != nil {
		return err
	}

	// Enable ReadOnlyPolicy guard now that login has completed.
	if err := s.enableReadOnlyGuard(browserCtx); err != nil {
		return err
	}

	return s.saveBrowserCookies(browserCtx)
}

func (s *ChromeScraper) performHeadlessLogin(browserCtx context.Context, stepTimeout time.Duration) error {
	// 1. Open base URL.
	stepCtx, cancel := context.WithTimeout(browserCtx, stepTimeout)
	err := chromedp.Do(stepCtx,
		chromedp.Navigate(s.cfg.NEOBaseURL),
		chromedp.WaitReady(chromedp.CSS("body")),
	)
	cancel()
	if err != nil {
		return fmt.Errorf("open %s: %w", s.cfg.NEOBaseURL, err)
	}

	// 2. Click desktop login link a.roundedBtn[href="/log_in/form"], falling back
	// to the last a[href="/log_in/form"] on the page.
	stepCtx, cancel = context.WithTimeout(browserCtx, stepTimeout)
	clicked, err := chromedp.Run(stepCtx, chromedp.Evaluate[bool](`(() => {
		const primary = document.querySelector('a.roundedBtn[href="/log_in/form"]');
		if (primary) {
			primary.click();
			return true;
		}
		const all = document.querySelectorAll('a[href="/log_in/form"]');
		if (all.length > 0) {
			all[all.length - 1].click();
			return true;
		}
		return false;
	})()`))
	cancel()
	if err != nil {
		return fmt.Errorf("click login link: %w", err)
	}
	if !clicked {
		return errors.New("could not find login link a.roundedBtn[href=\"/log_in/form\"] or a[href=\"/log_in/form\"]")
	}

	// 3. Wait for login form, fill credentials, check remember-me (#checkboxName), and submit.
	stepCtx, cancel = context.WithTimeout(browserCtx, stepTimeout)
	err = chromedp.Do(stepCtx,
		chromedp.WaitVisible(chromedp.CSS("#userid")),
		chromedp.Clear(chromedp.CSS("#userid")),
		chromedp.SendKeys(chromedp.CSS("#userid"), s.cfg.NEOUserID),
		chromedp.Clear(chromedp.CSS("#password")),
		chromedp.SendKeys(chromedp.CSS("#password"), s.cfg.NEOPassword),
	)
	cancel()
	if err != nil {
		return fmt.Errorf("fill login form: %w", err)
	}

	// Check #checkboxName if present (best-effort; do not fail if already checked or absent).
	stepCtx, cancel = context.WithTimeout(browserCtx, 5*time.Second)
	_, _ = chromedp.Run(stepCtx, chromedp.Evaluate[bool](`(() => {
		const cb = document.querySelector('#checkboxName');
		if (cb && !cb.checked) {
			cb.click();
			return true;
		}
		return false;
	})()`))
	cancel()

	// Submit the form.
	stepCtx, cancel = context.WithTimeout(browserCtx, stepTimeout)
	err = chromedp.Do(stepCtx,
		chromedp.Click(chromedp.CSS("#submit_button")),
		chromedp.Sleep(2*time.Second),
		chromedp.WaitReady(chromedp.CSS("body")),
	)
	cancel()
	if err != nil {
		return fmt.Errorf("submit login form: %w", err)
	}

	// 4. Check for login error alerts before verifying dashboard markers.
	stepCtx, cancel = context.WithTimeout(browserCtx, 10*time.Second)
	alertText, _ := chromedp.Run(stepCtx, chromedp.Evaluate[string](`(() => {
		const els = document.querySelectorAll('#alerts, .alert_block, .alert, [role="alert"]');
		const parts = [];
		for (const el of els) {
			const style = window.getComputedStyle(el);
			if (style.display === 'none' || style.visibility === 'hidden') continue;
			const t = (el.innerText || el.textContent || '').trim();
			if (t) parts.push(t);
		}
		return parts.join(' | ');
	})()`))
	cancel()

	// 5. Verify logged-in dashboard markers (navigate to /user_dashboard if not already there).
	stepCtx, cancel = context.WithTimeout(browserCtx, stepTimeout)
	ok, currentURL, err := checkPageLoggedIn(stepCtx)
	cancel()
	if err != nil {
		return err
	}
	if !ok {
		if alertText != "" {
			return fmt.Errorf("login rejected by NEO LMS: %s", alertText)
		}
		// Try explicit navigation to /user_dashboard in case login landed on an intermediate page.
		dashboardURL := s.cfg.NEOBaseURL + "/user_dashboard"
		stepCtx, cancel = context.WithTimeout(browserCtx, stepTimeout)
		err = chromedp.Do(stepCtx,
			chromedp.Navigate(dashboardURL),
			chromedp.WaitReady(chromedp.CSS("body")),
			chromedp.Sleep(1500*time.Millisecond),
		)
		if err == nil {
			ok, currentURL, err = checkPageLoggedIn(stepCtx)
		}
		cancel()
		if err != nil {
			return fmt.Errorf("verify dashboard after login: %w", err)
		}
		if !ok {
			return fmt.Errorf("login did not reach authenticated dashboard (current URL: %s)", currentURL)
		}
	}
	return nil
}

func (s *ChromeScraper) saveBrowserCookies(browserCtx context.Context) error {
	saveCtx, cancel := context.WithTimeout(browserCtx, 15*time.Second)
	defer cancel()

	res, err := chromedp.Call(saveCtx, storage.GetCookies, storage.GetCookiesParams{})
	if err != nil {
		return fmt.Errorf("get browser cookies: %w", err)
	}
	if len(res.Cookies) == 0 {
		return errors.New("browser returned no cookies after login")
	}
	if err := saveCookies(s.cfg.AuthFile, res.Cookies); err != nil {
		return err
	}
	if s.logf != nil {
		s.logf("saved %d session cookies to %s", len(res.Cookies), s.cfg.AuthFile)
	}
	return nil
}

func loadBrowserCookies(ctx context.Context, cookies []*network.Cookie) error {
	params := cookiesToParams(cookies)
	if len(params) == 0 {
		return ErrNoSavedSession
	}
	if _, err := chromedp.Call(ctx, storage.SetCookies, storage.SetCookiesParams{
		Cookies: params,
	}); err != nil {
		return fmt.Errorf("set browser cookies: %w", err)
	}
	return nil
}

func checkPageLoggedIn(ctx context.Context) (bool, string, error) {
	currentURL, err := chromedp.Run(ctx, chromedp.Location())
	if err != nil {
		return false, "", fmt.Errorf("read current URL: %w", err)
	}
	bodyText, err := chromedp.Run(ctx, chromedp.Evaluate[string](`document.body ? (document.body.innerText || '') : ''`))
	if err != nil {
		return false, currentURL, fmt.Errorf("read page body text: %w", err)
	}
	return isLoggedIn(currentURL, bodyText), currentURL, nil
}

// isLoggedIn reports whether the given final URL and visible body text indicate
// an authenticated NEO LMS session.
func isLoggedIn(currentURL, bodyText string) bool {
	lowerURL := strings.ToLower(strings.TrimSpace(currentURL))
	if lowerURL == "" {
		return false
	}
	if strings.Contains(lowerURL, "/site/not_logged_in") || strings.Contains(lowerURL, "/log_in") {
		return false
	}
	return loggedInBodyPattern.MatchString(bodyText)
}
