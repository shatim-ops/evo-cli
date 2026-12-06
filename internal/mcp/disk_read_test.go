// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/auth"
	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

func TestDiskCardAdmissionOnBothTransports(t *testing.T) {
	const disk = "00000000-0000-4000-8000-000000000201"
	const project = "00000000-0000-4000-8000-000000000001"
	const list = "/api/v1/disks"
	probe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer probe.Close()
	oldIAM, oldCompute := auth.IAMEndpoint, tools.ComputeBaseURL
	auth.IAMEndpoint, tools.ComputeBaseURL = probe.URL, probe.URL
	defer func() { auth.IAMEndpoint, tools.ComputeBaseURL = oldIAM, oldCompute }()
	for _, transport := range []string{"stdio", "http"} {
		t.Run(transport, func(t *testing.T) {
			t.Setenv("CLOUDRU_CONFIG_DIR", t.TempDir())
			var mu sync.Mutex
			var calls []string
			cloud := provision.NewCloudRuAdapter(&http.Client{Transport: roundTripper(func(req *http.Request) (*http.Response, error) {
				mu.Lock()
				calls = append(calls, req.Method+" "+req.URL.Path)
				mu.Unlock()
				w := httptest.NewRecorder()
				switch {
				case req.URL.Path == list && req.URL.Query().Get("project_id") == project:
					fmt.Fprintf(w, `{"items":[{"id":%q}],"total":1}`, disk)
				case req.URL.Path == list+"/"+disk:
					fmt.Fprintf(w, `{"id":%q,"project":{"id":%q},"encrypted":false,"vms":[]}`, disk, project)
				default:
					t.Errorf("unexpected cloud request: %s", req.URL)
					io.WriteString(w, `{"name":"unavailable-disk"}`)
				}
				return w.Result(), nil
			})}, "")
			s := provisionServer(t, cloud)
			root := t.TempDir()
			s.SetStateDir(root)
			s.SetProjectBound()
			call := func(req string) map[string]any { return roundTrip(t, s, req) }
			if transport == "http" {
				h := NewHTTPHandler(s, HTTPOptions{BearerToken: testToken})
				ts := httptest.NewServer(h)
				t.Cleanup(ts.Close)
				t.Cleanup(h.Close)
				call = func(req string) map[string]any {
					var reply map[string]any
					decodeBody(t, post(t, ts, req, nil), &reply)
					return reply
				}
			}
			for _, tc := range []struct {
				id, reason string
				requests   []string
			}{
				{disk, "", []string{"GET " + list, "GET " + list + "/" + disk}},
				{"00000000-0000-4000-8000-000000000202", "NOT_FOUND", []string{"GET " + list}},
				{"invalid", "USAGE", nil},
			} {
				reply := call(fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"disk_get","arguments":{"disk_id":%q}}}`, tc.id))
				mu.Lock()
				trace := calls
				calls = nil
				mu.Unlock()
				result, _ := reply["result"].(map[string]any)
				content, _ := result["content"].([]any)
				if len(content) != 1 || result["isError"] != (tc.reason != "") || !slices.Equal(trace, tc.requests) {
					t.Fatalf("%s: requests %v, reply %v", tc.id, trace, reply)
				}
				part := content[0].(map[string]any)
				raw := part["text"].(string)
				var card map[string]any
				if err := json.Unmarshal([]byte(raw), &card); err != nil {
					t.Fatal(err)
				}
				if tc.reason == "" {
					if card["id"] != disk || card["encrypted"] != false {
						t.Errorf("admitted card: %s", raw)
					}
				} else if card["reason"] != tc.reason || strings.Contains(raw, "unavailable-disk") {
					t.Errorf("refusal: %s", raw)
				}
			}
			// A receipt in the admitted project can still name a disk outside it.
			at := clock.Now().UTC().Add(-time.Hour)
			dir := intent.Dir(root)
			in, err := intent.Open(dir, intent.Intent{
				ProjectID: project, Tool: "disk_delete", Target: "disk_id=00000000-0000-4000-8000-000000000202",
				Sent: true, Ended: true, StartedAt: at, Key: state.NewMaker("", "k"),
				KeyFingerprint: fmt.Sprintf("%x", sha256.Sum256([]byte("k"))),
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := history.Append(history.DirOf(dir), history.Line{
				Time: at.Format(time.RFC3339), IntentID: in.ID, Tool: in.Tool, ProjectID: project,
				Kind: "disk", Target: in.Target, Outcome: history.Unknown, Key: in.Key, KeyFingerprint: in.KeyFingerprint,
			}); err != nil {
				t.Fatal(err)
			}
			checkRecord := func(method, args, expected string) {
				t.Helper()
				reply := call(fmt.Sprintf(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, method, args))
				raw, _ := json.Marshal(reply)
				mu.Lock()
				trace := calls
				calls = nil
				mu.Unlock()
				if !strings.Contains(string(raw), expected) || !slices.Equal(trace, []string{"GET " + list}) {
					t.Fatalf("%s: requests %v, reply %s", method, trace, raw)
				}
			}
			checkRecord("history", `{"check":true}`, "read_failed")
			if transport == "stdio" {
				checkRecord("doctor", "{}", "not checked")
			}
		})
	}
}
