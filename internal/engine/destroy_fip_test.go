// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"bytes"
	"context"
	"encoding/json"
	stderrors "errors"
	"io"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// destroyFixture returns an engine whose state holds rec and whose VM is
// gone right after DeleteVM.
func destroyFixture(t *testing.T, rec state.DeploymentRecord) (*Engine, *mockCloudAPI, *bytes.Buffer) {
	t.Helper()
	cloud := &mockCloudAPI{getVMFn: func(context.Context, string) (*provision.VM, error) {
		return nil, clerrors.New(clerrors.CodeVMNotFound, "gone", "")
	}}
	if rec.FloatingIPID != "" {
		if rec.VMIP != "" {
			cloud.fipIP = map[string]string{rec.FloatingIPID: rec.VMIP}
		}
		if rec.VMID != "" {
			cloud.fipVM = map[string]string{rec.FloatingIPID: rec.VMID}
		}
	}
	eng, dir := newTestEngine(t, cloud, newMockDeployer())
	var out bytes.Buffer
	eng.Printer = output.NewWithWriter(&out, output.ModePlain, false)
	sf := &state.File{Version: 1}
	sf.UpsertDeployment(rec)
	if err := state.Write(state.DefaultPath(dir), sf); err != nil {
		t.Fatal(err)
	}
	return eng, cloud, &out
}

func runningRecord() state.DeploymentRecord {
	return state.DeploymentRecord{
		ID: "vm-1", VMID: "vm-1", ProjectID: "00000000-0000-0000-0000-000000000001", VMIP: "198.51.100.10", FloatingIPID: "fip-9",
		SSHUser: "user1", Status: "running", CreatedAt: time.Now(), UpdatedAt: time.Now(),
	}
}

// destroy releases the floating IP recorded at deploy, as the MCP tool does;
// otherwise the address stays billed after the VM is gone.
func TestDestroy_ReleasesFloatingIPFromState(t *testing.T) {
	eng, cloud, out := destroyFixture(t, runningRecord())

	var result DestroyResult
	if err := eng.Destroy(context.Background(), DestroyOptions{Force: true, Result: &result}); err != nil {
		t.Fatalf("Destroy: %v", err)
	}
	if result.VMID != "vm-1" || result.CleanupPending {
		t.Fatalf("destroy result: %+v", result)
	}
	if len(cloud.deletedFIPs) != 1 || cloud.deletedFIPs[0] != "fip-9" {
		t.Errorf("released FIPs = %v, want [fip-9]", cloud.deletedFIPs)
	}
	if !strings.Contains(out.String(), `Floating IP 198.51.100.10 ("fip-9") released`) ||
		!strings.HasSuffix(strings.TrimSpace(out.String()), "Deployment destroyed successfully.") {
		t.Errorf("output:\n%s", out.String())
	}
	if a := readActive(t, eng.StateDir); a != nil {
		t.Errorf("deployment left in state: %+v", a)
	}
}

func TestDestroy_ExpectedVMIPConflictSurvivesRetry(t *testing.T) {
	rec := runningRecord()
	rec.ExpectedVMIP = "198.51.100.11"
	eng, cloud, _ := destroyFixture(t, rec)
	cloud.getFloatingIPFn = func(context.Context, string) (*provision.FloatingIP, error) {
		return &provision.FloatingIP{ID: rec.FloatingIPID, IPAddress: rec.VMIP, State: "available"}, nil
	}
	preview, offered, err := eng.DestroyPreview(t.Context())
	if err != nil || !offered {
		t.Fatalf("missing destroy preview: %v", err)
	}
	resources := preview.Details.(map[string]any)["resources"].([]destroyResource)
	if !slices.ContainsFunc(resources, func(r destroyResource) bool {
		return r.ID == rec.FloatingIPID && r.Action == "release_if_confirmed"
	}) {
		t.Errorf("missing conditional address release: %+v", resources)
	}
	for range 2 {
		var result DestroyResult
		if err := eng.Destroy(t.Context(), DestroyOptions{Force: true, Result: &result}); err != nil {
			t.Fatal(err)
		}
		left := readActive(t, eng.StateDir)
		if !result.CleanupPending || len(cloud.deletedFIPs) != 0 || left == nil || left.ExpectedVMIP != rec.ExpectedVMIP {
			t.Fatalf("conflicting address: result=%+v, deletes=%v, receipt=%+v", result, cloud.deletedFIPs, left)
		}
	}
}

// Old state: the recorded address and a verified VM binding recover its ID.
func TestDestroy_OldStateFindsFloatingIPByAddress(t *testing.T) {
	rec := runningRecord()
	rec.FloatingIPID = ""
	eng, cloud, _ := destroyFixture(t, rec)
	cloud.listFloatingIPsFn = func(context.Context, string) ([]*provision.FloatingIP, error) {
		return []*provision.FloatingIP{
			{ID: "fip-other", IPAddress: "198.51.100.99"},
			{ID: "fip-old", IPAddress: "198.51.100.10", VM: json.RawMessage(`{"id":"vm-1"}`)},
		}, nil
	}

	cloud.deleteVMFn = func(context.Context, string) error {
		active := readActive(t, eng.StateDir)
		if active == nil || active.FloatingIPID != "fip-old" {
			t.Fatalf("the verified ID must be saved before VM deletion: %+v", active)
		}
		return nil
	}

	if err := eng.Destroy(context.Background(), DestroyOptions{Force: true}); err != nil {
		t.Fatalf("Destroy: %v", err)
	}
	if len(cloud.deletedFIPs) != 1 || cloud.deletedFIPs[0] != "fip-old" {
		t.Errorf("released FIPs = %v, want [fip-old]", cloud.deletedFIPs)
	}
}

