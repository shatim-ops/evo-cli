// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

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

// Network creates (dns record-create, vpc route-create, snat create) with
// --dry-run must be pure read-only previews: zero files created on an empty
// state directory (no create-*.lock), exit 0 with preview even when the intent
// directory is unwritable, and zero cloud writes.
func TestCLI_NetworkDryRunNoFilesAndWorksWhenIntentDirUnwritable(t *testing.T) {
	cmds := []struct {
		name string
		args []string
	}{
		{
			name: "dns record-create",
			args: []string{"dns", "record-create", parityVM, "www", "--type", "public", "--record-type", "a", "--value", "192.0.2.10"},
		},
		{
			name: "vpc route-create",
			args: []string{"vpc", "route-create", parityVM, "--subnet", "192.0.2.0/24", "--next-hop-vm-id", parityVM, "--next-hop-interface-id", parityNIC},
		},
		{
			name: "snat create",
			args: []string{"snat", "create", "nat-dryrun", "--zone", pvZone},
		},
	}

	dirSnapshot := func(t *testing.T, root string) []string {
		t.Helper()
		var files []string
		err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if path == root {
				return nil
			}
			rel, _ := filepath.Rel(root, path)
			files = append(files, rel)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return files
	}

	for _, cmd := range cmds {
		t.Run(cmd.name+"/empty_state_dir", func(t *testing.T) {
			w, fake := withJSONWorld(t)
			// Remove intents dir if fixture created one, record exact snapshot before --dry-run.
			_ = os.RemoveAll(intent.Dir(w.dir))
			before := dirSnapshot(t, w.dir)

			fake.reset()
			newProcess()
			dryArgs := append([]string{"--json", "--dry-run"}, cmd.args...)
			code, stdout, stderr := runCLI(t, "", dryArgs...)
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
			after := dirSnapshot(t, w.dir)
			if len(after) != len(before) {
				t.Errorf("--dry-run created files on disk: before=%v after=%v", before, after)
			}
		})

		for _, unwritable := range []struct {
			name  string
			setup func(t *testing.T, root string)
		}{
			{
				name: "intents_is_file",
				setup: func(t *testing.T, root string) {
					t.Helper()
					dir := intent.Dir(root)
					_ = os.RemoveAll(dir)
					if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(dir, []byte("block"), 0o600); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name: "intents_readonly",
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
		} {
			t.Run(cmd.name+"/"+unwritable.name, func(t *testing.T) {
				w, fake := withJSONWorld(t)
				unwritable.setup(t, w.dir)

				fake.reset()
				newProcess()
				dryArgs := append([]string{"--json", "--dry-run"}, cmd.args...)
				code, stdout, stderr := runCLI(t, "", dryArgs...)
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

				// Without --dry-run, network create still refuses with CONFIG_INVALID (exit 2) and 0 cloud writes.
				fake.reset()
				newProcess()
				realArgs := append([]string{"--json"}, cmd.args...)
				code, stdout, stderr = runCLI(t, "", realArgs...)
				if code != 2 {
					t.Fatalf("without --dry-run exit code = %d, want 2 (stdout=%s stderr=%s)", code, stdout, stderr)
				}
				if writes := fake.takeWrites(); len(writes) != 0 {
					t.Errorf("without --dry-run sent %d cloud writes, want 0 (%v)", len(writes), writes)
				}
			})
		}
	}
}

// CLI --dry-run must never clean up abandoned unsent receipts or create
// .meta.lock / create-*.lock files on disk during PersistentPreRunE or
// gate.go (namedKept / pendingIn) across DNS, VPC route, and SNAT creates.
func TestCLI_NetworkDryRunPreservesAbandonedUnsentIntent(t *testing.T) {
	cmds := []struct {
		name   string
		tool   string
		res    string
		target string
		args   []string
	}{
		{
			name:   "dns_record_create",
			tool:   "dns_record_create",
			res:    "www\x00a",
			target: "zone_id=" + parityVM,
			args:   []string{"dns", "record-create", parityVM, "www", "--type", "public", "--record-type", "a", "--value", "192.0.2.10"},
		},
		{
			name:   "vpc_route_create",
			tool:   "vpc_route_create",
			res:    "192.0.2.0/24",
			target: "vpc_id=" + parityVM,
			args:   []string{"vpc", "route-create", parityVM, "--subnet", "192.0.2.0/24", "--next-hop-vm-id", parityVM, "--next-hop-interface-id", parityNIC},
		},
		{
			name:   "snat_create",
			tool:   "snat_create",
			res:    "nat-dryrun",
			target: "availability_zone_id=" + pvZone,
			args:   []string{"snat", "create", "nat-dryrun", "--zone", pvZone},
		},
	}

	snapshotTree := func(t *testing.T, root string) map[string][]byte {
		t.Helper()
		out := map[string][]byte{}
		err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if path == root {
				return nil
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			if d.IsDir() {
				out[rel+"/"] = nil
				return nil
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			out[rel] = data
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}

	for _, tc := range cmds {
		t.Run(tc.name, func(t *testing.T) {
			w, fake := withJSONWorld(t)
			intentsDir := intent.Dir(w.dir)
			_ = os.RemoveAll(intentsDir)

			// Create a synthetic abandoned unsent receipt from a dead PID on
			// this machine (Counts=true, Sent=false, Ended=false, dead PID).
			// Regular PendingFor would acquire .meta.lock and remove it.
			abandoned, err := intent.Open(intentsDir, intent.Intent{
				Tool:      tc.tool,
				Name:      tc.res,
				Target:    tc.target,
				Counts:    true,
				Sent:      false,
				Ended:     false,
				Held:      false,
				PID:       99999999,
				StartedAt: time.Now().UTC().Add(-2 * time.Minute),
			})
			if err != nil {
				t.Fatalf("intent.Open: %v", err)
			}
			receiptName := abandoned.ID + ".json"
			before := snapshotTree(t, intentsDir)
			if _, ok := before[receiptName]; !ok {
				t.Fatalf("expected receipt %s in intents dir, got %v", receiptName, before)
			}

			fake.reset()
			newProcess()
			dryArgs := append([]string{"--json", "--dry-run"}, tc.args...)
			code, stdout, stderr := runCLI(t, "", dryArgs...)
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

			after := snapshotTree(t, intentsDir)
			var beforeKeys, afterKeys []string
			for k := range before {
				beforeKeys = append(beforeKeys, k)
			}
			for k := range after {
				afterKeys = append(afterKeys, k)
			}
			slices.Sort(beforeKeys)
			slices.Sort(afterKeys)
			if !slices.Equal(beforeKeys, afterKeys) {
				t.Fatalf("intents dir entries changed during --dry-run: before=%v after=%v", beforeKeys, afterKeys)
			}
			for _, k := range afterKeys {
				if strings.HasSuffix(k, ".meta.lock") || strings.HasPrefix(k, "create-") {
					t.Errorf("--dry-run left unexpected lock file %q in intents dir", k)
				}
				if !bytes.Equal(before[k], after[k]) {
					t.Errorf("--dry-run modified %q: before=%q after=%q", k, before[k], after[k])
				}
			}
		})
	}
}
