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

func TestChildEnvDropsServerSecrets(t *testing.T) {
	srcDir := t.TempDir()
	srcFile := filepath.Join(srcDir, "probe.go")
	const probeSrc = `package main
import (
	"encoding/json"
	"os"
)
func main() {
	info, err := os.Stat(os.Getenv("KUBECONFIG"))
	if err != nil || !info.Mode().IsRegular() {
		os.Exit(2)
	}
	if err := json.NewEncoder(os.Stdout).Encode(os.Environ()); err != nil {
		os.Exit(3)
	}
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

	// Run the real launcher in a clean parent, independent of the user's
	// environment. Only the two probes are on its search path.
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	parent := exec.CommandContext(t.Context(), exe, "-test.run=^TestHelperKubeChildEnv$")
	parent.Env = []string{
		"PATH=" + binDir, "HOME=" + srcDir, "TMPDIR=" + srcDir, "TEMP=" + srcDir, "TMP=" + srcDir,
		"HTTPS_PROXY=http://proxy:3128", "ALL_PROXY=http://user:canary@proxy.invalid",
		"http_proxy=user:canary@proxy.invalid", "DISPLAY=canary", "BROWSER=canary",
	}
	if runtime.GOOS == "windows" {
		parent.Env = append(parent.Env, "SYSTEMROOT="+os.Getenv("SYSTEMROOT"))
	}
	for _, key := range []string{
		"CLOUDRU_KEY_ID", "cloudru_key_id", "CLOUDRU_SECRET", "CLOUDRU_S3_SECRET_KEY",
		"EVO_MODULE_SAMPLE_TOKEN", "evo_module_sample_token",
		"EVOLUTION_SERVICE_ACCOUNT_KEY_ID", "EVOLUTION_SERVICE_ACCOUNT_KEY_SECRET",
		"EVOLUTION_PROJECT_ID", "MCP_BEARER_TOKEN", "mcp_bearer_token",
		"UNEXPECTED_EXTRA_CANARY", "KUBERC", "KUBECONFIG",
	} {
		parent.Env = append(parent.Env, key+"=canary")
	}
	if out, err := parent.CombinedOutput(); err != nil {
		t.Fatalf("launch probes: %v\n%s", err, out)
	}
}

func TestHelperKubeChildEnv(t *testing.T) {
	if os.Getenv("UNEXPECTED_EXTRA_CANARY") != "canary" {
		return
	}
	for _, name := range []string{"kubectl", "helm"} {
		out, err := run(t.Context(), "test", "", 10*time.Second, name)
		if err != nil {
			t.Fatalf("%s child probe (exit 2 means missing kubeconfig): %v", name, err)
		}
		var env []string
		if err := json.Unmarshal([]byte(out), &env); err != nil {
			t.Fatalf("%s decode child env: %v", name, err)
		}
		home := os.Getenv("HOME")
		want := map[string]string{
			"PATH": os.Getenv("PATH"), "HOME": home, "TMPDIR": home, "TEMP": home, "TMP": home,
			"HTTPS_PROXY": "http://proxy:3128", "KUBERC": "off", "KUBECONFIG": "",
		}
		if runtime.GOOS == "windows" {
			want["SYSTEMROOT"] = os.Getenv("SYSTEMROOT")
		}
		for _, entry := range env {
			key, value, ok := strings.Cut(entry, "=")
			expected, known := want[key]
			if !ok || !known {
				t.Fatalf("%s: unexpected or duplicate variable %s", name, key)
			}
			delete(want, key)
			if key == "KUBECONFIG" {
				match, _ := filepath.Match("kubecfg-*.yaml", filepath.Base(value))
				if !match || filepath.Dir(value) != home {
					t.Fatalf("%s: expected a temporary kubeconfig in the isolated directory", name)
				}
			} else if value != expected {
				t.Fatalf("%s: incorrect value for %s", name, key)
			}
		}
		for key := range want {
			t.Errorf("%s: missing variable %s", name, key)
		}
	}
}
