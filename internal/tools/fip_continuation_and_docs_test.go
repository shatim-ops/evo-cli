// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/compose"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/deployplan"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
	"github.com/shatim-ops/evo-cli/internal/verify"
)

// Legacy record over MCP: interface reports FIP ID, GetFloatingIP fails on
// first confirmed deploy -> discovered FIP ID is saved as unconfirmed candidate;
// after API recovery, retrying deploy creates 0 new floating IPs.
func TestMCPDeploy_LegacyRecordPreservesFIPIDAcrossFailureZeroCreate(t *testing.T) {
	faultToolsIsolate(t)
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })
	i18n.SetLang(i18n.EN)

	const (
		vmID    = "00000000-0000-4000-8000-00000000c101"
		fipID   = "00000000-0000-4000-8000-00000000f201"
		ifaceID = "00000000-0000-4000-8000-00000000e201"
		vmIP    = "203.0.113.201"
	)

	var recovered atomic.Bool
	cloud := &legacyMCPRecoveryCloud{
		faultCloud: &faultCloud{},
		vmID:       vmID,
		fipID:      fipID,
		ifaceID:    ifaceID,
		ip:         vmIP,
		recovered:  &recovered,
	}
	dir := t.TempDir()
	composePath := filepath.Join(dir, "docker-compose.yml")
	if err := os.WriteFile(composePath, []byte("services:\n  web:\n    image: nginx:alpine\n    ports:\n      - \"80:80\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	parsed, err := compose.Parse(composePath)
	if err != nil {
		t.Fatal(err)
	}
	sf := &state.File{Version: state.CurrentVersion}
	sf.UpsertDeployment(state.DeploymentRecord{
		ID:           vmID,
		VMID:         vmID,
		VMName:       "evo-web",
		VMIP:         vmIP,
		FloatingIPID: "",
		ProjectID:    faultProject,
		SSHUser:      "ubuntu",
		Status:       "running",
		ComposeHash:  "old-hash",
		DeployedHash: "old-hash",
		ComposePath:  composePath,
	})
	if err := state.Write(state.DefaultPath(dir), sf); err != nil {
		t.Fatal(err)
	}

	dep := &countingMCPDeployer{}
	r := New(func(map[string]any) (*engine.Engine, error) {
		var buf bytes.Buffer
		return &engine.Engine{
			Config: config.Config{
				ProjectID: faultProject, Region: faultZone, ImageID: faultImage,
				Flavor: "low-1-1", DiskSize: 10, ComposeFile: composePath,
				KeyID: "k", Secret: "fixture-secret",
			},
			Auth:      staticToken{},
			Cloud:     cloud,
			Deployer:  dep,
			Probe:     func(context.Context, string, []int, time.Duration) []verify.ProbeResult { return nil },
			Printer:   output.NewWithWriter(&buf, output.ModeText, false),
			StateDir:  dir,
			SSHKeyPEM: []byte("fake-key"),
			SSHPubKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest test@test",
			Timings:   faultToolsTimings(),
		}, nil
	})
	r.SetStateDir(dir)

	// Preview fails before recovery when GetFloatingIP fails on legacy record.
	prevText, prevErr := r.handlers["deploy"](context.Background(), map[string]any{})
	if !prevErr || !strings.Contains(prevText, string(clierrors.CodeAPIError)) {
		t.Fatalf("preview during FIP outage = (err=%t) %s, want API_ERROR", prevErr, prevText)
	}
	if cloud.createFIPs.Load() != 0 {
		t.Fatalf("preview created %d FIPs, want 0", cloud.createFIPs.Load())
	}

	// Simulate an approved update where GetFloatingIP fails after preview:
	recovered.Store(true)
	prevOK, _ := r.handlers["deploy"](context.Background(), map[string]any{})
	if answerStatus(prevOK) != "confirmation_required" {
		t.Fatalf("preview after recovery = %s, want confirmation_required", prevOK)
	}
	token := previewTokenOf(t, prevOK)

	// Outage hits right before confirmed deploy.
	recovered.Store(false)
	failText, failErr := r.handlers["deploy"](context.Background(), map[string]any{"confirmed": true, "preview_token": token})
	if !failErr || !strings.Contains(failText, string(clierrors.CodeAPIError)) {
		t.Fatalf("confirmed deploy during FIP outage = (err=%t) %s, want API_ERROR", failErr, failText)
	}
	if cloud.createFIPs.Load() != 0 {
		t.Fatalf("failed confirmed deploy created %d FIPs, want 0", cloud.createFIPs.Load())
	}
	midSF, err := state.Read(state.DefaultPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	mid := midSF.ActiveComposeDeployment()
	if mid == nil || mid.FloatingIPID != fipID || mid.VMIP != "" || !mid.FloatingIPUnconfirmed {
		t.Fatalf("state after confirmed failure = %+v, want FloatingIPID=%s VMIP=\"\" FloatingIPUnconfirmed=true", mid, fipID)
	}

	// API recovers -> preview must show creates: [], unchanged: false, and
	// confirmed deploy must succeed with 0 CreateFloatingIP POSTs.
	recovered.Store(true)
	prev2, _ := r.handlers["deploy"](context.Background(), map[string]any{})
	if answerStatus(prev2) != "confirmation_required" {
		t.Fatalf("second preview = %s, want confirmation_required", prev2)
	}
	var p2 map[string]any
	if err := json.Unmarshal([]byte(prev2), &p2); err != nil {
		t.Fatal(err)
	}
	if creates, _ := p2["creates"].([]any); len(creates) != 0 {
		t.Fatalf("second preview creates = %v, want empty [] (reusing discovered FIP)", creates)
	}
	if unchanged, _ := p2["unchanged"].(bool); unchanged {
		t.Fatalf("second preview must not report unchanged: %s", prev2)
	}
	token2 := previewTokenOf(t, prev2)
	okText, okErr := r.handlers["deploy"](context.Background(), map[string]any{"confirmed": true, "preview_token": token2})
	if okErr {
		t.Fatalf("recovered confirmed deploy failed: %s", okText)
	}
	if cloud.createFIPs.Load() != 0 {
		t.Fatalf("recovered deploy created %d FIPs, want 0", cloud.createFIPs.Load())
	}
	afterSF, err := state.Read(state.DefaultPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	after := afterSF.ActiveComposeDeployment()
	if after == nil || after.FloatingIPID != fipID || after.VMIP != vmIP || after.FloatingIPUnconfirmed || after.DeployedHash != parsed.Hash {
		t.Fatalf("final state = %+v, want FloatingIPID=%s VMIP=%s confirmed DeployedHash=%s", after, fipID, vmIP, parsed.Hash)
	}
}

type legacyMCPRecoveryCloud struct {
	*faultCloud
	vmID       string
	fipID      string
	ifaceID    string
	ip         string
	recovered  *atomic.Bool
	createFIPs atomic.Int32
}

func (c *legacyMCPRecoveryCloud) GetVM(context.Context, string) (*provision.VM, error) {
	return &provision.VM{ID: c.vmID, Name: "evo-web", Status: "running", PublicIP: c.ip}, nil
}

func (c *legacyMCPRecoveryCloud) GetVMDetail(context.Context, string) (*provision.VMDetail, error) {
	return &provision.VMDetail{
		ID:    c.vmID,
		Name:  "evo-web",
		State: "running",
		Interfaces: []provision.VMInterface{{
			ID:        c.ifaceID,
			Primary:   true,
			State:     "created",
			IPAddress: "10.0.0.21",
			FloatingIP: &provision.IfaceFloatingIP{
				ID:        c.fipID,
				IPAddress: c.ip,
				State:     "in_use",
			},
		}},
	}, nil
}

func (c *legacyMCPRecoveryCloud) GetFloatingIP(_ context.Context, id string) (*provision.FloatingIP, error) {
	if !c.recovered.Load() {
		return nil, clierrors.New(clierrors.CodeAPIError, "floating IP read failed", "")
	}
	return &provision.FloatingIP{
		ID:        id,
		IPAddress: c.ip,
		State:     "in_use",
		VM:        json.RawMessage(`{"id":"` + c.vmID + `"}`),
		Interface: json.RawMessage(`{"id":"` + c.ifaceID + `"}`),
	}, nil
}

func (c *legacyMCPRecoveryCloud) CreateFloatingIP(ctx context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	c.createFIPs.Add(1)
	return c.faultCloud.CreateFloatingIP(ctx, req)
}

func previewTokenOf(t *testing.T, raw string) string {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("parse preview JSON: %v\n%s", err, raw)
	}
	tok, _ := m["preview_token"].(string)
	if tok == "" {
		t.Fatalf("missing preview_token in %s", raw)
	}
	return tok
}

// Invalid IP addresses in provision must be rejected via netip.ParseAddr with
// API_ERROR and empty VMIP persisted in state.
func TestProvision_InvalidFIPAddressRejected(t *testing.T) {
	faultToolsIsolate(t)
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })
	i18n.SetLang(i18n.EN)

	const fipID = "00000000-0000-4000-8000-00000000f202"
	for _, badIP := range []string{"not-an-ip", "999.999.999.999", " \t "} {
		t.Run("bad_ip_"+strings.TrimSpace(badIP), func(t *testing.T) {
			cloud := &invalidIPProvisionCloud{
				faultCloud: &faultCloud{},
				fipID:      fipID,
				badIP:      badIP,
			}
			r, dir := faultToolsRegistryOver(t, cloud)
			text, isErr := withTestApproval(r.handlers["provision"])(context.Background(), map[string]any{
				"name":      "bad-ip-vm",
				"confirmed": true,
			})
			if !isErr || !strings.Contains(text, string(clierrors.CodeAPIError)) {
				t.Fatalf("provision(%q) = (err=%t) %s, want API_ERROR", badIP, isErr, text)
			}
			sf, err := state.Read(state.DefaultPath(dir))
			if err != nil {
				t.Fatal(err)
			}
			var rec *state.DeploymentRecord
			for i := range sf.Deployments {
				if sf.Deployments[i].VMName == "bad-ip-vm" {
					rec = &sf.Deployments[i]
					break
				}
			}
			if rec == nil || rec.VMIP != "" || !rec.FloatingIPUnconfirmed {
				t.Fatalf("state after invalid provision IP = %+v, want empty VMIP and FloatingIPUnconfirmed=true", rec)
			}
		})
	}
}

