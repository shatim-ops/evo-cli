// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

type destroyPreviewCloud struct {
	provisionCloud
	mu      sync.Mutex
	vm      *provision.VM
	deletes int
}

func (c *destroyPreviewCloud) ListVMsInProject(context.Context, string) ([]*provision.VM, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.vm == nil {
		return nil, nil
	}
	v := *c.vm
	return []*provision.VM{&v}, nil
}

func (c *destroyPreviewCloud) GetVM(_ context.Context, id string) (*provision.VM, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.vm == nil || c.vm.ID != id {
		return nil, clerrors.New(clerrors.CodeVMNotFound, "not found", "")
	}
	v := *c.vm
	return &v, nil
}

func (c *destroyPreviewCloud) GetVMDetail(ctx context.Context, id string) (*provision.VMDetail, error) {
	v, err := c.GetVM(ctx, id)
	if err != nil {
		return nil, err
	}
	return &provision.VMDetail{ID: v.ID, Name: v.Name, State: v.Status}, nil
}

func (*destroyPreviewCloud) ListInterfaces(context.Context, string) ([]*provision.Interface, error) {
	return nil, nil
}

func (c *destroyPreviewCloud) DeleteVMInProject(ctx context.Context, id, _ string) error {
	return c.DeleteVM(ctx, id)
}

func (c *destroyPreviewCloud) DeleteVM(_ context.Context, id string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deletes++
	if c.vm != nil && c.vm.ID == id {
		c.vm = nil
	}
	return nil
}

func (c *destroyPreviewCloud) deleteCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.deletes
}

func callToolOverTransport(t *testing.T, s *Server, transport, name string, args map[string]any) (map[string]any, bool) {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      7,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      name,
			"arguments": args,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var rpc map[string]any
	if transport == "stdio" {
		rpc = roundTrip(t, s, string(b))
	} else {
		h := NewHTTPHandler(s, HTTPOptions{})
		defer h.Close()
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "http://localhost/mcp", strings.NewReader(string(b)))
		r.Header.Set("Content-Type", "application/json")
		h.ServeHTTP(w, r)
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &rpc) != nil {
			t.Fatalf("HTTP %d: %s", w.Code, w.Body)
		}
	}
	result, _ := rpc["result"].(map[string]any)
	blocks, _ := result["content"].([]any)
	if len(blocks) != 1 {
		t.Fatalf("unexpected tools/call reply: %v", rpc)
	}
	block, _ := blocks[0].(map[string]any)
	text, _ := block["text"].(string)
	var answer map[string]any
	if err := json.Unmarshal([]byte(text), &answer); err != nil {
		t.Fatalf("unmarshal tool text %q: %v", text, err)
	}
	return answer, result["isError"] == true
}

func TestDestroy_UntargetedPreviewWarnsAboutH15OverStdioAndHTTP(t *testing.T) {
	const (
		projectID = "00000000-0000-4000-8000-000000000001"
		vmID      = "00000000-0000-4000-8000-0000000000e1"
		vmName    = "evo-demo"
	)

	for _, transport := range []string{"stdio", "http"} {
		t.Run(transport, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))
			t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
			t.Setenv(config.EnvConfigDir, filepath.Join(home, "config", "evo"))

			dir := t.TempDir()
			cloud := &destroyPreviewCloud{
				vm: &provision.VM{ID: vmID, Name: vmName, Status: "active", CreatedAt: time.Now().Add(-time.Hour)},
			}
			sf := &state.File{
				Deployments: []state.DeploymentRecord{{
					ID:        vmID,
					VMID:      vmID,
					VMName:    vmName,
					ProjectID: projectID,
					Status:    "running",
					CreatedAt: time.Now().Add(-time.Hour),
					UpdatedAt: time.Now(),
				}},
			}
			if err := state.Write(state.DefaultPath(dir), sf); err != nil {
				t.Fatal(err)
			}

			s := provisionServerAt(dir, cloud)

			// 1. Untargeted preview destroy({}) warns about H15 before confirmation,
			// requires explicit user approval, and binds confirmation to the shown
			// vm_id (UUID) via a targeted preview rather than confirming by name.
			preview, isErr := callToolOverTransport(t, s, transport, "destroy", map[string]any{})
			if !isErr || preview["status"] != "confirmation_required" {
				t.Fatalf("destroy({}) preview = %v (isErr=%v), want confirmation_required", preview, isErr)
			}
			approval, _ := preview["approval"].(string)
			for _, want := range []string{
				"Stop here.",
				"Show this preview to the user and ask for explicit approval.",
				"first call destroy with the shown vm_id (UUID) from this preview for a targeted preview",
				"show that targeted preview to the user for explicit approval",
				"then call destroy with that same vm_id and confirmed=true",
				"Never decide it yourself.",
				"H15",
				"USAGE",
				"confirmed=true",
				"vm_id",
				"UUID",
				"Do not confirm by name",
			} {
				if !strings.Contains(approval, want) {
					t.Errorf("destroy({}) approval %q does not mention %q", approval, want)
				}
			}
			idxTargeted := strings.Index(approval, "for a targeted preview")
			idxShowTargeted := strings.Index(approval, "show that targeted preview to the user for explicit approval")
			idxConfirmSame := strings.Index(approval, "then call destroy with that same vm_id and confirmed=true")
			if idxTargeted < 0 || idxShowTargeted < 0 || idxConfirmSame < 0 || !(idxTargeted < idxShowTargeted && idxShowTargeted < idxConfirmSame) {
				t.Errorf("destroy({}) approval %q must require showing the targeted preview to the user for explicit approval before confirming with that same vm_id", approval)
			}
			for _, forbidden := range []string{"vm_id or", "unambiguous name"} {
				if strings.Contains(approval, forbidden) {
					t.Errorf("destroy({}) approval %q must not advise confirming by name (%q)", approval, forbidden)
				}
			}
			untrusted, _ := preview["_untrusted"].([]any)
			hasResources := false
			for _, f := range untrusted {
				if f == "resources" {
					hasResources = true
				}
				if f == "approval" || f == "message" {
					t.Errorf("destroy({}) _untrusted must not mark static instruction field %q: %v", f, untrusted)
				}
			}
			if !hasResources {
				t.Errorf("destroy({}) preview _untrusted = %v, want resources marked", untrusted)
			}
			if cloud.deleteCount() != 0 {
				t.Fatalf("preview deleted %d VMs", cloud.deleteCount())
			}

			// 2. Confirming without vm_id or name is still refused with USAGE (H15).
			refused, isErr := callToolOverTransport(t, s, transport, "destroy", map[string]any{"confirmed": true})
			if !isErr || refused["reason"] != "USAGE" {
				t.Fatalf("destroy({confirmed:true}) = %v (isErr=%v), want USAGE refusal", refused, isErr)
			}
			if cloud.deleteCount() != 0 {
				t.Fatalf("untargeted confirmed destroy deleted %d VMs", cloud.deleteCount())
			}
			hint, _ := refused["hint"].(string)
			if !strings.Contains(hint, vmID) {
				t.Errorf("H15 refusal hint %q does not name target vm_id %s", hint, vmID)
			}

			// 3. Targeted preview keeps the standard approval note requiring explicit
			// user approval on the targeted preview before confirmed=true executes.
			targeted, isErr := callToolOverTransport(t, s, transport, "destroy", map[string]any{"vm_id": vmID})
			if !isErr || targeted["status"] != "confirmation_required" {
				t.Fatalf("targeted destroy preview = %v (isErr=%v), want confirmation_required", targeted, isErr)
			}
			targetedApproval, _ := targeted["approval"].(string)
			if targetedApproval != approvalNote {
				t.Errorf("targeted destroy preview approval = %q, want standard approvalNote", targetedApproval)
			}
			for _, want := range []string{
				"Stop here.",
				"Show this preview to the user and ask for explicit approval.",
				"Call again with confirmed=true only after the user approved this action",
			} {
				if !strings.Contains(targetedApproval, want) {
					t.Errorf("targeted destroy preview approval %q does not mention %q", targetedApproval, want)
				}
			}
			if cloud.deleteCount() != 0 {
				t.Fatalf("targeted preview deleted %d VMs", cloud.deleteCount())
			}

			// 4. Targeted confirmed call deletes the VM.
			deleted, isErr := callToolOverTransport(t, s, transport, "destroy", map[string]any{"vm_id": vmID, "confirmed": true})
			if isErr || deleted["status"] != "ok" {
				t.Fatalf("targeted confirmed destroy = %v (isErr=%v), want ok", deleted, isErr)
			}
			if cloud.deleteCount() != 1 {
				t.Fatalf("targeted confirmed destroy deleteCount = %d, want 1", cloud.deleteCount())
			}
		})
	}
}

func TestWithApprovalNoteFor_PendingRulesOnlyKeepsStandardNote(t *testing.T) {
	pendingOnly := `{"status":"confirmation_required","message":"destroy deletes the security group rules an earlier destroy left.","resources":[{"type":"security_group_rule","id":"r1","action":"delete"}]}`
	out := withApprovalNoteFor("destroy", map[string]any{}, pendingOnly)
	var m map[string]any
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		t.Fatal(err)
	}
	if m["approval"] != approvalNote {
		t.Errorf("pending-rules-only preview got approval %q, want standard approvalNote", m["approval"])
	}
}

type destroyOpenLeftPreviewCloud struct {
	destroyPreviewCloud
	groupName string
	ruleID    string
}

func (c *destroyOpenLeftPreviewCloud) ListInterfaces(context.Context, string) ([]*provision.Interface, error) {
	groups := []provision.InterfaceGroup{{ID: "sg-open-1", Name: c.groupName}}
	return []*provision.Interface{
		{ID: "if-1", VM: &provision.InterfaceVM{ID: c.vm.ID, Name: c.vm.Name}, SecurityGroups: groups},
	}, nil
}

