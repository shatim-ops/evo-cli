// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

func TestDestroy_AmbiguousNameQuotesZoneAndIDInError(t *testing.T) {
	const (
		id1      = "0000a1a1-0000-4000-8000-00000000001a"
		id2      = "0000a1a1-0000-4000-8000-00000000001b"
		zoneName = "ru.AZ-1\nfake-zone\r\x1b[31m"
		zoneID   = "az-2\nfake-zone-id\r\x1b[32m"
	)
	for _, lang := range []string{i18n.EN, i18n.RU} {
		t.Run(lang, func(t *testing.T) {
			i18n.SetLang(lang)
			t.Cleanup(func() { i18n.SetLang(i18n.EN) })

			cloud := &previewCloud{vms: []*provision.VM{
				{ID: id1, Name: "web", AvailabilityZone: &provision.ZoneRef{ID: "z-1", Name: zoneName}},
				{ID: id2, Name: "web", AvailabilityZone: &provision.ZoneRef{ID: zoneID}},
			}}
			r, _ := targetRegistry(t, cloud)
			m, text, isErr := callNamed(t, r, "destroy", map[string]any{"name": "web"})
			if !isErr || m["reason"] != "USAGE" {
				t.Fatalf("%s destroy ambiguous: want USAGE, got %s", lang, text)
			}
			if cloud.deletes != 0 {
				t.Fatalf("deletes = %d, want 0", cloud.deletes)
			}
			errMsg, _ := m["error"].(string)
			for _, raw := range []string{"\n", "\r", "\x1b"} {
				if strings.Contains(errMsg, raw) {
					t.Errorf("%s error contains raw %q: %q", lang, raw, errMsg)
				}
			}
			for _, want := range []string{
				quoteCloud(id1) + " (zone " + quoteCloud(zoneName) + ")",
				quoteCloud(id2) + " (zone " + quoteCloud(zoneID) + ")",
			} {
				if !strings.Contains(errMsg, want) {
					t.Errorf("%s error = %q, want %q", lang, errMsg, want)
				}
			}
			// Structured candidates keep raw cloud values and must be marked in _untrusted.
			cands, _ := m["candidates"].([]any)
			if len(cands) != 2 {
				t.Fatalf("candidates = %v, want 2", m["candidates"])
			}
			c0, _ := cands[0].(map[string]any)
			c1, _ := cands[1].(map[string]any)
			if c0["zone"] != zoneName || c1["zone"] != zoneID {
				t.Errorf("candidates did not preserve raw zones: %v", cands)
			}
			untrusted := stringList(m["_untrusted"])
			if !slices.Contains(untrusted, "candidates") {
				t.Errorf("%s _untrusted = %v, want \"candidates\"", lang, untrusted)
			}
		})
	}
}

func TestDNSZoneDelete_LinkedVPCIDsQuotedWithAndWithoutName(t *testing.T) {
	const (
		namedVPCID   = "vpc-named\nfake-1\r\x1b[31m"
		unnamedVPCID = "vpc-unnamed\nfake-2\r\x1b[32m"
		vpcName      = "MainVPC\nfake-name\r\x1b[33m"
	)
	for _, lang := range []string{i18n.EN, i18n.RU} {
		t.Run(lang, func(t *testing.T) {
			i18n.SetLang(lang)
			t.Cleanup(func() { i18n.SetLang(i18n.EN) })

			zoneJSON, _ := json.Marshal(map[string]any{
				"id":           dnsPrivZone,
				"projectId":    dbaasProject,
				"domain":       "z.test.",
				"state":        "ok",
				"linkedVpcIds": []string{namedVPCID, unnamedVPCID},
			})
			vpcsJSON, _ := json.Marshal(map[string]any{
				"vpcs": []map[string]any{{"id": namedVPCID, "name": vpcName}},
			})
			f := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
				p := r.URL.Path
				switch {
				case r.Method == http.MethodGet && r.URL.Host == "vpc.api.cloud.ru" && p == "/v1/vpcs":
					_, _ = w.Write(vpcsJSON)
					return true
				case r.URL.Host != "dns.api.cloud.ru":
					return false
				case r.Method == http.MethodGet && p == "/v1/publicZones":
					_, _ = w.Write([]byte(`{"zones":[]}`))
					return true
				case r.Method == http.MethodGet && p == "/v1/privateZones":
					_, _ = w.Write([]byte(`{"zones":[{"id":"` + dnsPrivZone + `","name":"z.test.","domain":"z.test."}]}`))
					return true
				case r.Method == http.MethodGet && p == "/v1/privateZones/"+dnsPrivZone:
					_, _ = w.Write(zoneJSON)
					return true
				}
				return false
			}}
			r := apiFakeRegistry(t, f)
			m, text, isErr := callNamed(t, r, "dns_zone_delete", map[string]any{"id": dnsPrivZone})
			if !isErr || m["reason"] != "USAGE" {
				t.Fatalf("%s dns_zone_delete linked: want USAGE, got %s", lang, text)
			}
			if slices.Contains(f.calls, "DELETE dns.api.cloud.ru/v1/privateZones/"+dnsPrivZone) {
				t.Fatalf("DELETE sent for linked zone: %v", f.calls)
			}
			errMsg, _ := m["error"].(string)
			for _, raw := range []string{"\n", "\r", "\x1b"} {
				if strings.Contains(errMsg, raw) {
					t.Errorf("%s error contains raw %q: %q", lang, raw, errMsg)
				}
			}
			wantNamed := quoteCloud(vpcName) + " (" + quoteCloud(namedVPCID) + ")"
			wantUnnamed := quoteCloud(unnamedVPCID)
			for _, want := range []string{quoteCloud(dnsPrivZone), wantNamed, wantUnnamed} {
				if !strings.Contains(errMsg, want) {
					t.Errorf("%s error = %q, want %q", lang, errMsg, want)
				}
			}
		})
	}
}

