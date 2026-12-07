// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

func TestDeleteCallBudget(t *testing.T) {
	for _, budget := range []time.Duration{tools.MCPCallBudget, tools.MCPCallBudget / 3} {
		t.Run(budget.String(), func(t *testing.T) { checkDeleteCallBudget(t, budget) })
	}
}

func checkDeleteCallBudget(t *testing.T, budget time.Duration) {
	const operation = "00000000-0000-4000-8000-000000000031"
	for _, transport := range []string{"stdio", "http"} {
		for _, tc := range []struct {
			name                 string
			preflight, ack, poll time.Duration
			confirmed            bool
			cancelAck            bool
			status               string
			deletes, polls       int
		}{
			{"completed", time.Second, time.Second, time.Second, true, false, "deleted", 1, 1},
			{"accepted", budget / 2, budget / 3, budget, true, false, "deleting", 1, 1},
			{"preflight timed out", budget + time.Second, 0, 0, true, false, "error", 0, 0},
			{"ack timed out", budget / 2, budget, 0, true, false, "error", 1, 0},
			{"ack canceled at deadline", budget / 2, budget, 0, true, true, "error", 1, 0},
			{"preview", budget / 2, 0, 0, false, false, "confirmation_required", 0, 0},
		} {
			t.Run(transport+"/"+tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					s := provisionServer(t, &provisionCloud{})
					if budget != tools.MCPCallBudget {
						s.reg.SetCallBudget(budget)
					}
					dir := t.TempDir()
					s.SetStateDir(dir)
					preflights, deletes, polls := 0, 0, 0
					old := httpretry.DefaultBase
					defer func() { httpretry.DefaultBase = old }()
					httpretry.DefaultBase = roundTripper(func(req *http.Request) (*http.Response, error) {
						if req.URL.Path != "/v2/containers/web" {
							return nil, fmt.Errorf("unexpected path %s", req.URL.Path)
						}
						delay := tc.preflight
						status, body := http.StatusOK, `{"name":"web","status":"READY"}`
						switch {
						case req.Method == http.MethodDelete:
							deletes++
							delay, body = tc.ack, `{"id":"`+operation+`","done":false}`
						case req.Method == http.MethodGet && deletes == 0:
							preflights++
						case req.Method == http.MethodGet:
							polls++
							delay, status, body = tc.poll, http.StatusNotFound, `{"message":"not found"}`
						default:
							return nil, fmt.Errorf("unexpected method %s", req.Method)
						}
						select {
						case <-req.Context().Done():
							if (req.Method == http.MethodGet && deletes > 0) || (req.Method == http.MethodDelete && tc.cancelAck) {
								// Some transports report cancellation when the
								// deadline closes the connection.
								return nil, context.Canceled
							}
							return nil, req.Context().Err()
						case <-time.After(delay):
							return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
						}
					})

					start := time.Now()
					answer, isErr := callDeleteOverMCP(t, s, transport, tc.confirmed)
					if time.Now().After(start.Add(budget)) || time.Now().After(start.Add(httpBodyTimeout)) {
						t.Errorf("reply took %s, call budget %s", time.Since(start), budget)
					}
					if preflights != 1 || deletes != tc.deletes || polls != tc.polls {
						t.Errorf("requests: preflight=%d DELETE=%d poll=%d", preflights, deletes, polls)
					}
					wantErr := tc.status == "error" || tc.status == "confirmation_required"
					if answer["status"] != tc.status || isErr != wantErr {
						t.Fatalf("want %s, isError=%v; got %v, isError=%v", tc.status, wantErr, answer, isErr)
					}
					if tc.status == "error" && answer["reason"] != "API_UNREACHABLE" {
						t.Errorf("unexpected timeout reason: %v", answer)
					}
					if tc.polls != 0 {
						if answer["operation_id"] != operation || answer["name"] != "web" {
							t.Errorf("missing acknowledged operation: %v", answer)
						}
					} else if answer["operation_id"] != nil {
						t.Errorf("unacknowledged operation ID: %v", answer)
					}
					unacknowledged := tc.status == "error" && tc.deletes == 1
					if tc.status == "deleting" || unacknowledged {
						args, _ := answer["next_args"].(map[string]any)
						if answer["next_tool"] != "ca_get" || len(args) != 1 || args["name"] != "web" {
							t.Errorf("missing read of the same app: %v", answer)
						}
					}
					pending := intent.Pending(intent.Dir(dir))
					if unacknowledged {
						if len(pending) != 1 || !pending[0].Sent || !pending[0].Ended {
							t.Errorf("missing record of the unanswered DELETE: %+v", pending)
						}
					} else if len(pending) != 0 {
						t.Errorf("unexpected pending intent: %+v", pending)
					}
				})
			})
		}
	}
}

func callDeleteOverMCP(t *testing.T, s *Server, transport string, confirmed bool) (map[string]any, bool) {
	t.Helper()
	req := fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"ca_delete","arguments":{"name":"web","confirmed":%t,"wait":true}}}`, confirmed)
	var rpc map[string]any
	if transport == "stdio" {
		rpc = roundTrip(t, s, req)
	} else {
		h := NewHTTPHandler(s, HTTPOptions{})
		defer h.Close()
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "http://localhost/mcp", strings.NewReader(req))
		r.Header.Set("Content-Type", "application/json")
		h.ServeHTTP(w, r)
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &rpc) != nil {
			t.Fatalf("HTTP %d: %s", w.Code, w.Body)
		}
	}
	result, _ := rpc["result"].(map[string]any)
	blocks, _ := result["content"].([]any)
	if rpc["id"] != float64(2) || len(blocks) != 1 {
		t.Fatalf("unexpected tools/call reply: %v", rpc)
	}
	block, _ := blocks[0].(map[string]any)
	text, _ := block["text"].(string)
	var answer map[string]any
	if err := json.Unmarshal([]byte(text), &answer); err != nil {
		t.Fatal(err)
	}
	return answer, result["isError"] == true
}
