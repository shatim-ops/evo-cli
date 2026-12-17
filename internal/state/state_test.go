// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package state

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	clierr "github.com/shatim-ops/evo-cli/internal/errors"
)

func TestWrite_PrivateOnCreateAndReplacement(t *testing.T) {
	path := DefaultPath(t.TempDir())
	for _, project := range []string{"initial", "replacement"} {
		if config.PermissionsEnforced() && project == "replacement" {
			// Simulate a file left by an older version.
			if err := os.Chmod(path, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if err := Write(path, &File{Version: CurrentVersion, Project: project}); err != nil {
			t.Fatal(err)
		}
		if config.PermissionsEnforced() {
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if mode := info.Mode().Perm(); mode != 0o600 {
				t.Errorf("%s state mode = %04o, want 0600", project, mode)
			}
		}
		if got, err := Read(path); err != nil || got.Project != project {
			t.Fatalf("read %s state = %+v, %v", project, got, err)
		}
	}
}

func TestReadWrite_Roundtrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")

	now := time.Now().Truncate(time.Second)
	original := &File{
		Version: 1,
		Project: "my-project",
		Deployments: []DeploymentRecord{
			{
				ID:           "dep-1",
				VMID:         "vm-abc",
				VMIP:         "10.0.0.1",
				VMFlavor:     "m1.small",
				Region:       "ru-1",
				Status:       "running",
				ComposeHash:  "sha256:aabbcc",
				ExposedPorts: []int{80, 443},
				CreatedAt:    now,
				UpdatedAt:    now,
			},
		},
	}

	if err := Write(path, original); err != nil {
		t.Fatalf("Write failed: %v", err)
	}

	got, err := Read(path)
	if err != nil {
		t.Fatalf("Read failed: %v", err)
	}

	if got.Version != original.Version {
		t.Errorf("Version = %d, want %d", got.Version, original.Version)
	}
	if got.Project != original.Project {
		t.Errorf("Project = %q, want %q", got.Project, original.Project)
	}
	if len(got.Deployments) != 1 {
		t.Fatalf("Deployments count = %d, want 1", len(got.Deployments))
	}

	d := got.Deployments[0]
	if d.ID != "dep-1" {
		t.Errorf("ID = %q, want %q", d.ID, "dep-1")
	}
	if d.VMID != "vm-abc" {
		t.Errorf("VMID = %q, want %q", d.VMID, "vm-abc")
	}
	if d.VMIP != "10.0.0.1" {
		t.Errorf("VMIP = %q, want %q", d.VMIP, "10.0.0.1")
	}
	if d.Status != "running" {
		t.Errorf("Status = %q, want %q", d.Status, "running")
	}
	if len(d.ExposedPorts) != 2 || d.ExposedPorts[0] != 80 || d.ExposedPorts[1] != 443 {
		t.Errorf("ExposedPorts = %v, want [80 443]", d.ExposedPorts)
	}
}

func TestRead_MissingFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nonexistent", "state.json")

	f, err := Read(path)
	if err != nil {
		t.Fatalf("Read returned error for missing file: %v", err)
	}
	if f.Version != 1 {
		t.Errorf("Version = %d, want 1", f.Version)
	}
	if len(f.Deployments) != 0 {
		t.Errorf("Deployments should be empty, got %d", len(f.Deployments))
	}
}

func TestRead_CorruptedJSON(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")

	if err := os.WriteFile(path, []byte("{invalid json!!!"), 0o644); err != nil {
		t.Fatalf("failed to write corrupt file: %v", err)
	}

	_, err := Read(path)
	if err == nil {
		t.Fatal("Read should return error for corrupted JSON")
	}

	var cliErr *clierr.CLIError
	if !errors.As(err, &cliErr) {
		t.Fatalf("error should be *CLIError, got %T", err)
	}
	if cliErr.Code != clierr.CodeStateCorrupted {
		t.Errorf("Code = %q, want %q", cliErr.Code, clierr.CodeStateCorrupted)
	}
}

func TestWrite_CreatesDirectory(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sub", "deep", "state.json")

	f := &File{Version: 1, Deployments: []DeploymentRecord{}}
	if err := Write(path, f); err != nil {
		t.Fatalf("Write failed: %v", err)
	}

	if _, err := os.Stat(path); err != nil {
		t.Errorf("state file should exist after Write: %v", err)
	}
}

func TestWrite_AtomicRename(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")

	f := &File{Version: 1, Deployments: []DeploymentRecord{}}
	if err := Write(path, f); err != nil {
		t.Fatalf("Write failed: %v", err)
	}

	// After a successful write, the .tmp file should not remain.
	if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
		t.Error(".tmp file should not exist after successful write")
	}

	// The final file must exist.
	if _, err := os.Stat(path); err != nil {
		t.Errorf("state file should exist: %v", err)
	}
}

