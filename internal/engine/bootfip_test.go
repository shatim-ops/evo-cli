// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"bytes"
	"context"
	"encoding/json"
	stderrors "errors"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/floatingip"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// fipCalls records CreateFloatingIP requests.
type fipCalls struct {
	mu   sync.Mutex
	reqs []provision.CreateFloatingIPRequest
}

func (f *fipCalls) record(req provision.CreateFloatingIPRequest) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reqs = append(f.reqs, req)
	return len(f.reqs)
}

// The public IP is reserved before the VM and attached in the create
// request, so the VM boots with internet (cloud-init sets up the image's
// apt mirror at first boot); no second FIP is made after boot.
func TestDeploy_FIPAttachedAtCreation(t *testing.T) {
	var calls fipCalls
	cloud := &mockCloudAPI{createFloatingIPFn: func(_ context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
		calls.record(req)
		return &provision.FloatingIP{ID: "fip-boot", IPAddress: "203.0.113.7", State: "available"}, nil
	}}
	eng, dir := newTestEngine(t, cloud, newMockDeployer())

	if err := eng.Deploy(context.Background(), newDeployOpts(t, dir)); err != nil {
		t.Fatalf("deploy: %v", err)
	}
	if len(calls.reqs) != 1 {
		t.Fatalf("CreateFloatingIP called %d times, want 1 (before the VM)", len(calls.reqs))
	}
	if calls.reqs[0].InterfaceID != "" {
		t.Errorf("boot FIP created with interface %q, want a free one", calls.reqs[0].InterfaceID)
	}
	if got := cloud.createReq.Interfaces[0].AttachExternalIPID; got != "fip-boot" {
		t.Errorf("create request attaches %q, want fip-boot", got)
	}
	a := readActive(t, dir)
	if a == nil || a.FloatingIPID != "fip-boot" || a.VMIP == "" {
		t.Fatalf("state: %+v, want FIP fip-boot with an IP", a)
	}
}

// A VM that was not created leaves no billed FIP behind.
func TestDeploy_CreateVMFails_ReleasesBootFIP(t *testing.T) {
	cloud := &mockCloudAPI{createVMFn: func(context.Context, provision.CreateVMRequest) (*provision.VM, error) {
		return nil, &provision.StatusError{Status: 422, Body: "quota"}
	}}
	eng, dir := newTestEngine(t, cloud, newMockDeployer())

	if err := eng.Deploy(context.Background(), newDeployOpts(t, dir)); err == nil {
		t.Fatal("deploy succeeded, want the CreateVM error")
	}
	if len(cloud.deletedFIPs) != 1 || cloud.deletedFIPs[0] != "fip-1" {
		t.Errorf("released FIPs %v, want [fip-1]", cloud.deletedFIPs)
	}
}

// When the API refuses to reserve the IP up front for a reason other than
// quota, deploy goes on, attaches one after boot and says the first boot
// may be slow. A refusal made no address (floatingip.Refused); a create
// whose outcome is unknown stops the deploy (TestDeploy_BootFIPLost_StopsBeforeVM).
func TestDeploy_BootFIPFails_AttachesAfterBoot(t *testing.T) {
	var calls fipCalls
	cloud := &mockCloudAPI{createFloatingIPFn: func(_ context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
		if calls.record(req) == 1 {
			return nil, clerrors.Wrap(clerrors.CodeAPIError, "bad request", "", &provision.StatusError{Status: 400, Body: "bad"})
		}
		return &provision.FloatingIP{
			ID:        "fip-late",
			IPAddress: "203.0.113.8",
			State:     "in_use",
			Interface: json.RawMessage(`{"id":` + strconv.Quote(req.InterfaceID) + `}`),
		}, nil
	}}
	var out bytes.Buffer
	eng, dir := newTestEngine(t, cloud, newMockDeployer())
	eng.Printer = output.NewWithWriter(&out, output.ModePlain, false)

	if err := eng.Deploy(context.Background(), newDeployOpts(t, dir)); err != nil {
		t.Fatalf("deploy: %v", err)
	}
	if got := cloud.createReq.Interfaces[0].AttachExternalIPID; got != "" {
		t.Errorf("create request attaches %q, want none", got)
	}
	if len(calls.reqs) != 2 || calls.reqs[1].InterfaceID == "" {
		t.Fatalf("FIP calls %+v, want a failed reservation then one on the interface", calls.reqs)
	}
	if !strings.Contains(out.String(), "attached after boot") {
		t.Errorf("no warning about the late IP:\n%s", out.String())
	}
	if a := readActive(t, dir); a == nil || a.FloatingIPID != "fip-late" {
		t.Errorf("state: %+v, want FIP fip-late", a)
	}
}

