package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/model"
	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/scraper"
	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/service"
)

const (
	defaultListLimit = 20
	maxListLimit     = 100
)

// ToolDefinition describes an MCP tool exposed via tools/list.
type ToolDefinition struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

// ToolContent represents a content block inside an MCP tools/call result.
type ToolContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// CallToolResult is the MCP tools/call response payload.
type CallToolResult struct {
	Content []ToolContent `json:"content"`
	IsError bool          `json:"isError,omitempty"`
}

type insufficientScopeError struct {
	RequiredScope string
	Message       string
}

func (e *insufficientScopeError) Error() string {
	return e.Message
}

func toolDefinitions() []ToolDefinition {
	return []ToolDefinition{
		{
			Name:        "list_courses",
			Description: "List enrolled NEO LMS courses from the local cache.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"active_only": map[string]any{
						"type":        "boolean",
						"description": "When true (default), return only active courses.",
						"default":     true,
					},
				},
				"additionalProperties": false,
			},
		},
		{
			Name:        "list_lessons",
			Description: "List all lessons belonging to a NEO LMS course.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"course_id": map[string]any{
						"type":        "string",
						"description": "NEO LMS course ID.",
					},
				},
				"required":             []string{"course_id"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "get_lesson_sections",
			Description: "Get all sections of a lesson along with their attached document metadata.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"lesson_id": map[string]any{
						"type":        "string",
						"description": "NEO LMS lesson ID.",
					},
				},
				"required":             []string{"lesson_id"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "list_assessments",
			Description: "List assessments for a course or upcoming assessments across all courses.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"course_id": map[string]any{
						"type":        "string",
						"description": "Optional NEO LMS course ID to filter assessments.",
					},
					"upcoming_only": map[string]any{
						"type":        "boolean",
						"description": "When true, return only upcoming assessments ordered by due date.",
						"default":     false,
					},
					"limit": map[string]any{
						"type":        "integer",
						"description": "Maximum number of assessments to return (default 20, max 100).",
						"minimum":     1,
						"maximum":     maxListLimit,
						"default":     defaultListLimit,
					},
				},
				"additionalProperties": false,
			},
		},
		{
			Name:        "get_assessment",
			Description: "Get full details of a single NEO LMS assessment by ID.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"assessment_id": map[string]any{
						"type":        "string",
						"description": "NEO LMS assessment ID.",
					},
				},
				"required":             []string{"assessment_id"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "search_lms",
			Description: "Full-text search across cached courses, lessons, sections, and assessments.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query": map[string]any{
						"type":        "string",
						"description": "Search query text.",
					},
					"limit": map[string]any{
						"type":        "integer",
						"description": "Maximum number of results to return (default 20, max 100).",
						"minimum":     1,
						"maximum":     maxListLimit,
						"default":     defaultListLimit,
					},
				},
				"required":             []string{"query"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "get_sync_status",
			Description: "Return the latest NEO LMS scrape run, scheduler state, and degraded session guidance.",
			InputSchema: map[string]any{
				"type":                 "object",
				"properties":           map[string]any{},
				"additionalProperties": false,
			},
		},
		{
			Name:        "trigger_sync",
			Description: "Trigger an on-demand NEO LMS sync (requires mcp:sync scope).",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"course_id": map[string]any{
						"type":        "string",
						"description": "Optional course ID to scope the sync.",
					},
					"skip_lessons": map[string]any{
						"type":        "boolean",
						"description": "When true, skip lesson and section scraping.",
					},
					"skip_assessments": map[string]any{
						"type":        "boolean",
						"description": "When true, skip assessment and quiz scraping.",
					},
				},
				"additionalProperties": false,
			},
		},
	}
}