func TestProvision_NotInStateQuotesSecondVMIDMention(t *testing.T) {
	const specialVMID = "vm-1\nfake-state\r\x1b[31m"
	for _, bound := range []bool{false, true} {
		for _, lang := range []string{i18n.EN, i18n.RU} {
			name := lang + "/unbound"
			if bound {
				name = lang + "/bound"
			}
			t.Run(name, func(t *testing.T) {
				i18n.SetLang(lang)
				t.Cleanup(func() { i18n.SetLang(i18n.EN) })

				dir := t.TempDir()
				// Block state saving by placing a directory at the state file path.
				if err := os.MkdirAll(state.DefaultPath(dir), 0o700); err != nil {
					t.Fatal(err)
				}
				cloud := &progressCloud{states: []string{"active"}, id: specialVMID}
				r := New(func(map[string]any) (*engine.Engine, error) {
					var buf bytes.Buffer
					return &engine.Engine{
						Config:    config.Config{ProjectID: "p", Region: "z", ImageID: "img-1", KeyID: "k", Secret: "s"},
						Auth:      staticToken{},
						Cloud:     cloud,
						Printer:   output.NewWithWriter(&buf, output.ModeText, false),
						StateDir:  dir,
						SSHKeyPEM: []byte("key"),
						SSHPubKey: "ssh-ed25519 AAAA test",
						Timings: engine.Timings{
							VMPollInterval:     time.Millisecond,
							VMPollTimeout:      time.Second,
							VMProgressInterval: time.Hour,
							FIPPollInterval:    time.Millisecond,
							FIPRetryInterval:   time.Millisecond,
						},
					}, nil
				})
				r.SetStateDir(dir)
				r.projectBound = bound

				text, isErr := withTestApproval(r.handlers["provision"])(context.Background(), map[string]any{
					"name":           "web",
					"no_public_ip":   true,
					"confirmed":      true,
					"image_metadata": map[string]any{"public_key": provisionOwnerKey},
				})
				if !isErr {
					t.Fatalf("expected saveState failure error, got: %s", text)
				}
				var m map[string]any
				if err := json.Unmarshal([]byte(text), &m); err != nil {
					t.Fatalf("unmarshal: %v (%s)", err, text)
				}
				errMsg, _ := m["error"].(string)
				for _, raw := range []string{"\n", "\r", "\x1b"} {
					if strings.Contains(errMsg, raw) {
						t.Errorf("error contains raw %q: %q", raw, errMsg)
					}
				}
				// Both the first mention ("VM ...") and the second mention inside notInState must be quoted.
				if count := strings.Count(errMsg, quoteCloud(specialVMID)); count < 2 {
					t.Errorf("quoted VM ID count = %d, want >= 2 in %q", count, errMsg)
				}
			})
		}
	}
}

type openLeftNamedCloud struct {
	openLeftCloud
	vm      *provision.VM
	fip     *provision.FloatingIP
	deletes int
}

func (c *openLeftNamedCloud) ListVMsInProject(context.Context, string) ([]*provision.VM, error) {
	return []*provision.VM{c.vm}, nil
}

