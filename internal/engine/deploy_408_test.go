// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	stderrors "errors"
	"net/http"
	"strings"
	"testing"
	"time"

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
