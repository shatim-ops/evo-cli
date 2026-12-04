// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
)

func TestAllowProjectFlagOccurrences(t *testing.T) {
	setupCLI(t)
	const second = "abcdef00-0000-4000-8000-000000000002"
	for _, values := range [][]string{
		{allowedProject, ""}, {"", allowedProject}, {"," + allowedProject}, {allowedProject + ","},
		{allowedProject + ",," + second}, {allowedProject + ",\t" + second}, {allowedProject + "\n"},
		{allowedProject + ", " + second[:8] + " " + second[8:]},
	} {
		args := []string{"--json", "mcp"}
		for _, v := range values {
			args = append(args, "--allow-project="+v)
		}
		code, out, log := runCLI(t, "", args...)
		if code != 1 || !strings.Contains(out+log, `"USAGE"`) || strings.Contains(out+log, allowedProject) || strings.Contains(out+log, second) {
			t.Errorf("invalid project list %q: exit=%d, output=%s%s", values, code, out, log)
		}
	}
	saveProfile(t, "default", second)
	for _, flags := range [][]string{{"--allow-project", allowedProject + ", " + strings.ToUpper(second)}, {"--allow-project", allowedProject, "--allow-project", " " + strings.ToUpper(second) + " "}} {
		req := roRequest("tools/call", map[string]any{"name": "whoami"})
		code, out, log := runCLI(t, stdioInit+string(req)+"\n", append([]string{"mcp"}, flags...)...)
		_, body, ok := strings.Cut(out, "\n")
		if code != 0 || !ok {
			t.Fatalf("valid list: exit %d: %s%s", code, out, log)
		}
		a, _ := roDecode(t, []byte(body))
		if a.isErr || parseObject(a.text)["project_id"] != second {
			t.Errorf("second project with %q: %+v", flags, a)
		}
	}
}

func TestBoundProjectConfigurationChanges(t *testing.T) {
	const foreign = "fedcba00-0000-4000-8000-00000000000f"
	const another = "dddddd00-0000-4000-8000-00000000000f"
	for _, tr := range []struct{ before, after, oldZone, newZone string }{
		{allowedProject, foreign, "zone-one", "private-zone-two"},
		{foreign, allowedProject, "private-zone-one", "zone-two"},
		{foreign, another, "private-zone-one", "private-zone-two"},
		{foreign, foreign, "private-zone-one", "private-zone-two"},
	} {
		t.Run(tr.before+"/"+tr.after, func(t *testing.T) {
			setupCLI(t)
			write := func(project, zone string) {
				t.Helper()
				if err := config.SaveProfile("default", config.Profile{ProjectID: project, Region: zone}, config.Credentials{KeyID: fakeKeyID, Secret: fakeSecret}); err != nil {
					t.Fatal(err)
				}
			}
			write(tr.before, tr.oldZone)
			calls := mcpTransports(t, []string{allowedProject})
			if tr.before == foreign {
				for transport, call := range calls {
					a := call("vm_list", nil)
					if !a.isErr || parseObject(a.text)["reason"] != "CONFIG_INVALID" || !strings.Contains(a.text, "project_id") || strings.Contains(a.text, foreign) || strings.Contains(a.text, "private-zone") {
						t.Errorf("%s refused default: %+v", transport, a)
					}
				}
			}
			write(tr.after, tr.newZone)
			for transport, call := range calls {
				a := call("agent_skill", map[string]any{"group": "vm"})
				if a.isErr || parseObject(a.text)["config_changed"] == nil || strings.Contains(a.text, foreign) || strings.Contains(a.text, another) || strings.Contains(a.text, "private-zone") {
					t.Errorf("%s config_changed = %v", transport, parseObject(a.text)["config_changed"])
				}
				if tr.before == allowedProject {
					a = call("whoami", nil)
					if a.isErr || parseObject(a.text)["project_id"] != allowedProject {
						t.Errorf("%s lost pinned project: %+v", transport, a)
					}
				}
			}
		})
	}
}

func TestBoundConfigurationError(t *testing.T) {
	setupCLI(t)
	t.Setenv("CLOUDRU_PROFILE", "profile-path-canary")
	for tr, call := range mcpTransports(t, []string{allowedProject}) {
		a := call("vm_list", nil)
		if !a.isErr || parseObject(a.text)["reason"] != "CONFIG_INVALID" || strings.Contains(a.text, config.Dir()) || strings.Contains(a.text, "profile-path-canary") || parseObject(a.text)["hint"] == nil {
			t.Errorf("%s config error: %+v", tr, a)
		}
	}
}

func TestMCPProjectOverrideWarningOnStderr(t *testing.T) {
	for _, mode := range []string{"unrestricted", "restricted"} {
		t.Run(mode, func(t *testing.T) {
			setupCLI(t)
			saveProfile(t, "default", otherProject)
			t.Setenv("CLOUDRU_PROJECT_ID", allowedProject)
			args := []string{"mcp"}
			if mode == "restricted" {
				args = append(args, "--allow-project", allowedProject)
			}
			req := roRequest("tools/call", map[string]any{"name": "whoami"})
			code, out, stderr := runCLI(t, stdioInit+string(req)+"\n", args...)
			_, reply, ok := strings.Cut(out, "\n")
			if code != 0 || !ok {
				t.Fatalf("stdio session: exit %d: %s%s", code, out, stderr)
			}
			a, _ := roDecode(t, []byte(reply))
			if a.isErr || parseObject(a.text)["project_id"] != allowedProject {
				t.Fatalf("whoami did not use configured project: %+v", a)
			}
			if strings.Contains(stderr, otherProject) != (mode == "unrestricted") {
				t.Errorf("profile project in %s stderr: %s", mode, stderr)
			}
		})
	}
}

