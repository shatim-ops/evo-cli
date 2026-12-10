// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package login

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/auth"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/iamadmin"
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
				// Seed an earlier 30d role (created 1h ago: strictly >7d and <30d)
				// so whole-second rounding never ties with the 30d key option.
				w := newWorld(t, loginworld.Variant{PermExpiresIn: 30*24*time.Hour - time.Hour})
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
	var opened atomic.Bool
	open := func(authURL string) error {
		opened.Store(true)
		return b.open(authURL)
	}
	var out bytes.Buffer
	r := run{b: b}
	st := &memStore{}
	cfg := worldConfig(w, &out, open)
	cfg.Tell = func(line string) { fmt.Fprintln(&out, line) }
	cfg.IntentDir = filepath.Join(t.TempDir(), "intents")
	if tweak != nil {
		tweak(&cfg)
	}
	res, err := Login(context.Background(), cfg, ch, st)
	r.saved, r.auds = st.saved, st.auds
	r.res, r.err, r.out = res, err, out.String()
	if opened.Load() {
		<-b.ended
	}
	return r
}

func TestLogin_RolePreview403_HonestNeutralTextAndLoginSucceeds(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	for _, tc := range []struct {
		lang          string
		wantKey       string
		wantNeutral   string
		forbidRole    string
		forbidPromise string
	}{
		{
			lang:          i18n.RU,
			wantKey:       "Новый ключ — до ",
			wantNeutral:   "срок пока неизвестен и будет проверен при выдаче доступа",
			forbidRole:    "общая роль «" + auth.LoginRoleDisplayName + "» — до ",
			forbidPromise: "не короче срока ключа",
		},
		{
			lang:          i18n.EN,
			wantKey:       "New key — until ",
			wantNeutral:   "term is unknown now and will be checked when granting access",
			forbidRole:    "shared role “" + auth.LoginRoleDisplayName + "” — until ",
			forbidPromise: "at least for the key term",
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
					if strings.Contains(planText, tc.forbidRole) || strings.Contains(planText, tc.forbidPromise) || strings.Contains(r.b.consent, "role-default") {
						t.Errorf("consent preview must not claim role ends with key or promise minimum term on 403:\n%s", planText)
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
		lang          string
		wantKey       string
		wantNeutral   string
		forbidRole    string
		forbidPromise string
	}{
		{
			lang:          i18n.RU,
			wantKey:       "Новый ключ — до ",
			wantNeutral:   "срок пока неизвестен и будет проверен при выдаче доступа",
			forbidRole:    "общая роль «" + auth.LoginRoleDisplayName + "» — до ",
			forbidPromise: "не короче срока ключа",
		},
		{
			lang:          i18n.EN,
			wantKey:       "New key — until ",
			wantNeutral:   "term is unknown now and will be checked when granting access",
			forbidRole:    "shared role “" + auth.LoginRoleDisplayName + "” — until ",
			forbidPromise: "at least for the key term",
		},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			i18n.SetLang(tc.lang)
			var inPreview atomic.Bool
			inPreview.Store(true)
			var previewCalls atomic.Int32
			canceled := make(chan struct{})
			var cancelOnce sync.Once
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
							cancelOnce.Do(func() { close(canceled) })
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
			select {
			case <-canceled:
			case <-time.After(2 * time.Second):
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
			if strings.Contains(planText, tc.forbidRole) || strings.Contains(planText, tc.forbidPromise) || strings.Contains(r.b.consent, "role-default") {
				t.Errorf("consent preview must not claim role ends with key or promise minimum term on timeout:\n%s", planText)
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
	if !strings.Contains(planText, "term is unknown now and will be checked when granting access") {
		t.Errorf("consent preview lacks neutral wording on 503:\n%s", planText)
	}
	if strings.Contains(planText, "at least for the key term") {
		t.Errorf("consent preview must not promise minimum key term on 503:\n%s", planText)
	}
	if strings.Contains(r.b.consent, "role-default") {
		t.Errorf("consent preview must not emit role-default when all preview calls failed")
	}
}

func TestLogin_RolePreview_UnparseableDateAndOverCapProjects(t *testing.T) {
	prevLang := i18n.Lang()
	i18n.SetLang(i18n.RU)
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	t.Run("unparseable expiresAt uses dedicated kept-unchanged wording", func(t *testing.T) {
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
		// ForMe has unparseable date (kept unchanged, not unchecked), ForAgent has no account (confirmed):
		// preview must NOT promise "не короче срока ключа"; ForMe gets dedicated .s-er-p0-me override
		// and hides .role-default, while ForAgent stays on .role-default.
		if strings.Contains(r.b.consent, `<span class="role-unknown">`) || strings.Contains(r.b.consent, "не короче срока ключа") {
			t.Errorf("unparseable existing role must not render unchecked minimum-term wording")
		}
		if !strings.Contains(r.b.consent, "прежний срок без изменений (дату окончания не удалось прочитать)") {
			t.Errorf("expected dedicated unparseable role wording in consent preview")
		}
		for _, days := range Terms {
			wantShow := fmt.Sprintf("#a-me:checked ~ #t-%d:checked ~ .cbody:has(#p0:checked) .s-er-p0-me { display: inline; }", days)
			wantHide := fmt.Sprintf("#a-me:checked ~ #t-%d:checked ~ .cbody:has(#p0:checked) .role-default { display: none; }", days)
			if !strings.Contains(r.b.consent, wantShow) || !strings.Contains(r.b.consent, wantHide) {
				t.Errorf("missing CSS override for unparseable ForMe at %dd", days)
			}
		}
		if strings.Contains(r.b.consent, "s-er-p0-agent") {
			t.Errorf("confirmed ForAgent without existing role must not get an existing-role override")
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

func TestLogin_UnparseableRoleExpiryRFC1123_NeverShortensExistingRole(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	const rfc1123Date = "Thu, 07 Jan 2027 00:00:00 GMT"

	for _, tc := range []struct {
		lang              string
		wantPreview       string
		forbidPreview     string
		wantStepUnchanged string
		forbidStepGranted string
		wantDoneUnknown   string
		wantDoneUnchanged string
		wantCLIUnknown    string
	}{
		{
			lang:              i18n.RU,
			wantPreview:       "прежний срок без изменений (дату окончания не удалось прочитать)",
			forbidPreview:     "не короче срока ключа",
			wantStepUnchanged: "существующая сохранена без изменений (срок не распознан)",
			forbidStepGranted: "роль… выдана",
			wantDoneUnknown:   "прежний срок сохранен (дату окончания не удалось прочитать)",
			wantDoneUnchanged: "этим входом не изменена",
			wantCLIUnknown:    "сохранена с прежним сроком — дату окончания не удалось прочитать",
		},
		{
			lang:              i18n.EN,
			wantPreview:       "existing term will be kept unchanged (expiry date could not be read)",
			forbidPreview:     "at least for the key term",
			wantStepUnchanged: "existing role kept unchanged (expiry date could not be read)",
			forbidStepGranted: "role… granted",
			wantDoneUnknown:   "previous term kept (expiry date could not be read)",
			wantDoneUnchanged: "unchanged by this sign-in",
			wantCLIUnknown:    "keeps its previous term — expiry date could not be read",
		},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			i18n.SetLang(tc.lang)
			var permReads atomic.Int32
			var permWrites atomic.Int32

			w := newWorld(t, loginworld.Variant{
				PermExpiresIn: 30 * 24 * time.Hour,
				BeforeAdmin: func(rw http.ResponseWriter, r *http.Request) bool {
					if r.URL.Path == "/api/v3/permissions" && r.Method == http.MethodGet {
						permReads.Add(1)
						rw.Header().Set("Content-Type", "application/json")
						rw.WriteHeader(http.StatusOK)
						_, _ = rw.Write([]byte(`{"permissions":[{"id":"perm-rfc1123","roleName":"` + auth.LoginRoleName + `","expiresAt":"` + rfc1123Date + `","enabled":true}]}`))
						return true
					}
					if strings.HasPrefix(r.URL.Path, "/api/v3/permissions") && (r.Method == http.MethodPut || r.Method == http.MethodPost) {
						permWrites.Add(1)
					}
					return false
				},
			})

			r := loginWithConfig(t, w, &browser{form: func(f url.Values) { f.Set("ttl", "7") }}, Choice{For: ForMe, Days: 7}, nil)
			if r.err != nil {
				t.Fatalf("login failed on RFC1123 expiresAt: %v", r.err)
			}
			if permReads.Load() < 2 {
				t.Fatalf("expected IAM permissions to be read in both preview and post-consent grant, got %d reads", permReads.Load())
			}
			if got := permWrites.Load(); got != 0 {
				t.Fatalf("unparseable existing role must never be overwritten (expected 0 PUT/POST writes), got %d; calls=%v", got, w.Calls())
			}
			for _, call := range w.Calls() {
				if call == "POST /api/v3/permissions" || strings.HasPrefix(call, "PUT /api/v3/permissions/") {
					t.Fatalf("unexpected permission write %q on RFC1123 expiresAt", call)
				}
			}
			if !r.res.RoleKept || r.res.RoleUnbounded || !r.res.RoleExpiresAt.IsZero() {
				t.Fatalf("unexpected result flags: kept=%v unbounded=%v expires=%v", r.res.RoleKept, r.res.RoleUnbounded, r.res.RoleExpiresAt)
			}

			planText := visibleText(regexp.MustCompile(`(?s)<div class="plan".*?</div>`).FindString(r.b.consent))
			if !strings.Contains(planText, tc.wantPreview) {
				t.Errorf("preview lacks honest unparseable role wording %q:\n%s", tc.wantPreview, planText)
			}
			if strings.Contains(planText, tc.forbidPreview) || strings.Contains(r.b.consent, `<span class="role-unknown">`) {
				t.Errorf("preview must not promise minimum key term %q on unparseable existing role:\n%s", tc.forbidPreview, planText)
			}
			if !strings.Contains(r.b.consent, `#a-me:checked ~ #t-7:checked ~ .cbody:has(#p0:checked) .s-er-p0-me { display: inline; }`) ||
				!strings.Contains(r.b.consent, `#a-me:checked ~ #t-7:checked ~ .cbody:has(#p0:checked) .role-default { display: none; }`) {
				t.Errorf("preview CSS missing unparseable override rules for ForMe 7d")
			}
			if strings.Contains(r.out, tc.forbidStepGranted) {
				t.Errorf("terminal step falsely claimed role was granted:\n%s", r.out)
			}
			if !strings.Contains(r.out, tc.wantStepUnchanged) {
				t.Errorf("terminal step lacks unchanged unknown-term wording %q:\n%s", tc.wantStepUnchanged, r.out)
			}

			doneText := visibleText(r.b.page)
			for _, want := range []string{tc.wantDoneUnknown, tc.wantDoneUnchanged} {
				if !strings.Contains(doneText, want) {
					t.Errorf("done page lacks %q:\n%s", want, doneText)
				}
			}
			if strings.Contains(doneText, "01.01.0001") {
				t.Errorf("done page rendered zero date:\n%s", doneText)
			}

			cliLine := TResultRoleForKey(r.res.Account, r.res.RoleExpiresAt, r.res.RoleUnbounded, r.res.KeyExpiresAt, r.res.RoleKept)
			if !strings.Contains(cliLine, tc.wantCLIUnknown) || strings.Contains(cliLine, "01.01.0001") {
				t.Errorf("unexpected CLI role summary line: %q", cliLine)
			}
		})
	}
}

func TestLogin_DisabledPermission_NotTreatedAsActiveOrUnbounded(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	for _, tc := range []struct {
		lang              string
		wantUnbounded     string
		wantDoneUnchanged string
		wantStepGranted   string
	}{
		{
			lang:              i18n.RU,
			wantUnbounded:     "бессрочно",
			wantDoneUnchanged: "этим входом не изменена",
			wantStepGranted:   "роль… выдана",
		},
		{
			lang:              i18n.EN,
			wantUnbounded:     "with no end date",
			wantDoneUnchanged: "unchanged by this sign-in",
			wantStepGranted:   "role… granted",
		},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			i18n.SetLang(tc.lang)
			var granted atomic.Bool

			w := newWorld(t, loginworld.Variant{
				AccountExists: true,
				BeforeAdmin: func(rw http.ResponseWriter, r *http.Request) bool {
					if r.URL.Path == "/api/v3/permissions" && r.Method == http.MethodGet && !granted.Load() {
						rw.Header().Set("Content-Type", "application/json")
						rw.WriteHeader(http.StatusOK)
						_, _ = rw.Write([]byte(`{"permissions":[{"id":"perm-disabled","roleName":"` + auth.LoginRoleName + `","expiresAt":"","enabled":false}]}`))
						return true
					}
					if r.URL.Path == "/api/v3/permissions" && r.Method == http.MethodPost {
						granted.Store(true)
					}
					return false
				},
			})

			r := loginWithConfig(t, w, &browser{form: func(f url.Values) { f.Set("ttl", "7") }}, Choice{For: ForMe, Days: 7}, nil)
			if r.err != nil {
				t.Fatalf("login failed with disabled permission: %v", r.err)
			}
			if r.res.RoleUnbounded || r.res.RoleKept || r.res.RoleExpiresAt.IsZero() {
				t.Fatalf("disabled permission must not produce unbounded/unchanged role: %+v", r.res)
			}
			if !granted.Load() {
				t.Fatalf("expected POST /api/v3/permissions to grant active role when only disabled binding exists; calls=%v", w.Calls())
			}
			if len(w.Permissions()) != 1 {
				t.Fatalf("expected 1 active permission created in cloud, got %d", len(w.Permissions()))
			}

			planText := visibleText(regexp.MustCompile(`(?s)<div class="plan".*?</div>`).FindString(r.b.consent))
			if strings.Contains(planText, tc.wantUnbounded) || strings.Contains(r.b.consent, "s-er-") {
				t.Errorf("preview falsely treated disabled permission as active unbounded role:\n%s", planText)
			}
			if !strings.Contains(r.out, tc.wantStepGranted) {
				t.Errorf("expected granted step in terminal output:\n%s", r.out)
			}
			doneText := visibleText(r.b.page)
			if strings.Contains(doneText, tc.wantUnbounded) || strings.Contains(doneText, tc.wantDoneUnchanged) {
				t.Errorf("done page falsely reported disabled permission as unbounded/unchanged:\n%s", doneText)
			}
		})
	}
}

func TestLogin_TextsConsistentBeforeAndAfterConsent_RUAndEN(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	for _, tc := range []struct {
		lang                 string
		wantAgentKeyWarn     string
		forbidAgentRoleClaim string
		wantStepKeptPrefix   string
		forbidStepGranted    string
		wantUnbounded        string
		forbidAccountExpire  string
		wantAccountUnbounded string
	}{
		{
			lang:                 i18n.RU,
			wantAgentKeyWarn:     "Ключ будет действовать до ",
			forbidAgentRoleClaim: "Роль выдается со сроком до",
			wantStepKeptPrefix:   "роль… существующая сохранена без изменений",
			forbidStepGranted:    "роль… выдана",
			wantUnbounded:        "бессрочно",
			forbidAccountExpire:  "роль истечет в свой срок",
			wantAccountUnbounded: "продолжит действовать бессрочно",
		},
		{
			lang:                 i18n.EN,
			wantAgentKeyWarn:     "The key will be valid until ",
			forbidAgentRoleClaim: "The role is granted until",
			wantStepKeptPrefix:   "role… existing role kept unchanged",
			forbidStepGranted:    "role… granted",
			wantUnbounded:        "with no end date",
			forbidAccountExpire:  "expires at the end of its term",
			wantAccountUnbounded: "stays active with no end date",
		},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			i18n.SetLang(tc.lang)

			t.Run("agent pre-consent warning and unchanged unbounded role step", func(t *testing.T) {
				var makeUnbounded atomic.Bool
				w := newWorld(t, loginworld.Variant{
					BeforeAdmin: func(rw http.ResponseWriter, r *http.Request) bool {
						if makeUnbounded.Load() && r.Method == http.MethodGet && r.URL.Path == "/api/v3/permissions" {
							rw.Header().Set("Content-Type", "application/json")
							rw.WriteHeader(http.StatusOK)
							_, _ = rw.Write([]byte(`{"permissions":[{"id":"perm-agent-forever","roleName":"` + auth.LoginRoleName + `","expiresAt":"","enabled":true}]}`))
							return true
						}
						return false
					},
				})
				// First login creates evo-agent in the fake cloud.
				seed := loginWithConfig(t, w, &browser{form: func(f url.Values) {
					f.Set("audience", "agent")
					f.Set("ttl", "30")
				}}, Choice{For: ForAgent, Days: 30}, nil)
				if seed.err != nil {
					t.Fatalf("seed agent login failed: %v", seed.err)
				}
				// Second login sees an existing unbounded role on evo-agent.
				makeUnbounded.Store(true)
				r := loginWithConfig(t, w, &browser{form: func(f url.Values) {
					f.Set("audience", "agent")
					f.Set("ttl", "7")
				}}, Choice{For: ForAgent, Days: 7}, nil)
				if r.err != nil {
					t.Fatalf("agent login failed: %v", r.err)
				}
				if !r.res.RoleUnbounded || !r.res.RoleKept {
					t.Fatalf("expected unbounded kept role for agent, got %+v", r.res)
				}
				keyDate := day(r.res.KeyExpiresAt)
				if !strings.Contains(r.out, tc.wantAgentKeyWarn+keyDate) {
					t.Errorf("agent warning lacks honest key term %q:\n%s", tc.wantAgentKeyWarn+keyDate, r.out)
				}
				if strings.Contains(r.out, tc.forbidAgentRoleClaim) {
					t.Errorf("agent warning falsely claimed role ends with key:\n%s", r.out)
				}
				if strings.Contains(r.out, tc.forbidStepGranted) {
					t.Errorf("terminal step falsely claimed role was granted when unchanged:\n%s", r.out)
				}
				if !strings.Contains(r.out, tc.wantStepKeptPrefix) || !strings.Contains(r.out, tc.wantUnbounded) {
					t.Errorf("terminal step lacks unchanged unbounded role message:\n%s", r.out)
				}
				hints := tipText(r.b.consent)
				if strings.Contains(hints, tc.forbidAccountExpire) {
					t.Errorf("account tooltip contradicts unbounded role:\n%s", hints)
				}
				if !strings.Contains(hints, tc.wantAccountUnbounded) {
					t.Errorf("account tooltip lacks unbounded wording %q:\n%s", tc.wantAccountUnbounded, hints)
				}
			})

			t.Run("me unchanged 30d role step and unbounded consent tooltip", func(t *testing.T) {
				w := newWorld(t, loginworld.Variant{PermExpiresIn: 30 * 24 * time.Hour})
				r := login(t, w, &browser{form: func(f url.Values) { f.Set("ttl", "7") }}, Choice{For: ForMe, Days: 7}, nil, nil)
				if r.err != nil {
					t.Fatalf("me login failed: %v", r.err)
				}
				if strings.Contains(r.out, tc.forbidStepGranted) {
					t.Errorf("me terminal step falsely claimed role was granted:\n%s", r.out)
				}
				roleDate := day(r.res.RoleExpiresAt)
				if !strings.Contains(r.out, tc.wantStepKeptPrefix) || !strings.Contains(r.out, roleDate) {
					t.Errorf("me terminal step lacks unchanged role message with date %s:\n%s", roleDate, r.out)
				}

				wForever := newWorld(t, loginworld.Variant{Perm: loginworld.PermForever})
				rForever := login(t, wForever, &browser{form: func(f url.Values) { f.Set("ttl", "7") }}, Choice{For: ForMe, Days: 7}, nil, nil)
				if rForever.err != nil {
					t.Fatalf("unbounded login failed: %v", rForever.err)
				}
				hints := tipText(rForever.b.consent)
				if strings.Contains(hints, tc.forbidAccountExpire) {
					t.Errorf("unbounded consent tooltip contradicts unbounded role:\n%s", hints)
				}
				if !strings.Contains(hints, tc.wantAccountUnbounded) {
					t.Errorf("unbounded consent tooltip lacks %q:\n%s", tc.wantAccountUnbounded, hints)
				}
				if !strings.Contains(rForever.b.consent, "#a-me:checked ~ .cbody:has(#p0:checked) .h-account-alt { display: inline; }") {
					t.Errorf("unbounded consent CSS missing tooltip switch rule")
				}
			})
		})
	}
}

func TestLogin_RoleUnchangedMatchesIAMWriteFact_ClockSkewAndShortMargin(t *testing.T) {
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

			t.Run("client clock +2m ahead on first role creation reports RoleKept=false everywhere", func(t *testing.T) {
				fixedNow := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
				w := newWorld(t, loginworld.Variant{Now: func() time.Time { return fixedNow }})
				r := loginWithConfig(t, w, &browser{form: func(f url.Values) { f.Set("ttl", "7") }}, Choice{For: ForMe, Days: 7}, func(cfg *Config) {
					cfg.Now = func() time.Time { return fixedNow.Add(2 * time.Minute) }
				})
				if r.err != nil {
					t.Fatalf("login failed: %v", r.err)
				}
				sawPost := false
				for _, call := range w.Calls() {
					if call == "POST /api/v3/permissions" {
						sawPost = true
					}
				}
				if !sawPost {
					t.Fatalf("expected POST /api/v3/permissions on first login, calls=%v", w.Calls())
				}
				if r.res.RoleExpiresAt.Sub(r.res.KeyExpiresAt) <= time.Minute {
					t.Fatalf("test setup error: expected clock skew > 1m between role (%s) and key (%s)", r.res.RoleExpiresAt, r.res.KeyExpiresAt)
				}
				if r.res.RoleKept {
					t.Fatalf("first role creation must have RoleKept=false even with +2m clock skew")
				}
				if !strings.Contains(r.out, tc.wantStepGranted) || strings.Contains(r.out, tc.wantStepUnchanged) {
					t.Errorf("terminal step mismatch on created role:\n%s", r.out)
				}
				if doneText := visibleText(r.b.page); strings.Contains(doneText, tc.wantUnchanged) {
					t.Errorf("done page falsely claimed newly created role was unchanged:\n%s", doneText)
				}
				if cliLine := TResultRoleForKey(r.res.Account, r.res.RoleExpiresAt, r.res.RoleUnbounded, r.res.KeyExpiresAt, r.res.RoleKept); strings.Contains(cliLine, tc.wantUnchanged) {
					t.Errorf("CLI summary falsely claimed newly created role was unchanged: %q", cliLine)
				}
			})

			t.Run("existing role 30s longer than key has 0 writes and reports RoleKept=true everywhere", func(t *testing.T) {
				fixedNow := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
				w := newWorld(t, loginworld.Variant{
					PermExpiresIn: 7*24*time.Hour + 30*time.Second,
					Now:           func() time.Time { return fixedNow },
				})
				r := loginWithConfig(t, w, &browser{form: func(f url.Values) { f.Set("ttl", "7") }}, Choice{For: ForMe, Days: 7}, func(cfg *Config) {
					cfg.Now = func() time.Time { return fixedNow }
				})
				if r.err != nil {
					t.Fatalf("login failed: %v", r.err)
				}
				for _, call := range w.Calls() {
					if call == "POST /api/v3/permissions" || strings.HasPrefix(call, "PUT /api/v3/permissions/") {
						t.Fatalf("expected 0 role writes when existing role is 30s longer than key, saw %q", call)
					}
				}
				if !r.res.RoleKept {
					t.Fatalf("expected RoleKept=true when 0 role writes were sent to IAM")
				}
				if strings.Contains(r.out, tc.wantStepGranted) || !strings.Contains(r.out, tc.wantStepUnchanged) {
					t.Errorf("terminal step mismatch on unchanged role:\n%s", r.out)
				}
				if doneText := visibleText(r.b.page); !strings.Contains(doneText, tc.wantUnchanged) {
					t.Errorf("done page lacks unchanged wording %q:\n%s", tc.wantUnchanged, doneText)
				}
				if cliLine := TResultRoleForKey(r.res.Account, r.res.RoleExpiresAt, r.res.RoleUnbounded, r.res.KeyExpiresAt, r.res.RoleKept); !strings.Contains(cliLine, tc.wantUnchanged) {
					t.Errorf("CLI summary lacks unchanged wording %q: %q", tc.wantUnchanged, cliLine)
				}
			})
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRolePreview_DefaultBudgetIsShort(t *testing.T) {
	if defaultPreviewRoleTimeout <= 0 || defaultPreviewRoleTimeout > 5*time.Second {
		t.Fatalf("defaultPreviewRoleTimeout = %v, want (0, 5s]", defaultPreviewRoleTimeout)
	}
	if def := Default(nil, nil).PreviewRoleTimeout; def != defaultPreviewRoleTimeout {
		t.Fatalf("Default().PreviewRoleTimeout = %v, want %v", def, defaultPreviewRoleTimeout)
	}

	var seen bool
	var remaining time.Duration
	oldBase := httpretry.DefaultBase
	httpretry.DefaultBase = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if deadline, ok := r.Context().Deadline(); ok && !seen {
			seen = true
			remaining = time.Until(deadline)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"serviceAccounts":[]}`)),
			Request:    r,
		}, nil
	})
	t.Cleanup(func() { httpretry.DefaultBase = oldBase })

	s := &session{
		cfg:      Config{Now: time.Now}, // PreviewRoleTimeout intentionally zero
		admin:    iamadmin.New(humanToken("tok"), "http://127.0.0.1:1"),
		projects: []project{{ID: "prj-00", Name: "proj-00", Allowed: true}},
	}
	s.readExistingRoles(context.Background())

	if !seen {
		t.Fatal("readExistingRoles with zero PreviewRoleTimeout set no request deadline")
	}
	if remaining <= 0 || remaining > 5*time.Second {
		t.Fatalf("default preview deadline remaining = %v, want (0, 5s]", remaining)
	}
}

func TestRolePreview_CapsIAMLookupsAt20ProjectsThroughReadExistingRoles(t *testing.T) {
	prevLang := i18n.Lang()
	i18n.SetLang(i18n.RU)
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	var mu sync.Mutex
	var queriedOrder []string
	queriedSet := map[string]bool{}
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/api/v2/serviceAccounts" {
			pid := r.URL.Query().Get("target.projectId")
			mu.Lock()
			if !queriedSet[pid] {
				queriedSet[pid] = true
				queriedOrder = append(queriedOrder, pid)
			}
			mu.Unlock()
			rw.Header().Set("Content-Type", "application/json")
			_, _ = rw.Write([]byte(`{"serviceAccounts":[]}`))
			return
		}
		rw.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)

	const totalProjects = 24
	projects := make([]project, totalProjects)
	for i := range projects {
		projects[i] = project{
			ID:           fmt.Sprintf("prj-%02d", i),
			Name:         fmt.Sprintf("proj-%02d", i),
			Customer:     "c1",
			CustomerName: "Org",
			Allowed:      true,
		}
	}

	s := &session{
		cfg:      Config{Now: time.Now, PreviewRoleTimeout: 5 * time.Second},
		choice:   Choice{Preselect: "prj-22"},
		admin:    iamadmin.New(humanToken("tok"), srv.URL),
		projects: projects,
	}
	s.readExistingRoles(context.Background())

	if len(queriedOrder) != maxPreviewRoleProjects || len(queriedOrder) > 20 {
		t.Fatalf("readExistingRoles queried %d projects at IAM, want exactly %d (<= 20); queried=%v", len(queriedOrder), maxPreviewRoleProjects, queriedOrder)
	}
	if queriedOrder[0] != "prj-22" {
		t.Fatalf("expected preselected project prj-22 to be checked first, got %q", queriedOrder[0])
	}
	if !s.projects[22].ExistingRoles[ForMe].Checked || !s.projects[22].ExistingRoles[ForAgent].Checked {
		t.Fatalf("expected preselected project prj-22 to be marked Checked=true, got %+v", s.projects[22].ExistingRoles)
	}
	for _, skippedIdx := range []int{19, 20, 21, 23} {
		pid := projects[skippedIdx].ID
		if queriedSet[pid] {
			t.Errorf("project %s beyond the 20-project cap must not be queried at IAM", pid)
		}
		if s.projects[skippedIdx].ExistingRoles[ForMe].Checked {
			t.Errorf("project %s beyond cap must stay Checked=false", pid)
		}
	}

	html := renderPage(t, consentPage(s))
	if !strings.Contains(html, `<span class="role-unknown">`) {
		t.Errorf("expected neutral role-unknown fallback when 24 projects exceed the 20-project preview cap")
	}
	if !strings.Contains(html, `#a-me:checked ~ .cbody:has(#p22:checked) .role-default { display: inline; }`) {
		t.Errorf("expected preselected project p22 to have confirmed role-default CSS rule")
	}
	if strings.Contains(html, `#p23:checked) .role-default`) {
		t.Errorf("project p23 beyond cap must not activate role-default")
	}
}

func TestLogin_ShortMargin30s_MidnightCrossingAndSameDayWording(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	for _, tc := range []struct {
		lang             string
		wantPreviewNoCut string
		wantLonger       string
		wantSameDayDone  string
		wantSameDayCLI   string
	}{
		{
			lang:             i18n.RU,
			wantPreviewNoCut: "этот вход ее не сократит",
			wantLonger:       "длиннее нового ключа",
			wantSameDayDone:  "общая роль аккаунта — этим входом не изменена",
			wantSameDayCLI:   "общая роль аккаунта evo — этим входом не изменена",
		},
		{
			lang:             i18n.EN,
			wantPreviewNoCut: "this sign-in will not shorten it",
			wantLonger:       "longer than the new key",
			wantSameDayDone:  "shared role of the account — unchanged by this sign-in",
			wantSameDayCLI:   "shared role of account evo — unchanged by this sign-in",
		},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			i18n.SetLang(tc.lang)

			t.Run("30s gap across midnight: preview and done both show next day", func(t *testing.T) {
				fixedNow := time.Date(2026, 12, 7, 23, 59, 45, 0, time.Local)
				w := newWorld(t, loginworld.Variant{
					PermExpiresIn: 7*24*time.Hour + 30*time.Second,
					Now:           func() time.Time { return fixedNow },
				})
				r := loginWithConfig(t, w, &browser{form: func(f url.Values) { f.Set("ttl", "7") }}, Choice{For: ForMe, Days: 7}, func(cfg *Config) {
					cfg.Now = func() time.Time { return fixedNow }
				})
				if r.err != nil {
					t.Fatalf("login failed: %v", r.err)
				}
				for _, call := range w.Calls() {
					if call == "POST /api/v3/permissions" || strings.HasPrefix(call, "PUT /api/v3/permissions/") {
						t.Fatalf("expected 0 role writes across midnight +30s gap, saw %q", call)
					}
				}
				if !r.res.RoleKept {
					t.Fatalf("expected RoleKept=true, got %+v", r.res)
				}
				if gotKey, gotRole := day(r.res.KeyExpiresAt), day(r.res.RoleExpiresAt); gotKey != "14.12.2026" || gotRole != "15.12.2026" {
					t.Fatalf("expected key=14.12.2026 role=15.12.2026, got key=%s role=%s", gotKey, gotRole)
				}

				// Preview must strictly match role() (no 1-minute margin) and show 15.12.2026.
				planText := visibleText(regexp.MustCompile(`(?s)<div class="plan".*?</div>`).FindString(r.b.consent))
				if !strings.Contains(planText, "15.12.2026") || !strings.Contains(planText, tc.wantPreviewNoCut) {
					t.Errorf("consent preview must show actual kept role date 15.12.2026:\n%s", planText)
				}
				wantShow := "#a-me:checked ~ #t-7:checked ~ .cbody:has(#p0:checked) .s-er-p0-me { display: inline; }"
				wantHide := "#a-me:checked ~ #t-7:checked ~ .cbody:has(#p0:checked) .role-default { display: none; }"
				if !strings.Contains(r.b.consent, wantShow) || !strings.Contains(r.b.consent, wantHide) {
					t.Errorf("consent preview CSS missing midnight override rules for 7d")
				}

				// Done page and CLI both show 15.12.2026 and "longer than the new key".
				doneText := visibleText(r.b.page)
				for _, want := range []string{"14.12.2026", "15.12.2026", tc.wantLonger} {
					if !strings.Contains(doneText, want) {
						t.Errorf("done page lacks %q:\n%s", want, doneText)
					}
				}
				cliLine := TResultRoleForKey(r.res.Account, r.res.RoleExpiresAt, r.res.RoleUnbounded, r.res.KeyExpiresAt, r.res.RoleKept)
				if !strings.Contains(cliLine, "15.12.2026") || !strings.Contains(cliLine, tc.wantLonger) {
					t.Errorf("CLI summary lacks 15.12.2026 or %q: %q", tc.wantLonger, cliLine)
				}
			})

			t.Run("30s gap on same calendar day: omits contradictory longer-than-key wording", func(t *testing.T) {
				fixedNow := time.Date(2026, 12, 7, 12, 0, 0, 0, time.Local)
				w := newWorld(t, loginworld.Variant{
					PermExpiresIn: 7*24*time.Hour + 30*time.Second,
					Now:           func() time.Time { return fixedNow },
				})
				r := loginWithConfig(t, w, &browser{form: func(f url.Values) { f.Set("ttl", "7") }}, Choice{For: ForMe, Days: 7}, func(cfg *Config) {
					cfg.Now = func() time.Time { return fixedNow }
				})
				if r.err != nil {
					t.Fatalf("login failed: %v", r.err)
				}
				for _, call := range w.Calls() {
					if call == "POST /api/v3/permissions" || strings.HasPrefix(call, "PUT /api/v3/permissions/") {
						t.Fatalf("expected 0 role writes for same-day +30s gap, saw %q", call)
					}
				}
				if !r.res.RoleKept {
					t.Fatalf("expected RoleKept=true, got %+v", r.res)
				}
				if gotKey, gotRole := day(r.res.KeyExpiresAt), day(r.res.RoleExpiresAt); gotKey != "14.12.2026" || gotRole != "14.12.2026" {
					t.Fatalf("expected both dates 14.12.2026, got key=%s role=%s", gotKey, gotRole)
				}

				doneText := visibleText(r.b.page)
				if !strings.Contains(doneText, tc.wantSameDayDone) {
					t.Errorf("done page lacks same-day unchanged wording %q:\n%s", tc.wantSameDayDone, doneText)
				}
				if strings.Contains(doneText, tc.wantLonger) {
					t.Errorf("done page must not say %q when key and role share calendar date 14.12.2026:\n%s", tc.wantLonger, doneText)
				}

				cliLine := TResultRoleForKey(r.res.Account, r.res.RoleExpiresAt, r.res.RoleUnbounded, r.res.KeyExpiresAt, r.res.RoleKept)
				if !strings.Contains(cliLine, tc.wantSameDayCLI) {
					t.Errorf("CLI summary lacks same-day unchanged wording %q: %q", tc.wantSameDayCLI, cliLine)
				}
				if strings.Contains(cliLine, tc.wantLonger) {
					t.Errorf("CLI summary must not say %q when key and role share calendar date 14.12.2026: %q", tc.wantLonger, cliLine)
				}
			})
		})
	}
}

func TestLogin_HelpAndRoleHint_IncludeUnparseableExpiry(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	for _, tc := range []struct {
		lang          string
		wantLong      []string
		forbidLong    string
		wantRoleNote  []string
		forbidNote    string
		wantAgentWarn []string
		forbidWarn    string
		wantPlanRow   string
	}{
		{
			lang: i18n.RU,
			wantLong: []string{
				"на дольше, бессрочно или ее срок не удалось прочитать",
				"прежнее назначение сохраняется без изменений",
			},
			forbidLong: "на дольше или бессрочно",
			wantRoleNote: []string{
				"на дольше, бессрочно или ее срок не удалось прочитать",
				"прежнее назначение останется без изменений",
			},
			forbidNote: "на дольше или бессрочно",
			wantAgentWarn: []string{
				"более длительная или бессрочная роль либо активное назначение с неразбираемым сроком действия",
			},
			forbidWarn:  "более длительная или бессрочная роль —",
			wantPlanRow: "прежний срок без изменений (дату окончания не удалось прочитать)",
		},
		{
			lang: i18n.EN,
			wantLong: []string{
				"for longer, with no end date, or with an expiry date that could not be read",
				"the existing assignment stays unchanged",
			},
			forbidLong: "a longer or unbounded role",
			wantRoleNote: []string{
				"for longer, with no end date, or with an expiry date that could not be read",
				"the existing assignment stays unchanged",
			},
			forbidNote: "for longer or with no end date",
			wantAgentWarn: []string{
				"a longer role, a role with no end date, or an active assignment whose expiry date could not be read",
			},
			forbidWarn:  "a longer or unbounded role",
			wantPlanRow: "existing term will be kept unchanged (expiry date could not be read)",
		},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			i18n.SetLang(tc.lang)

			longText := strings.Join(strings.Fields(TLoginLong()), " ")
			for _, want := range tc.wantLong {
				if !strings.Contains(longText, want) {
					t.Errorf("TLoginLong() lacks %q:\n%s", want, longText)
				}
			}
			if strings.Contains(longText, tc.forbidLong) {
				t.Errorf("TLoginLong() still contains outdated two-case wording %q:\n%s", tc.forbidLong, longText)
			}

			note := tRoleNote()
			for _, want := range tc.wantRoleNote {
				if !strings.Contains(note, want) {
					t.Errorf("tRoleNote() lacks %q:\n%s", want, note)
				}
			}
			if strings.Contains(note, tc.forbidNote) {
				t.Errorf("tRoleNote() still contains outdated two-case wording %q:\n%s", tc.forbidNote, note)
			}

			warn := tAgentWarnLine("17.11.2026")
			for _, want := range tc.wantAgentWarn {
				if !strings.Contains(warn, want) {
					t.Errorf("tAgentWarnLine() lacks %q:\n%s", want, warn)
				}
			}
			if strings.Contains(warn, tc.forbidWarn) {
				t.Errorf("tAgentWarnLine() still contains outdated two-case wording %q:\n%s", tc.forbidWarn, warn)
			}

			// Verify rendered consent page with unparseable role expiry keeps #h-role
			// consistent with the plan row.
			now := time.Date(2026, 11, 10, 8, 40, 0, 0, time.Local)
			s := &session{
				cfg:    Config{Now: func() time.Time { return now }},
				choice: Choice{For: ForMe, Days: 7},
				projects: []project{{
					ID: "prj-1", Name: "alpha", Customer: "c1", CustomerName: "Org", Allowed: true,
					ExistingRoles: map[Audience]existingRole{
						ForMe:    {Checked: true, Unparseable: true},
						ForAgent: {Checked: true},
					},
				}},
			}
			html := renderPage(t, consentPage(s))
			planText := visibleText(regexp.MustCompile(`(?s)<div class="plan".*?</div>`).FindString(html))
			if !strings.Contains(planText, tc.wantPlanRow) {
				t.Errorf("consent plan lacks %q:\n%s", tc.wantPlanRow, planText)
			}
			roleTipMatch := regexp.MustCompile(`(?s)<span class="tip"[^>]*id="h-role"[^>]*>(.*?)</span>`).FindStringSubmatch(html)
			if roleTipMatch == nil {
				t.Fatalf("consent page missing #h-role tooltip")
			}
			roleTip := flatText(roleTipMatch[1])
			for _, want := range tc.wantRoleNote {
				if !strings.Contains(roleTip, want) {
					t.Errorf("#h-role tooltip lacks %q:\n%s", want, roleTip)
				}
			}
			if strings.Contains(roleTip, tc.forbidNote) {
				t.Errorf("#h-role tooltip still contains outdated wording %q:\n%s", tc.forbidNote, roleTip)
			}
		})
	}
}

