package scraper

import (
	"context"
	"errors"
	"fmt"
	"mime"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/chromedp/chromedp"
	"golang.org/x/net/html"

	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/model"
)

const (
	maxSectionsPerLesson = 50
	sectionLoadTimeout   = 35 * time.Second
)

// ErrPasswordChangeRequired is returned when NEO LMS redirects navigation to /change_password.
var ErrPasswordChangeRequired = errors.New("NEO LMS redirected to /change_password; complete or dismiss the password prompt in a browser (e.g. `neolms login --headed`) and retry")

var (
	assessmentRedirectRe = regexp.MustCompile(`(?i)/student_(quiz|dropbox|freeform|offline)_assignment/show/(\d+)`)
	flowPaperPDFFileRe   = regexp.MustCompile(`(?i)PDFFile\s*[:=]\s*['"]([^'"]+)['"]`)
	neoFilesPDFRe        = regexp.MustCompile(`(?i)(?:https?://[^'"\s<>]+)?(/files/(\d+)/[^'"\s<>]+?\.pdf(?:\?[^'"\s<>]*)?)`)
	pageCountSlashRe     = regexp.MustCompile(`/\s*(\d+)`)
	digitsRe             = regexp.MustCompile(`\d+`)
	multiNewlineRe       = regexp.MustCompile(`\n{3,}`)
	inlineSpaceRe        = regexp.MustCompile(`[ \t]+`)
)

type rawLessonCard struct {
	Href         string `json:"href"`
	Title        string `json:"title"`
	DateLabel    string `json:"date_label"`
	SectionLabel string `json:"section_label"`
}

type rawSectionPage struct {
	URL            string   `json:"url"`
	Title          string   `json:"title"`
	HasFlowPaper   bool     `json:"has_flowpaper"`
	TotalPagesText string   `json:"total_pages_text"`
	Scripts        []string `json:"scripts"`
	HasVideo       bool     `json:"has_video"`
	MaterialHTML   string   `json:"material_html"`
	SectionLinks   []string `json:"section_links"`
}

// ScrapeLessons authenticates once, discovers enrolled courses, and scrapes
// 2-level lessons, sections, HTML/Markdown, links, inline cover images, and
// FlowPaper PDFs under ReadOnlyPolicy.
func (s *ChromeScraper) ScrapeLessons(ctx context.Context, opts ScrapeOptions) (model.Snapshot, error) {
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

	for _, course := range courses {
		if err := ctx.Err(); err != nil {
			return snap, err
		}

		lessons, err := s.scrapeCourseLessonsList(ctx, browserCtx, course, opts.MaxLessons)
		if err != nil {
			if errors.Is(err, ErrPasswordChangeRequired) || errors.Is(err, ErrSessionExpired) {
				return snap, err
			}
			if s.logf != nil {
				s.logf("warning: course %s (%s) lessons list failed: %v", course.ID, course.RawTitle, err)
			}
			continue
		}
		snap.Lessons = append(snap.Lessons, lessons...)

		for _, lesson := range lessons {
			if err := ctx.Err(); err != nil {
				return snap, err
			}
			sections, docs, err := s.scrapeLessonSections(ctx, browserCtx, lesson)
			if err != nil {
				if errors.Is(err, ErrPasswordChangeRequired) || errors.Is(err, ErrSessionExpired) {
					return snap, err
				}
				if s.logf != nil {
					s.logf("warning: lesson %s (%s) sections failed: %v", lesson.ID, lesson.Title, err)
				}
				continue
			}
			snap.Sections = append(snap.Sections, sections...)
			snap.Documents = append(snap.Documents, docs...)
		}
	}

	return snap, nil
}

