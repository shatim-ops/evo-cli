// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/confirm"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)

// A private zone linked to two VPCs. A PATCH replaces the exact set on
// the server, including an explicit [] when removing the final link.
type linkedZone struct {
	links   []string
	deleted bool
}

const dnsUnlinkOp = "00000000-0000-4000-8000-0000000000df"
const dnsUnlinkName = "corp\nzone\u2028name"

func (z *linkedZone) answer(r *http.Request) (*http.Response, error) {
	reply := func(code int, body string) (*http.Response, error) {
		return contractRT{status: code, body: body}.RoundTrip(r)
	}
	if r.Method == "GET" && r.URL.Host == "vpc.api.cloud.ru" && r.URL.Path == "/v1/vpcs" {
		return reply(200, fmt.Sprintf(`{"vpcs":[{"id":%q,"name":"office"},{"id":%q,"name":"services"}]}`, parityVM, parityNIC))
	}
	if r.URL.Host != "dns.api.cloud.ru" {
		return nil, nil
	}
	path := "/v1/privateZones/" + parityPrivateZoneID
	links, _ := json.Marshal(z.links)
	card := fmt.Sprintf(`{"id":%q,"projectId":%q,"domain":"corp.example.","name":%q,"state":"ok","linkedVpcIds":%s}`, parityPrivateZoneID, pvProject, dnsUnlinkName, links)
	switch {
	case r.Method == "GET" && r.URL.Path == "/v1/publicZones":
		return reply(200, `{"zones":[]}`)
	case r.Method == "GET" && r.URL.Path == "/v1/privateZones":
		if !z.deleted && r.URL.Query().Get("project_id") == pvProject {
			return reply(200, `{"zones":[`+card+`]}`)
		}
		return reply(200, `{"zones":[]}`)
	case r.Method == "GET" && r.URL.Path == "/v1/operations/"+dnsUnlinkOp:
		return reply(200, `{"id":"`+dnsUnlinkOp+`","done":true}`)
	case z.deleted || r.URL.Path != path:
		return reply(404, `{"message":"zone not found"}`)
	case r.Method == "GET":
		return reply(200, card)
	case r.Method == "PATCH":
		var body struct {
			Links []string `json:"linkedVpcIds"`
		}
		d := json.NewDecoder(r.Body)
		d.DisallowUnknownFields()
		if err := d.Decode(&body); err != nil || body.Links == nil {
			return reply(400, `{"message":"expected a replacement array of linkedVpcIds"}`)
		}
		z.links = body.Links
	case r.Method == "DELETE" && len(z.links) == 0:
		z.deleted = true
	default:
		return reply(409, `{"message":"zone still linked"}`)
	}
	return reply(200, `{"id":"`+dnsUnlinkOp+`","done":true}`)
}

