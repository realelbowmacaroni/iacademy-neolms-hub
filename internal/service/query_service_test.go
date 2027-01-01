package service

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/model"
	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/repository"
	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/scraper"
)

type fakeQueryStore struct {
	pingErr       error
	courses       map[string]model.Course
	lessons       map[string]model.Lesson
	sections      map[string]model.LessonSection
	documents     map[string]model.LessonDocument
	assessments   map[string]model.Assessment
	searchResults model.SearchResults
	runs          []model.ScrapeRun
	lastSince     time.Time
}

func (f *fakeQueryStore) Ping(context.Context) error { return f.pingErr }

func (f *fakeQueryStore) ListCourses(_ context.Context, activeOnly bool) ([]model.Course, error) {
	var out []model.Course
	for _, c := range f.courses {
		if activeOnly && !c.IsActive {
			continue
		}
		out = append(out, c)
	}
	return out, nil
}

func (f *fakeQueryStore) GetCourse(_ context.Context, id string) (*model.Course, error) {
	c, ok := f.courses[id]
	if !ok {
		return nil, repository.ErrNotFound
	}
	cp := c
	return &cp, nil
}

func (f *fakeQueryStore) ListLessonsByCourse(_ context.Context, courseID string) ([]model.Lesson, error) {
	var out []model.Lesson
	for _, l := range f.lessons {
		if l.CourseID == courseID {
			out = append(out, l)
		}
	}
	return out, nil
}

func (f *fakeQueryStore) GetLesson(_ context.Context, id string) (*model.Lesson, error) {
	l, ok := f.lessons[id]
	if !ok {
		return nil, repository.ErrNotFound
	}
	cp := l
	return &cp, nil
}

func (f *fakeQueryStore) ListSectionsByLesson(_ context.Context, lessonID string) ([]model.LessonSection, error) {
	var out []model.LessonSection
	for _, s := range f.sections {
		if s.LessonID == lessonID {
			out = append(out, s)
		}
	}
	return out, nil
}

func (f *fakeQueryStore) GetSection(_ context.Context, id string) (*model.LessonSection, error) {
	s, ok := f.sections[id]
	if !ok {
		return nil, repository.ErrNotFound
	}
	cp := s
	return &cp, nil
}

func (f *fakeQueryStore) ListDocumentsBySection(_ context.Context, sectionID string) ([]model.LessonDocument, error) {
	var out []model.LessonDocument
	for _, d := range f.documents {
		if d.SectionID == sectionID {
			out = append(out, d)
		}
	}
	return out, nil
}

func (f *fakeQueryStore) GetDocument(_ context.Context, id string) (*model.LessonDocument, error) {
	d, ok := f.documents[id]
	if !ok {
		return nil, repository.ErrNotFound
	}
	cp := d
	return &cp, nil
}

func (f *fakeQueryStore) ListAssessmentsByCourse(_ context.Context, courseID string) ([]model.Assessment, error) {
	var out []model.Assessment
	for _, a := range f.assessments {
		if a.CourseID == courseID {
			out = append(out, a)
		}
	}
	return out, nil
}

func (f *fakeQueryStore) ListUpcomingAssessments(_ context.Context, since time.Time, _ int) ([]model.Assessment, error) {
	f.lastSince = since
	var out []model.Assessment
	for _, a := range f.assessments {
		if a.DueAt != nil && !a.DueAt.Before(since) {
			out = append(out, a)
		}
	}
	return out, nil
}

func (f *fakeQueryStore) GetAssessment(_ context.Context, id string) (*model.Assessment, error) {
	a, ok := f.assessments[id]
	if !ok {
		return nil, repository.ErrNotFound
	}
	cp := a
	return &cp, nil
}

func (f *fakeQueryStore) Search(_ context.Context, query string, _ int) (model.SearchResults, error) {
	res := f.searchResults
	res.Query = query
	return res, nil
}

func (f *fakeQueryStore) LatestScrapeRun(_ context.Context) (*model.ScrapeRun, error) {
	if len(f.runs) == 0 {
		return nil, nil
	}
	cp := f.runs[0]
	return &cp, nil
}

func (f *fakeQueryStore) ListScrapeRuns(_ context.Context, limit int) ([]model.ScrapeRun, error) {
	if limit <= 0 || limit >= len(f.runs) {
		return append([]model.ScrapeRun(nil), f.runs...), nil
	}
	return append([]model.ScrapeRun(nil), f.runs[:limit]...), nil
}

func TestNewQueryServiceRejectsNilStore(t *testing.T) {
	if _, err := NewQueryService(nil, nil); err == nil {
		t.Fatalf("expected error for nil QueryStore")
	}
}

