// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
	"unicode"

	"github.com/shatim-ops/evo-cli/internal/deployplan"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

type provisionRecoveryCloud struct {
	*vmCreateCloud
	vmID         string
	pollStatus   string
	pollErr      error
	attachFIP500 bool
	posts        int
}

func (c *provisionRecoveryCloud) CreateVM(_ context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
	c.posts++
	return &provision.VM{ID: c.vmID, Name: req.Name, Status: "creating"}, nil
}

func (c *provisionRecoveryCloud) GetVM(_ context.Context, _ string) (*provision.VM, error) {
	if c.pollErr != nil {
		return nil, c.pollErr
	}
	return &provision.VM{ID: c.vmID, Name: "web-1", Status: c.pollStatus}, nil
}

func (c *provisionRecoveryCloud) GetFloatingIP(context.Context, string) (*provision.FloatingIP, error) {
	return c.fip, nil
}

func (c *provisionRecoveryCloud) GetVMDetail(context.Context, string) (*provision.VMDetail, error) {
	return &provision.VMDetail{ID: c.vmID, Interfaces: []provision.VMInterface{{ID: vcSubnet, Primary: true}}}, nil
}

func (c *provisionRecoveryCloud) AttachFloatingIP(context.Context, string, string, string, string) (*provision.FloatingIP, error) {
	if c.attachFIP500 {
		return nil, clerrors.Wrap(clerrors.CodeAPIError, "compute API 500", "", &provision.StatusError{Status: http.StatusInternalServerError})
	}
	return c.fip, nil
}

// Regression test for EN CLI, RU CLI, CLI --json, and MCP parity in vm create:
//   - EN CLI and CLI --json must emit CLI commands (evo vm get/delete/list,
//     evo vpc fips/fip-attach) and "ask the person", with no MCP tool names.
//   - MCP provision keeps MCP tool names (vm_get, destroy vm_id, fip_attach,
//     list_floating_ips, vm_list).
//   - Progress lines ("Request accepted" / "Запрос принят") quote cloud vm.id so
//     non-UUID IDs containing shell syntax or newlines never appear bare.
func TestProvision_CLIAndMCP_ErrorRecoveryParity(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	const (
		validUUID  = "00000000-0000-4000-8000-00000000b101"
		shellBadID = "abc; rm -rf / #"
		lineBadID  = "evil $(id)\nNEXT"
	)

	installCloud := func(t *testing.T, recovery *provisionRecoveryCloud, pollTimeout time.Duration) {
		t.Helper()
		setupCLI(t)
		cloud := withVMCreateCloud(t)
		cloud.detail[imgID(4)] = &provision.ImageDetail{
			ID:   imgID(4),
			Name: "Ubuntu-24.04",
			MetadataFields: []provision.ImageMetadataField{
				{Name: "public_key", FieldType: "public_key", MandatoryGroup: "authentication"},
			},
		}
		cloud.fip = &provision.FloatingIP{ID: "00000000-0000-4000-8000-00000000b202", IPAddress: "203.0.113.10", State: "available"}
		recovery.vmCreateCloud = cloud
		base := toolEngine
		toolEngine = func(opts map[string]any) (*engine.Engine, error) {
			e, err := base(opts)
			if err == nil {
				e.Cloud = recovery
				timings := parityTimings
				timings.VMPollInterval = time.Millisecond
				timings.VMPollTimeout = pollTimeout
				e.Timings = timings
			}
			return e, err
		}
	}

	assertContainsAll := func(t *testing.T, label, text string, wants []string) {
		t.Helper()
		for _, w := range wants {
			if !strings.Contains(text, w) {
				t.Errorf("%s missing %q:\n%s", label, w, text)
			}
		}
	}
	assertContainsNone := func(t *testing.T, label, text string, denies []string) {
		t.Helper()
		for _, d := range denies {
			if strings.Contains(text, d) {
				t.Errorf("%s must not contain %q:\n%s", label, d, text)
			}
		}
	}

	scenarios := []struct {
		name           string
		vmID           string
		pollStatus     string
		pollErr        error
		attachFIP500   bool
		pollTimeout    time.Duration
		wantCode       int
		wantReason     string
		cliRUWant      []string
		cliENWant      []string
		cliJSONWant    []string
		cliDeny        []string
		mcpWant        []string
		mcpDeny        []string
		checkProgressQ bool
	}{
		{
			name:        "timeout_uuid",
			vmID:        validUUID,
			pollErr:     clerrors.New(clerrors.CodeAPIError, "compute API 500", ""),
			pollTimeout: 15 * time.Millisecond,
			wantCode:    clerrors.ExitGeneral,
			wantReason:  clerrors.CodeVMProvisionFailed,
			cliRUWant:   []string{"оплачивается", "evo vm get " + validUUID, "evo vm delete '" + validUUID + "'", "Спросите человека"},
			cliENWant:   []string{"billed", "evo vm get " + validUUID, "evo vm delete " + validUUID, "ask the person"},
			cliJSONWant: []string{"billed", "evo vm get " + validUUID, "evo vm delete " + validUUID, "ask the person"},
			cliDeny:     []string{"vm_get", "vm_list", "destroy vm_id"},
			mcpWant:     []string{"vm_get", "destroy vm_id " + validUUID, "ask the person"},
			mcpDeny:     []string{"evo vm get", "evo vm delete"},
		},
		{
			name:        "error_creating_uuid",
			vmID:        validUUID,
			pollStatus:  "error_creating",
			pollTimeout: time.Second,
			wantCode:    clerrors.ExitGeneral,
			wantReason:  clerrors.CodeVMProvisionFailed,
			cliRUWant:   []string{"оплачивается", "evo vm get " + validUUID, "evo vm delete " + validUUID, "спросите человека"},
			cliENWant:   []string{"billed", "evo vm get " + validUUID, "evo vm delete " + validUUID, "ask the person"},
			cliJSONWant: []string{"billed", "evo vm get " + validUUID, "evo vm delete " + validUUID, "ask the person"},
			cliDeny:     []string{"vm_get", "vm_list", "destroy vm_id"},
			mcpWant:     []string{`entered state "error_creating" and is billed`, "destroy vm_id " + validUUID, "ask the person"},
			mcpDeny:     []string{"evo vm get", "evo vm delete"},
		},
		{
			name:         "fip_attach_500_uuid",
			vmID:         validUUID,
			pollStatus:   "running",
			attachFIP500: true,
			pollTimeout:  time.Second,
			wantCode:     clerrors.ExitAPI,
			wantReason:   clerrors.CodeAPIError,
			cliRUWant:    []string{"оплачивается", "evo vpc fips", "evo vpc fip-attach", "--vm " + validUUID, "evo vm delete " + validUUID, "спросите человека"},
			cliENWant:    []string{"billed", "evo vpc fips", "evo vpc fip-attach", "--vm " + validUUID, "evo vm delete " + validUUID, "ask the person"},
			cliJSONWant:  []string{"billed", "evo vpc fips", "evo vpc fip-attach", "--vm " + validUUID, "evo vm delete " + validUUID, "ask the person"},
			cliDeny:      []string{"fip_attach", "list_floating_ips", "destroy vm_id"},
			mcpWant:      []string{"billed", "fip_attach", "list_floating_ips", "destroy vm_id=" + validUUID, "ask the person"},
			mcpDeny:      []string{"evo vpc fips", "evo vpc fip-attach", "evo vm delete"},
		},
		{
			name:           "non_uuid_shell_error_creating",
			vmID:           shellBadID,
			pollStatus:     "error_creating",
			pollTimeout:    time.Second,
			wantCode:       clerrors.ExitGeneral,
			wantReason:     clerrors.CodeVMProvisionFailed,
			cliRUWant:      []string{strconv.Quote(shellBadID), "evo vm list", "спросите человека"},
			cliENWant:      []string{strconv.Quote(shellBadID), "evo vm list", "ask the person"},
			cliJSONWant:    []string{strconv.Quote(shellBadID), "evo vm list", "ask the person"},
			cliDeny:        []string{"vm_list", "vm_get", "destroy vm_id", "evo vm get " + shellBadID, "evo vm delete " + shellBadID},
			mcpWant:        []string{strconv.Quote(shellBadID), "vm_list", "ask the person"},
			mcpDeny:        []string{"destroy vm_id " + shellBadID, "evo vm delete " + shellBadID},
			checkProgressQ: true,
		},
		{
			name:           "non_uuid_newline_error_creating",
			vmID:           lineBadID,
			pollStatus:     "error_creating",
			pollTimeout:    time.Second,
			wantCode:       clerrors.ExitGeneral,
			wantReason:     clerrors.CodeVMProvisionFailed,
			cliRUWant:      []string{strconv.Quote(lineBadID), "evo vm list", "спросите человека"},
			cliENWant:      []string{strconv.Quote(lineBadID), "evo vm list", "ask the person"},
			cliJSONWant:    []string{strconv.Quote(lineBadID), "evo vm list", "ask the person"},
			cliDeny:        []string{"vm_list", "vm_get", "destroy vm_id", "evo vm get " + lineBadID, "evo vm delete " + lineBadID},
			mcpWant:        []string{strconv.Quote(lineBadID), "vm_list", "ask the person"},
			mcpDeny:        []string{"destroy vm_id " + lineBadID, "evo vm delete " + lineBadID},
			checkProgressQ: true,
		},
	}

	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			for _, surface := range []string{"cli-ru", "cli-en", "cli-json", "mcp"} {
				t.Run(surface, func(t *testing.T) {
					recovery := &provisionRecoveryCloud{
						vmID:         sc.vmID,
						pollStatus:   sc.pollStatus,
						pollErr:      sc.pollErr,
						attachFIP500: sc.attachFIP500,
					}
					installCloud(t, recovery, sc.pollTimeout)

					switch surface {
					case "cli-ru", "cli-en":
						lang := i18n.RU
						if surface == "cli-en" {
							lang = i18n.EN
						}
						t.Setenv("EVO_LANG", lang)
						i18n.SetLang(lang)
						newProcess()
						args := []string{"vm", "create", "web-1", "--image", "Ubuntu-24.04", "--yes", "--meta", "public_key=" + vmCreateOwnerKey}
						code, _, errOut := runCLI(t, "", args...)
						if code != sc.wantCode {
							t.Fatalf("%s exit=%d want=%d\nstderr:\n%s", surface, code, sc.wantCode, errOut)
						}
						wants := sc.cliRUWant
						if surface == "cli-en" {
							wants = sc.cliENWant
						}
						errMsg, errHint := personText(errOut)
						finalErr := errMsg + "\n" + errHint
						assertContainsAll(t, surface+" final error", finalErr, wants)
						assertContainsNone(t, surface, errOut, sc.cliDeny)
						if sc.checkProgressQ {
							quoted := strconv.Quote(sc.vmID)
							wantStep := "Запрос принят: ВМ web-1, id " + quoted
							if surface == "cli-en" {
								wantStep = "Request accepted: VM web-1, id " + quoted
							}
							if !strings.Contains(errOut, wantStep) {
								t.Errorf("%s progress line did not quote vm.id (%q):\n%s", surface, wantStep, errOut)
							}
							if strings.Contains(strings.ReplaceAll(errOut, quoted, ""), sc.vmID) {
								t.Errorf("%s leaked unquoted vm.id %q:\n%s", surface, sc.vmID, errOut)
							}
						}

					case "cli-json":
						t.Setenv("EVO_LANG", i18n.EN)
						i18n.SetLang(i18n.EN)
						newProcess()
						args := []string{"vm", "create", "web-1", "--image", "Ubuntu-24.04", "--yes", "--meta", "public_key=" + vmCreateOwnerKey, "--json"}
						code, out, errOut := runCLI(t, "", args...)
						if code != sc.wantCode || out != "" {
							t.Fatalf("cli-json exit=%d want=%d stdout=%q stderr=%q", code, sc.wantCode, out, errOut)
						}
						e := lastJSONError(t, errOut)
						if e.Reason != sc.wantReason {
							t.Fatalf("cli-json reason=%q want=%q (%+v)", e.Reason, sc.wantReason, e)
						}
						combined := e.Message + "\n" + e.Hint
						assertContainsAll(t, "cli-json", combined, sc.cliJSONWant)
						assertContainsNone(t, "cli-json", combined, sc.cliDeny)
						if strings.Contains(e.Message, "\n") {
							t.Errorf("cli-json message contains raw newline: %q", e.Message)
						}

					case "mcp":
						i18n.SetLang(i18n.EN)
						servers := parityServers(t)
						reply := toolTextDetails(t, "provision", approvedStdioRaw(t, servers.stdio, "provision", map[string]any{
							"name":           "web-1",
							"image":          "Ubuntu-24.04",
							"confirmed":      true,
							"image_metadata": map[string]any{"public_key": vmCreateOwnerKey},
						}))
						if reply["reason"] != sc.wantReason {
							t.Fatalf("mcp reason=%v want=%q (%v)", reply["reason"], sc.wantReason, reply)
						}
						errMsg, _ := reply["error"].(string)
						hint, _ := reply["hint"].(string)
						combined := errMsg + "\n" + hint
						assertContainsAll(t, "mcp", combined, sc.mcpWant)
						assertContainsNone(t, "mcp", combined, sc.mcpDeny)
						if strings.Contains(errMsg, "\n") {
							t.Errorf("mcp error contains raw newline: %q", errMsg)
						}
					}
					if recovery.posts != 1 {
						t.Errorf("%s VM POST count = %d, want 1", surface, recovery.posts)
					}
				})
			}
		})
	}
}

// CLI `evo vm create` without `--yes` must name the CLI command
// ("evo vm create") in the refusal instead of the MCP tool name ("provision"),
// while keeping preview.action == "provision" in JSON.
func TestProvision_CLIWithoutYes_UsesCLICommandName(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	for _, tc := range []struct {
		lang string
		want string
	}{
		{lang: i18n.RU, want: "evo vm create не выполняется: нужно подтверждение"},
		{lang: i18n.EN, want: "refusing to run evo vm create: confirmation required"},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			t.Setenv("EVO_LANG", tc.lang)
			i18n.SetLang(tc.lang)
			withPreviewCloud(t)
			_, errOut, code := execCLI(t, "vm", "create", "web")
			if code != clerrors.ExitConfirmationRequired {
				t.Fatalf("exit=%d want=%d\nstderr:\n%s", code, clerrors.ExitConfirmationRequired, errOut)
			}
			if !strings.Contains(errOut, tc.want) {
				t.Errorf("%s refusal missing %q:\n%s", tc.lang, tc.want, errOut)
			}
			if strings.Contains(errOut, "provision") {
				t.Errorf("%s refusal leaked MCP tool name 'provision':\n%s", tc.lang, errOut)
			}
		})
	}
}

// Only polling should advance the VM and MCP deadlines. In particular,
// persisting the accepted VM must not use up the call before its first GET.
func runDeployRecovery(t *testing.T, surface string, check func(*testing.T, parityWorld)) {
	t.Helper()
	t.Run(surface, func(t *testing.T) {
		// Deploy calls signal.Notify after VM creation. Start the process-wide
		// signal watcher outside synctest even when running only the MCP case.
		ch := make(chan os.Signal, 1)
		signal.Notify(ch, os.Interrupt)
		signal.Stop(ch)

		synctest.Test(t, func(t *testing.T) {
			w, _ := withJSONWorld(t)
			t.Setenv("CLOUDRU_REGION", "ru.AZ-1")
			writeFile(t, "docker-compose.yml", "services:\n  web:\n    image: nginx\n")

			base := toolEngine
			toolEngine = func(opts map[string]any) (*engine.Engine, error) {
				e, err := base(opts)
				if err != nil {
					return nil, err
				}
				e.SSHDial = func(context.Context, string) error {
					t.Error("unexpected TCP probe before SSH")
					return nil
				}
				e.Deployer = countingParityDeployer{onConnect: func() {
					t.Error("unexpected SSH connection")
				}}
				return e, nil
			}
			t.Cleanup(func() { toolEngine = base })
			check(t, w)
		})
	})
}

// `evo deploy` and MCP `deploy` when the created VM enters `error_creating`
// must:
//  1. Always quote non-UUID vm.id (including shell payloads and newlines) so
//     neither human output nor decoded JSON `message` contains bare IDs or raw
//     newlines.
//  2. Emit a full recovery hint with billing warning, "ask the person" /
//     "спросите человека", and surface-matched commands (CLI: evo vm get/delete,
//     evo destroy, evo vm list; MCP: vm_get, destroy, vm_list).
func TestDeploy_ErrorCreating_CLIAndMCP_HintsAndQuoting(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	const (
		validUUID  = "00000000-0000-4000-8000-00000000d101"
		shellBadID = "abc; rm -rf / #"
		lineBadID  = "evil $(id)\nNEXT"
	)

	idCases := []struct {
		name  string
		vmID  string
		valid bool
	}{
		{"uuid", validUUID, true},
		{"non_uuid_shell", shellBadID, false},
		{"non_uuid_newline", lineBadID, false},
	}

	for _, idc := range idCases {
		t.Run(idc.name, func(t *testing.T) {
			for _, surface := range []string{"cli-ru", "cli-en", "cli-json", "mcp"} {
				runDeployRecovery(t, surface, func(t *testing.T, w parityWorld) {
					world := w.rt.extra
					vmIDJSON, _ := json.Marshal(idc.vmID)
					vmPosts := 0
					w.rt.extra = func(r *http.Request) (*http.Response, error) {
						if r.URL.Host == "compute.api.cloud.ru" {
							switch {
							case r.Method == http.MethodPost && r.URL.Path == "/api/v1.1/vms":
								vmPosts++
								return consentJSON(http.StatusCreated, `[{"id":`+string(vmIDJSON)+`,"availability_zone_id":"`+pvZone+`","state":"creating"}]`), nil
							case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/vms/"):
								return consentJSON(http.StatusOK, `{"id":`+string(vmIDJSON)+`,"name":"evo-app","state":"error_creating","availability_zone":{"id":"`+pvZone+`"}}`), nil
							}
						}
						return world(r)
					}

					var msg, hint, fullOut string
					switch surface {
					case "cli-ru", "cli-en":
						lang := i18n.RU
						if surface == "cli-en" {
							lang = i18n.EN
						}
						t.Setenv("EVO_LANG", lang)
						i18n.SetLang(lang)
						newProcess()
						code, _, stderr := runCLI(t, "", "deploy", "--yes")
						if code != clerrors.ExitGeneral {
							t.Fatalf("%s exit=%d want=%d\nstderr:\n%s", surface, code, clerrors.ExitGeneral, stderr)
						}
						fullOut = stderr
						msg, hint = personText(stderr)

					case "cli-json":
						t.Setenv("EVO_LANG", i18n.EN)
						i18n.SetLang(i18n.EN)
						newProcess()
						code, out, stderr := runCLI(t, "", "deploy", "--yes", "--json")
						if code != clerrors.ExitGeneral || out != "" {
							t.Fatalf("cli-json exit=%d stdout=%q stderr=%q", code, out, stderr)
						}
						env, ok := errorEnvelope(stderr)
						if !ok || env.Reason != clerrors.CodeVMProvisionFailed {
							t.Fatalf("cli-json envelope: ok=%v env=%+v stderr=%s", ok, env, stderr)
						}
						msg, hint = env.Message, env.Hint
						fullOut = msg + "\n" + hint

					case "mcp":
						i18n.SetLang(i18n.EN)
						srv := newParityServer()
						pRaw := stdioRaw(t, srv, "deploy", map[string]any{"confirmed": false})
						pReply, _ := roDecode(t, pRaw)
						tok, _ := parseObject(pReply.text)["preview_token"].(string)
						raw := stdioRaw(t, srv, "deploy", map[string]any{"confirmed": true, "preview_token": tok})
						reply, _ := roDecode(t, raw)
						fields := parseObject(reply.text)
						if !reply.isErr || fields["reason"] != clerrors.CodeVMProvisionFailed {
							t.Fatalf("unexpected MCP deploy reply: %s", raw)
						}
						msg, _ = fields["error"].(string)
						hint, _ = fields["hint"].(string)
						fullOut = msg + "\n" + hint
					}

					if vmPosts != 1 {
						t.Fatalf("VM POST count = %d, want 1", vmPosts)
					}
					if strings.Contains(msg, "\n") {
						t.Errorf("%s message contains raw newline: %q", surface, msg)
					}

					if idc.valid {
						switch surface {
						case "cli-ru":
							for _, want := range []string{"оплачивается", "evo vm get " + validUUID, "evo vm delete " + validUUID, "evo destroy", "спросите человека"} {
								if !strings.Contains(fullOut, want) {
									t.Errorf("cli-ru missing %q:\n%s", want, fullOut)
								}
							}
							for _, deny := range []string{"vm_get", "destroy vm_id"} {
								if strings.Contains(fullOut, deny) {
									t.Errorf("cli-ru leaked MCP name %q:\n%s", deny, fullOut)
								}
							}
						case "cli-en", "cli-json":
							for _, want := range []string{"billed", "evo vm get " + validUUID, "evo vm delete " + validUUID, "evo destroy", "ask the person"} {
								if !strings.Contains(fullOut, want) {
									t.Errorf("%s missing %q:\n%s", surface, want, fullOut)
								}
							}
							for _, deny := range []string{"vm_get", "vm_list", "destroy vm_id"} {
								if strings.Contains(fullOut, deny) {
									t.Errorf("%s leaked MCP name %q:\n%s", surface, deny, fullOut)
								}
							}
						case "mcp":
							for _, want := range []string{"billed", "vm_get", "destroy vm_id " + validUUID, "ask the person"} {
								if !strings.Contains(fullOut, want) {
									t.Errorf("mcp missing %q:\n%s", want, fullOut)
								}
							}
							for _, deny := range []string{"evo vm get", "evo vm delete", "evo destroy"} {
								if strings.Contains(fullOut, deny) {
									t.Errorf("mcp leaked CLI command %q:\n%s", deny, fullOut)
								}
							}
						}
						return
					}

					// Non-UUID vm.id assertions
					quoted := strconv.Quote(idc.vmID)
					if !strings.Contains(msg, quoted) {
						t.Errorf("%s message did not quote non-UUID vm.id %q: %q", surface, quoted, msg)
					}
					if strings.Contains(strings.ReplaceAll(msg, quoted, ""), idc.vmID) {
						t.Errorf("%s message leaked bare non-UUID vm.id %q: %q", surface, idc.vmID, msg)
					}
					if strings.Contains(strings.ReplaceAll(hint, quoted, ""), idc.vmID) {
						t.Errorf("%s hint leaked bare non-UUID vm.id %q: %q", surface, idc.vmID, hint)
					}
					switch surface {
					case "cli-ru":
						for _, want := range []string{"оплачивается", "evo vm list", "evo destroy", "спросите человека"} {
							if !strings.Contains(fullOut, want) {
								t.Errorf("cli-ru non-UUID missing %q:\n%s", want, fullOut)
							}
						}
						for _, deny := range []string{"vm_list", "evo vm get ", "evo vm delete "} {
							if strings.Contains(fullOut, deny) {
								t.Errorf("cli-ru non-UUID must not contain %q:\n%s", deny, fullOut)
							}
						}
					case "cli-en", "cli-json":
						for _, want := range []string{"billed", "evo vm list", "evo destroy", "ask the person"} {
							if !strings.Contains(fullOut, want) {
								t.Errorf("%s non-UUID missing %q:\n%s", surface, want, fullOut)
							}
						}
						for _, deny := range []string{"vm_list", "vm_get", "evo vm get ", "evo vm delete ", "destroy vm_id"} {
							if strings.Contains(fullOut, deny) {
								t.Errorf("%s non-UUID must not contain %q:\n%s", surface, deny, fullOut)
							}
						}
					case "mcp":
						for _, want := range []string{"billed", "vm_list", "ask the person"} {
							if !strings.Contains(fullOut, want) {
								t.Errorf("mcp non-UUID missing %q:\n%s", want, fullOut)
							}
						}
						for _, deny := range []string{"evo vm list", "evo vm get ", "evo vm delete ", "destroy vm_id "} {
							if strings.Contains(fullOut, deny) {
								t.Errorf("mcp non-UUID must not contain %q:\n%s", deny, fullOut)
							}
						}
					}
				})
			}
		})
	}
}

