// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/auth"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/login"
	"github.com/shatim-ops/evo-cli/internal/loginworld"
	"github.com/shatim-ops/evo-cli/internal/output"
)

// grantingWorldWithPages points evo login at the fake world and returns a
// function that waits for the browser goroutine and returns the consent and
// done pages served during the run.
func grantingWorldWithPages(t *testing.T, v loginworld.Variant, aud login.Audience, days string) (*loginworld.World, func() (consent, done string)) {
	t.Helper()
	v.AnyLoopbackPort = true
	w := loginworld.New(t, v)
	oldCfg, oldOpen, oldIAM := loginConfig, openBrowser, auth.IAMEndpoint
	t.Cleanup(func() { loginConfig, openBrowser, auth.IAMEndpoint = oldCfg, oldOpen, oldIAM })
	auth.IAMEndpoint = w.URL + "/api/v1/auth/token"
	loginConfig = func(say func(string, string), open func(string) error) login.Config {
		c := login.Default(say, open)
		c.Issuer, c.OrgBase, c.AdminBase, c.KeyToken = w.Issuer, w.URL, w.URL, w.URL+"/api/v1/auth/token"
		c.Trusted = func(u string) bool { return strings.HasPrefix(u, w.URL+"/") }
		c.HTTP = w.Client()
		c.Ports = []int{0}
		return c
	}
	stateRe := regexp.MustCompile(`name="state" value="([^"]+)"`)
	consentRe := regexp.MustCompile(`name="consent" value="([^"]+)"`)
	var consentPage, donePage string
	var opened atomic.Bool
	finished := make(chan struct{})
	openBrowser = func(authURL string) error {
		opened.Store(true)
		go func() {
			defer close(finished)
			// One connection per request: on Windows a keep-alive connection
			// closed by the loopback's Shutdown after /grant can fail the
			// client read with WSAECONNRESET / EOF (see loopback_repeat_test.go).
			c := w.Client()
			if tr, ok := c.Transport.(*http.Transport); ok {
				tr = tr.Clone()
				tr.DisableKeepAlives = true
				c.Transport = tr
			}
			defer c.CloseIdleConnections()
			resp, err := c.Get(authURL)
			if err != nil {
				t.Errorf("browser GET authURL: %v", err)
				return
			}
			resp.Body.Close()
			cb, _ := url.Parse(resp.Header.Get("Location"))
			resp, err = c.Get(cb.String())
			if err != nil {
				t.Errorf("browser GET callback: %v", err)
				return
			}
			page, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil {
				t.Errorf("browser read consent page: %v", err)
				return
			}
			consentPage = string(page)
			m, tok := stateRe.FindSubmatch(page), consentRe.FindSubmatch(page)
			if m == nil || tok == nil {
				return
			}
			r, err := c.PostForm("http://"+cb.Host+"/grant", url.Values{
				"state": {string(m[1])}, "consent": {string(tok[1])},
				"project": {loginworld.Project}, "audience": {string(aud)}, "ttl": {days},
			})
			if err != nil {
				t.Errorf("browser POST /grant: %v", err)
				return
			}
			b, err := io.ReadAll(r.Body)
			r.Body.Close()
			if err != nil {
				t.Errorf("browser read done page: %v", err)
				return
			}
			donePage = string(b)
		}()
		return nil
	}
	return w, func() (string, string) {
		if opened.Load() {
			<-finished
		}
		return consentPage, donePage
	}
}