func TestLoginWithConfig_StartErrorBeforeBrowserDoesNotHang(t *testing.T) {
	w := newWorld(t, loginworld.Variant{})
	done := make(chan run, 1)
	go func() {
		done <- loginWithConfig(t, w, &browser{}, Choice{For: ForMe, Days: 7}, func(cfg *Config) {
			cfg.Ports = nil // fail at stepListen before opening the browser
		})
	}()
	select {
	case r := <-done:
		if r.err == nil {
			t.Fatal("expected start error with empty listen port list, got nil")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("loginWithConfig hung waiting for browser that never started")
	}
}

func TestLogin_UncheckedPreviewFollowedByShortUnparseableGrant_HonestWording(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	fixedNow := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	// Short RFC1123 expiry (1 day later, shorter than the 7d key) that IAM returns after consent.
	const shortRFC1123 = "Tue, 08 Dec 2026 12:00:00 GMT"

	for _, tc := range []struct {
		lang            string
		wantNeutral     string
		forbidPromise   string
		wantDoneUnknown string
	}{
		{
			lang:            i18n.RU,
			wantNeutral:     "срок пока неизвестен и будет проверен при выдаче доступа",
			forbidPromise:   "не короче срока ключа",
			wantDoneUnknown: "прежний срок сохранен (дату окончания не удалось прочитать)",
		},
		{
			lang:            i18n.EN,
			wantNeutral:     "term is unknown now and will be checked when granting access",
			forbidPromise:   "at least for the key term",
			wantDoneUnknown: "previous term kept (expiry date could not be read)",
		},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			i18n.SetLang(tc.lang)
			var inPreview atomic.Bool
			inPreview.Store(true)
			var permWrites atomic.Int32

			w := newWorld(t, loginworld.Variant{
				AccountExists: true,
				Now:           func() time.Time { return fixedNow },
				BeforeAdmin: func(rw http.ResponseWriter, r *http.Request) bool {
					if r.URL.Path == "/api/v3/permissions" && r.Method == http.MethodGet {
						rw.Header().Set("Content-Type", "application/json")
						if inPreview.Load() {
							rw.WriteHeader(http.StatusForbidden)
							_, _ = rw.Write([]byte(`{"code":403,"message":"forbidden"}`))
							return true
						}
						rw.WriteHeader(http.StatusOK)
						_, _ = rw.Write([]byte(`{"permissions":[{"id":"perm-short-rfc1123","roleName":"` + auth.LoginRoleName + `","primaryRoleId":"role-admin","expiresAt":"` + shortRFC1123 + `","enabled":true}]}`))
						return true
					}
					if strings.HasPrefix(r.URL.Path, "/api/v3/permissions") && (r.Method == http.MethodPut || r.Method == http.MethodPost) {
						permWrites.Add(1)
					}
					return false
				},
			})

			r := loginWithConfig(t, w, &browser{form: func(f url.Values) {
				inPreview.Store(false)
				f.Set("ttl", "7")
			}}, Choice{For: ForMe, Days: 7}, func(cfg *Config) {
				cfg.Now = func() time.Time { return fixedNow }
			})
			if r.err != nil {
				t.Fatalf("login failed: %v", r.err)
			}
			if permWrites.Load() != 0 {
				t.Fatalf("expected 0 permission writes on unparseable expiry, got %d", permWrites.Load())
			}
			if !r.res.RoleKept || r.res.RoleUnbounded || !r.res.RoleExpiresAt.IsZero() {
				t.Fatalf("unexpected result flags: %+v", r.res)
			}
			planText := visibleText(regexp.MustCompile(`(?s)<div class="plan".*?</div>`).FindString(r.b.consent))
			if !strings.Contains(planText, tc.wantNeutral) {
				t.Errorf("preview lacks honest unknown-term wording %q:\n%s", tc.wantNeutral, planText)
			}
			if strings.Contains(planText, tc.forbidPromise) {
				t.Errorf("preview falsely promised minimum key term %q:\n%s", tc.forbidPromise, planText)
			}
			doneText := visibleText(r.b.page)
			if !strings.Contains(doneText, tc.wantDoneUnknown) {
				t.Errorf("done page lacks unparseable kept wording %q:\n%s", tc.wantDoneUnknown, doneText)
			}
		})
	}
}

