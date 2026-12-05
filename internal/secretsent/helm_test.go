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

// D114 / #2465: URLPasswords and HelmValues extract raw percent-encoded,
// decoded and re-encoded passwords from both repo_url and chart URLs.
func TestD114_URLPasswords_RawPercentEncodedAndChart(t *testing.T) {
	const (
		rawRepoPass  = "R%2fP%2FA%20S%401"
		decRepoPass  = "R/P/A S@1"
		rawChartPass = "C%2fH%2FA%20R%402"
		decChartPass = "C/H/A R@2"
	)
	repoURL := "https://ops:" + rawRepoPass + "@charts.example.com/repo"
	chartURL := "https://ops:" + rawChartPass + "@charts.example.com/charts/web-1.0.tgz"

	vals := HelmValues("", nil, repoURL, chartURL)
	rawOut := "fetch failed: " + repoURL + " (" + decRepoPass + ") and " + chartURL + " (" + decChartPass + ")"
	got := MaskText(rawOut, vals)
	for _, leak := range []string{rawRepoPass, decRepoPass, rawChartPass, decChartPass, "R%2fP", "C%2fH", "R/P/A", "C/H/A"} {
		if strings.Contains(got, leak) {
			t.Errorf("URL secret %q leaked in masked output:\n%s\nvals=%v", leak, got, vals)
		}
	}
}

// D114 / #2465: valid YAML unwraps aliases on pair names/values and memoizes
// DAG nodes so repeated alias subtrees do not blow up exponentially; broken
// YAML extracts name/value pairs and multiline '|' / '>' block scalars.
func TestD114_HelmValues_YAMLAliasDAGAndBrokenBlockPairs(t *testing.T) {
	// (a) YAML alias on the secret pair name and value.
	aliasYAML := strings.Join([]string{
		"anchors:",
		"  keyName: &kname DB_PASSWORD",
		"  secVal: &sval ALIAS_PAIR_SECRET_801",
		"env:",
		"  - name: *kname",
		"    value: *sval",
	}, "\n")
	if got := MaskText("val=ALIAS_PAIR_SECRET_801", HelmValues(aliasYAML, nil)); got != "val=[redacted]" {
		t.Errorf("YAML alias pair secret leaked: %s", got)
	}

	// (b) 40-level YAML alias DAG (2^40 paths without memoization).
	var dag strings.Builder
	dag.WriteString("l0: &n0\n  password: DAG_LEAF_SECRET_802\n")
	for i := 1; i <= 40; i++ {
		prev := "n" + string(rune('0'+((i-1)/10))) + string(rune('0'+((i-1)%10)))
		cur := "n" + string(rune('0'+(i/10))) + string(rune('0'+(i%10)))
		if i-1 < 10 {
			prev = "n" + string(rune('0'+(i-1)))
		}
		if i < 10 {
			cur = "n" + string(rune('0'+i))
		}
		dag.WriteString("l_" + cur + ": &" + cur + "\n  left: *" + prev + "\n  right: *" + prev + "\n")
	}
	dagVals := HelmValues(dag.String(), nil)
	if got := MaskText("dag=DAG_LEAF_SECRET_802", dagVals); got != "dag=[redacted]" {
		t.Errorf("DAG YAML secret leaked: %s", got)
	}

	// (c) Broken YAML with name/value pairs (both orders) and '|' / '>' block scalars.
	broken := strings.Join([]string{
		"env:",
		"  - name: DB_PASSWORD",
		"    value: BROKEN_PAIR_VAL_803",
		"  - value: BROKEN_REV_VAL_804",
		"    name: GITHUB_TOKEN",
		"  - name: TLS_PRIVATE_KEY",
		"    value: |-",
		"      BROKEN_BLOCK_LINE1_805",
		"      BROKEN_BLOCK_LINE2_806",
		"auth:",
		"  secret: >",
		"    BROKEN_FOLDED_A_807",
		"    BROKEN_FOLDED_B_808",
		"  corrupt: [unclosed",
	}, "\n")
	bVals := HelmValues(broken, nil)
	rawBroken := "BROKEN_PAIR_VAL_803 / BROKEN_REV_VAL_804 / BROKEN_BLOCK_LINE1_805 / BROKEN_BLOCK_LINE2_806 / BROKEN_FOLDED_A_807 BROKEN_FOLDED_B_808"
	maskedBroken := MaskText(rawBroken, bVals)
	for _, mk := range []string{
		"BROKEN_PAIR_VAL_803", "BROKEN_REV_VAL_804",
		"BROKEN_BLOCK_LINE1_805", "BROKEN_BLOCK_LINE2_806",
		"BROKEN_FOLDED_A_807", "BROKEN_FOLDED_B_808",
	} {
		if strings.Contains(maskedBroken, mk) {
			t.Errorf("broken YAML marker %q leaked in %q (vals=%v)", mk, maskedBroken, bVals)
		}
	}
}

