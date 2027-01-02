// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/auth"
	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/deployplan"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/floatingip"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// The create of provision's floating IP got no answer and the list of
// addresses is behind (#1617): the call stops before the VM, naming the
// address; its repeat over MCP sends nothing and asks, with the address
// and its price in the question and the read that shows it; with the
// person's yes the next call reserves one — and the first address's mark
// stays (D107; «Риск», conclusion 180, У1, У2, У5, Т1, Т2, Т4).
func TestProvision_LostFloatingIP_StopsThenAsks(t *testing.T) {
	var c faultMatrixCase
	for _, m := range faultMatrixCases {
		if m.tool == "provision" {
			c = m
		}
	}
	type lagging interface{ lagBy(int) }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w, r, dir := c.world(t, cancel)
	w.(lagging).lagBy(100)
	fipCreates := func() int {
		n := 0
		for _, call := range w.callLog() {
			if strings.HasPrefix(call, "CreateFloatingIP") {
				n++
			}
		}
		return n
	}
	vmCreates := func() int {
		n := 0
		for _, call := range w.callLog() {
			if strings.HasPrefix(call, "CreateVM") {
				n++
			}
		}
		return n
	}
	// The create of the boot address, its answer lost.
	w.failAt(firstWrite(t, c, "CreateFloatingIP"), faultLost)
	first, _ := withTestApproval(r.handlers["provision"])(ctx, c.args)
	w.disarm()
	var a map[string]any
	_ = json.Unmarshal([]byte(first), &a)
	name, _ := a["floating_ip_name"].(string)
	if a["status"] != "error" || name == "" || fipCreates() != 1 || vmCreates() != 0 {
		t.Fatalf("first call: FIP creates %d, VM creates %d, answer %s; want a stop before the VM naming the address", fipCreates(), vmCreates(), first)
	}
	sf, err := state.Read(state.DefaultPath(dir))
	if err != nil || len(sf.LostFloatingIPs) != 1 || sf.LostFloatingIPs[0].Name != name {
		t.Fatalf("marks %+v (%v), want the mark of %s", sf.LostFloatingIPs, err, name)
	}

	again, _ := r.handlers["provision"](WithConsentSession(t.Context(), "retry"), c.args)
	var q map[string]any
	_ = json.Unmarshal([]byte(again), &q)
	in, _ := q["interrupted"].(map[string]any)
	if q["status"] != "confirmation_required" || in["floating_ip"] != name || in["read_tool"] != "list_floating_ips" || in["floating_ip_monthly_rub"] == nil {
		t.Fatalf("repeat: %s; want the question naming %s, the read and the price", again, name)
	}
	if msg, _ := q["message"].(string); !strings.Contains(msg, "person") || !strings.Contains(msg, "No second address was requested") {
		t.Fatalf("question: %s", msg)
	}
	if fipCreates() != 1 || vmCreates() != 0 {
		t.Fatalf("the repeat sent: FIP creates %d, VM creates %d", fipCreates(), vmCreates())
	}

	// The question went to the model: with the person's yes the call goes.
	done, _ := withTestApproval(r.handlers["provision"])(context.Background(), c.args)
	var d map[string]any
	_ = json.Unmarshal([]byte(done), &d)
	if d["status"] != "ok" || fipCreates() != 2 || vmCreates() != 1 {
		t.Fatalf("after the yes: FIP creates %d, VM creates %d, answer %s", fipCreates(), vmCreates(), done)
	}
	if sf, _ := state.Read(state.DefaultPath(dir)); len(sf.LostFloatingIPs) != 1 || !sf.LostFloatingIPs[0].Answered {
		t.Fatalf("marks %+v; want the first address's mark kept, answered", sf.LostFloatingIPs)
	}
}

// firstWrite is the number of the first call named call in a clean run of
// c: the k a world fails at.
func firstWrite(t *testing.T, c faultMatrixCase, call string) int {
	t.Helper()
	happy, _, _, _ := faultRun(t, c, 0, "")
	for k, got := range happy.callLog() {
		if strings.HasPrefix(got, call) {
			return k + 1
		}
	}
	t.Fatalf("a clean %s makes no %s", c.tool, call)
	return 0
}

// With a lost-FIP mark on the base name, preview at second t and confirmed
// create at second t+1 must agree on the exact floating IP name, and
// IsBootFIPOf (for provision) / IsEvoFIPOf (for provision and deploy_apply)
// must recognize that name.
func TestPreviewFloatingIPName_MatchesConfirmedCreateAcrossSeconds(t *testing.T) {
	origNow := clock.Now
	t.Cleanup(func() { clock.Now = origNow })

	cases := []struct {
		tool     string
		vmName   string
		base     string
		wantBoot bool
	}{
		{"provision", "web", provision.DefaultBootFIPName("web"), true},
		{"deploy_apply", "web", provision.FitName("web", "-fip"), false},
	}

	for _, tc := range cases {
		t.Run(tc.tool, func(t *testing.T) {
			var c faultMatrixCase
			for _, m := range faultMatrixCases {
				if m.tool == tc.tool {
					c = m
					break
				}
			}
			if c.tool == "" {
				t.Fatalf("no faultMatrixCase for %s", tc.tool)
			}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			w, r, dir := c.world(t, cancel)
			cloud, ok := w.(computeWorld)
			if !ok {
				t.Fatalf("world is %T, want computeWorld", w)
			}

			sf := &state.File{}
			floatingip.Note(sf, state.LostFloatingIP{
				Name:        tc.base,
				Attempt:     "evo-fip-lost",
				ProjectID:   faultProject,
				VMName:      tc.vmName,
				RequestedAt: time.Unix(1792000000, 0),
				Answered:    true,
			})
			if err := state.Write(state.DefaultPath(dir), sf); err != nil {
				t.Fatal(err)
			}

			previewArgs := maps.Clone(c.args)
			delete(previewArgs, "confirmed")

			t1 := time.Unix(1792000300, 0)
			clock.Now = func() time.Time { return t1 }
			ctx = WithConsentSession(ctx, "test")
			prevText, _ := r.handlers[tc.tool](ctx, previewArgs)
			var prev struct {
				Status  string `json:"status"`
				Preview struct {
					Params []struct {
						Key   string `json:"key"`
						Value any    `json:"value"`
					} `json:"params"`
				} `json:"preview"`
			}
			if err := json.Unmarshal([]byte(prevText), &prev); err != nil {
				t.Fatalf("unmarshal preview: %v (%s)", err, prevText)
			}
			if prev.Status != "confirmation_required" {
				t.Fatalf("preview status = %q, want confirmation_required: %s", prev.Status, prevText)
			}
			previewName := ""
			for _, p := range prev.Preview.Params {
				if p.Key == "floating_ip_name" {
					previewName, _ = p.Value.(string)
					break
				}
			}
			if previewName == "" || previewName == tc.base {
				t.Fatalf("preview floating_ip_name = %q, want distinct fallback from %q (preview: %s)", previewName, tc.base, prevText)
			}

			clock.Now = func() time.Time { return t1.Add(time.Second) }
			approved := maps.Clone(c.args)
			if id := decode(t, prevText)["preview_id"]; id != nil {
				approved["preview_id"] = id
			}
			doneText, isErr := r.handlers[tc.tool](ctx, approved)
			if isErr {
				t.Fatalf("confirmed call error: %s", doneText)
			}
			cloud.mu.Lock()
			fips := append([]faultFIP(nil), cloud.fips...)
			cloud.mu.Unlock()
			if len(fips) != 1 {
				t.Fatalf("created %d floating IPs (%+v), want 1", len(fips), fips)
			}
			createdName := fips[0].Name
			if createdName != previewName {
				t.Fatalf("CreateFloatingIP.Name = %q, want preview floating_ip_name %q", createdName, previewName)
			}
			if tc.wantBoot {
				if !provision.IsBootFIPOf(createdName, tc.vmName) || !provision.IsEvoFIPOf(createdName, "", tc.vmName) {
					t.Fatalf("boot fallback %q not recognized for VM %q", createdName, tc.vmName)
				}
			} else if provision.IsEvoFIPOf(createdName, "", tc.vmName) {
				t.Fatalf("IsEvoFIPOf(%q, %q, %q) = true, want false for -r<n> fallback", createdName, "", tc.vmName)
			}
		})
	}
}