// The VM's old address or generated name may have been reused since this
// receipt was written. Preserve the unresolved target on every retry.
func TestDestroy_LegacyFloatingIPNeedsCurrentBinding(t *testing.T) {
	rec := runningRecord()
	rec.FloatingIPID = ""
	eng, cloud, out := destroyFixture(t, rec)
	eng.Printer = output.NewWithWriters(out, io.Discard, output.ModeJSON, false)
	cloud.listFloatingIPsFn = func(context.Context, string) ([]*provision.FloatingIP, error) {
		return []*provision.FloatingIP{
			{ID: "foreign", IPAddress: rec.VMIP, VM: json.RawMessage(`{"id":"other","name":"vm-1"}`)},
			{ID: "unbound", Name: fipName(rec.VMID)},
		}, nil
	}
	for i := 0; i < 2; i++ {
		out.Reset()
		if err := eng.Destroy(context.Background(), DestroyOptions{Force: true}); err != nil {
			t.Fatal(err)
		}
		var result struct {
			Status  string
			Pending bool `json:"cleanup_pending"`
		}
		if err := json.Unmarshal(out.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		active := readActive(t, eng.StateDir)
		if result.Status != "partial" || !result.Pending || len(cloud.deletedFIPs) != 0 ||
			active == nil || active.VMID != rec.VMID || active.FloatingIPID != "" {
			t.Fatalf("attempt %d: response=%s, releases=%v, receipt=%+v", i+1, out, cloud.deletedFIPs, active)
		}
	}
}

func TestDestroy_NoFloatingIPNothingToRelease(t *testing.T) {
	rec := runningRecord()
	rec.FloatingIPID, rec.VMIP = "", ""
	eng, cloud, _ := destroyFixture(t, rec)

	if err := eng.Destroy(context.Background(), DestroyOptions{Force: true}); err != nil {
		t.Fatalf("Destroy: %v", err)
	}
	if len(cloud.deletedFIPs) != 0 {
		t.Errorf("released FIPs = %v, want none", cloud.deletedFIPs)
	}
}

// A FIP the platform already removed is not an error.
func TestDestroy_FloatingIPAlreadyGone(t *testing.T) {
	eng, cloud, _ := destroyFixture(t, runningRecord())
	cloud.deleteFloatingIPFn = func(context.Context, string, string) error {
		return clerrors.New(clerrors.CodeNotFound, "resource not found", "")
	}
	if err := eng.Destroy(context.Background(), DestroyOptions{Force: true}); err != nil {
		t.Fatalf("Destroy: %v", err)
	}
	if a := readActive(t, eng.StateDir); a != nil {
		t.Errorf("deployment left in state: %+v", a)
	}
}

// A release that keeps failing is an API error (exit 5), not success: the
// record stays, and re-running destroy finishes the job.
func TestDestroy_FloatingIPReleaseFailureKeepsRecordForRetry(t *testing.T) {
	eng, cloud, _ := destroyFixture(t, runningRecord())
	cloud.deleteFloatingIPFn = func(context.Context, string, string) error {
		return clerrors.New(clerrors.CodeAPIError, "API returned status 409: floating ip is in use", "")
	}

	err := eng.Destroy(context.Background(), DestroyOptions{Force: true})
	if got := clerrors.ExitCode(err); got != clerrors.ExitAPI {
		t.Fatalf("exit code = %d (err %v), want %d", got, err, clerrors.ExitAPI)
	}
	var cliErr *clerrors.CLIError
	if !stderrors.As(err, &cliErr) || !strings.Contains(cliErr.Message, "fip-9") || !strings.Contains(cliErr.Hint, "destroy --yes") {
		t.Errorf("error must name the FIP and how to retry: %v", err)
	}
	if len(cloud.deletedFIPs) != fipReleaseAttempts {
		t.Errorf("release attempts = %d, want %d", len(cloud.deletedFIPs), fipReleaseAttempts)
	}
	a := readActive(t, eng.StateDir)
	if a == nil || a.Status != "destroying" || a.FloatingIPID != "fip-9" {
		t.Fatalf("record must stay for a retry: %+v", a)
	}

	// Re-run: the VM is already gone, the release now succeeds.
	cloud.deleteVMFn = func(context.Context, string) error {
		return clerrors.New(clerrors.CodeVMNotFound, "gone", "")
	}
	cloud.deleteFloatingIPFn = nil
	if err := eng.Destroy(context.Background(), DestroyOptions{Force: true}); err != nil {
		t.Fatalf("re-run: %v", err)
	}
	if a := readActive(t, eng.StateDir); a != nil {
		t.Errorf("deployment left in state after re-run: %+v", a)
	}
}

// The deletion wait uses Engine.Timings: a VM that never disappears costs
// DestroyPollTimeout, not minutes of real time. Unconfirmed, the destroy is
// partial: an API_ERROR (exit 5), the FIP not released while the VM may
// still hold it, the record kept as destroying (release audit, A-005).
func TestDestroy_DeletionWaitUsesTimings(t *testing.T) {
	eng, cloud, out := destroyFixture(t, runningRecord())
	cloud.getVMFn = func(_ context.Context, id string) (*provision.VM, error) {
		return &provision.VM{ID: id, Status: "deleting"}, nil
	}
	eng.Timings.DestroyPollTimeout = 20 * time.Millisecond

	// The bound is the production default, not a fixed number of seconds: a
	// loaded CI runner (Windows, -race, packages in parallel) can stretch
	// 20 ms well past any small bound, while a wait that ignored Timings
	// takes the whole default.
	start := time.Now()
	err := eng.Destroy(context.Background(), DestroyOptions{Force: true})
	// wall-clock: guards the production wait for the deletion (destroyPollTimeout): half of it.
	if d := time.Since(start); d >= destroyPollTimeout/2 {
		t.Errorf("destroy took %s: the deletion wait ignored Engine.Timings (default %s)", d, destroyPollTimeout)
	}
	if !stderrors.Is(err, ErrDeletionUnconfirmed) || clerrors.ExitCode(err) != clerrors.ExitAPI ||
		!strings.Contains(hintOf(err), "re-run 'evo destroy'") {
		t.Fatalf("Destroy = %v (hint %q), want the unconfirmed deletion, exit 5", err, hintOf(err))
	}
	if !strings.Contains(out.String(), "Timeout waiting for VM deletion confirmation") {
		t.Errorf("output:\n%s", out.String())
	}
	if len(cloud.deletedFIPs) != 0 {
		t.Errorf("FIP released while the VM may still hold it: %v", cloud.deletedFIPs)
	}
	if a := readActive(t, eng.StateDir); a == nil || a.Status != "destroying" || a.FloatingIPID != "fip-9" {
		t.Errorf("record = %+v, want it kept as destroying with its FIP", a)
	}
}

// A record of another project whose VM the active key does not see: the
// 404 of DELETE /vms/{id} (no project in it) does not prove the VM is
// gone, and "already deleted" would drop the record of a billed VM.
// destroy refuses and keeps the record (ревью Fable, A2). A key that sees
// the record's project still deletes there (TestDestroy_UsesRecordedProject).
func TestDestroy_RecordOfAnotherProject404Refused(t *testing.T) {
	rec := runningRecord()
	rec.ProjectID = "p-other"
	eng, cloud, _ := destroyFixture(t, rec)
	eng.Config.ProjectID = "p-active"
	cloud.deleteVMFn = func(context.Context, string) error {
		return clerrors.New(clerrors.CodeVMNotFound, "resource not found", "")
	}
	err := eng.Destroy(context.Background(), DestroyOptions{Force: true})
	var ce *clerrors.CLIError
	if !stderrors.As(err, &ce) || ce.Code != clerrors.CodeConfigInvalid || !strings.Contains(ce.Message, "p-other") ||
		!strings.Contains(ce.Hint, "evo project use p-other") {
		t.Fatalf("Destroy = %v (hint %q)", err, hintOf(err))
	}
	if a := readActive(t, eng.StateDir); a == nil || a.Status != "running" || a.ProjectID != "p-other" || a.FloatingIPID != "fip-9" {
		t.Errorf("record after refusal = %+v, want unchanged", a)
	}
	if len(cloud.deletedFIPs) != 0 {
		t.Errorf("FIPs released: %v", cloud.deletedFIPs)
	}

	// In the record's project the same 404 means the VM is gone.
	eng.Config.ProjectID = "p-other"
	if err := eng.Destroy(context.Background(), DestroyOptions{Force: true}); err != nil {
		t.Fatalf("Destroy in the record's project: %v", err)
	}
	if a := readActive(t, eng.StateDir); a != nil {
		t.Errorf("deployment left in state: %+v", a)
	}
}

// A missing extra address leaves cleanup unconfirmed even after the VM record
// is retired. A terminal user needs that outcome in the last line.
func TestDestroy_TextReportsPartialCleanup(t *testing.T) {
	rec := runningRecord()
	eng, _, out := destroyFixture(t, rec)
	path := state.DefaultPath(eng.StateDir)
	sf, err := state.Read(path)
	if err != nil {
		t.Fatal(err)
	}
	sf.LostFloatingIPs = []state.LostFloatingIP{{Name: "extra", VMID: rec.VMID, ProjectID: eng.Config.ProjectID}}
	if err := state.Write(path, sf); err != nil {
		t.Fatal(err)
	}
	if err := eng.Destroy(context.Background(), DestroyOptions{Force: true}); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(strings.TrimSpace(out.String()), "Resource cleanup is incomplete.") ||
		strings.Contains(out.String(), "Deployment destroyed successfully.") {
		t.Fatalf("partial destroy output:\n%s", out)
	}
}

func TestDestroy_ExtraAddressRefusalKeepsTargetUntilRetry(t *testing.T) {
	rec := runningRecord()
	eng, cloud, out := destroyFixture(t, rec)
	eng.Printer = output.NewWithWriters(out, io.Discard, output.ModeJSON, false)
	path := state.DefaultPath(eng.StateDir)
	sf, err := state.Read(path)
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{"fip-extra", "fip-second"}
	for _, id := range ids {
		sf.LostFloatingIPs = append(sf.LostFloatingIPs, state.LostFloatingIP{ID: id, Name: "extra-" + id, VMID: rec.VMID, ProjectID: eng.Config.ProjectID})
	}
	if err := state.Write(path, sf); err != nil {
		t.Fatal(err)
	}
	released := map[string]bool{}
	cloud.getFloatingIPFn = func(_ context.Context, id string) (*provision.FloatingIP, error) {
		if slices.Contains(ids, id) && !released[id] {
			return &provision.FloatingIP{ID: id, Name: "extra-" + id, State: "available"}, nil
		}
		return nil, clerrors.New(clerrors.CodeNotFound, "gone", "")
	}
	var deny bool
	attempts := map[string]int{}
	cloud.deleteFloatingIPFn = func(_ context.Context, id, _ string) error {
		if slices.Contains(ids, id) {
			attempts[id]++
			if deny {
				return stderrors.New("release refused")
			}
			released[id] = true
		}
		return nil
	}
	for i, pending := range []bool{true, true, false} {
		deny = pending
		out.Reset()
		var result DestroyResult
		if err := eng.Destroy(context.Background(), DestroyOptions{Force: true, Result: &result}); err != nil {
			t.Fatal(err)
		}
		var answer struct {
			Status      string   `json:"status"`
			Pending     *bool    `json:"cleanup_pending"`
			VMID        string   `json:"vm_id"`
			Unconfirmed []string `json:"lost_floating_ip_ids_unconfirmed"`
			Untrusted   []string `json:"_untrusted"`
		}
		if err := json.Unmarshal(out.Bytes(), &answer); err != nil {
			t.Fatal(err)
		}
		wantStatus := "destroyed"
		var wantIDs []string
		if pending {
			wantStatus = "partial"
			wantIDs = ids
		}
		if answer.Status != wantStatus || answer.Pending == nil || *answer.Pending != pending || answer.VMID != rec.VMID || !slices.Equal(answer.Unconfirmed, wantIDs) {
			t.Fatalf("attempt %d: destroy --json = %v", i, answer)
		}
		if slices.Contains(answer.Untrusted, "lost_floating_ip_ids_unconfirmed") != pending {
			t.Fatalf("attempt %d: unexpected address ID marker in %v", i, answer.Untrusted)
		}
		sf, err = state.Read(path)
		if err != nil || result.VMID != rec.VMID || result.CleanupPending != pending || (sf.ActiveDeployment() != nil) != pending || len(sf.LostFloatingIPs) != len(wantIDs) {
			t.Fatalf("attempt %d: result=%+v state=%+v err=%v", i, result, sf, err)
		}
		for _, id := range ids {
			if attempts[id] != i+1 {
				t.Fatalf("attempt %d: %s releases=%d", i, id, attempts[id])
			}
		}
	}
}

func TestDestroy_ReportsPendingAddressReceiptsWhenStateWriteFails(t *testing.T) {
	for _, outcome := range []string{"read refused", "confirmed gone", "learned ID confirmed gone"} {
		t.Run(outcome, func(t *testing.T) {
			rec := runningRecord()
			eng, cloud, _ := destroyFixture(t, rec)
			path := state.DefaultPath(eng.StateDir)
			sf := readState(t, eng.StateDir)
			const addressID = "fip-extra"
			mark := state.LostFloatingIP{ID: addressID, Name: "extra", VMID: rec.VMID, ProjectID: eng.Config.ProjectID}
			if outcome == "learned ID confirmed gone" {
				mark.ID, mark.Attempt = "", "create-attempt"
				cloud.listFloatingIPsFn = func(context.Context, string) ([]*provision.FloatingIP, error) {
					return []*provision.FloatingIP{{ID: addressID, Name: mark.Name, Description: mark.Attempt, State: "available"}}, nil
				}
			}
			other := mark
			other.ID, other.VMID = "other-id", "other-vm"
			sf.LostFloatingIPs = []state.LostFloatingIP{mark, other}
			if err := state.Write(path, sf); err != nil {
				t.Fatal(err)
			}
			vmDeleted := false
			stateBlocked := false
			cloud.deleteVMFn = func(context.Context, string) error {
				vmDeleted = true
				return nil
			}
			cloud.getFloatingIPFn = func(_ context.Context, id string) (*provision.FloatingIP, error) {
				if id != addressID {
					return nil, clerrors.New(clerrors.CodeNotFound, "gone", "")
				}
				// Block only the final state write, after the VM and primary IP are gone.
				if vmDeleted && !stateBlocked {
					stateBlocked = true
					if err := os.Rename(path, path+".saved"); err != nil {
						t.Fatal(err)
					}
					if err := os.Mkdir(path, 0700); err != nil {
						t.Fatal(err)
					}
				}
				if outcome == "read refused" {
					return nil, clerrors.New(clerrors.CodeAPIError, "address read refused", "")
				}
				return nil, clerrors.New(clerrors.CodeNotFound, "gone", "")
			}
			var result DestroyResult
			err := eng.Destroy(t.Context(), DestroyOptions{Force: true, Result: &result})
			if clerrors.Reason(err) != clerrors.CodeConfigInvalid {
				t.Fatalf("expected the state write error, got %v", err)
			}
			saved, err := state.Read(path + ".saved")
			if err != nil || !slices.Equal(saved.LostFloatingIPs, []state.LostFloatingIP{mark, other}) {
				t.Fatalf("expected the original receipts at the failed save, got %+v, %v", saved, err)
			}
			if result.VMID != rec.VMID || !result.CleanupPending || !slices.Equal(result.UnconfirmedFloatingIPIDs, []string{addressID}) {
				t.Fatalf("missing cleanup evidence after the state write failed: %+v", result)
			}
		})
	}
}

func TestDestroy_JSONIdentifiesEachIncompleteCleanup(t *testing.T) {
	for _, cause := range []string{"rule delete", "rule list", "missing extra IP"} {
		t.Run(cause, func(t *testing.T) {
			rec := rulesRecord()
			eng, cloud, out := destroyFixture(t, rec)
			eng.Printer = output.NewWithWriters(out, io.Discard, output.ModeJSON, false)
			switch cause {
			case "rule delete":
				cloud.deleteRuleFn = func(_ context.Context, _, id string) error {
					if id == "rule-53" {
						return stderrors.New("rule in use")
					}
					return nil
				}
			case "rule list":
				cloud.listSecurityGroupsFn = func(context.Context, string) ([]*provision.SecurityGroup, error) {
					return nil, clerrors.New(clerrors.CodeAPIError, "rule list unavailable", "")
				}
			case "missing extra IP":
				path := state.DefaultPath(eng.StateDir)
				sf := readState(t, eng.StateDir)
				sf.LostFloatingIPs = []state.LostFloatingIP{{Name: "extra", VMID: rec.VMID, ProjectID: eng.Config.ProjectID}}
				if err := state.Write(path, sf); err != nil {
					t.Fatal(err)
				}
			}
			if err := eng.Destroy(context.Background(), DestroyOptions{Force: true}); err != nil {
				t.Fatal(err)
			}
			var got struct {
				Status    string
				Pending   bool                      `json:"cleanup_pending"`
				VMID      string                    `json:"vm_id"`
				Rules     struct{ Failed []string } `json:"security_group_rules"`
				Unchecked string                    `json:"labelled_rules_unchecked"`
				Missing   []string                  `json:"lost_floating_ips_not_found"`
			}
			if err := json.Unmarshal(out.Bytes(), &got); err != nil {
				t.Fatal(err, out)
			}
			if got.Status != "partial" || !got.Pending || got.VMID != rec.VMID {
				t.Fatalf("partial cleanup of %s: %s", rec.VMID, out)
			}
			if (len(got.Rules.Failed) == 1) != (cause == "rule delete") ||
				(got.Unchecked == "API_ERROR") != (cause == "rule list") ||
				(strings.Join(got.Missing, ",") == "extra") != (cause == "missing extra IP") {
				t.Fatalf("unexpected cleanup details: %s", out)
			}
		})
	}
}

// The API accepts release asynchronously. Only the final read of this
// particular address can retire its billing receipt.
func TestDestroy_OwnFloatingIPNeedsFinalRead(t *testing.T) {
	for _, tc := range []struct {
		name    string
		address *provision.FloatingIP
		readErr error
	}{
		{"still visible", &provision.FloatingIP{ID: "fip-9", State: "deleting"}, nil},
		{"read refused", nil, clerrors.New(clerrors.CodeAPIError, "read refused", "")},
		{"unclassified 404", nil, clerrors.Wrap(clerrors.CodeAPIError, "refused", "", &provision.StatusError{Status: 404})},
		{"empty response", nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := runningRecord()
			eng, cloud, out := destroyFixture(t, rec)
			eng.Printer = output.NewWithWriters(out, io.Discard, output.ModeJSON, false)
			readAfterDelete := 0
			gone := false
			cloud.getFloatingIPFn = func(_ context.Context, id string) (*provision.FloatingIP, error) {
				if id != rec.FloatingIPID {
					t.Fatalf("read %q, want the recorded address %q", id, rec.FloatingIPID)
				}
				if len(cloud.deletedFIPs) == 0 && !gone {
					return &provision.FloatingIP{ID: id, IPAddress: rec.VMIP, State: "available"}, nil
				}
				if len(cloud.deletedFIPs) > 0 {
					readAfterDelete++
				}
				if gone {
					return nil, clerrors.New(clerrors.CodeNotFound, "gone", "")
				}
				return tc.address, tc.readErr
			}
			for _, status := range []string{"partial", "destroyed"} {
				gone = status == "destroyed"
				out.Reset()
				previousReads := readAfterDelete
				var result DestroyResult
				err := eng.Destroy(context.Background(), DestroyOptions{Force: true, Result: &result})
				if code := clerrors.ExitCode(err); code != 0 {
					t.Fatalf("%s: exit %d (%v), want 0", status, code, err)
				}
				var response struct {
					Status  string `json:"status"`
					Pending *bool  `json:"cleanup_pending"`
				}
				if err := json.Unmarshal(out.Bytes(), &response); err != nil {
					t.Fatal(err)
				}
				wantPending := !gone
				if response.Status != status || response.Pending == nil || *response.Pending != wantPending ||
					result.CleanupPending != wantPending || readAfterDelete == previousReads {
					t.Fatalf("want %s/%v after GET, got %s, result=%+v, reads=%d", status, wantPending, out, result, readAfterDelete)
				}
				active := readActive(t, eng.StateDir)
				if wantPending && (active == nil || active.Status != "destroying" || active.FloatingIPID != rec.FloatingIPID) {
					t.Fatalf("pending receipt: %+v", active)
				}
				if !wantPending && active != nil {
					t.Fatalf("receipt after confirmed release: %+v", active)
				}
				for _, id := range cloud.deletedFIPs {
					if id != rec.FloatingIPID {
						t.Fatalf("released %q, want %q", id, rec.FloatingIPID)
					}
				}
			}
		})
	}
}