func TestQueryServiceReadDelegationAndUpcomingDefaultSince(t *testing.T) {
	due := time.Now().UTC().Add(24 * time.Hour)
	store := &fakeQueryStore{
		courses: map[string]model.Course{
			"c1": {ID: "c1", RawTitle: "CS101", IsActive: true},
			"c2": {ID: "c2", RawTitle: "OLD101", IsActive: false},
		},
		lessons: map[string]model.Lesson{
			"l1": {ID: "l1", CourseID: "c1", Title: "Week 1"},
		},
		sections: map[string]model.LessonSection{
			"s1": {ID: "s1", LessonID: "l1", Title: "Intro"},
		},
		documents: map[string]model.LessonDocument{
			"d1": {ID: "d1", SectionID: "s1", Filename: "slides.pdf"},
		},
		assessments: map[string]model.Assessment{
			"a1": {ID: "a1", CourseID: "c1", Title: "Lab 1", DueAt: &due},
		},
		searchResults: model.SearchResults{
			Courses: []model.Course{{ID: "c1", RawTitle: "CS101"}},
		},
		runs: []model.ScrapeRun{
			{ID: 2, Status: model.ScrapeRunStatusOK},
			{ID: 1, Status: model.ScrapeRunStatusOK},
		},
	}

	svc, err := NewQueryService(store, nil)
	if err != nil {
		t.Fatalf("NewQueryService: %v", err)
	}
	ctx := context.Background()

	if err := svc.Ping(ctx); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	if active, err := svc.ListCourses(ctx, true); err != nil || len(active) != 1 {
		t.Fatalf("ListCourses(activeOnly=true) = (%d, %v), want (1, nil)", len(active), err)
	}
	if c, err := svc.GetCourse(ctx, "c1"); err != nil || c.ID != "c1" {
		t.Fatalf("GetCourse = (%+v, %v)", c, err)
	}
	if _, err := svc.GetCourse(ctx, "missing"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("GetCourse(missing) err = %v, want model.ErrNotFound", err)
	}
	if lessons, err := svc.ListLessonsByCourse(ctx, "c1"); err != nil || len(lessons) != 1 {
		t.Fatalf("ListLessonsByCourse = (%d, %v)", len(lessons), err)
	}
	if l, err := svc.GetLesson(ctx, "l1"); err != nil || l.ID != "l1" {
		t.Fatalf("GetLesson = (%+v, %v)", l, err)
	}
	if secs, err := svc.ListSectionsByLesson(ctx, "l1"); err != nil || len(secs) != 1 {
		t.Fatalf("ListSectionsByLesson = (%d, %v)", len(secs), err)
	}
	if s, err := svc.GetSection(ctx, "s1"); err != nil || s.ID != "s1" {
		t.Fatalf("GetSection = (%+v, %v)", s, err)
	}
	if docs, err := svc.ListDocumentsBySection(ctx, "s1"); err != nil || len(docs) != 1 {
		t.Fatalf("ListDocumentsBySection = (%d, %v)", len(docs), err)
	}
	if d, err := svc.GetDocument(ctx, "d1"); err != nil || d.ID != "d1" {
		t.Fatalf("GetDocument = (%+v, %v)", d, err)
	}
	if assessments, err := svc.ListAssessmentsByCourse(ctx, "c1"); err != nil || len(assessments) != 1 {
		t.Fatalf("ListAssessmentsByCourse = (%d, %v)", len(assessments), err)
	}
	if a, err := svc.GetAssessment(ctx, "a1"); err != nil || a.ID != "a1" {
		t.Fatalf("GetAssessment = (%+v, %v)", a, err)
	}

	upcoming, err := svc.ListUpcomingAssessments(ctx, time.Time{}, 10)
	if err != nil || len(upcoming) != 1 {
		t.Fatalf("ListUpcomingAssessments = (%d, %v), want (1, nil)", len(upcoming), err)
	}
	if store.lastSince.IsZero() {
		t.Fatalf("expected zero since to default to non-zero UTC time")
	}

	searchRes, err := svc.Search(ctx, "CS101", 10)
	if err != nil || searchRes.Total() != 1 {
		t.Fatalf("Search = (%+v, %v)", searchRes, err)
	}
	if latest, err := svc.LatestScrapeRun(ctx); err != nil || latest == nil || latest.ID != 2 {
		t.Fatalf("LatestScrapeRun = (%+v, %v)", latest, err)
	}
	if runs, err := svc.ListScrapeRuns(ctx, 1); err != nil || len(runs) != 1 || runs[0].ID != 2 {
		t.Fatalf("ListScrapeRuns = (%+v, %v)", runs, err)
	}
}