func previewFloatingIPName(t *testing.T, prevText string) (status, vmName, fipName string) {
	t.Helper()
	var prev struct {
		Status  string `json:"status"`
		Preview struct {
			Name   string `json:"name"`
			Params []struct {
				Key   string `json:"key"`
				Value any    `json:"value"`
			} `json:"params"`
		} `json:"preview"`
	}
	if err := json.Unmarshal([]byte(prevText), &prev); err != nil {
		t.Fatalf("unmarshal preview: %v (%s)", err, prevText)
	}
	for _, p := range prev.Preview.Params {
		if p.Key == "floating_ip_name" {
			fipName, _ = p.Value.(string)
			break
		}
	}
	return prev.Status, prev.Preview.Name, fipName
}

func previewFloatingIPNameChecked(t *testing.T, prevText string) (checked bool, present bool) {
	t.Helper()
	var prev struct {
		FloatingIPNameChecked *bool `json:"floating_ip_name_checked"`
		Preview               struct {
			Params []struct {
				Key   string `json:"key"`
				Value any    `json:"value"`
			} `json:"params"`
		} `json:"preview"`
	}
	if err := json.Unmarshal([]byte(prevText), &prev); err != nil {
		t.Fatalf("unmarshal preview: %v (%s)", err, prevText)
	}
	if prev.FloatingIPNameChecked != nil {
		return *prev.FloatingIPNameChecked, true
	}
	for _, p := range prev.Preview.Params {
		if p.Key == "floating_ip_name_checked" {
			b, ok := p.Value.(bool)
			if !ok {
				t.Fatalf("floating_ip_name_checked value = %T(%v), want bool: %s", p.Value, p.Value, prevText)
			}
			return b, true
		}
	}
	return false, false
}

func findFaultCase(t *testing.T, tool string) faultMatrixCase {
	t.Helper()
	for _, m := range faultMatrixCases {
		if m.tool == tool {
			return m
		}
	}
	t.Fatalf("no faultMatrixCase for %s", tool)
	return faultMatrixCase{}
}

// A free legacy boot FIP (fip-<vm>-<old stamp>) with no receipts is reused by
// provision via leftBootFIP; preview must announce its real name and confirmed
// execution must reuse it without creating a second address.
func TestPreviewFloatingIPName_ReusesLeftBootFIP(t *testing.T) {
	c := findFaultCase(t, "provision")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w, r, dir := c.world(t, cancel)
	cloud := w.(computeWorld)

	legacyName := provision.BootFIPPrefix("web") + "1a2b3c"
	cloud.mu.Lock()
	cloud.fips = append(cloud.fips, faultFIP{
		ID:          "fip-legacy-1",
		Name:        legacyName,
		Description: "evo-fip-legacy-1",
		IP:          "203.0.113.31",
		State:       "available",
	})
	cloud.mu.Unlock()

	previewArgs := maps.Clone(c.args)
	delete(previewArgs, "confirmed")
	prevText, _ := r.handlers["provision"](ctx, previewArgs)
	status, _, fipName := previewFloatingIPName(t, prevText)
	if status != "confirmation_required" || fipName != legacyName {
		t.Fatalf("preview = (status=%q, floating_ip_name=%q), want confirmation_required and %q (%s)", status, fipName, legacyName, prevText)
	}

	doneText, isErr := withTestApproval(r.handlers["provision"])(ctx, c.args)
	if isErr {
		t.Fatalf("confirmed provision failed: %s", doneText)
	}
	for _, call := range w.callLog() {
		if strings.HasPrefix(call, "CreateFloatingIP") {
			t.Fatalf("CreateFloatingIP called although legacy boot FIP was reused: %v", w.callLog())
		}
	}
	var done map[string]any
	_ = json.Unmarshal([]byte(doneText), &done)
	if done["vm_ip"] != "203.0.113.31" {
		t.Fatalf("confirmed vm_ip = %v, want 203.0.113.31 (%s)", done["vm_ip"], doneText)
	}
	sf, err := state.Read(state.DefaultPath(dir))
	if err != nil || len(sf.Deployments) != 1 || sf.Deployments[0].FloatingIPID != "fip-legacy-1" {
		t.Fatalf("state deployments = %+v (%v), want FloatingIPID fip-legacy-1", sf.Deployments, err)
	}
}

// When a lost-address receipt's FIP is already present in the cloud list, both
// provision and deploy_apply previews show that real FIP name (without asking
// the lost-address question) and confirmed execution settles/reuses it.
func TestPreviewFloatingIPName_ReusesSettledReceipt(t *testing.T) {
	cases := []struct {
		tool     string
		fipName  string
		fipState string
		fipIP    string
	}{
		{"provision", provision.DefaultBootFIPName("web"), "available", "203.0.113.32"},
		{"deploy_apply", provision.FitName("web", "-fip"), "in_use", "203.0.113.32"},
	}
	for _, tc := range cases {
		t.Run(tc.tool, func(t *testing.T) {
			c := findFaultCase(t, tc.tool)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			w, r, dir := c.world(t, cancel)
			cloud := w.(computeWorld)

			attempt := "evo-fip-settled-1"
			sf := &state.File{}
			var vmID string
			if tc.tool == "deploy_apply" {
				// deploy_apply creates the floating IP after the VM exists, so
				// a settled lost-address receipt belongs to the adopted VM and
				// is bound to it in the cloud list (while GetVMDetail does not
				// yet list it on the interface).
				vmID = faultID(0x11)
				sf.UpsertDeployment(state.DeploymentRecord{
					ID:        vmID,
					VMID:      vmID,
					VMName:    "web",
					ProjectID: faultProject,
					PlanID:    faultPlan().PlanID,
					Source:    state.SourceDeployApply,
					Status:    "creating",
				})
				cloud.mu.Lock()
				cloud.vms = append(cloud.vms, faultVM{
					ID:        vmID,
					Name:      "web",
					Status:    "active",
					CreatedAt: time.Now(),
				})
				cloud.mu.Unlock()
			}
			floatingip.Note(sf, state.LostFloatingIP{
				Name:        tc.fipName,
				Attempt:     attempt,
				ProjectID:   faultProject,
				VMName:      "web",
				VMID:        vmID,
				RequestedAt: time.Unix(1792000000, 0),
			})
			if err := state.Write(state.DefaultPath(dir), sf); err != nil {
				t.Fatal(err)
			}

			cloud.mu.Lock()
			cloud.fips = append(cloud.fips, faultFIP{
				ID:          "fip-settled-1",
				Name:        tc.fipName,
				Description: attempt,
				IP:          tc.fipIP,
				State:       tc.fipState,
				VMID:        vmID,
			})
			cloud.mu.Unlock()

			previewArgs := maps.Clone(c.args)
			delete(previewArgs, "confirmed")
			ctx = WithConsentSession(ctx, "test")
			prevText, _ := r.handlers[tc.tool](ctx, previewArgs)
			if strings.Contains(prevText, `"interrupted"`) {
				t.Fatalf("preview asked lost-address question although receipt FIP is in cloud: %s", prevText)
			}
			status, _, gotName := previewFloatingIPName(t, prevText)
			if status != "confirmation_required" || gotName != tc.fipName {
				t.Fatalf("preview = (status=%q, floating_ip_name=%q), want confirmation_required and %q (%s)", status, gotName, tc.fipName, prevText)
			}

			approved := maps.Clone(c.args)
			if id := decode(t, prevText)["preview_id"]; id != nil {
				approved["preview_id"] = id
			}
			doneText, isErr := r.handlers[tc.tool](ctx, approved)
			if isErr {
				t.Fatalf("confirmed %s failed: %s", tc.tool, doneText)
			}
			for _, call := range w.callLog() {
				if strings.HasPrefix(call, "CreateFloatingIP") {
					t.Fatalf("CreateFloatingIP called although receipt FIP was settled: %v", w.callLog())
				}
			}
			var done map[string]any
			_ = json.Unmarshal([]byte(doneText), &done)
			if tc.tool == "deploy_apply" {
				if done["floating_ip_id"] != "fip-settled-1" || done["public_ip"] != tc.fipIP {
					t.Fatalf("confirmed deploy_apply = (floating_ip_id=%v, public_ip=%v), want fip-settled-1 and %s (%s)",
						done["floating_ip_id"], done["public_ip"], tc.fipIP, doneText)
				}
			} else {
				if done["vm_ip"] != tc.fipIP {
					t.Fatalf("confirmed vm_ip = %v, want %s (%s)", done["vm_ip"], tc.fipIP, doneText)
				}
			}
			gotState, err := state.Read(state.DefaultPath(dir))
			if err != nil || len(gotState.Deployments) != 1 || gotState.Deployments[0].FloatingIPID != "fip-settled-1" {
				t.Fatalf("state deployments = %+v (%v), want FloatingIPID fip-settled-1", gotState.Deployments, err)
			}
			if len(gotState.LostFloatingIPs) != 0 {
				t.Fatalf("settled receipt still kept in state: %+v", gotState.LostFloatingIPs)
			}
		})
	}
}

