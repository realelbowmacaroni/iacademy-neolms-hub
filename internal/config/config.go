package config

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// DefaultNotionAPIBaseURL is the default Notion REST API base URL.
const DefaultNotionAPIBaseURL = "https://api.notion.com"

// DefaultNotionMaxFileBytes is the default per-file upload cap (20 MiB) for
// Notion's File Upload API before falling back to a metadata callout.
const DefaultNotionMaxFileBytes int64 = 20 * 1024 * 1024

// DefaultSyncInterval is the default interval between scheduled background syncs.
const DefaultSyncInterval = 30 * time.Minute

// DefaultMCPOAuthTokenTTL is the default lifetime for issued MCP OAuth access tokens.
const DefaultMCPOAuthTokenTTL = time.Hour

// DefaultMCPRateLimitRPM is the default per-client MCP rate limit (requests per minute).
const DefaultMCPRateLimitRPM = 60

// Config holds runtime configuration loaded from environment variables and an optional .env file.
type Config struct {
	// NEO LMS settings
	NEOBaseURL  string
	NEOUserID   string
	NEOPassword string
	Headless    bool
	AuthFile    string
	ChromiumBin string

	// Storage settings
	DatabaseURL string
	PDFDir      string

	// Sink & Notion (Study Hub) settings
	SinkType                 string
	NotionToken              string
	NotionAPIBaseURL         string
	NotionLearningTopicsDBID string
	NotionSchoolPlannerDBID  string
	NotionNotesDBID          string
	NotionCourseTemplateID   string
	NotionActiveSemester     string
	NotionTermMap            map[string]string
	NotionCourseAllowlist    []string
	NotionCourseDenylist     []string
	NotionMaxFileBytes       int64
	NotionFallbackBaseURL    string

	// Transport settings
	HTTPAddr string

	// Scheduler settings
	SyncInterval  time.Duration
	SyncOnStartup bool

	// MCP + OAuth 2.1 + PKCE settings
	MCPEnabled             bool
	MCPPublicBaseURL       string
	MCPOAuthIssuer         string
	MCPOAuthApprovalSecret string
	MCPOAuthSigningSecret  string
	MCPOAuthTokenTTL       time.Duration
	MCPRateLimitRPM        int
	MCPTrustProxyHeaders   bool
}

