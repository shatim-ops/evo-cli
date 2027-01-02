// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/deployplan"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

type disappearingTargetFIPCloud struct {
	*faultCloud
	mu           sync.Mutex
	collideOnce  bool
	collided     bool
	fipName      string
	capturedPass string
	vmPosts      atomic.Int32
	fipPosts     atomic.Int32
	deletedVMID  string
}

func (c *disappearingTargetFIPCloud) CreateVM(ctx context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
	c.vmPosts.Add(1)
	c.mu.Lock()
	if pw := req.ImageMetadata["linux_password"]; pw != "" {
		c.capturedPass = pw
	}
	c.mu.Unlock()
	vm, err := c.faultCloud.CreateVM(ctx, req)
	if err == nil && vm != nil {
		c.mu.Lock()
		if c.collideOnce && !c.collided {
			c.collided = true
			// Another resource takes the base FIP name right after VM creation.
			c.faultCloud.fips = append(c.faultCloud.fips, faultFIP{
				ID:    faultID(0xd1),
				Name:  c.fipName,
				IP:    "198.51.100.77",
				State: "in_use",
				VMID:  faultID(0xd2),
			})
		}
		c.mu.Unlock()
	}
	return vm, err
}

func (c *disappearingTargetFIPCloud) GetVM(ctx context.Context, id string) (*provision.VM, error) {
	c.mu.Lock()
	gone := c.deletedVMID != "" && id == c.deletedVMID
	c.mu.Unlock()
	if gone {
		return nil, clierrors.New(clierrors.CodeVMNotFound, "vm not found", "")
	}
	return c.faultCloud.GetVM(ctx, id)
}

func (c *disappearingTargetFIPCloud) ListVMsInProject(ctx context.Context, projectID string) ([]*provision.VM, error) {
	vms, err := c.faultCloud.ListVMsInProject(ctx, projectID)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	gone := c.deletedVMID
	c.mu.Unlock()
	if gone == "" {
		return vms, nil
	}
	var out []*provision.VM
	for _, v := range vms {
		if v != nil && v.ID != gone {
			out = append(out, v)
		}
	}
	return out, nil
}

func (c *disappearingTargetFIPCloud) CreateFloatingIP(ctx context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	c.fipPosts.Add(1)
	return c.faultCloud.CreateFloatingIP(ctx, req)
}

func testDeployPlan(planID, vmName string, withPassword bool, ports []int) *deployplan.Plan {
	p := &deployplan.Plan{
		PlanID:    planID,
		CreatedAt: time.Now().Add(-time.Minute),
		ExpiresAt: time.Now().Add(time.Hour),
		ProjectID: faultProject,
		VM: deployplan.VMSpec{
			Name:   vmName,
			Flavor: deployplan.FlavorSpec{ID: faultFlavor, Name: "low-1-1", VCPUs: 1, RAMGB: 1},
			Image:  deployplan.RefSpec{ID: faultImage, Name: "Ubuntu-24.04"},
			Zone:   deployplan.RefSpec{ID: faultZone, Name: "ru.AZ-1"},
			Disk:   deployplan.DiskSpec{SizeGB: 10, Type: "SSD"},
		},
		Network: deployplan.NetworkSpec{
			SubnetID:        faultSubnet,
			SecurityGroupID: faultSG,
			FloatingIP:      true,
		},
		Ports: ports,
		SSH:   deployplan.SSHSpec{Login: "user1"},
	}
	if withPassword {
		p.MetaFields = []string{"linux_password"}
	} else {
		withOwnerSSHKey(p)
	}
	return p
}

// When a late floating IP collision triggers reconfirmation for an already
// created VM and that VM disappears before the caller retries with the issued
// preview_token, both MCP and CLI deploy_apply must refuse without creating a
// second VM (0 new POST /vms).
func TestDeployApply_TargetVMDisappearsBeforeConfirm_RefusesWithoutCreate(t *testing.T) {
	for _, isCLI := range []bool{false, true} {
		name := "mcp"
		if isCLI {
			name = "cli"
		}
		t.Run(name, func(t *testing.T) {
			cloud := &disappearingTargetFIPCloud{
				faultCloud:  &faultCloud{noDial: true},
				collideOnce: true,
				fipName:     "vanish-vm-fip",
			}
			r, dir := faultToolsRegistryOver(t, cloud)
			plan := testDeployPlan("plan-112233445566", "vanish-vm", false, nil)
			if err := deployplan.Save(dir, plan); err != nil {
				t.Fatal(err)
			}

			ctx := context.Background()
			if isCLI {
				ctx = WithCaller(ctx, &Caller{Yes: true})
			}
			// Initial preview + confirmed apply creates 1 VM, then hits late FIP collision.
			prevText, _ := r.handlers["deploy_apply"](ctx, map[string]any{"plan_id": plan.PlanID})
			prevMap := decode(t, prevText)
			tok0, _ := prevMap["preview_token"].(string)
			confirmArgs := map[string]any{"plan_id": plan.PlanID, "confirmed": true}
			if tok0 != "" {
				confirmArgs["preview_token"] = tok0
			}
			firstText, firstErr := r.handlers["deploy_apply"](ctx, confirmArgs)
			firstMap := decode(t, firstText)
			if !firstErr || firstMap["status"] != "confirmation_required" {
				t.Fatalf("expected late FIP confirmation_required, got isErr=%v text=%s", firstErr, firstText)
			}
			vmID, _ := firstMap["vm_id"].(string)
			tok1, _ := firstMap["preview_token"].(string)
			if vmID == "" || tok1 == "" {
				t.Fatalf("missing vm_id or preview_token: %s", firstText)
			}
			if cloud.vmPosts.Load() != 1 || cloud.fipPosts.Load() != 0 {
				t.Fatalf("after first apply: vmPosts=%d fipPosts=%d, want (1, 0)", cloud.vmPosts.Load(), cloud.fipPosts.Load())
			}

			// The VM disappears between preview and confirmation.
			cloud.mu.Lock()
			cloud.deletedVMID = vmID
			cloud.mu.Unlock()

			// Retry with the issued preview_token (without passing vm_id) must
			// refuse and send 0 new POST /vms.
			retryRegistry := r
			if isCLI {
				// Simulate a fresh CLI process that relies on the saved FIPPreview.
				retryRegistry, _ = faultToolsRegistryOverDir(t, cloud, dir)
			}
			retryText, retryErr := retryRegistry.handlers["deploy_apply"](ctx, map[string]any{
				"plan_id":       plan.PlanID,
				"confirmed":     true,
				"preview_token": tok1,
			})
			if !retryErr {
				t.Fatalf("expected refusal when target VM disappeared, got ok: %s", retryText)
			}
			retryMap := decode(t, retryText)
			if retryMap["reason"] != clierrors.CodeVMNotFound {
				t.Fatalf("reason = %v, want %q: %s", retryMap["reason"], clierrors.CodeVMNotFound, retryText)
			}
			if cloud.vmPosts.Load() != 1 {
				t.Fatalf("vmPosts = %d, want 1 (0 new POST /vms after target disappeared)", cloud.vmPosts.Load())
			}
			if cloud.fipPosts.Load() != 0 {
				t.Fatalf("fipPosts = %d, want 0", cloud.fipPosts.Load())
			}
		})
	}
}

type primaryIfaceBoundFIPCloud struct {
	*faultCloud
	ifaceID     string
	fipCard     *provision.FloatingIP
	extraCard   *provision.FloatingIP
	receiptCard *provision.FloatingIP
	ifaceFIP    *provision.IfaceFloatingIP
	fipPosts    atomic.Int32
	fipAttaches atomic.Int32
	sgAdds      atomic.Int32
}

func (c *primaryIfaceBoundFIPCloud) GetVMDetail(_ context.Context, id string) (*provision.VMDetail, error) {
	return &provision.VMDetail{
		ID:    id,
		Name:  "resume-web",
		State: "active",
		Interfaces: []provision.VMInterface{{
			ID:         c.ifaceID,
			Primary:    true,
			State:      "created",
			FloatingIP: c.ifaceFIP,
		}},
	}, nil
}

func (c *primaryIfaceBoundFIPCloud) ListFloatingIPs(_ context.Context, _ string) ([]*provision.FloatingIP, error) {
	var out []*provision.FloatingIP
	if c.fipCard != nil {
		cp := *c.fipCard
		out = append(out, &cp)
	}
	if c.extraCard != nil {
		cp := *c.extraCard
		out = append(out, &cp)
	}
	if c.receiptCard != nil {
		cp := *c.receiptCard
		out = append(out, &cp)
	}
	return out, nil
}

func (c *primaryIfaceBoundFIPCloud) CreateFloatingIP(ctx context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	c.fipPosts.Add(1)
	return c.faultCloud.CreateFloatingIP(ctx, req)
}

func (c *primaryIfaceBoundFIPCloud) AttachFloatingIP(ctx context.Context, fipID, projectID, ifaceID, name string) (*provision.FloatingIP, error) {
	c.fipAttaches.Add(1)
	return c.faultCloud.AttachFloatingIP(ctx, fipID, projectID, ifaceID, name)
}

func (c *primaryIfaceBoundFIPCloud) AddSecurityGroupRule(ctx context.Context, projectID, sgID string, rule provision.SGRule) (*provision.SGRule, error) {
	c.sgAdds.Add(1)
	return c.faultCloud.AddSecurityGroupRule(ctx, projectID, sgID, rule)
}

