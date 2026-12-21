// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/state"
)

func TestProjectSSHKeyErrors(t *testing.T) {
	for _, fixture := range []string{"nonregular", "permissions", "key directory"} {
		t.Run(fixture, func(t *testing.T) {
			setupCLI(t)
			saveProfile(t, "default", allowedProject)
			if err := os.Mkdir("ssh-key-path-canary", 0700); err != nil {
				t.Fatal(err)
			}
			t.Chdir("ssh-key-path-canary")
			root, err := os.Getwd()
			if err != nil {
				t.Fatal(err)
			}
			key := filepath.Join(config.DataDir(root), "id_ed25519")
			switch fixture {
			case "key directory":
				if err := os.WriteFile(config.DataDir(root), []byte("not a directory"), 0600); err != nil {
					t.Fatal(err)
				}
			case "permissions":
				if !config.PermissionsEnforced() {
					t.Skip("mode bits required")
				}
				if err := os.MkdirAll(filepath.Dir(key), 0700); err != nil {
					t.Fatal(err)
				}
				for _, path := range []string{key, key + ".pub"} {
					if err := os.WriteFile(path, []byte("fixture key"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.Chmod(key, 0644); err != nil {
					t.Fatal(err)
				}
			default:
				if err := os.MkdirAll(key, 0700); err != nil {
					t.Fatal(err)
				}
			}
			sf := &state.File{}
			sf.UpsertDeployment(state.DeploymentRecord{ID: "test-vm", ProjectID: allowedProject, VMIP: "192.0.2.1", Status: "running"})
			if fixture != "key directory" {
				if err := state.Write(state.DefaultPath(root), sf); err != nil {
					t.Fatal(err)
				}
			}
			client := httpClient
			httpClient = &http.Client{Transport: contractRT{status: 200, body: `{"access_token":"fixture-iam-token-mcp-paths","expires_in":3600,"status":"running"}`}}
			t.Cleanup(func() { httpClient = client })
			for _, projects := range [][]string{nil, {allowedProject}} {
				bound := projects != nil
				for _, tr := range []string{"stdio", "SSE"} {
					call := projectCallTransport(t, projects, tr, false)
					for _, tool := range []string{"logs", "deploy_plan"} {
						if fixture == "key directory" && tool == "logs" {
							continue
						}
						a := call(tool, nil)
						obj := parseObject(a.text)
						if !a.isErr || obj["reason"] != "CONFIG_INVALID" || obj["hint"] == nil || strings.Contains(filepath.ToSlash(a.text), filepath.Base(root)) == bound || strings.Contains(a.text, "operator") != bound {
							t.Fatalf("%s %s bound=%v: %s", tr, tool, bound, a.text)
						}
					}
				}
			}
			if fixture == "key directory" {
				return
			}
			for _, lang := range []string{"ru", "en"} {
				t.Setenv("EVO_LANG", lang)
				for _, args := range [][]string{{"logs"}, {"logs", "--json"}} {
					code, out, log := runCLI(t, "", args...)
					if code != 2 || !strings.Contains(out+log, "id_ed25519") {
						t.Fatalf("%v %s: exit %d: %s%s", args, lang, code, out, log)
					}
				}
			}
		})
	}
}

func TestProjectConfigFileErrors(t *testing.T) {
	for _, source := range []string{"profile", "credentials", "project"} {
		t.Run(source, func(t *testing.T) {
			setupCLI(t)
			saveProfile(t, "default", allowedProject)
			path := map[string]string{"profile": config.SettingsPath(), "credentials": config.CredentialsPath(), "project": projectConfigPath()}[source]
			if err := os.WriteFile(path, []byte("profiles: [broken\n"), 0600); err != nil {
				t.Fatal(err)
			}
			for _, tr := range []string{"stdio", "SSE"} {
				call := projectCallTransport(t, []string{allowedProject}, tr, false)
				a := call("vm_list", nil)
				if !a.isErr || strings.Contains(a.text, filepath.Base(path)) || strings.Contains(a.text, config.Dir()) || !strings.Contains(a.text, "operator") {
					t.Fatalf("%s %s: %s", tr, source, a.text)
				}
			}
		})
	}
}
