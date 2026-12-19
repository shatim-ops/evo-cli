// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/output"
)

const (
	mcpUpgradeClusterID = "00000000-0000-0000-0000-0000000000e1"
	mcpUpgradePoolID    = "00000000-0000-0000-0000-0000000000d1"
)

type mcpK8sUpgradeRT struct {
	mu             sync.Mutex
	clusterVersion string
	poolVersion    string
	postStatus     int
	posts          int
	lastResID      string
}

func (rt *mcpK8sUpgradeRT) RoundTrip(r *http.Request) (*http.Response, error) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rec := httptest.NewRecorder()
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/v3/clusters/"+mcpUpgradeClusterID:
		_, _ = io.WriteString(rec, `{"id":"`+mcpUpgradeClusterID+`","name":"k8s-mcp","status":"OBJECT_STATUS_RUNNING","projectId":"proj-1","controlPlane":{"version":"`+rt.clusterVersion+`"},"versionUpgrade":{"upgradeAvailable":true,"availableVersions":["v1.32.1","v1.31.8"]}}`)
	case r.Method == http.MethodGet && r.URL.Path == "/v3/nodePools/"+mcpUpgradePoolID:
		_, _ = io.WriteString(rec, `{"id":"`+mcpUpgradePoolID+`","clusterId":"`+mcpUpgradeClusterID+`","name":"pool-mcp","zone":"ru.AZ-1","version":"`+rt.poolVersion+`","status":"OBJECT_STATUS_RUNNING","versionUpgrade":{"upgradeAvailable":true,"availableVersions":["v1.32.1","v1.31.8"]}}`)
	case r.Method == http.MethodPost && r.URL.Path == "/v3/clusters/"+mcpUpgradeClusterID+":upgrade":
		rt.posts++
		if rt.postStatus != 0 {
			http.Error(rec, `{"message":"bad upgrade request"}`, rt.postStatus)
			break
		}
		rt.lastResID = mcpUpgradeClusterID
		var body struct {
			Version string `json:"version"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		rt.clusterVersion = body.Version
		_, _ = io.WriteString(rec, `{"id":"op-mcp-1","resourceId":"`+mcpUpgradeClusterID+`","done":true}`)
	case r.Method == http.MethodPost && r.URL.Path == "/v3/nodePools/"+mcpUpgradePoolID+":upgrade":
		rt.posts++
		if rt.postStatus != 0 {
			http.Error(rec, `{"message":"bad upgrade request"}`, rt.postStatus)
			break
		}
		rt.lastResID = mcpUpgradePoolID
		var body struct {
			Version string `json:"version"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		rt.poolVersion = body.Version
		_, _ = io.WriteString(rec, `{"id":"op-mcp-1","resourceId":"`+mcpUpgradePoolID+`","done":true}`)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v3/operations/"):
		resID := rt.lastResID
		if resID == "" {
			resID = mcpUpgradeClusterID
		}
		_, _ = io.WriteString(rec, `{"id":"op-mcp-1","resourceId":"`+resID+`","done":true}`)
	default:
		http.Error(rec, `{"message":"unexpected"}`, http.StatusNotFound)
	}
	return rec.Result(), nil
}

func (rt *mcpK8sUpgradeRT) postCount() int {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.posts
}

func newK8sUpgradeMCPServerWithDir(t *testing.T, rt *mcpK8sUpgradeRT, dir string) *Server {
	t.Helper()
	prev := httpretry.DefaultBase
	httpretry.DefaultBase = rt
	t.Cleanup(func() { httpretry.DefaultBase = prev })
	s := New(func(map[string]any) (*engine.Engine, error) {
		return &engine.Engine{
			Config:   config.Config{ProjectID: "proj-1", Region: "ru.AZ-1", KeyID: "mcp-key-1", Secret: "mcp-secret"},
			Auth:     breakToken{},
			StateDir: dir,
			Printer:  output.NewWithWriter(io.Discard, output.ModeText, false),
		}, nil
	}, "test")
	s.SetStateDir(dir)
	return s
}

func newK8sUpgradeMCPServer(t *testing.T, rt *mcpK8sUpgradeRT) *Server {
	t.Helper()
	return newK8sUpgradeMCPServerWithDir(t, rt, t.TempDir())
}