func (s *ChromeScraper) scrapeCourseLessonsList(
	ctx context.Context,
	browserCtx context.Context,
	course model.Course,
	maxLessons int,
) ([]model.Lesson, error) {
	listURL := s.resolveURL("/student_lessons/list/" + course.ID)
	if s.policy != nil && !s.policy.IsAllowedDetailURL(listURL) {
		return nil, fmt.Errorf("read-only policy rejected lessons list URL %s", listURL)
	}

	stepCtx, cancel := context.WithTimeout(browserCtx, sectionLoadTimeout)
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
		return nil, fmt.Errorf("read lessons list URL: %w", err)
	}
	if redirErr := detectSessionRedirect(finalURL); redirErr != nil {
		return nil, redirErr
	}

	rawCards, err := chromedp.Run(stepCtx, chromedp.Evaluate[[]rawLessonCard](`(() => {
		const anchors = document.querySelectorAll('a[href*="/student_lesson/show/"]');
		const out = [];
		for (const a of anchors) {
			const href = a.getAttribute('href') || '';
			if (!href.includes('lesson_id=')) continue;
			const card = a.closest('.lesson_block, .block, .card, li, .grid-item') || a;
			const titleEl = card.querySelector('h3.class_name.evo-lesson-name') || a.querySelector('h3.class_name') || a.querySelector('h3');
			const dateEl = card.querySelector('.label_box_wrap > .label.box') || card.querySelector('.label_box_wrap .label');
			const footerEl = card.querySelector('.footer > .label') || card.querySelector('.footer .label');
			const title = (titleEl ? titleEl.innerText : (a.innerText || a.getAttribute('title') || '')).replace(/\s+/g, ' ').trim();
			const dateLabel = dateEl ? dateEl.innerText.replace(/\s+/g, ' ').trim() : '';
			const sectionLabel = footerEl ? footerEl.innerText.replace(/\s+/g, ' ').trim() : '';
			out.push({ href, title, date_label: dateLabel, section_label: sectionLabel });
		}
		return out;
	})()`))
	if err != nil {
		return nil, fmt.Errorf("extract lesson cards for course %s: %w", course.ID, err)
	}

	now := time.Now().UTC()
	seen := make(map[string]struct{}, len(rawCards))
	lessons := make([]model.Lesson, 0, len(rawCards))

	for _, card := range rawCards {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		absURL := s.resolveURL(card.Href)
		lessonID := extractQueryParam(absURL, "lesson_id")
		if lessonID == "" {
			continue
		}
		if _, dup := seen[lessonID]; dup {
			continue
		}
		seen[lessonID] = struct{}{}

		lessons = append(lessons, model.Lesson{
			ID:            lessonID,
			CourseID:      course.ID,
			Title:         strings.TrimSpace(card.Title),
			Position:      len(lessons) + 1,
			DateLabel:     strings.TrimSpace(card.DateLabel),
			SectionCount:  parseLeadingInt(card.SectionLabel),
			URL:           absURL,
			LastScrapedAt: now,
		})

		if maxLessons > 0 && len(lessons) >= maxLessons {
			break
		}
	}

	return lessons, nil
}

