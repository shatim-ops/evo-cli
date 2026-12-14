// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

const (
	ifaceTestProject    = "00000000-0000-4000-8000-00000000a101"
	ifaceForeignProject = "00000000-0000-4000-8000-00000000a199"
	ifaceAttachedID     = "00000000-0000-4000-8000-00000000a111"
	ifaceFreeID         = "00000000-0000-4000-8000-00000000a112"
	ifaceFreeDirectID   = "00000000-0000-4000-8000-00000000a113"
	ifaceForeignID      = "00000000-0000-4000-8000-00000000a119"
	ifaceVMID           = "00000000-0000-4000-8000-00000000a121"
	ifaceSubnetID       = "00000000-0000-4000-8000-00000000a131"
	ifaceOtherSubnetID  = "00000000-0000-4000-8000-00000000a132"
	ifaceSGWebID        = "00000000-0000-4000-8000-00000000a141"
	ifaceSGDBID         = "00000000-0000-4000-8000-00000000a142"
	ifaceFIPID          = "00000000-0000-4000-8000-00000000a151"
	ifaceZoneID         = "00000000-0000-4000-8000-00000000a161"
)

type ifaceTestCloud struct {
	targetCloud
	interfaces    []*provision.Interface
	interfacesErr error
	vms           []*provision.VM
	subnets       []*provision.Subnet
	sgs           []*provision.SecurityGroup
	listCalls     int
}

func (c *ifaceTestCloud) ListInterfaces(_ context.Context, projectID string) ([]*provision.Interface, error) {
	c.listCalls++
	if c.interfacesErr != nil {
		return nil, c.interfacesErr
	}
	if projectID == ifaceForeignProject {
		return []*provision.Interface{{ID: ifaceForeignID, Name: "foreign-nic"}}, nil
	}
	return c.interfaces, nil
}

func (c *ifaceTestCloud) ListVMsInProject(context.Context, string) ([]*provision.VM, error) {
	return c.vms, nil
}

func (c *ifaceTestCloud) ListSubnets(context.Context, string) ([]*provision.Subnet, error) {
	return c.subnets, nil
}

func (c *ifaceTestCloud) ListSecurityGroups(context.Context, string) ([]*provision.SecurityGroup, error) {
	return c.sgs, nil
}

func boolPtr(v bool) *bool { return &v }

func newIfaceTestCloud() *ifaceTestCloud {
	routed := true
	return &ifaceTestCloud{
		vms: []*provision.VM{
			{ID: ifaceVMID, Name: "web-01", Status: "running", Region: ifaceZoneID},
		},
		subnets: []*provision.Subnet{
			{ID: ifaceSubnetID, Name: "app-sub", SubnetAddress: "10.0.1.0/24", State: "created", AvailabilityZoneID: ifaceZoneID},
			{ID: ifaceOtherSubnetID, Name: "db-sub", SubnetAddress: "10.0.2.0/24", State: "created", AvailabilityZoneID: ifaceZoneID},
		},
		sgs: []*provision.SecurityGroup{
			{ID: ifaceSGWebID, Name: "sg-web", AvailabilityZoneID: ifaceZoneID},
			{ID: ifaceSGDBID, Name: "sg-db", AvailabilityZoneID: ifaceZoneID},
		},
		interfaces: []*provision.Interface{
			{
				ID:           ifaceAttachedID,
				Name:         "web-nic",
				Description:  "main web interface",
				IPAddress:    "10.0.1.10",
				State:        "created",
				Type:         "regular",
				Primary:      boolPtr(true),
				CreatedTime:  "2026-01-10T10:00:00Z",
				ModifiedTime: "2026-01-10T11:00:00Z",
				VM:           &provision.InterfaceVM{ID: ifaceVMID, Name: "web-01", State: "running"},
				Subnet:       &provision.InterfaceSubnet{ID: ifaceSubnetID, Name: "app-sub", Address: "10.0.1.0/24", State: "created", RoutedNetwork: &routed},
				FloatingIP:   &provision.IfaceFloatingIP{ID: ifaceFIPID, Name: "web-fip", IPAddress: "198.51.100.20", State: "in_use"},
				SecurityGroups: []provision.InterfaceGroup{
					{ID: ifaceSGWebID, Name: "sg-web", State: "created"},
				},
				AllowedAddressPairs: []provision.AddressPair{
					{IPAddress: "10.0.1.50", MACAddress: "02:00:00:00:00:10"},
				},
			},
			{
				ID:        ifaceFreeID,
				Name:      "spare-nic",
				IPAddress: "10.0.2.20",
				State:     "updating",
				Type:      "regular",
				Primary:   boolPtr(false),
				VM:        nil,
				Subnet:    &provision.InterfaceSubnet{ID: ifaceOtherSubnetID, Name: "db-sub", Address: "10.0.2.0/24", State: "created"},
				SecurityGroups: []provision.InterfaceGroup{
					{ID: ifaceSGDBID, Name: "sg-db", State: "created"},
				},
			},
			{
				ID:             ifaceFreeDirectID,
				Name:           "direct-free-nic",
				IPAddress:      "203.0.113.21",
				State:          "created",
				Type:           "direct_ip",
				VM:             nil,
				SecurityGroups: []provision.InterfaceGroup{},
			},
		},
	}
}

func newIfaceTestRegistry(cloud provision.CloudAPI, allowed ...string) *Registry {
	r := New(func(overrides map[string]any) (*engine.Engine, error) {
		pid := ifaceTestProject
		if v, ok := overrides["ProjectID"].(string); ok && v != "" {
			pid = v
		}
		if len(allowed) > 0 && !slices.Contains(allowed, pid) {
			return nil, clierrors.New(clierrors.CodeConfigInvalid, "project is not allowed on this server", "")
		}
		return &engine.Engine{
			Config:  config.Config{ProjectID: pid, KeyID: "k", Secret: "s", Region: ifaceZoneID},
			Auth:    staticToken{},
			Cloud:   cloud,
			Printer: output.NewWithWriter(io.Discard, output.ModeJSON, false),
		}, nil
	})
	if len(allowed) > 0 {
		r.SetProjectBound()
	}
	return r
}

func callIfaceTool(t *testing.T, r *Registry, name string, args map[string]any) (map[string]any, bool) {
	t.Helper()
	tl, ok := r.Lookup(name)
	if !ok {
		t.Fatalf("tool %s not found", name)
	}
	text, isErr := tl.Handler(context.Background(), args)
	var out map[string]any
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("%s returned invalid JSON %q: %v", name, text, err)
	}
	return out, isErr
}

func TestInterfaceRead_AttachedAndFreeListAndCard(t *testing.T) {
	cloud := newIfaceTestCloud()
	r := newIfaceTestRegistry(cloud)

	listOut, isErr := callIfaceTool(t, r, "list_interfaces", map[string]any{})
	if isErr {
		t.Fatalf("list_interfaces failed: %v", listOut)
	}
	rows, _ := listOut["interfaces"].([]any)
	if len(rows) != 3 {
		t.Fatalf("got %d interfaces, want 3: %v", len(rows), listOut)
	}
	if !slices.Contains(stringList(listOut["_untrusted"]), "interfaces") {
		t.Fatalf("list_interfaces _untrusted missing interfaces: %v", listOut["_untrusted"])
	}
	row0 := rows[0].(map[string]any)
	if row0["free"] != false || row0["vm_id"] != ifaceVMID || row0["vm_name"] != "web-01" || row0["floating_ip"] != "198.51.100.20" {
		t.Fatalf("attached list row mismatch: %v", row0)
	}
	row1 := rows[1].(map[string]any)
	if row1["free"] != true || row1["vm_id"] != nil || row1["vm_name"] != nil {
		t.Fatalf("free list row mismatch: %v", row1)
	}
	row2 := rows[2].(map[string]any)
	if row2["free"] != true || row2["vm_id"] != nil || row2["type"] != "direct_ip" {
		t.Fatalf("free direct_ip row mismatch: %v", row2)
	}

	// Attached card
	card, isErr := callIfaceTool(t, r, "interface_get", map[string]any{"interface_id": ifaceAttachedID})
	if isErr {
		t.Fatalf("interface_get attached failed: %v", card)
	}
	if card["id"] != ifaceAttachedID || card["free"] != false || card["primary"] != true || card["ip_address"] != "10.0.1.10" || card["description"] != "main web interface" {
		t.Fatalf("attached card fields mismatch: %v", card)
	}
	vm, _ := card["vm"].(map[string]any)
	if vm["id"] != ifaceVMID || vm["name"] != "web-01" || vm["state"] != "running" {
		t.Fatalf("attached card vm mismatch: %v", vm)
	}
	sub, _ := card["subnet"].(map[string]any)
	if sub["id"] != ifaceSubnetID || sub["cidr"] != "10.0.1.0/24" || sub["routed_network"] != true {
		t.Fatalf("attached card subnet mismatch: %v", sub)
	}
	fip, _ := card["floating_ip"].(map[string]any)
	if fip["id"] != ifaceFIPID || fip["ip_address"] != "198.51.100.20" {
		t.Fatalf("attached card floating_ip mismatch: %v", fip)
	}
	pairs, _ := card["allowed_address_pairs"].([]any)
	if len(pairs) != 1 {
		t.Fatalf("attached card allowed_address_pairs mismatch: %v", card["allowed_address_pairs"])
	}
	untrusted := stringList(card["_untrusted"])
	for _, want := range []string{"id", "name", "description", "state", "type", "ip_address", "vm", "subnet", "floating_ip", "security_groups", "allowed_address_pairs", "created_time", "modified_time"} {
		if !slices.Contains(untrusted, want) {
			t.Errorf("attached card _untrusted missing %q: %v", want, untrusted)
		}
	}

	// Free card (vm == nil): must not panic and must clearly report free: true without vm
	freeCard, isErr := callIfaceTool(t, r, "interface_get", map[string]any{"interface_id": ifaceFreeID})
	if isErr {
		t.Fatalf("interface_get free failed: %v", freeCard)
	}
	if freeCard["free"] != true || freeCard["vm"] != nil || freeCard["floating_ip"] != nil {
		t.Fatalf("free card mismatch: %v", freeCard)
	}
	if freePairs, ok := freeCard["allowed_address_pairs"].([]any); !ok || len(freePairs) != 0 {
		t.Fatalf("free card allowed_address_pairs should be empty array, got %#v", freeCard["allowed_address_pairs"])
	}
}

