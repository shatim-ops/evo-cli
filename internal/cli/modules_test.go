// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/config"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/gateway"
	"github.com/shatim-ops/evo-cli/internal/gatewayworld"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/journal"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

type mountedFixture struct {
	loads, calls atomic.Int32
	dir          string
	tokens       gateway.TokenSource
	read         tools.ExternalRead
}

func mountFixture(t *testing.T) *mountedFixture {
	t.Helper()
	f := &mountedFixture{}
	op := gateway.Operation{ID: gateway.Identifier{EN: "Item ID", RU: "Идентификатор", MinLength: 1, MaxLength: 8}}
	input := op.UserInputSchema()
	b, _ := json.Marshal(input)
	var schema map[string]any
	if err := json.Unmarshal(b, &schema); err != nil {
		t.Fatal(err)
	}
	f.read = tools.ExternalRead{External: true, Group: "widget", Name: "widget_item_get", Verb: "item-get", Title: "Read item", DescriptionEN: "Read item.", DescriptionRU: "Получить объект",
		GroupHelpEN: "Object records", GroupHelpRU: "Объекты", IDArgName: "id", IDDescriptionRU: "Идентификатор", InputSchema: schema,
		FieldNotesEN: []string{"Record state"}, FieldNotesRU: []string{"Состояние объекта"},
		ValidateArgs: func(args map[string]any) error {
			if err := input.Validate(args); err != nil {
				return clerrors.New(clerrors.CodeUsage, err.Error(), "")
			}
			return nil
		},
		Handler: func(ctx context.Context, args map[string]any) (string, bool) {
			f.calls.Add(1)
			if len(args) != 2 || args["project_id"] != gatewayworld.A || ctx.Err() != nil {
				return tools.ErrResult(clerrors.New(clerrors.CodeAPIError, "wrong target", "")), true
			}
			if code, ok := map[any]string{"404": "API_ERROR", "429": "API_RATE_LIMITED", "gone": "NOT_FOUND", "offline": "API_UNREACHABLE"}[args["id"]]; ok {
				return tools.ErrResult(clerrors.New(code, "widget on_call duty", "")), true
			}
			return "{\"module_answer\":{\"id\":\"X\",\"name\":\"alpha\"},\"_untrusted\":[\"module_answer\"]}", false
		}}
	saved, lang := mountModules, i18n.Lang()
	t.Cleanup(func() { mountModules = saved; i18n.SetLang(lang) })
	mountModules = func(dir, core string, names gateway.Namespace, tokens gateway.TokenSource) (gateway.Result, []tools.ExternalRead, error) {
		f.dir, f.tokens = dir, tokens
		f.loads.Add(1)
		if filepath.Base(dir) == "bad" {
			return gateway.Result{}, nil, errors.New("unsafe catalog")
		}
		snapshot := gateway.Result{Modules: []gateway.Module{{Manifest: gateway.Manifest{Module: "widget", Group: "widget", Owner: "team", OnCall: "duty", Endpoint: "https://widget.invalid/private"}}}}
		return snapshot, []tools.ExternalRead{f.read}, nil
	}
	return f
}

func TestModulesCLIParity(t *testing.T) {
	cloud := setupCLI(t)
	f := mountFixture(t)
	for _, args := range [][]string{
		{"widget", "item-get", "X"},
		{"tools", "call", "widget_item_get", "--arg", "id=X"},
	} {
		code, out, errOut := runCLI(t, "", append([]string{"--modules", "bad", "--modules=catalog", "--project-id", gatewayworld.A, "--json"}, args...)...)
		var obj map[string]any
		if code != 0 || json.Unmarshal([]byte(out), &obj) != nil || obj["module_answer"] == nil || obj["_untrusted"] == nil || strings.Contains(out, "project_id") {
			t.Fatalf("cli %v: %d %s %s", args, code, out, errOut)
		}
		if filepath.Base(f.dir) != "catalog" {
			t.Fatal("wrong catalog")
		}
		if s, ok := f.tokens.(gateway.FileTokenSource); !ok || filepath.Base(s.Dir) != "module-tokens" {
			t.Fatal("implicit token source")
		}
	}
	if f.calls.Load() != 2 || cloud.iamCalls.Load() != 0 {
		t.Fatal("unexpected IAM or call count")
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"tools", "list", "--group", "widget"}, "widget_item_get"},
		{[]string{"tools", "describe", "widget_item_get"}, "Record state"},
		{[]string{"agent", "skill", "--group", "widget"}, "Record state"},
		{[]string{"agent", "skill"}, "widget"},
		{[]string{"widget", "item-get", "--help"}, "Record state"},
	} {
		code, out, errOut := runCLI(t, "", append([]string{"--json", "--modules", "catalog", "--module-token-source=env"}, tc.args...)...)
		if code != 0 || !strings.Contains(out, tc.want) {
			t.Fatalf("%v %d %s %.160s", tc.args, code, errOut, out)
		}
		if _, ok := f.tokens.(gateway.EnvTokenSource); !ok {
			t.Fatal("env not selected")
		}
	}
	for id, want := range map[string]int{"gone": 4, "404": 5, "429": 5, "offline": 1, "canary-value": 1} {
		code, out, errOut := runCLI(t, "", "--json", "--modules", "catalog", "--project-id", gatewayworld.A, "widget", "item-get", id)
		if code != want || out != "" || strings.Contains(errOut, id) || id == "canary-value" && !strings.Contains(errOut, "id") {
			t.Errorf("%q: %d %s %s", id, code, out, errOut)
		}
	}
	for _, raw := range []string{`{"id":"canary","\u0069d":"X"}`, `{"id":"X","project_id":null}`} {
		code, out, errOut := runCLI(t, "", "--modules", "catalog", "--project-id", gatewayworld.A, "--json", "tools", "call", "widget_item_get", "--args-json", raw)
		if code != 1 || out != "" || !strings.Contains(errOut, "USAGE") || strings.Contains(errOut, "canary") {
			t.Fatalf("ambiguous arguments %s %s", out, errOut)
		}
	}
	if cloud.iamCalls.Load() != 0 {
		t.Fatal("IAM reached")
	}
}

