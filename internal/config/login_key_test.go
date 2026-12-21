// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package config

import "testing"

// A key set by evo configure (or any way but evo login) drops what evo
// login knew of the key before: logout must not delete a key by an id that
// is no longer the profile's (R-25).
func TestCredentials_ForKeyDropsTheLoginOfAnotherKey(t *testing.T) {
	c := Credentials{KeyID: "k1", Secret: "s1", Login: &LoginKey{ServiceAccountID: "sa", AccessKeyID: "ak"}}
	c.ForKey("k1", "s2")
	if c.Login == nil {
		t.Fatal("the same key dropped its login")
	}
	c.ForKey("k2", "s3")
	if c.Login != nil || c.KeyID != "k2" || c.Secret != "s3" {
		t.Fatalf("another key kept the login: %+v", c)
	}
}

func TestPersonalLoginMatchesEffectiveCredentials(t *testing.T) {
	isolate(t)
	for _, test := range []struct {
		name, audience string
		mutate         func(*Credentials)
		env            map[string]string
		personal       bool
	}{
		{name: "confirmed", audience: "me", personal: true},
		{name: "unconfirmed"},
		{name: "shared", audience: "shared"},
		{name: "replaced ID", audience: "me", mutate: func(c *Credentials) { c.KeyID = "other" }},
		{name: "replaced secret", audience: "me", mutate: func(c *Credentials) { c.Secret = "fixture-secret-replaced" }},
		{name: "rotated back", audience: "me", mutate: func(c *Credentials) { c.ForKey(c.KeyID, "other"); c.ForKey(c.KeyID, "test-secret") }},
		{name: "environment pair", audience: "me", env: map[string]string{"CLOUDRU_KEY_ID": "test-id", "CLOUDRU_SECRET": "test-secret"}},
		{name: "alternate spelling", audience: "me", env: map[string]string{"CLOUDRU_KEY_ID": "test-id", "CLOUDRU_KEY_SECRET": "test-secret"}},
		{name: "service account", audience: "me", env: map[string]string{"EVOLUTION_SERVICE_ACCOUNT_KEY_ID": "test-id", "EVOLUTION_SERVICE_ACCOUNT_KEY_SECRET": "test-secret"}},
		{name: "legacy variable", audience: "me", env: map[string]string{"CLOUDRU_API_KEY": "test-id:test-secret"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := Credentials{KeyID: "test-id", Secret: "test-secret", Login: &LoginKey{}}
			if test.audience != "" {
				c.BindLoginAudience(DefaultProfile, test.audience)
			}
			if test.mutate != nil {
				test.mutate(&c)
			}
			if err := SaveProfile(DefaultProfile, Profile{}, c); err != nil {
				t.Fatal(err)
			}
			for k, v := range test.env {
				t.Setenv(k, v)
			}
			cfg, _, err := ResolveWithSources(Options{})
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.PersonalLoginBinding() != ""; got != test.personal {
				t.Errorf("personal = %t, want %t", got, test.personal)
			}
		})
	}
}

// TestLoginKey_AccountName_RecordedLegacyAndV192 verifies login metadata account
// attribution (D55, D13/D14): recorded service_account_name takes precedence
// over audience fallback, and v1.9.2 profiles without either omit the name.
func TestLoginKey_AccountName_RecordedLegacyAndV192(t *testing.T) {
	for _, tc := range []struct {
		name string
		key  *LoginKey
		want string
	}{
		{
			name: "nil login key",
			key:  nil,
			want: "",
		},
		{
			name: "recorded service_account_name takes precedence over me audience",
			key:  &LoginKey{ServiceAccountID: "sa-1", ServiceAccountName: "recorded-name", AccessKeyID: "ak-1", Audience: "me"},
			want: "recorded-name",
		},
		{
			name: "recorded service_account_name takes precedence over agent audience",
			key:  &LoginKey{ServiceAccountID: "sa-2", ServiceAccountName: "custom-agent-sa", AccessKeyID: "ak-2", Audience: "agent"},
			want: "custom-agent-sa",
		},
		{
			name: "recorded service_account_name without audience",
			key:  &LoginKey{ServiceAccountID: "sa-3", ServiceAccountName: "recorded-only", AccessKeyID: "ak-3"},
			want: "recorded-only",
		},
		{
			name: "audience me fallback without service_account_name",
			key:  &LoginKey{ServiceAccountID: "sa-1", AccessKeyID: "ak-1", Audience: "me"},
			want: "evo",
		},
		{
			name: "audience agent fallback without service_account_name",
			key:  &LoginKey{ServiceAccountID: "sa-2", AccessKeyID: "ak-2", Audience: "agent"},
			want: "evo-agent",
		},
		{
			name: "v1.9.2 profile with service_account_id only (no name, no audience)",
			key: &LoginKey{
				ServiceAccountID: "sa-192",
				AccessKeyID:      "ak-192",
				Role:             "project_admin",
				LoggedInAs:       "user@example.com",
				LoginAt:          "2026-11-10T08:00:00Z",
			},
			want: "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.key.AccountName(); got != tc.want {
				t.Errorf("D55 AccountName() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestResolve_ServiceAccountName_LoadedWithProfileAndClearedByEnv verifies that
// profile resolution binds service_account_name atomically with profile keys
// and clears it on any environment key override (D55, D13/D14).
func TestResolve_ServiceAccountName_LoadedWithProfileAndClearedByEnv(t *testing.T) {
	isolate(t)
	if err := SaveProfile(DefaultProfile, Profile{ProjectID: "00000000-0000-4000-8000-000000000001"}, Credentials{
		KeyID:  "prof0000key0001",
		Secret: "prof-secret-1",
		Login: &LoginKey{
			ServiceAccountID:   "sa-1",
			ServiceAccountName: "recorded-name",
			AccessKeyID:        "ak-1",
			Audience:           "me",
		},
	}); err != nil {
		t.Fatal(err)
	}

	t.Run("profile loads service account name atomically with key", func(t *testing.T) {
		cfg, _, err := ResolveWithSources(Options{})
		if err != nil {
			t.Fatal(err)
		}
		if cfg.ServiceAccountName != "recorded-name" {
			t.Errorf("D55/D13 ServiceAccountName = %q, want %q", cfg.ServiceAccountName, "recorded-name")
		}
	})

	for name, env := range map[string]map[string]string{
		"CLOUDRU_KEY_ID and CLOUDRU_SECRET":           {"CLOUDRU_KEY_ID": "prof0000key0001", "CLOUDRU_SECRET": "prof-secret-1"},
		"CLOUDRU_KEY_ID and CLOUDRU_KEY_SECRET":       {"CLOUDRU_KEY_ID": "prof0000key0001", "CLOUDRU_KEY_SECRET": "prof-secret-1"},
		"EVOLUTION_SERVICE_ACCOUNT_KEY_ID and SECRET": {"EVOLUTION_SERVICE_ACCOUNT_KEY_ID": "prof0000key0001", "EVOLUTION_SERVICE_ACCOUNT_KEY_SECRET": "prof-secret-1"},
		"legacy CLOUDRU_API_KEY":                      {"CLOUDRU_API_KEY": "prof0000key0001:prof-secret-1"},
	} {
		t.Run("env override clears ServiceAccountName: "+name, func(t *testing.T) {
			for k, v := range env {
				t.Setenv(k, v)
			}
			cfg, _, err := ResolveWithSources(Options{})
			if err != nil {
				t.Fatal(err)
			}
			if cfg.ServiceAccountName != "" {
				t.Errorf("D55/D13 ServiceAccountName = %q, want empty on env override", cfg.ServiceAccountName)
			}
		})
	}
}