func (c *destroyOpenLeftPreviewCloud) ListSecurityGroups(context.Context, string) ([]*provision.SecurityGroup, error) {
	return []*provision.SecurityGroup{{ID: "sg-open-1", Name: c.groupName}}, nil
}

func (c *destroyOpenLeftPreviewCloud) ListSecurityGroupRules(context.Context, string) ([]*provision.SGRule, error) {
	return []*provision.SGRule{{
		ID:             c.ruleID,
		Direction:      "ingress",
		IPProtocol:     "tcp",
		PortRange:      "2222:2222",
		RemoteIPPrefix: "0.0.0.0/0",
		State:          "created",
	}}, nil
}

func TestDestroy_TargetedPreviewOpenLeftUntrustedAndCleanApproval(t *testing.T) {
	const (
		projectID = "00000000-0000-4000-8000-000000000001"
		vmID      = "00000000-0000-4000-8000-0000000000e2"
		vmName    = "vm-canary-untrusted"
		groupName = "sg-canary-untrusted"
		ruleID    = "rule-canary-2222"
	)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))
	t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
	t.Setenv(config.EnvConfigDir, filepath.Join(home, "config", "evo"))

	dir := t.TempDir()
	cloud := &destroyOpenLeftPreviewCloud{
		destroyPreviewCloud: destroyPreviewCloud{
			vm: &provision.VM{ID: vmID, Name: vmName, Status: "active", FloatingIP: "203.0.113.99", CreatedAt: time.Now().Add(-time.Hour)},
		},
		groupName: groupName,
		ruleID:    ruleID,
	}
	s := provisionServerAt(dir, cloud)
	targeted, isErr := callToolOverTransport(t, s, "stdio", "destroy", map[string]any{"vm_id": vmID})
	if !isErr || targeted["status"] != "confirmation_required" {
		t.Fatalf("targeted destroy preview = %v (isErr=%v), want confirmation_required", targeted, isErr)
	}
	if targeted["approval"] != approvalNote {
		t.Errorf("targeted destroy preview approval = %q, want standard static approvalNote", targeted["approval"])
	}
	msg, _ := targeted["message"].(string)
	for _, leak := range []string{vmName, vmID, groupName, ruleID, "2222:2222", "203.0.113.99"} {
		if strings.Contains(msg, leak) {
			t.Errorf("targeted destroy preview message leaked cloud value %q: %q", leak, msg)
		}
		if approval, _ := targeted["approval"].(string); strings.Contains(approval, leak) {
			t.Errorf("targeted destroy preview approval leaked cloud value %q: %q", leak, approval)
		}
	}
	untrusted := map[string]bool{}
	for _, f := range asSlice(targeted["_untrusted"]) {
		if name, ok := f.(string); ok {
			untrusted[name] = true
		}
	}
	for _, want := range []string{"project_id", "target", "open_to_internet_left", "floating_ip"} {
		if !untrusted[want] {
			t.Errorf("targeted destroy preview _untrusted missing %q: %v", want, targeted["_untrusted"])
		}
	}
	for _, clean := range []string{"approval", "message"} {
		if untrusted[clean] {
			t.Errorf("targeted destroy preview _untrusted must not include static field %q: %v", clean, targeted["_untrusted"])
		}
	}
	for k, v := range targeted {
		if k == "_untrusted" || untrusted[k] {
			continue
		}
		raw, _ := json.Marshal(v)
		for _, leak := range []string{vmName, vmID, groupName, ruleID, "2222:2222", "203.0.113.99"} {
			if strings.Contains(string(raw), leak) {
				t.Errorf("trusted field %q contains cloud value %q outside _untrusted: %s", k, leak, raw)
			}
		}
	}
}

func TestDestroy_RecordedVMPreviewKeepsIDOutOfProvenanceOverStdioAndHTTP(t *testing.T) {
	const (
		projectID = "00000000-0000-4000-8000-000000000001"
		vmID      = "00000000-0000-4000-8000-0000000000e3"
		vmName    = "vm-recorded-canary"
	)

	// Verify destroy previews for a recorded VM (where DeploymentRecord.ID == vmID)
	// mark provenance in _untrusted and never leak vmID or vmName into any
	// non-_untrusted field over stdio or HTTP.
	for _, transport := range []string{"stdio", "http"} {
		t.Run(transport, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))
			t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
			t.Setenv(config.EnvConfigDir, filepath.Join(home, "config", "evo"))

			dir := t.TempDir()
			now := time.Now()
			sf := &state.File{
				Deployments: []state.DeploymentRecord{{
					ID:        vmID,
					VMID:      vmID,
					VMName:    vmName,
					ProjectID: projectID,
					Status:    "running",
					CreatedAt: now.Add(-time.Hour),
					UpdatedAt: now,
				}},
			}
			if err := state.Write(state.DefaultPath(dir), sf); err != nil {
				t.Fatal(err)
			}
			cloud := &destroyPreviewCloud{
				vm: &provision.VM{ID: vmID, Name: vmName, Status: "active", CreatedAt: now.Add(-30 * time.Minute)},
			}
			s := provisionServerAt(dir, cloud)

			for _, args := range []map[string]any{{}, {"vm_id": vmID}} {
				preview, isErr := callToolOverTransport(t, s, transport, "destroy", args)
				if !isErr || preview["status"] != "confirmation_required" {
					t.Fatalf("destroy(%v) = %v (isErr=%v), want confirmation_required", args, preview, isErr)
				}
				untrusted := map[string]bool{}
				for _, f := range asSlice(preview["_untrusted"]) {
					if k, ok := f.(string); ok {
						untrusted[k] = true
					}
				}
				if _, hasProv := preview["provenance"]; hasProv && !untrusted["provenance"] {
					t.Errorf("destroy(%v) has provenance outside _untrusted: %v", args, preview["_untrusted"])
				}
				for k, v := range preview {
					if k == "_untrusted" || untrusted[k] {
						continue
					}
					raw, _ := json.Marshal(v)
					for _, leak := range []string{vmID, vmName} {
						if strings.Contains(string(raw), leak) {
							t.Errorf("destroy(%v) trusted field %q leaked %q outside _untrusted: %s", args, k, leak, raw)
						}
					}
				}
			}
		})
	}
}

type multiVMPreviewCloud struct {
	provisionCloud
	mu         sync.Mutex
	vms        []*provision.VM
	deletedIDs []string
	deleteErr  error
}

func (c *multiVMPreviewCloud) ListVMsInProject(context.Context, string) ([]*provision.VM, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]*provision.VM, 0, len(c.vms))
	for _, v := range c.vms {
		cp := *v
		out = append(out, &cp)
	}
	return out, nil
}

func (c *multiVMPreviewCloud) GetVM(_ context.Context, id string) (*provision.VM, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, v := range c.vms {
		if v.ID == id {
			cp := *v
			return &cp, nil
		}
	}
	return nil, clerrors.New(clerrors.CodeVMNotFound, "not found", "")
}

func (c *multiVMPreviewCloud) GetVMDetail(ctx context.Context, id string) (*provision.VMDetail, error) {
	v, err := c.GetVM(ctx, id)
	if err != nil {
		return nil, err
	}
	return &provision.VMDetail{ID: v.ID, Name: v.Name, State: v.Status}, nil
}

func (*multiVMPreviewCloud) ListInterfaces(context.Context, string) ([]*provision.Interface, error) {
	return nil, nil
}

func (c *multiVMPreviewCloud) DeleteVMInProject(ctx context.Context, id, _ string) error {
	return c.DeleteVM(ctx, id)
}

func (c *multiVMPreviewCloud) DeleteVM(_ context.Context, id string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.deleteErr != nil {
		return c.deleteErr
	}
	c.deletedIDs = append(c.deletedIDs, id)
	kept := c.vms[:0]
	for _, v := range c.vms {
		if v.ID != id {
			kept = append(kept, v)
		}
	}
	c.vms = kept
	return nil
}

func TestDestroy_PreviewByNameRequiresVMIDAndBlocksNameSwapOverStdioAndHTTP(t *testing.T) {
	const (
		vmA = "00000000-0000-4000-8000-0000000000a1"
		vmB = "00000000-0000-4000-8000-0000000000b2"
	)

	for _, transport := range []string{"stdio", "http"} {
		t.Run(transport, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))
			t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
			t.Setenv(config.EnvConfigDir, filepath.Join(home, "config", "evo"))

			dir := t.TempDir()
			cloud := &multiVMPreviewCloud{
				vms: []*provision.VM{
					{ID: vmA, Name: "web", Status: "active", CreatedAt: time.Now().Add(-time.Hour)},
				},
			}
			s := provisionServerAt(dir, cloud)

			// 1. Preview by name attaches approvalNoteDestroyByName and pins vmA.
			preview, isErr := callToolOverTransport(t, s, transport, "destroy", map[string]any{"name": "web"})
			if !isErr || preview["status"] != "confirmation_required" {
				t.Fatalf("destroy(name=web) = %v (isErr=%v), want confirmation_required", preview, isErr)
			}
			if preview["approval"] != approvalNoteDestroyByName {
				t.Errorf("destroy(name=web) approval = %q, want approvalNoteDestroyByName", preview["approval"])
			}

			// 2. Confirming by name even before any swap is refused with USAGE.
			refusedSame, isErr := callToolOverTransport(t, s, transport, "destroy", map[string]any{"name": "web", "confirmed": true})
			if !isErr || refusedSame["reason"] != "USAGE" {
				t.Fatalf("destroy(name=web, confirmed=true) = %v (isErr=%v), want USAGE", refusedSame, isErr)
			}
			if len(cloud.deletedIDs) != 0 {
				t.Fatalf("deletedIDs = %v, want none", cloud.deletedIDs)
			}

			// 3. Swap VM name "web" to vmB (rename vmA -> web-old, create vmB as web).
			cloud.mu.Lock()
			cloud.vms = []*provision.VM{
				{ID: vmA, Name: "web-old", Status: "active", CreatedAt: time.Now().Add(-time.Hour)},
				{ID: vmB, Name: "web", Status: "active", CreatedAt: time.Now()},
			}
			cloud.mu.Unlock()

			refusedSwap, isErr := callToolOverTransport(t, s, transport, "destroy", map[string]any{"name": "web", "confirmed": true})
			if !isErr || refusedSwap["reason"] != "USAGE" {
				t.Fatalf("destroy(name=web, confirmed=true) after swap = %v (isErr=%v), want USAGE", refusedSwap, isErr)
			}
			if len(cloud.deletedIDs) != 0 {
				t.Fatalf("deletedIDs after swap = %v, want none", cloud.deletedIDs)
			}

			// 4. Confirming with pinned vm_id=vmA deletes only vmA, leaving vmB intact.
			deleted, isErr := callToolOverTransport(t, s, transport, "destroy", map[string]any{"vm_id": vmA, "confirmed": true})
			if isErr || deleted["status"] != "ok" {
				t.Fatalf("destroy(vm_id=vmA, confirmed=true) = %v (isErr=%v), want ok", deleted, isErr)
			}
			if len(cloud.deletedIDs) != 1 || cloud.deletedIDs[0] != vmA {
				t.Fatalf("deletedIDs = %v, want [%s]", cloud.deletedIDs, vmA)
			}
		})
	}
}