// TestLoginCLI_ShortKeyWithLongerExistingRole_TextAndJSON verifies separate key
// and shared role terms across RU/EN text and JSON outputs (D6, D13/D14, D55).
func TestLoginCLI_ShortKeyWithLongerExistingRole_TextAndJSON(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	for _, tc := range []struct {
		lang               string
		wantPreviewNoCut   string
		wantKeyLabel       string
		wantRoleUnchanged  string
		wantSharedAccount  string
		wantNoFalseWarning string
	}{
		{
			lang:               i18n.RU,
			wantPreviewNoCut:   "этот вход ее не сократит",
			wantKeyLabel:       "срок ключа — до ",
			wantRoleUnchanged:  "длиннее нового ключа — этим входом не изменена",
			wantSharedAccount:  "общая роль аккаунта evo",
			wantNoFalseWarning: "этим входом не изменена",
		},
		{
			lang:               i18n.EN,
			wantPreviewNoCut:   "this sign-in will not shorten it",
			wantKeyLabel:       "key valid until ",
			wantRoleUnchanged:  "longer than the new key — unchanged by this sign-in",
			wantSharedAccount:  "shared role of account evo",
			wantNoFalseWarning: "unchanged by this sign-in",
		},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			i18n.SetLang(tc.lang)

			// 1. Text mode: short 7d key with longer 30d existing role on account evo.
			t.Run("text", func(t *testing.T) {
				setupCLI(t)
				w, pages := grantingWorldWithPages(t, loginworld.Variant{PermExpiresIn: 30 * 24 * time.Hour}, login.ForMe, "7")
				code, stdout, stderr := runCLI(t, "", "login", "--for", "me", "--key-ttl", "7d")
				consentHTML, doneHTML := pages()
				if code != 0 {
					t.Fatalf("login text exit %d\n%s\n%s", code, stdout, stderr)
				}
				for _, sec := range w.Secrets() {
					if strings.Contains(stdout+stderr+consentHTML+doneHTML, sec) {
						t.Fatalf("secret leaked: %q", sec)
					}
				}
				keys := w.Keys()
				perms := w.Permissions()
				if len(keys) != 1 || len(perms) != 1 {
					t.Fatalf("unexpected cloud state: keys=%d perms=%d", len(keys), len(perms))
				}
				keyDay := keys[0].ExpiredAt.Local().Format("02.01.2006")
				roleDay := perms[0].ExpiresAt.Local().Format("02.01.2006")
				if keyDay == roleDay {
					t.Fatalf("expected distinct key (%s) and role (%s) dates", keyDay, roleDay)
				}

				// Preview page distinguishes key and role dates and states role won't be shortened.
				for _, want := range []string{keyDay, roleDay, tc.wantPreviewNoCut} {
					if !strings.Contains(consentHTML, want) {
						t.Errorf("consent preview lacks %q", want)
					}
				}
				// CLI result distinguishes new key expiry from longer unchanged shared role.
				out := stdout + stderr
				for _, want := range []string{tc.wantKeyLabel + keyDay, roleDay, tc.wantSharedAccount, tc.wantRoleUnchanged} {
					if !strings.Contains(out, want) {
						t.Errorf("CLI result lacks %q:\n%s", want, out)
					}
				}
				// Saved profile records service_account_name so whoami can display it.
				_, creds, found, err := config.LoadProfile("default")
				if err != nil || !found || creds.Login == nil || creds.Login.ServiceAccountName != "evo" {
					t.Fatalf("saved profile login metadata: found=%v err=%v login=%+v", found, err, creds.Login)
				}
			})

			// 2. JSON mode: additive role_unchanged=true alongside distinct key_expires_at and role_expires_at.
			t.Run("json", func(t *testing.T) {
				setupCLI(t)
				wJSON, jsonPages := grantingWorldWithPages(t, loginworld.Variant{PermExpiresIn: 30 * 24 * time.Hour}, login.ForMe, "7")
				code, stdout, stderr := runCLI(t, "", "--json", "login", "--for", "me", "--key-ttl", "7d")
				_, _ = jsonPages()
				if code != 0 {
					t.Fatalf("login --json exit %d\n%s\n%s", code, stdout, stderr)
				}
				for _, sec := range wJSON.Secrets() {
					if strings.Contains(stdout+stderr, sec) {
						t.Fatalf("secret leaked in JSON mode: %q", sec)
					}
				}
				var got map[string]any
				if err := json.Unmarshal([]byte(stdout), &got); err != nil {
					t.Fatalf("invalid JSON %q: %v", stdout, err)
				}
				if got["service_account"] != "evo" || got["reused_account"] != true || got["role_unbounded"] != false || got["role_unchanged"] != true {
					t.Errorf("D6/D55 unexpected JSON flags: %s", stdout)
				}
				if _, hasUnknown := got["role_expiry_unknown"]; hasUnknown {
					t.Errorf("D55 role_expiry_unknown must be omitted for known finite expiry: %s", stdout)
				}
				keyExp, err1 := time.Parse(time.RFC3339, got["key_expires_at"].(string))
				roleExp, err2 := time.Parse(time.RFC3339, got["role_expires_at"].(string))
				if err1 != nil || err2 != nil || roleExp.Sub(keyExp) < 20*24*time.Hour {
					t.Errorf("expected role_expires_at (%v) > key_expires_at (%v) by >=20d (errs %v, %v)", roleExp, keyExp, err1, err2)
				}
			})

			// 3. Control cases: new account and shorter existing role extended to key TTL (no false warnings).
			for _, ctrl := range []struct {
				name    string
				variant loginworld.Variant
			}{
				{name: "control new account", variant: loginworld.Variant{}},
				{name: "control shorter role extended", variant: loginworld.Variant{Perm: loginworld.PermShorter}},
			} {
				t.Run(ctrl.name, func(t *testing.T) {
					t.Run("text", func(t *testing.T) {
						setupCLI(t)
						_, ctrlPages := grantingWorldWithPages(t, ctrl.variant, login.ForMe, "7")
						code, stdout, stderr := runCLI(t, "", "login", "--for", "me", "--key-ttl", "7d")
						ctrlConsent, _ := ctrlPages()
						if code != 0 {
							t.Fatalf("control text exit %d\n%s\n%s", code, stdout, stderr)
						}
						if strings.Contains(ctrlConsent, tc.wantPreviewNoCut) {
							t.Errorf("control preview has false warning %q", tc.wantPreviewNoCut)
						}
						if strings.Contains(stdout+stderr, tc.wantNoFalseWarning) {
							t.Errorf("control CLI output has false warning %q:\n%s%s", tc.wantNoFalseWarning, stdout, stderr)
						}
						if !strings.Contains(stdout+stderr, tc.wantSharedAccount) {
							t.Errorf("control CLI output lacks %q:\n%s%s", tc.wantSharedAccount, stdout, stderr)
						}
					})

					t.Run("json", func(t *testing.T) {
						setupCLI(t)
						_, ctrlJSONPages := grantingWorldWithPages(t, ctrl.variant, login.ForMe, "7")
						code, stdout, stderr := runCLI(t, "", "--json", "login", "--for", "me", "--key-ttl", "7d")
						_, _ = ctrlJSONPages()
						if code != 0 {
							t.Fatalf("control --json exit %d\n%s\n%s", code, stdout, stderr)
						}
						var ctrlJSON map[string]any
						if err := json.Unmarshal([]byte(stdout), &ctrlJSON); err != nil {
							t.Fatalf("invalid control JSON %q: %v", stdout, err)
						}
						if ctrlJSON["role_unchanged"] != false || ctrlJSON["role_unbounded"] != false {
							t.Errorf("control JSON unexpected role flags: %s", stdout)
						}
					})
				})
			}
		})
	}
}

