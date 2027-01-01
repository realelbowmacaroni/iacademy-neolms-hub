package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	defaultLimit = 20
	maxLimit     = 100
	maxBodyBytes = 64 << 10 // 64 KiB
)

// Server exposes the Layer 1 private Tailscale Internal HTTP API.
type Server struct {
	query      QueryBackend
	sync       SyncBackend
	scheduler  SchedulerBackend
	logger     *slog.Logger
	isNotFound func(error) bool
	now        func() time.Time
	handler    http.Handler
}

// NewServer builds a Server and wires all HTTP routes and middleware.
func NewServer(cfg Config) *Server {
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}

	s := &Server{
		query:      cfg.Query,
		sync:       cfg.Sync,
		scheduler:  cfg.Scheduler,
		logger:     logger,
		isNotFound: cfg.IsNotFound,
		now:        nowFn,
	}

	mux := http.NewServeMux()
	s.registerRoutes(mux)

	// Outer recovery protects everything including logging; logging wraps mux.
	s.handler = s.recoveryMiddleware(s.loggingMiddleware(mux))
	return s
}

// Handler returns the root http.Handler for this API server.
func (s *Server) Handler() http.Handler {
	return s.handler
}

// ServeHTTP delegates directly to the configured handler chain.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.handler.ServeHTTP(w, r)
}

func (s *Server) registerRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /healthz", s.handleHealthz)
	mux.HandleFunc("GET /status", s.handleStatus)
	mux.HandleFunc("GET /api/v1/status", s.handleStatus)
	mux.HandleFunc("POST /refresh", s.handleRefresh)
	mux.HandleFunc("POST /api/v1/refresh", s.handleRefresh)

	mux.HandleFunc("GET /api/v1/courses", s.handleListCourses)
	mux.HandleFunc("GET /api/v1/courses/{courseID}", s.handleGetCourse)
	mux.HandleFunc("GET /api/v1/courses/{courseID}/lessons", s.handleListLessonsByCourse)
	mux.HandleFunc("GET /api/v1/lessons/{lessonID}/sections", s.handleListSectionsByLesson)
	mux.HandleFunc("GET /api/v1/sections/{sectionID}/documents", s.handleListDocumentsBySection)
	mux.HandleFunc("GET /api/v1/documents/{documentID}/download", s.handleDownloadDocument)
	mux.HandleFunc("GET /api/v1/courses/{courseID}/assessments", s.handleListAssessmentsByCourse)
	mux.HandleFunc("GET /api/v1/assessments/upcoming", s.handleListUpcomingAssessments)
	mux.HandleFunc("GET /api/v1/assessments/{assessmentID}", s.handleGetAssessment)
	mux.HandleFunc("GET /api/v1/search", s.handleSearch)
}

func (s *Server) checkNotFound(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrNotFound) {
		return true
	}
	if s.isNotFound != nil && s.isNotFound(err) {
		return true
	}
	return false
}

func (s *Server) requireQuery(w http.ResponseWriter) bool {
	if s.query == nil {
		writeError(w, http.StatusServiceUnavailable, "backend_unavailable", "query backend is not configured")
		return false
	}
	return true
}

func (s *Server) writeBackendError(w http.ResponseWriter, resource string, err error) {
	if s.checkNotFound(err) {
		writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("%s not found", resource))
		return
	}
	s.logger.Error("backend error", "resource", resource, "error", err)
	writeError(w, http.StatusInternalServerError, "internal_error", "an internal error occurred")
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	data, err := json.Marshal(payload)
	if err != nil {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"code":"internal_error","message":"failed to encode response"}}`))
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, ErrorResponse{
		Error: ErrorBody{
			Code:    code,
			Message: message,
		},
	})
}

func parseLimitParam(r *http.Request, defaultVal, maxVal int) (int, error) {
	raw := strings.TrimSpace(r.URL.Query().Get("limit"))
	if raw == "" {
		return defaultVal, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("limit must be a positive integer")
	}
	if n > maxVal {
		n = maxVal
	}
	return n, nil
}

func parseOptionalBoolParam(r *http.Request, name string, defaultVal bool) (bool, error) {
	raw := strings.TrimSpace(r.URL.Query().Get(name))
	if raw == "" {
		return defaultVal, nil
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		return false, fmt.Errorf("%s must be a boolean (true or false)", name)
	}
	return v, nil
}