func TestBoundDoctorConfigurationWarnings(t *testing.T) {
	const foreign = "bbbbbb00-0000-4000-8000-00000000000f"
	for _, source := range []string{"CLOUDRU_PROJECT_ID", "EVOLUTION_PROJECT_ID", "project file", "agent key"} {
		t.Run(source, func(t *testing.T) {
			setupCLI(t)
			saveProfile(t, "default", foreign)
			switch source {
			case "project file":
				if err := os.WriteFile(filepath.Base(projectConfigPath()), []byte(fmt.Sprintf("project_id: %s\n", allowedProject)), 0600); err != nil {
					t.Fatal(err)
				}
			case "agent key":
				t.Setenv("EVOLUTION_SERVICE_ACCOUNT_KEY_ID", fakeKeyID)
				t.Setenv("EVOLUTION_SERVICE_ACCOUNT_KEY_SECRET", fakeSecret)
				t.Setenv("EVOLUTION_PROJECT_ID", foreign)
				t.Setenv("CLOUDRU_PROJECT_ID", allowedProject)
			default:
				t.Setenv(source, allowedProject)
			}
			// The unrestricted config reports the override and its source.
			cfg, err := configOf(scopeOverrides())
			if err != nil || !strings.Contains(strings.Join(cfg.Warnings, " "), foreign) {
				t.Fatalf("missing fixture warning: %v %v", cfg.Warnings, err)
			}
			a := mcpTransports(t, []string{allowedProject})["stdio"]("doctor", nil)
			if parseObject(a.text)["checks"] == nil || strings.Contains(a.text, foreign) || strings.Contains(a.text, config.Dir()) {
				t.Errorf("doctor exposed configuration warning in %s", a.text)
			}
		})
	}
}

// Serve IAM's project permissions and service-account keys locally. The token
// endpoint and organization inventory are supplied by setupCLI.
type projectRoleTransport struct {
	base    http.RoundTripper
	revoked bool
}

func (tr projectRoleTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host != "iam.api.cloud.ru" {
		return tr.base.RoundTrip(r)
	}
	w := httptest.NewRecorder()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.URL.Path == "/api/v3/permissions" && strings.Contains(r.URL.Query().Get("filter"), allowedProject):
		fmt.Fprint(w, `{"permissions":[{"roleName":"fixture-reader","enabled":true}]}`)
	case r.URL.Path == "/api/v2/serviceAccounts/fixture-account/accessKeys":
		if tr.revoked {
			fmt.Fprint(w, `{"accessKeys":[]}`)
		} else {
			fmt.Fprintf(w, `{"accessKeys":[{"keyId":%q,"expiredAt":"2099-12-01T00:00:00Z"}]}`, fakeKeyID)
		}
	default:
		http.Error(w, "unexpected IAM request", http.StatusBadRequest)
	}
	return w.Result(), nil
}

func TestBoundIdentityOnTheWire(t *testing.T) {
	for _, tr := range []string{"stdio", "http"} {
		for _, tool := range []string{"whoami", "doctor"} {
			if tr == "http" && tool == "doctor" {
				continue
			}
			for _, revoked := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/revoked-%t", tr, tool, revoked), func(t *testing.T) {
					fc := setupCLI(t)
					fc.sub = "fixture-account"
					saveProfile(t, "default", allowedProject)
					old := httpretry.DefaultBase
					httpretry.DefaultBase = projectRoleTransport{old, revoked}
					t.Cleanup(func() { httpretry.DefaultBase = old })
					if revoked {
						cfg, err := configOf(scopeOverrides())
						if err != nil {
							t.Fatal(err)
						}
						if _, err := tokenProvider(cfg).Token(t.Context()); err != nil {
							t.Fatal(err)
						}
						fc.iamStatus = http.StatusUnauthorized
					}
					a := mcpTransports(t, []string{allowedProject})[tr](tool, nil)
					if a.isErr != revoked || a.rpcErr != "" || fc.orgCalls.Load() != 0 || strings.Contains(a.text, "visible_projects") || strings.Contains(a.text, "key scope") {
						t.Fatalf("identity response: %+v, organization calls %d", a, fc.orgCalls.Load())
					}
					if revoked {
						if parseObject(a.text)["reason"] != "AUTH_FAILED" || fc.iamCalls.Load() < 2 {
							t.Fatalf("revocation not verified: %+v, token requests %d", a, fc.iamCalls.Load())
						}
					} else if !strings.Contains(a.text, "fixture-reader") || !strings.Contains(a.text, "2099-12-01") {
						t.Errorf("missing permitted role or key expiry: %s", a.text)
					}
				})
			}
		}
	}
}
