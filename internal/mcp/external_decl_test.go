// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"io"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/tools"
)

func TestExternalDeclToolsetsAndH18(t *testing.T) {
	const name = "sample_object_get"
	const request = `{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"sample_object_get","arguments":{}}}`
	s := newTestServer(t)
	var calls atomic.Int32
	// Two local slots ensure that "all,sample" cannot include every module.
	i := len(s.tools) - 1
	delete(s.handlers, s.tools[i].Name)
	tl := tools.Tool{Name: name, Group: "sample", Decl: tools.Decl{External: true, Group: "sample", Project: true},
		Handler: func(context.Context, map[string]any) (string, bool) {
			calls.Add(1)
			return `{"ok":true}`, false
		}}
	s.reg.Tools()[i] = tl
	s.tools[i] = Tool{Name: name, Annotations: tl.MCPAnnotations()}
	s.handlers[name] = toolHandler(tl.Handler)
	const other = "another_object_get"
	delete(s.handlers, s.tools[i-1].Name)
	s.reg.Tools()[i-1] = tools.Tool{Name: other, Group: "another",
		Decl: tools.Decl{External: true, Group: "another", AlwaysListed: "fixture"}}
	s.tools[i-1] = Tool{Name: other}
	s.handlers[other] = toolHandler(tl.Handler)
	if a := tl.MCPAnnotations(); a.ReadOnlyHint || a.IdempotentHint || a.DestructiveHint != nil || !a.OpenWorldHint {
		t.Fatalf("unverified provider got trusted hints: %+v", a)
	}
	listed := func(name string) bool {
		return slices.ContainsFunc(s.ListTools(), func(t Tool) bool { return t.Name == name })
	}
	for _, groups := range [][]string{nil, {"all"}, {"vm", "all"}} {
		if err := s.SetToolsets(groups); err != nil || listed(name) || listed(other) || !listed("vm_list") {
			t.Fatalf("built-ins %v: %v", groups, err)
		}
		if roundTrip(t, s, request)["error"] == nil || calls.Load() != 0 {
			t.Fatal("unselected external tool was callable")
		}
	}
	if err := s.SetToolsets([]string{"sample"}); err != nil || !listed(name) || listed("vm_list") {
		t.Fatalf("external group only: %v", err)
	}
	if err := s.SetToolsets([]string{"all", " SAMPLE "}); err != nil || !listed(name) || listed(other) || !listed("vm_list") {
		t.Fatalf("explicit external group with all: %v", err)
	}
	if result, ok := roundTrip(t, s, request)["result"].(map[string]any); !ok || result["isError"] == true || calls.Load() != 1 {
		t.Fatalf("stdio: %v, calls=%d", result, calls.Load())
	}
	bad := strings.Replace(request, `"arguments":{}`, `"arguments":{"id":"first","\u0069d":"second"}`, 1)
	if roundTrip(t, s, bad)["error"] == nil || calls.Load() != 1 {
		t.Fatal("ambiguous arguments reached provider")
	}
	calls.Store(0)
	h := NewHTTPHandler(s, HTTPOptions{BearerToken: testToken, AllowSecretExport: true})
	defer h.Close()
	ts := httptest.NewServer(h)
	defer ts.Close()
	session := post(t, ts, initBody, nil).Header.Get(headerSessionID)
	if session == "" {
		t.Fatal("no HTTP session")
	}
	for _, tc := range []struct {
		body    string
		headers map[string]string
	}{
		{request, nil},
		{request, map[string]string{headerSessionID: session, "Accept": "text/event-stream"}},
		{"[" + request + "," + request + "]", map[string]string{headerSessionID: session}},
	} {
		resp := post(t, ts, tc.body, tc.headers)
		b, err := io.ReadAll(resp.Body)
		if err != nil || strings.Count(string(b), "USAGE") != strings.Count(tc.body, "tools/call") || !strings.Contains(string(b), "H18") || calls.Load() != 0 {
			t.Fatalf("H18: %s, error=%v, handler calls=%d", b, err, calls.Load())
		}
	}
}

func TestExternalMCPAnnotations(t *testing.T) {
	for _, kind := range []string{"", "create", "delete"} {
		tl := tools.Tool{Mutating: kind != "", Decl: tools.Decl{External: true, Op: &tools.ExternalOp{MutationKind: kind}}}
		a := tl.MCPAnnotations()
		if !a.OpenWorldHint || a.ReadOnlyHint || a.IdempotentHint || (a.DestructiveHint != nil) != (kind == "delete") || (a.DestructiveHint != nil && !*a.DestructiveHint) {
			t.Errorf("mutation kind %q: %+v", kind, a)
		}
	}
}