// TestLoginCLI_RoleUnchangedFact_ClockSkew_30sMargin_And_RFC1123 verifies
// factual role_unchanged reporting across RU/EN text, JSON, and HTML (D6, D55).
func TestLoginCLI_RoleUnchangedFact_ClockSkew_30sMargin_And_RFC1123(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	for _, tc := range []struct {
		lang              string
		wantUnchanged     string
		wantStepGranted   string
		wantStepUnchanged string
	}{
		{
			lang:              i18n.RU,
			wantUnchanged:     "этим входом не изменена",
			wantStepGranted:   "роль… выдана",
			wantStepUnchanged: "роль… существующая сохранена без изменений",
		},
		{
			lang:              i18n.EN,
			wantUnchanged:     "unchanged by this sign-in",
			wantStepGranted:   "role… granted",
			wantStepUnchanged: "role… existing role kept unchanged",
		},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			i18n.SetLang(tc.lang)

			t.Run("client clock +2m ahead on first creation: role_unchanged=false in JSON, CLI, and HTML", func(t *testing.T) {
				fixedNow := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
				for _, jsonMode := range []bool{false, true} {
					mode := "text"
					if jsonMode {
						mode = "json"
					}
					t.Run(mode, func(t *testing.T) {
						setupCLI(t)
						w, pages := grantingWorldWithPages(t, loginworld.Variant{
							Now: func() time.Time { return fixedNow },
						}, login.ForMe, "7")
						baseCfg := loginConfig
						loginConfig = func(say func(string, string), open func(string) error) login.Config {
							c := baseCfg(say, open)
							c.Now = func() time.Time { return fixedNow.Add(2 * time.Minute) }
							return c
						}
						args := []string{"login", "--for", "me", "--key-ttl", "7d"}
						if jsonMode {
							args = append([]string{"--json"}, args...)
						}
						code, stdout, stderr := runCLI(t, "", args...)
						_, doneHTML := pages()
						if code != 0 {
							t.Fatalf("json=%v exit %d\n%s\n%s", jsonMode, code, stdout, stderr)
						}
						sawPost := false
						for _, call := range w.Calls() {
							if call == "POST /api/v3/permissions" {
								sawPost = true
							}
						}
						if !sawPost {
							t.Fatalf("expected POST /api/v3/permissions, calls=%v", w.Calls())
						}
						wantHTMLUnchanged := tc.wantUnchanged
						if jsonMode {
							wantHTMLUnchanged = "unchanged by this sign-in"
						}
						if strings.Contains(doneHTML, wantHTMLUnchanged) {
							t.Errorf("json=%v done HTML falsely says unchanged:\n%s", jsonMode, doneHTML)
						}
						if jsonMode {
							var got map[string]any
							if err := json.Unmarshal([]byte(stdout), &got); err != nil {
								t.Fatalf("invalid JSON %q: %v", stdout, err)
							}
							if got["role_unchanged"] != false || got["role_unbounded"] != false {
								t.Errorf("clock skew first login JSON unexpected role flags: %s", stdout)
							}
						} else {
							out := stdout + stderr
							if strings.Contains(out, tc.wantUnchanged) || !strings.Contains(out, tc.wantStepGranted) {
								t.Errorf("clock skew first login CLI output unexpected:\n%s", out)
							}
						}
					})
				}
			})

			t.Run("existing role 30s longer than key: 0 writes and role_unchanged=true in JSON, CLI, and HTML", func(t *testing.T) {
				fixedNow := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
				for _, jsonMode := range []bool{false, true} {
					mode := "text"
					if jsonMode {
						mode = "json"
					}
					t.Run(mode, func(t *testing.T) {
						setupCLI(t)
						w, pages := grantingWorldWithPages(t, loginworld.Variant{
							PermExpiresIn: 7*24*time.Hour + 30*time.Second,
							Now:           func() time.Time { return fixedNow },
						}, login.ForMe, "7")
						baseCfg := loginConfig
						loginConfig = func(say func(string, string), open func(string) error) login.Config {
							c := baseCfg(say, open)
							c.Now = func() time.Time { return fixedNow }
							return c
						}
						args := []string{"login", "--for", "me", "--key-ttl", "7d"}
						if jsonMode {
							args = append([]string{"--json"}, args...)
						}
						code, stdout, stderr := runCLI(t, "", args...)
						_, doneHTML := pages()
						if code != 0 {
							t.Fatalf("json=%v exit %d\n%s\n%s", jsonMode, code, stdout, stderr)
						}
						for _, call := range w.Calls() {
							if call == "POST /api/v3/permissions" || strings.HasPrefix(call, "PUT /api/v3/permissions/") {
								t.Fatalf("expected 0 role writes for +30s existing role, saw %q", call)
							}
						}
						wantHTMLUnchanged := tc.wantUnchanged
						if jsonMode {
							wantHTMLUnchanged = "unchanged by this sign-in"
						}
						if !strings.Contains(doneHTML, wantHTMLUnchanged) {
							t.Errorf("json=%v done HTML lacks unchanged wording %q", jsonMode, wantHTMLUnchanged)
						}
						if jsonMode {
							var got map[string]any
							if err := json.Unmarshal([]byte(stdout), &got); err != nil {
								t.Fatalf("invalid JSON %q: %v", stdout, err)
							}
							if got["role_unchanged"] != true || got["role_unbounded"] != false {
								t.Errorf("+30s existing role JSON unexpected role flags: %s", stdout)
							}
						} else {
							out := stdout + stderr
							if !strings.Contains(out, tc.wantUnchanged) || !strings.Contains(out, tc.wantStepUnchanged) || strings.Contains(out, tc.wantStepGranted) {
								t.Errorf("+30s existing role CLI output unexpected:\n%s", out)
							}
						}
					})
				}
			})

			t.Run("RFC1123 expiresAt in preview and grant: 0 PUT writes, role_unchanged=true, no bogus role_expires_at", func(t *testing.T) {
				setupCLI(t)
				var writes atomic.Int32
				w, pages := grantingWorldWithPages(t, loginworld.Variant{
					PermExpiresIn: 30 * 24 * time.Hour,
					BeforeAdmin: func(rw http.ResponseWriter, r *http.Request) bool {
						if r.URL.Path == "/api/v3/permissions" && r.Method == http.MethodGet {
							rw.Header().Set("Content-Type", "application/json")
							rw.WriteHeader(http.StatusOK)
							_, _ = rw.Write([]byte(`{"permissions":[{"id":"perm-rfc1123","roleName":"` + auth.LoginRoleName + `","primaryRoleId":"role-admin","expiresAt":"Thu, 07 Jan 2027 00:00:00 GMT","enabled":true}]}`))
							return true
						}
						if strings.HasPrefix(r.URL.Path, "/api/v3/permissions") && (r.Method == http.MethodPut || r.Method == http.MethodPost) {
							writes.Add(1)
						}
						return false
					},
				}, login.ForMe, "7")
				code, stdout, stderr := runCLI(t, "", "--json", "login", "--for", "me", "--key-ttl", "7d")
				_, doneHTML := pages()
				if code != 0 {
					t.Fatalf("RFC1123 --json exit %d\n%s\n%s", code, stdout, stderr)
				}
				if writes.Load() != 0 {
					t.Fatalf("expected 0 role writes on RFC1123 expiresAt, got %d; calls=%v", writes.Load(), w.Calls())
				}
				var got map[string]any
				if err := json.Unmarshal([]byte(stdout), &got); err != nil {
					t.Fatalf("invalid JSON %q: %v", stdout, err)
				}
				if got["role_unchanged"] != true || got["role_unbounded"] != false || got["role_expiry_unknown"] != true {
					t.Errorf("D6/D55 RFC1123 JSON unexpected role flags: %s", stdout)
				}
				if _, hasExp := got["role_expires_at"]; hasExp {
					t.Errorf("D55 RFC1123 JSON must omit unparseable role_expires_at: %s", stdout)
				}
				if strings.Contains(doneHTML, "01.01.0001") || !strings.Contains(doneHTML, "unchanged by this sign-in") {
					t.Errorf("RFC1123 done HTML unexpected:\n%s", doneHTML)
				}
			})
		})
	}
}

