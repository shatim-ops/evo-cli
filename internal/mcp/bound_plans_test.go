// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/deployplan"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

type savedPlanCloud struct {
	provisionCloud
	tokenUses    atomic.Int32
	addressReads atomic.Int32
	lostCreate   bool
	onCreate     func()
	onGetVM      func()
}

func (c *savedPlanCloud) SetToken(string) { c.tokenUses.Add(1) }

func (c *savedPlanCloud) ListFloatingIPs(ctx context.Context, project string) ([]*provision.FloatingIP, error) {
	c.addressReads.Add(1)
	return c.provisionCloud.ListFloatingIPs(ctx, project)
}

func (c *savedPlanCloud) CreateVM(ctx context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
	vm, err := c.provisionCloud.CreateVM(ctx, req)
	if c.onCreate != nil {
		c.onCreate()
	}
	if c.lostCreate {
		return nil, errors.New("create reply unavailable")
	}
	if c.onGetVM == nil {
		vm.Status = "running"
	}
	return vm, err
}

func (c *savedPlanCloud) GetVM(ctx context.Context, id string) (*provision.VM, error) {
	if c.onGetVM != nil {
		c.onGetVM()
	}
	return c.provisionCloud.GetVM(ctx, id)
}

func (c *savedPlanCloud) ListVMsInProject(context.Context, string) ([]*provision.VM, error) {
	if c.lostCreate && c.vmCreates != 0 {
		return []*provision.VM{{ID: "00000000-0000-4000-8000-0000000000e1", Name: c.req.Name, CreationDescription: c.req.Description, CreatedAt: time.Now()}}, nil
	}
	return nil, nil
}

func planCall(t *testing.T, s *Server, transport, tool string, args map[string]any, dir string) (map[string]any, string) {
	t.Helper()
	params, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	req := fmt.Sprintf(`{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":%q,"arguments":%s,"_meta":{"progressToken":"plan"}}}`, tool, params)
	stream := projectToolStream(t, s, transport, req)
	if len(stream) == 0 || string(stream[len(stream)-1].ID) != "9" {
		t.Fatalf("no final response: %+v", stream)
	}
	var stage float64
	for _, msg := range stream[:len(stream)-1] {
		if msg.Method != "notifications/progress" || string(msg.Params.ProgressToken) != `"plan"` || msg.Params.Progress <= stage || msg.Params.Message == "" || strings.Contains(msg.Params.Message, dir) {
			t.Fatalf("unexpected stage: %+v", msg)
		}
		stage = msg.Params.Progress
	}
	var result struct {
		Content []struct{ Text string }
		IsError bool
	}
	if err := json.Unmarshal(stream[len(stream)-1].Result, &result); err != nil || len(result.Content) != 1 {
		t.Fatalf("invalid result: %v", stream)
	}
	text := result.Content[0].Text
	var obj map[string]any
	if err := json.Unmarshal([]byte(text), &obj); err != nil {
		t.Fatal(text)
	}
	if obj["status"] == "running" && stage == 0 || obj["reason"] == "NOT_FOUND" && stage != 0 || obj["status"] == "error" && !result.IsError {
		t.Fatalf("incorrect progress or error flag: %s (%v)", text, stage)
	}
	return obj, text
}

func (*savedPlanCloud) GetVMDetail(_ context.Context, id string) (*provision.VMDetail, error) {
	return &provision.VMDetail{ID: id, Interfaces: []provision.VMInterface{{
		ID:      "00000000-0000-4000-8000-0000000000f1",
		Primary: true,
		FloatingIP: &provision.IfaceFloatingIP{
			ID: "00000000-0000-4000-8000-0000000000d1", IPAddress: "203.0.113.21", State: "in_use",
		},
	}}}, nil
}

