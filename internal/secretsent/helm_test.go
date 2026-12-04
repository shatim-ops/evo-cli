// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package secretsent

import (
	"strings"
	"testing"
)

func TestHelmValues_ExtractsCredentialsAndURLPasswords(t *testing.T) {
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

func TestHelmValues_BrokenYAMLFallbackAndKubectlValues(t *testing.T) {
	broken := "auth:\n  password: BROKEN_YAML_SECRET_77\n  bad: [unclosed\n"
	vals := HelmValues(broken, nil, "")
	if out := MaskText("yaml error near BROKEN_YAML_SECRET_77", vals); strings.Contains(out, "BROKEN_YAML_SECRET_77") {
		t.Errorf("broken YAML secret leaked: %s", out)
	}

	kvals := KubectlValues([]string{
		"set", "env", "deploy/web",
		"DB_PASSWORD=KUBE_ENV_SECRET_1",
		"--set", "auth.password=KUBE_SET_SECRET_2",
		"--set-string=api_key=KUBE_SETSTR_SECRET_3",
		"--from-literal=token=KUBE_LIT_SECRET_4",
		"DATABASE_URL=postgres://u:KUBE_URL_SECRET_5@db:5432/app",
	})
	kout := MaskText("KUBE_ENV_SECRET_1 KUBE_SET_SECRET_2 KUBE_SETSTR_SECRET_3 KUBE_LIT_SECRET_4 KUBE_URL_SECRET_5", kvals)
	for _, m := range []string{"KUBE_ENV_SECRET_1", "KUBE_SET_SECRET_2", "KUBE_SETSTR_SECRET_3", "KUBE_LIT_SECRET_4", "KUBE_URL_SECRET_5"} {
		if strings.Contains(kout, m) {
			t.Errorf("kubectl secret %q leaked: %s", m, kout)
		}
	}
}