// TestWhoami_D6_D13_D14_D55_ShowsServiceAccountName verifies whoami
// service_account across CLI text (RU/EN), CLI JSON, and MCP stdio/HTTP
// transports (D6, D13/D14, D55).
func TestWhoami_D6_D13_D14_D55_ShowsServiceAccountName(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	for _, tc := range []struct {
		lang      string
		wantLabel string
	}{
		{lang: i18n.EN, wantLabel: "Account:     "},
		{lang: i18n.RU, wantLabel: "Аккаунт:     "},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			t.Setenv("EVO_LANG", tc.lang)
			i18n.SetLang(tc.lang)
			fc := setupCLI(t)
			stoppedClock(t)
			fc.sub = "sa-1"
			base := httpretry.DefaultBase
			t.Cleanup(func() { httpretry.DefaultBase = base })
			httpretry.DefaultBase = iamAdminDenied{base}

			// Two login profiles (personal + temporary) for the same service account "evo",
			// an explicit "agent" profile, legacy profiles without service_account_name,
			// and a manual configure profile without Login metadata.
			profiles := map[string]config.Credentials{
				"default": {
					KeyID: "pers0000key0001", Secret: "fixture-secret-whoami-1",
					Login: &config.LoginKey{ServiceAccountID: "sa-1", ServiceAccountName: "evo", AccessKeyID: "ak-1", Audience: "me"},
				},
				"temp": {
					KeyID: "temp0000key0002", Secret: "fixture-secret-whoami-2",
					Login: &config.LoginKey{ServiceAccountID: "sa-1", ServiceAccountName: "evo", AccessKeyID: "ak-2", Audience: "me"},
				},
				"agent": {
					KeyID: "agnt0000key0003", Secret: "fixture-secret-whoami-3",
					Login: &config.LoginKey{ServiceAccountID: "sa-2", ServiceAccountName: "evo-agent", AccessKeyID: "ak-3", Audience: "agent"},
				},
				"legacy-me": {
					KeyID: "legm0000key0004", Secret: "fixture-secret-whoami-4",
					Login: &config.LoginKey{ServiceAccountID: "sa-1", AccessKeyID: "ak-4", Audience: "me"},
				},
				"legacy-agent": {
					KeyID: "lega0000key0005", Secret: "fixture-secret-whoami-5",
					Login: &config.LoginKey{ServiceAccountID: "sa-2", AccessKeyID: "ak-5", Audience: "agent"},
				},
				"recorded-custom": {
					KeyID: "recc0000key0007", Secret: "fixture-secret-whoami-7",
					Login: &config.LoginKey{ServiceAccountID: "sa-7", ServiceAccountName: "recorded-name", AccessKeyID: "ak-7", Audience: "me"},
				},
				"v192-legacy": {
					KeyID: "v1920000key0008", Secret: "fixture-secret-whoami-8",
					Login: &config.LoginKey{ServiceAccountID: "sa-192", AccessKeyID: "ak-192", Role: "project_admin", LoggedInAs: "user@example.com"},
				},
				"manual": {
					KeyID: "manu0000key0006", Secret: "fixture-secret-whoami-6",
				},
			}
			for name, creds := range profiles {
				if err := config.SaveProfile(name, config.Profile{ProjectID: "p-1"}, creds); err != nil {
					t.Fatal(err)
				}
			}

			for _, check := range []struct {
				name        string
				profile     string
				envKey      bool
				wantAccount string
			}{
				{name: "me personal profile", profile: "default", wantAccount: "evo"},
				{name: "me temporary profile shares same evo account", profile: "temp", wantAccount: "evo"},
				{name: "agent profile", profile: "agent", wantAccount: "evo-agent"},
				{name: "legacy me profile without service_account_name", profile: "legacy-me", wantAccount: "evo"},
				{name: "legacy agent profile without service_account_name", profile: "legacy-agent", wantAccount: "evo-agent"},
				{name: "recorded service_account_name wins over audience", profile: "recorded-custom", wantAccount: "recorded-name"},
				{name: "v1.9.2 profile without name or audience omits service_account", profile: "v192-legacy"},
				{name: "configure profile omits service_account", profile: "manual"},
				{name: "env key overriding login profile omits service_account", profile: "default", envKey: true},
			} {
				t.Run(check.name, func(t *testing.T) {
					if check.envKey {
						t.Setenv("CLOUDRU_KEY_ID", "envk0000key9999")
						t.Setenv("CLOUDRU_SECRET", "env-secret-9999")
					}
					t.Setenv("CLOUDRU_PROFILE", check.profile)

					// 1. CLI text output (`evo whoami`).
					newProcess()
					code, textOut, textErr := runCLI(t, "", "whoami")
					if code != 0 {
						t.Fatalf("evo whoami exit %d: %s", code, textErr)
					}
					if check.wantAccount == "" {
						if strings.Contains(textOut, tc.wantLabel) {
							t.Errorf("did not expect account line in evo whoami:\n%s", textOut)
						}
					} else if want := tc.wantLabel + check.wantAccount + "\n"; !strings.Contains(textOut, want) {
						t.Errorf("expected %q in evo whoami output:\n%s", want, textOut)
					}

					// 2. CLI JSON output (`evo whoami --json`).
					newProcess()
					code, jsonOut, jsonErr := runCLI(t, "", "whoami", "--json")
					if code != 0 {
						t.Fatalf("evo whoami --json exit %d: %s", code, jsonErr)
					}
					var cliJSON map[string]any
					if err := json.Unmarshal([]byte(jsonOut), &cliJSON); err != nil {
						t.Fatalf("evo whoami --json invalid JSON: %v\n%s", err, jsonOut)
					}
					gotAcct, hasAcct := cliJSON["service_account"]
					if check.wantAccount == "" {
						if hasAcct {
							t.Errorf("evo whoami --json must omit service_account, got %v", gotAcct)
						}
					} else if !hasAcct || gotAcct != check.wantAccount {
						t.Errorf("evo whoami --json service_account = %v (present=%v), want %q", gotAcct, hasAcct, check.wantAccount)
					}

					// 3. MCP `whoami` (stdio + HTTP) matches `evo whoami --json`
					// (in production `evo mcp` switches i18n to EN, matching `--json`).
					i18n.SetLang(i18n.EN)
					calls := mcpTransports(t, nil)
					for tr, call := range calls {
						a := call("whoami", map[string]any{})
						if a.isErr {
							t.Fatalf("MCP %s whoami failed: %+v", tr, a)
						}
						var mcpJSON map[string]any
						if err := json.Unmarshal([]byte(a.text), &mcpJSON); err != nil {
							t.Fatalf("MCP %s whoami invalid JSON: %v\n%s", tr, err, a.text)
						}
						// Normalize token_source (env keys are not cached on disk across calls).
						cliCmp, mcpCmp := mapsClone(cliJSON), mapsClone(mcpJSON)
						delete(cliCmp, "token_source")
						delete(mcpCmp, "token_source")
						if !reflect.DeepEqual(cliCmp, mcpCmp) {
							t.Errorf("D6/D13/D14 MCP %s whoami differs from evo whoami --json:\ncli=%v\nmcp=%v", tr, cliCmp, mcpCmp)
						}
					}
					i18n.SetLang(tc.lang)
				})
			}

			// Direct unit checks of showWhoami: quotes untrusted names and does not
			// duplicate profile lookup when tool output omits service_account.
			t.Run("showWhoami quotes untrusted account name", func(t *testing.T) {
				var buf bytes.Buffer
				payload := `{"profile":"manual","key_id":"manu****0006","credentials_from":"profile","service_account":"bad\nname"}`
				if err := showWhoami(output.NewWithWriter(&buf, output.ModePlain, false), payload); err != nil {
					t.Fatal(err)
				}
				want := tc.wantLabel + `"bad\nname"` + "\n"
				if !strings.Contains(buf.String(), want) {
					t.Errorf("expected %q in showWhoami output:\n%s", want, buf.String())
				}
			})
			t.Run("showWhoami relies solely on tool service_account", func(t *testing.T) {
				var buf bytes.Buffer
				payload := `{"profile":"default","key_id":"pers****0001","credentials_from":"profile","project_id":"p-1","project_from":"profile"}`
				if err := showWhoami(output.NewWithWriter(&buf, output.ModePlain, false), payload); err != nil {
					t.Fatal(err)
				}
				if strings.Contains(buf.String(), tc.wantLabel) {
					t.Errorf("showWhoami must not look up profile when service_account is absent:\n%s", buf.String())
				}
			})
		})
	}
}

