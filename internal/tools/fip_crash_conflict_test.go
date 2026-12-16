// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/floatingip"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

type crashSimError struct{}

type crashBoundaryCloud struct {
	*faultCloud
	mu                  sync.Mutex
	fipCreates          int
	fipDeletes          int
	createdFIPs         []*provision.FloatingIP
	stripDescription    bool
	crashOnCreateVM     atomic.Bool
	rejectCreateVM      atomic.Bool
	crashAfterFIPDetail atomic.Bool
	fipCreatedOnce      atomic.Bool
	pendingFIPOnCreate  bool
	onCreateVM          func()
	onAfterFIPDetail    func()
}

func (c *crashBoundaryCloud) CreateFloatingIP(ctx context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	c.mu.Lock()
	c.fipCreates++
	id := faultID(0x90 + c.fipCreates)
	f := &provision.FloatingIP{
		ID:        id,
		Name:      req.Name,
		IPAddress: "203.0.113.55",
		State:     "available",
	}
	if !c.stripDescription {
		f.Description = req.Description
	}
	if c.pendingFIPOnCreate {
		f.IPAddress = ""
		f.State = "creating"
	}
	c.createdFIPs = append(c.createdFIPs, f)
	c.mu.Unlock()
	c.fipCreatedOnce.Store(true)
	cp := *f
	return &cp, nil
}

func (c *crashBoundaryCloud) ListFloatingIPs(ctx context.Context, projectID string) ([]*provision.FloatingIP, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]*provision.FloatingIP, 0, len(c.createdFIPs))
	for _, f := range c.createdFIPs {
		cp := *f
		if c.stripDescription {
			cp.Description = ""
		}
		out = append(out, &cp)
	}
	return out, nil
}

func (c *crashBoundaryCloud) GetFloatingIP(ctx context.Context, id string) (*provision.FloatingIP, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, f := range c.createdFIPs {
		if f.ID == id {
			cp := *f
			return &cp, nil
		}
	}
	return nil, clierrors.Wrap(clierrors.CodeNotFound, "not found", "", &provision.StatusError{Status: 404})
}

func (c *crashBoundaryCloud) DeleteFloatingIP(ctx context.Context, id, projectID string) error {
	c.mu.Lock()
	c.fipDeletes++
	c.mu.Unlock()
	return nil
}

func (c *crashBoundaryCloud) CreateVM(ctx context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
	if c.onCreateVM != nil {
		c.onCreateVM()
	}
	if c.crashOnCreateVM.CompareAndSwap(true, false) {
		panic(crashSimError{})
	}
	if c.rejectCreateVM.Load() {
		return nil, clierrors.Wrap(clierrors.CodeAPIError, "VM creation refused", "", &provision.StatusError{Status: 400})
	}
	vm, err := c.faultCloud.CreateVM(ctx, req)
	if err == nil && len(req.Interfaces) > 0 && req.Interfaces[0].AttachExternalIPID != "" {
		c.mu.Lock()
		for _, f := range c.createdFIPs {
			if f.ID == req.Interfaces[0].AttachExternalIPID {
				f.State = "in_use"
				f.VM = json.RawMessage(`{"id":"` + vm.ID + `"}`)
			}
		}
		c.mu.Unlock()
	}
	return vm, err
}

func (c *crashBoundaryCloud) GetVMDetail(ctx context.Context, id string) (*provision.VMDetail, error) {
	if c.fipCreatedOnce.Load() && c.crashAfterFIPDetail.CompareAndSwap(true, false) {
		if c.onAfterFIPDetail != nil {
			c.onAfterFIPDetail()
		}
		panic(crashSimError{})
	}
	return c.faultCloud.GetVMDetail(ctx, id)
}

func runExpectingCrash(t *testing.T, fn func()) {
	t.Helper()
	var panicked any
	func() {
		defer func() {
			r := recover()
			if err, ok := r.(runtime.Error); ok {
				panic(err)
			}
			panicked = r
		}()
		fn()
	}()
	if _, ok := panicked.(crashSimError); !ok {
		t.Fatalf("expected simulated crash panic, got %#v", panicked)
	}
}

