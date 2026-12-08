// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/intent"
)

// #2517: CLI --dry-run must propagate into tools.Caller.DryRun so previewing a
// command succeeds (exit 0, preview printed, 0 cloud writes) even when the
// intent directory is unwritable, while the same command without --dry-run
// refuses with CONFIG_INVALID (exit 2) before asking for consent.
func TestCLI_DryRunWorksWhenIntentDirUnwritable(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, root string)
	}{
		{
			name: "intents path is a regular file",
			setup: func(t *testing.T, root string) {
				t.Helper()
				dir := intent.Dir(root)
				if err := os.RemoveAll(dir); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(dir, []byte("block"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "intents directory is read-only",
			setup: func(t *testing.T, root string) {
				t.Helper()
				if runtime.GOOS == "windows" || os.Geteuid() == 0 {
					t.Skip("POSIX read-only dir check")
				}
				dir := intent.Dir(root)
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(dir, 0o500); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w, fake := withJSONWorld(t)
			tc.setup(t, w.dir)

			// With --dry-run: exit 0, JSON preview, 0 cloud writes.
			fake.reset()
			newProcess()
			code, stdout, stderr := runCLI(t, "", "--json", "--dry-run", "backup", "create", "preview-copy", "--vm-id", parityVM)
			if code != 0 {
				t.Fatalf("--dry-run exit code = %d, want 0 (stdout=%s stderr=%s)", code, stdout, stderr)
			}
			var preview map[string]any
			if err := json.Unmarshal([]byte(stdout), &preview); err != nil {
				t.Fatalf("--dry-run stdout is not valid JSON: %v (stdout=%s)", err, stdout)
			}
			if preview["status"] != "dry_run" || preview["preview"] == nil {
				t.Errorf("--dry-run expected status=dry_run with preview, got: %s", stdout)
			}
			if writes := fake.takeWrites(); len(writes) != 0 {
				t.Errorf("--dry-run sent %d cloud writes, want 0 (%v)", len(writes), writes)
			}

			// Without --dry-run: exit 2 (CONFIG_INVALID), no preview, 0 cloud writes.
			fake.reset()
			newProcess()
			code, stdout, stderr = runCLI(t, "", "--json", "backup", "create", "preview-copy", "--vm-id", parityVM)
			if code != 2 {
				t.Fatalf("without --dry-run exit code = %d, want 2 (stdout=%s stderr=%s)", code, stdout, stderr)
			}
			raw := stderr
			if raw == "" {
				raw = stdout
			}
			var errObj map[string]any
			if err := json.Unmarshal([]byte(raw), &errObj); err != nil {
				t.Fatalf("refusal output is not valid JSON: %v (stdout=%s stderr=%s)", err, stdout, stderr)
			}
			errInner, _ := errObj["error"].(map[string]any)
			if errInner == nil || errInner["reason"] != clerrors.CodeConfigInvalid {
				t.Errorf("without --dry-run expected error.reason=CONFIG_INVALID, got: %s", raw)
			}
			if errObj["preview"] != nil {
				t.Errorf("without --dry-run must not return preview, got: %s", raw)
			}
			if writes := fake.takeWrites(); len(writes) != 0 {
				t.Errorf("without --dry-run sent %d cloud writes, want 0 (%v)", len(writes), writes)
			}
		})
	}
}
