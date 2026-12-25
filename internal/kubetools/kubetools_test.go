// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package kubetools

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

var allowedKubeChildEnvKeys = map[string]bool{
	"PATH": true, "PATHEXT": true, "SYSTEMROOT": true, "WINDIR": true,
	"HOME": true, "USER": true, "USERPROFILE": true,
	"HOMEDRIVE": true, "HOMEPATH": true, "APPDATA": true, "LOCALAPPDATA": true,
	"TMP": true, "TEMP": true, "TMPDIR": true,
	"LANG": true, "LC_ALL": true, "LC_CTYPE": true, "TERM": true, "TZ": true,
	"XDG_CACHE_HOME": true, "XDG_CONFIG_HOME": true, "XDG_DATA_HOME": true, "XDG_DATA_DIRS": true,
	"SSL_CERT_FILE": true, "SSL_CERT_DIR": true,
	"HELM_REGISTRY_CONFIG": true, "HELM_REPOSITORY_CONFIG": true, "HELM_CACHE_HOME": true,
	"HELM_PLUGINS": true, "DOCKER_CONFIG": true,
	"HTTP_PROXY": true, "HTTPS_PROXY": true, "ALL_PROXY": true, "NO_PROXY": true,
	"KUBERC": true, "KUBECONFIG": true,
}

func TestChildEnvDropsServerSecrets(t *testing.T) {
	srcDir := t.TempDir()
	srcFile := filepath.Join(srcDir, "probe.go")
	const probeSrc = `package main
import (
	"encoding/json"
	"os"
)
func main() {
	_ = json.NewEncoder(os.Stdout).Encode(os.Environ())
}
`
	if err := os.WriteFile(srcFile, []byte(probeSrc), 0600); err != nil {
		t.Fatal(err)
	}
	binDir := t.TempDir()
	ext := ""
	if runtime.GOOS == "windows" {
		ext = ".exe"
	}
	kubectlBin := filepath.Join(binDir, "kubectl"+ext)
	build := exec.Command("go", "build", "-o", kubectlBin, srcFile)
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build child probe: %v\n%s", err, out)
	}
	rawBin, err := os.ReadFile(kubectlBin)
	if err != nil {
		t.Fatal(err)
	}
	helmBin := filepath.Join(binDir, "helm"+ext)
	if err := os.WriteFile(helmBin, rawBin, 0700); err != nil {
		t.Fatal(err)
	}

	t.Setenv("PATH", binDir)
	for _, key := range []string{
		"CLOUDRU_KEY_ID", "cloudru_key_id", "CLOUDRU_SECRET", "CLOUDRU_S3_SECRET_KEY",
		"EVO_MODULE_SAMPLE_TOKEN", "evo_module_sample_token",
		"EVOLUTION_SERVICE_ACCOUNT_KEY_ID", "EVOLUTION_SERVICE_ACCOUNT_KEY_SECRET",
		"EVOLUTION_PROJECT_ID", "MCP_BEARER_TOKEN", "mcp_bearer_token",
		"UNEXPECTED_EXTRA_CANARY", "KUBERC", "KUBECONFIG",
	} {
		t.Setenv(key, "canary")
	}
	t.Setenv("HTTPS_PROXY", "http://proxy:3128")
	t.Setenv("ALL_PROXY", "http://user:canary@proxy.invalid")
	t.Setenv("http_proxy", "user:canary@proxy.invalid")
	t.Setenv("DISPLAY", "canary")
	t.Setenv("BROWSER", "canary")

	checkEnv := func(name string, env []string) {
		t.Helper()
		seen := map[string]string{}
		for _, kv := range env {
			k, v, ok := strings.Cut(kv, "=")
			if !ok {
				t.Fatalf("%s: malformed env entry %q", name, kv)
			}
			upper := strings.ToUpper(k)
			if !allowedKubeChildEnvKeys[upper] {
				t.Fatalf("%s: unexpected env var leaked into child: %s", name, k)
			}
			if (upper == "HTTP_PROXY" || upper == "HTTPS_PROXY" || upper == "ALL_PROXY" || upper == "NO_PROXY") && strings.Contains(v, "@") {
				t.Fatalf("%s: proxy with userinfo leaked into child: %s", name, k)
			}
			seen[upper] = v
		}
		if seen["HTTPS_PROXY"] != "http://proxy:3128" {
			t.Fatalf("%s: HTTPS_PROXY = %q, want http://proxy:3128", name, seen["HTTPS_PROXY"])
		}
		if _, ok := seen["ALL_PROXY"]; ok {
			t.Fatalf("%s: ALL_PROXY with credentials was not stripped", name)
		}
		if _, ok := seen["HTTP_PROXY"]; ok {
			t.Fatalf("%s: http_proxy with credentials was not stripped", name)
		}
		if seen["KUBERC"] != "off" {
			t.Fatalf("%s: KUBERC = %q, want off", name, seen["KUBERC"])
		}
		kc := seen["KUBECONFIG"]
		if kc == "" || kc == "canary" {
			t.Fatalf("%s: KUBECONFIG = %q, want temp file", name, kc)
		}
	}

	for _, name := range []string{"kubectl", "helm"} {
		out, err := run(t.Context(), "test", "", 10*time.Second, name)
		if err != nil {
			t.Fatalf("%s child environment: %v", name, err)
		}
		var childEnv []string
		if err := json.Unmarshal([]byte(out), &childEnv); err != nil {
			t.Fatalf("%s decode child env %q: %v", name, out, err)
		}
		checkEnv(name, childEnv)
	}
}