// Stopping the process right after POST /floating-ips returns 201 with an ID
// and retrying with the same arguments must keep total POST /floating-ips
// strictly at 1 across provision, deploy, and deploy_apply, even when
// ListFloatingIPs does not echo back the request description.
func TestFIPCrashRecovery_SinglePOST_ProvisionDeployAndApply(t *testing.T) {
	t.Run("provision", func(t *testing.T) {
		cloud := &crashBoundaryCloud{
			faultCloud:       &faultCloud{},
			stripDescription: true,
		}
		cloud.crashOnCreateVM.Store(true)
		r, dir := faultToolsRegistryOver(t, cloud)

		var persistedBeforeCreateVM string
		cloud.onCreateVM = func() {
			sf, err := state.Read(state.DefaultPath(dir))
			if err == nil && len(sf.LostFloatingIPs) == 1 {
				persistedBeforeCreateVM = sf.LostFloatingIPs[0].ID
			}
		}

		// Simulate abrupt termination on CreateVM right after FIP 201.
		runExpectingCrash(t, func() {
			_, _ = r.handlers["provision"](context.Background(), map[string]any{
				"name":      "qa-vm",
				"confirmed": true,
			})
		})
		if persistedBeforeCreateVM == "" {
			t.Fatal("provision did not persist created FIP ID to state before CreateVM")
		}
		if cloud.fipCreates != 1 {
			t.Fatalf("first run FIP POSTs = %d, want 1", cloud.fipCreates)
		}

		// Retry with a prepared 400 VM refusal: must reuse persisted ID (0 new POST FIPs, 0 DELETE).
		cloud.rejectCreateVM.Store(true)
		r2, _ := faultToolsRegistryOverDir(t, cloud, dir)
		_, isErr := r2.handlers["provision"](context.Background(), map[string]any{
			"name":      "qa-vm",
			"confirmed": true,
		})
		if !isErr {
			t.Fatal("retry unexpectedly succeeded despite 400 VM refusal")
		}
		if cloud.fipCreates != 1 {
			t.Fatalf("total FIP POSTs after crash + retry = %d, want 1", cloud.fipCreates)
		}
		if cloud.fipDeletes != 0 {
			t.Fatalf("unexpected DeleteFloatingIP calls on reused FIP = %d, want 0", cloud.fipDeletes)
		}

		// Second retry succeeds: still 1 total FIP POST, and receipt is cleared on success.
		cloud.rejectCreateVM.Store(false)
		r3, _ := faultToolsRegistryOverDir(t, cloud, dir)
		text, isErr := r3.handlers["provision"](context.Background(), map[string]any{
			"name":      "qa-vm",
			"confirmed": true,
		})
		if isErr {
			t.Fatalf("second retry failed: %s", text)
		}
		if cloud.fipCreates != 1 {
			t.Fatalf("total FIP POSTs after crash + 2 retries = %d, want 1", cloud.fipCreates)
		}
		sf, err := state.Read(state.DefaultPath(dir))
		if err != nil {
			t.Fatal(err)
		}
		if len(sf.LostFloatingIPs) != 0 {
			t.Fatalf("expected boot FIP receipt cleared after VM creation, got %+v", sf.LostFloatingIPs)
		}
	})

	t.Run("deploy", func(t *testing.T) {
		deployDir := t.TempDir()
		composePath := filepath.Join(deployDir, "docker-compose.yml")
		if err := os.WriteFile(composePath, []byte("services:\n  web:\n    image: nginx:1.27\n    ports:\n      - \"80:80\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cloud := &crashBoundaryCloud{
			faultCloud:       &faultCloud{},
			stripDescription: true,
		}
		cloud.crashOnCreateVM.Store(true)

		var persistedBeforeCreateVM string
		cloud.onCreateVM = func() {
			sf, err := state.Read(state.DefaultPath(deployDir))
			if err == nil && len(sf.LostFloatingIPs) == 1 {
				persistedBeforeCreateVM = sf.LostFloatingIPs[0].ID
			}
		}

		newDeployEngine := func() *engine.Engine {
			return &engine.Engine{
				Config: config.Config{
					ProjectID:   faultProject,
					ProjectName: "crash-demo",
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
				Timings: engine.Timings{
					VMPollInterval:    time.Millisecond,
					VMPollTimeout:     time.Minute,
					FIPPollInterval:   time.Millisecond,
					IfacePollInterval: time.Millisecond,
					FIPRetryInterval:  time.Millisecond,
					FIPLookupInterval: time.Millisecond,
				},
			}
		}

		runExpectingCrash(t, func() {
			_ = newDeployEngine().Deploy(context.Background(), engine.DeployOptions{
				ComposeFile: composePath,
				Yes:         true,
			})
		})
		if persistedBeforeCreateVM == "" {
			t.Fatal("deploy did not persist created FIP ID to state before CreateVM")
		}
		if cloud.fipCreates != 1 {
			t.Fatalf("first deploy FIP POSTs = %d, want 1", cloud.fipCreates)
		}

		// Retry with a prepared 400 VM refusal: must reuse persisted ID (0 new POST FIPs, 0 DELETE).
		cloud.rejectCreateVM.Store(true)
		err := newDeployEngine().Deploy(context.Background(), engine.DeployOptions{
			ComposeFile: composePath,
			Yes:         true,
		})
		if err == nil {
			t.Fatal("deploy retry unexpectedly succeeded despite 400 VM refusal")
		}
		if cloud.fipCreates != 1 {
			t.Fatalf("total deploy FIP POSTs after crash + retry = %d, want 1", cloud.fipCreates)
		}
		if cloud.fipDeletes != 0 {
			t.Fatalf("unexpected deploy DeleteFloatingIP calls = %d, want 0", cloud.fipDeletes)
		}
	})

	t.Run("deploy_with_deployment_view", func(t *testing.T) {
		deployDir := t.TempDir()
		composePath := filepath.Join(deployDir, "docker-compose.yml")
		if err := os.WriteFile(composePath, []byte("services:\n  web:\n    image: nginx:1.27\n    ports:\n      - \"80:80\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		// Seed a foreign-project receipt to verify DeploymentView updates our
		// project's exact FIP ID without disturbing other projects' receipts.
		foreignMark := state.LostFloatingIP{
			Name:      "other-project-fip",
			Attempt:   "evo-fip-other",
			ID:        faultID(0xfe),
			ProjectID: "00000000-0000-4000-8000-0000000000ff",
			VMName:    "other-vm",
		}
		if err := state.Write(state.DefaultPath(deployDir), &state.File{
			Version:         state.CurrentVersion,
			LostFloatingIPs: []state.LostFloatingIP{foreignMark},
		}); err != nil {
			t.Fatal(err)
		}

		cloud := &crashBoundaryCloud{
			faultCloud:       &faultCloud{},
			stripDescription: true,
		}
		cloud.crashOnCreateVM.Store(true)

		var persistedBeforeCreateVM string
		cloud.onCreateVM = func() {
			sf, err := state.Read(state.DefaultPath(deployDir))
			if err != nil {
				return
			}
			for _, m := range sf.LostFloatingIPs {
				if projectscope.Canonical(m.ProjectID) == projectscope.Canonical(faultProject) {
					persistedBeforeCreateVM = m.ID
				}
			}
		}

		newScopedDeployEngine := func() *engine.Engine {
			sf, err := state.Read(state.DefaultPath(deployDir))
			if err != nil {
				t.Fatal(err)
			}
			view := sf.ProjectView(func(id string) bool {
				return projectscope.Canonical(id) == projectscope.Canonical(faultProject)
			})
			return &engine.Engine{
				Config: config.Config{
					ProjectID:   faultProject,
					ProjectName: "crash-demo",
					Region:      faultZone,
					ImageID:     faultImage,
					Flavor:      "auto",
					KeyID:       "k",
					Secret:      "s",
					ComposeFile: composePath,
				},
				Auth:           staticToken{},
				Cloud:          cloud,
				Printer:        output.NewWithWriter(&bytes.Buffer{}, output.ModeText, false),
				StateDir:       deployDir,
				DeploymentView: view,
				Timings: engine.Timings{
					VMPollInterval:    time.Millisecond,
					VMPollTimeout:     time.Minute,
					FIPPollInterval:   time.Millisecond,
					IfacePollInterval: time.Millisecond,
					FIPRetryInterval:  time.Millisecond,
					FIPLookupInterval: time.Millisecond,
				},
			}
		}

		runExpectingCrash(t, func() {
			_ = newScopedDeployEngine().Deploy(context.Background(), engine.DeployOptions{
				ComposeFile: composePath,
				Yes:         true,
			})
		})
		if persistedBeforeCreateVM == "" {
			t.Fatal("deploy with DeploymentView did not persist exact FIP ID before CreateVM")
		}
		if cloud.fipCreates != 1 {
			t.Fatalf("first scoped deploy FIP POSTs = %d, want 1", cloud.fipCreates)
		}

		// Restart with DeploymentView and stripped description: must reuse exact ID with 1 POST and 0 DELETE.
		cloud.rejectCreateVM.Store(true)
		err := newScopedDeployEngine().Deploy(context.Background(), engine.DeployOptions{
			ComposeFile: composePath,
			Yes:         true,
		})
		if err == nil {
			t.Fatal("scoped deploy retry unexpectedly succeeded despite 400 VM refusal")
		}
		if cloud.fipCreates != 1 {
			t.Fatalf("total scoped deploy FIP POSTs after crash + retry = %d, want 1", cloud.fipCreates)
		}
		if cloud.fipDeletes != 0 {
			t.Fatalf("unexpected scoped deploy DeleteFloatingIP calls = %d, want 0", cloud.fipDeletes)
		}
		sfAfter, err := state.Read(state.DefaultPath(deployDir))
		if err != nil {
			t.Fatal(err)
		}
		hasForeign := false
		for _, m := range sfAfter.LostFloatingIPs {
			if m.ID == foreignMark.ID && m.ProjectID == foreignMark.ProjectID {
				hasForeign = true
			}
		}
		if !hasForeign {
			t.Fatalf("foreign project receipt was lost under DeploymentView: %+v", sfAfter.LostFloatingIPs)
		}
	})

	t.Run("deploy_apply", func(t *testing.T) {
		cloud := &crashBoundaryCloud{
			faultCloud:         &faultCloud{},
			stripDescription:   true,
			pendingFIPOnCreate: true,
		}
		cloud.crashAfterFIPDetail.Store(true)
		r, dir := faultToolsRegistryOver(t, cloud)

		plan := &deployplan.Plan{
			PlanID:    "plan-112233445566",
			CreatedAt: time.Now().Add(-time.Minute),
			ExpiresAt: time.Now().Add(time.Hour),
			ProjectID: faultProject,
			VM: deployplan.VMSpec{
				Name:   "qa-vm",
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
			SSH:        deployplan.SSHSpec{Login: "user1"},
			PublicKey:  "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest test@test",
			MetaStatic: map[string]string{"public_key": "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest test@test"},
		}
		if err := deployplan.Save(dir, plan); err != nil {
			t.Fatal(err)
		}

		var persistedBeforeNextRead string
		cloud.onAfterFIPDetail = func() {
			sf, err := state.Read(state.DefaultPath(dir))
			if err == nil && len(sf.Deployments) == 1 {
				persistedBeforeNextRead = sf.Deployments[0].FloatingIPID
			}
		}

		// Simulate abrupt termination on the follow-up VM detail read right after FIP 201.
		runExpectingCrash(t, func() {
			_, _ = r.handlers["deploy_apply"](context.Background(), map[string]any{
				"plan_id":   plan.PlanID,
				"confirmed": true,
			})
		})
		if persistedBeforeNextRead == "" {
			t.Fatal("deploy_apply did not persist created FIP ID before the next network call")
		}
		if cloud.fipCreates != 1 {
			t.Fatalf("first deploy_apply FIP POSTs = %d, want 1", cloud.fipCreates)
		}

		// Retry deploy_apply in a fresh registry (simulating restarted process):
		// must continue the persisted FIP ID with 0 additional POST /floating-ips.
		r2, _ := faultToolsRegistryOverDir(t, cloud, dir)
		text, isErr := r2.handlers["deploy_apply"](context.Background(), map[string]any{
			"plan_id":   plan.PlanID,
			"confirmed": true,
		})
		if !isErr {
			t.Fatalf("expected pending FIP error while FIP is still creating, got %s", text)
		}
		if cloud.fipCreates != 1 {
			t.Fatalf("total deploy_apply FIP POSTs after crash + retry = %d, want 1", cloud.fipCreates)
		}
		if len(cloud.createdFIPs) != 1 {
			t.Fatalf("created FIPs in mock = %d, want 1", len(cloud.createdFIPs))
		}
	})
}

func faultToolsRegistryOverDir(t *testing.T, cloud provision.CloudAPI, dir string) (*Registry, string) {
	t.Helper()
	r := New(func(overrides map[string]any) (*engine.Engine, error) {
		return &engine.Engine{
			Config: config.Config{
				ProjectID: faultProject,
				Region:    faultZone,
				ImageID:   faultImage,
				Flavor:    "low-1-1",
				DiskSize:  10,
				KeyID:     "k",
				Secret:    "s",
			},
			Auth:      staticToken{},
			Cloud:     cloud,
			Printer:   output.NewWithWriter(&bytes.Buffer{}, output.ModeText, false),
			StateDir:  dir,
			SSHKeyPEM: []byte("fake-key"),
			SSHPubKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest test@test",
			Timings:   faultToolsTimings(),
		}, nil
	})
	r.SetStateDir(dir)
	return r, dir
}

type conflict404Cloud struct {
	*faultCloud
	mu            sync.Mutex
	fipID         string
	fipState      string // "pending", "other_vm", "gone"
	otherVMID     string
	fipCreates    int
	fipDeletes    int
	createdFIPIDs []string
}

func (c *conflict404Cloud) CreateFloatingIP(ctx context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.fipCreates++
	id := c.fipID
	if c.fipCreates > 1 {
		id = faultID(0x70 + c.fipCreates)
	}
	c.createdFIPIDs = append(c.createdFIPIDs, id)
	return &provision.FloatingIP{
		ID:    id,
		Name:  req.Name,
		State: "creating",
	}, nil
}

func (c *conflict404Cloud) GetFloatingIP(ctx context.Context, id string) (*provision.FloatingIP, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if id == c.fipID {
		switch c.fipState {
		case "pending":
			return &provision.FloatingIP{ID: c.fipID, Name: "qa-vm-fip", State: "creating"}, nil
		case "other_vm":
			return &provision.FloatingIP{
				ID:        c.fipID,
				Name:      "qa-vm-fip",
				IPAddress: "192.0.2.14",
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + c.otherVMID + `"}`),
			}, nil
		case "other_iface":
			return &provision.FloatingIP{
				ID:        c.fipID,
				Name:      "qa-vm-fip",
				IPAddress: "192.0.2.14",
				State:     "in_use",
				Interface: json.RawMessage(`{"id":"iface-other-foreign"}`),
			}, nil
		case "nat_gw":
			return &provision.FloatingIP{
				ID:         c.fipID,
				Name:       "qa-vm-fip",
				IPAddress:  "192.0.2.14",
				State:      "in_use",
				NATGateway: json.RawMessage(`{"id":"nat-gw-1"}`),
			}, nil
		case "gone":
			return nil, clierrors.Wrap(clierrors.CodeNotFound, "not found", "", &provision.StatusError{Status: 404})
		}
	}
	return nil, clierrors.Wrap(clierrors.CodeNotFound, "not found", "", &provision.StatusError{Status: 404})
}

func (c *conflict404Cloud) ListFloatingIPs(ctx context.Context, projectID string) ([]*provision.FloatingIP, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.fipCreates == 0 || c.fipState == "gone" {
		return nil, nil
	}
	f, err := func() (*provision.FloatingIP, error) {
		switch c.fipState {
		case "pending":
			return &provision.FloatingIP{ID: c.fipID, Name: "qa-vm-fip", State: "creating"}, nil
		case "other_vm":
			return &provision.FloatingIP{
				ID:        c.fipID,
				Name:      "qa-vm-fip",
				IPAddress: "192.0.2.14",
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + c.otherVMID + `"}`),
			}, nil
		case "other_iface":
			return &provision.FloatingIP{
				ID:        c.fipID,
				Name:      "qa-vm-fip",
				IPAddress: "192.0.2.14",
				State:     "in_use",
				Interface: json.RawMessage(`{"id":"iface-other-foreign"}`),
			}, nil
		case "nat_gw":
			return &provision.FloatingIP{
				ID:         c.fipID,
				Name:       "qa-vm-fip",
				IPAddress:  "192.0.2.14",
				State:      "in_use",
				NATGateway: json.RawMessage(`{"id":"nat-gw-1"}`),
			}, nil
		default:
			return nil, nil
		}
	}()
	if err != nil || f == nil {
		return nil, err
	}
	return []*provision.FloatingIP{f}, nil
}

func (c *conflict404Cloud) DeleteFloatingIP(ctx context.Context, id, projectID string) error {
	c.mu.Lock()
	c.fipDeletes++
	c.mu.Unlock()
	return nil
}

// Recorded floating_ip_id -> observed bound to another VM -> subsequent 404:
// conflict state and original floating_ip_id must persist across the 404 with
// 0 new POST /floating-ips and 0 DELETE on the conflicting address.
func TestDeployApply_RecordedFIPConflict_Survives404(t *testing.T) {
	origFIPID := faultID(0x13)
	otherVMID := faultID(0xee)
	cloud := &conflict404Cloud{
		faultCloud: &faultCloud{},
		fipID:      origFIPID,
		fipState:   "pending",
		otherVMID:  otherVMID,
	}
	r, dir := faultToolsRegistryOver(t, cloud)

	plan := &deployplan.Plan{
		PlanID:    "plan-aabbccddeeff",
		CreatedAt: time.Now().Add(-time.Minute),
		ExpiresAt: time.Now().Add(time.Hour),
		ProjectID: faultProject,
		VM: deployplan.VMSpec{
			Name:   "qa-vm",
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
		SSH:        deployplan.SSHSpec{Login: "user1"},
		PublicKey:  "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest test@test",
		MetaStatic: map[string]string{"public_key": "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest test@test"},
	}
	if err := deployplan.Save(dir, plan); err != nil {
		t.Fatal(err)
	}

	// Step 1: initial apply creates origFIPID with unconfirmed attachment and records it.
	text1, isErr1 := r.handlers["deploy_apply"](context.Background(), map[string]any{
		"plan_id":   plan.PlanID,
		"confirmed": true,
	})
	if !isErr1 {
		t.Fatalf("step 1 unexpectedly succeeded: %s", text1)
	}
	sf1, err := state.Read(state.DefaultPath(dir))
	if err != nil || len(sf1.Deployments) != 1 || sf1.Deployments[0].FloatingIPID != origFIPID {
		t.Fatalf("step 1 state = %+v (%v), want recorded FloatingIPID %q", sf1, err, origFIPID)
	}

	// Step 2: origFIPID is now observed bound to another VM.
	cloud.mu.Lock()
	cloud.fipState = "other_vm"
	cloud.mu.Unlock()

	r2, _ := faultToolsRegistryOverDir(t, cloud, dir)
	text2, isErr2 := r2.handlers["deploy_apply"](context.Background(), map[string]any{
		"plan_id":   plan.PlanID,
		"confirmed": true,
	})
	if !isErr2 {
		t.Fatalf("step 2 unexpectedly succeeded: %s", text2)
	}
	sf2, err := state.Read(state.DefaultPath(dir))
	if err != nil || len(sf2.Deployments) != 1 || sf2.Deployments[0].FloatingIPID != origFIPID || !sf2.Deployments[0].FloatingIPConflict {
		t.Fatalf("step 2 state = %+v (%v), want FloatingIPID=%q and FloatingIPConflict=true", sf2, err, origFIPID)
	}

	// Step 3: origFIPID disappears from reads (404). Retry must NOT create a new FIP or overwrite origFIPID.
	cloud.mu.Lock()
	cloud.fipState = "gone"
	cloud.mu.Unlock()

	r3, _ := faultToolsRegistryOverDir(t, cloud, dir)
	text3, isErr3 := r3.handlers["deploy_apply"](context.Background(), map[string]any{
		"plan_id":   plan.PlanID,
		"confirmed": true,
	})
	if !isErr3 {
		t.Fatalf("step 3 unexpectedly succeeded: %s", text3)
	}
	var ans3 map[string]any
	_ = json.Unmarshal([]byte(text3), &ans3)
	if ans3["reason"] != clierrors.CodeVMProvisionFailed || ans3["floating_ip_id"] != origFIPID {
		t.Fatalf("step 3 answer = %s, want VM_PROVISION_FAILED with floating_ip_id=%q", text3, origFIPID)
	}
	if cloud.fipCreates != 1 {
		t.Fatalf("total CreateFloatingIP calls = %d (%v), want 1 (must not create a second FIP after conflict+404)", cloud.fipCreates, cloud.createdFIPIDs)
	}
	if cloud.fipDeletes != 0 {
		t.Fatalf("DeleteFloatingIP calls = %d, want 0", cloud.fipDeletes)
	}
	sf3, err := state.Read(state.DefaultPath(dir))
	if err != nil || len(sf3.Deployments) != 1 || sf3.Deployments[0].FloatingIPID != origFIPID || !sf3.Deployments[0].FloatingIPConflict {
		t.Fatalf("step 3 state = %+v (%v), want original FloatingIPID=%q and FloatingIPConflict=true preserved", sf3, err, origFIPID)
	}

	// Step 4: origFIPID reappears bound to another VM, then user runs targeted destroy.
	// Destroy must send 0 DELETE for the conflicting FIP, keep the receipt, and report partial/cleanup_pending.
	cloud.mu.Lock()
	cloud.fipState = "other_vm"
	cloud.mu.Unlock()
	vmID := sf3.Deployments[0].VMID
	r4, _ := faultToolsRegistryOverDir(t, cloud, dir)
	destroyText, destroyErr := r4.handlers["destroy"](context.Background(), map[string]any{
		"vm_id":      vmID,
		"release_ip": true,
		"confirmed":  true,
	})
	if destroyErr {
		t.Fatalf("step 4 destroy returned hard error: %s", destroyText)
	}
	if cloud.fipDeletes != 0 {
		t.Fatalf("step 4 DeleteFloatingIP calls = %d, want 0 for conflicting FIP bound to another VM", cloud.fipDeletes)
	}
	var destroyAns map[string]any
	if err := json.Unmarshal([]byte(destroyText), &destroyAns); err != nil {
		t.Fatalf("unmarshal destroy answer: %v\n%s", err, destroyText)
	}
	if destroyAns["status"] != "partial" || destroyAns["cleanup_pending"] != true || destroyAns["floating_ip_id"] != origFIPID {
		t.Fatalf("step 4 destroy answer = %s, want status=partial cleanup_pending=true floating_ip_id=%q", destroyText, origFIPID)
	}
	if warn, _ := destroyAns["warning"].(string); warn == "" {
		t.Fatalf("step 4 destroy missing explicit conflict warning: %s", destroyText)
	}
	sf4, err := state.Read(state.DefaultPath(dir))
	if err != nil || len(sf4.Deployments) != 1 || sf4.Deployments[0].FloatingIPID != origFIPID || !sf4.Deployments[0].FloatingIPConflict {
		t.Fatalf("step 4 state = %+v (%v), want conflicting FIP receipt %q preserved", sf4, err, origFIPID)
	}
}

type nestedNoStateConflictCloud struct {
	*conflict404Cloud
	includeNestedNoState bool
	nestedOnlyAfterFIP   bool
	onBeforeSGCall       func()
	onBeforeGetFIP       func()
	sgCalls              int
}

func (c *nestedNoStateConflictCloud) GetFloatingIP(ctx context.Context, id string) (*provision.FloatingIP, error) {
	c.mu.Lock()
	hook := c.onBeforeGetFIP
	c.mu.Unlock()
	if hook != nil {
		hook()
	}
	return c.conflict404Cloud.GetFloatingIP(ctx, id)
}

func (c *nestedNoStateConflictCloud) ListSecurityGroupRules(ctx context.Context, sgID string) ([]*provision.SGRule, error) {
	c.mu.Lock()
	c.sgCalls++
	hook := c.onBeforeSGCall
	c.mu.Unlock()
	if hook != nil {
		hook()
	}
	return c.conflict404Cloud.ListSecurityGroupRules(ctx, sgID)
}

func (c *nestedNoStateConflictCloud) AddSecurityGroupRule(ctx context.Context, projectID, sgID string, rule provision.SGRule) (*provision.SGRule, error) {
	c.mu.Lock()
	c.sgCalls++
	hook := c.onBeforeSGCall
	c.mu.Unlock()
	if hook != nil {
		hook()
	}
	return c.conflict404Cloud.AddSecurityGroupRule(ctx, projectID, sgID, rule)
}

func (c *nestedNoStateConflictCloud) GetVMDetail(ctx context.Context, id string) (*provision.VMDetail, error) {
	detail, err := c.conflict404Cloud.GetVMDetail(ctx, id)
	if err != nil || detail == nil {
		return detail, err
	}
	c.mu.Lock()
	include := c.includeNestedNoState && (!c.nestedOnlyAfterFIP || c.fipCreates > 0)
	fipID := c.fipID
	c.mu.Unlock()
	if include && len(detail.Interfaces) > 0 {
		detail.Interfaces[0].FloatingIP = &provision.IfaceFloatingIP{
			ID:        fipID,
			IPAddress: "192.0.2.14",
		}
	}
	return detail, nil
}

// Nested interface FIP with empty state/status (EffectiveState() == "") plus
// full FIP card in_use on another VM must persist floating_ip_conflict=true;
// on subsequent GET FIP 404, retry deploy_apply must send 0 second POST FIPs
// and preserve the original floating_ip_id, plan, and floating_ip_conflict=true.
func TestDeployApply_NestedFIPNoEffectiveState_ConflictSurvives404(t *testing.T) {
	origFIPID := faultID(0x14)
	otherVMID := faultID(0xef)
	base := &conflict404Cloud{
		faultCloud: &faultCloud{},
		fipID:      origFIPID,
		fipState:   "pending",
		otherVMID:  otherVMID,
	}
	cloud := &nestedNoStateConflictCloud{conflict404Cloud: base}
	r, dir := faultToolsRegistryOver(t, cloud)

	plan := &deployplan.Plan{
		PlanID:    "plan-112233445566",
		CreatedAt: time.Now().Add(-time.Minute),
		ExpiresAt: time.Now().Add(time.Hour),
		ProjectID: faultProject,
		VM: deployplan.VMSpec{
			Name:   "qa-vm",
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
		SSH:        deployplan.SSHSpec{Login: "user1"},
		PublicKey:  "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest test@test",
		MetaStatic: map[string]string{"public_key": "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest test@test"},
	}
	if err := deployplan.Save(dir, plan); err != nil {
		t.Fatal(err)
	}

	// Step 1: initial apply creates origFIPID (pending) and saves it.
	text1, isErr1 := r.handlers["deploy_apply"](context.Background(), map[string]any{
		"plan_id":   plan.PlanID,
		"confirmed": true,
	})
	if !isErr1 {
		t.Fatalf("step 1 unexpectedly succeeded: %s", text1)
	}
	sf1, err := state.Read(state.DefaultPath(dir))
	if err != nil || len(sf1.Deployments) != 1 || sf1.Deployments[0].FloatingIPID != origFIPID {
		t.Fatalf("step 1 state = %+v (%v), want recorded FloatingIPID %q", sf1, err, origFIPID)
	}

	// Step 2: GetVMDetail returns nested interface FIP with empty state/status,
	// while full GET FIP reports in_use on otherVMID.
	base.mu.Lock()
	base.fipState = "other_vm"
	cloud.includeNestedNoState = true
	base.mu.Unlock()

	r2, _ := faultToolsRegistryOverDir(t, cloud, dir)
	text2, isErr2 := r2.handlers["deploy_apply"](context.Background(), map[string]any{
		"plan_id":   plan.PlanID,
		"confirmed": true,
	})
	if !isErr2 {
		t.Fatalf("step 2 unexpectedly succeeded: %s", text2)
	}
	sf2, err := state.Read(state.DefaultPath(dir))
	if err != nil || len(sf2.Deployments) != 1 || sf2.Deployments[0].FloatingIPID != origFIPID || !sf2.Deployments[0].FloatingIPConflict {
		t.Fatalf("step 2 state = %+v (%v), want FloatingIPID=%q and FloatingIPConflict=true", sf2, err, origFIPID)
	}
	if _, err := deployplan.Load(dir, plan.PlanID); err != nil {
		t.Fatalf("step 2 dropped plan: %v", err)
	}

	// Step 3: GET FIP now returns 404 and detail no longer lists the FIP.
	// Retry must send 0 new POST FIPs, keep origFIPID, keep plan, and keep FloatingIPConflict=true.
	base.mu.Lock()
	base.fipState = "gone"
	cloud.includeNestedNoState = false
	base.mu.Unlock()

	r3, _ := faultToolsRegistryOverDir(t, cloud, dir)
	text3, isErr3 := r3.handlers["deploy_apply"](context.Background(), map[string]any{
		"plan_id":   plan.PlanID,
		"confirmed": true,
	})
	if !isErr3 {
		t.Fatalf("step 3 unexpectedly succeeded: %s", text3)
	}
	var ans3 map[string]any
	_ = json.Unmarshal([]byte(text3), &ans3)
	if ans3["reason"] != clierrors.CodeVMProvisionFailed || ans3["floating_ip_id"] != origFIPID {
		t.Fatalf("step 3 answer = %s, want VM_PROVISION_FAILED with floating_ip_id=%q", text3, origFIPID)
	}
	if base.fipCreates != 1 {
		t.Fatalf("CreateFloatingIP calls = %d (%v), want 1 (0 second POST FIPs)", base.fipCreates, base.createdFIPIDs)
	}
	if _, err := deployplan.Load(dir, plan.PlanID); err != nil {
		t.Fatalf("step 3 dropped plan: %v", err)
	}
	sf3, err := state.Read(state.DefaultPath(dir))
	if err != nil || len(sf3.Deployments) != 1 || sf3.Deployments[0].FloatingIPID != origFIPID || !sf3.Deployments[0].FloatingIPConflict {
		t.Fatalf("step 3 state = %+v (%v), want original FloatingIPID=%q and FloatingIPConflict=true preserved", sf3, err, origFIPID)
	}
}

// Two-step deploy_apply regression: when the FIRST verification read right
// after POST /api/v1/floating-ips (floatingip.Reserve) observes a confirmed
// foreign binding on the full FIP card (bound to another VM, mismatched
// interface, or NAT gateway — with or without an empty-state nested card on
// GetVMDetail), call 1 must already persist floating_ip_conflict=true with the
// original ID and keep the plan. On call 2, when GET FIP returns 404, total
// writes must remain strictly 1 POST VM and 1 POST FIP (0 second POST FIPs).
func TestDeployApply_FirstCallPostReserveConflict_Survives404(t *testing.T) {
	origLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(origLang) })

	for _, tc := range []struct {
		name        string
		fipState    string
		withNested  bool
		planSuffix  string
		fipIDOffset int
	}{
		{name: "nested_no_state_and_other_vm", fipState: "other_vm", withNested: true, planSuffix: "11", fipIDOffset: 0x21},
		{name: "direct_get_other_vm", fipState: "other_vm", withNested: false, planSuffix: "12", fipIDOffset: 0x22},
		{name: "direct_get_other_iface", fipState: "other_iface", withNested: false, planSuffix: "13", fipIDOffset: 0x23},
		{name: "direct_get_nat_gateway", fipState: "nat_gw", withNested: false, planSuffix: "14", fipIDOffset: 0x24},
	} {
		for _, lang := range []string{i18n.EN, i18n.RU} {
			t.Run(tc.name+"/"+lang, func(t *testing.T) {
				i18n.SetLang(lang)
				origFIPID := faultID(tc.fipIDOffset)
				otherVMID := faultID(0xe0 + tc.fipIDOffset - 0x20)
				fc := &faultCloud{}
				base := &conflict404Cloud{
					faultCloud: fc,
					fipID:      origFIPID,
					fipState:   tc.fipState,
					otherVMID:  otherVMID,
				}
				cloud := &nestedNoStateConflictCloud{
					conflict404Cloud:     base,
					includeNestedNoState: tc.withNested,
					nestedOnlyAfterFIP:   true,
				}
				r, dir := faultToolsRegistryOver(t, cloud)

				var sawConflictBeforeSG bool
				var sawFIPIDBeforeSG string
				var sgHookRan bool
				cloud.onBeforeSGCall = func() {
					if sgHookRan {
						return
					}
					sgHookRan = true
					sfNow, rerr := state.Read(state.DefaultPath(dir))
					if rerr != nil {
						t.Errorf("read state before SG call: %v", rerr)
						return
					}
					if len(sfNow.Deployments) == 1 {
						sawFIPIDBeforeSG = sfNow.Deployments[0].FloatingIPID
						sawConflictBeforeSG = sfNow.Deployments[0].FloatingIPConflict
					}
				}

				plan := &deployplan.Plan{
					PlanID:    "plan-aa11bb22cc" + tc.planSuffix,
					CreatedAt: time.Now().Add(-time.Minute),
					ExpiresAt: time.Now().Add(time.Hour),
					ProjectID: faultProject,
					VM: deployplan.VMSpec{
						Name:   "qa-vm",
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
					Ports:      []int{80},
					SSH:        deployplan.SSHSpec{Login: "user1"},
					PublicKey:  "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest test@test",
					MetaStatic: map[string]string{"public_key": "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest test@test"},
				}
				if err := deployplan.Save(dir, plan); err != nil {
					t.Fatal(err)
				}

				// Step 1: creates VM and calls POST /floating-ips; immediate verification
				// read sees full card conflict and must persist FloatingIPConflict=true
				// BEFORE the next cloud operation (security groups).
				text1, isErr1 := r.handlers["deploy_apply"](context.Background(), map[string]any{
					"plan_id":   plan.PlanID,
					"confirmed": true,
				})
				if !isErr1 {
					t.Fatalf("step 1 unexpectedly succeeded: %s", text1)
				}
				if !sgHookRan || !sawConflictBeforeSG || sawFIPIDBeforeSG != origFIPID {
					t.Fatalf("before SG call: sgHookRan=%v FloatingIPConflict=%v FloatingIPID=%q, want true, true, %q", sgHookRan, sawConflictBeforeSG, sawFIPIDBeforeSG, origFIPID)
				}
				var ans1 map[string]any
				if err := json.Unmarshal([]byte(text1), &ans1); err != nil {
					t.Fatalf("step 1 unmarshal: %v\n%s", err, text1)
				}
				errMsg1, _ := ans1["error"].(string)
				note1, _ := ans1["note"].(string)
				if lang == i18n.EN {
					for label, txt := range map[string]string{"error": errMsg1, "note": note1} {
						if strings.Contains(strings.ToLower(txt), "no new floating ip was created") {
							t.Fatalf("step 1 EN %s falsely claims no new FIP was created: %q", label, txt)
						}
						if !strings.Contains(txt, "was created") || !strings.Contains(txt, "not confirmed") || !strings.Contains(txt, "may incur charges") || !strings.Contains(txt, "ID is saved") {
							t.Fatalf("step 1 EN %s missing created/billed/saved diagnostic: %q", label, txt)
						}
					}
				} else {
					for label, txt := range map[string]string{"error": errMsg1, "note": note1} {
						if strings.Contains(txt, "не создавался") {
							t.Fatalf("step 1 RU %s falsely claims no new FIP was created: %q", label, txt)
						}
						if !strings.Contains(txt, "создан") || !strings.Contains(txt, "не подтверждена") || !strings.Contains(txt, "может оплачиваться") || !strings.Contains(txt, "ID сохранён") {
							t.Fatalf("step 1 RU %s missing created/billed/saved diagnostic: %q", label, txt)
						}
					}
				}
				if _, err := deployplan.Load(dir, plan.PlanID); err != nil {
					t.Fatalf("step 1 dropped plan: %v", err)
				}
				sf1, err := state.Read(state.DefaultPath(dir))
				if err != nil || len(sf1.Deployments) != 1 || sf1.Deployments[0].FloatingIPID != origFIPID || !sf1.Deployments[0].FloatingIPConflict {
					t.Fatalf("step 1 state = %+v (%v), want FloatingIPID=%q and FloatingIPConflict=true", sf1, err, origFIPID)
				}

				// Step 2: GET FIP now returns 404 (and detail no longer lists the FIP).
				// Retry must send 0 second POST FIPs, preserve origFIPID/conflict/plan,
				// and state that no new floating IP was created on retry.
				base.mu.Lock()
				base.fipState = "gone"
				cloud.includeNestedNoState = false
				base.mu.Unlock()

				r2, _ := faultToolsRegistryOverDir(t, cloud, dir)
				text2, isErr2 := r2.handlers["deploy_apply"](context.Background(), map[string]any{
					"plan_id":   plan.PlanID,
					"confirmed": true,
				})
				if !isErr2 {
					t.Fatalf("step 2 unexpectedly succeeded: %s", text2)
				}
				var ans2 map[string]any
				_ = json.Unmarshal([]byte(text2), &ans2)
				if ans2["reason"] != clierrors.CodeVMProvisionFailed || ans2["floating_ip_id"] != origFIPID {
					t.Fatalf("step 2 answer = %s, want VM_PROVISION_FAILED with floating_ip_id=%q", text2, origFIPID)
				}
				errMsg2, _ := ans2["error"].(string)
				note2, _ := ans2["note"].(string)
				if lang == i18n.EN {
					if !strings.Contains(errMsg2, "no new floating IP was created") || !strings.Contains(note2, "no new floating IP was created") {
						t.Fatalf("step 2 EN error/note missing retry no-new-FIP wording: error=%q note=%q", errMsg2, note2)
					}
				} else {
					if !strings.Contains(errMsg2, "новый floating IP не создавался") || !strings.Contains(note2, "новый floating IP не создавался") {
						t.Fatalf("step 2 RU error/note missing retry no-new-FIP wording: error=%q note=%q", errMsg2, note2)
					}
				}
				vmCreates := 0
				for _, call := range fc.callLog() {
					if call == "CreateVM" {
						vmCreates++
					}
				}
				if vmCreates != 1 {
					t.Fatalf("total CreateVM calls = %d, want 1 (calls=%v)", vmCreates, fc.callLog())
				}
				if base.fipCreates != 1 {
					t.Fatalf("total CreateFloatingIP calls = %d (%v), want 1 (0 second POST FIPs)", base.fipCreates, base.createdFIPIDs)
				}
				if _, err := deployplan.Load(dir, plan.PlanID); err != nil {
					t.Fatalf("step 2 dropped plan: %v", err)
				}
				sf2, err := state.Read(state.DefaultPath(dir))
				if err != nil || len(sf2.Deployments) != 1 || sf2.Deployments[0].FloatingIPID != origFIPID || !sf2.Deployments[0].FloatingIPConflict {
					t.Fatalf("step 2 state = %+v (%v), want original FloatingIPID=%q and FloatingIPConflict=true preserved", sf2, err, origFIPID)
				}
			})
		}
	}

	t.Run("conflict_persist_failure_aborts_before_sg_calls", func(t *testing.T) {
		i18n.SetLang(i18n.EN)
		origFIPID := faultID(0x25)
		otherVMID := faultID(0xe5)
		fc := &faultCloud{}
		base := &conflict404Cloud{
			faultCloud: fc,
			fipID:      origFIPID,
			fipState:   "other_vm",
			otherVMID:  otherVMID,
		}
		cloud := &nestedNoStateConflictCloud{
			conflict404Cloud: base,
		}
		r, dir := faultToolsRegistryOver(t, cloud)
		lockPath := filepath.Join(filepath.Dir(state.DefaultPath(dir)), "state.lock")
		t.Cleanup(func() { _ = os.RemoveAll(lockPath) })

		var blockedOnce bool
		cloud.onBeforeGetFIP = func() {
			base.mu.Lock()
			created := base.fipCreates > 0
			base.mu.Unlock()
			if created && !blockedOnce {
				blockedOnce = true
				_ = os.Remove(lockPath)
				_ = os.MkdirAll(lockPath, 0o700)
			}
		}

		plan := &deployplan.Plan{
			PlanID:    "plan-aa11bb22cc15",
			CreatedAt: time.Now().Add(-time.Minute),
			ExpiresAt: time.Now().Add(time.Hour),
			ProjectID: faultProject,
			VM: deployplan.VMSpec{
				Name:   "qa-vm",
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
			Ports:      []int{80},
			SSH:        deployplan.SSHSpec{Login: "user1"},
			PublicKey:  "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest test@test",
			MetaStatic: map[string]string{"public_key": "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest test@test"},
		}
		if err := deployplan.Save(dir, plan); err != nil {
			t.Fatal(err)
		}

		text, isErr := r.handlers["deploy_apply"](context.Background(), map[string]any{
			"plan_id":   plan.PlanID,
			"confirmed": true,
		})
		if !isErr {
			t.Fatalf("deploy_apply succeeded despite OnFIPConflict persistence failure: %s", text)
		}
		var ans map[string]any
		_ = json.Unmarshal([]byte(text), &ans)
		if ans["floating_ip_id"] != origFIPID {
			t.Fatalf("error answer missing floating_ip_id=%q: %s", origFIPID, text)
		}
		if cloud.sgCalls != 0 {
			t.Fatalf("SG cloud calls after OnFIPConflict failure = %d, want 0", cloud.sgCalls)
		}
		if _, err := deployplan.Load(dir, plan.PlanID); err != nil {
			t.Fatalf("plan was dropped on OnFIPConflict failure: %v", err)
		}
	})

	for _, cancelCtx := range []bool{false, true} {
		name := "conflict_missing_record_and_receipt_aborts_before_sg_calls"
		if cancelCtx {
			name = "conflict_missing_record_and_receipt_preserved_on_canceled_ctx"
		}
		t.Run(name, func(t *testing.T) {
			i18n.SetLang(i18n.EN)
			origFIPID := faultID(0x26)
			if cancelCtx {
				origFIPID = faultID(0x27)
			}
			otherVMID := faultID(0xe6)
			fc := &faultCloud{}
			base := &conflict404Cloud{
				faultCloud: fc,
				fipID:      origFIPID,
				fipState:   "other_vm",
				otherVMID:  otherVMID,
			}
			cloud := &nestedNoStateConflictCloud{
				conflict404Cloud: base,
			}
			r, dir := faultToolsRegistryOver(t, cloud)
			statePath := state.DefaultPath(dir)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			var clearedOnce bool
			cloud.onBeforeGetFIP = func() {
				base.mu.Lock()
				created := base.fipCreates > 0
				base.mu.Unlock()
				if created && !clearedOnce {
					clearedOnce = true
					// Remove both deployment records and receipts while keeping state.json
					// writable so OnFIPConflict finds nothing matching to update.
					if err := state.Update(statePath, time.Second, func(sf *state.File) error {
						sf.Deployments = nil
						sf.LostFloatingIPs = nil
						return nil
					}); err != nil {
						t.Errorf("clear state before OnFIPConflict: %v", err)
					}
					if cancelCtx {
						cancel()
					}
				}
			}

			plan := &deployplan.Plan{
				PlanID:    "plan-aa11bb22cc16",
				CreatedAt: time.Now().Add(-time.Minute),
				ExpiresAt: time.Now().Add(time.Hour),
				ProjectID: faultProject,
				VM: deployplan.VMSpec{
					Name:   "qa-vm",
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
				Ports:      []int{80},
				SSH:        deployplan.SSHSpec{Login: "user1"},
				PublicKey:  "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest test@test",
				MetaStatic: map[string]string{"public_key": "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest test@test"},
			}
			if err := deployplan.Save(dir, plan); err != nil {
				t.Fatal(err)
			}

			text, isErr := r.handlers["deploy_apply"](ctx, map[string]any{
				"plan_id":   plan.PlanID,
				"confirmed": true,
			})
			if !isErr {
				t.Fatalf("deploy_apply succeeded despite missing deployment record/receipt in OnFIPConflict: %s", text)
			}
			if !clearedOnce {
				t.Fatalf("expected onBeforeGetFIP to clear state before OnFIPConflict")
			}
			var ans map[string]any
			_ = json.Unmarshal([]byte(text), &ans)
			if ans["floating_ip_id"] != origFIPID {
				t.Fatalf("error answer missing floating_ip_id=%q: %s", origFIPID, text)
			}
			if ans["reason"] == clierrors.ReasonInterrupted {
				t.Fatalf("OnFIPConflict persistence error was swallowed into INTERRUPTED: %s", text)
			}
			if errStr, _ := ans["error"].(string); !strings.Contains(errStr, "no matching deployment record or receipt") {
				t.Fatalf("error answer missing explicit missing-record/receipt message: %s", text)
			}
			if cloud.sgCalls != 0 {
				t.Fatalf("SG cloud calls after OnFIPConflict failure = %d, want 0", cloud.sgCalls)
			}
			if _, err := deployplan.Load(dir, plan.PlanID); err != nil {
				t.Fatalf("plan was dropped on OnFIPConflict failure: %v", err)
			}
		})
	}
}

type stateFailOnCreateFIPCloud struct {
	*crashBoundaryCloud
	onBeforeCreateFIPReturn func()
}

func (c *stateFailOnCreateFIPCloud) CreateFloatingIP(ctx context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	fip, err := c.crashBoundaryCloud.CreateFloatingIP(ctx, req)
	if err == nil && c.onBeforeCreateFIPReturn != nil {
		c.onBeforeCreateFIPReturn()
	}
	return fip, err
}

// Pre-create state write failure must send 0 POST /floating-ips; post-create
// OnCreated persistence failure followed by retry (even when the cloud omits
// description) must never create a second paid FIP without explicit consent.
func TestFIPStateWriteFailure_ZeroPOSTBeforeAndSingleFIPAfter(t *testing.T) {
	lockPathFor := func(dir string) string {
		return filepath.Join(filepath.Dir(state.DefaultPath(dir)), "state.lock")
	}
	blockStateLock := func(t *testing.T, dir string) {
		t.Helper()
		lockPath := lockPathFor(dir)
		_ = os.Remove(lockPath)
		if err := os.MkdirAll(lockPath, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	unblockStateLock := func(t *testing.T, dir string) {
		t.Helper()
		if err := os.RemoveAll(lockPathFor(dir)); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("provision_precreate_state_lock_failure_zero_post", func(t *testing.T) {
		cloud := &crashBoundaryCloud{faultCloud: &faultCloud{}, stripDescription: true}
		r, dir := faultToolsRegistryOver(t, cloud)
		blockStateLock(t, dir)
		defer unblockStateLock(t, dir)

		text, isErr := r.handlers["provision"](context.Background(), map[string]any{
			"name":      "qa-vm",
			"confirmed": true,
		})
		if !isErr {
			t.Fatalf("provision succeeded despite blocked state.lock: %s", text)
		}
		if cloud.fipCreates != 0 {
			t.Fatalf("CreateFloatingIP calls = %d, want 0 when pre-create state write fails", cloud.fipCreates)
		}
		if len(cloud.vms) != 0 {
			t.Fatalf("CreateVM calls = %d, want 0 when pre-create state write fails", len(cloud.vms))
		}
	})

	t.Run("provision_oncreated_state_lock_failure_retry_max_one_fip", func(t *testing.T) {
		base := &crashBoundaryCloud{faultCloud: &faultCloud{}, stripDescription: true}
		cloud := &stateFailOnCreateFIPCloud{crashBoundaryCloud: base}
		r, dir := faultToolsRegistryOver(t, cloud)
		cloud.onBeforeCreateFIPReturn = func() {
			// Simulate state.lock becoming unwritable right after POST 201.
			lockPath := lockPathFor(dir)
			_ = os.Remove(lockPath)
			_ = os.MkdirAll(lockPath, 0o700)
		}

		text1, isErr1 := r.handlers["provision"](context.Background(), map[string]any{
			"name":      "qa-vm",
			"confirmed": true,
		})
		if !isErr1 {
			t.Fatalf("provision succeeded despite OnCreated state write failure: %s", text1)
		}
		if base.fipCreates != 1 {
			t.Fatalf("first run FIP POSTs = %d, want 1", base.fipCreates)
		}
		if len(base.vms) != 0 {
			t.Fatalf("first run CreateVM calls = %d, want 0 after OnCreated failure", len(base.vms))
		}
		var ans1 map[string]any
		_ = json.Unmarshal([]byte(text1), &ans1)
		if ans1["floating_ip_id"] == "" || ans1["floating_ip_id"] == nil {
			t.Fatalf("first run error missing created floating_ip_id for recovery: %s", text1)
		}

		// Restore state writability and retry without description: must NOT create a second FIP.
		cloud.onBeforeCreateFIPReturn = nil
		unblockStateLock(t, dir)
		r2, _ := faultToolsRegistryOverDir(t, cloud, dir)
		text2, _ := r2.handlers["provision"](context.Background(), map[string]any{
			"name":      "qa-vm",
			"confirmed": true,
		})
		if base.fipCreates != 1 {
			t.Fatalf("total FIP POSTs after OnCreated failure + retry = %d, want 1 (answer: %s)", base.fipCreates, text2)
		}
		var ans2 map[string]any
		_ = json.Unmarshal([]byte(text2), &ans2)
		if ans2["status"] != "confirmation_required" {
			t.Fatalf("retry without description = %s, want confirmation_required asking before reserving a second FIP", text2)
		}
	})

	t.Run("deploy_apply_precreate_state_lock_failure_zero_post", func(t *testing.T) {
		base := &crashBoundaryCloud{faultCloud: &faultCloud{}, stripDescription: true}
		r, dir := faultToolsRegistryOver(t, base)
		// Block state.lock after the VM is created and recorded, right before FIP reserve.
		base.onAfterFIPDetail = nil
		plan := &deployplan.Plan{
			PlanID:    "plan-887766554433",
			CreatedAt: time.Now().Add(-time.Minute),
			ExpiresAt: time.Now().Add(time.Hour),
			ProjectID: faultProject,
			VM: deployplan.VMSpec{
				Name:   "qa-vm",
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
			Ports:      []int{80, 443},
			SSH:        deployplan.SSHSpec{Login: "user1"},
			PublicKey:  "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest test@test",
			MetaStatic: map[string]string{"public_key": "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest test@test"},
		}
		if err := deployplan.Save(dir, plan); err != nil {
			t.Fatal(err)
		}
		// Seed the already-running VM in state and cloud so deploy_apply adopts it and goes straight to FIP reserve.
		vm, err := base.faultCloud.CreateVM(context.Background(), provision.CreateVMRequest{
			Name:      plan.VM.Name,
			ProjectID: faultProject,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := state.Write(state.DefaultPath(dir), &state.File{
			Version: state.CurrentVersion,
			Deployments: []state.DeploymentRecord{{
				ID:        vm.ID,
				VMID:      vm.ID,
				VMName:    plan.VM.Name,
				ProjectID: faultProject,
				PlanID:    plan.PlanID,
				Status:    "creating",
				CreatedAt: time.Now(),
			}},
		}); err != nil {
			t.Fatal(err)
		}
		blockStateLock(t, dir)
		defer unblockStateLock(t, dir)

		text, isErr := r.handlers["deploy_apply"](context.Background(), map[string]any{
			"plan_id":   plan.PlanID,
			"confirmed": true,
		})
		if !isErr {
			t.Fatalf("deploy_apply succeeded despite blocked state.lock before FIP reserve: %s", text)
		}
		if base.fipCreates != 0 {
			t.Fatalf("deploy_apply FIP POSTs = %d, want 0 when pre-create state write fails", base.fipCreates)
		}
		for _, call := range base.callLog() {
			if call == "ListSecurityGroupRules" || call == "AddSecurityGroupRule" || call == "CreateSecurityGroupRule" {
				t.Fatalf("deploy_apply reached SG step (%s) after pre-create FIP persist error; calls=%v", call, base.callLog())
			}
		}
		var ans map[string]any
		if err := json.Unmarshal([]byte(text), &ans); err != nil {
			t.Fatalf("decode pre-create persist error: %v (%s)", err, text)
		}
		if ans["vm_id"] != vm.ID || ans["plan_id"] != plan.PlanID || ans["reason"] == "" || ans["reason"] == nil {
			t.Fatalf("pre-create persist error missing vm_id/plan_id/reason: %s", text)
		}
		if _, err := deployplan.Load(dir, plan.PlanID); err != nil {
			t.Fatalf("plan not preserved after pre-create FIP persist error: %v", err)
		}

		// Unblock state.lock and confirm retry can continue cleanly.
		unblockStateLock(t, dir)
		r2, _ := faultToolsRegistryOverDir(t, base, dir)
		text2, _ := r2.handlers["deploy_apply"](context.Background(), map[string]any{
			"plan_id":   plan.PlanID,
			"confirmed": true,
		})
		if base.fipCreates != 1 {
			t.Fatalf("deploy_apply FIP POSTs after pre-create recovery = %d, want 1 (%s)", base.fipCreates, text2)
		}
	})

	t.Run("deploy_apply_beforecreate_persist_failure_zero_post_zero_sg", func(t *testing.T) {
		base := &crashBoundaryCloud{faultCloud: &faultCloud{}, stripDescription: true}
		vm, err := base.faultCloud.CreateVM(context.Background(), provision.CreateVMRequest{
			Name:      "qa-vm",
			ProjectID: faultProject,
		})
		if err != nil {
			t.Fatal(err)
		}
		plan := &deployplan.Plan{
			PlanID:    "plan-776655443322",
			CreatedAt: time.Now().Add(-time.Minute),
			ExpiresAt: time.Now().Add(time.Hour),
			ProjectID: faultProject,
			VM: deployplan.VMSpec{
				Name:   "qa-vm",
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
			Ports:             []int{80, 443},
			SSH:               deployplan.SSHSpec{Login: "user1"},
			PublicKey:         "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest test@test",
			MetaStatic:        map[string]string{"public_key": "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest test@test"},
			ExpectedFIPAction: "create",
			FloatingIPName:    "qa-vm-fip",
		}
		res, applyErr := deployplan.ApplyWithOptions(context.Background(), base, plan, time.Minute, time.Now().Add(time.Minute), nil, deployplan.ApplyOptions{
			Adopted: vm,
			FreshLostFIPs: func() ([]state.LostFloatingIP, error) {
				return nil, nil
			},
			OnFIPReserveStart: func(vmID, fipName, attempt string) error {
				return state.UnavailableError(errors.New("disk full before POST FIP"))
			},
		})
		if applyErr == nil {
			t.Fatalf("expected error on PersistBeforeCreate, got nil (res=%+v)", res)
		}
		if res == nil || res.VMID != vm.ID {
			t.Fatalf("PersistBeforeCreate result = %+v, want VMID=%q", res, vm.ID)
		}
		if base.fipCreates != 0 {
			t.Fatalf("FIP POSTs = %d, want 0 on PersistBeforeCreate", base.fipCreates)
		}
		for _, call := range base.callLog() {
			if call == "ListSecurityGroupRules" || call == "AddSecurityGroupRule" || call == "CreateSecurityGroupRule" {
				t.Fatalf("deployplan.ApplyWithOptions reached SG step (%s) after PersistBeforeCreate; calls=%v", call, base.callLog())
			}
		}
		if _, ok := floatingip.AsPersist(applyErr); !ok {
			t.Fatalf("expected error wrapping floatingip.PersistError, got: %v", applyErr)
		}
	})

	t.Run("deploy_apply_oncreated_state_lock_failure_retry_max_one_fip", func(t *testing.T) {
		base := &crashBoundaryCloud{faultCloud: &faultCloud{}, stripDescription: true}
		cloud := &stateFailOnCreateFIPCloud{crashBoundaryCloud: base}
		r, dir := faultToolsRegistryOver(t, cloud)

		plan := &deployplan.Plan{
			PlanID:    "plan-998877665544",
			CreatedAt: time.Now().Add(-time.Minute),
			ExpiresAt: time.Now().Add(time.Hour),
			ProjectID: faultProject,
			VM: deployplan.VMSpec{
				Name:   "qa-vm",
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
			Ports:      []int{80, 443},
			SSH:        deployplan.SSHSpec{Login: "user1"},
			PublicKey:  "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest test@test",
			MetaStatic: map[string]string{"public_key": "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest test@test"},
		}
		if err := deployplan.Save(dir, plan); err != nil {
			t.Fatal(err)
		}

		// Fail onFIPCreated right after POST /floating-ips succeeds.
		cloud.onBeforeCreateFIPReturn = func() {
			lockPath := lockPathFor(dir)
			_ = os.Remove(lockPath)
			_ = os.MkdirAll(lockPath, 0o700)
		}
		text1, isErr1 := r.handlers["deploy_apply"](context.Background(), map[string]any{
			"plan_id":   plan.PlanID,
			"confirmed": true,
		})
		if !isErr1 {
			t.Fatalf("deploy_apply succeeded despite OnCreated state write failure: %s", text1)
		}
		if base.fipCreates != 1 {
			t.Fatalf("deploy_apply FIP POSTs = %d, want 1", base.fipCreates)
		}
		for _, call := range base.callLog() {
			if call == "ListSecurityGroupRules" || call == "AddSecurityGroupRule" || call == "CreateSecurityGroupRule" {
				t.Fatalf("deploy_apply reached SG step (%s) after OnCreated FIP persist error; calls=%v", call, base.callLog())
			}
		}
		var ans1 map[string]any
		_ = json.Unmarshal([]byte(text1), &ans1)
		if ans1["floating_ip_id"] == "" || ans1["floating_ip_id"] == nil {
			t.Fatalf("deploy_apply error missing created floating_ip_id for recovery: %s", text1)
		}
		if ans1["vm_id"] == "" || ans1["vm_id"] == nil || ans1["plan_id"] != plan.PlanID || ans1["reason"] == "" || ans1["reason"] == nil {
			t.Fatalf("deploy_apply error missing vm_id/plan_id/reason: %s", text1)
		}
		if _, err := deployplan.Load(dir, plan.PlanID); err != nil {
			t.Fatalf("plan not preserved after OnCreated FIP persist error: %v", err)
		}

		// Restore state writability and retry: must NOT send a second FIP POST.
		cloud.onBeforeCreateFIPReturn = nil
		unblockStateLock(t, dir)
		r2, _ := faultToolsRegistryOverDir(t, cloud, dir)
		text2, _ := r2.handlers["deploy_apply"](context.Background(), map[string]any{
			"plan_id":   plan.PlanID,
			"confirmed": true,
		})
		if base.fipCreates != 1 {
			t.Fatalf("total deploy_apply FIP POSTs after OnCreated failure + retry = %d, want 1 (%s)", base.fipCreates, text2)
		}
	})

	t.Run("deploy_oncreated_state_write_failure_retry_max_one_fip", func(t *testing.T) {
		deployDir := t.TempDir()
		composePath := filepath.Join(deployDir, "docker-compose.yml")
		if err := os.WriteFile(composePath, []byte("services:\n  web:\n    image: nginx:1.27\n    ports:\n      - \"80:80\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		base := &crashBoundaryCloud{faultCloud: &faultCloud{}, stripDescription: true}
		cloud := &stateFailOnCreateFIPCloud{crashBoundaryCloud: base}
		statePath := state.DefaultPath(deployDir)

		newDeployEngine := func() *engine.Engine {
			return &engine.Engine{
				Config: config.Config{
					ProjectID:   faultProject,
					ProjectName: "f1-deploy",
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
				Timings: engine.Timings{
					VMPollInterval:    time.Millisecond,
					VMPollTimeout:     time.Minute,
					FIPPollInterval:   time.Millisecond,
					IfacePollInterval: time.Millisecond,
					FIPRetryInterval:  time.Millisecond,
					FIPLookupInterval: time.Millisecond,
				},
			}
		}

		var savedBeforeCreate []byte
		cloud.onBeforeCreateFIPReturn = func() {
			// Replace state.json with a non-empty directory right after POST 201
			// so OnCreated's atomic rename fails on all platforms while we preserve
			// the BeforeCreate receipt snapshot for the retry below.
			savedBeforeCreate, _ = os.ReadFile(statePath)
			_ = os.Remove(statePath)
			_ = os.MkdirAll(filepath.Join(statePath, "block"), 0o700)
		}
		err1 := newDeployEngine().Deploy(context.Background(), engine.DeployOptions{
			ComposeFile: composePath,
			Yes:         true,
		})
		_ = os.RemoveAll(statePath)
		if len(savedBeforeCreate) == 0 {
			t.Fatal("BeforeCreate did not persist recovery receipt before POST /floating-ips")
		}
		if err := os.WriteFile(statePath, savedBeforeCreate, 0o600); err != nil {
			t.Fatal(err)
		}
		if err1 == nil {
			t.Fatal("deploy succeeded despite OnCreated state write failure")
		}
		if base.fipCreates != 1 {
			t.Fatalf("deploy FIP POSTs = %d, want 1", base.fipCreates)
		}
		if len(base.vms) != 0 {
			t.Fatalf("deploy CreateVM calls = %d, want 0 (must not fall back to post-boot FIP creation)", len(base.vms))
		}
		if !strings.Contains(err1.Error(), base.createdFIPs[0].ID) {
			t.Fatalf("deploy OnCreated error does not name created FIP ID %q: %v", base.createdFIPs[0].ID, err1)
		}

		// Restore state writability and retry without description: must ask before creating a second FIP.
		cloud.onBeforeCreateFIPReturn = nil
		err2 := newDeployEngine().Deploy(context.Background(), engine.DeployOptions{
			ComposeFile: composePath,
			Yes:         true,
		})
		if err2 == nil {
			t.Fatal("deploy retry succeeded without explicit consent for a second FIP")
		}
		if base.fipCreates != 1 {
			t.Fatalf("total deploy FIP POSTs after OnCreated failure + retry = %d, want 1 (%v)", base.fipCreates, err2)
		}
	})
}

type occupiedFIPApplyCloud struct {
	*faultCloud
	occupiedName string
	vmPosts      int
	fipPosts     int
}

func (c *occupiedFIPApplyCloud) ListFloatingIPs(ctx context.Context, projectID string) ([]*provision.FloatingIP, error) {
	return []*provision.FloatingIP{{
		ID:        faultID(0x77),
		Name:      c.occupiedName,
		IPAddress: "192.0.2.77",
		State:     "available",
	}}, nil
}

func (c *occupiedFIPApplyCloud) CreateVM(ctx context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
	c.vmPosts++
	return c.faultCloud.CreateVM(ctx, req)
}

func (c *occupiedFIPApplyCloud) CreateFloatingIP(ctx context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	c.fipPosts++
	return c.faultCloud.CreateFloatingIP(ctx, req)
}

// When deploy_apply stops because the planned floating IP name is occupied,
// both EN and RU warnings must explain the change naming both old and new FIP
// names and send 0 VM/FIP POST requests.
func TestDeployApply_OccupiedFIP_WarningNamesOldAndNew(t *testing.T) {
	for _, lang := range []string{i18n.EN, i18n.RU} {
		t.Run(lang, func(t *testing.T) {
			prev := i18n.Lang()
			i18n.SetLang(lang)
			t.Cleanup(func() { i18n.SetLang(prev) })

			cloud := &occupiedFIPApplyCloud{
				faultCloud:   &faultCloud{},
				occupiedName: "qa-vm-fip",
			}
			r, dir := faultToolsRegistryOver(t, cloud)
			plan := &deployplan.Plan{
				PlanID:    "plan-223344556677",
				CreatedAt: time.Now().Add(-time.Minute),
				ExpiresAt: time.Now().Add(time.Hour),
				ProjectID: faultProject,
				VM: deployplan.VMSpec{
					Name:   "qa-vm",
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
				SSH:        deployplan.SSHSpec{Login: "user1"},
				PublicKey:  "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest test@test",
				MetaStatic: map[string]string{"public_key": "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest test@test"},
			}
			if err := deployplan.Save(dir, plan); err != nil {
				t.Fatal(err)
			}

			text, isErr := r.handlers["deploy_apply"](context.Background(), map[string]any{
				"plan_id":   plan.PlanID,
				"confirmed": true,
			})
			if !isErr {
				t.Fatalf("expected confirmation_required stop, got non-error: %s", text)
			}
			var m map[string]any
			if err := json.Unmarshal([]byte(text), &m); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if m["status"] != "confirmation_required" {
				t.Fatalf("status = %v, want confirmation_required: %s", m["status"], text)
			}
			warn, _ := m["warning"].(string)
			if !strings.Contains(warn, "qa-vm-fip") || !strings.Contains(warn, "qa-vm-fip-r1") {
				t.Fatalf("warning = %q, want both old and new FIP names", warn)
			}
			if cloud.vmPosts != 0 || cloud.fipPosts != 0 {
				t.Fatalf("sent writes before re-confirmation: vmPosts=%d fipPosts=%d", cloud.vmPosts, cloud.fipPosts)
			}
		})
	}
}

func TestProvision_DescriptionIncludesFloatingIPAndNameOrUUID(t *testing.T) {
	r := New(nil)
	tl, ok := r.Lookup("provision")
	if !ok {
		t.Fatal("provision tool not registered")
	}
	for _, want := range []string{"floating IP", "no_public_ip", "name/UUID"} {
		if !strings.Contains(tl.Description, want) {
			t.Errorf("provision description missing %q: %q", want, tl.Description)
		}
	}
}
