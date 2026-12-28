// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/gatewayworld"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

const findingList = "cnapp_finding_list"
const stoppedRun = "wf_run_stop"

var embeddedGroups = []string{"cnapp", "repo", "wf"}

// Check the independently enumerated surface, not just the budget of
// whatever a default constructor happens to list.
func checkEmbeddedList(t *testing.T, s *Server) {
	t.Helper()
	entries := s.ListTools()
	if !s.readOnly && len(entries) != 205 {
		t.Fatalf("tools/list has %d tools, want 205", len(entries))
	}
	if len(s.reg.Groups()) != 28 {
		t.Fatalf("groups: %v", s.reg.Groups())
	}
	names := map[string]Tool{}
	for _, e := range entries {
		names[e.Name] = e
	}
	want := gatewayworld.EmbeddedArgs()
	if len(want) != 23 {
		t.Fatal("incomplete embedded fixtures")
	}
	for name := range want {
		tool, known := s.reg.Lookup(name)
		_, visible := names[name]
		if !known || visible == (s.readOnly && tools.AlwaysNeedsConsent(tool)) {
			t.Errorf("unexpected tool %s: known=%v, visible=%v, readOnly=%v", name, known, visible, s.readOnly)
		}
	}
	if i18n.Lang() == i18n.RU {
		entry := names[findingList]
		tool, _ := s.reg.Lookup(findingList)
		if tool.ShortRU == "" || !strings.Contains(entry.Description, tool.ShortRU) || entry.Description == tool.Description {
			t.Errorf("Russian budget measured the wrong description: %q", entry.Description)
		}
	}
}

func TestEmbeddedStdioCards(t *testing.T) {
	for _, readOnly := range []bool{false, true} {
		s := newTestServer(t)
		if readOnly {
			s.SetReadOnly()
		}
		if err := s.SetToolsets([]string{"all"}); err != nil {
			t.Fatal(err)
		}
		text, failed := call(s, "agent_skill", map[string]any{})
		var reply struct {
			Groups []struct {
				Name  string
				Tools int
			}
		}
		if failed || json.Unmarshal([]byte(text), &reply) != nil || len(reply.Groups) != 28 {
			t.Fatalf("agent_skill: %s", text)
		}
		for group, count := range map[string]int{"cnapp": 6, "repo": 4, "wf": 13} {
			found := false
			for _, row := range reply.Groups {
				if row.Name == group && row.Tools == count {
					found = true
				}
			}
			card, failed := call(s, "agent_skill", map[string]any{"group": group})
			if !found || failed {
				t.Fatalf("missing card %s: %s", group, card)
			}
			for name := range gatewayworld.EmbeddedArgs() {
				tool, ok := s.reg.Lookup(name)
				want := tool.Group == group && (!readOnly || !tool.Mutating)
				if !ok || strings.Contains(card, "| `"+name+"` |") != want {
					t.Errorf("%s on card %s, read-only=%v: want row=%v", name, group, readOnly, want)
				}
			}
		}
	}
}

func TestEmbeddedH18(t *testing.T) {
	for _, groups := range [][]string{nil, {"all"}, embeddedGroups} {
		for _, readOnly := range []bool{false, true} {
			for _, httpFirst := range []bool{false, true} {
				t.Run(fmt.Sprintf("groups=%v/readonly=%v/http-first=%v", groups, readOnly, httpFirst), func(t *testing.T) {
					s := newTestServer(t)
					var calls atomic.Int32
					for name := range gatewayworld.EmbeddedArgs() {
						s.wrapHandler(name, func(tools.Handler) tools.Handler {
							return func(context.Context, map[string]any) (string, bool) {
								calls.Add(1)
								return "{}", false
							}
						})
					}
					selectGroups := func() {
						if err := s.SetToolsets(groups); err != nil {
							t.Fatal(err)
						}
						if readOnly {
							s.SetReadOnly()
						}
					}
					if !httpFirst {
						selectGroups()
					}
					h := NewHTTPHandler(s, HTTPOptions{BearerToken: testToken, AllowSecretExport: true})
					defer h.Close()
					if httpFirst {
						selectGroups()
					}
					ts := httptest.NewServer(h)
					defer ts.Close()
					session := post(t, ts, initBody, nil).Header.Get(headerSessionID)
					if session == "" {
						t.Fatal("missing session")
					}
					get := func(req string, headers map[string]string) string {
						t.Helper()
						resp := post(t, ts, req, headers)
						body, err := io.ReadAll(resp.Body)
						if err != nil || resp.StatusCode != 200 {
							t.Fatalf("HTTP %d: %s, %v", resp.StatusCode, body, err)
						}
						return string(body)
					}
					request := func(name string, args map[string]any) string {
						raw, _ := json.Marshal(args)
						return fmt.Sprintf(`{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, name, raw)
					}
					checkHidden := func() {
						t.Helper()
						data := get(`{"jsonrpc":"2.0","id":5,"method":"tools/list"}`, nil)
						groups := get(request("agent_skill", map[string]any{}), nil)
						if !strings.Contains(data, `"agent_skill"`) || !strings.Contains(groups, "groups") {
							t.Fatal("missing agent_skill")
						}
						for _, g := range embeddedGroups {
							if strings.Contains(data, `"`+g+`"`) || strings.Contains(groups, `\"`+g+`\"`) || slices.Contains(s.reg.Groups(), g) {
								t.Errorf("group %s visible over HTTP", g)
							}
							if card := get(request("agent_skill", map[string]any{"group": g}), nil); !strings.Contains(card, `"isError":true`) || strings.Contains(card, g+"_") {
								t.Errorf("group card %s available: %s", g, card)
							}
						}
						for name := range gatewayworld.EmbeddedArgs() {
							if strings.Contains(data, `"`+name+`"`) {
								t.Errorf("tool %s visible over HTTP", name)
							}
						}
					}
					checkHidden()
					if err := s.SetToolsets(nil); err != nil {
						t.Fatal(err)
					}
					checkHidden()
					for name, args := range gatewayworld.EmbeddedArgs() {
						req := request(name, args)
						for _, tc := range []struct {
							body    string
							headers map[string]string
						}{
							{req, nil}, {req, map[string]string{headerSessionID: session, "Accept": "text/event-stream"}},
							{"[" + req + "," + req + "]", map[string]string{headerSessionID: session}},
						} {
							body := get(tc.body, tc.headers)
							if strings.Count(body, "USAGE") != strings.Count(tc.body, "tools/call") || !strings.Contains(body, "H18") || calls.Load() != 0 {
								t.Fatalf("H18 %s: %s, calls %d", name, body, calls.Load())
							}
						}
					}
				})
			}
		}
	}
}
