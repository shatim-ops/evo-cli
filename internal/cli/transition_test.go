// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/confirm"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/tools"
	"github.com/spf13/cobra"
)

func TestUpdateCLIConsent(t *testing.T) {
	stdin, tty := confirm.Stdin, confirm.StdinIsTTY
	yes, dry, js, stamp := flagYes, flagDryRun, flagJSON, flagConfirmPreview
	defer func() {
		confirm.Stdin, confirm.StdinIsTTY = stdin, tty
		flagYes, flagDryRun, flagJSON, flagConfirmPreview = yes, dry, js, stamp
	}()
	for _, human := range []bool{false, true} {
		for _, tc := range []struct {
			name          string
			tty, yes, dry bool
			token, answer string
			code, writes  int
		}{
			{"unattended", false, true, false, "", "", 3, 0},
			{"inspect", false, false, true, "", "", 0, 0},
			{"person", true, false, false, "", "y\n", 0, 1},
			{"yes still asks", true, true, false, "", "n\n", 3, 0},
			{"approved", false, true, false, "signed", "", 0, 1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				flagYes, flagDryRun, flagJSON, flagConfirmPreview = tc.yes, tc.dry, false, tc.token
				confirm.Stdin = strings.NewReader(tc.answer)
				confirm.StdinIsTTY = func() bool { return tc.tty }
				var stream bytes.Buffer
				cmd := &cobra.Command{Use: "update"}
				cmd.SetOut(&stream)
				cmd.SetErr(&stream)
				tl, _ := tools.New(nil).Lookup("disk_resize")
				tl.Decl.BindTransitionPreview = true
				writes := 0
				tl.Handler = func(_ context.Context, a map[string]any) (string, bool) {
					if a["preview_token"] != nil || a["confirm_preview"] != nil {
						t.Fatalf("CLI metadata leaked into arguments: %v", a)
					}
					if a["confirmed"] == true {
						writes++
						return `{"status":"updated"}`, false
					}
					return `{"status":"confirmation_required","diff":["name: old → new"],"confirm_preview":"signed"}`, true
				}
				_, err := invokeTool(t.Context(), cmd, tl, map[string]any{}, human, toolHints{})
				if clierrors.ExitCode(err) != tc.code || writes != tc.writes {
					t.Fatalf("%v: writes %d, output %s", err, writes, stream.String())
				}
				if tc.token == "" && (!strings.Contains(stream.String(), "old → new") || !strings.Contains(stream.String(), "--confirm-preview signed")) {
					t.Fatal(stream.String())
				}
				if tc.tty && !strings.Contains(stream.String(), "[y/N]") {
					t.Fatal(stream.String())
				}
			})
		}
	}
}
