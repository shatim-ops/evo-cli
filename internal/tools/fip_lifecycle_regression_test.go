// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/confirm"
	"github.com/shatim-ops/evo-cli/internal/deploy"
	"github.com/shatim-ops/evo-cli/internal/deployplan"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/floatingip"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// Resuming a creating VM that already has a user-owned floating IP
// attached must use the IP without promoting its ID into FloatingIPID, so
// default destroy does 0 DeleteFloatingIP calls; explicit release_ip=true and
// confirmed evo-owned FIPs preview release and issue exactly 1 DeleteFloatingIP.
func TestResumeVM_ExternalUserFIPNotDeletedByDefaultDestroy(t *testing.T) {
	countDeletes := func(cloud *faultCloud) int {
		n := 0
		for _, call := range cloud.callLog() {
			if call == "DeleteFloatingIP" {
				n++
			}
		}
		return n
	}

	setupCreatingVM := func(t *testing.T, fipName string) (*faultCloud, *Registry, string, string, string) {
		t.Helper()
		cloud := &faultCloud{}
		r, dir := faultToolsRegistry(t, cloud)
		vmID := faultID(0x51)
		fipID := faultID(0x61)
		cloud.mu.Lock()
		cloud.vms = append(cloud.vms, faultVM{
			ID:        vmID,
			Name:      "web",
			Status:    "active",
			CreatedAt: time.Now(),
			FIPID:     fipID,
		})
		cloud.fips = append(cloud.fips, faultFIP{
			ID:    fipID,
			Name:  fipName,
			IP:    "203.0.113.99",
			State: "in_use",
			VMID:  vmID,
		})
		cloud.mu.Unlock()
		sf := &state.File{
			Version: state.CurrentVersion,
			Deployments: []state.DeploymentRecord{{
				ID:        vmID,
				VMID:      vmID,
				VMName:    "web",
				Source:    state.SourceProvision,
				ProjectID: faultProject,
				Region:    faultZone,
				Status:    "creating",
				CreatedAt: time.Now(),
			}},
		}
		if err := state.Write(state.DefaultPath(dir), sf); err != nil {
			t.Fatal(err)
		}
		return cloud, r, dir, vmID, fipID
	}

	t.Run("user_fip_default_destroy_zero_deletes", func(t *testing.T) {
		cloud, r, dir, vmID, _ := setupCreatingVM(t, "my-static-corp-ip")
		resText, isErr := withTestApproval(r.handlers["provision"])(context.Background(), map[string]any{
			"name":      "web",
			"confirmed": true,
		})
		if isErr {
			t.Fatalf("resume provision failed: %s", resText)
		}
		sf, err := state.Read(state.DefaultPath(dir))
		if err != nil {
			t.Fatal(err)
		}
		rec := sf.FindDeployment(vmID)
		if rec == nil || rec.VMIP != "203.0.113.99" || rec.FloatingIPID != "" || !rec.FloatingIPExternal {
			t.Fatalf("saved record = %+v, want VMIP=203.0.113.99 FloatingIPID=\"\" FloatingIPExternal=true", rec)
		}

		// Preview of default targeted destroy must say "will be kept".
		prevText, _ := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID})
		if !strings.Contains(prevText, "will be kept") {
			t.Fatalf("default destroy preview should keep user FIP: %s", prevText)
		}
		// Default targeted destroy must perform 0 DeleteFloatingIP calls.
		delText, delErr := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
		if delErr {
			t.Fatalf("default destroy failed: %s", delText)
		}
		if got := countDeletes(cloud); got != 0 {
			t.Fatalf("DeleteFloatingIP calls = %d, want 0 for user-owned FIP (calls=%v)", got, cloud.callLog())
		}
	})

	t.Run("user_fip_folder_destroy_zero_deletes", func(t *testing.T) {
		cloud, r, dir, vmID, _ := setupCreatingVM(t, "fip-web-r1")
		if resText, isErr := withTestApproval(r.handlers["provision"])(context.Background(), map[string]any{"name": "web", "confirmed": true}); isErr {
			t.Fatalf("resume provision failed: %s", resText)
		}
		// Ensure fip-web-r1 is NOT treated as an evo boot FIP!
		sf, err := state.Read(state.DefaultPath(dir))
		if err != nil {
			t.Fatal(err)
		}
		rec := sf.FindDeployment(vmID)
		if rec == nil || rec.FloatingIPID != "" || !rec.FloatingIPExternal {
			t.Fatalf("fip-web-r1 wrongly treated as evo FIP: %+v", rec)
		}
		// Folder destroy (no vm_id, CLI --yes path) must also do 0 DeleteFloatingIP calls.
		prevText, _ := r.handlers["destroy"](context.Background(), map[string]any{})
		if !strings.Contains(prevText, `"action": "keep"`) && !strings.Contains(prevText, `"action":"keep"`) {
			t.Fatalf("folder destroy preview did not mark external FIP keep: %s", prevText)
		}
		var cliBuf bytes.Buffer
		cliCtx := WithCaller(context.Background(), &Caller{
			Yes:     true,
			Printer: output.NewWithWriter(&cliBuf, output.ModeText, false),
			Gate:    func(context.Context, string, *confirm.Preview) (bool, error) { return true, nil },
		})
		delText, delErr := r.handlers["destroy"](cliCtx, map[string]any{})
		if delErr {
			t.Fatalf("folder destroy failed: %s", delText)
		}
		if got := countDeletes(cloud); got != 0 {
			t.Fatalf("folder destroy DeleteFloatingIP calls = %d, want 0 (calls=%v)", got, cloud.callLog())
		}
	})

	t.Run("user_fip_explicit_release_ip_true_deletes_once", func(t *testing.T) {
		cloud, r, _, vmID, _ := setupCreatingVM(t, "my-static-corp-ip")
		if resText, isErr := withTestApproval(r.handlers["provision"])(context.Background(), map[string]any{"name": "web", "confirmed": true}); isErr {
			t.Fatalf("resume provision failed: %s", resText)
		}
		prevText, _ := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID, "release_ip": true})
		if !strings.Contains(prevText, "will be released") {
			t.Fatalf("explicit release_ip=true preview should say will be released: %s", prevText)
		}
		delText, delErr := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID, "release_ip": true, "confirmed": true})
		if delErr {
			t.Fatalf("explicit release_ip=true destroy failed: %s", delText)
		}
		if got := countDeletes(cloud); got != 1 {
			t.Fatalf("DeleteFloatingIP calls = %d, want 1 on explicit release_ip=true (calls=%v)", got, cloud.callLog())
		}
	})

	t.Run("evo_fip_default_destroy_deletes_once", func(t *testing.T) {
		cloud, r, dir, vmID, fipID := setupCreatingVM(t, provision.DefaultBootFIPName("web"))
		if resText, isErr := withTestApproval(r.handlers["provision"])(context.Background(), map[string]any{"name": "web", "confirmed": true}); isErr {
			t.Fatalf("resume provision failed: %s", resText)
		}
		sf, err := state.Read(state.DefaultPath(dir))
		if err != nil {
			t.Fatal(err)
		}
		rec := sf.FindDeployment(vmID)
		if rec == nil || rec.FloatingIPID != fipID || rec.FloatingIPExternal {
			t.Fatalf("evo FIP record = %+v, want FloatingIPID=%q FloatingIPExternal=false", rec, fipID)
		}
		prevText, _ := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID})
		if !strings.Contains(prevText, "will be released") {
			t.Fatalf("evo FIP default destroy preview should say will be released: %s", prevText)
		}
		delText, delErr := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
		if delErr {
			t.Fatalf("evo FIP destroy failed: %s", delText)
		}
		if got := countDeletes(cloud); got != 1 {
			t.Fatalf("DeleteFloatingIP calls = %d, want 1 for confirmed evo FIP (calls=%v)", got, cloud.callLog())
		}
	})
}

type vmListWithFIPCloud struct {
	*faultCloud
}

func (c *vmListWithFIPCloud) ListVMsInProject(ctx context.Context, projectID string) ([]*provision.VM, error) {
	vms, err := c.faultCloud.ListVMsInProject(ctx, projectID)
	if err != nil {
		return nil, err
	}
	c.faultCloud.mu.Lock()
	defer c.faultCloud.mu.Unlock()
	for _, vm := range vms {
		for _, stored := range c.faultCloud.vms {
			if stored.ID == vm.ID && stored.FIPID != "" {
				ip := c.faultCloud.ipOfLocked(stored.FIPID)
				vm.FloatingIP = ip
				vm.PublicIP = ip
			}
		}
	}
	return vms, nil
}

