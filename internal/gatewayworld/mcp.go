// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gatewayworld

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// ProtocolVersion is the only supported MCP version.
const ProtocolVersion = "2025-06-18"

type session struct {
	subject, connection string
	ready               bool
}

type message map[string]any

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

func (req rpcRequest) valid() bool {
	if req.JSONRPC != "2.0" || req.Method == "" {
		return false
	}
	if req.Method == "notifications/initialized" {
		return req.ID == nil
	}
	// A request needs a string or integer ID. Keep the original JSON for
	// the response, including integers too large for a float64.
	if len(req.ID) == 0 || string(req.ID) == "null" {
		return false
	}
	var number int64
	return req.ID[0] == '"' || json.Unmarshal(req.ID, &number) == nil
}

const (
	sessionHeader = "MCP-Session-Id"
	versionHeader = "MCP-Protocol-Version"
)

func (w *World) mcp(rw http.ResponseWriter, r *http.Request) {
	connection, ok := strings.CutPrefix(r.URL.EscapedPath(), "/connections/")
	if !ok || (connection != C && connection != A) || r.URL.RawQuery != "" {
		rw.WriteHeader(http.StatusNotFound)
		return
	}
	if r.Method != http.MethodPost && r.Method != http.MethodDelete {
		rw.Header().Set("Allow", "POST, DELETE")
		rw.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if r.Header.Get("Origin") != "" {
		rw.WriteHeader(http.StatusForbidden)
		return
	}
	subject, v := w.authenticate(r)
	if subject == "" {
		rw.WriteHeader(http.StatusUnauthorized)
		return
	}
	if connection == A && !evaluate(subject, connection, A) {
		rw.WriteHeader(http.StatusForbidden)
		return
	}
	var req rpcRequest
	if r.Method == http.MethodPost {
		data, err := io.ReadAll(http.MaxBytesReader(rw, r.Body, 64<<10))
		if err != nil || json.Unmarshal(data, &req) != nil || !req.valid() {
			rw.WriteHeader(http.StatusBadRequest)
			return
		}
	}
	if status := w.checkSession(r, rw.Header(), req, subject, connection, v.DeleteStatus); status != 0 {
		rw.WriteHeader(status)
		return
	}
	switch req.Method {
	case "initialize":
		reply(rw, req.ID, message{
			"protocolVersion": ProtocolVersion,
			"serverInfo":      message{"name": "synthetic", "version": "1"},
			"capabilities":    message{"tools": message{"listChanged": true}},
		}, Variant{})
	case "tools/list":
		var params struct {
			Cursor string `json:"cursor"`
		}
		if (len(req.Params) > 0 && json.Unmarshal(req.Params, &params) != nil) ||
			(params.Cursor != "" && params.Cursor != "next") {
			rpcError(rw, req.ID, -32602, "Invalid params")
			return
		}
		if !v.interrupt(rw, r) {
			reply(rw, req.ID, v.list(params.Cursor), v)
		}
	case "tools/call":
		w.call(rw, r, req, subject, connection, v)
	default:
		rpcError(rw, req.ID, -32601, "Method not found")
	}
}

// checkSession serializes session transitions and counts accepted method
// attempts, including those which later fail. Zero asks mcp to send a result.
func (w *World) checkSession(r *http.Request, h http.Header, req rpcRequest, subject, connection string, deleteStatus int) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	id := r.Header.Get(sessionHeader)
	version := r.Header.Get(versionHeader)
	if len(r.Header.Values(sessionHeader)) > 1 || len(r.Header.Values(versionHeader)) > 1 ||
		(version != "" && version != ProtocolVersion) {
		return http.StatusBadRequest
	}
	if req.Method == "initialize" {
		var params struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		if id != "" || json.Unmarshal(req.Params, &params) != nil || params.ProtocolVersion != ProtocolVersion {
			return http.StatusBadRequest
		}
		id = rand.Text()
		w.sessions[id] = session{subject: subject, connection: connection}
		h.Set(sessionHeader, id)
		return 0
	}
	if id == "" || version == "" {
		return http.StatusBadRequest
	}
	s, ok := w.sessions[id]
	if !ok || s.subject != subject || s.connection != connection {
		return http.StatusNotFound
	}
	if r.Method == http.MethodDelete {
		w.counts.SessionDeletes++
		if deleteStatus == http.StatusMethodNotAllowed {
			return deleteStatus
		}
		delete(w.sessions, id)
		if deleteStatus == http.StatusOK {
			return deleteStatus
		}
		return http.StatusNoContent
	}
	if req.Method == "notifications/initialized" {
		s.ready = true
		w.sessions[id] = s
		return http.StatusAccepted
	}
	if !s.ready {
		return http.StatusBadRequest
	}
	switch req.Method {
	case "tools/list":
		w.counts.DiscoveryCalls++
	case "tools/call":
		w.counts.ToolCalls++
	}
	return 0
}