// D114 / #2465: kubectl literal values "true", "false" and "null" under secret
// keys are strings, not YAML booleans/nulls, and must be collected.
func TestD114_KubectlValues_KeepsTrueFalseNullStrings(t *testing.T) {
	fields := []string{
		"set", "env", "deploy/web",
		"DB_PASSWORD=true",
		"--from-literal=api_key=false",
		"--env=SECRET_TOKEN=null",
	}
	vals := KubectlValues(fields)
	got := MaskText("DB_PASSWORD=true api_key=false SECRET_TOKEN=null", vals)
	want := "DB_PASSWORD=[redacted] api_key=[redacted] SECRET_TOKEN=[redacted]"
	if got != want {
		t.Errorf("MaskText = %q, want %q (vals=%v)", got, want, vals)
	}
}

// D114 / #2465: CleanKubectlArgs removes secret-bearing flags, literals and URLs
// while keeping safe read arguments.
func TestD114_CleanKubectlArgs_StripsSecretsKeepsSafeArgs(t *testing.T) {
	raw := "wait --for=condition=Ready pod/web -n app --set password=SEC_A --from-literal api_key=SEC_B --docker-password SEC_C --env=APP_MODE=prod https://u:SEC_D@charts.example.com"
	got := CleanKubectlArgs(raw)
	want := "wait --for=condition=Ready pod/web -n app --env=APP_MODE=prod"
	if got != want {
		t.Errorf("CleanKubectlArgs = %q, want %q", got, want)
	}
}

// D114 / #2465: snake_case, camelCase and kebab-case credential keys in values
// YAML and --set (api_token, auth_token, access_token, refresh_token,
// client_secret, db_password, signing_key, db_pass, redis_pwd) are masked,
// while non-secret exceptions (page_token, public_key, secret_name, max_tokens,
// bare key) remain unmasked.
func TestD114_HelmValues_AllCredentialKeyCasingVariants(t *testing.T) {
	values := strings.Join([]string{
		"api_token: CANARY_YAML_TOK_SNAKE",
		"apiToken: CANARY_YAML_TOK_CAMEL",
		"api-token: CANARY_YAML_TOK_KEBAB",
		"auth:",
		"  auth_token: CANARY_AUTH_TOK_1",
		"  authToken: CANARY_AUTH_TOK_2",
		"  auth-token: CANARY_AUTH_TOK_3",
		"  access_token: CANARY_ACC_TOK_4",
		"  refresh_token: CANARY_REF_TOK_5",
		"  client_secret: CANARY_CLI_SEC_6",
		"  db_password: CANARY_DB_PWD_7",
		"  signing_key: CANARY_SIGN_KEY_8",
		"  db_pass: CANARY_DB_PASS_9",
		"  redis_pwd: CANARY_REDIS_PWD_10",
		"  public_key: ssh-ed25519-BENIGN_PUB",
		"  secret_name: BENIGN_SEC_NAME",
		"  page_token: BENIGN_PAGE_CURSOR",
		"  max_tokens: BENIGN_4096",
		"tolerations:",
		"  - key: BENIGN_TOL_KEY",
	}, "\n")
	sets := []string{
		"extra.api_token=CANARY_SET_API_TOK",
		"extra.authTokens={CANARY_BRACE_TOK_A,CANARY_BRACE_TOK_B}",
	}
	vals := HelmValues(values, sets)
	raw := strings.Join([]string{
		"CANARY_YAML_TOK_SNAKE", "CANARY_YAML_TOK_CAMEL", "CANARY_YAML_TOK_KEBAB",
		"CANARY_AUTH_TOK_1", "CANARY_AUTH_TOK_2", "CANARY_AUTH_TOK_3",
		"CANARY_ACC_TOK_4", "CANARY_REF_TOK_5", "CANARY_CLI_SEC_6",
		"CANARY_DB_PWD_7", "CANARY_SIGN_KEY_8", "CANARY_DB_PASS_9", "CANARY_REDIS_PWD_10",
		"CANARY_SET_API_TOK", "CANARY_BRACE_TOK_A", "CANARY_BRACE_TOK_B",
		"ssh-ed25519-BENIGN_PUB", "BENIGN_SEC_NAME", "BENIGN_PAGE_CURSOR", "BENIGN_4096", "BENIGN_TOL_KEY",
	}, " | ")
	masked := MaskText(raw, vals)
	if strings.Contains(masked, "CANARY_") {
		t.Errorf("canary credential leaked in:\n%s\nvals=%v", masked, vals)
	}
	for _, keep := range []string{"ssh-ed25519-BENIGN_PUB", "BENIGN_SEC_NAME", "BENIGN_PAGE_CURSOR", "BENIGN_4096", "BENIGN_TOL_KEY"} {
		if !strings.Contains(masked, keep) {
			t.Errorf("benign value %q was over-masked in:\n%s", keep, masked)
		}
	}
}