// Resuming a creating provision VM with saved PlannedFloatingIP when an
// existing floating IP is already attached to the primary interface and the
// FIP card omits the VM reference (referencing only interface_id and/or
// VMDetail.Interfaces[].FloatingIP) must send 0 new POST /floating-ips, and
// ambiguous multiple bindings must stop before any write.
func TestProvisionResume_ExistingPrimaryIfaceFIPWithoutVMRef_NoNewFIPPost(t *testing.T) {
	const (
		vmName     = "resume-web"
		ifaceID    = "00000000-0000-4000-8000-000000000221"
		fipID      = "00000000-0000-4000-8000-000000000331"
		extraFIPID = "00000000-0000-4000-8000-000000000332"
		fipIP      = "203.0.113.55"
	)
	vmID := faultID(0xc5)

	t.Run("reuse_primary_iface_fip_without_vm_ref", func(t *testing.T) {
		base := &faultCloud{
			noDial: true,
			vms:    []faultVM{{ID: vmID, Name: vmName, Status: "active", CreatedAt: time.Now().Add(-time.Minute)}},
		}
		cloud := &primaryIfaceBoundFIPCloud{
			faultCloud: base,
			ifaceID:    ifaceID,
			// Card references ONLY the primary interface UUID, with NO vm reference.
			fipCard: &provision.FloatingIP{
				ID:        fipID,
				Name:      "existing-iface-fip",
				IPAddress: fipIP,
				State:     "in_use",
				Interface: json.RawMessage(`{"id":"` + ifaceID + `"}`),
			},
			ifaceFIP: &provision.IfaceFloatingIP{
				ID:        fipID,
				Name:      "existing-iface-fip",
				IPAddress: fipIP,
				State:     "in_use",
			},
		}
		r, dir := faultToolsRegistryOver(t, cloud)
		sf := &state.File{Version: state.CurrentVersion}
		sf.UpsertDeployment(state.DeploymentRecord{
			ID:        vmID,
			VMID:      vmID,
			VMName:    vmName,
			Source:    state.SourceProvision,
			ProjectID: faultProject,
			Region:    faultZone,
			Status:    "creating",
			PlannedFloatingIP: &state.PlannedFloatingIP{
				Name:   vmName + "-fip",
				Reused: false,
				Base:   vmName + "-fip",
			},
			CreatedAt: time.Now().Add(-time.Minute),
			UpdatedAt: time.Now(),
		})
		if err := state.Write(state.DefaultPath(dir), sf); err != nil {
			t.Fatal(err)
		}

		// Step 1: resume with confirmed=true (against saved PlannedFloatingIP)
		// detects that the choice changed to reusing existing-iface-fip and
		// stops with confirmation_required and 0 POST /floating-ips.
		text1, isErr1 := r.handlers["provision"](WithConsentSession(t.Context(), "test"), map[string]any{
			"name":      vmName,
			"vm_id":     vmID,
			"confirmed": true,
		})
		m1 := decode(t, text1)
		if !isErr1 || m1["status"] != "confirmation_required" {
			t.Fatalf("step 1 = %v (isErr=%v), want confirmation_required", m1, isErr1)
		}
		if cloud.fipPosts.Load() != 0 {
			t.Fatalf("step 1 sent %d POST /floating-ips, want 0", cloud.fipPosts.Load())
		}
		tok, _ := m1["preview_token"].(string)
		if tok == "" {
			t.Fatalf("step 1 missing preview_token: %s", text1)
		}

		// Step 2: confirm updated preview -> reuses existing IP with 0 POST /floating-ips.
		text2, isErr2 := r.handlers["provision"](WithConsentSession(t.Context(), "test"), map[string]any{
			"name":          vmName,
			"vm_id":         vmID,
			"confirmed":     true,
			"preview_token": tok,
		})
		m2 := decode(t, text2)
		if isErr2 || m2["status"] != "ok" || m2["vm_ip"] != fipIP {
			t.Fatalf("step 2 = %v (isErr=%v), want ok with vm_ip=%q", m2, isErr2, fipIP)
		}
		if cloud.fipPosts.Load() != 0 {
			t.Fatalf("step 2 sent %d POST /floating-ips, want 0", cloud.fipPosts.Load())
		}
	})

	t.Run("ambiguous_bindings_stop_write", func(t *testing.T) {
		const receiptFIPID = "00000000-0000-4000-8000-000000000333"
		base := &faultCloud{
			noDial: true,
			vms:    []faultVM{{ID: vmID, Name: vmName, Status: "active", CreatedAt: time.Now().Add(-time.Minute)}},
		}
		cloud := &primaryIfaceBoundFIPCloud{
			faultCloud: base,
			ifaceID:    ifaceID,
			fipCard: &provision.FloatingIP{
				ID:        fipID,
				Name:      "iface-fip-1",
				IPAddress: fipIP,
				State:     "in_use",
				Interface: json.RawMessage(`{"id":"` + ifaceID + `"}`),
			},
			extraCard: &provision.FloatingIP{
				ID:        extraFIPID,
				Name:      "iface-fip-2",
				IPAddress: "203.0.113.56",
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
			},
			// A matching available receipt FIP must NOT be attached when the VM
			// already has ambiguous competing bindings.
			receiptCard: &provision.FloatingIP{
				ID:          receiptFIPID,
				Name:        vmName + "-fip",
				IPAddress:   "203.0.113.57",
				State:       "available",
				Description: "evo-fip-ambig-receipt",
			},
		}
		r, dir := faultToolsRegistryOver(t, cloud)
		sf := &state.File{Version: state.CurrentVersion}
		sf.UpsertDeployment(state.DeploymentRecord{
			ID:        vmID,
			VMID:      vmID,
			VMName:    vmName,
			Source:    state.SourceProvision,
			ProjectID: faultProject,
			Region:    faultZone,
			Status:    "creating",
			CreatedAt: time.Now().Add(-time.Minute),
			UpdatedAt: time.Now(),
		})
		sf.LostFloatingIPs = []state.LostFloatingIP{{
			Name:        vmName + "-fip",
			Attempt:     "evo-fip-ambig-receipt",
			ProjectID:   faultProject,
			VMName:      vmName,
			VMID:        vmID,
			RequestedAt: time.Now().Add(-time.Minute),
		}}
		if err := state.Write(state.DefaultPath(dir), sf); err != nil {
			t.Fatal(err)
		}

		// Even with confirmed=true, a matching receipt, and non-empty ports,
		// ambiguous bindings must stop with an error: 0 POST FIP, 0 AttachFIP, 0 SG.
		text, isErr := withTestApproval(r.handlers["provision"])(context.Background(), map[string]any{
			"name":      vmName,
			"vm_id":     vmID,
			"ports":     []any{"80", "443"},
			"confirmed": true,
		})
		if !isErr {
			t.Fatalf("expected error on ambiguous binding, got ok: %s", text)
		}
		if cloud.fipPosts.Load() != 0 {
			t.Fatalf("ambiguous binding sent %d POST /floating-ips, want 0 (text=%s)", cloud.fipPosts.Load(), text)
		}
		if cloud.fipAttaches.Load() != 0 {
			t.Fatalf("ambiguous binding sent %d AttachFloatingIP calls, want 0 (text=%s)", cloud.fipAttaches.Load(), text)
		}
		if cloud.sgAdds.Load() != 0 {
			t.Fatalf("ambiguous binding sent %d AddSecurityGroupRule calls, want 0 (text=%s)", cloud.sgAdds.Load(), text)
		}
		sfAfter, err := state.Read(state.DefaultPath(dir))
		if err != nil {
			t.Fatal(err)
		}
		if rec := sfAfter.FindDeployment(vmID); rec != nil && rec.Status == "running" {
			t.Fatalf("ambiguous binding must not mark deployment running: %+v", rec)
		}
	})
}

type destroyTransientFIPReadCloud struct {
	*faultCloud
	fipID          string
	fipIP          string
	vmID           string
	failFirstGets  int
	fipDeleted     atomic.Bool
	getCalls       atomic.Int32
	deleteVMCalls  atomic.Int32
	deleteFIPCalls atomic.Int32
}

func (c *destroyTransientFIPReadCloud) GetFloatingIP(_ context.Context, id string) (*provision.FloatingIP, error) {
	if id != c.fipID || c.fipDeleted.Load() {
		return nil, clierrors.Wrap(clierrors.CodeNotFound, "floating IP not found", "", &provision.StatusError{
			Status: http.StatusNotFound,
			Body:   `{"code":"floating_ip_not_found","message":"floating IP not found"}`,
		})
	}
	n := int(c.getCalls.Add(1))
	if n <= c.failFirstGets {
		return nil, clierrors.Wrap(clierrors.CodeAPIError, "temporary FIP read failure", "", &provision.StatusError{Status: http.StatusInternalServerError})
	}
	return &provision.FloatingIP{
		ID:        c.fipID,
		Name:      "fip-" + c.vmID,
		IPAddress: c.fipIP,
		State:     "in_use",
		VM:        json.RawMessage(`{"id":"` + c.vmID + `"}`),
	}, nil
}

func (c *destroyTransientFIPReadCloud) DeleteVMInProject(ctx context.Context, id, project string) error {
	c.deleteVMCalls.Add(1)
	return c.faultCloud.DeleteVMInProject(ctx, id, project)
}

func (c *destroyTransientFIPReadCloud) DeleteFloatingIP(ctx context.Context, id, project string) error {
	c.deleteFIPCalls.Add(1)
	if id == c.fipID {
		c.fipDeleted.Store(true)
	}
	return c.faultCloud.DeleteFloatingIP(ctx, id, project)
}

// A transient error reading the primary floating IP during targeted destroy
// preview blocks automatic release; if reading succeeds on confirmation,
// targeted destroy must require fresh confirmation with 0 DELETE FIP calls
// until the person approves releasing the FIP.
func TestDestroyTargeted_PrimaryFIPReadErrorOnPreviewRequiresReconfirm(t *testing.T) {
	vmID := faultID(0xd5)
	fipID := faultID(0xe5)
	const fipIP = "203.0.113.145"

	cloud := &destroyTransientFIPReadCloud{
		faultCloud: &faultCloud{
			noDial: true,
			vms:    []faultVM{{ID: vmID, Name: "destroy-read-err", Status: "active", CreatedAt: time.Now().Add(-time.Hour)}},
		},
		fipID:         fipID,
		fipIP:         fipIP,
		vmID:          vmID,
		failFirstGets: 1, // Fail on preview, succeed on confirmation.
	}
	r, dir := faultToolsRegistryOver(t, cloud)
	sf := &state.File{Version: state.CurrentVersion}
	sf.UpsertDeployment(state.DeploymentRecord{
		ID:              vmID,
		VMID:            vmID,
		VMName:          "destroy-read-err",
		VMIP:            fipIP,
		FloatingIPID:    fipID,
		FloatingIPOwned: true,
		ProjectID:       faultProject,
		Region:          faultZone,
		Status:          "running",
		CreatedAt:       time.Now().Add(-time.Hour),
		UpdatedAt:       time.Now(),
	})
	if err := state.Write(state.DefaultPath(dir), sf); err != nil {
		t.Fatal(err)
	}

	// Step 1: preview sees transient GET 500 -> automatic release is blocked.
	prevText, prevErr := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID})
	prevMap := decode(t, prevText)
	if !prevErr || prevMap["status"] != "confirmation_required" {
		t.Fatalf("preview = %v (isErr=%v), want confirmation_required", prevMap, prevErr)
	}
	fipLine, _ := prevMap["floating_ip"].(string)
	if strings.Contains(fipLine, "will be released") {
		t.Fatalf("preview unexpectedly promised release on GET error: %q", fipLine)
	}

	// Step 2: confirm now that GET succeeds -> must demand reconfirmation, 0 DELETE VM, 0 DELETE FIP.
	confText, confErr := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
	confMap := decode(t, confText)
	if !confErr || confMap["status"] != "confirmation_required" {
		t.Fatalf("confirm after preview read error = %v (isErr=%v), want confirmation_required", confMap, confErr)
	}
	if cloud.deleteFIPCalls.Load() != 0 || cloud.deleteVMCalls.Load() != 0 {
		t.Fatalf("deletes before new consent = (vm=%d, fip=%d), want (0, 0)", cloud.deleteVMCalls.Load(), cloud.deleteFIPCalls.Load())
	}

	// Step 3: new consent after updated preview (showing release) proceeds cleanly.
	execText, execErr := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
	execMap := decode(t, execText)
	if execErr || execMap["status"] != "ok" || execMap["released_floating_ip"] != fipIP {
		t.Fatalf("after fresh consent = %v (isErr=%v), want status=ok and released_floating_ip=%q", execMap, execErr, fipIP)
	}
	if cloud.deleteFIPCalls.Load() != 1 || cloud.deleteVMCalls.Load() != 1 {
		t.Fatalf("deletes after fresh consent = (vm=%d, fip=%d), want (1, 1)", cloud.deleteVMCalls.Load(), cloud.deleteFIPCalls.Load())
	}
}

