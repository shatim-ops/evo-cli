// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/deployplan"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

type fipPreviewConsistencyCloud struct {
	provision.CloudAPI
	fip    *provision.FloatingIP
	detail *provision.VMDetail
}

func (c *fipPreviewConsistencyCloud) GetFloatingIP(context.Context, string) (*provision.FloatingIP, error) {
	return c.fip, nil
}

func (c *fipPreviewConsistencyCloud) GetVMDetail(context.Context, string) (*provision.VMDetail, error) {
	return c.detail, nil
}

func (c *fipPreviewConsistencyCloud) ListFloatingIPs(context.Context, string) ([]*provision.FloatingIP, error) {
	if c.fip != nil {
		return []*provision.FloatingIP{c.fip}, nil
	}
	return nil, nil
}

// InspectVMFloatingIPWithBase, ShowCreatePreview (createdLine + PriceClasses +
// publicIPLine), and redeployPreview + addRedeployFloatingIPPreview must agree
// in both RU and EN for free (reusable), own attached, and foreign-bound FIPs,
// and must never classify a FIP bound to another VM as attached to our VM.
func TestFloatingIPPreviewConsistency_FreeOwnAndForeign_RUAndEN(t *testing.T) {
	const (
		ourVMID    = "00000000-0000-4000-8000-000000000f01"
		otherVMID  = "00000000-0000-4000-8000-000000000f02"
		ourIface   = "if-our-1"
		otherIface = "if-other-2"
		fipID      = "00000000-0000-4000-8000-000000000f10"
		projectID  = "00000000-0000-4000-8000-000000000f99"
	)

	cases := []struct {
		name              string
		fip               *provision.FloatingIP
		wantAttached      bool
		wantForeign       bool
		wantAction        string
		wantCreateSubEN   string
		wantCreateSubRU   string
		wantRedeploySubEN string
		wantRedeploySubRU string
	}{
		{
			name: "free_reusable",
			fip: &provision.FloatingIP{
				ID:        fipID,
				Name:      "web-fip",
				IPAddress: "203.0.113.31",
				State:     "available",
			},
			wantAttached:      false,
			wantForeign:       false,
			wantAction:        "reuse",
			wantCreateSubEN:   "existing floating IP will be reused and attached (no new floating IP will be created)",
			wantCreateSubRU:   "будет использован и привязан существующий floating IP (новый floating IP не создаётся)",
			wantRedeploySubEN: "an existing floating IP will be reused and attached (no new floating IP will be created)",
			wantRedeploySubRU: "будет использован и привязан существующий floating IP (новый floating IP не создаётся)",
		},
		{
			name: "own_attached_by_vm",
			fip: &provision.FloatingIP{
				ID:        fipID,
				Name:      "web-fip",
				IPAddress: "203.0.113.32",
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + ourVMID + `"}`),
			},
			wantAttached:      true,
			wantForeign:       false,
			wantAction:        "attached",
			wantCreateSubEN:   "existing floating IP already attached to the VM (no new floating IP will be created)",
			wantCreateSubRU:   "используется уже привязанный к ВМ floating IP (новый floating IP не создаётся)",
			wantRedeploySubEN: "existing floating IP is already attached to the VM (no new floating IP will be created)",
			wantRedeploySubRU: "к ВМ уже привязан существующий floating IP (новый floating IP не создаётся)",
		},
		{
			name: "own_attached_by_interface",
			fip: &provision.FloatingIP{
				ID:        fipID,
				Name:      "web-fip",
				IPAddress: "203.0.113.33",
				State:     "in_use",
				Interface: json.RawMessage(`{"id":"` + ourIface + `"}`),
			},
			wantAttached:      true,
			wantForeign:       false,
			wantAction:        "attached",
			wantCreateSubEN:   "existing floating IP already attached to the VM (no new floating IP will be created)",
			wantCreateSubRU:   "используется уже привязанный к ВМ floating IP (новый floating IP не создаётся)",
			wantRedeploySubEN: "existing floating IP is already attached to the VM (no new floating IP will be created)",
			wantRedeploySubRU: "к ВМ уже привязан существующий floating IP (новый floating IP не создаётся)",
		},
		{
			name: "bound_to_other_vm",
			fip: &provision.FloatingIP{
				ID:        fipID,
				Name:      "web-fip",
				IPAddress: "203.0.113.34",
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + otherVMID + `"}`),
			},
			wantAttached:      false,
			wantForeign:       true,
			wantAction:        "foreign",
			wantCreateSubEN:   "recorded floating IP is attached to another resource (no new floating IP will be created; check attachment)",
			wantCreateSubRU:   "сохранённый floating IP привязан к другому ресурсу (новый floating IP не создаётся; проверьте привязку)",
			wantRedeploySubEN: "recorded floating IP is attached to another resource (no new floating IP will be created; check attachment)",
			wantRedeploySubRU: "сохранённый floating IP привязан к другому ресурсу (новый floating IP не создаётся; проверьте привязку)",
		},
		{
			name: "bound_to_other_interface",
			fip: &provision.FloatingIP{
				ID:        fipID,
				Name:      "web-fip",
				IPAddress: "203.0.113.35",
				State:     "in_use",
				Interface: json.RawMessage(`{"id":"` + otherIface + `"}`),
			},
			wantAttached:      false,
			wantForeign:       true,
			wantAction:        "foreign",
			wantCreateSubEN:   "recorded floating IP is attached to another resource (no new floating IP will be created; check attachment)",
			wantCreateSubRU:   "сохранённый floating IP привязан к другому ресурсу (новый floating IP не создаётся; проверьте привязку)",
			wantRedeploySubEN: "recorded floating IP is attached to another resource (no new floating IP will be created; check attachment)",
			wantRedeploySubRU: "сохранённый floating IP привязан к другому ресурсу (новый floating IP не создаётся; проверьте привязку)",
		},
	}

	for _, lang := range []string{i18n.EN, i18n.RU} {
		t.Run(lang, func(t *testing.T) {
			prevLang := i18n.Lang()
			t.Cleanup(func() { i18n.SetLang(prevLang) })
			i18n.SetLang(lang)

			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					cloud := &fipPreviewConsistencyCloud{
						fip: tc.fip,
						detail: &provision.VMDetail{
							ID:    ourVMID,
							State: "active",
							Interfaces: []provision.VMInterface{{
								ID:      ourIface,
								Primary: true,
								Type:    "regular",
								State:   "created",
							}},
						},
					}
					eng := &Engine{Cloud: cloud}
					got := eng.InspectVMFloatingIPWithBase(context.Background(), projectID, projectID, ourVMID, "web", fipID, "", nil)
					if got.Attached != tc.wantAttached || got.Foreign != tc.wantForeign || got.PreviewAction() != tc.wantAction {
						t.Fatalf("InspectVMFloatingIPWithBase = %+v (action=%q), want Attached=%v Foreign=%v action=%q",
							got, got.PreviewAction(), tc.wantAttached, tc.wantForeign, tc.wantAction)
					}

					// 1) CreatePreview for new VM (non-adopt) with this FIP decision:
					// createdLine and PriceClasses must NOT include floating IP, and
					// publicIPLine must match the decision.
					pub := true
					cp := CreatePreview{
						Resource: ResourceVM,
						Name:     "web",
						PublicIP: &pub,
						VM: &deployplan.VMSpec{
							Name:   "web",
							Flavor: deployplan.FlavorSpec{Name: "low-1-1", VCPUs: 1, RAMGB: 1},
							Zone:   deployplan.RefSpec{ID: "z-1", Name: "ru.AZ-1"},
							Disk:   deployplan.DiskSpec{SizeGB: 10, Type: "SSD"},
						},
					}
					cp.SetFloatingIPAction(got.PreviewAction())
					for _, pc := range cp.PriceClasses {
						if pc.Resource == ResourceFloatingIP {
							t.Fatalf("PriceClasses unexpectedly included floating_ip for action=%q: %+v", got.PreviewAction(), cp.PriceClasses)
						}
					}
					shown := ShowCreatePreview("create", cp)
					if len(shown.Lines) == 0 {
						t.Fatalf("ShowCreatePreview returned no lines")
					}
					firstLine := shown.Lines[0]
					if strings.Contains(strings.ToLower(firstLine), "floating ip") {
						t.Fatalf("createdLine must not list floating IP for action=%q: %q", got.PreviewAction(), firstLine)
					}
					allText := strings.Join(shown.Lines, "\n")
					wantCreateSub := tc.wantCreateSubEN
					forbidCreateSub := "a floating IP will be created and attached"
					if lang == i18n.RU {
						wantCreateSub = tc.wantCreateSubRU
						forbidCreateSub = "будет создан и привязан floating IP"
					}
					if !strings.Contains(allText, wantCreateSub) {
						t.Errorf("ShowCreatePreview (%s/%s) missing %q in:\n%s", lang, tc.name, wantCreateSub, allText)
					}
					if strings.Contains(allText, forbidCreateSub) {
						t.Errorf("ShowCreatePreview (%s/%s) promised creating FIP (%q) in:\n%s", lang, tc.name, forbidCreateSub, allText)
					}
					if tc.wantForeign && (strings.Contains(allText, "already attached to the VM") || strings.Contains(allText, "уже привязанный к ВМ")) {
						t.Errorf("ShowCreatePreview (%s/%s) falsely claimed foreign FIP is attached to our VM:\n%s", lang, tc.name, allText)
					}

					// 2) CreatePreview for adopting VM: must never claim foreign FIP is attached or promise creating FIP.
					cpAdopt := cp
					cpAdopt.AdoptingVMID = ourVMID
					shownAdopt := ShowCreatePreview("continue", cpAdopt)
					adoptText := strings.Join(shownAdopt.Lines, "\n")
					if strings.Contains(adoptText, forbidCreateSub) {
						t.Errorf("adopt ShowCreatePreview (%s/%s) promised creating FIP in:\n%s", lang, tc.name, adoptText)
					}
					if !strings.Contains(adoptText, wantCreateSub) {
						t.Errorf("adopt ShowCreatePreview (%s/%s) missing %q in:\n%s", lang, tc.name, wantCreateSub, adoptText)
					}

					// 3) Redeploy preview + addRedeployFloatingIPPreview: must reflect actual decision.
					rec := &state.DeploymentRecord{
						ID:        ourVMID,
						VMID:      ourVMID,
						VMName:    "web",
						ProjectID: projectID,
						Status:    "running",
					}
					rp := redeployPreview(rec, projectID, "config", true, false, false, nil)
					addRedeployFloatingIPPreview(&rp, got)
					rpText := strings.Join(rp.Lines, "\n")
					wantRedeploySub := tc.wantRedeploySubEN
					forbidRedeploySub := "a floating IP is created and attached"
					if lang == i18n.RU {
						wantRedeploySub = tc.wantRedeploySubRU
						forbidRedeploySub = "будет создан и привязан floating IP"
					}
					if !strings.Contains(rpText, wantRedeploySub) {
						t.Errorf("redeployPreview (%s/%s) missing %q in:\n%s", lang, tc.name, wantRedeploySub, rpText)
					}
					if strings.Contains(rpText, forbidRedeploySub) {
						t.Errorf("redeployPreview (%s/%s) promised creating FIP (%q) in:\n%s", lang, tc.name, forbidRedeploySub, rpText)
					}
					details, _ := rp.Details.(map[string]any)
					creates, _ := details["creates"].([]string)
					if len(creates) != 0 {
						t.Errorf("redeployPreview (%s/%s) details[creates] = %v, want empty", lang, tc.name, creates)
					}
				})
			}
		})
	}
}

