// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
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
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/login"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

type cliErrEnvelope struct {
	Error struct {
		Code    int            `json:"code"`
		Reason  string         `json:"reason"`
		Message string         `json:"message"`
		Hint    string         `json:"hint"`
		Details map[string]any `json:"details"`
	} `json:"error"`
}

func decodeCLIErrEnv(t *testing.T, errOut string) cliErrEnvelope {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(errOut), "\n")
	last := lines[len(lines)-1]
	var env cliErrEnvelope
	if err := json.Unmarshal([]byte(last), &env); err != nil {
		t.Fatalf("decode CLI error envelope: %v\nstderr=%s", err, errOut)
	}
	return env
}

type cliLateCollisionCloud struct {
	provision.CloudAPI
	mu            sync.Mutex
	baseFIPName   string
	occupied      bool
	deletedVMID   string
	createdVMID   string
	capturedPass  string
	vmPosts       atomic.Int32
	fipPosts      atomic.Int32
	onAfterVM     func()
	onAfterFIP    func()
	persistAtStep string
}

func (c *cliLateCollisionCloud) ListFloatingIPs(context.Context, string) ([]*provision.FloatingIP, error) {
	c.mu.Lock()
	occ := c.occupied
	name := c.baseFIPName
	c.mu.Unlock()
	if !occ {
		return nil, nil
	}
	return []*provision.FloatingIP{{
		ID:        "00000000-0000-4000-8000-000000000771",
		Name:      name,
		IPAddress: "198.51.100.91",
		State:     "in_use",
		VM:        json.RawMessage(`{"id":"00000000-0000-4000-8000-000000000772"}`),
	}}, nil
}

func (c *cliLateCollisionCloud) ListVMsInProject(context.Context, string) ([]*provision.VM, error) {
	c.mu.Lock()
	vmID := c.createdVMID
	delID := c.deletedVMID
	c.mu.Unlock()
	if vmID == "" || vmID == delID {
		return nil, nil
	}
	return []*provision.VM{{
		ID:        vmID,
		Name:      strings.TrimSuffix(c.baseFIPName, "-fip"),
		Status:    "running",
		CreatedAt: time.Now(),
	}}, nil
}

func (c *cliLateCollisionCloud) CreateVM(_ context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
	n := c.vmPosts.Add(1)
	id := "00000000-0000-4000-8000-00000000080" + string(rune('0'+n))
	c.mu.Lock()
	c.createdVMID = id
	if pw := req.ImageMetadata["linux_password"]; pw != "" {
		c.capturedPass = pw
	}
	if c.persistAtStep == "" {
		c.occupied = true
	}
	c.mu.Unlock()
	if c.onAfterVM != nil {
		c.onAfterVM()
	}
	return &provision.VM{
		ID:        id,
		Name:      req.Name,
		Status:    "running",
		CreatedAt: time.Now(),
	}, nil
}

func (c *cliLateCollisionCloud) GetVM(_ context.Context, id string) (*provision.VM, error) {
	c.mu.Lock()
	del := c.deletedVMID
	c.mu.Unlock()
	if del != "" && id == del {
		return nil, clerrors.New(clerrors.CodeVMNotFound, "vm not found", "")
	}
	return &provision.VM{
		ID:        id,
		Name:      strings.TrimSuffix(c.baseFIPName, "-fip"),
		Status:    "running",
		CreatedAt: time.Now(),
	}, nil
}

func (c *cliLateCollisionCloud) GetVMDetail(_ context.Context, id string) (*provision.VMDetail, error) {
	if c.persistAtStep == "before_fip" && c.onAfterFIP != nil {
		c.onAfterFIP()
	}
	return &provision.VMDetail{
		ID:    id,
		State: "running",
		Interfaces: []provision.VMInterface{{
			ID:      "00000000-0000-4000-8000-000000000811",
			Primary: true,
			State:   "created",
		}},
	}, nil
}

func (c *cliLateCollisionCloud) CreateFloatingIP(_ context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	n := c.fipPosts.Add(1)
	f := &provision.FloatingIP{
		ID:          "00000000-0000-4000-8000-00000000082" + string(rune('0'+n)),
		Name:        req.Name,
		Description: req.Description,
		IPAddress:   "203.0.113.188",
		State:       "in_use",
		Interface:   json.RawMessage(`{"id":"00000000-0000-4000-8000-000000000811"}`),
	}
	if c.persistAtStep == "after_fip" && c.onAfterFIP != nil {
		c.onAfterFIP()
	}
	return f, nil
}

func (c *cliLateCollisionCloud) GetFloatingIP(_ context.Context, id string) (*provision.FloatingIP, error) {
	return &provision.FloatingIP{
		ID:        id,
		IPAddress: "203.0.113.188",
		State:     "in_use",
		Interface: json.RawMessage(`{"id":"00000000-0000-4000-8000-000000000811"}`),
	}, nil
}

// When a late floating IP collision triggers reconfirmation in CLI
// 'evo deploy apply' and the created VM disappears before reconfirmation,
// retrying with the issued --confirm-preview token (even without --vm-id)
// must refuse with VM_NOT_FOUND and send 0 new POST /vms.
func TestDeployApplyCLI_TargetVMDisappearsAfterLateFIPCollision_RefusesWithToken(t *testing.T) {
	world := withParityWorld(t)
	ownerKey, err := deployplan.ParseOwnerPublicKey("ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl test@example")
	if err != nil {
		t.Fatal(err)
	}
	plan := &deployplan.Plan{
		PlanID:    "plan-101010101010",
		CreatedAt: time.Now().Add(-time.Minute),
		ExpiresAt: time.Now().Add(time.Hour),
		ProjectID: pvProject,
		Product:   "app",
		VM: deployplan.VMSpec{
			Name:   "gone-cli-vm",
			Flavor: deployplan.FlavorSpec{ID: "f1", Name: "low-1-1", VCPUs: 1, RAMGB: 1},
			Image:  deployplan.RefSpec{ID: "i1", Name: "Ubuntu-24.04"},
			Zone:   deployplan.RefSpec{ID: "z1", Name: "ru.AZ-1"},
			Disk:   deployplan.DiskSpec{SizeGB: 10, Type: "SSD"},
		},
		Network: deployplan.NetworkSpec{
			SubnetID:        "sub-1",
			SecurityGroupID: "sg-1",
			FloatingIP:      true,
		},
		SSH:          deployplan.SSHSpec{Login: "user1"},
		PublicKey:    ownerKey,
		CallerSSHKey: true,
		MetaStatic:   map[string]string{"public_key": ownerKey},
	}
	if err := deployplan.Save(world.dir, plan); err != nil {
		t.Fatal(err)
	}

	cloud := &cliLateCollisionCloud{
		baseFIPName: "gone-cli-vm-fip",
	}
	base := toolEngine
	toolEngine = func(over map[string]any) (*engine.Engine, error) {
		e, err := base(over)
		if err != nil {
			return nil, err
		}
		cloud.CloudAPI = e.Cloud
		e.Cloud = cloud
		return e, nil
	}
	t.Cleanup(func() { toolEngine = base })

	// Step 1: apply creates 1 VM, then hits late FIP collision -> exit 3 with vm_id + preview_token.
	code, out, errOut := runCLI(t, "", "--json", "deploy", "apply", plan.PlanID, "--yes")
	if code != clerrors.ExitConfirmationRequired {
		t.Fatalf("step 1 exit = %d, want %d\nstdout=%s\nstderr=%s", code, clerrors.ExitConfirmationRequired, out, errOut)
	}
	env1 := decodeCLIErrEnv(t, errOut)
	tok1, _ := env1.Error.Details["preview_token"].(string)
	vmID, _ := env1.Error.Details["vm_id"].(string)
	if tok1 == "" || vmID == "" {
		t.Fatalf("step 1 missing token or vm_id: %s", errOut)
	}
	if cloud.vmPosts.Load() != 1 || cloud.fipPosts.Load() != 0 {
		t.Fatalf("step 1 writes = (vm=%d, fip=%d), want (1, 0)", cloud.vmPosts.Load(), cloud.fipPosts.Load())
	}

	// Step 2: VM disappears in the cloud before confirmation.
	cloud.mu.Lock()
	cloud.deletedVMID = vmID
	cloud.mu.Unlock()

	// Step 3: fresh CLI process retries with issued --confirm-preview token (no --vm-id).
	code, out, errOut = runCLI(t, "", "--json", "deploy", "apply", plan.PlanID, "--confirm-preview", tok1, "--yes")
	if code == 0 {
		t.Fatalf("expected refusal when target VM disappeared, got exit 0:\nstdout=%s\nstderr=%s", out, errOut)
	}
	env2 := decodeCLIErrEnv(t, errOut)
	if env2.Error.Reason != clerrors.CodeVMNotFound {
		t.Fatalf("reason = %q, want %q\nstderr=%s", env2.Error.Reason, clerrors.CodeVMNotFound, errOut)
	}
	if cloud.vmPosts.Load() != 1 {
		t.Fatalf("vmPosts = %d, want 1 (0 new POST /vms)", cloud.vmPosts.Load())
	}
	if cloud.fipPosts.Load() != 0 {
		t.Fatalf("fipPosts = %d, want 0", cloud.fipPosts.Load())
	}
}

