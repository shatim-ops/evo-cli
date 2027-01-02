// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/deployplan"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/stack"
	"github.com/shatim-ops/evo-cli/internal/state"
)

func faultPlan() *deployplan.Plan {
	return &deployplan.Plan{
		PlanID:    "plan-0123456789ab",
		ProjectID: faultProject,
		// When deploy_plan made it (Resolve): a VM made after it is the
		// plan's own (D73).
		CreatedAt: time.Now(),
		ExpiresAt: time.Now().Add(time.Hour),
		VM: deployplan.VMSpec{
			Name:   "web",
			Flavor: deployplan.FlavorSpec{ID: faultFlavor, Name: "low-1-1"},
			Image:  deployplan.RefSpec{ID: faultImage, Name: "ubuntu-22.04"},
			Zone:   deployplan.RefSpec{ID: faultZone, Name: "ru.AZ-1"},
			Disk:   deployplan.DiskSpec{SizeGB: 10, Type: "SSD"},
		},
		Network:    deployplan.NetworkSpec{SubnetID: faultSubnet, SecurityGroupID: faultSG, FloatingIP: true},
		SSH:        deployplan.SSHSpec{Login: "user1"},
		MetaFields: []string{"linux_password"},
	}
}

// withOwnerSSHKey sets an explicit verified caller SSH key on plan so
// deploy_apply tests that check behavior after the access gate do not rely on
// local password-file storage, which is unsupported on Windows.
func withOwnerSSHKey(plan *deployplan.Plan) *deployplan.Plan {
	plan.PublicKey = provisionOwnerKey
	plan.CallerSSHKey = true
	plan.MetaSchemaVerified = true
	plan.SSHKeyFields = []string{"public_key"}
	plan.SSHKeyFingerprint = deployplan.KeyFingerprint(provisionOwnerKey)
	if plan.MetaStatic == nil {
		plan.MetaStatic = map[string]string{}
	}
	plan.MetaStatic["public_key"] = provisionOwnerKey
	return plan
}

func faultToolsIsolate(t *testing.T) {
	t.Helper()
	t.Setenv("CLOUDRU_CONFIG_DIR", filepath.Join(t.TempDir(), "evo"))
	// The home on every OS: USERPROFILE is the home of Windows
	// (os.UserHomeDir), and a stack job a call plans goes there (#2458).
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	for _, k := range []string{
		"CLOUDRU_KEY_ID", "CLOUDRU_SECRET", "CLOUDRU_KEY_SECRET", "CLOUDRU_PROJECT_ID",
		"CLOUDRU_API_KEY", "EVOLUTION_PROJECT_ID", "MCP_BEARER_TOKEN", "NO_COLOR", "EVO_LANG",
	} {
		t.Setenv(k, "")
	}
}

func faultToolsTimings() engine.Timings {
	return engine.Timings{
		VMPollInterval:        time.Millisecond,
		VMPollTimeout:         40 * time.Millisecond,
		VMProgressInterval:    time.Hour,
		IfacePollInterval:     time.Millisecond,
		FIPRetryInterval:      time.Millisecond,
		FIPLookupInterval:     time.Millisecond,
		FIPPollInterval:       time.Millisecond,
		FIPSettleTimeout:      20 * time.Millisecond,
		SSHRetryInterval:      time.Millisecond,
		SettleDelay:           time.Millisecond,
		VerifyTimeout:         time.Millisecond,
		DockerPollInterval:    time.Millisecond,
		DockerWaitTimeout:     25 * time.Millisecond,
		DestroyPollInterval:   time.Millisecond,
		DestroyPollTimeout:    40 * time.Millisecond,
		DeletableWaitTimeout:  25 * time.Millisecond,
		DeletablePollInterval: time.Millisecond,
		StatusRefreshTimeout:  20 * time.Millisecond,
	}
}

