// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/state"
)

func httpInitSession(t *testing.T, ts *httptest.Server) string {
	t.Helper()
	resp := post(t, ts, initLine, nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("initialize HTTP %d: %s", resp.StatusCode, body)
	}
	sid := resp.Header.Get(headerSessionID)
	if sid == "" {
		t.Fatal("initialize returned empty Mcp-Session-Id")
	}
	return sid
}

func httpSessionToolCall(t *testing.T, ts *httptest.Server, sid, name string, args map[string]any) (map[string]any, bool) {
	t.Helper()
	if args == nil {
		args = map[string]any{}
	}
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      11,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      name,
			"arguments": args,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	headers := map[string]string{}
	if sid != "" {
		headers[headerSessionID] = sid
	}
	resp := post(t, ts, string(body), headers)
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("tools/call HTTP %d: %s", resp.StatusCode, raw)
	}
	var rpc struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &rpc); err != nil {
		t.Fatalf("unmarshal rpc %q: %v", raw, err)
	}
	if len(rpc.Result.Content) == 0 {
		t.Fatalf("empty tool content: %s", raw)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(rpc.Result.Content[0].Text), &m); err != nil {
		t.Fatalf("unmarshal tool payload %q: %v", rpc.Result.Content[0].Text, err)
	}
	return m, rpc.Result.IsError
}

func TestHTTPDeploy_TwoSessionsInSameDirDoNotOverwritePreviewConsent(t *testing.T) {
	w := deploymentWorld(t, false)
	recA := localVM("vm-a", stateEast)
	recA.ComposePath = w.file
	w.save(recA)

	h := NewHTTPHandler(w.server, HTTPOptions{BearerToken: testToken})
	ts := httptest.NewServer(h)
	defer ts.Close()
	defer h.Close()

	sidA := httpInitSession(t, ts)
	sidB := httpInitSession(t, ts)

	// Session A previews update on vm-a.
	prevA, errA := httpSessionToolCall(t, ts, sidA, "deploy", map[string]any{"project_id": stateEast})
	if !errA || prevA["status"] != "confirmation_required" || prevA["vm_id"] != "vm-a" {
		t.Fatalf("session A preview = %v (err=%t), want confirmation_required vm-a", prevA, errA)
	}

	// State swaps to vm-b and session B previews update on vm-b in the same directory.
	recB := localVM("vm-b", stateEast)
	recB.ComposePath = w.file
	w.save(recB)

	prevB, errB := httpSessionToolCall(t, ts, sidB, "deploy", map[string]any{"project_id": stateEast})
	if !errB || prevB["status"] != "confirmation_required" || prevB["vm_id"] != "vm-b" {
		t.Fatalf("session B preview = %v (err=%t), want confirmation_required vm-b", prevB, errB)
	}

	// Session A sends confirmed=true using its old approval for vm-a:
	// must NOT deploy to vm-b; returns confirmation_required with 0 writes/SSH.
	staleA, staleErr := httpSessionToolCall(t, ts, sidA, "deploy", map[string]any{"project_id": stateEast, "confirmed": true})
	if !staleErr || staleA["status"] != "confirmation_required" || staleA["vm_id"] != "vm-b" || staleA["target_changed_since_consent"] != true {
		t.Fatalf("session A stale confirm = %v (err=%t), want confirmation_required vm-b target_changed_since_consent=true", staleA, staleErr)
	}
	b := w.backends[stateEast]
	if len(b.connections) != 0 || b.vmCreates != 0 || b.fipCreates != 0 {
		t.Fatalf("stale session A confirm caused external work: connections=%d vmCreates=%d fipCreates=%d",
			len(b.connections), b.vmCreates, b.fipCreates)
	}
}

