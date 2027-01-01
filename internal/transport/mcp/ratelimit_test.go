package mcp

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestRateLimiterTokenBucketAndCleanup(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	rl := NewRateLimiter(RateLimiterConfig{
		RPM:             60, // 1 req/sec
		Burst:           2,
		StaleAfter:      5 * time.Minute,
		CleanupInterval: 1 * time.Minute,
		Now:             func() time.Time { return now },
	})

	if ok, _ := rl.Allow("client:a"); !ok {
		t.Fatal("1st request should be allowed")
	}
	if ok, _ := rl.Allow("client:a"); !ok {
		t.Fatal("2nd request should be allowed")
	}
	if ok, retry := rl.Allow("client:a"); ok || retry < time.Second {
		t.Fatalf("3rd request should be denied with retry>=1s, got allowed=%v retry=%v", ok, retry)
	}

	// Independent key is unaffected.
	if ok, _ := rl.Allow("client:b"); !ok {
		t.Fatal("client:b should be allowed")
	}

	// Advance 2 seconds -> refills tokens for client:a.
	now = now.Add(2 * time.Second)
	if ok, _ := rl.Allow("client:a"); !ok {
		t.Fatal("client:a should be allowed after refill")
	}

	// Advance past StaleAfter -> Cleanup removes stale entries.
	now = now.Add(6 * time.Minute)
	if removed := rl.Cleanup(); removed != 2 {
		t.Errorf("Cleanup() removed = %d, want 2", removed)
	}
	if rl.Len() != 0 {
		t.Errorf("Len() = %d, want 0", rl.Len())
	}
}

func TestRateLimiterHTTP429OnMCPAndOAuth(t *testing.T) {
	srv, _ := newTestServer(t, func(cfg *Config) {
		cfg.RateLimitRPM = 60
		cfg.RateLimitBurst = 2
	})

	// 1. OAuth endpoint rate limited by IP.
	for i := 1; i <= 3; i++ {
		req := httptest.NewRequest(http.MethodPost, "/oauth/register", strings.NewReader(`{"redirect_uris":["https://client.example.com/cb"]}`))
		req.RemoteAddr = "203.0.113.10:40000"
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if i <= 2 && rec.Code != http.StatusCreated {
			t.Fatalf("register #%d status = %d, want 201", i, rec.Code)
		}
		if i == 3 {
			if rec.Code != http.StatusTooManyRequests {
				t.Fatalf("register #3 status = %d, want 429", rec.Code)
			}
			ra, err := strconv.Atoi(rec.Header().Get("Retry-After"))
			if err != nil || ra < 1 {
				t.Errorf("expected Retry-After >= 1, got %q", rec.Header().Get("Retry-After"))
			}
		}
	}

	// 2. Authenticated /mcp requests rate limited by client_id.
	token, err := srv.OAuth().SignAccessToken("client-rate-test", ScopeRead)
	if err != nil {
		t.Fatalf("SignAccessToken: %v", err)
	}
	var sessionID string
	for i := 1; i <= 3; i++ {
		body := `{"jsonrpc":"2.0","id":1,"method":"ping"}`
		if i == 1 {
			body = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`
		}
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
		req.RemoteAddr = "203.0.113.99:50000"
		req.Header.Set("Authorization", "Bearer "+token)
		if sessionID != "" {
			req.Header.Set(mcpSessionHeader, sessionID)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if i == 1 {
			if rec.Code != http.StatusOK {
				t.Fatalf("mcp initialize status = %d, want 200", rec.Code)
			}
			sessionID = rec.Header().Get(mcpSessionHeader)
			if sessionID == "" {
				t.Fatal("expected Mcp-Session-Id from initialize")
			}
		}
		if i == 2 && rec.Code != http.StatusOK {
			t.Fatalf("mcp ping #%d status = %d, want 200", i, rec.Code)
		}
		if i == 3 {
			if rec.Code != http.StatusTooManyRequests {
				t.Fatalf("mcp ping #3 status = %d, want 429", rec.Code)
			}
			if rec.Header().Get("Retry-After") == "" {
				t.Error("expected Retry-After header on 429")
			}
		}
	}
}
