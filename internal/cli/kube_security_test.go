// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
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
	if runtime.GOOS == "windows" {
		t.Skip("fake helm script uses /bin/sh")
	}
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
	helmScript := `
rec=` + shellQuote(recFile) + `
mode=$(cat ` + shellQuote(modeFile) + ` 2>/dev/null || echo ok)
: > "$rec"
prev=""
for a in "$@"; do
  printf '%s\n' "$a" >> "$rec"
  if [ "$prev" = "-f" ] && [ -f "$a" ]; then
    cat "$a" >> "$rec"
  fi
  prev="$a"
done
flat=$(tr '\n' ' ' < "$rec")
if [ "$mode" = "fail" ]; then
  echo "Error: UPGRADE FAILED: Invalid value: $flat"
  exit 1
fi
echo "STATUS: deployed ($flat)"
`
	putFakeKube(t, helmScript)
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

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// D114 / #2465: CLI --set (and evo tools call --arg set=...) preserves escaped
// commas (\,) and brace lists ({...}) in helm's argv without splitting them,
// masks the full secrets (including tails after commas) in errors and output,
// and keeps diagnostic text intact.
func TestD114_HelmCLISetPreservesEscapedCommaAndBraces(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake helm script uses /bin/sh")
	}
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
	script := `
rec=` + shellQuote(argvFile) + `
mode=$(cat ` + shellQuote(modeFile) + ` 2>/dev/null || echo fail)
: > "$rec"
for a in "$@"; do
  printf 'ARG:%s\n' "$a" >> "$rec"
done
flat=$(tr '\n' ' ' < "$rec")
if [ "$mode" = "fail" ]; then
  echo "Error: CHART RENDER FAILED: $flat ("` + shellQuote(commaHead+","+commaTail) + `")"
  exit 1
fi
echo "STATUS: deployed $flat ("` + shellQuote(commaHead+","+commaTail) + `")"
`
	putFakeKube(t, script)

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
	if runtime.GOOS == "windows" {
		t.Skip("fake helm script uses /bin/sh")
	}
	const (
		rawRepo  = "R%2fSEC%2FPASS%20A%401"
		decRepo  = "R/SEC/PASS A@1"
		rawChart = "C%2fSEC%2FPASS%20B%402"
		decChart = "C/SEC/PASS B@2"
	)
	repoURL := "https://ops:" + rawRepo + "@203.0.113.7/repo"
	chartURL := "https://ops:" + rawChart + "@203.0.113.7/charts/web-1.0.tgz"

	w, _ := withJSONWorld(t)
	putFakeKube(t, `echo "helm fetch failed: $* (`+decRepo+` / `+decChart+`)"; exit 1`)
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
	if runtime.GOOS == "windows" {
		t.Skip("fake kubectl script uses /bin/sh")
	}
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
			putFakeKube(t, `echo "CHILD_ECHO: $*"; exit 1`)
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
	if runtime.GOOS == "windows" {
		t.Skip("fake helm script uses /bin/sh")
	}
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
	helmScript := `
prev=""
vals=""
for a in "$@"; do
  if [ "$prev" = "-f" ] && [ -f "$a" ]; then
    vals=$(tr '\n' ' ' < "$a")
  fi
  prev="$a"
done
echo "Error: helm render failed: $vals ($*)" >&2
exit 1
`
	putFakeKube(t, helmScript)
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