// destroy must never delete an address or forget a receipt when a known
// receipt ID conflicts with the cloud FIP ID, or when an empty-ID receipt's
// attempt marker matches multiple addresses (ambiguous marker).
func TestDestroy_ReceiptProvenanceStrictIDAndAmbiguousMarker(t *testing.T) {
	runCase := func(t *testing.T, receipt state.LostFloatingIP, fips []faultFIP) {
		t.Helper()
		base := &faultCloud{}
		cloud := &vmListWithFIPCloud{faultCloud: base}
		r, dir := faultToolsRegistryOver(t, cloud)
		vmID := faultID(0x71)
		base.mu.Lock()
		base.vms = append(base.vms, faultVM{
			ID:        vmID,
			Name:      "web",
			Status:    "active",
			CreatedAt: time.Now(),
			FIPID:     fips[0].ID,
		})
		base.fips = append(base.fips, fips...)
		base.mu.Unlock()

		sf := &state.File{Version: state.CurrentVersion}
		floatingip.Note(sf, receipt)
		if err := state.Write(state.DefaultPath(dir), sf); err != nil {
			t.Fatal(err)
		}

		// Preview must keep the VM's floating IP (not confirmed by receipt).
		prevText, _ := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID})
		if !strings.Contains(prevText, "will be kept") {
			t.Fatalf("preview did not keep unconfirmed FIP: %s", prevText)
		}
		// Confirmed destroy must delete 0 floating IPs and keep the receipt on disk.
		_, _ = r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
		for _, call := range base.callLog() {
			if call == "DeleteFloatingIP" {
				t.Fatalf("unexpected DeleteFloatingIP call: %v", base.callLog())
			}
		}
		after, err := state.Read(state.DefaultPath(dir))
		if err != nil {
			t.Fatal(err)
		}
		if len(after.LostFloatingIPs) != 1 {
			t.Fatalf("receipts after destroy = %+v, want 1 kept receipt", after.LostFloatingIPs)
		}
	}

	t.Run("conflicting_known_id_keeps_address_and_receipt", func(t *testing.T) {
		vmID := faultID(0x71)
		runCase(t,
			state.LostFloatingIP{
				ID:          "fip-known-other",
				Name:        "web-fip-r1",
				Attempt:     "evo-fip-conflict",
				ProjectID:   faultProject,
				VMName:      "web",
				VMID:        vmID,
				RequestedAt: time.Unix(1792000000, 0),
			},
			[]faultFIP{{
				ID:          "fip-on-vm",
				Name:        "web-fip-r1",
				Description: "evo-fip-conflict",
				IP:          "203.0.113.50",
				State:       "in_use",
				VMID:        vmID,
			}},
		)
	})

	t.Run("empty_id_ambiguous_marker_keeps_address_and_receipt", func(t *testing.T) {
		vmID := faultID(0x71)
		runCase(t,
			state.LostFloatingIP{
				Name:        "web-fip-r1",
				Attempt:     "evo-fip-ambig",
				ProjectID:   faultProject,
				VMName:      "web",
				VMID:        vmID,
				RequestedAt: time.Unix(1792000000, 0),
			},
			[]faultFIP{
				{
					ID:          "fip-ambig-a",
					Name:        "web-fip-r1",
					Description: "evo-fip-ambig",
					IP:          "203.0.113.51",
					State:       "in_use",
					VMID:        vmID,
				},
				{
					ID:          "fip-ambig-b",
					Name:        "web-fip-r1",
					Description: "evo-fip-ambig",
					IP:          "203.0.113.52",
					State:       "available",
				},
			},
		)
	})
}

// On a completely fresh state (no prior receipt, no local VM, no
// AttachFIPID) with an already occupied base FIP name in the cloud, preview
// stays offline (floating_ip_name_checked=false) and a stale confirmation
// checks cloud occupancy BEFORE CreateVM -> 0 CreateVM, 0 CreateFloatingIP,
// returns updated preview with the next free name.
func TestDeployApply_FreshStateOccupiedBaseName_ChecksBeforeCreateVM(t *testing.T) {
	c := findFaultCase(t, "deploy_apply")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w, r, _ := c.world(t, cancel)
	cloud := w.(computeWorld)

	base := provision.FitName("web", "-fip")
	wantNext := provision.NextFIPName(base, 1)

	cloud.mu.Lock()
	cloud.fips = append(cloud.fips, faultFIP{
		ID:    "fip-occupied-base",
		Name:  base,
		IP:    "203.0.113.40",
		State: "in_use",
		VMID:  "vm-someone-else",
	})
	cloud.mu.Unlock()

	previewArgs := maps.Clone(c.args)
	delete(previewArgs, "confirmed")
	prevText, _ := r.handlers["deploy_apply"](ctx, previewArgs)
	status, _, prevFIP := previewFloatingIPName(t, prevText)
	if status != "confirmation_required" || prevFIP != base {
		t.Fatalf("fresh preview = (%q, %q), want (confirmation_required, %q): %s", status, prevFIP, base, prevText)
	}
	if checked, ok := previewFloatingIPNameChecked(t, prevText); !ok || checked {
		t.Fatalf("fresh offline preview floating_ip_name_checked = (val=%v, present=%v), want (false, true): %s", checked, ok, prevText)
	}
	if calls := cloud.callLog(); len(calls) != 0 {
		t.Fatalf("fresh preview called cloud: %v", calls)
	}

	// Stale confirmation must check occupancy BEFORE CreateVM -> 0 CreateVM, 0 CreateFloatingIP!
	driftText, driftErr := r.handlers["deploy_apply"](ctx, c.args)
	if !driftErr {
		t.Fatalf("stale confirmation proceeded on occupied base FIP name: %s", driftText)
	}
	status2, _, nextFIP := previewFloatingIPName(t, driftText)
	if status2 != "confirmation_required" || nextFIP != wantNext {
		t.Fatalf("updated preview = (%q, %q), want (confirmation_required, %q): %s", status2, nextFIP, wantNext, driftText)
	}
	for _, call := range cloud.callLog() {
		if call == "CreateVM" || call == "CreateFloatingIP" {
			t.Fatalf("stale confirmation sent paid write %q: %v", call, cloud.callLog())
		}
	}

	// Approving the updated preview succeeds with wantNext.
	doneText, doneErr := r.handlers["deploy_apply"](ctx, c.args)
	if doneErr {
		t.Fatalf("confirmed deploy_apply after updated preview failed: %s", doneText)
	}
	var done map[string]any
	_ = json.Unmarshal([]byte(doneText), &done)
	if done["status"] != "running" || done["public_ip"] == "" || done["public_ip"] == nil {
		t.Fatalf("done = %s, want running with non-empty public_ip", doneText)
	}
	cloud.mu.Lock()
	fips := append([]faultFIP(nil), cloud.fips...)
	cloud.mu.Unlock()
	if len(fips) != 2 || fips[1].Name != wantNext {
		t.Fatalf("cloud FIPs = %+v, want second FIP %q", fips, wantNext)
	}
}

// pendingIPCloud simulates: CreateFloatingIP returns a non-empty ID with empty
// IPAddress; on subsequent calls, IP stays empty until ready is set to true,
// when IP becomes non-empty and bound to the VM.
type pendingIPCloud struct {
	*faultCloud
	mu            sync.Mutex
	ready         bool
	fipCreateCnt  int
	vmCreateCnt   int
	pendingFIPID  string
	pendingFIPVM  string
	assignedIPStr string
}

func (c *pendingIPCloud) CreateVM(ctx context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
	c.mu.Lock()
	c.vmCreateCnt++
	c.mu.Unlock()
	return c.faultCloud.CreateVM(ctx, req)
}

func (c *pendingIPCloud) CreateFloatingIP(_ context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.fipCreateCnt++
	c.pendingFIPID = "fip-pending-id-1"
	if len(c.faultCloud.vms) > 0 {
		c.pendingFIPVM = c.faultCloud.vms[0].ID
	}
	return &provision.FloatingIP{
		ID:          c.pendingFIPID,
		Name:        req.Name,
		Description: req.Description,
		IPAddress:   "",
		State:       "creating",
	}, nil
}

func (c *pendingIPCloud) GetFloatingIP(_ context.Context, id string) (*provision.FloatingIP, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if id != c.pendingFIPID || id == "" {
		return nil, clierrors.New(clierrors.CodeNotFound, "not found", "")
	}
	if !c.ready {
		return &provision.FloatingIP{ID: id, Name: "web-fip", IPAddress: "", State: "creating"}, nil
	}
	return &provision.FloatingIP{
		ID:        id,
		Name:      "web-fip",
		IPAddress: c.assignedIPStr,
		State:     "in_use",
		VM:        json.RawMessage(`{"id":"` + c.pendingFIPVM + `"}`),
	}, nil
}

func (c *pendingIPCloud) GetVMDetail(ctx context.Context, id string) (*provision.VMDetail, error) {
	d, err := c.faultCloud.GetVMDetail(ctx, id)
	if err != nil || d == nil {
		return d, err
	}
	c.mu.Lock()
	ready := c.ready
	fipID := c.pendingFIPID
	ip := c.assignedIPStr
	c.mu.Unlock()
	if ready && fipID != "" && len(d.Interfaces) > 0 {
		d.Interfaces[0].FloatingIP = &provision.IfaceFloatingIP{ID: fipID, IPAddress: ip, State: "in_use"}
	}
	return d, nil
}

