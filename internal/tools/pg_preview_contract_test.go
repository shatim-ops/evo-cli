// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/cli"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)

const (
	pgProject = "00000000-0000-4000-8000-000000000001"
	pgCluster = "00000000-0000-4000-8000-000000000002"
	pgZone1   = "00000000-0000-4000-8000-0000000000a1"
	pgZone2   = "00000000-0000-4000-8000-0000000000a2"
	pgSubnet1 = "00000000-0000-4000-8000-0000000000b1"
	pgSubnet2 = "00000000-0000-4000-8000-0000000000b2"
	pgSubnet3 = "00000000-0000-4000-8000-0000000000b3"
)

type pgPreviewCloud string

func (world pgPreviewCloud) RoundTrip(r *http.Request) (*http.Response, error) {
	out := httptest.NewRecorder()
	var body string
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/auth/token":
		body = `{"access_token":"fake-token","expires_in":3600}`
	case r.Method != http.MethodGet:
		panic("preview sent " + r.Method + " " + r.URL.Path)
	default:
		switch r.URL.Path {
		case "/v1/clusters":
			body = `{"clusters":[]}`
		case "/v1/versions":
			body = `{"versions":[{"name":"17"}]}`
		case "/v1/specifications":
			body = `{"specifications":[{"id":"small","cpu":2,"memory":4}]}`
		case "/v1/clusters/" + pgCluster:
			card := map[string]any{"id": pgCluster, "name": "db", "status": "READY", "project_id": pgProject}
			switch world {
			case "multi":
				card["subnet_ids"] = []string{pgSubnet2, pgSubnet1}
			case "legacy", "unreadable":
				card["subnet_id"] = pgSubnet1
			}
			b, _ := json.Marshal(card)
			body = string(b)
		case "/api/v1/availability-zones":
			body = `{"items":[{"id":"` + pgZone1 + `","name":"ru.AZ-1"},{"id":"` + pgZone2 + `","name":"ru.AZ-2"}]}`
		case "/api/v1/subnets":
			body = `{"items":[` +
				`{"id":"` + pgSubnet1 + `","name":"first-main","default":true,"availability_zone":{"id":"` + pgZone1 + `","name":"ru.AZ-1"}},` +
				`{"id":"` + pgSubnet3 + `","name":"app","availability_zone":{"id":"` + pgZone2 + `","name":"ru.AZ-2"}},` +
				`{"id":"` + pgSubnet2 + `","name":"preferred-main","default":true,"availability_zone":{"id":"` + pgZone2 + `","name":"ru.AZ-2"}}]}`
			if world == "unreadable" {
				out.WriteHeader(http.StatusForbidden)
				body = `{"message":"forbidden"}`
			}
			if world == "multiline" {
				body = strings.ReplaceAll(body, "ru.AZ-1", `ru.AZ-1\nsecond line`)
			}
		case "/v3/quotas/usages":
			if r.URL.Query().Get("subject_ids") != pgProject || r.URL.Query().Get("subject_type_codes") != "QUOTA_SUBJECT_TYPE_PROJECT" {
				panic("quota query missing the selected project: " + r.URL.RawQuery)
			}
			switch world {
			case "unreadable":
				out.WriteHeader(http.StatusForbidden)
				body = `{"message":"forbidden"}`
			case "continuation-denied":
				if r.URL.Query().Get("page_token") == "" {
					body = `{"usages":[{"resource_type_code":"cluster-count","individual_limit":"4","individual_usage":"4"}],"next_page_token":"next"}`
				} else {
					out.WriteHeader(http.StatusForbidden)
					body = `{"message":"forbidden"}`
				}
			case "unmapped":
				body = `{"usages":[]}`
			default:
				used := 3
				if world == "exhausted" {
					used = 4
				}
				body = fmt.Sprintf(`{"usages":[{"subject_id":%q,"resource_type_code":"cluster-count","individual_limit":"4","individual_usage":"%d"},`+
					`{"resource_type_code":"cpu","individual_limit":"40","individual_usage":"2"},`+
					`{"resource_type_code":"ram","individual_limit":"80","individual_usage":"8"},`+
					`{"resource_type_code":"disk","individual_limit":"500","individual_usage":"10"}]}`, pgProject, used)
			}
		case "/v3/quotas/resourceTypes":
			body = `{"resource_types":[` +
				`{"code":"cluster-count","product_name":"Evolution Managed PostgreSQL","name":"Инстансы","unit":"шт"},` +
				`{"code":"cpu","product_name":"Evolution Managed PostgreSQL","name":"vCPU","unit":"шт"},` +
				`{"code":"ram","product_name":"Evolution Managed PostgreSQL","name":"RAM","unit":"ГБ"},` +
				`{"code":"disk","product_name":"Evolution Managed PostgreSQL","name":"Объём дисков","unit":"ГБ"}]}`
		default:
			panic("unexpected read " + r.URL.String())
		}
	}
	_, _ = io.WriteString(out, body)
	return out.Result(), nil
}

