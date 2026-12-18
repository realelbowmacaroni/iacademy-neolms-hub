package scraper

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/fetch"
	"github.com/chromedp/cdproto/network"

	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/config"
	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/model"
)

func TestCookiesRoundTripAndPermissions(t *testing.T) {
	tmpDir := t.TempDir()
	authFile := filepath.Join(tmpDir, "nested", "dir", "auth.json")

	want := []*network.Cookie{
		{
			Name:     "_neo_session",
			Value:    "secret-session-token",
			Domain:   "iacademy-college.neolms.com",
			Path:     "/",
			HTTPOnly: true,
			Secure:   true,
			Session:  true,
			Expires:  -1,
			SameSite: network.CookieSameSiteLax,
		},
		{
			Name:     "remember_me",
			Value:    "abc123",
			Domain:   "iacademy-college.neolms.com",
			Path:     "/",
			HTTPOnly: true,
			Secure:   true,
			Session:  false,
			Expires:  1893456000,
			SameSite: network.CookieSameSiteNone,
		},
	}

	if err := saveCookies(authFile, want); err != nil {
		t.Fatalf("saveCookies() error = %v", err)
	}

	info, err := os.Stat(authFile)
	if err != nil {
		t.Fatalf("os.Stat(%s) error = %v", authFile, err)
	}
	if gotPerm := info.Mode().Perm(); gotPerm != 0o600 {
		t.Fatalf("auth file permissions = %o, want 0600", gotPerm)
	}

	got, err := loadCookies(authFile)
	if err != nil {
		t.Fatalf("loadCookies() error = %v", err)
	}
	if len(got) != len(want) {
		t.Fatalf("len(got) = %d, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i].Name != want[i].Name ||
			got[i].Value != want[i].Value ||
			got[i].Domain != want[i].Domain ||
			got[i].Path != want[i].Path ||
			got[i].HTTPOnly != want[i].HTTPOnly ||
			got[i].Secure != want[i].Secure ||
			got[i].Session != want[i].Session ||
			got[i].Expires != want[i].Expires ||
			got[i].SameSite != want[i].SameSite {
			t.Errorf("cookie[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}

	params := cookiesToParams(got)
	if len(params) != 2 {
		t.Fatalf("len(params) = %d, want 2", len(params))
	}
	if params[0].Expires != 0 {
		t.Errorf("session cookie param Expires = %v, want 0", params[0].Expires)
	}
	if params[1].Expires != cdp.TimeSinceEpoch(1893456000) {
		t.Errorf("persistent cookie param Expires = %v, want 1893456000", params[1].Expires)
	}
}

func TestLoadCookiesMissingFile(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "does-not-exist.json")
	_, err := loadCookies(missing)
	if !errors.Is(err, ErrNoSavedSession) {
		t.Fatalf("loadCookies(missing) error = %v, want ErrNoSavedSession", err)
	}
}

func TestIsLoggedIn(t *testing.T) {
	tests := []struct {
		name string
		url  string
		body string
		want bool
	}{
		{
			name: "valid dashboard with Unread Messages",
			url:  "https://iacademy-college.neolms.com/user_dashboard",
			body: "Welcome back! Unread Messages (2)",
			want: true,
		},
		{
			name: "valid dashboard with case-insensitive Log out",
			url:  "https://iacademy-college.neolms.com/user_dashboard?tab=classes",
			body: "My Classes | log OUT",
			want: true,
		},
		{
			name: "valid dashboard with Profile settings",
			url:  "https://iacademy-college.neolms.com/user_dashboard",
			body: "Account: Profile settings",
			want: true,
		},
		{
			name: "valid dashboard with Unread Notifications",
			url:  "https://iacademy-college.neolms.com/user_dashboard",
			body: "Unread Notifications",
			want: true,
		},
		{
			name: "redirected to /site/not_logged_in even if body contains marker text",
			url:  "https://iacademy-college.neolms.com/site/not_logged_in?from=%2Fuser_dashboard&log_in_required=true",
			body: "Please sign in. Unread Messages",
			want: false,
		},
		{
			name: "on /log_in/form",
			url:  "https://iacademy-college.neolms.com/log_in/form",
			body: "User ID Password Log out",
			want: false,
		},
		{
			name: "dashboard URL without logged-in markers",
			url:  "https://iacademy-college.neolms.com/user_dashboard",
			body: "Loading...",
			want: false,
		},
		{
			name: "empty URL",
			url:  "",
			body: "Unread Messages",
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isLoggedIn(tc.url, tc.body); got != tc.want {
				t.Errorf("isLoggedIn(%q, %q) = %v, want %v", tc.url, tc.body, got, tc.want)
			}
		})
	}
}

func TestReadOnlyGuardHandler(t *testing.T) {
	policy := model.NewReadOnlyPolicy("https://iacademy-college.neolms.com")

	tests := []struct {
		name        string
		method      string
		url         string
		wantBlocked bool
	}{
		{
			name:        "allows normal GET dashboard",
			method:      "GET",
			url:         "https://iacademy-college.neolms.com/user_dashboard",
			wantBlocked: false,
		},
		{
			name:        "allows NEO widget read POST class_lists_widget",
			method:      "POST",
			url:         "https://iacademy-college.neolms.com/class_lists_widget/completed",
			wantBlocked: false,
		},
		{
			name:        "allows NEO widget read POST user_to_do_widget",
			method:      "POST",
			url:         "https://iacademy-college.neolms.com/user_to_do_widget/load",
			wantBlocked: false,
		},
		{
			name:        "blocks dropbox assignment submit POST",
			method:      "POST",
			url:         "https://iacademy-college.neolms.com/student_dropbox_assignment/submit/12345",
			wantBlocked: true,
		},
		{
			name:        "blocks quiz answer POST",
			method:      "POST",
			url:         "https://iacademy-college.neolms.com/student_quiz_assignment/answer",
			wantBlocked: true,
		},
		{
			name:        "blocks comment POST",
			method:      "POST",
			url:         "https://iacademy-college.neolms.com/comment/create",
			wantBlocked: true,
		},
		{
			name:        "blocks file upload PUT",
			method:      "PUT",
			url:         "https://iacademy-college.neolms.com/upload/file",
			wantBlocked: true,
		},
		{
			name:        "blocks enroll DELETE",
			method:      "DELETE",
			url:         "https://iacademy-college.neolms.com/enroll/99",
			wantBlocked: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var continued, failed bool
			var gotReason network.ErrorReason

			ev := fetch.EventRequestPaused{
				RequestID: fetch.RequestID("req-1"),
				Request: &network.Request{
					Method: tc.method,
					URL:    tc.url,
				},
			}

			err := handlePausedRequest(
				policy,
				ev,
				func(id fetch.RequestID) error {
					continued = true
					return nil
				},
				func(id fetch.RequestID, reason network.ErrorReason, _ string) error {
					failed = true
					gotReason = reason
					return nil
				},
			)
			if err != nil {
				t.Fatalf("handlePausedRequest() error = %v", err)
			}

			if tc.wantBlocked {
				if !failed || continued {
					t.Errorf("expected request to be blocked (failed=%v, continued=%v)", failed, continued)
				}
				if gotReason != network.ErrorReasonBlockedByClient {
					t.Errorf("ErrorReason = %q, want %q", gotReason, network.ErrorReasonBlockedByClient)
				}
			} else {
				if !continued || failed {
					t.Errorf("expected request to continue (continued=%v, failed=%v)", continued, failed)
				}
			}
		})
	}
}

func TestResolveChromiumBinExplicitPath(t *testing.T) {
	fakeBin := filepath.Join(t.TempDir(), "fake-chromium")
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("write fake binary: %v", err)
	}

	got, err := resolveChromiumBin(fakeBin)
	if err != nil {
		t.Fatalf("resolveChromiumBin(%q) error = %v", fakeBin, err)
	}
	if got != fakeBin {
		t.Fatalf("resolveChromiumBin(%q) = %q, want %q", fakeBin, got, fakeBin)
	}
}