// Legacy state with a recorded FloatingIPID lacking FloatingIPOwned provenance
// must not issue DELETE by default when cloud provenance is unknown or non-evo.
func TestDestroy_LegacyRecordedFIPUnknownProvenance_ZeroDelete(t *testing.T) {
	for _, tc := range []struct {
		name string
		rec  state.DeploymentRecord
		card *provision.FloatingIP
	}{
		{
			name: "deploy_apply_user_named_fip",
			rec: state.DeploymentRecord{
				ID: "vm-1", VMID: "vm-1", VMName: "app", ProjectID: "00000000-0000-0000-0000-000000000001",
				VMIP: "203.0.113.80", FloatingIPID: "fip-user-1", Source: state.SourceDeployApply,
				PlanID: "plan-legacy", Status: "running", CreatedAt: time.Now(), UpdatedAt: time.Now(),
			},
			card: &provision.FloatingIP{ID: "fip-user-1", Name: "corp-static-ip", IPAddress: "203.0.113.80", State: "available"},
		},
		{
			name: "deploy_apply_unnamed_fip",
			rec: state.DeploymentRecord{
				ID: "vm-1", VMID: "vm-1", VMName: "app", ProjectID: "00000000-0000-0000-0000-000000000001",
				VMIP: "203.0.113.81", FloatingIPID: "fip-unknown-1", Source: state.SourceDeployApply,
				PlanID: "plan-legacy", Status: "running", CreatedAt: time.Now(), UpdatedAt: time.Now(),
			},
			card: &provision.FloatingIP{ID: "fip-unknown-1", Name: "", IPAddress: "203.0.113.81", State: "available"},
		},
		{
			name: "deploy_user_named_fip",
			rec: state.DeploymentRecord{
				ID: "vm-1", VMID: "vm-1", VMName: "app", ProjectID: "00000000-0000-0000-0000-000000000001",
				VMIP: "203.0.113.82", FloatingIPID: "fip-user-2",
				Status: "running", CreatedAt: time.Now(), UpdatedAt: time.Now(),
			},
			card: &provision.FloatingIP{ID: "fip-user-2", Name: "external-reserved", IPAddress: "203.0.113.82", State: "available"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng, cloud, _ := destroyFixture(t, tc.rec)
			cloud.getFloatingIPFn = func(_ context.Context, id string) (*provision.FloatingIP, error) {
				if id == tc.card.ID {
					return tc.card, nil
				}
				return nil, clerrors.New(clerrors.CodeNotFound, "gone", "")
			}
			if err := eng.Destroy(context.Background(), DestroyOptions{Force: true}); err != nil {
				t.Fatalf("Destroy: %v", err)
			}
			if len(cloud.deletedFIPs) != 0 {
				t.Fatalf("deletedFIPs = %v, want 0 DELETE for unknown-provenance FIP", cloud.deletedFIPs)
			}
		})
	}
}

