package mcp

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	// ScopeRead grants read-only access to LMS MCP tools.
	ScopeRead = "mcp:read"
	// ScopeSync grants permission to invoke trigger_sync in addition to read tools.
	ScopeSync = "mcp:sync"

	defaultAccessTokenTTL  = 1 * time.Hour
	defaultRefreshTokenTTL = 30 * 24 * time.Hour
	defaultAuthCodeTTL     = 5 * time.Minute
	defaultCSRFTokenTTL    = 15 * time.Minute
	defaultMaxClients      = 100
	maxCSRFTokens          = 1000
	maxAuthCodes           = 1000
	maxRefreshTokens       = 2000
	maxOAuthBodyBytes      = 64 * 1024
)

// SupportedScopes lists all OAuth scopes recognized by the MCP authorization server.
var SupportedScopes = []string{ScopeRead, ScopeSync}

// OAuthConfig configures the built-in OAuth 2.1 + PKCE (S256) authorization server.
type OAuthConfig struct {
	// BaseURL is the canonical public base URL of this server (e.g. "https://mcp.example.com").
	BaseURL string
	// SigningSecret is the HMAC-SHA256 key used to sign and verify JWT access tokens.
	SigningSecret string
	// ApprovalSecret is the owner secret required on POST /oauth/authorize to approve grants.
	ApprovalSecret string
	// AccessTokenTTL is the lifetime of issued JWT access tokens (default 1h).
	AccessTokenTTL time.Duration
	// RefreshTokenTTL is the lifetime of issued refresh tokens (default 30d).
	RefreshTokenTTL time.Duration
	// AuthCodeTTL is the lifetime of single-use authorization codes (default 5m).
	AuthCodeTTL time.Duration
	// CSRFTokenTTL is the lifetime of consent-form CSRF tokens (default 15m).
	CSRFTokenTTL time.Duration
	// MaxClients bounds the number of dynamically registered OAuth clients (default 100).
	MaxClients int
	// Now optionally overrides time.Now for deterministic testing.
	Now func() time.Time
}

// TokenClaims represents the verified JWT claims attached to authenticated /mcp requests.
type TokenClaims struct {
	Issuer    string `json:"iss"`
	Subject   string `json:"sub"`
	Audience  string `json:"aud"`
	ClientID  string `json:"client_id"`
	Scope     string `json:"scope"`
	IssuedAt  int64  `json:"iat"`
	ExpiresAt int64  `json:"exp"`
	JWTID     string `json:"jti"`
}

// HasScope reports whether the token claims include the requested scope.
func (c TokenClaims) HasScope(scope string) bool {
	return slices.Contains(strings.Fields(c.Scope), scope)
}

type claimsContextKey struct{}

// ContextWithClaims attaches TokenClaims to ctx.
func ContextWithClaims(ctx context.Context, claims TokenClaims) context.Context {
	return context.WithValue(ctx, claimsContextKey{}, claims)
}

// ClaimsFromContext retrieves TokenClaims from ctx if present.
func ClaimsFromContext(ctx context.Context) (TokenClaims, bool) {
	claims, ok := ctx.Value(claimsContextKey{}).(TokenClaims)
	return claims, ok
}

