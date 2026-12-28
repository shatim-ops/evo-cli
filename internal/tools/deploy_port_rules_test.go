// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/compose"
	"github.com/shatim-ops/evo-cli/internal/deployplan"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/sgrules"
	"github.com/shatim-ops/evo-cli/internal/state"
)

func portRegistry(t *testing.T, cloud provision.CloudAPI, published string) (*Registry, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "compose.yml")
	if err := os.WriteFile(path, []byte("services:\n  web:\n    image: nginx\n    ports: "+published+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	r := stageRegistry(t, nil, 0, func(e *engine.Engine) {
		e.Cloud = cloud
		e.Config.ComposeFile = path
		e.Deployer = &faultDeployer{}
		e.SSHDial = func(context.Context, string) error { return nil }
	})
	return r, path
}

func TestD105_DeployPreviewUsesOnlyPublishedHostPorts(t *testing.T) {
	for _, tc := range []struct {
		name, published, status string
		want                    []sgrules.PortRule
	}{
		{"only implicit SSH", "[]", "not_applicable", []sgrules.PortRule{}},
		{"loopback SSH", `["127.0.0.1:22:22"]`, "not_applicable", []sgrules.PortRule{}},
		{"explicit SSH and UDP", `["22:22","2222:22","22:22/udp"]`, "checked",
			[]sgrules.PortRule{{Port: "22/tcp", Action: "create"}, {Port: "2222/tcp", Action: "create"}, {Port: "22/udp", Action: "create"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &faultCloud{}
			r, _ := portRegistry(t, c, tc.published)
			p := previewPortRules(t, r, nil)
			if !reflect.DeepEqual(p.Rules, tc.want) || p.Status != tc.status || p.Reason != "" || slices.Contains(c.callLog(), "ListInterfaces") ||
				(len(tc.want) > 0) != (ruleReads(c) == 1) {
				t.Fatalf("D105 compose ports: %+v reads %v", p, c.callLog())
			}
		})
	}
}

type previewGroupList struct {
	*faultCloud
	err error
}

func TestD31_KeylessDeployShowsUncheckedPorts(t *testing.T) {
	c := &faultCloud{}
	r, _ := portRegistry(t, c, `["80:80"]`)
	e, err := r.newEngine(nil)
	if err != nil {
		t.Fatal(err)
	}
	e.Config.KeyID, e.Config.Secret, e.Auth = "", "", nil
	p, err := e.DeployPreview(context.Background(), "192.0.2.0/24")
	if err != nil || p == nil || p.PortRules == nil || p.PortRules.Status != "not_checked" || p.PortRules.Reason != "auth_or_permission" ||
		p.PortRules.Source != "192.0.2.0/24" || p.PortRules.Rules == nil || len(p.PortRules.Rules) != 0 || ruleReads(c) != 0 {
		t.Fatalf("D31 keyless preview: %+v, err %v, calls %v", p, err, c.callLog())
	}
}

func (c previewGroupList) ListSecurityGroups(context.Context, string) ([]*provision.SecurityGroup, error) {
	return nil, c.err
}

func TestD31_D35_DeployPortPreviewWithoutGroup(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want sgrules.PortReason
	}{
		{errors.New("group list unavailable"), "cloud_read_failed"},
		{clerrors.New(clerrors.CodeAuthFailed, "denied", ""), "auth_or_permission"},
		{nil, ""},
	} {
		err := tc.err
		c := previewGroupList{&faultCloud{}, err}
		r, path := portRegistry(t, c, `["80:80"]`)
		if err == nil {
			_, text, _ := callNamed(t, r, "deploy", nil)
			if !strings.Contains(text, "CONFIG_INVALID") || strings.Contains(text, "port_rules") {
				t.Fatalf("D35 missing group: %s", text)
			}
		} else if p := previewPortRules(t, r, nil); p.Status != "not_checked" || p.Reason != tc.want || len(p.Rules) != 0 {
			t.Fatalf("D31 unread group: %+v", p)
		}
		writeRecords(t, r.stateDirOf, state.DeploymentRecord{ID: "d", VMID: "vm", Status: "running", ProjectID: faultProject, ComposePath: path})
		p := previewPortRules(t, r, nil)
		if p.Status != "not_applicable" || p.Reason != "" || len(p.Rules) != 0 || !strings.Contains(p.Lines[0], "no recorded security group") || ruleReads(c.faultCloud) != 0 {
			t.Fatalf("D31/D35 group in legacy state: %+v, reads %v", p, c.callLog())
		}
	}
}

func TestD68_DeployPortPlanInCardAndOutsideApply(t *testing.T) {
	card, ok := GroupCard("deploy")
	for _, term := range []string{"port_rules", "reason", "project_boundary", "invalid_vm_state", "compose_unreadable", "missing_parameters", "auth_or_permission", "cloud_read_failed"} {
		if !ok || !strings.Contains(card, term) {
			t.Fatalf("D68 missing %s on deploy card", term)
		}
	}
	c := &faultCloud{}
	r, dir := faultToolsRegistry(t, c)
	list, err := json.Marshal(r.Tools())
	if err != nil || strings.Contains(string(list), "port_rules") {
		t.Fatalf("D68 port_rules in tools/list: %v", err)
	}
	plan := withOwnerSSHKey(faultPlan())
	if err := deployplan.Save(dir, plan); err != nil {
		t.Fatal(err)
	}
	answer, text, _ := callNamed(t, r, "deploy_apply", map[string]any{"plan_id": plan.PlanID})
	if answer["status"] != "confirmation_required" || strings.Contains(text, "port_rules") || len(c.callLog()) != 0 {
		t.Fatalf("D68 saved plan preview: %s, calls %v", text, c.callLog())
	}
}

func previewPortRules(t *testing.T, r *Registry, args map[string]any) sgrules.PortPreview {
	t.Helper()
	m, text, _ := callNamed(t, r, "deploy", args)
	var p sgrules.PortPreview
	b, err := json.Marshal(m["port_rules"])
	if err != nil || json.Unmarshal(b, &p) != nil || m["status"] != "confirmation_required" || p.Rules == nil || len(p.Lines) == 0 {
		t.Fatalf("missing port preview: %s", text)
	}
	return p
}

func ruleReads(c *faultCloud) int {
	n := 0
	for _, op := range c.callLog() {
		if op == "ListSecurityGroupRules" {
			n++
		}
	}
	return n
}

type groupWithEmbeddedRules struct{ *faultCloud }

func (c groupWithEmbeddedRules) ListSecurityGroups(ctx context.Context, project string) ([]*provision.SecurityGroup, error) {
	groups, err := c.faultCloud.ListSecurityGroups(ctx, project)
	if err == nil {
		groups[0].Rules = []provision.SGRule{{Direction: "ingress", IPProtocol: "tcp", PortRange: "22:22"}}
	}
	return groups, err
}

func TestD69_ConfirmedDeployReadsPortRulesOnlyForExecution(t *testing.T) {
	c := groupWithEmbeddedRules{&faultCloud{}}
	r, _ := portRegistry(t, c, `["80:80"]`)
	for _, force := range []bool{false, true} {
		before := ruleReads(c.faultCloud)
		m, text, failed := callNamed(t, r, "deploy", map[string]any{"confirmed": true, "force": force})
		if n := ruleReads(c.faultCloud) - before; failed || m["status"] != "ok" || n != 1 {
			t.Fatalf("D69 confirmed deploy force=%t: %d rule reads; %s", force, n, text)
		}
	}
}

func TestD35_D105_DeployPreviewAndCleanupOfMixedPorts(t *testing.T) {
	initial := []provision.SGRule{{ID: faultID(80), Direction: "ingress", IPProtocol: "tcp", PortRange: "80:80", RemoteIPPrefix: sgrules.Anywhere, State: "created"}}
	cloud := &faultCloud{rules: slices.Clone(initial)}
	r, _ := portRegistry(t, cloud, `["80:80","443:443"]`)
	before, err := state.Read(state.DefaultPath(r.stateDirOf))
	if err != nil {
		t.Fatal(err)
	}
	p := previewPortRules(t, r, nil)
	want := []sgrules.PortRule{{Port: "80/tcp", Action: "reuse", DestroyAction: "keep"}, {Port: "443/tcp", Action: "create"}}
	after, err := state.Read(state.DefaultPath(r.stateDirOf))
	for _, op := range cloud.callLog() {
		if !strings.HasPrefix(op, "Get") && !strings.HasPrefix(op, "List") && op != "PriceCalculation" {
			t.Fatalf("D35 preview issued %s", op)
		}
	}
	if p.Status != "checked" || !reflect.DeepEqual(p.Rules, want) || ruleReads(cloud) != 1 ||
		slices.Contains(cloud.callLog(), "ListInterfaces") || err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("D35/D105 preview %+v, calls %v, state changed=%t", p, cloud.callLog(), !reflect.DeepEqual(before, after))
	}
	m, text, failed := callNamed(t, r, "deploy", map[string]any{"confirmed": true})
	if failed || m["status"] != "ok" || m["port_rules"] != nil {
		t.Fatalf("D35/D105 deploy: %s", text)
	}
	sf, err := state.Read(state.DefaultPath(r.stateDirOf))
	if err != nil {
		t.Fatal(err)
	}
	rec := sf.ActiveComposeDeployment()
	if rec == nil || !slices.Equal(rec.PortsAlreadyOpen, []string{"80/tcp"}) || len(rec.OpenedRules) != 1 || rec.OpenedRules[0].Port != "443/tcp" || len(cloud.rules) != 2 {
		t.Fatalf("D35/D105 mixed ports after apply: %+v, %v", rec, cloud.rules)
	}
	_, text, failed = callNamed(t, r, "destroy", map[string]any{"confirmed": true, "vm_id": rec.VMID})
	if failed || !reflect.DeepEqual(cloud.rules, initial) {
		t.Fatalf("D35/D105 cleanup: %s, rules %+v", text, cloud.rules)
	}
}

