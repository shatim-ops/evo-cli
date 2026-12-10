// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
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
	posts          int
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
		var body struct {
			Version string `json:"version"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		rt.clusterVersion = body.Version
		_, _ = io.WriteString(rec, `{"id":"op-mcp-1","resourceId":"`+mcpUpgradeClusterID+`","done":true}`)
	case r.Method == http.MethodPost && r.URL.Path == "/v3/nodePools/"+mcpUpgradePoolID+":upgrade":
		rt.posts++
		var body struct {
			Version string `json:"version"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		rt.poolVersion = body.Version
		_, _ = io.WriteString(rec, `{"id":"op-mcp-1","resourceId":"`+mcpUpgradePoolID+`","done":true}`)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v3/operations/"):
		_, _ = io.WriteString(rec, `{"id":"op-mcp-1","done":true}`)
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

func newK8sUpgradeMCPServer(t *testing.T, rt *mcpK8sUpgradeRT) *Server {
	t.Helper()
	prev := httpretry.DefaultBase
	httpretry.DefaultBase = rt
	t.Cleanup(func() { httpretry.DefaultBase = prev })
	dir := t.TempDir()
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

func TestMCPStdio_K8sUpgradeRequiresPreviewOfSameTransition(t *testing.T) {
	rt := &mcpK8sUpgradeRT{clusterVersion: "v1.31.4", poolVersion: "v1.31.4"}
	s := newK8sUpgradeMCPServer(t, rt)

	// 1. First confirmed=true without prior preview -> confirmation_required, 0 POST.
	// 2. Changed target version with confirmed=true -> confirmation_required, 0 POST.
	// 3. Matching target version after preview -> upgraded, 1 POST.
	reqs := strings.Join([]string{
		initLine,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"k8s_upgrade","arguments":{"cluster_id":"` + mcpUpgradeClusterID + `","version":"v1.32.1","confirmed":true}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"k8s_upgrade","arguments":{"cluster_id":"` + mcpUpgradeClusterID + `","version":"v1.31.8","confirmed":true}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"k8s_upgrade","arguments":{"cluster_id":"` + mcpUpgradeClusterID + `","version":"v1.31.8","confirmed":true}}}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := s.Run(strings.NewReader(reqs), &out); err != nil {
		t.Fatalf("stdio Run: %v", err)
	}
	sc := bufio.NewScanner(&out)
	var responses []map[string]any
	for sc.Scan() {
		var r map[string]any
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			t.Fatalf("decode line %q: %v", sc.Text(), err)
		}
		responses = append(responses, r)
	}
	if len(responses) != 4 {
		t.Fatalf("got %d responses, want 4", len(responses))
	}
	m2, err2 := decodeToolResult(t, responses[1])
	if !err2 || m2["status"] != "confirmation_required" {
		t.Fatalf("first blind confirmed=true: want confirmation_required, got err=%v %v", err2, m2)
	}
	m3, err3 := decodeToolResult(t, responses[2])
	if !err3 || m3["status"] != "confirmation_required" {
		t.Fatalf("changed target confirmed=true: want confirmation_required, got err=%v %v", err3, m3)
	}
	m4, err4 := decodeToolResult(t, responses[3])
	if err4 || m4["status"] != "upgraded" || m4["version"] != "v1.31.8" {
		t.Fatalf("matching confirmed=true after preview: want upgraded v1.31.8, got err=%v %v", err4, m4)
	}
	if rt.postCount() != 1 {
		t.Fatalf("posts=%d, want exactly 1", rt.postCount())
	}
}

func TestMCPHTTP_K8sUpgradePreviewBoundToSession(t *testing.T) {
	rt := &mcpK8sUpgradeRT{clusterVersion: "v1.32.1", poolVersion: "v1.31.4"}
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

	previewCall := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"k8s_nodepool_upgrade","arguments":{"nodepool_id":"` + mcpUpgradePoolID + `","version":"v1.32.1"}}}`
	confirmCall := `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"k8s_nodepool_upgrade","arguments":{"nodepool_id":"` + mcpUpgradePoolID + `","version":"v1.32.1","confirmed":true}}}`

	// 1. Stateless HTTP (no Mcp-Session-Id): preview + confirm across requests must NOT execute (0 POST).
	m, isErr := callHTTP("", previewCall)
	if !isErr || m["status"] != "confirmation_required" || rt.postCount() != 0 {
		t.Fatalf("stateless preview: err=%v posts=%d %v", isErr, rt.postCount(), m)
	}
	m, isErr = callHTTP("", confirmCall)
	if !isErr || m["status"] != "confirmation_required" || rt.postCount() != 0 {
		t.Fatalf("stateless confirm must not execute without a session: err=%v posts=%d %v", isErr, rt.postCount(), m)
	}

	// 2. Session A previews; Session B confirms -> MUST NOT execute (0 POST).
	sessA := openSession()
	sessB := openSession()
	m, isErr = callHTTP(sessA, previewCall)
	if !isErr || m["status"] != "confirmation_required" || rt.postCount() != 0 {
		t.Fatalf("session A preview: err=%v posts=%d %v", isErr, rt.postCount(), m)
	}
	m, isErr = callHTTP(sessB, confirmCall)
	if !isErr || m["status"] != "confirmation_required" || rt.postCount() != 0 {
		t.Fatalf("session B confirm must not spend session A preview: err=%v posts=%d %v", isErr, rt.postCount(), m)
	}

	// 3. Session A confirms the same transition -> succeeds with 1 POST.
	m, isErr = callHTTP(sessA, confirmCall)
	if isErr || m["status"] != "upgraded" || rt.postCount() != 1 {
		t.Fatalf("session A matching confirm: want upgraded and 1 POST, got err=%v posts=%d %v", isErr, rt.postCount(), m)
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
