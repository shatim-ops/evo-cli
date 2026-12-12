// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/deployplan"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

type deployApplyNoteCloud struct {
	planCloud
	existing *provision.VM
	pollVM   *provision.VM
}

func (c *deployApplyNoteCloud) ListVMsInProject(context.Context, string) ([]*provision.VM, error) {
	if c.existing != nil {
		return []*provision.VM{c.existing}, nil
	}
	return nil, nil
}

func (c *deployApplyNoteCloud) CreateVM(_ context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
	return &provision.VM{ID: "00000000-0000-4000-8000-0000000000b1", Name: req.Name, Status: "building"}, nil
}

func (c *deployApplyNoteCloud) GetVM(_ context.Context, _ string) (*provision.VM, error) {
	return c.pollVM, nil
}

func (c *deployApplyNoteCloud) GetVMDetail(_ context.Context, id string) (*provision.VMDetail, error) {
	return &provision.VMDetail{ID: id}, nil
}

func (c *deployApplyNoteCloud) ListFloatingIPs(context.Context, string) ([]*provision.FloatingIP, error) {
	return nil, nil
}

func (c *deployApplyNoteCloud) ListInterfaces(context.Context, string) ([]*provision.Interface, error) {
	return nil, nil
}

// D6 composite message check for deploy_apply error responses (timeout, error,
// adopted stopped VM): Russian responses must contain no English evo fragments
// from res.Note, while English responses preserve their exact wording.
func TestDeployApply_CompositeNotesRespectD6(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	const (
		vmID   = "00000000-0000-4000-8000-0000000000b1"
		planID = "plan-0123456789ab"
	)

	scenarios := []struct {
		name     string
		existing *provision.VM
		pollVM   *provision.VM
		timeout  time.Duration
		ruWant   []string
		ruDeny   []string
		enWant   []string
	}{
		{
			name:    "timeout",
			pollVM:  &provision.VM{ID: vmID, Name: "web", Status: "building"},
			timeout: 15 * time.Millisecond,
			ruWant:  []string{"ВМ не перешла в состояние running", "evo status", "evo vm delete " + vmID, "спросите человека"},
			ruDeny:  []string{"VM did not reach running", "check status later with the status tool", "deploy_apply", "destroy vm_id"},
			enWant:  []string{"VM did not reach running", "check status later with the status tool", "deploy_apply"},
		},
		{
			name:    "error_during_poll",
			pollVM:  &provision.VM{ID: vmID, Name: "web", Status: "error"},
			timeout: time.Minute,
			ruWant:  []string{"ВМ перешла в состояние \"error\"", "спросите человека", "evo vm delete " + vmID},
			ruDeny:  []string{"VM entered state", "ask the person", "(destroy)"},
			enWant:  []string{"VM entered state \"error\"", "whether to delete it (destroy) and retry — ask the person"},
		},
		{
			name:     "adopted_stopped",
			existing: &provision.VM{ID: vmID, Name: "web", Status: "stopped", CreatedAt: time.Now().Add(time.Second)},
			pollVM:   &provision.VM{ID: vmID, Name: "web", Status: "stopped"},
			timeout:  time.Minute,
			ruWant:   []string{"ВМ уже существовала", "evo deploy apply", "спросите человека"},
			ruDeny:   []string{"VM already existed", "call deploy_apply again", "ask the person", "(destroy)"},
			enWant:   []string{"VM already existed — adopted (idempotent), nothing recreated", "start it in the Cloud.ru console, then call deploy_apply again"},
		},
	}

	for _, sc := range scenarios {
		for _, lang := range []string{i18n.RU, i18n.EN} {
			t.Run(sc.name+"_"+lang, func(t *testing.T) {
				i18n.SetLang(lang)
				dir := t.TempDir()
				cloud := &deployApplyNoteCloud{existing: sc.existing, pollVM: sc.pollVM}
				r := New(func(map[string]any) (*engine.Engine, error) {
					var buf bytes.Buffer
					return &engine.Engine{
						Config:    config.Config{ProjectID: "proj-1", KeyID: "k", Secret: "s", Region: planZoneAZ1},
						Auth:      staticToken{},
						Cloud:     cloud,
						Printer:   output.NewWithWriter(&buf, output.ModeText, false),
						StateDir:  dir,
						SSHKeyPEM: []byte("key"),
						SSHPubKey: "ssh-ed25519 AAAA test",
						Timings:   engine.Timings{VMPollInterval: time.Millisecond, VMPollTimeout: sc.timeout},
					}, nil
				})
				r.SetStateDir(dir)

				pubKey := testPubKey(t, "owner@test")
				p := &deployplan.Plan{
					PlanID:    planID,
					ProjectID: "proj-1",
					CreatedAt: time.Now().Add(-time.Minute),
					ExpiresAt: time.Now().Add(time.Hour),
					VM: deployplan.VMSpec{
						Name:   "web",
						Zone:   deployplan.RefSpec{ID: planZoneAZ1, Name: "ru.AZ-1"},
						Flavor: deployplan.FlavorSpec{ID: "fl-1", Name: "lowcost10-1-1", VCPUs: 1, RAMGB: 1},
						Image:  deployplan.RefSpec{ID: "img-1", Name: "Ubuntu-24.04"},
						Disk:   deployplan.DiskSpec{SizeGB: 20, Type: "SSD"},
					},
					Network: deployplan.NetworkSpec{
						SubnetID:        "sn-1",
						SecurityGroupID: "sg-1",
					},
					SSH:                deployplan.SSHSpec{Login: "user1", KeyName: "user-key"},
					PublicKey:          pubKey,
					CallerSSHKey:       true,
					SSHKeyFingerprint:  deployplan.KeyFingerprint(pubKey),
					MetaSchemaVerified: true,
					SSHKeyFields:       []string{"public_key"},
					MetaStatic:         map[string]string{"public_key": pubKey},
				}
				if err := deployplan.Save(dir, p); err != nil {
					t.Fatal(err)
				}

				text, isErr := r.handlers["deploy_apply"](context.Background(), map[string]any{
					"plan_id":   planID,
					"confirmed": true,
				})
				if !isErr {
					t.Fatalf("expected error for %s, got %s", sc.name, text)
				}
				m := decode(t, text)
				combined := fmt.Sprint(m["error"], "\n", m["hint"])
				if lang == i18n.RU {
					for _, w := range sc.ruWant {
						if !strings.Contains(combined, w) {
							t.Errorf("RU %s missing %q in:\n%s", sc.name, w, combined)
						}
					}
					for _, d := range sc.ruDeny {
						if strings.Contains(combined, d) {
							t.Errorf("RU %s leaked English/MCP fragment %q in:\n%s", sc.name, d, combined)
						}
					}
				} else {
					for _, w := range sc.enWant {
						if !strings.Contains(combined, w) {
							t.Errorf("EN %s missing %q in:\n%s", sc.name, w, combined)
						}
					}
				}
			})
		}
	}
}

