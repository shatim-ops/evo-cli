// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"strconv"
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

type customIDCreatingCloud struct {
	planCloud
	vmID     string
	listed   []*provision.VM
	getCalls int
}

func (c *customIDCreatingCloud) CreateVM(_ context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
	return &provision.VM{ID: c.vmID, Name: req.Name, Status: "creating"}, nil
}

func (c *customIDCreatingCloud) GetVM(_ context.Context, id string) (*provision.VM, error) {
	c.getCalls++
	return &provision.VM{ID: id, Name: "web", Status: "creating"}, nil
}

func (c *customIDCreatingCloud) ListVMsInProject(context.Context, string) ([]*provision.VM, error) {
	return c.listed, nil
}

func (c *customIDCreatingCloud) ListFloatingIPs(context.Context, string) ([]*provision.FloatingIP, error) {
	return nil, nil
}

// When the cloud returns a non-UUID VM ID (e.g. "invalid-id"), neither
// provision nor deploy_apply may emit next_args with confirmed=true or promise
// automatic continuation without --vm-id. Carried consent is only issued for
// verified UUIDs; corrupted IDs direct both RU and EN callers to inspect the VM
// list in the current project and ask the person.
func TestInvalidVMID_NoCarriedConsentContinuation(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	const (
		validID   = "00000000-0000-4000-8000-0000000000a1"
		invalidID = "invalid-id"
		planID    = "plan-0123456789ab"
	)

	for _, lang := range []string{i18n.RU, i18n.EN} {
		t.Run("provisionCreating_"+lang, func(t *testing.T) {
			i18n.SetLang(lang)

			// Invalid ID: no next_tool, no next_args, no promise of adopting the VM.
			bad := provisionCreating(map[string]any{"name": "web"}, invalidID, "web", "creating", provisionAccess{}, 5, "")
			if _, ok := bad["next_tool"]; ok {
				t.Errorf("invalid ID must not emit next_tool: %v", bad)
			}
			if _, ok := bad["next_args"]; ok {
				t.Errorf("invalid ID must not emit next_args: %v", bad)
			}
			nextText, _ := bad["next"].(string)
			if !strings.Contains(nextText, strconv.Quote(invalidID)) {
				t.Errorf("invalid ID must be quoted in next: %q", nextText)
			}
			for _, forbidden := range []string{"команда продолжит эту ВМ", "вторую не создаст", "не создаст вторую", "it adopts this VM", "next_args", "confirmed=true", "evo vm create"} {
				if strings.Contains(nextText, forbidden) {
					t.Errorf("%s invalid ID next must not contain %q: %q", lang, forbidden, nextText)
				}
			}
			if lang == i18n.RU {
				if !strings.Contains(nextText, "evo vm list") || !strings.Contains(strings.ToLower(nextText), "спросите человека") {
					t.Errorf("RU invalid ID next must name evo vm list and ask the person: %q", nextText)
				}
				if !strings.Contains(nextText, "в текущем проекте") || strings.Contains(strings.ToLower(nextText), "в другом проекте") {
					t.Errorf("RU invalid ID next must scope vm list to current project: %q", nextText)
				}
			} else {
				if !strings.Contains(nextText, "vm_list") || !strings.Contains(strings.ToLower(nextText), "ask the person") {
					t.Errorf("EN invalid ID next must name vm_list and ask the person: %q", nextText)
				}
				if !strings.Contains(nextText, "in this project") || strings.Contains(strings.ToLower(nextText), "in another project") {
					t.Errorf("EN invalid ID next must scope vm list to current project: %q", nextText)
				}
			}

			// Valid UUID positive control: keeps next_tool, next_args with confirmed=true and vm_id.
			good := provisionCreating(map[string]any{"name": "web"}, validID, "web", "creating", provisionAccess{}, 5, "")
			if good["next_tool"] != "provision" {
				t.Errorf("valid UUID next_tool = %v, want provision", good["next_tool"])
			}
			na, _ := good["next_args"].(map[string]any)
			if na["confirmed"] != true || na["vm_id"] != validID {
				t.Errorf("valid UUID next_args = %v, want confirmed=true and vm_id=%s", na, validID)
			}
		})

		t.Run("deployApplyCreating_"+lang, func(t *testing.T) {
			i18n.SetLang(lang)
			dir := t.TempDir()
			cloud := &customIDCreatingCloud{
				vmID: invalidID,
				listed: []*provision.VM{{
					ID:        invalidID,
					Name:      "web",
					Status:    "creating",
					CreatedAt: time.Now().Add(time.Second),
				}},
			}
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
					Timings:   engine.Timings{VMPollInterval: time.Millisecond, VMPollTimeout: time.Minute},
				}, nil
			})
			r.SetStateDir(dir)

			pubKey := testPubKey(t, "owner@test")
			p := &deployplan.Plan{
				PlanID:    planID,
				ProjectID: "proj-1",
				CreatedAt: time.Now(),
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
				"wait":      false,
			})
			if isErr {
				t.Fatalf("deploy_apply wait=false failed: %s", text)
			}
			m := decode(t, text)
			if m["status"] != "creating" || m["vm_id"] != invalidID {
				t.Fatalf("unexpected deploy_apply result: %s", text)
			}
			if _, ok := m["next_tool"]; ok {
				t.Errorf("invalid ID deploy_apply must not emit next_tool: %s", text)
			}
			if _, ok := m["next_args"]; ok {
				t.Errorf("invalid ID deploy_apply must not emit next_args: %s", text)
			}
			nextText, _ := m["next"].(string)
			for _, forbidden := range []string{"команда продолжит эту ВМ", "вторую не создаст", "не создаст вторую", "it adopts this VM", "next_args", "confirmed=true", "evo deploy apply"} {
				if strings.Contains(nextText, forbidden) {
					t.Errorf("%s invalid ID deploy_apply next must not contain %q: %q", lang, forbidden, nextText)
				}
			}
			if lang == i18n.RU {
				if !strings.Contains(nextText, "evo vm list") || !strings.Contains(strings.ToLower(nextText), "спросите человека") {
					t.Errorf("RU invalid ID deploy_apply next must name evo vm list and ask the person: %q", nextText)
				}
				if !strings.Contains(nextText, "в текущем проекте") || strings.Contains(strings.ToLower(nextText), "в другом проекте") {
					t.Errorf("RU invalid ID deploy_apply next must scope vm list to current project: %q", nextText)
				}
			} else {
				if !strings.Contains(nextText, "vm_list") || !strings.Contains(strings.ToLower(nextText), "ask the person") {
					t.Errorf("EN invalid ID deploy_apply next must name vm_list and ask the person: %q", nextText)
				}
				if !strings.Contains(nextText, "in this project") || strings.Contains(strings.ToLower(nextText), "in another project") {
					t.Errorf("EN invalid ID deploy_apply next must scope vm list to current project: %q", nextText)
				}
			}
		})

		t.Run("continuedVM_rejectsInvalidID_"+lang, func(t *testing.T) {
			i18n.SetLang(lang)
			cloud := &customIDCreatingCloud{vmID: invalidID}
			r, _ := targetRegistry(t, cloud)
			err := r.continuedVM(context.Background(), "provision", map[string]any{continuedVMArg: invalidID}, "web")
			if err == nil {
				t.Fatal("continuedVM must reject non-UUID vm_id")
			}
			if clerrors.Reason(err) != clerrors.CodeUsage {
				t.Errorf("reason = %q, want %s (%v)", clerrors.Reason(err), clerrors.CodeUsage, err)
			}
			var ce *clerrors.CLIError
			if !strings.Contains(err.Error(), invalidID) {
				t.Errorf("continuedVM error missing invalid ID %q: %v", invalidID, err)
			}
			if ceErr, ok := err.(*clerrors.CLIError); ok {
				ce = ceErr
			}
			if ce == nil {
				t.Fatalf("continuedVM error is not *CLIError: %T %v", err, err)
			}
			if lang == i18n.RU {
				if !strings.Contains(ce.Hint, "в текущем проекте") || strings.Contains(strings.ToLower(ce.Hint), "в другом проекте") {
					t.Errorf("RU continuedVM hint must scope vm list to current project: %q", ce.Hint)
				}
			} else {
				if !strings.Contains(ce.Hint, "in this project") || strings.Contains(strings.ToLower(ce.Hint), "in another project") {
					t.Errorf("EN continuedVM hint must scope vm list to current project: %q", ce.Hint)
				}
			}
			if cloud.getCalls != 0 {
				t.Errorf("continuedVM called GetVM %d times for non-UUID, want 0", cloud.getCalls)
			}
		})
	}
}