// M7: Confirming destroy by name must be refused with USAGE identically after
// server restart (new Registry/Server), across two clients, and after a failed
// delete by vm_id (which must never clear the UUID requirement before
// confirmed deletion).
func TestDestroy_ByNameUUIDRequirementSurvivesRestartTwoClientsAndFailedDelete(t *testing.T) {
	const (
		vmA = "00000000-0000-4000-8000-0000000000c1"
		vmB = "00000000-0000-4000-8000-0000000000c2"
	)

	for _, transport := range []string{"stdio", "http"} {
		t.Run(transport, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))
			t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
			t.Setenv(config.EnvConfigDir, filepath.Join(home, "config", "evo"))

			dir := t.TempDir()
			cloud := &multiVMPreviewCloud{
				vms: []*provision.VM{
					{ID: vmA, Name: "web", Status: "active", CreatedAt: time.Now().Add(-time.Hour)},
				},
			}

			// 1. Server 1 previews by name.
			s1 := provisionServerAt(dir, cloud)
			preview, isErr := callToolOverTransport(t, s1, transport, "destroy", map[string]any{"name": "web"})
			if !isErr || preview["status"] != "confirmation_required" {
				t.Fatalf("s1 preview = %v (isErr=%v), want confirmation_required", preview, isErr)
			}

			// 2. Restart / second client instance (fresh Server + Registry):
			// confirming by name must still be refused with USAGE, 0 deletes.
			s2 := provisionServerAt(dir, cloud)
			afterRestart, isErr := callToolOverTransport(t, s2, transport, "destroy", map[string]any{"name": "web", "confirmed": true})
			if !isErr || afterRestart["reason"] != "USAGE" {
				t.Fatalf("after restart destroy(name=web, confirmed=true) = %v (isErr=%v), want USAGE", afterRestart, isErr)
			}
			if len(cloud.deletedIDs) != 0 {
				t.Fatalf("deletedIDs after restart = %v, want none", cloud.deletedIDs)
			}

			// 3. Preview on s2, then attempt delete by vm_id that FAILS (500):
			// the pin must NOT be cleared on failure, and a subsequent confirm
			// by name (even after swapping "web" to vmB) must still be refused.
			_, _ = callToolOverTransport(t, s2, transport, "destroy", map[string]any{"name": "web"})
			cloud.mu.Lock()
			cloud.deleteErr = clerrors.New(clerrors.CodeAPIError, "backend 500", "")
			cloud.mu.Unlock()
			failedDel, isErr := callToolOverTransport(t, s2, transport, "destroy", map[string]any{"vm_id": vmA, "confirmed": true})
			if !isErr {
				t.Fatalf("expected failed delete on 500, got %v", failedDel)
			}

			cloud.mu.Lock()
			cloud.deleteErr = nil
			cloud.vms = []*provision.VM{
				{ID: vmA, Name: "web-old", Status: "active", CreatedAt: time.Now().Add(-time.Hour)},
				{ID: vmB, Name: "web", Status: "active", CreatedAt: time.Now()},
			}
			cloud.mu.Unlock()

			afterFailByName, isErr := callToolOverTransport(t, s2, transport, "destroy", map[string]any{"name": "web", "confirmed": true})
			if !isErr || afterFailByName["reason"] != "USAGE" {
				t.Fatalf("after failed vm_id delete, destroy(name=web, confirmed=true) = %v (isErr=%v), want USAGE", afterFailByName, isErr)
			}
			if len(cloud.deletedIDs) != 0 {
				t.Fatalf("deletedIDs after failed delete + name retry = %v, want none", cloud.deletedIDs)
			}

			// 4. Confirming with vm_id=vmA now succeeds and deletes only vmA.
			okDel, isErr := callToolOverTransport(t, s2, transport, "destroy", map[string]any{"vm_id": vmA, "confirmed": true})
			if isErr || okDel["status"] != "ok" {
				t.Fatalf("destroy(vm_id=vmA, confirmed=true) = %v (isErr=%v), want ok", okDel, isErr)
			}
			if len(cloud.deletedIDs) != 1 || cloud.deletedIDs[0] != vmA {
				t.Fatalf("deletedIDs = %v, want [%s]", cloud.deletedIDs, vmA)
			}
		})
	}
}

// MEDIUM 6: Direct confirmed destroy by name for a missing/disappeared VM
// returns already_deleted (or NOT_FOUND when project-bound) with 0 DELETEs,
// matching docs/mcp.md H15, tools/list, and changelog.d/mcp-deploy-ux.md.
func TestDestroy_ByNameMissingTarget_AlreadyDeletedWithZeroDeletes(t *testing.T) {
	for _, transport := range []string{"stdio", "http"} {
		t.Run(transport, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))
			t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
			t.Setenv(config.EnvConfigDir, filepath.Join(home, "config", "evo"))

			dir := t.TempDir()
			cloud := &multiVMPreviewCloud{vms: nil}

			// Unrestricted server: missing VM by name -> already_deleted, 0 DELETEs.
			s := provisionServerAt(dir, cloud)
			ans, isErr := callToolOverTransport(t, s, transport, "destroy", map[string]any{"name": "gone-vm", "confirmed": true})
			if isErr || ans["status"] != "already_deleted" {
				t.Fatalf("unrestricted missing destroy(name=gone-vm, confirmed=true) = %v (isErr=%v), want status=already_deleted", ans, isErr)
			}
			if len(cloud.deletedIDs) != 0 {
				t.Fatalf("deletedIDs = %v, want 0 deletes", cloud.deletedIDs)
			}

			// Project-bound (--allow-project) server: missing VM by name -> NOT_FOUND, 0 DELETEs.
			sBound := provisionServerAt(dir, cloud)
			sBound.SetProjectBound()
			ansBound, isErrBound := callToolOverTransport(t, sBound, transport, "destroy", map[string]any{"name": "gone-vm", "confirmed": true})
			if !isErrBound || ansBound["reason"] != "NOT_FOUND" {
				t.Fatalf("project-bound missing destroy(name=gone-vm, confirmed=true) = %v (isErr=%v), want reason=NOT_FOUND", ansBound, isErrBound)
			}
			if len(cloud.deletedIDs) != 0 {
				t.Fatalf("project-bound deletedIDs = %v, want 0 deletes", cloud.deletedIDs)
			}
		})
	}
}