func TestInterfaceList_Filters(t *testing.T) {
	cloud := newIfaceTestCloud()
	r := newIfaceTestRegistry(cloud)

	cases := []struct {
		name      string
		args      map[string]any
		wantIDs   []string
		wantTotal int
	}{
		{"free true", map[string]any{"free": true}, []string{ifaceFreeID, ifaceFreeDirectID}, 3},
		{"free false", map[string]any{"free": false}, []string{ifaceAttachedID}, 3},
		{"vm by name", map[string]any{"vm": "web-01"}, []string{ifaceAttachedID}, 3},
		{"vm by uuid", map[string]any{"vm": ifaceVMID}, []string{ifaceAttachedID}, 3},
		{"subnet by name", map[string]any{"subnet": "db-sub"}, []string{ifaceFreeID}, 3},
		{"sg by uuid", map[string]any{"security_group": ifaceSGWebID}, []string{ifaceAttachedID}, 3},
		{"sg by name", map[string]any{"security_group": "sg-db"}, []string{ifaceFreeID}, 3},
		{"state", map[string]any{"state": "UPDATING"}, []string{ifaceFreeID}, 3},
		{"name substring", map[string]any{"name": "SPARE"}, []string{ifaceFreeID}, 3},
		{"combined AND empty", map[string]any{"free": true, "vm": "web-01"}, nil, 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, isErr := callIfaceTool(t, r, "list_interfaces", tc.args)
			if isErr {
				t.Fatalf("unexpected error: %v", out)
			}
			rows, _ := out["interfaces"].([]any)
			var gotIDs []string
			for _, x := range rows {
				gotIDs = append(gotIDs, x.(map[string]any)["id"].(string))
			}
			if !slices.Equal(gotIDs, tc.wantIDs) {
				t.Errorf("got IDs %v, want %v (answer: %v)", gotIDs, tc.wantIDs, out)
			}
			if int(out["total"].(float64)) != tc.wantTotal {
				t.Errorf("total = %v, want %d", out["total"], tc.wantTotal)
			}
			if len(tc.wantIDs) == 0 && stringOf(out["hint"]) == "" {
				t.Errorf("empty selection should include a hint: %v", out)
			}
		})
	}

	// Unknown enum state -> USAGE with 0 ListInterfaces calls
	before := cloud.listCalls
	bad, isErr := callIfaceTool(t, r, "list_interfaces", map[string]any{"state": "bogus"})
	if !isErr || bad["reason"] != clierrors.CodeUsage || cloud.listCalls != before {
		t.Fatalf("unknown state: got isErr=%v reason=%v calls=%d", isErr, bad["reason"], cloud.listCalls-before)
	}
	// Unknown VM reference -> USAGE with 0 ListInterfaces calls
	before = cloud.listCalls
	badRef, isErr := callIfaceTool(t, r, "list_interfaces", map[string]any{"vm": "no-such-vm"})
	if !isErr || badRef["reason"] != clierrors.CodeUsage || cloud.listCalls != before {
		t.Fatalf("unknown vm: got isErr=%v reason=%v calls=%d", isErr, badRef["reason"], cloud.listCalls-before)
	}
}

func TestInterfaceGet_NotFoundAllowProjectAndBilingualErrors(t *testing.T) {
	cloud := newIfaceTestCloud()
	r := newIfaceTestRegistry(cloud, ifaceTestProject)

	defer i18n.SetLang(i18n.Lang())
	// Nonexistent and foreign IDs both return neutral NOT_FOUND without disclosing foreign project data.
	for _, id := range []string{"00000000-0000-4000-8000-000000000999", ifaceForeignID} {
		for _, lang := range []string{i18n.EN, i18n.RU} {
			i18n.SetLang(lang)
			out, isErr := callIfaceTool(t, r, "interface_get", map[string]any{"interface_id": id})
			if !isErr || out["reason"] != clierrors.CodeNotFound {
				t.Fatalf("lang=%s id=%s: got isErr=%v out=%v, want NOT_FOUND", lang, id, isErr, out)
			}
			msg := stringOf(out["error"])
			if strings.Contains(msg, "foreign") || strings.Contains(msg, ifaceForeignProject) {
				t.Fatalf("error leaked foreign project info: %q", msg)
			}
		}
	}
	i18n.SetLang(i18n.EN)

	// Disallowed project refuses before calling cloud.
	rDenied := newIfaceTestRegistry(cloud, ifaceForeignProject)
	before := cloud.listCalls
	denied, isErr := callIfaceTool(t, rDenied, "interface_get", map[string]any{"interface_id": ifaceAttachedID})
	if !isErr || denied["reason"] != clierrors.CodeConfigInvalid || cloud.listCalls != before {
		t.Fatalf("disallowed project: isErr=%v reason=%v calls=%d", isErr, denied["reason"], cloud.listCalls-before)
	}
}

type ifaceToolsRTFunc func(*http.Request) (*http.Response, error)

