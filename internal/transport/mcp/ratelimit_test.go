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

func TestExtractClientIPPriorityAndTrustToggle(t *testing.T) {
	cases := []struct {
		name       string
		trustProxy bool
		remoteAddr string
		headers    map[string]string
		want       string
	}{
		{
			name:       "trust_true_prefers_cf_connecting_ip",
			trustProxy: true,
			remoteAddr: "127.0.0.1:41234",
			headers: map[string]string{
				"CF-Connecting-IP": "198.51.100.42",
				"X-Forwarded-For":  "203.0.113.7, 10.0.0.1",
				"X-Real-IP":        "192.0.2.9",
			},
			want: "198.51.100.42",
		},
		{
			name:       "trust_true_cf_ipv6",
			trustProxy: true,
			remoteAddr: "127.0.0.1:41234",
			headers: map[string]string{
				"CF-Connecting-IP": " 2001:db8::1 ",
			},
			want: "2001:db8::1",
		},
		{
			name:       "trust_true_invalid_cf_falls_back_to_xff",
			trustProxy: true,
			remoteAddr: "127.0.0.1:41234",
			headers: map[string]string{
				"CF-Connecting-IP": "not-an-ip",
				"X-Forwarded-For":  "garbage, 203.0.113.7, 10.0.0.1",
				"X-Real-IP":        "192.0.2.9",
			},
			want: "203.0.113.7",
		},
		{
			name:       "trust_true_absent_cf_falls_back_to_xff_first_valid",
			trustProxy: true,
			remoteAddr: "127.0.0.1:41234",
			headers: map[string]string{
				"X-Forwarded-For": "203.0.113.8, 10.0.0.1",
				"X-Real-IP":       "192.0.2.9",
			},
			want: "203.0.113.8",
		},
		{
			name:       "trust_true_invalid_cf_and_xff_falls_back_to_x_real_ip",
			trustProxy: true,
			remoteAddr: "127.0.0.1:41234",
			headers: map[string]string{
				"CF-Connecting-IP": "spoofed-host",
				"X-Forwarded-For":  "bad1, bad2",
				"X-Real-IP":        "192.0.2.9",
			},
			want: "192.0.2.9",
		},
		{
			name:       "trust_true_all_proxy_headers_invalid_or_absent_falls_back_to_remote_addr",
			trustProxy: true,
			remoteAddr: "192.0.2.55:50000",
			headers: map[string]string{
				"CF-Connecting-IP": "invalid",
				"X-Forwarded-For":  "also-invalid",
				"X-Real-IP":        "nope",
			},
			want: "192.0.2.55",
		},
		{
			name:       "trust_false_ignores_all_proxy_headers",
			trustProxy: false,
			remoteAddr: "127.0.0.1:41234",
			headers: map[string]string{
				"CF-Connecting-IP": "198.51.100.42",
				"X-Forwarded-For":  "203.0.113.7",
				"X-Real-IP":        "192.0.2.9",
			},
			want: "127.0.0.1",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/oauth/register", nil)
			req.RemoteAddr = tc.remoteAddr
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			if got := extractClientIP(req, tc.trustProxy); got != tc.want {
				t.Fatalf("extractClientIP(trust=%v) = %q, want %q", tc.trustProxy, got, tc.want)
			}
		})
	}
}

func TestRateLimiterTrustProxyHeadersCFConnectingIPBuckets(t *testing.T) {
	srv, _ := newTestServer(t, func(cfg *Config) {
		cfg.RateLimitRPM = 60
		cfg.RateLimitBurst = 1
		cfg.TrustProxyHeaders = true
	})

	doRegister := func(cfIP, xff, xri string) int {
		req := httptest.NewRequest(http.MethodPost, "/oauth/register", strings.NewReader(`{"redirect_uris":["https://client.example.com/cb"]}`))
		// All requests arrive from the same local cloudflared tunnel loopback address.
		req.RemoteAddr = "127.0.0.1:45000"
		if cfIP != "" {
			req.Header.Set("CF-Connecting-IP", cfIP)
		}
		if xff != "" {
			req.Header.Set("X-Forwarded-For", xff)
		}
		if xri != "" {
			req.Header.Set("X-Real-IP", xri)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec.Code
	}

	// Client A consumes its burst of 1, then gets 429.
	if code := doRegister("198.51.100.1", "", ""); code != http.StatusCreated {
		t.Fatalf("client A #1 status = %d, want 201", code)
	}
	if code := doRegister("198.51.100.1", "", ""); code != http.StatusTooManyRequests {
		t.Fatalf("client A #2 status = %d, want 429", code)
	}

	// Client B over the same RemoteAddr gets its own bucket via CF-Connecting-IP.
	if code := doRegister("198.51.100.2", "", ""); code != http.StatusCreated {
		t.Fatalf("client B #1 status = %d, want 201", code)
	}

	// Fallback to X-Forwarded-For when CF-Connecting-IP is invalid.
	if code := doRegister("not-an-ip", "203.0.113.10, 10.0.0.1", ""); code != http.StatusCreated {
		t.Fatalf("XFF fallback #1 status = %d, want 201", code)
	}
	if code := doRegister("not-an-ip", "203.0.113.10, 10.0.0.1", ""); code != http.StatusTooManyRequests {
		t.Fatalf("XFF fallback #2 status = %d, want 429", code)
	}

	// Fallback to X-Real-IP when CF-Connecting-IP and X-Forwarded-For are absent.
	if code := doRegister("", "", "192.0.2.77"); code != http.StatusCreated {
		t.Fatalf("X-Real-IP fallback #1 status = %d, want 201", code)
	}
	if code := doRegister("", "", "192.0.2.77"); code != http.StatusTooManyRequests {
		t.Fatalf("X-Real-IP fallback #2 status = %d, want 429", code)
	}
}

func TestRateLimiterIgnoresSpoofedProxyHeadersWhenUntrusted(t *testing.T) {
	srv, _ := newTestServer(t, func(cfg *Config) {
		cfg.RateLimitRPM = 60
		cfg.RateLimitBurst = 1
		cfg.TrustProxyHeaders = false
	})

	req1 := httptest.NewRequest(http.MethodPost, "/oauth/register", strings.NewReader(`{"redirect_uris":["https://client.example.com/cb"]}`))
	req1.RemoteAddr = "203.0.113.50:40001"
	req1.Header.Set("CF-Connecting-IP", "198.51.100.1")
	req1.Header.Set("X-Forwarded-For", "198.51.100.1")
	rec1 := httptest.NewRecorder()
	srv.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusCreated {
		t.Fatalf("req1 status = %d, want 201", rec1.Code)
	}

	// Rotating spoofed CF-Connecting-IP and X-Forwarded-For must NOT bypass the RemoteAddr bucket.
	req2 := httptest.NewRequest(http.MethodPost, "/oauth/register", strings.NewReader(`{"redirect_uris":["https://client.example.com/cb"]}`))
	req2.RemoteAddr = "203.0.113.50:40002"
	req2.Header.Set("CF-Connecting-IP", "198.51.100.2")
	req2.Header.Set("X-Forwarded-For", "198.51.100.3")
	req2.Header.Set("X-Real-IP", "198.51.100.4")
	rec2 := httptest.NewRecorder()
	srv.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusTooManyRequests {
		t.Fatalf("req2 with spoofed proxy headers status = %d, want 429", rec2.Code)
	}
}
