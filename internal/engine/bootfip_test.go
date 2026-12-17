// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"bytes"
	"context"
	"encoding/json"
	stderrors "errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/auth"
	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/deployplan"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/floatingip"
	"github.com/shatim-ops/evo-cli/internal/i18n"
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
		return &provision.FloatingIP{
			ID:        "fip-2",
			Name:      req.Name,
			IPAddress: "203.0.113.9",
			State:     "in_use",
			Interface: json.RawMessage(`{"id":"` + req.InterfaceID + `"}`),
		}, nil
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

type fipAttachTestCloud struct {
	*mockCloudAPI
	mu            sync.Mutex
	vmID          string
	vmDetail      *provision.VMDetail
	fip           *provision.FloatingIP
	afterPut      *provision.FloatingIP
	afterPutSeq   []*provision.FloatingIP
	putResp       *provision.FloatingIP
	attachErr     error
	puts          int
	createVMs     int
	createFIPs    int
	getsAfterPut  int
	vmDetailCalls int
}

func (c *fipAttachTestCloud) GetVMDetail(ctx context.Context, id string) (*provision.VMDetail, error) {
	c.mu.Lock()
	c.vmDetailCalls++
	c.mu.Unlock()
	if c.vmDetail != nil {
		return c.vmDetail, nil
	}
	return c.mockCloudAPI.GetVMDetail(ctx, id)
}

func (c *fipAttachTestCloud) CreateVM(_ context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
	c.mu.Lock()
	c.createReq = req
	c.createCalled = true
	c.createVMs++
	id := c.vmID
	c.mu.Unlock()
	return &provision.VM{ID: id, Name: req.Name, Status: "creating"}, nil
}

func (c *fipAttachTestCloud) GetVM(_ context.Context, id string) (*provision.VM, error) {
	return &provision.VM{ID: id, Name: "evo-app", Status: "running"}, nil
}

func (c *fipAttachTestCloud) CreateFloatingIP(_ context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.createFIPs++
	cp := *c.fip
	if cp.Name == "" {
		cp.Name = req.Name
	}
	return &cp, nil
}

func (c *fipAttachTestCloud) GetFloatingIP(_ context.Context, _ string) (*provision.FloatingIP, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.puts > 0 {
		idx := c.getsAfterPut
		c.getsAfterPut++
		if len(c.afterPutSeq) > 0 {
			if idx >= len(c.afterPutSeq) {
				idx = len(c.afterPutSeq) - 1
			}
			cp := *c.afterPutSeq[idx]
			return &cp, nil
		}
		if c.afterPut != nil {
			cp := *c.afterPut
			return &cp, nil
		}
	}
	cp := *c.fip
	return &cp, nil
}

func (c *fipAttachTestCloud) AttachFloatingIP(_ context.Context, _, _, _, _ string) (*provision.FloatingIP, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.puts++
	if c.attachErr != nil {
		return nil, c.attachErr
	}
	if c.putResp != nil {
		cp := *c.putResp
		return &cp, nil
	}
	if c.afterPut != nil {
		cp := *c.afterPut
		return &cp, nil
	}
	cp := *c.fip
	return &cp, nil
}

// When PUT floating IP fails (HTTP 500) and the follow-up GET confirms the
// address is NOT bound to the VM, deploy must NOT announce "Public IP:" or
// enter SSH; it must stop with a partial error containing the VM UUID, billing
// warning, recovery commands, and ask-the-person guidance, while recording
// FloatingIPID for destroy.
func TestDeploy_FIPAttach500_UnconfirmedStopsBeforeSSH(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	const vmUUID = "00000000-0000-4000-8000-00000000e101"
	const fipUUID = "00000000-0000-4000-8000-00000000e102"

	for _, tc := range []struct {
		name string
		lang string
		mcp  bool
		ip   string
		want []string
		deny []string
	}{
		{
			name: "cli_en_known_ip",
			lang: i18n.EN,
			ip:   "192.0.2.10",
			want: []string{vmUUID, "billed", "evo vm get " + vmUUID, "evo vpc fips", "evo vpc fip-attach", "--vm " + vmUUID, "evo vm delete " + vmUUID, "evo destroy", "ask the person"},
			deny: []string{"vm_get", "list_floating_ips", "fip_attach", "destroy vm_id"},
		},
		{
			name: "cli_ru_known_ip",
			lang: i18n.RU,
			ip:   "192.0.2.10",
			want: []string{vmUUID, "оплачивается", "evo vm get " + vmUUID, "evo vpc fips", "evo vpc fip-attach", "--vm " + vmUUID, "evo vm delete " + vmUUID, "evo destroy", "спросите человека"},
			deny: []string{"vm_get", "list_floating_ips", "fip_attach", "destroy vm_id"},
		},
		{
			name: "cli_en_empty_ip",
			lang: i18n.EN,
			ip:   "",
			want: []string{vmUUID, "billed", "evo vm get " + vmUUID, "evo vpc fips", "evo vpc fip-attach", "--vm " + vmUUID, "evo vm delete " + vmUUID, "ask the person"},
			deny: []string{"vm_get", "list_floating_ips", "fip_attach", "destroy vm_id"},
		},
		{
			name: "mcp_known_ip",
			lang: i18n.EN,
			mcp:  true,
			ip:   "192.0.2.10",
			want: []string{vmUUID, "billed", "vm_get", "list_floating_ips", "fip_attach", "destroy vm_id " + vmUUID, "ask the person"},
			deny: []string{"evo vm get", "evo vpc fips", "evo vpc fip-attach", "evo vm delete", "evo destroy"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			i18n.SetLang(tc.lang)
			cloud := &fipAttachTestCloud{
				mockCloudAPI: &mockCloudAPI{},
				vmID:         vmUUID,
				fip:          &provision.FloatingIP{ID: fipUUID, IPAddress: tc.ip, State: "available"},
				attachErr:    clerrors.Wrap(clerrors.CodeAPIError, "API returned status 500", "", &provision.StatusError{Status: 500}),
			}
			dep := newMockDeployer()
			var out bytes.Buffer
			eng, dir := newTestEngine(t, cloud.mockCloudAPI, dep)
			eng.Cloud = cloud
			eng.Printer = output.NewWithWriter(&out, output.ModePlain, false)
			opts := newDeployOpts(t, dir)
			opts.MCP = tc.mcp

			err := eng.Deploy(context.Background(), opts)
			if err == nil {
				t.Fatalf("deploy succeeded after PUT 500; want partial error before SSH")
			}
			if cloud.puts != 1 {
				t.Fatalf("AttachFloatingIP calls = %d, want 1", cloud.puts)
			}
			if dep.connectCalled || dep.connectCalls != 0 {
				t.Fatalf("SSH was attempted (%d calls) after unconfirmed floating IP PUT 500", dep.connectCalls)
			}
			if strings.Contains(out.String(), "Public IP:") || strings.Contains(out.String(), "Внешний IP:") {
				t.Errorf("printed unconfirmed public IP:\n%s", out.String())
			}
			if strings.Contains(out.String(), "Deploying application") || strings.Contains(out.String(), "Развёртывание приложения") {
				t.Errorf("entered step 4 after unconfirmed floating IP:\n%s", out.String())
			}
			var ce *clerrors.CLIError
			if !stderrors.As(err, &ce) {
				t.Fatalf("err = %T %v, want *CLIError", err, err)
			}
			if ce.Code != clerrors.CodeAPIError || ce.Details["status"] != "partial" {
				t.Fatalf("code=%q details=%+v, want API_ERROR + status=partial", ce.Code, ce.Details)
			}
			combined := ce.Message + "\n" + ce.Hint
			for _, w := range tc.want {
				if !strings.Contains(combined, w) {
					t.Errorf("error+hint missing %q:\n%s", w, combined)
				}
			}
			for _, d := range tc.deny {
				if strings.Contains(combined, d) {
					t.Errorf("error+hint leaked %q:\n%s", d, combined)
				}
			}
			a := readActive(t, dir)
			if a == nil || a.VMID != vmUUID || a.FloatingIPID != fipUUID || a.VMIP != "" || a.Status != "provisioned" {
				t.Fatalf("state = %+v, want vm=%s fip=%s empty VMIP and status=provisioned", a, vmUUID, fipUUID)
			}
		})
	}
}

// When PUT floating IP returns HTTP 500, but the follow-up GET confirms the
// address is actually in_use and bound to the target VM, deploy continues and
// succeeds.
func TestDeploy_FIPAttach500_ConfirmedOnVMContinues(t *testing.T) {
	const vmUUID = "00000000-0000-4000-8000-00000000e201"
	const fipUUID = "00000000-0000-4000-8000-00000000e202"

	cloud := &fipAttachTestCloud{
		mockCloudAPI: &mockCloudAPI{},
		vmID:         vmUUID,
		fip:          &provision.FloatingIP{ID: fipUUID, IPAddress: "192.0.2.10", State: "available"},
		afterPut: &provision.FloatingIP{
			ID:        fipUUID,
			IPAddress: "192.0.2.10",
			State:     "in_use",
			VM:        json.RawMessage(`{"id":"` + vmUUID + `"}`),
		},
		attachErr: clerrors.Wrap(clerrors.CodeAPIError, "API returned status 500", "", &provision.StatusError{Status: 500}),
	}
	dep := newMockDeployer()
	eng, dir := newTestEngine(t, cloud.mockCloudAPI, dep)
	eng.Cloud = cloud

	if err := eng.Deploy(context.Background(), newDeployOpts(t, dir)); err != nil {
		t.Fatalf("deploy should continue when follow-up GET confirms FIP is bound to VM: %v", err)
	}
	if cloud.puts != 1 {
		t.Fatalf("AttachFloatingIP calls = %d, want 1", cloud.puts)
	}
	if !dep.connectCalled {
		t.Fatalf("expected SSH deploy to proceed after confirmed attachment")
	}
	a := readActive(t, dir)
	if a == nil || a.VMIP != "192.0.2.10" || a.FloatingIPID != fipUUID || a.Status != "running" {
		t.Fatalf("state = %+v, want running with confirmed IP 192.0.2.10", a)
	}
}

// Resumed deploy (e.g. MCP call after budget expired while waiting for boot FIP)
// must check/attach the recorded FIP via PUT instead of jumping straight to SSH
// with an unconfirmed address.
func TestDeploy_FIPAttach500_ResumedFromProvisionedStopsBeforeSSH(t *testing.T) {
	const vmUUID = "00000000-0000-4000-8000-00000000e301"
	const fipUUID = "00000000-0000-4000-8000-00000000e302"

	cloud := &fipAttachTestCloud{
		mockCloudAPI: &mockCloudAPI{},
		vmID:         vmUUID,
		fip:          &provision.FloatingIP{ID: fipUUID, IPAddress: "192.0.2.10", State: "available"},
		attachErr:    clerrors.Wrap(clerrors.CodeAPIError, "API returned status 500", "", &provision.StatusError{Status: 500}),
	}
	dep := newMockDeployer()
	eng, dir := newTestEngine(t, cloud.mockCloudAPI, dep)
	eng.Cloud = cloud
	sf := &state.File{Version: 1}
	sf.UpsertDeployment(state.DeploymentRecord{
		ID:           vmUUID,
		VMID:         vmUUID,
		FloatingIPID: fipUUID,
		ProjectID:    eng.Config.ProjectID,
		Region:       testZoneID,
		SSHUser:      "user1",
		Status:       "provisioned",
		ComposeHash:  "old",
	})
	if err := state.Write(state.DefaultPath(dir), sf); err != nil {
		t.Fatal(err)
	}

	opts := newDeployOpts(t, dir)
	opts.MCP = true
	err := eng.Deploy(context.Background(), opts)
	if err == nil {
		t.Fatalf("resumed deploy succeeded despite PUT 500")
	}
	if cloud.puts != 1 {
		t.Fatalf("AttachFloatingIP calls = %d, want 1", cloud.puts)
	}
	if dep.connectCalled {
		t.Fatalf("SSH must not be attempted on resumed deploy when PUT fails")
	}
	var ce *clerrors.CLIError
	if !stderrors.As(err, &ce) || ce.Code != clerrors.CodeAPIError || ce.Details["status"] != "partial" {
		t.Fatalf("err = %v, want API_ERROR + status=partial", err)
	}
	for _, want := range []string{vmUUID, "billed", "vm_get", "list_floating_ips", "fip_attach", "destroy vm_id " + vmUUID, "ask the person"} {
		if !strings.Contains(ce.Message+"\n"+ce.Hint, want) {
			t.Errorf("resumed MCP error missing %q:\n%s\n%s", want, ce.Message, ce.Hint)
		}
	}
}

// An incomplete floating IP card (state=in_use, no vm or interface binding)
// must NOT be treated as confirmed in waitBootFIP or after PUT: deploy stops
// before SSH with API_ERROR, status=partial, empty VMIP, and keeps FloatingIPID.
func TestDeploy_WaitBootFIP_IncompleteCardWithoutBindingStopsBeforeSSH(t *testing.T) {
	const vmUUID = "00000000-0000-4000-8000-00000000e401"
	const fipUUID = "00000000-0000-4000-8000-00000000e402"

	cloud := &fipAttachTestCloud{
		mockCloudAPI: &mockCloudAPI{},
		vmID:         vmUUID,
		fip:          &provision.FloatingIP{ID: fipUUID, IPAddress: "192.0.2.14", State: "in_use"},
		putResp:      &provision.FloatingIP{ID: fipUUID, IPAddress: "192.0.2.14", State: "in_use"},
	}
	dep := newMockDeployer()
	eng, dir := newTestEngine(t, cloud.mockCloudAPI, dep)
	eng.Cloud = cloud

	err := eng.Deploy(context.Background(), newDeployOpts(t, dir))
	if err == nil {
		t.Fatalf("deploy succeeded on incomplete floating IP card without vm/interface binding")
	}
	if dep.connectCalled {
		t.Fatalf("SSH must not be attempted when floating IP binding is unconfirmed")
	}
	var ce *clerrors.CLIError
	if !stderrors.As(err, &ce) || ce.Code != clerrors.CodeAPIError || ce.Details["status"] != "partial" {
		t.Fatalf("err = %v, want API_ERROR + status=partial", err)
	}
	if clerrors.ExitCode(err) != clerrors.ExitAPI {
		t.Fatalf("exit code = %d, want %d", clerrors.ExitCode(err), clerrors.ExitAPI)
	}
	a := readActive(t, dir)
	if a == nil || a.VMID != vmUUID || a.FloatingIPID != fipUUID || a.VMIP != "" || a.Status != "provisioned" {
		t.Fatalf("state = %+v, want vm=%s fip=%s empty VMIP and status=provisioned", a, vmUUID, fipUUID)
	}
}

// Empty 204-style PUT response triggers bounded control reads; when a control
// read confirms binding to the VM's primary interface, deploy proceeds to SSH.
func TestDeploy_AttachFloatingIP_EmptyPUTResponseConfirmedOnControlReadContinues(t *testing.T) {
	const vmUUID = "00000000-0000-4000-8000-00000000e501"
	const fipUUID = "00000000-0000-4000-8000-00000000e502"

	cloud := &fipAttachTestCloud{
		mockCloudAPI: &mockCloudAPI{},
		vmID:         vmUUID,
		fip:          &provision.FloatingIP{ID: fipUUID, IPAddress: "192.0.2.15", State: "available"},
		putResp:      &provision.FloatingIP{ID: fipUUID}, // simulates 204 / empty PUT body
		afterPutSeq: []*provision.FloatingIP{
			{ID: fipUUID, IPAddress: "192.0.2.15", State: "attaching"},
			{ID: fipUUID, IPAddress: "192.0.2.15", State: "in_use", Interface: json.RawMessage(`{"id":"iface-1"}`)},
		},
	}
	dep := newMockDeployer()
	eng, dir := newTestEngine(t, cloud.mockCloudAPI, dep)
	eng.Cloud = cloud

	if err := eng.Deploy(context.Background(), newDeployOpts(t, dir)); err != nil {
		t.Fatalf("deploy failed despite control read confirming attachment: %v", err)
	}
	if cloud.puts != 1 || cloud.getsAfterPut != 2 {
		t.Fatalf("puts=%d getsAfterPut=%d, want puts=1 getsAfterPut=2", cloud.puts, cloud.getsAfterPut)
	}
	if !dep.connectCalled {
		t.Fatalf("expected SSH deploy after confirmed control read")
	}
	a := readActive(t, dir)
	if a == nil || a.VMIP != "192.0.2.15" || a.FloatingIPID != fipUUID || a.Status != "running" {
		t.Fatalf("state = %+v, want running with confirmed IP 192.0.2.15", a)
	}
}

// Empty 204-style PUT response whose bounded control reads never confirm
// binding must stop before SSH, keep FloatingIPID, and leave VMIP empty.
func TestDeploy_AttachFloatingIP_EmptyPUTResponseNeverConfirmedStopsBeforeSSH(t *testing.T) {
	const vmUUID = "00000000-0000-4000-8000-00000000e601"
	const fipUUID = "00000000-0000-4000-8000-00000000e602"

	cloud := &fipAttachTestCloud{
		mockCloudAPI: &mockCloudAPI{},
		vmID:         vmUUID,
		fip:          &provision.FloatingIP{ID: fipUUID, IPAddress: "192.0.2.16", State: "available"},
		putResp:      &provision.FloatingIP{ID: fipUUID}, // 204 / empty PUT body
		afterPut:     &provision.FloatingIP{ID: fipUUID, IPAddress: "192.0.2.16", State: "attaching"},
	}
	dep := newMockDeployer()
	eng, dir := newTestEngine(t, cloud.mockCloudAPI, dep)
	eng.Cloud = cloud

	err := eng.Deploy(context.Background(), newDeployOpts(t, dir))
	if err == nil {
		t.Fatalf("deploy succeeded despite unconfirmed empty PUT response")
	}
	if cloud.puts != 1 || cloud.getsAfterPut != 3 {
		t.Fatalf("puts=%d getsAfterPut=%d, want puts=1 bounded getsAfterPut=3", cloud.puts, cloud.getsAfterPut)
	}
	if dep.connectCalled {
		t.Fatalf("SSH must not be attempted when empty PUT response is not confirmed")
	}
	var ce *clerrors.CLIError
	if !stderrors.As(err, &ce) || ce.Code != clerrors.CodeAPIError || ce.Details["status"] != "partial" {
		t.Fatalf("err = %v, want API_ERROR + status=partial", err)
	}
	a := readActive(t, dir)
	if a == nil || a.FloatingIPID != fipUUID || a.VMIP != "" || a.Status != "provisioned" {
		t.Fatalf("state = %+v, want saved FloatingIPID, empty VMIP, status=provisioned", a)
	}
}

// recoverFloatingIP must reject an incomplete card (no vm/interface), a
// floating IP bound to another VM, and conflicting interface floating IP IDs
// without reserving a second address (D107).
func TestDeploy_RecoverFloatingIP_UnconfirmedAndForeignOwnerStopWithoutSecondFIP(t *testing.T) {
	const vmUUID = "00000000-0000-4000-8000-00000000e701"
	const otherVM = "00000000-0000-4000-8000-00000000e799"
	const fipUUID = "00000000-0000-4000-8000-00000000e702"
	const otherFIP = "00000000-0000-4000-8000-00000000e798"

	for _, tc := range []struct {
		name     string
		vmIP     string
		fip      *provision.FloatingIP
		vmDetail *provision.VMDetail
		wantPuts int
	}{
		{
			name:     "incomplete_card_no_binding",
			fip:      &provision.FloatingIP{ID: fipUUID, IPAddress: "192.0.2.17", State: "in_use"},
			wantPuts: 0,
		},
		{
			name: "bound_to_other_vm",
			fip: &provision.FloatingIP{
				ID:        fipUUID,
				IPAddress: "192.0.2.17",
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + otherVM + `"}`),
			},
			wantPuts: 0,
		},
		{
			name: "primary_interface_conflicting_flat_and_nested_fip_ids",
			fip: &provision.FloatingIP{
				ID:        fipUUID,
				IPAddress: "192.0.2.17",
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + vmUUID + `"}`),
				Interface: json.RawMessage(`{"id":"iface-1"}`),
			},
			vmDetail: &provision.VMDetail{
				ID:    vmUUID,
				Name:  "evo-app",
				State: "running",
				Interfaces: []provision.VMInterface{{
					ID:           "iface-1",
					Primary:      true,
					State:        "created",
					FloatingIPID: fipUUID,
					FloatingIP:   &provision.IfaceFloatingIP{ID: otherFIP, IPAddress: "192.0.2.17", State: "in_use"},
				}},
			},
			wantPuts: 0,
		},
		{
			name: "primary_interface_unexpected_fip_id",
			fip: &provision.FloatingIP{
				ID:        fipUUID,
				IPAddress: "192.0.2.17",
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + vmUUID + `"}`),
				Interface: json.RawMessage(`{"id":"iface-1"}`),
			},
			vmDetail: &provision.VMDetail{
				ID:    vmUUID,
				Name:  "evo-app",
				State: "running",
				Interfaces: []provision.VMInterface{{
					ID:         "iface-1",
					Primary:    true,
					State:      "created",
					FloatingIP: &provision.IfaceFloatingIP{ID: otherFIP, IPAddress: "192.0.2.99", State: "in_use"},
				}},
			},
			wantPuts: 0,
		},
		{
			name: "filled_vmip_conflicting_flat_and_nested_fip_ids",
			vmIP: "192.0.2.17",
			fip: &provision.FloatingIP{
				ID:        fipUUID,
				IPAddress: "192.0.2.17",
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + vmUUID + `"}`),
				Interface: json.RawMessage(`{"id":"iface-1"}`),
			},
			vmDetail: &provision.VMDetail{
				ID:    vmUUID,
				Name:  "evo-app",
				State: "running",
				Interfaces: []provision.VMInterface{{
					ID:           "iface-1",
					Primary:      true,
					State:        "created",
					FloatingIPID: fipUUID,
					FloatingIP:   &provision.IfaceFloatingIP{ID: otherFIP, IPAddress: "192.0.2.17", State: "in_use"},
				}},
			},
			wantPuts: 0,
		},
		{
			name: "filled_vmip_unexpected_fip_id",
			vmIP: "192.0.2.17",
			fip: &provision.FloatingIP{
				ID:        fipUUID,
				IPAddress: "192.0.2.17",
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + vmUUID + `"}`),
				Interface: json.RawMessage(`{"id":"iface-1"}`),
			},
			vmDetail: &provision.VMDetail{
				ID:    vmUUID,
				Name:  "evo-app",
				State: "running",
				Interfaces: []provision.VMInterface{{
					ID:         "iface-1",
					Primary:    true,
					State:      "created",
					FloatingIP: &provision.IfaceFloatingIP{ID: otherFIP, IPAddress: "192.0.2.99", State: "in_use"},
				}},
			},
			wantPuts: 0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cloud := &fipAttachTestCloud{
				mockCloudAPI: &mockCloudAPI{},
				vmID:         vmUUID,
				vmDetail:     tc.vmDetail,
				fip:          tc.fip,
				putResp:      &provision.FloatingIP{ID: fipUUID},
			}
			dep := newMockDeployer()
			eng, dir := newTestEngine(t, cloud.mockCloudAPI, dep)
			eng.Cloud = cloud
			tcp22Probes := 0
			eng.SSHDial = func(context.Context, string) error {
				tcp22Probes++
				return nil
			}
			sf := &state.File{Version: 1}
			sf.UpsertDeployment(state.DeploymentRecord{
				ID:           vmUUID,
				VMID:         vmUUID,
				VMIP:         tc.vmIP,
				FloatingIPID: fipUUID,
				ProjectID:    eng.Config.ProjectID,
				Region:       testZoneID,
				SSHUser:      "user1",
				Status:       "provisioned",
				ComposeHash:  "old",
			})
			if err := state.Write(state.DefaultPath(dir), sf); err != nil {
				t.Fatal(err)
			}

			err := eng.Deploy(context.Background(), newDeployOpts(t, dir))
			if err == nil {
				t.Fatalf("deploy succeeded on %s", tc.name)
			}
			if tc.vmDetail != nil && cloud.vmDetailCalls < 1 {
				t.Fatalf("GetVMDetail calls = %d, want >= 1", cloud.vmDetailCalls)
			}
			if tcp22Probes != 0 {
				t.Fatalf("TCP 22 probe calls = %d, want 0 (must stop before SSH reachability probe)", tcp22Probes)
			}
			if cloud.createFIPs != 0 {
				t.Fatalf("CreateFloatingIP calls = %d, want 0 (must not reserve a second FIP)", cloud.createFIPs)
			}
			if cloud.puts != tc.wantPuts {
				t.Fatalf("AttachFloatingIP calls = %d, want %d", cloud.puts, tc.wantPuts)
			}
			if dep.connectCalled {
				t.Fatalf("SSH must not be attempted on %s", tc.name)
			}
			var ce *clerrors.CLIError
			if !stderrors.As(err, &ce) || ce.Code != clerrors.CodeAPIError || ce.Details["status"] != "partial" {
				t.Fatalf("err = %v, want API_ERROR + status=partial", err)
			}
			if gotExit := clerrors.ExitCode(err); gotExit != clerrors.ExitAPI {
				t.Fatalf("exit code = %d, want %d (API_ERROR)", gotExit, clerrors.ExitAPI)
			}
			a := readActive(t, dir)
			if a == nil || a.FloatingIPID != fipUUID || a.Status != "provisioned" {
				t.Fatalf("state = %+v, want preserved FloatingIPID=%s, status=provisioned", a, fipUUID)
			}
			if tc.vmIP == "" && a.VMIP != "" {
				t.Fatalf("state.VMIP = %q, want empty", a.VMIP)
			}
		})
	}
}

