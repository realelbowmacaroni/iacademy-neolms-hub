package scraper

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/chromedp/chromedp"

	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/model"
)

var (
	courseIDFromHrefRe = regexp.MustCompile(`/student_class/show/(\d+)`)
	courseTermRe       = regexp.MustCompile(`(?i)\b(Term\d+-SY\d+-\d+)\b`)
	courseScheduleRe   = regexp.MustCompile(`\(([^()]+)\)\s*$`)
	courseCodePrefixRe = regexp.MustCompile(`^[A-Za-z]{2,8}\d{2,4}(?:-[A-Za-z0-9]+)?`)
)

type rawCourseLink struct {
	Href  string `json:"href"`
	Title string `json:"title"`
}

// discoverCourses extracts enrolled courses from the currently loaded
// /user_dashboard page, preferring #user-menu and falling back to .classes_widget.
func (s *ChromeScraper) discoverCourses(ctx context.Context, browserCtx context.Context) ([]model.Course, error) {
	stepCtx, cancel := context.WithTimeout(browserCtx, defaultHeadlessStepTimeout)
	defer cancel()

	// Ensure we are on /user_dashboard before inspecting #user-menu.
	curURL, err := chromedp.Run(stepCtx, chromedp.Location())
	if err != nil {
		return nil, fmt.Errorf("read dashboard URL: %w", err)
	}
	if !strings.Contains(strings.ToLower(curURL), "/user_dashboard") {
		dashboardURL := s.cfg.NEOBaseURL + "/user_dashboard"
		if err := chromedp.Do(stepCtx,
			chromedp.Navigate(dashboardURL),
			chromedp.WaitReady(chromedp.CSS("body")),
			chromedp.Sleep(1500*time.Millisecond),
		); err != nil {
			return nil, fmt.Errorf("navigate to dashboard for course discovery: %w", err)
		}
	}

	rawLinks, err := chromedp.Run(stepCtx, chromedp.Evaluate[[]rawCourseLink](`(() => {
		const extract = (rootSelector) => {
			const root = document.querySelector(rootSelector);
			if (!root) return [];
			const anchors = root.querySelectorAll('a[href*="/student_class/show/"]');
			const out = [];
			for (const a of anchors) {
				const href = a.getAttribute('href') || '';
				const h3 = a.querySelector('h3.class_name');
				const raw = (h3 ? h3.innerText : (a.innerText || a.getAttribute('title') || a.textContent || '')).replace(/\s+/g, ' ').trim();
				if (href) {
					out.push({ href, title: raw });
				}
			}
			return out;
		};
		let items = extract('#user-menu');
		if (items.length === 0) {
			items = extract('.classes_widget');
		}
		if (items.length === 0) {
			const anchors = document.querySelectorAll('a[href^="/student_class/show/"]');
			for (const a of anchors) {
				const href = a.getAttribute('href') || '';
				const h3 = a.querySelector('h3.class_name');
				const raw = (h3 ? h3.innerText : (a.innerText || a.getAttribute('title') || a.textContent || '')).replace(/\s+/g, ' ').trim();
				if (href) items.push({ href, title: raw });
			}
		}
		return items;
	})()`))
	if err != nil {
		return nil, fmt.Errorf("extract enrolled courses: %w", err)
	}

	now := time.Now().UTC()
	seen := make(map[string]struct{}, len(rawLinks))
	courses := make([]model.Course, 0, len(rawLinks))

	for _, item := range rawLinks {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		m := courseIDFromHrefRe.FindStringSubmatch(item.Href)
		if len(m) < 2 {
			continue
		}
		classID := m[1]
		if _, dup := seen[classID]; dup {
			continue
		}
		seen[classID] = struct{}{}

		rawTitle := strings.TrimSpace(item.Title)
		code, term, schedule := ParseCourseTitle(rawTitle)

		courses = append(courses, model.Course{
			ID:            classID,
			RawTitle:      rawTitle,
			Code:          code,
			Term:          term,
			Schedule:      schedule,
			URL:           s.resolveURL("/student_class/show/" + classID),
			IsActive:      true,
			LastScrapedAt: now,
		})
	}

	return courses, nil
}

// ParseCourseTitle best-effort extracts (code, term, schedule) from a raw NEO LMS
// course title such as "CS101-COURSE-Term2-SY25-26 (SAT-0900)" while leaving
// non-standard titles cleanly handled.
func ParseCourseTitle(raw string) (code, term, schedule string) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", "", ""
	}

	// 1. Extract trailing schedule parenthetical, e.g. "(SAT-0900)".
	if loc := courseScheduleRe.FindStringSubmatchIndex(s); loc != nil {
		schedule = strings.TrimSpace(s[loc[2]:loc[3]])
		s = strings.TrimSpace(s[:loc[0]])
	}

	// 2. Extract Term/SY token, e.g. "Term2-SY25-26".
	if loc := courseTermRe.FindStringSubmatchIndex(s); loc != nil {
		term = strings.TrimSpace(s[loc[2]:loc[3]])
		before := strings.TrimSpace(strings.TrimRight(s[:loc[0]], "-–—: "))
		if before != "" {
			code = before
		}
		return code, term, schedule
	}

	// 3. No Term token: only extract a code if the string starts with a
	// recognizable course-code prefix (e.g. "CS101" or "CS101-INTRO").
	if m := courseCodePrefixRe.FindString(s); m != "" {
		code = m
	}
	return code, term, schedule
}
