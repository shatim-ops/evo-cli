// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/deployplan"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

type cliFIPConsistencyErrEnv struct {
	Error struct {
		Code    int            `json:"code"`
		Reason  string         `json:"reason"`
		Message string         `json:"message"`
		Hint    string         `json:"hint"`
		Details map[string]any `json:"details"`
	} `json:"error"`
}

func parseLastJSONLine(t *testing.T, raw string) cliFIPConsistencyErrEnv {
	t.Helper()
	trimmed := strings.TrimSpace(raw)
	lines := strings.Split(trimmed, "\n")
	var env cliFIPConsistencyErrEnv
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &env); err != nil {
		t.Fatalf("unmarshal JSON envelope: %v\nraw=%s", err, raw)
	}
	return env
}

func makeCLIDeployPlan(t *testing.T, dir, planID, vmName string, publicIP bool, ports []int) *deployplan.Plan {
	t.Helper()
	ownerKey, err := deployplan.ParseOwnerPublicKey("ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl test@example")
	if err != nil {
		t.Fatal(err)
	}
	p := &deployplan.Plan{
		PlanID:             planID,
		CreatedAt:          time.Now().Add(-time.Minute),
		ExpiresAt:          time.Now().Add(time.Hour),
		ProjectID:          pvProject,
		Product:            "app",
		PublicKey:          ownerKey,
		CallerSSHKey:       true,
		MetaSchemaVerified: true,
		MetaFields:         []string{"public_key"},
		SSHKeyFields:       []string{"public_key"},
		SSHKeyFingerprint:  deployplan.KeyFingerprint(ownerKey),
		MetaStatic:         map[string]string{"public_key": ownerKey},
		VM: deployplan.VMSpec{
			Name:   vmName,
			Flavor: deployplan.FlavorSpec{ID: pvFlavor, Name: "lowcost10-1-1", VCPUs: 1, RAMGB: 1},
			Image:  deployplan.RefSpec{ID: pvImage, Name: "Ubuntu-24.04"},
			Zone:   deployplan.RefSpec{ID: pvZone, Name: "ru.AZ-1"},
			Disk:   deployplan.DiskSpec{SizeGB: 10, Type: "SSD"},
		},
		Network: deployplan.NetworkSpec{
			SubnetID:        "00000000-0000-4000-8000-000000000051",
			SecurityGroupID: "00000000-0000-4000-8000-000000000052",
			FloatingIP:      publicIP,
		},
		Ports: ports,
		SSH:   deployplan.SSHSpec{Login: "user1"},
	}
	if err := deployplan.Save(dir, p); err != nil {
		t.Fatal(err)
	}
	return p
}

type cliFIPConsistencyCloud struct {
	provision.CloudAPI
	mode          string // "late_ambig", "iface_vm_conflict", "vm_iface_missing_conflict", "vm_iface_missing_get_only", "dup_contradictory", "dup_contradictory_attached_first", "clean_free"
	vmID          string
	vmName        string
	ifaceID       string
	recordedFIPID string
	fipName       string
	fipIP         string
	listCalls     atomic.Int32
	vmCreates     atomic.Int32
	fipCreates    atomic.Int32
	fipAttaches   atomic.Int32
	sgAdds        atomic.Int32
	attached      atomic.Bool
}

func (c *cliFIPConsistencyCloud) CreateVM(ctx context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
	c.vmCreates.Add(1)
	return c.CloudAPI.CreateVM(ctx, req)
}

func (c *cliFIPConsistencyCloud) ListVMsInProject(context.Context, string) ([]*provision.VM, error) {
	return []*provision.VM{{ID: c.vmID, Name: c.vmName, Status: "active", CreatedAt: time.Now().Add(-time.Minute)}}, nil
}

func (c *cliFIPConsistencyCloud) GetVM(_ context.Context, id string) (*provision.VM, error) {
	if id == c.vmID {
		return &provision.VM{ID: c.vmID, Name: c.vmName, Status: "active", CreatedAt: time.Now().Add(-time.Minute)}, nil
	}
	return nil, clerrors.New(clerrors.CodeVMNotFound, "not found", "")
}

func (c *cliFIPConsistencyCloud) GetVMDetail(_ context.Context, id string) (*provision.VMDetail, error) {
	iface := provision.VMInterface{ID: c.ifaceID, Primary: true, Type: "regular", State: "created"}
	if c.attached.Load() {
		iface.FloatingIP = &provision.IfaceFloatingIP{
			ID:        c.recordedFIPID,
			Name:      c.fipName,
			IPAddress: c.fipIP,
			State:     "in_use",
		}
	}
	return &provision.VMDetail{ID: id, State: "active", Interfaces: []provision.VMInterface{iface}}, nil
}

func (c *cliFIPConsistencyCloud) GetFloatingIP(_ context.Context, id string) (*provision.FloatingIP, error) {
	if id != c.recordedFIPID {
		return nil, clerrors.New(clerrors.CodeNotFound, "not found", "")
	}
	switch c.mode {
	case "iface_vm_conflict":
		return &provision.FloatingIP{
			ID:        c.recordedFIPID,
			Name:      c.fipName,
			IPAddress: c.fipIP,
			State:     "in_use",
			Interface: json.RawMessage(`{"id":"` + c.ifaceID + `"}`),
			VM:        json.RawMessage(`{"id":"00000000-0000-4000-8000-000000000999"}`),
		}, nil
	case "vm_iface_missing_conflict", "vm_iface_missing_get_only":
		return &provision.FloatingIP{
			ID:        c.recordedFIPID,
			Name:      c.fipName,
			IPAddress: c.fipIP,
			State:     "in_use",
			VM:        json.RawMessage(`{"id":"` + c.vmID + `"}`),
			Interface: json.RawMessage(`{"id":"00000000-0000-4000-8000-000000000998"}`),
		}, nil
	case "clean_free":
		if c.attached.Load() {
			return &provision.FloatingIP{
				ID:        c.recordedFIPID,
				Name:      c.fipName,
				IPAddress: c.fipIP,
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + c.vmID + `"}`),
			}, nil
		}
		return &provision.FloatingIP{ID: c.recordedFIPID, Name: c.fipName, IPAddress: c.fipIP, State: "available"}, nil
	default:
		return &provision.FloatingIP{ID: c.recordedFIPID, Name: c.fipName, IPAddress: c.fipIP, State: "available"}, nil
	}
}

func (c *cliFIPConsistencyCloud) ListFloatingIPs(ctx context.Context, _ string) ([]*provision.FloatingIP, error) {
	n := c.listCalls.Add(1)
	switch c.mode {
	case "late_ambig":
		// Calls 1-3: preview + confirmed preview + preflight see clean free FIP.
		// Call 4+: ensureFloatingIP sees 2 distinct FIPs bound to target interface.
		if n <= 3 {
			return []*provision.FloatingIP{{ID: c.recordedFIPID, Name: c.fipName, IPAddress: c.fipIP, State: "available"}}, nil
		}
		return []*provision.FloatingIP{
			{ID: c.recordedFIPID, Name: c.fipName, IPAddress: c.fipIP, State: "available"},
			{ID: "00000000-0000-4000-8000-000000000811", Name: "iface-fip-1", IPAddress: "203.0.113.211", State: "in_use", Interface: json.RawMessage(`{"id":"` + c.ifaceID + `"}`)},
			{ID: "00000000-0000-4000-8000-000000000812", Name: "iface-fip-2", IPAddress: "203.0.113.212", State: "in_use", Interface: json.RawMessage(`{"id":"` + c.ifaceID + `"}`)},
		}, nil
	case "iface_vm_conflict":
		return []*provision.FloatingIP{{
			ID:        c.recordedFIPID,
			Name:      c.fipName,
			IPAddress: c.fipIP,
			State:     "in_use",
			Interface: json.RawMessage(`{"id":"` + c.ifaceID + `"}`),
			VM:        json.RawMessage(`{"id":"00000000-0000-4000-8000-000000000999"}`),
		}}, nil
	case "vm_iface_missing_conflict":
		return []*provision.FloatingIP{{
			ID:        c.recordedFIPID,
			Name:      c.fipName,
			IPAddress: c.fipIP,
			State:     "in_use",
			VM:        json.RawMessage(`{"id":"` + c.vmID + `"}`),
			Interface: json.RawMessage(`{"id":"00000000-0000-4000-8000-000000000998"}`),
		}}, nil
	case "vm_iface_missing_get_only":
		return nil, nil
	case "dup_contradictory":
		return []*provision.FloatingIP{
			{ID: c.recordedFIPID, Name: c.fipName, IPAddress: c.fipIP, State: "available"},
			{ID: c.recordedFIPID, Name: c.fipName, IPAddress: c.fipIP, State: "in_use", VM: json.RawMessage(`{"id":"00000000-0000-4000-8000-000000000999"}`)},
		}, nil
	case "dup_contradictory_attached_first":
		return []*provision.FloatingIP{
			{ID: c.recordedFIPID, Name: c.fipName, IPAddress: c.fipIP, State: "in_use", VM: json.RawMessage(`{"id":"00000000-0000-4000-8000-000000000999"}`)},
			{ID: c.recordedFIPID, Name: c.fipName, IPAddress: c.fipIP, State: "available"},
		}, nil
	case "clean_free":
		f, _ := c.GetFloatingIP(ctx, c.recordedFIPID)
		return []*provision.FloatingIP{f}, nil
	default:
		return nil, nil
	}
}

