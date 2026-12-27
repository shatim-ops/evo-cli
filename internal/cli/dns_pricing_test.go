// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"reflect"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/i18n"
)

func TestDNSAndSubnetPricePreviews(t *testing.T) {
	w := withParityWorld(t)
	mcp := parityServers(t)
	defer i18n.SetLang(i18n.Lang())
	for _, tc := range []struct {
		tool, resource, class, tariff string
		line                          []string
		args                          map[string]any
		ru, en                        string
	}{
		{"subnet_create", "subnet", "zero_at_create", "https://cloud.ru/docs/subnets/ug/topics/pricing",
			[]string{"vpc", "subnet-create", "office", "--cidr", "10.10.0.0/24", "--zone", "ru.AZ-1"},
			map[string]any{"name": "office", "cidr": "10.10.0.0/24", "zone": "ru.AZ-1"}, "бесплат", "free"},
		{"dns_zone_create", "dns_zone", "priced", "https://cloud.ru/documents/tariffs/evolution/evolution-dns",
			[]string{"dns", "zone-create", "internal.example.", "--type", "private"},
			map[string]any{"domain": "internal.example.", "type": "private"}, "Запросы к приватным зонам бесплатны", "Queries to private zones are free"},
		{"dns_zone_create", "dns_zone", "priced", "https://cloud.ru/documents/tariffs/evolution/evolution-dns",
			[]string{"dns", "zone-create", "public.example.", "--type", "public"},
			map[string]any{"domain": "public.example.", "type": "public"}, "Запросы к публичным зонам сверх бесплатной квоты оплачиваются отдельно", "Queries to public zones above the free quota are billed separately"},
		{"vpc_create", "vpc", "zero_at_create", "https://cloud.ru/docs/evolution-vpc/ug/topics/pricing",
			[]string{"vpc", "create", "net"}, map[string]any{"name": "net"}, "0 ₽ (пустая VPC бесплатна; тарифицируемые ресурсы внутри неё оплачиваются по своим тарифам)", "0 RUB (empty VPC is free; billable resources inside it are charged by their own tariffs)"},
	} {
		name := tc.resource
		visibility, _ := tc.args["type"].(string)
		if visibility != "" {
			name += "/" + visibility
		}
		t.Run(name, func(t *testing.T) {
			// Machine responses are English under both input locales (D6).
			i18n.SetLang(i18n.EN)
			machine := stdioDetails(t, mcp.stdio, tc.tool, tc.args)
			if tc.tool == "dns_zone_create" && machine["preview_id"] == nil {
				t.Fatal("missing DNS preview ID")
			}
			delete(machine, "preview_id")
			if machine["status"] != "confirmation_required" || !reflect.DeepEqual(httpDetails(t, mcp.http, tc.tool, tc.args), machine) {
				t.Fatalf("MCP transports must return the same preview: %v", machine)
			}
			p, _ := machine["preview"].(map[string]any)
			lines, _ := p["price_classes"].([]any)
			if len(lines) != 1 || p["tariff_url"] != tc.tariff {
				t.Fatalf("expected one resource and tariff %s: %v", tc.tariff, p)
			}
			price, _ := lines[0].(map[string]any)
			if price["resource"] != tc.resource || price["class"] != tc.class {
				t.Errorf("price classification = %v, want %s %s", price, tc.resource, tc.class)
			}
			note, _ := p["cost_note"].(string)
			if tc.class == "priced" {
				cost, _ := p["cost"].(map[string]any)
				if cost["daily_rub"] != 1.098 || cost["total_monthly_rub"] != 33.40 || cost["currency"] != "RUB" {
					t.Errorf("expected 1.098 RUB/day for one hosted zone, ~33.40 RUB over 730 hours: %v", cost)
				}
				if cost["source"] != note || !strings.Contains(note, tc.en) {
					t.Errorf("cost source %q and note %q must explain %s zone query charges", cost["source"], note, visibility)
				}
			} else if note, _ := price["note"].(string); note == "" || p["cost"] != nil {
				t.Errorf("expected the reason for %s without an estimated charge: %v", tc.class, p)
			}
			if tc.class == "zero_at_create" && !strings.Contains(note, "free") {
				t.Errorf("cost_note must explain what the tariff covers: %q", note)
			}
			for _, lang := range []string{i18n.RU, i18n.EN} {
				t.Setenv("EVO_LANG", lang)
				i18n.SetLang(lang)
				code, out, errOut := runCLI(t, "", append([]string{"--dry-run", "--json"}, tc.line...)...)
				p, ok := dryRunDetails(out)
				delete(p, "preview_id")
				if code != 0 || !ok || !reflect.DeepEqual(p, machine) {
					t.Errorf("%s --dry-run --json: exit %d: %s%s; MCP: %v", lang, code, out, errOut, machine)
				}
				code, out, errOut = runCLI(t, "", append([]string{"--dry-run"}, tc.line...)...)
				human := out + errOut
				if code != 0 {
					t.Fatalf("%s --dry-run: exit %d: %s", lang, code, human)
				}
				assertHas(t, human, []string{i18n.T("Will create:", "Будет создано:"), i18n.T("cost:", "цена:"), i18n.T(tc.en, tc.ru), tc.tariff})
				if tc.class == "priced" {
					labelRU := map[string]string{"private": "приватная", "public": "публичная"}[visibility]
					assertHas(t, human, []string{i18n.T("1.098 RUB/day", "1.098 RUB в день"), "33.40 RUB", "730", i18n.T("visibility:", "видимость:"), i18n.T(visibility, labelRU)})
				}
				if tc.class != "paid_unpriced" && strings.Contains(human, i18n.T("price unknown", "цена неизвестна")) {
					t.Errorf("contradictory price for %s: %s", tc.resource, human)
				}
			}
			if writes := w.rt.takeWrites(); len(writes) != 0 {
				t.Errorf("price preview mutated the cloud: %v", writes)
			}
		})
	}
}

