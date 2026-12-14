// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/deployplan"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

type fipRetryCloud struct {
	*faultCloud
	mu         sync.Mutex
	createVMs  int
	createFIPs int
	mode       string // "refuse", "lost", "ok"
	lostFIP    *provision.FloatingIP
	lostListed bool
	successFIP *provision.FloatingIP
}

func (c *fipRetryCloud) CreateVM(ctx context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
	c.mu.Lock()
	c.createVMs++
	c.mu.Unlock()
	return c.faultCloud.CreateVM(ctx, req)
}

func (c *fipRetryCloud) CreateFloatingIP(_ context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.createFIPs++
	switch c.mode {
	case "refuse":
		return nil, clierrors.Wrap(clierrors.CodeAPIError, "bad request", "", &provision.StatusError{Status: http.StatusBadRequest, Body: "refused"})
	case "lost":
		c.lostFIP = &provision.FloatingIP{
			ID:          "00000000-0000-4000-8000-00000000a501",
			Name:        req.Name,
			Description: req.Description,
			IPAddress:   "203.0.113.51",
			State:       "in_use",
			Interface:   json.RawMessage(`{"id":"` + req.InterfaceID + `"}`),
		}
		return nil, clierrors.Wrap(clierrors.CodeAPIError, "service unavailable", "", &provision.StatusError{Status: http.StatusServiceUnavailable, Body: "unavailable"})
	default:
		fip := &provision.FloatingIP{
			ID:          "00000000-0000-4000-8000-00000000a502",
			Name:        req.Name,
			Description: req.Description,
			IPAddress:   "203.0.113.52",
			State:       "in_use",
			Interface:   json.RawMessage(`{"id":"` + req.InterfaceID + `"}`),
		}
		c.successFIP = fip
		return fip, nil
	}
}

func (c *fipRetryCloud) ListFloatingIPs(context.Context, string) ([]*provision.FloatingIP, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []*provision.FloatingIP
	if c.lostFIP != nil && c.lostListed {
		cp := *c.lostFIP
		out = append(out, &cp)
	}
	if c.successFIP != nil {
		cp := *c.successFIP
		out = append(out, &cp)
	}
	return out, nil
}

