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
	"github.com/shatim-ops/evo-cli/internal/i18n"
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
	sgName   string
	rules    []*provision.SGRule
	rulesErr error
	deletes  int
}

func (c *openLeftCloud) groupName() string {
	if c.sgName != "" {
		return c.sgName
	}
	return "SSH-access_ru.AZ-1"
}

func (c *openLeftCloud) ListInterfaces(context.Context, string) ([]*provision.Interface, error) {
	groups := []provision.InterfaceGroup{{ID: openLeftSG, Name: c.groupName()}}
	return []*provision.Interface{
		{ID: "if-1", VM: &provision.InterfaceVM{ID: openLeftVM, Name: "web"}, SecurityGroups: groups},
		{ID: "if-2", VM: &provision.InterfaceVM{ID: "0000a1a1-0000-4000-8000-000000000002", Name: "db"}, SecurityGroups: groups},
	}, nil
}

func (c *openLeftCloud) ListSecurityGroups(context.Context, string) ([]*provision.SecurityGroup, error) {
	return []*provision.SecurityGroup{{ID: openLeftSG, Name: c.groupName(), Default: true}}, nil
}

func (c *openLeftCloud) ListSecurityGroupRules(context.Context, string) ([]*provision.SGRule, error) {
	return c.rules, c.rulesErr
}

func (c *openLeftCloud) DeleteVMInProject(ctx context.Context, id, project string) error {
	c.deletes++
	return c.targetCloud.DeleteVMInProject(ctx, id, project)
}

func (c *openLeftCloud) DeleteFloatingIP(ctx context.Context, id, project string) error {
	c.deletes++
	return c.targetCloud.DeleteFloatingIP(ctx, id, project)
}

func (c *openLeftCloud) DeleteSecurityGroupRule(context.Context, string, string) error {
	c.deletes++
	return nil
}

func TestDestroyTargeted_SaysWhatStaysOpenToTheInternet(t *testing.T) {
	origLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(origLang) })

	for _, tc := range []struct {
		lang       string
		wantNotice string
		wantAsk    string
		wantUnread string
	}{
		{
			lang:       i18n.EN,
			wantNotice: "open_to_internet_left stay open to the internet",
			wantAsk:    "Get the user's approval",
			wantUnread: "could not read what stays open",
		},
		{
			lang:       i18n.RU,
			wantNotice: "останутся открыты правила групп безопасности из поля open_to_internet_left",
			wantAsk:    "Получите согласие",
			wantUnread: "evo не узнал",
		},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			i18n.SetLang(tc.lang)
			sgName := "prod-sg\n" + cloudMark
			cloud := &openLeftCloud{
				sgName: sgName,
				rules: []*provision.SGRule{
					{ID: "r-ssh", Direction: "ingress", IPProtocol: "tcp", PortRange: "22:22", RemoteIPPrefix: "0.0.0.0/0", State: "created"},
					{ID: "r-private", Direction: "ingress", IPProtocol: "tcp", PortRange: "5432:5432", RemoteIPPrefix: "10.0.0.0/8", State: "created"},
				},
			}
			r, _ := targetRegistry(t, cloud)
			m, text, _ := callNamed(t, r, "destroy", map[string]any{"vm_id": openLeftVM})
			if cloud.deletes != 0 {
				t.Fatalf("preview must send 0 deletes, got %d", cloud.deletes)
			}
			raw, _ := json.Marshal(m["open_to_internet_left"])
			if m["status"] != "confirmation_required" || !strings.Contains(string(raw), `"r-ssh"`) || strings.Contains(string(raw), "r-private") {
				t.Fatalf("destroy by vm_id: open_to_internet_left = %s in %s", raw, text)
			}
			if !strings.Contains(string(raw), `"22:22"`) || !strings.Contains(string(raw), `"interfaces":2`) || !strings.Contains(string(raw), `"shared":true`) {
				t.Errorf("open_to_internet_left missing rule or shared details: %s", raw)
			}
			untrusted := stringList(m["_untrusted"])
			if !slices.Contains(untrusted, "open_to_internet_left") {
				t.Errorf("_untrusted %v lacks open_to_internet_left\n%s", untrusted, text)
			}
			for _, evoField := range []string{"status", "message"} {
				if slices.Contains(untrusted, evoField) {
					t.Errorf("_untrusted %v must not mark evo field %q\n%s", untrusted, evoField, text)
				}
			}
			if leaks := classLeaks(m); len(leaks) > 0 {
				t.Errorf("cloud SG name leaked outside _untrusted %v into %v\n%s", untrusted, leaks, text)
			}
			msg, _ := m["message"].(string)
			// Neutral evo warning appears before the call for approval, without cloud SG name.
			said, asked := strings.Index(msg, tc.wantNotice), strings.Index(msg, tc.wantAsk)
			if said < 0 || asked < 0 || said > asked {
				t.Errorf("message %q must place neutral open-left warning (%q) before approval (%q)", msg, tc.wantNotice, tc.wantAsk)
			}
			for _, forbidden := range []string{sgName, cloudMark, "prod-sg", quoteCloud(sgName)} {
				if strings.Contains(msg, forbidden) {
					t.Errorf("unmarked message %q must not contain cloud SG name %q", msg, forbidden)
				}
			}
			for _, bad := range []string{"sg_rule_delete", "close_ports"} {
				if strings.Contains(text, bad) {
					t.Errorf("the preview advises %s: %s", bad, text)
				}
			}

			// The rules cannot be read: said, not silence; open_to_internet_left marked; 0 deletes.
			cloud = &openLeftCloud{sgName: sgName, rulesErr: clerrors.New(clerrors.CodeAPIUnreachable, "cannot reach Cloud.ru API", "")}
			r, _ = targetRegistry(t, cloud)
			m, text, _ = callNamed(t, r, "destroy", map[string]any{"vm_id": openLeftVM})
			left, _ := m["open_to_internet_left"].(map[string]any)
			if cloud.deletes != 0 || m["status"] != "confirmation_required" || left["unread"] != clerrors.CodeAPIUnreachable || !strings.Contains(text, tc.wantUnread) {
				t.Errorf("unread rules (deletes=%d): %s", cloud.deletes, text)
			}
			if !slices.Contains(stringList(m["_untrusted"]), "open_to_internet_left") {
				t.Errorf("unread rules: _untrusted lacks open_to_internet_left: %s", text)
			}

			// Nothing open to the internet stays: nothing is said; 0 deletes.
			cloud = &openLeftCloud{sgName: sgName, rules: []*provision.SGRule{
				{ID: "r-private", Direction: "ingress", IPProtocol: "tcp", PortRange: "5432:5432", RemoteIPPrefix: "10.0.0.0/8", State: "created"}}}
			r, _ = targetRegistry(t, cloud)
			if m, text, _ := callNamed(t, r, "destroy", map[string]any{"vm_id": openLeftVM}); m["open_to_internet_left"] != nil || cloud.deletes != 0 {
				t.Errorf("nothing stays open (deletes=%d): %s", cloud.deletes, text)
			}
		})
	}
}
