// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/floatingip"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// A consented call that ends at its time limit with the operation still
// going — its answer names the same tool as the next step — keeps its
// record: the step of a wait carries no consent and writes no intent, so
// the start of the operation would be known to no one, and the limit of
// its repeats could not count from it (release plan 1.9, «Намерение D92
// держит запись, пока операция идёт»; «Риск», conclusion 111, У1). The
// record is named as the step names the resource, keeps its StartedAt, and
// closes when a call of the step ends the operation.
func TestIntent_HeldWhileTheOperationGoesOn(t *testing.T) {
	const goesOn = `{"status":"starting","next_tool":"vm_start","next_args":{"vm_id":"` + resMine + `"}}`
	step := map[string]any{"vm_id": resMine}
	start := func(t *testing.T) (*Registry, string, intent.Intent) {
		t.Helper()
		r := ownerRegistry(t, &ownerFake{}, false, ownProject)
		eng, _ := r.newEngine(nil)
		t.Chdir(eng.StateDir) // evo runs in the directory of its state
		dir := intent.Dir(eng.StateDir)
		end, err := r.beginIntent(context.Background(), "vm_start", map[string]any{"vm_id": resMine, "confirmed": true})
		if err != nil {
			t.Fatal(err)
		}
		was := intent.Pending(dir)
		end(goesOn)
		left := intent.Pending(dir)
		if len(was) != 1 || len(left) != 1 {
			t.Fatalf("records before the answer %+v, after %+v", was, left)
		}
		in := left[0]
		if !in.Held || in.Target != "vm_id="+resMine || in.Name != "" || !in.StartedAt.Equal(was[0].StartedAt) || in.ID != was[0].ID {
			t.Fatalf("the held record: %+v, of %+v", in, was[0])
		}
		return r, dir, in
	}
	for _, c := range []struct {
		name, answer string
		closed       bool
	}{
		{"the step still waits", goesOn, false},
		{"the step asks", `{"status":"confirmation_required"}`, false},
		{"the step was cut", `{"status":"error","reason":"INTERRUPTED"}`, false},
		{"the step did not reach the cloud", `{"status":"error","reason":"API_UNREACHABLE"}`, false},
		{"the step was throttled", `{"status":"error","reason":"API_RATE_LIMITED"}`, false},
		{"the step was not let through", `{"status":"error","reason":"AUTH_EXPIRED"}`, false},
		{"the operation ended", `{"status":"started"}`, true},
		{"the operation was refused with a code", `{"status":"error","reason":"USAGE"}`, true},
		// evo goes on with it no more: the wait is handed to a read.
		{"the step hands the wait to a read", `{"status":"starting","next_tool":"vm_get","next_args":{"vm_id":"` + resMine + `"}}`, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, dir, _ := start(t)
			r.settleHeld(context.Background(), "vm_start", step, c.answer)
			if got := len(intent.Pending(dir)) == 0; got != c.closed {
				t.Errorf("closed %v, want %v: %+v", got, c.closed, intent.Pending(dir))
			}
		})
	}
	// The call names the VM by its name, the record by its id: the answer
	// names the id («Риск», conclusion 137, У1).
	t.Run("a call by the name, whose answer names the id", func(t *testing.T) {
		r, dir, _ := start(t)
		r.settleHeld(context.Background(), "vm_start", map[string]any{"vm_id": resMine}, `{"status":"already_running","vm_id":"`+resMine+`"}`)
		if left := intent.Pending(dir); len(left) != 0 {
			t.Errorf("left %+v", left)
		}
	})
	t.Run("a call by the name of another VM", func(t *testing.T) {
		r, dir, _ := start(t)
		r.settleHeld(context.Background(), "vm_start", map[string]any{"name": "db"}, `{"status":"already_running","vm_id":"`+resForeign+`"}`)
		if len(intent.Pending(dir)) != 1 {
			t.Error("a call on another VM closed the record")
		}
	})
	t.Run("a step on another resource", func(t *testing.T) {
		r, dir, _ := start(t)
		r.settleHeld(context.Background(), "vm_start", map[string]any{"vm_id": resForeign}, `{"status":"started"}`)
		if len(intent.Pending(dir)) != 1 {
			t.Error("a call on another VM closed the record")
		}
	})
	t.Run("a record of another key", func(t *testing.T) {
		r, dir, in := start(t)
		intent.Close(in, history.Outcome{Result: history.Found})
		in.Key = &state.Maker{ServiceAccountID: "sa-other", KeyID: "ot…er"}
		if _, err := intent.Open(dir, in); err != nil {
			t.Fatal(err)
		}
		r.settleHeld(context.Background(), "vm_start", step, `{"status":"started"}`)
		if len(intent.Pending(dir)) != 1 {
			t.Error("a call with this key closed the held record of another key")
		}
	})
	t.Run("the words of the record", func(t *testing.T) {
		r, dir, _ := start(t)
		notes := r.PendingNotes(filepath.Dir(filepath.Dir(dir)))
		if len(notes) != 1 || !strings.Contains(notes[0], "the operation was still going") || strings.Contains(notes[0], "the outcome is unknown") {
			t.Errorf("the note of a held record: %v", notes)
		}
	})
	// A repeat with consent on the operation that goes on is a step of
	// it: it opens no record of its own, so the first record — and the
	// start the limit of the repeats counts from — stays (the interim
	// delta audit of 1.9, FB19I-34; «Риск», conclusion 177, У7).
	consented := func(r *Registry, answer string) {
		tl, _ := r.Lookup("vm_start")
		r.intended(tl, func(context.Context, map[string]any) (string, bool) { return answer, false })(
			context.Background(), map[string]any{"vm_id": resMine, "confirmed": true})
	}
	t.Run("a repeat with consent ends the operation", func(t *testing.T) {
		r, dir, _ := start(t)
		consented(r, `{"status":"started"}`)
		if left := intent.Pending(dir); len(left) != 0 {
			t.Errorf("left %+v", left)
		}
	})
	t.Run("a repeat with consent that goes on keeps the first record", func(t *testing.T) {
		r, dir, first := start(t)
		consented(r, goesOn)
		left := intent.Pending(dir)
		if len(left) != 1 || left[0].ID != first.ID || !left[0].Held || !left[0].StartedAt.Equal(first.StartedAt) {
			t.Errorf("left %+v, want the first record alone, with its start: %+v", left, first)
		}
	})
}

