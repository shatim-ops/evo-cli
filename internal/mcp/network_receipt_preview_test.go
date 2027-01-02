// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

const (
	mcpNetProject = "00000000-0000-4000-8000-0000000000a1"
	mcpNetZone    = "00000000-0000-4000-8000-0000000000b1"
	mcpNetVPC     = "00000000-0000-4000-8000-0000000000c1"
	mcpNetVIP     = "00000000-0000-4000-8000-0000000000d1"
	mcpNetAZ      = "00000000-0000-4000-8000-0000000000e1"
	mcpNetOpID    = "00000000-0000-4000-8000-0000000000f1"
	mcpNetResID   = "00000000-0000-4000-8000-000000000099"
)

type mcpNetworkTestAPI struct {
	posts       atomic.Int32
	listLive    atomic.Bool
	opDone      atomic.Bool
	postCounter atomic.Int32
}

func (a *mcpNetworkTestAPI) RoundTrip(req *http.Request) (*http.Response, error) {
	out := httptest.NewRecorder()
	out.Header().Set("Content-Type", "application/json")
	path := req.URL.Path
	switch {
	case req.Method == http.MethodPost && path == "/v1/publicRecordsSole":
		a.posts.Add(1)
		a.postCounter.Add(1)
		fmt.Fprintf(out, `{"id":%q}`, mcpNetOpID)
	case req.Method == http.MethodPost && strings.HasSuffix(path, "/routes/static"):
		a.posts.Add(1)
		a.postCounter.Add(1)
		fmt.Fprintf(out, `{"id":%q}`, mcpNetOpID)
	case req.Method == http.MethodPost && path == "/api/v1/nat-gateways":
		a.posts.Add(1)
		a.postCounter.Add(1)
		fmt.Fprintf(out, `{"id":%q,"name":"nat-mcp","status":"CREATING","nat_type":%q,"availability_zone":{"id":%q,"name":"ru.AZ-1"}}`, mcpNetResID, provision.NATTypePublicSNAT, mcpNetAZ)
	case strings.HasPrefix(path, "/v1/operations/") || strings.HasPrefix(path, "/v1/vpcs/operations/"):
		fmt.Fprintf(out, `{"id":%q,"done":%v,"resource_id":%q}`, mcpNetOpID, a.opDone.Load(), mcpNetResID)
	case path == "/v1/publicZones":
		fmt.Fprintf(out, `{"zones":[{"id":%q,"domain":"east.example.","projectId":%q}]}`, mcpNetZone, mcpNetProject)
	case path == "/v1/privateZones":
		_, _ = io.WriteString(out, `{"zones":[]}`)
	case path == "/v1/publicRecordsSole":
		if a.listLive.Load() {
			fmt.Fprintf(out, `{"records":[{"id":%q,"name":"www.east.example.","type":"A","values":["192.0.2.10"]}]}`, mcpNetResID)
		} else {
			_, _ = io.WriteString(out, `{"records":[]}`)
		}
	case path == "/v1/vpcs/"+mcpNetVPC:
		fmt.Fprintf(out, `{"id":%q,"projectId":%q}`, mcpNetVPC, mcpNetProject)
	case strings.HasSuffix(path, "/routes/static"):
		if a.listLive.Load() {
			fmt.Fprintf(out, `{"routes":[{"id":%q,"subnet":"192.0.2.0/24","state":"ACTIVE"}]}`, mcpNetResID)
		} else {
			_, _ = io.WriteString(out, `{"routes":[]}`)
		}
	case path == "/api/v1/nat-gateways":
		if a.listLive.Load() {
			fmt.Fprintf(out, `{"items":[{"id":%q,"name":"nat-mcp","status":"created","nat_type":%q,"availability_zone":{"id":%q,"name":"ru.AZ-1"}}],"total":1}`, mcpNetResID, provision.NATTypePublicSNAT, mcpNetAZ)
		} else {
			_, _ = io.WriteString(out, `{"items":[],"total":0}`)
		}
	default:
		out.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(out, `{"message":"not found"}`)
	}
	return out.Result(), nil
}