// The create call fails but the VM was made (the answer was lost): the VM
// and its FIP go into the state for deploy or destroy to pick up, and the
// FIP, attached to that VM, is not released.
func TestDeploy_CreateVMFailsButVMExists_Recorded(t *testing.T) {
	cloud := &mockCloudAPI{
		createVMFn: func(context.Context, provision.CreateVMRequest) (*provision.VM, error) {
			return nil, stderrors.New("context deadline exceeded")
		},
	}
	cloud.listVMsInProjectFn = func(context.Context, string) ([]*provision.VM, error) {
		return []*provision.VM{{ID: "vm-lost", Name: cloud.createReq.Name, CreatedAt: time.Now(), CreationDescription: cloud.createReq.Description}}, nil
	}
	eng, dir := newTestEngine(t, cloud, newMockDeployer())

	err := eng.Deploy(context.Background(), newDeployOpts(t, dir))
	if err == nil || !strings.Contains(err.Error(), "vm-lost") {
		t.Fatalf("deploy error %v, want one naming vm-lost", err)
	}
	if len(cloud.deletedFIPs) != 0 {
		t.Errorf("released FIPs %v, want none: the FIP belongs to the VM", cloud.deletedFIPs)
	}
	a := readActive(t, dir)
	if a == nil || a.VMID != "vm-lost" || a.FloatingIPID != "fip-1" || a.Status != "creating" {
		t.Fatalf("state: %+v, want vm-lost creating with fip-1", a)
	}
}

// No public IP can be had (quota): the VM would be billed with no way in,
// since the IP after boot hits the same quota — stop before creating it.
func TestDeploy_FIPQuotaExhausted_CreatesNothing(t *testing.T) {
	cloud := &mockCloudAPI{createFloatingIPFn: func(context.Context, provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
		return nil, stderrors.New("403 organization_quota_exceeded")
	}}
	eng, dir := newTestEngine(t, cloud, newMockDeployer())

	err := eng.Deploy(context.Background(), newDeployOpts(t, dir))
	if err == nil || !strings.Contains(err.Error(), "quota") {
		t.Fatalf("deploy error %v, want the quota", err)
	}
	if cloud.createCalled {
		t.Error("VM created although no public IP could be reserved")
	}
}

// A create of the boot FIP whose outcome is unknown (a 503: the address
// may have been made) is not followed by a VM, nor by a second create: the
// deploy stops with the name of the address, and the state keeps its mark
// (D107; «Риск», conclusion 180, У1, (а)).
func TestDeploy_BootFIPLost_StopsBeforeVM(t *testing.T) {
	var calls fipCalls
	vms := 0
	cloud := &mockCloudAPI{
		createFloatingIPFn: func(_ context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
			calls.record(req)
			return nil, clerrors.Wrap(clerrors.CodeAPIError, "unavailable", "", &provision.StatusError{Status: 503, Body: "busy"})
		},
		createVMFn: func(context.Context, provision.CreateVMRequest) (*provision.VM, error) {
			vms++
			return nil, stderrors.New("must not be called")
		},
	}
	eng, dir := newTestEngine(t, cloud, newMockDeployer())

	err := eng.Deploy(context.Background(), newDeployOpts(t, dir))
	lost, ok := floatingip.AsLost(err)
	if !ok {
		t.Fatalf("err = %v, want a lost floating IP", err)
	}
	if len(calls.reqs) != 1 || vms != 0 {
		t.Fatalf("FIP creates %d, VM creates %d; want 1 and 0", len(calls.reqs), vms)
	}
	if clerrors.Reason(err) != clerrors.CodeAPIError || !strings.Contains(err.Error(), lost.Name) {
		t.Errorf("err = %v (reason %s), want API_ERROR naming %s", err, clerrors.Reason(err), lost.Name)
	}
	sf, rerr := state.Read(state.DefaultPath(dir))
	if rerr != nil || len(sf.LostFloatingIPs) != 1 || sf.LostFloatingIPs[0].Name != lost.Name || sf.LostFloatingIPs[0].VMName == "" {
		t.Fatalf("state marks %+v (%v), want the mark of %s", sf.LostFloatingIPs, rerr, lost.Name)
	}
}

// Conclusion 205: after a person's yes to one more address for a VM, the
// create gives it another name than the address of the mark — the first
// may still come, and each mark must find only its own.
func TestAssignFloatingIP_AfterAYesAnotherName(t *testing.T) {
	var calls fipCalls
	cloud := &mockCloudAPI{createFloatingIPFn: func(_ context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
		calls.record(req)
		return &provision.FloatingIP{ID: "fip-2", Name: req.Name, IPAddress: "203.0.113.9", State: "in_use"}, nil
	}}
	eng, _ := newTestEngine(t, cloud, newMockDeployer())
	sf := &state.File{}
	floatingip.Note(sf, state.LostFloatingIP{Name: fipName("vm-123"), ProjectID: "p", VMName: "web", VMID: "vm-123", Answered: true})
	if _, _, err := eng.AssignFloatingIP(context.Background(), "vm-123", "web", "p", "az", sf); err != nil {
		t.Fatal(err)
	}
	if len(calls.reqs) != 1 || calls.reqs[0].Name == fipName("vm-123") {
		t.Fatalf("creates %+v; want one, named other than %s", calls.reqs, fipName("vm-123"))
	}
	if len(sf.LostFloatingIPs) != 1 {
		t.Fatalf("marks %+v; want the first address's kept", sf.LostFloatingIPs)
	}
}
