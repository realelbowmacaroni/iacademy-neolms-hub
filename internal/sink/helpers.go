package sink

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"mime"
	"net/http"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/model"
)

const (
	// DefaultMaxFileBytes is the default per-file Notion upload cap (20 MiB).
	DefaultMaxFileBytes int64 = 20 * 1024 * 1024
	// maxRichTextRunes is Notion's 2000-character limit per rich_text content element.
	maxRichTextRunes = 1900
)

var (
	// activeTermPattern matches iACADEMY active-term tokens such as Term2-SY25-26.
	activeTermPattern = regexp.MustCompile(`(?i)Term\d+-SY\d+-\d+`)
	// termTokenPattern extracts the "TermN" prefix for Semester mapping (e.g., Term2 -> SM 2).
	termTokenPattern = regexp.MustCompile(`(?i)(Term\d+)`)
	// defaultNonCoursePatterns excludes known non-course NEO LMS entries.
	defaultNonCoursePatterns = []string{
		"operation manual",
		"gch",
		"student handbook",
		"program hub",
	}
)

// curatedCourseCovers is a curated set of public-domain Wikimedia Commons and NASA
// photographs assigned deterministically to auto-created learning topics pages.
// Never AI-generated.
var curatedCourseCovers = []string{
	// NASA Apollo 17 "The Blue Marble" (Public Domain, Wikimedia Commons)
	"https://upload.wikimedia.org/wikipedia/commons/9/97/The_Earth_seen_from_Apollo_17.jpg",
	// NASA/ESA Hubble Space Telescope — Pillars of Creation (Public Domain, Wikimedia Commons)
	"https://upload.wikimedia.org/wikipedia/commons/6/68/Pillars_of_creation_2014_HST_WFC3-UVIS_full-res_denoised.jpg",
	// NASA/ESA/CSA James Webb Space Telescope — Carina Nebula (Public Domain, Wikimedia Commons)
	"https://upload.wikimedia.org/wikipedia/commons/b/bf/Webb%27s_First_Deep_Field.jpg",
	// NASA ISS Earth Horizon / Aurora Australis (Public Domain, Wikimedia Commons)
	"https://upload.wikimedia.org/wikipedia/commons/d/d3/ISS-40_Thunderheads_near_the_horizon.jpg",
	// NASA Mars Reconnaissance Orbiter — Gale Crater (Public Domain, Wikimedia Commons)
	"https://upload.wikimedia.org/wikipedia/commons/0/02/OSIRIS_Mars_true_color.jpg",
	// Wikimedia Commons Public Domain — Great Wave off Kanagawa (Hokusai, Public Domain)
	"https://upload.wikimedia.org/wikipedia/commons/0/0a/The_Great_Wave_off_Kanagawa.jpg",
	// Wikimedia Commons Public Domain — Starry Night (Van Gogh, Public Domain)
	"https://upload.wikimedia.org/wikipedia/commons/e/ea/Van_Gogh_-_Starry_Night_-_Google_Art_Project.jpg",
	// NASA/JPL Cassini — Saturn Equinox (Public Domain, Wikimedia Commons)
	"https://upload.wikimedia.org/wikipedia/commons/c/c7/Saturn_during_Equinox.jpg",
}

// selectCourseCover deterministically picks a curated public-domain cover URL for a course.
func selectCourseCover(courseID string) string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(courseID))
	idx := int(h.Sum32()) % len(curatedCourseCovers)
	return curatedCourseCovers[idx]
}

