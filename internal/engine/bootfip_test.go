// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"bytes"
	"context"
	"encoding/json"
	stderrors "errors"
	"strings"
	"sync"
	"testing"
	"time"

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
		return nil, stderrors.New("422 quota")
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
		return &provision.FloatingIP{ID: "fip-late", IPAddress: "203.0.113.8", State: "in_use"}, nil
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
		return []*provision.VM{{ID: "vm-lost", Name: cloud.createReq.Name, CreatedAt: time.Now()}}, nil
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

type fipAttachTestCloud struct {
	*mockCloudAPI
	mu        sync.Mutex
	vmID      string
	fip       *provision.FloatingIP
	afterPut  *provision.FloatingIP
	attachErr error
	puts      int
}

func (c *fipAttachTestCloud) CreateVM(_ context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
	c.mu.Lock()
	c.createReq = req
	c.createCalled = true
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
	cp := *c.fip
	if cp.Name == "" {
		cp.Name = req.Name
	}
	return &cp, nil
}

func (c *fipAttachTestCloud) GetFloatingIP(_ context.Context, _ string) (*provision.FloatingIP, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.puts > 0 && c.afterPut != nil {
		cp := *c.afterPut
		return &cp, nil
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