func TestDNSZoneUnlinkLifecycle(t *testing.T) {
	w := withParityWorld(t)
	mcp := parityServers(t)
	defer i18n.SetLang(i18n.Lang())
	const tool = "dns_zone_unlink"
	line := []string{"dns", "zone-unlink", parityPrivateZoneID, "--vpc-id", parityVM}
	args := map[string]any{"zone_id": parityPrivateZoneID, "vpc_id": parityVM}
	var baseline []map[string]any
	for _, surface := range []string{"json", "stdio", "http"} {
		t.Run(surface, func(t *testing.T) {
			z := &linkedZone{links: []string{parityVM, parityNIC}}
			w.rt.extra = z.answer
			defer forgetRun(w)
			var replies []map[string]any
			call := func(name string, args map[string]any, argv []string, confirmed bool) map[string]any {
				t.Helper()
				a := copyArgs(args)
				if confirmed {
					a["confirmed"] = true
				}
				var answer map[string]any
				switch surface {
				case "stdio":
					answer = stdioDetails(t, mcp.stdio, name, a)
				case "http":
					answer = httpDetails(t, mcp.http, name, a)
				case "json":
					t.Setenv("EVO_LANG", "ru")
					i18n.SetLang(i18n.RU)
					mode := "--dry-run"
					if confirmed {
						mode = "--yes"
					}
					code, out, errOut := runCLI(t, "", append([]string{mode, "--json"}, argv...)...)
					if code != 0 {
						t.Fatalf("%v: exit %d: %s%s", argv, code, out, errOut)
					}
					if confirmed {
						answer = parseObject(out)
					} else {
						answer, _ = dryRunDetails(out)
					}
					i18n.SetLang(i18n.EN)
				}
				replies = append(replies, answer)
				return answer
			}
			checkWrites := func(method ...string) {
				t.Helper()
				var want []string
				for _, m := range method {
					want = append(want, m+" dns.api.cloud.ru/v1/privateZones/"+parityPrivateZoneID)
				}
				if writes := w.rt.takeWrites(); !slices.Equal(writes, want) {
					t.Fatalf("cloud mutations %v, want %v", writes, want)
				}
			}
			p := call(tool, args, line, false)
			target, _ := p["target"].(map[string]any)
			marked, _ := p["_untrusted"].([]any)
			if p["status"] != "confirmation_required" || target["zone_id"] != parityPrivateZoneID || target["vpc_id"] != parityVM ||
				target["name"] != dnsUnlinkName || !reflect.DeepEqual(target["remaining_vpc_ids"], []any{parityNIC}) ||
				!slices.Contains(marked, any("target")) {
				t.Fatalf("expected a marked target identifying the zone and selected VPC: %v", p)
			}
			checkWrites()
			got := call(tool, args, line, true)
			if got["status"] != "unlinked" || got["zone_id"] != parityPrivateZoneID || got["vpc_id"] != parityVM ||
				got["operation_id"] != dnsUnlinkOp || !slices.Equal(z.links, []string{parityNIC}) {
				t.Fatalf("first unlink: %v, links %v", got, z.links)
			}
			checkWrites("PATCH")
			if got := call(tool, args, line, true); got["status"] != "already_unlinked" || !slices.Equal(z.links, []string{parityNIC}) {
				t.Fatalf("repeat: %v, links %v", got, z.links)
			}
			checkWrites()
			if got := call(tool, map[string]any{"zone_id": parityPrivateZoneID, "vpc_id": parityNIC}, []string{"dns", "zone-unlink", parityPrivateZoneID, "--vpc-id", parityNIC}, true); got["status"] != "unlinked" || len(z.links) != 0 {
				t.Fatalf("last unlink: %v, links %v", got, z.links)
			}
			checkWrites("PATCH")
			if got := call("dns_zone_delete", map[string]any{"id": parityPrivateZoneID, "type": "private"}, []string{"dns", "zone-delete", parityPrivateZoneID, "--type", "private"}, true); got["status"] != "deleted" || !z.deleted {
				t.Fatalf("delete after unlink: %v, deleted %v", got, z.deleted)
			}
			checkWrites("DELETE")
			if baseline == nil {
				baseline = replies
			} else if !reflect.DeepEqual(replies, baseline) {
				t.Errorf("%s differs from CLI --json: %v, want %v", surface, replies, baseline)
			}
		})
	}
	for _, lang := range []string{i18n.RU, i18n.EN} {
		t.Run(lang, func(t *testing.T) {
			z := &linkedZone{links: []string{parityVM, parityNIC}}
			w.rt.extra = z.answer
			defer forgetRun(w)
			t.Setenv("EVO_LANG", lang)
			i18n.SetLang(lang)
			code, out, errOut := runCLI(t, "", line...)
			if code != clerrors.ExitConfirmationRequired || len(w.rt.takeWrites()) != 0 {
				t.Fatalf("noninteractive call without consent: %d %s%s", code, out, errOut)
			}
			assertHas(t, out+errOut, []string{i18n.T("Private DNS zone", "Приватная зона DNS"), i18n.T("Remaining VPCs", "Оставшиеся VPC"),
				i18n.T("DNS zone", "Зона DNS"), i18n.T("VPC", "Сеть VPC"), "corp", parityVM, parityPrivateZoneID, parityNIC})
			if strings.Contains(out+errOut, "corp\nzone") || unclean(out+errOut) != "" {
				t.Errorf("cloud name split the human preview: %q", out+errOut)
			}
			code, out, errOut = runCLI(t, "", append([]string{"--yes"}, line...)...)
			if code != 0 || !slices.Equal(z.links, []string{parityNIC}) {
				t.Fatalf("consented unlink: %d %s%s, links %v", code, out, errOut, z.links)
			}
			assertHas(t, strings.ToLower(out), []string{i18n.T("vpc unlinked", "связь снята"), i18n.T("field", "поле"), i18n.T("value", "значение")})
			assertHas(t, out, []string{i18n.T("DNS zone", "Зона DNS"), i18n.T("VPC", "Сеть VPC"),
				i18n.T("Operation", "Операция"), i18n.T("Status", "Состояние"), parityPrivateZoneID, parityVM, dnsUnlinkOp})
			if writes := w.rt.takeWrites(); len(writes) != 1 {
				t.Fatalf("consented unlink: %v", writes)
			}
			code, out, errOut = runCLI(t, "", line...)
			if code != 0 || len(w.rt.takeWrites()) != 0 {
				t.Fatalf("repeat without consent: %d %s%s", code, out, errOut)
			}
			assertHas(t, strings.ToLower(out), []string{i18n.T("vpc already unlinked", "связь уже отсутствует")})
		})
	}
}

