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
	mu           sync.Mutex
	createVMs    int
	createFIPs   int
	mode         string // "refuse", "lost", "ok"
	lostFIP      *provision.FloatingIP
	lostListed   bool
	successFIP   *provision.FloatingIP
	createdFIP   *provision.FloatingIP
	getFIPCard   *provision.FloatingIP
	fipCards     map[string]*provision.FloatingIP
	ifaceFIPCard *provision.IfaceFloatingIP
	extraIfaces  []provision.VMInterface
}

func (c *fipRetryCloud) GetFloatingIP(ctx context.Context, id string) (*provision.FloatingIP, error) {
	c.mu.Lock()
	if f, ok := c.fipCards[id]; ok && f != nil {
		cp := *f
		c.mu.Unlock()
		return &cp, nil
	}
	if c.getFIPCard != nil {
		cp := *c.getFIPCard
		c.mu.Unlock()
		return &cp, nil
	}
	if c.lostFIP != nil && c.lostFIP.ID == id {
		cp := *c.lostFIP
		c.mu.Unlock()
		return &cp, nil
	}
	if c.successFIP != nil && c.successFIP.ID == id {
		cp := *c.successFIP
		c.mu.Unlock()
		return &cp, nil
	}
	c.mu.Unlock()
	return c.faultCloud.GetFloatingIP(ctx, id)
}

func (c *fipRetryCloud) GetVMDetail(ctx context.Context, id string) (*provision.VMDetail, error) {
	d, err := c.faultCloud.GetVMDetail(ctx, id)
	if err != nil || d == nil {
		return d, err
	}
	c.mu.Lock()
	ifaceFIP := c.ifaceFIPCard
	extra := append([]provision.VMInterface(nil), c.extraIfaces...)
	c.mu.Unlock()
	if ifaceFIP != nil && len(d.Interfaces) > 0 {
		cp := *ifaceFIP
		d.Interfaces[0].FloatingIP = &cp
	}
	if len(extra) > 0 {
		d.Interfaces = append(extra, d.Interfaces...)
	}
	return d, nil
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
		if c.createdFIP != nil {
			cp := *c.createdFIP
			if cp.Name == "" {
				cp.Name = req.Name
			}
			if cp.Description == "" {
				cp.Description = req.Description
			}
			if len(cp.Interface) == 0 && req.InterfaceID != "" {
				cp.Interface = json.RawMessage(`{"id":"` + req.InterfaceID + `"}`)
			}
			c.successFIP = &cp
			return &cp, nil
		}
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

// Renaming the VM in the cloud after a floating IP failure must not cause the
// suggested deploy_apply retry (with or without explicit vm_id) to create a
// second billable VM.
func TestDeployApply_FIPFailure_RenamedVMRetryDoesNotCreateSecondVM(t *testing.T) {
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
		name      string
		cli       bool
		lang      string
		passVMID  bool
		renameNew string
	}{
		{name: "cli_ru_with_vm_id", cli: true, lang: i18n.RU, passVMID: true, renameNew: "web-renamed-ru"},
		{name: "cli_en_with_vm_id", cli: true, lang: i18n.EN, passVMID: true, renameNew: "web-renamed-en"},
		{name: "mcp_en_with_vm_id", cli: false, lang: i18n.EN, passVMID: true, renameNew: "web-renamed-mcp"},
		{name: "cli_en_without_vm_id_bound_by_state", cli: true, lang: i18n.EN, passVMID: false, renameNew: "web-renamed-state"},
	}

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

			// Call 1: VM created, FIP creation refused.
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
			if vmID == "" {
				t.Fatalf("call 1 missing vm_id: %s", text1)
			}
			if surf.cli {
				wantCmd := "evo deploy apply " + plan.PlanID + " --vm-id " + vmID
				if !strings.Contains(note1, wantCmd) {
					t.Errorf("%s note missing targeted retry %q: %q", surf.name, wantCmd, note1)
				}
			} else {
				for _, want := range []string{"deploy_apply", plan.PlanID, "vm_id " + vmID} {
					if !strings.Contains(note1, want) {
						t.Errorf("%s note missing %q: %q", surf.name, want, note1)
					}
				}
			}

			// Rename the VM in the cloud between attempts and allow FIP creation.
			base.mu.Lock()
			if len(base.vms) != 1 {
				base.mu.Unlock()
				t.Fatalf("expected 1 VM in cloud, got %d", len(base.vms))
			}
			base.vms[0].Name = surf.renameNew
			base.mu.Unlock()
			cloud.mu.Lock()
			cloud.mode = "ok"
			cloud.mu.Unlock()

			// Call 2: Execute the suggested continuation (with vm_id or via plan->vm_id binding).
			args2 := map[string]any{"plan_id": plan.PlanID, "confirmed": true}
			if surf.passVMID {
				args2["vm_id"] = vmID
			}
			text2, isErr2 := r.handlers["deploy_apply"](ctx, args2)
			if isErr2 {
				t.Fatalf("call 2 failed on renamed VM: %s", text2)
			}
			var m2 map[string]any
			if err := json.Unmarshal([]byte(text2), &m2); err != nil {
				t.Fatalf("call 2 invalid JSON: %v (%s)", err, text2)
			}
			if m2["vm_id"] != vmID || m2["public_ip"] != "203.0.113.52" {
				t.Fatalf("call 2 unexpected result: %s", text2)
			}
			if cloud.createVMs != 1 {
				t.Fatalf("CreateVM called %d times, want 1 (renamed VM must not be duplicated)", cloud.createVMs)
			}
		})
	}
}