func TestMCPDeploy_ServerRestartWithSameComposeHashRequiresFreshPreview(t *testing.T) {
	w := deploymentWorld(t, false)
	recA := localVM("vm-a", stateEast)
	recA.ComposePath = w.file
	w.save(recA)

	// Server 1 shows preview for vm-a.
	h1 := NewHTTPHandler(w.server, HTTPOptions{BearerToken: testToken})
	ts1 := httptest.NewServer(h1)
	sid1 := httpInitSession(t, ts1)
	prev, prevErr := httpSessionToolCall(t, ts1, sid1, "deploy", map[string]any{"project_id": stateEast})
	ts1.Close()
	h1.Close()
	if !prevErr || prev["status"] != "confirmation_required" || prev["vm_id"] != "vm-a" {
		t.Fatalf("server 1 preview = %v (err=%t), want confirmation_required vm-a", prev, prevErr)
	}

	// Server restarts (brand-new Server on same directory) while Compose file hash is unchanged
	// and target swaps from vm-a to vm-b.
	recB := localVM("vm-b", stateEast)
	recB.ComposePath = w.file
	w.save(recB)
	srv2 := New(func(over map[string]any) (*engine.Engine, error) {
		project, _ := over["ProjectID"].(string)
		if project == "" {
			project = stateEast
		}
		b := w.backends[project]
		return &engine.Engine{
			Config:   config.Config{ProjectID: project, ComposeFile: w.file, KeyID: "fixture-key", Secret: "fixture-secret"},
			StateDir: w.dir, Cloud: b, Auth: breakToken{}, Deployer: b, Stages: b,
			SSHKeyLoader: func() ([]byte, string, error) { b.keys++; return []byte("fixture"), "fixture", nil },
			SSHDial:      func(_ context.Context, addr string) error { b.probes = append(b.probes, addr); return nil },
		}, nil
	}, "test")
	srv2.SetStateDir(w.dir)

	h2 := NewHTTPHandler(srv2, HTTPOptions{BearerToken: testToken})
	ts2 := httptest.NewServer(h2)
	defer ts2.Close()
	defer h2.Close()
	sid2 := httpInitSession(t, ts2)

	res, isErr := httpSessionToolCall(t, ts2, sid2, "deploy", map[string]any{"project_id": stateEast, "confirmed": true})
	if !isErr || res["status"] != "confirmation_required" || res["vm_id"] != "vm-b" || res["target_changed_since_consent"] != true {
		t.Fatalf("post-restart confirm = %v (err=%t), want confirmation_required vm-b target_changed_since_consent=true", res, isErr)
	}
	b := w.backends[stateEast]
	if len(b.connections) != 0 || b.vmCreates != 0 || b.fipCreates != 0 {
		t.Fatalf("post-restart confirm caused external work: connections=%d vmCreates=%d fipCreates=%d",
			len(b.connections), b.vmCreates, b.fipCreates)
	}
	// Ensure state.json still holds vm-b untouched (no deployed_hash updated).
	sf, err := state.Read(state.DefaultPath(w.dir))
	if err != nil || len(sf.Deployments) != 1 || sf.Deployments[0].VMID != "vm-b" || sf.Deployments[0].DeployedHash != "" {
		t.Fatalf("state after post-restart re-preview = (%+v, %v), want untouched vm-b", sf, err)
	}
}

func TestHTTPDeploy_StatelessOverlappingPreviewsRequireFreshPreview(t *testing.T) {
	w := deploymentWorld(t, false)
	recA := localVM("vm-a", stateEast)
	recA.ComposePath = w.file
	w.save(recA)

	h := NewHTTPHandler(w.server, HTTPOptions{BearerToken: testToken})
	ts := httptest.NewServer(h)
	defer ts.Close()
	defer h.Close()

	// Stateless HTTP call 1 previews vm-a (no Mcp-Session-Id).
	prevA, errA := httpSessionToolCall(t, ts, "", "deploy", map[string]any{"project_id": stateEast})
	tokA, _ := prevA["preview_token"].(string)
	if !errA || prevA["status"] != "confirmation_required" || prevA["vm_id"] != "vm-a" || tokA == "" {
		t.Fatalf("stateless preview A = %v (err=%t), want confirmation_required vm-a with preview_token", prevA, errA)
	}

	// Target swaps to vm-b and stateless HTTP call 2 previews vm-b.
	recB := localVM("vm-b", stateEast)
	recB.ComposePath = w.file
	w.save(recB)
	prevB, errB := httpSessionToolCall(t, ts, "", "deploy", map[string]any{"project_id": stateEast})
	tokB, _ := prevB["preview_token"].(string)
	if !errB || prevB["status"] != "confirmation_required" || prevB["vm_id"] != "vm-b" || tokB == "" || tokB == tokA {
		t.Fatalf("stateless preview B = %v (err=%t), want confirmation_required vm-b with distinct preview_token", prevB, errB)
	}

	// Client 1's stale confirmation (with tokA or without preview_token, even
	// on repeated retries) MUST NOT execute vm-b: 0 writes/SSH.
	for _, args := range []map[string]any{
		{"project_id": stateEast, "confirmed": true, "preview_token": tokA},
		{"project_id": stateEast, "confirmed": true, "preview_token": tokA},
		{"project_id": stateEast, "confirmed": true},
		{"project_id": stateEast, "confirmed": true},
	} {
		stale, staleErr := httpSessionToolCall(t, ts, "", "deploy", args)
		if !staleErr || stale["status"] != "confirmation_required" || stale["vm_id"] != "vm-b" || stale["target_changed_since_consent"] != true || stale["preview_token"] == "" {
			t.Fatalf("stateless stale confirm (%v) = %v (err=%t), want confirmation_required vm-b target_changed_since_consent=true", args, stale, staleErr)
		}
		b := w.backends[stateEast]
		if len(b.connections) != 0 || b.vmCreates != 0 || b.fipCreates != 0 {
			t.Fatalf("stateless stale confirm (%v) caused external work: connections=%d vmCreates=%d fipCreates=%d",
				args, len(b.connections), b.vmCreates, b.fipCreates)
		}
	}

	// Client 2 confirming with its own tokB executes vm-b once, and replaying
	// tokB fails closed with 0 additional SSH connections.
	okAns, okErr := httpSessionToolCall(t, ts, "", "deploy", map[string]any{"project_id": stateEast, "confirmed": true, "preview_token": tokB})
	if okErr || okAns["status"] != "ok" {
		t.Fatalf("stateless confirm with tokB = %v (err=%t), want ok", okAns, okErr)
	}
	connsAfter := len(w.backends[stateEast].connections)
	replayAns, replayErr := httpSessionToolCall(t, ts, "", "deploy", map[string]any{"project_id": stateEast, "confirmed": true, "preview_token": tokB})
	if !replayErr || replayAns["status"] != "confirmation_required" || replayAns["target_changed_since_consent"] != true {
		t.Fatalf("replaying spent tokB = %v (err=%t), want confirmation_required target_changed_since_consent=true", replayAns, replayErr)
	}
	if len(w.backends[stateEast].connections) != connsAfter {
		t.Fatalf("replaying spent tokB caused extra SSH connection: %d -> %d", connsAfter, len(w.backends[stateEast].connections))
	}
}

