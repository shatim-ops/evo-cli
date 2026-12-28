// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package testrules

import (
	"go/ast"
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

func hasProductMarker(s string) bool {
	s = strings.ToLower(s)
	for _, marker := range []string{
		"cnapp", "workflow studio", "workflowstudio", "workflow-studio",
		"wf_app_", "wf_pipeline_", "wf_run_", "wf_space_",
		"evolution repo", "repo_git_", "git-project-path", "x12_",
	} {
		if strings.Contains(s, marker) {
			return true
		}
	}
	return false
}

// This list authorizes data and test fixtures, never a production
// dispatch path. The reservation table is checked separately below.
func productFixture(rel string) bool {
	switch rel {
	case "internal/gateway/packs/cnapp/manifest.json", "internal/gateway/packs/cnapp/adapter.json",
		"internal/gateway/packs/wf/manifest.json", "internal/gateway/packs/wf/adapter.json",
		"internal/gateway/packs/repo/manifest.json", "internal/gateway/packs/repo/adapter.json",
		"internal/tools/testdata/decls.json", "internal/tools/testdata/registry_decisions.tsv",
		"internal/workflows/testdata/live_coverage.json",
		"internal/gatewayworld/embedded.go", "internal/gateway/adapter_test.go",
		"internal/repolayout/public_trace_test.go", "internal/testrules/outbound_test.go", "internal/testrules/read_by_id_surface_test.go",
		"internal/cli/embedded_test.go", "internal/cli/read_budget_test.go", "internal/cli/human_refs_test.go",
		"internal/mcp/embedded_test.go", "internal/tools/embedded_test.go", "internal/tools/taken_before_test.go",
		"internal/tools/paid_create_repeat_test.go", "internal/tools/made_step_read_test.go",
		"internal/tools/fault_embedded_test.go", "internal/tools/states_spec_test.go", "internal/tools/states_worlds_embedded_test.go",
		"internal/tools/already_deleted_test.go", "internal/tools/delete_refused_test.go":
		return true
	}
	return false
}

func productCode(path string, b []byte, fixture bool) bool {
	f, err := parser.ParseFile(token.NewFileSet(), path, b, parser.SkipObjectResolution)
	if err != nil {
		return true
	}
	for _, imp := range f.Imports {
		s, err := strconv.Unquote(imp.Path.Value)
		if err != nil || strings.Contains(s, "evo-gateway-supply") {
			return true
		}
	}
	if fixture {
		return false
	}
	hit := false
	// Check unquoted literals as well, including escapes. "repo" also
	// names a Helm command, so examine the short forms in conditions.
	check := func(n ast.Node, condition bool) {
		if n == nil {
			return
		}
		ast.Inspect(n, func(node ast.Node) bool {
			if lit, ok := node.(*ast.BasicLit); ok && lit.Kind == token.STRING {
				s, _ := strconv.Unquote(lit.Value)
				s = strings.ToLower(s)
				if hasProductMarker(s) || condition && (s == "wf" || s == "repo" || strings.HasPrefix(s, "wf_") || strings.HasPrefix(s, "repo_")) {
					hit = true
				}
			}
			return !hit
		})
	}
	check(f, false)
	if strings.HasSuffix(path, "_test.go") {
		return hit
	}
	ast.Inspect(f, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.IfStmt:
			check(x.Cond, true)
		case *ast.SwitchStmt:
			check(x.Tag, true)
		case *ast.CaseClause:
			for _, expr := range x.List {
				check(expr, true)
			}
		}
		return !hit
	})
	return hit
}

func coreProductHits(t *testing.T, root string) []string {
	t.Helper()
	var hits []string
	for _, name := range []string{"cmd", "internal", "go.mod", "assets"} {
		err := filepath.WalkDir(filepath.Join(root, name), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			if rel == "internal/testrules/c04_test.go" { // The marker definitions themselves.
				return nil
			}
			switch strings.ToLower(filepath.Ext(path)) {
			case ".go", ".json", ".yaml", ".yml", ".tsv":
			default:
				if d.Name() != "go.mod" && !strings.Contains("/"+rel, "/assets/") {
					return nil
				}
			}
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			fixture := productFixture(rel)
			if rel == "internal/gateway/reserved.go" {
				// Permit exactly the immutable table and explicit embed
				// directives, with all other Go subject to the normal check.
				s := string(b)
				for _, line := range []string{
					`//go:embed packs/cnapp/manifest.json packs/cnapp/adapter.json`,
					`//go:embed packs/wf/manifest.json packs/wf/adapter.json`,
					`//go:embed packs/repo/manifest.json packs/repo/adapter.json`,
					`func embeddedGroups() []string { return []string{"cnapp", "wf", "repo"} }`,
				} {
					if strings.Count(s, line) != 1 {
						hits = append(hits, rel)
						return nil
					}
					s = strings.Replace(s, line, "", 1)
				}
				b = []byte(s)
			}
			if strings.Contains(string(b), "evo-gateway-supply") ||
				!fixture && (hasProductMarker(rel) || hasProductMarker(string(b))) ||
				strings.HasSuffix(rel, ".go") && productCode(path, b, fixture) {
				hits = append(hits, rel)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return hits
}

func TestC04_CoreZeroProductKnowledge(t *testing.T) {
	t.Run("negative", func(t *testing.T) {
		root := t.TempDir()
		for _, dir := range []string{"cmd", "internal", "assets"} {
			if err := os.Mkdir(filepath.Join(root, dir), 0700); err != nil {
				t.Fatal(err)
			}
		}
		for name, body := range map[string]string{
			"go.mod":             "module example.org/core",
			"cmd/main.go":        "package main\nconst x = \"CNAPP\"",
			"internal/data.json": `{"tool":"wf_run_list"}`,
		} {
			if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
		}
		if got := coreProductHits(t, root); strings.Join(got, ",") != "cmd/main.go,internal/data.json" {
			t.Fatalf("missed product knowledge: %v", got)
		}
	})
	for _, body := range []string{
		`package main; func f(g string) { if g == "wf" {} }`,
		`package main; func f(g string) { switch g { case "repo": } }`,
		`package main; import _ "host/evo-gateway-\x73upply/x"`,
	} {
		if !productCode("bad.go", []byte(body), false) {
			t.Errorf("product dispatch passed: %s", body)
		}
	}
	root := filepath.Join("..", "..")
	for _, hit := range coreProductHits(t, root) {
		t.Errorf("product marker in %s", hit)
	}
	cmd := exec.Command("go", "list", "-mod=readonly", "-deps", "./cmd/...", "./internal/...")
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	if err != nil || len(out) == 0 {
		t.Fatalf("go list: %v: %s", err, out)
	}
	for _, pkg := range strings.Fields(string(out)) {
		if hasProductMarker(pkg) || strings.Contains(pkg, "evo-gateway-supply") {
			t.Errorf("product dependency %s", pkg)
		}
	}
}