func TestResolveChromiumBinFallbackBrave(t *testing.T) {
	binDir := t.TempDir()
	fakeBrave := filepath.Join(binDir, "brave")
	if err := os.WriteFile(fakeBrave, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("write fake brave: %v", err)
	}

	t.Setenv("PATH", binDir)
	got, err := resolveChromiumBin("/nonexistent/usr/bin/chromium")
	if err != nil {
		t.Fatalf("resolveChromiumBin(missing) error = %v", err)
	}
	if got != fakeBrave {
		t.Fatalf("resolveChromiumBin(missing) = %q, want %q", got, fakeBrave)
	}
}

func TestNewChromeScraperRejectsNilConfig(t *testing.T) {
	if _, err := NewChromeScraper(nil); err == nil {
		t.Fatal("NewChromeScraper(nil) expected error, got nil")
	}
}

func TestScrapeAllRequiresBrowserOrSession(t *testing.T) {
	s, err := NewChromeScraper(&config.Config{
		NEOBaseURL:  "https://iacademy-college.neolms.com",
		AuthFile:    filepath.Join(t.TempDir(), "missing-auth.json"),
		ChromiumBin: "/nonexistent/chromium-for-test",
	})
	if err != nil {
		t.Fatalf("NewChromeScraper() error = %v", err)
	}

	t.Setenv("PATH", t.TempDir())
	_, err = s.ScrapeAll(context.Background())
	if err == nil {
		t.Fatal("ScrapeAll() expected error when no chromium binary is available, got nil")
	}
}
