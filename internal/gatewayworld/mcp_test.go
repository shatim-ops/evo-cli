// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gatewayworld

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

const (
	version  = "2025-06-18"
	initBody = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"example","version":"1"}}}`
	ready    = `{"jsonrpc":"2.0","method":"notifications/initialized"}`
	list     = `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`
)

type client struct {
	http                    *http.Client
	url, token, id, version string
}

func (c client) headers() http.Header {
	h := make(http.Header)
	if c.id != "" {
		h.Set("MCP-Session-Id", c.id)
	}
	if c.version != "" {
		h.Set("MCP-Protocol-Version", c.version)
	}
	return h
}

func (c client) post(t *testing.T, body string, status int) response {
	t.Helper()
	return request(t, c.http, "POST", c.url, c.token, body, c.headers(), status)
}

func (c client) call(t *testing.T, project string, status int) response {
	t.Helper()
	return c.post(t, objectCall(project, X), status)
}

func objectCall(project, id string) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":"read","method":"tools/call","params":{"name":"get_object","arguments":{"project_id":%q,"id":%q}}}`, project, id)
}

func result(t *testing.T, data []byte, id string) json.RawMessage {
	t.Helper()
	var reply struct {
		JSONRPC           string
		ID, Result, Error json.RawMessage
	}
	if json.Unmarshal(data, &reply) != nil || reply.JSONRPC != "2.0" || string(reply.ID) != id || reply.Result == nil || reply.Error != nil {
		t.Fatalf("unexpected RPC response: %s", data)
	}
	return reply.Result
}

func initialize(t *testing.T, w *World, subject, connection string) client {
	t.Helper()
	c := client{http: w.HTTPClient(), url: w.MCPURL(connection), token: w.Token(subject)}
	res := c.post(t, initBody, 200)
	c.id = res.header.Get("MCP-Session-Id")
	var init struct {
		ProtocolVersion string
		Capabilities    struct{ Tools struct{ ListChanged bool } }
	}
	if c.id == "" || json.Unmarshal(result(t, res.body, "1"), &init) != nil || init.ProtocolVersion != version || !init.Capabilities.Tools.ListChanged {
		t.Fatal("invalid initialization")
	}
	c.version = init.ProtocolVersion
	return c
}

func start(t *testing.T, w *World, subject, connection string) client {
	t.Helper()
	c := initialize(t, w, subject, connection)
	c.post(t, ready, 202)
	return c
}

func checkResult(t *testing.T, data []byte, want card) {
	t.Helper()
	structured, text := toolContent(t, data)
	checkCard(t, structured, want)
	checkCard(t, []byte(text), want)
}

func TestMCPProjects(t *testing.T) {
	w := New(t)
	a := start(t, w, S1, C)
	b := start(t, w, S2, C)
	single := start(t, w, S1, A)
	for _, c := range []client{a, single} {
		res := c.call(t, A, 200)
		if res.header.Get("Content-Type") != "application/json" {
			t.Fatal("expected JSON")
		}
		checkResult(t, res.body, card{A, "X", "alpha", "ready"})
		checkHidden(t, c.call(t, B, 200).body)
	}
	checkResult(t, b.call(t, B, 200).body, card{B, "X", "beta", "paused"})
	checkHidden(t, b.call(t, A, 200).body)
	w.Revoke(S1)
	a.call(t, A, 401)
	single.post(t, list, 401)
	checkCounts(t, w, Snapshot{AuthChecks: 14, ToolCalls: 6, OwnershipChecks: 3, ContentReads: 3, Deliveries: 3})
}

func TestMCPSession(t *testing.T) {
	w := New(t)
	c := client{http: w.HTTPClient(), url: w.MCPURL(C)}
	c.post(t, initBody, 401)
	c.token = w.Token(S1)
	c.post(t, strings.Replace(initBody, version, "wrong", 1), 400)
	c = initialize(t, w, S1, C)
	c.post(t, list, 400)
	c.post(t, ready, 202)
	for _, bad := range []string{"", "wrong"} {
		invalid := c
		invalid.version = bad
		invalid.post(t, list, 400)
		request(t, c.http, "DELETE", invalid.url, invalid.token, "", invalid.headers(), 400)
	}
	invalid := c
	invalid.id = ""
	invalid.post(t, list, 400)
	invalid.id = "unknown"
	invalid.post(t, list, 404)
	invalid = c
	invalid.token = w.Token(S2)
	invalid.post(t, list, 404)
	invalid.url = w.MCPURL(A)
	invalid.id = ""
	invalid.post(t, initBody, 403)
	invalid = c
	invalid.url = w.MCPURL(A)
	invalid.post(t, list, 404)
	c.post(t, list, 200)
	checkCounts(t, w, Snapshot{AuthChecks: 15, DiscoveryCalls: 1})
}

