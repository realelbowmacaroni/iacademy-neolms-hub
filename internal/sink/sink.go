package sink

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/model"
)

// ErrPartialSync is returned (wrapped) by SyncSink.Sync when one or more
// entities failed to sync while the sink continued processing unaffected entities.
var ErrPartialSync = errors.New("partial sync failure")

// ErrAmbiguousMatch is returned when pre-create Notion database reconciliation
// finds more than one matching page and fails closed to prevent duplicates.
var ErrAmbiguousMatch = errors.New("ambiguous notion page match")

// ErrSchemaPreflightFailed is returned when a target Study Hub database fails
// preflight schema validation (e.g. missing required NEO ID rich_text property).
var ErrSchemaPreflightFailed = errors.New("notion schema preflight failed")

// ErrDuplicatePageMapping is returned when two distinct NEO entities would map
// to the same Notion page ID.
var ErrDuplicatePageMapping = errors.New("notion page already mapped to another entity")

// SyncSink is the pluggable downstream target interface invoked by SyncService
// after a scraped snapshot has been committed to PostgreSQL.
type SyncSink interface {
	// Name returns a short identifier for this sink (e.g. "studyhub", "none").
	Name() string
	// Sync reconciles the canonical snapshot and diff against the downstream target.
	// Implementations must be idempotent and report per-entity errors in SyncReport.
	Sync(ctx context.Context, snap model.Snapshot, diff model.SnapshotDiff) (SyncReport, error)
}

// DocumentUploadStore is an optional persistence interface (satisfied by
// PostgresRepo when wired) for caching Notion File Upload IDs on lesson_documents
// so retries and subsequent syncs never duplicate file uploads.
type DocumentUploadStore interface {
	SetDocumentNotionFileUploadID(ctx context.Context, documentID, uploadID string) error
	GetDocumentNotionFileUploadID(ctx context.Context, documentID string) (string, error)
}

// EntityError records a per-entity failure during a sink run so callers can
// distinguish partial failures from fatal errors and continue unaffected entities.
type EntityError struct {
	EntityType model.EntityType `json:"entity_type"`
	EntityID   string           `json:"entity_id"`
	Operation  string           `json:"operation"`
	Err        string           `json:"error"`
}

// SyncReport summarizes the concrete work performed by a SyncSink.Sync run.
type SyncReport struct {
	SinkName string `json:"sink_name"`

	CoursesCreated int `json:"courses_created"`
	CoursesUpdated int `json:"courses_updated"`
	CoursesSkipped int `json:"courses_skipped"`

	AssessmentsCreated int `json:"assessments_created"`
	AssessmentsUpdated int `json:"assessments_updated"`
	AssessmentsSkipped int `json:"assessments_skipped"`

	NotesCreated int `json:"notes_created"`
	NotesUpdated int `json:"notes_updated"`
	NotesSkipped int `json:"notes_skipped"`

	FilesUploaded int `json:"files_uploaded"`
	FilesReused   int `json:"files_reused"`
	FilesFallback int `json:"files_fallback"`

	Errors []EntityError `json:"errors,omitempty"`
}

// HasErrors reports whether any per-entity errors occurred during the sink run.
func (r SyncReport) HasErrors() bool {
	return len(r.Errors) > 0
}

// TotalSucceeded returns the total count of created or updated downstream entities.
func (r SyncReport) TotalSucceeded() int {
	return r.CoursesCreated + r.CoursesUpdated +
		r.AssessmentsCreated + r.AssessmentsUpdated +
		r.NotesCreated + r.NotesUpdated
}

// ErrorSummary returns a concise human-readable summary of all entity errors,
// or an empty string if no errors occurred.
func (r SyncReport) ErrorSummary() string {
	if len(r.Errors) == 0 {
		return ""
	}
	parts := make([]string, 0, len(r.Errors))
	for _, e := range r.Errors {
		parts = append(parts, fmt.Sprintf("%s/%s (%s): %s", e.EntityType, e.EntityID, e.Operation, e.Err))
	}
	return strings.Join(parts, "; ")
}

// NoopSink is a no-op SyncSink used when SINK_TYPE=none.
type NoopSink struct{}

var _ SyncSink = (*NoopSink)(nil)

// NewNoopSink constructs a NoopSink.
func NewNoopSink() *NoopSink {
	return &NoopSink{}
}

// Name returns "none".
func (n *NoopSink) Name() string {
	return "none"
}

// Sync is a no-op that returns an empty SyncReport and nil error.
func (n *NoopSink) Sync(_ context.Context, _ model.Snapshot, _ model.SnapshotDiff) (SyncReport, error) {
	return SyncReport{SinkName: "none"}, nil
}
