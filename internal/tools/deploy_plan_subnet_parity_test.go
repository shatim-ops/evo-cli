// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

type noSubnetPlanCloud struct{ planCloud }

func (noSubnetPlanCloud) ListSubnets(context.Context, string) ([]*provision.Subnet, error) {
	return nil, nil
}

// deploy_plan without a subnet in the target zone must report reason=USAGE
// identically in Russian and English tool calls (preserving 1.9.2 contract and
// ensuring the Russian "не найден" substring never flips reason to NOT_FOUND).
func TestDeployPlan_NoSubnetInZone_ReasonParityRUEN(t *testing.T) {
	prev := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prev) })

	for _, tc := range []struct {
		lang    string
		wantMsg string
	}{
		{lang: i18n.RU, wantMsg: "не найдена подсеть для проекта и зоны ru.AZ-1 — сначала создайте сеть и подсеть в консоли Cloud.ru"},
		{lang: i18n.EN, wantMsg: "no subnet found for project/zone ru.AZ-1 — create a network+subnet in the Cloud.ru console first"},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			i18n.SetLang(tc.lang)
			dir := t.TempDir()
			cfg := config.Config{ProjectID: "proj-1", KeyID: "k", Secret: "s", Region: planZoneAZ1}
			r := New(func(map[string]any) (*engine.Engine, error) {
				var buf bytes.Buffer
				return &engine.Engine{
					Config:    cfg,
					Auth:      staticToken{},
					Cloud:     noSubnetPlanCloud{},
					Printer:   output.NewWithWriter(&buf, output.ModeText, false),
					StateDir:  dir,
					SSHKeyPEM: []byte("key"),
					SSHPubKey: "ssh-ed25519 AAAA test",
				}, nil
			})
			r.SetStateDir(dir)

			m, text, isErr := callNamed(t, r, "deploy_plan", map[string]any{
				"name":   "web",
				"zone":   "ru.AZ-1",
				"flavor": "lowcost10-1-1",
				"image":  "Ubuntu-24.04",
			})
			if !isErr {
				t.Fatalf("deploy_plan(%s): expected error, got %s", tc.lang, text)
			}
			if m["status"] != "error" {
				t.Errorf("deploy_plan(%s): status = %v, want error (%s)", tc.lang, m["status"], text)
			}
			if m["reason"] != clierrors.CodeUsage {
				t.Errorf("deploy_plan(%s): reason = %v, want %s (%s)", tc.lang, m["reason"], clierrors.CodeUsage, text)
			}
			msg, _ := m["error"].(string)
			if msg != tc.wantMsg {
				t.Errorf("deploy_plan(%s): error = %q, want %q (%s)", tc.lang, msg, tc.wantMsg, text)
			}
			if _, hasHint := m["hint"]; hasHint {
				t.Errorf("deploy_plan(%s): unexpected hint field for 1.9.2 parity (%s)", tc.lang, text)
			}
		})
	}
}