func TestDeployPortPreviewNewVMWithPendingCleanup(t *testing.T) {
	rule := provision.SGRule{ID: faultID(80), Direction: "ingress", IPProtocol: "tcp", PortRange: "80:80"}
	c := &faultCloud{rules: []provision.SGRule{rule}}
	r, _ := portRegistry(t, c, `["80:80"]`)
	writeRecords(t, r.stateDirOf, state.DeploymentRecord{ID: "old", VMID: "old-vm", Status: "destroyed", OpenedRules: []state.SGRule{{ID: rule.ID, SecurityGroupID: faultSG, Port: "80/tcp"}}})
	p := previewPortRules(t, r, nil)
	if !reflect.DeepEqual(p.Rules, []sgrules.PortRule{{Port: "80/tcp", Action: "reuse", DestroyAction: "managed"}}) {
		t.Fatal(p)
	}
}

func TestD35_DeployUpdatePortReadScope(t *testing.T) {
	for _, tc := range []struct {
		name, project, status string
		bound                 bool
	}{
		{"bound foreign", "other", "running", true}, {"bound legacy", "", "running", true},
		{"foreign", "other", "running", false}, {"destroying", faultProject, "destroying", false}, {"error", faultProject, "error", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &faultCloud{}
			r, path := portRegistry(t, c, `["80:80"]`)
			r.projectBound = tc.bound
			writeRecords(t, r.stateDirOf, state.DeploymentRecord{ID: "d", VMID: "vm", Status: tc.status, ProjectID: tc.project, SecurityGroupID: "recorded-sg", ComposePath: path})
			if tc.bound {
				m, text, failed := callNamed(t, r, "deploy", nil)
				if !failed || m["reason"] != "NOT_FOUND" || m["port_rules"] != nil || len(c.callLog()) != 0 {
					t.Fatalf("unavailable deployment: %s, calls %v", text, c.callLog())
				}
				return
			}
			want := sgrules.PortInvalidVMState
			if tc.project != faultProject {
				want = sgrules.PortProjectBoundary
			}
			p := previewPortRules(t, r, nil)
			if p.Status != "not_checked" || len(p.Rules) != 0 || ruleReads(c) != 0 || p.Reason != want {
				t.Fatalf("D35 scope: %+v, reads %v", p, c.callLog())
			}
		})
	}
}