func (s *ChromeScraper) scrapeLessonSections(
	ctx context.Context,
	browserCtx context.Context,
	lesson model.Lesson,
) ([]model.LessonSection, []model.LessonDocument, error) {
	queue := []string{lesson.URL}
	visited := make(map[string]struct{})
	queued := map[string]struct{}{canonicalSectionKey(lesson.URL): {}}

	var sections []model.LessonSection
	var documents []model.LessonDocument

	for len(queue) > 0 && len(visited) < maxSectionsPerLesson {
		if err := ctx.Err(); err != nil {
			return sections, documents, err
		}

		nextURL := queue[0]
		queue = queue[1:]

		key := canonicalSectionKey(nextURL)
		if _, done := visited[key]; done {
			continue
		}
		if s.policy != nil && !s.policy.IsAllowedDetailURL(nextURL) {
			if s.logf != nil {
				s.logf("skipping disallowed section URL %s", nextURL)
			}
			continue
		}
		visited[key] = struct{}{}

		page, err := s.loadSectionPage(browserCtx, nextURL)
		if err != nil {
			if s.logf != nil {
				s.logf("warning: load section %s failed: %v", nextURL, err)
			}
			continue
		}
		if redirErr := detectSessionRedirect(page.URL); redirErr != nil {
			return sections, documents, redirErr
		}

		// Record final URL key as visited too (e.g. initial lesson URL without section_id
		// redirects to ?lesson_id=<id>&section_id=<first_sec_id>).
		finalKey := canonicalSectionKey(page.URL)
		visited[finalKey] = struct{}{}

		now := time.Now().UTC()
		position := len(sections) + 1
		sectionID := extractQueryParam(page.URL, "section_id")
		if sectionID == "" {
			sectionID = fmt.Sprintf("%s-sec-%d", lesson.ID, position)
		}

		// 1. Check if this section redirected to an assessment page.
		if _, assessmentID, isAssessment := ClassifyAssessmentRedirect(page.URL); isAssessment {
			sections = append(sections, model.LessonSection{
				ID:                 sectionID,
				LessonID:           lesson.ID,
				Title:              strings.TrimSpace(page.Title),
				Position:           position,
				URL:                page.URL,
				ContentKind:        model.ContentKindAssessmentLink,
				LinkedAssessmentID: assessmentID,
				LastScrapedAt:      now,
			})
			// Never interact with redirected assessment pages.
			continue
		}

		// Enqueue discovered a.sectionLink URLs for this lesson (preserving order).
		for _, href := range page.SectionLinks {
			resolved := s.resolveURL(href)
			if resolved == "" {
				continue
			}
			// Stay scoped to the current lesson when sectionLink has a lesson_id.
			if lid := extractQueryParam(resolved, "lesson_id"); lid != "" && lid != lesson.ID {
				continue
			}
			k := canonicalSectionKey(resolved)
			if _, seen := visited[k]; seen {
				continue
			}
			if _, inQ := queued[k]; inQ {
				continue
			}
			queued[k] = struct{}{}
			queue = append(queue, resolved)
		}

		sec := model.LessonSection{
			ID:            sectionID,
			LessonID:      lesson.ID,
			Title:         strings.TrimSpace(page.Title),
			Position:      position,
			URL:           page.URL,
			ContentKind:   model.ContentKindHTML,
			LastScrapedAt: now,
		}

		// 2. FlowPaper PDF detection & capture.
		if page.HasFlowPaper {
			sec.ContentKind = model.ContentKindFlowPaperPDF
			var pdfURL string
			if found := ExtractFlowPaperPDFURLFromScripts(page.Scripts); found != "" {
				pdfURL = s.resolveURL(found)
			}
			if pdfURL != "" {
				neoFileID, filename := parseNEOFileInfo(pdfURL)
				if filename == "" {
					filename = sectionID + ".pdf"
				}
				doc := model.LessonDocument{
					ID:           fmt.Sprintf("%s-pdf-%s", sectionID, nonEmpty(neoFileID, strconv.Itoa(len(documents)+1))),
					SectionID:    sectionID,
					NEOFileID:    neoFileID,
					Filename:     filename,
					Source:       model.DocumentSourceFlowPaperPDF,
					SourceURL:    pdfURL,
					DiscoveredAt: now,
				}
				if pc := ParsePageCount(page.TotalPagesText); pc > 0 {
					doc.PageCount = &pc
				}
				if data, _, dlErr := s.downloadWithCookies(ctx, browserCtx, pdfURL); dlErr == nil {
					if s.blobStore != nil {
						if meta, putErr := s.blobStore.Put(ctx, data, ".pdf"); putErr == nil {
							doc.StorageKey = meta.StorageKey
							doc.SizeBytes = meta.SizeBytes
							doc.SHA256 = meta.SHA256
						} else if s.logf != nil {
							s.logf("warning: store FlowPaper PDF %s failed: %v", filename, putErr)
						}
					} else {
						doc.SizeBytes = int64(len(data))
					}
				} else if s.logf != nil {
					s.logf("warning: download FlowPaper PDF %s failed: %v", pdfURL, dlErr)
				}
				documents = append(documents, doc)
			}
		} else if page.HasVideo {
			sec.ContentKind = model.ContentKindVideo
		}

		// 3. Extract Markdown, hyperlinks, and inline images from .materialStyle HTML.
		if strings.TrimSpace(page.MaterialHTML) != "" {
			md, links, images, parseErr := HTMLToMarkdown(page.MaterialHTML, s.cfg.NEOBaseURL)
			if parseErr == nil {
				sec.BodyMarkdown = md
				sec.Links = links
				if len(images) > 0 {
					imgURL := images[0]
					sec.CoverImageURL = imgURL
					if data, contentType, dlErr := s.downloadWithCookies(ctx, browserCtx, imgURL); dlErr == nil {
						ext := inferImageExt(imgURL, contentType)
						neoFileID, filename := parseNEOFileInfo(imgURL)
						if filename == "" {
							filename = sectionID + "-cover" + ext
						}
						imgDoc := model.LessonDocument{
							ID:           fmt.Sprintf("%s-img-%s", sectionID, nonEmpty(neoFileID, "1")),
							SectionID:    sectionID,
							NEOFileID:    neoFileID,
							Filename:     filename,
							Source:       model.DocumentSourceInlineImage,
							SourceURL:    imgURL,
							DiscoveredAt: now,
						}
						if s.blobStore != nil {
							if meta, putErr := s.blobStore.Put(ctx, data, ext); putErr == nil {
								sec.CoverImageStorageKey = meta.StorageKey
								imgDoc.StorageKey = meta.StorageKey
								imgDoc.SizeBytes = meta.SizeBytes
								imgDoc.SHA256 = meta.SHA256
							} else if s.logf != nil {
								s.logf("warning: store inline image %s failed: %v", imgURL, putErr)
							}
						} else {
							imgDoc.SizeBytes = int64(len(data))
						}
						documents = append(documents, imgDoc)
					} else if s.logf != nil {
						s.logf("warning: download inline image %s failed: %v", imgURL, dlErr)
					}
				}
			}
		}

		sections = append(sections, sec)
	}

	return sections, documents, nil
}

