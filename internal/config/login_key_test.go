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
		{name: "replaced secret", audience: "me", mutate: func(c *Credentials) { c.Secret = "other" }},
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