type fipReadTimeoutCloud struct {
	provision.CloudAPI
	fip       *provision.FloatingIP
	list      []*provision.FloatingIP
	fipErr    error
	detailErr error
}

func (c *fipReadTimeoutCloud) ListFloatingIPs(context.Context, string) ([]*provision.FloatingIP, error) {
	return c.list, nil
}

func (c *fipReadTimeoutCloud) GetFloatingIP(context.Context, string) (*provision.FloatingIP, error) {
	if c.fipErr != nil {
		return nil, c.fipErr
	}
	return c.fip, nil
}

func (c *fipReadTimeoutCloud) GetVMDetail(context.Context, string) (*provision.VMDetail, error) {
	if c.detailErr != nil {
		return nil, c.detailErr
	}
	return &provision.VMDetail{}, nil
}

// When reading a recorded floating IP card or the VM interface fails/times out,
// InspectVMFloatingIPWithBase must preserve the error and report Checked=false
// without promising Reused=true or floating_ip_action="reuse".
func TestInspectVMFloatingIP_ReadTimeoutMarksUnchecked(t *testing.T) {
	const (
		projectID = "00000000-0000-4000-8000-000000000001"
		vmID      = "00000000-0000-4000-8000-0000000000a1"
		fipID     = "00000000-0000-4000-8000-0000000000f1"
		ifaceID   = "00000000-0000-4000-8000-0000000000b1"
	)

	t.Run("get_floating_ip_timeout", func(t *testing.T) {
		eng := &Engine{Cloud: &fipReadTimeoutCloud{fipErr: context.DeadlineExceeded}}
		got := eng.InspectVMFloatingIPWithBase(context.Background(), projectID, projectID, vmID, "web", fipID, "", nil)
		if got.Checked {
			t.Fatalf("Checked = true on GetFloatingIP timeout, want false (%+v)", got)
		}
		if got.Err == nil {
			t.Fatalf("Err = nil on GetFloatingIP timeout, want non-nil (%+v)", got)
		}
		if got.Reused || got.PreviewAction() == "reuse" {
			t.Fatalf("GetFloatingIP timeout promised reuse: %+v action=%q", got, got.PreviewAction())
		}
	})

	t.Run("get_vm_detail_timeout", func(t *testing.T) {
		eng := &Engine{Cloud: &fipReadTimeoutCloud{
			fip: &provision.FloatingIP{
				ID:        fipID,
				Name:      "web-fip",
				IPAddress: "203.0.113.55",
				State:     "in_use",
				Interface: json.RawMessage(`{"id":"` + ifaceID + `"}`),
			},
			detailErr: context.DeadlineExceeded,
		}}
		got := eng.InspectVMFloatingIPWithBase(context.Background(), projectID, projectID, vmID, "web", fipID, "", nil)
		if got.Checked {
			t.Fatalf("Checked = true on GetVMDetail timeout, want false (%+v)", got)
		}
		if got.Err == nil {
			t.Fatalf("Err = nil on GetVMDetail timeout, want non-nil (%+v)", got)
		}
		if got.Reused || got.PreviewAction() == "reuse" {
			t.Fatalf("GetVMDetail timeout promised reuse: %+v action=%q", got, got.PreviewAction())
		}
	})

	t.Run("lost_receipt_get_vm_detail_timeout", func(t *testing.T) {
		const attempt = "evo-fip-attempt-1"
		fip := &provision.FloatingIP{
			ID:          fipID,
			Name:        "web-fip",
			Description: attempt,
			IPAddress:   "203.0.113.56",
			State:       "available",
		}
		sf := &state.File{
			Version: state.CurrentVersion,
			LostFloatingIPs: []state.LostFloatingIP{{
				ID:        fipID,
				Name:      "web-fip",
				Attempt:   attempt,
				ProjectID: projectID,
				VMName:    "web",
				VMID:      vmID,
			}},
		}
		eng := &Engine{Cloud: &fipReadTimeoutCloud{
			list:      []*provision.FloatingIP{fip},
			detailErr: context.DeadlineExceeded,
		}}
		got := eng.InspectVMFloatingIPWithBase(context.Background(), projectID, projectID, vmID, "web", "", "", sf)
		if got.Checked {
			t.Fatalf("Checked = true on LostFloatingIPs + GetVMDetail timeout, want false (%+v)", got)
		}
		if got.Err == nil {
			t.Fatalf("Err = nil on LostFloatingIPs + GetVMDetail timeout, want non-nil (%+v)", got)
		}
		if got.Reused || got.PreviewAction() == "reuse" {
			t.Fatalf("LostFloatingIPs + GetVMDetail timeout promised reuse: %+v action=%q", got, got.PreviewAction())
		}
	})
}