// D6 check for userkeys rejected-line warnings: Russian output must localize
// r.why completely (no English reason wrapped in Russian prefix/suffix), while
// English keeps exact existing text.
func TestUserKeys_RejectedReasonsRespectD6(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	dir := t.TempDir()
	keyDir := filepath.Join(dir, ".evo")
	if err := os.MkdirAll(keyDir, 0700); err != nil {
		t.Fatal(err)
	}
	content := "-----BEGIN OPENSSH PRIVATE KEY-----\n" +
		"secret-body\n" +
		"-----END OPENSSH PRIVATE KEY-----\n" +
		"-----BEGIN CERTIFICATE-----\n" +
		"cert-body\n" +
		"-----END CERTIFICATE-----\n" +
		"ssh-rsa AAAAB3NzaC1yc2EAAAADAQABAAABAQ broken@key\n" +
		"not-a-key-line\n"
	if err := os.WriteFile(filepath.Join(keyDir, userKeysFile), []byte(content), 0600); err != nil {
		t.Fatal(err)
	}

	i18n.SetLang(i18n.RU)
	keys, rejected, _ := loadUserKeyLines(dir)
	shownRU := describeUserKeys(keys, rejected)
	if len(shownRU) != 4 {
		t.Fatalf("RU describeUserKeys count = %d, want 4: %v", len(shownRU), shownRU)
	}
	ruJoined := fmt.Sprint(shownRU)
	for _, want := range []string{"ЗАКРЫТЫЙ ключ", "не является открытым ключом", "некорректный открытый ключ ssh-rsa", "не является записью authorized_keys", "не отправлено на ВМ"} {
		if !strings.Contains(ruJoined, want) {
			t.Errorf("RU describeUserKeys missing %q: %s", want, ruJoined)
		}
	}
	for _, deny := range []string{"a PRIVATE key", "not a public key", "not a valid", "not an authorized_keys entry", "not sent to the VM"} {
		if strings.Contains(ruJoined, deny) {
			t.Errorf("RU describeUserKeys leaked English %q: %s", deny, ruJoined)
		}
	}

	i18n.SetLang(i18n.EN)
	keysEN, rejectedEN, _ := loadUserKeyLines(dir)
	shownEN := describeUserKeys(keysEN, rejectedEN)
	enJoined := fmt.Sprint(shownEN)
	for _, want := range []string{"a PRIVATE key", "not a public key", "not a valid ssh-rsa public key", "not an authorized_keys entry", "not sent to the VM"} {
		if !strings.Contains(enJoined, want) {
			t.Errorf("EN describeUserKeys missing %q: %s", want, enJoined)
		}
	}

	if runtime.GOOS != "windows" {
		linkDir := t.TempDir()
		linkKeyDir := filepath.Join(linkDir, ".evo")
		if err := os.MkdirAll(linkKeyDir, 0700); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(linkDir, "real_keys")
		if err := os.WriteFile(target, []byte("ssh-ed25519 AAAA\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(linkKeyDir, userKeysFile)); err == nil {
			i18n.SetLang(i18n.RU)
			k, rej, _ := loadUserKeyLines(linkDir)
			got := fmt.Sprint(describeUserKeys(k, rej))
			if !strings.Contains(got, "обычным файлом") || strings.Contains(got, "not a regular file") {
				t.Errorf("RU symlink warning must be localized: %s", got)
			}
		}
	}
}

// D6 check for release_floating_ip refusal on SNAT gateway address:
// Russian output recommends `evo snat delete <id>` (never MCP `snat_delete`),
// while English preserves `snat_delete`.
func TestReleaseFloatingIP_SNATHintRespectsD6(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	for _, lang := range []string{i18n.RU, i18n.EN} {
		t.Run(lang, func(t *testing.T) {
			i18n.SetLang(lang)
			r, _ := targetRegistry(t, &natFIPCloud{})
			m, text, isErr := callNamed(t, r, "release_floating_ip", map[string]any{"id": "0000f1f1-0000-4000-8000-0000000000aa"})
			if !isErr || m["reason"] != clerrors.CodeUsage {
				t.Fatalf("unexpected result (%s): %s", lang, text)
			}
			combined := fmt.Sprint(m["error"], "\n", m["hint"])
			if lang == i18n.RU {
				if !strings.Contains(combined, "evo snat delete <id>") {
					t.Errorf("RU SNAT refusal missing CLI command evo snat delete <id>: %s", combined)
				}
				if strings.Contains(combined, "snat_delete") {
					t.Errorf("RU SNAT refusal leaked MCP tool name snat_delete: %s", combined)
				}
			} else {
				if !strings.Contains(combined, "snat_delete") {
					t.Errorf("EN SNAT refusal missing snat_delete: %s", combined)
				}
			}
		})
	}
}

// Every independently visible delete recommendation — both the stderr progress
// line from vmLeftNote and the final error answer — must require asking the
// person in both RU and EN on timeout and interruption.
func TestProvisionProgress_ConsentCaveatInStderrAndFinalAnswer(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	const id = "00000000-0000-4000-8000-0000000000b7"

	for _, lang := range []string{i18n.RU, i18n.EN} {
		for _, mode := range []string{"timeout", "interrupt", "failed"} {
			t.Run(lang+"_"+mode, func(t *testing.T) {
				i18n.SetLang(lang)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()

				states := []string{"creating"}
				timeout := 40 * time.Millisecond
				if mode == "interrupt" {
					timeout = time.Minute
				} else if mode == "failed" {
					states = []string{"creating", "error_creating"}
					timeout = time.Minute
				}
				cloud := &progressCloud{states: states, id: id}
				if mode == "interrupt" {
					cloud.onPoll = func(n int) {
						if n == 2 {
							cancel()
						}
					}
				}
				answer, isErr, stderr, _ := provisionRun(t, ctx, cloud, true, output.ModePlain, timeout, nil)
				if !isErr {
					t.Fatalf("%s/%s: expected error, got %s", lang, mode, answer)
				}
				if !strings.Contains(stderr, "evo vm delete "+id) {
					t.Errorf("%s/%s stderr missing delete command: %q", lang, mode, stderr)
				}
				if lang == i18n.RU {
					if !strings.Contains(strings.ToLower(stderr), "спросите человека") {
						t.Errorf("RU/%s stderr progress line missing human-consent caveat: %q", mode, stderr)
					}
					if !strings.Contains(strings.ToLower(answer), "спросите человека") {
						t.Errorf("RU/%s final answer missing human-consent caveat: %q", mode, answer)
					}
				} else {
					if !strings.Contains(strings.ToLower(stderr), "ask the person") {
						t.Errorf("EN/%s stderr progress line missing human-consent caveat: %q", mode, stderr)
					}
					if !strings.Contains(strings.ToLower(answer), "ask the person") {
						t.Errorf("EN/%s final answer missing human-consent caveat: %q", mode, answer)
					}
				}
			})
		}
	}
}
