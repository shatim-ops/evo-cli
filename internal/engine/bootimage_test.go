// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	stderrors "errors"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/config"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)

func TestDeployInputError_NoBootImageHintIsMCPSafe(t *testing.T) {
	old := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(old) })

	eng := &Engine{Config: config.Config{}}

	for _, tc := range []struct {
		lang string
		want string
	}{
		{
			lang: i18n.RU,
			want: "Задайте image (имя из 'evo image list') или image_id в .evo.yaml ('evo init' выберет образ сам) или передайте image в вызове.",
		},
		{
			lang: i18n.EN,
			want: "Set image (a name from 'evo image list') or image_id in .evo.yaml ('evo init' picks one), or pass image in the call.",
		},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			i18n.SetLang(tc.lang)
			err := eng.DeployInputError()
			if err == nil {
				t.Fatal("expected error when neither image nor image_id is set")
			}
			if got := MissingSetting(err); got != "image" {
				t.Errorf("MissingSetting = %q, want %q", got, "image")
			}
			var ce *clerrors.CLIError
			if !stderrors.As(err, &ce) || ce.Code != clerrors.CodeConfigInvalid {
				t.Fatalf("expected CONFIG_INVALID CLIError, got %v", err)
			}
			if strings.Contains(ce.Hint, "--image") {
				t.Errorf("%s hint leaks CLI flag --image into engine/MCP: %q", tc.lang, ce.Hint)
			}
			if ce.Hint != tc.want {
				t.Errorf("%s hint = %q, want %q", tc.lang, ce.Hint, tc.want)
			}
		})
	}
}
