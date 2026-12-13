// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/deployplan"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

type occupiedFIPApplyTestCloud struct {
	provision.CloudAPI
	occupiedName string
	vmPosts      *atomic.Int32
	fipPosts     *atomic.Int32
}

func (c occupiedFIPApplyTestCloud) ListFloatingIPs(context.Context, string) ([]*provision.FloatingIP, error) {
	return []*provision.FloatingIP{{
		ID:        "00000000-0000-4000-8000-000000000077",
		Name:      c.occupiedName,
		IPAddress: "192.0.2.77",
		State:     "available",
	}}, nil
}

func (c occupiedFIPApplyTestCloud) ListVMsInProject(context.Context, string) ([]*provision.VM, error) {
	return nil, nil
}

func (c occupiedFIPApplyTestCloud) CreateVM(ctx context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
	c.vmPosts.Add(1)
	return c.CloudAPI.CreateVM(ctx, req)
}

func (c occupiedFIPApplyTestCloud) CreateFloatingIP(ctx context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	c.fipPosts.Add(1)
	return c.CloudAPI.CreateFloatingIP(ctx, req)
}

// When deploy apply --yes detects that the planned floating IP name is already
// occupied (e.g. qa-vm-fip -> qa-vm-fip-r1), the CLI must stop with exit 3 /
// CONFIRMATION_REQUIRED (never NOT_FOUND / exit 4), send 0 VM/FIP POSTs, and
// clearly explain the floating IP name change in both RU and EN output.
func TestDeployApplyCLI_OccupiedFIP_Exit3ConfirmationRequired(t *testing.T) {
	world := withParityWorld(t)

	var vmPosts, fipPosts atomic.Int32
	prevEngine := toolEngine
	toolEngine = func(o map[string]any) (*engine.Engine, error) {
		e, err := prevEngine(o)
		if err != nil {
			return nil, err
		}
		e.Cloud = occupiedFIPApplyTestCloud{
			CloudAPI:     e.Cloud,
			occupiedName: "qa-vm-fip",
			vmPosts:      &vmPosts,
			fipPosts:     &fipPosts,
		}
		return e, nil
	}
	t.Cleanup(func() { toolEngine = prevEngine })

	ownerKey, err := deployplan.ParseOwnerPublicKey("ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl test@example")
	if err != nil {
		t.Fatal(err)
	}
	plan := &deployplan.Plan{
		PlanID:    "plan-334455667788",
		CreatedAt: time.Now().Add(-time.Minute),
		ExpiresAt: time.Now().Add(time.Hour),
		ProjectID: pvProject,
		VM: deployplan.VMSpec{
			Name:   "qa-vm",
			Flavor: deployplan.FlavorSpec{ID: pvFlavor, Name: "lowcost10-1-1", VCPUs: 1, RAMGB: 1},
			Image:  deployplan.RefSpec{ID: pvImage, Name: "Ubuntu-24.04"},
			Zone:   deployplan.RefSpec{ID: pvZone, Name: "ru.AZ-1"},
			Disk:   deployplan.DiskSpec{SizeGB: 10, Type: "SSD"},
		},
		Network: deployplan.NetworkSpec{
			SubnetID:        "00000000-0000-4000-8000-000000000051",
			SecurityGroupID: "00000000-0000-4000-8000-000000000052",
			FloatingIP:      true,
		},
		SSH:                deployplan.SSHSpec{Login: "user1"},
		PublicKey:          ownerKey,
		CallerSSHKey:       true,
		MetaSchemaVerified: true,
		SSHKeyFields:       []string{"public_key"},
		SSHKeyFingerprint:  deployplan.KeyFingerprint(ownerKey),
		MetaStatic:         map[string]string{"public_key": ownerKey},
	}
	if err := deployplan.Save(world.dir, plan); err != nil {
		t.Fatal(err)
	}

	t.Run("json", func(t *testing.T) {
		t.Setenv("EVO_LANG", "en")
		i18n.SetLang(i18n.EN)
		newProcess()
		code, out, errOut := runCLI(t, "", "--json", "deploy", "apply", plan.PlanID, "--yes")
		if code != clerrors.ExitConfirmationRequired {
			t.Fatalf("exit = %d, want %d (CONFIRMATION_REQUIRED)\nstdout=%s\nstderr=%s", code, clerrors.ExitConfirmationRequired, out, errOut)
		}
		lines := strings.Split(strings.TrimSpace(errOut), "\n")
		lastLine := lines[len(lines)-1]
		var env struct {
			Error struct {
				Code    int            `json:"code"`
				Reason  string         `json:"reason"`
				Message string         `json:"message"`
				Details map[string]any `json:"details"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(lastLine), &env); err != nil {
			t.Fatalf("unmarshal stderr JSON: %v\n%s", err, errOut)
		}
		if env.Error.Code != clerrors.ExitConfirmationRequired || env.Error.Reason != clerrors.CodeConfirmationRequired {
			t.Fatalf("JSON envelope code=%d reason=%q, want code=%d reason=%q\n%s", env.Error.Code, env.Error.Reason, clerrors.ExitConfirmationRequired, clerrors.CodeConfirmationRequired, errOut)
		}
		if env.Error.Details["status"] != "confirmation_required" {
			t.Fatalf("details.status = %v, want confirmation_required\n%s", env.Error.Details["status"], errOut)
		}
		if !strings.Contains(env.Error.Message, "qa-vm-fip") || !strings.Contains(env.Error.Message, "qa-vm-fip-r1") {
			t.Fatalf("JSON error message = %q, want both old and new FIP names", env.Error.Message)
		}
	})

	for _, tc := range []struct {
		lang       string
		wantPhrase string
	}{
		{i18n.EN, "floating IP selection changed"},
		{i18n.RU, "Выбор floating IP изменился"},
	} {
		t.Run("text_"+tc.lang, func(t *testing.T) {
			t.Setenv("EVO_LANG", tc.lang)
			i18n.SetLang(tc.lang)
			t.Cleanup(func() { i18n.SetLang(i18n.EN) })
			newProcess()
			code, out, errOut := runCLI(t, "", "deploy", "apply", plan.PlanID, "--yes")
			if code != clerrors.ExitConfirmationRequired {
				t.Fatalf("exit = %d, want %d\nstdout=%s\nstderr=%s", code, clerrors.ExitConfirmationRequired, out, errOut)
			}
			if !strings.Contains(errOut, tc.wantPhrase) || !strings.Contains(errOut, "qa-vm-fip") || !strings.Contains(errOut, "qa-vm-fip-r1") {
				t.Fatalf("stderr (%s) missing reason or FIP names:\n%s", tc.lang, errOut)
			}
		})
	}

	if vmPosts.Load() != 0 || fipPosts.Load() != 0 {
		t.Fatalf("unexpected writes before re-confirmation: vmPosts=%d fipPosts=%d", vmPosts.Load(), fipPosts.Load())
	}
}
