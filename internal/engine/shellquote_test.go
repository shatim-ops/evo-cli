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
		{"имя 1", "'имя 1'", true},
		{"a'$(token);b", "", false},
		{"a\u2018b", "", false},
		{"a\u2019b", "", false},
		{"a\u201ab", "", false},
		{"a\u201bb", "", false},
		{"vm-1\nline-2", "", false},
		{"vm-1\rline-2", "", false},
		{"vm-1\x1b[31m", "", false},
		{"vm-1\u202e", "", false},
		{"", "", false},
		{"vm-\xff", "", false},
	}
	for _, tc := range cases {
		got, ok := ShellQuoteCLI(tc.in)
		if ok != tc.wantOK || got != tc.want {
			t.Errorf("ShellQuoteCLI(%q) = (%q, %v), want (%q, %v)", tc.in, got, ok, tc.want, tc.wantOK)
		}
	}
}

func TestCLIHintCommands_SingleQuoteShellMetacharacters(t *testing.T) {
	const (
		validUUID  = "00000000-0000-4000-8000-000000000001"
		specialID  = "id;$(token)"
		quoteID    = "a'$(token);b"
		nonPrintID = "vm-1\nline-2\r\x1b[31m"
		singleUUID = "'00000000-0000-4000-8000-000000000001'"
		singleSpec = "'id;$(token)'"
		doubleSpec = `"id;$(token)"`
	)

	t.Run("AdoptedVM", func(t *testing.T) {
		recorded := time.Now()
		const (
			newlineID = "vm-1\nline-2"
			escID     = "vm-1\x1b[31m"
		)

		for _, lang := range []string{i18n.RU, i18n.EN} {
			t.Run(lang, func(t *testing.T) {
				i18n.SetLang(lang)
				t.Cleanup(func() { i18n.SetLang(i18n.EN) })

				for _, tc := range []struct {
					name    string
					id      string
					safe    bool
					wantCmd string
					badCmd  string
				}{
					{"uuid", validUUID, true, "evo vm delete " + singleUUID, ""},
					{"metachar", specialID, true, "evo vm delete " + singleSpec, "evo vm delete " + doubleSpec},
					{"apostrophe", quoteID, false, "", ""},
					{"newline", newlineID, false, "", ""},
					{"esc", escID, false, "", ""},
					{"non_printable", nonPrintID, false, "", ""},
				} {
					t.Run(tc.name, func(t *testing.T) {
						rec := state.DeploymentRecord{ID: tc.id, VMID: tc.id, CreatedAt: recorded}
						vm := &provision.VM{ID: tc.id, CreatedAt: recorded.Add(-24 * time.Hour)}
						var ce *clerrors.CLIError
						if err := AdoptedVM(rec, vm); !stderrors.As(err, &ce) {
							t.Fatalf("AdoptedVM = %v, want CLIError", err)
						}
						if ce.Code != clerrors.CodeUsage {
							t.Errorf("code = %q, want USAGE", ce.Code)
						}
						if !strings.Contains(ce.Message, strconv.Quote(tc.id)) {
							t.Errorf("prose message should keep strconv.Quote: %q", ce.Message)
						}
						for _, raw := range []string{"\n", "\r", "\x1b"} {
							if strings.Contains(ce.Message, raw) {
								t.Errorf("message contains raw %q: %q", raw, ce.Message)
							}
							if strings.Contains(ce.Hint, raw) {
								t.Errorf("hint contains raw %q: %q", raw, ce.Hint)
							}
						}
						if lang == i18n.RU {
							for _, want := range []string{
								"Спросите человека, чья это ВМ",
								"если его и больше не нужна",
								"если нет — не трогайте её",
							} {
								if !strings.Contains(ce.Hint, want) {
									t.Errorf("RU hint missing %q: %q", want, ce.Hint)
								}
							}
							for _, imperative := range []string{"найдите", "удалите"} {
								if strings.Contains(strings.ToLower(ce.Hint), imperative) {
									t.Errorf("RU hint must not use unconditional imperative %q: %q", imperative, ce.Hint)
								}
							}
							if tc.safe {
								if !strings.Contains(ce.Hint, tc.wantCmd) {
									t.Errorf("RU hint = %q, want %q", ce.Hint, tc.wantCmd)
								}
								if tc.badCmd != "" && strings.Contains(ce.Hint, tc.badCmd) {
									t.Errorf("RU hint must not contain %q: %q", tc.badCmd, ce.Hint)
								}
							} else {
								if strings.Contains(ce.Hint, "evo vm delete") {
									t.Errorf("%s ID must not emit broken delete command: %q", tc.name, ce.Hint)
								}
								for _, want := range []string{strconv.Quote(tc.id), "evo vm list", "консоли Cloud.ru", "он сам находит", "и удаляет"} {
									if !strings.Contains(ce.Hint, want) {
										t.Errorf("RU unsafe hint missing %q: %q", want, ce.Hint)
									}
								}
							}
						} else {
							for _, want := range []string{
								"Ask the person whose VM it is",
								"if it is theirs and no longer needed",
								"they delete it by its id",
								"vm_delete " + strconv.Quote(tc.id),
								"if it is not, leave it",
							} {
								if !strings.Contains(ce.Hint, want) {
									t.Errorf("EN hint missing %q: %q", want, ce.Hint)
								}
							}
							if strings.Contains(ce.Hint, "evo vm delete") {
								t.Errorf("EN hint must not emit shell delete command: %q", ce.Hint)
							}
						}
					})
				}
			})
		}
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

			// Unsafe IDs (single quote or non-printable) fall back to diagnostic quote + evo vm list.
			for _, badID := range []string{quoteID, nonPrintID} {
				eng, _, _ := stoppedEngine(t, vmIn("stopped"))
				rec := &state.DeploymentRecord{VMID: badID}
				_, err := eng.vmStopped(context.Background(), rec, clerrors.CodeSSHTimeout)
				var ce *clerrors.CLIError
				if !stderrors.As(err, &ce) {
					t.Fatalf("%s unsafe(%q) vmStopped = %v, want CLIError", lang, badID, err)
				}
				if strings.Contains(ce.Hint, "evo vm start") || !strings.Contains(ce.Hint, strconv.Quote(badID)) || !strings.Contains(ce.Hint, "evo vm list") {
					t.Errorf("%s unsafe(%q) vmStopped hint = %q", lang, badID, ce.Hint)
				}
				base := clerrors.New(clerrors.CodeSSHTimeout, "ssh failed", "")
				terr := inTransit(base, rec, "starting")
				ce = nil
				if !stderrors.As(terr, &ce) {
					t.Fatalf("%s unsafe(%q) inTransit = %v, want CLIError", lang, badID, terr)
				}
				if strings.Contains(ce.Hint, "evo vm get") || !strings.Contains(ce.Hint, strconv.Quote(badID)) || !strings.Contains(ce.Hint, "evo vm list") {
					t.Errorf("%s unsafe(%q) inTransit hint = %q", lang, badID, ce.Hint)
				}
			}
		}
	})

	t.Run("awaitCreated_timeout", func(t *testing.T) {
		for _, lang := range []string{i18n.EN, i18n.RU} {
			i18n.SetLang(lang)
			t.Cleanup(func() { i18n.SetLang(i18n.EN) })

			for _, id := range []string{validUUID, specialID, quoteID, nonPrintID} {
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
				if isUUID(id) {
					q, _ := ShellQuoteCLI(id)
					if !strings.Contains(ce.Hint, "evo vm get "+q) {
						t.Errorf("%s awaitCreated hint = %q, want evo vm get %s", lang, ce.Hint, q)
					}
					if !strings.Contains(ce.Hint, "evo vm delete "+q) {
						t.Errorf("%s awaitCreated hint = %q, want evo vm delete %s", lang, ce.Hint, q)
					}
					if strings.Contains(ce.Hint, "evo vm get "+strconv.Quote(id)) {
						t.Errorf("%s awaitCreated hint must not double-quote: %q", lang, ce.Hint)
					}
				} else {
					if strings.Contains(ce.Hint, "evo vm get") || strings.Contains(ce.Hint, "evo vm delete") || !strings.Contains(ce.Hint, strconv.Quote(id)) || !strings.Contains(ce.Hint, "evo vm list") {
						t.Errorf("%s non-UUID(%q) awaitCreated hint = %q", lang, id, ce.Hint)
					}
				}
			}
		}
	})
}

