// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/mcp"
)

// Parity across all four invocation paths when project_id is not a valid UUID:
// vm create --project-id (both flag positions), vm create --dry-run --project-id
// (both flag positions), tools call provision, and MCP provision (stdio & HTTP)
// must all fail with USAGE and zero HTTP requests without echoing the value.
func TestProjectID_InvalidUUIDParityAcrossAllPaths(t *testing.T) {
	badValues := []struct {
		name string
		val  string
	}{
		{"plain", "not-a-uuid"},
		{"percent_slash", "00000000-0000-4000-8000-000000000001%2fother"},
	}

	for _, bv := range badValues {
		t.Run(bv.name, func(t *testing.T) {
			setupCLI(t)
			saveProfile(t, "default", manualProject)

			var httpCalls atomic.Int32
			oldClient := httpClient
			httpClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				httpCalls.Add(1)
				return nil, clerrors.New(clerrors.CodeAPIUnreachable, "unexpected HTTP request in test", "")
			})}
			t.Cleanup(func() { httpClient = oldClient })

			cliCases := []struct {
				name string
				args []string
			}{
				{"vm create trailing --project-id", []string{"--json", "vm", "create", "web", "--project-id", bv.val}},
				{"vm create leading --project-id", []string{"--json", "--project-id", bv.val, "vm", "create", "web"}},
				{"vm create --dry-run trailing --project-id", []string{"--json", "vm", "create", "web", "--dry-run", "--project-id", bv.val}},
				{"vm create --dry-run leading --project-id", []string{"--json", "--project-id", bv.val, "--dry-run", "vm", "create", "web"}},
				{"tools call provision --arg project_id", []string{"--json", "tools", "call", "provision", "--arg", "name=web", "--arg", "project_id=" + bv.val}},
				{"tools call provision leading --project-id", []string{"--json", "--project-id", bv.val, "tools", "call", "provision", "--arg", "name=web"}},
			}

			for _, tc := range cliCases {
				t.Run(tc.name, func(t *testing.T) {
					httpCalls.Store(0)
					newProcess()
					code, stdout, stderr := runCLI(t, "", tc.args...)
					c, reason, msg := cliJSONError(t, stderr)
					if code != clerrors.ExitGeneral || c != code || reason != clerrors.CodeUsage {
						t.Fatalf("%v: exit=%d code=%d reason=%q msg=%q\nstdout=%s\nstderr=%s",
							tc.args, code, c, reason, msg, stdout, stderr)
					}
					if !strings.Contains(msg, "project_id") {
						t.Errorf("%v: message %q does not name project_id", tc.args, msg)
					}
					if strings.Contains(stdout+stderr, bv.val) {
						t.Errorf("%v: refusal echoed invalid value %q:\n%s\n%s", tc.args, bv.val, stdout, stderr)
					}
					if n := httpCalls.Load(); n != 0 {
						t.Errorf("%v: made %d HTTP calls, want 0", tc.args, n)
					}
				})
			}

			t.Run("mcp provision", func(t *testing.T) {
				httpCalls.Store(0)
				srv := mcp.New(toolEngine, "fixture")
				declareStateDir(srv)
				handler := mcp.NewHTTPHandler(srv, mcp.HTTPOptions{BearerToken: "parity-token"})
				defer handler.Close()
				wires := roServers{roHTTP: httptest.NewServer(handler)}
				defer wires.roHTTP.Close()

				params := map[string]any{
					"name":      "provision",
					"arguments": map[string]any{"name": "web", "project_id": bv.val},
				}
				stdio, _ := wires.stdio(t, srv, "tools/call", params)
				stream, _ := wires.http(t, "tools/call", params)
				for _, ans := range []roAnswer{stdio, stream} {
					var obj map[string]any
					if !ans.isErr || json.Unmarshal([]byte(ans.text), &obj) != nil || obj["reason"] != clerrors.CodeUsage {
						t.Fatalf("MCP provision %q: got isErr=%v text=%s", bv.val, ans.isErr, ans.text)
					}
					if msg, _ := obj["error"].(string); !strings.Contains(msg, "project_id") {
						t.Errorf("MCP provision %q: error %q does not name project_id", bv.val, msg)
					}
					if strings.Contains(ans.text, bv.val) {
						t.Errorf("MCP provision %q: refusal echoed invalid value: %s", bv.val, ans.text)
					}
				}
				if n := httpCalls.Load(); n != 0 {
					t.Errorf("MCP provision %q: made %d HTTP calls, want 0", bv.val, n)
				}
			})
		})
	}
}
