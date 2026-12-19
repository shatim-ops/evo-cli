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

type lateReceiptInjectCloud struct {
	*faultCloud
	onDeleteFIP func(id string)
}

func (c *lateReceiptInjectCloud) DeleteFloatingIP(ctx context.Context, id, projectID string) error {
	if c.onDeleteFIP != nil {
		c.onDeleteFIP(id)
	}
	return c.faultCloud.DeleteFloatingIP(ctx, id, projectID)
}

func TestDestroy_ForeignReceiptAddedBeforeFinalStateUpdateRequiresPreview(t *testing.T) {
	for _, tc := range []struct {
		name          string
		withDeletingB bool
		freshRegistry bool
	}{
		{name: "released_approved_then_foreign_same_registry", withDeletingB: false, freshRegistry: false},
		{name: "released_approved_then_foreign_fresh_registry", withDeletingB: false, freshRegistry: true},
		{name: "partial_approved_then_foreign_same_registry", withDeletingB: true, freshRegistry: false},
		{name: "partial_approved_then_foreign_fresh_registry", withDeletingB: true, freshRegistry: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			faultToolsIsolate(t)
			base := &faultCloud{}
			cloud := &lateReceiptInjectCloud{faultCloud: base}
			dir := t.TempDir()
			r, _ := faultToolsRegistryOverDir(t, cloud, dir)

			m := decode(t, mustCall(t, r, "provision", map[string]any{"name": "web", "flavor": faultFlavor, "confirmed": true}))
			vmID, _ := m["vm_id"].(string)
			if m["status"] != "ok" || vmID == "" {
				t.Fatalf("provision: %v", m)
			}

			statePath := state.DefaultPath(dir)
			approvedA := faultID(0xd1)
			approvedB := faultID(0xd2)
			foreignC := faultID(0xd3)

			base.mu.Lock()
			base.fips = append(base.fips,
				faultFIP{ID: approvedA, Name: "web-lost-a", Description: "evo-fip-approved-a", IP: "203.0.113.151", State: "available"},
				faultFIP{ID: foreignC, Name: "web-lost-c", Description: "evo-fip-foreign-c", IP: "203.0.113.153", State: "available"},
			)
			if tc.withDeletingB {
				base.fips = append(base.fips, faultFIP{ID: approvedB, Name: "web-lost-b", Description: "evo-fip-approved-b", IP: "203.0.113.152", State: "deleting"})
			}
			base.mu.Unlock()

			initialMarks := []state.LostFloatingIP{
				{
					ID:          approvedA,
					Name:        "web-lost-a",
					Attempt:     "evo-fip-approved-a",
					ProjectID:   faultProject,
					VMName:      "web",
					VMID:        vmID,
					RequestedAt: time.Now().Add(-2 * time.Minute),
				},
			}
			if tc.withDeletingB {
				initialMarks = append(initialMarks, state.LostFloatingIP{
					ID:          approvedB,
					Name:        "web-lost-b",
					Attempt:     "evo-fip-approved-b",
					ProjectID:   faultProject,
					VMName:      "web",
					VMID:        vmID,
					RequestedAt: time.Now().Add(-time.Minute),
				})
			}
			if err := state.Update(statePath, time.Second, func(sf *state.File) error {
				sf.LostFloatingIPs = append(sf.LostFloatingIPs, initialMarks...)
				return nil
			}); err != nil {
				t.Fatal(err)
			}

			// 1. Preview destroy: approves A (and B if present), NOT C.
			prevText, prevErr := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID})
			if !prevErr || decode(t, prevText)["status"] != "confirmation_required" {
				t.Fatalf("preview: isErr=%v text=%s", prevErr, prevText)
			}

			// 2. Inject foreign receipt C into state.json right after releaseTargetAddresses
			// has taken its snapshot (during DeleteFloatingIP of approvedA) and before
			// the final state.Update under the state lock.
			var injected bool
			var foreignDeletes int
			cloud.onDeleteFIP = func(id string) {
				if id == foreignC {
					foreignDeletes++
				}
				if id == approvedA && !injected {
					injected = true
					if err := state.Update(statePath, time.Second, func(sf *state.File) error {
						sf.LostFloatingIPs = append(sf.LostFloatingIPs, state.LostFloatingIP{
							ID:          foreignC,
							Name:        "web-lost-c",
							Attempt:     "evo-fip-foreign-c",
							ProjectID:   faultProject,
							VMName:      "web",
							VMID:        vmID,
							RequestedAt: time.Now(),
						})
						return nil
					}); err != nil {
						t.Errorf("inject foreign receipt: %v", err)
					}
				}
			}

			// Confirm destroy: A is released, C arrives before final state.Update.
			// Must return partial, keep C untouched with 0 DELETEs, and NOT fold C
			// into the persisted or in-memory approved signature.
			delText, delErr := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
			delAns := decode(t, delText)
			if !injected {
				t.Fatalf("expected foreign receipt injection during DeleteFloatingIP(%s)", approvedA)
			}
			if delErr || delAns["status"] != "partial" || delAns["cleanup_pending"] != true {
				t.Fatalf("first destroy after late foreign receipt: isErr=%v text=%s, want status=partial cleanup_pending=true", delErr, delText)
			}
			if foreignDeletes != 0 {
				t.Fatalf("foreign FIP %s DELETE count after first destroy = %d, want 0", foreignC, foreignDeletes)
			}
			sfAfter1, err := state.Read(statePath)
			if err != nil {
				t.Fatal(err)
			}
			hasC := false
			for _, mark := range sfAfter1.LostFloatingIPs {
				if mark.ID == foreignC {
					hasC = true
				}
			}
			if !hasC {
				t.Fatalf("foreign receipt %s was dropped from state: %+v", foreignC, sfAfter1.LostFloatingIPs)
			}

			// 3. Continuation (same Registry or fresh Registry): must require a new
			// preview (confirmation_required), keep C on disk, and send 0 DELETEs for C.
			reg := r
			if tc.freshRegistry {
				reg, _ = faultToolsRegistryOverDir(t, cloud, dir)
			}
			retryText, retryErr := reg.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
			retryAns := decode(t, retryText)
			if !retryErr || retryAns["status"] != "confirmation_required" {
				t.Fatalf("retry without fresh preview: isErr=%v text=%s, want confirmation_required", retryErr, retryText)
			}
			if foreignDeletes != 0 {
				t.Fatalf("foreign FIP %s DELETE count after unapproved retry = %d, want 0", foreignC, foreignDeletes)
			}
			sfAfterRetry, err := state.Read(statePath)
			if err != nil {
				t.Fatal(err)
			}
			hasC = false
			for _, mark := range sfAfterRetry.LostFloatingIPs {
				if mark.ID == foreignC {
					hasC = true
				}
			}
			if !hasC {
				t.Fatalf("foreign receipt %s was dropped on unapproved retry: %+v", foreignC, sfAfterRetry.LostFloatingIPs)
			}

			// 4. Fresh preview + confirm finishes cleanly and releases C (and B once available).
			if tc.withDeletingB {
				base.mu.Lock()
				for i := range base.fips {
					if base.fips[i].ID == approvedB {
						base.fips[i].State = "available"
					}
				}
				base.mu.Unlock()
			}
			prev2Text, prev2Err := reg.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID})
			if !prev2Err || decode(t, prev2Text)["status"] != "confirmation_required" {
				t.Fatalf("fresh preview: isErr=%v text=%s", prev2Err, prev2Text)
			}
			doneText, doneErr := reg.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
			doneAns := decode(t, doneText)
			if doneErr || (doneAns["status"] != "ok" && doneAns["status"] != "already_deleted") {
				t.Fatalf("finish after fresh preview: isErr=%v text=%s", doneErr, doneText)
			}
			if foreignDeletes != 1 {
				t.Fatalf("foreign FIP %s DELETE count after fresh approval = %d, want 1", foreignC, foreignDeletes)
			}
		})
	}
}
