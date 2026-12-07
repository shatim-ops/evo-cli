// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package login

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/auth"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/loginworld"
)

func TestLogin_ShortKeyWithLongerExistingRole_PreviewAndDonePage(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	for _, tc := range []struct {
		lang              string
		wantPreviewKey    string
		wantPreviewNoCut  string
		wantPreviewNoChg  string
		wantDoneUnchanged string
		wantUnbounded     string
	}{
		{
			lang:              i18n.RU,
			wantPreviewKey:    "Новый ключ — до ",
			wantPreviewNoCut:  "этот вход ее не сократит",
			wantPreviewNoChg:  "этот вход ее не изменит",
			wantDoneUnchanged: "этим входом не изменена",
			wantUnbounded:     "бессрочно",
		},
		{
			lang:              i18n.EN,
			wantPreviewKey:    "New key — until ",
			wantPreviewNoCut:  "this sign-in will not shorten it",
			wantPreviewNoChg:  "this sign-in will not change it",
			wantDoneUnchanged: "unchanged by this sign-in",
			wantUnbounded:     "with no end date",
		},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			i18n.SetLang(tc.lang)

			t.Run("short 7d key with existing 30d role", func(t *testing.T) {
				w := newWorld(t, loginworld.Variant{PermExpiresIn: 30 * 24 * time.Hour})
				r := login(t, w, &browser{form: func(f url.Values) { f.Set("ttl", "7") }}, Choice{For: ForMe, Days: 7}, nil, nil)
				if r.err != nil {
					t.Fatalf("login failed: %v", r.err)
				}
				if !r.res.AccountReused || !r.res.RoleKept || r.res.RoleUnbounded {
					t.Fatalf("unexpected result flags: reused=%v kept=%v unbounded=%v", r.res.AccountReused, r.res.RoleKept, r.res.RoleUnbounded)
				}
				if r.res.RoleExpiresAt.Sub(r.res.KeyExpiresAt) < 20*24*time.Hour {
					t.Fatalf("role expiry %s is not longer than key expiry %s", r.res.RoleExpiresAt, r.res.KeyExpiresAt)
				}
				for _, call := range w.Calls() {
					if call == "POST /api/v3/permissions" || strings.HasPrefix(call, "PUT /api/v3/permissions/") {
						t.Errorf("existing longer role must not be modified, saw %q", call)
					}
				}
				for _, sec := range w.Secrets() {
					if strings.Contains(r.b.consent+r.b.page+r.out, sec) {
						t.Fatalf("secret leaked in login channels: %q", sec)
					}
				}

				keyDate := day(r.res.KeyExpiresAt)
				roleDate := day(r.res.RoleExpiresAt)
				if keyDate == roleDate {
					t.Fatalf("test setup error: key date %q equals role date %q", keyDate, roleDate)
				}

				// Preview (consent page): separately shows the new 7d key and the existing 30d shared role.
				planMatch := regexp.MustCompile(`(?s)<div class="plan".*?</div>`).FindString(r.b.consent)
				if planMatch == "" {
					t.Fatalf("consent page has no plan block")
				}
				planText := visibleText(planMatch)
				for _, want := range []string{tc.wantPreviewKey + keyDate, roleDate, tc.wantPreviewNoCut} {
					if !strings.Contains(planText, want) {
						t.Errorf("consent preview lacks %q:\n%s", want, planText)
					}
				}
				// CSS activates the override for (a-me, t-7, p0) only — not for 30d, 90d, or agent.
				wantShow7 := "#a-me:checked ~ #t-7:checked ~ .cbody:has(#p0:checked) .s-er-p0-me { display: inline; }"
				wantHide7 := "#a-me:checked ~ #t-7:checked ~ .cbody:has(#p0:checked) .role-default { display: none; }"
				for _, rule := range []string{wantShow7, wantHide7} {
					if !strings.Contains(r.b.consent, rule) {
						t.Errorf("consent CSS missing rule %q", rule)
					}
				}
				for _, unwanted := range []string{
					"#a-me:checked ~ #t-30:checked ~ .cbody:has(#p0:checked) .s-er-p0-me",
					"#a-me:checked ~ #t-90:checked ~ .cbody:has(#p0:checked) .s-er-p0-me",
					"#a-agent:checked ~ #t-7:checked ~ .cbody:has(#p0:checked) .s-er-p0-agent",
				} {
					if strings.Contains(r.b.consent, unwanted) {
						t.Errorf("consent CSS unexpectedly contains rule %q", unwanted)
					}
				}

				// Done page: separately shows the new 7d key and the kept 30d shared role.
				doneText := visibleText(r.b.page)
				for _, want := range []string{keyDate, roleDate, tc.wantDoneUnchanged} {
					if !strings.Contains(doneText, want) {
						t.Errorf("done page lacks %q:\n%s", want, doneText)
					}
				}
			})

			t.Run("short 7d key with existing unbounded role", func(t *testing.T) {
				w := newWorld(t, loginworld.Variant{Perm: loginworld.PermForever})
				r := login(t, w, &browser{form: func(f url.Values) { f.Set("ttl", "7") }}, Choice{For: ForMe, Days: 7}, nil, nil)
				if r.err != nil {
					t.Fatalf("login failed: %v", r.err)
				}
				if !r.res.RoleUnbounded || !r.res.RoleKept {
					t.Fatalf("expected unbounded kept role, got %+v", r.res)
				}
				keyDate := day(r.res.KeyExpiresAt)
				planText := visibleText(regexp.MustCompile(`(?s)<div class="plan".*?</div>`).FindString(r.b.consent))
				for _, want := range []string{tc.wantPreviewKey + keyDate, tc.wantUnbounded, tc.wantPreviewNoChg} {
					if !strings.Contains(planText, want) {
						t.Errorf("unbounded consent preview lacks %q:\n%s", want, planText)
					}
				}
				doneText := visibleText(r.b.page)
				for _, want := range []string{keyDate, tc.wantUnbounded, tc.wantDoneUnchanged} {
					if !strings.Contains(doneText, want) {
						t.Errorf("unbounded done page lacks %q:\n%s", want, doneText)
					}
				}
			})

			for _, ctrl := range []struct {
				name    string
				variant loginworld.Variant
				wantPut bool
			}{
				{name: "control: new account 7d key", variant: loginworld.Variant{}},
				{name: "control: shorter existing role extended to 7d", variant: loginworld.Variant{Perm: loginworld.PermShorter}, wantPut: true},
			} {
				t.Run(ctrl.name, func(t *testing.T) {
					w := newWorld(t, ctrl.variant)
					r := login(t, w, &browser{form: func(f url.Values) { f.Set("ttl", "7") }}, Choice{For: ForMe, Days: 7}, nil, nil)
					if r.err != nil {
						t.Fatalf("login failed: %v", r.err)
					}
					if r.res.RoleKept || r.res.RoleUnbounded {
						t.Fatalf("control case should not report RoleKept/RoleUnbounded: %+v", r.res)
					}
					if ctrl.wantPut {
						sawPut := false
						for _, call := range w.Calls() {
							if strings.HasPrefix(call, "PUT /api/v3/permissions/") {
								sawPut = true
							}
						}
						if !sawPut {
							t.Errorf("expected PUT /api/v3/permissions/ to extend shorter role, calls: %v", w.Calls())
						}
					}
					planText := visibleText(regexp.MustCompile(`(?s)<div class="plan".*?</div>`).FindString(r.b.consent))
					keyDate := day(r.res.KeyExpiresAt)
					if !strings.Contains(planText, tc.wantPreviewKey+keyDate) {
						t.Errorf("control preview lacks key expiry %q:\n%s", tc.wantPreviewKey+keyDate, planText)
					}
					for _, bad := range []string{tc.wantPreviewNoCut, tc.wantPreviewNoChg, "s-er-"} {
						if strings.Contains(r.b.consent, bad) {
							t.Errorf("control consent preview has false warning %q", bad)
						}
					}
					doneText := visibleText(r.b.page)
					if strings.Contains(doneText, tc.wantDoneUnchanged) {
						t.Errorf("control done page has false unchanged warning:\n%s", doneText)
					}
				})
			}
		})
	}
}