func TestActiveDeployment(t *testing.T) {
	f := &File{
		Version: 1,
		Deployments: []DeploymentRecord{
			{ID: "dep-1", Status: "destroyed"},
			{ID: "dep-2", Status: "running"},
			{ID: "dep-3", Status: "creating"},
		},
	}

	active := f.ActiveDeployment()
	if active == nil {
		t.Fatal("ActiveDeployment returned nil, want dep-2")
	}
	if active.ID != "dep-2" {
		t.Errorf("ActiveDeployment ID = %q, want %q", active.ID, "dep-2")
	}
}

func TestActiveDeployment_None(t *testing.T) {
	f := &File{
		Version: 1,
		Deployments: []DeploymentRecord{
			{ID: "dep-1", Status: "destroyed"},
			{ID: "dep-2", Status: "destroyed"},
		},
	}

	if active := f.ActiveDeployment(); active != nil {
		t.Errorf("ActiveDeployment should be nil when all destroyed, got %q", active.ID)
	}
}

func TestUpsertDeployment(t *testing.T) {
	f := &File{Version: 1, Deployments: []DeploymentRecord{}}

	// Add new.
	f.UpsertDeployment(DeploymentRecord{ID: "dep-1", Status: "creating", VMIP: "10.0.0.1"})
	if len(f.Deployments) != 1 {
		t.Fatalf("Deployments count = %d, want 1", len(f.Deployments))
	}
	if f.Deployments[0].VMIP != "10.0.0.1" {
		t.Errorf("VMIP = %q, want %q", f.Deployments[0].VMIP, "10.0.0.1")
	}

	// Update existing.
	f.UpsertDeployment(DeploymentRecord{ID: "dep-1", Status: "running", VMIP: "10.0.0.2"})
	if len(f.Deployments) != 1 {
		t.Fatalf("Deployments count = %d after update, want 1", len(f.Deployments))
	}
	if f.Deployments[0].Status != "running" {
		t.Errorf("Status = %q, want %q", f.Deployments[0].Status, "running")
	}
	if f.Deployments[0].VMIP != "10.0.0.2" {
		t.Errorf("VMIP = %q after update, want %q", f.Deployments[0].VMIP, "10.0.0.2")
	}
}

func TestRemoveDeployment(t *testing.T) {
	f := &File{
		Version: 1,
		Deployments: []DeploymentRecord{
			{ID: "dep-1", Status: "running"},
			{ID: "dep-2", Status: "destroyed"},
			{ID: "dep-3", Status: "creating"},
		},
	}

	f.RemoveDeployment("dep-2")

	if len(f.Deployments) != 2 {
		t.Fatalf("Deployments count = %d, want 2", len(f.Deployments))
	}
	if f.FindDeployment("dep-2") != nil {
		t.Error("dep-2 should have been removed")
	}
	if f.FindDeployment("dep-1") == nil {
		t.Error("dep-1 should still exist")
	}
	if f.FindDeployment("dep-3") == nil {
		t.Error("dep-3 should still exist")
	}
}

func TestUpsertDeployment_PreservesVMAccessOwnerAcrossPrincipalUpdate(t *testing.T) {
	const (
		vmID    = "00000000-0000-4000-8000-0000000000e1"
		project = "00000000-0000-4000-8000-0000000000p1"
		planID  = "plan-0123456789ab"
		fileID  = "0123456789abcdef0123456789abcdef"
	)
	makerA := NewMaker("acct-a", "key-a")
	makerB := NewMaker("acct-b", "key-b")

	f := &File{Version: 1, Deployments: []DeploymentRecord{}}
	creating := DeploymentRecord{
		ID:        vmID,
		VMID:      vmID,
		VMName:    "web",
		ProjectID: project,
		Source:    SourceDeployApply,
		PlanID:    planID,
		Status:    "creating",
		CreatedBy: makerA,
	}
	creating.SetDeployVMAccessID(fileID, planID)
	f.UpsertDeployment(creating)

	// Status update to running by principal B (matching source/plan) preserves A's ownership and VMAccessID.
	f.UpsertDeployment(DeploymentRecord{
		ID:        vmID,
		VMID:      vmID,
		VMName:    "web",
		ProjectID: project,
		Source:    SourceDeployApply,
		PlanID:    planID,
		Status:    "running",
		CreatedBy: makerB,
	})
	got := f.FindDeployment(vmID)
	if got == nil || got.Status != "running" {
		t.Fatalf("expected updated running record, got %+v", got)
	}
	if got.VMAccessID(project, makerA) != fileID {
		t.Fatalf("VMAccessID for owner A lost after B status update: %q", got.VMAccessID(project, makerA))
	}
	if got.VMAccessID(project, makerB) != "" {
		t.Fatalf("VMAccessID disclosed to foreign principal B: %q", got.VMAccessID(project, makerB))
	}

	// Status-only update by principal B (omitting Source/PlanID) also preserves A's binding.
	f.UpsertDeployment(DeploymentRecord{
		ID:        vmID,
		VMID:      vmID,
		ProjectID: project,
		Status:    "stopped",
		CreatedBy: makerB,
	})
	got = f.FindDeployment(vmID)
	if got == nil || got.Status != "stopped" || got.VMAccessID(project, makerA) != fileID || got.VMAccessID(project, makerB) != "" {
		t.Fatalf("status-only update by B altered owner binding: %+v", got)
	}

	// Incompatible cross-project overwrite must not erase A's VMAccessID.
	f.UpsertDeployment(DeploymentRecord{
		ID:        vmID,
		VMID:      vmID,
		ProjectID: "00000000-0000-4000-8000-0000000000p2",
		Source:    SourceDeployApply,
		PlanID:    planID,
		Status:    "running",
		CreatedBy: makerB,
	})
	got = f.FindDeployment(vmID)
	if got == nil || got.ProjectID != project || got.VMAccessID(project, makerA) != fileID {
		t.Fatalf("incompatible update overwrote owner binding: %+v", got)
	}
}

