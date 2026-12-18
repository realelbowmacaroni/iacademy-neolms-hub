package model

import (
	"encoding/json"
	"time"
)

// ContentKind classifies the primary content of a LessonSection.
type ContentKind string

const (
	ContentKindHTML           ContentKind = "html"
	ContentKindFlowPaperPDF   ContentKind = "flowpaper_pdf"
	ContentKindVideo          ContentKind = "video"
	ContentKindAssessmentLink ContentKind = "assessment_link"
)

// DocumentSource identifies where a LessonDocument was discovered.
type DocumentSource string

const (
	DocumentSourceFlowPaperPDF DocumentSource = "flowpaper_pdf"
	DocumentSourceHTMLLink     DocumentSource = "html_link"
	DocumentSourceInlineFile   DocumentSource = "inline_file"
	DocumentSourceInlineImage  DocumentSource = "inline_image"
)

// AssessmentKind identifies the NEO LMS assessment subtype.
type AssessmentKind string

const (
	AssessmentKindDropbox  AssessmentKind = "dropbox"
	AssessmentKindFreeform AssessmentKind = "freeform"
	AssessmentKindOffline  AssessmentKind = "offline"
	AssessmentKindQuiz     AssessmentKind = "quiz"
)

// SubmissionStatus represents the normalized student submission state.
type SubmissionStatus string

const (
	SubmissionStatusPending   SubmissionStatus = "pending"
	SubmissionStatusSubmitted SubmissionStatus = "submitted"
	SubmissionStatusCompleted SubmissionStatus = "completed"
	SubmissionStatusLate      SubmissionStatus = "late"
	SubmissionStatusClosed    SubmissionStatus = "closed"
)

// Link is a hyperlink extracted from lesson section HTML.
type Link struct {
	Text string `json:"text"`
	URL  string `json:"url"`
}

// Course is an enrolled or completed NEO LMS class.
type Course struct {
	ID            string          `json:"id"`
	RawTitle      string          `json:"raw_title"`
	Code          string          `json:"code,omitempty"`
	Term          string          `json:"term,omitempty"`
	Schedule      string          `json:"schedule,omitempty"`
	URL           string          `json:"url"`
	IsActive      bool            `json:"is_active"`
	ContentHash   string          `json:"content_hash,omitempty"`
	RawJSON       json.RawMessage `json:"raw_json,omitempty"`
	FirstSeenAt   time.Time       `json:"first_seen_at,omitempty"`
	LastScrapedAt time.Time       `json:"last_scraped_at,omitempty"`
}

// Lesson is a top-level lesson card under a Course.
type Lesson struct {
	ID            string          `json:"id"`
	CourseID      string          `json:"course_id"`
	Title         string          `json:"title"`
	Position      int             `json:"position"`
	DateLabel     string          `json:"date_label,omitempty"`
	SectionCount  int             `json:"section_count"`
	URL           string          `json:"url"`
	ContentHash   string          `json:"content_hash,omitempty"`
	RawJSON       json.RawMessage `json:"raw_json,omitempty"`
	FirstSeenAt   time.Time       `json:"first_seen_at,omitempty"`
	LastScrapedAt time.Time       `json:"last_scraped_at,omitempty"`
}

// LessonSection is a second-level section page within a Lesson.
type LessonSection struct {
	ID                   string          `json:"id"`
	LessonID             string          `json:"lesson_id"`
	Title                string          `json:"title"`
	Position             int             `json:"position"`
	URL                  string          `json:"url"`
	ContentKind          ContentKind     `json:"content_kind"`
	LinkedAssessmentID   string          `json:"linked_assessment_id,omitempty"`
	BodyMarkdown         string          `json:"body_markdown,omitempty"`
	Links                []Link          `json:"links,omitempty"`
	CoverImageURL        string          `json:"cover_image_url,omitempty"`
	CoverImageStorageKey string          `json:"cover_image_storage_key,omitempty"`
	ContentHash          string          `json:"content_hash,omitempty"`
	RawJSON              json.RawMessage `json:"raw_json,omitempty"`
	FirstSeenAt          time.Time       `json:"first_seen_at,omitempty"`
	LastScrapedAt        time.Time       `json:"last_scraped_at,omitempty"`
}

// LessonDocument is a file or embedded PDF attached to a LessonSection.
type LessonDocument struct {
	ID                 string         `json:"id"`
	SectionID          string         `json:"section_id"`
	NEOFileID          string         `json:"neo_file_id,omitempty"`
	Filename           string         `json:"filename"`
	Source             DocumentSource `json:"source"`
	SourceURL          string         `json:"source_url"`
	PageCount          *int           `json:"page_count,omitempty"`
	StorageKey         string         `json:"storage_key,omitempty"`
	SizeBytes          int64          `json:"size_bytes,omitempty"`
	SHA256             string         `json:"sha256,omitempty"`
	NotionFileUploadID string         `json:"notion_file_upload_id,omitempty"`
	DiscoveredAt       time.Time      `json:"discovered_at,omitempty"`
}

// Assessment is a unified NEO LMS dropbox, freeform, offline, or quiz task.
type Assessment struct {
	ID                  string           `json:"id"`
	CourseID            string           `json:"course_id"`
	LessonID            string           `json:"lesson_id,omitempty"`
	Kind                AssessmentKind   `json:"kind"`
	Category            string           `json:"category,omitempty"`
	Title               string           `json:"title"`
	DescriptionMarkdown string           `json:"description_markdown,omitempty"`
	URL                 string           `json:"url"`
	OpensAt             *time.Time       `json:"opens_at,omitempty"`
	OpensRaw            string           `json:"opens_raw,omitempty"`
	DueAt               *time.Time       `json:"due_at,omitempty"`
	DueRaw              string           `json:"due_raw,omitempty"`
	DueHasTime          bool             `json:"due_has_time"`
	TimerMinutes        *int             `json:"timer_minutes,omitempty"`
	SubmissionStatus    SubmissionStatus `json:"submission_status"`
	SubmittedRaw        string           `json:"submitted_raw,omitempty"`
	ContentHash         string           `json:"content_hash,omitempty"`
	RawJSON             json.RawMessage  `json:"raw_json,omitempty"`
	FirstSeenAt         time.Time        `json:"first_seen_at,omitempty"`
	LastScrapedAt       time.Time        `json:"last_scraped_at,omitempty"`
}

// Snapshot is the complete point-in-time output of a single scrape cycle.
type Snapshot struct {
	ScrapedAt   time.Time        `json:"scraped_at"`
	Courses     []Course         `json:"courses"`
	Lessons     []Lesson         `json:"lessons"`
	Sections    []LessonSection  `json:"sections"`
	Documents   []LessonDocument `json:"documents"`
	Assessments []Assessment     `json:"assessments"`
}
