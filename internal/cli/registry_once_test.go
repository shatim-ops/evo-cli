// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

// Exercise the entire startup path, including the language choice, catalog
// selection and the server's own registry on stdio.
func TestRegistry_BuiltOnceARun(t *testing.T) {
	setupCLI(t)
	fixture := mountFixture(t)
	t.Setenv("EVO_LANG", "")
	for _, lang := range []string{i18n.RU, i18n.EN} {
		// A successful catalog goes straight through NewWithExternal.
		for _, tc := range []struct {
			args     []string
			newCalls uint64
			loads    int32
			exit     int
		}{
			{[]string{"--help"}, 1, 0, 0},
			{[]string{"tools", "list", "--json"}, 1, 0, 0},
			{[]string{"tools", "describe", "vm_list"}, 1, 0, 0},
			{[]string{"agent", "skill", "--group", "vm"}, 1, 0, 0},
			{[]string{"vm", "list", "--help"}, 1, 0, 0},
			{[]string{"__complete", "tools", "describe", ""}, 1, 0, 0},
			{[]string{"mcp"}, 1, 0, 0},
			{[]string{"mcp", "--help"}, 1, 0, 0},
			{[]string{"mcp", "healthcheck", "--url", "invalid"}, 1, 0, 1},
			{[]string{"mcp", "--modules", "catalog", "--toolsets", "widget"}, 0, 1, 0},
			{[]string{"--modules", "catalog", "tools", "list", "--json"}, 0, 1, 0},
			{[]string{"--modules=bad", "version"}, 1, 1, 0},
			{[]string{"--lang", lang, "--help"}, 1, 0, 0},
			{[]string{"--lang=" + lang, "mcp"}, 1, 0, 0},
		} {
			t.Run(lang+"/"+strings.Join(tc.args, " "), func(t *testing.T) {
				t.Setenv("CLOUDRU_LANG", lang)
				i18n.SetLang(lang)
				loads := fixture.loads.Load()
				calls, builds := tools.NewCalls.Load(), tools.RegistryBuilds.Load()
				code, _, stderr := runCLI(t, "", tc.args...)
				calls, builds = tools.NewCalls.Load()-calls, tools.RegistryBuilds.Load()-builds
				loads = fixture.loads.Load() - loads
				t.Logf("tools.New=%d builds=%d exit=%d", calls, builds, code)
				if calls != tc.newCalls || builds != 1 || loads != tc.loads {
					t.Errorf("want %d calls to tools.New, one registry and %d catalog loads, got %d, %d and %d",
						tc.newCalls, tc.loads, calls, builds, loads)
				}
				if code != tc.exit {
					t.Errorf("exit %d, want %d: %s", code, tc.exit, stderr)
				}
			})
		}
	}
}

func TestLangStartup(t *testing.T) {
	setupCLI(t)
	defer i18n.SetLang(i18n.Lang())
	for _, tc := range []struct {
		evo, cloud, args string
		code             int
		lang             string
	}{
		{"ru", "", "--help", 0, "ru"},
		{"en", "", "-h", 0, "en"},
		{"en", "ru", "mcp -h", 0, "ru"},
		{"ru", "en", "mcp --help", 0, "en"},
		{"", "en", "--lang ru vm list -h", 0, "ru"},
		{"", "ru", "vm list --lang=en --help", 0, "en"},
		{"", "en", "--lang=ru mcp --help", 0, "ru"},
		{"", "ru", "mcp healthcheck --lang en --url invalid", 1, "en"},
		{"", "ru", "mcp healthcheck --url invalid", 1, "ru"},
		{"", "ru", "--profile mcp vm list", 2, "ru"},
		{"", "ru", "--profile mcp vm list --help", 0, "ru"},
		{"", "ru", "--profile mcp mcp --bogus", 1, "en"},
		{"", "ru", "--lang ru mcp --auth", 1, "en"},
		{"", "ru", "--lang ru --json vm list --bogus", 1, "en"},
		{"", "ru", "--help -- --lang en --profile mcp", 0, "ru"},
		{"", "ru", "-- mcp --lang=en", 1, "ru"},
		{"", "en", "vm list --name --lang=ru --help", 0, "en"},
		{"", "ru", "--profile --lang=en vm list --help", 0, "ru"},
		{"", "ru", "--lang en --lang=ru -h", 0, "ru"},
		{"", "en", "--lang invalid-value --help", 1, "en"},
		{"", "ru", "--lang", 1, "ru"},
	} {
		t.Run(tc.args, func(t *testing.T) {
			t.Setenv("EVO_LANG", tc.evo)
			t.Setenv("CLOUDRU_LANG", tc.cloud)
			i18n.SetLang(i18n.EN)
			if tc.lang == i18n.EN {
				i18n.SetLang(i18n.RU)
			}
			code, out, stderr := runCLI(t, "", strings.Fields(tc.args)...)
			text := out + stderr
			if code != tc.code || text == "" || hasCyrillic(text) != (tc.lang == i18n.RU) || strings.Contains(text, "invalid-value") {
				t.Fatalf("want exit %d in %s, got %d: %.300s", tc.code, tc.lang, code, text)
			}
		})
	}
}
