package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/config"
	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/model"
	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/service"
	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/transport/httpapi"
	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/transport/mcp"
)

// buildServeHandler constructs the root HTTP handler mounting the internal
// Tailscale HTTP API and, when cfg.MCPEnabled is true, the public Streamable
// HTTP MCP + OAuth 2.1 + PKCE endpoints on non-conflicting routes.
func buildServeHandler(
	cfg *config.Config,
	querySvc *service.QueryService,
	syncSvc *service.SyncService,
	scheduler *service.Scheduler,
	logger *slog.Logger,
) (http.Handler, error) {
	if cfg == nil {
		return nil, errors.New("config must not be nil")
	}
	if querySvc == nil {
		return nil, errors.New("query service must not be nil")
	}
	if logger == nil {
		logger = slog.Default()
	}

	var httpSched httpapi.SchedulerBackend
	if scheduler != nil {
		httpSched = &httpSchedulerAdapter{s: scheduler}
	}

	var httpSync httpapi.SyncBackend
	if syncSvc != nil {
		httpSync = syncSvc
	}

	apiServer := httpapi.NewServer(httpapi.Config{
		Query:     &httpQueryAdapter{q: querySvc},
		Sync:      httpSync,
		Scheduler: httpSched,
		Logger:    logger,
		IsNotFound: func(err error) bool {
			return errors.Is(err, model.ErrNotFound)
		},
	})

	rootMux := http.NewServeMux()
	// Layer 1 internal Tailscale HTTP API routes.
	rootMux.Handle("/healthz", apiServer)
	rootMux.Handle("/status", apiServer)
	rootMux.Handle("/refresh", apiServer)
	rootMux.Handle("/api/v1/", apiServer)

	if cfg.MCPEnabled {
		baseURL := strings.TrimSpace(cfg.MCPOAuthIssuer)
		if baseURL == "" {
			baseURL = strings.TrimSpace(cfg.MCPPublicBaseURL)
		}

		var mcpSched mcp.SchedulerBackend
		if scheduler != nil {
			mcpSched = &mcpSchedulerAdapter{s: scheduler}
		}

		var mcpSync mcp.SyncBackend
		if syncSvc != nil {
			mcpSync = syncSvc
		}

		mcpServer, err := mcp.NewServer(mcp.Config{
			OAuth: mcp.OAuthConfig{
				BaseURL:        baseURL,
				SigningSecret:  cfg.MCPOAuthSigningSecret,
				ApprovalSecret: cfg.MCPOAuthApprovalSecret,
				AccessTokenTTL: cfg.MCPOAuthTokenTTL,
			},
			RateLimitRPM:      cfg.MCPRateLimitRPM,
			TrustProxyHeaders: cfg.MCPTrustProxyHeaders,
			Query:             &mcpQueryAdapter{q: querySvc},
			Sync:         mcpSync,
			Scheduler:    mcpSched,
			Logger:       logger,
		})
		if err != nil {
			return nil, fmt.Errorf("init mcp server: %w", err)
		}

		// Layer 1 public MCP + OAuth 2.1 + PKCE routes (strictly disjoint from internal API routes).
		rootMux.Handle("/mcp", mcpServer)
		rootMux.Handle("/.well-known/oauth-protected-resource", mcpServer)
		rootMux.Handle("/.well-known/oauth-protected-resource/mcp", mcpServer)
		rootMux.Handle("/.well-known/oauth-authorization-server", mcpServer)
		rootMux.Handle("/oauth/register", mcpServer)
		rootMux.Handle("/oauth/authorize", mcpServer)
		rootMux.Handle("/oauth/token", mcpServer)
	}

	return rootMux, nil
}

// defaultServeShutdownTimeout bounds graceful HTTP draining on SIGINT/SIGTERM.
const defaultServeShutdownTimeout = 15 * time.Second

// inFlightMiddleware tracks active HTTP requests in wg so serveLoop can wait
// for all cancelled handlers to unwind before closing downstream resources
// (such as the PostgreSQL pool).
func inFlightMiddleware(next http.Handler, wg *sync.WaitGroup) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wg.Add(1)
		defer wg.Done()
		next.ServeHTTP(w, r)
	})
}