type registeredClient struct {
	ClientID                string   `json:"client_id"`
	ClientIDIssuedAt        int64    `json:"client_id_issued_at"`
	ClientName              string   `json:"client_name,omitempty"`
	RedirectURIs            []string `json:"redirect_uris"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	Scope                   string   `json:"scope,omitempty"`
}

type authCodeRecord struct {
	Code          string
	ClientID      string
	RedirectURI   string
	CodeChallenge string
	Scope         string
	ExpiresAt     time.Time
	Used          bool
}

type refreshTokenRecord struct {
	Token     string
	ClientID  string
	Scope     string
	ExpiresAt time.Time
}

type csrfTokenRecord struct {
	ClientID    string
	RedirectURI string
	ExpiresAt   time.Time
}

// OAuthServer implements RFC 9728, RFC 8414, RFC 7591, OAuth 2.1 + PKCE (S256),
// and HS256 JWT Bearer authentication middleware.
type OAuthServer struct {
	baseURL         string
	resourceURL     string
	signingSecret   []byte
	approvalSecret  []byte
	accessTokenTTL  time.Duration
	refreshTokenTTL time.Duration
	authCodeTTL     time.Duration
	csrfTokenTTL    time.Duration
	maxClients      int
	now             func() time.Time

	mu            sync.Mutex
	clients       map[string]*registeredClient
	csrfTokens    map[string]csrfTokenRecord
	authCodes     map[string]*authCodeRecord
	refreshTokens map[string]*refreshTokenRecord
}

// NewOAuthServer validates cfg and constructs an OAuthServer.
func NewOAuthServer(cfg OAuthConfig) (*OAuthServer, error) {
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		return nil, errors.New("oauth base URL is required")
	}
	u, err := url.Parse(baseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("invalid oauth base URL %q", cfg.BaseURL)
	}
	if cfg.SigningSecret == "" {
		return nil, errors.New("oauth signing secret is required")
	}
	if cfg.ApprovalSecret == "" {
		return nil, errors.New("oauth approval secret is required")
	}

	accessTTL := cfg.AccessTokenTTL
	if accessTTL <= 0 {
		accessTTL = defaultAccessTokenTTL
	}
	refreshTTL := cfg.RefreshTokenTTL
	if refreshTTL <= 0 {
		refreshTTL = defaultRefreshTokenTTL
	}
	codeTTL := cfg.AuthCodeTTL
	if codeTTL <= 0 {
		codeTTL = defaultAuthCodeTTL
	}
	csrfTTL := cfg.CSRFTokenTTL
	if csrfTTL <= 0 {
		csrfTTL = defaultCSRFTokenTTL
	}
	maxClients := cfg.MaxClients
	if maxClients <= 0 {
		maxClients = defaultMaxClients
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	return &OAuthServer{
		baseURL:         baseURL,
		resourceURL:     baseURL + "/mcp",
		signingSecret:   []byte(cfg.SigningSecret),
		approvalSecret:  []byte(cfg.ApprovalSecret),
		accessTokenTTL:  accessTTL,
		refreshTokenTTL: refreshTTL,
		authCodeTTL:     codeTTL,
		csrfTokenTTL:    csrfTTL,
		maxClients:      maxClients,
		now:             nowFn,
		clients:         make(map[string]*registeredClient),
		csrfTokens:      make(map[string]csrfTokenRecord),
		authCodes:       make(map[string]*authCodeRecord),
		refreshTokens:   make(map[string]*refreshTokenRecord),
	}, nil
}

// ResourceMetadataURL returns the RFC 9728 Protected Resource Metadata endpoint URL.
func (o *OAuthServer) ResourceMetadataURL() string {
	return o.baseURL + "/.well-known/oauth-protected-resource"
}

// HandleProtectedResourceMetadata serves RFC 9728 metadata at
// /.well-known/oauth-protected-resource and /.well-known/oauth-protected-resource/mcp.
func (o *OAuthServer) HandleProtectedResourceMetadata(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"resource":                 o.resourceURL,
		"authorization_servers":    []string{o.baseURL},
		"scopes_supported":         SupportedScopes,
		"bearer_methods_supported": []string{"header"},
	})
}

// HandleAuthorizationServerMetadata serves RFC 8414 metadata at
// /.well-known/oauth-authorization-server.
func (o *OAuthServer) HandleAuthorizationServerMetadata(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                o.baseURL,
		"authorization_endpoint":                o.baseURL + "/oauth/authorize",
		"token_endpoint":                        o.baseURL + "/oauth/token",
		"registration_endpoint":                 o.baseURL + "/oauth/register",
		"response_types_supported":              []string{"code"},
		"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":      []string{"S256"},
		"token_endpoint_auth_methods_supported": []string{"none"},
		"scopes_supported":                      SupportedScopes,
	})
}

type registerClientRequest struct {
	ClientName              string   `json:"client_name"`
	RedirectURIs            []string `json:"redirect_uris"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	Scope                   string   `json:"scope"`
}

