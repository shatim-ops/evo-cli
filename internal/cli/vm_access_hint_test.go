// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)

func TestVMAccessFileLine_TellsNotToReadContents(t *testing.T) {
	const fakePath = "vm-access/0123456789abcdef0123456789abcdef.txt"
	cfgDir := filepath.Join(t.TempDir(), "evo")
	t.Setenv(config.EnvConfigDir, cfgDir)
	t.Setenv("APPDATA", filepath.Dir(cfgDir))
	for _, tc := range []struct {
		lang       string
		wantGive   string
		wantNoRead string
	}{
		{i18n.EN, "give this path to the person", "do not read the file"},
		{i18n.RU, "передайте этот путь человеку", "не читайте файл"},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			prev := i18n.Lang()
			i18n.SetLang(tc.lang)
			t.Cleanup(func() { i18n.SetLang(prev) })

			line := vmAccessFileLine(fakePath)
			if !strings.Contains(line, fakePath) || !strings.Contains(line, cfgDir) {
				t.Errorf("vmAccessFileLine(%q) = %q, missing path or config dir %q", fakePath, line, cfgDir)
			}
			if !strings.Contains(line, tc.wantGive) || !strings.Contains(line, tc.wantNoRead) {
				t.Errorf("vmAccessFileLine(%q) = %q, want %q and %q", fakePath, line, tc.wantGive, tc.wantNoRead)
			}
		})
	}
}