func (s *Server) callTool(ctx context.Context, name string, rawArgs json.RawMessage) (CallToolResult, error) {
	switch name {
	case "list_courses", "list_lessons", "get_lesson_sections",
		"list_assessments", "get_assessment", "search_lms", "get_sync_status":
		claims, ok := ClaimsFromContext(ctx)
		if !ok || !claims.HasScope(ScopeRead) {
			return CallToolResult{}, &insufficientScopeError{
				RequiredScope: ScopeRead,
				Message:       fmt.Sprintf("insufficient scope: %s is required to call %s", ScopeRead, name),
			}
		}
	}

	switch name {
	case "list_courses":
		return s.toolListCourses(ctx, rawArgs)
	case "list_lessons":
		return s.toolListLessons(ctx, rawArgs)
	case "get_lesson_sections":
		return s.toolGetLessonSections(ctx, rawArgs)
	case "list_assessments":
		return s.toolListAssessments(ctx, rawArgs)
	case "get_assessment":
		return s.toolGetAssessment(ctx, rawArgs)
	case "search_lms":
		return s.toolSearchLMS(ctx, rawArgs)
	case "get_sync_status":
		return s.toolGetSyncStatus(ctx)
	case "trigger_sync":
		return s.toolTriggerSync(ctx, rawArgs)
	default:
		return CallToolResult{}, fmt.Errorf("unknown tool %q", name)
	}
}

func (s *Server) toolListCourses(ctx context.Context, rawArgs json.RawMessage) (CallToolResult, error) {
	var args struct {
		ActiveOnly *bool `json:"active_only"`
	}
	if err := decodeToolArgs(rawArgs, &args); err != nil {
		return toolErrorResult(err.Error()), nil
	}
	activeOnly := true
	if args.ActiveOnly != nil {
		activeOnly = *args.ActiveOnly
	}
	courses, err := s.query.ListCourses(ctx, activeOnly)
	if err != nil {
		return toolErrorResult(fmt.Sprintf("failed to list courses: %v", err)), nil
	}
	if courses == nil {
		courses = []model.Course{}
	}
	return toolJSONResult(map[string]any{
		"active_only": activeOnly,
		"count":       len(courses),
		"courses":     courses,
	})
}

func (s *Server) toolListLessons(ctx context.Context, rawArgs json.RawMessage) (CallToolResult, error) {
	var args struct {
		CourseID string `json:"course_id"`
	}
	if err := decodeToolArgs(rawArgs, &args); err != nil {
		return toolErrorResult(err.Error()), nil
	}
	courseID := strings.TrimSpace(args.CourseID)
	if courseID == "" {
		return toolErrorResult("course_id is required"), nil
	}
	lessons, err := s.query.ListLessonsByCourse(ctx, courseID)
	if err != nil {
		return toolErrorResult(fmt.Sprintf("failed to list lessons: %v", err)), nil
	}
	if lessons == nil {
		lessons = []model.Lesson{}
	}
	return toolJSONResult(map[string]any{
		"course_id": courseID,
		"count":     len(lessons),
		"lessons":   lessons,
	})
}

type sectionWithDocuments struct {
	model.LessonSection
	Documents []model.LessonDocument `json:"documents"`
}

func (s *Server) toolGetLessonSections(ctx context.Context, rawArgs json.RawMessage) (CallToolResult, error) {
	var args struct {
		LessonID string `json:"lesson_id"`
	}
	if err := decodeToolArgs(rawArgs, &args); err != nil {
		return toolErrorResult(err.Error()), nil
	}
	lessonID := strings.TrimSpace(args.LessonID)
	if lessonID == "" {
		return toolErrorResult("lesson_id is required"), nil
	}
	sections, err := s.query.ListSectionsByLesson(ctx, lessonID)
	if err != nil {
		return toolErrorResult(fmt.Sprintf("failed to list lesson sections: %v", err)), nil
	}

	out := make([]sectionWithDocuments, 0, len(sections))
	for _, sec := range sections {
		docs, err := s.query.ListDocumentsBySection(ctx, sec.ID)
		if err != nil {
			return toolErrorResult(fmt.Sprintf("failed to list documents for section %s: %v", sec.ID, err)), nil
		}
		if docs == nil {
			docs = []model.LessonDocument{}
		}
		out = append(out, sectionWithDocuments{
			LessonSection: sec,
			Documents:     docs,
		})
	}
	return toolJSONResult(map[string]any{
		"lesson_id": lessonID,
		"count":     len(out),
		"sections":  out,
	})
}

