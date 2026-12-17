package model

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

// mutatingBlockPatterns mirrors the read-only blocklist from the v0 JS auth.js.
var mutatingBlockPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)/student_dropbox_assignment/submit`),
	regexp.MustCompile(`(?i)/[^/]*dropbox.*submit`),
	regexp.MustCompile(`(?i)/[^/]*assignment.*submit`),
	regexp.MustCompile(`(?i)/[^/]*quiz.*(submit|answer)`),
	regexp.MustCompile(`(?i)/task/create`),
	regexp.MustCompile(`(?i)/task/new`),
	regexp.MustCompile(`(?i)/message.*send`),
	regexp.MustCompile(`(?i)/inbox.*send`),
	regexp.MustCompile(`(?i)/comment`),
	regexp.MustCompile(`(?i)/upload`),
	regexp.MustCompile(`(?i)/attachment.*(create|upload)`),
	regexp.MustCompile(`(?i)/enroll`),
}

// allowedWidgetReadPOSTPrefixes are NEO LMS widget endpoints that use POST for reads.
var allowedWidgetReadPOSTPrefixes = []string{
	"/user_to_do_widget/",
	"/class_lists_widget/",
}

// allowedDetailPagePrefixes are read-only NEO LMS paths that the scraper is permitted
// to navigate to when fetching courses, lessons, sections, documents, and assessments.
var allowedDetailPagePrefixes = []string{
	"/user_dashboard",
	"/student_class/show/",
	"/student_lessons/list/",
	"/student_lesson/show/",
	"/student_assignments/list/",
	"/student_dropbox_assignment/show/",
	"/student_freeform_assignment/show/",
	"/student_offline_assignment/show/",
	"/student_quiz_assignment/show/",
	"/files/",
}

// ReadOnlyPolicy enforces that browser requests and detail-page navigations
// never mutate state in NEO LMS.
type ReadOnlyPolicy struct {
	baseHost string
}

// NewReadOnlyPolicy constructs a ReadOnlyPolicy scoped to baseURL's host
// (if baseURL is non-empty and valid).
func NewReadOnlyPolicy(baseURL string) *ReadOnlyPolicy {
	var host string
	if u, err := url.Parse(strings.TrimSpace(baseURL)); err == nil {
		host = strings.ToLower(u.Host)
	}
	return &ReadOnlyPolicy{baseHost: host}
}

// AllowRequest reports whether an HTTP request with the given method and URL
// is permitted under read-only mode. When blocked, reason explains why.
func (p *ReadOnlyPolicy) AllowRequest(method, rawURL string) (allowed bool, reason string) {
	m := strings.ToUpper(strings.TrimSpace(method))
	if m == "" {
		return false, "empty HTTP method"
	}

	switch m {
	case "POST", "PUT", "PATCH", "DELETE":
		// Explicitly allow NEO LMS dashboard/class widget read POSTs.
		if m == "POST" && isAllowedWidgetReadPOST(rawURL) {
			return true, ""
		}
		for _, re := range mutatingBlockPatterns {
			if re.MatchString(rawURL) {
				return false, fmt.Sprintf("blocked mutating %s matching %s", m, re.String())
			}
		}
		return true, ""
	default:
		// GET, HEAD, OPTIONS, etc.
		return true, ""
	}
}

// IsAllowedDetailURL reports whether rawURL is an allowlisted read-only NEO LMS
// detail/list page (and, if absolute, matches the policy's configured base host).
func (p *ReadOnlyPolicy) IsAllowedDetailURL(rawURL string) bool {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return false
	}

	u, err := url.Parse(trimmed)
	if err != nil {
		return false
	}

	if u.IsAbs() {
		scheme := strings.ToLower(u.Scheme)
		if scheme != "http" && scheme != "https" {
			return false
		}
		if p != nil && p.baseHost != "" && strings.ToLower(u.Host) != p.baseHost {
			return false
		}
	}

	path := u.Path
	if path == "" {
		return false
	}

	// Defense in depth: never allow navigation to a URL matching a mutating pattern.
	for _, re := range mutatingBlockPatterns {
		if re.MatchString(path) {
			return false
		}
	}

	lowerPath := strings.ToLower(path)
	for _, prefix := range allowedDetailPagePrefixes {
		if lowerPath == prefix || strings.HasPrefix(lowerPath, prefix) {
			return true
		}
	}
	return false
}

func isAllowedWidgetReadPOST(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	lowerPath := strings.ToLower(u.Path)
	for _, prefix := range allowedWidgetReadPOSTPrefixes {
		if strings.HasPrefix(lowerPath, prefix) {
			return true
		}
	}
	return false
}