func TestMCPDestroy_AllowProjectNameConfirmHint(t *testing.T) {
	const (
		vmA = "00000000-0000-4000-8000-0000000000e1"
		vmB = "00000000-0000-4000-8000-0000000000e2"
	)

	newServer := func(t *testing.T, cloud *multiVMPreviewCloud) *Server {
		t.Helper()
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		t.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))
		t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
		t.Setenv(config.EnvConfigDir, filepath.Join(home, "config", "evo"))
		s := provisionServerAt(t.TempDir(), cloud)
		s.SetProjectBound()
		return s
	}

	t.Run("existing_vm_in_allowed_project_suggests_vm_id_not_gone", func(t *testing.T) {
		for _, transport := range []string{"stdio", "http"} {
			t.Run(transport, func(t *testing.T) {
				cloud := &multiVMPreviewCloud{
					vms: []*provision.VM{{ID: vmA, Name: "evo-shop", Status: "active"}},
				}
				s := newServer(t, cloud)

				// Preview by name succeeds and returns UUID.
				prev, prevErr := callToolOverTransport(t, s, transport, "destroy", map[string]any{"name": "evo-shop"})
				if !prevErr || prev["status"] != "confirmation_required" {
					t.Fatalf("preview = %v (isErr=%v), want confirmation_required", prev, prevErr)
				}

				// Confirm by name returns USAGE with vm_id hint, not "gone from allowed project list".
				ans, isErr := callToolOverTransport(t, s, transport, "destroy", map[string]any{"name": "evo-shop", "confirmed": true})
				hint, _ := ans["hint"].(string)
				if !isErr || ans["status"] != "error" || ans["reason"] != "USAGE" {
					t.Fatalf("confirm by name = %v (isErr=%v), want status=error reason=USAGE", ans, isErr)
				}
				if !strings.Contains(hint, "vm_id") || !strings.Contains(hint, vmA) {
					t.Fatalf("hint = %q, want vm_id guidance mentioning %s", hint, vmA)
				}
				if strings.Contains(hint, "allowed project list") {
					t.Fatalf("hint = %q, must not claim existing VM is gone from allowed project list", hint)
				}
				if len(cloud.deletedIDs) != 0 {
					t.Fatalf("deletedIDs = %v, want 0 deletes", cloud.deletedIDs)
				}
			})
		}
	})

	t.Run("direct_confirm_by_name_without_preview_suggests_vm_id", func(t *testing.T) {
		cloud := &multiVMPreviewCloud{
			vms: []*provision.VM{{ID: vmA, Name: "evo-shop", Status: "active"}},
		}
		s := newServer(t, cloud)
		ans, isErr := callToolOverTransport(t, s, "stdio", "destroy", map[string]any{"name": "evo-shop", "confirmed": true})
		hint, _ := ans["hint"].(string)
		if !isErr || ans["status"] != "error" || ans["reason"] != "USAGE" {
			t.Fatalf("direct confirm by name = %v (isErr=%v), want status=error reason=USAGE", ans, isErr)
		}
		if !strings.Contains(hint, "vm_id") || !strings.Contains(hint, vmA) || strings.Contains(hint, "allowed project list") {
			t.Fatalf("hint = %q, want vm_id guidance for %s without gone-from-list claim", hint, vmA)
		}
		if len(cloud.deletedIDs) != 0 {
			t.Fatalf("deletedIDs = %v, want 0 deletes", cloud.deletedIDs)
		}
	})

	t.Run("swapped_name_when_previewed_vm_gone_reports_gone_from_allowed_project_list", func(t *testing.T) {
		cloud := &multiVMPreviewCloud{
			vms: []*provision.VM{{ID: vmA, Name: "evo-shop", Status: "active"}},
		}
		s := newServer(t, cloud)
		if prev, err := callToolOverTransport(t, s, "stdio", "destroy", map[string]any{"name": "evo-shop"}); !err || prev["status"] != "confirmation_required" {
			t.Fatalf("preview = %v (isErr=%v), want confirmation_required", prev, err)
		}
		// Replace vmA with vmB under the same name (vmA is gone from the allowed project).
		cloud.mu.Lock()
		cloud.vms = []*provision.VM{{ID: vmB, Name: "evo-shop", Status: "active"}}
		cloud.mu.Unlock()

		ans, isErr := callToolOverTransport(t, s, "stdio", "destroy", map[string]any{"name": "evo-shop", "confirmed": true})
		hint, _ := ans["hint"].(string)
		if !isErr || ans["status"] != "error" || ans["reason"] != "USAGE" {
			t.Fatalf("swapped gone confirm = %v (isErr=%v), want status=error reason=USAGE", ans, isErr)
		}
		if !strings.Contains(hint, "gone from this server's allowed project list") {
			t.Fatalf("hint = %q, want gone-from-allowed-project-list message", hint)
		}
		if len(cloud.deletedIDs) != 0 {
			t.Fatalf("deletedIDs = %v, want 0 deletes", cloud.deletedIDs)
		}
	})

	t.Run("swapped_name_when_previewed_vm_still_listed_suggests_vm_id", func(t *testing.T) {
		cloud := &multiVMPreviewCloud{
			vms: []*provision.VM{{ID: vmA, Name: "evo-shop", Status: "active"}},
		}
		s := newServer(t, cloud)
		if prev, err := callToolOverTransport(t, s, "stdio", "destroy", map[string]any{"name": "evo-shop"}); !err || prev["status"] != "confirmation_required" {
			t.Fatalf("preview = %v (isErr=%v), want confirmation_required", prev, err)
		}
		// Rename vmA and give "evo-shop" to vmB; vmA is still in the allowed project list.
		cloud.mu.Lock()
		cloud.vms = []*provision.VM{
			{ID: vmA, Name: "evo-shop-old", Status: "active"},
			{ID: vmB, Name: "evo-shop", Status: "active"},
		}
		cloud.mu.Unlock()

		ans, isErr := callToolOverTransport(t, s, "stdio", "destroy", map[string]any{"name": "evo-shop", "confirmed": true})
		hint, _ := ans["hint"].(string)
		if !isErr || ans["status"] != "error" || ans["reason"] != "USAGE" {
			t.Fatalf("swapped listed confirm = %v (isErr=%v), want status=error reason=USAGE", ans, isErr)
		}
		if !strings.Contains(hint, "vm_id") || !strings.Contains(hint, vmA) || strings.Contains(hint, "allowed project list") {
			t.Fatalf("hint = %q, want vm_id guidance for %s without gone-from-list claim", hint, vmA)
		}
		if len(cloud.deletedIDs) != 0 {
			t.Fatalf("deletedIDs = %v, want 0 deletes", cloud.deletedIDs)
		}
	})

	t.Run("missing_vm_in_allowed_project_keeps_not_found_hint", func(t *testing.T) {
		cloud := &multiVMPreviewCloud{vms: nil}
		s := newServer(t, cloud)
		ans, isErr := callToolOverTransport(t, s, "stdio", "destroy", map[string]any{"name": "evo-missing", "confirmed": true})
		hint, _ := ans["hint"].(string)
		if !isErr || ans["status"] != "error" || ans["reason"] != "NOT_FOUND" {
			t.Fatalf("missing vm confirm = %v (isErr=%v), want status=error reason=NOT_FOUND", ans, isErr)
		}
		if hint == "" || !strings.Contains(hint, "list of the project's resources") {
			t.Fatalf("missing vm hint = %q, want missing-resource guidance", hint)
		}
		if len(cloud.deletedIDs) != 0 {
			t.Fatalf("deletedIDs = %v, want 0 deletes", cloud.deletedIDs)
		}
	})
}

type lostFIPDestroyCloud struct {
	destroyPreviewCloud
	fips         []*provision.FloatingIP
	listFIPs     []*provision.FloatingIP
	deletedFIPs  []string
	onDeleteVM   func(*lostFIPDestroyCloud)
	onWaitVMGone func()
}

func (c *lostFIPDestroyCloud) DeleteVMInProject(ctx context.Context, id, project string) error {
	err := c.destroyPreviewCloud.DeleteVMInProject(ctx, id, project)
	if err == nil && c.onDeleteVM != nil {
		c.onDeleteVM(c)
	}
	return err
}

func (c *lostFIPDestroyCloud) GetVM(ctx context.Context, id string) (*provision.VM, error) {
	c.mu.Lock()
	gone := c.vm == nil || c.vm.ID != id
	var hook func()
	if gone && c.onWaitVMGone != nil {
		hook = c.onWaitVMGone
		c.onWaitVMGone = nil
	}
	c.mu.Unlock()
	if hook != nil {
		hook()
	}
	return c.destroyPreviewCloud.GetVM(ctx, id)
}

func (c *lostFIPDestroyCloud) ListFloatingIPs(context.Context, string) ([]*provision.FloatingIP, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	src := c.fips
	if c.listFIPs != nil {
		src = c.listFIPs
	}
	out := make([]*provision.FloatingIP, 0, len(src))
	for _, f := range src {
		if f != nil {
			cp := *f
			out = append(out, &cp)
		}
	}
	return out, nil
}

func (c *lostFIPDestroyCloud) GetFloatingIP(_ context.Context, id string) (*provision.FloatingIP, error) {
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

func (c *lostFIPDestroyCloud) DeleteFloatingIP(_ context.Context, id, _ string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deletedFIPs = append(c.deletedFIPs, id)
	kept := c.fips[:0]
	for _, f := range c.fips {
		if f != nil && f.ID != id {
			kept = append(kept, f)
		}
	}
	c.fips = kept
	return nil
}

func (c *lostFIPDestroyCloud) fipDeletes() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.deletedFIPs...)
}