// cli.Main exits the process. Re-enter the test binary with a private
// transport so CLI and MCP both use their real entry points and clients.
func TestPGPreviewCLIProcess(t *testing.T) {
	world := os.Getenv("EVO_TEST_PG_PREVIEW")
	if world == "" {
		t.Skip("child process for PostgreSQL preview tests")
	}
	httpretry.DefaultBase = pgPreviewCloud(world)
	i18n.SetLang(os.Getenv("EVO_LANG"))
	os.Args = append([]string{"evo"}, os.Args[3:]...) // skip executable, -test.run and --
	cli.Main("test", "", "")
}

func pgCLI(t *testing.T, world, lang, input string, wantExit int, args ...string) (string, string) {
	t.Helper()
	tmp := t.TempDir()
	cmd := exec.CommandContext(t.Context(), os.Args[0], append([]string{"-test.run=^TestPGPreviewCLIProcess$", "--"}, args...)...)
	cmd.Dir = tmp
	cmd.Env = append(os.Environ(),
		"EVO_TEST_PG_PREVIEW="+world, "EVO_LANG="+lang, "EVO_NO_UPDATE_CHECK=1", "CLOUDRU_CONFIG_DIR="+tmp,
		"TMPDIR="+tmp, "TMP="+tmp, "TEMP="+tmp,
		"CLOUDRU_PROJECT_ID="+pgProject, "CLOUDRU_REGION=", "CLOUDRU_PROFILE=",
		"CLOUDRU_KEY_ID=00000000000000000000000000000000", "CLOUDRU_SECRET=00000000000000000000000000000000")
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr, cmd.Stdin = &out, &stderr, strings.NewReader(input)
	err := cmd.Run()
	if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != wantExit {
		t.Fatalf("%v: want exit %d, got %v\nstdout: %s\nstderr: %s", args, wantExit, err, out.String(), stderr.String())
	}
	return out.String(), stderr.String()
}

// Compare the CLI JSON envelope to the actual MCP tools/call result.
// The latter also carries the server's approval request.
func pgSurfaces(t *testing.T, world, verb string, arguments map[string]any, args ...string) (map[string]any, string) {
	t.Helper()
	line := append([]string{"pg", verb}, args...)
	out, _ := pgCLI(t, world, "en", "", 3, append(line, "--json")...)
	var env struct {
		Preview struct{ Details map[string]any }
	}
	if err := json.Unmarshal([]byte(out), &env); err != nil || env.Preview.Details["status"] != "confirmation_required" {
		t.Fatalf("no CLI preview: %s", out)
	}
	params, _ := json.Marshal(map[string]any{"name": "pg_" + verb, "arguments": arguments})
	input := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}` + "\n" +
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":` + string(params) + "}\n"
	raw, _ := pgCLI(t, world, "en", input, 0, "mcp", "--toolsets", "pg")
	var reply struct {
		Result struct{ Content []struct{ Text string } }
	}
	_, call, _ := strings.Cut(raw, "\n")
	if json.Unmarshal([]byte(call), &reply) != nil || len(reply.Result.Content) != 1 {
		t.Fatalf("MCP reply: %s", raw)
	}
	var details map[string]any
	if err := json.Unmarshal([]byte(reply.Result.Content[0].Text), &details); err != nil {
		t.Fatal(err)
	}
	delete(details, "approval")
	if verb == "create" {
		cliID, _ := env.Preview.Details["preview_id"].(string)
		mcpID, _ := details["preview_id"].(string)
		if cliID == "" || mcpID == "" || cliID == mcpID {
			t.Fatal("create previews must have distinct, session-bound IDs")
		}
		delete(details, "preview_id")
		delete(env.Preview.Details, "preview_id")
	}
	if !reflect.DeepEqual(env.Preview.Details, details) {
		t.Fatalf("CLI %v differs from MCP %v", env.Preview.Details, details)
	}
	_, human := pgCLI(t, world, "en", "", 3, line...)
	return details, human
}

