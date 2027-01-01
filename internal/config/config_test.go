package config

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func clearAllOptionalEnv(t *testing.T) {
	t.Helper()
	clearNotionEnv(t)
	for _, key := range []string{
		"DATABASE_URL",
		"SYNC_INTERVAL",
		"SYNC_ON_STARTUP",
		"MCP_ENABLED",
		"MCP_PUBLIC_BASE_URL",
		"MCP_OAUTH_ISSUER",
		"MCP_OAUTH_APPROVAL_SECRET",
		"MCP_OAUTH_SIGNING_SECRET",
		"MCP_OAUTH_TOKEN_TTL",
		"MCP_RATE_LIMIT_RPM",
		"MCP_TRUST_PROXY_HEADERS",
	} {
		t.Setenv(key, "")
	}
}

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

func TestLoadSchedulerAndMCPDefaults(t *testing.T) {
	clearAllOptionalEnv(t)

	cfg, err := Load(filepath.Join(t.TempDir(), "nonexistent.env"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.SyncInterval != DefaultSyncInterval {
		t.Fatalf("SyncInterval = %s, want %s", cfg.SyncInterval, DefaultSyncInterval)
	}
	if cfg.SyncOnStartup {
		t.Fatalf("SyncOnStartup = true, want false")
	}
	if cfg.MCPEnabled {
		t.Fatalf("MCPEnabled = true, want false when MCP_PUBLIC_BASE_URL unset")
	}
	if cfg.MCPOAuthTokenTTL != DefaultMCPOAuthTokenTTL {
		t.Fatalf("MCPOAuthTokenTTL = %s, want %s", cfg.MCPOAuthTokenTTL, DefaultMCPOAuthTokenTTL)
	}
	if cfg.MCPRateLimitRPM != DefaultMCPRateLimitRPM {
		t.Fatalf("MCPRateLimitRPM = %d, want %d", cfg.MCPRateLimitRPM, DefaultMCPRateLimitRPM)
	}
	if cfg.MCPTrustProxyHeaders {
		t.Fatalf("MCPTrustProxyHeaders = true, want false")
	}
}

func TestLoadSchedulerAndMCPOverrides(t *testing.T) {
	clearAllOptionalEnv(t)
	t.Setenv("DATABASE_URL", "postgres://user:pass@localhost:5432/neolms")
	t.Setenv("SYNC_INTERVAL", "0")
	t.Setenv("SYNC_ON_STARTUP", "true")
	t.Setenv("MCP_PUBLIC_BASE_URL", "https://mcp.example.com/")
	t.Setenv("MCP_OAUTH_APPROVAL_SECRET", "approval-secret")
	t.Setenv("MCP_OAUTH_SIGNING_SECRET", "signing-secret")
	t.Setenv("MCP_OAUTH_TOKEN_TTL", "2h")
	t.Setenv("MCP_RATE_LIMIT_RPM", "120")
	t.Setenv("MCP_TRUST_PROXY_HEADERS", "true")

	cfg, err := Load(filepath.Join(t.TempDir(), "nonexistent.env"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.SyncInterval != 0 {
		t.Fatalf("SyncInterval = %s, want 0", cfg.SyncInterval)
	}
	if !cfg.SyncOnStartup {
		t.Fatalf("SyncOnStartup = false, want true")
	}
	if !cfg.MCPEnabled {
		t.Fatalf("MCPEnabled = false, want true when MCP_PUBLIC_BASE_URL is set")
	}
	if cfg.MCPPublicBaseURL != "https://mcp.example.com" {
		t.Fatalf("MCPPublicBaseURL = %q, want trailing slash trimmed", cfg.MCPPublicBaseURL)
	}
	if cfg.MCPOAuthIssuer != "https://mcp.example.com" {
		t.Fatalf("MCPOAuthIssuer = %q, want default to MCPPublicBaseURL", cfg.MCPOAuthIssuer)
	}
	if cfg.MCPOAuthTokenTTL != 2*time.Hour {
		t.Fatalf("MCPOAuthTokenTTL = %s, want 2h", cfg.MCPOAuthTokenTTL)
	}
	if cfg.MCPRateLimitRPM != 120 {
		t.Fatalf("MCPRateLimitRPM = %d, want 120", cfg.MCPRateLimitRPM)
	}
	if !cfg.MCPTrustProxyHeaders {
		t.Fatalf("MCPTrustProxyHeaders = false, want true")
	}
	if err := cfg.ValidateFor("serve"); err != nil {
		t.Fatalf("ValidateFor(serve) failed: %v", err)
	}

	// Explicit MCP_ENABLED=false overrides MCP_PUBLIC_BASE_URL presence.
	t.Setenv("MCP_ENABLED", "false")
	t.Setenv("MCP_OAUTH_APPROVAL_SECRET", "")
	t.Setenv("MCP_OAUTH_SIGNING_SECRET", "")
	cfgDisabled, err := Load(filepath.Join(t.TempDir(), "nonexistent.env"))
	if err != nil {
		t.Fatalf("Load with MCP_ENABLED=false: %v", err)
	}
	if cfgDisabled.MCPEnabled {
		t.Fatalf("MCPEnabled = true, want false when explicitly disabled")
	}
	if err := cfgDisabled.ValidateFor("serve"); err != nil {
		t.Fatalf("ValidateFor(serve) with MCP disabled failed: %v", err)
	}
}

func TestValidateForServeChecksDatabaseAndMCP(t *testing.T) {
	clearAllOptionalEnv(t)

	cfg, err := Load(filepath.Join(t.TempDir(), "nonexistent.env"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if err := cfg.ValidateFor("serve"); err == nil || !strings.Contains(err.Error(), "DATABASE_URL") {
		t.Fatalf("ValidateFor(serve) without DATABASE_URL = %v, want DATABASE_URL error", err)
	}

	cfg.DatabaseURL = "postgres://localhost:5432/neolms"
	if err := cfg.ValidateFor("serve"); err != nil {
		t.Fatalf("ValidateFor(serve) with DATABASE_URL and MCP disabled failed: %v", err)
	}

	cfg.MCPEnabled = true
	if err := cfg.ValidateFor("serve"); err == nil ||
		!strings.Contains(err.Error(), "MCP_PUBLIC_BASE_URL") ||
		!strings.Contains(err.Error(), "MCP_OAUTH_APPROVAL_SECRET") ||
		!strings.Contains(err.Error(), "MCP_OAUTH_SIGNING_SECRET") {
		t.Fatalf("ValidateFor(serve) with incomplete MCP config = %v, want missing MCP fields error", err)
	}

	cfg.MCPPublicBaseURL = "https://mcp.example.com"
	cfg.MCPOAuthApprovalSecret = "approval"
	cfg.MCPOAuthSigningSecret = "signing"
	cfg.MCPOAuthTokenTTL = 0
	if err := cfg.ValidateFor("serve"); err == nil || !strings.Contains(err.Error(), "MCP_OAUTH_TOKEN_TTL") {
		t.Fatalf("ValidateFor(serve) with zero MCP_OAUTH_TOKEN_TTL = %v, want TTL error", err)
	}

	cfg.MCPOAuthTokenTTL = time.Hour
	cfg.MCPRateLimitRPM = 0
	if err := cfg.ValidateFor("serve"); err == nil || !strings.Contains(err.Error(), "MCP_RATE_LIMIT_RPM") {
		t.Fatalf("ValidateFor(serve) with zero MCP_RATE_LIMIT_RPM = %v, want RPM error", err)
	}
}

func TestLoadRejectsInvalidSchedulerAndMCPEnv(t *testing.T) {
	cases := []struct {
		key string
		val string
	}{
		{"SYNC_INTERVAL", "-5m"},
		{"SYNC_INTERVAL", "not-a-duration"},
		{"SYNC_ON_STARTUP", "maybe"},
		{"MCP_ENABLED", "definitely"},
		{"MCP_OAUTH_TOKEN_TTL", "0s"},
		{"MCP_OAUTH_TOKEN_TTL", "-1h"},
		{"MCP_RATE_LIMIT_RPM", "0"},
		{"MCP_RATE_LIMIT_RPM", "-10"},
		{"MCP_TRUST_PROXY_HEADERS", "not-a-bool"},
	}

	for _, tc := range cases {
		t.Run(tc.key+"="+tc.val, func(t *testing.T) {
			clearAllOptionalEnv(t)
			t.Setenv(tc.key, tc.val)
			if _, err := Load(filepath.Join(t.TempDir(), "nonexistent.env")); err == nil {
				t.Fatalf("expected error for %s=%q, got nil", tc.key, tc.val)
			}
		})
	}
}
