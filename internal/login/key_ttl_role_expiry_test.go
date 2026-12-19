// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package login

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	stdhtml "html"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/auth"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/iamadmin"
	"github.com/shatim-ops/evo-cli/internal/loginworld"
	"github.com/shatim-ops/evo-cli/internal/output"
)

// TestLogin_ShortKeyWithLongerExistingRole_PreviewAndDonePage verifies separate
// key and shared role dates in RU/EN preview and done pages (D6, D55).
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
				// CSS activates the override for (a-me, t-7, p0) inside @supports selector(:has(*))
				// while hiding the neutral non-:has() fallback (D6, D55).
				wantShow7 := "#a-me:checked ~ #t-7:checked ~ .cbody:has(#p0:checked) .s-er-p0-me { display: inline; }"
				wantHide7 := "#a-me:checked ~ #t-7:checked ~ .cbody:has(#p0:checked) .role-fallback { display: none; }"
				for _, rule := range []string{"@supports selector(:has(*))", wantShow7, wantHide7, `<span class="x role-default">`} {
					if !strings.Contains(r.b.consent, rule) {
						t.Errorf("D55 consent CSS/HTML missing progressive rule %q", rule)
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
					_, _ = rw.Write([]byte(`{"permissions":[{"id":"perm-1","roleName":"` + auth.LoginRoleName + `","primaryRoleId":"role-admin","expiresAt":"not-a-date","enabled":true}]}`))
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
			wantHide := fmt.Sprintf("#a-me:checked ~ #t-%d:checked ~ .cbody:has(#p0:checked) .role-fallback { display: none; }", days)
			if !strings.Contains(r.b.consent, wantShow) || !strings.Contains(r.b.consent, wantHide) {
				t.Errorf("D55 missing CSS override for unparseable ForMe at %dd", days)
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
						_, _ = rw.Write([]byte(`{"permissions":[{"id":"perm-rfc1123","roleName":"` + auth.LoginRoleName + `","primaryRoleId":"role-admin","expiresAt":"` + rfc1123Date + `","enabled":true}]}`))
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
				!strings.Contains(r.b.consent, `#a-me:checked ~ #t-7:checked ~ .cbody:has(#p0:checked) .role-fallback { display: none; }`) {
				t.Errorf("D55 preview CSS missing unparseable override rules for ForMe 7d")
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

func TestLogin_D6_D55_TextsConsistentBeforeAndAfterConsent_RUAndEN(t *testing.T) {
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
							_, _ = rw.Write([]byte(`{"permissions":[{"id":"perm-agent-forever","roleName":"` + auth.LoginRoleName + `","primaryRoleId":"role-admin","expiresAt":"","enabled":true}]}`))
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
				wantHide := "#a-me:checked ~ #t-7:checked ~ .cbody:has(#p0:checked) .role-fallback { display: none; }"
				if !strings.Contains(r.b.consent, wantShow) || !strings.Contains(r.b.consent, wantHide) {
					t.Errorf("D55 consent preview CSS missing midnight override rules for 7d")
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

// TestLogin_D6_D55_ConcurrentClients_DelayedRollbackNeverShortensLongerExtension
// verifies shared-role rollback safety, honest diagnostics for skipped,
// unverified (including 404 on verification read), mixed kept+failed cleanup,
// and executed rollback, concurrent reuse without IAM write, and the documented
// IAM GET->PUT window (D6, D55).
func TestLogin_D6_D55_ConcurrentClients_DelayedRollbackNeverShortensLongerExtension(t *testing.T) {
	prevLang := i18n.Lang()
	i18n.SetLang(i18n.RU)
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	fixedNow := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	initialExp := fixedNow.Add(24 * time.Hour)
	term7d := keyTermUntil(fixedNow, 7)
	term30d := keyTermUntil(fixedNow, 30)

	type sharedIAMHandle struct {
		srv        *httptest.Server
		currentExp func() string
		puts       func() []string
		addKey     func(id, keyID, expiredAt string)
		setExpiry  func(string)
	}

	newSharedIAM := func(t *testing.T, onClientAPut func(h *sharedIAMHandle), onGetPerms func(h *sharedIAMHandle, readNum int)) *sharedIAMHandle {
		t.Helper()
		var mu sync.Mutex
		currentExp := initialExp.Format(time.RFC3339)
		var putHistory []string
		keys := []map[string]any{}
		var permReads int

		h := &sharedIAMHandle{
			currentExp: func() string { mu.Lock(); defer mu.Unlock(); return currentExp },
			puts:       func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), putHistory...) },
			addKey: func(id, keyID, expiredAt string) {
				mu.Lock()
				keys = append(keys, map[string]any{"id": id, "keyId": keyID, "expiredAt": expiredAt})
				mu.Unlock()
			},
			setExpiry: func(next string) {
				mu.Lock()
				currentExp = next
				mu.Unlock()
			},
		}

		srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			rw.Header().Set("Content-Type", "application/json")
			switch {
			case r.URL.Path == "/api/v1/roles" && r.Method == http.MethodGet:
				_, _ = rw.Write([]byte(`{"roles":[{"id":"role-admin","name":"` + auth.LoginRoleName + `","type":"ROLE_TYPE_PRODUCT"}]}`))
			case r.URL.Path == "/api/v2/serviceAccounts/sa-1/accessKeys" && r.Method == http.MethodGet:
				mu.Lock()
				snapshot := make([]map[string]any, len(keys))
				copy(snapshot, keys)
				mu.Unlock()
				_ = json.NewEncoder(rw).Encode(map[string]any{"accessKeys": snapshot})
			case r.URL.Path == "/api/v3/permissions" && r.Method == http.MethodGet:
				mu.Lock()
				permReads++
				readNum := permReads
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
				if onGetPerms != nil {
					onGetPerms(h, readNum)
				}
			case r.URL.Path == "/api/v3/permissions/perm-shared" && r.Method == http.MethodPut:
				var body struct{ ExpiresAt string }
				_ = json.NewDecoder(r.Body).Decode(&body)
				mu.Lock()
				currentExp = body.ExpiresAt
				putHistory = append(putHistory, body.ExpiresAt)
				mu.Unlock()
				if (body.ExpiresAt == term7d.Format(time.RFC3339) || body.ExpiresAt == term30d.Format(time.RFC3339)) && onClientAPut != nil {
					onClientAPut(h)
				}
				_, _ = rw.Write([]byte(`{"id":"perm-shared","roleName":"` + auth.LoginRoleName + `","primaryRoleId":"role-admin","expiresAt":"` + body.ExpiresAt + `"}`))
			default:
				rw.WriteHeader(http.StatusNotFound)
			}
		}))
		h.srv = srv
		t.Cleanup(srv.Close)
		return h
	}

	assertSkippedDiagnostics := func(t *testing.T, err error) {
		t.Helper()
		if err == nil {
			t.Fatal("D55 rollback returned nil error")
		}
		var ce *clierrors.CLIError
		if !errors.As(err, &ce) {
			t.Fatalf("D55 rollback error is not CLIError: %T %v", err, err)
		}
		undone, _ := ce.Details["undone"].([]string)
		left, _ := ce.Details["left"].([]string)
		kept, _ := ce.Details["kept"].([]string)
		if slices.Contains(undone, tUndoRoleTerm()) {
			t.Errorf("D55 skipped rollback must NOT appear in details.undone: undone=%v", undone)
		}
		if !slices.Contains(left, tUndoRoleTermKept()) {
			t.Errorf("D55 skipped rollback must appear in details.left: left=%v want %q", left, tUndoRoleTermKept())
		}
		if !slices.Contains(kept, tUndoRoleTermKept()) {
			t.Errorf("D55 skipped rollback must appear in details.kept: kept=%v want %q", kept, tUndoRoleTermKept())
		}
		if strings.Contains(ce.Message, "отменено: "+tUndoRoleTerm()) || strings.Contains(ce.Message, "rolled back: "+tUndoRoleTerm()) {
			t.Errorf("D6/D55 user error falsely claims role term was rolled back: %q", ce.Message)
		}
		if !strings.Contains(ce.Message, tUndoRoleTermKept()) {
			t.Errorf("D6/D55 user error missing honest kept role message %q: %q", tUndoRoleTermKept(), ce.Message)
		}
		if strings.Contains(ce.Hint, "Удалите оставшееся") || strings.Contains(ce.Hint, "Delete what was left behind") {
			t.Errorf("D6/D55 hint must not advise deleting an intentionally kept shared role: %q", ce.Hint)
		}
	}

	proj := project{ID: loginworld.Project, Name: "proj", Customer: loginworld.Customer, Allowed: true}

	t.Run("client B extends 7d to 30d before client A rolls back: rollback leaves 30d intact and reports kept", func(t *testing.T) {
		var clientBResult time.Time
		var clientBErr error
		var triggered atomic.Bool

		h := newSharedIAM(t, func(h *sharedIAMHandle) {
			if !triggered.CompareAndSwap(false, true) {
				return
			}
			// Simulate Client B (30d) extending the same shared permission while Client A is at StepKey.
			clientB := &session{
				cfg:   Config{Now: func() time.Time { return fixedNow }},
				admin: iamadmin.New(humanToken("tok-b"), h.srv.URL),
			}
			clientBResult, _, _, clientBErr = clientB.roleFor(context.Background(), plan{p: proj, aud: ForMe, term: term30d}, "sa-1")
		}, nil)

		clientA := &session{
			cfg:   Config{Now: func() time.Time { return fixedNow }},
			admin: iamadmin.New(humanToken("tok-a"), h.srv.URL),
		}
		gotExp, unbounded, kept, err := clientA.roleFor(context.Background(), plan{p: proj, aud: ForMe, term: term7d}, "sa-1")
		if err != nil || unbounded || kept || !gotExp.Equal(term7d) {
			t.Fatalf("clientA.roleFor = (%s, unbounded=%v, kept=%v, err=%v)", gotExp, unbounded, kept, err)
		}
		if clientBErr != nil || !clientBResult.Equal(term30d) {
			t.Fatalf("clientB.roleFor = (%s, err=%v), want %s", clientBResult, clientBErr, term30d)
		}
		if cur := h.currentExp(); cur != term30d.Format(time.RFC3339) {
			t.Fatalf("before rollback expiry = %s, want %s", cur, term30d.Format(time.RFC3339))
		}

		// Client A now fails at key issuance and runs rollback.
		rbErr := clientA.rollback(context.Background(), fmt.Errorf("key creation failed"))

		if cur := h.currentExp(); cur != term30d.Format(time.RFC3339) {
			t.Fatalf("D55 delayed rollback shortened shared role to %s, want %s preserved", cur, term30d.Format(time.RFC3339))
		}
		if hist := h.puts(); len(hist) != 2 || hist[0] != term7d.Format(time.RFC3339) || hist[1] != term30d.Format(time.RFC3339) {
			t.Fatalf("D55 unexpected PUT history %v: rollback must not send a downgrading PUT", hist)
		}
		assertSkippedDiagnostics(t, rbErr)
	})

	t.Run("client B reuses 30d role without IAM write and creates key: client A rollback preserves 30d and reports kept", func(t *testing.T) {
		var clientBKept bool
		var clientBExp time.Time
		var clientBErr error
		var triggered atomic.Bool

		h := newSharedIAM(t, func(h *sharedIAMHandle) {
			if !triggered.CompareAndSwap(false, true) {
				return
			}
			// Client B asks for 7d key: sees the 30d role already extended by Client A,
			// keeps it with 0 IAM role writes, and issues its own active access key.
			clientB := &session{
				cfg:   Config{Now: func() time.Time { return fixedNow }},
				admin: iamadmin.New(humanToken("tok-b"), h.srv.URL),
			}
			clientBExp, _, clientBKept, clientBErr = clientB.roleFor(context.Background(), plan{p: proj, aud: ForMe, term: term7d}, "sa-1")
			h.addKey("key-b", "keyid-b", term7d.Format(time.RFC3339))
		}, nil)

		clientA := &session{
			cfg:   Config{Now: func() time.Time { return fixedNow }},
			admin: iamadmin.New(humanToken("tok-a"), h.srv.URL),
		}
		gotExp, unbounded, kept, err := clientA.roleFor(context.Background(), plan{p: proj, aud: ForMe, term: term30d}, "sa-1")
		if err != nil || unbounded || kept || !gotExp.Equal(term30d) {
			t.Fatalf("clientA.roleFor = (%s, unbounded=%v, kept=%v, err=%v)", gotExp, unbounded, kept, err)
		}
		if clientBErr != nil || !clientBKept || !clientBExp.Equal(term30d) {
			t.Fatalf("clientB.roleFor = (%s, kept=%v, err=%v), want kept 30d", clientBExp, clientBKept, clientBErr)
		}

		// Client A fails at StepKey and rolls back: must see key-b and keep 30d role intact.
		rbErr := clientA.rollback(context.Background(), fmt.Errorf("key creation failed"))

		if cur := h.currentExp(); cur != term30d.Format(time.RFC3339) {
			t.Fatalf("D55 rollback shortened shared role to %s while client B key holds it; want %s", cur, term30d.Format(time.RFC3339))
		}
		if hist := h.puts(); len(hist) != 1 || hist[0] != term30d.Format(time.RFC3339) {
			t.Fatalf("D55 PUT history = %v, want single initial 30d PUT (0 rollback PUTs)", hist)
		}
		assertSkippedDiagnostics(t, rbErr)
	})

	t.Run("shared role becomes unbounded before client A rolls back: rollback leaves unbounded intact and reports kept", func(t *testing.T) {
		h := newSharedIAM(t, func(h *sharedIAMHandle) {
			h.setExpiry("")
		}, nil)
		clientA := &session{
			cfg:   Config{Now: func() time.Time { return fixedNow }},
			admin: iamadmin.New(humanToken("tok-a"), h.srv.URL),
		}
		if _, _, _, err := clientA.roleFor(context.Background(), plan{p: proj, aud: ForMe, term: term7d}, "sa-1"); err != nil {
			t.Fatalf("clientA.roleFor failed: %v", err)
		}
		rbErr := clientA.rollback(context.Background(), fmt.Errorf("key creation failed"))
		if cur := h.currentExp(); cur != "" {
			t.Fatalf("D55 delayed rollback overwrote unbounded role with %q", cur)
		}
		if hist := h.puts(); len(hist) != 1 {
			t.Fatalf("D55 expected only initial 7d PUT (no rollback PUT), got %v", hist)
		}
		assertSkippedDiagnostics(t, rbErr)
	})

	t.Run("documented IAM GET-to-PUT window without ETag/CAS", func(t *testing.T) {
		// Records the documented IAM API boundary (docs/auth.md): PUT /api/v3/permissions/{id}
		// has no conditional version/ETag header, so a concurrent change landing strictly
		// between GET and PUT is overwritten by the in-flight PUT.
		h := newSharedIAM(t, nil, func(h *sharedIAMHandle, readNum int) {
			if readNum == 1 {
				// Another machine changes the role strictly after Client A's GET and before its PUT.
				h.setExpiry(term30d.Format(time.RFC3339))
			}
		})
		clientA := &session{
			cfg:   Config{Now: func() time.Time { return fixedNow }},
			admin: iamadmin.New(humanToken("tok-a"), h.srv.URL),
		}
		if _, _, _, err := clientA.roleFor(context.Background(), plan{p: proj, aud: ForMe, term: term7d}, "sa-1"); err != nil {
			t.Fatalf("clientA.roleFor failed: %v", err)
		}
		if hist := h.puts(); len(hist) != 1 || hist[0] != term7d.Format(time.RFC3339) {
			t.Fatalf("D55 expected unconditional PUT recorded in history, got %v", hist)
		}
	})

	t.Run("control: without concurrent change rollback reverts 7d back to 1d and records undone", func(t *testing.T) {
		h := newSharedIAM(t, nil, nil)
		clientA := &session{
			cfg:   Config{Now: func() time.Time { return fixedNow }},
			admin: iamadmin.New(humanToken("tok-a"), h.srv.URL),
		}
		if _, _, _, err := clientA.roleFor(context.Background(), plan{p: proj, aud: ForMe, term: term7d}, "sa-1"); err != nil {
			t.Fatalf("clientA.roleFor failed: %v", err)
		}
		rbErr := clientA.rollback(context.Background(), fmt.Errorf("key creation failed"))
		if cur := h.currentExp(); cur != initialExp.Format(time.RFC3339) {
			t.Fatalf("D55 control rollback expiry = %s, want reverted %s", cur, initialExp.Format(time.RFC3339))
		}
		if hist := h.puts(); len(hist) != 2 || hist[1] != initialExp.Format(time.RFC3339) {
			t.Fatalf("D55 control rollback PUT history = %v, want second PUT to %s", hist, initialExp.Format(time.RFC3339))
		}
		var ce *clierrors.CLIError
		if !errors.As(rbErr, &ce) {
			t.Fatalf("D55 control rollback error is not CLIError: %v", rbErr)
		}
		undone, _ := ce.Details["undone"].([]string)
		left, _ := ce.Details["left"].([]string)
		if !slices.Contains(undone, tUndoRoleTerm()) || len(left) != 0 {
			t.Fatalf("D55 control rollback details: undone=%v left=%v, want [%q] and []", undone, left, tUndoRoleTerm())
		}
	})

	t.Run("D6_D55_404_on_verification_AccessKeys_read_reports_unverified_not_undone", func(t *testing.T) {
		for _, lang := range []string{i18n.RU, i18n.EN} {
			t.Run(lang, func(t *testing.T) {
				i18n.SetLang(lang)
				var mu sync.Mutex
				currentExp := initialExp.Format(time.RFC3339)
				var putHistory []string
				var keyReads atomic.Int32

				srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
					rw.Header().Set("Content-Type", "application/json")
					switch {
					case r.URL.Path == "/api/v1/roles" && r.Method == http.MethodGet:
						_, _ = rw.Write([]byte(`{"roles":[{"id":"role-admin","name":"` + auth.LoginRoleName + `","type":"ROLE_TYPE_PRODUCT"}]}`))
					case r.URL.Path == "/api/v2/serviceAccounts/sa-1/accessKeys" && r.Method == http.MethodGet:
						if keyReads.Add(1) == 1 {
							_, _ = rw.Write([]byte(`{"accessKeys":[]}`))
							return
						}
						rw.WriteHeader(http.StatusNotFound)
						_, _ = rw.Write([]byte(`{"code":404,"message":"not found"}`))
					case r.URL.Path == "/api/v3/permissions" && r.Method == http.MethodGet:
						mu.Lock()
						exp := currentExp
						mu.Unlock()
						_ = json.NewEncoder(rw).Encode(map[string]any{"permissions": []any{map[string]any{
							"id": "perm-shared", "roleName": auth.LoginRoleName, "primaryRoleId": "role-admin",
							"enabled": true, "expiresAt": exp,
						}}})
					case r.URL.Path == "/api/v3/permissions/perm-shared" && r.Method == http.MethodPut:
						var body struct{ ExpiresAt string }
						_ = json.NewDecoder(r.Body).Decode(&body)
						mu.Lock()
						currentExp = body.ExpiresAt
						putHistory = append(putHistory, body.ExpiresAt)
						mu.Unlock()
						_, _ = rw.Write([]byte(`{"id":"perm-shared","roleName":"` + auth.LoginRoleName + `","primaryRoleId":"role-admin","expiresAt":"` + body.ExpiresAt + `"}`))
					default:
						rw.WriteHeader(http.StatusNotFound)
					}
				}))
				t.Cleanup(srv.Close)

				clientA := &session{
					cfg:   Config{Now: func() time.Time { return fixedNow }},
					admin: iamadmin.New(humanToken("tok-a"), srv.URL),
				}
				if _, _, _, err := clientA.roleFor(context.Background(), plan{p: proj, aud: ForMe, term: term7d}, "sa-1"); err != nil {
					t.Fatalf("clientA.roleFor failed: %v", err)
				}
				rbErr := clientA.rollback(context.Background(), at(stepKey, clierrors.New(clierrors.CodeAPIError, "key creation failed", "")))
				if keyReads.Load() != 2 {
					t.Fatalf("D55 expected 2 AccessKeys reads (pre-write + rollback verification), got %d", keyReads.Load())
				}
				mu.Lock()
				gotPuts := append([]string(nil), putHistory...)
				gotExp := currentExp
				mu.Unlock()
				if len(gotPuts) != 1 || gotPuts[0] != term7d.Format(time.RFC3339) {
					t.Fatalf("D55 expected 0 rollback PUTs on 404 verification read, got PUT history %v", gotPuts)
				}
				if gotExp != term7d.Format(time.RFC3339) {
					t.Fatalf("D55 role expiry changed to %s despite 404 verification read", gotExp)
				}
				if !clientA.undoLeft {
					t.Errorf("D55 expected undoLeft=true when rollback verification returned 404")
				}
				var ce *clierrors.CLIError
				if !errors.As(rbErr, &ce) {
					t.Fatalf("D55 rollback error is not CLIError: %T %v", rbErr, rbErr)
				}
				undone, _ := ce.Details["undone"].([]string)
				left, _ := ce.Details["left"].([]string)
				unverified, _ := ce.Details["unverified"].([]string)
				if slices.Contains(undone, tUndoRoleTerm()) || len(undone) != 0 {
					t.Errorf("D55 404 verification read must NOT put role term in details.undone: undone=%v", undone)
				}
				if !slices.Contains(left, tUndoRoleTermUnchecked()) {
					t.Errorf("D55 404 verification read must record unverified state in details.left: left=%v want %q", left, tUndoRoleTermUnchecked())
				}
				if !slices.Contains(unverified, tUndoRoleTermUnchecked()) {
					t.Errorf("D55 404 verification read must record unverified state in details.unverified: unverified=%v want %q", unverified, tUndoRoleTermUnchecked())
				}
				if !strings.Contains(ce.Message, tUndoRoleTermUnchecked()) {
					t.Errorf("D6/D55 message missing unverified state %q: %q", tUndoRoleTermUnchecked(), ce.Message)
				}
				if strings.Contains(ce.Message, "отменено: "+tUndoRoleTerm()) || strings.Contains(ce.Message, "rolled back: "+tUndoRoleTerm()) {
					t.Errorf("D6/D55 message falsely claims role term was rolled back: %q", ce.Message)
				}
				if !strings.Contains(ce.Hint, eNotCompleteUnverifiedHint("")) {
					t.Errorf("D6/D55 hint = %q, want unverified hint %q", ce.Hint, eNotCompleteUnverifiedHint(""))
				}
				if strings.Contains(ce.Hint, "Удалите оставшееся") || strings.Contains(ce.Hint, "Delete what was left behind") {
					t.Errorf("D6/D55 hint must not advise blanket deletion for unverified role: %q", ce.Hint)
				}
				htmlDoc := renderPage(t, errorPage(rbErr))
				if !strings.Contains(htmlDoc, eNotCompleteUnverifiedHint("")) {
					t.Errorf("D6/D55 HTML error page missing unverified note %q", eNotCompleteUnverifiedHint(""))
				}
			})
		}
	})

	t.Run("D6_D55_mixed_kept_role_and_failed_key_cleanup_JSON_CLI_HTML", func(t *testing.T) {
		for _, lang := range []string{i18n.RU, i18n.EN} {
			t.Run(lang, func(t *testing.T) {
				i18n.SetLang(lang)
				var triggered atomic.Bool
				h := newSharedIAM(t, func(h *sharedIAMHandle) {
					if !triggered.CompareAndSwap(false, true) {
						return
					}
					// Another client issues an active key relying on the 30d role.
					h.addKey("key-b", "keyid-b", term7d.Format(time.RFC3339))
				}, nil)

				clientA := &session{
					cfg:   Config{Now: func() time.Time { return fixedNow }},
					admin: iamadmin.New(humanToken("tok-a"), h.srv.URL),
				}
				if _, _, _, err := clientA.roleFor(context.Background(), plan{p: proj, aud: ForMe, term: term30d}, "sa-1"); err != nil {
					t.Fatalf("clientA.roleFor failed: %v", err)
				}
				// Simulate a newly issued key whose rollback deletion fails with 500.
				clientA.made = append(clientA.made, undo{
					what: tUndoKey(),
					do:   func(context.Context) error { return errors.New("iam API 500: internal error") },
				})

				rbErr := clientA.rollback(context.Background(), at(stepKeyCheck, clierrors.New(clierrors.CodeAuthFailed, eKeyCheck(500), eIDTokenHint())))

				if hist := h.puts(); len(hist) != 1 || hist[0] != term30d.Format(time.RFC3339) {
					t.Fatalf("D55 expected 0 rollback PUTs, got %v", hist)
				}
				if !clientA.undoLeft {
					t.Errorf("D55 expected undoLeft=true when key deletion failed")
				}

				var ce *clierrors.CLIError
				if !errors.As(rbErr, &ce) {
					t.Fatalf("D55 rollback error is not CLIError: %T %v", rbErr, rbErr)
				}

				// 1. CLI hint + message.
				wantCleanup := tUndoKey()
				wantKept := tUndoRoleTermKept()
				if strings.Contains(ce.Hint, "Удалите оставшееся") || strings.Contains(ce.Hint, "Delete what was left behind") {
					t.Errorf("D6/D55 CLI hint must not use blanket delete advice when role is kept: %q", ce.Hint)
				}
				if !strings.Contains(ce.Hint, wantCleanup) || !strings.Contains(ce.Hint, wantKept) {
					t.Errorf("D6/D55 CLI hint must name cleanup item %q and kept role %q separately: %q", wantCleanup, wantKept, ce.Hint)
				}
				wantNoDelete := "Не удаляйте и не сокращайте сохраненное"
				if lang == i18n.EN {
					wantNoDelete = "Do not delete or shorten what was kept"
				}
				if !strings.Contains(ce.Hint, wantNoDelete) {
					t.Errorf("D6/D55 CLI hint must explicitly warn not to delete kept role (%q): %q", wantNoDelete, ce.Hint)
				}

				// 2. JSON output via output.Printer.
				var jsonBuf bytes.Buffer
				if err := output.NewWithWriter(&jsonBuf, output.ModeJSON, false).JSONError(
					clierrors.ExitCode(rbErr), clierrors.Reason(rbErr), ce.Message, ce.Hint, ce.Details,
				); err != nil {
					t.Fatalf("JSONError failed: %v", err)
				}
				var env struct {
					Error struct {
						Code    int            `json:"code"`
						Reason  string         `json:"reason"`
						Message string         `json:"message"`
						Hint    string         `json:"hint"`
						Details map[string]any `json:"details"`
					} `json:"error"`
				}
				if err := json.Unmarshal(jsonBuf.Bytes(), &env); err != nil {
					t.Fatalf("D55 invalid JSON error output: %v\n%s", err, jsonBuf.String())
				}
				if env.Error.Hint != ce.Hint {
					t.Errorf("D55 JSON hint differs from CLI hint:\njson=%q\ncli =%q", env.Error.Hint, ce.Hint)
				}
				toStrings := func(v any) []string {
					arr, _ := v.([]any)
					out := make([]string, 0, len(arr))
					for _, x := range arr {
						if s, ok := x.(string); ok {
							out = append(out, s)
						}
					}
					return out
				}
				jsonUndone := toStrings(env.Error.Details["undone"])
				jsonLeft := toStrings(env.Error.Details["left"])
				jsonKept := toStrings(env.Error.Details["kept"])
				jsonCleanup := toStrings(env.Error.Details["cleanup"])
				if len(jsonUndone) != 0 {
					t.Errorf("D55 JSON details.undone = %v, want empty", jsonUndone)
				}
				if !slices.Contains(jsonLeft, wantCleanup) || !slices.Contains(jsonLeft, wantKept) {
					t.Errorf("D55 JSON details.left = %v, want both %q and %q", jsonLeft, wantCleanup, wantKept)
				}
				if !slices.Equal(jsonKept, []string{wantKept}) {
					t.Errorf("D55 JSON details.kept = %v, want [%q]", jsonKept, wantKept)
				}
				if !slices.Equal(jsonCleanup, []string{wantCleanup}) {
					t.Errorf("D55 JSON details.cleanup = %v, want [%q]", jsonCleanup, wantCleanup)
				}

				// 3. HTML errorPage output.
				ep := errorPage(rbErr)
				note := ep.data.(resultData).Note
				htmlDoc := renderPage(t, ep)
				if strings.Contains(htmlDoc, "Удалите оставшееся") || strings.Contains(htmlDoc, "Delete what was left behind") {
					t.Errorf("D6/D55 HTML error page must not use blanket delete advice when role is kept: %q", note)
				}
				if !strings.Contains(note, wantCleanup) || !strings.Contains(note, wantKept) || !strings.Contains(note, wantNoDelete) {
					t.Errorf("D6/D55 HTML note must separately name cleanup %q and kept role %q with %q: %q", wantCleanup, wantKept, wantNoDelete, note)
				}
				if !strings.Contains(htmlDoc, stdhtml.EscapeString(note)) {
					t.Errorf("D6/D55 rendered HTML missing note %q", note)
				}
			})
		}
	})

	t.Run("D55_idempotent_404_on_explicit_deletes_still_records_undone", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			rw.Header().Set("Content-Type", "application/json")
			rw.WriteHeader(http.StatusNotFound)
			_, _ = rw.Write([]byte(`{"code":404,"message":"already deleted"}`))
		}))
		t.Cleanup(srv.Close)

		admin := iamadmin.New(humanToken("tok"), srv.URL)
		s := &session{
			admin: admin,
			made: []undo{
				{tUndoAccount("evo"), func(ctx context.Context) error { return ignoreNotFound(admin.DeleteServiceAccount(ctx, "sa-1")) }},
				{tUndoRole(), func(ctx context.Context) error { return ignoreNotFound(admin.DeletePermission(ctx, "perm-1")) }},
				{tUndoKey(), func(ctx context.Context) error { return ignoreNotFound(admin.DeleteAccessKey(ctx, "sa-1", "ak-1")) }},
			},
		}
		rbErr := s.rollback(context.Background(), at(stepProfile, errors.New("disk full")))
		var ce *clierrors.CLIError
		if !errors.As(rbErr, &ce) {
			t.Fatalf("D55 rollback error is not CLIError: %v", rbErr)
		}
		undone, _ := ce.Details["undone"].([]string)
		left, _ := ce.Details["left"].([]string)
		if len(undone) != 3 || len(left) != 0 || s.undoLeft {
			t.Fatalf("D55 idempotent delete 404 should succeed: undone=%v left=%v undoLeft=%v", undone, left, s.undoLeft)
		}
	})

	t.Run("D6_D55_500_on_restoring_role_PUT_reports_unrestored_without_delete_advice_CLI_JSON_HTML", func(t *testing.T) {
		for _, lang := range []string{i18n.RU, i18n.EN} {
			t.Run(lang, func(t *testing.T) {
				i18n.SetLang(lang)
				var mu sync.Mutex
				currentExp := initialExp.Format(time.RFC3339)
				var putHistory []string
				var permReads atomic.Int32
				var keyReads atomic.Int32
				var deleteCalls atomic.Int32

				srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
					rw.Header().Set("Content-Type", "application/json")
					switch {
					case r.URL.Path == "/api/v1/roles" && r.Method == http.MethodGet:
						_, _ = rw.Write([]byte(`{"roles":[{"id":"role-admin","name":"` + auth.LoginRoleName + `","type":"ROLE_TYPE_PRODUCT"}]}`))
					case r.URL.Path == "/api/v2/serviceAccounts/sa-1/accessKeys" && r.Method == http.MethodGet:
						keyReads.Add(1)
						_, _ = rw.Write([]byte(`{"accessKeys":[]}`))
					case r.URL.Path == "/api/v3/permissions" && r.Method == http.MethodGet:
						permReads.Add(1)
						mu.Lock()
						exp := currentExp
						mu.Unlock()
						_ = json.NewEncoder(rw).Encode(map[string]any{"permissions": []any{map[string]any{
							"id": "perm-shared", "roleName": auth.LoginRoleName, "primaryRoleId": "role-admin",
							"enabled": true, "expiresAt": exp,
						}}})
					case r.URL.Path == "/api/v3/permissions/perm-shared" && r.Method == http.MethodPut:
						var body struct{ ExpiresAt string }
						_ = json.NewDecoder(r.Body).Decode(&body)
						mu.Lock()
						putHistory = append(putHistory, body.ExpiresAt)
						callNum := len(putHistory)
						if callNum == 1 {
							currentExp = body.ExpiresAt
							mu.Unlock()
							_, _ = rw.Write([]byte(`{"id":"perm-shared","roleName":"` + auth.LoginRoleName + `","primaryRoleId":"role-admin","expiresAt":"` + body.ExpiresAt + `"}`))
							return
						}
						mu.Unlock()
						rw.WriteHeader(http.StatusInternalServerError)
						_, _ = rw.Write([]byte(`{"code":500,"message":"internal error"}`))
					case r.Method == http.MethodDelete:
						deleteCalls.Add(1)
						rw.WriteHeader(http.StatusNoContent)
					default:
						rw.WriteHeader(http.StatusNotFound)
					}
				}))
				t.Cleanup(srv.Close)

				clientA := &session{
					cfg:   Config{Now: func() time.Time { return fixedNow }},
					admin: iamadmin.New(humanToken("tok-a"), srv.URL),
				}
				if _, _, _, err := clientA.roleFor(context.Background(), plan{p: proj, aud: ForMe, term: term7d}, "sa-1"); err != nil {
					t.Fatalf("clientA.roleFor failed: %v", err)
				}
				rbErr := clientA.rollback(context.Background(), at(stepKey, clierrors.New(clierrors.CodeAPIError, "key creation failed", "")))

				if permReads.Load() != 2 {
					t.Fatalf("D55 expected 2 RolePermissions reads (pre-write + rollback verification), got %d", permReads.Load())
				}
				if keyReads.Load() != 2 {
					t.Fatalf("D55 expected 2 AccessKeys reads (pre-write + rollback verification), got %d", keyReads.Load())
				}
				if deleteCalls.Load() != 0 {
					t.Fatalf("D55 rollback must never DELETE an existing role permission, got %d DELETE calls", deleteCalls.Load())
				}
				mu.Lock()
				gotPuts := append([]string(nil), putHistory...)
				gotExp := currentExp
				mu.Unlock()
				if len(gotPuts) != 2 || gotPuts[0] != term7d.Format(time.RFC3339) || gotPuts[1] != initialExp.Format(time.RFC3339) {
					t.Fatalf("D55 PUT history = %v, want [extend %s, restore %s]", gotPuts, term7d.Format(time.RFC3339), initialExp.Format(time.RFC3339))
				}
				if gotExp != term7d.Format(time.RFC3339) {
					t.Fatalf("D55 existing role in IAM = %s, want intact %s after 500", gotExp, term7d.Format(time.RFC3339))
				}
				if !clientA.undoLeft {
					t.Errorf("D55 expected undoLeft=true when restoring PUT returned 500")
				}

				var ce *clierrors.CLIError
				if !errors.As(rbErr, &ce) {
					t.Fatalf("D55 rollback error is not CLIError: %T %v", rbErr, rbErr)
				}

				wantItem := tUndoRoleTermNotRestored()
				wantHint := eNotCompleteUnrestoredHint("")
				for _, bad := range []string{"Удалите", "удалите", "удалить", "Delete", "delete", "Remove", "remove"} {
					if strings.Contains(ce.Hint, bad) {
						t.Errorf("D6/D55 CLI hint must not advise deletion (%q) when restoring existing role term failed: %q", bad, ce.Hint)
					}
				}

				// 1. CLI error + details.
				undone, _ := ce.Details["undone"].([]string)
				left, _ := ce.Details["left"].([]string)
				unrestored, _ := ce.Details["unrestored"].([]string)
				if slices.Contains(undone, tUndoRoleTerm()) || len(undone) != 0 {
					t.Errorf("D55 failed restoring PUT must NOT put role term in details.undone: undone=%v", undone)
				}
				if !slices.Equal(left, []string{wantItem}) {
					t.Errorf("D55 details.left = %v, want [%q]", left, wantItem)
				}
				if !slices.Equal(unrestored, []string{wantItem}) {
					t.Errorf("D55 details.unrestored = %v, want [%q]", unrestored, wantItem)
				}
				if _, hasCleanup := ce.Details["cleanup"]; hasCleanup {
					t.Errorf("D55 details.cleanup must be absent when only existing role restore failed: %v", ce.Details["cleanup"])
				}
				if !strings.Contains(ce.Message, wantItem) {
					t.Errorf("D6/D55 CLI message missing unrestored state %q: %q", wantItem, ce.Message)
				}
				if strings.Contains(ce.Message, "отменено: "+tUndoRoleTerm()) || strings.Contains(ce.Message, "rolled back: "+tUndoRoleTerm()) {
					t.Errorf("D6/D55 CLI message falsely claims role term was rolled back: %q", ce.Message)
				}
				if !strings.Contains(ce.Hint, wantHint) {
					t.Errorf("D6/D55 CLI hint = %q, want unrestored hint %q", ce.Hint, wantHint)
				}

				// 2. JSON output via output.Printer.
				var jsonBuf bytes.Buffer
				if err := output.NewWithWriter(&jsonBuf, output.ModeJSON, false).JSONError(
					clierrors.ExitCode(rbErr), clierrors.Reason(rbErr), ce.Message, ce.Hint, ce.Details,
				); err != nil {
					t.Fatalf("JSONError failed: %v", err)
				}
				var env struct {
					Error struct {
						Code    int            `json:"code"`
						Reason  string         `json:"reason"`
						Message string         `json:"message"`
						Hint    string         `json:"hint"`
						Details map[string]any `json:"details"`
					} `json:"error"`
				}
				if err := json.Unmarshal(jsonBuf.Bytes(), &env); err != nil {
					t.Fatalf("D55 invalid JSON error output: %v\n%s", err, jsonBuf.String())
				}
				if env.Error.Hint != ce.Hint {
					t.Errorf("D55 JSON hint differs from CLI hint:\njson=%q\ncli =%q", env.Error.Hint, ce.Hint)
				}
				toStrings := func(v any) []string {
					arr, _ := v.([]any)
					out := make([]string, 0, len(arr))
					for _, x := range arr {
						if s, ok := x.(string); ok {
							out = append(out, s)
						}
					}
					return out
				}
				if got := toStrings(env.Error.Details["undone"]); len(got) != 0 {
					t.Errorf("D55 JSON details.undone = %v, want empty", got)
				}
				if got := toStrings(env.Error.Details["left"]); !slices.Equal(got, []string{wantItem}) {
					t.Errorf("D55 JSON details.left = %v, want [%q]", got, wantItem)
				}
				if got := toStrings(env.Error.Details["unrestored"]); !slices.Equal(got, []string{wantItem}) {
					t.Errorf("D55 JSON details.unrestored = %v, want [%q]", got, wantItem)
				}
				if _, hasCleanup := env.Error.Details["cleanup"]; hasCleanup {
					t.Errorf("D55 JSON details.cleanup must be absent: %v", env.Error.Details["cleanup"])
				}

				// 3. HTML errorPage output.
				ep := errorPage(rbErr)
				note := ep.data.(resultData).Note
				htmlDoc := renderPage(t, ep)
				if note != wantHint {
					t.Errorf("D6/D55 HTML note = %q, want %q", note, wantHint)
				}
				for _, bad := range []string{"Удалите", "удалите", "удалить", "Delete", "delete", "Remove", "remove"} {
					if strings.Contains(note, bad) {
						t.Errorf("D6/D55 HTML note must not advise deletion (%q): %q", bad, note)
					}
				}
				if !strings.Contains(htmlDoc, stdhtml.EscapeString(wantHint)) {
					t.Errorf("D6/D55 rendered HTML missing unrestored note %q", wantHint)
				}
			})
		}
	})

	t.Run("D6_D55_mixed_unrestored_role_and_failed_key_cleanup_CLI_JSON_HTML", func(t *testing.T) {
		for _, lang := range []string{i18n.RU, i18n.EN} {
			t.Run(lang, func(t *testing.T) {
				i18n.SetLang(lang)
				var mu sync.Mutex
				currentExp := initialExp.Format(time.RFC3339)
				var putCalls atomic.Int32

				srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
					rw.Header().Set("Content-Type", "application/json")
					switch {
					case r.URL.Path == "/api/v1/roles" && r.Method == http.MethodGet:
						_, _ = rw.Write([]byte(`{"roles":[{"id":"role-admin","name":"` + auth.LoginRoleName + `","type":"ROLE_TYPE_PRODUCT"}]}`))
					case r.URL.Path == "/api/v2/serviceAccounts/sa-1/accessKeys" && r.Method == http.MethodGet:
						_, _ = rw.Write([]byte(`{"accessKeys":[]}`))
					case r.URL.Path == "/api/v3/permissions" && r.Method == http.MethodGet:
						mu.Lock()
						exp := currentExp
						mu.Unlock()
						_ = json.NewEncoder(rw).Encode(map[string]any{"permissions": []any{map[string]any{
							"id": "perm-shared", "roleName": auth.LoginRoleName, "primaryRoleId": "role-admin",
							"enabled": true, "expiresAt": exp,
						}}})
					case r.URL.Path == "/api/v3/permissions/perm-shared" && r.Method == http.MethodPut:
						var body struct{ ExpiresAt string }
						_ = json.NewDecoder(r.Body).Decode(&body)
						if putCalls.Add(1) == 1 {
							mu.Lock()
							currentExp = body.ExpiresAt
							mu.Unlock()
							_, _ = rw.Write([]byte(`{"id":"perm-shared","roleName":"` + auth.LoginRoleName + `","primaryRoleId":"role-admin","expiresAt":"` + body.ExpiresAt + `"}`))
							return
						}
						rw.WriteHeader(http.StatusInternalServerError)
						_, _ = rw.Write([]byte(`{"code":500,"message":"internal error"}`))
					default:
						rw.WriteHeader(http.StatusNotFound)
					}
				}))
				t.Cleanup(srv.Close)

				clientA := &session{
					cfg:   Config{Now: func() time.Time { return fixedNow }},
					admin: iamadmin.New(humanToken("tok-a"), srv.URL),
				}
				if _, _, _, err := clientA.roleFor(context.Background(), plan{p: proj, aud: ForMe, term: term7d}, "sa-1"); err != nil {
					t.Fatalf("clientA.roleFor failed: %v", err)
				}
				clientA.made = append(clientA.made, undo{
					what: tUndoKey(),
					do:   func(context.Context) error { return errors.New("iam 500") },
				})

				rbErr := clientA.rollback(context.Background(), at(stepKeyCheck, clierrors.New(clierrors.CodeAuthFailed, eKeyCheck(500), eIDTokenHint())))

				var ce *clierrors.CLIError
				if !errors.As(rbErr, &ce) {
					t.Fatalf("D55 rollback error is not CLIError: %T %v", rbErr, rbErr)
				}

				wantCleanup := tUndoKey()
				wantUnrestored := tUndoRoleTermNotRestored()
				wantNoDeleteRole := "Не удаляйте существующую роль"
				if lang == i18n.EN {
					wantNoDeleteRole = "Do not delete the existing role"
				}

				if strings.Contains(ce.Hint, "Удалите оставшееся") || strings.Contains(ce.Hint, "Delete what was left behind") {
					t.Errorf("D6/D55 CLI hint must not use blanket delete advice when existing role restore failed: %q", ce.Hint)
				}
				if !strings.Contains(ce.Hint, wantCleanup) || !strings.Contains(ce.Hint, wantUnrestored) || !strings.Contains(ce.Hint, wantNoDeleteRole) {
					t.Errorf("D6/D55 CLI hint must separate cleanup %q and unrestored %q with %q: %q", wantCleanup, wantUnrestored, wantNoDeleteRole, ce.Hint)
				}

				// JSON check.
				var jsonBuf bytes.Buffer
				if err := output.NewWithWriter(&jsonBuf, output.ModeJSON, false).JSONError(
					clierrors.ExitCode(rbErr), clierrors.Reason(rbErr), ce.Message, ce.Hint, ce.Details,
				); err != nil {
					t.Fatalf("JSONError failed: %v", err)
				}
				var env struct {
					Error struct {
						Hint    string         `json:"hint"`
						Details map[string]any `json:"details"`
					} `json:"error"`
				}
				if err := json.Unmarshal(jsonBuf.Bytes(), &env); err != nil {
					t.Fatalf("D55 invalid JSON error output: %v", err)
				}
				toStrings := func(v any) []string {
					arr, _ := v.([]any)
					out := make([]string, 0, len(arr))
					for _, x := range arr {
						if s, ok := x.(string); ok {
							out = append(out, s)
						}
					}
					return out
				}
				if got := toStrings(env.Error.Details["cleanup"]); !slices.Equal(got, []string{wantCleanup}) {
					t.Errorf("D55 JSON details.cleanup = %v, want [%q]", got, wantCleanup)
				}
				if got := toStrings(env.Error.Details["unrestored"]); !slices.Equal(got, []string{wantUnrestored}) {
					t.Errorf("D55 JSON details.unrestored = %v, want [%q]", got, wantUnrestored)
				}
				if got := toStrings(env.Error.Details["undone"]); len(got) != 0 {
					t.Errorf("D55 JSON details.undone = %v, want empty", got)
				}

				// HTML check.
				ep := errorPage(rbErr)
				note := ep.data.(resultData).Note
				htmlDoc := renderPage(t, ep)
				if strings.Contains(htmlDoc, "Удалите оставшееся") || strings.Contains(htmlDoc, "Delete what was left behind") {
					t.Errorf("D6/D55 HTML error page must not use blanket delete advice: %q", note)
				}
				if !strings.Contains(note, wantCleanup) || !strings.Contains(note, wantUnrestored) || !strings.Contains(note, wantNoDeleteRole) {
					t.Errorf("D6/D55 HTML note must separate cleanup %q and unrestored %q with %q: %q", wantCleanup, wantUnrestored, wantNoDeleteRole, note)
				}
				if !strings.Contains(htmlDoc, stdhtml.EscapeString(note)) {
					t.Errorf("D6/D55 rendered HTML missing note %q", note)
				}
			})
		}
	})
}

