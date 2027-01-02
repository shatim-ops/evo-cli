// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/tools"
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

func TestVerifiedReadStepFilteredAnswers(t *testing.T) {
	was := binaryAvailable
	t.Cleanup(func() { binaryAvailable = was })
	present := false
	binaryAvailable = func(string) bool { return present }
	s := newTestServer(t)
	s.restrictForHTTP(false)
	answer := func(name string, out map[string]any) string {
		t.Helper()
		text, _ := s.callHandler(t.Context(), func(context.Context, map[string]any) (string, bool) { return mustJSON(t, out), false }, name, nil)
		return text
	}
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"k8s_kubectl", map[string]any{"args": "get pods"}},
		{"k8s_helm", map[string]any{"action": "status", "release": "web"}},
	} {
		tc.args["cluster_id"] = "00000000-0000-4000-8000-000000000001"
		out := map[string]any{"next_tool": tc.name, "next_args": tc.args, "next": "Check " + tc.name + " and k8s_kubectl"}
		if got := answer(tc.name, out); strings.Contains(got, "k8s_") {
			t.Fatal(got)
		}
	}
	if got := answer("k8s_add_addon", map[string]any{"note": "Check k8s_kubectl"}); strings.Contains(got, "k8s_kubectl") {
		t.Fatal(got)
	}
	present = true
	s.SetReadOnly()
	for _, tc := range []struct {
		name, key, value string
		want             bool
	}{
		{"k8s_kubectl", "args", "get pods", true},
		{"k8s_kubectl", "args", "config view", false},
		{"k8s_kubectl", "args", "get secret db -o yaml", false},
		{"k8s_helm", "action", "status", true},
		{"k8s_helm", "action", "uninstall", false},
	} {
		args := map[string]any{"cluster_id": "00000000-0000-4000-8000-000000000001", tc.key: tc.value}
		if tc.name == "k8s_helm" {
			args["release"] = "web"
		}
		got := answer(tc.name, map[string]any{"next_tool": tc.name, "next_args": args})
		if strings.Contains(got, tc.name) != tc.want {
			t.Errorf("%v: %s", tc, got)
		}
	}
	s = newTestServer(t)
	out := map[string]any{"next_tool": "sg_rule_create", "next_args": map[string]any{}, "note": "Use sg_rule_create"}
	if err := s.SetToolsets([]string{"deploy"}); err != nil {
		t.Fatal(err)
	}
	if got := answer("open_ports", out); strings.Contains(got, "sg_rule_create") {
		t.Fatal(got)
	}
	if err := s.SetToolsets([]string{"deploy", "vpc"}); err != nil {
		t.Fatal(err)
	}
	if got := answer("open_ports", out); !strings.Contains(got, "sg_rule_create") {
		t.Fatal(got)
	}
}

func TestVerifiedReadStepAddressAndApproval(t *testing.T) {
	s := newTestServer(t)
	s.restrictForHTTP(false)
	for _, groups := range [][]string{nil, {"deploy"}, {"deploy", "vpc"}} {
		if err := s.SetToolsets(groups); err != nil {
			t.Fatal(err)
		}
		got, _ := s.callHandler(t.Context(), func(context.Context, map[string]any) (string, bool) {
			return `{"status":"confirmation_required","message":"Check list_floating_ips. Reserve another for 123 ₽?","interrupted":{"calls":1,"floating_ip_monthly_rub":123,"read_tool":"list_floating_ips"}}`, true
		}, "deploy", nil)
		if strings.Contains(got, "list_floating_ips") != (len(groups) != 1) || !strings.Contains(got, "Reserve another for 123 ₽?") || !strings.Contains(got, "floating_ip_monthly_rub") {
			t.Fatal(got)
		}
	}
	for _, field := range []string{`"going_on":{}`, `"interrupted":true`, `"repeat_of":{}`} {
		got := withApprovalNoteFor("pg_create", nil, `{"status":"confirmation_required",`+field+`}`)
		if !strings.Contains(got, "Do not retry") || strings.Contains(got, "suggested read") || strings.Contains(got, "listed read_tool") {
			t.Fatal(got)
		}
	}
}

