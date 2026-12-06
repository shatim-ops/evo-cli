// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package repolayout

import (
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
	for _, rel := range requiredTracked {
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
}