// Re-running deploy after an unconfirmed PUT once the cloud confirms the
// recorded floating IP on the VM must reuse both the VM and the recorded FIP
// without reserving a second address or sending another PUT.
func TestDeploy_FIPUnconfirmed_RerunAfterCloudConfirmsReusesSameFIP(t *testing.T) {
	const vmUUID = "00000000-0000-4000-8000-00000000e801"
	const fipUUID = "00000000-0000-4000-8000-00000000e802"

	cloud := &fipAttachTestCloud{
		mockCloudAPI: &mockCloudAPI{},
		vmID:         vmUUID,
		fip:          &provision.FloatingIP{ID: fipUUID, IPAddress: "192.0.2.18", State: "available"},
		putResp:      &provision.FloatingIP{ID: fipUUID},
		afterPut:     &provision.FloatingIP{ID: fipUUID, IPAddress: "192.0.2.18", State: "attaching"},
	}
	dep := newMockDeployer()
	eng, dir := newTestEngine(t, cloud.mockCloudAPI, dep)
	eng.Cloud = cloud
	opts := newDeployOpts(t, dir)

	// First run: PUT response is empty and control reads remain unconfirmed.
	if err := eng.Deploy(context.Background(), opts); err == nil {
		t.Fatalf("first deploy succeeded despite unconfirmed attachment")
	}
	if dep.connectCalled {
		t.Fatalf("SSH must not run on first unconfirmed deploy")
	}
	if cloud.createVMs != 1 || cloud.createFIPs != 1 || cloud.puts != 1 {
		t.Fatalf("after first run: createVMs=%d createFIPs=%d puts=%d, want 1/1/1", cloud.createVMs, cloud.createFIPs, cloud.puts)
	}

	// Cloud now confirms the same floating IP is in_use and bound to vmUUID.
	cloud.mu.Lock()
	cloud.afterPut = &provision.FloatingIP{
		ID:        fipUUID,
		IPAddress: "192.0.2.18",
		State:     "in_use",
		VM:        json.RawMessage(`{"id":"` + vmUUID + `"}`),
	}
	cloud.mu.Unlock()

	// Second run: adopts the recorded VM and confirmed FIP without new creates.
	if err := eng.Deploy(context.Background(), opts); err != nil {
		t.Fatalf("second deploy failed after cloud confirmed FIP: %v", err)
	}
	if cloud.createVMs != 1 || cloud.createFIPs != 1 || cloud.puts != 1 {
		t.Fatalf("after rerun: createVMs=%d createFIPs=%d puts=%d, want 1/1/1", cloud.createVMs, cloud.createFIPs, cloud.puts)
	}
	if !dep.connectCalled {
		t.Fatalf("expected SSH deploy to complete on rerun")
	}
	a := readActive(t, dir)
	if a == nil || a.VMID != vmUUID || a.FloatingIPID != fipUUID || a.VMIP != "192.0.2.18" || a.Status != "running" {
		t.Fatalf("state after rerun = %+v, want running with vm=%s fip=%s ip=192.0.2.18", a, vmUUID, fipUUID)
	}
}

// Late FIP reservation (after boot FIP refusal) and recovery without a recorded
// FloatingIPID must require confirmed binding to the target VM or its primary
// interface in an active/in_use state. Both in_use without vm/interface and
// attaching throughout all polls must stop before SSH with API_ERROR (exit 5),
// status=partial, saved FloatingIPID, and empty VMIP.
func TestDeploy_LateFIP_UnconfirmedOrAttachingStopsBeforeSSH(t *testing.T) {
	const (
		vmUUID  = "00000000-0000-4000-8000-00000000f101"
		fipUUID = "00000000-0000-4000-8000-00000000f102"
	)

	cases := []struct {
		name     string
		resumed  bool
		lateCard *provision.FloatingIP
	}{
		{
			name:     "late_in_use_without_binding",
			lateCard: &provision.FloatingIP{ID: fipUUID, IPAddress: "192.0.2.21", State: "in_use"},
		},
		{
			name:     "late_attaching_all_polls",
			lateCard: &provision.FloatingIP{ID: fipUUID, IPAddress: "192.0.2.22", State: "attaching", VM: json.RawMessage(`{"id":"` + vmUUID + `"}`)},
		},
		{
			name:     "recover_without_fip_id_in_use_without_binding",
			resumed:  true,
			lateCard: &provision.FloatingIP{ID: fipUUID, IPAddress: "192.0.2.23", State: "in_use"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls fipCalls
			cloud := &mockCloudAPI{
				createVMFn: func(_ context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
					return &provision.VM{ID: vmUUID, Name: req.Name, Status: "creating"}, nil
				},
				getVMFn: func(_ context.Context, id string) (*provision.VM, error) {
					return &provision.VM{ID: id, Name: "evo-app", Status: "running"}, nil
				},
				createFloatingIPFn: func(_ context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
					n := calls.record(req)
					if !tc.resumed && n == 1 {
						return nil, clerrors.Wrap(clerrors.CodeAPIError, "bad request", "", &provision.StatusError{Status: 400, Body: "bad"})
					}
					cp := *tc.lateCard
					return &cp, nil
				},
				getFloatingIPFn: func(_ context.Context, _ string) (*provision.FloatingIP, error) {
					cp := *tc.lateCard
					return &cp, nil
				},
			}
			dep := newMockDeployer()
			var out bytes.Buffer
			eng, dir := newTestEngine(t, cloud, dep)
			eng.Printer = output.NewWithWriter(&out, output.ModePlain, false)

			if tc.resumed {
				sf := &state.File{Version: 1}
				sf.UpsertDeployment(state.DeploymentRecord{
					ID:          vmUUID,
					VMID:        vmUUID,
					ProjectID:   eng.Config.ProjectID,
					Region:      testZoneID,
					SSHUser:     "user1",
					Status:      "provisioned",
					ComposeHash: "old",
				})
				if err := state.Write(state.DefaultPath(dir), sf); err != nil {
					t.Fatal(err)
				}
			}

			err := eng.Deploy(context.Background(), newDeployOpts(t, dir))
			if err == nil {
				t.Fatalf("%s: deploy succeeded despite unconfirmed late floating IP", tc.name)
			}
			if dep.connectCalled {
				t.Fatalf("%s: SSH must not be attempted before floating IP confirmation", tc.name)
			}
			if strings.Contains(out.String(), "Public IP:") || strings.Contains(out.String(), "Внешний IP:") {
				t.Errorf("%s: printed unconfirmed public IP:\n%s", tc.name, out.String())
			}
			var ce *clerrors.CLIError
			if !stderrors.As(err, &ce) || ce.Code != clerrors.CodeAPIError || ce.Details["status"] != "partial" {
				t.Fatalf("%s: err = %v, want API_ERROR + status=partial", tc.name, err)
			}
			if clerrors.ExitCode(err) != clerrors.ExitAPI {
				t.Fatalf("%s: exit code = %d, want %d", tc.name, clerrors.ExitCode(err), clerrors.ExitAPI)
			}
			if ce.Details["floating_ip_id"] != fipUUID {
				t.Errorf("%s: details.floating_ip_id = %v, want %s", tc.name, ce.Details["floating_ip_id"], fipUUID)
			}
			a := readActive(t, dir)
			if a == nil || a.VMID != vmUUID || a.FloatingIPID != fipUUID || a.VMIP != "" || a.Status != "provisioned" {
				t.Fatalf("%s: state = %+v, want vm=%s fip=%s empty VMIP status=provisioned", tc.name, a, vmUUID, fipUUID)
			}
		})
	}
}

// Positive late FIP confirmation (bound to VM or to its primary interface) and
// rerun after an unconfirmed late FIP confirming the saved FloatingIPID is
// reused without reserving a second address.
func TestDeploy_LateFIP_ConfirmedOnVMOrInterfaceAndRerunReusesFIP(t *testing.T) {
	const (
		vmUUID  = "00000000-0000-4000-8000-00000000f201"
		fipUUID = "00000000-0000-4000-8000-00000000f202"
	)

	for _, tc := range []struct {
		name  string
		bound func(req provision.CreateFloatingIPRequest) *provision.FloatingIP
	}{
		{
			name: "bound_to_vm",
			bound: func(_ provision.CreateFloatingIPRequest) *provision.FloatingIP {
				return &provision.FloatingIP{
					ID:        fipUUID,
					IPAddress: "192.0.2.24",
					State:     "in_use",
					VM:        json.RawMessage(`{"id":"` + vmUUID + `"}`),
				}
			},
		},
		{
			name: "bound_to_primary_interface",
			bound: func(req provision.CreateFloatingIPRequest) *provision.FloatingIP {
				return &provision.FloatingIP{
					ID:        fipUUID,
					IPAddress: "192.0.2.25",
					State:     "active",
					Interface: json.RawMessage(`{"id":"` + req.InterfaceID + `"}`),
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls fipCalls
			var mu sync.Mutex
			confirmed := false
			var lastReq provision.CreateFloatingIPRequest

			cloud := &mockCloudAPI{
				createVMFn: func(_ context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
					return &provision.VM{ID: vmUUID, Name: req.Name, Status: "creating"}, nil
				},
				getVMFn: func(_ context.Context, id string) (*provision.VM, error) {
					return &provision.VM{ID: id, Name: "evo-app", Status: "running"}, nil
				},
				createFloatingIPFn: func(_ context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
					n := calls.record(req)
					if n == 1 {
						return nil, clerrors.Wrap(clerrors.CodeAPIError, "bad request", "", &provision.StatusError{Status: 400, Body: "bad"})
					}
					mu.Lock()
					lastReq = req
					mu.Unlock()
					return &provision.FloatingIP{ID: fipUUID, IPAddress: tc.bound(req).IPAddress, State: "attaching"}, nil
				},
				getFloatingIPFn: func(_ context.Context, _ string) (*provision.FloatingIP, error) {
					mu.Lock()
					ok := confirmed
					req := lastReq
					mu.Unlock()
					if ok {
						return tc.bound(req), nil
					}
					return &provision.FloatingIP{ID: fipUUID, IPAddress: tc.bound(req).IPAddress, State: "attaching"}, nil
				},
			}
			dep := newMockDeployer()
			eng, dir := newTestEngine(t, cloud, dep)
			opts := newDeployOpts(t, dir)

			// First run: late FIP stays attaching -> stops before SSH, keeps FloatingIPID.
			err := eng.Deploy(context.Background(), opts)
			if err == nil || clerrors.Reason(err) != clerrors.CodeAPIError || clerrors.ExitCode(err) != clerrors.ExitAPI {
				t.Fatalf("first run err = %v, want API_ERROR exit 5", err)
			}
			if dep.connectCalled {
				t.Fatalf("SSH must not run while late FIP is unconfirmed")
			}
			if len(calls.reqs) != 2 {
				t.Fatalf("CreateFloatingIP calls = %d, want 2 (1 refused boot + 1 late)", len(calls.reqs))
			}

			// Cloud confirms binding to VM / primary interface.
			mu.Lock()
			confirmed = true
			mu.Unlock()

			// Second run: reuses recorded FloatingIPID without reserving another FIP.
			if err := eng.Deploy(context.Background(), opts); err != nil {
				t.Fatalf("rerun failed after cloud confirmed late FIP: %v", err)
			}
			if len(calls.reqs) != 2 {
				t.Fatalf("CreateFloatingIP calls after rerun = %d, want 2 (no second FIP reserved)", len(calls.reqs))
			}
			if !dep.connectCalled {
				t.Fatalf("expected SSH deploy on rerun")
			}
			a := readActive(t, dir)
			if a == nil || a.VMID != vmUUID || a.FloatingIPID != fipUUID || a.VMIP == "" || a.Status != "running" {
				t.Fatalf("state after rerun = %+v, want running with confirmed IP", a)
			}
		})
	}
}

// PUT verification must reject empty state, mismatched FIP ID, and foreign VM
// IDs even when the target VM UUID appears in another text field; while
// accepting full confirmed PUT cards and incomplete PUT cards confirmed via
// bounded control GET reads.
func TestDeploy_AttachFloatingIP_IncompleteOrContradictoryPUT(t *testing.T) {
	const (
		vmUUID   = "00000000-0000-4000-8000-00000000f301"
		otherVM  = "00000000-0000-4000-8000-00000000f399"
		fipUUID  = "00000000-0000-4000-8000-00000000f302"
		otherFIP = "00000000-0000-4000-8000-00000000f398"
	)

	t.Run("negative_empty_state_with_target_vm", func(t *testing.T) {
		card := &provision.FloatingIP{
			ID:        fipUUID,
			IPAddress: "192.0.2.31",
			State:     "",
			VM:        json.RawMessage(`{"id":"` + vmUUID + `"}`),
		}
		cloud := &fipAttachTestCloud{
			mockCloudAPI: &mockCloudAPI{},
			vmID:         vmUUID,
			fip:          &provision.FloatingIP{ID: fipUUID, IPAddress: "192.0.2.31", State: "available"},
			putResp:      card,
			afterPut:     card,
		}
		dep := newMockDeployer()
		eng, dir := newTestEngine(t, cloud.mockCloudAPI, dep)
		eng.Cloud = cloud

		err := eng.Deploy(context.Background(), newDeployOpts(t, dir))
		if err == nil {
			t.Fatalf("deploy succeeded despite empty FIP state")
		}
		if dep.connectCalled {
			t.Fatalf("SSH must not run when FIP state is empty")
		}
		if cloud.getsAfterPut != 3 {
			t.Fatalf("getsAfterPut = %d, want 3 bounded control reads", cloud.getsAfterPut)
		}
		var ce *clerrors.CLIError
		if !stderrors.As(err, &ce) || ce.Code != clerrors.CodeAPIError || ce.Details["status"] != "partial" || clerrors.ExitCode(err) != clerrors.ExitAPI {
			t.Fatalf("err = %v, want API_ERROR exit 5 + status=partial", err)
		}
		a := readActive(t, dir)
		if a == nil || a.FloatingIPID != fipUUID || a.VMIP != "" || a.Status != "provisioned" {
			t.Fatalf("state = %+v, want saved FloatingIPID with empty VMIP", a)
		}
	})

	t.Run("negative_mismatched_fip_id", func(t *testing.T) {
		cloud := &fipAttachTestCloud{
			mockCloudAPI: &mockCloudAPI{},
			vmID:         vmUUID,
			fip:          &provision.FloatingIP{ID: fipUUID, IPAddress: "192.0.2.32", State: "available"},
			putResp: &provision.FloatingIP{
				ID:        otherFIP,
				IPAddress: "192.0.2.32",
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + vmUUID + `"}`),
			},
		}
		dep := newMockDeployer()
		eng, dir := newTestEngine(t, cloud.mockCloudAPI, dep)
		eng.Cloud = cloud

		err := eng.Deploy(context.Background(), newDeployOpts(t, dir))
		if err == nil {
			t.Fatalf("deploy succeeded despite mismatched floating IP ID in PUT response")
		}
		if dep.connectCalled {
			t.Fatalf("SSH must not run on mismatched FIP ID")
		}
		if cloud.getsAfterPut != 0 {
			t.Fatalf("getsAfterPut = %d, want 0 (contradiction stops immediately)", cloud.getsAfterPut)
		}
		var ce *clerrors.CLIError
		if !stderrors.As(err, &ce) || ce.Code != clerrors.CodeAPIError || ce.Details["status"] != "partial" || clerrors.ExitCode(err) != clerrors.ExitAPI {
			t.Fatalf("err = %v, want API_ERROR exit 5 + status=partial", err)
		}
		a := readActive(t, dir)
		if a == nil || a.FloatingIPID != fipUUID || a.VMIP != "" || a.Status != "provisioned" {
			t.Fatalf("state = %+v, want saved original FloatingIPID %s with empty VMIP", a, fipUUID)
		}
	})

	t.Run("negative_foreign_vm_id_with_target_uuid_in_name_field", func(t *testing.T) {
		cloud := &fipAttachTestCloud{
			mockCloudAPI: &mockCloudAPI{},
			vmID:         vmUUID,
			fip:          &provision.FloatingIP{ID: fipUUID, IPAddress: "192.0.2.33", State: "available"},
			putResp: &provision.FloatingIP{
				ID:        fipUUID,
				IPAddress: "192.0.2.33",
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + otherVM + `","name":"` + vmUUID + `"}`),
			},
		}
		dep := newMockDeployer()
		eng, dir := newTestEngine(t, cloud.mockCloudAPI, dep)
		eng.Cloud = cloud

		err := eng.Deploy(context.Background(), newDeployOpts(t, dir))
		if err == nil {
			t.Fatalf("deploy succeeded when real vm.id belonged to another VM")
		}
		if dep.connectCalled {
			t.Fatalf("SSH must not run when real vm.id belongs to another VM")
		}
		if cloud.getsAfterPut != 0 {
			t.Fatalf("getsAfterPut = %d, want 0 (contradiction stops immediately)", cloud.getsAfterPut)
		}
		var ce *clerrors.CLIError
		if !stderrors.As(err, &ce) || ce.Code != clerrors.CodeAPIError || ce.Details["status"] != "partial" || clerrors.ExitCode(err) != clerrors.ExitAPI {
			t.Fatalf("err = %v, want API_ERROR exit 5 + status=partial", err)
		}
	})

	t.Run("positive_full_card_on_put", func(t *testing.T) {
		cloud := &fipAttachTestCloud{
			mockCloudAPI: &mockCloudAPI{},
			vmID:         vmUUID,
			fip:          &provision.FloatingIP{ID: fipUUID, IPAddress: "192.0.2.34", State: "available"},
			putResp: &provision.FloatingIP{
				ID:        fipUUID,
				IPAddress: "192.0.2.34",
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + vmUUID + `"}`),
			},
		}
		dep := newMockDeployer()
		eng, dir := newTestEngine(t, cloud.mockCloudAPI, dep)
		eng.Cloud = cloud

		if err := eng.Deploy(context.Background(), newDeployOpts(t, dir)); err != nil {
			t.Fatalf("deploy failed on full confirmed PUT card: %v", err)
		}
		if cloud.getsAfterPut != 0 {
			t.Fatalf("getsAfterPut = %d, want 0 when PUT already returned complete confirmed card", cloud.getsAfterPut)
		}
		if !dep.connectCalled {
			t.Fatalf("expected SSH deploy on complete confirmed PUT card")
		}
	})

	t.Run("positive_incomplete_put_confirmed_by_control_get", func(t *testing.T) {
		cloud := &fipAttachTestCloud{
			mockCloudAPI: &mockCloudAPI{},
			vmID:         vmUUID,
			fip:          &provision.FloatingIP{ID: fipUUID, IPAddress: "192.0.2.35", State: "available"},
			putResp: &provision.FloatingIP{
				ID:        "", // omitted ID and empty state in PUT response
				IPAddress: "192.0.2.35",
				State:     "",
				VM:        json.RawMessage(`{"id":"` + vmUUID + `"}`),
			},
			afterPut: &provision.FloatingIP{
				ID:        fipUUID,
				IPAddress: "192.0.2.35",
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + vmUUID + `"}`),
			},
		}
		dep := newMockDeployer()
		eng, dir := newTestEngine(t, cloud.mockCloudAPI, dep)
		eng.Cloud = cloud

		if err := eng.Deploy(context.Background(), newDeployOpts(t, dir)); err != nil {
			t.Fatalf("deploy failed despite control GET confirming incomplete PUT: %v", err)
		}
		if cloud.getsAfterPut != 1 {
			t.Fatalf("getsAfterPut = %d, want 1 control GET read", cloud.getsAfterPut)
		}
		if !dep.connectCalled {
			t.Fatalf("expected SSH deploy after control GET confirmation")
		}
	})
}

