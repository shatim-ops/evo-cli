// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/compose"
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
	onGetVM func(id string)
}

func (c *cliDeployConsentCloud) GetVM(_ context.Context, id string) (*provision.VM, error) {
	if c.vm != nil && c.vm.ID == id {
		cp := *c.vm
		if c.onGetVM != nil {
			c.onGetVM(id)
		}
		return &cp, nil
	}
	return nil, clerrors.New(clerrors.CodeVMNotFound, "not found", "")
}

func (c *cliDeployConsentCloud) GetFloatingIP(_ context.Context, id string) (*provision.FloatingIP, error) {
	if c.fip != nil && c.fip.ID == id {
		cp := *c.fip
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
	connects atomic.Int32
	uploads  atomic.Int32
	stages   map[string]string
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
	return nil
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
	return &provision.FloatingIP{ID: "00000000-0000-4000-8000-0000000000d1", IPAddress: "203.0.113.21", State: "in_use"}, nil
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
	mu         sync.Mutex
	vm         *provision.VM
	fips       []*provision.FloatingIP
	vmCreates  int
	fipCreates int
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
func (c *cliPendingRecoveryCloud) ListFloatingIPs(context.Context, string) ([]*provision.FloatingIP, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]*provision.FloatingIP(nil), c.fips...), nil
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
func (c *cliPendingRecoveryCloud) CreateVM(_ context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
	c.mu.Lock()
	c.vmCreates++
	c.mu.Unlock()
	return &provision.VM{ID: "00000000-0000-4000-8000-00000000c998", Name: req.Name, Status: "creating"}, nil
}
func (*cliPendingRecoveryCloud) ListSecurityGroupRules(context.Context, string) ([]*provision.SGRule, error) {
	return nil, nil
}
func (*cliPendingRecoveryCloud) AddSecurityGroupRule(_ context.Context, _, _ string, rule provision.SGRule) (*provision.SGRule, error) {
	rule.ID = "rule-rec-1"
	return &rule, nil
}
func (c *cliPendingRecoveryCloud) counts() (vms, fips int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.vmCreates, c.fipCreates
}

// CLI deploy (both 'evo deploy --confirm-preview' and 'evo tools call deploy
// --arg preview_token=...') must fail closed with exit 3, 0 writes, and an
// open receipt when a pending deploy attempt's held floating IP ID changes or
// transitions between held (none) and new FIP selection (auto/existing), while
// recovering cleanly when the held FIP is unchanged.
func TestCLIDeploy_PendingRecoveryHeldFIPConsent(t *testing.T) {
	const (
		vmID   = "00000000-0000-4000-8000-00000000c201"
		fip009 = "00000000-0000-4000-8000-00000000c009"
		fip010 = "00000000-0000-4000-8000-00000000c010"
		fipEx  = "00000000-0000-4000-8000-00000000c011"
		marker = "evo-vm-cli-held-fip-consent"
	)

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
		}
		if heldID != "" {
			cloud.fips = append(cloud.fips, &provision.FloatingIP{
				ID:        heldID,
				Name:      "fip-" + vmID,
				IPAddress: heldIP,
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
			})
		}
		if reusableFIP {
			cloud.fips = append(cloud.fips, &provision.FloatingIP{
				ID:        fipEx,
				Name:      "fip-" + vmID,
				IPAddress: "203.0.113.111",
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
			})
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
		return status, ""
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
			name         string
			initHeldID   string
			initHeldIP   string
			initReusable bool
			nextHeldID   string
			nextHeldIP   string
		}{
			{
				name:       "held_fip_id_changed",
				initHeldID: fip009,
				initHeldIP: "203.0.113.9",
				nextHeldID: fip010,
				nextHeldIP: "203.0.113.10",
			},
			{
				name:       "transition_none_to_auto",
				initHeldID: fip009,
				initHeldIP: "203.0.113.9",
				nextHeldID: "",
				nextHeldIP: "",
			},
			{
				name:         "transition_none_to_existing",
				initHeldID:   fip009,
				initHeldIP:   "203.0.113.9",
				initReusable: true,
				nextHeldID:   "",
				nextHeldIP:   "",
			},
			{
				name:       "transition_auto_to_none",
				initHeldID: "",
				initHeldIP: "",
				nextHeldID: fip009,
				nextHeldIP: "203.0.113.9",
			},
			{
				name:         "transition_existing_to_none",
				initHeldID:   "",
				initHeldIP:   "",
				initReusable: true,
				nextHeldID:   fip009,
				nextHeldIP:   "203.0.113.9",
			},
		} {
			t.Run(surface+"/"+tc.name, func(t *testing.T) {
				dir, cloud, dep := setupPending(t, tc.initHeldID, tc.initHeldIP, tc.initReusable)
				tok1 := previewCLI(t)
				writeAttemptFIP(t, dir, tc.nextHeldID, tc.nextHeldIP)

				code, stdout, stderr := confirmCLI(tok1)
				if code != clerrors.ExitConfirmationRequired {
					t.Fatalf("%s/%s confirm exit = %d, want %d\nstdout=%s\nstderr=%s", surface, tc.name, code, clerrors.ExitConfirmationRequired, stdout, stderr)
				}
				if vms, fips := cloud.counts(); vms != 0 || fips != 0 || dep.connects.Load() != 0 || dep.uploads.Load() != 0 {
					t.Fatalf("%s/%s mutated on refusal: vms=%d fips=%d connects=%d uploads=%d", surface, tc.name, vms, fips, dep.connects.Load(), dep.uploads.Load())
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
			if vms, fips := cloud.counts(); vms != 0 || fips != 0 || dep.uploads.Load() != 1 {
				t.Fatalf("%s unchanged held FIP counts = (vms=%d, fips=%d, uploads=%d), want (0, 0, 1)", surface, vms, fips, dep.uploads.Load())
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
