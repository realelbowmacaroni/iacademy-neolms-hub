package model

import (
	"errors"
	"time"
)

// ErrNotFound is returned when a requested entity or cached artifact does not exist.
var ErrNotFound = errors.New("not found")

// SearchResults groups cached LMS entities matching a search query.
type SearchResults struct {
	Query       string           `json:"query"`
	Courses     []Course         `json:"courses"`
	Lessons     []Lesson         `json:"lessons"`
	Sections    []LessonSection  `json:"sections"`
	Documents   []LessonDocument `json:"documents"`
	Assessments []Assessment     `json:"assessments"`
}

// Total returns the total number of matched entities across all categories.
func (r SearchResults) Total() int {
	return len(r.Courses) + len(r.Lessons) + len(r.Sections) + len(r.Documents) + len(r.Assessments)
}

// SyncStatus summarizes the latest scrape run and any degraded auth/session
// condition while preserving read availability of cached LMS data.
type SyncStatus struct {
	LatestRun      *ScrapeRun `json:"latest_run,omitempty"`
	Degraded       bool       `json:"degraded"`
	DegradedReason string     `json:"degraded_reason,omitempty"`
	ActionRequired string     `json:"action_required,omitempty"`
	CacheAvailable bool       `json:"cache_available"`
}

// SchedulerStatus describes the runtime state of the background sync scheduler.
type SchedulerStatus struct {
	Enabled   bool          `json:"enabled"`
	Interval  time.Duration `json:"interval"`
	Running   bool          `json:"running"`
	LastRunAt *time.Time    `json:"last_run_at,omitempty"`
	NextRunAt *time.Time    `json:"next_run_at,omitempty"`
	LastError string        `json:"last_error,omitempty"`
}