func TestDestroyTargeted_LostFloatingIPsShownInPreviewOverStdio(t *testing.T) {
	const (
		projectID = "00000000-0000-4000-8000-000000000001"
		vmID      = "00000000-0000-4000-8000-0000000000e1"
		fipID     = "00000000-0000-4000-8000-0000000000f7"
		fipIP     = "203.0.113.71"
		fipName   = "lost-extra-fip"
		attempt   = "evo-fip-stdio-lost-1"
	)

	newWorld := func(t *testing.T, receipt state.LostFloatingIP, card *provision.FloatingIP) (*Server, *lostFIPDestroyCloud, string) {
		t.Helper()
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		t.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))
		t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
		t.Setenv(config.EnvConfigDir, filepath.Join(home, "config", "evo"))

		dir := t.TempDir()
		cloud := &lostFIPDestroyCloud{
			destroyPreviewCloud: destroyPreviewCloud{
				vm: &provision.VM{ID: vmID, Name: "evo-lost-demo", Status: "active", CreatedAt: time.Now().Add(-time.Hour)},
			},
			fips: []*provision.FloatingIP{card},
		}
		sf := &state.File{
			Version: state.CurrentVersion,
			Deployments: []state.DeploymentRecord{{
				ID:        vmID,
				VMID:      vmID,
				VMName:    "evo-lost-demo",
				ProjectID: projectID,
				Status:    "running",
				CreatedAt: time.Now().Add(-time.Hour),
				UpdatedAt: time.Now(),
			}},
			LostFloatingIPs: []state.LostFloatingIP{receipt},
		}
		if err := state.Write(state.DefaultPath(dir), sf); err != nil {
			t.Fatal(err)
		}
		return provisionServerAt(dir, cloud), cloud, dir
	}

	for _, withID := range []bool{true, false} {
		label := "without_id"
		recID := ""
		if withID {
			label = "with_id"
			recID = fipID
		}

		t.Run("releasable_"+label, func(t *testing.T) {
			receipt := state.LostFloatingIP{
				ID:          recID,
				Name:        fipName,
				Attempt:     attempt,
				ProjectID:   projectID,
				VMName:      "evo-lost-demo",
				VMID:        vmID,
				RequestedAt: time.Now().Add(-time.Minute),
			}
			card := &provision.FloatingIP{
				ID:          fipID,
				Name:        fipName,
				Description: attempt,
				IPAddress:   fipIP,
				State:       "available",
			}
			s, cloud, dir := newWorld(t, receipt, card)

			prev, isErr := callToolOverTransport(t, s, "stdio", "destroy", map[string]any{"vm_id": vmID})
			if !isErr || prev["status"] != "confirmation_required" {
				t.Fatalf("preview = %v (isErr=%v), want confirmation_required", prev, isErr)
			}
			fipText, _ := prev["floating_ip"].(string)
			if strings.Contains(strings.ToLower(fipText), "none:") || !strings.Contains(fipText, "will be released") || !strings.Contains(fipText, fipName) || !strings.Contains(fipText, fipID) {
				t.Fatalf("targeted preview floating_ip = %q, want release of %s/%s and no none", fipText, fipID, fipName)
			}
			if got := cloud.fipDeletes(); len(got) != 0 {
				t.Fatalf("preview sent DELETE FIP: %v", got)
			}

			execAns, execErr := callToolOverTransport(t, s, "stdio", "destroy", map[string]any{"vm_id": vmID, "confirmed": true})
			if execErr || execAns["status"] != "ok" {
				t.Fatalf("confirmed destroy = %v (isErr=%v), want ok", execAns, execErr)
			}
			if got := cloud.fipDeletes(); len(got) != 1 || got[0] != fipID {
				t.Fatalf("deleted FIPs = %v, want [%s]", got, fipID)
			}
			sfAfter, err := state.Read(state.DefaultPath(dir))
			if err != nil {
				t.Fatal(err)
			}
			if len(sfAfter.LostFloatingIPs) != 0 || sfAfter.ActiveDeployment() != nil {
				t.Fatalf("state after release = %+v, want empty", sfAfter)
			}
		})

		for _, delTC := range []struct {
			name   string
			state  string
			status string
		}{
			{name: "status_deleting", status: "deleting"},
			{name: "state_erasing", state: "ERASING"},
			{name: "state_padded_deleting", state: " deleting "},
		} {
			t.Run("deleting_"+label+"_"+delTC.name, func(t *testing.T) {
				receipt := state.LostFloatingIP{
					ID:          recID,
					Name:        fipName,
					Attempt:     attempt,
					ProjectID:   projectID,
					VMName:      "evo-lost-demo",
					VMID:        vmID,
					RequestedAt: time.Now().Add(-time.Minute),
				}
				card := &provision.FloatingIP{
					ID:          fipID,
					Name:        fipName,
					Description: attempt,
					IPAddress:   fipIP,
					State:       delTC.state,
					Status:      delTC.status,
				}
				s, cloud, dir := newWorld(t, receipt, card)

				prev, isErr := callToolOverTransport(t, s, "stdio", "destroy", map[string]any{"vm_id": vmID})
				if !isErr || prev["status"] != "confirmation_required" {
					t.Fatalf("preview = %v (isErr=%v), want confirmation_required", prev, isErr)
				}
				fipText, _ := prev["floating_ip"].(string)
				if strings.Contains(strings.ToLower(fipText), "none:") || strings.Contains(fipText, "will be released") || !strings.Contains(fipText, "will be kept") || !strings.Contains(fipText, fipName) {
					t.Fatalf("targeted preview floating_ip = %q, want keep of %s and no none/release", fipText, fipName)
				}
				msgText, _ := prev["message"].(string)
				if !strings.Contains(msgText, "kept for retry") {
					t.Fatalf("targeted preview message = %q, want kept for retry", msgText)
				}

				execAns, execErr := callToolOverTransport(t, s, "stdio", "destroy", map[string]any{"vm_id": vmID, "confirmed": true})
				if execErr || execAns["status"] != "partial" || execAns["cleanup_pending"] != true {
					t.Fatalf("confirmed destroy = %v (isErr=%v), want status=partial cleanup_pending=true", execAns, execErr)
				}
				if got := cloud.fipDeletes(); len(got) != 0 {
					t.Fatalf("deleting FIP must not be deleted, got %v", got)
				}
				sfAfter, err := state.Read(state.DefaultPath(dir))
				if err != nil {
					t.Fatal(err)
				}
				if len(sfAfter.LostFloatingIPs) != 1 || sfAfter.ActiveDeployment() == nil {
					t.Fatalf("state after partial deleting = %+v, want preserved receipt and deployment", sfAfter)
				}
			})

			t.Run("deleting_interface_only_"+label+"_"+delTC.name, func(t *testing.T) {
				receipt := state.LostFloatingIP{
					ID:          recID,
					Name:        fipName,
					Attempt:     attempt,
					ProjectID:   projectID,
					VMName:      "evo-lost-demo",
					VMID:        vmID,
					RequestedAt: time.Now().Add(-time.Minute),
				}
				card := &provision.FloatingIP{
					ID:          fipID,
					Name:        fipName,
					Description: attempt,
					IPAddress:   fipIP,
					State:       delTC.state,
					Status:      delTC.status,
					Interface:   json.RawMessage(`{"id":"iface-only-lost-1"}`),
				}
				s, cloud, dir := newWorld(t, receipt, card)

				prev, isErr := callToolOverTransport(t, s, "stdio", "destroy", map[string]any{"vm_id": vmID})
				if !isErr || prev["status"] != "confirmation_required" {
					t.Fatalf("preview = %v (isErr=%v), want confirmation_required", prev, isErr)
				}
				fipText, _ := prev["floating_ip"].(string)
				if strings.Contains(strings.ToLower(fipText), "none:") || strings.Contains(fipText, "will be released") || !strings.Contains(fipText, "will be kept") || !strings.Contains(fipText, fipName) {
					t.Fatalf("targeted preview floating_ip = %q, want keep of %s and no none/release", fipText, fipName)
				}
				msgText, _ := prev["message"].(string)
				if !strings.Contains(msgText, "kept for retry") {
					t.Fatalf("targeted preview message = %q, want kept for retry", msgText)
				}

				execAns, execErr := callToolOverTransport(t, s, "stdio", "destroy", map[string]any{"vm_id": vmID, "confirmed": true})
				if execErr || execAns["status"] != "partial" || execAns["cleanup_pending"] != true {
					t.Fatalf("confirmed destroy = %v (isErr=%v), want status=partial cleanup_pending=true", execAns, execErr)
				}
				if got := cloud.fipDeletes(); len(got) != 0 {
					t.Fatalf("deleting Interface-only FIP must not be deleted, got %v", got)
				}
				sfAfter, err := state.Read(state.DefaultPath(dir))
				if err != nil {
					t.Fatal(err)
				}
				if len(sfAfter.LostFloatingIPs) != 1 || sfAfter.ActiveDeployment() == nil {
					t.Fatalf("state after partial deleting Interface-only = %+v, want preserved receipt and deployment", sfAfter)
				}
			})
		}

		t.Run("in_use_unbound_transitions_available_on_delete_vm_"+label, func(t *testing.T) {
			receipt := state.LostFloatingIP{
				ID:          recID,
				Name:        fipName,
				Attempt:     attempt,
				ProjectID:   projectID,
				VMName:      "evo-lost-demo",
				VMID:        vmID,
				RequestedAt: time.Now().Add(-time.Minute),
			}
			card := &provision.FloatingIP{
				ID:          fipID,
				Name:        fipName,
				Description: attempt,
				IPAddress:   fipIP,
				State:       "in_use",
			}
			s, cloud, dir := newWorld(t, receipt, card)
			cloud.onDeleteVM = func(c *lostFIPDestroyCloud) {
				c.mu.Lock()
				defer c.mu.Unlock()
				for _, f := range c.fips {
					if f != nil && f.ID == fipID {
						f.State = "available"
						f.Status = ""
					}
				}
			}

			prev, isErr := callToolOverTransport(t, s, "stdio", "destroy", map[string]any{"vm_id": vmID})
			if !isErr || prev["status"] != "confirmation_required" {
				t.Fatalf("preview = %v (isErr=%v), want confirmation_required", prev, isErr)
			}
			fipText, _ := prev["floating_ip"].(string)
			if strings.Contains(fipText, "will be released") || !strings.Contains(fipText, "will be kept") || !strings.Contains(fipText, fipName) {
				t.Fatalf("targeted preview floating_ip = %q, want keep of %s and no release", fipText, fipName)
			}

			execAns, execErr := callToolOverTransport(t, s, "stdio", "destroy", map[string]any{"vm_id": vmID, "confirmed": true})
			if execErr || execAns["status"] != "partial" || execAns["cleanup_pending"] != true {
				t.Fatalf("confirmed destroy = %v (isErr=%v), want status=partial cleanup_pending=true", execAns, execErr)
			}
			if got := cloud.fipDeletes(); len(got) != 0 {
				t.Fatalf("pre-delete blocked FIP must not be deleted after transitioning to available, got %v", got)
			}
			sfAfter, err := state.Read(state.DefaultPath(dir))
			if err != nil {
				t.Fatal(err)
			}
			if len(sfAfter.LostFloatingIPs) != 1 || sfAfter.ActiveDeployment() == nil {
				t.Fatalf("state after pre-delete blocked transition = %+v, want preserved receipt and deployment", sfAfter)
			}
		})

		t.Run("list_available_get_in_use_unbound_transitions_available_on_delete_vm_"+label, func(t *testing.T) {
			receipt := state.LostFloatingIP{
				ID:          recID,
				Name:        fipName,
				Attempt:     attempt,
				ProjectID:   projectID,
				VMName:      "evo-lost-demo",
				VMID:        vmID,
				RequestedAt: time.Now().Add(-time.Minute),
			}
			card := &provision.FloatingIP{
				ID:          fipID,
				Name:        fipName,
				Description: attempt,
				IPAddress:   fipIP,
				State:       "in_use",
			}
			s, cloud, dir := newWorld(t, receipt, card)
			// ListFloatingIPs reports available while full GET reports in_use without
			// binding before DELETE VM; after DELETE VM, GET transitions to available.
			cloud.listFIPs = []*provision.FloatingIP{{
				ID:          fipID,
				Name:        fipName,
				Description: attempt,
				IPAddress:   fipIP,
				State:       "available",
			}}
			cloud.onDeleteVM = func(c *lostFIPDestroyCloud) {
				c.mu.Lock()
				defer c.mu.Unlock()
				for _, f := range c.fips {
					if f != nil && f.ID == fipID {
						f.State = "available"
						f.Status = ""
					}
				}
			}

			prev, isErr := callToolOverTransport(t, s, "stdio", "destroy", map[string]any{"vm_id": vmID})
			if !isErr || prev["status"] != "confirmation_required" {
				t.Fatalf("preview = %v (isErr=%v), want confirmation_required", prev, isErr)
			}
			fipText, _ := prev["floating_ip"].(string)
			if strings.Contains(fipText, "will be released") || !strings.Contains(fipText, "will be kept") || !strings.Contains(fipText, fipName) {
				t.Fatalf("targeted preview floating_ip = %q, want keep of %s and no release", fipText, fipName)
			}

			execAns, execErr := callToolOverTransport(t, s, "stdio", "destroy", map[string]any{"vm_id": vmID, "confirmed": true})
			if execErr || execAns["status"] != "partial" || execAns["cleanup_pending"] != true {
				t.Fatalf("confirmed destroy = %v (isErr=%v), want status=partial cleanup_pending=true", execAns, execErr)
			}
			if got := cloud.fipDeletes(); len(got) != 0 {
				t.Fatalf("LIST=available/GET=in_use_unbound FIP must not be deleted after transitioning to available, got %v", got)
			}
			sfAfter, err := state.Read(state.DefaultPath(dir))
			if err != nil {
				t.Fatal(err)
			}
			if len(sfAfter.LostFloatingIPs) != 1 || !sfAfter.LostFloatingIPs[0].Conflict || sfAfter.ActiveDeployment() == nil {
				t.Fatalf("state after LIST=available/GET=in_use_unbound = %+v, want preserved conflicted receipt and deployment", sfAfter)
			}
		})
	}
}

