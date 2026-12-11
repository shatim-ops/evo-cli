// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/auth"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/output"
)

// TestWhoami_D6_D13_D14_D55_ServiceAccount verifies MCP whoami service_account
// reporting across login profiles, legacy profiles, and env overrides
// (D6, D13/D14, D55).
func TestWhoami_D6_D13_D14_D55_ServiceAccount(t *testing.T) {
	t.Setenv(config.EnvConfigDir, t.TempDir())

	profiles := map[string]config.Credentials{
		"me": {
			KeyID: "pers0000key0001", Secret: "super-secret-me-1",
			Login: &config.LoginKey{ServiceAccountID: "sa-1", ServiceAccountName: "evo", AccessKeyID: "ak-1", Audience: "me"},
		},
		"agent": {
			KeyID: "agnt0000key0002", Secret: "super-secret-agent-2",
			Login: &config.LoginKey{ServiceAccountID: "sa-2", ServiceAccountName: "evo-agent", AccessKeyID: "ak-2", Audience: "agent"},
		},
		"recorded-overrides-audience-me": {
			KeyID: "recm0000key0006", Secret: "super-secret-recm-6",
			Login: &config.LoginKey{ServiceAccountID: "sa-6", ServiceAccountName: "recorded-name", AccessKeyID: "ak-6", Audience: "me"},
		},
		"recorded-overrides-audience-agent": {
			KeyID: "reca0000key0007", Secret: "super-secret-reca-7",
			Login: &config.LoginKey{ServiceAccountID: "sa-7", ServiceAccountName: "custom-agent-sa", AccessKeyID: "ak-7", Audience: "agent"},
		},
		"legacy-me": {
			KeyID: "legm0000key0003", Secret: "super-secret-legacy-me-3",
			Login: &config.LoginKey{ServiceAccountID: "sa-1", AccessKeyID: "ak-3", Audience: "me"},
		},
		"legacy-agent": {
			KeyID: "lega0000key0004", Secret: "super-secret-legacy-agent-4",
			Login: &config.LoginKey{ServiceAccountID: "sa-2", AccessKeyID: "ak-4", Audience: "agent"},
		},
		"v192-legacy": {
			KeyID: "v1920000key0008", Secret: "super-secret-v192-8",
			Login: &config.LoginKey{
				ServiceAccountID: "sa-192",
				AccessKeyID:      "ak-192",
				Role:             "project_admin",
				LoggedInAs:       "user@example.com",
				LoginAt:          "2026-11-10T08:00:00Z",
			},
		},
		"configure": {
			KeyID: "conf0000key0005", Secret: "super-secret-conf-5",
		},
	}
	for name, creds := range profiles {
		if err := config.SaveProfile(name, config.Profile{ProjectID: rolesProject}, creds); err != nil {
			t.Fatal(err)
		}
	}

	old := httpretry.DefaultBase
	httpretry.DefaultBase = &rolesWorld{perms: `[]`}
	t.Cleanup(func() { httpretry.DefaultBase = old })

	for _, tc := range []struct {
		name        string
		profile     string
		env         map[string]string
		manualCfg   *config.Config
		wantAccount string
		secret      string
	}{
		{
			name:        "me login profile",
			profile:     "me",
			wantAccount: "evo",
			secret:      "super-secret-me-1",
		},
		{
			name:        "agent login profile",
			profile:     "agent",
			wantAccount: "evo-agent",
			secret:      "super-secret-agent-2",
		},
		{
			name:        "recorded service_account_name wins over me audience",
			profile:     "recorded-overrides-audience-me",
			wantAccount: "recorded-name",
			secret:      "super-secret-recm-6",
		},
		{
			name:        "recorded service_account_name wins over agent audience",
			profile:     "recorded-overrides-audience-agent",
			wantAccount: "custom-agent-sa",
			secret:      "super-secret-reca-7",
		},
		{
			name:        "legacy me profile without service_account_name",
			profile:     "legacy-me",
			wantAccount: "evo",
			secret:      "super-secret-legacy-me-3",
		},
		{
			name:        "legacy agent profile without service_account_name",
			profile:     "legacy-agent",
			wantAccount: "evo-agent",
			secret:      "super-secret-legacy-agent-4",
		},
		{
			name:    "v1.9.2 profile with service_account_id only omits service_account",
			profile: "v192-legacy",
			secret:  "super-secret-v192-8",
		},
		{
			name:    "configure profile has no service_account",
			profile: "configure",
			secret:  "super-secret-conf-5",
		},
		{
			name:    "env key overriding login profile has no service_account",
			profile: "me",
			env:     map[string]string{"CLOUDRU_KEY_ID": "envk0000key9999", "CLOUDRU_SECRET": "super-secret-env-9"},
			secret:  "super-secret-env-9",
		},
		{
			name:    "named env key matching login key id still has no service_account",
			profile: "me",
			env:     map[string]string{"CLOUDRU_KEY_ID": "pers0000key0001", "CLOUDRU_KEY_SECRET": "super-secret-me-1"},
			secret:  "super-secret-me-1",
		},
		{
			name: "missing profile omits service_account",
			manualCfg: &config.Config{
				Profile: "nosuch", KeyID: "pers0000key0001", Secret: "super-secret-me-1",
				KeyOrigin: config.OriginProfile, ProjectID: rolesProject, ProjectOrigin: config.OriginProfile,
			},
			secret: "super-secret-me-1",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			var cfg config.Config
			if tc.manualCfg != nil {
				cfg = *tc.manualCfg
			} else {
				var err error
				cfg, _, err = config.ResolveWithSources(config.Options{Profile: tc.profile})
				if err != nil {
					t.Fatalf("ResolveWithSources(%q): %v", tc.profile, err)
				}
			}
			r := New(func(map[string]any) (*engine.Engine, error) {
				var buf bytes.Buffer
				return &engine.Engine{
					Config:  cfg,
					Auth:    subToken{"sa-1"},
					Printer: output.NewWithWriter(&buf, output.ModeText, false),
				}, nil
			})
			r.SetStateDir(t.TempDir())
			m, text, isErr := callNamed(t, r, "whoami", map[string]any{})
			if isErr {
				t.Fatalf("whoami failed: %s", text)
			}
			if strings.Contains(text, tc.secret) {
				t.Errorf("whoami leaked secret in response: %s", text)
			}
			got, has := m["service_account"]
			if tc.wantAccount == "" {
				if has {
					t.Errorf("D13/D14/D55 service_account = %v, want field omitted", got)
				}
				return
			}
			if !has || got != tc.wantAccount {
				t.Errorf("D13/D14/D55 service_account = %v (present=%v), want %q", got, has, tc.wantAccount)
			}
		})
	}
}

