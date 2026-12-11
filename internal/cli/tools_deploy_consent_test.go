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