type fip409RefusalCloud struct {
	*faultCloud
	onBefore409 func()
	sgAddCalls  atomic.Int32
}

func (c *fip409RefusalCloud) CreateFloatingIP(_ context.Context, _ provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	if c.onBefore409 != nil {
		c.onBefore409()
	}
	return nil, clierrors.Wrap(clierrors.CodeAPIError, "floating IP name conflict", "", &provision.StatusError{
		Status: http.StatusConflict,
		Body:   `{"code":"already_exists","message":"floating IP name already exists"}`,
	})
}

func (c *fip409RefusalCloud) AddSecurityGroupRule(ctx context.Context, projectID, sgID string, rule provision.SGRule) (*provision.SGRule, error) {
	c.sgAddCalls.Add(1)
	return c.faultCloud.AddSecurityGroupRule(ctx, projectID, sgID, rule)
}

// When POST /floating-ips is refused with HTTP 409 and clearing the pre-create
// receipt in local state fails (OnRefused returns an error), deploy_apply must
// stop immediately with a persistence error and make 0 security group changes.
func TestDeployApply_OnFIPReserveRefusedPersistError_StopsBeforeSG(t *testing.T) {
	base := &faultCloud{noDial: true}
	cloud := &fip409RefusalCloud{faultCloud: base}
	r, dir := faultToolsRegistryOver(t, cloud)
	// The receipt has already been saved. Block only its removal on refusal.
	cloud.onBefore409 = func() { blockStateLock(t, dir) }

	plan := testDeployPlan("plan-409123456789", "sg-stop-vm", false, []int{80, 443})
	if err := deployplan.Save(dir, plan); err != nil {
		t.Fatal(err)
	}

	ansText, isErr := r.handlers["deploy_apply"](context.Background(), map[string]any{
		"plan_id":   plan.PlanID,
		"confirmed": true,
	})

	if !isErr {
		t.Fatalf("expected error on OnRefused state persist failure, got ok: %s", ansText)
	}
	sf, err := state.Read(state.DefaultPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	if len(sf.LostFloatingIPs) != 1 || sf.LostFloatingIPs[0].Attempt == "" {
		t.Fatal("expected the pre-create receipt to survive the failed update after HTTP 409")
	}
	if cloud.sgAddCalls.Load() != 0 {
		t.Fatalf("AddSecurityGroupRule calls = %d, want 0 after OnRefused persist error (text=%s)", cloud.sgAddCalls.Load(), ansText)
	}
	for _, call := range base.callLog() {
		if strings.Contains(call, "SecurityGroupRule") {
			t.Fatalf("unexpected SG mutation after OnRefused persist error: %v", base.callLog())
		}
	}
}

func requireVMAccessRefusal(t *testing.T, cloud *disappearingTargetFIPCloud, result map[string]any, isErr bool) {
	t.Helper()
	if !isErr || result["reason"] != clierrors.CodeConfigInvalid || cloud.vmPosts.Load() != 0 || cloud.fipPosts.Load() != 0 {
		t.Fatalf("expected CONFIG_INVALID before any creates: isErr=%v reason=%v vmPosts=%d fipPosts=%d",
			isErr, result["reason"], cloud.vmPosts.Load(), cloud.fipPosts.Load())
	}
}

// In personal CLI mode with a password-based image, a successful POST /vms
// followed by a late FIP collision must never leak the raw password into
// preview output or the saved plan, and reconfirmation must preserve owner
// access via a 0600 vm-access file containing the exact generated password.
func TestDeployApply_PersonalCLI_LateFIPCollisionPreservesPassword(t *testing.T) {
	cloud := &disappearingTargetFIPCloud{
		faultCloud:  &faultCloud{noDial: true},
		collideOnce: true,
		fipName:     "pw-late-vm-fip",
	}
	r, dir := faultToolsRegistryOver(t, cloud)
	plan := testDeployPlan("plan-aabbccddeeff", "pw-late-vm", true, nil)
	if err := deployplan.Save(dir, plan); err != nil {
		t.Fatal(err)
	}

	ctx := WithCaller(WithVMAccessMode(context.Background(), VMAccessPersonal), &Caller{Yes: true})
	// Step 1: on platforms without verified owner-only vm-access permissions,
	// password-only personal CLI must fail closed BEFORE POST /vms (0 creates).
	text1, isErr1 := r.handlers["deploy_apply"](ctx, map[string]any{
		"plan_id":   plan.PlanID,
		"confirmed": true,
	})
	m1 := decode(t, text1)
	if !config.VMAccessSupported() {
		requireVMAccessRefusal(t, cloud, m1, isErr1)
		return
	}
	// On Unix: apply creates VM, then hits late FIP collision -> confirmation_required.
	if !isErr1 || m1["status"] != "confirmation_required" {
		t.Fatalf("step 1 = %v (isErr=%v), want confirmation_required", m1, isErr1)
	}
	cloud.mu.Lock()
	pw := cloud.capturedPass
	cloud.mu.Unlock()
	if pw == "" {
		t.Fatal("expected generated password in CreateVM request")
	}
	// Raw password must NEVER appear in confirmation_required preview or saved plan JSON.
	if strings.Contains(text1, pw) {
		t.Fatalf("raw password leaked in confirmation_required output: %s", text1)
	}
	planBytes, err := os.ReadFile(filepath.Join(config.DataDir(dir), "plans", plan.PlanID+".json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(planBytes), pw) {
		t.Fatalf("raw password leaked into saved plan JSON")
	}
	tok, _ := m1["preview_token"].(string)
	if tok == "" {
		t.Fatalf("step 1 missing preview_token: %s", text1)
	}

	// Step 2 (fresh CLI process): confirm with preview_token -> adopts VM and preserves access_file.
	r2, _ := faultToolsRegistryOverDir(t, cloud, dir)
	text2, isErr2 := r2.handlers["deploy_apply"](ctx, map[string]any{
		"plan_id":       plan.PlanID,
		"confirmed":     true,
		"preview_token": tok,
	})
	m2 := decode(t, text2)
	if isErr2 || m2["status"] != "running" {
		t.Fatalf("step 2 = %v (isErr=%v), want running", m2, isErr2)
	}
	if cloud.vmPosts.Load() != 1 {
		t.Fatalf("vmPosts = %d, want 1", cloud.vmPosts.Load())
	}
	relPath, _ := m2["access_file"].(string)
	if relPath == "" {
		t.Fatalf("owner access lost after late FIP collision reconfirm: %s", text2)
	}
	absPath := filepath.Join(config.Dir(), relPath)
	info, err := os.Stat(absPath)
	if err != nil {
		t.Fatalf("stat access_file %s: %v", absPath, err)
	}
	if config.PermissionsEnforced() && info.Mode().Perm() != 0o600 {
		t.Fatalf("access_file mode = %04o, want 0600", info.Mode().Perm())
	}
	gotBytes, err := os.ReadFile(absPath)
	if err != nil {
		t.Fatalf("read access_file: %v", err)
	}
	if strings.TrimSpace(string(gotBytes)) != pw {
		t.Fatalf("access_file password mismatch")
	}
}

// An interrupted named provision sent with preview_token #1 must have its open
// intent settled when a subsequent preview issues preview_token #2 and the same
// named provision completes successfully.
func TestProvision_InterruptedThenCompletedWithNewPreviewToken_SettlesOldIntent(t *testing.T) {
	cloud := &faultCloud{noDial: true}
	r, dir := faultToolsRegistryOver(t, cloud)

	// Step 1: preview #1 -> preview_token #1.
	p1Text, _ := r.handlers["provision"](context.Background(), map[string]any{"name": "intent-web"})
	p1 := decode(t, p1Text)
	tok1, _ := p1["preview_token"].(string)
	if tok1 == "" {
		t.Fatalf("preview #1 missing preview_token: %s", p1Text)
	}

	// Step 2: confirmed call #1 is interrupted after POST /vms (leaving an open intent).
	cloud.failNth("CreateVM", 1, faultLost)
	_, isErr1 := withTestApproval(r.handlers["provision"])(context.Background(), map[string]any{
		"name":          "intent-web",
		"confirmed":     true,
		"preview_token": tok1,
	})
	if !isErr1 {
		t.Fatal("expected interrupted CreateVM error")
	}
	pendingBefore := intent.Pending(intent.Dir(dir))
	if len(pendingBefore) == 0 {
		t.Fatal("expected at least 1 pending intent after interrupted provision")
	}

	// Step 3: new preview #2 issues a DIFFERENT preview_token #2 (clearing any
	// unconfirmed VM first so preview #2 and confirmed #2 share the same target).
	cloud.vms = nil
	r2, _ := faultToolsRegistryOverDir(t, cloud, dir)
	p2Text, _ := r2.handlers["provision"](context.Background(), map[string]any{"name": "intent-web"})
	p2 := decode(t, p2Text)
	tok2, _ := p2["preview_token"].(string)
	if tok2 == "" || tok2 == tok1 {
		t.Fatalf("preview #2 token = %q (tok1=%q), want distinct non-empty token", tok2, tok1)
	}

	// Step 4: the preview binds the target. An interrupted create also
	// requires explicit permission to send a second billable request.
	interrupted, _ := p2["interrupted"].(map[string]any)
	retry := stringArg(interrupted, "retry_confirmation")
	if retry == "" || len(intent.Pending(intent.Dir(dir))) != len(pendingBefore) {
		t.Fatalf("expected a retry question with the original receipt still open: %s", p2Text)
	}
	r2.CutCallAnswered(context.Background(), "provision", map[string]any{"name": "intent-web"}, interrupted)
	okText, okErr := withTestApproval(r2.handlers["provision"])(context.Background(), map[string]any{
		"name":               "intent-web",
		"confirmed":          true,
		"preview_token":      tok2,
		"retry_confirmation": retry,
	})
	if okErr {
		t.Fatalf("retry with tok2 failed: %s", okText)
	}
	pendingAfter := intent.Pending(intent.Dir(dir))
	if len(pendingAfter) != 0 {
		t.Fatalf("old intent was not settled after retry with new preview_token: %+v", pendingAfter)
	}
}

type persistErrStageCloud struct {
	*faultCloud
	onAfterVMDetail  func()
	onAfterFIPCreate func()
}

func (c *persistErrStageCloud) GetVMDetail(ctx context.Context, id string) (*provision.VMDetail, error) {
	d, err := c.faultCloud.GetVMDetail(ctx, id)
	if c.onAfterVMDetail != nil {
		c.onAfterVMDetail()
	}
	return d, err
}

func (c *persistErrStageCloud) CreateFloatingIP(ctx context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	f, err := c.faultCloud.CreateFloatingIP(ctx, req)
	if c.onAfterFIPCreate != nil {
		c.onAfterFIPCreate()
	}
	return f, err
}

// When persisting a deployment update fails after a FIP persistErr (both
// before and after FIP creation), deploy_apply must not falsely claim that the
// VM is absent from state when its record is already in state.json; and the
// error hint must use CLI commands for CLI callers and MCP tool names for MCP
// callers in both EN and RU.
func TestDeployApply_PersistError_AccurateStateMessageAndSurfaceHint(t *testing.T) {
	origLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(origLang) })

	for _, stage := range []string{"before_fip", "after_fip"} {
		for _, tc := range []struct {
			name         string
			lang         string
			isCLI        bool
			wantContains []string
			wantAbsent   []string
			wantNotFalse string
		}{
			{
				name:         "cli_en",
				lang:         i18n.EN,
				isCLI:        true,
				wantContains: []string{"evo vpc fips", "evo deploy apply plan-778899001122"},
				wantAbsent:   []string{"list_floating_ips", "deploy_apply"},
				wantNotFalse: "is not in the state either",
			},
			{
				name:         "cli_ru",
				lang:         i18n.RU,
				isCLI:        true,
				wantContains: []string{"evo vpc fips", "evo deploy apply plan-778899001122"},
				wantAbsent:   []string{"list_floating_ips", "deploy_apply"},
				wantNotFalse: "тоже нет в state",
			},
			{
				name:         "mcp_en",
				lang:         i18n.EN,
				isCLI:        false,
				wantContains: []string{"list_floating_ips", "deploy_apply"},
				wantAbsent:   []string{"evo vpc fips", "evo deploy apply"},
				wantNotFalse: "is not in the state either",
			},
			{
				name:         "mcp_ru",
				lang:         i18n.RU,
				isCLI:        false,
				wantContains: []string{"list_floating_ips", "deploy_apply"},
				wantAbsent:   []string{"evo vpc fips", "evo deploy apply"},
				wantNotFalse: "тоже нет в state",
			},
		} {
			t.Run(stage+"_"+tc.name, func(t *testing.T) {
				i18n.SetLang(tc.lang)
				base := &faultCloud{noDial: true}
				cloud := &persistErrStageCloud{faultCloud: base}
				r, dir := faultToolsRegistryOver(t, cloud)
				blockUpdate := func() { blockStateLock(t, dir) }
				if stage == "before_fip" {
					cloud.onAfterVMDetail = blockUpdate
				} else {
					cloud.onAfterFIPCreate = blockUpdate
				}

				plan := testDeployPlan("plan-778899001122", "persist-msg-vm", false, nil)
				if err := deployplan.Save(dir, plan); err != nil {
					t.Fatal(err)
				}

				ctx := context.Background()
				if tc.isCLI {
					ctx = WithCaller(ctx, &Caller{Yes: true})
				}
				ansText, isErr := r.handlers["deploy_apply"](ctx, map[string]any{
					"plan_id":   plan.PlanID,
					"confirmed": true,
				})
				if !isErr {
					t.Fatalf("expected persistErr, got ok: %s", ansText)
				}
				sf, err := state.Read(state.DefaultPath(dir))
				if err != nil {
					t.Fatal(err)
				}
				if len(sf.Deployments) != 1 || sf.Deployments[0].VMID == "" || sf.Deployments[0].PlanID != plan.PlanID {
					t.Fatal("the VM must already be recorded when the update fails")
				}
				wantCreates := 0
				if stage == "after_fip" {
					wantCreates = 1
				}
				if got := countCloudCalls(base, "CreateFloatingIP"); got != wantCreates {
					t.Fatalf("CreateFloatingIP calls = %d, want %d", got, wantCreates)
				}
				ans := decode(t, ansText)
				errMsg, _ := ans["error"].(string)
				if strings.Contains(errMsg, tc.wantNotFalse) {
					t.Fatalf("error falsely claimed VM is absent from state: %q", errMsg)
				}
				hint, _ := ans["hint"].(string)
				for _, want := range tc.wantContains {
					if !strings.Contains(hint, want) {
						t.Errorf("hint = %q, want %q", hint, want)
					}
				}
				for _, bad := range tc.wantAbsent {
					if strings.Contains(hint, bad) {
						t.Errorf("hint = %q, must not contain %q", hint, bad)
					}
				}
			})
		}
	}

	// Verify state.Read returning error (unreadable state) does not falsely assert absence.
	t.Run("unreadable_state_does_not_assert_absence", func(t *testing.T) {
		i18n.SetLang(i18n.RU)
		base := &faultCloud{noDial: true}
		cloud := &persistErrStageCloud{faultCloud: base}
		r, dir := faultToolsRegistryOver(t, cloud)
		statePath := state.DefaultPath(dir)
		cloud.onAfterFIPCreate = func() {
			_ = os.Remove(statePath)
			_ = os.MkdirAll(statePath, 0o700)
		}
		t.Cleanup(func() { _ = os.RemoveAll(statePath) })

		plan := testDeployPlan("plan-889900112233", "unreadable-vm", false, nil)
		if err := deployplan.Save(dir, plan); err != nil {
			t.Fatal(err)
		}
		ansText, isErr := r.handlers["deploy_apply"](context.Background(), map[string]any{
			"plan_id":   plan.PlanID,
			"confirmed": true,
		})
		if !isErr {
			t.Fatalf("expected error, got ok: %s", ansText)
		}
		ans := decode(t, ansText)
		errMsg, _ := ans["error"].(string)
		if strings.Contains(errMsg, "тоже нет в state") {
			t.Fatalf("unreadable state falsely claimed VM is not in state: %q", errMsg)
		}
	})
}

