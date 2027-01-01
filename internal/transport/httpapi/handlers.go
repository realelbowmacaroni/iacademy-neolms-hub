package httpapi

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"

	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/model"
	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/scraper"
	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/service"
)

const sessionReauthHint = "NEO LMS session appears expired or credentials/password changed; re-authenticate with `hub login --headed` and retry refresh."

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	now := s.now()
	if s.query == nil {
		writeJSON(w, http.StatusOK, HealthResponse{
			Status:    "ok",
			Database:  "unconfigured",
			Timestamp: now,
		})
		return
	}
	if err := s.query.Ping(r.Context()); err != nil {
		s.logger.Warn("healthz database ping failed", "error", err)
		writeJSON(w, http.StatusServiceUnavailable, HealthResponse{
			Status:    "degraded",
			Database:  "error",
			Error:     err.Error(),
			Timestamp: now,
		})
		return
	}
	writeJSON(w, http.StatusOK, HealthResponse{
		Status:    "ok",
		Database:  "ok",
		Timestamp: now,
	})
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if !s.requireQuery(w) {
		return
	}
	syncStatus, err := s.query.GetSyncStatus(r.Context())
	if err != nil {
		s.writeBackendError(w, "sync status", err)
		return
	}

	var schedStatus *SchedulerStatus
	if s.scheduler != nil {
		st := s.scheduler.Status()
		schedStatus = &st
	}

	degraded, reason, hint := evaluateDegradedStatus(syncStatus, schedStatus)
	syncStatus.Degraded = degraded
	if syncStatus.DegradedReason == "" {
		syncStatus.DegradedReason = reason
	}
	if syncStatus.ActionHint == "" {
		syncStatus.ActionHint = hint
	}

	overall := "ok"
	if degraded {
		overall = "degraded"
	}

	writeJSON(w, http.StatusOK, StatusResponse{
		Status:         overall,
		Degraded:       degraded,
		DegradedReason: syncStatus.DegradedReason,
		ActionHint:     syncStatus.ActionHint,
		Sync:           syncStatus,
		Scheduler:      schedStatus,
		Timestamp:      s.now(),
	})
}

func evaluateDegradedStatus(syncStatus SyncStatus, sched *SchedulerStatus) (bool, string, string) {
	degraded := syncStatus.Degraded
	reason := syncStatus.DegradedReason
	hint := syncStatus.ActionHint

	errText := ""
	if syncStatus.LatestRun != nil {
		switch syncStatus.LatestRun.Status {
		case model.ScrapeRunStatusError:
			degraded = true
			errText = syncStatus.LatestRun.ErrorText
			if reason == "" {
				if errText != "" {
					reason = errText
				} else {
					reason = "latest scrape run failed"
				}
			}
		case model.ScrapeRunStatusPartial:
			degraded = true
			errText = syncStatus.LatestRun.ErrorText
			if reason == "" {
				if errText != "" {
					reason = errText
				} else {
					reason = "latest scrape run completed with partial errors"
				}
			}
		}
	}

	if sched != nil && sched.ConsecutiveFailures > 0 {
		degraded = true
		if errText == "" {
			errText = sched.LastError
		}
		if reason == "" {
			if sched.LastError != "" {
				reason = sched.LastError
			} else {
				reason = fmt.Sprintf("scheduler has %d consecutive failure(s)", sched.ConsecutiveFailures)
			}
		}
	}

	if degraded && hint == "" {
		if looksLikeSessionOrAuthError(errText) || looksLikeSessionOrAuthError(reason) {
			hint = sessionReauthHint
		} else if syncStatus.LatestRun != nil && syncStatus.LatestRun.Status == model.ScrapeRunStatusPartial {
			hint = "PostgreSQL cache is up to date, but a downstream sink error occurred; check logs and retry refresh."
		} else {
			hint = "Check service logs and retry refresh; if NEO LMS login or password changed, re-authenticate with `hub login --headed`."
		}
	}

	return degraded, reason, hint
}