func TestDestroyPreview_LocalEscapesFIPIDAndKeptFor(t *testing.T) {
	const (
		vmID    = "00000000-0000-4000-8000-0000000000d1"
		sgID    = "00000000-0000-4000-8000-0000000000s1"
		fipID   = "fip-1\nfake-fip\r\x1b[31m\u202e"
		otherID = "dep-other\nfake-dep\r\x1b[32m\u202e"
		fipIP   = "203.0.113.77"
	)
	for _, lang := range []string{i18n.EN, i18n.RU} {
		t.Run(lang, func(t *testing.T) {
			i18n.SetLang(lang)
			t.Cleanup(func() { i18n.SetLang(i18n.EN) })

			sf := &state.File{Version: 1}
			rec := state.DeploymentRecord{
				ID:              vmID,
				VMID:            vmID,
				VMName:          "web",
				VMIP:            fipIP,
				FloatingIPID:    fipID,
				ProjectID:       "00000000-0000-4000-8000-0000000000p1",
				Status:          "running",
				SecurityGroupID: sgID,
				OpenedRules: []state.SGRule{
					{ID: "rule-443", SecurityGroupID: sgID, Port: "443/tcp"},
				},
			}
			sf.UpsertDeployment(rec)
			sf.UpsertDeployment(state.DeploymentRecord{
				ID:                 otherID,
				VMID:               "00000000-0000-4000-8000-0000000000d2",
				ProjectID:          rec.ProjectID,
				Status:             "running",
				SecurityGroupID:    sgID,
				SecurityGroupPorts: []string{"443/tcp"},
			})

			pv := destroyPreviewWithRetained(&rec, sf, nil, nil, nil, nil, rec.ProjectID, originRecord, time.Now(), nil, DestroyFIPPreviewDecision{Action: DestroyFIPRelease, ID: rec.FloatingIPID, Address: rec.VMIP}, RetainedFloatingIPCheck{}, PriorRetainedFIP{})
			all := strings.Join(append([]string{pv.Summary}, pv.Lines...), "\n")
			for _, raw := range []string{"\r", "\x1b", "\u202e"} {
				if strings.Contains(all, raw) {
					t.Errorf("%s preview text contains raw %q:\n%s", lang, raw, all)
				}
			}
			for _, line := range pv.Lines {
				if strings.Contains(line, "\n") {
					t.Errorf("%s preview line split by newline: %q", lang, line)
				}
			}
			if !strings.Contains(all, strconv.Quote(fipID)) {
				t.Errorf("%s preview missing quoted FIP ID %s:\n%s", lang, strconv.Quote(fipID), all)
			}
			if !strings.Contains(all, strconv.Quote(otherID)) {
				t.Errorf("%s preview missing quoted KeptFor ID %s:\n%s", lang, strconv.Quote(otherID), all)
			}
		})
	}
}