func decodeToolResult(t *testing.T, resp map[string]any) (map[string]any, bool) {
	t.Helper()
	res, _ := resp["result"].(map[string]any)
	isErr, _ := res["isError"].(bool)
	content, _ := res["content"].([]any)
	if len(content) == 0 {
		t.Fatalf("empty MCP tool content: %v", resp)
	}
	first, _ := content[0].(map[string]any)
	text, _ := first["text"].(string)
	var m map[string]any
	if err := json.Unmarshal([]byte(text), &m); err != nil {
		t.Fatalf("decode tool text %q: %v", text, err)
	}
	return m, isErr
}

// Stdio MCP consent: Both k8s_upgrade and k8s_nodepool_upgrade require the exact
// one-use preview_id returned to the client. Lost preview response (missing
// preview_id), bogus preview_id, or mismatched target version must all send 0 POST.
// Only confirming with the received preview_id sends exactly 1 POST.
func TestMCPStdio_K8sUpgradeRequiresDeliveredPreviewID(t *testing.T) {
	cases := []struct {
		tool           string
		idKey          string
		idVal          string
		clusterVersion string
		poolVersion    string
	}{
		{"k8s_upgrade", "cluster_id", mcpUpgradeClusterID, "v1.31.4", "v1.31.4"},
		{"k8s_nodepool_upgrade", "nodepool_id", mcpUpgradePoolID, "v1.32.1", "v1.31.4"},
	}

	for _, tc := range cases {
		t.Run(tc.tool, func(t *testing.T) {
			rt := &mcpK8sUpgradeRT{clusterVersion: tc.clusterVersion, poolVersion: tc.poolVersion}
			s := newK8sUpgradeMCPServer(t, rt)

			// Interactive pipe over stdio so we can inspect preview_id from step N
			// and simulate a dropped/lost preview before sending the confirmed call.
			inR, inW := io.Pipe()
			outR, outW := io.Pipe()
			done := make(chan error, 1)
			go func() {
				err := s.Run(inR, outW)
				_ = outW.Close()
				done <- err
			}()
			sc := bufio.NewScanner(outR)
			send := func(line string) map[string]any {
				t.Helper()
				if _, err := io.WriteString(inW, line+"\n"); err != nil {
					t.Fatalf("write stdio: %v", err)
				}
				if !sc.Scan() {
					t.Fatalf("read stdio response failed: %v", sc.Err())
				}
				var r map[string]any
				if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
					t.Fatalf("decode stdio line %q: %v", sc.Text(), err)
				}
				return r
			}

			_ = send(initLine)

			// 1. Simulate lost preview response: server generates a preview_id,
			// client never reads/uses it and blindly sends confirmed=true (no preview_id).
			r1 := send(fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":%q,"arguments":{%q:%q,"version":"v1.32.1"}}}`, tc.tool, tc.idKey, tc.idVal))
			m1, err1 := decodeToolResult(t, r1)
			if note, _ := m1["approval"].(string); !strings.Contains(note, "preview_id") || !strings.Contains(note, "same session") || !strings.Contains(note, "one-use") {
				t.Errorf("approval: %q", note)
			}
			lostPreviewID, _ := m1["preview_id"].(string)
			if !err1 || m1["status"] != "confirmation_required" || lostPreviewID == "" || rt.postCount() != 0 {
				t.Fatalf("step 1 preview: err=%v posts=%d %v", err1, rt.postCount(), m1)
			}

			// 2. Blind confirmed=true without preview_id -> 0 POST (proves lost response cannot be spent).
			r2 := send(fmt.Sprintf(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":%q,"arguments":{%q:%q,"version":"v1.32.1","confirmed":true}}}`, tc.tool, tc.idKey, tc.idVal))
			m2, err2 := decodeToolResult(t, r2)
			if !err2 || m2["status"] != "confirmation_required" || rt.postCount() != 0 {
				t.Fatalf("step 2 confirmed without preview_id: want confirmation_required and 0 POST, got err=%v posts=%d %v", err2, rt.postCount(), m2)
			}

			// 3. Stale/lost preview_id or forged preview_id -> 0 POST.
			r3 := send(fmt.Sprintf(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":%q,"arguments":{%q:%q,"version":"v1.32.1","confirmed":true,"preview_id":%q}}}`, tc.tool, tc.idKey, tc.idVal, lostPreviewID))
			m3, err3 := decodeToolResult(t, r3)
			if !err3 || m3["status"] != "confirmation_required" || rt.postCount() != 0 {
				t.Fatalf("step 3 stale preview_id: want confirmation_required and 0 POST, got err=%v posts=%d %v", err3, rt.postCount(), m3)
			}

			r4 := send(fmt.Sprintf(`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":%q,"arguments":{%q:%q,"version":"v1.32.1","confirmed":true,"preview_id":"00000000-0000-4000-8000-000000000099"}}}`, tc.tool, tc.idKey, tc.idVal))
			m4, err4 := decodeToolResult(t, r4)
			freshPreviewID, _ := m4["preview_id"].(string)
			if !err4 || m4["status"] != "confirmation_required" || freshPreviewID == "" || rt.postCount() != 0 {
				t.Fatalf("step 4 forged preview_id: want confirmation_required and 0 POST, got err=%v posts=%d %v", err4, rt.postCount(), m4)
			}

			// 4. Changed target version with freshPreviewID -> 0 POST, issues new preview_id for v1.31.8.
			r5 := send(fmt.Sprintf(`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":%q,"arguments":{%q:%q,"version":"v1.31.8","confirmed":true,"preview_id":%q}}}`, tc.tool, tc.idKey, tc.idVal, freshPreviewID))
			m5, err5 := decodeToolResult(t, r5)
			v1318PreviewID, _ := m5["preview_id"].(string)
			if !err5 || m5["status"] != "confirmation_required" || v1318PreviewID == "" || rt.postCount() != 0 {
				t.Fatalf("step 5 changed version: want confirmation_required and 0 POST, got err=%v posts=%d %v", err5, rt.postCount(), m5)
			}

			// 5. Explicit confirmed=true with actual delivered preview_id for v1.31.8 -> 1 POST!
			r6 := send(fmt.Sprintf(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":%q,"arguments":{%q:%q,"version":"v1.31.8","confirmed":true,"preview_id":%q}}}`, tc.tool, tc.idKey, tc.idVal, v1318PreviewID))
			m6, err6 := decodeToolResult(t, r6)
			if err6 || m6["status"] != "upgraded" || m6["version"] != "v1.31.8" || rt.postCount() != 1 {
				t.Fatalf("step 6 matching preview_id: want upgraded v1.31.8 and 1 POST, got err=%v posts=%d %v", err6, rt.postCount(), m6)
			}

			_ = inW.Close()
			if err := <-done; err != nil {
				t.Fatalf("stdio Run: %v", err)
			}
		})
	}
}

// HTTP MCP consent: Both k8s_upgrade and k8s_nodepool_upgrade require a session AND
// the exact one-use preview_id returned to that session. Stateless calls, lost
// responses (missing preview_id), forged preview_id, and Session A's preview_id
// presented by Session B must all send 0 POST. Only Session A presenting its own
// delivered preview_id sends 1 POST.
func TestMCPHTTP_K8sUpgradePreviewBoundToSessionAndDeliveredID(t *testing.T) {
	cases := []struct {
		tool           string
		idKey          string
		idVal          string
		clusterVersion string
		poolVersion    string
	}{
		{"k8s_upgrade", "cluster_id", mcpUpgradeClusterID, "v1.31.4", "v1.31.4"},
		{"k8s_nodepool_upgrade", "nodepool_id", mcpUpgradePoolID, "v1.32.1", "v1.31.4"},
	}

	for _, tc := range cases {
		t.Run(tc.tool, func(t *testing.T) {
			rt := &mcpK8sUpgradeRT{clusterVersion: tc.clusterVersion, poolVersion: tc.poolVersion}
			h := NewHTTPHandler(newK8sUpgradeMCPServer(t, rt), HTTPOptions{BearerToken: testToken})
			ts := httptest.NewServer(h)
			t.Cleanup(func() {
				h.Close()
				ts.Close()
			})

			openSession := func() string {
				resp := post(t, ts, initBody, nil)
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("init status %d", resp.StatusCode)
				}
				sid := resp.Header.Get(headerSessionID)
				if sid == "" {
					t.Fatal("missing Mcp-Session-Id")
				}
				return sid
			}
			callHTTP := func(sid, body string) (map[string]any, bool) {
				var hdr map[string]string
				if sid != "" {
					hdr = map[string]string{headerSessionID: sid}
				}
				resp := post(t, ts, body, hdr)
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("call status %d", resp.StatusCode)
				}
				var rpc map[string]any
				decodeBody(t, resp, &rpc)
				return decodeToolResult(t, rpc)
			}

			previewCall := fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":%q,"arguments":{%q:%q,"version":"v1.32.1"}}}`, tc.tool, tc.idKey, tc.idVal)
			confirmNoID := fmt.Sprintf(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":%q,"arguments":{%q:%q,"version":"v1.32.1","confirmed":true}}}`, tc.tool, tc.idKey, tc.idVal)
			confirmWithID := func(pid string) string {
				return fmt.Sprintf(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":%q,"arguments":{%q:%q,"version":"v1.32.1","confirmed":true,"preview_id":%q}}}`, tc.tool, tc.idKey, tc.idVal, pid)
			}

			// 1. Stateless HTTP (no Mcp-Session-Id): no preview_id issued, 0 POST.
			m, isErr := callHTTP("", previewCall)
			if note, _ := m["approval"].(string); !strings.Contains(note, "session") || strings.Contains(note, "confirmed=true") {
				t.Errorf("stateless approval: %q", note)
			}
			if !isErr || m["status"] != "confirmation_required" || m["preview_id"] != nil || rt.postCount() != 0 {
				t.Fatalf("stateless preview: err=%v posts=%d %v", isErr, rt.postCount(), m)
			}
			m, isErr = callHTTP("", confirmNoID)
			if !isErr || m["status"] != "confirmation_required" || rt.postCount() != 0 {
				t.Fatalf("stateless confirm: err=%v posts=%d %v", isErr, rt.postCount(), m)
			}

			// 2. Session A previews -> gets pidA.
			sessA := openSession()
			sessB := openSession()
			m, isErr = callHTTP(sessA, previewCall)
			if note, _ := m["approval"].(string); !strings.Contains(note, "preview_id") || !strings.Contains(note, "same session") || !strings.Contains(note, "one-use") {
				t.Errorf("approval: %q", note)
			}
			pidA, _ := m["preview_id"].(string)
			if !isErr || m["status"] != "confirmation_required" || pidA == "" || rt.postCount() != 0 {
				t.Fatalf("session A preview: err=%v posts=%d %v", isErr, rt.postCount(), m)
			}

			// 3. Session B presents Session A's preview_id -> MUST NOT execute (0 POST)
			//    and must NOT consume Session A's preview_id.
			m, isErr = callHTTP(sessB, confirmWithID(pidA))
			if !isErr || m["status"] != "confirmation_required" || rt.postCount() != 0 {
				t.Fatalf("session B with session A preview_id: want 0 POST, got err=%v posts=%d %v", isErr, rt.postCount(), m)
			}

			// 4. Session A confirms WITHOUT preview_id (simulating dropped/lost preview response) ->
			//    MUST NOT execute (0 POST), replaces old binding with a new pidA2.
			m, isErr = callHTTP(sessA, confirmNoID)
			pidA2, _ := m["preview_id"].(string)
			if !isErr || m["status"] != "confirmation_required" || pidA2 == "" || pidA2 == pidA || rt.postCount() != 0 {
				t.Fatalf("session A without preview_id: want fresh preview and 0 POST, got err=%v posts=%d %v", isErr, rt.postCount(), m)
			}

			// 5. Session A presents forged preview_id -> 0 POST.
			m, isErr = callHTTP(sessA, confirmWithID("ffffffff-ffff-4fff-8fff-ffffffffffff"))
			pidA3, _ := m["preview_id"].(string)
			if !isErr || m["status"] != "confirmation_required" || pidA3 == "" || rt.postCount() != 0 {
				t.Fatalf("session A with forged preview_id: want 0 POST, got err=%v posts=%d %v", isErr, rt.postCount(), m)
			}

			// 6. Session A confirms with its actual delivered preview_id -> succeeds with 1 POST!
			m, isErr = callHTTP(sessA, confirmWithID(pidA3))
			if isErr || m["status"] != "upgraded" || rt.postCount() != 1 {
				t.Fatalf("session A matching confirm with preview_id: want upgraded and 1 POST, got err=%v posts=%d %v", isErr, rt.postCount(), m)
			}
		})
	}
}

func TestMCPHTTP_StatelessK8sUpgradeGuidesSessionHeader(t *testing.T) {
	for _, tc := range []struct {
		name           string
		clusterVersion string
		body           string
	}{
		{
			name:           "cluster_confirm",
			clusterVersion: "v1.31.4",
			body:           `{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"k8s_upgrade","arguments":{"cluster_id":"` + mcpUpgradeClusterID + `","version":"v1.32.1","confirmed":true}}}`,
		},
		{
			name:           "nodepool_confirm",
			clusterVersion: "v1.32.1",
			body:           `{"jsonrpc":"2.0","id":12,"method":"tools/call","params":{"name":"k8s_nodepool_upgrade","arguments":{"nodepool_id":"` + mcpUpgradePoolID + `","version":"v1.32.1","confirmed":true}}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := &mcpK8sUpgradeRT{clusterVersion: tc.clusterVersion, poolVersion: "v1.31.4"}
			h := NewHTTPHandler(newK8sUpgradeMCPServer(t, rt), HTTPOptions{BearerToken: testToken})
			ts := httptest.NewServer(h)
			t.Cleanup(func() {
				h.Close()
				ts.Close()
			})

			resp := post(t, ts, tc.body, nil)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status=%d", resp.StatusCode)
			}
			var rpc map[string]any
			decodeBody(t, resp, &rpc)
			m, isErr := decodeToolResult(t, rpc)
			if !isErr || m["status"] != "confirmation_required" {
				t.Fatalf("want confirmation_required, got err=%v %v", isErr, m)
			}
			raw, _ := json.Marshal(m)
			s := string(raw)
			if !strings.Contains(s, "initialize") || !strings.Contains(s, "Mcp-Session-Id") {
				t.Fatalf("stateless response must guide client to call initialize and pass Mcp-Session-Id: %s", s)
			}
			if rt.postCount() != 0 {
				t.Fatalf("stateless HTTP calls sent %d POSTs, want 0", rt.postCount())
			}
		})
	}
}

// Local receipt disk failure on the HTTP MCP surface must NOT disclose the
// server's absolute home directory path.
func TestMCPHTTP_K8sUpgradeReceiptDiskErrorDoesNotLeakHomePath(t *testing.T) {
	const homeSentinel = "HTTP-HOME-SENTINEL-2927"
	root := t.TempDir() + "/" + homeSentinel
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	rt := &mcpK8sUpgradeRT{clusterVersion: "v1.31.4", poolVersion: "v1.31.4"}
	h := NewHTTPHandler(newK8sUpgradeMCPServerWithDir(t, rt, root), HTTPOptions{BearerToken: testToken})
	ts := httptest.NewServer(h)
	t.Cleanup(func() {
		h.Close()
		ts.Close()
	})

	initResp := post(t, ts, initBody, nil)
	sid := initResp.Header.Get(headerSessionID)
	if sid == "" {
		t.Fatal("missing session id")
	}

	// 1. Obtain valid preview_id while state dir is writable.
	prevResp := post(t, ts, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"k8s_upgrade","arguments":{"cluster_id":"`+mcpUpgradeClusterID+`","version":"v1.32.1"}}}`, map[string]string{headerSessionID: sid})
	var prevRPC map[string]any
	decodeBody(t, prevResp, &prevRPC)
	pm, _ := decodeToolResult(t, prevRPC)
	pid, _ := pm["preview_id"].(string)
	if pid == "" {
		t.Fatalf("missing preview_id: %v", pm)
	}

	// 2. Replace k8s-upgrade receipt dir path with a regular file so receipt write fails with a path error.
	intentRoot := intent.Dir(root)
	k8sDir := intentRoot + "/k8s-upgrade"
	_ = os.RemoveAll(k8sDir)
	if err := os.MkdirAll(intentRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(k8sDir, []byte("not-a-dir"), 0o600); err != nil {
		t.Fatal(err)
	}

	resp := post(t, ts, fmt.Sprintf(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"k8s_upgrade","arguments":{"cluster_id":%q,"version":"v1.32.1","confirmed":true,"preview_id":%q}}}`, mcpUpgradeClusterID, pid), map[string]string{headerSessionID: sid})
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), homeSentinel) {
		t.Fatalf("HTTP MCP response leaked server home dir sentinel %q:\n%s", homeSentinel, string(body))
	}
	if rt.postCount() != 0 {
		t.Fatalf("posts=%d, want 0", rt.postCount())
	}
}

// preview_id MUST be strictly one-use. When the first confirmed attempt
// receives a definite refusal (HTTP 400 leaving the resource unchanged and the
// transition still valid), repeating the call with the SAME already-spent
// preview_id MUST return a fresh confirmation_required (new preview_id) and
// keep POST count at 1.
func TestMCPHTTP_K8sUpgradePreviewIDOneUseAfterDefiniteRefusal(t *testing.T) {
	cases := []struct {
		tool           string
		idKey          string
		idVal          string
		clusterVersion string
		poolVersion    string
	}{
		{"k8s_upgrade", "cluster_id", mcpUpgradeClusterID, "v1.31.4", "v1.31.4"},
		{"k8s_nodepool_upgrade", "nodepool_id", mcpUpgradePoolID, "v1.32.1", "v1.31.4"},
	}

	for _, tc := range cases {
		t.Run(tc.tool, func(t *testing.T) {
			rt := &mcpK8sUpgradeRT{
				clusterVersion: tc.clusterVersion,
				poolVersion:    tc.poolVersion,
				postStatus:     http.StatusBadRequest,
			}
			h := NewHTTPHandler(newK8sUpgradeMCPServer(t, rt), HTTPOptions{BearerToken: testToken})
			ts := httptest.NewServer(h)
			t.Cleanup(func() {
				h.Close()
				ts.Close()
			})

			initResp := post(t, ts, initBody, nil)
			sid := initResp.Header.Get(headerSessionID)
			if sid == "" {
				t.Fatal("missing Mcp-Session-Id")
			}
			call := func(body string) (map[string]any, bool) {
				resp := post(t, ts, body, map[string]string{headerSessionID: sid})
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("call status %d", resp.StatusCode)
				}
				var rpc map[string]any
				decodeBody(t, resp, &rpc)
				return decodeToolResult(t, rpc)
			}

			// 1. Preview -> get one-use preview_id #1.
			m1, err1 := call(fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":%q,"arguments":{%q:%q,"version":"v1.32.1"}}}`, tc.tool, tc.idKey, tc.idVal))
			pid1, _ := m1["preview_id"].(string)
			if !err1 || m1["status"] != "confirmation_required" || pid1 == "" || rt.postCount() != 0 {
				t.Fatalf("step 1 preview: err=%v posts=%d %v", err1, rt.postCount(), m1)
			}

			// 2. First confirmed call with pid1 -> definite HTTP 400 refusal (1 POST, resource unchanged, receipt cleared).
			confirm1 := fmt.Sprintf(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":%q,"arguments":{%q:%q,"version":"v1.32.1","confirmed":true,"preview_id":%q}}}`, tc.tool, tc.idKey, tc.idVal, pid1)
			m2, err2 := call(confirm1)
			if !err2 || m2["status"] == "confirmation_required" || rt.postCount() != 1 {
				t.Fatalf("step 2 definite refusal: want API refusal and 1 POST, got err=%v posts=%d %v", err2, rt.postCount(), m2)
			}

			// 3. Replaying the SAME spent pid1 MUST return a fresh confirmation_required with a new preview_id and STILL 1 POST!
			rt.mu.Lock()
			rt.postStatus = 0
			rt.mu.Unlock()
			m3, err3 := call(confirm1)
			pid2, _ := m3["preview_id"].(string)
			if !err3 || m3["status"] != "confirmation_required" || pid2 == "" || pid2 == pid1 || rt.postCount() != 1 {
				t.Fatalf("step 3 replay of spent preview_id: want fresh confirmation_required (new preview_id) and posts=1, got err=%v posts=%d pid1=%q pid2=%q %v",
					err3, rt.postCount(), pid1, pid2, m3)
			}
		})
	}
}