// shouldSyncCourse reports whether a NEO LMS course entry should be synced to
// Notion's `learning topics` database.
//
// Rules:
//  1. Must be active (`IsActive == true`).
//  2. Excluded if it matches any configured CourseDenylist pattern.
//  3. Included if it matches any configured CourseAllowlist pattern.
//  4. Excluded if it matches a known non-course entry (e.g., Operation Manual, GCH).
//  5. Must match the active-term pattern `Term\d+-SY\d+-\d+` in Term or RawTitle.
func shouldSyncCourse(c model.Course, allowlist, denylist []*regexp.Regexp) bool {
	if !c.IsActive {
		return false
	}

	candidates := []string{c.RawTitle, c.Code, c.Term, c.ID}
	if matchesAnyPattern(denylist, candidates...) {
		return false
	}
	if len(allowlist) > 0 && matchesAnyPattern(allowlist, candidates...) {
		return true
	}

	lowerTitle := strings.ToLower(strings.TrimSpace(c.RawTitle))
	lowerCode := strings.ToLower(strings.TrimSpace(c.Code))
	for _, blocked := range defaultNonCoursePatterns {
		if strings.Contains(lowerTitle, blocked) || lowerCode == blocked {
			return false
		}
	}

	return activeTermPattern.MatchString(c.Term) || activeTermPattern.MatchString(c.RawTitle)
}

func compileFilterPatterns(raw []string) ([]*regexp.Regexp, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make([]*regexp.Regexp, 0, len(raw))
	for _, p := range raw {
		trimmed := strings.TrimSpace(p)
		if trimmed == "" {
			continue
		}
		re, err := regexp.Compile("(?i)" + trimmed)
		if err != nil {
			return nil, fmt.Errorf("compile course filter pattern %q: %w", p, err)
		}
		out = append(out, re)
	}
	return out, nil
}

func matchesAnyPattern(patterns []*regexp.Regexp, values ...string) bool {
	for _, re := range patterns {
		for _, v := range values {
			if v != "" && re.MatchString(v) {
				return true
			}
		}
	}
	return false
}

var (
	// validLearningTopicSemesters matches the exact live Study Hub `learning topics.Semester` options.
	validLearningTopicSemesters = map[string]bool{
		"SM 1":       true,
		"SM 2":       true,
		"Self Study": true,
	}
)

// resolveSemester maps a course's Term token (e.g. "Term2-SY25-26") via termMap
// (e.g. {"Term2": "SM 2"}), constrained strictly to existing live Study Hub
// `learning topics.Semester` options ("SM 1", "SM 2", "Self Study").
func resolveSemester(c model.Course, termMap map[string]string, activeSemester string) string {
	token := termTokenPattern.FindString(c.Term)
	if token == "" {
		token = termTokenPattern.FindString(c.RawTitle)
	}
	if token != "" {
		for k, v := range termMap {
			if strings.EqualFold(strings.TrimSpace(k), token) {
				if val := strings.TrimSpace(v); validLearningTopicSemesters[val] {
					return val
				}
			}
		}
	}
	if val := strings.TrimSpace(activeSemester); validLearningTopicSemesters[val] {
		return val
	}
	return "SM 2"
}

// buildAssessmentDueDate constructs the Notion `date` property value for an assessment
// in Asia/Manila (+08:00):
//   - Quiz window (OpensAt != nil && DueAt != nil && OpensAt.Before(*DueAt)):
//     timed start -> end range in +08:00.
//   - Single due date (DueAt != nil):
//     date-only "YYYY-MM-DD" when !DueHasTime; RFC3339 (+08:00) when DueHasTime.
//   - OpensAt only (OpensAt != nil && DueAt == nil):
//     timed RFC3339 (+08:00) start.
//   - Neither set: returns nil (omit Due Date).
func buildAssessmentDueDate(a model.Assessment, loc *time.Location) map[string]any {
	if loc == nil {
		loc = model.ManilaLocation()
	}

	if a.Kind == model.AssessmentKindQuiz && a.OpensAt != nil && a.DueAt != nil && a.OpensAt.Before(*a.DueAt) {
		start := a.OpensAt.In(loc).Format(time.RFC3339)
		end := a.DueAt.In(loc).Format(time.RFC3339)
		return map[string]any{
			"date": map[string]any{
				"start": start,
				"end":   end,
			},
		}
	}

	if a.DueAt != nil {
		due := a.DueAt.In(loc)
		var start string
		if a.DueHasTime {
			start = due.Format(time.RFC3339)
		} else {
			start = due.Format("2006-01-02")
		}
		return map[string]any{
			"date": map[string]any{
				"start": start,
			},
		}
	}

	if a.OpensAt != nil {
		return map[string]any{
			"date": map[string]any{
				"start": a.OpensAt.In(loc).Format(time.RFC3339),
			},
		}
	}

	return nil
}

