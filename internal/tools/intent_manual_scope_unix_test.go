// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package tools

import (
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
	if err := snap.Eligible(eng.Maker(), intent.KeyFingerprint(cfg.KeyID), cfg.ProjectID); err != nil {
		t.Fatal(err)
	}
	if err := snap.Apply(load); err != nil {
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
}

func TestPendingNotes_ManualReviewSummaryCount_StaticKey(t *testing.T) {
	t.Setenv(config.EnvConfigDir, t.TempDir())
	root := t.TempDir()
	cfg := config.Config{
		Profile:   "default",
		ProjectID: "11111111-1111-1111-1111-111111111111",
		KeyID:     "abcd1111ef01",
	}
	eng := &engine.Engine{Config: cfg, StateDir: root}
	r := New(func(map[string]any) (*engine.Engine, error) { return eng, nil })
	r.SetStateDir(root)

	rec, err := intent.Open(intent.Dir(root), intent.Intent{
		Tool: "vpc_create", Name: "qa-net", StartedAt: time.Now(),
		Surface: "cli", Counts: true, Ended: true, Sent: true,
		Key:            eng.Maker(),
		KeyFingerprint: intent.KeyFingerprint(cfg.KeyID),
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
	if err := snap.Eligible(eng.Maker(), intent.KeyFingerprint(cfg.KeyID), cfg.ProjectID); err != nil {
		t.Fatalf("static-key receipt must be eligible: %v", err)
	}
	if err := snap.Apply(load); err != nil {
		t.Fatal(err)
	}

	orig := i18n.Lang()
	i18n.SetLang(i18n.EN)
	defer i18n.SetLang(orig)

	// Same static key sees the manual close summary instead of the closed receipt.
	if got := r.PendingNotes(root); len(got) != 1 || got[0] != "closed manually: 1 (cloud outcome unknown)" {
		t.Fatalf("same static key PendingNotes = %q, want summary only", got)
	}

	// Another static key sharing the same display mask must still see the open receipt, not hide it.
	otherCfg := cfg
	otherCfg.KeyID = "abcd2222ef01"
	otherEng := &engine.Engine{Config: otherCfg, StateDir: root}
	otherReg := New(func(map[string]any) (*engine.Engine, error) { return otherEng, nil })
	otherReg.SetStateDir(root)
	if got := otherReg.PendingNotes(root); len(got) != 1 || !strings.Contains(got[0], rec.Name) || strings.Contains(got[0], "closed manually:") {
		t.Fatalf("other static key PendingNotes = %q, want visible receipt %q", got, rec.Name)
	}
}
