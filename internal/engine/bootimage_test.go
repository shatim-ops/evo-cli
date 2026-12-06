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

func TestDeployInputError_NoBootImageHintBySurfaceLanguage(t *testing.T) {
	old := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(old) })

	eng := &Engine{Config: config.Config{}}

	t.Run("ru-cli-names-flag", func(t *testing.T) {
		i18n.SetLang(i18n.RU)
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
		if !strings.Contains(ce.Hint, "--image") {
			t.Errorf("RU hint = %q, want CLI flag --image", ce.Hint)
		}
		if strings.Contains(ce.Hint, "передайте image в вызове") {
			t.Errorf("RU hint still mentions MCP arg phrase: %q", ce.Hint)
		}
	})

	t.Run("en-json-mcp-keeps-arg-name", func(t *testing.T) {
		i18n.SetLang(i18n.EN)
		err := eng.DeployInputError()
		if err == nil {
			t.Fatal("expected error when neither image nor image_id is set")
		}
		var ce *clerrors.CLIError
		if !stderrors.As(err, &ce) || ce.Code != clerrors.CodeConfigInvalid {
			t.Fatalf("expected CONFIG_INVALID CLIError, got %v", err)
		}
		want := "Set image (a name from 'evo image list') or image_id in .evo.yaml ('evo init' picks one), or pass image in the call."
		if ce.Hint != want {
			t.Errorf("EN hint = %q, want %q", ce.Hint, want)
		}
	})
}