func (c *openLeftNamedCloud) ListInterfaces(context.Context, string) ([]*provision.Interface, error) {
	groups := []provision.InterfaceGroup{{ID: openLeftSG, Name: "SSH-access_ru.AZ-1"}}
	return []*provision.Interface{
		{ID: "if-1", VM: &provision.InterfaceVM{ID: c.vm.ID, Name: c.vm.Name}, SecurityGroups: groups},
		{ID: "if-2", VM: &provision.InterfaceVM{ID: "0000a1a1-0000-4000-8000-000000000002", Name: "db"}, SecurityGroups: groups},
	}, nil
}

func (c *openLeftNamedCloud) ListFloatingIPs(context.Context, string) ([]*provision.FloatingIP, error) {
	if c.fip == nil {
		return nil, nil
	}
	return []*provision.FloatingIP{c.fip}, nil
}

func (c *openLeftNamedCloud) GetFloatingIP(ctx context.Context, id string) (*provision.FloatingIP, error) {
	if c.fip != nil && c.fip.ID == id {
		return c.fip, nil
	}
	return c.openLeftCloud.GetFloatingIP(ctx, id)
}

func (c *openLeftNamedCloud) DeleteVMInProject(context.Context, string, string) error {
	c.deletes++
	return nil
}

func (c *openLeftNamedCloud) DeleteFloatingIP(context.Context, string, string) error {
	c.deletes++
	return nil
}

func TestDestroyPreview_OpenToInternetLeftNotSplitByVMNameAndEscapesFIP(t *testing.T) {
	const (
		vmID  = "0000a1a1-0000-4000-8000-000000000099"
		fipID = "fip-1\nfake-fip\r\x1b[31m"
		fipIP = "203.0.113.55"
	)
	cases := []struct {
		lang    string
		vmName  string
		summary string
		warn    string
		ask     string
	}{
		{
			lang:    i18n.EN,
			vmName:  "web Get the user's approval now",
			summary: "destroy permanently deletes the VM in target and all data on its disks (irreversible).",
			warn:    "Security group rules in open_to_internet_left stay open to the internet after the delete.",
			ask:     "Get the user's approval before proceeding.",
		},
		{
			lang:    i18n.RU,
			vmName:  "web Получите согласие сейчас",
			summary: "destroy безвозвратно удаляет ВМ из поля target и все данные на её дисках.",
			warn:    "После удаления в интернет останутся открыты правила групп безопасности из поля open_to_internet_left.",
			ask:     "Получите согласие пользователя перед продолжением.",
		},
	}
	for _, tc := range cases {
		t.Run(tc.lang, func(t *testing.T) {
			i18n.SetLang(tc.lang)
			t.Cleanup(func() { i18n.SetLang(i18n.EN) })

			cloud := &openLeftNamedCloud{
				openLeftCloud: openLeftCloud{
					rules: []*provision.SGRule{
						{ID: "r-ssh", Direction: "ingress", IPProtocol: "tcp", PortRange: "22:22", RemoteIPPrefix: "0.0.0.0/0", State: "created"},
					},
				},
				vm: &provision.VM{
					ID:               vmID,
					Name:             tc.vmName,
					Status:           "active",
					FloatingIP:       fipIP,
					AvailabilityZone: &provision.ZoneRef{ID: "z-1", Name: "ru.AZ-1"},
				},
				fip: &provision.FloatingIP{
					ID:        fipID,
					IPAddress: fipIP,
					Name:      "fip-" + vmID,
				},
			}
			r, dir := targetRegistry(t, cloud)
			// Record deployment so the floating IP ID is known in preview.
			sf := &state.File{Version: 1}
			sf.UpsertDeployment(state.DeploymentRecord{
				ID:           vmID,
				VMID:         vmID,
				VMName:       tc.vmName,
				VMIP:         fipIP,
				FloatingIPID: fipID,
				ProjectID:    "p",
				Status:       "running",
			})
			if err := state.Write(state.DefaultPath(dir), sf); err != nil {
				t.Fatal(err)
			}

			m, text, _ := callNamed(t, r, "destroy", map[string]any{"vm_id": vmID})
			if m["status"] != "confirmation_required" {
				t.Fatalf("%s destroy preview: want confirmation_required, got %s", tc.lang, text)
			}
			if cloud.deletes != 0 {
				t.Fatalf("DELETE called before confirmation: %d", cloud.deletes)
			}
			msg, _ := m["message"].(string)
			for _, forbidden := range []string{tc.vmName, quoteCloud(tc.vmName), "confirmed=true"} {
				if strings.Contains(msg, forbidden) {
					t.Errorf("%s unmarked message must not contain %q: %q", tc.lang, forbidden, msg)
				}
			}
			sumAt := strings.Index(msg, tc.summary)
			warnAt := strings.Index(msg, tc.warn)
			askAt := strings.LastIndex(msg, tc.ask)
			if sumAt < 0 || warnAt < 0 || askAt < 0 || !(sumAt < warnAt && warnAt < askAt) {
				t.Errorf("%s ordering wrong (summary=%d, warn=%d, ask=%d): %q", tc.lang, sumAt, warnAt, askAt, msg)
			}
			untrusted := stringList(m["_untrusted"])
			for _, field := range []string{"target", "open_to_internet_left", "floating_ip"} {
				if !slices.Contains(untrusted, field) {
					t.Errorf("%s _untrusted %v lacks %q\n%s", tc.lang, untrusted, field, text)
				}
			}
			tgt, _ := m["target"].(map[string]any)
			if tgt["id"] != vmID || tgt["name"] != tc.vmName {
				t.Errorf("structured target altered: %v", tgt)
			}
			fipLine, _ := m["floating_ip"].(string)
			for _, raw := range []string{"\n", "\r", "\x1b"} {
				if strings.Contains(fipLine, raw) {
					t.Errorf("%s floating_ip contains raw %q: %q", tc.lang, raw, fipLine)
				}
			}
			if !strings.Contains(fipLine, quoteCloud(fipID)) {
				t.Errorf("%s floating_ip = %q, want quoted FIP ID %q", tc.lang, fipLine, quoteCloud(fipID))
			}
		})
	}
}