// serveLoop starts the HTTP listener and optional background scheduler, cancels
// both the scheduler and all in-flight HTTP request contexts (via BaseContext)
// when ctx is cancelled or the listener exits, and waits for both the scheduler
// and all active HTTP handlers to finish before returning.
func serveLoop(
	ctx context.Context,
	addr string,
	handler http.Handler,
	scheduler *service.Scheduler,
	shutdownTimeout time.Duration,
	onListen func(net.Addr),
) error {
	if shutdownTimeout <= 0 {
		shutdownTimeout = defaultServeShutdownTimeout
	}

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", addr, err)
	}
	if onListen != nil {
		onListen(ln.Addr())
	}

	serveCtx, cancelServe := context.WithCancel(ctx)
	defer cancelServe()

	var schedWG sync.WaitGroup
	if scheduler != nil && scheduler.Enabled() {
		schedWG.Add(1)
		go func() {
			defer schedWG.Done()
			scheduler.Run(serveCtx)
		}()
	}

	var inFlightWG sync.WaitGroup
	httpServer := &http.Server{
		Addr:              addr,
		Handler:           inFlightMiddleware(handler, &inFlightWG),
		BaseContext:       func(net.Listener) context.Context { return serveCtx },
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		if serveErr := httpServer.Serve(ln); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- serveErr
		}
		close(errCh)
	}()

	var runErr error
	select {
	case serveErr := <-errCh:
		runErr = serveErr
	case <-ctx.Done():
		log.Printf("shutting down neolms serve...")
	}

	// Unify shutdown across both exit paths: cancel the scheduler and all
	// in-flight request contexts, then drain HTTP connections (forcing Close
	// on timeout) before waiting for goroutines to unwind.
	cancelServe()
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer shutdownCancel()
	if shutdownErr := httpServer.Shutdown(shutdownCtx); shutdownErr != nil {
		_ = httpServer.Close()
		runErr = errors.Join(runErr, fmt.Errorf("http shutdown: %w", shutdownErr))
	}

	// Wait for both the background scheduler and every in-flight HTTP handler
	// (whose request context was cancelled via BaseContext) to exit before
	// returning so callers can safely close PostgreSQL without racing.
	schedWG.Wait()
	inFlightWG.Wait()
	return runErr
}

// --- httpapi adapters ---

type httpQueryAdapter struct {
	q *service.QueryService
}

var _ httpapi.QueryBackend = (*httpQueryAdapter)(nil)

func (a *httpQueryAdapter) Ping(ctx context.Context) error {
	return a.q.Ping(ctx)
}

func (a *httpQueryAdapter) ListCourses(ctx context.Context, activeOnly bool) ([]model.Course, error) {
	return a.q.ListCourses(ctx, activeOnly)
}

func (a *httpQueryAdapter) GetCourse(ctx context.Context, courseID string) (model.Course, error) {
	c, err := a.q.GetCourse(ctx, courseID)
	if err != nil {
		return model.Course{}, err
	}
	if c == nil {
		return model.Course{}, model.ErrNotFound
	}
	return *c, nil
}

func (a *httpQueryAdapter) ListLessonsByCourse(ctx context.Context, courseID string) ([]model.Lesson, error) {
	return a.q.ListLessonsByCourse(ctx, courseID)
}

func (a *httpQueryAdapter) GetLesson(ctx context.Context, lessonID string) (model.Lesson, error) {
	l, err := a.q.GetLesson(ctx, lessonID)
	if err != nil {
		return model.Lesson{}, err
	}
	if l == nil {
		return model.Lesson{}, model.ErrNotFound
	}
	return *l, nil
}

func (a *httpQueryAdapter) ListSectionsByLesson(ctx context.Context, lessonID string) ([]model.LessonSection, error) {
	return a.q.ListSectionsByLesson(ctx, lessonID)
}

func (a *httpQueryAdapter) GetSection(ctx context.Context, sectionID string) (model.LessonSection, error) {
	s, err := a.q.GetSection(ctx, sectionID)
	if err != nil {
		return model.LessonSection{}, err
	}
	if s == nil {
		return model.LessonSection{}, model.ErrNotFound
	}
	return *s, nil
}

func (a *httpQueryAdapter) ListDocumentsBySection(ctx context.Context, sectionID string) ([]model.LessonDocument, error) {
	return a.q.ListDocumentsBySection(ctx, sectionID)
}

func (a *httpQueryAdapter) GetDocument(ctx context.Context, documentID string) (model.LessonDocument, error) {
	d, err := a.q.GetDocument(ctx, documentID)
	if err != nil {
		return model.LessonDocument{}, err
	}
	if d == nil {
		return model.LessonDocument{}, model.ErrNotFound
	}
	return *d, nil
}