// In personal CLI mode with a password-based image, a successful POST /vms
// followed by a late FIP collision must never put the password into preview,
// stderr, or plan JSON, and confirming the updated preview must preserve
// owner access via the 0600 vm-access file.
func TestDeployApplyCLI_PersonalPassword_LateFIPCollisionPreservesAccess(t *testing.T) {
	world := withParityWorld(t)
	t.Setenv(config.EnvConfigDir, filepath.Join(world.dir, "config", "evo"))
	if err := (loginStore{name: config.DefaultProfile}).Save(login.ForMe, login.Saved{
		KeyID:  "personal-key",
		Secret: "personal-secret",
	}); err != nil {
		t.Fatal(err)
	}

	plan := &deployplan.Plan{
		PlanID:     "plan-202020202020",
		CreatedAt:  time.Now().Add(-time.Minute),
		ExpiresAt:  time.Now().Add(time.Hour),
		ProjectID:  pvProject,
		Product:    "app",
		MetaFields: []string{"linux_password"},
		VM: deployplan.VMSpec{
			Name:   "pw-cli-vm",
			Flavor: deployplan.FlavorSpec{ID: "f1", Name: "low-1-1", VCPUs: 1, RAMGB: 1},
			Image:  deployplan.RefSpec{ID: "i1", Name: "Ubuntu-24.04"},
			Zone:   deployplan.RefSpec{ID: "z1", Name: "ru.AZ-1"},
			Disk:   deployplan.DiskSpec{SizeGB: 10, Type: "SSD"},
		},
		Network: deployplan.NetworkSpec{
			SubnetID:        "sub-1",
			SecurityGroupID: "sg-1",
			FloatingIP:      true,
		},
		SSH: deployplan.SSHSpec{Login: "user1"},
	}
	if err := deployplan.Save(world.dir, plan); err != nil {
		t.Fatal(err)
	}

	cloud := &cliLateCollisionCloud{
		baseFIPName: "pw-cli-vm-fip",
	}
	base := toolEngine
	toolEngine = func(over map[string]any) (*engine.Engine, error) {
		e, err := base(over)
		if err != nil {
			return nil, err
		}
		cloud.CloudAPI = e.Cloud
		e.Cloud = cloud
		return e, nil
	}
	t.Cleanup(func() { toolEngine = base })

	code, out, errOut := runCLI(t, "", "--json", "deploy", "apply", plan.PlanID, "--yes")
	if !config.VMAccessSupported() {
		if code == 0 {
			t.Fatalf("unsupported platform must refuse password-only personal CLI before POST /vms, got exit 0:\nstdout=%s\nstderr=%s", out, errOut)
		}
		env := decodeCLIErrEnv(t, errOut)
		if env.Error.Reason != clerrors.CodeConfigInvalid || cloud.vmPosts.Load() != 0 || cloud.fipPosts.Load() != 0 {
			t.Fatalf("unsupported platform: reason=%q vmPosts=%d fipPosts=%d stderr=%s",
				env.Error.Reason, cloud.vmPosts.Load(), cloud.fipPosts.Load(), errOut)
		}
		return
	}
	if code != clerrors.ExitConfirmationRequired {
		t.Fatalf("step 1 exit = %d, want %d\nstdout=%s\nstderr=%s", code, clerrors.ExitConfirmationRequired, out, errOut)
	}
	cloud.mu.Lock()
	pw := cloud.capturedPass
	cloud.mu.Unlock()
	if pw == "" {
		t.Fatal("expected generated password in CreateVM request")
	}
	if strings.Contains(out+errOut, pw) {
		t.Fatalf("raw password leaked in step 1 output")
	}
	planRaw, err := os.ReadFile(filepath.Join(config.DataDir(world.dir), "plans", plan.PlanID+".json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(planRaw), pw) {
		t.Fatalf("raw password leaked into saved plan JSON")
	}
	env1 := decodeCLIErrEnv(t, errOut)
	tok1, _ := env1.Error.Details["preview_token"].(string)
	if tok1 == "" {
		t.Fatalf("step 1 missing preview_token:\n%s", errOut)
	}

	// Confirm the updated preview in a fresh CLI invocation -> preserves access_file.
	code, out, errOut = runCLI(t, "", "--json", "deploy", "apply", plan.PlanID, "--confirm-preview", tok1, "--yes")
	if code != 0 {
		t.Fatalf("step 2 exit = %d, want 0\nstdout=%s\nstderr=%s", code, out, errOut)
	}
	var res map[string]any
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("decode step 2 json: %v\n%s", err, out)
	}
	relPath, _ := res["access_file"].(string)
	if relPath == "" {
		t.Fatalf("step 2 lost owner access_file:\n%s", out)
	}
	absPath := filepath.Join(config.Dir(), relPath)
	info, err := os.Stat(absPath)
	if err != nil {
		t.Fatalf("stat %s: %v", absPath, err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("access_file mode = %04o, want 0600", info.Mode().Perm())
	}
	got, err := os.ReadFile(absPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(got)) != pw {
		t.Fatalf("stored password does not match generated VM password")
	}
}

// Continuation / adopt previews in both RU and EN (text and JSON, CLI and MCP)
// must indicate continuing the existing VM instead of claiming a new VM and
// boot disk will be created.
func TestContinueVMPreview_TextAndJSON_RUAndEN(t *testing.T) {
	origLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(origLang) })

	for _, tc := range []struct {
		lang        string
		wantSummary string
		wantNoText  []string
		wantMCPMsg  string
	}{
		{
			lang:        i18n.RU,
			wantSummary: "продолжить существующую ВМ",
			wantNoText:  []string{"создать ВМ ", "Будет создано: ВМ "},
			wantMCPMsg:  "существующую ВМ",
		},
		{
			lang:        i18n.EN,
			wantSummary: "continue existing VM",
			wantNoText:  []string{"create VM ", "Will create: VM "},
			wantMCPMsg:  "existing VM",
		},
	} {
		t.Run("lang_"+tc.lang, func(t *testing.T) {
			world := withParityWorld(t)
			t.Setenv("EVO_LANG", tc.lang)
			i18n.SetLang(tc.lang)

			ownerKey, err := deployplan.ParseOwnerPublicKey("ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl test@example")
			if err != nil {
				t.Fatal(err)
			}
			vmID := "00000000-0000-4000-8000-000000000901"
			plan := &deployplan.Plan{
				PlanID:       "plan-303030303030",
				CreatedAt:    time.Now().Add(-time.Minute),
				ExpiresAt:    time.Now().Add(time.Hour),
				ProjectID:    pvProject,
				Product:      "app",
				PublicKey:    ownerKey,
				CallerSSHKey: true,
				MetaStatic:   map[string]string{"public_key": ownerKey},
				VM: deployplan.VMSpec{
					Name:   "cont-vm",
					Flavor: deployplan.FlavorSpec{ID: "f1", Name: "low-1-1", VCPUs: 1, RAMGB: 1},
					Image:  deployplan.RefSpec{ID: "i1", Name: "Ubuntu-24.04"},
					Zone:   deployplan.RefSpec{ID: "z1", Name: "ru.AZ-1"},
					Disk:   deployplan.DiskSpec{SizeGB: 10, Type: "SSD"},
				},
				Network: deployplan.NetworkSpec{
					SubnetID:        "sub-1",
					SecurityGroupID: "sg-1",
					FloatingIP:      true,
				},
				SSH: deployplan.SSHSpec{Login: "user1"},
			}
			if err := deployplan.Save(world.dir, plan); err != nil {
				t.Fatal(err)
			}
			sf := &state.File{Version: state.CurrentVersion}
			sf.UpsertDeployment(state.DeploymentRecord{
				ID:        vmID,
				VMID:      vmID,
				VMName:    "cont-vm",
				PlanID:    plan.PlanID,
				Source:    state.SourceDeployApply,
				ProjectID: pvProject,
				Region:    "z1",
				Status:    "creating",
				CreatedAt: time.Now().Add(-time.Minute),
			})
			if err := state.Write(state.DefaultPath(world.dir), sf); err != nil {
				t.Fatal(err)
			}

			cloud := &cliLateCollisionCloud{
				baseFIPName: "cont-vm-fip",
				createdVMID: vmID,
			}
			base := toolEngine
			toolEngine = func(over map[string]any) (*engine.Engine, error) {
				e, err := base(over)
				if err != nil {
					return nil, err
				}
				cloud.CloudAPI = e.Cloud
				e.Cloud = cloud
				return e, nil
			}
			t.Cleanup(func() { toolEngine = base })

			// 1. CLI 'evo deploy apply <plan> --dry-run' (text)
			code, out, errOut := runCLI(t, "", "deploy", "apply", plan.PlanID, "--dry-run")
			if code != 0 {
				t.Fatalf("deploy apply --dry-run text exit=%d\nstdout=%s\nstderr=%s", code, out, errOut)
			}
			combined := out + errOut
			if !strings.Contains(combined, tc.wantSummary) {
				t.Errorf("deploy apply text dry-run missing %q:\n%s", tc.wantSummary, combined)
			}
			for _, bad := range tc.wantNoText {
				if strings.Contains(combined, bad) {
					t.Errorf("deploy apply text dry-run must not contain %q:\n%s", bad, combined)
				}
			}

			// 2. CLI 'evo deploy apply <plan> --dry-run --json' (D6: --json always uses English)
			code, out, errOut = runCLI(t, "", "--json", "deploy", "apply", plan.PlanID, "--dry-run")
			if code != 0 {
				t.Fatalf("deploy apply --dry-run --json exit=%d\nstdout=%s\nstderr=%s", code, out, errOut)
			}
			var dryEnv struct {
				Preview struct {
					Summary string   `json:"summary"`
					Lines   []string `json:"lines"`
				} `json:"preview"`
			}
			if err := json.Unmarshal([]byte(out), &dryEnv); err != nil {
				t.Fatalf("decode deploy apply dry-run json: %v\n%s", err, out)
			}
			if !strings.Contains(dryEnv.Preview.Summary, "continue existing VM") {
				t.Errorf("deploy apply JSON preview.summary = %q, want %q", dryEnv.Preview.Summary, "continue existing VM")
			}
			joinedLines := strings.Join(dryEnv.Preview.Lines, "\n")
			for _, bad := range []string{"create VM ", "Will create: VM ", "создать ВМ ", "Будет создано: ВМ "} {
				if strings.Contains(dryEnv.Preview.Summary+"\n"+joinedLines, bad) {
					t.Errorf("deploy apply JSON preview must not contain %q:\nsummary=%q\nlines=%s", bad, dryEnv.Preview.Summary, joinedLines)
				}
			}

			// 3. MCP deploy_apply continuation preview JSON
			reg := newRegistry()
			tool, ok := reg.Lookup("deploy_apply")
			if !ok {
				t.Fatal("deploy_apply tool not found")
			}
			mcpText, _ := tool.Handler(context.Background(), map[string]any{"plan_id": plan.PlanID})
			var mcpResp struct {
				Message string `json:"message"`
				VMID    string `json:"vm_id"`
				Preview struct {
					AdoptingVMID string `json:"adopting_vm_id"`
				} `json:"preview"`
			}
			if err := json.Unmarshal([]byte(mcpText), &mcpResp); err != nil {
				t.Fatalf("decode MCP deploy_apply preview: %v\n%s", err, mcpText)
			}
			if mcpResp.VMID != vmID || mcpResp.Preview.AdoptingVMID != vmID {
				t.Errorf("MCP deploy_apply preview vm_id=%q adopting_vm_id=%q, want %q", mcpResp.VMID, mcpResp.Preview.AdoptingVMID, vmID)
			}
			if !strings.Contains(mcpResp.Message, tc.wantMCPMsg) {
				t.Errorf("MCP deploy_apply message = %q, want %q", mcpResp.Message, tc.wantMCPMsg)
			}

			// 4. Provision continuation preview via ShowCreatePreview / createPreview (same path as evo vm create --wait=false -> --dry-run)
			provResp := map[string]any{
				"vm_id":  vmID,
				"adopts": map[string]any{"vm_id": vmID, "vm_status": "creating"},
				"preview": map[string]any{
					"resource":  "vm",
					"name":      "cont-prov",
					"public_ip": true,
					"vm": map[string]any{
						"name":   "cont-prov",
						"flavor": map[string]any{"name": "low-1-1"},
						"disk":   map[string]any{"size_gb": 10},
					},
				},
			}
			p, ok := createPreview("provision", provResp)
			if !ok {
				t.Fatal("createPreview(provision) returned false")
			}
			if !strings.Contains(p.Summary, tc.wantSummary) {
				t.Errorf("provision continuation summary = %q, want %q", p.Summary, tc.wantSummary)
			}
			provLines := strings.Join(p.Lines, "\n")
			for _, bad := range tc.wantNoText {
				if strings.Contains(p.Summary+"\n"+provLines, bad) {
					t.Errorf("provision continuation preview must not contain %q:\nsummary=%q\nlines=%s", bad, p.Summary, provLines)
				}
			}
		})
	}
}

