package httpapi

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/model"
	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/scraper"
	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/service"
)

// ErrNotFound is the canonical sentinel error mapped to HTTP 404 Not Found.
// Backends may return ErrNotFound (directly or wrapped) or configure
// Config.IsNotFound to recognize their own not-found sentinel errors.
var ErrNotFound = errors.New("resource not found")

// SearchResult is a single matched LMS entity returned by QueryBackend.Search.
type SearchResult struct {
	EntityType model.EntityType `json:"entity_type"`
	EntityID   string           `json:"entity_id"`
	CourseID   string           `json:"course_id,omitempty"`
	LessonID   string           `json:"lesson_id,omitempty"`
	Title      string           `json:"title"`
	Snippet    string           `json:"snippet,omitempty"`
	URL        string           `json:"url,omitempty"`
}

// SyncStatus summarizes cached LMS counts, latest scrape run, and any
// degraded session/authentication state.
type SyncStatus struct {
	LatestRun        *model.ScrapeRun `json:"latest_run,omitempty"`
	LastSuccessAt    *time.Time       `json:"last_success_at,omitempty"`
	TotalCourses     int              `json:"total_courses"`
	ActiveCourses    int              `json:"active_courses"`
	TotalLessons     int              `json:"total_lessons"`
	TotalSections    int              `json:"total_sections"`
	TotalDocuments   int              `json:"total_documents"`
	TotalAssessments int              `json:"total_assessments"`
	Degraded         bool             `json:"degraded"`
	DegradedReason   string           `json:"degraded_reason,omitempty"`
	ActionHint       string           `json:"action_hint,omitempty"`
}

// SchedulerStatus reports the background sync scheduler's current state.
type SchedulerStatus struct {
	Enabled             bool       `json:"enabled"`
	Running             bool       `json:"running"`
	SyncInProgress      bool       `json:"sync_in_progress"`
	IntervalSeconds     int        `json:"interval_seconds,omitempty"`
	LastTriggeredAt     *time.Time `json:"last_triggered_at,omitempty"`
	NextRunAt           *time.Time `json:"next_run_at,omitempty"`
	ConsecutiveFailures int        `json:"consecutive_failures"`
	LastError           string     `json:"last_error,omitempty"`
}

// QueryBackend is the narrow read-only query interface required by the
// Layer 1 internal HTTP API.
type QueryBackend interface {
	Ping(ctx context.Context) error
	ListCourses(ctx context.Context, activeOnly bool) ([]model.Course, error)
	GetCourse(ctx context.Context, courseID string) (model.Course, error)
	ListLessonsByCourse(ctx context.Context, courseID string) ([]model.Lesson, error)
	GetLesson(ctx context.Context, lessonID string) (model.Lesson, error)
	ListSectionsByLesson(ctx context.Context, lessonID string) ([]model.LessonSection, error)
	GetSection(ctx context.Context, sectionID string) (model.LessonSection, error)
	ListDocumentsBySection(ctx context.Context, sectionID string) ([]model.LessonDocument, error)
	GetDocument(ctx context.Context, documentID string) (model.LessonDocument, error)
	ReadDocumentContent(ctx context.Context, documentID string) ([]byte, error)
	ListAssessmentsByCourse(ctx context.Context, courseID string) ([]model.Assessment, error)
	ListUpcomingAssessments(ctx context.Context, limit int) ([]model.Assessment, error)
	GetAssessment(ctx context.Context, assessmentID string) (model.Assessment, error)
	Search(ctx context.Context, query string, limit int) ([]SearchResult, error)
	GetSyncStatus(ctx context.Context) (SyncStatus, error)
}

// SyncBackend triggers an on-demand LMS scrape and sync cycle.
type SyncBackend interface {
	SyncOnceWithTrigger(ctx context.Context, trigger model.ScrapeTrigger, opts scraper.ScrapeOptions) (service.SyncResult, error)
}

// Compile-time check that *service.SyncService satisfies SyncBackend.
var _ SyncBackend = (*service.SyncService)(nil)

// SchedulerBackend optionally exposes background scheduler state to /status.
type SchedulerBackend interface {
	Status() SchedulerStatus
}

// Config configures a Server instance.
type Config struct {
	// Query is the read-only query backend serving LMS entities and status.
	Query QueryBackend
	// Sync is the optional sync orchestrator backing POST /refresh.
	Sync SyncBackend
	// Scheduler is the optional background scheduler status provider.
	Scheduler SchedulerBackend
	// Logger receives structured request and panic recovery logs.
	// Defaults to slog.Default() when nil.
	Logger *slog.Logger
	// IsNotFound optionally extends 404 detection beyond errors.Is(err, ErrNotFound).
	IsNotFound func(error) bool
	// Now optionally overrides the clock for deterministic testing.
	Now func() time.Time
}

// ErrorBody is the inner payload of ErrorResponse.
type ErrorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// ErrorResponse is the consistent JSON error envelope returned for all API errors.
type ErrorResponse struct {
	Error ErrorBody `json:"error"`
}

// RefreshRequest is the optional JSON body accepted by POST /refresh and POST /api/v1/refresh.
type RefreshRequest struct {
	CourseID        string `json:"course_id,omitempty"`
	SkipLessons     *bool  `json:"skip_lessons,omitempty"`
	SkipAssessments *bool  `json:"skip_assessments,omitempty"`
}

// RefreshResponse is returned on a completed (or partial) manual refresh.
type RefreshResponse struct {
	RunID      int64                 `json:"run_id"`
	Status     model.ScrapeRunStatus `json:"status"`
	Summary    model.DiffSummary     `json:"summary"`
	StartedAt  time.Time             `json:"started_at"`
	FinishedAt time.Time             `json:"finished_at"`
	DurationMs int64                 `json:"duration_ms"`
	Warning    string                `json:"warning,omitempty"`
}

// HealthResponse is returned by GET /healthz.
type HealthResponse struct {
	Status    string    `json:"status"`
	Database  string    `json:"database"`
	Error     string    `json:"error,omitempty"`
	Timestamp time.Time `json:"timestamp"`
}

// StatusResponse is returned by GET /status and GET /api/v1/status.
type StatusResponse struct {
	Status         string           `json:"status"`
	Degraded       bool             `json:"degraded"`
	DegradedReason string           `json:"degraded_reason,omitempty"`
	ActionHint     string           `json:"action_hint,omitempty"`
	Sync           SyncStatus       `json:"sync"`
	Scheduler      *SchedulerStatus `json:"scheduler,omitempty"`
	Timestamp      time.Time        `json:"timestamp"`
}