// TestLogin_D6_D55_UnconfirmedPrimaryRoleID_RefusesBeforeWrite verifies that missing,
// wrong-typed, or mixed-list missing primaryRoleId leaves preview unknown and
// refuses grant before any PUT/POST write in both permutations (D6, D55).
func TestLogin_D6_D55_UnconfirmedPrimaryRoleID_RefusesBeforeWrite(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	fixedNow := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	shortExp := fixedNow.Add(24 * time.Hour).Format(time.RFC3339)
	longExpTime := fixedNow.Add(120 * 24 * time.Hour)
	longExp := longExpTime.Format(time.RFC3339)

	noIDRow := map[string]any{"id": "perm-noid", "roleName": auth.LoginRoleName, "expiresAt": longExp, "enabled": true}
	productRow := map[string]any{"id": "perm-prod", "roleName": auth.LoginRoleName, "primaryRoleId": "role-admin", "expiresAt": shortExp, "enabled": true}
	customRow := map[string]any{"id": "perm-cust", "roleName": auth.LoginRoleName, "primaryRoleId": "role-custom", "expiresAt": longExp, "enabled": true}

	cases := []struct {
		name           string
		rawJSON        string
		wantUnconfText bool
	}{
		{
			name:           "missing primaryRoleId",
			rawJSON:        `{"permissions":[{"id":"perm-noid","roleName":"` + auth.LoginRoleName + `","expiresAt":"` + longExp + `","enabled":true}]}`,
			wantUnconfText: true,
		},
		{
			name:    "wrong type primaryRoleId number",
			rawJSON: `{"permissions":[{"id":"perm-bad","roleName":"` + auth.LoginRoleName + `","primaryRoleId":123,"expiresAt":"` + longExp + `","enabled":true}]}`,
		},
		{
			name:    "wrong type primaryRoleId bool",
			rawJSON: `{"permissions":[{"id":"perm-bad","roleName":"` + auth.LoginRoleName + `","primaryRoleId":true,"expiresAt":"` + longExp + `","enabled":true}]}`,
		},
		{
			name:    "wrong type primaryRoleId object",
			rawJSON: `{"permissions":[{"id":"perm-bad","roleName":"` + auth.LoginRoleName + `","primaryRoleId":{"id":"role-admin"},"expiresAt":"` + longExp + `","enabled":true}]}`,
		},
		{
			name:           "mixed product then missing primaryRoleId",
			rawJSON:        mustMarshalPerms(t, productRow, noIDRow),
			wantUnconfText: true,
		},
		{
			name:           "mixed missing primaryRoleId then product",
			rawJSON:        mustMarshalPerms(t, noIDRow, productRow),
			wantUnconfText: true,
		},
		{
			name:           "mixed custom then missing primaryRoleId",
			rawJSON:        mustMarshalPerms(t, customRow, noIDRow),
			wantUnconfText: true,
		},
		{
			name:           "mixed missing primaryRoleId then custom",
			rawJSON:        mustMarshalPerms(t, noIDRow, customRow),
			wantUnconfText: true,
		},
	}

	for _, lang := range []string{i18n.RU, i18n.EN} {
		t.Run(lang, func(t *testing.T) {
			i18n.SetLang(lang)
			wantUnknown := tPlanRoleUnknown(tQuoted(auth.LoginRoleDisplayName))
			wantErrSub := eRoleIdentityUnconfirmed(auth.LoginRoleDisplayName)

			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					var writes atomic.Int32
					w := newWorld(t, loginworld.Variant{
						AccountExists: true,
						Now:           func() time.Time { return fixedNow },
						BeforeAdmin: func(rw http.ResponseWriter, r *http.Request) bool {
							if r.URL.Path == "/api/v3/permissions" && r.Method == http.MethodGet {
								rw.Header().Set("Content-Type", "application/json")
								rw.WriteHeader(http.StatusOK)
								_, _ = rw.Write([]byte(tc.rawJSON))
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
					if r.err == nil {
						t.Fatalf("D55 expected refusal before write on %s, got success %+v", tc.name, r.res)
					}
					if writes.Load() != 0 {
						t.Fatalf("D55 expected 0 PUT/POST writes on %s, got %d; calls=%v", tc.name, writes.Load(), w.Calls())
					}
					if tc.wantUnconfText && !strings.Contains(r.err.Error(), wantErrSub) {
						t.Errorf("D6/D55 error = %q, want %q", r.err.Error(), wantErrSub)
					}
					planText := visibleText(regexp.MustCompile(`(?s)<div class="plan".*?</div>`).FindString(r.b.consent))
					if !strings.Contains(planText, wantUnknown) {
						t.Errorf("D6/D55 preview must show unknown role state %q:\n%s", wantUnknown, planText)
					}
					if strings.Contains(planText, day(longExpTime)) || strings.Contains(r.b.consent, "s-er-p0-me") {
						t.Errorf("D55 preview must not promise kept role or display unconfirmed date %s:\n%s", day(longExpTime), planText)
					}
				})
			}
		})
	}
}

func mustMarshalPerms(t *testing.T, rows ...map[string]any) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{"permissions": rows})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestLogin_D6_D55_SharedAccountOtherActiveKeys_RefusesExtensionBeforeWrite verifies
// that extending a shorter shared role refuses before any PUT when other active
// keys exist or AccessKeys fails, while allowing extension with only own
// rotated or expired keys, and keeping longer roles untouched (D6, D55).
func TestLogin_D6_D55_SharedAccountOtherActiveKeys_RefusesExtensionBeforeWrite(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	fixedNow := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	futureKeyExp := fixedNow.Add(15 * 24 * time.Hour).Format(time.RFC3339)
	pastKeyExp := fixedNow.Add(-1 * time.Hour).Format(time.RFC3339)

	for _, lang := range []string{i18n.RU, i18n.EN} {
		t.Run(lang, func(t *testing.T) {
			i18n.SetLang(lang)

			t.Run("other active key + shorter role refuses before PUT", func(t *testing.T) {
				var putCount atomic.Int32
				w := newWorld(t, loginworld.Variant{
					Perm: loginworld.PermShorter,
					Now:  func() time.Time { return fixedNow },
					BeforeAdmin: func(rw http.ResponseWriter, r *http.Request) bool {
						if strings.HasSuffix(r.URL.Path, "/accessKeys") && r.Method == http.MethodGet {
							rw.Header().Set("Content-Type", "application/json")
							rw.WriteHeader(http.StatusOK)
							_, _ = rw.Write([]byte(`{"accessKeys":[{"id":"ak-other","keyId":"otherkey","expiredAt":"` + futureKeyExp + `"}]}`))
							return true
						}
						if strings.HasPrefix(r.URL.Path, "/api/v3/permissions") && r.Method == http.MethodPut {
							putCount.Add(1)
						}
						return false
					},
				})
				beforePerms := w.Permissions()
				r := loginWithConfig(t, w, &browser{form: func(f url.Values) { f.Set("ttl", "30") }}, Choice{For: ForMe, Days: 30}, func(cfg *Config) {
					cfg.Now = func() time.Time { return fixedNow }
				})
				if r.err == nil {
					t.Fatalf("D55 expected refusal before PUT when other active key exists")
				}
				if putCount.Load() != 0 {
					t.Fatalf("D55 expected 0 PUT calls, got %d", putCount.Load())
				}
				afterPerms := w.Permissions()
				if len(beforePerms) != 1 || len(afterPerms) != 1 || !afterPerms[0].ExpiresAt.Equal(beforePerms[0].ExpiresAt) {
					t.Fatalf("D55 role was modified: before=%+v after=%+v", beforePerms, afterPerms)
				}
				wantMsg := eSharedRoleOtherKeys(auth.LoginRoleDisplayName, ForMe.account())
				if !strings.Contains(r.err.Error(), wantMsg) {
					t.Errorf("D6/D55 error = %q, want %q", r.err.Error(), wantMsg)
				}
				// Preview also warns about blocked extension for the 30d choice under :has().
				if !strings.Contains(r.b.consent, "s-blk-p0-me") {
					t.Errorf("D55 preview should include blocked-extension override span s-blk-p0-me")
				}
			})

			t.Run("AccessKeys failure + shorter role refuses before PUT", func(t *testing.T) {
				var putCount atomic.Int32
				w := newWorld(t, loginworld.Variant{
					Perm: loginworld.PermShorter,
					Now:  func() time.Time { return fixedNow },
					BeforeAdmin: func(rw http.ResponseWriter, r *http.Request) bool {
						if strings.HasSuffix(r.URL.Path, "/accessKeys") && r.Method == http.MethodGet {
							rw.Header().Set("Content-Type", "application/json")
							rw.WriteHeader(http.StatusForbidden)
							_, _ = rw.Write([]byte(`{"code":403,"message":"forbidden"}`))
							return true
						}
						if strings.HasPrefix(r.URL.Path, "/api/v3/permissions") && r.Method == http.MethodPut {
							putCount.Add(1)
						}
						return false
					},
				})
				beforePerms := w.Permissions()
				r := loginWithConfig(t, w, &browser{form: func(f url.Values) { f.Set("ttl", "30") }}, Choice{For: ForMe, Days: 30}, func(cfg *Config) {
					cfg.Now = func() time.Time { return fixedNow }
				})
				if r.err == nil {
					t.Fatalf("D55 expected refusal before PUT when AccessKeys fails")
				}
				if putCount.Load() != 0 {
					t.Fatalf("D55 expected 0 PUT calls on AccessKeys failure, got %d", putCount.Load())
				}
				afterPerms := w.Permissions()
				if len(beforePerms) != 1 || len(afterPerms) != 1 || !afterPerms[0].ExpiresAt.Equal(beforePerms[0].ExpiresAt) {
					t.Fatalf("D55 role was modified on AccessKeys failure: before=%+v after=%+v", beforePerms, afterPerms)
				}

				// Preview (RU/EN) must preserve the known role expiry date and NOT promise
				// extending the shared role to the 30d key date, both with and without :has().
				roleDay := day(beforePerms[0].ExpiresAt)
				key30dDay := day(keyTermUntil(fixedNow, 30))
				wantWithHas := tPlanKey(key30dDay) + tPlanRoleKeysUnknown(tQuoted(auth.LoginRoleDisplayName), roleDay)
				gotWithHas := evalPlanKeyRoleRowText(t, r.b.consent, "a-me", "t-30", "p0", true)
				if gotWithHas != wantWithHas {
					t.Errorf("D6/D55 preview with :has() on AccessKeys 403:\ngot = %q\nwant= %q", gotWithHas, wantWithHas)
				}
				if strings.Count(gotWithHas, key30dDay) != 1 {
					t.Errorf("D6/D55 preview with :has() falsely promised key date %s as role expiry: %q", key30dDay, gotWithHas)
				}
				gotNoHas := evalPlanKeyRoleRowText(t, r.b.consent, "a-me", "t-30", "p0", false)
				wantNoHas := tPlanKey(key30dDay) + tPlanRoleFallback(tQuoted(auth.LoginRoleDisplayName))
				if gotNoHas != wantNoHas {
					t.Errorf("D6/D55 preview without :has() on AccessKeys 403:\ngot = %q\nwant= %q", gotNoHas, wantNoHas)
				}
				if strings.Count(gotNoHas, key30dDay) != 1 {
					t.Errorf("D6/D55 preview without :has() falsely promised key date %s as role expiry: %q", key30dDay, gotNoHas)
				}

				// Grant refusal must preserve specialized AccessKeys-read error (not generic forbidden).
				var ce *clierrors.CLIError
				if !errors.As(r.err, &ce) {
					t.Fatalf("D55 expected CLIError on AccessKeys 403, got %T %v", r.err, r.err)
				}
				if clierrors.Reason(r.err) != clierrors.CodeAPIError {
					t.Errorf("D55 outer reason = %q, want %q (not AUTH_FAILED)", clierrors.Reason(r.err), clierrors.CodeAPIError)
				}
				if clierrors.ExitCode(r.err) != clierrors.ExitAPI {
					t.Errorf("D55 exit code = %d, want %d (ExitAPI, not ExitAuth)", clierrors.ExitCode(r.err), clierrors.ExitAPI)
				}
				if gotStatus, _ := ce.Details["http_status"].(int); gotStatus != http.StatusForbidden {
					t.Errorf("D55 details.http_status = %v, want 403", ce.Details["http_status"])
				}
				if ce.Details["step"] != stepPermission {
					t.Errorf("D55 details.step = %v, want %q", ce.Details["step"], stepPermission)
				}
				wantReasonSub := "could not read its access keys"
				if lang == i18n.RU {
					wantReasonSub = "не удалось прочитать список ключей доступа"
				}
				if !strings.Contains(ce.Message, wantReasonSub) {
					t.Errorf("D6/D55 error message = %q, want %q", ce.Message, wantReasonSub)
				}
				if strings.Contains(ce.Message, eForbidden("proj")) {
					t.Errorf("D6/D55 error message was overwritten by generic forbidden: %q", ce.Message)
				}
				wantHint := eSharedRoleExtendHint(beforePerms[0].ExpiresAt)
				if ce.Hint != wantHint {
					t.Errorf("D6/D55 hint =\ngot = %q\nwant= %q", ce.Hint, wantHint)
				}
			})
		})
	}

	t.Run("only expired other key or own rotated key allows extension", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			keys string
			prev *Previous
		}{
			{
				name: "expired other key",
				keys: `{"accessKeys":[{"id":"ak-exp","keyId":"expkey","expiredAt":"` + pastKeyExp + `"}]}`,
			},
			{
				name: "own rotated key",
				keys: `{"accessKeys":[{"id":"ak-own","keyId":"ownkey","expiredAt":"` + futureKeyExp + `"}]}`,
				prev: &Previous{AccessKeyID: "ak-own", KeyID: "ownkey"},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				w := newWorld(t, loginworld.Variant{
					Perm: loginworld.PermShorter,
					Now:  func() time.Time { return fixedNow },
					BeforeAdmin: func(rw http.ResponseWriter, r *http.Request) bool {
						if strings.HasSuffix(r.URL.Path, "/accessKeys") && r.Method == http.MethodGet {
							rw.Header().Set("Content-Type", "application/json")
							rw.WriteHeader(http.StatusOK)
							_, _ = rw.Write([]byte(tc.keys))
							return true
						}
						return false
					},
				})
				if tc.prev != nil {
					accs := w.Accounts()
					tc.prev.ServiceAccountID = accs[0].ID
				}
				b := &browser{t: t, w: w, ended: make(chan struct{}), form: func(f url.Values) { f.Set("ttl", "30") }}
				var out bytes.Buffer
				st := &memStore{prev: tc.prev}
				cfg := worldConfig(w, &out, b.open)
				cfg.Now = func() time.Time { return fixedNow }
				cfg.IntentDir = filepath.Join(t.TempDir(), "intents")
				res, err := Login(context.Background(), cfg, Choice{For: ForMe, Days: 30}, st)
				<-b.ended
				if err != nil {
					t.Fatalf("D55 expected extension to succeed with %s, got: %v", tc.name, err)
				}
				if res.RoleKept || !res.RoleExpiresAt.Equal(keyTermUntil(fixedNow, 30)) {
					t.Fatalf("D55 expected extended 30d role, got %+v", res)
				}
			})
		}
	})
}

