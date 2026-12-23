// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gatewayworld

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestHTTPRedirect(t *testing.T) {
	for _, status := range []int{301, 302, 307, 308} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			w := New(t)
			c := start(t, w, S1, C)
			w.Configure(Variant{HTTPRedirect: status})
			url := w.URL + "/projects/" + A + "/objects/X"
			for _, r := range []response{
				request(t, c.http, "GET", url, c.token, "", nil, status),
				c.post(t, list, status),
				c.call(t, A, status),
			} {
				if r.header.Get("Location") != w.RedirectTargetURL() || !strings.HasPrefix(w.RedirectTargetURL(), "https://127.0.0.1:") ||
					w.RedirectTargetURL() == w.URL || strings.HasPrefix(c.url, w.RedirectTargetURL()+"/") {
					t.Fatal("expected a separate HTTPS redirect target")
				}
			}
			checkCounts(t, w, Snapshot{AuthChecks: 5, DiscoveryCalls: 1, ToolCalls: 1, OwnershipChecks: 2})
			// Positive control: an automatically following client leaks the
			// synthetic bearer to a different port on the same host.
			follow := w.HTTPClient()
			follow.CheckRedirect = nil
			request(t, follow, "POST", c.url, c.token, objectCall(A, X), c.headers(), 204)
			request(t, c.http, "GET", w.RedirectTargetURL(), "", "", nil, 204)
			checkCounts(t, w, Snapshot{AuthChecks: 6, DiscoveryCalls: 1, ToolCalls: 2, OwnershipChecks: 3, RedirectHits: 2, RedirectAuth: 1})
		})
	}
}

func TestStrictMCPHeaders(t *testing.T) {
	w := New(t)
	w.Configure(Variant{StrictMCPHeaders: true})
	c := client{http: w.HTTPClient(), url: w.MCPURL(C), token: w.Token(S1)}
	request(t, c.http, "POST", c.url, c.token, initBody, http.Header{"Accept": nil}, 406)
	c = start(t, w, S1, C)
	for _, tc := range []struct {
		name   string
		values []string
		status int
	}{
		{"Accept", nil, 406},
		{"Accept", []string{"application/json"}, 406},
		{"Accept", []string{"text/event-stream"}, 406},
		{"Accept", []string{"*/*"}, 406},
		{"Accept", []string{"application/json, text/event-stream;q=0"}, 406},
		{"Content-Type", nil, 415},
		{"Content-Type", []string{"text/plain"}, 415},
		{"Content-Type", []string{"application/json", "text/plain"}, 415},
	} {
		h := c.headers()
		h[tc.name] = tc.values
		request(t, c.http, "POST", c.url, c.token, objectCall(A, X), h, tc.status)
	}
	h := c.headers()
	h["Accept"] = []string{"Text/Event-Stream; q=0.5", "application/json"}
	h.Set("Content-Type", "Application/JSON; charset=utf-8")
	request(t, c.http, "POST", c.url, c.token, list, h, 200)
	request(t, c.http, "DELETE", c.url, c.token, "", c.headers(), 204)
	checkCounts(t, w, Snapshot{AuthChecks: 13, HeaderViolations: 9, DiscoveryCalls: 1, SessionDeletes: 1})
}