// A LostFloatingIP receipt added via state.Update between DELETE VM and
// WaitVMGone confirmation was never shown in the approved preview: the first
// confirmed targeted destroy must leave it untouched (0 DELETE FIP, partial,
// cleanup_pending=true), and a subsequent preview + confirmation releases it.
func TestDestroyTargeted_UnapprovedLostFloatingIPAddedDuringDeleteVM(t *testing.T) {
	const (
		projectID = "00000000-0000-4000-8000-000000000001"
		vmID      = "00000000-0000-4000-8000-0000000000e2"
		fipID     = "00000000-0000-4000-8000-0000000000f8"
		fipIP     = "203.0.113.82"
		fipName   = "late-extra-fip"
		attempt   = "evo-fip-stdio-late-1"
	)

	for _, withID := range []bool{true, false} {
		label := "without_id"
		recID := ""
		if withID {
			label = "with_id"
			recID = fipID
		}
		t.Run(label, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))
			t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
			t.Setenv(config.EnvConfigDir, filepath.Join(home, "config", "evo"))

			dir := t.TempDir()
			statePath := state.DefaultPath(dir)
			sf := &state.File{
				Version: state.CurrentVersion,
				Deployments: []state.DeploymentRecord{{
					ID:        vmID,
					VMID:      vmID,
					VMName:    "evo-late-demo",
					ProjectID: projectID,
					Status:    "running",
					CreatedAt: time.Now().Add(-time.Hour),
					UpdatedAt: time.Now(),
				}},
			}
			if err := state.Write(statePath, sf); err != nil {
				t.Fatal(err)
			}

			cloud := &lostFIPDestroyCloud{
				destroyPreviewCloud: destroyPreviewCloud{
					vm: &provision.VM{ID: vmID, Name: "evo-late-demo", Status: "active", CreatedAt: time.Now().Add(-time.Hour)},
				},
				fips: []*provision.FloatingIP{{
					ID:          fipID,
					Name:        fipName,
					Description: attempt,
					IPAddress:   fipIP,
					State:       "available",
				}},
			}
			lateReceipt := state.LostFloatingIP{
				ID:          recID,
				Name:        fipName,
				Attempt:     attempt,
				ProjectID:   projectID,
				VMName:      "evo-late-demo",
				VMID:        vmID,
				RequestedAt: time.Now().Add(-30 * time.Second),
			}
			cloud.onWaitVMGone = func() {
				if err := state.Update(statePath, time.Second, func(cur *state.File) error {
					cur.LostFloatingIPs = append(cur.LostFloatingIPs, lateReceipt)
					return nil
				}); err != nil {
					t.Errorf("inject late LostFloatingIP receipt: %v", err)
				}
			}
			s := provisionServerAt(dir, cloud)

			// 1. Initial preview sees no LostFloatingIPs.
			prev1, isErr1 := callToolOverTransport(t, s, "stdio", "destroy", map[string]any{"vm_id": vmID})
			if !isErr1 || prev1["status"] != "confirmation_required" {
				t.Fatalf("preview1 = %v (isErr=%v), want confirmation_required", prev1, isErr1)
			}

			// 2. Confirmed destroy deletes VM, late receipt arrives before WaitVMGone completes:
			//    must return partial, cleanup_pending=true, 0 DELETE FIP, keeping record & receipt.
			exec1, execErr1 := callToolOverTransport(t, s, "stdio", "destroy", map[string]any{"vm_id": vmID, "confirmed": true})
			if execErr1 || exec1["status"] != "partial" || exec1["cleanup_pending"] != true {
				t.Fatalf("first confirmed destroy = %v (isErr=%v), want status=partial cleanup_pending=true", exec1, execErr1)
			}
			if got := cloud.fipDeletes(); len(got) != 0 {
				t.Fatalf("unapproved late receipt must not be deleted on first call, got DELETE FIP: %v", got)
			}
			sfMid, err := state.Read(statePath)
			if err != nil {
				t.Fatal(err)
			}
			if len(sfMid.LostFloatingIPs) != 1 || sfMid.ActiveDeployment() == nil {
				t.Fatalf("state after first call = %+v, want preserved late receipt and active deployment", sfMid)
			}

			// 3. New preview shows the late receipt as releasable.
			prev2, isErr2 := callToolOverTransport(t, s, "stdio", "destroy", map[string]any{"vm_id": vmID})
			if !isErr2 || prev2["status"] != "confirmation_required" {
				t.Fatalf("preview2 = %v (isErr=%v), want confirmation_required", prev2, isErr2)
			}
			fipText2, _ := prev2["floating_ip"].(string)
			if !strings.Contains(fipText2, "will be released") || !strings.Contains(fipText2, fipName) {
				t.Fatalf("second preview floating_ip = %q, want release of %s", fipText2, fipName)
			}

			// 4. Fresh confirmation releases the now-approved receipt cleanly.
			exec2, execErr2 := callToolOverTransport(t, s, "stdio", "destroy", map[string]any{"vm_id": vmID, "confirmed": true})
			if execErr2 || exec2["cleanup_pending"] == true {
				t.Fatalf("second confirmed destroy = %v (isErr=%v), want clean completion", exec2, execErr2)
			}
			if got := cloud.fipDeletes(); len(got) != 1 || got[0] != fipID {
				t.Fatalf("deleted FIPs after second call = %v, want [%s]", got, fipID)
			}
			sfEnd, err := state.Read(statePath)
			if err != nil {
				t.Fatal(err)
			}
			if len(sfEnd.LostFloatingIPs) != 0 || sfEnd.ActiveDeployment() != nil {
				t.Fatalf("state after second call = %+v, want empty", sfEnd)
			}
		})

		t.Run("added_between_preview_and_confirm_"+label, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))
			t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
			t.Setenv(config.EnvConfigDir, filepath.Join(home, "config", "evo"))

			dir := t.TempDir()
			statePath := state.DefaultPath(dir)
			sf := &state.File{
				Version: state.CurrentVersion,
				Deployments: []state.DeploymentRecord{{
					ID:        vmID,
					VMID:      vmID,
					VMName:    "evo-late-demo",
					ProjectID: projectID,
					Status:    "running",
					CreatedAt: time.Now().Add(-time.Hour),
					UpdatedAt: time.Now(),
				}},
			}
			if err := state.Write(statePath, sf); err != nil {
				t.Fatal(err)
			}

			cloud := &lostFIPDestroyCloud{
				destroyPreviewCloud: destroyPreviewCloud{
					vm: &provision.VM{ID: vmID, Name: "evo-late-demo", Status: "active", CreatedAt: time.Now().Add(-time.Hour)},
				},
				fips: []*provision.FloatingIP{{
					ID:          fipID,
					Name:        fipName,
					Description: attempt,
					IPAddress:   fipIP,
					State:       "available",
				}},
			}
			lateReceipt := state.LostFloatingIP{
				ID:          recID,
				Name:        fipName,
				Attempt:     attempt,
				ProjectID:   projectID,
				VMName:      "evo-late-demo",
				VMID:        vmID,
				RequestedAt: time.Now().Add(-30 * time.Second),
			}
			s := provisionServerAt(dir, cloud)

			// 1. Initial preview sees no LostFloatingIPs.
			prev1, isErr1 := callToolOverTransport(t, s, "stdio", "destroy", map[string]any{"vm_id": vmID})
			if !isErr1 || prev1["status"] != "confirmation_required" {
				t.Fatalf("preview1 = %v (isErr=%v), want confirmation_required", prev1, isErr1)
			}

			// 2. Receipt appears between preview1 and confirmed=true.
			if err := state.Update(statePath, time.Second, func(cur *state.File) error {
				cur.LostFloatingIPs = append(cur.LostFloatingIPs, lateReceipt)
				return nil
			}); err != nil {
				t.Fatalf("inject receipt between preview and confirm: %v", err)
			}

			// 3. Stale confirmation without new preview must return updated confirmation_required with 0 DELETEs.
			staleAns, staleErr := callToolOverTransport(t, s, "stdio", "destroy", map[string]any{"vm_id": vmID, "confirmed": true})
			if !staleErr || staleAns["status"] != "confirmation_required" {
				t.Fatalf("stale confirm = %v (isErr=%v), want confirmation_required", staleAns, staleErr)
			}
			if got := cloud.fipDeletes(); len(got) != 0 {
				t.Fatalf("receipt added after preview must not be deleted without fresh preview+confirm, got %v", got)
			}
			cloud.mu.Lock()
			vmDeletes := cloud.deletes
			cloud.mu.Unlock()
			if vmDeletes != 0 {
				t.Fatalf("VM must not be deleted on stale confirm, got %d deletes", vmDeletes)
			}
			staleFIPText, _ := staleAns["floating_ip"].(string)
			if !strings.Contains(staleFIPText, "will be released") || !strings.Contains(staleFIPText, fipName) {
				t.Fatalf("updated preview floating_ip = %q, want release of %s", staleFIPText, fipName)
			}

			// 4. Fresh preview + fresh confirmation deletes VM and releases exactly 1 approved FIP.
			prev2, isErr2 := callToolOverTransport(t, s, "stdio", "destroy", map[string]any{"vm_id": vmID})
			if !isErr2 || prev2["status"] != "confirmation_required" {
				t.Fatalf("preview2 = %v (isErr=%v), want confirmation_required", prev2, isErr2)
			}
			if got := cloud.fipDeletes(); len(got) != 0 {
				t.Fatalf("preview2 sent DELETE FIP: %v", got)
			}
			exec2, execErr2 := callToolOverTransport(t, s, "stdio", "destroy", map[string]any{"vm_id": vmID, "confirmed": true})
			if execErr2 || exec2["cleanup_pending"] == true {
				t.Fatalf("confirmed destroy after updated preview = %v (isErr=%v), want clean completion", exec2, execErr2)
			}
			if got := cloud.fipDeletes(); len(got) != 1 || got[0] != fipID {
				t.Fatalf("deleted FIPs = %v, want [%s]", got, fipID)
			}
			sfEnd, err := state.Read(statePath)
			if err != nil {
				t.Fatal(err)
			}
			if len(sfEnd.LostFloatingIPs) != 0 || sfEnd.ActiveDeployment() != nil {
				t.Fatalf("state after completion = %+v, want empty", sfEnd)
			}
		})

		t.Run("retry_confirmed_without_preview_after_partial_"+label, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))
			t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
			t.Setenv(config.EnvConfigDir, filepath.Join(home, "config", "evo"))

			dir := t.TempDir()
			statePath := state.DefaultPath(dir)
			sf := &state.File{
				Version: state.CurrentVersion,
				Deployments: []state.DeploymentRecord{{
					ID:        vmID,
					VMID:      vmID,
					VMName:    "evo-late-demo",
					ProjectID: projectID,
					Status:    "running",
					CreatedAt: time.Now().Add(-time.Hour),
					UpdatedAt: time.Now(),
				}},
			}
			if err := state.Write(statePath, sf); err != nil {
				t.Fatal(err)
			}

			cloud := &lostFIPDestroyCloud{
				destroyPreviewCloud: destroyPreviewCloud{
					vm: &provision.VM{ID: vmID, Name: "evo-late-demo", Status: "active", CreatedAt: time.Now().Add(-time.Hour)},
				},
				fips: []*provision.FloatingIP{{
					ID:          fipID,
					Name:        fipName,
					Description: attempt,
					IPAddress:   fipIP,
					State:       "available",
				}},
			}
			lateReceipt := state.LostFloatingIP{
				ID:          recID,
				Name:        fipName,
				Attempt:     attempt,
				ProjectID:   projectID,
				VMName:      "evo-late-demo",
				VMID:        vmID,
				RequestedAt: time.Now().Add(-30 * time.Second),
			}
			cloud.onWaitVMGone = func() {
				if err := state.Update(statePath, time.Second, func(cur *state.File) error {
					cur.LostFloatingIPs = append(cur.LostFloatingIPs, lateReceipt)
					return nil
				}); err != nil {
					t.Errorf("inject late LostFloatingIP receipt: %v", err)
				}
			}
			s := provisionServerAt(dir, cloud)

			// 1. Preview without late receipt, then confirmed destroy hits partial (0 DELETE FIP).
			prev1, isErr1 := callToolOverTransport(t, s, "stdio", "destroy", map[string]any{"vm_id": vmID})
			if !isErr1 || prev1["status"] != "confirmation_required" {
				t.Fatalf("preview1 = %v (isErr=%v), want confirmation_required", prev1, isErr1)
			}
			exec1, execErr1 := callToolOverTransport(t, s, "stdio", "destroy", map[string]any{"vm_id": vmID, "confirmed": true})
			if execErr1 || exec1["status"] != "partial" || exec1["cleanup_pending"] != true {
				t.Fatalf("exec1 = %v (isErr=%v), want partial cleanup_pending=true", exec1, execErr1)
			}
			if got := cloud.fipDeletes(); len(got) != 0 {
				t.Fatalf("exec1 deleted unapproved FIP: %v", got)
			}

			// 2. Blind retry confirmed=true WITHOUT a new preview must refuse execution (0 DELETE FIP)
			//    and return confirmation_required showing the new receipt.
			retryNoPrev, retryErr := callToolOverTransport(t, s, "stdio", "destroy", map[string]any{"vm_id": vmID, "confirmed": true})
			if !retryErr || retryNoPrev["status"] != "confirmation_required" {
				t.Fatalf("blind retry without preview = %v (isErr=%v), want confirmation_required", retryNoPrev, retryErr)
			}
			if got := cloud.fipDeletes(); len(got) != 0 {
				t.Fatalf("blind retry without preview deleted unapproved FIP: %v", got)
			}
			retryFIPText, _ := retryNoPrev["floating_ip"].(string)
			if !strings.Contains(retryFIPText, "will be released") || !strings.Contains(retryFIPText, fipName) {
				t.Fatalf("blind retry updated preview floating_ip = %q, want release of %s", retryFIPText, fipName)
			}
			sfMid, err := state.Read(statePath)
			if err != nil {
				t.Fatal(err)
			}
			if len(sfMid.LostFloatingIPs) != 1 || sfMid.ActiveDeployment() == nil {
				t.Fatalf("state after blind retry = %+v, want preserved receipt and deployment", sfMid)
			}

			// 3. New preview + new confirmation releases the approved FIP once.
			prev2, isErr2 := callToolOverTransport(t, s, "stdio", "destroy", map[string]any{"vm_id": vmID})
			if !isErr2 || prev2["status"] != "confirmation_required" {
				t.Fatalf("preview2 = %v (isErr=%v), want confirmation_required", prev2, isErr2)
			}
			exec2, execErr2 := callToolOverTransport(t, s, "stdio", "destroy", map[string]any{"vm_id": vmID, "confirmed": true})
			if execErr2 || exec2["cleanup_pending"] == true {
				t.Fatalf("exec2 = %v (isErr=%v), want clean completion", exec2, execErr2)
			}
			if got := cloud.fipDeletes(); len(got) != 1 || got[0] != fipID {
				t.Fatalf("deleted FIPs = %v, want [%s]", got, fipID)
			}
			sfEnd, err := state.Read(statePath)
			if err != nil {
				t.Fatal(err)
			}
			if len(sfEnd.LostFloatingIPs) != 0 || sfEnd.ActiveDeployment() != nil {
				t.Fatalf("state after completion = %+v, want empty", sfEnd)
			}
		})

		t.Run("answered_changed_during_delete_vm_"+label, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))
			t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
			t.Setenv(config.EnvConfigDir, filepath.Join(home, "config", "evo"))

			dir := t.TempDir()
			statePath := state.DefaultPath(dir)
			initialReceipt := state.LostFloatingIP{
				ID:          recID,
				Name:        fipName,
				Attempt:     attempt,
				ProjectID:   projectID,
				VMName:      "evo-late-demo",
				VMID:        vmID,
				RequestedAt: time.Now().Add(-30 * time.Second),
				Answered:    false,
			}
			sf := &state.File{
				Version: state.CurrentVersion,
				Deployments: []state.DeploymentRecord{{
					ID:        vmID,
					VMID:      vmID,
					VMName:    "evo-late-demo",
					ProjectID: projectID,
					Status:    "running",
					CreatedAt: time.Now().Add(-time.Hour),
					UpdatedAt: time.Now(),
				}},
				LostFloatingIPs: []state.LostFloatingIP{initialReceipt},
			}
			if err := state.Write(statePath, sf); err != nil {
				t.Fatal(err)
			}

			cloud := &lostFIPDestroyCloud{
				destroyPreviewCloud: destroyPreviewCloud{
					vm: &provision.VM{ID: vmID, Name: "evo-late-demo", Status: "active", CreatedAt: time.Now().Add(-time.Hour)},
				},
				fips: []*provision.FloatingIP{{
					ID:          fipID,
					Name:        fipName,
					Description: attempt,
					IPAddress:   fipIP,
					State:       "available",
				}},
			}
			cloud.onWaitVMGone = func() {
				if err := state.Update(statePath, time.Second, func(cur *state.File) error {
					for i := range cur.LostFloatingIPs {
						cur.LostFloatingIPs[i].Answered = true
					}
					return nil
				}); err != nil {
					t.Errorf("flip Answered on LostFloatingIP receipt: %v", err)
				}
			}
			s := provisionServerAt(dir, cloud)

			prev1, isErr1 := callToolOverTransport(t, s, "stdio", "destroy", map[string]any{"vm_id": vmID})
			if !isErr1 || prev1["status"] != "confirmation_required" {
				t.Fatalf("preview1 = %v (isErr=%v), want confirmation_required", prev1, isErr1)
			}

			exec1, execErr1 := callToolOverTransport(t, s, "stdio", "destroy", map[string]any{"vm_id": vmID, "confirmed": true})
			if execErr1 || exec1["status"] != "partial" || exec1["cleanup_pending"] != true {
				t.Fatalf("exec1 after Answered flip = %v (isErr=%v), want status=partial cleanup_pending=true", exec1, execErr1)
			}
			if got := cloud.fipDeletes(); len(got) != 0 {
				t.Fatalf("receipt with modified Answered must not be deleted, got DELETE FIP: %v", got)
			}
			sfMid, err := state.Read(statePath)
			if err != nil {
				t.Fatal(err)
			}
			if len(sfMid.LostFloatingIPs) != 1 || !sfMid.LostFloatingIPs[0].Answered || sfMid.ActiveDeployment() == nil {
				t.Fatalf("state after Answered flip = %+v, want preserved receipt with Answered=true and active deployment", sfMid)
			}

			// Blind retry confirmed=true without new preview must return confirmation_required (0 DELETE FIP).
			retryNoPrev, retryErr := callToolOverTransport(t, s, "stdio", "destroy", map[string]any{"vm_id": vmID, "confirmed": true})
			if !retryErr || retryNoPrev["status"] != "confirmation_required" {
				t.Fatalf("blind retry after Answered flip = %v (isErr=%v), want confirmation_required", retryNoPrev, retryErr)
			}
			if got := cloud.fipDeletes(); len(got) != 0 {
				t.Fatalf("blind retry after Answered flip deleted FIP: %v", got)
			}

			// Fresh preview + confirmation releases the updated receipt once.
			prev2, isErr2 := callToolOverTransport(t, s, "stdio", "destroy", map[string]any{"vm_id": vmID})
			if !isErr2 || prev2["status"] != "confirmation_required" {
				t.Fatalf("preview2 = %v (isErr=%v), want confirmation_required", prev2, isErr2)
			}
			exec2, execErr2 := callToolOverTransport(t, s, "stdio", "destroy", map[string]any{"vm_id": vmID, "confirmed": true})
			if execErr2 || exec2["cleanup_pending"] == true {
				t.Fatalf("exec2 = %v (isErr=%v), want clean completion", exec2, execErr2)
			}
			if got := cloud.fipDeletes(); len(got) != 1 || got[0] != fipID {
				t.Fatalf("deleted FIPs = %v, want [%s]", got, fipID)
			}
		})
	}
}

