// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/floatingip"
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
	first, _ := r.handlers["provision"](ctx, c.args)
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

	again, _ := r.handlers["provision"](context.Background(), c.args)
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
	done, _ := r.handlers["provision"](context.Background(), c.args)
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
			doneText, isErr := r.handlers[tc.tool](ctx, c.args)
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
			if tc.wantBoot && !provision.IsBootFIPOf(createdName, tc.vmName) {
				t.Fatalf("IsBootFIPOf(%q, %q) = false, want true", createdName, tc.vmName)
			}
			if !provision.IsEvoFIPOf(createdName, "", tc.vmName) {
				t.Fatalf("IsEvoFIPOf(%q, %q, %q) = false, want true", createdName, "", tc.vmName)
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
		ID:    "fip-legacy-1",
		Name:  legacyName,
		IP:    "203.0.113.31",
		State: "available",
	})
	cloud.mu.Unlock()

	previewArgs := maps.Clone(c.args)
	delete(previewArgs, "confirmed")
	prevText, _ := r.handlers["provision"](ctx, previewArgs)
	status, _, fipName := previewFloatingIPName(t, prevText)
	if status != "confirmation_required" || fipName != legacyName {
		t.Fatalf("preview = (status=%q, floating_ip_name=%q), want confirmation_required and %q (%s)", status, fipName, legacyName, prevText)
	}

	doneText, isErr := r.handlers["provision"](ctx, c.args)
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
		{"deploy_apply", provision.FitName("web", "-fip"), "creating", ""},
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
			floatingip.Note(sf, state.LostFloatingIP{
				Name:        tc.fipName,
				Attempt:     attempt,
				ProjectID:   faultProject,
				VMName:      "web",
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
			})
			cloud.mu.Unlock()

			previewArgs := maps.Clone(c.args)
			delete(previewArgs, "confirmed")
			prevText, _ := r.handlers[tc.tool](ctx, previewArgs)
			if strings.Contains(prevText, `"interrupted"`) {
				t.Fatalf("preview asked lost-address question although receipt FIP is in cloud: %s", prevText)
			}
			status, _, gotName := previewFloatingIPName(t, prevText)
			if status != "confirmation_required" || gotName != tc.fipName {
				t.Fatalf("preview = (status=%q, floating_ip_name=%q), want confirmation_required and %q (%s)", status, gotName, tc.fipName, prevText)
			}

			doneText, isErr := r.handlers[tc.tool](ctx, c.args)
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
				if done["floating_ip_id"] != "fip-settled-1" {
					t.Fatalf("confirmed floating_ip_id = %v, want fip-settled-1 (%s)", done["floating_ip_id"], doneText)
				}
			} else {
				if done["vm_ip"] != tc.fipIP {
					t.Fatalf("confirmed vm_ip = %v, want %s (%s)", done["vm_ip"], tc.fipIP, doneText)
				}
				gotState, err := state.Read(state.DefaultPath(dir))
				if err != nil || len(gotState.Deployments) != 1 || gotState.Deployments[0].FloatingIPID != "fip-settled-1" {
					t.Fatalf("state deployments = %+v (%v), want FloatingIPID fip-settled-1", gotState.Deployments, err)
				}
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

		doneText, isErr := r.handlers["provision"](ctx, c.args)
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

		text, isErr := r.handlers["provision"](ctx, c.args)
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
			doneText, isErr := r.handlers["provision"](ctx, args)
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