func TestDNSZoneCreate_DomainWithoutTrailingDotRefusedBeforeConsent(t *testing.T) {
	w := withParityWorld(t)
	mcp := parityServers(t)
	defer i18n.SetLang(i18n.Lang())

	for _, confirmed := range []bool{false, true} {
		args := map[string]any{"domain": "example.com", "type": "public"}
		if confirmed {
			args["confirmed"] = true
		}
		i18n.SetLang(i18n.EN)
		stdio := stdioDetails(t, mcp.stdio, "dns_zone_create", args)
		http := httpDetails(t, mcp.http, "dns_zone_create", args)
		if !reflect.DeepEqual(stdio, http) {
			t.Fatalf("confirmed=%v: MCP transports differ: stdio=%v http=%v", confirmed, stdio, http)
		}
		errMsg, _ := stdio["error"].(string)
		hint, _ := stdio["hint"].(string)
		if stdio["status"] != "error" || stdio["reason"] != "USAGE" ||
			!strings.Contains(errMsg, "trailing dot") || !strings.Contains(hint, "example.com.") {
			t.Errorf("confirmed=%v: MCP want USAGE explaining trailing dot, got %v", confirmed, stdio)
		}
	}

	for _, tc := range []struct {
		lang string
		want string
	}{
		{i18n.RU, "завершающей точкой"},
		{i18n.EN, "trailing dot"},
	} {
		t.Setenv("EVO_LANG", tc.lang)
		i18n.SetLang(tc.lang)
		for _, flag := range []string{"--dry-run", "--yes"} {
			code, out, errOut := runCLI(t, "", "dns", "zone-create", "example.com", flag)
			if code != 1 || !strings.Contains(errOut, tc.want) || strings.Contains(out+errOut, "confirmation_required") {
				t.Errorf("%s %s (human): exit %d, out=%q, err=%q, want %q and no prompt", tc.lang, flag, code, out, errOut, tc.want)
			}
			code, out, errOut = runCLI(t, "", "--json", "dns", "zone-create", "example.com", flag)
			env, ok := errorEnvelope(errOut)
			if code != 1 || !ok || env.Reason != "USAGE" || !strings.Contains(errOut, "trailing dot") || strings.Contains(out, "confirmation_required") {
				t.Errorf("%s %s (--json): exit %d, out=%q, err=%q, want USAGE with trailing dot and no prompt", tc.lang, flag, code, out, errOut)
			}
		}
	}

	if writes := w.rt.takeWrites(); len(writes) != 0 {
		t.Errorf("invalid DNS zone domain mutated the cloud: %v", writes)
	}
}
