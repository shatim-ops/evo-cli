// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/shatim-ops/evo-cli/internal/state"
)

// D69, PR 5: destroy over MCP answers within the budget. A VM the cloud is
// still deleting is "deleting" — not deleted, not an error — with the next
// step; its floating IP and record stay until it is gone, and the repeat
// of the call waits for it again without a second DELETE.

// destroyWorld is a VM made by provision in a cloud that then deletes
// slowly, with a budgeted registry: the provision of the setup has
// progressBudget (it must finish), destroy then worldBudget (#793).
func destroyWorld(t *testing.T) (*faultCloud, string, *Registry, string) {
	t.Helper()
	faultToolsIsolate(t)
	cloud := &faultCloud{}
	dir := t.TempDir()
	timings := provisionTimings()
	timings.DestroyPollInterval = time.Millisecond
	timings.DestroyPollTimeout = time.Hour
	r := progressed(budgetComputeRegistry(t, cloud, dir, timings))
	m := decode(t, mustCall(t, r, "provision", map[string]any{"name": "web", "confirmed": true}))
	vmID, _ := m["vm_id"].(string)
	if m["status"] != "ok" || vmID == "" {
		t.Fatalf("provision: %v", m)
	}
	budgeted(r)
	cloud.mu.Lock()
	cloud.slow = true
	cloud.mu.Unlock()
	return cloud, dir, r, vmID
}

func deleteCalls(cloud *faultCloud) int {
	n := 0
	for _, c := range cloud.callLog() {
		if strings.HasPrefix(c, "DeleteVM") {
			n++
		}
	}
	return n
}

func TestD69_DestroyAnswersDeletingWithTheNextStep(t *testing.T) {
	synctest.Test(t, checkDestroyAnswersDeletingWithTheNextStep)
}

func checkDestroyAnswersDeletingWithTheNextStep(t *testing.T) {
	cloud, dir, r, vmID := destroyWorld(t)
	start := time.Now()
	text, isErr := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
	if time.Now().After(start.Add(worldBudget)) {
		t.Fatalf("destroy took %s, budget %s", time.Since(start), worldBudget)
	}
	m := decode(t, text)
	if isErr || m["status"] != "deleting" || m["vm_id"] != vmID || m["vm_status"] != "deleting" {
		t.Fatalf("want deleting with the VM and its state, not an error: %s", text)
	}
	if m["next_tool"] != "destroy" {
		t.Errorf("next_tool %v, want destroy: %s", m["next_tool"], text)
	}
	if _, ok := m["way_out"]; ok {
		t.Errorf("the first answer, the delete just sent, names a way out: %s", text)
	}
	if args, _ := m["next_args"].(map[string]any); args["vm_id"] != vmID || args["confirmed"] != true {
		t.Errorf("next_args do not repeat the delete: %v", args)
	}
	sf, _ := state.Read(state.DefaultPath(dir))
	if len(sf.Deployments) != 1 || sf.Deployments[0].Status != "destroying" || sf.Deployments[0].FloatingIPID == "" {
		t.Errorf("the record does not stay destroying with its floating IP: %+v", sf.Deployments)
	}
	cloud.mu.Lock()
	released := 0
	for _, f := range cloud.fips {
		if f.deleted {
			released++
		}
	}
	cloud.mu.Unlock()
	if released != 0 {
		t.Errorf("the floating IP was released while the VM is still there")
	}

	// The repeat while the cloud is still deleting: the same answer, no
	// second DELETE (Cloud.ru refuses one with 409 in deleting, OPS-18).
	before := deleteCalls(cloud)
	text, isErr = r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
	m = decode(t, text)
	if isErr || m["status"] != "deleting" {
		t.Fatalf("repeat while deleting: %s", text)
	}
	// A VM that stays in deleting is a loop for an agent repeating the
	// call: the repeat names the way out of DeleteWayOut, the console or
	// support with the VM's id (OPS-18; axis 3).
	if way, _ := m["way_out"].(string); !strings.Contains(way, "support") || !strings.Contains(way, vmID) ||
		!strings.Contains(fmt.Sprint(m["next"]), way) {
		t.Errorf("the repeat that finds the VM deleting names no way out: %s", text)
	}
	if n := deleteCalls(cloud) - before; n != 0 {
		t.Errorf("the repeat sent %d DELETE of a VM already deleting", n)
	}

	// Gone: the repeat finishes — the record and the floating IP go.
	cloud.mu.Lock()
	for i := range cloud.vms {
		cloud.vms[i].gone = true
	}
	cloud.mu.Unlock()
	text, isErr = r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
	if m := decode(t, text); isErr || (m["status"] != "already_deleted" && m["status"] != "ok") {
		t.Fatalf("the repeat after the VM is gone does not finish: %s", text)
	}
	sf, _ = state.Read(state.DefaultPath(dir))
	if a := sf.ActiveDeployments(); len(a) != 0 {
		t.Errorf("record left: %+v", a)
	}
}

