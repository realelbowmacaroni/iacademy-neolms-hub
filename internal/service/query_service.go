package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/model"
	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/repository"
	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/scraper"
)

// ErrBlobStoreNotConfigured is returned by ReadDocumentContent when QueryService
// was constructed without a BlobStore.
var ErrBlobStoreNotConfigured = errors.New("blob store not configured")

// QueryService is the Layer 2 read/search application service wrapping
// repository.QueryStore and an optional repository.BlobStore.
type QueryService struct {
	store repository.QueryStore
	blobs repository.BlobStore
}

// NewQueryService constructs a QueryService backed by store and an optional blobs store.
func NewQueryService(store repository.QueryStore, blobs repository.BlobStore) (*QueryService, error) {
	if store == nil {
		return nil, errors.New("query store must not be nil")
	}
	return &QueryService{
		store: store,
		blobs: blobs,
	}, nil
}

// Ping verifies underlying storage connectivity.
func (q *QueryService) Ping(ctx context.Context) error {
	return q.store.Ping(ctx)
}

// ListCourses returns cached courses, optionally restricted to active courses.
func (q *QueryService) ListCourses(ctx context.Context, activeOnly bool) ([]model.Course, error) {
	return q.store.ListCourses(ctx, activeOnly)
}

// GetCourse fetches a single cached course by ID.
func (q *QueryService) GetCourse(ctx context.Context, courseID string) (*model.Course, error) {
	return q.store.GetCourse(ctx, courseID)
}

// ListLessonsByCourse returns cached lessons for a course ordered by position.
func (q *QueryService) ListLessonsByCourse(ctx context.Context, courseID string) ([]model.Lesson, error) {
	return q.store.ListLessonsByCourse(ctx, courseID)
}

// GetLesson fetches a single cached lesson by ID.
func (q *QueryService) GetLesson(ctx context.Context, lessonID string) (*model.Lesson, error) {
	return q.store.GetLesson(ctx, lessonID)
}

// ListSectionsByLesson returns cached sections for a lesson ordered by position.
func (q *QueryService) ListSectionsByLesson(ctx context.Context, lessonID string) ([]model.LessonSection, error) {
	return q.store.ListSectionsByLesson(ctx, lessonID)
}

// GetSection fetches a single cached lesson section by ID.
func (q *QueryService) GetSection(ctx context.Context, sectionID string) (*model.LessonSection, error) {
	return q.store.GetSection(ctx, sectionID)
}

// ListDocumentsBySection returns cached documents for a section.
func (q *QueryService) ListDocumentsBySection(ctx context.Context, sectionID string) ([]model.LessonDocument, error) {
	return q.store.ListDocumentsBySection(ctx, sectionID)
}

// GetDocument fetches a single cached lesson document by ID.
func (q *QueryService) GetDocument(ctx context.Context, documentID string) (*model.LessonDocument, error) {
	return q.store.GetDocument(ctx, documentID)
}

// ReadDocumentContent fetches document metadata and its cached binary payload
// from the configured BlobStore.
func (q *QueryService) ReadDocumentContent(ctx context.Context, documentID string) (*model.LessonDocument, []byte, error) {
	doc, err := q.store.GetDocument(ctx, documentID)
	if err != nil {
		return nil, nil, err
	}
	if q.blobs == nil {
		return doc, nil, ErrBlobStoreNotConfigured
	}
	if strings.TrimSpace(doc.StorageKey) == "" {
		return doc, nil, fmt.Errorf("document %q has no cached blob: %w", documentID, model.ErrNotFound)
	}
	data, err := q.blobs.Get(ctx, doc.StorageKey)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return doc, nil, fmt.Errorf("document %q blob %q: %w", documentID, doc.StorageKey, model.ErrNotFound)
		}
		return doc, nil, fmt.Errorf("read document %q blob %q: %w", documentID, doc.StorageKey, err)
	}
	return doc, data, nil
}