// Sequence "ID returned -> IP still empty -> IP assigned & attached"
// keeps the plan, VM ID, and FIP ID until IP and binding are confirmed, and
// retries continue the same VM and FIP with exactly 1 CreateFloatingIP POST.
func TestDeployApply_PendingFIPIDEmptyIP_KeepsPlanAndContinuesWithSinglePOST(t *testing.T) {
	prevWait := deployplan.SSHPortWait
	deployplan.SSHPortWait = time.Millisecond
	t.Cleanup(func() { deployplan.SSHPortWait = prevWait })

	cloud := &pendingIPCloud{faultCloud: &faultCloud{}, assignedIPStr: "203.0.113.88"}
	r, dir := faultToolsRegistryOver(t, cloud)
	plan := withOwnerSSHKey(faultPlan())
	if err := deployplan.Save(dir, plan); err != nil {
		t.Fatal(err)
	}
	args := map[string]any{"plan_id": plan.PlanID, "confirmed": true}

	// Step 1: POST /floating-ips returns ID with empty IP -> error, plan kept, FIP ID saved in state.
	text1, err1 := r.handlers["deploy_apply"](context.Background(), args)
	if !err1 {
		t.Fatalf("step 1 should fail while IP is empty: %s", text1)
	}
	if _, err := deployplan.Load(dir, plan.PlanID); err != nil {
		t.Fatalf("plan deleted on step 1 despite empty IP: %v", err)
	}
	sf1, err := state.Read(state.DefaultPath(dir))
	if err != nil || sf1.ActiveDeployment() == nil || sf1.ActiveDeployment().FloatingIPID != "fip-pending-id-1" {
		t.Fatalf("state after step 1 = %+v (err=%v), want FloatingIPID=fip-pending-id-1", sf1, err)
	}
	vmID := sf1.ActiveDeployment().VMID

	// Step 2: IP still empty -> error, plan still kept, NO second POST!
	text2, err2 := r.handlers["deploy_apply"](context.Background(), args)
	if !err2 {
		t.Fatalf("step 2 should fail while IP is still empty: %s", text2)
	}
	if _, err := deployplan.Load(dir, plan.PlanID); err != nil {
		t.Fatalf("plan deleted on step 2 despite empty IP: %v", err)
	}
	if cloud.fipCreateCnt != 1 || cloud.vmCreateCnt != 1 {
		t.Fatalf("after step 2: CreateVM=%d CreateFloatingIP=%d, want 1 and 1", cloud.vmCreateCnt, cloud.fipCreateCnt)
	}

	// Step 3: IP is now assigned and attached -> succeeds, plan deleted, still 1 POST!
	cloud.mu.Lock()
	cloud.ready = true
	cloud.mu.Unlock()
	text3, err3 := r.handlers["deploy_apply"](context.Background(), args)
	if err3 {
		t.Fatalf("step 3 failed: %s", text3)
	}
	var done map[string]any
	_ = json.Unmarshal([]byte(text3), &done)
	if done["status"] != "running" || done["vm_id"] != vmID || done["floating_ip_id"] != "fip-pending-id-1" || done["public_ip"] != "203.0.113.88" {
		t.Fatalf("step 3 = %s, want running with vm_id=%s fip=fip-pending-id-1 ip=203.0.113.88", text3, vmID)
	}
	if _, err := deployplan.Load(dir, plan.PlanID); err == nil {
		t.Fatal("plan still exists after step 3 confirmed public IP")
	}
	if cloud.fipCreateCnt != 1 || cloud.vmCreateCnt != 1 {
		t.Fatalf("total writes: CreateVM=%d CreateFloatingIP=%d, want 1 and 1", cloud.vmCreateCnt, cloud.fipCreateCnt)
	}
}

// postConsentDriftCloud occupies baseName ONLY on the Nth ListFloatingIPs call
// (i.e. AFTER the consent check passed, right inside CreateBootFIP).
type postConsentDriftCloud struct {
	*faultCloud
	mu           sync.Mutex
	listCalls    int
	driftOnCall  int
	occupyName   string
	drifted      bool
	fipCreateCnt int
	vmCreateCnt  int
}

func (c *postConsentDriftCloud) ListFloatingIPs(ctx context.Context, projectID string) ([]*provision.FloatingIP, error) {
	c.mu.Lock()
	c.listCalls++
	if c.listCalls >= c.driftOnCall && !c.drifted {
		c.drifted = true
		c.faultCloud.mu.Lock()
		c.faultCloud.fips = append(c.faultCloud.fips, faultFIP{
			ID:    "fip-racer-post-consent",
			Name:  c.occupyName,
			IP:    "203.0.113.77",
			State: "in_use",
			VMID:  "vm-racer",
		})
		c.faultCloud.mu.Unlock()
	}
	c.mu.Unlock()
	return c.faultCloud.ListFloatingIPs(ctx, projectID)
}

func (c *postConsentDriftCloud) CreateFloatingIP(ctx context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	c.mu.Lock()
	c.fipCreateCnt++
	c.mu.Unlock()
	return c.faultCloud.CreateFloatingIP(ctx, req)
}

func (c *postConsentDriftCloud) CreateVM(ctx context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
	c.mu.Lock()
	c.vmCreateCnt++
	c.mu.Unlock()
	return c.faultCloud.CreateVM(ctx, req)
}