// In CLI 'evo deploy apply --yes --json', a persistErr must report CLI commands
// ('evo vpc fips' and 'evo deploy apply <plan-id>') in error.hint in both EN
// and RU, and must not falsely claim the VM is absent from state.
func TestDeployApplyCLI_PersistErrHintAndMessage_RUAndEN(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("chmod read-only state dir check requires Unix")
	}
	origLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(origLang) })

	for _, tc := range []struct {
		lang       string
		falseClaim string
	}{
		{lang: i18n.EN, falseClaim: "is not in the state either"},
		{lang: i18n.RU, falseClaim: "тоже нет в state"},
	} {
		for _, jsonMode := range []bool{true, false} {
			modeName := "text"
			if jsonMode {
				modeName = "json"
			}
			t.Run("lang_"+tc.lang+"_"+modeName, func(t *testing.T) {
				world := withParityWorld(t)
				t.Setenv("EVO_LANG", tc.lang)
				i18n.SetLang(tc.lang)

				ownerKey, err := deployplan.ParseOwnerPublicKey("ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl test@example")
				if err != nil {
					t.Fatal(err)
				}
				plan := &deployplan.Plan{
					PlanID:       "plan-404040404040",
					CreatedAt:    time.Now().Add(-time.Minute),
					ExpiresAt:    time.Now().Add(time.Hour),
					ProjectID:    pvProject,
					Product:      "app",
					PublicKey:    ownerKey,
					CallerSSHKey: true,
					MetaStatic:   map[string]string{"public_key": ownerKey},
					VM: deployplan.VMSpec{
						Name:   "hint-cli-vm",
						Flavor: deployplan.FlavorSpec{ID: "f1", Name: "low-1-1", VCPUs: 1, RAMGB: 1},
						Image:  deployplan.RefSpec{ID: "i1", Name: "Ubuntu-24.04"},
						Zone:   deployplan.RefSpec{ID: "z1", Name: "ru.AZ-1"},
						Disk:   deployplan.DiskSpec{SizeGB: 10, Type: "SSD"},
					},
					Network: deployplan.NetworkSpec{
						SubnetID:        "sub-1",
						SecurityGroupID: "sg-1",
						FloatingIP:      true,
					},
					SSH: deployplan.SSHSpec{Login: "user1"},
				}
				if err := deployplan.Save(world.dir, plan); err != nil {
					t.Fatal(err)
				}

				stateDir := filepath.Dir(state.DefaultPath(world.dir))
				cloud := &cliLateCollisionCloud{
					baseFIPName:   "hint-cli-vm-fip",
					persistAtStep: "after_fip",
					onAfterFIP: func() {
						_ = os.Chmod(stateDir, 0o500)
					},
				}
				t.Cleanup(func() { _ = os.Chmod(stateDir, 0o700) })

				base := toolEngine
				toolEngine = func(over map[string]any) (*engine.Engine, error) {
					e, err := base(over)
					if err != nil {
						return nil, err
					}
					cloud.CloudAPI = e.Cloud
					e.Cloud = cloud
					return e, nil
				}
				t.Cleanup(func() { toolEngine = base })

				if jsonMode {
					code, _, errOut := runCLI(t, "", "--json", "deploy", "apply", plan.PlanID, "--yes")
					_ = os.Chmod(stateDir, 0o700)
					if code == 0 {
						t.Fatalf("expected persistErr exit != 0, got 0")
					}
					env := decodeCLIErrEnv(t, errOut)
					if strings.Contains(env.Error.Message, tc.falseClaim) || strings.Contains(env.Error.Message, "is not in the state either") {
						t.Errorf("error.message falsely claimed VM absent: %q", env.Error.Message)
					}
					for _, want := range []string{"evo vpc fips", "evo deploy apply " + plan.PlanID} {
						if !strings.Contains(env.Error.Hint, want) {
							t.Errorf("error.hint = %q, want %q", env.Error.Hint, want)
						}
					}
					for _, bad := range []string{"list_floating_ips", "deploy_apply"} {
						if strings.Contains(env.Error.Message, bad) {
							t.Errorf("error.message = %q, must not contain MCP tool name %q", env.Error.Message, bad)
						}
						if strings.Contains(env.Error.Hint, bad) {
							t.Errorf("error.hint = %q, must not contain MCP tool name %q", env.Error.Hint, bad)
						}
					}
					return
				}

				code, outText, errText := runCLI(t, "", "deploy", "apply", plan.PlanID, "--yes")
				_ = os.Chmod(stateDir, 0o700)
				if code == 0 {
					t.Fatalf("expected persistErr exit != 0 in text mode, got 0")
				}
				combinedText := outText + errText
				if strings.Contains(combinedText, tc.falseClaim) {
					t.Errorf("text mode falsely claimed VM absent:\n%s", combinedText)
				}
				for _, want := range []string{"evo vpc fips", "evo deploy apply " + plan.PlanID} {
					if !strings.Contains(combinedText, want) {
						t.Errorf("text mode missing CLI hint %q:\n%s", want, combinedText)
					}
				}
				for _, bad := range []string{"list_floating_ips", "deploy_apply"} {
					if strings.Contains(combinedText, bad) {
						t.Errorf("text mode must not contain MCP tool name %q:\n%s", bad, combinedText)
					}
				}
			})
		}
	}
}