func TestDeploy_409BootFIPUnreleased_FallbackUsesVpcFips(t *testing.T) {
	const (
		validUUID  = "00000000-0000-4000-8000-0000000000f1"
		quoteID    = "fip'1;seg"
		nonPrintID = "fip-1\nfake\r\x1b[31m"
	)
	for _, lang := range []string{i18n.EN, i18n.RU} {
		t.Run(lang, func(t *testing.T) {
			i18n.SetLang(lang)
			t.Cleanup(func() { i18n.SetLang(i18n.EN) })

			for _, fipID := range []string{validUUID, quoteID, nonPrintID} {
				cloud := &mockCloudAPI{
					createFloatingIPFn: func(_ context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
						return &provision.FloatingIP{ID: fipID, IPAddress: "203.0.113.88", Name: req.Name, State: "available"}, nil
					},
					createVMFn: func(context.Context, provision.CreateVMRequest) (*provision.VM, error) {
						return nil, clerrors.Wrap(clerrors.CodeAPIError, "API returned status 409", "",
							&provision.StatusError{Status: 409, Body: `{"code":"vm_with_this_data_already_exists"}`})
					},
					deleteFloatingIPFn: func(context.Context, string, string) error {
						return clerrors.New(clerrors.CodeAPIError, "API returned status 500", "")
					},
				}
				eng, dir := newTestEngine(t, cloud, newMockDeployer())
				err := eng.Deploy(context.Background(), newDeployOpts(t, dir))
				var ce *clerrors.CLIError
				if !stderrors.As(err, &ce) || ce.Code != clerrors.CodeConfigInvalid {
					t.Fatalf("%s fipID=%q: Deploy = %v, want CONFIG_INVALID", lang, fipID, err)
				}
				for _, raw := range []string{"\n", "\r", "\x1b"} {
					if strings.Contains(ce.Message, raw) {
						t.Errorf("%s fipID=%q: message contains raw %q: %q", lang, fipID, raw, ce.Message)
					}
				}
				if strings.Contains(ce.Message, "evo vpc fip-list") {
					t.Errorf("%s fipID=%q: message must not name unregistered command evo vpc fip-list: %q", lang, fipID, ce.Message)
				}
				if !strings.Contains(ce.Message, strconv.Quote(fipID)) {
					t.Errorf("%s fipID=%q: message missing diagnostic ID %s: %q", lang, fipID, strconv.Quote(fipID), ce.Message)
				}
				if q, ok := ShellQuoteCLI(fipID); ok {
					if !strings.Contains(ce.Message, "evo vpc fip-release "+q) {
						t.Errorf("%s fipID=%q: message missing evo vpc fip-release %s: %q", lang, fipID, q, ce.Message)
					}
				} else {
					if strings.Contains(ce.Message, "evo vpc fip-release") {
						t.Errorf("%s fipID=%q: unsafe ID must not emit evo vpc fip-release: %q", lang, fipID, ce.Message)
					}
					if !strings.Contains(ce.Message, "evo vpc fips") {
						t.Errorf("%s fipID=%q: unsafe ID must point to evo vpc fips: %q", lang, fipID, ce.Message)
					}
				}
			}
		})
	}
}

