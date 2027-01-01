# iacademy-neolms-hub

A **read-only** Go service that scrapes course lessons, FlowPaper PDFs, and assessments from iACADEMY's NEO LMS into an unmodified PostgreSQL cache, syncs changes non-destructively to Notion via a pluggable `SyncSink`, and exposes a private internal HTTP API (Tailscale) plus a publicly reachable Model Context Protocol (`/mcp`) server over Cloudflare Tunnel.

> **Scope:** Courses, 2-level lessons/sections, FlowPaper PDFs/inline images, and all 4 assessment types (`dropbox`, `freeform`, `offline`, `quiz`). Grades and announcements are intentionally out of scope.
>
> **Legacy archive:** The original JavaScript/Node.js prototype is preserved at git tag [`v0-js-archive`](../../tree/v0-js-archive).

---

## Architecture (4 Backend Layers)

Organized strictly into **Transport → Application → Domain → Data Access**. Only `/mcp` is exposed publicly via Cloudflare Tunnel (with OAuth 2.1 + PKCE); the internal HTTP API and PostgreSQL stay private inside Tailscale.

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

---

## Repository Layout

```text
iacademy-neolms-hub/
├── cmd/neolms/              # Single Go binary: login | sync-once | serve
├── internal/
│   ├── config/              # Environment config loader & validation
│   ├── model/               # Canonical domain entities & ReadOnlyPolicy
│   ├── repository/          # Content-addressed local BlobStore (sha256)
│   └── scraper/             # Swappable Scraper interface + chromedp implementation
├── docs/
│   ├── decisions/           # Architecture Decision Records (MADR)
│   └── open_decisions.md    # Open engineering questions from active blocks
├── .env.example             # Configuration template (no secrets)
└── go.mod
```

### Build Progress

- [x] **Block 1 — Go skeleton & sign-in:** 4-layer module layout, `ReadOnlyPolicy`, `chromedp` session persistence, headless credential login & headed SSO `login`.
- [x] **Block 2 — Lessons & FlowPaper PDFs:** `#user-menu` course discovery, 2-level lessons → sections scraper, HTML-to-Markdown conversion, FlowPaper PDF & inline image capture to `sha256` `BlobStore`.
- [x] **Block 3 — Assessments & diffing:** Unified 4-type assessments scraper, year-inferring `Asia/Manila` date parser, `ContentHash` + `DiffEngine`.
- [x] **Block 4 — PostgreSQL cache:** Docker Compose + Postgres 16, SQL migrations, `PostgresRepo` (`pgxpool`), `scrape_runs` audit log.
- [x] **Block 5 — Notion `StudyHubNotionSink`:** Non-destructive sync (`learning topics`, `school planner`, `notes`), `template_id` auto-creation, Notion File Upload API.
- [x] **Block 6 — Scheduler, HTTP API & `/mcp`:** Cron + mutex orchestration, Tailscale internal API, `/mcp` Streamable HTTP with OAuth 2.1 + PKCE + rate limiting.
- [ ] **Block 7 — Proxmox VM deployment:** Multi-stage Docker image (Go + Chromium), Docker Compose, GitHub Actions CI/CD → GHCR → ephemeral Tailscale SSH deploy, fail-closed `cloudflared` ingress (`/mcp` only), and deployment runbook ready; pending Proxmox VM cutover & pre-production real AI client verification.

---

## Quickstart & CLI Usage

### Prerequisites
- Go 1.27+
- A Chromium-based browser (`chromium`, `chromium-browser`, `google-chrome`, or `brave`) — if `CHROMIUM_BIN` in `.env` does not exist on disk, the scraper automatically falls back to probing these binaries on `PATH`.

### Setup

```bash
cp .env.example .env
# Edit .env with your NEO_USERID / NEO_PASSWORD (or leave blank to use --headed SSO login)
```

### Commands

