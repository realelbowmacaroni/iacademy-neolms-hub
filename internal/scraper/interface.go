package scraper

import (
	"context"
	"errors"
	"time"

	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/model"
)

// ErrNotImplemented is returned when a concrete Scraper backend has not been wired yet.
var ErrNotImplemented = errors.New("scraper backend not implemented")

// LoginOptions configures how Scraper.Login establishes and persists a NEO LMS session.
type LoginOptions struct {
	// Headed launches a visible browser window (used for manual SSO / Google login).
	Headed bool
	// Fresh forces a new login even if a valid saved session already exists in AUTH_FILE.
	Fresh bool
	// Timeout optionally overrides the default login wait timeout.
	Timeout time.Duration
}

// ScrapeOptions optionally scopes a scrape run.
type ScrapeOptions struct {
	// CourseID restricts scraping to a single NEO LMS class ID when non-empty.
	CourseID string
	// MaxCourses caps the number of courses scraped (0 = unlimited).
	MaxCourses int
	// MaxLessons caps the number of lessons scraped per course (0 = unlimited).
	MaxLessons int
	// MaxAssessments caps the number of assessments scraped per course (0 = unlimited).
	MaxAssessments int
	// SkipLessons omits lesson/section scraping when true.
	SkipLessons bool
	// SkipAssessments omits assessment/quiz scraping when true.
	SkipAssessments bool
}

// Scraper defines the swappable browser automation boundary for NEO LMS.
// Implementations (e.g., chromedp or go-rod) must enforce model.ReadOnlyPolicy
// for all post-login scraping traffic.
type Scraper interface {
	// VerifySession checks whether the persisted session (AUTH_FILE) is still valid.
	VerifySession(ctx context.Context) error
	// Login authenticates with NEO LMS and persists session cookies to AUTH_FILE.
	Login(ctx context.Context, opts LoginOptions) error
	// ScrapeLessons performs a read-only scrape of enrolled courses, lessons,
	// sections, inline assets, and FlowPaper PDFs.
	ScrapeLessons(ctx context.Context, opts ScrapeOptions) (model.Snapshot, error)
	// Scrape performs a scoped read-only scrape of courses, lessons, sections,
	// documents, and unified assessments in a single authenticated browser session.
	Scrape(ctx context.Context, opts ScrapeOptions) (model.Snapshot, error)
	// ScrapeAll performs a full read-only scrape of enrolled courses, lessons,
	// sections, documents, and assessments.
	ScrapeAll(ctx context.Context) (model.Snapshot, error)
}