func (s *ChromeScraper) loadSectionPage(browserCtx context.Context, targetURL string) (rawSectionPage, error) {
	stepCtx, cancel := context.WithTimeout(browserCtx, sectionLoadTimeout)
	defer cancel()

	if err := chromedp.Do(stepCtx,
		chromedp.Navigate(targetURL),
		chromedp.WaitReady(chromedp.CSS("body")),
		chromedp.Sleep(1200*time.Millisecond),
	); err != nil {
		return rawSectionPage{}, fmt.Errorf("navigate to %s: %w", targetURL, err)
	}

	page, err := chromedp.Run(stepCtx, chromedp.Evaluate[rawSectionPage](`(() => {
		const url = window.location.href || '';
		const titleEl = document.querySelector('#fixedSectionHeader h2') ||
			document.querySelector('.lesson-section-title') ||
			document.querySelector('#centreColumn h2') ||
			document.querySelector('h1, h2');
		const title = titleEl ? (titleEl.innerText || titleEl.textContent || '').replace(/\s+/g, ' ').trim() : '';

		const hasFlowPaper = !!document.querySelector('.flowpaper_viewer_container, .flowpaper_viewer_wrap');
		const pagesEl = document.querySelector('span.flowpaper_lblTotalPages');
		const totalPagesText = pagesEl ? (pagesEl.innerText || pagesEl.textContent || '').trim() : '';

		const scripts = [];
		if (hasFlowPaper) {
			const seenScripts = new Set();
			const addScript = (sc) => {
				if (!sc || seenScripts.has(sc)) return;
				const txt = sc.textContent || '';
				if (!txt) return;
				seenScripts.add(sc);
				scripts.push(txt);
			};
			// Prioritize inline scripts inside the FlowPaper viewer wrapper/container.
			for (const sc of document.querySelectorAll('.flowpaper_viewer_wrap script, .flowpaper_viewer_container script')) {
				addScript(sc);
			}
			// Next, any script on the page mentioning PDFFile.
			for (const sc of document.querySelectorAll('script')) {
				const txt = sc.textContent || '';
				if (txt.includes('PDFFile')) addScript(sc);
			}
			// Finally, any script mentioning /files/ and .pdf as fallback.
			for (const sc of document.querySelectorAll('script')) {
				const txt = sc.textContent || '';
				if (txt.includes('/files/') && txt.toLowerCase().includes('.pdf')) addScript(sc);
			}
		}

		const hasVideo = !!document.querySelector('.resource-flowplayer-video, div.flowplayer');

		const matEl = document.querySelector('#centreColumn > .lesson-body-content > .max_user_content_width > .widget-view-mode > .materialStyle') ||
			document.querySelector('.lesson-body-content .materialStyle');
		const materialHTML = matEl ? matEl.innerHTML : '';

		const sectionLinks = [];
		for (const a of document.querySelectorAll('a.sectionLink')) {
			const href = a.getAttribute('href') || '';
			if (href) sectionLinks.push(href);
		}

		return {
			url,
			title,
			has_flowpaper: hasFlowPaper,
			total_pages_text: totalPagesText,
			scripts,
			has_video: hasVideo,
			material_html: materialHTML,
			section_links: sectionLinks,
		};
	})()`))
	if err != nil {
		return rawSectionPage{}, fmt.Errorf("evaluate section DOM at %s: %w", targetURL, err)
	}
	return page, nil
}

