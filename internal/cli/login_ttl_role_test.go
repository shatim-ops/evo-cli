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
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/auth"
	"github.com/shatim-ops/evo-cli/internal/config"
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
					t.Errorf("unexpected JSON flags: %s", stdout)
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
							_, _ = rw.Write([]byte(`{"permissions":[{"id":"perm-rfc1123","roleName":"` + auth.LoginRoleName + `","expiresAt":"Thu, 07 Jan 2027 00:00:00 GMT","enabled":true}]}`))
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
				if got["role_unchanged"] != true || got["role_unbounded"] != false {
					t.Errorf("RFC1123 JSON unexpected role flags: %s", stdout)
				}
				if _, hasExp := got["role_expires_at"]; hasExp {
					t.Errorf("RFC1123 JSON must omit unparseable role_expires_at: %s", stdout)
				}
				if strings.Contains(doneHTML, "01.01.0001") || !strings.Contains(doneHTML, "unchanged by this sign-in") {
					t.Errorf("RFC1123 done HTML unexpected:\n%s", doneHTML)
				}
			})
		})
	}
}

func TestWhoami_ShowsServiceAccountName(t *testing.T) {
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
			i18n.SetLang(tc.lang)
			setupCLI(t)

			// Two login profiles (personal + temporary) for the same service account "evo".
			personal := config.Credentials{
				KeyID: "pers0000key0001", Secret: "sec-1",
				Login: &config.LoginKey{ServiceAccountID: "sa-1", ServiceAccountName: "evo", AccessKeyID: "ak-1", Audience: "me"},
			}
			temp := config.Credentials{
				KeyID: "temp0000key0002", Secret: "sec-2",
				Login: &config.LoginKey{ServiceAccountID: "sa-1", ServiceAccountName: "evo", AccessKeyID: "ak-2", Audience: "me"},
			}
			// Legacy login profile saved before service_account_name existed (fallback from audience).
			legacyAgent := config.Credentials{
				KeyID: "agnt0000key0003", Secret: "sec-3",
				Login: &config.LoginKey{ServiceAccountID: "sa-2", AccessKeyID: "ak-3", Audience: "agent"},
			}
			// Manual console/configure profile without Login metadata.
			manual := config.Credentials{KeyID: "manu0000key0004", Secret: "sec-4"}

			for name, creds := range map[string]config.Credentials{
				"default": personal, "temp": temp, "agent": legacyAgent, "manual": manual,
			} {
				if err := config.SaveProfile(name, config.Profile{ProjectID: "p-1"}, creds); err != nil {
					t.Fatal(err)
				}
			}

			for _, check := range []struct {
				name    string
				payload string
				want    string
				absent  bool
			}{
				{
					name:    "personal key shows evo",
					payload: `{"profile":"default","key_id":"pers****0001","credentials_from":"profile","project_id":"p-1","project_from":"profile"}`,
					want:    tc.wantLabel + "evo\n",
				},
				{
					name:    "temporary key shows same evo account",
					payload: `{"profile":"temp","key_id":"temp****0002","credentials_from":"profile","project_id":"p-1","project_from":"profile"}`,
					want:    tc.wantLabel + "evo\n",
				},
				{
					name:    "legacy agent profile falls back from audience",
					payload: `{"profile":"agent","key_id":"agnt****0003","credentials_from":"profile","project_id":"p-1","project_from":"profile"}`,
					want:    tc.wantLabel + "evo-agent\n",
				},
				{
					name:    "manual configure key omits account",
					payload: `{"profile":"manual","key_id":"manu****0004","credentials_from":"profile","project_id":"p-1","project_from":"profile"}`,
					absent:  true,
				},
				{
					name:    "env credentials do not leak profile account",
					payload: `{"profile":"default","key_id":"envk****9999","credentials_from":"env (CLOUDRU_KEY_ID)","project_id":"p-1","project_from":"profile"}`,
					absent:  true,
				},
				{
					name:    "untrusted account name is quoted",
					payload: `{"profile":"manual","key_id":"manu****0004","credentials_from":"profile","service_account":"bad\nname"}`,
					want:    tc.wantLabel + `"bad\nname"` + "\n",
				},
			} {
				t.Run(check.name, func(t *testing.T) {
					var buf bytes.Buffer
					if err := showWhoami(output.NewWithWriter(&buf, output.ModePlain, false), check.payload); err != nil {
						t.Fatal(err)
					}
					got := buf.String()
					if check.absent {
						if strings.Contains(got, tc.wantLabel) {
							t.Errorf("did not expect account line:\n%s", got)
						}
						return
					}
					if !strings.Contains(got, check.want) {
						t.Errorf("expected %q in whoami output:\n%s", check.want, got)
					}
				})
			}
		})
	}
}
