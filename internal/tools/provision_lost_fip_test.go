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