type cliVanishingProvisionCloud struct {
	provision.CloudAPI
	targetID  string
	failAfter int32
	getCount  atomic.Int32
	vmPosts   atomic.Int32
	fipPosts  atomic.Int32
}

func (c *cliVanishingProvisionCloud) GetVM(ctx context.Context, id string) (*provision.VM, error) {
	if id == c.targetID {
		limit := c.failAfter
		if limit == 0 {
			limit = 2
		}
		if c.getCount.Add(1) > limit {
			return nil, clerrors.New(clerrors.CodeVMNotFound, "not found", "")
		}
		return &provision.VM{ID: c.targetID, Name: "cli-vanish", Status: "creating", CreatedAt: time.Now().Add(-time.Minute)}, nil
	}
	return c.CloudAPI.GetVM(ctx, id)
}

func (c *cliVanishingProvisionCloud) GetVMDetail(_ context.Context, id string) (*provision.VMDetail, error) {
	return &provision.VMDetail{ID: id, State: "creating"}, nil
}

func (c *cliVanishingProvisionCloud) CreateVM(ctx context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
	c.vmPosts.Add(1)
	return c.CloudAPI.CreateVM(ctx, req)
}

func (c *cliVanishingProvisionCloud) CreateFloatingIP(ctx context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	c.fipPosts.Add(1)
	return c.CloudAPI.CreateFloatingIP(ctx, req)
}

