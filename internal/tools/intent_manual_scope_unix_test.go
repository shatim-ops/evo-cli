// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package tools

import (
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/state"
)

func TestPendingNotes_ManualReviewSummaryCount(t *testing.T) {
	t.Setenv(config.EnvConfigDir, t.TempDir())
	root := t.TempDir()
	cfg := config.Config{
		Profile:          "default",
		ProjectID:        "11111111-1111-1111-1111-111111111111",
		KeyID:            "test-key-id-1234",
		Secret:           "test-secret-1234",
		ServiceAccountID: "receipt-account",
	}
	eng := &engine.Engine{Config: cfg, StateDir: root}
	r := New(func(map[string]any) (*engine.Engine, error) { return eng, nil })
	r.SetStateDir(root)

	// Zero receipts: no summary line.
	if notes := r.PendingNotes(root); len(notes) != 0 {
		t.Fatalf("D121: zero receipts: got notes %v, want empty", notes)
	}

	closedRec, err := intent.Open(intent.Dir(root), intent.Intent{
		Tool: "redis_create", Name: "secret-closed-cache", StartedAt: time.Now(),
		Surface: "cli", Counts: true, Ended: true, Sent: true,
		Key: &state.Maker{ServiceAccountID: cfg.ServiceAccountID, KeyID: config.MaskKeyID(cfg.KeyID)}, ProjectID: cfg.ProjectID,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Open receipt before manual close: listed normally, no manual summary.
	notes := r.PendingNotes(root)
	if len(notes) != 1 || !strings.Contains(notes[0], closedRec.Name) || strings.Contains(notes[0], "closed manually:") || strings.Contains(notes[0], "закрыто вручную:") {
		t.Fatalf("D121: open receipt notes = %v", notes)
	}

	load := func() (*intent.ManualSnapshot, error) { return intent.PreviewManual(root, closedRec.ID, cfg.Profile) }
	snap, err := load()
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Close()
	if err := snap.Eligible(intent.ManualOwnerFromConfig(cfg), cfg.ProjectID); err != nil {
		t.Fatal(err)
	}
	if err := snap.Apply(t.Context(), load); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		lang string
		want string
	}{
		{i18n.EN, "closed manually: 1 (cloud outcome unknown)"},
		{i18n.RU, "закрыто вручную: 1 (облачный исход неизвестен)"},
	} {
		orig := i18n.Lang()
		i18n.SetLang(tc.lang)
		got := r.PendingNotes(root)
		i18n.SetLang(orig)
		if len(got) != 1 || got[0] != tc.want {
			t.Fatalf("D121: lang=%s: PendingNotes = %q, want [%q]", tc.lang, got, tc.want)
		}
		if strings.Contains(got[0], closedRec.ID) || strings.Contains(got[0], closedRec.Name) {
			t.Errorf("D121: lang=%s: summary leaked receipt details: %q", tc.lang, got[0])
		}
	}

	// Adding an open receipt keeps the open note and appends one summary line for the manually closed one.
	openRec, err := intent.Open(intent.Dir(root), intent.Intent{
		Tool: "redis_create", Name: "visible-open-cache", StartedAt: time.Now(),
		Surface: "cli", Counts: true, Ended: true, Sent: true,
		Key: &state.Maker{ServiceAccountID: cfg.ServiceAccountID, KeyID: config.MaskKeyID(cfg.KeyID)}, ProjectID: cfg.ProjectID,
	})
	if err != nil {
		t.Fatal(err)
	}
	orig := i18n.Lang()
	i18n.SetLang(i18n.EN)
	got := r.PendingNotes(root)
	i18n.SetLang(orig)
	if len(got) != 2 || !strings.Contains(got[0], openRec.Name) || got[1] != "closed manually: 1 (cloud outcome unknown)" {
		t.Fatalf("D121: open+closed PendingNotes = %q", got)
	}
	joined := strings.Join(got, "\n")
	if strings.Contains(joined, closedRec.ID) || strings.Contains(joined, closedRec.Name) {
		t.Errorf("D121: open+closed PendingNotes leaked closed receipt: %q", joined)
	}

	// Incomplete credentials (missing Secret or KeyID) must NOT collapse the closed receipt into the summary counter.
	for _, tc := range []struct {
		name   string
		keyID  string
		secret string
	}{
		{"key only without secret", cfg.KeyID, ""},
		{"secret only without key", "", cfg.Secret},
	} {
		t.Run(tc.name, func(t *testing.T) {
			halfCfg := cfg
			halfCfg.KeyID = tc.keyID
			halfCfg.Secret = tc.secret
			halfEng := &engine.Engine{Config: halfCfg, StateDir: root}
			halfReg := New(func(map[string]any) (*engine.Engine, error) { return halfEng, nil })
			halfReg.SetStateDir(root)
			i18n.SetLang(i18n.EN)
			defer i18n.SetLang(orig)
			notes := halfReg.PendingNotes(root)
			all := strings.Join(notes, "\n")
			if len(notes) != 2 || !strings.Contains(all, closedRec.Name) || !strings.Contains(all, openRec.Name) || strings.Contains(all, "closed manually:") {
				t.Fatalf("%s: PendingNotes = %q, want both receipts visible without summary", tc.name, notes)
			}
		})
	}
}

func TestPendingNotes_ManualReviewSummaryCount_StaticKey(t *testing.T) {
	t.Setenv(config.EnvConfigDir, t.TempDir())
	root := t.TempDir()
	cfg := config.Config{
		Profile:   "default",
		ProjectID: "11111111-1111-1111-1111-111111111111",
		KeyID:     "abcd1111ef01",
		Secret:    "static-secret-1111",
	}
	eng := &engine.Engine{Config: cfg, StateDir: root}
	r := New(func(map[string]any) (*engine.Engine, error) { return eng, nil })
	r.SetStateDir(root)

	rec, err := intent.Open(intent.Dir(root), intent.Intent{
		Tool: "vpc_create", Name: "qa-net", StartedAt: time.Now(),
		Surface: "cli", Counts: true, Ended: true, Sent: true,
		Key:            eng.Maker(),
		KeyFingerprint: intent.KeyFingerprint(cfg.KeyID),
		KeyAuthDigest:  intent.KeyAuthDigest(cfg.KeyID, cfg.Secret),
		ProjectID:      cfg.ProjectID,
	})
	if err != nil {
		t.Fatal(err)
	}
	load := func() (*intent.ManualSnapshot, error) { return intent.PreviewManual(root, rec.ID, cfg.Profile) }
	snap, err := load()
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Close()
	if err := snap.Eligible(intent.ManualOwnerFromConfig(cfg), cfg.ProjectID); err != nil {
		t.Fatalf("static-key receipt must be eligible: %v", err)
	}
	if err := snap.Apply(t.Context(), load); err != nil {
		t.Fatal(err)
	}

	orig := i18n.Lang()
	i18n.SetLang(i18n.EN)
	defer i18n.SetLang(orig)

	// Same static key + secret sees the manual close summary instead of the closed receipt.
	if got := r.PendingNotes(root); len(got) != 1 || got[0] != "closed manually: 1 (cloud outcome unknown)" {
		t.Fatalf("same static key PendingNotes = %q, want summary only", got)
	}

	// Another key sharing the same mask, a wrong secret for the same key ID, or an
	// incomplete pair must keep the receipt visible rather than collapsing it.
	for _, tc := range []struct {
		name   string
		keyID  string
		secret string
	}{
		{"different key same mask", "abcd2222ef01", cfg.Secret},
		{"same key wrong secret", cfg.KeyID, "wrong-secret-9999"},
		{"key only without secret", cfg.KeyID, ""},
		{"secret only without key", "", cfg.Secret},
	} {
		t.Run(tc.name, func(t *testing.T) {
			otherCfg := cfg
			otherCfg.KeyID = tc.keyID
			otherCfg.Secret = tc.secret
			otherEng := &engine.Engine{Config: otherCfg, StateDir: root}
			otherReg := New(func(map[string]any) (*engine.Engine, error) { return otherEng, nil })
			otherReg.SetStateDir(root)
			if got := otherReg.PendingNotes(root); len(got) != 1 || !strings.Contains(got[0], rec.Name) || strings.Contains(got[0], "closed manually:") {
				t.Fatalf("%s: PendingNotes = %q, want visible receipt %q", tc.name, got, rec.Name)
			}
		})
	}
}

func TestExternalManualReview(t *testing.T) {
	const childRoot = "EVO_TEST_EXTERNAL_REVIEW_ROOT"
	t.Setenv(config.EnvConfigDir, t.TempDir())
	if root := os.Getenv(childRoot); root != "" {
		f := sampleFixture(t, "update", "profile")
		f.root = root
		f.reg.SetStateDir(root)
		f.replyAfterSend(func() (string, bool) {
			// Exit before the handler can mark the sent receipt as ended.
			os.Exit(0)
			return "", true
		})
		f.call(f.preview())
		t.Fatal("child did not reach the write")
	}
	for _, tc := range []struct{ name, verb, id string }{
		{"interrupted", "delete", "a"},
		{"accepted", "delete", "a"},
		{"slash", "delete", "org/repo"},
		{"crash", "update", "a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(config.EnvConfigDir, t.TempDir())
			f := sampleFixture(t, tc.verb, "profile")
			f.args["id"], f.current["id"] = tc.id, tc.id
			switch tc.name {
			case "crash":
				cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestExternalManualReview$")
				cmd.Env = []string{childRoot + "=" + f.root, "TMPDIR=" + f.root, "GORACE=atexit_sleep_ms=0"}
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("child: %v %s", err, out)
				}
			case "interrupted":
				f.interrupt()
			default:
				f.replyAfterSend(func() (string, bool) {
					return toJSON(map[string]any{"id": tc.id, "status": "deletion_requested"}), false
				})
				if out := f.call(f.preview()); out["status"] != "deletion_requested" {
					t.Fatal(out)
				}
			}
			left := f.pending()
			if len(left) != 1 || !left[0].Sent || !left[0].OwnerLock || left[0].InFlight() || left[0].Ended == (tc.name == "crash") {
				t.Fatal("wrong receipt lifecycle")
			}
			checkExternalManualReview(t, f, left[0].ID)
		})
	}
}

