// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package login

import (
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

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