func TestQueryServiceReadDocumentContent(t *testing.T) {
	ctx := context.Background()
	blobs, err := repository.NewLocalBlobStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewLocalBlobStore: %v", err)
	}
	payload := []byte("%PDF-1.7 sample pdf content")
	meta, err := blobs.Put(ctx, payload, ".pdf")
	if err != nil {
		t.Fatalf("blobs.Put: %v", err)
	}

	store := &fakeQueryStore{
		documents: map[string]model.LessonDocument{
			"doc-ok":      {ID: "doc-ok", Filename: "lecture.pdf", StorageKey: meta.StorageKey},
			"doc-nokey":   {ID: "doc-nokey", Filename: "uncached.pdf", StorageKey: ""},
			"doc-missing": {ID: "doc-missing", Filename: "gone.pdf", StorageKey: "aa/nonexistent.pdf"},
		},
	}

	svc, err := NewQueryService(store, blobs)
	if err != nil {
		t.Fatalf("NewQueryService: %v", err)
	}

	doc, data, err := svc.ReadDocumentContent(ctx, "doc-ok")
	if err != nil {
		t.Fatalf("ReadDocumentContent(doc-ok): %v", err)
	}
	if doc.ID != "doc-ok" || !bytes.Equal(data, payload) {
		t.Fatalf("ReadDocumentContent(doc-ok) mismatch: doc=%+v len=%d", doc, len(data))
	}

	if _, _, err := svc.ReadDocumentContent(ctx, "does-not-exist"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("ReadDocumentContent(missing doc) err = %v, want ErrNotFound", err)
	}
	if _, _, err := svc.ReadDocumentContent(ctx, "doc-nokey"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("ReadDocumentContent(empty key) err = %v, want ErrNotFound", err)
	}
	if _, _, err := svc.ReadDocumentContent(ctx, "doc-missing"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("ReadDocumentContent(missing blob) err = %v, want ErrNotFound", err)
	}

	svcNoBlobs, err := NewQueryService(store, nil)
	if err != nil {
		t.Fatalf("NewQueryService(nil blobs): %v", err)
	}
	if _, _, err := svcNoBlobs.ReadDocumentContent(ctx, "doc-ok"); !errors.Is(err, ErrBlobStoreNotConfigured) {
		t.Fatalf("ReadDocumentContent(nil blobs) err = %v, want ErrBlobStoreNotConfigured", err)
	}
}

func TestQueryServiceGetSyncStatusDegradedDetection(t *testing.T) {
	cases := []struct {
		name       string
		runs       []model.ScrapeRun
		wantDeg    bool
		wantReason string
	}{
		{
			name:       "no_runs_yet",
			runs:       nil,
			wantDeg:    false,
			wantReason: "",
		},
		{
			name: "latest_ok",
			runs: []model.ScrapeRun{
				{ID: 1, Status: model.ScrapeRunStatusOK},
			},
			wantDeg:    false,
			wantReason: "",
		},
		{
			name: "session_expired_sentinel",
			runs: []model.ScrapeRun{
				{ID: 2, Status: model.ScrapeRunStatusError, ErrorText: "scrape NEO LMS: " + scraper.ErrSessionExpired.Error()},
			},
			wantDeg:    true,
			wantReason: "session_expired",
		},
		{
			name: "session_expired_text",
			runs: []model.ScrapeRun{
				{ID: 3, Status: model.ScrapeRunStatusError, ErrorText: "session expired while loading /user_dashboard"},
			},
			wantDeg:    true,
			wantReason: "session_expired",
		},
		{
			name: "password_change_required_url",
			runs: []model.ScrapeRun{
				{ID: 4, Status: model.ScrapeRunStatusError, ErrorText: "login did not reach authenticated dashboard (current URL: https://lms/users/change_password)"},
			},
			wantDeg:    true,
			wantReason: "password_change_required",
		},
		{
			name: "password_change_required_phrase",
			runs: []model.ScrapeRun{
				{ID: 5, Status: model.ScrapeRunStatusError, ErrorText: "NEO LMS requires password change before continuing"},
			},
			wantDeg:    true,
			wantReason: "password_change_required",
		},
		{
			name: "generic_scrape_error",
			runs: []model.ScrapeRun{
				{ID: 6, Status: model.ScrapeRunStatusError, ErrorText: "dial tcp: i/o timeout"},
			},
			wantDeg:    true,
			wantReason: "scrape_error",
		},
		{
			name: "partial_sink_error_not_auth_degraded",
			runs: []model.ScrapeRun{
				{ID: 7, Status: model.ScrapeRunStatusPartial, ErrorText: "sink studyhub: notion 502"},
			},
			wantDeg:    false,
			wantReason: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, err := NewQueryService(&fakeQueryStore{runs: tc.runs}, nil)
			if err != nil {
				t.Fatalf("NewQueryService: %v", err)
			}
			st, err := svc.GetSyncStatus(context.Background())
			if err != nil {
				t.Fatalf("GetSyncStatus: %v", err)
			}
			if !st.CacheAvailable {
				t.Fatalf("CacheAvailable = false, want true")
			}
			if st.Degraded != tc.wantDeg {
				t.Fatalf("Degraded = %v, want %v (reason=%q)", st.Degraded, tc.wantDeg, st.DegradedReason)
			}
			if st.DegradedReason != tc.wantReason {
				t.Fatalf("DegradedReason = %q, want %q", st.DegradedReason, tc.wantReason)
			}
			if tc.wantDeg && st.ActionRequired == "" {
				t.Fatalf("expected non-empty ActionRequired when Degraded=true")
			}
		})
	}
}
