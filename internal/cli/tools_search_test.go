// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

const searchMarker = "private-marker-938251"

func TestToolsSearch(t *testing.T) {
	setupCLI(t)
	for _, query := range []string{"DISK_resize", "  DiSk   RESIZE ", "shrink", "УВЕЛИЧИТЬ диск", "загрузочный partition"} {
		code, out, stderr := runCLI(t, "", "tools", "list", "--search", query, "--group", "disk", "--json")
		var list []toolInfo
		if code != 0 || json.Unmarshal([]byte(out), &list) != nil ||
			!slices.ContainsFunc(list, func(info toolInfo) bool { return info.Name == "disk_resize" }) {
			t.Errorf("%q: exit %d: %s%s", query, code, out, stderr)
		}
		for _, info := range list {
			if info.Group != "disk" {
				t.Errorf("%q matched %s in %s", query, info.Name, info.Group)
			}
		}
	}
	for _, args := range [][]string{{"--search", "disk_resize", "--group", "vm"}, {"--search", "disk " + searchMarker}} {
		code, out, stderr := runCLI(t, "", append([]string{"tools", "list", "--json"}, args...)...)
		if code != 0 || strings.TrimSpace(out) != "[]" || stderr != "" {
			t.Errorf("%q: exit %d: %s%s", args, code, out, stderr)
		}
	}
	if code, _, _ := runCLI(t, "", "tools", "list", "--group", "unknown", "--search", "disk"); code != 1 {
		t.Errorf("unknown group: exit %d", code)
	}
}

func TestToolsSearchAndFieldLanguages(t *testing.T) {
	setupCLI(t)
	defer i18n.SetLang(i18n.Lang())
	for _, tc := range []struct{ lang, empty, required, description string }{
		{i18n.EN, "No matching tools.", "Required: yes", "New size in GB"},
		{i18n.RU, "Подходящих инструментов не найдено.", "Обязательное поле: да", "Новый размер"},
	} {
		i18n.SetLang(tc.lang)
		code, out, stderr := runCLI(t, "", "tools", "list", "--search", searchMarker)
		if code != 0 || strings.TrimSpace(out) != tc.empty || stderr != "" {
			t.Errorf("%s: exit %d: %s%s", tc.lang, code, out, stderr)
		}
		code, out, stderr = runCLI(t, "", "tools", "describe", "disk_resize", "--field", "size_gb")
		if code != 0 || !strings.Contains(out, "size_gb") || !strings.Contains(out, "integer") ||
			!strings.Contains(out, tc.required) || !strings.Contains(out, tc.description) {
			t.Errorf("%s: exit %d: %s%s", tc.lang, code, out, stderr)
		}
	}
}

func TestToolsDescribeField(t *testing.T) {
	out, stderr, code := execCLI(t, "tools", "describe", "disk_resize", "--field", "size_gb", "--json")
	var got struct {
		Tool, Field, Type, Description string
		Required                       bool
		Schema                         map[string]any
	}
	if code != 0 || json.Unmarshal([]byte(out), &got) != nil ||
		got.Tool != "disk_resize" || got.Field != "size_gb" || !got.Required || got.Type != "integer" ||
		got.Description == "" || got.Schema["description"] != got.Description || strings.Contains(out, "confirmed") {
		t.Fatalf("field JSON: exit %d: %s%s", code, out, stderr)
	}
	// The real targets schema describes objects but does not declare id.
	for _, tc := range []struct{ tool, field, typ string }{{"ca_deploy", "env", "object"}, {"tg_create", "targets", "array of object"}} {
		out, stderr, code := execCLI(t, "tools", "describe", tc.tool, "--field", tc.field)
		if code != 0 || !strings.Contains(out, tc.typ) || !strings.Contains(out, "additionalProperties") {
			t.Errorf("%s: exit %d: %s%s", tc.field, code, out, stderr)
		}
	}
}

func TestToolsSearchAndFieldRefusals(t *testing.T) {
	setupCLI(t)
	check := func(args ...string) {
		t.Helper()
		for _, extra := range [][]string{nil, {"--json"}} {
			code, out, stderr := runCLI(t, "", append(args, extra...)...)
			if code != 1 || out != "" || stderr == "" ||
				(len(extra) != 0 && !strings.Contains(stderr, "USAGE")) ||
				strings.Contains(out+stderr, searchMarker) || strings.Contains(stderr, "confirmed") {
				t.Errorf("%q: exit %d: %s%s", args, code, out, stderr)
			}
			if args[1] == "describe" && args[4] == searchMarker && !strings.Contains(stderr, "evo tools describe disk_resize") {
				t.Errorf("missing hint: %s", stderr)
			}
		}
	}
	for _, query := range []string{"", "   ", "\t"} {
		check("tools", "list", "--search", query)
	}
	for _, path := range []string{
		"", "  ", "confirmed", "confirmed." + searchMarker, searchMarker,
		"." + searchMarker, searchMarker + ".", "a.." + searchMarker, "a " + searchMarker, "a\x1b" + searchMarker, "size_gb[]",
		strings.Repeat("a.", 16) + searchMarker, strings.Repeat("a", 256) + searchMarker,
	} {
		check("tools", "describe", "disk_resize", "--field", path)
	}
	check("tools", "describe", "tg_create", "--field", "targets.id")
	check("tools", "describe", "ca_deploy", "--field", "env."+searchMarker)
}