type preDeletePrimaryFIPStdioCloud struct {
	lostFIPDestroyCloud
	fipID            string
	preview404       bool
	preDeleteCard    *provision.FloatingIP
	postDeleteCard   *provision.FloatingIP
	getFIPCalls      int
	vmDeleted        bool
	onBeforeDeleteVM func()
}

func (c *preDeletePrimaryFIPStdioCloud) GetFloatingIP(_ context.Context, id string) (*provision.FloatingIP, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if id != c.fipID {
		return nil, clerrors.Wrap(clerrors.CodeNotFound, "floating IP not found", "", &provision.StatusError{
			Status: http.StatusNotFound,
			Body:   `{"code":"floating_ip_not_found","message":"floating IP not found"}`,
		})
	}
	c.getFIPCalls++
	if c.vmDeleted {
		cp := *c.postDeleteCard
		return &cp, nil
	}
	if c.preview404 && c.getFIPCalls == 1 {
		return nil, clerrors.Wrap(clerrors.CodeNotFound, "floating IP not found", "", &provision.StatusError{
			Status: http.StatusNotFound,
			Body:   `{"code":"floating_ip_not_found","message":"floating IP not found"}`,
		})
	}
	cp := *c.preDeleteCard
	return &cp, nil
}

func (c *preDeletePrimaryFIPStdioCloud) DeleteVMInProject(ctx context.Context, id, project string) error {
	c.mu.Lock()
	hook := c.onBeforeDeleteVM
	c.mu.Unlock()
	if hook != nil {
		hook()
	}
	err := c.lostFIPDestroyCloud.DeleteVMInProject(ctx, id, project)
	if err == nil {
		c.mu.Lock()
		c.vmDeleted = true
		cp := *c.postDeleteCard
		c.fips = []*provision.FloatingIP{&cp}
		c.mu.Unlock()
	}
	return err
}

