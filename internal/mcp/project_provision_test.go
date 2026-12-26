// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

func projectToolStream(t *testing.T, s *Server, transport, call string) []rpcMessage {
	t.Helper()
	return projectStream(t, s, transport, call, false)
}

func projectStream(t *testing.T, s *Server, transport, call string, approve bool) []rpcMessage {
	t.Helper()
	if transport == "stdio" {
		if approve {
			call = approveStdio(t, s, call)
		}
		var out bytes.Buffer
		if err := s.Run(strings.NewReader(initLine+"\n"+call+"\n"), &out); err != nil {
			t.Fatal(err)
		}
		return decodeLines(t, out.String())
	}
	h := NewHTTPHandler(s, HTTPOptions{BearerToken: testToken})
	ts := httptest.NewServer(h)
	defer ts.Close()
	defer h.Close()
	headers := map[string]string{"Accept": "text/event-stream"}
	if approve {
		sid := initSession(t, ts)
		headers[headerSessionID] = sid
		call = approveHTTP(t, ts, sid, call)
	}
	resp := post(t, ts, call, headers)
	defer resp.Body.Close()
	var msgs []rpcMessage
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		if data, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
			var m rpcMessage
			if err := json.Unmarshal([]byte(data), &m); err != nil {
				t.Fatal(err)
			}
			msgs = append(msgs, m)
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return msgs
}

type provisionStateFailure struct {
	*provisionCloud
	dir string
}

func (c provisionStateFailure) CreateVM(ctx context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
	// Make state.json unreadable as a file after admission and the cloud write.
	vm, err := c.provisionCloud.CreateVM(ctx, req)
	if err != nil {
		return vm, err
	}
	_ = os.Remove(state.DefaultPath(c.dir))
	return vm, os.Mkdir(state.DefaultPath(c.dir), 0700)
}

func TestProjectProvisionStream(t *testing.T) {
	for _, transport := range []string{"stdio", "SSE"} {
		for _, scenario := range []string{"ready", "unrestricted", "state failure", "private access file", "host key warning"} {
			t.Run(transport+"/"+scenario, func(t *testing.T) {
				if scenario == "private access file" && (transport != "stdio" || runtime.GOOS == "windows") || scenario == "host key warning" && transport != "stdio" {
					t.Skip("local access method")
				}
				root := t.TempDir()
				t.Setenv(config.EnvConfigDir, filepath.Join(root, "profile-canary"))
				dir := filepath.Join(root, "state-canary")
				if err := os.MkdirAll(config.DataDir(dir), 0700); err != nil {
					t.Fatal(err)
				}
				cloud := new(provisionCloud)
				var api provision.CloudAPI = cloud
				if scenario == "state failure" {
					api = provisionStateFailure{cloud, dir}
				}
				if scenario == "host key warning" {
					if err := os.Mkdir(filepath.Join(config.DataDir(dir), "known_hosts"), 0700); err != nil {
						t.Fatal(err)
					}
				}
				s := provisionServerAt(dir, api)
				bound := scenario != "unrestricted"
				if bound {
					s.SetProjectPolicy(projectscope.New([]string{"00000000-0000-4000-8000-000000000001"}))
				}
				call := progressCall(`"run"`)
				if transport == "stdio" {
					call = strings.Replace(call, `,"image_metadata":{"public_key":"`+provisionOwnerKey+`"}`, "", 1)
				}
				if scenario == "private access file" {
					call = strings.Replace(call, `"confirmed":true`, `"confirmed":true,"no_public_ip":true`, 1)
				}
				msgs := projectStream(t, s, transport, call, true)
				checkProgress(t, msgs, `"run"`, cloud.password())
				for _, m := range msgs[:len(msgs)-1] {
					if bound && (strings.Contains(m.Params.Message, root) || strings.Contains(m.Params.Message, "id_ed25519") || strings.Contains(m.Params.Message, "known_hosts")) {
						t.Fatalf("local path in progress: %s", m.Params.Message)
					}
				}
				var final struct {
					Content []struct{ Text string }
					IsError bool
				}
				if err := json.Unmarshal(msgs[len(msgs)-1].Result, &final); err != nil || len(final.Content) != 1 || final.IsError != (scenario == "state failure") {
					t.Fatalf("unexpected result: %s", msgs[len(msgs)-1].Result)
				}
				text := final.Content[0].Text
				var obj map[string]any
				if err := json.Unmarshal([]byte(text), &obj); err != nil {
					t.Fatal(err)
				}
				if obj["vm_id"] != "00000000-0000-4000-8000-0000000000e1" {
					t.Fatalf("missing created VM: %s", text)
				}
				if bound && (strings.Contains(text, "state-canary") || strings.Contains(text, "profile-canary") || strings.Contains(text, "id_ed25519") || strings.Contains(text, "known_hosts")) {
					t.Fatalf("local path in answer: %s", text)
				}
				if scenario == "state failure" {
					if !strings.Contains(text, "vm_get") || !strings.Contains(text, "operator") {
						t.Fatalf("missing recovery: %s", text)
					}
					return
				}
				if _, ok := obj["state_dir"]; ok == bound {
					t.Fatalf("state directory visibility: %s", text)
				}
				marks, _ := obj["_untrusted"].([]any)
				for _, mark := range marks {
					if _, ok := obj[mark.(string)]; !ok {
						t.Fatalf("marker %v without field: %s", mark, text)
					}
				}
				if !slices.Contains(marks, any("vm_ip")) || obj["ssh_user"] != "user1" {
					t.Fatalf("missing login or address marker: %s", text)
				}
				if scenario == "private access file" {
					path, _ := obj["access_file"].(string)
					if !strings.HasPrefix(path, "vm-access/") || strings.Contains(path, "..") || filepath.IsAbs(path) {
						t.Fatalf("unexpected access file: %q", path)
					}
					if data, err := os.ReadFile(filepath.Join(config.Dir(), path)); err != nil || string(data) != cloud.password() {
						t.Fatal("owner file does not match the created VM")
					}
					return
				}
				if obj["vm_ip"] != "203.0.113.21" {
					t.Fatal("missing address")
				}
				if _, ssh := obj["ssh"]; ssh != (transport == "stdio" && !bound) {
					t.Fatalf("unexpected SSH visibility: %s", text)
				}
				if bound && transport == "stdio" && !strings.Contains(text, "operator") {
					t.Fatal("missing connection instructions")
				}
				if scenario == "host key warning" && !strings.Contains(text, "saved SSH host key") {
					t.Fatal("missing host key warning")
				}
			})
		}
	}
}