// The whole path of a call (intended): the consented call ends at its
// limit with the operation going on and its record is held; the step of
// the wait — the same tool, without consent — goes on waiting and keeps
// it, then ends the operation and closes it. A read of another tool in
// between closes nothing: only the tool's own step knows its outcome.
func TestIntent_HeldThroughTheCallsOfATool(t *testing.T) {
	r := ownerRegistry(t, &ownerFake{}, false, ownProject)
	eng, _ := r.newEngine(nil)
	t.Chdir(eng.StateDir)
	dir := intent.Dir(eng.StateDir)
	const goesOn = `{"status":"starting","next_tool":"vm_start","next_args":{"vm_id":"` + resMine + `"}}`
	answers := []string{goesOn, goesOn, `{"status":"started"}`}
	tl, _ := r.Lookup("vm_start")
	call := r.intended(tl, func(context.Context, map[string]any) (string, bool) {
		text := answers[0]
		answers = answers[1:]
		return text, false
	})
	held := func() int {
		n := 0
		for _, in := range intent.Pending(dir) {
			if in.Held {
				n++
			}
		}
		return n
	}
	call(context.Background(), map[string]any{"vm_id": resMine, "confirmed": true})
	if held() != 1 {
		t.Fatalf("after the consented call: %+v", intent.Pending(dir))
	}
	started := intent.Pending(dir)[0].StartedAt
	get, _ := r.Lookup("vm_get")
	r.intended(get, func(context.Context, map[string]any) (string, bool) { return `{"status":"ok"}`, false })(
		context.Background(), map[string]any{"vm_id": resMine})
	call(context.Background(), map[string]any{"vm_id": resMine})
	if left := intent.Pending(dir); held() != 1 || !left[0].StartedAt.Equal(started) {
		t.Fatalf("after a step that still waits: %+v", left)
	}
	call(context.Background(), map[string]any{"vm_id": resMine})
	if left := intent.Pending(dir); len(left) != 0 {
		t.Errorf("after the step that ended the operation: %+v", left)
	}
}

// A declared continuation with consent (provision at the limit of an MCP
// call): the record of the call that made the VM is held, the preview of
// the repeat keeps it, and the repeat — a consented call with an intent of
// its own — finishes the VM and leaves no record («Риск», conclusion 137).
func TestIntent_HeldThroughADeclaredContinuation(t *testing.T) {
	cloud, dir, r := provisionWorld(t)
	t.Chdir(dir)
	first := decode(t, mustCall(t, r, "provision", map[string]any{"name": "web", "ports": []any{"80"}, "confirmed": true}))
	next, _ := first["next_args"].(map[string]any)
	left := intent.Pending(intent.Dir(dir))
	if first["next_tool"] != "provision" || len(left) != 1 || !left[0].Held {
		t.Fatalf("after the first call: %v\n%+v", first, left)
	}
	mustCallErr(t, r, "provision", map[string]any{"name": "web", "ports": []any{"80"}})
	if left := intent.Pending(intent.Dir(dir)); len(left) != 1 {
		t.Fatalf("the preview of the repeat changed the records: %+v", left)
	}
	cloud.mu.Lock()
	cloud.slow = false
	for i := range cloud.vms {
		cloud.vms[i].Status = "active"
	}
	cloud.mu.Unlock()
	if m := decode(t, mustCall(t, r, "provision", next)); m["status"] != "ok" {
		t.Fatalf("the repeat: %v", m)
	}
	if left := intent.Pending(intent.Dir(dir)); len(left) != 0 {
		t.Errorf("after the repeat finished the VM: %+v", left)
	}
}

