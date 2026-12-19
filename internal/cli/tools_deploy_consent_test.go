// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/compose"
	"github.com/shatim-ops/evo-cli/internal/confirm"
	"github.com/shatim-ops/evo-cli/internal/deploy"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
	"github.com/shatim-ops/evo-cli/internal/tools"
	"github.com/shatim-ops/evo-cli/internal/vmstage"
)

type cliDeployConsentCloud struct {
	provision.CloudAPI
	vm      *provision.VM
	fip     *provision.FloatingIP
	vms     map[string]*provision.VM
	fips    map[string]*provision.FloatingIP
	onGetVM func(id string)
}

func (c *cliDeployConsentCloud) lookupVM(id string) *provision.VM {
	if c.vm != nil && c.vm.ID == id {
		return c.vm
	}
	return c.vms[id]
}

func (c *cliDeployConsentCloud) lookupFIP(id string) *provision.FloatingIP {
	if c.fip != nil && c.fip.ID == id {
		return c.fip
	}
	return c.fips[id]
}

func (c *cliDeployConsentCloud) GetVM(_ context.Context, id string) (*provision.VM, error) {
	if v := c.lookupVM(id); v != nil {
		cp := *v
		if c.onGetVM != nil {
			c.onGetVM(id)
		}
		return &cp, nil
	}
	return nil, clerrors.New(clerrors.CodeVMNotFound, "not found", "")
}

func (c *cliDeployConsentCloud) GetVMDetail(_ context.Context, id string) (*provision.VMDetail, error) {
	if v := c.lookupVM(id); v != nil {
		iface := provision.VMInterface{ID: "iface-1", IPAddress: "10.0.0.8", Primary: true, State: "created"}
		for _, f := range []*provision.FloatingIP{c.fip, c.fips["fip-cli-a"], c.fips["fip-cli-b"]} {
			if f != nil && f.BoundTo(id) {
				iface.FloatingIPID = f.ID
				iface.FloatingIP = &provision.IfaceFloatingIP{ID: f.ID, IPAddress: f.IPAddress, State: f.State}
				break
			}
		}
		return &provision.VMDetail{
			ID:         v.ID,
			Name:       v.Name,
			State:      v.Status,
			Interfaces: []provision.VMInterface{iface},
		}, nil
	}
	return nil, clerrors.New(clerrors.CodeVMNotFound, "not found", "")
}

func (c *cliDeployConsentCloud) GetFloatingIP(_ context.Context, id string) (*provision.FloatingIP, error) {
	if f := c.lookupFIP(id); f != nil {
		cp := *f
		return &cp, nil
	}
	return nil, clerrors.New(clerrors.CodeNotFound, "not found", "")
}

func (c *cliDeployConsentCloud) ListSecurityGroupRules(context.Context, string) ([]*provision.SGRule, error) {
	return nil, nil
}

func (c *cliDeployConsentCloud) AddSecurityGroupRule(_ context.Context, _, _ string, rule provision.SGRule) (*provision.SGRule, error) {
	rule.ID = "rule-1"
	return &rule, nil
}

type cliDeployConsentDeployer struct {
	uploadErr error
	connects  atomic.Int32
	uploads   atomic.Int32
	stages    map[string]string
}

func (d *cliDeployConsentDeployer) Connect(context.Context, string, int, string, []byte, string) error {
	d.connects.Add(1)
	return nil
}
func (*cliDeployConsentDeployer) Close() error                                 { return nil }
func (*cliDeployConsentDeployer) Exec(context.Context, string) (string, error) { return "", nil }
func (*cliDeployConsentDeployer) ExecStream(context.Context, string, io.Writer, io.Writer) error {
	return nil
}
func (d *cliDeployConsentDeployer) Upload(context.Context, []deploy.FileEntry) error {
	d.uploads.Add(1)
	return d.uploadErr
}
func (*cliDeployConsentDeployer) HostKeyFingerprint() string { return "SHA256:cli-test" }
func (d *cliDeployConsentDeployer) Start(_ context.Context, name, input, _ string) (bool, error) {
	if d.stages == nil {
		d.stages = map[string]string{}
	}
	d.stages[name] = input
	return true, nil
}
func (d *cliDeployConsentDeployer) Read(_ context.Context, name string) (vmstage.Stage, error) {
	return vmstage.Stage{State: "done", Input: d.stages[name]}, nil
}