func TestSavedPlanProjectOnBothTransports(t *testing.T) {
	const primary = "00000000-0000-4000-8000-000000000001"
	const second = "00000000-0000-4000-8000-0000000000a3"
	const zone = "00000000-0000-4000-8000-000000000002"
	const planID = "plan-123456789abc"
	const foreign = "00000000-0000-4000-8000-000000000009"
	const unknown = "00000000-0000-4000-8000-000000000008"
	for _, transport := range []string{"stdio", "SSE"} {
		t.Run(transport, func(t *testing.T) {
			dir := t.TempDir()
			homeDir := t.TempDir()
			t.Setenv("CLOUDRU_CONFIG_DIR", t.TempDir())
			t.Setenv("HOME", homeDir)
			t.Setenv("USERPROFILE", homeDir)
			clouds := map[string]*savedPlanCloud{primary: {}, second: {}}
			var keys, ssh atomic.Int32
			dial := deployplan.DialSSH
			deployplan.DialSSH = func(context.Context, string, time.Duration) error { ssh.Add(1); return nil }
			t.Cleanup(func() { deployplan.DialSSH = dial })
			s := New(func(over map[string]any) (*engine.Engine, error) {
				p, _ := over["ProjectID"].(string)
				if p == "" {
					p = primary
				}
				if clouds[p] == nil {
					return nil, errors.New("profile unavailable")
				}
				return &engine.Engine{
					Config: config.Config{ProjectID: p, Region: zone, KeyID: "test", Secret: "test"},
					Auth:   breakToken{}, StateDir: dir, Cloud: clouds[p], Printer: output.NewWithWriter(&bytes.Buffer{}, output.ModeText, false),
					SSHKeyLoader: func() ([]byte, string, error) { keys.Add(1); return []byte("fixture"), provisionOwnerKey, nil },
				}, nil
			}, "test")
			s.SetStateDir(dir)
			s.SetProjectPolicy(projectscope.New([]string{primary, second, unknown}))
			call := func(tool string, args map[string]any) (map[string]any, string) {
				t.Helper()
				return planCall(t, s, transport, tool, args, dir)
			}

			cases := []struct {
				tool string
				args map[string]any
			}{
				{"deploy_plan", map[string]any{"base_plan_id": planID, "image": "00000000-0000-4000-8000-0000000000a1"}},
				{"deploy_apply", map[string]any{"plan_id": planID}},
				{"deploy_apply", map[string]any{"plan_id": planID, "confirmed": true}},
			}
			missing := make([]map[string]any, len(cases))
			for i, c := range cases {
				missing[i], _ = call(c.tool, c.args)
				if missing[i]["reason"] != "NOT_FOUND" {
					t.Fatalf("missing plan: %v", missing[i])
				}
			}
			plan := &deployplan.Plan{PlanID: planID, PublicKey: provisionOwnerKey, CallerSSHKey: transport == "SSE", MetaSchemaVerified: true,
				SSHKeyFields: []string{"public_key"}, SSHKeyFingerprint: deployplan.KeyFingerprint(provisionOwnerKey),
				MetaStatic: map[string]string{"public_key": provisionOwnerKey}, ExpiresAt: time.Now().Add(-time.Hour),
				VM: deployplan.VMSpec{Name: "fixture-web"}, Network: deployplan.NetworkSpec{FloatingIP: true}, SSH: deployplan.SSHSpec{Login: "user1"},
				SourceParams: deployplan.Params{Name: "fixture-web", Image: "Ubuntu-24.04", ExternalIP: true}}
			if transport == "SSE" {
				plan.SourceParams.SSHKey = provisionOwnerKey
				plan.SourceParams.CallerSSHKey = true
			}
			path := filepath.Join(config.DataDir(dir), "plans", planID+".json")
			for _, project := range []string{foreign, "", unknown} {
				plan.ProjectID = project
				if err := deployplan.Save(dir, plan); err != nil {
					t.Fatal(err)
				}
				before, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				for i, c := range cases {
					if got, _ := call(c.tool, c.args); !reflect.DeepEqual(got, missing[i]) {
						t.Fatalf("unavailable %s: %v; want %v", c.tool, got, missing[i])
					}
				}
				after, err := os.ReadFile(path)
				if err != nil || !bytes.Equal(after, before) {
					t.Fatal("unavailable plan changed")
				}
				deployplan.Delete(dir, planID)
				statePath := state.DefaultPath(dir)
				sf := &state.File{Deployments: []state.DeploymentRecord{{ID: "vm-marker", VMID: "vm-marker", Source: state.SourceDeployApply, PlanID: planID, ProjectID: project, Status: "running"}}}
				if err := state.Write(statePath, sf); err != nil {
					t.Fatal(err)
				}
				got, _ := call(cases[2].tool, cases[2].args)
				if !reflect.DeepEqual(got, missing[2]) {
					t.Fatalf("unavailable applied plan: %v", got)
				}
			}
			if primaryCalls, secondCalls := clouds[primary].tokenUses.Load(), clouds[second].tokenUses.Load(); primaryCalls+secondCalls != 0 || keys.Load() != 0 || ssh.Load() != 0 {
				t.Fatalf("refused plans reached cloud/keys/SSH: %d %d %d %d", primaryCalls, secondCalls, keys.Load(), ssh.Load())
			}
			marksBefore := []state.LostFloatingIP{}
			for _, project := range []string{primary, foreign, ""} {
				marksBefore = append(marksBefore, state.LostFloatingIP{ProjectID: project, Name: "fixture-web-fip", VMName: plan.VM.Name, RequestedAt: time.Now().UTC()})
			}
			if err := state.Update(state.DefaultPath(dir), time.Second, func(sf *state.File) error { sf.LostFloatingIPs = marksBefore; return nil }); err != nil {
				t.Fatal(err)
			}
			plan.ProjectID, plan.ExpiresAt = " "+strings.ToUpper(second)+" ", time.Now().Add(time.Hour)
			if err := deployplan.Save(dir, plan); err != nil {
				t.Fatal(err)
			}
			base, raw := call("deploy_plan", map[string]any{"base_plan_id": planID})
			id, ok := base["plan_id"].(string)
			if !ok {
				t.Fatalf("patching second project's plan: %s", raw)
			}
			patched, err := deployplan.Load(dir, id)
			if err != nil || patched.ProjectID != second || patched.VM.Name != plan.VM.Name {
				t.Fatalf("patched plan: %+v %v", patched, err)
			}
			preview, raw := call(cases[1].tool, cases[1].args)
			if preview["status"] != "confirmation_required" || !strings.Contains(raw, second) {
				t.Fatalf("second project's preview: %s", raw)
			}
			if clouds[primary].addressReads.Load() != 0 || clouds[second].addressReads.Load() != 0 {
				t.Fatalf("preview triggered unexpected floating IP lookup: primary=%d second=%d", clouds[primary].addressReads.Load(), clouds[second].addressReads.Load())
			}
			applied, raw := call(cases[2].tool, cases[2].args)
			if applied["status"] != "running" || applied["public_ip"] != "203.0.113.21" || strings.Contains(raw, dir) {
				t.Fatalf("second project's apply: %s", raw)
			}
			marks := applied["_untrusted"].([]any)
			if transport == "stdio" {
				if !strings.Contains(raw, "operator") {
					t.Fatalf("stdio bound apply missing operator hint: %s", raw)
				}
				if _, ok := applied["ssh"]; ok || slices.Contains(marks, any("ssh")) || !slices.Contains(marks, any("public_ip")) {
					t.Fatalf("SSH fields: %s", raw)
				}
			} else {
				if applied["ssh"] != "ssh user1@203.0.113.21" || !slices.Contains(marks, any("ssh")) || !slices.Contains(marks, any("public_ip")) {
					t.Fatalf("SSE caller-key SSH fields: %s", raw)
				}
			}
			sf, err := state.Read(state.DefaultPath(dir))
			if err != nil || !reflect.DeepEqual(sf.LostFloatingIPs, marksBefore) || clouds[primary].addressReads.Load() != 0 || clouds[second].addressReads.Load() != 1 {
				t.Fatalf("unrelated address receipts changed or unexpected cloud lookup (primary=%d second=%d)", clouds[primary].addressReads.Load(), clouds[second].addressReads.Load())
			}
			if clouds[primary].tokenUses.Load() != 0 || clouds[second].req.ProjectID != second || ssh.Load() == 0 {
				t.Fatal("plan did not execute entirely in its project")
			}
			_, raw = call(cases[1].tool, cases[1].args)
			if !strings.Contains(raw, "applied already") || !strings.Contains(raw, applied["vm_id"].(string)) {
				t.Fatalf("missing applied plan receipt: %s", raw)
			}
		})
	}
}