func TestVerifiedReadStepEngineErrors(t *testing.T) {
	s := newTestServer(t)
	check := func(source, next, reason, cause string, args map[string]any, want string) {
		t.Helper()
		out := map[string]any{"reason": reason, "cause": cause, "next_tool": next, "next_args": args}
		if path, ok := args["compose_file"].(string); ok {
			out["hint"] = "Resume with " + path
		}
		input := mustJSON(t, out)
		got, bad := s.callHandler(t.Context(), func(context.Context, map[string]any) (string, bool) { return input, true }, source, nil)
		var answer map[string]any
		if !bad || json.Unmarshal([]byte(got), &answer) != nil || answer["reason"] != reason {
			t.Fatal(got)
		}
		if want == "" {
			if answer["next_tool"] != nil || answer["next_args"] != nil || strings.Contains(got, "outside-compose.yaml") {
				t.Errorf("%s -> %s leaked: %s", source, next, got)
			}
			return
		}
		if answer["next_tool"] != want || mustJSON(t, answer["next_args"]) != mustJSON(t, args) {
			t.Errorf("%s -> %s: %s", source, want, got)
		}
	}
	vm := map[string]any{"vm_id": "00000000-0000-4000-8000-000000000001"}
	compose := map[string]any{"compose_file": "compose.yaml", "compose_hash": "abc", "confirmed": true}
	outside := map[string]any{"compose_file": "../outside-compose.yaml"}
	plan := map[string]any{"plan_id": "plan-1", "confirmed": true}
	for _, http := range []bool{false, true} {
		if http {
			s.restrictForHTTP(false)
		}
		for _, name := range []string{"deploy", "logs"} {
			check(name, "vm_start", "SSH_TIMEOUT", "vm_stopped", vm, "vm_start")
		}
		check("logs", "vm_get", "SSH_TIMEOUT", "vm_in_transition", vm, "vm_get")
		check("logs", "deploy", "DEPLOY_IN_PROGRESS", "", compose, "deploy")
		check("logs", "deploy_apply", "DEPLOY_IN_PROGRESS", "", plan, "deploy_apply")
		if http {
			check("logs", "deploy", "DEPLOY_IN_PROGRESS", "", outside, "")
		} else {
			check("logs", "deploy", "DEPLOY_IN_PROGRESS", "", outside, "deploy")
		}
	}
	if err := s.SetToolsets([]string{"deploy"}); err != nil {
		t.Fatal(err)
	}
	check("logs", "vm_start", "SSH_TIMEOUT", "vm_stopped", vm, "")
	if err := s.SetToolsets([]string{"deploy", "vm"}); err != nil {
		t.Fatal(err)
	}
	s.SetReadOnly()
	check("logs", "vm_start", "SSH_TIMEOUT", "vm_stopped", vm, "vm_get")
	check("logs", "deploy", "DEPLOY_IN_PROGRESS", "", compose, "")
	check("logs", "deploy_apply", "DEPLOY_IN_PROGRESS", "", plan, "")
}