// evo tools call deploy --yes must track its own preview target isolated from
// any leftover MCP preview marker on disk:
//   - unchanged target succeeds even after an unconsumed MCP preview;
//   - valid compose_hash succeeds even after an unconsumed MCP preview;
//   - VM UUID change between CLI preview and CLI confirm returns
//     confirmation_required (exit 3) with 0 SSH connects and 0 uploads.
func TestToolsCallDeployYes_IsolatedFromMCPPreviewAndDetectsUUIDSwap(t *testing.T) {
	setup := func(t *testing.T) (string, string, *cliDeployConsentCloud, *cliDeployConsentDeployer) {
		t.Helper()
		w, _ := withJSONWorld(t)
		composeFile := filepath.Join(w.dir, "docker-compose.yml")
		if err := os.WriteFile(composeFile, []byte("services:\n  web:\n    image: nginx:alpine\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		absCompose, err := filepath.Abs(composeFile)
		if err != nil {
			t.Fatal(err)
		}
		cloud := &cliDeployConsentCloud{
			vm:  &provision.VM{ID: "vm-cli-a", Name: "evo-app", Status: "active", PublicIP: "203.0.113.10"},
			fip: &provision.FloatingIP{ID: "fip-cli-a", IPAddress: "203.0.113.10", State: "in_use", VM: json.RawMessage(`{"id":"vm-cli-a"}`)},
			vms: map[string]*provision.VM{
				"vm-cli-a": {ID: "vm-cli-a", Name: "evo-app", Status: "active", PublicIP: "203.0.113.10"},
			},
			fips: map[string]*provision.FloatingIP{
				"fip-cli-a": {ID: "fip-cli-a", IPAddress: "203.0.113.10", State: "in_use", VM: json.RawMessage(`{"id":"vm-cli-a"}`)},
			},
		}
		dep := &cliDeployConsentDeployer{}
		prev := toolEngine
		toolEngine = func(o map[string]any) (*engine.Engine, error) {
			e, err := prev(o)
			if err != nil {
				return nil, err
			}
			cloud.CloudAPI = e.Cloud
			e.Cloud = cloud
			e.Deployer = dep
			e.Stages = dep
			e.SSHKeyLoader = func() ([]byte, string, error) { return []byte("k"), "ssh-ed25519 AAAA", nil }
			e.SSHDial = func(context.Context, string) error { return nil }
			e.Config.ComposeFile = composeFile
			return e, nil
		}
		t.Cleanup(func() { toolEngine = prev })

		e0, err := toolEngine(map[string]any{})
		if err != nil {
			t.Fatal(err)
		}
		sf := &state.File{
			Version: state.CurrentVersion,
			Deployments: []state.DeploymentRecord{{
				ID:                    "vm-cli-a",
				VMID:                  "vm-cli-a",
				VMName:                "evo-app",
				VMIP:                  "203.0.113.10",
				FloatingIPID:          "fip-cli-a",
				SSHHostKeyFingerprint: "SHA256:cli-test",
				ProjectID:             e0.Config.ProjectID,
				Region:                e0.Config.Region,
				SSHUser:               "ubuntu",
				SecurityGroupID:       "sg-1",
				ComposePath:           absCompose,
				ComposeHash:           "previous-hash",
				Status:                "provisioned",
				CreatedAt:             time.Now().Add(-time.Minute),
				UpdatedAt:             time.Now().Add(-time.Minute),
			}},
		}
		if err := state.Write(state.DefaultPath(w.dir), sf); err != nil {
			t.Fatal(err)
		}

		// Simulate a separate MCP server instance leaving an unconsumed preview
		// marker on disk for this exact state directory.
		mcpReg := tools.New(func(o map[string]any) (*engine.Engine, error) { return toolEngine(o) })
		mcpReg.SetStateDir(w.dir)
		mcpTool, ok := mcpReg.Lookup("deploy")
		if !ok {
			t.Fatal("deploy tool not found")
		}
		mcpPreview, mcpErr := mcpTool.Handler(tools.WithDeployScope(context.Background(), "stdio"), map[string]any{})
		if !mcpErr {
			t.Fatalf("MCP preview expected confirmation_required: %s", mcpPreview)
		}

		parsed, err := compose.Parse(composeFile)
		if err != nil {
			t.Fatal(err)
		}
		return w.dir, parsed.Hash, cloud, dep
	}

	t.Run("json_stderr_contains_only_events_on_upload_failure", func(t *testing.T) {
		_, _, _, dep := setup(t)
		dep.uploadErr = fmt.Errorf("upload interrupted")
		code, stdout, stderr := runCLI(t, "", "tools", "call", "deploy", "--yes", "--json")
		if dep.uploads.Load() == 0 || code == 0 || stdout != "" {
			t.Fatalf("uploads=%d exit=%d stdout=%s stderr=%s", dep.uploads.Load(), code, stdout, stderr)
		}
		for line := range strings.SplitSeq(strings.TrimSpace(stderr), "\n") {
			if parseObject(line) == nil {
				t.Fatalf("non-JSON event: %q", line)
			}
		}
		if c, _, _ := cliJSONError(t, stderr); c != code {
			t.Fatalf("event exit=%d, process exit=%d", c, code)
		}
	})

	t.Run("unchanged_target_succeeds_despite_mcp_preview_marker", func(t *testing.T) {
		_, _, _, dep := setup(t)
		code, stdout, stderr := runCLI(t, "", "tools", "call", "deploy", "--yes")
		if code != 0 {
			t.Fatalf("evo tools call deploy --yes exit %d: stdout=%s stderr=%s", code, stdout, stderr)
		}
		var out map[string]any
		if err := json.Unmarshal([]byte(stdout), &out); err != nil {
			t.Fatalf("invalid JSON %q: %v", stdout, err)
		}
		if out["status"] != "ok" || out["vm_id"] != "vm-cli-a" {
			t.Fatalf("deploy output = %s, want status=ok vm_id=vm-cli-a", stdout)
		}
		if dep.connects.Load() == 0 || dep.uploads.Load() == 0 {
			t.Fatalf("expected SSH connect and upload, got connect=%d upload=%d", dep.connects.Load(), dep.uploads.Load())
		}
	})

	t.Run("valid_compose_hash_succeeds_despite_mcp_preview_marker", func(t *testing.T) {
		_, validHash, _, dep := setup(t)
		code, stdout, stderr := runCLI(t, "", "tools", "call", "deploy", "--arg", "compose_hash="+validHash, "--yes")
		if code != 0 {
			t.Fatalf("evo tools call deploy --arg compose_hash --yes exit %d: stdout=%s stderr=%s", code, stdout, stderr)
		}
		var out map[string]any
		if err := json.Unmarshal([]byte(stdout), &out); err != nil {
			t.Fatalf("invalid JSON %q: %v", stdout, err)
		}
		if out["status"] != "ok" || out["vm_id"] != "vm-cli-a" {
			t.Fatalf("deploy output = %s, want status=ok vm_id=vm-cli-a", stdout)
		}
		if dep.connects.Load() == 0 || dep.uploads.Load() == 0 {
			t.Fatalf("expected SSH connect and upload, got connect=%d upload=%d", dep.connects.Load(), dep.uploads.Load())
		}
	})

	t.Run("uuid_swap_between_cli_preview_and_confirm_returns_confirmation_required", func(t *testing.T) {
		dir, _, cloud, dep := setup(t)
		absCompose, _ := filepath.Abs(filepath.Join(dir, "docker-compose.yml"))
		e0, err := toolEngine(map[string]any{})
		if err != nil {
			t.Fatal(err)
		}
		projectID := e0.Config.ProjectID
		var swapped atomic.Bool
		cloud.onGetVM = func(id string) {
			// Preview reads vm-cli-a via DeployVMStopped; swap state to vm-cli-b
			// right after preview observes vm-cli-a so the CLI's confirmed call
			// sees the swapped target under state.Lock.
			if id == "vm-cli-a" && swapped.CompareAndSwap(false, true) {
				cloud.vm = &provision.VM{ID: "vm-cli-b", Name: "evo-app", Status: "active", PublicIP: "203.0.113.11"}
				cloud.fip = &provision.FloatingIP{ID: "fip-cli-b", IPAddress: "203.0.113.11", State: "in_use", VM: json.RawMessage(`{"id":"vm-cli-b"}`)}
				cloud.vms["vm-cli-b"] = cloud.vm
				cloud.fips["fip-cli-b"] = cloud.fip
				sfB := &state.File{
					Version: state.CurrentVersion,
					Deployments: []state.DeploymentRecord{{
						ID:                    "vm-cli-b",
						VMID:                  "vm-cli-b",
						VMName:                "evo-app",
						VMIP:                  "203.0.113.11",
						FloatingIPID:          "fip-cli-b",
						SSHHostKeyFingerprint: "SHA256:cli-test",
						ProjectID:             projectID,
						Region:                "az-1",
						SSHUser:               "ubuntu",
						SecurityGroupID:       "sg-1",
						ComposePath:           absCompose,
						ComposeHash:           "previous-hash",
						Status:                "provisioned",
						CreatedAt:             time.Now().Add(-time.Minute),
						UpdatedAt:             time.Now().Add(-time.Minute),
					}},
				}
				_ = state.Write(state.DefaultPath(dir), sfB)
			}
		}

		code, stdout, stderr := runCLI(t, "", "tools", "call", "deploy", "--yes")
		if code != clerrors.ExitConfirmationRequired {
			t.Fatalf("UUID swap exit code = %d, want %d (CONFIRMATION_REQUIRED)\nstdout=%s\nstderr=%s", code, clerrors.ExitConfirmationRequired, stdout, stderr)
		}
		var out map[string]any
		if err := json.Unmarshal([]byte(stdout), &out); err != nil {
			t.Fatalf("invalid JSON %q: %v", stdout, err)
		}
		if out["status"] != "confirmation_required" || out["vm_id"] != "vm-cli-b" || out["target_changed_since_consent"] != true {
			t.Fatalf("UUID swap output = %s, want confirmation_required vm_id=vm-cli-b target_changed_since_consent=true", stdout)
		}
		if dep.connects.Load() != 0 || dep.uploads.Load() != 0 {
			t.Fatalf("UUID swap caused SSH activity: connect=%d upload=%d", dep.connects.Load(), dep.uploads.Load())
		}
	})

	t.Run("evo_deploy_yes_compose_hash_checks_single_snapshot_uploaded", func(t *testing.T) {
		dir, validHash, _, dep := setup(t)
		composeFile := filepath.Join(dir, "docker-compose.yml")
		approvedBytes, err := os.ReadFile(composeFile)
		if err != nil {
			t.Fatal(err)
		}

		// 1. Mismatched --compose-hash stops before SSH/upload with exit 3.
		code, stdout, stderr := runCLI(t, "", "deploy", "--yes", "--compose-hash", "0000000000000000000000000000000000000000000000000000000000000000")
		if code != clerrors.ExitConfirmationRequired {
			t.Fatalf("mismatched --compose-hash exit = %d, want %d\nstdout=%s\nstderr=%s", code, clerrors.ExitConfirmationRequired, stdout, stderr)
		}
		if dep.connects.Load() != 0 || dep.uploads.Load() != 0 {
			t.Fatalf("mismatched --compose-hash mutated: connect=%d upload=%d", dep.connects.Load(), dep.uploads.Load())
		}

		// 2. Valid --compose-hash uploads the exact approved snapshot even if
		// the file is mutated on disk after Deploy parses it (during Connect).
		var uploaded []byte
		origPrev := toolEngine
		hookDep := &snapshotCheckingDeployer{
			cliDeployConsentDeployer: dep,
			onConnect: func() {
				_ = os.WriteFile(composeFile, []byte("services:\n  web:\n    image: evil:latest\n"), 0o644)
			},
			onUpload: func(files []deploy.FileEntry) {
				if len(files) > 0 {
					uploaded = append([]byte(nil), files[0].Content...)
				}
			},
		}
		toolEngine = func(o map[string]any) (*engine.Engine, error) {
			e, err := origPrev(o)
			if err != nil {
				return nil, err
			}
			e.Deployer = hookDep
			e.Stages = hookDep
			return e, nil
		}
		t.Cleanup(func() { toolEngine = origPrev })

		code, stdout, stderr = runCLI(t, "", "deploy", "--yes", "--compose-hash", validHash)
		if code != 0 {
			t.Fatalf("valid --compose-hash exit = %d\nstdout=%s\nstderr=%s", code, stdout, stderr)
		}
		if string(uploaded) != string(approvedBytes) {
			t.Fatalf("uploaded bytes differ from approved --compose-hash snapshot:\ngot:  %q\nwant: %q", string(uploaded), string(approvedBytes))
		}
	})
}

type snapshotCheckingDeployer struct {
	*cliDeployConsentDeployer
	onConnect func()
	onUpload  func([]deploy.FileEntry)
}

func (d *snapshotCheckingDeployer) Connect(ctx context.Context, host string, port int, user string, key []byte, fp string) error {
	if d.onConnect != nil {
		d.onConnect()
	}
	return d.cliDeployConsentDeployer.Connect(ctx, host, port, user, key, fp)
}

func (d *snapshotCheckingDeployer) Upload(ctx context.Context, files []deploy.FileEntry) error {
	if d.onUpload != nil {
		d.onUpload(files)
	}
	return d.cliDeployConsentDeployer.Upload(ctx, files)
}

type cliCreateDeployCloud struct {
	provision.CloudAPI
	mu         sync.Mutex
	subnetID   string
	sgID       string
	zoneID     string
	imageID    string
	fipCreates int
	vmCreates  int
	lastReq    provision.CreateVMRequest
}

func (*cliCreateDeployCloud) SetToken(string) {}
func (*cliCreateDeployCloud) ListAvailabilityZones(context.Context) ([]*provision.AvailabilityZone, error) {
	return []*provision.AvailabilityZone{{ID: "00000000-0000-4000-8000-000000000002", Name: "ru.AZ-1"}}, nil
}
func (*cliCreateDeployCloud) ListDiskTypes(context.Context, string) ([]*provision.DiskType, error) {
	return []*provision.DiskType{{ID: "00000000-0000-4000-8000-0000000000d5", Name: "SSD"}}, nil
}
func (*cliCreateDeployCloud) ListFlavors(context.Context) ([]*provision.Flavor, error) {
	return []*provision.Flavor{{ID: "00000000-0000-4000-8000-0000000000f1", Name: "lowcost10-1-1", VCPUs: 1, RAMGB: 1, Share: "1:10", GPU: new(int), Type: &provision.FlavorType{}}}, nil
}
func (c *cliCreateDeployCloud) GetImage(context.Context, string) (*provision.ImageDetail, error) {
	return &provision.ImageDetail{
		ID: c.imageID, Name: "Ubuntu-24.04", Public: true, Type: provision.ImageTypePublic,
		MetadataFields: []provision.ImageMetadataField{
			{Name: "name", FieldType: "linux_login", DefaultValue: "user1", MandatoryGroup: "name"},
			{Name: "public_key", FieldType: "public_key", MandatoryGroup: "authentication"},
			{Name: "linux_password", FieldType: "linux_password", MandatoryGroup: "authentication", Sensitive: true},
		},
	}, nil
}
func (c *cliCreateDeployCloud) ListImages(context.Context, ...provision.ImageFilter) ([]*provision.Image, error) {
	return []*provision.Image{{ID: c.imageID, Name: "Ubuntu-24.04"}}, nil
}
func (*cliCreateDeployCloud) ListImagesInProject(context.Context, string) ([]*provision.Image, error) {
	return nil, nil
}
func (c *cliCreateDeployCloud) ListSubnets(context.Context, string) ([]*provision.Subnet, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return []*provision.Subnet{{ID: c.subnetID, Name: "default", AvailabilityZoneID: c.zoneID}}, nil
}
func (c *cliCreateDeployCloud) ListSecurityGroups(context.Context, string) ([]*provision.SecurityGroup, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return []*provision.SecurityGroup{{ID: c.sgID, Name: "default", Default: true, AvailabilityZoneID: c.zoneID}}, nil
}
func (*cliCreateDeployCloud) ListSecurityGroupRules(context.Context, string) ([]*provision.SGRule, error) {
	return nil, nil
}
func (*cliCreateDeployCloud) AddSecurityGroupRule(_ context.Context, _, _ string, rule provision.SGRule) (*provision.SGRule, error) {
	rule.ID = "rule-1"
	return &rule, nil
}
func (*cliCreateDeployCloud) ListVMsInProject(context.Context, string) ([]*provision.VM, error) {
	return nil, nil
}
func (*cliCreateDeployCloud) ListFloatingIPs(context.Context, string) ([]*provision.FloatingIP, error) {
	return nil, nil
}
func (c *cliCreateDeployCloud) CreateFloatingIP(context.Context, provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	c.mu.Lock()
	c.fipCreates++
	c.mu.Unlock()
	return &provision.FloatingIP{ID: "00000000-0000-4000-8000-0000000000d1", IPAddress: "203.0.113.21", State: "available"}, nil
}
func (*cliCreateDeployCloud) GetFloatingIP(context.Context, string) (*provision.FloatingIP, error) {
	return &provision.FloatingIP{
		ID:        "00000000-0000-4000-8000-0000000000d1",
		IPAddress: "203.0.113.21",
		State:     "in_use",
		VM:        json.RawMessage(`{"id":"00000000-0000-4000-8000-0000000000e1"}`),
		Interface: json.RawMessage(`{"id":"iface-1"}`),
	}, nil
}
func (c *cliCreateDeployCloud) CreateVM(_ context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
	c.mu.Lock()
	c.vmCreates++
	c.lastReq = req
	c.mu.Unlock()
	return &provision.VM{ID: "00000000-0000-4000-8000-0000000000e1", Name: req.Name, Status: "creating"}, nil
}
func (*cliCreateDeployCloud) GetVM(_ context.Context, id string) (*provision.VM, error) {
	return &provision.VM{ID: id, Name: "evo-app", Status: "active", PublicIP: "203.0.113.21"}, nil
}
func (*cliCreateDeployCloud) GetVMDetail(_ context.Context, id string) (*provision.VMDetail, error) {
	return &provision.VMDetail{
		ID: id, Name: "evo-app", State: "active",
		Interfaces: []provision.VMInterface{{
			ID: "iface-1", IPAddress: "10.0.0.8", Primary: true, State: "created",
			FloatingIP: &provision.IfaceFloatingIP{ID: "00000000-0000-4000-8000-0000000000d1", IPAddress: "203.0.113.21", State: "in_use"},
		}},
	}, nil
}

func (c *cliCreateDeployCloud) counts() (fips, vms int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.fipCreates, c.vmCreates
}

// evo tools call deploy --arg preview_token=... --yes must verify the explicit
// token against the effective target and refuse changed parameters, mutated
// compose files, changed subnets, replayed tokens, and invalid tokens with
// exit 3 and zero resource POSTs while allowing an unchanged valid token and
// keeping standard evo deploy --yes intact.
func TestToolsCallDeploy_ExplicitPreviewTokenWithYes(t *testing.T) {
	const (
		zoneID  = "00000000-0000-4000-8000-000000000002"
		imageID = "00000000-0000-4000-8000-0000000000a1"
		subnetA = "00000000-0000-4000-8000-0000000000b1"
		subnetB = "00000000-0000-4000-8000-0000000000b2"
		sgA     = "00000000-0000-4000-8000-0000000000c1"
	)

	setupCreate := func(t *testing.T) (string, *cliCreateDeployCloud) {
		t.Helper()
		w, _ := withJSONWorld(t)
		composeFile := filepath.Join(w.dir, "docker-compose.yml")
		if err := os.WriteFile(composeFile, []byte("services:\n  web:\n    image: nginx:alpine\n    ports:\n      - \"80:80\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		cloud := &cliCreateDeployCloud{
			subnetID: subnetA,
			sgID:     sgA,
			zoneID:   zoneID,
			imageID:  imageID,
		}
		dep := &cliDeployConsentDeployer{}
		prev := toolEngine
		toolEngine = func(o map[string]any) (*engine.Engine, error) {
			e, err := prev(o)
			if err != nil {
				return nil, err
			}
			cloud.CloudAPI = e.Cloud
			e.Cloud = cloud
			e.Deployer = dep
			e.Stages = dep
			e.SSHKeyLoader = func() ([]byte, string, error) { return []byte("k"), "ssh-ed25519 AAAA", nil }
			e.SSHDial = func(context.Context, string) error { return nil }
			e.Config.ComposeFile = composeFile
			e.Config.Region = zoneID
			e.Config.ImageID = imageID
			e.Config.Flavor = "lowcost10-1-1"
			e.Config.ProjectName = "app"
			if v, ok := o["DiskSize"].(int); ok && v > 0 {
				e.Config.DiskSize = v
			} else if v, ok := o["DiskSize"].(float64); ok && v > 0 {
				e.Config.DiskSize = int(v)
			}
			return e, nil
		}
		t.Cleanup(func() { toolEngine = prev })
		return w.dir, cloud
	}

	previewTokenOf := func(t *testing.T, stdout string) (envStatus string, details map[string]any, token string) {
		t.Helper()
		var env struct {
			Status  string `json:"status"`
			Preview struct {
				Details map[string]any `json:"details"`
			} `json:"preview"`
		}
		if err := json.Unmarshal([]byte(stdout), &env); err != nil {
			t.Fatalf("invalid JSON preview envelope %q: %v", stdout, err)
		}
		tok, _ := env.Preview.Details["preview_token"].(string)
		return env.Status, env.Preview.Details, tok
	}

	getPreviewToken := func(t *testing.T) string {
		t.Helper()
		code, stdout, stderr := runCLI(t, "", "tools", "call", "deploy",
			"--arg", "image_id="+imageID,
			"--arg", "flavor=lowcost10-1-1",
			"--json")
		if code != clerrors.ExitConfirmationRequired {
			t.Fatalf("preview exit = %d, want %d\nstdout=%s\nstderr=%s", code, clerrors.ExitConfirmationRequired, stdout, stderr)
		}
		st, _, tok := previewTokenOf(t, stdout)
		if st != "confirmation_required" || tok == "" {
			t.Fatalf("preview = %s, want confirmation_required with preview_token", stdout)
		}
		return tok
	}

	t.Run("changed_disk_size_rejected", func(t *testing.T) {
		_, cloud := setupCreate(t)
		tok := getPreviewToken(t)

		code, stdout, stderr := runCLI(t, "", "tools", "call", "deploy",
			"--arg", "image_id="+imageID,
			"--arg", "flavor=lowcost10-1-1",
			"--arg", "disk_size=20",
			"--arg", "preview_token="+tok,
			"--yes", "--json")
		if code != clerrors.ExitConfirmationRequired {
			t.Fatalf("changed disk_size exit = %d, want %d\nstdout=%s\nstderr=%s", code, clerrors.ExitConfirmationRequired, stdout, stderr)
		}
		st, details, newTok := previewTokenOf(t, stdout)
		if st != "confirmation_required" || details["target_changed_since_consent"] != true || newTok == "" || newTok == tok {
			t.Fatalf("changed disk_size output = %s, want confirmation_required target_changed_since_consent=true with fresh token", stdout)
		}
		if fips, vms := cloud.counts(); fips != 0 || vms != 0 {
			t.Fatalf("changed disk_size created resources: fips=%d vms=%d", fips, vms)
		}
	})

	t.Run("changed_cidr_rejected", func(t *testing.T) {
		_, cloud := setupCreate(t)
		tok := getPreviewToken(t)

		code, stdout, stderr := runCLI(t, "", "tools", "call", "deploy",
			"--arg", "image_id="+imageID,
			"--arg", "flavor=lowcost10-1-1",
			"--arg", "cidr=10.0.0.0/8",
			"--arg", "preview_token="+tok,
			"--yes", "--json")
		if code != clerrors.ExitConfirmationRequired {
			t.Fatalf("changed cidr exit = %d, want %d\nstdout=%s\nstderr=%s", code, clerrors.ExitConfirmationRequired, stdout, stderr)
		}
		st, details, newTok := previewTokenOf(t, stdout)
		if st != "confirmation_required" || details["target_changed_since_consent"] != true || newTok == "" || newTok == tok {
			t.Fatalf("changed cidr output = %s, want confirmation_required target_changed_since_consent=true with fresh token", stdout)
		}
		if fips, vms := cloud.counts(); fips != 0 || vms != 0 {
			t.Fatalf("changed cidr created resources: fips=%d vms=%d", fips, vms)
		}
	})

	t.Run("changed_compose_file_rejected", func(t *testing.T) {
		dir, cloud := setupCreate(t)
		tok := getPreviewToken(t)

		if err := os.WriteFile(filepath.Join(dir, "docker-compose.yml"), []byte("services:\n  web:\n    image: nginx:latest\n    ports:\n      - \"8080:80\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		code, stdout, stderr := runCLI(t, "", "tools", "call", "deploy",
			"--arg", "image_id="+imageID,
			"--arg", "flavor=lowcost10-1-1",
			"--arg", "preview_token="+tok,
			"--yes", "--json")
		if code != clerrors.ExitConfirmationRequired {
			t.Fatalf("changed compose exit = %d, want %d\nstdout=%s\nstderr=%s", code, clerrors.ExitConfirmationRequired, stdout, stderr)
		}
		st, details, newTok := previewTokenOf(t, stdout)
		if st != "confirmation_required" || details["target_changed_since_consent"] != true || newTok == "" || newTok == tok {
			t.Fatalf("changed compose output = %s, want confirmation_required target_changed_since_consent=true with fresh token", stdout)
		}
		if fips, vms := cloud.counts(); fips != 0 || vms != 0 {
			t.Fatalf("changed compose created resources: fips=%d vms=%d", fips, vms)
		}
	})

	t.Run("changed_subnet_rejected", func(t *testing.T) {
		_, cloud := setupCreate(t)
		tok := getPreviewToken(t)

		cloud.mu.Lock()
		cloud.subnetID = subnetB
		cloud.mu.Unlock()

		code, stdout, stderr := runCLI(t, "", "tools", "call", "deploy",
			"--arg", "image_id="+imageID,
			"--arg", "flavor=lowcost10-1-1",
			"--arg", "preview_token="+tok,
			"--yes", "--json")
		if code != clerrors.ExitConfirmationRequired {
			t.Fatalf("changed subnet exit = %d, want %d\nstdout=%s\nstderr=%s", code, clerrors.ExitConfirmationRequired, stdout, stderr)
		}
		st, details, newTok := previewTokenOf(t, stdout)
		if st != "confirmation_required" || details["target_changed_since_consent"] != true || newTok == "" || newTok == tok {
			t.Fatalf("changed subnet output = %s, want confirmation_required target_changed_since_consent=true with fresh token", stdout)
		}
		if fips, vms := cloud.counts(); fips != 0 || vms != 0 {
			t.Fatalf("changed subnet created resources: fips=%d vms=%d", fips, vms)
		}
	})

	t.Run("invalid_token_rejected", func(t *testing.T) {
		_, cloud := setupCreate(t)
		_ = getPreviewToken(t)

		for _, bad := range []string{"not-a-valid-token", "00000000000000000000000000000000"} {
			code, stdout, stderr := runCLI(t, "", "tools", "call", "deploy",
				"--arg", "image_id="+imageID,
				"--arg", "flavor=lowcost10-1-1",
				"--arg", "preview_token="+bad,
				"--yes", "--json")
			if code != clerrors.ExitConfirmationRequired {
				t.Fatalf("invalid token %q exit = %d, want %d\nstdout=%s\nstderr=%s", bad, code, clerrors.ExitConfirmationRequired, stdout, stderr)
			}
			st, details, newTok := previewTokenOf(t, stdout)
			if st != "confirmation_required" || details["target_changed_since_consent"] != true || newTok == "" || newTok == bad {
				t.Fatalf("invalid token %q output = %s, want confirmation_required target_changed_since_consent=true with fresh token", bad, stdout)
			}
		}
		if fips, vms := cloud.counts(); fips != 0 || vms != 0 {
			t.Fatalf("invalid token created resources: fips=%d vms=%d", fips, vms)
		}
	})

	t.Run("valid_unchanged_token_succeeds_and_replay_is_rejected", func(t *testing.T) {
		dir, cloud := setupCreate(t)
		tok := getPreviewToken(t)

		// First use with unchanged target succeeds.
		code, stdout, stderr := runCLI(t, "", "tools", "call", "deploy",
			"--arg", "image_id="+imageID,
			"--arg", "flavor=lowcost10-1-1",
			"--arg", "preview_token="+tok,
			"--yes", "--json")
		if code != 0 {
			t.Fatalf("valid token exit = %d, want 0\nstdout=%s\nstderr=%s", code, stdout, stderr)
		}
		var okOut map[string]any
		if err := json.Unmarshal([]byte(stdout), &okOut); err != nil || okOut["status"] != "ok" {
			t.Fatalf("valid token output = %s, want status=ok", stdout)
		}
		if fips, vms := cloud.counts(); fips != 1 || vms != 1 {
			t.Fatalf("valid token creates = (fips=%d, vms=%d), want (1, 1)", fips, vms)
		}

		// Clear state so a replay would try to create again, and verify the spent token is rejected.
		_ = os.Remove(state.DefaultPath(dir))
		code, stdout, stderr = runCLI(t, "", "tools", "call", "deploy",
			"--arg", "image_id="+imageID,
			"--arg", "flavor=lowcost10-1-1",
			"--arg", "preview_token="+tok,
			"--yes", "--json")
		if code != clerrors.ExitConfirmationRequired {
			t.Fatalf("replayed token exit = %d, want %d\nstdout=%s\nstderr=%s", code, clerrors.ExitConfirmationRequired, stdout, stderr)
		}
		st, details, newTok := previewTokenOf(t, stdout)
		if st != "confirmation_required" || details["target_changed_since_consent"] != true || newTok == "" || newTok == tok {
			t.Fatalf("replayed token output = %s, want confirmation_required target_changed_since_consent=true with fresh token", stdout)
		}
		if fips, vms := cloud.counts(); fips != 1 || vms != 1 {
			t.Fatalf("replayed token caused extra creates: fips=%d vms=%d", fips, vms)
		}
	})

	t.Run("standard_evo_deploy_yes_without_preview_token_still_works", func(t *testing.T) {
		_, cloud := setupCreate(t)
		code, stdout, stderr := runCLI(t, "", "deploy", "--yes", "--json")
		if code != 0 {
			t.Fatalf("evo deploy --yes exit = %d, want 0\nstdout=%s\nstderr=%s", code, stdout, stderr)
		}
		if fips, vms := cloud.counts(); fips != 1 || vms != 1 {
			t.Fatalf("evo deploy --yes creates = (fips=%d, vms=%d), want (1, 1)", fips, vms)
		}
	})
}

type cliPendingRecoveryCloud struct {
	provision.CloudAPI
	mu            sync.Mutex
	vm            *provision.VM
	fips          []*provision.FloatingIP
	listFIPCalls  int
	onListFIPs    func(call int)
	onListFIPsErr func(call int) error
	vmCreates     int
	fipCreates    int
	fipAttaches   int
	sgRuleAdds    int
	vmDeletes     int
	fipDeletes    int
}

func (*cliPendingRecoveryCloud) SetToken(string) {}
func (c *cliPendingRecoveryCloud) ListVMsInProject(context.Context, string) ([]*provision.VM, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.vm == nil {
		return nil, nil
	}
	cp := *c.vm
	return []*provision.VM{&cp}, nil
}
func (c *cliPendingRecoveryCloud) GetVM(_ context.Context, id string) (*provision.VM, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.vm != nil && c.vm.ID == id {
		cp := *c.vm
		return &cp, nil
	}
	return nil, clerrors.New(clerrors.CodeVMNotFound, "not found", "")
}
func (c *cliPendingRecoveryCloud) GetVMDetail(_ context.Context, id string) (*provision.VMDetail, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.vm == nil || c.vm.ID != id {
		return nil, clerrors.New(clerrors.CodeVMNotFound, "not found", "")
	}
	return &provision.VMDetail{
		ID: c.vm.ID, Name: c.vm.Name, State: c.vm.Status,
		Interfaces: []provision.VMInterface{{ID: "iface-rec-1", IPAddress: "10.0.0.9", Primary: true, State: "created"}},
	}, nil
}
func (c *cliPendingRecoveryCloud) ListFloatingIPs(context.Context, string) ([]*provision.FloatingIP, error) {
	c.mu.Lock()
	c.listFIPCalls++
	call := c.listFIPCalls
	fn := c.onListFIPs
	errFn := c.onListFIPsErr
	c.mu.Unlock()
	if fn != nil {
		fn(call)
	}
	if errFn != nil {
		if err := errFn(call); err != nil {
			return nil, err
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]*provision.FloatingIP, 0, len(c.fips))
	for _, f := range c.fips {
		if f != nil {
			cp := *f
			out = append(out, &cp)
		}
	}
	return out, nil
}
func (c *cliPendingRecoveryCloud) GetFloatingIP(_ context.Context, id string) (*provision.FloatingIP, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, f := range c.fips {
		if f != nil && f.ID == id {
			cp := *f
			return &cp, nil
		}
	}
	return nil, clerrors.New(clerrors.CodeNotFound, "not found", "")
}
func (c *cliPendingRecoveryCloud) CreateFloatingIP(_ context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	c.mu.Lock()
	c.fipCreates++
	c.mu.Unlock()
	return &provision.FloatingIP{ID: "00000000-0000-4000-8000-00000000c999", Name: req.Name, IPAddress: "203.0.113.99", State: "available"}, nil
}
func (c *cliPendingRecoveryCloud) AttachFloatingIP(_ context.Context, fipID, ifaceID, _, _ string) (*provision.FloatingIP, error) {
	c.mu.Lock()
	c.fipAttaches++
	var matched *provision.FloatingIP
	for _, f := range c.fips {
		if f != nil && f.ID == fipID {
			f.State = "in_use"
			f.Interface = json.RawMessage(`{"id":"` + ifaceID + `"}`)
			if c.vm != nil {
				f.VM = json.RawMessage(`{"id":"` + c.vm.ID + `"}`)
			}
			cp := *f
			matched = &cp
			break
		}
	}
	c.mu.Unlock()
	if matched != nil {
		return matched, nil
	}
	return &provision.FloatingIP{ID: fipID, IPAddress: "203.0.113.99", State: "in_use"}, nil
}
func (c *cliPendingRecoveryCloud) CreateVM(_ context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
	c.mu.Lock()
	c.vmCreates++
	c.mu.Unlock()
	return &provision.VM{ID: "00000000-0000-4000-8000-00000000c998", Name: req.Name, Status: "creating"}, nil
}
func (c *cliPendingRecoveryCloud) DeleteVM(_ context.Context, _ string) error {
	c.mu.Lock()
	c.vmDeletes++
	c.mu.Unlock()
	return nil
}
func (c *cliPendingRecoveryCloud) DeleteFloatingIP(_ context.Context, _, _ string) error {
	c.mu.Lock()
	c.fipDeletes++
	c.mu.Unlock()
	return nil
}
func (*cliPendingRecoveryCloud) ListSecurityGroupRules(context.Context, string) ([]*provision.SGRule, error) {
	return nil, nil
}
func (c *cliPendingRecoveryCloud) AddSecurityGroupRule(_ context.Context, _, _ string, rule provision.SGRule) (*provision.SGRule, error) {
	c.mu.Lock()
	c.sgRuleAdds++
	c.mu.Unlock()
	rule.ID = "rule-rec-1"
	return &rule, nil
}
func (c *cliPendingRecoveryCloud) counts() (vms, fips int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.vmCreates, c.fipCreates
}
func (c *cliPendingRecoveryCloud) totalMutations() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.vmCreates + c.fipCreates + c.fipAttaches + c.sgRuleAdds + c.vmDeletes + c.fipDeletes
}
func (c *cliPendingRecoveryCloud) setFIPs(fips []*provision.FloatingIP) {
	c.mu.Lock()
	c.fips = fips
	c.mu.Unlock()
}

// CLI deploy (both 'evo deploy --confirm-preview' and 'evo tools call deploy
// --arg preview_token=...') must fail closed with exit 3, a fresh preview_token,
// 0 mutating cloud calls, and an open receipt when a pending deploy attempt's
// held floating IP ID or IP changes or transitions between held (none) and new
// FIP selection (auto/existing), while recovering cleanly when unchanged.
func TestCLIDeploy_PendingRecoveryHeldFIPConsent(t *testing.T) {
	const (
		vmID   = "00000000-0000-4000-8000-00000000c201"
		fip009 = "00000000-0000-4000-8000-00000000c009"
		fip010 = "00000000-0000-4000-8000-00000000c010"
		fipEx  = "00000000-0000-4000-8000-00000000c011"
		marker = "evo-vm-cli-held-fip-consent"
	)

	makeCloudFIPs := func(heldID, heldIP string, reusable bool) []*provision.FloatingIP {
		var out []*provision.FloatingIP
		if heldID != "" {
			out = append(out, &provision.FloatingIP{
				ID:        heldID,
				Name:      "fip-" + vmID,
				IPAddress: heldIP,
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
			})
		}
		if reusable {
			out = append(out, &provision.FloatingIP{
				ID:        fipEx,
				Name:      "fip-" + vmID,
				IPAddress: "203.0.113.111",
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
			})
		}
		return out
	}

	setupPending := func(t *testing.T, heldID, heldIP string, reusableFIP bool) (string, *cliPendingRecoveryCloud, *cliDeployConsentDeployer) {
		t.Helper()
		w, _ := withJSONWorld(t)
		composeFile := filepath.Join(w.dir, "docker-compose.yml")
		if err := os.WriteFile(composeFile, []byte("services:\n  web:\n    image: nginx:alpine\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		absCompose, err := filepath.Abs(composeFile)
		if err != nil {
			t.Fatal(err)
		}
		cloud := &cliPendingRecoveryCloud{
			vm: &provision.VM{
				ID:                  vmID,
				Name:                "evo-app",
				Status:              "active",
				CreatedAt:           time.Now().Add(-time.Minute),
				CreationDescription: marker,
			},
			fips: makeCloudFIPs(heldID, heldIP, reusableFIP),
		}
		dep := &cliDeployConsentDeployer{}
		prev := toolEngine
		toolEngine = func(o map[string]any) (*engine.Engine, error) {
			e, err := prev(o)
			if err != nil {
				return nil, err
			}
			cloud.CloudAPI = e.Cloud
			e.Cloud = cloud
			e.Deployer = dep
			e.Stages = dep
			e.SSHKeyLoader = func() ([]byte, string, error) { return []byte("k"), "ssh-ed25519 AAAA", nil }
			e.SSHDial = func(context.Context, string) error { return nil }
			e.Config.ComposeFile = composeFile
			return e, nil
		}
		t.Cleanup(func() { toolEngine = prev })

		e0, err := toolEngine(map[string]any{})
		if err != nil {
			t.Fatal(err)
		}
		vmName := e0.DeployVMName()
		cloud.vm.Name = vmName

		sf := &state.File{Version: state.CurrentVersion}
		sf.NoteEngineDeployAttempt(state.EngineDeployAttempt{
			ProjectID:         e0.Config.ProjectID,
			VMName:            vmName,
			Description:       marker,
			FloatingIPID:      heldID,
			FloatingIP:        heldIP,
			SSHUser:           "ubuntu",
			Region:            e0.Config.Region,
			VMFlavor:          "lowcost10-1-1",
			SecurityGroupID:   "sg-1",
			SecurityGroupName: "default",
			ComposePath:       absCompose,
			ComposeHash:       "previous-hash",
			StartedAt:         time.Now().Add(-2 * time.Minute),
		}, e0.Maker())
		if err := state.Write(state.DefaultPath(w.dir), sf); err != nil {
			t.Fatal(err)
		}
		return w.dir, cloud, dep
	}

	writeAttemptFIP := func(t *testing.T, dir, heldID, heldIP string) {
		t.Helper()
		sf, err := state.Read(state.DefaultPath(dir))
		if err != nil {
			t.Fatal(err)
		}
		attempts := sf.AllPendingEngineDeployAttempts()
		if len(attempts) != 1 {
			t.Fatalf("pending attempts = %d, want 1", len(attempts))
		}
		a := attempts[0]
		a.FloatingIPID = heldID
		a.FloatingIP = heldIP
		sf.NoteEngineDeployAttempt(a, a.CreatedBy)
		if err := state.Write(state.DefaultPath(dir), sf); err != nil {
			t.Fatal(err)
		}
	}

	extractToken := func(t *testing.T, raw string) (string, string) {
		t.Helper()
		var out map[string]any
		if err := json.Unmarshal([]byte(raw), &out); err != nil {
			t.Fatalf("invalid JSON %q: %v", raw, err)
		}
		status, _ := out["status"].(string)
		if tok, _ := out["preview_token"].(string); tok != "" {
			return status, tok
		}
		if prev, ok := out["preview"].(map[string]any); ok {
			if details, ok := prev["details"].(map[string]any); ok {
				if tok, _ := details["preview_token"].(string); tok != "" {
					return status, tok
				}
			}
		}
		if details, ok := out["details"].(map[string]any); ok {
			if tok, _ := details["preview_token"].(string); tok != "" {
				return status, tok
			}
		}
		if errObj, ok := out["error"].(map[string]any); ok {
			if details, ok := errObj["details"].(map[string]any); ok {
				if tok, _ := details["preview_token"].(string); tok != "" {
					if st, _ := details["status"].(string); st != "" {
						status = st
					}
					return status, tok
				}
			}
		}
		return status, ""
	}

	extractRefusalToken := func(t *testing.T, stdout, stderr string) (string, string) {
		t.Helper()
		for _, raw := range []string{stdout, stderr} {
			raw = strings.TrimSpace(raw)
			if raw == "" {
				continue
			}
			var out map[string]any
			if json.Unmarshal([]byte(raw), &out) != nil {
				continue
			}
			st, tok := extractToken(t, raw)
			if tok != "" {
				return st, tok
			}
		}
		return "", ""
	}

	inspectReused := func(t *testing.T, dir, recordedID string) bool {
		t.Helper()
		e, err := toolEngine(map[string]any{})
		if err != nil {
			t.Fatal(err)
		}
		sf, err := state.Read(state.DefaultPath(dir))
		if err != nil {
			t.Fatal(err)
		}
		prev := e.InspectVMFloatingIP(context.Background(), e.Config.ProjectID, e.Config.ProjectID, vmID, e.DeployVMName(), recordedID, sf)
		return prev.Reused
	}

	for _, surface := range []string{"evo_deploy", "tools_call"} {
		previewCLI := func(t *testing.T) string {
			t.Helper()
			var args []string
			if surface == "evo_deploy" {
				args = []string{"deploy", "--json"}
			} else {
				args = []string{"tools", "call", "deploy", "--json"}
			}
			code, stdout, stderr := runCLI(t, "", args...)
			if code != clerrors.ExitConfirmationRequired {
				t.Fatalf("%s preview exit = %d, want %d\nstdout=%s\nstderr=%s", surface, code, clerrors.ExitConfirmationRequired, stdout, stderr)
			}
			st, tok := extractToken(t, stdout)
			if st != "confirmation_required" || len(tok) != 32 {
				t.Fatalf("%s preview missing confirmation_required/token: %s", surface, stdout)
			}
			return tok
		}

		confirmCLI := func(tok string) (int, string, string) {
			if surface == "evo_deploy" {
				return runCLI(t, "", "deploy", "--yes", "--confirm-preview", tok, "--json")
			}
			return runCLI(t, "", "tools", "call", "deploy", "--arg", "preview_token="+tok, "--yes", "--json")
		}

		for _, tc := range []struct {
			name           string
			initHeldID     string
			initHeldIP     string
			initReusable   bool
			nextHeldID     string
			nextHeldIP     string
			nextReusable   bool
			checkInitReuse bool
			wantInitReused bool
			checkNextReuse bool
			wantNextReused bool
		}{
			{
				name:       "held_fip_id_and_ip_changed",
				initHeldID: fip009,
				initHeldIP: "203.0.113.9",
				nextHeldID: fip010,
				nextHeldIP: "203.0.113.10",
			},
			{
				name:       "only_held_fip_id_changed",
				initHeldID: fip009,
				initHeldIP: "203.0.113.9",
				nextHeldID: fip010,
				nextHeldIP: "203.0.113.9",
			},
			{
				name:       "only_held_fip_ip_changed",
				initHeldID: fip009,
				initHeldIP: "203.0.113.9",
				nextHeldID: fip009,
				nextHeldIP: "203.0.113.10",
			},
			{
				name:           "transition_none_to_auto",
				initHeldID:     fip009,
				initHeldIP:     "203.0.113.9",
				initReusable:   false,
				nextHeldID:     "",
				nextHeldIP:     "",
				nextReusable:   false,
				checkNextReuse: true,
				wantNextReused: false,
			},
			{
				name:           "transition_none_to_existing",
				initHeldID:     fip009,
				initHeldIP:     "203.0.113.9",
				initReusable:   false,
				nextHeldID:     "",
				nextHeldIP:     "",
				nextReusable:   true,
				checkNextReuse: true,
				wantNextReused: true,
			},
			{
				name:           "transition_auto_to_none",
				initHeldID:     "",
				initHeldIP:     "",
				initReusable:   false,
				nextHeldID:     fip009,
				nextHeldIP:     "203.0.113.9",
				nextReusable:   false,
				checkInitReuse: true,
				wantInitReused: false,
			},
			{
				name:           "transition_existing_to_none",
				initHeldID:     "",
				initHeldIP:     "",
				initReusable:   true,
				nextHeldID:     fip009,
				nextHeldIP:     "203.0.113.9",
				nextReusable:   false,
				checkInitReuse: true,
				wantInitReused: true,
			},
		} {
			t.Run(surface+"/"+tc.name, func(t *testing.T) {
				dir, cloud, dep := setupPending(t, tc.initHeldID, tc.initHeldIP, tc.initReusable)
				if tc.checkInitReuse {
					if got := inspectReused(t, dir, tc.initHeldID); got != tc.wantInitReused {
						t.Fatalf("%s/%s initial InspectVMFloatingIP.Reused = %t, want %t", surface, tc.name, got, tc.wantInitReused)
					}
				}
				tok1 := previewCLI(t)
				cloud.setFIPs(makeCloudFIPs(tc.nextHeldID, tc.nextHeldIP, tc.nextReusable))
				writeAttemptFIP(t, dir, tc.nextHeldID, tc.nextHeldIP)
				if tc.checkNextReuse {
					if got := inspectReused(t, dir, tc.nextHeldID); got != tc.wantNextReused {
						t.Fatalf("%s/%s next InspectVMFloatingIP.Reused = %t, want %t", surface, tc.name, got, tc.wantNextReused)
					}
				}

				code, stdout, stderr := confirmCLI(tok1)
				if code != clerrors.ExitConfirmationRequired {
					t.Fatalf("%s/%s confirm exit = %d, want %d\nstdout=%s\nstderr=%s", surface, tc.name, code, clerrors.ExitConfirmationRequired, stdout, stderr)
				}
				_, tok2 := extractRefusalToken(t, stdout, stderr)
				if len(tok2) != 32 || tok2 == tok1 {
					t.Fatalf("%s/%s refusal missing fresh 32-hex preview_token (prev=%q, got=%q)\nstdout=%s\nstderr=%s", surface, tc.name, tok1, tok2, stdout, stderr)
				}
				if cloud.totalMutations() != 0 || dep.connects.Load() != 0 || dep.uploads.Load() != 0 {
					t.Fatalf("%s/%s mutated on refusal: mutations=%d connects=%d uploads=%d", surface, tc.name, cloud.totalMutations(), dep.connects.Load(), dep.uploads.Load())
				}
				sf, err := state.Read(state.DefaultPath(dir))
				if err != nil {
					t.Fatal(err)
				}
				if len(sf.AllPendingEngineDeployAttempts()) != 1 || len(sf.Deployments) != 0 {
					t.Fatalf("%s/%s state mutated on refusal: attempts=%d deployments=%d", surface, tc.name, len(sf.AllPendingEngineDeployAttempts()), len(sf.Deployments))
				}
			})
		}

		t.Run(surface+"/unchanged_held_fip_recovers_without_duplication", func(t *testing.T) {
			dir, cloud, dep := setupPending(t, fip009, "203.0.113.9", false)
			tok1 := previewCLI(t)

			code, stdout, stderr := confirmCLI(tok1)
			if code != 0 {
				t.Fatalf("%s unchanged held FIP confirm exit = %d, want 0\nstdout=%s\nstderr=%s", surface, code, stdout, stderr)
			}
			if vms, fips := cloud.counts(); vms != 0 || fips != 0 || cloud.fipAttaches != 0 || dep.uploads.Load() != 1 {
				t.Fatalf("%s unchanged held FIP counts = (vms=%d, fips=%d, attaches=%d, uploads=%d), want (0, 0, 0, 1)", surface, vms, fips, cloud.fipAttaches, dep.uploads.Load())
			}
			sf, err := state.Read(state.DefaultPath(dir))
			if err != nil {
				t.Fatal(err)
			}
			if len(sf.AllPendingEngineDeployAttempts()) != 0 {
				t.Fatalf("%s pending receipt remained open", surface)
			}
			rec := sf.ActiveComposeDeployment()
			if rec == nil || rec.VMID != vmID || rec.FloatingIPID != fip009 {
				t.Fatalf("%s recovered deployment = %+v, want vm=%s fip=%s", surface, rec, vmID, fip009)
			}
		})
	}
}

type promptHookReader struct {
	once   sync.Once
	onRead func()
	reader *strings.Reader
}

func (r *promptHookReader) Read(p []byte) (int, error) {
	r.once.Do(func() {
		if r.onRead != nil {
			r.onRead()
		}
	})
	return r.reader.Read(p)
}

// Interactive CLI 'evo deploy' (waiting at the PTY "Proceed?" prompt) must
// re-read the local pending receipt and re-verify floating IP freshness under
// state.Lock AFTER receiving "y" and BEFORE moving deploy_attempts into
// deployments or performing any cloud write.
func TestCLIDeploy_InteractivePromptReReadsPendingAndChecksFIPBeforeCommit(t *testing.T) {
	const (
		vmID   = "00000000-0000-4000-8000-00000000c301"
		fip009 = "00000000-0000-4000-8000-00000000c309"
		fip010 = "00000000-0000-4000-8000-00000000c310"
		fipExA = "00000000-0000-4000-8000-00000000c311"
		fipExB = "00000000-0000-4000-8000-00000000c312"
		marker = "evo-vm-cli-pty-pending-check"
	)

	setupInteractive := func(t *testing.T, initHeldID, initHeldIP string, initFIPs []*provision.FloatingIP) (string, *cliPendingRecoveryCloud, *cliDeployConsentDeployer) {
		t.Helper()
		w, _ := withJSONWorld(t)
		composeFile := filepath.Join(w.dir, "docker-compose.yml")
		if err := os.WriteFile(composeFile, []byte("services:\n  web:\n    image: nginx:alpine\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		absCompose, err := filepath.Abs(composeFile)
		if err != nil {
			t.Fatal(err)
		}
		cloud := &cliPendingRecoveryCloud{
			vm: &provision.VM{
				ID:                  vmID,
				Name:                "evo-app",
				Status:              "active",
				CreatedAt:           time.Now().Add(-time.Minute),
				CreationDescription: marker,
			},
			fips: initFIPs,
		}
		dep := &cliDeployConsentDeployer{}
		prev := toolEngine
		toolEngine = func(o map[string]any) (*engine.Engine, error) {
			e, err := prev(o)
			if err != nil {
				return nil, err
			}
			cloud.CloudAPI = e.Cloud
			e.Cloud = cloud
			e.Deployer = dep
			e.Stages = dep
			e.SSHKeyLoader = func() ([]byte, string, error) { return []byte("k"), "ssh-ed25519 AAAA", nil }
			e.SSHDial = func(context.Context, string) error { return nil }
			e.Config.ComposeFile = composeFile
			return e, nil
		}
		t.Cleanup(func() { toolEngine = prev })

		e0, err := toolEngine(map[string]any{})
		if err != nil {
			t.Fatal(err)
		}
		vmName := e0.DeployVMName()
		cloud.vm.Name = vmName

		sf := &state.File{Version: state.CurrentVersion}
		sf.NoteEngineDeployAttempt(state.EngineDeployAttempt{
			ProjectID:         e0.Config.ProjectID,
			VMName:            vmName,
			Description:       marker,
			FloatingIPID:      initHeldID,
			FloatingIP:        initHeldIP,
			SSHUser:           "ubuntu",
			Region:            e0.Config.Region,
			VMFlavor:          "lowcost10-1-1",
			SecurityGroupID:   "sg-1",
			SecurityGroupName: "default",
			ComposePath:       absCompose,
			ComposeHash:       "previous-hash",
			StartedAt:         time.Now().Add(-2 * time.Minute),
		}, e0.Maker())
		if err := state.Write(state.DefaultPath(w.dir), sf); err != nil {
			t.Fatal(err)
		}
		return w.dir, cloud, dep
	}

	writeAttemptFIP := func(t *testing.T, dir, heldID, heldIP string) {
		t.Helper()
		sf, err := state.Read(state.DefaultPath(dir))
		if err != nil {
			t.Fatal(err)
		}
		attempts := sf.AllPendingEngineDeployAttempts()
		if len(attempts) != 1 {
			t.Fatalf("pending attempts = %d, want 1", len(attempts))
		}
		a := attempts[0]
		a.FloatingIPID = heldID
		a.FloatingIP = heldIP
		sf.NoteEngineDeployAttempt(a, a.CreatedBy)
		if err := state.Write(state.DefaultPath(dir), sf); err != nil {
			t.Fatal(err)
		}
	}

	runInteractiveYes := func(t *testing.T, onPrompt func()) (int, string, string) {
		t.Helper()
		prevTTY := confirm.StdinIsTTY
		prevIn := confirm.Stdin
		confirm.StdinIsTTY = func() bool { return true }
		confirm.Stdin = &promptHookReader{onRead: onPrompt, reader: strings.NewReader("y\n")}
		t.Cleanup(func() {
			confirm.StdinIsTTY = prevTTY
			confirm.Stdin = prevIn
		})
		return runCLI(t, "", "deploy")
	}

	for _, tc := range []struct {
		name       string
		initHeldID string
		initHeldIP string
		initFIPs   []*provision.FloatingIP
		mutate     func(t *testing.T, dir string, cloud *cliPendingRecoveryCloud)
	}{
		{
			name:       "held_fip_id_changes_during_prompt",
			initHeldID: fip009,
			initHeldIP: "203.0.113.9",
			initFIPs: []*provision.FloatingIP{
				{ID: fip009, Name: "fip-" + vmID, IPAddress: "203.0.113.9", State: "available"},
				{ID: fip010, Name: "fip-" + vmID, IPAddress: "203.0.113.10", State: "available"},
			},
			mutate: func(t *testing.T, dir string, _ *cliPendingRecoveryCloud) {
				writeAttemptFIP(t, dir, fip010, "203.0.113.10")
			},
		},
		{
			name:       "receipt_none_to_auto_during_prompt",
			initHeldID: fip009,
			initHeldIP: "203.0.113.9",
			initFIPs: []*provision.FloatingIP{
				{ID: fip009, Name: "fip-" + vmID, IPAddress: "203.0.113.9", State: "in_use", VM: json.RawMessage(`{"id":"` + vmID + `"}`)},
			},
			mutate: func(t *testing.T, dir string, cloud *cliPendingRecoveryCloud) {
				cloud.setFIPs(nil)
				writeAttemptFIP(t, dir, "", "")
			},
		},
		{
			name:       "receipt_none_to_existing_during_prompt",
			initHeldID: fip009,
			initHeldIP: "203.0.113.9",
			initFIPs: []*provision.FloatingIP{
				{ID: fip009, Name: "fip-" + vmID, IPAddress: "203.0.113.9", State: "in_use", VM: json.RawMessage(`{"id":"` + vmID + `"}`)},
			},
			mutate: func(t *testing.T, dir string, cloud *cliPendingRecoveryCloud) {
				cloud.setFIPs([]*provision.FloatingIP{
					{ID: fipExA, Name: "fip-" + vmID, IPAddress: "203.0.113.111", State: "in_use", VM: json.RawMessage(`{"id":"` + vmID + `"}`)},
				})
				writeAttemptFIP(t, dir, "", "")
			},
		},
		{
			name:       "receipt_auto_to_none_during_prompt",
			initHeldID: "",
			initHeldIP: "",
			initFIPs:   nil,
			mutate: func(t *testing.T, dir string, cloud *cliPendingRecoveryCloud) {
				cloud.setFIPs([]*provision.FloatingIP{
					{ID: fip009, Name: "fip-" + vmID, IPAddress: "203.0.113.9", State: "in_use", VM: json.RawMessage(`{"id":"` + vmID + `"}`)},
				})
				writeAttemptFIP(t, dir, fip009, "203.0.113.9")
			},
		},
		{
			name:       "receipt_existing_to_none_during_prompt",
			initHeldID: "",
			initHeldIP: "",
			initFIPs: []*provision.FloatingIP{
				{ID: fipExA, Name: "fip-" + vmID, IPAddress: "203.0.113.111", State: "in_use", VM: json.RawMessage(`{"id":"` + vmID + `"}`)},
			},
			mutate: func(t *testing.T, dir string, cloud *cliPendingRecoveryCloud) {
				cloud.setFIPs([]*provision.FloatingIP{
					{ID: fip009, Name: "fip-" + vmID, IPAddress: "203.0.113.9", State: "in_use", VM: json.RawMessage(`{"id":"` + vmID + `"}`)},
				})
				writeAttemptFIP(t, dir, fip009, "203.0.113.9")
			},
		},
		{
			name:       "api_auto_to_existing_during_prompt",
			initHeldID: "",
			initHeldIP: "",
			initFIPs:   nil,
			mutate: func(_ *testing.T, _ string, cloud *cliPendingRecoveryCloud) {
				cloud.setFIPs([]*provision.FloatingIP{
					{ID: fipExA, Name: "fip-" + vmID, IPAddress: "203.0.113.111", State: "in_use", VM: json.RawMessage(`{"id":"` + vmID + `"}`)},
				})
			},
		},
		{
			name:       "api_auto_to_auto_r1_during_prompt",
			initHeldID: "",
			initHeldIP: "",
			initFIPs:   nil,
			mutate: func(_ *testing.T, _ string, cloud *cliPendingRecoveryCloud) {
				cloud.setFIPs([]*provision.FloatingIP{
					{ID: "fip-other-occupied", Name: "fip-" + vmID, IPAddress: "203.0.113.220", State: "in_use", VM: json.RawMessage(`{"id":"vm-unrelated"}`)},
				})
			},
		},
		{
			name:       "api_existing_to_auto_during_prompt",
			initHeldID: "",
			initHeldIP: "",
			initFIPs: []*provision.FloatingIP{
				{ID: fipExA, Name: "fip-" + vmID, IPAddress: "203.0.113.111", State: "in_use", VM: json.RawMessage(`{"id":"` + vmID + `"}`)},
			},
			mutate: func(_ *testing.T, _ string, cloud *cliPendingRecoveryCloud) {
				cloud.setFIPs(nil)
			},
		},
		{
			name:       "api_existing_a_to_existing_b_during_prompt",
			initHeldID: "",
			initHeldIP: "",
			initFIPs: []*provision.FloatingIP{
				{ID: fipExA, Name: "fip-" + vmID, IPAddress: "203.0.113.111", State: "in_use", VM: json.RawMessage(`{"id":"` + vmID + `"}`)},
			},
			mutate: func(_ *testing.T, _ string, cloud *cliPendingRecoveryCloud) {
				cloud.setFIPs([]*provision.FloatingIP{
					{ID: fipExB, Name: "fip-" + vmID + "-b", IPAddress: "203.0.113.112", State: "in_use", VM: json.RawMessage(`{"id":"` + vmID + `"}`)},
				})
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, cloud, dep := setupInteractive(t, tc.initHeldID, tc.initHeldIP, tc.initFIPs)
			code, stdout, stderr := runInteractiveYes(t, func() {
				tc.mutate(t, dir, cloud)
			})
			if code != clerrors.ExitConfirmationRequired {
				t.Fatalf("%s exit = %d, want %d\nstdout=%s\nstderr=%s", tc.name, code, clerrors.ExitConfirmationRequired, stdout, stderr)
			}
			if cloud.totalMutations() != 0 || dep.connects.Load() != 0 || dep.uploads.Load() != 0 {
				t.Fatalf("%s performed writes/SSH after prompt drift: mutations=%d connects=%d uploads=%d", tc.name, cloud.totalMutations(), dep.connects.Load(), dep.uploads.Load())
			}
			sf, err := state.Read(state.DefaultPath(dir))
			if err != nil {
				t.Fatal(err)
			}
			if len(sf.AllPendingEngineDeployAttempts()) != 1 || len(sf.Deployments) != 0 {
				t.Fatalf("%s prematurely committed pending attempt: attempts=%d deployments=%d", tc.name, len(sf.AllPendingEngineDeployAttempts()), len(sf.Deployments))
			}
		})
	}
}

// CLI token flow with an unhandled lost_floating_ips receipt (answered=true,
// answered=false, and omitted answered field):
//   - preview must be strictly read-only on state.json (byte-for-byte equal);
//   - switching between creation and reuse or changing the generated name
//     must invalidate the token and return exit 3 with a fresh preview_token,
//     0 cloud writes (0 AttachFloatingIP/CreateFloatingIP/CreateVM), 0 local
//     recovery, and byte-for-byte unchanged state.json.
func TestCLIDeploy_UnhandledLostFloatingIPPreviewReadOnlyAndConsent(t *testing.T) {
	const (
		vmID        = "00000000-0000-4000-8000-00000000c401"
		fipLostID   = "00000000-0000-4000-8000-00000000c409"
		marker      = "evo-vm-cli-lost-fip-consent"
		lostAttempt = "evo-fip-cli-lost-attempt"
	)

	baseFIP := "fip-" + vmID

	writeRawStateWithLostFIP := func(t *testing.T, dir, projectID, vmName, absCompose, answeredMode string) []byte {
		t.Helper()
		sf := &state.File{Version: state.CurrentVersion}
		sf.NoteEngineDeployAttempt(state.EngineDeployAttempt{
			ProjectID:         projectID,
			VMName:            vmName,
			Description:       marker,
			SSHUser:           "ubuntu",
			Region:            "az-1",
			VMFlavor:          "lowcost10-1-1",
			SecurityGroupID:   "sg-1",
			SecurityGroupName: "default",
			ComposePath:       absCompose,
			ComposeHash:       "previous-hash",
			StartedAt:         time.Now().Add(-2 * time.Minute),
		}, state.NewMaker("", "key-1"))
		if err := state.Write(state.DefaultPath(dir), sf); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(state.DefaultPath(dir))
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		mark := map[string]any{
			"name":         baseFIP,
			"attempt":      lostAttempt,
			"project_id":   projectID,
			"vm_name":      vmName,
			"vm_id":        vmID,
			"requested_at": time.Now().Add(-time.Minute).UTC().Format(time.RFC3339),
		}
		switch answeredMode {
		case "true":
			mark["answered"] = true
		case "false":
			mark["answered"] = false
		case "omitted":
			// leave "answered" absent
		}
		doc["lost_floating_ips"] = []any{mark}
		encoded, err := json.MarshalIndent(doc, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(state.DefaultPath(dir), encoded, 0o600); err != nil {
			t.Fatal(err)
		}
		return encoded
	}

	extractTok := func(t *testing.T, raw string) (string, string) {
		t.Helper()
		var env map[string]any
		if err := json.Unmarshal([]byte(raw), &env); err != nil {
			t.Fatalf("invalid JSON %q: %v", raw, err)
		}
		st, _ := env["status"].(string)
		if tok, _ := env["preview_token"].(string); tok != "" {
			return st, tok
		}
		if prev, ok := env["preview"].(map[string]any); ok {
			if details, ok := prev["details"].(map[string]any); ok {
				if tok, _ := details["preview_token"].(string); tok != "" {
					return st, tok
				}
			}
		}
		return st, ""
	}

	for _, answeredMode := range []string{"true", "false", "omitted"} {
		for _, scenario := range []string{"auto_to_existing", "auto_to_next_free_name", "existing_to_auto"} {
			t.Run(answeredMode+"/"+scenario, func(t *testing.T) {
				w, _ := withJSONWorld(t)
				composeFile := filepath.Join(w.dir, "docker-compose.yml")
				if err := os.WriteFile(composeFile, []byte("services:\n  web:\n    image: nginx:alpine\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				absCompose, _ := filepath.Abs(composeFile)
				cloud := &cliPendingRecoveryCloud{
					vm: &provision.VM{
						ID:                  vmID,
						Name:                "evo-app",
						Status:              "active",
						CreatedAt:           time.Now().Add(-time.Minute),
						CreationDescription: marker,
					},
				}
				dep := &cliDeployConsentDeployer{}
				prev := toolEngine
				toolEngine = func(o map[string]any) (*engine.Engine, error) {
					e, err := prev(o)
					if err != nil {
						return nil, err
					}
					cloud.CloudAPI = e.Cloud
					e.Cloud = cloud
					e.Deployer = dep
					e.Stages = dep
					e.SSHKeyLoader = func() ([]byte, string, error) { return []byte("k"), "ssh-ed25519 AAAA", nil }
					e.SSHDial = func(context.Context, string) error { return nil }
					e.Config.ComposeFile = composeFile
					return e, nil
				}
				t.Cleanup(func() { toolEngine = prev })

				e0, err := toolEngine(map[string]any{})
				if err != nil {
					t.Fatal(err)
				}
				cloud.vm.Name = e0.DeployVMName()

				if scenario == "existing_to_auto" {
					cloud.setFIPs([]*provision.FloatingIP{{
						ID:          fipLostID,
						Name:        baseFIP,
						Description: lostAttempt,
						IPAddress:   "203.0.113.144",
						State:       "available",
					}})
				}

				beforeBytes := writeRawStateWithLostFIP(t, w.dir, e0.Config.ProjectID, cloud.vm.Name, absCompose, answeredMode)

				// 1. Preview via CLI tools call deploy --json must not mutate state.json.
				code, stdout, stderr := runCLI(t, "", "tools", "call", "deploy", "--json")
				if code != clerrors.ExitConfirmationRequired {
					t.Fatalf("preview exit = %d, want %d\nstdout=%s\nstderr=%s", code, clerrors.ExitConfirmationRequired, stdout, stderr)
				}
				st, tok1 := extractTok(t, stdout)
				if st != "confirmation_required" || len(tok1) != 32 {
					t.Fatalf("preview missing confirmation_required/token: %s", stdout)
				}
				afterPreviewBytes, err := os.ReadFile(state.DefaultPath(w.dir))
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(beforeBytes, afterPreviewBytes) {
					t.Fatalf("preview mutated state.json (%s/%s):\nbefore: %s\nafter:  %s", answeredMode, scenario, beforeBytes, afterPreviewBytes)
				}

				// 2. Apply scenario drift between preview and confirm.
				switch scenario {
				case "auto_to_existing":
					cloud.setFIPs([]*provision.FloatingIP{{
						ID:          fipLostID,
						Name:        baseFIP,
						Description: lostAttempt,
						IPAddress:   "203.0.113.144",
						State:       "available",
					}})
				case "auto_to_next_free_name":
					nextName := provision.NextFIPName(baseFIP, 1)
					cloud.setFIPs([]*provision.FloatingIP{{
						ID:        "fip-occupied-r1",
						Name:      nextName,
						IPAddress: "203.0.113.145",
						State:     "in_use",
						VM:        json.RawMessage(`{"id":"vm-unrelated"}`),
					}})
				case "existing_to_auto":
					cloud.setFIPs(nil)
				}

				// 3. Confirmed call with old preview_token must fail closed with exit 3,
				// 0 cloud mutations (0 PUT/Attach, 0 POST), 0 local recovery, and fresh token.
				code, stdout, stderr = runCLI(t, "", "tools", "call", "deploy", "--arg", "preview_token="+tok1, "--yes", "--json")
				if code != clerrors.ExitConfirmationRequired {
					t.Fatalf("confirm exit = %d, want %d\nstdout=%s\nstderr=%s", code, clerrors.ExitConfirmationRequired, stdout, stderr)
				}
				st2, tok2 := extractTok(t, stdout)
				if st2 != "confirmation_required" || len(tok2) != 32 || tok2 == tok1 {
					t.Fatalf("refusal missing fresh 32-hex token (prev=%q, got=%q): %s", tok1, tok2, stdout)
				}
				if cloud.totalMutations() != 0 || dep.connects.Load() != 0 || dep.uploads.Load() != 0 {
					t.Fatalf("refusal performed writes/SSH: mutations=%d attaches=%d creates=%d connects=%d uploads=%d",
						cloud.totalMutations(), cloud.fipAttaches, cloud.fipCreates, dep.connects.Load(), dep.uploads.Load())
				}
				afterConfirmBytes, err := os.ReadFile(state.DefaultPath(w.dir))
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(beforeBytes, afterConfirmBytes) {
					t.Fatalf("refusal mutated state.json (%s/%s):\nbefore: %s\nafter:  %s", answeredMode, scenario, beforeBytes, afterConfirmBytes)
				}
				sf, err := state.Read(state.DefaultPath(w.dir))
				if err != nil {
					t.Fatal(err)
				}
				if len(sf.AllPendingEngineDeployAttempts()) != 1 || len(sf.Deployments) != 0 {
					t.Fatalf("state prematurely recovered: attempts=%d deployments=%d", len(sf.AllPendingEngineDeployAttempts()), len(sf.Deployments))
				}
			})
		}
	}
}

// Interactive PTY deploy: if the actual IP in the held floating IP's cloud card
// changes (203.0.113.9 -> 203.0.113.10) between the interactive preview prompt and
// the user's "y" confirmation while UUID and local state.json receipt stay identical,
// interactive 'evo deploy' must refuse BEFORE commitReconciledDeploy with exit 3,
// show an updated preview with 203.0.113.10 and a fresh preview_token, keep
// deploy_attempts open (deployments=0), perform 0 cloud writes/SSH/uploads, and
// leave state.json byte-for-byte unchanged. Confirming the refreshed IP succeeds.
func TestCLIDeployInteractive_HeldFIPCardIPChanged_RefusesBeforeCommit(t *testing.T) {
	const (
		vmID   = "00000000-0000-4000-8000-00000000c601"
		fip009 = "00000000-0000-4000-8000-00000000c609"
		marker = "evo-vm-cli-pty-held-ip-drift"
	)

	w := withParityWorld(t)
	composeFile := filepath.Join(w.dir, "docker-compose.yml")
	writeFile(t, composeFile, "services:\n  web:\n    image: nginx:1.25\n    ports:\n      - \"8080:80\"\n")
	absCompose, err := filepath.Abs(composeFile)
	if err != nil {
		t.Fatal(err)
	}

	cloud := &cliPendingRecoveryCloud{
		vm: &provision.VM{
			ID:                  vmID,
			CreationDescription: marker,
			Status:              "active",
			CreatedAt:           time.Now().Add(-time.Minute),
		},
		fips: []*provision.FloatingIP{{
			ID:        fip009,
			Name:      "fip-" + vmID,
			IPAddress: "203.0.113.9",
			State:     "in_use",
			VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
		}},
	}
	dep := &cliDeployConsentDeployer{}
	prev := toolEngine
	toolEngine = func(o map[string]any) (*engine.Engine, error) {
		e, err := prev(o)
		if err != nil {
			return nil, err
		}
		cloud.CloudAPI = e.Cloud
		e.Cloud = cloud
		e.Deployer = dep
		e.Stages = dep
		e.SSHKeyLoader = func() ([]byte, string, error) { return []byte("k"), "ssh-ed25519 AAAA", nil }
		e.SSHDial = func(context.Context, string) error { return nil }
		e.Config.ComposeFile = composeFile
		return e, nil
	}
	t.Cleanup(func() { toolEngine = prev })

	e0, err := toolEngine(map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	cloud.vm.Name = e0.DeployVMName()

	sf := &state.File{Version: state.CurrentVersion}
	sf.NoteEngineDeployAttempt(state.EngineDeployAttempt{
		ProjectID:         e0.Config.ProjectID,
		VMName:            cloud.vm.Name,
		Description:       marker,
		FloatingIPID:      fip009,
		FloatingIP:        "203.0.113.9",
		SSHUser:           "ubuntu",
		Region:            e0.Config.Region,
		VMFlavor:          "lowcost10-1-1",
		SecurityGroupID:   "sg-rec-1",
		SecurityGroupName: "default",
		ComposePath:       absCompose,
		ComposeHash:       "previous-hash",
		StartedAt:         time.Now().Add(-2 * time.Minute),
	}, e0.Maker())
	statePath := state.DefaultPath(w.dir)
	if err := state.Write(statePath, sf); err != nil {
		t.Fatal(err)
	}
	beforeBytes, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}

	// Mutate ONLY the cloud FIP card IP while the user is answering "y\n" at the
	// PTY prompt; keep fip009 UUID and local state.json receipt completely intact.
	var drifted atomic.Bool
	oldTTY, oldIn := confirm.StdinIsTTY, confirm.Stdin
	confirm.StdinIsTTY = func() bool { return true }
	confirm.Stdin = &mutateOnReadReader{
		onRead: func() {
			if drifted.CompareAndSwap(false, true) {
				cloud.setFIPs([]*provision.FloatingIP{{
					ID:        fip009,
					Name:      "fip-" + vmID,
					IPAddress: "203.0.113.10",
					State:     "in_use",
					VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
				}})
			}
		},
		r: strings.NewReader("y\n"),
	}
	t.Cleanup(func() { confirm.StdinIsTTY, confirm.Stdin = oldTTY, oldIn })

	newProcess()
	code, stdout, stderr := runCLI(t, "", "deploy")
	if !drifted.Load() {
		t.Fatal("expected PTY confirm reader to trigger cloud FIP IP drift")
	}
	if code != clerrors.ExitConfirmationRequired {
		t.Fatalf("interactive deploy after held FIP IP drift exit = %d, want %d\nstdout=%s\nstderr=%s",
			code, clerrors.ExitConfirmationRequired, stdout, stderr)
	}
	combined := stdout + "\n" + stderr
	if !strings.Contains(combined, "203.0.113.9") || !strings.Contains(combined, "203.0.113.10") {
		t.Fatalf("interactive output must show old 203.0.113.9 prompt and refreshed 203.0.113.10 preview:\n%s", combined)
	}
	if !strings.Contains(combined, "preview_token:") && !strings.Contains(combined, "preview token:") && !strings.Contains(combined, "токен превью:") {
		t.Fatalf("interactive refusal missing fresh preview token:\n%s", combined)
	}
	if cloud.totalMutations() != 0 || dep.connects.Load() != 0 || dep.uploads.Load() != 0 {
		t.Fatalf("interactive refusal performed writes/SSH: mutations=%d connects=%d uploads=%d",
			cloud.totalMutations(), dep.connects.Load(), dep.uploads.Load())
	}
	afterBytes, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(beforeBytes, afterBytes) {
		t.Fatalf("interactive refusal mutated state.json:\nbefore: %s\nafter:  %s", beforeBytes, afterBytes)
	}
	sfAfter, err := state.Read(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if len(sfAfter.AllPendingEngineDeployAttempts()) != 1 || len(sfAfter.Deployments) != 0 {
		t.Fatalf("interactive refusal committed state prematurely: attempts=%d deployments=%d",
			len(sfAfter.AllPendingEngineDeployAttempts()), len(sfAfter.Deployments))
	}

	// Re-running interactive 'evo deploy' with stable 203.0.113.10 succeeds and
	// records the confirmed 203.0.113.10 with 0 extra VMs or FIPs.
	confirm.Stdin = strings.NewReader("y\n")
	newProcess()
	code, stdout, stderr = runCLI(t, "", "deploy")
	if code != 0 {
		t.Fatalf("re-confirm interactive deploy exit = %d, want 0\nstdout=%s\nstderr=%s", code, stdout, stderr)
	}
	if cloud.vmCreates != 0 || cloud.fipCreates != 0 || dep.uploads.Load() != 1 {
		t.Fatalf("re-confirm counts = (vmCreates=%d fipCreates=%d uploads=%d), want (0, 0, 1)",
			cloud.vmCreates, cloud.fipCreates, dep.uploads.Load())
	}
	sfFinal, err := state.Read(statePath)
	if err != nil {
		t.Fatal(err)
	}
	rec := sfFinal.ActiveComposeDeployment()
	if len(sfFinal.AllPendingEngineDeployAttempts()) != 0 || rec == nil || rec.FloatingIPID != fip009 || rec.VMIP != "203.0.113.10" {
		t.Fatalf("final state = (attempts=%d rec=%+v), want 0 attempts and fip=%s ip=203.0.113.10",
			len(sfFinal.AllPendingEngineDeployAttempts()), rec, fip009)
	}
}

// Concurrent atomic removal of lost_floating_ips from state.json during the
// repeated ListFloatingIPs GET inside a confirmed deploy (while the cloud FIP
// list stays unchanged) must reload state.json under state.Lock, refuse with
// exit 3 (re-confirmation), perform 0 POST FIP / 0 SSH, keep deploy_attempts=1
// and deployments=0, and preserve the fresher state.json (keeping the deleted
// lost_floating_ips absent) on both CLI --json and interactive PTY.
func TestCLIDeploy_ConcurrentLostFIPRemovedDuringList_RefusesAndPreservesDiskState(t *testing.T) {
	const (
		vmID        = "00000000-0000-4000-8000-00000000c701"
		marker      = "evo-vm-cli-concurrent-lost-fip-rm"
		lostAttempt = "evo-fip-cli-concurrent-lost-attempt"
	)
	baseFIP := "fip-" + vmID

	writeInitialState := func(t *testing.T, dir, projectID, vmName, absCompose string) {
		t.Helper()
		sf := &state.File{Version: state.CurrentVersion}
		sf.NoteEngineDeployAttempt(state.EngineDeployAttempt{
			ProjectID:         projectID,
			VMName:            vmName,
			Description:       marker,
			SSHUser:           "ubuntu",
			Region:            "ru.AZ-1",
			VMFlavor:          "lowcost10-1-1",
			SecurityGroupID:   "sg-rec-1",
			SecurityGroupName: "default",
			ComposePath:       absCompose,
			ComposeHash:       "previous-hash",
			StartedAt:         time.Now().Add(-2 * time.Minute),
		}, &state.Maker{ServiceAccountID: "sa-test", KeyID: "key-test"})
		sf.LostFloatingIPs = []state.LostFloatingIP{{
			Attempt:     lostAttempt,
			Name:        baseFIP,
			ProjectID:   projectID,
			VMName:      vmName,
			VMID:        vmID,
			RequestedAt: time.Now().Add(-time.Minute),
			Answered:    false,
		}}
		if err := state.Write(state.DefaultPath(dir), sf); err != nil {
			t.Fatal(err)
		}
	}

	removeLostFIPAtomically := func(statePath string) []byte {
		sf, err := state.Read(statePath)
		if err != nil {
			return nil
		}
		sf.LostFloatingIPs = nil
		tmpPath := statePath + ".concurrent.tmp"
		if err := state.Write(tmpPath, sf); err != nil {
			return nil
		}
		if err := os.Rename(tmpPath, statePath); err != nil {
			return nil
		}
		b, _ := os.ReadFile(statePath)
		return b
	}

	extractTok := func(t *testing.T, raw string) (string, string) {
		t.Helper()
		var env map[string]any
		if err := json.Unmarshal([]byte(raw), &env); err != nil {
			t.Fatalf("invalid JSON %q: %v", raw, err)
		}
		st, _ := env["status"].(string)
		if tok, _ := env["preview_token"].(string); tok != "" {
			return st, tok
		}
		if prev, ok := env["preview"].(map[string]any); ok {
			if details, ok := prev["details"].(map[string]any); ok {
				if tok, _ := details["preview_token"].(string); tok != "" {
					return st, tok
				}
			}
		}
		return st, ""
	}

	t.Run("cli_json", func(t *testing.T) {
		w, _ := withJSONWorld(t)
		composeFile := filepath.Join(w.dir, "docker-compose.yml")
		writeFile(t, composeFile, "services:\n  web:\n    image: nginx:alpine\n")
		absCompose, _ := filepath.Abs(composeFile)

		cloud := &cliPendingRecoveryCloud{
			vm: &provision.VM{
				ID:                  vmID,
				Status:              "active",
				CreatedAt:           time.Now().Add(-time.Minute),
				CreationDescription: marker,
			},
		}
		dep := &cliDeployConsentDeployer{}
		prev := toolEngine
		toolEngine = func(o map[string]any) (*engine.Engine, error) {
			e, err := prev(o)
			if err != nil {
				return nil, err
			}
			cloud.CloudAPI = e.Cloud
			e.Cloud = cloud
			e.Deployer = dep
			e.Stages = dep
			e.SSHKeyLoader = func() ([]byte, string, error) { return []byte("k"), "ssh-ed25519 AAAA", nil }
			e.SSHDial = func(context.Context, string) error { return nil }
			e.Config.ComposeFile = composeFile
			return e, nil
		}
		t.Cleanup(func() { toolEngine = prev })

		e0, err := toolEngine(map[string]any{})
		if err != nil {
			t.Fatal(err)
		}
		cloud.vm.Name = e0.DeployVMName()
		writeInitialState(t, w.dir, e0.Config.ProjectID, cloud.vm.Name, absCompose)
		statePath := state.DefaultPath(w.dir)

		code, stdout, stderr := runCLI(t, "", "tools", "call", "deploy", "--json")
		if code != clerrors.ExitConfirmationRequired {
			t.Fatalf("preview exit = %d, want %d\nstdout=%s\nstderr=%s", code, clerrors.ExitConfirmationRequired, stdout, stderr)
		}
		st1, tok1 := extractTok(t, stdout)
		if st1 != "confirmation_required" || len(tok1) != 32 {
			t.Fatalf("preview missing confirmation_required/token: %s", stdout)
		}

		// Call 1: preview; Call 2: gate redeem preview; Call 3: Deploy pre-check;
		// Call 4: giveFloatingIP final ListFloatingIPs right before POST FIP.
		var removed atomic.Bool
		var expectedDiskBytes []byte
		cloud.mu.Lock()
		cloud.onListFIPs = func(call int) {
			if call == 4 && removed.CompareAndSwap(false, true) {
				expectedDiskBytes = removeLostFIPAtomically(statePath)
			}
		}
		cloud.mu.Unlock()

		code, stdout, stderr = runCLI(t, "", "tools", "call", "deploy", "--arg", "preview_token="+tok1, "--yes", "--json")
		if !removed.Load() || len(expectedDiskBytes) == 0 {
			t.Fatal("expected atomic lost_floating_ips removal on ListFloatingIPs call 4")
		}
		if code != clerrors.ExitConfirmationRequired {
			t.Fatalf("confirm exit = %d, want %d\nstdout=%s\nstderr=%s", code, clerrors.ExitConfirmationRequired, stdout, stderr)
		}
		st2, tok2 := extractTok(t, stdout)
		if st2 != "confirmation_required" || len(tok2) != 32 || tok2 == tok1 {
			t.Fatalf("refusal missing fresh 32-hex token (prev=%q got=%q): %s", tok1, tok2, stdout)
		}
		if cloud.totalMutations() != 0 || dep.connects.Load() != 0 || dep.uploads.Load() != 0 {
			t.Fatalf("refusal performed writes/SSH: mutations=%d fipCreates=%d connects=%d uploads=%d",
				cloud.totalMutations(), cloud.fipCreates, dep.connects.Load(), dep.uploads.Load())
		}
		afterBytes, err := os.ReadFile(statePath)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(expectedDiskBytes, afterBytes) {
			t.Fatalf("stale state overwrote fresher state.json:\nwant: %s\ngot:  %s", expectedDiskBytes, afterBytes)
		}
		sf, err := state.Read(statePath)
		if err != nil {
			t.Fatal(err)
		}
		if len(sf.AllPendingEngineDeployAttempts()) != 1 || len(sf.Deployments) != 0 || len(sf.LostFloatingIPs) != 0 {
			t.Fatalf("state after refusal = (attempts=%d deployments=%d lost_fips=%d), want (1, 0, 0)",
				len(sf.AllPendingEngineDeployAttempts()), len(sf.Deployments), len(sf.LostFloatingIPs))
		}
	})

	t.Run("interactive_pty", func(t *testing.T) {
		w := withParityWorld(t)
		composeFile := filepath.Join(w.dir, "docker-compose.yml")
		writeFile(t, composeFile, "services:\n  web:\n    image: nginx:alpine\n")
		absCompose, _ := filepath.Abs(composeFile)

		cloud := &cliPendingRecoveryCloud{
			vm: &provision.VM{
				ID:                  vmID,
				Status:              "active",
				CreatedAt:           time.Now().Add(-time.Minute),
				CreationDescription: marker,
			},
		}
		dep := &cliDeployConsentDeployer{}
		prev := toolEngine
		toolEngine = func(o map[string]any) (*engine.Engine, error) {
			e, err := prev(o)
			if err != nil {
				return nil, err
			}
			cloud.CloudAPI = e.Cloud
			e.Cloud = cloud
			e.Deployer = dep
			e.Stages = dep
			e.SSHKeyLoader = func() ([]byte, string, error) { return []byte("k"), "ssh-ed25519 AAAA", nil }
			e.SSHDial = func(context.Context, string) error { return nil }
			e.Config.ComposeFile = composeFile
			return e, nil
		}
		t.Cleanup(func() { toolEngine = prev })

		e0, err := toolEngine(map[string]any{})
		if err != nil {
			t.Fatal(err)
		}
		cloud.vm.Name = e0.DeployVMName()
		writeInitialState(t, w.dir, e0.Config.ProjectID, cloud.vm.Name, absCompose)
		statePath := state.DefaultPath(w.dir)

		// Call 1: interactive gate preview; Call 2: Deploy pre-check InspectVMFloatingIP;
		// Call 3: giveFloatingIP final ListFloatingIPs right before POST FIP.
		var removed atomic.Bool
		var expectedDiskBytes []byte
		cloud.mu.Lock()
		cloud.onListFIPs = func(call int) {
			if call == 3 && removed.CompareAndSwap(false, true) {
				expectedDiskBytes = removeLostFIPAtomically(statePath)
			}
		}
		cloud.mu.Unlock()

		oldTTY, oldIn := confirm.StdinIsTTY, confirm.Stdin
		confirm.StdinIsTTY = func() bool { return true }
		confirm.Stdin = strings.NewReader("y\n")
		t.Cleanup(func() { confirm.StdinIsTTY, confirm.Stdin = oldTTY, oldIn })

		newProcess()
		code, stdout, stderr := runCLI(t, "", "deploy")
		if !removed.Load() || len(expectedDiskBytes) == 0 {
			t.Fatal("expected atomic lost_floating_ips removal on ListFloatingIPs call 3")
		}
		if code != clerrors.ExitConfirmationRequired {
			t.Fatalf("interactive deploy exit = %d, want %d\nstdout=%s\nstderr=%s", code, clerrors.ExitConfirmationRequired, stdout, stderr)
		}
		combined := stdout + "\n" + stderr
		if !strings.Contains(combined, "preview_token:") && !strings.Contains(combined, "preview token:") && !strings.Contains(combined, "токен превью:") {
			t.Fatalf("interactive refusal missing fresh preview token:\n%s", combined)
		}
		if cloud.totalMutations() != 0 || dep.connects.Load() != 0 || dep.uploads.Load() != 0 {
			t.Fatalf("interactive refusal performed writes/SSH: mutations=%d fipCreates=%d connects=%d uploads=%d",
				cloud.totalMutations(), cloud.fipCreates, dep.connects.Load(), dep.uploads.Load())
		}
		afterBytes, err := os.ReadFile(statePath)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(expectedDiskBytes, afterBytes) {
			t.Fatalf("stale state overwrote fresher state.json:\nwant: %s\ngot:  %s", expectedDiskBytes, afterBytes)
		}
		sf, err := state.Read(statePath)
		if err != nil {
			t.Fatal(err)
		}
		if len(sf.AllPendingEngineDeployAttempts()) != 1 || len(sf.Deployments) != 0 || len(sf.LostFloatingIPs) != 0 {
			t.Fatalf("state after interactive refusal = (attempts=%d deployments=%d lost_fips=%d), want (1, 0, 0)",
				len(sf.AllPendingEngineDeployAttempts()), len(sf.Deployments), len(sf.LostFloatingIPs))
		}
	})
}

// Persistent HTTP 401 (AUTH_EXPIRED) on ListFloatingIPs during the final FIP
// check in CLI deploy (calls 3 and 4) must preserve exit 2 / AUTH_EXPIRED
// instead of converting to exit 3 / confirmation_required, with 0 writes,
// 0 SSH/Upload, unchanged state.json, deploy_attempts=1, deployments=0, and
// lost_floating_ips[0].answered=false.
func TestCLIDeploy_ListUnavailableAuthExpired_RefusesWithoutCommit(t *testing.T) {
	const (
		vmID        = "00000000-0000-4000-8000-00000000c711"
		marker      = "evo-vm-cli-auth-expired-list"
		lostAttempt = "evo-fip-cli-auth-expired-attempt"
	)
	baseFIP := "fip-" + vmID

	extractTok := func(t *testing.T, raw string) (string, string) {
		t.Helper()
		var env map[string]any
		if err := json.Unmarshal([]byte(raw), &env); err != nil {
			t.Fatalf("invalid JSON %q: %v", raw, err)
		}
		st, _ := env["status"].(string)
		if tok, _ := env["preview_token"].(string); tok != "" {
			return st, tok
		}
		if prev, ok := env["preview"].(map[string]any); ok {
			if details, ok := prev["details"].(map[string]any); ok {
				if tok, _ := details["preview_token"].(string); tok != "" {
					return st, tok
				}
			}
		}
		return st, ""
	}

	for _, failCall := range []int{3, 4} {
		t.Run(fmt.Sprintf("list_unavailable_call_%d_AUTH_EXPIRED_refuses_without_commit", failCall), func(t *testing.T) {
			w, _ := withJSONWorld(t)
			composeFile := filepath.Join(w.dir, "docker-compose.yml")
			writeFile(t, composeFile, "services:\n  web:\n    image: nginx:alpine\n")
			absCompose, _ := filepath.Abs(composeFile)

			cloud := &cliPendingRecoveryCloud{
				vm: &provision.VM{
					ID:                  vmID,
					CreationDescription: marker,
					Status:              "active",
					CreatedAt:           time.Now().Add(-time.Minute),
				},
			}
			dep := &cliDeployConsentDeployer{}
			prev := toolEngine
			toolEngine = func(o map[string]any) (*engine.Engine, error) {
				e, err := prev(o)
				if err != nil {
					return nil, err
				}
				cloud.CloudAPI = e.Cloud
				e.Cloud = cloud
				e.Deployer = dep
				e.Stages = dep
				e.SSHKeyLoader = func() ([]byte, string, error) { return []byte("k"), "ssh-ed25519 AAAA", nil }
				e.SSHDial = func(context.Context, string) error { return nil }
				e.Config.ComposeFile = composeFile
				return e, nil
			}
			t.Cleanup(func() { toolEngine = prev })

			e0, err := toolEngine(map[string]any{})
			if err != nil {
				t.Fatal(err)
			}
			cloud.vm.Name = e0.DeployVMName()
			sfInit := &state.File{Version: state.CurrentVersion}
			sfInit.NoteEngineDeployAttempt(state.EngineDeployAttempt{
				ProjectID:         e0.Config.ProjectID,
				VMName:            cloud.vm.Name,
				Description:       marker,
				SSHUser:           "ubuntu",
				Region:            "ru.AZ-1",
				VMFlavor:          "lowcost10-1-1",
				SecurityGroupID:   "sg-rec-1",
				SecurityGroupName: "default",
				ComposePath:       absCompose,
				ComposeHash:       "previous-hash",
				StartedAt:         time.Now().Add(-2 * time.Minute),
			}, &state.Maker{ServiceAccountID: "sa-test", KeyID: "key-test"})
			sfInit.LostFloatingIPs = []state.LostFloatingIP{{
				Attempt:     lostAttempt,
				Name:        baseFIP,
				ProjectID:   e0.Config.ProjectID,
				VMName:      cloud.vm.Name,
				VMID:        vmID,
				RequestedAt: time.Now().Add(-time.Minute),
				Answered:    false,
			}}
			statePath := state.DefaultPath(w.dir)
			if err := state.Write(statePath, sfInit); err != nil {
				t.Fatal(err)
			}
			beforeBytes, err := os.ReadFile(statePath)
			if err != nil {
				t.Fatal(err)
			}

			code, stdout, stderr := runCLI(t, "", "tools", "call", "deploy", "--json")
			if code != clerrors.ExitConfirmationRequired {
				t.Fatalf("preview exit = %d, want %d\nstdout=%s\nstderr=%s", code, clerrors.ExitConfirmationRequired, stdout, stderr)
			}
			st1, tok1 := extractTok(t, stdout)
			if st1 != "confirmation_required" || len(tok1) != 32 {
				t.Fatalf("preview missing confirmation_required/token: %s", stdout)
			}

			var failedOnce atomic.Bool
			cloud.mu.Lock()
			cloud.onListFIPsErr = func(call int) error {
				if call == failCall && failedOnce.CompareAndSwap(false, true) {
					return clerrors.New(clerrors.CodeAuthExpired, "Cloud.ru API rejected the token (401)", "")
				}
				return nil
			}
			cloud.mu.Unlock()

			code, stdout, stderr = runCLI(t, "", "tools", "call", "deploy", "--arg", "preview_token="+tok1, "--yes", "--json")
			if !failedOnce.Load() {
				t.Fatalf("expected AUTH_EXPIRED injection on ListFloatingIPs call %d", failCall)
			}
			if code != clerrors.ExitAuth {
				t.Fatalf("confirm exit = %d, want %d (ExitAuth)\nstdout=%s\nstderr=%s", code, clerrors.ExitAuth, stdout, stderr)
			}
			lines := strings.Split(strings.TrimSpace(stderr), "\n")
			lastLine := strings.TrimSpace(lines[len(lines)-1])
			var env struct {
				Error struct {
					Code   int    `json:"code"`
					Reason string `json:"reason"`
				} `json:"error"`
			}
			if err := json.Unmarshal([]byte(lastLine), &env); err != nil {
				t.Fatalf("invalid error JSON %q (stdout=%q stderr=%q): %v", lastLine, stdout, stderr, err)
			}
			if env.Error.Code != clerrors.ExitAuth || env.Error.Reason != clerrors.CodeAuthExpired {
				t.Fatalf("error = %+v, want code=%d reason=%s (raw=%s)", env.Error, clerrors.ExitAuth, clerrors.CodeAuthExpired, lastLine)
			}
			if cloud.totalMutations() != 0 || dep.connects.Load() != 0 || dep.uploads.Load() != 0 {
				t.Fatalf("AUTH_EXPIRED performed writes/SSH: mutations=%d connects=%d uploads=%d",
					cloud.totalMutations(), dep.connects.Load(), dep.uploads.Load())
			}
			afterBytes, err := os.ReadFile(statePath)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(beforeBytes, afterBytes) {
				t.Fatalf("AUTH_EXPIRED mutated state.json:\nbefore: %s\nafter:  %s", beforeBytes, afterBytes)
			}
			sf, err := state.Read(statePath)
			if err != nil {
				t.Fatal(err)
			}
			if len(sf.AllPendingEngineDeployAttempts()) != 1 || len(sf.Deployments) != 0 || len(sf.LostFloatingIPs) != 1 || sf.LostFloatingIPs[0].Answered {
				t.Fatalf("state after AUTH_EXPIRED = (attempts=%d deployments=%d lost=%+v), want (1, 0, answered=false)",
					len(sf.AllPendingEngineDeployAttempts()), len(sf.Deployments), sf.LostFloatingIPs)
			}
		})
	}
}
