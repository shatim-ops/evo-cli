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
				params := map[string]any{"name": "provision", "arguments": args, "_meta": map[string]string{"progressToken": "create"}}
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