func TestD69_DestroyDeletingPreservesApprovedLostFloatingIPs(t *testing.T) {
	t.Run("unchanged_lost_fips_complete_via_next_args", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			cloud, dir, r, vmID := destroyWorld(t)
			statePath := state.DefaultPath(dir)
			extraID := faultID(0xc1)
			extraName := "web-lost-unchanged"
			attempt := "evo-fip-d69-unchanged"

			cloud.mu.Lock()
			cloud.fips = append(cloud.fips, faultFIP{
				ID:          extraID,
				Name:        extraName,
				Description: attempt,
				IP:          "203.0.113.141",
				State:       "available",
			})
			cloud.mu.Unlock()
			if err := state.Update(statePath, time.Second, func(sf *state.File) error {
				sf.LostFloatingIPs = append(sf.LostFloatingIPs, state.LostFloatingIP{
					ID:          extraID,
					Name:        extraName,
					Attempt:     attempt,
					ProjectID:   faultProject,
					VMName:      "web",
					VMID:        vmID,
					RequestedAt: time.Now().Add(-time.Minute),
				})
				return nil
			}); err != nil {
				t.Fatal(err)
			}

			// Preview then confirm -> deleting with next_args.
			prevText, prevErr := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID})
			if !prevErr || decode(t, prevText)["status"] != "confirmation_required" {
				t.Fatalf("preview: isErr=%v text=%s", prevErr, prevText)
			}
			delText, delErr := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
			delAns := decode(t, delText)
			if delErr || delAns["status"] != "deleting" {
				t.Fatalf("first destroy: isErr=%v text=%s", delErr, delText)
			}
			nextArgs, _ := delAns["next_args"].(map[string]any)
			if nextArgs["vm_id"] != vmID || nextArgs["confirmed"] != true {
				t.Fatalf("next_args = %v", nextArgs)
			}

			// Repeat next_args while still deleting -> still deleting, 0 FIP deletes.
			repText, repErr := r.handlers["destroy"](context.Background(), nextArgs)
			if repErr || decode(t, repText)["status"] != "deleting" {
				t.Fatalf("repeat while deleting: isErr=%v text=%s", repErr, repText)
			}
			cloud.mu.Lock()
			for _, f := range cloud.fips {
				if f.ID == extraID && f.deleted {
					cloud.mu.Unlock()
					t.Fatalf("extra FIP deleted while VM still deleting")
				}
			}
			for i := range cloud.vms {
				cloud.vms[i].gone = true
			}
			cloud.mu.Unlock()

			// VM gone, LostFloatingIPs unchanged -> next_args finishes cleanly without extra preview.
			doneText, doneErr := r.handlers["destroy"](context.Background(), nextArgs)
			doneAns := decode(t, doneText)
			if doneErr || (doneAns["status"] != "ok" && doneAns["status"] != "already_deleted") {
				t.Fatalf("finish via next_args: isErr=%v text=%s", doneErr, doneText)
			}
			cloud.mu.Lock()
			extraDeleted := false
			for _, f := range cloud.fips {
				if f.ID == extraID && f.deleted {
					extraDeleted = true
				}
			}
			cloud.mu.Unlock()
			if !extraDeleted {
				t.Fatalf("approved extra FIP %s was not released on completion", extraID)
			}
			sfAfter, err := state.Read(statePath)
			if err != nil {
				t.Fatal(err)
			}
			if len(sfAfter.LostFloatingIPs) != 0 || len(sfAfter.ActiveDeployments()) != 0 {
				t.Fatalf("state after completion = %+v, want empty", sfAfter)
			}
		})
	})

	for _, tc := range []struct {
		name        string
		freshReg    bool
		mutateState func(t *testing.T, statePath, vmID, fipID, fipName, attempt string)
		initialMark bool
	}{
		{
			name:        "new_receipt_between_deleting_and_next_args_same_registry",
			freshReg:    false,
			initialMark: false,
			mutateState: func(t *testing.T, statePath, vmID, fipID, fipName, attempt string) {
				t.Helper()
				if err := state.Update(statePath, time.Second, func(sf *state.File) error {
					sf.LostFloatingIPs = append(sf.LostFloatingIPs, state.LostFloatingIP{
						ID:          fipID,
						Name:        fipName,
						Attempt:     attempt,
						ProjectID:   faultProject,
						VMName:      "web",
						VMID:        vmID,
						RequestedAt: time.Now().Add(-30 * time.Second),
					})
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:        "new_receipt_between_deleting_and_next_args_restarted_registry",
			freshReg:    true,
			initialMark: false,
			mutateState: func(t *testing.T, statePath, vmID, fipID, fipName, attempt string) {
				t.Helper()
				if err := state.Update(statePath, time.Second, func(sf *state.File) error {
					sf.LostFloatingIPs = append(sf.LostFloatingIPs, state.LostFloatingIP{
						ID:          fipID,
						Name:        fipName,
						Attempt:     attempt,
						ProjectID:   faultProject,
						VMName:      "web",
						VMID:        vmID,
						RequestedAt: time.Now().Add(-30 * time.Second),
					})
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:        "answered_flipped_between_deleting_and_next_args",
			freshReg:    false,
			initialMark: true,
			mutateState: func(t *testing.T, statePath, vmID, fipID, fipName, attempt string) {
				t.Helper()
				if err := state.Update(statePath, time.Second, func(sf *state.File) error {
					for i := range sf.LostFloatingIPs {
						sf.LostFloatingIPs[i].Answered = true
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cloud, dir, r, vmID := destroyWorld(t)
				statePath := state.DefaultPath(dir)
				extraID := faultID(0xc2)
				extraName := "web-lost-changed"
				attempt := "evo-fip-d69-changed"

				cloud.mu.Lock()
				cloud.fips = append(cloud.fips, faultFIP{
					ID:          extraID,
					Name:        extraName,
					Description: attempt,
					IP:          "203.0.113.142",
					State:       "available",
				})
				cloud.mu.Unlock()
				if tc.initialMark {
					if err := state.Update(statePath, time.Second, func(sf *state.File) error {
						sf.LostFloatingIPs = append(sf.LostFloatingIPs, state.LostFloatingIP{
							ID:          extraID,
							Name:        extraName,
							Attempt:     attempt,
							ProjectID:   faultProject,
							VMName:      "web",
							VMID:        vmID,
							RequestedAt: time.Now().Add(-time.Minute),
							Answered:    false,
						})
						return nil
					}); err != nil {
						t.Fatal(err)
					}
				}

				// Preview + confirm -> deleting with next_args.
				prevText, prevErr := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID})
				if !prevErr || decode(t, prevText)["status"] != "confirmation_required" {
					t.Fatalf("preview: isErr=%v text=%s", prevErr, prevText)
				}
				delText, delErr := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
				delAns := decode(t, delText)
				if delErr || delAns["status"] != "deleting" {
					t.Fatalf("first destroy: isErr=%v text=%s", delErr, delText)
				}
				nextArgs, _ := delAns["next_args"].(map[string]any)

				// Mutate LostFloatingIPs between deleting and next_args, and mark VM gone.
				tc.mutateState(t, statePath, vmID, extraID, extraName, attempt)
				cloud.mu.Lock()
				for i := range cloud.vms {
					cloud.vms[i].gone = true
				}
				cloud.mu.Unlock()

				reg := r
				if tc.freshReg {
					timings := provisionTimings()
					timings.DestroyPollInterval = time.Millisecond
					timings.DestroyPollTimeout = time.Hour
					reg = budgetComputeRegistry(t, cloud, dir, timings)
					budgeted(reg)
				}

				// Calling next_args must require a fresh preview and release 0 unapproved FIPs.
				staleText, staleErr := reg.handlers["destroy"](context.Background(), nextArgs)
				staleAns := decode(t, staleText)
				if !staleErr || staleAns["status"] != "confirmation_required" {
					t.Fatalf("changed LostFloatingIPs via next_args: isErr=%v text=%s, want confirmation_required", staleErr, staleText)
				}
				cloud.mu.Lock()
				for _, f := range cloud.fips {
					if f.ID == extraID && f.deleted {
						cloud.mu.Unlock()
						t.Fatalf("unapproved extra FIP %s was deleted without fresh preview", extraID)
					}
				}
				cloud.mu.Unlock()
				sfMid, err := state.Read(statePath)
				if err != nil {
					t.Fatal(err)
				}
				if len(sfMid.LostFloatingIPs) != 1 {
					t.Fatalf("unapproved receipt should remain on disk, got %+v", sfMid.LostFloatingIPs)
				}

				// Fresh preview + confirm finishes cleanly and releases the now-approved FIP.
				prev2Text, prev2Err := reg.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID})
				if !prev2Err || decode(t, prev2Text)["status"] != "confirmation_required" {
					t.Fatalf("preview2: isErr=%v text=%s", prev2Err, prev2Text)
				}
				doneText, doneErr := reg.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
				doneAns := decode(t, doneText)
				if doneErr || (doneAns["status"] != "ok" && doneAns["status"] != "already_deleted") {
					t.Fatalf("finish after fresh preview: isErr=%v text=%s", doneErr, doneText)
				}
				cloud.mu.Lock()
				extraDeleted := false
				for _, f := range cloud.fips {
					if f.ID == extraID && f.deleted {
						extraDeleted = true
					}
				}
				cloud.mu.Unlock()
				if !extraDeleted {
					t.Fatalf("approved extra FIP %s was not released after fresh preview+confirm", extraID)
				}
			})
		})
	}
}
