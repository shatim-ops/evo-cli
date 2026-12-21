// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"encoding/json"
	"io"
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

// Cobra's hidden __complete and __completeNoDesc commands run
// PersistentPreRunE with DisableFlagParsing=true before the target command's
// flags are parsed. An invalid or explicitly empty --project-id (in either
// flag position, with cold or warm cache) must yield zero HTTP requests and
// zero candidates from the profile's project, while valid UUIDs, absent
// --project-id, and completion of --project-id itself continue to work.
func TestCompletion_InvalidProjectIDRefusedWithoutHTTP(t *testing.T) {
	const (
		profileProject = "11111111-1111-4111-8111-111111111111"
		otherProject   = "22222222-2222-4222-8222-222222222222"
		profileVMID    = "00000000-0000-4000-8000-0000000000a1"
		otherVMID      = "00000000-0000-4000-8000-0000000000b2"
	)

	fc := setupCLI(t)
	fc.orgProject = `[{"id":"` + profileProject + `","name":"proj-default","status":"active"},{"id":"` + otherProject + `","name":"proj-other","status":"active"}]`
	saveProfile(t, "default", profileProject)

	var httpCalls atomic.Int32
	oldClient := httpClient
	httpClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		httpCalls.Add(1)
		jsonResp := func(body string) *http.Response {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(body)),
				Request:    r,
			}
		}
		switch r.URL.Path {
		case "/iam/token":
			return jsonResp(`{"access_token":"fixture-iam-token-project-id","expires_in":3600}`), nil
		case "/org/v3/projects":
			return jsonResp(`{"projects":[{"id":"` + profileProject + `","name":"proj-default","status":"active"},{"id":"` + otherProject + `","name":"proj-other","status":"active"}]}`), nil
		case "/api/v1/vms":
			switch r.URL.Query().Get("project_id") {
			case profileProject:
				return jsonResp(`{"items":[{"id":"` + profileVMID + `","name":"profilevm","state":"running"}]}`), nil
			case otherProject:
				return jsonResp(`{"items":[{"id":"` + otherVMID + `","name":"othervm","state":"running"}]}`), nil
			default:
				return jsonResp(`{"items":[{"id":"00000000-0000-4000-8000-0000000000ff","name":"unexpectedvm","state":"running"}]}`), nil
			}
		default:
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader(`{}`)),
				Request:    r,
			}, nil
		}
	})}
	t.Cleanup(func() { httpClient = oldClient })

	negCases := []struct {
		name string
		args []string
	}{
		{"leading invalid", []string{"__complete", "--project-id", "not-a-uuid", "vm", "get", ""}},
		{"trailing invalid", []string{"__complete", "vm", "get", "--project-id", "not-a-uuid", ""}},
		{"noDesc trailing invalid", []string{"__completeNoDesc", "vm", "get", "--project-id", "not-a-uuid", ""}},
		{"explicit empty equals", []string{"__complete", "vm", "get", "--project-id=", ""}},
		{"explicit blank spaces", []string{"__complete", "vm", "get", "--project-id", " ", ""}},
		{"percent slash invalid", []string{"__complete", "vm", "get", "--project-id", "not-a-uuid%2fother", ""}},
		{"explicit empty separate arg", []string{"__complete", "vm", "get", "--project-id", "", ""}},
		{"leading explicit empty equals", []string{"__complete", "--project-id=", "vm", "get", ""}},
		{"noDesc leading invalid", []string{"__completeNoDesc", "--project-id", "not-a-uuid", "vm", "get", ""}},
	}

	assertRefused := func(t *testing.T, args []string) {
		t.Helper()
		httpCalls.Store(0)
		fc.iamCalls.Store(0)
		fc.orgCalls.Store(0)
		fc.zoneCalls.Store(0)
		newProcess()
		code, stdout, stderr := runCLI(t, "", args...)
		if code != 0 {
			t.Fatalf("%v: exit=%d stderr=%q stdout=%q", args, code, stderr, stdout)
		}
		if n := httpCalls.Load() + fc.iamCalls.Load() + fc.orgCalls.Load() + fc.zoneCalls.Load(); n != 0 {
			t.Errorf("%v: made %d HTTP calls (client=%d iam=%d org=%d zone=%d), want 0 (stdout=%q)",
				args, n, httpCalls.Load(), fc.iamCalls.Load(), fc.orgCalls.Load(), fc.zoneCalls.Load(), stdout)
		}
		if stdout != ":4\n" {
			t.Errorf("%v: stdout=%q, want only ShellCompDirectiveNoFileComp (:4\\n) with 0 candidates", args, stdout)
		}
		for _, leaked := range []string{"profilevm", profileVMID, "unexpectedvm"} {
			if strings.Contains(stdout, leaked) {
				t.Errorf("%v: leaked candidate %q in stdout:\n%s", args, leaked, stdout)
			}
		}
	}

	for _, tc := range negCases {
		t.Run("cold/"+tc.name, func(t *testing.T) {
			assertRefused(t, tc.args)
		})
	}

	t.Run("positive/absent flag uses profile", func(t *testing.T) {
		httpCalls.Store(0)
		newProcess()
		code, stdout, stderr := runCLI(t, "", "__complete", "vm", "get", "")
		if code != 0 {
			t.Fatalf("exit=%d stderr=%q stdout=%q", code, stderr, stdout)
		}
		if n := httpCalls.Load(); n == 0 {
			t.Errorf("expected HTTP calls on cold cache for absent --project-id, got 0")
		}
		for _, want := range []string{profileVMID + "\tprofilevm\n", "profilevm\t" + profileVMID + "\n", ":4\n"} {
			if !strings.Contains(stdout, want) {
				t.Errorf("missing %q in stdout:\n%s", want, stdout)
			}
		}
	})

	// Cache for profileProject is now warm on disk; explicitly empty or invalid
	// --project-id must still return 0 candidates (checked before cache read).
	for _, tc := range negCases {
		t.Run("warm/"+tc.name, func(t *testing.T) {
			assertRefused(t, tc.args)
		})
	}

	for _, tc := range []struct {
		name string
		args []string
	}{
		{"trailing valid UUID", []string{"__complete", "vm", "get", "--project-id", otherProject, ""}},
		{"leading valid UUID", []string{"__complete", "--project-id", otherProject, "vm", "get", ""}},
	} {
		t.Run("positive/"+tc.name, func(t *testing.T) {
			httpCalls.Store(0)
			newProcess()
			code, stdout, stderr := runCLI(t, "", tc.args...)
			if code != 0 {
				t.Fatalf("%v: exit=%d stderr=%q stdout=%q", tc.args, code, stderr, stdout)
			}
			for _, want := range []string{otherVMID + "\tothervm\n", "othervm\t" + otherVMID + "\n", ":4\n"} {
				if !strings.Contains(stdout, want) {
					t.Errorf("%v: missing %q in stdout:\n%s", tc.args, want, stdout)
				}
			}
			if strings.Contains(stdout, "profilevm") || strings.Contains(stdout, profileVMID) {
				t.Errorf("%v: unexpectedly returned profile project VM:\n%s", tc.args, stdout)
			}
		})
	}

	for _, tc := range []struct {
		name        string
		args        []string
		wantContain []string
		wantAbsent  []string
	}{
		{
			name:        "complete root --project-id",
			args:        []string{"__complete", "--project-id", ""},
			wantContain: []string{profileProject + "\tproj-default\n", otherProject + "\tproj-other\n", ":4\n"},
		},
		{
			name:        "complete subcommand --project-id",
			args:        []string{"__complete", "vm", "get", "--project-id", ""},
			wantContain: []string{profileProject + "\tproj-default\n", otherProject + "\tproj-other\n", ":4\n"},
		},
		{
			name:        "complete subcommand --project-id= prefix",
			args:        []string{"__complete", "vm", "get", "--project-id=" + otherProject[:8]},
			wantContain: []string{otherProject + "\tproj-other\n", ":4\n"},
			wantAbsent:  []string{profileProject},
		},
	} {
		t.Run("positive/"+tc.name, func(t *testing.T) {
			httpCalls.Store(0)
			newProcess()
			code, stdout, stderr := runCLI(t, "", tc.args...)
			if code != 0 {
				t.Fatalf("%v: exit=%d stderr=%q stdout=%q", tc.args, code, stderr, stdout)
			}
			for _, want := range tc.wantContain {
				if !strings.Contains(stdout, want) {
					t.Errorf("%v: missing %q in stdout:\n%s", tc.args, want, stdout)
				}
			}
			for _, absent := range tc.wantAbsent {
				if strings.Contains(stdout, absent) {
					t.Errorf("%v: unexpected %q in stdout:\n%s", tc.args, absent, stdout)
				}
			}
		})
	}
}