func pgContains(t *testing.T, text string, values ...string) {
	t.Helper()
	for _, v := range values {
		if v == "" || !strings.Contains(text, v) {
			t.Errorf("missing %q in %s", v, text)
		}
	}
}

func pgPreviewLine(t *testing.T, preview, label string) string {
	t.Helper()
	var values []string
	for line := range strings.SplitSeq(preview, "\n") {
		if value, ok := strings.CutPrefix(strings.TrimSpace(line), label+":"); ok {
			values = append(values, strings.TrimSpace(value))
		}
	}
	if len(values) != 1 {
		t.Fatalf("want one %q line, got %d in %s", label, len(values), preview)
	}
	return values[0]
}

func TestPGCreatePreviewSurfaces(t *testing.T) {
	for _, tc := range []struct {
		world, reason, ruNote string
		explicit, checked     bool
	}{
		{"available", "sufficient", "хватает", false, true},
		{"exhausted", "insufficient", "недостаточно", false, true},
		{"unreadable", "project_key", "у ключа нет доступа", true, false},
		{"continuation-denied", "not_read", "не удалось прочитать", true, false},
		{"unmapped", "not_mapped", "неполные или неоднозначные данные", true, false},
	} {
		t.Run(tc.world, func(t *testing.T) {
			args := map[string]any{"name": "db", "cpu": 2, "ram": 4}
			line := []string{"db", "--cpu", "2", "--ram", "4"}
			subnetID, subnetName, zoneID, zoneName := pgSubnet2, "preferred-main", pgZone2, "ru.AZ-2"
			if tc.explicit {
				subnetID, subnetName, zoneID, zoneName = pgSubnet1, "first-main", pgZone1, "ru.AZ-1"
				args["subnet_id"] = subnetID
				line = append(line, "--subnet-id", subnetID)
			}
			details, human := pgSurfaces(t, tc.world, "create", args, line...)
			preview := details["preview"].(map[string]any)
			zone, _ := preview["zone"].(map[string]any)
			if tc.world == "unreadable" {
				if zone["id"] != nil && zone["id"] != "" || zone["name"] != nil && zone["name"] != "" {
					t.Errorf("an unreadable subnet acquired a zone: %v", zone)
				}
				warnings, _ := preview["warnings"].([]any)
				if len(warnings) == 0 {
					t.Errorf("no placement warning in %v", preview)
				}
				for _, warning := range warnings {
					pgContains(t, human, warning.(string))
				}
			} else {
				if zone["name"] != zoneName || zone["id"] != zoneID {
					t.Errorf("wrong zone %v for subnet %s", zone, subnetID)
				}
				pgContains(t, human, subnetName, zoneName, zoneID)
			}
			if got := details["will_create"].(map[string]any)["subnet_id"]; got != subnetID {
				t.Errorf("subnet ID %v, want %s", got, subnetID)
			}
			pgContains(t, human, subnetID)
			quota, _ := preview["quota"].(map[string]any)
			note, _ := quota["note"].(string)
			if quota["checked"] != tc.checked || quota["reason"] != tc.reason {
				t.Errorf("quota %v, want checked=%v reason=%s", quota, tc.checked, tc.reason)
			}
			for _, param := range preview["params"].([]any) {
				if param.(map[string]any)["key"] == "quota" {
					t.Errorf("quota duplicated in preview.params: %v", param)
				}
			}
			if got := pgPreviewLine(t, human, "quota"); got != note || note == "" {
				t.Errorf("English quota line %q, want preview.quota.note %q", got, note)
			}
			_, ru := pgCLI(t, tc.world, "ru", "", 3, append([]string{"pg", "create"}, line...)...)
			pgContains(t, pgPreviewLine(t, ru, "квота"), tc.ruNote)
		})
	}
}

