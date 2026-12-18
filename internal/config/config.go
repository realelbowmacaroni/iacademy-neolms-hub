package config

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
)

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

	// Notion (STUDY Hub) settings
	NotionToken              string
	NotionLearningTopicsDBID string
	NotionSchoolPlannerDBID  string
	NotionNotesDBID          string
	NotionCourseTemplateID   string
	NotionActiveSemester     string

	// Transport settings
	HTTPAddr string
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

	cfg := &Config{
		NEOBaseURL:  strings.TrimRight(envOrDefault("NEO_BASE_URL", "https://iacademy-college.neolms.com"), "/"),
		NEOUserID:   os.Getenv("NEO_USERID"),
		NEOPassword: os.Getenv("NEO_PASSWORD"),
		Headless:    headless,
		AuthFile:    envOrDefault("AUTH_FILE", "./data/auth.json"),
		ChromiumBin: envOrDefault("CHROMIUM_BIN", "/usr/bin/chromium"),

		DatabaseURL: os.Getenv("DATABASE_URL"),
		PDFDir:      envOrDefault("PDF_DIR", "./data/pdfs"),

		NotionToken:              os.Getenv("NOTION_TOKEN"),
		NotionLearningTopicsDBID: os.Getenv("NOTION_LEARNING_TOPICS_DB_ID"),
		NotionSchoolPlannerDBID:  os.Getenv("NOTION_SCHOOL_PLANNER_DB_ID"),
		NotionNotesDBID:          os.Getenv("NOTION_NOTES_DB_ID"),
		NotionCourseTemplateID:   os.Getenv("NOTION_COURSE_TEMPLATE_ID"),
		NotionActiveSemester:     envOrDefault("NOTION_ACTIVE_SEMESTER", "SM 2"),

		HTTPAddr: envOrDefault("HTTP_ADDR", "127.0.0.1:3031"),
	}

	return cfg, nil
}

// ValidateFor validates required configuration fields for the given CLI subcommand
// ("login", "sync-once", or "serve").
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
		require("PDF_DIR", c.PDFDir)
		require("HTTP_ADDR", c.HTTPAddr)
	default:
		return fmt.Errorf("unknown subcommand %q", subcommand)
	}

	if len(missing) > 0 {
		return fmt.Errorf("missing required config for %s: %s", subcommand, strings.Join(missing, ", "))
	}
	return nil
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
