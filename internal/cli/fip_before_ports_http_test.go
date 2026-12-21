// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/engine"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/mcp"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// Use the preview catalog for provision, but send VM, address and rule
// requests through the same HTTP adapter as deploy_apply.
type portBindingCloud struct{ previewCloud }

func (c portBindingCloud) ListVMsInProject(ctx context.Context, project string) ([]*provision.VM, error) {
	return c.CloudAPI.ListVMsInProject(ctx, project)
}

func (c portBindingCloud) ListFloatingIPs(ctx context.Context, project string) ([]*provision.FloatingIP, error) {
	return c.CloudAPI.ListFloatingIPs(ctx, project)
}

func TestCLIAndMCP_HTTPCheckFloatingIPBeforePorts(t *testing.T) {
	shortenSSHWait(t)
	for _, op := range []string{"deploy_apply", "provision"} {
		for _, surface := range []string{i18n.RU, i18n.EN, "json", "stdio", "http"} {
			run := func(name string, recorded bool, duplicate int) {
				t.Run(op+"/"+surface+"/"+name, func(t *testing.T) {
					checkFloatingIPBeforePorts(t, op, surface, name, recorded, duplicate)
				})
			}
			for _, name := range []string{
				"first_vm_read", "nested_without_state", "different_interface", "absent_interface", "vm.id", "interface.vm.id",
				"interface.vm_id", "nat_gateway.id", "interface.nat_gateway.id", "late_missing_interface", "consistent",
			} {
				run(name, true, -1)
			}
			run("absent_interface_unrecorded", false, -1)
			for i := range 3 {
				run(fmt.Sprintf("conflicting_row_%d", i+1), false, i)
				run(fmt.Sprintf("recorded_conflicting_row_%d", i+1), true, i)
			}
		}
	}
}

