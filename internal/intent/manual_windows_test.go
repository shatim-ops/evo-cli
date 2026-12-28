// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build windows

package intent

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/state"
)

func TestIntentManualWindowsRefusal(t *testing.T) {
	defer i18n.SetLang(i18n.Lang())
	root := t.TempDir()
	cfgDir := t.TempDir()
	t.Setenv("CLOUDRU_CONFIG_DIR", cfgDir)

	rec, err := Open(Dir(root), Intent{
		Tool:      "redis_create",
		Name:      "data",
		Surface:   "cli",
		StartedAt: time.Now(),
		Ended:     true,
		Counts:    true,
		Sent:      true,
		Key:       &state.Maker{ServiceAccountID: "account", KeyID: "1234****5678"},
		ProjectID: "project",
	})
	if err != nil {
		t.Fatal(err)
	}
	path := recordPath(rec.Dir, rec.ID)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	if HasManualDecisions() {
		t.Fatal("HasManualDecisions must be false on Windows")
	}

	for _, tc := range []struct {
		lang string
		want []string
	}{
		{"en", []string{"Windows", "not supported"}},
		{"ru", []string{"Windows", "не поддерживается"}},
	} {
		i18n.SetLang(tc.lang)
		snap, err := PreviewManual(root, rec.ID, "default")
		if snap != nil || err == nil {
			t.Fatalf("%s: PreviewManual = (%v, %v), want explicit refusal", tc.lang, snap, err)
		}
		var ce *clerrors.CLIError
		if !errors.As(err, &ce) || ce.Code != clerrors.CodeConfigInvalid {
			t.Fatalf("%s: err = %T (%v), want CLIError %s", tc.lang, err, err, clerrors.CodeConfigInvalid)
		}
		for _, sub := range tc.want {
			if !strings.Contains(ce.Message, sub) {
				t.Errorf("%s: message %q does not contain %q", tc.lang, ce.Message, sub)
			}
		}
		if ce.Hint == "" {
			t.Errorf("%s: hint is empty", tc.lang)
		}
	}

	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("receipt changed on Windows refusal: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cfgDir, "intent-decisions")); !os.IsNotExist(err) {
		t.Fatalf("intent-decisions directory must not be created on Windows: %v", err)
	}
}
