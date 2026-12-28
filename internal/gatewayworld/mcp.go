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
	if !ok || (connection != C && connection != A) || r.URL.RawQuery != "" || r.URL.ForceQuery {
		rw.WriteHeader(http.StatusNotFound)
		return
	}
	if r.Method != http.MethodPost && r.Method != http.MethodDelete {
		if r.Method == http.MethodPut || r.Method == http.MethodPatch {
			w.mutationAttempt()
		}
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
		if v.StrictMCPHeaders {
			if status := checkMCPHeaders(r.Header); status != 0 {
				w.mu.Lock()
				w.counts.HeaderViolations++
				w.mu.Unlock()
				rw.WriteHeader(status)
				return
			}
		}
		data, err := io.ReadAll(http.MaxBytesReader(rw, r.Body, (64<<10)+1024))
		if err != nil || json.Unmarshal(data, &req) != nil || !req.valid() {
			rw.WriteHeader(http.StatusBadRequest)
			return
		}
	}
	if status := w.checkSession(r, req, subject, connection, v.DeleteStatus); status != 0 {
		rw.WriteHeader(status)
		return
	}
	if req.Method == "initialize" {
		w.initialize(rw, r, req.ID, subject, connection, v)
		return
	}
	v = v.afterInitialize()
	switch req.Method {
	case "tools/list":
		var params struct {
			Cursor string `json:"cursor"`
		}
		if (len(req.Params) > 0 && json.Unmarshal(req.Params, &params) != nil) ||
			(params.Cursor != "" && params.Cursor != "next" && !(v.Ledger && v.ExtraLedgerPage && params.Cursor == "last")) {
			rpcError(rw, req.ID, -32602, "Invalid params")
			return
		}
		if !w.interrupt(rw, r, req.ID, v) {
			reply(rw, req.ID, v.list(params.Cursor), v)
		}
	case "tools/call":
		w.call(rw, r, req, subject, connection, v)
	default:
		rpcError(rw, req.ID, -32601, "Method not found")
	}
}

func (w *World) initialize(rw http.ResponseWriter, r *http.Request, id json.RawMessage, subject, connection string, v Variant) {
	version := ProtocolVersion
	if !v.InitializeFault {
		v = Variant{}
	} else if w.interrupt(rw, r, id, v) {
		return
	} else if !v.SSE {
		version = "2024-11-05"
	}
	if version == ProtocolVersion {
		sessionID := rand.Text()
		w.mu.Lock()
		w.sessions[sessionID] = session{subject: subject, connection: connection}
		w.mu.Unlock()
		rw.Header().Set(sessionHeader, sessionID)
	}
	reply(rw, id, message{
		"protocolVersion": version,
		"serverInfo":      message{"name": "synthetic", "version": "1"},
		"capabilities":    message{"tools": message{"listChanged": true}},
	}, v)
}

// checkSession serializes session transitions and counts accepted method
// attempts, including those which later fail. Zero asks mcp to send a result.
func (w *World) checkSession(r *http.Request, req rpcRequest, subject, connection string, deleteStatus int) int {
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
			"inputSchema":  message{"type": "object", "properties": message{}, "additionalProperties": false},
			"outputSchema": outputSchema("reply"),
		}}, "nextCursor": "next"}
	}
	if v.Ledger {
		if v.ExtraLedgerPage && cursor == "next" {
			return message{"tools": []message{}, "nextCursor": "last"}
		}
		return ledgerList(v)
	}
	projects := []string{A, B}
	if v.Drift == Enum {
		projects = []string{A}
	}
	schema := message{
		"type": "object",
		"properties": message{
			"project_id": message{"type": "string", "enum": projects},
			"id":         message{"type": "string", "minLength": 1},
		},
		"required":             []string{"project_id", "id"},
		"additionalProperties": false,
	}
	tool := message{
		"name": "get_object", "title": "Object", "description": "Read one object.",
		"inputSchema":  schema,
		"outputSchema": outputSchema("project_id", "id", "name", "status"),
	}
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

func outputSchema(fields ...string) message {
	properties := message{}
	for _, field := range fields {
		properties[field] = message{"type": "string"}
	}
	return message{"type": "object", "properties": properties, "required": fields, "additionalProperties": false}
}

func (w *World) call(rw http.ResponseWriter, r *http.Request, req rpcRequest, subject, connection string, v Variant) {
	var p struct {
		Name      string            `json:"name"`
		Arguments json.RawMessage   `json:"arguments"`
		Meta      map[string]string `json:"_meta"`
	}
	if json.Unmarshal(req.Params, &p) != nil || p.Name == "" {
		rpcError(rw, req.ID, -32602, "Invalid params")
		return
	}
	if v.Ledger {
		w.ledgerCall(rw, r, req.ID, subject, connection, p.Name, p.Arguments, p.Meta["cloud.ru/attemptId"], v)
		return
	}
	// The two advertised tools are the entire read-only allowlist.
	if p.Name != "get_object" && p.Name != "ping" {
		w.mutationAttempt()
		rpcError(rw, req.ID, -32602, "Invalid params")
		return
	}
	var args map[string]string
	if len(p.Arguments) > 0 && json.Unmarshal(p.Arguments, &args) != nil {
		rpcError(rw, req.ID, -32602, "Invalid params")
		return
	}
	if p.Name == "ping" {
		if len(args) != 0 {
			rpcError(rw, req.ID, -32602, "Invalid params")
		} else if !w.interrupt(rw, r, req.ID, v) {
			reply(rw, req.ID, toolResult(json.RawMessage(`{"reply":"pong"}`)), v)
		}
		return
	}
	project := args["project_id"]
	if len(args) != 2 || (project != A && project != B) || args["id"] == "" {
		rpcError(rw, req.ID, -32602, "Invalid params")
		return
	}
	card, status := w.fetch(rw, r, subject, connection, project, args["id"], req.ID, v)
	switch status {
	case 0:
		return
	case http.StatusNotFound, http.StatusForbidden:
		const hidden = "not_found_or_hidden"
		reply(rw, req.ID, message{
			"isError": true,
			"_meta":   message{"cloud.ru/objectStatus": hidden},
			"content": []message{},
		}, v)
	case http.StatusOK:
		out := toolResult(v.cardJSON(card))
		if v.Mutant == StructuredTextDesync {
			card.ID = "Y"
			text, _ := json.Marshal(card)
			out["content"] = []message{{"type": "text", "text": string(text)}}
		}
		if reply(rw, req.ID, out, v) {
			w.delivered()
		}
	default:
		rw.WriteHeader(status)
	}
}

func toolResult(data json.RawMessage) message {
	return message{
		"structuredContent": data,
		"content":           []message{{"type": "text", "text": string(data)}},
	}
}

func rpcError(rw http.ResponseWriter, id json.RawMessage, code int, reason string) {
	writeRPC(rw, message{"jsonrpc": "2.0", "id": id, "error": message{"code": code, "message": reason}}, Variant{})
}

func reply(rw http.ResponseWriter, id json.RawMessage, result message, v Variant) bool {
	return writeRPC(rw, message{"jsonrpc": "2.0", "id": id, "result": result}, v)
}

func writeRPC(rw http.ResponseWriter, response message, v Variant) bool {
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
