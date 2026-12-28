// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/gateway"
	"github.com/shatim-ops/evo-cli/internal/gatewayworld"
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
