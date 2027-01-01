package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/config"
	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/model"
	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/repository"
	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/scraper"
	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/service"
	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/sink"
	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/transport/mcp"
)

type stubNotionSyncStore struct{}

func (s *stubNotionSyncStore) UpsertNotionSyncMapping(context.Context, model.NotionSyncMapping) error {
	return nil
}

func (s *stubNotionSyncStore) GetNotionSyncMapping(context.Context, model.EntityType, string) (*model.NotionSyncMapping, error) {
	return nil, nil
}

func (s *stubNotionSyncStore) ListNotionSyncMappings(context.Context, model.EntityType) ([]model.NotionSyncMapping, error) {
	return nil, nil
}

func TestBuildSyncSinkNone(t *testing.T) {
	cfg := &config.Config{SinkType: "none"}
	got, err := buildSyncSink(cfg, nil, nil)
	if err != nil {
		t.Fatalf("buildSyncSink(none): %v", err)
	}
	if _, ok := got.(*sink.NoopSink); !ok {
		t.Fatalf("got %T, want *sink.NoopSink", got)
	}
	if got.Name() != "none" {
		t.Fatalf("Name() = %q, want none", got.Name())
	}
}

func TestBuildSyncSinkStudyHubRequiresDatabase(t *testing.T) {
	cfg := &config.Config{
		SinkType:                 "studyhub",
		NotionToken:              "secret_test",
		NotionAPIBaseURL:         "http://127.0.0.1:9999",
		NotionLearningTopicsDBID: "db-topics",
		NotionSchoolPlannerDBID:  "db-planner",
		NotionNotesDBID:          "db-notes",
		NotionCourseTemplateID:   "tmpl-course",
		NotionMaxFileBytes:       config.DefaultNotionMaxFileBytes,
	}
	if _, err := buildSyncSink(cfg, nil, nil); err == nil || !strings.Contains(err.Error(), "DATABASE_URL") {
		t.Fatalf("expected DATABASE_URL error when syncStore is nil, got %v", err)
	}
}

func TestBuildSyncSinkStudyHubValid(t *testing.T) {
	blobStore, err := repository.NewLocalBlobStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewLocalBlobStore: %v", err)
	}
	cfg := &config.Config{
		SinkType:                 "studyhub",
		NotionToken:              "secret_test",
		NotionAPIBaseURL:         "http://127.0.0.1:9999",
		NotionLearningTopicsDBID: "db-topics",
		NotionSchoolPlannerDBID:  "db-planner",
		NotionNotesDBID:          "db-notes",
		NotionCourseTemplateID:   "tmpl-course",
		NotionActiveSemester:     "SM 2",
		NotionMaxFileBytes:       config.DefaultNotionMaxFileBytes,
	}
	got, err := buildSyncSink(cfg, &stubNotionSyncStore{}, blobStore)
	if err != nil {
		t.Fatalf("buildSyncSink(studyhub): %v", err)
	}
	if _, ok := got.(*sink.StudyHubNotionSink); !ok {
		t.Fatalf("got %T, want *sink.StudyHubNotionSink", got)
	}
	if got.Name() != "studyhub" {
		t.Fatalf("Name() = %q, want studyhub", got.Name())
	}
}

func TestBuildSyncSinkInvalidType(t *testing.T) {
	cfg := &config.Config{SinkType: "invalid"}
	if _, err := buildSyncSink(cfg, nil, nil); err == nil {
		t.Fatalf("expected error for invalid SINK_TYPE")
	}
}

type stubQueryStore struct {
	courses     []model.Course
	assessments []model.Assessment
	latestRun   *model.ScrapeRun
}

var _ repository.QueryStore = (*stubQueryStore)(nil)

func (s *stubQueryStore) Ping(context.Context) error { return nil }
func (s *stubQueryStore) ListCourses(_ context.Context, activeOnly bool) ([]model.Course, error) {
	if !activeOnly {
		return s.courses, nil
	}
	var out []model.Course
	for _, c := range s.courses {
		if c.IsActive {
			out = append(out, c)
		}
	}
	return out, nil
}
func (s *stubQueryStore) GetCourse(_ context.Context, courseID string) (*model.Course, error) {
	for _, c := range s.courses {
		if c.ID == courseID {
			cp := c
			return &cp, nil
		}
	}
	return nil, model.ErrNotFound
}
func (s *stubQueryStore) ListLessonsByCourse(context.Context, string) ([]model.Lesson, error) {
	return nil, nil
}
func (s *stubQueryStore) GetLesson(context.Context, string) (*model.Lesson, error) {
	return nil, model.ErrNotFound
}
func (s *stubQueryStore) ListSectionsByLesson(context.Context, string) ([]model.LessonSection, error) {
	return nil, nil
}
func (s *stubQueryStore) GetSection(context.Context, string) (*model.LessonSection, error) {
	return nil, model.ErrNotFound
}
func (s *stubQueryStore) ListDocumentsBySection(context.Context, string) ([]model.LessonDocument, error) {
	return nil, nil
}
func (s *stubQueryStore) GetDocument(context.Context, string) (*model.LessonDocument, error) {
	return nil, model.ErrNotFound
}
func (s *stubQueryStore) ListAssessmentsByCourse(context.Context, string) ([]model.Assessment, error) {
	return s.assessments, nil
}
func (s *stubQueryStore) ListUpcomingAssessments(context.Context, time.Time, int) ([]model.Assessment, error) {
	return s.assessments, nil
}
func (s *stubQueryStore) GetAssessment(_ context.Context, assessmentID string) (*model.Assessment, error) {
	for _, a := range s.assessments {
		if a.ID == assessmentID {
			cp := a
			return &cp, nil
		}
	}
	return nil, model.ErrNotFound
}
func (s *stubQueryStore) Search(_ context.Context, query string, _ int) (model.SearchResults, error) {
	return model.SearchResults{
		Query:   query,
		Courses: s.courses,
	}, nil
}
func (s *stubQueryStore) LatestScrapeRun(context.Context) (*model.ScrapeRun, error) {
	return s.latestRun, nil
}
func (s *stubQueryStore) ListScrapeRuns(context.Context, int) ([]model.ScrapeRun, error) {
	if s.latestRun == nil {
		return nil, nil
	}
	return []model.ScrapeRun{*s.latestRun}, nil
}