```bash
# Sign in (reuses saved session in AUTH_FILE if still valid)
go run ./cmd/neolms login

# Sign in interactively via visible browser (e.g. Google SSO) or force a fresh login
go run ./cmd/neolms login --headed
go run ./cmd/neolms login --fresh

# Run a one-shot scrape of enrolled courses, lessons, sections, and FlowPaper PDFs
go run ./cmd/neolms sync-once

# Restrict a scrape to a single course ID and/or cap lessons per course
go run ./cmd/neolms sync-once --course=<class_id> --limit=<n>

# Apply PostgreSQL migrations
go run ./cmd/neolms migrate

# Start the internal HTTP API, optional /mcp server, and background scheduler
go run ./cmd/neolms serve

# Run the full test suite with race detector
go test -race ./...
```

### Internal HTTP API & `/mcp` Server (`neolms serve`)

`neolms serve` runs PostgreSQL migrations, starts the background sync scheduler (`SYNC_INTERVAL`, `SYNC_ON_STARTUP`), and serves:

- **Internal HTTP API (Tailscale / private):**
  - `GET /healthz`, `GET /status` (`/api/v1/status`), `POST /refresh` (`/api/v1/refresh`)
  - `GET /api/v1/courses`, `/api/v1/courses/{courseID}`, `/api/v1/courses/{courseID}/lessons`
  - `GET /api/v1/lessons/{lessonID}/sections`, `/api/v1/sections/{sectionID}/documents`, `/api/v1/documents/{documentID}/download`
  - `GET /api/v1/courses/{courseID}/assessments`, `/api/v1/assessments/upcoming`, `/api/v1/assessments/{assessmentID}`
  - `GET /api/v1/search?q=<query>&limit=<n>`
- **Public Streamable HTTP MCP + OAuth 2.1 + PKCE (`MCP_ENABLED=true`):**
  - Configure `MCP_PUBLIC_BASE_URL`, `MCP_OAUTH_APPROVAL_SECRET`, and `MCP_OAUTH_SIGNING_SECRET` (plus optional `MCP_OAUTH_ISSUER`, `MCP_OAUTH_TOKEN_TTL`, `MCP_RATE_LIMIT_RPM`) in `.env`.
  - Exposes RFC 9728/8414 discovery (`/.well-known/oauth-protected-resource`, `/.well-known/oauth-protected-resource/mcp`, `/.well-known/oauth-authorization-server`), Dynamic Client Registration (`POST /oauth/register`), PKCE `S256` consent (`GET`/`POST /oauth/authorize`), token exchange/refresh (`POST /oauth/token`), and Bearer-authenticated `/mcp` (`mcp:read` for read/search/status tools; `mcp:sync` for `trigger_sync`).

---

## Safety & Security

- **Strict Read-Only Policy:** `internal/model.ReadOnlyPolicy` intercepts browser traffic via CDP Fetch after login, aborting mutating `POST`/`PUT`/`PATCH`/`DELETE` requests (submissions, quiz answers, uploads, comments, messages, enrollments) while allowlisting read-only NEO widget `POST`s (`/user_to_do_widget/*`, `/class_lists_widget/*`) and read-only detail page routes.
- **File & Secret Hygiene:** Saved session cookies (`AUTH_FILE`) and downloaded blobs (`PDF_DIR`) are written atomically with `0600` file permissions. `.env`, `auth.json`, and `data/` are gitignored and never committed.
- **Network Isolation:** Internal HTTP endpoints (`:3031`) and PostgreSQL stay strictly inside Tailscale. Only `/mcp` is routed through Cloudflare Tunnel, protected by OAuth 2.1 + PKCE and rate limiting.

---

## Documentation

- [Proxmox VM Deployment Runbook](docs/deployment.md)
- [ADR 0001: Go Rewrite Architecture and System Design](docs/decisions/0001-go-rewrite-architecture.md)
- [Open Engineering Decisions](docs/open_decisions.md)
- Legacy JS prototype: git tag `v0-js-archive`