// selectTargetCourses filters discovered courses by ScrapeOptions. If
// opts.CourseID is explicitly set and not present in the active enrolled list
// (e.g. a completed/previously-enrolled course), it synthesizes an inactive
// Course entry so --course=<id> works for archived courses too.
func selectTargetCourses(
	courses []model.Course,
	opts ScrapeOptions,
	resolveURL func(string) string,
	now time.Time,
) []model.Course {
	if targetID := strings.TrimSpace(opts.CourseID); targetID != "" {
		for _, c := range courses {
			if c.ID == targetID {
				return []model.Course{c}
			}
		}
		return []model.Course{
			{
				ID:            targetID,
				URL:           resolveURL("/student_class/show/" + targetID),
				IsActive:      false,
				LastScrapedAt: now,
			},
		}
	}
	if opts.MaxCourses > 0 && len(courses) > opts.MaxCourses {
		return courses[:opts.MaxCourses]
	}
	return courses
}

// ClassifyAssessmentRedirect reports whether rawURL is a NEO LMS assessment
// detail page (/student_(quiz|dropbox|freeform|offline)_assignment/show/<id>).
func ClassifyAssessmentRedirect(rawURL string) (model.AssessmentKind, string, bool) {
	m := assessmentRedirectRe.FindStringSubmatch(strings.TrimSpace(rawURL))
	if len(m) < 3 {
		return "", "", false
	}
	switch strings.ToLower(m[1]) {
	case "quiz":
		return model.AssessmentKindQuiz, m[2], true
	case "dropbox":
		return model.AssessmentKindDropbox, m[2], true
	case "freeform":
		return model.AssessmentKindFreeform, m[2], true
	case "offline":
		return model.AssessmentKindOffline, m[2], true
	default:
		return "", "", false
	}
}

// ExtractFlowPaperPDFURL extracts the underlying PDF URL from a single inline
// FlowPaper <script> block (preferring PDFFile, falling back to /files/...pdf).
func ExtractFlowPaperPDFURL(script string) string {
	return ExtractFlowPaperPDFURLFromScripts([]string{script})
}

// ExtractFlowPaperPDFURLFromScripts searches a list of inline <script> blocks
// for a FlowPaper PDF URL, doing a full first pass for explicit PDFFile entries
// before falling back to /files/<id>/...pdf URLs so decoy /files/ assets (such
// as theme stylesheets) never shadow the real FlowPaper PDF.
func ExtractFlowPaperPDFURLFromScripts(scripts []string) string {
	for _, script := range scripts {
		if m := flowPaperPDFFileRe.FindStringSubmatch(script); len(m) >= 2 {
			return strings.TrimSpace(html.UnescapeString(m[1]))
		}
	}
	for _, script := range scripts {
		if m := neoFilesPDFRe.FindStringSubmatch(script); len(m) >= 2 {
			return strings.TrimSpace(html.UnescapeString(m[1]))
		}
	}
	return ""
}

// ParsePageCount parses FlowPaper's total-page label (e.g. "/ 55" or "1 / 55")
// and returns the integer page count, or 0 if not parseable.
func ParsePageCount(raw string) int {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0
	}
	if m := pageCountSlashRe.FindStringSubmatch(trimmed); len(m) >= 2 {
		if n, err := strconv.Atoi(m[1]); err == nil && n > 0 {
			return n
		}
	}
	if m := digitsRe.FindString(trimmed); m != "" {
		if n, err := strconv.Atoi(m); err == nil && n > 0 {
			return n
		}
	}
	return 0
}

