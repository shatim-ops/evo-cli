// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package sgrules

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"reflect"
	"testing"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// fakeCloud keeps a group's rules like the API: POST adds with an id,
// DELETE removes (404 when gone). Other CloudAPI calls panic.
type fakeCloud struct {
	provision.CloudAPI
	rules     map[string][]provision.SGRule // by group
	seq       int
	noID      bool  // create answers without an id
	listErr   error // ListSecurityGroupRules fails
	addErr    map[string]error
	deleteErr map[string]error // by rule id
	deleted   []string
}

func newFake() *fakeCloud {
	return &fakeCloud{rules: map[string][]provision.SGRule{}, addErr: map[string]error{}, deleteErr: map[string]error{}}
}

func (f *fakeCloud) ListSecurityGroupRules(_ context.Context, sg string) ([]*provision.SGRule, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	var out []*provision.SGRule
	for i := range f.rules[sg] {
		r := f.rules[sg][i]
		out = append(out, &r)
	}
	return out, nil
}

func (f *fakeCloud) AddSecurityGroupRule(_ context.Context, sg, _ string, r provision.SGRule) (*provision.SGRule, error) {
	if err := f.addErr[r.PortRange]; err != nil {
		return nil, err
	}
	f.seq++
	r.ID = fmt.Sprintf("r%d", f.seq)
	f.rules[sg] = append(f.rules[sg], r)
	if f.noID {
		return &provision.SGRule{}, nil
	}
	return &r, nil
}

func (f *fakeCloud) DeleteSecurityGroupRule(_ context.Context, sg, id string) error {
	if err := f.deleteErr[id]; err != nil {
		return err
	}
	for i, r := range f.rules[sg] {
		if r.ID == id {
			f.rules[sg] = append(f.rules[sg][:i], f.rules[sg][i+1:]...)
			f.deleted = append(f.deleted, id)
			return nil
		}
	}
	return clerrors.New(clerrors.CodeVMNotFound, "resource not found", "")
}

// Only rules Open creates become the deployment's own; a port that a rule
// already opened (by anyone) is needed, but not owned.
func TestOpen_RecordsOnlyCreatedRules(t *testing.T) {
	f := newFake()
	f.rules["sg-1"] = []provision.SGRule{
		{ID: "old-443", Direction: "ingress", IPProtocol: "tcp", PortRange: "443:443"},
		{ID: "old-udp", Direction: "ingress", IPProtocol: "udp", PortRange: "80:80"},
		{ID: "dying", Direction: "ingress", IPProtocol: "tcp", PortRange: "8080:8080", State: "deleting"},
	}
	var rec state.DeploymentRecord
	res := Open(context.Background(), f, "proj", "sg-1", []int{80, 443, 8080}, []int{53}, "", "vm-1", &rec)

	if !reflect.DeepEqual(res.Opened, []string{"80", "8080", "53/udp"}) || !reflect.DeepEqual(res.AlreadyOpen, []string{"443"}) {
		t.Errorf("result %+v", res)
	}
	if rec.SecurityGroupID != "sg-1" {
		t.Errorf("sg = %q", rec.SecurityGroupID)
	}
	if !reflect.DeepEqual(rec.SecurityGroupPorts, []string{"80/tcp", "443/tcp", "8080/tcp", "53/udp"}) {
		t.Errorf("ports = %v", rec.SecurityGroupPorts)
	}
	var owned []string
	for _, r := range rec.OpenedRules {
		if r.SecurityGroupID != "sg-1" {
			t.Errorf("rule %+v", r)
		}
		owned = append(owned, r.ID+"="+r.Port)
	}
	if !reflect.DeepEqual(owned, []string{"r1=80/tcp", "r2=8080/tcp", "r3=53/udp"}) {
		t.Errorf("owned = %v", owned)
	}
}

// A re-run finds its own rules open and creates nothing twice.
func TestOpen_RerunCreatesNothing(t *testing.T) {
	f := newFake()
	var rec state.DeploymentRecord
	Open(context.Background(), f, "", "sg-1", []int{80}, nil, "", "vm-1", &rec)
	res := Open(context.Background(), f, "", "sg-1", []int{80}, nil, "", "vm-1", &rec)
	if len(res.Opened) != 0 || len(f.rules["sg-1"]) != 1 || len(rec.OpenedRules) != 1 || len(rec.SecurityGroupPorts) != 1 {
		t.Errorf("res %+v rules %v rec %+v", res, f.rules, rec)
	}
}