func (s *Server) toolListAssessments(ctx context.Context, rawArgs json.RawMessage) (CallToolResult, error) {
	var args struct {
		CourseID     string `json:"course_id"`
		UpcomingOnly bool   `json:"upcoming_only"`
		Limit        int    `json:"limit"`
	}
	if err := decodeToolArgs(rawArgs, &args); err != nil {
		return toolErrorResult(err.Error()), nil
	}
	limit := clampLimit(args.Limit)
	courseID := strings.TrimSpace(args.CourseID)

	var (
		assessments []model.Assessment
		err         error
	)
	if courseID != "" && !args.UpcomingOnly {
		assessments, err = s.query.ListAssessmentsByCourse(ctx, courseID)
		if err != nil {
			return toolErrorResult(fmt.Sprintf("failed to list assessments: %v", err)), nil
		}
		if len(assessments) > limit {
			assessments = assessments[:limit]
		}
	} else {
		assessments, err = s.query.ListUpcomingAssessments(ctx, limit)
		if err != nil {
			return toolErrorResult(fmt.Sprintf("failed to list upcoming assessments: %v", err)), nil
		}
		if courseID != "" {
			filtered := make([]model.Assessment, 0, len(assessments))
			for _, a := range assessments {
				if a.CourseID == courseID {
					filtered = append(filtered, a)
				}
			}
			assessments = filtered
		}
	}
	if assessments == nil {
		assessments = []model.Assessment{}
	}
	return toolJSONResult(map[string]any{
		"course_id":     courseID,
		"upcoming_only": args.UpcomingOnly || courseID == "",
		"count":         len(assessments),
		"assessments":   assessments,
	})
}

func (s *Server) toolGetAssessment(ctx context.Context, rawArgs json.RawMessage) (CallToolResult, error) {
	var args struct {
		AssessmentID string `json:"assessment_id"`
	}
	if err := decodeToolArgs(rawArgs, &args); err != nil {
		return toolErrorResult(err.Error()), nil
	}
	assessmentID := strings.TrimSpace(args.AssessmentID)
	if assessmentID == "" {
		return toolErrorResult("assessment_id is required"), nil
	}
	assessment, err := s.query.GetAssessment(ctx, assessmentID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return toolErrorResult(fmt.Sprintf("assessment %q not found", assessmentID)), nil
		}
		return toolErrorResult(fmt.Sprintf("failed to get assessment: %v", err)), nil
	}
	if assessment == nil {
		return toolErrorResult(fmt.Sprintf("assessment %q not found", assessmentID)), nil
	}
	return toolJSONResult(assessment)
}

func (s *Server) toolSearchLMS(ctx context.Context, rawArgs json.RawMessage) (CallToolResult, error) {
	var args struct {
		Query string `json:"query"`
		Limit int    `json:"limit"`
	}
	if err := decodeToolArgs(rawArgs, &args); err != nil {
		return toolErrorResult(err.Error()), nil
	}
	q := strings.TrimSpace(args.Query)
	if q == "" {
		return toolErrorResult("query is required"), nil
	}
	limit := clampLimit(args.Limit)
	results, err := s.query.Search(ctx, q, limit)
	if err != nil {
		return toolErrorResult(fmt.Sprintf("search failed: %v", err)), nil
	}
	if results == nil {
		results = []SearchResult{}
	}
	return toolJSONResult(map[string]any{
		"query":   q,
		"count":   len(results),
		"results": results,
	})
}

func (s *Server) toolGetSyncStatus(ctx context.Context) (CallToolResult, error) {
	status, err := s.query.GetSyncStatus(ctx)
	if err != nil {
		return toolErrorResult(fmt.Sprintf("failed to get sync status: %v", err)), nil
	}

	var schedStatus *SchedulerStatus
	if s.scheduler != nil {
		st := s.scheduler.Status()
		schedStatus = &st
	}

	degraded, guidance := evaluateSyncGuidance(status, schedStatus)
	if degraded {
		status.Degraded = true
	}

	resp := map[string]any{
		"sync":     status,
		"degraded": degraded,
	}
	if schedStatus != nil {
		resp["scheduler"] = schedStatus
	}
	if guidance != "" {
		resp["guidance"] = guidance
	}
	return toolJSONResult(resp)
}

