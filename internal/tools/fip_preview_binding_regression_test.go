// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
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
		p.PublicKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest test@test"
		p.MetaStatic = map[string]string{"public_key": p.PublicKey}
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
	ifaceID   string
	fipCard   *provision.FloatingIP
	extraCard *provision.FloatingIP
	ifaceFIP  *provision.IfaceFloatingIP
	fipPosts  atomic.Int32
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
	return out, nil
}

func (c *primaryIfaceBoundFIPCloud) CreateFloatingIP(ctx context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	c.fipPosts.Add(1)
	return c.faultCloud.CreateFloatingIP(ctx, req)
}

// Resuming a creating provision VM with saved PlannedFloatingIP when an
// existing floating IP is already attached to the primary interface and the
// FIP card omits the VM reference (referencing only interface_id and/or
// VMDetail.Interfaces[].FloatingIP) must send 0 new POST /floating-ips, and
// ambiguous multiple bindings must stop before any write.
func TestProvisionResume_ExistingPrimaryIfaceFIPWithoutVMRef_NoNewFIPPost(t *testing.T) {
	const (
		vmName  = "resume-web"
		ifaceID = "00000000-0000-4000-8000-000000000221"
		fipID   = "00000000-0000-4000-8000-000000000331"
		fipID2  = "00000000-0000-4000-8000-000000000332"
		fipIP   = "203.0.113.55"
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
		text1, isErr1 := r.handlers["provision"](context.Background(), map[string]any{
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
		text2, isErr2 := r.handlers["provision"](context.Background(), map[string]any{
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
				ID:        fipID2,
				Name:      "iface-fip-2",
				IPAddress: "203.0.113.56",
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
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
		if err := state.Write(state.DefaultPath(dir), sf); err != nil {
			t.Fatal(err)
		}

		// Even with confirmed=true, ambiguous bindings must stop without POST /floating-ips.
		text, isErr := r.handlers["provision"](context.Background(), map[string]any{
			"name":      vmName,
			"vm_id":     vmID,
			"confirmed": true,
		})
		if cloud.fipPosts.Load() != 0 {
			t.Fatalf("ambiguous binding sent %d POST /floating-ips, want 0 (text=%s)", cloud.fipPosts.Load(), text)
		}
		if !isErr {
			m := decode(t, text)
			if m["vm_ip"] != "" {
				t.Fatalf("ambiguous binding unexpectedly attached IP: %s", text)
			}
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
	if runtime.GOOS == "windows" {
		t.Skip("chmod read-only state dir check requires Unix")
	}
	base := &faultCloud{noDial: true}
	var dir string
	var statePath string
	cloud := &fip409RefusalCloud{faultCloud: base}
	r, dir := faultToolsRegistryOver(t, cloud)
	statePath = state.DefaultPath(dir)
	stateDir := filepath.Dir(statePath)

	// Make state directory read-only right when CreateFloatingIP is about to
	// return HTTP 409, so OnFIPReserveStart succeeded but OnFIPReserveRefused fails.
	cloud.onBefore409 = func() {
		_ = os.Chmod(stateDir, 0o500)
	}
	t.Cleanup(func() { _ = os.Chmod(stateDir, 0o700) })

	plan := testDeployPlan("plan-409123456789", "sg-stop-vm", false, []int{80, 443})
	if err := deployplan.Save(dir, plan); err != nil {
		t.Fatal(err)
	}

	ansText, isErr := r.handlers["deploy_apply"](context.Background(), map[string]any{
		"plan_id":   plan.PlanID,
		"confirmed": true,
	})
	_ = os.Chmod(stateDir, 0o700)

	if !isErr {
		t.Fatalf("expected error on OnRefused state persist failure, got ok: %s", ansText)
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

// In personal CLI mode with a password-based image, a successful POST /vms
// followed by a late FIP collision must never leak the raw password into
// preview output or the saved plan, and reconfirmation must preserve owner
// access via a 0600 vm-access file containing the exact generated password.
func TestDeployApply_PersonalCLI_LateFIPCollisionPreservesPassword(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("vm-access 0600 storage requires Unix permissions")
	}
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
	// Step 1: apply creates VM, then hits late FIP collision -> confirmation_required.
	text1, isErr1 := r.handlers["deploy_apply"](ctx, map[string]any{
		"plan_id":   plan.PlanID,
		"confirmed": true,
	})
	m1 := decode(t, text1)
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
	if info.Mode().Perm() != 0o600 {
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
	_, isErr1 := r.handlers["provision"](context.Background(), map[string]any{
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

	// Step 4: answer the cut-call prompt and complete the same named provision with tok2.
	r2.CutCallAnswered(context.Background(), "provision", map[string]any{"name": "intent-web"}, map[string]any{"tool": "provision"})
	okText, okErr := r2.handlers["provision"](context.Background(), map[string]any{
		"name":          "intent-web",
		"confirmed":     true,
		"preview_token": tok2,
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
	if runtime.GOOS == "windows" {
		t.Skip("chmod read-only state dir check requires Unix")
	}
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
				stateDir := filepath.Dir(state.DefaultPath(dir))
				if stage == "before_fip" {
					// Make state dir read-only after VM is accepted/recorded (onAccepted)
					// and right before Reserve's BeforeCreate hook runs.
					cloud.onAfterVMDetail = func() {
						_ = os.Chmod(stateDir, 0o500)
					}
				} else {
					// Make state dir read-only right after FIP POST returns (PersistAfterCreate).
					cloud.onAfterFIPCreate = func() {
						_ = os.Chmod(stateDir, 0o500)
					}
				}
				t.Cleanup(func() { _ = os.Chmod(stateDir, 0o700) })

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
				_ = os.Chmod(stateDir, 0o700)
				if !isErr {
					t.Fatalf("expected persistErr, got ok: %s", ansText)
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

	_ = errors.New
}
