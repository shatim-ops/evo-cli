// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package secretsent

import (
	"strconv"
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

// D114 / #2465: URL passwords containing unencoded '/', '?' or '#' before
// '@host' are extracted by URLPasswords, detected by HasURLUserinfo and
// PairSecret, and never false-positive on host:port URLs with '@' in the path
// or query string.
func TestD114_URLPasswords_UnencodedSlashQueryHashAndNoFalsePositives(t *testing.T) {
	const (
		b64Pass    = "Ab/Cd+Ef_B64PASS"
		qhPass     = "p?q#r_QHPASS"
		atPass     = "p@ss/w?r#d_ATPASS"
		numPass    = "1234/Cd_NUMPASS"
		numPass2   = "2024/S3cr3tX"
		qLeadPass  = "?q#r_LEADQPASS"
		qTailPass  = "Ab/Cd_QUERYATPASS"
		atDotPass  = "ab/c@d.e/f_ATDOT"
		idnPass1   = "IDNSECRET1"
		idnPass2   = "IDNSECRET2"
		tildePass3 = "TILDESEC3"
	)
	u1 := "https://ops:" + b64Pass + "@charts.example.com/app"
	u2 := "https://ops:" + qhPass + "@charts.example.com/app?x=1#frag"
	u3 := "https://ops:" + atPass + "@charts.example.com/app"
	u4 := "https://ops:" + numPass + "@charts.example.com/app"
	u4b := "https://ops:" + numPass2 + "@charts.example.com/app"
	u5 := "https://ops:" + qLeadPass + "@charts.example.com/app"
	u6 := "https://ops:" + qTailPass + "@charts.example.com/app?maintainer=ops@example.com"
	u7 := "https://ops:" + atDotPass + "@charts.example.com/app?maintainer=ops@example.com"
	u8 := "https://ops:" + idnPass1 + "@чарты.рф/stable"
	u9 := "https://ops:" + idnPass2 + "@bücher.example/charts"
	u10 := "https://ops:" + tildePass3 + "@my~host.example/charts"

	allCredURLs := []string{u1, u2, u3, u4, u4b, u5, u6, u7, u8, u9, u10}
	for _, u := range append(append([]string{}, allCredURLs...), "https://ops@charts.example.com/app") {
		if !HasURLUserinfo(u) {
			t.Errorf("HasURLUserinfo(%q) = false, want true", u)
		}
	}
	for _, u := range allCredURLs {
		if !PairSecret("k8s_helm", "endpoint", u) {
			t.Errorf("PairSecret(%q) = false, want true", u)
		}
	}
	for _, safe := range []string{
		"https://charts.example.com:8443/packages/@team.io/chart.tgz",
		"oci://reg.example.com:5000/@org.name/chart",
		"https://[::1]:8443/@x.io/y",
		"https://charts.example.com:8443/repo?maintainer=ops@example.com",
		"https://charts.example.com/packages/@scope/chart-1.0.tgz",
		"https://charts.example.com/packages/v1:2/@team.io/chart.tgz",
		"https://чарты.рф:8443/packages/@team.io/chart.tgz",
		"https://charts.example.com/app",
	} {
		if HasURLUserinfo(safe) {
			t.Errorf("HasURLUserinfo(%q) = true, want false", safe)
		}
		if got := URLPasswords(safe); len(got) != 0 {
			t.Errorf("URLPasswords(%q) = %v, want empty", safe, got)
		}
		if PairSecret("k8s_helm", "endpoint", safe) {
			t.Errorf("PairSecret(%q) = true, want false", safe)
		}
	}

	vals := HelmValues("", nil, allCredURLs...)
	raw := "failed: " + strings.Join(allCredURLs, " | ")
	masked := MaskText(raw, vals)
	for _, leak := range []string{
		b64Pass, qhPass, atPass, numPass, numPass2, qLeadPass, qTailPass,
		atDotPass, "d.e/f_ATDOT", idnPass1, idnPass2, tildePass3,
		"Ab/Cd", "p?q#r", "p@ss/w", "1234/Cd", "2024/S3cr3tX",
	} {
		if strings.Contains(masked, leak) {
			t.Errorf("unencoded/IDN URL password %q leaked in:\n%s\nvals=%v", leak, masked, vals)
		}
	}
	if !strings.Contains(masked, "?maintainer=ops@example.com") {
		t.Errorf("benign query suffix after '@host' was over-masked: %s (vals=%v)", masked, vals)
	}
}

// D114 / #2465: CleanHelmSetsWithValues removes secret value elements even when
// a pair is split across separate --set entries (in either order) while
// preserving safe --set entries and non-secret pairs like max_tokens and
// public_key.
func TestD114_CleanHelmSets_SplitPairsAndURLs(t *testing.T) {
	kept, stripped := CleanHelmSetsWithValues("", []string{
		"env[0].name=API_TOKEN",
		"env[0].value=CANARY_SPLIT_SEC_1",
		"env[1].value=CANARY_SPLIT_SEC_2",
		"env[1].name=client_secret",
		"chartUrl=https://ops:Ab/Cd+Ef_PASS@charts.example.com/app",
		"replicaCount=3",
	})
	if !stripped {
		t.Fatalf("CleanHelmSetsWithValues stripped = false, want true (kept=%v)", kept)
	}
	joined := strings.Join(kept, "\n")
	for _, leak := range []string{"CANARY_SPLIT_SEC_1", "CANARY_SPLIT_SEC_2", "Ab/Cd+Ef_PASS"} {
		if strings.Contains(joined, leak) {
			t.Errorf("CleanHelmSetsWithValues kept secret %q in %v", leak, kept)
		}
	}
	if !strings.Contains(joined, "replicaCount=3") {
		t.Errorf("CleanHelmSetsWithValues dropped safe entry replicaCount=3: %v", kept)
	}

	// Non-secret pairs (max_tokens, public_key) must NOT be stripped.
	benignSets := []string{
		"env[0].name=max_tokens",
		"env[0].value=4096",
		"env[1].name=public_key",
		"env[1].value=ssh-ed25519-AAAAC3",
		"replicaCount=2",
	}
	bKept, bStripped := CleanHelmSetsWithValues("", benignSets)
	if bStripped || len(bKept) != len(benignSets) {
		t.Errorf("CleanHelmSetsWithValues stripped benign sets: stripped=%v kept=%v", bStripped, bKept)
	}
}

// D114 / #2465: broken YAML with block scalar value: | or > before name:,
// valid YAML with '<<' merge keys inheriting pair name or value, and a depth-45
// DAG with shared sequences memoizing yamlHoldsObjects linearly.
func TestD114_HelmValues_BrokenBlockValueBeforeName_MergeKeys_SharedSeqDAG(t *testing.T) {
	broken := strings.Join([]string{
		"env:",
		"  - value: |",
		"      BROKEN_VALFIRST_LIT_1",
		"      BROKEN_VALFIRST_LIT_2",
		"    name: DB_PASSWORD",
		"  - value: >",
		"      BROKEN_VALFIRST_FOLD_1",
		"      BROKEN_VALFIRST_FOLD_2",
		"    name: API_TOKEN",
		"  - value: |",
		"    BROKEN_COMPACT_LIT_3",
		"    name: GITHUB_TOKEN",
		"  corrupt: [unclosed",
	}, "\n")
	bVals := HelmValues(broken, nil)
	bOut := MaskText("BROKEN_VALFIRST_LIT_1 / BROKEN_VALFIRST_LIT_2 / BROKEN_VALFIRST_FOLD_1 BROKEN_VALFIRST_FOLD_2 / BROKEN_COMPACT_LIT_3", bVals)
	for _, leak := range []string{
		"BROKEN_VALFIRST_LIT_1", "BROKEN_VALFIRST_LIT_2",
		"BROKEN_VALFIRST_FOLD_1", "BROKEN_VALFIRST_FOLD_2",
		"BROKEN_COMPACT_LIT_3",
	} {
		if strings.Contains(bOut, leak) {
			t.Errorf("broken YAML value-before-name %q leaked in %q (vals=%v)", leak, bOut, bVals)
		}
	}

	mergeYAML := strings.Join([]string{
		"base_name: &bname",
		"  name: DB_PASSWORD",
		"nested_name: &nname",
		"  <<: *bname",
		"base_val: &bval",
		"  value: MERGE_INHERITED_VAL_2",
		"other_map: &omap",
		"  foo: bar",
		"env:",
		"  - <<: *bname",
		"    value: MERGE_LOCAL_VAL_1",
		"  - name: API_TOKEN",
		"    <<: *bval",
		"  - <<: *nname",
		"    value: MERGE_TRANSITIVE_VAL_3",
		"  - <<: [*omap, *bname]",
		"    value: MERGE_SEQ_VAL_4",
		"  - <<: *bname",
		"    name: max_tokens",
		"    value: \"4096\"",
	}, "\n")
	mVals := HelmValues(mergeYAML, nil)
	mOut := MaskText("MERGE_LOCAL_VAL_1 | MERGE_INHERITED_VAL_2 | MERGE_TRANSITIVE_VAL_3 | MERGE_SEQ_VAL_4 | 4096", mVals)
	for _, leak := range []string{"MERGE_LOCAL_VAL_1", "MERGE_INHERITED_VAL_2", "MERGE_TRANSITIVE_VAL_3", "MERGE_SEQ_VAL_4"} {
		if strings.Contains(mOut, leak) {
			t.Errorf("YAML merge secret %q leaked in %q (vals=%v)", leak, mOut, mVals)
		}
	}
	if !strings.Contains(mOut, "4096") {
		t.Errorf("overridden local name max_tokens=4096 was falsely masked: %q", mOut)
	}

	// Depth-45 DAG referencing a shared 400-element SequenceNode of mappings on
	// every level: verifies yamlHoldsObjects and getPairInfo stay O(N).
	var dag strings.Builder
	dag.WriteString("shared_seq: &sseq\n")
	for i := 0; i < 400; i++ {
		dag.WriteString("  - item: v\n")
	}
	dag.WriteString("n0: &n0\n  secret: *sseq\n  api_token: DAG_SEQ_SECRET_99\n")
	for i := 1; i <= 45; i++ {
		prev := "n" + itoaTest(i-1)
		cur := "n" + itoaTest(i)
		dag.WriteString("k_" + cur + ": &" + cur + "\n  <<: *" + prev + "\n  secret: *sseq\n  a: *" + prev + "\n  b: *" + prev + "\n")
	}
	dVals := HelmValues(dag.String(), nil)
	if got := MaskText("tok=DAG_SEQ_SECRET_99", dVals); got != "tok=[redacted]" {
		t.Errorf("shared-sequence DAG secret leaked: %q", got)
	}
}

func itoaTest(n int) string {
	if n < 10 {
		return string(rune('0' + n))
	}
	return string(rune('0'+(n/10))) + string(rune('0'+(n%10)))
}

// D114 / #2465: max_tokens and public_key inside env (both map and name/value
// list forms, and --set) are never falsely masked by PairSecret.
func TestD114_HelmValues_MaxTokensAndPublicKeyInsideEnv_Unmasked(t *testing.T) {
	values := strings.Join([]string{
		"env:",
		"  max_tokens: \"4096\"",
		"  MAX_TOKENS: \"8192\"",
		"  prompt_tokens: \"1024\"",
		"  public_key: ssh-ed25519-ENV_PUB_1",
		"  API_TOKEN: CANARY_ENV_REAL_TOK",
		"extraEnv:",
		"  - name: max_tokens",
		"    value: \"2048\"",
		"  - name: public_key",
		"    value: ssh-ed25519-ENV_PUB_2",
		"  - name: auth_token",
		"    value: CANARY_EXTRA_REAL_TOK",
	}, "\n")
	sets := []string{
		"env.min_tokens=512",
		"items[0].name=max_tokens",
		"items[0].value=16384",
		"items[1].name=public_key",
		"items[1].value=ssh-ed25519-SET_PUB_3",
		"items[2].name=access_token",
		"items[2].value=CANARY_SET_REAL_TOK",
	}
	vals := HelmValues(values, sets)
	raw := "4096 | 8192 | 1024 | 2048 | 512 | 16384 | ssh-ed25519-ENV_PUB_1 | ssh-ed25519-ENV_PUB_2 | ssh-ed25519-SET_PUB_3 | CANARY_ENV_REAL_TOK | CANARY_EXTRA_REAL_TOK | CANARY_SET_REAL_TOK"
	got := MaskText(raw, vals)
	if strings.Contains(got, "CANARY_") {
		t.Errorf("real token leaked in %q (vals=%v)", got, vals)
	}
	for _, keep := range []string{"4096", "8192", "1024", "2048", "512", "16384", "ssh-ed25519-ENV_PUB_1", "ssh-ed25519-ENV_PUB_2", "ssh-ed25519-SET_PUB_3"} {
		if !strings.Contains(got, keep) {
			t.Errorf("non-secret env value %q was falsely masked in %q (vals=%v)", keep, got, vals)
		}
	}
}

// #2465: multiline secrets with structural '{' / '}' lines do not corrupt
// braces in surrounding text, and '-o go-template --template=...' or
// '-o plaintext' does not mask standard format keywords.
func TestD114_MultilineSecretBracesAndGoTemplateFormat_NoOvermask(t *testing.T) {
	values := strings.Join([]string{
		"secret_config: |",
		"  {",
		"    \"key\": \"CANARY_JSON_BODY_77\"",
		"  }",
	}, "\n")
	vals := HelmValues(values, nil)
	out := MaskText(`{"status":"ok","detail":"\"key\": \"CANARY_JSON_BODY_77\""}`, vals)
	if strings.Contains(out, "CANARY_JSON_BODY_77") {
		t.Errorf("multiline JSON secret leaked: %s (vals=%v)", out, vals)
	}
	if !strings.HasPrefix(out, `{"status":"ok"`) || !strings.HasSuffix(out, `}`) {
		t.Errorf("surrounding braces were corrupted by multiline secret masking: %s (vals=%v)", out, vals)
	}

	for _, fields := range [][]string{
		{"get", "pods", "-o", "go-template", "--template={{.metadata.name}}"},
		{"explain", "pods", "-o", "plaintext"},
		{"explain", "pods", "--output=plaintext-openapiv2"},
	} {
		kvals := KubectlValues(fields)
		got := MaskText("format go-template and plaintext and plaintext-openapiv2 ok", kvals)
		if got != "format go-template and plaintext and plaintext-openapiv2 ok" {
			t.Errorf("%v over-masked standard output format keyword: %q (vals=%v)", fields, got, kvals)
		}
	}
}

// #2465: quoted string key '<<' / "<<" (!!str) is not treated as a YAML merge
// key (!!merge); shared sequences in yamlHoldsObjects and '<<' merge sequences
// are memoized in O(M + K) steps; mappings under env keys holding objects do
// not over-mask nested safe scalars; and broken YAML preserves quoted "true",
// 'false' and "null" string secrets.
func TestD114_HelmValues_QuotedMergeString_StepLinearity_HoldsObj_BrokenBoolStrings(t *testing.T) {
	// 1. Quoted '<<' and "<<" (Tag == !!str) must NOT merge name: API_TOKEN
	// into sibling value: "4096" and must keep HelmValues empty.
	quotedMerge := strings.Join([]string{
		"base: &b",
		"  name: API_TOKEN",
		"cfg:",
		"  '<<': *b",
		"  value: \"4096\"",
		"env:",
		"  - \"<<\": *b",
		"    value: \"8192\"",
	}, "\n")
	if got := HelmValues(quotedMerge, nil); len(got) != 0 {
		t.Errorf("quoted string key '<<' falsely extracted secrets: %v", got)
	}
	if out := MaskText("limits 4096 and 8192", HelmValues(quotedMerge, nil)); out != "limits 4096 and 8192" {
		t.Errorf("quoted string key '<<' masked benign numbers: %q", out)
	}

	// 2. Step-counter verification of yamlHoldsObjects cache and shared merge
	// sequence memoization: M=80 references to K=200-element shared sequences
	// must execute O(K) sequence steps rather than O(M * K) = 16000.
	const (
		seqItems = 200
		refs     = 80
	)
	var b strings.Builder
	b.WriteString("shared_objs: &sobjs\n")
	for i := 0; i < seqItems; i++ {
		b.WriteString("  - item: ok\n")
	}
	b.WriteString("m_tok: &mtok\n  name: API_TOKEN\n")
	for i := 0; i < seqItems-1; i++ {
		idx := itoa3Test(i)
		b.WriteString("m_" + idx + ": &m" + idx + "\n  k" + idx + ": v\n")
	}
	b.WriteString("shared_merges: &mseq\n")
	for i := 0; i < seqItems-1; i++ {
		b.WriteString("  - *m" + itoa3Test(i) + "\n")
	}
	b.WriteString("  - *mtok\n")
	b.WriteString("holders:\n")
	for i := 0; i < refs; i++ {
		b.WriteString("  secret_" + itoa3Test(i) + ": *sobjs\n")
	}
	b.WriteString("merged_items:\n")
	for i := 0; i < refs; i++ {
		b.WriteString("  - <<: *mseq\n    value: MERGE_LIN_SEC_" + itoa3Test(i) + "\n")
	}
	linVals, st := helmValuesWithStats(b.String(), nil)
	// Document has 3 sequences (sobjs=200, mseq=200, merged_items=80 => 480 total
	// items); without c.holdsObj caching, sobjs alone would take 80*200 = 16000.
	wantMaxHolds := 2*seqItems + refs
	if st.holdsObjSteps > wantMaxHolds {
		t.Errorf("yamlHoldsObjects cache miss: holdsObjSteps = %d, want <= %d (quadratic would be >= %d)", st.holdsObjSteps, wantMaxHolds, refs*seqItems)
	}
	if st.mergeSeqSteps > 3*seqItems {
		t.Errorf("shared merge sequence re-traversed quadratically: mergeSeqSteps = %d, want <= %d (quadratic would be >= %d)", st.mergeSeqSteps, 3*seqItems, refs*seqItems)
	}
	if got := MaskText("a=MERGE_LIN_SEC_0 b=MERGE_LIN_SEC_79", linVals); got != "a=[redacted] b=[redacted]" {
		t.Errorf("shared merge sequence missed secrets: %q", got)
	}

	// 3. !holdsObj inside env (and holdsObj at top level): nested objects under
	// env keys like api_token (valueFrom.secretKeyRef) or key must NOT collect
	// safe nested scalars.
	holdsObjYAML := strings.Join([]string{
		"api_token:",
		"  nested: SAFE_TOP_OBJ_99",
		"env:",
		"  api_token:",
		"    valueFrom:",
		"      secretKeyRef:",
		"        name: app-secret",
		"        key: SAFE_REF_KEY_77",
		"  key:",
		"    sub: SAFE_BARE_KEY_88",
	}, "\n")
	if hVals := HelmValues(holdsObjYAML, nil); len(hVals) != 0 {
		t.Errorf("mapping holding objects falsely collected scalars: %v", hVals)
	}

	// 4. Broken YAML: quoted "true", 'false' and "null" under secret keys (and
	// pairs) stay in HelmValues, while unquoted boolean/null scalars are ignored.
	brokenQuoted := strings.Join([]string{
		"api_token: \"true\" # literal string",
		"client_secret: 'false'",
		"env:",
		"  - name: DB_PASSWORD",
		"    value: \"null\"",
		"corrupt: [unclosed",
	}, "\n")
	bqVals := HelmValues(brokenQuoted, nil)
	if got := MaskText("t=true f=false n=null ok=live", bqVals); got != "t=[redacted] f=[redacted] n=[redacted] ok=live" {
		t.Errorf("broken YAML lost quoted bool/null string secrets: got %q (vals=%v)", got, bqVals)
	}
	brokenUnquoted := "api_token: true\nclient_secret: false\ndb_password: null\ncorrupt: [unclosed\n"
	if buVals := HelmValues(brokenUnquoted, nil); len(buVals) != 0 {
		t.Errorf("broken YAML treated unquoted YAML bool/null as string secrets: %v", buVals)
	}
}

func itoa3Test(n int) string {
	if n < 100 {
		return itoaTest(n)
	}
	return string(rune('0'+(n/100))) + itoaTest(n%100)
}

// #2465: cross-source linkage between values YAML and --set overrides in both
// directions (values sets name: API_TOKEN + set sets value, and values sets
// value + set sets name: API_TOKEN), including YAML merge keys in values.
func TestD114_HelmValues_CrossSourceValuesAndSet(t *testing.T) {
	const (
		secFromSet  = "CANARY_CROSS_SET_VAL_601"
		secMergeSet = "CANARY_CROSS_MERGE_VAL_602"
		secFromVals = "CANARY_CROSS_YAML_VAL_603"
		benignVal   = "4096"
	)
	values := strings.Join([]string{
		"base: &b",
		"  name: DB_PASSWORD",
		"env:",
		"  - name: API_TOKEN",
		"  - <<: *b",
		"  - value: " + secFromVals,
		"  - name: max_tokens",
	}, "\n")
	sets := []string{
		"env[0].value=" + secFromSet,
		"env[1].value=" + secMergeSet,
		"env[2].name=GITHUB_TOKEN",
		"env[3].value=" + benignVal,
		"replicaCount=3",
	}

	vals := HelmValues(values, sets)
	raw := secFromSet + " | " + secMergeSet + " | " + secFromVals + " | " + benignVal
	masked := MaskText(raw, vals)
	for _, leak := range []string{secFromSet, secMergeSet, secFromVals} {
		if strings.Contains(masked, leak) {
			t.Errorf("cross-source secret %q leaked in %q (vals=%v)", leak, masked, vals)
		}
	}
	if !strings.Contains(masked, benignVal) {
		t.Errorf("benign cross-source max_tokens=%s was over-masked: %q", benignVal, masked)
	}

	kept, stripped := CleanHelmSetsWithValues(values, sets)
	if !stripped {
		t.Fatalf("CleanHelmSetsWithValues stripped = false, want true (kept=%v)", kept)
	}
	joined := strings.Join(kept, "\n")
	for _, leak := range []string{secFromSet, secMergeSet} {
		if strings.Contains(joined, leak) {
			t.Errorf("CleanHelmSetsWithValues kept cross-source secret %q in %v", leak, kept)
		}
	}
	if !strings.Contains(joined, "env[3].value="+benignVal) || !strings.Contains(joined, "replicaCount=3") {
		t.Errorf("CleanHelmSetsWithValues dropped safe entries: %v", kept)
	}

	// Reverse direction: values holds secFromVals, sets holds env[2].name=GITHUB_TOKEN.
	if !HelmValuesHasSecretInValues("env:\n  - value: "+secFromVals+"\n", []string{"env[0].name=GITHUB_TOKEN"}) {
		t.Errorf("HelmValuesHasSecretInValues = false for reverse cross-source secret, want true")
	}
	// Forward-only benign values (no secret inside values itself) with benign set.
	if HelmValuesHasSecretInValues("env:\n  - name: max_tokens\n", []string{"env[0].value=4096"}) {
		t.Errorf("HelmValuesHasSecretInValues = true for benign pair, want false")
	}
}

// #2465: PairSecret URL scanning is memoized per *yaml.Node so N YAML-merge
// recipients sharing one large value node of length M stay O(N+M), not O(N*M).
func TestD114_HelmValues_PairSecretSharedValueLinearity(t *testing.T) {
	const (
		recipients = 1000
		payloadLen = 64 * 1024
	)
	bigVal := "https://example.com/" + strings.Repeat("a", payloadLen)
	var b strings.Builder
	b.WriteString("base: &b\n  value: \"" + bigVal + "\"\n")
	b.WriteString("items:\n")
	for i := 0; i < recipients; i++ {
		b.WriteString("  - <<: *b\n    name: item_" + strconv.Itoa(i) + "\n")
	}
	vals, st := helmValuesWithStats(b.String(), nil)
	if len(vals) != 0 {
		t.Errorf("benign shared value produced unexpected secrets: %v", vals)
	}
	if st.urlScanSteps != 1 {
		t.Errorf("shared value node was re-scanned quadratically: urlScanSteps = %d, want 1 (quadratic would be %d)", st.urlScanSteps, recipients)
	}
}

// #2465: broken YAML fallback extracts secrets from single-line and unclosed
// flow mappings ({...}) and flow sequences ([...]) while respecting non-secret
// exceptions.
func TestD114_HelmValues_BrokenYAMLFlowMappings(t *testing.T) {
	cases := []struct {
		name     string
		values   string
		secrets  []string
		keepSafe []string
	}{
		{
			name:     "unclosed single-line flow mapping",
			values:   `db: {password: FLOW_UNCLOSED_SEC_1, public_key: ssh-ed25519-SAFE1}`,
			secrets:  []string{"FLOW_UNCLOSED_SEC_1"},
			keepSafe: []string{"ssh-ed25519-SAFE1"},
		},
		{
			name:     "single-line flow mapping with broken tail",
			values:   "db: {auth: {password: \"FLOW_NESTED_SEC_2\", api_key: 'FLOW_KEY_SEC_3'}, max_tokens: 4096}\ncorrupt: [unclosed",
			secrets:  []string{"FLOW_NESTED_SEC_2", "FLOW_KEY_SEC_3"},
			keepSafe: []string{"4096"},
		},
		{
			name:     "flow sequence of name/value pairs with unclosed bracket",
			values:   `env: [{name: API_TOKEN, value: FLOW_PAIR_SEC_4}, {value: FLOW_PAIR_SEC_5, name: DB_PASS}, {name: max_tokens, value: 8192}`,
			secrets:  []string{"FLOW_PAIR_SEC_4", "FLOW_PAIR_SEC_5"},
			keepSafe: []string{"8192"},
		},
		{
			name:     "secret container flow mapping with broken tail",
			values:   "secrets: {custom: FLOW_CONT_SEC_6, secret_name: SAFE_NAME_7}\nbad: : [",
			secrets:  []string{"FLOW_CONT_SEC_6"},
			keepSafe: []string{"SAFE_NAME_7"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			vals := HelmValues(tc.values, nil)
			raw := strings.Join(append(append([]string{}, tc.secrets...), tc.keepSafe...), " | ")
			masked := MaskText(raw, vals)
			for _, sec := range tc.secrets {
				if strings.Contains(masked, sec) {
					t.Errorf("flow secret %q leaked in %q (vals=%v)", sec, masked, vals)
				}
			}
			for _, safe := range tc.keepSafe {
				if !strings.Contains(masked, safe) {
					t.Errorf("benign flow value %q was over-masked in %q (vals=%v)", safe, masked, vals)
				}
			}
		})
	}
}

// #2465: ValidateHelmValuesYAML rejects invalid YAML, cyclic aliases/merges,
// deep merge/nesting chains (64 levels), and alias-expansion bombs (8^6)
// without hanging, while accepting normal Helm values.
func TestValidateHelmValuesYAML(t *testing.T) {
	// Valid values (including quoted '<<' and normal merge).
	valid := "base: &b\n  replicas: 2\napp:\n  <<: *b\n  '<<': literal\n  tag: 1.27\n"
	if prob := ValidateHelmValuesYAML(valid); prob != YAMLOK {
		t.Errorf("valid YAML rejected: %v", prob)
	}
	if prob := ValidateHelmValuesYAML(""); prob != YAMLOK {
		t.Errorf("empty YAML rejected: %v", prob)
	}

	// 1. Invalid syntax.
	if prob := ValidateHelmValuesYAML(": ["); prob != YAMLInvalid {
		t.Errorf("invalid syntax prob = %v, want YAMLInvalid", prob)
	}

	// 2. Cyclic merge (<<: *base).
	cyclic := "base: &base\n  <<: *base\n"
	if prob := ValidateHelmValuesYAML(cyclic); prob != YAMLCycle {
		t.Errorf("cyclic merge prob = %v, want YAMLCycle", prob)
	}

	// 3. 64-level merge chain.
	var deep strings.Builder
	deep.WriteString("m0: &m0\n  a: 1\n")
	for i := 1; i <= 64; i++ {
		deep.WriteString("m" + strconv.Itoa(i) + ": &m" + strconv.Itoa(i) + "\n  <<: *m" + strconv.Itoa(i-1) + "\n")
	}
	if prob := ValidateHelmValuesYAML(deep.String()); prob != YAMLTooDeep {
		t.Errorf("64-level merge prob = %v, want YAMLTooDeep", prob)
	}

	// 4. 8^6 anchor expansion bomb (262,144 expanded nodes).
	bomb := strings.Join([]string{
		"a: &a [1, 1, 1, 1, 1, 1, 1, 1]",
		"b: &b [*a, *a, *a, *a, *a, *a, *a, *a]",
		"c: &c [*b, *b, *b, *b, *b, *b, *b, *b]",
		"d: &d [*c, *c, *c, *c, *c, *c, *c, *c]",
		"e: &e [*d, *d, *d, *d, *d, *d, *d, *d]",
		"f: &f [*e, *e, *e, *e, *e, *e, *e, *e]",
	}, "\n")
	if prob := ValidateHelmValuesYAML(bomb); prob != YAMLTooLarge {
		t.Errorf("8^6 anchor bomb prob = %v, want YAMLTooLarge", prob)
	}
}
