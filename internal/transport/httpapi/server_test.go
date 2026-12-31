package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/model"
	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/scraper"
	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/service"
)

type fakeQueryBackend struct {
	pingFn                    func(ctx context.Context) error
	listCoursesFn             func(ctx context.Context, activeOnly bool) ([]model.Course, error)
	getCourseFn               func(ctx context.Context, courseID string) (model.Course, error)
	listLessonsByCourseFn     func(ctx context.Context, courseID string) ([]model.Lesson, error)
	getLessonFn               func(ctx context.Context, lessonID string) (model.Lesson, error)
	listSectionsByLessonFn    func(ctx context.Context, lessonID string) ([]model.LessonSection, error)
	getSectionFn              func(ctx context.Context, sectionID string) (model.LessonSection, error)
	listDocumentsBySectionFn  func(ctx context.Context, sectionID string) ([]model.LessonDocument, error)
	getDocumentFn             func(ctx context.Context, documentID string) (model.LessonDocument, error)
	readDocumentContentFn     func(ctx context.Context, documentID string) ([]byte, error)
	listAssessmentsByCourseFn func(ctx context.Context, courseID string) ([]model.Assessment, error)
	listUpcomingAssessmentsFn func(ctx context.Context, limit int) ([]model.Assessment, error)
	getAssessmentFn           func(ctx context.Context, assessmentID string) (model.Assessment, error)
	searchFn                  func(ctx context.Context, query string, limit int) ([]SearchResult, error)
	getSyncStatusFn           func(ctx context.Context) (SyncStatus, error)
}

func (f *fakeQueryBackend) Ping(ctx context.Context) error {
	if f.pingFn != nil {
		return f.pingFn(ctx)
	}
	return nil
}

func (f *fakeQueryBackend) ListCourses(ctx context.Context, activeOnly bool) ([]model.Course, error) {
	if f.listCoursesFn != nil {
		return f.listCoursesFn(ctx, activeOnly)
	}
	return nil, nil
}

func (f *fakeQueryBackend) GetCourse(ctx context.Context, courseID string) (model.Course, error) {
	if f.getCourseFn != nil {
		return f.getCourseFn(ctx, courseID)
	}
	return model.Course{}, ErrNotFound
}

func (f *fakeQueryBackend) ListLessonsByCourse(ctx context.Context, courseID string) ([]model.Lesson, error) {
	if f.listLessonsByCourseFn != nil {
		return f.listLessonsByCourseFn(ctx, courseID)
	}
	return nil, nil
}

func (f *fakeQueryBackend) GetLesson(ctx context.Context, lessonID string) (model.Lesson, error) {
	if f.getLessonFn != nil {
		return f.getLessonFn(ctx, lessonID)
	}
	return model.Lesson{}, ErrNotFound
}

func (f *fakeQueryBackend) ListSectionsByLesson(ctx context.Context, lessonID string) ([]model.LessonSection, error) {
	if f.listSectionsByLessonFn != nil {
		return f.listSectionsByLessonFn(ctx, lessonID)
	}
	return nil, nil
}

func (f *fakeQueryBackend) GetSection(ctx context.Context, sectionID string) (model.LessonSection, error) {
	if f.getSectionFn != nil {
		return f.getSectionFn(ctx, sectionID)
	}
	return model.LessonSection{}, ErrNotFound
}

func (f *fakeQueryBackend) ListDocumentsBySection(ctx context.Context, sectionID string) ([]model.LessonDocument, error) {
	if f.listDocumentsBySectionFn != nil {
		return f.listDocumentsBySectionFn(ctx, sectionID)
	}
	return nil, nil
}

func (f *fakeQueryBackend) GetDocument(ctx context.Context, documentID string) (model.LessonDocument, error) {
	if f.getDocumentFn != nil {
		return f.getDocumentFn(ctx, documentID)
	}
	return model.LessonDocument{}, ErrNotFound
}

func (f *fakeQueryBackend) ReadDocumentContent(ctx context.Context, documentID string) ([]byte, error) {
	if f.readDocumentContentFn != nil {
		return f.readDocumentContentFn(ctx, documentID)
	}
	return nil, ErrNotFound
}

func (f *fakeQueryBackend) ListAssessmentsByCourse(ctx context.Context, courseID string) ([]model.Assessment, error) {
	if f.listAssessmentsByCourseFn != nil {
		return f.listAssessmentsByCourseFn(ctx, courseID)
	}
	return nil, nil
}

