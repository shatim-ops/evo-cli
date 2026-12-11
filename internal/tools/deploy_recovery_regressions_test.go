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

	"github.com/shatim-ops/evo-cli/internal/compose"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/output"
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
		if !errA || decode(t, prevA)["vm_id"] != "vm-a" {
			t.Fatalf("preview A = %s (err=%t), want confirmation_required vm-a", prevA, errA)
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
		if !errB || decode(t, prevB)["vm_id"] != "vm-b" {
			t.Fatalf("preview B = %s (err=%t), want confirmation_required vm-b", prevB, errB)
		}

		// 3. Confirmation (which could be for A) MUST NOT silently apply to B:
		// must require a fresh unambiguous preview with 0 writes/SSH/uploads.
		staleText, staleErr := r.handlers["deploy"](ctx, map[string]any{"confirmed": true})
		if !staleErr {
			t.Fatalf("ambiguous confirmation succeeded after overlapping same-session previews: %s", staleText)
		}
		stale := decode(t, staleText)
		if stale["status"] != "confirmation_required" || stale["vm_id"] != "vm-b" || stale["target_changed_since_consent"] != true {
			t.Fatalf("ambiguous confirm = %s, want confirmation_required vm-b target_changed_since_consent=true", staleText)
		}
		if cloud.createCalls != 0 || cloud.fipCreates != 0 || cloud.addedRules != 0 || dep.connects != 0 || dep.uploads != 0 {
			t.Fatalf("ambiguous confirm mutated resources: create=%d fip=%d rules=%d connect=%d upload=%d",
				cloud.createCalls, cloud.fipCreates, cloud.addedRules, dep.connects, dep.uploads)
		}

		// 4. Re-confirming the single refreshed preview for vm-b succeeds.
		okText, okErr := r.handlers["deploy"](ctx, map[string]any{"confirmed": true})
		if okErr || decode(t, okText)["status"] != "ok" {
			t.Fatalf("re-confirmed deploy after refreshed preview failed: %s (err=%t)", okText, okErr)
		}
	})

	t.Run("cidr_change_between_preview_and_confirm_requires_new_preview", func(t *testing.T) {
		r, _, _, cloud, dep, _ := setup(t)
		ctx := WithDeployScope(context.Background(), "http:cidr-check")

		// 1. Preview with restricted CIDR 10.0.0.0/8.
		prevText, prevErr := r.handlers["deploy"](ctx, map[string]any{"cidr": "10.0.0.0/8"})
		if !prevErr || decode(t, prevText)["status"] != "confirmation_required" {
			t.Fatalf("preview with cidr = %s (err=%t), want confirmation_required", prevText, prevErr)
		}

		// 2. Confirm with wider CIDR (0.0.0.0/0 / omitted): must require a fresh preview with 0 writes/rules/SSH.
		staleText, staleErr := r.handlers["deploy"](ctx, map[string]any{"confirmed": true, "cidr": "0.0.0.0/0"})
		if !staleErr {
			t.Fatalf("confirmation with changed cidr succeeded: %s", staleText)
		}
		stale := decode(t, staleText)
		if stale["status"] != "confirmation_required" || stale["target_changed_since_consent"] != true {
			t.Fatalf("changed cidr answer = %s, want confirmation_required target_changed_since_consent=true", staleText)
		}
		if cloud.createCalls != 0 || cloud.fipCreates != 0 || cloud.addedRules != 0 || dep.connects != 0 || dep.uploads != 0 {
			t.Fatalf("changed cidr mutated resources: create=%d fip=%d rules=%d connect=%d upload=%d",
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
		if !prevErr || decode(t, prevText)["status"] != "confirmation_required" {
			t.Fatalf("create preview = %s (err=%t), want confirmation_required", prevText, prevErr)
		}
		eng, err := newEng(nil)
		if err != nil {
			t.Fatal(err)
		}
		pinKey := r.deployPinKey(ctx, map[string]any{}, eng)
		if _, st := loadPersistedDeployPin(pinKey.stateDir, pinKey.diskKey()); st != deployPinDiskFound {
			t.Fatalf("disk pin status after preview = %v, want deployPinDiskFound", st)
		}

		// 2. First confirmed create consumes both in-memory pin and persisted disk entry.
		okText, okErr := r.handlers["deploy"](ctx, map[string]any{"confirmed": true})
		if okErr || decode(t, okText)["status"] != "ok" {
			t.Fatalf("first confirmed create = %s (err=%t), want ok", okText, okErr)
		}
		if cloud.createCalls != 1 {
			t.Fatalf("createCalls after first confirm = %d, want 1", cloud.createCalls)
		}
		if _, st := loadPersistedDeployPin(pinKey.stateDir, pinKey.diskKey()); st != deployPinDiskMissing {
			t.Fatalf("disk pin status after takeDeployTarget = %v, want deployPinDiskMissing", st)
		}

		// Reset state so a second create would otherwise start another VM.
		if err := state.Write(state.DefaultPath(dir), &state.File{Version: state.CurrentVersion}); err != nil {
			t.Fatal(err)
		}

		// 3. Second confirm on the same registry without a fresh preview must fail closed.
		dupText, dupErr := r.handlers["deploy"](ctx, map[string]any{"confirmed": true})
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
func (c *createConfirmMCPCloud) GetFloatingIP(_ context.Context, id string) (*provision.FloatingIP, error) {
	return &provision.FloatingIP{
		ID:        id,
		IPAddress: "203.0.113.55",
		State:     "in_use",
		VM:        json.RawMessage(`{"id":"vm-created"}`),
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
				text, isErr := r.handlers["provision"](context.Background(), map[string]any{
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
