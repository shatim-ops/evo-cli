// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/state"
)

func TestCheckManualIntentScope_TargetValidation(t *testing.T) {
	cfg := config.Config{ProjectID: "11111111-1111-1111-1111-111111111111"}
	cases := []struct {
		name string
		in   intent.Intent
		cfg  config.Config
		want bool
	}{
		{
			name: "redis_create valid name",
			in:   intent.Intent{Tool: "redis_create", Name: "cache-1", ProjectID: cfg.ProjectID},
			cfg:  cfg,
			want: true,
		},
		{
			name: "redis_create empty name with unrecognized target refused",
			in:   intent.Intent{Tool: "redis_create", Name: "", Target: "bogus=value", ProjectID: cfg.ProjectID},
			cfg:  cfg,
			want: false,
		},
		{
			name: "redis_create empty name with declared auxiliary target refused",
			in:   intent.Intent{Tool: "redis_create", Name: "", Target: "subnet_id=sub-1", ProjectID: cfg.ProjectID},
			cfg:  cfg,
			want: false,
		},
		{
			name: "redis_create valid name with unrecognized target refused",
			in:   intent.Intent{Tool: "redis_create", Name: "cache-1", Target: "bogus=value", ProjectID: cfg.ProjectID},
			cfg:  cfg,
			want: false,
		},
		{
			name: "redis_create valid name with empty target value refused",
			in:   intent.Intent{Tool: "redis_create", Name: "cache-1", Target: "subnet_id=", ProjectID: cfg.ProjectID},
			cfg:  cfg,
			want: false,
		},
		{
			name: "redis_create valid name with bare target refused",
			in:   intent.Intent{Tool: "redis_create", Name: "cache-1", Target: "subnet_id", ProjectID: cfg.ProjectID},
			cfg:  cfg,
			want: false,
		},
		{
			name: "redis_create whitespace name refused",
			in:   intent.Intent{Tool: "redis_create", Name: "   ", ProjectID: cfg.ProjectID},
			cfg:  cfg,
			want: false,
		},
		{
			name: "backup_create valid name and declared source target",
			in:   intent.Intent{Tool: "backup_create", Name: "daily", Target: "vm_id=vm-1", ProjectID: cfg.ProjectID},
			cfg:  cfg,
			want: true,
		},
		{
			name: "secret_add_version valid path target",
			in:   intent.Intent{Tool: "secret_add_version", Target: "path=app/db", ProjectID: cfg.ProjectID},
			cfg:  cfg,
			want: true,
		},
		{
			name: "secret_add_version unrecognized target refused",
			in:   intent.Intent{Tool: "secret_add_version", Target: "other=app/db", ProjectID: cfg.ProjectID},
			cfg:  cfg,
			want: false,
		},
		{
			name: "secret_add_version name without target refused",
			in:   intent.Intent{Tool: "secret_add_version", Name: "app/db", ProjectID: cfg.ProjectID},
			cfg:  cfg,
			want: false,
		},
		{
			name: "ar_delete valid id target",
			in:   intent.Intent{Tool: "ar_delete", Target: "id=reg-1", ProjectID: cfg.ProjectID},
			cfg:  cfg,
			want: true,
		},
		{
			name: "ar_delete name without target refused",
			in:   intent.Intent{Tool: "ar_delete", Name: "reg-1", ProjectID: cfg.ProjectID},
			cfg:  cfg,
			want: false,
		},
		{
			name: "ca_start valid name",
			in:   intent.Intent{Tool: "ca_start", Name: "web", ProjectID: cfg.ProjectID},
			cfg:  cfg,
			want: true,
		},
		{
			name: "ca_start unrecognized target refused",
			in:   intent.Intent{Tool: "ca_start", Name: "web", Target: "bogus=1", ProjectID: cfg.ProjectID},
			cfg:  cfg,
			want: false,
		},
		{
			name: "k8s_add_addon ID-targeted tool refused even without target",
			in:   intent.Intent{Tool: "k8s_add_addon", Name: "ingress", ProjectID: cfg.ProjectID},
			cfg:  cfg,
			want: false,
		},
		{
			name: "snat_create protected network create refused",
			in:   intent.Intent{Tool: "snat_create", Name: "gw-1", ProjectID: cfg.ProjectID},
			cfg:  cfg,
			want: false,
		},
		{
			name: "redis_list read-only project tool refused",
			in:   intent.Intent{Tool: "redis_list", Name: "cache-1", ProjectID: cfg.ProjectID},
			cfg:  cfg,
			want: false,
		},
		{
			name: "empty config project refused",
			in:   intent.Intent{Tool: "redis_create", Name: "cache-1"},
			cfg:  config.Config{},
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckManualIntentScope(tc.in, tc.cfg)
			if (err == nil) != tc.want {
				t.Fatalf("CheckManualIntentScope(%+v) = %v, want ok=%v", tc.in, err, tc.want)
			}
		})
	}
}

func TestPendingNotes_ManualReviewSummaryCount(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("manual intent close decisions are not published on Windows")
	}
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
		t.Fatalf("zero receipts: got notes %v, want empty", notes)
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
		t.Fatalf("open receipt notes = %v", notes)
	}

	load := func() (*intent.ManualSnapshot, error) { return intent.PreviewManual(root, closedRec.ID, cfg.Profile) }
	snap, err := load()
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Close()
	if err := snap.Eligible(eng.Maker(), cfg.ProjectID); err != nil {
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
			t.Fatalf("lang=%s: PendingNotes = %q, want [%q]", tc.lang, got, tc.want)
		}
		if strings.Contains(got[0], closedRec.ID) || strings.Contains(got[0], closedRec.Name) {
			t.Errorf("lang=%s: summary leaked receipt details: %q", tc.lang, got[0])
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
		t.Fatalf("open+closed PendingNotes = %q", got)
	}
	joined := strings.Join(got, "\n")
	if strings.Contains(joined, closedRec.ID) || strings.Contains(joined, closedRec.Name) {
		t.Errorf("open+closed PendingNotes leaked closed receipt: %q", joined)
	}
}