func TestDestroyTargeted_PrimaryFIPPreDeleteNATAndForeignAvailable_Stdio(t *testing.T) {
	const (
		projectID = "00000000-0000-4000-8000-000000000001"
		vmID      = "00000000-0000-4000-8000-0000000000e5"
		otherVMID = "00000000-0000-4000-8000-0000000000e6"
		fipID     = "00000000-0000-4000-8000-0000000000f5"
		fipIP     = "203.0.113.196"
	)

	cases := []struct {
		name          string
		preview404    bool
		wantKeepPrev  bool
		preDeleteCard *provision.FloatingIP
	}{
		{
			name:         "preview_404_predelete_nat_postdelete_available",
			preview404:   true,
			wantKeepPrev: false,
			preDeleteCard: &provision.FloatingIP{
				ID:         fipID,
				Name:       "fip-" + vmID,
				IPAddress:  fipIP,
				State:      "in_use",
				NATGateway: json.RawMessage(`{"id":"nat-gw-1"}`),
			},
		},
		{
			name:         "preview_nat_predelete_nat_postdelete_available",
			preview404:   false,
			wantKeepPrev: true,
			preDeleteCard: &provision.FloatingIP{
				ID:         fipID,
				Name:       "fip-" + vmID,
				IPAddress:  fipIP,
				State:      "in_use",
				NATGateway: json.RawMessage(`{"id":"nat-gw-1"}`),
			},
		},
		{
			name:         "predelete_available_foreign_vm_postdelete_available",
			preview404:   false,
			wantKeepPrev: true,
			preDeleteCard: &provision.FloatingIP{
				ID:        fipID,
				Name:      "fip-" + vmID,
				IPAddress: fipIP,
				State:     "available",
				VM:        json.RawMessage(`{"id":"` + otherVMID + `"}`),
			},
		},
		{
			name:         "predelete_available_foreign_iface_postdelete_available",
			preview404:   false,
			wantKeepPrev: true,
			preDeleteCard: &provision.FloatingIP{
				ID:        fipID,
				Name:      "fip-" + vmID,
				IPAddress: fipIP,
				State:     "available",
				Interface: json.RawMessage(`{"id":"iface-foreign-1","vm_id":"` + otherVMID + `"}`),
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))
			t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
			t.Setenv(config.EnvConfigDir, filepath.Join(home, "config", "evo"))

			dir := t.TempDir()
			statePath := state.DefaultPath(dir)
			sf := &state.File{
				Version: state.CurrentVersion,
				Deployments: []state.DeploymentRecord{{
					ID:              vmID,
					VMID:            vmID,
					VMName:          "evo-predelete-mcp",
					VMIP:            fipIP,
					FloatingIPID:    fipID,
					FloatingIPOwned: true,
					ProjectID:       projectID,
					Status:          "running",
					CreatedAt:       time.Now().Add(-time.Hour),
					UpdatedAt:       time.Now(),
				}},
			}
			if err := state.Write(statePath, sf); err != nil {
				t.Fatal(err)
			}

			preCopy := *tc.preDeleteCard
			postCopy := provision.FloatingIP{
				ID:        fipID,
				Name:      "fip-" + vmID,
				IPAddress: fipIP,
				State:     "available",
			}
			cloud := &preDeletePrimaryFIPStdioCloud{
				lostFIPDestroyCloud: lostFIPDestroyCloud{
					destroyPreviewCloud: destroyPreviewCloud{
						vm: &provision.VM{ID: vmID, Name: "evo-predelete-mcp", Status: "active", FloatingIP: fipIP, CreatedAt: time.Now().Add(-time.Hour)},
					},
					fips: []*provision.FloatingIP{&preCopy},
				},
				fipID:          fipID,
				preview404:     tc.preview404,
				preDeleteCard:  &preCopy,
				postDeleteCard: &postCopy,
			}
			var sawConflictBeforeDeleteVM bool
			var sawFIPIDBeforeDeleteVM string
			cloud.onBeforeDeleteVM = func() {
				sfBefore, err := state.Read(statePath)
				if err != nil {
					t.Errorf("read state before DELETE VM: %v", err)
					return
				}
				if active := sfBefore.ActiveDeployment(); active != nil {
					sawConflictBeforeDeleteVM = active.FloatingIPConflict
					sawFIPIDBeforeDeleteVM = active.FloatingIPID
				}
			}

			s := provisionServerAt(dir, cloud)
			prev, prevErr := callToolOverTransport(t, s, "stdio", "destroy", map[string]any{"vm_id": vmID})
			if !prevErr || prev["status"] != "confirmation_required" {
				t.Fatalf("preview = %v (isErr=%v), want confirmation_required", prev, prevErr)
			}
			if tc.wantKeepPrev {
				fipText, _ := prev["floating_ip"].(string)
				if !strings.Contains(fipText, "will be kept") || strings.Contains(fipText, "will be released") {
					t.Fatalf("preview floating_ip = %q, want will be kept without release", fipText)
				}
			}

			for run := 1; run <= 2; run++ {
				execAns, execErr := callToolOverTransport(t, s, "stdio", "destroy", map[string]any{"vm_id": vmID, "confirmed": true})
				if execErr || execAns["status"] != "partial" || execAns["cleanup_pending"] != true {
					t.Fatalf("run %d: destroy = %v (isErr=%v), want status=partial cleanup_pending=true", run, execAns, execErr)
				}
				if got := cloud.fipDeletes(); len(got) != 0 {
					t.Fatalf("run %d: FIP deletes = %v, want 0", run, got)
				}
				if run == 1 {
					if !sawConflictBeforeDeleteVM || sawFIPIDBeforeDeleteVM != fipID {
						t.Fatalf("before DELETE VM: FloatingIPConflict=%v FloatingIPID=%q, want true and %q", sawConflictBeforeDeleteVM, sawFIPIDBeforeDeleteVM, fipID)
					}
				}
				sfAfter, err := state.Read(statePath)
				if err != nil {
					t.Fatal(err)
				}
				active := sfAfter.ActiveDeployment()
				if active == nil || active.FloatingIPID != fipID || !active.FloatingIPConflict {
					t.Fatalf("run %d: retained record = %+v, want FloatingIPID=%q FloatingIPConflict=true", run, active, fipID)
				}
			}
		})
	}
}