// HTMLToMarkdown converts a lesson section's HTML fragment into clean Markdown
// and extracts deduplicated hyperlinks and inline image URLs (resolved against baseURL).
func HTMLToMarkdown(rawHTML, baseURL string) (string, []model.Link, []string, error) {
	trimmed := strings.TrimSpace(rawHTML)
	if trimmed == "" {
		return "", nil, nil, nil
	}

	root, err := html.Parse(strings.NewReader("<html><body>" + trimmed + "</body></html>"))
	if err != nil {
		return "", nil, nil, fmt.Errorf("parse html: %w", err)
	}

	var b strings.Builder
	var links []model.Link
	var images []string
	seenLinks := make(map[string]struct{})
	seenImages := make(map[string]struct{})

	var walk func(n *html.Node, listDepth int, orderedIdx *int)
	walk = func(n *html.Node, listDepth int, orderedIdx *int) {
		switch n.Type {
		case html.TextNode:
			txt := inlineSpaceRe.ReplaceAllString(strings.ReplaceAll(n.Data, "\u00a0", " "), " ")
			txt = strings.ReplaceAll(txt, "\r\n", "\n")
			txt = strings.ReplaceAll(txt, "\n", " ")
			b.WriteString(txt)
			return

		case html.ElementNode:
			tag := strings.ToLower(n.Data)
			switch tag {
			case "script", "style", "noscript":
				return
			case "br":
				b.WriteString("\n")
				return
			case "hr":
				b.WriteString("\n\n---\n\n")
				return
			case "h1", "h2", "h3", "h4", "h5", "h6":
				level := int(tag[1] - '0')
				b.WriteString("\n\n" + strings.Repeat("#", level) + " ")
				for c := n.FirstChild; c != nil; c = c.NextSibling {
					walk(c, listDepth, nil)
				}
				b.WriteString("\n\n")
				return
			case "p", "div", "section", "article":
				b.WriteString("\n\n")
				for c := n.FirstChild; c != nil; c = c.NextSibling {
					walk(c, listDepth, nil)
				}
				b.WriteString("\n\n")
				return
			case "blockquote":
				var sub strings.Builder
				prev := b
				b = sub
				for c := n.FirstChild; c != nil; c = c.NextSibling {
					walk(c, listDepth, nil)
				}
				quoted := strings.TrimSpace(b.String())
				b = prev
				if quoted != "" {
					b.WriteString("\n\n")
					for _, line := range strings.Split(quoted, "\n") {
						b.WriteString("> " + strings.TrimSpace(line) + "\n")
					}
					b.WriteString("\n")
				}
				return
			case "strong", "b":
				prev := b
				b = strings.Builder{}
				for c := n.FirstChild; c != nil; c = c.NextSibling {
					walk(c, listDepth, nil)
				}
				inner := strings.TrimSpace(b.String())
				b = prev
				if inner != "" {
					b.WriteString("**" + inner + "**")
				}
				return
			case "em", "i":
				prev := b
				b = strings.Builder{}
				for c := n.FirstChild; c != nil; c = c.NextSibling {
					walk(c, listDepth, nil)
				}
				inner := strings.TrimSpace(b.String())
				b = prev
				if inner != "" {
					b.WriteString("*" + inner + "*")
				}
				return
			case "code":
				inner := strings.TrimSpace(collectPlainText(n))
				if inner != "" {
					b.WriteString("`" + inner + "`")
				}
				return
			case "pre":
				inner := strings.TrimSpace(collectPlainText(n))
				if inner != "" {
					b.WriteString("\n\n```\n" + inner + "\n```\n\n")
				}
				return
			case "ul":
				b.WriteString("\n")
				for c := n.FirstChild; c != nil; c = c.NextSibling {
					walk(c, listDepth+1, nil)
				}
				b.WriteString("\n")
				return
			case "ol":
				b.WriteString("\n")
				idx := 0
				for c := n.FirstChild; c != nil; c = c.NextSibling {
					walk(c, listDepth+1, &idx)
				}
				b.WriteString("\n")
				return
			case "li":
				indent := strings.Repeat("  ", max(listDepth-1, 0))
				prefix := "- "
				if orderedIdx != nil {
					*orderedIdx++
					prefix = fmt.Sprintf("%d. ", *orderedIdx)
				}
				b.WriteString("\n" + indent + prefix)
				for c := n.FirstChild; c != nil; c = c.NextSibling {
					walk(c, listDepth, nil)
				}
				return
			case "a":
				href := strings.TrimSpace(getAttr(n, "href"))
				text := strings.TrimSpace(inlineSpaceRe.ReplaceAllString(collectPlainText(n), " "))
				resolved := resolveRelativeURL(baseURL, href)
				if resolved != "" && !strings.HasPrefix(strings.ToLower(resolved), "javascript:") {
					if _, dup := seenLinks[resolved]; !dup {
						seenLinks[resolved] = struct{}{}
						links = append(links, model.Link{
							Text: nonEmpty(text, resolved),
							URL:  resolved,
						})
					}
					if text != "" {
						b.WriteString(fmt.Sprintf("[%s](%s)", text, resolved))
					} else {
						b.WriteString(resolved)
					}
					return
				}
				if text != "" {
					b.WriteString(text)
				}
				return
			case "img":
				src := strings.TrimSpace(getAttr(n, "src"))
				if src != "" && !strings.HasPrefix(strings.ToLower(src), "data:") {
					resolved := resolveRelativeURL(baseURL, src)
					if resolved != "" {
						if _, dup := seenImages[resolved]; !dup {
							seenImages[resolved] = struct{}{}
							images = append(images, resolved)
						}
					}
				}
				return
			}
		}

		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c, listDepth, orderedIdx)
		}
	}

	walk(root, 0, nil)

	lines := strings.Split(b.String(), "\n")
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], " \t")
		if !strings.HasPrefix(lines[i], "  ") && !strings.HasPrefix(lines[i], "\t") {
			lines[i] = strings.TrimLeft(lines[i], " ")
		}
	}
	cleaned := strings.TrimSpace(multiNewlineRe.ReplaceAllString(strings.Join(lines, "\n"), "\n\n"))
	return cleaned, links, images, nil
}

