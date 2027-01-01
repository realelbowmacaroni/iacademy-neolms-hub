package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/model"
	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/scraper"
	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/service"
)

type stubSyncBackend struct {
	lastTrigger model.ScrapeTrigger
	lastOpts    scraper.ScrapeOptions
	result      service.SyncResult
	err         error
	calls       int
}

func (s *stubSyncBackend) SyncOnceWithTrigger(_ context.Context, trigger model.ScrapeTrigger, opts scraper.ScrapeOptions) (service.SyncResult, error) {
	s.calls++
	s.lastTrigger = trigger
	s.lastOpts = opts
	return s.result, s.err
}

type stubSchedulerBackend struct {
	status SchedulerStatus
}

func (s *stubSchedulerBackend) Status() SchedulerStatus {
	return s.status
}

func callMCPJSONRPC(t *testing.T, srv http.Handler, token, sessionID string, payload any) *httptest.ResponseRecorder {
	t.Helper()
	b, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	if sessionID != "" {
		req.Header.Set(mcpSessionHeader, sessionID)
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

func initMCPSession(t *testing.T, srv http.Handler, token string) string {
	t.Helper()
	rec := callMCPJSONRPC(t, srv, token, "", map[string]any{
		"jsonrpc": "2.0",
		"id":      "init",
		"method":  "initialize",
		"params": map[string]any{
			"protocolVersion": mcpProtocolVersion,
		},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("initialize status = %d, body = %s", rec.Code, rec.Body.String())
	}
	sessionID := rec.Header().Get(mcpSessionHeader)
	if sessionID == "" {
		t.Fatalf("missing %s header from initialize", mcpSessionHeader)
	}
	return sessionID
}

func decodeToolResult(t *testing.T, rec *httptest.ResponseRecorder) CallToolResult {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d: %s", rec.Code, rec.Body.String())
	}
	var env struct {
		JSONRPC string          `json:"jsonrpc"`
		Result  CallToolResult  `json:"result"`
		Error   *jsonRPCError   `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode json-rpc response: %v (body=%s)", err, rec.Body.String())
	}
	if env.Error != nil {
		t.Fatalf("unexpected json-rpc error: %+v", env.Error)
	}
	return env.Result
}

func TestMCPStreamableHTTPLifecycle(t *testing.T) {
	srv, _ := newTestServer(t, nil)
	token, err := srv.OAuth().SignAccessToken("client-1", ScopeRead)
	if err != nil {
		t.Fatalf("SignAccessToken: %v", err)
	}

	// 1. initialize
	rec := callMCPJSONRPC(t, srv, token, "", map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params": map[string]any{
			"protocolVersion": "2025-03-26",
			"clientInfo":      map[string]any{"name": "claude", "version": "1.0"},
		},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("initialize status = %d, body = %s", rec.Code, rec.Body.String())
	}
	sessionID := rec.Header().Get(mcpSessionHeader)
	if sessionID == "" {
		t.Fatal("expected Mcp-Session-Id header from initialize")
	}

	// 2. notifications/initialized -> 202 Accepted
	rec = callMCPJSONRPC(t, srv, token, sessionID, map[string]any{
		"jsonrpc": "2.0",
		"method":  "notifications/initialized",
	})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("notifications/initialized status = %d, want 202", rec.Code)
	}

	// 3. ping -> 200 OK
	rec = callMCPJSONRPC(t, srv, token, sessionID, map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "ping",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("ping status = %d, want 200", rec.Code)
	}

	// 4. GET /mcp -> 405 Method Not Allowed
	getReq := httptest.NewRequest(http.MethodGet, "/mcp", nil)
	getReq.Header.Set("Authorization", "Bearer "+token)
	getRec := httptest.NewRecorder()
	srv.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /mcp status = %d, want 405", getRec.Code)
	}

	// 5. DELETE /mcp terminates session; subsequent call with same session returns 404.
	delReq := httptest.NewRequest(http.MethodDelete, "/mcp", nil)
	delReq.Header.Set("Authorization", "Bearer "+token)
	delReq.Header.Set(mcpSessionHeader, sessionID)
	delRec := httptest.NewRecorder()
	srv.ServeHTTP(delRec, delReq)
	if delRec.Code != http.StatusNoContent {
		t.Fatalf("DELETE /mcp status = %d, want 204", delRec.Code)
	}

	rec = callMCPJSONRPC(t, srv, token, sessionID, map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "ping",
	})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("POST /mcp after DELETE session status = %d, want 404", rec.Code)
	}
}

func TestMCPToolsListAndAllToolCalls(t *testing.T) {
	due := time.Date(2026, 5, 10, 23, 59, 0, 0, time.UTC)
	runFinished := time.Date(2026, 5, 1, 11, 30, 0, 0, time.UTC)
	query := &stubQueryBackend{
		courses: []model.Course{
			{ID: "c1", RawTitle: "CS101 - Algorithms", Code: "CS101", IsActive: true},
			{ID: "c2", RawTitle: "HIST100 - Archived", Code: "HIST100", IsActive: false},
		},
		lessons: map[string][]model.Lesson{
			"c1": {{ID: "l1", CourseID: "c1", Title: "Week 1: Sorting", Position: 1}},
		},
		sections: map[string][]model.LessonSection{
			"l1": {{ID: "s1", LessonID: "l1", Title: "Merge Sort Notes", ContentKind: model.ContentKindFlowPaperPDF}},
		},
		documents: map[string][]model.LessonDocument{
			"s1": {{ID: "d1", SectionID: "s1", Filename: "mergesort.pdf", Source: model.DocumentSourceFlowPaperPDF}},
		},
		assessments: []model.Assessment{
			{ID: "a1", CourseID: "c1", Title: "Lab 1", Kind: model.AssessmentKindDropbox, DueAt: &due, SubmissionStatus: model.SubmissionStatusPending},
			{ID: "a2", CourseID: "c2", Title: "Essay 1", Kind: model.AssessmentKindFreeform, DueAt: &due, SubmissionStatus: model.SubmissionStatusSubmitted},
		},
		searchRes: []SearchResult{
			{EntityType: model.EntityTypeSection, EntityID: "s1", CourseID: "c1", LessonID: "l1", Title: "Merge Sort Notes"},
		},
		syncStatus: SyncStatus{
			LatestRun: &model.ScrapeRun{
				ID:         42,
				Trigger:    model.ScrapeTriggerSchedule,
				StartedAt:  runFinished.Add(-30 * time.Second),
				FinishedAt: &runFinished,
				Status:     model.ScrapeRunStatusError,
				ErrorText:  "session expired: redirected to login page",
			},
			CourseCount:     2,
			AssessmentCount: 2,
		},
	}

	syncBackend := &stubSyncBackend{
		result: service.SyncResult{
			RunID:      43,
			Status:     model.ScrapeRunStatusOK,
			Summary:    model.DiffSummary{CoursesUpdated: 1},
			StartedAt:  time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC),
			FinishedAt: time.Date(2026, 5, 1, 12, 0, 5, 0, time.UTC),
			Duration:   5 * time.Second,
		},
	}
	schedBackend := &stubSchedulerBackend{
		status: SchedulerStatus{
			Enabled:             true,
			Interval:            15 * time.Minute,
			ConsecutiveFailures: 2,
			LastError:           "session expired",
		},
	}

	srv, _ := newTestServer(t, func(cfg *Config) {
		cfg.Query = query
		cfg.Sync = syncBackend
		cfg.Scheduler = schedBackend
	})

	readToken, err := srv.OAuth().SignAccessToken("client-read", ScopeRead)
	if err != nil {
		t.Fatalf("SignAccessToken read: %v", err)
	}
	syncToken, err := srv.OAuth().SignAccessToken("client-sync", ScopeRead+" "+ScopeSync)
	if err != nil {
		t.Fatalf("SignAccessToken sync: %v", err)
	}
	readSession := initMCPSession(t, srv, readToken)
	syncSession := initMCPSession(t, srv, syncToken)

	// 1. tools/list must expose all 8 tools.
	rec := callMCPJSONRPC(t, srv, readToken, readSession, map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/list",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("tools/list status = %d", rec.Code)
	}
	var listEnv struct {
		Result struct {
			Tools []ToolDefinition `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listEnv); err != nil {
		t.Fatalf("decode tools/list: %v", err)
	}
	if len(listEnv.Result.Tools) != 8 {
		t.Fatalf("tools/list count = %d, want 8", len(listEnv.Result.Tools))
	}

	// 2. list_courses (default active_only=true, then active_only=false).
	res := decodeToolResult(t, callMCPJSONRPC(t, srv, readToken, readSession, map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "tools/call",
		"params": map[string]any{"name": "list_courses", "arguments": map[string]any{}},
	}))
	if res.IsError || !strings.Contains(res.Content[0].Text, "CS101") || strings.Contains(res.Content[0].Text, "HIST100") {
		t.Errorf("list_courses default unexpected: %+v", res)
	}
	res = decodeToolResult(t, callMCPJSONRPC(t, srv, readToken, readSession, map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "tools/call",
		"params": map[string]any{"name": "list_courses", "arguments": map[string]any{"active_only": false}},
	}))
	if res.IsError || !strings.Contains(res.Content[0].Text, "HIST100") {
		t.Errorf("list_courses active_only=false unexpected: %+v", res)
	}

	// 3. list_lessons
	res = decodeToolResult(t, callMCPJSONRPC(t, srv, readToken, readSession, map[string]any{
		"jsonrpc": "2.0", "id": 4, "method": "tools/call",
		"params": map[string]any{"name": "list_lessons", "arguments": map[string]any{"course_id": "c1"}},
	}))
	if res.IsError || !strings.Contains(res.Content[0].Text, "Week 1: Sorting") {
		t.Errorf("list_lessons unexpected: %+v", res)
	}

	// 4. get_lesson_sections (must include attached documents metadata)
	res = decodeToolResult(t, callMCPJSONRPC(t, srv, readToken, readSession, map[string]any{
		"jsonrpc": "2.0", "id": 5, "method": "tools/call",
		"params": map[string]any{"name": "get_lesson_sections", "arguments": map[string]any{"lesson_id": "l1"}},
	}))
	if res.IsError || !strings.Contains(res.Content[0].Text, "mergesort.pdf") {
		t.Errorf("get_lesson_sections unexpected: %+v", res)
	}

	// 5. list_assessments (by course_id and upcoming_only)
	res = decodeToolResult(t, callMCPJSONRPC(t, srv, readToken, readSession, map[string]any{
		"jsonrpc": "2.0", "id": 6, "method": "tools/call",
		"params": map[string]any{"name": "list_assessments", "arguments": map[string]any{"course_id": "c1"}},
	}))
	if res.IsError || !strings.Contains(res.Content[0].Text, "Lab 1") || strings.Contains(res.Content[0].Text, "Essay 1") {
		t.Errorf("list_assessments by course unexpected: %+v", res)
	}
	res = decodeToolResult(t, callMCPJSONRPC(t, srv, readToken, readSession, map[string]any{
		"jsonrpc": "2.0", "id": 7, "method": "tools/call",
		"params": map[string]any{"name": "list_assessments", "arguments": map[string]any{"upcoming_only": true, "limit": 5}},
	}))
	if res.IsError || query.lastUpcoming != 5 || !strings.Contains(res.Content[0].Text, "Essay 1") {
		t.Errorf("list_assessments upcoming unexpected: %+v", res)
	}

	// 6. get_assessment (found and not found)
	res = decodeToolResult(t, callMCPJSONRPC(t, srv, readToken, readSession, map[string]any{
		"jsonrpc": "2.0", "id": 8, "method": "tools/call",
		"params": map[string]any{"name": "get_assessment", "arguments": map[string]any{"assessment_id": "a1"}},
	}))
	if res.IsError || !strings.Contains(res.Content[0].Text, "Lab 1") {
		t.Errorf("get_assessment found unexpected: %+v", res)
	}
	res = decodeToolResult(t, callMCPJSONRPC(t, srv, readToken, readSession, map[string]any{
		"jsonrpc": "2.0", "id": 9, "method": "tools/call",
		"params": map[string]any{"name": "get_assessment", "arguments": map[string]any{"assessment_id": "missing"}},
	}))
	if !res.IsError {
		t.Errorf("get_assessment missing should return isError=true")
	}

	// 7. search_lms
	res = decodeToolResult(t, callMCPJSONRPC(t, srv, readToken, readSession, map[string]any{
		"jsonrpc": "2.0", "id": 10, "method": "tools/call",
		"params": map[string]any{"name": "search_lms", "arguments": map[string]any{"query": "merge sort", "limit": 10}},
	}))
	if res.IsError || query.lastSearchQ != "merge sort" || query.lastSearchL != 10 || !strings.Contains(res.Content[0].Text, "Merge Sort Notes") {
		t.Errorf("search_lms unexpected: %+v", res)
	}

	// 8. get_sync_status (degraded session/password-change guidance + scheduler)
	res = decodeToolResult(t, callMCPJSONRPC(t, srv, readToken, readSession, map[string]any{
		"jsonrpc": "2.0", "id": 11, "method": "tools/call",
		"params": map[string]any{"name": "get_sync_status", "arguments": map[string]any{}},
	}))
	if res.IsError || !strings.Contains(res.Content[0].Text, `"degraded": true`) || !strings.Contains(res.Content[0].Text, "neolms-hub login --headed --fresh") {
		t.Errorf("get_sync_status unexpected: %+v", res)
	}

	// 9. trigger_sync without mcp:sync scope -> 403 Forbidden + JSON-RPC error + WWW-Authenticate
	rec = callMCPJSONRPC(t, srv, readToken, readSession, map[string]any{
		"jsonrpc": "2.0", "id": 12, "method": "tools/call",
		"params": map[string]any{"name": "trigger_sync", "arguments": map[string]any{}},
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("trigger_sync without mcp:sync status = %d, want 403; body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Header().Get("WWW-Authenticate"), `error="insufficient_scope"`) {
		t.Errorf("WWW-Authenticate = %q, want insufficient_scope", rec.Header().Get("WWW-Authenticate"))
	}
	if syncBackend.calls != 0 {
		t.Fatalf("syncBackend should not be called without mcp:sync scope")
	}

	// 10. trigger_sync with mcp:sync scope -> succeeds with model.ScrapeTriggerMCP.
	res = decodeToolResult(t, callMCPJSONRPC(t, srv, syncToken, syncSession, map[string]any{
		"jsonrpc": "2.0", "id": 13, "method": "tools/call",
		"params": map[string]any{"name": "trigger_sync", "arguments": map[string]any{"course_id": "c1"}},
	}))
	if res.IsError || syncBackend.calls != 1 || syncBackend.lastTrigger != model.ScrapeTriggerMCP || syncBackend.lastOpts.CourseID != "c1" {
		t.Fatalf("trigger_sync unexpected: res=%+v calls=%d trigger=%q opts=%+v", res, syncBackend.calls, syncBackend.lastTrigger, syncBackend.lastOpts)
	}

	// 11. trigger_sync handles service.ErrSyncInProgress cleanly.
	syncBackend.err = service.ErrSyncInProgress
	res = decodeToolResult(t, callMCPJSONRPC(t, srv, syncToken, syncSession, map[string]any{
		"jsonrpc": "2.0", "id": 14, "method": "tools/call",
		"params": map[string]any{"name": "trigger_sync", "arguments": map[string]any{}},
	}))
	if !res.IsError || !strings.Contains(res.Content[0].Text, "already in progress") {
		t.Errorf("trigger_sync ErrSyncInProgress unexpected: %+v", res)
	}
}

func TestMCPReadScopeEnforcedAndSessionBoundToClient(t *testing.T) {
	srv, _ := newTestServer(t, nil)

	// Token with only mcp:sync (no mcp:read) must be rejected on read tools.
	syncOnlyToken, err := srv.OAuth().SignAccessToken("client-sync-only", ScopeSync)
	if err != nil {
		t.Fatalf("SignAccessToken(syncOnly): %v", err)
	}
	syncOnlySession := initMCPSession(t, srv, syncOnlyToken)
	rec := callMCPJSONRPC(t, srv, syncOnlyToken, syncOnlySession, map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": "list_courses", "arguments": map[string]any{}},
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("list_courses with sync-only token status = %d, want 403; body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Header().Get("WWW-Authenticate"), `scope="mcp:read"`) {
		t.Errorf("WWW-Authenticate = %q, want scope=\"mcp:read\"", rec.Header().Get("WWW-Authenticate"))
	}

	// Session created by client-a cannot be used or deleted by client-b.
	tokenA, err := srv.OAuth().SignAccessToken("client-a", ScopeRead)
	if err != nil {
		t.Fatalf("SignAccessToken(client-a): %v", err)
	}
	tokenB, err := srv.OAuth().SignAccessToken("client-b", ScopeRead)
	if err != nil {
		t.Fatalf("SignAccessToken(client-b): %v", err)
	}

	initRec := callMCPJSONRPC(t, srv, tokenA, "", map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "initialize",
		"params": map[string]any{"protocolVersion": mcpProtocolVersion},
	})
	if initRec.Code != http.StatusOK {
		t.Fatalf("initialize status = %d, want 200", initRec.Code)
	}
	sessID := initRec.Header().Get(mcpSessionHeader)
	if sessID == "" {
		t.Fatalf("missing %s header", mcpSessionHeader)
	}

	// client-b trying to use client-a's session -> 404.
	hijackPost := callMCPJSONRPC(t, srv, tokenB, sessID, map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "ping",
	})
	if hijackPost.Code != http.StatusNotFound {
		t.Fatalf("cross-client POST with session status = %d, want 404", hijackPost.Code)
	}

	// client-b trying to DELETE client-a's session -> 404.
	delReq := httptest.NewRequest(http.MethodDelete, "/mcp", nil)
	delReq.Header.Set("Authorization", "Bearer "+tokenB)
	delReq.Header.Set(mcpSessionHeader, sessID)
	hijackDel := httptest.NewRecorder()
	srv.ServeHTTP(hijackDel, delReq)
	if hijackDel.Code != http.StatusNotFound {
		t.Fatalf("cross-client DELETE session status = %d, want 404", hijackDel.Code)
	}

	// client-a can still use and then delete its own session.
	ownPing := callMCPJSONRPC(t, srv, tokenA, sessID, map[string]any{
		"jsonrpc": "2.0", "id": 4, "method": "ping",
	})
	if ownPing.Code != http.StatusOK {
		t.Fatalf("owner POST with session status = %d, want 200", ownPing.Code)
	}
	ownDelReq := httptest.NewRequest(http.MethodDelete, "/mcp", nil)
	ownDelReq.Header.Set("Authorization", "Bearer "+tokenA)
	ownDelReq.Header.Set(mcpSessionHeader, sessID)
	ownDel := httptest.NewRecorder()
	srv.ServeHTTP(ownDel, ownDelReq)
	if ownDel.Code != http.StatusNoContent {
		t.Fatalf("owner DELETE session status = %d, want 204", ownDel.Code)
	}
}

func TestMCPStrictSessionIDRequiredAndExpiry(t *testing.T) {
	srv, now := newTestServer(t, nil)
	token, err := srv.OAuth().SignAccessToken("client-strict", ScopeRead)
	if err != nil {
		t.Fatalf("SignAccessToken: %v", err)
	}

	// Non-initialize requests without Mcp-Session-Id must be rejected with 400.
	for _, payload := range []map[string]any{
		{"jsonrpc": "2.0", "id": 1, "method": "ping"},
		{"jsonrpc": "2.0", "id": 2, "method": "tools/list"},
		{"jsonrpc": "2.0", "id": 3, "method": "tools/call", "params": map[string]any{"name": "list_courses", "arguments": map[string]any{}}},
		{"jsonrpc": "2.0", "method": "notifications/initialized"},
	} {
		rec := callMCPJSONRPC(t, srv, token, "", payload)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("POST /mcp (%v) without Mcp-Session-Id = %d, want 400 (body=%s)", payload["method"], rec.Code, rec.Body.String())
		}
	}

	// Unknown session ID returns 404.
	unknownRec := callMCPJSONRPC(t, srv, token, "mcp_sess_nonexistent", map[string]any{
		"jsonrpc": "2.0", "id": 4, "method": "ping",
	})
	if unknownRec.Code != http.StatusNotFound {
		t.Fatalf("unknown Mcp-Session-Id status = %d, want 404", unknownRec.Code)
	}

	// Valid session expires after mcpSessionTTL -> 404.
	sessID := initMCPSession(t, srv, token)
	*now = now.Add(mcpSessionTTL + time.Minute)
	// Re-mint a fresh access token at the advanced clock so we test session expiry specifically.
	freshToken, err := srv.OAuth().SignAccessToken("client-strict", ScopeRead)
	if err != nil {
		t.Fatalf("SignAccessToken(fresh): %v", err)
	}
	expiredRec := callMCPJSONRPC(t, srv, freshToken, sessID, map[string]any{
		"jsonrpc": "2.0", "id": 5, "method": "ping",
	})
	if expiredRec.Code != http.StatusNotFound {
		t.Fatalf("expired Mcp-Session-Id status = %d, want 404", expiredRec.Code)
	}
}