// Personal CLI must refuse a password-only public VM before POST /vms if
// private storage is unsupported or the configuration directory is unsafe.
func TestPersonalCLI_PasswordOnly_FailsClosedWhenVMAccessUnavailable(t *testing.T) {
	unsafeCfg := filepath.Join(t.TempDir(), "unsafe-evo-cfg")
	if err := os.MkdirAll(unsafeCfg, 0o755); err != nil {
		t.Fatal(err)
	}
	if config.PermissionsEnforced() {
		if err := os.Chmod(unsafeCfg, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cloud := &disappearingTargetFIPCloud{
		faultCloud: &faultCloud{noDial: true},
		fipName:    "pw-failclosed-fip",
	}
	r, dir := faultToolsRegistryOver(t, cloud)
	t.Setenv(config.EnvConfigDir, unsafeCfg)
	plan := testDeployPlan("plan-112233445566", "pw-failclosed", true, nil)
	if err := deployplan.Save(dir, plan); err != nil {
		t.Fatal(err)
	}
	ctx := WithCaller(WithVMAccessMode(context.Background(), VMAccessPersonal), &Caller{Yes: true})
	text, isErr := r.handlers["deploy_apply"](ctx, map[string]any{
		"plan_id":   plan.PlanID,
		"confirmed": true,
	})
	requireVMAccessRefusal(t, cloud, decode(t, text), isErr)
}

type destroyRefreshFailFIPCloud struct {
	*faultCloud
	fipID      string
	fipIP      string
	vmID       string
	mu         sync.Mutex
	failNext   bool
	fipDeletes atomic.Int32
}

func (c *destroyRefreshFailFIPCloud) GetFloatingIP(_ context.Context, id string) (*provision.FloatingIP, error) {
	c.mu.Lock()
	fail := c.failNext
	c.failNext = false
	c.mu.Unlock()
	if id == c.fipID {
		if fail {
			return nil, &provision.StatusError{Status: http.StatusInternalServerError}
		}
		return &provision.FloatingIP{
			ID:        c.fipID,
			Name:      "fip-" + c.vmID,
			IPAddress: c.fipIP,
			State:     "in_use",
			VM:        json.RawMessage(`{"id":"` + c.vmID + `"}`),
		}, nil
	}
	return nil, clierrors.New(clierrors.CodeNotFound, "not found", "")
}

func (c *destroyRefreshFailFIPCloud) DeleteFloatingIP(_ context.Context, id, _ string) error {
	if id == c.fipID {
		c.fipDeletes.Add(1)
	}
	return nil
}

// In targeted destroy: preview=release -> receipts change -> GET FIP error
// during preview refresh (user is shown conflict/keep) -> GET FIP succeeds.
// The remembered preview signature must match the conflict/keep shown on
// refresh, NEVER stale release, so 0 DELETE FIP occur until a fresh release
// preview is explicitly confirmed.
func TestDestroyTargeted_PreviewRefreshReadError_DoesNotKeepStaleReleaseSig(t *testing.T) {
	const (
		vmName = "refresh-destroy-vm"
		fipIP  = "203.0.113.144"
	)
	vmID := faultID(0xe1)
	fipID := faultID(0xe2)
	base := &faultCloud{
		noDial: true,
		vms:    []faultVM{{ID: vmID, Name: vmName, Status: "active", CreatedAt: time.Now().Add(-time.Minute)}},
	}
	cloud := &destroyRefreshFailFIPCloud{
		faultCloud: base,
		fipID:      fipID,
		fipIP:      fipIP,
		vmID:       vmID,
	}
	r, dir := faultToolsRegistryOver(t, cloud)
	sf := &state.File{Version: state.CurrentVersion}
	sf.UpsertDeployment(state.DeploymentRecord{
		ID:              vmID,
		VMID:            vmID,
		VMName:          vmName,
		VMIP:            fipIP,
		FloatingIPID:    fipID,
		FloatingIPOwned: true,
		ProjectID:       faultProject,
		Region:          faultZone,
		Status:          "running",
		CreatedAt:       time.Now().Add(-time.Minute),
		UpdatedAt:       time.Now(),
	})
	if err := state.Write(state.DefaultPath(dir), sf); err != nil {
		t.Fatal(err)
	}

	// Step 1: initial preview succeeds -> shows release.
	t1, isErr1 := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID})
	m1 := decode(t, t1)
	if !isErr1 || m1["status"] != "confirmation_required" {
		t.Fatalf("step 1 = %v (isErr=%v), want confirmation_required", m1, isErr1)
	}
	if !strings.Contains(t1, "will be released") {
		t.Fatalf("step 1 expected 'will be released' in preview: %s", t1)
	}

	// Receipts change in state AND next GET /floating-ips/{id} fails on refresh.
	sf.LostFloatingIPs = []state.LostFloatingIP{{
		Name:        "lost-extra-fip",
		Attempt:     "evo-fip-lost-1",
		ProjectID:   faultProject,
		VMName:      vmName,
		VMID:        vmID,
		RequestedAt: time.Now().Add(-time.Minute),
	}}
	if err := state.Write(state.DefaultPath(dir), sf); err != nil {
		t.Fatal(err)
	}
	cloud.mu.Lock()
	cloud.failNext = true
	cloud.mu.Unlock()

	// Step 2: confirmed=true triggers preview refresh because receipts changed;
	// GET FIP fails -> preview must show keep/conflict (not release) and 0 DELETE FIP.
	t2, isErr2 := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
	m2 := decode(t, t2)
	if !isErr2 || m2["status"] != "confirmation_required" {
		t.Fatalf("step 2 = %v (isErr=%v), want confirmation_required", m2, isErr2)
	}
	if cloud.fipDeletes.Load() != 0 {
		t.Fatalf("step 2 deleted %d FIPs, want 0", cloud.fipDeletes.Load())
	}

	// Step 3: GET FIP now succeeds, user confirms what step 2 showed (conflict/keep).
	// Must NOT delete the FIP yet: must require separate consent to a release preview.
	t3, isErr3 := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
	m3 := decode(t, t3)
	if !isErr3 || m3["status"] != "confirmation_required" {
		t.Fatalf("step 3 = %v (isErr=%v), want confirmation_required for fresh release preview", m3, isErr3)
	}
	if cloud.fipDeletes.Load() != 0 {
		t.Fatalf("step 3 deleted %d FIPs before explicit release consent, want 0", cloud.fipDeletes.Load())
	}

	// Step 4: now that step 3 showed release, confirming deletes the FIP.
	t4, isErr4 := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
	if isErr4 {
		t.Fatalf("step 4 expected success after confirming release preview, got err: %s", t4)
	}
	if cloud.fipDeletes.Load() != 1 {
		t.Fatalf("step 4 deleted %d FIPs, want 1", cloud.fipDeletes.Load())
	}
}

