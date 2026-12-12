// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

// destroy by vm_id says what stays open to the internet in the groups of
// the VM, as destroy of the folder's deployment does (engine.OpenLeft;
// «Риск», conclusion 146, У4): the groups are those of the VM's
// interfaces when no record names one.

const (
	openLeftVM = "0000a1a1-0000-4000-8000-000000000001"
	openLeftSG = "00000000-0000-4000-8000-000000000011"
)

// openLeftCloud is targetCloud whose VM is in a group with rules.
type openLeftCloud struct {
	targetCloud
	rules    []*provision.SGRule
	rulesErr error
}

func (*openLeftCloud) ListInterfaces(context.Context, string) ([]*provision.Interface, error) {
	groups := []provision.InterfaceGroup{{ID: openLeftSG, Name: "SSH-access_ru.AZ-1"}}
	return []*provision.Interface{
		{ID: "if-1", VM: &provision.InterfaceVM{ID: openLeftVM, Name: "web"}, SecurityGroups: groups},
		{ID: "if-2", VM: &provision.InterfaceVM{ID: "0000a1a1-0000-4000-8000-000000000002", Name: "db"}, SecurityGroups: groups},
	}, nil
}

func (*openLeftCloud) ListSecurityGroups(context.Context, string) ([]*provision.SecurityGroup, error) {
	return []*provision.SecurityGroup{{ID: openLeftSG, Name: "SSH-access_ru.AZ-1", Default: true}}, nil
}

func (c *openLeftCloud) ListSecurityGroupRules(context.Context, string) ([]*provision.SGRule, error) {
	return c.rules, c.rulesErr
}

