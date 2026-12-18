# Open Decisions

Unresolved engineering questions surfaced during Blocks 1–3. Promote settled items into `docs/decisions/` ADRs as later blocks land.

## Open

- **Session expiry & `/change_password` redirects (`internal/scraper/auth.go`, `lessons.go`, `assessments.go`):** How should `/status` and MCP `get_sync_status` surface `ErrSessionExpired` and `ErrPasswordChangeRequired` (e.g., degraded status + actionable message) while preserving the last good Postgres cache untouched?
- **Active vs. completed course discovery (`internal/scraper/courses.go`):** Keep default syncs active-only via `#user-menu` and rely on `--course=<id>` for archived classes, or add an opt-in `--include-completed` / `--list-completed` flag backed by `POST /class_lists_widget/completed`? *(Note from Block 3 live check: `POST /class_lists_widget/completed` requires `X-Requested-With: XMLHttpRequest` + CSRF token and returns 20 courses per page; pagination behavior beyond page 1 is not yet verified.)*
- **Unsubmitted/pending assessment DOM spot-check (`internal/scraper/assessments.go`):** Block 3 verified submitted-ungraded (`Submitted=Yes, Graded=No` → `submitted`) and graded (`Submitted=Yes, Graded=Yes` → `completed`) pages live on NEO LMS; spot-check an unsubmitted/upcoming assessment page once active-term classes publish assignments to confirm whether any extra status badges appear.
- **Filtering non-course NEO entries before Notion sync:** Before `StudyHubNotionSink` auto-creates `learning topics` pages, should non-course entries (manuals, program hubs) be filtered by an active-term regex (`Term\d+-SY\d+-\d+`), an explicit allowlist/denylist in config, or both?
- **Notion File Upload size cap (`internal/repository/blob_store.go` + Block 5 sink):** What should the fallback be when a downloaded FlowPaper PDF exceeds the Notion workspace's per-file upload limit — link to a Tailscale-only internal download URL, store metadata + filename only, or skip the attachment with a warning in `notion_sync_map`?
- **Testing older lessons & assessments without hitting live NEO in CI:** Standardize on sanitized golden HTML fixtures (`testdata/`) + `httptest.NewServer` for `ChromeScraper` tests, plus an optional gitignored `--dump-json` flag for inspecting real snapshots locally?

## Resolved

- **Splitting `internal/scraper/lessons.go` (Block 3):** Extracted shared `HTMLToMarkdown` + helpers into `internal/scraper/html_markdown.go` once `assessments.go` became its second caller; FlowPaper capture helpers remain in `lessons.go`.
- **Layer 2 orchestration boundary (Block 3):** Introduced `internal/service/sync_service.go` (`SyncService` with `sync.Mutex` `TryLock()` + `DiffEngine`) and routed `cmd/neolms sync-once` through it; Block 4 will inject `PostgresRepo` for persistent hash storage.
- **`table.assignmentsTable` header alignment (Block 3):** Expanded `th.colSpan` (`Assessment` uses `colspan="2"` for icon + title cells) and added fallback extraction for `Category:` and `Completed:` from `aside.rightColumn .block`.