func checkExternalManualReview(t *testing.T, f *sampleCall, receipt string) {
	t.Helper()
	sent := f.sent
	f.missing = true
	if out := f.call(""); out["reason"] != "NOT_FOUND" || !strings.Contains(toJSON(out), "evo intent close") {
		t.Fatal(out)
	}
	f.missing = false
	eng, err := f.reg.newEngine(nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg := eng.Config
	load := func() (*intent.ManualSnapshot, error) {
		return intent.PreviewManual(f.root, receipt, cfg.Profile)
	}
	snap, err := load()
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Close()
	if err := CheckManualIntentScope(snap.Record, cfg); err != nil {
		t.Fatal(err)
	}
	if err := snap.Eligible(intent.ManualOwnerFromConfig(cfg), cfg.ProjectID); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*intent.Intent){
		"target":    func(in *intent.Intent) { in.TargetID = "b" },
		"project":   func(in *intent.Intent) { in.ProjectID = "" },
		"operation": func(in *intent.Intent) { in.Operation = "sample_action" },
		"builtin": func(in *intent.Intent) {
			in.Tool, in.Operation, in.Name, in.Target = "redis_create", "redis_create", "cache", ""
		},
		"ambiguous": func(in *intent.Intent) {
			in.ExternalCanon = []byte(`{"id":"b","id":"a","project_id":"` + sampleProject + `"}`)
		},
		"keyless":   func(in *intent.Intent) { in.TokenSource = "file" },
		"arguments": func(in *intent.Intent) { in.ExternalCanon = nil },
	} {
		in := snap.Record
		change(&in)
		if CheckManualIntentScope(in, cfg) == nil {
			t.Errorf("accepted invalid %s", name)
		}
	}
	for _, id := range []string{"", " org", "org ", "org\nrepo", "org\\repo", ".", "..", "org/../repo", "org/./repo", "/org", "org/", "org//repo"} {
		in := snap.Record
		in.Target, in.TargetID = "id="+id, id
		in.ExternalCanon = []byte(toJSON(map[string]any{"project_id": sampleProject, "id": id}))
		if CheckManualIntentScope(in, cfg) == nil {
			t.Errorf("accepted unsafe target %q", id)
		}
	}
	if err := snap.Apply(t.Context(), load); err != nil {
		t.Fatal(err)
	}
	checks, _ := f.reg.doctorRecords(t.Context(), f.root, eng, cfg.ProjectID)
	reviews := 0
	for _, check := range checks {
		if check.Name == "pending operation" {
			t.Fatal("reviewed receipt still pending in doctor")
		}
		if check.Name == "manual intent review" && check.Status == CheckWarn && check.Detail == manualClosedSummary(1, false) {
			reviews++
		}
	}
	if reviews != 1 {
		t.Fatalf("unexpected doctor summary: %v", checks)
	}
	if notes := f.reg.PendingNotes(f.root); len(notes) != 1 || notes[0] != manualClosedSummary(1, false) {
		t.Fatalf("review not reflected in diagnostics: %v", notes)
	}
	if !strings.Contains(toJSON(f.call("")["interrupted"]), receipt) || f.sent != sent {
		t.Fatal("local review bypassed repeat protection")
	}
}
