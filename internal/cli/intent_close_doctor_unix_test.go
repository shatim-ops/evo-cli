// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package cli

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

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

	rec, err := intent.Open(intent.Dir(w.dir), intent.Intent{
		Tool: "redis_create", Name: "manual-summary-closed", StartedAt: time.Now(),
		Surface: "cli", Counts: true, Ended: true, Sent: true, Key: eng.Maker(), ProjectID: cfg.ProjectID,
	})
	if err != nil {
		t.Fatal(err)
	}

	load := func() (*intent.ManualSnapshot, error) { return intent.PreviewManual(w.dir, rec.ID, cfg.Profile) }
	s, err := load()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err = s.Eligible(intent.ManualOwnerFromConfig(cfg), cfg.ProjectID); err != nil {
		t.Fatal(err)
	}
	if err = s.Apply(t.Context(), load); err != nil {
		t.Fatal(err)
	}

	previous := w.rt.extra
	w.rt.extra = func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "redis.api.cloud.ru" {
			t.Errorf("D121: manually reviewed receipt triggered Redis read: %s", req.URL.Path)
		}
		return previous(req)
	}

	// JSON output: summary check present, no pending operation check, no ID or resource name.
	resetWarnings()
	t.Setenv("EVO_LANG", "en")
	code, out, stderr := runCLI(t, "", "doctor", "--json")
	if code != 0 {
		t.Fatalf("D121: doctor --json exit=%d out=%q stderr=%q", code, out, stderr)
	}
	var payload struct {
		Checks []tools.DoctorCheck `json:"checks"`
		OK     bool                `json:"ok"`
	}
	if err := json.Unmarshal([]byte(out), &payload); err != nil {
		t.Fatalf("D121: invalid doctor --json output: %v\n%s", err, out)
	}
	if !payload.OK {
		t.Fatalf("D121: doctor --json ok=false: %s", out)
	}
	manualChecks := 0
	for _, ch := range payload.Checks {
		if ch.Name == "pending operation" {
			t.Errorf("D121: manually closed receipt appeared in pending operation checks: %+v", ch)
		}
		if ch.Name == "manual intent review" {
			manualChecks++
			if ch.Status != tools.CheckWarn || ch.Detail != "closed manually: 1 (cloud outcome unknown)" {
				t.Errorf("D121: unexpected manual review check: %+v", ch)
			}
		}
	}
	if manualChecks != 1 {
		t.Fatalf("D121: manual intent review checks = %d, want 1: %+v", manualChecks, payload.Checks)
	}
	for _, secret := range []string{rec.Name, rec.ID} {
		if strings.Contains(out+stderr, secret) {
			t.Errorf("D121: doctor --json leaked %q:\nout=%s\nstderr=%s", secret, out, stderr)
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
			t.Fatalf("D121: doctor (%s) exit=%d out=%q stderr=%q", tc.lang, code, out, stderr)
		}
		if !strings.Contains(out, tc.wantLabel) || !strings.Contains(out, tc.wantDetail) {
			t.Errorf("D121: doctor (%s) missing label %q or detail %q:\n%s", tc.lang, tc.wantLabel, tc.wantDetail, out)
		}
		if strings.Contains(out, tc.noPending) {
			t.Errorf("D121: doctor (%s) still lists pending operation:\n%s", tc.lang, out)
		}
		for _, secret := range []string{rec.Name, rec.ID} {
			if strings.Contains(out+stderr, secret) {
				t.Errorf("D121: doctor (%s) leaked %q:\nout=%s\nstderr=%s", tc.lang, secret, out, stderr)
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
		t.Fatalf("D121: doctor --json with open+closed exit=%d out=%q stderr=%q", code, out, stderr)
	}
	payload.Checks = nil
	if err := json.Unmarshal([]byte(out), &payload); err != nil {
		t.Fatalf("D121: invalid doctor --json output: %v\n%s", err, out)
	}
	pendingChecks, manualChecks := 0, 0
	for _, ch := range payload.Checks {
		switch ch.Name {
		case "pending operation":
			pendingChecks++
			if !strings.Contains(ch.Detail, openRec.Name) {
				t.Errorf("D121: pending operation check did not name open receipt %q: %+v", openRec.Name, ch)
			}
		case "manual intent review":
			manualChecks++
			if ch.Detail != "closed manually: 1 (cloud outcome unknown)" {
				t.Errorf("D121: unexpected manual review check: %+v", ch)
			}
		}
	}
	if pendingChecks != 1 || manualChecks != 1 {
		t.Fatalf("D121: got pending=%d manual=%d, want 1 and 1: %+v", pendingChecks, manualChecks, payload.Checks)
	}
	for _, secret := range []string{rec.Name, rec.ID} {
		if strings.Contains(out+stderr, secret) {
			t.Errorf("D121: doctor --json with open+closed leaked closed receipt %q:\nout=%s\nstderr=%s", secret, out, stderr)
		}
	}
	if records := intent.Pending(rec.Dir); len(records) != 2 {
		t.Fatalf("D121: expected both original receipts to remain on disk, got %d", len(records))
	}
}
