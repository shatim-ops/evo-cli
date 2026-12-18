// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/tools"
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
				dir := intent.Dir(root)
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				readOnlyIntentDir(t, dir)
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
					dir := intent.Dir(root)
					if err := os.MkdirAll(dir, 0o700); err != nil {
						t.Fatal(err)
					}
					readOnlyIntentDir(t, dir)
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

func snapshotDirTreeBytes(t *testing.T, root string) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	if _, err := os.Stat(root); os.IsNotExist(err) {
		return out
	}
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

func assertTreeUnchanged(t *testing.T, label string, before, after map[string][]byte) {
	t.Helper()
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
		t.Fatalf("%s: entries changed: before=%v after=%v", label, beforeKeys, afterKeys)
	}
	for _, k := range afterKeys {
		if strings.HasSuffix(k, ".meta.lock") || strings.Contains(filepath.Base(k), "create-") {
			if _, existed := before[k]; !existed {
				t.Errorf("%s: created unexpected lock file %q", label, k)
			}
		}
		if !bytes.Equal(before[k], after[k]) {
			t.Errorf("%s: modified %q: before=%q after=%q", label, k, before[k], after[k])
		}
	}
}

// Direct 'evo history --dry-run', 'evo history --check --dry-run', and
// 'evo tools call history --dry-run' must propagate DryRun so abandoned unsent
// receipts are never deleted and no .meta.lock / create-*.lock files appear.
func TestCLI_HistoryDryRunPreservesAbandonedUnsentIntent(t *testing.T) {
	t.Setenv("EVO_NO_UPDATE_CHECK", "1")
	w, fake := withJSONWorld(t)
	intentsDir := intent.Dir(w.dir)
	_ = os.RemoveAll(intentsDir)

	abandoned, err := intent.Open(intentsDir, intent.Intent{
		Tool:      "dns_record_create",
		Name:      "abandoned\x00a",
		Target:    "zone_id=" + parityVM,
		ProjectID: pvProject,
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
	before := snapshotDirTreeBytes(t, intentsDir)
	if _, ok := before[receiptName]; !ok {
		t.Fatalf("expected receipt %s in %v", receiptName, before)
	}

	cases := []struct {
		name string
		args []string
	}{
		{name: "history_dry_run", args: []string{"--json", "--dry-run", "history"}},
		{name: "history_check_dry_run", args: []string{"--json", "--dry-run", "history", "--check"}},
		{name: "tools_call_history_dry_run", args: []string{"--json", "--dry-run", "tools", "call", "history"}},
		{name: "tools_call_history_check_dry_run", args: []string{"--json", "--dry-run", "tools", "call", "history", "--arg", "check=true"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake.reset()
			newProcess()
			code, stdout, stderr := runCLI(t, "", tc.args...)
			if code != 0 {
				t.Fatalf("exit code = %d, want 0 (stdout=%s stderr=%s)", code, stdout, stderr)
			}
			if writes := fake.takeWrites(); len(writes) != 0 {
				t.Fatalf("sent %d cloud writes, want 0 (%v)", len(writes), writes)
			}
			assertTreeUnchanged(t, tc.name, before, snapshotDirTreeBytes(t, intentsDir))
		})
	}

	// Normal mode without --dry-run still cleans up the abandoned unsent receipt.
	fake.reset()
	newProcess()
	code, stdout, stderr := runCLI(t, "", "--json", "history")
	if code != 0 {
		t.Fatalf("normal history exit code = %d, want 0 (stdout=%s stderr=%s)", code, stdout, stderr)
	}
	if _, err := os.Stat(filepath.Join(intentsDir, receiptName)); !os.IsNotExist(err) {
		t.Fatalf("normal history should remove abandoned unsent receipt %s, stat err=%v", receiptName, err)
	}
}

// Direct 'evo doctor --dry-run' and 'evo tools call doctor --dry-run' must keep
// abandoned unsent receipts, API-confirmed DNS receipts, SNAT readiness
// evidence, and the history journal byte-for-byte unchanged while clearly
// indicating dry-run status; normal 'evo doctor' must still settle and close them.
func TestCLI_DoctorDryRunPreservesReceiptsAndReadiness(t *testing.T) {
	t.Setenv("EVO_NO_UPDATE_CHECK", "1")
	w, fake := withJSONWorld(t)

	prevExtra := w.rt.extra
	w.rt.extra = func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet {
			switch r.URL.Path {
			case "/v1/publicZones":
				fake.record(r)
				rec := httptest.NewRecorder()
				rec.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(rec, `{"zones":[{"id":"`+parityVM+`","name":"example","domain":"example.com.","projectId":"`+pvProject+`","state":"ok"}]}`)
				return rec.Result(), nil
			case "/v1/privateZones":
				fake.record(r)
				rec := httptest.NewRecorder()
				rec.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(rec, `{"zones":[]}`)
				return rec.Result(), nil
			case "/v1/publicRecordsSole":
				fake.record(r)
				rec := httptest.NewRecorder()
				rec.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(rec, `{"records":[{"id":"`+parityVM+`","name":"api","type":"A","ttl":300,"values":["192.0.2.20"]}]}`)
				return rec.Result(), nil
			case "/api/v1/nat-gateways":
				fake.record(r)
				rec := httptest.NewRecorder()
				rec.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(rec, `{"items":[{"id":"`+parityVM+`","name":"nat-doctor","state":"created","status":"RUNNING","nat_type":"`+provision.NATTypePublicSNAT+`","availability_zone":{"id":"`+pvZone+`","name":"ru.AZ-1"}}],"total":1}`)
				return rec.Result(), nil
			}
		}
		return prevExtra(r)
	}

	eng, err := toolEngine(nil)
	if err != nil {
		t.Fatalf("toolEngine: %v", err)
	}
	dataDir := config.DataDir(w.dir)
	intentsDir := intent.Dir(w.dir)
	_ = os.RemoveAll(dataDir)

	abandoned, err := intent.Open(intentsDir, intent.Intent{
		Tool:      "dns_record_create",
		Name:      "unsent\x00a",
		Target:    "zone_id=" + parityVM,
		ProjectID: eng.Config.ProjectID,
		Counts:    true,
		Sent:      false,
		Ended:     false,
		Held:      false,
		PID:       99999999,
		StartedAt: time.Now().UTC().Add(-3 * time.Minute),
	})
	if err != nil {
		t.Fatalf("open abandoned: %v", err)
	}
	dnsSent, err := intent.Open(intentsDir, intent.Intent{
		Tool:           "dns_record_create",
		Name:           "api\x00a",
		Target:         "zone_id=" + parityVM,
		ProjectID:      eng.Config.ProjectID,
		Key:            eng.Maker(),
		KeyFingerprint: intent.KeyFingerprint(eng.Config.KeyID),
		Counts:         true,
		Sent:           true,
		Ended:          true,
		PID:            99999999,
		StartedAt:      time.Now().UTC().Add(-2 * time.Minute),
	})
	if err != nil {
		t.Fatalf("open dnsSent: %v", err)
	}
	snatSent, err := intent.Open(intentsDir, intent.Intent{
		Tool:           "snat_create",
		Name:           "nat-doctor",
		Target:         "availability_zone_id=" + pvZone,
		ProjectID:      eng.Config.ProjectID,
		Key:            eng.Maker(),
		KeyFingerprint: intent.KeyFingerprint(eng.Config.KeyID),
		Counts:         true,
		Sent:           true,
		Ended:          true,
		PID:            99999999,
		StartedAt:      time.Now().UTC().Add(-1 * time.Minute),
	})
	if err != nil {
		t.Fatalf("open snatSent: %v", err)
	}

	beforeData := snapshotDirTreeBytes(t, dataDir)
	beforeIntents := snapshotDirTreeBytes(t, intentsDir)

	for _, tc := range []struct {
		name string
		args []string
	}{
		{name: "doctor_dry_run", args: []string{"--json", "--dry-run", "doctor"}},
		{name: "tools_call_doctor_dry_run", args: []string{"--json", "--dry-run", "tools", "call", "doctor"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake.reset()
			newProcess()
			code, stdout, stderr := runCLI(t, "", tc.args...)
			if code != 0 {
				t.Fatalf("exit code = %d, want 0 (stdout=%s stderr=%s)", code, stdout, stderr)
			}
			if writes := fake.takeWrites(); len(writes) != 0 {
				t.Fatalf("sent %d cloud writes, want 0 (%v)", len(writes), writes)
			}
			var answer struct {
				Checks []tools.DoctorCheck `json:"checks"`
				OK     bool                `json:"ok"`
			}
			if err := json.Unmarshal([]byte(stdout), &answer); err != nil {
				t.Fatalf("unmarshal doctor JSON: %v (stdout=%s)", err, stdout)
			}
			if !answer.OK {
				t.Fatalf("doctor dry-run ok=false: %s", stdout)
			}
			var pendingChecks []tools.DoctorCheck
			for _, ch := range answer.Checks {
				if ch.Name == "pending operation" {
					pendingChecks = append(pendingChecks, ch)
				}
			}
			if len(pendingChecks) != 2 {
				t.Fatalf("want 2 pending operation checks (dns + snat), got %d: %+v", len(pendingChecks), pendingChecks)
			}
			for _, ch := range pendingChecks {
				if ch.Status != tools.CheckWarn {
					t.Errorf("dry-run pending check status = %q, want %q (detail=%q)", ch.Status, tools.CheckWarn, ch.Detail)
				}
				if !strings.Contains(ch.Detail, "dry-run") {
					t.Errorf("dry-run pending check detail %q should mention dry-run", ch.Detail)
				}
				if strings.Contains(ch.Detail, "record is closed") || strings.Contains(ch.Detail, "запись закрыта") {
					t.Errorf("dry-run pending check detail %q must not claim record is closed", ch.Detail)
				}
			}
			assertTreeUnchanged(t, tc.name+"/dataDir", beforeData, snapshotDirTreeBytes(t, dataDir))
			assertTreeUnchanged(t, tc.name+"/intentsDir", beforeIntents, snapshotDirTreeBytes(t, intentsDir))
		})
	}

	// Normal doctor without --dry-run must still remove abandoned receipt,
	// settle and close both DNS and SNAT receipts, persist SNAT readiness, and
	// record journal lines.
	fake.reset()
	newProcess()
	code, stdout, stderr := runCLI(t, "", "--json", "doctor")
	if code != 0 {
		t.Fatalf("normal doctor exit code = %d, want 0 (stdout=%s stderr=%s)", code, stdout, stderr)
	}
	if writes := fake.takeWrites(); len(writes) != 0 {
		t.Fatalf("normal doctor sent %d cloud writes, want 0 (%v)", len(writes), writes)
	}
	var normal struct {
		Checks []tools.DoctorCheck `json:"checks"`
		OK     bool                `json:"ok"`
	}
	if err := json.Unmarshal([]byte(stdout), &normal); err != nil {
		t.Fatalf("unmarshal normal doctor JSON: %v (stdout=%s)", err, stdout)
	}
	okPending := 0
	for _, ch := range normal.Checks {
		if ch.Name == "pending operation" && ch.Status == tools.CheckOK && !strings.Contains(ch.Detail, "dry-run") {
			okPending++
		}
	}
	if okPending != 2 {
		t.Fatalf("normal doctor want 2 CheckOK settled pending checks without dry-run marker, got %d (checks=%+v)", okPending, normal.Checks)
	}
	for _, id := range []string{abandoned.ID, dnsSent.ID, snatSent.ID} {
		if _, err := os.Stat(filepath.Join(intentsDir, id+".json")); !os.IsNotExist(err) {
			t.Errorf("normal doctor should have removed/closed receipt %s.json, stat err=%v", id, err)
		}
	}
	j, err := history.ReadAll(history.DirOf(intentsDir), nil)
	if err != nil || len(j.Lines) < 2 {
		t.Fatalf("normal doctor should record closed DNS+SNAT journal lines, got len=%d err=%v", len(j.Lines), err)
	}
	readyEntries, err := os.ReadDir(filepath.Join(intentsDir, "observed"))
	if err != nil || len(readyEntries) != 1 {
		t.Fatalf("normal doctor should persist SNAT readiness evidence in intents/observed, got %d entries err=%v", len(readyEntries), err)
	}
}

// CLI --dry-run for dns record-create, vpc route-create, and snat create with
// an active receipt in intents/made/ and a live resource in the cloud must leave
// the entire intents directory byte-for-byte unchanged and send 0 POSTs.
func TestCLI_NetworkCreateDryRunPreservesActiveCreateReceipts(t *testing.T) {
	const (
		opID  = "00000000-0000-4000-8000-0000000000c7"
		resID = "00000000-0000-4000-8000-0000000000e7"
	)

	cases := []struct {
		name     string
		cliArgs  []string
		postPath string
		listPath string
		emptyRes string
		liveRes  string
		postBody string
	}{
		{
			name:     "dns_record_create",
			cliArgs:  []string{"dns", "record-create", pvImage, "www", "--type", "public", "--record-type", "a", "--value", "192.0.2.10"},
			postPath: "/v1/publicRecordsSole",
			listPath: "/v1/publicRecordsSole",
			emptyRes: `{"records":[]}`,
			liveRes:  fmt.Sprintf(`{"records":[{"id":%q,"name":"www.east.example.","type":"A","values":["192.0.2.10"]}]}`, resID),
			postBody: fmt.Sprintf(`{"id":%q}`, opID),
		},
		{
			name:     "vpc_route_create",
			cliArgs:  []string{"vpc", "route-create", parityVM, "--subnet", "192.0.2.0/24", "--next-hop-vm-id", parityVM, "--next-hop-interface-id", parityNIC},
			postPath: "/v1/vpcs/" + parityVM + "/routes/static",
			listPath: "/v1/vpcs/" + parityVM + "/routes/static",
			emptyRes: `{"routes":[]}`,
			liveRes:  fmt.Sprintf(`{"routes":[{"id":%q,"subnet":"192.0.2.0/24","state":"ACTIVE"}]}`, resID),
			postBody: fmt.Sprintf(`{"id":%q}`, opID),
		},
		{
			name:     "snat_create",
			cliArgs:  []string{"snat", "create", "nat-dry-active", "--availability-zone-id", pvZone},
			postPath: "/api/v1/nat-gateways",
			listPath: "/api/v1/nat-gateways",
			emptyRes: `{"items":[],"total":0}`,
			liveRes:  fmt.Sprintf(`{"items":[{"id":%q,"name":"nat-dry-active","status":"created","nat_type":%q,"availability_zone":{"id":%q,"name":"ru.AZ-1"}}],"total":1}`, resID, provision.NATTypePublicSNAT, pvZone),
			postBody: fmt.Sprintf(`{"id":%q,"name":"nat-dry-active","status":"CREATING","nat_type":%q,"availability_zone":{"id":%q,"name":"ru.AZ-1"}}`, resID, provision.NATTypePublicSNAT, pvZone),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w, _ := withJSONWorld(t)
			eng, err := toolEngine(nil)
			if err != nil {
				t.Fatal(err)
			}
			var posts atomic.Int32
			var live atomic.Bool
			base := w.rt.extra
			w.rt.extra = func(req *http.Request) (*http.Response, error) {
				if req.Method == http.MethodGet && req.URL.Path == "/v1/publicZones" {
					resp := httptest.NewRecorder()
					fmt.Fprintf(resp, `{"zones":[{"id":%q,"domain":"east.example.","projectId":%q}]}`, pvImage, eng.Config.ProjectID)
					return resp.Result(), nil
				}
				if req.Method == http.MethodGet && req.URL.Path == tc.listPath {
					resp := httptest.NewRecorder()
					if live.Load() {
						fmt.Fprint(resp, tc.liveRes)
					} else {
						fmt.Fprint(resp, tc.emptyRes)
					}
					return resp.Result(), nil
				}
				if req.Method == http.MethodPost && req.URL.Path == tc.postPath {
					posts.Add(1)
					resp := httptest.NewRecorder()
					fmt.Fprint(resp, tc.postBody)
					return resp.Result(), nil
				}
				return base(req)
			}

			// Seed an authentic active receipt in intents/made/.
			newProcess()
			code, stdout, stderr := runCLI(t, "", append(append([]string{}, tc.cliArgs...), "--yes")...)
			if code != 0 || posts.Load() != 1 {
				t.Fatalf("seed create failed: code=%d posts=%d stdout=%q stderr=%q", code, posts.Load(), stdout, stderr)
			}
			madeFiles, err := filepath.Glob(filepath.Join(tools.MadeDir(w.dir), "*.json"))
			if err != nil || len(madeFiles) != 1 {
				t.Fatalf("expected 1 made receipt, got %v (err=%v)", madeFiles, err)
			}

			live.Store(true)
			intentsDir := intent.Dir(w.dir)
			before := snapshotDirTreeBytes(t, intentsDir)

			for _, flags := range [][]string{{"--dry-run"}, {"--dry-run", "--json"}} {
				newProcess()
				code, stdout, stderr = runCLI(t, "", append(append([]string{}, tc.cliArgs...), flags...)...)
				if code == 0 || posts.Load() != 1 {
					t.Fatalf("%s %v: expected non-zero already-exists refusal with 0 extra POSTs, code=%d posts=%d stdout=%q stderr=%q",
						tc.name, flags, code, posts.Load(), stdout, stderr)
				}
				after := snapshotDirTreeBytes(t, intentsDir)
				assertTreeUnchanged(t, tc.name+"/cli-dry-run", before, after)
				if _, err := os.Stat(filepath.Join(intentsDir, "observed")); !os.IsNotExist(err) {
					t.Fatalf("%s %v: observed/ must not be created during --dry-run", tc.name, flags)
				}
			}
		})
	}
}

// Keep the platform fixtures in test-only files, with the same permission
// and effective-access checks in both packages.
func TestReadOnlyIntentFixturesMatch(t *testing.T) {
	for _, platform := range []string{"", "_unix", "_windows"} {
		file := "intent_readonly" + platform + "_test.go"
		local, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		other, err := os.ReadFile(filepath.Join("..", "tools", file))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Replace(string(local), "package cli", "package tools", 1) != string(other) {
			t.Errorf("%s differs between cli and tools", file)
		}
	}
}
