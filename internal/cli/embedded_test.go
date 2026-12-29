// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/gateway"
	"github.com/shatim-ops/evo-cli/internal/gatewayworld"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
)

func h18Refused(answer map[string]any) bool {
	msg, _ := answer["error"].(string)
	return answer["status"] == "error" && answer["reason"] == "USAGE" && strings.Contains(msg, "H18") && answer["preview"] == nil
}

func canceledRun(r *http.Request) *http.Response {
	id := parityArgs[runStop]["id"].(string)
	if r.Method != "GET" || r.URL.Host != "pipeline.cloud.ru" || r.URL.Path != "/public-api/v1/project/"+pvProject+"/run/"+id {
		return nil
	}
	pipeline := parityArgs[pipelineRun]["id"]
	return consentJSON(http.StatusOK, fmt.Sprintf(
		`{"id":%q,"status":"canceled","pipeline_id":%q,"branch":"main","pipeline":{"id":%q,"project_id":%q}}`, id, pipeline, pipeline, pvProject))
}

func TestEmbeddedExplicitDirectorySelection(t *testing.T) {
	cloud := setupCLI(t)
	f := mountFixture(t)
	t.Setenv("CLOUDRU_PROJECT_ID", gatewayworld.A)
	for _, source := range []string{"file", "env"} {
		code, out, diagnostic := runCLI(t, moduleRequest, "mcp", "--modules", "catalog", "--module-token-source", source, "--toolsets", "widget")
		_, fromFile := f.tokens.(gateway.FileTokenSource)
		_, fromEnv := f.tokens.(gateway.EnvTokenSource)
		if code != 0 || !strings.Contains(out, "alpha") || fromEnv != (source == "env") || fromFile != (source == "file") {
			t.Fatalf("source %s loaded %T: exit %d, stdout %.150s, stderr %.200s", source, f.tokens, code, out, diagnostic)
		}
	}
	if cloud.iamCalls.Load() != 0 || f.calls.Load() != 2 {
		t.Fatalf("explicit directory selection: IAM %d, provider %d", cloud.iamCalls.Load(), f.calls.Load())
	}
}

const (
	appDelete   = "wf_app_delete"
	appDeploy   = "wf_app_deploy"
	appUpdate   = "wf_app_update"
	pipelineRun = "wf_pipeline_run"
	runStop     = "wf_run_stop"
	gitDelete   = "repo_git_delete"
)

func TestEmbeddedSourceAndHTTPRefusals(t *testing.T) {
	cloud := setupCLI(t)
	f := mountFixture(t)
	t.Setenv(envBearerToken, "")
	for _, group := range []string{"cnapp", "repo", "wf"} {
		for _, groups := range []string{group, "all," + group, "  " + strings.ToUpper(group) + " ,all"} {
			for _, args := range [][]string{
				{"mcp", "--http", ":0", "--toolsets", groups},
				{"mcp", "--http", ":0", "--read-only", "--toolsets", groups},
				{"agent", "setup", "--client", "vscode", "--scope", "project", "--skill", "--yes", "--http", "https://localhost/mcp", "--toolsets", groups},
			} {
				code, out, diagnostic := runCLI(t, "", append([]string{"--json"}, args...)...)
				if code != 1 || out != "" || !strings.Contains(diagnostic, "H18") || !strings.Contains(diagnostic, "USAGE") {
					t.Errorf("%v: code %d, stdout %.100s, stderr %.200s", args, code, out, diagnostic)
				}
			}
		}
	}
	for _, file := range []string{filepath.Join(".vscode", "mcp.json"), "AGENTS.md"} {
		if _, err := os.Stat(file); !os.IsNotExist(err) {
			t.Fatalf("HTTP refusal must precede writes to %s: %v", file, err)
		}
	}
	for _, source := range []string{"file", "env"} {
		for _, flags := range [][]string{nil, {"--modules", "catalog"}} {
			for _, groups := range []string{"", "all", "all,widget", "widget,repo", "cnapp", "wf"} {
				args := append([]string{"--json", "mcp", "--module-token-source", source}, flags...)
				if groups != "" {
					args = append(args, "--toolsets", groups)
				}
				code, out, diagnostic := runCLI(t, "", args...)
				if code != 1 || out != "" || !strings.Contains(diagnostic, "USAGE") || !strings.Contains(diagnostic, "--module-token-source") {
					t.Errorf("%v: code %d, stdout %.100s, stderr %.200s", args, code, out, diagnostic)
				}
			}
		}
	}
	if f.loads.Load() != 0 {
		t.Fatal("catalog opened before checking server selection")
	}
	for _, flags := range [][]string{{"--modules", "catalog"}, {"--module-token-source=file"}, {"--module-token-source=env"}} {
		for _, command := range [][]string{{"cnapp", "finding-list"}, {"wf", "app-list"}, {"repo", "git-list"}, {"tools", "call", "repo_git_list"}} {
			args := append([]string{"--json"}, flags...)
			code, out, diagnostic := runCLI(t, "", append(args, command...)...)
			if code != 1 || out != "" || !strings.Contains(diagnostic, "USAGE") || !strings.Contains(diagnostic, "--modules") {
				t.Errorf("%v %v: code %d, stdout %.100s, stderr %.200s", flags, command, code, out, diagnostic)
			}
		}
	}
	if cloud.iamCalls.Load() != 0 || f.calls.Load() != 0 {
		t.Fatal("rejected invocation contacted IAM or a provider")
	}
}

