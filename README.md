# LMS Hub

Personal automation around a Node.js LMS webscraper. The LMS has no public API, so this pulls pending assessments, notifications, and inbox messages, keeps a shared cache as source of truth, and notifies only on changes.

## Goals

- Single source of truth ("the cache") for LMS state, updated on a schedule.
- New-item detection (diffing) so consumers only see changes, not full state every run.
- One flow: update cache → diff → if new → notify Discord → sync Notion.
- Email used narrowly: trigger a cache refresh or a Notion sync — not a full inbox client.
- Optional MCP server for conversational querying and as entry point for AI scaffolding.
- AI scaffolding drafts are never auto-submitted — a human always reviews and submits manually.

## Non-goals

- No auto-submission to the LMS, ever.
- No multi-user support — single-account personal tool.
- No dashboard in v1 — Discord + Notion cover visibility.

## Architecture

npm workspaces monorepo. Core owns LMS auth/session + scraping + storage. Everything else talks to core's API — never scrapes directly.

```text
lms-hub/
├── package.json                # workspaces root
├── PROJECT_SPEC.md
├── .env.example
├── packages/
│   ├── core/                   # scraper + cache + internal API (source of truth)
│   │   └── src/
│   │       ├── scraper/        # Playwright scraper
│   │       ├── cache/          # SQLite store + diff logic
│   │       ├── api/            # thin internal REST API
│   │       └── models/         # Assignment, Notification, Message schemas
│   ├── mcp-server/             # thin wrapper over core's API, exposes MCP tools
│   └── integrations/
│       ├── discord/            # bot/webhook, posts new items
│       ├── notion/             # upserts rows into Notion DB
│       └── email/              # inbound parser, triggers refresh / sync
└── scripts/
    └── run-cycle.js             # orchestrates: refresh cache -> diff -> notify -> sync
```

## Data Flow

```text
[cron / manual / email trigger]
        │
        ▼
  core: refresh cache ──> scrape LMS, normalize, write to store
        │
        ▼
  core: diff engine ──> compare new pull vs last known state
        │
        ├── no new items ──> stop
        │
        └── new items found
                │
                ▼
        integrations/discord: post new items
                │
                ▼
        integrations/notion: upsert new + changed items
```

`scripts/run-cycle.js` ties this together and is what the scheduler calls.

## Prerequisites

- Node 22+
- `npm install` once at repo root (npm workspaces)
- Playwright Chromium: `npx playwright install chromium` (Docker image already includes it)

## Setup

```bash
npm install
cp .env.example .env
# edit .env with your credentials
```

First login may need a visible browser (SSO/CAPTCHA):

```env
HEADLESS=false
```

This saves a session to `auth.json` for subsequent headless runs. `auth.json`, `.env`, and `output/` are git-ignored — never commit them.

## Usage

```bash
# single areas
npm run scrape:todo
npm run scrape:assignment
npm run scrape:notifications
npm run scrape:inbox

# full cycle: scrape -> normalize -> diff -> discord -> notion
npm run cycle

# scrape + diff only, skip notify/sync
npm run scrape:all

# internal API (default http://127.0.0.1:3031)
npm run core:api
```

Flags for `node scripts/run-cycle.js`:

- `--scrape-only` — refresh + diff, skip notify/sync
- `--skip-assignments` — skip assignment details step
- `--no-cache` — treat everything as new
- `--limit=N` / `--detail-limit=N` — cap list/detail loops
- `--help` — show help

## Core API

- `GET /status`
- `GET /assessments`, `GET /notifications`, `GET /inbox`
- `POST /refresh` — scrape → normalize → store → diff

## Docker (Proxmox / any Docker host)

```bash
docker compose up --build -d
docker compose run --rm core npm run cycle
```

Schedule every 30 min (host crontab):

```cron
*/30 * * * * cd /opt/lms-hub && docker compose run --rm core npm run cycle >> /var/log/lms-cycle.log 2>&1
```

## Config

See `.env.example` for all variables. Key ones:

| Var | Purpose | Default |
| --- | --- | --- |
| `NEO_USERID` / `NEO_PASSWORD` | LMS login | — |
| `HEADLESS` | `false` for first login | `true` |
| `CORE_API_PORT` / `CORE_API_URL` | Internal API | `3031` |
| `CACHE_PATH` | SQLite file | `./packages/core/data/cache.db` |
| `AUTH_FILE` | Saved session | `./auth.json` |
| `DISCORD_WEBHOOK_URL` | Cycle notifications | — |
| `NOTION_TOKEN` / `NOTION_DB_ID` | Notion sync | — |
