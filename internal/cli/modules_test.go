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
	"slices"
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
			if code, ok := map[any]string{"local": "CONFIG_INVALID", "404": "API_ERROR", "429": "API_RATE_LIMITED", "gone": "NOT_FOUND", "offline": "API_UNREACHABLE"}[args["id"]]; ok {
				return tools.ErrResult(clerrors.New(code, "widget on_call duty", "")), true
			}
			return "{\"module_answer\":{\"id\":\"X\",\"name\":\"alpha\"},\"_untrusted\":[\"module_answer\"]}", false
		}}
	saved, lang := mountModules, i18n.Lang()
	t.Cleanup(func() { mountModules = saved; i18n.SetLang(lang) })
	mountModules = func(dir, core string, names gateway.Namespace, tokens gateway.TokenSource) (gateway.Result, []tools.ExternalRead, error) {
		f.dir, f.tokens = dir, tokens
		f.loads.Add(1)
		switch filepath.Base(dir) {
		case "expired":
			return gateway.Result{}, nil, errors.New("expired catalog")
		case "bad":
			return gateway.Result{}, nil, errors.New("unsafe catalog")
		}
		snapshot := gateway.Result{Modules: []gateway.Module{{Manifest: gateway.Manifest{Module: "widget", Group: "widget", Owner: "team", OnCall: "duty", Endpoint: "https://widget.cloud.ru/mcp"}}}}
		if filepath.Base(dir) == "partial" {
			snapshot.Rejected = []gateway.Rejection{{Module: "sample", Cause: errors.New("invalid declaration")}}
		}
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
		code, out, errOut := runCLI(t, "", append([]string{"--modules", "bad", "--modules=catalog", "--module-token-source", "file", "--project-id", gatewayworld.A, "--json"}, args...)...)
		var obj map[string]any
		if code != 0 || json.Unmarshal([]byte(out), &obj) != nil || obj["module_answer"] == nil || obj["_untrusted"] == nil || strings.Contains(out, "project_id") {
			t.Fatalf("cli %v: %d %s %s", args, code, out, errOut)
		}
		if filepath.Base(f.dir) != "catalog" {
			t.Fatal("wrong catalog")
		}
		if s, ok := f.tokens.(gateway.FileTokenSource); !ok || filepath.Base(s.Dir) != "module-tokens" {
			t.Fatal("file token source")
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
	for id, want := range map[string]int{"local": 2, "gone": 4, "404": 5, "429": 5, "offline": 1, "canary-value": 1} {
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
	if code, out, diagnostic := runCLI(t, "", "--json", "mcp", "--modules", "bad", "--toolsets", "widget"); code != 2 || out != "" || !strings.Contains(diagnostic, "CONFIG_INVALID") {
		t.Fatalf("invalid catalog: %d %.120s", code, diagnostic)
	}
	code, out, errOut := runCLI(t, "", "--modules", "bad", "version")
	if code != 0 || out == "" {
		t.Fatalf("built-in: %d %s", code, errOut)
	}
	saveProfile(t, "default", gatewayworld.A)
	for _, args := range [][]string{{"widget"}, {"widget", "item-get", "X"}, {"tools", "call", "widget_item_get"}} {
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
		if dir == "bad" && !strings.Contains(out, "unsafe catalog") || dir == "catalog" && !strings.Contains(out, "host=widget.cloud.ru owner=team on_call=duty") || strings.Contains(out, "/mcp") {
			t.Fatalf("doctor %.600s %.140s", out, errOut)
		}
	}
}

func TestModulesFlagValues(t *testing.T) {
	setupCLI(t)
	f := mountFixture(t)
	// Construct the same tree as a real invocation but do not run the
	// requested workload. Counting mounts catches even an offline probe.
	for _, args := range [][]string{
		{"s3", "objects", "--prefix", "--modules", "my-bucket"},
		{"s3", "ls", "--prefix", "--modules", "my-bucket"},
		{"vm", "list", "--name", "--modules", "my-vm"},
		{"logs", "-s", "--modules", "web"},
		{"logs", "-n", "--modules", "10"},
		{"deploy", "-f", "--modules", "compose.yml"},
		{"deploy", "-yf", "--modules", "compose.yml"},
		{"tools", "call", "vm_list", "--confirm-preview", "--modules", "unused"},
		{"__complete", "s3", "objects", "--prefix", "--modules", "my-bucket"},
	} {
		newRootCmd(args...)
		if f.loads.Load() != 0 {
			t.Fatalf("mistook flag value for directory: %v", args)
		}
	}
	for _, args := range [][]string{
		{"--modules", "catalog", "s3", "objects", "--prefix", "--module-token-source", "env"},
		{"--modules", "catalog", "s3", "ls", "--prefix", "--module-token-source", "env"},
		{"widget", "item-get", "--help", "--modules", "catalog"},
		{"--modules", "catalog", "logs", "-s", "--module-token-source", "env"},
		{"deploy", "-yfcompose.yml", "--modules", "catalog"},
		{"logs", "-sweb", "--modules=catalog"},
		{"s3", "objects", "--prefix=--modules", "--modules", "catalog", "my-bucket"},
		{"--modules", "catalog", "k8s", "kubectl", "cluster", "--module-token-source", "env"},
	} {
		before := f.loads.Load()
		newRootCmd(args...)
		_, profile := f.tokens.(gateway.ProfileTokenSource)
		if !profile || f.loads.Load() != before+1 || filepath.Base(f.dir) != "catalog" {
			t.Fatalf("wrong source or directory: %v", args)
		}
	}
}

func TestModulesRefusedFlags(t *testing.T) {
	cloud := setupCLI(t)
	f := mountFixture(t)
	for _, args := range [][]string{
		{"version"}, {"tools", "list"}, {"mcp"}, {"mcp", "--toolsets", "all"}, {"doctor"}, {"doctor", "--modules", "catalog"}, {"mcp", "--modules", "catalog", "--toolsets", "widget"},
	} {
		code, out, diagnostic := runCLI(t, "", append(append([]string{"--json"}, args...), "--module-token-source", "invalid-source-canary")...)
		if code != 1 || out != "" || !strings.Contains(diagnostic, "USAGE") || !strings.Contains(diagnostic, "--module-token-source") || strings.Contains(diagnostic, "invalid-source-canary") {
			t.Fatalf("%v selector: code %d, %.160s", args, code, diagnostic)
		}
	}
	for _, args := range [][]string{
		{"mcp", "--http", ":0", "--modules", "catalog"},
		{"mcp", "--http=:0", "--module-token-source=file"},
		{"mcp", "--http=:0", "--module-token-source=profile"},
		{"--module-token-source=env", "mcp", "--http=:0", "--toolsets", "all"},
		{"--modules=catalog", "mcp", "--http=:0", "--toolsets", "widget"},
	} {
		code, out, diagnostic := runCLI(t, "", append([]string{"--json"}, args...)...)
		if code != 1 || out != "" || !strings.Contains(diagnostic, "H18") || !strings.Contains(diagnostic, "USAGE") {
			t.Fatalf("%v HTTP: code %d, %.160s", args, code, diagnostic)
		}
	}
	if f.loads.Load() != 0 || f.calls.Load() != 0 || cloud.iamCalls.Load() != 0 {
		t.Fatal("rejected flags caused I/O")
	}
}

const moduleRequest = "{\"jsonrpc\":\"2.0\",\"id\":0,\"method\":\"initialize\",\"params\":{\"protocolVersion\":\"2025-06-18\"}}\n{\"jsonrpc\":\"2.0\",\"method\":\"notifications/initialized\"}\n" + "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"tools/call\",\"params\":{\"name\":\"widget_item_get\",\"arguments\":{\"id\":\"X\"}}}\n"

func TestModulesStdioSelectionAndProjectPin(t *testing.T) {
	cloud := setupCLI(t)
	f := mountFixture(t)
	t.Setenv("CLOUDRU_PROJECT_ID", gatewayworld.A)
	request := moduleRequest
	for _, groups := range []string{"widget", "all,widget", "widget,all", "all", "vm"} {
		code, out, errOut := runCLI(t, request, "mcp", "--modules", "catalog", "--read-only", "--toolsets", groups)
		enabled := strings.Contains(groups, "widget")
		if code != 0 || !json.Valid([]byte(strings.Split(strings.TrimSpace(out), "\n")[0])) || strings.Contains(out, "widget.cloud.ru") || strings.Contains(errOut, "/mcp") || strings.Contains(errOut, "host=widget.cloud.ru") != enabled || strings.Contains(out, "alpha") != enabled || strings.Contains(out, "-32602") == enabled {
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
	if code, out, errOut := runCLI(t, "", "--modules", "catalog", "widget"); code != 0 || !strings.Contains(out, "item-get") {
		t.Fatalf("group: %d %.140s %.140s", code, out, errOut)
	}
	assertTreeUnchanged(t, "external group", before, snapshotDirTreeBytes(t, dir))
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

func TestModulesCatalogFailure(t *testing.T) {
	setupCLI(t)
	mountFixture(t)
	for _, args := range [][]string{
		{"widget", "item-get", "X"},
		{"tools", "call", "widget_item_get", "--arg", "id=X"},
		{"tools", "describe", "widget_item_get"},
		{"tools", "list", "--group", "widget"},
	} {
		code, out, stderr := runCLI(t, "", append([]string{"--json", "--modules", "bad"}, args...)...)
		n, reason, msg := cliJSONError(t, stderr)
		if code != 2 || n != 2 || reason != clerrors.CodeConfigInvalid || msg != "unsafe catalog" || out != "" {
			t.Errorf("%v: exit %d, %s %s", args, code, out, stderr)
		}
	}
	for _, args := range [][]string{{"--help"}, {"tools", "list", "--group", "vm"}, {"tools", "describe", "vm_get"}} {
		code, out, stderr := runCLI(t, "", append([]string{"--modules", "bad"}, args...)...)
		if code != 0 || out == "" {
			t.Errorf("%v: exit %d, %s", args, code, stderr)
		}
	}
	saveProfile(t, "default", gatewayworld.A)
	code, out, stderr := runCLI(t, "", "--modules", "bad", "--json", "doctor")
	var report struct {
		OK     bool
		Checks []tools.DoctorCheck
	}
	if code != 0 || json.Unmarshal([]byte(out), &report) != nil || !report.OK {
		t.Fatalf("doctor: exit %d, %s %s", code, out, stderr)
	}
	for _, check := range report.Checks {
		if check.Name == "modules" && check.Status == tools.CheckWarn && check.Detail == "unsafe catalog" {
			return
		}
	}
	t.Fatal("missing module warning")
}

func TestModulesDirectoryUsage(t *testing.T) {
	setupCLI(t)
	f := mountFixture(t)
	dir := filepath.Join(config.DefaultDir(), "module-tokens")
	for _, args := range [][]string{
		{"widget", "item-get", "X"},
		{"tools", "call", "widget_item_get"},
		{"mcp", "--toolsets", "widget"},
		{"mcp", "--toolsets", "all,widget"},
	} {
		code, out, stderr := runCLI(t, "", append([]string{"--json", "--modules", dir, "--module-token-source", "file"}, args...)...)
		n, reason, msg := cliJSONError(t, stderr)
		if code != 1 || n != 1 || reason != clerrors.CodeUsage || msg != "separate token and module directories required" || out != "" || f.loads.Load() != 0 {
			t.Errorf("%v: exit %d, %s %s", args, code, out, stderr)
		}
	}
}

// Exercise the source selected by the real CLI after project admission.
// The signed catalog and HTTPS exchange are covered in gateway's TLS bench.
func (f *mountedFixture) requireToken(want string) {
	next := f.read.Handler
	f.read.Handler = func(ctx context.Context, args map[string]any) (string, bool) {
		token, err := f.tokens.Token(ctx, "EVO_MODULE_WIDGET_TOKEN")
		if err != nil {
			return tools.ErrResult(err), true
		}
		if token != want {
			return tools.ErrResult(clerrors.New(clerrors.CodeAPIError, "unexpected token", "")), true
		}
		return next(ctx, args)
	}
}

func TestModulesDefaultProfile(t *testing.T) {
	cloud := setupCLI(t)
	f := mountFixture(t)
	f.requireToken("fixture-iam-token-cli-" + fakeKeyID)
	saveProfile(t, "chosen", gatewayworld.A)
	t.Setenv("CLOUDRU_PROFILE", "missing")
	t.Setenv("EVO_MODULE_WIDGET_TOKEN", "wrong-source")
	for _, args := range [][]string{
		{"widget", "item-get", "X", "--profile", "chosen"},
		{"--profile=chosen", "--module-token-source=profile", "tools", "call", "widget_item_get", "--arg", "id=X"},
	} {
		code, out, diagnostic := runCLI(t, "", append([]string{"--modules", "catalog", "--json"}, args...)...)
		if code != 0 || !strings.Contains(out, "module_answer") || strings.Contains(out+diagnostic, fakeSecret) || strings.Contains(out+diagnostic, fakeKeyID) {
			t.Fatal("selected profile read failed or leaked credentials")
		}
	}
	if f.calls.Load() != 2 || cloud.iamCalls.Load() != 1 || tokenProvider(config.Config{Profile: "chosen", KeyID: fakeKeyID, Secret: fakeSecret}).Exchanges() != 1 {
		t.Fatal("not sharing the selected profile's IAM cache")
	}
}

func TestModulesOfflineAndIAMRefusal(t *testing.T) {
	cloud := setupCLI(t)
	f := mountFixture(t)
	f.requireToken("unused")
	t.Setenv("CLOUDRU_PROJECT_ID", gatewayworld.A)
	for _, tc := range []struct {
		args []string
		want string
		exit int
	}{
		{[]string{"widget", "item-get", "--help"}, "Record state", 0},
		{[]string{"tools", "list", "--group", "widget"}, "widget_item_get", 0},
		{[]string{"doctor"}, "host=widget.cloud.ru", clerrors.ExitAuth},
	} {
		code, out, _ := runCLI(t, "", append([]string{"--modules", "catalog", "--json"}, tc.args...)...)
		if code != tc.exit || !strings.Contains(out, tc.want) {
			t.Fatalf("offline %v: exit %d", tc.args, code)
		}
	}
	for _, login := range []bool{false, true} {
		if login {
			saveProfile(t, "default", gatewayworld.A)
			cloud.iamStatus = 401
		}
		code, out, diagnostic := runCLI(t, "", "--json", "--modules", "catalog", "widget", "item-get", "X")
		reason, why := clerrors.CodeAuthRequired, "evo login"
		if login {
			reason, why = clerrors.CodeAuthFailed, "IAM rejected profile credentials"
		}
		if code != 2 || out != "" || !strings.Contains(diagnostic, reason) || !strings.Contains(diagnostic, why) ||
			strings.Contains(diagnostic, "on_call") || strings.Contains(diagnostic, fakeSecret) || strings.Contains(diagnostic, config.Dir()) ||
			f.calls.Load() != 0 || cloud.iamCalls.Load() != map[bool]int32{false: 0, true: 1}[login] {
			t.Fatal("unsafe or repeated IAM failure")
		}
	}
}

func TestModulesIsolatedSources(t *testing.T) {
	cloud := setupCLI(t)
	f := mountFixture(t)
	// Neither a broken credentials file nor a malformed legacy IAM key
	// should interfere with the explicitly selected module token.
	t.Setenv("CLOUDRU_PROJECT_ID", gatewayworld.A)
	t.Setenv("CLOUDRU_API_KEY", "malformed")
	if err := config.WriteFilePrivate(config.CredentialsPath(), []byte("broken: [")); err != nil {
		t.Fatal(err)
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"HOME", "XDG_CONFIG_HOME", "AppData"} {
		t.Setenv(k, root)
	}
	const ref = "EVO_MODULE_WIDGET_TOKEN"
	t.Setenv(ref, "from-env")
	dir := filepath.Join(config.DefaultDir(), "module-tokens")
	if err := config.MkdirPrivate(dir); err != nil {
		t.Fatal(err)
	}
	if err := config.WriteFilePrivate(filepath.Join(dir, ref), []byte("from-file")); err != nil {
		t.Fatal(err)
	}
	original := f.read.Handler
	for _, source := range []string{"file", "env"} {
		f.read.Handler = original
		f.requireToken("from-" + source)
		code, out, diagnostic := runCLI(t, "", "--json", "--modules", "catalog", "--module-token-source", source, "widget", "item-get", "X")
		if code != 0 || !strings.Contains(out, "module_answer") || cloud.iamCalls.Load() != 0 {
			t.Fatalf("%s: exit %d, %s", source, code, diagnostic)
		}
	}
}

func TestModulesProfileStdioConfigChange(t *testing.T) {
	cloud := setupCLI(t)
	f := mountFixture(t)
	saveProfile(t, "default", gatewayworld.A)
	f.requireToken("fixture-iam-token-cli-rotated")
	_, reads, err := (moduleOptions{dir: "catalog", source: "profile"}).load(newRootCmd())
	if err != nil {
		t.Fatal(err)
	}
	srv, err := moduleServer([]string{gatewayworld.A}, reads)
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.SetToolsets([]string{"widget"}); err != nil {
		t.Fatal(err)
	}
	if cloud.iamCalls.Load() != 0 {
		t.Fatal("IAM at server startup")
	}
	if err := config.SaveProfile("default", config.Profile{ProjectID: gatewayworld.B}, config.Credentials{KeyID: "rotated", Secret: fakeSecret}); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := srv.RunContext(t.Context(), strings.NewReader(moduleRequest), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "config_changed") || !strings.Contains(out.String(), "alpha") || cloud.iamCalls.Load() != 1 || f.calls.Load() != 1 {
		t.Fatal("MCP failed to keep the original project with the rotated key")
	}
}

func TestModulesStdioCatalogFailure(t *testing.T) {
	setupCLI(t)
	f := mountFixture(t)
	init, _, _ := strings.Cut(moduleRequest, `{"jsonrpc":"2.0","id":1`)
	request := init + string(roRequest("tools/list", map[string]any{})) + "\n"
	if code, out, stderr := runCLI(t, request, "--json", "mcp", "--modules", "bad", "--toolsets", "vm,,widget"); code != 1 || out != "" || !strings.Contains(stderr, "USAGE") || f.loads.Load() != 0 {
		t.Fatalf("empty toolset: exit %d, %.200s", code, stderr)
	}
	for dir, cause := range map[string]string{"bad": "unsafe catalog", "expired": "expired catalog"} {
		for _, group := range []string{"all", "vm"} {
			code, out, stderr := runCLI(t, request, "mcp", "--modules", dir, "--toolsets", group+",widget")
			_, reply, ok := strings.Cut(out, "\n")
			if code != 0 || !ok || !strings.Contains(stderr, cause) || strings.Contains(out, cause) {
				t.Fatalf("%s %s: exit %d, %s", dir, group, code, stderr)
			}
			_, got := roDecode(t, []byte(reply))
			srv := newMCPServer(nil)
			if err := srv.SetToolsets([]string{group}); err != nil {
				t.Fatal(err)
			}
			var want []string
			for _, tool := range srv.ListTools() {
				want = append(want, tool.Name)
			}
			if !slices.Equal(got, want) || !slices.Contains(got, "vm_get") || slices.Contains(got, f.read.Name) || group == "all" && len(got) != 182 {
				t.Fatalf("%s %s: got %d tools, want %d built-ins", dir, group, len(got), len(want))
			}
		}
		code, out, stderr := runCLI(t, request, "--json", "mcp", "--modules", dir, "--toolsets", "widget")
		_, reason, msg := cliJSONError(t, stderr)
		if code != 2 || out != "" || reason != clerrors.CodeConfigInvalid || msg != cause {
			t.Fatalf("%s: exit %d, %s", dir, code, stderr)
		}
	}
}

func TestModulesRejectedHint(t *testing.T) {
	setupCLI(t)
	mountFixture(t)
	t.Setenv("CLOUDRU_PROJECT_ID", gatewayworld.A)
	code, out, stderr := runCLI(t, moduleRequest, "mcp", "--modules", "partial", "--toolsets", "widget")
	if code != 0 || !strings.Contains(out, "alpha") || strings.Contains(out, "invalid declaration") ||
		!strings.Contains(stderr, "module rejected: sample (invalid declaration); run evo doctor --modules") {
		t.Fatalf("partial admission: %d %.200s %s", code, out, stderr)
	}
	for _, args := range [][]string{
		{"sample", "get", "X"}, {"tools", "call", "sample_get"}, {"tools", "describe", "sample_get"}, {"tools", "list", "--group", "sample"},
		{"agent", "skill", "--group", "sample"}, {"tools", "call", "agent_skill", "--arg", "group=sample"},
	} {
		code, out, stderr := runCLI(t, "", append([]string{"--json", "--modules", "partial"}, args...)...)
		if code != 1 || out != "" || !strings.Contains(stderr, "USAGE") || !strings.Contains(stderr, "some modules were rejected; see 'evo doctor --modules'") {
			t.Errorf("%v: exit %d, %s", args, code, stderr)
		}
	}
}

func TestModulesAgentSetup(t *testing.T) {
	setupCLI(t)
	f := mountFixture(t)
	for _, flag := range []string{"--modules=catalog", "--module-token-source=profile"} {
		code, out, stderr := runCLI(t, "", "--json", "agent", "setup", "--print", "json", flag)
		if code != 1 || out != "" || !strings.Contains(stderr, "USAGE") || !strings.Contains(stderr, ".mcp.json") ||
			!strings.Contains(stderr, "docs/mcp.md") || f.loads.Load() != 0 {
			t.Errorf("%s: exit %d, %s", flag, code, stderr)
		}
	}
}

func TestModulesCredentialsOnlyProfile(t *testing.T) {
	cloud := setupCLI(t)
	f := mountFixture(t)
	creds := "profiles:\n  chosen:\n    key_id: " + fakeKeyID + "\n    secret: " + fakeSecret + "\n"
	if err := config.WriteFilePrivate(config.CredentialsPath(), []byte(creds)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLOUDRU_PROJECT_ID", gatewayworld.A)
	for _, args := range [][]string{
		{"widget", "item-get", "X"},
		{"mcp", "--toolsets", "widget", "--allow-project", gatewayworld.A},
	} {
		code, out, stderr := runCLI(t, moduleRequest, append([]string{"--json", "--modules", "catalog", "--profile", "chosen"}, args...)...)
		text := out + stderr
		if (args[0] == "mcp" && code != 0 || args[0] != "mcp" && code != 2) || !strings.Contains(text, "CONFIG_INVALID") ||
			!strings.Contains(text, "config.yaml") || !strings.Contains(text, "evo configure") || !strings.Contains(text, "evo login") ||
			strings.Contains(text, config.Dir()) || strings.Contains(text, fakeSecret) || f.calls.Load() != 0 || cloud.iamCalls.Load() != 0 {
			t.Errorf("%v: unexpected profile refusal, exit %d, %.400s", args, code, text)
		}
	}
}