func TestDeployVMTimeoutError_NonUUIDNeverEmitsDeleteCommand(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	const validUUID = "00000000-0000-4000-8000-0000000000a9"
	nonUUIDs := []struct {
		name string
		id   string
	}{
		{"vm_name_like", "web-prod-1"},
		{"simple_label", "prod_api_01"},
		{"metachar", "id;$(token)"},
		{"apostrophe", "a'$(token);b"},
		{"newline", "vm-1\nNEXT"},
	}

	for _, lang := range []string{i18n.EN, i18n.RU} {
		for _, mcp := range []bool{false, true} {
			surface := "cli"
			if mcp {
				surface = "mcp"
			}
			t.Run(surface+"/"+lang, func(t *testing.T) {
				i18n.SetLang(lang)
				eng := &Engine{mcp: mcp}

				// Valid UUID emits targeted delete command for the active surface.
				err := eng.deployVMTimeoutError(validUUID, 5*time.Minute)
				var ce *clerrors.CLIError
				if !stderrors.As(err, &ce) || ce.Code != clerrors.CodeVMProvisionFailed {
					t.Fatalf("uuid err = %v, want VM_PROVISION_FAILED", err)
				}
				if mcp {
					if !strings.Contains(ce.Hint, "vm_get (vm_id "+validUUID+")") {
						t.Errorf("MCP uuid hint missing vm_get: %q", ce.Hint)
					}
					if !strings.Contains(ce.Hint, "destroy vm_id "+validUUID) {
						t.Errorf("MCP uuid hint missing destroy vm_id: %q", ce.Hint)
					}
				} else {
					if !strings.Contains(ce.Hint, "evo vm get '"+validUUID+"'") {
						t.Errorf("CLI uuid hint missing evo vm get: %q", ce.Hint)
					}
					if !strings.Contains(ce.Hint, "evo vm delete '"+validUUID+"'") {
						t.Errorf("CLI uuid hint missing evo vm delete: %q", ce.Hint)
					}
				}

				// Non-UUIDs (including printable VM-name-like strings and
				// non-printable strings) must NEVER be interpolated into any
				// executable CLI/MCP command (evo vm get, evo vm delete, vm_get,
				// destroy vm_id); they must show diagnostic quoting and vm list.
				for _, tc := range nonUUIDs {
					t.Run(tc.name, func(t *testing.T) {
						err := eng.deployVMTimeoutError(tc.id, 5*time.Minute)
						var ce *clerrors.CLIError
						if !stderrors.As(err, &ce) || ce.Code != clerrors.CodeVMProvisionFailed {
							t.Fatalf("non-UUID(%q) err = %v, want VM_PROVISION_FAILED", tc.id, err)
						}
						if !strings.Contains(ce.Message, strconv.Quote(tc.id)) {
							t.Errorf("message missing diagnostic quote %s: %q", strconv.Quote(tc.id), ce.Message)
						}
						if !strings.Contains(ce.Hint, strconv.Quote(tc.id)) {
							t.Errorf("hint missing diagnostic quote %s: %q", strconv.Quote(tc.id), ce.Hint)
						}
						for _, deny := range []string{"evo vm get", "evo vm delete", "vm_get", "destroy vm_id"} {
							if strings.Contains(ce.Hint, deny) {
								t.Errorf("non-UUID(%q) hint must not contain %q: %q", tc.id, deny, ce.Hint)
							}
						}
						wantList := "evo vm list"
						if mcp {
							wantList = "vm_list"
						}
						if !strings.Contains(ce.Hint, wantList) {
							t.Errorf("non-UUID(%q) hint missing %q: %q", tc.id, wantList, ce.Hint)
						}
					})
				}
			})
		}
	}
}