// Regression test: MCP provision on error_creating must explicitly warn about
// VM billing in the final tools/call result content (independent of progress
// notifications), both with a public IP and with no_public_ip: true.
func TestProvision_MCP_ErrorCreating_BillingInFinalResult(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	const validUUID = "00000000-0000-4000-8000-00000000b404"

	for _, noPublicIP := range []bool{false, true} {
		name := "public_ip"
		if noPublicIP {
			name = "no_public_ip"
		}
		t.Run(name, func(t *testing.T) {
			setupCLI(t)
			cloud := withVMCreateCloud(t)
			cloud.detail[imgID(4)] = &provision.ImageDetail{
				ID:   imgID(4),
				Name: "Ubuntu-24.04",
				MetadataFields: []provision.ImageMetadataField{
					{Name: "public_key", FieldType: "public_key", MandatoryGroup: "authentication"},
				},
			}
			cloud.fip = &provision.FloatingIP{ID: "00000000-0000-4000-8000-00000000b405", IPAddress: "203.0.113.10", State: "available"}
			recovery := &provisionRecoveryCloud{
				vmCreateCloud: cloud,
				vmID:          validUUID,
				pollStatus:    "error_creating",
			}
			base := toolEngine
			toolEngine = func(opts map[string]any) (*engine.Engine, error) {
				e, err := base(opts)
				if err == nil {
					e.Cloud = recovery
					timings := parityTimings
					timings.VMPollInterval = time.Millisecond
					timings.VMPollTimeout = time.Second
					e.Timings = timings
				}
				return e, err
			}

			i18n.SetLang(i18n.EN)
			raw := approvedStdioRaw(t, newParityServer(), "provision", map[string]any{
				"name":           "web-1",
				"image":          "Ubuntu-24.04",
				"confirmed":      true,
				"no_public_ip":   noPublicIP,
				"image_metadata": map[string]any{"public_key": vmCreateOwnerKey},
			})
			reply, _ := roDecode(t, raw)
			if !reply.isErr {
				t.Fatalf("expected MCP isError:true, got %s", raw)
			}
			fields := parseObject(reply.text)
			if fields["reason"] != clerrors.CodeVMProvisionFailed {
				t.Fatalf("reason=%v want %q (%s)", fields["reason"], clerrors.CodeVMProvisionFailed, reply.text)
			}
			errMsg, _ := fields["error"].(string)
			for _, want := range []string{
				validUUID,
				`entered state "error_creating" and is billed`,
				"destroy vm_id " + validUUID,
				"ask the person",
			} {
				if !strings.Contains(errMsg, want) {
					t.Errorf("MCP final error missing %q:\n%s", want, errMsg)
				}
			}
			if noPublicIP && strings.Contains(strings.ToLower(errMsg), "floating ip") {
				t.Errorf("no_public_ip=true error should not mention floating IP:\n%s", errMsg)
			}
		})
	}
}

// Regression test: deploy when PUT floating IP returns HTTP 500 (with either a
// known IP or empty ip_address) or when the floating IP has an empty address
// must stop before SSH (never printing Public IP or entering step 4), and must
// return a partial error naming the VM UUID, billing warning, recovery commands,
// and ask-the-person guidance across CLI RU, CLI EN, CLI --json, and MCP.
func TestDeploy_FIPAttach500_CLIAndMCP_StopsBeforeSSH(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	const (
		vmUUID  = "00000000-0000-4000-8000-00000000d201"
		fipUUID = "00000000-0000-4000-8000-00000000d202"
		ifaceID = "00000000-0000-4000-8000-00000000d203"
	)

	cases := []struct {
		name       string
		fipIP      string
		fipState   string
		fipBoundVM bool
		putStatus  int
		wantCode   int
		wantReason string
		wantPuts   int
	}{
		{
			name:       "put500_known_ip",
			fipIP:      "192.0.2.10",
			fipState:   "available",
			putStatus:  http.StatusInternalServerError,
			wantCode:   clerrors.ExitAPI,
			wantReason: clerrors.CodeAPIError,
			wantPuts:   1,
		},
		{
			name:       "put404_known_ip",
			fipIP:      "192.0.2.10",
			fipState:   "available",
			putStatus:  http.StatusNotFound,
			wantCode:   clerrors.ExitAPI,
			wantReason: clerrors.CodeAPIError,
			wantPuts:   1,
		},
		{
			name:       "put500_empty_ip",
			fipIP:      "",
			fipState:   "available",
			putStatus:  http.StatusInternalServerError,
			wantCode:   clerrors.ExitAPI,
			wantReason: clerrors.CodeAPIError,
			wantPuts:   1,
		},
		{
			name:       "empty_ip_without_put_error",
			fipIP:      "",
			fipState:   "in_use",
			fipBoundVM: true,
			putStatus:  0,
			wantCode:   clerrors.ExitAPI,
			wantReason: clerrors.CodeAPIError,
			wantPuts:   0,
		},
		{
			name:       "incomplete_card_no_binding",
			fipIP:      "192.0.2.10",
			fipState:   "in_use",
			putStatus:  0,
			wantCode:   clerrors.ExitAPI,
			wantReason: clerrors.CodeAPIError,
			wantPuts:   0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, surface := range []string{"cli-ru", "cli-en", "cli-json", "mcp"} {
				runDeployRecovery(t, surface, func(t *testing.T, w parityWorld) {
					world := w.rt.extra
					vmPosts, fipPuts := 0, 0
					fipBody := `{"id":"` + fipUUID + `","name":"fip-boot","ip_address":"` + tc.fipIP + `","state":"` + tc.fipState + `"`
					if tc.fipBoundVM {
						fipBody += `,"vm":{"id":"` + vmUUID + `"}`
					}
					fipBody += `}`
					w.rt.extra = func(r *http.Request) (*http.Response, error) {
						if r.URL.Host == "compute.api.cloud.ru" {
							switch {
							case r.Method == http.MethodPost && r.URL.Path == "/api/v1/floating-ips":
								return consentJSON(http.StatusCreated, fipBody), nil
							case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips/"+fipUUID:
								return consentJSON(http.StatusOK, fipBody), nil
							case r.Method == http.MethodPut && r.URL.Path == "/api/v1/floating-ips/"+fipUUID:
								fipPuts++
								if tc.putStatus == http.StatusNotFound {
									return consentJSON(http.StatusNotFound, `{"message":"floating IP not found"}`), nil
								}
								if tc.putStatus >= 400 {
									return consentJSON(tc.putStatus, `{"error":"internal error"}`), nil
								}
								return consentJSON(http.StatusOK, fipBody), nil
							case r.Method == http.MethodPost && r.URL.Path == "/api/v1.1/vms":
								vmPosts++
								return consentJSON(http.StatusCreated, `[{"id":"`+vmUUID+`","availability_zone_id":"`+pvZone+`","state":"creating"}]`), nil
							case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms":
								return consentJSON(http.StatusOK, `{"items":[{"id":"`+vmUUID+`","name":"web-attach","state":"running","availability_zone":{"id":"`+pvZone+`"}}]}`), nil
							case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+vmUUID:
								return consentJSON(http.StatusOK, `{"id":"`+vmUUID+`","name":"evo-app","state":"running","availability_zone":{"id":"`+pvZone+`"},"interfaces":[{"id":"`+ifaceID+`","primary":true,"state":"created"}]}`), nil
							}
						}
						return world(r)
					}

					var combined, progressOut string
					switch surface {
					case "cli-ru", "cli-en":
						lang := i18n.RU
						if surface == "cli-en" {
							lang = i18n.EN
						}
						t.Setenv("EVO_LANG", lang)
						i18n.SetLang(lang)
						newProcess()
						code, out, stderr := runCLI(t, "", "deploy", "--yes")
						if code != tc.wantCode {
							t.Fatalf("%s exit=%d want=%d\nstdout:\n%s\nstderr:\n%s", surface, code, tc.wantCode, out, stderr)
						}
						progressOut = out + "\n" + stderr
						msg, hint := personText(stderr)
						combined = msg + "\n" + hint

					case "cli-json":
						t.Setenv("EVO_LANG", i18n.EN)
						i18n.SetLang(i18n.EN)
						newProcess()
						code, out, stderr := runCLI(t, "", "deploy", "--yes", "--json")
						if code != tc.wantCode || out != "" {
							t.Fatalf("cli-json exit=%d want=%d stdout=%q stderr=%q", code, tc.wantCode, out, stderr)
						}
						env, ok := errorEnvelope(stderr)
						if !ok || env.Reason != tc.wantReason {
							t.Fatalf("cli-json envelope: ok=%v env=%+v stderr=%s", ok, env, stderr)
						}
						if env.Details["status"] != "partial" {
							t.Errorf("cli-json details.status=%v want partial (%+v)", env.Details["status"], env.Details)
						}
						if env.Details["vm_id"] != vmUUID {
							t.Errorf("cli-json details.vm_id=%v want %s (%+v)", env.Details["vm_id"], vmUUID, env.Details)
						}
						if env.Details["floating_ip_id"] != fipUUID {
							t.Errorf("cli-json details.floating_ip_id=%v want %s (%+v)", env.Details["floating_ip_id"], fipUUID, env.Details)
						}
						combined = env.Message + "\n" + env.Hint

					case "mcp":
						i18n.SetLang(i18n.EN)
						srv := newParityServer()
						pRaw := stdioRaw(t, srv, "deploy", map[string]any{"confirmed": false})
						pReply, _ := roDecode(t, pRaw)
						tok, _ := parseObject(pReply.text)["preview_token"].(string)
						raw := stdioRaw(t, srv, "deploy", map[string]any{"confirmed": true, "preview_token": tok})
						reply, _ := roDecode(t, raw)
						fields := parseObject(reply.text)
						if !reply.isErr || fields["reason"] != tc.wantReason {
							t.Fatalf("unexpected MCP deploy reply: %s", raw)
						}
						if fields["status"] != "partial" {
							t.Errorf("mcp status=%v want partial (%s)", fields["status"], reply.text)
						}
						if fields["vm_id"] != vmUUID {
							t.Errorf("mcp vm_id=%v want %s (%s)", fields["vm_id"], vmUUID, reply.text)
						}
						depObj, _ := fields["deployment"].(map[string]any)
						if depObj["floating_ip_id"] != fipUUID {
							t.Errorf("mcp deployment.floating_ip_id=%v want %s (%s)", depObj["floating_ip_id"], fipUUID, reply.text)
						}
						if gotIP, _ := depObj["vm_ip"].(string); gotIP != "" {
							t.Errorf("mcp deployment.vm_ip=%q want empty (%s)", gotIP, reply.text)
						}
						logText, _ := fields["log"].(string)
						progressOut = logText
						msg, _ := fields["error"].(string)
						hint, _ := fields["hint"].(string)
						combined = msg + "\n" + hint
					}

					if vmPosts != 1 {
						t.Fatalf("VM POST count = %d, want 1", vmPosts)
					}
					if fipPuts != tc.wantPuts {
						t.Fatalf("FIP PUT count = %d, want %d", fipPuts, tc.wantPuts)
					}
					for _, badStep := range []string{"Public IP:", "Внешний IP:", "Deploying application", "Развёртывание приложения", "waiting for SSH", "ожидание SSH"} {
						if strings.Contains(progressOut, badStep) {
							t.Errorf("%s must stop before SSH; found %q in output:\n%s", surface, badStep, progressOut)
						}
					}

					switch surface {
					case "cli-ru":
						for _, want := range []string{vmUUID, "оплачивается", "evo vm get " + vmUUID, "evo vpc fips", "evo vpc fip-attach", "--vm " + vmUUID, "evo vm delete " + vmUUID, "evo destroy", "спросите человека"} {
							if !strings.Contains(combined, want) {
								t.Errorf("cli-ru missing %q:\n%s", want, combined)
							}
						}
						for _, deny := range []string{"vm_get", "list_floating_ips", "fip_attach", "destroy vm_id"} {
							if strings.Contains(combined, deny) {
								t.Errorf("cli-ru leaked MCP name %q:\n%s", deny, combined)
							}
						}
					case "cli-en", "cli-json":
						for _, want := range []string{vmUUID, "billed", "evo vm get " + vmUUID, "evo vpc fips", "evo vpc fip-attach", "--vm " + vmUUID, "evo vm delete " + vmUUID, "evo destroy", "ask the person"} {
							if !strings.Contains(combined, want) {
								t.Errorf("%s missing %q:\n%s", surface, want, combined)
							}
						}
						for _, deny := range []string{"vm_get", "vm_list", "list_floating_ips", "fip_attach", "destroy vm_id"} {
							if strings.Contains(combined, deny) {
								t.Errorf("%s leaked MCP name %q:\n%s", surface, deny, combined)
							}
						}
					case "mcp":
						for _, want := range []string{vmUUID, "billed", "vm_get", "list_floating_ips", "fip_attach", "destroy vm_id " + vmUUID, "ask the person"} {
							if !strings.Contains(combined, want) {
								t.Errorf("mcp missing %q:\n%s", want, combined)
							}
						}
						for _, deny := range []string{"evo vm get", "evo vpc fips", "evo vpc fip-attach", "evo vm delete", "evo destroy"} {
							if strings.Contains(combined, deny) {
								t.Errorf("mcp leaked CLI command %q:\n%s", deny, combined)
							}
						}
					}
				})
			}
		})
	}
}

func saveTestDeployPlan(t *testing.T, dir, planID string, expiresAt time.Time) *deployplan.Plan {
	t.Helper()
	pub := strings.TrimSpace(vmCreateOwnerKey)
	plan := &deployplan.Plan{
		PlanID:             planID,
		CreatedAt:          time.Now().Add(-time.Minute),
		ExpiresAt:          expiresAt,
		Product:            "vm",
		Mode:               "auto",
		ProjectID:          pvProject,
		VM:                 deployplan.VMSpec{Name: "web-recovery", Flavor: deployplan.FlavorSpec{ID: "00000000-0000-0000-0000-0000000000f0", Name: "free-tier1", VCPUs: 1, RAMGB: 1, FreeTier: true}, Image: deployplan.RefSpec{ID: "00000000-0000-0000-0000-0000000000c3", Name: "Ubuntu 22.04"}, Zone: deployplan.RefSpec{ID: pvZone, Name: "ru.AZ-1"}, Disk: deployplan.DiskSpec{SizeGB: 20, Type: "SSD"}},
		Network:            deployplan.NetworkSpec{SubnetID: "00000000-0000-0000-0000-0000000000c2", SecurityGroupID: "00000000-0000-0000-0000-0000000000c1", FloatingIP: true},
		SSH:                deployplan.SSHSpec{Login: "user1", KeyName: "user-key"},
		PublicKey:          pub,
		CallerSSHKey:       true,
		MetaSchemaVerified: true,
		SSHKeyFields:       []string{"public_key"},
		SSHKeyFingerprint:  deployplan.KeyFingerprint(pub),
		MetaStatic:         map[string]string{"public_key": pub},
	}
	if err := deployplan.Save(dir, plan); err != nil {
		t.Fatal(err)
	}
	return plan
}