func (f *fakeQueryBackend) ListUpcomingAssessments(ctx context.Context, limit int) ([]model.Assessment, error) {
	if f.listUpcomingAssessmentsFn != nil {
		return f.listUpcomingAssessmentsFn(ctx, limit)
	}
	return nil, nil
}

func (f *fakeQueryBackend) GetAssessment(ctx context.Context, assessmentID string) (model.Assessment, error) {
	if f.getAssessmentFn != nil {
		return f.getAssessmentFn(ctx, assessmentID)
	}
	return model.Assessment{}, ErrNotFound
}

func (f *fakeQueryBackend) Search(ctx context.Context, query string, limit int) ([]SearchResult, error) {
	if f.searchFn != nil {
		return f.searchFn(ctx, query, limit)
	}
	return nil, nil
}

func (f *fakeQueryBackend) GetSyncStatus(ctx context.Context) (SyncStatus, error) {
	if f.getSyncStatusFn != nil {
		return f.getSyncStatusFn(ctx)
	}
	return SyncStatus{}, nil
}

type fakeSyncBackend struct {
	fn func(ctx context.Context, trigger model.ScrapeTrigger, opts scraper.ScrapeOptions) (service.SyncResult, error)
}

func (f *fakeSyncBackend) SyncOnceWithTrigger(ctx context.Context, trigger model.ScrapeTrigger, opts scraper.ScrapeOptions) (service.SyncResult, error) {
	return f.fn(ctx, trigger, opts)
}

type fakeSchedulerBackend struct {
	status SchedulerStatus
}

func (f *fakeSchedulerBackend) Status() SchedulerStatus {
	return f.status
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func decodeJSON[T any](t *testing.T, body *bytes.Buffer) T {
	t.Helper()
	var out T
	if err := json.Unmarshal(body.Bytes(), &out); err != nil {
		t.Fatalf("failed to decode JSON %q: %v", body.String(), err)
	}
	return out
}

func TestHealthz(t *testing.T) {
	fixedNow := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	t.Run("ok with db ping", func(t *testing.T) {
		srv := NewServer(Config{
			Query:  &fakeQueryBackend{},
			Logger: discardLogger(),
			Now:    func() time.Time { return fixedNow },
		})
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		resp := decodeJSON[HealthResponse](t, rec.Body)
		if resp.Status != "ok" || resp.Database != "ok" {
			t.Fatalf("unexpected health response: %+v", resp)
		}
		if !resp.Timestamp.Equal(fixedNow) {
			t.Fatalf("timestamp = %v, want %v", resp.Timestamp, fixedNow)
		}
	})

	t.Run("ok when query backend unconfigured", func(t *testing.T) {
		srv := NewServer(Config{Logger: discardLogger()})
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		resp := decodeJSON[HealthResponse](t, rec.Body)
		if resp.Status != "ok" || resp.Database != "unconfigured" {
			t.Fatalf("unexpected health response: %+v", resp)
		}
	})

	t.Run("503 degraded when db ping fails", func(t *testing.T) {
		srv := NewServer(Config{
			Query: &fakeQueryBackend{
				pingFn: func(context.Context) error { return errors.New("connection refused") },
			},
			Logger: discardLogger(),
		})
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))

		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503", rec.Code)
		}
		resp := decodeJSON[HealthResponse](t, rec.Body)
		if resp.Status != "degraded" || resp.Database != "error" || !strings.Contains(resp.Error, "connection refused") {
			t.Fatalf("unexpected degraded health response: %+v", resp)
		}
	})
}

