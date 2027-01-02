// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/shatim-ops/evo-cli/internal/gatewayworld"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

// Exercise the entire startup path, including the language choice, catalog
// selection and the server's own registry on stdio.
func TestRegistry_BuiltOnceARun(t *testing.T) {
	setupCLI(t)
	fixture := mountFixture(t)
	t.Setenv("CLOUDRU_PROJECT_ID", gatewayworld.A)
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
			{[]string{"vm", "list", "--name", "--modules=catalog", "--help"}, 1, 0, 0},
			{[]string{"vm", "list", "--public-ip", "--modules=catalog", "--help"}, 0, 1, 0},
			{[]string{"--modules", "catalog", "widget", "item-get", "X"}, 0, 1, 0},
			{[]string{"--modules", "catalog", "mcp", "--toolsets", "widget"}, 0, 1, 0},
			{[]string{"--profile", "mcp", "vm", "list", "--help"}, 1, 0, 0},
			{[]string{"--help", "--", "mcp"}, 1, 0, 0},
			{[]string{"--", "mcp"}, 1, 0, 1},
		} {
			t.Run(lang+"/"+strings.Join(tc.args, " "), func(t *testing.T) {
				previous := i18n.Lang()
				t.Cleanup(func() { i18n.SetLang(previous) })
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

// A word that looks like "mcp" can also be a flag value. Keep the
// probe's flag definitions in sync without binding it to CLI state.
func TestLangProbeRootFlags(t *testing.T) {
	root := newRootCmd()
	root.InitDefaultHelpFlag()
	flagProfile, flagJSON = "chosen", true
	t.Cleanup(func() { flagProfile, flagJSON = "", false })
	probe := &cobra.Command{Use: "evo"}
	probeRootFlags(probe)
	if flagProfile != "chosen" || !flagJSON {
		t.Fatal("language probe reset global flags")
	}
	root.Flags().VisitAll(func(f *pflag.Flag) {
		p := probe.Flags().Lookup(f.Name)
		if p == nil || p.Shorthand != f.Shorthand || p.Value.Type() != f.Value.Type() || p.NoOptDefVal != f.NoOptDefVal || p.DefValue != f.DefValue {
			t.Errorf("probe definition differs for --%s", f.Name)
		}
	})
	probe.Flags().VisitAll(func(f *pflag.Flag) {
		if root.Flags().Lookup(f.Name) == nil {
			t.Errorf("extra flag --%s in probe", f.Name)
		}
	})
}

func TestLangStartup(t *testing.T) {
	setupCLI(t)
	for _, lang := range []string{i18n.RU, i18n.EN} {
		for _, tc := range []struct {
			args    string
			exit    int
			english bool
		}{
			{"--help", 0, false},
			{"mcp -h", 0, false},
			{"mcp --help", 0, false},
			{"mcp healthcheck --url invalid", 1, false},
			{"--profile mcp vm list", 2, false},
			{"--profile mcp vm list --help", 0, false},
			{"--help -- mcp", 0, false},
			{"-- mcp", 1, false},
			{"--profile mcp mcp --bogus", 1, true},
			{"mcp --auth", 1, true},
			{"--json vm list --bogus", 1, true},
		} {
			t.Run(lang+"/"+tc.args, func(t *testing.T) {
				previous := i18n.Lang()
				t.Cleanup(func() { i18n.SetLang(previous) })
				// Changing the environment after i18n.init must not override SetLang.
				t.Setenv("EVO_LANG", i18n.EN)
				i18n.SetLang(lang)
				code, out, stderr := runCLI(t, "", strings.Fields(tc.args)...)
				wantRU := !tc.english && lang == i18n.RU
				if code != tc.exit || out+stderr == "" || hasCyrillic(out+stderr) != wantRU {
					t.Fatalf("want exit %d, Russian=%t, got %d: %.300s", tc.exit, wantRU, code, out+stderr)
				}
			})
		}
	}
}

func TestLangMCPCommand(t *testing.T) {
	russianCLI(t)
	for _, tc := range []struct {
		args   string
		server bool
	}{
		{"--profile mcp vm list", false},
		{"--modules mcp", false},
		{"--region mcp version", false},
		{"--project-id mcp version", false},
		{"-- mcp", false},
		{"mcp --help", false},
		{"mcp healthcheck", false},
		{"--modules catalog -y mcp", true},
		{"--verbose --no-color mcp", true},
	} {
		lang, server := startupLanguage(strings.Fields(tc.args))
		if server != tc.server || (lang == i18n.EN) != tc.server {
			t.Errorf("%s: language %s, server %t, want server %t", tc.args, lang, server, tc.server)
		}
	}
}