func (f ifaceToolsRTFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestInterfaceRead_CloudErrorsAndHostileText(t *testing.T) {
	cases := []struct {
		name   string
		status int
		netErr error
		reason string
	}{
		{"403", http.StatusForbidden, nil, clierrors.CodeAuthFailed},
		{"429", http.StatusTooManyRequests, nil, clierrors.CodeAPIRateLimited},
		{"500", http.StatusInternalServerError, nil, clierrors.CodeAPIError},
		{"timeout", 0, context.DeadlineExceeded, clierrors.CodeAPIUnreachable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			adapter := provision.NewCloudRuAdapter(&http.Client{Transport: ifaceToolsRTFunc(func(req *http.Request) (*http.Response, error) {
				if tc.netErr != nil {
					return nil, tc.netErr
				}
				return &http.Response{
					StatusCode: tc.status,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"message":"denied"}`)),
					Request:    req,
				}, nil
			})}, "https://compute.api.cloud.ru")
			adapter.SetToken("fixture-test-token")
			adapter.Backoff = time.Millisecond

			r := newIfaceTestRegistry(adapter)
			for _, call := range []struct {
				tool string
				args map[string]any
			}{
				{"list_interfaces", map[string]any{}},
				{"interface_get", map[string]any{"interface_id": ifaceAttachedID}},
			} {
				out, isErr := callIfaceTool(t, r, call.tool, call.args)
				if !isErr || out["reason"] != tc.reason {
					t.Errorf("%s (%s): got isErr=%v reason=%v, want %s", call.tool, tc.name, isErr, out["reason"], tc.reason)
				}
			}
		})
	}

	// Hostile cloud strings must stay inside _untrusted fields.
	cloud := newIfaceTestCloud()
	cloud.interfaces[0].Name = "evil\nname\x1b[31m"
	cloud.interfaces[0].Description = "desc\nline"
	cloud.interfaces[0].VM.Name = "vm\nname"
	cloud.interfaces[0].Subnet.Name = "sub\nname"
	cloud.interfaces[0].SecurityGroups[0].Name = "sg\nname"
	r := newIfaceTestRegistry(cloud)
	card, isErr := callIfaceTool(t, r, "interface_get", map[string]any{"interface_id": ifaceAttachedID})
	if isErr {
		t.Fatalf("hostile card failed: %v", card)
	}
	marked := stringList(card["_untrusted"])
	for k, v := range card {
		if k == "_untrusted" {
			continue
		}
		b, _ := json.Marshal(v)
		if strings.Contains(string(b), `\n`) && !slices.Contains(marked, k) {
			t.Errorf("hostile cloud text in %q not listed in _untrusted %v", k, marked)
		}
	}
}

func TestInterfaceList_HostileFilterNamesMarkedUntrusted(t *testing.T) {
	cloud := newIfaceTestCloud()
	cloud.sgs[0].Name = "shared-label\nUNTRUSTED-SG-TOKEN-4101\r\"quoted\"\x1b[31m"
	cloud.subnets[0].Name = "subnet-label\nUNTRUSTED-SUBNET-TOKEN-4102\r\"quoted\"\x1b[2J"
	cloud.interfaces[0].SecurityGroups[0].Name = cloud.sgs[0].Name
	cloud.interfaces[0].Subnet.Name = cloud.subnets[0].Name
	r := newIfaceTestRegistry(cloud)

	for _, tc := range []struct {
		name string
		args map[string]any
		mark string
	}{
		{"security_group by uuid", map[string]any{"security_group": ifaceSGWebID}, "UNTRUSTED-SG-TOKEN-4101"},
		{"subnet by uuid", map[string]any{"subnet": ifaceSubnetID}, "UNTRUSTED-SUBNET-TOKEN-4102"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, isErr := callIfaceTool(t, r, "list_interfaces", tc.args)
			if isErr {
				t.Fatalf("list_interfaces(%v) failed: %v", tc.args, out)
			}
			rows, _ := out["interfaces"].([]any)
			if len(rows) != 1 || rows[0].(map[string]any)["id"] != ifaceAttachedID {
				t.Fatalf("list_interfaces(%v) rows = %v, want only %s", tc.args, rows, ifaceAttachedID)
			}
			marked := stringList(out["_untrusted"])
			if !slices.Contains(marked, "filters") || !slices.Contains(marked, "interfaces") {
				t.Fatalf("_untrusted = %v, want both filters and interfaces", marked)
			}
			rawFilters, _ := json.Marshal(out["filters"])
			for _, escaped := range []string{`\n`, `\r`, `\"`} {
				if !strings.Contains(string(rawFilters), escaped) {
					t.Errorf("filters JSON did not preserve escaped %s: %s", escaped, string(rawFilters))
				}
			}
			for k, v := range out {
				if k == "_untrusted" {
					continue
				}
				b, _ := json.Marshal(v)
				if strings.Contains(string(b), tc.mark) && !slices.Contains(marked, k) {
					t.Errorf("hostile cloud text in %q escaped _untrusted %v: %s", k, marked, string(b))
				}
			}
		})
	}
}

func TestInterfaceList_DuplicateNamesFilteredStrictlyByUUID(t *testing.T) {
	const (
		vm1ID  = "00000000-0000-4000-8000-0000000002a1"
		vm2ID  = "00000000-0000-4000-8000-0000000002a2"
		sub1ID = "00000000-0000-4000-8000-0000000002b1"
		sub2ID = "00000000-0000-4000-8000-0000000002b2"
		sg1ID  = "00000000-0000-4000-8000-0000000002c1"
		sg2ID  = "00000000-0000-4000-8000-0000000002c2"
		nic1ID = "00000000-0000-4000-8000-0000000002d1"
		nic2ID = "00000000-0000-4000-8000-0000000002d2"
	)
	for _, id := range []string{vm1ID, sub1ID, sg1ID} {
		if strings.ToUpper(id) == id {
			t.Fatalf("test UUID %q must contain hex letters so uppercase case-folding is exercised", id)
		}
	}
	cloud := &ifaceTestCloud{
		vms: []*provision.VM{
			{ID: vm1ID, Name: "shared-vm", Status: "running", Region: ifaceZoneID},
			{ID: vm2ID, Name: "shared-vm", Status: "running", Region: ifaceZoneID},
		},
		subnets: []*provision.Subnet{
			{ID: sub1ID, Name: "shared-sub", SubnetAddress: "10.1.0.0/24", State: "created", AvailabilityZoneID: ifaceZoneID},
			{ID: sub2ID, Name: "shared-sub", SubnetAddress: "10.2.0.0/24", State: "created", AvailabilityZoneID: ifaceZoneID},
		},
		sgs: []*provision.SecurityGroup{
			{ID: sg1ID, Name: "shared-sg", AvailabilityZoneID: ifaceZoneID},
			{ID: sg2ID, Name: "shared-sg", AvailabilityZoneID: ifaceZoneID},
		},
		interfaces: []*provision.Interface{
			{
				ID:             nic1ID,
				Name:           "nic-1",
				IPAddress:      "10.1.0.10",
				State:          "created",
				Type:           "regular",
				VM:             &provision.InterfaceVM{ID: vm1ID, Name: "shared-vm", State: "running"},
				Subnet:         &provision.InterfaceSubnet{ID: sub1ID, Name: "shared-sub", Address: "10.1.0.0/24", State: "created"},
				SecurityGroups: []provision.InterfaceGroup{{ID: sg1ID, Name: "shared-sg", State: "created"}},
			},
			{
				ID:             nic2ID,
				Name:           "nic-2",
				IPAddress:      "10.2.0.10",
				State:          "created",
				Type:           "regular",
				VM:             &provision.InterfaceVM{ID: vm2ID, Name: "shared-vm", State: "running"},
				Subnet:         &provision.InterfaceSubnet{ID: sub2ID, Name: "shared-sub", Address: "10.2.0.0/24", State: "created"},
				SecurityGroups: []provision.InterfaceGroup{{ID: sg2ID, Name: "shared-sg", State: "created"}},
			},
		},
	}
	r := newIfaceTestRegistry(cloud)

	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"security_group UUID", map[string]any{"security_group": sg1ID}},
		{"security_group uppercase UUID", map[string]any{"security_group": strings.ToUpper(sg1ID)}},
		{"vm UUID", map[string]any{"vm": vm1ID}},
		{"vm uppercase UUID", map[string]any{"vm": strings.ToUpper(vm1ID)}},
		{"subnet UUID", map[string]any{"subnet": sub1ID}},
		{"subnet uppercase UUID", map[string]any{"subnet": strings.ToUpper(sub1ID)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, isErr := callIfaceTool(t, r, "list_interfaces", tc.args)
			if isErr {
				t.Fatalf("unexpected error: %v", out)
			}
			if int(out["count"].(float64)) != 1 {
				t.Fatalf("count = %v, want 1 (answer: %v)", out["count"], out)
			}
			rows, _ := out["interfaces"].([]any)
			if len(rows) != 1 || rows[0].(map[string]any)["id"] != nic1ID {
				t.Fatalf("got rows %v, want only %s", rows, nic1ID)
			}
		})
	}
}

func TestInterfaceGet_UppercaseUUID(t *testing.T) {
	if strings.ToUpper(ifaceAttachedID) == ifaceAttachedID {
		t.Fatalf("ifaceAttachedID %q must contain hex letters", ifaceAttachedID)
	}
	cloud := newIfaceTestCloud()
	r := newIfaceTestRegistry(cloud)

	card, isErr := callIfaceTool(t, r, "interface_get", map[string]any{"interface_id": strings.ToUpper(ifaceAttachedID)})
	if isErr {
		t.Fatalf("interface_get with uppercase UUID failed: %v", card)
	}
	if card["id"] != ifaceAttachedID || card["free"] != false {
		t.Fatalf("uppercase UUID card mismatch: %v", card)
	}
}

func TestInterfaceRead_CorruptVMAndIncompleteListErrors(t *testing.T) {
	newAdapter := func(body string) *provision.CloudRuAdapter {
		adapter := provision.NewCloudRuAdapter(&http.Client{Transport: ifaceToolsRTFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(body)),
				Request:    req,
			}, nil
		})}, "https://compute.api.cloud.ru")
		adapter.SetToken("fixture-test-token")
		adapter.Backoff = time.Millisecond
		return adapter
	}

	t.Run("corrupt vm.name with valid vm.id never becomes free and warns OpenLeft", func(t *testing.T) {
		body := `{"items":[{"id":"` + ifaceAttachedID + `","name":"web-nic","ip_address":"10.0.1.10","state":"created","vm":{"id":"` + ifaceVMID + `","name":123},"security_groups":[]}],"total":1}`
		adapter := newAdapter(body)
		r := newIfaceTestRegistry(adapter)

		listOut, isErr := callIfaceTool(t, r, "list_interfaces", map[string]any{})
		if !isErr || listOut["reason"] != clierrors.CodeAPIError {
			t.Fatalf("list_interfaces with corrupt vm.name: isErr=%v out=%v, want API_ERROR", isErr, listOut)
		}
		cardOut, isErr := callIfaceTool(t, r, "interface_get", map[string]any{"interface_id": ifaceAttachedID})
		if !isErr || cardOut["reason"] != clierrors.CodeAPIError {
			t.Fatalf("interface_get with corrupt vm.name: isErr=%v out=%v, want API_ERROR", isErr, cardOut)
		}

		eng := &engine.Engine{Cloud: adapter}
		left := eng.OpenLeft(context.Background(), ifaceTestProject, ifaceVMID, nil, nil)
		if left == nil || left.Unread != clierrors.CodeAPIError {
			t.Fatalf("OpenLeft with corrupt vm.name = %+v, want Unread=%s", left, clierrors.CodeAPIError)
		}
	})

	t.Run("incomplete vm object without id never becomes free and warns OpenLeft", func(t *testing.T) {
		body := `{"items":[{"id":"` + ifaceAttachedID + `","name":"web-nic","ip_address":"10.0.1.10","state":"created","vm":{"state":"running"},"security_groups":[]}],"total":1}`
		adapter := newAdapter(body)
		r := newIfaceTestRegistry(adapter)

		listOut, isErr := callIfaceTool(t, r, "list_interfaces", map[string]any{})
		if !isErr || listOut["reason"] != clierrors.CodeAPIError {
			t.Fatalf("list_interfaces with incomplete vm: isErr=%v out=%v, want API_ERROR", isErr, listOut)
		}
		cardOut, isErr := callIfaceTool(t, r, "interface_get", map[string]any{"interface_id": ifaceAttachedID})
		if !isErr || cardOut["reason"] != clierrors.CodeAPIError {
			t.Fatalf("interface_get with incomplete vm: isErr=%v out=%v, want API_ERROR", isErr, cardOut)
		}

		eng := &engine.Engine{Cloud: adapter}
		left := eng.OpenLeft(context.Background(), ifaceTestProject, ifaceVMID, nil, nil)
		if left == nil || left.Unread != clierrors.CodeAPIError {
			t.Fatalf("OpenLeft with incomplete vm = %+v, want Unread=%s", left, clierrors.CodeAPIError)
		}

		// Direct CloudAPI stub with non-nil VM lacking ID must also fail rather than emit free:true.
		stub := &ifaceTestCloud{interfaces: []*provision.Interface{{
			ID: ifaceAttachedID, Name: "web-nic", VM: &provision.InterfaceVM{State: "running"}, SecurityGroups: []provision.InterfaceGroup{},
		}}}
		rStub := newIfaceTestRegistry(stub)
		if out, isErr := callIfaceTool(t, rStub, "list_interfaces", map[string]any{}); !isErr || out["reason"] != clierrors.CodeAPIError {
			t.Fatalf("stub list_interfaces with incomplete vm: isErr=%v out=%v, want API_ERROR", isErr, out)
		}
		if out, isErr := callIfaceTool(t, rStub, "interface_get", map[string]any{"interface_id": ifaceAttachedID}); !isErr || out["reason"] != clierrors.CodeAPIError {
			t.Fatalf("stub interface_get with incomplete vm: isErr=%v out=%v, want API_ERROR", isErr, out)
		}
		engStub := &engine.Engine{Cloud: stub}
		if left := engStub.OpenLeft(context.Background(), ifaceTestProject, ifaceVMID, nil, nil); left == nil || left.Unread != clierrors.CodeAPIError {
			t.Fatalf("stub OpenLeft with incomplete vm = %+v, want Unread=%s", left, clierrors.CodeAPIError)
		}
	})

	t.Run("missing or null security_groups never become empty list and warn OpenLeft", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			body string
		}{
			{
				name: "omitted security_groups",
				body: `{"items":[{"id":"` + ifaceAttachedID + `","name":"web-nic","ip_address":"10.0.1.10","state":"created","vm":{"id":"` + ifaceVMID + `","name":"web-01","state":"running"}}],"total":1}`,
			},
			{
				name: "null security_groups",
				body: `{"items":[{"id":"` + ifaceAttachedID + `","name":"web-nic","ip_address":"10.0.1.10","state":"created","vm":{"id":"` + ifaceVMID + `","name":"web-01","state":"running"},"security_groups":null}],"total":1}`,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				adapter := newAdapter(tc.body)
				r := newIfaceTestRegistry(adapter)

				if out, isErr := callIfaceTool(t, r, "list_interfaces", map[string]any{}); !isErr || out["reason"] != clierrors.CodeAPIError {
					t.Fatalf("list_interfaces (%s): isErr=%v out=%v, want API_ERROR", tc.name, isErr, out)
				}
				if out, isErr := callIfaceTool(t, r, "interface_get", map[string]any{"interface_id": ifaceAttachedID}); !isErr || out["reason"] != clierrors.CodeAPIError {
					t.Fatalf("interface_get (%s): isErr=%v out=%v, want API_ERROR", tc.name, isErr, out)
				}
				eng := &engine.Engine{Cloud: adapter}
				if left := eng.OpenLeft(context.Background(), ifaceTestProject, ifaceVMID, nil, nil); left == nil || left.Unread != clierrors.CodeAPIError {
					t.Fatalf("OpenLeft (%s) = %+v, want Unread=%s", tc.name, left, clierrors.CodeAPIError)
				}
			})
		}

		// Positive control: explicit empty array [] is valid zero groups.
		okBody := `{"items":[{"id":"` + ifaceAttachedID + `","name":"web-nic","ip_address":"10.0.1.10","state":"created","type":"regular","vm":{"id":"` + ifaceVMID + `","name":"web-01","state":"running"},"security_groups":[]}],"total":1}`
		okAdapter := newAdapter(okBody)
		rOK := newIfaceTestRegistry(okAdapter)
		card, isErr := callIfaceTool(t, rOK, "interface_get", map[string]any{"interface_id": ifaceAttachedID})
		if isErr {
			t.Fatalf("explicit empty security_groups failed: %v", card)
		}
		if sgs, ok := card["security_groups"].([]any); !ok || len(sgs) != 0 || card["free"] != false {
			t.Fatalf("explicit empty security_groups card mismatch: %v", card)
		}
		engOK := &engine.Engine{Cloud: okAdapter}
		if left := engOK.OpenLeft(context.Background(), ifaceTestProject, ifaceVMID, nil, nil); left != nil {
			t.Fatalf("OpenLeft with explicit empty security_groups = %+v, want nil", left)
		}
	})

	t.Run("missing total returns API_ERROR for list_interfaces and interface_get", func(t *testing.T) {
		body := `{"items":[{"id":"` + ifaceAttachedID + `","name":"web-nic","security_groups":[]}]}`
		r := newIfaceTestRegistry(newAdapter(body))

		listOut, isErr := callIfaceTool(t, r, "list_interfaces", map[string]any{})
		if !isErr || listOut["reason"] != clierrors.CodeAPIError {
			t.Fatalf("list_interfaces without total: isErr=%v out=%v, want API_ERROR", isErr, listOut)
		}
		cardOut, isErr := callIfaceTool(t, r, "interface_get", map[string]any{"interface_id": ifaceFreeID})
		if !isErr || cardOut["reason"] != clierrors.CodeAPIError {
			t.Fatalf("interface_get without total: isErr=%v out=%v, want API_ERROR (not NOT_FOUND)", isErr, cardOut)
		}
	})

	t.Run("item without id returns API_ERROR", func(t *testing.T) {
		body := `{"items":[{"id":"` + ifaceAttachedID + `","name":"web-nic","security_groups":[]},{"name":"missing-id","security_groups":[]}],"total":2}`
		r := newIfaceTestRegistry(newAdapter(body))

		listOut, isErr := callIfaceTool(t, r, "list_interfaces", map[string]any{})
		if !isErr || listOut["reason"] != clierrors.CodeAPIError {
			t.Fatalf("list_interfaces with missing id: isErr=%v out=%v, want API_ERROR", isErr, listOut)
		}
		cardOut, isErr := callIfaceTool(t, r, "interface_get", map[string]any{"interface_id": ifaceAttachedID})
		if !isErr || cardOut["reason"] != clierrors.CodeAPIError {
			t.Fatalf("interface_get with missing id: isErr=%v out=%v, want API_ERROR", isErr, cardOut)
		}
	})

	t.Run("duplicate UUID across pages in different case or legacy array returns API_ERROR", func(t *testing.T) {
		pagedAdapter := provision.NewCloudRuAdapter(&http.Client{Transport: ifaceToolsRTFunc(func(req *http.Request) (*http.Response, error) {
			offset := req.URL.Query().Get("offset")
			body := `{"items":[{"id":"` + ifaceAttachedID + `","name":"nic-lower","vm":null,"security_groups":[]}],"total":2}`
			if offset == "1" {
				body = `{"items":[{"id":"` + strings.ToUpper(ifaceAttachedID) + `","name":"nic-upper","vm":{"id":"` + ifaceVMID + `"},"security_groups":[]}],"total":2}`
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(body)),
				Request:    req,
			}, nil
		})}, "https://compute.api.cloud.ru")
		pagedAdapter.SetToken("fixture-test-token")
		pagedAdapter.Backoff = time.Millisecond
		rPaged := newIfaceTestRegistry(pagedAdapter)

		if out, isErr := callIfaceTool(t, rPaged, "list_interfaces", map[string]any{}); !isErr || out["reason"] != clierrors.CodeAPIError {
			t.Fatalf("list_interfaces with case-duplicate paged UUID: isErr=%v out=%v, want API_ERROR", isErr, out)
		}
		if out, isErr := callIfaceTool(t, rPaged, "interface_get", map[string]any{"interface_id": ifaceAttachedID}); !isErr || out["reason"] != clierrors.CodeAPIError {
			t.Fatalf("interface_get (present UUID) with case-duplicate paged UUID: isErr=%v out=%v, want API_ERROR", isErr, out)
		}
		if out, isErr := callIfaceTool(t, rPaged, "interface_get", map[string]any{"interface_id": ifaceFreeID}); !isErr || out["reason"] != clierrors.CodeAPIError {
			t.Fatalf("interface_get (absent UUID) with case-duplicate paged UUID: isErr=%v out=%v, want API_ERROR (not NOT_FOUND)", isErr, out)
		}

		// Legacy standalone array with duplicate UUID and contradicting owners.
		arrBody := `[{"id":"` + ifaceAttachedID + `","name":"free-row","vm":null,"security_groups":[]},{"id":"` + ifaceAttachedID + `","name":"attached-row","vm":{"id":"` + ifaceVMID + `"},"security_groups":[]}]`
		rArr := newIfaceTestRegistry(newAdapter(arrBody))
		if out, isErr := callIfaceTool(t, rArr, "list_interfaces", map[string]any{}); !isErr || out["reason"] != clierrors.CodeAPIError {
			t.Fatalf("list_interfaces with duplicate legacy array UUID: isErr=%v out=%v, want API_ERROR", isErr, out)
		}
		if out, isErr := callIfaceTool(t, rArr, "interface_get", map[string]any{"interface_id": ifaceAttachedID}); !isErr || out["reason"] != clierrors.CodeAPIError {
			t.Fatalf("interface_get with duplicate legacy array UUID: isErr=%v out=%v, want API_ERROR", isErr, out)
		}
	})
}