func (c *cliFIPConsistencyCloud) CreateFloatingIP(ctx context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	c.fipCreates.Add(1)
	return c.CloudAPI.CreateFloatingIP(ctx, req)
}

func (c *cliFIPConsistencyCloud) AttachFloatingIP(_ context.Context, fipID, _, _, _ string) (*provision.FloatingIP, error) {
	c.fipAttaches.Add(1)
	c.attached.Store(true)
	return &provision.FloatingIP{
		ID:        fipID,
		Name:      c.fipName,
		IPAddress: c.fipIP,
		State:     "in_use",
		VM:        json.RawMessage(`{"id":"` + c.vmID + `"}`),
	}, nil
}

func (c *cliFIPConsistencyCloud) ListSecurityGroupRules(context.Context, string) ([]*provision.SGRule, error) {
	return nil, nil
}

func (c *cliFIPConsistencyCloud) AddSecurityGroupRule(_ context.Context, _, _ string, r provision.SGRule) (*provision.SGRule, error) {
	c.sgAdds.Add(1)
	r.ID = "rule-1"
	return &r, nil
}

func TestCLI_DeployApply_RecordedFIPConsistencyBeforeAttachAndSG(t *testing.T) {
	prevWait := deployplan.SSHPortWait
	prevDial := deployplan.DialSSH
	deployplan.SSHPortWait = time.Millisecond
	deployplan.DialSSH = func(context.Context, string, time.Duration) error { return errors.New("test no dial") }
	t.Cleanup(func() {
		deployplan.SSHPortWait = prevWait
		deployplan.DialSSH = prevDial
	})

	const (
		vmID    = "00000000-0000-4000-8000-000000000801"
		ifaceID = "00000000-0000-4000-8000-000000000802"
		fipID   = "00000000-0000-4000-8000-000000000803"
		fipIP   = "203.0.113.181"
	)

	for _, tc := range []struct {
		mode      string
		wantCode  int
		wantAtt   int32
		wantMinSG int32
	}{
		{mode: "late_ambig", wantCode: clerrors.ExitAPI, wantAtt: 0, wantMinSG: 0},
		{mode: "iface_vm_conflict", wantCode: clerrors.ExitAPI, wantAtt: 0, wantMinSG: 0},
		{mode: "vm_iface_missing_conflict", wantCode: clerrors.ExitAPI, wantAtt: 0, wantMinSG: 0},
		{mode: "vm_iface_missing_get_only", wantCode: clerrors.ExitAPI, wantAtt: 0, wantMinSG: 0},
		{mode: "dup_contradictory", wantCode: clerrors.ExitAPI, wantAtt: 0, wantMinSG: 0},
		{mode: "dup_contradictory_attached_first", wantCode: clerrors.ExitAPI, wantAtt: 0, wantMinSG: 0},
		{mode: "clean_free", wantCode: 0, wantAtt: 1, wantMinSG: 1},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			world := withParityWorld(t)
			plan := makeCLIDeployPlan(t, world.dir, "plan-aa22bb33cc44", "cli-cons", true, []int{80, 443, 8080})
			sf := &state.File{Version: state.CurrentVersion}
			sf.UpsertDeployment(state.DeploymentRecord{
				ID:              vmID,
				VMID:            vmID,
				VMName:          plan.VM.Name,
				FloatingIPID:    fipID,
				FloatingIPOwned: true,
				PlanID:          plan.PlanID,
				Source:          state.SourceDeployApply,
				ProjectID:       pvProject,
				Region:          pvZone,
				Status:          "creating",
				CreatedAt:       time.Now().Add(-time.Minute),
			})
			if err := state.Write(state.DefaultPath(world.dir), sf); err != nil {
				t.Fatal(err)
			}
			cloud := &cliFIPConsistencyCloud{
				mode:          tc.mode,
				vmID:          vmID,
				vmName:        plan.VM.Name,
				ifaceID:       ifaceID,
				recordedFIPID: fipID,
				fipName:       plan.VM.Name + "-fip",
				fipIP:         fipIP,
			}
			base := toolEngine
			toolEngine = func(over map[string]any) (*engine.Engine, error) {
				e, err := base(over)
				if err != nil {
					return nil, err
				}
				cloud.CloudAPI = e.Cloud
				e.Cloud = cloud
				return e, nil
			}
			t.Cleanup(func() { toolEngine = base })

			newProcess()
			code, out, errOut := runCLI(t, "", "deploy", "apply", plan.PlanID, "--vm-id", vmID, "--yes", "--json")
			if code != tc.wantCode {
				t.Fatalf("exit=%d, want %d\nstdout=%s\nstderr=%s", code, tc.wantCode, out, errOut)
			}
			if tc.wantCode != 0 {
				env := parseLastJSONLine(t, errOut)
				if env.Error.Reason != clerrors.CodeAPIError {
					t.Fatalf("reason=%q, want %q\nstderr=%s", env.Error.Reason, clerrors.CodeAPIError, errOut)
				}
			}
			if cloud.vmCreates.Load() != 0 {
				t.Fatalf("CreateVM=%d, want 0", cloud.vmCreates.Load())
			}
			if cloud.fipCreates.Load() != 0 {
				t.Fatalf("CreateFloatingIP=%d, want 0", cloud.fipCreates.Load())
			}
			if cloud.fipAttaches.Load() != tc.wantAtt {
				t.Fatalf("AttachFloatingIP=%d, want %d", cloud.fipAttaches.Load(), tc.wantAtt)
			}
			if tc.wantCode != 0 && cloud.sgAdds.Load() != 0 {
				t.Fatalf("AddSecurityGroupRule=%d, want 0", cloud.sgAdds.Load())
			}
			if tc.wantCode == 0 && cloud.sgAdds.Load() < tc.wantMinSG {
				t.Fatalf("AddSecurityGroupRule=%d, want >= %d", cloud.sgAdds.Load(), tc.wantMinSG)
			}
		})
	}
}

type cliForeignToFreeCloud struct {
	provision.CloudAPI
	vmID        string
	otherVMID   string
	vmName      string
	fipID       string
	fipIP       string
	freed       atomic.Bool
	attached    atomic.Bool
	vmCreates   atomic.Int32
	fipCreates  atomic.Int32
	fipAttaches atomic.Int32
	sgAdds      atomic.Int32
}

func (c *cliForeignToFreeCloud) ListVMsInProject(context.Context, string) ([]*provision.VM, error) {
	return []*provision.VM{{ID: c.vmID, Name: c.vmName, Status: "active", CreatedAt: time.Now().Add(-time.Minute)}}, nil
}

func (c *cliForeignToFreeCloud) GetVM(_ context.Context, id string) (*provision.VM, error) {
	if id == c.vmID {
		return &provision.VM{ID: c.vmID, Name: c.vmName, Status: "active", CreatedAt: time.Now().Add(-time.Minute)}, nil
	}
	return nil, clerrors.New(clerrors.CodeVMNotFound, "not found", "")
}

func (c *cliForeignToFreeCloud) CreateVM(ctx context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
	c.vmCreates.Add(1)
	return c.CloudAPI.CreateVM(ctx, req)
}

func (c *cliForeignToFreeCloud) CreateFloatingIP(ctx context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	c.fipCreates.Add(1)
	return c.CloudAPI.CreateFloatingIP(ctx, req)
}

func (c *cliForeignToFreeCloud) GetVMDetail(_ context.Context, id string) (*provision.VMDetail, error) {
	iface := provision.VMInterface{ID: "00000000-0000-4000-8000-000000000825", Primary: true, Type: "regular", State: "created"}
	if c.attached.Load() {
		iface.FloatingIP = &provision.IfaceFloatingIP{ID: c.fipID, Name: c.vmName + "-fip", IPAddress: c.fipIP, State: "in_use"}
	}
	return &provision.VMDetail{ID: id, State: "active", Interfaces: []provision.VMInterface{iface}}, nil
}

