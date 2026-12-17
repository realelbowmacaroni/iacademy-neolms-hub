# 0001. Go Rewrite Architecture and System Design

- **Status:** Accepted
- **Date:** 2026-12-17
- **Deciders:** @realelbowmacaroni
- **Technical Story:** Ground-up rewrite of `iacademy-neolms-hub` from JavaScript to Go, grounded in live NEO LMS DOM/network inspection and live Notion `Study Hub` schema inspection.

---

## Context and Problem Statement

`iacademy-neolms-hub` started as a JavaScript prototype to extract course data from iACADEMY's NEO LMS. As requirements grew to include reliable scheduled scraping, FlowPaper PDF archival, non-destructive syncing into a personal Notion workspace (`Study Hub`), a private internal API, and a publicly reachable Model Context Protocol (`/mcp`) endpoint for remote AI clients, the original JS codebase became too rigid and brittle to maintain.

Live inspection of both upstream systems on 2026-12-17 surfaced concrete structural constraints that the Go architecture must handle as first-class concerns:

### Live NEO LMS Findings
- **Authentication & session check:** `GET /user_dashboard` redirects unauthenticated sessions to `/site/not_logged_in?from=%2Fuser_dashboard&log_in_required=true` with the homepage login modal open.
- **Course discovery (`#user-menu`):** `/enrolled_classes` returns `404`, and dashboard Swiper slides at index ≥ 6 render as empty `<div>` placeholders until scrolled. Reliable discovery must read `#user-menu` → `"Classes"` dropdown (`a[href="/student_class/show/<class_id>"]`). Course metadata (code, term, schedule) is packed into `h3.class_name` (e.g., `CS101-COURSE-Term2-SY25-26 (SAT-0900)`). Completed classes live behind `POST /class_lists_widget/completed`.
- **Two-level lessons and sections:** Lessons live at `/student_lessons/list/<class_id>` (`#blockView` → `a[href="/student_lesson/show/<class_id>?lesson_id=<lesson_id>"]`), and each lesson contains sections navigated via `a.sectionLink` (`/student_lesson/show/<class_id>?lesson_id=<id>&section_id=<sec_id>`). Some sections redirect directly to quiz or freeform assignment pages.
- **FlowPaper PDFs (not iframes):** Embedded PDFs are **not** served inside `<iframe>` elements. They are rendered onto `<canvas>` via FlowPaper + `pdf.worker.min.js` (Web Worker), configured by an inline `<script>` inside `.no-print > div.flowpaper_viewer_wrap.flowpaper_viewer_container`. Underlying file URLs use `/files/<id>/<name>?lmsauth=<token>` with short-lived expiring tokens, meaning PDFs and inline images must be captured and persisted locally (or uploaded to Notion) during the scrape rather than hotlinked.
- **Unified 4-type assessments:** `/student_assignments/list/<class_id>` (`table.assignmentsTable`) unifies all four assessment types (`dropbox`, `freeform`, `offline`, `quiz`), including linked lesson, category, Start, Due, Submitted, and Graded columns. Detail pages (`/student_{dropbox,freeform,offline,quiz}_assignment/show/<id>`) share common selectors (`#fixedSectionHeader h2`, `.leftColumn > .materialStyle`, `aside.rightColumn > .grading_fixed_col > .block`).
- **Year-less dates:** Nearly all NEO date strings omit the year (e.g., `"Start: Jun 13, 11:00 am"`, `"Due: May 2"`, `"Due: Jun 13, 2:30 pm"`). The domain layer must infer the year from the course's school-year token (`SY25-26`, `SY26-27`) or active term in `Asia/Manila` (`+08:00`).
- **Read-only guard nuance:** To guarantee the scraper never mutates academic state (submissions, quiz answers, file uploads, comments, messages, enrollments), mutating `POST`/`PUT`/`PATCH`/`DELETE` requests must be aborted at the browser layer—while explicitly allowlisting read-only widget `POST` endpoints (`POST /user_to_do_widget/*`, `POST /class_lists_widget/*`).

