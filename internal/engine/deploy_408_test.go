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
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/confirm"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

func TestDeploy_CreateVM408_VMFound_RecordedAndKeepsFIP(t *testing.T) {
	createCalls := 0
	cloud := &mockCloudAPI{
		createVMFn: func(context.Context, provision.CreateVMRequest) (*provision.VM, error) {
			createCalls++
			return nil, clerrors.Wrap(clerrors.CodeAPIError, "request timed out", "", &provision.StatusError{Status: http.StatusRequestTimeout})
		},
	}
	cloud.listVMsInProjectFn = func(context.Context, string) ([]*provision.VM, error) {
		return []*provision.VM{{
			ID:                  "vm-408-found",
			Name:                cloud.createReq.Name,
			CreatedAt:           time.Now(),
			CreationDescription: cloud.createReq.Description,
		}}, nil
	}
	eng, dir := newTestEngine(t, cloud, newMockDeployer())

	err := eng.Deploy(context.Background(), newDeployOpts(t, dir))
	if err == nil || !strings.Contains(err.Error(), "vm-408-found") {
		t.Fatalf("deploy error = %v, want error naming vm-408-found", err)
	}
	if createCalls != 1 {
		t.Fatalf("CreateVM calls = %d, want 1", createCalls)
	}
	if len(cloud.deletedFIPs) != 0 {
		t.Errorf("released FIPs = %v, want none: FIP belongs to the created VM", cloud.deletedFIPs)
	}
	a := readActive(t, dir)
	if a == nil || a.VMID != "vm-408-found" || a.FloatingIPID != "fip-1" || a.Status != "creating" {
		t.Fatalf("state active = %+v, want vm-408-found creating with fip-1", a)
	}
}

func TestDeploy_CreateVM408_NotYetVisible_SavesReceiptAndReconcilesOnRetry(t *testing.T) {
	createCalls := 0
	fipCalls := 0
	vmVisible := false
	cloud := &mockCloudAPI{
		createFloatingIPFn: func(context.Context, provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
			fipCalls++
			return &provision.FloatingIP{ID: "fip-408", IPAddress: "203.0.113.48", State: "available"}, nil
		},
		createVMFn: func(context.Context, provision.CreateVMRequest) (*provision.VM, error) {
			createCalls++
			return nil, clerrors.Wrap(clerrors.CodeAPIError, "request timed out", "", &provision.StatusError{Status: http.StatusRequestTimeout})
		},
	}
	cloud.listVMsInProjectFn = func(context.Context, string) ([]*provision.VM, error) {
		if !vmVisible {
			return nil, nil
		}
		return []*provision.VM{{
			ID:                  "vm-408-late",
			Name:                cloud.createReq.Name,
			CreatedAt:           time.Now(),
			CreationDescription: cloud.createReq.Description,
		}}, nil
	}
	eng, dir := newTestEngine(t, cloud, newMockDeployer())

	// 1. First deploy hits HTTP 408 and VM is not yet listed: FIP is NOT
	// released and an attempt receipt is saved in state.
	err := eng.Deploy(context.Background(), newDeployOpts(t, dir))
	if err == nil {
		t.Fatal("expected error after HTTP 408 on CreateVM")
	}
	if createCalls != 1 || fipCalls != 1 {
		t.Fatalf("calls = (create:%d, fip:%d), want (1, 1)", createCalls, fipCalls)
	}
	if len(cloud.deletedFIPs) != 0 {
		t.Fatalf("released FIPs = %v, want none while 408 outcome is unknown", cloud.deletedFIPs)
	}
	sf, rerr := state.Read(state.DefaultPath(dir))
	if rerr != nil {
		t.Fatal(rerr)
	}
	if len(sf.PendingEngineDeployAttempts(eng.Config.ProjectID, cloud.createReq.Name)) != 1 {
		t.Fatalf("pending engine deploy attempts = %d, want 1", len(sf.PendingEngineDeployAttempts(eng.Config.ProjectID, cloud.createReq.Name)))
	}

	// 2. Retry while VM is still not listed: must NOT create a duplicate VM or FIP.
	if err := eng.Deploy(context.Background(), newDeployOpts(t, dir)); err == nil {
		t.Fatal("expected retry error while 408 attempt is still unresolved")
	}
	if createCalls != 1 || fipCalls != 1 {
		t.Fatalf("retry created duplicates: calls = (create:%d, fip:%d), want (1, 1)", createCalls, fipCalls)
	}

	// 3. Once the VM becomes visible with the matching attempt marker, retry
	// reconciles and records it without a second CreateVM or CreateFloatingIP.
	vmVisible = true
	cloud.getVMFn = func(_ context.Context, id string) (*provision.VM, error) {
		return &provision.VM{
			ID:        id,
			Name:      cloud.createReq.Name,
			Status:    "active",
			PublicIP:  "203.0.113.48",
			CreatedAt: time.Now(),
		}, nil
	}
	cloud.getFloatingIPFn = func(_ context.Context, id string) (*provision.FloatingIP, error) {
		return &provision.FloatingIP{
			ID:        id,
			IPAddress: "203.0.113.48",
			State:     "in_use",
			VM:        json.RawMessage(`{"id":"vm-408-late"}`),
		}, nil
	}
	if err := eng.Deploy(context.Background(), newDeployOpts(t, dir)); err != nil {
		t.Fatalf("reconcile retry err = %v, want nil (adopted vm-408-late)", err)
	}
	if createCalls != 1 || fipCalls != 1 {
		t.Fatalf("reconcile created duplicates: calls = (create:%d, fip:%d), want (1, 1)", createCalls, fipCalls)
	}
	a := readActive(t, dir)
	if a == nil || a.VMID != "vm-408-late" || a.FloatingIPID != "fip-408" {
		t.Fatalf("reconciled active state = %+v, want vm-408-late with fip-408", a)
	}
}