// Contradictory structured owner fields (vm.id vs interface.vm_id /
// interface.vm.id) or a mismatched interface.id must immediately stop deploy
// before SSH across boot, PUT, and recovery paths with API_ERROR (exit 5),
// status=partial, saved FloatingIPID, and empty VMIP.
func TestDeploy_ConflictingOwnerFieldsAndMismatchedInterfaceStopBeforeSSH(t *testing.T) {
	const (
		vmUUID     = "00000000-0000-4000-8000-00000000c101"
		otherVM    = "00000000-0000-4000-8000-00000000c199"
		fipUUID    = "00000000-0000-4000-8000-00000000c102"
		otherIface = "iface-other"
	)

	conflictCards := []struct {
		name string
		card *provision.FloatingIP
	}{
		{
			name: "vm_id_vs_interface_vm_id",
			card: &provision.FloatingIP{
				ID:        fipUUID,
				IPAddress: "192.0.2.41",
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + vmUUID + `"}`),
				Interface: json.RawMessage(`{"id":"iface-1","vm_id":"` + otherVM + `"}`),
			},
		},
		{
			name: "vm_id_vs_interface_nested_vm_id",
			card: &provision.FloatingIP{
				ID:        fipUUID,
				IPAddress: "192.0.2.42",
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + vmUUID + `"}`),
				Interface: json.RawMessage(`{"id":"iface-1","vm":{"id":"` + otherVM + `"}}`),
			},
		},
		{
			name: "matching_vm_id_mismatched_interface_id",
			card: &provision.FloatingIP{
				ID:        fipUUID,
				IPAddress: "192.0.2.43",
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + vmUUID + `"}`),
				Interface: json.RawMessage(`{"id":"` + otherIface + `","vm_id":"` + vmUUID + `"}`),
			},
		},
	}

	paths := []string{"boot", "put", "recover"}

	for _, path := range paths {
		for _, tc := range conflictCards {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				cloud := &fipAttachTestCloud{
					mockCloudAPI: &mockCloudAPI{},
					vmID:         vmUUID,
				}
				switch path {
				case "boot":
					cloud.fip = tc.card
				case "put":
					cloud.fip = &provision.FloatingIP{ID: fipUUID, IPAddress: "192.0.2.40", State: "available"}
					cloud.putResp = tc.card
				case "recover":
					cloud.fip = tc.card
				}
				dep := newMockDeployer()
				eng, dir := newTestEngine(t, cloud.mockCloudAPI, dep)
				eng.Cloud = cloud
				if path == "recover" {
					sf := &state.File{Version: 1}
					sf.UpsertDeployment(state.DeploymentRecord{
						ID:           vmUUID,
						VMID:         vmUUID,
						FloatingIPID: fipUUID,
						ProjectID:    eng.Config.ProjectID,
						Region:       testZoneID,
						SSHUser:      "user1",
						Status:       "provisioned",
						ComposeHash:  "old",
					})
					if err := state.Write(state.DefaultPath(dir), sf); err != nil {
						t.Fatal(err)
					}
				}

				err := eng.Deploy(context.Background(), newDeployOpts(t, dir))
				if err == nil {
					t.Fatalf("%s/%s: deploy succeeded on conflicting FIP owner card", path, tc.name)
				}
				if dep.connectCalled || dep.connectCalls != 0 {
					t.Fatalf("%s/%s: SSH must not run on conflicting owner card (calls=%d)", path, tc.name, dep.connectCalls)
				}
				var ce *clerrors.CLIError
				if !stderrors.As(err, &ce) || ce.Code != clerrors.CodeAPIError || ce.Details["status"] != "partial" {
					t.Fatalf("%s/%s: err = %v, want API_ERROR + status=partial", path, tc.name, err)
				}
				if clerrors.ExitCode(err) != clerrors.ExitAPI {
					t.Fatalf("%s/%s: exit code = %d, want %d", path, tc.name, clerrors.ExitCode(err), clerrors.ExitAPI)
				}
				if path == "boot" || path == "recover" {
					if cloud.puts != 0 {
						t.Fatalf("%s/%s: puts = %d, want 0 (must stop immediately without PUT)", path, tc.name, cloud.puts)
					}
				}
				a := readActive(t, dir)
				if a == nil || a.FloatingIPID != fipUUID || a.VMIP != "" || a.Status != "provisioned" {
					t.Fatalf("%s/%s: state = %+v, want saved FloatingIPID=%s empty VMIP status=provisioned", path, tc.name, a, fipUUID)
				}
			})
		}
	}
}

// An IP address from an incomplete PUT response (missing ID/state) must never
// be used as a fallback if the follow-up control GET confirms ID/owner/state
// without returning ip_address. When an incomplete PUT disagrees with a
// previously known IP, control GET must explicitly confirm the IP.
func TestDeploy_IncompletePUTIPNotTrustedWithoutControlGETConfirmation(t *testing.T) {
	const (
		vmUUID  = "00000000-0000-4000-8000-00000000c201"
		fipUUID = "00000000-0000-4000-8000-00000000c202"
	)

	t.Run("negative_empty_known_ip_unconfirmed_put_ip_and_get_without_ip", func(t *testing.T) {
		cloud := &fipAttachTestCloud{
			mockCloudAPI: &mockCloudAPI{},
			vmID:         vmUUID,
			fip:          &provision.FloatingIP{ID: fipUUID, IPAddress: "", State: "available"},
			putResp:      &provision.FloatingIP{IPAddress: "198.51.100.77"}, // missing ID and State
			afterPut: &provision.FloatingIP{
				ID:        fipUUID,
				IPAddress: "", // GET confirms owner/state but omits IP
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + vmUUID + `"}`),
			},
		}
		dep := newMockDeployer()
		eng, dir := newTestEngine(t, cloud.mockCloudAPI, dep)
		eng.Cloud = cloud

		err := eng.Deploy(context.Background(), newDeployOpts(t, dir))
		if err == nil {
			t.Fatalf("deploy succeeded using unconfirmed IP from incomplete PUT")
		}
		if dep.connectCalled || dep.connectCalls != 0 {
			t.Fatalf("SSH must not connect to unconfirmed PUT IP (calls=%d)", dep.connectCalls)
		}
		var ce *clerrors.CLIError
		if !stderrors.As(err, &ce) || ce.Code != clerrors.CodeAPIError || ce.Details["status"] != "partial" {
			t.Fatalf("err = %v, want API_ERROR + status=partial", err)
		}
		if clerrors.ExitCode(err) != clerrors.ExitAPI {
			t.Fatalf("exit code = %d, want %d", clerrors.ExitCode(err), clerrors.ExitAPI)
		}
		a := readActive(t, dir)
		if a == nil || a.FloatingIPID != fipUUID || a.VMIP != "" || a.Status != "provisioned" {
			t.Fatalf("state = %+v, want saved FloatingIPID=%s empty VMIP status=provisioned", a, fipUUID)
		}
	})

	t.Run("negative_known_ip_disagrees_with_incomplete_put_and_get_omits_ip", func(t *testing.T) {
		cloud := &fipAttachTestCloud{
			mockCloudAPI: &mockCloudAPI{},
			vmID:         vmUUID,
			fip:          &provision.FloatingIP{ID: fipUUID, IPAddress: "192.0.2.50", State: "available"},
			putResp:      &provision.FloatingIP{IPAddress: "198.51.100.88"}, // disagrees and lacks ID/State
			afterPut: &provision.FloatingIP{
				ID:        fipUUID,
				IPAddress: "", // GET does not confirm which IP is authoritative
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + vmUUID + `"}`),
			},
		}
		dep := newMockDeployer()
		eng, dir := newTestEngine(t, cloud.mockCloudAPI, dep)
		eng.Cloud = cloud

		err := eng.Deploy(context.Background(), newDeployOpts(t, dir))
		if err == nil {
			t.Fatalf("deploy succeeded despite disagreeing incomplete PUT IP and GET omitting IP")
		}
		if dep.connectCalled || dep.connectCalls != 0 {
			t.Fatalf("SSH must not run when IP disagreement is unresolved by control GET")
		}
		var ce *clerrors.CLIError
		if !stderrors.As(err, &ce) || ce.Code != clerrors.CodeAPIError || ce.Details["status"] != "partial" {
			t.Fatalf("err = %v, want API_ERROR + status=partial", err)
		}
		if clerrors.ExitCode(err) != clerrors.ExitAPI {
			t.Fatalf("exit code = %d, want %d", clerrors.ExitCode(err), clerrors.ExitAPI)
		}
	})

	t.Run("positive_incomplete_put_resolved_by_full_control_get_with_ip", func(t *testing.T) {
		cloud := &fipAttachTestCloud{
			mockCloudAPI: &mockCloudAPI{},
			vmID:         vmUUID,
			fip:          &provision.FloatingIP{ID: fipUUID, IPAddress: "192.0.2.50", State: "available"},
			putResp:      &provision.FloatingIP{IPAddress: "198.51.100.88"}, // incomplete PUT with disagreeing IP
			afterPut: &provision.FloatingIP{
				ID:        fipUUID,
				IPAddress: "192.0.2.50", // control GET explicitly confirms full card + IP
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + vmUUID + `"}`),
			},
		}
		dep := newMockDeployer()
		eng, dir := newTestEngine(t, cloud.mockCloudAPI, dep)
		eng.Cloud = cloud

		if err := eng.Deploy(context.Background(), newDeployOpts(t, dir)); err != nil {
			t.Fatalf("deploy failed despite full control GET confirming IP: %v", err)
		}
		if !dep.connectCalled || dep.connectHost != "192.0.2.50" {
			t.Fatalf("SSH connect = (%v, %q), want (true, 192.0.2.50)", dep.connectCalled, dep.connectHost)
		}
		a := readActive(t, dir)
		if a == nil || a.VMIP != "192.0.2.50" || a.FloatingIPID != fipUUID || a.Status != "running" {
			t.Fatalf("state = %+v, want running with confirmed IP 192.0.2.50", a)
		}
	})
}

// Existing deployment with recorded VMID + VMIP + FloatingIPID must require a
// confirmed active/in_use floating IP on the VM's primary interface before any
// TCP 22 probe or SSH connection. In all three non-confirmed cases (attaching,
// empty interfaces, primary interface without FIP), deploy must stop with
// API_ERROR (exit 5) + status=partial, 0 TCP 22 probes, 0 SSH connects, 0
// CreateFloatingIP, and preserved FloatingIPID; once confirmed active/in_use on
// the primary interface, rerun succeeds without reserving another address.
// Cancellation and D69 budget semantics during attaching are preserved.
func TestDeploy_ExistingVMIPWithFloatingIPID_RequiresConfirmedActiveFIP(t *testing.T) {
	const (
		vmUUID  = "00000000-0000-4000-8000-00000000d701"
		fipUUID = "00000000-0000-4000-8000-00000000d702"
		ifaceID = "00000000-0000-4000-8000-00000000d703"
		vmIP    = "192.0.2.72"
	)

	cases := []struct {
		name      string
		fipState  string
		ifaces    []provision.VMInterface
		readyStat string
	}{
		{
			name:     "fip_attaching",
			fipState: "attaching",
			ifaces: []provision.VMInterface{{
				ID:           ifaceID,
				IPAddress:    "10.0.0.8",
				Primary:      true,
				State:        "created",
				FloatingIPID: fipUUID,
				FloatingIP:   &provision.IfaceFloatingIP{ID: fipUUID, IPAddress: vmIP, State: "attaching"},
			}},
			readyStat: "in_use",
		},
		{
			name:      "empty_vm_interfaces",
			fipState:  "in_use",
			ifaces:    nil,
			readyStat: "active",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			ready := false
			fipCreates := 0
			tcpProbes := 0

			cloud := &mockCloudAPI{
				getVMDetailFn: func(_ context.Context, id string) (*provision.VMDetail, error) {
					mu.Lock()
					isReady := ready
					mu.Unlock()
					if isReady {
						return &provision.VMDetail{
							ID:    id,
							Name:  "test-vm",
							State: "running",
							Interfaces: []provision.VMInterface{{
								ID:           ifaceID,
								IPAddress:    "10.0.0.8",
								Primary:      true,
								State:        "created",
								FloatingIPID: fipUUID,
								FloatingIP:   &provision.IfaceFloatingIP{ID: fipUUID, IPAddress: vmIP, State: tc.readyStat},
							}},
						}, nil
					}
					return &provision.VMDetail{
						ID:         id,
						Name:       "test-vm",
						State:      "running",
						Interfaces: tc.ifaces,
					}, nil
				},
				getFloatingIPFn: func(_ context.Context, id string) (*provision.FloatingIP, error) {
					mu.Lock()
					isReady := ready
					mu.Unlock()
					st := tc.fipState
					if isReady {
						st = tc.readyStat
					}
					return &provision.FloatingIP{
						ID:        id,
						IPAddress: vmIP,
						State:     st,
						VM:        json.RawMessage(`{"id":"` + vmUUID + `"}`),
						Interface: json.RawMessage(`{"id":"` + ifaceID + `"}`),
					}, nil
				},
				createFloatingIPFn: func(_ context.Context, _ provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
					mu.Lock()
					fipCreates++
					mu.Unlock()
					return &provision.FloatingIP{ID: "fip-unexpected", IPAddress: "192.0.2.99", State: "in_use"}, nil
				},
			}
			dep := newMockDeployer()
			eng, dir := newTestEngine(t, cloud, dep)
			eng.SSHDial = func(_ context.Context, _ string) error {
				mu.Lock()
				tcpProbes++
				mu.Unlock()
				return nil
			}
			sf := &state.File{Version: 1}
			sf.UpsertDeployment(state.DeploymentRecord{
				ID:           vmUUID,
				VMID:         vmUUID,
				VMIP:         vmIP,
				FloatingIPID: fipUUID,
				ProjectID:    eng.Config.ProjectID,
				Region:       testZoneID,
				SSHUser:      "user1",
				Status:       "provisioned",
				ComposeHash:  "old-hash",
			})
			if err := state.Write(state.DefaultPath(dir), sf); err != nil {
				t.Fatal(err)
			}

			// Step 1: non-confirmed FIP must stop before TCP 22 and SSH.
			err := eng.Deploy(context.Background(), newDeployOpts(t, dir))
			if err == nil {
				t.Fatalf("%s: deploy succeeded despite unconfirmed FIP state", tc.name)
			}
			var ce *clerrors.CLIError
			if !stderrors.As(err, &ce) || ce.Code != clerrors.CodeAPIError || ce.Details["status"] != "partial" || clerrors.ExitCode(err) != clerrors.ExitAPI {
				t.Fatalf("%s: err = %v, want API_ERROR (exit 5) + status=partial", tc.name, err)
			}
			if ce.Details["vm_id"] != vmUUID || ce.Details["floating_ip_id"] != fipUUID {
				t.Fatalf("%s: details = %+v, want vm_id=%s floating_ip_id=%s", tc.name, ce.Details, vmUUID, fipUUID)
			}
			if tcpProbes != 0 || dep.connectCalled || dep.connectCalls != 0 || fipCreates != 0 {
				t.Fatalf("%s: side effects tcpProbes=%d sshCalls=%d fipCreates=%d, want 0/0/0", tc.name, tcpProbes, dep.connectCalls, fipCreates)
			}
			a := readActive(t, dir)
			if a == nil || a.FloatingIPID != fipUUID || a.VMID != vmUUID {
				t.Fatalf("%s: state = %+v, want preserved FloatingIPID=%s", tc.name, a, fipUUID)
			}

			// Step 2: once cloud confirms active/in_use on primary interface, rerun succeeds with 0 new FIPs.
			mu.Lock()
			ready = true
			mu.Unlock()
			if err := eng.Deploy(context.Background(), newDeployOpts(t, dir)); err != nil {
				t.Fatalf("%s: rerun after FIP confirmation failed: %v", tc.name, err)
			}
			if fipCreates != 0 {
				t.Fatalf("%s: rerun reserved %d new floating IPs, want 0", tc.name, fipCreates)
			}
			if !dep.connectCalled || dep.connectHost != vmIP {
				t.Fatalf("%s: rerun SSH connect = (%v, %q), want (true, %s)", tc.name, dep.connectCalled, dep.connectHost, vmIP)
			}
			a = readActive(t, dir)
			if a == nil || a.FloatingIPID != fipUUID || a.VMIP != vmIP || a.Status != "running" {
				t.Fatalf("%s: state after rerun = %+v, want running with preserved FloatingIPID=%s", tc.name, a, fipUUID)
			}
		})
	}

	t.Run("primary_interface_without_fip_allowed_when_get_fip_confirms_owner", func(t *testing.T) {
		fipCreates := 0
		cloud := &mockCloudAPI{
			getVMDetailFn: func(_ context.Context, id string) (*provision.VMDetail, error) {
				return &provision.VMDetail{
					ID:    id,
					Name:  "test-vm",
					State: "running",
					Interfaces: []provision.VMInterface{{
						ID:        ifaceID,
						IPAddress: "10.0.0.8",
						Primary:   true,
						State:     "created",
					}},
				}, nil
			},
			getFloatingIPFn: func(_ context.Context, id string) (*provision.FloatingIP, error) {
				return &provision.FloatingIP{
					ID:        id,
					IPAddress: vmIP,
					State:     "in_use",
					VM:        json.RawMessage(`{"id":"` + vmUUID + `"}`),
					Interface: json.RawMessage(`{"id":"` + ifaceID + `"}`),
				}, nil
			},
			createFloatingIPFn: func(_ context.Context, _ provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
				fipCreates++
				return &provision.FloatingIP{ID: "fip-unexpected", IPAddress: "192.0.2.99", State: "in_use"}, nil
			},
		}
		dep := newMockDeployer()
		eng, dir := newTestEngine(t, cloud, dep)
		sf := &state.File{Version: 1}
		sf.UpsertDeployment(state.DeploymentRecord{
			ID:           vmUUID,
			VMID:         vmUUID,
			VMIP:         vmIP,
			FloatingIPID: fipUUID,
			ProjectID:    eng.Config.ProjectID,
			Region:       testZoneID,
			SSHUser:      "user1",
			Status:       "provisioned",
			ComposeHash:  "old-hash",
		})
		if err := state.Write(state.DefaultPath(dir), sf); err != nil {
			t.Fatal(err)
		}
		if err := eng.Deploy(context.Background(), newDeployOpts(t, dir)); err != nil {
			t.Fatalf("deploy failed despite GetFloatingIP confirming in_use + owner on explicit primary: %v", err)
		}
		if fipCreates != 0 {
			t.Fatalf("reserved %d new floating IPs, want 0", fipCreates)
		}
		if !dep.connectCalled || dep.connectHost != vmIP {
			t.Fatalf("SSH connect = (%v, %q), want (true, %s)", dep.connectCalled, dep.connectHost, vmIP)
		}
	})

	t.Run("cancel_and_d69_during_attaching", func(t *testing.T) {
		for _, mode := range []string{"cancel", "d69"} {
			t.Run(mode, func(t *testing.T) {
				tcpProbes := 0
				fipCreates := 0
				cloud := &mockCloudAPI{
					getVMDetailFn: func(_ context.Context, id string) (*provision.VMDetail, error) {
						return &provision.VMDetail{
							ID:    id,
							Name:  "test-vm",
							State: "running",
							Interfaces: []provision.VMInterface{{
								ID:           ifaceID,
								IPAddress:    "10.0.0.8",
								Primary:      true,
								State:        "created",
								FloatingIPID: fipUUID,
								FloatingIP:   &provision.IfaceFloatingIP{ID: fipUUID, IPAddress: vmIP, State: "attaching"},
							}},
						}, nil
					},
					getFloatingIPFn: func(_ context.Context, id string) (*provision.FloatingIP, error) {
						return &provision.FloatingIP{
							ID:        id,
							IPAddress: vmIP,
							State:     "attaching",
							VM:        json.RawMessage(`{"id":"` + vmUUID + `"}`),
							Interface: json.RawMessage(`{"id":"` + ifaceID + `"}`),
						}, nil
					},
					createFloatingIPFn: func(_ context.Context, _ provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
						fipCreates++
						return nil, stderrors.New("must not reserve")
					},
				}
				dep := newMockDeployer()
				eng, dir := newTestEngine(t, cloud, dep)
				eng.Timings.FIPPollInterval = 100 * time.Millisecond
				eng.Timings.FIPSettleTimeout = 5 * time.Second
				eng.SSHDial = func(_ context.Context, _ string) error {
					tcpProbes++
					return nil
				}
				sf := &state.File{Version: 1}
				sf.UpsertDeployment(state.DeploymentRecord{
					ID:           vmUUID,
					VMID:         vmUUID,
					VMIP:         vmIP,
					FloatingIPID: fipUUID,
					ProjectID:    eng.Config.ProjectID,
					Region:       testZoneID,
					SSHUser:      "user1",
					Status:       "provisioned",
					ComposeHash:  "old-hash",
				})
				if err := state.Write(state.DefaultPath(dir), sf); err != nil {
					t.Fatal(err)
				}

				opts := newDeployOpts(t, dir)
				ctx := context.Background()
				if mode == "cancel" {
					var cancel context.CancelFunc
					ctx, cancel = context.WithCancel(ctx)
					go func() {
						time.Sleep(50 * time.Millisecond)
						cancel()
					}()
				} else {
					opts.Until = time.Now().Add(500 * time.Millisecond)
				}

				err := eng.Deploy(ctx, opts)
				if mode == "cancel" {
					if !stderrors.Is(err, context.Canceled) {
						t.Fatalf("cancel err = %v, want context.Canceled", err)
					}
				} else {
					var going *InProgress
					if !stderrors.As(err, &going) || going.Phase != "vm" {
						t.Fatalf("d69 err = %v, want *InProgress(phase=vm)", err)
					}
				}
				if tcpProbes != 0 || dep.connectCalled || fipCreates != 0 {
					t.Fatalf("%s side effects tcpProbes=%d ssh=%v fipCreates=%d, want 0/false/0", mode, tcpProbes, dep.connectCalled, fipCreates)
				}
			})
		}
	})
}