// Load reads an optional .env file (defaulting to ".env" if no path is passed)
// without overriding variables already set in the process environment, then
// populates Config with defaults.
func Load(envPaths ...string) (*Config, error) {
	paths := envPaths
	if len(paths) == 0 {
		paths = []string{".env"}
	}
	for _, p := range paths {
		if err := loadDotEnv(p); err != nil {
			return nil, err
		}
	}

	headless, err := parseBoolEnv("HEADLESS", true)
	if err != nil {
		return nil, err
	}

	maxFileBytes, err := parsePositiveInt64Env("NOTION_MAX_FILE_BYTES", DefaultNotionMaxFileBytes)
	if err != nil {
		return nil, err
	}

	termMap, err := parseTermMapEnv("NOTION_TERM_MAP")
	if err != nil {
		return nil, err
	}

	syncInterval, err := parseNonNegativeDurationEnv("SYNC_INTERVAL", DefaultSyncInterval)
	if err != nil {
		return nil, err
	}

	syncOnStartup, err := parseBoolEnv("SYNC_ON_STARTUP", false)
	if err != nil {
		return nil, err
	}

	mcpPublicBaseURL := strings.TrimRight(strings.TrimSpace(os.Getenv("MCP_PUBLIC_BASE_URL")), "/")
	mcpEnabled, err := parseBoolEnv("MCP_ENABLED", mcpPublicBaseURL != "")
	if err != nil {
		return nil, err
	}

	mcpOAuthIssuer := strings.TrimRight(strings.TrimSpace(os.Getenv("MCP_OAUTH_ISSUER")), "/")
	if mcpOAuthIssuer == "" {
		mcpOAuthIssuer = mcpPublicBaseURL
	}

	mcpOAuthTokenTTL, err := parsePositiveDurationEnv("MCP_OAUTH_TOKEN_TTL", DefaultMCPOAuthTokenTTL)
	if err != nil {
		return nil, err
	}

	mcpRateLimitRPM, err := parsePositiveIntEnv("MCP_RATE_LIMIT_RPM", DefaultMCPRateLimitRPM)
	if err != nil {
		return nil, err
	}

	mcpTrustProxyHeaders, err := parseBoolEnv("MCP_TRUST_PROXY_HEADERS", false)
	if err != nil {
		return nil, err
	}

	notionToken := strings.TrimSpace(os.Getenv("NOTION_TOKEN"))
	sinkType := strings.ToLower(strings.TrimSpace(os.Getenv("SINK_TYPE")))
	if sinkType == "" {
		if notionToken != "" {
			sinkType = "studyhub"
		} else {
			sinkType = "none"
		}
	}

	cfg := &Config{
		NEOBaseURL:  strings.TrimRight(envOrDefault("NEO_BASE_URL", "https://iacademy-college.neolms.com"), "/"),
		NEOUserID:   os.Getenv("NEO_USERID"),
		NEOPassword: os.Getenv("NEO_PASSWORD"),
		Headless:    headless,
		AuthFile:    envOrDefault("AUTH_FILE", "./data/auth.json"),
		ChromiumBin: envOrDefault("CHROMIUM_BIN", "/usr/bin/chromium"),

		DatabaseURL: os.Getenv("DATABASE_URL"),
		PDFDir:      envOrDefault("PDF_DIR", "./data/pdfs"),

		SinkType:                 sinkType,
		NotionToken:              notionToken,
		NotionAPIBaseURL:         strings.TrimRight(envOrDefault("NOTION_API_BASE_URL", DefaultNotionAPIBaseURL), "/"),
		NotionLearningTopicsDBID: strings.TrimSpace(os.Getenv("NOTION_LEARNING_TOPICS_DB_ID")),
		NotionSchoolPlannerDBID:  strings.TrimSpace(os.Getenv("NOTION_SCHOOL_PLANNER_DB_ID")),
		NotionNotesDBID:          strings.TrimSpace(os.Getenv("NOTION_NOTES_DB_ID")),
		NotionCourseTemplateID:   strings.TrimSpace(os.Getenv("NOTION_COURSE_TEMPLATE_ID")),
		NotionActiveSemester:     envOrDefault("NOTION_ACTIVE_SEMESTER", "SM 2"),
		NotionTermMap:            termMap,
		NotionCourseAllowlist:    parseCSVEnv("NOTION_COURSE_ALLOWLIST"),
		NotionCourseDenylist:     parseCSVEnv("NOTION_COURSE_DENYLIST"),
		NotionMaxFileBytes:       maxFileBytes,
		NotionFallbackBaseURL:    strings.TrimRight(strings.TrimSpace(os.Getenv("NOTION_FALLBACK_BASE_URL")), "/"),

		HTTPAddr: envOrDefault("HTTP_ADDR", "127.0.0.1:3031"),

		SyncInterval:  syncInterval,
		SyncOnStartup: syncOnStartup,

		MCPEnabled:             mcpEnabled,
		MCPPublicBaseURL:       mcpPublicBaseURL,
		MCPOAuthIssuer:         mcpOAuthIssuer,
		MCPOAuthApprovalSecret: strings.TrimSpace(os.Getenv("MCP_OAUTH_APPROVAL_SECRET")),
		MCPOAuthSigningSecret:  strings.TrimSpace(os.Getenv("MCP_OAUTH_SIGNING_SECRET")),
		MCPOAuthTokenTTL:       mcpOAuthTokenTTL,
		MCPRateLimitRPM:        mcpRateLimitRPM,
		MCPTrustProxyHeaders:   mcpTrustProxyHeaders,
	}

	return cfg, nil
}

// ValidateFor validates required configuration fields for the given CLI subcommand
// ("login", "sync-once", "migrate", or "serve").
func (c *Config) ValidateFor(subcommand string) error {
	var missing []string
	require := func(name, val string) {
		if strings.TrimSpace(val) == "" {
			missing = append(missing, name)
		}
	}

	switch subcommand {
	case "login":
		require("NEO_BASE_URL", c.NEOBaseURL)
		require("AUTH_FILE", c.AuthFile)
	case "sync-once":
		require("NEO_BASE_URL", c.NEOBaseURL)
		require("AUTH_FILE", c.AuthFile)
		require("PDF_DIR", c.PDFDir)
	case "migrate":
		require("DATABASE_URL", c.DatabaseURL)
	case "serve":
		require("NEO_BASE_URL", c.NEOBaseURL)
		require("AUTH_FILE", c.AuthFile)
		require("DATABASE_URL", c.DatabaseURL)
		require("PDF_DIR", c.PDFDir)
		require("HTTP_ADDR", c.HTTPAddr)
	default:
		return fmt.Errorf("unknown subcommand %q", subcommand)
	}

	if len(missing) > 0 {
		return fmt.Errorf("missing required config for %s: %s", subcommand, strings.Join(missing, ", "))
	}

	if subcommand == "sync-once" || subcommand == "serve" {
		if err := c.ValidateNotionSink(); err != nil {
			return err
		}
	}
	if subcommand == "serve" {
		if c.SyncInterval < 0 {
			return fmt.Errorf("SYNC_INTERVAL must be non-negative, got %s", c.SyncInterval)
		}
		if err := c.ValidateMCP(); err != nil {
			return err
		}
	}
	return nil
}

