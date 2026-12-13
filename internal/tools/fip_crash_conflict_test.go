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
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/output"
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