func loginWithConfig(t *testing.T, w *loginworld.World, b *browser, ch Choice, tweak func(*Config)) run {
	t.Helper()
	b.t, b.w, b.ended = t, w, make(chan struct{})
	var out bytes.Buffer
	r := run{b: b}
	st := &memStore{}
	cfg := worldConfig(w, &out, b.open)
	cfg.Tell = func(line string) { fmt.Fprintln(&out, line) }
	cfg.IntentDir = filepath.Join(t.TempDir(), "intents")
	if tweak != nil {
		tweak(&cfg)
	}
	res, err := Login(context.Background(), cfg, ch, st)
	r.saved, r.auds = st.saved, st.auds
	r.res, r.err, r.out = res, err, out.String()
	<-b.ended
	return r
}

func TestLogin_RolePreview403_HonestNeutralTextAndLoginSucceeds(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	for _, tc := range []struct {
		lang        string
		wantKey     string
		wantNeutral string
		forbidRole  string
	}{
		{
			lang:        i18n.RU,
			wantKey:     "Новый ключ — до ",
			wantNeutral: "не короче срока ключа; более длительную этот вход не сократит",
			forbidRole:  "общая роль «" + auth.LoginRoleDisplayName + "» — до ",
		},
		{
			lang:        i18n.EN,
			wantKey:     "New key — until ",
			wantNeutral: "at least for the key term; a longer one will not be shortened",
			forbidRole:  "shared role “" + auth.LoginRoleDisplayName + "” — until ",
		},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			i18n.SetLang(tc.lang)
			for _, denyPath := range []string{"/api/v2/serviceAccounts", "/api/v3/permissions"} {
				t.Run("403 on "+denyPath, func(t *testing.T) {
					var inPreview atomic.Bool
					inPreview.Store(true)
					var deniedCalls atomic.Int32

					w := newWorld(t, loginworld.Variant{
						PermExpiresIn: 30 * 24 * time.Hour,
						BeforeAdmin: func(rw http.ResponseWriter, r *http.Request) bool {
							if inPreview.Load() && r.Method == http.MethodGet && r.URL.Path == denyPath {
								deniedCalls.Add(1)
								rw.Header().Set("Content-Type", "application/json")
								rw.WriteHeader(http.StatusForbidden)
								_, _ = rw.Write([]byte(`{"code":403,"message":"forbidden"}`))
								return true
							}
							return false
						},
					})

					r := loginWithConfig(t, w, &browser{form: func(f url.Values) {
						inPreview.Store(false)
						f.Set("ttl", "7")
					}}, Choice{For: ForMe, Days: 7}, nil)

					if r.err != nil {
						t.Fatalf("login failed after 403 on preview: %v", r.err)
					}
					if !r.res.RoleKept || r.res.RoleExpiresAt.Sub(r.res.KeyExpiresAt) < 20*24*time.Hour {
						t.Fatalf("expected existing 30d role to be kept after login, got %+v", r.res)
					}
					if got := deniedCalls.Load(); got != 1 {
						t.Errorf("expected 1 403 preview call (break audience loop, no retries), got %d", got)
					}

					planMatch := regexp.MustCompile(`(?s)<div class="plan".*?</div>`).FindString(r.b.consent)
					if planMatch == "" {
						t.Fatalf("consent page has no plan block")
					}
					planText := visibleText(planMatch)
					keyDate := day(r.res.KeyExpiresAt)
					if !strings.Contains(planText, tc.wantKey+keyDate) {
						t.Errorf("consent preview lacks key expiry %q:\n%s", tc.wantKey+keyDate, planText)
					}
					if !strings.Contains(planText, tc.wantNeutral) {
						t.Errorf("consent preview lacks neutral role wording %q:\n%s", tc.wantNeutral, planText)
					}
					if strings.Contains(planText, tc.forbidRole) || strings.Contains(r.b.consent, "role-default") {
						t.Errorf("consent preview must not claim role ends with key on 403:\n%s", planText)
					}
				})
			}
		})
	}
}

