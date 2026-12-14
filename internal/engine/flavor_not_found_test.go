// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	stderrors "errors"
	"strconv"
	"strings"
	"testing"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

func TestFlavorNotFound_QuotesCloudNameAndID(t *testing.T) {
	const (
		flavorName = "low-2-4\nspoofed-line\r\x1b[31m"
		flavorID   = "fl-1\nspoofed-id\r\x1b[32m"
	)
	for _, lang := range []string{i18n.EN, i18n.RU} {
		t.Run(lang, func(t *testing.T) {
			i18n.SetLang(lang)
			t.Cleanup(func() { i18n.SetLang(i18n.EN) })

			err := flavorNotFound("missing-flavor", []*provision.Flavor{{ID: flavorID, Name: flavorName}})
			var ce *clerrors.CLIError
			if !stderrors.As(err, &ce) {
				t.Fatalf("flavorNotFound = %v, want CLIError", err)
			}
			for _, raw := range []string{"\n", "\r", "\x1b"} {
				if strings.Contains(ce.Message, raw) {
					t.Errorf("%s message contains raw %q: %q", lang, raw, ce.Message)
				}
			}
			wantEntry := strconv.Quote(flavorName) + " (" + strconv.Quote(flavorID) + ")"
			if !strings.Contains(ce.Message, wantEntry) {
				t.Errorf("%s message = %q, want %q", lang, ce.Message, wantEntry)
			}
		})
	}
}