func (s *Server) toolTriggerSync(ctx context.Context, rawArgs json.RawMessage) (CallToolResult, error) {
	claims, ok := ClaimsFromContext(ctx)
	if !ok || !claims.HasScope(ScopeSync) {
		return CallToolResult{}, &insufficientScopeError{
			RequiredScope: ScopeSync,
			Message:       "insufficient scope: mcp:sync is required to call trigger_sync",
		}
	}

	if s.sync == nil {
		return toolErrorResult("sync backend is not configured on this server"), nil
	}

	var args struct {
		CourseID        string `json:"course_id"`
		SkipLessons     bool   `json:"skip_lessons"`
		SkipAssessments bool   `json:"skip_assessments"`
	}
	if err := decodeToolArgs(rawArgs, &args); err != nil {
		return toolErrorResult(err.Error()), nil
	}

	opts := scraper.ScrapeOptions{
		CourseID:        strings.TrimSpace(args.CourseID),
		SkipLessons:     args.SkipLessons,
		SkipAssessments: args.SkipAssessments,
	}

	res, err := s.sync.SyncOnceWithTrigger(ctx, model.ScrapeTriggerMCP, opts)
	if err != nil {
		if errors.Is(err, service.ErrSyncInProgress) {
			return toolErrorResult("sync already in progress; please wait for the active run to finish"), nil
		}
		if res.RunID == 0 {
			return toolErrorResult(fmt.Sprintf("sync failed: %v", err)), nil
		}
		// Partial sync completed (e.g., cache saved but downstream sink failed).
		return toolJSONResult(map[string]any{
			"run_id":      res.RunID,
			"status":      res.Status,
			"summary":     res.Summary,
			"started_at":  res.StartedAt,
			"finished_at": res.FinishedAt,
			"duration_ms": res.Duration.Milliseconds(),
			"warning":     err.Error(),
		})
	}

	return toolJSONResult(map[string]any{
		"run_id":      res.RunID,
		"status":      res.Status,
		"summary":     res.Summary,
		"started_at":  res.StartedAt,
		"finished_at": res.FinishedAt,
		"duration_ms": res.Duration.Milliseconds(),
	})
}

func evaluateSyncGuidance(status SyncStatus, sched *SchedulerStatus) (bool, string) {
	degraded := status.Degraded
	var errText string
	if status.DegradedReason != "" {
		errText = status.DegradedReason
	}
	if status.LatestRun != nil && status.LatestRun.Status == model.ScrapeRunStatusError {
		degraded = true
		if errText == "" {
			errText = status.LatestRun.ErrorText
		}
	}
	if sched != nil && sched.ConsecutiveFailures > 0 {
		degraded = true
		if errText == "" {
			errText = sched.LastError
		}
	}

	if !degraded {
		return false, ""
	}

	lower := strings.ToLower(errText)
	if strings.Contains(lower, "session") ||
		strings.Contains(lower, "login") ||
		strings.Contains(lower, "auth") ||
		strings.Contains(lower, "password") ||
		strings.Contains(lower, "expired") ||
		strings.Contains(lower, "401") ||
		strings.Contains(lower, "403") {
		return true, "NEO LMS session appears expired or credentials/password changed. Re-authenticate on the host with a headed fresh login (e.g. `neolms-hub login --headed --fresh`) to refresh AUTH_FILE, then run sync again."
	}

	return true, "Latest sync run reported an error. Inspect the host logs or re-authenticate with a headed fresh login (`neolms-hub login --headed --fresh`) if your NEO LMS session expired or password changed."
}

func decodeToolArgs(raw json.RawMessage, dst any) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return fmt.Errorf("invalid tool arguments: %v", err)
	}
	return nil
}

func clampLimit(limit int) int {
	if limit <= 0 {
		return defaultListLimit
	}
	if limit > maxListLimit {
		return maxListLimit
	}
	return limit
}

func toolJSONResult(v any) (CallToolResult, error) {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return CallToolResult{}, err
	}
	return CallToolResult{
		Content: []ToolContent{
			{Type: "text", Text: string(b)},
		},
	}, nil
}

func toolErrorResult(msg string) CallToolResult {
	return CallToolResult{
		Content: []ToolContent{
			{Type: "text", Text: msg},
		},
		IsError: true,
	}
}