func TestLogin_RolePreviewTimeout_ShortBudgetHonestNeutralTextAndLoginSucceeds(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	for _, tc := range []struct {
		lang        string
		wantKey     string
		wantNeutral string
		forbidRole  string
	}{
		{
			lang:        i18n.RU,
			wantKey:     "Новый ключ — до ",
			wantNeutral: "не короче срока ключа; более длительную этот вход не сократит",
			forbidRole:  "общая роль «" + auth.LoginRoleDisplayName + "» — до ",
		},
		{
			lang:        i18n.EN,
			wantKey:     "New key — until ",
			wantNeutral: "at least for the key term; a longer one will not be shortened",
			forbidRole:  "shared role “" + auth.LoginRoleDisplayName + "” — until ",
		},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			i18n.SetLang(tc.lang)
			var inPreview atomic.Bool
			inPreview.Store(true)
			var previewCalls atomic.Int32
			var canceled atomic.Bool
			unblock := make(chan struct{})
			t.Cleanup(func() { close(unblock) })

			w := newWorld(t, loginworld.Variant{
				PermExpiresIn: 30 * 24 * time.Hour,
				BeforeAdmin: func(rw http.ResponseWriter, r *http.Request) bool {
					if inPreview.Load() && r.Method == http.MethodGet &&
						(r.URL.Path == "/api/v2/serviceAccounts" || r.URL.Path == "/api/v3/permissions") {
						previewCalls.Add(1)
						select {
						case <-r.Context().Done():
							canceled.Store(true)
						case <-unblock:
						}
						return true
					}
					return false
				},
			})

			r := loginWithConfig(t, w, &browser{form: func(f url.Values) {
				inPreview.Store(false)
				f.Set("ttl", "7")
			}}, Choice{For: ForMe, Days: 7}, func(cfg *Config) {
				cfg.PreviewRoleTimeout = 80 * time.Millisecond
			})

			if r.err != nil {
				t.Fatalf("login failed after preview timeout: %v", r.err)
			}
			if !canceled.Load() {
				t.Fatalf("expected hanging IAM preview request to be canceled by PreviewRoleTimeout")
			}
			if got := previewCalls.Load(); got != 1 {
				t.Errorf("expected immediate exit after 1 timed-out preview request (no retries, no second audience), got %d", got)
			}
			if !r.res.RoleKept || r.res.RoleExpiresAt.Sub(r.res.KeyExpiresAt) < 20*24*time.Hour {
				t.Fatalf("expected existing 30d role to be kept after login, got %+v", r.res)
			}

			planMatch := regexp.MustCompile(`(?s)<div class="plan".*?</div>`).FindString(r.b.consent)
			if planMatch == "" {
				t.Fatalf("consent page has no plan block")
			}
			planText := visibleText(planMatch)
			keyDate := day(r.res.KeyExpiresAt)
			if !strings.Contains(planText, tc.wantKey+keyDate) {
				t.Errorf("consent preview lacks key expiry %q:\n%s", tc.wantKey+keyDate, planText)
			}
			if !strings.Contains(planText, tc.wantNeutral) {
				t.Errorf("consent preview lacks neutral role wording %q:\n%s", tc.wantNeutral, planText)
			}
			if strings.Contains(planText, tc.forbidRole) || strings.Contains(r.b.consent, "role-default") {
				t.Errorf("consent preview must not claim role ends with key on timeout:\n%s", planText)
			}
		})
	}
}

