// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	stderrors "errors"
	"strings"
	"testing"
	"time"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

func TestShellQuoteCLI(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"vm-1", "'vm-1'"},
		{"$(id)", "'$(id)'"},
		{"`id`", "'`id`'"},
		{"a'$(id)", `'a'\''$(id)'`},
		{"vm-1\nrm -rf /", `'vm-1\nrm -rf /'`},
		{"vm-1\x1b[31m", `'vm-1\x1b[31m'`},
	}
	for _, tc := range cases {
		if got := shellQuoteCLI(tc.in); got != tc.want {
			t.Errorf("shellQuoteCLI(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestCLIHintCommands_SingleQuoteShellMetacharacters(t *testing.T) {
	const hostileID = "$(id)"
	const singleQuoted = "'$(id)'"
	const doubleQuoted = `"$(id)"`

	t.Run("AdoptedVM", func(t *testing.T) {
		recorded := time.Now()
		rec := state.DeploymentRecord{ID: hostileID, VMID: hostileID, CreatedAt: recorded}
		vm := &provision.VM{ID: hostileID, CreatedAt: recorded.Add(-24 * time.Hour)}

		i18n.SetLang(i18n.RU)
		t.Cleanup(func() { i18n.SetLang(i18n.EN) })
		err := AdoptedVM(rec, vm)
		var ce *clerrors.CLIError
		if !stderrors.As(err, &ce) {
			t.Fatalf("AdoptedVM = %v, want CLIError", err)
		}
		if !strings.Contains(ce.Message, doubleQuoted) {
			t.Errorf("prose message should keep strconv.Quote: %q", ce.Message)
		}
		if !strings.Contains(ce.Hint, "evo vm delete "+singleQuoted) {
			t.Errorf("RU hint should single-quote CLI arg: %q", ce.Hint)
		}
		if strings.Contains(ce.Hint, "evo vm delete "+doubleQuoted) {
			t.Errorf("RU hint must not double-quote CLI arg: %q", ce.Hint)
		}
	})

	t.Run("vmStopped_and_inTransit", func(t *testing.T) {
		for _, lang := range []string{i18n.EN, i18n.RU} {
			i18n.SetLang(lang)
			t.Cleanup(func() { i18n.SetLang(i18n.EN) })

			eng, _, _ := stoppedEngine(t, vmIn("stopped"))
			rec := &state.DeploymentRecord{VMID: hostileID}
			_, err := eng.vmStopped(context.Background(), rec, clerrors.CodeSSHTimeout)
			var ce *clerrors.CLIError
			if !stderrors.As(err, &ce) {
				t.Fatalf("%s vmStopped = %v, want CLIError", lang, err)
			}
			if !strings.Contains(ce.Message, doubleQuoted) {
				t.Errorf("%s vmStopped message should keep strconv.Quote: %q", lang, ce.Message)
			}
			if !strings.Contains(ce.Hint, "evo vm start "+singleQuoted) || strings.Contains(ce.Hint, "evo vm start "+doubleQuoted) {
				t.Errorf("%s vmStopped hint = %q, want single-quoted evo vm start", lang, ce.Hint)
			}

			base := clerrors.New(clerrors.CodeSSHTimeout, "ssh failed", "")
			terr := inTransit(base, rec, "starting")
			ce = nil
			if !stderrors.As(terr, &ce) {
				t.Fatalf("%s inTransit = %v, want CLIError", lang, terr)
			}
			if !strings.Contains(ce.Message, doubleQuoted) {
				t.Errorf("%s inTransit message should keep strconv.Quote: %q", lang, ce.Message)
			}
			if !strings.Contains(ce.Hint, "evo vm get "+singleQuoted) || strings.Contains(ce.Hint, "evo vm get "+doubleQuoted) {
				t.Errorf("%s inTransit hint = %q, want single-quoted evo vm get", lang, ce.Hint)
			}
		}
	})

	t.Run("awaitCreated_timeout", func(t *testing.T) {
		for _, lang := range []string{i18n.EN, i18n.RU} {
			i18n.SetLang(lang)
			t.Cleanup(func() { i18n.SetLang(i18n.EN) })

			cloud := &mockCloudAPI{
				getVMFn: func(_ context.Context, id string) (*provision.VM, error) {
					return &provision.VM{ID: id, Status: "creating"}, nil
				},
			}
			eng, dir := newTestEngine(t, cloud, newMockDeployer())
			eng.Timings.VMPollTimeout = 10 * time.Millisecond
			eng.Timings.VMPollInterval = 2 * time.Millisecond
			rec := &state.DeploymentRecord{ID: hostileID, VMID: hostileID, Status: "creating"}
			sf := &state.File{Version: 1}
			err := eng.awaitCreated(context.Background(), rec, sf, state.DefaultPath(dir))
			var ce *clerrors.CLIError
			if !stderrors.As(err, &ce) {
				t.Fatalf("%s awaitCreated = %v, want CLIError", lang, err)
			}
			if !strings.Contains(ce.Message, doubleQuoted) {
				t.Errorf("%s awaitCreated message should keep strconv.Quote: %q", lang, ce.Message)
			}
			if !strings.Contains(ce.Hint, "evo vm get "+singleQuoted) || strings.Contains(ce.Hint, "evo vm get "+doubleQuoted) {
				t.Errorf("%s awaitCreated hint = %q, want single-quoted evo vm get", lang, ce.Hint)
			}
		}
	})
}
