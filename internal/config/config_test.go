package config

import (
	"path/filepath"
	"strings"
	"testing"
)

func clearNotionEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{
		"SINK_TYPE",
		"NOTION_TOKEN",
		"NOTION_API_BASE_URL",
		"NOTION_LEARNING_TOPICS_DB_ID",
		"NOTION_SCHOOL_PLANNER_DB_ID",
		"NOTION_NOTES_DB_ID",
		"NOTION_COURSE_TEMPLATE_ID",
		"NOTION_ACTIVE_SEMESTER",
		"NOTION_TERM_MAP",
		"NOTION_COURSE_ALLOWLIST",
		"NOTION_COURSE_DENYLIST",
		"NOTION_MAX_FILE_BYTES",
		"NOTION_FALLBACK_BASE_URL",
	} {
		t.Setenv(key, "")
	}
}

func TestLoadDefaultsWithoutNotionCreds(t *testing.T) {
	clearNotionEnv(t)

	cfg, err := Load(filepath.Join(t.TempDir(), "nonexistent.env"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.SinkType != "none" {
		t.Fatalf("SinkType = %q, want %q when NOTION_TOKEN unset", cfg.SinkType, "none")
	}
	if cfg.NotionAPIBaseURL != DefaultNotionAPIBaseURL {
		t.Fatalf("NotionAPIBaseURL = %q, want %q", cfg.NotionAPIBaseURL, DefaultNotionAPIBaseURL)
	}
	if cfg.NotionMaxFileBytes != DefaultNotionMaxFileBytes {
		t.Fatalf("NotionMaxFileBytes = %d, want %d", cfg.NotionMaxFileBytes, DefaultNotionMaxFileBytes)
	}
	if cfg.NotionTermMap["Term2"] != "SM 2" {
		t.Fatalf("NotionTermMap[Term2] = %q, want %q", cfg.NotionTermMap["Term2"], "SM 2")
	}
	if _, hasTerm3 := cfg.NotionTermMap["Term3"]; hasTerm3 {
		t.Fatalf("default NotionTermMap must not emit SM 3 (not a valid Study Hub Semester option): %v", cfg.NotionTermMap)
	}
	if err := cfg.ValidateFor("sync-once"); err != nil {
		t.Fatalf("ValidateFor(sync-once) without Notion creds failed: %v", err)
	}
}

func TestLoadDefaultsToStudyHubWhenNotionTokenSet(t *testing.T) {
	clearNotionEnv(t)
	t.Setenv("NOTION_TOKEN", "secret_test")
	t.Setenv("NOTION_LEARNING_TOPICS_DB_ID", "db-topics")
	t.Setenv("NOTION_SCHOOL_PLANNER_DB_ID", "db-planner")
	t.Setenv("NOTION_NOTES_DB_ID", "db-notes")
	t.Setenv("NOTION_COURSE_TEMPLATE_ID", "tmpl-course")
	t.Setenv("NOTION_API_BASE_URL", "http://127.0.0.1:9999/")
	t.Setenv("NOTION_MAX_FILE_BYTES", "5242880")
	t.Setenv("NOTION_TERM_MAP", "Term1=SM 1, Term2=SM 2")
	t.Setenv("NOTION_COURSE_ALLOWLIST", "CS101, IT202")
	t.Setenv("NOTION_COURSE_DENYLIST", "Operation Manual, GCH")
	t.Setenv("NOTION_FALLBACK_BASE_URL", "http://100.64.0.1:3031/files/")

	cfg, err := Load(filepath.Join(t.TempDir(), "nonexistent.env"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.SinkType != "studyhub" {
		t.Fatalf("SinkType = %q, want studyhub", cfg.SinkType)
	}
	if cfg.NotionAPIBaseURL != "http://127.0.0.1:9999" {
		t.Fatalf("NotionAPIBaseURL = %q, want trailing slash trimmed", cfg.NotionAPIBaseURL)
	}
	if cfg.NotionMaxFileBytes != 5242880 {
		t.Fatalf("NotionMaxFileBytes = %d, want 5242880", cfg.NotionMaxFileBytes)
	}
	if len(cfg.NotionCourseAllowlist) != 2 || cfg.NotionCourseAllowlist[0] != "CS101" || cfg.NotionCourseAllowlist[1] != "IT202" {
		t.Fatalf("NotionCourseAllowlist = %v", cfg.NotionCourseAllowlist)
	}
	if len(cfg.NotionCourseDenylist) != 2 || cfg.NotionCourseDenylist[0] != "Operation Manual" || cfg.NotionCourseDenylist[1] != "GCH" {
		t.Fatalf("NotionCourseDenylist = %v", cfg.NotionCourseDenylist)
	}
	if cfg.NotionFallbackBaseURL != "http://100.64.0.1:3031/files" {
		t.Fatalf("NotionFallbackBaseURL = %q", cfg.NotionFallbackBaseURL)
	}
	if err := cfg.ValidateFor("sync-once"); err != nil {
		t.Fatalf("ValidateFor(sync-once) failed: %v", err)
	}
}

func TestValidateNotionSinkErrors(t *testing.T) {
	clearNotionEnv(t)

	// Explicit SINK_TYPE=none overrides NOTION_TOKEN and validates cleanly.
	t.Setenv("SINK_TYPE", "none")
	t.Setenv("NOTION_TOKEN", "secret_only")
	cfg, err := Load(filepath.Join(t.TempDir(), "nonexistent.env"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if err := cfg.ValidateNotionSink(); err != nil {
		t.Fatalf("ValidateNotionSink with SINK_TYPE=none failed: %v", err)
	}

	// Missing Notion DB IDs when SINK_TYPE=studyhub.
	cfg.SinkType = "studyhub"
	err = cfg.ValidateNotionSink()
	if err == nil || !strings.Contains(err.Error(), "NOTION_LEARNING_TOPICS_DB_ID") {
		t.Fatalf("expected missing Notion DB ID error, got %v", err)
	}

	// Unsupported SINK_TYPE.
	cfg.SinkType = "bogus"
	err = cfg.ValidateNotionSink()
	if err == nil || !strings.Contains(err.Error(), "unsupported SINK_TYPE") {
		t.Fatalf("expected unsupported SINK_TYPE error, got %v", err)
	}
}

func TestLoadRejectsInvalidNotionEnv(t *testing.T) {
	clearNotionEnv(t)
	t.Setenv("NOTION_MAX_FILE_BYTES", "-10")
	if _, err := Load(filepath.Join(t.TempDir(), "nonexistent.env")); err == nil {
		t.Fatalf("expected error for negative NOTION_MAX_FILE_BYTES")
	}

	clearNotionEnv(t)
	t.Setenv("NOTION_TERM_MAP", "bad-entry-without-equals")
	if _, err := Load(filepath.Join(t.TempDir(), "nonexistent.env")); err == nil {
		t.Fatalf("expected error for malformed NOTION_TERM_MAP")
	}
}
