// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/output"
)

func TestWhoami_ServiceAccount(t *testing.T) {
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
		"legacy-me": {
			KeyID: "legm0000key0003", Secret: "super-secret-legacy-me-3",
			Login: &config.LoginKey{ServiceAccountID: "sa-1", AccessKeyID: "ak-3", Audience: "me"},
		},
		"legacy-agent": {
			KeyID: "lega0000key0004", Secret: "super-secret-legacy-agent-4",
			Login: &config.LoginKey{ServiceAccountID: "sa-2", AccessKeyID: "ak-4", Audience: "agent"},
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
		cfg         config.Config
		wantAccount string
		secret      string
	}{
		{
			name: "me login profile",
			cfg: config.Config{
				Profile: "me", KeyID: "pers0000key0001", Secret: "super-secret-me-1",
				KeyOrigin: config.OriginProfile, ProjectID: rolesProject, ProjectOrigin: config.OriginProfile,
			},
			wantAccount: "evo",
			secret:      "super-secret-me-1",
		},
		{
			name: "agent login profile",
			cfg: config.Config{
				Profile: "agent", KeyID: "agnt0000key0002", Secret: "super-secret-agent-2",
				KeyOrigin: config.OriginProfile, ProjectID: rolesProject, ProjectOrigin: config.OriginProfile,
			},
			wantAccount: "evo-agent",
			secret:      "super-secret-agent-2",
		},
		{
			name: "legacy me profile without service_account_name",
			cfg: config.Config{
				Profile: "legacy-me", KeyID: "legm0000key0003", Secret: "super-secret-legacy-me-3",
				KeyOrigin: config.OriginProfile, ProjectID: rolesProject, ProjectOrigin: config.OriginProfile,
			},
			wantAccount: "evo",
			secret:      "super-secret-legacy-me-3",
		},
		{
			name: "legacy agent profile without service_account_name",
			cfg: config.Config{
				Profile: "legacy-agent", KeyID: "lega0000key0004", Secret: "super-secret-legacy-agent-4",
				KeyOrigin: config.OriginProfile, ProjectID: rolesProject, ProjectOrigin: config.OriginProfile,
			},
			wantAccount: "evo-agent",
			secret:      "super-secret-legacy-agent-4",
		},
		{
			name: "configure profile has no service_account",
			cfg: config.Config{
				Profile: "configure", KeyID: "conf0000key0005", Secret: "super-secret-conf-5",
				KeyOrigin: config.OriginProfile, ProjectID: rolesProject, ProjectOrigin: config.OriginProfile,
			},
			secret: "super-secret-conf-5",
		},
		{
			name: "env key overriding login profile has no service_account",
			cfg: config.Config{
				Profile: "me", KeyID: "envk0000key9999", Secret: "super-secret-env-9",
				KeyOrigin: config.OriginEnv, ProjectID: rolesProject, ProjectOrigin: config.OriginProfile,
			},
			secret: "super-secret-env-9",
		},
		{
			name: "named env key matching login key id still has no service_account",
			cfg: config.Config{
				Profile: "me", KeyID: "pers0000key0001", Secret: "super-secret-me-1",
				KeyOrigin: "env (CLOUDRU_KEY_ID, CLOUDRU_KEY_SECRET)", ProjectID: rolesProject, ProjectOrigin: config.OriginProfile,
			},
			secret: "super-secret-me-1",
		},
		{
			name: "mismatched active key id omits service_account",
			cfg: config.Config{
				Profile: "me", KeyID: "diff0000key8888", Secret: "super-secret-diff-8",
				KeyOrigin: config.OriginProfile, ProjectID: rolesProject, ProjectOrigin: config.OriginProfile,
			},
			secret: "super-secret-diff-8",
		},
		{
			name: "missing profile omits service_account",
			cfg: config.Config{
				Profile: "nosuch", KeyID: "pers0000key0001", Secret: "super-secret-me-1",
				KeyOrigin: config.OriginProfile, ProjectID: rolesProject, ProjectOrigin: config.OriginProfile,
			},
			secret: "super-secret-me-1",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := New(func(map[string]any) (*engine.Engine, error) {
				var buf bytes.Buffer
				return &engine.Engine{
					Config:  tc.cfg,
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
					t.Errorf("service_account = %v, want field omitted", got)
				}
				return
			}
			if !has || got != tc.wantAccount {
				t.Errorf("service_account = %v (present=%v), want %q", got, has, tc.wantAccount)
			}
		})
	}
}