// End-to-end CLI (RU/EN/JSON) and MCP test verifying that deploy apply rejects
// incomplete or contradictory floating IP cards before opening SSH (TCP 22):
// missing state, in_use without VM/interface binding, foreign/conflicting owner,
// and interface FIP ID diverging from card ID all stop with API_ERROR (CLI exit
// 5 / MCP isError=true), status=partial, saved floating_ip_id, and 0 DialSSH calls.
func TestDeployApply_UnconfirmedFIP_CLIExit5AndMCPPartialZeroSSH(t *testing.T) {
	prevLang := i18n.Lang()
	prevWait := deployplan.SSHPortWait
	prevDial := deployplan.DialSSH
	deployplan.SSHPortWait = time.Millisecond
	t.Cleanup(func() {
		i18n.SetLang(prevLang)
		deployplan.SSHPortWait = prevWait
		deployplan.DialSSH = prevDial
	})

	const (
		planID     = "plan-0123456789cd"
		vmUUID     = "00000000-0000-4000-8000-00000000da01"
		otherVM    = "00000000-0000-4000-8000-00000000da99"
		fipUUID    = "00000000-0000-4000-8000-00000000da02"
		otherFIP   = "00000000-0000-4000-8000-00000000da98"
		ifaceID    = "00000000-0000-4000-8000-00000000da03"
		otherIface = "00000000-0000-4000-8000-00000000da97"
	)

	cases := []struct {
		name        string
		fipCard     string
		ifaceJSON   string
		wantFIPID   string
		extraFIPReq string
	}{
		{
			name:      "missing_state",
			ifaceJSON: `{"id":"` + ifaceID + `","primary":true,"state":"created","floating_ip":{"id":"` + fipUUID + `","ip_address":"203.0.113.71"}}`,
			fipCard:   `{"id":"` + fipUUID + `","ip_address":"203.0.113.71","interface":{"id":"` + ifaceID + `"}}`,
			wantFIPID: fipUUID,
		},
		{
			name:      "in_use_without_binding",
			ifaceJSON: `{"id":"` + ifaceID + `","primary":true,"state":"created","floating_ip":{"id":"` + fipUUID + `","ip_address":"203.0.113.72","state":"in_use"}}`,
			fipCard:   `{"id":"` + fipUUID + `","ip_address":"203.0.113.72","state":"in_use"}`,
			wantFIPID: fipUUID,
		},
		{
			name:      "foreign_vm_and_interface",
			ifaceJSON: `{"id":"` + ifaceID + `","primary":true,"state":"created","floating_ip":{"id":"` + fipUUID + `","ip_address":"203.0.113.73","state":"in_use"}}`,
			fipCard:   `{"id":"` + fipUUID + `","ip_address":"203.0.113.73","state":"in_use","vm":{"id":"` + vmUUID + `"},"interface":{"id":"` + otherIface + `","vm_id":"` + otherVM + `"}}`,
			wantFIPID: fipUUID,
		},
		{
			name:      "interface_fip_id_mismatch",
			ifaceJSON: `{"id":"` + ifaceID + `","primary":true,"state":"created","floating_ip":{"id":"` + fipUUID + `","ip_address":"203.0.113.74","state":"in_use"}}`,
			fipCard:   `{"id":"` + otherFIP + `","ip_address":"203.0.113.74","state":"in_use","vm":{"id":"` + vmUUID + `"}}`,
			wantFIPID: fipUUID,
		},
		{
			name:        "interface_floating_ip_id_conflicts_with_nested_floating_ip",
			ifaceJSON:   `{"id":"` + ifaceID + `","primary":true,"state":"created","floating_ip_id":"` + fipUUID + `","floating_ip":{"id":"` + otherFIP + `","ip_address":"127.0.0.1","state":"in_use"}}`,
			fipCard:     `{"id":"` + otherFIP + `","ip_address":"127.0.0.1","state":"in_use","vm":{"id":"` + vmUUID + `"},"interface":{"id":"` + ifaceID + `"}}`,
			extraFIPReq: otherFIP,
			wantFIPID:   "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, surface := range []string{"cli-ru", "cli-en", "cli-json", "mcp"} {
				t.Run(surface, func(t *testing.T) {
					sshCalls := 0
					deployplan.DialSSH = func(context.Context, string, time.Duration) error {
						sshCalls++
						return nil
					}
					w, _ := withJSONWorld(t)
					dir := w.dir
					saveTestDeployPlan(t, dir, planID, time.Now().Add(time.Hour))
					world := w.rt.extra
					w.rt.extra = func(r *http.Request) (*http.Response, error) {
						if r.URL.Host == "compute.api.cloud.ru" {
							switch {
							case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms":
								return consentJSON(http.StatusOK, `{"items":[]}`), nil
							case r.Method == http.MethodPost && r.URL.Path == "/api/v1.1/vms":
								return consentJSON(http.StatusCreated, `[{"id":"`+vmUUID+`","name":"web-recovery","availability_zone_id":"`+pvZone+`","state":"running"}]`), nil
							case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms":
								return consentJSON(http.StatusOK, `{"items":[{"id":"`+vmUUID+`","name":"web-attach","state":"running","availability_zone":{"id":"`+pvZone+`"}}]}`), nil
							case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+vmUUID:
								return consentJSON(http.StatusOK, `{"id":"`+vmUUID+`","name":"web-recovery","state":"running","availability_zone":{"id":"`+pvZone+`"},"interfaces":[`+tc.ifaceJSON+`]}`), nil
							case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips/"+fipUUID:
								return consentJSON(http.StatusOK, tc.fipCard), nil
							case tc.extraFIPReq != "" && r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips/"+tc.extraFIPReq:
								return consentJSON(http.StatusOK, tc.fipCard), nil
							}
						}
						return world(r)
					}

					switch surface {
					case "cli-ru", "cli-en":
						lang := i18n.RU
						if surface == "cli-en" {
							lang = i18n.EN
						}
						t.Setenv("EVO_LANG", lang)
						i18n.SetLang(lang)
						newProcess()
						code, _, stderr := runCLI(t, "", "deploy", "apply", planID, "--yes")
						if code != clerrors.ExitAPI {
							t.Fatalf("%s exit=%d want=%d\nstderr:\n%s", surface, code, clerrors.ExitAPI, stderr)
						}
					case "cli-json":
						t.Setenv("EVO_LANG", i18n.EN)
						i18n.SetLang(i18n.EN)
						newProcess()
						code, out, stderr := runCLI(t, "", "deploy", "apply", planID, "--yes", "--json")
						if code != clerrors.ExitAPI || out != "" {
							t.Fatalf("cli-json exit=%d want=%d stdout=%q stderr=%q", code, clerrors.ExitAPI, out, stderr)
						}
						env, ok := errorEnvelope(stderr)
						gotFIPID, hasFIPID := env.Details["floating_ip_id"]
						if !ok || env.Reason != clerrors.CodeAPIError || env.Details["status"] != "partial" {
							t.Fatalf("cli-json error=%+v (ok=%v), want API_ERROR status=partial", env, ok)
						}
						if tc.wantFIPID == "" {
							if hasFIPID {
								t.Fatalf("cli-json error=%+v: floating_ip_id=%v must be omitted when no expected/verified FIP ID exists", env, gotFIPID)
							}
						} else if gotFIPID != tc.wantFIPID {
							t.Fatalf("cli-json error=%+v, want floating_ip_id=%s", env, tc.wantFIPID)
						}
					case "mcp":
						i18n.SetLang(i18n.EN)
						raw := stdioRaw(t, newParityServer(), "deploy_apply", map[string]any{"plan_id": planID, "confirmed": true})
						reply, _ := roDecode(t, raw)
						fields := parseObject(reply.text)
						gotFIPID, hasFIPID := fields["floating_ip_id"]
						if !reply.isErr || fields["reason"] != clerrors.CodeAPIError || fields["status"] != "partial" {
							t.Fatalf("mcp reply isErr=%v fields=%v, want isError=true API_ERROR status=partial", reply.isErr, fields)
						}
						if tc.wantFIPID == "" {
							if hasFIPID {
								t.Fatalf("mcp reply fields=%v: floating_ip_id=%v must be omitted when no expected/verified FIP ID exists", fields, gotFIPID)
							}
						} else if gotFIPID != tc.wantFIPID {
							t.Fatalf("mcp reply fields=%v, want floating_ip_id=%s", fields, tc.wantFIPID)
						}
					}

					if sshCalls != 0 {
						t.Fatalf("%s: DialSSH called %d times, want 0", surface, sshCalls)
					}
					if deployplan.Gone(dir, planID) {
						t.Errorf("%s: plan %s was deleted after partial FIP error", surface, planID)
					}
					sf, err := state.Read(state.DefaultPath(dir))
					if err != nil {
						t.Fatal(err)
					}
					if rec := sf.FindDeployment(vmUUID); rec == nil || rec.FloatingIPID != tc.wantFIPID || rec.VMIP != "" {
						t.Fatalf("%s: state record = %+v, want FloatingIPID=%s and empty VMIP", surface, rec, tc.wantFIPID)
					}
				})
			}
		})
	}
}

// End-to-end CLI (RU/EN/JSON) and MCP test for MK8s HTTP 400 diagnostics on
// k8s_list and k8s_get: Bearer tokens, password=/secret=/token=/api_key= pairs,
// and raw control characters (ESC, BEL, CR, LF) must be masked/stripped before
// formatting decoded CLI, JSON, and MCP error strings.
func TestK8sErrors_CLIAndMCP_SanitizeSecretsAndControlChars(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	const (
		clusterID  = "00000000-0000-4000-8000-00000000eb01"
		bearerLeak = "k8s-bearer-leak-112233"
		passLeak   = "k8s-password-leak-445566"
		secretLeak = "k8s-secret-leak-778899"
		tokenLeak  = "k8s-rawval-leak-223344"
		apiKeyLeak = "k8s-apikey-leak-556677"
	)

	payloads := []struct {
		name      string
		body      string
		leaks     []string
		wantExact []string
	}{
		{
			name:      "bearer_password_secret_apikey",
			body:      `{"message":"invalid cluster \u001b[31mred\u001b[0m \u0007\r\nBearer ` + bearerLeak + ` password=` + passLeak + ` secret=` + secretLeak + ` api_key=` + apiKeyLeak + `"}`,
			leaks:     []string{bearerLeak, passLeak, secretLeak, apiKeyLeak},
			wantExact: []string{"Bearer [REDACTED]", "password=[REDACTED]", "secret=[REDACTED]", "api_key=[REDACTED]"},
		},
		{
			name:      "token_assignment",
			body:      `{"message":"invalid cluster \u001b[31mred\u001b[0m \u0007\r\ntoken=` + tokenLeak + `"}`,
			leaks:     []string{tokenLeak},
			wantExact: []string{"token=[REDACTED]"},
		},
	}

	assertNoControlOrSecret := func(t *testing.T, label, s string, leaks, wantExact []string) {
		t.Helper()
		for _, leak := range leaks {
			if strings.Contains(s, leak) {
				t.Errorf("%s leaked secret %q in %q", label, leak, s)
			}
		}
		for _, r := range s {
			if unicode.IsControl(r) {
				t.Errorf("%s retained raw control rune %U in %q", label, r, s)
				break
			}
		}
		for _, want := range wantExact {
			if !strings.Contains(s, want) {
				t.Errorf("%s missing masked value %q in %q", label, want, s)
			}
		}
	}

	for _, op := range []struct {
		name    string
		cliArgs []string
		mcpTool string
		mcpArgs map[string]any
		path    string
	}{
		{name: "k8s_list", cliArgs: []string{"k8s", "list"}, mcpTool: "k8s_list", mcpArgs: map[string]any{}, path: "/v3/clusters"},
		{name: "k8s_get", cliArgs: []string{"k8s", "get", clusterID}, mcpTool: "k8s_get", mcpArgs: map[string]any{"cluster_id": clusterID}, path: "/v3/clusters/" + clusterID},
	} {
		t.Run(op.name, func(t *testing.T) {
			for _, tc := range payloads {
				t.Run(tc.name, func(t *testing.T) {
					for _, surface := range []string{"cli-ru", "cli-en", "cli-json", "mcp"} {
						t.Run(surface, func(t *testing.T) {
							w, _ := withJSONWorld(t)
							world := w.rt.extra
							w.rt.extra = func(r *http.Request) (*http.Response, error) {
								if r.URL.Host == "mk8s.api.cloud.ru" && r.URL.Path == op.path {
									return consentJSON(http.StatusBadRequest, tc.body), nil
								}
								return world(r)
							}

							switch surface {
							case "cli-ru", "cli-en":
								lang := i18n.RU
								if surface == "cli-en" {
									lang = i18n.EN
								}
								t.Setenv("EVO_LANG", lang)
								i18n.SetLang(lang)
								newProcess()
								code, _, stderr := runCLI(t, "", op.cliArgs...)
								if code != clerrors.ExitAPI {
									t.Fatalf("%s exit=%d want=%d stderr=%q", surface, code, clerrors.ExitAPI, stderr)
								}
								msg, _ := personText(stderr)
								assertNoControlOrSecret(t, surface, msg, tc.leaks, tc.wantExact)

							case "cli-json":
								t.Setenv("EVO_LANG", i18n.EN)
								i18n.SetLang(i18n.EN)
								newProcess()
								args := append(append([]string(nil), op.cliArgs...), "--json")
								code, out, stderr := runCLI(t, "", args...)
								if code != clerrors.ExitAPI || out != "" {
									t.Fatalf("cli-json exit=%d want=%d stdout=%q stderr=%q", code, clerrors.ExitAPI, out, stderr)
								}
								e := lastJSONError(t, stderr)
								assertNoControlOrSecret(t, "cli-json.message", e.Message, tc.leaks, tc.wantExact)
								for _, r := range e.Hint {
									if unicode.IsControl(r) {
										t.Errorf("cli-json.hint retained control rune %U in %q", r, e.Hint)
										break
									}
								}

							case "mcp":
								i18n.SetLang(i18n.EN)
								raw := stdioRaw(t, newParityServer(), op.mcpTool, op.mcpArgs)
								reply, _ := roDecode(t, raw)
								if !reply.isErr {
									t.Fatalf("expected MCP error, got %s", raw)
								}
								fields := parseObject(reply.text)
								errText, _ := fields["error"].(string)
								assertNoControlOrSecret(t, "mcp.error", errText, tc.leaks, tc.wantExact)
							}
						})
					}
				})
			}
		})
	}
}

// Native CLI (RU/EN/JSON) must emit CLI commands (evo deploy plan, evo deploy
// apply <plan-id>, evo vpc fips) instead of MCP tool names (deploy_plan,
// deploy_apply, list_floating_ips) for missing/expired plans and FIP
// re-confirmation prompts, while MCP responses keep MCP tool names.
func TestDeployApply_CLIAndMCP_MissingPlanAndFIPReconfirmationSurfaceNames(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	const (
		missingPlan = "plan-deadbeef0001"
		expiredPlan = "plan-deadbeef0002"
		activePlan  = "plan-deadbeef0003"
	)

	t.Run("missing_and_expired_plan", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			planID string
			seed   bool
		}{
			{name: "missing", planID: missingPlan, seed: false},
			{name: "expired", planID: expiredPlan, seed: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				for _, surface := range []string{"cli-ru", "cli-en", "cli-json", "mcp"} {
					t.Run(surface, func(t *testing.T) {
						w, _ := withJSONWorld(t)
						if tc.seed {
							saveTestDeployPlan(t, w.dir, tc.planID, time.Now().Add(-time.Minute))
						}
						switch surface {
						case "cli-ru", "cli-en":
							lang := i18n.RU
							if surface == "cli-en" {
								lang = i18n.EN
							}
							t.Setenv("EVO_LANG", lang)
							i18n.SetLang(lang)
							newProcess()
							code, _, stderr := runCLI(t, "", "deploy", "apply", tc.planID, "--yes")
							if code == 0 {
								t.Fatalf("%s succeeded on %s plan", surface, tc.name)
							}
							if !strings.Contains(stderr, "evo deploy plan") {
								t.Errorf("%s missing 'evo deploy plan':\n%s", surface, stderr)
							}
							if strings.Contains(stderr, "deploy_plan") {
								t.Errorf("%s leaked MCP name 'deploy_plan':\n%s", surface, stderr)
							}
						case "cli-json":
							t.Setenv("EVO_LANG", i18n.EN)
							i18n.SetLang(i18n.EN)
							newProcess()
							code, _, stderr := runCLI(t, "", "deploy", "apply", tc.planID, "--yes", "--json")
							if code == 0 {
								t.Fatalf("cli-json succeeded on %s plan", tc.name)
							}
							e := lastJSONError(t, stderr)
							combined := e.Message + "\n" + e.Hint
							if !strings.Contains(combined, "evo deploy plan") {
								t.Errorf("cli-json missing 'evo deploy plan': %q", combined)
							}
							if strings.Contains(combined, "deploy_plan") {
								t.Errorf("cli-json leaked MCP name 'deploy_plan': %q", combined)
							}
						case "mcp":
							i18n.SetLang(i18n.EN)
							raw := stdioRaw(t, newParityServer(), "deploy_apply", map[string]any{"plan_id": tc.planID, "confirmed": true})
							reply, _ := roDecode(t, raw)
							if !reply.isErr || !strings.Contains(reply.text, "deploy_plan") {
								t.Fatalf("mcp missing deploy_plan in %s", reply.text)
							}
						}
					})
				}
			})
		}
	})

	t.Run("fip_reconfirmation_surface_names", func(t *testing.T) {
		for _, surface := range []string{"cli-ru", "cli-en", "cli-json", "mcp"} {
			t.Run(surface, func(t *testing.T) {
				w, _ := withJSONWorld(t)
				dir := w.dir
				saveTestDeployPlan(t, dir, activePlan, time.Now().Add(time.Hour))
				sf := &state.File{
					Version: 1,
					LostFloatingIPs: []state.LostFloatingIP{{
						Name:        "web-recovery-fip",
						Attempt:     "evo-fip-attempt-1",
						ProjectID:   pvProject,
						VMName:      "web-recovery",
						RequestedAt: time.Now().Add(-2 * time.Minute),
					}},
				}
				if err := state.Write(state.DefaultPath(dir), sf); err != nil {
					t.Fatal(err)
				}
				world := w.rt.extra
				w.rt.extra = func(r *http.Request) (*http.Response, error) {
					if r.URL.Host == "compute.api.cloud.ru" && r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips" {
						return consentJSON(http.StatusOK, `{"items":[]}`), nil
					}
					return world(r)
				}

				switch surface {
				case "cli-ru", "cli-en":
					lang := i18n.RU
					if surface == "cli-en" {
						lang = i18n.EN
					}
					t.Setenv("EVO_LANG", lang)
					i18n.SetLang(lang)
					newProcess()
					code, stdout, stderr := runCLI(t, "", "deploy", "apply", activePlan, "--dry-run")
					if code != 0 {
						t.Fatalf("%s --dry-run exit=%d stdout=%q stderr=%q", surface, code, stdout, stderr)
					}
					combined := stdout + "\n" + stderr
					for _, want := range []string{"evo deploy apply " + activePlan, "evo vpc fips", "evo deploy plan"} {
						if !strings.Contains(combined, want) {
							t.Errorf("%s missing %q:\n%s", surface, want, combined)
						}
					}
					for _, deny := range []string{"deploy_apply", "list_floating_ips", "deploy_plan"} {
						if strings.Contains(combined, deny) {
							t.Errorf("%s leaked MCP name %q:\n%s", surface, deny, combined)
						}
					}

				case "cli-json":
					t.Setenv("EVO_LANG", i18n.EN)
					i18n.SetLang(i18n.EN)
					newProcess()
					code, stdout, stderr := runCLI(t, "", "deploy", "apply", activePlan, "--dry-run", "--json")
					if code != 0 {
						t.Fatalf("cli-json --dry-run exit=%d stdout=%q stderr=%q", code, stdout, stderr)
					}
					var env struct {
						Preview struct {
							Details map[string]any `json:"details"`
						} `json:"preview"`
					}
					if err := json.Unmarshal([]byte(stdout), &env); err != nil {
						t.Fatalf("cli-json decode stdout %q: %v", stdout, err)
					}
					msg, _ := env.Preview.Details["message"].(string)
					for _, want := range []string{"evo deploy apply " + activePlan, "evo vpc fips", "evo deploy plan"} {
						if !strings.Contains(msg, want) {
							t.Errorf("cli-json message missing %q: %q", want, msg)
						}
					}
					for _, deny := range []string{"deploy_apply", "list_floating_ips", "deploy_plan"} {
						if strings.Contains(msg, deny) {
							t.Errorf("cli-json message leaked MCP name %q: %q", deny, msg)
						}
					}

				case "mcp":
					i18n.SetLang(i18n.EN)
					raw := stdioRaw(t, newParityServer(), "deploy_apply", map[string]any{"plan_id": activePlan})
					reply, _ := roDecode(t, raw)
					fields := parseObject(reply.text)
					msg, _ := fields["message"].(string)
					for _, want := range []string{"deploy_apply", "list_floating_ips", "deploy_plan"} {
						if !strings.Contains(msg, want) {
							t.Errorf("mcp message missing %q: %q", want, msg)
						}
					}
					for _, deny := range []string{"evo deploy apply", "evo vpc fips", "evo deploy plan"} {
						if strings.Contains(msg, deny) {
							t.Errorf("mcp message leaked CLI command %q: %q", deny, msg)
						}
					}
				}
			})
		}
	})
}