type invalidIPProvisionCloud struct {
	*faultCloud
	fipID string
	badIP string
}

func (c *invalidIPProvisionCloud) CreateFloatingIP(_ context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	return &provision.FloatingIP{
		ID:        c.fipID,
		Name:      req.Name,
		IPAddress: c.badIP,
		State:     "available",
	}, nil
}

func (c *invalidIPProvisionCloud) GetFloatingIP(context.Context, string) (*provision.FloatingIP, error) {
	return &provision.FloatingIP{
		ID:        c.fipID,
		IPAddress: c.badIP,
		State:     "in_use",
		VM:        json.RawMessage(`{"id":"` + faultID(0x11) + `"}`),
		Interface: json.RawMessage(`{"id":"` + faultID(0x50) + `"}`),
	}, nil
}

func (c *invalidIPProvisionCloud) GetVMDetail(ctx context.Context, id string) (*provision.VMDetail, error) {
	d, err := c.faultCloud.GetVMDetail(ctx, id)
	if err != nil || d == nil {
		return d, err
	}
	if len(d.Interfaces) > 0 {
		d.Interfaces[0].FloatingIP = &provision.IfaceFloatingIP{
			ID:        c.fipID,
			IPAddress: c.badIP,
			State:     "in_use",
		}
	}
	return d, nil
}