func faultToolsRegistry(t *testing.T, cloud *faultCloud) (*Registry, string) {
	t.Helper()
	return faultToolsRegistryOver(t, cloud)
}

// faultToolsRegistryOver is faultToolsRegistry over a cloud that wraps the
// fake: one that carries an API the fake does not (backupCloud).
func faultToolsRegistryOver(t *testing.T, cloud provision.CloudAPI) (*Registry, string) {
	t.Helper()
	faultToolsIsolate(t)
	dir := t.TempDir()
	r := New(func(map[string]any) (*engine.Engine, error) {
		var buf bytes.Buffer
		return &engine.Engine{
			Config: config.Config{
				ProjectID: faultProject,
				Region:    faultZone,
				ImageID:   faultImage,
				Flavor:    "low-1-1",
				DiskSize:  10,
				KeyID:     "k",
				Secret:    "fixture-fault-secret",
			},
			Auth:      staticToken{},
			Cloud:     cloud,
			Printer:   output.NewWithWriter(&buf, output.ModeText, false),
			StateDir:  dir,
			SSHKeyPEM: []byte("fake-key"),
			SSHPubKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest test@test",
			Timings:   faultToolsTimings(),
		}, nil
	})
	r.SetStateDir(dir)
	return r, dir
}

func faultJSON(t *testing.T, text string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(text), &m); err != nil {
		t.Fatalf("json: %v\n%s", err, text)
	}
	return m
}