// In CLI 'evo vm create' (including --no-public-ip), when planning pins an
// existing creating VM to adopt and that VM vanishes before provisionVM
// executes, the command must fail with VM_NOT_FOUND and send 0 POST /vms.
func TestProvisionCLI_PinnedAdoptDisappearsBeforeExecute_NoPublicIP(t *testing.T) {
	for _, noPublicIP := range []bool{false, true} {
		mode := "public"
		if noPublicIP {
			mode = "no_public_ip"
		}
		t.Run(mode, func(t *testing.T) {
			world := withParityWorld(t)
			const vmID = "00000000-0000-4000-8000-000000000841"
			sf := &state.File{Version: state.CurrentVersion}
			sf.UpsertDeployment(state.DeploymentRecord{
				ID:        vmID,
				VMID:      vmID,
				VMName:    "cli-vanish",
				Source:    state.SourceProvision,
				ProjectID: pvProject,
				Region:    pvZone,
				Status:    "creating",
				CreatedAt: time.Now().Add(-time.Minute),
			})
			if err := state.Write(state.DefaultPath(world.dir), sf); err != nil {
				t.Fatal(err)
			}

			cloud := &cliVanishingProvisionCloud{targetID: vmID, failAfter: 2}
			base := toolEngine
			toolEngine = func(over map[string]any) (*engine.Engine, error) {
				e, err := base(over)
				if err != nil {
					return nil, err
				}
				cloud.CloudAPI = e.Cloud
				e.Cloud = cloud
				return e, nil
			}
			t.Cleanup(func() { toolEngine = base })

			args := []string{"--json", "--yes", "vm", "create", "cli-vanish",
				"--meta", "public_key=ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl test@example"}
			if noPublicIP {
				args = append(args, "--no-public-ip")
			}
			code, out, errOut := runCLI(t, "", args...)
			if code == 0 {
				t.Fatalf("expected VM_NOT_FOUND exit != 0, got 0:\nstdout=%s\nstderr=%s", out, errOut)
			}
			env := decodeCLIErrEnv(t, errOut)
			if env.Error.Reason != clerrors.CodeVMNotFound {
				t.Fatalf("reason = %q, want %q\nstderr=%s", env.Error.Reason, clerrors.CodeVMNotFound, errOut)
			}
			if cloud.vmPosts.Load() != 0 || cloud.fipPosts.Load() != 0 {
				t.Fatalf("vmPosts=%d fipPosts=%d, want 0/0", cloud.vmPosts.Load(), cloud.fipPosts.Load())
			}
		})
	}
}

type cliWaitFalsePrivatePublicCloud struct {
	provision.CloudAPI
	mu          sync.Mutex
	vmID        string
	vmName      string
	attachedFIP *provision.FloatingIP
	vmPosts     atomic.Int32
	fipPosts    atomic.Int32
}

func (c *cliWaitFalsePrivatePublicCloud) CreateVM(_ context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
	n := c.vmPosts.Add(1)
	id := "00000000-0000-4000-8000-00000000086" + string(rune('0'+n))
	c.mu.Lock()
	c.vmID = id
	c.vmName = req.Name
	c.mu.Unlock()
	return &provision.VM{ID: id, Name: req.Name, Status: "creating", Region: "z1", CreatedAt: time.Now()}, nil
}

func (c *cliWaitFalsePrivatePublicCloud) GetVM(_ context.Context, id string) (*provision.VM, error) {
	c.mu.Lock()
	curID := c.vmID
	curName := c.vmName
	c.mu.Unlock()
	if id == curID && curID != "" {
		return &provision.VM{ID: curID, Name: curName, Status: "creating", Region: "z1", CreatedAt: time.Now()}, nil
	}
	return nil, clerrors.New(clerrors.CodeVMNotFound, "not found", "")
}

func (c *cliWaitFalsePrivatePublicCloud) ListVMsInProject(_ context.Context, _ string) ([]*provision.VM, error) {
	c.mu.Lock()
	curID := c.vmID
	curName := c.vmName
	c.mu.Unlock()
	if curID == "" {
		return nil, nil
	}
	return []*provision.VM{{ID: curID, Name: curName, Status: "creating", Region: "z1", CreatedAt: time.Now()}}, nil
}

func (c *cliWaitFalsePrivatePublicCloud) GetVMDetail(_ context.Context, id string) (*provision.VMDetail, error) {
	c.mu.Lock()
	fip := c.attachedFIP
	c.mu.Unlock()
	var ifaceFIP *provision.IfaceFloatingIP
	if fip != nil {
		ifaceFIP = &provision.IfaceFloatingIP{ID: fip.ID, Name: fip.Name, IPAddress: fip.IPAddress, State: fip.State}
	}
	return &provision.VMDetail{
		ID:    id,
		State: "creating",
		Interfaces: []provision.VMInterface{{
			ID:         "00000000-0000-4000-8000-000000000869",
			Primary:    true,
			State:      "created",
			FloatingIP: ifaceFIP,
		}},
	}, nil
}

func (c *cliWaitFalsePrivatePublicCloud) ListFloatingIPs(_ context.Context, _ string) ([]*provision.FloatingIP, error) {
	c.mu.Lock()
	fip := c.attachedFIP
	c.mu.Unlock()
	if fip == nil {
		return nil, nil
	}
	cp := *fip
	return []*provision.FloatingIP{&cp}, nil
}

func (c *cliWaitFalsePrivatePublicCloud) GetFloatingIP(_ context.Context, id string) (*provision.FloatingIP, error) {
	c.mu.Lock()
	fip := c.attachedFIP
	c.mu.Unlock()
	if fip != nil && fip.ID == id {
		cp := *fip
		return &cp, nil
	}
	return nil, clerrors.New(clerrors.CodeNotFound, "not found", "")
}

func (c *cliWaitFalsePrivatePublicCloud) CreateFloatingIP(ctx context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	c.fipPosts.Add(1)
	return c.CloudAPI.CreateFloatingIP(ctx, req)
}