// Occupied non-Available FIP name in cloud -> preview and confirmed provision
// both pick NextFIPName; unlisted 409 conflict on CreateFloatingIP -> provision
// stops before creating any billable VM.
func TestProvision_OccupiedBootFIPName_AndUnlisted409StopsBeforeVM(t *testing.T) {
	t.Run("occupied_in_list_picks_next_free", func(t *testing.T) {
		c := findFaultCase(t, "provision")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		w, r, _ := c.world(t, cancel)
		cloud := w.(computeWorld)

		base := provision.DefaultBootFIPName("web")
		wantNext := provision.NextFIPName(base, 1)
		cloud.mu.Lock()
		cloud.fips = append(cloud.fips, faultFIP{
			ID:    "fip-busy-1",
			Name:  base,
			IP:    "203.0.113.33",
			State: "in_use",
			VMID:  "vm-other",
		})
		cloud.mu.Unlock()

		previewArgs := maps.Clone(c.args)
		delete(previewArgs, "confirmed")
		prevText, _ := r.handlers["provision"](ctx, previewArgs)
		status, _, gotName := previewFloatingIPName(t, prevText)
		if status != "confirmation_required" || gotName != wantNext {
			t.Fatalf("preview = (status=%q, floating_ip_name=%q), want confirmation_required and %q (%s)", status, gotName, wantNext, prevText)
		}

		doneText, isErr := withTestApproval(r.handlers["provision"])(ctx, c.args)
		if isErr {
			t.Fatalf("confirmed provision failed: %s", doneText)
		}
		cloud.mu.Lock()
		fips := append([]faultFIP(nil), cloud.fips...)
		cloud.mu.Unlock()
		if len(fips) != 2 || fips[1].Name != wantNext {
			t.Fatalf("fips = %+v, want new FIP named %q", fips, wantNext)
		}
	})

	t.Run("unlisted_409_stops_before_vm", func(t *testing.T) {
		c := findFaultCase(t, "provision")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		w, r, _ := c.world(t, cancel)
		cloud := w.(computeWorld)
		cloud.failNth("CreateFloatingIP", 1, faultReject)

		text, isErr := withTestApproval(r.handlers["provision"])(ctx, c.args)
		if !isErr || !strings.Contains(text, "409") {
			t.Fatalf("provision after 409 FIP conflict: isErr=%v text=%s; want explicit 409 error", isErr, text)
		}
		fipCreates, vmCreates := 0, 0
		for _, call := range w.callLog() {
			if strings.HasPrefix(call, "CreateFloatingIP") {
				fipCreates++
			}
			if strings.HasPrefix(call, "CreateVM") {
				vmCreates++
			}
		}
		if fipCreates != 1 || vmCreates != 0 {
			t.Fatalf("after 409: CreateFloatingIP=%d CreateVM=%d; want 1 and 0", fipCreates, vmCreates)
		}
	})
}

// Calling provision without a name argument chooses a deterministic default VM
// name and boot floating IP name that match between preview (at second t) and
// confirmed execution (at second t+1), and advances when the default VM name is
// already taken.
func TestProvision_UnnamedPreviewMatchesConfirmedAcrossSeconds(t *testing.T) {
	origNow := clock.Now
	t.Cleanup(func() { clock.Now = origNow })

	for _, existing := range []bool{false, true} {
		label := "fresh"
		wantVM := "evo-vm"
		if existing {
			label = "default_taken"
			wantVM = "evo-vm-2"
		}
		t.Run(label, func(t *testing.T) {
			c := findFaultCase(t, "provision")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			w, r, _ := c.world(t, cancel)
			cloud := w.(computeWorld)
			if existing {
				cloud.mu.Lock()
				cloud.vms = append(cloud.vms, faultVM{ID: "vm-existing", Name: "evo-vm", Status: "running"})
				cloud.mu.Unlock()
			}

			args := maps.Clone(c.args)
			delete(args, "name")
			previewArgs := maps.Clone(args)
			delete(previewArgs, "confirmed")

			t1 := time.Unix(1792000400, 0)
			clock.Now = func() time.Time { return t1 }
			prevText, _ := r.handlers["provision"](ctx, previewArgs)
			status, prevVM, prevFIP := previewFloatingIPName(t, prevText)
			wantFIP := provision.DefaultBootFIPName(wantVM)
			if status != "confirmation_required" || prevVM != wantVM || prevFIP != wantFIP {
				t.Fatalf("preview = (status=%q, vm=%q, fip=%q), want (confirmation_required, %q, %q): %s",
					status, prevVM, prevFIP, wantVM, wantFIP, prevText)
			}

			clock.Now = func() time.Time { return t1.Add(time.Second) }
			doneText, isErr := withTestApproval(r.handlers["provision"])(ctx, args)
			if isErr {
				t.Fatalf("confirmed unnamed provision failed: %s", doneText)
			}
			cloud.mu.Lock()
			vms := append([]faultVM(nil), cloud.vms...)
			fips := append([]faultFIP(nil), cloud.fips...)
			cloud.mu.Unlock()
			createdVM := vms[len(vms)-1]
			if createdVM.Name != prevVM {
				t.Fatalf("created VM name = %q, want preview name %q", createdVM.Name, prevVM)
			}
			if len(fips) != 1 || fips[0].Name != prevFIP {
				t.Fatalf("created FIPs = %+v, want single FIP named %q", fips, prevFIP)
			}
		})
	}
}

