// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/engine"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

type closedNetVMCreateCloud struct{ *vmCreateCloud }

func (*closedNetVMCreateCloud) ListSubnets(context.Context, string) ([]*provision.Subnet, error) {
	empty := []any{}
	return []*provision.Subnet{{ID: vcSubnet, Name: "subnet_ru.AZ-1", DefaultGateway: "10.0.0.1", DNSServers: &empty}}, nil
}

func (*closedNetVMCreateCloud) ListSecurityGroupRules(context.Context, string) ([]*provision.SGRule, error) {
	return nil, nil
}

type statefulVMCreateCloud struct {
	*vmCreateCloud
	status  string
	onGetVM func(poll int)
	polls   int
}

func (c *statefulVMCreateCloud) GetVM(_ context.Context, id string) (*provision.VM, error) {
	c.mu.Lock()
	c.polls++
	n := c.polls
	st := c.status
	cb := c.onGetVM
	c.mu.Unlock()
	if cb != nil {
		cb(n)
	}
	if st == "" {
		st = "running"
	}
	return &provision.VM{ID: id, Status: st}, nil
}

// TestVMCreate_PostCreateLanguage_PortsAndWarnings checks that post-create
// port summaries and network warnings follow CLI language (RU by default,
// EN with EVO_LANG=en, EN in --json and MCP stdio/HTTP).
func TestVMCreate_PostCreateLanguage_PortsAndWarnings(t *testing.T) {
	for _, mode := range []string{"ru-text", "en-text", "ru-json", "stdio", "http"} {
		t.Run(mode, func(t *testing.T) {
			setupCLI(t)
			baseCloud := withVMCreateCloud(t)
			baseFactory := toolEngine
			toolEngine = func(opts map[string]any) (*engine.Engine, error) {
				e, err := baseFactory(opts)
				if err == nil {
					e.Cloud = &closedNetVMCreateCloud{vmCreateCloud: baseCloud}
				}
				return e, err
			}

			if mode == "stdio" || mode == "http" {
				servers := parityServers(t)
				args := map[string]any{
					"name":           "web",
					"image":          "opensearchdashboards",
					"image_metadata": map[string]any{"opensearch_host": "db.internal", "public_key": vmCreateOwnerKey},
					"no_public_ip":   true,
					"ports":          []any{"80"},
					"confirmed":      true,
				}
				var reply map[string]any
				if mode == "stdio" {
					reply = toolTextDetails(t, "provision", approvedStdioRaw(t, servers.stdio, "provision", args))
				} else {
					reply = toolTextDetails(t, "provision", approvedHTTPRaw(t, servers.http, "provision", args))
				}
				msg, _ := reply["message"].(string)
				if reply["status"] != "ok" || !strings.Contains(msg, "Ports: opened ports 80.") {
					t.Fatalf("unexpected MCP message: %v", reply)
				}
				rawWarnings, _ := json.Marshal(reply["warnings"])
				warnings := string(rawWarnings)
				for _, want := range []string{
					"has no DNS servers",
					"has no ingress rule for TCP 22",
					"does not allow the VM's system egress",
				} {
					if !strings.Contains(warnings, want) {
						t.Errorf("MCP warnings missing %q: %s", want, warnings)
					}
				}
				if hasCyrillicText(msg + warnings) {
					t.Errorf("MCP response contains Cyrillic: %s / %s", msg, warnings)
				}
				return
			}

			prev := i18n.Lang()
			t.Cleanup(func() { i18n.SetLang(prev) })
			if mode == "en-text" {
				i18n.SetLang(i18n.EN)
			} else {
				i18n.SetLang(i18n.RU)
			}

			args := []string{"vm", "create", "web", "--image", "opensearchdashboards",
				"--meta", "opensearch_host=db.internal", "--meta", "public_key=" + vmCreateOwnerKey,
				"--no-public-ip", "--port", "80", "--yes"}
			if mode == "ru-json" {
				args = append([]string{"--json"}, args...)
			}
			code, out, errOut := runCLI(t, "", args...)
			if code != 0 {
				t.Fatalf("exit %d:\nstdout:\n%s\nstderr:\n%s", code, out, errOut)
			}

			if mode == "ru-text" {
				for _, want := range []string{
					"Порты: открыты порты 80.",
					`в подсети "subnet_ru.AZ-1" не указаны DNS-серверы`,
					`в группе безопасности "Default_ru.AZ-1" нет входящего правила для TCP 22`,
					`группа безопасности "Default_ru.AZ-1" не разрешает исходящий системный трафик`,
				} {
					if !strings.Contains(out, want) {
						t.Errorf("RU stdout missing %q:\n%s", want, out)
					}
				}
				for _, bad := range []string{
					"opened ports",
					"has no DNS servers",
					"has no ingress rule for TCP 22",
					"does not allow the VM's system egress",
				} {
					if strings.Contains(out, bad) {
						t.Errorf("RU stdout contains untranslated %q:\n%s", bad, out)
					}
				}
				return
			}

			if mode == "ru-json" {
				var res map[string]any
				if err := json.Unmarshal([]byte(out), &res); err != nil {
					t.Fatalf("invalid JSON: %v\n%s", err, out)
				}
				if res["status"] != "ok" || res["vm_id"] != vcVM {
					t.Fatalf("unexpected JSON result: %v", res)
				}
			}
			for _, want := range []string{
				"Ports: opened ports 80.",
				"has no DNS servers",
				"has no ingress rule for TCP 22",
				"does not allow the VM's system egress",
			} {
				if !strings.Contains(out, want) {
					t.Errorf("%s stdout missing %q:\n%s", mode, want, out)
				}
			}
			if hasCyrillicText(out) {
				t.Errorf("%s stdout contains Cyrillic:\n%s", mode, out)
			}
		})
	}
}

