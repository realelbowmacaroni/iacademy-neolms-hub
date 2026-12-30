package repository

import (
	"context"
	"time"

	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/model"
)

// SyncStore is the narrow persistence boundary required by Layer 2 SyncService.
// Implementations must preserve the existing cache untouched when a scrape fails
// before SaveSnapshot is called, and SaveSnapshot must commit atomically.
type SyncStore interface {
	LoadEntityHashes(ctx context.Context) (map[model.EntityKey]string, error)
	SaveSnapshot(ctx context.Context, snap model.Snapshot) error
	StartScrapeRun(ctx context.Context, trigger model.ScrapeTrigger, startedAt time.Time) (int64, error)
	FinishScrapeRun(ctx context.Context, id int64, status model.ScrapeRunStatus, finishedAt time.Time, summary model.DiffSummary, errText string) error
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
