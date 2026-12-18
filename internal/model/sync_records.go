package model

import (
	"encoding/json"
	"time"
)

// ScrapeTrigger records what initiated a scrape_runs entry.
type ScrapeTrigger string

const (
	ScrapeTriggerManual   ScrapeTrigger = "manual"
	ScrapeTriggerSchedule ScrapeTrigger = "schedule"
	ScrapeTriggerMCP      ScrapeTrigger = "mcp"
)

// ScrapeRunStatus records the lifecycle outcome of a scrape run.
type ScrapeRunStatus string

const (
	ScrapeRunStatusRunning ScrapeRunStatus = "running"
	ScrapeRunStatusOK      ScrapeRunStatus = "ok"
	ScrapeRunStatusPartial ScrapeRunStatus = "partial"
	ScrapeRunStatusError   ScrapeRunStatus = "error"
)

// NotionSyncStatus records the sync state of a mapped Notion entity.
type NotionSyncStatus string

const (
	NotionSyncStatusSynced NotionSyncStatus = "synced"
	NotionSyncStatusError  NotionSyncStatus = "error"
)

// NotionSyncMapping links a canonical LMS entity to its Notion page & database.
type NotionSyncMapping struct {
	EntityType       EntityType       `json:"entity_type"`
	EntityID         string           `json:"entity_id"`
	NotionPageID     string           `json:"notion_page_id"`
	NotionDatabaseID string           `json:"notion_database_id"`
	LastSyncedHash   string           `json:"last_synced_hash"`
	LastSyncedAt     time.Time        `json:"last_synced_at"`
	SyncStatus       NotionSyncStatus `json:"sync_status"`
	LastError        string           `json:"last_error,omitempty"`
}

// ScrapeRun is an audit record stored in scrape_runs for every sync attempt.
type ScrapeRun struct {
	ID          int64           `json:"id"`
	Trigger     ScrapeTrigger   `json:"trigger"`
	StartedAt   time.Time       `json:"started_at"`
	FinishedAt  *time.Time      `json:"finished_at,omitempty"`
	Status      ScrapeRunStatus `json:"status"`
	SummaryJSON json.RawMessage `json:"summary_json,omitempty"`
	ErrorText   string          `json:"error_text,omitempty"`
}