type appearingVMOnSecondListCloud struct {
	*faultCloud
	mu           sync.Mutex
	appearAfterN int
	listCalls    int
	appearingVM  *provision.VM
	vmPosts      atomic.Int32
	fipPosts     atomic.Int32
	fipAttaches  atomic.Int32
	sgAdds       atomic.Int32
}

func (c *appearingVMOnSecondListCloud) ListVMsInProject(ctx context.Context, projectID string) ([]*provision.VM, error) {
	c.mu.Lock()
	c.listCalls++
	n := c.listCalls
	vm := c.appearingVM
	after := c.appearAfterN
	c.mu.Unlock()
	list, err := c.faultCloud.ListVMsInProject(ctx, projectID)
	if err != nil {
		return nil, err
	}
	if n >= after && vm != nil {
		cp := *vm
		list = append(list, &cp)
	}
	return list, nil
}

func (c *appearingVMOnSecondListCloud) CreateVM(ctx context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
	c.vmPosts.Add(1)
	return c.faultCloud.CreateVM(ctx, req)
}

func (c *appearingVMOnSecondListCloud) CreateFloatingIP(ctx context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	c.fipPosts.Add(1)
	return c.faultCloud.CreateFloatingIP(ctx, req)
}

func (c *appearingVMOnSecondListCloud) AttachFloatingIP(ctx context.Context, fipID, projectID, ifaceID, name string) (*provision.FloatingIP, error) {
	c.fipAttaches.Add(1)
	return c.faultCloud.AttachFloatingIP(ctx, fipID, projectID, ifaceID, name)
}

func (c *appearingVMOnSecondListCloud) AddSecurityGroupRule(ctx context.Context, projectID, sgID string, rule provision.SGRule) (*provision.SGRule, error) {
	c.sgAdds.Add(1)
	return c.faultCloud.AddSecurityGroupRule(ctx, projectID, sgID, rule)
}

// When deploy_apply preview agreed on create (empty VM list), and a subsequent
// VM list read (either in pre-apply check or inside ApplyWithOptions) returns a
// matching adoptable same-named VM, deploy_apply must NOT silently switch to
// adopt: it must require fresh confirmation with 0 VM, FIP, and SG mutations.
func TestDeployApply_AgreedCreate_DoesNotSilentlyAdoptExistingVM(t *testing.T) {
	for _, tc := range []struct {
		name           string
		appearAfterN   int
		floatingIP     bool
		pendingAttempt bool
	}{
		{name: "public_appears_in_apply_recheck", appearAfterN: 2, floatingIP: true},
		{name: "public_appears_in_pre_apply_check", appearAfterN: 1, floatingIP: true},
		{name: "private_appears_in_apply_recheck", appearAfterN: 2, floatingIP: false},
		{name: "public_pending_attempt_appears_on_last_list", appearAfterN: 3, floatingIP: true, pendingAttempt: true},
		{name: "private_pending_attempt_appears_on_last_list", appearAfterN: 3, floatingIP: false, pendingAttempt: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vmID := faultID(0xe4)
			plan := withOwnerSSHKey(testDeployPlan("plan-334455667788", "no-silent-adopt", false, []int{80, 443}))
			plan.Network.FloatingIP = tc.floatingIP
			plan.CreatedAt = time.Now().Add(-2 * time.Minute)
			const attemptDesc = "evo-vm-pending-attempt-1"

			appearing := &provision.VM{
				ID:        vmID,
				Name:      plan.VM.Name,
				Status:    "active",
				Region:    plan.VM.Zone.ID,
				CreatedAt: time.Now().Add(-time.Minute),
			}
			if tc.pendingAttempt {
				appearing.CreationDescription = attemptDesc
			}
			cloud := &appearingVMOnSecondListCloud{
				faultCloud:   &faultCloud{noDial: true},
				appearAfterN: tc.appearAfterN,
				appearingVM:  appearing,
			}
			r, dir := faultToolsRegistryOver(t, cloud)
			if err := deployplan.Save(dir, plan); err != nil {
				t.Fatal(err)
			}
			if tc.pendingAttempt {
				sf := &state.File{Version: state.CurrentVersion}
				sf.NoteDeployAttempt(faultProject, plan.VM.Name, plan.PlanID, "", attemptDesc, nil)
				if err := state.Write(state.DefaultPath(dir), sf); err != nil {
					t.Fatal(err)
				}
			}

			// Step 1: preview -> agrees on create (no adopting vm_id).
			t1, isErr1 := r.handlers["deploy_apply"](context.Background(), map[string]any{"plan_id": plan.PlanID})
			m1 := decode(t, t1)
			if !isErr1 || m1["status"] != "confirmation_required" {
				t.Fatalf("step 1 = %v (isErr=%v), want confirmation_required", m1, isErr1)
			}
			if m1["vm_id"] != nil {
				t.Fatalf("step 1 expected create preview without vm_id, got %v", m1["vm_id"])
			}
			tok, _ := m1["preview_token"].(string)

			// Step 2: confirm create; re-read returns adoptable VM -> must stop for
			// fresh adoption consent with 0 VM, FIP, and SG mutations.
			args2 := map[string]any{"plan_id": plan.PlanID, "confirmed": true}
			if tok != "" {
				args2["preview_token"] = tok
			}
			t2, isErr2 := r.handlers["deploy_apply"](context.Background(), args2)
			m2 := decode(t, t2)
			if !isErr2 || m2["status"] != "confirmation_required" {
				t.Fatalf("step 2 = %v (isErr=%v), want confirmation_required refusing silent create->adopt", m2, isErr2)
			}
			if m2["vm_id"] != vmID {
				t.Fatalf("step 2 vm_id = %v, want %q (full=%s)", m2["vm_id"], vmID, t2)
			}
			if cloud.vmPosts.Load() != 0 || cloud.fipPosts.Load() != 0 || cloud.fipAttaches.Load() != 0 || cloud.sgAdds.Load() != 0 {
				t.Fatalf("unexpected mutations on create->adopt refusal: vmPosts=%d fipPosts=%d fipAttaches=%d sgAdds=%d",
					cloud.vmPosts.Load(), cloud.fipPosts.Load(), cloud.fipAttaches.Load(), cloud.sgAdds.Load())
			}
			if tc.pendingAttempt {
				sfAfter, err := state.Read(state.DefaultPath(dir))
				if err != nil {
					t.Fatal(err)
				}
				if got := sfAfter.PendingDeployAttempts(faultProject, plan.PlanID); len(got) != 1 || got[0].Description != attemptDesc {
					t.Fatalf("pending deploy attempt receipt was not preserved: %+v", got)
				}
				if dep := sfAfter.FindDeployment(vmID); dep != nil {
					t.Fatalf("deployment record should not have been written before new adoption consent: %+v", dep)
				}
			}
		})
	}
}

type disappearingProvisionAdoptCloud struct {
	*faultCloud
	targetID string
	getCount atomic.Int32
	vmPosts  atomic.Int32
	fipPosts atomic.Int32
}

func (c *disappearingProvisionAdoptCloud) GetVM(ctx context.Context, id string) (*provision.VM, error) {
	if id == c.targetID {
		// First GetVM (during planProvision) sees the creating VM; subsequent GetVM
		// (during provisionVM execution) returns VM_NOT_FOUND.
		if c.getCount.Add(1) > 1 {
			return nil, clierrors.New(clierrors.CodeVMNotFound, "not found", "")
		}
	}
	return c.faultCloud.GetVM(ctx, id)
}

func (c *disappearingProvisionAdoptCloud) CreateVM(ctx context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
	c.vmPosts.Add(1)
	return c.faultCloud.CreateVM(ctx, req)
}

func (c *disappearingProvisionAdoptCloud) CreateFloatingIP(ctx context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	c.fipPosts.Add(1)
	return c.faultCloud.CreateFloatingIP(ctx, req)
}

// When planProvision pins an existing creating VM to adopt and that VM
// disappears before provisionVM re-reads it, provisionVM must stop with
// VM_NOT_FOUND and send 0 POST /vms (including when no_public_ip=true).
func TestProvision_PinnedAdoptDisappearsBeforeExecute_ZeroCreates(t *testing.T) {
	for _, noPublicIP := range []bool{false, true} {
		name := "public"
		if noPublicIP {
			name = "no_public_ip"
		}
		t.Run(name, func(t *testing.T) {
			vmID := faultID(0xe6)
			vmName := "vanish-adopt-" + name
			base := &faultCloud{
				noDial: true,
				vms:    []faultVM{{ID: vmID, Name: vmName, Status: "creating", CreatedAt: time.Now().Add(-time.Minute)}},
			}
			cloud := &disappearingProvisionAdoptCloud{
				faultCloud: base,
				targetID:   vmID,
			}
			r, dir := faultToolsRegistryOver(t, cloud)
			sf := &state.File{Version: state.CurrentVersion}
			sf.UpsertDeployment(state.DeploymentRecord{
				ID:        vmID,
				VMID:      vmID,
				VMName:    vmName,
				Source:    state.SourceProvision,
				ProjectID: faultProject,
				Region:    faultZone,
				Status:    "creating",
				CreatedAt: time.Now().Add(-time.Minute),
				UpdatedAt: time.Now(),
			})
			if err := state.Write(state.DefaultPath(dir), sf); err != nil {
				t.Fatal(err)
			}

			text, isErr := r.handlers["provision"](WithConsentSession(t.Context(), "test"), map[string]any{
				"name":           vmName,
				"no_public_ip":   noPublicIP,
				"image_metadata": map[string]any{"ssh_key": provisionOwnerKey},
				"confirmed":      true,
			})
			m := decode(t, text)
			if !isErr || m["reason"] != clierrors.CodeVMNotFound {
				t.Fatalf("expected VM_NOT_FOUND when pinned adopt VM vanished, got isErr=%v res=%s", isErr, text)
			}
			if cloud.vmPosts.Load() != 0 {
				t.Fatalf("vmPosts = %d, want 0", cloud.vmPosts.Load())
			}
			if cloud.fipPosts.Load() != 0 {
				t.Fatalf("fipPosts = %d, want 0", cloud.fipPosts.Load())
			}
		})
	}
}

type canonicalForeignFIPCloud struct {
	*faultCloud
	vmID       string
	fipID      string
	fipName    string
	fipIP      string
	fipDeletes atomic.Int32
}

