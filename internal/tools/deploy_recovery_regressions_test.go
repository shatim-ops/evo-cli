// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/compose"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// Late recovery enforces D62 compose identity in MCP preview
// (A->B refused with USAGE before preview/consent, receipt kept, 0 uploads;
// legacy receipt without ComposePath warns explicitly).
func TestMCPDeploy_LateRecoveryComposeIdentity_D62(t *testing.T) {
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
			Probe:     noopToolsProbe,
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

// MCP deploy consent pins approved project, action (create|update), target VM
// identity and compose hash under state.Lock. If VM A is replaced by VM B, or
// VM A disappears, or two previews overlap in one directory, or the server
// restarts with the same Compose hash, stale confirmed=true must return a fresh
// confirmation_required preview BEFORE any cloud write, SSH, or upload, and
// must never record VM creation in history.
func TestMCPDeploy_ConsentPinsTarget(t *testing.T) {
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
				Probe:     noopToolsProbe,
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

		// 3b. Replaying the exact same stale confirmation WITHOUT the new
		// preview_token must still return confirmation_required (0 writes/SSH).
		replayText, replayErr := r.handlers["deploy"](context.Background(), map[string]any{"confirmed": true})
		if !replayErr {
			t.Fatalf("replayed stale confirmation without preview_token succeeded: %s", replayText)
		}
		replay := decode(t, replayText)
		if replay["status"] != "confirmation_required" || replay["vm_id"] != "vm-b" || replay["target_changed_since_consent"] != true {
			t.Fatalf("replayed stale confirmation = %s, want confirmation_required vm-b target_changed_since_consent=true", replayText)
		}
		if cloud.createCalls != 0 || cloud.fipCreates != 0 || cloud.addedRules != 0 || dep.connects != 0 || dep.uploads != 0 {
			t.Fatalf("replayed stale confirmation mutated resources: create=%d fip=%d rules=%d connect=%d upload=%d",
				cloud.createCalls, cloud.fipCreates, cloud.addedRules, dep.connects, dep.uploads)
		}

		// 4. Re-confirming with the fresh preview_token for vm-b proceeds cleanly.
		okText, okErr := r.handlers["deploy"](context.Background(), map[string]any{"confirmed": true, "preview_token": replay["preview_token"]})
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

	t.Run("overlapping_previews_in_same_dir_isolated", func(t *testing.T) {
		r, dir, absCompose, cloud, dep, cfg := setup(t)
		ctxA := WithDeployScope(context.Background(), "http:session-a")
		ctxB := WithDeployScope(context.Background(), "http:session-b")

		// Session A previews vm-a.
		prevA, errA := r.handlers["deploy"](ctxA, map[string]any{})
		if !errA {
			t.Fatalf("session A preview expected confirmation_required: %s", prevA)
		}
		if mA := decode(t, prevA); mA["status"] != "confirmation_required" || mA["vm_id"] != "vm-a" {
			t.Fatalf("session A preview = %s, want vm-a", prevA)
		}

		// State swaps to vm-b and session B previews vm-b in the exact same directory.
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
		prevB, errB := r.handlers["deploy"](ctxB, map[string]any{})
		if !errB {
			t.Fatalf("session B preview expected confirmation_required: %s", prevB)
		}
		if mB := decode(t, prevB); mB["status"] != "confirmation_required" || mB["vm_id"] != "vm-b" {
			t.Fatalf("session B preview = %s, want vm-b", prevB)
		}

		// Stale confirmation from session A MUST NOT apply to vm-b.
		staleText, staleErr := r.handlers["deploy"](ctxA, map[string]any{"confirmed": true})
		if !staleErr {
			t.Fatalf("stale session A confirmation succeeded on vm-b: %s", staleText)
		}
		stale := decode(t, staleText)
		if stale["status"] != "confirmation_required" || stale["vm_id"] != "vm-b" || stale["target_changed_since_consent"] != true {
			t.Fatalf("session A stale confirm = %s, want confirmation_required vm-b target_changed_since_consent=true", staleText)
		}
		if cloud.createCalls != 0 || cloud.fipCreates != 0 || cloud.addedRules != 0 || dep.connects != 0 || dep.uploads != 0 {
			t.Fatalf("stale session A confirm mutated resources: create=%d fip=%d rules=%d connect=%d upload=%d",
				cloud.createCalls, cloud.fipCreates, cloud.addedRules, dep.connects, dep.uploads)
		}
	})

	t.Run("server_restart_with_same_compose_hash_reprompts_before_writes", func(t *testing.T) {
		r1, dir, absCompose, cloud, dep, cfg := setup(t)
		t.Setenv(config.EnvConfigDir, filepath.Join(dir, "cfg"))
		parsed, err := compose.Parse(absCompose)
		if err != nil {
			t.Fatal(err)
		}
		ctx := WithDeployScope(context.Background(), "stdio")

		// Preview on server instance 1 for vm-a.
		prevText, prevErr := r1.handlers["deploy"](ctx, map[string]any{})
		if !prevErr || decode(t, prevText)["vm_id"] != "vm-a" {
			t.Fatalf("server 1 preview = %s (err=%t), want confirmation_required vm-a", prevText, prevErr)
		}

		// Server restarts (brand-new Registry on same stateDir) while compose hash stays identical
		// and target swaps to vm-b.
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

		// Both bare confirmed=true (post-restart after server 1 preview) and confirmed=true
		// with the unchanged compose_hash must return confirmation_required before any write/SSH.
		for _, tc := range []struct {
			name string
			ctx  context.Context
			args map[string]any
		}{
			{"after_restart_without_compose_hash", ctx, map[string]any{"confirmed": true}},
			{"with_same_compose_hash_after_restart", context.Background(), map[string]any{"confirmed": true, "compose_hash": parsed.Hash}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// Re-preview on r1 before each subtest so each restart observes r1's unconsumed preview.
				_, _ = r1.handlers["deploy"](ctx, map[string]any{})
				fresh := New(r1.newEngine)
				fresh.SetStateDir(dir)
				text, isErr := fresh.handlers["deploy"](tc.ctx, tc.args)
				if !isErr {
					t.Fatalf("%s succeeded after restart, want confirmation_required: %s", tc.name, text)
				}
				ans := decode(t, text)
				if ans["status"] != "confirmation_required" || ans["target_changed_since_consent"] != true {
					t.Fatalf("%s answer = %s, want confirmation_required target_changed_since_consent=true", tc.name, text)
				}
				if cloud.createCalls != 0 || cloud.fipCreates != 0 || cloud.addedRules != 0 || dep.connects != 0 || dep.uploads != 0 {
					t.Fatalf("%s mutated resources after restart: create=%d fip=%d rules=%d connect=%d upload=%d",
						tc.name, cloud.createCalls, cloud.fipCreates, cloud.addedRules, dep.connects, dep.uploads)
				}
			})
		}
	})

	t.Run("target_swap_repreview_does_not_record_vm_creation_in_history", func(t *testing.T) {
		r, dir, absCompose, cloud, _, cfg := setup(t)
		t.Setenv(config.EnvConfigDir, filepath.Join(dir, "cfg"))
		const vmBID = "00000000-0000-4000-8000-00000000b222"

		// 1. Preview shows vm-a.
		prevText, prevErr := r.handlers["deploy"](context.Background(), map[string]any{})
		if !prevErr || decode(t, prevText)["vm_id"] != "vm-a" {
			t.Fatalf("preview = %s (err=%t), want vm-a", prevText, prevErr)
		}

		// 2. Target swaps A -> B.
		cloud.vm = &provision.VM{ID: vmBID, Name: "evo-app", Status: "active", PublicIP: "203.0.113.22"}
		cloud.fip = &provision.FloatingIP{ID: "fip-b", IPAddress: "203.0.113.22", State: "in_use", VM: json.RawMessage(`{"id":"` + vmBID + `"}`)}
		sfB := &state.File{
			Version: state.CurrentVersion,
			Deployments: []state.DeploymentRecord{{
				ID:              vmBID,
				VMID:            vmBID,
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

		// 3. Stale confirmation triggers confirmation_required re-preview with vm_id=B.
		staleText, staleErr := r.handlers["deploy"](context.Background(), map[string]any{"confirmed": true})
		if !staleErr {
			t.Fatalf("expected re-preview: %s", staleText)
		}
		stale := decode(t, staleText)
		if stale["status"] != "confirmation_required" || stale["vm_id"] != vmBID {
			t.Fatalf("stale answer = %s, want confirmation_required vm_id=%s", staleText, vmBID)
		}

		// 4. Classifier must never classify confirmation_required as Created.
		out := historyOutcome("deploy", map[string]any{"confirmed": true}, staleText)
		if out.Result == history.Created || out.ResourceID == vmBID {
			t.Fatalf("historyOutcome(confirmation_required) = %+v, must not classify as Created or attribute %s", out, vmBID)
		}

		// 5. Neither history (lines) nor live resources (history --live / check)
		// may attribute creation of B to this re-preview call.
		for _, check := range []bool{false, true} {
			hText, hErr := r.handlers["history"](context.Background(), map[string]any{"check": check})
			if hErr {
				t.Fatalf("history(check=%t) error: %s", check, hText)
			}
			if strings.Contains(hText, vmBID) {
				t.Fatalf("history(check=%t) attributed %s to re-preview call:\n%s", check, vmBID, hText)
			}
		}
		journal, rerr := history.ReadAll(history.DirOf(intent.Dir(dir)), nil)
		if rerr != nil {
			t.Fatalf("history.ReadAll: %v", rerr)
		}
		for _, l := range journal.Lines {
			if l.ResourceID == vmBID || l.Outcome == history.Created {
				t.Fatalf("journal line falsely attributed creation: %+v", l)
			}
		}
		if live := history.Live(journal.Lines); len(live) != 0 {
			t.Fatalf("history.Live = %+v, want empty after re-preview", live)
		}
	})

	t.Run("overlapping_previews_in_same_session_do_not_silently_overwrite", func(t *testing.T) {
		r, dir, absCompose, cloud, dep, cfg := setup(t)
		ctx := WithDeployScope(context.Background(), "http:same-session")

		// 1. Preview A for vm-a in this session.
		prevA, errA := r.handlers["deploy"](ctx, map[string]any{})
		prevAObj := decode(t, prevA)
		tokenA, _ := prevAObj["preview_token"].(string)
		if !errA || prevAObj["vm_id"] != "vm-a" || tokenA == "" {
			t.Fatalf("preview A = %s (err=%t), want confirmation_required vm-a with preview_token", prevA, errA)
		}

		// 2. Target swaps to vm-b and Preview B is shown in the SAME session without consuming A.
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
		prevB, errB := r.handlers["deploy"](ctx, map[string]any{})
		prevBObj := decode(t, prevB)
		tokenB, _ := prevBObj["preview_token"].(string)
		if !errB || prevBObj["vm_id"] != "vm-b" || tokenB == "" || tokenB == tokenA {
			t.Fatalf("preview B = %s (err=%t), want confirmation_required vm-b with distinct preview_token", prevB, errB)
		}

		// 3. Stale confirmation carrying tokenA (or omitting preview_token) MUST
		// NOT execute vm-b, even on repeated deliveries: 0 writes/SSH/uploads.
		for _, staleArgs := range []map[string]any{
			{"confirmed": true, "preview_token": tokenA},
			{"confirmed": true, "preview_token": tokenA},
			{"confirmed": true},
			{"confirmed": true},
		} {
			staleText, staleErr := r.handlers["deploy"](ctx, staleArgs)
			if !staleErr {
				t.Fatalf("stale confirmation (%v) succeeded after overlapping previews: %s", staleArgs, staleText)
			}
			stale := decode(t, staleText)
			if stale["status"] != "confirmation_required" || stale["vm_id"] != "vm-b" || stale["target_changed_since_consent"] != true || stale["preview_token"] == "" {
				t.Fatalf("stale confirm (%v) = %s, want confirmation_required vm-b target_changed_since_consent=true with new preview_token", staleArgs, staleText)
			}
			if cloud.createCalls != 0 || cloud.fipCreates != 0 || cloud.addedRules != 0 || dep.connects != 0 || dep.uploads != 0 {
				t.Fatalf("stale confirm (%v) mutated resources: create=%d fip=%d rules=%d connect=%d upload=%d",
					staleArgs, cloud.createCalls, cloud.fipCreates, cloud.addedRules, dep.connects, dep.uploads)
			}
		}

		// 4. Confirming with the exact unconsumed tokenB for vm-b succeeds once,
		// and replaying tokenB a second time fails closed with 0 mutations.
		okText, okErr := r.handlers["deploy"](ctx, map[string]any{"confirmed": true, "preview_token": tokenB})
		if okErr || decode(t, okText)["status"] != "ok" {
			t.Fatalf("confirmed deploy with tokenB failed: %s (err=%t)", okText, okErr)
		}
		connectsAfter := dep.connects
		uploadsAfter := dep.uploads
		replayText, replayErr := r.handlers["deploy"](ctx, map[string]any{"confirmed": true, "preview_token": tokenB})
		if !replayErr || decode(t, replayText)["status"] != "confirmation_required" {
			t.Fatalf("replaying spent tokenB = %s (err=%t), want confirmation_required", replayText, replayErr)
		}
		if dep.connects != connectsAfter || dep.uploads != uploadsAfter {
			t.Fatalf("replaying spent tokenB caused extra SSH/upload: connects %d->%d uploads %d->%d",
				connectsAfter, dep.connects, uploadsAfter, dep.uploads)
		}
	})

	t.Run("cidr_change_between_preview_and_confirm_requires_new_preview", func(t *testing.T) {
		r, _, _, cloud, dep, _ := setup(t)
		ctx := WithDeployScope(context.Background(), "http:cidr-check")

		// 1. Preview with restricted CIDR 10.0.0.0/8 and capture its valid preview_token.
		prevText, prevErr := r.handlers["deploy"](ctx, map[string]any{"cidr": "10.0.0.0/8"})
		prevObj := decode(t, prevText)
		tok, _ := prevObj["preview_token"].(string)
		if !prevErr || prevObj["status"] != "confirmation_required" || tok == "" {
			t.Fatalf("preview with cidr = %s (err=%t), want confirmation_required with preview_token", prevText, prevErr)
		}

		// 2. Confirm carrying the valid preview_token while changing ONLY CIDR to 0.0.0.0/0:
		// must require a fresh preview with target_changed_since_consent=true and 0 writes/rules/SSH.
		staleText, staleErr := r.handlers["deploy"](ctx, map[string]any{"confirmed": true, "cidr": "0.0.0.0/0", "preview_token": tok})
		if !staleErr {
			t.Fatalf("confirmation with valid token and changed cidr succeeded: %s", staleText)
		}
		stale := decode(t, staleText)
		freshTok, _ := stale["preview_token"].(string)
		if stale["status"] != "confirmation_required" || stale["target_changed_since_consent"] != true || freshTok == "" || freshTok == tok {
			t.Fatalf("changed cidr answer = %s, want confirmation_required target_changed_since_consent=true with fresh preview_token", staleText)
		}
		if cloud.createCalls != 0 || cloud.fipCreates != 0 || cloud.addedRules != 0 || dep.connects != 0 || dep.uploads != 0 {
			t.Fatalf("changed cidr mutated resources: create=%d fip=%d rules=%d connect=%d upload=%d",
				cloud.createCalls, cloud.fipCreates, cloud.addedRules, dep.connects, dep.uploads)
		}
	})

	t.Run("missing_preview_token_with_same_cidr_requires_new_preview", func(t *testing.T) {
		r, _, _, cloud, dep, _ := setup(t)
		ctx := WithDeployScope(context.Background(), "http:cidr-missing-token")

		prevText, prevErr := r.handlers["deploy"](ctx, map[string]any{"cidr": "10.0.0.0/8"})
		if !prevErr || decode(t, prevText)["status"] != "confirmation_required" {
			t.Fatalf("preview with cidr = %s (err=%t), want confirmation_required", prevText, prevErr)
		}

		staleText, staleErr := r.handlers["deploy"](ctx, map[string]any{"confirmed": true, "cidr": "10.0.0.0/8"})
		if !staleErr {
			t.Fatalf("confirmation without preview_token succeeded: %s", staleText)
		}
		stale := decode(t, staleText)
		if stale["status"] != "confirmation_required" || stale["target_changed_since_consent"] != true {
			t.Fatalf("missing token answer = %s, want confirmation_required target_changed_since_consent=true", staleText)
		}
		if cloud.createCalls != 0 || cloud.fipCreates != 0 || cloud.addedRules != 0 || dep.connects != 0 || dep.uploads != 0 {
			t.Fatalf("missing token mutated resources: create=%d fip=%d rules=%d connect=%d upload=%d",
				cloud.createCalls, cloud.fipCreates, cloud.addedRules, dep.connects, dep.uploads)
		}
	})

	t.Run("cache_lost_or_corrupted_after_restart_requires_new_preview", func(t *testing.T) {
		for _, mode := range []string{"deleted_cache", "corrupted_cache"} {
			t.Run(mode, func(t *testing.T) {
				r1, dir, _, cloud, dep, _ := setup(t)
				// Pure create: no existing VM in state or cloud, and no compose_hash in args.
				cloud.vm = nil
				cloud.fip = nil
				if err := state.Write(state.DefaultPath(dir), &state.File{Version: state.CurrentVersion}); err != nil {
					t.Fatal(err)
				}
				ctx := WithDeployScope(context.Background(), "stdio")

				prevText, prevErr := r1.handlers["deploy"](ctx, map[string]any{})
				if !prevErr || decode(t, prevText)["status"] != "confirmation_required" {
					t.Fatalf("r1 create preview = %s (err=%t), want confirmation_required", prevText, prevErr)
				}

				cacheDir, cacheName, corrupt := deployPinDiskLocation(dir)
				if corrupt || cacheDir == "" || cacheName == "" {
					t.Fatalf("unexpected cache location: dir=%q name=%q corrupt=%t", cacheDir, cacheName, corrupt)
				}
				cachePath := filepath.Join(cacheDir, cacheName)
				switch mode {
				case "deleted_cache":
					if err := os.Remove(cachePath); err != nil {
						t.Fatal(err)
					}
				case "corrupted_cache":
					if err := os.WriteFile(cachePath, []byte("{corrupted json"), 0o600); err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = os.Remove(cachePath) })
				}

				// Restart server without any existing VM and confirm without compose_hash.
				r2 := New(r1.newEngine)
				r2.SetStateDir(dir)
				text, isErr := r2.handlers["deploy"](ctx, map[string]any{"confirmed": true})
				if !isErr {
					t.Fatalf("%s: post-restart create confirm succeeded, want confirmation_required: %s", mode, text)
				}
				ans := decode(t, text)
				if ans["status"] != "confirmation_required" || ans["target_changed_since_consent"] != true {
					t.Fatalf("%s: answer = %s, want confirmation_required target_changed_since_consent=true", mode, text)
				}
				if cloud.createCalls != 0 || cloud.fipCreates != 0 || cloud.addedRules != 0 || dep.connects != 0 || dep.uploads != 0 {
					t.Fatalf("%s: mutated resources after restart: create=%d fip=%d rules=%d connect=%d upload=%d",
						mode, cloud.createCalls, cloud.fipCreates, cloud.addedRules, dep.connects, dep.uploads)
				}
			})
		}
	})

	t.Run("second_confirm_of_create_after_takeDeployTarget_requires_new_preview", func(t *testing.T) {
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

		cloud := &createConfirmMCPCloud{progressCloud: progressCloud{id: "vm-created", fields: keyImageFields}}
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
				Probe:     noopToolsProbe,
				StateDir:  dir,
				SSHKeyPEM: []byte("fake-key"),
				SSHPubKey: "ssh-ed25519 AAAA",
				Printer:   output.NewWithWriter(io.Discard, output.ModeText, false),
				Timings:   engine.Timings{VMPollInterval: time.Millisecond, FIPPollInterval: time.Millisecond, SettleDelay: time.Millisecond, VerifyTimeout: time.Millisecond},
			}, nil
		}

		r := New(newEng)
		r.SetStateDir(dir)
		ctx := WithDeployScope(context.Background(), "stdio")

		// 1. Preview pure create (no existing VM, no compose_hash).
		prevText, prevErr := r.handlers["deploy"](ctx, map[string]any{})
		prevObj := decode(t, prevText)
		prevToken, _ := prevObj["preview_token"].(string)
		if !prevErr || prevObj["status"] != "confirmation_required" || prevToken == "" {
			t.Fatalf("create preview = %s (err=%t), want confirmation_required with preview_token", prevText, prevErr)
		}
		eng, err := newEng(nil)
		if err != nil {
			t.Fatal(err)
		}
		pinKey := r.deployPinKey(ctx, map[string]any{}, eng)
		if _, st := loadPersistedDeployPin(pinKey.stateDir, pinKey.diskKey()); st != deployPinDiskFound {
			t.Fatalf("disk pin status after preview = %v, want deployPinDiskFound", st)
		}

		// 2. First confirmed create with preview_token consumes both in-memory token and disk entry.
		okText, okErr := r.handlers["deploy"](ctx, map[string]any{"confirmed": true, "preview_token": prevToken})
		if okErr || decode(t, okText)["status"] != "ok" {
			t.Fatalf("first confirmed create = %s (err=%t), want ok", okText, okErr)
		}
		if cloud.createCalls != 1 {
			t.Fatalf("createCalls after first confirm = %d, want 1", cloud.createCalls)
		}
		if _, st := loadPersistedDeployPin(pinKey.stateDir, pinKey.diskKey()); st != deployPinDiskMissing {
			t.Fatalf("disk pin status after redeemDeployPreview = %v, want deployPinDiskMissing", st)
		}

		// Reset state so a second create would otherwise start another VM.
		if err := state.Write(state.DefaultPath(dir), &state.File{Version: state.CurrentVersion}); err != nil {
			t.Fatal(err)
		}

		// 3. Second confirm (both replaying prevToken and omitting it) must fail closed.
		dupText, dupErr := r.handlers["deploy"](ctx, map[string]any{"confirmed": true, "preview_token": prevToken})
		if !dupErr {
			t.Fatalf("second confirm of create succeeded without new preview: %s", dupText)
		}
		dupAns := decode(t, dupText)
		if dupAns["status"] != "confirmation_required" || dupAns["target_changed_since_consent"] != true {
			t.Fatalf("second confirm answer = %s, want confirmation_required target_changed_since_consent=true", dupText)
		}
		if cloud.createCalls != 1 {
			t.Fatalf("second confirm started another VM: createCalls=%d, want 1", cloud.createCalls)
		}

		// 4. Confirm on a fresh registry without a fresh preview also fails closed.
		r2 := New(newEng)
		r2.SetStateDir(dir)
		restartText, restartErr := r2.handlers["deploy"](ctx, map[string]any{"confirmed": true})
		if !restartErr {
			t.Fatalf("post-restart confirm succeeded without new preview: %s", restartText)
		}
		restartAns := decode(t, restartText)
		if restartAns["status"] != "confirmation_required" || restartAns["target_changed_since_consent"] != true {
			t.Fatalf("post-restart confirm answer = %s, want confirmation_required target_changed_since_consent=true", restartText)
		}
		if cloud.createCalls != 1 {
			t.Fatalf("post-restart confirm started another VM: createCalls=%d, want 1", cloud.createCalls)
		}
	})
}