### Live Notion `Study Hub` Findings
- The workspace is built around three interconnected source databases, configured via environment variables:
  - `learning topics` (`NOTION_LEARNING_TOPICS_DB_ID`)
  - `school planner` (`NOTION_SCHOOL_PLANNER_DB_ID`)
  - `notes` (`NOTION_NOTES_DB_ID`)
- The `Active Term` gallery tab filters on `Semester == "SM 2"` (options: `SM 1`, `SM 2`, `Self Study`), requiring config-driven term mapping (`Term2` → `SM 2`).
- `learning topics` has a native page template (`NOTION_COURSE_TEMPLATE_ID`) that automatically duplicates self-filtered inline views (`school planner` and `notes`) onto newly created course pages via `POST /v1/pages` when `template` is passed without `children`.
- Every database mixes LMS-derived fields with manually curated user fields (`Done?`, `color code`, `Tags`, `next review`, `Module`, `Self Study`, custom covers, and manual page body notes) that must never be clobbered by sync runs.

---

## Decision Drivers

1. **Read-only safety:** Scraping must never accidentally submit assignments, start/answer quizzes, upload files, or modify enrollments on NEO LMS.
2. **Non-destructive Notion sync:** Syncs must preserve all manual user edits, checkboxes, tags, review schedules, and personal notes in `Study Hub`.
3. **Network isolation (Tailscale vs. Cloudflare Tunnel):** Internal HTTP APIs and PostgreSQL must remain strictly private on Tailscale; only `/mcp` may be exposed publicly through Cloudflare Tunnel with strong authentication.
4. **Low maintenance on Proxmox VM:** Single-binary Go deployment with Docker Compose, predictable resource usage, zero external object-storage dependencies, and hands-off CI/CD deploys.
5. **Swappable scraper & sink boundaries:** Browser automation libraries and downstream sync targets (e.g., `StudyHubNotionSink` vs. webhooks or custom templates) must sit behind clean Go interfaces so they can be replaced or extended without rewriting core domain or application logic.

---

## Considered Options

### 1. Repository Strategy

* **Option A (Chosen): In-place single Go module (`v0-js-archive` tag, `go-borrow-api` layout)**
  - Tag the existing JS `HEAD` as `v0-js-archive`, then rewrite `iacademy-neolms-hub` in-place as a single Go module following the proven `go-borrow-api` directory structure (`cmd/`, `internal/`, `sql/`, `docs/decisions/`, `bruno/`).
  - *Pros:* Preserves repository URL, git history, and issue/CI setup; zero multi-module `go.work` overhead; Go's `internal/` package visibility enforces layer boundaries cleanly; matches personal conventions from `go-borrow-api`.
  - *Cons:* Requires archiving the JS prototype via a git tag rather than keeping both stacks side-by-side on `main`.
* **Option B: Multi-module monorepo**
  - Split scraper, API, MCP server, and Notion sink into separate `go.mod` modules.
  - *Pros:* Independent versioning per component.
  - *Cons:* Unnecessary versioning, `go.work`, and Docker build complexity for a single-binary personal service with one maintainer.
* **Option C: Fresh repository**
  - Create a brand-new GitHub repository for the Go rewrite.
  - *Pros:* Clean git history from commit 1.
  - *Cons:* Splits project history and requires re-creating repo settings, secrets, and GHCR package links.

---

### 2. Backend Architecture & Sync Sink Abstraction

* **Option A (Chosen): 4-Layer Separation (Transport, Application, Domain, Data Access) + pluggable `SyncSink`**
  - Strictly separate `handler`/`middleware` (Transport) → `service` (Application) → `model` (Domain) → `repository`/`scraper`/`sink` (Data Access). Define a small `SyncSink` interface (`SINK_TYPE=studyhub | webhook | none`) with `StudyHubNotionSink` as the default concrete implementation.
  - *Pros:* Transport (HTTP, `/mcp`, CLI/cron) and Data Access (Postgres, Chromium scraper, Notion sink) are independently testable and hot-swappable; third-party users can consume canonical `/api/v1/*` or `/mcp` endpoints or implement `SyncSink` without touching `StudyHubNotionSink`; avoids the fragility of a generic YAML-mapping Notion DSL.
  - *Cons:* More packages and explicit DTO/domain mapping boilerplate compared to a flat script.
