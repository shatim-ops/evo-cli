// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/engine"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

type provisionQACloud struct {
	*vmCreateCloud
	vmID         string
	pollStatus   string
	pollErr      error
	attachFIP500 bool
	posts        int
}

func (c *provisionQACloud) CreateVM(_ context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
	c.posts++
	return &provision.VM{ID: c.vmID, Name: req.Name, Status: "creating"}, nil
}

func (c *provisionQACloud) GetVM(_ context.Context, _ string) (*provision.VM, error) {
	if c.pollErr != nil {
		return nil, c.pollErr
	}
	return &provision.VM{ID: c.vmID, Name: "web-1", Status: c.pollStatus}, nil
}

func (c *provisionQACloud) GetFloatingIP(context.Context, string) (*provision.FloatingIP, error) {
	return c.fip, nil
}

func (c *provisionQACloud) GetVMDetail(context.Context, string) (*provision.VMDetail, error) {
	return &provision.VMDetail{Interfaces: []provision.VMInterface{{ID: vcSubnet, Primary: true}}}, nil
}

func (c *provisionQACloud) AttachFloatingIP(context.Context, string, string, string, string) (*provision.FloatingIP, error) {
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

	installCloud := func(t *testing.T, qa *provisionQACloud, pollTimeout time.Duration) {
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
		qa.vmCreateCloud = cloud
		base := toolEngine
		toolEngine = func(opts map[string]any) (*engine.Engine, error) {
			e, err := base(opts)
			if err == nil {
				e.Cloud = qa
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
			cliRUWant:   []string{"оплачивается", "evo vm get " + validUUID, "evo vm delete " + validUUID, "Спросите человека"},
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
			mcpWant:     []string{"destroy vm_id " + validUUID, "ask the person"},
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
			cliRUWant:    []string{"evo vpc fips", "evo vpc fip-attach", "--vm " + validUUID, "evo vm delete " + validUUID, "спросите человека"},
			cliENWant:    []string{"evo vpc fips", "evo vpc fip-attach", "--vm " + validUUID, "evo vm delete " + validUUID, "ask the person"},
			cliJSONWant:  []string{"evo vpc fips", "evo vpc fip-attach", "--vm " + validUUID, "evo vm delete " + validUUID, "ask the person"},
			cliDeny:      []string{"fip_attach", "list_floating_ips", "destroy vm_id"},
			mcpWant:      []string{"fip_attach", "list_floating_ips", "destroy vm_id=" + validUUID, "ask the person"},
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
					qa := &provisionQACloud{
						vmID:         sc.vmID,
						pollStatus:   sc.pollStatus,
						pollErr:      sc.pollErr,
						attachFIP500: sc.attachFIP500,
					}
					installCloud(t, qa, sc.pollTimeout)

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
						assertContainsAll(t, surface, errOut, wants)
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
						reply := stdioDetails(t, servers.stdio, "provision", map[string]any{
							"name":           "web-1",
							"image":          "Ubuntu-24.04",
							"confirmed":      true,
							"image_metadata": map[string]any{"public_key": vmCreateOwnerKey},
						})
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
					if qa.posts != 1 {
						t.Errorf("%s VM POST count = %d, want 1", surface, qa.posts)
					}
				})
			}
		})
	}
}

// Regression test for LOW finding: CLI `evo vm create` without `--yes` must
// name the CLI command ("evo vm create") in the refusal instead of the MCP
// tool name ("provision"), while keeping preview.action == "provision" in JSON.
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

// Regression test for HIGH #2: `evo deploy` and MCP `deploy` when the created
// VM enters `error_creating` must:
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
				t.Run(surface, func(t *testing.T) {
					w, _ := withJSONWorld(t)
					t.Setenv("CLOUDRU_REGION", "ru.AZ-1")
					writeFile(t, "docker-compose.yml", "services:\n  web:\n    image: nginx\n")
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
						raw := stdioRaw(t, parityServers(t).stdio, "deploy", map[string]any{"confirmed": true})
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