func TestLogin_SameRoleNameDifferentPrimaryRoleID_BothPermutations(t *testing.T) {
	prevLang := i18n.Lang()
	i18n.SetLang(i18n.RU)
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	fixedNow := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	shortExp := fixedNow.Add(24 * time.Hour).Format(time.RFC3339)
	longExpTime := fixedNow.Add(120 * 24 * time.Hour)
	longExp := longExpTime.Format(time.RFC3339)
	want7d := keyTermUntil(fixedNow, 7)

	t.Run("custom role longer vs product role shorter: extends only product permission in both orders", func(t *testing.T) {
		customPerm := map[string]any{
			"id": "perm-custom", "roleName": auth.LoginRoleName, "primaryRoleId": "role-custom",
			"expiresAt": longExp, "enabled": true,
		}
		productPerm := map[string]any{
			"id": "perm-product", "roleName": auth.LoginRoleName, "primaryRoleId": "role-admin",
			"expiresAt": shortExp, "enabled": true,
		}
		for name, order := range map[string][]map[string]any{
			"custom first then product": {customPerm, productPerm},
			"product first then custom": {productPerm, customPerm},
		} {
			t.Run(name, func(t *testing.T) {
				payload, err := json.Marshal(map[string]any{"permissions": order})
				if err != nil {
					t.Fatal(err)
				}
				var mu sync.Mutex
				var putIDs []string
				var putExpiry time.Time

				w := newWorld(t, loginworld.Variant{
					AccountExists: true,
					Now:           func() time.Time { return fixedNow },
					BeforeAdmin: func(rw http.ResponseWriter, r *http.Request) bool {
						if r.URL.Path == "/api/v3/permissions" && r.Method == http.MethodGet {
							rw.Header().Set("Content-Type", "application/json")
							rw.WriteHeader(http.StatusOK)
							_, _ = rw.Write(payload)
							return true
						}
						if strings.HasPrefix(r.URL.Path, "/api/v3/permissions/") && r.Method == http.MethodPut {
							id := strings.TrimPrefix(r.URL.Path, "/api/v3/permissions/")
							var body struct{ ExpiresAt time.Time }
							_ = json.NewDecoder(r.Body).Decode(&body)
							mu.Lock()
							putIDs = append(putIDs, id)
							putExpiry = body.ExpiresAt
							mu.Unlock()
							rw.Header().Set("Content-Type", "application/json")
							rw.WriteHeader(http.StatusOK)
							_, _ = rw.Write([]byte(`{"id":"` + id + `","roleName":"` + auth.LoginRoleName + `","primaryRoleId":"role-admin","expiresAt":"` + body.ExpiresAt.UTC().Format(time.RFC3339) + `"}`))
							return true
						}
						return false
					},
				})

				r := loginWithConfig(t, w, &browser{form: func(f url.Values) { f.Set("ttl", "7") }}, Choice{For: ForMe, Days: 7}, func(cfg *Config) {
					cfg.Now = func() time.Time { return fixedNow }
				})
				if r.err != nil {
					t.Fatalf("login failed: %v", r.err)
				}
				if r.res.RoleKept || r.res.RoleUnbounded {
					t.Fatalf("product role was shorter (1d < 7d), expected RoleKept=false RoleUnbounded=false, got %+v", r.res)
				}
				if !r.res.RoleExpiresAt.Equal(want7d) {
					t.Fatalf("RoleExpiresAt = %s, want %s (must not adopt custom role's 90d expiry)", r.res.RoleExpiresAt, want7d)
				}
				mu.Lock()
				gotIDs := append([]string(nil), putIDs...)
				gotExp := putExpiry
				mu.Unlock()
				if len(gotIDs) != 1 || gotIDs[0] != "perm-product" {
					t.Fatalf("PUT targets = %v, want [perm-product] (must never PUT custom role permission)", gotIDs)
				}
				if !gotExp.Equal(want7d) {
					t.Fatalf("PUT expiresAt = %s, want %s", gotExp, want7d)
				}
				if strings.Contains(r.b.consent, "s-er-p0-me") || strings.Contains(r.b.consent, day(longExpTime)) {
					t.Errorf("consent preview misattributed custom role's 120d expiry to product role")
				}
			})
		}
	})

	t.Run("custom role unbounded and no product role: creates product role by roleId", func(t *testing.T) {
		customOnly, _ := json.Marshal(map[string]any{"permissions": []map[string]any{{
			"id": "perm-custom-forever", "roleName": auth.LoginRoleName, "primaryRoleId": "role-custom",
			"expiresAt": "", "enabled": true,
		}}})
		var mu sync.Mutex
		var createdRoleID, createdRoleName string
		var sawPut bool

		w := newWorld(t, loginworld.Variant{
			AccountExists: true,
			RoleCollision: true,
			Now:           func() time.Time { return fixedNow },
			BeforeAdmin: func(rw http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path == "/api/v3/permissions" && r.Method == http.MethodGet {
					rw.Header().Set("Content-Type", "application/json")
					rw.WriteHeader(http.StatusOK)
					_, _ = rw.Write(customOnly)
					return true
				}
				if strings.HasPrefix(r.URL.Path, "/api/v3/permissions/") && r.Method == http.MethodPut {
					mu.Lock()
					sawPut = true
					mu.Unlock()
				}
				if r.URL.Path == "/api/v3/permissions" && r.Method == http.MethodPost {
					bodyBytes, _ := io.ReadAll(r.Body)
					var body struct {
						RoleIdentifier struct{ RoleID, RoleName string }
					}
					_ = json.Unmarshal(bodyBytes, &body)
					mu.Lock()
					createdRoleID = body.RoleIdentifier.RoleID
					createdRoleName = body.RoleIdentifier.RoleName
					mu.Unlock()
					r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
				}
				return false
			},
		})

		r := loginWithConfig(t, w, &browser{form: func(f url.Values) { f.Set("ttl", "7") }}, Choice{For: ForMe, Days: 7}, func(cfg *Config) {
			cfg.Now = func() time.Time { return fixedNow }
		})
		if r.err != nil {
			t.Fatalf("login failed: %v", r.err)
		}
		if r.res.RoleKept || r.res.RoleUnbounded || !r.res.RoleExpiresAt.Equal(want7d) {
			t.Fatalf("expected newly created 7d product role, got %+v", r.res)
		}
		mu.Lock()
		gotRoleID, gotRoleName, gotPut := createdRoleID, createdRoleName, sawPut
		mu.Unlock()
		if gotPut {
			t.Fatal("must not PUT custom role permission")
		}
		if gotRoleID != "role-admin" || gotRoleName != "" {
			t.Fatalf("POST /api/v3/permissions roleIdentifier = (id=%q, name=%q), want (id=%q, name=%q)", gotRoleID, gotRoleName, "role-admin", "")
		}
		if strings.Contains(r.b.consent, "s-er-p0-me") || strings.Contains(visibleText(regexp.MustCompile(`(?s)<div class="plan".*?</div>`).FindString(r.b.consent)), "бессрочно") {
			t.Errorf("preview falsely showed custom unbounded role as product role")
		}
	})

	t.Run("custom role shorter vs product role longer: keeps product role in both orders", func(t *testing.T) {
		customPerm := map[string]any{
			"id": "perm-custom-short", "roleName": auth.LoginRoleName, "primaryRoleId": "role-custom",
			"expiresAt": shortExp, "enabled": true,
		}
		productPerm := map[string]any{
			"id": "perm-product-long", "roleName": auth.LoginRoleName, "primaryRoleId": "role-admin",
			"expiresAt": longExp, "enabled": true,
		}
		for name, order := range map[string][]map[string]any{
			"custom first then product": {customPerm, productPerm},
			"product first then custom": {productPerm, customPerm},
		} {
			t.Run(name, func(t *testing.T) {
				payload, _ := json.Marshal(map[string]any{"permissions": order})
				var writes atomic.Int32
				w := newWorld(t, loginworld.Variant{
					AccountExists: true,
					Now:           func() time.Time { return fixedNow },
					BeforeAdmin: func(rw http.ResponseWriter, r *http.Request) bool {
						if r.URL.Path == "/api/v3/permissions" && r.Method == http.MethodGet {
							rw.Header().Set("Content-Type", "application/json")
							rw.WriteHeader(http.StatusOK)
							_, _ = rw.Write(payload)
							return true
						}
						if strings.HasPrefix(r.URL.Path, "/api/v3/permissions") && (r.Method == http.MethodPut || r.Method == http.MethodPost) {
							writes.Add(1)
						}
						return false
					},
				})

				r := loginWithConfig(t, w, &browser{form: func(f url.Values) { f.Set("ttl", "7") }}, Choice{For: ForMe, Days: 7}, func(cfg *Config) {
					cfg.Now = func() time.Time { return fixedNow }
				})
				if r.err != nil {
					t.Fatalf("login failed: %v", r.err)
				}
				if writes.Load() != 0 {
					t.Fatalf("expected 0 writes when product role is already 90d, got %d", writes.Load())
				}
				if !r.res.RoleKept || !r.res.RoleExpiresAt.Equal(longExpTime) {
					t.Fatalf("expected kept 120d product role, got %+v", r.res)
				}
				if !strings.Contains(r.b.consent, "#a-me:checked ~ #t-7:checked ~ .cbody:has(#p0:checked) .s-er-p0-me { display: inline; }") {
					t.Errorf("preview missing kept override for 90d product role")
				}
			})
		}
	})
}

