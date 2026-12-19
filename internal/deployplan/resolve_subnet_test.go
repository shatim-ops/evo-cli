// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package deployplan

import (
	"context"
	"errors"
	"testing"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

const (
	subnetTestZoneID = "00000000-0000-4000-8000-0000000000a1"
	subnetOtherZone  = "00000000-0000-4000-8000-0000000000a2"
)

type noSubnetCloud struct {
	provision.CloudAPI
	subnets []*provision.Subnet
}

func (noSubnetCloud) ListAvailabilityZones(context.Context) ([]*provision.AvailabilityZone, error) {
	return []*provision.AvailabilityZone{
		{ID: subnetTestZoneID, Name: "ru.AZ-1"},
		{ID: subnetOtherZone, Name: "ru.AZ-2"},
	}, nil
}

func (noSubnetCloud) ListFlavors(context.Context) ([]*provision.Flavor, error) {
	return []*provision.Flavor{
		{
			ID: "fl-1", Name: "lowcost10-2-4", VCPUs: 2, RAMGB: 4, Share: "1:10",
			GPU: new(int), Type: &provision.FlavorType{},
			Zones: []provision.FlavorZone{{ID: subnetTestZoneID, Name: "ru.AZ-1", Enabled: true}},
		},
	}, nil
}

func (noSubnetCloud) ListImages(context.Context, ...provision.ImageFilter) ([]*provision.Image, error) {
	return []*provision.Image{{ID: "img-1", Name: "Ubuntu-24.04"}}, nil
}

func (noSubnetCloud) ListImagesInProject(context.Context, string) ([]*provision.Image, error) {
	return nil, nil
}

func (noSubnetCloud) GetImage(_ context.Context, id string) (*provision.ImageDetail, error) {
	return &provision.ImageDetail{ID: id, Name: "Ubuntu-24.04"}, nil
}

func (noSubnetCloud) ListDiskTypes(context.Context, string) ([]*provision.DiskType, error) {
	return nil, nil
}

func (c noSubnetCloud) ListSubnets(context.Context, string) ([]*provision.Subnet, error) {
	return c.subnets, nil
}

// Missing subnet in the target zone must carry a typed CodeUsage CLIError
// in every language so reason (USAGE) and CLI exit code (1) stay backward-
// compatible with 1.9.2 and never diverge between RU and EN due to the
// Russian "не найден" substring heuristic.
func TestResolve_NoSubnetInZone_TypedUsageInBothLanguages(t *testing.T) {
	prev := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prev) })

	cases := []struct {
		name    string
		subnets []*provision.Subnet
	}{
		{name: "no_subnets_at_all", subnets: nil},
		{
			name: "only_other_zone_subnet",
			subnets: []*provision.Subnet{
				{ID: "sn-other", Name: "Default_ru.AZ-2", AvailabilityZoneID: subnetOtherZone},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, lang := range []string{i18n.RU, i18n.EN} {
				t.Run(lang, func(t *testing.T) {
					i18n.SetLang(lang)
					_, err := Resolve(context.Background(), noSubnetCloud{subnets: tc.subnets}, "proj-1", Params{
						Zone:   "ru.AZ-1",
						Flavor: "lowcost10-2-4",
						Image:  "Ubuntu-24.04",
					})
					if err == nil {
						t.Fatalf("Resolve(%s): expected error when no subnet in zone", lang)
					}
					var ce *clierrors.CLIError
					if !errors.As(err, &ce) {
						t.Fatalf("Resolve(%s): expected *CLIError, got %T: %v", lang, err, err)
					}
					if ce.Code != clierrors.CodeUsage {
						t.Errorf("Resolve(%s): Code = %q, want %q", lang, ce.Code, clierrors.CodeUsage)
					}
					if got := clierrors.Reason(err); got != clierrors.CodeUsage {
						t.Errorf("Resolve(%s): Reason = %q, want %q", lang, got, clierrors.CodeUsage)
					}
					if got := clierrors.ExitCode(err); got != clierrors.ExitGeneral {
						t.Errorf("Resolve(%s): ExitCode = %d, want %d", lang, got, clierrors.ExitGeneral)
					}
					if lang == i18n.RU {
						wantMsg := "не найдена подсеть для проекта и зоны ru.AZ-1 — сначала создайте сеть и подсеть в консоли Cloud.ru"
						if ce.Message != wantMsg {
							t.Errorf("Resolve(%s): Message = %q, want %q", lang, ce.Message, wantMsg)
						}
					} else {
						wantMsg := "no subnet found for project/zone ru.AZ-1 — create a network+subnet in the Cloud.ru console first"
						if ce.Message != wantMsg {
							t.Errorf("Resolve(%s): Message = %q, want %q", lang, ce.Message, wantMsg)
						}
					}
					if ce.Hint != "" {
						t.Errorf("Resolve(%s): Hint = %q, want empty for 1.9.2 parity", lang, ce.Hint)
					}
				})
			}
		})
	}
}
