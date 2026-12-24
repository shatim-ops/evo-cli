// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package sgrules

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

func TestD52_PortRuleOnSecondPageAndFreshApply(t *testing.T) {
	var pages atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pages.Add(1)
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		var rows []provision.SGRule
		for i := offset; i <= limit && i < offset+limit; i++ {
			rule := provision.SGRule{ID: fmt.Sprint(i), Direction: "egress"}
			if i == limit {
				rule.Direction = "ingress"
				rule.PortRange = "80:80"
				rule.IPProtocol = "tcp"
			}
			rows = append(rows, rule)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"total": limit + 1, "items": rows, "offset": offset})
	}))
	defer srv.Close()
	client := provision.NewCloudRuAdapter(srv.Client(), srv.URL)
	client.SetToken("fixture-iam-token-port-preview")
	ctx := context.Background()
	rules, err := client.ListSecurityGroupRules(ctx, "sg")
	if err != nil {
		t.Fatal(err)
	}
	p := PreviewPorts(&state.File{}, nil, "sg", rules, []int{80}, nil, "")
	if pages.Load() != 2 || p.Rules[0] != (PortRule{"80/tcp", reuse, keep}) {
		t.Fatalf("D52 paginated preview: %d pages %+v", pages.Load(), p)
	}
	// The existing rule is gone when consent arrives.
	f := newFake()
	res := Open(ctx, f, "p", "sg", []int{80}, nil, "", "vm", &state.DeploymentRecord{})
	if !slices.Equal(res.Opened, []string{"80"}) {
		t.Fatalf("D52 apply used a stale preview: %+v", res)
	}
}

func TestD6_PortPreviewHumanAndWireLanguages(t *testing.T) {
	lang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(lang) })
	for _, tc := range []struct {
		p      *PortPreview
		en, ru string
	}{
		{UncheckedPorts("", PortAuthOrPermission), "not checked", "не проверены"},
		{NoPortChanges(""), "no published ports", "нет опубликованных портов"},
		{NoRecordedGroup(""), "no recorded security group", "не записана группа"},
		{portPreview("checked", "", []PortRule{{"80/tcp", groupOnly, managed}}, ""), "group_only", "только из других групп"},
		{portPreview("checked", "", []PortRule{{"80/tcp", reuse, managed}}, ""), "managed", "учитываются при уборке"},
		{portPreview("checked", "", []PortRule{{"80/tcp", reuse, unchecked}}, ""), "not_checked", "не проверен"},
	} {
		for _, loc := range []string{"en", "ru"} {
			i18n.SetLang(loc)
			want := tc.en
			if loc == "ru" {
				want = tc.ru
			}
			if !strings.Contains(strings.Join(tc.p.HumanLines(), " "), want) || !strings.Contains(strings.Join(tc.p.Lines, " "), tc.en) {
				t.Fatalf("D6 %s: wire %v, human %v", loc, tc.p.Lines, tc.p.HumanLines())
			}
		}
	}
}

func TestD52_PortPreviewMatchesOpen(t *testing.T) {
	rule := func(proto, ports, source, direction, status string) provision.SGRule {
		return provision.SGRule{ID: "old", IPProtocol: proto, PortRange: ports, RemoteIPPrefix: source, Direction: direction, State: status}
	}
	for _, tc := range []struct {
		name                 string
		rule                 provision.SGRule
		tcpAction, udpAction string
	}{
		{"exact", rule("tcp", "80:80", Anywhere, "ingress", "created"), reuse, ""},
		{"range and wider source", rule("any", "1:100", Anywhere, "ingress", "created"), reuse, ""},
		{"narrow source", rule("tcp", "80", "192.0.2.1/32", "ingress", ""), create, ""},
		{"egress", rule("tcp", "80", Anywhere, "egress", ""), create, ""},
		{"deleting", rule("tcp", "80", Anywhere, "ingress", "deleting"), create, ""},
		{"different protocol", rule("udp", "80", Anywhere, "ingress", ""), create, ""},
		{"group only", *groupRule(t, "80:80"), groupOnly, ""},
		{"same number TCP and UDP", rule("tcp", "80:80", Anywhere, "ingress", "created"), reuse, create},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake()
			f.rules["sg"] = []provision.SGRule{tc.rule}
			tcp := []int{80}
			var udp []int
			want := map[string]string{"80/tcp": tc.tcpAction}
			if tc.udpAction != "" {
				udp = []int{80}
				want["80/udp"] = tc.udpAction
			}
			p := PreviewPorts(&state.File{}, nil, "sg", []*provision.SGRule{&tc.rule}, tcp, udp, "192.0.2.0/24")
			preview := map[string]string{}
			for _, r := range p.Rules {
				preview[r.Port] = r.Action
			}
			res := Open(t.Context(), f, "p", "sg", tcp, udp, p.Source, "vm", &state.DeploymentRecord{})
			applied := map[string]string{}
			for _, port := range res.Opened {
				applied[KeyOf(port)] = create
			}
			for _, port := range res.AlreadyOpen {
				applied[KeyOf(port)] = reuse
			}
			for _, port := range res.OnlyFromGroups {
				applied[KeyOf(port.Port)] = groupOnly
			}
			if len(p.Rules) != len(want) || len(res.Opened)+len(res.AlreadyOpen)+len(res.OnlyFromGroups) != len(want) || !maps.Equal(preview, want) || !maps.Equal(applied, want) {
				t.Errorf("D52 preview %v, execution %+v, want %v", p.Rules, res, want)
			}
		})
	}
}

