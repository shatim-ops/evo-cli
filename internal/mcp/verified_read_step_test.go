// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestVerifiedReadStepTransport(t *testing.T) {
	s := newTestServer(t)
	was := binaryAvailable
	t.Cleanup(func() { binaryAvailable = was })
	present := false
	binaryAvailable = func(string) bool { return present }
	s.restrictForHTTP(false)
	check := func(name string, args map[string]any, want bool) {
		t.Helper()
		tool, ok := s.reg.Lookup(name)
		if !ok || s.stepAvailable(tool, args) != want {
			t.Errorf("%s %v: want available=%v", name, args, want)
		}
	}
	check("doctor", nil, false)
	check("k8s_kubeconfig", nil, false)
	check("k8s_kubeconfig", map[string]any{"embed_token": true}, false)
	check("k8s_kubeconfig", map[string]any{"embed_token": false}, true)
	check("k8s_helm", map[string]any{"action": "status"}, false)
	check("k8s_kubectl", map[string]any{"args": "get pods"}, false)
	present = true
	check("k8s_kubectl", map[string]any{"args": "config view"}, false)
	check("k8s_kubectl", map[string]any{"args": "get pods"}, true)
	gateway := false
	for _, tool := range s.reg.Tools() {
		if gatewayTool(tool) {
			check(tool.Name, nil, false)
			gateway = true
			break
		}
	}
	if !gateway {
		t.Fatal("no gateway tool checked")
	}
	s = newTestServer(t)
	s.SetReadOnly()
	check("k8s_helm", map[string]any{"action": "uninstall"}, false)
	check("k8s_helm", map[string]any{"action": "status"}, true)
}

func TestVerifiedReadStepRefusedWrite(t *testing.T) {
	s := newTestServer(t)
	s.SetReadOnly()
	for _, tc := range []struct{ name, want string }{
		{"pg_create", "pg_list"}, {"pg_delete", "pg_list"}, {"vm_stop", "vm_get"},
	} {
		args := map[string]any{}
		if tc.name == "vm_stop" {
			args["vm_id"] = "00000000-0000-4000-8000-000000000001"
		}
		text, failed := s.callHandler(context.Background(), s.handlers[tc.name], tc.name, args)
		var out map[string]any
		if !failed || json.Unmarshal([]byte(text), &out) != nil || out["next_tool"] != tc.want || out["next_args"] == nil {
			t.Errorf("%s: %s", tc.name, text)
		}
	}
	if err := s.SetToolsets([]string{"vm"}); err != nil {
		t.Fatal(err)
	}
	text, _ := s.callHandler(context.Background(), s.handlers["pg_create"], "pg_create", map[string]any{})
	if strings.Contains(text, "next_tool") || strings.Contains(text, "next_args") || strings.Contains(text, "pg_list") {
		t.Fatal(text)
	}
}