func TestStatusEndpoints(t *testing.T) {
	lastOK := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	nextRun := time.Date(2026, 6, 1, 13, 0, 0, 0, time.UTC)

	t.Run("healthy on /status and /api/v1/status", func(t *testing.T) {
		srv := NewServer(Config{
			Query: &fakeQueryBackend{
				getSyncStatusFn: func(context.Context) (SyncStatus, error) {
					return SyncStatus{
						LatestRun: &model.ScrapeRun{
							ID:        42,
							Trigger:   model.ScrapeTriggerSchedule,
							StartedAt: lastOK,
							Status:    model.ScrapeRunStatusOK,
						},
						LastSuccessAt:    &lastOK,
						TotalCourses:     5,
						ActiveCourses:    4,
						TotalLessons:     30,
						TotalSections:    90,
						TotalDocuments:   45,
						TotalAssessments: 18,
					}, nil
				},
			},
			Scheduler: &fakeSchedulerBackend{
				status: SchedulerStatus{
					Enabled:         true,
					Running:         true,
					IntervalSeconds: 1800,
					NextRunAt:       &nextRun,
				},
			},
			Logger: discardLogger(),
		})

		for _, path := range []string{"/status", "/api/v1/status"} {
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("%s status = %d, want 200", path, rec.Code)
			}
			resp := decodeJSON[StatusResponse](t, rec.Body)
			if resp.Status != "ok" || resp.Degraded {
				t.Fatalf("%s unexpected degraded status: %+v", path, resp)
			}
			if resp.Sync.ActiveCourses != 4 || resp.Scheduler == nil || !resp.Scheduler.Running {
				t.Fatalf("%s unexpected payload: %+v", path, resp)
			}
		}
	})

	t.Run("degraded with session/password-change hint", func(t *testing.T) {
		srv := NewServer(Config{
			Query: &fakeQueryBackend{
				getSyncStatusFn: func(context.Context) (SyncStatus, error) {
					return SyncStatus{
						LatestRun: &model.ScrapeRun{
							ID:        43,
							Trigger:   model.ScrapeTriggerSchedule,
							Status:    model.ScrapeRunStatusError,
							ErrorText: "verify session: redirected to login page (session expired)",
						},
					}, nil
				},
			},
			Scheduler: &fakeSchedulerBackend{
				status: SchedulerStatus{
					Enabled:             true,
					Running:             true,
					ConsecutiveFailures: 2,
					LastError:           "session expired",
				},
			},
			Logger: discardLogger(),
		})

		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/status", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		resp := decodeJSON[StatusResponse](t, rec.Body)
		if resp.Status != "degraded" || !resp.Degraded {
			t.Fatalf("expected degraded status, got %+v", resp)
		}
		if !strings.Contains(resp.ActionHint, "hub login --headed") || !strings.Contains(resp.ActionHint, "password") {
			t.Fatalf("expected session/password-change hint, got %q", resp.ActionHint)
		}
	})

	t.Run("503 when query backend missing", func(t *testing.T) {
		srv := NewServer(Config{Logger: discardLogger()})
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/status", nil))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503", rec.Code)
		}
		errResp := decodeJSON[ErrorResponse](t, rec.Body)
		if errResp.Error.Code != "backend_unavailable" {
			t.Fatalf("error code = %q, want backend_unavailable", errResp.Error.Code)
		}
	})
}

