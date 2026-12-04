// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// k8s_helm refuses a repo_url or an action it cannot take without
// repeating it: a URL may carry user:pass, an action may be anything typed
// (#2356).
func TestK8sHelm_RefusalDoesNotRepeatTheValue(t *testing.T) {
	const secret = "s3cr3tHelmT27183650904512"
	r := newTestServer(t)
	for _, args := range []map[string]any{
		{"cluster_id": "00000000-0000-4000-8000-0000000000c1", "action": "install", "release": "web", "chart": "repo/web", "repo_url": "ftp://user:" + secret + "@charts.example"},
		{"cluster_id": "00000000-0000-4000-8000-0000000000c1", "action": "install", "release": "web", "chart": "repo/web", "repo_url": "user:" + secret + "@charts.example"},
		{"cluster_id": "00000000-0000-4000-8000-0000000000c1", "action": secret},
	} {
		m, text, isErr := callNamed(t, r, "k8s_helm", args)
		if !isErr || m["reason"] != "USAGE" {
			t.Fatalf("%v: want USAGE: %s", args, text)
		}
		if strings.Contains(text, "s3cr3t") {
			t.Errorf("%v: the refusal repeats the value: %s", args, text)
		}
	}
}

// k8s_helm masks secret values passed via set and values (credential keys and
// URL userinfo passwords) across preview, error, success and budget-stop
// answers, while still handing the unmasked values to helm itself (#2465).
func TestK8sHelm_MasksSetAndValuesSecretsInOutput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake helm/kubectl in kubeWorld use /bin/sh")
	}
	const (
		mSetPass = "MARKER_SET_PASS_2465A"
		mSetURL  = "MARKER_SET_URL_2465B"
		mValPass = "MARKER_VAL_PASS_2465C"
		mValURL  = "MARKER_VAL_URL_2465D"
		benign   = "nginx:1.27-diag"
	)
	markers := []string{mSetPass, mSetURL, mValPass, mValURL}
	assertNoMarker := func(t *testing.T, label, text string) {
		t.Helper()
		for _, mk := range markers {
			if strings.Contains(text, mk) {
				t.Errorf("%s: marker %q leaked in answer:\n%s", label, mk, text)
			}
		}
	}

	baseArgs := func(confirmed bool) map[string]any {
		m := map[string]any{
			"cluster_id": faultCluster,
			"action":     "install",
			"release":    "web",
			"chart":      "repo/web",
			"namespace":  "app",
			"values":     "db:\n  password: " + mValPass + "\ndsn: redis://:" + mValURL + "@cache.internal:6379/0\nimage:\n  repository: " + benign + "\n",
			"set": []any{
				"auth.rootPassword=" + mSetPass,
				"databaseUrl=postgres://app:" + mSetURL + "@db.internal:5432/app",
			},
		}
		if confirmed {
			m["confirmed"] = true
		}
		return m
	}

	// Shell snippet that dumps -f values file and all args to $KUBE_ARGS/received
	// and echoes them into stdout/stderr.
	dumpScript := `
rec="$KUBE_ARGS/received"
: > "$rec"
prev=""
for a in "$@"; do
  printf '%s\n' "$a" >> "$rec"
  if [ "$prev" = "-f" ] && [ -f "$a" ]; then
    cat "$a" >> "$rec"
  fi
  prev="$a"
done
`

	// 1. Preview (without confirmed): no marker in preview.
	rPrev := kubeWorld(t, `echo "unexpected run"; exit 1`)
	text, isErr := rPrev.handlers["k8s_helm"](context.Background(), baseArgs(false))
	if !isErr || !strings.Contains(text, `"confirmation_required"`) {
		t.Fatalf("preview: isErr=%v, %s", isErr, text)
	}
	assertNoMarker(t, "preview", text)

	// 2. Failure quoting values and set: markers masked, error text and benign value stay.
	rFail := kubeWorld(t, dumpScript+`echo "Error: INSTALLATION FAILED: $(tr '\n' ' ' < "$rec")"; exit 1`)
	text, isErr = rFail.handlers["k8s_helm"](context.Background(), baseArgs(true))
	if !isErr {
		t.Fatalf("expected failure, got: %s", text)
	}
	assertNoMarker(t, "helm failure", text)
	if !strings.Contains(text, "INSTALLATION FAILED") || !strings.Contains(text, benign) || !strings.Contains(text, "[redacted]") {
		t.Errorf("helm failure lost diagnostic text or mask: %s", text)
	}

	// 3. Success (CLI unbudgeted + MCP budgeted): markers masked in output,
	// while helm itself received the unmasked values on disk.
	rOK := kubeWorld(t, dumpScript+`echo "STATUS: deployed ($(tr '\n' ' ' < "$rec"))"`)
	recPath := filepath.Join(os.Getenv("KUBE_ARGS"), "received")
	text, isErr = rOK.handlers["k8s_helm"](context.Background(), baseArgs(true))
	var ans map[string]any
	if err := json.Unmarshal([]byte(text), &ans); err != nil || isErr || ans["status"] != "ok" {
		t.Fatalf("helm success: isErr=%v, %s", isErr, text)
	}
	assertNoMarker(t, "helm success (CLI)", text)
	if !strings.Contains(ans["output"].(string), "STATUS: deployed") || !strings.Contains(ans["output"].(string), benign) {
		t.Errorf("helm success output missing status or benign text: %s", text)
	}
	gotOnDisk, err := os.ReadFile(recPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, mk := range markers {
		if !strings.Contains(string(gotOnDisk), mk) {
			t.Errorf("helm binary did not receive real secret %q on disk:\n%s", mk, gotOnDisk)
		}
	}

	rMCP := progressed(kubeWorld(t, dumpScript+`echo "STATUS: deployed ($(tr '\n' ' ' < "$rec"))"`))
	text, isErr = rMCP.handlers["k8s_helm"](context.Background(), baseArgs(true))
	if err := json.Unmarshal([]byte(text), &ans); err != nil || isErr || ans["status"] != "deploying" {
		t.Fatalf("helm MCP deploying: isErr=%v, %s", isErr, text)
	}
	assertNoMarker(t, "helm deploying (MCP)", text)

	// 4. k8s_kubectl output masking (--set, --set-string, --from-literal, set env)
	// and stopped_at_limit with non-verb first word.
	rKube := progressed(kubeWorld(t, `echo "applied: $*"; exit 1`))
	kText, kErr := rKube.handlers["k8s_kubectl"](context.Background(), map[string]any{
		"cluster_id": faultCluster,
		"args":       "set env deploy/web DB_PASSWORD=" + mSetPass + " --set auth.password=" + mValPass + " --set-string api_key=" + mValURL + " --from-literal=token=" + mSetURL,
		"confirmed":  true,
	})
	if !kErr {
		t.Fatalf("expected kubectl error: %s", kText)
	}
	assertNoMarker(t, "kubectl failure", kText)

	rStop := progressed(kubeWorld(t, `echo "waiting"; exec sleep 600`))
	sText, sErr := rStop.handlers["k8s_kubectl"](context.Background(), map[string]any{
		"cluster_id": faultCluster,
		"args":       "--namespace=" + mSetPass + " wait --for=condition=Ready pod/web",
		"confirmed":  true,
	})
	if sErr || strings.Contains(sText, mSetPass) {
		t.Errorf("kubectlAtLimit leaked first-word flag: isErr=%v, %s", sErr, sText)
	}
}