func TestD82_D98_UpdatePreviewUsesCurrentSourceAndSkipsUnchanged(t *testing.T) {
	c := &faultCloud{rules: []provision.SGRule{{ID: faultID(80), Direction: "ingress", IPProtocol: "tcp", PortRange: "80:80", RemoteIPPrefix: "192.0.2.0/24"}}}
	r, path := portRegistry(t, c, `["80:80"]`)
	rec := state.DeploymentRecord{ID: "d", VMID: "vm", Status: "running", ComposePath: path, ProjectID: faultProject, SecurityGroupID: faultSG, Cidr: "192.0.2.0/24"}
	writeRecords(t, r.stateDirOf, rec)
	for _, tc := range []struct {
		args           map[string]any
		source, action string
	}{{nil, sgrules.Anywhere, "create"}, {map[string]any{"cidr": rec.Cidr}, rec.Cidr, "reuse"}} {
		before := ruleReads(c)
		p := previewPortRules(t, r, tc.args)
		if ruleReads(c) != before+1 || p.Source != tc.source || len(p.Rules) != 1 || p.Rules[0].Action != tc.action {
			t.Fatalf("D82 source: %+v reads %d", p, ruleReads(c)-before)
		}
	}
	project, err := compose.Parse(path)
	if err != nil {
		t.Fatal(err)
	}
	rec.ComposeHash = project.Hash
	rec.DeployedHash = project.Hash
	writeRecords(t, r.stateDirOf, rec)
	before := ruleReads(c)
	m, text, _ := callNamed(t, r, "deploy", nil)
	if m["unchanged"] != true || m["port_rules"] != nil || ruleReads(c) != before {
		t.Fatalf("D98 unchanged: %s reads %v", text, c.callLog())
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	// An unreadable compose file fails closed before any port-rule read or
	// confirmation preview, and UpdatePortPreview still treats a nil compose as
	// unchecked without reading rules from the cloud.
	m, text, failed := callNamed(t, r, "deploy", map[string]any{"cidr": rec.Cidr})
	if !failed || m["reason"] != "COMPOSE_NOT_FOUND" || m["port_rules"] != nil || m["preview_token"] != nil || ruleReads(c) != before {
		t.Fatalf("D82 unread compose: %s reads %v", text, c.callLog())
	}
	eng, err := r.newEngine(nil)
	if err != nil {
		t.Fatal(err)
	}
	p, err := eng.UpdatePortPreview(context.Background(), eng.DeployUpdateOf(false), rec.Cidr, false)
	if err != nil || p == nil || p.Status != "not_checked" || p.Reason != "compose_unreadable" || len(p.Rules) != 0 || p.Source != rec.Cidr || ruleReads(c) != before {
		t.Fatalf("D82 UpdatePortPreview unread compose: %+v err %v reads %v", p, err, c.callLog())
	}
}

type partialPortList struct {
	*faultCloud
	cancel context.CancelFunc
}

func (c partialPortList) ListSecurityGroupRules(ctx context.Context, id string) ([]*provision.SGRule, error) {
	rules, _ := c.faultCloud.ListSecurityGroupRules(ctx, id)
	if c.cancel != nil {
		c.cancel()
	}
	return rules, errors.New("incomplete rule list")
}

func TestD31_D35_DeployPortPreviewIncompleteAndCancelled(t *testing.T) {
	for _, cut := range []bool{false, true} {
		ctx, cancel := context.WithCancel(context.Background())
		c := partialPortList{faultCloud: &faultCloud{rules: []provision.SGRule{{ID: faultID(80), Direction: "ingress", IPProtocol: "tcp", PortRange: "80:80"}}}}
		if cut {
			c.cancel = cancel
		}
		r, _ := portRegistry(t, c, `["80:80","443:443"]`)
		eng, err := r.newEngine(nil)
		if err != nil {
			t.Fatal(err)
		}
		text, err := r.deployAnswer(ctx, nil, eng)
		cancel()
		if cut {
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("D35 cancellation: %s, %v", text, err)
			}
			continue
		}
		var m struct {
			Ports sgrules.PortPreview `json:"port_rules"`
		}
		if err != nil || json.Unmarshal([]byte(text), &m) != nil || m.Ports.Status != "not_checked" || m.Ports.Reason != "cloud_read_failed" || m.Ports.Rules == nil || len(m.Ports.Rules) != 0 {
			t.Fatalf("D31/D35 partial: %s, %v", text, err)
		}
	}
}

func TestDeployPortProjectBoundaryDoesNotExposeRecord(t *testing.T) {
	const canary = "FOREIGN_PROJECT_CANARY"
	for _, bound := range []bool{false, true} {
		c := &faultCloud{}
		r, _ := portRegistry(t, c, `["80:80"]`)
		r.projectBound = bound
		writeRecords(t, r.stateDirOf, state.DeploymentRecord{
			ID: canary, VMID: canary, VMName: canary, ProjectID: canary,
			FloatingIPID: canary, SecurityGroupID: canary, Status: "error",
		})
		m, text, failed := callNamed(t, r, "deploy", nil)
		if strings.Contains(text, canary) || len(c.callLog()) != 0 {
			t.Fatalf("bound=%v: %s, calls %v", bound, text, c.callLog())
		}
		if bound {
			if !failed || m["reason"] != "NOT_FOUND" || m["port_rules"] != nil {
				t.Fatalf("restricted preview: %s", text)
			}
			continue
		}
		ports, ok := m["port_rules"].(map[string]any)
		if !ok || m["status"] != "confirmation_required" || m["preview_token"] == nil ||
			ports["status"] != "not_checked" || ports["reason"] != "project_boundary" {
			t.Fatalf("project mismatch: %s", text)
		}
	}
}
