// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

func TestLocalReadOnly(t *testing.T) {
	russianCLI(t)
	for _, tc := range []struct {
		line string
		want bool
	}{
		{"--profile work --json --no-color --project-id p --zone z --lang ru configure context", true},
		{"--profile=configure --region=r configure --verbose context", true},
		{"--no-color --lang=en --zone=z --project-id=p __complete configure context", true},
		{"--profile context -y __completeNoDesc", true},
		{"configure -h context", true},
		{"configure --help context", true},
		{"configure --secret-stdin context", true},
		{"--modules=catalog -h configure context", true},
		{"--modules=catalog configure -h context", true},
		{"__complete --modules=catalog -h configure context", true},
		{"--profile __complete configure list", false},
		{"--profile configure context", false},
		{"configure --profile context", false},
		{"configure -- context", false},
		{"-- configure context", false},
		{"vm list --name __complete", false},
	} {
		if got := localReadOnly(strings.Fields(tc.line)); got != tc.want {
			t.Errorf("%s: localReadOnly = %v", tc.line, got)
		}
	}
}

func writeContextFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// The modern directory must be absent in the migration case. In the other
// cases a manual decision directory forces even a read-only pending scan
// to resolve an engine for an open receipt.
func TestConfigureContextOffline(t *testing.T) {
	stoppedClock(t)
	for _, mode := range []string{"legacy", "invalid credentials", "credentials only"} {
		t.Run(mode, func(t *testing.T) {
			legacyConfigDir(t, func(path string) error {
				writeContextFile(t, filepath.Join(filepath.Dir(path), "credentials.yaml"), "profiles: [")
				return os.WriteFile(path, []byte("profiles: {default: {region: legacy}}\n"), 0o600)
			})
			home := os.Getenv("HOME")
			t.Setenv("USERPROFILE", home)
			t.Setenv("LOCALAPPDATA", filepath.Join(home, "local"))
			t.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
			if err := os.Unsetenv(config.EnvConfigDir); err != nil {
				t.Fatal(err)
			}
			for _, k := range []string{"EVOLUTION_PROJECT_ID", "CI", "EVO_NO_UPDATE_CHECK", "EVO_FORCE_UPDATE_CHECK", "EVO_LANG"} {
				t.Setenv(k, "")
			}
			origTTY, origVersion, origEngine, origClient := isStderrTTY, version, toolEngine, httpClient
			t.Cleanup(func() { isStderrTTY, version, toolEngine, httpClient = origTTY, origVersion, origEngine, origClient })
			isStderrTTY = func() bool { return true }
			version = "1.9.2"
			writeUpdateCache(t, "1.9.3")
			recorder := &zeroHTTPRecorder{}
			httpClient = &http.Client{Transport: recorder}
			toolEngine = func(overrides map[string]any) (*engine.Engine, error) {
				t.Error("unexpected engine resolution")
				return origEngine(overrides)
			}
			fixture := mountFixture(t)
			for _, sent := range []bool{false, true} {
				_, err := intent.Open(intent.Dir(home), intent.Intent{
					Tool: "redis_create", Name: "unfinished", Counts: true,
					Sent: sent, Ended: sent, PID: 99999999, StartedAt: time.Now().UTC().Add(-time.Hour),
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			if mode != "legacy" {
				if err := os.MkdirAll(filepath.Join(config.Dir(), "intent-decisions"), 0o700); err != nil {
					t.Fatal(err)
				}
				creds := "profiles: ["
				if mode == "credentials only" {
					creds = "profiles:\n  default: &key {key_id: " + fakeKeyID + ", secret: " + fakeSecret + "}\n  work: *key\n"
				}
				writeContextFile(t, config.CredentialsPath(), creds)
				writeContextFile(t, config.SettingsPath(), "profiles: {other: {}}\n")
			}
			runOffline := func(t *testing.T, args ...string) (int, string, string) {
				t.Helper()
				loads := fixture.loads.Load()
				newProcess()
				before := snapshotDirTreeBytes(t, home)
				builds := tools.RegistryBuilds.Load()
				code, out, diag := runCLI(t, "", args...)
				assertTreeUnchanged(t, "HOME", before, snapshotDirTreeBytes(t, home))
				if tools.RegistryBuilds.Load()-builds != 1 || fixture.loads.Load() != loads || len(recorder.snapshot()) != 0 {
					t.Fatal("unexpected registry build, module load or HTTP request")
				}

				return code, out, diag
			}
			t.Run("ru", func(t *testing.T) {
				russianCLI(t)
				for _, args := range [][]string{
					{"configure", "-h", "context"},
					{"configure", "--help", "context"},
					{"--modules=catalog", "-h", "configure", "context"},
					{"--modules=catalog", "configure", "-h", "context"},
				} {
					t.Run(strings.Join(args, " "), func(t *testing.T) {
						code, out, diag := runOffline(t, args...)
						if code != 0 || !strings.Contains(out, "evo configure context [флаги]") || diag != "" {
							t.Fatalf("exit %d, stdout %q, stderr %q", code, out, diag)
						}
					})
				}
				t.Run("secret-stdin", func(t *testing.T) {
					// This flag belongs to configure only. Even a usage error must not migrate profiles.
					code, out, diag := runOffline(t, "configure", "--secret-stdin", "context")
					if code != 1 || out != "" || !strings.Contains(diag, "evo configure context --help") {
						t.Fatalf("exit %d, stdout %q, stderr %q", code, out, diag)
					}
				})
				t.Run("completion", func(t *testing.T) {
					code, out, diag := runOffline(t, "__complete", "--modules=catalog", "-h", "configure", "context", "")
					if code != 0 || strings.TrimSpace(out) != ":4" || strings.Contains(diag, "Error") {
						t.Fatalf("exit %d, stdout %q, stderr %q", code, out, diag)
					}
				})
			})
			const en = "profile settings not found, credentials were not checked"
			const ru = "настройки профиля не найдены, ключ не проверялся"
			for _, tc := range []struct {
				args []string
				want string
			}{
				{[]string{"configure", "context"}, en},
				{[]string{"--profile", "work", "--lang", "ru", "configure", "context"}, ru},
				{[]string{"--lang=ru", "configure", "context"}, ru},
				{[]string{"--profile=work", "--modules=catalog", "configure", "context"}, en},
				{[]string{"--json", "configure", "context"}, en},
				{[]string{"--profile", "work", "configure", "--json", "context"}, en},
				{[]string{"__complete", "configure", "context", "--project-id", ""}, ":4"},
				{[]string{"__complete", "configure", "context", "--region", ""}, ":4"},
				{[]string{"__complete", "configure", "context", ""}, ":4"},
				{[]string{"__complete", "configure", "context", "--zone", ""}, ":4"},
				{[]string{"__complete", "configure", "context", "--lang", ""}, "en\nru\n:4"},
				{[]string{"--no-color", "--profile=work", "__completeNoDesc", "--modules", "catalog", "configure", "context", "--region", ""}, ":4"},
			} {
				t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
					code, out, diag := runOffline(t, tc.args...)
					if code != 0 || !strings.Contains(out, tc.want) || strings.Contains(out+diag, fakeSecret) || strings.Contains(out+diag, fakeKeyID) {
						t.Fatalf("exit %d, stdout %q, stderr %q", code, out, diag)
					}
					if tc.args[len(tc.args)-1] == "" {
						if strings.TrimSpace(out) != tc.want || strings.Contains(diag, "Error") || strings.Contains(diag, "Warning") {
							t.Errorf("completion %q, stderr %q", out, diag)
						}
					} else if diag != "" || (jsonRequested(tc.args) && !json.Valid([]byte(out))) {
						t.Errorf("stdout %q, stderr %q", out, diag)
					}
				})
			}
		})
	}
}

func TestConfigureContextSources(t *testing.T) {
	setupCLI(t)
	t.Setenv("EVOLUTION_PROJECT_ID", "")
	t.Setenv("CLOUDRU_PROFILE", "work")
	t.Setenv("CLOUDRU_KEY_SECRET", "private-env-key")
	t.Setenv("CLOUDRU_TOKEN", "private-token")
	writeContextFile(t, config.CredentialsPath(), "profiles: [")
	writeContextFile(t, config.SettingsPath(), `profiles:
  work: {project_id: "p\e[31m1\r\n", region: profile-zone}
  empty: {}
`)
	read := func(args ...string) configureContext {
		t.Helper()
		code, out, diag := runCLI(t, "", append(args, "configure", "context", "--json")...)
		var c configureContext
		if code != 0 || diag != "" || json.Unmarshal([]byte(out), &c) != nil || strings.Contains(out, "private-") || strings.ContainsAny(out, "\x1b\r") || strings.Contains(out, `\u001b`) {
			t.Fatalf("exit %d, stdout %q, stderr %q", code, out, diag)
		}
		return c
	}
	if c := read(); c.Profile != "work" || c.ProfileSource != "env" || !c.ProfileSettingsFound || c.Notice != "" || c.ProjectSource != "profile" || c.ProjectID != output.SanitizeCell("p\x1b[31m1\r\n") || c.Region != "profile-zone" || c.RegionSource != "profile" || c.ConfigFile != config.SettingsPath() {
		t.Fatal(c)
	}
	if c := read("--profile=empty"); !c.ProfileSettingsFound || c.Notice != "" {
		t.Fatal(c)
	}
	writeContextFile(t, config.ProjectFileName, `project_id: "file\e[32m\n\rproject"
region: file-zone
image_metadata: {password: private-image}
key_id: private-id
api_key: private-api
secret: private-secret
s3: {secret_key: private-s3}
`)
	t.Setenv("CLOUDRU_REGION", "env\x1b[0m\r\nzone")
	p, z := output.SanitizeCell("file\x1b[32m\n\rproject"), output.SanitizeCell("env\x1b[0m\r\nzone")
	if c := read(); c.ProjectID != p || c.ProjectSource != "project" || c.Region != z || c.Zone != z || c.ZoneSource != "env" || c.RegionSource != "env" || filepath.Base(c.ProjectFile) != config.ProjectFileName {
		t.Fatal(c)
	}
	code, out, diag := runCLI(t, "", "configure", "context")
	if code != 0 || diag != "" || strings.ContainsAny(out, "\x1b\r") || strings.Contains(out, "private-") || !strings.Contains(out, p+" (.evo.yaml)") || !strings.Contains(out, z+" (environment)") {
		t.Fatalf("stdout %q, stderr %q", out, diag)
	}
	t.Setenv("CLOUDRU_PROFILE", "absent")
	t.Setenv("CLOUDRU_PROJECT_ID", "env-project")
	if c := read(); c.Profile != "absent" || c.ProfileSettingsFound || c.Notice == "" || c.ProjectID != "env-project" || c.ProjectSource != "env" {
		t.Fatal(c)
	}
	for _, zone := range []string{"--region", "--zone"} {
		if c := read("--profile=work", "--project-id", manualProject, zone, "flag-zone"); c.ProfileSource != "flag" || c.ProjectID != manualProject || c.ProjectSource != "flag" || c.Zone != "flag-zone" || c.RegionSource != "flag" {
			t.Fatal(c)
		}
	}
	if config.PermissionsEnforced() {
		dir := filepath.Join(os.Getenv("HOME"), "configs\x1b[31m\n\rwork")
		t.Setenv(config.EnvConfigDir, dir)
		if c := read(); c.ConfigFile != output.SanitizeCell(config.SettingsPath()) {
			t.Fatal(c.ConfigFile)
		}
	}
	writeContextFile(t, config.ProjectFileName, "disk_size: private-invalid\n")
	if code, out, diag := runCLI(t, "", "configure", "context", "--json"); code != 2 || strings.Contains(out+diag, "private-") || !json.Valid([]byte(diag)) {
		t.Fatalf("invalid YAML: %d %q %q", code, out, diag)
	}
}
