package scraper

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/chromedp/chromedp"

	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/model"
)

const (
	assessmentLoadTimeout = 35 * time.Second
)

var (
	timerHoursMinsRe = regexp.MustCompile(`(?i)\b(\d+)\s*(?:hr|hrs|hour|hours)\b(?:\s*(?:and\s+)?(\d+)\s*(?:min|mins|minute|minutes)\b)?`)
	timerMinsRe      = regexp.MustCompile(`(?i)\b(\d+)\s*(?:min|mins|minute|minutes)\b`)
	timerLabelRe     = regexp.MustCompile(`(?i)(?:time\s*limit|timer|duration)\s*[:\-]?\s*([^\n]+)`)
	submittedDateRe  = regexp.MustCompile(`(?i)\b(?:jan|feb|mar|apr|may|jun|jul|aug|sep|sept|oct|nov|dec)[a-z]*\.?\s+\d{1,2}\b|\b\d{4}-\d{2}-\d{2}\b`)
)

type rawAssessmentRow struct {
	Href         string `json:"href"`
	Title        string `json:"title"`
	LessonHref   string `json:"lesson_href"`
	Category     string `json:"category"`
	OpensRaw     string `json:"opens_raw"`
	DueRaw       string `json:"due_raw"`
	SubmittedRaw string `json:"submitted_raw"`
	GradedRaw    string `json:"graded_raw"`
}

type rawAssessmentDetail struct {
	URL          string   `json:"url"`
	Title        string   `json:"title"`
	MaterialHTML string   `json:"material_html"`
	MetaBlocks   []string `json:"meta_blocks"`
}

// Scrape performs a scoped read-only scrape of enrolled courses, 2-level lessons,
// FlowPaper PDFs, inline images, and unified 4-type assessments (dropbox,
// freeform, offline, quiz) within a single authenticated browser session.
func (s *ChromeScraper) Scrape(ctx context.Context, opts ScrapeOptions) (model.Snapshot, error) {
	snap := model.Snapshot{
		ScrapedAt: time.Now().UTC(),
	}

	browserCtx, cleanup, err := s.newAuthedSession(ctx)
	if err != nil {
		return snap, err
	}
	defer cleanup()

	courses, err := s.discoverCourses(ctx, browserCtx)
	if err != nil {
		return snap, err
	}

	courses = selectTargetCourses(courses, opts, s.resolveURL, time.Now().UTC())
	snap.Courses = courses

	dateParser := model.NewDateParser()

	for _, course := range courses {
		if err := ctx.Err(); err != nil {
			return snap, err
		}

		if !opts.SkipLessons {
			lessons, err := s.scrapeCourseLessonsList(ctx, browserCtx, course, opts.MaxLessons)
			if err != nil {
				if errors.Is(err, ErrPasswordChangeRequired) || errors.Is(err, ErrSessionExpired) {
					return snap, err
				}
				if s.logf != nil {
					s.logf("warning: course %s (%s) lessons list failed: %v", course.ID, course.RawTitle, err)
				}
			} else {
				snap.Lessons = append(snap.Lessons, lessons...)
				for _, lesson := range lessons {
					if err := ctx.Err(); err != nil {
						return snap, err
					}
					sections, docs, secErr := s.scrapeLessonSections(ctx, browserCtx, lesson)
					if secErr != nil {
						if errors.Is(secErr, ErrPasswordChangeRequired) || errors.Is(secErr, ErrSessionExpired) {
							return snap, secErr
						}
						if s.logf != nil {
							s.logf("warning: lesson %s (%s) sections failed: %v", lesson.ID, lesson.Title, secErr)
						}
						continue
					}
					snap.Sections = append(snap.Sections, sections...)
					snap.Documents = append(snap.Documents, docs...)
				}
			}
		}

		if !opts.SkipAssessments {
			assessments, err := s.scrapeCourseAssessments(ctx, browserCtx, course, opts.MaxAssessments, dateParser)
			if err != nil {
				if errors.Is(err, ErrPasswordChangeRequired) || errors.Is(err, ErrSessionExpired) {
					return snap, err
				}
				if s.logf != nil {
					s.logf("warning: course %s (%s) assessments failed: %v", course.ID, course.RawTitle, err)
				}
				continue
			}
			snap.Assessments = append(snap.Assessments, assessments...)
		}
	}

	return snap, nil
}