// Sequence lost -> attaching (without public_ip) -> in_use (with public_ip and
// binding) on CLI and MCP must keep the plan file until FIP readiness is
// confirmed, reuse the recorded FloatingIPID without reserving a second FIP,
// skip SSH until confirmed, and delete the plan only after readiness.
func TestDeployApply_LostFIP_AttachingWithoutIP_KeepsPlanUntilInUse(t *testing.T) {
	prevLang := i18n.Lang()
	prevWait := deployplan.SSHPortWait
	prevLookup := deployplan.FIPLookupInterval
	prevDial := deployplan.DialSSH
	deployplan.SSHPortWait = time.Millisecond
	deployplan.FIPLookupInterval = time.Millisecond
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

	for _, surf := range surfaces {
		t.Run(surf.name, func(t *testing.T) {
			i18n.SetLang(surf.lang)
			sshCalls := 0
			deployplan.DialSSH = func(context.Context, string, time.Duration) error {
				sshCalls++
				return nil
			}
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

			// Step 1: lost create (unlisted).
			text1, isErr1 := r.handlers["deploy_apply"](ctx, map[string]any{"plan_id": plan.PlanID, "confirmed": true})
			if isErr1 {
				t.Fatalf("step 1 (lost) failed: %s", text1)
			}
			var m1 map[string]any
			if err := json.Unmarshal([]byte(text1), &m1); err != nil {
				t.Fatal(err)
			}
			vmID, _ := m1["vm_id"].(string)
			if deployplan.Gone(dir, plan.PlanID) || sshCalls != 0 {
				t.Fatalf("after step 1 (lost): gone=%v sshCalls=%d, want plan kept and 0 SSH", deployplan.Gone(dir, plan.PlanID), sshCalls)
			}

			// Step 2: FIP appears in state=attaching without public_ip or binding.
			cloud.mu.Lock()
			cloud.lostFIP.State = "attaching"
			cloud.lostFIP.IPAddress = ""
			cloud.lostFIP.Interface = nil
			cloud.lostFIP.VM = nil
			cloud.lostListed = true
			cloud.mu.Unlock()

			text2, isErr2 := r.handlers["deploy_apply"](ctx, map[string]any{"plan_id": plan.PlanID, "vm_id": vmID, "confirmed": true})
			if isErr2 {
				t.Fatalf("step 2 (attaching) failed: %s", text2)
			}
			var m2 map[string]any
			if err := json.Unmarshal([]byte(text2), &m2); err != nil {
				t.Fatal(err)
			}
			fipID := "00000000-0000-4000-8000-00000000a501"
			if m2["floating_ip_id"] != fipID || m2["public_ip"] != nil || m2["plan_id"] != plan.PlanID {
				t.Fatalf("step 2 (attaching) unexpected answer: %s", text2)
			}
			if deployplan.Gone(dir, plan.PlanID) {
				t.Fatalf("plan %s was deleted while FIP was still attaching without public_ip", plan.PlanID)
			}
			if sshCalls != 0 {
				t.Fatalf("SSH was dialed (%d times) while FIP was still attaching", sshCalls)
			}
			if cloud.createVMs != 1 || cloud.createFIPs != 1 {
				t.Fatalf("after step 2: createVMs=%d createFIPs=%d, want 1/1", cloud.createVMs, cloud.createFIPs)
			}
			sf2, err := state.Read(state.DefaultPath(dir))
			if err != nil {
				t.Fatal(err)
			}
			if rec := sf2.FindDeployment(vmID); rec == nil || rec.FloatingIPID != fipID || rec.VMIP != "" {
				t.Fatalf("state after step 2 = %+v, want saved FloatingIPID=%s and empty VMIP", rec, fipID)
			}

			// Step 3: FIP transitions to in_use with public_ip and confirmed VM binding.
			cloud.mu.Lock()
			cloud.lostFIP.State = "in_use"
			cloud.lostFIP.IPAddress = "203.0.113.51"
			cloud.lostFIP.VM = json.RawMessage(`{"id":"` + vmID + `"}`)
			cloud.mu.Unlock()

			text3, isErr3 := r.handlers["deploy_apply"](ctx, map[string]any{"plan_id": plan.PlanID, "vm_id": vmID, "confirmed": true})
			if isErr3 {
				t.Fatalf("step 3 (in_use) failed: %s", text3)
			}
			var m3 map[string]any
			if err := json.Unmarshal([]byte(text3), &m3); err != nil {
				t.Fatal(err)
			}
			if m3["status"] != "running" || m3["public_ip"] != "203.0.113.51" || m3["floating_ip_id"] != fipID {
				t.Fatalf("step 3 (in_use) unexpected answer: %s", text3)
			}
			if !deployplan.Gone(dir, plan.PlanID) {
				t.Fatalf("plan %s should be deleted once FIP is confirmed in_use with public_ip", plan.PlanID)
			}
			if sshCalls == 0 {
				t.Fatalf("expected SSH port check after FIP became confirmed in_use")
			}
			if cloud.createVMs != 1 || cloud.createFIPs != 1 {
				t.Fatalf("after step 3: createVMs=%d createFIPs=%d, want 1/1 (zero second CreateFloatingIP)", cloud.createVMs, cloud.createFIPs)
			}
		})
	}
}

