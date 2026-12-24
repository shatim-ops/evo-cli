// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package workflows

import (
	"encoding/json"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// Г1 ships the verifier before cmd/evo imports it. Pin the whole filter
// between installation and the failure check, so a second exception (even
// in jq or grep) cannot hide behind the expected gateway rule.
func TestWorkflows_DeadcodeStagedGateway(t *testing.T) {
	var scripts []string
	for _, step := range readWorkflows(t)["ci.yml"].Jobs["test"].Steps {
		if step.Name == "deadcode" {
			scripts = append(scripts, step.Run)
		}
	}
	if len(scripts) != 1 {
		t.Fatalf("ci.yml: got %d deadcode steps, want one", len(scripts))
	}
	var lines []string
	for line := range strings.Lines(scripts[0]) {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "#") {
			lines = append(lines, line)
		}
	}
	const guard = `if [ "${GITHUB_BASE_REF:-}" != main ]; then
case "${GITHUB_REF:-}" in
refs/heads/main|refs/tags/*) ;;
*) fake="${fake}|^internal/gateway/" ;;
esac
fi`
	const filter = `fake="^($(jq -r 'del(._comment) | keys | map(. + "/") | join("|")' scripts/fake-servers.json))"
` + guard + `
dead="$("$(go env GOPATH)/bin/deadcode" ./... | grep -Ev "$fake" || true)"`
	if len(lines) < 3 || !strings.HasPrefix(lines[0], "go install ") ||
		strings.Join(lines[1:len(lines)-1], "\n") != filter || !strings.HasPrefix(lines[len(lines)-1], `if [ -n "$dead" ]`) {
		t.Fatalf("ci.yml: deadcode may exclude only ^internal/gateway/ outside main and tags, got:\n%s", scripts[0])
	}

	// Run only the checked guard, without installing tools or needing jq.
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash unavailable")
	}
	for _, tc := range []struct{ base, ref, want string }{
		{"main", "refs/pull/3018/merge", "fake"},
		{"", "refs/heads/main", "fake"},
		{"", "refs/tags/v1.11.0", "fake"},
		{"release/1.11-gateway-integration", "refs/pull/3018/merge", "fake|^internal/gateway/"},
		{"", "refs/heads/release/1.11-gateway-integration", "fake|^internal/gateway/"},
	} {
		cmd := exec.Command("bash", "-eu", "-c", guard+"\n"+`printf '%s' "$fake"`)
		cmd.Env = []string{"fake=fake", "GITHUB_BASE_REF=" + tc.base, "GITHUB_REF=" + tc.ref}
		if out, err := cmd.CombinedOutput(); err != nil || string(out) != tc.want {
			t.Errorf("base %q ref %q: got %q (%v), want %q", tc.base, tc.ref, out, err, tc.want)
		}
	}
}

// The API contract check must still see the verifier. gatewayworld is
// a separate package, so compare JSON keys, not substrings.
func TestWorkflows_GatewayIsNotAFakeServer(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "scripts", "fake-servers.json"))
	if err != nil {
		t.Fatal(err)
	}
	var servers map[string]string
	if err := json.Unmarshal(b, &servers); err != nil {
		t.Fatal(err)
	}
	if _, ok := servers["internal/gateway"]; ok {
		t.Error("scripts/fake-servers.json: internal/gateway must stay in the API contract check")
	}
}

func TestWorkflows_GatewayNotYetImported(t *testing.T) {
	root := filepath.Join("..", "..")
	gateway := filepath.Join(root, "internal", "gateway")
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (path == gateway || d.Name() == ".git") {
			return filepath.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		if importsGateway(t, path, nil) {
			t.Errorf("%s: internal/gateway подключён в Г2 — удалите временное исключение из шага deadcode в .github/workflows/ci.yml и этот тест", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func importsGateway(t *testing.T, path string, src any) bool {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), path, src, parser.ImportsOnly)
	if err != nil {
		t.Fatal(err)
	}
	for _, spec := range f.Imports {
		name, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			t.Fatal(err)
		}
		if name == "github.com/shatim-ops/evo-cli/internal/gateway" {
			return true
		}
	}
	return false
}

func TestImportsGateway_DetectsForbiddenImport(t *testing.T) {
	const src = `package main
import _ "github.com/shatim-ops/evo-cli/internal/gateway"`
	if !importsGateway(t, "main.go", src) {
		t.Error("missed a blank import of internal/gateway")
	}
}