func (c *canonicalForeignFIPCloud) GetVMDetail(_ context.Context, id string) (*provision.VMDetail, error) {
	return &provision.VMDetail{
		ID:    id,
		State: "active",
		Interfaces: []provision.VMInterface{{
			ID:      "if-canon-1",
			Primary: true,
			State:   "created",
			FloatingIP: &provision.IfaceFloatingIP{
				ID:        c.fipID,
				Name:      c.fipName,
				IPAddress: c.fipIP,
				State:     "in_use",
			},
		}},
	}, nil
}

func (c *canonicalForeignFIPCloud) GetFloatingIP(_ context.Context, id string) (*provision.FloatingIP, error) {
	if id == c.fipID {
		return &provision.FloatingIP{
			ID:        c.fipID,
			Name:      c.fipName,
			IPAddress: c.fipIP,
			State:     "in_use",
			VM:        json.RawMessage(`{"id":"` + c.vmID + `"}`),
		}, nil
	}
	return nil, clierrors.New(clierrors.CodeNotFound, "not found", "")
}

func (c *canonicalForeignFIPCloud) ListFloatingIPs(_ context.Context, _ string) ([]*provision.FloatingIP, error) {
	return []*provision.FloatingIP{{
		ID:        c.fipID,
		Name:      c.fipName,
		IPAddress: c.fipIP,
		State:     "in_use",
		VM:        json.RawMessage(`{"id":"` + c.vmID + `"}`),
	}}, nil
}

func (c *canonicalForeignFIPCloud) DeleteFloatingIP(_ context.Context, id, _ string) error {
	if id == c.fipID {
		c.fipDeletes.Add(1)
	}
	return nil
}

// A recorded floating IP with explicit floating_ip_owned=false and a canonical
// evo FIP name must preserve floating_ip_owned=false across a repeat
// deploy_apply (both with the same plan_id and with a different plan_id) and
// must NOT be deleted by destroy without explicit release_ip.
func TestDeployApply_ExplicitForeignCanonicalFIP_PreservedThroughRepeatAndDestroy(t *testing.T) {
	for _, tc := range []struct {
		name           string
		recordedPlanID string
	}{
		{name: "same_plan_id", recordedPlanID: "plan-445566778899"},
		{name: "different_plan_id", recordedPlanID: "plan-112233445566"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const (
				vmName = "canon-foreign"
				fipIP  = "203.0.113.155"
			)
			vmID := faultID(0xe8)
			fipID := faultID(0xe9)
			plan := testDeployPlan("plan-445566778899", vmName, false, nil)
			base := &faultCloud{
				noDial: true,
				vms:    []faultVM{{ID: vmID, Name: vmName, Status: "active", CreatedAt: time.Now().Add(-time.Minute)}},
			}
			cloud := &canonicalForeignFIPCloud{
				faultCloud: base,
				vmID:       vmID,
				fipID:      fipID,
				fipName:    vmName + "-fip", // canonical evo FIP name!
				fipIP:      fipIP,
			}
			r, dir := faultToolsRegistryOver(t, cloud)
			if err := deployplan.Save(dir, plan); err != nil {
				t.Fatal(err)
			}
			sf := &state.File{Version: state.CurrentVersion}
			rec := state.DeploymentRecord{
				ID:           vmID,
				VMID:         vmID,
				VMName:       vmName,
				VMIP:         fipIP,
				FloatingIPID: fipID,
				PlanID:       tc.recordedPlanID,
				Source:       state.SourceDeployApply,
				ProjectID:    faultProject,
				Region:       faultZone,
				Status:       "creating",
				CreatedAt:    time.Now().Add(-time.Minute),
				UpdatedAt:    time.Now(),
			}
			rec.MarkFloatingIPNotOwned()
			sf.UpsertDeployment(rec)
			if err := state.Write(state.DefaultPath(dir), sf); err != nil {
				t.Fatal(err)
			}

			// Repeat deploy_apply adopts the VM and sees the attached canonical-named FIP.
			tApply, isErr := r.handlers["deploy_apply"](context.Background(), map[string]any{
				"plan_id":   plan.PlanID,
				"confirmed": true,
			})
			if isErr {
				t.Fatalf("repeat deploy_apply failed: %s", tApply)
			}
			sfAfterApply, err := state.Read(state.DefaultPath(dir))
			if err != nil {
				t.Fatal(err)
			}
			saved := sfAfterApply.FindDeployment(vmID)
			if saved == nil || saved.FloatingIPID != fipID || saved.FloatingIPOwned || !saved.ExplicitForeignFloatingIP() {
				t.Fatalf("after repeat apply: saved = %+v (explicitForeign=%v), want FloatingIPID=%q FloatingIPOwned=false explicitForeign=true",
					saved, saved != nil && saved.ExplicitForeignFloatingIP(), fipID)
			}

			// Default targeted destroy (without explicit release_ip=true) must keep the FIP (0 DELETE).
			tDest, isErrDest := r.handlers["destroy"](context.Background(), map[string]any{
				"vm_id":     vmID,
				"confirmed": true,
			})
			if isErrDest {
				t.Fatalf("destroy failed: %s", tDest)
			}
			if cloud.fipDeletes.Load() != 0 {
				t.Fatalf("destroy deleted %d FIPs for explicit floating_ip_owned=false canonical FIP, want 0", cloud.fipDeletes.Load())
			}
		})
	}
}

// Direct successful personal CLI deploy_apply must remove the vm-access backup
// file AND clear the deployment's vm-access binding so a repeat request for the
// same plan_id does not report a dangling access_file. Separately, an
// intermediate wait=false response keeps the local backup file and reports a
// truthful note mentioning the backup file instead of "evo keeps it nowhere".
func TestDeployApply_PersonalCLI_DirectSuccessClearsAccessBindingAndIntermediateNote(t *testing.T) {
	t.Run("direct_success_clears_binding", func(t *testing.T) {
		cloud := &disappearingTargetFIPCloud{
			faultCloud: &faultCloud{noDial: true},
			fipName:    "pw-direct-ok-fip",
		}
		r, dir := faultToolsRegistryOver(t, cloud)
		plan := testDeployPlan("plan-556677889900", "pw-direct-ok", true, nil)
		if err := deployplan.Save(dir, plan); err != nil {
			t.Fatal(err)
		}
		ctx := WithCaller(WithVMAccessMode(context.Background(), VMAccessPersonal), &Caller{Yes: true})
		t1, isErr1 := r.handlers["deploy_apply"](ctx, map[string]any{
			"plan_id":   plan.PlanID,
			"confirmed": true,
		})
		m1 := decode(t, t1)
		if !config.VMAccessSupported() {
			requireVMAccessRefusal(t, cloud, m1, isErr1)
			return
		}
		if isErr1 || m1["status"] != "running" {
			t.Fatalf("direct apply = %v (isErr=%v), want running", m1, isErr1)
		}
		if m1["password"] == nil || m1["password"] == "" {
			t.Fatalf("direct apply missing password: %s", t1)
		}
		// Ensure vm-access dir has no leftover files.
		if entries, err := os.ReadDir(filepath.Join(config.Dir(), "vm-access")); err == nil && len(entries) != 0 {
			t.Fatalf("leftover vm-access files after direct success: %v", entries)
		}

		// Repeat request for the same plan_id must NOT return a dangling access_file.
		t2, isErr2 := r.handlers["deploy_apply"](ctx, map[string]any{
			"plan_id":   plan.PlanID,
			"confirmed": true,
		})
		m2 := decode(t, t2)
		if !isErr2 {
			t.Fatalf("repeat apply on completed plan should error, got ok: %s", t2)
		}
		if m2["access_file"] != nil {
			t.Fatalf("repeat apply returned dangling access_file %v after direct success (full=%s)", m2["access_file"], t2)
		}
	})

	t.Run("intermediate_creating_note_matches_backup_file", func(t *testing.T) {
		cloud := &creatingStatusCloud{
			disappearingTargetFIPCloud: &disappearingTargetFIPCloud{
				faultCloud: &faultCloud{noDial: true},
				fipName:    "pw-waitfalse-fip",
			},
		}
		r, dir := faultToolsRegistryOver(t, cloud)
		plan := testDeployPlan("plan-667788990011", "pw-waitfalse", true, nil)
		if err := deployplan.Save(dir, plan); err != nil {
			t.Fatal(err)
		}
		ctx := WithCaller(WithVMAccessMode(context.Background(), VMAccessPersonal), &Caller{Yes: true})
		t1, isErr1 := r.handlers["deploy_apply"](ctx, map[string]any{
			"plan_id":   plan.PlanID,
			"confirmed": true,
			"wait":      false,
		})
		m1 := decode(t, t1)
		if !config.VMAccessSupported() {
			requireVMAccessRefusal(t, cloud.disappearingTargetFIPCloud, m1, isErr1)
			return
		}
		if isErr1 || m1["status"] != "creating" {
			t.Fatalf("wait=false apply = %v (isErr=%v), want creating", m1, isErr1)
		}
		entries, err := os.ReadDir(filepath.Join(config.Dir(), "vm-access"))
		if err != nil || len(entries) != 1 {
			t.Fatalf("expected 1 backup vm-access file during intermediate creating state, got %v (err=%v)", entries, err)
		}
		nextStr, _ := m1["next"].(string)
		if strings.Contains(nextStr, "keeps it nowhere") || strings.Contains(nextStr, "нигде его не хранит") {
			t.Fatalf("intermediate creating answer must not claim 'keeps it nowhere' while backup file exists: %q", nextStr)
		}
		if !strings.Contains(nextStr, "vm-access/"+entries[0].Name()) {
			t.Fatalf("intermediate creating answer should mention backup file %q, got: %q", "vm-access/"+entries[0].Name(), nextStr)
		}
	})
}

type creatingStatusCloud struct {
	*disappearingTargetFIPCloud
}

func (c *creatingStatusCloud) CreateVM(ctx context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
	v, err := c.disappearingTargetFIPCloud.CreateVM(ctx, req)
	if err == nil && v != nil {
		cp := *v
		cp.Status = "creating"
		return &cp, nil
	}
	return v, err
}

func (c *creatingStatusCloud) GetVM(ctx context.Context, id string) (*provision.VM, error) {
	v, err := c.disappearingTargetFIPCloud.GetVM(ctx, id)
	if err == nil && v != nil {
		cp := *v
		cp.Status = "creating"
		return &cp, nil
	}
	return v, err
}