// Continuing an already-created VM in deploy apply (with explicit --vm-id /
// vm_id or via local state binding, including after the VM was renamed in the
// cloud and with an unresolved lost floating IP) must render a continuation
// preview naming the existing VM UUID and remaining steps — never "creates VM
// ... (billable)" / "создаст ВМ ... (платно)".
func TestDeployApply_ContinuationPreview_RenamedVM_DoesNotSayCreateVM(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	const (
		planID = "plan-deadbeef0043"
		vmUUID = "00000000-0000-4000-8000-00000000dc43"
	)

	modes := []struct {
		name     string
		passVMID bool
		withLost bool
	}{
		{name: "explicit_vm_id_after_rename", passVMID: true, withLost: false},
		{name: "state_bound_without_vm_id_after_rename", passVMID: false, withLost: false},
		{name: "explicit_vm_id_with_unresolved_lost_fip", passVMID: true, withLost: true},
	}

	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			for _, surface := range []string{"cli-ru", "cli-en", "cli-json", "mcp"} {
				t.Run(surface, func(t *testing.T) {
					w, _ := withJSONWorld(t)
					dir := w.dir
					saveTestDeployPlan(t, dir, planID, time.Now().Add(time.Hour))
					sf := &state.File{
						Version: 1,
						Deployments: []state.DeploymentRecord{{
							ID:        vmUUID,
							VMID:      vmUUID,
							VMName:    "web-recovery",
							ProjectID: pvProject,
							Status:    "provisioned",
							Source:    state.SourceDeployApply,
							PlanID:    planID,
						}},
					}
					if mode.withLost {
						sf.LostFloatingIPs = []state.LostFloatingIP{{
							Name:        "web-recovery-fip",
							Attempt:     "evo-fip-attempt-mismatch",
							ProjectID:   pvProject,
							VMName:      "web-recovery",
							VMID:        vmUUID,
							RequestedAt: time.Now().Add(-2 * time.Minute),
						}}
					}
					if err := state.Write(state.DefaultPath(dir), sf); err != nil {
						t.Fatal(err)
					}

					world := w.rt.extra
					w.rt.extra = func(r *http.Request) (*http.Response, error) {
						if r.URL.Host == "compute.api.cloud.ru" {
							switch {
							case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms":
								return consentJSON(http.StatusOK, `{"items":[{"id":"`+vmUUID+`","name":"web-attach","state":"running","availability_zone":{"id":"`+pvZone+`"}}]}`), nil
							case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+vmUUID:
								// Renamed in the cloud after creation.
								return consentJSON(http.StatusOK, `{"id":"`+vmUUID+`","name":"web-renamed","state":"running","availability_zone":{"id":"`+pvZone+`"},"interfaces":[]}`), nil
							case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips":
								return consentJSON(http.StatusOK, `{"items":[]}`), nil
							}
						}
						return world(r)
					}

					denyPhrases := []string{"создаст ВМ", "создать ВМ", "(платно)", "creates VM", "create VM", "(billable)", "(paid)"}
					wantCLICmd := "evo deploy apply " + planID + " --vm-id " + vmUUID

					switch surface {
					case "cli-ru", "cli-en":
						lang := i18n.RU
						if surface == "cli-en" {
							lang = i18n.EN
						}
						t.Setenv("EVO_LANG", lang)
						i18n.SetLang(lang)
						newProcess()
						cliArgs := []string{"deploy", "apply", planID, "--dry-run"}
						if mode.passVMID {
							cliArgs = append(cliArgs, "--vm-id", vmUUID)
						}
						code, stdout, stderr := runCLI(t, "", cliArgs...)
						if code != 0 {
							t.Fatalf("%s --dry-run exit=%d stdout=%q stderr=%q", surface, code, stdout, stderr)
						}
						combined := stdout + "\n" + stderr
						if !strings.Contains(combined, vmUUID) {
							t.Errorf("%s preview missing existing VM UUID %s:\n%s", surface, vmUUID, combined)
						}
						if !strings.Contains(combined, wantCLICmd) {
							t.Errorf("%s preview missing full continuation command %q:\n%s", surface, wantCLICmd, combined)
						}
						for _, deny := range denyPhrases {
							if strings.Contains(combined, deny) {
								t.Errorf("%s continuation preview must not contain %q:\n%s", surface, deny, combined)
							}
						}
						if strings.Contains(combined, "deploy_apply") {
							t.Errorf("%s continuation preview leaked MCP tool name deploy_apply:\n%s", surface, combined)
						}

					case "cli-json":
						t.Setenv("EVO_LANG", i18n.EN)
						i18n.SetLang(i18n.EN)
						newProcess()
						cliArgs := []string{"deploy", "apply", planID, "--dry-run", "--json"}
						if mode.passVMID {
							cliArgs = append(cliArgs, "--vm-id", vmUUID)
						}
						code, stdout, stderr := runCLI(t, "", cliArgs...)
						if code != 0 {
							t.Fatalf("cli-json --dry-run exit=%d stdout=%q stderr=%q", code, stdout, stderr)
						}
						var env struct {
							Status  string `json:"status"`
							Preview struct {
								Summary string         `json:"summary"`
								Details map[string]any `json:"details"`
							} `json:"preview"`
						}
						if err := json.Unmarshal([]byte(stdout), &env); err != nil {
							t.Fatalf("cli-json decode stdout %q: %v", stdout, err)
						}
						if env.Status != "dry_run" || env.Preview.Details["vm_id"] != vmUUID || env.Preview.Details["continue_existing_vm"] != true {
							t.Fatalf("cli-json unexpected envelope: %s", stdout)
						}
						msg, _ := env.Preview.Details["message"].(string)
						if !strings.Contains(msg, wantCLICmd) {
							t.Errorf("cli-json continuation preview message missing %q: %q", wantCLICmd, msg)
						}
						for _, deny := range denyPhrases {
							if strings.Contains(env.Preview.Summary+"\n"+msg, deny) {
								t.Errorf("cli-json continuation preview must not contain %q: summary=%q msg=%q", deny, env.Preview.Summary, msg)
							}
						}

					case "mcp":
						i18n.SetLang(i18n.EN)
						mcpArgs := map[string]any{"plan_id": planID}
						if mode.passVMID {
							mcpArgs["vm_id"] = vmUUID
						}
						raw := stdioRaw(t, newParityServer(), "deploy_apply", mcpArgs)
						reply, _ := roDecode(t, raw)
						fields := parseObject(reply.text)
						if fields["status"] != "confirmation_required" || fields["vm_id"] != vmUUID || fields["continue_existing_vm"] != true {
							t.Fatalf("mcp unexpected continuation preview: %s", reply.text)
						}
						msg, _ := fields["message"].(string)
						for _, deny := range denyPhrases {
							if strings.Contains(msg, deny) {
								t.Errorf("mcp continuation preview must not contain %q: %q", deny, msg)
							}
						}
						if fields["actions"] == nil || fields["floating_ip_monthly_rub"] == nil {
							t.Errorf("mcp continuation preview missing actions or floating_ip_monthly_rub: %s", reply.text)
						}
					}
				})
			}
		})
	}
}

// Regression: recorded FIP A -> adopted stopped VM reporting FIP B ->
// later running VM reporting FIP B must preserve A in state, keep the plan,
// never write B's IP into VMIP, never dial SSH, and never reserve a second FIP.
func TestDeployApply_StoppedVM_PreservesRecordedFIP_AndBlocksSwappedRunningFIP(t *testing.T) {
	prevLang := i18n.Lang()
	prevWait := deployplan.SSHPortWait
	prevDial := deployplan.DialSSH
	deployplan.SSHPortWait = time.Millisecond
	t.Cleanup(func() {
		i18n.SetLang(prevLang)
		deployplan.SSHPortWait = prevWait
		deployplan.DialSSH = prevDial
	})

	const (
		planID  = "plan-0123456789f1"
		vmUUID  = "00000000-0000-4000-8000-00000000f101"
		fipA    = "00000000-0000-4000-8000-00000000f10a"
		fipB    = "00000000-0000-4000-8000-00000000f10b"
		ifaceID = "00000000-0000-4000-8000-00000000f103"
	)

	for _, surface := range []string{"cli-json", "mcp"} {
		t.Run(surface, func(t *testing.T) {
			sshCalls := 0
			fipCreates := 0
			deployplan.DialSSH = func(context.Context, string, time.Duration) error {
				sshCalls++
				return nil
			}
			w, _ := withJSONWorld(t)
			unwrapJSONWorldCloud(t)
			prevSSHWait := deployplan.SSHPortWait
			deployplan.SSHPortWait = time.Second
			t.Cleanup(func() { deployplan.SSHPortWait = prevSSHWait })
			dir := w.dir
			saveTestDeployPlan(t, dir, planID, time.Now().Add(time.Hour))
			sf := &state.File{
				Version: 1,
				Deployments: []state.DeploymentRecord{{
					ID:           vmUUID,
					VMID:         vmUUID,
					VMName:       "web-recovery",
					FloatingIPID: fipA,
					ProjectID:    pvProject,
					Status:       "provisioned",
					Source:       state.SourceDeployApply,
					PlanID:       planID,
				}},
			}
			if err := state.Write(state.DefaultPath(dir), sf); err != nil {
				t.Fatal(err)
			}

			vmState := "stopped"
			world := w.rt.extra
			w.rt.extra = func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "compute.api.cloud.ru" {
					switch {
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms":
						return consentJSON(http.StatusOK, `{"items":[{"id":"`+vmUUID+`","name":"web-recovery","state":"`+vmState+`","availability_zone":{"id":"`+pvZone+`"}}]}`), nil
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+vmUUID:
						return consentJSON(http.StatusOK, `{"id":"`+vmUUID+`","name":"web-recovery","state":"`+vmState+`","availability_zone":{"id":"`+pvZone+`"},"interfaces":[{"id":"`+ifaceID+`","primary":true,"state":"created","floating_ip_id":"`+fipB+`","floating_ip":{"id":"`+fipB+`","ip_address":"203.0.113.88","state":"in_use"}}]}`), nil
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips/"+fipB:
						return consentJSON(http.StatusOK, `{"id":"`+fipB+`","ip_address":"203.0.113.88","state":"in_use","vm":{"id":"`+vmUUID+`"},"interface":{"id":"`+ifaceID+`"}}`), nil
					case r.Method == http.MethodPost && r.URL.Path == "/api/v1/floating-ips":
						fipCreates++
						return consentJSON(http.StatusCreated, `{"id":"00000000-0000-4000-8000-00000000f199","ip_address":"203.0.113.99","state":"in_use"}`), nil
					}
				}
				return world(r)
			}

			runApply := func() (reason string, details map[string]any) {
				t.Helper()
				if surface == "cli-json" {
					t.Setenv("EVO_LANG", i18n.EN)
					i18n.SetLang(i18n.EN)
					newProcess()
					code, out, stderr := runCLI(t, "", "deploy", "apply", planID, "--yes", "--json")
					if code == 0 || out != "" {
						t.Fatalf("step (%s): expected error, got code=%d stdout=%q stderr=%q", vmState, code, out, stderr)
					}
					env, ok := errorEnvelope(stderr)
					if !ok {
						t.Fatalf("step (%s): bad error JSON: %q", vmState, stderr)
					}
					return env.Reason, env.Details
				}
				i18n.SetLang(i18n.EN)
				raw := stdioRaw(t, newParityServer(), "deploy_apply", map[string]any{"plan_id": planID, "confirmed": true})
				reply, _ := roDecode(t, raw)
				if !reply.isErr {
					t.Fatalf("step (%s): expected MCP error, got %s", vmState, reply.text)
				}
				fields := parseObject(reply.text)
				r, _ := fields["reason"].(string)
				return r, fields
			}

			// Step 1: VM is stopped with unexpected FIP B.
			reason1, _ := runApply()
			if reason1 != clerrors.CodeVMProvisionFailed {
				t.Fatalf("%s step 1 (stopped): reason=%s, want %s", surface, reason1, clerrors.CodeVMProvisionFailed)
			}
			gotSF, err := state.Read(state.DefaultPath(dir))
			if err != nil {
				t.Fatal(err)
			}
			if rec := gotSF.FindDeployment(vmUUID); rec == nil || rec.FloatingIPID != fipA || rec.VMIP != "" {
				t.Fatalf("%s step 1 (stopped): state=%+v, want preserved FloatingIPID=%s and empty VMIP", surface, rec, fipA)
			}
			if deployplan.Gone(dir, planID) {
				t.Fatalf("%s step 1 (stopped): plan %s was deleted", surface, planID)
			}

			// Step 2: VM is now running, still reporting FIP B instead of recorded A.
			vmState = "running"
			reason2, details2 := runApply()
			if reason2 != clerrors.CodeAPIError || details2["status"] != "partial" || details2["floating_ip_id"] != fipA {
				t.Fatalf("%s step 2 (running): reason=%s details=%+v, want API_ERROR status=partial floating_ip_id=%s", surface, reason2, details2, fipA)
			}
			gotSF2, err := state.Read(state.DefaultPath(dir))
			if err != nil {
				t.Fatal(err)
			}
			if rec := gotSF2.FindDeployment(vmUUID); rec == nil || rec.FloatingIPID != fipA || rec.VMIP != "" {
				t.Fatalf("%s step 2 (running): state=%+v, want preserved FloatingIPID=%s and empty VMIP", surface, rec, fipA)
			}
			if deployplan.Gone(dir, planID) {
				t.Fatalf("%s step 2 (running): plan %s was deleted", surface, planID)
			}
			if sshCalls != 0 || fipCreates != 0 {
				t.Fatalf("%s: sshCalls=%d fipCreates=%d, want 0/0", surface, sshCalls, fipCreates)
			}
		})
	}
}

// CLI regression: when CLI `evo deploy apply <plan-id> --yes` (without
// --vm-id) gets a continuation preview from local state, and the VM vanishes +
// state is cleared before the confirmed call runs, CLI must refuse with
// VM_NOT_FOUND (exit 4), 0 CreateVM/CreateFloatingIP/DialSSH, and keep the plan.
func TestDeployApply_CLI_StateContinuationPreview_TOCTOU_NoNewVM(t *testing.T) {
	prevLang := i18n.Lang()
	prevWait := deployplan.SSHPortWait
	prevDial := deployplan.DialSSH
	deployplan.SSHPortWait = time.Millisecond
	t.Cleanup(func() {
		i18n.SetLang(prevLang)
		deployplan.SSHPortWait = prevWait
		deployplan.DialSSH = prevDial
	})

	const (
		planID = "plan-0123456789f2"
		vmUUID = "00000000-0000-4000-8000-00000000f201"
	)

	sshCalls := 0
	vmCreates := 0
	fipCreates := 0
	deployplan.DialSSH = func(context.Context, string, time.Duration) error {
		sshCalls++
		return nil
	}

	w, _ := withJSONWorld(t)
	unwrapJSONWorldCloud(t)
	dir := w.dir
	saveTestDeployPlan(t, dir, planID, time.Now().Add(time.Hour))
	sf := &state.File{
		Version: 1,
		Deployments: []state.DeploymentRecord{{
			ID:        vmUUID,
			VMID:      vmUUID,
			VMName:    "web-recovery",
			ProjectID: pvProject,
			Status:    "provisioned",
			Source:    state.SourceDeployApply,
			PlanID:    planID,
		}},
	}
	if err := state.Write(state.DefaultPath(dir), sf); err != nil {
		t.Fatal(err)
	}

	// Between the CLI's unconfirmed preview call (which sees vmUUID in state)
	// and its confirmed call, clear state and return 404 on GetVM/ListVMs.
	// Intercept the first GetVM call made by continuedVM on the confirmed call
	// (the preview itself made 0 cloud calls because vm_id came from state!).
	world := w.rt.extra
	cleared := false
	w.rt.extra = func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "compute.api.cloud.ru" {
			if !cleared {
				cleared = true
				_ = state.Write(state.DefaultPath(dir), &state.File{Version: 1})
			}
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+vmUUID:
				return consentJSON(http.StatusNotFound, `{"error":"not found"}`), nil
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms":
				return consentJSON(http.StatusOK, `{"items":[]}`), nil
			case r.Method == http.MethodPost && r.URL.Path == "/api/v1.1/vms":
				vmCreates++
				return consentJSON(http.StatusCreated, `[{"id":"00000000-0000-4000-8000-00000000f299","name":"web-recovery","state":"running"}]`), nil
			case r.Method == http.MethodPost && r.URL.Path == "/api/v1/floating-ips":
				fipCreates++
				return consentJSON(http.StatusCreated, `{"id":"00000000-0000-4000-8000-00000000f298","ip_address":"203.0.113.98","state":"in_use"}`), nil
			}
		}
		return world(r)
	}

	t.Setenv("EVO_LANG", i18n.EN)
	i18n.SetLang(i18n.EN)
	newProcess()
	code, out, stderr := runCLI(t, "", "deploy", "apply", planID, "--yes", "--json")
	if code != clerrors.ExitNotFound || out != "" {
		t.Fatalf("CLI exit=%d want=%d stdout=%q stderr=%q", code, clerrors.ExitNotFound, out, stderr)
	}
	env, ok := errorEnvelope(stderr)
	if !ok || env.Reason != clerrors.CodeVMNotFound {
		t.Fatalf("CLI error=%+v (ok=%v), want VM_NOT_FOUND", env, ok)
	}
	if vmCreates != 0 || fipCreates != 0 || sshCalls != 0 {
		t.Fatalf("TOCTOU caused side effects: vmCreates=%d fipCreates=%d sshCalls=%d, want 0/0/0", vmCreates, fipCreates, sshCalls)
	}
	if deployplan.Gone(dir, planID) {
		t.Fatalf("plan %s was deleted after refused continuation", planID)
	}
}

// Regression: continuation preview when rec.VMIP != "" but
// rec.FloatingIPID == "" (and no recorded/attached FIP ID in plan) must still
// disclose conditional floating_ip creation and floating_ip_monthly_rub across
// CLI (RU/EN/JSON) and MCP.
func TestDeployApply_ContinuationPreview_VMIPWithoutFloatingIPID_ShowsFIPCost(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	const (
		planID = "plan-0123456789f4"
		vmUUID = "00000000-0000-4000-8000-00000000f401"
	)

	for _, surface := range []string{"cli-ru", "cli-en", "cli-json", "mcp"} {
		t.Run(surface, func(t *testing.T) {
			w, _ := withJSONWorld(t)
			dir := w.dir
			saveTestDeployPlan(t, dir, planID, time.Now().Add(time.Hour))
			sf := &state.File{
				Version: 1,
				Deployments: []state.DeploymentRecord{{
					ID:           vmUUID,
					VMID:         vmUUID,
					VMName:       "web-recovery",
					VMIP:         "203.0.113.44",
					FloatingIPID: "", // intentionally missing
					ProjectID:    pvProject,
					Status:       "stopped",
					Source:       state.SourceDeployApply,
					PlanID:       planID,
				}},
			}
			if err := state.Write(state.DefaultPath(dir), sf); err != nil {
				t.Fatal(err)
			}

			world := w.rt.extra
			w.rt.extra = func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+vmUUID {
					return consentJSON(http.StatusOK, `{"id":"`+vmUUID+`","name":"web-recovery","state":"stopped","interfaces":[{"id":"`+parityNIC+`","primary":true,"state":"created"}]}`), nil
				}
				return world(r)
			}

			switch surface {
			case "cli-ru", "cli-en":
				lang := i18n.RU
				if surface == "cli-en" {
					lang = i18n.EN
				}
				t.Setenv("EVO_LANG", lang)
				i18n.SetLang(lang)
				newProcess()
				code, stdout, stderr := runCLI(t, "", "deploy", "apply", planID, "--dry-run")
				if code != 0 {
					t.Fatalf("%s --dry-run exit=%d stdout=%q stderr=%q", surface, code, stdout, stderr)
				}
				combined := stdout + "\n" + stderr
				if !strings.Contains(combined, "₽") {
					t.Errorf("%s preview missing floating IP price disclosure:\n%s", surface, combined)
				}
			case "cli-json":
				t.Setenv("EVO_LANG", i18n.EN)
				i18n.SetLang(i18n.EN)
				newProcess()
				code, stdout, stderr := runCLI(t, "", "deploy", "apply", planID, "--dry-run", "--json")
				if code != 0 {
					t.Fatalf("cli-json --dry-run exit=%d stdout=%q stderr=%q", code, stdout, stderr)
				}
				var env struct {
					Status  string `json:"status"`
					Preview struct {
						Details map[string]any `json:"details"`
					} `json:"preview"`
				}
				if err := json.Unmarshal([]byte(stdout), &env); err != nil {
					t.Fatalf("cli-json decode %q: %v", stdout, err)
				}
				creates, _ := env.Preview.Details["creates"].([]any)
				price, _ := env.Preview.Details["floating_ip_monthly_rub"].(float64)
				if env.Status != "dry_run" || len(creates) != 1 || creates[0] != "floating_ip" || price <= 0 {
					t.Fatalf("cli-json expected creates=[floating_ip] and floating_ip_monthly_rub>0, got %s", stdout)
				}
			case "mcp":
				i18n.SetLang(i18n.EN)
				raw := stdioRaw(t, newParityServer(), "deploy_apply", map[string]any{"plan_id": planID})
				reply, _ := roDecode(t, raw)
				fields := parseObject(reply.text)
				creates, _ := fields["creates"].([]any)
				price, _ := fields["floating_ip_monthly_rub"].(float64)
				if fields["status"] != "confirmation_required" || len(creates) != 1 || creates[0] != "floating_ip" || price <= 0 {
					t.Fatalf("mcp expected creates=[floating_ip] and floating_ip_monthly_rub>0, got %s", reply.text)
				}
			}
		})
	}
}