func TestFault_Provision_HappyThenDestroy(t *testing.T) {
	cloud := &faultCloud{}
	r, dir := faultToolsRegistry(t, cloud)
	text, isErr := withTestApproval(r.handlers["provision"])(context.Background(), map[string]any{"name": "web", "confirmed": true})
	if isErr {
		t.Fatalf("provision: %s\nlog=%v", text, cloud.callLog())
	}
	m := faultJSON(t, text)
	id, _ := m["vm_id"].(string)
	if id == "" || len(cloud.liveVMs()) != 1 || len(cloud.liveFIPs()) != 1 {
		t.Fatalf("answer %s vms=%d fips=%d", text, len(cloud.liveVMs()), len(cloud.liveFIPs()))
	}
	if !strings.Contains(text, id) {
		t.Fatalf("answer omits %s", id)
	}
	sf, err := state.Read(state.DefaultPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	active := sf.ActiveDeployment()
	if active == nil || active.VMID != id || active.FloatingIPID == "" {
		t.Fatalf("state %+v", active)
	}
	dtext, dErr := r.handlers["destroy"](context.Background(), map[string]any{"confirmed": true, "vm_id": id})
	if dErr {
		t.Fatalf("destroy: %s", dtext)
	}
	if len(cloud.liveVMs()) != 0 || len(cloud.liveFIPs()) != 0 {
		t.Fatalf("left vms=%v fips=%v", cloud.liveVMs(), cloud.liveFIPs())
	}
}

type foreignBootFIPProvisionCloud struct {
	*faultCloud
	foreignVM  string
	deleteFIPs int
}

func (c *foreignBootFIPProvisionCloud) GetFloatingIP(ctx context.Context, id string) (*provision.FloatingIP, error) {
	f, err := c.faultCloud.GetFloatingIP(ctx, id)
	if err != nil || f == nil {
		return f, err
	}
	cp := *f
	cp.State = "in_use"
	cp.VM = json.RawMessage(`{"id":"` + c.foreignVM + `"}`)
	cp.Interface = nil
	return &cp, nil
}

func (c *foreignBootFIPProvisionCloud) DeleteFloatingIP(ctx context.Context, id, projectID string) error {
	c.deleteFIPs++
	return c.faultCloud.DeleteFloatingIP(ctx, id, projectID)
}

type budgetExhaustedBootFIPProvisionCloud struct {
	readDeadlines []time.Time
	*faultCloud
	inDestroy   bool
	destroyGets int
	deleteFIPs  int
	createVMs   int
	createFIPs  int
}

func (c *budgetExhaustedBootFIPProvisionCloud) CreateVM(ctx context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
	c.createVMs++
	return c.faultCloud.CreateVM(ctx, req)
}

func (c *budgetExhaustedBootFIPProvisionCloud) CreateFloatingIP(ctx context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	c.createFIPs++
	return c.faultCloud.CreateFloatingIP(ctx, req)
}

func (c *budgetExhaustedBootFIPProvisionCloud) GetFloatingIP(ctx context.Context, id string) (*provision.FloatingIP, error) {
	if c.inDestroy {
		c.destroyGets++
		f, err := c.faultCloud.GetFloatingIP(ctx, id)
		if err != nil || f == nil {
			return f, err
		}
		cp := *f
		cp.State = "available"
		cp.VM = nil
		cp.Interface = nil
		return &cp, nil
	}
	deadline, _ := ctx.Deadline()
	c.readDeadlines = append(c.readDeadlines, deadline)
	<-ctx.Done()
	return nil, ctx.Err()
}

func (c *budgetExhaustedBootFIPProvisionCloud) DeleteFloatingIP(ctx context.Context, id, projectID string) error {
	c.deleteFIPs++
	return c.faultCloud.DeleteFloatingIP(ctx, id, projectID)
}

func TestFault_Provision_ForeignBootFIPMarksUnconfirmedAndBlocksFirstDestroy(t *testing.T) {
	base := &faultCloud{}
	cloud := &foreignBootFIPProvisionCloud{
		faultCloud: base,
		foreignVM:  "00000000-0000-4000-8000-00000000b999",
	}
	r, dir := faultToolsRegistryOver(t, cloud)

	text, isErr := withTestApproval(r.handlers["provision"])(context.Background(), map[string]any{"name": "web", "confirmed": true})
	if !isErr {
		t.Fatalf("provision succeeded unexpectedly with foreign boot FIP: %s", text)
	}
	m := faultJSON(t, text)
	if m["status"] != "partial" {
		t.Fatalf("provision answer = %s, want status=partial", text)
	}
	id, _ := m["vm_id"].(string)
	if id == "" {
		t.Fatalf("provision answer missing vm_id: %s", text)
	}

	sf, err := state.Read(state.DefaultPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	active := sf.FindDeployment(id)
	if active == nil || active.VMIP != "" || active.FloatingIPID == "" || !active.FloatingIPUnconfirmed {
		t.Fatalf("state after failed provision FIP check = %+v, want VMIP=\"\", non-empty FloatingIPID, FloatingIPUnconfirmed=true", active)
	}
	fipID := active.FloatingIPID

	dtext, _ := r.handlers["destroy"](context.Background(), map[string]any{"confirmed": true, "vm_id": id})
	if cloud.deleteFIPs != 0 {
		t.Fatalf("first destroy sent %d DELETE FIP calls, want 0 (answer=%s)", cloud.deleteFIPs, dtext)
	}
	sfAfter, err := state.Read(state.DefaultPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	kept := sfAfter.FindDeployment(id)
	if kept == nil || kept.FloatingIPID != fipID || !kept.FloatingIPUnconfirmed {
		t.Fatalf("state after first destroy = %+v, want preserved receipt with FloatingIPID=%s FloatingIPUnconfirmed=true (answer=%s)", kept, fipID, dtext)
	}

	t.Run("budget_exhausted_on_get_preserves_unconfirmed_across_repeat_and_blocks_destroy", func(t *testing.T) {
		bCloud := &budgetExhaustedBootFIPProvisionCloud{faultCloud: &faultCloud{}}
		br, bdir := faultToolsRegistryOver(t, bCloud)
		br.SetCallBudget(500 * time.Millisecond)

		text1, isErr1 := withTestApproval(br.handlers["provision"])(context.Background(), map[string]any{"name": "web", "confirmed": true})
		if isErr1 {
			t.Fatalf("initial budgeted provision failed: %s", text1)
		}
		m1 := faultJSON(t, text1)
		if m1["status"] != "creating" {
			t.Fatalf("initial budgeted provision = %s, want status=creating", text1)
		}
		vmID, _ := m1["vm_id"].(string)
		if vmID == "" {
			t.Fatalf("initial budgeted provision missing vm_id: %s", text1)
		}
		sf1, err := state.Read(state.DefaultPath(bdir))
		if err != nil {
			t.Fatal(err)
		}
		rec1 := sf1.FindDeployment(vmID)
		if rec1 == nil || !rec1.FloatingIPUnconfirmed || rec1.VMIP != "" || rec1.FloatingIPID == "" {
			t.Fatalf("state after cutShort = %+v, want FloatingIPUnconfirmed=true VMIP=\"\" non-empty FloatingIPID", rec1)
		}
		wantFIPID := rec1.FloatingIPID

		// Repeat provision with the same VM (via next_args): budget expires again,
		// no second VM/FIP is created, and FloatingIPUnconfirmed stays true.
		nextArgs, _ := m1["next_args"].(map[string]any)
		if nextArgs == nil {
			nextArgs = map[string]any{"name": "web", "vm_id": vmID, "confirmed": true}
		}
		initialReads := len(bCloud.readDeadlines)
		ctx := br.withCallStart(t.Context())
		until := ctx.Value(callUntilKey{}).(time.Time)
		text2, isErr2 := withTestApproval(br.handlers["provision"])(ctx, nextArgs)
		if initialReads == 0 || len(bCloud.readDeadlines) <= initialReads {
			t.Fatalf("no floating IP check: %d initial, %d total", initialReads, len(bCloud.readDeadlines))
		}
		for _, d := range bCloud.readDeadlines[initialReads:] {
			if d.IsZero() || d.After(until) {
				t.Errorf("repeated floating IP read deadline %v, call ends %v", d, until)
			}
		}
		if isErr2 {
			t.Fatalf("repeat budgeted provision failed: %s", text2)
		}
		m2 := faultJSON(t, text2)
		if m2["status"] != "creating" || m2["vm_id"] != vmID {
			t.Fatalf("repeat budgeted provision = %s, want status=creating vm_id=%s", text2, vmID)
		}
		if bCloud.createVMs != 1 || bCloud.createFIPs != 1 {
			t.Fatalf("repeat budgeted provision creates = (vms:%d fips:%d), want (1, 1)", bCloud.createVMs, bCloud.createFIPs)
		}
		sf2, err := state.Read(state.DefaultPath(bdir))
		if err != nil {
			t.Fatal(err)
		}
		rec2 := sf2.FindDeployment(vmID)
		if rec2 == nil || !rec2.FloatingIPUnconfirmed || rec2.VMIP != "" || rec2.FloatingIPID != wantFIPID {
			t.Fatalf("state after repeat cutShort = %+v, want FloatingIPUnconfirmed=true VMIP=\"\" FloatingIPID=%s", rec2, wantFIPID)
		}

		// First destroy: FIP transitions to available after VM delete -> 0 DELETE FIP.
		bCloud.inDestroy = true
		dText, _ := br.handlers["destroy"](context.Background(), map[string]any{"confirmed": true, "vm_id": vmID})
		if bCloud.destroyGets < 1 {
			t.Fatalf("first destroy expected control GET >= 1, got %d (answer=%s)", bCloud.destroyGets, dText)
		}
		if bCloud.deleteFIPs != 0 {
			t.Fatalf("first destroy after cutShort sent %d DELETE FIP calls, want 0 (answer=%s)", bCloud.deleteFIPs, dText)
		}
		sf3, err := state.Read(state.DefaultPath(bdir))
		if err != nil {
			t.Fatal(err)
		}
		rec3 := sf3.FindDeployment(vmID)
		if rec3 == nil || rec3.FloatingIPID != wantFIPID || !rec3.FloatingIPUnconfirmed || rec3.VMIP != "" {
			t.Fatalf("state after first destroy = %+v, want preserved receipt FloatingIPID=%s FloatingIPUnconfirmed=true VMIP=\"\" (answer=%s)", rec3, wantFIPID, dText)
		}
	})
}

func TestFault_Provision_LostCreateIsRecorded(t *testing.T) {
	cloud := &faultCloud{}
	r, dir := faultToolsRegistry(t, cloud)
	cloud.failNth("CreateVM", 1, faultLost)
	text, isErr := withTestApproval(r.handlers["provision"])(context.Background(), map[string]any{"name": "web", "confirmed": true})
	if !isErr {
		t.Fatalf("lost create succeeded: %s", text)
	}
	if len(cloud.liveVMs()) != 1 {
		t.Fatalf("vms=%v text=%s", cloud.liveVMs(), text)
	}
	id := cloud.liveVMs()[0].ID
	if !strings.Contains(text, id) {
		t.Fatalf("answer does not name %s: %s", id, text)
	}
	sf, err := state.Read(state.DefaultPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	if sf.ActiveDeployment() == nil || sf.ActiveDeployment().VMID != id {
		t.Fatalf("state %+v", sf.Deployments)
	}
	cloud.disarm()
	text2, isErr2 := withTestApproval(r.handlers["provision"])(context.Background(), map[string]any{"name": "web", "confirmed": true})
	if len(cloud.liveVMs()) != 1 || len(cloud.liveFIPs()) != 1 {
		t.Fatalf("retry left vms=%d fips=%d\nfirst=%s\nsecond=%s err=%v", len(cloud.liveVMs()), len(cloud.liveFIPs()), text, text2, isErr2)
	}
}

func TestFault_Provision_RejectReleasesBootFIP(t *testing.T) {
	cloud := &faultCloud{}
	r, _ := faultToolsRegistry(t, cloud)
	cloud.failNth("CreateVM", 1, faultReject)
	text, isErr := withTestApproval(r.handlers["provision"])(context.Background(), map[string]any{"name": "web", "confirmed": true})
	if !isErr || len(cloud.liveVMs()) != 0 || len(cloud.liveFIPs()) != 0 {
		t.Fatalf("err=%v vms=%v fips=%v text=%s", isErr, cloud.liveVMs(), cloud.liveFIPs(), text)
	}
}

func TestFault_Provision_Release500NamesFIP(t *testing.T) {
	cloud := &faultCloud{}
	r, _ := faultToolsRegistry(t, cloud)
	cloud.failNth("CreateVM", 1, faultReject)
	cloud.deleteFIP = 500
	text, isErr := withTestApproval(r.handlers["provision"])(context.Background(), map[string]any{"name": "web", "confirmed": true})
	if !isErr || len(cloud.liveFIPs()) != 1 {
		t.Fatalf("err=%v fips=%v text=%s", isErr, cloud.liveFIPs(), text)
	}
	id := cloud.liveFIPs()[0].ID
	if !strings.Contains(text, id) {
		t.Fatalf("MCP answer does not name floating IP %s: %s", id, text)
	}
}

func TestFault_DeployApply_RetryReusesFIP(t *testing.T) {
	faultToolsIsolate(t)
	prev := deployplan.SSHPortWait
	deployplan.SSHPortWait = time.Millisecond
	t.Cleanup(func() { deployplan.SSHPortWait = prev })
	cloud := &faultCloud{}
	plan := faultPlan()
	if _, err := deployplan.ApplyWithOptions(context.Background(), cloud, plan, 50*time.Millisecond, time.Time{}, nil, deployplan.ApplyOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := deployplan.ApplyWithOptions(context.Background(), cloud, plan, 50*time.Millisecond, time.Time{}, nil, deployplan.ApplyOptions{}); err != nil {
		t.Fatal(err)
	}
	if len(cloud.liveVMs()) != 1 || len(cloud.liveFIPs()) != 1 {
		t.Fatalf("sequential retry vms=%d fips=%d", len(cloud.liveVMs()), len(cloud.liveFIPs()))
	}
}

func TestFault_DeployApply_PlanDeleted(t *testing.T) {
	cloud := &faultCloud{noDial: true}
	r, _ := faultToolsRegistry(t, cloud)
	text, isErr := r.handlers["deploy_apply"](context.Background(), map[string]any{
		"plan_id": "plan-0123456789ab", "confirmed": true,
	})
	if !isErr {
		t.Fatalf("missing plan succeeded: %s", text)
	}
	if len(cloud.liveVMs()) != 0 || len(cloud.liveFIPs()) != 0 {
		t.Fatalf("missing plan created vms=%v fips=%v", cloud.liveVMs(), cloud.liveFIPs())
	}
	if !strings.Contains(text, "plan-0123456789ab") {
		t.Fatalf("answer: %s", text)
	}
}

func TestFault_Stack_PartialDoesNotCreateSecondVM(t *testing.T) {
	base := &faultCloud{}
	cloud := &foreignBootFIPProvisionCloud{
		faultCloud: base,
		foreignVM:  "00000000-0000-4000-8000-00000000b999",
	}
	r, _ := faultToolsRegistryOver(t, cloud)
	job := &stack.Job{
		ID:      "stk-aabbccddee",
		Status:  "running",
		Outputs: map[string]string{},
		Steps: []*stack.Step{{
			Key:    "vm",
			Tool:   "provision",
			Status: "pending",
			Args:   map[string]any{"name": "web", "confirmed": true},
		}},
	}
	r.advance(context.Background(), job)
	if job.Status != "error" || job.Steps[0].ResourceID == "" {
		t.Fatalf("after partial: status=%s step=%+v", job.Status, job.Steps[0])
	}
	vms, fips := cloud.creates()
	r.advance(context.Background(), job)
	if v2, f2 := cloud.creates(); v2 != vms || f2 != fips {
		t.Fatalf("second crank created vm %d→%d fip %d→%d step=%+v", vms, v2, fips, f2, job.Steps[0])
	}
	if len(cloud.liveVMs()) != 1 {
		t.Fatalf("vms=%v", cloud.liveVMs())
	}
}

func TestFault_Stack_TakenByNameErrorAndDeleting(t *testing.T) {
	faultToolsIsolate(t)
	r := New(func(map[string]any) (*engine.Engine, error) { return nil, nil })
	r.SetStateDir(t.TempDir())
	for _, status := range []string{"ERROR", "DELETING", "error_creating"} {
		r.handlers["vm_list"] = func(context.Context, map[string]any) (string, bool) {
			return toJSON(map[string]any{"vms": []any{
				map[string]any{"name": "web", "id": faultID(1), "status": status},
			}}), false
		}
		id, err := r.takenByName(context.Background(), &stack.Step{
			Tool: "provision", Args: map[string]any{"name": "web"},
		})
		if err != nil || id != faultID(1) {
			t.Fatalf("status %s: id=%q err=%v", status, id, err)
		}
	}
	r.handlers["vm_list"] = func(context.Context, map[string]any) (string, bool) {
		return toJSON(map[string]any{"vms": []any{
			map[string]any{"name": "web", "id": faultID(1), "status": "DELETED"},
			map[string]any{"name": "web", "id": faultID(2), "status": "ERASED"},
		}}), false
	}
	id, err := r.takenByName(context.Background(), &stack.Step{
		Tool: "provision", Args: map[string]any{"name": "web"},
	})
	if err != nil || id != "" {
		t.Fatalf("DELETED/ERASED counted as taken: %q %v", id, err)
	}
}