func mapsClone(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// TestLoginCLI_D6_D13_D14_D55_JSONRoleContract_ThreeStatesOldAndNewConsumers
// checks all three role expiry states in `evo login --json` (known finite date,
// unbounded role, and unknown/unparseable date) against both a legacy v1.9.2
// consumer and a new v1.10 consumer, verifying key_expires_at is never
// substituted for an unknown role expiry (D6, D13/D14, D55).
func TestLoginCLI_D6_D13_D14_D55_JSONRoleContract_ThreeStatesOldAndNewConsumers(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })
	i18n.SetLang(i18n.EN)

	// Legacy v1.9.2 consumer: only knows key_expires_at, role_expires_at, role_unbounded.
	type legacyConsumer struct {
		KeyExpiresAt  string `json:"key_expires_at"`
		RoleExpiresAt string `json:"role_expires_at"`
		RoleUnbounded bool   `json:"role_unbounded"`
	}
	// New v1.10 consumer: also reads role_unchanged and role_expiry_unknown.
	type currentConsumer struct {
		KeyExpiresAt      string `json:"key_expires_at"`
		RoleExpiresAt     string `json:"role_expires_at"`
		RoleUnbounded     bool   `json:"role_unbounded"`
		RoleUnchanged     bool   `json:"role_unchanged"`
		RoleExpiryUnknown bool   `json:"role_expiry_unknown"`
	}

	fixedNow := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

	for _, tc := range []struct {
		name              string
		variant           loginworld.Variant
		wantRoleUnbounded bool
		wantRoleUnchanged bool
		wantRoleUnknown   bool
		wantRoleDate      bool
	}{
		{
			name:              "known finite role expiry",
			variant:           loginworld.Variant{PermExpiresIn: 30 * 24 * time.Hour, Now: func() time.Time { return fixedNow }},
			wantRoleUnbounded: false,
			wantRoleUnchanged: true,
			wantRoleUnknown:   false,
			wantRoleDate:      true,
		},
		{
			name:              "unbounded role",
			variant:           loginworld.Variant{Perm: loginworld.PermForever, Now: func() time.Time { return fixedNow }},
			wantRoleUnbounded: true,
			wantRoleUnchanged: true,
			wantRoleUnknown:   false,
			wantRoleDate:      false,
		},
		{
			name: "unknown unparseable role expiry",
			variant: loginworld.Variant{
				PermExpiresIn: 30 * 24 * time.Hour,
				Now:           func() time.Time { return fixedNow },
				BeforeAdmin: func(rw http.ResponseWriter, r *http.Request) bool {
					if r.URL.Path == "/api/v3/permissions" && r.Method == http.MethodGet {
						rw.Header().Set("Content-Type", "application/json")
						rw.WriteHeader(http.StatusOK)
						_, _ = rw.Write([]byte(`{"permissions":[{"id":"perm-rfc1123","roleName":"` + auth.LoginRoleName + `","primaryRoleId":"role-admin","expiresAt":"Thu, 07 Jan 2027 00:00:00 GMT","enabled":true}]}`))
						return true
					}
					return false
				},
			},
			wantRoleUnbounded: false,
			wantRoleUnchanged: true,
			wantRoleUnknown:   true,
			wantRoleDate:      false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupCLI(t)
			_, pages := grantingWorldWithPages(t, tc.variant, login.ForMe, "7")
			baseCfg := loginConfig
			loginConfig = func(say func(string, string), open func(string) error) login.Config {
				c := baseCfg(say, open)
				c.Now = func() time.Time { return fixedNow }
				return c
			}
			code, stdout, stderr := runCLI(t, "", "--json", "login", "--for", "me", "--key-ttl", "7d")
			_, _ = pages()
			if code != 0 {
				t.Fatalf("D6/D55 login --json (%s) exit %d\n%s\n%s", tc.name, code, stdout, stderr)
			}

			var raw map[string]any
			if err := json.Unmarshal([]byte(stdout), &raw); err != nil {
				t.Fatalf("D6/D55 invalid JSON %q: %v", stdout, err)
			}
			var oldC legacyConsumer
			if err := json.Unmarshal([]byte(stdout), &oldC); err != nil {
				t.Fatalf("D55 legacy consumer decode failed: %v", err)
			}
			var newC currentConsumer
			if err := json.Unmarshal([]byte(stdout), &newC); err != nil {
				t.Fatalf("D55 current consumer decode failed: %v", err)
			}

			if oldC.KeyExpiresAt == "" || newC.KeyExpiresAt != oldC.KeyExpiresAt {
				t.Fatalf("D55 key_expires_at missing or mismatched: old=%q new=%q", oldC.KeyExpiresAt, newC.KeyExpiresAt)
			}
			if oldC.RoleUnbounded != tc.wantRoleUnbounded || newC.RoleUnbounded != tc.wantRoleUnbounded {
				t.Errorf("D55 role_unbounded: old=%v new=%v, want %v", oldC.RoleUnbounded, newC.RoleUnbounded, tc.wantRoleUnbounded)
			}
			if newC.RoleUnchanged != tc.wantRoleUnchanged {
				t.Errorf("D55 role_unchanged = %v, want %v", newC.RoleUnchanged, tc.wantRoleUnchanged)
			}
			if newC.RoleExpiryUnknown != tc.wantRoleUnknown {
				t.Errorf("D55 role_expiry_unknown = %v, want %v (raw=%s)", newC.RoleExpiryUnknown, tc.wantRoleUnknown, stdout)
			}
			_, hasUnknownKey := raw["role_expiry_unknown"]
			if hasUnknownKey != tc.wantRoleUnknown {
				t.Errorf("D55 role_expiry_unknown key presence = %v, want %v (omitempty)", hasUnknownKey, tc.wantRoleUnknown)
			}
			_, hasRoleDateKey := raw["role_expires_at"]
			if hasRoleDateKey != tc.wantRoleDate {
				t.Errorf("D55 role_expires_at key presence = %v, want %v (raw=%s)", hasRoleDateKey, tc.wantRoleDate, stdout)
			}
			if tc.wantRoleDate {
				if oldC.RoleExpiresAt == "" || oldC.RoleExpiresAt == oldC.KeyExpiresAt {
					t.Errorf("D55 known longer role must emit distinct role_expires_at=%q vs key_expires_at=%q", oldC.RoleExpiresAt, oldC.KeyExpiresAt)
				}
			} else {
				// Neither consumer may ever receive key_expires_at substituted into role_expires_at.
				if oldC.RoleExpiresAt != "" || newC.RoleExpiresAt != "" {
					t.Errorf("D55 role_expires_at must be empty when unbounded/unknown, got old=%q new=%q (key=%q)", oldC.RoleExpiresAt, newC.RoleExpiresAt, oldC.KeyExpiresAt)
				}
			}
		})
	}
}

