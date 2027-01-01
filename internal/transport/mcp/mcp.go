package mcp

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	mcpProtocolVersion = "2025-03-26"
	mcpSessionHeader   = "Mcp-Session-Id"
	maxMCPBodyBytes    = 1 << 20 // 1 MiB
	maxMCPSessions     = 1000
	mcpSessionTTL      = 24 * time.Hour

	jsonRPCParseError     = -32700
	jsonRPCInvalidRequest = -32600
	jsonRPCMethodNotFound = -32601
	jsonRPCInvalidParams  = -32602
	jsonRPCInternalError  = -32603
	jsonRPCForbidden      = -32003
)

type jsonRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type jsonRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type jsonRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *jsonRPCError   `json:"error,omitempty"`
}

type mcpSession struct {
	ID         string
	ClientID   string
	CreatedAt  time.Time
	LastSeenAt time.Time
}

// HandleMCPPost processes JSON-RPC 2.0 requests and notifications over Streamable HTTP.
func (s *Server) HandleMCPPost(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxMCPBodyBytes+1))
	if err != nil {
		writeJSONRPCError(w, http.StatusBadRequest, nil, jsonRPCParseError, "failed to read request body", nil)
		return
	}
	if len(body) > maxMCPBodyBytes {
		writeJSONRPCError(w, http.StatusRequestEntityTooLarge, nil, jsonRPCInvalidRequest, "request body too large", nil)
		return
	}

	var req jsonRPCRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeJSONRPCError(w, http.StatusBadRequest, nil, jsonRPCParseError, "invalid JSON-RPC payload", nil)
		return
	}
	if req.JSONRPC != "2.0" || strings.TrimSpace(req.Method) == "" {
		writeJSONRPCError(w, http.StatusBadRequest, req.ID, jsonRPCInvalidRequest, "jsonrpc must be \"2.0\" and method is required", nil)
		return
	}

	clientID := ""
	if claims, ok := ClaimsFromContext(r.Context()); ok {
		clientID = claims.ClientID
	}

	sessionID := strings.TrimSpace(r.Header.Get(mcpSessionHeader))
	if req.Method != "initialize" {
		if sessionID == "" {
			writeJSONRPCError(w, http.StatusBadRequest, req.ID, jsonRPCInvalidRequest, "missing required Mcp-Session-Id header; call initialize first", nil)
			return
		}
		if !s.touchSession(sessionID, clientID) {
			writeJSONRPCError(w, http.StatusNotFound, req.ID, jsonRPCInvalidRequest, "unknown or terminated MCP session", nil)
			return
		}
		w.Header().Set(mcpSessionHeader, sessionID)
	}

	// Notifications have no "id" field.
	if len(req.ID) == 0 || string(req.ID) == "null" {
		switch req.Method {
		case "notifications/initialized", "notifications/cancelled":
			w.WriteHeader(http.StatusAccepted)
			return
		default:
			w.WriteHeader(http.StatusAccepted)
			return
		}
	}

	switch req.Method {
	case "initialize":
		s.handleInitialize(w, r, req)
	case "ping":
		writeJSONRPCResult(w, http.StatusOK, req.ID, map[string]any{})
	case "tools/list":
		writeJSONRPCResult(w, http.StatusOK, req.ID, map[string]any{
			"tools": toolDefinitions(),
		})
	case "tools/call":
		s.handleToolsCall(w, r, req)
	default:
		writeJSONRPCError(w, http.StatusOK, req.ID, jsonRPCMethodNotFound, fmt.Sprintf("method %q not found", req.Method), nil)
	}
}

// HandleMCPGet handles GET /mcp per Streamable HTTP spec. This server does not
// maintain unsolicited server-initiated SSE streams, so it returns 405.
func (s *Server) HandleMCPGet(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Allow", "POST, DELETE")
	http.Error(w, "GET SSE stream not supported; use POST /mcp for JSON-RPC requests", http.StatusMethodNotAllowed)
}