func TestRefreshEndpoints(t *testing.T) {
	started := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	finished := started.Add(1500 * time.Millisecond)

	t.Run("POST /refresh with query params and JSON body", func(t *testing.T) {
		var gotTrigger model.ScrapeTrigger
		var gotOpts scraper.ScrapeOptions
		srv := NewServer(Config{
			Sync: &fakeSyncBackend{
				fn: func(_ context.Context, trigger model.ScrapeTrigger, opts scraper.ScrapeOptions) (service.SyncResult, error) {
					gotTrigger = trigger
					gotOpts = opts
					return service.SyncResult{
						RunID:      7,
						Status:     model.ScrapeRunStatusOK,
						Summary:    model.DiffSummary{CoursesAdded: 1, LessonsUpdated: 2},
						StartedAt:  started,
						FinishedAt: finished,
						Duration:   finished.Sub(started),
					}, nil
				},
			},
			Logger: discardLogger(),
		})

		body := strings.NewReader(`{"course_id":"12345","skip_assessments":true}`)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/refresh?skip_lessons=true", body)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		if gotTrigger != model.ScrapeTriggerManual {
			t.Fatalf("trigger = %q, want manual", gotTrigger)
		}
		if gotOpts.CourseID != "12345" || !gotOpts.SkipLessons || !gotOpts.SkipAssessments {
			t.Fatalf("unexpected opts: %+v", gotOpts)
		}
		resp := decodeJSON[RefreshResponse](t, rec.Body)
		if resp.RunID != 7 || resp.Status != model.ScrapeRunStatusOK || resp.DurationMs != 1500 {
			t.Fatalf("unexpected response: %+v", resp)
		}
	})

	t.Run("POST /refresh returns 409 on ErrSyncInProgress", func(t *testing.T) {
		srv := NewServer(Config{
			Sync: &fakeSyncBackend{
				fn: func(context.Context, model.ScrapeTrigger, scraper.ScrapeOptions) (service.SyncResult, error) {
					return service.SyncResult{}, service.ErrSyncInProgress
				},
			},
			Logger: discardLogger(),
		})

		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/refresh", nil))
		if rec.Code != http.StatusConflict {
			t.Fatalf("status = %d, want 409", rec.Code)
		}
		errResp := decodeJSON[ErrorResponse](t, rec.Body)
		if errResp.Error.Code != "sync_in_progress" {
			t.Fatalf("error code = %q, want sync_in_progress", errResp.Error.Code)
		}
	})

	t.Run("POST /refresh returns 200 with warning on partial sync", func(t *testing.T) {
		srv := NewServer(Config{
			Sync: &fakeSyncBackend{
				fn: func(context.Context, model.ScrapeTrigger, scraper.ScrapeOptions) (service.SyncResult, error) {
					return service.SyncResult{
						RunID:      9,
						Status:     model.ScrapeRunStatusPartial,
						StartedAt:  started,
						FinishedAt: finished,
						Duration:   finished.Sub(started),
					}, errors.New("sink studyhub: partial sync failure")
				},
			},
			Logger: discardLogger(),
		})

		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/refresh", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		resp := decodeJSON[RefreshResponse](t, rec.Body)
		if resp.Status != model.ScrapeRunStatusPartial || !strings.Contains(resp.Warning, "partial sync") {
			t.Fatalf("unexpected partial response: %+v", resp)
		}
	})

	t.Run("POST /refresh returns 400 on malformed JSON or bad query param", func(t *testing.T) {
		srv := NewServer(Config{
			Sync: &fakeSyncBackend{
				fn: func(context.Context, model.ScrapeTrigger, scraper.ScrapeOptions) (service.SyncResult, error) {
					t.Fatal("sync should not be called")
					return service.SyncResult{}, nil
				},
			},
			Logger: discardLogger(),
		})

		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/refresh", strings.NewReader(`{invalid`)))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("malformed JSON status = %d, want 400", rec.Code)
		}

		rec2 := httptest.NewRecorder()
		srv.ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/refresh?skip_lessons=notabool", nil))
		if rec2.Code != http.StatusBadRequest {
			t.Fatalf("bad query bool status = %d, want 400", rec2.Code)
		}
	})

	t.Run("POST /refresh returns 500 on hard sync error and 503 when unconfigured", func(t *testing.T) {
		srvErr := NewServer(Config{
			Sync: &fakeSyncBackend{
				fn: func(context.Context, model.ScrapeTrigger, scraper.ScrapeOptions) (service.SyncResult, error) {
					return service.SyncResult{}, errors.New("browser crashed")
				},
			},
			Logger: discardLogger(),
		})
		rec := httptest.NewRecorder()
		srvErr.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/refresh", nil))
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", rec.Code)
		}
		errResp := decodeJSON[ErrorResponse](t, rec.Body)
		if errResp.Error.Code != "sync_failed" {
			t.Fatalf("error code = %q, want sync_failed", errResp.Error.Code)
		}

		srvNoSync := NewServer(Config{Logger: discardLogger()})
		rec2 := httptest.NewRecorder()
		srvNoSync.ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/refresh", nil))
		if rec2.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503", rec2.Code)
		}
	})
}