func TestDestroyTargeted_SaysWhatStaysOpenToTheInternet(t *testing.T) {
	cloud := &openLeftCloud{rules: []*provision.SGRule{
		{ID: "r-ssh", Direction: "ingress", IPProtocol: "tcp", PortRange: "22:22", RemoteIPPrefix: "0.0.0.0/0", State: "created"},
		{ID: "r-private", Direction: "ingress", IPProtocol: "tcp", PortRange: "5432:5432", RemoteIPPrefix: "10.0.0.0/8", State: "created"},
	}}
	r, _ := targetRegistry(t, cloud)
	m, text, _ := callNamed(t, r, "destroy", map[string]any{"vm_id": openLeftVM})
	raw, _ := json.Marshal(m["open_to_internet_left"])
	if m["status"] != "confirmation_required" || !strings.Contains(string(raw), `"r-ssh"`) || strings.Contains(string(raw), "r-private") {
		t.Fatalf("destroy by vm_id: open_to_internet_left = %s in %s", raw, text)
	}
	var decoded struct {
		Groups []struct {
			ID         string `json:"id"`
			Name       string `json:"name"`
			Shared     bool   `json:"shared"`
			Interfaces int    `json:"interfaces"`
			Rules      []struct {
				ID        string `json:"id"`
				Protocol  string `json:"protocol"`
				PortRange string `json:"port_range"`
			} `json:"rules"`
		} `json:"groups"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal open_to_internet_left: %v (%s)", err, raw)
	}
	if len(decoded.Groups) != 1 || decoded.Groups[0].Name != "SSH-access_ru.AZ-1" || !decoded.Groups[0].Shared || decoded.Groups[0].Interfaces != 2 {
		t.Fatalf("open_to_internet_left groups = %+v, want SSH-access_ru.AZ-1 shared=true interfaces=2", decoded.Groups)
	}
	foundSSH := false
	for _, rule := range decoded.Groups[0].Rules {
		if rule.ID == "r-ssh" {
			foundSSH = true
			if rule.Protocol != "tcp" || rule.PortRange != "22:22" {
				t.Errorf("r-ssh rule = %+v, want protocol=tcp port_range=22:22", rule)
			}
		}
	}
	if !foundSSH {
		t.Fatalf("open_to_internet_left missing r-ssh rule: %s", raw)
	}
	msg, _ := m["message"].(string)
	// Said before the call for approval: a part of what is approved, without
	// interpolating untrusted cloud VM or security group details into message.
	said, asked := strings.Index(msg, "stay open to the internet"), strings.Index(msg, "Get the user's approval")
	if said < 0 || asked >= 0 && said > asked {
		t.Errorf("the message does not warn before approval that rules stay open: %s", msg)
	}
	for _, leak := range []string{"web", openLeftVM, "SSH-access_ru.AZ-1", "22:22", "r-ssh"} {
		if strings.Contains(msg, leak) {
			t.Errorf("destroy targeted preview message leaked cloud value %q: %s", leak, msg)
		}
	}
	for _, bad := range []string{"sg_rule_delete", "close_ports"} {
		if strings.Contains(text, bad) {
			t.Errorf("the preview advises %s: %s", bad, text)
		}
	}
	// The rules cannot be read: said, not silence.
	cloud = &openLeftCloud{rulesErr: clerrors.New(clerrors.CodeAPIUnreachable, "cannot reach Cloud.ru API", "")}
	r, _ = targetRegistry(t, cloud)
	m, text, _ = callNamed(t, r, "destroy", map[string]any{"vm_id": openLeftVM})
	left, _ := m["open_to_internet_left"].(map[string]any)
	if m["status"] != "confirmation_required" || left["unread"] != clerrors.CodeAPIUnreachable || !strings.Contains(text, "could not read what stays open") {
		t.Errorf("unread rules: %s", text)
	}
	// Nothing open to the internet stays: nothing is said.
	cloud = &openLeftCloud{rules: []*provision.SGRule{
		{ID: "r-private", Direction: "ingress", IPProtocol: "tcp", PortRange: "5432:5432", RemoteIPPrefix: "10.0.0.0/8", State: "created"}}}
	r, _ = targetRegistry(t, cloud)
	if m, text, _ := callNamed(t, r, "destroy", map[string]any{"vm_id": openLeftVM}); m["open_to_internet_left"] != nil {
		t.Errorf("nothing stays open: %s", text)
	}
}

func TestDestroyTargeted_OpenLeftCloudDataStrictlyInUntrusted(t *testing.T) {
	cloud := &openLeftCloud{rules: []*provision.SGRule{
		{ID: "r-ssh", Direction: "ingress", IPProtocol: "tcp", PortRange: "22:22", RemoteIPPrefix: "0.0.0.0/0", State: "created"},
	}}
	r, _ := targetRegistry(t, cloud)
	m, text, isErr := callNamed(t, r, "destroy", map[string]any{"vm_id": openLeftVM})
	if !isErr || m["status"] != "confirmation_required" {
		t.Fatalf("destroy by vm_id = %v (isErr=%v), want confirmation_required: %s", m, isErr, text)
	}
	untrusted := stringList(m["_untrusted"])
	for _, want := range []string{"project_id", "target", "open_to_internet_left", "floating_ip"} {
		if !slices.Contains(untrusted, want) {
			t.Errorf("destroy targeted preview _untrusted = %v, missing %q: %s", untrusted, want, text)
		}
	}
	for _, clean := range []string{"message", "approval"} {
		if slices.Contains(untrusted, clean) {
			t.Errorf("destroy targeted preview _untrusted must not taint static field %q: %v", clean, untrusted)
		}
	}
	cloudNeedles := []string{"web", "SSH-access_ru.AZ-1", "r-ssh", "22:22", "0.0.0.0/0", "203.0.113.5", "fip-1"}
	for k, v := range m {
		if k == "_untrusted" || slices.Contains(untrusted, k) {
			continue
		}
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		for _, needle := range cloudNeedles {
			if strings.Contains(string(raw), needle) {
				t.Errorf("trusted field %q carries cloud datum %q outside _untrusted (%v): %s", k, needle, untrusted, raw)
			}
		}
	}
	msg, _ := m["message"].(string)
	if !strings.Contains(msg, "open_to_internet_left") {
		t.Errorf("destroy targeted preview message should point to open_to_internet_left: %q", msg)
	}
}