type stubSyncRunner struct{}

func (stubSyncRunner) SyncOnceWithTrigger(context.Context, model.ScrapeTrigger, scraper.ScrapeOptions) (service.SyncResult, error) {
	return service.SyncResult{Status: model.ScrapeRunStatusOK}, nil
}

func newTestServeDeps(t *testing.T) (*service.QueryService, *service.Scheduler, *slog.Logger) {
	t.Helper()
	now := time.Now().UTC()
	store := &stubQueryStore{
		courses: []model.Course{
			{ID: "c1", RawTitle: "CS101 Intro", Code: "CS101", IsActive: true, URL: "https://example.edu/class/c1"},
		},
		latestRun: &model.ScrapeRun{
			ID:         1,
			Trigger:    model.ScrapeTriggerSchedule,
			StartedAt:  now.Add(-time.Minute),
			FinishedAt: &now,
			Status:     model.ScrapeRunStatusOK,
		},
	}
	querySvc, err := service.NewQueryService(store, nil)
	if err != nil {
		t.Fatalf("NewQueryService: %v", err)
	}
	sched, err := service.NewScheduler(stubSyncRunner{}, service.SchedulerOptions{
		Interval: 30 * time.Minute,
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	return querySvc, sched, logger
}

func TestBuildServeHandlerMCPDisabled(t *testing.T) {
	querySvc, sched, logger := newTestServeDeps(t)
	cfg := &config.Config{
		HTTPAddr:   "127.0.0.1:3031",
		MCPEnabled: false,
	}

	h, err := buildServeHandler(cfg, querySvc, nil, sched, logger)
	if err != nil {
		t.Fatalf("buildServeHandler(mcp=false): %v", err)
	}

	// Internal HTTP API routes should work.
	for _, tc := range []struct {
		method string
		path   string
		want   int
	}{
		{http.MethodGet, "/healthz", http.StatusOK},
		{http.MethodGet, "/status", http.StatusOK},
		{http.MethodGet, "/api/v1/courses", http.StatusOK},
		{http.MethodGet, "/api/v1/courses/c1", http.StatusOK},
		{http.MethodGet, "/api/v1/courses/missing", http.StatusNotFound},
		{http.MethodGet, "/api/v1/search?q=CS101", http.StatusOK},
		// MCP / OAuth routes must not be mounted when MCP_ENABLED=false.
		{http.MethodGet, "/.well-known/oauth-protected-resource", http.StatusNotFound},
		{http.MethodGet, "/.well-known/oauth-authorization-server", http.StatusNotFound},
		{http.MethodPost, "/mcp", http.StatusNotFound},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Errorf("%s %s = %d, want %d (body=%s)", tc.method, tc.path, rec.Code, tc.want, rec.Body.String())
		}
	}
}

func TestBuildServeHandlerMCPEnabled(t *testing.T) {
	querySvc, sched, logger := newTestServeDeps(t)
	cfg := &config.Config{
		HTTPAddr:               "127.0.0.1:3031",
		MCPEnabled:             true,
		MCPPublicBaseURL:       "https://mcp.example.com",
		MCPOAuthIssuer:         "https://mcp.example.com",
		MCPOAuthApprovalSecret: "test-approval-secret",
		MCPOAuthSigningSecret:  "test-signing-secret",
		MCPOAuthTokenTTL:       time.Hour,
		MCPRateLimitRPM:        60,
	}

	h, err := buildServeHandler(cfg, querySvc, nil, sched, logger)
	if err != nil {
		t.Fatalf("buildServeHandler(mcp=true): %v", err)
	}

	// Internal HTTP API routes still work without conflict.
	for _, tc := range []struct {
		method string
		path   string
		want   int
	}{
		{http.MethodGet, "/healthz", http.StatusOK},
		{http.MethodGet, "/status", http.StatusOK},
		{http.MethodGet, "/api/v1/courses", http.StatusOK},
		{http.MethodGet, "/api/v1/assessments/missing", http.StatusNotFound},
		// OAuth discovery endpoints are mounted.
		{http.MethodGet, "/.well-known/oauth-protected-resource", http.StatusOK},
		{http.MethodGet, "/.well-known/oauth-protected-resource/mcp", http.StatusOK},
		{http.MethodGet, "/.well-known/oauth-authorization-server", http.StatusOK},
		// /mcp requires Bearer auth.
		{http.MethodPost, "/mcp", http.StatusUnauthorized},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Errorf("%s %s = %d, want %d (body=%s)", tc.method, tc.path, rec.Code, tc.want, rec.Body.String())
		}
		if tc.path == "/mcp" && rec.Header().Get("WWW-Authenticate") == "" {
			t.Errorf("POST /mcp 401 response missing WWW-Authenticate header")
		}
	}

	// Verify OAuth dynamic client registration route is wired.
	regBody := strings.NewReader(`{"client_name":"test-client","redirect_uris":["https://claude.ai/api/mcp/auth_callback"]}`)
	regReq := httptest.NewRequest(http.MethodPost, "/oauth/register", regBody)
	regReq.Header.Set("Content-Type", "application/json")
	regRec := httptest.NewRecorder()
	h.ServeHTTP(regRec, regReq)
	if regRec.Code != http.StatusCreated {
		t.Fatalf("POST /oauth/register = %d, want 201 (body=%s)", regRec.Code, regRec.Body.String())
	}
	var regResp map[string]any
	if err := json.Unmarshal(regRec.Body.Bytes(), &regResp); err != nil {
		t.Fatalf("decode register response: %v", err)
	}
	if regResp["client_id"] == "" {
		t.Errorf("expected non-empty client_id in register response")
	}

	// Verify mcpQueryAdapter translates model.ErrNotFound to mcp.ErrNotFound.
	adapter := &mcpQueryAdapter{q: querySvc}
	if _, err := adapter.GetAssessment(context.Background(), "missing"); !errors.Is(err, mcp.ErrNotFound) {
		t.Errorf("mcpQueryAdapter.GetAssessment(missing) err = %v, want errors.Is(mcp.ErrNotFound)", err)
	}
}