func newMCPNetworkServer(t *testing.T, api http.RoundTripper) (*Server, string) {
	t.Helper()
	t.Setenv(config.EnvConfigDir, t.TempDir())
	old := httpretry.DefaultBase
	httpretry.DefaultBase = api
	t.Cleanup(func() { httpretry.DefaultBase = old })

	root := t.TempDir()
	cloud := provision.NewCloudRuAdapter(&http.Client{Transport: api}, "")
	cloud.SetToken("fixture-test-token")
	s := New(func(map[string]any) (*engine.Engine, error) {
		var buf bytes.Buffer
		return &engine.Engine{
			Config:   config.Config{ProjectID: mcpNetProject, KeyID: "fixture-key", Secret: "fixture-secret"},
			StateDir: root,
			Auth:     breakToken{},
			Cloud:    cloud,
			Printer:  output.NewWithWriter(&buf, output.ModeText, false),
			Timings:  engine.Timings{VMPollInterval: time.Millisecond, VMPollTimeout: 20 * time.Millisecond},
		}, nil
	}, "test")
	s.SetStateDir(root)
	return s, root
}

func callMCPTool(t *testing.T, s *Server, name string, args map[string]any) (body map[string]any, rawText string, isErr bool) {
	t.Helper()
	reqBytes, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      name,
			"arguments": args,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	rpc := roundTrip(t, s, string(reqBytes))
	res, ok := rpc["result"].(map[string]any)
	if !ok {
		t.Fatalf("tools/call %s missing result: %v", name, rpc)
	}
	isErr, _ = res["isError"].(bool)
	content, _ := res["content"].([]any)
	if len(content) == 0 {
		t.Fatalf("tools/call %s empty content: %v", name, rpc)
	}
	item, _ := content[0].(map[string]any)
	rawText, _ = item["text"].(string)
	_ = json.Unmarshal([]byte(rawText), &body)
	return body, rawText, isErr
}