// Two separate provision calls in the same session (without explicit vm_id or
// preview_token): when the adopting creating VM disappears between call 1
// (preview) and call 2 (confirmed), the stable preview key must detect the
// adopt->create signature change and require fresh consent with 0 POST /vms
// (both with public IP and with no_public_ip=true).
func TestProvision_TwoCallsSameSession_AdoptVMDisappearsBetweenCalls_ZeroCreates(t *testing.T) {
	for _, noPublicIP := range []bool{false, true} {
		name := "public"
		if noPublicIP {
			name = "no_public_ip"
		}
		t.Run(name, func(t *testing.T) {
			vmID := faultID(0xeb)
			vmName := "session-vanish-" + name
			base := &faultCloud{
				noDial: true,
				vms:    []faultVM{{ID: vmID, Name: vmName, Status: "creating", CreatedAt: time.Now().Add(-time.Minute)}},
			}
			cloud := &disappearingProvisionAdoptCloud{
				faultCloud: base,
				targetID:   vmID,
			}
			r, dir := faultToolsRegistryOver(t, cloud)
			sf := &state.File{Version: state.CurrentVersion}
			sf.UpsertDeployment(state.DeploymentRecord{
				ID:        vmID,
				VMID:      vmID,
				VMName:    vmName,
				Source:    state.SourceProvision,
				ProjectID: faultProject,
				Region:    faultZone,
				Status:    "creating",
				CreatedAt: time.Now().Add(-time.Minute),
				UpdatedAt: time.Now(),
			})
			if err := state.Write(state.DefaultPath(dir), sf); err != nil {
				t.Fatal(err)
			}

			// Call 1: unconfirmed preview observes the creating VM (adopt action).
			ownerKey := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl test@example"
			t1, isErr1 := r.handlers["provision"](WithConsentSession(t.Context(), "test"), map[string]any{
				"name":           vmName,
				"no_public_ip":   noPublicIP,
				"image_metadata": map[string]any{"ssh_key": ownerKey},
			})
			m1 := decode(t, t1)
			if !isErr1 || m1["status"] != "confirmation_required" || m1["vm_id"] != vmID {
				t.Fatalf("call 1 = %v (isErr=%v), want confirmation_required adopting %q", m1, isErr1, vmID)
			}

			// Call 2: VM has disappeared in cloud (removed from both GetVM and ListVMsInProject);
			// caller sends confirmed=true in the same session without vm_id or
			// preview_token -> must refuse with fresh confirmation_required and 0 POST /vms.
			base.mu.Lock()
			base.vms = nil
			base.mu.Unlock()
			t2, isErr2 := r.handlers["provision"](WithConsentSession(t.Context(), "test"), map[string]any{
				"name":           vmName,
				"no_public_ip":   noPublicIP,
				"image_metadata": map[string]any{"ssh_key": ownerKey},
				"confirmed":      true,
			})
			m2 := decode(t, t2)
			if !isErr2 || m2["status"] != "confirmation_required" {
				t.Fatalf("call 2 = %v (isErr=%v), want confirmation_required on adopt->create transition", m2, isErr2)
			}
			if m2["vm_id"] != nil {
				t.Fatalf("call 2 updated preview should no longer carry vanished vm_id, got %v", m2["vm_id"])
			}
			if cloud.vmPosts.Load() != 0 {
				t.Fatalf("vmPosts = %d, want 0", cloud.vmPosts.Load())
			}
			if cloud.fipPosts.Load() != 0 {
				t.Fatalf("fipPosts = %d, want 0", cloud.fipPosts.Load())
			}
		})
	}
}

type ambiguousDeployApplyFIPCloud struct {
	*faultCloud
	vmID              string
	ifaceID           string
	fip1ID            string
	fip2ID            string
	ambiguousFromCall int32
	listCalls         atomic.Int32
	fipPosts          atomic.Int32
	fipAttaches       atomic.Int32
	sgAdds            atomic.Int32
}

func (c *ambiguousDeployApplyFIPCloud) GetVMDetail(_ context.Context, id string) (*provision.VMDetail, error) {
	return &provision.VMDetail{
		ID:    id,
		State: "active",
		Interfaces: []provision.VMInterface{{
			ID:      c.ifaceID,
			Primary: true,
			Type:    "regular",
			State:   "created",
		}},
	}, nil
}

func (c *ambiguousDeployApplyFIPCloud) ListFloatingIPs(_ context.Context, _ string) ([]*provision.FloatingIP, error) {
	n := c.listCalls.Add(1)
	if n < c.ambiguousFromCall {
		return nil, nil
	}
	return []*provision.FloatingIP{
		{
			ID:        c.fip1ID,
			Name:      "amb-vm-fip",
			IPAddress: "203.0.113.61",
			State:     "in_use",
			Interface: json.RawMessage(`{"id":"` + c.ifaceID + `"}`),
		},
		{
			ID:        c.fip2ID,
			Name:      "amb-extra-fip",
			IPAddress: "203.0.113.62",
			State:     "in_use",
			Interface: json.RawMessage(`{"id":"` + c.ifaceID + `"}`),
		},
	}, nil
}

func (c *ambiguousDeployApplyFIPCloud) CreateFloatingIP(ctx context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	c.fipPosts.Add(1)
	return c.faultCloud.CreateFloatingIP(ctx, req)
}

func (c *ambiguousDeployApplyFIPCloud) AttachFloatingIP(ctx context.Context, fipID, projectID, ifaceID, name string) (*provision.FloatingIP, error) {
	c.fipAttaches.Add(1)
	return c.faultCloud.AttachFloatingIP(ctx, fipID, projectID, ifaceID, name)
}

func (c *ambiguousDeployApplyFIPCloud) AddSecurityGroupRule(ctx context.Context, projectID, sgID string, rule provision.SGRule) (*provision.SGRule, error) {
	c.sgAdds.Add(1)
	return c.faultCloud.AddSecurityGroupRule(ctx, projectID, sgID, rule)
}

// Two distinct FIP UUIDs bound to the same VM interface, with an unresolved
// floating IP receipt and requested security group ports, must stop immediately
// with an ambiguity error and perform 0 POST FIP, 0 Attach, and 0 SG writes.
func TestDeployApply_AmbiguousFIPBinding_WithPendingReceiptAndPorts_ZeroWrites(t *testing.T) {
	for _, tc := range []struct {
		name              string
		ambiguousFromCall int32
	}{
		{name: "detected_in_pre_apply", ambiguousFromCall: 1},
		{name: "detected_in_ensure_fip", ambiguousFromCall: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vmID := faultID(0xec)
			fip1 := faultID(0xed)
			fip2 := faultID(0xee)
			plan := testDeployPlan("plan-778899001122", "amb-vm", false, []int{80, 443})
			cloud := &ambiguousDeployApplyFIPCloud{
				faultCloud: &faultCloud{
					noDial: true,
					vms:    []faultVM{{ID: vmID, Name: plan.VM.Name, Status: "active", CreatedAt: time.Now().Add(-time.Minute)}},
				},
				vmID:              vmID,
				ifaceID:           "if-amb-shared",
				fip1ID:            fip1,
				fip2ID:            fip2,
				ambiguousFromCall: tc.ambiguousFromCall,
			}
			r, dir := faultToolsRegistryOver(t, cloud)
			if err := deployplan.Save(dir, plan); err != nil {
				t.Fatal(err)
			}
			sf := &state.File{Version: state.CurrentVersion}
			sf.UpsertDeployment(state.DeploymentRecord{
				ID:        vmID,
				VMID:      vmID,
				VMName:    plan.VM.Name,
				PlanID:    plan.PlanID,
				Source:    state.SourceDeployApply,
				ProjectID: faultProject,
				Region:    faultZone,
				Status:    "creating",
				CreatedAt: time.Now().Add(-time.Minute),
			})
			sf.LostFloatingIPs = []state.LostFloatingIP{{
				Name:        "amb-vm-fip",
				Attempt:     "evo-fip-attempt-amb",
				ProjectID:   faultProject,
				VMName:      plan.VM.Name,
				VMID:        vmID,
				RequestedAt: time.Now().Add(-time.Minute),
				Answered:    true,
			}}
			if err := state.Write(state.DefaultPath(dir), sf); err != nil {
				t.Fatal(err)
			}

			text, isErr := r.handlers["deploy_apply"](context.Background(), map[string]any{
				"plan_id":   plan.PlanID,
				"confirmed": true,
			})
			m := decode(t, text)
			if !isErr || m["reason"] != clierrors.CodeAPIError {
				t.Fatalf("deploy_apply = %v (isErr=%v), want API_ERROR on ambiguous FIP binding", m, isErr)
			}
			if cloud.fipPosts.Load() != 0 || cloud.fipAttaches.Load() != 0 || cloud.sgAdds.Load() != 0 {
				t.Fatalf("unexpected writes on ambiguous FIP binding: fipPosts=%d fipAttaches=%d sgAdds=%d",
					cloud.fipPosts.Load(), cloud.fipAttaches.Load(), cloud.sgAdds.Load())
			}
		})
	}
}

type attachedToFreeFIPCloud struct {
	*faultCloud
	vmID        string
	ifaceID     string
	fipID       string
	fipName     string
	fipIP       string
	detached    atomic.Bool
	detachAfter int32
	getFIPCalls atomic.Int32
	fipAttaches atomic.Int32
}

func (c *attachedToFreeFIPCloud) isDetached() bool {
	if c.detached.Load() {
		return true
	}
	return c.detachAfter > 0 && c.getFIPCalls.Load() >= c.detachAfter
}

func (c *attachedToFreeFIPCloud) GetVMDetail(_ context.Context, id string) (*provision.VMDetail, error) {
	iface := provision.VMInterface{
		ID:      c.ifaceID,
		Primary: true,
		Type:    "regular",
		State:   "created",
	}
	if !c.isDetached() {
		iface.FloatingIP = &provision.IfaceFloatingIP{
			ID:        c.fipID,
			Name:      c.fipName,
			IPAddress: c.fipIP,
			State:     "in_use",
		}
	}
	return &provision.VMDetail{
		ID:         id,
		State:      "active",
		Interfaces: []provision.VMInterface{iface},
	}, nil
}

func (c *attachedToFreeFIPCloud) GetFloatingIP(_ context.Context, id string) (*provision.FloatingIP, error) {
	if id != c.fipID {
		return nil, clierrors.New(clierrors.CodeNotFound, "not found", "")
	}
	c.getFIPCalls.Add(1)
	if c.isDetached() {
		return &provision.FloatingIP{
			ID:        c.fipID,
			Name:      c.fipName,
			IPAddress: c.fipIP,
			State:     "available",
		}, nil
	}
	return &provision.FloatingIP{
		ID:        c.fipID,
		Name:      c.fipName,
		IPAddress: c.fipIP,
		State:     "in_use",
		VM:        json.RawMessage(`{"id":"` + c.vmID + `"}`),
	}, nil
}

func (c *attachedToFreeFIPCloud) ListFloatingIPs(_ context.Context, _ string) ([]*provision.FloatingIP, error) {
	f, _ := c.GetFloatingIP(context.Background(), c.fipID)
	if f == nil {
		return nil, nil
	}
	return []*provision.FloatingIP{f}, nil
}

func (c *attachedToFreeFIPCloud) AttachFloatingIP(_ context.Context, fipID, _, _, _ string) (*provision.FloatingIP, error) {
	c.fipAttaches.Add(1)
	c.detached.Store(false)
	c.detachAfter = 0
	return &provision.FloatingIP{
		ID:        fipID,
		Name:      c.fipName,
		IPAddress: c.fipIP,
		State:     "in_use",
		VM:        json.RawMessage(`{"id":"` + c.vmID + `"}`),
	}, nil
}