func TestModulesEarlyFlagsAndIsolation(t *testing.T) {
	cloud := setupCLI(t)
	f := mountFixture(t)
	for _, args := range [][]string{
		{"version"}, {"--", "--modules", "bad"}, {"k8s", "kubectl", "cluster", "--modules", "bad"},
		{"--profile", "--modules", "version"}, {"tools", "call", "widget_item_get", "--arg", "--modules", "bad"},
		{"mcp", "--modules", "bad", "--toolsets", "all"}, {"mcp", "--modules", "bad", "--read-only"},
		{"mcp", "--modules", "bad", "--toolsets", "widget", "--dry-run"},
		{"--modules", "bad", "mcp", "--http", ":0", "--toolsets", "widget"},
		{"mcp", "--http=:0", "--modules", "bad", "--toolsets", "widget"},
	} {
		runCLI(t, "", args...)
		if f.loads.Load() != 0 {
			t.Fatalf("mounted for %v", args)
		}
	}
	_, diagnostic, warnings := runCLI(t, "", "doctor", "--json", "--modules", "catalog", "--module-token-source", "invalid-source-canary")
	if f.loads.Load() != 0 || !strings.Contains(diagnostic, "--module-token-source") || strings.Contains(diagnostic+warnings, "invalid-source-canary") {
		t.Fatal("source selector accepted, echoed or replaced an invalid choice")
	}
	code, out, errOut := runCLI(t, "", "--modules", "bad", "version")
	if code != 0 || out == "" {
		t.Fatalf("built-in: %d %s", code, errOut)
	}
	saveProfile(t, "default", gatewayworld.A)
	for _, args := range [][]string{{"widget", "item-get", "X"}, {"tools", "call", "widget_item_get"}} {
		runCLI(t, "", append(append([]string{"__complete", "--modules", "catalog"}, args...), "--project-id", "")...)
	}
	for _, args := range [][]string{{"tools", "list"}, {"agent", "skill"}} {
		_, choices, _ := runCLI(t, "", "__complete", "--modules", "catalog", args[0], args[1], "--group", "wid")
		if !strings.Contains(choices, "widget") {
			t.Errorf("group completion %v: %.120s", args, choices)
		}
	}
	if cloud.iamCalls.Load() != 0 || cloud.orgCalls.Load() != 0 || f.calls.Load() != 0 {
		t.Fatal("Tab reached cloud or module")
	}
	for _, dir := range []string{"bad", "catalog"} {
		_, out, errOut = runCLI(t, "", "doctor", "--json", "--modules", dir)
		if dir == "bad" && !strings.Contains(out, "unsafe catalog") || dir == "catalog" && !strings.Contains(out, "host=widget.invalid owner=team on_call=duty") || strings.Contains(out, "/private") {
			t.Fatalf("doctor %.600s %.140s", out, errOut)
		}
	}
}