func TestMCPDelete(t *testing.T) {
	for _, status := range []int{200, 204, 405} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			w := New(t)
			c := start(t, w, S1, C)
			other := start(t, w, S1, C)
			w.Configure(Variant{DeleteStatus: status})
			request(t, c.http, "DELETE", c.url, c.token, "", c.headers(), status)
			want := Snapshot{AuthChecks: 7, SessionDeletes: 1, DiscoveryCalls: 1}
			if status == 405 {
				c.post(t, list, 200)
				want.DiscoveryCalls++
			} else {
				c.post(t, list, 404)
			}
			other.post(t, list, 200)
			checkCounts(t, w, want)
		})
	}
}

func TestMCPStream(t *testing.T) {
	w := New(t)
	c := start(t, w, S2, C)
	for _, changed := range []bool{false, true} {
		w.Configure(Variant{SSE: true, ListChanged: changed})
		res := c.call(t, B, 200)
		if res.header.Get("Content-Type") != "text/event-stream" {
			t.Fatal("expected SSE")
		}
		events := strings.Split(string(res.body), "\n\n")
		if changed {
			if events[0] != `data: {"jsonrpc":"2.0","method":"notifications/tools/list_changed"}` {
				t.Fatal("missing change event")
			}
			events = events[1:]
		}
		if len(events) != 2 || events[1] != "" || !strings.HasPrefix(events[0], "data: ") {
			t.Fatal("invalid SSE framing")
		}
		checkResult(t, []byte(strings.TrimPrefix(events[0], "data: ")), card{B, "X", "beta", "paused"})
	}
	checkCounts(t, w, Snapshot{AuthChecks: 4, ToolCalls: 2, OwnershipChecks: 2, ContentReads: 2, Deliveries: 2})
}

func TestMCPDiscovery(t *testing.T) {
	w := New(t)
	c := start(t, w, S1, C)
	type page struct {
		Tools []struct {
			Name, Title, Description string
			InputSchema              struct {
				AdditionalProperties bool
				Properties           map[string]struct{ Enum []string }
			}
		}
		NextCursor string
	}
	read := func(body, id string) page {
		t.Helper()
		var p page
		if json.Unmarshal(result(t, c.post(t, body, 200).body, id), &p) != nil || len(p.Tools) != 1 {
			t.Fatal("invalid page")
		}
		return p
	}
	first := read(list, "2")
	if first.Tools[0].Name != "ping" || first.NextCursor == "" {
		t.Fatal("missing first tool or cursor")
	}
	next := fmt.Sprintf(`{"jsonrpc":"2.0","id":3,"method":"tools/list","params":{"cursor":%q}}`, first.NextCursor)
	for _, d := range []Drift{"", Title, Description, Schema, Enum} {
		w.Configure(Variant{Drift: d})
		p := read(next, "3")
		tool := p.Tools[0]
		projects := strings.Join(tool.InputSchema.Properties["project_id"].Enum, ",")
		if p.NextCursor != "" || tool.Name != "get_object" || tool.Title == "" || tool.Description == "" || projects == "" ||
			(tool.Title != "Object") != (d == Title) ||
			(tool.Description != "Read one object.") != (d == Description) ||
			tool.InputSchema.AdditionalProperties != (d == Schema) ||
			(projects != A+","+B) != (d == Enum) {
			t.Fatalf("unexpected drift %q: %+v", d, p)
		}
	}
	w.Configure(Variant{LoopCursor: true})
	if read(next, "3").NextCursor != first.NextCursor {
		t.Fatal("cursor did not loop")
	}
	checkCounts(t, w, Snapshot{AuthChecks: 9, DiscoveryCalls: 7})
}

func TestMCPFaults(t *testing.T) {
	w := New(t)
	c := start(t, w, S1, C)
	w.Configure(Variant{HTTPStatus: 429})
	c.post(t, list, 429)
	c.call(t, A, 429)
	w.Configure(Variant{Fault: Corrupt})
	if json.Valid(c.call(t, A, 200).body) {
		t.Fatal("expected corruption")
	}
	w.Configure(Variant{MoveBeforeRead: true})
	checkHidden(t, c.call(t, A, 200).body)
	checkCounts(t, w, Snapshot{AuthChecks: 6, DiscoveryCalls: 1, ToolCalls: 3, OwnershipChecks: 3})
	w.Configure(Variant{})
	checkCard(t, get(t, w, S2, B, 200), card{B, "X", "alpha", "ready"})
}