// No id in the create answer: the new rule is found in the list by what it
// is, and an older rule with the same port is never taken for it.
func TestOpen_NoIDInAnswerLooksTheRuleUp(t *testing.T) {
	f := newFake()
	f.noID = true
	f.rules["sg-1"] = []provision.SGRule{{ID: "foreign", Direction: "ingress", IPProtocol: "tcp", PortRange: "80:80", Description: "evo: port 80", State: "deleting"}}
	var rec state.DeploymentRecord
	res := Open(context.Background(), f, "", "sg-1", []int{80}, nil, "", "vm-1", &rec)
	if len(rec.OpenedRules) != 1 || rec.OpenedRules[0].ID != "r1" || len(res.Untracked) != 0 {
		t.Errorf("rec %+v res %+v", rec.OpenedRules, res)
	}
}

// Without a listing from before, a looked-up rule could be someone else's:
// it is reported as untracked instead.
func TestOpen_NoIDAndNoListingIsUntracked(t *testing.T) {
	f := newFake()
	f.noID = true
	f.listErr = stderrors.New("list down")
	var rec state.DeploymentRecord
	res := Open(context.Background(), f, "", "sg-1", []int{80}, nil, "", "vm-1", &rec)
	if len(rec.OpenedRules) != 0 || !reflect.DeepEqual(res.Untracked, []string{"80"}) || !reflect.DeepEqual(res.Opened, []string{"80"}) {
		t.Errorf("rec %+v res %+v", rec.OpenedRules, res)
	}
}

func TestOpen_FailureIsReported(t *testing.T) {
	f := newFake()
	f.addErr["80:80"] = stderrors.New("quota")
	var rec state.DeploymentRecord
	res := Open(context.Background(), f, "", "sg-1", []int{80, 81}, nil, "", "vm-1", &rec)
	if !reflect.DeepEqual(res.Failed, []string{"80"}) || len(rec.OpenedRules) != 1 {
		t.Errorf("res %+v rec %+v", res, rec.OpenedRules)
	}
	if n := res.Note(); n != "opened ports 81; FAILED to open 80 — open them manually in the console" {
		t.Errorf("note %q", n)
	}
}

func TestOpen_NoGroupDoesNothing(t *testing.T) {
	var rec state.DeploymentRecord
	res := Open(context.Background(), nil, "", "", []int{80}, nil, "", "vm-1", &rec)
	if res.Note() != "" || rec.SecurityGroupID != "" || len(rec.SecurityGroupPorts) != 0 {
		t.Errorf("res %+v rec %+v", res, rec)
	}
}

func twoDeployments() *state.File {
	return &state.File{Version: 1, Deployments: []state.DeploymentRecord{
		{ID: "a", Status: "running", SecurityGroupID: "sg-1", SecurityGroupPorts: []string{"80/tcp", "443/tcp"},
			OpenedRules: []state.SGRule{{ID: "r80", SecurityGroupID: "sg-1", Port: "80/tcp"}, {ID: "r443", SecurityGroupID: "sg-1", Port: "443/tcp"}}},
		{ID: "b", Status: "running", SecurityGroupID: "sg-1", SecurityGroupPorts: []string{"80/tcp"}},
	}}
}

// A rule another deployment of this state still needs (same group, same
// port) is kept and handed over to it; the rest are deleted.
func TestClose_KeepsRuleNeededByAnotherDeployment(t *testing.T) {
	f := newFake()
	f.rules["sg-1"] = []provision.SGRule{{ID: "r80"}, {ID: "r443"}}
	sf := twoDeployments()

	plan := Plan(sf, "a")
	if len(plan) != 2 || plan[0].KeptFor != "b" || plan[1].KeptFor != "" {
		t.Errorf("plan %+v", plan)
	}
	res := Close(context.Background(), f, sf, "a", "", nil)
	if !reflect.DeepEqual(res.Closed, []string{"443"}) || len(res.Kept) != 1 || len(res.Failed) != 0 {
		t.Errorf("res %+v", res)
	}
	if !reflect.DeepEqual(f.deleted, []string{"r443"}) {
		t.Errorf("deleted %v", f.deleted)
	}
	if a := sf.FindDeployment("a"); len(a.OpenedRules) != 0 {
		t.Errorf("a keeps %v", a.OpenedRules)
	}
	if b := sf.FindDeployment("b"); len(b.OpenedRules) != 1 || b.OpenedRules[0].ID != "r80" {
		t.Errorf("b owns %v", b.OpenedRules)
	}
	Retire(sf, "a")
	if sf.FindDeployment("a") != nil {
		t.Error("a still in state")
	}
}

