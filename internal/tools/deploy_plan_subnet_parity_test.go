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

// deploy_plan without a subnet in the target zone must report reason=NOT_FOUND
// identically in Russian and English tool calls (previously EN fell back to
// USAGE because "no subnet found" did not match "not found").
func TestDeployPlan_NoSubnetInZone_ReasonParityRUEN(t *testing.T) {
	prev := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prev) })

	for _, lang := range []string{i18n.RU, i18n.EN} {
		t.Run(lang, func(t *testing.T) {
			i18n.SetLang(lang)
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
				t.Fatalf("deploy_plan(%s): expected error, got %s", lang, text)
			}
			if m["status"] != "error" {
				t.Errorf("deploy_plan(%s): status = %v, want error (%s)", lang, m["status"], text)
			}
			if m["reason"] != clierrors.CodeNotFound {
				t.Errorf("deploy_plan(%s): reason = %v, want %s (%s)", lang, m["reason"], clierrors.CodeNotFound, text)
			}
			if msg, _ := m["error"].(string); msg == "" {
				t.Errorf("deploy_plan(%s): empty error field (%s)", lang, text)
			}
			if hint, _ := m["hint"].(string); hint == "" {
				t.Errorf("deploy_plan(%s): empty hint field (%s)", lang, text)
			}
		})
	}
}