// Install a fixture only in this registry. No shared tool schemas are mutated.
func runCatalogFixture(t *testing.T, tool tools.Tool, args ...string) (string, error) {
	t.Helper()
	reg := tools.New(nil)
	reg.Tools()[0] = tool
	cmd := newToolsCmd(reg)
	old := flagJSON
	defer func() { flagJSON = old }()
	cmd.PersistentFlags().BoolVar(&flagJSON, "json", false, "")
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	cmd.SetArgs(args)
	err := cmd.ExecuteContext(withRegistry(context.Background(), reg))
	return out.String(), err
}

func TestToolsDescribeFieldNested(t *testing.T) {
	type schema = map[string]any
	const unsafeText = "visible\x1b[31m\nspoof"
	leaf := schema{"type": "integer", "description": unsafeText, "default": 0, "enum": []int{0, 1}, "minimum": 0, "maximum": 1}
	item := schema{"type": "object", "properties": schema{"port": leaf, unsafeText: schema{"type": "string", "description": unsafeText}}, "required": []any{42, "port"}}
	targets := schema{"type": "array", "description": unsafeText, "items": item, "minItems": 1}
	cfg := schema{"type": "object", "properties": schema{"targets": targets}, "required": []string{"targets"}}
	tool := tools.Tool{Name: "sample", Group: "fixture", InputSchema: schema{"properties": schema{
		"cfg":    cfg,
		"broken": true,
		"badobj": schema{"properties": 42},
		"badarr": schema{"type": "array", "items": "oops"},
	}}}
	for _, path := range []string{"cfg.targets.port", "cfg.targets[].port", "cfg.targets"} {
		out, err := runCatalogFixture(t, tool, "describe", "sample", "--field", path, "--json")
		var got struct {
			Field, Description, Type string
			Required                 bool
		}
		if err != nil || json.Unmarshal([]byte(out), &got) != nil || !got.Required ||
			got.Description != unsafeText || got.Field != path || (strings.HasSuffix(path, "port") && got.Type != "integer") {
			t.Errorf("%s: %v: %s", path, err, out)
		}
	}
	for path, want := range map[string][]string{
		"cfg":              {"targets", "array of object"},
		"cfg.targets":      {"array of object", "port", "minItems", "visible spoof"},
		"cfg.targets.port": {"default: 0", "enum: [0,1]", "minimum: 0", "maximum: 1", "visible spoof"},
	} {
		out, err := runCatalogFixture(t, tool, "describe", "sample", "--field", path)
		if err != nil || strings.Contains(out, "\x1b") || strings.Contains(out, "\nspoof") {
			t.Errorf("%s: %v: %q", path, err, out)
		}
		for _, s := range want {
			if !strings.Contains(out, s) {
				t.Errorf("%s: missing %q in %q", path, s, out)
			}
		}
	}
	for _, path := range []string{"broken", "badobj.id", "badarr.id", "cfg[].targets", "cfg.targets.unknown"} {
		if out, err := runCatalogFixture(t, tool, "describe", "sample", "--field", path); clerrors.ExitCode(err) != 1 {
			t.Errorf("%s: %v: %s", path, err, out)
		}
	}
}

func TestToolsDescribeFieldLimits(t *testing.T) {
	type schema = map[string]any
	for _, tc := range []struct {
		depth, length int
		valid         bool
	}{{16, 256, true}, {16, 257, false}, {17, 256, false}} {
		field := schema{"type": "string"}
		name := strings.Repeat("x", tc.length-2*(tc.depth-1))
		root := schema{"type": "object", "properties": schema{name: field}}
		for i := 1; i < tc.depth; i++ {
			root = schema{"type": "object", "properties": schema{"a": root}}
		}
		path := strings.Repeat("a.", tc.depth-1) + name
		out, err := runCatalogFixture(t, tools.Tool{Name: "sample", InputSchema: root}, "describe", "sample", "--field", path)
		if (err == nil) != tc.valid {
			t.Errorf("depth %d length %d: %v: %s", tc.depth, tc.length, err, out)
		}
	}
}

func TestToolsSearchSanitizesCatalog(t *testing.T) {
	tool := tools.Tool{Name: "demo\nspoof", Group: "fixture\x1b[31m", Description: "catalog\x1b[31m\nspoof", ShortRU: "Сводка", DescriptionRU: "Подробности"}
	out, err := runCatalogFixture(t, tool, "list", "--search", "fixture сводка подробности")
	if err != nil || strings.Contains(out, "\x1b") || strings.Contains(out, "\nspoof") || !strings.Contains(out, "demo spoof") || !strings.Contains(out, "catalog spoof") {
		t.Errorf("%v: %q", err, out)
	}
}