func looksLikeSessionOrAuthError(msg string) bool {
	if msg == "" {
		return false
	}
	lower := strings.ToLower(msg)
	for _, needle := range []string{
		"session",
		"expired",
		"login",
		"auth",
		"cookie",
		"password",
		"unauthorized",
		"forbidden",
		"redirected to login",
		"401",
		"403",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func (s *Server) handleRefresh(w http.ResponseWriter, r *http.Request) {
	if s.sync == nil {
		writeError(w, http.StatusServiceUnavailable, "sync_unavailable", "sync backend is not configured")
		return
	}

	opts, err := parseRefreshOptions(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}

	res, err := s.sync.SyncOnceWithTrigger(r.Context(), model.ScrapeTriggerManual, opts)
	if err != nil {
		if errors.Is(err, service.ErrSyncInProgress) {
			writeError(w, http.StatusConflict, "sync_in_progress", "a sync run is already in progress")
			return
		}
		// Partial sync means the PostgreSQL snapshot succeeded and only a downstream
		// sink reported errors; surface the result honestly with a warning.
		if res.Status == model.ScrapeRunStatusPartial {
			writeJSON(w, http.StatusOK, RefreshResponse{
				RunID:      res.RunID,
				Status:     res.Status,
				Summary:    res.Summary,
				StartedAt:  res.StartedAt,
				FinishedAt: res.FinishedAt,
				DurationMs: res.Duration.Milliseconds(),
				Warning:    err.Error(),
			})
			return
		}
		s.logger.Error("manual refresh failed", "error", err)
		writeError(w, http.StatusInternalServerError, "sync_failed", err.Error())
		return
	}

	writeJSON(w, http.StatusOK, RefreshResponse{
		RunID:      res.RunID,
		Status:     res.Status,
		Summary:    res.Summary,
		StartedAt:  res.StartedAt,
		FinishedAt: res.FinishedAt,
		DurationMs: res.Duration.Milliseconds(),
	})
}

func parseRefreshOptions(r *http.Request) (scraper.ScrapeOptions, error) {
	var opts scraper.ScrapeOptions

	if qCourseID := strings.TrimSpace(r.URL.Query().Get("course_id")); qCourseID != "" {
		opts.CourseID = qCourseID
	}
	if v, err := parseOptionalBoolParam(r, "skip_lessons", false); err != nil {
		return opts, err
	} else {
		opts.SkipLessons = v
	}
	if v, err := parseOptionalBoolParam(r, "skip_assessments", false); err != nil {
		return opts, err
	} else {
		opts.SkipAssessments = v
	}

	if r.Body != nil && r.ContentLength != 0 {
		limited := io.LimitReader(r.Body, maxBodyBytes+1)
		raw, err := io.ReadAll(limited)
		if err != nil {
			return opts, fmt.Errorf("failed to read request body")
		}
		if len(raw) > maxBodyBytes {
			return opts, fmt.Errorf("request body too large")
		}
		trimmed := strings.TrimSpace(string(raw))
		if trimmed != "" {
			var req RefreshRequest
			dec := json.NewDecoder(strings.NewReader(trimmed))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&req); err != nil {
				return opts, fmt.Errorf("invalid JSON body: %w", err)
			}
			if strings.TrimSpace(req.CourseID) != "" {
				opts.CourseID = strings.TrimSpace(req.CourseID)
			}
			if req.SkipLessons != nil {
				opts.SkipLessons = *req.SkipLessons
			}
			if req.SkipAssessments != nil {
				opts.SkipAssessments = *req.SkipAssessments
			}
		}
	}

	return opts, nil
}

func (s *Server) handleListCourses(w http.ResponseWriter, r *http.Request) {
	if !s.requireQuery(w) {
		return
	}
	activeOnly, err := parseOptionalBoolParam(r, "active", true)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_query", err.Error())
		return
	}
	courses, err := s.query.ListCourses(r.Context(), activeOnly)
	if err != nil {
		s.writeBackendError(w, "courses", err)
		return
	}
	if courses == nil {
		courses = []model.Course{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"courses": courses,
		"count":   len(courses),
	})
}

