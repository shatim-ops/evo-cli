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

// #2410: synthetic credential values in flags placed before the kubectl
// command never appear anywhere in the refusal across MCP HTTP, MCP stdio,
// CLI human mode and CLI --json; the argument position and safe next step
// are reported, and EVO_LANG=ru / en follow D6.
func TestKubectlRefusal_FlagsBeforeCommand_CLIAndMCP(t *testing.T) {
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

// #2465: synthetic markers passed via set and values to k8s_helm are masked
// across preview, error and success on CLI (human and --json) and MCP (stdio
// and HTTP), while helm itself receives the real unmasked values and benign
// diagnostic text remains intact.
func TestHelmMasksSetAndValues_CLIAndMCP(t *testing.T) {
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
	// Use a public IP for charts.example.com if needed; here chart is "bitnami/nginx" without repo_url
	// or oci:// on public IP, wait: over HTTP helmHTTPCheck allows "bitnami/nginx" when no local dir named bitnami/nginx exists.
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
