-- 001_initial_schema.sql
-- Initial PostgreSQL 16 schema for iacademy-neolms-hub (MADR 0001).

CREATE TABLE IF NOT EXISTS courses (
    id              TEXT PRIMARY KEY,
    raw_title       TEXT NOT NULL,
    code            TEXT NOT NULL DEFAULT '',
    term            TEXT NOT NULL DEFAULT '',
    schedule        TEXT NOT NULL DEFAULT '',
    url             TEXT NOT NULL,
    is_active       BOOLEAN NOT NULL DEFAULT TRUE,
    content_hash    TEXT NOT NULL DEFAULT '',
    raw_json        JSONB,
    first_seen_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_scraped_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS lessons (
    id              TEXT PRIMARY KEY,
    course_id       TEXT NOT NULL REFERENCES courses(id) ON DELETE CASCADE,
    title           TEXT NOT NULL,
    position        INTEGER NOT NULL DEFAULT 0,
    date_label      TEXT NOT NULL DEFAULT '',
    section_count   INTEGER NOT NULL DEFAULT 0,
    url             TEXT NOT NULL,
    content_hash    TEXT NOT NULL DEFAULT '',
    raw_json        JSONB,
    first_seen_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_scraped_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_lessons_course_pos ON lessons(course_id, position);

CREATE TABLE IF NOT EXISTS lesson_sections (
    id                      TEXT PRIMARY KEY,
    lesson_id               TEXT NOT NULL REFERENCES lessons(id) ON DELETE CASCADE,
    title                   TEXT NOT NULL,
    position                INTEGER NOT NULL DEFAULT 0,
    url                     TEXT NOT NULL,
    content_kind            TEXT NOT NULL DEFAULT 'html',
    linked_assessment_id    TEXT NOT NULL DEFAULT '',
    body_markdown           TEXT NOT NULL DEFAULT '',
    links_json              JSONB NOT NULL DEFAULT '[]'::jsonb,
    cover_image_url         TEXT NOT NULL DEFAULT '',
    cover_image_storage_key TEXT NOT NULL DEFAULT '',
    content_hash            TEXT NOT NULL DEFAULT '',
    raw_json                JSONB,
    first_seen_at           TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_scraped_at         TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_lesson_sections_lesson_pos ON lesson_sections(lesson_id, position);

CREATE TABLE IF NOT EXISTS lesson_documents (
    id                    TEXT PRIMARY KEY,
    section_id            TEXT NOT NULL REFERENCES lesson_sections(id) ON DELETE CASCADE,
    neo_file_id           TEXT NOT NULL DEFAULT '',
    filename              TEXT NOT NULL,
    source                TEXT NOT NULL,
    source_url            TEXT NOT NULL,
    page_count            INTEGER,
    storage_key           TEXT NOT NULL DEFAULT '',
    size_bytes            BIGINT NOT NULL DEFAULT 0,
    sha256                TEXT NOT NULL DEFAULT '',
    notion_file_upload_id TEXT NOT NULL DEFAULT '',
    discovered_at         TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_lesson_documents_section ON lesson_documents(section_id);
CREATE INDEX IF NOT EXISTS idx_lesson_documents_sha256 ON lesson_documents(sha256) WHERE sha256 <> '';

CREATE TABLE IF NOT EXISTS assessments (
    id                   TEXT PRIMARY KEY,
    course_id            TEXT NOT NULL REFERENCES courses(id) ON DELETE CASCADE,
    lesson_id            TEXT NOT NULL DEFAULT '',
    kind                 TEXT NOT NULL,
    category             TEXT NOT NULL DEFAULT '',
    title                TEXT NOT NULL,
    description_markdown TEXT NOT NULL DEFAULT '',
    url                  TEXT NOT NULL,
    opens_at             TIMESTAMPTZ,
    opens_raw            TEXT NOT NULL DEFAULT '',
    due_at               TIMESTAMPTZ,
    due_raw              TEXT NOT NULL DEFAULT '',
    due_has_time         BOOLEAN NOT NULL DEFAULT FALSE,
    timer_minutes        INTEGER,
    submission_status    TEXT NOT NULL DEFAULT 'pending',
    submitted_raw        TEXT NOT NULL DEFAULT '',
    content_hash         TEXT NOT NULL DEFAULT '',
    raw_json             JSONB,
    first_seen_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_scraped_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_assessments_course_status ON assessments(course_id, submission_status);
CREATE INDEX IF NOT EXISTS idx_assessments_due_at ON assessments(due_at) WHERE due_at IS NOT NULL;

CREATE TABLE IF NOT EXISTS notion_sync_map (
    entity_type        TEXT NOT NULL,
    entity_id          TEXT NOT NULL,
    notion_page_id     TEXT NOT NULL,
    notion_database_id TEXT NOT NULL,
    last_synced_hash   TEXT NOT NULL DEFAULT '',
    last_synced_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    sync_status        TEXT NOT NULL DEFAULT 'synced',
    last_error         TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (entity_type, entity_id)
);

CREATE INDEX IF NOT EXISTS idx_notion_sync_map_status ON notion_sync_map(sync_status);

CREATE TABLE IF NOT EXISTS scrape_runs (
    id           BIGSERIAL PRIMARY KEY,
    trigger      TEXT NOT NULL,
    started_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    finished_at  TIMESTAMPTZ,
    status       TEXT NOT NULL DEFAULT 'running',
    summary_json JSONB,
    error_text   TEXT NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_scrape_runs_started_at ON scrape_runs(started_at DESC);
