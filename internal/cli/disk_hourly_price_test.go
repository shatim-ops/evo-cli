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

func diskPreviewValue(out, label string) string {
	for line := range strings.SplitSeq(out, "\n") {
		if value, ok := strings.CutPrefix(strings.TrimSpace(line), label+":"); ok {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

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
		{"sub-kopeck", &provision.PriceCalculation{Disks: 2.99, TotalPriceHour: 0.0041, TotalPriceMonth: 2.99}, nil,
			"Hourly total (total_hourly_rub) 0.0041 RUB", "Общая цена в час (total_hourly_rub) 0.0041 RUB", 0.0041, 2.99, pricing.SourceAPIDisk},
		{"monthly API quote", &provision.PriceCalculation{Disks: 114.19, TotalPriceMonth: 114.19}, nil,
			"Hourly total (total_hourly_rub) unavailable", "Общая цена в час (total_hourly_rub) недоступна", nil, 114.19, pricing.SourceAPIDisk},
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
			if stdio["preview_id"] == nil {
				t.Fatal("missing disk preview ID")
			}
			delete(stdio, "preview_id")
			if !reflect.DeepEqual(http, stdio) {
				t.Fatalf("disk_create previews differ over HTTP and stdio: %v / %v", http, stdio)
			}
			preview, _ := stdio["preview"].(map[string]any)
			cost, _ := preview["cost"].(map[string]any)
			total, present := cost["total_hourly_rub"]
			if cost["hourly_rub"] != float64(0) || total != tc.total || present != (tc.total != nil) ||
				cost["total_monthly_rub"] != tc.month || cost["source"] != tc.source {
				t.Errorf("unexpected disk cost: %v", cost)
			}
			note, _ := preview["cost_note"].(string)
			if !strings.Contains(note, "hourly_rub is the hourly compute cost") ||
				!strings.Contains(note, "total_hourly_rub is the hourly total") ||
				strings.Contains(note, "unavailable") != (tc.total == nil) {
				t.Errorf("cost_note does not explain the hourly prices: %q", note)
			}
			params, _ := preview["params"].([]any)
			for _, raw := range params {
				param, _ := raw.(map[string]any)
				if param["key"] == "description" {
					t.Errorf("unexpected disk parameter: %v", param)
				}
			}
			for _, lang := range []struct{ code, label, total, compute string }{
				{"ru", "цена", tc.ru, "вычисления в час (hourly_rub) 0 RUB"},
				{"en", "cost", tc.en, "hourly compute (hourly_rub) 0 RUB"},
			} {
				t.Setenv("EVO_LANG", lang.code)
				i18n.SetLang(lang.code)
				code, out, errOut := runCLI(t, "", args...)
				line := diskPreviewValue(out, lang.label)
				if code != 0 || !strings.Contains(line, lang.total) || !strings.Contains(line, lang.compute) {
					t.Errorf("%s disk price line: exit %d: %q (%s)", lang.code, code, line, errOut)
				}
				code, out, errOut = runCLI(t, "", append(args, "--json")...)
				details, ok := dryRunDetails(out)
				delete(details, "preview_id")
				if code != 0 || !ok || !reflect.DeepEqual(details, stdio) {
					t.Fatalf("%s JSON preview: exit %d: %s %s; MCP: %v", lang.code, code, out, errOut, stdio)
				}
				code, out, errOut = runCLI(t, "", "tools", "call", "disk_create", "--dry-run",
					"--arg", "name=data", "--arg", "size_gb=10", "--arg", "disk_type=SSD")
				if code != 0 || !reflect.DeepEqual(parseObject(diskPreviewValue(out, "preview")), preview) {
					t.Errorf("%s tools call preview: exit %d: %s %s; MCP preview: %v", lang.code, code, out, errOut, preview)
				}
			}
		})
	}
}

func TestDiskCreate_SizeAboveMaximumRefusedBeforePreview(t *testing.T) {
	w := withParityWorld(t)
	srv := parityServers(t)
	defer i18n.SetLang(i18n.Lang())

	for _, confirmed := range []bool{false, true} {
		args := map[string]any{"name": "data", "size_gb": 16385}
		if confirmed {
			args["confirmed"] = true
		}
		i18n.SetLang(i18n.EN)
		stdio := stdioDetails(t, srv.stdio, "disk_create", args)
		http := httpDetails(t, srv.http, "disk_create", args)
		if !reflect.DeepEqual(stdio, http) {
			t.Fatalf("confirmed=%v: MCP transports differ: stdio=%v http=%v", confirmed, stdio, http)
		}
		msg, _ := stdio["error"].(string)
		if stdio["status"] != "error" || stdio["reason"] != "USAGE" || !strings.Contains(msg, "16384") || stdio["preview"] != nil {
			t.Errorf("confirmed=%v: MCP want USAGE naming 16384 before preview, got %v", confirmed, stdio)
		}
	}

	for _, flag := range []string{"--dry-run", "--yes"} {
		code, out, errOut := runCLI(t, "", "--json", "disk", "create", "data", "--size-gb", "16385", flag)
		env, ok := errorEnvelope(errOut)
		if code != 1 || !ok || env.Reason != "USAGE" || !strings.Contains(errOut, "16384") || strings.Contains(out, "confirmation_required") {
			t.Errorf("%s: exit %d, out=%q, err=%q, want USAGE naming 16384 before preview", flag, code, out, errOut)
		}
	}

	if writes := w.rt.takeWrites(); len(writes) != 0 {
		t.Errorf("disk_create above maximum mutated the cloud: %v", writes)
	}
}
