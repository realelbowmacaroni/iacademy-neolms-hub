package mcp

import (
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"
)

const (
	defaultServerName    = "iacademy-neolms-hub"
	defaultServerVersion = "1.0.0"
)

// Config configures the public Streamable HTTP MCP Server, OAuth 2.1 + PKCE
// authorization server, and rate limiter.
type Config struct {
	OAuth             OAuthConfig
	RateLimitRPM      int
	RateLimitBurst    int
	TrustProxyHeaders bool
	Query             QueryBackend
	Sync              SyncBackend
	Scheduler         SchedulerBackend
	ServerName        string
	ServerVersion     string
	Logger            *slog.Logger
	Now               func() time.Time
}

// Server is the Layer 1 public HTTP handler serving OAuth 2.1 discovery/auth
// endpoints and the Bearer-authenticated Streamable HTTP /mcp endpoint.
type Server struct {
	oauth         *OAuthServer
	limiter       *RateLimiter
	query         QueryBackend
	sync          SyncBackend
	scheduler     SchedulerBackend
	serverName    string
	serverVersion string
	logger        *slog.Logger
	now           func() time.Time
	handler       http.Handler

	sessMu   sync.Mutex
	sessions map[string]*mcpSession
}

// NewServer constructs a fully wired MCP + OAuth 2.1 HTTP Server.
func NewServer(cfg Config) (*Server, error) {
	if cfg.Query == nil {
		return nil, errors.New("query backend is required")
	}

	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	oauthCfg := cfg.OAuth
	if oauthCfg.Now == nil {
		oauthCfg.Now = nowFn
	}
	oauthServer, err := NewOAuthServer(oauthCfg)
	if err != nil {
		return nil, err
	}

	limiter := NewRateLimiter(RateLimiterConfig{
		RPM:               cfg.RateLimitRPM,
		Burst:             cfg.RateLimitBurst,
		TrustProxyHeaders: cfg.TrustProxyHeaders,
		Now:               nowFn,
	})

	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	serverName := cfg.ServerName
	if serverName == "" {
		serverName = defaultServerName
	}
	serverVersion := cfg.ServerVersion
	if serverVersion == "" {
		serverVersion = defaultServerVersion
	}

	s := &Server{
		oauth:         oauthServer,
		limiter:       limiter,
		query:         cfg.Query,
		sync:          cfg.Sync,
		scheduler:     cfg.Scheduler,
		serverName:    serverName,
		serverVersion: serverVersion,
		logger:        logger,
		now:           nowFn,
		sessions:      make(map[string]*mcpSession),
	}

	mux := http.NewServeMux()

	// RFC 9728 & RFC 8414 discovery metadata endpoints.
	mux.HandleFunc("GET /.well-known/oauth-protected-resource", s.oauth.HandleProtectedResourceMetadata)
	mux.HandleFunc("GET /.well-known/oauth-protected-resource/mcp", s.oauth.HandleProtectedResourceMetadata)
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", s.oauth.HandleAuthorizationServerMetadata)

	// OAuth 2.1 + PKCE + Dynamic Client Registration endpoints (rate limited).
	mux.Handle("POST /oauth/register", s.limiter.Middleware(http.HandlerFunc(s.oauth.HandleRegister)))
	mux.Handle("GET /oauth/authorize", s.limiter.Middleware(http.HandlerFunc(s.oauth.HandleAuthorizeGet)))
	mux.Handle("POST /oauth/authorize", s.limiter.Middleware(http.HandlerFunc(s.oauth.HandleAuthorizePost)))
	mux.Handle("POST /oauth/token", s.limiter.Middleware(http.HandlerFunc(s.oauth.HandleToken)))

	// Streamable HTTP MCP endpoint:
	// Bearer auth runs first so valid requests are rate-limited per client_id;
	// unauthenticated requests are still rate-limited per IP by wrapping auth with limiter
	// or vice versa. Putting limiter outside auth prevents unauthenticated floods from
	// doing JWT verification, and putting a client-aware check inside or keying by IP
	// when unauthenticated protects both. Here we run BearerAuth -> RateLimiter on /mcp
	// for authenticated per-client limiting, plus an outer IP rate limiter on unauthenticated
	// failures? Better: wrap mcpHandler with RequireBearerAuth and wrap THAT with limiter?
	// Wait: if limiter runs BEFORE RequireBearerAuth, ClaimsFromContext is not yet set,
	// so it keys by IP. If RequireBearerAuth runs BEFORE limiter, valid clients are keyed
	// by client_id, and we still want unauthenticated /mcp floods rate-limited!
	// Let's handle that cleanly: if BearerAuth succeeds, limiter keys by client_id;
	// if BearerAuth fails, we still charge the IP bucket before returning 401!
	mcpPost := s.mcpProtected(http.HandlerFunc(s.HandleMCPPost))
	mcpGet := s.mcpProtected(http.HandlerFunc(s.HandleMCPGet))
	mcpDelete := s.mcpProtected(http.HandlerFunc(s.HandleMCPDelete))
	mux.Handle("POST /mcp", mcpPost)
	mux.Handle("GET /mcp", mcpGet)
	mux.Handle("DELETE /mcp", mcpDelete)

	s.handler = s.recoverMiddleware(mux)
	return s, nil
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.handler.ServeHTTP(w, r)
}

// OAuth returns the underlying OAuthServer (useful for token verification or tests).
func (s *Server) OAuth() *OAuthServer {
	return s.oauth
}

// RateLimiter returns the underlying RateLimiter.
func (s *Server) RateLimiter() *RateLimiter {
	return s.limiter
}

// mcpProtected enforces Bearer auth and applies per-client rate limiting for
// authenticated requests and per-IP rate limiting for unauthenticated or
// invalid-token requests.
func (s *Server) mcpProtected(next http.Handler) http.Handler {
	rateLimitedNext := s.limiter.Middleware(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader := r.Header.Get("Authorization")
		if len(authHeader) >= 7 && (authHeader[:7] == "Bearer " || authHeader[:7] == "bearer " || len(authHeader) > 7) {
			if claims, err := s.oauth.verifyAuthHeader(authHeader); err == nil {
				rateLimitedNext.ServeHTTP(w, r.WithContext(ContextWithClaims(r.Context(), claims)))
				return
			}
		}
		// Rate-limit unauthenticated / invalid-token requests by IP, then let
		// RequireBearerAuth produce the standard 401 + WWW-Authenticate response.
		s.limiter.Middleware(s.oauth.RequireBearerAuth(next)).ServeHTTP(w, r)
	})
}

func (s *Server) recoverMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				s.logger.Error("mcp http panic recovered", "panic", rec, "method", r.Method, "path", r.URL.Path)
				writeJSON(w, http.StatusInternalServerError, map[string]string{
					"error": "internal_server_error",
				})
			}
		}()
		next.ServeHTTP(w, r)
	})
}