// TestLogin_D6_D55_ConsentStateChangedBetweenPreviewAndGrant_RefusesBeforeWrite
// verifies that removing a promised kept role or crossing calendar midnight
// between showing the consent page and clicking Grant refuses before any
// POST/PUT write (D6, D55).
func TestLogin_D6_D55_ConsentStateChangedBetweenPreviewAndGrant_RefusesBeforeWrite(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	for _, lang := range []string{i18n.RU, i18n.EN} {
		t.Run(lang, func(t *testing.T) {
			i18n.SetLang(lang)

			t.Run("unbounded role removed between preview and grant: 0 writes and honest refusal", func(t *testing.T) {
				fixedNow := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
				var roleRemoved atomic.Bool
				var writes atomic.Int32

				w := newWorld(t, loginworld.Variant{
					Perm: loginworld.PermForever,
					Now:  func() time.Time { return fixedNow },
					BeforeAdmin: func(rw http.ResponseWriter, r *http.Request) bool {
						if r.URL.Path == "/api/v3/permissions" && r.Method == http.MethodGet && roleRemoved.Load() {
							rw.Header().Set("Content-Type", "application/json")
							rw.WriteHeader(http.StatusOK)
							_, _ = rw.Write([]byte(`{"permissions":[]}`))
							return true
						}
						if strings.HasPrefix(r.URL.Path, "/api/v3/permissions") && (r.Method == http.MethodPost || r.Method == http.MethodPut) {
							writes.Add(1)
						}
						return false
					},
				})

				r := loginWithConfig(t, w, &browser{form: func(f url.Values) {
					roleRemoved.Store(true)
					f.Set("ttl", "7")
				}}, Choice{For: ForMe, Days: 7}, func(cfg *Config) {
					cfg.Now = func() time.Time { return fixedNow }
				})
				if r.err == nil {
					t.Fatalf("D55 expected refusal when unbounded role disappeared before grant")
				}
				if writes.Load() != 0 {
					t.Fatalf("D55 expected 0 POST/PUT writes, got %d; calls=%v", writes.Load(), w.Calls())
				}
				if !strings.Contains(r.err.Error(), eConsentPlanChanged()) {
					t.Errorf("D6/D55 error = %q, want %q", r.err.Error(), eConsentPlanChanged())
				}
			})

			t.Run("delay across midnight boundary between preview and grant: 0 writes and honest refusal", func(t *testing.T) {
				beforeMidnight := time.Date(2026, 12, 7, 23, 59, 50, 0, time.Local)
				afterMidnight := time.Date(2026, 12, 8, 0, 0, 10, 0, time.Local)
				var mu sync.Mutex
				curNow := beforeMidnight
				nowFn := func() time.Time {
					mu.Lock()
					defer mu.Unlock()
					return curNow
				}
				var writes atomic.Int32

				w := newWorld(t, loginworld.Variant{
					// Existing role expires 7d+5s after beforeMidnight (kept in preview, shorter after midnight!).
					PermExpiresIn: 7*24*time.Hour + 5*time.Second,
					Now:           nowFn,
					BeforeAdmin: func(rw http.ResponseWriter, r *http.Request) bool {
						if strings.HasPrefix(r.URL.Path, "/api/v3/permissions") && (r.Method == http.MethodPost || r.Method == http.MethodPut) {
							writes.Add(1)
						}
						return false
					},
				})

				r := loginWithConfig(t, w, &browser{form: func(f url.Values) {
					mu.Lock()
					curNow = afterMidnight
					mu.Unlock()
					f.Set("ttl", "7")
				}}, Choice{For: ForMe, Days: 7}, func(cfg *Config) {
					cfg.Now = nowFn
				})
				if r.err == nil {
					t.Fatalf("D55 expected refusal across calendar midnight boundary")
				}
				if writes.Load() != 0 {
					t.Fatalf("D55 expected 0 POST/PUT writes across midnight boundary, got %d; calls=%v", writes.Load(), w.Calls())
				}
				if !strings.Contains(r.err.Error(), eConsentPlanChanged()) {
					t.Errorf("D6/D55 error = %q, want %q", r.err.Error(), eConsentPlanChanged())
				}
			})
		})
	}
}