// ListAssessmentsByCourse returns cached assessments for a course.
func (q *QueryService) ListAssessmentsByCourse(ctx context.Context, courseID string) ([]model.Assessment, error) {
	return q.store.ListAssessmentsByCourse(ctx, courseID)
}

// ListUpcomingAssessments returns pending/late assessments due at or after since.
// If since is zero, time.Now().UTC() is used.
func (q *QueryService) ListUpcomingAssessments(ctx context.Context, since time.Time, limit int) ([]model.Assessment, error) {
	if since.IsZero() {
		since = time.Now().UTC()
	}
	return q.store.ListUpcomingAssessments(ctx, since, limit)
}

// GetAssessment fetches a single cached assessment by ID.
func (q *QueryService) GetAssessment(ctx context.Context, assessmentID string) (*model.Assessment, error) {
	return q.store.GetAssessment(ctx, assessmentID)
}

// Search searches cached LMS entities matching query.
func (q *QueryService) Search(ctx context.Context, query string, limit int) (model.SearchResults, error) {
	return q.store.Search(ctx, query, limit)
}

// LatestScrapeRun returns the most recent scrape run record, or nil if none exist.
func (q *QueryService) LatestScrapeRun(ctx context.Context) (*model.ScrapeRun, error) {
	return q.store.LatestScrapeRun(ctx)
}

// ListScrapeRuns returns recent scrape run records ordered newest-first.
func (q *QueryService) ListScrapeRuns(ctx context.Context, limit int) ([]model.ScrapeRun, error) {
	return q.store.ListScrapeRuns(ctx, limit)
}

// GetSyncStatus returns the latest scrape run status along with degraded-state
// diagnostics (such as expired NEO LMS sessions or required password changes)
// while keeping CacheAvailable=true when the database cache is readable.
func (q *QueryService) GetSyncStatus(ctx context.Context) (model.SyncStatus, error) {
	latest, err := q.store.LatestScrapeRun(ctx)
	if err != nil {
		return model.SyncStatus{}, err
	}

	status := model.SyncStatus{
		LatestRun:      latest,
		CacheAvailable: true,
	}

	if latest == nil {
		return status, nil
	}

	if latest.Status == model.ScrapeRunStatusError || latest.Status == model.ScrapeRunStatusPartial {
		reason, action := classifyDegradedRun(latest.Status, latest.ErrorText)
		if reason != "" {
			status.Degraded = true
			status.DegradedReason = reason
			status.ActionRequired = action
		}
	}

	return status, nil
}

func classifyDegradedRun(runStatus model.ScrapeRunStatus, errText string) (reason, action string) {
	lower := strings.ToLower(strings.TrimSpace(errText))
	if lower != "" {
		switch {
		case strings.Contains(lower, "change_password") ||
			strings.Contains(lower, "password change") ||
			strings.Contains(lower, "password expired") ||
			strings.Contains(lower, "must change your password"):
			return "password_change_required",
				"Update your NEO LMS password and re-authenticate with 'neolms login --headed --fresh' (or update NEO_PASSWORD in .env)."

		case strings.Contains(lower, "session expired") ||
			strings.Contains(lower, "session is invalid or expired") ||
			strings.Contains(lower, strings.ToLower(scraper.ErrSessionExpired.Error())) ||
			strings.Contains(lower, "no saved session") ||
			strings.Contains(lower, strings.ToLower(scraper.ErrNoSavedSession.Error())) ||
			strings.Contains(lower, "/site/not_logged_in") ||
			strings.Contains(lower, "not logged in"):
			return "session_expired",
				"Re-authenticate with 'neolms login --headed --fresh' (or configure NEO_USERID and NEO_PASSWORD for automatic headless login)."
		}
	}

	if runStatus == model.ScrapeRunStatusError {
		return "scrape_error", "Inspect the latest scrape run error_text and retry sync."
	}
	return "", ""
}