// Real --wait=false followed by repeat --dry-run (without --vm-id) must show
// continuation of the existing VM for BOTH public AND private VMs (no
// FloatingIP) in RU and EN, text and JSON.
func TestContinuePreview_PublicAndPrivateVM_WaitFalseAndDryRun_RUAndEN(t *testing.T) {
	for _, floatingIP := range []bool{true, false} {
		netKind := "public"
		if !floatingIP {
			netKind = "private"
		}
		for _, tc := range []struct {
			lang        string
			wantSummary string
			wantNoText  []string
		}{
			{
				lang:        i18n.EN,
				wantSummary: "continue existing VM",
				wantNoText:  []string{"create VM ", "Will create: VM "},
			},
			{
				lang:        i18n.RU,
				wantSummary: "продолжить существующую ВМ",
				wantNoText:  []string{"создать ВМ ", "Будет создано: ВМ "},
			},
		} {
			t.Run(netKind+"_"+tc.lang, func(t *testing.T) {
				world := withParityWorld(t)
				prevLang := i18n.Lang()
				t.Cleanup(func() { i18n.SetLang(prevLang) })
				t.Setenv("EVO_LANG", tc.lang)
				i18n.SetLang(tc.lang)

				ownerKey, err := deployplan.ParseOwnerPublicKey("ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl test@example")
				if err != nil {
					t.Fatal(err)
				}
				plan := &deployplan.Plan{
					PlanID:             "plan-778899001122",
					CreatedAt:          time.Now().Add(-time.Minute),
					ExpiresAt:          time.Now().Add(time.Hour),
					ProjectID:          pvProject,
					Product:            "app",
					PublicKey:          ownerKey,
					CallerSSHKey:       true,
					MetaSchemaVerified: true,
					MetaFields:         []string{"public_key"},
					SSHKeyFields:       []string{"public_key"},
					SSHKeyFingerprint:  deployplan.KeyFingerprint(ownerKey),
					MetaStatic:         map[string]string{"public_key": ownerKey},
					VM: deployplan.VMSpec{
						Name:   "wf-" + netKind,
						Flavor: deployplan.FlavorSpec{ID: "f1", Name: "low-1-1", VCPUs: 1, RAMGB: 1},
						Image:  deployplan.RefSpec{ID: "i1", Name: "Ubuntu-24.04"},
						Zone:   deployplan.RefSpec{ID: "z1", Name: "ru.AZ-1"},
						Disk:   deployplan.DiskSpec{SizeGB: 10, Type: "SSD"},
					},
					Network: deployplan.NetworkSpec{
						SubnetID:        "sub-1",
						SecurityGroupID: "sg-1",
						FloatingIP:      floatingIP,
					},
					SSH: deployplan.SSHSpec{Login: "user1"},
				}
				if err := deployplan.Save(world.dir, plan); err != nil {
					t.Fatal(err)
				}

				cloud := &cliWaitFalsePrivatePublicCloud{}
				base := toolEngine
				toolEngine = func(over map[string]any) (*engine.Engine, error) {
					e, err := base(over)
					if err != nil {
						return nil, err
					}
					cloud.CloudAPI = e.Cloud
					e.Cloud = cloud
					return e, nil
				}
				t.Cleanup(func() { toolEngine = base })

				// Step 1: real --wait=false leaves VM in creating state.
				code, out, errOut := runCLI(t, "", "--json", "deploy", "apply", plan.PlanID, "--yes", "--wait=false")
				if code != 0 {
					t.Fatalf("wait=false exit=%d\nstdout=%s\nstderr=%s", code, out, errOut)
				}

				// Step 2: repeat --dry-run (text, NO --vm-id) must show continuation.
				code, outText, errText := runCLI(t, "", "deploy", "apply", plan.PlanID, "--dry-run")
				if code != 0 {
					t.Fatalf("dry-run text exit=%d\nstdout=%s\nstderr=%s", code, outText, errText)
				}
				combined := outText + errText
				if !strings.Contains(combined, tc.wantSummary) {
					t.Errorf("text dry-run (%s/%s) missing %q:\n%s", netKind, tc.lang, tc.wantSummary, combined)
				}
				for _, bad := range tc.wantNoText {
					if strings.Contains(combined, bad) {
						t.Errorf("text dry-run (%s/%s) must not contain %q:\n%s", netKind, tc.lang, bad, combined)
					}
				}

				// Step 3: repeat --dry-run --json (NO --vm-id) must show continuation (EN per D6).
				code, outJSON, errJSON := runCLI(t, "", "--json", "deploy", "apply", plan.PlanID, "--dry-run")
				if code != 0 {
					t.Fatalf("dry-run json exit=%d\nstdout=%s\nstderr=%s", code, outJSON, errJSON)
				}
				var dryEnv struct {
					Preview struct {
						Summary string   `json:"summary"`
						Lines   []string `json:"lines"`
					} `json:"preview"`
				}
				if err := json.Unmarshal([]byte(outJSON), &dryEnv); err != nil {
					t.Fatalf("decode dry-run json: %v\n%s", err, outJSON)
				}
				if !strings.Contains(dryEnv.Preview.Summary, "continue existing VM") {
					t.Errorf("json dry-run (%s) summary = %q, want %q", netKind, dryEnv.Preview.Summary, "continue existing VM")
				}
			})
		}
	}
}

// When a floating IP is already attached to the VM being continued, text
// preview in both 'evo vm create <name> --dry-run' and 'evo deploy apply <plan> --dry-run'
// must NOT promise creating a new floating IP (in both RU and EN) and must send 0 POST /floating-ips.
func TestDryRunTextPreview_AlreadyAttachedFIP_DoesNotPromiseCreate_RUAndEN(t *testing.T) {
	const (
		vmID  = "00000000-0000-4000-8000-000000000871"
		fipID = "00000000-0000-4000-8000-000000000872"
		fipIP = "203.0.113.172"
	)
	for _, tc := range []struct {
		lang       string
		forbidLine string
		wantSubstr string
	}{
		{
			lang:       i18n.EN,
			forbidLine: "a floating IP will be created and attached",
			wantSubstr: "existing floating IP already attached",
		},
		{
			lang:       i18n.RU,
			forbidLine: "будет создан и привязан floating IP",
			wantSubstr: "используется уже привязанный к ВМ floating IP",
		},
	} {
		t.Run("deploy_apply_"+tc.lang, func(t *testing.T) {
			world := withParityWorld(t)
			prevLang := i18n.Lang()
			t.Cleanup(func() { i18n.SetLang(prevLang) })
			t.Setenv("EVO_LANG", tc.lang)
			i18n.SetLang(tc.lang)

			ownerKey, err := deployplan.ParseOwnerPublicKey("ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl test@example")
			if err != nil {
				t.Fatal(err)
			}
			plan := &deployplan.Plan{
				PlanID:             "plan-990011223344",
				CreatedAt:          time.Now().Add(-time.Minute),
				ExpiresAt:          time.Now().Add(time.Hour),
				ProjectID:          pvProject,
				Product:            "app",
				PublicKey:          ownerKey,
				CallerSSHKey:       true,
				MetaSchemaVerified: true,
				MetaFields:         []string{"public_key"},
				SSHKeyFields:       []string{"public_key"},
				SSHKeyFingerprint:  deployplan.KeyFingerprint(ownerKey),
				MetaStatic:         map[string]string{"public_key": ownerKey},
				VM: deployplan.VMSpec{
					Name:   "attached-fip-vm",
					Flavor: deployplan.FlavorSpec{ID: "f1", Name: "low-1-1", VCPUs: 1, RAMGB: 1},
					Image:  deployplan.RefSpec{ID: "i1", Name: "Ubuntu-24.04"},
					Zone:   deployplan.RefSpec{ID: "z1", Name: "ru.AZ-1"},
					Disk:   deployplan.DiskSpec{SizeGB: 10, Type: "SSD"},
				},
				Network: deployplan.NetworkSpec{
					SubnetID:        "sub-1",
					SecurityGroupID: "sg-1",
					FloatingIP:      true,
				},
				SSH: deployplan.SSHSpec{Login: "user1"},
			}
			if err := deployplan.Save(world.dir, plan); err != nil {
				t.Fatal(err)
			}
			sf := &state.File{Version: state.CurrentVersion}
			sf.UpsertDeployment(state.DeploymentRecord{
				ID:              vmID,
				VMID:            vmID,
				VMName:          plan.VM.Name,
				VMIP:            fipIP,
				FloatingIPID:    fipID,
				FloatingIPOwned: true,
				PlanID:          plan.PlanID,
				Source:          state.SourceDeployApply,
				ProjectID:       pvProject,
				Region:          "z1",
				Status:          "creating",
				CreatedAt:       time.Now().Add(-time.Minute),
			})
			if err := state.Write(state.DefaultPath(world.dir), sf); err != nil {
				t.Fatal(err)
			}
			cloud := &cliWaitFalsePrivatePublicCloud{
				vmID:   vmID,
				vmName: plan.VM.Name,
				attachedFIP: &provision.FloatingIP{
					ID:        fipID,
					Name:      "attached-fip-vm-fip",
					IPAddress: fipIP,
					State:     "in_use",
					VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
				},
			}
			base := toolEngine
			toolEngine = func(over map[string]any) (*engine.Engine, error) {
				e, err := base(over)
				if err != nil {
					return nil, err
				}
				cloud.CloudAPI = e.Cloud
				e.Cloud = cloud
				return e, nil
			}
			t.Cleanup(func() { toolEngine = base })

			code, out, errOut := runCLI(t, "", "deploy", "apply", plan.PlanID, "--dry-run")
			if code != 0 {
				t.Fatalf("deploy apply --dry-run exit=%d\nstdout=%s\nstderr=%s", code, out, errOut)
			}
			combined := out + errOut
			if strings.Contains(combined, tc.forbidLine) {
				t.Errorf("deploy apply dry-run (%s) promised creating already-attached FIP (%q):\n%s", tc.lang, tc.forbidLine, combined)
			}
			if !strings.Contains(combined, tc.wantSubstr) {
				t.Errorf("deploy apply dry-run (%s) missing %q:\n%s", tc.lang, tc.wantSubstr, combined)
			}
			if cloud.fipPosts.Load() != 0 {
				t.Fatalf("fipPosts = %d, want 0", cloud.fipPosts.Load())
			}
		})

		t.Run("vm_create_"+tc.lang, func(t *testing.T) {
			world := withParityWorld(t)
			prevLang := i18n.Lang()
			t.Cleanup(func() { i18n.SetLang(prevLang) })
			t.Setenv("EVO_LANG", tc.lang)
			i18n.SetLang(tc.lang)

			sf := &state.File{Version: state.CurrentVersion}
			sf.UpsertDeployment(state.DeploymentRecord{
				ID:              vmID,
				VMID:            vmID,
				VMName:          "attached-prov",
				VMIP:            fipIP,
				FloatingIPID:    fipID,
				FloatingIPOwned: true,
				Source:          state.SourceProvision,
				ProjectID:       pvProject,
				Region:          pvZone,
				Status:          "creating",
				CreatedAt:       time.Now().Add(-time.Minute),
			})
			if err := state.Write(state.DefaultPath(world.dir), sf); err != nil {
				t.Fatal(err)
			}
			cloud := &cliWaitFalsePrivatePublicCloud{
				vmID:   vmID,
				vmName: "attached-prov",
				attachedFIP: &provision.FloatingIP{
					ID:        fipID,
					Name:      "fip-" + vmID,
					IPAddress: fipIP,
					State:     "in_use",
					VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
				},
			}
			base := toolEngine
			toolEngine = func(over map[string]any) (*engine.Engine, error) {
				e, err := base(over)
				if err != nil {
					return nil, err
				}
				cloud.CloudAPI = e.Cloud
				e.Cloud = cloud
				return e, nil
			}
			t.Cleanup(func() { toolEngine = base })

			code, out, errOut := runCLI(t, "", "vm", "create", "attached-prov", "--dry-run")
			if code != 0 {
				t.Fatalf("vm create --dry-run exit=%d\nstdout=%s\nstderr=%s", code, out, errOut)
			}
			combined := out + errOut
			if strings.Contains(combined, tc.forbidLine) {
				t.Errorf("vm create dry-run (%s) promised creating already-attached FIP (%q):\n%s", tc.lang, tc.forbidLine, combined)
			}
			if !strings.Contains(combined, tc.wantSubstr) {
				t.Errorf("vm create dry-run (%s) missing %q:\n%s", tc.lang, tc.wantSubstr, combined)
			}
			if cloud.fipPosts.Load() != 0 {
				t.Fatalf("fipPosts = %d, want 0", cloud.fipPosts.Load())
			}
		})
	}
}