// Conflicting receipt must survive VM deletion and FIP detachment across
// repeated destroys with state re-read from disk, keeping DELETE=0 for the
// disputed floating IP.
func TestDestroy_ConflictingReceiptSurvivesDetachmentAcrossRetries(t *testing.T) {
	const project = "00000000-0000-0000-0000-000000000001"
	t.Run("same_project", func(t *testing.T) {
		checkDisputedReceipt(t, project, project)
	})
	t.Run("project_uuid_case", func(t *testing.T) {
		checkDisputedReceipt(t, "00000000-0000-0000-0000-0000000000ab", "00000000-0000-0000-0000-0000000000AB")
	})
}

func checkDisputedReceipt(t *testing.T, projectID, receiptProject string) {
	t.Helper()
	const disputedID = "fip-disputed"
	const receiptID = "fip-other-receipt"
	const fipName = "app-fip"

	rec := state.DeploymentRecord{
		ID: "vm-1", VMID: "vm-1", VMName: "app", ProjectID: projectID,
		VMIP: "203.0.113.77", FloatingIPID: disputedID, FloatingIPOwned: true,
		Status: "running", CreatedAt: time.Now(), UpdatedAt: time.Now(),
	}
	eng, cloud, _ := destroyFixture(t, rec)
	eng.Config.ProjectID = projectID

	// Add conflicting lost-FIP receipt to state on disk.
	sf, err := state.Read(state.DefaultPath(eng.StateDir))
	if err != nil {
		t.Fatal(err)
	}
	sf.LostFloatingIPs = append(sf.LostFloatingIPs, state.LostFloatingIP{
		Name:        fipName,
		ID:          receiptID,
		ProjectID:   receiptProject,
		VMName:      "app",
		VMID:        "vm-1",
		RequestedAt: time.Now(),
	})
	if err := state.Write(state.DefaultPath(eng.StateDir), sf); err != nil {
		t.Fatal(err)
	}

	vmDeleted := false
	cloud.deleteVMFn = func(context.Context, string) error {
		if vmDeleted {
			return clerrors.New(clerrors.CodeVMNotFound, "gone", "")
		}
		vmDeleted = true
		return nil
	}
	cloud.listFloatingIPsFn = func(context.Context, string) ([]*provision.FloatingIP, error) {
		f := &provision.FloatingIP{ID: disputedID, Name: fipName, IPAddress: "203.0.113.77", State: "in_use", VM: json.RawMessage(`{"id":"vm-1"}`)}
		if vmDeleted {
			// After VM deletion, the floating IP is detached and available.
			f.State = "available"
			f.VM = nil
		}
		return []*provision.FloatingIP{f}, nil
	}
	cloud.getFloatingIPFn = func(_ context.Context, id string) (*provision.FloatingIP, error) {
		if id == disputedID {
			f := &provision.FloatingIP{ID: disputedID, Name: fipName, IPAddress: "203.0.113.77", State: "available"}
			if !vmDeleted {
				f.State = "in_use"
				f.VM = json.RawMessage(`{"id":"vm-1"}`)
			}
			return f, nil
		}
		return nil, clerrors.New(clerrors.CodeNotFound, "gone", "")
	}

	// First destroy: deletes VM, detaches FIP, must keep disputed FIP and receipt.
	if err := eng.Destroy(context.Background(), DestroyOptions{Force: true}); err != nil {
		t.Fatalf("first Destroy: %v", err)
	}
	if len(cloud.deletedFIPs) != 0 {
		t.Fatalf("after first destroy: deletedFIPs = %v, want 0", cloud.deletedFIPs)
	}
	sf1, err := state.Read(state.DefaultPath(eng.StateDir))
	if err != nil {
		t.Fatal(err)
	}
	if len(sf1.LostFloatingIPs) != 1 || sf1.LostFloatingIPs[0].ID != receiptID {
		t.Fatalf("after first destroy: receipts = %+v, want conflicting receipt %q preserved", sf1.LostFloatingIPs, receiptID)
	}

	// Second destroy after re-reading state from disk: still 0 DELETE, receipt preserved.
	if err := eng.Destroy(context.Background(), DestroyOptions{Force: true}); err != nil {
		t.Fatalf("second Destroy: %v", err)
	}
	if len(cloud.deletedFIPs) != 0 {
		t.Fatalf("after second destroy: deletedFIPs = %v, want 0", cloud.deletedFIPs)
	}
	sf2, err := state.Read(state.DefaultPath(eng.StateDir))
	if err != nil {
		t.Fatal(err)
	}
	if len(sf2.LostFloatingIPs) != 1 || sf2.LostFloatingIPs[0].ID != receiptID {
		t.Fatalf("after second destroy: receipts = %+v, want conflicting receipt %q preserved", sf2.LostFloatingIPs, receiptID)
	}
}