func TestMCPRestartBehaviorAndTokenExpiry(t *testing.T) {
	srv1, now := newTestServer(t, nil)

	// Mint an access token and establish a session on srv1.
	token, err := srv1.OAuth().SignAccessToken("client-restart", ScopeRead)
	if err != nil {
		t.Fatalf("SignAccessToken: %v", err)
	}
	sessID := initMCPSession(t, srv1, token)

	// Simulate server restart with the SAME signing secret and clock.
	srv2, err := NewServer(Config{
		OAuth: OAuthConfig{
			BaseURL:        "https://mcp.example.com",
			SigningSecret:  "super-secret-signing-key-32bytes!",
			ApprovalSecret: "owner-approval-secret",
			MaxClients:     5,
		},
		RateLimitRPM:   1000,
		RateLimitBurst: 1000,
		Query:          &stubQueryBackend{},
		Now:            func() time.Time { return *now },
	})
	if err != nil {
		t.Fatalf("NewServer(restarted): %v", err)
	}

	// 1. Old in-memory session is gone after restart -> 404.
	oldSessRec := callMCPJSONRPC(t, srv2, token, sessID, map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "ping",
	})
	if oldSessRec.Code != http.StatusNotFound {
		t.Fatalf("old session after restart status = %d, want 404", oldSessRec.Code)
	}

	// 2. Stateless HMAC JWT with same signing secret can re-initialize a fresh session.
	newSessID := initMCPSession(t, srv2, token)
	pingRec := callMCPJSONRPC(t, srv2, token, newSessID, map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "ping",
	})
	if pingRec.Code != http.StatusOK {
		t.Fatalf("ping with new session after restart status = %d, want 200", pingRec.Code)
	}

	// 3. Advancing clock past AccessTokenTTL expires the JWT -> 401 + WWW-Authenticate.
	*now = now.Add(time.Hour + time.Second)
	expRec := callMCPJSONRPC(t, srv2, token, newSessID, map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "ping",
	})
	if expRec.Code != http.StatusUnauthorized {
		t.Fatalf("expired access token status = %d, want 401", expRec.Code)
	}
	if expRec.Header().Get("WWW-Authenticate") == "" {
		t.Errorf("expired token 401 missing WWW-Authenticate header")
	}

	// 4. Restarting with a rotated signing secret immediately invalidates prior JWTs -> 401.
	*now = now.Add(-time.Hour) // back within original TTL
	srv3, err := NewServer(Config{
		OAuth: OAuthConfig{
			BaseURL:        "https://mcp.example.com",
			SigningSecret:  "rotated-signing-secret-key-32bytes!",
			ApprovalSecret: "owner-approval-secret",
		},
		RateLimitRPM:   1000,
		RateLimitBurst: 1000,
		Query:          &stubQueryBackend{},
		Now:            func() time.Time { return *now },
	})
	if err != nil {
		t.Fatalf("NewServer(rotated): %v", err)
	}
	rotRec := callMCPJSONRPC(t, srv3, token, "", map[string]any{
		"jsonrpc": "2.0", "id": 4, "method": "initialize",
	})
	if rotRec.Code != http.StatusUnauthorized {
		t.Fatalf("token signed with old secret after rotation status = %d, want 401", rotRec.Code)
	}
}