func (c *cliForeignToFreeCloud) GetFloatingIP(_ context.Context, id string) (*provision.FloatingIP, error) {
	if id != c.fipID {
		return nil, clerrors.New(clerrors.CodeNotFound, "not found", "")
	}
	if c.attached.Load() {
		return &provision.FloatingIP{ID: c.fipID, Name: c.vmName + "-fip", IPAddress: c.fipIP, State: "in_use", VM: json.RawMessage(`{"id":"` + c.vmID + `"}`)}, nil
	}
	if c.freed.Load() {
		return &provision.FloatingIP{ID: c.fipID, Name: c.vmName + "-fip", IPAddress: c.fipIP, State: "available"}, nil
	}
	return &provision.FloatingIP{ID: c.fipID, Name: c.vmName + "-fip", IPAddress: c.fipIP, State: "in_use", VM: json.RawMessage(`{"id":"` + c.otherVMID + `"}`)}, nil
}

func (c *cliForeignToFreeCloud) ListFloatingIPs(ctx context.Context, _ string) ([]*provision.FloatingIP, error) {
	f, _ := c.GetFloatingIP(ctx, c.fipID)
	return []*provision.FloatingIP{f}, nil
}

func (c *cliForeignToFreeCloud) AttachFloatingIP(_ context.Context, fipID, _, _, _ string) (*provision.FloatingIP, error) {
	c.fipAttaches.Add(1)
	c.attached.Store(true)
	return &provision.FloatingIP{ID: fipID, Name: c.vmName + "-fip", IPAddress: c.fipIP, State: "in_use", VM: json.RawMessage(`{"id":"` + c.vmID + `"}`)}, nil
}

func (c *cliForeignToFreeCloud) ListSecurityGroupRules(context.Context, string) ([]*provision.SGRule, error) {
	return nil, nil
}

func (c *cliForeignToFreeCloud) AddSecurityGroupRule(_ context.Context, _, _ string, r provision.SGRule) (*provision.SGRule, error) {
	c.sgAdds.Add(1)
	r.ID = "rule-1"
	return &r, nil
}

func TestCLI_DeployApply_ForeignToFreeFIP_RequiresFreshConsent(t *testing.T) {
	prevWait := deployplan.SSHPortWait
	prevDial := deployplan.DialSSH
	deployplan.SSHPortWait = time.Millisecond
	deployplan.DialSSH = func(context.Context, string, time.Duration) error { return errors.New("test no dial") }
	t.Cleanup(func() {
		deployplan.SSHPortWait = prevWait
		deployplan.DialSSH = prevDial
	})

	const (
		vmID      = "00000000-0000-4000-8000-000000000821"
		otherVMID = "00000000-0000-4000-8000-000000000829"
		fipID     = "00000000-0000-4000-8000-000000000822"
		fipIP     = "203.0.113.182"
	)

	world := withParityWorld(t)
	plan := makeCLIDeployPlan(t, world.dir, "plan-bb22cc33dd44", "cli-for-free", true, []int{80, 443})
	sf := &state.File{Version: state.CurrentVersion}
	sf.UpsertDeployment(state.DeploymentRecord{
		ID:              vmID,
		VMID:            vmID,
		VMName:          plan.VM.Name,
		FloatingIPID:    fipID,
		FloatingIPOwned: true,
		PlanID:          plan.PlanID,
		Source:          state.SourceDeployApply,
		ProjectID:       pvProject,
		Region:          pvZone,
		Status:          "creating",
		CreatedAt:       time.Now().Add(-time.Minute),
	})
	if err := state.Write(state.DefaultPath(world.dir), sf); err != nil {
		t.Fatal(err)
	}
	cloud := &cliForeignToFreeCloud{
		vmID:      vmID,
		otherVMID: otherVMID,
		vmName:    plan.VM.Name,
		fipID:     fipID,
		fipIP:     fipIP,
	}
	base := toolEngine
	toolEngine = func(over map[string]any) (*engine.Engine, error) {
		e, err := base(over)
		if err != nil {
			return nil, err
		}
		cloud.CloudAPI = e.Cloud
		e.Cloud = cloud
		return e, nil
	}
	t.Cleanup(func() { toolEngine = base })

	// Process 1: preview sees foreign -> exit 3, persists foreign preview token.
	newProcess()
	code1, out1, err1 := runCLI(t, "", "deploy", "apply", plan.PlanID, "--json")
	if code1 != clerrors.ExitConfirmationRequired {
		t.Fatalf("step 1 exit=%d, want 3\nstdout=%s\nstderr=%s", code1, out1, err1)
	}
	var p1 struct {
		Preview struct {
			Details map[string]any `json:"details"`
		} `json:"preview"`
	}
	if err := json.Unmarshal([]byte(out1), &p1); err != nil {
		t.Fatalf("decode step 1 stdout: %v\n%s", err, out1)
	}
	tok1, _ := p1.Preview.Details["preview_token"].(string)
	if tok1 == "" {
		t.Fatalf("step 1 missing preview_token:\n%s", out1)
	}

	// FIP transitions foreign -> free (same UUID and name).
	cloud.freed.Store(true)

	// Process 2: confirming with old foreign token -> exit 3, new token, 0/0/0/0 writes.
	newProcess()
	code2, out2, err2 := runCLI(t, "", "deploy", "apply", plan.PlanID, "--confirm-preview", tok1, "--yes", "--json")
	if code2 != clerrors.ExitConfirmationRequired {
		t.Fatalf("step 2 exit=%d, want 3\nstdout=%s\nstderr=%s", code2, out2, err2)
	}
	env2 := parseLastJSONLine(t, err2)
	tok2, _ := env2.Error.Details["preview_token"].(string)
	if tok2 == "" || tok2 == tok1 {
		t.Fatalf("step 2 expected distinct preview_token, got %q\nstderr=%s", tok2, err2)
	}
	if cloud.vmCreates.Load() != 0 || cloud.fipCreates.Load() != 0 || cloud.fipAttaches.Load() != 0 || cloud.sgAdds.Load() != 0 {
		t.Fatalf("writes on stale foreign token = (vm=%d fip=%d attach=%d sg=%d), want (0,0,0,0)",
			cloud.vmCreates.Load(), cloud.fipCreates.Load(), cloud.fipAttaches.Load(), cloud.sgAdds.Load())
	}

	// Process 3: confirming with new token -> exit 0, 1 Attach.
	newProcess()
	code3, out3, err3 := runCLI(t, "", "deploy", "apply", plan.PlanID, "--confirm-preview", tok2, "--yes", "--json")
	if code3 != 0 {
		t.Fatalf("step 3 exit=%d, want 0\nstdout=%s\nstderr=%s", code3, out3, err3)
	}
	if cloud.fipAttaches.Load() != 1 || cloud.fipCreates.Load() != 0 {
		t.Fatalf("writes after fresh token = (attach=%d create=%d), want (1, 0)", cloud.fipAttaches.Load(), cloud.fipCreates.Load())
	}
}

type cliPreExistingExternalFIPCloud struct {
	provision.CloudAPI
	mu         sync.Mutex
	vmID       string
	vmName     string
	vmStatus   string
	fipID      string
	fipName    string
	fipIP      string
	attachedVM string
	vmCreated  bool
	fipCreates atomic.Int32
	fipDeletes atomic.Int32
}

func (c *cliPreExistingExternalFIPCloud) CreateVM(_ context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.vmCreated = true
	c.vmName = req.Name
	return &provision.VM{ID: c.vmID, Name: req.Name, Status: c.vmStatus, CreatedAt: time.Now()}, nil
}

func (c *cliPreExistingExternalFIPCloud) ListVMsInProject(context.Context, string) ([]*provision.VM, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.vmCreated {
		return nil, nil
	}
	vm := &provision.VM{ID: c.vmID, Name: c.vmName, Status: c.vmStatus, CreatedAt: time.Now()}
	if c.attachedVM == c.vmID {
		vm.FloatingIP = c.fipIP
		vm.PublicIP = c.fipIP
	}
	return []*provision.VM{vm}, nil
}

func (c *cliPreExistingExternalFIPCloud) GetVM(_ context.Context, id string) (*provision.VM, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.vmCreated || id != c.vmID {
		return nil, clerrors.New(clerrors.CodeVMNotFound, "not found", "")
	}
	vm := &provision.VM{ID: c.vmID, Name: c.vmName, Status: c.vmStatus, CreatedAt: time.Now()}
	if c.attachedVM == c.vmID {
		vm.FloatingIP = c.fipIP
		vm.PublicIP = c.fipIP
	}
	return vm, nil
}

func (c *cliPreExistingExternalFIPCloud) DeleteVM(_ context.Context, id string) error {
	c.mu.Lock()
	if id == c.vmID {
		c.vmCreated = false
		c.attachedVM = ""
	}
	c.mu.Unlock()
	return nil
}

func (c *cliPreExistingExternalFIPCloud) DeleteVMInProject(ctx context.Context, id, _ string) error {
	return c.DeleteVM(ctx, id)
}