* **Option B: Flat service architecture (HTTP/SQL/Notion coupled in handlers)**
  - *Pros:* Faster initial scaffolding with fewer files.
  - *Cons:* Cannot reuse orchestration across CLI (`sync-once`), cron scheduler, internal HTTP (`POST /refresh`), and `/mcp`; hard to unit-test hash diffing, date parsing, or read-only rules in isolation.
* **Option C: Generic YAML-driven Notion mapping DSL**
  - *Pros:* Configurable via YAML for arbitrary Notion schemas.
  - *Cons:* Real Notion templates rely on custom relations, formulas, gallery filters, and `template_id` behaviors that turn generic DSLs into brittle, over-engineered abstractions.

---

### 3. Browser Automation Library

* **Option A (Chosen): `chromedp` behind a `Scraper` interface (with `go-rod` as drop-in fallback)**
  - Use pure-Go `chromedp` driving system Chromium, isolated behind an `internal/scraper/` `Scraper` interface.
  - *Pros:* Pure Go with no Node.js or Playwright driver binary sidecar; lightweight Docker image using system Chromium; full CDP network interception for `ReadOnlyPolicy` and FlowPaper PDF capture; interface boundary makes switching to `go-rod` a localized change if needed.
  - *Cons:* `chromedp`'s context/action API is slightly more verbose than `go-rod` or Playwright for complex waits.
* **Option B: `playwright-go`**
  - *Pros:* Ergonomic auto-waiting APIs and familiar selector syntax.
  - *Cons:* Bundles a heavy Node.js Playwright driver alongside browser binaries, inflating container size, memory footprint, and image build/maintenance overhead on a Proxmox VM.

---

### 4. PDF & Binary Asset Storage

* **Option A (Chosen): Plain Docker volume (`/data/pdfs`, content-addressed by `sha256`)**
  - Store downloaded FlowPaper PDFs and inline images on a local Docker volume mounted at `/data/pdfs`, deduplicated by `sha256` hash and indexed in `lesson_documents`.
  - *Pros:* Zero external service dependencies, zero egress/API costs, instant local reads when uploading to Notion's File Upload API, and keeps Cloudflare R2 free-tier quota available for other projects.
  - *Cons:* Tied to the Proxmox VM's local disk (mitigated by Proxmox VM backups and the ability to swap `BlobStore` behind its storage key abstraction later).
* **Option B: Cloudflare R2 or self-hosted MinIO**
  - *Pros:* S3-compatible object storage; decoupled from host disk.
  - *Cons:* Unnecessary operational overhead (MinIO container + credentials) or external bucket quota consumption (R2) for a small personal archive of course PDFs.

---

### 5. Notion Sync Design (`StudyHubNotionSink`)

