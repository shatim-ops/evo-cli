// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package testrules

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/auth"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/mcp"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

const vmAccessPublicKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAqpH6CquGwydHHTrIDK/mcZXCUnNqEnugLa3ugpoznp"

// Count every attempt to write, including a rejected floating IP reservation.
type vmAccessHTTPCloud struct {
	accessTransport
	writes int
}

func (f *vmAccessHTTPCloud) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		f.writes++
	}
	return f.accessTransport.RoundTrip(req)
}

type vmAccessToken struct{}

func (vmAccessToken) Token(context.Context) (auth.Token, error) {
	return auth.Token{Value: "fixture"}, nil
}

// The HTTP access requirement also holds with project limits or secret export.
// Capture the actual cloud request, the raw SSE stream, the decoded JSON-RPC
// events and the HTTP log independently.
func TestVMAccessHTTP(t *testing.T) {
	const projectID = "00000000-0000-4000-8000-000000000007"
	for _, tc := range []struct{ export, bounded bool }{
		{}, {export: true}, {bounded: true}, {export: true, bounded: true},
	} {
		t.Run(fmt.Sprintf("export=%t/bounded=%t", tc.export, tc.bounded), func(t *testing.T) {
			root := t.TempDir()
			t.Chdir(root)
			t.Setenv(config.EnvConfigDir, filepath.Join(root, "config"))
			var oracle, log bytes.Buffer
			cloud := &vmAccessHTTPCloud{accessTransport: accessTransport{scenario: "http", oracle: &oracle}}
			prevBase := httpretry.DefaultBase
			httpretry.DefaultBase = cloud
			t.Cleanup(func() { httpretry.DefaultBase = prevBase })
			adapter := provision.NewCloudRuAdapter(&http.Client{Transport: cloud}, "https://example.invalid")
			srv := mcp.New(func(map[string]any) (*engine.Engine, error) {
				return &engine.Engine{
					Config: config.Config{
						ProjectID: projectID,
						Region:    accessZone, ImageID: accessImage,
						KeyID: "fixture-key", Secret: "fixture-secret",
					},
					Auth: vmAccessToken{}, Cloud: adapter, StateDir: root,
					Printer: output.NewWithWriter(io.Discard, output.ModeJSON, false),
					Timings: engine.Timings{VMPollInterval: time.Millisecond},
				}, nil
			}, "test")
			srv.SetStateDir(root)
			if tc.bounded {
				srv.SetProjectPolicy(projectscope.New([]string{projectID}))
			}
			handler := mcp.NewHTTPHandler(srv, mcp.HTTPOptions{AllowSecretExport: tc.export, Logger: slog.New(slog.NewJSONHandler(&log, nil))})
			defer handler.Close()
			const invalidKey = "invalid-public-key-fixture"
			for _, key := range []string{"", invalidKey, vmAccessPublicKey} {
				log.Reset()
				args := map[string]any{"name": "web", "confirmed": true}
				owner := key == vmAccessPublicKey
				if key != "" {
					args["image_metadata"] = map[string]string{"public_key": key}
				}
				if owner {
					args["no_public_ip"] = true
				}
				sid := ""
				if owner {
					send := func(body []byte) *httptest.ResponseRecorder {
						r := httptest.NewRequest(http.MethodPost, "http://localhost/mcp", bytes.NewReader(body))
						r.Header.Set("Content-Type", "application/json")
						if sid != "" {
							r.Header.Set("Mcp-Session-Id", sid)
						}
						w := httptest.NewRecorder()
						handler.ServeHTTP(w, r)
						return w
					}
					sid = send([]byte(`{"jsonrpc":"2.0","id":8,"method":"initialize","params":{}}`)).Header().Get("Mcp-Session-Id")
					delete(args, "confirmed")
					raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 9, "method": "tools/call", "params": map[string]any{"name": "provision", "arguments": args}})
					args["preview_id"] = vmApprovalID(t, send(raw).Body.Bytes())
					args["confirmed"] = true
				}
				params := map[string]any{"name": "provision", "arguments": args, "_meta": map[string]string{"progressToken": "create"}}
				rpc, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": params})
				if err != nil {
					t.Fatal(err)
				}
				r := httptest.NewRequest(http.MethodPost, "http://localhost/mcp", bytes.NewReader(rpc))
				if sid != "" {
					r.Header.Set("Mcp-Session-Id", sid)
				}
				r.Header.Set("Accept", "application/json, text/event-stream")
				r.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, r)
				if w.Code != http.StatusOK || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/event-stream") {
					t.Fatalf("invalid HTTP response: %d", w.Code)
				}
				var answer struct {
					IsError bool `json:"isError"`
					Content []struct {
						Text string `json:"text"`
					} `json:"content"`
				}
				var password string
				if owner && (json.Unmarshal(oracle.Bytes(), &password) != nil || password == "") {
					t.Fatal("missing password in VM request")
				}
				progress := 0
				for line := range strings.SplitSeq(w.Body.String(), "\n") {
					data, ok := strings.CutPrefix(line, "data: ")
					if !ok {
						continue
					}
					var event struct {
						ID     int
						Result json.RawMessage
					}
					if err := json.Unmarshal([]byte(data), &event); err != nil {
						t.Fatal(err)
					}
					if event.ID == 1 && json.Unmarshal(event.Result, &answer) != nil {
						t.Fatal("invalid JSON-RPC result")
					}
					if owner {
						var decoded map[string]any
						if err := json.Unmarshal([]byte(data), &decoded); err != nil {
							t.Fatal(err)
						}
						if checkVMAccessEvent(t, "MCP HTTP", decoded, password, "create") {
							progress++
						}
					}
				}
				if len(answer.Content) != 1 {
					t.Fatal("missing tool result")
				}
				var result map[string]any
				if err := json.Unmarshal([]byte(answer.Content[0].Text), &result); err != nil {
					t.Fatal(err)
				}
				if !owner {
					hint, _ := result["hint"].(string)
					if !answer.IsError || result["reason"] != "CONFIG_INVALID" || !strings.Contains(hint, "image_metadata") || cloud.writes != 0 || oracle.Len() != 0 {
						t.Fatal("unusable login reached a cloud write or returned the wrong error")
					}
					if key == invalidKey && (strings.Contains(w.Body.String(), key) || strings.Contains(log.String(), key)) {
						t.Error("invalid public key was echoed in HTTP output")
					}
				} else {
					if answer.IsError || result["vm_id"] != accessVM || progress == 0 || cloud.writes != 1 || result["access_file"] != nil {
						t.Fatalf("missing SSH result or progress, cloud writes %d, reason %v", cloud.writes, result["reason"])
					}
					checkVMAccessText(t, "MCP HTTP response", w.Body.String(), password)
					checkVMAccessText(t, "MCP HTTP log", log.String(), password)
					if !strings.Contains(log.String(), `"tool":"provision"`) {
						t.Error("HTTP log omitted the provision call")
					}
				}
				if _, err := os.Stat(filepath.Join(config.Dir(), "vm-access")); !os.IsNotExist(err) {
					t.Fatal("HTTP created a password directory")
				}
			}
		})
	}
}