func TestBuildServeHandlerMCPTrustProxyHeadersWiring(t *testing.T) {
	newHandler := func(trustProxy bool) http.Handler {
		t.Helper()
		querySvc, sched, logger := newTestServeDeps(t)
		cfg := &config.Config{
			HTTPAddr:               "127.0.0.1:3031",
			MCPEnabled:             true,
			MCPPublicBaseURL:       "https://mcp.example.com",
			MCPOAuthIssuer:         "https://mcp.example.com",
			MCPOAuthApprovalSecret: "test-approval-secret",
			MCPOAuthSigningSecret:  "test-signing-secret",
			MCPOAuthTokenTTL:       time.Hour,
			MCPRateLimitRPM:        1,
			MCPTrustProxyHeaders:   trustProxy,
		}
		h, err := buildServeHandler(cfg, querySvc, nil, sched, logger)
		if err != nil {
			t.Fatalf("buildServeHandler(trustProxy=%v): %v", trustProxy, err)
		}
		return h
	}

	doRegister := func(h http.Handler, cfIP string) int {
		req := httptest.NewRequest(http.MethodPost, "/oauth/register", strings.NewReader(`{"client_name":"test-client","redirect_uris":["https://claude.ai/api/mcp/auth_callback"]}`))
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = "127.0.0.1:45678"
		req.Header.Set("CF-Connecting-IP", cfIP)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}

	// When MCPTrustProxyHeaders=true, distinct CF-Connecting-IP clients behind
	// the same loopback RemoteAddr get separate rate-limit buckets.
	trusted := newHandler(true)
	if code := doRegister(trusted, "198.51.100.10"); code != http.StatusCreated {
		t.Fatalf("trusted client 1 #1 = %d, want 201", code)
	}
	if code := doRegister(trusted, "198.51.100.10"); code != http.StatusTooManyRequests {
		t.Fatalf("trusted client 1 #2 = %d, want 429", code)
	}
	if code := doRegister(trusted, "198.51.100.20"); code != http.StatusCreated {
		t.Fatalf("trusted client 2 #1 = %d, want 201", code)
	}

	// When MCPTrustProxyHeaders=false, spoofed CF-Connecting-IP is ignored and
	// both requests share the 127.0.0.1 RemoteAddr bucket.
	untrusted := newHandler(false)
	if code := doRegister(untrusted, "198.51.100.10"); code != http.StatusCreated {
		t.Fatalf("untrusted req #1 = %d, want 201", code)
	}
	if code := doRegister(untrusted, "198.51.100.20"); code != http.StatusTooManyRequests {
		t.Fatalf("untrusted req #2 (spoofed CF-Connecting-IP) = %d, want 429", code)
	}
}

// memorySyncQueryStore is a thread-safe in-memory SyncStore + QueryStore used
// to test concurrent sync locking, cache preservation on scrape failure, and
// safe shutdown before closing the database.
type memorySyncQueryStore struct {
	mu      sync.Mutex
	closed  bool
	usedAfterClose bool
	courses []model.Course
	runs    []model.ScrapeRun
	hashes  map[model.EntityKey]string
	nextRun int64
	finishDelay time.Duration
	finishedCh  chan struct{}
}