// Same FIP UUID transitioning from attached to free between preview and apply
// (either before pre-apply check or right before AttachFloatingIP inside
// ensureFloatingIP) must require fresh confirmation and send 0 AttachFloatingIP
// calls until the updated reuse preview is explicitly confirmed.
func TestDeployApply_AttachedToFreeFIP_RequiresFreshConsentZeroAttach(t *testing.T) {
	for _, tc := range []struct {
		name               string
		detachBeforeApply  bool
		detachAfterGetFIPs int32
	}{
		{name: "detached_between_preview_and_apply", detachBeforeApply: true},
		{name: "detached_right_before_attach", detachAfterGetFIPs: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vmID := faultID(0xf1)
			fipID := faultID(0xf2)
			plan := testDeployPlan("plan-889900112233", "attach-drift", false, nil)
			cloud := &attachedToFreeFIPCloud{
				faultCloud: &faultCloud{
					noDial: true,
					vms:    []faultVM{{ID: vmID, Name: plan.VM.Name, Status: "active", CreatedAt: time.Now().Add(-time.Minute)}},
				},
				vmID:        vmID,
				ifaceID:     "if-attach-1",
				fipID:       fipID,
				fipName:     plan.VM.Name + "-fip",
				fipIP:       "203.0.113.77",
				detachAfter: tc.detachAfterGetFIPs,
			}
			r, dir := faultToolsRegistryOver(t, cloud)
			if err := deployplan.Save(dir, plan); err != nil {
				t.Fatal(err)
			}
			sf := &state.File{Version: state.CurrentVersion}
			sf.UpsertDeployment(state.DeploymentRecord{
				ID:              vmID,
				VMID:            vmID,
				VMName:          plan.VM.Name,
				FloatingIPID:    fipID,
				FloatingIPOwned: true,
				PlanID:          plan.PlanID,
				Source:          state.SourceDeployApply,
				ProjectID:       faultProject,
				Region:          faultZone,
				Status:          "creating",
				CreatedAt:       time.Now().Add(-time.Minute),
			})
			if err := state.Write(state.DefaultPath(dir), sf); err != nil {
				t.Fatal(err)
			}

			// Step 1: preview sees attached FIP.
			t1, isErr1 := r.handlers["deploy_apply"](context.Background(), map[string]any{"plan_id": plan.PlanID})
			m1 := decode(t, t1)
			if !isErr1 || m1["status"] != "confirmation_required" {
				t.Fatalf("step 1 = %v (isErr=%v), want confirmation_required", m1, isErr1)
			}
			prev1, _ := m1["preview"].(map[string]any)
			if prev1["floating_ip_action"] != "attached" {
				t.Fatalf("step 1 floating_ip_action = %v, want attached", prev1["floating_ip_action"])
			}
			tok1, _ := m1["preview_token"].(string)

			if tc.detachBeforeApply {
				cloud.detached.Store(true)
			}

			// Step 2: confirm with old attached token -> FIP is now free -> must stop
			// with confirmation_required (floating_ip_action=reuse) and 0 AttachFloatingIP.
			t2, isErr2 := r.handlers["deploy_apply"](context.Background(), map[string]any{
				"plan_id":       plan.PlanID,
				"preview_token": tok1,
				"confirmed":     true,
			})
			m2 := decode(t, t2)
			if !isErr2 || m2["status"] != "confirmation_required" {
				t.Fatalf("step 2 = %v (isErr=%v), want confirmation_required on attached->reuse transition", m2, isErr2)
			}
			if cloud.fipAttaches.Load() != 0 {
				t.Fatalf("AttachFloatingIP called %d times before fresh consent, want 0", cloud.fipAttaches.Load())
			}
			prev2, _ := m2["preview"].(map[string]any)
			if prev2["floating_ip_action"] != "reuse" {
				t.Fatalf("step 2 floating_ip_action = %v, want reuse", prev2["floating_ip_action"])
			}
			tok2, _ := m2["preview_token"].(string)
			if tok2 == "" || tok2 == tok1 {
				t.Fatalf("step 2 preview_token = %q (old=%q), want fresh token", tok2, tok1)
			}

			// Step 3: confirm with fresh reuse token -> AttachFloatingIP runs and succeeds.
			cloud.detached.Store(true)
			t3, isErr3 := r.handlers["deploy_apply"](context.Background(), map[string]any{
				"plan_id":       plan.PlanID,
				"preview_token": tok2,
				"confirmed":     true,
			})
			if isErr3 {
				t.Fatalf("step 3 with fresh reuse token failed: %s", t3)
			}
			if cloud.fipAttaches.Load() != 1 {
				t.Fatalf("AttachFloatingIP calls after fresh consent = %d, want 1", cloud.fipAttaches.Load())
			}
		})
	}
}

// Private deploy_apply plans (Network.FloatingIP == false) must persist and
// restore their VM-action reconfirmation preview_token across separate CLI
// processes/registries and never mention floating IP in their CLI hint (RU/EN).
func TestDeployApply_PrivatePlan_ReconfirmTokenAcrossCLIProcesses_RUAndEN(t *testing.T) {
	for _, lang := range []string{i18n.RU, i18n.EN} {
		t.Run(lang, func(t *testing.T) {
			prevLang := i18n.Lang()
			t.Cleanup(func() { i18n.SetLang(prevLang) })
			i18n.SetLang(lang)

			vmID := faultID(0xf5)
			plan := withOwnerSSHKey(testDeployPlan("plan-9900aabbccdd", "priv-cli-reconfirm", false, nil))
			plan.Network.FloatingIP = false
			plan.CreatedAt = time.Now().Add(-2 * time.Minute)

			cloud := &appearingVMOnSecondListCloud{
				faultCloud:   &faultCloud{noDial: true},
				appearAfterN: 2,
				appearingVM: &provision.VM{
					ID:        vmID,
					Name:      plan.VM.Name,
					Status:    "active",
					Region:    plan.VM.Zone.ID,
					CreatedAt: time.Now().Add(-time.Minute),
				},
			}
			r1, dir := faultToolsRegistryOver(t, cloud)
			if err := deployplan.Save(dir, plan); err != nil {
				t.Fatal(err)
			}

			// Process 1: CLI --yes sees empty list on pre-apply, then VM appears
			// during apply -> stops with confirmation_required, preview_token, and
			// a CLI hint without any mention of floating IP.
			ctx1 := WithCaller(context.Background(), &Caller{Yes: true})
			t1, isErr1 := r1.handlers["deploy_apply"](ctx1, map[string]any{
				"plan_id":   plan.PlanID,
				"confirmed": true,
			})
			m1 := decode(t, t1)
			if !isErr1 || m1["status"] != "confirmation_required" || m1["vm_id"] != vmID {
				t.Fatalf("process 1 = %v (isErr=%v), want confirmation_required for vm_id=%q", m1, isErr1, vmID)
			}
			tok, _ := m1["preview_token"].(string)
			if !validPreviewToken(tok) {
				t.Fatalf("process 1 missing valid preview_token: %v", m1)
			}
			hint, _ := m1["hint"].(string)
			if !strings.Contains(hint, "--confirm-preview "+tok+" --yes") {
				t.Fatalf("process 1 (%s) hint missing --confirm-preview %s --yes: %q", lang, tok, hint)
			}
			if strings.Contains(strings.ToLower(hint), "floating ip") {
				t.Fatalf("process 1 (%s) private plan hint must not mention floating IP: %q", lang, hint)
			}
			if cloud.vmPosts.Load() != 0 {
				t.Fatalf("process 1 vmPosts = %d, want 0", cloud.vmPosts.Load())
			}

			// Process 2: brand new Registry pointing to the same state dir and cloud
			// (simulating a separate CLI process).
			cloud.faultCloud.vms = append(cloud.faultCloud.vms, faultVM{
				ID:        vmID,
				Name:      plan.VM.Name,
				Status:    "active",
				CreatedAt: time.Now().Add(-time.Minute),
			})
			r2, _ := faultToolsRegistryOverDir(t, cloud, dir)

			ctx2 := WithCaller(context.Background(), &Caller{Yes: true})
			t2, isErr2 := r2.handlers["deploy_apply"](ctx2, map[string]any{
				"plan_id":       plan.PlanID,
				"vm_id":         vmID,
				"preview_token": tok,
				"confirmed":     true,
			})
			if isErr2 {
				t.Fatalf("process 2 (%s) with persisted preview_token failed: %s", lang, t2)
			}
			m2 := decode(t, t2)
			if m2["vm_id"] != vmID {
				t.Fatalf("process 2 (%s) vm_id = %v, want %q (full=%s)", lang, m2["vm_id"], vmID, t2)
			}
			if cloud.vmPosts.Load() != 0 {
				t.Fatalf("process 2 vmPosts = %d, want 0 (should adopt)", cloud.vmPosts.Load())
			}
		})
	}
}

// Raw MCP JSON for private provision (no_public_ip=true) adopting an existing
// creating VM must include preview.adopting_vm_id and a continuation message
// that does NOT promise assigning a public IP.
func TestProvision_PrivateAdoptPreview_HasAdoptingVMIDAndNoPublicIPPromise(t *testing.T) {
	for _, lang := range []string{i18n.EN, i18n.RU} {
		t.Run(lang, func(t *testing.T) {
			prevLang := i18n.Lang()
			t.Cleanup(func() { i18n.SetLang(prevLang) })
			i18n.SetLang(lang)

			vmID := faultID(0xf8)
			vmName := "priv-prov-adopt-" + lang
			cloud := &faultCloud{
				noDial: true,
				vms:    []faultVM{{ID: vmID, Name: vmName, Status: "creating", CreatedAt: time.Now().Add(-time.Minute)}},
			}
			r, dir := faultToolsRegistryOver(t, cloud)
			sf := &state.File{Version: state.CurrentVersion}
			sf.UpsertDeployment(state.DeploymentRecord{
				ID:        vmID,
				VMID:      vmID,
				VMName:    vmName,
				Source:    state.SourceProvision,
				ProjectID: faultProject,
				Region:    faultZone,
				Status:    "creating",
				CreatedAt: time.Now().Add(-time.Minute),
			})
			if err := state.Write(state.DefaultPath(dir), sf); err != nil {
				t.Fatal(err)
			}

			text, isErr := r.handlers["provision"](WithConsentSession(t.Context(), "test"), map[string]any{
				"name":           vmName,
				"no_public_ip":   true,
				"image_metadata": map[string]any{"ssh_key": provisionOwnerKey},
			})
			m := decode(t, text)
			if !isErr || m["status"] != "confirmation_required" {
				t.Fatalf("preview = %v (isErr=%v), want confirmation_required", m, isErr)
			}
			prev, _ := m["preview"].(map[string]any)
			if prev["adopting_vm_id"] != vmID {
				t.Fatalf("MCP preview.adopting_vm_id = %v, want %q (full=%s)", prev["adopting_vm_id"], vmID, text)
			}
			msg, _ := m["message"].(string)
			if lang == i18n.EN {
				if strings.Contains(msg, "gives it its public IP") {
					t.Errorf("EN private provision adopt message promised public IP: %q", msg)
				}
				if !strings.Contains(msg, "no public IP") {
					t.Errorf("EN private provision adopt message missing 'no public IP': %q", msg)
				}
			} else {
				if strings.Contains(msg, "даст ей внешний IP") {
					t.Errorf("RU private provision adopt message promised public IP: %q", msg)
				}
				if !strings.Contains(msg, "без внешнего IP") {
					t.Errorf("RU private provision adopt message missing 'без внешнего IP': %q", msg)
				}
			}
		})
	}
}