func TestPortPreviewOwnership(t *testing.T) {
	const sg = "sg"
	base := provision.SGRule{ID: "r", IPProtocol: "tcp", Direction: "ingress", PortRange: "80:80", RemoteIPPrefix: Anywhere}
	held := state.SGRule{ID: "r", Port: "80/tcp", SecurityGroupID: sg}
	for _, tc := range []struct {
		name  string
		setup func(*state.DeploymentRecord, *state.DeploymentRecord, *provision.SGRule)
		want  string
	}{
		{"external", func(*state.DeploymentRecord, *state.DeploymentRecord, *provision.SGRule) {}, keep},
		{"active receipt", func(d, _ *state.DeploymentRecord, _ *provision.SGRule) { d.OpenedRules = []state.SGRule{held} }, managed},
		{"active label", func(_, _ *state.DeploymentRecord, r *provision.SGRule) { r.Description = RuleLabel("80", "vm") }, managed},
		{"other live receipt overrides label", func(_, d *state.DeploymentRecord, r *provision.SGRule) {
			d.OpenedRules = []state.SGRule{held}
			r.Description = RuleLabel("80", "vm")
		}, keep},
		{"pending scan", func(_, d *state.DeploymentRecord, r *provision.SGRule) {
			d.Status = "destroyed"
			d.PendingRuleScan = &state.RuleScanReceipt{}
			r.Description = RuleLabel("80", d.VMID)
		}, managed},
		{"no rule ID", func(_, _ *state.DeploymentRecord, r *provision.SGRule) { r.ID = "" }, unchecked},
		{"incomplete receipt", func(d, _ *state.DeploymentRecord, _ *provision.SGRule) {
			d.OpenedRules = []state.SGRule{{Port: "80/tcp", ID: "r"}}
		}, unchecked},
		{"incomplete pending receipt", func(_, d *state.DeploymentRecord, _ *provision.SGRule) {
			d.Status = "destroyed"
			d.OpenedRules = []state.SGRule{{Port: "80/tcp", SecurityGroupID: sg}}
		}, unchecked},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sf := &state.File{Deployments: []state.DeploymentRecord{{ID: "a", VMID: "vm"}, {ID: "b", VMID: "vm-b", Status: "running"}}}
			r := base
			tc.setup(&sf.Deployments[0], &sf.Deployments[1], &r)
			p := PreviewPorts(sf, &sf.Deployments[0], sg, []*provision.SGRule{&r}, []int{80}, nil, "")
			if got := p.Rules[0].DestroyAction; got != tc.want {
				t.Fatalf("cleanup %q, want %q", got, tc.want)
			}
		})
	}
	group := groupRule(t, "80:80")
	sf := &state.File{Deployments: []state.DeploymentRecord{{ID: "active", OpenedRules: []state.SGRule{{ID: group.ID, SecurityGroupID: sg}}}}}
	p := PreviewPorts(sf, &sf.Deployments[0], sg, []*provision.SGRule{group}, []int{80}, nil, "")
	if p.Rules[0] != (PortRule{"80/tcp", groupOnly, managed}) {
		t.Fatal(p.Rules)
	}
	p = PreviewPorts(sf, &sf.Deployments[0], sg, []*provision.SGRule{group, &base}, []int{80}, nil, "")
	if p.Rules[0] != (PortRule{"80/tcp", reuse, keep}) {
		t.Fatal(p.Rules)
	}
	group.RemoteSecurityGroup = nil
	p = PreviewPorts(sf, &sf.Deployments[0], sg, []*provision.SGRule{group, &base}, []int{80}, nil, "")
	if p.Rules[0] != (PortRule{"80/tcp", reuse, unchecked}) {
		t.Fatal(p.Rules)
	}
}

func TestPortPreviewReasonContract(t *testing.T) {
	lang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(lang) })
	i18n.SetLang("ru")
	for _, reason := range []PortReason{"project_boundary", "invalid_vm_state", "compose_unreadable", "missing_parameters", "auth_or_permission", "cloud_read_failed"} {
		p := UncheckedPorts("", reason)
		wire, err := json.Marshal(p)
		var old struct {
			Status, Source string
			Rules          []PortRule
			Lines          []string
		}
		if err != nil || json.Unmarshal(wire, &old) != nil || old.Status != "not_checked" || old.Source != Anywhere ||
			old.Rules == nil || len(old.Rules) != 0 || !slices.Equal(old.Lines, p.Lines) || p.Reason != reason {
			t.Fatalf("unexpected preview for %q: %s (%v)", reason, wire, err)
		}
		human := strings.Join(p.HumanLines(), " ")
		why := portReasons[reason]
		if why.en == "" || why.ru == "" || !strings.Contains(old.Lines[0], why.en) || !strings.Contains(human, why.ru) ||
			!strings.Contains(old.Lines[0], string(reason)) || !strings.Contains(human, string(reason)) {
			t.Fatalf("wire %s, human %q", wire, human)
		}
	}
	for _, p := range []*PortPreview{NoPortChanges(""), NoRecordedGroup(""), portPreview("checked", "", []PortRule{{"80/tcp", reuse, unchecked}}, "")} {
		b, err := json.Marshal(p)
		if err != nil || strings.Contains(string(b), `"reason"`) {
			t.Fatalf("reason outside not_checked: %s (%v)", b, err)
		}
	}
	const canary = "FOREIGN_PROJECT_CANARY"
	p := UncheckedPorts("", canary)
	b, err := json.Marshal(p)
	if err != nil || p.Reason != PortCloudReadFailed || strings.Contains(string(b), canary) {
		t.Fatalf("unrecognized reason: %s (%v)", b, err)
	}
	p.Reason = canary
	if strings.Contains(strings.Join(p.HumanLines(), " "), canary) {
		t.Fatal("human renderer echoed an unknown reason")
	}
}
