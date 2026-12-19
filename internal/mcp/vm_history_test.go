// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/shatim-ops/evo-cli/internal/auth"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

type vmHistoryAuth struct{}

func (vmHistoryAuth) Token(context.Context) (auth.Token, error) {
	return auth.Token{Value: "test-token", ExpiresAt: time.Now().Add(time.Hour)}, nil
}

func TestVMHistory_RemoteForbiddenProjectZeroGETAndCanaries(t *testing.T) {
	const (
		allowedProject   = "00000000-0000-4000-8000-000000000001"
		forbiddenProject = "00000000-0000-4000-8000-000000000002"
		vmID             = "00000000-0000-4000-8000-000000000099"
		taskID           = "00000000-0000-4000-8000-000000000101"
		userIDCanary     = "remote-canary-user-id"
		userEmailCanary  = "remote-canary@example.invalid"
		entityNameCanary = "remote-canary-vm-name"
		errBodyCanary    = "remote-canary-error-body"
	)
	canaries := []string{userIDCanary, userEmailCanary, entityNameCanary, errBodyCanary}

	t.Run("forbidden project refused before any GET", func(t *testing.T) {
		var gets atomic.Int32
		client := &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
			gets.Add(1)
			return nil, fmt.Errorf("unexpected HTTP request %s %s", r.Method, r.URL)
		})}
		dir := t.TempDir()
		t.Setenv("CLOUDRU_CONFIG_DIR", t.TempDir())
		s := New(func(over map[string]any) (*engine.Engine, error) {
			adapter := provision.NewCloudRuAdapter(client, "https://compute.example.invalid")
			return &engine.Engine{
				StateDir: dir,
				Config:   config.Config{ProjectID: forbiddenProject},
				Auth:     vmHistoryAuth{},
				Cloud:    adapter,
				Printer:  output.NewWithWriter(&bytes.Buffer{}, output.ModeJSON, false),
			}, nil
		}, "test")
		s.SetStateDir(dir)
		s.SetProjectPolicy(projectscope.New([]string{allowedProject}))

		h := NewHTTPHandler(s, HTTPOptions{BearerToken: testToken})
		ts := newServerFor(t, h)
		req := fmt.Sprintf(`{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"vm_history","arguments":{"vm_id":%q}}}`, vmID)
		resp := post(t, ts, req, nil)
		var rpc struct {
			ID     int
			Result struct {
				Content []struct{ Text string }
				IsError bool
			}
		}
		decodeBody(t, resp, &rpc)
		if !rpc.Result.IsError || len(rpc.Result.Content) != 1 || gets.Load() != 0 {
			t.Fatalf("forbidden project: isErr=%v gets=%d rpc=%+v", rpc.Result.IsError, gets.Load(), rpc)
		}
	})

	t.Run("allowed project strips all canaries on late 403 over HTTP", func(t *testing.T) {
		var gets atomic.Int32
		client := &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
			gets.Add(1)
			if r.URL.Query().Get("project_id") != allowedProject {
				t.Errorf("unexpected project_id=%q", r.URL.Query().Get("project_id"))
			}
			if r.URL.Query().Get("offset") == "1" {
				body := fmt.Sprintf(`{"message":%q,"user_email":%q}`, errBodyCanary, userEmailCanary)
				return &http.Response{StatusCode: http.StatusForbidden, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
			}
			body := fmt.Sprintf(
				`{"items":[{"id":%q,"entity_id":%q,"entity_type":"vm","name":"Start VM","status":"complete","created_time":"2026-11-21T05:53:30Z","user_id":%q,"user_email":%q,"entity_name":%q}],"total":2,"offset":0,"limit":1}`,
				taskID, vmID, userIDCanary, userEmailCanary, entityNameCanary,
			)
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
		})}
		dir := t.TempDir()
		t.Setenv("CLOUDRU_CONFIG_DIR", t.TempDir())
		s := New(func(over map[string]any) (*engine.Engine, error) {
			adapter := provision.NewCloudRuAdapter(client, "https://compute.example.invalid")
			return &engine.Engine{
				StateDir: dir,
				Config:   config.Config{ProjectID: allowedProject},
				Auth:     vmHistoryAuth{},
				Cloud:    adapter,
				Printer:  output.NewWithWriter(&bytes.Buffer{}, output.ModeJSON, false),
			}, nil
		}, "test")
		s.SetStateDir(dir)
		s.SetProjectPolicy(projectscope.New([]string{allowedProject}))

		h := NewHTTPHandler(s, HTTPOptions{BearerToken: testToken})
		ts := newServerFor(t, h)
		req := fmt.Sprintf(`{"jsonrpc":"2.0","id":12,"method":"tools/call","params":{"name":"vm_history","arguments":{"vm_id":%q}}}`, vmID)
		resp := post(t, ts, req, nil)
		var rpc struct {
			ID     int
			Result struct {
				Content []struct{ Text string }
				IsError bool
			}
		}
		decodeBody(t, resp, &rpc)
		if !rpc.Result.IsError || len(rpc.Result.Content) != 1 || gets.Load() != 2 {
			t.Fatalf("allowed project late 403: isErr=%v gets=%d rpc=%+v", rpc.Result.IsError, gets.Load(), rpc)
		}
		text := rpc.Result.Content[0].Text
		for _, c := range canaries {
			if strings.Contains(text, c) {
				t.Fatalf("remote MCP leaked canary %q: %s", c, text)
			}
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(text), &obj); err != nil {
			t.Fatal(err)
		}
		if obj["partial"] != true || obj["count"] != float64(1) || !strings.Contains(text, taskID) {
			t.Fatalf("remote MCP partial response lost verified prefix: %s", text)
		}
	})
}