// One refused token (e.g. after machine sleep) during verifyExistingVMFloatingIP
// polling must not end the wait: the retry refreshes the token and completes
// once the floating IP transitions to in_use. Two consecutive refusals stop.
func TestSleep_VerifyExistingVMFloatingIP_OneRefusedTokenGoesOn(t *testing.T) {
	const (
		vmUUID  = "00000000-0000-4000-8000-00000000d711"
		fipUUID = "00000000-0000-4000-8000-00000000d712"
		ifaceID = "00000000-0000-4000-8000-00000000d713"
		vmIP    = "192.0.2.74"
	)

	var mu sync.Mutex
	fipCalls := 0
	cloud := &mockCloudAPI{
		getFloatingIPFn: func(_ context.Context, id string) (*provision.FloatingIP, error) {
			mu.Lock()
			fipCalls++
			n := fipCalls
			mu.Unlock()
			switch n {
			case 1:
				return &provision.FloatingIP{
					ID: id, IPAddress: vmIP, State: "attaching",
					VM:        json.RawMessage(`{"id":"` + vmUUID + `"}`),
					Interface: json.RawMessage(`{"id":"` + ifaceID + `"}`),
				}, nil
			case 2:
				return nil, clerrors.New(clerrors.CodeAuthExpired, "token refused after sleep", "")
			default:
				return &provision.FloatingIP{
					ID: id, IPAddress: vmIP, State: "in_use",
					VM:        json.RawMessage(`{"id":"` + vmUUID + `"}`),
					Interface: json.RawMessage(`{"id":"` + ifaceID + `"}`),
				}, nil
			}
		},
		getVMDetailFn: func(_ context.Context, id string) (*provision.VMDetail, error) {
			mu.Lock()
			n := fipCalls
			mu.Unlock()
			st := "attaching"
			if n >= 3 {
				st = "in_use"
			}
			return &provision.VMDetail{
				ID: id, Name: "test-vm", State: "running",
				Interfaces: []provision.VMInterface{{
					ID: ifaceID, IPAddress: "10.0.0.8", Primary: true, State: "created",
					FloatingIPID: fipUUID,
					FloatingIP:   &provision.IfaceFloatingIP{ID: fipUUID, IPAddress: vmIP, State: st},
				}},
			}, nil
		},
	}
	dep := newMockDeployer()
	eng, dir := newTestEngine(t, cloud, dep)
	sf := &state.File{Version: 1}
	sf.UpsertDeployment(state.DeploymentRecord{
		ID: vmUUID, VMID: vmUUID, VMIP: vmIP, FloatingIPID: fipUUID,
		ProjectID: eng.Config.ProjectID, Region: testZoneID, SSHUser: "user1",
		Status: "provisioned", ComposeHash: "old-hash",
	})
	if err := state.Write(state.DefaultPath(dir), sf); err != nil {
		t.Fatal(err)
	}
	if err := eng.Deploy(context.Background(), newDeployOpts(t, dir)); err != nil {
		t.Fatalf("deploy failed after single refused token during FIP wait: %v", err)
	}
	if !dep.connectCalled || dep.connectHost != vmIP {
		t.Fatalf("SSH connect = (%v, %q), want (true, %s)", dep.connectCalled, dep.connectHost, vmIP)
	}
}

// One refused token after a sleep between consecutive "down" confirmation polls
// in verifyHeldFIPReadOnlyWithDetail refreshes the token and finishes verification.
func TestSleep_VerifyHeldFIPReadOnly_OneRefusedTokenGoesOn(t *testing.T) {
	const (
		vmUUID  = "00000000-0000-4000-8000-00000000d721"
		fipUUID = "00000000-0000-4000-8000-00000000d722"
		ifaceID = "00000000-0000-4000-8000-00000000d723"
		vmIP    = "192.0.2.75"
	)

	var mu sync.Mutex
	fipCalls := 0
	cloud := &mockCloudAPI{
		getFloatingIPFn: func(_ context.Context, id string) (*provision.FloatingIP, error) {
			mu.Lock()
			fipCalls++
			n := fipCalls
			mu.Unlock()
			if n == 2 {
				return nil, clerrors.New(clerrors.CodeAuthExpired, "token refused after sleep", "")
			}
			return &provision.FloatingIP{
				ID: id, IPAddress: vmIP, State: "down",
				VM:        json.RawMessage(`{"id":"` + vmUUID + `"}`),
				Interface: json.RawMessage(`{"id":"` + ifaceID + `"}`),
			}, nil
		},
		getVMDetailFn: func(_ context.Context, id string) (*provision.VMDetail, error) {
			return &provision.VMDetail{
				ID: id, Name: "test-vm", State: "running",
				Interfaces: []provision.VMInterface{{
					ID: ifaceID, IPAddress: "10.0.0.8", Primary: true, State: "created",
					FloatingIPID: fipUUID,
					FloatingIP:   &provision.IfaceFloatingIP{ID: fipUUID, IPAddress: vmIP, State: "down"},
				}},
			}, nil
		},
	}
	dep := newMockDeployer()
	eng, dir := newTestEngine(t, cloud, dep)
	sf := &state.File{Version: 1}
	sf.UpsertDeployment(state.DeploymentRecord{
		ID: vmUUID, VMID: vmUUID, VMIP: vmIP,
		ProjectID: eng.Config.ProjectID, Region: testZoneID, SSHUser: "user1",
		Status: "running", ComposeHash: "old-hash",
	})
	if err := state.Write(state.DefaultPath(dir), sf); err != nil {
		t.Fatal(err)
	}
	if err := eng.Deploy(context.Background(), newDeployOpts(t, dir)); err != nil {
		t.Fatalf("deploy failed after single refused token during read-only down confirmation: %v", err)
	}
	if !dep.connectCalled || dep.connectHost != vmIP {
		t.Fatalf("SSH connect = (%v, %q), want (true, %s)", dep.connectCalled, dep.connectHost, vmIP)
	}
}

type blockingAuthProvider struct {
	fn func(ctx context.Context) (auth.Token, error)
}

func (b blockingAuthProvider) Token(ctx context.Context) (auth.Token, error) {
	return b.fn(ctx)
}

// When no VM interface carries an unambiguous primary=true,
// verifyExistingVMFloatingIP must stop before TCP 22 / SSH and before creating
// any floating IP — even when a non-primary interface reports the recorded
// floating IP — while an explicit primary=true interface continues to succeed.
func TestDeploy_VerifyExistingVMFloatingIP_NoExplicitPrimarySemantics(t *testing.T) {
	const (
		vmUUID   = "00000000-0000-4000-8000-00000000e901"
		fipA     = "00000000-0000-4000-8000-00000000e90a"
		fipB     = "00000000-0000-4000-8000-00000000e90b"
		ifaceID  = "00000000-0000-4000-8000-00000000e903"
		iface2ID = "00000000-0000-4000-8000-00000000e904"
		vmIP     = "192.0.2.91"
	)

	for _, tc := range []struct {
		name       string
		interfaces []provision.VMInterface
		wantOK     bool
	}{
		{
			name: "no_primary_foreign_fip_on_first_interface",
			interfaces: []provision.VMInterface{{
				ID:           ifaceID,
				Primary:      false,
				State:        "created",
				FloatingIPID: fipB,
				FloatingIP:   &provision.IfaceFloatingIP{ID: fipB, IPAddress: vmIP, State: "in_use"},
			}},
			wantOK: false,
		},
		{
			name: "no_primary_incomplete_fip_missing_id",
			interfaces: []provision.VMInterface{{
				ID:         ifaceID,
				Primary:    false,
				State:      "created",
				FloatingIP: &provision.IfaceFloatingIP{ID: "", IPAddress: vmIP, State: "in_use"},
			}},
			wantOK: false,
		},
		{
			name: "single_no_primary_matching_fip_refused_before_ssh",
			interfaces: []provision.VMInterface{{
				ID:           ifaceID,
				Primary:      false,
				State:        "created",
				FloatingIPID: fipA,
				FloatingIP:   &provision.IfaceFloatingIP{ID: fipA, IPAddress: vmIP, State: "in_use"},
			}},
			wantOK: false,
		},
		{
			name: "two_interfaces_no_primary_matching_fip_on_first_refused_before_ssh",
			interfaces: []provision.VMInterface{
				{
					ID:           ifaceID,
					Primary:      false,
					State:        "created",
					FloatingIPID: fipA,
					FloatingIP:   &provision.IfaceFloatingIP{ID: fipA, IPAddress: vmIP, State: "in_use"},
				},
				{
					ID:      iface2ID,
					Primary: false,
					State:   "created",
				},
			},
			wantOK: false,
		},
		{
			name: "two_interfaces_no_primary_matching_fip_on_second_refused_before_ssh",
			interfaces: []provision.VMInterface{
				{
					ID:      iface2ID,
					Primary: false,
					State:   "created",
				},
				{
					ID:           ifaceID,
					Primary:      false,
					State:        "created",
					FloatingIPID: fipA,
					FloatingIP:   &provision.IfaceFloatingIP{ID: fipA, IPAddress: vmIP, State: "in_use"},
				},
			},
			wantOK: false,
		},
		{
			name: "two_interfaces_ambiguous_double_primary_refused_before_ssh",
			interfaces: []provision.VMInterface{
				{
					ID:           ifaceID,
					Primary:      true,
					State:        "created",
					FloatingIPID: fipA,
					FloatingIP:   &provision.IfaceFloatingIP{ID: fipA, IPAddress: vmIP, State: "in_use"},
				},
				{
					ID:      iface2ID,
					Primary: true,
					State:   "created",
				},
			},
			wantOK: false,
		},
		{
			name: "explicit_primary_with_secondary_interface_succeeds",
			interfaces: []provision.VMInterface{
				{
					ID:      iface2ID,
					Primary: false,
					State:   "created",
				},
				{
					ID:           ifaceID,
					Primary:      true,
					State:        "created",
					FloatingIPID: fipA,
					FloatingIP:   &provision.IfaceFloatingIP{ID: fipA, IPAddress: vmIP, State: "in_use"},
				},
			},
			wantOK: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fipCreates := 0
			cloud := &mockCloudAPI{
				getFloatingIPFn: func(_ context.Context, id string) (*provision.FloatingIP, error) {
					return &provision.FloatingIP{
						ID:        id,
						IPAddress: vmIP,
						State:     "in_use",
						VM:        json.RawMessage(`{"id":"` + vmUUID + `"}`),
						Interface: json.RawMessage(`{"id":"` + ifaceID + `"}`),
					}, nil
				},
				getVMDetailFn: func(_ context.Context, id string) (*provision.VMDetail, error) {
					return &provision.VMDetail{
						ID:         id,
						Name:       "evo-app",
						State:      "running",
						Interfaces: tc.interfaces,
					}, nil
				},
				createFloatingIPFn: func(_ context.Context, _ provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
					fipCreates++
					return &provision.FloatingIP{ID: fipB, IPAddress: "192.0.2.99", State: "available"}, nil
				},
			}
			dep := newMockDeployer()
			eng, dir := newTestEngine(t, cloud, dep)
			tcpProbes := 0
			eng.SSHDial = func(context.Context, string) error {
				tcpProbes++
				return nil
			}
			sf := &state.File{Version: 1}
			sf.UpsertDeployment(state.DeploymentRecord{
				ID: vmUUID, VMID: vmUUID, VMIP: vmIP, FloatingIPID: fipA,
				ProjectID: eng.Config.ProjectID, Region: testZoneID, SSHUser: "user1",
				Status: "provisioned", ComposeHash: "old-hash",
			})
			if err := state.Write(state.DefaultPath(dir), sf); err != nil {
				t.Fatal(err)
			}

			if !tc.wantOK {
				// Read-only preview (--dry-run) must refuse without mutating state.
				dryOpts := newDeployOpts(t, dir)
				dryOpts.DryRun = true
				dryOpts.Yes = false
				dryErr := eng.Deploy(context.Background(), dryOpts)
				var dryCE *clerrors.CLIError
				if !stderrors.As(dryErr, &dryCE) || dryCE.Code != clerrors.CodeAPIError || dryCE.Details["status"] != "partial" {
					t.Fatalf("dry-run err = %v, want API_ERROR + status=partial", dryErr)
				}
				if tcpProbes != 0 || dep.connectCalled || fipCreates != 0 {
					t.Fatalf("dry-run side effects tcpProbes=%d ssh=%v fipCreates=%d, want 0/false/0", tcpProbes, dep.connectCalled, fipCreates)
				}
				beforeConfirm := readActive(t, dir)
				if beforeConfirm == nil || beforeConfirm.FloatingIPID != fipA || beforeConfirm.VMIP != vmIP || beforeConfirm.FloatingIPUnconfirmed || beforeConfirm.Status != "provisioned" {
					t.Fatalf("dry-run altered state: %+v", beforeConfirm)
				}
			}

			err := eng.Deploy(context.Background(), newDeployOpts(t, dir))
			if tc.wantOK {
				if err != nil {
					t.Fatalf("expected consistent card to succeed, got %v", err)
				}
				if !dep.connectCalled || dep.connectHost != vmIP {
					t.Fatalf("SSH connect = (%v, %q), want (true, %s)", dep.connectCalled, dep.connectHost, vmIP)
				}
				return
			}
			var ce *clerrors.CLIError
			if !stderrors.As(err, &ce) || ce.Code != clerrors.CodeAPIError || ce.Details["status"] != "partial" {
				t.Fatalf("err = %v, want API_ERROR + status=partial", err)
			}
			if tcpProbes != 0 || dep.connectCalled || fipCreates != 0 {
				t.Fatalf("side effects tcpProbes=%d ssh=%v fipCreates=%d, want 0/false/0", tcpProbes, dep.connectCalled, fipCreates)
			}
			got := readActive(t, dir)
			if got == nil || got.FloatingIPID != fipA || got.VMIP != "" || !got.FloatingIPUnconfirmed || got.Status != "provisioned" {
				t.Fatalf("confirmed failure state = %+v, want FloatingIPID=%s VMIP=\"\" FloatingIPUnconfirmed=true Status=provisioned", got, fipA)
			}
		})
	}
}

// When rec.FloatingIPID is recorded, Auth.Token errors and internal vctx
// deadline expirations must stop verification before ReachSSH with 0 TCP/SSH
// attempts and 0 billable creates, while preserving parent cancellation,
// D69 budget handling, and compatibility for records without FloatingIPID.
func TestDeploy_VerifyExistingVMFloatingIP_AuthTokenErrorAndInternalTimeout(t *testing.T) {
	const (
		vmUUID  = "00000000-0000-4000-8000-00000000e911"
		fipUUID = "00000000-0000-4000-8000-00000000e912"
		vmIP    = "192.0.2.92"
	)

	t.Run("auth_token_error_stops_before_reach_ssh", func(t *testing.T) {
		cloud := &mockCloudAPI{}
		dep := newMockDeployer()
		eng, dir := newTestEngine(t, cloud, dep)
		eng.Auth = &mockTokenProvider{err: clerrors.New(clerrors.CodeAuthFailed, "iam denied", "")}
		tcpProbes := 0
		eng.SSHDial = func(context.Context, string) error {
			tcpProbes++
			return nil
		}
		sf := &state.File{Version: 1}
		sf.UpsertDeployment(state.DeploymentRecord{
			ID: vmUUID, VMID: vmUUID, VMIP: vmIP, FloatingIPID: fipUUID,
			ProjectID: eng.Config.ProjectID, Region: testZoneID, SSHUser: "user1",
			Status: "provisioned", ComposeHash: "old-hash",
		})
		if err := state.Write(state.DefaultPath(dir), sf); err != nil {
			t.Fatal(err)
		}

		err := eng.Deploy(context.Background(), newDeployOpts(t, dir))
		var ce *clerrors.CLIError
		if !stderrors.As(err, &ce) || ce.Code != clerrors.CodeAPIError || ce.Details["status"] != "partial" {
			t.Fatalf("err = %v, want API_ERROR + status=partial", err)
		}
		if tcpProbes != 0 || dep.connectCalled || cloud.createCalled {
			t.Fatalf("side effects tcpProbes=%d ssh=%v createVM=%v, want 0/false/false", tcpProbes, dep.connectCalled, cloud.createCalled)
		}
	})

	t.Run("internal_vctx_timeout_stops_before_reach_ssh", func(t *testing.T) {
		prevTimeout := verifyFIPTimeout
		verifyFIPTimeout = 15 * time.Millisecond
		t.Cleanup(func() { verifyFIPTimeout = prevTimeout })

		cloud := &mockCloudAPI{}
		dep := newMockDeployer()
		eng, dir := newTestEngine(t, cloud, dep)
		authCalls := 0
		eng.Auth = blockingAuthProvider{fn: func(ctx context.Context) (auth.Token, error) {
			authCalls++
			if authCalls == 1 {
				// Let DeployVMStopped complete so the internal timeout hits VerifyDeployFloatingIP.
				return auth.Token{Value: "tok-1"}, nil
			}
			<-ctx.Done()
			return auth.Token{}, ctx.Err()
		}}
		tcpProbes := 0
		eng.SSHDial = func(context.Context, string) error {
			tcpProbes++
			return nil
		}
		sf := &state.File{Version: 1}
		sf.UpsertDeployment(state.DeploymentRecord{
			ID: vmUUID, VMID: vmUUID, VMIP: vmIP, FloatingIPID: fipUUID,
			ProjectID: eng.Config.ProjectID, Region: testZoneID, SSHUser: "user1",
			Status: "provisioned", ComposeHash: "old-hash",
		})
		if err := state.Write(state.DefaultPath(dir), sf); err != nil {
			t.Fatal(err)
		}

		err := eng.Deploy(context.Background(), newDeployOpts(t, dir))
		var ce *clerrors.CLIError
		if !stderrors.As(err, &ce) || ce.Code != clerrors.CodeAPIError || ce.Details["status"] != "partial" {
			t.Fatalf("err = %v, want API_ERROR + status=partial", err)
		}
		if tcpProbes != 0 || dep.connectCalled || cloud.createCalled {
			t.Fatalf("side effects tcpProbes=%d ssh=%v createVM=%v, want 0/false/false", tcpProbes, dep.connectCalled, cloud.createCalled)
		}
	})

	t.Run("parent_cancel_and_d69_budget_preserved", func(t *testing.T) {
		cloud := &mockCloudAPI{}
		dep := newMockDeployer()
		eng, _ := newTestEngine(t, cloud, dep)
		rec := &state.DeploymentRecord{VMID: vmUUID, VMIP: vmIP, FloatingIPID: fipUUID}

		pctx, cancel := context.WithCancel(context.Background())
		cancel()
		eng.Auth = blockingAuthProvider{fn: func(ctx context.Context) (auth.Token, error) {
			return auth.Token{}, ctx.Err()
		}}
		if err := eng.VerifyDeployFloatingIP(pctx, rec); !stderrors.Is(err, context.Canceled) {
			t.Fatalf("parent cancel err = %v, want context.Canceled", err)
		}

		eng.until = time.Now().Add(500 * time.Millisecond)
		eng.Auth = blockingAuthProvider{fn: func(ctx context.Context) (auth.Token, error) {
			<-ctx.Done()
			return auth.Token{}, ctx.Err()
		}}
		err := eng.VerifyDeployFloatingIP(context.Background(), rec)
		var going *InProgress
		if !stderrors.As(err, &going) || going.Phase != "vm" {
			t.Fatalf("d69 err = %v, want *InProgress(phase=vm)", err)
		}
	})

	t.Run("legacy_record_without_floating_ip_id_keeps_compatibility", func(t *testing.T) {
		cloud := &mockCloudAPI{}
		dep := newMockDeployer()
		eng, _ := newTestEngine(t, cloud, dep)
		eng.Auth = &mockTokenProvider{err: clerrors.New(clerrors.CodeAuthFailed, "iam denied", "")}
		// Unpinned legacy record without SSHHostKeyFingerprint must fail closed on Auth error.
		unpinned := &state.DeploymentRecord{VMID: vmUUID, VMIP: vmIP, FloatingIPID: ""}
		var ce *clerrors.CLIError
		if err := eng.VerifyDeployFloatingIP(context.Background(), unpinned); !stderrors.As(err, &ce) || ce.Code != clerrors.CodeAPIError {
			t.Fatalf("unpinned legacy record without FloatingIPID got err = %v, want API_ERROR", err)
		}
		// Pinned established record keeps compatibility when IAM is unavailable.
		pinned := &state.DeploymentRecord{VMID: vmUUID, VMIP: vmIP, FloatingIPID: "", SSHHostKeyFingerprint: "SHA256:known"}
		if err := eng.VerifyDeployFloatingIP(context.Background(), pinned); err != nil {
			t.Fatalf("pinned legacy record without FloatingIPID got err = %v, want nil", err)
		}
	})
}