func TestLogin_RolePreview503_NoRetryAndHonestNeutralText(t *testing.T) {
	prevLang := i18n.Lang()
	i18n.SetLang(i18n.EN)
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	var inPreview atomic.Bool
	inPreview.Store(true)
	var previewCalls atomic.Int32

	w := newWorld(t, loginworld.Variant{
		PermExpiresIn: 30 * 24 * time.Hour,
		BeforeAdmin: func(rw http.ResponseWriter, r *http.Request) bool {
			if inPreview.Load() && r.Method == http.MethodGet &&
				(r.URL.Path == "/api/v2/serviceAccounts" || r.URL.Path == "/api/v3/permissions") {
				previewCalls.Add(1)
				rw.Header().Set("Content-Type", "application/json")
				rw.WriteHeader(http.StatusServiceUnavailable)
				_, _ = rw.Write([]byte(`{"code":503,"message":"unavailable"}`))
				return true
			}
			return false
		},
	})

	r := loginWithConfig(t, w, &browser{form: func(f url.Values) {
		inPreview.Store(false)
		f.Set("ttl", "7")
	}}, Choice{For: ForMe, Days: 7}, nil)

	if r.err != nil {
		t.Fatalf("login failed after 503 on preview: %v", r.err)
	}
	if got := previewCalls.Load(); got != 1 {
		t.Errorf("expected exactly 1 preview call (httpretry.Once, no retries on 503), got %d", got)
	}
	planText := visibleText(regexp.MustCompile(`(?s)<div class="plan".*?</div>`).FindString(r.b.consent))
	if !strings.Contains(planText, "at least for the key term; a longer one will not be shortened") {
		t.Errorf("consent preview lacks neutral wording on 503:\n%s", planText)
	}
	if strings.Contains(r.b.consent, "role-default") {
		t.Errorf("consent preview must not emit role-default when all preview calls failed")
	}
}