func callHTTPMCPTool(t *testing.T, handler http.Handler, tool string, args map[string]any, token string) (string, bool, map[string]any, int, string) {
	t.Helper()
	params := map[string]any{"name": tool, "arguments": args}
	if token != "" {
		params["_meta"] = map[string]string{"progressToken": token}
	}
	rpc, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": params})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "http://localhost/mcp", bytes.NewReader(rpc))
	r.Header.Set("Accept", "application/json, text/event-stream")
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != http.StatusOK || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/event-stream") {
		t.Fatalf("%s invalid HTTP response: %d", tool, w.Code)
	}
	var answer struct {
		IsError bool `json:"isError"`
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	progress := 0
	for line := range strings.SplitSeq(w.Body.String(), "\n") {
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		var event map[string]any
		if err := json.Unmarshal([]byte(data), &event); err != nil {
			t.Fatal(err)
		}
		if event["method"] == "notifications/progress" {
			progress++
		}
		if event["id"] == float64(1) {
			raw, _ := json.Marshal(event["result"])
			if err := json.Unmarshal(raw, &answer); err != nil {
				t.Fatal(err)
			}
		}
	}
	if len(answer.Content) != 1 {
		t.Fatalf("%s missing tool result: %s", tool, w.Body.String())
	}
	var result map[string]any
	if err := json.Unmarshal([]byte(answer.Content[0].Text), &result); err != nil {
		t.Fatalf("%s non-JSON tool result: %s", tool, answer.Content[0].Text)
	}
	return w.Body.String(), answer.IsError, result, progress, answer.Content[0].Text
}

