// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	stderrors "errors"
	"strconv"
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
		in     string
		want   string
		wantOK bool
	}{
		{"00000000-0000-4000-8000-000000000001", "'00000000-0000-4000-8000-000000000001'", true},
		{"vm-1", "'vm-1'", true},
		{"id;seg", "'id;seg'", true},
		{"$(token)", "'$(token)'", true},
		{"`token`", "'`token`'", true},
		{"a'$(token);b", `'a'\''$(token);b'`, true},
		{"vm-1\nline-2", "", false},
		{"vm-1\rline-2", "", false},
		{"vm-1\x1b[31m", "", false},
		{"vm-1\u202e", "", false},
		{"", "", false},
		{"vm-\xff", "", false},
	}
	for _, tc := range cases {
		got, ok := shellQuoteCLI(tc.in)
		if ok != tc.wantOK || got != tc.want {
			t.Errorf("shellQuoteCLI(%q) = (%q, %v), want (%q, %v)", tc.in, got, ok, tc.want, tc.wantOK)
		}
	}
}

func TestCLIHintCommands_SingleQuoteShellMetacharacters(t *testing.T) {
	const (
		validUUID  = "00000000-0000-4000-8000-000000000001"
		specialID  = "a'$(token);b"
		nonPrintID = "vm-1\nline-2\r\x1b[31m"
		singleUUID = "'00000000-0000-4000-8000-000000000001'"
		singleSpec = `'a'\''$(token);b'`
		doubleSpec = `"a'$(token);b"`
	)

	t.Run("AdoptedVM", func(t *testing.T) {
		i18n.SetLang(i18n.RU)
		t.Cleanup(func() { i18n.SetLang(i18n.EN) })
		recorded := time.Now()

		for _, tc := range []struct {
			name    string
			id      string
			wantCmd string
			badCmd  string
		}{
			{"uuid", validUUID, "evo vm delete " + singleUUID, ""},
			{"metachar", specialID, "evo vm delete " + singleSpec, "evo vm delete " + doubleSpec},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rec := state.DeploymentRecord{ID: tc.id, VMID: tc.id, CreatedAt: recorded}
				vm := &provision.VM{ID: tc.id, CreatedAt: recorded.Add(-24 * time.Hour)}
				var ce *clerrors.CLIError
				if err := AdoptedVM(rec, vm); !stderrors.As(err, &ce) {
					t.Fatalf("AdoptedVM = %v, want CLIError", err)
				}
				if !strings.Contains(ce.Message, strconv.Quote(tc.id)) {
					t.Errorf("prose message should keep strconv.Quote: %q", ce.Message)
				}
				if !strings.Contains(ce.Hint, tc.wantCmd) {
					t.Errorf("RU hint = %q, want %q", ce.Hint, tc.wantCmd)
				}
				if tc.badCmd != "" && strings.Contains(ce.Hint, tc.badCmd) {
					t.Errorf("RU hint must not contain %q: %q", tc.badCmd, ce.Hint)
				}
			})
		}

		t.Run("non_printable", func(t *testing.T) {
			rec := state.DeploymentRecord{ID: nonPrintID, VMID: nonPrintID, CreatedAt: recorded}
			vm := &provision.VM{ID: nonPrintID, CreatedAt: recorded.Add(-24 * time.Hour)}
			var ce *clerrors.CLIError
			if err := AdoptedVM(rec, vm); !stderrors.As(err, &ce) {
				t.Fatalf("AdoptedVM = %v, want CLIError", err)
			}
			for _, raw := range []string{"\n", "\r", "\x1b"} {
				if strings.Contains(ce.Hint, raw) {
					t.Errorf("hint contains raw %q: %q", raw, ce.Hint)
				}
			}
			if strings.Contains(ce.Hint, "evo vm delete") {
				t.Errorf("non-printable ID must not emit broken delete command: %q", ce.Hint)
			}
			if !strings.Contains(ce.Hint, strconv.Quote(nonPrintID)) || !strings.Contains(ce.Hint, "evo vm list") {
				t.Errorf("hint should show diagnostic ID and evo vm list: %q", ce.Hint)
			}
		})
	})

	t.Run("vmStopped_and_inTransit", func(t *testing.T) {
		for _, lang := range []string{i18n.EN, i18n.RU} {
			i18n.SetLang(lang)
			t.Cleanup(func() { i18n.SetLang(i18n.EN) })

			for _, tc := range []struct {
				name       string
				id         string
				wantQuoted string
				badQuoted  string
			}{
				{"uuid", validUUID, singleUUID, ""},
				{"metachar", specialID, singleSpec, doubleSpec},
			} {
				eng, _, _ := stoppedEngine(t, vmIn("stopped"))
				rec := &state.DeploymentRecord{VMID: tc.id}
				_, err := eng.vmStopped(context.Background(), rec, clerrors.CodeSSHTimeout)
				var ce *clerrors.CLIError
				if !stderrors.As(err, &ce) {
					t.Fatalf("%s/%s vmStopped = %v, want CLIError", lang, tc.name, err)
				}
				if !strings.Contains(ce.Message, strconv.Quote(tc.id)) {
					t.Errorf("%s/%s vmStopped message should keep strconv.Quote: %q", lang, tc.name, ce.Message)
				}
				if !strings.Contains(ce.Hint, "evo vm start "+tc.wantQuoted) {
					t.Errorf("%s/%s vmStopped hint = %q, want evo vm start %s", lang, tc.name, ce.Hint, tc.wantQuoted)
				}
				if tc.badQuoted != "" && strings.Contains(ce.Hint, "evo vm start "+tc.badQuoted) {
					t.Errorf("%s/%s vmStopped hint must not double-quote: %q", lang, tc.name, ce.Hint)
				}

				base := clerrors.New(clerrors.CodeSSHTimeout, "ssh failed", "")
				terr := inTransit(base, rec, "starting")
				ce = nil
				if !stderrors.As(terr, &ce) {
					t.Fatalf("%s/%s inTransit = %v, want CLIError", lang, tc.name, terr)
				}
				if !strings.Contains(ce.Message, strconv.Quote(tc.id)) {
					t.Errorf("%s/%s inTransit message should keep strconv.Quote: %q", lang, tc.name, ce.Message)
				}
				if !strings.Contains(ce.Hint, "evo vm get "+tc.wantQuoted) {
					t.Errorf("%s/%s inTransit hint = %q, want evo vm get %s", lang, tc.name, ce.Hint, tc.wantQuoted)
				}
				if tc.badQuoted != "" && strings.Contains(ce.Hint, "evo vm get "+tc.badQuoted) {
					t.Errorf("%s/%s inTransit hint must not double-quote: %q", lang, tc.name, ce.Hint)
				}
			}

			// Non-printable ID falls back to diagnostic quote + evo vm list.
			eng, _, _ := stoppedEngine(t, vmIn("stopped"))
			rec := &state.DeploymentRecord{VMID: nonPrintID}
			_, err := eng.vmStopped(context.Background(), rec, clerrors.CodeSSHTimeout)
			var ce *clerrors.CLIError
			if !stderrors.As(err, &ce) {
				t.Fatalf("%s non-printable vmStopped = %v, want CLIError", lang, err)
			}
			if strings.Contains(ce.Hint, "evo vm start") || !strings.Contains(ce.Hint, strconv.Quote(nonPrintID)) || !strings.Contains(ce.Hint, "evo vm list") {
				t.Errorf("%s non-printable vmStopped hint = %q", lang, ce.Hint)
			}
			base := clerrors.New(clerrors.CodeSSHTimeout, "ssh failed", "")
			terr := inTransit(base, rec, "starting")
			ce = nil
			if !stderrors.As(terr, &ce) {
				t.Fatalf("%s non-printable inTransit = %v, want CLIError", lang, terr)
			}
			if strings.Contains(ce.Hint, "evo vm get") || !strings.Contains(ce.Hint, strconv.Quote(nonPrintID)) || !strings.Contains(ce.Hint, "evo vm list") {
				t.Errorf("%s non-printable inTransit hint = %q", lang, ce.Hint)
			}
		}
	})

	t.Run("awaitCreated_timeout", func(t *testing.T) {
		for _, lang := range []string{i18n.EN, i18n.RU} {
			i18n.SetLang(lang)
			t.Cleanup(func() { i18n.SetLang(i18n.EN) })

			for _, id := range []string{validUUID, specialID, nonPrintID} {
				cloud := &mockCloudAPI{
					getVMFn: func(_ context.Context, vmID string) (*provision.VM, error) {
						return &provision.VM{ID: vmID, Status: "creating"}, nil
					},
				}
				eng, dir := newTestEngine(t, cloud, newMockDeployer())
				eng.Timings.VMPollTimeout = 10 * time.Millisecond
				eng.Timings.VMPollInterval = 2 * time.Millisecond
				rec := &state.DeploymentRecord{ID: id, VMID: id, Status: "creating"}
				sf := &state.File{Version: 1}
				err := eng.awaitCreated(context.Background(), rec, sf, state.DefaultPath(dir))
				var ce *clerrors.CLIError
				if !stderrors.As(err, &ce) {
					t.Fatalf("%s awaitCreated(%q) = %v, want CLIError", lang, id, err)
				}
				if !strings.Contains(ce.Message, strconv.Quote(id)) {
					t.Errorf("%s awaitCreated message should keep strconv.Quote: %q", lang, ce.Message)
				}
				if q, ok := shellQuoteCLI(id); ok {
					if !strings.Contains(ce.Hint, "evo vm get "+q) {
						t.Errorf("%s awaitCreated hint = %q, want evo vm get %s", lang, ce.Hint, q)
					}
					if strings.Contains(ce.Hint, "evo vm get "+strconv.Quote(id)) {
						t.Errorf("%s awaitCreated hint must not double-quote: %q", lang, ce.Hint)
					}
				} else {
					if strings.Contains(ce.Hint, "evo vm get") || !strings.Contains(ce.Hint, strconv.Quote(id)) || !strings.Contains(ce.Hint, "evo vm list") {
						t.Errorf("%s non-printable awaitCreated hint = %q", lang, ce.Hint)
					}
				}
			}
		}
	})
}
