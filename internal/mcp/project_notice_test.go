// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/auth"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

func TestBoundHTTPDoctorNoticePerSession(t *testing.T) {
	var probes atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { probes.Add(1); w.WriteHeader(http.StatusNoContent) }))
	defer api.Close()
	oldIAM, oldCompute := auth.IAMEndpoint, tools.ComputeBaseURL
	auth.IAMEndpoint, tools.ComputeBaseURL = api.URL, api.URL
	defer func() { auth.IAMEndpoint, tools.ComputeBaseURL = oldIAM, oldCompute }()
	root := t.TempDir()
	t.Setenv("CLOUDRU_CONFIG_DIR", t.TempDir())
	for i, p := range []string{"permitted", "foreign"} {
		dir := intent.Dirs(root)[i]
		if _, err := intent.Open(dir, intent.Intent{ProjectID: p, Tool: "vm_reboot", Target: "vm_id=session-" + p, Sent: true, Ended: true}); err != nil {
			t.Fatal(err)
		}
	}
	s := New(func(args map[string]any) (*engine.Engine, error) {
		if p, ok := args["ProjectID"]; ok && p != "permitted" {
			return nil, tools.ErrProjectNotAllowed
		}
		return &engine.Engine{Config: config.Config{ProjectID: "permitted"}, StateDir: root}, nil
	}, "test")
	s.SetStateDir(root)
	s.SetProjectBound()
	h := NewHTTPHandler(s, HTTPOptions{BearerToken: testToken})
	ts := newServerFor(t, h)
	first, second := initSession(t, ts), initSession(t, ts)
	for _, c := range []struct {
		session, name string
		noted         bool
	}{
		{first, "doctor", true}, {first, "agent_skill", false}, {second, "agent_skill", true}, {second, "doctor", false}, {"", "agent_skill", true}, {"", "agent_skill", true},
	} {
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, c.name, map[string]string{"doctor": "{}", "agent_skill": `{"group":"vm"}`}[c.name])
		resp := post(t, ts, body, map[string]string{headerSessionID: c.session})
		var rpc struct {
			ID     int
			Result struct {
				Content []struct{ Text string }
				IsError bool
			}
		}
		decodeBody(t, resp, &rpc)
		if rpc.ID != 9 || len(rpc.Result.Content) != 1 || rpc.Result.IsError != (c.name == "doctor") {
			t.Fatalf("%s: %+v", c.name, rpc)
		}
		text := rpc.Result.Content[0].Text
		var obj map[string]any
		if err := json.Unmarshal([]byte(text), &obj); err != nil {
			t.Fatal(err)
		}
		_, has := obj["pending_operations"]
		if has != c.noted || strings.Contains(text, "session-permitted") != c.noted || strings.Contains(text, "session-foreign") {
			t.Fatalf("%s notice (expected %v): %s", c.name, c.noted, text)
		}
		if c.name == "doctor" && (obj["reason"] != "USAGE" || probes.Load() != 0) {
			t.Fatalf("HTTP doctor: reason %v, probe requests %d", obj["reason"], probes.Load())
		}
	}
}

func TestBoundPanicKeepsHostDetailsInServerLog(t *testing.T) {
	old := panicLog
	var log bytes.Buffer
	panicLog = &log
	t.Cleanup(func() { panicLog = old })
	for _, transport := range []string{"stdio", "SSE"} {
		s := newTestServer(t)
		s.SetProjectBound()
		s.wrapHandler("status", func(tools.Handler) tools.Handler {
			return func(context.Context, map[string]any) (string, bool) {
				panic(`host-panic /private/host-path C:\host-path`)
			}
		})
		const req = `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"status"}}`
		var raw []byte
		if transport == "stdio" {
			raw, _ = json.Marshal(roundTrip(t, s, req))
		} else {
			ts := newServerFor(t, NewHTTPHandler(s, HTTPOptions{BearerToken: testToken}))
			raw = []byte(readSSEMessage(t, post(t, ts, req, map[string]string{"Accept": "text/event-stream"}).Body))
		}
		var rpc struct {
			ID     int
			Result struct {
				Content []struct{ Text string }
				IsError bool
			}
		}
		if err := json.Unmarshal(raw, &rpc); err != nil || rpc.ID != 7 || !rpc.Result.IsError || len(rpc.Result.Content) != 1 || !strings.Contains(rpc.Result.Content[0].Text, "panicked") || bytes.Contains(raw, []byte("host-path")) || strings.Contains(rpc.Result.Content[0].Text, "host-panic") || !strings.Contains(log.String(), "host-panic") {
			t.Fatalf("%s panic response = %s", transport, raw)
		}
	}
}