func TestBoundPlanStorageErrors(t *testing.T) {
	for _, transport := range []string{"stdio", "SSE"} {
		for _, failure := range []string{"save", "lock", "partial record", "completed record"} {
			t.Run(transport+"/"+failure, func(t *testing.T) {
				dir := t.TempDir()
				t.Setenv(config.EnvConfigDir, t.TempDir())
				cloud := &savedPlanCloud{lostCreate: failure == "partial record"}
				s := provisionServerAt(dir, cloud)
				s.SetProjectBound()
				p := &deployplan.Plan{PlanID: "plan-123456789abc", ProjectID: "00000000-0000-4000-8000-000000000001", VM: deployplan.VMSpec{Name: "web"},
					PublicKey: provisionOwnerKey, CallerSSHKey: true, MetaSchemaVerified: true, SSHKeyFields: []string{"public_key"},
					SSHKeyFingerprint: deployplan.KeyFingerprint(provisionOwnerKey), MetaStatic: map[string]string{"public_key": provisionOwnerKey},
					ExpiresAt: time.Now().Add(time.Hour)}
				plansDir := filepath.Join(config.DataDir(dir), "plans")
				if err := deployplan.Save(dir, p); err != nil {
					t.Fatal(err)
				}
				args := map[string]any{"plan_id": p.PlanID, "confirmed": true}
				tool := "deploy_apply"
				var breakErr error
				// Make state.json unreadable after the pre-POST attempt marker is
				// written so post-create partial/completed record recovery is exercised.
				breakState := func() {
					statePath := state.DefaultPath(dir)
					_ = os.Remove(statePath)
					breakErr = os.Mkdir(statePath, 0700)
				}
				switch failure {
				case "save":
					if err := os.Rename(plansDir, plansDir+"-old"); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(plansDir, []byte("file"), 0600); err != nil {
						t.Fatal(err)
					}
					tool, args = "deploy_plan", map[string]any{"name": "web"}
				case "lock":
					unlock, err := deployplan.LockApply(dir, p)
					if err != nil {
						t.Fatal(err)
					}
					unlock()
					files, err := filepath.Glob(filepath.Join(plansDir, "*.lock"))
					if err != nil || len(files) != 1 {
						t.Fatalf("lock files %v: %v", files, err)
					}
					if err := os.Rename(files[0], files[0]+"-old"); err != nil {
						t.Fatal(err)
					}
					if err := os.Mkdir(files[0], 0700); err != nil {
						t.Fatal(err)
					}
				case "partial record":
					cloud.onCreate = breakState
				default:
					cloud.onGetVM = breakState
				}
				obj, text := planCall(t, s, transport, tool, args, dir)
				if breakErr != nil {
					t.Fatal(breakErr)
				}
				if obj["status"] != "error" || strings.Contains(text, dir) || !strings.Contains(text, "operator") {
					t.Fatalf("storage failure: %s", text)
				}
				if strings.Contains(failure, "record") {
					if obj["plan_id"] != p.PlanID || obj["vm_id"] == nil || obj["vm_id"] == "" || cloud.vmCreates != 1 || !strings.Contains(text, "retry") {
						t.Fatalf("missing VM recovery: %s", text)
					}
					if deployplan.Gone(dir, p.PlanID) {
						t.Fatal("plan needed for recovery was deleted")
					}
				}
			})
		}
	}
}