// deploy_apply picks the next free FIP name across receipts and
// occupied cloud addresses (skipping web-fip-r1 to web-fip-r2), and when an
// unlisted 409 conflict happens after VM creation, keeps the saved plan and
// returns an error so a retry adopts the VM and finishes the network step.
func TestDeployApply_OccupiedFallbackName_PicksNextFreeAndKeepsPlanOnHTTPConflict(t *testing.T) {
	t.Run("visible_collision_before_vm", func(t *testing.T) {
		c := findFaultCase(t, "deploy_apply")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		w, r, dir := c.world(t, cancel)
		cloud := w.(computeWorld)

		base := provision.FitName("web", "-fip")
		r1 := provision.NextFIPName(base, 1)
		r2 := provision.NextFIPName(base, 2)

		sf := &state.File{}
		floatingip.Note(sf, state.LostFloatingIP{
			Name:        base,
			Attempt:     "evo-fip-lost",
			ProjectID:   faultProject,
			VMName:      "web",
			RequestedAt: time.Unix(1792000000, 0),
			Answered:    true,
		})
		if err := state.Write(state.DefaultPath(dir), sf); err != nil {
			t.Fatal(err)
		}

		cloud.mu.Lock()
		cloud.fips = append(cloud.fips, faultFIP{
			ID:    "fip-taken-r1",
			Name:  r1,
			IP:    "203.0.113.41",
			State: "in_use",
			VMID:  "vm-other",
		})
		cloud.mu.Unlock()

		previewArgs := maps.Clone(c.args)
		delete(previewArgs, "confirmed")
		prevText, _ := r.handlers["deploy_apply"](ctx, previewArgs)
		status, _, prevFIP := previewFloatingIPName(t, prevText)
		if status != "confirmation_required" || prevFIP != r2 {
			t.Fatalf("preview = (status=%q, floating_ip_name=%q), want (confirmation_required, %q): %s", status, prevFIP, r2, prevText)
		}

		doneText, isErr := r.handlers["deploy_apply"](ctx, c.args)
		if isErr {
			t.Fatalf("confirmed deploy_apply failed: %s", doneText)
		}
		var done map[string]any
		_ = json.Unmarshal([]byte(doneText), &done)
		if done["status"] != "running" || done["floating_ip_id"] == "" || done["floating_ip_id"] == nil || done["public_ip"] == "" || done["public_ip"] == nil {
			t.Fatalf("confirmed deploy_apply = %s, want running with floating_ip_id and public_ip", doneText)
		}
		cloud.mu.Lock()
		fips := append([]faultFIP(nil), cloud.fips...)
		cloud.mu.Unlock()
		if len(fips) != 2 || fips[1].Name != r2 {
			t.Fatalf("created FIPs = %+v, want second FIP named %q", fips, r2)
		}
		if _, err := deployplan.Load(dir, "plan-0123456789ab"); err == nil {
			t.Fatal("plan was not deleted after full success with public IP")
		}
	})

	t.Run("unlisted_409_after_vm_keeps_plan_for_retry", func(t *testing.T) {
		c := findFaultCase(t, "deploy_apply")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		w, r, dir := c.world(t, cancel)
		cloud := w.(computeWorld)
		cloud.failNth("CreateFloatingIP", 1, faultReject)

		firstText, isErr := r.handlers["deploy_apply"](ctx, c.args)
		if !isErr {
			t.Fatalf("expected error when mandatory floating IP returns 409, got: %s", firstText)
		}
		var first map[string]any
		_ = json.Unmarshal([]byte(firstText), &first)
		if first["status"] == "running" {
			t.Fatalf("deploy_apply reported running without public IP: %s", firstText)
		}
		if _, err := deployplan.Load(dir, "plan-0123456789ab"); err != nil {
			t.Fatalf("plan was deleted although mandatory floating IP step failed: %v", err)
		}

		// Retry with the kept plan adopts the existing VM and completes FIP.
		w.disarm()
		retryText, retryErr := r.handlers["deploy_apply"](ctx, c.args)
		if retryErr {
			t.Fatalf("retry deploy_apply failed: %s", retryText)
		}
		var retry map[string]any
		_ = json.Unmarshal([]byte(retryText), &retry)
		if retry["status"] != "running" || retry["floating_ip_id"] == "" || retry["floating_ip_id"] == nil || retry["public_ip"] == "" || retry["public_ip"] == nil {
			t.Fatalf("retry deploy_apply = %s, want running with floating_ip_id and public_ip", retryText)
		}
		if len(cloud.liveVMs()) != 1 {
			t.Fatalf("live VMs = %d, want 1 (adopted without duplicate)", len(cloud.liveVMs()))
		}
		if _, err := deployplan.Load(dir, "plan-0123456789ab"); err == nil {
			t.Fatal("plan still exists after retry completed floating IP")
		}
	})
}

// Unnamed provision binds confirmation to the previewed VM/FIP names.
// If the previewed name is taken between preview and confirmed=true, the old
// confirmation produces zero POSTs and returns an updated preview.
func TestProvision_UnnamedConfirmBindsToPreviewedName(t *testing.T) {
	c := findFaultCase(t, "provision")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w, r, _ := c.world(t, cancel)
	cloud := w.(computeWorld)

	args := maps.Clone(c.args)
	delete(args, "name")
	previewArgs := maps.Clone(args)
	delete(previewArgs, "confirmed")

	ctx = WithConsentSession(ctx, "test")
	prevText, _ := r.handlers["provision"](ctx, previewArgs)
	args["preview_id"] = decode(t, prevText)["preview_id"]
	status, prevVM, prevFIP := previewFloatingIPName(t, prevText)
	if status != "confirmation_required" || prevVM != "evo-vm" || prevFIP != "fip-evo-vm-boot" {
		t.Fatalf("initial preview = (%q, %q, %q), want (confirmation_required, evo-vm, fip-evo-vm-boot)", status, prevVM, prevFIP)
	}

	// Another VM takes "evo-vm" before confirmed=true arrives.
	cloud.mu.Lock()
	cloud.vms = append(cloud.vms, faultVM{ID: "vm-racer", Name: "evo-vm", Status: "running"})
	cloud.mu.Unlock()

	staleText, isErr := r.handlers["provision"](ctx, args)
	if !isErr {
		t.Fatalf("confirmed call with drifted name succeeded instead of re-asking: %s", staleText)
	}
	status2, vm2, fip2 := previewFloatingIPName(t, staleText)
	if status2 != "confirmation_required" || vm2 != "evo-vm-2" || fip2 != "fip-evo-vm-2-boot" {
		t.Fatalf("drifted preview = (%q, %q, %q), want (confirmation_required, evo-vm-2, fip-evo-vm-2-boot): %s", status2, vm2, fip2, staleText)
	}
	for _, call := range w.callLog() {
		if strings.HasPrefix(call, "CreateVM") || strings.HasPrefix(call, "CreateFloatingIP") {
			t.Fatalf("stale confirmation sent a POST: %v", w.callLog())
		}
	}

	// Approving the updated preview succeeds with the updated names.
	args["preview_id"] = decode(t, staleText)["preview_id"]
	doneText, doneErr := r.handlers["provision"](ctx, args)
	if doneErr {
		t.Fatalf("confirmed call after updated preview failed: %s", doneText)
	}
	cloud.mu.Lock()
	vms := append([]faultVM(nil), cloud.vms...)
	fips := append([]faultFIP(nil), cloud.fips...)
	cloud.mu.Unlock()
	if got := vms[len(vms)-1].Name; got != "evo-vm-2" {
		t.Fatalf("created VM name = %q, want evo-vm-2", got)
	}
	if len(fips) != 1 || fips[0].Name != "fip-evo-vm-2-boot" {
		t.Fatalf("created FIPs = %+v, want [fip-evo-vm-2-boot]", fips)
	}
}

// Provision: continuing a recorded creating VM without a recorded
// floating IP includes floating_ip_name in preview matching the POST body.
func TestProvision_ContinueCreatingVM_PreviewMatchesPostFloatingIPName(t *testing.T) {
	c := findFaultCase(t, "provision")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w, r, dir := c.world(t, cancel)
	cloud := w.(computeWorld)

	const vmID = "00000000-0000-4000-8000-000000000033"
	cloud.mu.Lock()
	cloud.vms = append(cloud.vms, faultVM{ID: vmID, Name: "web", Status: "active"})
	cloud.mu.Unlock()

	rec := state.DeploymentRecord{
		ID:        vmID,
		VMID:      vmID,
		VMName:    "web",
		ProjectID: faultProject,
		Region:    faultZone,
		Source:    state.SourceProvision,
		Status:    "creating",
	}
	if err := state.Write(state.DefaultPath(dir), &state.File{Deployments: []state.DeploymentRecord{rec}}); err != nil {
		t.Fatal(err)
	}

	previewArgs := maps.Clone(c.args)
	delete(previewArgs, "confirmed")
	prevText, _ := r.handlers["provision"](ctx, previewArgs)
	status, _, prevFIP := previewFloatingIPName(t, prevText)
	wantFIP := "fip-" + vmID
	if status != "confirmation_required" || prevFIP != wantFIP {
		t.Fatalf("adopted preview = (status=%q, floating_ip_name=%q), want (confirmation_required, %q): %s", status, prevFIP, wantFIP, prevText)
	}
	if !strings.Contains(prevText, `"adopts"`) {
		t.Fatalf("expected adopts in preview: %s", prevText)
	}

	doneText, isErr := withTestApproval(r.handlers["provision"])(ctx, c.args)
	if isErr {
		t.Fatalf("confirmed continued provision failed: %s", doneText)
	}
	cloud.mu.Lock()
	fips := append([]faultFIP(nil), cloud.fips...)
	cloud.mu.Unlock()
	if len(fips) != 1 || fips[0].Name != prevFIP {
		t.Fatalf("created FIPs = %+v, want single FIP named %q", fips, prevFIP)
	}
}