func (s *ChromeScraper) scrapeCourseAssessments(
	ctx context.Context,
	browserCtx context.Context,
	course model.Course,
	maxAssessments int,
	dateParser *model.DateParser,
) ([]model.Assessment, error) {
	listURL := s.resolveURL("/student_assignments/list/" + course.ID)
	if s.policy != nil && !s.policy.IsAllowedDetailURL(listURL) {
		return nil, fmt.Errorf("read-only policy rejected assignments list URL %s", listURL)
	}

	stepCtx, cancel := context.WithTimeout(browserCtx, assessmentLoadTimeout)
	defer cancel()

	if err := chromedp.Do(stepCtx,
		chromedp.Navigate(listURL),
		chromedp.WaitReady(chromedp.CSS("body")),
		chromedp.Sleep(1*time.Second),
	); err != nil {
		return nil, fmt.Errorf("navigate to %s: %w", listURL, err)
	}

	finalURL, err := chromedp.Run(stepCtx, chromedp.Location())
	if err != nil {
		return nil, fmt.Errorf("read assignments list URL: %w", err)
	}
	if redirErr := detectSessionRedirect(finalURL); redirErr != nil {
		return nil, redirErr
	}

	rawRows, err := chromedp.Run(stepCtx, chromedp.Evaluate[[]rawAssessmentRow](`(() => {
		const table = document.querySelector('table.assignmentsTable') || document.querySelector('table');
		if (!table) return [];

		const norm = (s) => (s || '').replace(/\s+/g, ' ').trim();
		const headerRow = table.querySelector('thead tr:last-child') || table.querySelector('tr');
		const headers = [];
		if (headerRow) {
			for (const th of headerRow.querySelectorAll('th')) {
				const txt = norm(th.innerText || th.textContent).toLowerCase();
				const span = Math.max(1, parseInt(th.getAttribute('colspan') || '1', 10) || 1);
				for (let i = 0; i < span; i++) headers.push(txt);
			}
		}

		const findCol = (pattern) => {
			for (let i = 0; i < headers.length; i++) {
				if (pattern.test(headers[i])) return i;
			}
			return -1;
		};

		const colLesson = findCol(/\blesson\b/);
		const colCategory = findCol(/\b(category|type)\b/);
		const colStart = findCol(/\b(start|starts|open|opens|given|assigned)\b/);
		const colDue = findCol(/\b(due|deadline)\b/);
		const colSubmitted = findCol(/\b(submitted|submission|status)\b/);
		const colGraded = findCol(/\b(graded|grade|score)\b/);

		const rows = table.querySelectorAll('tbody tr, tr');
		const out = [];
		for (const tr of rows) {
			const link = tr.querySelector('a[href*="/student_"][href*="_assignment/show/"]');
			if (!link) continue;
			const href = link.getAttribute('href') || '';
			const title = norm(link.innerText || link.textContent || link.getAttribute('title'));
			const cells = Array.from(tr.querySelectorAll('td'));
			const titleIdx = cells.findIndex(td => td.contains(link));
			const cellText = (idx) => (idx >= 0 && idx < cells.length && idx !== titleIdx)
				? norm(cells[idx].innerText || cells[idx].textContent)
				: '';

			let lessonHref = '';
			const lessonLink = (colLesson >= 0 && colLesson < cells.length && colLesson !== titleIdx)
				? cells[colLesson].querySelector('a[href*="/student_lesson/show/"]')
				: tr.querySelector('a[href*="/student_lesson/show/"]');
			if (lessonLink) {
				lessonHref = lessonLink.getAttribute('href') || '';
			}

			out.push({
				href,
				title,
				lesson_href: lessonHref,
				category: cellText(colCategory),
				opens_raw: cellText(colStart),
				due_raw: cellText(colDue),
				submitted_raw: cellText(colSubmitted),
				graded_raw: cellText(colGraded),
			});
		}
		return out;
	})()`))
	if err != nil {
		return nil, fmt.Errorf("extract assignment rows for course %s: %w", course.ID, err)
	}

	now := time.Now().UTC()
	termHint := nonEmpty(course.Term, course.RawTitle)
	seen := make(map[string]struct{}, len(rawRows))
	assessments := make([]model.Assessment, 0, len(rawRows))

	for _, row := range rawRows {
		if err := ctx.Err(); err != nil {
			return assessments, err
		}

		absURL := s.resolveURL(row.Href)
		kind, assessmentID, ok := ClassifyAssessmentRedirect(absURL)
		if !ok || assessmentID == "" {
			continue
		}
		if _, dup := seen[assessmentID]; dup {
			continue
		}
		seen[assessmentID] = struct{}{}

		a := model.Assessment{
			ID:            assessmentID,
			CourseID:      course.ID,
			LessonID:      extractQueryParam(s.resolveURL(row.LessonHref), "lesson_id"),
			Kind:          kind,
			Category:      strings.TrimSpace(row.Category),
			Title:         strings.TrimSpace(row.Title),
			URL:           absURL,
			OpensRaw:      strings.TrimSpace(row.OpensRaw),
			DueRaw:        strings.TrimSpace(row.DueRaw),
			SubmittedRaw:  strings.TrimSpace(row.SubmittedRaw),
			LastScrapedAt: now,
		}

		var metaCombined string
		if detail, detailErr := s.loadAssessmentDetail(browserCtx, absURL); detailErr != nil {
			if errors.Is(detailErr, ErrPasswordChangeRequired) || errors.Is(detailErr, ErrSessionExpired) {
				return assessments, detailErr
			}
			if s.logf != nil {
				s.logf("warning: assessment %s (%s) detail failed: %v", assessmentID, a.Title, detailErr)
			}
		} else {
			if a.Title == "" && detail.Title != "" {
				a.Title = strings.TrimSpace(detail.Title)
			}
			if strings.TrimSpace(detail.MaterialHTML) != "" {
				if md, _, _, parseErr := HTMLToMarkdown(detail.MaterialHTML, s.cfg.NEOBaseURL); parseErr == nil {
					a.DescriptionMarkdown = md
				}
			}
			metaCombined = strings.Join(detail.MetaBlocks, "\n")
			if kind == model.AssessmentKindQuiz {
				a.TimerMinutes = ParseTimerMinutes(metaCombined)
			}
			if a.Category == "" {
				a.Category = extractLabeledLine(metaCombined, "Category:")
			}
			if a.OpensRaw == "" {
				a.OpensRaw = extractLabeledLine(metaCombined, "Start:", "Opens:")
			}
			if a.DueRaw == "" {
				a.DueRaw = extractLabeledLine(metaCombined, "Due:")
			}
			if a.SubmittedRaw == "" {
				a.SubmittedRaw = extractLabeledLine(metaCombined, "Submitted:", "Completed:")
			}
		}

		if parsedOpens, pErr := dateParser.Parse(a.OpensRaw, termHint); pErr == nil && parsedOpens != nil {
			t := parsedOpens.Time
			a.OpensAt = &t
		} else if pErr != nil && s.logf != nil {
			s.logf("warning: assessment %s opens_raw %q parse failed: %v", assessmentID, a.OpensRaw, pErr)
		}

		if parsedDue, pErr := dateParser.Parse(a.DueRaw, termHint); pErr == nil && parsedDue != nil {
			t := parsedDue.Time
			a.DueAt = &t
			a.DueHasTime = parsedDue.HasTime
		} else if pErr != nil && s.logf != nil {
			s.logf("warning: assessment %s due_raw %q parse failed: %v", assessmentID, a.DueRaw, pErr)
		}

		a.SubmissionStatus = NormalizeSubmissionStatus(a.SubmittedRaw, row.GradedRaw, metaCombined, a.DueAt, now)
		assessments = append(assessments, a)

		if maxAssessments > 0 && len(assessments) >= maxAssessments {
			break
		}
	}

	return assessments, nil
}