func TestUpsertDeployment_RejectedIncompatibleUpdatePreservesPendingReceipt(t *testing.T) {
	const (
		vmID    = "00000000-0000-4000-8000-0000000000e2"
		project = "00000000-0000-4000-8000-0000000000p1"
		planA   = "plan-aaaaaaaaaaaa"
		planB   = "plan-bbbbbbbbbbbb"
		fileA   = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		fileB   = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	)
	makerA := NewMaker("acct-a", "key-a")
	makerB := NewMaker("acct-b", "key-b")

	f := &File{Version: 1, Deployments: []DeploymentRecord{}}
	f.NoteDeployVMAccess(fileA, project, "web-a", planA, "intent-a", "evo-vm-a", makerA)
	recA := DeploymentRecord{
		ID:        vmID,
		VMID:      vmID,
		VMName:    "web-a",
		ProjectID: project,
		Source:    SourceDeployApply,
		PlanID:    planA,
		Status:    "creating",
		CreatedBy: makerA,
	}
	recA.SetDeployVMAccessID(fileA, planA)
	f.UpsertDeployment(recA)

	if got := f.PendingVMAccess(project, makerA, ""); len(got) != 0 {
		t.Fatalf("accepted deployment should consume A's pending receipt, got %+v", got)
	}

	// Owner B has an unresolved pending receipt for another plan.
	f.NoteDeployVMAccess(fileB, project, "web-b", planB, "intent-b", "evo-vm-b", makerB)
	wantPathB := "vm-access/" + fileB + ".txt"
	if got := f.PendingVMAccess(project, makerB, ""); len(got) != 1 || got[0].Path != wantPathB {
		t.Fatalf("expected 1 pending receipt for B before upsert, got %+v", got)
	}

	// Rejected incompatible update (different plan_id) for the same VM must
	// keep A's binding AND keep B's pending receipt intact.
	recB := DeploymentRecord{
		ID:        vmID,
		VMID:      vmID,
		VMName:    "web-b",
		ProjectID: project,
		Source:    SourceDeployApply,
		PlanID:    planB,
		Status:    "running",
		CreatedBy: makerB,
	}
	recB.SetDeployVMAccessID(fileB, planB)
	f.UpsertDeployment(recB)

	got := f.FindDeployment(vmID)
	if got == nil {
		t.Fatal("deployment record missing after rejected update")
	}
	if got.VMAccessID(project, makerA) != fileA {
		t.Fatalf("owner A VMAccessID = %q, want %q", got.VMAccessID(project, makerA), fileA)
	}
	if got.CreatedBy.VMAccessOwner() != makerA.VMAccessOwner() {
		t.Fatalf("owner A CreatedBy changed to %+v", got.CreatedBy)
	}
	if got.PlanID != planA || got.Status != "creating" {
		t.Fatalf("rejected update mutated record: plan=%q status=%q", got.PlanID, got.Status)
	}
	pendingB := f.PendingVMAccess(project, makerB, "")
	if len(pendingB) != 1 || pendingB[0].Path != wantPathB || pendingB[0].Name != "web-b" {
		t.Fatalf("rejected incompatible update dropped B's pending receipt: got %+v, want [%s]", pendingB, wantPathB)
	}
}