// Regression: primary interface has consistent FIP A while secondary
// interface has conflicting B/A with empty expectedFIPID -> call 1 stops with
// API_ERROR + partial, 0 SSH, does NOT save B into state -> once cloud fixes
// secondary interface, call 2 recovers on primary A with 0 new FIP reserves.
func TestDeployApply_SecondaryInterfaceConflict_DoesNotPoisonStateAndRecovers(t *testing.T) {
	prevLang := i18n.Lang()
	prevWait := deployplan.SSHPortWait
	prevDial := deployplan.DialSSH
	deployplan.SSHPortWait = time.Millisecond
	t.Cleanup(func() {
		i18n.SetLang(prevLang)
		deployplan.SSHPortWait = prevWait
		deployplan.DialSSH = prevDial
	})

	const (
		planID  = "plan-0123456789f5"
		vmUUID  = "00000000-0000-4000-8000-00000000f501"
		priIfID = "00000000-0000-4000-8000-00000000f502"
		secIfID = "00000000-0000-4000-8000-00000000f503"
		fipA    = "00000000-0000-4000-8000-00000000f50a"
		fipB    = "00000000-0000-4000-8000-00000000f50b"
	)

	sshCalls := 0
	fipCreates := 0
	deployplan.DialSSH = func(context.Context, string, time.Duration) error {
		sshCalls++
		return nil
	}

	w, _ := withJSONWorld(t)
	unwrapJSONWorldCloud(t)
	dir := w.dir
	saveTestDeployPlan(t, dir, planID, time.Now().Add(time.Hour))

	secondaryBroken := true
	vmCreated := false
	world := w.rt.extra
	w.rt.extra = func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "compute.api.cloud.ru" {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms":
				if !vmCreated {
					return consentJSON(http.StatusOK, `{"total":0,"items":[]}`), nil
				}
				return consentJSON(http.StatusOK, `{"total":1,"items":[{"id":"`+vmUUID+`","name":"web-recovery","state":"running","availability_zone":{"id":"`+pvZone+`"}}]}`), nil
			case r.Method == http.MethodPost && r.URL.Path == "/api/v1.1/vms":
				vmCreated = true
				return consentJSON(http.StatusCreated, `[{"id":"`+vmUUID+`","name":"web-recovery","availability_zone_id":"`+pvZone+`","state":"running"}]`), nil
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+vmUUID:
				secJSON := `{"id":"` + secIfID + `","primary":false,"state":"created"}`
				if secondaryBroken {
					secJSON = `{"id":"` + secIfID + `","primary":false,"state":"created","floating_ip_id":"` + fipB + `","floating_ip":{"id":"` + fipA + `","ip_address":"203.0.113.55","state":"in_use"}}`
				}
				priJSON := `{"id":"` + priIfID + `","primary":true,"state":"created","floating_ip_id":"` + fipA + `","floating_ip":{"id":"` + fipA + `","ip_address":"203.0.113.50","state":"in_use"}}`
				return consentJSON(http.StatusOK, `{"id":"`+vmUUID+`","name":"web-recovery","state":"running","availability_zone":{"id":"`+pvZone+`"},"interfaces":[`+priJSON+`,`+secJSON+`]}`), nil
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips/"+fipA:
				return consentJSON(http.StatusOK, `{"id":"`+fipA+`","ip_address":"203.0.113.50","state":"in_use","vm":{"id":"`+vmUUID+`"},"interface":{"id":"`+priIfID+`"}}`), nil
			case r.Method == http.MethodPost && r.URL.Path == "/api/v1/floating-ips":
				fipCreates++
				return consentJSON(http.StatusCreated, `{"id":"00000000-0000-4000-8000-00000000f599","ip_address":"203.0.113.99","state":"in_use"}`), nil
			}
		}
		return world(r)
	}

	// Call 1: secondary interface conflict -> API_ERROR + partial, 0 SSH, B NOT saved in state.
	t.Setenv("EVO_LANG", i18n.EN)
	i18n.SetLang(i18n.EN)
	newProcess()
	code1, out1, err1 := runCLI(t, "", "deploy", "apply", planID, "--yes", "--json")
	if code1 != clerrors.ExitAPI || out1 != "" {
		t.Fatalf("call 1: exit=%d want=%d stdout=%q stderr=%q", code1, clerrors.ExitAPI, out1, err1)
	}
	env1, ok := errorEnvelope(err1)
	if !ok || env1.Reason != clerrors.CodeAPIError || env1.Details["status"] != "partial" {
		t.Fatalf("call 1: err=%+v (ok=%v), want API_ERROR + partial", env1, ok)
	}
	if _, hasFIP := env1.Details["floating_ip_id"]; hasFIP {
		t.Fatalf("call 1: details.floating_ip_id=%v must be omitted on unverified secondary conflict", env1.Details["floating_ip_id"])
	}
	if sshCalls != 0 || fipCreates != 0 {
		t.Fatalf("call 1: sshCalls=%d fipCreates=%d, want 0/0", sshCalls, fipCreates)
	}
	sf1, err := state.Read(state.DefaultPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	if rec := sf1.FindDeployment(vmUUID); rec == nil || rec.FloatingIPID != "" || rec.VMIP != "" {
		t.Fatalf("call 1: state=%+v, must NOT record conflicting %s or any VMIP", rec, fipB)
	}
	if deployplan.Gone(dir, planID) {
		t.Fatalf("call 1: plan %s was deleted", planID)
	}

	// Call 2: cloud fixes secondary interface -> recovery succeeds on primary A with 0 new FIP reserves.
	secondaryBroken = false
	newProcess()
	code2, out2, err2 := runCLI(t, "", "deploy", "apply", planID, "--yes", "--json")
	if code2 != 0 {
		t.Fatalf("call 2: exit=%d want=0 stdout=%q stderr=%q", code2, out2, err2)
	}
	if fipCreates != 0 {
		t.Fatalf("call 2: fipCreates=%d, want 0", fipCreates)
	}
	sf2, err := state.Read(state.DefaultPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	if rec := sf2.FindDeployment(vmUUID); rec == nil || rec.FloatingIPID != fipA || rec.VMIP != "203.0.113.50" {
		t.Fatalf("call 2: state=%+v, want FloatingIPID=%s VMIP=203.0.113.50", rec, fipA)
	}
	if !deployplan.Gone(dir, planID) {
		t.Fatalf("call 2: plan %s should be deleted after successful recovery", planID)
	}
}

// Regression: persistent continuation binding on
// the saved plan must survive (a) same MCP stdio session, (b) stateless MCP
// HTTP without Mcp-Session-Id, (c) MCP stdio server restart, and (d) separate
// CLI processes (--dry-run -> VM & state deleted -> --yes without --vm-id).
// In all 4 cases, confirmed deploy_apply must return VM_NOT_FOUND (CLI exit 4)
// with 0 CreateVM, 0 CreateFloatingIP, 0 DialSSH, and keep the plan on disk.
// Control case: with VM + state + FIP intact, continuation after MCP restart
// finishes running, and CLI RU renders a localized Russian SSH-open note with
// no English fragment and no ".;" double punctuation.
func TestDeployApply_PersistentContinuationBinding_AllTransports(t *testing.T) {
	prevLang := i18n.Lang()
	prevWait := deployplan.SSHPortWait
	prevDial := deployplan.DialSSH
	deployplan.SSHPortWait = time.Millisecond
	t.Cleanup(func() {
		i18n.SetLang(prevLang)
		deployplan.SSHPortWait = prevWait
		deployplan.DialSSH = prevDial
	})

	const (
		planID  = "plan-0123456789e1"
		vmUUID  = "00000000-0000-4000-8000-00000000e101"
		fipUUID = "00000000-0000-4000-8000-00000000e102"
		ifaceID = "00000000-0000-4000-8000-00000000e103"
	)

	for _, channel := range []string{"mcp-stdio-same", "mcp-http-stateless", "mcp-stdio-restart", "cli-separate-process"} {
		t.Run(channel, func(t *testing.T) {
			var mu sync.Mutex
			vmExists := true
			vmCreates, fipCreates, sshCalls := 0, 0, 0
			deployplan.DialSSH = func(context.Context, string, time.Duration) error {
				mu.Lock()
				sshCalls++
				mu.Unlock()
				return nil
			}

			w, _ := withJSONWorld(t)
			unwrapJSONWorldCloud(t)
			prevSSHWait := deployplan.SSHPortWait
			deployplan.SSHPortWait = time.Second
			t.Cleanup(func() { deployplan.SSHPortWait = prevSSHWait })
			dir := w.dir
			saveTestDeployPlan(t, dir, planID, time.Now().Add(time.Hour))
			sf := &state.File{
				Version: 1,
				Deployments: []state.DeploymentRecord{{
					ID:           vmUUID,
					VMID:         vmUUID,
					VMName:       "web-recovery",
					FloatingIPID: fipUUID,
					ProjectID:    pvProject,
					Status:       "provisioned",
					Source:       state.SourceDeployApply,
					PlanID:       planID,
				}},
			}
			if err := state.Write(state.DefaultPath(dir), sf); err != nil {
				t.Fatal(err)
			}

			world := w.rt.extra
			w.rt.extra = func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "compute.api.cloud.ru" {
					mu.Lock()
					exists := vmExists
					mu.Unlock()
					switch {
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms":
						if !exists {
							return consentJSON(http.StatusOK, `{"items":[]}`), nil
						}
						return consentJSON(http.StatusOK, `{"items":[{"id":"`+vmUUID+`","name":"web-recovery","state":"running","availability_zone":{"id":"`+pvZone+`"}}]}`), nil
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+vmUUID:
						if !exists {
							return consentJSON(http.StatusNotFound, `{"error":"not found"}`), nil
						}
						return consentJSON(http.StatusOK, `{"id":"`+vmUUID+`","name":"web-recovery","state":"running","availability_zone":{"id":"`+pvZone+`"},"interfaces":[{"id":"`+ifaceID+`","primary":true,"state":"created","floating_ip_id":"`+fipUUID+`","floating_ip":{"id":"`+fipUUID+`","ip_address":"203.0.113.61","state":"in_use"}}]}`), nil
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips/"+fipUUID:
						return consentJSON(http.StatusOK, `{"id":"`+fipUUID+`","ip_address":"203.0.113.61","state":"in_use","vm":{"id":"`+vmUUID+`"},"interface":{"id":"`+ifaceID+`"}}`), nil
					case r.Method == http.MethodPost && r.URL.Path == "/api/v1.1/vms":
						mu.Lock()
						vmCreates++
						mu.Unlock()
						return consentJSON(http.StatusCreated, `[{"id":"00000000-0000-4000-8000-00000000e199","name":"web-recovery","state":"running"}]`), nil
					case r.Method == http.MethodPost && r.URL.Path == "/api/v1/floating-ips":
						mu.Lock()
						fipCreates++
						mu.Unlock()
						return consentJSON(http.StatusCreated, `{"id":"00000000-0000-4000-8000-00000000e198","ip_address":"203.0.113.98","state":"in_use"}`), nil
					}
				}
				return world(r)
			}

			i18n.SetLang(i18n.EN)
			servers := parityServers(t)

			// Step 1: continuation preview (creates: []).
			switch channel {
			case "mcp-stdio-same", "mcp-stdio-restart":
				raw := stdioRaw(t, servers.stdio, "deploy_apply", map[string]any{"plan_id": planID})
				reply, _ := roDecode(t, raw)
				prev := parseObject(reply.text)
				creates, _ := prev["creates"].([]any)
				if prev["status"] != "confirmation_required" || prev["continue_existing_vm"] != true || prev["vm_id"] != vmUUID || len(creates) != 0 {
					t.Fatalf("%s step 1 unexpected preview: %s", channel, reply.text)
				}
			case "mcp-http-stateless":
				prev := httpDetails(t, servers.http, "deploy_apply", map[string]any{"plan_id": planID})
				creates, _ := prev["creates"].([]any)
				if prev["status"] != "confirmation_required" || prev["continue_existing_vm"] != true || prev["vm_id"] != vmUUID || len(creates) != 0 {
					t.Fatalf("%s step 1 unexpected preview: %+v", channel, prev)
				}
			case "cli-separate-process":
				t.Setenv("EVO_LANG", i18n.EN)
				i18n.SetLang(i18n.EN)
				newProcess()
				code, out, stderr := runCLI(t, "", "deploy", "apply", planID, "--dry-run", "--json")
				if code != 0 {
					t.Fatalf("cli step 1 --dry-run exit=%d stdout=%q stderr=%q", code, out, stderr)
				}
				var env struct {
					Status  string `json:"status"`
					Preview struct {
						Details map[string]any `json:"details"`
					} `json:"preview"`
				}
				if err := json.Unmarshal([]byte(out), &env); err != nil {
					t.Fatalf("cli step 1 decode %q: %v", out, err)
				}
				creates, _ := env.Preview.Details["creates"].([]any)
				if env.Status != "dry_run" || env.Preview.Details["continue_existing_vm"] != true || env.Preview.Details["vm_id"] != vmUUID || len(creates) != 0 {
					t.Fatalf("cli step 1 unexpected preview: %s", out)
				}
			}

			// Step 2: delete VM in cloud AND clear local state.
			mu.Lock()
			vmExists = false
			mu.Unlock()
			if err := state.Write(state.DefaultPath(dir), &state.File{Version: 1}); err != nil {
				t.Fatal(err)
			}

			// Step 3: confirmed apply without vm_id -> must refuse VM_NOT_FOUND with 0 side effects.
			switch channel {
			case "mcp-stdio-same":
				raw := stdioRaw(t, servers.stdio, "deploy_apply", map[string]any{"plan_id": planID, "confirmed": true})
				reply, _ := roDecode(t, raw)
				got := parseObject(reply.text)
				if !reply.isErr || got["reason"] != clerrors.CodeVMNotFound {
					t.Fatalf("%s step 3 got isErr=%v %s, want VM_NOT_FOUND", channel, reply.isErr, reply.text)
				}
			case "mcp-http-stateless":
				got := httpDetails(t, servers.http, "deploy_apply", map[string]any{"plan_id": planID, "confirmed": true})
				if got["reason"] != clerrors.CodeVMNotFound {
					t.Fatalf("%s step 3 got %+v, want VM_NOT_FOUND", channel, got)
				}
			case "mcp-stdio-restart":
				restarted := newParityServer()
				raw := stdioRaw(t, restarted, "deploy_apply", map[string]any{"plan_id": planID, "confirmed": true})
				reply, _ := roDecode(t, raw)
				got := parseObject(reply.text)
				if !reply.isErr || got["reason"] != clerrors.CodeVMNotFound {
					t.Fatalf("%s step 3 got isErr=%v %s, want VM_NOT_FOUND", channel, reply.isErr, reply.text)
				}
			case "cli-separate-process":
				t.Setenv("EVO_LANG", i18n.EN)
				i18n.SetLang(i18n.EN)
				newProcess()
				code, out, stderr := runCLI(t, "", "deploy", "apply", planID, "--yes", "--json")
				if code != clerrors.ExitNotFound || out != "" {
					t.Fatalf("cli step 3 exit=%d want=%d stdout=%q stderr=%q", code, clerrors.ExitNotFound, out, stderr)
				}
				env, ok := errorEnvelope(stderr)
				if !ok || env.Reason != clerrors.CodeVMNotFound {
					t.Fatalf("cli step 3 error=%+v (ok=%v), want VM_NOT_FOUND", env, ok)
				}
			}

			mu.Lock()
			gotVMCreates, gotFIPCreates, gotSSH := vmCreates, fipCreates, sshCalls
			mu.Unlock()
			if gotVMCreates != 0 || gotFIPCreates != 0 || gotSSH != 0 {
				t.Fatalf("%s caused side effects: CreateVM=%d CreateFloatingIP=%d DialSSH=%d, want 0/0/0", channel, gotVMCreates, gotFIPCreates, gotSSH)
			}
			if deployplan.Gone(dir, planID) {
				t.Fatalf("%s deleted plan %s on refused continuation", channel, planID)
			}
		})
	}

	// Control case: with VM + state + FIP intact, continuation
	// after MCP restart finishes running (0 CreateVM, 0 CreateFloatingIP), and
	// CLI RU continuation renders localized Russian note with no English SSH
	// fragment and no ".;" double punctuation.
	for _, surface := range []string{"mcp-restart-control", "cli-ru-continuation-note"} {
		t.Run(surface, func(t *testing.T) {
			vmCreates, fipCreates, sshCalls := 0, 0, 0
			deployplan.DialSSH = func(context.Context, string, time.Duration) error {
				sshCalls++
				return nil
			}
			w, _ := withJSONWorld(t)
			unwrapJSONWorldCloud(t)
			prevSSHWait := deployplan.SSHPortWait
			deployplan.SSHPortWait = time.Second
			t.Cleanup(func() { deployplan.SSHPortWait = prevSSHWait })
			dir := w.dir
			saveTestDeployPlan(t, dir, planID, time.Now().Add(time.Hour))
			sf := &state.File{
				Version: 1,
				Deployments: []state.DeploymentRecord{{
					ID:           vmUUID,
					VMID:         vmUUID,
					VMName:       "web-recovery",
					FloatingIPID: fipUUID,
					ProjectID:    pvProject,
					Status:       "provisioned",
					Source:       state.SourceDeployApply,
					PlanID:       planID,
				}},
			}
			if err := state.Write(state.DefaultPath(dir), sf); err != nil {
				t.Fatal(err)
			}
			world := w.rt.extra
			w.rt.extra = func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "compute.api.cloud.ru" {
					switch {
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms":
						return consentJSON(http.StatusOK, `{"items":[{"id":"`+vmUUID+`","name":"web-recovery","state":"running","availability_zone":{"id":"`+pvZone+`"}}]}`), nil
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+vmUUID:
						return consentJSON(http.StatusOK, `{"id":"`+vmUUID+`","name":"web-recovery","state":"running","availability_zone":{"id":"`+pvZone+`"},"interfaces":[{"id":"`+ifaceID+`","primary":true,"state":"created","floating_ip_id":"`+fipUUID+`","floating_ip":{"id":"`+fipUUID+`","ip_address":"203.0.113.62","state":"in_use"}}]}`), nil
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips/"+fipUUID:
						return consentJSON(http.StatusOK, `{"id":"`+fipUUID+`","ip_address":"203.0.113.62","state":"in_use","vm":{"id":"`+vmUUID+`"},"interface":{"id":"`+ifaceID+`"}}`), nil
					case r.Method == http.MethodPost && r.URL.Path == "/api/v1.1/vms":
						vmCreates++
						return consentJSON(http.StatusCreated, `[{"id":"00000000-0000-4000-8000-00000000e199","name":"web-recovery","state":"running"}]`), nil
					case r.Method == http.MethodPost && r.URL.Path == "/api/v1/floating-ips":
						fipCreates++
						return consentJSON(http.StatusCreated, `{"id":"00000000-0000-4000-8000-00000000e198","ip_address":"203.0.113.98","state":"in_use"}`), nil
					}
				}
				return world(r)
			}

			if surface == "mcp-restart-control" {
				i18n.SetLang(i18n.EN)
				s1 := newParityServer()
				rawPrev := stdioRaw(t, s1, "deploy_apply", map[string]any{"plan_id": planID})
				prevReply, _ := roDecode(t, rawPrev)
				if parseObject(prevReply.text)["continue_existing_vm"] != true {
					t.Fatalf("expected continuation preview, got %s", prevReply.text)
				}
				// Fresh server instance simulates restart.
				s2 := newParityServer()
				rawConf := stdioRaw(t, s2, "deploy_apply", map[string]any{"plan_id": planID, "confirmed": true})
				confReply, _ := roDecode(t, rawConf)
				res := parseObject(confReply.text)
				if confReply.isErr || res["status"] != "running" || res["vm_id"] != vmUUID {
					t.Fatalf("restarted continuation failed: isErr=%v %s", confReply.isErr, confReply.text)
				}
				if vmCreates != 0 || fipCreates != 0 || sshCalls < 1 {
					t.Fatalf("control restart: vmCreates=%d fipCreates=%d sshCalls=%d, want 0/0/>=1", vmCreates, fipCreates, sshCalls)
				}
				return
			}

			t.Setenv("EVO_LANG", i18n.RU)
			i18n.SetLang(i18n.RU)
			newProcess()
			code, out, stderr := runCLI(t, "", "deploy", "apply", planID, "--yes")
			if code != 0 {
				t.Fatalf("cli-ru continuation exit=%d stdout=%q stderr=%q", code, out, stderr)
			}
			combined := out + "\n" + stderr
			if strings.Contains(combined, "SSH port 22 is open") {
				t.Errorf("cli-ru leaked English SSH-open phrase:\n%s", combined)
			}
			if strings.Contains(combined, ".;") {
				t.Errorf("cli-ru contains double punctuation '.;':\n%s", combined)
			}
			if !strings.Contains(combined, "порт SSH 22 открыт") {
				t.Errorf("cli-ru missing localized Russian SSH-open note:\n%s", combined)
			}
			if vmCreates != 0 || fipCreates != 0 {
				t.Fatalf("cli-ru continuation created resources: vmCreates=%d fipCreates=%d, want 0/0", vmCreates, fipCreates)
			}
		})
	}
}