func TestVerifiedReadStepDirectoryModule(t *testing.T) {
	const project = "00000000-0000-4000-8000-0000000000ab"
	root := t.TempDir()
	t.Setenv("HOME", root)
	list := tools.ExternalOp{
		External: true, Kind: "list", Group: "sample", Name: "sample_list", Verb: "list",
		Module: "sample", Version: "1", ManifestSHA256: strings.Repeat("a", 64), Address: "https://example.invalid",
		GroupHelpRU: "Записи", GroupHelpEN: "Entries", DescriptionRU: "Список", DescriptionEN: "List",
		InputSchema: map[string]any{"type": "object", "additionalProperties": false,
			"properties": map[string]any{"project_id": map[string]any{"type": "string", "format": "uuid"}}},
		ValidateArgs: func(map[string]any) error { return nil },
		Handler: func(context.Context, map[string]any) (string, bool) {
			t.Error("automatic module read")
			return "{}", false
		},
	}
	create := list
	create.Name, create.Verb, create.Kind, create.Handler = "sample_create", "create", "mutation", nil
	create.MutationKind, create.ObjectKind, create.ReadAfter, create.TokenSource = "create", "entry", list.Name, "env"
	create.CallerFingerprint = func(context.Context) (string, error) { return "fixture", nil }
	create.Plan = func(context.Context, map[string]any) (map[string]any, error) { return nil, nil }
	cut := false
	create.Send = func(ctx context.Context, args map[string]any, begin func() error) (string, bool) {
		if err := begin(); err != nil {
			return tools.ErrResult(err), true
		}
		if err := httpretry.NoteWriteStrict(ctx); err != nil {
			return tools.ErrResult(err), true
		}
		if cut {
			return `{"reason":"API_UNREACHABLE","error":"cut"}`, true
		}
		return mustJSON(t, map[string]any{"status": "created", "id": "a", "module_answer": map[string]any{"id": "a"},
			"next_tool": list.Name, "next_args": map[string]any{"project_id": args["project_id"]}}), false
	}
	newServer := func(t *testing.T) *Server {
		reg, err := tools.NewWithExternal(func(map[string]any) (*engine.Engine, error) {
			e := &engine.Engine{StateDir: root}
			e.Config.ProjectID = project
			return e, nil
		}, []tools.ExternalOp{create, list})
		if err != nil {
			t.Fatal(err)
		}
		s := NewWithRegistry(reg, "test")
		s.SetStateDir(root)
		s.SetProjectPolicy(projectscope.New([]string{project}))
		if err := s.SetToolsets([]string{list.Group}); err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := newServer(t)
	send := func(args map[string]any) map[string]any {
		t.Helper()
		preview, _, failed := callMCPTool(t, s, create.Name, args)
		if !failed || preview["preview_id"] == nil {
			t.Fatal("missing preview", preview["reason"])
		}
		args["confirmed"], args["preview_id"] = true, preview["preview_id"]
		out, _, failed := callMCPTool(t, s, create.Name, args)
		if failed != cut {
			t.Fatal("unexpected mutation result", out["reason"])
		}
		return out
	}
	for _, args := range []map[string]any{{}, {"project_id": strings.ToUpper(project)}} {
		out := send(args)
		next, _ := out["next_args"].(map[string]any)
		if out["next_tool"] != list.Name || len(next) != 1 || next["project_id"] != project {
			t.Fatal("missing canonical project in follow-up", next)
		}
	}
	cut = true
	send(map[string]any{})
	out, raw, failed := callMCPTool(t, s, create.Name, map[string]any{})
	info, _ := out["interrupted"].(map[string]any)
	if !failed || out["status"] != "confirmation_required" || info["read_tool"] != list.Name || out["next_tool"] != nil || out["next_args"] != nil {
		t.Fatal("expected a manual recovery hint only")
	}
	// Recheck the same interrupted response under each transport restriction.
	for _, mode := range []string{"toolsets", "http", "read-only"} {
		t.Run(mode, func(t *testing.T) {
			server := newServer(t)
			switch mode {
			case "toolsets":
				if err := server.SetToolsets([]string{"vm"}); err != nil {
					t.Fatal(err)
				}
			case "http":
				server.DisableHTTPModules()
			case "read-only":
				server.SetReadOnly()
			}
			text, _ := server.callHandler(t.Context(), func(context.Context, map[string]any) (string, bool) { return raw, true }, create.Name, nil)
			var filtered map[string]any
			if json.Unmarshal([]byte(text), &filtered) != nil {
				t.Fatal("invalid recovery response")
			}
			interrupted, _ := filtered["interrupted"].(map[string]any)
			if interrupted == nil || interrupted["read_tool"] != nil || filtered["next_tool"] != nil || filtered["next_args"] != nil {
				t.Errorf("interrupted=%t read=%v next=%v args=%t", interrupted != nil, interrupted["read_tool"], filtered["next_tool"], filtered["next_args"] != nil)
			}
		})
	}
}