// HandleMCPDelete terminates an active MCP session identified by Mcp-Session-Id.
func (s *Server) HandleMCPDelete(w http.ResponseWriter, r *http.Request) {
	sessionID := strings.TrimSpace(r.Header.Get(mcpSessionHeader))
	if sessionID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "missing Mcp-Session-Id header",
		})
		return
	}
	clientID := ""
	if claims, ok := ClaimsFromContext(r.Context()); ok {
		clientID = claims.ClientID
	}
	if !s.deleteSession(sessionID, clientID) {
		writeJSON(w, http.StatusNotFound, map[string]string{
			"error": "session not found",
		})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleInitialize(w http.ResponseWriter, r *http.Request, req jsonRPCRequest) {
	var params struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if len(req.Params) > 0 && string(req.Params) != "null" {
		if err := json.Unmarshal(req.Params, &params); err != nil {
			writeJSONRPCError(w, http.StatusBadRequest, req.ID, jsonRPCInvalidParams, "invalid initialize params", nil)
			return
		}
	}

	clientID := ""
	if claims, ok := ClaimsFromContext(r.Context()); ok {
		clientID = claims.ClientID
	}

	sessionID, err := s.createSession(clientID)
	if err != nil {
		writeJSONRPCError(w, http.StatusInternalServerError, req.ID, jsonRPCInternalError, "failed to create MCP session", nil)
		return
	}

	w.Header().Set(mcpSessionHeader, sessionID)
	writeJSONRPCResult(w, http.StatusOK, req.ID, map[string]any{
		"protocolVersion": mcpProtocolVersion,
		"capabilities": map[string]any{
			"tools": map[string]any{
				"listChanged": false,
			},
		},
		"serverInfo": map[string]any{
			"name":    s.serverName,
			"version": s.serverVersion,
		},
	})
}

func (s *Server) handleToolsCall(w http.ResponseWriter, r *http.Request, req jsonRPCRequest) {
	var params struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(req.Params, &params); err != nil || strings.TrimSpace(params.Name) == "" {
		writeJSONRPCError(w, http.StatusOK, req.ID, jsonRPCInvalidParams, "tools/call requires a non-empty tool name", nil)
		return
	}

	res, err := s.callTool(r.Context(), params.Name, params.Arguments)
	if err != nil {
		var scopeErr *insufficientScopeError
		if errors.As(err, &scopeErr) {
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(
				`Bearer error="insufficient_scope", scope="%s", resource_metadata="%s"`,
				scopeErr.RequiredScope, s.oauth.ResourceMetadataURL(),
			))
			writeJSONRPCError(w, http.StatusForbidden, req.ID, jsonRPCForbidden, scopeErr.Message, map[string]string{
				"required_scope": scopeErr.RequiredScope,
			})
			return
		}
		writeJSONRPCError(w, http.StatusOK, req.ID, jsonRPCInvalidParams, err.Error(), nil)
		return
	}

	writeJSONRPCResult(w, http.StatusOK, req.ID, res)
}

func (s *Server) createSession(clientID string) (string, error) {
	id, err := randomPrefixedToken("mcp_sess_", 16)
	if err != nil {
		return "", err
	}
	now := s.now()
	s.sessMu.Lock()
	defer s.sessMu.Unlock()

	// Prune expired sessions and cap total sessions.
	for k, sess := range s.sessions {
		if now.Sub(sess.LastSeenAt) >= mcpSessionTTL {
			delete(s.sessions, k)
		}
	}
	if len(s.sessions) >= maxMCPSessions {
		var oldestKey string
		var oldestTime time.Time
		first := true
		for k, sess := range s.sessions {
			if first || sess.LastSeenAt.Before(oldestTime) {
				oldestKey = k
				oldestTime = sess.LastSeenAt
				first = false
			}
		}
		if !first {
			delete(s.sessions, oldestKey)
		}
	}

	s.sessions[id] = &mcpSession{
		ID:         id,
		ClientID:   clientID,
		CreatedAt:  now,
		LastSeenAt: now,
	}
	return id, nil
}

func (s *Server) touchSession(id, clientID string) bool {
	now := s.now()
	s.sessMu.Lock()
	defer s.sessMu.Unlock()

	sess, ok := s.sessions[id]
	if !ok {
		return false
	}
	if sess.ClientID != clientID {
		return false
	}
	if now.Sub(sess.LastSeenAt) >= mcpSessionTTL {
		delete(s.sessions, id)
		return false
	}
	sess.LastSeenAt = now
	return true
}

func (s *Server) deleteSession(id, clientID string) bool {
	s.sessMu.Lock()
	defer s.sessMu.Unlock()

	sess, ok := s.sessions[id]
	if !ok || sess.ClientID != clientID {
		return false
	}
	delete(s.sessions, id)
	return true
}

func writeJSONRPCResult(w http.ResponseWriter, status int, id json.RawMessage, result any) {
	writeJSON(w, status, jsonRPCResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result:  result,
	})
}

func writeJSONRPCError(w http.ResponseWriter, status int, id json.RawMessage, code int, message string, data any) {
	writeJSON(w, status, jsonRPCResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error: &jsonRPCError{
			Code:    code,
			Message: message,
			Data:    data,
		},
	})
}