var (
	_ repository.SyncStore  = (*memorySyncQueryStore)(nil)
	_ repository.QueryStore = (*memorySyncQueryStore)(nil)
)

func newMemorySyncQueryStore(seedCourses []model.Course) *memorySyncQueryStore {
	return &memorySyncQueryStore{
		courses: append([]model.Course(nil), seedCourses...),
		hashes:  make(map[model.EntityKey]string),
	}
}

func (s *memorySyncQueryStore) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
}

func (s *memorySyncQueryStore) checkOpenLocked() error {
	if s.closed {
		s.usedAfterClose = true
		return errors.New("database pool already closed")
	}
	return nil
}

func (s *memorySyncQueryStore) LoadEntityHashes(context.Context) (map[model.EntityKey]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkOpenLocked(); err != nil {
		return nil, err
	}
	out := make(map[model.EntityKey]string, len(s.hashes))
	for k, v := range s.hashes {
		out[k] = v
	}
	return out, nil
}

func (s *memorySyncQueryStore) SaveSnapshot(_ context.Context, snap model.Snapshot) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkOpenLocked(); err != nil {
		return err
	}
	s.courses = append([]model.Course(nil), snap.Courses...)
	for _, c := range snap.Courses {
		s.hashes[model.EntityKey{Type: model.EntityTypeCourse, ID: c.ID}] = c.ContentHash
	}
	return nil
}

func (s *memorySyncQueryStore) StartScrapeRun(_ context.Context, trigger model.ScrapeTrigger, startedAt time.Time) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkOpenLocked(); err != nil {
		return 0, err
	}
	s.nextRun++
	s.runs = append(s.runs, model.ScrapeRun{
		ID:        s.nextRun,
		Trigger:   trigger,
		StartedAt: startedAt,
		Status:    model.ScrapeRunStatusRunning,
	})
	return s.nextRun, nil
}