// When local state.json is deleted while an unfinished plan in .evo/plans/
// records a VM UUID, ordinary deploy (preview and live) must verify the VM
// directly via GetVMDetail and refuse to create a duplicate VM or floating IP
// even if GET /vms returns an empty list, while ignoring plans of other projects.
func TestDeploy_SavedContinuationPlanBlocksDuplicateVM(t *testing.T) {
	const (
		planID      = "plan-0123456789c5"
		otherPlanID = "plan-0123456789c6"
		vmUUID      = "00000000-0000-4000-8000-00000000e951"
		otherVMUUID = "00000000-0000-4000-8000-00000000e952"
	)

	t.Run("card_available_blocks_preview_and_deploy", func(t *testing.T) {
		fipCreates := 0
		vmDetailCalls := 0
		cloud := &mockCloudAPI{
			listVMsInProjectFn: func(context.Context, string) ([]*provision.VM, error) { return nil, nil },
			getVMDetailFn: func(_ context.Context, id string) (*provision.VMDetail, error) {
				vmDetailCalls++
				if id == vmUUID {
					return &provision.VMDetail{ID: vmUUID, Name: "evo-app", State: "running"}, nil
				}
				return nil, clerrors.New(clerrors.CodeVMNotFound, "not found", "")
			},
			createFloatingIPFn: func(_ context.Context, _ provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
				fipCreates++
				return &provision.FloatingIP{ID: "fip-dup", IPAddress: "192.0.2.95", State: "available"}, nil
			},
		}
		dep := newMockDeployer()
		eng, dir := newTestEngine(t, cloud, dep)
		p := &deployplan.Plan{
			PlanID:    planID,
			CreatedAt: time.Now(),
			ExpiresAt: time.Now().Add(time.Hour),
			ProjectID: eng.Config.ProjectID,
			VM:        deployplan.VMSpec{Name: "evo-app"},
			Continuation: &deployplan.ContinuationBinding{
				VMID:          vmUUID,
				CreatedByPlan: true,
			},
		}
		if err := deployplan.Save(dir, p); err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(state.DefaultPath(dir))

		opts := newDeployOpts(t, dir)
		eng.Config.ComposeFile = opts.ComposeFile
		eng.Config.KeyID = "k"
		eng.Config.Secret = "s"
		if _, err := eng.DeployPreview(context.Background(), ""); err == nil {
			t.Fatalf("DeployPreview succeeded despite saved plan VM %s card being available", vmUUID)
		}
		if err := eng.Deploy(context.Background(), opts); err == nil {
			t.Fatalf("Deploy succeeded despite saved plan VM %s card being available", vmUUID)
		}
		if vmDetailCalls < 2 || cloud.createCalled || fipCreates != 0 {
			t.Fatalf("vmDetailCalls=%d createVM=%v createFIP=%d, want >=2 / false / 0", vmDetailCalls, cloud.createCalled, fipCreates)
		}
	})

	t.Run("card_error_stops_without_creating", func(t *testing.T) {
		fipCreates := 0
		cloud := &mockCloudAPI{
			listVMsInProjectFn: func(context.Context, string) ([]*provision.VM, error) { return nil, nil },
			getVMDetailFn: func(_ context.Context, _ string) (*provision.VMDetail, error) {
				return nil, clerrors.New(clerrors.CodeAPIError, "compute 500", "")
			},
			createFloatingIPFn: func(_ context.Context, _ provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
				fipCreates++
				return &provision.FloatingIP{ID: "fip-dup", IPAddress: "192.0.2.95", State: "available"}, nil
			},
		}
		dep := newMockDeployer()
		eng, dir := newTestEngine(t, cloud, dep)
		p := &deployplan.Plan{
			PlanID:    planID,
			CreatedAt: time.Now(),
			ExpiresAt: time.Now().Add(time.Hour),
			ProjectID: eng.Config.ProjectID,
			VM:        deployplan.VMSpec{Name: "evo-app"},
			Continuation: &deployplan.ContinuationBinding{
				VMID:          vmUUID,
				CreatedByPlan: true,
			},
		}
		if err := deployplan.Save(dir, p); err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(state.DefaultPath(dir))

		if err := eng.Deploy(context.Background(), newDeployOpts(t, dir)); err == nil {
			t.Fatalf("Deploy succeeded despite GetVMDetail error for saved plan VM")
		}
		if cloud.createCalled || fipCreates != 0 {
			t.Fatalf("createVM=%v createFIP=%d, want false/0", cloud.createCalled, fipCreates)
		}
	})

	t.Run("plan_from_another_project_is_ignored", func(t *testing.T) {
		vmDetailCalls := 0
		cloud := &mockCloudAPI{
			listVMsInProjectFn: func(context.Context, string) ([]*provision.VM, error) { return nil, nil },
			getVMDetailFn: func(_ context.Context, _ string) (*provision.VMDetail, error) {
				vmDetailCalls++
				return &provision.VMDetail{ID: otherVMUUID, Name: "other-vm", State: "running"}, nil
			},
		}
		dep := newMockDeployer()
		eng, dir := newTestEngine(t, cloud, dep)
		p := &deployplan.Plan{
			PlanID:    otherPlanID,
			CreatedAt: time.Now(),
			ExpiresAt: time.Now().Add(time.Hour),
			ProjectID: "00000000-0000-4000-8000-000000009999",
			VM:        deployplan.VMSpec{Name: "other-vm"},
			Continuation: &deployplan.ContinuationBinding{
				VMID:          otherVMUUID,
				CreatedByPlan: true,
			},
		}
		if err := deployplan.Save(dir, p); err != nil {
			t.Fatal(err)
		}
		if err := eng.checkSavedPlanVMs(context.Background(), eng.Config.ProjectID); err != nil {
			t.Fatalf("plan from another project caused error: %v", err)
		}
		if vmDetailCalls != 0 {
			t.Fatalf("GetVMDetail called %d times for another project's plan, want 0", vmDetailCalls)
		}
	})

	t.Run("corrupt_plan_blocks_preview_even_when_auth_fails", func(t *testing.T) {
		cloud := &mockCloudAPI{}
		dep := newMockDeployer()
		eng, dir := newTestEngine(t, cloud, dep)
		eng.Auth = &mockTokenProvider{err: clerrors.New(clerrors.CodeAuthFailed, "iam denied", "")}
		plansDir := filepath.Join(dir, ".evo", "plans")
		if err := os.MkdirAll(plansDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(plansDir, planID+".json"), []byte(`{"plan_id":"`+planID+`",`), 0o600); err != nil {
			t.Fatal(err)
		}
		opts := newDeployOpts(t, dir)
		eng.Config.ComposeFile = opts.ComposeFile
		eng.Config.KeyID = "k"
		eng.Config.Secret = "s"
		_, err := eng.DeployPreview(context.Background(), "")
		if err == nil || clerrors.Reason(err) != clerrors.CodeStateCorrupted {
			t.Fatalf("DeployPreview err = %v, want STATE_CORRUPTED", err)
		}
	})
}

// When the initial IAM token succeeds, the cloud rejects it with 403, and the
// retry Auth.Token refresh returns an error, verifyExistingVMFloatingIP must
// stop immediately with an error (0 TCP/SSH attempts, 0 new billable creates,
// and no extra cloud calls on the stale token) while preserving parent cancel
// and D69 budget handling.
func TestDeploy_VerifyExistingVMFloatingIP_RetryAuthTokenErrorStopsImmediately(t *testing.T) {
	const (
		vmUUID  = "00000000-0000-4000-8000-00000000e961"
		fipUUID = "00000000-0000-4000-8000-00000000e962"
		ifaceID = "00000000-0000-4000-8000-00000000e963"
		vmIP    = "192.0.2.96"
	)

	for _, rejectOn := range []string{"get_floating_ip", "get_vm_detail"} {
		t.Run(rejectOn, func(t *testing.T) {
			var mu sync.Mutex
			authCalls, fipCalls, vmDetailCalls, fipCreates := 0, 0, 0, 0
			cloud := &mockCloudAPI{
				getVMFn: func(_ context.Context, id string) (*provision.VM, error) {
					return &provision.VM{ID: id, Name: "evo-app", Status: "running"}, nil
				},
				getFloatingIPFn: func(_ context.Context, id string) (*provision.FloatingIP, error) {
					mu.Lock()
					fipCalls++
					mu.Unlock()
					if rejectOn == "get_floating_ip" {
						return nil, clerrors.New(clerrors.CodeAuthFailed, "token refused (403)", "")
					}
					return &provision.FloatingIP{
						ID:        id,
						IPAddress: vmIP,
						State:     "in_use",
						VM:        json.RawMessage(`{"id":"` + vmUUID + `"}`),
						Interface: json.RawMessage(`{"id":"` + ifaceID + `"}`),
					}, nil
				},
				getVMDetailFn: func(_ context.Context, id string) (*provision.VMDetail, error) {
					mu.Lock()
					vmDetailCalls++
					mu.Unlock()
					if rejectOn == "get_vm_detail" {
						return nil, clerrors.New(clerrors.CodeAuthFailed, "token refused (403)", "")
					}
					return &provision.VMDetail{
						ID: id, Name: "evo-app", State: "running",
						Interfaces: []provision.VMInterface{{
							ID: ifaceID, Primary: true, State: "created",
							FloatingIPID: fipUUID,
							FloatingIP:   &provision.IfaceFloatingIP{ID: fipUUID, IPAddress: vmIP, State: "in_use"},
						}},
					}, nil
				},
				createFloatingIPFn: func(_ context.Context, _ provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
					mu.Lock()
					fipCreates++
					mu.Unlock()
					return &provision.FloatingIP{ID: "fip-new", IPAddress: "192.0.2.99", State: "available"}, nil
				},
			}
			dep := newMockDeployer()
			eng, dir := newTestEngine(t, cloud, dep)
			eng.Auth = blockingAuthProvider{fn: func(context.Context) (auth.Token, error) {
				mu.Lock()
				authCalls++
				n := authCalls
				mu.Unlock()
				// Call 1: DeployVMStopped; Call 2: initial verifyExistingVMFloatingIP token.
				if n <= 2 {
					return auth.Token{Value: "tok-initial"}, nil
				}
				// Call 3: retryRefused refresh fails.
				return auth.Token{}, clerrors.New(clerrors.CodeAuthFailed, "iam refresh denied", "")
			}}
			tcpProbes := 0
			eng.SSHDial = func(context.Context, string) error {
				tcpProbes++
				return nil
			}
			sf := &state.File{Version: 1}
			sf.UpsertDeployment(state.DeploymentRecord{
				ID: vmUUID, VMID: vmUUID, VMIP: vmIP, FloatingIPID: fipUUID,
				ProjectID: eng.Config.ProjectID, Region: testZoneID, SSHUser: "user1",
				Status: "provisioned", ComposeHash: "old-hash",
			})
			if err := state.Write(state.DefaultPath(dir), sf); err != nil {
				t.Fatal(err)
			}

			err := eng.Deploy(context.Background(), newDeployOpts(t, dir))
			var ce *clerrors.CLIError
			if !stderrors.As(err, &ce) || ce.Code != clerrors.CodeAPIError || ce.Details["status"] != "partial" {
				t.Fatalf("err = %v, want API_ERROR + status=partial", err)
			}
			mu.Lock()
			gotFIPs, gotDetails, gotFIPCreates, gotAuth := fipCalls, vmDetailCalls, fipCreates, authCalls
			mu.Unlock()
			if gotAuth != 3 {
				t.Fatalf("Auth.Token calls = %d, want 3 (DeployVMStopped + initial + failed retry)", gotAuth)
			}
			if rejectOn == "get_floating_ip" && gotFIPs != 1 {
				t.Fatalf("GetFloatingIP calls = %d, want 1 (must stop immediately on retry Auth.Token error)", gotFIPs)
			}
			if rejectOn == "get_vm_detail" && gotDetails != 1 {
				t.Fatalf("GetVMDetail calls = %d, want 1 (must stop immediately on retry Auth.Token error)", gotDetails)
			}
			if tcpProbes != 0 || dep.connectCalled || cloud.createCalled || gotFIPCreates != 0 {
				t.Fatalf("side effects tcpProbes=%d ssh=%v createVM=%v createFIP=%d, want 0/false/false/0",
					tcpProbes, dep.connectCalled, cloud.createCalled, gotFIPCreates)
			}
		})
	}
}

// When the last card read in verifyExistingVMFloatingIP returns valid matching
// data only after the internal vctx deadline has already expired, verification
// must NOT return nil as confirmation: it must fail with an error, 0 TCP/SSH
// attempts, and 0 new billable creates (while preserving parent cancel and D69).
func TestDeploy_VerifyExistingVMFloatingIP_ExpiredVctxAfterLastCardReadFails(t *testing.T) {
	const (
		vmUUID  = "00000000-0000-4000-8000-00000000e971"
		fipUUID = "00000000-0000-4000-8000-00000000e972"
		ifaceID = "00000000-0000-4000-8000-00000000e973"
		vmIP    = "192.0.2.97"
	)

	t.Run("internal_vctx_expired_during_last_card_read", func(t *testing.T) {
		prevTimeout := verifyFIPTimeout
		verifyFIPTimeout = 20 * time.Millisecond
		t.Cleanup(func() { verifyFIPTimeout = prevTimeout })

		fipCreates := 0
		cloud := &mockCloudAPI{
			getVMFn: func(_ context.Context, id string) (*provision.VM, error) {
				return &provision.VM{ID: id, Name: "evo-app", Status: "running"}, nil
			},
			getFloatingIPFn: func(_ context.Context, id string) (*provision.FloatingIP, error) {
				return &provision.FloatingIP{
					ID:        id,
					IPAddress: vmIP,
					State:     "in_use",
					VM:        json.RawMessage(`{"id":"` + vmUUID + `"}`),
					Interface: json.RawMessage(`{"id":"` + ifaceID + `"}`),
				}, nil
			},
			getVMDetailFn: func(ctx context.Context, id string) (*provision.VMDetail, error) {
				// Wait until the internal vctx expires, then return a valid card.
				<-ctx.Done()
				return &provision.VMDetail{
					ID: id, Name: "evo-app", State: "running",
					Interfaces: []provision.VMInterface{{
						ID: ifaceID, Primary: true, State: "created",
						FloatingIPID: fipUUID,
						FloatingIP:   &provision.IfaceFloatingIP{ID: fipUUID, IPAddress: vmIP, State: "in_use"},
					}},
				}, nil
			},
			createFloatingIPFn: func(_ context.Context, _ provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
				fipCreates++
				return &provision.FloatingIP{ID: "fip-new", IPAddress: "192.0.2.99", State: "available"}, nil
			},
		}
		dep := newMockDeployer()
		eng, dir := newTestEngine(t, cloud, dep)
		tcpProbes := 0
		eng.SSHDial = func(context.Context, string) error {
			tcpProbes++
			return nil
		}
		sf := &state.File{Version: 1}
		sf.UpsertDeployment(state.DeploymentRecord{
			ID: vmUUID, VMID: vmUUID, VMIP: vmIP, FloatingIPID: fipUUID,
			ProjectID: eng.Config.ProjectID, Region: testZoneID, SSHUser: "user1",
			Status: "provisioned", ComposeHash: "old-hash",
		})
		if err := state.Write(state.DefaultPath(dir), sf); err != nil {
			t.Fatal(err)
		}

		err := eng.Deploy(context.Background(), newDeployOpts(t, dir))
		var ce *clerrors.CLIError
		if !stderrors.As(err, &ce) || ce.Code != clerrors.CodeAPIError || ce.Details["status"] != "partial" {
			t.Fatalf("err = %v, want API_ERROR + status=partial", err)
		}
		if tcpProbes != 0 || dep.connectCalled || cloud.createCalled || fipCreates != 0 {
			t.Fatalf("side effects tcpProbes=%d ssh=%v createVM=%v createFIP=%d, want 0/false/false/0",
				tcpProbes, dep.connectCalled, cloud.createCalled, fipCreates)
		}
	})

	t.Run("parent_cancel_and_d69_during_last_card_read", func(t *testing.T) {
		pctx, cancel := context.WithCancel(context.Background())
		cloud := &mockCloudAPI{
			getFloatingIPFn: func(_ context.Context, id string) (*provision.FloatingIP, error) {
				return &provision.FloatingIP{
					ID:        id,
					IPAddress: vmIP,
					State:     "in_use",
					VM:        json.RawMessage(`{"id":"` + vmUUID + `"}`),
					Interface: json.RawMessage(`{"id":"` + ifaceID + `"}`),
				}, nil
			},
			getVMDetailFn: func(ctx context.Context, id string) (*provision.VMDetail, error) {
				cancel()
				<-ctx.Done()
				return &provision.VMDetail{
					ID: id, Name: "evo-app", State: "running",
					Interfaces: []provision.VMInterface{{
						ID: ifaceID, Primary: true, State: "created",
						FloatingIPID: fipUUID,
						FloatingIP:   &provision.IfaceFloatingIP{ID: fipUUID, IPAddress: vmIP, State: "in_use"},
					}},
				}, nil
			},
		}
		dep := newMockDeployer()
		eng, _ := newTestEngine(t, cloud, dep)
		rec := &state.DeploymentRecord{VMID: vmUUID, VMIP: vmIP, FloatingIPID: fipUUID}
		if err := eng.VerifyDeployFloatingIP(pctx, rec); !stderrors.Is(err, context.Canceled) {
			t.Fatalf("parent cancel during last card read err = %v, want context.Canceled", err)
		}

		// D69 budget expiry during last card read returns *InProgress.
		cloud.getVMDetailFn = func(ctx context.Context, id string) (*provision.VMDetail, error) {
			<-ctx.Done()
			return &provision.VMDetail{
				ID: id, Name: "evo-app", State: "running",
				Interfaces: []provision.VMInterface{{
					ID: ifaceID, Primary: true, State: "created",
					FloatingIPID: fipUUID,
					FloatingIP:   &provision.IfaceFloatingIP{ID: fipUUID, IPAddress: vmIP, State: "in_use"},
				}},
			}, nil
		}
		eng.until = time.Now().Add(500 * time.Millisecond)
		err := eng.VerifyDeployFloatingIP(context.Background(), rec)
		var going *InProgress
		if !stderrors.As(err, &going) || going.Phase != "vm" {
			t.Fatalf("d69 expiry during last card read err = %v, want *InProgress(phase=vm)", err)
		}
	})
}

// Full matrix test for the unambiguous primary interface invariant in deploy:
// 4 deployment state combinations (only VMIP, only FloatingIPID, neither, both)
// × 3 interface primary configurations ([false, false], [true, true], [false, true]).
// Every ambiguous configuration must fail with API_ERROR + status=partial and
// 0 TCP probes, 0 SSH connects, and 0 floating IP creates; an explicit single
// primary=true interface must continue normally.
func TestDeploy_PrimaryInterfaceInvariantMatrix(t *testing.T) {
	const (
		vmUUID   = "00000000-0000-4000-8000-00000000e921"
		fipA     = "00000000-0000-4000-8000-00000000e92a"
		fipNew   = "00000000-0000-4000-8000-00000000e92b"
		iface1ID = "00000000-0000-4000-8000-00000000e923"
		iface2ID = "00000000-0000-4000-8000-00000000e924"
		vmIP     = "192.0.2.93"
	)

	type stateCase struct {
		name  string
		vmIP  string
		fipID string
	}
	states := []stateCase{
		{name: "only_vm_ip", vmIP: vmIP, fipID: ""},
		{name: "only_fip_id", vmIP: "", fipID: fipA},
		{name: "neither_ip_nor_fip", vmIP: "", fipID: ""},
		{name: "both_vm_ip_and_fip_id", vmIP: vmIP, fipID: fipA},
	}

	type primaryCfg struct {
		name   string
		p1, p2 bool
		wantOK bool
	}
	configs := []primaryCfg{
		{name: "none_primary", p1: false, p2: false, wantOK: false},
		{name: "double_primary", p1: true, p2: true, wantOK: false},
		{name: "single_explicit_primary", p1: false, p2: true, wantOK: true},
	}

	for _, st := range states {
		for _, cfg := range configs {
			t.Run(st.name+"/"+cfg.name, func(t *testing.T) {
				var fipCreates int
				var createdForIface string

				ifaces := []provision.VMInterface{
					{ID: iface1ID, Primary: cfg.p1, State: "created"},
					{ID: iface2ID, Primary: cfg.p2, State: "created"},
				}
				if st.vmIP != "" {
					// Attach the matching FIP card onto iface2ID so pre-first-SSH
					// ownership proof succeeds on explicit primary while ambiguous
					// primary configs still fail closed.
					ifaces[1].FloatingIPID = st.fipID
					ifaces[1].FloatingIP = &provision.IfaceFloatingIP{ID: st.fipID, IPAddress: vmIP, State: "in_use"}
				}

				cloud := &mockCloudAPI{
					getVMDetailFn: func(_ context.Context, id string) (*provision.VMDetail, error) {
						copied := append([]provision.VMInterface(nil), ifaces...)
						return &provision.VMDetail{
							ID:         id,
							Name:       "evo-app",
							State:      "running",
							Interfaces: copied,
						}, nil
					},
					getFloatingIPFn: func(_ context.Context, id string) (*provision.FloatingIP, error) {
						if st.name == "only_fip_id" {
							// FIP card reports only vm.id without interface.id to verify
							// recovery never confirms by VMID alone when primary is ambiguous.
							return &provision.FloatingIP{
								ID:        id,
								IPAddress: vmIP,
								State:     "in_use",
								VM:        json.RawMessage(`{"id":"` + vmUUID + `"}`),
							}, nil
						}
						return &provision.FloatingIP{
							ID:        id,
							IPAddress: vmIP,
							State:     "in_use",
							VM:        json.RawMessage(`{"id":"` + vmUUID + `"}`),
							Interface: json.RawMessage(`{"id":"` + iface2ID + `"}`),
						}, nil
					},
					createFloatingIPFn: func(_ context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
						fipCreates++
						createdForIface = req.InterfaceID
						return &provision.FloatingIP{
							ID:        fipNew,
							IPAddress: vmIP,
							State:     "in_use",
							VM:        json.RawMessage(`{"id":"` + vmUUID + `"}`),
							Interface: json.RawMessage(`{"id":"` + req.InterfaceID + `"}`),
						}, nil
					},
				}

				dep := newMockDeployer()
				eng, dir := newTestEngine(t, cloud, dep)
				tcpProbes := 0
				eng.SSHDial = func(context.Context, string) error {
					tcpProbes++
					return nil
				}

				sf := &state.File{Version: 1}
				sf.UpsertDeployment(state.DeploymentRecord{
					ID: vmUUID, VMID: vmUUID, VMIP: st.vmIP, FloatingIPID: st.fipID,
					VMName: "evo-app", ProjectID: eng.Config.ProjectID, Region: testZoneID,
					SSHUser: "user1", Status: "provisioned", ComposeHash: "old-hash",
				})
				if err := state.Write(state.DefaultPath(dir), sf); err != nil {
					t.Fatal(err)
				}

				err := eng.Deploy(context.Background(), newDeployOpts(t, dir))
				if !cfg.wantOK {
					var ce *clerrors.CLIError
					if !stderrors.As(err, &ce) || ce.Code != clerrors.CodeAPIError || ce.Details["status"] != "partial" {
						t.Fatalf("err = %v, want API_ERROR + status=partial", err)
					}
					if tcpProbes != 0 || dep.connectCalled || fipCreates != 0 {
						t.Fatalf("ambiguous side effects tcpProbes=%d ssh=%v fipCreates=%d, want 0/false/0",
							tcpProbes, dep.connectCalled, fipCreates)
					}
					return
				}

				if err != nil {
					t.Fatalf("expected explicit single primary to succeed, got %v", err)
				}
				if !dep.connectCalled || dep.connectHost != vmIP {
					t.Fatalf("SSH connect = (%v, %q), want (true, %s)", dep.connectCalled, dep.connectHost, vmIP)
				}
				if st.name == "neither_ip_nor_fip" {
					if fipCreates != 1 || createdForIface != iface2ID {
						t.Fatalf("CreateFloatingIP = (%d, iface=%q), want (1, %s)", fipCreates, createdForIface, iface2ID)
					}
				} else if fipCreates != 0 {
					t.Fatalf("unexpected CreateFloatingIP count=%d, want 0", fipCreates)
				}
			})
		}
	}
}