func (c *cliPreExistingExternalFIPCloud) GetVMDetail(_ context.Context, id string) (*provision.VMDetail, error) {
	c.mu.Lock()
	attVM := c.attachedVM
	st := c.vmStatus
	c.mu.Unlock()
	iface := provision.VMInterface{ID: "00000000-0000-4000-8000-000000000835", Primary: true, Type: "regular", State: "created"}
	if attVM == id {
		iface.FloatingIP = &provision.IfaceFloatingIP{ID: c.fipID, Name: c.fipName, IPAddress: c.fipIP, State: "in_use"}
	}
	return &provision.VMDetail{ID: id, State: st, Interfaces: []provision.VMInterface{iface}}, nil
}

func (c *cliPreExistingExternalFIPCloud) ListFloatingIPs(context.Context, string) ([]*provision.FloatingIP, error) {
	c.mu.Lock()
	attVM := c.attachedVM
	c.mu.Unlock()
	f := &provision.FloatingIP{ID: c.fipID, Name: c.fipName, IPAddress: c.fipIP, State: "available"}
	if attVM != "" {
		f.State = "in_use"
		f.VM = json.RawMessage(`{"id":"` + attVM + `"}`)
	}
	return []*provision.FloatingIP{f}, nil
}

func (c *cliPreExistingExternalFIPCloud) GetFloatingIP(ctx context.Context, id string) (*provision.FloatingIP, error) {
	if id != c.fipID {
		return nil, clerrors.New(clerrors.CodeNotFound, "not found", "")
	}
	list, _ := c.ListFloatingIPs(ctx, "")
	return list[0], nil
}

func (c *cliPreExistingExternalFIPCloud) CreateFloatingIP(ctx context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	c.fipCreates.Add(1)
	return c.CloudAPI.CreateFloatingIP(ctx, req)
}

func (c *cliPreExistingExternalFIPCloud) DeleteFloatingIP(context.Context, string, string) error {
	c.fipDeletes.Add(1)
	return nil
}

func (c *cliPreExistingExternalFIPCloud) ListSecurityGroupRules(context.Context, string) ([]*provision.SGRule, error) {
	return nil, nil
}

func TestCLI_DeployApply_PreExistingNamedExternalFIP_NeverOwnedOrDeleted(t *testing.T) {
	prevWait := deployplan.SSHPortWait
	prevDial := deployplan.DialSSH
	deployplan.SSHPortWait = time.Millisecond
	deployplan.DialSSH = func(context.Context, string, time.Duration) error { return errors.New("test no dial") }
	t.Cleanup(func() {
		deployplan.SSHPortWait = prevWait
		deployplan.DialSSH = prevDial
	})

	const (
		vmID     = "00000000-0000-4000-8000-000000000831"
		extFIPID = "00000000-0000-4000-8000-000000000832"
		extFIPIP = "203.0.113.183"
	)

	world := withParityWorld(t)
	plan1 := makeCLIDeployPlan(t, world.dir, "plan-cc11dd22ee33", "qatest", true, nil)
	cloud := &cliPreExistingExternalFIPCloud{
		vmID:     vmID,
		vmName:   "qatest",
		vmStatus: "creating",
		fipID:    extFIPID,
		fipName:  "qatest-fip",
		fipIP:    extFIPIP,
	}
	base := toolEngine
	toolEngine = func(over map[string]any) (*engine.Engine, error) {
		e, err := base(over)
		if err != nil {
			return nil, err
		}
		cloud.CloudAPI = e.Cloud
		e.Cloud = cloud
		return e, nil
	}
	t.Cleanup(func() { toolEngine = base })

	// 1. Initial apply --yes sees occupied qatest-fip -> proposes qatest-fip-r1 with preview_token.
	newProcess()
	code0, _, err0 := runCLI(t, "", "deploy", "apply", plan1.PlanID, "--wait=false", "--yes", "--json")
	if code0 != clerrors.ExitConfirmationRequired {
		t.Fatalf("step 1 exit=%d, want 3\nstderr=%s", code0, err0)
	}
	tok1, _ := parseLastJSONLine(t, err0).Error.Details["preview_token"].(string)
	if tok1 == "" {
		t.Fatalf("step 1 missing preview_token:\n%s", err0)
	}

	// 2. Confirm with --wait=false -> creates VM, 0 POST FIP.
	newProcess()
	code1, out1, err1 := runCLI(t, "", "deploy", "apply", plan1.PlanID, "--wait=false", "--confirm-preview", tok1, "--yes", "--json")
	if code1 != 0 {
		t.Fatalf("step 2 exit=%d, want 0\nstdout=%s\nstderr=%s", code1, out1, err1)
	}
	if cloud.fipCreates.Load() != 0 {
		t.Fatalf("CreateFloatingIP during --wait=false = %d, want 0", cloud.fipCreates.Load())
	}

	// 3. VM becomes active and external qatest-fip is attached externally.
	cloud.mu.Lock()
	cloud.vmStatus = "active"
	cloud.attachedVM = vmID
	cloud.mu.Unlock()

	// 4. Repeat deploy apply with plan1 -> must keep floating_ip_owned=false.
	newProcess()
	code2, out2, err2 := runCLI(t, "", "deploy", "apply", plan1.PlanID, "--vm-id", vmID, "--yes", "--json")
	if code2 != 0 {
		t.Fatalf("step 4 exit=%d, want 0\nstdout=%s\nstderr=%s", code2, out2, err2)
	}
	sf1, err := state.Read(state.DefaultPath(world.dir))
	if err != nil {
		t.Fatal(err)
	}
	if rec := sf1.FindDeployment(vmID); rec == nil || rec.FloatingIPOwned || !rec.FloatingIPExternal || rec.FloatingIPID != "" {
		t.Fatalf("state after repeat apply = %+v, want FloatingIPOwned=false FloatingIPExternal=true", rec)
	}
	rawState1, err := os.ReadFile(state.DefaultPath(world.dir))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawState1), `"floating_ip_owned": false`) {
		t.Fatalf("state.json must explicitly serialize floating_ip_owned=false for external FIP:\n%s", string(rawState1))
	}

	// 5. Repeat deploy apply with new plan_id -> must still keep floating_ip_owned=false.
	plan2 := makeCLIDeployPlan(t, world.dir, "plan-dd44ee55ff66", "qatest", true, nil)
	newProcess()
	code3, out3, err3 := runCLI(t, "", "deploy", "apply", plan2.PlanID, "--yes", "--json")
	if code3 != 0 {
		t.Fatalf("step 5 exit=%d, want 0\nstdout=%s\nstderr=%s", code3, out3, err3)
	}
	sf2, err := state.Read(state.DefaultPath(world.dir))
	if err != nil {
		t.Fatal(err)
	}
	if rec := sf2.FindDeployment(vmID); rec == nil || rec.FloatingIPOwned || !rec.FloatingIPExternal || rec.FloatingIPID != "" {
		t.Fatalf("state after new plan_id apply = %+v, want FloatingIPOwned=false FloatingIPExternal=true", rec)
	}

	// 6. Default targeted destroy ('evo vm delete <vmID>') -> 0 DELETE FIP!
	newProcess()
	code4, out4, err4 := runCLI(t, "", "vm", "delete", vmID, "--yes", "--json")
	if code4 != 0 {
		t.Fatalf("destroy exit=%d, want 0\nstdout=%s\nstderr=%s", code4, out4, err4)
	}
	if cloud.fipDeletes.Load() != 0 {
		t.Fatalf("DeleteFloatingIP calls = %d, want 0 for pre-existing external qatest-fip", cloud.fipDeletes.Load())
	}
}