// One slow vm_history call occupies the sole HTTP call slot. At the MCP call
// budget it stops pagination, preserves the verified prefix, and frees the slot
// for another session.
func TestVMHistory_HTTPBudgetFreesSlotAndPreservesPrefix(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			projectID = "00000000-0000-4000-8000-000000000001"
			vmID      = "00000000-0000-4000-8000-000000000088"
			firstID   = "00000000-0000-4000-8000-000000000188"
		)
		var gets atomic.Int32
		client := &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
			n := gets.Add(1)
			if r.URL.Path == "/api/v1/tasks" && r.URL.Query().Get("offset") == "0" {
				body := fmt.Sprintf(`{"items":[{"id":%q,"entity_id":%q,"entity_type":"vm","name":"Create VM","status":"complete","created_time":"2026-11-21T05:53:30Z"}],"total":3,"offset":0,"limit":1}`, firstID, vmID)
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
			}
			if n == 2 {
				<-r.Context().Done()
				return nil, r.Context().Err()
			}
			return nil, fmt.Errorf("unexpected extra GET #%d: %s", n, r.URL)
		})}

		dir := t.TempDir()
		s := New(func(map[string]any) (*engine.Engine, error) {
			adapter := provision.NewCloudRuAdapter(client, "https://compute.example.invalid")
			return &engine.Engine{
				StateDir: dir,
				Config:   config.Config{ProjectID: projectID},
				Auth:     vmHistoryAuth{},
				Cloud:    adapter,
				Printer:  output.NewWithWriter(&bytes.Buffer{}, output.ModeJSON, false),
			}, nil
		}, "test")
		s.SetStateDir(dir)

		h := NewHTTPHandler(s, HTTPOptions{})
		defer h.Close()
		h.calls = make(chan struct{}, 1)
		slowSession, nextSession := h.newSession(), h.newSession()

		dispatch := func(ctx context.Context, session, params string) (string, bool) {
			req := &rpcRequest{JSONRPC: "2.0", Method: "tools/call", ID: json.RawMessage("1"), Params: json.RawMessage(params)}
			answer, _ := h.dispatch(ctx, session, req)
			result, _ := answer.Result.(map[string]any)
			isErr, _ := result["isError"].(bool)
			content, _ := result["content"].([]map[string]any)
			if len(content) > 0 {
				if text, ok := content[0]["text"].(string); ok {
					return text, isErr
				}
			}
			b, _ := json.Marshal(answer.Result)
			return string(b), isErr
		}

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		var body string
		var isErr bool
		go func() {
			defer close(done)
			params := fmt.Sprintf(`{"name":"vm_history","arguments":{"vm_id":%q}}`, vmID)
			body, isErr = dispatch(ctx, slowSession, params)
		}()
		defer func() { cancel(); <-done }()

		synctest.Wait()
		if gets.Load() != 2 || len(h.calls) != 1 {
			t.Fatalf("active vm_history: gets=%d slots=%d, want 2 and 1", gets.Load(), len(h.calls))
		}

		time.Sleep(tools.MCPCallBudget)
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("vm_history still holds the HTTP call slot past MCPCallBudget")
		}
		if !isErr || len(h.calls) != 0 || gets.Load() != 2 {
			t.Fatalf("after budget: isErr=%v slots=%d gets=%d body=%s", isErr, len(h.calls), gets.Load(), body)
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(body), &obj); err != nil {
			t.Fatalf("decode %q: %v", body, err)
		}
		if obj["partial"] != true || obj["count"] != float64(1) || !strings.Contains(body, firstID) {
			t.Fatalf("budget expiry lost verified prefix: %s", body)
		}

		// Another session can immediately use the freed slot.
		otherBody, otherErr := dispatch(t.Context(), nextSession, `{"name":"agent_skill","arguments":{"group":"vm"}}`)
		if otherErr || len(h.calls) != 0 || otherBody == "" {
			t.Fatalf("other session after slot release: isErr=%v slots=%d body=%q", otherErr, len(h.calls), otherBody)
		}
	})
}