// Continuing an existing deploy_apply plan: if local state recorded expected
// VMIP, and BOTH cloud cards (GetVMDetail + GetFloatingIP) consistently report
// a different IP for the same FIP ID, deploy_apply must refuse with API_ERROR
// and 0 TCP 22 probes.
func TestDeployApply_ContinuationRejectsChangedVMIPWithSameFIPID(t *testing.T) {
	faultToolsIsolate(t)
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })
	i18n.SetLang(i18n.EN)

	prevDial := deployplan.DialSSH
	t.Cleanup(func() { deployplan.DialSSH = prevDial })
	var sshProbes atomic.Int32
	deployplan.DialSSH = func(context.Context, string, time.Duration) error {
		sshProbes.Add(1)
		return nil
	}

	const (
		vmID       = "00000000-0000-4000-8000-000000000011"
		ifaceID    = "00000000-0000-4000-8000-000000000050"
		fipID      = "00000000-0000-4000-8000-00000000f203"
		recordedIP = "203.0.113.10"
		changedIP  = "203.0.113.99"
	)

	base := &faultCloud{}
	cloud := &fipRetryCloud{
		faultCloud: base,
		mode:       "ok",
		ifaceFIPCard: &provision.IfaceFloatingIP{
			ID:        fipID,
			IPAddress: changedIP,
			State:     "in_use",
		},
		getFIPCard: &provision.FloatingIP{
			ID:        fipID,
			IPAddress: changedIP,
			State:     "in_use",
			VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
			Interface: json.RawMessage(`{"id":"` + ifaceID + `"}`),
		},
	}
	r, dir := faultToolsRegistryOver(t, cloud)

	// Seed existing VM in cloud and local state with recordedIP + fipID.
	if _, err := base.CreateVM(context.Background(), provision.CreateVMRequest{Name: "web", ProjectID: faultProject, AvailabilityZoneID: faultZone}); err != nil {
		t.Fatal(err)
	}
	plan := withOwnerSSHKey(faultPlan())
	plan.Network.FloatingIP = true
	if err := deployplan.Save(dir, plan); err != nil {
		t.Fatal(err)
	}
	sf := &state.File{Version: state.CurrentVersion}
	sf.UpsertDeployment(state.DeploymentRecord{
		ID:           vmID,
		VMID:         vmID,
		VMName:       plan.VM.Name,
		VMIP:         recordedIP,
		FloatingIPID: fipID,
		ProjectID:    faultProject,
		Status:       "running",
		Source:       state.SourceDeployApply,
		PlanID:       plan.PlanID,
	})
	if err := state.Write(state.DefaultPath(dir), sf); err != nil {
		t.Fatal(err)
	}

	text, isErr := r.handlers["deploy_apply"](context.Background(), map[string]any{
		"plan_id":   plan.PlanID,
		"vm_id":     vmID,
		"confirmed": true,
	})
	if !isErr || !strings.Contains(text, string(clierrors.CodeAPIError)) {
		t.Fatalf("deploy_apply continuation on changed VMIP = (err=%t) %s, want API_ERROR", isErr, text)
	}
	if sshProbes.Load() != 0 {
		t.Fatalf("expected 0 TCP 22 probes on changed VMIP, got %d", sshProbes.Load())
	}
}