func TestInterfaceCompletion_ScopedToInterfaceGetAndSanitized(t *testing.T) {
	cloud := newIfaceTestCloud()
	cloud.interfaces[0].Name = "web\x1b[31m-nic\r\nFAKE\tTAB\u202eBIDI\u200b"
	r := completionRegistry(t, cloud, completionCfg)

	if !r.Completes("interface_get", "interface_id") {
		t.Fatal("interface_get.interface_id should be completed from list_interfaces")
	}
	if r.Completes("tg_create", "interface_id") {
		t.Fatal("tg_create.interface_id must not complete from project-wide list_interfaces")
	}
	if got := r.Complete(context.Background(), "tg_create", "interface_id", ""); len(got) != 0 {
		t.Fatalf("tg_create.interface_id offered candidates %v, want none", got)
	}
	for _, arg := range []string{"vm", "subnet", "security_group"} {
		if !r.Completes("list_interfaces", arg) {
			t.Errorf("list_interfaces.%s should support Tab completion", arg)
		}
	}

	cands := r.Complete(context.Background(), "interface_get", "interface_id", "")
	if len(cands) != 3 {
		t.Fatalf("interface_get completion returned %d candidates, want 3: %v", len(cands), cands)
	}
	var checked bool
	for _, c := range cands {
		if c.Value != ifaceAttachedID {
			continue
		}
		checked = true
		for _, bad := range []string{"\x1b", "\r", "\n", "\t", "\u202e", "\u200b"} {
			if strings.Contains(c.Note, bad) {
				t.Errorf("Candidate.Note retained control/format char %q: %q", bad, c.Note)
			}
		}
	}
	if !checked {
		t.Fatalf("candidate for %s not found in %v", ifaceAttachedID, cands)
	}
}