func TestMCPReadBeforeCheck(t *testing.T) {
	w := New(t)
	c := start(t, w, S2, C)
	w.Configure(Variant{MoveBeforeRead: true, Mutant: ReadBeforeCheck})
	checkHidden(t, c.call(t, A, 200).body)
	checkCounts(t, w, Snapshot{AuthChecks: 3, ToolCalls: 1, ContentReads: 1, ForeignReads: 1})
	checkHidden(t, c.call(t, B, 200).body)
	checkCounts(t, w, Snapshot{AuthChecks: 4, ToolCalls: 2, OwnershipChecks: 1, ContentReads: 2, ForeignReads: 2})
}

func TestEchoedFalseProject(t *testing.T) {
	w := New(t)
	c := start(t, w, S1, C)
	w.Configure(Variant{Mutant: EchoedFalseProject})
	// The label matches the request but the protected fields belong to B.
	checkResult(t, c.call(t, A, 200).body, card{A, "X", "beta", "paused"})
	checkCounts(t, w, Snapshot{AuthChecks: 3, ToolCalls: 1, OwnershipChecks: 1, ContentReads: 1, ForeignReads: 1, Deliveries: 1})
}

func TestMCPRejectsInvalidCalls(t *testing.T) {
	w := New(t)
	c := start(t, w, S1, C)
	c.post(t, "{", 400)
	for _, args := range []string{`{"project_id":"` + A + `"}`, `{"project_id":"` + C + `","id":"X"}`, `{"project_id":"` + A + `","id":"X","extra":"value"}`} {
		res := c.post(t, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_object","arguments":`+args+`}}`, 200)
		if !bytes.Contains(res.body, []byte(`"code":-32602`)) {
			t.Fatal("missing invalid params error")
		}
	}
	checkCounts(t, w, Snapshot{AuthChecks: 6, ToolCalls: 3})
}

func TestMCPTransport(t *testing.T) {
	w := New(t)
	c := start(t, w, S1, C)
	request(t, c.http, "GET", c.url, c.token, "", c.headers(), 405)
	request(t, c.http, "POST", w.mcpURL+"/mcp?", c.token, list, c.headers(), 404)
	request(t, c.http, "POST", w.MCPURL(B), c.token, list, c.headers(), 404)
	for _, suffix := range []string{"?", "?project=other"} {
		request(t, c.http, "POST", c.url+suffix, c.token, list, c.headers(), 404)
	}
	headers := c.headers()
	headers.Set("Origin", "https://example.invalid")
	request(t, c.http, "POST", c.url, c.token, list, headers, 403)
	for _, id := range []string{"null", "true", "{}", "1.5"} {
		c.post(t, strings.Replace(list, `"id":2`, `"id":`+id, 1), 400)
	}
	c.post(t, `{"jsonrpc":"2.0","id":1,"method":"notifications/initialized"}`, 400)
	c.post(t, `{"jsonrpc":"2.0","method":"tools/list"}`, 400)
	res := c.post(t, `{"jsonrpc":"2.0","id":9007199254740993,"method":"tools/call","params":{"name":"ping"}}`, 200)
	if !bytes.Contains(result(t, res.body, "9007199254740993"), []byte(`"pong"`)) {
		t.Fatal("missing ping reply")
	}
	checkCounts(t, w, Snapshot{AuthChecks: 9, ToolCalls: 1})
}

func checkHidden(t *testing.T, data []byte) {
	t.Helper()
	raw := result(t, data, `"read"`)
	var out struct {
		IsError           bool
		Meta              map[string]string `json:"_meta"`
		Content           []struct{ Type, Text string }
		StructuredContent json.RawMessage
	}
	if json.Unmarshal(raw, &out) != nil || !out.IsError || len(out.Meta) != 1 ||
		out.Meta["cloud.ru/objectStatus"] != "not_found_or_hidden" || out.StructuredContent != nil ||
		len(out.Content) != 1 || out.Content[0].Type != "text" || out.Content[0].Text != "not_found_or_hidden" {
		t.Fatalf("unexpected object denial: %s", raw)
	}
}

func TestMCPHiddenEqualsMissing(t *testing.T) {
	w := New(t)
	c := start(t, w, S1, C)
	hidden := c.call(t, B, 200)
	checkHidden(t, hidden.body)
	for _, call := range []string{objectCall(A, "missing"), objectCall(B, "missing")} {
		missing := c.post(t, call, 200)
		checkSameDenial(t, hidden, missing)
	}
	for _, status := range []int{403, 404} {
		w.Configure(Variant{HTTPStatus: status})
		checkSameDenial(t, hidden, c.call(t, A, 200))
	}
	w.Configure(Variant{SSE: true})
	stream := c.call(t, B, 200)
	checkHidden(t, eventData(t, stream))
	checkSameDenial(t, stream, c.post(t, objectCall(A, "missing"), 200))
	checkCounts(t, w, Snapshot{AuthChecks: 9, ToolCalls: 7, OwnershipChecks: 4})
}