// Destroy preview for a deploy_apply VM created without a floating IP
// (external_ip=false) that now has an external IP on the VM must not promise
// auto-release via release_ip=true for either release_ip=false or release_ip=true.
func TestDestroyPreview_DeployApplyWithoutFIPRuleDoesNotPromiseReleaseIP(t *testing.T) {
	faultToolsIsolate(t)
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	const (
		vmID   = "00000000-0000-4000-8000-000000000011"
		liveIP = "203.0.113.88"
	)

	for _, lang := range []string{i18n.EN, i18n.RU} {
		for _, releaseIP := range []bool{false, true} {
			name := lang
			if releaseIP {
				name += "/release_ip_true"
			} else {
				name += "/release_ip_false"
			}
			t.Run(name, func(t *testing.T) {
				i18n.SetLang(lang)
				base := &faultCloud{}
				vm, err := base.CreateVM(context.Background(), provision.CreateVMRequest{Name: "no-fip-vm", ProjectID: faultProject, AvailabilityZoneID: faultZone})
				if err != nil {
					t.Fatal(err)
				}
				cloud := &vmWithLiveIPCloud{faultCloud: base, vmID: vm.ID, ip: liveIP}

				r, dir := faultToolsRegistryOver(t, cloud)
				sf := &state.File{Version: state.CurrentVersion}
				sf.UpsertDeployment(state.DeploymentRecord{
					ID:        vm.ID,
					VMID:      vm.ID,
					VMName:    "no-fip-vm",
					ProjectID: faultProject,
					Status:    "running",
					Source:    state.SourceDeployApply,
				})
				if err := state.Write(state.DefaultPath(dir), sf); err != nil {
					t.Fatal(err)
				}

				text, _ := r.handlers["destroy"](context.Background(), map[string]any{
					"vm_id":      vm.ID,
					"release_ip": releaseIP,
				})
				var m map[string]any
				if err := json.Unmarshal([]byte(text), &m); err != nil {
					t.Fatalf("parse destroy preview: %v\n%s", err, text)
				}
				rule, _ := m["floating_ip_rule"].(string)
				if rule == "" {
					t.Fatalf("missing floating_ip_rule in %s", text)
				}
				if lang == i18n.EN {
					if strings.Contains(rule, "unless release_ip=true") {
						t.Errorf("EN floating_ip_rule falsely promises release via release_ip=true: %q", rule)
					}
					if !strings.Contains(rule, "does not release it automatically") {
						t.Errorf("EN floating_ip_rule should explain no auto-release: %q", rule)
					}
				} else {
					if strings.Contains(rule, "если не указан release_ip=true") {
						t.Errorf("RU floating_ip_rule falsely promises release via release_ip=true: %q", rule)
					}
					if !strings.Contains(rule, "не освобождает его автоматически") {
						t.Errorf("RU floating_ip_rule should explain no auto-release: %q", rule)
					}
				}
			})
		}
	}
}