func (a *httpQueryAdapter) ReadDocumentContent(ctx context.Context, documentID string) ([]byte, error) {
	_, data, err := a.q.ReadDocumentContent(ctx, documentID)
	return data, err
}

func (a *httpQueryAdapter) ListAssessmentsByCourse(ctx context.Context, courseID string) ([]model.Assessment, error) {
	return a.q.ListAssessmentsByCourse(ctx, courseID)
}

func (a *httpQueryAdapter) ListUpcomingAssessments(ctx context.Context, limit int) ([]model.Assessment, error) {
	return a.q.ListUpcomingAssessments(ctx, time.Now().UTC(), limit)
}

func (a *httpQueryAdapter) GetAssessment(ctx context.Context, assessmentID string) (model.Assessment, error) {
	asmt, err := a.q.GetAssessment(ctx, assessmentID)
	if err != nil {
		return model.Assessment{}, err
	}
	if asmt == nil {
		return model.Assessment{}, model.ErrNotFound
	}
	return *asmt, nil
}

func (a *httpQueryAdapter) Search(ctx context.Context, query string, limit int) ([]httpapi.SearchResult, error) {
	res, err := a.q.Search(ctx, query, limit)
	if err != nil {
		return nil, err
	}
	return flattenHTTPSearchResults(res, limit), nil
}

func (a *httpQueryAdapter) GetSyncStatus(ctx context.Context) (httpapi.SyncStatus, error) {
	st, err := a.q.GetSyncStatus(ctx)
	if err != nil {
		return httpapi.SyncStatus{}, err
	}

	out := httpapi.SyncStatus{
		LatestRun:      st.LatestRun,
		Degraded:       st.Degraded,
		DegradedReason: st.DegradedReason,
		ActionHint:     st.ActionRequired,
	}

	if courses, err := a.q.ListCourses(ctx, false); err == nil {
		out.TotalCourses = len(courses)
		for _, c := range courses {
			if c.IsActive {
				out.ActiveCourses++
			}
		}
	}

	if runs, err := a.q.ListScrapeRuns(ctx, 20); err == nil {
		for _, r := range runs {
			if (r.Status == model.ScrapeRunStatusOK || r.Status == model.ScrapeRunStatusPartial) && r.FinishedAt != nil {
				ts := *r.FinishedAt
				out.LastSuccessAt = &ts
				break
			}
		}
	}

	return out, nil
}

type httpSchedulerAdapter struct {
	s *service.Scheduler
}

var _ httpapi.SchedulerBackend = (*httpSchedulerAdapter)(nil)

func (a *httpSchedulerAdapter) Status() httpapi.SchedulerStatus {
	st := a.s.Status()
	return httpapi.SchedulerStatus{
		Enabled:         st.Enabled,
		Running:         st.Running,
		IntervalSeconds: int(st.Interval / time.Second),
		LastTriggeredAt: st.LastRunAt,
		NextRunAt:       st.NextRunAt,
		LastError:       st.LastError,
	}
}

// --- mcp adapters ---

type mcpQueryAdapter struct {
	q *service.QueryService
}

var _ mcp.QueryBackend = (*mcpQueryAdapter)(nil)

func (a *mcpQueryAdapter) ListCourses(ctx context.Context, activeOnly bool) ([]model.Course, error) {
	return a.q.ListCourses(ctx, activeOnly)
}

func (a *mcpQueryAdapter) ListLessonsByCourse(ctx context.Context, courseID string) ([]model.Lesson, error) {
	return a.q.ListLessonsByCourse(ctx, courseID)
}

func (a *mcpQueryAdapter) ListSectionsByLesson(ctx context.Context, lessonID string) ([]model.LessonSection, error) {
	return a.q.ListSectionsByLesson(ctx, lessonID)
}

func (a *mcpQueryAdapter) ListDocumentsBySection(ctx context.Context, sectionID string) ([]model.LessonDocument, error) {
	return a.q.ListDocumentsBySection(ctx, sectionID)
}

func (a *mcpQueryAdapter) ListAssessmentsByCourse(ctx context.Context, courseID string) ([]model.Assessment, error) {
	return a.q.ListAssessmentsByCourse(ctx, courseID)
}

func (a *mcpQueryAdapter) ListUpcomingAssessments(ctx context.Context, limit int) ([]model.Assessment, error) {
	return a.q.ListUpcomingAssessments(ctx, time.Now().UTC(), limit)
}