// TestVMAccessHTTP_DeployApply verifies VM access enforcement over HTTP MCP:
// server deploy key + .evo/user_authorized_keys, password-only image, invalid
// ssh_key (no echo), and failed GetImage fallback are all refused with zero
// cloud writes, while a verified owner key in ssh_key or image_metadata succeeds
// with zero password leakage across SSE, JSON-RPC, and HTTP logs.
func TestVMAccessHTTP_DeployApply(t *testing.T) {
	const projectID = "00000000-0000-4000-8000-000000000007"
	for _, tc := range []struct{ export, bounded bool }{
		{}, {export: true}, {bounded: true}, {export: true, bounded: true},
	} {
		t.Run(fmt.Sprintf("export=%t/bounded=%t", tc.export, tc.bounded), func(t *testing.T) {
			root := t.TempDir()
			t.Chdir(root)
			t.Setenv(config.EnvConfigDir, filepath.Join(root, "config"))
			// Place an owner key in .evo/user_authorized_keys — must NEVER satisfy HTTP access.
			dataDir := config.DataDir(root)
			if err := os.MkdirAll(dataDir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dataDir, "user_authorized_keys"), []byte(vmAccessPublicKey+"\n"), 0600); err != nil {
				t.Fatal(err)
			}

			var oracle, log bytes.Buffer
			cloud := &vmAccessHTTPCloud{accessTransport: accessTransport{scenario: "http", oracle: &oracle}}
			prevBase := httpretry.DefaultBase
			httpretry.DefaultBase = cloud
			t.Cleanup(func() { httpretry.DefaultBase = prevBase })
			adapter := provision.NewCloudRuAdapter(&http.Client{Transport: cloud}, "https://example.invalid")
			srv := mcp.New(func(map[string]any) (*engine.Engine, error) {
				return &engine.Engine{
					Config: config.Config{
						ProjectID: projectID,
						Region:    accessZone, ImageID: accessImage,
						KeyID: "fixture-key", Secret: "fixture-secret",
					},
					Auth: vmAccessToken{}, Cloud: adapter, StateDir: root,
					Printer: output.NewWithWriter(io.Discard, output.ModeJSON, false),
					Timings: engine.Timings{VMPollInterval: time.Millisecond},
				}, nil
			}, "test")
			srv.SetStateDir(root)
			if tc.bounded {
				srv.SetProjectPolicy(projectscope.New([]string{projectID}))
			}
			handler := mcp.NewHTTPHandler(srv, mcp.HTTPOptions{AllowSecretExport: tc.export, Logger: slog.New(slog.NewJSONHandler(&log, nil))})
			defer handler.Close()

			// 1. Invalid ssh_key: refused in deploy_plan without echoing raw value.
			const badKey = "not-a-valid-openssh-key-secret-canary"
			log.Reset()
			body, isErr, res, _, _ := callHTTPMCPTool(t, handler, "deploy_plan", map[string]any{"name": "web", "external_ip": false, "ssh_key": badKey}, "")
			if !isErr || res["reason"] != "CONFIG_INVALID" || cloud.writes != 0 {
				t.Fatalf("invalid ssh_key should fail with CONFIG_INVALID: %v", res)
			}
			if strings.Contains(body, badKey) || strings.Contains(log.String(), badKey) {
				t.Error("invalid ssh_key was echoed in HTTP body or log")
			}

			// 2. Server deploy key (+ .evo/user_authorized_keys): refused at deploy_apply with 0 cloud writes.
			log.Reset()
			_, isErr, planned, _, _ := callHTTPMCPTool(t, handler, "deploy_plan", map[string]any{"name": "web", "external_ip": false}, "")
			if isErr || planned["plan_id"] == "" {
				t.Fatalf("server-key deploy_plan failed: %v", planned)
			}
			_, isErr, res, _, _ = callHTTPMCPTool(t, handler, "deploy_apply", map[string]any{"plan_id": planned["plan_id"], "confirmed": true}, "")
			if !isErr || res["reason"] != "CONFIG_INVALID" || cloud.writes != 0 || oracle.Len() != 0 {
				t.Fatalf("server-key deploy_apply should be refused over HTTP: %v (writes=%d)", res, cloud.writes)
			}

			// 3. GetImage error fallback with valid ssh_key: MetaSchemaVerified=false -> refused over HTTP.
			cloud.accessTransport.scenario = "http-getimage-fail"
			_, isErr, planned, _, _ = callHTTPMCPTool(t, handler, "deploy_plan", map[string]any{"name": "web", "image": "test-image", "external_ip": false, "ssh_key": vmAccessPublicKey}, "")
			if isErr || planned["plan_id"] == "" {
				t.Fatalf("getimage-fail deploy_plan failed: %v", planned)
			}
			_, isErr, res, _, _ = callHTTPMCPTool(t, handler, "deploy_apply", map[string]any{"plan_id": planned["plan_id"], "confirmed": true}, "")
			if !isErr || res["reason"] != "CONFIG_INVALID" || cloud.writes != 0 || oracle.Len() != 0 {
				t.Fatalf("unverified image schema should be refused over HTTP: %v (writes=%d)", res, cloud.writes)
			}

			// 4. Password-only image with valid ssh_key: refused over HTTP.
			cloud.accessTransport.scenario = "password-only"
			_, isErr, planned, _, _ = callHTTPMCPTool(t, handler, "deploy_plan", map[string]any{"name": "web", "external_ip": false, "ssh_key": vmAccessPublicKey}, "")
			if isErr || planned["plan_id"] == "" {
				t.Fatalf("password-only deploy_plan failed: %v", planned)
			}
			_, isErr, res, _, _ = callHTTPMCPTool(t, handler, "deploy_apply", map[string]any{"plan_id": planned["plan_id"], "confirmed": true}, "")
			if !isErr || res["reason"] != "CONFIG_INVALID" || cloud.writes != 0 || oracle.Len() != 0 {
				t.Fatalf("password-only image should be refused over HTTP: %v (writes=%d)", res, cloud.writes)
			}

			// 4b. Explicit password in image_metadata without owner SSH key: refused over HTTP.
			cloud.accessTransport.scenario = "http-key"
			_, isErr, planned, _, _ = callHTTPMCPTool(t, handler, "deploy_plan", map[string]any{
				"name":           "web",
				"external_ip":    false,
				"image_metadata": map[string]string{"linux_password": "CallerSuppliedPassword1!"},
			}, "")
			if isErr || planned["plan_id"] == "" {
				t.Fatalf("explicit-password deploy_plan failed: %v", planned)
			}
			_, isErr, res, _, _ = callHTTPMCPTool(t, handler, "deploy_apply", map[string]any{"plan_id": planned["plan_id"], "confirmed": true}, "")
			if !isErr || res["reason"] != "CONFIG_INVALID" || cloud.writes != 0 || oracle.Len() != 0 {
				t.Fatalf("explicit-password plan without owner SSH key should be refused over HTTP: %v (writes=%d)", res, cloud.writes)
			}

			// 5. Verified public_key image with valid ssh_key: succeeds over HTTP without password leak.
			cloud.accessTransport.scenario = "http-key"
			log.Reset()
			oracle.Reset()
			_, isErr, planned, _, _ = callHTTPMCPTool(t, handler, "deploy_plan", map[string]any{"name": "web", "external_ip": false, "ssh_key": vmAccessPublicKey}, "")
			if isErr || planned["plan_id"] == "" {
				t.Fatalf("owner-key deploy_plan failed: %v", planned)
			}
			body, isErr, res, progress, _ := callHTTPMCPTool(t, handler, "deploy_apply", map[string]any{"plan_id": planned["plan_id"], "confirmed": true}, "deploy")
			var password string
			if json.Unmarshal(oracle.Bytes(), &password) != nil || password == "" {
				t.Fatal("missing password in VM create request")
			}
			if isErr || res["vm_id"] != accessVM || progress == 0 || cloud.writes != 1 || res["access_file"] != nil || res["password"] != nil {
				t.Fatalf("owner-key deploy_apply failed: isErr=%v writes=%d progress=%d res=%v", isErr, cloud.writes, progress, res)
			}
			checkVMAccessText(t, "HTTP deploy_apply SSE", body, password)
			checkVMAccessText(t, "HTTP deploy_apply log", log.String(), password)
			if _, err := os.Stat(filepath.Join(config.Dir(), "vm-access")); !os.IsNotExist(err) {
				t.Fatal("HTTP deploy_apply created a password directory")
			}
		})
	}
}

func vmApprovalID(t *testing.T, raw []byte) string {
	t.Helper()
	var rpc struct {
		Result struct{ Content []struct{ Text string } }
	}
	var answer map[string]any
	if json.Unmarshal(raw, &rpc) != nil || len(rpc.Result.Content) != 1 || json.Unmarshal([]byte(rpc.Result.Content[0].Text), &answer) != nil || answer["status"] != "confirmation_required" {
		t.Fatal("invalid VM preview")
	}
	id, _ := answer["preview_id"].(string)
	if id == "" {
		t.Fatal("missing VM approval ID")
	}
	return id
}