// TestLogin_D6_D55_ConsentPageProgressiveEnhancement_WithAndWithoutHas parses
// generated consentPage HTML and evaluates display rules respecting hidden
// ancestors both WITHOUT @supports selector(:has(*)) and WITH :has() (D6, D55).
func TestLogin_D6_D55_ConsentPageProgressiveEnhancement_WithAndWithoutHas(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	fixedNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	role30d := time.Date(2027, 1, 9, 12, 0, 0, 0, time.UTC)
	key7dDay := day(keyTermUntil(fixedNow, 7))
	role30dDay := day(role30d)

	for _, lang := range []string{i18n.RU, i18n.EN} {
		t.Run(lang, func(t *testing.T) {
			i18n.SetLang(lang)

			for _, sc := range []struct {
				name            string
				meRole          existingRole
				wantWithHasRole string
			}{
				{
					name:            "finite longer role (7d key vs 30d role)",
					meRole:          existingRole{Checked: true, ExpiresAt: role30d},
					wantWithHasRole: tPlanExistingRole(tQuoted(auth.LoginRoleDisplayName), role30dDay, false),
				},
				{
					name:            "unbounded role (7d key vs unbounded role)",
					meRole:          existingRole{Checked: true, Unbounded: true},
					wantWithHasRole: tPlanExistingRole(tQuoted(auth.LoginRoleDisplayName), tUnbounded(), true),
				},
			} {
				t.Run(sc.name, func(t *testing.T) {
					s := &session{
						cfg:    Config{Now: func() time.Time { return fixedNow }},
						choice: Choice{For: ForMe, Days: 7},
						projects: []project{{
							ID: "p-0", Name: "alpha", Customer: "c1", CustomerName: "Org", Allowed: true,
							ExistingRoles: map[Audience]existingRole{
								ForMe:    sc.meRole,
								ForAgent: {Checked: true},
							},
						}},
					}
					doc := renderPage(t, consentPage(s))

					// 1. WITHOUT :has() (rules inside @supports selector(:has(*)) disabled).
					noHas := evalPlanKeyRoleRowText(t, doc, "a-me", "t-7", "p0", false)
					wantKeyPrefix := tPlanKey(key7dDay)
					wantFallback := tPlanRoleFallback(tQuoted(auth.LoginRoleDisplayName))
					if !strings.HasPrefix(noHas, wantKeyPrefix) {
						t.Errorf("D6/D55 without :has(): row %q does not start with %q", noHas, wantKeyPrefix)
					}
					if strings.HasSuffix(strings.TrimSpace(noHas), ";") {
						t.Errorf("D6/D55 without :has(): row is truncated at semicolon: %q", noHas)
					}
					if !strings.Contains(noHas, wantFallback) {
						t.Errorf("D6/D55 without :has(): row %q lacks neutral fallback %q", noHas, wantFallback)
					}
					// Must NEVER display the 7d key date as the role's date!
					if strings.Count(noHas, key7dDay) != 1 {
						t.Errorf("D6/D55 without :has(): key date %q appeared %d times in %q (false role date)", key7dDay, strings.Count(noHas, key7dDay), noHas)
					}

					// 2. WITH :has() (@supports selector(:has(*)) active).
					withHas := evalPlanKeyRoleRowText(t, doc, "a-me", "t-7", "p0", true)
					if !strings.HasPrefix(withHas, wantKeyPrefix) {
						t.Errorf("D6/D55 with :has(): row %q does not start with %q", withHas, wantKeyPrefix)
					}
					if !strings.Contains(withHas, sc.wantWithHasRole) {
						t.Errorf("D6/D55 with :has(): row %q lacks specialized role text %q", withHas, sc.wantWithHasRole)
					}
					if strings.Contains(withHas, wantFallback) {
						t.Errorf("D6/D55 with :has(): row %q still shows fallback %q", withHas, wantFallback)
					}
				})
			}
		})
	}
}