// Across two separate CLI processes sharing disk/HOME (fresh Registry):
// Process 1 previews attached FIP (exit 3); FIP detaches to available;
// Process 2 runs the recommended retry with --yes -> must exit 3
// (CONFIRMATION_REQUIRED) with 0 AttachFloatingIP and a persisted token;
// Process 3 confirms with the new token -> exit 0 and 1 AttachFloatingIP.
func TestCLI_DeployApply_CrossProcessAttachedToFree_YesExits3ZeroAttach(t *testing.T) {
	prevWait := deployplan.SSHPortWait
	prevDial := deployplan.DialSSH
	deployplan.SSHPortWait = time.Millisecond
	deployplan.DialSSH = func(context.Context, string, time.Duration) error { return errors.New("test no dial") }
	t.Cleanup(func() {
		deployplan.SSHPortWait = prevWait
		deployplan.DialSSH = prevDial
	})

	const (
		vmID  = "00000000-0000-4000-8000-000000000841"
		fipID = "00000000-0000-4000-8000-000000000842"
		fipIP = "203.0.113.184"
	)

	world := withParityWorld(t)
	plan := makeCLIDeployPlan(t, world.dir, "plan-ee11ff22aa33", "cli-xproc-att", true, nil)
	sf := &state.File{Version: state.CurrentVersion}
	sf.UpsertDeployment(state.DeploymentRecord{
		ID:              vmID,
		VMID:            vmID,
		VMName:          plan.VM.Name,
		FloatingIPID:    fipID,
		FloatingIPOwned: true,
		PlanID:          plan.PlanID,
		Source:          state.SourceDeployApply,
		ProjectID:       pvProject,
		Region:          pvZone,
		Status:          "creating",
		CreatedAt:       time.Now().Add(-time.Minute),
	})
	if err := state.Write(state.DefaultPath(world.dir), sf); err != nil {
		t.Fatal(err)
	}
	cloud := &cliAttachedToFreeCloud{
		vmID:   vmID,
		vmName: plan.VM.Name,
		fipID:  fipID,
		fipIP:  fipIP,
	}
	base := toolEngine
	toolEngine = func(over map[string]any) (*engine.Engine, error) {
		e, err := base(over)
		if err != nil {
			return nil, err
		}
		cloud.CloudAPI = e.Cloud
		e.Cloud = cloud
		return e, nil
	}
	t.Cleanup(func() { toolEngine = base })

	// Process 1: preview without --yes -> exit 3 with floating_ip_action=attached.
	newProcess()
	code1, out1, err1 := runCLI(t, "", "deploy", "apply", plan.PlanID, "--wait=false", "--json")
	if code1 != clerrors.ExitConfirmationRequired {
		t.Fatalf("process 1 exit=%d, want 3\nstdout=%s\nstderr=%s", code1, out1, err1)
	}
	if !strings.Contains(out1, `"floating_ip_action": "attached"`) && !strings.Contains(out1, `"floating_ip_action":"attached"`) {
		t.Fatalf("process 1 preview missing floating_ip_action=attached:\n%s", out1)
	}

	// FIP detaches (attached -> available/free) before Process 2.
	cloud.detached.Store(true)

	// Process 2 (fresh Registry): runs recommended retry with --yes (no --confirm-preview).
	// Must exit 3 (CONFIRMATION_REQUIRED) with 0 AttachFloatingIP and issue a new persisted token.
	newProcess()
	code2, out2, err2 := runCLI(t, "", "deploy", "apply", plan.PlanID, "--wait=false", "--yes", "--json")
	if code2 != clerrors.ExitConfirmationRequired {
		t.Fatalf("process 2 exit=%d, want 3 (CONFIRMATION_REQUIRED)\nstdout=%s\nstderr=%s", code2, out2, err2)
	}
	if cloud.fipAttaches.Load() != 0 {
		t.Fatalf("process 2 AttachFloatingIP = %d, want 0", cloud.fipAttaches.Load())
	}
	env2 := parseLastJSONLine(t, err2)
	if env2.Error.Reason != clerrors.CodeConfirmationRequired {
		t.Fatalf("process 2 reason=%q, want CONFIRMATION_REQUIRED\nstderr=%s", env2.Error.Reason, err2)
	}
	tok2, _ := env2.Error.Details["preview_token"].(string)
	if tok2 == "" || !strings.Contains(env2.Error.Hint, "--confirm-preview "+tok2) {
		t.Fatalf("process 2 missing persisted preview_token or hint: tok=%q hint=%q\nstderr=%s", tok2, env2.Error.Hint, err2)
	}

	// Process 3 (fresh Registry): confirms with the new token -> exit 0, 1 AttachFloatingIP.
	newProcess()
	code3, out3, err3 := runCLI(t, "", "deploy", "apply", plan.PlanID, "--wait=false", "--confirm-preview", tok2, "--yes", "--json")
	if code3 != 0 {
		t.Fatalf("process 3 exit=%d, want 0\nstdout=%s\nstderr=%s", code3, out3, err3)
	}
	if cloud.fipAttaches.Load() != 1 {
		t.Fatalf("process 3 AttachFloatingIP = %d, want 1", cloud.fipAttaches.Load())
	}
}

type cliEarlyPrivatePendingCloud struct {
	provision.CloudAPI
	vmID      string
	vmName    string
	desc      string
	listCalls atomic.Int32
	vmCreates atomic.Int32
}

func (c *cliEarlyPrivatePendingCloud) ListVMsInProject(context.Context, string) ([]*provision.VM, error) {
	// Call 1 (initial unconfirmed preview inside invokeTool) returns empty.
	// Call 2+ (confirmed preview inside gate.go) returns the VM matching pending attempt.
	if c.listCalls.Add(1) >= 2 {
		return []*provision.VM{{
			ID:                  c.vmID,
			Name:                c.vmName,
			Status:              "active",
			CreationDescription: c.desc,
			CreatedAt:           time.Now(),
		}}, nil
	}
	return nil, nil
}

func (c *cliEarlyPrivatePendingCloud) GetVM(_ context.Context, id string) (*provision.VM, error) {
	if id == c.vmID {
		return &provision.VM{ID: c.vmID, Name: c.vmName, Status: "active", CreationDescription: c.desc, CreatedAt: time.Now()}, nil
	}
	return nil, clerrors.New(clerrors.CodeVMNotFound, "not found", "")
}

func (c *cliEarlyPrivatePendingCloud) GetVMDetail(ctx context.Context, id string) (*provision.VMDetail, error) {
	vm, err := c.GetVM(ctx, id)
	if err != nil {
		return nil, err
	}
	return &provision.VMDetail{ID: vm.ID, State: vm.Status, Interfaces: []provision.VMInterface{
		{ID: parityNIC, Primary: true, Type: "regular", State: "created"},
	}}, nil
}

func (c *cliEarlyPrivatePendingCloud) CreateVM(ctx context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
	c.vmCreates.Add(1)
	return c.CloudAPI.CreateVM(ctx, req)
}

func (c *cliEarlyPrivatePendingCloud) ListSecurityGroupRules(context.Context, string) ([]*provision.SGRule, error) {
	return nil, nil
}

type cliEarlyAttachedToFreeCloud struct {
	*cliAttachedToFreeCloud
	detailCalls atomic.Int32
}

func (c *cliEarlyAttachedToFreeCloud) GetVMDetail(ctx context.Context, id string) (*provision.VMDetail, error) {
	// Flip from attached -> free on the 2nd GetVMDetail (confirmed call's early
	// preview check inside gate.go) before any AttachFloatingIP has run.
	if c.detailCalls.Add(1) >= 2 && c.fipAttaches.Load() == 0 {
		c.detached.Store(true)
	}
	return c.cliAttachedToFreeCloud.GetVMDetail(ctx, id)
}