type vmWithLiveIPCloud struct {
	*faultCloud
	vmID string
	ip   string
}

func (c *vmWithLiveIPCloud) GetVM(ctx context.Context, id string) (*provision.VM, error) {
	vm, err := c.faultCloud.GetVM(ctx, id)
	if err == nil && vm != nil && vm.ID == c.vmID {
		vm.FloatingIP = c.ip
		vm.PublicIP = c.ip
	}
	return vm, err
}

func (c *vmWithLiveIPCloud) ListVMsInProject(ctx context.Context, projectID string) ([]*provision.VM, error) {
	vms, err := c.faultCloud.ListVMsInProject(ctx, projectID)
	if err == nil {
		for _, vm := range vms {
			if vm.ID == c.vmID {
				vm.FloatingIP = c.ip
				vm.PublicIP = c.ip
			}
		}
	}
	return vms, err
}

// deploy_plan "next" hint must recommend "evo deploy apply <plan_id>" for CLI
// (in both EN and RU) and keep "deploy_apply" for MCP (in both EN and RU).
func TestDeployPlan_NextHintMatchesSurfaceInENAndRU(t *testing.T) {
	faultToolsIsolate(t)
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	for _, lang := range []string{i18n.EN, i18n.RU} {
		for _, isCLI := range []bool{true, false} {
			surf := "mcp"
			if isCLI {
				surf = "cli"
			}
			t.Run(lang+"/"+surf, func(t *testing.T) {
				i18n.SetLang(lang)
				r, _ := faultToolsRegistryOver(t, &faultCloud{})
				ctx := context.Background()
				if isCLI {
					ctx = WithCaller(ctx, &Caller{})
				}
				text, isErr := r.handlers["deploy_plan"](ctx, map[string]any{
					"product": "ubuntu",
					"name":    "plan-hint-vm",
				})
				if isErr {
					t.Fatalf("deploy_plan failed: %s", text)
				}
				var m map[string]any
				if err := json.Unmarshal([]byte(text), &m); err != nil {
					t.Fatalf("parse deploy_plan JSON: %v\n%s", err, text)
				}
				next, _ := m["next"].(string)
				if isCLI {
					if !strings.Contains(next, "evo deploy apply <plan_id>") {
						t.Errorf("%s CLI next = %q, want substring %q", lang, next, "evo deploy apply <plan_id>")
					}
					if strings.Contains(next, "call deploy_apply") {
						t.Errorf("%s CLI next leaked MCP instruction: %q", lang, next)
					}
				} else {
					if !strings.Contains(next, "deploy_apply") {
						t.Errorf("%s MCP next = %q, want deploy_apply", lang, next)
					}
					if strings.Contains(next, "evo deploy apply") {
						t.Errorf("%s MCP next leaked CLI command: %q", lang, next)
					}
				}
			})
		}
	}
}