func TestCoursesLessonsSectionsDocumentsRoutes(t *testing.T) {
	customNotFound := errors.New("custom repo not found")
	var gotActiveOnly bool

	qb := &fakeQueryBackend{
		listCoursesFn: func(_ context.Context, activeOnly bool) ([]model.Course, error) {
			gotActiveOnly = activeOnly
			return []model.Course{{ID: "c1", RawTitle: "CS 101", IsActive: true}}, nil
		},
		getCourseFn: func(_ context.Context, courseID string) (model.Course, error) {
			if courseID == "c1" {
				return model.Course{ID: "c1", RawTitle: "CS 101", IsActive: true}, nil
			}
			return model.Course{}, customNotFound
		},
		listLessonsByCourseFn: func(_ context.Context, courseID string) ([]model.Lesson, error) {
			if courseID == "missing" {
				return nil, ErrNotFound
			}
			return []model.Lesson{{ID: "l1", CourseID: courseID, Title: "Week 1"}}, nil
		},
		listSectionsByLessonFn: func(_ context.Context, lessonID string) ([]model.LessonSection, error) {
			if lessonID == "missing" {
				return nil, ErrNotFound
			}
			return []model.LessonSection{{ID: "s1", LessonID: lessonID, Title: "Intro", ContentKind: model.ContentKindHTML}}, nil
		},
		listDocumentsBySectionFn: func(_ context.Context, sectionID string) ([]model.LessonDocument, error) {
			if sectionID == "missing" {
				return nil, ErrNotFound
			}
			return []model.LessonDocument{{ID: "d1", SectionID: sectionID, Filename: "slides.pdf", Source: model.DocumentSourceFlowPaperPDF}}, nil
		},
	}

	srv := NewServer(Config{
		Query:      qb,
		Logger:     discardLogger(),
		IsNotFound: func(err error) bool { return errors.Is(err, customNotFound) },
	})

	// GET /api/v1/courses (default active=true)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/courses", nil))
	if rec.Code != http.StatusOK || !gotActiveOnly {
		t.Fatalf("GET /api/v1/courses code=%d activeOnly=%v", rec.Code, gotActiveOnly)
	}

	// GET /api/v1/courses?active=false
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/courses?active=false", nil))
	if rec.Code != http.StatusOK || gotActiveOnly {
		t.Fatalf("GET /api/v1/courses?active=false code=%d activeOnly=%v", rec.Code, gotActiveOnly)
	}

	// GET /api/v1/courses?active=invalid -> 400
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/courses?active=invalid", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid active code = %d, want 400", rec.Code)
	}

	// GET /api/v1/courses/{courseID} (200 & custom 404)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/courses/c1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET course c1 code = %d, want 200", rec.Code)
	}
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/courses/unknown", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET course unknown code = %d, want 404", rec.Code)
	}

	// GET /api/v1/courses/{courseID}/lessons (200 & 404)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/courses/c1/lessons", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET lessons code = %d, want 200", rec.Code)
	}
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/courses/missing/lessons", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET missing lessons code = %d, want 404", rec.Code)
	}

	// GET /api/v1/lessons/{lessonID}/sections (200 & 404)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/lessons/l1/sections", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET sections code = %d, want 200", rec.Code)
	}
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/lessons/missing/sections", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET missing sections code = %d, want 404", rec.Code)
	}

	// GET /api/v1/sections/{sectionID}/documents (200 & 404)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/sections/s1/documents", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET documents code = %d, want 200", rec.Code)
	}
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/sections/missing/documents", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET missing documents code = %d, want 404", rec.Code)
	}
}