func TestPGCreateZoneNameStaysOnOneLine(t *testing.T) {
	args := map[string]any{"name": "db", "cpu": 2, "ram": 4, "subnet_id": pgSubnet1}
	details, human := pgSurfaces(t, "multiline", "create", args, "db", "--cpu", "2", "--ram", "4", "--subnet-id", pgSubnet1)
	const name = "ru.AZ-1\nsecond line"
	zone := details["preview"].(map[string]any)["zone"].(map[string]any)
	if zone["name"] != name || strings.Contains(human, name) {
		t.Errorf("zone name in JSON = %q, human preview = %q", zone["name"], human)
	}
	if got, want := pgPreviewLine(t, human, "zone"), `"ru.AZ-1\nsecond line" (`+pgZone1+")"; got != want {
		t.Errorf("human zone line = %q, want %q", got, want)
	}

	rawArgs, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	_, call := pgCLI(t, "multiline", "en", "", 3, "tools", "call", "pg_create", "--args-json", string(rawArgs))
	var preview struct{ Zone struct{ Name string } }
	line := pgPreviewLine(t, call, "preview")
	if err := json.Unmarshal([]byte(line), &preview); err != nil || preview.Zone.Name != name {
		t.Errorf("tools call preview zone = %q, want %q (decode error %v): %s", preview.Zone.Name, name, err, line)
	}
}

func TestPGDeletePreviewSurfaces(t *testing.T) {
	for _, world := range []string{"multi", "legacy", "unreadable", "missing"} {
		t.Run(world, func(t *testing.T) {
			details, human := pgSurfaces(t, world, "delete", map[string]any{"id": pgCluster}, pgCluster)
			target := details["target"].(map[string]any)
			subnets, _ := target["subnets"].([]any)
			if world == "missing" {
				note, _ := target["placement_note"].(string)
				if len(subnets) != 0 {
					t.Errorf("invented subnets: %v", subnets)
				}
				pgContains(t, human, note)
				return
			}
			if world == "unreadable" {
				if len(subnets) != 1 {
					t.Fatalf("unreadable project subnets: %v", target)
				}
				subnet := subnets[0].(map[string]any)
				note, _ := subnet["note"].(string)
				if subnet["id"] != pgSubnet1 || subnet["zone"] != nil || subnet["name"] != nil {
					t.Errorf("unknown placement: %v", subnet)
				}
				pgContains(t, human, pgSubnet1, note)
				return
			}
			want := map[string][]string{pgSubnet1: {"first-main", pgZone1, "ru.AZ-1"}}
			if world == "multi" {
				want[pgSubnet2] = []string{"preferred-main", pgZone2, "ru.AZ-2"}
			}
			for _, raw := range subnets {
				subnet := raw.(map[string]any)
				id, _ := subnet["id"].(string)
				values := want[id]
				zone, _ := subnet["zone"].(map[string]any)
				if len(values) == 0 || subnet["name"] != values[0] || zone["id"] != values[1] || zone["name"] != values[2] {
					t.Fatalf("unexpected subnet: %v", subnet)
				}
				pgContains(t, human, append(values, id)...)
				delete(want, id)
			}
			if len(want) != 0 {
				t.Errorf("missing subnets: %v", want)
			}
		})
	}
}

func TestPGCreateSubnetHelp(t *testing.T) {
	for lang, sentence := range map[string]string{
		"en": "No subnet_id: prefer the main subnet of the profile's zone or, if unset, of an open zone with a project subnet (ru.AZ-2 first).",
		"ru": "Без --subnet-id evo предпочитает основную подсеть зоны профиля. Если зона профиля не задана, evo выбирает открытую зону с подсетью проекта, начиная с ru.AZ-2, и предпочитает её основную подсеть.",
	} {
		t.Run(lang, func(t *testing.T) {
			help, _ := pgCLI(t, "available", lang, "", 0, "pg", "create", "--help")
			describe, _ := pgCLI(t, "available", lang, "", 0, "tools", "describe", "pg_create")
			pgContains(t, help, sentence)
			pgContains(t, describe, sentence)
		})
	}
}