// CLI JSON preview for private 'evo vm create <name> --no-public-ip --dry-run --json'
// adopting an existing creating VM must carry preview.adopting_vm_id and a
// continuation message without promising a public IP.
func TestCLIJSON_PrivateProvisionAdoptPreview_HasAdoptingVMIDAndNoPublicIPPromise(t *testing.T) {
	const vmID = "00000000-0000-4000-8000-000000000881"
	for _, lang := range []string{i18n.EN, i18n.RU} {
		t.Run(lang, func(t *testing.T) {
			world := withParityWorld(t)
			prevLang := i18n.Lang()
			t.Cleanup(func() { i18n.SetLang(prevLang) })
			t.Setenv("EVO_LANG", lang)
			i18n.SetLang(lang)

			sf := &state.File{Version: state.CurrentVersion}
			sf.UpsertDeployment(state.DeploymentRecord{
				ID:        vmID,
				VMID:      vmID,
				VMName:    "priv-adopt-cli",
				Source:    state.SourceProvision,
				ProjectID: pvProject,
				Region:    pvZone,
				Status:    "creating",
				CreatedAt: time.Now().Add(-time.Minute),
			})
			if err := state.Write(state.DefaultPath(world.dir), sf); err != nil {
				t.Fatal(err)
			}
			cloud := &cliWaitFalsePrivatePublicCloud{
				vmID:   vmID,
				vmName: "priv-adopt-cli",
			}
			base := toolEngine
			toolEngine = func(over map[string]any) (*engine.Engine, error) {
				e, err := base(over)
				if err != nil {
					return nil, err
				}
				cloud.CloudAPI = e.Cloud
				e.Cloud = cloud
				return e, nil
			}
			t.Cleanup(func() { toolEngine = base })

			code, out, errOut := runCLI(t, "", "vm", "create", "priv-adopt-cli",
				"--meta", "public_key=ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl test@example",
				"--no-public-ip", "--dry-run", "--json")
			if code != 0 {
				t.Fatalf("vm create --no-public-ip --dry-run --json exit=%d\nstdout=%s\nstderr=%s", code, out, errOut)
			}
			var env struct {
				Preview struct {
					Summary string         `json:"summary"`
					Details map[string]any `json:"details"`
				} `json:"preview"`
			}
			if err := json.Unmarshal([]byte(out), &env); err != nil {
				t.Fatalf("unmarshal CLI JSON: %v\nstdout=%s", err, out)
			}
			innerPreview, _ := env.Preview.Details["preview"].(map[string]any)
			if innerPreview["adopting_vm_id"] != vmID {
				t.Fatalf("CLI JSON preview.details.preview.adopting_vm_id = %v, want %q\nstdout=%s", innerPreview["adopting_vm_id"], vmID, out)
			}
			if !strings.Contains(env.Preview.Summary, "continue existing VM") {
				t.Errorf("CLI JSON (%s) summary = %q, want 'continue existing VM'", lang, env.Preview.Summary)
			}
			msg, _ := env.Preview.Details["message"].(string)
			if strings.Contains(msg, "gives it its public IP") || strings.Contains(msg, "даст ей внешний IP") {
				t.Errorf("CLI JSON (%s) message promised public IP: %q", lang, msg)
			}

			// Text dry-run must also reflect RU/EN continuation summary without promising a public IP.
			codeTxt, outTxt, errTxt := runCLI(t, "", "vm", "create", "priv-adopt-cli",
				"--meta", "public_key=ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl test@example",
				"--no-public-ip", "--dry-run")
			if codeTxt != 0 {
				t.Fatalf("vm create --no-public-ip --dry-run (%s) exit=%d\nstdout=%s\nstderr=%s", lang, codeTxt, outTxt, errTxt)
			}
			combined := outTxt + errTxt
			if lang == i18n.EN {
				if !strings.Contains(combined, "Will continue existing VM") {
					t.Errorf("EN text preview missing 'Will continue existing VM':\n%s", combined)
				}
			} else {
				if !strings.Contains(combined, "Будет продолжена существующая ВМ") {
					t.Errorf("RU text preview missing 'Будет продолжена существующая ВМ':\n%s", combined)
				}
			}
		})
	}
}

type cliAttachedToFreeCloud struct {
	provision.CloudAPI
	vmID        string
	vmName      string
	fipID       string
	fipIP       string
	detached    atomic.Bool
	fipAttaches atomic.Int32
}

func (c *cliAttachedToFreeCloud) ListVMsInProject(context.Context, string) ([]*provision.VM, error) {
	return []*provision.VM{{ID: c.vmID, Name: c.vmName, Status: "active", Region: pvZone, CreatedAt: time.Now().Add(-time.Minute)}}, nil
}

