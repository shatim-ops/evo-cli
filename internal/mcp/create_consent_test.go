// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const consentResourceID = "00000000-0000-4000-8000-000000000012"

func consentServer(t *testing.T, reply func(*http.Request) string) *Server {
	t.Helper()
	prior := httpretry.DefaultBase
	t.Cleanup(func() { httpretry.DefaultBase = prior })
	httpretry.DefaultBase = roundTripper(func(req *http.Request) (*http.Response, error) {
		body := reply(req)
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})
	dir := t.TempDir()
	s := New(func(map[string]any) (*engine.Engine, error) {
		return &engine.Engine{Config: config.Config{ProjectID: consentResourceID, KeyID: "fixture-key", Secret: "fixture-secret"}, StateDir: dir, Auth: breakToken{}, Cloud: provision.NewCloudRuAdapter(&http.Client{Transport: httpretry.DefaultBase}, "")}, nil
	}, "preview-test")
	s.SetStateDir(dir)
	return s
}

func consentCall(t *testing.T, s *Server, name string, args map[string]any, wantErr bool) map[string]any {
	t.Helper()
	req, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
	if err != nil {
		t.Fatal(err)
	}
	resp := roundTrip(t, s, string(req))
	result, _ := resp["result"].(map[string]any)
	content, _ := result["content"].([]any)
	failed, _ := result["isError"].(bool)
	if failed != wantErr || len(content) == 0 {
		t.Fatalf("%s unexpected result %v", name, resp)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(content[0].(map[string]any)["text"].(string)), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestLBCreateBindsPlacement(t *testing.T) {
	for _, change := range []string{"unchanged", "zone", "subnet", "vpc", "missing", "arguments"} {
		t.Run(change, func(t *testing.T) {
			zone, subnet, vpc := "zone-a", "subnet-a", "vpc-a"
			posts := 0
			s := consentServer(t, func(req *http.Request) string {
				if req.Method == "POST" {
					posts++
					if req.URL.Path != "/v2/networkLoadBalancers" {
						t.Errorf("unexpected write %s", req.URL.Path)
					}
					return `{"id":"00000000-0000-4000-8000-000000000013","resource_id":"00000000-0000-4000-8000-000000000014"}`
				}
				switch req.URL.Path {
				case "/v2/networkLoadBalancers":
					return `{"balancers":[]}`
				case "/v2/targetGroups/" + consentResourceID:
					return fmt.Sprintf(`{"id":%q,"name":"tg","vpc_id":%q,"target_vms":[{"zone_id":%q}]}`, consentResourceID, vpc, zone)
				case "/api/v1/availability-zones":
					return fmt.Sprintf(`{"items":[{"id":%q,"name":%q}]}`, zone, zone)
				case "/api/v1/subnets":
					return fmt.Sprintf(`{"items":[{"id":%q,"name":"default","default":true,"vpc_id":%q,"availability_zone":{"id":%q,"name":%q}}]}`, subnet, vpc, zone, zone)
				case "/v1/vpcs/" + vpc:
					return fmt.Sprintf(`{"id":%q,"name":"net"}`, vpc)
				case "/v2/networkLoadBalancers/00000000-0000-4000-8000-000000000014":
					return `{"id":"00000000-0000-4000-8000-000000000014","name":"evo-lb","status":"RUNNING"}`
				case "/v1/vpcs":
					return `{"vpcs":[]}`
				}
				t.Errorf("unexpected read %s", req.URL.Path)
				return `{}`
			})
			args := map[string]any{"name": "evo-lb", "target_group_id": consentResourceID, "port": 80}
			preview := consentCall(t, s, "lb_create", args, true)
			id, _ := preview["preview_id"].(string)
			if id == "" || preview["status"] != "confirmation_required" || posts != 0 {
				t.Fatalf("preview=%v posts=%d", preview, posts)
			}
			args["confirmed"], args["preview_id"] = true, id
			switch change {
			case "zone":
				zone = "zone-b"
			case "subnet":
				subnet = "subnet-b"
			case "vpc":
				vpc = "vpc-b"
			case "missing":
				delete(args, "preview_id")
			case "arguments":
				args["port"] = 81
			}
			result := consentCall(t, s, "lb_create", args, change != "unchanged")
			if change == "unchanged" {
				if posts != 1 || result["status"] != "creating" {
					t.Fatalf("result=%v posts=%d", result, posts)
				}
			} else if posts != 0 || result["status"] != "confirmation_required" || result["reason"] != "CONFIRMATION_REQUIRED" || result["preview_id"] == nil || result["preview_id"] == id {
				t.Fatalf("changed result=%v posts=%d", result, posts)
			}
		})
	}
}

func TestKubeconfigTokenConsent(t *testing.T) {
	for _, mode := range []string{"stdio", "http", "read-only", "http-export"} {
		t.Run(mode, func(t *testing.T) {
			exchanges := 0
			s := consentServer(t, func(req *http.Request) string {
				if req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/clusters/"+consentResourceID) {
					return `{"id":"` + consentResourceID + `","project_id":"` + consentResourceID + `"}`
				}
				if strings.Contains(req.URL.Path, ":getKubeConfig") {
					cfg := base64.StdEncoding.EncodeToString([]byte("apiVersion: v1\nkind: Config\nusers:\n- name: c\n  user:\n    exec:\n      command: cloudlogin\n      args:\n      - --iam-url=https://id.cloud.ru/auth/system/openid/token\n"))
					return `{"config":"` + cfg + `"}`
				}
				if strings.HasSuffix(req.URL.Path, "/openid/token") {
					exchanges++
					return `{"id_token":"fixture-oidc-consent"}`
				}
				t.Errorf("unexpected request %s", req.URL.Path)
				return `{}`
			})
			if mode == "read-only" {
				s.SetReadOnly()
			}
			if strings.HasPrefix(mode, "http") {
				s.restrictForHTTP(mode == "http-export")
			}
			args := map[string]any{"cluster_id": consentResourceID, "embed_token": false}
			if raw := consentCall(t, s, "k8s_kubeconfig", args, false); raw["kubeconfig"] == nil || exchanges != 0 {
				t.Fatalf("raw=%v exchanges=%d", raw, exchanges)
			}
			delete(args, "embed_token")
			blocked := mode == "http" || mode == "read-only"
			for _, confirmed := range []bool{false, true} {
				if confirmed {
					args["confirmed"] = true
					args["embed_token"] = true
				}
				out := consentCall(t, s, "k8s_kubeconfig", args, blocked || !confirmed)
				if blocked {
					if exchanges != 0 || !strings.Contains(fmt.Sprint(out["error"]), "embedded token is disabled") {
						t.Fatalf("H6=%v exchanges=%d", out, exchanges)
					}
				} else if !confirmed {
					if exchanges != 0 || out["status"] != "confirmation_required" || out["reason"] != "CONFIRMATION_REQUIRED" || !strings.Contains(fmt.Sprint(out["message"]), "OIDC") {
						t.Fatalf("preview=%v exchanges=%d", out, exchanges)
					}
				} else if exchanges != 1 || !strings.Contains(fmt.Sprint(out["kubeconfig"]), "fixture-oidc-consent") {
					t.Fatalf("embedded token missing, exchanges=%d", exchanges)
				}
			}
		})
	}
}

// approveCreate performs a real preview on the same transport. Progress
// notifications belong to the execution request alone.
func approveCreate(t *testing.T, raw string, send func(string) map[string]any) string {
	t.Helper()
	var msg map[string]any
	if err := json.Unmarshal([]byte(raw), &msg); err != nil {
		t.Fatal(err)
	}
	params := msg["params"].(map[string]any)
	args := params["arguments"].(map[string]any)
	delete(args, "confirmed")
	meta := params["_meta"]
	delete(params, "_meta")
	preview, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	rpc := send(string(preview))
	res, _ := rpc["result"].(map[string]any)
	blocks, _ := res["content"].([]any)
	if len(blocks) != 1 {
		t.Fatalf("expected preview, got %v", rpc)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(blocks[0].(map[string]any)["text"].(string)), &out); err != nil || out["status"] != "confirmation_required" || out["preview_id"] == nil {
		t.Fatalf("missing approval ID: %v", out)
	}
	args["confirmed"] = true
	args["preview_id"] = out["preview_id"]
	if meta != nil {
		params["_meta"] = meta
	}
	approved, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	return string(approved)
}

func approveStdio(t *testing.T, s *Server, raw string) string {
	t.Helper()
	return approveCreate(t, raw, func(body string) map[string]any { return roundTrip(t, s, body) })
}

func approveHTTP(t *testing.T, ts *httptest.Server, sid, raw string) string {
	t.Helper()
	return approveCreate(t, raw, func(body string) map[string]any {
		var msg map[string]any
		decodeBody(t, post(t, ts, body, map[string]string{headerSessionID: sid}), &msg)
		return msg
	})
}

func approveRecorder(t *testing.T, h http.Handler, raw string) (string, string) {
	t.Helper()
	sid := ""
	postJSON := func(body string) map[string]any {
		r := httptest.NewRequest(http.MethodPost, "http://localhost/mcp", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		if sid != "" {
			r.Header.Set(headerSessionID, sid)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if sid == "" {
			sid = w.Header().Get(headerSessionID)
		}
		var msg map[string]any
		if json.Unmarshal(w.Body.Bytes(), &msg) != nil {
			t.Fatalf("invalid HTTP response: %s", w.Body)
		}
		return msg
	}
	postJSON(initLine)
	return approveCreate(t, raw, postJSON), sid
}