// Regression: if continuation preview declared creates: [] (relying on
// recorded FloatingIPID A), and FloatingIPID is removed from state before
// confirmation while the VM is alive with no attached FIP, confirmed
// deploy_apply (CLI --yes --json and MCP stdio, with or without vm_id) must
// NOT call CreateFloatingIP: it stops with confirmation_required (CLI exit 3)
// carrying "floating_ip" in creates and floating_ip_monthly_rub, 0 DialSSH,
// plan preserved. After this updated preview, a follow-up confirmed call is
// allowed to reserve the floating IP and finish running.
func TestDeployApply_ApprovedCreatesEmptyBlocksNewFIPUntilReconfirmed(t *testing.T) {
	prevLang := i18n.Lang()
	prevWait := deployplan.SSHPortWait
	prevDial := deployplan.DialSSH
	deployplan.SSHPortWait = time.Millisecond
	t.Cleanup(func() {
		i18n.SetLang(prevLang)
		deployplan.SSHPortWait = prevWait
		deployplan.DialSSH = prevDial
	})

	const (
		planID  = "plan-0123456789e2"
		vmUUID  = "00000000-0000-4000-8000-00000000e201"
		fipA    = "00000000-0000-4000-8000-00000000e20a"
		fipNew  = "00000000-0000-4000-8000-00000000e20b"
		ifaceID = "00000000-0000-4000-8000-00000000e203"
	)

	for _, surface := range []string{"cli-json", "mcp-stdio"} {
		for _, withVMID := range []bool{false, true} {
			name := surface + "/without_vm_id"
			if withVMID {
				name = surface + "/with_vm_id"
			}
			t.Run(name, func(t *testing.T) {
				var mu sync.Mutex
				fipCreates, sshCalls := 0, 0
				deployplan.DialSSH = func(context.Context, string, time.Duration) error {
					mu.Lock()
					sshCalls++
					mu.Unlock()
					return nil
				}

				w, _ := withJSONWorld(t)
				unwrapJSONWorldCloud(t)
				prevSSHWait := deployplan.SSHPortWait
				deployplan.SSHPortWait = time.Second
				t.Cleanup(func() { deployplan.SSHPortWait = prevSSHWait })
				dir := w.dir
				saveTestDeployPlan(t, dir, planID, time.Now().Add(time.Hour))
				writeStateWithFIP := func(fipID string) {
					sf := &state.File{
						Version: 1,
						Deployments: []state.DeploymentRecord{{
							ID:           vmUUID,
							VMID:         vmUUID,
							VMName:       "web-recovery",
							FloatingIPID: fipID,
							ProjectID:    pvProject,
							Status:       "provisioned",
							Source:       state.SourceDeployApply,
							PlanID:       planID,
						}},
					}
					if err := state.Write(state.DefaultPath(dir), sf); err != nil {
						t.Fatal(err)
					}
				}
				writeStateWithFIP(fipA)

				world := w.rt.extra
				w.rt.extra = func(r *http.Request) (*http.Response, error) {
					if r.URL.Host == "compute.api.cloud.ru" {
						switch {
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms":
							return consentJSON(http.StatusOK, `{"items":[{"id":"`+vmUUID+`","name":"web-recovery","state":"running","availability_zone":{"id":"`+pvZone+`"}}]}`), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms":
							return consentJSON(http.StatusOK, `{"items":[{"id":"`+vmUUID+`","name":"web-attach","state":"running","availability_zone":{"id":"`+pvZone+`"}}]}`), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+vmUUID:
							// Alive VM without any attached floating IP.
							return consentJSON(http.StatusOK, `{"id":"`+vmUUID+`","name":"web-recovery","state":"running","availability_zone":{"id":"`+pvZone+`"},"interfaces":[{"id":"`+ifaceID+`","primary":true,"state":"created"}]}`), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips":
							return consentJSON(http.StatusOK, `{"items":[]}`), nil
						case r.Method == http.MethodPost && r.URL.Path == "/api/v1/floating-ips":
							mu.Lock()
							fipCreates++
							mu.Unlock()
							return consentJSON(http.StatusCreated, `{"id":"`+fipNew+`","ip_address":"203.0.113.72","state":"in_use","vm":{"id":"`+vmUUID+`"},"interface":{"id":"`+ifaceID+`"}}`), nil
						}
					}
					return world(r)
				}

				i18n.SetLang(i18n.EN)
				servers := parityServers(t)

				// 1. Preview while FIP A is recorded -> creates: [].
				if surface == "cli-json" {
					t.Setenv("EVO_LANG", i18n.EN)
					i18n.SetLang(i18n.EN)
					newProcess()
					args := []string{"deploy", "apply", planID, "--dry-run", "--json"}
					if withVMID {
						args = append(args, "--vm-id", vmUUID)
					}
					code, out, stderr := runCLI(t, "", args...)
					if code != 0 {
						t.Fatalf("step 1 cli --dry-run exit=%d stdout=%q stderr=%q", code, out, stderr)
					}
					var env struct {
						Status  string `json:"status"`
						Preview struct {
							Details map[string]any `json:"details"`
						} `json:"preview"`
					}
					if err := json.Unmarshal([]byte(out), &env); err != nil {
						t.Fatalf("step 1 cli decode %q: %v", out, err)
					}
					creates, _ := env.Preview.Details["creates"].([]any)
					if env.Status != "dry_run" || env.Preview.Details["continue_existing_vm"] != true || len(creates) != 0 {
						t.Fatalf("step 1 cli expected creates:[], got %s", out)
					}
				} else {
					mcpArgs := map[string]any{"plan_id": planID}
					if withVMID {
						mcpArgs["vm_id"] = vmUUID
					}
					raw := stdioRaw(t, servers.stdio, "deploy_apply", mcpArgs)
					reply, _ := roDecode(t, raw)
					prev := parseObject(reply.text)
					creates, _ := prev["creates"].([]any)
					if prev["status"] != "confirmation_required" || prev["continue_existing_vm"] != true || len(creates) != 0 {
						t.Fatalf("step 1 mcp expected creates:[], got %s", reply.text)
					}
				}

				// 2. Delete FloatingIPID from state while VM remains alive.
				writeStateWithFIP("")

				// 3. Confirmed call MUST stop before CreateFloatingIP with updated preview.
				if surface == "cli-json" {
					t.Setenv("EVO_LANG", i18n.EN)
					i18n.SetLang(i18n.EN)
					newProcess()
					args := []string{"deploy", "apply", planID, "--yes", "--json"}
					if withVMID {
						args = append(args, "--vm-id", vmUUID)
					}
					code, out, stderr := runCLI(t, "", args...)
					if code != clerrors.ExitConfirmationRequired || out != "" {
						t.Fatalf("step 3 cli exit=%d want=%d stdout=%q stderr=%q", code, clerrors.ExitConfirmationRequired, out, stderr)
					}
					env, ok := errorEnvelope(stderr)
					if !ok || env.Reason != clerrors.CodeConfirmationRequired {
						t.Fatalf("step 3 cli envelope=%+v (ok=%v), want CONFIRMATION_REQUIRED", env, ok)
					}
					creates, _ := env.Details["creates"].([]any)
					price, _ := env.Details["floating_ip_monthly_rub"].(float64)
					if env.Details["status"] != "confirmation_required" || len(creates) != 1 || creates[0] != "floating_ip" || price <= 0 {
						t.Fatalf("step 3 cli details=%+v, want confirmation_required + creates=[floating_ip] + price>0", env.Details)
					}
				} else {
					mcpArgs := map[string]any{"plan_id": planID, "confirmed": true}
					if withVMID {
						mcpArgs["vm_id"] = vmUUID
					}
					raw := stdioRaw(t, servers.stdio, "deploy_apply", mcpArgs)
					reply, _ := roDecode(t, raw)
					got := parseObject(reply.text)
					creates, _ := got["creates"].([]any)
					price, _ := got["floating_ip_monthly_rub"].(float64)
					if !reply.isErr || got["status"] != "confirmation_required" || len(creates) != 1 || creates[0] != "floating_ip" || price <= 0 {
						t.Fatalf("step 3 mcp got isErr=%v %s, want confirmation_required + creates=[floating_ip] + price>0", reply.isErr, reply.text)
					}
				}

				mu.Lock()
				gotFIPs, gotSSH := fipCreates, sshCalls
				mu.Unlock()
				if gotFIPs != 0 || gotSSH != 0 {
					t.Fatalf("step 3 caused side effects: CreateFloatingIP=%d DialSSH=%d, want 0/0", gotFIPs, gotSSH)
				}
				if deployplan.Gone(dir, planID) {
					t.Fatalf("step 3 deleted plan %s before FIP reconfirmation", planID)
				}

				// 4. Re-confirmed call AFTER updated preview IS allowed to reserve FIP and complete.
				if surface == "cli-json" {
					t.Setenv("EVO_LANG", i18n.EN)
					i18n.SetLang(i18n.EN)
					newProcess()
					args := []string{"deploy", "apply", planID, "--yes", "--json"}
					if withVMID {
						args = append(args, "--vm-id", vmUUID)
					}
					code, out, stderr := runCLI(t, "", args...)
					if code != 0 {
						t.Fatalf("step 4 cli exit=%d stdout=%q stderr=%q", code, out, stderr)
					}
					got := parseObject(out)
					if got["status"] != "running" || got["floating_ip_id"] != fipNew {
						t.Fatalf("step 4 cli unexpected output: %s", out)
					}
				} else {
					mcpArgs := map[string]any{"plan_id": planID, "confirmed": true}
					if withVMID {
						mcpArgs["vm_id"] = vmUUID
					}
					raw := stdioRaw(t, servers.stdio, "deploy_apply", mcpArgs)
					reply, _ := roDecode(t, raw)
					got := parseObject(reply.text)
					if reply.isErr || got["status"] != "running" || got["floating_ip_id"] != fipNew {
						t.Fatalf("step 4 mcp got isErr=%v %s, want running with %s", reply.isErr, reply.text, fipNew)
					}
				}

				mu.Lock()
				gotFIPs, gotSSH = fipCreates, sshCalls
				mu.Unlock()
				if gotFIPs != 1 || gotSSH < 1 {
					t.Fatalf("step 4 CreateFloatingIP=%d DialSSH=%d, want 1/>=1", gotFIPs, gotSSH)
				}
			})
		}
	}
}

// Regression: all 6 MK8s HTTP 400 error body formats carrying
// synthetic secrets (message+token, Authorization: Bearer, token=/password=,
// kubeconfig client-key-data, {"detail":"...","token":"..."} without message,
// and malformed JSON with secret) must leak 0 secrets across CLI RU, CLI EN,
// CLI JSON, MCP stdio, and MCP --read-only while preserving HTTP 400 / API_ERROR.
func TestK8s_HTTP400SecretMaskingAllChannels(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	const (
		tokSec  = "mk8s-tok-canary-91827364"
		authSec = "mk8s-bearer-canary-56473829"
		pwdSec  = "mk8s-pass-canary-10293847"
		keySec  = "LS0tLS1CRUdJTi1NSzhTLUNMSUVOVC1LRVktOTk4ODc3NjY="
		certSec = "LS0tLS1CRUdJTi1NSzhTLUNFUlQtMTIzNDU2Nzg="
	)

	payloads := []struct {
		name  string
		body  string
		leaks []string
	}{
		{
			name:  "message_with_token",
			body:  `{"message":"cluster validation failed: token=` + tokSec + `"}`,
			leaks: []string{tokSec},
		},
		{
			name:  "authorization_bearer",
			body:  `{"message":"rejected header Authorization: Bearer ` + authSec + `"}`,
			leaks: []string{authSec},
		},
		{
			name:  "token_and_password_assign",
			body:  `{"message":"bad credentials token=` + tokSec + ` password=` + pwdSec + `"}`,
			leaks: []string{tokSec, pwdSec},
		},
		{
			name:  "kubeconfig_client_key_data",
			body:  `{"message":"invalid kubeconfig client-key-data: ` + keySec + ` client-certificate-data: ` + certSec + `"}`,
			leaks: []string{keySec, certSec},
		},
		{
			name:  "json_detail_and_token_without_message",
			body:  `{"detail":"cluster request rejected","token":"` + tokSec + `"}`,
			leaks: []string{tokSec},
		},
		{
			name:  "invalid_json_with_secret",
			body:  `{"detail":"broken json","token":"` + tokSec + `","client-key-data":"` + keySec + `"`,
			leaks: []string{tokSec, keySec},
		},
	}

	for _, tc := range payloads {
		t.Run(tc.name, func(t *testing.T) {
			for _, channel := range []string{"cli-ru", "cli-en", "cli-json", "mcp", "mcp-read-only"} {
				t.Run(channel, func(t *testing.T) {
					w, _ := withJSONWorld(t)
					world := w.rt.extra
					w.rt.extra = func(r *http.Request) (*http.Response, error) {
						if r.URL.Host == "mk8s.api.cloud.ru" {
							return consentJSON(http.StatusBadRequest, tc.body), nil
						}
						return world(r)
					}

					var outText string
					switch channel {
					case "cli-ru", "cli-en":
						lang := i18n.RU
						if channel == "cli-en" {
							lang = i18n.EN
						}
						t.Setenv("EVO_LANG", lang)
						i18n.SetLang(lang)
						newProcess()
						code, out, stderr := runCLI(t, "", "k8s", "list")
						if code != clerrors.ExitAPI {
							t.Fatalf("%s exit=%d want=%d stdout=%q stderr=%q", channel, code, clerrors.ExitAPI, out, stderr)
						}
						outText = out + "\n" + stderr

					case "cli-json":
						t.Setenv("EVO_LANG", i18n.EN)
						i18n.SetLang(i18n.EN)
						newProcess()
						code, out, stderr := runCLI(t, "", "k8s", "list", "--json")
						if code != clerrors.ExitAPI || out != "" {
							t.Fatalf("cli-json exit=%d want=%d stdout=%q stderr=%q", code, clerrors.ExitAPI, out, stderr)
						}
						env, ok := errorEnvelope(stderr)
						if !ok || env.Reason != clerrors.CodeAPIError {
							t.Fatalf("cli-json envelope=%+v (ok=%v), want API_ERROR", env, ok)
						}
						outText = stderr

					case "mcp", "mcp-read-only":
						i18n.SetLang(i18n.EN)
						srv := newParityServer()
						if channel == "mcp-read-only" {
							srv.SetReadOnly()
						}
						raw := stdioRaw(t, srv, "k8s_list", map[string]any{})
						reply, _ := roDecode(t, raw)
						got := parseObject(reply.text)
						if !reply.isErr || got["reason"] != clerrors.CodeAPIError {
							t.Fatalf("%s reply isErr=%v %s, want API_ERROR", channel, reply.isErr, reply.text)
						}
						outText = string(raw)
					}

					if !strings.Contains(outText, "400") {
						t.Errorf("%s lost HTTP 400 status in error:\n%s", channel, outText)
					}
					for _, leak := range tc.leaks {
						if strings.Contains(outText, leak) {
							t.Errorf("%s LEAKED secret %q in:\n%s", channel, leak, outText)
						}
					}
				})
			}
		})
	}
}

// unwrapJSONWorldCloud replaces jsonCloud/parityCloud's hardcoded
// ListVMsInProject with the underlying CloudRuAdapter so tests can serve
// GET /api/v1/vms directly via w.rt.extra.
func unwrapJSONWorldCloud(t *testing.T) {
	t.Helper()
	prev := toolEngine
	toolEngine = func(o map[string]any) (*engine.Engine, error) {
		e, err := prev(o)
		if err != nil {
			return nil, err
		}
		if jc, ok := e.Cloud.(jsonCloud); ok && jc.parityCloud.CloudAPI != nil {
			e.Cloud = jc.parityCloud.CloudAPI
		}
		return e, nil
	}
	t.Cleanup(func() { toolEngine = prev })
}

// Regression: requesting deploy_apply preview twice (confirmed=false)
// after local state is cleared — whether the initial continuation binding came
// from a CLI --dry-run preview or an MCP preview — must preserve the original
// vm_id, continue_existing_vm=true, creates=[], and plan.Continuation on disk;
// a subsequent confirmed apply when the VM is missing must refuse with
// VM_NOT_FOUND, 0 CreateVM, 0 CreateFloatingIP, 0 DialSSH, and keep the plan.
func TestDeployApply_RepeatedPreviewAfterStateClearPreservesContinuation(t *testing.T) {
	prevLang := i18n.Lang()
	prevWait := deployplan.SSHPortWait
	prevDial := deployplan.DialSSH
	deployplan.SSHPortWait = time.Millisecond
	t.Cleanup(func() {
		i18n.SetLang(prevLang)
		deployplan.SSHPortWait = prevWait
		deployplan.DialSSH = prevDial
	})

	const (
		planID  = "plan-0123456789a7"
		vmUUID  = "00000000-0000-4000-8000-00000000a701"
		fipUUID = "00000000-0000-4000-8000-00000000a702"
		ifaceID = "00000000-0000-4000-8000-00000000a703"
	)

	for _, initialSurface := range []string{"after-cli-preview", "after-mcp-preview"} {
		t.Run(initialSurface, func(t *testing.T) {
			var mu sync.Mutex
			vmExists := true
			vmCreates, fipCreates, sshCalls := 0, 0, 0
			deployplan.DialSSH = func(context.Context, string, time.Duration) error {
				mu.Lock()
				sshCalls++
				mu.Unlock()
				return nil
			}

			w, _ := withJSONWorld(t)
			unwrapJSONWorldCloud(t)
			dir := w.dir
			saveTestDeployPlan(t, dir, planID, time.Now().Add(time.Hour))
			sf := &state.File{
				Version: 1,
				Deployments: []state.DeploymentRecord{{
					ID:           vmUUID,
					VMID:         vmUUID,
					VMName:       "web-recovery",
					FloatingIPID: fipUUID,
					ProjectID:    pvProject,
					Status:       "provisioned",
					Source:       state.SourceDeployApply,
					PlanID:       planID,
				}},
			}
			if err := state.Write(state.DefaultPath(dir), sf); err != nil {
				t.Fatal(err)
			}

			world := w.rt.extra
			w.rt.extra = func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "compute.api.cloud.ru" {
					mu.Lock()
					exists := vmExists
					mu.Unlock()
					switch {
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms":
						if !exists {
							return consentJSON(http.StatusOK, `{"items":[]}`), nil
						}
						return consentJSON(http.StatusOK, `{"items":[{"id":"`+vmUUID+`","name":"web-recovery","state":"running","availability_zone":{"id":"`+pvZone+`"}}]}`), nil
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+vmUUID:
						if !exists {
							return consentJSON(http.StatusNotFound, `{"error":"not found"}`), nil
						}
						return consentJSON(http.StatusOK, `{"id":"`+vmUUID+`","name":"web-recovery","state":"running","availability_zone":{"id":"`+pvZone+`"},"interfaces":[{"id":"`+ifaceID+`","primary":true,"state":"created","floating_ip_id":"`+fipUUID+`","floating_ip":{"id":"`+fipUUID+`","ip_address":"203.0.113.71","state":"in_use"}}]}`), nil
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips/"+fipUUID:
						return consentJSON(http.StatusOK, `{"id":"`+fipUUID+`","ip_address":"203.0.113.71","state":"in_use","vm":{"id":"`+vmUUID+`"},"interface":{"id":"`+ifaceID+`"}}`), nil
					case r.Method == http.MethodPost && r.URL.Path == "/api/v1.1/vms":
						mu.Lock()
						vmCreates++
						mu.Unlock()
						return consentJSON(http.StatusCreated, `[{"id":"00000000-0000-4000-8000-00000000a799","name":"web-recovery","state":"running"}]`), nil
					case r.Method == http.MethodPost && r.URL.Path == "/api/v1/floating-ips":
						mu.Lock()
						fipCreates++
						mu.Unlock()
						return consentJSON(http.StatusCreated, `{"id":"00000000-0000-4000-8000-00000000a798","ip_address":"203.0.113.98","state":"in_use"}`), nil
					}
				}
				return world(r)
			}

			i18n.SetLang(i18n.EN)
			srv := newParityServer()

			// Step 1: initial continuation preview via CLI or MCP.
			if initialSurface == "after-cli-preview" {
				t.Setenv("EVO_LANG", i18n.EN)
				newProcess()
				code, out, stderr := runCLI(t, "", "deploy", "apply", planID, "--dry-run", "--json")
				if code != 0 {
					t.Fatalf("initial cli preview exit=%d out=%q err=%q", code, out, stderr)
				}
			} else {
				raw := stdioRaw(t, srv, "deploy_apply", map[string]any{"plan_id": planID, "confirmed": false})
				reply, _ := roDecode(t, raw)
				prev := parseObject(reply.text)
				creates, _ := prev["creates"].([]any)
				if prev["status"] != "confirmation_required" || prev["continue_existing_vm"] != true || prev["vm_id"] != vmUUID || len(creates) != 0 {
					t.Fatalf("initial mcp preview unexpected: %s", reply.text)
				}
			}

			// Step 2: clear local state.
			if err := state.Write(state.DefaultPath(dir), &state.File{Version: 1}); err != nil {
				t.Fatal(err)
			}

			// Step 3: request MCP preview twice after state clear -> must keep vm_id, continue_existing_vm, creates=[], and plan.Continuation on disk.
			for attempt := 1; attempt <= 2; attempt++ {
				raw := stdioRaw(t, srv, "deploy_apply", map[string]any{"plan_id": planID, "confirmed": false})
				reply, _ := roDecode(t, raw)
				prev := parseObject(reply.text)
				creates, _ := prev["creates"].([]any)
				if prev["status"] != "confirmation_required" || prev["continue_existing_vm"] != true || prev["vm_id"] != vmUUID || len(creates) != 0 || prev["floating_ip_id"] != fipUUID {
					t.Fatalf("%s preview #%d after state clear unexpected: %s", initialSurface, attempt, reply.text)
				}
				loaded, err := deployplan.Load(dir, planID, false)
				if err != nil {
					t.Fatalf("%s preview #%d load plan: %v", initialSurface, attempt, err)
				}
				if loaded.Continuation == nil || loaded.Continuation.VMID != vmUUID || loaded.Continuation.FloatingIPID != fipUUID ||
					loaded.Continuation.AllowCreateFIP == nil || *loaded.Continuation.AllowCreateFIP {
					t.Fatalf("%s preview #%d corrupted plan.Continuation = %+v", initialSurface, attempt, loaded.Continuation)
				}
			}

			// Step 4: delete VM in cloud and run confirmed apply -> VM_NOT_FOUND with 0 side effects and preserved plan.
			mu.Lock()
			vmExists = false
			mu.Unlock()
			raw := stdioRaw(t, srv, "deploy_apply", map[string]any{"plan_id": planID, "confirmed": true})
			reply, _ := roDecode(t, raw)
			got := parseObject(reply.text)
			if !reply.isErr || got["reason"] != clerrors.CodeVMNotFound {
				t.Fatalf("%s confirmed apply got isErr=%v %s, want VM_NOT_FOUND", initialSurface, reply.isErr, reply.text)
			}
			mu.Lock()
			gotVM, gotFIP, gotSSH := vmCreates, fipCreates, sshCalls
			mu.Unlock()
			if gotVM != 0 || gotFIP != 0 || gotSSH != 0 {
				t.Fatalf("%s side effects CreateVM=%d CreateFloatingIP=%d DialSSH=%d, want 0/0/0", initialSurface, gotVM, gotFIP, gotSSH)
			}
			if deployplan.Gone(dir, planID) {
				t.Fatalf("%s deleted plan %s on refused continuation", initialSurface, planID)
			}
		})
	}
}