func (v Variant) list(cursor string) message {
	if cursor == "" {
		return message{"tools": []message{{
			"name": "ping", "description": "Check the connection.",
			"inputSchema": message{"type": "object", "properties": message{}, "additionalProperties": false},
		}}, "nextCursor": "next"}
	}
	projects := []string{A, B}
	if v.Drift == Enum {
		projects = []string{A}
	}
	schema := message{
		"type": "object",
		"properties": message{
			"project_id": message{"type": "string", "enum": projects},
			"id":         message{"type": "string"},
		},
		"required":             []string{"project_id", "id"},
		"additionalProperties": false,
	}
	tool := message{"name": "get_object", "title": "Object", "description": "Read one object.", "inputSchema": schema}
	switch v.Drift {
	case Schema:
		schema["additionalProperties"] = true
	case Title:
		tool["title"] = "Project object"
	case Description:
		tool["description"] = "Read one project object."
	}
	result := message{"tools": []message{tool}}
	if v.LoopCursor {
		result["nextCursor"] = cursor
	}
	return result
}

func (w *World) call(rw http.ResponseWriter, r *http.Request, req rpcRequest, subject, connection string, v Variant) {
	var p struct {
		Name      string            `json:"name"`
		Arguments map[string]string `json:"arguments"`
	}
	if json.Unmarshal(req.Params, &p) != nil {
		rpcError(rw, req.ID, -32602, "Invalid params")
		return
	}
	if p.Name == "ping" && len(p.Arguments) == 0 {
		if !v.interrupt(rw, r) {
			reply(rw, req.ID, message{"content": []message{{"type": "text", "text": "pong"}}}, v)
		}
		return
	}
	project := p.Arguments["project_id"]
	if p.Name != "get_object" || len(p.Arguments) != 2 || (project != A && project != B) || p.Arguments["id"] != X {
		rpcError(rw, req.ID, -32602, "Invalid params")
		return
	}
	card, ok := w.fetch(rw, r, subject, connection, project, v)
	if !ok {
		return
	}
	body, _ := json.Marshal(card)
	if reply(rw, req.ID, message{
		"structuredContent": card,
		"content":           []message{{"type": "text", "text": string(body)}},
	}, v) {
		w.delivered()
	}
}

func rpcError(rw http.ResponseWriter, id json.RawMessage, code int, reason string) {
	rw.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(rw).Encode(message{"jsonrpc": "2.0", "id": id, "error": message{"code": code, "message": reason}})
}

func reply(rw http.ResponseWriter, id json.RawMessage, result message, v Variant) bool {
	response := message{"jsonrpc": "2.0", "id": id, "result": result}
	if !v.SSE {
		rw.Header().Set("Content-Type", "application/json")
		return json.NewEncoder(rw).Encode(response) == nil
	}
	rw.Header().Set("Content-Type", "text/event-stream")
	if v.ListChanged {
		if _, err := io.WriteString(rw, "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/tools/list_changed\"}\n\n"); err != nil {
			return false
		}
		if http.NewResponseController(rw).Flush() != nil {
			return false
		}
	}
	data, _ := json.Marshal(response)
	_, err := fmt.Fprintf(rw, "data: %s\n\n", data)
	return err == nil
}