func TestDestroy_PendingRulesOnlyRefusesActiveDeploymentUnderLock(t *testing.T) {
	var deletedVMs []string
	cloud := &mockCloudAPI{
		deleteVMFn: func(_ context.Context, id string) error {
			deletedVMs = append(deletedVMs, id)
			return nil
		},
	}
	eng, dir := newTestEngine(t, cloud, newMockDeployer())
	sf := &state.File{
		Deployments: []state.DeploymentRecord{{
			ID:        "vm-active-1",
			VMID:      "vm-active-1",
			VMName:    "evo-app",
			ProjectID: eng.Config.ProjectID,
			Status:    "running",
			CreatedAt: time.Now(),
			UpdatedAt: time.Now(),
		}},
	}
	if err := state.Write(state.DefaultPath(dir), sf); err != nil {
		t.Fatal(err)
	}

	err := eng.Destroy(context.Background(), DestroyOptions{Force: true, PendingRulesOnly: true})
	var activeErr *UntargetedDestroyActiveError
	if !stderrors.As(err, &activeErr) {
		t.Fatalf("Destroy(PendingRulesOnly) err = %v, want *UntargetedDestroyActiveError", err)
	}
	if activeErr.VMID != "vm-active-1" {
		t.Errorf("UntargetedDestroyActiveError.VMID = %q, want vm-active-1", activeErr.VMID)
	}
	if clerrors.Reason(err) != clerrors.CodeUsage {
		t.Errorf("Reason(err) = %q, want USAGE", clerrors.Reason(err))
	}
	if len(deletedVMs) != 0 {
		t.Fatalf("DeleteVM called %v, want none", deletedVMs)
	}
}