func (c *cliAttachedToFreeCloud) GetVM(_ context.Context, id string) (*provision.VM, error) {
	return &provision.VM{ID: id, Name: c.vmName, Status: "active", Region: pvZone, CreatedAt: time.Now().Add(-time.Minute)}, nil
}

func (c *cliAttachedToFreeCloud) GetVMDetail(_ context.Context, id string) (*provision.VMDetail, error) {
	iface := provision.VMInterface{ID: "if-cli-att-1", Primary: true, Type: "regular", State: "created"}
	if !c.detached.Load() {
		iface.FloatingIP = &provision.IfaceFloatingIP{
			ID:        c.fipID,
			Name:      c.vmName + "-fip",
			IPAddress: c.fipIP,
			State:     "in_use",
		}
	}
	return &provision.VMDetail{ID: id, State: "active", Interfaces: []provision.VMInterface{iface}}, nil
}

func (c *cliAttachedToFreeCloud) GetFloatingIP(_ context.Context, id string) (*provision.FloatingIP, error) {
	if id != c.fipID {
		return nil, clerrors.New(clerrors.CodeNotFound, "not found", "")
	}
	if c.detached.Load() {
		return &provision.FloatingIP{ID: c.fipID, Name: c.vmName + "-fip", IPAddress: c.fipIP, State: "available"}, nil
	}
	return &provision.FloatingIP{ID: c.fipID, Name: c.vmName + "-fip", IPAddress: c.fipIP, State: "in_use", VM: json.RawMessage(`{"id":"` + c.vmID + `"}`)}, nil
}

func (c *cliAttachedToFreeCloud) ListFloatingIPs(ctx context.Context, _ string) ([]*provision.FloatingIP, error) {
	f, _ := c.GetFloatingIP(ctx, c.fipID)
	if f == nil {
		return nil, nil
	}
	return []*provision.FloatingIP{f}, nil
}

func (c *cliAttachedToFreeCloud) AttachFloatingIP(_ context.Context, fipID, _, _, _ string) (*provision.FloatingIP, error) {
	c.fipAttaches.Add(1)
	c.detached.Store(false)
	return &provision.FloatingIP{ID: fipID, Name: c.vmName + "-fip", IPAddress: c.fipIP, State: "in_use", VM: json.RawMessage(`{"id":"` + c.vmID + `"}`)}, nil
}

// CLI 'evo deploy apply': when the same FIP UUID transitions from attached to
// free between preview and confirmation, CLI must exit with code 3
// (CONFIRMATION_REQUIRED) and send 0 AttachFloatingIP until freshly confirmed.
func TestCLI_DeployApply_AttachedToFreeFIP_Exits3ZeroAttach(t *testing.T) {
	const (
		vmID  = "00000000-0000-4000-8000-000000000891"
		fipID = "00000000-0000-4000-8000-000000000892"
		fipIP = "203.0.113.192"
	)
	world := withParityWorld(t)
	ownerKey, err := deployplan.ParseOwnerPublicKey("ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl test@example")
	if err != nil {
		t.Fatal(err)
	}
	plan := &deployplan.Plan{
		PlanID:             "plan-aa11bb22cc33",
		CreatedAt:          time.Now().Add(-time.Minute),
		ExpiresAt:          time.Now().Add(time.Hour),
		ProjectID:          pvProject,
		Product:            "app",
		PublicKey:          ownerKey,
		CallerSSHKey:       true,
		MetaSchemaVerified: true,
		MetaFields:         []string{"public_key"},
		SSHKeyFields:       []string{"public_key"},
		SSHKeyFingerprint:  deployplan.KeyFingerprint(ownerKey),
		MetaStatic:         map[string]string{"public_key": ownerKey},
		VM: deployplan.VMSpec{
			Name:   "cli-att-drift",
			Flavor: deployplan.FlavorSpec{ID: "f1", Name: "low-1-1", VCPUs: 1, RAMGB: 1},
			Image:  deployplan.RefSpec{ID: "i1", Name: "Ubuntu-24.04"},
			Zone:   deployplan.RefSpec{ID: "z1", Name: "ru.AZ-1"},
			Disk:   deployplan.DiskSpec{SizeGB: 10, Type: "SSD"},
		},
		Network: deployplan.NetworkSpec{
			SubnetID:        "sub-1",
			SecurityGroupID: "sg-1",
			FloatingIP:      true,
		},
		SSH: deployplan.SSHSpec{Login: "user1"},
	}
	if err := deployplan.Save(world.dir, plan); err != nil {
		t.Fatal(err)
	}
	sf := &state.File{Version: state.CurrentVersion}
	sf.UpsertDeployment(state.DeploymentRecord{
		ID:              vmID,
		VMID:            vmID,
		VMName:          plan.VM.Name,
		FloatingIPID:    fipID,
		FloatingIPOwned: true,
		PlanID:          plan.PlanID,
		Source:          state.SourceDeployApply,
		ProjectID:       pvProject,
		Region:          pvZone,
		Status:          "creating",
		CreatedAt:       time.Now().Add(-time.Minute),
	})
	if err := state.Write(state.DefaultPath(world.dir), sf); err != nil {
		t.Fatal(err)
	}
	cloud := &cliAttachedToFreeCloud{
		vmID:   vmID,
		vmName: plan.VM.Name,
		fipID:  fipID,
		fipIP:  fipIP,
	}
	base := toolEngine
	toolEngine = func(over map[string]any) (*engine.Engine, error) {
		e, err := base(over)
		if err != nil {
			return nil, err
		}
		cloud.CloudAPI = e.Cloud
		e.Cloud = cloud
		return e, nil
	}
	t.Cleanup(func() { toolEngine = base })

	// Step 1: non-interactive apply without --yes -> exit 3 with attached preview.
	code1, out1, err1 := runCLI(t, "", "deploy", "apply", plan.PlanID, "--json")
	if code1 != 3 {
		t.Fatalf("step 1 exit=%d, want 3\nstdout=%s\nstderr=%s", code1, out1, err1)
	}
	var env1 struct {
		Error struct {
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(out1), &env1); err != nil {
		t.Fatalf("unmarshal step 1: %v\n%s", err, out1)
	}
	tok1, _ := env1.Error.Details["preview_token"].(string)
	if tok1 == "" {
		// Interactive / non-yes preview does not persist until drift, use preview_token from dry-run or registry.
		var envP struct {
			Preview struct {
				Details map[string]any `json:"details"`
			} `json:"preview"`
		}
		_ = json.Unmarshal([]byte(out1), &envP)
		tok1, _ = envP.Preview.Details["preview_token"].(string)
	}

	// Now detach the FIP between preview and confirmation.
	cloud.detached.Store(true)

	// Step 2: confirm with prior attached preview -> must exit 3 (CONFIRMATION_REQUIRED)
	// and send 0 AttachFloatingIP.
	args2 := []string{"deploy", "apply", plan.PlanID, "--yes", "--json"}
	if tok1 != "" {
		args2 = append(args2, "--confirm-preview", tok1)
	}
	code2, out2, err2 := runCLI(t, "", args2...)
	if code2 != 3 {
		t.Fatalf("step 2 exit=%d, want 3 (CONFIRMATION_REQUIRED)\nstdout=%s\nstderr=%s", code2, out2, err2)
	}
	if cloud.fipAttaches.Load() != 0 {
		t.Fatalf("AttachFloatingIP called %d times before fresh consent, want 0", cloud.fipAttaches.Load())
	}
}
