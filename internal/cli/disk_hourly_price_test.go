// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/pricing"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

type pricedDiskCloud struct{ pricedCloud }

func (pricedDiskCloud) ListDisks(context.Context, string) ([]map[string]any, error) { return nil, nil }

func TestDiskCreate_HourlyPrice(t *testing.T) {
	old := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(old) })
	for _, tc := range []struct {
		name   string
		price  *provision.PriceCalculation
		err    error
		en, ru string
		total  any
		month  float64
		source string
	}{
		{"priced", &provision.PriceCalculation{Disks: 114.19, TotalPriceHour: 0.16, TotalPriceMonth: 114.19}, nil,
			"Hourly total (total_hourly_rub) 0.16 RUB", "Общая цена в час (total_hourly_rub) 0.16 RUB", 0.16, 114.19, pricing.SourceAPIDisk},
		{"rate card", nil, errors.New("no API quote"),
			"Hourly total (total_hourly_rub) unavailable", "Общая цена в час (total_hourly_rub) недоступна", nil, 114.20, pricing.SourceDiskCard},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupCLI(t)
			saveProfile(t, "default", pvProject)
			withCloud(t, pricedDiskCloud{pricedCloud{price: func() (*provision.PriceCalculation, error) {
				return tc.price, tc.err
			}}})
			args := []string{"disk", "create", "data", "--size-gb", "10", "--disk-type", "SSD", "--dry-run"}
			toolArgs := map[string]any{"name": "data", "size_gb": 10, "disk_type": "SSD"}
			i18n.SetLang(i18n.EN)
			srv := parityServers(t)
			stdio := stdioDetails(t, srv.stdio, "disk_create", toolArgs)
			http := httpDetails(t, srv.http, "disk_create", toolArgs)
			if !reflect.DeepEqual(http, stdio) {
				t.Fatalf("disk_create previews differ over HTTP and stdio: %v / %v", http, stdio)
			}
			for _, lang := range []struct{ code, total, compute string }{
				{"ru", tc.ru, "вычисления в час (hourly_rub) 0 RUB"},
				{"en", tc.en, "hourly compute (hourly_rub) 0 RUB"},
			} {
				t.Setenv("EVO_LANG", lang.code)
				i18n.SetLang(lang.code)
				code, out, errOut := runCLI(t, "", args...)
				if code != 0 || !strings.Contains(out, lang.total) || !strings.Contains(out, lang.compute) {
					t.Fatalf("%s preview: exit %d: %s %s", lang.code, code, out, errOut)
				}
				code, out, errOut = runCLI(t, "", append(args, "--json")...)
				details, ok := dryRunDetails(out)
				if code != 0 || !ok || !reflect.DeepEqual(details, stdio) {
					t.Fatalf("%s JSON preview: exit %d: %s %s; MCP: %v", lang.code, code, out, errOut, stdio)
				}
				p, _ := details["preview"].(map[string]any)
				cost, _ := p["cost"].(map[string]any)
				total, present := cost["total_hourly_rub"]
				if cost["hourly_rub"] != float64(0) || total != tc.total || present != (tc.total != nil) ||
					cost["total_monthly_rub"] != tc.month || cost["source"] != tc.source ||
					!strings.Contains(out, tc.en) || !strings.Contains(out, "hourly compute (hourly_rub) 0 RUB") {
					t.Errorf("unexpected hourly price in --json: %s", out)
				}
			}
		})
	}
}