func TestLogin_SubsecondNowBoundary_PreviewMatchesGrant(t *testing.T) {
	prevLang := i18n.Lang()
	i18n.SetLang(i18n.EN)
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	fixedNow := time.Date(2026, 12, 7, 12, 0, 0, 500_000_000, time.UTC)
	exactWholeSecondGrant := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	w := newWorld(t, loginworld.Variant{
		AccountExists: true,
		Now:           func() time.Time { return fixedNow },
		BeforeAdmin: func(rw http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path == "/api/v3/permissions" && r.Method == http.MethodGet {
				rw.Header().Set("Content-Type", "application/json")
				rw.WriteHeader(http.StatusOK)
				_, _ = rw.Write([]byte(`{"permissions":[{"id":"perm-eq","roleName":"` + auth.LoginRoleName + `","primaryRoleId":"role-admin","expiresAt":"` + exactWholeSecondGrant.Format(time.RFC3339) + `","enabled":true}]}`))
				return true
			}
			return false
		},
	})

	r := loginWithConfig(t, w, &browser{form: func(f url.Values) { f.Set("ttl", "7") }}, Choice{For: ForMe, Days: 7}, func(cfg *Config) {
		cfg.Now = func() time.Time { return fixedNow }
	})
	if r.err != nil {
		t.Fatalf("login failed: %v", r.err)
	}
	if !r.res.RoleKept || !r.res.RoleExpiresAt.Equal(exactWholeSecondGrant) {
		t.Fatalf("grant should keep equal whole-second role unchanged, got %+v", r.res)
	}
	for _, call := range w.Calls() {
		if call == "POST /api/v3/permissions" || strings.HasPrefix(call, "PUT /api/v3/permissions/") {
			t.Fatalf("expected 0 writes at equal whole-second boundary, saw %q", call)
		}
	}
	wantShow := "#a-me:checked ~ #t-7:checked ~ .cbody:has(#p0:checked) .s-er-p0-me { display: inline; }"
	if !strings.Contains(r.b.consent, wantShow) {
		t.Errorf("preview treats the role as shorter at equal whole-second grant expiry: missing %q", wantShow)
	}
}

