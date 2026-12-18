# Open Decisions

Unresolved engineering questions surfaced during Blocks 1–2. Promote settled items into `docs/decisions/` ADRs as later blocks land.

- **Splitting `internal/scraper/lessons.go`:** *(Resolved in Block 3)* Extracted shared `HTMLToMarkdown` + helpers into `internal/scraper/html_markdown.go` once `assessments.go` became its second caller; FlowPaper capture helpers remain in `lessons.go`.
- **Layer 2 orchestration boundary (`cmd/neolms/main.go`):** *(Resolved in Block 3)* Introduced `internal/service/sync_service.go` (`SyncService` with mutex + `DiffEngine`) and routed `sync-once` through it; Block 4 will inject `PostgresRepo` for persistent hash storage.
- **Session expiry & `/change_password` redirects (`internal/scraper/auth.go`, `lessons.go`):** How should `/status` and MCP `get_sync_status` surface `ErrSessionExpired` and `ErrPasswordChangeRequired` (e.g., degraded status + actionable message) while preserving the last good Postgres cache untouched?
- **Active vs. completed course discovery (`internal/scraper/courses.go`):** Keep default syncs active-only via `#user-menu` and rely on `--course=<id>` for archived classes, or add an opt-in `--include-completed` / `--list-completed` flag backed by `POST /class_lists_widget/completed`?
- **Filtering non-course NEO entries before Notion sync:** Before `StudyHubNotionSink` auto-creates `learning topics` pages, should non-course entries (manuals, program hubs) be filtered by an active-term regex (`Term\d+-SY\d+-\d+`), an explicit allowlist/denylist in config, or both?
- **Notion File Upload size cap (`internal/repository/blob_store.go` + Block 5 sink):** What should the fallback be when a downloaded FlowPaper PDF exceeds the Notion workspace's per-file upload limit — link to a Tailscale-only internal download URL, store metadata + filename only, or skip the attachment with a warning in `notion_sync_map`?
- **Testing older lessons without hitting live NEO in CI:** Standardize on sanitized golden HTML fixtures (`testdata/`) + `httptest.NewServer` for `ChromeScraper` tests, plus an optional gitignored `--dump-json` flag for inspecting real snapshots locally?