type countingParityDeployer struct {
	parityDeployer
	onConnect func()
}

func (d countingParityDeployer) Connect(ctx context.Context, host string, port int, user string, key []byte, known string) error {
	if d.onConnect != nil {
		d.onConnect()
	}
	return d.parityDeployer.Connect(ctx, host, port, user, key, known)
}

// Regression: early interface conflict in deploy with populated VMIP must
// return top-level vm_id (marked in _untrusted), deployment.floating_ip_id,
// status=partial, API_ERROR, and 0 TCP 22 / 0 SSH in MCP, matching CLI JSON.
func TestDeploy_EarlyConflict_CLIAndMCPTopLevelVMID(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	const (
		vmUUID  = "00000000-0000-4000-8000-00000000b701"
		fipA    = "00000000-0000-4000-8000-00000000b70a"
		fipB    = "00000000-0000-4000-8000-00000000b70b"
		ifaceID = "00000000-0000-4000-8000-00000000b703"
		vmIP    = "203.0.113.73"
	)

	w, _ := withJSONWorld(t)
	unwrapJSONWorldCloud(t)
	dir := w.dir
	writeFile(t, dir+"/docker-compose.yml", "services:\n  web:\n    image: nginx:1.27\n    ports:\n      - \"80:80\"\n")
	sf := &state.File{
		Version: 1,
		Deployments: []state.DeploymentRecord{{
			ID:           "dep-early-conflict",
			VMID:         vmUUID,
			VMIP:         vmIP,
			FloatingIPID: fipA,
			VMName:       "evo-web",
			ProjectID:    pvProject,
			Region:       pvZone,
			SSHUser:      "user1",
			Status:       "running",
			ComposeHash:  "old-hash",
		}},
	}
	if err := state.Write(state.DefaultPath(dir), sf); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	tcpProbes := 0
	sshConnects := 0
	prevEngine := toolEngine
	toolEngine = func(o map[string]any) (*engine.Engine, error) {
		e, err := prevEngine(o)
		if err != nil {
			return nil, err
		}
		e.SSHDial = func(_ context.Context, _ string) error {
			mu.Lock()
			tcpProbes++
			mu.Unlock()
			return nil
		}
		e.Deployer = countingParityDeployer{onConnect: func() {
			mu.Lock()
			sshConnects++
			mu.Unlock()
		}}
		return e, nil
	}
	t.Cleanup(func() { toolEngine = prevEngine })

	world := w.rt.extra
	w.rt.extra = func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "compute.api.cloud.ru" && r.Method == http.MethodGet {
			switch r.URL.Path {
			case "/api/v1/vms/" + vmUUID:
				// Conflicting flat floating_ip_id vs nested floating_ip.id.
				return consentJSON(http.StatusOK, `{"id":"`+vmUUID+`","name":"evo-web","state":"running","interfaces":[{"id":"`+ifaceID+`","primary":true,"state":"created","floating_ip_id":"`+fipB+`","floating_ip":{"id":"`+fipA+`","ip_address":"`+vmIP+`","state":"in_use"}}]}`), nil
			case "/api/v1/floating-ips/" + fipA:
				return consentJSON(http.StatusOK, `{"id":"`+fipA+`","ip_address":"`+vmIP+`","state":"in_use","vm":{"id":"`+vmUUID+`"},"interface":{"id":"`+ifaceID+`"}}`), nil
			}
		}
		return world(r)
	}

	// CLI --yes --json
	t.Setenv("EVO_LANG", i18n.EN)
	i18n.SetLang(i18n.EN)
	newProcess()
	code, stdout, stderr := runCLI(t, "", "deploy", "--yes", "--json")
	if code != clerrors.ExitAPI || stdout != "" {
		t.Fatalf("CLI exit=%d want=%d stdout=%q stderr=%q", code, clerrors.ExitAPI, stdout, stderr)
	}
	env, ok := errorEnvelope(stderr)
	if !ok || env.Reason != clerrors.CodeAPIError || env.Details["status"] != "partial" ||
		env.Details["vm_id"] != vmUUID || env.Details["floating_ip_id"] != fipA {
		t.Fatalf("CLI envelope = %+v (ok=%v), want API_ERROR + partial + vm_id=%s + floating_ip_id=%s", env, ok, vmUUID, fipA)
	}

	// MCP deploy (both unconfirmed preview and confirmed apply)
	srv := newParityServer()
	for _, confirmed := range []bool{false, true} {
		raw := stdioRaw(t, srv, "deploy", map[string]any{"confirmed": confirmed})
		reply, _ := roDecode(t, raw)
		got := parseObject(reply.text)
		if !reply.isErr || got["reason"] != clerrors.CodeAPIError || got["status"] != "partial" {
			t.Fatalf("MCP confirmed=%v got isErr=%v %s, want API_ERROR + status=partial", confirmed, reply.isErr, reply.text)
		}
		if got["vm_id"] != vmUUID {
			t.Fatalf("MCP confirmed=%v missing or wrong top-level vm_id=%v, want %s\nfull: %s", confirmed, got["vm_id"], vmUUID, reply.text)
		}
		depObj, _ := got["deployment"].(map[string]any)
		if depObj == nil || depObj["floating_ip_id"] != fipA || depObj["vm_id"] != vmUUID {
			t.Fatalf("MCP confirmed=%v deployment=%+v, want vm_id=%s floating_ip_id=%s", confirmed, depObj, vmUUID, fipA)
		}
		untrusted, _ := got["_untrusted"].([]any)
		hasVMIDUntrusted := false
		for _, f := range untrusted {
			if f == "vm_id" {
				hasVMIDUntrusted = true
				break
			}
		}
		if !hasVMIDUntrusted {
			t.Fatalf("MCP confirmed=%v _untrusted=%v must include vm_id", confirmed, untrusted)
		}
	}

	mu.Lock()
	gotProbes, gotSSH := tcpProbes, sshConnects
	mu.Unlock()
	if gotProbes != 0 || gotSSH != 0 {
		t.Fatalf("side effects TCP22=%d SSH=%d, want 0/0", gotProbes, gotSSH)
	}
}

// Regression: clearing usable VMIP on confirmation failure (partial) must
// preserve the expected VMIP separately across process/registry restarts so
// TWO consecutive confirmed retries of BOTH deploy_apply and deploy against a
// persistent 127.0.0.1 vs 127.0.0.2 mismatch BOTH return API_ERROR with 0
// TCP 22 / SSH probes.
func TestConsecutiveConfirmedRetriesPreserveExpectedVMIPMismatch(t *testing.T) {
	prevLang := i18n.Lang()
	prevWait := deployplan.SSHPortWait
	prevDial := deployplan.DialSSH
	deployplan.SSHPortWait = time.Millisecond
	t.Cleanup(func() {
		i18n.SetLang(prevLang)
		deployplan.SSHPortWait = prevWait
		deployplan.DialSSH = prevDial
	})

	const (
		planID  = "plan-0123456789c3"
		vmUUID  = "00000000-0000-4000-8000-00000000c301"
		fipUUID = "00000000-0000-4000-8000-00000000c302"
		ifaceID = "00000000-0000-4000-8000-00000000c303"
		wantIP  = "127.0.0.1"
		cloudIP = "127.0.0.2"
	)

	t.Run("deploy_apply_cli_and_mcp_two_consecutive_confirmed_retries", func(t *testing.T) {
		for _, surface := range []string{"cli", "mcp"} {
			t.Run(surface, func(t *testing.T) {
				var mu sync.Mutex
				tcpProbes := 0
				deployplan.DialSSH = func(context.Context, string, time.Duration) error {
					mu.Lock()
					tcpProbes++
					mu.Unlock()
					return nil
				}

				w, _ := withJSONWorld(t)
				unwrapJSONWorldCloud(t)
				dir := w.dir
				saveTestDeployPlan(t, dir, planID, time.Now().Add(time.Hour))
				sf := &state.File{Version: state.CurrentVersion}
				sf.UpsertDeployment(state.DeploymentRecord{
					ID:           vmUUID,
					VMID:         vmUUID,
					VMName:       "web-recovery",
					VMIP:         wantIP,
					FloatingIPID: fipUUID,
					ProjectID:    pvProject,
					Region:       pvZone,
					SSHUser:      "user1",
					Status:       "provisioned",
					Source:       state.SourceDeployApply,
					PlanID:       planID,
				})
				if err := state.Write(state.DefaultPath(dir), sf); err != nil {
					t.Fatal(err)
				}

				world := w.rt.extra
				w.rt.extra = func(r *http.Request) (*http.Response, error) {
					if r.URL.Host == "compute.api.cloud.ru" && r.Method == http.MethodGet {
						switch r.URL.Path {
						case "/api/v1/vms":
							return consentJSON(http.StatusOK, `{"items":[{"id":"`+vmUUID+`","name":"web-recovery","state":"running","availability_zone":{"id":"`+pvZone+`"}}]}`), nil
						case "/api/v1/vms/" + vmUUID:
							return consentJSON(http.StatusOK, `{"id":"`+vmUUID+`","name":"web-recovery","state":"running","availability_zone":{"id":"`+pvZone+`"},"interfaces":[{"id":"`+ifaceID+`","primary":true,"state":"created","floating_ip_id":"`+fipUUID+`","floating_ip":{"id":"`+fipUUID+`","ip_address":"`+cloudIP+`","state":"in_use"}}]}`), nil
						case "/api/v1/floating-ips/" + fipUUID:
							return consentJSON(http.StatusOK, `{"id":"`+fipUUID+`","ip_address":"`+cloudIP+`","state":"in_use","vm":{"id":"`+vmUUID+`"},"interface":{"id":"`+ifaceID+`"}}`), nil
						}
					}
					return world(r)
				}

				for attempt := 1; attempt <= 2; attempt++ {
					if surface == "cli" {
						t.Setenv("EVO_LANG", i18n.EN)
						i18n.SetLang(i18n.EN)
						newProcess()
						code, stdout, stderr := runCLI(t, "", "deploy", "apply", planID, "--yes", "--json")
						if code != clerrors.ExitAPI || stdout != "" {
							t.Fatalf("CLI attempt %d: exit=%d want=%d stdout=%q stderr=%q", attempt, code, clerrors.ExitAPI, stdout, stderr)
						}
						env, ok := errorEnvelope(stderr)
						if !ok || env.Reason != clerrors.CodeAPIError {
							t.Fatalf("CLI attempt %d: envelope=%+v (ok=%v), want API_ERROR", attempt, env, ok)
						}
					} else {
						// Fresh MCP server per attempt simulates process/registry restart.
						srv := newParityServer()
						raw := stdioRaw(t, srv, "deploy_apply", map[string]any{"plan_id": planID, "confirmed": true})
						reply, _ := roDecode(t, raw)
						got := parseObject(reply.text)
						if !reply.isErr || got["reason"] != clerrors.CodeAPIError {
							t.Fatalf("MCP attempt %d: isErr=%v %s, want API_ERROR", attempt, reply.isErr, reply.text)
						}
					}
					after, rerr := state.Read(state.DefaultPath(dir))
					if rerr != nil {
						t.Fatalf("read state after attempt %d: %v", attempt, rerr)
					}
					rec := after.FindDeployment(vmUUID)
					if rec == nil || rec.VMIP != "" || rec.ExpectedVMIP != wantIP || !rec.FloatingIPUnconfirmed {
						t.Fatalf("state after attempt %d = %+v, want VMIP=\"\" ExpectedVMIP=%q FloatingIPUnconfirmed=true", attempt, rec, wantIP)
					}
				}
				mu.Lock()
				gotProbes := tcpProbes
				mu.Unlock()
				if gotProbes != 0 {
					t.Fatalf("%s deploy_apply dialed TCP 22 %d times, want 0", surface, gotProbes)
				}
			})
		}
	})

	t.Run("deploy_cli_and_mcp_two_consecutive_confirmed_retries", func(t *testing.T) {
		for _, surface := range []string{"cli", "mcp"} {
			t.Run(surface, func(t *testing.T) {
				var mu sync.Mutex
				tcpProbes := 0
				sshConnects := 0

				w, _ := withJSONWorld(t)
				unwrapJSONWorldCloud(t)
				dir := w.dir
				writeFile(t, dir+"/docker-compose.yml", "services:\n  web:\n    image: nginx:1.27\n    ports:\n      - \"80:80\"\n")

				prevEngine := toolEngine
				toolEngine = func(o map[string]any) (*engine.Engine, error) {
					e, err := prevEngine(o)
					if err != nil {
						return nil, err
					}
					e.SSHDial = func(_ context.Context, _ string) error {
						mu.Lock()
						tcpProbes++
						mu.Unlock()
						return nil
					}
					e.Deployer = countingParityDeployer{onConnect: func() {
						mu.Lock()
						sshConnects++
						mu.Unlock()
					}}
					return e, nil
				}
				t.Cleanup(func() { toolEngine = prevEngine })

				sf := &state.File{Version: state.CurrentVersion}
				sf.UpsertDeployment(state.DeploymentRecord{
					ID:           vmUUID,
					VMID:         vmUUID,
					VMName:       "evo-web",
					VMIP:         wantIP,
					FloatingIPID: fipUUID,
					ProjectID:    pvProject,
					Region:       pvZone,
					SSHUser:      "ubuntu",
					Status:       "provisioned",
					ComposePath:  dir + "/docker-compose.yml",
					ComposeHash:  "old-hash",
				})
				if err := state.Write(state.DefaultPath(dir), sf); err != nil {
					t.Fatal(err)
				}

				world := w.rt.extra
				w.rt.extra = func(r *http.Request) (*http.Response, error) {
					if r.URL.Host == "compute.api.cloud.ru" && r.Method == http.MethodGet {
						switch r.URL.Path {
						case "/api/v1/vms/" + vmUUID:
							return consentJSON(http.StatusOK, `{"id":"`+vmUUID+`","name":"evo-web","state":"running","interfaces":[{"id":"`+ifaceID+`","primary":true,"state":"created","floating_ip_id":"`+fipUUID+`","floating_ip":{"id":"`+fipUUID+`","ip_address":"`+cloudIP+`","state":"in_use"}}]}`), nil
						case "/api/v1/floating-ips/" + fipUUID:
							return consentJSON(http.StatusOK, `{"id":"`+fipUUID+`","ip_address":"`+cloudIP+`","state":"in_use","vm":{"id":"`+vmUUID+`"},"interface":{"id":"`+ifaceID+`"}}`), nil
						}
					}
					return world(r)
				}

				for attempt := 1; attempt <= 2; attempt++ {
					if surface == "cli" {
						t.Setenv("EVO_LANG", i18n.EN)
						i18n.SetLang(i18n.EN)
						newProcess()
						code, stdout, stderr := runCLI(t, "", "deploy", "--yes", "--json")
						if code != clerrors.ExitAPI || stdout != "" {
							t.Fatalf("CLI deploy attempt %d: exit=%d want=%d stdout=%q stderr=%q", attempt, code, clerrors.ExitAPI, stdout, stderr)
						}
						env, ok := errorEnvelope(stderr)
						if !ok || env.Reason != clerrors.CodeAPIError {
							t.Fatalf("CLI deploy attempt %d: envelope=%+v (ok=%v), want API_ERROR", attempt, env, ok)
						}
					} else {
						srv := newParityServer()
						raw := stdioRaw(t, srv, "deploy", map[string]any{"confirmed": true})
						reply, _ := roDecode(t, raw)
						got := parseObject(reply.text)
						if !reply.isErr || got["reason"] != clerrors.CodeAPIError {
							t.Fatalf("MCP deploy attempt %d: isErr=%v %s, want API_ERROR", attempt, reply.isErr, reply.text)
						}
					}
					after, rerr := state.Read(state.DefaultPath(dir))
					if rerr != nil {
						t.Fatalf("read state after deploy attempt %d: %v", attempt, rerr)
					}
					rec := after.FindDeployment(vmUUID)
					if surface == "cli" {
						if rec == nil || rec.VMIP != "" || rec.ExpectedVMIP != wantIP || !rec.FloatingIPUnconfirmed {
							t.Fatalf("CLI state after deploy attempt %d = %+v, want VMIP=\"\" ExpectedVMIP=%q FloatingIPUnconfirmed=true", attempt, rec, wantIP)
						}
					} else if rec == nil || (rec.VMIP != wantIP && rec.ExpectedVMIP != wantIP) {
						t.Fatalf("MCP state after deploy attempt %d = %+v, want wantIP=%q preserved", attempt, rec, wantIP)
					}
				}
				// Cross-surface check: after state has VMIP="" + ExpectedVMIP=wantIP
				// (as left by a partial deploy), a restarted MCP server must still
				// refuse confirmed deploy with API_ERROR and 0 probes.
				if surface == "cli" {
					srv := newParityServer()
					raw := stdioRaw(t, srv, "deploy", map[string]any{"confirmed": true})
					reply, _ := roDecode(t, raw)
					got := parseObject(reply.text)
					if !reply.isErr || got["reason"] != clerrors.CodeAPIError {
						t.Fatalf("MCP deploy after CLI partial state: isErr=%v %s, want API_ERROR", reply.isErr, reply.text)
					}
				}
				mu.Lock()
				gotProbes, gotSSH := tcpProbes, sshConnects
				mu.Unlock()
				if gotProbes != 0 || gotSSH != 0 {
					t.Fatalf("%s deploy side effects TCP22=%d SSH=%d, want 0/0", surface, gotProbes, gotSSH)
				}
			})
		}
	})
}