func TestDNSZoneUnlinkPreviewViews(t *testing.T) {
	w := withParityWorld(t)
	z := &linkedZone{links: []string{parityVM, parityNIC}}
	w.rt.extra = z.answer
	defer forgetRun(w)
	defer i18n.SetLang(i18n.Lang())
	prevTTY, prevIn := confirm.StdinIsTTY, confirm.Stdin
	t.Cleanup(func() { confirm.StdinIsTTY, confirm.Stdin = prevTTY, prevIn })
	confirm.StdinIsTTY = func() bool { return true }

	for _, lang := range []string{i18n.RU, i18n.EN} {
		t.Setenv("EVO_LANG", lang)
		i18n.SetLang(lang)
		for _, tc := range []struct {
			argv []string
			want []string
		}{
			{[]string{"dns", "zone-unlink", parityPrivateZoneID, "--vpc-id", parityVM},
				[]string{i18n.T("Project source: DNS zone", "Источник проекта: зона DNS"), i18n.T("DNS zone: ", "Зона DNS: ") + parityPrivateZoneID}},
			{[]string{"tools", "call", "dns_zone_unlink", "--arg", "zone_id=" + parityPrivateZoneID, "--arg", "vpc_id=" + parityVM},
				[]string{"project_from: resource", "target: {", `"zone_id":"` + parityPrivateZoneID + `"`}},
		} {
			code, out, errOut := runCLI(t, "", append([]string{"--dry-run"}, tc.argv...)...)
			if code != 0 {
				t.Fatalf("%s %v --dry-run: exit %d: %s%s", lang, tc.argv, code, out, errOut)
			}
			assertHas(t, out, tc.want)
			confirm.Stdin = strings.NewReader("n\n")
			code, out, errOut = runCLI(t, "", tc.argv...)
			before, _, asked := strings.Cut(errOut, confirm.Prompt())
			if code != clerrors.ExitConfirmationRequired || !asked {
				t.Fatalf("%s %v: exit %d: %s%s", lang, tc.argv, code, out, errOut)
			}
			assertHas(t, before, tc.want)
			if writes := w.rt.takeWrites(); len(writes) != 0 {
				t.Fatalf("%s %v wrote before consent: %v", lang, tc.argv, writes)
			}
		}
	}
}

func TestDNSZoneUnlinkRejectsMalformedIDs(t *testing.T) {
	w := withParityWorld(t)
	mcp := parityServers(t)
	for _, field := range []string{"zone_id", "vpc_id"} {
		args := map[string]any{"zone_id": parityPrivateZoneID, "vpc_id": parityVM, "confirmed": true}
		args[field] = "not-a-uuid"
		calls := 0
		w.rt.extra = func(*http.Request) (*http.Response, error) {
			calls++
			return nil, fmt.Errorf("unexpected cloud read")
		}
		code, _, errOut := runCLI(t, "", "--json", "--yes", "dns", "zone-unlink", args["zone_id"].(string), "--vpc-id", args["vpc_id"].(string))
		e := lastJSONError(t, errOut)
		got := stdioDetails(t, mcp.stdio, "dns_zone_unlink", args)
		if code != clerrors.ExitGeneral || e.Reason != clerrors.CodeUsage || got["reason"] != clerrors.CodeUsage || calls != 0 {
			t.Errorf("%s must be refused before cloud access (calls %d): %s; MCP %v", field, calls, errOut, got)
		}
	}
}
