# LMS Hub — Project Spec (Phase 0)

Monorepo for LMS scraping + cache + internal API + integrations.

## Packages
- `packages/core` — scraper + cache (SQLite) + internal REST API. Source of truth.
  Owns LMS auth/session + scraping + storage. Everything else talks to core's API.
- `packages/mcp-server` — thin wrapper over core API (stub in Phase 0).
- `packages/integrations/discord|notion|email` — stubs in Phase 0.
- `dashboard` — not built in v1.

## Data flow
```
[cron / manual / email trigger] -> core refresh -> diff
  -> no new items: stop
  -> new items: discord post -> notion upsert
```

## Core API
- `GET /status`, `GET /assessments`, `GET /notifications`, `GET /inbox`
- `POST /refresh` — scrape -> normalize -> store -> diff

## Run
- `npm install` (once at root, workspaces)
- `npm run scrape:todo`, `scrape:assignment`, `scrape:notifications`, `scrape:inbox`
- `npm run cycle` — full refresh/diff/notify/sync
- `npm run core:api` — internal API on 127.0.0.1:3031
