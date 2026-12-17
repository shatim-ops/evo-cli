// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// D62 (#622, option A): a deployment records the compose file it runs, and
// deploy of another one — an MCP server started in one directory, an agent
// on another project — is refused before the question (USAGE, exit code 1)
// naming both, with nothing sent to the VM. A record from before 1.6 names
// none: deploy warns and records it. A VM of provision is not deploy's: a
// deploy next to it makes its own VM.
func TestDeploy_AnotherProjectsComposeIsRefused(t *testing.T) {
	write := func(t *testing.T, dir string, rec state.DeploymentRecord) {
		t.Helper()
		sf := &state.File{Version: 1}
		sf.UpsertDeployment(rec)
		if err := state.Write(state.DefaultPath(dir), sf); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("another compose file", func(t *testing.T) {
		cloud := &mockCloudAPI{}
		dep := newMockDeployer()
		eng, dir := newTestEngine(t, cloud, dep)
		rec := runningRecord()
		rec.ComposePath = filepath.Join(t.TempDir(), "other", "docker-compose.yml")
		write(t, dir, rec)
		opts := newDeployOpts(t, dir)
		err := eng.Deploy(context.Background(), opts)
		if clerrors.Reason(err) != clerrors.CodeUsage || !strings.Contains(err.Error(), rec.ComposePath) || !strings.Contains(err.Error(), composePath(opts.ComposeFile)) {
			t.Fatalf("Deploy = %v, want USAGE naming both compose files", err)
		}
		if dep.connectCalls != 0 || cloud.createCalled {
			t.Errorf("deploy went on: connects=%d create=%v", dep.connectCalls, cloud.createCalled)
		}
		eng.Config.ComposeFile = opts.ComposeFile
		if _, err := eng.DeployComposeCheck(); clerrors.Reason(err) != clerrors.CodeUsage {
			t.Errorf("the deploy tool's check before the question: %v, want USAGE", err)
		}
	})

	t.Run("a record from before 1.6", func(t *testing.T) {
		rec := runningRecord()
		cloud := &mockCloudAPI{lastVMID: rec.VMID, lastIfaceID: "iface-1", lastFIPID: rec.FloatingIPID, lastFIPIP: rec.VMIP, fipVM: map[string]string{rec.FloatingIPID: rec.VMID}}
		eng, dir := newTestEngine(t, cloud, newMockDeployer())
		var out bytes.Buffer
		eng.Printer = output.NewWithWriters(&out, &out, output.ModePlain, false)
		write(t, dir, rec)
		opts := newDeployOpts(t, dir)
		opts.Force = true
		if err := eng.Deploy(context.Background(), opts); err != nil {
			t.Fatalf("Deploy: %v", err)
		}
		if !strings.Contains(out.String(), "does not record its compose file") {
			t.Errorf("no warning of the record without a compose file:\n%s", out.String())
		}
		sf, _ := state.Read(state.DefaultPath(dir))
		if got := sf.ActiveDeployment().ComposePath; got != composePath(opts.ComposeFile) {
			t.Errorf("the record keeps compose_path %q, want %q", got, composePath(opts.ComposeFile))
		}
		eng.Config.ComposeFile = opts.ComposeFile
		if w, err := eng.DeployComposeCheck(); err != nil || w != "" {
			t.Errorf("after the record: warning %q, error %v; want none", w, err)
		}
	})

	t.Run("a VM of provision", func(t *testing.T) {
		cloud := &mockCloudAPI{}
		eng, dir := newTestEngine(t, cloud, newMockDeployer())
		rec := runningRecord()
		rec.Source = state.SourceProvision
		rec.ComposePath = ""
		write(t, dir, rec)
		if err := eng.Deploy(context.Background(), newDeployOpts(t, dir)); err != nil {
			t.Fatalf("Deploy: %v", err)
		}
		if !cloud.createCalled {
			t.Errorf("deploy updated the VM of provision instead of making its own")
		}
	})
}

// FB160-8 (audit of Fable 1.6): the same compose file under another name —
// through a symbolic link, or in another case on a file system that does
// not tell cases apart (macOS, Windows) — was refused as another project's
// (D62). The paths are compared as the files they name.
func TestComposeRefusal_SameFileUnderAnotherName(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symbolic links need a privilege on Windows")
	}
	dir := t.TempDir()
	real := filepath.Join(dir, "app", "docker-compose.yml")
	if err := os.MkdirAll(filepath.Dir(real), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(real, []byte("services: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(filepath.Join(dir, "app"), link); err != nil {
		t.Fatal(err)
	}
	rec := &state.DeploymentRecord{ID: "d1", ComposePath: real}
	if err := composeRefusal(rec, filepath.Join(link, "docker-compose.yml")); err != nil {
		t.Errorf("the same file through a link is refused: %v", err)
	}
	other := filepath.Join(dir, "other.yml")
	if err := os.WriteFile(other, []byte("services: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := composeRefusal(rec, other); err == nil {
		t.Error("another file is not refused")
	}
}

func TestDeployRechecksSelectedProjectUnderLock(t *testing.T) {
	for _, change := range []string{"foreign", "legacy", "replaced", "removed"} {
		t.Run(change, func(t *testing.T) {
			cloud := &mockCloudAPI{}
			deployer := newMockDeployer()
			eng, dir := newTestEngine(t, cloud, deployer)
			selected := runningRecord()
			selected.ProjectID = eng.Config.ProjectID
			eng.DeploymentView = &state.File{Version: 1, Deployments: []state.DeploymentRecord{selected}}
			changed := selected
			switch change {
			case "foreign":
				changed.ProjectID = "another-project"
			case "legacy":
				changed.ProjectID = ""
			case "replaced":
				changed.VMID = "different-vm"
			}
			full := &state.File{Version: 1}
			if change != "removed" {
				full.Deployments = []state.DeploymentRecord{changed}
			}
			path := state.DefaultPath(dir)
			if err := state.Write(path, full); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			err = eng.Deploy(t.Context(), newDeployOpts(t, dir))
			after, readErr := os.ReadFile(path)
			if clerrors.Reason(err) != clerrors.CodeNotFound || cloud.createCalled || deployer.connectCalls != 0 || readErr != nil || !bytes.Equal(before, after) {
				t.Fatalf("changed selection: result %v, create %t, connections %d, read %v", err, cloud.createCalled, deployer.connectCalls, readErr)
			}
		})
	}
}
