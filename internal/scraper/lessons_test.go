package scraper

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/model"
)

func TestParseCourseTitle(t *testing.T) {
	tests := []struct {
		name         string
		raw          string
		wantCode     string
		wantTerm     string
		wantSchedule string
	}{
		{
			name:         "standard course with term and schedule",
			raw:          "CS101-COURSE-Term2-SY25-26 (SAT-0900)",
			wantCode:     "CS101-COURSE",
			wantTerm:     "Term2-SY25-26",
			wantSchedule: "SAT-0900",
		},
		{
			name:         "course with term and no schedule",
			raw:          "IT202-DATASTRUCT-Term1-SY25-26",
			wantCode:     "IT202-DATASTRUCT",
			wantTerm:     "Term1-SY25-26",
			wantSchedule: "",
		},
		{
			name:         "case-insensitive term token with spaces",
			raw:          "MATH101 - term3-sy24-25 (MWF-1030)",
			wantCode:     "MATH101",
			wantTerm:     "term3-sy24-25",
			wantSchedule: "MWF-1030",
		},
		{
			name:         "non-course manual entry",
			raw:          "Student Operation Manual",
			wantCode:     "",
			wantTerm:     "",
			wantSchedule: "",
		},
		{
			name:         "empty string",
			raw:          "   ",
			wantCode:     "",
			wantTerm:     "",
			wantSchedule: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			code, term, sched := ParseCourseTitle(tc.raw)
			if code != tc.wantCode || term != tc.wantTerm || sched != tc.wantSchedule {
				t.Errorf("ParseCourseTitle(%q) = (%q, %q, %q), want (%q, %q, %q)",
					tc.raw, code, term, sched, tc.wantCode, tc.wantTerm, tc.wantSchedule)
			}
		})
	}
}