func TestDeployApply_FIPFailure_SurfaceHintsAndWorkingRetry(t *testing.T) {
	prevLang := i18n.Lang()
	prevWait := deployplan.SSHPortWait
	prevLookup := deployplan.FIPLookupInterval
	prevDial := deployplan.DialSSH
	deployplan.SSHPortWait = time.Millisecond
	deployplan.FIPLookupInterval = time.Millisecond
	deployplan.DialSSH = func(context.Context, string, time.Duration) error { return nil }
	t.Cleanup(func() {
		i18n.SetLang(prevLang)
		deployplan.SSHPortWait = prevWait
		deployplan.FIPLookupInterval = prevLookup
		deployplan.DialSSH = prevDial
	})

	surfaces := []struct {
		name string
		cli  bool
		lang string
	}{
		{name: "cli_ru", cli: true, lang: i18n.RU},
		{name: "cli_en", cli: true, lang: i18n.EN},
		{name: "mcp_en", cli: false, lang: i18n.EN},
	}

	t.Run("refused_fip_keeps_plan_and_retry_attaches_without_duplicate_vm", func(t *testing.T) {
		for _, surf := range surfaces {
			t.Run(surf.name, func(t *testing.T) {
				i18n.SetLang(surf.lang)
				base := &faultCloud{}
				cloud := &fipRetryCloud{faultCloud: base, mode: "refuse"}
				r, dir := faultToolsRegistryOver(t, cloud)

				plan := withOwnerSSHKey(faultPlan())
				plan.Network.FloatingIP = true
				if err := deployplan.Save(dir, plan); err != nil {
					t.Fatal(err)
				}

				ctx := context.Background()
				if surf.cli {
					ctx = WithCaller(ctx, &Caller{})
				}

				// Call 1: VM created and running, floating IP create refused.
				text1, isErr1 := r.handlers["deploy_apply"](ctx, map[string]any{"plan_id": plan.PlanID, "confirmed": true})
				if isErr1 {
					t.Fatalf("call 1 returned error: %s", text1)
				}
				var m1 map[string]any
				if err := json.Unmarshal([]byte(text1), &m1); err != nil {
					t.Fatalf("call 1 invalid JSON: %v (%s)", err, text1)
				}
				vmID, _ := m1["vm_id"].(string)
				note1, _ := m1["note"].(string)
				if m1["status"] != "running" || vmID == "" || m1["public_ip"] != nil || m1["floating_ip_id"] != nil {
					t.Fatalf("call 1 unexpected result: %s", text1)
				}
				if m1["plan_id"] != plan.PlanID {
					t.Errorf("call 1 missing kept plan_id=%s: %s", plan.PlanID, text1)
				}
				if deployplan.Gone(dir, plan.PlanID) {
					t.Fatalf("plan %s was deleted before FIP was resolved", plan.PlanID)
				}

				if surf.cli {
					wantCmd := "evo deploy apply " + plan.PlanID
					if !strings.Contains(note1, wantCmd) {
						t.Errorf("%s note missing %q: %q", surf.name, wantCmd, note1)
					}
					for _, deny := range []string{"deploy_apply", "list_floating_ips"} {
						if strings.Contains(note1, deny) {
							t.Errorf("%s note leaked MCP tool name %q: %q", surf.name, deny, note1)
						}
					}
				} else {
					if !strings.Contains(note1, "deploy_apply") {
						t.Errorf("%s note missing deploy_apply: %q", surf.name, note1)
					}
					if strings.Contains(note1, "evo deploy apply") {
						t.Errorf("%s note leaked CLI command: %q", surf.name, note1)
					}
				}

				// Cloud now allows FIP creation. Execute the suggested continuation!
				cloud.mu.Lock()
				cloud.mode = "ok"
				cloud.mu.Unlock()

				text2, isErr2 := r.handlers["deploy_apply"](ctx, map[string]any{"plan_id": plan.PlanID, "confirmed": true})
				if isErr2 {
					t.Fatalf("call 2 (suggested continuation) failed: %s", text2)
				}
				var m2 map[string]any
				if err := json.Unmarshal([]byte(text2), &m2); err != nil {
					t.Fatalf("call 2 invalid JSON: %v (%s)", err, text2)
				}
				if m2["status"] != "running" || m2["vm_id"] != vmID || m2["public_ip"] != "203.0.113.52" || m2["floating_ip_id"] != "00000000-0000-4000-8000-00000000a502" {
					t.Fatalf("call 2 unexpected result: %s", text2)
				}
				if !deployplan.Gone(dir, plan.PlanID) {
					t.Errorf("plan %s should be deleted after FIP succeeded", plan.PlanID)
				}
				if cloud.createVMs != 1 {
					t.Fatalf("CreateVM calls = %d, want 1 (no duplicate VM)", cloud.createVMs)
				}
				if cloud.createFIPs != 2 {
					t.Fatalf("CreateFloatingIP calls = %d, want 2 (1 refused + 1 created)", cloud.createFIPs)
				}
				sf, err := state.Read(state.DefaultPath(dir))
				if err != nil {
					t.Fatal(err)
				}
				rec := sf.FindDeployment(vmID)
				if rec == nil || rec.VMIP != "203.0.113.52" || rec.FloatingIPID != "00000000-0000-4000-8000-00000000a502" || rec.Status != "running" {
					t.Fatalf("final state record = %+v, want running with confirmed IP and FIP ID", rec)
				}

				// Call 3: plan is now finalized and gone -> NOT_FOUND ("applied").
				text3, isErr3 := r.handlers["deploy_apply"](ctx, map[string]any{"plan_id": plan.PlanID, "confirmed": true})
				if !isErr3 || !strings.Contains(text3, clierrors.CodeNotFound) {
					t.Fatalf("call 3 after finalized plan = (err=%v) %s, want NOT_FOUND", isErr3, text3)
				}
			})
		}
	})

	t.Run("lost_fip_keeps_plan_and_retry_settles_without_duplicate_fip", func(t *testing.T) {
		for _, surf := range surfaces {
			t.Run(surf.name, func(t *testing.T) {
				i18n.SetLang(surf.lang)
				base := &faultCloud{}
				cloud := &fipRetryCloud{faultCloud: base, mode: "lost"}
				r, dir := faultToolsRegistryOver(t, cloud)

				plan := withOwnerSSHKey(faultPlan())
				plan.Network.FloatingIP = true
				if err := deployplan.Save(dir, plan); err != nil {
					t.Fatal(err)
				}

				ctx := context.Background()
				if surf.cli {
					ctx = WithCaller(ctx, &Caller{})
				}

				// Call 1: VM created and running, FIP create response lost and unlisted.
				text1, isErr1 := r.handlers["deploy_apply"](ctx, map[string]any{"plan_id": plan.PlanID, "confirmed": true})
				if isErr1 {
					t.Fatalf("call 1 returned error: %s", text1)
				}
				var m1 map[string]any
				if err := json.Unmarshal([]byte(text1), &m1); err != nil {
					t.Fatalf("call 1 invalid JSON: %v (%s)", err, text1)
				}
				vmID, _ := m1["vm_id"].(string)
				note1, _ := m1["note"].(string)
				if m1["status"] != "running" || vmID == "" || m1["lost_floating_ip"] == nil || m1["floating_ip_id"] != nil {
					t.Fatalf("call 1 unexpected result: %s", text1)
				}
				if deployplan.Gone(dir, plan.PlanID) {
					t.Fatalf("plan %s was deleted while lost FIP remained unresolved", plan.PlanID)
				}

				if surf.cli {
					for _, want := range []string{"evo vpc fips", "evo deploy apply " + plan.PlanID} {
						if !strings.Contains(note1, want) {
							t.Errorf("%s lost-FIP note missing %q: %q", surf.name, want, note1)
						}
					}
					for _, deny := range []string{"deploy_apply", "list_floating_ips"} {
						if strings.Contains(note1, deny) {
							t.Errorf("%s lost-FIP note leaked MCP tool name %q: %q", surf.name, deny, note1)
						}
					}
				} else {
					for _, want := range []string{"list_floating_ips", "deploy_apply"} {
						if !strings.Contains(note1, want) {
							t.Errorf("%s lost-FIP note missing %q: %q", surf.name, want, note1)
						}
					}
					for _, deny := range []string{"evo vpc fips", "evo deploy apply"} {
						if strings.Contains(note1, deny) {
							t.Errorf("%s lost-FIP note leaked CLI command %q: %q", surf.name, deny, note1)
						}
					}
				}

				// The cloud now lists the lost FIP bound to the VM's interface.
				cloud.mu.Lock()
				cloud.lostListed = true
				cloud.mu.Unlock()

				// Call 2: Execute the suggested continuation -> settles existing FIP, 0 duplicate VMs or FIPs.
				text2, isErr2 := r.handlers["deploy_apply"](ctx, map[string]any{"plan_id": plan.PlanID, "confirmed": true})
				if isErr2 {
					t.Fatalf("call 2 (suggested continuation) failed: %s", text2)
				}
				var m2 map[string]any
				if err := json.Unmarshal([]byte(text2), &m2); err != nil {
					t.Fatalf("call 2 invalid JSON: %v (%s)", err, text2)
				}
				if m2["status"] != "running" || m2["vm_id"] != vmID || m2["public_ip"] != "203.0.113.51" || m2["floating_ip_id"] != "00000000-0000-4000-8000-00000000a501" {
					t.Fatalf("call 2 unexpected result: %s", text2)
				}
				if !deployplan.Gone(dir, plan.PlanID) {
					t.Errorf("plan %s should be deleted after lost FIP settled", plan.PlanID)
				}
				if cloud.createVMs != 1 {
					t.Fatalf("CreateVM calls = %d, want 1 (no duplicate VM)", cloud.createVMs)
				}
				if cloud.createFIPs != 1 {
					t.Fatalf("CreateFloatingIP calls = %d, want 1 (no second FIP reserved)", cloud.createFIPs)
				}
				sf, err := state.Read(state.DefaultPath(dir))
				if err != nil {
					t.Fatal(err)
				}
				rec := sf.FindDeployment(vmID)
				if rec == nil || rec.VMIP != "203.0.113.51" || rec.FloatingIPID != "00000000-0000-4000-8000-00000000a501" || len(sf.LostFloatingIPs) != 0 {
					t.Fatalf("final state = rec=%+v lost=%+v, want settled FIP and empty LostFloatingIPs", rec, sf.LostFloatingIPs)
				}
			})
		}
	})
}
