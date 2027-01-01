package mcp

import (
	"encoding/json"
	"math"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultRateLimitRPM    = 60
	defaultStaleBucketTTL  = 10 * time.Minute
	defaultCleanupInterval = 2 * time.Minute
	defaultMaxBuckets      = 10000
)

// RateLimiterConfig configures the token-bucket rate limiter.
type RateLimiterConfig struct {
	// RPM is the sustained requests-per-minute allowed per key. Defaults to 60.
	RPM int
	// Burst is the maximum token bucket capacity. Defaults to RPM when <= 0.
	Burst int
	// StaleAfter is how long an idle bucket is retained before cleanup. Defaults to 10m.
	StaleAfter time.Duration
	// CleanupInterval is the minimum interval between stale-entry sweeps. Defaults to 2m.
	CleanupInterval time.Duration
	// MaxEntries bounds the in-memory bucket map size. Defaults to 10000.
	MaxEntries int
	// TrustProxyHeaders controls whether CF-Connecting-IP / X-Forwarded-For / X-Real-IP
	// are inspected for client IP. When false, all proxy headers are ignored.
	TrustProxyHeaders bool
	// Now optionally overrides time.Now for deterministic testing.
	Now func() time.Time
}

type tokenBucket struct {
	tokens   float64
	lastSeen time.Time
}

// RateLimiter implements a bounded, thread-safe per-client / per-IP token-bucket
// rate limiter with periodic stale-entry cleanup.
type RateLimiter struct {
	ratePerSec        float64
	burst             float64
	staleAfter        time.Duration
	cleanupInterval   time.Duration
	maxEntries        int
	trustProxyHeaders bool
	now               func() time.Time

	mu          sync.Mutex
	buckets     map[string]*tokenBucket
	lastCleanup time.Time
}

// NewRateLimiter constructs a RateLimiter with safe defaults.
func NewRateLimiter(cfg RateLimiterConfig) *RateLimiter {
	rpm := cfg.RPM
	if rpm <= 0 {
		rpm = defaultRateLimitRPM
	}
	burst := cfg.Burst
	if burst <= 0 {
		burst = rpm
	}
	staleAfter := cfg.StaleAfter
	if staleAfter <= 0 {
		staleAfter = defaultStaleBucketTTL
	}
	cleanupInterval := cfg.CleanupInterval
	if cleanupInterval <= 0 {
		cleanupInterval = defaultCleanupInterval
	}
	maxEntries := cfg.MaxEntries
	if maxEntries <= 0 {
		maxEntries = defaultMaxBuckets
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	return &RateLimiter{
		ratePerSec:        float64(rpm) / 60.0,
		burst:             float64(burst),
		staleAfter:        staleAfter,
		cleanupInterval:   cleanupInterval,
		maxEntries:        maxEntries,
		trustProxyHeaders: cfg.TrustProxyHeaders,
		now:               nowFn,
		buckets:           make(map[string]*tokenBucket),
		lastCleanup:       nowFn(),
	}
}

// Allow checks whether key may consume one token now. When denied, retryAfter
// indicates how long the caller should wait before retrying.
func (rl *RateLimiter) Allow(key string) (allowed bool, retryAfter time.Duration) {
	now := rl.now()

	rl.mu.Lock()
	defer rl.mu.Unlock()

	if now.Sub(rl.lastCleanup) >= rl.cleanupInterval {
		rl.cleanupLocked(now)
	}

	b, ok := rl.buckets[key]
	if !ok {
		if len(rl.buckets) >= rl.maxEntries {
			rl.cleanupLocked(now)
			if len(rl.buckets) >= rl.maxEntries {
				rl.evictOldestLocked()
			}
		}
		b = &tokenBucket{
			tokens:   rl.burst,
			lastSeen: now,
		}
		rl.buckets[key] = b
	} else {
		elapsed := now.Sub(b.lastSeen).Seconds()
		if elapsed > 0 {
			b.tokens = math.Min(rl.burst, b.tokens+elapsed*rl.ratePerSec)
		}
		b.lastSeen = now
	}

	if b.tokens >= 1.0 {
		b.tokens -= 1.0
		return true, 0
	}

	needed := 1.0 - b.tokens
	waitSec := needed / rl.ratePerSec
	if waitSec < 1.0 {
		waitSec = 1.0
	}
	return false, time.Duration(math.Ceil(waitSec)) * time.Second
}

// Cleanup removes stale buckets older than StaleAfter.
func (rl *RateLimiter) Cleanup() int {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	return rl.cleanupLocked(rl.now())
}

// Len returns the current number of tracked rate-limit buckets.
func (rl *RateLimiter) Len() int {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	return len(rl.buckets)
}

func (rl *RateLimiter) cleanupLocked(now time.Time) int {
	removed := 0
	for k, b := range rl.buckets {
		if now.Sub(b.lastSeen) >= rl.staleAfter {
			delete(rl.buckets, k)
			removed++
		}
	}
	rl.lastCleanup = now
	return removed
}

func (rl *RateLimiter) evictOldestLocked() {
	var oldestKey string
	var oldestTime time.Time
	first := true
	for k, b := range rl.buckets {
		if first || b.lastSeen.Before(oldestTime) {
			oldestKey = k
			oldestTime = b.lastSeen
			first = false
		}
	}
	if !first {
		delete(rl.buckets, oldestKey)
	}
}

// Middleware wraps an http.Handler with per-client / per-IP rate limiting.
// When authenticated TokenClaims exist in the request context, limiting is keyed
// by client_id; otherwise it is keyed by client IP address.
func (rl *RateLimiter) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := rl.keyForRequest(r)
		allowed, retryAfter := rl.Allow(key)
		if !allowed {
			secs := int(math.Ceil(retryAfter.Seconds()))
			if secs < 1 {
				secs = 1
			}
			w.Header().Set("Retry-After", strconv.Itoa(secs))
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error":             "too_many_requests",
				"error_description": "rate limit exceeded; retry later",
				"retry_after":       secs,
			})
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (rl *RateLimiter) keyForRequest(r *http.Request) string {
	if claims, ok := ClaimsFromContext(r.Context()); ok && claims.ClientID != "" {
		return "client:" + claims.ClientID
	}
	return "ip:" + extractClientIP(r, rl.trustProxyHeaders)
}

func extractClientIP(r *http.Request, trustProxy bool) string {
	if trustProxy {
		if ip, ok := parseValidIP(r.Header.Get("CF-Connecting-IP")); ok {
			return ip
		}
		if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
			for _, part := range strings.Split(xff, ",") {
				if ip, ok := parseValidIP(part); ok {
					return ip
				}
			}
		}
		if ip, ok := parseValidIP(r.Header.Get("X-Real-IP")); ok {
			return ip
		}
	}
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err == nil && host != "" {
		return host
	}
	if r.RemoteAddr != "" {
		return r.RemoteAddr
	}
	return "unknown"
}

func parseValidIP(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", false
	}
	addr, err := netip.ParseAddr(raw)
	if err != nil {
		return "", false
	}
	return addr.String(), true
}