// TestLoginCLI_MissingProductRole_RUENAndJSON verifies that a missing product
// role during existing-permission verification keeps the public API_ERROR /
// exit 5 classification and the refused() recovery hint across RU, EN, and
// --json CLI outputs.
func TestLoginCLI_MissingProductRole_RUENAndJSON(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	for _, tc := range []struct {
		name     string
		lang     string
		asJSON   bool
		wantMsg  string
		wantHint string
	}{
		{
			name:     "en_text",
			lang:     i18n.EN,
			wantMsg:  "iam: no product role " + auth.LoginRoleName,
			wantHint: "Run evo login again",
		},
		{
			name:     "ru_text",
			lang:     i18n.RU,
			wantMsg:  "iam: продуктовая роль " + auth.LoginRoleName + " не найдена",
			wantHint: "Повторите evo login",
		},
		{
			name:     "json_from_en",
			lang:     i18n.EN,
			asJSON:   true,
			wantMsg:  "iam: no product role " + auth.LoginRoleName,
			wantHint: "Run evo login again",
		},
		{
			name:     "json_from_ru",
			lang:     i18n.RU,
			asJSON:   true,
			wantMsg:  "iam: no product role " + auth.LoginRoleName,
			wantHint: "Run evo login again",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupCLI(t)
			i18n.SetLang(tc.lang)
			variant := loginworld.Variant{
				AccountExists: true,
				Perm:          loginworld.PermLonger,
				BeforeAdmin: func(rw http.ResponseWriter, r *http.Request) bool {
					if r.URL.Path == "/api/v1/roles" {
						rw.Header().Set("Content-Type", "application/json")
						_, _ = rw.Write([]byte(`{"roles":[]}`))
						return true
					}
					return false
				},
			}
			_, pages := grantingWorldWithPages(t, variant, login.ForMe, "7")

			var args []string
			if tc.asJSON {
				args = append(args, "--json")
			}
			args = append(args, "login", "--for", "me", "--key-ttl", "7d")
			code, stdout, stderr := runCLI(t, "", args...)
			_, _ = pages()

			if code != 5 {
				t.Fatalf("exit code = %d, want 5 (API_ERROR)\nstdout=%s\nstderr=%s", code, stdout, stderr)
			}
			if tc.asJSON {
				var env struct {
					Error struct {
						Code    int            `json:"code"`
						Reason  string         `json:"reason"`
						Message string         `json:"message"`
						Hint    string         `json:"hint"`
						Details map[string]any `json:"details"`
					} `json:"error"`
				}
				lines := strings.Split(strings.TrimSpace(stderr), "\n")
				last := strings.TrimSpace(lines[len(lines)-1])
				if err := json.Unmarshal([]byte(last), &env); err != nil {
					t.Fatalf("invalid JSON error line %q: %v (stderr=%s)", last, err, stderr)
				}
				if env.Error.Code != 5 || env.Error.Reason != "API_ERROR" {
					t.Errorf("error = %+v, want code=5 reason=API_ERROR (raw=%s)", env.Error, last)
				}
				if env.Error.Details["step"] != "permission" {
					t.Errorf("details.step = %v, want permission (raw=%s)", env.Error.Details["step"], last)
				}
				if !strings.Contains(env.Error.Message, tc.wantMsg) {
					t.Errorf("error.message = %q, want substring %q", env.Error.Message, tc.wantMsg)
				}
				if !strings.Contains(env.Error.Hint, tc.wantHint) {
					t.Errorf("error.hint = %q, want substring %q", env.Error.Hint, tc.wantHint)
				}
				return
			}
			combined := stdout + "\n" + stderr
			if !strings.Contains(combined, tc.wantMsg) {
				t.Errorf("output missing %q:\n%s", tc.wantMsg, combined)
			}
			if !strings.Contains(combined, tc.wantHint) {
				t.Errorf("output missing hint %q:\n%s", tc.wantHint, combined)
			}
		})
	}
}
