// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package intent

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
)

// Open must verify the .evo and .evo/intents directory chain through
// OpenIntentsRoot before creating any subdirectory or owner .lock file,
// leaving an external symlink target completely untouched and empty.
func TestOpen_SymlinkedIntentsChainLeavesExternalTargetEmpty(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, workDir, outsideDir string) string
	}{
		{
			name: "dot_evo_symlink",
			setup: func(t *testing.T, workDir, outsideDir string) string {
				t.Helper()
				evoDir := filepath.Join(workDir, ".evo")
				if err := os.Symlink(outsideDir, evoDir); err != nil {
					t.Fatalf("symlink .evo: %v", err)
				}
				return Dir(workDir)
			},
		},
		{
			name: "dot_evo_intents_symlink",
			setup: func(t *testing.T, workDir, outsideDir string) string {
				t.Helper()
				evoDir := filepath.Join(workDir, ".evo")
				if err := os.MkdirAll(evoDir, 0o700); err != nil {
					t.Fatalf("mkdir .evo: %v", err)
				}
				intentsDir := filepath.Join(evoDir, "intents")
				if err := os.Symlink(outsideDir, intentsDir); err != nil {
					t.Fatalf("symlink .evo/intents: %v", err)
				}
				return intentsDir
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			workDir := t.TempDir()
			outsideDir := t.TempDir()
			intentsDir := tc.setup(t, workDir, outsideDir)

			_, err := Open(intentsDir, Intent{
				Tool:      "destroy",
				Target:    "vm_id=00000019-bbbb-4111-8111-00000000021b",
				ProjectID: "11111111-1111-4111-8111-111111111111",
				PID:       os.Getpid(),
				StartedAt: time.Now(),
				Counts:    true,
			})
			if err == nil {
				t.Fatalf("Open(%q) succeeded across symlink boundary, want CONFIG_INVALID", intentsDir)
			}
			if got := clierrors.Reason(err); got != clierrors.CodeConfigInvalid {
				t.Fatalf("Open(%q) reason = %q (err=%v), want %q", intentsDir, got, err, clierrors.CodeConfigInvalid)
			}

			entries, readErr := os.ReadDir(outsideDir)
			if readErr != nil {
				t.Fatalf("ReadDir(%q): %v", outsideDir, readErr)
			}
			if len(entries) != 0 {
				var names []string
				for _, e := range entries {
					names = append(names, e.Name())
				}
				t.Fatalf("external symlink target was modified: entries=%v, want completely empty", names)
			}
		})
	}
}