// If the cloud floating IP state changes specifically AFTER the
// consent check (between planProvision / deployFloatingIPChangedSincePreview
// and CreateBootFIP), both provision and deploy stop BEFORE POST and return an
// updated confirmation_required preview.
func TestFIPDriftAfterConsentCheck_StopsBeforePOST(t *testing.T) {
	t.Run("provision", func(t *testing.T) {
		baseName := provision.DefaultBootFIPName("web")
		wantNext := provision.NextFIPName(baseName, 1)
		// Call 1: preview planProvision -> free.
		// Call 2: confirmed planProvision (consent check) -> still free!
		// Call 3: CreateBootFIP inside provisionVM -> occupied!
		cloud := &postConsentDriftCloud{
			faultCloud:  &faultCloud{},
			driftOnCall: 3,
			occupyName:  baseName,
		}
		r, _ := faultToolsRegistryOver(t, cloud)

		prevText, _ := r.handlers["provision"](context.Background(), map[string]any{"name": "web"})
		st1, _, fip1 := previewFloatingIPName(t, prevText)
		if st1 != "confirmation_required" || fip1 != baseName {
			t.Fatalf("initial preview = (%q, %q), want (confirmation_required, %q)", st1, fip1, baseName)
		}

		// Confirmed call passes consent check (call 2), then drifts at CreateBootFIP (call 3).
		driftText, driftErr := withTestApproval(r.handlers["provision"])(context.Background(), map[string]any{"name": "web", "confirmed": true})
		if !driftErr {
			t.Fatalf("provision proceeded despite post-consent FIP drift: %s", driftText)
		}
		st2, _, fip2 := previewFloatingIPName(t, driftText)
		if st2 != "confirmation_required" || fip2 != wantNext {
			t.Fatalf("post-consent re-preview = (%q, %q), want (confirmation_required, %q): %s", st2, fip2, wantNext, driftText)
		}
		if cloud.fipCreateCnt != 0 || cloud.vmCreateCnt != 0 {
			t.Fatalf("post-consent drift sent writes: CreateFloatingIP=%d CreateVM=%d, want 0 and 0", cloud.fipCreateCnt, cloud.vmCreateCnt)
		}

		// Confirming the updated preview succeeds with wantNext.
		doneText, doneErr := withTestApproval(r.handlers["provision"])(context.Background(), map[string]any{"name": "web", "confirmed": true})
		if doneErr {
			t.Fatalf("confirmed provision after re-preview failed: %s", doneText)
		}
		if cloud.fipCreateCnt != 1 || cloud.vmCreateCnt != 1 {
			t.Fatalf("final writes: CreateFloatingIP=%d CreateVM=%d, want 1 and 1", cloud.fipCreateCnt, cloud.vmCreateCnt)
		}
	})

	t.Run("deploy", func(t *testing.T) {
		deployDir := t.TempDir()
		composePath := filepath.Join(deployDir, "docker-compose.yml")
		if err := os.WriteFile(composePath, []byte("services:\n  web:\n    image: nginx:1.27\n    ports:\n      - \"80:80\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		baseName := provision.DefaultBootFIPName("evo-demo")
		wantNext := provision.NextFIPName(baseName, 1)
		// Call 1: preview DeployPreview -> free.
		// Call 2: confirmed deployFloatingIPChangedSincePreview -> still free!
		// Call 3: createBootFIP inside eng.Deploy -> occupied!
		cloud := &postConsentDriftCloud{
			faultCloud:  &faultCloud{},
			driftOnCall: 3,
			occupyName:  baseName,
		}
		r := New(func(map[string]any) (*engine.Engine, error) {
			return &engine.Engine{
				Config: config.Config{
					ProjectID:   faultProject,
					ProjectName: "demo",
					Region:      faultZone,
					ImageID:     faultImage,
					Flavor:      "auto",
					KeyID:       "k",
					Secret:      "s",
					ComposeFile: composePath,
				},
				Auth:     staticToken{},
				Cloud:    cloud,
				Printer:  output.NewWithWriter(&bytes.Buffer{}, output.ModeText, false),
				StateDir: deployDir,
			}, nil
		})
		r.SetStateDir(deployDir)

		prevText, _ := r.handlers["deploy"](context.Background(), map[string]any{"compose_file": composePath})
		st1, _, fip1 := previewFloatingIPName(t, prevText)
		if st1 != "confirmation_required" || fip1 != baseName {
			t.Fatalf("deploy initial preview = (%q, %q), want (confirmation_required, %q)", st1, fip1, baseName)
		}

		driftText, driftErr := r.handlers["deploy"](context.Background(), map[string]any{"compose_file": composePath, "confirmed": true})
		if !driftErr {
			t.Fatalf("deploy proceeded despite post-consent FIP drift: %s", driftText)
		}
		st2, _, fip2 := previewFloatingIPName(t, driftText)
		if st2 != "confirmation_required" || fip2 != wantNext {
			t.Fatalf("deploy post-consent re-preview = (%q, %q), want (confirmation_required, %q): %s", st2, fip2, wantNext, driftText)
		}
		if cloud.fipCreateCnt != 0 || cloud.vmCreateCnt != 0 {
			t.Fatalf("deploy post-consent drift sent writes: CreateFloatingIP=%d CreateVM=%d, want 0 and 0", cloud.fipCreateCnt, cloud.vmCreateCnt)
		}
	})
}

// Preview signatures are isolated by client scope and project,
// respect TTL and max size eviction, and do not block direct CLI --yes calls.
func TestPreviewSig_ScopedTTLMaxAndDirectCLIYes(t *testing.T) {
	t.Run("client_scope_ttl_and_max_eviction", func(t *testing.T) {
		now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		oldNow := clock.Now
		clock.Now = func() time.Time { return now }
		t.Cleanup(func() { clock.Now = oldNow })

		r := &Registry{previewTTL: 10 * time.Second, previewMax: 2}
		ctxA := WithClientScope(context.Background(), "http:sess-a")
		ctxB := WithClientScope(context.Background(), "http:sess-b")

		r.rememberPreviewSig(ctxA, "k1", "sig-a1")
		now = now.Add(time.Second)
		r.rememberPreviewSig(ctxB, "k1", "sig-b1")

		if got, st := r.checkPreviewSig(ctxA, "k1"); st != previewSigValid || got != "sig-a1" {
			t.Fatalf("ctxA sig = (%q, %v), want (sig-a1, previewSigValid)", got, st)
		}
		if got, st := r.checkPreviewSig(ctxB, "k1"); st != previewSigValid || got != "sig-b1" {
			t.Fatalf("ctxB sig = (%q, %v), want (sig-b1, previewSigValid)", got, st)
		}

		// Adding a 3rd entry evicts the stalest (ctxA/k1) when max=2.
		now = now.Add(time.Second)
		r.rememberPreviewSig(ctxB, "k2", "sig-b2")
		if _, st := r.checkPreviewSig(ctxA, "k1"); st != previewSigStale {
			t.Fatalf("stalest entry ctxA/k1 status = %v, want previewSigStale after eviction", st)
		}
		if got, st := r.checkPreviewSig(ctxB, "k2"); st != previewSigValid || got != "sig-b2" {
			t.Fatalf("ctxB k2 = (%q, %v), want (sig-b2, previewSigValid)", got, st)
		}

		// Advancing past TTL expires remaining entries.
		now = now.Add(15 * time.Second)
		if _, st := r.checkPreviewSig(ctxB, "k2"); st != previewSigStale {
			t.Fatalf("expired preview sig status = %v, want previewSigStale after TTL", st)
		}
	})

	t.Run("direct_cli_yes_works_without_prior_preview", func(t *testing.T) {
		cloud := &faultCloud{}
		r, _ := faultToolsRegistry(t, cloud)
		// Another HTTP session previewed earlier and drifted; CLI --yes must not be blocked by it.
		ctxHTTP := WithClientScope(context.Background(), "http:other")
		_, _ = r.handlers["provision"](ctxHTTP, map[string]any{"name": "web"})
		cloud.mu.Lock()
		cloud.fips = append(cloud.fips, faultFIP{
			ID:    "fip-busy",
			Name:  provision.DefaultBootFIPName("web"),
			IP:    "203.0.113.30",
			State: "in_use",
			VMID:  "vm-other",
		})
		cloud.mu.Unlock()

		var buf bytes.Buffer
		cliCtx := WithCaller(context.Background(), &Caller{
			Yes:     true,
			Printer: output.NewWithWriter(&buf, output.ModeText, false),
		})
		resText, isErr := withTestApproval(r.handlers["provision"])(cliCtx, map[string]any{"name": "web", "confirmed": true})
		if isErr {
			t.Fatalf("direct CLI --yes provision failed: %s", resText)
		}
		if strings.Contains(resText, "confirmation_required") {
			t.Fatalf("direct CLI --yes returned confirmation_required: %s", resText)
		}
	})
}

// Russian diagnostics: when deploy_apply's mandatory floating IP
// step fails in RU mode (including on an adopted VM where res.Note has English
// AdoptNote), the Russian error must not interpolate English res.Note.
func TestDeployApply_MandatoryFIPFailure_RussianDiagnosticNoEnglishNote(t *testing.T) {
	prevLang := i18n.Lang()
	i18n.SetLang(i18n.RU)
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	c := findFaultCase(t, "deploy_apply")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w, r, _ := c.world(t, cancel)
	cloud := w.(computeWorld)
	cloud.failNth("CreateFloatingIP", 1, faultReject)

	text, isErr := r.handlers["deploy_apply"](ctx, c.args)
	if !isErr {
		t.Fatalf("expected error on mandatory FIP failure, got: %s", text)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(text), &m); err != nil {
		t.Fatalf("invalid json: %v (%s)", err, text)
	}
	errMsg, _ := m["error"].(string)
	if !strings.Contains(errMsg, "публичный floating IP не удалось привязать") {
		t.Fatalf("expected Russian error message, got: %q", errMsg)
	}
	for _, english := range []string{"could not attach", "could not read", "VM of the earlier", "run deploy_apply again"} {
		if strings.Contains(errMsg, english) {
			t.Fatalf("Russian error leaked English phrase %q: %q", english, errMsg)
		}
	}
}

// resolveDeployApplyFloatingIP respects caller ctx cancellation /
// deadline (never blocks on context.Background()+30s) and reads ListVMsInProject
// at most once even with multiple pending deploy attempts.
type ctxCheckingVMListCloud struct {
	*faultCloud
	listVMsCalls atomic.Int32
	blockUntil   time.Duration
}

func (c *ctxCheckingVMListCloud) ListVMsInProject(ctx context.Context, projectID string) ([]*provision.VM, error) {
	c.listVMsCalls.Add(1)
	if c.blockUntil > 0 {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(c.blockUntil):
		}
	}
	return c.faultCloud.ListVMsInProject(ctx, projectID)
}

func TestResolveDeployApplyFIP_RespectsCallerCtxAndSingleVMList(t *testing.T) {
	dir := t.TempDir()
	plan := withOwnerSSHKey(faultPlan())
	if err := deployplan.Save(dir, plan); err != nil {
		t.Fatal(err)
	}

	// Seed 4 pending deploy attempts for the same plan.
	for i := 1; i <= 4; i++ {
		if err := state.Update(state.DefaultPath(dir), time.Second, func(sf *state.File) error {
			sf.NoteDeployAttempt(plan.ProjectID, plan.VM.Name, plan.PlanID, fmt.Sprintf("intent-%d", i), fmt.Sprintf("evo-vm-attempt-%d", i), nil)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("multiple_attempts_single_list_vms_call", func(t *testing.T) {
		cloud := &ctxCheckingVMListCloud{faultCloud: &faultCloud{}}
		eng := &engine.Engine{
			Config:   config.Config{ProjectID: faultProject, KeyID: "k", Secret: "s"},
			Auth:     staticToken{},
			Cloud:    cloud,
			Printer:  output.NewWithWriter(&bytes.Buffer{}, output.ModeText, false),
			StateDir: dir,
		}
		_ = resolveDeployApplyFloatingIP(context.Background(), eng, plan, "", false)
		if got := cloud.listVMsCalls.Load(); got != 1 {
			t.Fatalf("ListVMsInProject calls = %d for 4 pending attempts, want 1", got)
		}
	})

	t.Run("respects_caller_deadline_and_cancellation", func(t *testing.T) {
		cloud := &ctxCheckingVMListCloud{faultCloud: &faultCloud{}, blockUntil: 5 * time.Second}
		eng := &engine.Engine{
			Config:   config.Config{ProjectID: faultProject, KeyID: "k", Secret: "s"},
			Auth:     staticToken{},
			Cloud:    cloud,
			Printer:  output.NewWithWriter(&bytes.Buffer{}, output.ModeText, false),
			StateDir: dir,
		}
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
		defer cancel()
		got := resolveDeployApplyFloatingIP(ctx, eng, plan, "", false)
		if !strings.Contains(fmt.Sprint(got.Err), context.DeadlineExceeded.Error()) {
			t.Fatalf("got.Err = %v, want context.DeadlineExceeded", got.Err)
		}
		if calls := cloud.listVMsCalls.Load(); calls != 1 {
			t.Fatalf("ListVMsInProject calls = %d on expired ctx, want 1", calls)
		}
	})
}

type failCreateVMCloud struct {
	*faultCloud
	mu          sync.Mutex
	deletedIDs  []string
	createdFIPs []string
	vmErr       error
	fipErr      error
}

func (c *failCreateVMCloud) CreateFloatingIP(ctx context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	if c.fipErr != nil {
		return nil, c.fipErr
	}
	f, err := c.faultCloud.CreateFloatingIP(ctx, req)
	if err == nil && f != nil {
		c.mu.Lock()
		c.createdFIPs = append(c.createdFIPs, f.ID)
		c.mu.Unlock()
	}
	return f, err
}

func (c *failCreateVMCloud) CreateVM(ctx context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
	if c.vmErr != nil {
		return nil, c.vmErr
	}
	return c.faultCloud.CreateVM(ctx, req)
}

func (c *failCreateVMCloud) DeleteFloatingIP(ctx context.Context, id, project string) error {
	c.mu.Lock()
	c.deletedIDs = append(c.deletedIDs, id)
	c.mu.Unlock()
	return c.faultCloud.DeleteFloatingIP(ctx, id, project)
}

// In MCP provision and deploy, a pre-existing free floating IP bearing the
// generated boot name (fip-qa-vm-1-boot / fip-evo-shop-boot) without evo's
// create marker must NOT be hijacked or deleted on CreateVM failure. Preview
// advances to the next free name, confirmed create allocates a new FIP with
// that free name, and rollback deletes only the newly created FIP (never the
// pre-existing one). When a reused evo-marked FIP is attached and CreateVM
// fails, rollback issues 0 DeleteFloatingIP calls.
func TestFIP_PreExistingFreeBootFIP_NotHijackedOrDeleted_ProvisionAndDeploy(t *testing.T) {
	t.Run("provision_preexisting_free_fip_skipped_and_never_deleted", func(t *testing.T) {
		base := provision.DefaultBootFIPName("qa-vm-1")
		wantNext := provision.NextFIPName(base, 1)
		cloud := &failCreateVMCloud{
			faultCloud: &faultCloud{},
			vmErr:      clierrors.Wrap(clierrors.CodeAPIError, "unprocessable entity", "", &provision.StatusError{Status: 422, Body: "invalid"}),
		}
		cloud.fips = append(cloud.fips, faultFIP{
			ID:    "fip-taken-1",
			Name:  base,
			IP:    "203.0.113.51",
			State: "available",
		})
		r, _ := faultToolsRegistryOver(t, cloud)

		prevText, _ := r.handlers["provision"](context.Background(), map[string]any{"name": "qa-vm-1"})
		st, _, fipName := previewFloatingIPName(t, prevText)
		if st != "confirmation_required" || fipName != wantNext {
			t.Fatalf("provision preview = (%q, %q), want (confirmation_required, %q): %s", st, fipName, wantNext, prevText)
		}

		resText, isErr := withTestApproval(r.handlers["provision"])(context.Background(), map[string]any{"name": "qa-vm-1", "confirmed": true})
		if !isErr {
			t.Fatalf("confirmed provision succeeded despite CreateVM failure: %s", resText)
		}
		if len(cloud.createdFIPs) != 1 {
			t.Fatalf("createdFIPs = %v, want 1 newly created FIP", cloud.createdFIPs)
		}
		for _, delID := range cloud.deletedIDs {
			if delID == "fip-taken-1" {
				t.Fatalf("rollback deleted pre-existing fip-taken-1! deleted=%v created=%v", cloud.deletedIDs, cloud.createdFIPs)
			}
		}
		if len(cloud.deletedIDs) != 1 || cloud.deletedIDs[0] != cloud.createdFIPs[0] {
			t.Fatalf("deletedIDs = %v, want only newly created %v", cloud.deletedIDs, cloud.createdFIPs)
		}
	})

	t.Run("provision_reused_evo_fip_not_deleted_on_vm_failure", func(t *testing.T) {
		base := provision.DefaultBootFIPName("qa-vm-1")
		cloud := &failCreateVMCloud{
			faultCloud: &faultCloud{},
			vmErr:      errors.New("the VM creation request failed"),
		}
		cloud.fips = append(cloud.fips, faultFIP{
			ID:          "fip-evo-prior",
			Name:        base,
			Description: "evo-fip-prior-attempt",
			IP:          "203.0.113.52",
			State:       "available",
		})
		r, _ := faultToolsRegistryOver(t, cloud)

		resText, isErr := withTestApproval(r.handlers["provision"])(context.Background(), map[string]any{"name": "qa-vm-1", "confirmed": true})
		if !isErr {
			t.Fatalf("confirmed provision succeeded despite CreateVM failure: %s", resText)
		}
		if len(cloud.createdFIPs) != 0 {
			t.Fatalf("createdFIPs = %v, want 0 (reused evo FIP)", cloud.createdFIPs)
		}
		if len(cloud.deletedIDs) != 0 {
			t.Fatalf("deletedIDs = %v, want 0 (must not delete FIP not created by this call)", cloud.deletedIDs)
		}
	})

	t.Run("deploy_preexisting_free_fip_skipped_and_never_deleted", func(t *testing.T) {
		deployDir := t.TempDir()
		composePath := filepath.Join(deployDir, "docker-compose.yml")
		if err := os.WriteFile(composePath, []byte("services:\n  web:\n    image: nginx:1.27\n    ports:\n      - \"80:80\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		base := provision.DefaultBootFIPName("evo-shop")
		wantNext := provision.NextFIPName(base, 1)
		cloud := &failCreateVMCloud{
			faultCloud: &faultCloud{},
			vmErr:      clierrors.Wrap(clierrors.CodeAPIError, "unprocessable entity", "", &provision.StatusError{Status: 422, Body: "invalid"}),
		}
		cloud.fips = append(cloud.fips, faultFIP{
			ID:    "fip-shop-1",
			Name:  base,
			IP:    "203.0.113.53",
			State: "available",
		})
		r := New(func(map[string]any) (*engine.Engine, error) {
			return &engine.Engine{
				Config: config.Config{
					ProjectID:   faultProject,
					ProjectName: "shop",
					Region:      faultZone,
					ImageID:     faultImage,
					Flavor:      "auto",
					KeyID:       "k",
					Secret:      "s",
					ComposeFile: composePath,
				},
				Auth:     staticToken{},
				Cloud:    cloud,
				Printer:  output.NewWithWriter(&bytes.Buffer{}, output.ModeText, false),
				StateDir: deployDir,
			}, nil
		})
		r.SetStateDir(deployDir)

		prevText, _ := r.handlers["deploy"](context.Background(), map[string]any{"compose_file": composePath})
		st, _, fipName := previewFloatingIPName(t, prevText)
		if st != "confirmation_required" || fipName != wantNext {
			t.Fatalf("deploy preview = (%q, %q), want (confirmation_required, %q): %s", st, fipName, wantNext, prevText)
		}

		resText, isErr := r.handlers["deploy"](context.Background(), map[string]any{"compose_file": composePath, "confirmed": true})
		if !isErr {
			t.Fatalf("confirmed deploy succeeded despite CreateVM failure: %s", resText)
		}
		if len(cloud.createdFIPs) != 1 {
			t.Fatalf("createdFIPs = %v, want 1 newly created FIP", cloud.createdFIPs)
		}
		for _, delID := range cloud.deletedIDs {
			if delID == "fip-shop-1" {
				t.Fatalf("rollback deleted pre-existing fip-shop-1! deleted=%v created=%v", cloud.deletedIDs, cloud.createdFIPs)
			}
		}
		if len(cloud.deletedIDs) != 1 || cloud.deletedIDs[0] != cloud.createdFIPs[0] {
			t.Fatalf("deletedIDs = %v, want only newly created %v", cloud.deletedIDs, cloud.createdFIPs)
		}
	})
}

// MCP deploy_apply called directly with confirmed=true on a fresh plan
// (no prior preview in Registry memory) when the plan's base floating IP name
// (plan-vm-fip) is already occupied by a free FIP must stop BEFORE POST /vms
// (0 CreateVM, 0 CreateFloatingIP, 0 DeleteFloatingIP) and return an updated
// confirmation_required preview naming plan-vm-fip-r1, matching CLI deploy
// apply --yes parity. Confirming the updated preview then succeeds.
func TestDeployApply_MCPDirectConfirmed_OccupiedFIP_StopsBeforeCreateVM(t *testing.T) {
	prevWait := deployplan.SSHPortWait
	prevDial := deployplan.DialSSH
	deployplan.SSHPortWait = time.Millisecond
	deployplan.DialSSH = func(context.Context, string, time.Duration) error { return errors.New("test no dial") }
	t.Cleanup(func() {
		deployplan.SSHPortWait = prevWait
		deployplan.DialSSH = prevDial
	})

	cloud := &faultCloud{}
	r, dir := faultToolsRegistry(t, cloud)

	plan := withOwnerSSHKey(faultPlan())
	plan.VM.Name = "plan-vm"
	if err := deployplan.Save(dir, plan); err != nil {
		t.Fatal(err)
	}

	base := provision.FitName("plan-vm", "-fip")
	wantNext := provision.NextFIPName(base, 1)

	cloud.mu.Lock()
	cloud.fips = append(cloud.fips, faultFIP{
		ID:    "fip-occupied-free",
		Name:  base,
		IP:    "203.0.113.61",
		State: "available",
	})
	cloud.mu.Unlock()

	// Direct confirmed=true call (no prior preview in this Registry) must NOT
	// send POST /vms or POST /floating-ips or DELETE /floating-ips.
	driftText, driftErr := r.handlers["deploy_apply"](context.Background(), map[string]any{
		"plan_id":   plan.PlanID,
		"confirmed": true,
	})
	if !driftErr {
		t.Fatalf("direct confirmed deploy_apply proceeded on occupied FIP name %q: %s", base, driftText)
	}
	st, _, nextFIP := previewFloatingIPName(t, driftText)
	if st != "confirmation_required" || nextFIP != wantNext {
		t.Fatalf("updated preview = (%q, %q), want (confirmation_required, %q): %s", st, nextFIP, wantNext, driftText)
	}
	for _, call := range cloud.callLog() {
		if call == "CreateVM" || call == "CreateFloatingIP" || call == "DeleteFloatingIP" {
			t.Fatalf("direct confirmed deploy_apply sent write %q on occupied FIP name: %v", call, cloud.callLog())
		}
	}

	// Confirming the updated preview proceeds and allocates wantNext.
	doneText, doneErr := r.handlers["deploy_apply"](context.Background(), map[string]any{
		"plan_id":   plan.PlanID,
		"confirmed": true,
	})
	if doneErr {
		t.Fatalf("confirmed deploy_apply after updated preview failed: %s", doneText)
	}
	var done map[string]any
	_ = json.Unmarshal([]byte(doneText), &done)
	if done["status"] != "running" || done["public_ip"] == "" || done["public_ip"] == nil {
		t.Fatalf("done = %s, want running with public_ip", doneText)
	}
	cloud.mu.Lock()
	fips := append([]faultFIP(nil), cloud.fips...)
	cloud.mu.Unlock()
	if len(fips) != 2 || fips[1].Name != wantNext {
		t.Fatalf("cloud FIPs = %+v, want second FIP named %q", fips, wantNext)
	}
}

type bootFIP400ProvisionCloud struct {
	*vmListWithFIPCloud
	failCreateFIP atomic.Bool
}

func (c *bootFIP400ProvisionCloud) CreateFloatingIP(ctx context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	if c.failCreateFIP.Load() {
		return nil, clierrors.Wrap(clierrors.CodeAPIError, "bad request", "", &provision.StatusError{Status: 400, Body: `{"message":"bad request"}`})
	}
	return c.vmListWithFIPCloud.CreateFloatingIP(ctx, req)
}

// MCP provision(wait=false) when boot FIP creation returns HTTP 400 creates
// the VM without attach_external_ip_id and saves a local record without
// FloatingIPID or FloatingIPOwned. If a foreign user FIP is later attached to
// that VM, default MCP destroy (without explicit release_ip=true) must delete
// the VM (1) and keep the foreign FIP (0 DELETEs), whereas explicit
// release_ip=true or an evo-owned FIP releases it (1 DELETE).
func TestProvisionWaitFalseBootFIP400_ForeignFIPPreservedOnDestroy(t *testing.T) {
	runScenario := func(t *testing.T, attachedFIPName string, destroyArgs map[string]any, wantFIPDeletes int, wantPreviewSubstr string) {
		t.Helper()
		base := &faultCloud{}
		cloud := &bootFIP400ProvisionCloud{vmListWithFIPCloud: &vmListWithFIPCloud{faultCloud: base}}
		cloud.failCreateFIP.Store(true)
		r, dir := faultToolsRegistryOver(t, cloud)

		provText, provErr := withTestApproval(r.handlers["provision"])(context.Background(), map[string]any{
			"name":      "web",
			"wait":      false,
			"confirmed": true,
		})
		if provErr {
			t.Fatalf("provision(wait=false) failed: %s", provText)
		}
		var provOut map[string]any
		if err := json.Unmarshal([]byte(provText), &provOut); err != nil {
			t.Fatal(err)
		}
		vmID, _ := provOut["vm_id"].(string)
		if vmID == "" {
			t.Fatalf("provision returned empty vm_id: %s", provText)
		}
		sf, err := state.Read(state.DefaultPath(dir))
		if err != nil {
			t.Fatal(err)
		}
		rec := sf.FindDeployment(vmID)
		if rec == nil || rec.FloatingIPID != "" || rec.FloatingIPOwned {
			t.Fatalf("state after boot-FIP-400 provision = %+v, want empty FloatingIPID and FloatingIPOwned=false", rec)
		}

		// Later, a floating IP is attached to this VM in the cloud.
		attachedFIPID := faultID(0x88)
		base.mu.Lock()
		for i := range base.vms {
			if base.vms[i].ID == vmID {
				base.vms[i].Status = "active"
				base.vms[i].FIPID = attachedFIPID
			}
		}
		base.fips = append(base.fips, faultFIP{
			ID:    attachedFIPID,
			Name:  attachedFIPName,
			IP:    "203.0.113.77",
			State: "in_use",
			VMID:  vmID,
		})
		base.mu.Unlock()

		prevArgs := maps.Clone(destroyArgs)
		prevArgs["vm_id"] = vmID
		prevText, _ := r.handlers["destroy"](context.Background(), prevArgs)
		if !strings.Contains(prevText, wantPreviewSubstr) {
			t.Fatalf("destroy preview = %s, want substring %q", prevText, wantPreviewSubstr)
		}

		execArgs := maps.Clone(prevArgs)
		execArgs["confirmed"] = true
		delText, delErr := r.handlers["destroy"](context.Background(), execArgs)
		if delErr {
			t.Fatalf("destroy failed: %s", delText)
		}

		vmDeletes, fipDeletes := 0, 0
		for _, call := range base.callLog() {
			switch call {
			case "DeleteVM":
				vmDeletes++
			case "DeleteFloatingIP":
				fipDeletes++
			}
		}
		if vmDeletes != 1 || fipDeletes != wantFIPDeletes {
			t.Fatalf("DELETE counts = (VM:%d, FIP:%d), want (VM:1, FIP:%d); calls=%v; answer=%s",
				vmDeletes, fipDeletes, wantFIPDeletes, base.callLog(), delText)
		}
	}

	t.Run("default_destroy_keeps_foreign_fip", func(t *testing.T) {
		runScenario(t, "corp-user-fip", map[string]any{}, 0, "will be kept")
	})

	t.Run("explicit_release_ip_true_deletes_foreign_fip", func(t *testing.T) {
		runScenario(t, "corp-user-fip", map[string]any{"release_ip": true}, 1, "will be released")
	})

	t.Run("default_destroy_deletes_evo_named_fip", func(t *testing.T) {
		runScenario(t, provision.DefaultBootFIPName("web"), map[string]any{}, 1, "will be released")
	})
}

// D135: MCP deploy preview tokens expire at exactly 15 minutes for both create
// and update flows — valid at 14m59s, expired at 15m01s returning
// confirmation_required with a refreshed preview, new 32-hex preview_token,
// and 0 paid writes.
func TestMCPDeploy_PreviewTokenTTL15Minutes_CreateAndUpdate(t *testing.T) {
	baseNow := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

	newDeployWorld := func(t *testing.T, composeBody string) (*Registry, *createConfirmMCPCloud, *countingDeployer, string, string) {
		t.Helper()
		dir := t.TempDir()
		composeFile := filepath.Join(dir, "docker-compose.yml")
		if err := os.WriteFile(composeFile, []byte(composeBody), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg := provisionCfg
		cfg.ProjectName = "ttl-app"
		cfg.ComposeFile = composeFile
		cfg.ImageID = "img-1"
		cfg.Region = faultZone
		cloud := &createConfirmMCPCloud{progressCloud: progressCloud{id: faultID(0x91), fields: keyImageFields}}
		dep := &countingDeployer{}
		r := New(func(map[string]any) (*engine.Engine, error) {
			return &engine.Engine{
				Config:    cfg,
				Auth:      staticToken{},
				Cloud:     cloud,
				Deployer:  dep,
				Probe:     noopToolsProbe,
				StateDir:  dir,
				SSHKeyPEM: []byte("fake-key"),
				SSHPubKey: "ssh-ed25519 AAAA",
				Printer:   output.NewWithWriter(&bytes.Buffer{}, output.ModeText, false),
				Timings:   engine.Timings{VMPollInterval: time.Millisecond, FIPPollInterval: time.Millisecond, SettleDelay: time.Millisecond, VerifyTimeout: time.Millisecond},
			}, nil
		})
		r.SetStateDir(dir)
		return r, cloud, dep, dir, composeFile
	}

	t.Run("create_valid_at_14m59s_and_expired_at_15m01s", func(t *testing.T) {
		now := baseNow
		oldNow := clock.Now
		clock.Now = func() time.Time { return now }
		t.Cleanup(func() { clock.Now = oldNow })

		ctx := WithDeployScope(context.Background(), "stdio")

		// 14m59s: token is still valid and create succeeds.
		rValid, cloudValid, _, _, _ := newDeployWorld(t, "services:\n  web:\n    image: nginx:alpine\n")
		prevText, prevErr := rValid.handlers["deploy"](ctx, map[string]any{})
		prevObj := decode(t, prevText)
		tokValid, _ := prevObj["preview_token"].(string)
		if !prevErr || prevObj["status"] != "confirmation_required" || !isHexDeployToken(tokValid) {
			t.Fatalf("create preview = %s (err=%t)", prevText, prevErr)
		}
		now = baseNow.Add(14*time.Minute + 59*time.Second)
		okText, okErr := rValid.handlers["deploy"](ctx, map[string]any{"confirmed": true, "preview_token": tokValid})
		if okErr || cloudValid.createCalls != 1 {
			t.Fatalf("create confirm at 14m59s = %s (err=%t, createCalls=%d), want success with 1 VM", okText, okErr, cloudValid.createCalls)
		}

		// 15m01s: token is expired -> confirmation_required, refreshed preview, new 32-hex token, 0 writes.
		now = baseNow
		rExp, cloudExp, _, _, _ := newDeployWorld(t, "services:\n  web:\n    image: nginx:alpine\n")
		expPrevText, expPrevErr := rExp.handlers["deploy"](ctx, map[string]any{})
		expPrevObj := decode(t, expPrevText)
		tok1, _ := expPrevObj["preview_token"].(string)
		if !expPrevErr || expPrevObj["status"] != "confirmation_required" || !isHexDeployToken(tok1) {
			t.Fatalf("create preview 2 = %s (err=%t)", expPrevText, expPrevErr)
		}
		now = baseNow.Add(15*time.Minute + time.Second)
		expiredText, expiredErr := rExp.handlers["deploy"](ctx, map[string]any{"confirmed": true, "preview_token": tok1})
		expiredObj := decode(t, expiredText)
		tok2, _ := expiredObj["preview_token"].(string)
		if !expiredErr || expiredObj["status"] != "confirmation_required" || !isHexDeployToken(tok2) || tok2 == tok1 {
			t.Fatalf("create confirm at 15m01s = %s (err=%t), want expired confirmation_required with fresh 32-hex token", expiredText, expiredErr)
		}
		if cloudExp.createCalls != 0 {
			t.Fatalf("expired create preview made %d CreateVM calls, want 0", cloudExp.createCalls)
		}
	})

	t.Run("update_valid_at_14m59s_and_expired_at_15m01s", func(t *testing.T) {
		now := baseNow
		oldNow := clock.Now
		clock.Now = func() time.Time { return now }
		t.Cleanup(func() { clock.Now = oldNow })

		ctx := WithDeployScope(context.Background(), "stdio")
		r, cloud, dep, dir, composeFile := newDeployWorld(t, "services:\n  web:\n    image: nginx:1.26\n")
		sf := &state.File{
			Version: state.CurrentVersion,
			Deployments: []state.DeploymentRecord{{
				ID:                    cloud.id,
				VMID:                  cloud.id,
				VMName:                "evo-ttl-app",
				VMIP:                  "203.0.113.55",
				FloatingIPID:          "fip-existing",
				FloatingIPOwned:       true,
				ProjectID:             provisionCfg.ProjectID,
				Region:                faultZone,
				SSHUser:               "ubuntu",
				SSHHostKeyFingerprint: "SHA256:fake",
				Status:                "running",
				ComposePath:           composeFile,
				ComposeHash:           "old-hash-v1",
				DeployedHash:          "old-hash-v1",
				CreatedAt:             baseNow.Add(-time.Hour),
				UpdatedAt:             baseNow.Add(-time.Hour),
			}},
		}
		if err := state.Write(state.DefaultPath(dir), sf); err != nil {
			t.Fatal(err)
		}

		// 14m59s: update preview token is valid and deploys.
		prev1Text, prev1Err := r.handlers["deploy"](ctx, map[string]any{})
		prev1 := decode(t, prev1Text)
		tok1, _ := prev1["preview_token"].(string)
		if !prev1Err || prev1["status"] != "confirmation_required" || prev1["update"] != true || !isHexDeployToken(tok1) {
			t.Fatalf("update preview 1 = %s (err=%t)", prev1Text, prev1Err)
		}
		now = baseNow.Add(14*time.Minute + 59*time.Second)
		okText, okErr := r.handlers["deploy"](ctx, map[string]any{"confirmed": true, "preview_token": tok1})
		if okErr || dep.uploads.Load() != 1 {
			t.Fatalf("update confirm at 14m59s = %s (err=%t, uploads=%d), want success with 1 upload", okText, okErr, dep.uploads.Load())
		}

		// Modify compose for second update; at 15m01s the preview token is expired.
		if err := os.WriteFile(composeFile, []byte("services:\n  web:\n    image: nginx:1.27\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		now = baseNow.Add(20 * time.Minute)
		prev2Text, prev2Err := r.handlers["deploy"](ctx, map[string]any{})
		prev2 := decode(t, prev2Text)
		tok2, _ := prev2["preview_token"].(string)
		if !prev2Err || prev2["status"] != "confirmation_required" || prev2["update"] != true || !isHexDeployToken(tok2) {
			t.Fatalf("update preview 2 = %s (err=%t)", prev2Text, prev2Err)
		}
		now = baseNow.Add(35*time.Minute + time.Second)
		expText, expErr := r.handlers["deploy"](ctx, map[string]any{"confirmed": true, "preview_token": tok2})
		expObj := decode(t, expText)
		tok3, _ := expObj["preview_token"].(string)
		if !expErr || expObj["status"] != "confirmation_required" || expObj["update"] != true || !isHexDeployToken(tok3) || tok3 == tok2 {
			t.Fatalf("update confirm at 15m01s = %s (err=%t), want expired confirmation_required with fresh 32-hex token", expText, expErr)
		}
		if dep.uploads.Load() != 1 || cloud.createCalls != 0 {
			t.Fatalf("expired update preview performed writes: uploads=%d createCalls=%d", dep.uploads.Load(), cloud.createCalls)
		}
	})
}

type countingDeployer struct {
	noopToolsDeployer
	connects atomic.Int32
	uploads  atomic.Int32
}

func (d *countingDeployer) Connect(ctx context.Context, host string, port int, user string, key []byte, hostKey string) error {
	d.connects.Add(1)
	return d.noopToolsDeployer.Connect(ctx, host, port, user, key, hostKey)
}

func (d *countingDeployer) Upload(ctx context.Context, files []deploy.FileEntry) error {
	d.uploads.Add(1)
	return d.noopToolsDeployer.Upload(ctx, files)
}

// Destroy preview (both CLI and MCP, folder and targeted) must use the same
// provenance check as destroy execution: a record with FloatingIPUnconfirmed=true
// and FloatingIPOwned=false pointing to a foreign FIP must preview keeping the
// address (never promising release) and execute with 0 DeleteFloatingIP calls,
// whereas FloatingIPOwned=true previews release and executes 1 DeleteFloatingIP.
func TestDestroyPreviewParity_FloatingIPUnconfirmedVsOwned(t *testing.T) {
	countFIPDeletes := func(cloud *faultCloud) int {
		n := 0
		for _, call := range cloud.callLog() {
			if call == "DeleteFloatingIP" {
				n++
			}
		}
		return n
	}

	setupWorld := func(t *testing.T, fipOwned, unconfirmed bool) (*faultCloud, *Registry, string, string) {
		t.Helper()
		base := &faultCloud{}
		cloud := &vmListWithFIPCloud{faultCloud: base}
		r, dir := faultToolsRegistryOver(t, cloud)
		vmID := faultID(0x9a)
		fipID := faultID(0x9b)
		base.mu.Lock()
		base.vms = append(base.vms, faultVM{
			ID:        vmID,
			Name:      "web",
			Status:    "active",
			CreatedAt: time.Now().Add(-time.Minute),
			FIPID:     fipID,
		})
		base.fips = append(base.fips, faultFIP{
			ID:    fipID,
			Name:  "corp-foreign-fip",
			IP:    "203.0.113.84",
			State: "in_use",
			VMID:  vmID,
		})
		base.mu.Unlock()

		sf := &state.File{
			Version: state.CurrentVersion,
			Deployments: []state.DeploymentRecord{{
				ID:                    vmID,
				VMID:                  vmID,
				VMName:                "web",
				VMIP:                  "203.0.113.84",
				FloatingIPID:          fipID,
				FloatingIPOwned:       fipOwned,
				FloatingIPUnconfirmed: unconfirmed,
				ProjectID:             faultProject,
				Region:                faultZone,
				Status:                "running",
				CreatedAt:             time.Now().Add(-time.Minute),
			}},
		}
		if err := state.Write(state.DefaultPath(dir), sf); err != nil {
			t.Fatal(err)
		}
		return base, r, vmID, fipID
	}

	t.Run("unconfirmed_without_owned_keeps_foreign_fip_in_preview_and_execution", func(t *testing.T) {
		// 1. MCP targeted preview + execution.
		cloudMCP, rMCP, vmID, _ := setupWorld(t, false, true)
		prevTarget, _ := rMCP.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID})
		if !strings.Contains(prevTarget, "will be kept") || strings.Contains(prevTarget, "will be released") {
			t.Fatalf("MCP targeted destroy preview = %s, want keep (not release)", prevTarget)
		}
		// 2. MCP folder preview.
		prevFolder, _ := rMCP.handlers["destroy"](context.Background(), map[string]any{})
		if (!strings.Contains(prevFolder, `"action": "keep"`) && !strings.Contains(prevFolder, `"action":"keep"`)) ||
			strings.Contains(prevFolder, `"action": "release"`) || strings.Contains(prevFolder, `"action":"release"`) ||
			strings.Contains(prevFolder, "release floating IP") {
			t.Fatalf("MCP folder destroy preview = %s, want keep (not release)", prevFolder)
		}
		// 3. CLI folder dry-run preview.
		var cliDryBuf bytes.Buffer
		cliDryCtx := WithCaller(context.Background(), &Caller{
			DryRun:  true,
			Printer: output.NewWithWriter(&cliDryBuf, output.ModeText, false),
			Gate: func(_ context.Context, _ string, p *confirm.Preview) (bool, error) {
				if p == nil {
					return false, nil
				}
				joined := strings.Join(p.Lines, "\n")
				if !strings.Contains(joined, "keep floating IP") || strings.Contains(joined, "release floating IP") {
					t.Errorf("CLI folder destroy preview lines = %q, want keep floating IP (not release)", joined)
				}
				return false, nil
			},
		})
		if _, isErr := rMCP.handlers["destroy"](cliDryCtx, map[string]any{}); isErr {
			t.Fatalf("CLI folder dry-run failed: %s", cliDryBuf.String())
		}
		// 4. MCP targeted execution keeps foreign FIP (0 DeleteFloatingIP).
		delText, delErr := rMCP.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
		if delErr {
			t.Fatalf("MCP targeted destroy failed: %s", delText)
		}
		if got := countFIPDeletes(cloudMCP); got != 0 {
			t.Fatalf("MCP targeted destroy DeleteFloatingIP = %d, want 0 (calls=%v)", got, cloudMCP.callLog())
		}
		if !strings.Contains(delText, "kept:") {
			t.Fatalf("MCP targeted destroy answer did not report keeping foreign FIP: %s", delText)
		}

		// 5. CLI folder execution keeps foreign FIP (0 DeleteFloatingIP).
		cloudCLI, rCLI, _, _ := setupWorld(t, false, true)
		var cliBuf bytes.Buffer
		cliCtx := WithCaller(context.Background(), &Caller{
			Yes:     true,
			Printer: output.NewWithWriter(&cliBuf, output.ModeText, false),
			Gate:    func(context.Context, string, *confirm.Preview) (bool, error) { return true, nil },
		})
		if out, isErr := rCLI.handlers["destroy"](cliCtx, map[string]any{}); isErr {
			t.Fatalf("CLI folder destroy failed: %s (%s)", out, cliBuf.String())
		}
		if got := countFIPDeletes(cloudCLI); got != 0 {
			t.Fatalf("CLI folder destroy DeleteFloatingIP = %d, want 0 (calls=%v)", got, cloudCLI.callLog())
		}
	})

	for _, tc := range []struct {
		name        string
		unconfirmed bool
		action      string
		line        string
	}{
		{"owned_true_releases_fip_in_preview_and_execution", false, "release", "release floating IP"},
		{"owned_unconfirmed_rechecks_binding_before_release", true, "release_if_confirmed", "binding unconfirmed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// 1. MCP targeted preview + execution.
			cloudMCP, rMCP, vmID, _ := setupWorld(t, true, tc.unconfirmed)
			prevTarget, _ := rMCP.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID})
			if !strings.Contains(prevTarget, "will be released") || strings.Contains(prevTarget, "will be kept") {
				t.Fatalf("MCP targeted destroy preview (owned=true) = %s, want release", prevTarget)
			}
			// 2. MCP folder preview.
			prevFolder, _ := rMCP.handlers["destroy"](context.Background(), map[string]any{})
			if (!strings.Contains(prevFolder, `"action": "`+tc.action+`"`) && !strings.Contains(prevFolder, `"action":"`+tc.action+`"`)) ||
				strings.Contains(prevFolder, `"action": "keep"`) || strings.Contains(prevFolder, `"action":"keep"`) ||
				strings.Contains(prevFolder, "keep floating IP") {
				t.Fatalf("MCP folder destroy preview (owned=true) = %s, want release", prevFolder)
			}
			// 3. CLI folder dry-run preview.
			var cliDryBuf bytes.Buffer
			cliDryCtx := WithCaller(context.Background(), &Caller{
				DryRun:  true,
				Printer: output.NewWithWriter(&cliDryBuf, output.ModeText, false),
				Gate: func(_ context.Context, _ string, p *confirm.Preview) (bool, error) {
					if p == nil {
						return false, nil
					}
					joined := strings.Join(p.Lines, "\n")
					if !strings.Contains(joined, tc.line) || strings.Contains(joined, "keep floating IP") {
						t.Errorf("CLI folder destroy preview lines (owned=true) = %q, want release floating IP", joined)
					}
					return false, nil
				},
			})
			if _, isErr := rMCP.handlers["destroy"](cliDryCtx, map[string]any{}); isErr {
				t.Fatalf("CLI folder dry-run (owned=true) failed: %s", cliDryBuf.String())
			}
			// 4. MCP targeted execution releases FIP (1 DeleteFloatingIP).
			delText, delErr := rMCP.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
			if delErr {
				t.Fatalf("MCP targeted destroy (owned=true) failed: %s", delText)
			}
			if got := countFIPDeletes(cloudMCP); got != 1 {
				t.Fatalf("MCP targeted destroy (owned=true) DeleteFloatingIP = %d, want 1 (calls=%v)", got, cloudMCP.callLog())
			}

			// 5. CLI folder execution releases FIP (1 DeleteFloatingIP).
			cloudCLI, rCLI, _, _ := setupWorld(t, true, tc.unconfirmed)
			var cliBuf bytes.Buffer
			cliCtx := WithCaller(context.Background(), &Caller{
				Yes:     true,
				Printer: output.NewWithWriter(&cliBuf, output.ModeText, false),
				Gate:    func(context.Context, string, *confirm.Preview) (bool, error) { return true, nil },
			})
			if out, isErr := rCLI.handlers["destroy"](cliCtx, map[string]any{}); isErr {
				t.Fatalf("CLI folder destroy (owned=true) failed: %s (%s)", out, cliBuf.String())
			}
			if got := countFIPDeletes(cloudCLI); got != 1 {
				t.Fatalf("CLI folder destroy (owned=true) DeleteFloatingIP = %d, want 1 (calls=%v)", got, cloudCLI.callLog())
			}
		})
	}
}