// detectSessionRedirect checks if NEO LMS redirected a scrape navigation to
// a login wall or forced password-change page.
func detectSessionRedirect(rawURL string) error {
	lower := strings.ToLower(strings.TrimSpace(rawURL))
	if strings.Contains(lower, "/change_password") {
		return fmt.Errorf("%w (url: %s)", ErrPasswordChangeRequired, rawURL)
	}
	if strings.Contains(lower, "/site/not_logged_in") || strings.Contains(lower, "/log_in") {
		return fmt.Errorf("%w (url: %s)", ErrSessionExpired, rawURL)
	}
	return nil
}

func collectPlainText(n *html.Node) string {
	if n.Type == html.TextNode {
		return strings.ReplaceAll(n.Data, "\u00a0", " ")
	}
	var b strings.Builder
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		b.WriteString(collectPlainText(c))
	}
	return b.String()
}

func getAttr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, key) {
			return a.Val
		}
	}
	return ""
}

func extractQueryParam(rawURL, key string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(u.Query().Get(key))
}

func canonicalSectionKey(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return strings.TrimSpace(rawURL)
	}
	q := u.Query()
	lessonID := q.Get("lesson_id")
	sectionID := q.Get("section_id")
	if sectionID != "" {
		return u.Path + "?lesson_id=" + lessonID + "&section_id=" + sectionID
	}
	if lessonID != "" {
		return u.Path + "?lesson_id=" + lessonID
	}
	return u.Path
}

func parseLeadingInt(raw string) int {
	m := digitsRe.FindString(raw)
	if m == "" {
		return 0
	}
	n, err := strconv.Atoi(m)
	if err != nil {
		return 0
	}
	return n
}

func parseNEOFileInfo(rawURL string) (neoFileID, filename string) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return "", ""
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	for i := 0; i < len(parts); i++ {
		if strings.EqualFold(parts[i], "files") && i+2 < len(parts) {
			neoFileID = parts[i+1]
			name := parts[i+2]
			if unescaped, uErr := url.PathUnescape(name); uErr == nil {
				name = unescaped
			}
			return neoFileID, name
		}
	}
	base := path.Base(u.Path)
	if base != "" && base != "." && base != "/" {
		if unescaped, uErr := url.PathUnescape(base); uErr == nil {
			base = unescaped
		}
		return "", base
	}
	return "", ""
}

func inferImageExt(rawURL, contentType string) string {
	if u, err := url.Parse(strings.TrimSpace(rawURL)); err == nil {
		ext := strings.ToLower(path.Ext(u.Path))
		switch ext {
		case ".png", ".jpg", ".jpeg", ".webp", ".gif", ".svg":
			return ext
		}
	}
	if mediaType, _, err := mime.ParseMediaType(contentType); err == nil {
		switch strings.ToLower(mediaType) {
		case "image/png":
			return ".png"
		case "image/jpeg":
			return ".jpg"
		case "image/webp":
			return ".webp"
		case "image/gif":
			return ".gif"
		case "image/svg+xml":
			return ".svg"
		}
	}
	return ".png"
}

func nonEmpty(primary, fallback string) string {
	if strings.TrimSpace(primary) != "" {
		return strings.TrimSpace(primary)
	}
	return fallback
}