// Running deployment with matching ComposeHash -> force=true fails on FIP ->
// subsequent MCP preview (force=false) must NOT report unchanged.
func TestMCPDeployPreview_FailedForceSameHashNotUnchanged(t *testing.T) {
	faultToolsIsolate(t)
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })
	i18n.SetLang(i18n.EN)

	const (
		vmID    = "00000000-0000-4000-8000-00000000c102"
		fipID   = "00000000-0000-4000-8000-00000000f204"
		ifaceID = "00000000-0000-4000-8000-00000000e204"
		vmIP    = "203.0.113.204"
	)

	var recovered atomic.Bool
	recovered.Store(true)
	cloud := &legacyMCPRecoveryCloud{
		faultCloud: &faultCloud{},
		vmID:       vmID,
		fipID:      fipID,
		ifaceID:    ifaceID,
		ip:         vmIP,
		recovered:  &recovered,
	}
	dir := t.TempDir()
	composePath := filepath.Join(dir, "docker-compose.yml")
	if err := os.WriteFile(composePath, []byte("services:\n  web:\n    image: nginx:alpine\n    ports:\n      - \"80:80\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	parsed, err := compose.Parse(composePath)
	if err != nil {
		t.Fatal(err)
	}
	sf := &state.File{Version: state.CurrentVersion}
	sf.UpsertDeployment(state.DeploymentRecord{
		ID:           vmID,
		VMID:         vmID,
		VMName:       "evo-web",
		VMIP:         vmIP,
		FloatingIPID: fipID,
		ProjectID:    faultProject,
		SSHUser:      "ubuntu",
		Status:       "running",
		ComposeHash:  parsed.Hash,
		DeployedHash: parsed.Hash,
		ComposePath:  composePath,
	})
	if err := state.Write(state.DefaultPath(dir), sf); err != nil {
		t.Fatal(err)
	}

	r := New(func(map[string]any) (*engine.Engine, error) {
		var buf bytes.Buffer
		return &engine.Engine{
			Config: config.Config{
				ProjectID: faultProject, Region: faultZone, ImageID: faultImage,
				Flavor: "low-1-1", DiskSize: 10, ComposeFile: composePath,
				KeyID: "k", Secret: "fixture-secret",
			},
			Auth:      staticToken{},
			Cloud:     cloud,
			Deployer:  &countingMCPDeployer{},
			Probe:     func(context.Context, string, []int, time.Duration) []verify.ProbeResult { return nil },
			Printer:   output.NewWithWriter(&buf, output.ModeText, false),
			StateDir:  dir,
			SSHKeyPEM: []byte("fake-key"),
			SSHPubKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest test@test",
			Timings:   faultToolsTimings(),
		}, nil
	})
	r.SetStateDir(dir)

	// Preview with force=true gives preview_token.
	forcePrev, _ := r.handlers["deploy"](context.Background(), map[string]any{"force": true})
	if answerStatus(forcePrev) != "confirmation_required" {
		t.Fatalf("force preview = %s, want confirmation_required", forcePrev)
	}
	tok := previewTokenOf(t, forcePrev)

	// Outage hits during confirmed force deploy.
	recovered.Store(false)
	failText, failErr := r.handlers["deploy"](context.Background(), map[string]any{"force": true, "confirmed": true, "preview_token": tok})
	if !failErr || !strings.Contains(failText, string(clierrors.CodeAPIError)) {
		t.Fatalf("failed force deploy = (err=%t) %s, want API_ERROR", failErr, failText)
	}

	// API recovers: plain MCP preview (force=false) must NOT report unchanged.
	recovered.Store(true)
	plainPrev, _ := r.handlers["deploy"](context.Background(), map[string]any{})
	var m map[string]any
	if err := json.Unmarshal([]byte(plainPrev), &m); err != nil {
		t.Fatalf("parse plain preview: %v\n%s", err, plainPrev)
	}
	if unchanged, _ := m["unchanged"].(bool); unchanged {
		t.Fatalf("plain MCP preview after failed force deploy falsely reported unchanged: %s", plainPrev)
	}
}

// Every MCP tool documented as `MCP `<name>“ in release documentation must
// exist in tools/list, and non-existent MCP tools such as `verify` must never
// be promised as MCP tools.
func TestDocs_DocumentedMCPToolsExistInRegistry(t *testing.T) {
	reg := New(nil)
	available := map[string]bool{}
	for _, tl := range reg.Tools() {
		available[tl.Name] = true
	}
	if available["verify"] {
		t.Fatal("unexpected MCP tool named verify in tools/list")
	}

	root := filepath.Join("..", "..")
	hintsEntry := filepath.Join(root, "changelog.d", "cli-error-language-and-vm-left-hints.md")
	docPaths := []string{
		filepath.Join(root, "README.md"),
		filepath.Join(root, "docs", "internal", "standalone", "DECISIONS.md"),
		filepath.Join(root, "docs", "RELEASING.md"),
		hintsEntry,
		filepath.Join(root, "docs", "release-notes", "v1.10.0.md"),
	}
	// Known MCP protocol status values that may appear as "MCP `<status>`" in
	// architecture decisions (not tool names).
	nonToolTokens := map[string]bool{
		"confirmation_required": true,
	}
	re := regexp.MustCompile("MCP `([a-z][a-z0-9_]*)`")
	for _, p := range docPaths {
		data, err := os.ReadFile(p)
		if p == hintsEntry && os.IsNotExist(err) {
			// After the fold check every MCP mention in this release only.
			p = filepath.Join(root, "CHANGELOG.md")
			data, err = os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			section := regexp.MustCompile(`(?ms)^## \[1\.10\.0\][^\n]*\n(.*?)(?:^## |\z)`).FindSubmatch(data)
			if section == nil {
				t.Fatalf("%s: missing [1.10.0] after folding %s", p, hintsEntry)
			}
			p += " [1.10.0]"
			data = section[1]
			// Unrelated MCP mentions must not mask a missing FIP migration.
			migration := regexp.MustCompile(`(?ms)^### Миграция\n(.*?)(?:^### |\z)`).FindSubmatch(data)
			fip := regexp.MustCompile("(?m)^- .*`evo verify`.*MCP `logs`.*\\(D107\\)")
			if migration == nil || !fip.Match(migration[1]) {
				t.Errorf("%s: missing D107 migration for CLI evo verify and MCP logs", p)
			}
		}
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
		matches := re.FindAllStringSubmatch(string(data), -1)
		if len(matches) == 0 {
			t.Errorf("no MCP tool mentions matched in %s", p)
		}
		for _, m := range matches {
			toolName := m[1]
			if nonToolTokens[toolName] {
				continue
			}
			if !available[toolName] {
				t.Errorf("%s documents non-existent MCP tool %q (not in tools/list)", p, toolName)
			}
		}
	}
}