func (s *memorySyncQueryStore) FinishScrapeRun(_ context.Context, id int64, status model.ScrapeRunStatus, finishedAt time.Time, summary model.DiffSummary, errText string) error {
	if s.finishDelay > 0 {
		time.Sleep(s.finishDelay)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkOpenLocked(); err != nil {
		return err
	}
	for i := range s.runs {
		if s.runs[i].ID == id {
			ts := finishedAt
			s.runs[i].Status = status
			s.runs[i].FinishedAt = &ts
			s.runs[i].ErrorText = errText
			break
		}
	}
	if s.finishedCh != nil {
		select {
		case s.finishedCh <- struct{}{}:
		default:
		}
	}
	return nil
}

func (s *memorySyncQueryStore) Ping(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.checkOpenLocked()
}
func (s *memorySyncQueryStore) ListCourses(_ context.Context, activeOnly bool) ([]model.Course, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkOpenLocked(); err != nil {
		return nil, err
	}
	var out []model.Course
	for _, c := range s.courses {
		if !activeOnly || c.IsActive {
			out = append(out, c)
		}
	}
	return out, nil
}
func (s *memorySyncQueryStore) GetCourse(_ context.Context, courseID string) (*model.Course, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.courses {
		if c.ID == courseID {
			cp := c
			return &cp, nil
		}
	}
	return nil, model.ErrNotFound
}
func (s *memorySyncQueryStore) ListLessonsByCourse(context.Context, string) ([]model.Lesson, error) {
	return nil, nil
}
func (s *memorySyncQueryStore) GetLesson(context.Context, string) (*model.Lesson, error) {
	return nil, model.ErrNotFound
}
func (s *memorySyncQueryStore) ListSectionsByLesson(context.Context, string) ([]model.LessonSection, error) {
	return nil, nil
}
func (s *memorySyncQueryStore) GetSection(context.Context, string) (*model.LessonSection, error) {
	return nil, model.ErrNotFound
}
func (s *memorySyncQueryStore) ListDocumentsBySection(context.Context, string) ([]model.LessonDocument, error) {
	return nil, nil
}
func (s *memorySyncQueryStore) GetDocument(context.Context, string) (*model.LessonDocument, error) {
	return nil, model.ErrNotFound
}
func (s *memorySyncQueryStore) ListAssessmentsByCourse(context.Context, string) ([]model.Assessment, error) {
	return nil, nil
}
func (s *memorySyncQueryStore) ListUpcomingAssessments(context.Context, time.Time, int) ([]model.Assessment, error) {
	return nil, nil
}
func (s *memorySyncQueryStore) GetAssessment(context.Context, string) (*model.Assessment, error) {
	return nil, model.ErrNotFound
}
func (s *memorySyncQueryStore) Search(context.Context, string, int) (model.SearchResults, error) {
	return model.SearchResults{}, nil
}
func (s *memorySyncQueryStore) LatestScrapeRun(context.Context) (*model.ScrapeRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.runs) == 0 {
		return nil, nil
	}
	cp := s.runs[len(s.runs)-1]
	return &cp, nil
}
func (s *memorySyncQueryStore) ListScrapeRuns(_ context.Context, limit int) ([]model.ScrapeRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]model.ScrapeRun, 0, len(s.runs))
	for i := len(s.runs) - 1; i >= 0; i-- {
		out = append(out, s.runs[i])
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

type gatedScraper struct {
	mu            sync.Mutex
	active        int32
	maxConcurrent int32
	calls         int32
	startedCh     chan struct{}
	releaseCh     chan struct{}
	nextErr       error
	nextSnap      model.Snapshot
}

func (g *gatedScraper) VerifySession(context.Context) error                    { return nil }
func (g *gatedScraper) Login(context.Context, scraper.LoginOptions) error      { return nil }
func (g *gatedScraper) ScrapeLessons(ctx context.Context, opts scraper.ScrapeOptions) (model.Snapshot, error) {
	return g.Scrape(ctx, opts)
}
func (g *gatedScraper) ScrapeAll(ctx context.Context) (model.Snapshot, error) {
	return g.Scrape(ctx, scraper.ScrapeOptions{})
}
func (g *gatedScraper) Scrape(ctx context.Context, _ scraper.ScrapeOptions) (model.Snapshot, error) {
	cur := atomic.AddInt32(&g.active, 1)
	defer atomic.AddInt32(&g.active, -1)
	atomic.AddInt32(&g.calls, 1)

	for {
		prev := atomic.LoadInt32(&g.maxConcurrent)
		if cur <= prev || atomic.CompareAndSwapInt32(&g.maxConcurrent, prev, cur) {
			break
		}
	}

	if g.startedCh != nil {
		select {
		case g.startedCh <- struct{}{}:
		default:
		}
	}
	if g.releaseCh != nil {
		select {
		case <-g.releaseCh:
		case <-ctx.Done():
			return model.Snapshot{}, ctx.Err()
		}
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	if g.nextErr != nil {
		return model.Snapshot{}, g.nextErr
	}
	return g.nextSnap, nil
}

// mintMCPTokenAndSession runs the full OAuth 2.1 + PKCE S256 flow + MCP initialize
// against the wired root handler and returns (accessToken, sessionID).
func mintMCPTokenAndSession(t *testing.T, h http.Handler, approvalSecret, scope string) (string, string) {
	t.Helper()
	redirectURI := "http://127.0.0.1:9999/cb"

	// 1. Register client
	regBody, _ := json.Marshal(map[string]any{
		"client_name":   "test-mcp",
		"redirect_uris": []string{redirectURI},
	})
	regReq := httptest.NewRequest(http.MethodPost, "/oauth/register", bytes.NewReader(regBody))
	regReq.Header.Set("Content-Type", "application/json")
	regRec := httptest.NewRecorder()
	h.ServeHTTP(regRec, regReq)
	if regRec.Code != http.StatusCreated {
		t.Fatalf("register status = %d, body = %s", regRec.Code, regRec.Body.String())
	}
	var regResp struct {
		ClientID string `json:"client_id"`
	}
	if err := json.Unmarshal(regRec.Body.Bytes(), &regResp); err != nil {
		t.Fatalf("decode register: %v", err)
	}

	// 2. GET /oauth/authorize for CSRF token
	verifier := "test-pkce-verifier-0123456789abcdefghijklmnopqrstuvwxyz"
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	q := url.Values{}
	q.Set("response_type", "code")
	q.Set("client_id", regResp.ClientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")
	q.Set("scope", scope)
	q.Set("state", "st1")

	authGetRec := httptest.NewRecorder()
	h.ServeHTTP(authGetRec, httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+q.Encode(), nil))
	if authGetRec.Code != http.StatusOK {
		t.Fatalf("GET /oauth/authorize = %d, body = %s", authGetRec.Code, authGetRec.Body.String())
	}
	m := regexp.MustCompile(`name="csrf_token"\s+value="([^"]+)"`).FindStringSubmatch(authGetRec.Body.String())
	if len(m) != 2 {
		t.Fatalf("missing csrf_token in authorize form")
	}

	// 3. POST /oauth/authorize
	form := url.Values{}
	form.Set("response_type", "code")
	form.Set("client_id", regResp.ClientID)
	form.Set("redirect_uri", redirectURI)
	form.Set("code_challenge", challenge)
	form.Set("code_challenge_method", "S256")
	form.Set("scope", scope)
	form.Set("state", "st1")
	form.Set("csrf_token", m[1])
	form.Set("approval_secret", approvalSecret)
	form.Set("decision", "approve")

	authPostReq := httptest.NewRequest(http.MethodPost, "/oauth/authorize", strings.NewReader(form.Encode()))
	authPostReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	authPostRec := httptest.NewRecorder()
	h.ServeHTTP(authPostRec, authPostReq)
	if authPostRec.Code != http.StatusFound {
		t.Fatalf("POST /oauth/authorize = %d, body = %s", authPostRec.Code, authPostRec.Body.String())
	}
	loc, err := url.Parse(authPostRec.Header().Get("Location"))
	if err != nil {
		t.Fatalf("parse redirect Location: %v", err)
	}
	code := loc.Query().Get("code")
	if code == "" {
		t.Fatalf("missing code in redirect Location %q", loc.String())
	}

	// 4. POST /oauth/token
	tokForm := url.Values{}
	tokForm.Set("grant_type", "authorization_code")
	tokForm.Set("code", code)
	tokForm.Set("client_id", regResp.ClientID)
	tokForm.Set("redirect_uri", redirectURI)
	tokForm.Set("code_verifier", verifier)
	tokReq := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(tokForm.Encode()))
	tokReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	tokRec := httptest.NewRecorder()
	h.ServeHTTP(tokRec, tokReq)
	if tokRec.Code != http.StatusOK {
		t.Fatalf("POST /oauth/token = %d, body = %s", tokRec.Code, tokRec.Body.String())
	}
	var tokResp struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(tokRec.Body.Bytes(), &tokResp); err != nil || tokResp.AccessToken == "" {
		t.Fatalf("decode token response: %v (body=%s)", err, tokRec.Body.String())
	}

	// 5. MCP initialize
	initReq := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`))
	initReq.Header.Set("Content-Type", "application/json")
	initReq.Header.Set("Authorization", "Bearer "+tokResp.AccessToken)
	initRec := httptest.NewRecorder()
	h.ServeHTTP(initRec, initReq)
	if initRec.Code != http.StatusOK {
		t.Fatalf("POST /mcp initialize = %d, body = %s", initRec.Code, initRec.Body.String())
	}
	sessID := initRec.Header().Get("Mcp-Session-Id")
	if sessID == "" {
		t.Fatalf("missing Mcp-Session-Id from initialize")
	}
	return tokResp.AccessToken, sessID
}

func TestSharedSyncLockAcrossSchedulerHTTPAndMCPAndCachePreservation(t *testing.T) {
	seed := []model.Course{
		{ID: "c1", RawTitle: "CS101-Term2-SY25-26", Code: "CS101", IsActive: true, URL: "https://example.edu/class/c1"},
	}
	store := newMemorySyncQueryStore(seed)
	sc := &gatedScraper{
		startedCh: make(chan struct{}, 4),
		releaseCh: make(chan struct{}),
		nextSnap: model.Snapshot{
			Courses: seed,
		},
	}

	syncSvc, err := service.NewSyncService(sc, model.NewDiffEngine())
	if err != nil {
		t.Fatalf("NewSyncService: %v", err)
	}
	syncSvc.SetStore(store)

	querySvc, err := service.NewQueryService(store, nil)
	if err != nil {
		t.Fatalf("NewQueryService: %v", err)
	}

	sched, err := service.NewScheduler(syncSvc, service.SchedulerOptions{
		Interval:      25 * time.Millisecond,
		SyncOnStartup: true,
		Logf:          func(string, ...any) {},
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}

	cfg := &config.Config{
		HTTPAddr:               "127.0.0.1:3031",
		MCPEnabled:             true,
		MCPPublicBaseURL:       "https://mcp.example.com",
		MCPOAuthIssuer:         "https://mcp.example.com",
		MCPOAuthApprovalSecret: "owner-secret",
		MCPOAuthSigningSecret:  "signing-secret-for-concurrent-test",
		MCPOAuthTokenTTL:       time.Hour,
		MCPRateLimitRPM:        1000,
	}
	h, err := buildServeHandler(cfg, querySvc, syncSvc, sched, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("buildServeHandler: %v", err)
	}

	token, sessID := mintMCPTokenAndSession(t, h, cfg.MCPOAuthApprovalSecret, "mcp:read mcp:sync")

	// 1. Start Scheduler (SyncOnStartup=true) so it acquires SyncService's lock first.
	schedCtx, cancelSched := context.WithCancel(context.Background())
	schedDone := make(chan struct{})
	go func() {
		defer close(schedDone)
		sched.Run(schedCtx)
	}()

	select {
	case <-sc.startedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for scheduler startup scrape")
	}

	// 2. While scheduler holds the lock, HTTP POST /refresh must return 409 Conflict.
	httpRefreshRec := httptest.NewRecorder()
	h.ServeHTTP(httpRefreshRec, httptest.NewRequest(http.MethodPost, "/refresh", nil))
	if httpRefreshRec.Code != http.StatusConflict {
		t.Fatalf("POST /refresh while scheduler running = %d, want 409 (body=%s)", httpRefreshRec.Code, httpRefreshRec.Body.String())
	}

	// 3. While scheduler holds the lock, MCP trigger_sync must report already in progress.
	mcpSyncReq := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"trigger_sync","arguments":{}}}`))
	mcpSyncReq.Header.Set("Content-Type", "application/json")
	mcpSyncReq.Header.Set("Authorization", "Bearer "+token)
	mcpSyncReq.Header.Set("Mcp-Session-Id", sessID)
	mcpSyncRec := httptest.NewRecorder()
	h.ServeHTTP(mcpSyncRec, mcpSyncReq)
	if mcpSyncRec.Code != http.StatusOK || !strings.Contains(mcpSyncRec.Body.String(), "already in progress") {
		t.Fatalf("MCP trigger_sync while scheduler running = %d %s, want 200 with 'already in progress'", mcpSyncRec.Code, mcpSyncRec.Body.String())
	}

	// Let a couple of scheduler ticks fire while locked to verify overlap is skipped.
	time.Sleep(60 * time.Millisecond)

	// Release the lock and stop scheduler.
	cancelSched()
	close(sc.releaseCh)
	<-schedDone

	if got := atomic.LoadInt32(&sc.maxConcurrent); got != 1 {
		t.Fatalf("maxConcurrent scrapes = %d, want 1", got)
	}

	// 4. Failed scrape must preserve existing cached data and surface degraded status.
	sc.mu.Lock()
	sc.nextErr = scraper.ErrSessionExpired
	sc.releaseCh = nil
	sc.mu.Unlock()

	failRec := httptest.NewRecorder()
	h.ServeHTTP(failRec, httptest.NewRequest(http.MethodPost, "/refresh", nil))
	if failRec.Code != http.StatusInternalServerError {
		t.Fatalf("POST /refresh on session expiry = %d, want 500 (body=%s)", failRec.Code, failRec.Body.String())
	}

	// Existing cached course CS101 must remain readable over REST and MCP.
	coursesRec := httptest.NewRecorder()
	h.ServeHTTP(coursesRec, httptest.NewRequest(http.MethodGet, "/api/v1/courses", nil))
	if coursesRec.Code != http.StatusOK || !strings.Contains(coursesRec.Body.String(), "CS101") {
		t.Fatalf("GET /api/v1/courses after failed scrape = %d %s, want cached CS101", coursesRec.Code, coursesRec.Body.String())
	}

	mcpCoursesReq := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"list_courses","arguments":{}}}`))
	mcpCoursesReq.Header.Set("Content-Type", "application/json")
	mcpCoursesReq.Header.Set("Authorization", "Bearer "+token)
	mcpCoursesReq.Header.Set("Mcp-Session-Id", sessID)
	mcpCoursesRec := httptest.NewRecorder()
	h.ServeHTTP(mcpCoursesRec, mcpCoursesReq)
	if mcpCoursesRec.Code != http.StatusOK || !strings.Contains(mcpCoursesRec.Body.String(), "CS101") {
		t.Fatalf("MCP list_courses after failed scrape = %d %s, want cached CS101", mcpCoursesRec.Code, mcpCoursesRec.Body.String())
	}

	// Status endpoints must report degraded=true with session_expired guidance.
	statusRec := httptest.NewRecorder()
	h.ServeHTTP(statusRec, httptest.NewRequest(http.MethodGet, "/status", nil))
	if statusRec.Code != http.StatusOK || !strings.Contains(statusRec.Body.String(), `"degraded":true`) {
		t.Fatalf("GET /status after session expiry = %d %s, want degraded=true", statusRec.Code, statusRec.Body.String())
	}
}

func TestServeLoopShutdownWaitsForActiveManualRefreshBeforeClosingRepo(t *testing.T) {
	store := newMemorySyncQueryStore(nil)
	store.finishDelay = 60 * time.Millisecond
	store.finishedCh = make(chan struct{}, 1)

	sc := &gatedScraper{
		startedCh: make(chan struct{}, 1),
		releaseCh: make(chan struct{}), // never closed; unblocks only when request ctx cancels
	}

	syncSvc, err := service.NewSyncService(sc, model.NewDiffEngine())
	if err != nil {
		t.Fatalf("NewSyncService: %v", err)
	}
	syncSvc.SetStore(store)

	querySvc, err := service.NewQueryService(store, nil)
	if err != nil {
		t.Fatalf("NewQueryService: %v", err)
	}
	sched, err := service.NewScheduler(syncSvc, service.SchedulerOptions{
		Interval: 0, // disabled; test focuses on active HTTP manual refresh
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}

	cfg := &config.Config{HTTPAddr: "127.0.0.1:0", MCPEnabled: false}
	h, err := buildServeHandler(cfg, querySvc, syncSvc, sched, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("buildServeHandler: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	addrCh := make(chan string, 1)
	serveDone := make(chan error, 1)
	go func() {
		defer store.Close() // mirrors `defer repo.Close()` in runServe
		serveDone <- serveLoop(ctx, "127.0.0.1:0", h, sched, 2*time.Second, func(addr net.Addr) {
			addrCh <- addr.String()
		})
	}()

	addr := <-addrCh

	// Start an active POST /refresh that blocks inside Scrape(ctx).
	reqDone := make(chan struct{})
	go func() {
		defer close(reqDone)
		resp, reqErr := http.Post("http://"+addr+"/refresh", "application/json", nil)
		if reqErr == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
	}()

	select {
	case <-sc.startedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for POST /refresh to enter Scrape")
	}

	// Trigger shutdown while POST /refresh is active.
	cancel()

	select {
	case serveErr := <-serveDone:
		if serveErr != nil {
			t.Fatalf("serveLoop returned error: %v", serveErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for serveLoop shutdown")
	}
	<-reqDone

	// FinishScrapeRun must have completed BEFORE store.Close() ran.
	select {
	case <-store.finishedCh:
	default:
		t.Fatalf("expected FinishScrapeRun to complete before serveLoop returned")
	}

	store.mu.Lock()
	usedAfterClose := store.usedAfterClose
	runs := append([]model.ScrapeRun(nil), store.runs...)
	store.mu.Unlock()

	if usedAfterClose {
		t.Fatalf("database store was accessed after Close() during shutdown")
	}
	if len(runs) != 1 || runs[0].Status != model.ScrapeRunStatusError {
		t.Fatalf("expected 1 finished error scrape run after cancellation, got %+v", runs)
	}
}

// stubStubbornScraper ignores ctx.Done() until releaseCh is closed, exercising
// the HTTP Shutdown timeout -> forced Close() path while still verifying that
// serveLoop waits for in-flight handlers before closing downstream resources.
type stubbornScraper struct {
	startedCh chan struct{}
	releaseCh chan struct{}
}

func (s *stubbornScraper) VerifySession(context.Context) error               { return nil }
func (s *stubbornScraper) Login(context.Context, scraper.LoginOptions) error { return nil }
func (s *stubbornScraper) ScrapeLessons(ctx context.Context, opts scraper.ScrapeOptions) (model.Snapshot, error) {
	return s.Scrape(ctx, opts)
}
func (s *stubbornScraper) ScrapeAll(ctx context.Context) (model.Snapshot, error) {
	return s.Scrape(ctx, scraper.ScrapeOptions{})
}
func (s *stubbornScraper) Scrape(_ context.Context, _ scraper.ScrapeOptions) (model.Snapshot, error) {
	select {
	case s.startedCh <- struct{}{}:
	default:
	}
	<-s.releaseCh
	return model.Snapshot{}, errors.New("forced stop after timeout")
}

func TestServeLoopShutdownTimeoutForcesCloseAndWaitsBeforeClosingRepo(t *testing.T) {
	store := newMemorySyncQueryStore(nil)
	store.finishedCh = make(chan struct{}, 1)

	sc := &stubbornScraper{
		startedCh: make(chan struct{}, 1),
		releaseCh: make(chan struct{}),
	}

	syncSvc, err := service.NewSyncService(sc, model.NewDiffEngine())
	if err != nil {
		t.Fatalf("NewSyncService: %v", err)
	}
	syncSvc.SetStore(store)

	querySvc, err := service.NewQueryService(store, nil)
	if err != nil {
		t.Fatalf("NewQueryService: %v", err)
	}
	sched, err := service.NewScheduler(syncSvc, service.SchedulerOptions{Interval: 0})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}

	cfg := &config.Config{HTTPAddr: "127.0.0.1:0", MCPEnabled: false}
	h, err := buildServeHandler(cfg, querySvc, syncSvc, sched, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("buildServeHandler: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	addrCh := make(chan string, 1)
	serveDone := make(chan error, 1)
	go func() {
		defer store.Close() // mirrors `defer repo.Close()` in runServe
		serveDone <- serveLoop(ctx, "127.0.0.1:0", h, sched, 50*time.Millisecond, func(addr net.Addr) {
			addrCh <- addr.String()
		})
	}()

	addr := <-addrCh

	reqDone := make(chan struct{})
	go func() {
		defer close(reqDone)
		resp, reqErr := http.Post("http://"+addr+"/refresh", "application/json", nil)
		if reqErr == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
	}()

	select {
	case <-sc.startedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for POST /refresh to enter stubbornScraper")
	}

	// Cancel root ctx while handler ignores ctx.Done() past the 50ms shutdownTimeout.
	cancel()

	// Wait past the 50ms shutdownTimeout and verify serveLoop has NOT returned
	// (and store has NOT been closed) while the in-flight handler is still running.
	select {
	case err := <-serveDone:
		t.Fatalf("serveLoop returned prematurely while handler was still active: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	store.mu.Lock()
	closedTooEarly := store.closed
	store.mu.Unlock()
	if closedTooEarly {
		t.Fatal("store was closed before active handler exited")
	}

	// Now let the stubborn handler unwind; FinishScrapeRun must succeed and
	// serveLoop must return an error wrapping context.DeadlineExceeded.
	close(sc.releaseCh)

	var serveErr error
	select {
	case serveErr = <-serveDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for serveLoop to finish after handler released")
	}
	<-reqDone

	if !errors.Is(serveErr, context.DeadlineExceeded) {
		t.Fatalf("serveLoop err = %v, want errors.Is(context.DeadlineExceeded)", serveErr)
	}

	select {
	case <-store.finishedCh:
	default:
		t.Fatal("expected FinishScrapeRun to complete before store.Close()")
	}

	store.mu.Lock()
	usedAfterClose := store.usedAfterClose
	runs := append([]model.ScrapeRun(nil), store.runs...)
	store.mu.Unlock()

	if usedAfterClose {
		t.Fatal("database store was accessed after Close() during forced-close shutdown")
	}
	if len(runs) != 1 || runs[0].Status != model.ScrapeRunStatusError {
		t.Fatalf("expected 1 finished error scrape run, got %+v", runs)
	}
}
