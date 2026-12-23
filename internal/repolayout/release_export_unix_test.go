// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package repolayout

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestReleaseExport_HEADSnapshotNoticesAndFonts runs the real release export
// script against HEAD and validates that the committed snapshot carries root
// NOTICE, every file referenced by NOTICE, the nested font notice, and all
// four WOFF2 font files, then verifies negative controls (R4) directly on the
// exported snapshot.
func TestReleaseExport_HEADSnapshotNoticesAndFonts(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	script := filepath.Join(root, ".github", "scripts", "release_export.sh")
	snap := filepath.Join(t.TempDir(), "snap")

	cmd := exec.Command("bash", script, "HEAD", snap)
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("release_export.sh HEAD failed: %v\n%s", err, string(out))
	}

	if err := validateReleaseExportNoticesAndFonts(snap); err != nil {
		t.Fatalf("exported HEAD snapshot failed notice/font validation: %v", err)
	}

	// Confirm the exported snapshot commit tracks every required notice and font file.
	lsCmd := exec.Command("git", "-C", snap, "ls-files")
	lsOut, err := lsCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git ls-files on exported snapshot: %v\n%s", err, string(lsOut))
	}
	tracked := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(string(lsOut)), "\n") {
		if line != "" {
			tracked[line] = true
		}
	}
	requiredTracked := append([]string{
		exportRootNoticePath,
		"LICENSE",
		"go.mod",
		exportLoginPagesPath,
		exportFontNoticePath,
	}, requiredExportFontFiles...)
	for _, rel := range append([]string{
		"README.md",
		"mcp.json",
		"assets/cloudru.png",
		"docs/agent-plugin.md",
		".cursor-plugin/plugin.json",
		"plugins/.agents/plugins/marketplace.json",
		"plugins/.claude-plugin/marketplace.json",
		"plugins/cloudru-evolution/.claude-plugin/plugin.json",
		"plugins/cloudru-evolution/.cursor-plugin/plugin.json",
		"plugins/cloudru-evolution/skills/evo-guide/SKILL.md",
	}, requiredTracked...) {
		if !tracked[rel] {
			t.Errorf("exported HEAD snapshot commit does not track %s", rel)
		}
	}

	// Negative control (R4) on the real exported HEAD snapshot: temporarily
	// remove each required file one at a time and assert validation fails and
	// explicitly names the missing path.
	backupDir := t.TempDir()
	for _, rel := range requiredTracked {
		t.Run("remove_"+strings.ReplaceAll(rel, "/", "_"), func(t *testing.T) {
			origPath := filepath.Join(snap, filepath.FromSlash(rel))
			movedPath := filepath.Join(backupDir, "moved")
			if err := os.Rename(origPath, movedPath); err != nil {
				t.Fatalf("temporarily remove %s: %v", rel, err)
			}
			defer func() {
				if err := os.Rename(movedPath, origPath); err != nil {
					t.Fatalf("restore %s: %v", rel, err)
				}
			}()

			err := validateReleaseExportNoticesAndFonts(snap)
			if err == nil {
				t.Fatalf("expected failure when %s is removed from exported snapshot", rel)
			}
			if !strings.Contains(err.Error(), rel) {
				t.Fatalf("error %q does not name missing file %q", err.Error(), rel)
			}
			t.Logf("R4 exported-snapshot failure: %v", err)
		})
	}

	t.Run("readme_reference_in_NOTICE", func(t *testing.T) {
		noticePath := filepath.Join(snap, exportRootNoticePath)
		origNotice, err := os.ReadFile(noticePath)
		if err != nil {
			t.Fatalf("read NOTICE: %v", err)
		}
		defer func() {
			if err := os.WriteFile(noticePath, origNotice, 0o644); err != nil {
				t.Fatalf("restore NOTICE: %v", err)
			}
		}()

		updatedNotice := append(append([]byte(nil), origNotice...), []byte("\nSee README.md.\n")...)
		if err := os.WriteFile(noticePath, updatedNotice, 0o644); err != nil {
			t.Fatalf("update NOTICE: %v", err)
		}
		if err := validateReleaseExportNoticesAndFonts(snap); err != nil {
			t.Fatalf("expected See README.md. to pass on exported HEAD snapshot: %v", err)
		}

		readmePath := filepath.Join(snap, "README.md")
		movedReadme := filepath.Join(backupDir, "README.md")
		if err := os.Rename(readmePath, movedReadme); err != nil {
			t.Fatalf("temporarily remove README.md: %v", err)
		}
		defer func() {
			if err := os.Rename(movedReadme, readmePath); err != nil {
				t.Fatalf("restore README.md: %v", err)
			}
		}()

		err = validateReleaseExportNoticesAndFonts(snap)
		if err == nil {
			t.Fatal("expected failure when README.md is removed from exported snapshot")
		}
		if !strings.Contains(err.Error(), "README.md") {
			t.Fatalf("error %q does not name missing file README.md", err.Error())
		}
		t.Logf("R4 exported-snapshot failure: %v", err)
	})
}

// TestReleaseExport_RootNoticeNULRejected verifies behaviorally that
// release_export.sh rejects a root NOTICE containing a NUL byte, names NOTICE
// in its output, and aborts before creating a snapshot commit.
func TestReleaseExport_RootNoticeNULRejected(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	script := filepath.Join(root, ".github", "scripts", "release_export.sh")

	srcRepo := t.TempDir()
	for rel, content := range map[string][]byte{
		"go.mod":          []byte("module example.com/releaseexporttest\n\ngo 1.21\n"),
		"cmd/evo/main.go": []byte("package main\nfunc main() {}\n"),
		"NOTICE":          []byte("evo\x00invalid\n"),
	} {
		dst := filepath.Join(srcRepo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(dst, content, 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}

	for _, gitArgs := range [][]string{
		{"init", "-q"},
		{"add", "."},
		{"-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "-q", "-m", "init"},
	} {
		c := exec.Command("git", append([]string{"-C", srcRepo}, gitArgs...)...)
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", gitArgs, err, string(out))
		}
	}

	snap := filepath.Join(t.TempDir(), "snap")
	cmd := exec.Command("bash", script, "HEAD", snap)
	cmd.Dir = srcRepo
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected release_export.sh to reject root NOTICE containing NUL byte, got success:\n%s", string(out))
	}
	if !strings.Contains(string(out), "NOTICE") {
		t.Fatalf("expected failure output to mention NOTICE, got:\n%s", string(out))
	}
	if _, statErr := os.Stat(filepath.Join(snap, ".git")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected no snapshot commit (.git) on rejected export, stat err = %v", statErr)
	}
	t.Logf("NUL-byte rejection output: %s", strings.TrimSpace(string(out)))
}
