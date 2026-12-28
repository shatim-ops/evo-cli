// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)

// D6 / #2410: synthetic credential values in flags placed before the kubectl
// command never appear anywhere in the refusal across MCP HTTP, MCP stdio,
// CLI human mode and CLI --json; the argument position and safe next step
// are reported, and EVO_LANG=ru / en follow D6.
func TestD6_KubectlRefusal_FlagsBeforeCommand_CLIAndMCP(t *testing.T) {
	const (
		tokMarker = "SYNTH_KUBE_TOK_2410A"
		nsMarker  = "SYNTH_KUBE_NS_2410B"
	)
	assertClean := func(t *testing.T, where, text string) {
		t.Helper()
		up := strings.ToUpper(text)
		if strings.Contains(up, "SYNTH_KUBE_") {
			t.Errorf("%s: synthetic marker leaked in response:\n%s", where, text)
		}
	}

	oldLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(oldLang) })

	for _, lang := range []string{i18n.RU, i18n.EN} {
		t.Run(lang, func(t *testing.T) {
			i18n.SetLang(lang)
			w, _ := withJSONWorld(t)
			srv := parityServers(t)

			// 1. MCP HTTP (default and --allow-secret-export): word 1 is a flag,
			// safe next step "put the kubectl command first, flags after it".
			for _, rawArgs := range []string{
				"--token=" + tokMarker + " get pods",
				"-n " + nsMarker + " --kubeconfig=" + tokMarker + " get pods",
				"-s" + tokMarker + " get pods",
			} {
				callArgs := map[string]any{"cluster_id": addonClusterID, "args": rawArgs}
				for name, ts := range map[string]string{
					"mcp http":        mustMarshal(t, httpDetails(t, srv.http, "k8s_kubectl", callArgs)),
					"mcp http export": mustMarshal(t, httpDetails(t, srv.export, "k8s_kubectl", callArgs)),
				} {
					assertClean(t, name+" ("+rawArgs+")", ts)
					if !strings.Contains(ts, "word 1") || !strings.Contains(ts, "put the kubectl command first, flags after it") {
						t.Errorf("%s (%q): missing position or next step: %s", name, rawArgs, ts)
					}
					if hasCyrillicText(ts) {
						t.Errorf("%s (%q): unexpected Cyrillic in MCP HTTP response: %s", name, rawArgs, ts)
					}
				}
				forgetRun(w)
			}

			// 2. CLI human, CLI --json, and MCP stdio: connection flags before the
			// command at word 1 and word 3, plus --json=<secret> after <cluster-id>.
			cliCases := []struct {
				argv      []string
				posEN     string
				posRU     string
				stepEN    string
				stepRU    string
				mcpRawArg string
			}{
				{
					argv:      []string{"k8s", "kubectl", addonClusterID, "--token=" + tokMarker, "get", "pods"},
					posEN:     "word 1",
					posRU:     "аргумент 1",
					stepEN:    "omit --token",
					stepRU:    "уберите --token",
					mcpRawArg: "--token=" + tokMarker + " get pods",
				},
				{
					argv:      []string{"k8s", "kubectl", addonClusterID, "-n", nsMarker, "--kubeconfig=" + tokMarker, "get", "pods"},
					posEN:     "word 3",
					posRU:     "аргумент 3",
					stepEN:    "omit --kubeconfig",
					stepRU:    "уберите --kubeconfig",
					mcpRawArg: "-n " + nsMarker + " --kubeconfig=" + tokMarker + " get pods",
				},
				{
					argv:      []string{"k8s", "kubectl", addonClusterID, "--kuberc=" + tokMarker, "get", "pods"},
					posEN:     "word 1",
					posRU:     "аргумент 1",
					stepEN:    "omit --kuberc",
					stepRU:    "уберите --kuberc",
					mcpRawArg: "--kuberc=" + tokMarker + " get pods",
				},
				{
					argv:   []string{"k8s", "kubectl", addonClusterID, "--json=" + tokMarker, "get", "pods"},
					posEN:  "word 1",
					posRU:  "аргумент 1",
					stepEN: "Put evo flags first",
					stepRU: "Флаги evo ставьте первыми",
				},
			}

			for _, tc := range cliCases {
				// Restore language before each CLI run (MCP calls force EN on the process).
				i18n.SetLang(lang)
				code, stdout, stderr := runCLI(t, "", tc.argv...)
				combined := stdout + stderr
				assertClean(t, "cli human", combined)
				if code != clerrors.ExitCode(clerrors.New(clerrors.CodeUsage, "", "")) {
					t.Errorf("cli human %v: exit %d, want USAGE (1): %s", tc.argv, code, combined)
				}
				if lang == i18n.RU {
					if !strings.Contains(combined, tc.posRU) || !strings.Contains(combined, tc.stepRU) || !hasCyrillicText(combined) {
						t.Errorf("cli human ru %v: want %q and %q in Russian:\n%s", tc.argv, tc.posRU, tc.stepRU, combined)
					}
				} else {
					if !strings.Contains(combined, tc.posEN) || !strings.Contains(combined, tc.stepEN) || hasCyrillicText(combined) {
						t.Errorf("cli human en %v: want %q and %q in English:\n%s", tc.argv, tc.posEN, tc.stepEN, combined)
					}
				}
				forgetRun(w)

				// CLI --json is always English (D6), even when EVO_LANG=ru.
				i18n.SetLang(lang)
				jCode, jOut, jErr := runCLI(t, "", append([]string{"--json"}, tc.argv...)...)
				jCombined := jOut + jErr
				assertClean(t, "cli --json", jCombined)
				if jCode != 1 || jOut != "" {
					t.Errorf("cli --json %v: exit %d, stdout %q, stderr %q", tc.argv, jCode, jOut, jErr)
				}
				je := lastJSONError(t, jErr)
				if je.Reason != clerrors.CodeUsage || !strings.Contains(je.Message+" "+je.Hint, tc.posEN) || !strings.Contains(je.Message+" "+je.Hint, tc.stepEN) {
					t.Errorf("cli --json %v: want %q and %q in %+v", tc.argv, tc.posEN, tc.stepEN, je)
				}
				if hasCyrillicText(jCombined) {
					t.Errorf("cli --json (%s) %v: Cyrillic in --json output (violates D6):\n%s", lang, tc.argv, jCombined)
				}
				forgetRun(w)

				if tc.mcpRawArg != "" {
					i18n.SetLang(lang)
					reqBytes, _ := json.Marshal(map[string]any{
						"jsonrpc": "2.0",
						"id":      1,
						"method":  "tools/call",
						"params": map[string]any{
							"name": "k8s_kubectl",
							"arguments": map[string]any{
								"cluster_id": addonClusterID,
								"args":       tc.mcpRawArg,
							},
						},
					})
					mCode, mOut, mErr := runCLI(t, stdioInit+string(reqBytes)+"\n", "mcp")
					raw := mOut + mErr
					if mCode != 0 {
						t.Fatalf("evo mcp (%s) exit %d: %s", lang, mCode, raw)
					}
					assertClean(t, "mcp stdio", raw)
					if !strings.Contains(raw, tc.posEN) || !strings.Contains(raw, tc.stepEN) || hasCyrillicText(raw) {
						t.Errorf("mcp stdio (%s) %q: want %q and %q in English:\n%s", lang, tc.mcpRawArg, tc.posEN, tc.stepEN, raw)
					}
					forgetRun(w)
				}
			}
		})
	}
}

