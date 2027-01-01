package mcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/model"
)

type stubQueryBackend struct {
	courses      []model.Course
	lessons      map[string][]model.Lesson
	sections     map[string][]model.LessonSection
	documents    map[string][]model.LessonDocument
	assessments  []model.Assessment
	searchRes    []SearchResult
	syncStatus   SyncStatus
	lastActive   bool
	lastSearchQ  string
	lastSearchL  int
	lastUpcoming int
}

func (q *stubQueryBackend) ListCourses(_ context.Context, activeOnly bool) ([]model.Course, error) {
	q.lastActive = activeOnly
	if !activeOnly {
		return q.courses, nil
	}
	var out []model.Course
	for _, c := range q.courses {
		if c.IsActive {
			out = append(out, c)
		}
	}
	return out, nil
}

func (q *stubQueryBackend) ListLessonsByCourse(_ context.Context, courseID string) ([]model.Lesson, error) {
	return q.lessons[courseID], nil
}

func (q *stubQueryBackend) ListSectionsByLesson(_ context.Context, lessonID string) ([]model.LessonSection, error) {
	return q.sections[lessonID], nil
}

func (q *stubQueryBackend) ListDocumentsBySection(_ context.Context, sectionID string) ([]model.LessonDocument, error) {
	return q.documents[sectionID], nil
}

func (q *stubQueryBackend) ListAssessmentsByCourse(_ context.Context, courseID string) ([]model.Assessment, error) {
	var out []model.Assessment
	for _, a := range q.assessments {
		if a.CourseID == courseID {
			out = append(out, a)
		}
	}
	return out, nil
}

func (q *stubQueryBackend) ListUpcomingAssessments(_ context.Context, limit int) ([]model.Assessment, error) {
	q.lastUpcoming = limit
	if limit > 0 && len(q.assessments) > limit {
		return q.assessments[:limit], nil
	}
	return q.assessments, nil
}

func (q *stubQueryBackend) GetAssessment(_ context.Context, assessmentID string) (*model.Assessment, error) {
	for i := range q.assessments {
		if q.assessments[i].ID == assessmentID {
			a := q.assessments[i]
			return &a, nil
		}
	}
	return nil, ErrNotFound
}

func (q *stubQueryBackend) Search(_ context.Context, query string, limit int) ([]SearchResult, error) {
	q.lastSearchQ = query
	q.lastSearchL = limit
	return q.searchRes, nil
}

func (q *stubQueryBackend) GetSyncStatus(_ context.Context) (SyncStatus, error) {
	return q.syncStatus, nil
}

