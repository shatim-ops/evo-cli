// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"bytes"
	"context"
	stderrors "errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/compose"
	"github.com/shatim-ops/evo-cli/internal/config"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/state"
)

func TestProvisionVM_OnVMAcceptedErrorSavesStateAndReturnsError(t *testing.T) {
	dir := t.TempDir()
	var stdout, stderr bytes.Buffer
	e := &Engine{
		Config:   config.Config{ProjectID: "p", ImageID: "img"},
		Cloud:    &interruptCloud{},
		Printer:  output.NewWithWriters(&stdout, &stderr, output.ModePlain, false),
		StateDir: dir,
		Timings:  fastTimings,
	}
	wantErr := stderrors.New("intent disk full")
	statePath := state.DefaultPath(dir)
	sf := &state.File{Version: 1}
	rec, err := e.provisionVM(context.Background(), DeployOptions{
		Flavor:         "flavor",
		NonInteractive: true,
		Yes:            true,
		OnVMAccepted: func(_ context.Context, vmID string) error {
			if vmID != "vm-new" {
				t.Errorf("OnVMAccepted got %q, want vm-new", vmID)
			}
			return wantErr
		},
	}, sf, statePath, &compose.Project{Hash: "h"}, testZoneID)

	if err == nil || !stderrors.Is(err, wantErr) {
		t.Fatalf("expected error wrapping %v, got %v", wantErr, err)
	}
	var ce *clerrors.CLIError
	if !stderrors.As(err, &ce) || ce.Code != clerrors.CodeVMProvisionFailed {
		t.Fatalf("expected CodeVMProvisionFailed, got %v", err)
	}
	if rec.VMID != "vm-new" || !strings.Contains(err.Error(), "vm-new") {
		t.Fatalf("expected returned record and error to name vm-new: rec=%+v err=%v", rec, err)
	}
	assertVMRecorded(t, e)
}

func TestDeploy_RedeployOnVMAcceptedErrorStopsBeforeMutation(t *testing.T) {
	dir := t.TempDir()
	composeFile := filepath.Join(dir, "docker-compose.yml")
	if err := os.WriteFile(composeFile, []byte("services:\n  web:\n    image: nginx:1.27\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	statePath := state.DefaultPath(dir)
	if err := state.Write(statePath, &state.File{
		Version: 1,
		Deployments: []state.DeploymentRecord{{
			ID:          "vm-existing",
			VMID:        "vm-existing",
			VMIP:        "203.0.113.10",
			VMName:      "web",
			ProjectID:   "p",
			Region:      testZoneID,
			Status:      "active",
			ComposeHash: "old-hash",
		}},
	}); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	wantErr := stderrors.New("intent permission denied")
	e := &Engine{
		Config:   config.Config{ProjectID: "p", Region: testZoneID, ImageID: "img"},
		Cloud:    &interruptCloud{},
		Printer:  output.NewWithWriters(&stdout, &stderr, output.ModePlain, false),
		StateDir: dir,
		Timings:  fastTimings,
	}
	err := e.Deploy(context.Background(), DeployOptions{
		ComposeFile:    composeFile,
		Yes:            true,
		NonInteractive: true,
		OnVMAccepted: func(_ context.Context, vmID string) error {
			if vmID != "vm-existing" {
				t.Errorf("OnVMAccepted got %q, want vm-existing", vmID)
			}
			return wantErr
		},
	})
	if err == nil || !stderrors.Is(err, wantErr) {
		t.Fatalf("expected redeploy error wrapping %v, got %v", wantErr, err)
	}
	var ce *clerrors.CLIError
	if !stderrors.As(err, &ce) || ce.Code != clerrors.CodeConfigInvalid {
		t.Fatalf("expected CodeConfigInvalid, got %v", err)
	}
}
