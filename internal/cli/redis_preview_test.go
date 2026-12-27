// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

type redisPreviewCloud struct{ provision.CloudAPI }

const redisPreviewZone = "zone\nsecond line"
const redisPreviewSubnet = "subnet\nsecond line"

func (redisPreviewCloud) ListAvailabilityZones(context.Context) ([]*provision.AvailabilityZone, error) {
	return []*provision.AvailabilityZone{{ID: pvZone, Name: redisPreviewZone}}, nil
}

func (redisPreviewCloud) ListSubnets(context.Context, string) ([]*provision.Subnet, error) {
	return []*provision.Subnet{{ID: parityVM, Name: redisPreviewSubnet, AvailabilityZoneID: pvZone, Default: true}}, nil
}

func TestRedisCreate_DryRunAcrossSurfaces(t *testing.T) {
	world := withParityWorld(t)
	factory := toolEngine
	toolEngine = func(args map[string]any) (*engine.Engine, error) {
		e, err := factory(args)
		if err == nil {
			e.Cloud = redisPreviewCloud{e.Cloud}
		}
		return e, err
	}
	t.Cleanup(func() { toolEngine = factory })
	defer i18n.SetLang(i18n.Lang())
	const tariff = "https://cloud.ru/documents/tariffs/evolution/managed-redis"
	tree := []string{"redis", "create", "cache", "--cpu", "2", "--ram", "4", "--dry-run"}
	for _, lang := range []string{i18n.RU, i18n.EN} {
		t.Run(lang, func(t *testing.T) {
			t.Setenv("EVO_LANG", lang)
			i18n.SetLang(lang)
			code, help, stderr := runCLI(t, "", "redis", "create", "--help")
			if code != 0 || !strings.Contains(help, tariff) || !strings.Contains(help, "paid_unpriced") ||
				strings.Contains(help, i18n.T("(with a cost estimate)", "(с оценкой цены)")) {
				t.Fatalf("exit %d, help %s, stderr %s", code, help, stderr)
			}
			code, out, stderr := runCLI(t, "", tree...)
			if code != 0 || strings.Contains(out, redisPreviewZone) || strings.Contains(out, redisPreviewSubnet) {
				t.Fatalf("exit %d, stdout %q, stderr %q", code, out, stderr)
			}
			for _, want := range []string{tariff, `zone\nsecond line`, `subnet\nsecond line`,
				i18n.T("price unknown, the resource is billable", "цена неизвестна, ресурс платный"),
				i18n.T("vCPU:", "виртуальных ядер:"), i18n.T("RAM:", "память:"),
				i18n.T("version ID:", "версия Redis:"), i18n.T("type:", "тип кластера:"),
				i18n.T("shards:", "шардов:"), i18n.T("hosts per shard:", "узлов на шард:")} {
				if !strings.Contains(out, want) {
					t.Errorf("missing %q in %s", want, out)
				}
			}
		})
	}
	i18n.SetLang(i18n.EN)
	mcp := stdioDetails(t, newParityServer(), "redis_create", map[string]any{"name": "cache", "cpu": 2, "ram": 4})
	if mcp["preview_id"] == nil {
		t.Fatal("missing MCP preview ID")
	}
	delete(mcp, "preview_id")
	preview := mcp["preview"].(map[string]any)
	will := mcp["will_create"].(map[string]any)
	classes := preview["price_classes"].([]any)
	if mcp["status"] != "confirmation_required" || preview["tariff_url"] != tariff || preview["cost"] != nil ||
		len(classes) != 1 || classes[0].(map[string]any)["class"] != "paid_unpriced" ||
		will["availability_zone"] != redisPreviewZone || will["subnet_name"] != redisPreviewSubnet {
		t.Fatalf("unexpected Redis preview: %v", mcp)
	}
	for _, field := range []string{"preview", "will_create", "warning"} {
		if !slices.Contains(mcp["_untrusted"].([]any), any(field)) {
			t.Errorf("%s is missing from _untrusted: %v", field, mcp)
		}
	}
	t.Setenv("EVO_LANG", i18n.RU)
	i18n.SetLang(i18n.RU)
	for _, command := range [][]string{tree, {"tools", "call", "redis_create", "--dry-run", "--arg", "name=cache", "--arg", "cpu=2", "--arg", "ram=4"}} {
		code, out, stderr := runCLI(t, "", append(command, "--json")...)
		details, ok := dryRunDetails(out)
		if details["preview_id"] == nil {
			t.Fatal("missing CLI preview ID")
		}
		delete(details, "preview_id")
		if code != 0 || !ok || !reflect.DeepEqual(details, mcp) {
			t.Fatalf("%v: exit %d, stderr %q, preview differs from MCP: %s", command, code, stderr, valueDiff(details, mcp))
		}
	}
	if writes := world.rt.takeWrites(); len(writes) != 0 {
		t.Errorf("preview sent writes: %v", writes)
	}
}