func TestLogin_RolePreview_UnparseableDateAndOverCapProjects(t *testing.T) {
	prevLang := i18n.Lang()
	i18n.SetLang(i18n.RU)
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	t.Run("unparseable expiresAt stays unknown", func(t *testing.T) {
		var inPreview atomic.Bool
		inPreview.Store(true)
		w := newWorld(t, loginworld.Variant{
			PermExpiresIn: 30 * 24 * time.Hour,
			BeforeAdmin: func(rw http.ResponseWriter, r *http.Request) bool {
				if inPreview.Load() && r.Method == http.MethodGet && r.URL.Path == "/api/v3/permissions" {
					rw.Header().Set("Content-Type", "application/json")
					rw.WriteHeader(http.StatusOK)
					_, _ = rw.Write([]byte(`{"permissions":[{"id":"perm-1","roleName":"` + auth.LoginRoleName + `","expiresAt":"not-a-date","enabled":true}]}`))
					return true
				}
				return false
			},
		})
		r := loginWithConfig(t, w, &browser{form: func(f url.Values) {
			inPreview.Store(false)
			f.Set("ttl", "7")
		}}, Choice{For: ForMe, Days: 7}, nil)
		if r.err != nil {
			t.Fatalf("login failed on unparseable preview expiry: %v", r.err)
		}
		// ForMe has unparseable date (unknown), ForAgent has no account (confirmed):
		// mixed mode defaults to .role-unknown and only reveals .role-default for ForAgent.
		if !strings.Contains(r.b.consent, `<span class="role-unknown">`) {
			t.Errorf("expected default role-unknown span for unparseable date")
		}
		if !strings.Contains(r.b.consent, `#a-agent:checked ~ .cbody:has(#p0:checked) .role-default { display: inline; }`) {
			t.Errorf("expected confirmed ForAgent to still show role-default")
		}
		if strings.Contains(r.b.consent, `#a-me:checked ~ .cbody:has(#p0:checked) .role-default`) {
			t.Errorf("unparseable ForMe must not activate role-default")
		}
	})

	t.Run("projects beyond maxPreviewRoleProjects default to neutral text", func(t *testing.T) {
		now := time.Date(2026, 11, 10, 8, 40, 0, 0, time.Local)
		projects := make([]project, maxPreviewRoleProjects+2)
		for i := range projects {
			p := project{
				ID: fmt.Sprintf("prj-%02d", i), Name: fmt.Sprintf("proj-%02d", i),
				Customer: "c1", CustomerName: "Org", Allowed: true,
			}
			if i < maxPreviewRoleProjects {
				p.ExistingRoles = map[Audience]existingRole{
					ForMe:    {Checked: true},
					ForAgent: {Checked: true},
				}
			}
			projects[i] = p
		}
		html := renderPage(t, consentPage(&session{cfg: Config{Now: func() time.Time { return now }}, projects: projects}))
		if !strings.Contains(html, `<span class="role-unknown">`) {
			t.Errorf("expected default role-unknown span when projects exceed preview cap")
		}
		if !strings.Contains(html, `#a-me:checked ~ .cbody:has(#p0:checked) .role-default { display: inline; }`) {
			t.Errorf("expected checked project p0 to show confirmed role-default")
		}
		if strings.Contains(html, fmt.Sprintf("#p%d:checked) .role-default", maxPreviewRoleProjects)) {
			t.Errorf("project beyond maxPreviewRoleProjects must stay on neutral role-unknown")
		}
	})
}
