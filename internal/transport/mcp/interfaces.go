package mcp

import (
	"context"
	"errors"
	"time"

	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/model"
	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/scraper"
	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/service"
)

// ErrNotFound is returned by QueryBackend implementations when a requested
// entity does not exist.
var ErrNotFound = errors.New("not found")

// SearchResult is a compact cross-entity search match returned by QueryBackend.Search.
type SearchResult struct {
	EntityType model.EntityType `json:"entity_type"`
	EntityID   string           `json:"entity_id"`
	CourseID   string           `json:"course_id,omitempty"`
	LessonID   string           `json:"lesson_id,omitempty"`
	Title      string           `json:"title"`
	Snippet    string           `json:"snippet,omitempty"`
	URL        string           `json:"url,omitempty"`
}

// SyncStatus summarizes the latest scrape run and cached entity counts.
type SyncStatus struct {
	LatestRun       *model.ScrapeRun `json:"latest_run,omitempty"`
	CourseCount     int              `json:"course_count"`
	LessonCount     int              `json:"lesson_count"`
	SectionCount    int              `json:"section_count"`
	DocumentCount   int              `json:"document_count"`
	AssessmentCount int              `json:"assessment_count"`
	Degraded        bool             `json:"degraded"`
	DegradedReason  string           `json:"degraded_reason,omitempty"`
}

// SchedulerStatus describes the background sync scheduler state.
type SchedulerStatus struct {
	Enabled             bool                  `json:"enabled"`
	Interval            time.Duration         `json:"interval"`
	Running             bool                  `json:"running"`
	LastRunAt           *time.Time            `json:"last_run_at,omitempty"`
	NextRunAt           *time.Time            `json:"next_run_at,omitempty"`
	LastStatus          model.ScrapeRunStatus `json:"last_status,omitempty"`
	LastError           string                `json:"last_error,omitempty"`
	ConsecutiveFailures int                   `json:"consecutive_failures"`
}

// QueryBackend is the narrow read-only consumer interface required by the MCP
// transport layer to answer LMS read/search/status tool calls.
type QueryBackend interface {
	ListCourses(ctx context.Context, activeOnly bool) ([]model.Course, error)
	ListLessonsByCourse(ctx context.Context, courseID string) ([]model.Lesson, error)
	ListSectionsByLesson(ctx context.Context, lessonID string) ([]model.LessonSection, error)
	ListDocumentsBySection(ctx context.Context, sectionID string) ([]model.LessonDocument, error)
	ListAssessmentsByCourse(ctx context.Context, courseID string) ([]model.Assessment, error)
	ListUpcomingAssessments(ctx context.Context, limit int) ([]model.Assessment, error)
	GetAssessment(ctx context.Context, assessmentID string) (*model.Assessment, error)
	Search(ctx context.Context, query string, limit int) ([]SearchResult, error)
	GetSyncStatus(ctx context.Context) (SyncStatus, error)
}

// SyncBackend is the optional consumer interface for triggering on-demand scrapes
// via the trigger_sync MCP tool.
type SyncBackend interface {
	SyncOnceWithTrigger(ctx context.Context, trigger model.ScrapeTrigger, opts scraper.ScrapeOptions) (service.SyncResult, error)
}

// SchedulerBackend is the optional consumer interface for inspecting the
// background scheduler state in get_sync_status.
type SchedulerBackend interface {
	Status() SchedulerStatus
}