// Another group, another protocol, or a deployment already destroyed does
// not need the rule.
func TestClose_OtherGroupOrProtocolDoesNotKeep(t *testing.T) {
	for name, other := range map[string]state.DeploymentRecord{
		"other group":    {ID: "b", Status: "running", SecurityGroupID: "sg-2", SecurityGroupPorts: []string{"80/tcp"}},
		"other protocol": {ID: "b", Status: "running", SecurityGroupID: "sg-1", SecurityGroupPorts: []string{"80/udp"}},
		"destroyed":      {ID: "b", Status: "destroyed", SecurityGroupID: "sg-1", SecurityGroupPorts: []string{"80/tcp"}},
	} {
		f := newFake()
		f.rules["sg-1"] = []provision.SGRule{{ID: "r80"}}
		sf := &state.File{Deployments: []state.DeploymentRecord{
			{ID: "a", SecurityGroupID: "sg-1", OpenedRules: []state.SGRule{{ID: "r80", SecurityGroupID: "sg-1", Port: "80/tcp"}}},
			other,
		}}
		if res := Close(context.Background(), f, sf, "a", "", nil); !reflect.DeepEqual(res.Closed, []string{"80"}) {
			t.Errorf("%s: %+v", name, res)
		}
	}
}

// A record from before security_group_id existed may be in any group: its
// exposed tcp ports keep the rule.
func TestClose_LegacyRecordKeepsByExposedPorts(t *testing.T) {
	f := newFake()
	sf := &state.File{Deployments: []state.DeploymentRecord{
		{ID: "a", SecurityGroupID: "sg-1", OpenedRules: []state.SGRule{{ID: "r80", SecurityGroupID: "sg-1", Port: "80/tcp"}}},
		{ID: "old", Status: "running", ExposedPorts: []int{80}},
	}}
	res := Close(context.Background(), f, sf, "a", "", nil)
	if len(res.Kept) != 1 || len(f.deleted) != 0 {
		t.Errorf("res %+v deleted %v", res, f.deleted)
	}
}

// A failed delete is kept with its error for the next destroy; a rule
// already gone (404) counts as closed.
func TestClose_FailureStaysMarked(t *testing.T) {
	f := newFake()
	f.rules["sg-1"] = []provision.SGRule{{ID: "r443"}}
	f.deleteErr["r443"] = stderrors.New("API returned status 422: rule state")
	sf := twoDeployments()
	sf.Deployments = sf.Deployments[:1] // only a

	res := Close(context.Background(), f, sf, "a", "", nil)
	if !reflect.DeepEqual(res.Closed, []string{"80"}) || len(res.Failed) != 1 {
		t.Errorf("res %+v", res)
	}
	a := sf.FindDeployment("a")
	if len(a.OpenedRules) != 1 || a.OpenedRules[0].ID != "r443" || a.OpenedRules[0].DeleteError == "" {
		t.Fatalf("a = %+v", a.OpenedRules)
	}

	Retire(sf, "a")
	if a := sf.FindDeployment("a"); a == nil || a.Status != "destroyed" {
		t.Fatalf("record not kept as destroyed: %+v", a)
	}
	if sf.ActiveDeployment() != nil {
		t.Error("a pending record counts as active")
	}
	if got := Pending(sf); !reflect.DeepEqual(got, []string{"a"}) {
		t.Errorf("pending %v", got)
	}

	// The next destroy finishes it.
	delete(f.deleteErr, "r443")
	res = Close(context.Background(), f, sf, "a", "", nil)
	if !reflect.DeepEqual(res.Closed, []string{"443"}) {
		t.Errorf("retry %+v", res)
	}
	Retire(sf, "a")
	if len(sf.Deployments) != 0 || len(Pending(sf)) != 0 {
		t.Errorf("left %+v", sf.Deployments)
	}
}