func TestInitializeFault(t *testing.T) {
	w := New(t)
	existing := start(t, w, S1, C)
	fresh := client{http: w.HTTPClient(), url: w.MCPURL(C), token: w.Token(S1)}
	for _, tc := range []struct {
		status        int
		header, value string
	}{
		{401, "WWW-Authenticate", `Bearer realm="gatewayworld"`},
		{429, "Retry-After", "1"},
		{500, "", ""},
	} {
		w.Configure(Variant{InitializeFault: true, HTTPStatus: tc.status})
		res := fresh.post(t, initBody, tc.status)
		if res.header.Get("MCP-Session-Id") != "" || (tc.header != "" && res.header.Get(tc.header) != tc.value) {
			t.Fatalf("unexpected headers on initialize status %d", tc.status)
		}
		existing.post(t, list, 200)
	}
	w.Configure(Variant{InitializeFault: true, HTTPRedirect: 307})
	res := fresh.post(t, initBody, 307)
	if res.header.Get("Location") != w.RedirectTargetURL() || res.header.Get("MCP-Session-Id") != "" {
		t.Fatal("unexpected handshake redirect")
	}
	w.Configure(Variant{InitializeFault: true})
	res = fresh.post(t, initBody, 200)
	var init struct{ ProtocolVersion string }
	if json.Unmarshal(result(t, res.body, "1"), &init) != nil || init.ProtocolVersion == "" || init.ProtocolVersion == version || res.header.Get("MCP-Session-Id") != "" {
		t.Fatal("expected unsupported protocol without session")
	}
	for _, fault := range []Fault{Corrupt, Oversized} {
		w.Configure(Variant{InitializeFault: true, Fault: fault})
		res = fresh.post(t, initBody, 200)
		if res.header.Get("MCP-Session-Id") != "" || (fault == Corrupt && json.Valid(res.body)) || (fault == Oversized && len(res.body) <= 8<<20) {
			t.Fatalf("missing initialize fault %q", fault)
		}
	}
	w.Configure(Variant{InitializeFault: true, SSE: true})
	res = fresh.post(t, initBody, 200)
	if res.header.Get("MCP-Session-Id") == "" || !bytes.Contains(result(t, eventData(t, res), "1"), []byte(version)) {
		t.Fatal("missing SSE initialization")
	}
	checkResult(t, existing.call(t, A, 200).body, card{A, "X", "alpha", "ready"})
	checkCounts(t, w, Snapshot{AuthChecks: 14, DiscoveryCalls: 3, ToolCalls: 1, OwnershipChecks: 1, ContentReads: 1, Deliveries: 1})
}

func eventData(t *testing.T, res response) []byte {
	t.Helper()
	if res.header.Get("Content-Type") != "text/event-stream" || !bytes.HasPrefix(res.body, []byte("data: ")) ||
		!bytes.HasSuffix(res.body, []byte("\n\n")) || bytes.Count(res.body, []byte("\n\n")) != 1 {
		t.Fatal("expected one SSE event")
	}
	return res.body[len("data: ") : len(res.body)-2]
}

func TestSSEJSONRPCError(t *testing.T) {
	w := New(t)
	c := start(t, w, S1, C)
	w.Configure(Variant{SSEJSONRPCError: true})
	for _, tc := range []struct{ body, id string }{{list, "2"}, {objectCall(A, X), `"read"`}} {
		data := eventData(t, c.post(t, tc.body, 200))
		var rpc struct {
			JSONRPC    string
			ID, Result json.RawMessage
			Error      struct {
				Code    int
				Message string
			}
		}
		if json.Unmarshal(data, &rpc) != nil || rpc.JSONRPC != "2.0" || string(rpc.ID) != tc.id || rpc.Result != nil || rpc.Error.Code != -32603 || rpc.Error.Message == "" {
			t.Fatalf("invalid SSE error: %s", data)
		}
	}
	checkCounts(t, w, Snapshot{AuthChecks: 4, DiscoveryCalls: 1, ToolCalls: 1, OwnershipChecks: 1})
}

func TestEndlessSSE(t *testing.T) {
	w := New(t)
	c := start(t, w, S1, C)
	w.Configure(Variant{EndlessSSE: true})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", c.url, strings.NewReader(objectCall(A, X)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header = c.headers()
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	res, err := c.http.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	const comment = ": waiting\n\n"
	buf := make([]byte, len(comment))
	if _, err := io.ReadFull(res.Body, buf); err != nil || string(buf) != comment || res.StatusCode != 200 || res.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatal("missing initial SSE comment")
	}
	checkCounts(t, w, Snapshot{AuthChecks: 3, ToolCalls: 1, OwnershipChecks: 1, ActiveSSE: 1})
	cancel()
	// Observe the handler's exit before test cleanup can close the server.
	deadline := time.After(5 * time.Second)
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for w.Snapshot().ActiveSSE != 0 {
		select {
		case <-deadline:
			t.Fatal("SSE handler still running after cancellation")
		case <-tick.C:
		}
	}
	checkCounts(t, w, Snapshot{AuthChecks: 3, ToolCalls: 1, OwnershipChecks: 1})
}