func (s *ChromeScraper) loadAssessmentDetail(browserCtx context.Context, targetURL string) (rawAssessmentDetail, error) {
	if s.policy != nil && !s.policy.IsAllowedDetailURL(targetURL) {
		return rawAssessmentDetail{}, fmt.Errorf("read-only policy rejected assessment detail URL %s", targetURL)
	}

	stepCtx, cancel := context.WithTimeout(browserCtx, assessmentLoadTimeout)
	defer cancel()

	if err := chromedp.Do(stepCtx,
		chromedp.Navigate(targetURL),
		chromedp.WaitReady(chromedp.CSS("body")),
		chromedp.Sleep(1*time.Second),
	); err != nil {
		return rawAssessmentDetail{}, fmt.Errorf("navigate to %s: %w", targetURL, err)
	}

	detail, err := chromedp.Run(stepCtx, chromedp.Evaluate[rawAssessmentDetail](`(() => {
		const url = window.location.href || '';
		const titleEl = document.querySelector('#fixedSectionHeader h2') ||
			document.querySelector('#centreColumn h2') ||
			document.querySelector('h1, h2');
		const title = titleEl ? (titleEl.innerText || titleEl.textContent || '').replace(/\s+/g, ' ').trim() : '';

		const matEl = document.querySelector('.leftColumn > .materialStyle') ||
			document.querySelector('.leftColumn .materialStyle') ||
			document.querySelector('.materialStyle');
		const materialHTML = matEl ? matEl.innerHTML : '';

		const blocks = [];
		const blockEls = document.querySelectorAll('aside.rightColumn > .grading_fixed_col > .block, aside.rightColumn .block');
		const seen = new Set();
		for (const el of blockEls) {
			if (seen.has(el)) continue;
			seen.add(el);
			const txt = (el.innerText || el.textContent || '').trim();
			if (txt) blocks.push(txt);
		}

		return {
			url,
			title,
			material_html: materialHTML,
			meta_blocks: blocks,
		};
	})()`))
	if err != nil {
		return rawAssessmentDetail{}, fmt.Errorf("evaluate assessment DOM at %s: %w", targetURL, err)
	}
	if redirErr := detectSessionRedirect(detail.URL); redirErr != nil {
		return rawAssessmentDetail{}, redirErr
	}
	return detail, nil
}