func (s *Server) handleGetCourse(w http.ResponseWriter, r *http.Request) {
	if !s.requireQuery(w) {
		return
	}
	courseID := strings.TrimSpace(r.PathValue("courseID"))
	if courseID == "" {
		writeError(w, http.StatusBadRequest, "invalid_path", "courseID is required")
		return
	}
	course, err := s.query.GetCourse(r.Context(), courseID)
	if err != nil {
		s.writeBackendError(w, "course", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"course": course,
	})
}

func (s *Server) handleListLessonsByCourse(w http.ResponseWriter, r *http.Request) {
	if !s.requireQuery(w) {
		return
	}
	courseID := strings.TrimSpace(r.PathValue("courseID"))
	if courseID == "" {
		writeError(w, http.StatusBadRequest, "invalid_path", "courseID is required")
		return
	}
	lessons, err := s.query.ListLessonsByCourse(r.Context(), courseID)
	if err != nil {
		s.writeBackendError(w, "lessons", err)
		return
	}
	if lessons == nil {
		lessons = []model.Lesson{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"course_id": courseID,
		"lessons":   lessons,
		"count":     len(lessons),
	})
}

func (s *Server) handleListSectionsByLesson(w http.ResponseWriter, r *http.Request) {
	if !s.requireQuery(w) {
		return
	}
	lessonID := strings.TrimSpace(r.PathValue("lessonID"))
	if lessonID == "" {
		writeError(w, http.StatusBadRequest, "invalid_path", "lessonID is required")
		return
	}
	sections, err := s.query.ListSectionsByLesson(r.Context(), lessonID)
	if err != nil {
		s.writeBackendError(w, "sections", err)
		return
	}
	if sections == nil {
		sections = []model.LessonSection{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"lesson_id": lessonID,
		"sections":  sections,
		"count":     len(sections),
	})
}

func (s *Server) handleListDocumentsBySection(w http.ResponseWriter, r *http.Request) {
	if !s.requireQuery(w) {
		return
	}
	sectionID := strings.TrimSpace(r.PathValue("sectionID"))
	if sectionID == "" {
		writeError(w, http.StatusBadRequest, "invalid_path", "sectionID is required")
		return
	}
	docs, err := s.query.ListDocumentsBySection(r.Context(), sectionID)
	if err != nil {
		s.writeBackendError(w, "documents", err)
		return
	}
	if docs == nil {
		docs = []model.LessonDocument{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"section_id": sectionID,
		"documents":  docs,
		"count":      len(docs),
	})
}

func (s *Server) handleDownloadDocument(w http.ResponseWriter, r *http.Request) {
	if !s.requireQuery(w) {
		return
	}
	documentID := strings.TrimSpace(r.PathValue("documentID"))
	if documentID == "" {
		writeError(w, http.StatusBadRequest, "invalid_path", "documentID is required")
		return
	}

	doc, err := s.query.GetDocument(r.Context(), documentID)
	if err != nil {
		s.writeBackendError(w, "document", err)
		return
	}

	data, err := s.query.ReadDocumentContent(r.Context(), documentID)
	if err != nil {
		s.writeBackendError(w, "document content", err)
		return
	}

	etagHash := strings.TrimSpace(doc.SHA256)
	if etagHash == "" {
		sum := sha256.Sum256(data)
		etagHash = hex.EncodeToString(sum[:])
	}
	etag := fmt.Sprintf(`"%s"`, etagHash)

	safeName := sanitizeAttachmentFilename(doc.Filename, documentID)
	contentType := detectDocumentContentType(safeName, data)
	disposition := mime.FormatMediaType("attachment", map[string]string{"filename": safeName})
	if disposition == "" {
		disposition = `attachment; filename="document"`
	}

	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", disposition)
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")

	if matchesIfNoneMatch(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}

	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *Server) handleListAssessmentsByCourse(w http.ResponseWriter, r *http.Request) {
	if !s.requireQuery(w) {
		return
	}
	courseID := strings.TrimSpace(r.PathValue("courseID"))
	if courseID == "" {
		writeError(w, http.StatusBadRequest, "invalid_path", "courseID is required")
		return
	}
	assessments, err := s.query.ListAssessmentsByCourse(r.Context(), courseID)
	if err != nil {
		s.writeBackendError(w, "assessments", err)
		return
	}
	if assessments == nil {
		assessments = []model.Assessment{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"course_id":   courseID,
		"assessments": assessments,
		"count":       len(assessments),
	})
}