// Early reconfirmation branches (inside gate.go before applyWithPlanLock) must
// persist the newly minted preview_token to disk and emit a CLI retry hint so
// a brand-new CLI process confirming that token succeeds.
func TestCLI_DeployApply_EarlyReconfirmPersistsTokenAcrossProcesses(t *testing.T) {
	prevWait := deployplan.SSHPortWait
	prevDial := deployplan.DialSSH
	deployplan.SSHPortWait = time.Millisecond
	deployplan.DialSSH = func(context.Context, string, time.Duration) error { return errors.New("test no dial") }
	t.Cleanup(func() {
		deployplan.SSHPortWait = prevWait
		deployplan.DialSSH = prevDial
	})

	t.Run("private_pending_attempt_early_vm_appearance", func(t *testing.T) {
		const (
			vmID = "00000000-0000-4000-8000-000000000851"
			desc = "evo-vm-early-pending-1"
		)
		world := withParityWorld(t)
		plan := makeCLIDeployPlan(t, world.dir, "plan-aa55bb66cc77", "priv-early", false, nil)
		sf := &state.File{Version: state.CurrentVersion}
		sf.NoteDeployAttempt(pvProject, plan.VM.Name, plan.PlanID, "", desc, nil)
		if err := state.Write(state.DefaultPath(world.dir), sf); err != nil {
			t.Fatal(err)
		}
		cloud := &cliEarlyPrivatePendingCloud{
			vmID:   vmID,
			vmName: plan.VM.Name,
			desc:   desc,
		}
		base := toolEngine
		toolEngine = func(over map[string]any) (*engine.Engine, error) {
			e, err := base(over)
			if err != nil {
				return nil, err
			}
			cloud.CloudAPI = e.Cloud
			e.Cloud = cloud
			return e, nil
		}
		t.Cleanup(func() { toolEngine = base })

		// Process 1: --yes sees VM appear on 2nd list read -> exit 3 with persisted token and hint.
		newProcess()
		code1, out1, err1 := runCLI(t, "", "deploy", "apply", plan.PlanID, "--yes", "--json")
		if code1 != clerrors.ExitConfirmationRequired {
			t.Fatalf("process 1 exit=%d, want 3\nstdout=%s\nstderr=%s", code1, out1, err1)
		}
		env1 := parseLastJSONLine(t, err1)
		tok1, _ := env1.Error.Details["preview_token"].(string)
		if tok1 == "" || !strings.Contains(env1.Error.Hint, "--confirm-preview "+tok1) {
			t.Fatalf("process 1 missing persisted preview_token or hint: tok=%q hint=%q\nstderr=%s", tok1, env1.Error.Hint, err1)
		}
		if _, ok := deployplan.LoadFIPPreview(world.dir, plan.PlanID, plan.ProjectID); !ok {
			t.Fatal("process 1 did not persist FIPPreview to disk on early private create->adopt")
		}
		if cloud.vmCreates.Load() != 0 {
			t.Fatalf("process 1 CreateVM = %d, want 0", cloud.vmCreates.Load())
		}

		// Process 2 (fresh Registry): confirms with tok1 -> exit 0, 0 POST VM!
		newProcess()
		code2, out2, err2 := runCLI(t, "", "deploy", "apply", plan.PlanID, "--vm-id", vmID, "--confirm-preview", tok1, "--yes", "--json")
		if code2 != 0 {
			t.Fatalf("process 2 exit=%d, want 0\nstdout=%s\nstderr=%s", code2, out2, err2)
		}
		if cloud.vmCreates.Load() != 0 {
			t.Fatalf("process 2 CreateVM = %d, want 0", cloud.vmCreates.Load())
		}
	})

	t.Run("early_attached_to_free_transition", func(t *testing.T) {
		const (
			vmID  = "00000000-0000-4000-8000-000000000861"
			fipID = "00000000-0000-4000-8000-000000000862"
			fipIP = "203.0.113.186"
		)
		world := withParityWorld(t)
		plan := makeCLIDeployPlan(t, world.dir, "plan-bb66cc77dd88", "cli-early-att", true, nil)
		sf := &state.File{Version: state.CurrentVersion}
		sf.UpsertDeployment(state.DeploymentRecord{
			ID:              vmID,
			VMID:            vmID,
			VMName:          plan.VM.Name,
			FloatingIPID:    fipID,
			FloatingIPOwned: true,
			PlanID:          plan.PlanID,
			Source:          state.SourceDeployApply,
			ProjectID:       pvProject,
			Region:          pvZone,
			Status:          "creating",
			CreatedAt:       time.Now().Add(-time.Minute),
		})
		if err := state.Write(state.DefaultPath(world.dir), sf); err != nil {
			t.Fatal(err)
		}
		inner := &cliAttachedToFreeCloud{
			vmID:   vmID,
			vmName: plan.VM.Name,
			fipID:  fipID,
			fipIP:  fipIP,
		}
		cloud := &cliEarlyAttachedToFreeCloud{cliAttachedToFreeCloud: inner}
		base := toolEngine
		toolEngine = func(over map[string]any) (*engine.Engine, error) {
			e, err := base(over)
			if err != nil {
				return nil, err
			}
			inner.CloudAPI = e.Cloud
			e.Cloud = cloud
			return e, nil
		}
		t.Cleanup(func() { toolEngine = base })

		// Process 1: Call 1 sees attached, Call 2 sees free inside gate.go -> exit 3, persisted token, 0 Attach.
		newProcess()
		code1, out1, err1 := runCLI(t, "", "deploy", "apply", plan.PlanID, "--yes", "--json")
		if code1 != clerrors.ExitConfirmationRequired {
			t.Fatalf("process 1 exit=%d, want 3\nstdout=%s\nstderr=%s", code1, out1, err1)
		}
		env1 := parseLastJSONLine(t, err1)
		tok1, _ := env1.Error.Details["preview_token"].(string)
		if tok1 == "" || !strings.Contains(env1.Error.Hint, "--confirm-preview "+tok1) {
			t.Fatalf("process 1 missing persisted preview_token or hint: tok=%q hint=%q\nstderr=%s", tok1, env1.Error.Hint, err1)
		}
		if inner.fipAttaches.Load() != 0 {
			t.Fatalf("process 1 AttachFloatingIP = %d, want 0", inner.fipAttaches.Load())
		}
		if _, ok := deployplan.LoadFIPPreview(world.dir, plan.PlanID, plan.ProjectID); !ok {
			t.Fatal("process 1 did not persist FIPPreview to disk on early attached->free")
		}

		// Process 2 (fresh Registry): confirms tok1 -> exit 0, 1 AttachFloatingIP.
		newProcess()
		code2, out2, err2 := runCLI(t, "", "deploy", "apply", plan.PlanID, "--vm-id", vmID, "--confirm-preview", tok1, "--yes", "--json")
		if code2 != 0 {
			t.Fatalf("process 2 exit=%d, want 0\nstdout=%s\nstderr=%s", code2, out2, err2)
		}
		if inner.fipAttaches.Load() != 1 {
			t.Fatalf("process 2 AttachFloatingIP = %d, want 1", inner.fipAttaches.Load())
		}
	})
}

type cliPrivateLateAppearCloud struct {
	provision.CloudAPI
	vmID      string
	vmName    string
	listCalls atomic.Int32
}

func (c *cliPrivateLateAppearCloud) ListVMsInProject(context.Context, string) ([]*provision.VM, error) {
	// Call 1 (applyWithPlanLock preflight) sees no VM; Call 2 (ApplyWithOptions findVMByName) finds vmID!
	if c.listCalls.Add(1) >= 2 {
		return []*provision.VM{{ID: c.vmID, Name: c.vmName, Status: "active", CreatedAt: time.Now()}}, nil
	}
	return nil, nil
}

func TestCLI_DeployApply_PrivateLateAdoptWarning_NoFloatingIPMention(t *testing.T) {
	const vmID = "00000000-0000-4000-8000-000000000871"

	for _, lang := range []string{i18n.EN, i18n.RU} {
		t.Run(lang, func(t *testing.T) {
			t.Setenv("EVO_LANG", lang)
			origLang := i18n.Lang()
			i18n.SetLang(lang)
			t.Cleanup(func() { i18n.SetLang(origLang) })

			world := withParityWorld(t)
			plan := makeCLIDeployPlan(t, world.dir, "plan-cc77dd88ee99", "priv-late-cli", false, nil)
			cloud := &cliPrivateLateAppearCloud{vmID: vmID, vmName: plan.VM.Name}
			base := toolEngine
			toolEngine = func(over map[string]any) (*engine.Engine, error) {
				e, err := base(over)
				if err != nil {
					return nil, err
				}
				cloud.CloudAPI = e.Cloud
				e.Cloud = cloud
				return e, nil
			}
			t.Cleanup(func() { toolEngine = base })

			newProcess()
			code, out, errOut := runCLI(t, "", "deploy", "apply", plan.PlanID, "--yes", "--json")
			if code != clerrors.ExitConfirmationRequired {
				t.Fatalf("exit=%d, want 3\nstdout=%s\nstderr=%s", code, out, errOut)
			}
			env := parseLastJSONLine(t, errOut)
			warnStr, _ := env.Error.Details["warning"].(string)
			for label, txt := range map[string]string{
				"error.message": env.Error.Message,
				"error.hint":    env.Error.Hint,
				"warning":       warnStr,
			} {
				low := strings.ToLower(txt)
				if strings.Contains(low, "floating ip") || strings.Contains(low, "внешний ip") {
					t.Fatalf("%s (%s) mentioned floating/external IP on private plan: %q", label, lang, txt)
				}
			}
		})
	}
}

type cliPrivateCreatingCloud struct {
	provision.CloudAPI
}

func (c *cliPrivateCreatingCloud) CreateVM(_ context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
	return &provision.VM{ID: "00000000-0000-4000-8000-000000000881", Name: req.Name, Status: "creating"}, nil
}

func (c *cliPrivateCreatingCloud) GetVM(_ context.Context, id string) (*provision.VM, error) {
	return &provision.VM{ID: id, Name: "priv-cli-vm", Status: "creating"}, nil
}