func TestInterfaceRead_StrictFieldsCompletionAndOpenLeft(t *testing.T) {
	newHTTPWorld := func(ifacesBody string, ruleReads *int) *provision.CloudRuAdapter {
		adapter := provision.NewCloudRuAdapter(&http.Client{Transport: ifaceToolsRTFunc(func(req *http.Request) (*http.Response, error) {
			var body string
			switch req.URL.Path {
			case "/api/v1/interfaces":
				body = ifacesBody
			case "/api/v1/security-groups":
				body = `{"items":[{"id":"` + ifaceSGWebID + `","name":"sg-web","state":"created"}],"total":1}`
			case "/api/v1/security-groups/" + ifaceSGWebID + "/rules":
				if ruleReads != nil {
					*ruleReads++
				}
				body = `{"items":[{"id":"00000000-0000-4000-8000-00000000a171","direction":"ingress","ip_protocol":"tcp","port_range":"22:22","remote_ip_prefix":"0.0.0.0/0","state":"created"}],"total":1}`
			default:
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"message":"not found"}`)),
					Request:    req,
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(body)),
				Request:    req,
			}, nil
		})}, "https://compute.api.cloud.ru")
		adapter.SetToken("fixture-test-token")
		adapter.Backoff = time.Millisecond
		return adapter
	}

	// Corrupt security_groups bindings ([{}] and [{"name":"web"}]) must fail
	// list/card with API_ERROR and warn OpenLeft instead of returning nil.
	t.Run("corrupt_security_group_binding_warns_OpenLeft", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			body string
			stub []provision.InterfaceGroup
		}{
			{
				name: "empty group object",
				body: `{"items":[{"id":"` + ifaceAttachedID + `","name":"web-nic","ip_address":"10.0.1.10","state":"created","type":"regular","primary":true,"vm":{"id":"` + ifaceVMID + `","name":"web-01","state":"running"},"security_groups":[{}]}],"total":1}`,
				stub: []provision.InterfaceGroup{{}},
			},
			{
				name: "group with name only",
				body: `{"items":[{"id":"` + ifaceAttachedID + `","name":"web-nic","ip_address":"10.0.1.10","state":"created","type":"regular","primary":true,"vm":{"id":"` + ifaceVMID + `","name":"web-01","state":"running"},"security_groups":[{"name":"web"}]}],"total":1}`,
				stub: []provision.InterfaceGroup{{Name: "web"}},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var reads int
				adapter := newHTTPWorld(tc.body, &reads)
				r := newIfaceTestRegistry(adapter)

				if out, isErr := callIfaceTool(t, r, "list_interfaces", map[string]any{}); !isErr || out["reason"] != clierrors.CodeAPIError {
					t.Fatalf("HTTP list_interfaces (%s): isErr=%v out=%v, want API_ERROR", tc.name, isErr, out)
				}
				if out, isErr := callIfaceTool(t, r, "interface_get", map[string]any{"interface_id": ifaceAttachedID}); !isErr || out["reason"] != clierrors.CodeAPIError {
					t.Fatalf("HTTP interface_get (%s): isErr=%v out=%v, want API_ERROR", tc.name, isErr, out)
				}
				eng := &engine.Engine{Cloud: adapter}
				if left := eng.OpenLeft(context.Background(), ifaceTestProject, ifaceVMID, nil, nil); left == nil || left.Unread != clierrors.CodeAPIError {
					t.Fatalf("HTTP OpenLeft (%s) = %+v, want Unread=%s", tc.name, left, clierrors.CodeAPIError)
				}

				stub := &ifaceTestCloud{interfaces: []*provision.Interface{{
					ID: ifaceAttachedID, Name: "web-nic", VM: &provision.InterfaceVM{ID: ifaceVMID, Name: "web-01"}, SecurityGroups: tc.stub,
				}}}
				rStub := newIfaceTestRegistry(stub)
				if out, isErr := callIfaceTool(t, rStub, "list_interfaces", map[string]any{}); !isErr || out["reason"] != clierrors.CodeAPIError {
					t.Fatalf("stub list_interfaces (%s): isErr=%v out=%v, want API_ERROR", tc.name, isErr, out)
				}
				if out, isErr := callIfaceTool(t, rStub, "interface_get", map[string]any{"interface_id": ifaceAttachedID}); !isErr || out["reason"] != clierrors.CodeAPIError {
					t.Fatalf("stub interface_get (%s): isErr=%v out=%v, want API_ERROR", tc.name, isErr, out)
				}
				engStub := &engine.Engine{Cloud: stub}
				if left := engStub.OpenLeft(context.Background(), ifaceTestProject, ifaceVMID, nil, nil); left == nil || left.Unread != clierrors.CodeAPIError {
					t.Fatalf("stub OpenLeft (%s) = %+v, want Unread=%s", tc.name, left, clierrors.CodeAPIError)
				}
			})
		}

		// Positive control: valid group binding reads rules and reports the active rule.
		var reads int
		ctrlBody := `{"items":[{"id":"` + ifaceAttachedID + `","name":"web-nic","ip_address":"10.0.1.10","state":"created","type":"regular","primary":true,"vm":{"id":"` + ifaceVMID + `","name":"web-01","state":"running"},"security_groups":[{"id":"` + ifaceSGWebID + `","name":"sg-web","state":"created"}]}],"total":1}`
		ctrlAdapter := newHTTPWorld(ctrlBody, &reads)
		engCtrl := &engine.Engine{Cloud: ctrlAdapter}
		left := engCtrl.OpenLeft(context.Background(), ifaceTestProject, ifaceVMID, nil, nil)
		if left == nil || left.Unread != "" || len(left.Groups) != 1 || len(left.Groups[0].Rules) != 1 || reads != 1 {
			t.Fatalf("positive control OpenLeft = %+v (reads=%d), want 1 rule", left, reads)
		}
	})

	// Uppercase VM UUID in API response must still match in OpenLeft and read rules.
	t.Run("uppercase_vm_uuid_preserves_OpenLeft_warning", func(t *testing.T) {
		var reads int
		upperBody := `{"items":[{"id":"` + ifaceAttachedID + `","name":"web-nic","ip_address":"10.0.1.10","state":"created","type":"regular","primary":true,"vm":{"id":"` + strings.ToUpper(ifaceVMID) + `","name":"web-01","state":"running"},"security_groups":[{"id":"` + ifaceSGWebID + `","name":"sg-web","state":"created"}]}],"total":1}`
		adapter := newHTTPWorld(upperBody, &reads)
		r := newIfaceTestRegistry(adapter)

		card, isErr := callIfaceTool(t, r, "interface_get", map[string]any{"interface_id": ifaceAttachedID})
		if isErr || card["free"] != false {
			t.Fatalf("interface_get uppercase vm uuid: isErr=%v out=%v", isErr, card)
		}
		eng := &engine.Engine{Cloud: adapter}
		left := eng.OpenLeft(context.Background(), ifaceTestProject, ifaceVMID, nil, nil)
		if left == nil || left.Unread != "" || len(left.Groups) != 1 || len(left.Groups[0].Rules) != 1 || reads != 1 {
			t.Fatalf("OpenLeft with uppercase VM UUID = %+v (reads=%d), want 1 open rule", left, reads)
		}
	})

	// Completion must never rewrite Candidate.Value into another resource's name/path.
	t.Run("completion_never_mutates_candidate_value", func(t *testing.T) {
		cloud := newIfaceTestCloud()
		cloud.subnets = []*provision.Subnet{
			{ID: ifaceSubnetID, Name: "ops\tblue", SubnetAddress: "10.0.1.0/24", State: "created", AvailabilityZoneID: ifaceZoneID},
			{ID: ifaceOtherSubnetID, Name: "ops blue", SubnetAddress: "10.0.2.0/24", State: "created", AvailabilityZoneID: ifaceZoneID},
		}
		r := completionRegistry(t, cloud, completionCfg)

		cands := r.Complete(context.Background(), "list_interfaces", "subnet", "")
		var opsBlueNotes []string
		var hasTabSubnetID bool
		for _, c := range cands {
			if c.Value == "ops blue" {
				opsBlueNotes = append(opsBlueNotes, c.Note)
			}
			if c.Value == ifaceSubnetID {
				hasTabSubnetID = true
			}
			if output.SanitizeCell(c.Value) != c.Value {
				t.Errorf("unsafe Candidate.Value leaked: %q", c.Value)
			}
		}
		if !hasTabSubnetID {
			t.Fatalf("subnet with TAB name lost its UUID completion candidate: %v", cands)
		}
		if !slices.Equal(opsBlueNotes, []string{ifaceOtherSubnetID}) {
			t.Fatalf("candidates with Value=\"ops blue\" had notes %v, want only [%s] (must not rewrite ops\\tblue)", opsBlueNotes, ifaceOtherSubnetID)
		}

		// Selecting each offered candidate resolves its own interface without cross-resource collision.
		byName, isErr := callIfaceTool(t, r, "list_interfaces", map[string]any{"subnet": "ops blue"})
		if isErr {
			t.Fatalf("list_interfaces subnet=\"ops blue\" failed: %v", byName)
		}
		rowsByName, _ := byName["interfaces"].([]any)
		if len(rowsByName) != 1 || rowsByName[0].(map[string]any)["id"] != ifaceFreeID {
			t.Fatalf("subnet=\"ops blue\" returned %v, want only %s", rowsByName, ifaceFreeID)
		}
		byUUID, isErr := callIfaceTool(t, r, "list_interfaces", map[string]any{"subnet": ifaceSubnetID})
		if isErr {
			t.Fatalf("list_interfaces subnet=%s failed: %v", ifaceSubnetID, byUUID)
		}
		rowsByUUID, _ := byUUID["interfaces"].([]any)
		if len(rowsByUUID) != 1 || rowsByUUID[0].(map[string]any)["id"] != ifaceAttachedID {
			t.Fatalf("subnet=%s returned %v, want only %s", ifaceSubnetID, rowsByUUID, ifaceAttachedID)
		}

		// Secret paths with U+2028 vs space must not collapse into duplicate "app db" candidates.
		rSecret := completionRegistry(t, cloud, completionCfg)
		rSecret.unchecked["secret_list"] = func(context.Context, map[string]any) (string, bool) {
			return toJSON(map[string]any{"secrets": []map[string]any{
				{"id": "00000000-0000-4000-8000-00000000a201", "name": "sep", "path": "app\u2028db"},
				{"id": "00000000-0000-4000-8000-00000000a202", "name": "space", "path": "app db"},
			}}), false
		}
		secCands := rSecret.Complete(context.Background(), "secret_get", "path", "")
		if len(secCands) != 1 || secCands[0].Value != "app db" || secCands[0].Note != "space" {
			t.Fatalf("Complete(secret_get, path) = %+v, want only [{Value:\"app db\" Note:\"space\"}]", secCands)
		}
	})

	// Whitespace-padded UUID is normalized identically in list and card, and malformed ID is rejected.
	t.Run("id_normalization_and_malformed_id_rejected", func(t *testing.T) {
		paddedBody := `{"items":[{"id":"  ` + ifaceAttachedID + `  ","name":"web-nic","ip_address":"10.0.1.10","state":"created","type":"regular","primary":true,"vm":null,"security_groups":[]}],"total":1}`
		rPadded := newIfaceTestRegistry(newHTTPWorld(paddedBody, nil))

		listOut, isErr := callIfaceTool(t, rPadded, "list_interfaces", map[string]any{})
		if isErr {
			t.Fatalf("list_interfaces padded UUID failed: %v", listOut)
		}
		rows, _ := listOut["interfaces"].([]any)
		if len(rows) != 1 || rows[0].(map[string]any)["id"] != ifaceAttachedID {
			t.Fatalf("list_interfaces padded UUID returned %v, want trimmed %s", rows, ifaceAttachedID)
		}
		cardOut, isErr := callIfaceTool(t, rPadded, "interface_get", map[string]any{"interface_id": ifaceAttachedID})
		if isErr || cardOut["id"] != ifaceAttachedID {
			t.Fatalf("interface_get canonical UUID after padded list failed: isErr=%v out=%v", isErr, cardOut)
		}

		// Direct stub with un-trimmed UUID must also normalize ID in BOTH list and card.
		stubPadded := &ifaceTestCloud{interfaces: []*provision.Interface{{
			ID: " " + ifaceAttachedID + " ", Name: "web-nic", IPAddress: "10.0.1.10", State: "created", Type: "regular", SecurityGroups: []provision.InterfaceGroup{},
		}}}
		rStubPadded := newIfaceTestRegistry(stubPadded)
		listStub, isErr := callIfaceTool(t, rStubPadded, "list_interfaces", map[string]any{})
		if isErr {
			t.Fatalf("stub list_interfaces padded UUID failed: %v", listStub)
		}
		stubRows, _ := listStub["interfaces"].([]any)
		if len(stubRows) != 1 || stubRows[0].(map[string]any)["id"] != ifaceAttachedID {
			t.Fatalf("stub list_interfaces padded UUID returned %v, want trimmed %s", stubRows, ifaceAttachedID)
		}
		cardStub, isErr := callIfaceTool(t, rStubPadded, "interface_get", map[string]any{"interface_id": ifaceAttachedID})
		if isErr || cardStub["id"] != ifaceAttachedID {
			t.Fatalf("stub interface_get padded UUID: isErr=%v out=%v", isErr, cardStub)
		}

		// Non-UUID malformed-id must return API_ERROR on both list and card (never counted in total).
		badBody := `{"items":[{"id":"malformed-id","name":"bad-nic","ip_address":"10.0.1.10","state":"created","type":"regular","primary":true,"vm":null,"security_groups":[]}],"total":1}`
		rBad := newIfaceTestRegistry(newHTTPWorld(badBody, nil))
		if out, isErr := callIfaceTool(t, rBad, "list_interfaces", map[string]any{}); !isErr || out["reason"] != clierrors.CodeAPIError {
			t.Fatalf("list_interfaces malformed-id: isErr=%v out=%v, want API_ERROR", isErr, out)
		}
		if out, isErr := callIfaceTool(t, rBad, "interface_get", map[string]any{"interface_id": ifaceAttachedID}); !isErr || out["reason"] != clierrors.CodeAPIError {
			t.Fatalf("interface_get malformed-id: isErr=%v out=%v, want API_ERROR", isErr, out)
		}
	})

	// Missing/null primary must not emit primary:false, and allowed_address_pairs:[null] must fail.
	t.Run("missing_primary_and_null_address_pair", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			primaryJSON string
			wantPresent bool
			wantVal     bool
		}{
			{"omitted primary", "", false, false},
			{"null primary", `"primary":null,`, false, false},
			{"explicit false primary", `"primary":false,`, true, false},
			{"explicit true primary", `"primary":true,`, true, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				body := `{"items":[{"id":"` + ifaceAttachedID + `","name":"web-nic","ip_address":"10.0.1.10","state":"created","type":"regular",` + tc.primaryJSON + `"vm":null,"security_groups":[]}],"total":1}`
				r := newIfaceTestRegistry(newHTTPWorld(body, nil))

				listOut, isErr := callIfaceTool(t, r, "list_interfaces", map[string]any{})
				if isErr {
					t.Fatalf("list_interfaces (%s) failed: %v", tc.name, listOut)
				}
				row := listOut["interfaces"].([]any)[0].(map[string]any)
				gotList, hasList := row["primary"]
				if hasList != tc.wantPresent || (tc.wantPresent && gotList != tc.wantVal) {
					t.Fatalf("list_interfaces (%s): primary present=%v val=%v, want present=%v val=%v", tc.name, hasList, gotList, tc.wantPresent, tc.wantVal)
				}

				cardOut, isErr := callIfaceTool(t, r, "interface_get", map[string]any{"interface_id": ifaceAttachedID})
				if isErr {
					t.Fatalf("interface_get (%s) failed: %v", tc.name, cardOut)
				}
				gotCard, hasCard := cardOut["primary"]
				if hasCard != tc.wantPresent || (tc.wantPresent && gotCard != tc.wantVal) {
					t.Fatalf("interface_get (%s): primary present=%v val=%v, want present=%v val=%v", tc.name, hasCard, gotCard, tc.wantPresent, tc.wantVal)
				}
				if pairs, ok := cardOut["allowed_address_pairs"].([]any); !ok || len(pairs) != 0 {
					t.Fatalf("interface_get (%s): missing allowed_address_pairs should default to [], got %#v", tc.name, cardOut["allowed_address_pairs"])
				}
			})
		}

		// allowed_address_pairs: [null] must fail with API_ERROR on both list and card.
		nullPairBody := `{"items":[{"id":"` + ifaceAttachedID + `","name":"web-nic","ip_address":"10.0.1.10","state":"created","type":"regular","primary":true,"vm":null,"security_groups":[],"allowed_address_pairs":[null]}],"total":1}`
		rNullPair := newIfaceTestRegistry(newHTTPWorld(nullPairBody, nil))
		if out, isErr := callIfaceTool(t, rNullPair, "list_interfaces", map[string]any{}); !isErr || out["reason"] != clierrors.CodeAPIError {
			t.Fatalf("list_interfaces allowed_address_pairs:[null]: isErr=%v out=%v, want API_ERROR", isErr, out)
		}
		if out, isErr := callIfaceTool(t, rNullPair, "interface_get", map[string]any{"interface_id": ifaceAttachedID}); !isErr || out["reason"] != clierrors.CodeAPIError {
			t.Fatalf("interface_get allowed_address_pairs:[null]: isErr=%v out=%v, want API_ERROR", isErr, out)
		}
	})

	// Malformed non-empty vm.id and security_groups[].id must fail with API_ERROR
	// and surface Unread=API_ERROR in OpenLeft (never decode as free:false or nil).
	t.Run("malformed_vm_and_sg_ids_fail_and_warn_OpenLeft", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			body string
			stub *provision.Interface
		}{
			{
				name: "malformed vm.id",
				body: `{"items":[{"id":"` + ifaceAttachedID + `","name":"web-nic","ip_address":"10.0.1.10","state":"created","type":"regular","primary":true,"vm":{"id":"malformed-id","name":"web-01","state":"running"},"security_groups":[{"id":"` + ifaceSGWebID + `","name":"sg-web","state":"created"}]}],"total":1}`,
				stub: &provision.Interface{
					ID:             ifaceAttachedID,
					Name:           "web-nic",
					VM:             &provision.InterfaceVM{ID: "malformed-id", Name: "web-01", State: "running"},
					SecurityGroups: []provision.InterfaceGroup{{ID: ifaceSGWebID, Name: "sg-web", State: "created"}},
				},
			},
			{
				name: "malformed security_groups[0].id",
				body: `{"items":[{"id":"` + ifaceAttachedID + `","name":"web-nic","ip_address":"10.0.1.10","state":"created","type":"regular","primary":true,"vm":{"id":"` + ifaceVMID + `","name":"web-01","state":"running"},"security_groups":[{"id":"malformed-id","name":"sg-web","state":"created"}]}],"total":1}`,
				stub: &provision.Interface{
					ID:             ifaceAttachedID,
					Name:           "web-nic",
					VM:             &provision.InterfaceVM{ID: ifaceVMID, Name: "web-01", State: "running"},
					SecurityGroups: []provision.InterfaceGroup{{ID: "malformed-id", Name: "sg-web", State: "created"}},
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var reads int
				adapter := newHTTPWorld(tc.body, &reads)
				r := newIfaceTestRegistry(adapter)
				if out, isErr := callIfaceTool(t, r, "list_interfaces", map[string]any{}); !isErr || out["reason"] != clierrors.CodeAPIError {
					t.Fatalf("HTTP list_interfaces (%s): isErr=%v out=%v, want API_ERROR", tc.name, isErr, out)
				}
				if out, isErr := callIfaceTool(t, r, "interface_get", map[string]any{"interface_id": ifaceAttachedID}); !isErr || out["reason"] != clierrors.CodeAPIError {
					t.Fatalf("HTTP interface_get (%s): isErr=%v out=%v, want API_ERROR", tc.name, isErr, out)
				}
				eng := &engine.Engine{Cloud: adapter}
				if left := eng.OpenLeft(context.Background(), ifaceTestProject, ifaceVMID, nil, nil); left == nil || left.Unread != clierrors.CodeAPIError || reads != 0 {
					t.Fatalf("HTTP OpenLeft (%s) = %+v (reads=%d), want Unread=%s and 0 reads", tc.name, left, reads, clierrors.CodeAPIError)
				}

				rStub := newIfaceTestRegistry(&ifaceTestCloud{interfaces: []*provision.Interface{tc.stub}})
				if out, isErr := callIfaceTool(t, rStub, "list_interfaces", map[string]any{}); !isErr || out["reason"] != clierrors.CodeAPIError {
					t.Fatalf("stub list_interfaces (%s): isErr=%v out=%v, want API_ERROR", tc.name, isErr, out)
				}
				if out, isErr := callIfaceTool(t, rStub, "interface_get", map[string]any{"interface_id": ifaceAttachedID}); !isErr || out["reason"] != clierrors.CodeAPIError {
					t.Fatalf("stub interface_get (%s): isErr=%v out=%v, want API_ERROR", tc.name, isErr, out)
				}
			})
		}
	})

	// Incomplete allowed_address_pairs and incomplete security_groups entries
	// must fail with API_ERROR rather than emitting empty strings.
	t.Run("strict_address_pairs_and_sg_completeness", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			body string
			stub *provision.Interface
		}{
			{
				name: "pair missing mac_address",
				body: `{"items":[{"id":"` + ifaceAttachedID + `","name":"web-nic","ip_address":"10.0.1.10","state":"created","type":"regular","vm":null,"security_groups":[],"allowed_address_pairs":[{"ip_address":"10.0.1.30"}]}],"total":1}`,
				stub: &provision.Interface{ID: ifaceAttachedID, Name: "web-nic", SecurityGroups: []provision.InterfaceGroup{}, AllowedAddressPairs: []provision.AddressPair{{IPAddress: "10.0.1.30"}}},
			},
			{
				name: "pair null mac_address",
				body: `{"items":[{"id":"` + ifaceAttachedID + `","name":"web-nic","ip_address":"10.0.1.10","state":"created","type":"regular","vm":null,"security_groups":[],"allowed_address_pairs":[{"ip_address":"10.0.1.30","mac_address":null}]}],"total":1}`,
			},
			{
				name: "pair invalid ip_address",
				body: `{"items":[{"id":"` + ifaceAttachedID + `","name":"web-nic","ip_address":"10.0.1.10","state":"created","type":"regular","vm":null,"security_groups":[],"allowed_address_pairs":[{"ip_address":"not-an-ip","mac_address":"02:00:00:00:00:01"}]}],"total":1}`,
				stub: &provision.Interface{ID: ifaceAttachedID, Name: "web-nic", SecurityGroups: []provision.InterfaceGroup{}, AllowedAddressPairs: []provision.AddressPair{{IPAddress: "not-an-ip", MACAddress: "02:00:00:00:00:01"}}},
			},
			{
				name: "direct stub empty pair",
				stub: &provision.Interface{ID: ifaceAttachedID, Name: "web-nic", SecurityGroups: []provision.InterfaceGroup{}, AllowedAddressPairs: []provision.AddressPair{{}}},
			},
			{
				name: "security group missing name",
				body: `{"items":[{"id":"` + ifaceAttachedID + `","name":"web-nic","ip_address":"10.0.1.10","state":"created","type":"regular","vm":null,"security_groups":[{"id":"` + ifaceSGWebID + `","state":"created"}]}],"total":1}`,
				stub: &provision.Interface{ID: ifaceAttachedID, Name: "web-nic", SecurityGroups: []provision.InterfaceGroup{{ID: ifaceSGWebID, State: "created"}}},
			},
			{
				name: "security group missing state",
				body: `{"items":[{"id":"` + ifaceAttachedID + `","name":"web-nic","ip_address":"10.0.1.10","state":"created","type":"regular","vm":null,"security_groups":[{"id":"` + ifaceSGWebID + `","name":"sg-web"}]}],"total":1}`,
				stub: &provision.Interface{ID: ifaceAttachedID, Name: "web-nic", SecurityGroups: []provision.InterfaceGroup{{ID: ifaceSGWebID, Name: "sg-web"}}},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if tc.body != "" {
					r := newIfaceTestRegistry(newHTTPWorld(tc.body, nil))
					if out, isErr := callIfaceTool(t, r, "list_interfaces", map[string]any{}); !isErr || out["reason"] != clierrors.CodeAPIError {
						t.Fatalf("HTTP list_interfaces (%s): isErr=%v out=%v, want API_ERROR", tc.name, isErr, out)
					}
					if out, isErr := callIfaceTool(t, r, "interface_get", map[string]any{"interface_id": ifaceAttachedID}); !isErr || out["reason"] != clierrors.CodeAPIError {
						t.Fatalf("HTTP interface_get (%s): isErr=%v out=%v, want API_ERROR", tc.name, isErr, out)
					}
				}
				if tc.stub != nil {
					rStub := newIfaceTestRegistry(&ifaceTestCloud{interfaces: []*provision.Interface{tc.stub}})
					if out, isErr := callIfaceTool(t, rStub, "list_interfaces", map[string]any{}); !isErr || out["reason"] != clierrors.CodeAPIError {
						t.Fatalf("stub list_interfaces (%s): isErr=%v out=%v, want API_ERROR", tc.name, isErr, out)
					}
					if out, isErr := callIfaceTool(t, rStub, "interface_get", map[string]any{"interface_id": ifaceAttachedID}); !isErr || out["reason"] != clierrors.CodeAPIError {
						t.Fatalf("stub interface_get (%s): isErr=%v out=%v, want API_ERROR", tc.name, isErr, out)
					}
				}
			})
		}

		// Positive control: CIDR ip_address + valid mac_address succeeds.
		cidrBody := `{"items":[{"id":"` + ifaceAttachedID + `","name":"web-nic","ip_address":"10.0.1.10","state":"created","type":"regular","vm":null,"security_groups":[{"id":"` + ifaceSGWebID + `","name":"sg-web","state":"created"}],"allowed_address_pairs":[{"ip_address":"10.0.1.0/24","mac_address":"02:00:00:00:00:01"}]}],"total":1}`
		rOK := newIfaceTestRegistry(newHTTPWorld(cidrBody, nil))
		card, isErr := callIfaceTool(t, rOK, "interface_get", map[string]any{"interface_id": ifaceAttachedID})
		if isErr {
			t.Fatalf("interface_get valid CIDR pair failed: %v", card)
		}
		pairs, _ := card["allowed_address_pairs"].([]any)
		if len(pairs) != 1 || pairs[0].(map[string]any)["ip_address"] != "10.0.1.0/24" {
			t.Fatalf("unexpected allowed_address_pairs: %v", card["allowed_address_pairs"])
		}
	})

	// Completion must avoid duplicate/ambiguous candidates when one subnet's
	// name equals another subnet's UUID, and must drop leading-space candidates.
	t.Run("completion_subnet_name_uuid_collision_and_leading_space", func(t *testing.T) {
		cloud := newIfaceTestCloud()
		cloud.subnets = []*provision.Subnet{
			{ID: ifaceSubnetID, Name: ifaceOtherSubnetID, SubnetAddress: "10.0.1.0/24", State: "created", AvailabilityZoneID: ifaceZoneID},
			{ID: ifaceOtherSubnetID, Name: "db-sub", SubnetAddress: "10.0.2.0/24", State: "created", AvailabilityZoneID: ifaceZoneID},
		}
		r := completionRegistry(t, cloud, completionCfg)

		cands := r.Complete(context.Background(), "list_interfaces", "subnet", "")
		var otherIDNotes []string
		var firstIDCount int
		for _, c := range cands {
			if c.Value == ifaceOtherSubnetID {
				otherIDNotes = append(otherIDNotes, c.Note)
			}
			if c.Value == ifaceSubnetID {
				firstIDCount++
			}
		}
		if firstIDCount != 1 {
			t.Fatalf("expected 1 candidate for first subnet UUID %s, got %d in %+v", ifaceSubnetID, firstIDCount, cands)
		}
		if !slices.Equal(otherIDNotes, []string{"db-sub"}) {
			t.Fatalf("candidates for %s had notes %v, want only [db-sub] (no duplicate pointing to first subnet): %+v", ifaceOtherSubnetID, otherIDNotes, cands)
		}

		// Selecting every offered candidate resolves unambiguously to its own subnet.
		for ref, wantNIC := range map[string]string{
			ifaceSubnetID:      ifaceAttachedID,
			ifaceOtherSubnetID: ifaceFreeID,
			"db-sub":           ifaceFreeID,
		} {
			out, isErr := callIfaceTool(t, r, "list_interfaces", map[string]any{"subnet": ref})
			if isErr {
				t.Fatalf("list_interfaces subnet=%s failed: %v", ref, out)
			}
			rows, _ := out["interfaces"].([]any)
			if len(rows) != 1 || rows[0].(map[string]any)["id"] != wantNIC {
				t.Fatalf("list_interfaces subnet=%s returned %v, want only %s", ref, rows, wantNIC)
			}
		}

		// Leading-space candidate must never be offered (Cobra strips leading spaces).
		rSecret := completionRegistry(t, cloud, completionCfg)
		rSecret.unchecked["secret_list"] = func(context.Context, map[string]any) (string, bool) {
			return toJSON(map[string]any{"secrets": []map[string]any{
				{"id": "00000000-0000-4000-8000-00000000a211", "name": "leading-space", "path": " team/db"},
				{"id": "00000000-0000-4000-8000-00000000a212", "name": "plain", "path": "team/db"},
			}}), false
		}
		if got := rSecret.Complete(context.Background(), "secret_get", "path", " "); len(got) != 0 {
			t.Fatalf("Complete(secret_get, path, \" \") = %+v, want empty", got)
		}
		gotAll := rSecret.Complete(context.Background(), "secret_get", "path", "")
		if len(gotAll) != 1 || gotAll[0].Value != "team/db" || gotAll[0].Note != "plain" {
			t.Fatalf("Complete(secret_get, path, \"\") = %+v, want only team/db", gotAll)
		}
	})

	// End-to-end destroy preview regression: local record knows group A (no
	// open rules) with uppercase VM UUID, while live interface has A and B
	// (open TCP/22 from 0.0.0.0/0); destroy preview must report B's rule.
	t.Run("destroy_preview_merges_recorded_group_A_with_live_group_B", func(t *testing.T) {
		ruleCalls := map[string]int{}
		adapter := provision.NewCloudRuAdapter(&http.Client{Transport: ifaceToolsRTFunc(func(req *http.Request) (*http.Response, error) {
			var body string
			switch req.URL.Path {
			case "/api/v1/vms":
				body = `{"items":[{"id":"` + ifaceVMID + `","name":"web-01","state":"running"}],"total":1}`
			case "/api/v1/vms/" + ifaceVMID:
				body = `{"id":"` + ifaceVMID + `","name":"web-01","state":"running","interfaces":[]}`
			case "/api/v1/interfaces":
				body = `{"items":[{"id":"` + ifaceAttachedID + `","name":"web-nic","ip_address":"10.0.1.10","state":"created","type":"regular","primary":true,"vm":{"id":"` + ifaceVMID + `","name":"web-01","state":"running"},"security_groups":[{"id":"` + ifaceSGWebID + `","name":"sg-a","state":"created"},{"id":"` + ifaceSGDBID + `","name":"sg-b","state":"created"}]}],"total":1}`
			case "/api/v1/security-groups":
				body = `{"items":[{"id":"` + ifaceSGWebID + `","name":"sg-a","state":"created"},{"id":"` + ifaceSGDBID + `","name":"sg-b","state":"created"}],"total":2}`
			case "/api/v1/security-groups/" + ifaceSGWebID + "/rules":
				ruleCalls[ifaceSGWebID]++
				body = `{"items":[],"total":0}`
			case "/api/v1/security-groups/" + ifaceSGDBID + "/rules":
				ruleCalls[ifaceSGDBID]++
				body = `{"items":[{"id":"00000000-0000-4000-8000-00000000a172","direction":"ingress","ip_protocol":"tcp","port_range":"22:22","remote_ip_prefix":"0.0.0.0/0","state":"created"}],"total":1}`
			case "/api/v1/floating-ips":
				body = `{"items":[],"total":0}`
			default:
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"message":"not found"}`)),
					Request:    req,
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(body)),
				Request:    req,
			}, nil
		})}, "https://compute.api.cloud.ru")
		adapter.SetToken("fixture-test-token")
		adapter.Backoff = time.Millisecond

		dir := t.TempDir()
		sf := &state.File{Version: 1}
		sf.UpsertDeployment(state.DeploymentRecord{
			ID:                strings.ToUpper(ifaceVMID),
			VMID:              strings.ToUpper(ifaceVMID),
			VMName:            "web-01",
			ProjectID:         ifaceTestProject,
			Status:            "running",
			SecurityGroupID:   strings.ToUpper(ifaceSGWebID),
			SecurityGroupName: "sg-a",
		})
		if err := state.Write(state.DefaultPath(dir), sf); err != nil {
			t.Fatal(err)
		}

		r := New(func(map[string]any) (*engine.Engine, error) {
			return &engine.Engine{
				Config:   config.Config{ProjectID: ifaceTestProject},
				Auth:     staticToken{},
				Cloud:    adapter,
				StateDir: dir,
			}, nil
		})
		r.SetStateDir(dir)

		out, _ := callIfaceTool(t, r, "destroy", map[string]any{"vm_id": ifaceVMID})
		if out["status"] != "confirmation_required" {
			t.Fatalf("destroy preview failed: out=%v", out)
		}
		rawLeft, _ := json.Marshal(out["open_to_internet_left"])
		if out["open_to_internet_left"] == nil || !strings.Contains(string(rawLeft), ifaceSGDBID) || !strings.Contains(string(rawLeft), "22:22") {
			t.Fatalf("destroy preview lost open rule in live group B: open_to_internet_left=%s out=%v", rawLeft, out)
		}
		// Both groups are read once by LabeledRules and once by OpenLeft (never twice in OpenLeft for deduplicated group A).
		if ruleCalls[ifaceSGWebID] != 2 || ruleCalls[ifaceSGDBID] != 2 {
			t.Fatalf("ruleCalls = %v, want 2 calls per deduplicated group (1 LabeledRules + 1 OpenLeft)", ruleCalls)
		}
	})
}