func TestHTTPDeploy_SameSessionOverlappingPreviewsAndCidrChange(t *testing.T) {
	t.Run("changed_cidr_with_valid_preview_token_requires_new_preview", func(t *testing.T) {
		w := deploymentWorld(t, false)
		recA := localVM("vm-a", stateEast)
		recA.ComposePath = w.file
		w.save(recA)

		h := NewHTTPHandler(w.server, HTTPOptions{BearerToken: testToken})
		ts := httptest.NewServer(h)
		defer ts.Close()
		defer h.Close()

		sid := httpInitSession(t, ts)

		// Preview with restricted CIDR 10.0.0.0/8 and capture its valid preview_token.
		prev, errPrev := httpSessionToolCall(t, ts, sid, "deploy", map[string]any{"project_id": stateEast, "cidr": "10.0.0.0/8"})
		tok, _ := prev["preview_token"].(string)
		if !errPrev || prev["status"] != "confirmation_required" || prev["vm_id"] != "vm-a" || tok == "" {
			t.Fatalf("preview with cidr = %v (err=%t), want confirmation_required vm-a with preview_token", prev, errPrev)
		}

		// Confirm carrying the valid preview_token from preview 1, changing ONLY cidr to 0.0.0.0/0:
		// must require a fresh preview with target_changed_since_consent=true and 0 external work.
		stale, staleErr := httpSessionToolCall(t, ts, sid, "deploy", map[string]any{
			"project_id":    stateEast,
			"cidr":          "0.0.0.0/0",
			"confirmed":     true,
			"preview_token": tok,
		})
		freshTok, _ := stale["preview_token"].(string)
		if !staleErr || stale["status"] != "confirmation_required" || stale["target_changed_since_consent"] != true || freshTok == "" || freshTok == tok {
			t.Fatalf("confirm with valid token and changed cidr = %v (err=%t), want confirmation_required target_changed_since_consent=true with fresh preview_token", stale, staleErr)
		}
		b := w.backends[stateEast]
		if len(b.connections) != 0 || b.vmCreates != 0 || b.fipCreates != 0 {
			t.Fatalf("changed cidr confirm caused external work: connections=%d vmCreates=%d fipCreates=%d",
				len(b.connections), b.vmCreates, b.fipCreates)
		}
	})

	t.Run("missing_preview_token_requires_new_preview", func(t *testing.T) {
		w := deploymentWorld(t, false)
		recA := localVM("vm-a", stateEast)
		recA.ComposePath = w.file
		w.save(recA)

		h := NewHTTPHandler(w.server, HTTPOptions{BearerToken: testToken})
		ts := httptest.NewServer(h)
		defer ts.Close()
		defer h.Close()

		sid := httpInitSession(t, ts)

		prev, errPrev := httpSessionToolCall(t, ts, sid, "deploy", map[string]any{"project_id": stateEast, "cidr": "10.0.0.0/8"})
		if !errPrev || prev["status"] != "confirmation_required" || prev["vm_id"] != "vm-a" {
			t.Fatalf("preview with cidr = %v (err=%t), want confirmation_required vm-a", prev, errPrev)
		}

		stale, staleErr := httpSessionToolCall(t, ts, sid, "deploy", map[string]any{"project_id": stateEast, "cidr": "10.0.0.0/8", "confirmed": true})
		if !staleErr || stale["status"] != "confirmation_required" || stale["target_changed_since_consent"] != true {
			t.Fatalf("confirm without preview_token = %v (err=%t), want confirmation_required target_changed_since_consent=true", stale, staleErr)
		}
		b := w.backends[stateEast]
		if len(b.connections) != 0 || b.vmCreates != 0 || b.fipCreates != 0 {
			t.Fatalf("missing token confirm caused external work: connections=%d vmCreates=%d fipCreates=%d",
				len(b.connections), b.vmCreates, b.fipCreates)
		}
	})
}