func TestLogin_MultipleActivePermissionsSameRole_PicksLatestInBothPermutations(t *testing.T) {
	prevLang := i18n.Lang()
	i18n.SetLang(i18n.RU)
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	fixedNow := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	early := time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC)
	late := time.Date(2027, 1, 30, 0, 0, 0, 0, time.UTC)

	earlyPerm := map[string]any{
		"id": "perm-early", "roleName": auth.LoginRoleName, "primaryRoleId": "role-admin",
		"expiresAt": early.Format(time.RFC3339), "enabled": true,
	}
	latePerm := map[string]any{
		"id": "perm-late", "roleName": auth.LoginRoleName, "primaryRoleId": "role-admin",
		"expiresAt": late.Format(time.RFC3339), "enabled": true,
	}

	for name, order := range map[string][]map[string]any{
		"early then late": {earlyPerm, latePerm},
		"late then early": {latePerm, earlyPerm},
	} {
		t.Run(name, func(t *testing.T) {
			payload, _ := json.Marshal(map[string]any{"permissions": order})

			// 1. Direct preview check via readExistingRoles.
			srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
				rw.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/v2/serviceAccounts":
					if strings.Contains(r.URL.RawQuery, "evo-agent") {
						_, _ = rw.Write([]byte(`{"serviceAccounts":[]}`))
					} else {
						_, _ = rw.Write([]byte(`{"serviceAccounts":[{"id":"sa-1","name":"evo"}]}`))
					}
				case "/api/v3/permissions":
					_, _ = rw.Write(payload)
				case "/api/v1/roles":
					_, _ = rw.Write([]byte(`{"roles":[{"id":"role-admin","name":"` + auth.LoginRoleName + `","type":"ROLE_TYPE_PRODUCT"}]}`))
				default:
					rw.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(srv.Close)

			s := &session{
				cfg:   Config{Now: func() time.Time { return fixedNow }, PreviewRoleTimeout: 5 * time.Second},
				admin: iamadmin.New(humanToken("tok"), srv.URL),
				projects: []project{{
					ID: "prj-1", Name: "alpha", Customer: "c1", CustomerName: "Org", Allowed: true,
				}},
			}
			s.readExistingRoles(context.Background())
			gotPreview := s.projects[0].ExistingRoles[ForMe]
			if !gotPreview.Checked || !gotPreview.ExpiresAt.Equal(late) {
				t.Fatalf("effective preview expiry = %s (checked=%v), want %s", gotPreview.ExpiresAt.Format(time.RFC3339), gotPreview.Checked, late.Format(time.RFC3339))
			}

			// 2. Full login flow: both preview and result must carry the latest date (30.01.2027).
			var writes atomic.Int32
			w := newWorld(t, loginworld.Variant{
				AccountExists: true,
				Now:           func() time.Time { return fixedNow },
				BeforeAdmin: func(rw http.ResponseWriter, r *http.Request) bool {
					if r.URL.Path == "/api/v3/permissions" && r.Method == http.MethodGet {
						rw.Header().Set("Content-Type", "application/json")
						rw.WriteHeader(http.StatusOK)
						_, _ = rw.Write(payload)
						return true
					}
					if strings.HasPrefix(r.URL.Path, "/api/v3/permissions") && (r.Method == http.MethodPut || r.Method == http.MethodPost) {
						writes.Add(1)
					}
					return false
				},
			})

			r := loginWithConfig(t, w, &browser{form: func(f url.Values) { f.Set("ttl", "7") }}, Choice{For: ForMe, Days: 7}, func(cfg *Config) {
				cfg.Now = func() time.Time { return fixedNow }
			})
			if r.err != nil {
				t.Fatalf("login failed: %v", r.err)
			}
			if writes.Load() != 0 {
				t.Fatalf("expected 0 writes when latest active permission is %s, got %d", late.Format(time.RFC3339), writes.Load())
			}
			if !r.res.RoleKept || !r.res.RoleExpiresAt.Equal(late) {
				t.Fatalf("result role expiry = %s (kept=%v), want %s", r.res.RoleExpiresAt, r.res.RoleKept, late)
			}
			planText := visibleText(regexp.MustCompile(`(?s)<div class="plan".*?</div>`).FindString(r.b.consent))
			if !strings.Contains(planText, day(late)) {
				t.Errorf("consent preview must display latest role date %s:\n%s", day(late), planText)
			}
		})
	}
}