// evalPlanKeyRoleRowText evaluates CSS display rules on the second .plan .row
// (the key + shared role line), respecting hidden ancestors, both with and
// without @supports selector(:has(*)) rules enabled.
func evalPlanKeyRoleRowText(t *testing.T, doc, checkedAud, checkedTTL, selectedProj string, supportHas bool) string {
	t.Helper()
	styleStart := strings.Index(doc, "<style>")
	styleEnd := strings.Index(doc, "</style>")
	if styleStart < 0 || styleEnd < styleStart {
		t.Fatalf("consent HTML missing <style> block")
	}
	cssText := doc[styleStart+len("<style>") : styleEnd]

	type displayRule struct {
		selector string
		display  string
	}
	var activeRules []displayRule
	parseRules := func(block string) {
		for _, m := range regexp.MustCompile(`(?s)([^{}]+)\{([^{}]*)\}`).FindAllStringSubmatch(block, -1) {
			dm := regexp.MustCompile(`(?:^|;)\s*display\s*:\s*([a-z-]+)`).FindStringSubmatch(m[2])
			if dm == nil {
				continue
			}
			for _, sel := range strings.Split(m[1], ",") {
				sel = strings.TrimSpace(sel)
				if j := strings.LastIndex(sel, "*/"); j >= 0 {
					sel = strings.TrimSpace(sel[j+2:])
				}
				if sel == "" {
					continue
				}
				if !supportHas && strings.Contains(sel, ":has(") {
					continue
				}
				activeRules = append(activeRules, displayRule{selector: sel, display: dm[1]})
			}
		}
	}

	// Split out @supports selector(:has(*)) { ... } blocks so !supportHas drops them cleanly.
	rem := cssText
	const supPrefix = "@supports selector(:has(*))"
	for {
		idx := strings.Index(rem, supPrefix)
		if idx < 0 {
			parseRules(rem)
			break
		}
		parseRules(rem[:idx])
		open := strings.IndexByte(rem[idx:], '{')
		if open < 0 {
			break
		}
		open += idx
		depth, end := 0, -1
		for i := open; i < len(rem); i++ {
			if rem[i] == '{' {
				depth++
			} else if rem[i] == '}' {
				depth--
				if depth == 0 {
					end = i
					break
				}
			}
		}
		if end < 0 {
			break
		}
		if supportHas {
			parseRules(rem[open+1 : end])
		}
		rem = rem[end+1:]
	}

	// Compute display for an element with the given class list inside .cbody.
	matchesState := func(sel string, classes map[string]bool) bool {
		// Split last space-separated token as the target element's class selector.
		fields := strings.Fields(sel)
		if len(fields) == 0 {
			return false
		}
		target := fields[len(fields)-1]
		if !strings.HasPrefix(target, ".") {
			return false
		}
		for _, c := range strings.Split(target[1:], ".") {
			if !classes[c] {
				return false
			}
		}
		prefix := strings.Join(fields[:len(fields)-1], " ")
		if prefix == "" {
			return true
		}
		for _, m := range regexp.MustCompile(`#(a-[a-z]+):checked`).FindAllStringSubmatch(prefix, -1) {
			if m[1] != checkedAud {
				return false
			}
		}
		for _, m := range regexp.MustCompile(`#(t-\d+):checked`).FindAllStringSubmatch(prefix, -1) {
			if m[1] != checkedTTL {
				return false
			}
		}
		for _, m := range regexp.MustCompile(`:has\(#(p\d+):checked\)`).FindAllStringSubmatch(prefix, -1) {
			if m[1] != selectedProj {
				return false
			}
		}
		if strings.Contains(prefix, "select option:not") && selectedProj == "" {
			return false
		}
		return true
	}

	isHidden := func(classes map[string]bool) bool {
		disp := "inline"
		for _, r := range activeRules {
			if matchesState(r.selector, classes) {
				disp = r.display
			}
		}
		return disp == "none"
	}

	// Locate the .plan block and extract the second .rt span (key + role row).
	planIdx := strings.Index(doc, `<div class="plan"`)
	if planIdx < 0 {
		t.Fatalf("consent HTML missing .plan")
	}
	planHTML := doc[planIdx:]
	if end := strings.Index(planHTML, `</div>`); end > 0 {
		planHTML = planHTML[:end]
	}
	rtMatches := regexp.MustCompile(`(?s)<span class="rt">(.*?)</span><span class="q"`).FindAllStringSubmatch(planHTML, -1)
	if len(rtMatches) < 2 {
		t.Fatalf("expected at least 2 .rt spans in .plan, got %d:\n%s", len(rtMatches), planHTML)
	}
	rowHTML := rtMatches[1][1]

	// Walk tags and text inside rowHTML with an ancestor visibility stack.
	var out strings.Builder
	type frame struct{ hidden bool }
	stack := []frame{{hidden: false}}
	classRe := regexp.MustCompile(`class="([^"]*)"`)
	for i := 0; i < len(rowHTML); {
		lt := strings.IndexByte(rowHTML[i:], '<')
		if lt < 0 {
			if !stack[len(stack)-1].hidden {
				out.WriteString(stdhtml.UnescapeString(rowHTML[i:]))
			}
			break
		}
		if lt > 0 && !stack[len(stack)-1].hidden {
			out.WriteString(stdhtml.UnescapeString(rowHTML[i : i+lt]))
		}
		gt := strings.IndexByte(rowHTML[i+lt:], '>')
		if gt < 0 {
			break
		}
		tag := rowHTML[i+lt+1 : i+lt+gt]
		i += lt + gt + 1
		if strings.HasPrefix(tag, "/") {
			if len(stack) > 1 {
				stack = stack[:len(stack)-1]
			}
			continue
		}
		if strings.HasSuffix(tag, "/") {
			continue
		}
		parentHidden := stack[len(stack)-1].hidden
		elemHidden := parentHidden
		if !elemHidden {
			classes := map[string]bool{}
			if cm := classRe.FindStringSubmatch(tag); cm != nil {
				for _, c := range strings.Fields(cm[1]) {
					classes[c] = true
				}
			}
			if len(classes) > 0 && isHidden(classes) {
				elemHidden = true
			}
		}
		stack = append(stack, frame{hidden: elemHidden})
	}
	return strings.Join(strings.Fields(out.String()), " ")
}