func TestModulesStdioSelectionAndProjectPin(t *testing.T) {
	cloud := setupCLI(t)
	f := mountFixture(t)
	t.Setenv("CLOUDRU_PROJECT_ID", gatewayworld.A)
	request := "{\"jsonrpc\":\"2.0\",\"id\":0,\"method\":\"initialize\",\"params\":{\"protocolVersion\":\"2025-06-18\"}}\n{\"jsonrpc\":\"2.0\",\"method\":\"notifications/initialized\"}\n" + "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"tools/call\",\"params\":{\"name\":\"widget_item_get\",\"arguments\":{\"id\":\"X\"}}}\n"
	for _, groups := range []string{"widget", "all,widget", "widget,all", "all", "vm"} {
		code, out, errOut := runCLI(t, request, "mcp", "--modules", "catalog", "--read-only", "--toolsets", groups)
		enabled := strings.Contains(groups, "widget")
		if code != 0 || !json.Valid([]byte(strings.Split(strings.TrimSpace(out), "\n")[0])) || strings.Contains(out, "widget.invalid") || strings.Contains(errOut, "/private") || strings.Contains(errOut, "host=widget.invalid") != enabled || strings.Contains(out, "alpha") != enabled || strings.Contains(out, "-32602") == enabled {
			t.Fatalf("stdio %s %d %s %s", groups, code, out, errOut)
		}
	}
	srv, err := moduleServer([]string{gatewayworld.A}, []tools.ExternalRead{f.read})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.SetToolsets([]string{"widget"}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLOUDRU_PROJECT_ID", gatewayworld.B)
	t.Setenv("CLOUDRU_KEY_ID", fakeKeyID)
	t.Setenv("CLOUDRU_SECRET", fakeSecret)
	for _, allowed := range []bool{true, false} {
		req := request
		if !allowed {
			req = strings.Replace(req, "\"id\":\"X\"", fmt.Sprintf("\"id\":\"X\",\"project_id\":%q", gatewayworld.B), 1)
		}
		var out strings.Builder
		if err := srv.RunContext(t.Context(), strings.NewReader(req), &out); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(out.String(), "alpha") != allowed || !strings.Contains(out.String(), "config_changed") {
			t.Fatalf("pin: %s", out.String())
		}
	}
	if cloud.iamCalls.Load() != 0 || f.calls.Load() != 4 {
		t.Fatalf("IAM %d calls %d", cloud.iamCalls.Load(), f.calls.Load())
	}
}

func TestModulesCancelCLI(t *testing.T) {
	setupCLI(t)
	f := mountFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f.read.Handler = func(ctx context.Context, args map[string]any) (string, bool) {
		cancel()
		return tools.ErrResult(ctx.Err()), true
	}
	code, out, _ := runCLIWith(t, func(args []string) int { return runContext(ctx, args) }, "", "--json", "--modules", "catalog", "--project-id", gatewayworld.A, "widget", "item-get", "X")
	if code != 130 || out != "" {
		t.Fatalf("cancelled read: %d %s", code, out)
	}
}

func TestModulesMissingProject(t *testing.T) {
	setupCLI(t)
	f := mountFixture(t)
	code, _, _ := runCLI(t, "", "--json", "--modules", "catalog", "widget", "item-get", "X")
	if code == 0 || f.calls.Load() != 0 {
		t.Fatal("missing project passed")
	}
}

func TestModulesReadOnlyReceiptsAndJournal(t *testing.T) {
	setupCLI(t)
	mountFixture(t)
	root, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	dir := intent.Dir(root)
	_, err = intent.Open(dir, intent.Intent{Tool: "dns_record_create", Name: "old\x00a", ProjectID: gatewayworld.A, Counts: true, PID: 99999999, StartedAt: clock.Now().UTC().Add(-2 * time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	before := snapshotDirTreeBytes(t, dir)
	if err := config.SetJournal(true); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLOUDRU_PROJECT_ID", gatewayworld.A)
	for _, args := range [][]string{{"widget", "item-get", "probe"}, {"tools", "call", "widget_item_get", "--arg", "id=probe"}, {"mcp", "--toolsets", "widget"}} {
		stdin := "{\"jsonrpc\":\"2.0\",\"id\":0,\"method\":\"initialize\",\"params\":{\"protocolVersion\":\"2025-06-18\"}}\n{\"jsonrpc\":\"2.0\",\"method\":\"notifications/initialized\"}\n{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"tools/call\",\"params\":{\"name\":\"widget_item_get\",\"arguments\":{\"id\":\"probe\"}}}\n"
		code, out, errOut := runCLI(t, stdin, append([]string{"--modules", "catalog", "--json"}, args...)...)
		if code != 0 || !strings.Contains(out, "alpha") {
			t.Fatalf("%v: %s %s", args, out, errOut)
		}
		assertTreeUnchanged(t, "external read", before, snapshotDirTreeBytes(t, dir))
		if len(journalLines(t, root)) != 0 {
			t.Fatal("mutation recorded")
		}
	}
	data, err := os.ReadFile(journal.Path())
	if err != nil || strings.Count(string(data), "widget_item_get") != 3 || strings.Contains(string(data), "probe") || strings.Contains(string(data), "alpha") {
		t.Fatalf("journal metadata: %v", err)
	}
}