// Verify waitBootFIP and AssignFloatingIP (both settled-FIP and new-FIP paths,
// including interface state fallback) refuse ambiguous primary interfaces without
// confirming by VMID alone or calling CreateFloatingIP.
func TestWaitBootFIPAndAssignFloatingIP_AmbiguousPrimaryRefused(t *testing.T) {
	const (
		vmUUID   = "00000000-0000-4000-8000-00000000e931"
		fipID    = "00000000-0000-4000-8000-00000000e93a"
		iface1ID = "00000000-0000-4000-8000-00000000e933"
		iface2ID = "00000000-0000-4000-8000-00000000e934"
		vmIP     = "192.0.2.94"
	)

	configs := []struct {
		name   string
		p1, p2 bool
		wantOK bool
	}{
		{name: "none_primary", p1: false, p2: false, wantOK: false},
		{name: "double_primary", p1: true, p2: true, wantOK: false},
		{name: "single_explicit_primary", p1: false, p2: true, wantOK: true},
	}

	for _, cfg := range configs {
		t.Run("waitBootFIP/"+cfg.name, func(t *testing.T) {
			cloud := &mockCloudAPI{
				getFloatingIPFn: func(_ context.Context, id string) (*provision.FloatingIP, error) {
					return &provision.FloatingIP{
						ID:        id,
						IPAddress: vmIP,
						State:     "in_use",
						VM:        json.RawMessage(`{"id":"` + vmUUID + `"}`),
					}, nil
				},
				getVMDetailFn: func(_ context.Context, id string) (*provision.VMDetail, error) {
					return &provision.VMDetail{
						ID:    id,
						Name:  "evo-app",
						State: "running",
						Interfaces: []provision.VMInterface{
							{ID: iface1ID, Primary: cfg.p1, State: "created"},
							{ID: iface2ID, Primary: cfg.p2, State: "created"},
						},
					}, nil
				},
			}
			eng, _ := newTestEngine(t, cloud, newMockDeployer())
			ip, gotFIP, err := eng.waitBootFIP(context.Background(), &provision.FloatingIP{ID: fipID, IPAddress: vmIP, State: "attaching"}, vmUUID, eng.Config.ProjectID)
			if cfg.wantOK {
				if err != nil || ip != vmIP || gotFIP != fipID {
					t.Fatalf("waitBootFIP = (%q, %q, %v), want (%q, %q, nil)", ip, gotFIP, err, vmIP, fipID)
				}
			} else if err == nil {
				t.Fatalf("waitBootFIP unexpectedly succeeded on %s: ip=%q fip=%q", cfg.name, ip, gotFIP)
			}
		})

		t.Run("giveFloatingIP_settled_bound_fip/"+cfg.name, func(t *testing.T) {
			fipCreates := 0
			cloud := &mockCloudAPI{
				listFloatingIPsFn: func(_ context.Context, _ string) ([]*provision.FloatingIP, error) {
					return []*provision.FloatingIP{{
						ID:          fipID,
						Name:        fipName(vmUUID),
						Description: "attempt-1",
						IPAddress:   vmIP,
						State:       "in_use",
						VM:          json.RawMessage(`{"id":"` + vmUUID + `"}`),
					}}, nil
				},
				getVMDetailFn: func(_ context.Context, id string) (*provision.VMDetail, error) {
					return &provision.VMDetail{
						ID:    id,
						Name:  "evo-app",
						State: "running",
						Interfaces: []provision.VMInterface{
							{ID: iface1ID, Primary: cfg.p1, State: "created"},
							{ID: iface2ID, Primary: cfg.p2, State: "created"},
						},
					}, nil
				},
				createFloatingIPFn: func(_ context.Context, _ provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
					fipCreates++
					return &provision.FloatingIP{ID: "fip-extra", IPAddress: "192.0.2.99", State: "available"}, nil
				},
			}
			eng, _ := newTestEngine(t, cloud, newMockDeployer())
			sf := &state.File{
				Version: 1,
				LostFloatingIPs: []state.LostFloatingIP{{
					Name:        fipName(vmUUID),
					Attempt:     "attempt-1",
					ProjectID:   eng.Config.ProjectID,
					VMName:      "evo-app",
					VMID:        vmUUID,
					RequestedAt: time.Now(),
				}},
			}
			ip, gotFIP, err := eng.AssignFloatingIP(context.Background(), vmUUID, "evo-app", eng.Config.ProjectID, testZoneID, sf)
			if fipCreates != 0 {
				t.Fatalf("unexpected CreateFloatingIP count=%d, want 0", fipCreates)
			}
			if cfg.wantOK {
				if err != nil || ip != vmIP || gotFIP != fipID {
					t.Fatalf("AssignFloatingIP = (%q, %q, %v), want (%q, %q, nil)", ip, gotFIP, err, vmIP, fipID)
				}
			} else if err == nil {
				t.Fatalf("AssignFloatingIP unexpectedly succeeded on %s: ip=%q fip=%q", cfg.name, ip, gotFIP)
			}
		})

		for _, ifaceState := range []string{"created", "creating"} {
			t.Run("AssignFloatingIP_new_fip/"+ifaceState+"/"+cfg.name, func(t *testing.T) {
				fipCreates := 0
				createdForIface := ""
				cloud := &mockCloudAPI{
					getVMDetailFn: func(_ context.Context, id string) (*provision.VMDetail, error) {
						return &provision.VMDetail{
							ID:    id,
							Name:  "evo-app",
							State: "running",
							Interfaces: []provision.VMInterface{
								{ID: iface1ID, Primary: cfg.p1, State: ifaceState},
								{ID: iface2ID, Primary: cfg.p2, State: ifaceState},
							},
						}, nil
					},
					createFloatingIPFn: func(_ context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
						fipCreates++
						createdForIface = req.InterfaceID
						return &provision.FloatingIP{
							ID:        fipID,
							IPAddress: vmIP,
							State:     "in_use",
							VM:        json.RawMessage(`{"id":"` + vmUUID + `"}`),
							Interface: json.RawMessage(`{"id":"` + req.InterfaceID + `"}`),
						}, nil
					},
				}
				eng, _ := newTestEngine(t, cloud, newMockDeployer())
				sf := &state.File{Version: 1}
				ip, gotFIP, err := eng.AssignFloatingIP(context.Background(), vmUUID, "evo-app", eng.Config.ProjectID, testZoneID, sf)
				if cfg.wantOK {
					if err != nil || ip != vmIP || gotFIP != fipID || fipCreates != 1 || createdForIface != iface2ID {
						t.Fatalf("AssignFloatingIP = (%q, %q, %v, creates=%d, iface=%q), want (%q, %q, nil, 1, %q)",
							ip, gotFIP, err, fipCreates, createdForIface, vmIP, fipID, iface2ID)
					}
				} else {
					if err == nil {
						t.Fatalf("AssignFloatingIP unexpectedly succeeded on %s/%s: ip=%q fip=%q", ifaceState, cfg.name, ip, gotFIP)
					}
					if fipCreates != 0 {
						t.Fatalf("AssignFloatingIP called CreateFloatingIP %d times on %s/%s, want 0", fipCreates, ifaceState, cfg.name)
					}
				}
			})
		}
	}
}

// When GetFloatingIP returns state=in_use without structured vm or interface
// ownership, waitBootFIP must NOT treat a matching embedded primary.FloatingIP
// as proof of ownership: deploy stops before SSH with API_ERROR, status=partial,
// FloatingIPUnconfirmed=true, VMIP="", and 0 SSH attempts.
func TestDeploy_WaitBootFIP_InUseWithoutStructuredOwnerButMatchingPrimaryRejected(t *testing.T) {
	const (
		vmUUID  = "00000000-0000-4000-8000-00000000e505"
		fipUUID = "00000000-0000-4000-8000-00000000f505"
		ifaceID = "00000000-0000-4000-8000-00000000c505"
		vmIP    = "192.0.2.155"
	)

	cloud := &mockCloudAPI{
		getVMFn: func(_ context.Context, id string) (*provision.VM, error) {
			return &provision.VM{ID: id, Name: "evo-app", Status: "active", PublicIP: vmIP}, nil
		},
		getVMDetailFn: func(_ context.Context, id string) (*provision.VMDetail, error) {
			return &provision.VMDetail{
				ID:    id,
				Name:  "evo-app",
				State: "running",
				Interfaces: []provision.VMInterface{{
					ID:           ifaceID,
					Primary:      true,
					State:        "created",
					FloatingIPID: fipUUID,
					FloatingIP:   &provision.IfaceFloatingIP{ID: fipUUID, IPAddress: vmIP, State: "in_use"},
				}},
			}, nil
		},
		getFloatingIPFn: func(_ context.Context, id string) (*provision.FloatingIP, error) {
			// in_use without vm or interface binding.
			return &provision.FloatingIP{
				ID:        id,
				IPAddress: vmIP,
				State:     "in_use",
			}, nil
		},
	}
	dep := newMockDeployer()
	eng, dir := newTestEngine(t, cloud, dep)
	tcpProbes := 0
	eng.SSHDial = func(context.Context, string) error {
		tcpProbes++
		return nil
	}
	sf := &state.File{Version: 1}
	sf.UpsertDeployment(state.DeploymentRecord{
		ID:                    vmUUID,
		VMID:                  vmUUID,
		VMName:                "evo-app",
		VMIP:                  "",
		FloatingIPID:          fipUUID,
		FloatingIPUnconfirmed: true,
		ProjectID:             eng.Config.ProjectID,
		Region:                testZoneID,
		SSHUser:               "user1",
		Status:                "provisioned",
		ComposeHash:           "old-hash",
	})
	if err := state.Write(state.DefaultPath(dir), sf); err != nil {
		t.Fatal(err)
	}

	err := eng.Deploy(context.Background(), newDeployOpts(t, dir))
	var ce *clerrors.CLIError
	if !stderrors.As(err, &ce) || ce.Code != clerrors.CodeAPIError || ce.Details["status"] != "partial" {
		t.Fatalf("Deploy err = %v, want API_ERROR + status=partial", err)
	}
	if tcpProbes != 0 || dep.connectCalled || dep.uploadCalled {
		t.Fatalf("side effects tcpProbes=%d connect=%v upload=%v, want 0/false/false", tcpProbes, dep.connectCalled, dep.uploadCalled)
	}
	rec := readActive(t, dir)
	if rec == nil || !rec.FloatingIPUnconfirmed || rec.VMIP != "" || rec.FloatingIPID != fipUUID {
		t.Fatalf("state = %+v, want FloatingIPUnconfirmed=true, VMIP=\"\", FloatingIPID=%s", rec, fipUUID)
	}
}

// Reproduces production timing proportions on a 1/100 scale:
// FIPPollInterval=50ms (5s), FIPSettleTimeout=600ms (60s, 12 polls),
// PreviewLookupTimeout=200ms (20s), MCP call budget=450ms (45s).
func TestDeploy_FIPTimingBudgets_DownAndDetaching(t *testing.T) {
	const (
		vmUUID    = "00000000-0000-4000-8000-00000000e606"
		foreignVM = "00000000-0000-4000-8000-00000000b606"
		fipUUID   = "00000000-0000-4000-8000-00000000f606"
		ifaceID   = "00000000-0000-4000-8000-00000000c606"
		vmIP      = "192.0.2.166"
	)
	const (
		scaledPoll    = 50 * time.Millisecond  // 5s / 100
		scaledSettle  = 600 * time.Millisecond // 60s / 100 (12 polls)
		scaledPreview = 200 * time.Millisecond // 20s / 100
		scaledMCP     = 450 * time.Millisecond // 45s / 100
	)
	prevPreview := verifyFIPTimeout
	verifyFIPTimeout = scaledPreview
	t.Cleanup(func() { verifyFIPTimeout = prevPreview })

	makeDetail := func() *provision.VMDetail {
		return &provision.VMDetail{
			ID:    vmUUID,
			Name:  "evo-app",
			State: "running",
			Interfaces: []provision.VMInterface{{
				ID:           ifaceID,
				Primary:      true,
				State:        "created",
				FloatingIPID: fipUUID,
				FloatingIP:   &provision.IfaceFloatingIP{ID: fipUUID, IPAddress: vmIP, State: "down"},
			}},
		}
	}
	makeDownFIP := func() *provision.FloatingIP {
		return &provision.FloatingIP{
			ID:        fipUUID,
			IPAddress: vmIP,
			State:     "down",
			VM:        json.RawMessage(`{"id":"` + vmUUID + `"}`),
			Interface: json.RawMessage(`{"id":"` + ifaceID + `"}`),
		}
	}

	t.Run("steady_confirmed_down_passes_preview_and_mcp_budget_reaches_ssh", func(t *testing.T) {
		cloud := &mockCloudAPI{
			getVMFn: func(context.Context, string) (*provision.VM, error) {
				return &provision.VM{ID: vmUUID, Name: "evo-app", Status: "active", PublicIP: vmIP}, nil
			},
			getVMDetailFn: func(context.Context, string) (*provision.VMDetail, error) {
				return makeDetail(), nil
			},
			getFloatingIPFn: func(context.Context, string) (*provision.FloatingIP, error) {
				return makeDownFIP(), nil
			},
		}
		dep := newMockDeployer()
		eng, dir := newTestEngine(t, cloud, dep)
		eng.Timings.FIPPollInterval = scaledPoll
		eng.Timings.FIPSettleTimeout = scaledSettle
		eng.until = time.Now().Add(scaledMCP)

		rec := &state.DeploymentRecord{
			ID: vmUUID, VMID: vmUUID, VMName: "evo-app", VMIP: vmIP, FloatingIPID: fipUUID,
			FloatingIPUnconfirmed: true, ProjectID: eng.Config.ProjectID, Region: testZoneID,
			SSHUser: "user1", Status: "provisioned", ComposeHash: "old-hash",
		}
		if err := eng.VerifyDeployFloatingIP(context.Background(), rec); err != nil {
			t.Fatalf("VerifyDeployFloatingIP on steady confirmed down failed within 20s-scaled preview budget: %v", err)
		}

		sf := &state.File{Version: 1}
		sf.UpsertDeployment(*rec)
		if err := state.Write(state.DefaultPath(dir), sf); err != nil {
			t.Fatal(err)
		}
		eng.until = time.Now().Add(scaledMCP)
		if err := eng.Deploy(context.Background(), newDeployOpts(t, dir)); err != nil {
			t.Fatalf("Deploy on steady confirmed down failed within 45s-scaled MCP budget: %v", err)
		}
		if !dep.connectCalled || !dep.uploadCalled {
			t.Fatalf("expected SSH deploy on steady confirmed down: connect=%v upload=%v", dep.connectCalled, dep.uploadCalled)
		}
	})

	t.Run("down_then_get_error_fails_closed", func(t *testing.T) {
		var mu sync.Mutex
		gets := 0
		cloud := &mockCloudAPI{
			getVMFn: func(context.Context, string) (*provision.VM, error) {
				return &provision.VM{ID: vmUUID, Name: "evo-app", Status: "active", PublicIP: vmIP}, nil
			},
			getVMDetailFn: func(context.Context, string) (*provision.VMDetail, error) {
				return makeDetail(), nil
			},
			getFloatingIPFn: func(context.Context, string) (*provision.FloatingIP, error) {
				mu.Lock()
				gets++
				n := gets
				mu.Unlock()
				if n == 1 {
					return makeDownFIP(), nil
				}
				return nil, clerrors.New(clerrors.CodeAPIError, "502 bad gateway", "")
			},
		}
		dep := newMockDeployer()
		eng, dir := newTestEngine(t, cloud, dep)
		eng.Timings.FIPPollInterval = scaledPoll
		eng.Timings.FIPSettleTimeout = scaledSettle
		eng.until = time.Now().Add(scaledMCP)
		sf := &state.File{Version: 1}
		sf.UpsertDeployment(state.DeploymentRecord{
			ID: vmUUID, VMID: vmUUID, VMName: "evo-app", VMIP: vmIP, FloatingIPID: fipUUID,
			FloatingIPUnconfirmed: true, ProjectID: eng.Config.ProjectID, Region: testZoneID,
			SSHUser: "user1", Status: "provisioned", ComposeHash: "old-hash",
		})
		if err := state.Write(state.DefaultPath(dir), sf); err != nil {
			t.Fatal(err)
		}
		err := eng.Deploy(context.Background(), newDeployOpts(t, dir))
		var ce *clerrors.CLIError
		if !stderrors.As(err, &ce) || ce.Code != clerrors.CodeAPIError || ce.Details["status"] != "partial" {
			t.Fatalf("down->GET error err = %v, want API_ERROR + status=partial", err)
		}
		if dep.connectCalled || dep.uploadCalled {
			t.Fatalf("down->GET error reached SSH: connect=%v upload=%v", dep.connectCalled, dep.uploadCalled)
		}
	})

	t.Run("down_then_foreign_owner_fails_closed", func(t *testing.T) {
		var mu sync.Mutex
		gets := 0
		cloud := &mockCloudAPI{
			getVMFn: func(context.Context, string) (*provision.VM, error) {
				return &provision.VM{ID: vmUUID, Name: "evo-app", Status: "active", PublicIP: vmIP}, nil
			},
			getVMDetailFn: func(context.Context, string) (*provision.VMDetail, error) {
				return makeDetail(), nil
			},
			getFloatingIPFn: func(context.Context, string) (*provision.FloatingIP, error) {
				mu.Lock()
				gets++
				n := gets
				mu.Unlock()
				if n == 1 {
					return makeDownFIP(), nil
				}
				return &provision.FloatingIP{
					ID:        fipUUID,
					IPAddress: vmIP,
					State:     "in_use",
					VM:        json.RawMessage(`{"id":"` + foreignVM + `"}`),
				}, nil
			},
		}
		dep := newMockDeployer()
		eng, dir := newTestEngine(t, cloud, dep)
		eng.Timings.FIPPollInterval = scaledPoll
		eng.Timings.FIPSettleTimeout = scaledSettle
		eng.until = time.Now().Add(scaledMCP)
		sf := &state.File{Version: 1}
		sf.UpsertDeployment(state.DeploymentRecord{
			ID: vmUUID, VMID: vmUUID, VMName: "evo-app", VMIP: vmIP, FloatingIPID: fipUUID,
			FloatingIPUnconfirmed: true, ProjectID: eng.Config.ProjectID, Region: testZoneID,
			SSHUser: "user1", Status: "provisioned", ComposeHash: "old-hash",
		})
		if err := state.Write(state.DefaultPath(dir), sf); err != nil {
			t.Fatal(err)
		}
		err := eng.Deploy(context.Background(), newDeployOpts(t, dir))
		var ce *clerrors.CLIError
		if !stderrors.As(err, &ce) || ce.Code != clerrors.CodeAPIError || ce.Details["status"] != "partial" {
			t.Fatalf("down->foreign owner err = %v, want API_ERROR + status=partial", err)
		}
		if dep.connectCalled || dep.uploadCalled {
			t.Fatalf("down->foreign owner reached SSH: connect=%v upload=%v", dep.connectCalled, dep.uploadCalled)
		}
	})

	t.Run("steady_detaching_in_mcp_budget_returns_definitive_partial_without_loop", func(t *testing.T) {
		fipCreates := 0
		cloud := &mockCloudAPI{
			getVMFn: func(context.Context, string) (*provision.VM, error) {
				return &provision.VM{ID: vmUUID, Name: "evo-app", Status: "active"}, nil
			},
			getVMDetailFn: func(context.Context, string) (*provision.VMDetail, error) {
				return &provision.VMDetail{
					ID:    vmUUID,
					Name:  "evo-app",
					State: "running",
					Interfaces: []provision.VMInterface{{
						ID:           ifaceID,
						Primary:      true,
						State:        "created",
						FloatingIPID: fipUUID,
						FloatingIP:   &provision.IfaceFloatingIP{ID: fipUUID, IPAddress: vmIP, State: "detaching"},
					}},
				}, nil
			},
			getFloatingIPFn: func(context.Context, string) (*provision.FloatingIP, error) {
				return &provision.FloatingIP{
					ID:        fipUUID,
					IPAddress: vmIP,
					State:     "detaching",
					VM:        json.RawMessage(`{"id":"` + vmUUID + `"}`),
					Interface: json.RawMessage(`{"id":"` + ifaceID + `"}`),
				}, nil
			},
			createFloatingIPFn: func(context.Context, provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
				fipCreates++
				return nil, clerrors.New(clerrors.CodeAPIError, "unexpected createFIP", "")
			},
		}
		dep := newMockDeployer()
		eng, dir := newTestEngine(t, cloud, dep)
		eng.Timings.FIPPollInterval = scaledPoll
		eng.Timings.FIPSettleTimeout = scaledSettle
		eng.until = time.Now().Add(scaledMCP)
		sf := &state.File{Version: 1}
		sf.UpsertDeployment(state.DeploymentRecord{
			ID: vmUUID, VMID: vmUUID, VMName: "evo-app", VMIP: "", FloatingIPID: fipUUID,
			FloatingIPUnconfirmed: true, ProjectID: eng.Config.ProjectID, Region: testZoneID,
			SSHUser: "user1", Status: "provisioned", ComposeHash: "old-hash",
		})
		if err := state.Write(state.DefaultPath(dir), sf); err != nil {
			t.Fatal(err)
		}

		err := eng.Deploy(context.Background(), newDeployOpts(t, dir))
		var going *InProgress
		if stderrors.As(err, &going) {
			t.Fatalf("steady detaching returned *InProgress (%+v) instead of definitive API_ERROR/partial", going)
		}
		var ce *clerrors.CLIError
		if !stderrors.As(err, &ce) || ce.Code != clerrors.CodeAPIError || ce.Details["status"] != "partial" {
			t.Fatalf("steady detaching err = %v, want API_ERROR + status=partial", err)
		}
		if dep.connectCalled || dep.uploadCalled || cloud.createCalled || fipCreates != 0 {
			t.Fatalf("side effects connect=%v upload=%v createVM=%v createFIP=%d, want false/false/false/0",
				dep.connectCalled, dep.uploadCalled, cloud.createCalled, fipCreates)
		}
		rec := readActive(t, dir)
		if rec == nil || !rec.FloatingIPUnconfirmed || rec.VMIP != "" || rec.FloatingIPID != fipUUID {
			t.Fatalf("state = %+v, want FloatingIPUnconfirmed=true, VMIP=\"\", FloatingIPID=%s", rec, fipUUID)
		}
	})
}