// A deployment record with FloatingIPConflict=true must never trigger automatic
// DELETE on destroy even when FloatingIPOwned=true and status=running.
func TestDestroy_ConflictingFIP_ZeroDeleteAndPartial(t *testing.T) {
	rec := runningRecord()
	rec.FloatingIPOwned = true
	rec.FloatingIPConflict = true
	eng, cloud, out := destroyFixture(t, rec)
	eng.Printer = output.NewWithWriters(out, io.Discard, output.ModeJSON, false)
	cloud.getFloatingIPFn = func(_ context.Context, id string) (*provision.FloatingIP, error) {
		return &provision.FloatingIP{
			ID:        id,
			Name:      "web-fip",
			IPAddress: rec.VMIP,
			State:     "in_use",
			VM:        json.RawMessage(`{"id":"vm-other"}`),
		}, nil
	}

	var result DestroyResult
	if err := eng.Destroy(context.Background(), DestroyOptions{Force: true, Result: &result}); err != nil {
		t.Fatalf("Destroy returned unexpected error: %v", err)
	}
	if len(cloud.deletedFIPs) != 0 {
		t.Fatalf("deletedFIPs = %v, want 0 for conflicting FIP", cloud.deletedFIPs)
	}
	if result.Status != "partial" || !result.CleanupPending {
		t.Fatalf("result = %+v, want status=partial cleanup_pending=true", result)
	}
	active := readActive(t, eng.StateDir)
	if active == nil || active.FloatingIPID != rec.FloatingIPID || !active.FloatingIPConflict || active.Status != "destroying" {
		t.Fatalf("state receipt = %+v, want preserved FloatingIPID=%q FloatingIPConflict=true status=destroying", active, rec.FloatingIPID)
	}
	var payload map[string]any
	if err := json.Unmarshal(out.Bytes(), &payload); err != nil {
		t.Fatalf("decode JSON output: %v\n%s", err, out.String())
	}
	warn, _ := payload["floating_ip_warning"].(string)
	if !strings.Contains(warn, "Conflicting evidence") || !strings.Contains(warn, "Automatic release is blocked") || strings.Contains(warn, "bound to another VM") {
		t.Fatalf("floating_ip_warning = %q, want neutral conflict explanation without claiming another VM binding", warn)
	}
}