func (s *Server) handleListUpcomingAssessments(w http.ResponseWriter, r *http.Request) {
	if !s.requireQuery(w) {
		return
	}
	limit, err := parseLimitParam(r, defaultLimit, maxLimit)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_query", err.Error())
		return
	}
	assessments, err := s.query.ListUpcomingAssessments(r.Context(), limit)
	if err != nil {
		s.writeBackendError(w, "upcoming assessments", err)
		return
	}
	if assessments == nil {
		assessments = []model.Assessment{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"assessments": assessments,
		"count":       len(assessments),
		"limit":       limit,
	})
}

func (s *Server) handleGetAssessment(w http.ResponseWriter, r *http.Request) {
	if !s.requireQuery(w) {
		return
	}
	assessmentID := strings.TrimSpace(r.PathValue("assessmentID"))
	if assessmentID == "" {
		writeError(w, http.StatusBadRequest, "invalid_path", "assessmentID is required")
		return
	}
	assessment, err := s.query.GetAssessment(r.Context(), assessmentID)
	if err != nil {
		s.writeBackendError(w, "assessment", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"assessment": assessment,
	})
}

func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	if !s.requireQuery(w) {
		return
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		writeError(w, http.StatusBadRequest, "invalid_query", "query parameter q is required")
		return
	}
	limit, err := parseLimitParam(r, defaultLimit, maxLimit)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_query", err.Error())
		return
	}
	results, err := s.query.Search(r.Context(), q, limit)
	if err != nil {
		s.writeBackendError(w, "search", err)
		return
	}
	if results == nil {
		results = []SearchResult{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"query":   q,
		"results": results,
		"count":   len(results),
		"limit":   limit,
	})
}

func sanitizeAttachmentFilename(raw, fallbackID string) string {
	if cleaned := sanitizeFilenameToken(raw); cleaned != "" {
		return cleaned
	}
	if cleaned := sanitizeFilenameToken(fallbackID); cleaned != "" {
		return cleaned
	}
	return "document"
}

func sanitizeFilenameToken(raw string) string {
	// Normalize Windows and POSIX path separators before taking the base name.
	normalized := strings.ReplaceAll(raw, "\\", "/")
	base := path.Base(strings.TrimSpace(normalized))
	if base == "." || base == "/" || base == "" {
		return ""
	}

	var b strings.Builder
	for _, r := range base {
		if unicode.IsControl(r) || r == '"' || r == '\\' || r == '/' || r == ';' {
			b.WriteByte('_')
			continue
		}
		b.WriteRune(r)
	}

	return strings.Trim(strings.TrimSpace(b.String()), ".")
}

func detectDocumentContentType(filename string, data []byte) string {
	if ext := strings.ToLower(filepath.Ext(filename)); ext != "" {
		if ct := mime.TypeByExtension(ext); ct != "" {
			return ct
		}
	}
	if len(data) > 0 {
		return http.DetectContentType(data)
	}
	return "application/octet-stream"
}

func matchesIfNoneMatch(headerVal, etag string) bool {
	if strings.TrimSpace(headerVal) == "" {
		return false
	}
	for _, part := range strings.Split(headerVal, ",") {
		candidate := strings.TrimSpace(part)
		if candidate == "*" || candidate == etag || candidate == "W/"+etag {
			return true
		}
	}
	return false
}