// HandleRegister implements RFC 7591 Dynamic Client Registration for public PKCE clients.
func (o *OAuthServer) HandleRegister(w http.ResponseWriter, r *http.Request) {
	var req registerClientRequest
	dec := json.NewDecoder(io.LimitReader(r.Body, maxOAuthBodyBytes))
	if err := dec.Decode(&req); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "invalid JSON request body")
		return
	}

	if len(req.RedirectURIs) == 0 {
		writeOAuthError(w, http.StatusBadRequest, "invalid_redirect_uri", "at least one redirect_uri is required")
		return
	}
	for _, rawURI := range req.RedirectURIs {
		if err := validateRedirectURI(rawURI); err != nil {
			writeOAuthError(w, http.StatusBadRequest, "invalid_redirect_uri", err.Error())
			return
		}
	}

	authMethod := req.TokenEndpointAuthMethod
	if authMethod == "" {
		authMethod = "none"
	}
	if authMethod != "none" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "only public PKCE clients (token_endpoint_auth_method=none) are supported")
		return
	}

	grantTypes := req.GrantTypes
	if len(grantTypes) == 0 {
		grantTypes = []string{"authorization_code", "refresh_token"}
	}
	for _, gt := range grantTypes {
		if gt != "authorization_code" && gt != "refresh_token" {
			writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", fmt.Sprintf("unsupported grant_type %q", gt))
			return
		}
	}

	responseTypes := req.ResponseTypes
	if len(responseTypes) == 0 {
		responseTypes = []string{"code"}
	}
	for _, rt := range responseTypes {
		if rt != "code" {
			writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", fmt.Sprintf("unsupported response_type %q", rt))
			return
		}
	}

	scope, err := normalizeAndValidateScope(req.Scope, false)
	if err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", err.Error())
		return
	}

	clientID, err := randomPrefixedToken("mcp_client_", 16)
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to generate client_id")
		return
	}

	client := &registeredClient{
		ClientID:                clientID,
		ClientIDIssuedAt:        o.now().Unix(),
		ClientName:              strings.TrimSpace(req.ClientName),
		RedirectURIs:            slices.Clone(req.RedirectURIs),
		GrantTypes:              slices.Clone(grantTypes),
		ResponseTypes:           slices.Clone(responseTypes),
		TokenEndpointAuthMethod: "none",
		Scope:                   scope,
	}

	o.mu.Lock()
	if len(o.clients) >= o.maxClients {
		o.mu.Unlock()
		writeOAuthError(w, http.StatusTooManyRequests, "temporarily_unavailable", "maximum number of registered OAuth clients reached")
		return
	}
	o.clients[clientID] = client
	o.mu.Unlock()

	writeJSON(w, http.StatusCreated, client)
}