func TestExtractFlowPaperPDFURL(t *testing.T) {
	tests := []struct {
		name   string
		script string
		want   string
	}{
		{
			name: "PDFFile single-quoted relative path with token",
			script: `$('#documentViewer').FlowPaperViewer({ config : {
				PDFFile : '/files/12345/week01_slides.pdf?lmsauth=tok123&amp;v=1',
				Scale : 0.6
			}});`,
			want: "/files/12345/week01_slides.pdf?lmsauth=tok123&v=1",
		},
		{
			name:   "PDFFile double-quoted absolute URL",
			script: `var cfg = { PDFFile: "https://example.neolms.com/files/67890/lecture.pdf?lmsauth=xyz" };`,
			want:   "https://example.neolms.com/files/67890/lecture.pdf?lmsauth=xyz",
		},
		{
			name:   "fallback /files/ path with parentheses in PDF filename",
			script: `loadDocument('/files/999/Week_01_(Slides).pdf?lmsauth=abc');`,
			want:   "/files/999/Week_01_(Slides).pdf?lmsauth=abc",
		},
		{
			name:   "non-PDF /files/ stylesheet is ignored",
			script: `var theme = '/files/999/custom_stylesheet_user_theme.css';`,
			want:   "",
		},
		{
			name:   "unrelated script returns empty",
			script: `console.log("hello world");`,
			want:   "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := ExtractFlowPaperPDFURL(tc.script); got != tc.want {
				t.Errorf("ExtractFlowPaperPDFURL() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestExtractFlowPaperPDFURLFromScriptsSkipsDecoy(t *testing.T) {
	scripts := []string{
		`window.__theme = '/files/999/custom_stylesheet_user_theme.css';`,
		`var other = '/files/888/decoy.pdf?lmsauth=old';`,
		`$('#documentViewer').FlowPaperViewer({ config: { PDFFile: '/files/12345/Lecture_(01).pdf?lmsauth=real' } });`,
	}
	want := "/files/12345/Lecture_(01).pdf?lmsauth=real"
	if got := ExtractFlowPaperPDFURLFromScripts(scripts); got != want {
		t.Errorf("ExtractFlowPaperPDFURLFromScripts() = %q, want %q", got, want)
	}
}

func TestParsePageCount(t *testing.T) {
	tests := []struct {
		raw  string
		want int
	}{
		{"/ 55", 55},
		{"1 / 12", 12},
		{"/42", 42},
		{"18 pages", 18},
		{"", 0},
		{"N/A", 0},
	}

	for _, tc := range tests {
		if got := ParsePageCount(tc.raw); got != tc.want {
			t.Errorf("ParsePageCount(%q) = %d, want %d", tc.raw, got, tc.want)
		}
	}
}

func TestClassifyAssessmentRedirect(t *testing.T) {
	tests := []struct {
		name     string
		url      string
		wantKind model.AssessmentKind
		wantID   string
		wantOK   bool
	}{
		{
			name:     "quiz redirect",
			url:      "https://example.neolms.com/student_quiz_assignment/show/1001",
			wantKind: model.AssessmentKindQuiz,
			wantID:   "1001",
			wantOK:   true,
		},
		{
			name:     "dropbox redirect",
			url:      "https://example.neolms.com/student_dropbox_assignment/show/2002?from=lesson",
			wantKind: model.AssessmentKindDropbox,
			wantID:   "2002",
			wantOK:   true,
		},
		{
			name:     "freeform redirect",
			url:      "/student_freeform_assignment/show/3003",
			wantKind: model.AssessmentKindFreeform,
			wantID:   "3003",
			wantOK:   true,
		},
		{
			name:     "offline redirect",
			url:      "/student_offline_assignment/show/4004",
			wantKind: model.AssessmentKindOffline,
			wantID:   "4004",
			wantOK:   true,
		},
		{
			name:   "normal lesson section",
			url:    "https://example.neolms.com/student_lesson/show/100?lesson_id=200&section_id=300",
			wantOK: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			kind, id, ok := ClassifyAssessmentRedirect(tc.url)
			if ok != tc.wantOK || kind != tc.wantKind || id != tc.wantID {
				t.Errorf("ClassifyAssessmentRedirect(%q) = (%q, %q, %v), want (%q, %q, %v)",
					tc.url, kind, id, ok, tc.wantKind, tc.wantID, tc.wantOK)
			}
		})
	}
}

func TestHTMLToMarkdownAndAssetExtraction(t *testing.T) {
	rawHTML := `
		<h2>Week 1 Overview</h2>
		<p>Welcome to <strong>Algorithms</strong> and <em>complexity</em>.</p>
		<ul>
			<li>Read <a href="/files/101/syllabus.pdf">Course Syllabus</a></li>
			<li>Watch <a href="https://example.org/video">Intro Video</a></li>
			<li>Duplicate <a href="/files/101/syllabus.pdf">Course Syllabus</a></li>
		</ul>
		<p><img src="/files/202/cover_banner.png?lmsauth=abc" alt="banner" /></p>
		<p><img src="data:image/png;base64,AAAA" /></p>
		<script>alert("ignored")</script>
	`

	md, links, images, err := HTMLToMarkdown(rawHTML, "https://example.neolms.com")
	if err != nil {
		t.Fatalf("HTMLToMarkdown() error = %v", err)
	}

	for _, wantSubstr := range []string{
		"## Week 1 Overview",
		"**Algorithms**",
		"*complexity*",
		"- Read [Course Syllabus](https://example.neolms.com/files/101/syllabus.pdf)",
		"- Watch [Intro Video](https://example.org/video)",
	} {
		if !strings.Contains(md, wantSubstr) {
			t.Errorf("markdown missing %q:\n%s", wantSubstr, md)
		}
	}
	if strings.Contains(md, "ignored") {
		t.Errorf("markdown should exclude <script> contents:\n%s", md)
	}

	if len(links) != 2 {
		t.Fatalf("len(links) = %d, want 2 (%+v)", len(links), links)
	}
	if links[0].URL != "https://example.neolms.com/files/101/syllabus.pdf" || links[0].Text != "Course Syllabus" {
		t.Errorf("links[0] = %+v", links[0])
	}
	if links[1].URL != "https://example.org/video" || links[1].Text != "Intro Video" {
		t.Errorf("links[1] = %+v", links[1])
	}

	if len(images) != 1 {
		t.Fatalf("len(images) = %d, want 1 (%+v)", len(images), images)
	}
	if images[0] != "https://example.neolms.com/files/202/cover_banner.png?lmsauth=abc" {
		t.Errorf("images[0] = %q", images[0])
	}
}

func TestParseNEOFileInfoAndInferImageExt(t *testing.T) {
	id, name := parseNEOFileInfo("https://example.neolms.com/files/54321/Lecture%2001.pdf?lmsauth=tok")
	if id != "54321" || name != "Lecture 01.pdf" {
		t.Errorf("parseNEOFileInfo() = (%q, %q), want (%q, %q)", id, name, "54321", "Lecture 01.pdf")
	}

	if ext := inferImageExt("https://example.neolms.com/files/1/img.JPG?lmsauth=x", ""); ext != ".jpg" {
		t.Errorf("inferImageExt(url) = %q, want .jpg", ext)
	}
	if ext := inferImageExt("https://example.neolms.com/files/1/download", "image/webp; charset=binary"); ext != ".webp" {
		t.Errorf("inferImageExt(content-type) = %q, want .webp", ext)
	}
}

func TestHTMLToMarkdownNestedLinksAndImagesInInlineFormatting(t *testing.T) {
	rawHTML := `<p><strong>See <a href="/files/303/notes.pdf">Important Notes</a></strong> and <em><img src="/files/404/diagram.png" />caption</em></p>`
	md, links, images, err := HTMLToMarkdown(rawHTML, "https://example.neolms.com")
	if err != nil {
		t.Fatalf("HTMLToMarkdown() error = %v", err)
	}
	if !strings.Contains(md, "**See [Important Notes](https://example.neolms.com/files/303/notes.pdf)**") {
		t.Errorf("markdown missing bold nested link: %s", md)
	}
	if len(links) != 1 || links[0].URL != "https://example.neolms.com/files/303/notes.pdf" {
		t.Errorf("links = %+v, want 1 nested link", links)
	}
	if len(images) != 1 || images[0] != "https://example.neolms.com/files/404/diagram.png" {
		t.Errorf("images = %+v, want 1 nested image", images)
	}
}

func TestDetectSessionRedirect(t *testing.T) {
	if err := detectSessionRedirect("https://example.neolms.com/change_password"); !errors.Is(err, ErrPasswordChangeRequired) {
		t.Errorf("expected ErrPasswordChangeRequired, got %v", err)
	}
	if err := detectSessionRedirect("https://example.neolms.com/site/not_logged_in?from=%2Fuser_dashboard"); !errors.Is(err, ErrSessionExpired) {
		t.Errorf("expected ErrSessionExpired, got %v", err)
	}
	if err := detectSessionRedirect("https://example.neolms.com/student_lessons/list/12345"); err != nil {
		t.Errorf("expected nil for valid lessons list URL, got %v", err)
	}
}

func TestSelectTargetCoursesCompletedFallback(t *testing.T) {
	now := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	active := []model.Course{
		{ID: "1001", RawTitle: "CS101-COURSE-Term2-SY25-26", IsActive: true},
		{ID: "1002", RawTitle: "IT202-COURSE-Term2-SY25-26", IsActive: true},
	}
	resolve := func(p string) string { return "https://example.neolms.com" + p }

	// Explicit active course returns the discovered entry.
	got := selectTargetCourses(active, ScrapeOptions{CourseID: "1002"}, resolve, now)
	if len(got) != 1 || got[0].ID != "1002" || !got[0].IsActive {
		t.Fatalf("active match = %+v, want active course 1002", got)
	}

	// Explicit completed/archived course synthesizes an inactive Course entry.
	got = selectTargetCourses(active, ScrapeOptions{CourseID: "9999"}, resolve, now)
	if len(got) != 1 || got[0].ID != "9999" || got[0].IsActive || got[0].URL != "https://example.neolms.com/student_class/show/9999" {
		t.Fatalf("completed fallback = %+v, want synthesized inactive course 9999", got)
	}

	// MaxCourses caps active list when CourseID is unset.
	got = selectTargetCourses(active, ScrapeOptions{MaxCourses: 1}, resolve, now)
	if len(got) != 1 || got[0].ID != "1001" {
		t.Fatalf("max courses = %+v, want 1 course", got)
	}
}