// HIGH: After HTTP 408 leaves an unresolved attempt and the VM later becomes
// visible, both --dry-run and a refused consent gate must be strictly
// read-only: state.json byte-for-byte unchanged, receipt kept, 0 SSH, 0 upload,
// and 0 mutating cloud calls.
func TestDeploy_CreateVM408_LateVisible_DryRunAndConsentRefusalArePureReadOnly(t *testing.T) {
	for _, mode := range []string{"dry_run", "consent_refused"} {
		t.Run(mode, func(t *testing.T) {
			createCalls, fipCreateCalls, ruleAddCalls := 0, 0, 0
			vmVisible := false
			cloud := &mockCloudAPI{
				createFloatingIPFn: func(context.Context, provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
					fipCreateCalls++
					return &provision.FloatingIP{ID: "fip-408-ro", IPAddress: "203.0.113.55", State: "available"}, nil
				},
				createVMFn: func(context.Context, provision.CreateVMRequest) (*provision.VM, error) {
					createCalls++
					return nil, clerrors.Wrap(clerrors.CodeAPIError, "request timed out", "", &provision.StatusError{Status: http.StatusRequestTimeout})
				},
				addRuleFn: func(_ context.Context, _ string, r provision.SGRule) (*provision.SGRule, error) {
					ruleAddCalls++
					r.ID = "rule-new"
					return &r, nil
				},
			}
			cloud.listVMsInProjectFn = func(context.Context, string) ([]*provision.VM, error) {
				if !vmVisible {
					return nil, nil
				}
				return []*provision.VM{{
					ID:                  "vm-408-late-ro",
					Name:                cloud.createReq.Name,
					Status:              "active",
					PublicIP:            "203.0.113.55",
					CreatedAt:           time.Now(),
					CreationDescription: cloud.createReq.Description,
				}}, nil
			}
			deployer := newMockDeployer()
			eng, dir := newTestEngine(t, cloud, deployer)

			if err := eng.Deploy(context.Background(), newDeployOpts(t, dir)); err == nil {
				t.Fatal("expected HTTP 408 error on initial deploy")
			}
			statePath := state.DefaultPath(dir)
			beforeBytes, err := os.ReadFile(statePath)
			if err != nil {
				t.Fatal(err)
			}

			// VM becomes visible; reset counters and run preview / refused gate.
			vmVisible = true
			createBefore, fipBefore, ruleBefore := createCalls, fipCreateCalls, ruleAddCalls

			opts := newDeployOpts(t, dir)
			if mode == "dry_run" {
				opts.DryRun = true
				opts.Yes = false
			} else {
				opts.DryRun = false
				opts.Yes = false
				opts.Gate = func(context.Context, *confirm.Preview) (bool, error) {
					return false, clerrors.New(clerrors.CodeConfirmationRequired, "declined", "")
				}
			}
			gotErr := eng.Deploy(context.Background(), opts)
			if mode == "dry_run" && gotErr != nil {
				t.Fatalf("dry-run err = %v, want nil", gotErr)
			}
			if mode == "consent_refused" && clerrors.Reason(gotErr) != clerrors.CodeConfirmationRequired {
				t.Fatalf("consent refusal err = %v, want CONFIRMATION_REQUIRED", gotErr)
			}

			afterBytes, err := os.ReadFile(statePath)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(beforeBytes, afterBytes) {
				t.Fatalf("%s modified state.json:\nbefore:\n%s\nafter:\n%s", mode, beforeBytes, afterBytes)
			}
			sf, err := state.Read(statePath)
			if err != nil {
				t.Fatal(err)
			}
			if got := len(sf.PendingEngineDeployAttempts(eng.Config.ProjectID, cloud.createReq.Name)); got != 1 {
				t.Fatalf("%s lost pending attempt receipt: got %d, want 1", mode, got)
			}
			if deployer.connectCalled || deployer.uploadCalled || len(deployer.execCalls) != 0 {
				t.Fatalf("%s touched SSH/upload: connect=%v upload=%v exec=%v", mode, deployer.connectCalled, deployer.uploadCalled, deployer.execCalls)
			}
			if createCalls != createBefore || fipCreateCalls != fipBefore || ruleAddCalls != ruleBefore || len(cloud.deletedFIPs) != 0 {
				t.Fatalf("%s performed mutating cloud calls: create=%d->%d fip=%d->%d rules=%d->%d deletedFIPs=%v",
					mode, createBefore, createCalls, fipBefore, fipCreateCalls, ruleBefore, ruleAddCalls, cloud.deletedFIPs)
			}
		})
	}
}

// MEDIUM 1: After consent on a reconciled 408 VM, Deploy must run the standard
// completion stages in order: await active VM, confirm FIP binding, open SG
// ports, and only then connect over SSH and upload Compose.
func TestDeploy_CreateVM408_LateVisible_RunsStandardStagesBeforeSSH(t *testing.T) {
	var events []string
	vmVisible := false
	vmPolls := 0
	cloud := &mockCloudAPI{
		createFloatingIPFn: func(context.Context, provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
			return &provision.FloatingIP{ID: "fip-408-stage", IPAddress: "203.0.113.66", State: "available"}, nil
		},
		createVMFn: func(context.Context, provision.CreateVMRequest) (*provision.VM, error) {
			return nil, clerrors.Wrap(clerrors.CodeAPIError, "request timed out", "", &provision.StatusError{Status: http.StatusRequestTimeout})
		},
	}
	cloud.listVMsInProjectFn = func(context.Context, string) ([]*provision.VM, error) {
		if !vmVisible {
			return nil, nil
		}
		return []*provision.VM{{
			ID:                  "vm-408-stage",
			Name:                cloud.createReq.Name,
			Status:              "creating",
			CreatedAt:           time.Now(),
			CreationDescription: cloud.createReq.Description,
		}}, nil
	}
	cloud.getVMFn = func(_ context.Context, id string) (*provision.VM, error) {
		vmPolls++
		if vmPolls == 1 {
			// DeployVMStopped check before consent sees creating.
			return &provision.VM{ID: id, Name: cloud.createReq.Name, Status: "creating"}, nil
		}
		if vmPolls == 2 {
			events = append(events, "vm_poll_creating")
			return &provision.VM{ID: id, Name: cloud.createReq.Name, Status: "creating"}, nil
		}
		events = append(events, "vm_active")
		return &provision.VM{ID: id, Name: cloud.createReq.Name, Status: "active", PublicIP: "203.0.113.66"}, nil
	}
	cloud.getFloatingIPFn = func(_ context.Context, id string) (*provision.FloatingIP, error) {
		events = append(events, "fip_checked")
		return &provision.FloatingIP{
			ID:        id,
			IPAddress: "203.0.113.66",
			State:     "in_use",
			VM:        json.RawMessage(`{"id":"vm-408-stage"}`),
		}, nil
	}
	cloud.addRuleFn = func(_ context.Context, _ string, r provision.SGRule) (*provision.SGRule, error) {
		events = append(events, "port_opened")
		r.ID = "sg-rule-408"
		return &r, nil
	}
	deployer := newMockDeployer()
	deployer.hold = func(_ context.Context, op string) error {
		if op == "connect" || op == "upload" {
			events = append(events, "ssh_"+op)
		}
		return nil
	}
	eng, dir := newTestEngine(t, cloud, deployer)

	if err := eng.Deploy(context.Background(), newDeployOpts(t, dir)); err == nil {
		t.Fatal("expected initial 408 error")
	}
	vmVisible = true
	if err := eng.Deploy(context.Background(), newDeployOpts(t, dir)); err != nil {
		t.Fatalf("reconciled deploy err = %v", err)
	}
	wantOrder := []string{"vm_poll_creating", "vm_active", "fip_checked", "port_opened", "ssh_connect", "ssh_upload"}
	idx := 0
	for _, ev := range events {
		if idx < len(wantOrder) && ev == wantOrder[idx] {
			idx++
		}
	}
	if idx != len(wantOrder) {
		t.Fatalf("stage order = %v, want subsequence %v", events, wantOrder)
	}
}