// ValidateMCP validates MCP and OAuth 2.1 + PKCE settings when MCP_ENABLED is true.
func (c *Config) ValidateMCP() error {
	if !c.MCPEnabled {
		return nil
	}
	var missing []string
	require := func(name, val string) {
		if strings.TrimSpace(val) == "" {
			missing = append(missing, name)
		}
	}
	require("MCP_PUBLIC_BASE_URL", c.MCPPublicBaseURL)
	require("MCP_OAUTH_APPROVAL_SECRET", c.MCPOAuthApprovalSecret)
	require("MCP_OAUTH_SIGNING_SECRET", c.MCPOAuthSigningSecret)
	if len(missing) > 0 {
		return fmt.Errorf("missing required MCP config when MCP_ENABLED=true: %s", strings.Join(missing, ", "))
	}
	if c.MCPOAuthTokenTTL <= 0 {
		return fmt.Errorf("MCP_OAUTH_TOKEN_TTL must be positive, got %s", c.MCPOAuthTokenTTL)
	}
	if c.MCPRateLimitRPM <= 0 {
		return fmt.Errorf("MCP_RATE_LIMIT_RPM must be positive, got %d", c.MCPRateLimitRPM)
	}
	return nil
}

// ValidateNotionSink verifies sink selection and, when SINK_TYPE=studyhub,
// checks that all required Notion Study Hub credentials and database IDs are set.
func (c *Config) ValidateNotionSink() error {
	switch strings.ToLower(strings.TrimSpace(c.SinkType)) {
	case "", "none":
		return nil
	case "studyhub":
		var missing []string
		require := func(name, val string) {
			if strings.TrimSpace(val) == "" {
				missing = append(missing, name)
			}
		}
		require("NOTION_TOKEN", c.NotionToken)
		require("NOTION_LEARNING_TOPICS_DB_ID", c.NotionLearningTopicsDBID)
		require("NOTION_SCHOOL_PLANNER_DB_ID", c.NotionSchoolPlannerDBID)
		require("NOTION_NOTES_DB_ID", c.NotionNotesDBID)
		require("NOTION_COURSE_TEMPLATE_ID", c.NotionCourseTemplateID)
		if len(missing) > 0 {
			return fmt.Errorf("missing required Notion sink config for SINK_TYPE=studyhub: %s", strings.Join(missing, ", "))
		}
		if c.NotionMaxFileBytes <= 0 {
			return fmt.Errorf("NOTION_MAX_FILE_BYTES must be positive, got %d", c.NotionMaxFileBytes)
		}
		return nil
	default:
		return fmt.Errorf("unsupported SINK_TYPE %q (supported: none, studyhub)", c.SinkType)
	}
}

// ValidateCredentials verifies that NEO_USERID and NEO_PASSWORD are set for
// non-interactive password login.
func (c *Config) ValidateCredentials() error {
	var missing []string
	if strings.TrimSpace(c.NEOUserID) == "" {
		missing = append(missing, "NEO_USERID")
	}
	if strings.TrimSpace(c.NEOPassword) == "" {
		missing = append(missing, "NEO_PASSWORD")
	}
	if len(missing) > 0 {
		return fmt.Errorf("missing NEO credentials: %s", strings.Join(missing, ", "))
	}
	return nil
}

func envOrDefault(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func parseBoolEnv(key string, fallback bool) (bool, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback, nil
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		return false, fmt.Errorf("invalid boolean for %s=%q: %w", key, raw, err)
	}
	return v, nil
}

func parsePositiveInt64Env(key string, fallback int64) (int64, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback, nil
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v <= 0 {
		return 0, fmt.Errorf("invalid positive integer for %s=%q", key, raw)
	}
	return v, nil
}

func parsePositiveIntEnv(key string, fallback int) (int, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback, nil
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v <= 0 {
		return 0, fmt.Errorf("invalid positive integer for %s=%q", key, raw)
	}
	return v, nil
}

func parseNonNegativeDurationEnv(key string, fallback time.Duration) (time.Duration, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("invalid non-negative duration for %s=%q", key, raw)
	}
	return d, nil
}

func parsePositiveDurationEnv(key string, fallback time.Duration) (time.Duration, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("invalid positive duration for %s=%q", key, raw)
	}
	return d, nil
}

func parseCSVEnv(key string) []string {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return nil
	}
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func parseTermMapEnv(key string) (map[string]string, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return map[string]string{
			"Term1": "SM 1",
			"Term2": "SM 2",
		}, nil
	}
	m := make(map[string]string)
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		k, v, ok := strings.Cut(entry, "=")
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if !ok || k == "" || v == "" {
			return nil, fmt.Errorf("invalid %s entry %q: expected KEY=VALUE", key, entry)
		}
		m[k] = v
	}
	return m, nil
}

func loadDotEnv(path string) error {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			return fmt.Errorf("%s:%d: expected KEY=VALUE", path, lineNo)
		}
		key := strings.TrimSpace(k)
		if key == "" {
			return fmt.Errorf("%s:%d: empty key", path, lineNo)
		}
		val := strings.TrimSpace(v)
		if len(val) >= 2 {
			if (val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'') {
				val = val[1 : len(val)-1]
			}
		}
		if _, exists := os.LookupEnv(key); !exists {
			if err := os.Setenv(key, val); err != nil {
				return fmt.Errorf("%s:%d: setenv %s: %w", path, lineNo, key, err)
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	return nil
}