func TestCLI_VMCreate_PrivateWaitFalse_NextOmitsPublicIP(t *testing.T) {
	for _, lang := range []string{i18n.EN, i18n.RU} {
		t.Run(lang, func(t *testing.T) {
			_ = withParityWorld(t)
			t.Setenv("EVO_LANG", lang)
			origLang := i18n.Lang()
			i18n.SetLang(lang)
			t.Cleanup(func() { i18n.SetLang(origLang) })
			base := toolEngine
			toolEngine = func(over map[string]any) (*engine.Engine, error) {
				e, err := base(over)
				if err != nil {
					return nil, err
				}
				e.Cloud = &cliPrivateCreatingCloud{CloudAPI: e.Cloud}
				return e, nil
			}
			t.Cleanup(func() { toolEngine = base })

			newProcess()
			code, out, errOut := runCLI(t, "", "vm", "create", "priv-cli-vm",
				"--meta", "public_key=ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl test@example",
				"--no-public-ip", "--wait=false", "--yes", "--json")
			if code != 0 {
				t.Fatalf("exit=%d, want 0\nstdout=%s\nstderr=%s", code, out, errOut)
			}
			var obj map[string]any
			if err := json.Unmarshal([]byte(out), &obj); err != nil {
				t.Fatalf("decode stdout: %v\n%s", err, out)
			}
			if obj["status"] != "creating" {
				t.Fatalf("status=%v, want creating\n%s", obj["status"], out)
			}
			next, _ := obj["next"].(string)
			low := strings.ToLower(next)
			if strings.Contains(low, "public ip") || strings.Contains(low, "публичный ip") {
				t.Fatalf("next (%s) promised public IP on private vm create: %q", lang, next)
			}
			nextArgs, _ := obj["next_args"].(map[string]any)
			if nextArgs == nil || nextArgs["no_public_ip"] != true {
				t.Fatalf("next_args = %#v, want no_public_ip=true", nextArgs)
			}
			if lang == i18n.RU {
				// Human Russian output (without --json, since --json forces EN) must
				// include --no-public-ip in its recommended continuation command, and
				// executing that extracted command with --dry-run --json must plan
				// public_ip=false with no floating IP creation.
				newProcess()
				hCode, hOut, hErr := runCLI(t, "", "vm", "create", "priv-cli-vm",
					"--meta", "public_key=ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl test@example",
					"--no-public-ip", "--wait=false", "--yes")
				if hCode != 0 {
					t.Fatalf("human RU vm create exit=%d, want 0\nstdout=%s\nstderr=%s", hCode, hOut, hErr)
				}
				combined := hOut + "\n" + hErr
				if strings.Contains(strings.ToLower(combined), "публичный ip") {
					t.Fatalf("human RU next promised public IP on private vm create:\n%s", combined)
				}
				const prefix = "evo vm create "
				idx := strings.Index(combined, prefix)
				if idx < 0 {
					t.Fatalf("human RU output missing %q:\n%s", prefix, combined)
				}
				rest := combined[idx+len(prefix):]
				const stop = " из той же папки"
				end := strings.Index(rest, stop)
				if end < 0 {
					t.Fatalf("human RU output missing %q:\n%s", stop, combined)
				}
				cmdTokens := strings.Fields(rest[:end])
				cliArgs := append([]string{"vm", "create"}, cmdTokens...)
				cliArgs = append(cliArgs,
					"--meta", "public_key=ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl test@example",
					"--dry-run", "--json")
				newProcess()
				dCode, dOut, dErr := runCLI(t, "", cliArgs...)
				if dCode != 0 {
					t.Fatalf("RU next dry-run (%v) exit=%d, want 0\nstdout=%s\nstderr=%s", cliArgs, dCode, dOut, dErr)
				}
				var dryEnv struct {
					Preview struct {
						Details struct {
							Preview struct {
								PublicIP         *bool  `json:"public_ip"`
								FloatingIPAction string `json:"floating_ip_action"`
							} `json:"preview"`
						} `json:"details"`
					} `json:"preview"`
				}
				if err := json.Unmarshal([]byte(dOut), &dryEnv); err != nil {
					t.Fatalf("decode dry-run JSON: %v\n%s", err, dOut)
				}
				if dryEnv.Preview.Details.Preview.PublicIP == nil || *dryEnv.Preview.Details.Preview.PublicIP {
					t.Fatalf("RU next dry-run public_ip = %v, want false\nstdout=%s", dryEnv.Preview.Details.Preview.PublicIP, dOut)
				}
				if dryEnv.Preview.Details.Preview.FloatingIPAction != "" {
					t.Fatalf("RU next dry-run planned floating_ip_action = %q, want empty\nstdout=%s", dryEnv.Preview.Details.Preview.FloatingIPAction, dOut)
				}
			}
		})
	}
}

type httpDupFIPRoundTripper struct {
	vmID          string
	vmName        string
	ifaceID       string
	fipID         string
	fipName       string
	fipIP         string
	otherVMID     string
	attachedFirst bool

	vmPosts     atomic.Int32
	fipPosts    atomic.Int32
	fipPuts     atomic.Int32
	sgRulePosts atomic.Int32
}

func (rt *httpDupFIPRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	jsonResp := func(status int, payload any) *http.Response {
		b, _ := json.Marshal(payload)
		return &http.Response{
			StatusCode: status,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(bytes.NewReader(b)),
			Request:    req,
		}
	}
	p := req.URL.Path
	switch {
	case req.Method == http.MethodPost && p == "/api/v1/vms":
		rt.vmPosts.Add(1)
		return jsonResp(http.StatusOK, map[string]any{"id": rt.vmID, "name": rt.vmName, "state": "active"}), nil
	case req.Method == http.MethodGet && p == "/api/v1/vms":
		return jsonResp(http.StatusOK, map[string]any{
			"items": []map[string]any{{"id": rt.vmID, "name": rt.vmName, "state": "active", "created_time": time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)}},
			"total": 1,
		}), nil
	case req.Method == http.MethodGet && p == "/api/v1/vms/"+rt.vmID:
		return jsonResp(http.StatusOK, map[string]any{
			"id":    rt.vmID,
			"name":  rt.vmName,
			"state": "active",
			"interfaces": []map[string]any{{
				"id":      rt.ifaceID,
				"primary": true,
				"type":    "regular",
				"state":   "created",
			}},
		}), nil
	case req.Method == http.MethodGet && p == "/api/v1/floating-ips":
		freeEntry := map[string]any{
			"id":         rt.fipID,
			"name":       rt.fipName,
			"ip_address": rt.fipIP,
			"state":      "available",
		}
		attachedEntry := map[string]any{
			"id":         rt.fipID,
			"name":       rt.fipName,
			"ip_address": rt.fipIP,
			"state":      "in_use",
			"vm":         map[string]any{"id": rt.otherVMID},
		}
		items := []map[string]any{freeEntry, attachedEntry}
		if rt.attachedFirst {
			items = []map[string]any{attachedEntry, freeEntry}
		}
		return jsonResp(http.StatusOK, map[string]any{"items": items, "total": 2}), nil
	case req.Method == http.MethodGet && p == "/api/v1/floating-ips/"+rt.fipID:
		return jsonResp(http.StatusOK, map[string]any{
			"id":         rt.fipID,
			"name":       rt.fipName,
			"ip_address": rt.fipIP,
			"state":      "available",
		}), nil
	case req.Method == http.MethodPost && p == "/api/v1/floating-ips":
		rt.fipPosts.Add(1)
		return jsonResp(http.StatusOK, map[string]any{"id": rt.fipID, "name": rt.fipName, "ip_address": rt.fipIP, "state": "available"}), nil
	case req.Method == http.MethodPut && p == "/api/v1/floating-ips/"+rt.fipID:
		rt.fipPuts.Add(1)
		return jsonResp(http.StatusOK, map[string]any{"id": rt.fipID, "name": rt.fipName, "ip_address": rt.fipIP, "state": "in_use"}), nil
	case req.Method == http.MethodGet && strings.HasPrefix(p, "/api/v1/security-groups"):
		return jsonResp(http.StatusOK, map[string]any{"items": []any{}, "total": 0}), nil
	case req.Method == http.MethodPost && strings.Contains(p, "/rules"):
		rt.sgRulePosts.Add(1)
		return jsonResp(http.StatusOK, map[string]any{"id": "rule-1"}), nil
	default:
		return jsonResp(http.StatusNotFound, map[string]any{"message": "not found"}), nil
	}
}