// ParseTimerMinutes extracts a quiz time limit in minutes from NEO LMS metadata
// text (e.g. "Time limit: 45 minutes", "Duration: 1 hour 30 mins").
func ParseTimerMinutes(metaText string) *int {
	if strings.TrimSpace(metaText) == "" {
		return nil
	}

	searchText := metaText
	if m := timerLabelRe.FindStringSubmatch(metaText); len(m) >= 2 {
		searchText = m[1]
	}

	if m := timerHoursMinsRe.FindStringSubmatch(searchText); len(m) >= 2 {
		hrs, err := strconv.Atoi(m[1])
		if err == nil && hrs >= 0 {
			mins := 0
			if len(m) >= 3 && m[2] != "" {
				mins, _ = strconv.Atoi(m[2])
			}
			total := hrs*60 + mins
			if total > 0 {
				return &total
			}
		}
	}

	if m := timerMinsRe.FindStringSubmatch(searchText); len(m) >= 2 {
		mins, err := strconv.Atoi(m[1])
		if err == nil && mins > 0 {
			return &mins
		}
	}
	return nil
}

// NormalizeSubmissionStatus maps NEO LMS list/detail submission indicators into
// a canonical model.SubmissionStatus.
func NormalizeSubmissionStatus(submittedRaw, gradedRaw, metaText string, dueAt *time.Time, now time.Time) model.SubmissionStatus {
	sub := strings.ToLower(strings.TrimSpace(submittedRaw))
	graded := strings.ToLower(strings.TrimSpace(gradedRaw))
	meta := strings.ToLower(strings.TrimSpace(metaText))

	isNegativeSub := sub == "" || sub == "-" || sub == "--" || sub == "—" ||
		sub == "no" || sub == "none" || sub == "n/a" ||
		strings.Contains(sub, "not submitted") || strings.Contains(sub, "not attempted") ||
		strings.Contains(sub, "unsubmitted")

	if !isNegativeSub {
		if strings.Contains(sub, "late") {
			return model.SubmissionStatusLate
		}
		if strings.Contains(sub, "completed") || strings.Contains(sub, "finished") {
			return model.SubmissionStatusCompleted
		}
		if strings.Contains(sub, "submitted") || strings.Contains(sub, "turned in") ||
			sub == "yes" || sub == "✓" || submittedDateRe.MatchString(sub) {
			if graded != "" && graded != "-" && graded != "--" && graded != "—" && graded != "no" && graded != "not graded" {
				return model.SubmissionStatusCompleted
			}
			return model.SubmissionStatusSubmitted
		}
	}

	if strings.Contains(sub, "closed") || strings.Contains(meta, "assignment is closed") || strings.Contains(meta, "quiz is closed") {
		return model.SubmissionStatusClosed
	}

	if dueAt != nil && now.After(*dueAt) {
		return model.SubmissionStatusLate
	}

	return model.SubmissionStatusPending
}

func extractLabeledLine(metaText string, prefixes ...string) string {
	for _, line := range strings.Split(metaText, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		lower := strings.ToLower(trimmed)
		for _, p := range prefixes {
			if strings.HasPrefix(lower, strings.ToLower(p)) {
				val := strings.TrimSpace(trimmed[len(p):])
				if val != "" {
					return val
				}
			}
		}
	}
	return ""
}