func TestUnrestrictedApplyKeepsSSHCommand(t *testing.T) {
	for _, transport := range []string{"stdio", "SSE"} {
		t.Run(transport, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv(config.EnvConfigDir, t.TempDir())
			cloud := new(savedPlanCloud)
			s := provisionServerAt(dir, cloud)
			dial := deployplan.DialSSH
			deployplan.DialSSH = func(context.Context, string, time.Duration) error { return nil }
			t.Cleanup(func() { deployplan.DialSSH = dial })
			plan := &deployplan.Plan{PlanID: "plan-123456789abc", ProjectID: "00000000-0000-4000-8000-000000000001",
				ExpiresAt: time.Now().Add(time.Hour), VM: deployplan.VMSpec{Name: "web"}, Network: deployplan.NetworkSpec{FloatingIP: true}, SSH: deployplan.SSHSpec{Login: "user1"},
				PublicKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest test@test", MetaSchemaVerified: true, SSHKeyFields: []string{"public_key"},
				MetaStatic: map[string]string{"public_key": "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest test@test"}}
			if transport == "SSE" {
				plan.PublicKey = provisionOwnerKey
				plan.CallerSSHKey = true
				plan.SSHKeyFingerprint = deployplan.KeyFingerprint(provisionOwnerKey)
				plan.MetaStatic = map[string]string{"public_key": provisionOwnerKey}
			}
			if err := deployplan.Save(dir, plan); err != nil {
				t.Fatal(err)
			}
			got, text := planCall(t, s, transport, "deploy_apply", map[string]any{"plan_id": plan.PlanID, "confirmed": true}, dir)
			ssh, _ := got["ssh"].(string)
			marked, _ := got["_untrusted"].([]any)
			if transport == "stdio" {
				if got["status"] != "running" || !strings.Contains(ssh, filepath.Join(config.DataDir(dir), "id_ed25519")) || !slices.Contains(marked, any("ssh")) {
					t.Fatalf("unrestricted SSH command: %s", text)
				}
			} else {
				if got["status"] != "running" || ssh != "ssh user1@203.0.113.21" || strings.Contains(ssh, "id_ed25519") || !slices.Contains(marked, any("ssh")) {
					t.Fatalf("SSE caller-key SSH command: %s", text)
				}
			}
		})
	}
}