func TestEmbeddedHTTPDefaultAndAllStart(t *testing.T) {
	setupCLI(t)
	mountFixture(t)
	for _, flags := range [][]string{nil, {"--toolsets", "all"}, {"--toolsets", "all", "--read-only"}} {
		cmd := newRootCmd()
		var stderr bytes.Buffer
		cmd.SetErr(&stderr)
		cmd.SetArgs(append([]string{"mcp", "--http", "localhost:0", "--auth", "none"}, flags...))
		// The normal server shutdown starts as soon as ListenAndServe has bound.
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := cmd.ExecuteContext(ctx); err != nil || !strings.Contains(stderr.String(), "H18") || !strings.Contains(stderr.String(), "listening") {
			t.Fatalf("%v: %v, stderr %s", flags, err, stderr.String())
		}
	}
}

func TestEmbeddedHTTPSetupRules(t *testing.T) {
	setupAgent(t)
	code, _, diagnostic := runCLI(t, "", "agent", "setup", "--client", "vscode", "--scope", "project",
		"--skill", "--http", "https://localhost/mcp", "--toolsets", "all", "--yes")
	if code != 0 {
		t.Fatalf("setup: %d, %s", code, diagnostic)
	}
	rules := string(fileBytes(t, "AGENTS.md"))
	if !strings.Contains(rules, "vm_get") {
		t.Fatal("missing rules for the built-in tools")
	}
	for tool := range gatewayworld.EmbeddedArgs() {
		if strings.Contains(rules, tool) {
			t.Errorf("rules advertise %s over HTTP", tool)
		}
	}
}

func TestEmbeddedReadOnlyTerminalCards(t *testing.T) {
	cloud := setupCLI(t)
	reg := newRegistry()
	for _, group := range []string{"wf", "cnapp", "repo"} {
		for _, flags := range [][]string{nil, {"--json"}} {
			args := append([]string{"agent", "skill", "--read-only", "--group", group}, flags...)
			code, card, stderr := runCLI(t, "", args...)
			if code != 0 || strings.Contains(stderr, "--read-only") {
				t.Fatalf("%v: exit %d, %s", args, code, stderr)
			}
			for name := range gatewayworld.EmbeddedArgs() {
				tool, _ := reg.Lookup(name)
				if tool.Group == group && strings.Contains(card, "`"+name+"`") == tool.Mutating {
					t.Errorf("%s on read-only card for %s: mutating=%v", name, group, tool.Mutating)
				}
			}
		}
	}
	if cloud.iamCalls.Load() != 0 {
		t.Fatal("rendering embedded cards contacted IAM")
	}
}

func TestEmbeddedNetworkDiagnostic(t *testing.T) {
	setupCLI(t)
	saveProfile(t, "default", gatewayworld.A)
	t.Setenv("HTTPS_PROXY", "http://user:secret@127.0.0.1:9")
	base := httpretry.DefaultBase
	t.Cleanup(func() { httpretry.DefaultBase = base })
	httpretry.DefaultBase = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/iam/token" {
			return base.RoundTrip(r)
		}
		return nil, &net.OpError{Op: "proxyconnect", Err: fmt.Errorf("%s %s %s",
			os.Getenv("HTTPS_PROXY"), r.URL, r.Header.Get("Authorization"))}
	})
	const class = "proxy connection failed"
	check := func(out, stderr string, verbose bool) {
		t.Helper()
		if strings.Contains(out, class) || strings.Contains(stderr, class) != verbose {
			t.Errorf("unexpected network diagnostic: stdout %.180s, stderr %.180s", out, stderr)
		}
		for _, raw := range []string{"user:", "secret", "127.0.0.1", "Bearer", "fixture-iam-token", "https://pipeline.cloud.ru"} {
			if strings.Contains(out+stderr, raw) {
				t.Error("transport details escaped the gateway")
			}
		}
	}
	for _, command := range [][]string{{"wf", "app-list"}, {"tools", "call", "wf_app_list"}} {
		var plainJSON string
		for _, flags := range [][]string{nil, {"--verbose"}, {"--json"}, {"--json", "--verbose"}} {
			code, out, stderr := runCLI(t, "", append(command, flags...)...)
			if code != 1 {
				t.Fatalf("%v %v: exit %d, want API_UNREACHABLE", command, flags, code)
			}
			check(out, stderr, len(flags) == 1 && flags[0] == "--verbose")
			if len(flags) > 0 && flags[0] == "--json" {
				env, ok := errorEnvelope(stderr)
				if out != "" || !json.Valid([]byte(stderr)) || !ok || env.Reason != "API_UNREACHABLE" {
					t.Errorf("want one JSON error on stderr, got %q %q", out, stderr)
				}
				if plainJSON != "" && plainJSON != stderr {
					t.Error("--verbose changed the JSON error")
				}
				plainJSON = stderr
			}
		}
	}
	input := roRequest("tools/call", map[string]any{"name": "wf_app_list", "arguments": map[string]any{}})
	code, out, stderr := runCLI(t, stdioInit+string(input)+"\n", "mcp", "--verbose", "--toolsets", "wf")
	if code != 0 || !strings.Contains(out, "API_UNREACHABLE") {
		t.Fatalf("stdio: exit %d, stdout %.180s, stderr %.180s", code, out, stderr)
	}
	check(out, stderr, false)
}