func TestInterfaceRead_OmittedVMUnknownNotFree(t *testing.T) {
	body := `{"items":[` +
		`{"id":"` + ifaceAttachedID + `","name":"attached-nic","ip_address":"10.0.1.10","state":"created","type":"regular","vm":{"id":"` + ifaceVMID + `","name":"web-01","state":"running"},"security_groups":[]},` +
		`{"id":"` + ifaceFreeID + `","name":"explicit-free-nic","ip_address":"10.0.1.11","state":"created","type":"regular","vm":null,"security_groups":[]},` +
		`{"id":"` + ifaceFreeDirectID + `","name":"omitted-vm-nic","ip_address":"10.0.1.12","state":"created","type":"regular","security_groups":[]}` +
		`],"total":3}`

	adapter := provision.NewCloudRuAdapter(&http.Client{Transport: ifaceToolsRTFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})}, "https://compute.api.cloud.ru")
	adapter.SetToken("fixture-test-token")
	adapter.Backoff = time.Millisecond

	r := newIfaceTestRegistry(adapter)

	// Unfiltered list: explicit vm:null -> free:true, omitted vm -> free:"unknown" + not_checked.
	listOut, isErr := callIfaceTool(t, r, "list_interfaces", map[string]any{})
	if isErr {
		t.Fatalf("list_interfaces failed: %v", listOut)
	}
	rows, _ := listOut["interfaces"].([]any)
	if len(rows) != 3 {
		t.Fatalf("got %d interfaces, want 3: %v", len(rows), listOut)
	}
	byID := map[string]map[string]any{}
	for _, x := range rows {
		m := x.(map[string]any)
		byID[m["id"].(string)] = m
	}
	if byID[ifaceAttachedID]["free"] != false {
		t.Fatalf("attached row free = %#v, want false", byID[ifaceAttachedID]["free"])
	}
	if byID[ifaceFreeID]["free"] != true {
		t.Fatalf("explicit vm:null row free = %#v, want true", byID[ifaceFreeID]["free"])
	}
	omittedRow := byID[ifaceFreeDirectID]
	if omittedRow["free"] != "unknown" || omittedRow["vm_id"] != nil {
		t.Fatalf("omitted vm row = %#v, want free=\"unknown\" and no vm_id", omittedRow)
	}
	if nc, _ := omittedRow["not_checked"].([]any); len(nc) != 1 || nc[0].(map[string]any)["check"] != "vm" {
		t.Fatalf("omitted vm row not_checked = %#v, want vm not_reported", omittedRow["not_checked"])
	}

	// Filter free:true selects ONLY explicit vm:null, never omitted vm.
	freeOnly, isErr := callIfaceTool(t, r, "list_interfaces", map[string]any{"free": true})
	if isErr {
		t.Fatalf("list_interfaces free=true failed: %v", freeOnly)
	}
	freeRows, _ := freeOnly["interfaces"].([]any)
	if len(freeRows) != 1 || freeRows[0].(map[string]any)["id"] != ifaceFreeID {
		t.Fatalf("free=true returned %v, want only explicit vm:null (%s)", freeRows, ifaceFreeID)
	}

	// Filter free:false selects ONLY attached vm, never omitted vm.
	attachedOnly, isErr := callIfaceTool(t, r, "list_interfaces", map[string]any{"free": false})
	if isErr {
		t.Fatalf("list_interfaces free=false failed: %v", attachedOnly)
	}
	attachedRows, _ := attachedOnly["interfaces"].([]any)
	if len(attachedRows) != 1 || attachedRows[0].(map[string]any)["id"] != ifaceAttachedID {
		t.Fatalf("free=false returned %v, want only attached (%s)", attachedRows, ifaceAttachedID)
	}

	// Card for omitted vm reports free:"unknown" + not_checked, never free:true.
	card, isErr := callIfaceTool(t, r, "interface_get", map[string]any{"interface_id": ifaceFreeDirectID})
	if isErr {
		t.Fatalf("interface_get omitted vm failed: %v", card)
	}
	if card["free"] != "unknown" || card["vm"] != nil {
		t.Fatalf("interface_get omitted vm = %#v, want free=\"unknown\" and no vm", card)
	}
	if nc, _ := card["not_checked"].([]any); len(nc) != 1 || nc[0].(map[string]any)["check"] != "vm" {
		t.Fatalf("interface_get omitted vm not_checked = %#v, want vm not_reported", card["not_checked"])
	}

	// OpenLeft must not treat an interface with omitted vm as confirmed unrelated.
	eng := &engine.Engine{Cloud: adapter}
	if left := eng.OpenLeft(context.Background(), ifaceTestProject, ifaceVMID, nil, nil); left == nil || left.Unread != clierrors.CodeAPIError {
		t.Fatalf("OpenLeft with omitted vm = %+v, want Unread=%s", left, clierrors.CodeAPIError)
	}
}

