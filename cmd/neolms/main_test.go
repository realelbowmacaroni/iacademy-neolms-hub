package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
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