// TestVMCreate_PostCreateLanguage_KnownHostsWarning checks that a known_hosts
// update warning after paid VM creation uses RU in RU CLI and EN in EN CLI and --json.
func TestVMCreate_PostCreateLanguage_KnownHostsWarning(t *testing.T) {
	for _, mode := range []string{"ru-text", "en-text", "ru-json"} {
		t.Run(mode, func(t *testing.T) {
			setupCLI(t)
			work, err := os.Getwd()
			if err != nil {
				t.Fatal(err)
			}
			// Block known_hosts as a directory so pinHostKey fails cross-platform.
			if err := os.MkdirAll(filepath.Join(work, ".evo", "known_hosts"), 0o700); err != nil {
				t.Fatal(err)
			}
			cloud := withVMCreateCloud(t)
			cloud.fip = &provision.FloatingIP{ID: "00000000-0000-0000-0000-00000000b004", IPAddress: "203.0.113.7", State: "available"}

			prev := i18n.Lang()
			t.Cleanup(func() { i18n.SetLang(prev) })
			if mode == "en-text" {
				i18n.SetLang(i18n.EN)
			} else {
				i18n.SetLang(i18n.RU)
			}

			args := []string{"vm", "create", "web", "--image", "astralinuxsmolensk1.8.3kes", "--yes"}
			if mode == "ru-json" {
				args = append([]string{"--json"}, args...)
			}
			code, out, errOut := runCLI(t, "", args...)
			if code != 0 {
				t.Fatalf("exit %d:\nstdout:\n%s\nstderr:\n%s", code, out, errOut)
			}

			if mode == "ru-text" {
				for _, want := range []string{
					"ПРЕДУПРЕЖДЕНИЕ: не удалось обновить",
					"удалите строку для 203.0.113.7 из этого файла.",
				} {
					if !strings.Contains(out, want) {
						t.Errorf("RU stdout missing %q:\n%s", want, out)
					}
				}
				for _, bad := range []string{
					"WARNING: could not update",
					"if ssh reports a changed host key",
				} {
					if strings.Contains(out, bad) {
						t.Errorf("RU stdout contains untranslated %q:\n%s", bad, out)
					}
				}
				return
			}

			if mode == "ru-json" {
				var res map[string]any
				if err := json.Unmarshal([]byte(out), &res); err != nil {
					t.Fatalf("invalid JSON: %v\n%s", err, out)
				}
				if res["status"] != "ok" || res["vm_id"] != vcVM {
					t.Fatalf("unexpected JSON result: %v", res)
				}
			}
			for _, want := range []string{
				"WARNING: could not update",
				"if ssh reports a changed host key, remove the line for 203.0.113.7 from it.",
			} {
				if !strings.Contains(out, want) {
					t.Errorf("%s stdout missing %q:\n%s", mode, want, out)
				}
			}
			if hasCyrillicText(out) {
				t.Errorf("%s stdout contains Cyrillic:\n%s", mode, out)
			}
		})
	}
}