func snapshotDirHashes(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	if _, err := os.Stat(root); os.IsNotExist(err) {
		return out
	}
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == root {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if d.IsDir() {
			out[rel+"/"] = "dir"
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(data)
		out[rel] = hex.EncodeToString(sum[:])
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func assertHashesUnchanged(t *testing.T, label string, before, after map[string]string) {
	t.Helper()
	var bk, ak []string
	for k := range before {
		bk = append(bk, k)
	}
	for k := range after {
		ak = append(ak, k)
	}
	slices.Sort(bk)
	slices.Sort(ak)
	if !slices.Equal(bk, ak) {
		t.Fatalf("%s: directory entries changed:\nbefore=%v\nafter =%v", label, bk, ak)
	}
	for _, k := range bk {
		if before[k] != after[k] {
			t.Fatalf("%s: file %q digest changed: before=%s after=%s", label, k, before[k], after[k])
		}
	}
}

// Unconfirmed MCP preview calls (both with confirmed omitted and with
// confirmed=false) for dns_record_create, vpc_route_create, and snat_create
// must never delete made/ receipts, write observed/ receipts, or create lock
// files when an active create receipt is on disk.
func TestMCP_NetworkCreatePreviewPreservesCreateReceipts(t *testing.T) {
	cases := []struct {
		name string
		tool string
		args map[string]any
	}{
		{
			name: "dns_record_create",
			tool: "dns_record_create",
			args: map[string]any{"zone_id": mcpNetZone, "type": "public", "name": "www", "record_type": "A", "value": "192.0.2.10"},
		},
		{
			name: "vpc_route_create",
			tool: "vpc_route_create",
			args: map[string]any{"vpc_id": mcpNetVPC, "subnet": "192.0.2.0/24", "next_hop_vip_id": mcpNetVIP},
		},
		{
			name: "snat_create",
			tool: "snat_create",
			args: map[string]any{"name": "nat-mcp", "availability_zone_id": mcpNetAZ},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api := &mcpNetworkTestAPI{}
			s, root := newMCPNetworkServer(t, api)

			// Seed an authentic active create receipt via one confirmed call while the resource is still creating.
			seedArgs := maps.Clone(tc.args)
			if tl, _ := s.reg.Lookup(tc.tool); tl.Decl.BindsPreview() {
				preview, _, _ := callMCPTool(t, s, tc.tool, tc.args)
				seedArgs["preview_id"] = preview["preview_id"]
			}
			seedArgs["confirmed"] = true
			_, seedText, seedErr := callMCPTool(t, s, tc.tool, seedArgs)
			if seedErr || api.posts.Load() != 1 {
				t.Fatalf("seed %s failed: isErr=%v posts=%d text=%s", tc.tool, seedErr, api.posts.Load(), seedText)
			}
			madeFiles, err := filepath.Glob(filepath.Join(tools.MadeDir(root), "*.json"))
			if err != nil || len(madeFiles) != 1 {
				t.Fatalf("expected 1 active made receipt after seed, got %v (err=%v)", madeFiles, err)
			}

			// Now the cloud list shows the resource as live/active.
			api.listLive.Store(true)
			intentsDir := intent.Dir(root)
			before := snapshotDirHashes(t, intentsDir)

			// 1. Unconfirmed MCP call with confirmed omitted.
			body, text, isErr := callMCPTool(t, s, tc.tool, maps.Clone(tc.args))
			if !isErr || body["existing_id"] != mcpNetResID || api.posts.Load() != 1 {
				t.Fatalf("%s preview (omitted): isErr=%v posts=%d text=%s", tc.tool, isErr, api.posts.Load(), text)
			}
			assertHashesUnchanged(t, tc.name+"/mcp-omitted", before, snapshotDirHashes(t, intentsDir))
			if _, err := os.Stat(filepath.Join(intentsDir, "observed")); !os.IsNotExist(err) {
				t.Fatalf("%s preview (omitted): observed/ must not exist", tc.name)
			}

			// 2. Unconfirmed MCP call with confirmed=false.
			argsFalse := maps.Clone(tc.args)
			argsFalse["confirmed"] = false
			body, text, isErr = callMCPTool(t, s, tc.tool, argsFalse)
			if !isErr || body["existing_id"] != mcpNetResID || api.posts.Load() != 1 {
				t.Fatalf("%s preview (confirmed=false): isErr=%v posts=%d text=%s", tc.tool, isErr, api.posts.Load(), text)
			}
			assertHashesUnchanged(t, tc.name+"/mcp-false", before, snapshotDirHashes(t, intentsDir))
			if _, err := os.Stat(filepath.Join(intentsDir, "observed")); !os.IsNotExist(err) {
				t.Fatalf("%s preview (confirmed=false): observed/ must not exist", tc.name)
			}

			// 3. Control: confirmed=true still settles the active receipt (retires made/ and, for SNAT, writes observed/).
			argsConfirmed := maps.Clone(tc.args)
			argsConfirmed["confirmed"] = true
			body, text, isErr = callMCPTool(t, s, tc.tool, argsConfirmed)
			if !isErr || body["existing_id"] != mcpNetResID || api.posts.Load() != 1 {
				t.Fatalf("%s confirmed control: isErr=%v posts=%d text=%s", tc.tool, isErr, api.posts.Load(), text)
			}
			afterMade, err := filepath.Glob(filepath.Join(tools.MadeDir(root), "*.json"))
			if err != nil || len(afterMade) != 0 {
				t.Fatalf("%s confirmed control should retire made receipt, got %v (err=%v)", tc.tool, afterMade, err)
			}
			if tc.tool == "snat_create" {
				obsEntries, err := os.ReadDir(filepath.Join(intentsDir, "observed"))
				if err != nil || len(obsEntries) != 1 {
					t.Fatalf("snat_create confirmed control should write observed/, err=%v entries=%v", err, obsEntries)
				}
			}
		})
	}
}

func TestHTTPStatelessBoundCreateRequiresSession(t *testing.T) {
	api := &mcpNetworkTestAPI{}
	server, _ := newMCPNetworkServer(t, api)
	h := NewHTTPHandler(server, HTTPOptions{BearerToken: testToken})
	defer h.Close()
	ts := httptest.NewServer(h)
	defer ts.Close()
	for _, confirmed := range []bool{false, true} {
		req := fmt.Sprintf(`{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"snat_create","arguments":{"name":"nat-mcp","availability_zone_id":%q,"confirmed":%t}}}`, mcpNetAZ, confirmed)
		resp := post(t, ts, req, nil)
		var rpc map[string]any
		decodeBody(t, resp, &rpc)
		body, failed := decodeToolResult(t, rpc)
		if !failed || body["status"] != "confirmation_required" || api.posts.Load() != 0 || body["preview_id"] != nil {
			t.Fatal(body)
		}
		if confirmed && !strings.Contains(fmt.Sprint(body["hint"]), "Mcp-Session-Id") {
			t.Fatal(body)
		}
	}
}
