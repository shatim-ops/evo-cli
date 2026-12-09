// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

// R-86: even a server that can change cloud resources offers no tool
// to dismiss a local record of an interrupted operation.
func TestContract_ManualIntentCloseIsAbsentFromMCP(t *testing.T) {
	w, _ := withJSONWorld(t)
	rec, err := intent.Open(intent.Dir(w.dir), intent.Intent{Tool: "redis_create", Name: "pending", Ended: true, Sent: true})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(rec.Dir, rec.ID+".json")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	prior := w.rt.extra
	w.rt.extra = func(r *http.Request) (*http.Response, error) {
		t.Errorf("unexpected cloud request: %s %s", r.Method, r.URL.Path)
		return prior(r)
	}
	servers := parityServers(t)
	httpCalls := roServers{roHTTP: servers.http}
	for _, surface := range []string{"stdio", "http"} {
		t.Run(surface, func(t *testing.T) {
			call := func(method string, params any) (roAnswer, []string) {
				if surface == "http" {
					return httpCalls.http(t, method, params)
				}
				return httpCalls.stdio(t, servers.stdio, method, params)
			}
			listed, names := call("tools/list", map[string]any{})
			if listed.rpcErr != "" || !slices.Contains(names, "redis_list") {
				t.Fatalf("invalid inventory: %s (%d tools)", listed.rpcErr, len(names))
			}
			for _, name := range []string{"intent_close", "doctor_close_intent"} {
				if slices.Contains(names, name) {
					t.Errorf("tools/list exposed %s", name)
				}
				answer, _ := call("tools/call", map[string]any{"name": name, "arguments": map[string]any{"id": rec.ID, "confirmed": true}})
				if answer.rpcErr != "Unknown tool: "+name {
					t.Errorf("call of %s: %+v", name, answer)
				}
			}
			after, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(before, after) {
				t.Errorf("intent changed over %s: %v", surface, err)
			}
		})
	}
}

