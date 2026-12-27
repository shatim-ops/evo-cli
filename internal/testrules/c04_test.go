// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package testrules

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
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
			case ".go", ".json", ".yaml", ".yml":
			default:
				if d.Name() != "go.mod" && !strings.Contains("/"+rel, "/assets/") {
					return nil
				}
			}
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if hasProductMarker(rel) || hasProductMarker(string(b)) {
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
		if hasProductMarker(pkg) {
			t.Errorf("product dependency %s", pkg)
		}
	}
}