func TestDownloadDocument(t *testing.T) {
	pdfBytes := []byte("%PDF-1.7\n1 0 obj\n<<>>\nendobj\n")
	pdfHash := sha256.Sum256(pdfBytes)
	pdfSHA := hex.EncodeToString(pdfHash[:])

	t.Run("PDF download with stored SHA256 and safe attachment filename", func(t *testing.T) {
		srv := NewServer(Config{
			Query: &fakeQueryBackend{
				getDocumentFn: func(_ context.Context, id string) (model.LessonDocument, error) {
					return model.LessonDocument{
						ID:       id,
						Filename: "../../evil\r\n\"slides\";1.pdf",
						SHA256:   pdfSHA,
					}, nil
				},
				readDocumentContentFn: func(context.Context, string) ([]byte, error) {
					return pdfBytes, nil
				},
			},
			Logger: discardLogger(),
		})

		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/documents/doc-1/download", nil))

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if !bytes.Equal(rec.Body.Bytes(), pdfBytes) {
			t.Fatalf("body mismatch")
		}
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/pdf") {
			t.Fatalf("Content-Type = %q, want application/pdf", ct)
		}
		cd := rec.Header().Get("Content-Disposition")
		if !strings.HasPrefix(cd, "attachment;") || strings.ContainsAny(cd, "\r\n/") || strings.Contains(cd, "..") {
			t.Fatalf("unsafe Content-Disposition = %q", cd)
		}
		if etag := rec.Header().Get("ETag"); etag != `"`+pdfSHA+`"` {
			t.Fatalf("ETag = %q, want %q", etag, `"`+pdfSHA+`"`)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "private, no-store" {
			t.Fatalf("Cache-Control = %q, want private, no-store", cc)
		}
		if nosniff := rec.Header().Get("X-Content-Type-Options"); nosniff != "nosniff" {
			t.Fatalf("X-Content-Type-Options = %q, want nosniff", nosniff)
		}

		// If-None-Match returns 304
		req304 := httptest.NewRequest(http.MethodGet, "/api/v1/documents/doc-1/download", nil)
		req304.Header.Set("If-None-Match", `"`+pdfSHA+`"`)
		rec304 := httptest.NewRecorder()
		srv.ServeHTTP(rec304, req304)
		if rec304.Code != http.StatusNotModified {
			t.Fatalf("If-None-Match status = %d, want 304", rec304.Code)
		}
		if rec304.Body.Len() != 0 {
			t.Fatalf("expected empty body on 304, got %d bytes", rec304.Body.Len())
		}
	})

	t.Run("fallback content sniffing and computed ETag when SHA256 empty", func(t *testing.T) {
		pngBytes := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 0}
		sum := sha256.Sum256(pngBytes)
		wantETag := `"` + hex.EncodeToString(sum[:]) + `"`

		srv := NewServer(Config{
			Query: &fakeQueryBackend{
				getDocumentFn: func(_ context.Context, id string) (model.LessonDocument, error) {
					return model.LessonDocument{ID: id, Filename: ""}, nil
				},
				readDocumentContentFn: func(context.Context, string) ([]byte, error) {
					return pngBytes, nil
				},
			},
			Logger: discardLogger(),
		})

		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/documents/doc-2/download", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); ct != "image/png" {
			t.Fatalf("Content-Type = %q, want image/png", ct)
		}
		if etag := rec.Header().Get("ETag"); etag != wantETag {
			t.Fatalf("ETag = %q, want %q", etag, wantETag)
		}
		if cd := rec.Header().Get("Content-Disposition"); !strings.Contains(cd, "doc-2") {
			t.Fatalf("Content-Disposition = %q, expected fallback doc-2", cd)
		}
	})

	t.Run("sanitizes unsafe fallbackID when filename is empty", func(t *testing.T) {
		got := sanitizeAttachmentFilename("", "bad\r\n\";id/../../x")
		if strings.ContainsAny(got, "\r\n\"/;\\") || strings.Contains(got, "..") {
			t.Fatalf("unsafe sanitized fallbackID = %q", got)
		}
		if got == "" {
			t.Fatalf("expected non-empty sanitized filename")
		}
		if fallback := sanitizeAttachmentFilename("...", "..."); fallback != "document" {
			t.Fatalf("sanitizeAttachmentFilename(..., ...) = %q, want document", fallback)
		}
	})

	t.Run("404 when document metadata or blob missing", func(t *testing.T) {
		srv := NewServer(Config{
			Query: &fakeQueryBackend{
				getDocumentFn: func(_ context.Context, id string) (model.LessonDocument, error) {
					if id == "no-meta" {
						return model.LessonDocument{}, ErrNotFound
					}
					return model.LessonDocument{ID: id, Filename: "a.pdf"}, nil
				},
				readDocumentContentFn: func(context.Context, string) ([]byte, error) {
					return nil, ErrNotFound
				},
			},
			Logger: discardLogger(),
		})

		for _, id := range []string{"no-meta", "no-blob"} {
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/documents/"+id+"/download", nil))
			if rec.Code != http.StatusNotFound {
				t.Fatalf("download %s status = %d, want 404", id, rec.Code)
			}
		}
	})
}