func TestInterfaceRead_RequiredScalarFieldsSubnetCIDRAndNilGroupsParity(t *testing.T) {
	newHTTP := func(body string) *provision.CloudRuAdapter {
		adapter := provision.NewCloudRuAdapter(&http.Client{Transport: ifaceToolsRTFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(body)),
				Request:    req,
			}, nil
		})}, "https://compute.api.cloud.ru")
		adapter.SetToken("fixture-test-token")
		adapter.Backoff = time.Millisecond
		return adapter
	}

	t.Run("missing required scalar fields return API_ERROR on HTTP and typed CloudAPI", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			body string
			stub *provision.Interface
		}{
			{
				name: "missing name",
				body: `{"items":[{"id":"` + ifaceAttachedID + `","ip_address":"10.0.1.10","state":"created","type":"regular","vm":null,"security_groups":[]}],"total":1}`,
				stub: &provision.Interface{ID: ifaceAttachedID, IPAddress: "10.0.1.10", State: "created", Type: "regular", SecurityGroups: []provision.InterfaceGroup{}},
			},
			{
				name: "missing ip_address",
				body: `{"items":[{"id":"` + ifaceAttachedID + `","name":"web-nic","state":"created","type":"regular","vm":null,"security_groups":[]}],"total":1}`,
				stub: &provision.Interface{ID: ifaceAttachedID, Name: "web-nic", State: "created", Type: "regular", SecurityGroups: []provision.InterfaceGroup{}},
			},
			{
				name: "missing state",
				body: `{"items":[{"id":"` + ifaceAttachedID + `","name":"web-nic","ip_address":"10.0.1.10","type":"regular","vm":null,"security_groups":[]}],"total":1}`,
				stub: &provision.Interface{ID: ifaceAttachedID, Name: "web-nic", IPAddress: "10.0.1.10", Type: "regular", SecurityGroups: []provision.InterfaceGroup{}},
			},
			{
				name: "missing type",
				body: `{"items":[{"id":"` + ifaceAttachedID + `","name":"web-nic","ip_address":"10.0.1.10","state":"created","vm":null,"security_groups":[]}],"total":1}`,
				stub: &provision.Interface{ID: ifaceAttachedID, Name: "web-nic", IPAddress: "10.0.1.10", State: "created", SecurityGroups: []provision.InterfaceGroup{}},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				for mode, cloud := range map[string]provision.CloudAPI{
					"http":  newHTTP(tc.body),
					"typed": &ifaceTestCloud{interfaces: []*provision.Interface{tc.stub}},
				} {
					r := newIfaceTestRegistry(cloud)
					if out, isErr := callIfaceTool(t, r, "list_interfaces", map[string]any{}); !isErr || out["reason"] != clierrors.CodeAPIError {
						t.Fatalf("%s list_interfaces (%s): isErr=%v out=%v, want API_ERROR", mode, tc.name, isErr, out)
					}
					if out, isErr := callIfaceTool(t, r, "interface_get", map[string]any{"interface_id": ifaceAttachedID}); !isErr || out["reason"] != clierrors.CodeAPIError {
						t.Fatalf("%s interface_get (%s): isErr=%v out=%v, want API_ERROR", mode, tc.name, isErr, out)
					}
				}
			})
		}
	})

	t.Run("legacy string subnet accepts valid CIDR and rejects arbitrary string", func(t *testing.T) {
		validCIDR := `{"items":[{"id":"` + ifaceFreeID + `","name":"cidr-nic","ip_address":"10.0.1.10","state":"created","type":"regular","vm":null,"subnet":"10.0.1.0/24","security_groups":[]}],"total":1}`
		rOK := newIfaceTestRegistry(newHTTP(validCIDR))
		if out, isErr := callIfaceTool(t, rOK, "list_interfaces", map[string]any{}); isErr {
			t.Fatalf("list_interfaces valid CIDR string subnet failed: %v", out)
		}
		card, isErr := callIfaceTool(t, rOK, "interface_get", map[string]any{"interface_id": ifaceFreeID})
		if isErr || card["free"] != true || card["subnet"] != nil {
			t.Fatalf("interface_get valid CIDR string subnet = isErr=%v card=%v, want free=true subnet=nil", isErr, card)
		}

		badSubnet := `{"items":[{"id":"` + ifaceFreeID + `","name":"bad-sub-nic","ip_address":"10.0.1.10","state":"created","type":"regular","vm":null,"subnet":"arbitrary-non-cidr","security_groups":[]}],"total":1}`
		rBad := newIfaceTestRegistry(newHTTP(badSubnet))
		if out, isErr := callIfaceTool(t, rBad, "list_interfaces", map[string]any{}); !isErr || out["reason"] != clierrors.CodeAPIError {
			t.Fatalf("list_interfaces invalid string subnet: isErr=%v out=%v, want API_ERROR", isErr, out)
		}
		if out, isErr := callIfaceTool(t, rBad, "interface_get", map[string]any{"interface_id": ifaceFreeID}); !isErr || out["reason"] != clierrors.CodeAPIError {
			t.Fatalf("interface_get invalid string subnet: isErr=%v out=%v, want API_ERROR", isErr, out)
		}
	})

	t.Run("security_groups nil rejected and empty slice accepted on both HTTP and typed CloudAPI", func(t *testing.T) {
		nilHTTP := `{"items":[{"id":"` + ifaceAttachedID + `","name":"web-nic","ip_address":"10.0.1.10","state":"created","type":"regular","vm":{"id":"` + ifaceVMID + `","name":"web-01","state":"running"},"security_groups":null}],"total":1}`
		nilStub := &ifaceTestCloud{interfaces: []*provision.Interface{{
			ID:             ifaceAttachedID,
			Name:           "web-nic",
			IPAddress:      "10.0.1.10",
			State:          "created",
			Type:           "regular",
			VM:             &provision.InterfaceVM{ID: ifaceVMID, Name: "web-01", State: "running"},
			SecurityGroups: nil,
		}}}
		for mode, cloud := range map[string]provision.CloudAPI{"http": newHTTP(nilHTTP), "typed": nilStub} {
			r := newIfaceTestRegistry(cloud)
			if out, isErr := callIfaceTool(t, r, "list_interfaces", map[string]any{}); !isErr || out["reason"] != clierrors.CodeAPIError {
				t.Fatalf("%s list_interfaces nil security_groups: isErr=%v out=%v, want API_ERROR", mode, isErr, out)
			}
			if out, isErr := callIfaceTool(t, r, "interface_get", map[string]any{"interface_id": ifaceAttachedID}); !isErr || out["reason"] != clierrors.CodeAPIError {
				t.Fatalf("%s interface_get nil security_groups: isErr=%v out=%v, want API_ERROR", mode, isErr, out)
			}
			eng := &engine.Engine{Cloud: cloud}
			if left := eng.OpenLeft(context.Background(), ifaceTestProject, ifaceVMID, nil, nil); left == nil || left.Unread != clierrors.CodeAPIError {
				t.Fatalf("%s OpenLeft nil security_groups = %+v, want Unread=%s", mode, left, clierrors.CodeAPIError)
			}
		}

		emptyHTTP := `{"items":[{"id":"` + ifaceAttachedID + `","name":"web-nic","ip_address":"10.0.1.10","state":"created","type":"regular","vm":{"id":"` + ifaceVMID + `","name":"web-01","state":"running"},"security_groups":[]}],"total":1}`
		emptyStub := &ifaceTestCloud{interfaces: []*provision.Interface{{
			ID:             ifaceAttachedID,
			Name:           "web-nic",
			IPAddress:      "10.0.1.10",
			State:          "created",
			Type:           "regular",
			VM:             &provision.InterfaceVM{ID: ifaceVMID, Name: "web-01", State: "running"},
			SecurityGroups: []provision.InterfaceGroup{},
		}}}
		for mode, cloud := range map[string]provision.CloudAPI{"http": newHTTP(emptyHTTP), "typed": emptyStub} {
			r := newIfaceTestRegistry(cloud)
			listOut, isErr := callIfaceTool(t, r, "list_interfaces", map[string]any{})
			if isErr {
				t.Fatalf("%s list_interfaces empty [] security_groups failed: %v", mode, listOut)
			}
			cardOut, isErr := callIfaceTool(t, r, "interface_get", map[string]any{"interface_id": ifaceAttachedID})
			if isErr {
				t.Fatalf("%s interface_get empty [] security_groups failed: %v", mode, cardOut)
			}
			if sgs, ok := cardOut["security_groups"].([]any); !ok || len(sgs) != 0 {
				t.Fatalf("%s interface_get empty [] security_groups = %#v, want []", mode, cardOut["security_groups"])
			}
		}
	})
}