func pkceChallengeS256(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

var csrfInputRE = regexp.MustCompile(`name="csrf_token"\s+value="([^"]+)"`)

func extractCSRFToken(t *testing.T, htmlBody string) string {
	t.Helper()
	m := csrfInputRE.FindStringSubmatch(htmlBody)
	if len(m) != 2 {
		t.Fatalf("failed to find csrf_token in consent HTML: %s", htmlBody)
	}
	return m[1]
}

func newTestServer(t *testing.T, cfgMod func(*Config)) (*Server, *time.Time) {
	t.Helper()
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	cfg := Config{
		OAuth: OAuthConfig{
			BaseURL:        "https://mcp.example.com",
			SigningSecret:  "super-secret-signing-key-32bytes!",
			ApprovalSecret: "owner-approval-secret",
			MaxClients:     5,
		},
		RateLimitRPM:   1000,
		RateLimitBurst: 1000,
		Query:          &stubQueryBackend{},
		Now:            func() time.Time { return now },
	}
	if cfgMod != nil {
		cfgMod(&cfg)
	}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	return srv, &now
}

func registerTestClient(t *testing.T, srv http.Handler, redirectURI string) string {
	t.Helper()
	body, _ := json.Marshal(map[string]any{
		"client_name":   "Test MCP Client",
		"redirect_uris": []string{redirectURI},
	})
	req := httptest.NewRequest(http.MethodPost, "/oauth/register", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /oauth/register status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		ClientID string `json:"client_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode register response: %v", err)
	}
	if resp.ClientID == "" {
		t.Fatal("expected non-empty client_id")
	}
	return resp.ClientID
}

func TestOAuthDiscoveryMetadata(t *testing.T) {
	srv, _ := newTestServer(t, nil)

	for _, path := range []string{
		"/.well-known/oauth-protected-resource",
		"/.well-known/oauth-protected-resource/mcp",
	} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d", path, rec.Code)
		}
		var doc struct {
			Resource               string   `json:"resource"`
			AuthorizationServers   []string `json:"authorization_servers"`
			ScopesSupported        []string `json:"scopes_supported"`
			BearerMethodsSupported []string `json:"bearer_methods_supported"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
		if doc.Resource != "https://mcp.example.com/mcp" {
			t.Errorf("%s resource = %q, want https://mcp.example.com/mcp", path, doc.Resource)
		}
		if len(doc.AuthorizationServers) != 1 || doc.AuthorizationServers[0] != "https://mcp.example.com" {
			t.Errorf("%s authorization_servers = %v", path, doc.AuthorizationServers)
		}
		if len(doc.ScopesSupported) != 2 || doc.ScopesSupported[0] != ScopeRead || doc.ScopesSupported[1] != ScopeSync {
			t.Errorf("%s scopes_supported = %v", path, doc.ScopesSupported)
		}
		if len(doc.BearerMethodsSupported) != 1 || doc.BearerMethodsSupported[0] != "header" {
			t.Errorf("%s bearer_methods_supported = %v", path, doc.BearerMethodsSupported)
		}
	}

	req := httptest.NewRequest(http.MethodGet, "/.well-known/oauth-authorization-server", nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /.well-known/oauth-authorization-server status = %d", rec.Code)
	}
	var asDoc map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &asDoc); err != nil {
		t.Fatalf("decode authorization server metadata: %v", err)
	}
	wantStrings := map[string]string{
		"issuer":                 "https://mcp.example.com",
		"authorization_endpoint": "https://mcp.example.com/oauth/authorize",
		"token_endpoint":         "https://mcp.example.com/oauth/token",
		"registration_endpoint":  "https://mcp.example.com/oauth/register",
	}
	for k, want := range wantStrings {
		if got, _ := asDoc[k].(string); got != want {
			t.Errorf("metadata[%q] = %q, want %q", k, got, want)
		}
	}
}

func TestOAuthDynamicClientRegistrationValidationAndCap(t *testing.T) {
	srv, _ := newTestServer(t, func(cfg *Config) {
		cfg.OAuth.MaxClients = 2
	})

	invalidCases := []struct {
		name string
		body map[string]any
	}{
		{"empty_redirect_uris", map[string]any{"redirect_uris": []string{}}},
		{"non_loopback_http", map[string]any{"redirect_uris": []string{"http://evil.example.com/cb"}}},
		{"fragment_in_uri", map[string]any{"redirect_uris": []string{"https://client.example.com/cb#frag"}}},
		{"javascript_scheme", map[string]any{"redirect_uris": []string{"javascript:alert(1)"}}},
		{"confidential_auth_method", map[string]any{
			"redirect_uris":              []string{"https://client.example.com/cb"},
			"token_endpoint_auth_method": "client_secret_basic",
		}},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			b, _ := json.Marshal(tc.body)
			req := httptest.NewRequest(http.MethodPost, "/oauth/register", bytes.NewReader(b))
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Errorf("%s: status = %d, want 400; body=%s", tc.name, rec.Code, rec.Body.String())
			}
		})
	}

	// Register 2 valid clients (localhost + https) up to cap.
	_ = registerTestClient(t, srv, "http://localhost:8765/callback")
	_ = registerTestClient(t, srv, "https://app.example.com/oauth/cb")

	// 3rd registration must hit MaxClients cap.
	b, _ := json.Marshal(map[string]any{
		"redirect_uris": []string{"http://127.0.0.1:9999/cb"},
	})
	req := httptest.NewRequest(http.MethodPost, "/oauth/register", bytes.NewReader(b))
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 when MaxClients reached, got %d (%s)", rec.Code, rec.Body.String())
	}
}