// Regression: ordinary deploy must NOT be blocked by a saved plan that only
// showed a continuation preview (CreatedByPlan=false) or has expired, while a
// non-expired plan with confirmed VM creation (CreatedByPlan=true) still blocks
// duplicate creation after state.json is deleted.
func TestSavedPlanDuplicateGuard_PreviewOnlyAndExpiredDoNotBlockDeploy(t *testing.T) {
	const (
		planPreview   = "plan-0123456789d1"
		planExpired   = "plan-0123456789d2"
		planConfirmed = "plan-0123456789d3"
		existingVM    = "00000000-0000-4000-8000-00000000d601"
		createdVM     = "00000000-0000-4000-8000-00000000d602"
		ifaceID       = "00000000-0000-4000-8000-00000000d603"
	)

	t.Run("preview_only_continuation_declined_does_not_block_ordinary_deploy", func(t *testing.T) {
		w, _ := withJSONWorld(t)
		unwrapJSONWorldCloud(t)
		dir := w.dir
		writeFile(t, dir+"/docker-compose.yml", "services:\n  web:\n    image: nginx:1.27\n    ports:\n      - \"80:80\"\n")
		saveTestDeployPlan(t, dir, planPreview, time.Now().Add(time.Hour))

		world := w.rt.extra
		w.rt.extra = func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "compute.api.cloud.ru" && r.Method == http.MethodGet {
				switch r.URL.Path {
				case "/api/v1/vms":
					return consentJSON(http.StatusOK, `{"items":[{"id":"`+existingVM+`","name":"web-recovery","state":"running","availability_zone":{"id":"`+pvZone+`"}}]}`), nil
				case "/api/v1/vms/" + existingVM:
					return consentJSON(http.StatusOK, `{"id":"`+existingVM+`","name":"web-recovery","state":"running","availability_zone":{"id":"`+pvZone+`"},"interfaces":[{"id":"`+ifaceID+`","primary":true,"state":"created"}]}`), nil
				case "/api/v1/availability-zones":
					return consentJSON(http.StatusOK, `{"items":[{"id":"`+pvZone+`","name":"ru.AZ-1"}],"total":1,"offset":0}`), nil
				case "/api/v1/flavors":
					return consentJSON(http.StatusOK, `{"items":[{"id":"flav-1","name":"low-1-1","cpu":1,"ram":1,"availability_zones":[{"id":"`+pvZone+`"}]}],"total":1,"offset":0}`), nil
				case "/api/v1/images":
					return consentJSON(http.StatusOK, `{"items":[{"id":"00000000-0000-0000-0000-0000000000c3","name":"ubuntu-24.04","display_name":"Ubuntu 24.04","state":"active","availability_zones":[{"id":"`+pvZone+`"}]}],"total":1,"offset":0}`), nil
				case "/api/v1/images/00000000-0000-0000-0000-0000000000c3":
					return consentJSON(http.StatusOK, `{"id":"00000000-0000-0000-0000-0000000000c3","name":"ubuntu-24.04","display_name":"Ubuntu 24.04","state":"active","availability_zones":[{"id":"`+pvZone+`"}],"image_metadata":[{"name":"name","required":true},{"name":"public_key","required":true}]}`), nil
				case "/api/v1/subnets":
					return consentJSON(http.StatusOK, `{"items":[{"id":"sub-1","name":"default","availability_zone":{"id":"`+pvZone+`"}}],"total":1,"offset":0}`), nil
				case "/api/v1/security-groups":
					return consentJSON(http.StatusOK, `{"items":[{"id":"sg-1","name":"default","is_default":true,"availability_zone":{"id":"`+pvZone+`"}}],"total":1,"offset":0}`), nil
				case "/api/v1/security-groups/sg-1/rules":
					return consentJSON(http.StatusOK, `{"items":[],"total":0,"offset":0}`), nil
				case "/api/v1/disk-types":
					return consentJSON(http.StatusOK, `{"items":[{"id":"dt-1","name":"ssd","availability_zones":[{"id":"`+pvZone+`"}]}],"total":1,"offset":0}`), nil
				}
			}
			if r.URL.Host == "compute.api.cloud.ru" && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/price-calculation") {
				return consentJSON(http.StatusOK, `{"price_per_month":100,"currency":"RUB"}`), nil
			}
			return world(r)
		}

		// Show continuation preview for existingVM and decline applying.
		srv := newParityServer()
		raw := stdioRaw(t, srv, "deploy_apply", map[string]any{"plan_id": planPreview, "vm_id": existingVM, "confirmed": false})
		reply, _ := roDecode(t, raw)
		got := parseObject(reply.text)
		if !reply.isErr || got["status"] != "confirmation_required" || got["vm_id"] != existingVM {
			t.Fatalf("continuation preview = (isErr=%v, %s), want confirmation_required for %s", reply.isErr, reply.text, existingVM)
		}
		// Plan on disk has CreatedByPlan=false.
		diskPlan, err := deployplan.Load(dir, planPreview)
		if err != nil {
			t.Fatalf("load plan: %v", err)
		}
		if _, _, ok := diskPlan.ConfirmedCreatedVM(); ok {
			t.Fatalf("preview-only plan unexpectedly gained ConfirmedCreatedVM: %+v", diskPlan)
		}

		// Ordinary deploy preview must NOT be blocked by the preview-only plan.
		t.Setenv("EVO_LANG", i18n.EN)
		i18n.SetLang(i18n.EN)
		newProcess()
		code, stdout, stderr := runCLI(t, "", "deploy", "--dry-run", "--json")
		if code != 0 {
			t.Fatalf("ordinary deploy --dry-run blocked by preview-only plan: exit=%d stdout=%q stderr=%q", code, stdout, stderr)
		}
	})

	t.Run("expired_plan_does_not_block_ordinary_deploy", func(t *testing.T) {
		w, _ := withJSONWorld(t)
		unwrapJSONWorldCloud(t)
		dir := w.dir
		writeFile(t, dir+"/docker-compose.yml", "services:\n  web:\n    image: nginx:1.27\n    ports:\n      - \"80:80\"\n")
		saveTestDeployPlan(t, dir, planExpired, time.Now().Add(-time.Hour))
		p := &deployplan.Plan{}
		rawBytes, err := os.ReadFile(filepath.Join(dir, ".evo", "plans", planExpired+".json"))
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(rawBytes, p); err != nil {
			t.Fatal(err)
		}
		p.CreatedVM = &deployplan.CreatedVMBinding{VMID: createdVM}
		p.Continuation = &deployplan.ContinuationBinding{VMID: createdVM, CreatedByPlan: true}
		if err := deployplan.Save(dir, p); err != nil {
			t.Fatal(err)
		}

		world := w.rt.extra
		w.rt.extra = func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "compute.api.cloud.ru" && r.Method == http.MethodGet {
				switch r.URL.Path {
				case "/api/v1/vms":
					return consentJSON(http.StatusOK, `{"items":[]}`), nil
				case "/api/v1/vms/" + createdVM:
					return consentJSON(http.StatusOK, `{"id":"`+createdVM+`","name":"web-recovery","state":"running","availability_zone":{"id":"`+pvZone+`"}}`), nil
				case "/api/v1/availability-zones":
					return consentJSON(http.StatusOK, `{"items":[{"id":"`+pvZone+`","name":"ru.AZ-1"}],"total":1,"offset":0}`), nil
				case "/api/v1/flavors":
					return consentJSON(http.StatusOK, `{"items":[{"id":"flav-1","name":"low-1-1","cpu":1,"ram":1,"availability_zones":[{"id":"`+pvZone+`"}]}],"total":1,"offset":0}`), nil
				case "/api/v1/images":
					return consentJSON(http.StatusOK, `{"items":[{"id":"00000000-0000-0000-0000-0000000000c3","name":"ubuntu-24.04","display_name":"Ubuntu 24.04","state":"active","availability_zones":[{"id":"`+pvZone+`"}]}],"total":1,"offset":0}`), nil
				case "/api/v1/images/00000000-0000-0000-0000-0000000000c3":
					return consentJSON(http.StatusOK, `{"id":"00000000-0000-0000-0000-0000000000c3","name":"ubuntu-24.04","display_name":"Ubuntu 24.04","state":"active","availability_zones":[{"id":"`+pvZone+`"}],"image_metadata":[{"name":"name","required":true},{"name":"public_key","required":true}]}`), nil
				case "/api/v1/subnets":
					return consentJSON(http.StatusOK, `{"items":[{"id":"sub-1","name":"default","availability_zone":{"id":"`+pvZone+`"}}],"total":1,"offset":0}`), nil
				case "/api/v1/security-groups":
					return consentJSON(http.StatusOK, `{"items":[{"id":"sg-1","name":"default","is_default":true,"availability_zone":{"id":"`+pvZone+`"}}],"total":1,"offset":0}`), nil
				case "/api/v1/security-groups/sg-1/rules":
					return consentJSON(http.StatusOK, `{"items":[],"total":0,"offset":0}`), nil
				case "/api/v1/disk-types":
					return consentJSON(http.StatusOK, `{"items":[{"id":"dt-1","name":"ssd","availability_zones":[{"id":"`+pvZone+`"}]}],"total":1,"offset":0}`), nil
				}
			}
			if r.URL.Host == "compute.api.cloud.ru" && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/price-calculation") {
				return consentJSON(http.StatusOK, `{"price_per_month":100,"currency":"RUB"}`), nil
			}
			return world(r)
		}

		t.Setenv("EVO_LANG", i18n.EN)
		i18n.SetLang(i18n.EN)
		newProcess()
		code, stdout, stderr := runCLI(t, "", "deploy", "--dry-run", "--json")
		if code != 0 {
			t.Fatalf("ordinary deploy --dry-run blocked by expired plan: exit=%d stdout=%q stderr=%q", code, stdout, stderr)
		}
	})

	t.Run("confirmed_created_vm_still_blocks_ordinary_deploy_after_state_removal", func(t *testing.T) {
		w, _ := withJSONWorld(t)
		unwrapJSONWorldCloud(t)
		dir := w.dir
		writeFile(t, dir+"/docker-compose.yml", "services:\n  web:\n    image: nginx:1.27\n    ports:\n      - \"80:80\"\n")
		saveTestDeployPlan(t, dir, planConfirmed, time.Now().Add(time.Hour))
		p, err := deployplan.Load(dir, planConfirmed)
		if err != nil {
			t.Fatal(err)
		}
		p.CreatedVM = &deployplan.CreatedVMBinding{VMID: createdVM}
		p.Continuation = &deployplan.ContinuationBinding{VMID: createdVM, CreatedByPlan: true}
		if err := deployplan.Save(dir, p); err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(state.DefaultPath(dir))

		world := w.rt.extra
		w.rt.extra = func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "compute.api.cloud.ru" && r.Method == http.MethodGet {
				switch r.URL.Path {
				case "/api/v1/vms":
					return consentJSON(http.StatusOK, `{"items":[]}`), nil
				case "/api/v1/vms/" + createdVM:
					return consentJSON(http.StatusOK, `{"id":"`+createdVM+`","name":"web-recovery","state":"running","availability_zone":{"id":"`+pvZone+`"}}`), nil
				case "/api/v1/availability-zones":
					return consentJSON(http.StatusOK, `{"items":[{"id":"`+pvZone+`","name":"ru.AZ-1"}],"total":1,"offset":0}`), nil
				case "/api/v1/flavors":
					return consentJSON(http.StatusOK, `{"items":[{"id":"flav-1","name":"low-1-1","cpu":1,"ram":1,"availability_zones":[{"id":"`+pvZone+`"}]}],"total":1,"offset":0}`), nil
				case "/api/v1/images":
					return consentJSON(http.StatusOK, `{"items":[{"id":"00000000-0000-0000-0000-0000000000c3","name":"ubuntu-24.04","display_name":"Ubuntu 24.04","state":"active","availability_zones":[{"id":"`+pvZone+`"}]}],"total":1,"offset":0}`), nil
				case "/api/v1/images/00000000-0000-0000-0000-0000000000c3":
					return consentJSON(http.StatusOK, `{"id":"00000000-0000-0000-0000-0000000000c3","name":"ubuntu-24.04","display_name":"Ubuntu 24.04","state":"active","availability_zones":[{"id":"`+pvZone+`"}],"image_metadata":[{"name":"name","required":true},{"name":"public_key","required":true}]}`), nil
				case "/api/v1/subnets":
					return consentJSON(http.StatusOK, `{"items":[{"id":"sub-1","name":"default","availability_zone":{"id":"`+pvZone+`"}}],"total":1,"offset":0}`), nil
				case "/api/v1/security-groups":
					return consentJSON(http.StatusOK, `{"items":[{"id":"sg-1","name":"default","is_default":true,"availability_zone":{"id":"`+pvZone+`"}}],"total":1,"offset":0}`), nil
				case "/api/v1/security-groups/sg-1/rules":
					return consentJSON(http.StatusOK, `{"items":[],"total":0,"offset":0}`), nil
				case "/api/v1/disk-types":
					return consentJSON(http.StatusOK, `{"items":[{"id":"dt-1","name":"ssd","availability_zones":[{"id":"`+pvZone+`"}]}],"total":1,"offset":0}`), nil
				}
			}
			if r.URL.Host == "compute.api.cloud.ru" && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/price-calculation") {
				return consentJSON(http.StatusOK, `{"price_per_month":100,"currency":"RUB"}`), nil
			}
			return world(r)
		}

		t.Setenv("EVO_LANG", i18n.EN)
		i18n.SetLang(i18n.EN)
		newProcess()
		code, stdout, stderr := runCLI(t, "", "deploy", "--dry-run", "--json")
		if code != clerrors.ExitGeneral || stdout != "" {
			t.Fatalf("confirmed created VM must still block deploy: exit=%d stdout=%q stderr=%q", code, stdout, stderr)
		}
		env, ok := errorEnvelope(stderr)
		if !ok || env.Reason != clerrors.CodeUsage {
			t.Fatalf("envelope = %+v (ok=%v), want USAGE", env, ok)
		}
	})
}

// Standalone fip_attach (CLI and MCP) must enforce the same ConfirmedOnVM
// contract on both non-empty PUT 200 and empty PUT 204 (via control GET):
// only active/in_use cards with matching FIP ID and confirmed VM/interface
// ownership return status=attached; incomplete PUT 200 bodies perform a
// control GET, and all unconfirmed/contradictory states return API_ERROR.
func TestFIPAttach_PUT200AndPUT204_ConfirmedOnVMCLIAndMCP(t *testing.T) {
	const (
		vmUUID    = "00000000-0000-4000-8000-00000000f801"
		otherVM   = "00000000-0000-4000-8000-00000000f899"
		fipUUID   = "00000000-0000-4000-8000-00000000f802"
		otherFIP  = "00000000-0000-4000-8000-00000000f888"
		ifaceUUID = "00000000-0000-4000-8000-00000000f803"
	)

	cases := []struct {
		name           string
		cardBody       string
		controlGetBody string // optional override for post-PUT control GET
		wantErr        bool
		wantControlGet bool // for PUT 200: whether an incomplete body must trigger a control GET
	}{
		{
			name:     "confirmed_in_use",
			cardBody: `{"id":"` + fipUUID + `","name":"fip-web","ip_address":"203.0.113.88","state":"in_use","vm":{"id":"` + vmUUID + `"},"interface":{"id":"` + ifaceUUID + `"}}`,
			wantErr:  false,
		},
		{
			name:     "confirmed_active",
			cardBody: `{"id":"` + fipUUID + `","name":"fip-web","ip_address":"203.0.113.88","state":"active","vm":{"id":"` + vmUUID + `"},"interface":{"id":"` + ifaceUUID + `"}}`,
			wantErr:  false,
		},
		{
			name:           "incomplete_put200_no_owner_confirmed_by_get",
			cardBody:       `{"id":"` + fipUUID + `","name":"fip-web","ip_address":"203.0.113.88","state":"in_use"}`,
			controlGetBody: `{"id":"` + fipUUID + `","name":"fip-web","ip_address":"203.0.113.88","state":"in_use","vm":{"id":"` + vmUUID + `"},"interface":{"id":"` + ifaceUUID + `"}}`,
			wantErr:        false,
			wantControlGet: true,
		},
		{
			name:           "no_confirmed_owner",
			cardBody:       `{"id":"` + fipUUID + `","name":"fip-web","ip_address":"203.0.113.88","state":"in_use"}`,
			wantErr:        true,
			wantControlGet: true,
		},
		{
			name:     "unconfirmed_creating",
			cardBody: `{"id":"` + fipUUID + `","name":"fip-web","ip_address":"203.0.113.88","state":"creating","vm":{"id":"` + vmUUID + `"},"interface":{"id":"` + ifaceUUID + `"}}`,
			wantErr:  true,
		},
		{
			name:     "unconfirmed_attaching",
			cardBody: `{"id":"` + fipUUID + `","name":"fip-web","ip_address":"203.0.113.88","state":"attaching","vm":{"id":"` + vmUUID + `"},"interface":{"id":"` + ifaceUUID + `"}}`,
			wantErr:  true,
		},
		{
			name:     "unconfirmed_down",
			cardBody: `{"id":"` + fipUUID + `","name":"fip-web","ip_address":"203.0.113.88","state":"down","vm":{"id":"` + vmUUID + `"},"interface":{"id":"` + ifaceUUID + `"}}`,
			wantErr:  true,
		},
		{
			name:     "contradictory_error",
			cardBody: `{"id":"` + fipUUID + `","name":"fip-web","ip_address":"203.0.113.88","state":"error","vm":{"id":"` + vmUUID + `"},"interface":{"id":"` + ifaceUUID + `"}}`,
			wantErr:  true,
		},
		{
			name:     "contradictory_unknown",
			cardBody: `{"id":"` + fipUUID + `","name":"fip-web","ip_address":"203.0.113.88","state":"unknown","vm":{"id":"` + vmUUID + `"},"interface":{"id":"` + ifaceUUID + `"}}`,
			wantErr:  true,
		},
		{
			name:           "contradictory_empty_state",
			cardBody:       `{"id":"` + fipUUID + `","name":"fip-web","ip_address":"203.0.113.88","state":"","vm":{"id":"` + vmUUID + `"},"interface":{"id":"` + ifaceUUID + `"}}`,
			wantErr:        true,
			wantControlGet: true,
		},
		{
			name:     "contradictory_deleted",
			cardBody: `{"id":"` + fipUUID + `","name":"fip-web","ip_address":"203.0.113.88","state":"deleted","vm":{"id":"` + vmUUID + `"},"interface":{"id":"` + ifaceUUID + `"}}`,
			wantErr:  true,
		},
		{
			name:           "contradictory_omits_id",
			cardBody:       `{"name":"fip-web","ip_address":"203.0.113.88","state":"in_use","vm":{"id":"` + vmUUID + `"},"interface":{"id":"` + ifaceUUID + `"}}`,
			wantErr:        true,
			wantControlGet: true,
		},
		{
			name:     "contradictory_still_available",
			cardBody: `{"id":"` + fipUUID + `","name":"fip-web","ip_address":"203.0.113.88","state":"available"}`,
			wantErr:  true,
		},
		{
			name:     "contradictory_bound_to_other_vm",
			cardBody: `{"id":"` + fipUUID + `","name":"fip-web","ip_address":"203.0.113.88","state":"in_use","vm":{"id":"` + otherVM + `"}}`,
			wantErr:  true,
		},
		{
			name:     "contradictory_mismatched_id",
			cardBody: `{"id":"` + otherFIP + `","name":"fip-web","ip_address":"203.0.113.88","state":"in_use","vm":{"id":"` + vmUUID + `"}}`,
			wantErr:  true,
		},
	}

	for _, putMode := range []string{"put200", "put204"} {
		for _, tc := range cases {
			for _, surface := range []string{"cli", "mcp"} {
				t.Run(putMode+"/"+tc.name+"/"+surface, func(t *testing.T) {
					var mu sync.Mutex
					putDone := false
					postPutGets := 0
					getBody := tc.cardBody
					if tc.controlGetBody != "" {
						getBody = tc.controlGetBody
					}

					w, _ := withJSONWorld(t)
					unwrapJSONWorldCloud(t)
					world := w.rt.extra
					w.rt.extra = func(r *http.Request) (*http.Response, error) {
						if r.URL.Host == "compute.api.cloud.ru" {
							switch {
							case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips":
								return consentJSON(http.StatusOK, `{"items":[{"id":"`+fipUUID+`","name":"fip-web","ip_address":"203.0.113.88","state":"available"}]}`), nil
							case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips/"+fipUUID:
								mu.Lock()
								afterPut := putDone
								if afterPut {
									postPutGets++
								}
								mu.Unlock()
								if !afterPut {
									return consentJSON(http.StatusOK, `{"id":"`+fipUUID+`","name":"fip-web","ip_address":"203.0.113.88","state":"available"}`), nil
								}
								return consentJSON(http.StatusOK, getBody), nil
							case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms":
								return consentJSON(http.StatusOK, `{"items":[{"id":"`+vmUUID+`","name":"web-attach","state":"running","availability_zone":{"id":"`+pvZone+`"}}]}`), nil
							case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+vmUUID:
								return consentJSON(http.StatusOK, `{"id":"`+vmUUID+`","name":"web-attach","state":"running","availability_zone":{"id":"`+pvZone+`"},"interfaces":[{"id":"`+ifaceUUID+`","name":"eth0","primary":true,"state":"created"}]}`), nil
							case r.Method == http.MethodPut && r.URL.Path == "/api/v1/floating-ips/"+fipUUID:
								mu.Lock()
								putDone = true
								mu.Unlock()
								if putMode == "put200" {
									return consentJSON(http.StatusOK, tc.cardBody), nil
								}
								return &http.Response{
									StatusCode: http.StatusNoContent,
									Header:     http.Header{"Content-Type": []string{"application/json"}},
									Body:       io.NopCloser(strings.NewReader("")),
								}, nil
							}
						}
						return world(r)
					}

					if surface == "cli" {
						t.Setenv("EVO_LANG", i18n.EN)
						i18n.SetLang(i18n.EN)
						newProcess()
						code, stdout, stderr := runCLI(t, "", "vpc", "fip-attach", fipUUID, "--vm", vmUUID, "--yes", "--json")
						if tc.wantErr {
							if code != clerrors.ExitAPI || stdout != "" {
								t.Fatalf("CLI fip-attach want API_ERROR (exit %d), got exit=%d stdout=%q stderr=%q", clerrors.ExitAPI, code, stdout, stderr)
							}
							env, ok := errorEnvelope(stderr)
							if !ok || env.Reason != clerrors.CodeAPIError {
								t.Fatalf("CLI envelope = %+v (ok=%v), want API_ERROR", env, ok)
							}
						} else {
							if code != 0 {
								t.Fatalf("CLI fip-attach failed: exit=%d stdout=%q stderr=%q", code, stdout, stderr)
							}
							got := parseObject(stdout)
							fipObj, _ := got["floating_ip"].(map[string]any)
							if got["status"] != "attached" || fipObj == nil || fipObj["id"] != fipUUID {
								t.Fatalf("CLI fip-attach JSON = %s, want status=attached floating_ip.id=%s", stdout, fipUUID)
							}
						}
					} else {
						srv := newParityServer()
						raw := stdioRaw(t, srv, "fip_attach", map[string]any{"fip": fipUUID, "vm": vmUUID, "confirmed": true})
						reply, _ := roDecode(t, raw)
						got := parseObject(reply.text)
						if tc.wantErr {
							if !reply.isErr || got["reason"] != clerrors.CodeAPIError {
								t.Fatalf("MCP fip_attach want API_ERROR, got isErr=%v %s", reply.isErr, reply.text)
							}
						} else {
							if reply.isErr {
								t.Fatalf("MCP fip_attach failed: %s", reply.text)
							}
							fipObj, _ := got["floating_ip"].(map[string]any)
							if got["status"] != "attached" || fipObj == nil || fipObj["id"] != fipUUID {
								t.Fatalf("MCP fip_attach = %s, want status=attached floating_ip.id=%s", reply.text, fipUUID)
							}
						}
					}

					mu.Lock()
					gets := postPutGets
					mu.Unlock()
					if (putMode == "put204" || tc.wantControlGet) && gets < 1 {
						t.Fatalf("%s/%s/%s: expected at least 1 control GET, got %d", putMode, tc.name, surface, gets)
					}
				})
			}
		}
	}
}