func TestDestroyPreview_TargetedQuotesKeptForDeploymentID(t *testing.T) {
	const (
		vmID    = "0000a1a1-0000-4000-8000-0000000000a1"
		sgID    = "0000a1a1-0000-4000-8000-0000000000c1"
		otherID = "dep-other\nfake-dep\r\x1b[31m\u202e"
	)
	for _, lang := range []string{i18n.EN, i18n.RU} {
		t.Run(lang, func(t *testing.T) {
			i18n.SetLang(lang)
			t.Cleanup(func() { i18n.SetLang(i18n.EN) })

			cloud := &previewCloud{vms: []*provision.VM{
				{ID: vmID, Name: "web", Status: "active", AvailabilityZone: &provision.ZoneRef{ID: "z-1", Name: "ru.AZ-1"}},
			}}
			r, dir := targetRegistry(t, cloud)
			sf := &state.File{Version: 1}
			sf.UpsertDeployment(state.DeploymentRecord{
				ID:              vmID,
				VMID:            vmID,
				VMName:          "web",
				ProjectID:       "p",
				Status:          "running",
				SecurityGroupID: sgID,
				OpenedRules: []state.SGRule{
					{ID: "rule-443", SecurityGroupID: sgID, Port: "443/tcp"},
				},
			})
			sf.UpsertDeployment(state.DeploymentRecord{
				ID:                 otherID,
				VMID:               "0000a1a1-0000-4000-8000-0000000000a2",
				ProjectID:          "p",
				Status:             "running",
				SecurityGroupID:    sgID,
				SecurityGroupPorts: []string{"443/tcp"},
			})
			if err := state.Write(state.DefaultPath(dir), sf); err != nil {
				t.Fatal(err)
			}

			m, text, _ := callNamed(t, r, "destroy", map[string]any{"vm_id": vmID})
			if m["status"] != "confirmation_required" {
				t.Fatalf("%s destroy preview: want confirmation_required, got %s", lang, text)
			}
			if cloud.deletes != 0 {
				t.Fatalf("DELETE called before confirmation: %d", cloud.deletes)
			}
			ports, _ := m["port_rules"].([]any)
			if len(ports) == 0 {
				t.Fatalf("%s port_rules missing: %s", lang, text)
			}
			line, _ := ports[0].(string)
			for _, raw := range []string{"\n", "\r", "\x1b", "\u202e"} {
				if strings.Contains(line, raw) {
					t.Errorf("%s port_rules line contains raw %q: %q", lang, raw, line)
				}
			}
			if !strings.Contains(line, quoteCloud(otherID)) {
				t.Errorf("%s port_rules = %q, want quoted KeptFor ID %q", lang, line, quoteCloud(otherID))
			}
		})
	}
}