func (a *mcpQueryAdapter) GetAssessment(ctx context.Context, assessmentID string) (*model.Assessment, error) {
	asmt, err := a.q.GetAssessment(ctx, assessmentID)
	if err != nil {
		if errors.Is(err, model.ErrNotFound) {
			return nil, fmt.Errorf("%w: %v", mcp.ErrNotFound, err)
		}
		return nil, err
	}
	if asmt == nil {
		return nil, mcp.ErrNotFound
	}
	return asmt, nil
}

func (a *mcpQueryAdapter) Search(ctx context.Context, query string, limit int) ([]mcp.SearchResult, error) {
	res, err := a.q.Search(ctx, query, limit)
	if err != nil {
		return nil, err
	}
	return flattenMCPSearchResults(res, limit), nil
}

func (a *mcpQueryAdapter) GetSyncStatus(ctx context.Context) (mcp.SyncStatus, error) {
	st, err := a.q.GetSyncStatus(ctx)
	if err != nil {
		return mcp.SyncStatus{}, err
	}
	out := mcp.SyncStatus{
		LatestRun:      st.LatestRun,
		Degraded:       st.Degraded,
		DegradedReason: st.DegradedReason,
	}
	if courses, err := a.q.ListCourses(ctx, false); err == nil {
		out.CourseCount = len(courses)
	}
	return out, nil
}

type mcpSchedulerAdapter struct {
	s *service.Scheduler
}

var _ mcp.SchedulerBackend = (*mcpSchedulerAdapter)(nil)

func (a *mcpSchedulerAdapter) Status() mcp.SchedulerStatus {
	st := a.s.Status()
	return mcp.SchedulerStatus{
		Enabled:   st.Enabled,
		Interval:  st.Interval,
		Running:   st.Running,
		LastRunAt: st.LastRunAt,
		NextRunAt: st.NextRunAt,
		LastError: st.LastError,
	}
}

// --- shared search flattening helpers ---

func flattenHTTPSearchResults(res model.SearchResults, limit int) []httpapi.SearchResult {
	out := make([]httpapi.SearchResult, 0, res.Total())
	for _, c := range res.Courses {
		out = append(out, httpapi.SearchResult{
			EntityType: model.EntityTypeCourse,
			EntityID:   c.ID,
			CourseID:   c.ID,
			Title:      c.RawTitle,
			Snippet:    strings.TrimSpace(strings.Join([]string{c.Code, c.Term, c.Schedule}, " ")),
			URL:        c.URL,
		})
	}
	for _, l := range res.Lessons {
		out = append(out, httpapi.SearchResult{
			EntityType: model.EntityTypeLesson,
			EntityID:   l.ID,
			CourseID:   l.CourseID,
			LessonID:   l.ID,
			Title:      l.Title,
			Snippet:    l.DateLabel,
			URL:        l.URL,
		})
	}
	for _, s := range res.Sections {
		out = append(out, httpapi.SearchResult{
			EntityType: model.EntityTypeSection,
			EntityID:   s.ID,
			LessonID:   s.LessonID,
			Title:      s.Title,
			Snippet:    truncateSnippet(s.BodyMarkdown, 180),
			URL:        s.URL,
		})
	}
	for _, a := range res.Assessments {
		out = append(out, httpapi.SearchResult{
			EntityType: model.EntityTypeAssessment,
			EntityID:   a.ID,
			CourseID:   a.CourseID,
			LessonID:   a.LessonID,
			Title:      a.Title,
			Snippet:    truncateSnippet(a.DescriptionMarkdown, 180),
			URL:        a.URL,
		})
	}
	for _, d := range res.Documents {
		out = append(out, httpapi.SearchResult{
			EntityType: model.EntityType("document"),
			EntityID:   d.ID,
			Title:      d.Filename,
			URL:        d.SourceURL,
		})
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

func flattenMCPSearchResults(res model.SearchResults, limit int) []mcp.SearchResult {
	httpRes := flattenHTTPSearchResults(res, limit)
	out := make([]mcp.SearchResult, len(httpRes))
	for i, r := range httpRes {
		out[i] = mcp.SearchResult{
			EntityType: r.EntityType,
			EntityID:   r.EntityID,
			CourseID:   r.CourseID,
			LessonID:   r.LessonID,
			Title:      r.Title,
			Snippet:    r.Snippet,
			URL:        r.URL,
		}
	}
	return out
}

func truncateSnippet(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	if maxLen <= 0 || len(s) <= maxLen {
		return s
	}
	return strings.TrimSpace(s[:maxLen]) + "..."
}