type hookToken struct {
	sub    string
	onCall func()
}

func (h hookToken) Token(ctx context.Context) (auth.Token, error) {
	if h.onCall != nil {
		h.onCall()
	}
	return (subToken{sub: h.sub}).Token(ctx)
}

// TestWhoami_D13_D14_D55_ServiceAccount_ProfileRotationSameMaskDoesNotMisattribute
// verifies that concurrent profile rotation with matching key masks never
// misattributes service_account in whoami (D13/D14, D55).
func TestWhoami_D13_D14_D55_ServiceAccount_ProfileRotationSameMaskDoesNotMisattribute(t *testing.T) {
	old := httpretry.DefaultBase
	httpretry.DefaultBase = &rolesWorld{perms: `[]`}
	t.Cleanup(func() { httpretry.DefaultBase = old })

	for _, tc := range []struct {
		name        string
		initial     config.Credentials
		rotated     config.Credentials
		wantAccount string
	}{
		{
			name: "long key ids with identical mask keep original login account",
			initial: config.Credentials{
				KeyID: "same1111aaaa9999", Secret: "secret-old-1",
				Login: &config.LoginKey{ServiceAccountID: "sa-1", ServiceAccountName: "evo", AccessKeyID: "ak-1", Audience: "me"},
			},
			rotated: config.Credentials{
				KeyID: "same2222bbbb9999", Secret: "secret-new-2",
				Login: &config.LoginKey{ServiceAccountID: "sa-2", ServiceAccountName: "evo-agent", AccessKeyID: "ak-2", Audience: "agent"},
			},
			wantAccount: "evo",
		},
		{
			name: "short key ids (<=8 chars, both mask to ****) keep original login account",
			initial: config.Credentials{
				KeyID: "short-1", Secret: "secret-short-1",
				Login: &config.LoginKey{ServiceAccountID: "sa-1", ServiceAccountName: "evo", AccessKeyID: "ak-1", Audience: "me"},
			},
			rotated: config.Credentials{
				KeyID: "short-2", Secret: "secret-short-2",
				Login: &config.LoginKey{ServiceAccountID: "sa-2", ServiceAccountName: "evo-agent", AccessKeyID: "ak-2", Audience: "agent"},
			},
			wantAccount: "evo",
		},
		{
			name: "configure key rotated to same-mask login profile still omits service_account",
			initial: config.Credentials{
				KeyID: "short-1", Secret: "secret-conf-1",
			},
			rotated: config.Credentials{
				KeyID: "short-2", Secret: "secret-login-2",
				Login: &config.LoginKey{ServiceAccountID: "sa-2", ServiceAccountName: "evo-agent", AccessKeyID: "ak-2", Audience: "agent"},
			},
			wantAccount: "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(config.EnvConfigDir, t.TempDir())
			if config.MaskKeyID(tc.initial.KeyID) != config.MaskKeyID(tc.rotated.KeyID) {
				t.Fatalf("test setup error: masks differ (%q vs %q)", config.MaskKeyID(tc.initial.KeyID), config.MaskKeyID(tc.rotated.KeyID))
			}
			if tc.initial.KeyID == tc.rotated.KeyID {
				t.Fatalf("test setup error: full key IDs must differ")
			}
			if err := config.SaveProfile("shared", config.Profile{ProjectID: rolesProject}, tc.initial); err != nil {
				t.Fatal(err)
			}
			cfg, _, err := config.ResolveWithSources(config.Options{Profile: "shared"})
			if err != nil {
				t.Fatal(err)
			}
			r := New(func(map[string]any) (*engine.Engine, error) {
				var buf bytes.Buffer
				return &engine.Engine{
					Config: cfg,
					Auth: hookToken{
						sub: "sa-1",
						onCall: func() {
							// Simulate concurrent profile rotation after config resolution
							// and before whoami builds its answer.
							if err := config.SaveProfile("shared", config.Profile{ProjectID: rolesProject}, tc.rotated); err != nil {
								t.Errorf("rotate profile: %v", err)
							}
						},
					},
					Printer: output.NewWithWriter(&buf, output.ModeText, false),
				}, nil
			})
			r.SetStateDir(t.TempDir())
			m, text, isErr := callNamed(t, r, "whoami", map[string]any{})
			if isErr {
				t.Fatalf("whoami failed: %s", text)
			}
			if gotKey, _ := m["key_id"].(string); gotKey != config.MaskKeyID(tc.initial.KeyID) {
				t.Errorf("key_id = %q, want %q", gotKey, config.MaskKeyID(tc.initial.KeyID))
			}
			got, has := m["service_account"]
			if tc.wantAccount == "" {
				if has {
					t.Errorf("D13/D14/D55 service_account = %v, want omitted after same-mask rotation", got)
				}
				return
			}
			if !has || got != tc.wantAccount {
				t.Errorf("D13/D14/D55 service_account = %v (present=%v), want %q (must not misattribute rotated profile)", got, has, tc.wantAccount)
			}
		})
	}
}