type createConfirmMCPCloud struct {
	progressCloud
	createCalls int
	fipCreates  int
}

func (c *createConfirmMCPCloud) ListVMsInProject(context.Context, string) ([]*provision.VM, error) {
	return nil, nil
}
func (*createConfirmMCPCloud) ListDiskTypes(context.Context, string) ([]*provision.DiskType, error) {
	return []*provision.DiskType{{ID: "dt-ssd", Name: "SSD"}}, nil
}
func (c *createConfirmMCPCloud) CreateFloatingIP(_ context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	c.fipCreates++
	return &provision.FloatingIP{ID: "fip-created", Name: req.Name, IPAddress: "203.0.113.55", State: "available"}, nil
}
func (c *createConfirmMCPCloud) CreateVM(_ context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
	c.createCalls++
	return &provision.VM{ID: "vm-created", Name: req.Name, Status: "active", PublicIP: "203.0.113.55"}, nil
}
func (c *createConfirmMCPCloud) GetVM(_ context.Context, id string) (*provision.VM, error) {
	return &provision.VM{ID: id, Name: "evo-app", Status: "active", PublicIP: "203.0.113.55"}, nil
}
func (c *createConfirmMCPCloud) GetVMDetail(_ context.Context, id string) (*provision.VMDetail, error) {
	fipID := "fip-existing"
	if id == "vm-created" {
		fipID = "fip-created"
	}
	return &provision.VMDetail{ID: id, Name: "evo-app", State: "active", Interfaces: []provision.VMInterface{{
		ID: "iface-1", Primary: true, Type: "regular", State: "created",
		FloatingIP: &provision.IfaceFloatingIP{ID: fipID, IPAddress: "203.0.113.55"},
	}}}, nil
}
func (c *createConfirmMCPCloud) GetFloatingIP(_ context.Context, id string) (*provision.FloatingIP, error) {
	vmID := c.id
	if id == "fip-created" {
		vmID = "vm-created"
	}
	return &provision.FloatingIP{
		ID:        id,
		IPAddress: "203.0.113.55",
		State:     "in_use",
		VM:        json.RawMessage(fmt.Sprintf(`{"id":%q}`, vmID)),
	}, nil
}
func (c *createConfirmMCPCloud) ListSecurityGroups(context.Context, string) ([]*provision.SecurityGroup, error) {
	return []*provision.SecurityGroup{{ID: "sg-1", Name: "default"}}, nil
}
func (c *createConfirmMCPCloud) GetSecurityGroup(context.Context, string) (*provision.SecurityGroup, error) {
	return &provision.SecurityGroup{ID: "sg-1", Name: "default"}, nil
}
func (c *createConfirmMCPCloud) AddSecurityGroupRule(_ context.Context, _, _ string, r provision.SGRule) (*provision.SGRule, error) {
	r.ID = "rule-1"
	return &r, nil
}

type lateErrorCreatingCloud struct {
	progressCloud
	vm          *provision.VM
	fip         *provision.FloatingIP
	deletedVMs  []string
	deletedFIPs []string
	onDeleteVM  func(id string)
	onGetVM     func(ctx context.Context, id string) (*provision.VM, error)
}