func TestInterfaceRead_ContextCanceledBetweenPagesReturnsInterrupted(t *testing.T) {
	const page1TargetID = "00000000-0000-4000-8000-000000000001"
	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"list_interfaces", map[string]any{}},
		{"interface_get", map[string]any{"interface_id": page1TargetID}},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			var pageCalls int
			adapter := provision.NewCloudRuAdapter(&http.Client{Transport: ifaceToolsRTFunc(func(req *http.Request) (*http.Response, error) {
				if err := req.Context().Err(); err != nil {
					return nil, err
				}
				pageCalls++
				offset := req.URL.Query().Get("offset")
				if offset != "" && offset != "0" {
					t.Fatalf("%s: unexpected second page request offset=%q after cancel", tc.tool, offset)
				}
				var items []string
				for i := range 100 {
					items = append(items, fmt.Sprintf(`{"id":"00000000-0000-4000-8000-%012d","name":"nic-%d","ip_address":"10.0.1.%d","state":"created","type":"regular","vm":null,"security_groups":[]}`, i+1, i+1, (i%200)+1))
				}
				cancel()
				body := fmt.Sprintf(`{"items":[%s],"total":105}`, strings.Join(items, ","))
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(body)),
					Request:    req,
				}, nil
			})}, "https://compute.api.cloud.ru")
			adapter.SetToken("fixture-test-token")
			adapter.Backoff = time.Millisecond

			r := newIfaceTestRegistry(adapter)
			tl, ok := r.Lookup(tc.tool)
			if !ok {
				t.Fatalf("tool %s not found", tc.tool)
			}
			text, isErr := tl.Handler(ctx, tc.args)
			var out map[string]any
			if err := json.Unmarshal([]byte(text), &out); err != nil {
				t.Fatalf("%s invalid JSON %q: %v", tc.tool, text, err)
			}
			if !isErr || out["reason"] != clierrors.ReasonInterrupted {
				t.Fatalf("%s canceled between pages: isErr=%v out=%v, want reason=%s", tc.tool, isErr, out, clierrors.ReasonInterrupted)
			}
			if out["interfaces"] != nil || out["id"] != nil {
				t.Fatalf("%s canceled between pages leaked partial data: %v", tc.tool, out)
			}
			if pageCalls != 1 {
				t.Fatalf("%s canceled between pages made %d requests, want 1", tc.tool, pageCalls)
			}
		})
	}
}