// WaitBootFIP must apply the exact same consecutive-"down" sufficiency
// predicate inside the polling loop and in the post-loop final branch: a single
// "down" read on the 12th (final) iteration must NOT be accepted, while 2 clean
// reads under tight call budget and 3 stable clean reads succeed (with
// down->error and down->foreign-owner transitions still rejected).
func TestWaitBootFIP_DownConfirmCountPredicate(t *testing.T) {
	const (
		vmUUID    = "00000000-0000-4000-8000-00000000c201"
		foreignVM = "00000000-0000-4000-8000-00000000c299"
		fipUUID   = "00000000-0000-4000-8000-00000000d201"
		ifaceID   = "00000000-0000-4000-8000-00000000e201"
		vmIP      = "203.0.113.221"
	)

	makeDetail := func(state string) *provision.VMDetail {
		return &provision.VMDetail{
			ID:    vmUUID,
			Name:  "evo-app",
			State: "running",
			Interfaces: []provision.VMInterface{{
				ID:           ifaceID,
				Primary:      true,
				State:        "created",
				FloatingIPID: fipUUID,
				FloatingIP:   &provision.IfaceFloatingIP{ID: fipUUID, IPAddress: vmIP, State: state},
			}},
		}
	}
	makeFIP := func(state, ownerVM string) *provision.FloatingIP {
		f := &provision.FloatingIP{
			ID:        fipUUID,
			Name:      "fip-" + vmUUID,
			IPAddress: vmIP,
			State:     state,
		}
		if ownerVM != "" {
			f.VM = json.RawMessage(`{"id":"` + ownerVM + `"}`)
			if ownerVM == vmUUID {
				f.Interface = json.RawMessage(`{"id":"` + ifaceID + `"}`)
			}
		}
		return f
	}

	t.Run("single_down_only_on_12th_iteration_rejected", func(t *testing.T) {
		var mu sync.Mutex
		gets := 0
		cloud := &mockCloudAPI{
			getVMFn: func(context.Context, string) (*provision.VM, error) {
				return &provision.VM{ID: vmUUID, Name: "evo-app", Status: "active"}, nil
			},
			getVMDetailFn: func(context.Context, string) (*provision.VMDetail, error) {
				return makeDetail("down"), nil
			},
			getFloatingIPFn: func(context.Context, string) (*provision.FloatingIP, error) {
				mu.Lock()
				gets++
				n := gets
				mu.Unlock()
				if n < 12 {
					return makeFIP("attaching", vmUUID), nil
				}
				return makeFIP("down", vmUUID), nil
			},
		}
		dep := newMockDeployer()
		eng, dir := newTestEngine(t, cloud, dep)
		eng.Timings.FIPPollInterval = time.Millisecond

		// Direct WaitBootFIP must reject with API_ERROR (exit 5).
		ip, id, err := eng.WaitBootFIP(context.Background(), &provision.FloatingIP{ID: fipUUID, IPAddress: vmIP, State: "attaching"}, vmUUID, eng.Config.ProjectID)
		if err == nil || clerrors.Reason(err) != clerrors.CodeAPIError || clerrors.ExitCode(err) != clerrors.ExitAPI || ip != "" || id != fipUUID {
			t.Fatalf("WaitBootFIP = (%q, %q, %v) exit=%d, want (\"\", %s, API_ERROR exit 5)", ip, id, err, clerrors.ExitCode(err), fipUUID)
		}
		mu.Lock()
		gotCalls := gets
		mu.Unlock()
		if gotCalls != 12 {
			t.Fatalf("WaitBootFIP GET calls = %d, want 12", gotCalls)
		}

		// End-to-end fresh Deploy with the exact same sequence (bootFIP created
		// available, then WaitBootFIP gets 11 "attaching" + 1 "down" on the 12th
		// iteration) must stop with API_ERROR/partial and 0 SSH.
		mu.Lock()
		gets = 0
		mu.Unlock()
		cloud.createFloatingIPFn = func(context.Context, provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
			return &provision.FloatingIP{ID: fipUUID, Name: "fip-" + vmUUID, IPAddress: vmIP, State: "available"}, nil
		}
		cloud.createVMFn = func(context.Context, provision.CreateVMRequest) (*provision.VM, error) {
			return &provision.VM{ID: vmUUID, Name: "evo-app", Status: "creating"}, nil
		}
		derr := eng.Deploy(context.Background(), newDeployOpts(t, dir))
		var ce *clerrors.CLIError
		if !stderrors.As(derr, &ce) || ce.Code != clerrors.CodeAPIError || clerrors.ExitCode(derr) != clerrors.ExitAPI || ce.Details["status"] != "partial" {
			t.Fatalf("Deploy err = %v (exit %d), want API_ERROR (exit 5) + status=partial", derr, clerrors.ExitCode(derr))
		}
		if dep.connectCalled || dep.uploadCalled {
			t.Fatalf("single down on last iteration reached SSH: connect=%v upload=%v", dep.connectCalled, dep.uploadCalled)
		}
		rec := readActive(t, dir)
		if rec == nil || rec.VMIP != "" || rec.FloatingIPID != fipUUID || !rec.FloatingIPUnconfirmed {
			t.Fatalf("state after Deploy = %+v, want VMIP=\"\" FloatingIPID=%s FloatingIPUnconfirmed=true", rec, fipUUID)
		}
	})

	t.Run("two_reads_under_tight_budget_accepted", func(t *testing.T) {
		var mu sync.Mutex
		gets := 0
		cloud := &mockCloudAPI{
			getVMDetailFn: func(context.Context, string) (*provision.VMDetail, error) {
				return makeDetail("down"), nil
			},
			getFloatingIPFn: func(context.Context, string) (*provision.FloatingIP, error) {
				mu.Lock()
				gets++
				mu.Unlock()
				return makeFIP("down", vmUUID), nil
			},
		}
		eng, _ := newTestEngine(t, cloud, newMockDeployer())
		eng.Timings.FIPPollInterval = 40 * time.Millisecond
		// Budget allows 1 sleep (40ms) to collect 2 reads, then lacks budget for a 3rd.
		ctx, cancel := context.WithTimeout(context.Background(), 75*time.Millisecond)
		defer cancel()

		ip, id, err := eng.WaitBootFIP(ctx, &provision.FloatingIP{ID: fipUUID, IPAddress: vmIP, State: "down"}, vmUUID, eng.Config.ProjectID)
		if err != nil || ip != vmIP || id != fipUUID {
			t.Fatalf("WaitBootFIP(tight budget, 2 down) = (%q, %q, %v), want (%q, %q, nil)", ip, id, err, vmIP, fipUUID)
		}
		mu.Lock()
		gotCalls := gets
		mu.Unlock()
		if gotCalls != 2 {
			t.Fatalf("WaitBootFIP tight-budget GET calls = %d, want 2", gotCalls)
		}
	})

	t.Run("three_stable_down_reads_accepted", func(t *testing.T) {
		var mu sync.Mutex
		gets := 0
		cloud := &mockCloudAPI{
			getVMDetailFn: func(context.Context, string) (*provision.VMDetail, error) {
				return makeDetail("down"), nil
			},
			getFloatingIPFn: func(context.Context, string) (*provision.FloatingIP, error) {
				mu.Lock()
				gets++
				mu.Unlock()
				return makeFIP("down", vmUUID), nil
			},
		}
		eng, _ := newTestEngine(t, cloud, newMockDeployer())
		eng.Timings.FIPPollInterval = time.Millisecond

		ip, id, err := eng.WaitBootFIP(context.Background(), &provision.FloatingIP{ID: fipUUID, IPAddress: vmIP, State: "down"}, vmUUID, eng.Config.ProjectID)
		if err != nil || ip != vmIP || id != fipUUID {
			t.Fatalf("WaitBootFIP(3 down) = (%q, %q, %v), want (%q, %q, nil)", ip, id, err, vmIP, fipUUID)
		}
		mu.Lock()
		gotCalls := gets
		mu.Unlock()
		if gotCalls != confirmedDownPolls {
			t.Fatalf("WaitBootFIP stable GET calls = %d, want %d", gotCalls, confirmedDownPolls)
		}
	})

	for _, tc := range []struct {
		name   string
		second *provision.FloatingIP
	}{
		{"down_to_error_rejected", makeFIP("error", vmUUID)},
		{"down_to_foreign_owner_rejected", makeFIP("in_use", foreignVM)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			gets := 0
			cloud := &mockCloudAPI{
				getVMDetailFn: func(context.Context, string) (*provision.VMDetail, error) {
					return makeDetail("down"), nil
				},
				getFloatingIPFn: func(context.Context, string) (*provision.FloatingIP, error) {
					mu.Lock()
					gets++
					n := gets
					mu.Unlock()
					if n == 1 {
						return makeFIP("down", vmUUID), nil
					}
					return tc.second, nil
				},
			}
			eng, _ := newTestEngine(t, cloud, newMockDeployer())
			eng.Timings.FIPPollInterval = time.Millisecond

			ip, id, err := eng.WaitBootFIP(context.Background(), &provision.FloatingIP{ID: fipUUID, IPAddress: vmIP, State: "down"}, vmUUID, eng.Config.ProjectID)
			if err == nil || clerrors.Reason(err) != clerrors.CodeAPIError || clerrors.ExitCode(err) != clerrors.ExitAPI || ip != "" || id != fipUUID {
				t.Fatalf("WaitBootFIP(%s) = (%q, %q, %v) exit=%d, want (\"\", %s, API_ERROR exit 5)", tc.name, ip, id, err, clerrors.ExitCode(err), fipUUID)
			}
		})
	}
}

// When the latest confirmed floating IP card omits IPAddress (""),
// deploy must never silently return a previously seen IP (knownIP/fallbackIP)
// without confirming the address on the VM's unambiguous primary interface.
func TestDeploy_EmptyCurIPAddressRequiresPrimaryInterfaceConfirmation(t *testing.T) {
	const (
		vmUUID       = "00000000-0000-4000-8000-00000000e501"
		fipUUID      = "00000000-0000-4000-8000-00000000f501"
		primaryIface = "00000000-0000-4000-8000-00000000a501"
		prevIP       = "203.0.113.55"
		otherIP      = "203.0.113.99"
	)

	unconfirmedDetail := &provision.VMDetail{
		ID: vmUUID,
		Interfaces: []provision.VMInterface{{
			ID:        primaryIface,
			IPAddress: "10.0.0.10",
			Primary:   true,
			State:     "created",
		}},
	}
	confirmedDetail := func(ip string) *provision.VMDetail {
		return &provision.VMDetail{
			ID: vmUUID,
			Interfaces: []provision.VMInterface{{
				ID:           primaryIface,
				IPAddress:    "10.0.0.10",
				Primary:      true,
				State:        "created",
				FloatingIPID: fipUUID,
				FloatingIP:   &provision.IfaceFloatingIP{ID: fipUUID, IPAddress: ip, State: "in_use"},
			}},
		}
	}
	confirmedCardEmptyIP := func() *provision.FloatingIP {
		return &provision.FloatingIP{
			ID:        fipUUID,
			IPAddress: "",
			State:     "in_use",
			VM:        json.RawMessage(`{"id":"` + vmUUID + `"}`),
			Interface: json.RawMessage(`{"id":"` + primaryIface + `"}`),
		}
	}

	negCases := []struct {
		name  string
		setup func() provision.CloudAPI
	}{
		{
			name: "late_reservation_empty_ip_unconfirmed_primary",
			setup: func() provision.CloudAPI {
				var createCalls int
				return &mockCloudAPI{
					createVMFn: func(context.Context, provision.CreateVMRequest) (*provision.VM, error) {
						return &provision.VM{ID: vmUUID, Name: "evo-app", Status: "active"}, nil
					},
					getVMFn: func(context.Context, string) (*provision.VM, error) {
						return &provision.VM{ID: vmUUID, Name: "evo-app", Status: "active"}, nil
					},
					getVMDetailFn: func(context.Context, string) (*provision.VMDetail, error) {
						return unconfirmedDetail, nil
					},
					createFloatingIPFn: func(_ context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
						createCalls++
						if createCalls == 1 {
							return nil, clerrors.Wrap(clerrors.CodeAPIError, "bad request", "", &provision.StatusError{Status: 400, Body: "bad"})
						}
						return &provision.FloatingIP{
							ID:        fipUUID,
							Name:      req.Name,
							IPAddress: prevIP,
							State:     "attaching",
							Interface: json.RawMessage(`{"id":"` + primaryIface + `"}`),
						}, nil
					},
					getFloatingIPFn: func(context.Context, string) (*provision.FloatingIP, error) {
						return confirmedCardEmptyIP(), nil
					},
				}
			},
		},
		{
			name: "put_success_empty_ip_unconfirmed_primary",
			setup: func() provision.CloudAPI {
				return &fipAttachTestCloud{
					mockCloudAPI: &mockCloudAPI{},
					vmID:         vmUUID,
					vmDetail:     unconfirmedDetail,
					fip:          &provision.FloatingIP{ID: fipUUID, IPAddress: prevIP, State: "available"},
					putResp:      confirmedCardEmptyIP(),
					afterPut:     confirmedCardEmptyIP(),
				}
			},
		},
		{
			name: "put_404_control_get_empty_ip_unconfirmed_primary",
			setup: func() provision.CloudAPI {
				return &fipAttachTestCloud{
					mockCloudAPI: &mockCloudAPI{},
					vmID:         vmUUID,
					vmDetail:     unconfirmedDetail,
					fip:          &provision.FloatingIP{ID: fipUUID, IPAddress: prevIP, State: "available"},
					attachErr:    &provision.StatusError{Status: 404, Body: "not found"},
					afterPut:     confirmedCardEmptyIP(),
				}
			},
		},
		{
			name: "put_500_control_get_empty_ip_unconfirmed_primary",
			setup: func() provision.CloudAPI {
				return &fipAttachTestCloud{
					mockCloudAPI: &mockCloudAPI{},
					vmID:         vmUUID,
					vmDetail:     unconfirmedDetail,
					fip:          &provision.FloatingIP{ID: fipUUID, IPAddress: prevIP, State: "available"},
					attachErr:    &provision.StatusError{Status: 500, Body: "internal error"},
					afterPut:     confirmedCardEmptyIP(),
				}
			},
		},
		{
			name: "control_get_after_attaching_put_empty_ip_unconfirmed_primary",
			setup: func() provision.CloudAPI {
				return &fipAttachTestCloud{
					mockCloudAPI: &mockCloudAPI{},
					vmID:         vmUUID,
					vmDetail:     unconfirmedDetail,
					fip:          &provision.FloatingIP{ID: fipUUID, IPAddress: prevIP, State: "available"},
					putResp:      &provision.FloatingIP{ID: fipUUID, IPAddress: "", State: "attaching"},
					afterPut:     confirmedCardEmptyIP(),
				}
			},
		},
		{
			name: "control_get_empty_ip_primary_ip_mismatches_expected",
			setup: func() provision.CloudAPI {
				return &fipAttachTestCloud{
					mockCloudAPI: &mockCloudAPI{},
					vmID:         vmUUID,
					vmDetail:     confirmedDetail(otherIP),
					fip:          &provision.FloatingIP{ID: fipUUID, IPAddress: prevIP, State: "available"},
					putResp:      &provision.FloatingIP{ID: fipUUID, IPAddress: "", State: "attaching"},
					afterPut:     confirmedCardEmptyIP(),
				}
			},
		},
	}

	for _, tc := range negCases {
		t.Run(tc.name, func(t *testing.T) {
			cloud := tc.setup()
			dep, connects, uploads := newCountingMockDeployer()
			eng, dir := newTestEngine(t, &mockCloudAPI{}, dep)
			eng.Cloud = cloud
			opts := newDeployOpts(t, dir)

			err := eng.Deploy(context.Background(), opts)
			var ce *clerrors.CLIError
			if !stderrors.As(err, &ce) || ce.Code != clerrors.CodeAPIError || clerrors.ExitCode(err) != clerrors.ExitAPI || ce.Details["status"] != "partial" {
				t.Fatalf("Deploy err = %v (reason=%s exit=%d), want API_ERROR exit 5 status=partial", err, clerrors.Reason(err), clerrors.ExitCode(err))
			}
			if connects.Load() != 0 || uploads.Load() != 0 {
				t.Fatalf("SSH must not run on unconfirmed empty IP: connect=%d upload=%d", connects.Load(), uploads.Load())
			}
			rec := readActive(t, dir)
			if rec == nil || rec.VMID != vmUUID || rec.FloatingIPID != fipUUID || rec.VMIP != "" || !rec.FloatingIPUnconfirmed {
				t.Fatalf("state = %+v, want VMID=%s FloatingIPID=%s VMIP=\"\" FloatingIPUnconfirmed=true", rec, vmUUID, fipUUID)
			}
		})
	}

	t.Run("positive_control_get_empty_ip_confirmed_by_primary_interface", func(t *testing.T) {
		cloud := &fipAttachTestCloud{
			mockCloudAPI: &mockCloudAPI{},
			vmID:         vmUUID,
			vmDetail:     confirmedDetail(prevIP),
			fip:          &provision.FloatingIP{ID: fipUUID, IPAddress: prevIP, State: "available"},
			putResp:      &provision.FloatingIP{ID: fipUUID, IPAddress: "", State: "attaching"},
			afterPut:     confirmedCardEmptyIP(),
		}
		dep, connects, uploads := newCountingMockDeployer()
		eng, dir := newTestEngine(t, &mockCloudAPI{}, dep)
		eng.Cloud = cloud
		if err := eng.Deploy(context.Background(), newDeployOpts(t, dir)); err != nil {
			t.Fatalf("Deploy with primary-confirmed IP failed: %v", err)
		}
		if connects.Load() == 0 || uploads.Load() == 0 {
			t.Fatalf("expected SSH deploy on primary-confirmed IP, got connect=%d upload=%d", connects.Load(), uploads.Load())
		}
		rec := readActive(t, dir)
		if rec == nil || rec.VMIP != prevIP || rec.FloatingIPID != fipUUID || rec.FloatingIPUnconfirmed {
			t.Fatalf("state = %+v, want VMIP=%s FloatingIPID=%s FloatingIPUnconfirmed=false", rec, prevIP, fipUUID)
		}
	})
}

// Three consecutive "down" reads with matching VM ID but empty
// interfaces (or missing VM detail) must be rejected with API_ERROR (exit 5,
// partial, 0 SSH), whereas an unambiguous confirmed primary interface succeeds.
func TestWaitBootFIP_DownRequiresConfirmedPrimaryInterface(t *testing.T) {
	const (
		vmUUID       = "00000000-0000-4000-8000-00000000e503"
		fipUUID      = "00000000-0000-4000-8000-00000000f503"
		primaryIface = "00000000-0000-4000-8000-00000000a503"
		vmIP         = "203.0.113.53"
	)

	makeDownFIP := func() *provision.FloatingIP {
		return &provision.FloatingIP{
			ID:        fipUUID,
			IPAddress: vmIP,
			State:     "down",
			VM:        json.RawMessage(`{"id":"` + vmUUID + `"}`),
		}
	}

	for _, tc := range []struct {
		name   string
		detail *provision.VMDetail
	}{
		{"empty_interfaces", &provision.VMDetail{ID: vmUUID, Interfaces: nil}},
		{"nil_vm_detail", nil},
	} {
		t.Run("negative_"+tc.name, func(t *testing.T) {
			cloud := &mockCloudAPI{
				createVMFn: func(context.Context, provision.CreateVMRequest) (*provision.VM, error) {
					return &provision.VM{ID: vmUUID, Name: "evo-app", Status: "active"}, nil
				},
				getVMFn: func(context.Context, string) (*provision.VM, error) {
					return &provision.VM{ID: vmUUID, Name: "evo-app", Status: "active"}, nil
				},
				getVMDetailFn: func(context.Context, string) (*provision.VMDetail, error) {
					return tc.detail, nil
				},
				createFloatingIPFn: func(context.Context, provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
					return &provision.FloatingIP{ID: fipUUID, IPAddress: vmIP, State: "available"}, nil
				},
				getFloatingIPFn: func(context.Context, string) (*provision.FloatingIP, error) {
					return makeDownFIP(), nil
				},
			}
			dep, connects, uploads := newCountingMockDeployer()
			eng, dir := newTestEngine(t, cloud, dep)
			opts := newDeployOpts(t, dir)

			err := eng.Deploy(context.Background(), opts)
			var ce *clerrors.CLIError
			if !stderrors.As(err, &ce) || ce.Code != clerrors.CodeAPIError || clerrors.ExitCode(err) != clerrors.ExitAPI || ce.Details["status"] != "partial" {
				t.Fatalf("Deploy(%s) err = %v (reason=%s exit=%d), want API_ERROR exit 5 status=partial", tc.name, err, clerrors.Reason(err), clerrors.ExitCode(err))
			}
			if connects.Load() != 0 || uploads.Load() != 0 {
				t.Fatalf("Deploy(%s) reached SSH on down without primary interface: connect=%d upload=%d", tc.name, connects.Load(), uploads.Load())
			}
			rec := readActive(t, dir)
			if rec == nil || rec.VMIP != "" || rec.FloatingIPID != fipUUID || !rec.FloatingIPUnconfirmed {
				t.Fatalf("Deploy(%s) state = %+v, want VMIP=\"\" FloatingIPID=%s FloatingIPUnconfirmed=true", tc.name, rec, fipUUID)
			}
		})
	}

	t.Run("positive_unambiguous_primary_interface", func(t *testing.T) {
		cloud := &mockCloudAPI{
			createVMFn: func(context.Context, provision.CreateVMRequest) (*provision.VM, error) {
				return &provision.VM{ID: vmUUID, Name: "evo-app", Status: "active"}, nil
			},
			getVMFn: func(context.Context, string) (*provision.VM, error) {
				return &provision.VM{ID: vmUUID, Name: "evo-app", Status: "active"}, nil
			},
			getVMDetailFn: func(context.Context, string) (*provision.VMDetail, error) {
				return &provision.VMDetail{
					ID: vmUUID,
					Interfaces: []provision.VMInterface{{
						ID:           primaryIface,
						IPAddress:    "10.0.0.10",
						Primary:      true,
						State:        "created",
						FloatingIPID: fipUUID,
						FloatingIP:   &provision.IfaceFloatingIP{ID: fipUUID, IPAddress: vmIP, State: "down"},
					}},
				}, nil
			},
			createFloatingIPFn: func(context.Context, provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
				return &provision.FloatingIP{ID: fipUUID, IPAddress: vmIP, State: "available"}, nil
			},
			getFloatingIPFn: func(context.Context, string) (*provision.FloatingIP, error) {
				return &provision.FloatingIP{
					ID:        fipUUID,
					IPAddress: vmIP,
					State:     "down",
					VM:        json.RawMessage(`{"id":"` + vmUUID + `"}`),
					Interface: json.RawMessage(`{"id":"` + primaryIface + `"}`),
				}, nil
			},
		}
		dep, connects, uploads := newCountingMockDeployer()
		eng, dir := newTestEngine(t, &mockCloudAPI{}, dep)
		eng.Cloud = cloud
		if err := eng.Deploy(context.Background(), newDeployOpts(t, dir)); err != nil {
			t.Fatalf("Deploy(down with confirmed primary interface) failed: %v", err)
		}
		if connects.Load() == 0 || uploads.Load() == 0 {
			t.Fatalf("expected SSH deploy on confirmed primary down, got connect=%d upload=%d", connects.Load(), uploads.Load())
		}
	})
}

func previewParamString(t *testing.T, p *CreatePreview, key string) string {
	t.Helper()
	if p == nil {
		t.Fatal("nil CreatePreview")
	}
	for _, param := range p.Params {
		if param.Key == key {
			s, _ := param.Value.(string)
			return s
		}
	}
	t.Fatalf("preview missing param %q: %+v", key, p.Params)
	return ""
}

