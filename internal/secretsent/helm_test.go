// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package secretsent

import (
	"strings"
	"testing"
)

// D114 / #2465: HelmValues extracts credential-key scalars and URL userinfo
// passwords from values.yaml, --set overrides and repo_url.
func TestD114_HelmValues_ExtractsCredentialsAndURLPasswords(t *testing.T) {
	const (
		mPass    = "SYNTH_HELM_PASS_901"
		mURLPass = "SYNTH_URL_PASS_902"
		mTLSKey  = "SYNTH_TLS_KEY_LINE_903456789"
		mEnvTok  = "SYNTH_ENV_TOK_904"
		mSetPass = "SYNTH_SET_PASS_905"
		mSetURL  = "SYNTH_SET_URL_906"
		mSetPair = "SYNTH_SET_PAIR_907"
		mComma   = "SYNTH_COMMA_A,SYNTH_COMMA_B"
		mBenign  = "nginx:1.27-alpine"
	)
	values := strings.Join([]string{
		"image:",
		"  repository: " + mBenign,
		"auth:",
		"  rootPassword: " + mPass,
		"  password_expires_at: 2030-01-01",
		"databaseUrl: postgres://app:" + mURLPass + "@[2001:db8::1]:5432/app?sslmode=disable",
		"tls:",
		"  tls.key: |",
		"    -----BEGIN PRIVATE KEY-----",
		"    " + mTLSKey,
		"    -----END PRIVATE KEY-----",
		"env:",
		"  - name: GITHUB_TOKEN",
		"    value: " + mEnvTok,
		"  - name: PUBLIC_KEY",
		"    value: ssh-ed25519-public",
	}, "\n")
	sets := []string{
		"db.password=" + mSetPass,
		"dsn=redis://:" + mSetURL + "@cache.internal:6379/0",
		"extraEnv[0].name=DB_PASS,extraEnv[0].value=" + mSetPair,
		`auth.secret=SYNTH_COMMA_A\,SYNTH_COMMA_B`,
		"service.type=ClusterIP",
		"secret_name=my-k8s-secret",
	}

	got := HelmValues(values, sets, "https://repo-user:SYNTH_REPO_PASS_908@charts.example.com")
	rawOut := "Error: Invalid value: " + mPass + " / " + mURLPass + " / " + mTLSKey + " / " +
		mEnvTok + " / " + mSetPass + " / " + mSetURL + " / " + mSetPair + " / " + mComma +
		" / SYNTH_REPO_PASS_908; image=" + mBenign + " secret_name=my-k8s-secret pub=ssh-ed25519-public"
	masked := MaskText(rawOut, got)

	for _, secret := range []string{mPass, mURLPass, mTLSKey, mEnvTok, mSetPass, mSetURL, mSetPair, mComma, "SYNTH_REPO_PASS_908"} {
		if strings.Contains(masked, secret) {
			t.Errorf("secret %q leaked in masked output: %s", secret, masked)
		}
	}
	for _, keep := range []string{"Error: Invalid value:", mBenign, "my-k8s-secret", "ssh-ed25519-public", RedactedMask} {
		if !strings.Contains(masked, keep) {
			t.Errorf("expected %q to remain in output: %s", keep, masked)
		}
	}
}

func TestMaskText_LongestFirstAndSinglePass(t *testing.T) {
	secrets := []string{"s3cr3t", "s3cr3tWithTail99", "redacted"}
	in := "first=s3cr3tWithTail99 second=s3cr3t word=redacted"
	got := MaskText(in, secrets)
	want := "first=[redacted] second=[redacted] word=[redacted]"
	if got != want {
		t.Fatalf("MaskText = %q, want %q", got, want)
	}
}

// D114 / #2465: broken YAML falls back to line scanning, and KubectlValues
// keeps commas/braces intact while covering set env after flags, run --env and
// --docker-password.
func TestD114_HelmValues_BrokenYAMLFallbackAndKubectlValues(t *testing.T) {
	broken := "auth:\n  password: BROKEN_YAML_SECRET_77\n  bad: [unclosed\n"
	vals := HelmValues(broken, nil, "")
	if out := MaskText("yaml error near BROKEN_YAML_SECRET_77", vals); strings.Contains(out, "BROKEN_YAML_SECRET_77") {
		t.Errorf("broken YAML secret leaked: %s", out)
	}

	cases := []struct {
		name      string
		fields    []string
		rawOut    string
		wantClean []string
		wantExact string
	}{
		{
			name:      "from-literal with comma and braces",
			fields:    []string{"create", "secret", "generic", "s", "--from-literal=password=PART_A,PART_B", "--from-literal", "api_key={BRACE_1,BRACE_2}"},
			rawOut:    "err: PART_A,PART_B and {BRACE_1,BRACE_2}",
			wantClean: []string{"PART_A", "PART_B", "BRACE_1", "BRACE_2"},
			wantExact: "err: [redacted] and [redacted]",
		},
		{
			name:      "set env after flags and double-dash with comma and braces",
			fields:    []string{"-n", "prod", "--context", "c1", "set", "-c", "app", "env", "deploy/web", "--", "DB_PASSWORD=ENV_A,ENV_B", "SECRET_TOKEN={tok1,tok2}", "APP_MODE=production"},
			rawOut:    "updated DB_PASSWORD=ENV_A,ENV_B SECRET_TOKEN={tok1,tok2} APP_MODE=production",
			wantClean: []string{"ENV_A", "ENV_B", "tok1", "tok2"},
			wantExact: "updated DB_PASSWORD=[redacted] SECRET_TOKEN=[redacted] APP_MODE=production",
		},
		{
			name:      "run --env and --docker-password forms",
			fields:    []string{"run", "job", "--image=busybox", "--env=DB_PASS=RUN_A,RUN_B", "--env", "GITHUB_TOKEN={g1,g2}", "--docker-password=REG_PASS_1,2", "--set", "auth.password=SET_COMMA_1,2", "--set-string=api_key={s1,s2}", "--env=DATABASE_URL=postgres://u:URL_PASS_9@db:5432/app"},
			rawOut:    "RUN_A,RUN_B / {g1,g2} / REG_PASS_1,2 / SET_COMMA_1,2 / {s1,s2} / URL_PASS_9",
			wantClean: []string{"RUN_A", "RUN_B", "g1", "g2", "REG_PASS_1,2", "SET_COMMA_1,2", "s1", "s2", "URL_PASS_9"},
			wantExact: "[redacted] / [redacted] / [redacted] / [redacted] / [redacted] / [redacted]",
		},
		{
			name:      "docker-password separate arg",
			fields:    []string{"create", "secret", "docker-registry", "regcred", "--docker-server=cr.cloud.ru", "--docker-username=u", "--docker-password", "DOCKER_SEP_A,B"},
			rawOut:    "server=cr.cloud.ru pass=DOCKER_SEP_A,B",
			wantClean: []string{"DOCKER_SEP_A", "DOCKER_SEP_B"},
			wantExact: "server=cr.cloud.ru pass=[redacted]",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			kvals := KubectlValues(tc.fields)
			got := MaskText(tc.rawOut, kvals)
			for _, sub := range tc.wantClean {
				if strings.Contains(got, sub) {
					t.Errorf("substring %q leaked in %q (vals=%v)", sub, got, kvals)
				}
			}
			if got != tc.wantExact {
				t.Errorf("MaskText = %q, want %q", got, tc.wantExact)
			}
		})
	}
}