func TestOAuthPKCEEndToEndAndSecurityChecks(t *testing.T) {
	srv, now := newTestServer(t, nil)
	redirectURI := "http://127.0.0.1:54321/callback"
	clientID := registerTestClient(t, srv, redirectURI)

	verifier := "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk-extra-entropy-12345"
	challenge := pkceChallengeS256(verifier)
	state := "state-xyz-123"

	// 1. Reject plain PKCE method and missing PKCE.
	for _, tc := range []struct {
		name   string
		method string
		chal   string
	}{
		{"plain_rejected", "plain", challenge},
		{"missing_method", "", challenge},
		{"missing_challenge", "S256", ""},
	} {
		q := url.Values{
			"response_type":         {"code"},
			"client_id":             {clientID},
			"redirect_uri":          {redirectURI},
			"code_challenge":        {tc.chal},
			"code_challenge_method": {tc.method},
			"scope":                 {"mcp:read mcp:sync"},
		}
		req := httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+q.Encode(), nil)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", tc.name, rec.Code)
		}
	}

	// Helper to GET consent page and extract CSRF token.
	getConsentCSRF := func() string {
		q := url.Values{
			"response_type":         {"code"},
			"client_id":             {clientID},
			"redirect_uri":          {redirectURI},
			"code_challenge":        {challenge},
			"code_challenge_method": {"S256"},
			"scope":                 {"mcp:read mcp:sync"},
			"state":                 {state},
		}
		req := httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+q.Encode(), nil)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /oauth/authorize status = %d, body = %s", rec.Code, rec.Body.String())
		}
		return extractCSRFToken(t, rec.Body.String())
	}

	// 2. Wrong approval secret rejected with 403.
	csrfBadSecret := getConsentCSRF()
	form := url.Values{
		"csrf_token":            {csrfBadSecret},
		"client_id":             {clientID},
		"redirect_uri":          {redirectURI},
		"response_type":         {"code"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"scope":                 {"mcp:read mcp:sync"},
		"state":                 {state},
		"approval_secret":       {"wrong-secret"},
		"action":                {"approve"},
	}
	req := httptest.NewRequest(http.MethodPost, "/oauth/authorize", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("wrong approval_secret status = %d, want 403", rec.Code)
	}

	// 3. Replaying the consumed CSRF token fails with 403 even with valid secret.
	form.Set("approval_secret", "owner-approval-secret")
	req = httptest.NewRequest(http.MethodPost, "/oauth/authorize", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("replayed CSRF token status = %d, want 403", rec.Code)
	}

	// 4. Wrong verifier fails token exchange.
	csrfWrongVerifier := getConsentCSRF()
	form.Set("csrf_token", csrfWrongVerifier)
	req = httptest.NewRequest(http.MethodPost, "/oauth/authorize", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusFound {
		t.Fatalf("approve status = %d, want 302", rec.Code)
	}
	loc, _ := url.Parse(rec.Header().Get("Location"))
	codeForWrongVerifier := loc.Query().Get("code")

	tokForm := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {codeForWrongVerifier},
		"client_id":     {clientID},
		"redirect_uri":  {redirectURI},
		"code_verifier": {"definitely-the-wrong-verifier"},
	}
	req = httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(tokForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("wrong verifier status = %d, want 400", rec.Code)
	}

	// 5. Happy path: fresh consent -> code -> token exchange.
	csrfHappy := getConsentCSRF()
	form.Set("csrf_token", csrfHappy)
	req = httptest.NewRequest(http.MethodPost, "/oauth/authorize", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusFound {
		t.Fatalf("happy approve status = %d, want 302", rec.Code)
	}
	loc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatalf("parse redirect location: %v", err)
	}
	if loc.Query().Get("state") != state {
		t.Errorf("redirect state = %q, want %q", loc.Query().Get("state"), state)
	}
	authCode := loc.Query().Get("code")
	if authCode == "" {
		t.Fatal("expected non-empty authorization code")
	}

	tokForm = url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {authCode},
		"client_id":     {clientID},
		"redirect_uri":  {redirectURI},
		"code_verifier": {verifier},
	}
	req = httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(tokForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("token exchange status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", rec.Header().Get("Cache-Control"))
	}

	var tokResp struct {
		AccessToken  string `json:"access_token"`
		TokenType    string `json:"token_type"`
		ExpiresIn    int    `json:"expires_in"`
		RefreshToken string `json:"refresh_token"`
		Scope        string `json:"scope"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &tokResp); err != nil {
		t.Fatalf("decode token response: %v", err)
	}
	if tokResp.TokenType != "Bearer" || tokResp.AccessToken == "" || tokResp.RefreshToken == "" {
		t.Fatalf("unexpected token response: %+v", tokResp)
	}

	claims, err := srv.OAuth().VerifyAccessToken(tokResp.AccessToken)
	if err != nil {
		t.Fatalf("VerifyAccessToken() error = %v", err)
	}
	if claims.Issuer != "https://mcp.example.com" ||
		claims.Audience != "https://mcp.example.com/mcp" ||
		claims.ClientID != clientID ||
		claims.Subject != "owner" ||
		claims.JWTID == "" ||
		!claims.HasScope(ScopeRead) ||
		!claims.HasScope(ScopeSync) {
		t.Errorf("unexpected JWT claims: %+v", claims)
	}

	// 6. Code replay must be rejected.
	req = httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(tokForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("replayed auth code status = %d, want 400", rec.Code)
	}

	// 7. Refresh token rotation: succeeds once, returns a new refresh_token, old one fails.
	*now = now.Add(10 * time.Minute)
	refreshForm := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {tokResp.RefreshToken},
		"client_id":     {clientID},
	}
	req = httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(refreshForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("refresh_token status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var rotatedResp struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &rotatedResp)
	if rotatedResp.RefreshToken == "" || rotatedResp.RefreshToken == tokResp.RefreshToken {
		t.Fatalf("expected rotated refresh_token, got %q", rotatedResp.RefreshToken)
	}

	// Reusing old refresh token must fail.
	req = httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(refreshForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("reusing rotated refresh_token status = %d, want 400", rec.Code)
	}

	// 8. Expired access token rejected by Bearer middleware.
	*now = now.Add(2 * time.Hour)
	mcpReq := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	mcpReq.Header.Set("Authorization", "Bearer "+rotatedResp.AccessToken)
	mcpRec := httptest.NewRecorder()
	srv.ServeHTTP(mcpRec, mcpReq)
	if mcpRec.Code != http.StatusUnauthorized {
		t.Fatalf("expired token status = %d, want 401", mcpRec.Code)
	}
}

func TestBearerAuthMiddleware401AndWWWAuthenticate(t *testing.T) {
	srv, _ := newTestServer(t, nil)

	wantMeta := `resource_metadata="https://mcp.example.com/.well-known/oauth-protected-resource"`

	for _, tc := range []struct {
		name string
		auth string
	}{
		{"missing_header", ""},
		{"wrong_scheme", "Basic dXNlcjpwYXNz"},
		{"invalid_jwt", "Bearer not.a.valid.jwt"},
		{"tampered_jwt", "Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJpc3MiOiJodHRwczovL21jcC5leGFtcGxlLmNvbSJ9.invalidsig"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
			if tc.auth != "" {
				req.Header.Set("Authorization", tc.auth)
			}
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401", rec.Code)
			}
			wwwAuth := rec.Header().Get("WWW-Authenticate")
			if !strings.Contains(wwwAuth, wantMeta) {
				t.Errorf("WWW-Authenticate = %q, want substring %q", wwwAuth, wantMeta)
			}
		})
	}
}