// Deploy update: updating a recorded compose VM without a public IP
// announces floating_ip_name in preview matching the name deploy sends.
func TestDeploy_UpdateWithoutIP_PreviewShowsFloatingIPName(t *testing.T) {
	dir := t.TempDir()
	composePath := filepath.Join(dir, "docker-compose.yml")
	if err := os.WriteFile(composePath, []byte("services:\n  web:\n    image: nginx:1.27\n    ports:\n      - \"80:80\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	const vmID = "00000000-0000-4000-8000-000000000044"
	cloud := &faultCloud{
		vms: []faultVM{{ID: vmID, Name: "evo-demo", Status: "active"}},
	}
	rec := state.DeploymentRecord{
		ID:          vmID,
		VMID:        vmID,
		VMName:      "evo-demo",
		ProjectID:   faultProject,
		Region:      faultZone,
		Status:      "provisioned",
		ComposePath: composePath,
	}
	if err := state.Write(state.DefaultPath(dir), &state.File{Deployments: []state.DeploymentRecord{rec}}); err != nil {
		t.Fatal(err)
	}
	r := New(func(map[string]any) (*engine.Engine, error) {
		return &engine.Engine{
			Config: config.Config{
				ProjectID:   faultProject,
				Region:      faultZone,
				KeyID:       "k",
				Secret:      "s",
				ComposeFile: composePath,
			},
			Auth:     staticToken{},
			Cloud:    cloud,
			Printer:  output.NewWithWriter(&bytes.Buffer{}, output.ModeText, false),
			StateDir: dir,
		}, nil
	})
	r.SetStateDir(dir)

	prevText, _ := r.handlers["deploy"](context.Background(), map[string]any{"compose_file": composePath})
	var prev map[string]any
	if err := json.Unmarshal([]byte(prevText), &prev); err != nil {
		t.Fatalf("unmarshal deploy preview: %v (%s)", err, prevText)
	}
	wantFIP := "fip-" + vmID
	if prev["status"] != "confirmation_required" || prev["floating_ip_name"] != wantFIP {
		t.Fatalf("deploy update preview = %s, want confirmation_required with floating_ip_name=%q", prevText, wantFIP)
	}
}

// deploy_apply preview and execution use the same target-VM,
// interface, already-attached IP, AttachFIPID, and receipt rules.
func TestDeployApply_PreviewMatchesApply_OldReceiptAttachedAndAttachFIPID(t *testing.T) {
	t.Run("old_receipt_of_renamed_vm", func(t *testing.T) {
		c := findFaultCase(t, "deploy_apply")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		w, r, dir := c.world(t, cancel)
		cloud := w.(computeWorld)

		base := provision.FitName("web", "-fip")
		wantFallback := provision.NextFIPName(base, 1)
		attempt := "evo-fip-renamed-vm"
		sf := &state.File{}
		floatingip.Note(sf, state.LostFloatingIP{
			Name:        base,
			Attempt:     attempt,
			ProjectID:   faultProject,
			VMName:      "web",
			VMID:        "vm-old-renamed",
			RequestedAt: time.Unix(1792000000, 0),
			Answered:    true,
		})
		if err := state.Write(state.DefaultPath(dir), sf); err != nil {
			t.Fatal(err)
		}
		cloud.mu.Lock()
		cloud.vms = append(cloud.vms, faultVM{ID: "vm-old-renamed", Name: "old-web", Status: "running", FIPID: "fip-old"})
		cloud.fips = append(cloud.fips, faultFIP{
			ID:          "fip-old",
			Name:        base,
			Description: attempt,
			IP:          "203.0.113.51",
			State:       "in_use",
			VMID:        "vm-old-renamed",
		})
		cloud.mu.Unlock()

		previewArgs := maps.Clone(c.args)
		delete(previewArgs, "confirmed")
		prevText, _ := r.handlers["deploy_apply"](ctx, previewArgs)
		status, _, prevFIP := previewFloatingIPName(t, prevText)
		if status != "confirmation_required" || prevFIP != wantFallback {
			t.Fatalf("preview = (%q, %q), want (confirmation_required, %q): %s", status, prevFIP, wantFallback, prevText)
		}

		doneText, isErr := r.handlers["deploy_apply"](ctx, c.args)
		if isErr {
			t.Fatalf("confirmed deploy_apply failed: %s", doneText)
		}
		cloud.mu.Lock()
		fips := append([]faultFIP(nil), cloud.fips...)
		cloud.mu.Unlock()
		if len(fips) != 2 || fips[1].Name != wantFallback {
			t.Fatalf("created FIPs = %+v, want new FIP named %q", fips, wantFallback)
		}
	})

	t.Run("adopted_vm_already_has_attached_fip", func(t *testing.T) {
		prevWait := deployplan.SSHPortWait
		prevDial := deployplan.DialSSH
		deployplan.SSHPortWait = time.Millisecond
		deployplan.DialSSH = func(context.Context, string, time.Duration) error { return errors.New("test no dial") }
		t.Cleanup(func() {
			deployplan.SSHPortWait = prevWait
			deployplan.DialSSH = prevDial
		})
		c := findFaultCase(t, "deploy_apply")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		w, r, dir := c.world(t, cancel)
		cloud := w.(computeWorld)

		const vmID = "00000000-0000-4000-8000-000000000055"
		cloud.mu.Lock()
		cloud.vms = append(cloud.vms, faultVM{ID: vmID, Name: "web", Status: "running", FIPID: "fip-existing"})
		cloud.fips = append(cloud.fips, faultFIP{
			ID:    "fip-existing",
			Name:  "existing-static-fip",
			IP:    "203.0.113.52",
			State: "in_use",
			VMID:  vmID,
		})
		cloud.mu.Unlock()
		rec := state.DeploymentRecord{
			ID:           vmID,
			VMID:         vmID,
			VMName:       "web",
			ProjectID:    faultProject,
			FloatingIPID: "fip-existing",
			VMIP:         "203.0.113.52",
			Status:       "creating",
		}
		if err := state.Write(state.DefaultPath(dir), &state.File{Deployments: []state.DeploymentRecord{rec}}); err != nil {
			t.Fatal(err)
		}

		previewArgs := maps.Clone(c.args)
		delete(previewArgs, "confirmed")
		prevText, _ := r.handlers["deploy_apply"](ctx, previewArgs)
		status, _, prevFIP := previewFloatingIPName(t, prevText)
		if status != "confirmation_required" || prevFIP != "" {
			t.Fatalf("preview with existing attached FIP = (status=%q, floating_ip_name=%q), want omitted: %s", status, prevFIP, prevText)
		}

		doneText, isErr := r.handlers["deploy_apply"](ctx, c.args)
		if isErr {
			t.Fatalf("confirmed deploy_apply failed: %s", doneText)
		}
		for _, call := range w.callLog() {
			if strings.HasPrefix(call, "CreateFloatingIP") {
				t.Fatalf("CreateFloatingIP called although VM already had attached FIP: %v", w.callLog())
			}
		}
	})

	t.Run("saved_plan_with_attach_fip_id", func(t *testing.T) {
		cloud := &faultCloud{
			fips: []faultFIP{{
				ID:    "fip-old-plan",
				Name:  "legacy-plan-fip",
				IP:    "203.0.113.53",
				State: "available",
			}},
		}
		r, dir := faultToolsRegistry(t, cloud)
		plan := withOwnerSSHKey(faultPlan())
		plan.Network.AttachFIPID = "fip-old-plan"
		if err := deployplan.Save(dir, plan); err != nil {
			t.Fatal(err)
		}

		prevText, _ := r.handlers["deploy_apply"](context.Background(), map[string]any{"plan_id": plan.PlanID})
		status, _, prevFIP := previewFloatingIPName(t, prevText)
		if status != "confirmation_required" || prevFIP != "" {
			t.Fatalf("preview with AttachFIPID = (status=%q, floating_ip_name=%q), want omitted: %s", status, prevFIP, prevText)
		}

		prevWait := deployplan.SSHPortWait
		prevDial := deployplan.DialSSH
		deployplan.SSHPortWait = time.Millisecond
		deployplan.DialSSH = func(context.Context, string, time.Duration) error { return errors.New("test no dial") }
		t.Cleanup(func() {
			deployplan.SSHPortWait = prevWait
			deployplan.DialSSH = prevDial
		})
		doneText, isErr := r.handlers["deploy_apply"](context.Background(), map[string]any{"plan_id": plan.PlanID, "confirmed": true})
		if isErr {
			t.Fatalf("confirmed deploy_apply with AttachFIPID failed: %s", doneText)
		}
		for _, call := range cloud.callLog() {
			if strings.HasPrefix(call, "CreateFloatingIP") {
				t.Fatalf("CreateFloatingIP called although plan had AttachFIPID: %v", cloud.callLog())
			}
		}
	})
}

// Unnamed provision skips a VM name held by a local creating record
// in another zone instead of picking the occupied name and failing with USAGE.
type twoZoneProvisionCloud struct {
	*faultCloud
	zone2ID string
}

func (c *twoZoneProvisionCloud) ListAvailabilityZones(context.Context) ([]*provision.AvailabilityZone, error) {
	on := true
	return []*provision.AvailabilityZone{
		{ID: faultZone, Name: "ru.AZ-1", Enabled: &on},
		{ID: c.zone2ID, Name: "ru.AZ-2", Enabled: &on},
	}, nil
}

func (c *twoZoneProvisionCloud) ListSubnets(context.Context, string) ([]*provision.Subnet, error) {
	dns := []any{"203.0.113.53"}
	return []*provision.Subnet{
		{ID: faultSubnet, Name: "main-ru.AZ-1", AvailabilityZoneID: faultZone, Default: true, RoutedNetwork: true, State: "created", DNSServers: &dns},
		{ID: "00000000-0000-4000-8000-000000000022", Name: "main-ru.AZ-2", AvailabilityZoneID: c.zone2ID, Default: true, RoutedNetwork: true, State: "created", DNSServers: &dns},
	}, nil
}

func (c *twoZoneProvisionCloud) ListSecurityGroups(context.Context, string) ([]*provision.SecurityGroup, error) {
	return []*provision.SecurityGroup{
		{ID: faultSG, Name: "SSH-access_ru.AZ-1", AvailabilityZoneID: faultZone, Default: true},
		{ID: "00000000-0000-4000-8000-000000000032", Name: "SSH-access_ru.AZ-2", AvailabilityZoneID: c.zone2ID, Default: true},
	}, nil
}

func TestProvision_UnnamedSkipsCreatingVMInOtherZone(t *testing.T) {
	const zone2ID = "00000000-0000-4000-8000-0000000000a2"
	base := &faultCloud{
		vms: []faultVM{{ID: "vm-az1", Name: "evo-vm", Status: "creating"}},
		flavors: []*provision.Flavor{{
			ID: faultFlavor, Name: "low-1-1", VCPUs: 1, RAMGB: 1, Share: "1:1", GPU: new(int), Type: &provision.FlavorType{},
			Zones: []provision.FlavorZone{
				{ID: faultZone, Name: "ru.AZ-1", Enabled: true},
				{ID: zone2ID, Name: "ru.AZ-2", Enabled: true},
			},
		}},
	}
	cloud := &twoZoneProvisionCloud{faultCloud: base, zone2ID: zone2ID}
	dir := t.TempDir()
	rec := state.DeploymentRecord{
		ID:        "vm-az1",
		VMID:      "vm-az1",
		VMName:    "evo-vm",
		ProjectID: faultProject,
		Region:    faultZone,
		Source:    state.SourceProvision,
		Status:    "creating",
	}
	if err := state.Write(state.DefaultPath(dir), &state.File{Deployments: []state.DeploymentRecord{rec}}); err != nil {
		t.Fatal(err)
	}
	r := New(func(ov map[string]any) (*engine.Engine, error) {
		region := faultZone
		if v, ok := ov["Region"].(string); ok && v != "" {
			region = v
		}
		return &engine.Engine{
			Config: config.Config{
				ProjectID: faultProject,
				Region:    region,
				ImageID:   faultImage,
				Flavor:    "auto",
				KeyID:     "k",
				Secret:    "s",
			},
			Auth:         staticToken{},
			Cloud:        cloud,
			Printer:      output.NewWithWriter(&bytes.Buffer{}, output.ModeText, false),
			StateDir:     dir,
			SSHKeyLoader: func() ([]byte, string, error) { return []byte("key"), "ssh-ed25519 AAAA test", nil },
			Timings:      engine.Timings{VMPollInterval: time.Millisecond, FIPPollInterval: time.Millisecond, IfacePollInterval: time.Millisecond, FIPRetryInterval: time.Millisecond, FIPLookupInterval: time.Millisecond},
		}, nil
	})
	r.SetStateDir(dir)

	prevText, _ := r.handlers["provision"](context.Background(), map[string]any{"region": zone2ID})
	status, prevVM, prevFIP := previewFloatingIPName(t, prevText)
	if status != "confirmation_required" || prevVM != "evo-vm-2" || prevFIP != "fip-evo-vm-2-boot" {
		t.Fatalf("preview in zone2 = (%q, %q, %q), want (confirmation_required, evo-vm-2, fip-evo-vm-2-boot): %s", status, prevVM, prevFIP, prevText)
	}

	doneText, isErr := withTestApproval(r.handlers["provision"])(context.Background(), map[string]any{"region": zone2ID, "confirmed": true})
	if isErr {
		t.Fatalf("confirmed unnamed provision in zone2 failed: %s", doneText)
	}
	if got := base.vms[len(base.vms)-1].Name; got != "evo-vm-2" {
		t.Fatalf("created VM name = %q, want evo-vm-2", got)
	}
}

// First ListFloatingIPs times out during preview (marked unchecked),
// second returns the base name occupied -> confirmed call re-asks with the
// updated fallback name and sends zero POSTs.
type flakyFIPListCloud struct {
	*faultCloud
	listCalls int
	occupied  string
}

func (c *flakyFIPListCloud) ListFloatingIPs(ctx context.Context, projectID string) ([]*provision.FloatingIP, error) {
	c.listCalls++
	if c.listCalls == 1 {
		return nil, context.DeadlineExceeded
	}
	list, err := c.faultCloud.ListFloatingIPs(ctx, projectID)
	if err != nil {
		return nil, err
	}
	if c.occupied != "" {
		list = append(list, &provision.FloatingIP{ID: "fip-occupied", Name: c.occupied, IPAddress: "203.0.113.60", State: "in_use"})
	}
	return list, nil
}

func TestPreview_ListFloatingIPsTimeoutMarksUncheckedAndReconfirmsOnDrift(t *testing.T) {
	base := &faultCloud{}
	fipBase := provision.DefaultBootFIPName("web")
	wantNext := provision.NextFIPName(fipBase, 1)
	cloud := &flakyFIPListCloud{faultCloud: base, occupied: fipBase}
	dir := t.TempDir()
	r := New(func(map[string]any) (*engine.Engine, error) {
		return &engine.Engine{
			Config: config.Config{
				ProjectID: faultProject,
				Region:    faultZone,
				ImageID:   faultImage,
				Flavor:    "auto",
				KeyID:     "k",
				Secret:    "s",
			},
			Auth:         staticToken{},
			Cloud:        cloud,
			Printer:      output.NewWithWriter(&bytes.Buffer{}, output.ModeText, false),
			StateDir:     dir,
			SSHKeyLoader: func() ([]byte, string, error) { return []byte("key"), "ssh-ed25519 AAAA test", nil },
			Timings:      engine.Timings{VMPollInterval: time.Millisecond, FIPPollInterval: time.Millisecond, IfacePollInterval: time.Millisecond, FIPRetryInterval: time.Millisecond, FIPLookupInterval: time.Millisecond},
		}, nil
	})
	r.SetStateDir(dir)

	ctx := WithConsentSession(t.Context(), "test")
	prevText, _ := r.handlers["provision"](ctx, map[string]any{"name": "web"})
	if checked, ok := previewFloatingIPNameChecked(t, prevText); !ok || checked {
		t.Fatalf("preview floating_ip_name_checked = (val=%v, present=%v), want (false, true): %s", checked, ok, prevText)
	}
	status, _, prevFIP := previewFloatingIPName(t, prevText)
	if status != "confirmation_required" || prevFIP != fipBase {
		t.Fatalf("first preview = (%q, %q), want (confirmation_required, %q): %s", status, prevFIP, fipBase, prevText)
	}

	// Second call has confirmed=true, but ListFloatingIPs now shows base taken.
	driftText, isErr := r.handlers["provision"](ctx, map[string]any{"name": "web", "confirmed": true, "preview_id": decode(t, prevText)["preview_id"]})
	if !isErr {
		t.Fatalf("confirmed call proceeded on drifted floating IP name: %s", driftText)
	}
	status2, _, fip2 := previewFloatingIPName(t, driftText)
	if status2 != "confirmation_required" || fip2 != wantNext {
		t.Fatalf("re-preview = (%q, %q), want (confirmation_required, %q): %s", status2, fip2, wantNext, driftText)
	}
	for _, call := range base.callLog() {
		if strings.HasPrefix(call, "CreateVM") || strings.HasPrefix(call, "CreateFloatingIP") {
			t.Fatalf("drifted confirmation sent a POST: %v", base.callLog())
		}
	}

	// Approving the updated preview succeeds with wantNext.
	doneText, doneErr := withTestApproval(r.handlers["provision"])(context.Background(), map[string]any{"name": "web", "confirmed": true})
	if doneErr {
		t.Fatalf("confirmed call after updated preview failed: %s", doneText)
	}
	base.mu.Lock()
	fips := append([]faultFIP(nil), base.fips...)
	base.mu.Unlock()
	if len(fips) != 1 || fips[0].Name != wantNext {
		t.Fatalf("created FIPs = %+v, want [%s]", fips, wantNext)
	}

	t.Run("deploy", func(t *testing.T) {
		deployDir := t.TempDir()
		composePath := filepath.Join(deployDir, "docker-compose.yml")
		if err := os.WriteFile(composePath, []byte("services:\n  web:\n    image: nginx:1.27\n    ports:\n      - \"80:80\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		dBase := &faultCloud{}
		const deployVMName = "evo-demo"
		dFipBase := provision.DefaultBootFIPName(deployVMName)
		dWantNext := provision.NextFIPName(dFipBase, 1)
		dCloud := &flakyFIPListCloud{faultCloud: dBase, occupied: dFipBase}
		dr := New(func(map[string]any) (*engine.Engine, error) {
			return &engine.Engine{
				Config: config.Config{
					ProjectID:   faultProject,
					ProjectName: "demo",
					Region:      faultZone,
					ImageID:     faultImage,
					Flavor:      "auto",
					KeyID:       "k",
					Secret:      "s",
					ComposeFile: composePath,
				},
				Auth:     staticToken{},
				Cloud:    dCloud,
				Printer:  output.NewWithWriter(&bytes.Buffer{}, output.ModeText, false),
				StateDir: deployDir,
			}, nil
		})
		dr.SetStateDir(deployDir)

		dPrev, _ := dr.handlers["deploy"](context.Background(), map[string]any{"compose_file": composePath})
		if checked, ok := previewFloatingIPNameChecked(t, dPrev); !ok || checked {
			t.Fatalf("deploy preview floating_ip_name_checked = (val=%v, present=%v), want (false, true): %s", checked, ok, dPrev)
		}
		dStatus, _, dPrevFIP := previewFloatingIPName(t, dPrev)
		if dStatus != "confirmation_required" || dPrevFIP != dFipBase {
			t.Fatalf("deploy first preview = (%q, %q), want (confirmation_required, %q): %s", dStatus, dPrevFIP, dFipBase, dPrev)
		}

		// Confirmed deploy sees occupied base name and returns updated preview with zero POSTs.
		dDrift, dErr := dr.handlers["deploy"](context.Background(), map[string]any{"compose_file": composePath, "confirmed": true})
		if !dErr {
			t.Fatalf("confirmed deploy proceeded on drifted floating IP name: %s", dDrift)
		}
		dStatus2, _, dFIP2 := previewFloatingIPName(t, dDrift)
		if dStatus2 != "confirmation_required" || dFIP2 != dWantNext {
			t.Fatalf("deploy re-preview = (%q, %q), want (confirmation_required, %q): %s", dStatus2, dFIP2, dWantNext, dDrift)
		}
		for _, call := range dBase.callLog() {
			if strings.HasPrefix(call, "CreateVM") || strings.HasPrefix(call, "CreateFloatingIP") {
				t.Fatalf("drifted deploy confirmation sent a POST: %v", dBase.callLog())
			}
		}
	})
}

// When Auth.Token fails during deploy_apply preview lookup, zero cloud
// calls (including ListFloatingIPs) are made.
type failingAuthProvider struct{}

func (failingAuthProvider) Token(context.Context) (auth.Token, error) {
	return auth.Token{}, errors.New("auth failed")
}

type countingListFIPCloud struct {
	*faultCloud
	listFIPCalls int
}

func (c *countingListFIPCloud) ListFloatingIPs(ctx context.Context, projectID string) ([]*provision.FloatingIP, error) {
	c.listFIPCalls++
	return c.faultCloud.ListFloatingIPs(ctx, projectID)
}

func TestDeployApply_PreviewAuthFailure_ZeroListFloatingIPCalls(t *testing.T) {
	dir := t.TempDir()
	plan := withOwnerSSHKey(faultPlan())
	if err := deployplan.Save(dir, plan); err != nil {
		t.Fatal(err)
	}
	sf := &state.File{}
	floatingip.Note(sf, state.LostFloatingIP{
		Name:        provision.FitName("web", "-fip"),
		Attempt:     "evo-fip-auth-check",
		ProjectID:   faultProject,
		VMName:      "web",
		RequestedAt: time.Unix(1792000000, 0),
		Answered:    true,
	})
	if err := state.Write(state.DefaultPath(dir), sf); err != nil {
		t.Fatal(err)
	}
	cloud := &countingListFIPCloud{faultCloud: &faultCloud{}}
	eng := &engine.Engine{
		Config:   config.Config{ProjectID: faultProject, KeyID: "k", Secret: "s"},
		Auth:     failingAuthProvider{},
		Cloud:    cloud,
		Printer:  output.NewWithWriter(&bytes.Buffer{}, output.ModeText, false),
		StateDir: dir,
	}

	got := resolveDeployApplyFloatingIP(context.Background(), eng, plan, "", false)
	if got.Err == nil {
		t.Fatal("expected auth error to be reported")
	}
	if cloud.listFIPCalls != 0 {
		t.Fatalf("ListFloatingIPs called %d times after Auth.Token failure, want 0", cloud.listFIPCalls)
	}
}

type upfrontFIP400Cloud struct {
	*faultCloud
	refuseBootFIP bool
	listCalls     int
	onListFIPs    func(call int)
}

func (c *upfrontFIP400Cloud) CreateFloatingIP(ctx context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	c.mu.Lock()
	refuse := c.refuseBootFIP
	c.mu.Unlock()
	if refuse {
		return nil, &provision.StatusError{Status: 400, Body: "interface_id required"}
	}
	return c.faultCloud.CreateFloatingIP(ctx, req)
}

func (c *upfrontFIP400Cloud) ListFloatingIPs(ctx context.Context, projectID string) ([]*provision.FloatingIP, error) {
	c.mu.Lock()
	c.listCalls++
	n := c.listCalls
	hook := c.onListFIPs
	c.mu.Unlock()
	if hook != nil {
		hook(n)
	}
	return c.faultCloud.ListFloatingIPs(ctx, projectID)
}

// When provision's upfront boot FIP reservation is refused (HTTP 400) and
// wait=false returns creating with next_args, resuming verbatim on a fresh
// Registry must preserve the preview-agreed FIP choice: either create that exact
// agreed name ("fip-web-boot", not "fip-<vm_id>") or return confirmation_required
// with vm_id before any POST /floating-ips if the choice changed.
func TestProvision_UpfrontFIPRefused400_WaitFalse_ContinuePreservesAgreedFIP(t *testing.T) {
	runUpfront := func(t *testing.T) (*upfrontFIP400Cloud, string, string, map[string]any) {
		t.Helper()
		base := &faultCloud{slow: true}
		cloud := &upfrontFIP400Cloud{faultCloud: base, refuseBootFIP: true}
		r, dir := faultToolsRegistryOver(t, cloud)

		// 1. Initial preview agrees on "fip-web-boot".
		ctx := WithConsentSession(t.Context(), "test")
		prevText, _ := r.handlers["provision"](ctx, map[string]any{"name": "web"})
		st, _, prevFIP := previewFloatingIPName(t, prevText)
		if st != "confirmation_required" || prevFIP != "fip-web-boot" {
			t.Fatalf("initial preview = (%q, %q), want (confirmation_required, fip-web-boot): %s", st, prevFIP, prevText)
		}
		var prevObj map[string]any
		if err := json.Unmarshal([]byte(prevText), &prevObj); err != nil {
			t.Fatal(err)
		}
		tok1, _ := prevObj["preview_token"].(string)
		if tok1 == "" {
			t.Fatalf("initial preview missing preview_token: %s", prevText)
		}

		// 2. Confirmed call with wait=false: upfront FIP gets HTTP 400, VM is created,
		// returns creating with next_args (without preview_token or FloatingIPID).
		createText, isErr := withTestApproval(r.handlers["provision"])(context.Background(), map[string]any{
			"name":          "web",
			"confirmed":     true,
			"preview_token": tok1,
			"wait":          false,
		})
		if isErr {
			t.Fatalf("wait=false provision failed: %s", createText)
		}
		var createObj map[string]any
		if err := json.Unmarshal([]byte(createText), &createObj); err != nil {
			t.Fatal(err)
		}
		if createObj["status"] != "creating" {
			t.Fatalf("status = %v, want creating: %s", createObj["status"], createText)
		}
		vmID, _ := createObj["vm_id"].(string)
		nextArgs, _ := createObj["next_args"].(map[string]any)
		if vmID == "" || nextArgs == nil {
			t.Fatalf("creating response missing vm_id or next_args: %s", createText)
		}
		sf, err := state.Read(state.DefaultPath(dir))
		if err != nil {
			t.Fatal(err)
		}
		rec := sf.FindDeployment(vmID)
		if rec == nil || rec.FloatingIPID != "" || rec.PlannedFloatingIP == nil || rec.PlannedFloatingIP.Name != "fip-web-boot" {
			t.Fatalf("saved creating record = %+v, want empty FloatingIPID and PlannedFloatingIP=fip-web-boot", rec)
		}

		// VM becomes active and cloud accepts post-boot FIP creation.
		base.mu.Lock()
		cloud.refuseBootFIP = false
		base.slow = false
		for i := range base.vms {
			base.vms[i].Status = "active"
		}
		base.mu.Unlock()
		return cloud, dir, vmID, nextArgs
	}

	countCalls := func(c *faultCloud) (vmCreates, fipCreates int) {
		for _, call := range c.callLog() {
			switch call {
			case "CreateVM":
				vmCreates++
			case "CreateFloatingIP":
				fipCreates++
			}
		}
		return vmCreates, fipCreates
	}

	t.Run("unchanged_name_new_registry", func(t *testing.T) {
		cloud, dir, vmID, nextArgs := runUpfront(t)
		rFresh, _ := faultToolsRegistryOverDir(t, cloud, dir)

		doneText, isErr := rFresh.handlers["provision"](context.Background(), nextArgs)
		if isErr {
			t.Fatalf("verbatim next_args continuation on fresh Registry failed: %s", doneText)
		}
		var doneObj map[string]any
		if err := json.Unmarshal([]byte(doneText), &doneObj); err != nil {
			t.Fatal(err)
		}
		if doneObj["status"] != "ok" || doneObj["vm_id"] != vmID {
			t.Fatalf("continuation answer = %s, want ok for vm_id=%q", doneText, vmID)
		}
		vmCreates, fipCreates := countCalls(cloud.faultCloud)
		if vmCreates != 1 || fipCreates != 1 {
			t.Fatalf("calls = (CreateVM=%d, CreateFloatingIP=%d), want (1, 1); log=%v", vmCreates, fipCreates, cloud.callLog())
		}
		cloud.mu.Lock()
		fips := append([]faultFIP(nil), cloud.fips...)
		cloud.mu.Unlock()
		if len(fips) != 1 || fips[0].Name != "fip-web-boot" {
			t.Fatalf("created FIPs = %+v, want single FIP named fip-web-boot (not fip-%s)", fips, vmID)
		}
		sf, err := state.Read(state.DefaultPath(dir))
		if err != nil {
			t.Fatal(err)
		}
		if rec := sf.FindDeployment(vmID); rec == nil || rec.PlannedFloatingIP != nil {
			t.Fatalf("finished record should clear PlannedFloatingIP, got %+v", rec)
		}
	})

	t.Run("occupied_before_continue_reconfirms_with_vm_id_new_registry", func(t *testing.T) {
		cloud, dir, vmID, nextArgs := runUpfront(t)
		cloud.mu.Lock()
		cloud.fips = append(cloud.fips, faultFIP{
			ID:    faultID(0xd1),
			Name:  "fip-web-boot",
			IP:    "203.0.113.201",
			State: "in_use",
			VMID:  faultID(0xee),
		})
		cloud.mu.Unlock()

		rFresh, _ := faultToolsRegistryOverDir(t, cloud, dir)
		driftText, isErr := rFresh.handlers["provision"](context.Background(), nextArgs)
		if !isErr {
			t.Fatalf("expected confirmation_required when agreed FIP became occupied, got ok: %s", driftText)
		}
		st, _, nextFIP := previewFloatingIPName(t, driftText)
		if st != "confirmation_required" || nextFIP != "fip-web-boot1" {
			t.Fatalf("re-preview = (%q, %q), want (confirmation_required, fip-web-boot1): %s", st, nextFIP, driftText)
		}
		var driftObj map[string]any
		if err := json.Unmarshal([]byte(driftText), &driftObj); err != nil {
			t.Fatal(err)
		}
		tok2, _ := driftObj["preview_token"].(string)
		adopts, _ := driftObj["adopts"].(map[string]any)
		if driftObj["vm_id"] != vmID || adopts["vm_id"] != vmID || tok2 == "" {
			t.Fatalf("re-preview missing vm_id=%q / adopts / preview_token: %s", vmID, driftText)
		}
		vmCreates, fipCreates := countCalls(cloud.faultCloud)
		if vmCreates != 1 || fipCreates != 0 {
			t.Fatalf("before fresh consent: calls = (CreateVM=%d, CreateFloatingIP=%d), want (1, 0)", vmCreates, fipCreates)
		}

		// Confirming the updated preview finishes the same VM with "fip-web-boot-r1".
		confirmArgs := maps.Clone(nextArgs)
		confirmArgs["preview_token"] = tok2
		doneText, doneErr := rFresh.handlers["provision"](context.Background(), confirmArgs)
		if doneErr {
			t.Fatalf("confirmed continuation failed: %s", doneText)
		}
		vmCreates, fipCreates = countCalls(cloud.faultCloud)
		if vmCreates != 1 || fipCreates != 1 {
			t.Fatalf("after confirmation: calls = (CreateVM=%d, CreateFloatingIP=%d), want (1, 1)", vmCreates, fipCreates)
		}
		cloud.mu.Lock()
		var createdNames []string
		for _, f := range cloud.fips {
			if f.ID != faultID(0xd1) {
				createdNames = append(createdNames, f.Name)
			}
		}
		cloud.mu.Unlock()
		if len(createdNames) != 1 || createdNames[0] != "fip-web-boot1" {
			t.Fatalf("created FIP names = %v, want [fip-web-boot1]", createdNames)
		}
	})

	t.Run("late_collision_during_continue_reconfirms_with_vm_id_new_registry", func(t *testing.T) {
		cloud, dir, vmID, nextArgs := runUpfront(t)
		cloud.mu.Lock()
		baseListCalls := cloud.listCalls
		cloud.onListFIPs = func(call int) {
			// baseListCalls+1 is planProvision; baseListCalls+2 is AssignFloatingIPNamedWithSave.
			if call == baseListCalls+2 {
				cloud.mu.Lock()
				cloud.fips = append(cloud.fips, faultFIP{
					ID:    faultID(0xd2),
					Name:  "fip-web-boot",
					IP:    "203.0.113.202",
					State: "in_use",
					VMID:  faultID(0xef),
				})
				cloud.onListFIPs = nil
				cloud.mu.Unlock()
			}
		}
		cloud.mu.Unlock()

		rFresh, _ := faultToolsRegistryOverDir(t, cloud, dir)
		driftText, isErr := rFresh.handlers["provision"](context.Background(), nextArgs)
		if !isErr {
			t.Fatalf("expected confirmation_required on late TOCTOU collision, got ok: %s", driftText)
		}
		st, _, nextFIP := previewFloatingIPName(t, driftText)
		if st != "confirmation_required" || nextFIP != "fip-web-boot1" {
			t.Fatalf("late re-preview = (%q, %q), want (confirmation_required, fip-web-boot1): %s", st, nextFIP, driftText)
		}
		var driftObj map[string]any
		if err := json.Unmarshal([]byte(driftText), &driftObj); err != nil {
			t.Fatal(err)
		}
		if driftObj["vm_id"] != vmID || driftObj["preview_token"] == "" || driftObj["preview_token"] == nil {
			t.Fatalf("late re-preview missing vm_id=%q or preview_token: %s", vmID, driftText)
		}
		vmCreates, fipCreates := countCalls(cloud.faultCloud)
		if vmCreates != 1 || fipCreates != 0 {
			t.Fatalf("on late TOCTOU collision: calls = (CreateVM=%d, CreateFloatingIP=%d), want (1, 0)", vmCreates, fipCreates)
		}
	})
}