// With a lost-FIP mark on the base name, DeployPreview at second t and Deploy
// at second t+1 use the exact same floating IP name, and IsBootFIPOf/IsEvoFIPOf
// recognize it.
func TestDeploy_PreviewAndCreateMatchWithLostMarkAcrossSeconds(t *testing.T) {
	origNow := clock.Now
	t.Cleanup(func() { clock.Now = origNow })

	var calls fipCalls
	cloud := &mockCloudAPI{createFloatingIPFn: func(_ context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
		calls.record(req)
		return &provision.FloatingIP{ID: "fip-2", Name: req.Name, IPAddress: "203.0.113.10", State: "available"}, nil
	}}
	eng, dir := newTestEngine(t, cloud, newMockDeployer())
	opts := newDeployOpts(t, dir)
	eng.Config.ComposeFile = opts.ComposeFile
	eng.Config.ProjectName = "demo"
	vmName := vmNameFor("demo")
	base := provision.DefaultBootFIPName(vmName)

	sf := &state.File{}
	floatingip.Note(sf, state.LostFloatingIP{
		Name:      base,
		Attempt:   "evo-fip-lost",
		ProjectID: eng.Config.ProjectID,
		VMName:    vmName,
		Answered:  true,
	})
	if err := state.Write(state.DefaultPath(dir), sf); err != nil {
		t.Fatal(err)
	}

	t1 := time.Unix(1792000100, 0)
	clock.Now = func() time.Time { return t1 }
	preview, err := eng.DeployPreview(context.Background(), "")
	if err != nil {
		t.Fatalf("DeployPreview: %v", err)
	}
	previewName := previewParamString(t, preview, "floating_ip_name")
	if previewName == "" || previewName == base {
		t.Fatalf("preview floating_ip_name = %q, want a distinct fallback from %q", previewName, base)
	}

	clock.Now = func() time.Time { return t1.Add(time.Second) }
	if err := eng.Deploy(context.Background(), opts); err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	if len(calls.reqs) != 1 {
		t.Fatalf("CreateFloatingIP called %d times, want 1", len(calls.reqs))
	}
	got := calls.reqs[0].Name
	if got != previewName {
		t.Fatalf("CreateFloatingIP Name = %q, want preview floating_ip_name %q", got, previewName)
	}
	if !provision.IsBootFIPOf(got, vmName) || !provision.IsEvoFIPOf(got, "", vmName) {
		t.Fatalf("created name %q not recognized for VM %q", got, vmName)
	}
}

// When the upfront boot FIP reserve is refused and deploy falls back to
// giveFloatingIP after VM boot, the after-boot CreateFloatingIP still uses
// the floating_ip_name announced in DeployPreview (and passes IsBootFIPOf /
// IsEvoFIPOf), both with and without an existing lost-FIP mark.
func TestDeploy_BootFIPRefused_FallbackUsesPreviewName(t *testing.T) {
	origNow := clock.Now
	t.Cleanup(func() { clock.Now = origNow })

	for _, withMark := range []bool{false, true} {
		name := "clean"
		if withMark {
			name = "with_lost_mark"
		}
		t.Run(name, func(t *testing.T) {
			var calls fipCalls
			cloud := &mockCloudAPI{createFloatingIPFn: func(_ context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
				if calls.record(req) == 1 {
					return nil, clerrors.Wrap(clerrors.CodeAPIError, "bad request", "", &provision.StatusError{Status: 400, Body: "bad"})
				}
				return &provision.FloatingIP{ID: "fip-late", Name: req.Name, IPAddress: "203.0.113.11", State: "in_use", VM: json.RawMessage(`{"id":"vm-123"}`)}, nil
			}}
			eng, dir := newTestEngine(t, cloud, newMockDeployer())
			opts := newDeployOpts(t, dir)
			eng.Config.ComposeFile = opts.ComposeFile
			eng.Config.ProjectName = "demo"
			vmName := vmNameFor("demo")
			base := provision.DefaultBootFIPName(vmName)

			if withMark {
				sf := &state.File{}
				floatingip.Note(sf, state.LostFloatingIP{
					Name:      base,
					Attempt:   "evo-fip-lost",
					ProjectID: eng.Config.ProjectID,
					VMName:    vmName,
					Answered:  true,
				})
				if err := state.Write(state.DefaultPath(dir), sf); err != nil {
					t.Fatal(err)
				}
			}

			t1 := time.Unix(1792000200, 0)
			clock.Now = func() time.Time { return t1 }
			preview, err := eng.DeployPreview(context.Background(), "")
			if err != nil {
				t.Fatalf("DeployPreview: %v", err)
			}
			previewName := previewParamString(t, preview, "floating_ip_name")

			clock.Now = func() time.Time { return t1.Add(time.Second) }
			if err := eng.Deploy(context.Background(), opts); err != nil {
				t.Fatalf("Deploy: %v", err)
			}
			if len(calls.reqs) != 2 {
				t.Fatalf("CreateFloatingIP called %d times, want 2 (refused upfront + after-boot)", len(calls.reqs))
			}
			for i, req := range calls.reqs {
				if req.Name != previewName {
					t.Fatalf("CreateFloatingIP[%d].Name = %q, want preview floating_ip_name %q", i, req.Name, previewName)
				}
				if !provision.IsBootFIPOf(req.Name, vmName) || !provision.IsEvoFIPOf(req.Name, "", vmName) {
					t.Fatalf("CreateFloatingIP[%d].Name = %q not recognized for VM %q", i, req.Name, vmName)
				}
			}
		})
	}
}

// A free legacy boot FIP (fip-<vm>-<old stamp>) with no lost-address receipts
// is reused by Deploy via leftBootFIP, so DeployPreview must announce that
// exact existing name rather than DefaultBootFIPName.
func TestDeploy_PreviewAndCreateReuseLeftBootFIP(t *testing.T) {
	var calls fipCalls
	eng, dir := newTestEngine(t, nil, newMockDeployer())
	opts := newDeployOpts(t, dir)
	eng.Config.ComposeFile = opts.ComposeFile
	eng.Config.ProjectName = "demo"
	vmName := vmNameFor("demo")
	legacyName := provision.BootFIPPrefix(vmName) + "1a2b3c"

	cloud := &mockCloudAPI{
		listFloatingIPsFn: func(context.Context, string) ([]*provision.FloatingIP, error) {
			return []*provision.FloatingIP{
				{ID: "fip-legacy", Name: legacyName, Description: "evo-fip-legacy-1", IPAddress: "203.0.113.21", State: "available"},
			}, nil
		},
		createFloatingIPFn: func(_ context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
			calls.record(req)
			return nil, stderrors.New("must not reserve a second floating IP")
		},
	}
	eng.Cloud = cloud

	preview, err := eng.DeployPreview(context.Background(), "")
	if err != nil {
		t.Fatalf("DeployPreview: %v", err)
	}
	if got := previewParamString(t, preview, "floating_ip_name"); got != legacyName {
		t.Fatalf("preview floating_ip_name = %q, want reused legacy name %q", got, legacyName)
	}

	if err := eng.Deploy(context.Background(), opts); err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	if len(calls.reqs) != 0 {
		t.Fatalf("CreateFloatingIP called %d times (%+v), want 0 (reused)", len(calls.reqs), calls.reqs)
	}
	if got := cloud.createReq.Interfaces[0].AttachExternalIPID; got != "fip-legacy" {
		t.Fatalf("CreateVM attached %q, want fip-legacy", got)
	}
}

// When a lost-address receipt's FIP is already listed in the cloud, Deploy
// recovers it through Settle, so DeployPreview must show its real name rather
// than advancing to NextFIPName.
func TestDeploy_PreviewAndCreateReuseSettledReceiptFIP(t *testing.T) {
	var calls fipCalls
	eng, dir := newTestEngine(t, nil, newMockDeployer())
	opts := newDeployOpts(t, dir)
	eng.Config.ComposeFile = opts.ComposeFile
	eng.Config.ProjectName = "demo"
	vmName := vmNameFor("demo")
	receiptName := provision.DefaultBootFIPName(vmName)
	attempt := "evo-fip-receipt-match"

	sf := &state.File{}
	floatingip.Note(sf, state.LostFloatingIP{
		Name:      receiptName,
		Attempt:   attempt,
		ProjectID: eng.Config.ProjectID,
		VMName:    vmName,
	})
	if err := state.Write(state.DefaultPath(dir), sf); err != nil {
		t.Fatal(err)
	}

	cloud := &mockCloudAPI{
		listFloatingIPsFn: func(context.Context, string) ([]*provision.FloatingIP, error) {
			return []*provision.FloatingIP{
				{ID: "fip-settled", Name: receiptName, Description: attempt, IPAddress: "203.0.113.22", State: "available"},
			}, nil
		},
		createFloatingIPFn: func(_ context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
			calls.record(req)
			return nil, stderrors.New("must not reserve a second floating IP")
		},
	}
	eng.Cloud = cloud

	preview, err := eng.DeployPreview(context.Background(), "")
	if err != nil {
		t.Fatalf("DeployPreview: %v", err)
	}
	if got := previewParamString(t, preview, "floating_ip_name"); got != receiptName {
		t.Fatalf("preview floating_ip_name = %q, want settled receipt name %q", got, receiptName)
	}

	if err := eng.Deploy(context.Background(), opts); err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	if len(calls.reqs) != 0 {
		t.Fatalf("CreateFloatingIP called %d times (%+v), want 0 (settled)", len(calls.reqs), calls.reqs)
	}
	if got := cloud.createReq.Interfaces[0].AttachExternalIPID; got != "fip-settled" {
		t.Fatalf("CreateVM attached %q, want fip-settled", got)
	}
}

// When DefaultBootFIPName is occupied by a non-Available address in the cloud
// (so leftBootFIP cannot reuse it and CreateFloatingIP would reject that name
// with 409), DeployPreview and Deploy both pick NextFIPName and the VM boots
// with a public IP.
func TestDeploy_OccupiedBootFIPName_PicksNextFreeName(t *testing.T) {
	var calls fipCalls
	eng, dir := newTestEngine(t, nil, newMockDeployer())
	opts := newDeployOpts(t, dir)
	eng.Config.ComposeFile = opts.ComposeFile
	eng.Config.ProjectName = "demo"
	vmName := vmNameFor("demo")
	base := provision.DefaultBootFIPName(vmName)
	wantNext := provision.NextFIPName(base, 1)

	cloud := &mockCloudAPI{
		listFloatingIPsFn: func(context.Context, string) ([]*provision.FloatingIP, error) {
			return []*provision.FloatingIP{
				{ID: "fip-busy", Name: base, IPAddress: "203.0.113.23", State: "in_use"},
			}, nil
		},
		createFloatingIPFn: func(_ context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
			calls.record(req)
			if req.Name == base {
				return nil, clerrors.Wrap(clerrors.CodeAPIError, "conflict", "", &provision.StatusError{Status: 409, Body: "already exists"})
			}
			return &provision.FloatingIP{ID: "fip-next", Name: req.Name, IPAddress: "203.0.113.24", State: "available"}, nil
		},
	}
	eng.Cloud = cloud

	preview, err := eng.DeployPreview(context.Background(), "")
	if err != nil {
		t.Fatalf("DeployPreview: %v", err)
	}
	if got := previewParamString(t, preview, "floating_ip_name"); got != wantNext {
		t.Fatalf("preview floating_ip_name = %q, want %q", got, wantNext)
	}

	if err := eng.Deploy(context.Background(), opts); err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	if len(calls.reqs) != 1 || calls.reqs[0].Name != wantNext {
		t.Fatalf("CreateFloatingIP reqs = %+v, want single create with %q", calls.reqs, wantNext)
	}
	if got := cloud.createReq.Interfaces[0].AttachExternalIPID; got != "fip-next" {
		t.Fatalf("CreateVM attached %q, want fip-next", got)
	}
	if a := readActive(t, dir); a == nil || a.FloatingIPID != "fip-next" || a.VMIP == "" {
		t.Fatalf("state = %+v, want active deployment with fip-next", a)
	}
}

// If Reserve still returns 409 on a taken FIP name (for example, a race or
// lagging list), Deploy stops before creating any billable VM instead of
// creating a VM and retrying the same taken name 5 times after boot.
func TestDeploy_BootFIPConflict409_StopsBeforeVM(t *testing.T) {
	var calls fipCalls
	cloud := &mockCloudAPI{
		createFloatingIPFn: func(_ context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
			calls.record(req)
			return nil, clerrors.Wrap(clerrors.CodeAPIError, "conflict", "", &provision.StatusError{Status: 409, Body: "already exists"})
		},
	}
	eng, dir := newTestEngine(t, cloud, newMockDeployer())

	err := eng.Deploy(context.Background(), newDeployOpts(t, dir))
	if err == nil || !strings.Contains(err.Error(), "409") {
		t.Fatalf("Deploy error = %v, want explicit 409 conflict refusal", err)
	}
	if cloud.createCalled {
		t.Fatal("CreateVM was called after 409 floating IP name conflict")
	}
	if len(calls.reqs) != 1 {
		t.Fatalf("CreateFloatingIP called %d times, want 1", len(calls.reqs))
	}
}

// HTTP 409 on boot FIP reserve always stops before CreateVM; a body
// naming a name collision reports the taken name, while an unrecognized 409
// reports an operation conflict without claiming the name is taken.
func TestDeploy_BootFIPConflict409_DistinguishesNameAndOperationConflict(t *testing.T) {
	for _, tc := range []struct {
		name      string
		body      string
		wantSub   string
		forbidSub string
	}{
		{
			name:    "name_collision",
			body:    "floating_ip_with_this_name_already_exists",
			wantSub: "already taken",
		},
		{
			name:      "duplicate_address_conflict",
			body:      "duplicate address",
			wantSub:   "operation conflict",
			forbidSub: "already taken",
		},
		{
			name:      "duplicate_quota_conflict",
			body:      "duplicate quota",
			wantSub:   "operation conflict",
			forbidSub: "already taken",
		},
		{
			name:      "duplicate_port_conflict",
			body:      "duplicate port",
			wantSub:   "operation conflict",
			forbidSub: "already taken",
		},
		{
			name:      "unrecognized_operation_conflict",
			body:      "resource_state_conflict",
			wantSub:   "operation conflict",
			forbidSub: "already taken",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls fipCalls
			cloud := &mockCloudAPI{
				createFloatingIPFn: func(_ context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
					calls.record(req)
					return nil, clerrors.Wrap(clerrors.CodeAPIError, "conflict", "", &provision.StatusError{Status: 409, Body: tc.body})
				},
			}
			eng, dir := newTestEngine(t, cloud, newMockDeployer())

			err := eng.Deploy(context.Background(), newDeployOpts(t, dir))
			if err == nil || !strings.Contains(err.Error(), "409") || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("Deploy error = %v, want 409 containing %q", err, tc.wantSub)
			}
			if tc.forbidSub != "" && strings.Contains(err.Error(), tc.forbidSub) {
				t.Fatalf("Deploy error = %v, must not contain %q", err, tc.forbidSub)
			}
			if cloud.createCalled {
				t.Fatal("CreateVM was called after 409 conflict")
			}
			if len(calls.reqs) != 1 {
				t.Fatalf("CreateFloatingIP called %d times, want 1", len(calls.reqs))
			}
		})
	}
}

// Post-boot AssignFloatingIP stops after a single CreateFloatingIP call on
// HTTP 409 conflict instead of retrying 5 times.
func TestAssignFloatingIP_PostBootConflict409_SingleCreateCall(t *testing.T) {
	var calls fipCalls
	cloud := &mockCloudAPI{
		createFloatingIPFn: func(_ context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
			calls.record(req)
			return nil, clerrors.Wrap(clerrors.CodeAPIError, "conflict", "", &provision.StatusError{Status: 409, Body: "already exists"})
		},
	}
	eng, _ := newTestEngine(t, cloud, newMockDeployer())
	sf := &state.File{}

	_, _, err := eng.AssignFloatingIP(context.Background(), "vm-post-409", "web", "p", "az", sf)
	if err == nil {
		t.Fatal("AssignFloatingIP succeeded on 409, want error")
	}
	if len(calls.reqs) != 1 {
		t.Fatalf("post-boot CreateFloatingIP calls = %d, want 1", len(calls.reqs))
	}
}

// When ListFloatingIPs fails during DeployPreview, the preview marks
// floating_ip_name_checked=false instead of presenting an unchecked promise.
func TestDeployPreview_ListFloatingIPsTimeoutMarksUnchecked(t *testing.T) {
	cloud := &mockCloudAPI{
		listFloatingIPsFn: func(context.Context, string) ([]*provision.FloatingIP, error) {
			return nil, context.DeadlineExceeded
		},
	}
	eng, dir := newTestEngine(t, cloud, newMockDeployer())
	opts := newDeployOpts(t, dir)
	eng.Config.ComposeFile = opts.ComposeFile
	eng.Config.ProjectName = "demo"

	preview, err := eng.DeployPreview(context.Background(), "")
	if err != nil {
		t.Fatalf("DeployPreview: %v", err)
	}
	foundChecked := false
	for _, param := range preview.Params {
		if param.Key == "floating_ip_name_checked" {
			foundChecked = true
			if b, ok := param.Value.(bool); !ok || b {
				t.Fatalf("floating_ip_name_checked = %v, want false", param.Value)
			}
		}
	}
	if !foundChecked {
		t.Fatalf("preview missing floating_ip_name_checked=false on ListFloatingIPs timeout: %+v", preview.Params)
	}
}

// A pre-existing free floating IP in the project named fip-<vm>-boot
// without evo's create marker must NOT be hijacked by leftBootFIPIn and must
// NEVER be deleted on CreateVM rollback. Both DeployPreview and Deploy advance
// to the next free name (fip-<vm>-boot1), and rollback deletes only the FIP
// created by this run.
func TestDeploy_PreExistingFreeBootFIP_NotReusedNotDeletedOnRollback(t *testing.T) {
	var calls fipCalls
	eng, dir := newTestEngine(t, nil, newMockDeployer())
	opts := newDeployOpts(t, dir)
	eng.Config.ComposeFile = opts.ComposeFile
	eng.Config.ProjectName = "shop"
	vmName := vmNameFor("shop")
	base := provision.DefaultBootFIPName(vmName)
	wantNext := provision.NextFIPName(base, 1)

	cloud := &mockCloudAPI{
		listFloatingIPsFn: func(context.Context, string) ([]*provision.FloatingIP, error) {
			return []*provision.FloatingIP{
				{ID: "fip-shop-1", Name: base, IPAddress: "203.0.113.41", State: "available"},
			}, nil
		},
		createFloatingIPFn: func(_ context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
			calls.record(req)
			return &provision.FloatingIP{ID: "fip-created-this-run", Name: req.Name, Description: req.Description, IPAddress: "203.0.113.42", State: "available"}, nil
		},
		createVMFn: func(context.Context, provision.CreateVMRequest) (*provision.VM, error) {
			return nil, clerrors.Wrap(clerrors.CodeAPIError, "unprocessable entity", "", &provision.StatusError{Status: 422, Body: "invalid"})
		},
	}
	eng.Cloud = cloud

	preview, err := eng.DeployPreview(context.Background(), "")
	if err != nil {
		t.Fatalf("DeployPreview: %v", err)
	}
	if got := previewParamString(t, preview, "floating_ip_name"); got != wantNext {
		t.Fatalf("preview floating_ip_name = %q, want %q (must skip pre-existing %q)", got, wantNext, base)
	}

	if err := eng.Deploy(context.Background(), opts); err == nil {
		t.Fatal("Deploy succeeded despite CreateVM failure, want error")
	}
	if len(calls.reqs) != 1 || calls.reqs[0].Name != wantNext {
		t.Fatalf("CreateFloatingIP reqs = %+v, want 1 create with %q", calls.reqs, wantNext)
	}
	if got := cloud.createReq.Interfaces[0].AttachExternalIPID; got != "fip-created-this-run" {
		t.Fatalf("CreateVM attached %q, want fip-created-this-run (must not touch fip-shop-1)", got)
	}
	if len(cloud.deletedFIPs) != 1 || cloud.deletedFIPs[0] != "fip-created-this-run" {
		t.Fatalf("deleted FIPs = %v, want only [fip-created-this-run] (must never delete pre-existing fip-shop-1)", cloud.deletedFIPs)
	}
}

// Even when a free evo-marked leftover boot FIP is legitimately reused by
// leftBootFIPIn, rollback after a CreateVM failure must NOT delete it because
// the current call did not create it (0 DeleteFloatingIP).
func TestDeploy_ReusedEvoLeftBootFIP_NotDeletedOnCreateVMFailure(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"rejected_409", clerrors.Wrap(clerrors.CodeAPIError, "conflict", "", &provision.StatusError{Status: 409, Body: "already exists"})},
		{"lost_500", stderrors.New("the VM creation request failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls fipCalls
			eng, dir := newTestEngine(t, nil, newMockDeployer())
			opts := newDeployOpts(t, dir)
			eng.Config.ComposeFile = opts.ComposeFile
			eng.Config.ProjectName = "shop"
			vmName := vmNameFor("shop")
			base := provision.DefaultBootFIPName(vmName)

			cloud := &mockCloudAPI{
				listFloatingIPsFn: func(context.Context, string) ([]*provision.FloatingIP, error) {
					return []*provision.FloatingIP{
						{ID: "fip-evo-left", Name: base, Description: "evo-fip-earlier-attempt", IPAddress: "203.0.113.43", State: "available"},
					}, nil
				},
				createFloatingIPFn: func(_ context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
					calls.record(req)
					return nil, stderrors.New("unexpected CreateFloatingIP")
				},
				createVMFn: func(context.Context, provision.CreateVMRequest) (*provision.VM, error) {
					return nil, tc.err
				},
			}
			eng.Cloud = cloud

			if err := eng.Deploy(context.Background(), opts); err == nil {
				t.Fatal("Deploy succeeded despite CreateVM failure, want error")
			}
			if len(calls.reqs) != 0 {
				t.Fatalf("CreateFloatingIP calls = %d, want 0", len(calls.reqs))
			}
			if len(cloud.deletedFIPs) != 0 {
				t.Fatalf("deleted FIPs = %v, want 0 (current call did not create fip-evo-left)", cloud.deletedFIPs)
			}
		})
	}
}

func TestDeployNewVMFloatingIPListErrorBeforeReserve(t *testing.T) {
	listErr := clerrors.New(clerrors.CodeAPIError, "floating IP list failed", "")
	cloud := &mockCloudAPI{
		listFloatingIPsFn: func(context.Context, string) ([]*provision.FloatingIP, error) {
			return nil, listErr
		},
		createFloatingIPFn: func(context.Context, provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
			t.Fatal("reserved a floating IP after list failure")
			return nil, nil
		},
	}
	eng, _ := newTestEngine(t, cloud, newMockDeployer())
	ctx := WithExpectedFIP(t.Context(), FIPChoice{Name: provision.DefaultBootFIPName("web")})
	_, _, err := eng.CreateBootFIP(ctx, eng.Config.ProjectID, eng.Config.Region, "web", &state.File{})
	if !stderrors.Is(err, listErr) || clerrors.Reason(err) != clerrors.CodeAPIError {
		t.Fatalf("expected the list API error, got %v", err)
	}
}