// MEDIUM 2: Late recovery (>5 min after original create attempt) preserves the
// original attempt creation time so provenance is "yes" and destroy succeeds.
func TestDeploy_CreateVM408_LateRecoveryPreservesCreatedAtForProvenanceAndDestroy(t *testing.T) {
	originalAttemptTime := time.Now().Add(-15 * time.Minute).UTC().Truncate(time.Second)
	vmMadeAt := originalAttemptTime.Add(30 * time.Second)
	const vmID = "vm-408-aged"

	cloud := &mockCloudAPI{}
	cloud.listVMsInProjectFn = func(context.Context, string) ([]*provision.VM, error) {
		return []*provision.VM{{
			ID:                  vmID,
			Name:                "evo-app",
			Status:              "active",
			PublicIP:            "203.0.113.70",
			CreatedAt:           vmMadeAt,
			CreationDescription: "evo-vm-aged-marker",
		}}, nil
	}
	cloud.getVMFn = func(_ context.Context, id string) (*provision.VM, error) {
		return &provision.VM{
			ID:        id,
			Name:      "evo-app",
			Status:    "active",
			PublicIP:  "203.0.113.70",
			CreatedAt: vmMadeAt,
		}, nil
	}
	cloud.getFloatingIPFn = func(_ context.Context, id string) (*provision.FloatingIP, error) {
		return &provision.FloatingIP{
			ID:        id,
			IPAddress: "203.0.113.70",
			State:     "in_use",
			VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
		}, nil
	}
	eng, dir := newTestEngine(t, cloud, newMockDeployer())
	eng.Config.ProjectName = "app"

	sf := &state.File{Version: state.CurrentVersion}
	sf.NoteEngineDeployAttempt(state.EngineDeployAttempt{
		ProjectID:         eng.Config.ProjectID,
		VMName:            "evo-app",
		Description:       "evo-vm-aged-marker",
		FloatingIPID:      "fip-aged",
		FloatingIP:        "203.0.113.70",
		SSHUser:           "ubuntu",
		Region:            eng.Config.Region,
		VMFlavor:          "f-small",
		SecurityGroupID:   "sg-1",
		SecurityGroupName: "default",
		StartedAt:         originalAttemptTime,
	}, eng.Maker())
	if err := state.Write(state.DefaultPath(dir), sf); err != nil {
		t.Fatal(err)
	}

	if err := eng.Deploy(context.Background(), newDeployOpts(t, dir)); err != nil {
		t.Fatalf("late reconcile deploy err = %v", err)
	}
	sfAfter, err := state.Read(state.DefaultPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	rec := sfAfter.FindDeployment(vmID)
	if rec == nil {
		t.Fatal("missing reconciled deployment record")
	}
	if !rec.CreatedAt.Equal(originalAttemptTime) {
		t.Fatalf("rec.CreatedAt = %s, want original %s", rec.CreatedAt, originalAttemptTime)
	}
	if err := AdoptedVM(*rec, &provision.VM{ID: vmID, CreatedAt: vmMadeAt}); err != nil {
		t.Fatalf("AdoptedVM refused reconciled VM: %v", err)
	}
	if p := ProvenanceOf(ProvenanceVM, vmID, vmMadeAt, nil, sfAfter, nil); p.CreatedByEvo != ProvenanceYes {
		t.Fatalf("ProvenanceOf = %+v, want yes", p)
	}
	// Destroy succeeds (not refused as pre-1.7 adopted VM).
	deleted := false
	cloud.deleteVMFn = func(_ context.Context, id string) error {
		deleted = true
		return nil
	}
	cloud.listVMsInProjectFn = func(context.Context, string) ([]*provision.VM, error) {
		if deleted {
			return nil, nil
		}
		return []*provision.VM{{
			ID:                  vmID,
			Name:                "evo-app",
			Status:              "active",
			PublicIP:            "203.0.113.70",
			CreatedAt:           vmMadeAt,
			CreationDescription: "evo-vm-aged-marker",
		}}, nil
	}
	cloud.getVMFn = func(_ context.Context, id string) (*provision.VM, error) {
		if deleted {
			return nil, clerrors.New(clerrors.CodeVMNotFound, "gone", "")
		}
		return &provision.VM{ID: id, Name: "evo-app", Status: "active", CreatedAt: vmMadeAt}, nil
	}
	if err := eng.Destroy(context.Background(), DestroyOptions{Force: true}); err != nil {
		t.Fatalf("Destroy after late recovery err = %v", err)
	}
	if !deleted {
		t.Fatal("Destroy did not delete the reconciled VM")
	}
}

// MEDIUM 3: Reconciling a pending 408 attempt under a second account in the
// same project preserves the original creator so a subsequent 404 under the
// second account is refused as NotVisibleToThisKey instead of "already deleted".
func TestDeploy_CreateVM408_TwoAccountsSameProject_PreservesCreatorAndProtects404(t *testing.T) {
	const vmID = "vm-408-two-accts"
	makerA := state.NewMaker("sa-account-a", "key-aaaa-1111")
	makerB := state.NewMaker("sa-account-b", "key-bbbb-2222")

	cloud := &mockCloudAPI{}
	cloud.listVMsInProjectFn = func(context.Context, string) ([]*provision.VM, error) {
		return []*provision.VM{{
			ID:                  vmID,
			Name:                "evo-app",
			Status:              "active",
			PublicIP:            "203.0.113.71",
			CreatedAt:           time.Now().Add(-2 * time.Minute),
			CreationDescription: "evo-vm-acct-a",
		}}, nil
	}
	cloud.getVMFn = func(_ context.Context, id string) (*provision.VM, error) {
		return &provision.VM{ID: id, Name: "evo-app", Status: "active", PublicIP: "203.0.113.71", CreatedAt: time.Now().Add(-2 * time.Minute)}, nil
	}
	cloud.getFloatingIPFn = func(_ context.Context, id string) (*provision.FloatingIP, error) {
		return &provision.FloatingIP{
			ID:        id,
			IPAddress: "203.0.113.71",
			State:     "in_use",
			VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
		}, nil
	}

	engB, dir := newTestEngine(t, cloud, newMockDeployer())
	engB.Config.ProjectName = "app"
	engB.Config.ServiceAccountID = "sa-account-b"
	engB.Config.KeyID = "key-bbbb-2222"

	sf := &state.File{Version: state.CurrentVersion}
	sf.NoteEngineDeployAttempt(state.EngineDeployAttempt{
		ProjectID:       engB.Config.ProjectID,
		VMName:          "evo-app",
		Description:     "evo-vm-acct-a",
		FloatingIPID:    "fip-acct-a",
		FloatingIP:      "203.0.113.71",
		SSHUser:         "ubuntu",
		Region:          engB.Config.Region,
		SecurityGroupID: "sg-1",
		StartedAt:       time.Now().Add(-3 * time.Minute),
	}, makerA)
	if err := state.Write(state.DefaultPath(dir), sf); err != nil {
		t.Fatal(err)
	}

	if err := engB.Deploy(context.Background(), newDeployOpts(t, dir)); err != nil {
		t.Fatalf("reconcile by account B err = %v", err)
	}
	rec := readActive(t, dir)
	if rec == nil || rec.CreatedBy == nil || rec.CreatedBy.ServiceAccountID != "sa-account-a" {
		t.Fatalf("CreatedBy = %+v, want original sa-account-a", rec)
	}
	if !rec.CreatedBy.Other(makerB) {
		t.Fatal("expected CreatedBy.Other(makerB) == true")
	}

	// Subsequent 404 under account B must NOT be treated as already deleted.
	cloud.getVMFn = func(context.Context, string) (*provision.VM, error) {
		return nil, clerrors.New(clerrors.CodeVMNotFound, "not found", "")
	}
	if err := engB.AdoptedRecord(context.Background(), *rec); err == nil {
		t.Fatal("AdoptedRecord treated 404 under account B as gone, want NotVisibleToThisKey error")
	}

	// Legacy receipt with Owner only (no CreatedBy) must reject account B and keep the receipt.
	dirLegacy := t.TempDir()
	engLegacy, _ := newTestEngine(t, cloud, newMockDeployer())
	engLegacy.StateDir = dirLegacy
	engLegacy.Config.ProjectName = "app"
	engLegacy.Config.ServiceAccountID = "sa-account-b"
	engLegacy.Config.KeyID = "key-bbbb-2222"
	sfLeg := &state.File{Version: state.CurrentVersion}
	sfLeg.NoteEngineDeployAttempt(state.EngineDeployAttempt{
		ProjectID:   engLegacy.Config.ProjectID,
		Owner:       makerA.VMAccessOwner(),
		VMName:      "evo-app",
		Description: "evo-vm-acct-a",
		SSHUser:     "ubuntu",
		StartedAt:   time.Now().Add(-3 * time.Minute),
	}, nil)
	if err := state.Write(state.DefaultPath(dirLegacy), sfLeg); err != nil {
		t.Fatal(err)
	}
	if err := engLegacy.Deploy(context.Background(), newDeployOpts(t, dirLegacy)); clerrors.Reason(err) != clerrors.CodeConfigInvalid {
		t.Fatalf("legacy owner mismatch err = %v, want CONFIG_INVALID", err)
	}
	sfLegAfter, _ := state.Read(state.DefaultPath(dirLegacy))
	if len(sfLegAfter.PendingEngineDeployAttempts(engLegacy.Config.ProjectID, "evo-app")) != 1 {
		t.Fatal("legacy owner mismatch dropped pending receipt")
	}
}

// MEDIUM 4: Reconciling a pending 408 attempt when full state already holds a
// foreign-project record with the same ID (both with and without a VM access
// file binding) must fail without modifying the foreign record or dropping the
// original pending attempt receipt.
func TestDeploy_CreateVM408_ForeignRecordCollisionPreservesForeignRecordAndReceipt(t *testing.T) {
	const (
		collideID   = "vm-408-collide"
		foreignProj = "proj-foreign"
		accessID    = "f00000000000000000000000000000cc"
	)
	for _, withBinding := range []bool{false, true} {
		name := "without_access_binding"
		if withBinding {
			name = "with_access_binding"
		}
		t.Run(name, func(t *testing.T) {
			cloud := &mockCloudAPI{}
			cloud.listVMsInProjectFn = func(context.Context, string) ([]*provision.VM, error) {
				return []*provision.VM{{
					ID:                  collideID,
					Name:                "evo-app",
					Status:              "active",
					PublicIP:            "203.0.113.72",
					CreatedAt:           time.Now().Add(-time.Minute),
					CreationDescription: "evo-vm-collide",
				}}, nil
			}
			cloud.getVMFn = func(_ context.Context, id string) (*provision.VM, error) {
				return &provision.VM{ID: id, Name: "evo-app", Status: "active", PublicIP: "203.0.113.72"}, nil
			}
			deployer := newMockDeployer()
			eng, dir := newTestEngine(t, cloud, deployer)
			eng.Config.ProjectName = "app"

			foreignMaker := state.NewMaker("sa-foreign", "key-ffff-9999")
			foreignRec := state.DeploymentRecord{
				ID:        collideID,
				VMID:      collideID,
				ProjectID: foreignProj,
				CreatedBy: foreignMaker,
				Status:    "destroyed",
				VMName:    "foreign-vm",
				CreatedAt: time.Now().Add(-time.Hour),
				UpdatedAt: time.Now().Add(-time.Hour),
			}
			if withBinding {
				foreignRec.Source = state.SourceProvision
				foreignRec.Status = "running" // inactive for compose (SourceProvision), has active VMAccessID
				foreignRec.SetVMAccessID(accessID)
			}
			sf := &state.File{Version: state.CurrentVersion}
			sf.UpsertDeployment(foreignRec)
			sf.NoteEngineDeployAttempt(state.EngineDeployAttempt{
				ProjectID:       eng.Config.ProjectID,
				VMName:          "evo-app",
				Description:     "evo-vm-collide",
				FloatingIPID:    "fip-collide",
				FloatingIP:      "203.0.113.72",
				SSHUser:         "ubuntu",
				Region:          eng.Config.Region,
				SecurityGroupID: "sg-1",
				StartedAt:       time.Now().Add(-2 * time.Minute),
			}, eng.Maker())
			if err := state.Write(state.DefaultPath(dir), sf); err != nil {
				t.Fatal(err)
			}

			err := eng.Deploy(context.Background(), newDeployOpts(t, dir))
			if err == nil {
				t.Fatal("expected collision error when state already holds a foreign-project record with same ID")
			}
			sfAfter, rerr := state.Read(state.DefaultPath(dir))
			if rerr != nil {
				t.Fatal(rerr)
			}
			gotForeign := sfAfter.FindDeployment(collideID)
			if gotForeign == nil || gotForeign.ProjectID != foreignProj || gotForeign.VMName != "foreign-vm" {
				t.Fatalf("foreign record modified: %+v", gotForeign)
			}
			if withBinding && gotForeign.VMAccessID(foreignProj, foreignMaker) != accessID {
				t.Fatalf("foreign VM access binding lost: %q", gotForeign.VMAccessID(foreignProj, foreignMaker))
			}
			if pending := sfAfter.PendingEngineDeployAttempts(eng.Config.ProjectID, "evo-app"); len(pending) != 1 || pending[0].Description != "evo-vm-collide" {
				t.Fatalf("pending receipt lost or altered: %+v", pending)
			}
			if deployer.connectCalled || deployer.uploadCalled {
				t.Fatalf("collision path reached SSH/upload: connect=%v upload=%v", deployer.connectCalled, deployer.uploadCalled)
			}
		})
	}
}

// MEDIUM 5: Permanent absence after HTTP 408 can be inspected via
// PendingFloatingIPReceipts and explicitly closed via ReconcileFloatingIP
// after verifying the project VM list and FIP binding, with 0 auto-recreate
// and 0 auto-FIP release.
func TestDeploy_CreateVM408_PermanentAbsence_ExplicitResolutionChecksVMAndFIPBinding(t *testing.T) {
	const (
		fipID  = "00000000-0000-4000-8000-00000000f408"
		marker = "evo-vm-perm-absent"
	)
	var vms []*provision.VM
	var fipBound bool
	createCalls := 0
	cloud := &mockCloudAPI{
		createVMFn: func(context.Context, provision.CreateVMRequest) (*provision.VM, error) {
			createCalls++
			return nil, stderrors.New("must not be called")
		},
		listVMsInProjectFn: func(context.Context, string) ([]*provision.VM, error) {
			return vms, nil
		},
		listFloatingIPsFn: func(context.Context, string) ([]*provision.FloatingIP, error) {
			f := &provision.FloatingIP{ID: fipID, IPAddress: "203.0.113.80", State: "available"}
			if fipBound {
				f.State = "in_use"
				f.VM = json.RawMessage(`{"id":"vm-bound"}`)
			}
			return []*provision.FloatingIP{f}, nil
		},
		getFloatingIPFn: func(_ context.Context, id string) (*provision.FloatingIP, error) {
			f := &provision.FloatingIP{ID: id, IPAddress: "203.0.113.80", State: "available"}
			if fipBound {
				f.State = "in_use"
				f.VM = json.RawMessage(`{"id":"vm-bound"}`)
			}
			return f, nil
		},
	}
	eng, dir := newTestEngine(t, cloud, newMockDeployer())
	eng.Config.ProjectName = "app"
	sf := &state.File{Version: state.CurrentVersion}
	sf.NoteEngineDeployAttempt(state.EngineDeployAttempt{
		ProjectID:    eng.Config.ProjectID,
		VMName:       "evo-app",
		Description:  marker,
		FloatingIPID: fipID,
		FloatingIP:   "203.0.113.80",
		SSHUser:      "ubuntu",
		StartedAt:    time.Now().Add(-time.Hour),
	}, eng.Maker())
	if err := state.Write(state.DefaultPath(dir), sf); err != nil {
		t.Fatal(err)
	}

	receipts, err := eng.PendingFloatingIPReceipts("")
	if err != nil || len(receipts) != 1 || receipts[0].Kind != "deploy_attempt" || receipts[0].AddressID != fipID {
		t.Fatalf("PendingFloatingIPReceipts = %+v, err=%v", receipts, err)
	}
	req := FloatingIPReconciliation{
		DeploymentID: receipts[0].DeploymentID,
		ReceiptID:    receipts[0].ReceiptID,
		Outcome:      "not_created",
		Evidence:     "OPS-4081",
	}

	// 1. Contradictory when VM with attempt marker exists: refused, receipt kept.
	vms = []*provision.VM{{ID: "vm-exists", Name: "evo-app", CreationDescription: marker}}
	if err := eng.ReconcileFloatingIP(context.Background(), req); err == nil {
		t.Fatal("ReconcileFloatingIP succeeded while VM with marker still exists")
	}
	// 2. Contradictory when held FIP is bound to a VM: refused, receipt kept.
	vms = nil
	fipBound = true
	if err := eng.ReconcileFloatingIP(context.Background(), req); err == nil {
		t.Fatal("ReconcileFloatingIP succeeded while held FIP is bound to a VM")
	}
	sfCheck, _ := state.Read(state.DefaultPath(dir))
	if len(sfCheck.AllPendingEngineDeployAttempts()) != 1 {
		t.Fatal("contradictory checks dropped pending deploy receipt")
	}

	// 3. When VM is absent and FIP is unbound: explicit resolution closes receipt
	// with 0 CreateVM and 0 DeleteFloatingIP calls.
	fipBound = false
	if _, err := eng.PreviewFloatingIPReconciliation(context.Background(), req); err != nil {
		t.Fatalf("PreviewFloatingIPReconciliation err = %v", err)
	}
	if err := eng.ReconcileFloatingIP(context.Background(), req); err != nil {
		t.Fatalf("ReconcileFloatingIP err = %v", err)
	}
	sfDone, _ := state.Read(state.DefaultPath(dir))
	if len(sfDone.AllPendingEngineDeployAttempts()) != 0 {
		t.Fatalf("receipt still present after explicit resolution: %+v", sfDone.AllPendingEngineDeployAttempts())
	}
	if createCalls != 0 || len(cloud.deletedFIPs) != 0 {
		t.Fatalf("unexpected auto-mutations during explicit resolution: creates=%d deletedFIPs=%v", createCalls, cloud.deletedFIPs)
	}
}

// Adjacent inherited risk (Item 10): For every unknown CreateVM outcome
// (HTTP 408, HTTP 5xx, connection drop) x (found, not yet visible, list error),
// Engine.Deploy must NEVER release the boot FIP while the VM's fate is unproven.
func TestDeploy_UnknownCreateOutcomeMatrix_NeverReleasesBootFIP(t *testing.T) {
	causes := []struct {
		name string
		err  error
	}{
		{"408", clerrors.Wrap(clerrors.CodeAPIError, "request timed out", "", &provision.StatusError{Status: http.StatusRequestTimeout})},
		{"500", clerrors.Wrap(clerrors.CodeAPIError, "server error", "", &provision.StatusError{Status: http.StatusInternalServerError})},
		{"drop", stderrors.New("unexpected EOF")},
	}
	visibilities := []string{"found", "not_yet_visible", "list_error"}

	for _, c := range causes {
		for _, vis := range visibilities {
			t.Run(c.name+"_"+vis, func(t *testing.T) {
				cloud := &mockCloudAPI{
					createFloatingIPFn: func(context.Context, provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
						return &provision.FloatingIP{ID: "fip-mat", IPAddress: "203.0.113.99", State: "available"}, nil
					},
					createVMFn: func(context.Context, provision.CreateVMRequest) (*provision.VM, error) {
						return nil, c.err
					},
				}
				cloud.listVMsInProjectFn = func(context.Context, string) ([]*provision.VM, error) {
					if !cloud.createCalled {
						return nil, nil
					}
					switch vis {
					case "found":
						return []*provision.VM{{
							ID:                  "vm-mat-found",
							Name:                cloud.createReq.Name,
							CreatedAt:           time.Now(),
							CreationDescription: cloud.createReq.Description,
						}}, nil
					case "list_error":
						return nil, stderrors.New("list timeout")
					default:
						return nil, nil
					}
				}
				eng, dir := newTestEngine(t, cloud, newMockDeployer())
				if err := eng.Deploy(context.Background(), newDeployOpts(t, dir)); err == nil {
					t.Fatal("expected error from failed CreateVM")
				}
				if len(cloud.deletedFIPs) != 0 {
					t.Fatalf("boot FIP released on unknown outcome %s/%s: %v", c.name, vis, cloud.deletedFIPs)
				}
				sf, err := state.Read(state.DefaultPath(dir))
				if err != nil {
					t.Fatal(err)
				}
				if vis == "found" {
					rec := sf.FindDeployment("vm-mat-found")
					if rec == nil || rec.FloatingIPID != "fip-mat" {
						t.Fatalf("found VM not recorded with fip-mat: %+v", rec)
					}
				} else {
					pending := sf.PendingEngineDeployAttempts(eng.Config.ProjectID, cloud.createReq.Name)
					if len(pending) != 1 || pending[0].FloatingIPID != "fip-mat" {
						t.Fatalf("pending deploy attempt not saved with fip-mat: %+v", pending)
					}
				}
			})
		}
	}
}

func TestResolvePendingDeployAttempt_RequiresCompleteVMListEnvelope(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Missing total field -> incomplete envelope that WithCompleteList must reject.
		_, _ = io.WriteString(w, `{"items":[{"id":"00000019-1111-4111-8111-000000000001","name":"app-vm","state":"running","created_time":"2026-12-16T12:00:00Z","description":"attempt-1"}]}`)
	}))
	t.Cleanup(srv.Close)

	adapter := provision.NewCloudRuAdapter(srv.Client(), srv.URL)
	eng, _ := newTestEngine(t, &mockCloudAPI{}, newMockDeployer())
	eng.Cloud = adapter
	attempt := state.EngineDeployAttempt{
		ProjectID:   eng.Config.ProjectID,
		VMName:      "app-vm",
		Description: "attempt-1",
		StartedAt:   time.Date(2026, 12, 16, 11, 59, 0, 0, time.UTC),
	}
	sf := &state.File{}
	sf.NoteEngineDeployAttempt(attempt, eng.Maker())
	match, err := eng.resolvePendingDeployAttempt(context.Background(), sf, eng.Config.ProjectID, "app-vm")
	if err == nil || match != nil {
		t.Fatalf("resolvePendingDeployAttempt(incomplete envelope) = (%+v, %v), want (nil, error)", match, err)
	}
	if pending := sf.PendingEngineDeployAttempts(eng.Config.ProjectID, "app-vm"); len(pending) != 1 {
		t.Fatalf("pending deploy attempt must remain open after incomplete VM list envelope, got %+v", pending)
	}
}