// The diagnostic decision applies only in its own folder and profile. Legacy
// readers, write guards and history still see the original unknown outcome.
func TestContract_ManualReviewPreservesHistoryAndGuards(t *testing.T) {
	w, _ := withJSONWorld(t)
	t.Setenv("CLOUDRU_KEY_ID", "")
	t.Setenv("CLOUDRU_SECRET", "")
	if err := config.SaveProfile("default", config.Profile{ProjectID: pvProject}, config.Credentials{KeyID: fakeKeyID, Secret: fakeSecret, Login: &config.LoginKey{ServiceAccountID: "receipt-account"}}); err != nil {
		t.Fatal(err)
	}
	eng, err := toolEngine(nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg := eng.Config
	rec, err := intent.Open(intent.Dir(w.dir), intent.Intent{Tool: "redis_create", Name: "manual-review-target", StartedAt: time.Now(), Surface: "cli", Counts: true, Ended: true, Sent: true, Key: eng.Maker(), ProjectID: cfg.ProjectID})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(rec.Dir, rec.ID+".json")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		code, out, stderr := runCLI(t, "", "intent", "close", rec.ID, "--json")
		if code != clerrors.ExitAuth {
			t.Fatalf("Windows exit code = %d, want %d (out=%q stderr=%q)", code, clerrors.ExitAuth, out, stderr)
		}
		var payload struct {
			Error struct {
				Reason  string `json:"reason"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(stderr), &payload); err != nil {
			t.Fatalf("invalid JSON error: %v (%q)", err, stderr)
		}
		if payload.Error.Reason != clerrors.CodeConfigInvalid || !strings.Contains(payload.Error.Message, "Windows") || !strings.Contains(payload.Error.Message, "1.11") {
			t.Fatalf("unexpected Windows refusal: %+v", payload.Error)
		}
		after, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(before, after) {
			t.Fatalf("receipt changed on Windows refusal: %v", err)
		}
		if _, err := os.Stat(filepath.Join(config.Dir(), "intent-decisions")); !os.IsNotExist(err) {
			t.Fatalf("intent-decisions directory created on Windows: %v", err)
		}
		if records := intent.Pending(rec.Dir); len(records) != 1 || records[0].ID != rec.ID {
			t.Fatal(records)
		}
		return
	}
	load := func() (*intent.ManualSnapshot, error) { return intent.PreviewManual(w.dir, rec.ID, cfg.Profile) }
	s, err := load()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err = s.Eligible(eng.Maker(), cfg.ProjectID); err != nil {
		t.Fatal(err)
	}
	if err = s.Apply(load); err != nil {
		t.Fatal(err)
	}
	previous := w.rt.extra
	w.rt.extra = func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "redis.api.cloud.ru" {
			t.Errorf("manually reviewed receipt triggered Redis read: %s", req.URL.Path)
		}
		return previous(req)
	}
	code, out, stderr := runCLI(t, "", "doctor", "--json")
	if code != 0 || strings.Contains(out+stderr, rec.Name) {
		t.Fatal(code, out, stderr)
	}
	code, out, stderr = runCLI(t, "", "history", "--json")
	if code != 0 || !strings.Contains(out, rec.ID) || !strings.Contains(out, "unknown") {
		t.Fatal(code, out, stderr)
	}
	if records := intent.Pending(rec.Dir); len(records) != 1 || records[0].ID != rec.ID {
		t.Fatal(records)
	}
}

func TestIntentClose_Refusals(t *testing.T) {
	w, _ := withJSONWorld(t)
	rec, err := intent.Open(intent.Dir(w.dir), intent.Intent{
		Tool:      "redis_create",
		Name:      "refusal-target",
		StartedAt: time.Now(),
		Surface:   "cli",
		Counts:    true,
		Ended:     true,
		Sent:      true,
		ProjectID: pvProject,
	})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(rec.Dir, rec.ID+".json")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	if runtime.GOOS == "windows" {
		for _, lang := range []string{"ru", "en"} {
			t.Run(lang, func(t *testing.T) {
				t.Setenv("EVO_LANG", lang)
				code, _, stderr := runCLI(t, "", "intent", "close", rec.ID)
				if code != clerrors.ExitAuth {
					t.Fatalf("exit = %d, want %d (stderr=%q)", code, clerrors.ExitAuth, stderr)
				}
				if !strings.Contains(stderr, "Windows") || !strings.Contains(stderr, "1.11") {
					t.Fatalf("stderr %q must explain Windows deferral to 1.11", stderr)
				}
			})
		}
	} else {
		cases := []struct {
			name string
			env  map[string]string
			args []string
		}{
			{"non-tty", nil, []string{"intent", "close", rec.ID}},
			{"yes-flag", nil, []string{"intent", "close", rec.ID, "--yes"}},
			{"json-flag", nil, []string{"intent", "close", rec.ID, "--json"}},
			{"dry-run", nil, []string{"intent", "close", rec.ID, "--dry-run"}},
			{"non-interactive", nil, []string{"intent", "close", rec.ID, "--non-interactive"}},
			{"ci-env", map[string]string{"CI": "1"}, []string{"intent", "close", rec.ID}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				for k, v := range tc.env {
					t.Setenv(k, v)
				}
				code, _, stderr := runCLI(t, rec.ID+"\n", tc.args...)
				if code != clerrors.ExitConfirmationRequired {
					t.Fatalf("exit = %d, want %d (stderr=%q)", code, clerrors.ExitConfirmationRequired, stderr)
				}
			})
		}
	}

	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("receipt changed after refused calls: %v", err)
	}
	if _, err := os.Stat(filepath.Join(config.Dir(), "intent-decisions")); !os.IsNotExist(err) {
		t.Fatalf("intent-decisions created after refused calls: %v", err)
	}
}

func TestIntentClose_UnsupportedSkipsLegacyMigration(t *testing.T) {
	w, _ := withJSONWorld(t)
	home := t.TempDir()
	t.Setenv(config.EnvConfigDir, "")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))
	t.Setenv("APPDATA", filepath.Join(home, "appdata"))

	base, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	legacy := filepath.Join(base, config.LegacyAppName)
	if err := os.MkdirAll(legacy, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgBytes := []byte("profiles:\n  default:\n    project_id: " + pvProject + "\n")
	credBytes := []byte("profiles:\n  default:\n    key_id: " + fakeKeyID + "\n    secret: " + fakeSecret + "\n")
	if err := os.WriteFile(filepath.Join(legacy, "config.yaml"), cfgBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacy, "credentials.yaml"), credBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	modern := filepath.Join(base, config.AppName)
	if _, err := os.Stat(modern); !os.IsNotExist(err) {
		t.Fatalf("modern config dir already exists: %v", err)
	}

	rec, err := intent.Open(intent.Dir(w.dir), intent.Intent{
		Tool:      "redis_create",
		Name:      "legacy-migration-target",
		StartedAt: time.Now(),
		Surface:   "cli",
		Counts:    true,
		Ended:     true,
		Sent:      true,
		ProjectID: pvProject,
	})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(rec.Dir, rec.ID+".json")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	if runtime.GOOS != "windows" {
		old := manualCloseSupported
		manualCloseSupported = func() error {
			return clerrors.New(
				clerrors.CodeConfigInvalid,
				"Manual closing of intent receipts is not supported on Windows yet and is planned for 1.11.",
				"Use 'evo doctor' or 'evo history --check' to inspect open receipts.",
			)
		}
		t.Cleanup(func() { manualCloseSupported = old })
	}

	for _, tc := range []struct {
		name string
		args []string
		json bool
	}{
		{"plain", []string{"intent", "close", rec.ID}, false},
		{"trailing json", []string{"intent", "close", rec.ID, "--json"}, true},
		{"leading json", []string{"--json", "intent", "close", rec.ID}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, out, stderr := runCLI(t, "", tc.args...)
			if code != clerrors.ExitAuth {
				t.Fatalf("exit = %d, want %d (out=%q stderr=%q)", code, clerrors.ExitAuth, out, stderr)
			}
			if tc.json {
				var payload struct {
					Error struct {
						Reason  string `json:"reason"`
						Message string `json:"message"`
					} `json:"error"`
				}
				if err := json.Unmarshal([]byte(stderr), &payload); err != nil {
					t.Fatalf("invalid JSON error: %v (%q)", err, stderr)
				}
				if payload.Error.Reason != clerrors.CodeConfigInvalid {
					t.Fatalf("reason = %q, want %q", payload.Error.Reason, clerrors.CodeConfigInvalid)
				}
			} else if !strings.Contains(stderr, "Windows") || !strings.Contains(stderr, "1.11") {
				t.Fatalf("stderr = %q, want Windows 1.11 refusal", stderr)
			}
			if _, err := os.Stat(modern); !os.IsNotExist(err) {
				t.Fatalf("legacy config was migrated to %s during refused intent close: %v", modern, err)
			}
			entries, err := os.ReadDir(base)
			if err != nil || len(entries) != 1 || entries[0].Name() != config.LegacyAppName {
				t.Fatalf("unexpected entries in %s: %v, %v", base, entries, err)
			}
			after, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatalf("receipt changed: %v", err)
			}
		})
	}

	// Prove the fixture really triggers MigrateLegacyDir when allowed.
	if _, err := config.MigrateLegacyDir(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(modern); err != nil {
		t.Fatalf("expected fixture to migrate when MigrateLegacyDir runs: %v", err)
	}
}

func TestDoctor_ManualReviewSummaryCount(t *testing.T) {
	w, _ := withJSONWorld(t)
	t.Setenv("CLOUDRU_KEY_ID", "")
	t.Setenv("CLOUDRU_SECRET", "")
	t.Setenv("EVO_NO_UPDATE_CHECK", "1")
	if err := config.SaveProfile("default", config.Profile{ProjectID: pvProject}, config.Credentials{KeyID: fakeKeyID, Secret: fakeSecret, Login: &config.LoginKey{ServiceAccountID: "receipt-account"}}); err != nil {
		t.Fatal(err)
	}
	eng, err := toolEngine(nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg := eng.Config

	resetWarnings := func() {
		warnedMu.Lock()
		warned = map[string]bool{}
		warnedMu.Unlock()
	}

	assertNoManualSummary := func(t *testing.T, label string) {
		t.Helper()
		for _, tc := range []struct {
			name string
			lang string
			args []string
		}{
			{"json", "en", []string{"doctor", "--json"}},
			{"en", "en", []string{"doctor"}},
			{"ru", "ru", []string{"doctor"}},
		} {
			resetWarnings()
			t.Setenv("EVO_LANG", tc.lang)
			origLang := i18n.Lang()
			i18n.SetLang(tc.lang)
			code, out, stderr := runCLI(t, "", tc.args...)
			i18n.SetLang(origLang)
			if code != 0 {
				t.Fatalf("%s/%s: doctor exit=%d out=%q stderr=%q", label, tc.name, code, out, stderr)
			}
			combined := out + stderr
			for _, forbidden := range []string{"manual intent review", "ручной разбор квитанций", "closed manually:", "закрыто вручную:"} {
				if strings.Contains(combined, forbidden) {
					t.Errorf("%s/%s: unexpected manual summary %q in output:\nout=%s\nstderr=%s", label, tc.name, forbidden, out, stderr)
				}
			}
		}
	}

	// With 0 manually closed receipts, no summary line is printed.
	assertNoManualSummary(t, "zero-receipts")

	rec, err := intent.Open(intent.Dir(w.dir), intent.Intent{
		Tool: "redis_create", Name: "manual-summary-closed", StartedAt: time.Now(),
		Surface: "cli", Counts: true, Ended: true, Sent: true, Key: eng.Maker(), ProjectID: cfg.ProjectID,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Still 0 manually closed receipts while the receipt is open.
	assertNoManualSummary(t, "one-open-zero-closed")

	if runtime.GOOS == "windows" {
		t.Skip("manual intent close decisions are not published on Windows")
	}

	load := func() (*intent.ManualSnapshot, error) { return intent.PreviewManual(w.dir, rec.ID, cfg.Profile) }
	s, err := load()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err = s.Eligible(eng.Maker(), cfg.ProjectID); err != nil {
		t.Fatal(err)
	}
	if err = s.Apply(load); err != nil {
		t.Fatal(err)
	}

	previous := w.rt.extra
	w.rt.extra = func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "redis.api.cloud.ru" {
			t.Errorf("manually reviewed receipt triggered Redis read: %s", req.URL.Path)
		}
		return previous(req)
	}

	// JSON output: summary check present, no pending operation check, no ID or resource name.
	resetWarnings()
	t.Setenv("EVO_LANG", "en")
	code, out, stderr := runCLI(t, "", "doctor", "--json")
	if code != 0 {
		t.Fatalf("doctor --json exit=%d out=%q stderr=%q", code, out, stderr)
	}
	var payload struct {
		Checks []tools.DoctorCheck `json:"checks"`
		OK     bool                `json:"ok"`
	}
	if err := json.Unmarshal([]byte(out), &payload); err != nil {
		t.Fatalf("invalid doctor --json output: %v\n%s", err, out)
	}
	if !payload.OK {
		t.Fatalf("doctor --json ok=false: %s", out)
	}
	manualChecks := 0
	for _, ch := range payload.Checks {
		if ch.Name == "pending operation" {
			t.Errorf("manually closed receipt appeared in pending operation checks: %+v", ch)
		}
		if ch.Name == "manual intent review" {
			manualChecks++
			if ch.Status != tools.CheckWarn || ch.Detail != "closed manually: 1 (cloud outcome unknown)" {
				t.Errorf("unexpected manual review check: %+v", ch)
			}
		}
	}
	if manualChecks != 1 {
		t.Fatalf("manual intent review checks = %d, want 1: %+v", manualChecks, payload.Checks)
	}
	for _, secret := range []string{rec.Name, rec.ID} {
		if strings.Contains(out+stderr, secret) {
			t.Errorf("doctor --json leaked %q:\nout=%s\nstderr=%s", secret, out, stderr)
		}
	}

	// Human output in both RU and EN shows only the summary counter, never the closed receipt's ID or name.
	for _, tc := range []struct {
		lang       string
		wantLabel  string
		wantDetail string
		noPending  string
	}{
		{"ru", "ручной разбор квитанций", "закрыто вручную: 1 (облачный исход неизвестен)", "незавершённая операция"},
		{"en", "manual intent review", "closed manually: 1 (cloud outcome unknown)", "pending operation"},
	} {
		resetWarnings()
		t.Setenv("EVO_LANG", tc.lang)
		origLang := i18n.Lang()
		i18n.SetLang(tc.lang)
		code, out, stderr = runCLI(t, "", "doctor")
		i18n.SetLang(origLang)
		if code != 0 {
			t.Fatalf("doctor (%s) exit=%d out=%q stderr=%q", tc.lang, code, out, stderr)
		}
		if !strings.Contains(out, tc.wantLabel) || !strings.Contains(out, tc.wantDetail) {
			t.Errorf("doctor (%s) missing label %q or detail %q:\n%s", tc.lang, tc.wantLabel, tc.wantDetail, out)
		}
		if strings.Contains(out, tc.noPending) {
			t.Errorf("doctor (%s) still lists pending operation:\n%s", tc.lang, out)
		}
		for _, secret := range []string{rec.Name, rec.ID} {
			if strings.Contains(out+stderr, secret) {
				t.Errorf("doctor (%s) leaked %q:\nout=%s\nstderr=%s", tc.lang, secret, out, stderr)
			}
		}
	}

	// Opening a second receipt shows only the open one in pending operations plus the closed summary of 1.
	w.rt.extra = previous
	openRec, err := intent.Open(intent.Dir(w.dir), intent.Intent{
		Tool: "redis_create", Name: "manual-summary-still-open", StartedAt: time.Now(),
		Surface: "cli", Counts: true, Ended: true, Sent: true, Key: eng.Maker(), ProjectID: cfg.ProjectID,
	})
	if err != nil {
		t.Fatal(err)
	}
	resetWarnings()
	t.Setenv("EVO_LANG", "en")
	code, out, stderr = runCLI(t, "", "doctor", "--json")
	if code != 0 {
		t.Fatalf("doctor --json with open+closed exit=%d out=%q stderr=%q", code, out, stderr)
	}
	payload.Checks = nil
	if err := json.Unmarshal([]byte(out), &payload); err != nil {
		t.Fatalf("invalid doctor --json output: %v\n%s", err, out)
	}
	pendingChecks, manualChecks := 0, 0
	for _, ch := range payload.Checks {
		switch ch.Name {
		case "pending operation":
			pendingChecks++
			if !strings.Contains(ch.Detail, openRec.Name) {
				t.Errorf("pending operation check did not name open receipt %q: %+v", openRec.Name, ch)
			}
		case "manual intent review":
			manualChecks++
			if ch.Detail != "closed manually: 1 (cloud outcome unknown)" {
				t.Errorf("unexpected manual review check: %+v", ch)
			}
		}
	}
	if pendingChecks != 1 || manualChecks != 1 {
		t.Fatalf("got pending=%d manual=%d, want 1 and 1: %+v", pendingChecks, manualChecks, payload.Checks)
	}
	for _, secret := range []string{rec.Name, rec.ID} {
		if strings.Contains(out+stderr, secret) {
			t.Errorf("doctor --json with open+closed leaked closed receipt %q:\nout=%s\nstderr=%s", secret, out, stderr)
		}
	}
	if records := intent.Pending(rec.Dir); len(records) != 2 {
		t.Fatalf("expected both original receipts to remain on disk, got %d", len(records))
	}
}