func TestAssessmentsAndSearchRoutes(t *testing.T) {
	var gotUpcomingLimit int
	var gotSearchQuery string
	var gotSearchLimit int

	srv := NewServer(Config{
		Query: &fakeQueryBackend{
			listAssessmentsByCourseFn: func(_ context.Context, courseID string) ([]model.Assessment, error) {
				if courseID == "boom" {
					return nil, errors.New("db timeout")
				}
				return []model.Assessment{{ID: "a1", CourseID: courseID, Title: "Lab 1", Kind: model.AssessmentKindDropbox}}, nil
			},
			listUpcomingAssessmentsFn: func(_ context.Context, limit int) ([]model.Assessment, error) {
				gotUpcomingLimit = limit
				return []model.Assessment{{ID: "a2", CourseID: "c1", Title: "Quiz 1", Kind: model.AssessmentKindQuiz}}, nil
			},
			getAssessmentFn: func(_ context.Context, id string) (model.Assessment, error) {
				if id == "a1" {
					return model.Assessment{ID: "a1", CourseID: "c1", Title: "Lab 1"}, nil
				}
				return model.Assessment{}, ErrNotFound
			},
			searchFn: func(_ context.Context, q string, limit int) ([]SearchResult, error) {
				gotSearchQuery = q
				gotSearchLimit = limit
				return []SearchResult{{EntityType: model.EntityTypeLesson, EntityID: "l1", Title: "Graphs"}}, nil
			},
		},
		Logger: discardLogger(),
	})

	// GET /api/v1/courses/{courseID}/assessments (200 & 500)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/courses/c1/assessments", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("course assessments code = %d, want 200", rec.Code)
	}
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/courses/boom/assessments", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("course assessments boom code = %d, want 500", rec.Code)
	}

	// GET /api/v1/assessments/upcoming (default 20, clamped max 100, invalid 400)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/assessments/upcoming", nil))
	if rec.Code != http.StatusOK || gotUpcomingLimit != 20 {
		t.Fatalf("upcoming default code=%d limit=%d", rec.Code, gotUpcomingLimit)
	}
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/assessments/upcoming?limit=250", nil))
	if rec.Code != http.StatusOK || gotUpcomingLimit != 100 {
		t.Fatalf("upcoming clamped code=%d limit=%d", rec.Code, gotUpcomingLimit)
	}
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/assessments/upcoming?limit=0", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("upcoming limit=0 code=%d, want 400", rec.Code)
	}

	// GET /api/v1/assessments/{assessmentID} (200 & 404; must not collide with /upcoming)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/assessments/a1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("get assessment a1 code = %d, want 200", rec.Code)
	}
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/assessments/nope", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("get assessment nope code = %d, want 404", rec.Code)
	}

	// GET /api/v1/search (400 when q empty, 400 bad limit, 200 valid)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/search", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("search empty q code = %d, want 400", rec.Code)
	}
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/search?q=graphs&limit=-5", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("search negative limit code = %d, want 400", rec.Code)
	}
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/search?q=graphs&limit=15", nil))
	if rec.Code != http.StatusOK || gotSearchQuery != "graphs" || gotSearchLimit != 15 {
		t.Fatalf("search valid code=%d q=%q limit=%d", rec.Code, gotSearchQuery, gotSearchLimit)
	}
}

func TestPanicRecoveryAndLoggingMiddleware(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))

	srv := NewServer(Config{
		Query: &fakeQueryBackend{
			listCoursesFn: func(context.Context, bool) ([]model.Course, error) {
				panic("unexpected nil pointer in backend")
			},
			pingFn: func(context.Context) error { return nil },
		},
		Logger: logger,
	})

	// Normal request logs method, path, status
	recOK := httptest.NewRecorder()
	srv.ServeHTTP(recOK, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if recOK.Code != http.StatusOK {
		t.Fatalf("healthz status = %d, want 200", recOK.Code)
	}
	if !strings.Contains(logBuf.String(), `"path":"/healthz"`) || !strings.Contains(logBuf.String(), `"status":200`) {
		t.Fatalf("expected request log entry, got %s", logBuf.String())
	}

	// Panicking handler is recovered with 500 JSON error envelope
	recPanic := httptest.NewRecorder()
	srv.ServeHTTP(recPanic, httptest.NewRequest(http.MethodGet, "/api/v1/courses", nil))
	if recPanic.Code != http.StatusInternalServerError {
		t.Fatalf("panic status = %d, want 500", recPanic.Code)
	}
	errResp := decodeJSON[ErrorResponse](t, recPanic.Body)
	if errResp.Error.Code != "internal_error" {
		t.Fatalf("panic error code = %q, want internal_error", errResp.Error.Code)
	}
	if !strings.Contains(logBuf.String(), "http handler panic recovered") {
		t.Fatalf("expected panic log entry, got %s", logBuf.String())
	}
}