// Even without FloatingIPConflict recorded yet, destroy must verify the live
// card before the first DELETE on a running record and refuse DELETE when the
// address is attached to a different VM or belongs to a NAT gateway.
func TestDestroy_RunningRecordFIPReassignedOrNAT_ZeroDelete(t *testing.T) {
	for _, tc := range []struct {
		name string
		card *provision.FloatingIP
	}{
		{
			name: "other_vm",
			card: &provision.FloatingIP{
				ID:        "fip-9",
				Name:      "web-fip",
				IPAddress: "198.51.100.10",
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"vm-other"}`),
			},
		},
		{
			name: "nat_gateway",
			card: &provision.FloatingIP{
				ID:         "fip-9",
				Name:       "web-fip",
				IPAddress:  "198.51.100.10",
				State:      "in_use",
				NATGateway: json.RawMessage(`{"id":"nat-1"}`),
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := runningRecord()
			rec.FloatingIPOwned = true
			eng, cloud, out := destroyFixture(t, rec)
			eng.Printer = output.NewWithWriters(out, io.Discard, output.ModeJSON, false)
			cloud.getFloatingIPFn = func(_ context.Context, id string) (*provision.FloatingIP, error) {
				return tc.card, nil
			}
			var result DestroyResult
			if err := eng.Destroy(context.Background(), DestroyOptions{Force: true, Result: &result}); err != nil {
				t.Fatalf("Destroy returned unexpected error: %v", err)
			}
			if len(cloud.deletedFIPs) != 0 {
				t.Fatalf("deletedFIPs = %v, want 0 (%s)", cloud.deletedFIPs, tc.name)
			}
			if result.Status != "partial" || !result.CleanupPending {
				t.Fatalf("result = %+v, want status=partial cleanup_pending=true", result)
			}
			active := readActive(t, eng.StateDir)
			if active == nil || active.FloatingIPID != rec.FloatingIPID {
				t.Fatalf("state receipt lost: %+v", active)
			}
		})
	}
}

// releaseFloatingIP must refuse DELETE on any unverified GET result
// (GET error, nil card, mismatched ID, deleting state, another VM, or NAT
// gateway) for both running and destroying records on both first and retry
// attempts, while allowing ServiceNotFound retirement and verified free/own
// address deletion.
func TestDestroy_ReleaseFloatingIP_RequiresVerifiedCardAllStatusesAndAttempts(t *testing.T) {
	unverifiedCases := []struct {
		name string
		card *provision.FloatingIP
		err  error
	}{
		{
			name: "get_error",
			err:  clerrors.New(clerrors.CodeAPIError, "backend read error", ""),
		},
		{
			name: "nil_card",
		},
		{
			name: "mismatched_id",
			card: &provision.FloatingIP{ID: "fip-other", IPAddress: "198.51.100.10", State: "available"},
		},
		{
			name: "deleting_state",
			card: &provision.FloatingIP{ID: "fip-9", IPAddress: "198.51.100.10", State: "deleting"},
		},
		{
			name: "other_vm",
			card: &provision.FloatingIP{
				ID:        "fip-9",
				IPAddress: "198.51.100.10",
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"vm-other"}`),
			},
		},
		{
			name: "nat_gateway",
			card: &provision.FloatingIP{
				ID:         "fip-9",
				IPAddress:  "198.51.100.10",
				State:      "in_use",
				NATGateway: json.RawMessage(`{"id":"nat-1"}`),
			},
		},
	}

	for _, status := range []string{"running", "destroying"} {
		t.Run("status_"+status, func(t *testing.T) {
			for _, tc := range unverifiedCases {
				t.Run("first_attempt_"+tc.name, func(t *testing.T) {
					rec := runningRecord()
					rec.Status = status
					rec.FloatingIPOwned = true
					eng, cloud, out := destroyFixture(t, rec)
					eng.Printer = output.NewWithWriters(out, io.Discard, output.ModeJSON, false)
					cloud.getFloatingIPFn = func(_ context.Context, id string) (*provision.FloatingIP, error) {
						return tc.card, tc.err
					}
					var result DestroyResult
					if err := eng.Destroy(context.Background(), DestroyOptions{Force: true, Result: &result}); err != nil {
						t.Fatalf("Destroy error: %v", err)
					}
					if len(cloud.deletedFIPs) != 0 {
						t.Fatalf("deletedFIPs = %v, want 0 (%s/%s)", cloud.deletedFIPs, status, tc.name)
					}
					if result.Status != "partial" || !result.CleanupPending {
						t.Fatalf("result = %+v, want status=partial cleanup_pending=true", result)
					}
					active := readActive(t, eng.StateDir)
					if active == nil || active.FloatingIPID != rec.FloatingIPID || active.Status != "destroying" {
						t.Fatalf("state receipt = %+v, want preserved FloatingIPID=%q status=destroying", active, rec.FloatingIPID)
					}
				})

				t.Run("retry_attempt_"+tc.name, func(t *testing.T) {
					rec := runningRecord()
					rec.Status = status
					rec.FloatingIPOwned = true
					eng, cloud, out := destroyFixture(t, rec)
					eng.Printer = output.NewWithWriters(out, io.Discard, output.ModeJSON, false)
					getCalls := 0
					cloud.getFloatingIPFn = func(_ context.Context, id string) (*provision.FloatingIP, error) {
						getCalls++
						if getCalls == 1 {
							return &provision.FloatingIP{
								ID:        rec.FloatingIPID,
								IPAddress: rec.VMIP,
								State:     "in_use",
								VM:        json.RawMessage(`{"id":"` + rec.VMID + `"}`),
							}, nil
						}
						return tc.card, tc.err
					}
					cloud.deleteFloatingIPFn = func(_ context.Context, id, _ string) error {
						return clerrors.New(clerrors.CodeAPIError, "still attached", "")
					}
					var result DestroyResult
					if err := eng.Destroy(context.Background(), DestroyOptions{Force: true, Result: &result}); err != nil {
						t.Fatalf("Destroy error: %v", err)
					}
					if len(cloud.deletedFIPs) != 1 {
						t.Fatalf("deletedFIPs = %v, want exactly 1 (only attempt 0 before retry GET failed)", cloud.deletedFIPs)
					}
					if getCalls < 2 {
						t.Fatalf("getCalls = %d, want >= 2 (attempt 0 + retry attempt 1)", getCalls)
					}
					if result.Status != "partial" || !result.CleanupPending {
						t.Fatalf("result = %+v, want status=partial cleanup_pending=true", result)
					}
					active := readActive(t, eng.StateDir)
					if active == nil || active.FloatingIPID != rec.FloatingIPID || active.Status != "destroying" {
						t.Fatalf("state receipt = %+v, want preserved FloatingIPID=%q status=destroying", active, rec.FloatingIPID)
					}
				})
			}

			t.Run("service_not_found_retires_without_delete", func(t *testing.T) {
				rec := runningRecord()
				rec.Status = status
				rec.FloatingIPOwned = true
				eng, cloud, out := destroyFixture(t, rec)
				eng.Printer = output.NewWithWriters(out, io.Discard, output.ModeJSON, false)
				cloud.getFloatingIPFn = func(_ context.Context, id string) (*provision.FloatingIP, error) {
					return nil, clerrors.New(clerrors.CodeNotFound, "already gone", "")
				}
				var result DestroyResult
				if err := eng.Destroy(context.Background(), DestroyOptions{Force: true, Result: &result}); err != nil {
					t.Fatalf("Destroy error: %v", err)
				}
				if len(cloud.deletedFIPs) != 0 {
					t.Fatalf("deletedFIPs = %v, want 0 when already ServiceNotFound", cloud.deletedFIPs)
				}
				if result.Status != "destroyed" || result.CleanupPending {
					t.Fatalf("result = %+v, want destroyed/false", result)
				}
				if active := readActive(t, eng.StateDir); active != nil {
					t.Fatalf("expected receipt retired, got %+v", active)
				}
			})

			for _, verified := range []struct {
				name string
				card *provision.FloatingIP
			}{
				{
					name: "verified_free",
					card: &provision.FloatingIP{ID: "fip-9", IPAddress: "198.51.100.10", State: "available"},
				},
				{
					name: "verified_own_vm",
					card: &provision.FloatingIP{
						ID:        "fip-9",
						IPAddress: "198.51.100.10",
						State:     "in_use",
						VM:        json.RawMessage(`{"id":"vm-1"}`),
					},
				},
			} {
				t.Run(verified.name+"_allows_delete", func(t *testing.T) {
					rec := runningRecord()
					rec.Status = status
					rec.FloatingIPOwned = true
					eng, cloud, out := destroyFixture(t, rec)
					eng.Printer = output.NewWithWriters(out, io.Discard, output.ModeJSON, false)
					cloud.getFloatingIPFn = func(_ context.Context, id string) (*provision.FloatingIP, error) {
						if len(cloud.deletedFIPs) > 0 {
							return nil, clerrors.New(clerrors.CodeNotFound, "gone", "")
						}
						return verified.card, nil
					}
					var result DestroyResult
					if err := eng.Destroy(context.Background(), DestroyOptions{Force: true, Result: &result}); err != nil {
						t.Fatalf("Destroy error: %v", err)
					}
					if len(cloud.deletedFIPs) != 1 || cloud.deletedFIPs[0] != rec.FloatingIPID {
						t.Fatalf("deletedFIPs = %v, want [%s]", cloud.deletedFIPs, rec.FloatingIPID)
					}
					if result.Status != "destroyed" || result.CleanupPending {
						t.Fatalf("result = %+v, want destroyed/false", result)
					}
					if active := readActive(t, eng.StateDir); active != nil {
						t.Fatalf("expected receipt retired, got %+v", active)
					}
				})
			}
		})
	}
}