func TestLogin_ConcurrentClients_DelayedRollbackNeverShortensLongerExtension(t *testing.T) {
	fixedNow := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	initialExp := fixedNow.Add(24 * time.Hour)
	term7d := keyTermUntil(fixedNow, 7)
	term30d := keyTermUntil(fixedNow, 30)

	newSharedIAM := func(t *testing.T, onClientAPut func(setExpiry func(string))) (*httptest.Server, func() string, func() []string) {
		t.Helper()
		var mu sync.Mutex
		currentExp := initialExp.Format(time.RFC3339)
		var putHistory []string

		srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			rw.Header().Set("Content-Type", "application/json")
			switch {
			case r.URL.Path == "/api/v1/roles" && r.Method == http.MethodGet:
				_, _ = rw.Write([]byte(`{"roles":[{"id":"role-admin","name":"` + auth.LoginRoleName + `","type":"ROLE_TYPE_PRODUCT"}]}`))
			case r.URL.Path == "/api/v3/permissions" && r.Method == http.MethodGet:
				mu.Lock()
				exp := currentExp
				mu.Unlock()
				item := map[string]any{
					"id": "perm-shared", "roleName": auth.LoginRoleName, "primaryRoleId": "role-admin",
					"enabled": true,
				}
				if exp != "" {
					item["expiresAt"] = exp
				}
				_ = json.NewEncoder(rw).Encode(map[string]any{"permissions": []any{item}})
			case r.URL.Path == "/api/v3/permissions/perm-shared" && r.Method == http.MethodPut:
				var body struct{ ExpiresAt string }
				_ = json.NewDecoder(r.Body).Decode(&body)
				mu.Lock()
				currentExp = body.ExpiresAt
				putHistory = append(putHistory, body.ExpiresAt)
				mu.Unlock()
				if body.ExpiresAt == term7d.Format(time.RFC3339) && onClientAPut != nil {
					onClientAPut(func(next string) {
						mu.Lock()
						currentExp = next
						mu.Unlock()
					})
				}
				_, _ = rw.Write([]byte(`{"id":"perm-shared","roleName":"` + auth.LoginRoleName + `","primaryRoleId":"role-admin","expiresAt":"` + body.ExpiresAt + `"}`))
			default:
				rw.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(srv.Close)
		return srv,
			func() string { mu.Lock(); defer mu.Unlock(); return currentExp },
			func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), putHistory...) }
	}

	proj := project{ID: loginworld.Project, Name: "proj", Customer: loginworld.Customer, Allowed: true}

	t.Run("client B extends 7d to 30d before client A rolls back: rollback leaves 30d intact", func(t *testing.T) {
		var clientBResult time.Time
		var clientBErr error
		var srvURL string

		srv, currentExp, puts := newSharedIAM(t, func(func(string)) {
			// Simulate Client B (30d) extending the same shared permission while Client A is at StepKey.
			clientB := &session{
				cfg:   Config{Now: func() time.Time { return fixedNow }},
				admin: iamadmin.New(humanToken("tok-b"), srvURL),
			}
			clientBResult, _, _, clientBErr = clientB.role(context.Background(), proj, "sa-1", term30d)
		})
		srvURL = srv.URL

		clientA := &session{
			cfg:   Config{Now: func() time.Time { return fixedNow }},
			admin: iamadmin.New(humanToken("tok-a"), srv.URL),
		}
		gotExp, unbounded, kept, err := clientA.role(context.Background(), proj, "sa-1", term7d)
		if err != nil || unbounded || kept || !gotExp.Equal(term7d) {
			t.Fatalf("clientA.role = (%s, unbounded=%v, kept=%v, err=%v)", gotExp, unbounded, kept, err)
		}
		if clientBErr != nil || !clientBResult.Equal(term30d) {
			t.Fatalf("clientB.role = (%s, err=%v), want %s", clientBResult, clientBErr, term30d)
		}
		if cur := currentExp(); cur != term30d.Format(time.RFC3339) {
			t.Fatalf("before rollback expiry = %s, want %s", cur, term30d.Format(time.RFC3339))
		}

		// Client A now fails at key issuance and runs rollback.
		_ = clientA.rollback(context.Background(), fmt.Errorf("key creation failed"))

		if cur := currentExp(); cur != term30d.Format(time.RFC3339) {
			t.Fatalf("delayed rollback shortened shared role to %s, want %s preserved", cur, term30d.Format(time.RFC3339))
		}
		if hist := puts(); len(hist) != 2 || hist[0] != term7d.Format(time.RFC3339) || hist[1] != term30d.Format(time.RFC3339) {
			t.Fatalf("unexpected PUT history %v: rollback must not send a downgrading PUT", hist)
		}
	})

	t.Run("shared role becomes unbounded before client A rolls back: rollback leaves unbounded intact", func(t *testing.T) {
		srv, currentExp, puts := newSharedIAM(t, func(setExpiry func(string)) {
			setExpiry("")
		})
		clientA := &session{
			cfg:   Config{Now: func() time.Time { return fixedNow }},
			admin: iamadmin.New(humanToken("tok-a"), srv.URL),
		}
		if _, _, _, err := clientA.role(context.Background(), proj, "sa-1", term7d); err != nil {
			t.Fatalf("clientA.role failed: %v", err)
		}
		_ = clientA.rollback(context.Background(), fmt.Errorf("key creation failed"))
		if cur := currentExp(); cur != "" {
			t.Fatalf("delayed rollback overwrote unbounded role with %q", cur)
		}
		if hist := puts(); len(hist) != 1 {
			t.Fatalf("expected only initial 7d PUT (no rollback PUT), got %v", hist)
		}
	})

	t.Run("control: without concurrent change rollback reverts 7d back to 1d", func(t *testing.T) {
		srv, currentExp, puts := newSharedIAM(t, nil)
		clientA := &session{
			cfg:   Config{Now: func() time.Time { return fixedNow }},
			admin: iamadmin.New(humanToken("tok-a"), srv.URL),
		}
		if _, _, _, err := clientA.role(context.Background(), proj, "sa-1", term7d); err != nil {
			t.Fatalf("clientA.role failed: %v", err)
		}
		_ = clientA.rollback(context.Background(), fmt.Errorf("key creation failed"))
		if cur := currentExp(); cur != initialExp.Format(time.RFC3339) {
			t.Fatalf("control rollback expiry = %s, want reverted %s", cur, initialExp.Format(time.RFC3339))
		}
		if hist := puts(); len(hist) != 2 || hist[1] != initialExp.Format(time.RFC3339) {
			t.Fatalf("control rollback PUT history = %v, want second PUT to %s", hist, initialExp.Format(time.RFC3339))
		}
	})
}