// deploy_apply must apply the same strict floating IP verification before SSH:
// missing state, in_use without VM/interface binding, foreign/conflicting owner,
// and interface FIP ID mismatch must all stop before SSH with API_ERROR,
// status=partial, saved floating_ip_id, and 0 DialSSH calls.
func TestDeployApply_UnconfirmedOrContradictoryFIPStopsBeforeSSH(t *testing.T) {
	prevLang := i18n.Lang()
	prevWait := deployplan.SSHPortWait
	prevLookup := deployplan.FIPLookupInterval
	prevDial := deployplan.DialSSH
	deployplan.SSHPortWait = time.Millisecond
	deployplan.FIPLookupInterval = time.Millisecond
	t.Cleanup(func() {
		i18n.SetLang(prevLang)
		deployplan.SSHPortWait = prevWait
		deployplan.FIPLookupInterval = prevLookup
		deployplan.DialSSH = prevDial
	})

	const (
		fipUUID      = "00000000-0000-4000-8000-00000000a601"
		otherFIPUUID = "00000000-0000-4000-8000-00000000a699"
		otherVMUUID  = "00000000-0000-4000-8000-00000000a688"
		otherIface   = "00000000-0000-4000-8000-00000000a677"
	)

	cases := []struct {
		name      string
		setup     func(cloud *fipRetryCloud)
		wantFIPID string
	}{
		{
			name: "missing_state",
			setup: func(cloud *fipRetryCloud) {
				cloud.ifaceFIPCard = &provision.IfaceFloatingIP{ID: fipUUID, IPAddress: "203.0.113.61"}
				cloud.getFIPCard = &provision.FloatingIP{
					ID:        fipUUID,
					IPAddress: "203.0.113.61",
					State:     "",
					Interface: json.RawMessage(`{"id":"` + faultID(0x50) + `"}`),
				}
			},
			wantFIPID: fipUUID,
		},
		{
			name: "in_use_without_vm_or_interface_binding",
			setup: func(cloud *fipRetryCloud) {
				cloud.ifaceFIPCard = &provision.IfaceFloatingIP{ID: fipUUID, IPAddress: "203.0.113.62", State: "in_use"}
				cloud.getFIPCard = &provision.FloatingIP{
					ID:        fipUUID,
					IPAddress: "203.0.113.62",
					State:     "in_use",
				}
			},
			wantFIPID: fipUUID,
		},
		{
			name: "card_points_to_other_vm_and_interface",
			setup: func(cloud *fipRetryCloud) {
				cloud.ifaceFIPCard = &provision.IfaceFloatingIP{ID: fipUUID, IPAddress: "203.0.113.63", State: "in_use"}
				cloud.getFIPCard = &provision.FloatingIP{
					ID:        fipUUID,
					IPAddress: "203.0.113.63",
					State:     "in_use",
					VM:        json.RawMessage(`{"id":"` + otherVMUUID + `"}`),
					Interface: json.RawMessage(`{"id":"` + otherIface + `","vm_id":"` + otherVMUUID + `"}`),
				}
			},
			wantFIPID: fipUUID,
		},
		{
			name: "interface_fip_id_mismatches_card_id",
			setup: func(cloud *fipRetryCloud) {
				cloud.ifaceFIPCard = &provision.IfaceFloatingIP{ID: fipUUID, IPAddress: "203.0.113.64", State: "in_use"}
				cloud.getFIPCard = &provision.FloatingIP{
					ID:        otherFIPUUID,
					IPAddress: "203.0.113.64",
					State:     "in_use",
					VM:        json.RawMessage(`{"id":"` + faultID(0x11) + `"}`),
				}
			},
			wantFIPID: fipUUID,
		},
		{
			name: "fetched_whitespace_tab_ip_address",
			setup: func(cloud *fipRetryCloud) {
				cloud.ifaceFIPCard = &provision.IfaceFloatingIP{ID: fipUUID, IPAddress: " \t ", State: "in_use"}
				cloud.getFIPCard = &provision.FloatingIP{
					ID:        fipUUID,
					IPAddress: " \t ",
					State:     "in_use",
					VM:        json.RawMessage(`{"id":"` + faultID(0x11) + `"}`),
					Interface: json.RawMessage(`{"id":"` + faultID(0x50) + `"}`),
				}
			},
			wantFIPID: fipUUID,
		},
		{
			name: "fetched_invalid_ip_address",
			setup: func(cloud *fipRetryCloud) {
				cloud.ifaceFIPCard = &provision.IfaceFloatingIP{ID: fipUUID, IPAddress: "not-an-ip", State: "in_use"}
				cloud.getFIPCard = &provision.FloatingIP{
					ID:        fipUUID,
					IPAddress: "not-an-ip",
					State:     "in_use",
					VM:        json.RawMessage(`{"id":"` + faultID(0x11) + `"}`),
					Interface: json.RawMessage(`{"id":"` + faultID(0x50) + `"}`),
				}
			},
			wantFIPID: fipUUID,
		},
		{
			name: "created_whitespace_tab_ip_address",
			setup: func(cloud *fipRetryCloud) {
				cloud.createdFIP = &provision.FloatingIP{
					ID:        fipUUID,
					IPAddress: " \t ",
					State:     "in_use",
					VM:        json.RawMessage(`{"id":"` + faultID(0x11) + `"}`),
				}
			},
			wantFIPID: fipUUID,
		},
		{
			name: "created_invalid_ip_address",
			setup: func(cloud *fipRetryCloud) {
				cloud.createdFIP = &provision.FloatingIP{
					ID:        fipUUID,
					IPAddress: "999.999.999.999",
					State:     "in_use",
					VM:        json.RawMessage(`{"id":"` + faultID(0x11) + `"}`),
				}
			},
			wantFIPID: fipUUID,
		},
	}

	for _, tc := range cases {
		for _, cli := range []bool{false, true} {
			surf := "mcp"
			if cli {
				surf = "cli"
			}
			t.Run(tc.name+"/"+surf, func(t *testing.T) {
				i18n.SetLang(i18n.EN)
				sshCalls := 0
				deployplan.DialSSH = func(context.Context, string, time.Duration) error {
					sshCalls++
					return nil
				}
				base := &faultCloud{}
				cloud := &fipRetryCloud{faultCloud: base, mode: "ok"}
				tc.setup(cloud)
				r, dir := faultToolsRegistryOver(t, cloud)

				plan := withOwnerSSHKey(faultPlan())
				plan.Network.FloatingIP = true
				if err := deployplan.Save(dir, plan); err != nil {
					t.Fatal(err)
				}
				ctx := context.Background()
				if cli {
					ctx = WithCaller(ctx, &Caller{})
				}

				text, isErr := r.handlers["deploy_apply"](ctx, map[string]any{"plan_id": plan.PlanID, "confirmed": true})
				if !isErr {
					t.Fatalf("%s/%s: expected error before SSH, got success: %s", tc.name, surf, text)
				}
				if sshCalls != 0 {
					t.Fatalf("%s/%s: SSH dialed %d times, want 0", tc.name, surf, sshCalls)
				}
				var m map[string]any
				if err := json.Unmarshal([]byte(text), &m); err != nil {
					t.Fatalf("invalid JSON: %v (%s)", err, text)
				}
				if m["reason"] != clierrors.CodeAPIError {
					t.Errorf("reason = %v, want %s (%s)", m["reason"], clierrors.CodeAPIError, text)
				}
				if m["status"] != "partial" {
					t.Errorf("status = %v, want partial (%s)", m["status"], text)
				}
				if m["floating_ip_id"] != tc.wantFIPID {
					t.Errorf("floating_ip_id = %v, want %s (%s)", m["floating_ip_id"], tc.wantFIPID, text)
				}
				if deployplan.Gone(dir, plan.PlanID) {
					t.Errorf("plan %s must not be deleted after partial FIP verification failure", plan.PlanID)
				}
				vmID, _ := m["vm_id"].(string)
				sf, err := state.Read(state.DefaultPath(dir))
				if err != nil {
					t.Fatal(err)
				}
				if rec := sf.FindDeployment(vmID); rec == nil || rec.FloatingIPID != tc.wantFIPID || rec.VMIP != "" {
					t.Fatalf("state record = %+v, want FloatingIPID=%s and empty VMIP", rec, tc.wantFIPID)
				}
			})
		}
	}
}