* **Option A (Chosen): Purpose-built `StudyHubNotionSink` with `template_id` auto-creation, curated covers, per-section `notes`, and `school planner` Calendar mapping**
  - **Courses (`learning topics`):** Auto-create active-term courses (matching `Term\d+-SY\d+-\d+`, skipping non-course entries like `Operation Manual` / `GCH`) using Notion's native `template_id` (`NOTION_COURSE_TEMPLATE_ID`) so inline `school planner` and `notes` views are duplicated automatically. Map `Semester` via config (`Term2` → `SM 2`) and assign a **curated public-domain cover image** (e.g., Wikimedia/NASA — never AI-generated).
  - **Assessments (`school planner`):** Map assignments and quizzes with exact `Due Date` semantics (`is_datetime: 0` for date-only deadlines, `is_datetime: 1` in `+08:00` for timed deadlines, and `start → end` ranges for quiz windows) so `~/today` and **Notion Calendar** auto-populate. Auto-check `Done?` when NEO reports submitted, but never uncheck it.
  - **Lesson Sections (`notes`):** Create **one `notes` page per Lesson Section**, uploading the section's inline image via the Notion File Upload API as the page cover (preventing broken Gallery view thumbnails when NEO's `?lmsauth=` token expires) and attaching the PDF block (with a fallback link if over Notion's plan file-size cap).
  - *Pros:* Zero manual class setup per term; preserves all user-owned properties (`Tags`, `next review`, `color code`, `Module`, `Self Study`, manual notes); Notion Calendar works out of the box; Gallery covers never rot.
  - *Cons:* Tightly tailored to the `Study Hub` schema (mitigated by the pluggable `SyncSink` interface).
* **Option B: One `notes` page per Lesson (aggregating all sections) + manual course creation**
  - *Pros:* Fewer Notion pages created per course.
  - *Cons:* Long, cluttered pages that break per-section review tagging (`Tags`, `next review`), lose per-section Gallery covers, and require manual setup every term.

---

### 6. MCP Authentication over Cloudflare Tunnel

* **Option A (Chosen): OAuth 2.1 + PKCE on `/mcp` (with Tailscale-only internal API & Postgres)**
  - Expose only `/mcp` publicly through `cloudflared` using Streamable HTTP transport protected by OAuth 2.1 + PKCE and rate limiting. Keep the internal HTTP API (`:3031`) and PostgreSQL strictly inside Tailscale.
  - *Pros:* Standards-compliant authentication required by remote web MCP clients (Claude.ai, ChatGPT, Dot, etc.); short-lived scoped tokens; minimal public attack surface since internal admin/sync endpoints and the database are never routed through Cloudflare Tunnel.
  - *Cons:* More implementation effort than checking a single static header (requires OAuth metadata discovery, PKCE authorization flow, and token issuance/validation).
* **Option B: Static Bearer token**
  - *Pros:* Trivial middleware implementation.
  - *Cons:* Incompatible with remote web MCP connectors that require OAuth 2.1 + PKCE, and weaker security posture for a publicly exposed endpoint (long-lived shared secret with no standard rotation flow).

---

### 7. Proxmox Hosting & Auto-Deploy Strategy

* **Hosting — Option A (Chosen): Debian VM on Proxmox**
  - *Pros:* Full kernel isolation for Docker and headless Chromium (no unprivileged LXC cgroup/AppArmor/seccomp friction with Chromium sandboxing or Docker overlayfs); clean VM snapshots and backups.
  - *Cons:* Slightly higher RAM/CPU overhead than an LXC container.
* **Hosting — Option B: Proxmox LXC container**
  - *Pros:* Lower baseline memory footprint.
  - *Cons:* Running Docker-in-LXC alongside headless Chromium frequently hits nesting, AppArmor, and `/dev/shm` quirks.
* **Auto-Deploy — Option A (Chosen): Push-based GitHub Actions → GHCR → ephemeral Tailscale SSH**
  - On push to `main`, GitHub Actions runs `go test`, builds and pushes the multi-stage Docker image (Go binary + Chromium) to GHCR, connects via ephemeral Tailscale SSH, and executes `docker compose pull && docker compose up -d`.
  - *Pros:* Deterministic, observable deploys tied directly to CI pass/fail; no long-lived SSH keys or open public SSH port; free and unlimited on public repos (and 2,000 free Linux minutes/month if made private).
  - *Cons:* Requires configuring a Tailscale OAuth client / ephemeral auth key in GitHub Actions secrets.
* **Auto-Deploy — Option B: Pull-based Watchtower**
  - *Pros:* No CI SSH step needed.
  - *Cons:* Polling delay, harder to correlate deploy failures with specific commits, and grants a background container broad access to the host Docker socket.

---

## Decision Outcome

We will rewrite `iacademy-neolms-hub` in-place (after tagging the JS prototype as `v0-js-archive`) as a **single Go module** using **4-layer separation** (`Transport → Application → Domain → Data Access`), `chromedp` behind a `Scraper` interface, local `sha256`-deduped PDF storage (`/data/pdfs`), PostgreSQL 16 (`pgxpool`), a pluggable `SyncSink` defaulting to `StudyHubNotionSink`, **OAuth 2.1 + PKCE** on the Cloudflare-Tunneled `/mcp` endpoint, and **push-based GitHub Actions + Tailscale SSH** deployment to a **Proxmox Debian VM**.

### System Architecture (4 Backend Layers)

```mermaid
flowchart TD
    CronCLI["Cron / CLI"]
    Tailscale["Tailscale (Private)"]
    CF["Cloudflare Tunnel (/mcp ONLY)"]

    subgraph Transport["1. Transport Layer"]
        Scheduler["Scheduler & CLI Runner"]
        InternalHTTP["Internal HTTP API (:3031)"]
        MCPServer["MCP Server (Scoped Auth)"]
    end

    subgraph App["2. Application Layer"]
        Orchestrator["SyncOrchestrator (Mutex + SyncSink)"]
        QuerySvc["QueryService (Cache Reads & Search)"]
    end

    subgraph Domain["3. Domain Layer"]
        DomainCore["Canonical Models · Hash/Diff · Asia/Manila DateParser · ReadOnlyPolicy"]
    end

    subgraph DataAccess["4. Data Access Layer"]
        NEOScraper["NEOScraper (Chromium + FlowPaper)"]
        BlobStore["BlobStore (sha256 PDFs)"]
        StudyHubSink["StudyHubNotionSink (SyncSink)"]
        PostgresRepo["PostgresRepo (pgxpool)"]
    end

    NEO["NEO LMS"]
    PDF[("PDF Volume (/data/pdfs)")]
    Notion["Notion: Study Hub"]
    PG[("PostgreSQL 16")]

    CronCLI --> Scheduler
    Tailscale --> InternalHTTP
    CF --> MCPServer

    Scheduler --> Orchestrator
    InternalHTTP -. "POST /refresh" .-> Orchestrator
    InternalHTTP --> QuerySvc
    MCPServer --> QuerySvc

    Orchestrator --> DomainCore
    DomainCore --> NEOScraper
    DomainCore --> BlobStore
    DomainCore --> StudyHubSink
    DomainCore --> PostgresRepo
    QuerySvc --> PostgresRepo

    NEOScraper --> NEO
    BlobStore --> PDF
    StudyHubSink --> Notion
    PostgresRepo --> PG
```

### PostgreSQL Data Model

```mermaid
erDiagram
    courses ||--o{ lessons : has
    lessons ||--o{ lesson_sections : contains
    lesson_sections ||--o{ lesson_documents : attaches
    courses ||--o{ assessments : has

    courses {
        text id PK "NEO class_id"
        text raw_title "e.g. CS101-COURSE-Term2-SY25-26"
        text code "parsed best-effort"
        text term "parsed e.g. Term2-SY25-26"
        text schedule "parsed e.g. SAT-0900"
        text url
        boolean is_active "enrolled vs completed"
        text content_hash
        jsonb raw_json
        timestamptz first_seen_at
        timestamptz last_scraped_at
    }

    lessons {
        text id PK "NEO lesson_id"
        text course_id FK
        text title "e.g. 1. Week 1 - 3"
        int position
        text date_label "e.g. May 9"
        int section_count
        text url
        text content_hash
        jsonb raw_json
        timestamptz first_seen_at
        timestamptz last_scraped_at
    }

    lesson_sections {
        text id PK "NEO section_id"
        text lesson_id FK
        text title
        int position
        text url
        text content_kind "html, flowpaper_pdf, video, assessment_link"
        text linked_assessment_id "nullable if redirect"
        text body_markdown
        jsonb links_json
        text content_hash
        jsonb raw_json
        timestamptz first_seen_at
        timestamptz last_scraped_at
    }

    lesson_documents {
        text id PK "hash of section_id + file_id_or_url"
        text section_id FK
        text neo_file_id "from /files/<id>/<name>"
        text filename
        text source "flowpaper_pdf, html_link, inline_file"
        text source_url "note: lmsauth token expires"
        int page_count "nullable, from FlowPaper"
        text storage_key "local volume path or R2 key"
        bigint size_bytes
        text sha256
        text notion_file_upload_id "nullable, once uploaded"
        timestamptz discovered_at
    }

    assessments {
        text id PK "NEO assessment_id"
        text course_id FK
        text lesson_id "nullable, if linked in table"
        text kind "dropbox, freeform, offline, quiz"
        text category "e.g. Performance Task, Exam"
        text title
        text description_markdown
        text url
        timestamptz opens_at "parsed Start in Asia/Manila"
        text opens_raw "e.g. Jun 13, 11:00 am"
        timestamptz due_at "parsed Due in Asia/Manila"
        text due_raw "e.g. May 2 or Jun 13, 2:30 pm"
        boolean due_has_time
        int timer_minutes "nullable, quizzes only"
        text submission_status "pending, submitted, completed, late, closed"
        text submitted_raw
        text content_hash
        jsonb raw_json
        timestamptz first_seen_at
        timestamptz last_scraped_at
    }

    notion_sync_map {
        text entity_type PK "course, lesson, section, assessment"
        text entity_id PK
        text notion_page_id
        text notion_database_id
        text last_synced_hash
        timestamptz last_synced_at
        text sync_status "synced or error"
        text last_error
    }

    scrape_runs {
        bigserial id PK
        text trigger "schedule, manual, mcp"
        timestamptz started_at
        timestamptz finished_at
        text status "running, ok, partial, error"
        jsonb summary_json
        text error_text
    }
```

---

## Consequences

### Positive
- **Safe, idempotent scraping:** `ReadOnlyPolicy` prevents accidental academic mutations on NEO LMS, while content hashing (`content_hash` + `notion_sync_map`) ensures only new or modified entities trigger Notion writes.
- **Zero-clobber Notion integration:** Strict separation between LMS-owned and user-owned properties protects manual study notes, review tags, and checkboxes, while `template_id` auto-creation and uploaded section covers eliminate manual term setup and expiring-token image rot.
- **Clean replaceability:** `Scraper`, `SyncSink`, `BlobStore`, and `PostgresRepo` sit behind narrow interfaces—allowing a switch from `chromedp` to `go-rod`, local disk to R2, or `StudyHubNotionSink` to another sink without touching core orchestration or domain logic.
- **Defense in depth:** Exposing only `/mcp` (with OAuth 2.1 + PKCE and rate limiting) via Cloudflare Tunnel keeps the internal HTTP API and PostgreSQL completely unreachable from the public internet.
- **Predictable operations:** A single Go binary + system Chromium container deployed via GitHub Actions + Tailscale SSH onto a Proxmox Debian VM keeps ongoing maintenance minimal.

### Negative / Trade-offs
- **Upfront boilerplate:** Strict 4-layer separation and OAuth 2.1 + PKCE add more files and initial implementation effort than a flat script with a static Bearer token.
- **Selector coupling to NEO LMS:** DOM and FlowPaper inline-script parsing remain inherently coupled to NEO LMS markup; UI changes on iACADEMY's LMS will require localized updates inside `internal/scraper/`.
- **Single-node local PDF storage:** Keeping PDFs on a local Docker volume (`/data/pdfs`) ties binary persistence to the Proxmox VM's disk backup strategy rather than replicated object storage.
- **Notion schema coupling in default sink:** `StudyHubNotionSink` encodes specific database IDs, property names, and `template_id` from `Study Hub` (configured via `NOTION_LEARNING_TOPICS_DB_ID`, `NOTION_SCHOOL_PLANNER_DB_ID`, `NOTION_NOTES_DB_ID`, and `NOTION_COURSE_TEMPLATE_ID`); schema renames in Notion require updating config or the sink handler.