// D114 / #2465: synthetic markers passed via set and values to k8s_helm are
// masked across preview, error and success on CLI (human and --json) and MCP
// (stdio and HTTP), while helm itself receives the real unmasked values and
// benign diagnostic text remains intact.
func TestD114_HelmMasksSetAndValues_CLIAndMCP(t *testing.T) {
	const (
		mSetPass = "SYNTH_HELM_SETPASS_2465A"
		mSetURL  = "SYNTH_HELM_SETURL_2465B"
		mValPass = "SYNTH_HELM_VALPASS_2465C"
		mValURL  = "SYNTH_HELM_VALURL_2465D"
		benign   = "1.27.4-alpine"
	)
	markers := []string{mSetPass, mSetURL, mValPass, mValURL}
	assertNoMarker := func(t *testing.T, where, text string) {
		t.Helper()
		for _, mk := range markers {
			if strings.Contains(text, mk) {
				t.Errorf("%s: marker %q leaked in output:\n%s", where, mk, text)
			}
		}
	}

	w, _ := withJSONWorld(t)
	recFile := filepath.Join(t.TempDir(), "helm-received.txt")
	modeFile := filepath.Join(t.TempDir(), "helm-mode.txt")
	putFakeKubeHelper(t, fakeKubeConfig{
		RecordFile:  recFile,
		ReadDashF:   true,
		ModeFile:    modeFile,
		DefaultMode: "ok",
		IncludeArgs: true,
		FailPrefix:  "Error: UPGRADE FAILED: Invalid value: ",
		OKPrefix:    "STATUS: deployed (",
		OKSuffix:    ")",
	})
	srv := parityServers(t)

	valuesYAML := "db:\n  password: " + mValPass + "\ndsn: redis://:" + mValURL + "@cache.example.com:6379/0\nimage:\n  tag: " + benign + "\n"
	mcpArgs := func(confirmed bool) map[string]any {
		m := map[string]any{
			"cluster_id": addonClusterID,
			"action":     "install",
			"release":    "web",
			"chart":      "bitnami/nginx",
			"namespace":  "app",
			"values":     valuesYAML,
			"set": []any{
				"auth.rootPassword=" + mSetPass,
				"databaseUrl=postgres://app:" + mSetURL + "@db.example.com:5432/app",
			},
		}
		if confirmed {
			m["confirmed"] = true
		}
		return m
	}
	cliBase := []string{
		"k8s", "helm", addonClusterID, "install",
		"--release", "web",
		"--chart", "bitnami/nginx",
		"--namespace", "app",
		"--values", valuesYAML,
		"--set", "auth.rootPassword=" + mSetPass,
		"--set", "databaseUrl=postgres://app:" + mSetURL + "@db.example.com:5432/app",
	}

	// 1. Preview across CLI (--dry-run, human & --json) and MCP (confirmed=false, stdio & HTTP).
	for _, extra := range [][]string{{"--dry-run"}, {"--dry-run", "--json"}} {
		code, out, errOut := runCLI(t, "", append(append([]string{}, extra...), cliBase...)...)
		if code != 0 {
			t.Fatalf("cli preview %v: exit %d, out=%s, err=%s", extra, code, out, errOut)
		}
		assertNoMarker(t, "cli preview "+strings.Join(extra, " "), out+errOut)
		forgetRun(w)
	}
	assertNoMarker(t, "mcp stdio preview", string(stdioRaw(t, srv.stdio, "k8s_helm", mcpArgs(false))))
	forgetRun(w)
	assertNoMarker(t, "mcp http preview", mustMarshal(t, httpDetails(t, srv.http, "k8s_helm", mcpArgs(false))))
	forgetRun(w)

	// 2. Error response quoting set & values across CLI (human & --json) and MCP (stdio & HTTP).
	if err := os.WriteFile(modeFile, []byte("fail"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, extra := range [][]string{{"--yes"}, {"--json", "--yes"}} {
		code, out, errOut := runCLI(t, "", append(append([]string{}, extra...), cliBase...)...)
		if code == 0 {
			t.Fatalf("cli fail %v: expected non-zero exit, got 0: %s %s", extra, out, errOut)
		}
		combined := out + errOut
		assertNoMarker(t, "cli fail "+strings.Join(extra, " "), combined)
		if !strings.Contains(combined, "UPGRADE FAILED") || !strings.Contains(combined, benign) || !strings.Contains(combined, "[redacted]") {
			t.Errorf("cli fail %v: missing diagnostic framing or mask:\n%s", extra, combined)
		}
		forgetRun(w)
	}
	stdioFail := string(stdioRaw(t, srv.stdio, "k8s_helm", mcpArgs(true)))
	assertNoMarker(t, "mcp stdio fail", stdioFail)
	if !strings.Contains(stdioFail, "UPGRADE FAILED") || !strings.Contains(stdioFail, benign) || !strings.Contains(stdioFail, "[redacted]") {
		t.Errorf("mcp stdio fail: missing diagnostic framing or mask:\n%s", stdioFail)
	}
	forgetRun(w)
	for name, srvURL := range map[string]string{
		"mcp http fail":        mustMarshal(t, httpDetails(t, srv.http, "k8s_helm", mcpArgs(true))),
		"mcp http export fail": mustMarshal(t, httpDetails(t, srv.export, "k8s_helm", mcpArgs(true))),
	} {
		assertNoMarker(t, name, srvURL)
		if !strings.Contains(srvURL, "UPGRADE FAILED") || !strings.Contains(srvURL, benign) || !strings.Contains(srvURL, "[redacted]") {
			t.Errorf("%s: missing diagnostic framing or mask:\n%s", name, srvURL)
		}
		forgetRun(w)
	}

	// 3. Success response across CLI (human & --json) and MCP (stdio & HTTP),
	// verifying helm received the real unmasked secrets while output is masked.
	if err := os.WriteFile(modeFile, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, extra := range [][]string{{"--yes"}, {"--json", "--yes"}} {
		_ = os.Remove(recFile)
		code, out, errOut := runCLI(t, "", append(append([]string{}, extra...), cliBase...)...)
		if code != 0 {
			t.Fatalf("cli ok %v: exit %d, out=%s, err=%s", extra, code, out, errOut)
		}
		combined := out + errOut
		assertNoMarker(t, "cli ok "+strings.Join(extra, " "), combined)
		if !strings.Contains(combined, "STATUS: deployed") || !strings.Contains(combined, benign) || !strings.Contains(combined, "[redacted]") {
			t.Errorf("cli ok %v: missing deployed status or mask:\n%s", extra, combined)
		}
		gotDisk, err := os.ReadFile(recFile)
		if err != nil {
			t.Fatal(err)
		}
		for _, mk := range markers {
			if !strings.Contains(string(gotDisk), mk) {
				t.Errorf("cli ok %v: helm did not receive unmasked marker %q", extra, mk)
			}
		}
		forgetRun(w)
	}

	stdioOK := string(stdioRaw(t, srv.stdio, "k8s_helm", mcpArgs(true)))
	assertNoMarker(t, "mcp stdio ok", stdioOK)
	if !strings.Contains(stdioOK, "STATUS: deployed") || !strings.Contains(stdioOK, "[redacted]") {
		t.Errorf("mcp stdio ok: %s", stdioOK)
	}
	forgetRun(w)

	httpOK := mustMarshal(t, httpDetails(t, srv.http, "k8s_helm", mcpArgs(true)))
	assertNoMarker(t, "mcp http ok", httpOK)
	if !strings.Contains(httpOK, "STATUS: deployed") || !strings.Contains(httpOK, "[redacted]") {
		t.Errorf("mcp http ok: %s", httpOK)
	}
	forgetRun(w)
}

func mustMarshal(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// D114 / #2465: CLI --set (and evo tools call --arg set=...) preserves escaped
// commas (\,) and brace lists ({...}) in helm's argv without splitting them,
// masks the full secrets (including tails after commas) in errors and output,
// and keeps diagnostic text intact.
func TestD114_HelmCLISetPreservesEscapedCommaAndBraces(t *testing.T) {
	const (
		commaHead = "SYNTH_ESC_HEAD_2465"
		commaTail = "SYNTH_ESC_TAIL_2465"
		braceA    = "SYNTH_BRACE_A_2465"
		braceB    = "SYNTH_BRACE_B_2465"
		benign    = "ClusterIP-diag"
	)
	escSet := `auth.password=` + commaHead + `\,` + commaTail
	braceSet := `auth.passwords={` + braceA + `,` + braceB + `}`
	benignSet := `service.type=` + benign

	w, _ := withJSONWorld(t)
	argvFile := filepath.Join(t.TempDir(), "helm-argv.txt")
	modeFile := filepath.Join(t.TempDir(), "helm-set-mode.txt")
	putFakeKubeHelper(t, fakeKubeConfig{
		RecordFile:   argvFile,
		RecordPrefix: "ARG:",
		ModeFile:     modeFile,
		DefaultMode:  "fail",
		IncludeArgs:  true,
		FailPrefix:   "Error: CHART RENDER FAILED: ",
		FailSuffix:   " (" + commaHead + "," + commaTail + ")",
		OKPrefix:     "STATUS: deployed ",
		OKSuffix:     " (" + commaHead + "," + commaTail + ")",
	})

	checkArgv := func(t *testing.T, label string) {
		t.Helper()
		b, err := os.ReadFile(argvFile)
		if err != nil {
			t.Fatalf("%s: read argv: %v", label, err)
		}
		got := string(b)
		for _, wantLine := range []string{"ARG:" + escSet + "\n", "ARG:" + braceSet + "\n", "ARG:" + benignSet + "\n"} {
			if !strings.Contains(got, wantLine) {
				t.Errorf("%s: helm argv lost unsplit --set item %q:\n%s", label, strings.TrimSpace(wantLine), got)
			}
		}
	}
	checkNoLeak := func(t *testing.T, label, text string) {
		t.Helper()
		for _, sub := range []string{commaHead, commaTail, braceA, braceB} {
			if strings.Contains(text, sub) {
				t.Errorf("%s: secret part %q leaked in output:\n%s", label, sub, text)
			}
		}
	}

	cliInvocations := [][]string{
		{"--yes", "k8s", "helm", addonClusterID, "install", "--release", "web", "--chart", "bitnami/nginx", "--set", escSet, "--set", braceSet, "--set", benignSet},
		{"--json", "--yes", "k8s", "helm", addonClusterID, "install", "--release", "web", "--chart", "bitnami/nginx", "--set", escSet, "--set", braceSet, "--set", benignSet},
		{"--yes", "tools", "call", "k8s_helm", "--arg", "cluster_id=" + addonClusterID, "--arg", "action=install", "--arg", "release=web", "--arg", "chart=bitnami/nginx", "--arg", "set=" + escSet, "--arg", "set=" + braceSet, "--arg", "set=" + benignSet},
	}

	// Failure mode: exact argv, zero secret/tail leak, diagnostic text preserved.
	if err := os.WriteFile(modeFile, []byte("fail"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, argv := range cliInvocations {
		_ = os.Remove(argvFile)
		code, out, errOut := runCLI(t, "", argv...)
		if code == 0 {
			t.Fatalf("expected non-zero exit for %v, got 0: %s %s", argv, out, errOut)
		}
		combined := out + errOut
		checkArgv(t, "fail "+strings.Join(argv[:4], " "))
		checkNoLeak(t, "fail "+strings.Join(argv[:4], " "), combined)
		if !strings.Contains(combined, "CHART RENDER FAILED") || !strings.Contains(combined, benign) || !strings.Contains(combined, "[redacted]") {
			t.Errorf("fail %v lost diagnostic text or mask:\n%s", argv[:4], combined)
		}
		forgetRun(w)
	}

	// Success mode: exact argv, zero secret/tail leak, deployed status preserved.
	if err := os.WriteFile(modeFile, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, argv := range cliInvocations {
		_ = os.Remove(argvFile)
		code, out, errOut := runCLI(t, "", argv...)
		if code != 0 {
			t.Fatalf("expected exit 0 for %v, got %d: %s %s", argv[:4], code, out, errOut)
		}
		combined := out + errOut
		checkArgv(t, "ok "+strings.Join(argv[:4], " "))
		checkNoLeak(t, "ok "+strings.Join(argv[:4], " "), combined)
		if !strings.Contains(combined, "STATUS: deployed") || !strings.Contains(combined, benign) || !strings.Contains(combined, "[redacted]") {
			t.Errorf("ok %v lost deployed status or mask:\n%s", argv[:4], combined)
		}
		forgetRun(w)
	}
}

// D114 / #2465: chart URL and repo_url with raw percent-encoded userinfo
// passwords (%2F, %2f, %20, %40) are masked in both literal and decoded forms
// across CLI, MCP stdio and MCP HTTP.
func TestD114_HelmChartAndRepoURLRawPercentEncoded_CLIAndMCP(t *testing.T) {
	const (
		rawRepo  = "R%2fSEC%2FPASS%20A%401"
		decRepo  = "R/SEC/PASS A@1"
		rawChart = "C%2fSEC%2FPASS%20B%402"
		decChart = "C/SEC/PASS B@2"
	)
	// A public literal passes the MCP HTTP address check without DNS.
	// Only the fake helm below handles the URLs.
	repoURL := "https://ops:" + rawRepo + "@93.184.216.34/repo"
	chartURL := "https://ops:" + rawChart + "@93.184.216.34/charts/web-1.0.tgz"

	w, _ := withJSONWorld(t)
	putFakeKubeHelper(t, fakeKubeConfig{
		DefaultMode: "fail",
		IncludeArgs: true,
		FailPrefix:  "helm fetch failed: ",
		FailSuffix:  " (" + decRepo + " / " + decChart + ")",
	})
	srv := parityServers(t)

	assertClean := func(t *testing.T, where, text string) {
		t.Helper()
		for _, sub := range []string{rawRepo, decRepo, rawChart, decChart, "R%2fSEC", "C%2fSEC", "R/SEC", "C/SEC"} {
			if strings.Contains(text, sub) {
				t.Errorf("%s: URL password %q leaked in:\n%s", where, sub, text)
			}
		}
		if !strings.Contains(text, "helm fetch failed") || !strings.Contains(text, "[redacted]") {
			t.Errorf("%s: lost diagnostic text or mask:\n%s", where, text)
		}
	}

	_, out, errOut := runCLI(t, "", "--yes", "k8s", "helm", addonClusterID, "install", "--release", "web", "--chart", chartURL, "--repo-url", repoURL)
	assertClean(t, "cli human", out+errOut)
	forgetRun(w)

	mcpCall := map[string]any{
		"cluster_id": addonClusterID,
		"action":     "install",
		"release":    "web",
		"chart":      chartURL,
		"repo_url":   repoURL,
		"confirmed":  true,
	}
	assertClean(t, "mcp stdio", string(stdioRaw(t, srv.stdio, "k8s_helm", mcpCall)))
	forgetRun(w)
	assertClean(t, "mcp http", mustMarshal(t, httpDetails(t, srv.http, "k8s_helm", mcpCall)))
	forgetRun(w)
}

// D6 / #2410: unknown kubectl command words and invalid -o / --output formats
// never echo back through child kubectl across CLI (human & --json), MCP stdio
// and MCP HTTP in both Russian and English.
func TestD6_KubectlUnknownVerbAndOutputFormat_NoEcho_CLIAndMCP(t *testing.T) {
	const (
		badVerb = "SYNTH_BADVERB_2410X"
		badFmt  = "SYNTH_BADFMT_2410Y"
	)
	oldLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(oldLang) })

	for _, lang := range []string{i18n.RU, i18n.EN} {
		t.Run(lang, func(t *testing.T) {
			i18n.SetLang(lang)
			w, _ := withJSONWorld(t)
			// If child kubectl ever ran on these, it would echo every argument back.
			putFakeKubeHelper(t, fakeKubeConfig{
				DefaultMode: "fail",
				IncludeArgs: true,
				FailPrefix:  "CHILD_ECHO: ",
			})
			srv := parityServers(t)

			assertClean := func(t *testing.T, where, text string) {
				t.Helper()
				for _, mk := range []string{badVerb, badFmt, "CHILD_ECHO"} {
					if strings.Contains(text, mk) {
						t.Errorf("%s (%s): marker %q leaked in response:\n%s", where, lang, mk, text)
					}
				}
			}

			for _, rawArgs := range []string{
				badVerb + " pods",
				"get pods -o " + badFmt,
				"get pods -o" + badFmt,
				"get pods --output=" + badFmt,
				"get pods --json=" + badFmt,
				"get pods --yes=" + badFmt,
				"get pods -y=" + badFmt,
				"--json=" + badFmt + " get pods",
				"get pods --json",
				"get pods --yes",
				"get pods -y",
			} {
				cliParts := strings.Fields(rawArgs)
				i18n.SetLang(lang)
				code, out, errOut := runCLI(t, "", append([]string{"--yes", "k8s", "kubectl", addonClusterID}, cliParts...)...)
				if code != clerrors.ExitCode(clerrors.New(clerrors.CodeUsage, "", "")) {
					t.Errorf("cli human (%s) %q: exit %d, want USAGE: %s %s", lang, rawArgs, code, out, errOut)
				}
				assertClean(t, "cli human "+rawArgs, out+errOut)
				forgetRun(w)

				i18n.SetLang(lang)
				jCode, jOut, jErr := runCLI(t, "", append([]string{"--json", "--yes", "k8s", "kubectl", addonClusterID}, cliParts...)...)
				if jCode != clerrors.ExitCode(clerrors.New(clerrors.CodeUsage, "", "")) {
					t.Errorf("cli --json (%s) %q: exit %d, want USAGE: %s %s", lang, rawArgs, jCode, jOut, jErr)
				}
				assertClean(t, "cli --json "+rawArgs, jOut+jErr)
				forgetRun(w)

				callArgs := map[string]any{"cluster_id": addonClusterID, "args": rawArgs, "confirmed": true}
				assertClean(t, "mcp stdio "+rawArgs, string(stdioRaw(t, srv.stdio, "k8s_kubectl", callArgs)))
				forgetRun(w)
				assertClean(t, "mcp http "+rawArgs, mustMarshal(t, httpDetails(t, srv.http, "k8s_kubectl", callArgs)))
				forgetRun(w)
				assertClean(t, "mcp http export "+rawArgs, mustMarshal(t, httpDetails(t, srv.export, "k8s_kubectl", callArgs)))
				forgetRun(w)
			}
		})
	}
}

// D114 / #2465: api_token, auth_token, access_token, refresh_token,
// client_secret and db_password in snake_case, camelCase and kebab-case inside
// k8s_helm values YAML (and set) are masked across CLI (RU human and --json)
// and MCP (stdio and HTTP).
func TestD114_HelmValues_APITokenAndCasingKeys_CLIAndMCP(t *testing.T) {
	const (
		cAPITok   = "CANARY_YAML_TOK_3"
		cAuthTok  = "CANARY_YAML_AUTH_4"
		cCamelTok = "CANARY_YAML_CAMEL_5"
		cKebabTok = "CANARY_YAML_KEBAB_6"
		cCliSec   = "CANARY_YAML_CLISEC_7"
		cDBPwd    = "CANARY_YAML_DBPWD_8"
		benign    = "1.27-diag-ok"
	)
	oldLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(oldLang) })
	i18n.SetLang(i18n.RU)

	w, _ := withJSONWorld(t)
	putFakeKubeHelper(t, fakeKubeConfig{
		DefaultMode:  "fail",
		ReadDashF:    true,
		IncludeArgs:  true,
		FailToStderr: true,
		FailPrefix:   "Error: helm render failed: ",
	})
	srv := parityServers(t)

	valuesYAML := strings.Join([]string{
		"api_token: " + cAPITok,
		"auth_token: " + cAuthTok,
		"apiToken: " + cCamelTok,
		"api-token: " + cKebabTok,
		"client_secret: " + cCliSec,
		"db_password: " + cDBPwd,
		"image_tag: " + benign,
	}, "\n")

	assertClean := func(t *testing.T, where, text string) {
		t.Helper()
		if strings.Contains(text, "CANARY_YAML_") {
			t.Errorf("%s: canary secret leaked in:\n%s", where, text)
		}
		if !strings.Contains(text, benign) || !strings.Contains(text, "[redacted]") {
			t.Errorf("%s: lost benign diagnostic or [redacted]:\n%s", where, text)
		}
	}

	i18n.SetLang(i18n.RU)
	code, out, errOut := runCLI(t, "", "--yes", "k8s", "helm", addonClusterID, "install", "--release", "web", "--chart", "bitnami/nginx", "--values", valuesYAML)
	if code == 0 {
		t.Fatalf("cli ru expected non-zero exit: %s %s", out, errOut)
	}
	assertClean(t, "cli ru stderr", out+errOut)
	forgetRun(w)

	i18n.SetLang(i18n.RU)
	jCode, jOut, jErr := runCLI(t, "", "--json", "--yes", "k8s", "helm", addonClusterID, "install", "--release", "web", "--chart", "bitnami/nginx", "--values", valuesYAML)
	if jCode == 0 {
		t.Fatalf("cli --json expected non-zero exit: %s %s", jOut, jErr)
	}
	assertClean(t, "cli --json stderr", jOut+jErr)
	forgetRun(w)

	mcpArgs := map[string]any{
		"cluster_id": addonClusterID,
		"action":     "install",
		"release":    "web",
		"chart":      "bitnami/nginx",
		"values":     valuesYAML,
		"confirmed":  true,
	}
	assertClean(t, "mcp stdio", string(stdioRaw(t, srv.stdio, "k8s_helm", mcpArgs)))
	forgetRun(w)
	assertClean(t, "mcp http", mustMarshal(t, httpDetails(t, srv.http, "k8s_helm", mcpArgs)))
	forgetRun(w)
}

// #2465: chart URLs containing unencoded '/', '?' and '#' in the userinfo
// password are masked in CLI and MCP stdio output.
func TestD114_HelmChartUnencodedSlashQueryHash_CLIAndStdio(t *testing.T) {
	const (
		slashPass = "Ab/Cd+Ef_B64PASS"
		qhPass    = "p?q#r_QHPASS"
	)
	chart1 := "https://ops:" + slashPass + "@203.0.113.7/app"
	chart2 := "https://ops:" + qhPass + "@203.0.113.7/app"

	w, _ := withJSONWorld(t)
	putFakeKubeHelper(t, fakeKubeConfig{
		DefaultMode: "fail",
		IncludeArgs: true,
		FailPrefix:  "Error: chart fetch failed: ",
	})
	srv := parityServers(t)

	for _, tc := range []struct {
		chart string
		leak  string
	}{
		{chart1, slashPass},
		{chart2, qhPass},
	} {
		_, out, errOut := runCLI(t, "", "--yes", "k8s", "helm", addonClusterID, "install", "--release", "web", "--chart", tc.chart)
		if strings.Contains(out+errOut, tc.leak) || !strings.Contains(out+errOut, "[redacted]") {
			t.Errorf("cli leaked unencoded URL password %q:\n%s", tc.leak, out+errOut)
		}
		forgetRun(w)

		stdioText := string(stdioRaw(t, srv.stdio, "k8s_helm", map[string]any{
			"cluster_id": addonClusterID,
			"action":     "install",
			"release":    "web",
			"chart":      tc.chart,
			"confirmed":  true,
		}))
		if strings.Contains(stdioText, tc.leak) || !strings.Contains(stdioText, "[redacted]") {
			t.Errorf("mcp stdio leaked unencoded URL password %q:\n%s", tc.leak, stdioText)
		}
		forgetRun(w)
	}
}

// #2465: end-to-end CLI and MCP answers mask secrets in broken YAML with
// '- value: |' before 'name:' and valid YAML '<<' merge pairs, while keeping
// non-secret env entries max_tokens=4096 and public_key unmasked.
func TestD114_HelmYAMLOrdersMergeAndMaxTokensControl_CLIAndMCP(t *testing.T) {
	const (
		brokenSec = "CANARY_E2E_BROKEN_FIRST_91"
		mergeSec  = "CANARY_E2E_MERGE_PAIR_92"
		pubVal    = "ssh-ed25519-E2E_PUB_93"
	)
	w, _ := withJSONWorld(t)
	putFakeKubeHelper(t, fakeKubeConfig{
		DefaultMode: "fail",
		FixedFail:   "render summary: " + brokenSec + " | " + mergeSec + " | max=4096 | pub=" + pubVal,
	})
	srv := parityServers(t)

	brokenYAML := strings.Join([]string{
		"env:",
		"  - value: |",
		"      " + brokenSec,
		"    name: DB_PASSWORD",
		"corrupt: [unclosed",
	}, "\n")
	mergeYAML := strings.Join([]string{
		"base: &b",
		"  name: API_TOKEN",
		"env:",
		"  - <<: *b",
		"    value: " + mergeSec,
		"  - name: max_tokens",
		"    value: \"4096\"",
		"  - name: public_key",
		"    value: " + pubVal,
	}, "\n")

	// 1. Broken YAML with '- value: |' before 'name:': refused early with USAGE
	//    before running helm and without echoing the secret.
	bCode, bOut, bErr := runCLI(t, "", "--yes", "k8s", "helm", addonClusterID, "install", "--release", "web", "--chart", "bitnami/nginx", "--values", brokenYAML)
	if bCode != clerrors.ExitCode(clerrors.New(clerrors.CodeUsage, "", "")) || strings.Contains(bOut+bErr, brokenSec) {
		t.Errorf("cli broken YAML expected USAGE without secret echo (code=%d):\n%s\n%s", bCode, bOut, bErr)
	}
	forgetRun(w)
	bStdio := string(stdioRaw(t, srv.stdio, "k8s_helm", map[string]any{
		"cluster_id": addonClusterID, "action": "install", "release": "web", "chart": "bitnami/nginx",
		"values": brokenYAML,
	}))
	if !strings.Contains(bStdio, "USAGE") || strings.Contains(bStdio, brokenSec) || strings.Contains(bStdio, "confirmation_required") {
		t.Errorf("mcp stdio broken YAML expected early USAGE without secret echo:\n%s", bStdio)
	}
	forgetRun(w)

	// 2. Valid YAML with '<<' merge pair + max_tokens=4096 & public_key positive control.
	sets := []string{"extraEnv[0].name=max_tokens", "extraEnv[0].value=4096", "extraEnv[1].name=public_key", "extraEnv[1].value=" + pubVal}
	_, mOut, mErr := runCLI(t, "", "--yes", "k8s", "helm", addonClusterID, "install", "--release", "web", "--chart", "bitnami/nginx",
		"--values", mergeYAML, "--set", sets[0], "--set", sets[1], "--set", sets[2], "--set", sets[3])
	if strings.Contains(mOut+mErr, mergeSec) {
		t.Errorf("cli YAML merge secret leaked:\n%s", mOut+mErr)
	}
	if !strings.Contains(mOut+mErr, "max=4096") || !strings.Contains(mOut+mErr, "pub="+pubVal) {
		t.Errorf("cli falsely masked max_tokens=4096 or public_key:\n%s", mOut+mErr)
	}
	forgetRun(w)

	mArgs := map[string]any{
		"cluster_id": addonClusterID, "action": "install", "release": "web", "chart": "bitnami/nginx",
		"values": mergeYAML, "set": []any{sets[0], sets[1], sets[2], sets[3]}, "confirmed": true,
	}
	for surface, resp := range map[string]string{
		"mcp stdio": string(stdioRaw(t, srv.stdio, "k8s_helm", mArgs)),
		"mcp http":  mustMarshal(t, httpDetails(t, srv.http, "k8s_helm", mArgs)),
	} {
		if strings.Contains(resp, mergeSec) {
			t.Errorf("%s YAML merge secret leaked:\n%s", surface, resp)
		}
		if !strings.Contains(resp, "max=4096") || !strings.Contains(resp, "pub="+pubVal) {
			t.Errorf("%s falsely masked max_tokens=4096 or public_key:\n%s", surface, resp)
		}
		forgetRun(w)
	}
}

// #2465: end-to-end CLI and MCP answers preserve literal "true", "false" and
// "null" arguments when invoking child kubectl while masking them across the
// entire response (output, error diagnostics, JSON envelope and stderr) on CLI
// --json, MCP stdio and MCP HTTP.
func TestD114_KubectlTrueFalseNullStringLiterals_CLIAndMCP(t *testing.T) {
	w, _ := withJSONWorld(t)
	argvFile := filepath.Join(t.TempDir(), "kubectl.argv")
	modeFile := filepath.Join(t.TempDir(), "kubectl.fail")
	putFakeKubeHelper(t, fakeKubeConfig{
		RecordFile:  argvFile,
		ModeFile:    modeFile,
		DefaultMode: "ok",
		FixedOK:     "applied literals: pass=true key=false tok=null mode=live",
		FixedFail:   "Error from server: invalid literals pass=true key=false tok=null",
	})
	srv := parityServers(t)

	rawArgs := "set env deploy/web DB_PASSWORD=true --from-literal=api_key=false --env=SECRET_TOKEN=null"
	wantFields := strings.Fields(rawArgs)
	assertChildArgv := func(t *testing.T, surface string) {
		t.Helper()
		b, err := os.ReadFile(argvFile)
		if err != nil {
			t.Fatalf("%s: child kubectl was not invoked: %v", surface, err)
		}
		got := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
		if strings.Join(got, "\x00") != strings.Join(wantFields, "\x00") {
			t.Errorf("%s: child kubectl argv = %q, want %q", surface, got, wantFields)
		}
		_ = os.Remove(argvFile)
	}
	assertNoLiteralLeak := func(t *testing.T, surface, fullText string) {
		t.Helper()
		for _, lit := range []string{"true", "false", "null"} {
			if strings.Contains(fullText, lit) {
				t.Errorf("%s: secret literal %q leaked in full response:\n%s", surface, lit, fullText)
			}
		}
	}

	// 1. Success path: full wire/JSON/stderr on CLI --json, stdio and HTTP.
	wantMasked := "applied literals: pass=[redacted] key=[redacted] tok=[redacted] mode=live"
	code, jOut, jErr := runCLI(t, "", append([]string{"--json", "--yes", "k8s", "kubectl", addonClusterID}, wantFields...)...)
	if code != 0 {
		t.Fatalf("cli --json failed (%d): %s %s", code, jOut, jErr)
	}
	assertChildArgv(t, "cli --json ok")
	assertNoLiteralLeak(t, "cli --json ok (stdout+stderr)", jOut+"\n"+jErr)
	var cliAns map[string]any
	if err := json.Unmarshal([]byte(jOut), &cliAns); err != nil {
		t.Fatalf("cli --json invalid JSON: %v\n%s", err, jOut)
	}
	if got, _ := cliAns["output"].(string); strings.TrimSpace(got) != wantMasked {
		t.Errorf("cli --json output = %q, want %q", got, wantMasked)
	}
	forgetRun(w)

	mcpArgs := map[string]any{"cluster_id": addonClusterID, "args": rawArgs, "confirmed": true}
	stdioOkRes, _ := roDecode(t, stdioRaw(t, srv.stdio, "k8s_kubectl", mcpArgs))
	assertChildArgv(t, "mcp stdio ok")
	assertNoLiteralLeak(t, "mcp stdio ok (full tool JSON)", stdioOkRes.text)
	stdioAns := parseObject(stdioOkRes.text)
	if got, _ := stdioAns["output"].(string); strings.TrimSpace(got) != wantMasked {
		t.Errorf("mcp stdio output = %q, want %q", got, wantMasked)
	}
	forgetRun(w)

	httpDet := httpDetails(t, srv.http, "k8s_kubectl", mcpArgs)
	rawHTTP := mustMarshal(t, httpDet)
	assertChildArgv(t, "mcp http ok")
	assertNoLiteralLeak(t, "mcp http ok (full JSON)", rawHTTP)
	if got, _ := httpDet["output"].(string); strings.TrimSpace(got) != wantMasked {
		t.Errorf("mcp http output = %q, want %q", got, wantMasked)
	}
	forgetRun(w)

	// 2. Error/diagnostic path (exit 1): output, error, hint and stderr are all masked.
	if err := os.WriteFile(modeFile, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	eCode, eOut, eErr := runCLI(t, "", append([]string{"--json", "--yes", "k8s", "kubectl", addonClusterID}, wantFields...)...)
	if eCode == 0 {
		t.Fatalf("cli --json expected non-zero exit on kubectl failure: %s %s", eOut, eErr)
	}
	assertChildArgv(t, "cli --json err")
	assertNoLiteralLeak(t, "cli --json err (stdout+stderr)", eOut+"\n"+eErr)
	if !strings.Contains(eOut+eErr, "[redacted]") {
		t.Errorf("cli --json err missing [redacted]: %s %s", eOut, eErr)
	}
	forgetRun(w)

	stdioErrRes, _ := roDecode(t, stdioRaw(t, srv.stdio, "k8s_kubectl", mcpArgs))
	assertChildArgv(t, "mcp stdio err")
	assertNoLiteralLeak(t, "mcp stdio err (full tool JSON)", stdioErrRes.text)
	if !stdioErrRes.isErr || !strings.Contains(stdioErrRes.text, "[redacted]") {
		t.Errorf("mcp stdio err expected masked error result: %+v", stdioErrRes)
	}
	forgetRun(w)

	httpErrDet := httpDetails(t, srv.http, "k8s_kubectl", mcpArgs)
	rawHTTPErr := mustMarshal(t, httpErrDet)
	assertChildArgv(t, "mcp http err")
	assertNoLiteralLeak(t, "mcp http err (full tool JSON)", rawHTTPErr)
	if httpErrDet["status"] != "error" || !strings.Contains(rawHTTPErr, "[redacted]") {
		t.Errorf("mcp http err expected masked error result: %s", rawHTTPErr)
	}
	forgetRun(w)
}

// #2410: kubectl explain -o plaintext and -o plaintext-openapiv2 succeed across
// CLI, stdio and HTTP, while an unknown kubectl verb is refused immediately
// with USAGE before asking for consent and without echoing the verb across CLI,
// stdio and HTTP.
func TestD6_KubectlExplainPlaintextAndUnknownVerbBeforeConsent(t *testing.T) {
	w, _ := withJSONWorld(t)
	putFakeKubeHelper(t, fakeKubeConfig{
		DefaultMode: "ok",
		IncludeArgs: true,
		OKPrefix:    "KIND: Pod VERSION: v1 (",
		OKSuffix:    ")",
	})
	srv := parityServers(t)

	for _, fmtName := range []string{"plaintext", "plaintext-openapiv2"} {
		code, out, errOut := runCLI(t, "", "k8s", "kubectl", addonClusterID, "explain", "pods", "-o", fmtName)
		if code != 0 || !strings.Contains(out, "KIND: Pod") {
			t.Errorf("cli explain -o %s failed (exit=%d): %s %s", fmtName, code, out, errOut)
		}
		forgetRun(w)

		callArgs := map[string]any{"cluster_id": addonClusterID, "args": "explain pods --output=" + fmtName}
		stdioAns, _ := roDecode(t, stdioRaw(t, srv.stdio, "k8s_kubectl", callArgs))
		if stdioAns.isErr || !strings.Contains(stdioAns.text, "KIND: Pod") {
			t.Errorf("mcp stdio explain -o %s failed: %+v", fmtName, stdioAns)
		}
		forgetRun(w)

		httpDet := httpDetails(t, srv.http, "k8s_kubectl", callArgs)
		if httpDet["status"] != "ok" || !strings.Contains(mustMarshal(t, httpDet), "KIND: Pod") {
			t.Errorf("mcp http explain -o %s failed: %+v", fmtName, httpDet)
		}
		forgetRun(w)
	}

	// kubectl kustomize . -o manifest.yaml takes an output file path (not a
	// printer format) and succeeds across CLI and MCP stdio (A.4).
	kCode, kOut, kErr := runCLI(t, "", "--yes", "k8s", "kubectl", addonClusterID, "kustomize", ".", "-o", "manifest.yaml")
	if kCode != 0 || !strings.Contains(kOut, "manifest.yaml") {
		t.Errorf("cli kustomize . -o manifest.yaml failed (exit=%d): %s %s", kCode, kOut, kErr)
	}
	forgetRun(w)
	kStdio, _ := roDecode(t, stdioRaw(t, srv.stdio, "k8s_kubectl", map[string]any{
		"cluster_id": addonClusterID,
		"args":       "kustomize . -o manifest.yaml",
		"confirmed":  true,
	}))
	if kStdio.isErr || !strings.Contains(kStdio.text, "manifest.yaml") {
		t.Errorf("mcp stdio kustomize . -o manifest.yaml failed: %+v", kStdio)
	}
	forgetRun(w)

	// Unknown verb WITHOUT --yes / WITHOUT confirmed: must fail immediately
	// with USAGE (no confirmation_required, no echo).
	const unknownVerb = "SYNTH_UNKNOWN_BEFORE_CONSENT_99"
	uCode, uOut, uErr := runCLI(t, "", "--json", "k8s", "kubectl", addonClusterID, unknownVerb, "pods")
	if uCode != clerrors.ExitCode(clerrors.New(clerrors.CodeUsage, "", "")) {
		t.Errorf("cli --json without --yes on unknown verb: exit=%d, want USAGE: %s %s", uCode, uOut, uErr)
	}
	if strings.Contains(uOut+uErr, unknownVerb) || strings.Contains(uOut+uErr, "confirmation_required") {
		t.Errorf("cli --json without --yes echoed verb or asked for consent:\n%s\n%s", uOut, uErr)
	}
	forgetRun(w)

	unconfirmedArgs := map[string]any{"cluster_id": addonClusterID, "args": unknownVerb + " pods"}
	stdioU, _ := roDecode(t, stdioRaw(t, srv.stdio, "k8s_kubectl", unconfirmedArgs))
	if !stdioU.isErr || parseObject(stdioU.text)["reason"] != "USAGE" || strings.Contains(stdioU.text, "confirmation_required") || strings.Contains(stdioU.text, unknownVerb) {
		t.Errorf("mcp stdio without confirmed did not refuse unknown verb with USAGE before consent: %+v", stdioU)
	}
	forgetRun(w)

	httpU := httpDetails(t, srv.http, "k8s_kubectl", unconfirmedArgs)
	rawHTTPU := mustMarshal(t, httpU)
	if httpU["status"] != "error" || httpU["reason"] != "USAGE" || strings.Contains(rawHTTPU, "confirmation_required") || strings.Contains(rawHTTPU, unknownVerb) {
		t.Errorf("mcp http without confirmed did not refuse unknown verb with USAGE before consent: %s", rawHTTPU)
	}
	forgetRun(w)
}

// help get succeeds without USAGE or confirmation across CLI, MCP stdio and MCP
// HTTP; kuberc is recognized (no false USAGE) yet requires consent in CLI and
// MCP stdio and is refused over MCP HTTP; frobnicate still fails with USAGE
// before consent without echoing the word.
func TestD6_KubectlHelpKubercAndUnknownVerb_CLIAndMCP(t *testing.T) {
	w, _ := withJSONWorld(t)
	putFakeKubeHelper(t, fakeKubeConfig{
		DefaultMode: "ok",
		IncludeArgs: true,
		OKPrefix:    "OK (",
		OKSuffix:    ")",
	})
	srv := parityServers(t)

	// 1. help get: read-only across CLI, MCP stdio, MCP HTTP (no --yes / confirmed needed).
	hCode, hOut, hErr := runCLI(t, "", "k8s", "kubectl", addonClusterID, "help", "get")
	if hCode != 0 || !strings.Contains(hOut, "help get") {
		t.Errorf("cli help get failed (exit=%d): %s %s", hCode, hOut, hErr)
	}
	forgetRun(w)

	helpArgs := map[string]any{"cluster_id": addonClusterID, "args": "help get"}
	helpStdio, _ := roDecode(t, stdioRaw(t, srv.stdio, "k8s_kubectl", helpArgs))
	if helpStdio.isErr || !strings.Contains(helpStdio.text, "help get") {
		t.Errorf("mcp stdio help get failed: %+v", helpStdio)
	}
	forgetRun(w)

	helpHTTP := httpDetails(t, srv.http, "k8s_kubectl", helpArgs)
	if helpHTTP["status"] != "ok" || !strings.Contains(mustMarshal(t, helpHTTP), "help get") {
		t.Errorf("mcp http help get failed: %+v", helpHTTP)
	}
	forgetRun(w)

	// 2. kuberc view: recognized without false USAGE; asks consent in CLI/stdio, refused over HTTP.
	kCode, kOut, kErr := runCLI(t, "", "--json", "k8s", "kubectl", addonClusterID, "kuberc", "view")
	if kCode != clerrors.ExitConfirmationRequired || !strings.Contains(kOut, `"confirmation_required"`) || strings.Contains(kOut+kErr, `"USAGE"`) {
		t.Errorf("cli kuberc view without --yes: exit=%d, out=%s, err=%s", kCode, kOut, kErr)
	}
	forgetRun(w)

	kYesCode, kYesOut, kYesErr := runCLI(t, "", "--yes", "k8s", "kubectl", addonClusterID, "kuberc", "view")
	if kYesCode != 0 || !strings.Contains(kYesOut, "kuberc view") {
		t.Errorf("cli --yes kuberc view failed (exit=%d): %s %s", kYesCode, kYesOut, kYesErr)
	}
	forgetRun(w)

	kubercArgs := map[string]any{"cluster_id": addonClusterID, "args": "kuberc view"}
	kubercStdio, _ := roDecode(t, stdioRaw(t, srv.stdio, "k8s_kubectl", kubercArgs))
	if got := parseObject(kubercStdio.text); got["status"] != "confirmation_required" || got["reason"] == "USAGE" {
		t.Errorf("mcp stdio kuberc view without confirmed = %+v, want confirmation_required", kubercStdio)
	}
	forgetRun(w)

	kubercHTTP := httpDetails(t, srv.http, "k8s_kubectl", map[string]any{
		"cluster_id": addonClusterID,
		"args":       "kuberc view",
		"confirmed":  true,
	})
	rawKubercHTTP := mustMarshal(t, kubercHTTP)
	if kubercHTTP["status"] != "error" || kubercHTTP["reason"] != "USAGE" || !strings.Contains(rawKubercHTTP, "not a built-in kubectl command allowed in this mode") {
		t.Errorf("mcp http kuberc view = %s, want USAGE refusal", rawKubercHTTP)
	}
	forgetRun(w)

	// 3. Unknown verb frobnicate: still refused with USAGE before consent and without echo.
	fCode, fOut, fErr := runCLI(t, "", "--json", "k8s", "kubectl", addonClusterID, "frobnicate")
	if fCode != clerrors.ExitCode(clerrors.New(clerrors.CodeUsage, "", "")) || strings.Contains(fOut+fErr, "frobnicate") || strings.Contains(fOut+fErr, "confirmation_required") {
		t.Errorf("cli frobnicate without --yes: exit=%d, out=%s, err=%s", fCode, fOut, fErr)
	}
	forgetRun(w)

	frobArgs := map[string]any{"cluster_id": addonClusterID, "args": "frobnicate"}
	frobStdio, _ := roDecode(t, stdioRaw(t, srv.stdio, "k8s_kubectl", frobArgs))
	if !frobStdio.isErr || parseObject(frobStdio.text)["reason"] != "USAGE" || strings.Contains(frobStdio.text, "confirmation_required") || strings.Contains(frobStdio.text, "frobnicate") {
		t.Errorf("mcp stdio frobnicate = %+v, want USAGE before consent without echo", frobStdio)
	}
	forgetRun(w)

	frobHTTP := httpDetails(t, srv.http, "k8s_kubectl", frobArgs)
	rawFrobHTTP := mustMarshal(t, frobHTTP)
	if frobHTTP["status"] != "error" || frobHTTP["reason"] != "USAGE" || strings.Contains(rawFrobHTTP, "confirmation_required") || strings.Contains(rawFrobHTTP, "frobnicate") {
		t.Errorf("mcp http frobnicate = %s, want USAGE before consent without echo", rawFrobHTTP)
	}
	forgetRun(w)
}

// #2465 / B.5: Unicode/IDN and non-ASCII/tilde hosts in helm URLs (repo_url,
// values, set) mask passwords in helm output and errors across CLI, MCP stdio
// and MCP HTTP, while keeping benign :8443/@team.io intact.
func TestD114_HelmIDNAndTildeHostURLPasswords_CLIAndMCP(t *testing.T) {
	const (
		idnSec1   = "IDNSECRET1"
		idnSec2   = "IDNSECRET2"
		tildeSec3 = "TILDESEC3"
		safeURL   = "https://charts.example.com:8443/packages/@team.io/chart.tgz"
	)
	w, _ := withJSONWorld(t)
	putFakeKubeHelper(t, fakeKubeConfig{
		DefaultMode: "fail",
		ReadDashF:   true,
		IncludeArgs: true,
		FailPrefix:  "Error: helm failed: ",
		FailSuffix:  " safe=" + safeURL,
	})
	srv := parityServers(t)

	valuesYAML := "upstream: https://ops:" + idnSec2 + "@bücher.example/charts\n"
	setArg := "mirror=https://ops:" + tildeSec3 + "@my~host.example/charts"
	repoURL := "https://ops:" + idnSec1 + "@чарты.рф/stable"

	assertClean := func(t *testing.T, where, text string) {
		t.Helper()
		for _, sec := range []string{idnSec1, idnSec2, tildeSec3} {
			if strings.Contains(text, sec) {
				t.Errorf("%s leaked IDN/tilde URL password %q in:\n%s", where, sec, text)
			}
		}
		if !strings.Contains(text, safeURL) || !strings.Contains(text, "[redacted]") {
			t.Errorf("%s lost safeURL or [redacted]:\n%s", where, text)
		}
	}

	_, out, errOut := runCLI(t, "", "--yes", "k8s", "helm", addonClusterID, "install",
		"--release", "web", "--chart", "repo/web", "--repo-url", repoURL,
		"--values", valuesYAML, "--set", setArg)
	assertClean(t, "cli", out+errOut)
	forgetRun(w)

	stdioText := string(stdioRaw(t, srv.stdio, "k8s_helm", map[string]any{
		"cluster_id": addonClusterID,
		"action":     "install",
		"release":    "web",
		"chart":      "repo/web",
		"repo_url":   repoURL,
		"values":     valuesYAML,
		"set":        []any{setArg},
		"confirmed":  true,
	}))
	assertClean(t, "mcp stdio", stdioText)
	forgetRun(w)

	// HTTP with IDN/tilde passwords inside values and set (omit repo_url so
	// helm runs upgrade --install with -f values and --set directly).
	httpText := mustMarshal(t, httpDetails(t, srv.http, "k8s_helm", map[string]any{
		"cluster_id": addonClusterID,
		"action":     "install",
		"release":    "web",
		"chart":      "repo/web",
		"values":     "primary: https://ops:" + idnSec1 + "@чарты.рф/stable\n" + valuesYAML,
		"set":        []any{setArg},
		"confirmed":  true,
	}))
	assertClean(t, "mcp http", httpText)
	forgetRun(w)
}