func (c *lateErrorCreatingCloud) ListVMsInProject(context.Context, string) ([]*provision.VM, error) {
	if c.vm == nil {
		return nil, nil
	}
	cp := *c.vm
	return []*provision.VM{&cp}, nil
}
func (c *lateErrorCreatingCloud) GetVM(ctx context.Context, id string) (*provision.VM, error) {
	if c.onGetVM != nil {
		return c.onGetVM(ctx, id)
	}
	if c.vm == nil || c.vm.ID != id {
		return nil, clierrors.New(clierrors.CodeVMNotFound, "not found", "")
	}
	cp := *c.vm
	return &cp, nil
}
func (c *lateErrorCreatingCloud) DeleteVMInProject(_ context.Context, id, _ string) error {
	c.deletedVMs = append(c.deletedVMs, id)
	c.vm = nil
	if c.onDeleteVM != nil {
		c.onDeleteVM(id)
	}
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

// A late-discovered error_creating VM from a pending deployAttempt directs the
// user to addressed deletion by VM UUID (not untargeted destroy), untargeted
// destroy refuses cleanly instead of saying "No active deployment", and
// addressed destroy(vm_id=...) previews, deletes the VM, handles the held FIP
// (releasing when release_ip=true, keeping when release_ip=false), and clears
// the pending deployAttempt receipt.
func TestDestroy_LateErrorCreatingVM_AddressedCleanupAndFIP(t *testing.T) {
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

// Before sending DELETE for a late-discovered error_creating VM from a pending
// deploy attempt, destroy must checkpoint owner, project, attempt, VM UUID,
// FIP and release_ip under state.Lock. A retry in a new process after the VM
// has already disappeared from the cloud must finish closing that exact
// blocking attempt receipt (leaving unrelated attempts intact) and honor the
// originally checkpointed release_ip decision for both true and false.
func TestDestroy_LateErrorCreatingVM_CheckpointRetryInNewProcess(t *testing.T) {
	for _, releaseIP := range []bool{true, false} {
		name := "release_ip_true"
		if !releaseIP {
			name = "release_ip_false"
		}
		t.Run(name, func(t *testing.T) {
			const (
				vmID        = "00000000-0000-4000-8000-00000000e222"
				fipID       = "00000000-0000-4000-8000-00000000f222"
				marker      = "evo-vm-err-checkpoint"
				otherMarker = "evo-vm-unrelated-attempt"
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

			var checkpointSeenBeforeDelete bool
			run1Ctx, run1Cancel := context.WithCancel(context.Background())
			defer run1Cancel()

			cloud := &lateErrorCreatingCloud{
				progressCloud: progressCloud{id: vmID},
				vm: &provision.VM{
					ID:                  vmID,
					Name:                "evo-app",
					Status:              "error_creating",
					CreatedAt:           time.Now().Add(-time.Minute),
					CreationDescription: marker,
				},
				fip: &provision.FloatingIP{ID: fipID, IPAddress: "203.0.113.201", State: "available"},
			}
			cloud.onDeleteVM = func(id string) {
				// Verify the checkpoint was persisted to state.json BEFORE DELETE went out.
				sfNow, err := state.Read(state.DefaultPath(dir))
				if err == nil {
					if a, ok := sfNow.PendingEngineDeployAttemptByDestroyVM(id); ok &&
						a.Description == marker &&
						a.ProjectID == cfg.ProjectID &&
						a.FloatingIPID == fipID &&
						a.DestroyReleaseIP != nil &&
						*a.DestroyReleaseIP == releaseIP {
						checkpointSeenBeforeDelete = true
					}
				}
				// Simulate process interruption right after DELETE succeeded before cleanup finishes.
				run1Cancel()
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
			maker := state.NewMaker("", cfg.KeyID)
			sf.NoteEngineDeployAttempt(state.EngineDeployAttempt{
				ProjectID:    cfg.ProjectID,
				VMName:       "evo-app",
				Description:  marker,
				FloatingIPID: fipID,
				FloatingIP:   "203.0.113.201",
				ComposePath:  absCompose,
				StartedAt:    time.Now().Add(-2 * time.Minute),
			}, maker)
			sf.NoteEngineDeployAttempt(state.EngineDeployAttempt{
				ProjectID:   cfg.ProjectID,
				VMName:      "evo-other",
				Description: otherMarker,
				StartedAt:   time.Now().Add(-2 * time.Minute),
			}, maker)
			if err := state.Write(state.DefaultPath(dir), sf); err != nil {
				t.Fatal(err)
			}

			// Run 1: DELETE goes through, then cleanup is interrupted before WaitVMGone/FIP release.
			r1 := New(newEng)
			r1.SetStateDir(dir)
			_, _ = r1.handlers["destroy"](run1Ctx, map[string]any{"vm_id": vmID, "release_ip": releaseIP, "confirmed": true})
			if !checkpointSeenBeforeDelete {
				t.Fatal("checkpoint linking owner, project, attempt, VM UUID, FIP and release_ip was not persisted before DELETE")
			}
			if !slices.Equal(cloud.deletedVMs, []string{vmID}) {
				t.Fatalf("run 1 deletedVMs = %v, want [%s]", cloud.deletedVMs, vmID)
			}
			if len(cloud.deletedFIPs) != 0 {
				t.Fatalf("run 1 released FIPs despite interruption after DELETE: %v", cloud.deletedFIPs)
			}

			// Run 2 in a brand-new process (fresh Registry): VM is already gone from the cloud,
			// and caller omits release_ip — retry must honor the checkpointed release_ip choice
			// and close ONLY this blocking attempt receipt.
			cloud.onDeleteVM = nil
			r2 := New(newEng)
			r2.SetStateDir(dir)
			retryText, retryErr := r2.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
			if retryErr {
				t.Fatalf("new-process retry failed: %s", retryText)
			}
			if releaseIP {
				if !slices.Equal(cloud.deletedFIPs, []string{fipID}) {
					t.Fatalf("retry deletedFIPs = %v, want [%s] (honoring checkpointed release_ip=true)", cloud.deletedFIPs, fipID)
				}
			} else {
				if len(cloud.deletedFIPs) != 0 {
					t.Fatalf("retry deletedFIPs = %v, want none (honoring checkpointed release_ip=false)", cloud.deletedFIPs)
				}
			}
			sfAfter, err := state.Read(state.DefaultPath(dir))
			if err != nil {
				t.Fatal(err)
			}
			left := sfAfter.AllPendingEngineDeployAttempts()
			if len(left) != 1 || left[0].Description != otherMarker {
				t.Fatalf("remaining deploy attempts = %+v, want only unrelated attempt %q", left, otherMarker)
			}
		})
	}
}

// When provision encounters HTTP 500 or a dropped connection with an empty VM
// list, DELETE is never called and the answer must distinguish intentionally
// retained BootFIP (floating_ip_retained=true, floating_ip_status="retained",
// no floating_ip_release_unconfirmed) in both EN and RU.
func TestProvision_RetainedBootFIPStatus_ENAndRU(t *testing.T) {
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
					fip:       &provision.FloatingIP{ID: "fip-retained-boot", IPAddress: "203.0.113.155", State: "available"},
					listFn: func(provision.CreateVMRequest) ([]*provision.VM, error) {
						return nil, nil
					},
				}
				r, _ := fastRegistry(t, cloud, provisionCfg)
				text, isErr := withTestApproval(r.handlers["provision"])(context.Background(), map[string]any{
					"name":           "web",
					"image_metadata": map[string]any{"linux_password": "Secret-Boot-Test!"},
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
				if m["floating_ip_id"] != "fip-retained-boot" || m["floating_ip"] != "203.0.113.155" {
					t.Errorf("FIP fields = (%v, %v), want (fip-retained-boot, 203.0.113.155): %s", m["floating_ip_id"], m["floating_ip"], text)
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

// An untyped error containing "quota" with no HTTP 4xx status must not trigger
// BootFIP release in provision (0 DELETE, floating_ip_retained=true).
func TestProvision_UntypedQuotaError_RetainsBootFIP(t *testing.T) {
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
	text, isErr := withTestApproval(r.handlers["provision"])(context.Background(), map[string]any{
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

// Two competing destroy plans for the same pending deploy attempt with
// incompatible release_ip choices (keep vs release): once the first plan
// checkpoints release_ip=false under state.Lock, the stale competing plan with
// release_ip=true must refuse before DELETE/FIP release, return a fresh
// confirmation_required preview reflecting the checkpointed keep decision, and
// make 0 FIP deletions.
func TestDestroy_CompetingPlansIncompatibleReleaseIP_ReturnsFreshPreviewZeroFIPDeletes(t *testing.T) {
	const (
		vmID   = "00000000-0000-4000-8000-00000000e333"
		fipID  = "00000000-0000-4000-8000-00000000f333"
		marker = "evo-vm-competing-release"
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
		fip: &provision.FloatingIP{ID: fipID, IPAddress: "203.0.113.203", State: "available"},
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
	maker := state.NewMaker("", cfg.KeyID)
	sf.NoteEngineDeployAttempt(state.EngineDeployAttempt{
		ProjectID:    cfg.ProjectID,
		VMName:       "evo-app",
		Description:  marker,
		FloatingIPID: fipID,
		FloatingIP:   "203.0.113.203",
		ComposePath:  absCompose,
		StartedAt:    time.Now().Add(-2 * time.Minute),
	}, maker)
	if err := state.Write(state.DefaultPath(dir), sf); err != nil {
		t.Fatal(err)
	}

	r := New(newEng)
	r.SetStateDir(dir)

	// Both plans are created concurrently before either executes.
	planKeep, err := r.planDestroyTargeted(context.Background(), map[string]any{"vm_id": vmID, "release_ip": false}, vmID, "")
	if err != nil || planKeep.Execute == nil {
		t.Fatalf("planKeep = (%+v, %v)", planKeep, err)
	}
	planRelease, err := r.planDestroyTargeted(context.Background(), map[string]any{"vm_id": vmID, "release_ip": true}, vmID, "")
	if err != nil || planRelease.Execute == nil {
		t.Fatalf("planRelease = (%+v, %v)", planRelease, err)
	}

	// Plan 1 checkpoints release_ip=false under state.Lock and stops right after
	// DELETE (leaving the checkpointed keep decision in state.json).
	run1Ctx, run1Cancel := context.WithCancel(context.Background())
	defer run1Cancel()
	cloud.onDeleteVM = func(string) { run1Cancel() }
	_, _ = planKeep.Execute(run1Ctx)
	cloud.onDeleteVM = nil

	// Stale Plan 2 (release_ip=true) executes: must detect the incompatible
	// checkpointed keep decision under state.Lock, return a fresh preview with
	// release_ip=false, and perform 0 FIP deletions.
	staleText, staleErr := planRelease.Execute(context.Background())
	if !staleErr {
		t.Fatalf("stale release_ip=true plan succeeded despite checkpointed keep: %s", staleText)
	}
	stale := decode(t, staleText)
	if stale["status"] != "confirmation_required" || stale["target_changed_since_consent"] != true {
		t.Fatalf("stale plan answer = %s, want confirmation_required target_changed_since_consent=true", staleText)
	}
	if len(cloud.deletedFIPs) != 0 {
		t.Fatalf("stale release_ip=true plan deleted FIPs %v, want 0", cloud.deletedFIPs)
	}
	if len(cloud.deletedVMs) != 1 {
		t.Fatalf("deletedVMs = %v, want only plan 1's single DELETE", cloud.deletedVMs)
	}
}

// H3 additional regressions:
//   - unreadable Compose file on update preview must fail (never emit an empty-hash preview);
//   - changing planned VM name (ProjectName) between create preview and confirm
//     must return confirmation_required with 0 VM/FIP creates;
//   - filesystem failure removing or writing the deploy preview disk cache must
//     fail closed with 0 writes, 0 SSH, 0 uploads.
func TestMCPDeploy_PreviewHashNameAndCacheFSErrors(t *testing.T) {
	t.Run("unreadable_compose_on_update_preview_refuses_no_empty_hash", func(t *testing.T) {
		dir := t.TempDir()
		missingCompose := filepath.Join(dir, "missing-compose.yml")
		cfg := provisionCfg
		cfg.ProjectName = "app"
		cfg.ComposeFile = missingCompose
		cfg.ImageID = "img-1"
		cfg.Region = faultZone
		now := time.Now().Add(-time.Minute)
		sf := &state.File{
			Version: state.CurrentVersion,
			Deployments: []state.DeploymentRecord{{
				ID:           "vm-u1",
				VMID:         "vm-u1",
				VMName:       "evo-app",
				VMIP:         "203.0.113.71",
				FloatingIPID: "fip-u1",
				ProjectID:    cfg.ProjectID,
				Region:       cfg.Region,
				SSHUser:      "ubuntu",
				ComposePath:  missingCompose,
				Status:       "running",
				CreatedAt:    now,
				UpdatedAt:    now,
			}},
		}
		if err := state.Write(state.DefaultPath(dir), sf); err != nil {
			t.Fatal(err)
		}
		cloud := &late408MCPCloud{
			vm:  &provision.VM{ID: "vm-u1", Name: "evo-app", Status: "active", PublicIP: "203.0.113.71"},
			fip: &provision.FloatingIP{ID: "fip-u1", IPAddress: "203.0.113.71", State: "in_use", VM: json.RawMessage(`{"id":"vm-u1"}`)},
		}
		r := New(func(map[string]any) (*engine.Engine, error) {
			return &engine.Engine{
				Config:   cfg,
				Auth:     staticToken{},
				Cloud:    cloud,
				Deployer: &noopToolsDeployer{},
				Probe:    noopToolsProbe,
				StateDir: dir,
				Printer:  output.NewWithWriter(io.Discard, output.ModeText, false),
			}, nil
		})
		r.SetStateDir(dir)
		ctx := WithDeployScope(context.Background(), "stdio")

		text, isErr := r.handlers["deploy"](ctx, map[string]any{})
		if !isErr {
			t.Fatalf("update preview with unreadable compose succeeded: %s", text)
		}
		ans := decode(t, text)
		if ans["status"] == "confirmation_required" || ans["preview_token"] != nil {
			t.Fatalf("unreadable compose produced confirmation preview: %s", text)
		}
	})

	t.Run("changed_planned_vm_name_between_create_preview_and_confirm_reprompts", func(t *testing.T) {
		dir := t.TempDir()
		composeFile := filepath.Join(dir, "docker-compose.yml")
		if err := os.WriteFile(composeFile, []byte("services:\n  web:\n    image: nginx:alpine\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		projectName := "app-one"
		cfg := provisionCfg
		cfg.ComposeFile = composeFile
		cfg.ImageID = "img-1"
		cfg.Region = faultZone
		cloud := &createConfirmMCPCloud{progressCloud: progressCloud{id: "vm-name-test", fields: keyImageFields}}
		dep := &noopToolsDeployer{}
		r := New(func(map[string]any) (*engine.Engine, error) {
			c := cfg
			c.ProjectName = projectName
			return &engine.Engine{
				Config:    c,
				Auth:      staticToken{},
				Cloud:     cloud,
				Deployer:  dep,
				Probe:     noopToolsProbe,
				StateDir:  dir,
				SSHKeyPEM: []byte("fake-key"),
				SSHPubKey: "ssh-ed25519 AAAA",
				Printer:   output.NewWithWriter(io.Discard, output.ModeText, false),
				Timings:   engine.Timings{VMPollInterval: time.Millisecond, FIPPollInterval: time.Millisecond, SettleDelay: time.Millisecond, VerifyTimeout: time.Millisecond},
			}, nil
		})
		r.SetStateDir(dir)
		ctx := WithDeployScope(context.Background(), "stdio")

		prevText, prevErr := r.handlers["deploy"](ctx, map[string]any{})
		prevObj := decode(t, prevText)
		tok, _ := prevObj["preview_token"].(string)
		if !prevErr || prevObj["status"] != "confirmation_required" || tok == "" {
			t.Fatalf("create preview = %s (err=%t)", prevText, prevErr)
		}

		// Project name changes before confirm -> planned VM name changes evo-app-one -> evo-app-two.
		projectName = "app-two"
		staleText, staleErr := r.handlers["deploy"](ctx, map[string]any{"confirmed": true, "preview_token": tok})
		if !staleErr {
			t.Fatalf("create confirm with changed planned VM name succeeded: %s", staleText)
		}
		stale := decode(t, staleText)
		if stale["status"] != "confirmation_required" || stale["target_changed_since_consent"] != true {
			t.Fatalf("changed VM name answer = %s, want confirmation_required target_changed_since_consent=true", staleText)
		}
		if cloud.createCalls != 0 {
			t.Fatalf("changed planned VM name created %d VMs, want 0", cloud.createCalls)
		}
	})

	t.Run("cache_fs_error_on_save_and_delete_fails_closed", func(t *testing.T) {
		dir := t.TempDir()
		composeFile := filepath.Join(dir, "docker-compose.yml")
		if err := os.WriteFile(composeFile, []byte("services:\n  web:\n    image: nginx:alpine\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg := provisionCfg
		cfg.ProjectName = "app"
		cfg.ComposeFile = composeFile
		cfg.ImageID = "img-1"
		cfg.Region = faultZone
		cloud := &createConfirmMCPCloud{progressCloud: progressCloud{id: "vm-cache-fs", fields: keyImageFields}}
		dep := &noopToolsDeployer{}
		r := New(func(map[string]any) (*engine.Engine, error) {
			return &engine.Engine{
				Config:    cfg,
				Auth:      staticToken{},
				Cloud:     cloud,
				Deployer:  dep,
				Probe:     noopToolsProbe,
				StateDir:  dir,
				SSHKeyPEM: []byte("fake-key"),
				SSHPubKey: "ssh-ed25519 AAAA",
				Printer:   output.NewWithWriter(io.Discard, output.ModeText, false),
				Timings:   engine.Timings{VMPollInterval: time.Millisecond, FIPPollInterval: time.Millisecond, SettleDelay: time.Millisecond, VerifyTimeout: time.Millisecond},
			}, nil
		})
		r.SetStateDir(dir)
		ctx := WithDeployScope(context.Background(), "stdio")

		// 1. Preview succeeds and creates cache file.
		prevText, prevErr := r.handlers["deploy"](ctx, map[string]any{})
		prevObj := decode(t, prevText)
		tok, _ := prevObj["preview_token"].(string)
		if !prevErr || prevObj["status"] != "confirmation_required" || tok == "" {
			t.Fatalf("preview = %s (err=%t)", prevText, prevErr)
		}

		// Replace the cache file with a non-empty directory so both os.Remove
		// and atomic overwrite fail deterministically on Unix and Windows.
		cacheDir, cacheName, corrupt := deployPinDiskLocation(dir)
		if corrupt || cacheDir == "" || cacheName == "" {
			t.Fatalf("unexpected cache location: %q %q %t", cacheDir, cacheName, corrupt)
		}
		cachePath := filepath.Join(cacheDir, cacheName)
		if err := os.Remove(cachePath); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(cachePath, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cachePath, "blocker"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(cachePath) })

		// 2. Confirmed deploy fails closed when cache deletion fails: 0 creates.
		errText, isErr := r.handlers["deploy"](ctx, map[string]any{"confirmed": true, "preview_token": tok})
		if !isErr || decode(t, errText)["reason"] != "CONFIG_INVALID" {
			t.Fatalf("confirm with cache remove failure = %s (err=%t), want CONFIG_INVALID", errText, isErr)
		}
		if cloud.createCalls != 0 {
			t.Fatalf("confirm created %d VMs despite cache delete FS error, want 0", cloud.createCalls)
		}

		// 3. New preview also fails closed when cache write fails.
		saveErrText, saveErr := r.handlers["deploy"](ctx, map[string]any{})
		if !saveErr || decode(t, saveErrText)["reason"] != "CONFIG_INVALID" {
			t.Fatalf("preview with cache write failure = %s (err=%t), want CONFIG_INVALID", saveErrText, saveErr)
		}
	})
}

// MEDIUM M3: through the public destroy handler, an explicit release_ip that
// contradicts an already-checkpointed DestroyReleaseIP (in either polarity:
// saved=true vs explicit=false, or saved=false vs explicit=true) must NOT be
// overwritten before the locked check; it must return a fresh preview with
// target_changed_since_consent=true and 0 VM/FIP DELETEs, while an omitted
// release_ip preserves the checkpointed decision on retry.
func TestDestroy_PublicHandler_ExplicitReleaseIPConflictBothPolaritiesAndOmittedRetry(t *testing.T) {
	const vmID = "00000000-0000-4000-8000-00000000e301"
	const fipID = "00000000-0000-4000-8000-00000000f301"
	const marker = "evo-vm-public-m3-conflict"

	setupWorld := func(t *testing.T, savedRelease bool, vmAlreadyGone bool) (*Registry, *lateErrorCreatingCloud) {
		t.Helper()
		dir := t.TempDir()
		composeFile := filepath.Join(dir, "docker-compose.yml")
		if err := os.WriteFile(composeFile, []byte("services:\n  web:\n    image: nginx:alpine\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		absCompose, err := filepath.Abs(composeFile)
		if err != nil {
			t.Fatal(err)
		}
		cfg := provisionCfg
		cfg.ProjectName = "app"
		cfg.ComposeFile = composeFile
		cfg.Region = faultZone
		cloud := &lateErrorCreatingCloud{
			vm: &provision.VM{
				ID:                  vmID,
				Name:                "evo-app",
				Status:              "error_creating",
				PublicIP:            "203.0.113.220",
				CreationDescription: marker,
			},
			fip: &provision.FloatingIP{
				ID:        fipID,
				IPAddress: "203.0.113.220",
				State:     "available",
			},
		}
		if vmAlreadyGone {
			cloud.vm = nil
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
		maker := state.NewMaker("", cfg.KeyID)
		sf.NoteEngineDeployAttempt(state.EngineDeployAttempt{
			ProjectID:    cfg.ProjectID,
			VMName:       "evo-app",
			Description:  marker,
			FloatingIPID: fipID,
			FloatingIP:   "203.0.113.220",
			ComposePath:  absCompose,
			StartedAt:    time.Now().Add(-2 * time.Minute),
		}, maker)
		if !sf.CheckpointEngineDeployAttemptDestroy(marker, vmID, savedRelease) {
			t.Fatal("failed to checkpoint DestroyReleaseIP")
		}
		if err := state.Write(state.DefaultPath(dir), sf); err != nil {
			t.Fatal(err)
		}
		r := New(newEng)
		r.SetStateDir(dir)
		return r, cloud
	}

	t.Run("saved_release_true_explicit_false_refuses_before_delete", func(t *testing.T) {
		r, cloud := setupWorld(t, true, false)
		text, isErr := r.handlers["destroy"](context.Background(), map[string]any{
			"vm_id":      vmID,
			"release_ip": false,
			"confirmed":  true,
		})
		if !isErr {
			t.Fatalf("explicit release_ip=false over saved release=true succeeded: %s", text)
		}
		ans := decode(t, text)
		if ans["status"] != "confirmation_required" || ans["target_changed_since_consent"] != true {
			t.Fatalf("answer = %s, want confirmation_required target_changed_since_consent=true", text)
		}
		if len(cloud.deletedVMs) != 0 || len(cloud.deletedFIPs) != 0 {
			t.Fatalf("conflict sent DELETEs: vms=%v fips=%v, want 0/0", cloud.deletedVMs, cloud.deletedFIPs)
		}
	})

	t.Run("saved_release_false_explicit_true_refuses_before_delete", func(t *testing.T) {
		r, cloud := setupWorld(t, false, false)
		text, isErr := r.handlers["destroy"](context.Background(), map[string]any{
			"vm_id":      vmID,
			"release_ip": true,
			"confirmed":  true,
		})
		if !isErr {
			t.Fatalf("explicit release_ip=true over saved release=false succeeded: %s", text)
		}
		ans := decode(t, text)
		if ans["status"] != "confirmation_required" || ans["target_changed_since_consent"] != true {
			t.Fatalf("answer = %s, want confirmation_required target_changed_since_consent=true", text)
		}
		if len(cloud.deletedVMs) != 0 || len(cloud.deletedFIPs) != 0 {
			t.Fatalf("conflict sent DELETEs: vms=%v fips=%v, want 0/0", cloud.deletedVMs, cloud.deletedFIPs)
		}
	})

	t.Run("omitted_release_ip_honors_saved_keep_and_saved_release", func(t *testing.T) {
		for _, saved := range []bool{false, true} {
			r, cloud := setupWorld(t, saved, true)
			text, isErr := r.handlers["destroy"](context.Background(), map[string]any{
				"vm_id":     vmID,
				"confirmed": true,
			})
			if isErr {
				t.Fatalf("saved=%t omitted release_ip retry failed: %s", saved, text)
			}
			wantFIPDeletes := 0
			if saved {
				wantFIPDeletes = 1
			}
			if len(cloud.deletedFIPs) != wantFIPDeletes {
				t.Fatalf("saved=%t deletedFIPs=%v, want %d", saved, cloud.deletedFIPs, wantFIPDeletes)
			}
		}
	})
}

// D138: direct MCP destroy with confirmed=true by name without vm_id must be
// refused with USAGE for an existing VM (0 DELETEs), return already_deleted
// for a missing VM without --allow-project, and NOT_FOUND with --allow-project.
func TestD138_MCPDestroyConfirmedByNameWithoutVMIDRefused(t *testing.T) {
	const vmID = "00000000-0000-4000-8000-00000000d138"
	newWorld := func(t *testing.T, hasVM bool, projectBound bool) (*Registry, *lateErrorCreatingCloud) {
		t.Helper()
		dir := t.TempDir()
		cfg := provisionCfg
		cfg.Region = faultZone
		cloud := &lateErrorCreatingCloud{}
		if hasVM {
			cloud.vm = &provision.VM{ID: vmID, Name: "web-d138", Status: "active"}
		}
		r := New(func(map[string]any) (*engine.Engine, error) {
			return &engine.Engine{
				Config:   cfg,
				Auth:     staticToken{},
				Cloud:    cloud,
				StateDir: dir,
				Printer:  output.NewWithWriter(io.Discard, output.ModeText, false),
			}, nil
		})
		r.SetStateDir(dir)
		if projectBound {
			r.SetProjectPolicy(projectscope.New([]string{cfg.ProjectID}))
		}
		return r, cloud
	}

	t.Run("existing_vm_by_name_refused_with_USAGE_zero_deletes", func(t *testing.T) {
		r, cloud := newWorld(t, true, false)
		ctx := WithRequireDestroyUUID(context.Background())
		text, isErr := r.handlers["destroy"](ctx, map[string]any{"name": "web-d138", "confirmed": true})
		if !isErr || decode(t, text)["reason"] != "USAGE" {
			t.Fatalf("D138 existing VM by name = %s (err=%t), want USAGE", text, isErr)
		}
		if len(cloud.deletedVMs) != 0 || len(cloud.deletedFIPs) != 0 {
			t.Fatalf("D138 sent DELETEs: vms=%v fips=%v", cloud.deletedVMs, cloud.deletedFIPs)
		}
	})

	t.Run("missing_vm_by_name_already_deleted_or_NOT_FOUND_when_bound", func(t *testing.T) {
		rOpen, cloudOpen := newWorld(t, false, false)
		ctx := WithRequireDestroyUUID(context.Background())
		openText, openErr := rOpen.handlers["destroy"](ctx, map[string]any{"name": "web-d138", "confirmed": true})
		if openErr || decode(t, openText)["status"] != "already_deleted" {
			t.Fatalf("D138 missing VM (unbounded) = %s (err=%t), want already_deleted", openText, openErr)
		}
		if len(cloudOpen.deletedVMs) != 0 {
			t.Fatalf("D138 unbounded missing VM sent DELETE: %v", cloudOpen.deletedVMs)
		}

		rBound, cloudBound := newWorld(t, false, true)
		boundText, boundErr := rBound.handlers["destroy"](ctx, map[string]any{"name": "web-d138", "confirmed": true})
		if !boundErr || decode(t, boundText)["reason"] != "NOT_FOUND" {
			t.Fatalf("D138 missing VM (bound) = %s (err=%t), want NOT_FOUND", boundText, boundErr)
		}
		if len(cloudBound.deletedVMs) != 0 {
			t.Fatalf("D138 bound missing VM sent DELETE: %v", cloudBound.deletedVMs)
		}
	})
}

// When both the deploy target (e.g. compose file or planned VM name) and the
// floating IP choice change between preview and confirm, MCP deploy must
// preserve target_changed_since_consent=true, warning, refreshed preview, and
// a fresh 32-hex preview_token with 0 paid writes.
func TestMCPDeploy_TargetAndFIPChangedSimultaneouslyKeepsTargetChangedFlag(t *testing.T) {
	dir := t.TempDir()
	composeFile := filepath.Join(dir, "docker-compose.yml")
	if err := os.WriteFile(composeFile, []byte("services:\n  web:\n    image: nginx:1.25\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	projectName := "combo-one"
	cfg := provisionCfg
	cfg.ComposeFile = composeFile
	cfg.ImageID = "img-1"
	cfg.Region = faultZone
	base := &faultCloud{}
	r := New(func(map[string]any) (*engine.Engine, error) {
		c := cfg
		c.ProjectName = projectName
		return &engine.Engine{
			Config:    c,
			Auth:      staticToken{},
			Cloud:     base,
			Deployer:  &noopToolsDeployer{},
			Probe:     noopToolsProbe,
			StateDir:  dir,
			SSHKeyPEM: []byte("fake-key"),
			SSHPubKey: "ssh-ed25519 AAAA",
			Printer:   output.NewWithWriter(io.Discard, output.ModeText, false),
			Timings:   engine.Timings{VMPollInterval: time.Millisecond, FIPPollInterval: time.Millisecond, SettleDelay: time.Millisecond, VerifyTimeout: time.Millisecond},
		}, nil
	})
	r.SetStateDir(dir)
	ctx := WithDeployScope(context.Background(), "stdio")

	prevText, prevErr := r.handlers["deploy"](ctx, map[string]any{})
	prevObj := decode(t, prevText)
	tok1, _ := prevObj["preview_token"].(string)
	if !prevErr || prevObj["status"] != "confirmation_required" || !isHexDeployToken(tok1) {
		t.Fatalf("preview = %s (err=%t)", prevText, prevErr)
	}

	// Change both target (project name + compose) AND occupy the base FIP name.
	projectName = "combo-two"
	if err := os.WriteFile(composeFile, []byte("services:\n  web:\n    image: nginx:1.27\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	base.mu.Lock()
	base.fips = append(base.fips, faultFIP{
		ID:    "fip-occupied",
		Name:  provision.DefaultBootFIPName("evo-combo-two"),
		IP:    "203.0.113.88",
		State: "in_use",
		VMID:  "vm-other",
	})
	base.mu.Unlock()

	staleText, staleErr := r.handlers["deploy"](ctx, map[string]any{"confirmed": true, "preview_token": tok1})
	stale := decode(t, staleText)
	tok2, _ := stale["preview_token"].(string)
	if !staleErr || stale["status"] != "confirmation_required" || stale["target_changed_since_consent"] != true {
		t.Fatalf("simultaneous target+FIP change answer = %s (err=%t), want confirmation_required target_changed_since_consent=true", staleText, staleErr)
	}
	if warning, _ := stale["warning"].(string); warning == "" {
		t.Fatalf("expected non-empty warning: %s", staleText)
	}
	if !isHexDeployToken(tok2) || tok2 == tok1 {
		t.Fatalf("expected fresh 32-hex preview_token != %q, got %q (%s)", tok1, tok2, staleText)
	}
	for _, call := range base.callLog() {
		if call == "CreateVM" || call == "CreateFloatingIP" {
			t.Fatalf("simultaneous target+FIP change issued write %q (calls=%v)", call, base.callLog())
		}
	}
}

type recoveryFIPDriftCloud struct {
	*faultCloud
	hookMu          sync.Mutex
	listFIPCalls    int
	getFIPCalls     int
	onListFIPs      func(call int)
	onListFIPsErr   func(call int) error
	onGetFIP        func(call int)
	onGetFIPErr     func(call int) error
	createdFIPNames []string
}

func (c *recoveryFIPDriftCloud) GetFloatingIP(ctx context.Context, id string) (*provision.FloatingIP, error) {
	c.hookMu.Lock()
	c.getFIPCalls++
	call := c.getFIPCalls
	fn := c.onGetFIP
	errFn := c.onGetFIPErr
	c.hookMu.Unlock()
	if fn != nil {
		fn(call)
	}
	if errFn != nil {
		if err := errFn(call); err != nil {
			return nil, err
		}
	}
	return c.faultCloud.GetFloatingIP(ctx, id)
}

func (c *recoveryFIPDriftCloud) ListFloatingIPs(ctx context.Context, projectID string) ([]*provision.FloatingIP, error) {
	c.hookMu.Lock()
	c.listFIPCalls++
	call := c.listFIPCalls
	fn := c.onListFIPs
	errFn := c.onListFIPsErr
	c.hookMu.Unlock()
	if fn != nil {
		fn(call)
	}
	if errFn != nil {
		if err := errFn(call); err != nil {
			return nil, err
		}
	}
	return c.faultCloud.ListFloatingIPs(ctx, projectID)
}

func (c *recoveryFIPDriftCloud) CreateFloatingIP(ctx context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	c.hookMu.Lock()
	c.createdFIPNames = append(c.createdFIPNames, req.Name)
	c.hookMu.Unlock()
	return c.faultCloud.CreateFloatingIP(ctx, req)
}

func (c *recoveryFIPDriftCloud) recordedFIPNames() []string {
	c.hookMu.Lock()
	defer c.hookMu.Unlock()
	return slices.Clone(c.createdFIPNames)
}

func (c *recoveryFIPDriftCloud) createCallCounts() (vms, fips int) {
	for _, op := range c.callLog() {
		switch op {
		case "CreateVM":
			vms++
		case "CreateFloatingIP":
			fips++
		}
	}
	return vms, fips
}

func (c *recoveryFIPDriftCloud) mutatingCallCount() int {
	n := 0
	for _, op := range c.callLog() {
		switch op {
		case "CreateVM", "CreateFloatingIP", "AttachFloatingIP", "DeleteVM", "DeleteFloatingIP", "AddSecurityGroupRule", "DeleteSecurityGroupRule":
			n++
		}
	}
	return n
}

// Recovering a pending deploy attempt whose reconciled VM still needs a
// floating IP must preserve floating IP consent verification across all 5 cases:
//  1. FIP changed between preview and confirm -> confirmation_required, new 32-hex token, 0 writes.
//  2. FIP unchanged -> proceeds with the approved choice.
//  3. Target and FIP changed simultaneously -> target_changed_since_consent=true, 0 writes.
//  4. FIP changed right before POST (after preview pre-check) -> refuses before POST with updated preview.
//  5. Re-confirming the updated preview uses the approved fallback FIP name.
func TestMCPDeploy_PendingRecoveryFIPConsent(t *testing.T) {
	const (
		vmID   = "00000000-0000-4000-8000-00000000f101"
		marker = "evo-vm-rec-fip-consent"
	)
	baseFIP := "fip-" + vmID
	nextFIP := provision.NextFIPName(baseFIP, 1)

	type world struct {
		r           *Registry
		cloud       *recoveryFIPDriftCloud
		dep         *countingDeployer
		dir         string
		composeFile string
	}
	newWorld := func(t *testing.T) world {
		t.Helper()
		dir := t.TempDir()
		composeFile := filepath.Join(dir, "docker-compose.yml")
		if err := os.WriteFile(composeFile, []byte("services:\n  web:\n    image: nginx:1.25\n    ports:\n      - \"8080:80\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		absCompose, err := filepath.Abs(composeFile)
		if err != nil {
			t.Fatal(err)
		}
		base := &faultCloud{}
		base.mu.Lock()
		base.vms = append(base.vms, faultVM{
			ID:          vmID,
			Name:        "evo-rec-fip",
			Description: marker,
			Status:      "active",
			CreatedAt:   time.Now().Add(-time.Minute),
		})
		base.mu.Unlock()
		cloud := &recoveryFIPDriftCloud{faultCloud: base}
		dep := &countingDeployer{}

		cfg := provisionCfg
		cfg.ProjectID = faultProject
		cfg.ProjectName = "rec-fip"
		cfg.ComposeFile = composeFile
		cfg.ImageID = faultImage
		cfg.Region = faultZone

		sf := &state.File{Version: state.CurrentVersion}
		sf.NoteEngineDeployAttempt(state.EngineDeployAttempt{
			ProjectID:         faultProject,
			VMName:            "evo-rec-fip",
			Description:       marker,
			SSHUser:           "ubuntu",
			Region:            faultZone,
			SecurityGroupID:   faultSG,
			SecurityGroupName: "default",
			ComposePath:       absCompose,
			StartedAt:         time.Now().Add(-2 * time.Minute),
		}, state.NewMaker("", cfg.KeyID))
		if err := state.Write(state.DefaultPath(dir), sf); err != nil {
			t.Fatal(err)
		}

		r := New(func(map[string]any) (*engine.Engine, error) {
			return &engine.Engine{
				Config:    cfg,
				Auth:      staticToken{},
				Cloud:     cloud,
				Deployer:  dep,
				Probe:     noopToolsProbe,
				StateDir:  dir,
				SSHKeyPEM: []byte("fake-key"),
				SSHPubKey: "ssh-ed25519 AAAA",
				Printer:   output.NewWithWriter(io.Discard, output.ModeText, false),
				Timings:   engine.Timings{VMPollInterval: time.Millisecond, FIPPollInterval: time.Millisecond, SettleDelay: time.Millisecond, VerifyTimeout: time.Millisecond},
			}, nil
		})
		r.SetStateDir(dir)
		return world{r: r, cloud: cloud, dep: dep, dir: dir, composeFile: composeFile}
	}

	occupyBaseFIP := func(c *recoveryFIPDriftCloud) {
		c.faultCloud.mu.Lock()
		c.faultCloud.fips = append(c.faultCloud.fips, faultFIP{
			ID:    "fip-occupied-base",
			Name:  baseFIP,
			IP:    "203.0.113.210",
			State: "in_use",
			VMID:  "vm-unrelated",
		})
		c.faultCloud.mu.Unlock()
	}

	assertPreview := func(t *testing.T, text string, isErr bool, wantFIP string) (map[string]any, string) {
		t.Helper()
		obj := decode(t, text)
		tok, _ := obj["preview_token"].(string)
		if !isErr || obj["status"] != "confirmation_required" || obj["update"] != true || !isHexDeployToken(tok) {
			t.Fatalf("preview = %s (err=%t), want confirmation_required update=true with 32-hex token", text, isErr)
		}
		if got, _ := obj["floating_ip_name"].(string); got != wantFIP {
			t.Fatalf("floating_ip_name = %q, want %q (%s)", got, wantFIP, text)
		}
		return obj, tok
	}

	t.Run("recovery_fip_changed_then_reconfirm_uses_approved_fip", func(t *testing.T) {
		w := newWorld(t)
		ctx := WithDeployScope(context.Background(), "stdio")

		prev1Text, prev1Err := w.r.handlers["deploy"](ctx, map[string]any{})
		_, tok1 := assertPreview(t, prev1Text, prev1Err, baseFIP)

		occupyBaseFIP(w.cloud)

		// Case 1: recovery where FIP changed between preview and confirm -> confirmation_required, new token, 0 creates.
		driftText, driftErr := w.r.handlers["deploy"](ctx, map[string]any{"confirmed": true, "preview_token": tok1})
		driftObj, tok2 := assertPreview(t, driftText, driftErr, nextFIP)
		if tok2 == tok1 {
			t.Fatalf("expected fresh token != %q, got %q", tok1, tok2)
		}
		if warn, _ := driftObj["warning"].(string); warn == "" {
			t.Fatalf("expected non-empty FIP change warning: %s", driftText)
		}
		if vms, fips := w.cloud.createCallCounts(); vms != 0 || fips != 0 || w.dep.uploads.Load() != 0 {
			t.Fatalf("FIP drift during recovery performed writes: vms=%d fips=%d uploads=%d", vms, fips, w.dep.uploads.Load())
		}

		// Case 5 (after pre-check drift): re-confirming the updated preview uses nextFIP.
		okText, okErr := w.r.handlers["deploy"](ctx, map[string]any{"confirmed": true, "preview_token": tok2})
		if okErr || decode(t, okText)["status"] != "ok" {
			t.Fatalf("re-confirm after FIP drift failed: %s (err=%t)", okText, okErr)
		}
		if vms, fips := w.cloud.createCallCounts(); vms != 0 || fips != 1 || w.dep.uploads.Load() != 1 {
			t.Fatalf("re-confirm counts = (vms=%d, fips=%d, uploads=%d), want (0, 1, 1)", vms, fips, w.dep.uploads.Load())
		}
		if names := w.cloud.recordedFIPNames(); !slices.Equal(names, []string{nextFIP}) {
			t.Fatalf("created FIP names = %v, want [%q]", names, nextFIP)
		}
	})

	t.Run("recovery_fip_unchanged_proceeds", func(t *testing.T) {
		w := newWorld(t)
		ctx := WithDeployScope(context.Background(), "stdio")

		prevText, prevErr := w.r.handlers["deploy"](ctx, map[string]any{})
		_, tok1 := assertPreview(t, prevText, prevErr, baseFIP)

		// Case 2: recovery with unchanged FIP proceeds with approved choice.
		okText, okErr := w.r.handlers["deploy"](ctx, map[string]any{"confirmed": true, "preview_token": tok1})
		if okErr || decode(t, okText)["status"] != "ok" {
			t.Fatalf("recovery confirm with unchanged FIP failed: %s (err=%t)", okText, okErr)
		}
		if vms, fips := w.cloud.createCallCounts(); vms != 0 || fips != 1 || w.dep.uploads.Load() != 1 {
			t.Fatalf("unchanged recovery counts = (vms=%d, fips=%d, uploads=%d), want (0, 1, 1)", vms, fips, w.dep.uploads.Load())
		}
		if names := w.cloud.recordedFIPNames(); !slices.Equal(names, []string{baseFIP}) {
			t.Fatalf("created FIP names = %v, want [%q]", names, baseFIP)
		}
	})

	t.Run("recovery_target_and_fip_changed_simultaneously_keeps_target_changed_flag", func(t *testing.T) {
		w := newWorld(t)
		ctx := WithDeployScope(context.Background(), "stdio")

		prevText, prevErr := w.r.handlers["deploy"](ctx, map[string]any{})
		_, tok1 := assertPreview(t, prevText, prevErr, baseFIP)

		// Case 3: both compose target and FIP change simultaneously -> target_changed_since_consent=true, 0 creates.
		if err := os.WriteFile(w.composeFile, []byte("services:\n  web:\n    image: nginx:1.27\n    ports:\n      - \"8080:80\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		occupyBaseFIP(w.cloud)

		staleText, staleErr := w.r.handlers["deploy"](ctx, map[string]any{"confirmed": true, "preview_token": tok1})
		staleObj, tok2 := assertPreview(t, staleText, staleErr, nextFIP)
		if staleObj["target_changed_since_consent"] != true {
			t.Fatalf("simultaneous target+FIP change during recovery lost target_changed_since_consent=true: %s", staleText)
		}
		if tok2 == tok1 {
			t.Fatalf("expected fresh token != %q, got %q", tok1, tok2)
		}
		if vms, fips := w.cloud.createCallCounts(); vms != 0 || fips != 0 || w.dep.uploads.Load() != 0 {
			t.Fatalf("simultaneous target+FIP change performed writes: vms=%d fips=%d uploads=%d", vms, fips, w.dep.uploads.Load())
		}
	})

	t.Run("recovery_fip_changed_right_before_post_then_reconfirm", func(t *testing.T) {
		w := newWorld(t)
		ctx := WithDeployScope(context.Background(), "stdio")
		beforeBytes, err := os.ReadFile(state.DefaultPath(w.dir))
		if err != nil {
			t.Fatal(err)
		}

		// Call 1 to ListFloatingIPs is inside Preview 1.
		prevText, prevErr := w.r.handlers["deploy"](ctx, map[string]any{})
		_, tok1 := assertPreview(t, prevText, prevErr, baseFIP)

		// Call 2 is inside deployFloatingIPChangedSincePreview, Call 3 is inside
		// eng.Deploy's pre-check (InspectVMFloatingIP), and Call 4 is inside
		// eng.Deploy's giveFloatingIP right before POST /floating-ips -> occupy
		// baseFIP on Call 4 so we exercise the final pre-POST guard.
		var injected atomic.Bool
		w.cloud.hookMu.Lock()
		w.cloud.onListFIPs = func(call int) {
			if call == 4 && injected.CompareAndSwap(false, true) {
				occupyBaseFIP(w.cloud)
			}
		}
		w.cloud.hookMu.Unlock()

		// Case 4: FIP changes right before POST -> refuses before CreateFloatingIP, returns updated preview.
		driftText, driftErr := w.r.handlers["deploy"](ctx, map[string]any{"confirmed": true, "preview_token": tok1})
		if !injected.Load() {
			t.Fatal("expected pre-POST ListFloatingIPs injection to fire inside giveFloatingIP (call 4)")
		}
		driftObj, tok2 := assertPreview(t, driftText, driftErr, nextFIP)
		if tok2 == tok1 {
			t.Fatalf("expected fresh token != %q, got %q", tok1, tok2)
		}
		if warn, _ := driftObj["warning"].(string); warn == "" {
			t.Fatalf("expected non-empty pre-POST FIP change warning: %s", driftText)
		}
		if vms, fips := w.cloud.createCallCounts(); vms != 0 || fips != 0 || w.cloud.mutatingCallCount() != 0 || w.dep.uploads.Load() != 0 {
			t.Fatalf("pre-POST FIP drift performed writes: vms=%d fips=%d mutations=%d uploads=%d", vms, fips, w.cloud.mutatingCallCount(), w.dep.uploads.Load())
		}
		afterDriftBytes, err := os.ReadFile(state.DefaultPath(w.dir))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(beforeBytes, afterDriftBytes) {
			t.Fatalf("pre-POST FIP drift mutated state.json:\nbefore: %s\nafter:  %s", beforeBytes, afterDriftBytes)
		}
		sfDrift, err := state.Read(state.DefaultPath(w.dir))
		if err != nil {
			t.Fatal(err)
		}
		if len(sfDrift.AllPendingEngineDeployAttempts()) != 1 || len(sfDrift.Deployments) != 0 {
			t.Fatalf("pre-POST FIP drift closed pending attempt prematurely: attempts=%d deployments=%d",
				len(sfDrift.AllPendingEngineDeployAttempts()), len(sfDrift.Deployments))
		}

		// Case 5 (after pre-POST drift): re-confirming updated preview allocates the approved nextFIP.
		okText, okErr := w.r.handlers["deploy"](ctx, map[string]any{"confirmed": true, "preview_token": tok2})
		if okErr || decode(t, okText)["status"] != "ok" {
			t.Fatalf("re-confirm after pre-POST drift failed: %s (err=%t)", okText, okErr)
		}
		if vms, fips := w.cloud.createCallCounts(); vms != 0 || fips != 1 || w.dep.uploads.Load() != 1 {
			t.Fatalf("re-confirm after pre-POST drift counts = (vms=%d, fips=%d, uploads=%d), want (0, 1, 1)", vms, fips, w.dep.uploads.Load())
		}
		if names := w.cloud.recordedFIPNames(); !slices.Equal(names, []string{nextFIP}) {
			t.Fatalf("created FIP names = %v, want [%q]", names, nextFIP)
		}
	})
}

// Recovering a pending deploy attempt must bind the held floating IP state
// (floating_ip_id, floating_ip, and held vs auto/existing selection mode) to
// the preview consent token:
//   - Changing held floating_ip_id in the pending receipt fails closed with
//     confirmation_required, fresh preview_token, open receipt, no deployment
//     record, and 0 cloud writes/SSH uploads; re-confirming succeeds.
//   - All four mode transitions (none -> auto, none -> existing, auto -> none,
//     existing -> none) fail closed with 0 writes and open receipt.
//   - Unchanged held floating IP recovers cleanly with 0 extra VMs or FIPs.
func TestMCPDeploy_PendingRecoveryHeldFIPConsent(t *testing.T) {
	const (
		vmID   = "00000000-0000-4000-8000-00000000f201"
		fip009 = "00000000-0000-4000-8000-00000000f009"
		fip010 = "00000000-0000-4000-8000-00000000f010"
		fipEx  = "00000000-0000-4000-8000-00000000f011"
		marker = "evo-vm-rec-held-fip-consent"
	)

	type world struct {
		r           *Registry
		cloud       *recoveryFIPDriftCloud
		dep         *countingDeployer
		dir         string
		composeFile string
		absCompose  string
		vmName      string
	}
	makeFaultFIPs := func(heldID, heldIP string, reusable bool) []faultFIP {
		var out []faultFIP
		if heldID != "" {
			out = append(out, faultFIP{
				ID:    heldID,
				Name:  "fip-" + vmID,
				IP:    heldIP,
				State: "in_use",
				VMID:  vmID,
			})
		}
		if reusable {
			out = append(out, faultFIP{
				ID:    fipEx,
				Name:  "fip-" + vmID,
				IP:    "203.0.113.111",
				State: "in_use",
				VMID:  vmID,
			})
		}
		return out
	}

	newWorld := func(t *testing.T, heldID, heldIP string, reusableFIP bool) world {
		t.Helper()
		dir := t.TempDir()
		composeFile := filepath.Join(dir, "docker-compose.yml")
		if err := os.WriteFile(composeFile, []byte("services:\n  web:\n    image: nginx:1.25\n    ports:\n      - \"8080:80\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		absCompose, err := filepath.Abs(composeFile)
		if err != nil {
			t.Fatal(err)
		}
		base := &faultCloud{}
		base.vms = append(base.vms, faultVM{
			ID:          vmID,
			Name:        "evo-held-fip",
			Description: marker,
			Status:      "active",
			CreatedAt:   time.Now().Add(-time.Minute),
		})
		base.fips = makeFaultFIPs(heldID, heldIP, reusableFIP)
		cloud := &recoveryFIPDriftCloud{faultCloud: base}
		dep := &countingDeployer{}

		cfg := provisionCfg
		cfg.ProjectID = faultProject
		cfg.ProjectName = "held-fip"
		cfg.ComposeFile = composeFile
		cfg.ImageID = faultImage
		cfg.Region = faultZone
		maker := state.NewMaker("", cfg.KeyID)

		sf := &state.File{Version: state.CurrentVersion}
		sf.NoteEngineDeployAttempt(state.EngineDeployAttempt{
			ProjectID:         faultProject,
			VMName:            "evo-held-fip",
			Description:       marker,
			FloatingIPID:      heldID,
			FloatingIP:        heldIP,
			SSHUser:           "ubuntu",
			Region:            faultZone,
			VMFlavor:          "lowcost10-1-1",
			SecurityGroupID:   faultSG,
			SecurityGroupName: "default",
			ComposePath:       absCompose,
			ComposeHash:       "previous-hash",
			StartedAt:         time.Now().Add(-2 * time.Minute),
		}, maker)
		if err := state.Write(state.DefaultPath(dir), sf); err != nil {
			t.Fatal(err)
		}

		r := New(func(map[string]any) (*engine.Engine, error) {
			return &engine.Engine{
				Config:    cfg,
				Auth:      staticToken{},
				Cloud:     cloud,
				Deployer:  dep,
				Probe:     noopToolsProbe,
				StateDir:  dir,
				SSHKeyPEM: []byte("fake-key"),
				SSHPubKey: "ssh-ed25519 AAAA",
				Printer:   output.NewWithWriter(io.Discard, output.ModeText, false),
				Timings:   engine.Timings{VMPollInterval: time.Millisecond, FIPPollInterval: time.Millisecond, SettleDelay: time.Millisecond, VerifyTimeout: time.Millisecond},
			}, nil
		})
		r.SetStateDir(dir)
		return world{r: r, cloud: cloud, dep: dep, dir: dir, composeFile: composeFile, absCompose: absCompose, vmName: "evo-held-fip"}
	}

	inspectReused := func(t *testing.T, w world, recordedID string) bool {
		t.Helper()
		eng, err := w.r.newEngine(nil)
		if err != nil {
			t.Fatal(err)
		}
		sf, err := state.Read(state.DefaultPath(w.dir))
		if err != nil {
			t.Fatal(err)
		}
		return eng.InspectVMFloatingIP(context.Background(), faultProject, faultProject, vmID, w.vmName, recordedID, sf).Reused
	}

	writeAttemptFIP := func(t *testing.T, w world, heldID, heldIP string) {
		t.Helper()
		sf, err := state.Read(state.DefaultPath(w.dir))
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
		if err := state.Write(state.DefaultPath(w.dir), sf); err != nil {
			t.Fatal(err)
		}
	}

	assertRefusedNoWrites := func(t *testing.T, w world, text string, isErr bool, prevTok string) string {
		t.Helper()
		if !isErr {
			t.Fatalf("expected confirmation_required error, got success: %s", text)
		}
		m := decode(t, text)
		if m["status"] != "confirmation_required" {
			t.Fatalf("status = %v, want confirmation_required: %s", m["status"], text)
		}
		tok, _ := m["preview_token"].(string)
		if len(tok) != 32 || tok == prevTok {
			t.Fatalf("preview_token = %q (prev %q), want fresh 32-hex token: %s", tok, prevTok, text)
		}
		if w.cloud.mutatingCallCount() != 0 || w.dep.uploads.Load() != 0 {
			t.Fatalf("refused confirm performed writes: mutations=%d calls=%v uploads=%d", w.cloud.mutatingCallCount(), w.cloud.callLog(), w.dep.uploads.Load())
		}
		sf, err := state.Read(state.DefaultPath(w.dir))
		if err != nil {
			t.Fatal(err)
		}
		if len(sf.AllPendingEngineDeployAttempts()) != 1 {
			t.Fatalf("pending receipt was closed on refusal: %+v", sf.AllPendingEngineDeployAttempts())
		}
		if len(sf.Deployments) != 0 {
			t.Fatalf("deployment record written on refusal: %+v", sf.Deployments)
		}
		return tok
	}

	t.Run("held_fip_id_changed_between_preview_and_confirm", func(t *testing.T) {
		w := newWorld(t, fip009, "203.0.113.9", false)
		ctx := WithDeployScope(context.Background(), "stdio")

		prevText, prevErr := w.r.handlers["deploy"](ctx, map[string]any{})
		if !prevErr {
			t.Fatalf("preview unexpectedly succeeded: %s", prevText)
		}
		tok1, _ := decode(t, prevText)["preview_token"].(string)
		if len(tok1) != 32 {
			t.Fatalf("preview missing token: %s", prevText)
		}

		// Mutate held floating_ip_id in pending receipt: 009 -> 010.
		w.cloud.faultCloud.mu.Lock()
		w.cloud.faultCloud.fips = append(w.cloud.faultCloud.fips, faultFIP{
			ID:    fip010,
			Name:  "fip-" + vmID,
			IP:    "203.0.113.10",
			State: "in_use",
			VMID:  vmID,
		})
		w.cloud.faultCloud.mu.Unlock()
		writeAttemptFIP(t, w, fip010, "203.0.113.10")

		refusedText, refusedErr := w.r.handlers["deploy"](ctx, map[string]any{"confirmed": true, "preview_token": tok1})
		tok2 := assertRefusedNoWrites(t, w, refusedText, refusedErr, tok1)

		// Re-confirming the refreshed preview commits fip010 without creating VM or FIP.
		okText, okErr := w.r.handlers["deploy"](ctx, map[string]any{"confirmed": true, "preview_token": tok2})
		if okErr || decode(t, okText)["status"] != "ok" {
			t.Fatalf("re-confirm after held FIP change failed: %s (err=%t)", okText, okErr)
		}
		if vms, fips := w.cloud.createCallCounts(); vms != 0 || fips != 0 || w.dep.uploads.Load() != 1 {
			t.Fatalf("re-confirm counts = (vms=%d, fips=%d, uploads=%d), want (0, 0, 1)", vms, fips, w.dep.uploads.Load())
		}
		sf, err := state.Read(state.DefaultPath(w.dir))
		if err != nil {
			t.Fatal(err)
		}
		if len(sf.AllPendingEngineDeployAttempts()) != 0 {
			t.Fatalf("pending receipt remained open after confirmed recovery: %+v", sf.AllPendingEngineDeployAttempts())
		}
		rec := sf.ActiveComposeDeployment()
		if rec == nil || rec.VMID != vmID || rec.FloatingIPID != fip010 {
			t.Fatalf("recovered deployment = %+v, want vm=%s fip=%s", rec, vmID, fip010)
		}
	})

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
		wantCreatesFIP bool
	}{
		{
			name:           "only_held_fip_id_changed",
			initHeldID:     fip009,
			initHeldIP:     "203.0.113.9",
			initReusable:   false,
			nextHeldID:     fip010,
			nextHeldIP:     "203.0.113.9",
			nextReusable:   false,
			wantCreatesFIP: false,
		},
		{
			name:           "only_held_fip_ip_changed",
			initHeldID:     fip009,
			initHeldIP:     "203.0.113.9",
			initReusable:   false,
			nextHeldID:     fip009,
			nextHeldIP:     "203.0.113.10",
			nextReusable:   false,
			wantCreatesFIP: false,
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
			wantCreatesFIP: true,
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
			wantCreatesFIP: true,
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
			wantCreatesFIP: false,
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
			wantCreatesFIP: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t, tc.initHeldID, tc.initHeldIP, tc.initReusable)
			ctx := WithDeployScope(context.Background(), "stdio")

			if tc.checkInitReuse {
				if got := inspectReused(t, w, tc.initHeldID); got != tc.wantInitReused {
					t.Fatalf("%s initial InspectVMFloatingIP.Reused = %t, want %t", tc.name, got, tc.wantInitReused)
				}
			}

			prevText, prevErr := w.r.handlers["deploy"](ctx, map[string]any{})
			if !prevErr {
				t.Fatalf("preview unexpectedly succeeded: %s", prevText)
			}
			tok1, _ := decode(t, prevText)["preview_token"].(string)
			if len(tok1) != 32 {
				t.Fatalf("preview missing token: %s", prevText)
			}

			w.cloud.faultCloud.mu.Lock()
			w.cloud.faultCloud.fips = makeFaultFIPs(tc.nextHeldID, tc.nextHeldIP, tc.nextReusable)
			w.cloud.faultCloud.mu.Unlock()
			writeAttemptFIP(t, w, tc.nextHeldID, tc.nextHeldIP)

			if tc.checkNextReuse {
				if got := inspectReused(t, w, tc.nextHeldID); got != tc.wantNextReused {
					t.Fatalf("%s next InspectVMFloatingIP.Reused = %t, want %t", tc.name, got, tc.wantNextReused)
				}
			}

			refusedText, refusedErr := w.r.handlers["deploy"](ctx, map[string]any{"confirmed": true, "preview_token": tok1})
			_ = assertRefusedNoWrites(t, w, refusedText, refusedErr, tok1)
			m := decode(t, refusedText)
			creates, _ := m["creates"].([]any)
			hasFIPCreate := slices.Contains(creates, any("floating_ip"))
			if hasFIPCreate != tc.wantCreatesFIP {
				t.Fatalf("%s updated preview creates=%v, want floating_ip=%t: %s", tc.name, creates, tc.wantCreatesFIP, refusedText)
			}
		})
	}

	t.Run("unchanged_held_fip_recovers_without_duplication", func(t *testing.T) {
		w := newWorld(t, fip009, "203.0.113.9", false)
		ctx := WithDeployScope(context.Background(), "stdio")

		prevText, prevErr := w.r.handlers["deploy"](ctx, map[string]any{})
		if !prevErr {
			t.Fatalf("preview unexpectedly succeeded: %s", prevText)
		}
		tok1, _ := decode(t, prevText)["preview_token"].(string)

		okText, okErr := w.r.handlers["deploy"](ctx, map[string]any{"confirmed": true, "preview_token": tok1})
		if okErr || decode(t, okText)["status"] != "ok" {
			t.Fatalf("unchanged held FIP recovery failed: %s (err=%t)", okText, okErr)
		}
		if vms, fips := w.cloud.createCallCounts(); vms != 0 || fips != 0 || w.dep.uploads.Load() != 1 {
			t.Fatalf("unchanged held FIP counts = (vms=%d, fips=%d, uploads=%d), want (0, 0, 1)", vms, fips, w.dep.uploads.Load())
		}
		sf, err := state.Read(state.DefaultPath(w.dir))
		if err != nil {
			t.Fatal(err)
		}
		if len(sf.AllPendingEngineDeployAttempts()) != 0 {
			t.Fatalf("pending receipt remained open: %+v", sf.AllPendingEngineDeployAttempts())
		}
		rec := sf.ActiveComposeDeployment()
		if rec == nil || rec.VMID != vmID || rec.FloatingIPID != fip009 {
			t.Fatalf("recovered deployment = %+v, want vm=%s fip=%s", rec, vmID, fip009)
		}
	})

	t.Run("held_fip_card_ip_changed_with_same_id_and_local_receipt", func(t *testing.T) {
		w := newWorld(t, fip009, "203.0.113.9", false)
		ctx := WithDeployScope(context.Background(), "stdio")
		beforeBytes, err := os.ReadFile(state.DefaultPath(w.dir))
		if err != nil {
			t.Fatal(err)
		}

		prevText, prevErr := w.r.handlers["deploy"](ctx, map[string]any{})
		if !prevErr {
			t.Fatalf("preview unexpectedly succeeded: %s", prevText)
		}
		prevObj := decode(t, prevText)
		tok1, _ := prevObj["preview_token"].(string)
		if len(tok1) != 32 || prevObj["vm_ip"] != "203.0.113.9" {
			t.Fatalf("preview = %s, want token and vm_ip=203.0.113.9", prevText)
		}

		// Change ONLY the cloud FIP card IP (203.0.113.9 -> 203.0.113.10) while
		// keeping fip009 UUID and local state.json receipt completely unchanged.
		w.cloud.faultCloud.mu.Lock()
		w.cloud.faultCloud.fips = makeFaultFIPs(fip009, "203.0.113.10", false)
		w.cloud.faultCloud.mu.Unlock()

		refusedText, refusedErr := w.r.handlers["deploy"](ctx, map[string]any{"confirmed": true, "preview_token": tok1})
		tok2 := assertRefusedNoWrites(t, w, refusedText, refusedErr, tok1)
		if gotIP := decode(t, refusedText)["vm_ip"]; gotIP != "203.0.113.10" {
			t.Fatalf("refreshed preview vm_ip = %v, want 203.0.113.10: %s", gotIP, refusedText)
		}
		if afterBytes, rerr := os.ReadFile(state.DefaultPath(w.dir)); rerr != nil || !bytes.Equal(beforeBytes, afterBytes) {
			t.Fatalf("refusal mutated state.json: err=%v", rerr)
		}

		// Re-confirming the refreshed preview commits the confirmed 203.0.113.10.
		okText, okErr := w.r.handlers["deploy"](ctx, map[string]any{"confirmed": true, "preview_token": tok2})
		if okErr || decode(t, okText)["status"] != "ok" {
			t.Fatalf("re-confirm after cloud FIP IP change failed: %s (err=%t)", okText, okErr)
		}
		if vms, fips := w.cloud.createCallCounts(); vms != 0 || fips != 0 || w.dep.uploads.Load() != 1 {
			t.Fatalf("re-confirm counts = (vms=%d, fips=%d, uploads=%d), want (0, 0, 1)", vms, fips, w.dep.uploads.Load())
		}
		sf, err := state.Read(state.DefaultPath(w.dir))
		if err != nil {
			t.Fatal(err)
		}
		rec := sf.ActiveComposeDeployment()
		if len(sf.AllPendingEngineDeployAttempts()) != 0 || rec == nil || rec.FloatingIPID != fip009 || rec.VMIP != "203.0.113.10" {
			t.Fatalf("recovered state = (attempts=%d rec=%+v), want 0 attempts and fip=%s ip=203.0.113.10",
				len(sf.AllPendingEngineDeployAttempts()), rec, fip009)
		}
	})

	// If the held floating IP's address changes on the final confirming
	// GetFloatingIP read inside confirmHeldFIP (after preview and pre-checks
	// all observed the old IP), deploy must refuse BEFORE commitReconciledDeploy
	// with confirmation_required and a fresh token, keeping deploy_attempts=1,
	// deployments=0, state.json byte-for-byte identical, and 0 cloud writes/SSH.
	t.Run("held_fip_card_ip_changed_on_final_confirm_read", func(t *testing.T) {
		w := newWorld(t, fip009, "203.0.113.9", false)
		ctx := WithDeployScope(context.Background(), "stdio")
		beforeBytes, err := os.ReadFile(state.DefaultPath(w.dir))
		if err != nil {
			t.Fatal(err)
		}

		prevText, prevErr := w.r.handlers["deploy"](ctx, map[string]any{})
		if !prevErr {
			t.Fatalf("preview unexpectedly succeeded: %s", prevText)
		}
		prevObj := decode(t, prevText)
		tok1, _ := prevObj["preview_token"].(string)
		if len(tok1) != 32 || prevObj["vm_ip"] != "203.0.113.9" {
			t.Fatalf("preview = %s, want token and vm_ip=203.0.113.9", prevText)
		}

		// Call 1: preview InspectHeldFIP;
		// Call 2: deployFloatingIPChangedSincePreview InspectHeldFIP;
		// Call 3: Engine.Deploy pre-check InspectHeldFIP;
		// Call 4: confirmHeldFIP final confirming GetFloatingIP right before commit/SSH.
		var drifted atomic.Bool
		w.cloud.hookMu.Lock()
		w.cloud.onGetFIP = func(call int) {
			if call == 4 && drifted.CompareAndSwap(false, true) {
				w.cloud.faultCloud.mu.Lock()
				w.cloud.faultCloud.fips = makeFaultFIPs(fip009, "203.0.113.10", false)
				w.cloud.faultCloud.mu.Unlock()
			}
		}
		w.cloud.hookMu.Unlock()

		refusedText, refusedErr := w.r.handlers["deploy"](ctx, map[string]any{"confirmed": true, "preview_token": tok1})
		if !drifted.Load() {
			t.Fatal("expected IP drift injection to fire on final confirming GetFloatingIP (call 4)")
		}
		tok2 := assertRefusedNoWrites(t, w, refusedText, refusedErr, tok1)
		refusedObj := decode(t, refusedText)
		if refusedObj["vm_ip"] != "203.0.113.10" || refusedObj["target_changed_since_consent"] != true {
			t.Fatalf("refreshed preview = %s, want vm_ip=203.0.113.10 and target_changed_since_consent=true", refusedText)
		}
		if w.dep.connects.Load() != 0 || w.dep.uploads.Load() != 0 || w.cloud.mutatingCallCount() != 0 {
			t.Fatalf("final-read refusal performed SSH or cloud writes: connects=%d uploads=%d mutations=%d calls=%v",
				w.dep.connects.Load(), w.dep.uploads.Load(), w.cloud.mutatingCallCount(), w.cloud.callLog())
		}
		if afterBytes, rerr := os.ReadFile(state.DefaultPath(w.dir)); rerr != nil || !bytes.Equal(beforeBytes, afterBytes) {
			t.Fatalf("final-read refusal mutated state.json: err=%v\nbefore: %s\nafter:  %s", rerr, beforeBytes, afterBytes)
		}

		// Re-confirming with the refreshed token commits 203.0.113.10 cleanly.
		okText, okErr := w.r.handlers["deploy"](ctx, map[string]any{"confirmed": true, "preview_token": tok2})
		if okErr || decode(t, okText)["status"] != "ok" {
			t.Fatalf("re-confirm after final-read IP drift failed: %s (err=%t)", okText, okErr)
		}
		if vms, fips := w.cloud.createCallCounts(); vms != 0 || fips != 0 || w.dep.uploads.Load() != 1 {
			t.Fatalf("re-confirm counts = (vms=%d, fips=%d, uploads=%d), want (0, 0, 1)", vms, fips, w.dep.uploads.Load())
		}
		sf, err := state.Read(state.DefaultPath(w.dir))
		if err != nil {
			t.Fatal(err)
		}
		rec := sf.ActiveComposeDeployment()
		if len(sf.AllPendingEngineDeployAttempts()) != 0 || len(sf.Deployments) != 1 || rec == nil || rec.FloatingIPID != fip009 || rec.VMIP != "203.0.113.10" {
			t.Fatalf("recovered state = (attempts=%d deployments=%d rec=%+v), want 0 attempts, 1 deployment, fip=%s ip=203.0.113.10",
				len(sf.AllPendingEngineDeployAttempts()), len(sf.Deployments), rec, fip009)
		}
	})

	// Auth errors (AUTH_REQUIRED, AUTH_FAILED, AUTH_EXPIRED) on the final
	// confirming GetFloatingIP inside confirmHeldFIP / waitBootFIP — both
	// one-shot and persistent — must return immediately with the original auth
	// reason (never masked by polling retries and never converted to
	// VM_PROVISION_FAILED), BEFORE commitReconciledDeploy, openPorts, and SSH.
	for _, authCode := range []string{clierrors.CodeAuthRequired, clierrors.CodeAuthFailed, clierrors.CodeAuthExpired} {
		for _, mode := range []string{"one_shot", "persistent"} {
			t.Run(fmt.Sprintf("held_fip_final_read_%s_%s_returns_auth_without_commit", authCode, mode), func(t *testing.T) {
				w := newWorld(t, fip009, "203.0.113.9", false)
				ctx := WithDeployScope(context.Background(), "stdio")

				// Also record an unanswered lost_floating_ips mark to verify it
				// remains untouched (answered=false) on auth failure.
				sfInit, err := state.Read(state.DefaultPath(w.dir))
				if err != nil {
					t.Fatal(err)
				}
				sfInit.LostFloatingIPs = []state.LostFloatingIP{{
					Attempt:     "attempt-held-auth-check",
					Name:        "fip-unrelated-pending",
					ProjectID:   faultProject,
					VMName:      "evo-other",
					VMID:        "00000000-0000-4000-8000-00000000eeee",
					RequestedAt: time.Now().Add(-time.Minute),
					Answered:    false,
				}}
				if err := state.Write(state.DefaultPath(w.dir), sfInit); err != nil {
					t.Fatal(err)
				}
				beforeBytes, err := os.ReadFile(state.DefaultPath(w.dir))
				if err != nil {
					t.Fatal(err)
				}

				prevText, prevErr := w.r.handlers["deploy"](ctx, map[string]any{})
				if !prevErr {
					t.Fatalf("preview unexpectedly succeeded: %s", prevText)
				}
				tok1, _ := decode(t, prevText)["preview_token"].(string)
				if len(tok1) != 32 {
					t.Fatalf("preview missing token: %s", prevText)
				}

				// Call 1: preview InspectHeldFIP;
				// Call 2: deployFloatingIPChangedSincePreview InspectHeldFIP;
				// Call 3: Engine.Deploy pre-check InspectHeldFIP;
				// Call 4: confirmHeldFIP final confirming GetFloatingIP right before commit/openPorts/SSH.
				var injected atomic.Int32
				w.cloud.hookMu.Lock()
				w.cloud.onGetFIPErr = func(call int) error {
					if mode == "one_shot" && call == 4 {
						injected.Add(1)
						return clierrors.New(authCode, "cloud auth failed on held FIP check", "")
					}
					if mode == "persistent" && call >= 4 {
						injected.Add(1)
						return clierrors.New(authCode, "cloud auth failed on held FIP check", "")
					}
					return nil
				}
				w.cloud.hookMu.Unlock()

				refusedText, refusedErr := w.r.handlers["deploy"](ctx, map[string]any{"confirmed": true, "preview_token": tok1})
				if injected.Load() != 1 {
					t.Fatalf("injected auth error count = %d, want exactly 1 (no polling retry after auth failure)", injected.Load())
				}
				if !refusedErr {
					t.Fatalf("confirm during %s (%s) unexpectedly succeeded: %s", authCode, mode, refusedText)
				}
				refusedObj := decode(t, refusedText)
				if refusedObj["reason"] != authCode {
					t.Fatalf("reason = %v, want %s: %s", refusedObj["reason"], authCode, refusedText)
				}
				if refusedObj["status"] == "confirmation_required" {
					t.Fatalf("auth failure was converted to confirmation_required: %s", refusedText)
				}
				if w.cloud.mutatingCallCount() != 0 || w.dep.connects.Load() != 0 || w.dep.uploads.Load() != 0 {
					t.Fatalf("auth failure performed writes/SSH: mutations=%d calls=%v connects=%d uploads=%d",
						w.cloud.mutatingCallCount(), w.cloud.callLog(), w.dep.connects.Load(), w.dep.uploads.Load())
				}
				afterBytes, err := os.ReadFile(state.DefaultPath(w.dir))
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(beforeBytes, afterBytes) {
					t.Fatalf("auth failure mutated state.json:\nbefore: %s\nafter:  %s", beforeBytes, afterBytes)
				}
				sf, err := state.Read(state.DefaultPath(w.dir))
				if err != nil {
					t.Fatal(err)
				}
				if len(sf.AllPendingEngineDeployAttempts()) != 1 || len(sf.Deployments) != 0 || len(sf.LostFloatingIPs) != 1 || sf.LostFloatingIPs[0].Answered {
					t.Fatalf("state after %s (%s) = (attempts=%d deployments=%d lost=%+v), want (1, 0, answered=false)",
						authCode, mode, len(sf.AllPendingEngineDeployAttempts()), len(sf.Deployments), sf.LostFloatingIPs)
				}
			})
		}
	}
}

// MCP deploy with an unhandled lost_floating_ips receipt (answered=true,
// answered=false, and omitted answered field):
//   - unconfirmed MCP deploy preview must never mutate state.json (byte-for-byte identical);
//   - switching between creation and reuse or changing the generated name
//     must invalidate the token with 0 cloud writes
//     (0 AttachFloatingIP/CreateFloatingIP/CreateVM), 0 premature local recovery,
//     byte-for-byte unchanged state.json, and a fresh preview_token;
//   - confirming an unchanged preview with answered=false/omitted succeeds and
//     marks lost_floating_ips[0].answered=true only upon confirmed execution.
func TestMCPDeploy_UnhandledLostFloatingIPPreviewReadOnlyAndConsent(t *testing.T) {
	const (
		vmID        = "00000000-0000-4000-8000-00000000f401"
		fipLostID   = "00000000-0000-4000-8000-00000000f409"
		marker      = "evo-vm-mcp-lost-fip-consent"
		lostAttempt = "evo-fip-mcp-lost-attempt"
	)
	baseFIP := "fip-" + vmID

	setupWorld := func(t *testing.T, answeredMode string, initialFIPs []faultFIP) (*Registry, *recoveryFIPDriftCloud, *countingDeployer, string, []byte) {
		t.Helper()
		dir := t.TempDir()
		composeFile := filepath.Join(dir, "docker-compose.yml")
		if err := os.WriteFile(composeFile, []byte("services:\n  web:\n    image: nginx:1.25\n    ports:\n      - \"8080:80\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		absCompose, err := filepath.Abs(composeFile)
		if err != nil {
			t.Fatal(err)
		}
		base := &faultCloud{}
		base.vms = append(base.vms, faultVM{
			ID:          vmID,
			Name:        "evo-lost-fip",
			Description: marker,
			Status:      "active",
			CreatedAt:   time.Now().Add(-time.Minute),
		})
		base.fips = append(base.fips, initialFIPs...)
		cloud := &recoveryFIPDriftCloud{faultCloud: base}
		dep := &countingDeployer{}

		cfg := provisionCfg
		cfg.ProjectID = faultProject
		cfg.ProjectName = "lost-fip"
		cfg.ComposeFile = composeFile
		cfg.ImageID = faultImage
		cfg.Region = faultZone

		sf := &state.File{Version: state.CurrentVersion}
		sf.NoteEngineDeployAttempt(state.EngineDeployAttempt{
			ProjectID:         faultProject,
			VMName:            "evo-lost-fip",
			Description:       marker,
			SSHUser:           "ubuntu",
			Region:            faultZone,
			VMFlavor:          "lowcost10-1-1",
			SecurityGroupID:   faultSG,
			SecurityGroupName: "default",
			ComposePath:       absCompose,
			ComposeHash:       "previous-hash",
			StartedAt:         time.Now().Add(-2 * time.Minute),
		}, state.NewMaker("", cfg.KeyID))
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
			"project_id":   faultProject,
			"vm_name":      "evo-lost-fip",
			"vm_id":        vmID,
			"requested_at": time.Now().Add(-time.Minute).UTC().Format(time.RFC3339),
		}
		switch answeredMode {
		case "true":
			mark["answered"] = true
		case "false":
			mark["answered"] = false
		case "omitted":
			// omit "answered" field completely
		}
		doc["lost_floating_ips"] = []any{mark}
		beforeBytes, err := json.MarshalIndent(doc, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(state.DefaultPath(dir), beforeBytes, 0o600); err != nil {
			t.Fatal(err)
		}

		r := New(func(map[string]any) (*engine.Engine, error) {
			return &engine.Engine{
				Config:    cfg,
				Auth:      staticToken{},
				Cloud:     cloud,
				Deployer:  dep,
				Probe:     noopToolsProbe,
				StateDir:  dir,
				SSHKeyPEM: []byte("fake-key"),
				SSHPubKey: "ssh-ed25519 AAAA",
				Printer:   output.NewWithWriter(io.Discard, output.ModeText, false),
				Timings:   engine.Timings{VMPollInterval: time.Millisecond, FIPPollInterval: time.Millisecond, SettleDelay: time.Millisecond, VerifyTimeout: time.Millisecond},
			}, nil
		})
		r.SetStateDir(dir)
		return r, cloud, dep, dir, beforeBytes
	}

	for _, answeredMode := range []string{"true", "false", "omitted"} {
		for _, scenario := range []string{"auto_to_existing", "auto_to_next_free_name", "existing_to_auto"} {
			for _, stage := range []string{"before_confirm", "right_before_post"} {
				t.Run(answeredMode+"/"+scenario+"/"+stage, func(t *testing.T) {
					var initFIPs []faultFIP
					if scenario == "existing_to_auto" {
						initFIPs = []faultFIP{{
							ID:          fipLostID,
							Name:        baseFIP,
							Description: lostAttempt,
							IP:          "203.0.113.154",
							State:       "available",
						}}
					}
					r, cloud, dep, dir, beforeBytes := setupWorld(t, answeredMode, initFIPs)
					ctx := WithDeployScope(context.Background(), "stdio")

					// 1. Unconfirmed MCP deploy preview must be strictly read-only on state.json.
					prevText, prevErr := r.handlers["deploy"](ctx, map[string]any{})
					if !prevErr {
						t.Fatalf("preview unexpectedly succeeded: %s", prevText)
					}
					prevObj := decode(t, prevText)
					tok1, _ := prevObj["preview_token"].(string)
					if prevObj["status"] != "confirmation_required" || len(tok1) != 32 {
						t.Fatalf("preview missing confirmation_required/token: %s", prevText)
					}
					afterPreviewBytes, err := os.ReadFile(state.DefaultPath(dir))
					if err != nil {
						t.Fatal(err)
					}
					if !bytes.Equal(beforeBytes, afterPreviewBytes) {
						t.Fatalf("MCP deploy preview mutated state.json (%s/%s/%s):\nbefore: %s\nafter:  %s", answeredMode, scenario, stage, beforeBytes, afterPreviewBytes)
					}

					applyDrift := func() {
						cloud.faultCloud.mu.Lock()
						switch scenario {
						case "auto_to_existing":
							cloud.faultCloud.fips = []faultFIP{{
								ID:          fipLostID,
								Name:        baseFIP,
								Description: lostAttempt,
								IP:          "203.0.113.154",
								State:       "available",
							}}
						case "auto_to_next_free_name":
							nextName := provision.NextFIPName(baseFIP, 1)
							cloud.faultCloud.fips = []faultFIP{{
								ID:    "fip-occupied-r1",
								Name:  nextName,
								IP:    "203.0.113.155",
								State: "in_use",
								VMID:  "vm-unrelated",
							}}
						case "existing_to_auto":
							cloud.faultCloud.fips = nil
						}
						cloud.faultCloud.mu.Unlock()
					}

					var injected atomic.Bool
					if stage == "before_confirm" {
						applyDrift()
					} else {
						// Call 1: preview; Call 2: deployFloatingIPChangedSincePreview;
						// Call 3: eng.Deploy pre-check InspectVMFloatingIP;
						// Call 4: giveFloatingIP final ListFloatingIPs right before POST/Attach.
						cloud.hookMu.Lock()
						cloud.onListFIPs = func(call int) {
							if call == 4 && injected.CompareAndSwap(false, true) {
								applyDrift()
							}
						}
						cloud.hookMu.Unlock()
					}

					// 3. Stale token confirm must refuse with 0 cloud writes, 0 local recovery,
					// byte-for-byte unchanged state.json, and a fresh preview_token.
					refusedText, refusedErr := r.handlers["deploy"](ctx, map[string]any{"confirmed": true, "preview_token": tok1})
					if stage == "right_before_post" && !injected.Load() {
						t.Fatalf("expected call-4 ListFloatingIPs drift inside giveFloatingIP (%s/%s)", answeredMode, scenario)
					}
					if !refusedErr {
						t.Fatalf("stale confirm succeeded: %s", refusedText)
					}
					refusedObj := decode(t, refusedText)
					tok2, _ := refusedObj["preview_token"].(string)
					if refusedObj["status"] != "confirmation_required" || len(tok2) != 32 || tok2 == tok1 {
						t.Fatalf("refusal missing fresh 32-hex token (prev=%q, got=%q): %s", tok1, tok2, refusedText)
					}
					if cloud.mutatingCallCount() != 0 || dep.uploads.Load() != 0 {
						t.Fatalf("refusal performed writes/SSH: mutations=%d calls=%v uploads=%d", cloud.mutatingCallCount(), cloud.callLog(), dep.uploads.Load())
					}
					afterConfirmBytes, err := os.ReadFile(state.DefaultPath(dir))
					if err != nil {
						t.Fatal(err)
					}
					if !bytes.Equal(beforeBytes, afterConfirmBytes) {
						t.Fatalf("refusal mutated state.json (%s/%s/%s):\nbefore: %s\nafter:  %s", answeredMode, scenario, stage, beforeBytes, afterConfirmBytes)
					}
					sf, err := state.Read(state.DefaultPath(dir))
					if err != nil {
						t.Fatal(err)
					}
					if len(sf.AllPendingEngineDeployAttempts()) != 1 || len(sf.Deployments) != 0 {
						t.Fatalf("premature local recovery on refusal: attempts=%d deployments=%d", len(sf.AllPendingEngineDeployAttempts()), len(sf.Deployments))
					}
					wantAnswered := answeredMode == "true"
					if len(sf.LostFloatingIPs) != 1 || sf.LostFloatingIPs[0].Answered != wantAnswered {
						t.Fatalf("lost_floating_ips answered changed on refusal: %+v, want Answered=%t", sf.LostFloatingIPs, wantAnswered)
					}
				})
			}
		}

		if answeredMode != "true" {
			t.Run(answeredMode+"/unchanged_confirm_succeeds_and_marks_answered", func(t *testing.T) {
				r, cloud, dep, dir, beforeBytes := setupWorld(t, answeredMode, nil)
				ctx := WithDeployScope(context.Background(), "stdio")

				prevText, prevErr := r.handlers["deploy"](ctx, map[string]any{})
				if !prevErr {
					t.Fatalf("preview unexpectedly succeeded: %s", prevText)
				}
				tok1, _ := decode(t, prevText)["preview_token"].(string)
				if afterPreview, err := os.ReadFile(state.DefaultPath(dir)); err != nil || !bytes.Equal(beforeBytes, afterPreview) {
					t.Fatalf("preview mutated state.json: err=%v", err)
				}

				okText, okErr := r.handlers["deploy"](ctx, map[string]any{"confirmed": true, "preview_token": tok1})
				if okErr || decode(t, okText)["status"] != "ok" {
					t.Fatalf("unchanged confirm failed: %s (err=%t)", okText, okErr)
				}
				if _, fips := cloud.createCallCounts(); fips != 1 || dep.uploads.Load() != 1 {
					t.Fatalf("unchanged confirm counts = (fips=%d, uploads=%d), want (1, 1)", fips, dep.uploads.Load())
				}
				sf, err := state.Read(state.DefaultPath(dir))
				if err != nil {
					t.Fatal(err)
				}
				if len(sf.LostFloatingIPs) != 1 || !sf.LostFloatingIPs[0].Answered {
					t.Fatalf("lost_floating_ips after confirmed deploy = %+v, want Answered=true", sf.LostFloatingIPs)
				}
				if len(sf.AllPendingEngineDeployAttempts()) != 0 || len(sf.Deployments) != 1 {
					t.Fatalf("state after confirmed deploy: attempts=%d deployments=%d", len(sf.AllPendingEngineDeployAttempts()), len(sf.Deployments))
				}
			})
		}
	}

	// Temporary ListFloatingIPs unavailability at pre-check (call 3)
	// or giveFloatingIP (call 4) must refuse BEFORE commitReconciledDeploy and
	// before mutating lost_floating_ips[].answered.
	for _, failCall := range []int{3, 4} {
		t.Run(fmt.Sprintf("list_unavailable_call_%d_refuses_without_commit", failCall), func(t *testing.T) {
			r, cloud, dep, dir, beforeBytes := setupWorld(t, "false", nil)
			ctx := WithDeployScope(context.Background(), "stdio")

			prevText, prevErr := r.handlers["deploy"](ctx, map[string]any{})
			if !prevErr {
				t.Fatalf("preview unexpectedly succeeded: %s", prevText)
			}
			tok1, _ := decode(t, prevText)["preview_token"].(string)

			var failedOnce atomic.Bool
			cloud.hookMu.Lock()
			cloud.onListFIPsErr = func(call int) error {
				if call == failCall && failedOnce.CompareAndSwap(false, true) {
					return clierrors.New(clierrors.CodeAPIUnreachable, "temporary FIP list outage", "")
				}
				return nil
			}
			cloud.hookMu.Unlock()

			refusedText, refusedErr := r.handlers["deploy"](ctx, map[string]any{"confirmed": true, "preview_token": tok1})
			if !failedOnce.Load() {
				t.Fatalf("expected ListFloatingIPs outage injection on call %d", failCall)
			}
			if !refusedErr {
				t.Fatalf("confirm during FIP list outage unexpectedly succeeded: %s", refusedText)
			}
			refusedObj := decode(t, refusedText)
			tok2, _ := refusedObj["preview_token"].(string)
			if refusedObj["status"] != "confirmation_required" || len(tok2) != 32 || tok2 == tok1 {
				t.Fatalf("refusal = %s, want confirmation_required with fresh preview_token", refusedText)
			}
			if cloud.mutatingCallCount() != 0 || dep.uploads.Load() != 0 {
				t.Fatalf("outage refusal performed writes: mutations=%d uploads=%d", cloud.mutatingCallCount(), dep.uploads.Load())
			}
			if afterBytes, err := os.ReadFile(state.DefaultPath(dir)); err != nil || !bytes.Equal(beforeBytes, afterBytes) {
				t.Fatalf("outage refusal mutated state.json: err=%v\nbefore: %s\nafter:  %s", err, beforeBytes, afterBytes)
			}
			sf, err := state.Read(state.DefaultPath(dir))
			if err != nil {
				t.Fatal(err)
			}
			if len(sf.AllPendingEngineDeployAttempts()) != 1 || len(sf.Deployments) != 0 || sf.LostFloatingIPs[0].Answered {
				t.Fatalf("state after outage refusal = (attempts=%d deployments=%d answered=%t), want (1, 0, false)",
					len(sf.AllPendingEngineDeployAttempts()), len(sf.Deployments), sf.LostFloatingIPs[0].Answered)
			}
		})

		for _, authCode := range []string{clierrors.CodeAuthRequired, clierrors.CodeAuthFailed, clierrors.CodeAuthExpired} {
			t.Run(fmt.Sprintf("list_unavailable_call_%d_%s_refuses_without_commit", failCall, authCode), func(t *testing.T) {
				r, cloud, dep, dir, beforeBytes := setupWorld(t, "false", nil)
				ctx := WithDeployScope(context.Background(), "stdio")

				prevText, prevErr := r.handlers["deploy"](ctx, map[string]any{})
				if !prevErr {
					t.Fatalf("preview unexpectedly succeeded: %s", prevText)
				}
				tok1, _ := decode(t, prevText)["preview_token"].(string)

				var failedOnce atomic.Bool
				cloud.hookMu.Lock()
				cloud.onListFIPsErr = func(call int) error {
					if call == failCall && failedOnce.CompareAndSwap(false, true) {
						return clierrors.New(authCode, "cloud auth failed on FIP check", "")
					}
					return nil
				}
				cloud.hookMu.Unlock()

				refusedText, refusedErr := r.handlers["deploy"](ctx, map[string]any{"confirmed": true, "preview_token": tok1})
				if !failedOnce.Load() {
					t.Fatalf("expected %s injection on ListFloatingIPs call %d", authCode, failCall)
				}
				if !refusedErr {
					t.Fatalf("confirm during %s unexpectedly succeeded: %s", authCode, refusedText)
				}
				refusedObj := decode(t, refusedText)
				if refusedObj["reason"] != authCode {
					t.Fatalf("reason = %v, want %s: %s", refusedObj["reason"], authCode, refusedText)
				}
				if cloud.mutatingCallCount() != 0 || dep.connects.Load() != 0 || dep.uploads.Load() != 0 {
					t.Fatalf("auth failure performed writes/SSH: mutations=%d calls=%v connects=%d uploads=%d",
						cloud.mutatingCallCount(), cloud.callLog(), dep.connects.Load(), dep.uploads.Load())
				}
				if afterBytes, err := os.ReadFile(state.DefaultPath(dir)); err != nil || !bytes.Equal(beforeBytes, afterBytes) {
					t.Fatalf("auth failure mutated state.json: err=%v\nbefore: %s\nafter:  %s", err, beforeBytes, afterBytes)
				}
				sf, err := state.Read(state.DefaultPath(dir))
				if err != nil {
					t.Fatal(err)
				}
				if len(sf.AllPendingEngineDeployAttempts()) != 1 || len(sf.Deployments) != 0 || sf.LostFloatingIPs[0].Answered {
					t.Fatalf("state after %s = (attempts=%d deployments=%d answered=%t), want (1, 0, false)",
						authCode, len(sf.AllPendingEngineDeployAttempts()), len(sf.Deployments), sf.LostFloatingIPs[0].Answered)
				}
			})
		}
	}

	// If lost_floating_ips is atomically removed from state.json on disk during
	// the repeated ListFloatingIPs GET (calls 3 or 4) inside a confirmed deploy
	// while the cloud FIP list stays unchanged, deploy must reload state.json
	// under state.Lock, refuse with confirmation_required + fresh token, perform
	// 0 POST FIP / 0 SSH, keep deploy_attempts open (deployments=0), and keep the
	// removed lost_floating_ips absent (never overwriting fresher disk state).
	for _, removeCall := range []int{3, 4} {
		t.Run(fmt.Sprintf("concurrent_lost_fip_removed_during_list_call_%d_refuses_and_preserves_disk_state", removeCall), func(t *testing.T) {
			r, cloud, dep, dir, _ := setupWorld(t, "false", nil)
			ctx := WithDeployScope(context.Background(), "stdio")

			prevText, prevErr := r.handlers["deploy"](ctx, map[string]any{})
			if !prevErr {
				t.Fatalf("preview unexpectedly succeeded: %s", prevText)
			}
			tok1, _ := decode(t, prevText)["preview_token"].(string)

			var removed atomic.Bool
			var expectedDiskBytes []byte
			cloud.hookMu.Lock()
			cloud.onListFIPs = func(call int) {
				if call == removeCall && removed.CompareAndSwap(false, true) {
					statePath := state.DefaultPath(dir)
					sf, err := state.Read(statePath)
					if err != nil {
						return
					}
					sf.LostFloatingIPs = nil
					tmpPath := statePath + ".concurrent.tmp"
					if err := state.Write(tmpPath, sf); err != nil {
						return
					}
					if err := os.Rename(tmpPath, statePath); err != nil {
						return
					}
					expectedDiskBytes, _ = os.ReadFile(statePath)
				}
			}
			cloud.hookMu.Unlock()

			refusedText, refusedErr := r.handlers["deploy"](ctx, map[string]any{"confirmed": true, "preview_token": tok1})
			if !removed.Load() || len(expectedDiskBytes) == 0 {
				t.Fatalf("expected atomic lost_floating_ips removal on ListFloatingIPs call %d", removeCall)
			}
			if !refusedErr {
				t.Fatalf("confirm after concurrent lost_floating_ips removal succeeded: %s", refusedText)
			}
			refusedObj := decode(t, refusedText)
			tok2, _ := refusedObj["preview_token"].(string)
			if refusedObj["status"] != "confirmation_required" || len(tok2) != 32 || tok2 == tok1 {
				t.Fatalf("refusal = %s, want confirmation_required with fresh preview_token", refusedText)
			}
			if cloud.mutatingCallCount() != 0 || dep.connects.Load() != 0 || dep.uploads.Load() != 0 {
				t.Fatalf("refusal performed writes/SSH: mutations=%d calls=%v connects=%d uploads=%d",
					cloud.mutatingCallCount(), cloud.callLog(), dep.connects.Load(), dep.uploads.Load())
			}
			afterBytes, err := os.ReadFile(state.DefaultPath(dir))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(expectedDiskBytes, afterBytes) {
				t.Fatalf("stale in-memory state overwrote fresher state.json:\nwant: %s\ngot:  %s", expectedDiskBytes, afterBytes)
			}
			sf, err := state.Read(state.DefaultPath(dir))
			if err != nil {
				t.Fatal(err)
			}
			if len(sf.AllPendingEngineDeployAttempts()) != 1 || len(sf.Deployments) != 0 || len(sf.LostFloatingIPs) != 0 {
				t.Fatalf("state after refusal = (attempts=%d deployments=%d lost_fips=%d), want (1, 0, 0)",
					len(sf.AllPendingEngineDeployAttempts()), len(sf.Deployments), len(sf.LostFloatingIPs))
			}

			// Re-confirming with the refreshed token succeeds without resurrecting the deleted receipt.
			okText, okErr := r.handlers["deploy"](ctx, map[string]any{"confirmed": true, "preview_token": tok2})
			if okErr || decode(t, okText)["status"] != "ok" {
				t.Fatalf("re-confirm after concurrent removal failed: %s (err=%t)", okText, okErr)
			}
			if _, fips := cloud.createCallCounts(); fips != 1 || dep.uploads.Load() != 1 {
				t.Fatalf("re-confirm counts = (fips=%d, uploads=%d), want (1, 1)", fips, dep.uploads.Load())
			}
			sfFinal, err := state.Read(state.DefaultPath(dir))
			if err != nil {
				t.Fatal(err)
			}
			if len(sfFinal.AllPendingEngineDeployAttempts()) != 0 || len(sfFinal.Deployments) != 1 || len(sfFinal.LostFloatingIPs) != 0 {
				t.Fatalf("final state = (attempts=%d deployments=%d lost_fips=%d), want (0, 1, 0)",
					len(sfFinal.AllPendingEngineDeployAttempts()), len(sfFinal.Deployments), len(sfFinal.LostFloatingIPs))
			}
		})
	}

	// When a previously shown LostFIPAsk disappears while the selected FIP name
	// stays identical, symmetric LostFIPAsk comparison refuses with confirmation_required,
	// 0 POST FIP, open deploy_attempts, empty deployments.
	t.Run("lost_fip_ask_disappeared_with_same_fip_choice_refuses", func(t *testing.T) {
		// Occupy baseFIP in cloud so even if the lost_floating_ips mark is marked
		// answered (making LostFIPAsk disappear: non-empty -> empty), FreeName
		// still selects the exact same nextName (fip-<vmID>-r1).
		r, cloud, dep, dir, _ := setupWorld(t, "false", []faultFIP{{
			ID:    "fip-unrelated-base",
			Name:  baseFIP,
			IP:    "203.0.113.199",
			State: "in_use",
			VMID:  "vm-unrelated",
		}})
		ctx := WithDeployScope(context.Background(), "stdio")

		prevText, prevErr := r.handlers["deploy"](ctx, map[string]any{})
		if !prevErr {
			t.Fatalf("preview unexpectedly succeeded: %s", prevText)
		}
		prevObj := decode(t, prevText)
		tok1, _ := prevObj["preview_token"].(string)
		wantName := provision.NextFIPName(baseFIP, 1)
		if prevObj["floating_ip_name"] != wantName {
			t.Fatalf("preview floating_ip_name = %v, want %q: %s", prevObj["floating_ip_name"], wantName, prevText)
		}

		// Mark lost_floating_ips[0].answered=true on disk during call 2 (inside
		// deployFloatingIPChangedSincePreview after it already read state.json)
		// so deployFloatingIPChangedSincePreview passes through to Engine.Deploy,
		// and Engine.Deploy's own symmetric LostFIPAsk check must catch the
		// non-empty -> empty transition even though the FIP name (wantName) is unchanged.
		var flipped atomic.Bool
		cloud.hookMu.Lock()
		cloud.onListFIPs = func(call int) {
			if call == 2 && flipped.CompareAndSwap(false, true) {
				sf, err := state.Read(state.DefaultPath(dir))
				if err == nil && len(sf.LostFloatingIPs) == 1 {
					sf.LostFloatingIPs[0].Answered = true
					_ = state.Write(state.DefaultPath(dir), sf)
				}
			}
		}
		cloud.hookMu.Unlock()

		refusedText, refusedErr := r.handlers["deploy"](ctx, map[string]any{"confirmed": true, "preview_token": tok1})
		if !flipped.Load() {
			t.Fatal("expected LostFIPAsk disappearance injection to fire on call 2 before Engine.Deploy")
		}
		if !refusedErr {
			t.Fatalf("confirm after LostFIPAsk disappeared unexpectedly succeeded: %s", refusedText)
		}
		refusedObj := decode(t, refusedText)
		tok2, _ := refusedObj["preview_token"].(string)
		if refusedObj["status"] != "confirmation_required" || len(tok2) != 32 || tok2 == tok1 {
			t.Fatalf("refusal = %s, want confirmation_required with fresh preview_token", refusedText)
		}
		if cloud.mutatingCallCount() != 0 || dep.uploads.Load() != 0 {
			t.Fatalf("LostFIPAsk disappearance performed writes: mutations=%d calls=%v uploads=%d", cloud.mutatingCallCount(), cloud.callLog(), dep.uploads.Load())
		}
		sf, err := state.Read(state.DefaultPath(dir))
		if err != nil {
			t.Fatal(err)
		}
		if len(sf.AllPendingEngineDeployAttempts()) != 1 || len(sf.Deployments) != 0 {
			t.Fatalf("state after LostFIPAsk disappearance = (attempts=%d deployments=%d), want (1, 0)",
				len(sf.AllPendingEngineDeployAttempts()), len(sf.Deployments))
		}
	})
}

func TestDeployNewVMFloatingIPListErrorAtConfirmation(t *testing.T) {
	// Fail either the consent check or the final lookup just before reserve.
	for _, failAt := range []int{2, 3} {
		t.Run(fmt.Sprintf("read_%d", failAt), func(t *testing.T) {
			cloud := &recoveryFIPDriftCloud{faultCloud: &faultCloud{}, onListFIPsErr: func(call int) error {
				if call == failAt {
					return clierrors.New(clierrors.CodeAPIError, "floating IP list failed", "")
				}
				return nil
			}}
			r, _ := portRegistry(t, cloud, `["8080:80"]`)
			ctx := WithDeployScope(t.Context(), "stdio")
			preview, _ := r.handlers["deploy"](ctx, map[string]any{})
			token, _ := decode(t, preview)["preview_token"].(string)
			if token == "" {
				t.Fatalf("missing preview token: %s", preview)
			}
			text, isErr := r.handlers["deploy"](ctx, map[string]any{"confirmed": true, "preview_token": token})
			answer := decode(t, text)
			if !isErr || answer["reason"] != clierrors.CodeAPIError || answer["preview_token"] != nil || answer["status"] == "confirmation_required" {
				t.Errorf("expected API_ERROR without a new preview: %s", text)
			}
			if cloud.mutatingCallCount() != 0 {
				t.Errorf("unexpected writes: %v", cloud.callLog())
			}
		})
	}
}
