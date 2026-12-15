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

	"github.com/shatim-ops/evo-cli/internal/clock"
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

// LOW 2: HTTP 409 on boot FIP reserve always stops before CreateVM; a body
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

// MEDIUM 5: when ListFloatingIPs fails during DeployPreview, the preview marks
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

// D1: A pre-existing free floating IP in the project named fip-<vm>-boot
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

// D1: Even when a free evo-marked leftover boot FIP is legitimately reused by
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