// A directory at state.lock prevents updates while keeping state.json readable.
func blockStateLock(t *testing.T, work string) {
	t.Helper()
	lockPath := filepath.Join(filepath.Dir(state.DefaultPath(work)), "state.lock")
	if err := os.Remove(lockPath); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err := os.MkdirAll(lockPath, 0o700); err != nil {
		t.Fatal(err)
	}
}

// TestVMCreate_StateSaveFailure_NoContradiction verifies that when writing local
// state fails after a VM is created in the cloud, evo vm create reports the
// actual outcome without contradicting itself or what is on disk, across RU,
// EN and --json.
func TestVMCreate_StateSaveFailure_NoContradiction(t *testing.T) {
	type scenario struct {
		name            string
		status          string
		timeout         time.Duration
		blockBefore     bool
		blockDuringPoll bool
		wantOnDisk      bool
		wantStatus      string
		wantRU          []string
		forbidRU        []string
		wantEN          []string
		forbidEN        []string
	}
	scenarios := []scenario{
		{
			name:        "active_never_saved",
			status:      "running",
			timeout:     time.Minute,
			blockBefore: true,
			wantOnDisk:  false,
			wantRU: []string{
				vcVM,
				"работает и оплачивается",
				"Не удалось сохранить файл состояния",
				`Запись о ВМ "` + vcVM + `" отсутствует`,
			},
			forbidRU: []string{
				"Запись о ВМ сохранена",
				"сохранена в файле состояния",
				"recorded in the state",
				"the state file could not be saved",
			},
			wantEN: []string{
				vcVM,
				"is active and billed",
				"the state file could not be saved",
				"is NOT in the state",
			},
			forbidEN: []string{
				"recorded in the state",
				"осталась прежняя запись",
			},
		},
		{
			name:        "timeout_never_saved",
			status:      "creating",
			timeout:     20 * time.Millisecond,
			blockBefore: true,
			wantOnDisk:  false,
			wantStatus:  "timeout",
			wantRU: []string{
				vcVM,
				"не стала активной",
				"ВМ оплачивается",
				"evo vm get",
				`evo vm delete '` + vcVM + `'`,
				"Не удалось сохранить файл состояния",
				`Запись о ВМ "` + vcVM + `" отсутствует`,
			},
			forbidRU: []string{
				"Запись о ВМ сохранена",
				"сохранена в файле состояния",
				"recorded in the state",
				"did not become active",
			},
			wantEN: []string{
				vcVM,
				"did not become active",
				"is billed",
				"the state file could not be saved",
				"is NOT in the state",
			},
			forbidEN: []string{
				"recorded in the state",
			},
		},
		{
			name:            "active_update_failed_keeps_earlier_record",
			status:          "running",
			timeout:         time.Minute,
			blockDuringPoll: true,
			wantOnDisk:      true,
			wantRU: []string{
				vcVM,
				"работает и оплачивается",
				"Не удалось обновить файл состояния",
				`прежняя запись о ВМ "` + vcVM + `"`,
			},
			forbidRU: []string{
				`Запись о ВМ "` + vcVM + `" отсутствует`,
				"Запись о ВМ " + vcVM + " отсутствует",
				"is NOT in the state",
				"the state file could not be updated",
			},
			wantEN: []string{
				vcVM,
				"is active and billed",
				"the state file could not be updated",
				`earlier record for VM "` + vcVM + `" remains in the state`,
			},
			forbidEN: []string{
				"is NOT in the state",
			},
		},
		{
			name:       "timeout_saved_positive_control",
			status:     "creating",
			timeout:    20 * time.Millisecond,
			wantOnDisk: true,
			wantStatus: "timeout",
			wantRU: []string{
				vcVM,
				"не стала активной",
				"Запись о ВМ сохранена в файле состояния",
				"evo vm get",
				`evo vm delete '` + vcVM + `'`,
			},
			forbidRU: []string{
				"Не удалось сохранить файл состояния",
				"отсутствует",
			},
			wantEN: []string{
				vcVM,
				"did not become active",
				"recorded in the state",
			},
			forbidEN: []string{
				"could not be saved",
				"is NOT in the state",
			},
		},
	}

	for _, sc := range scenarios {
		for _, mode := range []string{"ru-text", "en-text", "ru-json"} {
			t.Run(sc.name+"/"+mode, func(t *testing.T) {
				setupCLI(t)
				work, err := os.Getwd()
				if err != nil {
					t.Fatal(err)
				}
				if sc.blockBefore {
					blockStateLock(t, work)
				}

				baseCloud := withVMCreateCloud(t)
				sCloud := &statefulVMCreateCloud{
					vmCreateCloud: baseCloud,
					status:        sc.status,
				}
				if sc.blockDuringPoll {
					sCloud.onGetVM = func(poll int) {
						if poll == 1 {
							blockStateLock(t, work)
						}
					}
				}
				baseFactory := toolEngine
				toolEngine = func(opts map[string]any) (*engine.Engine, error) {
					e, err := baseFactory(opts)
					if err == nil {
						e.Cloud = sCloud
						e.Timings.VMPollTimeout = sc.timeout
						e.Timings.VMPollInterval = time.Millisecond
					}
					return e, err
				}

				prev := i18n.Lang()
				t.Cleanup(func() { i18n.SetLang(prev) })
				if mode == "en-text" {
					i18n.SetLang(i18n.EN)
				} else {
					i18n.SetLang(i18n.RU)
				}

				args := []string{"vm", "create", "web", "--image", "opensearchdashboards",
					"--meta", "opensearch_host=db.internal", "--meta", "public_key=" + vmCreateOwnerKey,
					"--no-public-ip", "--yes"}
				if mode == "ru-json" {
					args = append([]string{"--json"}, args...)
				}
				code, out, errOut := runCLI(t, "", args...)
				if code != clerrors.ExitGeneral {
					t.Fatalf("exit %d, want %d:\nstdout:\n%s\nstderr:\n%s", code, clerrors.ExitGeneral, out, errOut)
				}
				if len(baseCloud.creates) != 1 {
					t.Fatalf("CreateVM called %d times, want 1", len(baseCloud.creates))
				}
				if out != "" {
					t.Errorf("expected empty stdout on error, got:\n%s", out)
				}

				var msg string
				if mode == "ru-json" {
					lines := strings.Split(strings.TrimSpace(errOut), "\n")
					last := lines[len(lines)-1]
					var env struct {
						Error struct {
							Code    int            `json:"code"`
							Reason  string         `json:"reason"`
							Message string         `json:"message"`
							Details map[string]any `json:"details"`
						} `json:"error"`
					}
					if err := json.Unmarshal([]byte(last), &env); err != nil {
						t.Fatalf("invalid JSON error: %v\n%s", err, last)
					}
					if env.Error.Code != clerrors.ExitGeneral || env.Error.Reason != clerrors.CodeVMProvisionFailed {
						t.Fatalf("unexpected JSON error header: %+v", env.Error)
					}
					if env.Error.Details["vm_id"] != vcVM {
						t.Errorf("JSON details missing vm_id %s: %+v", vcVM, env.Error.Details)
					}
					if sc.wantStatus != "" && env.Error.Details["status"] != sc.wantStatus {
						t.Errorf("JSON details status = %v, want %q", env.Error.Details["status"], sc.wantStatus)
					}
					msg = env.Error.Message
				} else {
					msg, _ = personText(errOut)
				}

				if mode == "ru-text" {
					for _, want := range sc.wantRU {
						if !strings.Contains(msg, want) {
							t.Errorf("RU error missing %q:\n%s", want, msg)
						}
					}
					for _, bad := range sc.forbidRU {
						if strings.Contains(msg, bad) {
							t.Errorf("RU error contains forbidden %q:\n%s", bad, msg)
						}
					}
				} else {
					for _, want := range sc.wantEN {
						if !strings.Contains(msg, want) {
							t.Errorf("%s error missing %q:\n%s", mode, want, msg)
						}
					}
					for _, bad := range sc.forbidEN {
						if strings.Contains(msg, bad) {
							t.Errorf("%s error contains forbidden %q:\n%s", mode, bad, msg)
						}
					}
					if hasCyrillicText(msg) {
						t.Errorf("%s error contains Cyrillic:\n%s", mode, msg)
					}
				}

				// Verify actual on-disk state matches what the message reported.
				sf, readErr := state.Read(state.DefaultPath(work))
				if readErr != nil {
					t.Fatalf("state.Read failed: %v", readErr)
				}
				rec := sf.FindDeployment(vcVM)
				if sc.wantOnDisk {
					if rec == nil || rec.VMID != vcVM {
						t.Errorf("expected VM %s in on-disk state, got %+v", vcVM, sf.Deployments)
					}
				} else if rec != nil {
					t.Errorf("expected no record for VM %s on disk, found %+v", vcVM, rec)
				}
			})
		}
	}
}