func TestDestroy_ReleaseFloatingIP_RefusedTokenRetryPreservesGuard(t *testing.T) {
	t.Run("one_refused_token_retries_and_releases", func(t *testing.T) {
		rec := runningRecord()
		rec.FloatingIPOwned = true
		eng, cloud, out := destroyFixture(t, rec)
		eng.Printer = output.NewWithWriters(out, io.Discard, output.ModeJSON, false)
		var getCalls int
		cloud.getFloatingIPFn = func(_ context.Context, id string) (*provision.FloatingIP, error) {
			getCalls++
			if getCalls == 1 {
				return nil, clerrors.New(clerrors.CodeAuthExpired, "token expired", "")
			}
			if len(cloud.deletedFIPs) > 0 {
				return nil, clerrors.New(clerrors.CodeNotFound, "gone", "")
			}
			return &provision.FloatingIP{ID: id, IPAddress: rec.VMIP, State: "available"}, nil
		}
		var result DestroyResult
		if err := eng.Destroy(context.Background(), DestroyOptions{Force: true, Result: &result}); err != nil {
			t.Fatalf("Destroy error: %v", err)
		}
		if len(cloud.deletedFIPs) != 1 || cloud.deletedFIPs[0] != rec.FloatingIPID {
			t.Fatalf("deletedFIPs = %v, want [%s]", cloud.deletedFIPs, rec.FloatingIPID)
		}
		if result.Status != "destroyed" || result.CleanupPending {
			t.Fatalf("result = %+v, want destroyed/false", result)
		}
		if active := readActive(t, eng.StateDir); active != nil {
			t.Fatalf("expected receipt retired, got %+v", active)
		}
	})

	t.Run("persistent_refused_token_blocks_delete", func(t *testing.T) {
		rec := runningRecord()
		rec.FloatingIPOwned = true
		eng, cloud, out := destroyFixture(t, rec)
		eng.Printer = output.NewWithWriters(out, io.Discard, output.ModeJSON, false)
		var getCalls int
		cloud.getFloatingIPFn = func(_ context.Context, _ string) (*provision.FloatingIP, error) {
			getCalls++
			return nil, clerrors.New(clerrors.CodeAuthExpired, "token expired", "")
		}
		var result DestroyResult
		if err := eng.Destroy(context.Background(), DestroyOptions{Force: true, Result: &result}); err != nil {
			t.Fatalf("Destroy error: %v", err)
		}
		if getCalls != 2 {
			t.Fatalf("getCalls = %d, want 2 (initial + 1 token refresh retry)", getCalls)
		}
		if len(cloud.deletedFIPs) != 0 {
			t.Fatalf("deletedFIPs = %v, want 0 when GET keeps failing", cloud.deletedFIPs)
		}
		if result.Status != "partial" || !result.CleanupPending {
			t.Fatalf("result = %+v, want partial/true", result)
		}
		if active := readActive(t, eng.StateDir); active == nil || active.FloatingIPID != rec.FloatingIPID {
			t.Fatalf("state receipt lost: %+v", active)
		}
	})

	t.Run("one_refused_token_then_other_vm_blocks_delete", func(t *testing.T) {
		rec := runningRecord()
		rec.FloatingIPOwned = true
		eng, cloud, out := destroyFixture(t, rec)
		eng.Printer = output.NewWithWriters(out, io.Discard, output.ModeJSON, false)
		var getCalls int
		cloud.getFloatingIPFn = func(_ context.Context, id string) (*provision.FloatingIP, error) {
			getCalls++
			if getCalls == 1 {
				return nil, clerrors.New(clerrors.CodeAuthExpired, "token expired", "")
			}
			return &provision.FloatingIP{
				ID:        id,
				IPAddress: rec.VMIP,
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"vm-other"}`),
			}, nil
		}
		var result DestroyResult
		if err := eng.Destroy(context.Background(), DestroyOptions{Force: true, Result: &result}); err != nil {
			t.Fatalf("Destroy error: %v", err)
		}
		if len(cloud.deletedFIPs) != 0 {
			t.Fatalf("deletedFIPs = %v, want 0 for FIP bound to another VM", cloud.deletedFIPs)
		}
		if result.Status != "partial" || !result.CleanupPending {
			t.Fatalf("result = %+v, want partial/true", result)
		}
		if active := readActive(t, eng.StateDir); active == nil || active.FloatingIPID != rec.FloatingIPID {
			t.Fatalf("state receipt lost: %+v", active)
		}
	})
}
