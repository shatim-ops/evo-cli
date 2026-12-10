// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// HIGH 2 (MCP): Late recovery enforces D62 compose identity in MCP preview
// (A->B refused with USAGE before preview/consent, receipt kept, 0 uploads;
// legacy receipt without ComposePath warns explicitly).
func TestAuditMCP_LateRecoveryComposeIdentity_D62(t *testing.T) {
	const (
		vmID   = "00000000-0000-4000-8000-00000000d620"
		marker = "evo-vm-mcp-d62"
	)
	dir := t.TempDir()
	fileA := filepath.Join(dir, "compose-a.yml")
	fileB := filepath.Join(dir, "compose-b.yml")
	if err := os.WriteFile(fileA, []byte("services:\n  a:\n    image: nginx:alpine\n    ports:\n      - \"8080:80\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fileB, []byte("services:\n  b:\n    image: nginx:alpine\n    ports:\n      - \"8081:80\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := provisionCfg
	cfg.ProjectName = "app"
	cfg.ComposeFile = fileA
	cfg.ImageID = "img-1"
	cfg.Region = "az-1"

	cloud := &late408MCPCloud{
		progressCloud: progressCloud{id: vmID},
		vm: &provision.VM{
			ID:                  vmID,
			Name:                "evo-app",
			Status:              "active",
			PublicIP:            "203.0.113.162",
			CreatedAt:           time.Now().Add(-time.Minute),
			CreationDescription: marker,
		},
		fip: &provision.FloatingIP{
			ID: "fip-mcp-d62", IPAddress: "203.0.113.162", State: "in_use",
			VM: json.RawMessage(`{"id":"` + vmID + `"}`),
		},
	}
	dep := &noopToolsDeployer{}
	newEng := func(overrides map[string]any) (*engine.Engine, error) {
		c := cfg
		if cf, ok := overrides["ComposeFile"].(string); ok && cf != "" {
			c.ComposeFile = cf
		}
		return &engine.Engine{
			Config:    c,
			Auth:      staticToken{},
			Cloud:     cloud,
			Deployer:  dep,
			StateDir:  dir,
			SSHKeyPEM: []byte("fake-key"),
			SSHPubKey: "ssh-ed25519 AAAA",
			Printer:   output.NewWithWriter(io.Discard, output.ModeText, false),
			Timings:   engine.Timings{VMPollInterval: time.Millisecond, FIPPollInterval: time.Millisecond, SettleDelay: time.Millisecond, VerifyTimeout: time.Millisecond},
		}, nil
	}

	absA, err := filepath.Abs(fileA)
	if err != nil {
		t.Fatal(err)
	}
	sf := &state.File{Version: state.CurrentVersion}
	sf.NoteEngineDeployAttempt(state.EngineDeployAttempt{
		ProjectID:         cfg.ProjectID,
		VMName:            "evo-app",
		Description:       marker,
		FloatingIPID:      cloud.fip.ID,
		FloatingIP:        cloud.fip.IPAddress,
		SSHUser:           "ubuntu",
		Region:            cfg.Region,
		SecurityGroupID:   "sg-1",
		SecurityGroupName: "default",
		ComposePath:       absA,
		StartedAt:         time.Now().Add(-2 * time.Minute),
	}, state.NewMaker("", cfg.KeyID))
	if err := state.Write(state.DefaultPath(dir), sf); err != nil {
		t.Fatal(err)
	}

	r := New(newEng)
	r.SetStateDir(dir)

	// A -> B in MCP preview: refused with USAGE before confirmation, receipt kept, 0 uploads.
	textB, isErrB := r.handlers["deploy"](context.Background(), map[string]any{"compose_file": fileB})
	if !isErrB {
		t.Fatalf("A->B preview expected error: %s", textB)
	}
	mB := decode(t, textB)
	if mB["reason"] != "USAGE" {
		t.Fatalf("A->B reason = %v, want USAGE: %s", mB["reason"], textB)
	}
	if dep.uploads != 0 || dep.connects != 0 {
		t.Fatalf("A->B caused SSH activity: connects=%d uploads=%d", dep.connects, dep.uploads)
	}
	sfCheck, _ := state.Read(state.DefaultPath(dir))
	if len(sfCheck.PendingEngineDeployAttempts(cfg.ProjectID, "evo-app")) != 1 {
		t.Fatalf("A->B dropped attempt receipt")
	}

	// Legacy receipt without ComposePath: MCP preview warns explicitly about unknown original compose file.
	sfLegacy := &state.File{Version: state.CurrentVersion}
	sfLegacy.NoteEngineDeployAttempt(state.EngineDeployAttempt{
		ProjectID:         cfg.ProjectID,
		VMName:            "evo-app",
		Description:       marker,
		FloatingIPID:      cloud.fip.ID,
		FloatingIP:        cloud.fip.IPAddress,
		SSHUser:           "ubuntu",
		Region:            cfg.Region,
		SecurityGroupID:   "sg-1",
		SecurityGroupName: "default",
		StartedAt:         time.Now().Add(-2 * time.Minute),
	}, state.NewMaker("", cfg.KeyID))
	if err := state.Write(state.DefaultPath(dir), sfLegacy); err != nil {
		t.Fatal(err)
	}
	textLeg, _ := r.handlers["deploy"](context.Background(), map[string]any{"compose_file": fileA})
	mLeg := decode(t, textLeg)
	if mLeg["status"] != "confirmation_required" {
		t.Fatalf("legacy preview = %s, want confirmation_required", textLeg)
	}
	if warn, _ := mLeg["warning"].(string); !strings.Contains(strings.ToLower(warn), "does not record its original compose file") {
		t.Fatalf("legacy preview warning = %q, want explicit uncertainty warning", warn)
	}
}

// HIGH 3 (a & b): MCP deploy consent pins approved project, action (create|update)
// and target VM identity under state.Lock. If VM A is replaced by VM B, or VM A
// disappears, while the Compose file hash stays unchanged, confirmed=true must
// return a fresh confirmation_required preview BEFORE any cloud write, SSH, or upload.
func TestAuditMCPDeploy_ConsentPinsTarget(t *testing.T) {
	setup := func(t *testing.T) (*Registry, string, string, *late408MCPCloud, *noopToolsDeployer, config.Config) {
		t.Helper()
		dir := t.TempDir()
		composeFile := filepath.Join(dir, "docker-compose.yml")
		if err := os.WriteFile(composeFile, []byte("services:\n  web:\n    image: nginx:alpine\n    ports:\n      - \"8080:80\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg := provisionCfg
		cfg.ProjectName = "app"
		cfg.ComposeFile = composeFile
		cfg.ImageID = "img-1"
		cfg.Region = faultZone

		cloud := &late408MCPCloud{
			progressCloud: progressCloud{id: "vm-a"},
			vm:            &provision.VM{ID: "vm-a", Name: "evo-app", Status: "active", PublicIP: "203.0.113.11"},
			fip:           &provision.FloatingIP{ID: "fip-a", IPAddress: "203.0.113.11", State: "in_use", VM: json.RawMessage(`{"id":"vm-a"}`)},
		}
		dep := &noopToolsDeployer{}
		newEng := func(overrides map[string]any) (*engine.Engine, error) {
			c := cfg
			if p, ok := overrides["ProjectID"].(string); ok && p != "" {
				c.ProjectID = p
			}
			return &engine.Engine{
				Config:    c,
				Auth:      staticToken{},
				Cloud:     cloud,
				Deployer:  dep,
				StateDir:  dir,
				SSHKeyPEM: []byte("fake-key"),
				SSHPubKey: "ssh-ed25519 AAAA",
				Printer:   output.NewWithWriter(io.Discard, output.ModeText, false),
				Timings:   engine.Timings{VMPollInterval: time.Millisecond, FIPPollInterval: time.Millisecond, SettleDelay: time.Millisecond, VerifyTimeout: time.Millisecond},
			}, nil
		}
		absCompose, err := filepath.Abs(composeFile)
		if err != nil {
			t.Fatal(err)
		}
		sf := &state.File{
			Version: state.CurrentVersion,
			Deployments: []state.DeploymentRecord{{
				ID:              "vm-a",
				VMID:            "vm-a",
				VMName:          "evo-app",
				VMIP:            "203.0.113.11",
				FloatingIPID:    "fip-a",
				ProjectID:       cfg.ProjectID,
				Region:          cfg.Region,
				SSHUser:         "ubuntu",
				SecurityGroupID: "sg-1",
				ComposePath:     absCompose,
				ComposeHash:     "old-hash",
				Status:          "provisioned",
				CreatedAt:       time.Now().Add(-5 * time.Minute),
				UpdatedAt:       time.Now().Add(-5 * time.Minute),
			}},
		}
		if err := state.Write(state.DefaultPath(dir), sf); err != nil {
			t.Fatal(err)
		}
		r := New(newEng)
		r.SetStateDir(dir)
		return r, dir, absCompose, cloud, dep, cfg
	}

	t.Run("target_swapped_A_to_B_same_compose_hash", func(t *testing.T) {
		r, dir, absCompose, cloud, dep, cfg := setup(t)

		// 1. Preview shows update on vm-a.
		prevText, prevErr := r.handlers["deploy"](context.Background(), map[string]any{})
		if !prevErr {
			t.Fatalf("expected confirmation_required: %s", prevText)
		}
		prev := decode(t, prevText)
		if prev["status"] != "confirmation_required" || prev["update"] != true || prev["vm_id"] != "vm-a" {
			t.Fatalf("initial preview = %s, want update vm-a", prevText)
		}

		// 2. Between preview and confirmation, deployment swaps from vm-a to vm-b (same compose file!).
		cloud.vm = &provision.VM{ID: "vm-b", Name: "evo-app", Status: "active", PublicIP: "203.0.113.22"}
		cloud.fip = &provision.FloatingIP{ID: "fip-b", IPAddress: "203.0.113.22", State: "in_use", VM: json.RawMessage(`{"id":"vm-b"}`)}
		sfB := &state.File{
			Version: state.CurrentVersion,
			Deployments: []state.DeploymentRecord{{
				ID:              "vm-b",
				VMID:            "vm-b",
				VMName:          "evo-app",
				VMIP:            "203.0.113.22",
				FloatingIPID:    "fip-b",
				ProjectID:       cfg.ProjectID,
				Region:          cfg.Region,
				SSHUser:         "ubuntu",
				SecurityGroupID: "sg-1",
				ComposePath:     absCompose,
				ComposeHash:     "old-hash",
				Status:          "provisioned",
				CreatedAt:       time.Now().Add(-2 * time.Minute),
				UpdatedAt:       time.Now().Add(-2 * time.Minute),
			}},
		}
		if err := state.Write(state.DefaultPath(dir), sfB); err != nil {
			t.Fatal(err)
		}

		// 3. Confirmed call carrying stale consent for vm-a MUST return a fresh
		// confirmation_required preview for vm-b with 0 writes, 0 SSH, 0 uploads.
		staleText, staleErr := r.handlers["deploy"](context.Background(), map[string]any{"confirmed": true})
		if !staleErr {
			t.Fatalf("stale confirmation succeeded, want fresh preview: %s", staleText)
		}
		stale := decode(t, staleText)
		if stale["status"] != "confirmation_required" || stale["vm_id"] != "vm-b" || stale["target_changed_since_consent"] != true {
			t.Fatalf("stale confirmation answer = %s, want confirmation_required for vm-b with target_changed_since_consent=true", staleText)
		}
		if cloud.createCalls != 0 || cloud.fipCreates != 0 || cloud.addedRules != 0 || dep.connects != 0 || dep.uploads != 0 {
			t.Fatalf("stale confirmation mutated resources: create=%d fip=%d rules=%d connect=%d upload=%d",
				cloud.createCalls, cloud.fipCreates, cloud.addedRules, dep.connects, dep.uploads)
		}

		// 4. Re-confirming after the updated preview for vm-b proceeds cleanly.
		okText, okErr := r.handlers["deploy"](context.Background(), map[string]any{"confirmed": true})
		if okErr {
			t.Fatalf("re-confirmed deploy for vm-b failed: %s", okText)
		}
		okAns := decode(t, okText)
		if okAns["status"] != "ok" || okAns["vm_id"] != "vm-b" {
			t.Fatalf("re-confirmed answer = %s, want ok vm-b", okText)
		}
	})

	t.Run("target_A_disappears_would_become_create", func(t *testing.T) {
		r, dir, _, cloud, dep, _ := setup(t)

		// 1. Preview shows update on vm-a.
		prevText, prevErr := r.handlers["deploy"](context.Background(), map[string]any{})
		if !prevErr {
			t.Fatalf("expected confirmation_required: %s", prevText)
		}
		prev := decode(t, prevText)
		if prev["status"] != "confirmation_required" || prev["update"] != true || prev["vm_id"] != "vm-a" {
			t.Fatalf("initial preview = %s, want update vm-a", prevText)
		}

		// 2. vm-a disappears from state (empty deployments), compose hash unchanged.
		cloud.vm = nil
		if err := state.Write(state.DefaultPath(dir), &state.File{Version: state.CurrentVersion}); err != nil {
			t.Fatal(err)
		}

		// 3. Confirmed call MUST NOT create a new VM; returns fresh create preview.
		staleText, staleErr := r.handlers["deploy"](context.Background(), map[string]any{"confirmed": true})
		if !staleErr {
			t.Fatalf("disappeared target confirmation succeeded, want fresh preview: %s", staleText)
		}
		stale := decode(t, staleText)
		if stale["status"] != "confirmation_required" || stale["update"] != false || stale["target_changed_since_consent"] != true {
			t.Fatalf("disappeared target answer = %s, want confirmation_required update=false target_changed_since_consent=true", staleText)
		}
		if cloud.createCalls != 0 || cloud.fipCreates != 0 || cloud.addedRules != 0 || dep.connects != 0 || dep.uploads != 0 {
			t.Fatalf("disappeared target mutated resources: create=%d fip=%d rules=%d connect=%d upload=%d",
				cloud.createCalls, cloud.fipCreates, cloud.addedRules, dep.connects, dep.uploads)
		}
	})
}

type lateErrorCreatingCloud struct {
	progressCloud
	vm          *provision.VM
	fip         *provision.FloatingIP
	deletedVMs  []string
	deletedFIPs []string
}

func (c *lateErrorCreatingCloud) ListVMsInProject(context.Context, string) ([]*provision.VM, error) {
	if c.vm == nil {
		return nil, nil
	}
	cp := *c.vm
	return []*provision.VM{&cp}, nil
}
func (c *lateErrorCreatingCloud) GetVM(_ context.Context, id string) (*provision.VM, error) {
	if c.vm == nil || c.vm.ID != id {
		return nil, clierrors.New(clierrors.CodeVMNotFound, "not found", "")
	}
	cp := *c.vm
	return &cp, nil
}
func (c *lateErrorCreatingCloud) DeleteVMInProject(_ context.Context, id, _ string) error {
	c.deletedVMs = append(c.deletedVMs, id)
	c.vm = nil
	return nil
}
func (c *lateErrorCreatingCloud) DeleteVM(_ context.Context, id string) error {
	c.deletedVMs = append(c.deletedVMs, id)
	c.vm = nil
	return nil
}
func (c *lateErrorCreatingCloud) ListFloatingIPs(context.Context, string) ([]*provision.FloatingIP, error) {
	if c.fip == nil {
		return nil, nil
	}
	cp := *c.fip
	return []*provision.FloatingIP{&cp}, nil
}
func (c *lateErrorCreatingCloud) GetFloatingIP(_ context.Context, id string) (*provision.FloatingIP, error) {
	if c.fip == nil || c.fip.ID != id {
		return nil, clierrors.Wrap(clierrors.CodeNotFound, "gone", "", &provision.StatusError{Status: 404})
	}
	cp := *c.fip
	return &cp, nil
}
func (c *lateErrorCreatingCloud) DeleteFloatingIP(_ context.Context, id, _ string) error {
	c.deletedFIPs = append(c.deletedFIPs, id)
	if c.fip != nil && c.fip.ID == id {
		c.fip = nil
	}
	return nil
}
func (*lateErrorCreatingCloud) ListInterfaces(context.Context, string) ([]*provision.Interface, error) {
	return nil, nil
}
func (*lateErrorCreatingCloud) ListSecurityGroups(context.Context, string) ([]*provision.SecurityGroup, error) {
	return nil, nil
}

// MEDIUM 3: A late-discovered error_creating VM from a pending deployAttempt
// directs the user to addressed deletion by VM UUID (not untargeted destroy),
// untargeted destroy refuses cleanly instead of saying "No active deployment",
// and addressed destroy(vm_id=...) previews, deletes the VM, handles the held
// FIP (releasing when release_ip=true, keeping when release_ip=false), and
// clears the pending deployAttempt receipt.
func TestAudit_LateErrorCreatingVM_AddressedCleanupAndFIP(t *testing.T) {
	for _, releaseIP := range []bool{true, false} {
		name := "release_fip"
		if !releaseIP {
			name = "keep_fip"
		}
		t.Run(name, func(t *testing.T) {
			const (
				vmID   = "00000000-0000-4000-8000-00000000e111"
				fipID  = "00000000-0000-4000-8000-00000000f111"
				marker = "evo-vm-err-creating-late"
			)
			dir := t.TempDir()
			composeFile := filepath.Join(dir, "docker-compose.yml")
			if err := os.WriteFile(composeFile, []byte("services:\n  web:\n    image: nginx:alpine\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			absCompose, _ := filepath.Abs(composeFile)
			cfg := provisionCfg
			cfg.ProjectName = "app"
			cfg.ComposeFile = composeFile
			cfg.Region = "az-1"

			cloud := &lateErrorCreatingCloud{
				progressCloud: progressCloud{id: vmID},
				vm: &provision.VM{
					ID:                  vmID,
					Name:                "evo-app",
					Status:              "error_creating",
					CreatedAt:           time.Now().Add(-time.Minute),
					CreationDescription: marker,
				},
				fip: &provision.FloatingIP{ID: fipID, IPAddress: "203.0.113.199", State: "available"},
			}
			newEng := func(map[string]any) (*engine.Engine, error) {
				return &engine.Engine{
					Config:   cfg,
					Auth:     staticToken{},
					Cloud:    cloud,
					StateDir: dir,
					Printer:  output.NewWithWriter(io.Discard, output.ModeText, false),
					Timings:  engine.Timings{VMPollInterval: time.Millisecond, FIPPollInterval: time.Millisecond, DestroyPollInterval: time.Millisecond, DestroyPollTimeout: time.Second, FIPRetryInterval: time.Millisecond},
				}, nil
			}
			sf := &state.File{Version: state.CurrentVersion}
			sf.NoteEngineDeployAttempt(state.EngineDeployAttempt{
				ProjectID:    cfg.ProjectID,
				VMName:       "evo-app",
				Description:  marker,
				FloatingIPID: fipID,
				FloatingIP:   "203.0.113.199",
				ComposePath:  absCompose,
				StartedAt:    time.Now().Add(-2 * time.Minute),
			}, state.NewMaker("", cfg.KeyID))
			if err := state.Write(state.DefaultPath(dir), sf); err != nil {
				t.Fatal(err)
			}

			r := New(newEng)
			r.SetStateDir(dir)

			// 1. MCP deploy preview refuses error_creating VM and names the exact VM UUID for addressed cleanup.
			depText, depErr := r.handlers["deploy"](context.Background(), map[string]any{})
			if !depErr {
				t.Fatalf("deploy preview on error_creating VM succeeded: %s", depText)
			}
			depAns := decode(t, depText)
			hint, _ := depAns["hint"].(string)
			if !strings.Contains(hint, vmID) || !strings.Contains(hint, "vm_id") {
				t.Errorf("deploy hint = %q, want addressed destroy hint with vm_id %s", hint, vmID)
			}

			// 2. Untargeted destroy does NOT claim "No active deployment" — returns USAGE directing to addressed vm_id.
			untargetedText, untargetedErr := r.handlers["destroy"](context.Background(), map[string]any{})
			if !untargetedErr {
				t.Fatalf("untargeted destroy succeeded with pending attempt: %s", untargetedText)
			}
			untargetedAns := decode(t, untargetedText)
			if untargetedAns["reason"] != "USAGE" {
				t.Errorf("untargeted destroy reason = %v, want USAGE: %s", untargetedAns["reason"], untargetedText)
			}

			// 3. Addressed destroy preview names VM UUID and held floating IP (0 deletes yet).
			prevText, prevErr := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID, "release_ip": releaseIP})
			if !prevErr {
				t.Fatalf("addressed destroy preview expected confirmation_required: %s", prevText)
			}
			prevAns := decode(t, prevText)
			if prevAns["status"] != "confirmation_required" {
				t.Fatalf("addressed destroy preview = %s, want confirmation_required", prevText)
			}
			if !strings.Contains(prevText, fipID) {
				t.Errorf("addressed destroy preview missing held FIP %s: %s", fipID, prevText)
			}
			if len(cloud.deletedVMs) != 0 || len(cloud.deletedFIPs) != 0 {
				t.Fatalf("preview mutated cloud: vms=%v fips=%v", cloud.deletedVMs, cloud.deletedFIPs)
			}

			// 4. Addressed confirmed destroy deletes VM, releases/keeps FIP according to release_ip, and clears receipt.
			execText, execErr := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID, "release_ip": releaseIP, "confirmed": true})
			if execErr {
				t.Fatalf("addressed confirmed destroy failed: %s", execText)
			}
			if !slices.Equal(cloud.deletedVMs, []string{vmID}) {
				t.Fatalf("deletedVMs = %v, want [%s]", cloud.deletedVMs, vmID)
			}
			if releaseIP {
				if !slices.Equal(cloud.deletedFIPs, []string{fipID}) {
					t.Fatalf("deletedFIPs = %v, want [%s]", cloud.deletedFIPs, fipID)
				}
			} else {
				if len(cloud.deletedFIPs) != 0 {
					t.Fatalf("deletedFIPs = %v with release_ip=false, want none", cloud.deletedFIPs)
				}
			}
			sfAfter, err := state.Read(state.DefaultPath(dir))
			if err != nil {
				t.Fatal(err)
			}
			if len(sfAfter.AllPendingEngineDeployAttempts()) != 0 {
				t.Fatalf("deploy attempt receipt was not cleared after addressed delete: %+v", sfAfter.AllPendingEngineDeployAttempts())
			}
		})
	}
}

// MEDIUM 5: When provision encounters HTTP 500 or a dropped connection with an
// empty VM list, DELETE is NEVER called and the answer MUST distinguish
// intentionally retained BootFIP (floating_ip_retained=true, floating_ip_status="retained",
// NO floating_ip_release_unconfirmed) in both EN and RU.
func TestAuditProvision_RetainedBootFIPStatus_ENAndRU(t *testing.T) {
	causes := []struct {
		name string
		err  error
	}{
		{"http_500", clierrors.Wrap(clierrors.CodeAPIError, "internal server error", "", &provision.StatusError{Status: http.StatusInternalServerError})},
		{"dropped_connection", errors.New("connection reset by peer")},
	}
	langs := []struct {
		name      string
		lang      string
		wantWarn  string
		wantCheck string
	}{
		{"EN", i18n.EN, "kept (not released)", "vm_list"},
		{"RU", i18n.RU, "удаление не вызывалось", "vm_list"},
	}

	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	for _, l := range langs {
		for _, c := range causes {
			t.Run(l.name+"_"+c.name, func(t *testing.T) {
				i18n.SetLang(l.lang)
				cloud := &provisionMatrixCloud{
					progressCloud: progressCloud{
						id:     faultID(0x78),
						fields: keyImageFields[2:3],
					},
					createErr: c.err,
					fip:       &provision.FloatingIP{ID: "fip-retained-m5", IPAddress: "203.0.113.155", State: "available"},
					listFn: func(provision.CreateVMRequest) ([]*provision.VM, error) {
						return nil, nil
					},
				}
				r, _ := fastRegistry(t, cloud, provisionCfg)
				text, isErr := r.handlers["provision"](context.Background(), map[string]any{
					"name":           "web",
					"image_metadata": map[string]any{"linux_password": "Secret-M5-Test!"},
					"confirmed":      true,
				})
				if !isErr {
					t.Fatalf("expected error: %s", text)
				}
				if len(cloud.delFIPs) != 0 {
					t.Fatalf("DeleteFloatingIP called %v, want 0 (FIP was intentionally retained)", cloud.delFIPs)
				}
				m := decode(t, text)
				if m["floating_ip_release_unconfirmed"] != nil {
					t.Errorf("floating_ip_release_unconfirmed = %v, want absent when DELETE was never called: %s", m["floating_ip_release_unconfirmed"], text)
				}
				if m["floating_ip_retained"] != true || m["floating_ip_status"] != "retained" {
					t.Errorf("retained status = (%v, %v), want (true, retained): %s", m["floating_ip_retained"], m["floating_ip_status"], text)
				}
				if m["floating_ip_id"] != "fip-retained-m5" || m["floating_ip"] != "203.0.113.155" {
					t.Errorf("FIP fields = (%v, %v), want (fip-retained-m5, 203.0.113.155): %s", m["floating_ip_id"], m["floating_ip"], text)
				}
				warn, _ := m["warning"].(string)
				if !strings.Contains(warn, l.wantWarn) || !strings.Contains(warn, l.wantCheck) {
					t.Errorf("warning (%s) = %q, want %q and %q", l.name, warn, l.wantWarn, l.wantCheck)
				}
				hint, _ := m["hint"].(string)
				if hint == "" {
					t.Errorf("hint (%s) is empty: %s", l.name, text)
				}
				marked := stringList(m["_untrusted"])
				for _, want := range []string{"floating_ip_id", "floating_ip"} {
					if !slices.Contains(marked, want) {
						t.Errorf("_untrusted = %v, missing %q", marked, want)
					}
				}
			})
		}
	}
}

// #9: An untyped error containing "quota" with no HTTP 4xx status must NOT
// trigger BootFIP release in provision (0 DELETE, floating_ip_retained=true).
func TestAuditProvision_UntypedQuotaError_RetainsBootFIP(t *testing.T) {
	cloud := &provisionMatrixCloud{
		progressCloud: progressCloud{
			id:     faultID(0x79),
			fields: keyImageFields[2:3],
		},
		createErr: errors.New("unexpected proxy disconnect while checking quota"),
		fip:       &provision.FloatingIP{ID: "fip-quota-untyped", IPAddress: "203.0.113.177", State: "available"},
		listFn:    func(provision.CreateVMRequest) ([]*provision.VM, error) { return nil, nil },
	}
	r, _ := fastRegistry(t, cloud, provisionCfg)
	text, isErr := r.handlers["provision"](context.Background(), map[string]any{
		"name":           "web",
		"image_metadata": map[string]any{"linux_password": "Secret-Quota-Test!"},
		"confirmed":      true,
	})
	if !isErr {
		t.Fatalf("expected error: %s", text)
	}
	if len(cloud.delFIPs) != 0 {
		t.Fatalf("DeleteFloatingIP called %v on untyped quota error, want 0 deletes", cloud.delFIPs)
	}
	m := decode(t, text)
	if m["floating_ip_retained"] != true || m["floating_ip_release_unconfirmed"] != nil {
		t.Fatalf("untyped quota error answer = %s, want floating_ip_retained=true and no floating_ip_release_unconfirmed", text)
	}
}