// A held destroy receipt must remain open whenever a continuation reports
// cleanup_pending=true (even when no separate retained user floating IP is
// tracked) and close only after cleanup completes.
func TestIntent_HeldDestroyRemainsOpenWhileCleanupPending(t *testing.T) {
	const goesOn = `{"status":"deleting","vm_id":"` + resMine + `","cleanup_pending":true,"next_tool":"destroy","next_args":{"vm_id":"` + resMine + `","confirmed":true}}`
	step := map[string]any{"vm_id": resMine, "confirmed": true}
	for _, pendingAns := range []struct {
		name, answer string
	}{
		{"already_deleted with cleanup_pending", `{"status":"already_deleted","deleted_vm":"` + resMine + `","vm_id":"` + resMine + `","cleanup_pending":true}`},
		{"ok with cleanup_pending", `{"status":"ok","deleted_vm":"` + resMine + `","vm_id":"` + resMine + `","cleanup_pending":true}`},
	} {
		t.Run(pendingAns.name, func(t *testing.T) {
			r := ownerRegistry(t, &ownerFake{}, false, ownProject)
			eng, _ := r.newEngine(nil)
			t.Chdir(eng.StateDir)
			dir := intent.Dir(eng.StateDir)
			end, err := r.beginIntent(context.Background(), "destroy", step)
			if err != nil {
				t.Fatal(err)
			}
			end(goesOn)
			before := intent.Pending(dir)
			if len(before) != 1 || !before[0].Held {
				t.Fatalf("expected 1 held destroy receipt, got %+v", before)
			}
			heldID := before[0].ID

			r.settleHeld(context.Background(), "destroy", step, pendingAns.answer, false)
			mid := intent.Pending(dir)
			if len(mid) != 1 || mid[0].ID != heldID || !mid[0].Held {
				t.Fatalf("held destroy receipt closed prematurely on cleanup_pending=true: got %+v", mid)
			}

			r.settleHeld(context.Background(), "destroy", step, `{"status":"already_deleted","deleted_vm":"`+resMine+`"}`, false)
			if after := intent.Pending(dir); len(after) != 0 {
				t.Fatalf("held destroy receipt did not close after cleanup completed: got %+v", after)
			}
		})
	}
}

func TestIntent_HeldDestroySettledByDirectoryAnswerAndGuarded(t *testing.T) {
	const (
		vmLower = "00000019-abcd-4111-8111-00000000071a"
		vmUpper = "00000019-ABCD-4111-8111-00000000071A"
	)
	const goesOn = `{"status":"deleting","vm_id":"` + vmLower + `","cleanup_pending":true,"next_tool":"destroy","next_args":{"vm_id":"` + vmLower + `","confirmed":true}}`
	step := map[string]any{"vm_id": vmLower, "confirmed": true}

	t.Run("directory destroy answer with deleted_vm settles Held receipt across UUID case", func(t *testing.T) {
		r := ownerRegistry(t, &ownerFake{}, false, ownProject)
		eng, _ := r.newEngine(nil)
		t.Chdir(eng.StateDir)
		dir := intent.Dir(eng.StateDir)
		end, err := r.beginIntent(withCallProject(context.Background(), ownProject), "destroy", step)
		if err != nil {
			t.Fatal(err)
		}
		end(goesOn)
		before := intent.Pending(dir)
		if len(before) != 1 || !before[0].Held {
			t.Fatalf("expected 1 held receipt, got %+v", before)
		}
		heldID := before[0].ID

		// CLI directory destroy has empty args and reports deleted_vm without vm_id.
		r.settleHeld(context.Background(), "destroy", map[string]any{}, `{"status":"already_deleted","deleted_vm":"`+vmUpper+`","cleanup_pending":false}`, false)
		if after := intent.Pending(dir); len(after) != 0 {
			t.Fatalf("expected held destroy receipt settled by deleted_vm, got %+v", after)
		}
		j, err := history.ReadAll(history.DirOf(dir), nil)
		if err != nil {
			t.Fatal(err)
		}
		foundAlreadyDeleted := false
		for _, l := range j.Lines {
			if l.IntentID == heldID && l.Outcome == history.AlreadyDeleted {
				foundAlreadyDeleted = true
			}
		}
		if !foundAlreadyDeleted {
			t.Fatalf("expected already_deleted journal entry for %s, got %+v", heldID, j.Lines)
		}
	})

	t.Run("unresolved LostFloatingIP or LegacyFloatingIPPending blocks settling Held receipt", func(t *testing.T) {
		for _, mode := range []string{"lost_floating_ip_upper_vmid", "legacy_floating_ip_pending"} {
			t.Run(mode, func(t *testing.T) {
				r := ownerRegistry(t, &ownerFake{}, false, ownProject)
				eng, _ := r.newEngine(nil)
				t.Chdir(eng.StateDir)
				dir := intent.Dir(eng.StateDir)
				end, err := r.beginIntent(withCallProject(context.Background(), ownProject), "destroy", step)
				if err != nil {
					t.Fatal(err)
				}
				end(goesOn)

				sf := &state.File{Version: 1}
				switch mode {
				case "lost_floating_ip_upper_vmid":
					sf.LostFloatingIPs = []state.LostFloatingIP{{
						Name:      "unresolved-lost",
						ProjectID: ownProject,
						VMID:      vmUpper,
					}}
				case "legacy_floating_ip_pending":
					sf.Deployments = []state.DeploymentRecord{{
						ID:                      "dep-legacy",
						VMID:                    vmLower,
						ProjectID:               ownProject,
						Status:                  "destroying",
						LegacyFloatingIPPending: true,
					}}
				}
				if err := state.Write(state.DefaultPath(eng.StateDir), sf); err != nil {
					t.Fatal(err)
				}

				r.settleHeld(context.Background(), "destroy", map[string]any{}, `{"status":"already_deleted","deleted_vm":"`+vmLower+`","cleanup_pending":false}`, false)
				if after := intent.Pending(dir); len(after) != 1 || !after[0].Held {
					t.Fatalf("expected held destroy receipt preserved when %s exists, got %+v", mode, after)
				}
			})
		}
	})
}