var consentFormTmpl = template.Must(template.New("consent").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Authorize MCP Access</title>
<style>
  body { font-family: system-ui, -apple-system, sans-serif; max-width: 480px; margin: 48px auto; padding: 0 16px; color: #111; }
  .card { border: 1px solid #d0d7de; border-radius: 8px; padding: 24px; }
  h1 { font-size: 1.25rem; margin-top: 0; }
  .meta { background: #f6f8fa; padding: 12px; border-radius: 6px; font-size: 0.9rem; margin: 16px 0; word-break: break-all; }
  label { display: block; font-weight: 600; margin-bottom: 6px; }
  input[type=password] { width: 100%; box-sizing: border-box; padding: 8px 10px; margin-bottom: 16px; border: 1px solid #d0d7de; border-radius: 6px; }
  .actions { display: flex; gap: 10px; }
  button { padding: 8px 16px; border-radius: 6px; border: 1px solid transparent; cursor: pointer; font-weight: 600; }
  button[value=approve] { background: #1f883d; color: #fff; }
  button[value=deny] { background: #f6f8fa; color: #24292f; border-color: #d0d7de; }
</style>
</head>
<body>
<div class="card">
  <h1>Authorize MCP Client</h1>
  <div class="meta">
    <div><strong>Client:</strong> {{.ClientName}} ({{.ClientID}})</div>
    <div><strong>Scopes:</strong> {{.Scope}}</div>
    <div><strong>Redirect URI:</strong> {{.RedirectURI}}</div>
  </div>
  <form method="POST" action="/oauth/authorize">
    <input type="hidden" name="csrf_token" value="{{.CSRFToken}}">
    <input type="hidden" name="client_id" value="{{.ClientID}}">
    <input type="hidden" name="redirect_uri" value="{{.RedirectURI}}">
    <input type="hidden" name="response_type" value="code">
    <input type="hidden" name="code_challenge" value="{{.CodeChallenge}}">
    <input type="hidden" name="code_challenge_method" value="S256">
    <input type="hidden" name="scope" value="{{.Scope}}">
    <input type="hidden" name="state" value="{{.State}}">
    <label for="approval_secret">Owner Approval Secret</label>
    <input id="approval_secret" name="approval_secret" type="password" autocomplete="off" required>
    <div class="actions">
      <button type="submit" name="action" value="approve">Approve</button>
      <button type="submit" name="action" value="deny" formnovalidate>Deny</button>
    </div>
  </form>
</div>
</body>
</html>
`))

type authorizeParams struct {
	ClientID            string
	RedirectURI         string
	ResponseType        string
	CodeChallenge       string
	CodeChallengeMethod string
	Scope               string
	State               string
	Resource            string
}

// HandleAuthorizeGet validates OAuth 2.1 + PKCE (S256) query parameters and
// renders the owner consent form with a single-use CSRF token.
func (o *OAuthServer) HandleAuthorizeGet(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	params := authorizeParams{
		ClientID:            strings.TrimSpace(q.Get("client_id")),
		RedirectURI:         strings.TrimSpace(q.Get("redirect_uri")),
		ResponseType:        strings.TrimSpace(q.Get("response_type")),
		CodeChallenge:       strings.TrimSpace(q.Get("code_challenge")),
		CodeChallengeMethod: strings.TrimSpace(q.Get("code_challenge_method")),
		Scope:               strings.TrimSpace(q.Get("scope")),
		State:               q.Get("state"),
		Resource:            strings.TrimSpace(q.Get("resource")),
	}

	client, errCode, errDesc := o.validateAuthorizeParams(params)
	if errCode != "" {
		writeOAuthError(w, http.StatusBadRequest, errCode, errDesc)
		return
	}

	scope, _ := normalizeAndValidateScope(params.Scope, true)

	csrfToken, err := randomPrefixedToken("csrf_", 24)
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to generate CSRF token")
		return
	}

	now := o.now()
	o.mu.Lock()
	o.pruneExpiredLocked(now)
	if len(o.csrfTokens) >= maxCSRFTokens {
		o.mu.Unlock()
		writeOAuthError(w, http.StatusTooManyRequests, "temporarily_unavailable", "too many pending authorization requests")
		return
	}
	o.csrfTokens[csrfToken] = csrfTokenRecord{
		ClientID:    client.ClientID,
		RedirectURI: params.RedirectURI,
		ExpiresAt:   now.Add(o.csrfTokenTTL),
	}
	o.mu.Unlock()

	clientName := client.ClientName
	if clientName == "" {
		clientName = "Unnamed MCP Client"
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'")
	w.WriteHeader(http.StatusOK)
	_ = consentFormTmpl.Execute(w, map[string]string{
		"ClientName":    clientName,
		"ClientID":      client.ClientID,
		"RedirectURI":   params.RedirectURI,
		"CodeChallenge": params.CodeChallenge,
		"Scope":         scope,
		"State":         params.State,
		"CSRFToken":     csrfToken,
	})
}

// HandleAuthorizePost verifies the CSRF token and owner approval secret, issues
// a short-lived single-use authorization code, and redirects to redirect_uri.
func (o *OAuthServer) HandleAuthorizePost(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxOAuthBodyBytes)
	if err := r.ParseForm(); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "invalid form body")
		return
	}

	params := authorizeParams{
		ClientID:            strings.TrimSpace(r.PostFormValue("client_id")),
		RedirectURI:         strings.TrimSpace(r.PostFormValue("redirect_uri")),
		ResponseType:        strings.TrimSpace(r.PostFormValue("response_type")),
		CodeChallenge:       strings.TrimSpace(r.PostFormValue("code_challenge")),
		CodeChallengeMethod: strings.TrimSpace(r.PostFormValue("code_challenge_method")),
		Scope:               strings.TrimSpace(r.PostFormValue("scope")),
		State:               r.PostFormValue("state"),
		Resource:            strings.TrimSpace(r.PostFormValue("resource")),
	}

	client, errCode, errDesc := o.validateAuthorizeParams(params)
	if errCode != "" {
		writeOAuthError(w, http.StatusBadRequest, errCode, errDesc)
		return
	}

	csrfToken := strings.TrimSpace(r.PostFormValue("csrf_token"))
	if !o.consumeCSRFToken(csrfToken, client.ClientID, params.RedirectURI) {
		writeOAuthError(w, http.StatusForbidden, "invalid_request", "missing, expired, or invalid CSRF token")
		return
	}

	if strings.EqualFold(strings.TrimSpace(r.PostFormValue("action")), "deny") {
		redirectWithParams(w, r, params.RedirectURI, map[string]string{
			"error":             "access_denied",
			"error_description": "the resource owner denied the request",
			"state":             params.State,
		})
		return
	}

	providedSecret := r.PostFormValue("approval_secret")
	if subtle.ConstantTimeCompare([]byte(providedSecret), o.approvalSecret) != 1 {
		writeOAuthError(w, http.StatusForbidden, "access_denied", "invalid approval secret")
		return
	}

	scope, _ := normalizeAndValidateScope(params.Scope, true)
	code, err := randomPrefixedToken("mcp_code_", 24)
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to generate authorization code")
		return
	}

	now := o.now()
	o.mu.Lock()
	o.pruneExpiredLocked(now)
	if len(o.authCodes) >= maxAuthCodes {
		o.mu.Unlock()
		writeOAuthError(w, http.StatusTooManyRequests, "temporarily_unavailable", "too many pending authorization codes")
		return
	}
	o.authCodes[code] = &authCodeRecord{
		Code:          code,
		ClientID:      client.ClientID,
		RedirectURI:   params.RedirectURI,
		CodeChallenge: params.CodeChallenge,
		Scope:         scope,
		ExpiresAt:     now.Add(o.authCodeTTL),
	}
	o.mu.Unlock()

	redirectWithParams(w, r, params.RedirectURI, map[string]string{
		"code":  code,
		"state": params.State,
	})
}

func (o *OAuthServer) validateAuthorizeParams(p authorizeParams) (*registeredClient, string, string) {
	if p.ClientID == "" {
		return nil, "invalid_request", "client_id is required"
	}

	o.mu.Lock()
	client, ok := o.clients[p.ClientID]
	o.mu.Unlock()
	if !ok {
		return nil, "invalid_client", "unknown client_id"
	}

	if p.RedirectURI == "" || !slices.Contains(client.RedirectURIs, p.RedirectURI) {
		return nil, "invalid_redirect_uri", "redirect_uri does not match any registered redirect_uri for this client"
	}

	if p.ResponseType != "code" {
		return nil, "unsupported_response_type", "response_type must be code"
	}

	if p.CodeChallenge == "" {
		return nil, "invalid_request", "code_challenge is required"
	}

	if p.CodeChallengeMethod != "S256" {
		return nil, "invalid_request", "code_challenge_method must be S256"
	}

	if _, err := normalizeAndValidateScope(p.Scope, true); err != nil {
		return nil, "invalid_scope", err.Error()
	}

	if p.Resource != "" {
		res := strings.TrimRight(p.Resource, "/")
		if res != o.resourceURL && res != o.baseURL {
			return nil, "invalid_target", "requested resource does not match this server"
		}
	}

	return client, "", ""
}

func (o *OAuthServer) consumeCSRFToken(token, clientID, redirectURI string) bool {
	if token == "" {
		return false
	}
	now := o.now()
	o.mu.Lock()
	defer o.mu.Unlock()

	rec, ok := o.csrfTokens[token]
	if !ok {
		return false
	}
	delete(o.csrfTokens, token)
	if now.After(rec.ExpiresAt) {
		return false
	}
	return rec.ClientID == clientID && rec.RedirectURI == redirectURI
}

// HandleToken implements POST /oauth/token for grant_type=authorization_code
// (with PKCE S256 verification) and grant_type=refresh_token (with rotation).
func (o *OAuthServer) HandleToken(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")

	params, err := parseTokenParams(r)
	if err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}

	switch params["grant_type"] {
	case "authorization_code":
		o.handleAuthCodeGrant(w, params)
	case "refresh_token":
		o.handleRefreshTokenGrant(w, params)
	default:
		writeOAuthError(w, http.StatusBadRequest, "unsupported_grant_type", "grant_type must be authorization_code or refresh_token")
	}
}

func (o *OAuthServer) handleAuthCodeGrant(w http.ResponseWriter, params map[string]string) {
	code := strings.TrimSpace(params["code"])
	clientID := strings.TrimSpace(params["client_id"])
	redirectURI := strings.TrimSpace(params["redirect_uri"])
	codeVerifier := strings.TrimSpace(params["code_verifier"])

	if code == "" || clientID == "" || redirectURI == "" || codeVerifier == "" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "code, client_id, redirect_uri, and code_verifier are required")
		return
	}

	now := o.now()
	o.mu.Lock()
	rec, ok := o.authCodes[code]
	if !ok {
		o.mu.Unlock()
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "invalid or unknown authorization code")
		return
	}
	if rec.Used {
		delete(o.authCodes, code)
		o.mu.Unlock()
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "authorization code has already been used")
		return
	}
	// Mark single-use immediately to prevent replay or brute-force attempts.
	rec.Used = true
	o.mu.Unlock()

	if now.After(rec.ExpiresAt) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "authorization code has expired")
		return
	}
	if rec.ClientID != clientID || rec.RedirectURI != redirectURI {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "client_id or redirect_uri mismatch")
		return
	}

	if !verifyPKCES256(codeVerifier, rec.CodeChallenge) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "PKCE code_verifier verification failed")
		return
	}

	o.issueTokenPair(w, rec.ClientID, rec.Scope)
}

func (o *OAuthServer) handleRefreshTokenGrant(w http.ResponseWriter, params map[string]string) {
	refreshToken := strings.TrimSpace(params["refresh_token"])
	clientID := strings.TrimSpace(params["client_id"])
	requestedScope := strings.TrimSpace(params["scope"])

	if refreshToken == "" || clientID == "" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "refresh_token and client_id are required")
		return
	}

	now := o.now()
	o.mu.Lock()
	rec, ok := o.refreshTokens[refreshToken]
	if !ok {
		o.mu.Unlock()
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "invalid or already rotated refresh_token")
		return
	}
	if rec.ClientID != clientID {
		o.mu.Unlock()
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "client_id mismatch")
		return
	}
	// Rotate immediately by removing the old refresh token.
	delete(o.refreshTokens, refreshToken)
	o.mu.Unlock()

	if now.After(rec.ExpiresAt) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "refresh_token has expired")
		return
	}

	scope := rec.Scope
	if requestedScope != "" {
		norm, err := normalizeAndValidateScope(requestedScope, false)
		if err != nil {
			writeOAuthError(w, http.StatusBadRequest, "invalid_scope", err.Error())
			return
		}
		if !isScopeSubset(norm, rec.Scope) {
			writeOAuthError(w, http.StatusBadRequest, "invalid_scope", "requested scope exceeds original grant")
			return
		}
		scope = norm
	}

	o.issueTokenPair(w, rec.ClientID, scope)
}

func (o *OAuthServer) issueTokenPair(w http.ResponseWriter, clientID, scope string) {
	accessToken, err := o.SignAccessToken(clientID, scope)
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to sign access token")
		return
	}

	newRefresh, err := randomPrefixedToken("mcp_rt_", 32)
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to generate refresh token")
		return
	}

	now := o.now()
	o.mu.Lock()
	o.pruneExpiredLocked(now)
	if len(o.refreshTokens) >= maxRefreshTokens {
		o.evictOldestRefreshTokenLocked()
	}
	o.refreshTokens[newRefresh] = &refreshTokenRecord{
		Token:     newRefresh,
		ClientID:  clientID,
		Scope:     scope,
		ExpiresAt: now.Add(o.refreshTokenTTL),
	}
	o.mu.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"access_token":  accessToken,
		"token_type":    "Bearer",
		"expires_in":    int(o.accessTokenTTL.Seconds()),
		"refresh_token": newRefresh,
		"scope":         scope,
	})
}

// SignAccessToken mints an HMAC-SHA256 signed JWT for the given client and scope.
func (o *OAuthServer) SignAccessToken(clientID, scope string) (string, error) {
	jti, err := randomHex(16)
	if err != nil {
		return "", err
	}
	now := o.now()
	claims := TokenClaims{
		Issuer:    o.baseURL,
		Subject:   "owner",
		Audience:  o.resourceURL,
		ClientID:  clientID,
		Scope:     scope,
		IssuedAt:  now.Unix(),
		ExpiresAt: now.Add(o.accessTokenTTL).Unix(),
		JWTID:     jti,
	}

	headerBytes, err := json.Marshal(map[string]string{
		"alg": "HS256",
		"typ": "JWT",
	})
	if err != nil {
		return "", err
	}
	payloadBytes, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}

	signingInput := base64.RawURLEncoding.EncodeToString(headerBytes) + "." +
		base64.RawURLEncoding.EncodeToString(payloadBytes)

	mac := hmac.New(sha256.New, o.signingSecret)
	mac.Write([]byte(signingInput))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))

	return signingInput + "." + sig, nil
}

// VerifyAccessToken validates an HMAC-SHA256 JWT's signature, expiry, issuer,
// audience, and scope.
func (o *OAuthServer) VerifyAccessToken(tokenStr string) (TokenClaims, error) {
	parts := strings.Split(tokenStr, ".")
	if len(parts) != 3 {
		return TokenClaims{}, errors.New("malformed JWT")
	}

	headerBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return TokenClaims{}, errors.New("invalid JWT header encoding")
	}
	var header struct {
		Alg string `json:"alg"`
		Typ string `json:"typ"`
	}
	if err := json.Unmarshal(headerBytes, &header); err != nil || header.Alg != "HS256" {
		return TokenClaims{}, errors.New("unsupported JWT algorithm")
	}

	signingInput := parts[0] + "." + parts[1]
	mac := hmac.New(sha256.New, o.signingSecret)
	mac.Write([]byte(signingInput))
	expectedSig := mac.Sum(nil)

	gotSig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || !hmac.Equal(gotSig, expectedSig) {
		return TokenClaims{}, errors.New("invalid JWT signature")
	}

	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return TokenClaims{}, errors.New("invalid JWT payload encoding")
	}
	var claims TokenClaims
	if err := json.Unmarshal(payloadBytes, &claims); err != nil {
		return TokenClaims{}, errors.New("invalid JWT claims")
	}

	nowUnix := o.now().Unix()
	if claims.ExpiresAt <= nowUnix {
		return TokenClaims{}, errors.New("token expired")
	}
	if claims.Issuer != o.baseURL {
		return TokenClaims{}, errors.New("invalid token issuer")
	}
	if claims.Audience != o.resourceURL {
		return TokenClaims{}, errors.New("invalid token audience")
	}
	if claims.ClientID == "" {
		return TokenClaims{}, errors.New("missing client_id claim")
	}
	if _, err := normalizeAndValidateScope(claims.Scope, false); err != nil || strings.TrimSpace(claims.Scope) == "" {
		return TokenClaims{}, errors.New("invalid or empty token scope")
	}

	return claims, nil
}

func (o *OAuthServer) verifyAuthHeader(authHeader string) (TokenClaims, error) {
	trimmed := strings.TrimSpace(authHeader)
	if len(trimmed) < 7 || !strings.EqualFold(trimmed[:7], "Bearer ") {
		return TokenClaims{}, errors.New("Authorization header must use Bearer scheme")
	}
	rawToken := strings.TrimSpace(trimmed[7:])
	if rawToken == "" {
		return TokenClaims{}, errors.New("empty Bearer token")
	}
	return o.VerifyAccessToken(rawToken)
}

// RequireBearerAuth returns middleware that enforces valid Bearer JWT tokens
// on /mcp, responding with 401 + RFC 9728 WWW-Authenticate on failure.
func (o *OAuthServer) RequireBearerAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader := strings.TrimSpace(r.Header.Get("Authorization"))
		if authHeader == "" {
			o.writeUnauthorized(w, "", "missing Authorization Bearer token")
			return
		}
		claims, err := o.verifyAuthHeader(authHeader)
		if err != nil {
			o.writeUnauthorized(w, "invalid_token", err.Error())
			return
		}

		next.ServeHTTP(w, r.WithContext(ContextWithClaims(r.Context(), claims)))
	})
}

func (o *OAuthServer) writeUnauthorized(w http.ResponseWriter, errCode, errDesc string) {
	headerVal := fmt.Sprintf(`Bearer resource_metadata="%s"`, o.ResourceMetadataURL())
	if errCode != "" {
		headerVal = fmt.Sprintf(`Bearer resource_metadata="%s", error="%s"`, o.ResourceMetadataURL(), errCode)
	}
	w.Header().Set("WWW-Authenticate", headerVal)
	writeOAuthError(w, http.StatusUnauthorized, "unauthorized", errDesc)
}

func (o *OAuthServer) pruneExpiredLocked(now time.Time) {
	for k, v := range o.csrfTokens {
		if now.After(v.ExpiresAt) {
			delete(o.csrfTokens, k)
		}
	}
	for k, v := range o.authCodes {
		if v.Used || now.After(v.ExpiresAt) {
			delete(o.authCodes, k)
		}
	}
	for k, v := range o.refreshTokens {
		if now.After(v.ExpiresAt) {
			delete(o.refreshTokens, k)
		}
	}
}

func (o *OAuthServer) evictOldestRefreshTokenLocked() {
	var oldestKey string
	var oldestExp time.Time
	first := true
	for k, v := range o.refreshTokens {
		if first || v.ExpiresAt.Before(oldestExp) {
			oldestKey = k
			oldestExp = v.ExpiresAt
			first = false
		}
	}
	if !first {
		delete(o.refreshTokens, oldestKey)
	}
}

func validateRedirectURI(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || !u.IsAbs() {
		return fmt.Errorf("invalid redirect_uri %q", raw)
	}
	if u.Fragment != "" {
		return fmt.Errorf("redirect_uri %q must not contain a fragment", raw)
	}
	host := strings.ToLower(u.Hostname())
	switch strings.ToLower(u.Scheme) {
	case "https":
		if host == "" {
			return fmt.Errorf("redirect_uri %q must include a host", raw)
		}
		return nil
	case "http":
		if host == "localhost" || host == "127.0.0.1" || host == "::1" {
			return nil
		}
		return fmt.Errorf("http redirect_uri %q is only allowed for localhost or 127.0.0.1", raw)
	default:
		return fmt.Errorf("redirect_uri %q must use https or loopback http", raw)
	}
}

func normalizeAndValidateScope(raw string, defaultRead bool) (string, error) {
	fields := strings.Fields(raw)
	if len(fields) == 0 {
		if defaultRead {
			return ScopeRead, nil
		}
		return "", nil
	}
	seen := make(map[string]struct{}, len(fields))
	out := make([]string, 0, len(fields))
	for _, s := range fields {
		if !slices.Contains(SupportedScopes, s) {
			return "", fmt.Errorf("unsupported scope %q", s)
		}
		if _, dup := seen[s]; !dup {
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}
	return strings.Join(out, " "), nil
}

func isScopeSubset(requested, granted string) bool {
	grantedSet := strings.Fields(granted)
	for _, s := range strings.Fields(requested) {
		if !slices.Contains(grantedSet, s) {
			return false
		}
	}
	return true
}

func verifyPKCES256(verifier, challenge string) bool {
	if verifier == "" || challenge == "" {
		return false
	}
	sum := sha256.Sum256([]byte(verifier))
	computed := base64.RawURLEncoding.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(computed), []byte(challenge)) == 1
}

func parseTokenParams(r *http.Request) (map[string]string, error) {
	ct := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
	if strings.HasPrefix(ct, "application/json") {
		var raw map[string]any
		if err := json.NewDecoder(io.LimitReader(r.Body, maxOAuthBodyBytes)).Decode(&raw); err != nil {
			return nil, errors.New("invalid JSON token request")
		}
		out := make(map[string]string, len(raw))
		for k, v := range raw {
			if s, ok := v.(string); ok {
				out[k] = s
			}
		}
		return out, nil
	}

	r.Body = http.MaxBytesReader(nil, r.Body, maxOAuthBodyBytes)
	if err := r.ParseForm(); err != nil {
		return nil, errors.New("invalid form-encoded token request")
	}
	out := make(map[string]string, len(r.PostForm))
	for k, vals := range r.PostForm {
		if len(vals) > 0 {
			out[k] = vals[0]
		}
	}
	return out, nil
}

func redirectWithParams(w http.ResponseWriter, r *http.Request, redirectURI string, params map[string]string) {
	u, err := url.Parse(redirectURI)
	if err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_redirect_uri", "invalid redirect_uri")
		return
	}
	q := u.Query()
	for k, v := range params {
		if v != "" {
			q.Set(k, v)
		}
	}
	u.RawQuery = q.Encode()
	http.Redirect(w, r, u.String(), http.StatusFound)
}

func randomHex(nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func randomPrefixedToken(prefix string, nBytes int) (string, error) {
	h, err := randomHex(nBytes)
	if err != nil {
		return "", err
	}
	return prefix + h, nil
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeOAuthError(w http.ResponseWriter, status int, code, description string) {
	writeJSON(w, status, map[string]string{
		"error":             code,
		"error_description": description,
	})
}