// assessmentTypeLabel maps an assessment strictly to the existing live Study Hub
// `school planner.type` select options: ["task", "event", "study", "homework", "test", "quiz", "tracking"].
func assessmentTypeLabel(a model.Assessment) string {
	cat := strings.ToLower(strings.TrimSpace(a.Category))
	switch {
	case a.Kind == model.AssessmentKindQuiz || strings.Contains(cat, "quiz"):
		return "quiz"
	case strings.Contains(cat, "exam") || strings.Contains(cat, "test") || strings.Contains(cat, "midterm") || strings.Contains(cat, "final"):
		return "test"
	case a.Kind == model.AssessmentKindDropbox || a.Kind == model.AssessmentKindFreeform || a.Kind == model.AssessmentKindOffline:
		return "homework"
	default:
		return "task"
	}
}

// isAssessmentDone reports whether NEO LMS considers the assessment submitted or completed.
func isAssessmentDone(status model.SubmissionStatus) bool {
	return status == model.SubmissionStatusSubmitted || status == model.SubmissionStatusCompleted
}

// sectionSyncHash computes a deterministic hash covering both the LessonSection
// content and its attached LessonDocuments so adding/updating a PDF triggers a sync.
func sectionSyncHash(sec model.LessonSection, docs []model.LessonDocument) string {
	baseHash := sec.ContentHash
	if baseHash == "" {
		baseHash = model.HashLessonSection(sec)
	}
	if len(docs) == 0 {
		return baseHash
	}

	type docSig struct {
		ID         string `json:"id"`
		Filename   string `json:"filename"`
		Source     string `json:"source"`
		StorageKey string `json:"storage_key"`
		SHA256     string `json:"sha256"`
		SizeBytes  int64  `json:"size_bytes"`
	}
	sigs := make([]docSig, len(docs))
	for i, d := range docs {
		sigs[i] = docSig{
			ID:         d.ID,
			Filename:   d.Filename,
			Source:     string(d.Source),
			StorageKey: d.StorageKey,
			SHA256:     d.SHA256,
			SizeBytes:  d.SizeBytes,
		}
	}
	sort.Slice(sigs, func(i, j int) bool { return sigs[i].ID < sigs[j].ID })

	raw, _ := json.Marshal(struct {
		SectionHash string   `json:"section_hash"`
		Docs        []docSig `json:"docs"`
	}{
		SectionHash: baseHash,
		Docs:        sigs,
	})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// Notion property and block builder helpers.

func notionTitleProp(text string) map[string]any {
	return map[string]any{
		"title": []map[string]any{
			{
				"type": "text",
				"text": map[string]any{"content": truncateRunes(text, maxRichTextRunes)},
			},
		},
	}
}

func notionRichTextProp(text string) map[string]any {
	return map[string]any{
		"rich_text": []map[string]any{
			{
				"type": "text",
				"text": map[string]any{"content": truncateRunes(text, maxRichTextRunes)},
			},
		},
	}
}

func notionSelectProp(name string) map[string]any {
	return map[string]any{
		"select": map[string]any{"name": name},
	}
}

func notionURLProp(url string) map[string]any {
	return map[string]any{
		"url": url,
	}
}

func notionRelationProp(pageIDs ...string) map[string]any {
	rels := make([]map[string]any, 0, len(pageIDs))
	for _, id := range pageIDs {
		if strings.TrimSpace(id) != "" {
			rels = append(rels, map[string]any{"id": id})
		}
	}
	return map[string]any{"relation": rels}
}

func notionCheckboxProp(checked bool) map[string]any {
	return map[string]any{"checkbox": checked}
}

func notionParagraphBlocks(markdown string) []any {
	trimmed := strings.TrimSpace(markdown)
	if trimmed == "" {
		return nil
	}
	paragraphs := strings.Split(trimmed, "\n\n")
	var blocks []any
	for _, p := range paragraphs {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		for _, chunk := range chunkRunes(p, maxRichTextRunes) {
			blocks = append(blocks, map[string]any{
				"object": "block",
				"type":   "paragraph",
				"paragraph": map[string]any{
					"rich_text": []map[string]any{
						{
							"type": "text",
							"text": map[string]any{"content": chunk},
						},
					},
				},
			})
		}
	}
	return blocks
}

func notionLinkBookmarkBlocks(links []model.Link) []any {
	if len(links) == 0 {
		return nil
	}
	var blocks []any
	for _, l := range links {
		u := strings.TrimSpace(l.URL)
		if u == "" || (!strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://")) {
			continue
		}
		label := strings.TrimSpace(l.Text)
		if label == "" {
			label = u
		}
		blocks = append(blocks, map[string]any{
			"object": "block",
			"type":   "bulleted_list_item",
			"bulleted_list_item": map[string]any{
				"rich_text": []map[string]any{
					{
						"type": "text",
						"text": map[string]any{
							"content": truncateRunes(label, maxRichTextRunes),
							"link":    map[string]any{"url": u},
						},
					},
				},
			},
		})
	}
	return blocks
}

// neoEntityID formats the durable identity stored in Notion's `NEO ID` rich_text property.
func neoEntityID(entityType model.EntityType, entityID string) string {
	return fmt.Sprintf("%s:%s", entityType, entityID)
}

// docAttachmentMarker returns a deterministic identifier embedded in PDF/file
// block captions so ListBlockChildren can reconcile attached Notion-hosted files
// (whose temporary signed URLs rotate on every read) without ever duplicating blocks.
func docAttachmentMarker(doc model.LessonDocument) string {
	id := strings.TrimSpace(doc.ID)
	if id == "" {
		id = strings.TrimSpace(doc.StorageKey)
	}
	if id == "" {
		id = strings.TrimSpace(doc.Filename)
	}
	return "[neolms-doc:" + id + "]"
}

func notionFileUploadBlock(uploadID, filename string, doc model.LessonDocument) map[string]any {
	captionText := strings.TrimSpace(filename)
	marker := docAttachmentMarker(doc)
	if captionText != "" {
		captionText = captionText + " " + marker
	} else {
		captionText = marker
	}
	return map[string]any{
		"object": "block",
		"type":   "file",
		"file": map[string]any{
			"type": "file_upload",
			"file_upload": map[string]any{
				"id": uploadID,
			},
			"name": filename,
			"caption": []map[string]any{
				{
					"type": "text",
					"text": map[string]any{"content": truncateRunes(captionText, maxRichTextRunes)},
				},
			},
		},
	}
}

func notionDateOnlyProp(t time.Time, loc *time.Location) map[string]any {
	if loc == nil {
		loc = model.ManilaLocation()
	}
	return map[string]any{
		"date": map[string]any{
			"start": t.In(loc).Format("2006-01-02"),
		},
	}
}

// oversizedFallbackMarker returns a deterministic identifier embedded in
// oversized fallback callouts so ListBlockChildren can deduplicate them across
// retries and subsequent section updates.
func oversizedFallbackMarker(doc model.LessonDocument) string {
	id := strings.TrimSpace(doc.ID)
	if id == "" {
		id = strings.TrimSpace(doc.StorageKey)
	}
	if id == "" {
		id = strings.TrimSpace(doc.Filename)
	}
	return "[neolms-oversized:" + id + "]"
}

// notionOversizedFallbackBlock constructs a safe, non-destructive callout block
// when a downloaded PDF or image exceeds the configured Notion per-file upload cap.
func notionOversizedFallbackBlock(doc model.LessonDocument, actualBytes, maxBytes int64, fallbackBaseURL string) map[string]any {
	var b strings.Builder
	fmt.Fprintf(&b, "Oversized attachment skipped (exceeds %s limit): %s (%s)",
		formatByteSize(maxBytes), doc.Filename, formatByteSize(actualBytes))
	if doc.SHA256 != "" {
		fmt.Fprintf(&b, "\nSHA-256: %s", doc.SHA256)
	}
	if doc.StorageKey != "" {
		fmt.Fprintf(&b, "\nStorage Key: %s", doc.StorageKey)
	}
	fmt.Fprintf(&b, "\nRef: %s", oversizedFallbackMarker(doc))

	richText := []map[string]any{
		{
			"type": "text",
			"text": map[string]any{"content": truncateRunes(b.String(), maxRichTextRunes)},
		},
	}

	if base := strings.TrimRight(strings.TrimSpace(fallbackBaseURL), "/"); base != "" {
		targetURL := base + "/api/v1/documents/" + doc.ID
		richText = append(richText, map[string]any{
			"type": "text",
			"text": map[string]any{
				"content": "\nInternal download: " + targetURL,
				"link":    map[string]any{"url": targetURL},
			},
		})
	}

	return map[string]any{
		"object": "block",
		"type":   "callout",
		"callout": map[string]any{
			"icon":      map[string]any{"type": "emoji", "emoji": "📎"},
			"rich_text": richText,
		},
	}
}

func richTextPlainText(items []RichTextItem) string {
	if len(items) == 0 {
		return ""
	}
	var b strings.Builder
	for _, rt := range items {
		if rt.PlainText != "" {
			b.WriteString(rt.PlainText)
		} else if rt.Text != nil {
			b.WriteString(rt.Text.Content)
		}
	}
	return b.String()
}

func calloutPlainText(c *CalloutBlockData) string {
	if c == nil {
		return ""
	}
	return richTextPlainText(c.RichText)
}

func isExpiredFileUploadError(err error) bool {
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	if apiErr.StatusCode != http.StatusBadRequest && apiErr.StatusCode != http.StatusNotFound {
		return false
	}
	msg := strings.ToLower(apiErr.Code + " " + apiErr.Message)
	return strings.Contains(msg, "file_upload") ||
		strings.Contains(msg, "expired") ||
		strings.Contains(msg, "upload") ||
		apiErr.Code == "object_not_found"
}

func detectContentType(filename string, fallback string) string {
	ext := strings.ToLower(filepath.Ext(filename))
	switch ext {
	case ".pdf":
		return "application/pdf"
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	}
	if ext != "" {
		if ct := mime.TypeByExtension(ext); ct != "" {
			return ct
		}
	}
	if fallback != "" {
		return fallback
	}
	return "application/octet-stream"
}

func formatByteSize(n int64) string {
	const mib = 1024 * 1024
	const kib = 1024
	switch {
	case n >= mib:
		return fmt.Sprintf("%.1f MiB", float64(n)/float64(mib))
	case n >= kib:
		return fmt.Sprintf("%.1f KiB", float64(n)/float64(kib))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

func truncateRunes(s string, max int) string {
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max])
}

func chunkRunes(s string, max int) []string {
	runes := []rune(s)
	if len(runes) <= max {
		return []string{s}
	}
	var out []string
	for len(runes) > 0 {
		n := max
		if len(runes) < n {
			n = len(runes)
		}
		out = append(out, string(runes[:n]))
		runes = runes[n:]
	}
	return out
}