// Over the real HTTP CloudRuAdapter, when GET /api/v1/floating-ips returns two
// contradictory duplicate entries for one FIP ID (in either order) while
// GET /api/v1/floating-ips/<id> returns available, both CLI and MCP deploy_apply
// must fail with API_ERROR and 0 POST VM / 0 POST FIP / 0 PUT FIP / 0 POST SG.
func TestCLIAndMCP_HTTPDuplicateContradictoryFIPList_CannotBypassViaGetFIP(t *testing.T) {
	prevWait := deployplan.SSHPortWait
	prevDial := deployplan.DialSSH
	deployplan.SSHPortWait = time.Millisecond
	deployplan.DialSSH = func(context.Context, string, time.Duration) error { return errors.New("test no dial") }
	t.Cleanup(func() {
		deployplan.SSHPortWait = prevWait
		deployplan.DialSSH = prevDial
	})

	const (
		vmID      = "00000000-0000-4000-8000-000000000891"
		ifaceID   = "00000000-0000-4000-8000-000000000892"
		fipID     = "00000000-0000-4000-8000-000000000893"
		otherVMID = "00000000-0000-4000-8000-000000000899"
	)

	for _, order := range []struct {
		name          string
		attachedFirst bool
	}{
		{name: "free_then_attached", attachedFirst: false},
		{name: "attached_then_free", attachedFirst: true},
	} {
		t.Run(order.name, func(t *testing.T) {
			for _, surface := range []string{"cli", "mcp"} {
				t.Run(surface, func(t *testing.T) {
					world := withParityWorld(t)
					plan := makeCLIDeployPlan(t, world.dir, "plan-aa99bb88cc77", "http-dup-vm", true, []int{80, 8080})
					sf := &state.File{Version: state.CurrentVersion}
					sf.UpsertDeployment(state.DeploymentRecord{
						ID:              vmID,
						VMID:            vmID,
						VMName:          plan.VM.Name,
						FloatingIPID:    fipID,
						FloatingIPOwned: true,
						PlanID:          plan.PlanID,
						Source:          state.SourceDeployApply,
						ProjectID:       pvProject,
						Region:          pvZone,
						Status:          "creating",
						CreatedAt:       time.Now().Add(-time.Minute),
					})
					if err := state.Write(state.DefaultPath(world.dir), sf); err != nil {
						t.Fatal(err)
					}

					rt := &httpDupFIPRoundTripper{
						vmID:          vmID,
						vmName:        plan.VM.Name,
						ifaceID:       ifaceID,
						fipID:         fipID,
						fipName:       plan.VM.Name + "-fip",
						fipIP:         "203.0.113.191",
						otherVMID:     otherVMID,
						attachedFirst: order.attachedFirst,
					}
					adapter := provision.NewCloudRuAdapter(&http.Client{Transport: rt}, "https://compute.fixture.invalid")

					base := toolEngine
					toolEngine = func(over map[string]any) (*engine.Engine, error) {
						e, err := base(over)
						if err != nil {
							return nil, err
						}
						e.Cloud = adapter
						return e, nil
					}
					t.Cleanup(func() { toolEngine = base })

					if surface == "cli" {
						newProcess()
						code, out, errOut := runCLI(t, "", "deploy", "apply", plan.PlanID, "--vm-id", vmID, "--yes", "--json")
						if code != clerrors.ExitAPI {
							t.Fatalf("CLI exit=%d, want %d\nstdout=%s\nstderr=%s", code, clerrors.ExitAPI, out, errOut)
						}
						env := parseLastJSONLine(t, errOut)
						if env.Error.Reason != clerrors.CodeAPIError {
							t.Fatalf("CLI reason=%q, want %q\nstderr=%s", env.Error.Reason, clerrors.CodeAPIError, errOut)
						}
					} else {
						reg := tools.New(func(o map[string]any) (*engine.Engine, error) { return toolEngine(o) })
						reg.SetStateDir(world.dir)
						tl, ok := reg.Lookup("deploy_apply")
						if !ok {
							t.Fatal("deploy_apply tool not found")
						}
						text, isErr := tl.Handler(context.Background(), map[string]any{
							"plan_id":   plan.PlanID,
							"vm_id":     vmID,
							"confirmed": true,
						})
						if !isErr {
							t.Fatalf("MCP deploy_apply succeeded unexpectedly: %s", text)
						}
						var obj map[string]any
						if err := json.Unmarshal([]byte(text), &obj); err != nil {
							t.Fatalf("decode MCP error: %v (%s)", err, text)
						}
						if obj["reason"] != clerrors.CodeAPIError {
							t.Fatalf("MCP reason=%v, want %q (%s)", obj["reason"], clerrors.CodeAPIError, text)
						}
					}
					if rt.vmPosts.Load() != 0 || rt.fipPosts.Load() != 0 || rt.fipPuts.Load() != 0 || rt.sgRulePosts.Load() != 0 {
						t.Fatalf("unexpected writes (%s/%s): POST VM=%d POST FIP=%d PUT FIP=%d POST SG=%d, want 0/0/0/0",
							order.name, surface, rt.vmPosts.Load(), rt.fipPosts.Load(), rt.fipPuts.Load(), rt.sgRulePosts.Load())
					}
				})
			}
		})
	}
}

type cliPreviewFIPReadErrCloud struct {
	provision.CloudAPI
	vmID   string
	vmName string
	fipID  string
	fipErr error
}

func (c *cliPreviewFIPReadErrCloud) ListVMsInProject(context.Context, string) ([]*provision.VM, error) {
	return []*provision.VM{{ID: c.vmID, Name: c.vmName, Status: "active", CreatedAt: time.Now().Add(-time.Minute)}}, nil
}

func (c *cliPreviewFIPReadErrCloud) GetVM(_ context.Context, id string) (*provision.VM, error) {
	if id == c.vmID {
		return &provision.VM{ID: c.vmID, Name: c.vmName, Status: "active", CreatedAt: time.Now().Add(-time.Minute)}, nil
	}
	return nil, clerrors.New(clerrors.CodeVMNotFound, "not found", "")
}

func (c *cliPreviewFIPReadErrCloud) GetVMDetail(_ context.Context, id string) (*provision.VMDetail, error) {
	return &provision.VMDetail{
		ID: id, State: "active",
		Interfaces: []provision.VMInterface{{ID: "00000000-0000-4000-8000-000000000895", Primary: true, Type: "regular", State: "created"}},
	}, nil
}

func (c *cliPreviewFIPReadErrCloud) ListFloatingIPs(context.Context, string) ([]*provision.FloatingIP, error) {
	return []*provision.FloatingIP{}, nil
}

func (c *cliPreviewFIPReadErrCloud) GetFloatingIP(context.Context, string) (*provision.FloatingIP, error) {
	return nil, c.fipErr
}

// When CLI deploy apply preview has a recorded floating_ip_id, an empty FIP list,
// and GetFloatingIP fails (HTTP 403, API error, or timeout), --dry-run --json
// must not claim floating_ip_action="reuse" and must mark floating_ip_name_checked=false.
func TestCLI_DeployApply_PreviewRecordedFIPReadError_NotReuse(t *testing.T) {
	const (
		vmID  = "00000000-0000-4000-8000-000000000896"
		fipID = "00000000-0000-4000-8000-000000000897"
	)

	cases := []struct {
		name   string
		fipErr error
	}{
		{name: "http_403", fipErr: &provision.StatusError{Status: http.StatusForbidden}},
		{name: "api_error", fipErr: clerrors.New(clerrors.CodeAPIError, "backend failure", "")},
		{name: "timeout", fipErr: context.DeadlineExceeded},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			world := withParityWorld(t)
			plan := makeCLIDeployPlan(t, world.dir, "plan-bb11cc22dd33", "cli-prev-err", true, []int{80, 8080})
			sf := &state.File{Version: state.CurrentVersion}
			sf.UpsertDeployment(state.DeploymentRecord{
				ID:              vmID,
				VMID:            vmID,
				VMName:          plan.VM.Name,
				FloatingIPID:    fipID,
				FloatingIPOwned: true,
				PlanID:          plan.PlanID,
				Source:          state.SourceDeployApply,
				ProjectID:       pvProject,
				Region:          pvZone,
				Status:          "creating",
				CreatedAt:       time.Now().Add(-time.Minute),
			})
			if err := state.Write(state.DefaultPath(world.dir), sf); err != nil {
				t.Fatal(err)
			}

			cloud := &cliPreviewFIPReadErrCloud{
				vmID:   vmID,
				vmName: plan.VM.Name,
				fipID:  fipID,
				fipErr: tc.fipErr,
			}
			base := toolEngine
			toolEngine = func(over map[string]any) (*engine.Engine, error) {
				e, err := base(over)
				if err != nil {
					return nil, err
				}
				cloud.CloudAPI = e.Cloud
				e.Cloud = cloud
				return e, nil
			}
			t.Cleanup(func() { toolEngine = base })

			newProcess()
			code, out, errOut := runCLI(t, "", "deploy", "apply", plan.PlanID, "--vm-id", vmID, "--dry-run", "--json")
			if code != 0 {
				t.Fatalf("dry-run (%s) exit=%d, want 0\nstdout=%s\nstderr=%s", tc.name, code, out, errOut)
			}
			var env struct {
				Preview struct {
					Details struct {
						Preview struct {
							FloatingIPAction string   `json:"floating_ip_action"`
							Warnings         []string `json:"warnings"`
							Params           []struct {
								Key   string `json:"key"`
								Value any    `json:"value"`
							} `json:"params"`
						} `json:"preview"`
					} `json:"details"`
				} `json:"preview"`
			}
			if err := json.Unmarshal([]byte(out), &env); err != nil {
				t.Fatalf("decode dry-run JSON: %v\n%s", err, out)
			}
			if env.Preview.Details.Preview.FloatingIPAction == "reuse" {
				t.Fatalf("CLI dry-run (%s) falsely promised floating_ip_action=reuse:\n%s", tc.name, out)
			}
			foundUnchecked := false
			for _, p := range env.Preview.Details.Preview.Params {
				if p.Key == "floating_ip_name_checked" && p.Value == false {
					foundUnchecked = true
				}
			}
			if !foundUnchecked {
				t.Fatalf("CLI dry-run (%s) missing floating_ip_name_checked=false:\n%s", tc.name, out)
			}
			if len(env.Preview.Details.Preview.Warnings) == 0 {
				t.Fatalf("CLI dry-run (%s) missing warning for unreadable recorded FIP:\n%s", tc.name, out)
			}
		})
	}
}