func checkFloatingIPBeforePorts(t *testing.T, op, surface, name string, recorded bool, duplicate int) {
	const (
		vmID      = "00000000-0000-4000-8000-000000001501"
		otherID   = "00000000-0000-4000-8000-000000001502"
		ifaceID   = "00000000-0000-4000-8000-000000001511"
		missingID = "00000000-0000-4000-8000-000000001512"
		fipID     = "00000000-0000-4000-8000-000000001521"
		ip        = "203.0.113.151"
	)
	world := withParityWorld(t)
	plan := makeCLIDeployPlan(t, world.dir, "plan-150115011501", "port-check", true, []int{8080})
	rec := state.DeploymentRecord{
		ID: vmID, VMID: vmID, VMName: plan.VM.Name, ProjectID: pvProject, Region: pvZone,
		Source: state.SourceDeployApply, PlanID: plan.PlanID, Status: "creating", CreatedAt: time.Now().Add(-time.Minute),
	}
	if op == "provision" {
		rec.Source, rec.PlanID = state.SourceProvision, ""
	}
	if recorded {
		rec.FloatingIPID, rec.FloatingIPOwned = fipID, true
	}
	sf := &state.File{Version: state.CurrentVersion}
	sf.UpsertDeployment(rec)
	if err := state.Write(state.DefaultPath(world.dir), sf); err != nil {
		t.Fatal(err)
	}

	rt := &httpBindingRoundTripper{
		vmID: vmID, vmName: rec.VMName, primaryIface: ifaceID,
		fipID: fipID, fipName: rec.VMName + "-fip", fipIP: ip,
	}
	iface := map[string]any{"id": ifaceID}
	card := map[string]any{
		"id": fipID, "name": rt.fipName, "ip_address": ip, "state": "in_use",
		"vm": map[string]any{"id": vmID}, "interface": iface,
	}
	foreign := map[string]any{"id": otherID}
	wantReason, wantExit := clerrors.CodeAPIError, clerrors.ExitAPI
	switch name {
	case "first_vm_read":
		rt.vmDetailResp = func(n int32) (int, any) {
			id := vmID
			if n == 1 {
				id = otherID
			}
			return http.StatusOK, map[string]any{"id": id, "name": rec.VMName, "state": "active",
				"interfaces": []map[string]any{{"id": ifaceID, "primary": true, "type": "regular", "state": "created"}}}
		}
	case "nested_without_state", "different_interface", "absent_interface", "absent_interface_unrecorded":
		interfaces := []map[string]any{{
			"id": ifaceID, "primary": true, "type": "regular", "state": "created",
			"floating_ip": map[string]any{"id": fipID, "ip_address": ip},
		}}
		if name == "different_interface" {
			interfaces = append(interfaces, map[string]any{"id": missingID, "type": "regular", "state": "created"})
		}
		rt.vmDetailResp = func(int32) (int, any) {
			return http.StatusOK, map[string]any{
				"id": vmID, "name": rec.VMName, "state": "active", "interfaces": interfaces,
			}
		}
		iface["id"] = missingID
		if name == "nested_without_state" {
			// The full card is internally consistent but names another VM.
			card["vm"] = foreign
			wantReason, wantExit = clerrors.CodeVMProvisionFailed, clerrors.ExitGeneral
		}
	case "vm.id":
		card["vm"] = foreign
	case "interface.vm.id":
		iface["vm"] = foreign
	case "interface.vm_id":
		iface["vm_id"] = otherID
	case "nat_gateway.id":
		card["nat_gateway"] = foreign
	case "interface.nat_gateway.id":
		iface["nat_gateway"] = foreign
	case "consistent":
		wantReason, wantExit = "", 0
	}
	rt.fipGetResp = func(n int32) (int, any) {
		// First show a valid card, then change only the interface when
		// the address is verified again during execution.
		if name == "late_missing_interface" && n > 1 {
			iface["id"] = missingID
		}
		return http.StatusOK, card
	}
	if duplicate >= 0 {
		rows := []any{card, card, card}
		rows[duplicate] = map[string]any{"id": fipID, "name": rt.fipName, "ip_address": ip, "state": "available"}
		rt.fipListResp = func(int32) (int, any) { return http.StatusOK, map[string]any{"items": rows, "total": len(rows)} }
	}
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if name == "consistent" && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/rules") {
			var rule provision.SGRule
			if err := json.NewDecoder(r.Body).Decode(&rule); err != nil || rule.PortRange != "8080:8080" || rule.RemoteIPPrefix != "0.0.0.0/0" {
				t.Errorf("unexpected rule: %+v (%v)", rule, err)
			}
		} else if r.Method != http.MethodGet {
			t.Errorf("unexpected mutation: %s %s", r.Method, r.URL.Path)
		}
		return rt.RoundTrip(r)
	})
	api := provision.NewCloudRuAdapter(&http.Client{Transport: transport}, "https://compute.fixture.invalid")
	base := toolEngine
	toolEngine = func(o map[string]any) (*engine.Engine, error) {
		e, err := base(o)
		if err == nil {
			e.Cloud = portBindingCloud{previewCloud{CloudAPI: api}}
		}
		return e, err
	}
	t.Cleanup(func() { toolEngine = base })

	runPortContinuation(t, op, surface, rec, wantReason, wantExit)
	if name == "first_vm_read" {
		if rt.vmDetailCalls.Load() != 1 {
			t.Errorf("expected refusal after first VM read, got %d reads", rt.vmDetailCalls.Load())
		}
	} else if duplicate >= 0 && rt.fipListCalls.Load() == 0 || duplicate < 0 && rt.fipGetCalls.Load() == 0 {
		t.Error("floating IP fixture was not read")
	}
	if name == "consistent" {
		if rt.sgRulePosts.Load() != 1 || rt.vmPosts.Load()+rt.fipPosts.Load()+rt.fipPuts.Load() != 0 {
			t.Error("expected only one rule for port 8080")
		}
	} else {
		rt.assertZeroMutations(t, name)
	}
}

func runPortContinuation(t *testing.T, op, surface string, rec state.DeploymentRecord, wantReason string, wantExit int) {
	t.Helper()
	args := map[string]any{"vm_id": rec.VMID, "confirmed": true}
	argv := []string{"deploy", "apply", rec.PlanID}
	if op == "provision" {
		args["name"], args["ports"] = rec.VMName, []string{"8080"}
		argv = []string{"vm", "create", rec.VMName, "--port", "8080"}
	} else {
		args["plan_id"] = rec.PlanID
	}
	if surface == "stdio" || surface == "http" {
		server := mcp.New(toolEngine, "test")
		declareStateDir(server)
		call := callStdioMCPTool
		if surface == "http" {
			call = callHTTPMCPTool
		}
		obj, raw, failed := call(t, server, op, args)
		if failed != (wantExit != 0) || failed && obj["reason"] != wantReason {
			t.Errorf("MCP isError=%v, want reason %q: %s", failed, wantReason, raw)
		}
	} else {
		if surface == "json" {
			argv = append(argv, "--json")
		} else {
			t.Setenv("EVO_LANG", surface)
			defer i18n.SetLang(i18n.Lang())
			i18n.SetLang(surface)
		}
		newProcess()
		code, out, errOut := runCLI(t, "", append(argv, "--vm-id", rec.VMID, "--yes")...)
		if code != wantExit {
			t.Errorf("exit %d, want %d: %s %s", code, wantExit, out, errOut)
		} else if surface == "json" && code != 0 && parseLastJSONLine(t, errOut).Error.Reason != wantReason {
			t.Errorf("want %s: %s", wantReason, errOut)
		}
	}
}