// When local state already records RecordedFIPID=A for a plan's VM, a retry
// must never adopt a different FIP B found on the primary or secondary
// interface, must keep RecordedFIPID=A and the plan file, and must perform 0
// SSH dials and 0 second floating IP reservations.
func TestDeployApply_RecordedFIPPriorityOverDifferentInterfaceFIP(t *testing.T) {
	prevLang := i18n.Lang()
	prevWait := deployplan.SSHPortWait
	prevLookup := deployplan.FIPLookupInterval
	prevDial := deployplan.DialSSH
	deployplan.SSHPortWait = time.Millisecond
	deployplan.FIPLookupInterval = time.Millisecond
	t.Cleanup(func() {
		i18n.SetLang(prevLang)
		deployplan.SSHPortWait = prevWait
		deployplan.FIPLookupInterval = prevLookup
		deployplan.DialSSH = prevDial
	})

	const (
		fipA    = "00000000-0000-4000-8000-00000000a701"
		fipB    = "00000000-0000-4000-8000-00000000a702"
		secIfID = "00000000-0000-4000-8000-00000000a709"
	)

	t.Run("primary_interface_has_different_fip_stops_partial_preserving_recorded_id", func(t *testing.T) {
		for _, cli := range []bool{false, true} {
			surf := "mcp"
			if cli {
				surf = "cli"
			}
			t.Run(surf, func(t *testing.T) {
				i18n.SetLang(i18n.EN)
				sshCalls := 0
				deployplan.DialSSH = func(context.Context, string, time.Duration) error {
					sshCalls++
					return nil
				}
				base := &faultCloud{}
				cloud := &fipRetryCloud{
					faultCloud: base,
					mode:       "ok",
					fipCards: map[string]*provision.FloatingIP{
						fipA: {ID: fipA, State: "attaching"},
					},
				}
				r, dir := faultToolsRegistryOver(t, cloud)

				plan := withOwnerSSHKey(faultPlan())
				plan.Network.FloatingIP = true
				if err := deployplan.Save(dir, plan); err != nil {
					t.Fatal(err)
				}
				// Seed an existing VM created by this plan with RecordedFIPID=fipA.
				vmID := faultID(0x11)
				base.mu.Lock()
				base.vms = append(base.vms, faultVM{ID: vmID, Name: plan.VM.Name, Status: "running", CreatedAt: time.Now()})
				base.mu.Unlock()
				if err := state.Write(state.DefaultPath(dir), &state.File{
					Version: 1,
					Deployments: []state.DeploymentRecord{{
						ID:           vmID,
						VMID:         vmID,
						VMName:       plan.VM.Name,
						FloatingIPID: fipA,
						ProjectID:    plan.ProjectID,
						Status:       "provisioned",
						Source:       state.SourceDeployApply,
						PlanID:       plan.PlanID,
					}},
				}); err != nil {
					t.Fatal(err)
				}

				// Primary interface unexpectedly reports fipB (in_use) instead of recorded fipA.
				cloud.mu.Lock()
				cloud.ifaceFIPCard = &provision.IfaceFloatingIP{ID: fipB, IPAddress: "203.0.113.99", State: "in_use"}
				cloud.fipCards[fipB] = &provision.FloatingIP{
					ID:        fipB,
					IPAddress: "203.0.113.99",
					State:     "in_use",
					VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
					Interface: json.RawMessage(`{"id":"` + faultID(0x40) + `"}`),
				}
				cloud.mu.Unlock()

				ctx := context.Background()
				if cli {
					ctx = WithCaller(ctx, &Caller{})
				}
				text, isErr := r.handlers["deploy_apply"](ctx, map[string]any{"plan_id": plan.PlanID, "vm_id": vmID, "confirmed": true})
				if !isErr {
					t.Fatalf("%s: expected API_ERROR before SSH, got success: %s", surf, text)
				}
				var m map[string]any
				if err := json.Unmarshal([]byte(text), &m); err != nil {
					t.Fatalf("invalid JSON: %v (%s)", err, text)
				}
				if m["reason"] != clierrors.CodeAPIError || m["status"] != "partial" || m["floating_ip_id"] != fipA {
					t.Fatalf("%s: got %s, want API_ERROR status=partial floating_ip_id=%s", surf, text, fipA)
				}
				if sshCalls != 0 || cloud.createFIPs != 0 {
					t.Fatalf("%s: sshCalls=%d createFIPs=%d, want 0/0", surf, sshCalls, cloud.createFIPs)
				}
				if deployplan.Gone(dir, plan.PlanID) {
					t.Fatalf("%s: plan %s was deleted", surf, plan.PlanID)
				}
				sf, err := state.Read(state.DefaultPath(dir))
				if err != nil {
					t.Fatal(err)
				}
				if rec := sf.FindDeployment(vmID); rec == nil || rec.FloatingIPID != fipA || rec.VMIP != "" {
					t.Fatalf("%s: state record = %+v, want FloatingIPID=%s and empty VMIP", surf, rec, fipA)
				}
			})
		}
	})

	t.Run("secondary_interface_fip_not_adopted_over_pending_recorded_fip_then_confirms_recorded", func(t *testing.T) {
		i18n.SetLang(i18n.EN)
		var dialed []string
		deployplan.DialSSH = func(_ context.Context, addr string, _ time.Duration) error {
			dialed = append(dialed, addr)
			return nil
		}
		base := &faultCloud{}
		vmID := faultID(0x11)
		cloud := &fipRetryCloud{
			faultCloud: base,
			mode:       "ok",
			extraIfaces: []provision.VMInterface{{
				ID:         secIfID,
				Primary:    false,
				State:      "created",
				Type:       "regular",
				FloatingIP: &provision.IfaceFloatingIP{ID: fipB, IPAddress: "203.0.113.99", State: "in_use"},
			}},
			fipCards: map[string]*provision.FloatingIP{
				fipA: {ID: fipA, State: "attaching"},
				fipB: {
					ID:        fipB,
					IPAddress: "203.0.113.99",
					State:     "in_use",
					VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
					Interface: json.RawMessage(`{"id":"` + secIfID + `"}`),
				},
			},
		}
		r, dir := faultToolsRegistryOver(t, cloud)

		plan := withOwnerSSHKey(faultPlan())
		plan.Network.FloatingIP = true
		if err := deployplan.Save(dir, plan); err != nil {
			t.Fatal(err)
		}
		base.mu.Lock()
		base.vms = append(base.vms, faultVM{ID: vmID, Name: plan.VM.Name, Status: "running", CreatedAt: time.Now()})
		base.mu.Unlock()
		if err := state.Write(state.DefaultPath(dir), &state.File{
			Version: 1,
			Deployments: []state.DeploymentRecord{{
				ID:           vmID,
				VMID:         vmID,
				VMName:       plan.VM.Name,
				FloatingIPID: fipA,
				ProjectID:    plan.ProjectID,
				Status:       "running",
				Source:       state.SourceDeployApply,
				PlanID:       plan.PlanID,
			}},
		}); err != nil {
			t.Fatal(err)
		}

		// Step 1: fipA still attaching, secondary interface has fipB -> must wait for fipA, keep plan, 0 SSH, 0 second FIP.
		text1, isErr1 := r.handlers["deploy_apply"](context.Background(), map[string]any{"plan_id": plan.PlanID, "vm_id": vmID, "confirmed": true})
		if isErr1 {
			t.Fatalf("step 1 failed: %s", text1)
		}
		var m1 map[string]any
		if err := json.Unmarshal([]byte(text1), &m1); err != nil {
			t.Fatal(err)
		}
		if m1["floating_ip_id"] != fipA || m1["public_ip"] != nil || m1["plan_id"] != plan.PlanID {
			t.Fatalf("step 1 unexpected answer: %s", text1)
		}
		if deployplan.Gone(dir, plan.PlanID) || len(dialed) != 0 || cloud.createFIPs != 0 {
			t.Fatalf("step 1: gone=%v dialed=%v createFIPs=%d, want plan kept and 0 dials/creates", deployplan.Gone(dir, plan.PlanID), dialed, cloud.createFIPs)
		}

		// Step 2: fipA reaches in_use on primary interface -> confirms fipA, deletes plan, dials fipA IP only.
		cloud.mu.Lock()
		cloud.fipCards[fipA] = &provision.FloatingIP{
			ID:        fipA,
			IPAddress: "203.0.113.51",
			State:     "in_use",
			VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
			Interface: json.RawMessage(`{"id":"` + faultID(0x40) + `"}`),
		}
		cloud.mu.Unlock()

		text2, isErr2 := r.handlers["deploy_apply"](context.Background(), map[string]any{"plan_id": plan.PlanID, "vm_id": vmID, "confirmed": true})
		if isErr2 {
			t.Fatalf("step 2 failed: %s", text2)
		}
		var m2 map[string]any
		if err := json.Unmarshal([]byte(text2), &m2); err != nil {
			t.Fatal(err)
		}
		if m2["floating_ip_id"] != fipA || m2["public_ip"] != "203.0.113.51" {
			t.Fatalf("step 2 unexpected answer: %s", text2)
		}
		if !deployplan.Gone(dir, plan.PlanID) || cloud.createFIPs != 0 {
			t.Fatalf("step 2: gone=%v createFIPs=%d, want plan deleted and 0 creates", deployplan.Gone(dir, plan.PlanID), cloud.createFIPs)
		}
		if len(dialed) == 0 || dialed[0] != "203.0.113.51:22" {
			t.Fatalf("dialed = %v, want 203.0.113.51:22 (never 203.0.113.99)", dialed)
		}
	})
}