// An incomplete receipt must never send DELETE to a collection or be
// silently retired: its outcome is still unknown on a later invocation.
func TestClose_EmptyIDsSendNothing(t *testing.T) {
	f := newFake()
	sf := &state.File{Deployments: []state.DeploymentRecord{{ID: "a", OpenedRules: []state.SGRule{
		{ID: "", SecurityGroupID: "sg-1", Port: "80/tcp"},
		{ID: "r1", SecurityGroupID: "", Port: "81/tcp"},
	}}}}
	f.deleteErr[""] = stderrors.New("DELETE with an empty id was sent")
	for range 2 {
		res := Close(t.Context(), f, sf, "a", "", nil)
		if len(res.Failed) != 2 || len(res.Closed) != 0 || len(f.deleted) != 0 {
			t.Errorf("res %+v deleted %v", res, f.deleted)
		}
		Retire(sf, "a")
		rec := sf.FindDeployment("a")
		if rec == nil || rec.Status != "destroyed" || len(rec.OpenedRules) != 2 ||
			rec.OpenedRules[0].SecurityGroupID != "sg-1" || rec.OpenedRules[1].ID != "r1" {
			t.Fatalf("incomplete receipts lost: %+v", rec)
		}
		data, err := json.Marshal(res)
		if err != nil {
			t.Fatal(err)
		}
		var out struct {
			Details []map[string]string `json:"failed_details"`
		}
		if err := json.Unmarshal(data, &out); err != nil {
			t.Fatal(err)
		}
		want := []map[string]string{
			{"port": "80/tcp", "security_group_id": "sg-1", "reason": rec.OpenedRules[0].DeleteError},
			{"port": "81/tcp", "rule_id": "r1", "reason": rec.OpenedRules[1].DeleteError},
		}
		if !reflect.DeepEqual(out.Details, want) {
			t.Errorf("failed_details = %v, want %v", out.Details, want)
		}
	}
}

func TestLabel(t *testing.T) {
	for key, want := range map[string]string{"80/tcp": "80", "53/udp": "53/udp"} {
		if got := Label(key); got != want {
			t.Errorf("Label(%q) = %q, want %q", key, got, want)
		}
	}
}

func TestParsePorts(t *testing.T) {
	tcp, udp, err := ParsePorts([]string{"80", " 8080/TCP ", "53/udp", "80/tcp", ""})
	if err != nil || fmt.Sprint(tcp) != "[80 8080]" || fmt.Sprint(udp) != "[53]" {
		t.Errorf("tcp %v udp %v err %v", tcp, udp, err)
	}
	for _, bad := range []string{"http", "0", "65536", "80/sctp", "80/"} {
		if _, _, err := ParsePorts([]string{bad}); err == nil {
			t.Errorf("%q принят", bad)
		}
	}
}

// PriceCalculation: у подделки нет API цены — превью берёт оценку по карте.
func (*fakeCloud) PriceCalculation(context.Context, string, provision.PriceCalculationRequest) (*provision.PriceCalculation, error) {
	return nil, errNoPriceAPI
}

// errNoPriceAPI — ответ подделок на PriceCalculation: расчёт цены не
// получен, превью и план показывают оценку по карте, как раньше.
var errNoPriceAPI = stderrors.New("price-calculation: not in this fake")

// D52 (FB15-16): one answer to «does a rule there let proto/port in from
// cidr» for deploy and open_ports: an active ingress rule of the protocol
// (or any) whose range holds the port and whose source is the same or
// wider. A rule whose answer names no source counts as before (no field —
// as before).
func TestCoverage(t *testing.T) {
	rule := func(proto, rng, src string) *provision.SGRule {
		return &provision.SGRule{Direction: "ingress", IPProtocol: proto, PortRange: rng, RemoteIPPrefix: src}
	}
	for name, c := range map[string]struct {
		r              *provision.SGRule
		cidr           string
		covered, wider bool
	}{
		"same":                 {rule("tcp", "80:80", "0.0.0.0/0"), "0.0.0.0/0", true, false},
		"narrower source":      {rule("tcp", "80:80", "10.0.0.0/8"), "0.0.0.0/0", false, false},
		"wider source":         {rule("tcp", "80:80", "0.0.0.0/0"), "10.0.0.0/8", true, true},
		"range holds the port": {rule("tcp", "1:65535", "0.0.0.0/0"), "0.0.0.0/0", true, true},
		"any protocol":         {rule("any", "80:80", "0.0.0.0/0"), "0.0.0.0/0", true, true},
		"other protocol":       {rule("udp", "80:80", "0.0.0.0/0"), "0.0.0.0/0", false, false},
		"no source prefix":     {rule("tcp", "80:80", ""), "0.0.0.0/0", true, false},
		"egress":               {&provision.SGRule{Direction: "egress", IPProtocol: "tcp", PortRange: "80:80", RemoteIPPrefix: "0.0.0.0/0"}, "0.0.0.0/0", false, false},
		"being deleted":        {&provision.SGRule{Direction: "ingress", IPProtocol: "tcp", PortRange: "80:80", RemoteIPPrefix: "0.0.0.0/0", State: "deleting"}, "0.0.0.0/0", false, false},
	} {
		covered, wider := Coverage([]*provision.SGRule{c.r}, "tcp", 80, c.cidr)
		if covered != c.covered || wider != c.wider {
			t.Errorf("%s: covered=%v wider=%v, want %v %v", name, covered, wider, c.covered, c.wider)
		}
	}
}

