// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/sgrules"
	"github.com/shatim-ops/evo-cli/internal/state"
)

type destroyUntrustedCloud struct {
	targetCloud
	vm       *provision.VM
	fips     []*provision.FloatingIP
	fipsErr  error
	sgID     string
	sgName   string
	rules    []*provision.SGRule
	vmDel    int
	fipDel   int
	ruleDel  int
	delVMErr error
}

func (c *destroyUntrustedCloud) ListVMsInProject(context.Context, string) ([]*provision.VM, error) {
	if c.vm == nil || c.vmGone {
		return nil, nil
	}
	return []*provision.VM{c.vm}, nil
}

func (c *destroyUntrustedCloud) ListFloatingIPs(context.Context, string) ([]*provision.FloatingIP, error) {
	return c.fips, c.fipsErr
}

func (c *destroyUntrustedCloud) ListSecurityGroups(context.Context, string) ([]*provision.SecurityGroup, error) {
	if c.sgID == "" {
		return nil, nil
	}
	return []*provision.SecurityGroup{{ID: c.sgID, Name: c.sgName}}, nil
}

func (c *destroyUntrustedCloud) ListSecurityGroupRules(context.Context, string) ([]*provision.SGRule, error) {
	return c.rules, nil
}

func (c *destroyUntrustedCloud) DeleteVMInProject(ctx context.Context, id, project string) error {
	c.vmDel++
	if c.delVMErr != nil {
		if clerrors.Reason(c.delVMErr) == clerrors.CodeVMNotFound {
			c.vmGone = true
		}
		return c.delVMErr
	}
	return c.targetCloud.DeleteVMInProject(ctx, id, project)
}

func (c *destroyUntrustedCloud) DeleteFloatingIP(_ context.Context, id, _ string) error {
	c.fipDel++
	c.releasedFIP = id
	return nil
}

func (c *destroyUntrustedCloud) DeleteSecurityGroupRule(_ context.Context, _, ruleID string) error {
	c.ruleDel++
	c.rules = slices.DeleteFunc(c.rules, func(r *provision.SGRule) bool { return r != nil && r.ID == ruleID })
	return nil
}

func newDestroyUntrustedRegistry(t *testing.T, cloud provision.CloudAPI, sf *state.File) (*Registry, string) {
	t.Helper()
	dir := t.TempDir()
	if sf != nil {
		if err := state.Write(state.DefaultPath(dir), sf); err != nil {
			t.Fatal(err)
		}
	}
	r := New(func(map[string]any) (*engine.Engine, error) {
		var buf bytes.Buffer
		return &engine.Engine{
			Config:   config.Config{ProjectID: "p", KeyID: "k", Secret: "s"},
			Auth:     staticToken{},
			Cloud:    cloud,
			Printer:  output.NewWithWriter(&buf, output.ModeText, false),
			StateDir: dir,
			Timings:  engine.Timings{FIPRetryInterval: time.Millisecond, DestroyPollInterval: time.Millisecond, DestroyPollTimeout: time.Second},
		}, nil
	})
	r.SetStateDir(dir)
	return r, dir
}

