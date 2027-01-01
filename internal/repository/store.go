package repository

import (
	"context"
	"time"

	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/model"
)

// ErrNotFound is returned when a single-item repository lookup finds no row.
// It aliases model.ErrNotFound so callers can match either sentinel with errors.Is.
var ErrNotFound = model.ErrNotFound

// SyncStore is the narrow persistence boundary required by Layer 2 SyncService.
// Implementations must preserve the existing cache untouched when a scrape fails
// before SaveSnapshot is called, and SaveSnapshot must commit atomically.
type SyncStore interface {
	LoadEntityHashes(ctx context.Context) (map[model.EntityKey]string, error)
	SaveSnapshot(ctx context.Context, snap model.Snapshot) error
	StartScrapeRun(ctx context.Context, trigger model.ScrapeTrigger, startedAt time.Time) (int64, error)
	FinishScrapeRun(ctx context.Context, id int64, status model.ScrapeRunStatus, finishedAt time.Time, summary model.DiffSummary, errText string) error
}

// QueryStore is the read and search persistence boundary implemented by *PostgresRepo.
type QueryStore interface {
	Ping(ctx context.Context) error
	ListCourses(ctx context.Context, activeOnly bool) ([]model.Course, error)
	GetCourse(ctx context.Context, courseID string) (*model.Course, error)
	ListLessonsByCourse(ctx context.Context, courseID string) ([]model.Lesson, error)
	GetLesson(ctx context.Context, lessonID string) (*model.Lesson, error)
	ListSectionsByLesson(ctx context.Context, lessonID string) ([]model.LessonSection, error)
	GetSection(ctx context.Context, sectionID string) (*model.LessonSection, error)
	ListDocumentsBySection(ctx context.Context, sectionID string) ([]model.LessonDocument, error)
	GetDocument(ctx context.Context, documentID string) (*model.LessonDocument, error)
	ListAssessmentsByCourse(ctx context.Context, courseID string) ([]model.Assessment, error)
	ListUpcomingAssessments(ctx context.Context, since time.Time, limit int) ([]model.Assessment, error)
	GetAssessment(ctx context.Context, assessmentID string) (*model.Assessment, error)
	Search(ctx context.Context, query string, limit int) (model.SearchResults, error)
	LatestScrapeRun(ctx context.Context) (*model.ScrapeRun, error)
	ListScrapeRuns(ctx context.Context, limit int) ([]model.ScrapeRun, error)
}

// NotionSyncStore persists mappings between canonical LMS entities and Notion pages.
type NotionSyncStore interface {
	UpsertNotionSyncMapping(ctx context.Context, m model.NotionSyncMapping) error
	GetNotionSyncMapping(ctx context.Context, entityType model.EntityType, entityID string) (*model.NotionSyncMapping, error)
	ListNotionSyncMappings(ctx context.Context, entityType model.EntityType) ([]model.NotionSyncMapping, error)
}

// DocumentUploadStore persists Notion File Upload IDs on lesson_documents so
// retries and subsequent sync runs reuse existing uploads instead of duplicating them.
type DocumentUploadStore interface {
	SetDocumentNotionFileUploadID(ctx context.Context, documentID, uploadID string) error
	GetDocumentNotionFileUploadID(ctx context.Context, documentID string) (string, error)
}