// What the skills say of a deploy (skills/evo-deploy, G130-29; С9 proof):
// a port of the compose file opens for any address — 0.0.0.0/0, ingress —
// in the group it is given, the VM's group, which every VM in it shares.
// Open is the one way deploy, provision and deploy_apply open ports.
func TestOpen_PortOpensForAnyAddressInTheGivenGroup(t *testing.T) {
	f := newFake()
	var rec state.DeploymentRecord
	Open(context.Background(), f, "proj", "sg-shared", []int{80}, []int{53}, "", "vm-1", &rec)
	if len(f.rules) != 1 || len(f.rules["sg-shared"]) != 2 {
		t.Fatalf("rules %+v, want two in sg-shared only", f.rules)
	}
	for _, r := range f.rules["sg-shared"] {
		if r.RemoteIPPrefix != "0.0.0.0/0" || r.Direction != "ingress" {
			t.Errorf("rule %+v: want ingress from 0.0.0.0/0", r)
		}
	}
}

func TestClose_RuleOwnerScopeBeforeTransfer(t *testing.T) {
	for _, tc := range []struct {
		name, activeProject, nextProject string
		closed, kept, failed             int
	}{
		{"same project", "p", "p", 0, 1, 0},
		{"unrelated deployment project", "p", "other", 1, 0, 0},
		{"wrong active profile project", "other", "p", 0, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cloud := newFake()
			cloud.rules["sg"] = []provision.SGRule{{ID: "owned"}}
			sf := &state.File{Deployments: []state.DeploymentRecord{
				{ID: "before", Status: "destroyed", ProjectID: "p", OpenedRules: []state.SGRule{{ID: "owned", SecurityGroupID: "sg", Port: "80/tcp"}}},
				{ID: "next", Status: "running", ProjectID: tc.nextProject, ExposedPorts: []int{80}},
			}}
			got := Close(t.Context(), cloud, sf, "before", tc.activeProject, nil)
			if len(got.Closed) != tc.closed || len(got.Kept) != tc.kept || len(got.Failed) != tc.failed ||
				len(sf.FindDeployment("next").OpenedRules) != tc.kept || len(sf.FindDeployment("before").OpenedRules) != tc.failed || len(cloud.deleted) != tc.closed {
				t.Fatalf("result=%+v before=%+v next=%+v DELETE=%v", got, sf.Deployments[0].OpenedRules, sf.Deployments[1].OpenedRules, cloud.deleted)
			}
		})
	}
}

func TestClose_KeepSharedPortWithoutReassigningScope(t *testing.T) {
	for _, next := range []*state.Maker{state.NewMaker("another-account", "next-key"), nil} {
		cloud := newFake()
		cloud.rules["sg"] = []provision.SGRule{{ID: "original"}}
		maker := state.NewMaker("original-account", "first-key")
		sf := &state.File{Deployments: []state.DeploymentRecord{
			{ID: "before", Status: "destroyed", ProjectID: "p", CreatedBy: maker,
				OpenedRules: []state.SGRule{{ID: "original", SecurityGroupID: "sg", Port: "80/tcp"}}},
			{ID: "next", Status: "running", ProjectID: "p", CreatedBy: next, SecurityGroupID: "sg", SecurityGroupPorts: []string{"80/tcp"}},
		}}
		got := Close(t.Context(), cloud, sf, "before", "p", maker)
		Retire(sf, "before")
		if len(got.Kept) != 1 || len(sf.FindDeployment("next").OpenedRules) != 0 || sf.FindDeployment("before") == nil ||
			len(sf.FindDeployment("before").OpenedRules) != 1 || len(cloud.deleted) != 0 {
			t.Fatalf("shared rule reassigned to an unproved principal: %+v, %+v", got, sf.Deployments)
		}
		sf.FindDeployment("next").Status = "destroyed"
		got = Close(t.Context(), cloud, sf, "before", "p", maker)
		if len(got.Closed) != 1 || len(cloud.deleted) != 1 || cloud.deleted[0] != "original" {
			t.Fatalf("original holder could not finish its own cleanup: %+v, %v", got, cloud.deleted)
		}
	}
}