// TestDestroyUntrusted_PreviewAndAlreadyDeleted covers the three targeted
// destroy paths where cloud addresses, rule/group IDs, and API error text
// must stay inside fields listed in "_untrusted" while evo's status and
// prose message stay outside "_untrusted" in both EN and RU.
func TestDestroyUntrusted_PreviewAndAlreadyDeleted(t *testing.T) {
	origLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(origLang) })

	const vmID = "0000a1a1-0000-4000-8000-000000000010"

	for _, tc := range []struct {
		lang            string
		wantKept        string
		wantUnavailable string
		wantAlready     string
		wantReleasedMsg string
	}{
		{
			lang:            i18n.EN,
			wantKept:        "will be kept:",
			wantUnavailable: "could not check who made it",
			wantAlready:     "already deleted",
			wantReleasedMsg: "released floating IP",
		},
		{
			lang:            i18n.RU,
			wantKept:        "будет сохранён:",
			wantUnavailable: "не удалось проверить, кто его создал",
			wantAlready:     "уже удалена",
			wantReleasedMsg: "освобождён floating IP",
		},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			i18n.SetLang(tc.lang)

			// 1. Preview with successful floating IP list read: floating_ip and
			// port_rules carry cloud IP, rule ID and security group ID, and both
			// are listed in _untrusted; 0 write calls occur in preview.
			t.Run("preview_read_ok", func(t *testing.T) {
				fipIP := "203.0.113.8\n" + cloudMark
				ruleID := "rule-web\n" + cloudMark
				sgID := "sg-1\n" + cloudMark
				cloud := &destroyUntrustedCloud{
					vm:     &provision.VM{ID: vmID, Name: "web\n" + cloudMark, FloatingIP: fipIP},
					fips:   []*provision.FloatingIP{{ID: "fip-user", Name: "user-reserved", IPAddress: fipIP}},
					sgID:   sgID,
					sgName: "app-sg\n" + cloudMark,
					rules: []*provision.SGRule{
						{
							ID:          ruleID,
							Direction:   "ingress",
							IPProtocol:  "tcp",
							PortRange:   "80:80",
							Description: sgrules.RuleLabel("80", vmID),
							State:       "created",
						},
					},
				}
				r, _ := newDestroyUntrustedRegistry(t, cloud, nil)
				m, text, _ := callNamed(t, r, "destroy", map[string]any{"vm_id": vmID})
				if cloud.vmDel != 0 || cloud.fipDel != 0 || cloud.ruleDel != 0 {
					t.Fatalf("preview must send 0 writes, got vm=%d fip=%d rule=%d", cloud.vmDel, cloud.fipDel, cloud.ruleDel)
				}
				if m["status"] != "confirmation_required" {
					t.Fatalf("want confirmation_required, got %s", text)
				}
				u := stringList(m["_untrusted"])
				for _, want := range []string{"target", "floating_ip", "port_rules"} {
					if !slices.Contains(u, want) {
						t.Errorf("_untrusted %v lacks %q\n%s", u, want, text)
					}
				}
				for _, evoField := range []string{"status", "message"} {
					if slices.Contains(u, evoField) {
						t.Errorf("_untrusted %v must not mark evo field %q\n%s", u, evoField, text)
					}
				}
				if leaks := classLeaks(m); len(leaks) > 0 {
					t.Errorf("cloud values leaked outside _untrusted %v into %v\n%s", u, leaks, text)
				}
				fipText, _ := m["floating_ip"].(string)
				if !strings.Contains(fipText, tc.wantKept) || !strings.Contains(fipText, "203.0.113.8") {
					t.Errorf("floating_ip = %q, want %q and 203.0.113.8", fipText, tc.wantKept)
				}
				rawRules, _ := json.Marshal(m["port_rules"])
				if !strings.Contains(string(rawRules), "rule-web") || !strings.Contains(string(rawRules), "sg-1") {
					t.Errorf("port_rules = %s, want rule-web and sg-1", rawRules)
				}
			})

			// 2. Preview when floating IP list is unavailable: API error text
			// lands in marked floating_ip, stays out of unmarked message; 0 writes.
			// After confirmation, kept floating_ip also stays under _untrusted.
			t.Run("preview_fip_list_unavailable", func(t *testing.T) {
				apiErrText := "address list unavailable\n" + cloudMark
				cloud := &destroyUntrustedCloud{
					vm:      &provision.VM{ID: vmID, Name: "web", FloatingIP: "203.0.113.8"},
					fipsErr: clerrors.New(clerrors.CodeAPIError, apiErrText, ""),
				}
				r, _ := newDestroyUntrustedRegistry(t, cloud, nil)
				m, text, _ := callNamed(t, r, "destroy", map[string]any{"vm_id": vmID})
				if cloud.vmDel != 0 || cloud.fipDel != 0 || cloud.ruleDel != 0 {
					t.Fatalf("preview must send 0 writes, got vm=%d fip=%d rule=%d", cloud.vmDel, cloud.fipDel, cloud.ruleDel)
				}
				if m["status"] != "confirmation_required" {
					t.Fatalf("want confirmation_required, got %s", text)
				}
				u := stringList(m["_untrusted"])
				for _, want := range []string{"target", "floating_ip"} {
					if !slices.Contains(u, want) {
						t.Errorf("_untrusted %v lacks %q\n%s", u, want, text)
					}
				}
				for _, evoField := range []string{"status", "message"} {
					if slices.Contains(u, evoField) {
						t.Errorf("_untrusted %v must not mark evo field %q\n%s", u, evoField, text)
					}
				}
				if leaks := classLeaks(m); len(leaks) > 0 {
					t.Errorf("cloud API error leaked outside _untrusted %v into %v\n%s", u, leaks, text)
				}
				fipText, _ := m["floating_ip"].(string)
				if !strings.Contains(fipText, tc.wantUnavailable) || !strings.Contains(fipText, "address list unavailable") || !strings.Contains(fipText, "203.0.113.8") {
					t.Errorf("floating_ip = %q, want %q, error text, and 203.0.113.8", fipText, tc.wantUnavailable)
				}
				if msg, _ := m["message"].(string); strings.Contains(msg, "address list unavailable") || strings.Contains(msg, "203.0.113.8") {
					t.Errorf("unmarked message leaked cloud details: %q", msg)
				}

				// Confirmed destroy keeps the unknown-origin floating IP and still
				// keeps the address + API diagnostic text under _untrusted.
				m, text, isErr := callNamed(t, r, "destroy", map[string]any{"vm_id": vmID, "confirmed": true})
				if isErr || m["status"] != "ok" {
					t.Fatalf("confirmed destroy with kept FIP: isErr=%v %s", isErr, text)
				}
				if cloud.fipDel != 0 {
					t.Errorf("kept floating IP must not be deleted, got fipDel=%d", cloud.fipDel)
				}
				u = stringList(m["_untrusted"])
				if !slices.Contains(u, "floating_ip") {
					t.Errorf("confirmed _untrusted %v lacks floating_ip\n%s", u, text)
				}
				for _, evoField := range []string{"status", "message"} {
					if slices.Contains(u, evoField) {
						t.Errorf("confirmed _untrusted %v must not mark evo field %q\n%s", u, evoField, text)
					}
				}
				if leaks := classLeaks(m); len(leaks) > 0 {
					t.Errorf("confirmed destroy leaked cloud error outside _untrusted %v into %v\n%s", u, leaks, text)
				}
			})

			// 3. After 404 on DELETE (status=already_deleted): deleted_vm, name
			// and released_floating_ip are in _untrusted, status and message stay
			// outside _untrusted without leaking the cloud IP, and cleanup still
			// releases the floating IP and retires local state.
			t.Run("already_deleted_after_404", func(t *testing.T) {
				cloudIP := "203.0.113.5\n" + cloudMark
				sf := &state.File{Version: 1}
				sf.UpsertDeployment(state.DeploymentRecord{
					ID:              vmID,
					VMID:            vmID,
					VMName:          "web",
					VMIP:            cloudIP,
					FloatingIPID:    "fip-1",
					FloatingIPOwned: true,
					ProjectID:       "p",
					Status:          "running",
				})
				cloud := &destroyUntrustedCloud{
					vm:       &provision.VM{ID: vmID, Name: "web\n" + cloudMark},
					delVMErr: clerrors.New(clerrors.CodeVMNotFound, "resource not found", ""),
				}
				r, dir := newDestroyUntrustedRegistry(t, cloud, sf)
				m, text, isErr := callNamed(t, r, "destroy", map[string]any{"vm_id": vmID, "confirmed": true})
				if isErr || m["status"] != "already_deleted" {
					t.Fatalf("want already_deleted, got isErr=%v %s", isErr, text)
				}
				if m["deleted_vm"] != vmID || m["released_floating_ip"] != cloudIP {
					t.Fatalf("unexpected deleted_vm/released_floating_ip in %s", text)
				}
				u := stringList(m["_untrusted"])
				for _, want := range []string{"deleted_vm", "name", "released_floating_ip"} {
					if !slices.Contains(u, want) {
						t.Errorf("_untrusted %v lacks %q\n%s", u, want, text)
					}
				}
				for _, evoField := range []string{"status", "message"} {
					if slices.Contains(u, evoField) {
						t.Errorf("_untrusted %v must not mark evo field %q\n%s", u, evoField, text)
					}
				}
				if leaks := classLeaks(m); len(leaks) > 0 {
					t.Errorf("already_deleted leaked cloud values outside _untrusted %v into %v\n%s", u, leaks, text)
				}
				msg, _ := m["message"].(string)
				if !strings.Contains(msg, tc.wantAlready) || !strings.Contains(msg, tc.wantReleasedMsg) {
					t.Errorf("message %q lacks %q / %q", msg, tc.wantAlready, tc.wantReleasedMsg)
				}
				if strings.Contains(msg, "203.0.113.5") {
					t.Errorf("unmarked message %q must not embed cloud floating IP", msg)
				}
				if cloud.releasedFIP != "fip-1" || cloud.fipDel != 1 {
					t.Errorf("floating IP cleanup changed: released=%q count=%d", cloud.releasedFIP, cloud.fipDel)
				}
				after, err := state.Read(state.DefaultPath(dir))
				if err != nil {
					t.Fatal(err)
				}
				if a := after.ActiveDeployment(); a != nil {
					t.Errorf("local deployment record was not retired: %+v", a)
				}
			})

			// 4. Successful targeted destroy with release_ip=true and a labelled
			// port rule omits the raw VM UUID from the unmarked message while
			// keeping deleted_vm, released_floating_ip and security_group_rules
			// in _untrusted and status="ok" outside _untrusted.
			t.Run("release_ip_and_closed_labelled_ports", func(t *testing.T) {
				wantClosed := "closed ports 80 (see deleted_vm)"
				if tc.lang == i18n.RU {
					wantClosed = "закрыты порты 80 (см. deleted_vm)"
				}
				sf := &state.File{Version: 1}
				sf.UpsertDeployment(state.DeploymentRecord{
					ID:           vmID,
					VMID:         vmID,
					VMName:       "web",
					VMIP:         "203.0.113.8",
					FloatingIPID: "fip-1",
					ProjectID:    "p",
					Status:       "running",
				})
				cloud := &destroyUntrustedCloud{
					vm:     &provision.VM{ID: vmID, Name: "web", FloatingIP: "203.0.113.8"},
					fips:   []*provision.FloatingIP{{ID: "fip-1", Name: "evo-web", IPAddress: "203.0.113.8"}},
					sgID:   "sg-1",
					sgName: "app-sg",
					rules: []*provision.SGRule{
						{
							ID:          "rule-web",
							Direction:   "ingress",
							IPProtocol:  "tcp",
							PortRange:   "80:80",
							Description: sgrules.RuleLabel("80", vmID),
							State:       "created",
						},
					},
				}
				r, _ := newDestroyUntrustedRegistry(t, cloud, sf)
				m, text, isErr := callNamed(t, r, "destroy", map[string]any{
					"vm_id":      vmID,
					"confirmed":  true,
					"release_ip": true,
				})
				if isErr || m["status"] != "ok" {
					t.Fatalf("want status=ok, got isErr=%v %s", isErr, text)
				}
				if m["deleted_vm"] != vmID || m["released_floating_ip"] != "203.0.113.8" {
					t.Fatalf("unexpected deleted_vm/released_floating_ip: %s", text)
				}
				u := stringList(m["_untrusted"])
				for _, want := range []string{"deleted_vm", "released_floating_ip", "security_group_rules"} {
					if !slices.Contains(u, want) {
						t.Errorf("_untrusted %v lacks %q\n%s", u, want, text)
					}
				}
				for _, evoField := range []string{"status", "message"} {
					if slices.Contains(u, evoField) {
						t.Errorf("_untrusted %v must not mark evo field %q\n%s", u, evoField, text)
					}
				}
				msg, _ := m["message"].(string)
				if !strings.Contains(msg, wantClosed) || !strings.Contains(msg, tc.wantReleasedMsg) {
					t.Errorf("message %q lacks %q / %q", msg, wantClosed, tc.wantReleasedMsg)
				}
				if strings.Contains(msg, vmID) || strings.Contains(msg, "203.0.113.8") {
					t.Errorf("unmarked message %q leaked raw VM UUID or IP", msg)
				}
				rawRules, _ := json.Marshal(m["security_group_rules"])
				if !strings.Contains(string(rawRules), "80 (vm "+vmID+")") {
					t.Errorf("security_group_rules = %s, want labelled closed port entry", rawRules)
				}
			})
		})
	}
}