func TestResourceIDComparators_UnifiedCanonicalSemantics(t *testing.T) {
	const (
		uuidLower = "00000019-abcd-4111-8111-00000000081a"
		uuidUpper = "00000019-ABCD-4111-8111-00000000081A"
	)

	cases := []struct {
		name string
		a    string
		b    string
		want bool
	}{
		{name: "uuid_lower_vs_upper", a: uuidLower, b: uuidUpper, want: true},
		{name: "non_uuid_same_case", a: "vm-Alpha", b: "vm-Alpha", want: true},
		{name: "non_uuid_different_case", a: "vm-Alpha", b: "vm-alpha", want: false},
		{name: "empty_strings", a: "", b: "", want: false},
		{name: "whitespace_empty_strings", a: "   ", b: "   ", want: false},
		{name: "left_empty_right_non_empty", a: "", b: "vm-Alpha", want: false},
		{name: "left_non_empty_right_empty", a: "vm-Alpha", b: "", want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := sameResourceID(tc.a, tc.b); got != tc.want {
				t.Errorf("sameResourceID(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
			}
			if got := sameCanonicalIntentTarget("vm_id="+tc.a, "vm_id="+tc.b); got != tc.want {
				t.Errorf("sameCanonicalIntentTarget(%q, %q) = %v, want %v", "vm_id="+tc.a, "vm_id="+tc.b, got, tc.want)
			}
			ans := `{"status":"already_deleted","deleted_vm":"` + tc.a + `"}`
			if got := answerNames(ans, "vm_id="+tc.b); got != tc.want {
				t.Errorf("answerNames(%s, %q) = %v, want %v", ans, "vm_id="+tc.b, got, tc.want)
			}
			sf := &state.File{
				LostFloatingIPs: []state.LostFloatingIP{{
					Name:      "evo-fip-mark",
					ProjectID: ownProject,
					VMID:      tc.a,
				}},
			}
			gotOf := len(floatingip.Of(sf, ownProject, "", tc.b)) > 0
			if gotOf != tc.want {
				t.Errorf("len(floatingip.Of(mark=%q, query=%q))>0 = %v, want %v", tc.a, tc.b, gotOf, tc.want)
			}
		})
	}

	if sameCanonicalIntentTarget("", "") {
		t.Errorf("sameCanonicalIntentTarget(\"\", \"\") = true, want false")
	}

	t.Run("stateHasUnresolvedDestroyAddressReceipts_respects_canonical_IDs", func(t *testing.T) {
		sf := &state.File{
			Deployments: []state.DeploymentRecord{{
				ID:                      "dep-1",
				ProjectID:               ownProject,
				VMID:                    "vm-Alpha",
				Status:                  "destroying",
				LegacyFloatingIPPending: true,
			}},
			LostFloatingIPs: []state.LostFloatingIP{{
				Name:      "lost-uuid",
				ProjectID: ownProject,
				VMID:      uuidUpper,
			}},
		}
		if !stateHasUnresolvedDestroyAddressReceipts(sf, ownProject, uuidLower, nil) {
			t.Errorf("expected UUID lower to match upper LostFloatingIP")
		}
		if !stateHasUnresolvedDestroyAddressReceipts(sf, ownProject, "vm-Alpha", nil) {
			t.Errorf("expected exact non-UUID vm-Alpha to match")
		}
		if stateHasUnresolvedDestroyAddressReceipts(sf, ownProject, "vm-alpha", nil) {
			t.Errorf("non-UUID vm-alpha must not match vm-Alpha")
		}
		if stateHasUnresolvedDestroyAddressReceipts(sf, ownProject, "", nil) {
			t.Errorf("empty vmID must return false")
		}
	})

	t.Run("stateHasUnresolvedDestroyAddressReceipts_preserves_legacy_pending_with_floating_ip_id", func(t *testing.T) {
		const fipA = "00000021-abcd-4111-8111-000000000801"
		eng := &engine.Engine{Config: config.Config{ProjectID: ownProject}}
		sf := &state.File{
			Deployments: []state.DeploymentRecord{{
				ID:                      "dep-legacy-and-fip",
				ProjectID:               ownProject,
				VMID:                    uuidLower,
				VMIP:                    "192.0.2.81",
				FloatingIPID:            fipA,
				Status:                  "destroying",
				LegacyFloatingIPPending: true,
			}},
		}
		if !stateHasUnresolvedDestroyAddressReceipts(sf, ownProject, uuidUpper, eng) {
			t.Errorf("expected LegacyFloatingIPPending=true with FloatingIPID=%s to keep address receipts unresolved", fipA)
		}
	})

	t.Run("settleHeld_mixed_known_IDs_and_Unknown_never_clears_unknown_while_B_unresolved", func(t *testing.T) {
		const (
			fipA = "00000021-abcd-4111-8111-000000000811"
			fipB = "00000022-abcd-4111-8111-000000000812"
		)
		root := t.TempDir()
		dir := intent.Dir(root)
		eng := &engine.Engine{Config: config.Config{ProjectID: ownProject}}
		r := New(func(map[string]any) (*engine.Engine, error) { return eng, nil })
		r.SetStateDir(root)

		in, err := intent.Open(dir, intent.Intent{
			Tool:                      "destroy",
			Target:                    "vm_id=" + uuidLower,
			ProjectID:                 ownProject,
			FloatingIPRetained:        true,
			RetainedFloatingIPIDs:     []string{fipB},
			RetainedFloatingIPUnknown: true,
			Sent:                      true,
		})
		if err != nil {
			t.Fatal(err)
		}
		intent.Hold(in, history.Outcome{Result: history.Unknown, Kind: "VM", ResourceID: uuidLower, CleanupPending: true})

		ans := toJSON(map[string]any{
			"status":                       "already_deleted",
			"deleted_vm":                   uuidLower,
			"cleanup_pending":              true,
			releasedFloatingIPIDsField:     []string{fipA},
			unknownRetainedFIPClearedField: true,
		})
		r.settleHeld(context.Background(), "destroy", map[string]any{"vm_id": uuidLower, "confirmed": true}, ans, false)

		left := intent.Pending(dir)
		if len(left) != 1 || left[0].ID != in.ID || !left[0].Held || !left[0].FloatingIPRetained || !left[0].RetainedFloatingIPUnknown || len(left[0].RetainedFloatingIPIDs) != 1 || left[0].RetainedFloatingIPIDs[0] != fipB {
			t.Fatalf("expected mixed Held receipt to stay open with IDs=[%s] and Unknown=true, got %+v", fipB, left)
		}
		j, err := history.ReadAll(history.DirOf(dir), nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, l := range j.Lines {
			if l.IntentID == in.ID && (l.Outcome == history.AlreadyDeleted || l.Outcome == history.Deleted) {
				t.Fatalf("unexpected premature terminal history line %s for mixed Held receipt: %+v", l.Outcome, j.Lines)
			}
		}
	})
}

func TestSettleHeld_FailsClosedWhileStateLockHeld_ThenResolvesOrPreservesOnUnlock(t *testing.T) {
	const (
		vmID = "00000019-abcd-4111-8111-000000000841"
		fipB = "00000022-abcd-4111-8111-000000000842"
	)

	cases := []struct {
		name         string
		projectBound bool
		retainedIDs  []string
		answer       string
		isErr        bool
		wantOutcome  string
		wantClosed   bool
	}{
		{
			name:         "direct_already_deleted",
			projectBound: false,
			answer:       toJSON(map[string]any{"status": "already_deleted", "deleted_vm": vmID, "cleanup_pending": false}),
			isErr:        false,
			wantOutcome:  history.AlreadyDeleted,
			wantClosed:   true,
		},
		{
			name:         "project_bound_NOT_FOUND_absent_confirmed",
			projectBound: true,
			answer:       toJSON(map[string]any{"status": "error", "reason": "NOT_FOUND", "error": "not found", boundAbsentConfirmedField: true}),
			isErr:        true,
			wantOutcome:  history.Deleted,
			wantClosed:   true,
		},
		{
			name:         "project_bound_NOT_FOUND_with_known_retained_B",
			projectBound: true,
			retainedIDs:  []string{fipB},
			answer:       toJSON(map[string]any{"status": "error", "reason": "NOT_FOUND", "error": "not found", boundAbsentConfirmedField: true}),
			isErr:        true,
			wantOutcome:  history.Deleted,
			wantClosed:   false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			dir := intent.Dir(root)
			statePath := state.DefaultPath(root)
			eng := &engine.Engine{Config: config.Config{ProjectID: ownProject, KeyID: "test-key-id"}}
			r := New(func(map[string]any) (*engine.Engine, error) { return eng, nil })
			r.SetStateDir(root)
			callCtx := context.Background()
			if tc.projectBound {
				r.SetProjectBound()
				r.SetProjectPolicy(projectscope.New([]string{ownProject}))
				callCtx = withCallProject(callCtx, ownProject)
			}

			in, err := intent.Open(dir, intent.Intent{
				Tool:                  "destroy",
				Target:                "vm_id=" + vmID,
				ProjectID:             ownProject,
				Key:                   eng.Maker(),
				KeyFingerprint:        makerFingerprint(eng),
				FloatingIPRetained:    len(tc.retainedIDs) > 0,
				RetainedFloatingIPIDs: slices.Clone(tc.retainedIDs),
				Sent:                  true,
			})
			if err != nil {
				t.Fatal(err)
			}
			intent.Hold(in, history.Outcome{Result: history.Unknown, Kind: "VM", ResourceID: vmID, CleanupPending: true})

			// 1. Hold state.lock -> settleHeld must fail closed: preserve Held and keep live unknown.
			unlock, err := state.Lock(statePath)
			if err != nil {
				t.Fatalf("acquire state.lock: %v", err)
			}
			r.settleHeld(callCtx, "destroy", map[string]any{"vm_id": vmID, "confirmed": true}, tc.answer, tc.isErr)

			leftLocked := intent.Pending(dir)
			if len(leftLocked) != 1 || leftLocked[0].ID != in.ID || !leftLocked[0].Held {
				t.Fatalf("while state.lock held, want 1 original Held %s, got %+v", in.ID, leftLocked)
			}
			jLocked, err := history.ReadAll(history.DirOf(dir), nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, l := range jLocked.Lines {
				if l.IntentID == in.ID && (l.Outcome == history.AlreadyDeleted || l.Outcome == history.Deleted) {
					t.Fatalf("while state.lock held, unexpected terminal line %s: %+v", l.Outcome, jLocked.Lines)
				}
			}
			liveLocked := false
			for _, l := range history.LiveByProject(jLocked.Lines) {
				if l.IntentID == in.ID && l.Outcome == history.Unknown {
					liveLocked = true
				}
			}
			if !liveLocked {
				t.Fatalf("while state.lock held, expected live unknown line for %s, got %+v", in.ID, history.LiveByProject(jLocked.Lines))
			}

			// 2. Release state.lock and write an unresolved address receipt -> must still preserve Held and live unknown.
			unlock()
			unresolvedSF := &state.File{
				Deployments: []state.DeploymentRecord{{
					ID:                      "dep-lock-test",
					VMID:                    vmID,
					VMName:                  "lock-vm",
					ProjectID:               ownProject,
					Status:                  "destroying",
					LegacyFloatingIPPending: true,
					CreatedAt:               time.Now(),
				}},
			}
			if err := state.Write(statePath, unresolvedSF); err != nil {
				t.Fatal(err)
			}
			r.settleHeld(callCtx, "destroy", map[string]any{"vm_id": vmID, "confirmed": true}, tc.answer, tc.isErr)
			leftUnresolved := intent.Pending(dir)
			if len(leftUnresolved) != 1 || leftUnresolved[0].ID != in.ID || !leftUnresolved[0].Held {
				t.Fatalf("with unresolved address receipt, want 1 original Held %s, got %+v", in.ID, leftUnresolved)
			}
			jUnresolved, err := history.ReadAll(history.DirOf(dir), nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, l := range jUnresolved.Lines {
				if l.IntentID == in.ID && (l.Outcome == history.AlreadyDeleted || l.Outcome == history.Deleted) {
					t.Fatalf("with unresolved address receipt, unexpected terminal line %s: %+v", l.Outcome, jUnresolved.Lines)
				}
			}

			// 3. Resolve state (clear unresolved address receipts) -> must settle Held and write terminal line.
			if err := state.Write(statePath, &state.File{Version: state.CurrentVersion, Deployments: []state.DeploymentRecord{}}); err != nil {
				t.Fatal(err)
			}
			r.settleHeld(callCtx, "destroy", map[string]any{"vm_id": vmID, "confirmed": true}, tc.answer, tc.isErr)
			leftResolved := intent.Pending(dir)
			if tc.wantClosed {
				if len(leftResolved) != 0 {
					t.Fatalf("with resolved state, want Held closed, got %+v", leftResolved)
				}
			} else {
				if len(leftResolved) != 1 || leftResolved[0].ID != in.ID || !slices.Equal(leftResolved[0].RetainedFloatingIPIDs, tc.retainedIDs) {
					t.Fatalf("with resolved state and retained B, want Held preserved with %v, got %+v", tc.retainedIDs, leftResolved)
				}
			}
			jResolved, err := history.ReadAll(history.DirOf(dir), nil)
			if err != nil {
				t.Fatal(err)
			}
			termCount := 0
			for _, l := range jResolved.Lines {
				if l.IntentID == in.ID && l.Outcome == tc.wantOutcome {
					termCount++
				}
			}
			if termCount != 1 {
				t.Fatalf("with resolved state, want 1 %s line for %s, got %d: %+v", tc.wantOutcome, in.ID, termCount, jResolved.Lines)
			}
			for _, l := range history.LiveByProject(jResolved.Lines) {
				if l.IntentID == in.ID {
					t.Fatalf("with resolved state, %s must not stay live in history: %+v", in.ID, jResolved.Lines)
				}
			}
		})
	}
}

func TestSettleHeld_MixedRetainedFIPMatrix(t *testing.T) {
	const (
		vmID      = "00000019-abcd-4111-8111-000000000851"
		fipALower = "00000021-abcd-4111-8111-000000000851"
		fipAUpper = "00000021-ABCD-4111-8111-000000000851"
		fipB      = "00000022-abcd-4111-8111-000000000852"
	)

	cases := []struct {
		name           string
		initIDs        []string
		initUnknown    bool
		answer         map[string]any
		wantClosed     bool
		wantIDs        []string
		wantUnknown    bool
		wantTermResult string
	}{
		{
			name:        "B_plus_Unknown_release_A_safe_list_keeps_B_and_Unknown",
			initIDs:     []string{fipB},
			initUnknown: true,
			answer: map[string]any{
				"status":                       "already_deleted",
				"deleted_vm":                   vmID,
				"cleanup_pending":              true,
				releasedFloatingIPIDsField:     []string{fipALower},
				unknownRetainedFIPClearedField: true,
			},
			wantClosed:  false,
			wantIDs:     []string{fipB},
			wantUnknown: true,
		},
		{
			name:        "A_plus_Unknown_release_A_safe_list_closes_Held",
			initIDs:     []string{fipAUpper},
			initUnknown: true,
			answer: map[string]any{
				"status":                       "already_deleted",
				"deleted_vm":                   vmID,
				"cleanup_pending":              false,
				releasedFloatingIPIDsField:     []string{fipALower},
				unknownRetainedFIPClearedField: true,
			},
			wantClosed:     true,
			wantTermResult: history.AlreadyDeleted,
		},
		{
			name:        "A_and_B_plus_Unknown_release_A_safe_list_drops_A_keeps_B_and_Unknown",
			initIDs:     []string{fipAUpper, fipB},
			initUnknown: true,
			answer: map[string]any{
				"status":                       "already_deleted",
				"deleted_vm":                   vmID,
				"cleanup_pending":              true,
				releasedFloatingIPIDsField:     []string{fipALower},
				unknownRetainedFIPClearedField: true,
			},
			wantClosed:  false,
			wantIDs:     []string{fipB},
			wantUnknown: true,
		},
		{
			name:        "A_plus_Unknown_release_A_unsafe_list_drops_A_keeps_Unknown",
			initIDs:     []string{fipAUpper},
			initUnknown: true,
			answer: map[string]any{
				"status":                   "already_deleted",
				"deleted_vm":               vmID,
				"cleanup_pending":          true,
				releasedFloatingIPIDsField: []string{fipALower},
			},
			wantClosed:  false,
			wantIDs:     nil,
			wantUnknown: true,
		},
		{
			name:        "B_without_Unknown_release_A_safe_list_keeps_known_B_with_terminal_history",
			initIDs:     []string{fipB},
			initUnknown: false,
			answer: map[string]any{
				"status":                    "already_deleted",
				"deleted_vm":                vmID,
				"cleanup_pending":           true,
				retainedFIPOnlyCleanupField: true,
				releasedFloatingIPIDsField:  []string{fipALower},
			},
			wantClosed:     false,
			wantIDs:        []string{fipB},
			wantUnknown:    false,
			wantTermResult: history.AlreadyDeleted,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			dir := intent.Dir(root)
			eng := &engine.Engine{Config: config.Config{ProjectID: ownProject}}
			r := New(func(map[string]any) (*engine.Engine, error) { return eng, nil })
			r.SetStateDir(root)

			in, err := intent.Open(dir, intent.Intent{
				Tool:                      "destroy",
				Target:                    "vm_id=" + vmID,
				ProjectID:                 ownProject,
				FloatingIPRetained:        true,
				RetainedFloatingIPIDs:     slices.Clone(tc.initIDs),
				RetainedFloatingIPUnknown: tc.initUnknown,
				Sent:                      true,
			})
			if err != nil {
				t.Fatal(err)
			}
			intent.Hold(in, history.Outcome{Result: history.Unknown, Kind: "VM", ResourceID: vmID, CleanupPending: true})

			r.settleHeld(context.Background(), "destroy", map[string]any{"vm_id": vmID, "confirmed": true}, toJSON(tc.answer), false)

			left := intent.Pending(dir)
			if tc.wantClosed {
				if len(left) != 0 {
					t.Fatalf("expected Held closed, got %+v", left)
				}
			} else {
				if len(left) != 1 || left[0].ID != in.ID || !left[0].Held || !left[0].FloatingIPRetained ||
					left[0].RetainedFloatingIPUnknown != tc.wantUnknown || !slices.Equal(left[0].RetainedFloatingIPIDs, tc.wantIDs) {
					t.Fatalf("want 1 Held %s (IDs=%v Unknown=%v), got %+v", in.ID, tc.wantIDs, tc.wantUnknown, left)
				}
			}
			j, err := history.ReadAll(history.DirOf(dir), nil)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantTermResult != "" {
				found := 0
				for _, l := range j.Lines {
					if l.IntentID == in.ID && l.Outcome == tc.wantTermResult {
						found++
					}
				}
				if found != 1 {
					t.Fatalf("want 1 %s line for %s, got %d: %+v", tc.wantTermResult, in.ID, found, j.Lines)
				}
				for _, l := range history.LiveByProject(j.Lines) {
					if l.IntentID == in.ID {
						t.Fatalf("expected %s not live in history, got %+v", in.ID, j.Lines)
					}
				}
			} else {
				for _, l := range j.Lines {
					if l.IntentID == in.ID && (l.Outcome == history.AlreadyDeleted || l.Outcome == history.Deleted) {
						t.Fatalf("unexpected premature terminal line %s for %s: %+v", l.Outcome, in.ID, j.Lines)
					}
				}
			}
		})
	}
}

func TestUUIDCaseCanonicalization_HeldDeleteAndNetworkStop(t *testing.T) {
	const (
		uuidLower = "00000019-abcd-4222-8222-00000000091a"
		uuidUpper = "00000019-ABCD-4222-8222-00000000091A"
	)

	t.Run("settleHeld matches mixed-case UUID AcceptedID on deploy_apply", func(t *testing.T) {
		root := t.TempDir()
		dir := intent.Dir(root)
		eng := &engine.Engine{Config: config.Config{ProjectID: ownProject, KeyID: "k-1", Secret: "s"}}
		r := New(func(map[string]any) (*engine.Engine, error) { return eng, nil })
		r.SetStateDir(root)

		in, err := intent.Open(dir, intent.Intent{
			Tool: "deploy_apply", AcceptedID: uuidUpper, ProjectID: ownProject,
			Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
			StartedAt: time.Now().Add(-time.Minute), Sent: true, Counts: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		intent.Hold(in, history.Outcome{Result: history.Unknown, Kind: "VM", ResourceID: uuidUpper})

		r.settleHeld(context.Background(), "deploy_apply", map[string]any{"confirmed": true},
			`{"status":"deployed","vm_id":"`+uuidLower+`"}`, false)
		if left := intent.Pending(dir); len(left) != 0 {
			t.Fatalf("expected Held deploy_apply receipt with uppercase AcceptedID settled by lowercase vm_id, got %+v", left)
		}
	})

	t.Run("forgetMadeByID matches mixed-case UUID and keeps non-UUID case-sensitive", func(t *testing.T) {
		root := t.TempDir()
		eng := &engine.Engine{Config: config.Config{ProjectID: ownProject, KeyID: "k-1", Secret: "s"}}
		r := New(func(map[string]any) (*engine.Engine, error) { return eng, nil })
		r.SetStateDir(root)

		recUUID := intent.Intent{Tool: "disk_create", Name: "d-uuid", ProjectID: ownProject, Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng)}
		if !r.rememberMade(t.Context(), recUUID, nil, `{"disk_id":"`+uuidUpper+`","next_tool":"disk_list"}`, eng) {
			t.Fatal("rememberMade uuid failed")
		}
		recOpaque := intent.Intent{Tool: "disk_create", Name: "d-opaque", ProjectID: ownProject, Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng)}
		if !r.rememberMade(t.Context(), recOpaque, nil, `{"disk_id":"Disk-Case","next_tool":"disk_list"}`, eng) {
			t.Fatal("rememberMade opaque failed")
		}

		doneDel := intent.Intent{Tool: "disk_delete", ProjectID: ownProject, Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng)}
		forgetDeletedMadeFor(root, doneDel, map[string]any{"disk_id": uuidLower}, `{"status":"deleted"}`, nil, eng)
		forgetDeletedMadeFor(root, doneDel, map[string]any{"disk_id": "disk-case"}, `{"status":"deleted"}`, nil, eng)

		entries, err := os.ReadDir(MadeDir(root))
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 {
			t.Fatalf("expected 1 remaining made receipt (opaque case mismatch kept, mixed-case UUID removed), got %d", len(entries))
		}
	})

	t.Run("acceptedNetworkStop matches mixed-case UUID and rejects non-UUID case mismatch", func(t *testing.T) {
		root := t.TempDir()
		eng := &engine.Engine{Config: config.Config{ProjectID: ownProject, KeyID: "k-1", Secret: "s"}}
		r := New(func(map[string]any) (*engine.Engine, error) { return eng, nil })
		r.SetStateDir(root)
		setVPCRoutes := func(reply string) {
			for i := range r.tools {
				if r.tools[i].Name == "vpc_routes" {
					r.tools[i].Handler = func(context.Context, map[string]any) (string, bool) {
						return reply, false
					}
				}
			}
		}
		setVPCRoutes(`{"routes":[{"id":"` + uuidLower + `","subnet":"10.20.0.0/24","state":"ROUTE_STATUS_ACTIVE"}]}`)

		mc := madeCall{
			Tool:      "vpc_route_create",
			Name:      "10.20.0.0/24",
			Target:    "vpc_id=00000019-0000-4000-8000-000000000001",
			ProjectID: ownProject,
			ID:        uuidUpper,
			StartedAt: time.Now(),
		}
		ans, row, absent := r.acceptedNetworkStop(context.Background(), nil, mc, eng, false, nil)
		if ans != "" || absent || row == nil || !sameResourceID(stringArg(row, "id"), uuidLower) {
			t.Fatalf("acceptedNetworkStop mixed-case UUID: want matched row without stop, got ans=%q absent=%v row=%+v", ans, absent, row)
		}

		// Non-UUID case mismatch must NOT match as the same ID.
		setVPCRoutes(`{"routes":[{"id":"route-Alpha","subnet":"10.20.0.0/24","state":"ROUTE_STATUS_ACTIVE"}]}`)
		mcOpaque := mc
		mcOpaque.ID = "route-alpha"
		ans2, row2, _ := r.acceptedNetworkStop(context.Background(), nil, mcOpaque, eng, false, nil)
		if row2 != nil || ans2 == "" {
			t.Fatalf("acceptedNetworkStop non-UUID case mismatch: must not match row2, got ans=%q row=%+v", ans2, row2)
		}
	})
}
