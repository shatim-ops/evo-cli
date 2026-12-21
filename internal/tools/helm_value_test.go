// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/secretsent"
)

// k8s_helm refuses a repo_url or an action it cannot take without
// repeating it: a URL may carry user:pass, an action may be anything typed
// (#2356).
func TestK8sHelm_RefusalDoesNotRepeatTheValue(t *testing.T) {
	const secret = "s3cr3tHelmT27183650904512"
	r := newTestServer(t)
	for _, args := range []map[string]any{
		{"cluster_id": "00000000-0000-4000-8000-0000000000c1", "action": "install", "release": "web", "chart": "repo/web", "repo_url": "ftp://user:" + secret + "@charts.example"},
		{"cluster_id": "00000000-0000-4000-8000-0000000000c1", "action": "install", "release": "web", "chart": "repo/web", "repo_url": "user:" + secret + "@charts.example"},
		{"cluster_id": "00000000-0000-4000-8000-0000000000c1", "action": secret},
	} {
		m, text, isErr := callNamed(t, r, "k8s_helm", args)
		if !isErr || m["reason"] != "USAGE" {
			t.Fatalf("%v: want USAGE: %s", args, text)
		}
		if strings.Contains(text, "s3cr3t") {
			t.Errorf("%v: the refusal repeats the value: %s", args, text)
		}
	}
}

// D114 / #2465: k8s_helm and k8s_kubectl mask secret values passed via set,
// values, --from-literal, set env, run --env and --docker-password across
// preview, error, success (CLI ok and MCP deploying) and stopped_at_limit
// answers, while handing the unmasked values to helm/kubectl on disk.
func TestD114_KubeMasksSetAndValuesSecretsInOutput(t *testing.T) {
	const (
		mSetPass = "MARKER_SET_PASS_2465A"
		mSetURL  = "MARKER_SET_URL_2465B"
		mValPass = "MARKER_VAL_PASS_2465C"
		mValURL  = "MARKER_VAL_URL_2465D"
		benign   = "nginx:1.27-diag"
	)
	markers := []string{mSetPass, mSetURL, mValPass, mValURL}
	assertNoMarker := func(t *testing.T, label, text string) {
		t.Helper()
		for _, mk := range markers {
			if strings.Contains(text, mk) {
				t.Errorf("%s: marker %q leaked in answer:\n%s", label, mk, text)
			}
		}
	}

	baseArgs := func(confirmed bool) map[string]any {
		m := map[string]any{
			"cluster_id": faultCluster,
			"action":     "install",
			"release":    "web",
			"chart":      "repo/web",
			"namespace":  "app",
			"values":     "db:\n  password: " + mValPass + "\ndsn: redis://:" + mValURL + "@cache.internal:6379/0\nimage:\n  repository: " + benign + "\n",
			"set": []any{
				"auth.rootPassword=" + mSetPass,
				"databaseUrl=postgres://app:" + mSetURL + "@db.internal:5432/app",
			},
		}
		if confirmed {
			m["confirmed"] = true
		}
		return m
	}

	t.Run("helm preview, error and success", func(t *testing.T) {
		r := budgetAPIRegistry(t, &faultAPI{})
		origHelm := runHelm
		t.Cleanup(func() { runHelm = origHelm })

		mode := "ok"
		var gotOnDisk string
		runHelm = func(_ context.Context, _ string, _ time.Duration, args ...string) (string, error) {
			var parts []string
			for i, a := range args {
				parts = append(parts, a)
				if i > 0 && args[i-1] == "-f" {
					if b, err := os.ReadFile(a); err == nil {
						parts = append(parts, string(b))
					}
				}
			}
			gotOnDisk = strings.Join(parts, "\n")
			flat := strings.ReplaceAll(gotOnDisk, "\n", " ")
			if mode == "fail" {
				return "Error: INSTALLATION FAILED: " + flat, errors.New("exit status 1")
			}
			return "STATUS: deployed (" + flat + ")", nil
		}

		// 1. Preview (without confirmed): no marker in preview.
		text, isErr := r.handlers["k8s_helm"](context.Background(), baseArgs(false))
		if !isErr || !strings.Contains(text, `"confirmation_required"`) {
			t.Fatalf("preview: isErr=%v, %s", isErr, text)
		}
		assertNoMarker(t, "preview", text)

		// 2. Failure quoting values and set: markers masked, error text and benign value stay.
		mode = "fail"
		text, isErr = r.handlers["k8s_helm"](context.Background(), baseArgs(true))
		if !isErr {
			t.Fatalf("expected failure, got: %s", text)
		}
		assertNoMarker(t, "helm failure", text)
		if !strings.Contains(text, "INSTALLATION FAILED") || !strings.Contains(text, benign) || !strings.Contains(text, "[redacted]") {
			t.Errorf("helm failure lost diagnostic text or mask: %s", text)
		}

		// 3. CLI unbudgeted success: markers masked in output, helm received real values on disk.
		mode = "ok"
		text, isErr = r.handlers["k8s_helm"](context.Background(), baseArgs(true))
		var ans map[string]any
		if err := json.Unmarshal([]byte(text), &ans); err != nil || isErr || ans["status"] != "ok" {
			t.Fatalf("helm success: isErr=%v, %s", isErr, text)
		}
		assertNoMarker(t, "helm success (CLI)", text)
		if !strings.Contains(ans["output"].(string), "STATUS: deployed") || !strings.Contains(ans["output"].(string), benign) {
			t.Errorf("helm success output missing status or benign text: %s", text)
		}
		for _, mk := range markers {
			if !strings.Contains(gotOnDisk, mk) {
				t.Errorf("helm binary did not receive real secret %q on disk:\n%s", mk, gotOnDisk)
			}
		}

		// 4. MCP budgeted deploying (generous 30s budget — deterministic, no 1s race).
		r.SetCallBudget(30 * time.Second)
		text, isErr = r.handlers["k8s_helm"](context.Background(), baseArgs(true))
		if err := json.Unmarshal([]byte(text), &ans); err != nil || isErr || ans["status"] != "deploying" {
			t.Fatalf("helm MCP deploying: isErr=%v, %s", isErr, text)
		}
		assertNoMarker(t, "helm deploying (MCP)", text)
	})

	t.Run("helm and kubectl stopped_at_limit mask output deterministically", func(t *testing.T) {
		r := budgetAPIRegistry(t, &faultAPI{})
		r.SetCallBudget(30 * time.Second)

		origHelm, origKubectl := runHelm, runKubectl
		t.Cleanup(func() {
			runHelm = origHelm
			runKubectl = origKubectl
		})

		// Stopped during repo add with values, secret & benign set, raw
		// percent-encoded repo_url and chart userinfo: the ENTIRE JSON answer
		// (including next_args, output and next) contains zero markers.
		const (
			repoRawPass  = "REPO%2FSEC%20PASS%402465E"
			repoDecPass  = "REPO/SEC PASS@2465E"
			chartRawPass = "CHART%2FSEC%20PASS%402465F"
			chartDecPass = "CHART/SEC PASS@2465F"
		)
		runHelm = func(_ context.Context, _ string, _ time.Duration, _ ...string) (string, error) {
			return "adding repo with " + repoRawPass + " / " + repoDecPass + " / " + chartRawPass + " / " + chartDecPass + " and " + mSetPass,
				fmt.Errorf("helm timed out: %w", context.DeadlineExceeded)
		}
		repoArgs := baseArgs(true)
		repoArgs["repo_url"] = "https://user:" + repoRawPass + "@charts.example.com/repo"
		repoArgs["chart"] = "https://user:" + chartRawPass + "@charts.example.com/charts/web-1.0.tgz"
		repoArgs["set"] = []any{
			"auth.rootPassword=" + mSetPass,
			"service.type=ClusterIP",
		}
		text, isErr := r.handlers["k8s_helm"](context.Background(), repoArgs)
		var ans map[string]any
		if err := json.Unmarshal([]byte(text), &ans); err != nil || isErr || ans["status"] != "stopped_at_limit" || ans["stage"] != "repo add" {
			t.Fatalf("helmAtLimit repo add: isErr=%v, %s", isErr, text)
		}
		assertNoMarker(t, "helmAtLimit repo add full JSON", text)
		for _, leak := range []string{repoRawPass, repoDecPass, chartRawPass, chartDecPass, "REPO%2FSEC", "CHART%2FSEC"} {
			if strings.Contains(text, leak) {
				t.Errorf("helmAtLimit repo add leaked %q in full JSON:\n%s", leak, text)
			}
		}
		if !strings.Contains(ans["output"].(string), "[redacted]") {
			t.Errorf("helmAtLimit repo add did not mask output: %s", text)
		}
		nextArgs, _ := ans["next_args"].(map[string]any)
		if _, hasVals := nextArgs["values"]; hasVals {
			t.Errorf("helmAtLimit repo add kept values in next_args: %v", nextArgs)
		}
		if _, hasConf := nextArgs["confirmed"]; hasConf {
			t.Errorf("helmAtLimit repo add kept confirmed in next_args after stripping secrets: %v", nextArgs)
		}
		if _, hasRepo := nextArgs["repo_url"]; hasRepo {
			t.Errorf("helmAtLimit repo add kept credentialed repo_url in next_args: %v", nextArgs)
		}
		if _, hasChart := nextArgs["chart"]; hasChart {
			t.Errorf("helmAtLimit repo add kept credentialed chart in next_args: %v", nextArgs)
		}
		if gotSet := helmSetArgs(nextArgs["set"]); len(gotSet) != 1 || gotSet[0] != "service.type=ClusterIP" {
			t.Errorf("helmAtLimit repo add next_args.set = %v, want [service.type=ClusterIP]", gotSet)
		}

		// Direct helmAtLimit checks (#2465):
		// 1) Benign values stay in next_args and confirmed remains true.
		benignLimit := helmAtLimit("fetching index", "repo add", map[string]any{
			"cluster_id": faultCluster,
			"action":     "install",
			"release":    "web",
			"chart":      "repo/web",
			"repo_url":   "https://charts.example.com",
			"values":     "replicaCount: 3\n",
			"set":        []any{"service.type=ClusterIP"},
			"confirmed":  true,
		})
		bNext, _ := benignLimit["next_args"].(map[string]any)
		if bNext["values"] != "replicaCount: 3\n" || bNext["confirmed"] != true {
			t.Errorf("direct helmAtLimit dropped benign values or confirmed: %v", bNext)
		}

		// 2) Split secret pair across 2 set elements + benign values:
		//    secret removed, benign values & safe set kept, confirmed dropped.
		const splitSecret = "MARKER_SPLIT_PAIR_2465G"
		splitLimit := helmAtLimit("fetching index", "repo update", map[string]any{
			"cluster_id": faultCluster,
			"action":     "upgrade",
			"release":    "web",
			"chart":      "repo/web",
			"repo_url":   "https://charts.example.com",
			"values":     "replicaCount: 3\n",
			"set": []any{
				"env[0].name=API_TOKEN",
				"env[0].value=" + splitSecret,
				"replicaCount=2",
			},
			"confirmed": true,
		})
		splitJSON := toJSON(splitLimit)
		if strings.Contains(splitJSON, splitSecret) {
			t.Errorf("direct helmAtLimit leaked split-pair secret in JSON: %s", splitJSON)
		}
		sNext, _ := splitLimit["next_args"].(map[string]any)
		if _, hasConf := sNext["confirmed"]; hasConf {
			t.Errorf("direct helmAtLimit kept confirmed after stripping split-pair set: %v", sNext)
		}
		if sNext["values"] != "replicaCount: 3\n" {
			t.Errorf("direct helmAtLimit dropped benign values on set strip: %v", sNext)
		}
		if !strings.Contains(strings.Join(helmSetArgs(sNext["set"]), ","), "replicaCount=2") {
			t.Errorf("direct helmAtLimit lost safe set replicaCount=2: %v", sNext["set"])
		}

		// 3) Unencoded '/', '?' and '#' in chart and repo_url passwords:
		//    stripped from next_args and confirmed dropped.
		const (
			slashPass = "Ab/Cd+Ef_B64PASS"
			qhPass    = "p?q#r_QHPASS"
		)
		urlLimit := helmAtLimit("fetching chart", "repo add", map[string]any{
			"cluster_id": faultCluster,
			"action":     "install",
			"release":    "web",
			"chart":      "https://ops:" + slashPass + "@charts.example.com/app",
			"repo_url":   "https://ops:" + qhPass + "@charts.example.com/repo",
			"confirmed":  true,
		})
		urlJSON := toJSON(urlLimit)
		if strings.Contains(urlJSON, slashPass) || strings.Contains(urlJSON, qhPass) {
			t.Errorf("direct helmAtLimit leaked unencoded URL password in JSON: %s", urlJSON)
		}
		uNext, _ := urlLimit["next_args"].(map[string]any)
		if _, hasChart := uNext["chart"]; hasChart {
			t.Errorf("direct helmAtLimit kept chart with unencoded '/' password: %v", uNext)
		}
		if _, hasRepo := uNext["repo_url"]; hasRepo {
			t.Errorf("direct helmAtLimit kept repo_url with unencoded '?#' password: %v", uNext)
		}
		if _, hasConf := uNext["confirmed"]; hasConf {
			t.Errorf("direct helmAtLimit kept confirmed after stripping URL userinfo: %v", uNext)
		}

		// 4) Broken YAML (including single-line flow mapping db: {password: ...})
		//    in direct helmAtLimit strips values and drops confirmed; through
		//    k8s_helm it is refused early with USAGE without echoing secrets,
		//    while valid YAML with quoted "true"/"false"/"null" masks them at
		//    stopped_at_limit.
		brokenBoolLimit := helmAtLimit(
			"Error: invalid values: tok=true secret=false pass=null",
			"repo add",
			map[string]any{
				"cluster_id": faultCluster,
				"action":     "install",
				"release":    "web",
				"chart":      "https://charts.example.com:8443/packages/@team.io/chart.tgz",
				"repo_url":   "https://charts.example.com:8443/repo?maintainer=ops@example.com",
				"values":     "api_token: \"true\"\nclient_secret: 'false'\ndb_password: \"null\"\ncorrupt: [unclosed\n",
				"confirmed":  true,
			},
		)
		bbNext, _ := brokenBoolLimit["next_args"].(map[string]any)
		if _, hasVals := bbNext["values"]; hasVals {
			t.Errorf("cleanHelmNextArgs kept broken YAML with quoted bool/null secrets: %v", bbNext)
		}
		if _, hasConf := bbNext["confirmed"]; hasConf {
			t.Errorf("helmAtLimit kept confirmed after stripping broken YAML quoted bool/null secrets: %v", bbNext)
		}
		if bbNext["chart"] != "https://charts.example.com:8443/packages/@team.io/chart.tgz" {
			t.Errorf("cleanHelmNextArgs stripped safe port+@ chart URL: %v", bbNext)
		}

		// Single-line flow mapping db: {password: ...} (broken/unclosed) in
		// direct helmAtLimit must strip values and drop confirmed.
		const flowSec = "MARKER_FLOW_SINGLE_2465"
		flowLimit := helmAtLimit("fetching repo", "repo add", map[string]any{
			"cluster_id": faultCluster,
			"action":     "install",
			"release":    "web",
			"chart":      "repo/web",
			"repo_url":   "https://charts.example.com",
			"values":     "db: {password: " + flowSec,
			"confirmed":  true,
		})
		flowJSON := toJSON(flowLimit)
		if strings.Contains(flowJSON, flowSec) {
			t.Errorf("helmAtLimit leaked single-line flow secret: %s", flowJSON)
		}
		fNext, _ := flowLimit["next_args"].(map[string]any)
		if _, hasVals := fNext["values"]; hasVals {
			t.Errorf("cleanHelmNextArgs kept single-line flow secret YAML: %v", fNext)
		}
		if _, hasConf := fNext["confirmed"]; hasConf {
			t.Errorf("helmAtLimit kept confirmed after stripping single-line flow YAML: %v", fNext)
		}

		// Cross-source values (name: API_TOKEN) + set (env[0].value=SECRET) at
		// repo add budget limit: masked in output, stripped from next_args.set,
		// and confirmed dropped.
		const crossSec = "MARKER_CROSS_VALSET_2465"
		runHelm = func(_ context.Context, _ string, _ time.Duration, _ ...string) (string, error) {
			return "repo add progress: " + crossSec, fmt.Errorf("helm timed out: %w", context.DeadlineExceeded)
		}
		csText, csIsErr := r.handlers["k8s_helm"](context.Background(), map[string]any{
			"cluster_id": faultCluster,
			"action":     "install",
			"release":    "web",
			"chart":      "repo/web",
			"repo_url":   "https://charts.example.com",
			"values":     "env:\n  - name: API_TOKEN\n",
			"set":        []any{"env[0].value=" + crossSec, "replicaCount=2"},
			"confirmed":  true,
		})
		if csIsErr {
			t.Fatalf("k8s_helm cross-source stopped_at_limit returned error: %s", csText)
		}
		if strings.Contains(csText, crossSec) {
			t.Errorf("cross-source values+set secret leaked in stopped_at_limit JSON: %s", csText)
		}
		var csAns map[string]any
		if err := json.Unmarshal([]byte(csText), &csAns); err != nil {
			t.Fatal(err)
		}
		csNext, _ := csAns["next_args"].(map[string]any)
		if _, hasConf := csNext["confirmed"]; hasConf {
			t.Errorf("cross-source values+set kept confirmed in next_args: %v", csNext)
		}
		if gotSet := helmSetArgs(csNext["set"]); len(gotSet) != 1 || gotSet[0] != "replicaCount=2" {
			t.Errorf("cross-source next_args.set = %v, want [replicaCount=2]", gotSet)
		}

		// Through full k8s_helm handler: broken YAML is refused early with USAGE
		// (0 secret echo), and valid YAML with quoted "true"/"false"/"null" masks
		// them at repo add budget limit.
		bbBrokenText, bbBrokenErr := r.handlers["k8s_helm"](context.Background(), map[string]any{
			"cluster_id": faultCluster,
			"action":     "install",
			"release":    "web",
			"chart":      "https://charts.example.com:8443/packages/@team.io/chart.tgz",
			"repo_url":   "https://charts.example.com:8443/repo?maintainer=ops@example.com",
			"values":     "api_token: \"true\"\nclient_secret: 'false'\ndb_password: \"null\"\ncorrupt: [unclosed\n",
			"confirmed":  true,
		})
		if !bbBrokenErr || !strings.Contains(bbBrokenText, `"USAGE"`) {
			t.Fatalf("k8s_helm broken YAML expected early USAGE refusal, got isErr=%v: %s", bbBrokenErr, bbBrokenText)
		}
		runHelm = func(_ context.Context, _ string, _ time.Duration, _ ...string) (string, error) {
			return "repo error: tok=true secret=false pass=null", fmt.Errorf("helm timed out: %w", context.DeadlineExceeded)
		}
		bbText, bbIsErr := r.handlers["k8s_helm"](context.Background(), map[string]any{
			"cluster_id": faultCluster,
			"action":     "install",
			"release":    "web",
			"chart":      "https://charts.example.com:8443/packages/@team.io/chart.tgz",
			"repo_url":   "https://charts.example.com:8443/repo?maintainer=ops@example.com",
			"values":     "api_token: \"true\"\nclient_secret: 'false'\ndb_password: \"null\"\n",
			"confirmed":  true,
		})
		if bbIsErr {
			t.Fatalf("k8s_helm valid quoted bools returned error: %s", bbText)
		}
		for _, tok := range []string{"true", "false", "null"} {
			if strings.Contains(bbText, tok) {
				t.Errorf("valid YAML quoted %q leaked in full stopped_at_limit JSON: %s", tok, bbText)
			}
		}

		// Stopped during helm status read with stray sensitive args: full JSON has zero markers and no confirmed.
		statusArgs := baseArgs(true)
		statusArgs["action"] = "status"
		statusArgs["repo_url"] = "https://user:" + repoRawPass + "@charts.example.com/repo"
		text, isErr = r.handlers["k8s_helm"](context.Background(), statusArgs)
		if err := json.Unmarshal([]byte(text), &ans); err != nil || isErr || ans["status"] != "stopped_at_limit" || ans["stage"] != "status" {
			t.Fatalf("helmAtLimit status: isErr=%v, %s", isErr, text)
		}
		assertNoMarker(t, "helmAtLimit status full JSON", text)
		if strings.Contains(text, repoRawPass) || strings.Contains(text, repoDecPass) {
			t.Errorf("helmAtLimit status leaked URL secret in full JSON:\n%s", text)
		}

		// Stopped during main helm install: output quoting values and set secrets is masked.
		runHelm = func(_ context.Context, _ string, _ time.Duration, _ ...string) (string, error) {
			return "hook pending: " + mValPass + " " + mValURL + " (" + benign + ")", fmt.Errorf("helm timed out: %w", context.DeadlineExceeded)
		}
		text, isErr = r.handlers["k8s_helm"](context.Background(), baseArgs(true))
		if err := json.Unmarshal([]byte(text), &ans); err != nil || isErr || ans["status"] != "stopped_at_limit" || ans["stage"] != "install" {
			t.Fatalf("helmAtLimit install: isErr=%v, %s", isErr, text)
		}
		assertNoMarker(t, "helmAtLimit install", text)
		if !strings.Contains(ans["output"].(string), benign) || !strings.Contains(ans["output"].(string), "[redacted]") {
			t.Errorf("helmAtLimit install lost benign text or mask: %s", text)
		}

		// Stopped during kubectl read: output is masked and secret flags/literals are omitted from next_args.
		runKubectl = func(_ context.Context, _, _ string, _ time.Duration, _ ...string) (string, error) {
			return "waiting with " + mValPass + " and " + mSetPass, fmt.Errorf("kubectl timed out: %w", context.DeadlineExceeded)
		}
		kText, kErr := r.handlers["k8s_kubectl"](context.Background(), map[string]any{
			"cluster_id": faultCluster,
			"args":       "wait --for=condition=Ready pod/web -n app --set password=" + mValPass + " --from-literal=api_key=" + mSetPass,
			"confirmed":  true,
		})
		var kAns map[string]any
		if err := json.Unmarshal([]byte(kText), &kAns); err != nil || kErr || kAns["status"] != "stopped_at_limit" {
			t.Fatalf("kubectlAtLimit returned error: isErr=%v, %s", kErr, kText)
		}
		assertNoMarker(t, "kubectlAtLimit read full JSON", kText)
		kNextArgs, _ := kAns["next_args"].(map[string]any)
		if kNextArgs["args"] != "wait --for=condition=Ready pod/web -n app" {
			t.Errorf("kubectlAtLimit next_args.args = %v, want safe read args only", kNextArgs["args"])
		}
	})

	t.Run("kubectl commas, braces, flags before env, run --env and --docker-password", func(t *testing.T) {
		r := budgetAPIRegistry(t, &faultAPI{})
		origKubectl := runKubectl
		t.Cleanup(func() { runKubectl = origKubectl })
		runKubectl = func(_ context.Context, _, _ string, _ time.Duration, args ...string) (string, error) {
			return "applied: " + strings.Join(args, " "), errors.New("exit status 1")
		}
		for _, tc := range []struct {
			name    string
			rawArgs string
			parts   []string
		}{
			{
				name:    "from-literal and set env with flags between set and env",
				rawArgs: "set -n prod -c app env deploy/web DB_PASSWORD=K_PART1,K_PART2 --from-literal=password={K_B1,K_B2}",
				parts:   []string{"K_PART1", "K_PART2", "K_B1", "K_B2"},
			},
			{
				name:    "run --env and --docker-password",
				rawArgs: "run job --image=busybox --env=SECRET_TOKEN=R_TOK1,R_TOK2 --env API_KEY={R_K1,R_K2} --docker-password=D_PASS1,D_PASS2 --docker-username=ops",
				parts:   []string{"R_TOK1", "R_TOK2", "R_K1", "R_K2", "D_PASS1", "D_PASS2"},
			},
		} {
			kText, kErr := r.handlers["k8s_kubectl"](context.Background(), map[string]any{
				"cluster_id": faultCluster,
				"args":       tc.rawArgs,
				"confirmed":  true,
			})
			if !kErr {
				t.Fatalf("%s: expected kubectl error: %s", tc.name, kText)
			}
			for _, p := range tc.parts {
				if strings.Contains(kText, p) {
					t.Errorf("%s: secret part %q leaked in answer:\n%s", tc.name, p, kText)
				}
			}
			if !strings.Contains(kText, "[redacted]") {
				t.Errorf("%s: missing [redacted] in answer:\n%s", tc.name, kText)
			}
		}
	})
}

// #2410 / #2465: k8s_kubectl refuses a leading flag before the command with
// USAGE (word 1) without echoing the marker, and k8s_helm refuses invalid,
// deep, cyclic or anchor-bloated YAML early with USAGE before consent.
func TestKube_LeadingFlagAndInvalidYAMLEarlyUsage(t *testing.T) {
	r := newTestServer(t)

	// 1. k8s_kubectl with leading flag: USAGE + word 1 + 0 marker echo (with or without confirmed).
	const marker = "MARKER_ARG_909"
	for _, confirmed := range []bool{false, true} {
		args := map[string]any{"cluster_id": faultCluster, "args": "--" + marker + " get pods"}
		if confirmed {
			args["confirmed"] = true
		}
		m, text, isErr := callNamed(t, r, "k8s_kubectl", args)
		if !isErr || m["reason"] != "USAGE" {
			t.Fatalf("leading flag (confirmed=%v): want USAGE, got isErr=%v: %s", confirmed, isErr, text)
		}
		if strings.Contains(text, marker) || strings.Contains(text, "confirmation_required") {
			t.Errorf("leading flag (confirmed=%v) leaked marker or asked for consent: %s", confirmed, text)
		}
		if !strings.Contains(text, "word 1") {
			t.Errorf("leading flag (confirmed=%v) missing word 1: %s", confirmed, text)
		}
	}

	// 2. k8s_helm invalid/deep/cyclic/bloated YAML: USAGE before consent, 0 secret echo.
	var deep strings.Builder
	deep.WriteString("m0: &m0\n  password: DEEP_YAML_SEC_1\n")
	for i := 1; i <= 64; i++ {
		deep.WriteString("m" + strconv.Itoa(i) + ": &m" + strconv.Itoa(i) + "\n  <<: *m" + strconv.Itoa(i-1) + "\n")
	}
	bomb := strings.Join([]string{
		"a: &a [BOMB_SEC_1, 1, 1, 1, 1, 1, 1, 1]",
		"b: &b [*a, *a, *a, *a, *a, *a, *a, *a]",
		"c: &c [*b, *b, *b, *b, *b, *b, *b, *b]",
		"d: &d [*c, *c, *c, *c, *c, *c, *c, *c]",
		"e: &e [*d, *d, *d, *d, *d, *d, *d, *d]",
		"f: &f [*e, *e, *e, *e, *e, *e, *e, *e]",
	}, "\n")
	for _, tc := range []struct {
		name   string
		values string
		secret string
	}{
		{"invalid syntax", ": [\npassword: SYNTAX_SEC_1", "SYNTAX_SEC_1"},
		{"64-level merge", deep.String(), "DEEP_YAML_SEC_1"},
		{"cyclic merge", "base: &base\n  password: CYCLE_SEC_1\n  <<: *base\n", "CYCLE_SEC_1"},
		{"8^6 anchor bomb", bomb, "BOMB_SEC_1"},
	} {
		for _, confirmed := range []bool{false, true} {
			args := map[string]any{
				"cluster_id": faultCluster,
				"action":     "install",
				"release":    "web",
				"chart":      "repo/web",
				"values":     tc.values,
			}
			if confirmed {
				args["confirmed"] = true
			}
			m, text, isErr := callNamed(t, r, "k8s_helm", args)
			if !isErr || m["reason"] != "USAGE" {
				t.Fatalf("%s (confirmed=%v): want USAGE, got isErr=%v: %s", tc.name, confirmed, isErr, text)
			}
			if strings.Contains(text, tc.secret) || strings.Contains(text, "confirmation_required") {
				t.Errorf("%s (confirmed=%v): leaked secret or asked for consent: %s", tc.name, confirmed, text)
			}
		}
	}
}

// D114 / #2465: when the error returned by helm or kubectl itself
// contains a secret value, maskKubeErr masks it in the answer's error field
// while preserving the underlying error chain for classification.
func TestD114_MaskKubeErr_MasksErrorAndPreservesChain(t *testing.T) {
	const (
		errSecret  = "MARKER_ERR_SECRET_2465A"
		hintSecret = "MARKER_HINT_SECRET_2465B"
	)
	r := budgetAPIRegistry(t, &faultAPI{})
	origHelm, origKubectl := runHelm, runKubectl
	t.Cleanup(func() {
		runHelm = origHelm
		runKubectl = origKubectl
	})

	// 1. planK8sHelm: error wrapping exec.ErrNotFound keeps CONFIG_INVALID and masks secret.
	runHelm = func(_ context.Context, _ string, _ time.Duration, _ ...string) (string, error) {
		return "out", fmt.Errorf("helm failed for %s: %w", errSecret, exec.ErrNotFound)
	}
	text, isErr := r.handlers["k8s_helm"](context.Background(), map[string]any{
		"cluster_id": faultCluster,
		"action":     "install",
		"release":    "web",
		"chart":      "repo/web",
		"set":        []any{"auth.password=" + errSecret},
		"confirmed":  true,
	})
	var m map[string]any
	if err := json.Unmarshal([]byte(text), &m); err != nil || !isErr {
		t.Fatalf("helm error: isErr=%v, %s", isErr, text)
	}
	if strings.Contains(text, errSecret) || !strings.Contains(m["error"].(string), "[redacted]") {
		t.Errorf("helm error leaked secret: %s", text)
	}
	if m["reason"] != clierrors.CodeConfigInvalid {
		t.Errorf("helm error lost exec.ErrNotFound chain: got reason %v, want %s (%s)", m["reason"], clierrors.CodeConfigInvalid, text)
	}

	// 2. planK8sHelm repo add stage: error wrapping DeadlineExceeded (unbudgeted) keeps API_UNREACHABLE and masks secret.
	runHelm = func(_ context.Context, _ string, _ time.Duration, _ ...string) (string, error) {
		return "repo out", fmt.Errorf("repo add %s: %w", errSecret, context.DeadlineExceeded)
	}
	text, isErr = r.handlers["k8s_helm"](context.Background(), map[string]any{
		"cluster_id": faultCluster,
		"action":     "install",
		"release":    "web",
		"chart":      "repo/web",
		"repo_url":   "https://user:" + errSecret + "@charts.example.com",
		"confirmed":  true,
	})
	if err := json.Unmarshal([]byte(text), &m); err != nil || !isErr {
		t.Fatalf("helm repo error: isErr=%v, %s", isErr, text)
	}
	if strings.Contains(text, errSecret) || m["reason"] != clierrors.CodeAPIUnreachable {
		t.Errorf("helm repo error leaked secret or lost DeadlineExceeded chain: %s", text)
	}

	// 3. planK8sKubectl: CLIError with secret in message and hint masks both and keeps code/cause.
	runKubectl = func(_ context.Context, _, _ string, _ time.Duration, _ ...string) (string, error) {
		return "kout", clierrors.Wrap(clierrors.CodeAPIError, "bad "+errSecret, "fix "+hintSecret, context.DeadlineExceeded)
	}
	text, isErr = r.handlers["k8s_kubectl"](context.Background(), map[string]any{
		"cluster_id": faultCluster,
		"args":       "create secret generic s --from-literal=password=" + errSecret + " --docker-password=" + hintSecret,
		"confirmed":  true,
	})
	if err := json.Unmarshal([]byte(text), &m); err != nil || !isErr {
		t.Fatalf("kubectl error: isErr=%v, %s", isErr, text)
	}
	if strings.Contains(text, errSecret) || strings.Contains(text, hintSecret) {
		t.Errorf("kubectl error leaked secret in message or hint: %s", text)
	}
	if m["reason"] != clierrors.CodeAPIError {
		t.Errorf("kubectl error lost CLIError code: %s", text)
	}
	if wrapped := maskKubeErr(fmt.Errorf("wrap %s: %w", errSecret, exec.ErrNotFound), []string{errSecret}); !errors.Is(wrapped, exec.ErrNotFound) {
		t.Errorf("maskKubeErr did not preserve errors.Is(exec.ErrNotFound): %v", wrapped)
	}
}

// D6 / #2353 / #2410: kubectlAtLimit gates verb against
// kubetools.Verbs on both the read-only branch and the mutating branch in both
// English and Russian.
func TestD6_KubectlAtLimit_VerbGateReadAndWrite(t *testing.T) {
	const secretVerb = "SYNTH_NONVERB_2410"
	old := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(old) })

	for _, lang := range []string{i18n.EN, i18n.RU} {
		i18n.SetLang(lang)
		// Read-only args with a non-verb passed to kubectlAtLimit: must NOT echo secretVerb.
		roAns := kubectlAtLimit("waiting", secretVerb, map[string]any{
			"cluster_id": faultCluster,
			"args":       "wait --for=condition=Ready pod/web",
		})
		if next, _ := roAns["next"].(string); strings.Contains(next, secretVerb) || next == "" {
			t.Errorf("%s read branch leaked non-verb: %q", lang, next)
		}
		// Mutating args with a non-verb: must NOT echo secretVerb.
		mutAns := kubectlAtLimit("waiting", secretVerb, map[string]any{
			"cluster_id": faultCluster,
			"args":       secretVerb + " pod/web",
		})
		if next, _ := mutAns["next"].(string); strings.Contains(next, secretVerb) || next == "" {
			t.Errorf("%s write branch leaked non-verb: %q", lang, next)
		}
		// Known verbs are still named on both branches.
		roKnown := kubectlAtLimit("waiting", "wait", map[string]any{
			"cluster_id": faultCluster,
			"args":       "wait --for=condition=Ready pod/web",
		})
		if next, _ := roKnown["next"].(string); !strings.Contains(next, "kubectl wait") {
			t.Errorf("%s read branch did not name known verb 'wait': %q", lang, next)
		}
		mutKnown := kubectlAtLimit("waiting", "delete", map[string]any{
			"cluster_id": faultCluster,
			"args":       "delete pod/web",
		})
		if next, _ := mutKnown["next"].(string); !strings.Contains(next, "kubectl delete") {
			t.Errorf("%s write branch did not name known verb 'delete': %q", lang, next)
		}
	}
}

// #2465: both k8s_helm and k8s_kubectl state their output-masking boundary and
// what remains unmasked in both English and Russian descriptions.
func TestKubeDescriptions_MaskingBoundaryParity(t *testing.T) {
	r := New(nil)
	for _, tc := range []struct {
		name   string
		wantEN []string
		wantRU []string
	}{
		{
			name:   "k8s_helm",
			wantEN: []string{"Output masks set/values credential keys", "URL passwords", "not other keys", "stopped_at_limit drops secret next_args and consent"},
			wantRU: []string{"В выводе скрываются значения set и values", "ключами учётных данных", "пароли в URL", "но не секреты под другими ключами", "при stopped_at_limit чувствительные аргументы и подтверждение исключаются из next_args"},
		},
		{
			name:   "k8s_kubectl",
			wantEN: []string{"known kubectl command", "unknown verbs refused", "Output masks --from-literal/env/--set credential keys", "--docker-password", "URL passwords", "not other args", "stopped_at_limit omits secret next_args"},
			wantRU: []string{"Известная команда kubectl", "неизвестные глаголы отклоняются", "В выводе скрываются значения под ключами учётных данных", "--from-literal", "set env", "run --env", "--docker-password", "пароли в URL", "но не другие аргументы", "при stopped_at_limit секретные аргументы исключаются из next_args"},
		},
	} {
		tl, ok := r.Lookup(tc.name)
		if !ok {
			t.Fatalf("missing tool %s", tc.name)
		}
		ru := toolsRU[tc.name].Long
		for _, w := range tc.wantEN {
			if !strings.Contains(tl.Description, w) {
				t.Errorf("%s EN description missing %q:\n%s", tc.name, w, tl.Description)
			}
		}
		for _, w := range tc.wantRU {
			if !strings.Contains(ru, w) {
				t.Errorf("%s RU description missing %q:\n%s", tc.name, w, ru)
			}
		}
	}
	htl, _ := r.Lookup("k8s_helm")
	props, _ := htl.InputSchema["properties"].(map[string]any)
	verProp, _ := props["version"].(map[string]any)
	if verDesc, _ := verProp["description"].(string); !strings.Contains(verDesc, "a repeat may change it") {
		t.Errorf("k8s_helm version description missing 'a repeat may change it': %q", verDesc)
	}
}

func TestK8sKubectl_OptionsVerbAllowed(t *testing.T) {
	r := budgetAPIRegistry(t, &faultAPI{})
	origKubectl := runKubectl
	t.Cleanup(func() { runKubectl = origKubectl })
	runKubectl = func(_ context.Context, _, _ string, _ time.Duration, args ...string) (string, error) {
		return "The following options can be passed to any command: " + strings.Join(args, " "), nil
	}

	if got := secretsent.KubectlValues([]string{"options"}); len(got) != 0 {
		t.Errorf("secretsent.KubectlValues([options]) = %v, want empty", got)
	}
	for _, confirmed := range []bool{false, true} {
		args := map[string]any{"cluster_id": faultCluster, "args": "options"}
		if confirmed {
			args["confirmed"] = true
		}
		text, isErr := r.handlers["k8s_kubectl"](context.Background(), args)
		if isErr {
			t.Fatalf("k8s_kubectl options (confirmed=%v) returned error: %s", confirmed, text)
		}
		var ans map[string]any
		if err := json.Unmarshal([]byte(text), &ans); err != nil {
			t.Fatalf("invalid JSON (confirmed=%v): %v: %s", confirmed, err, text)
		}
		if ans["status"] != "ok" {
			t.Errorf("k8s_kubectl options (confirmed=%v) status = %v, want ok (%s)", confirmed, ans["status"], text)
		}
		if out, _ := ans["output"].(string); !strings.Contains(out, "options") {
			t.Errorf("k8s_kubectl options (confirmed=%v) masked or lost 'options': %q", confirmed, out)
		}
	}
}

func TestK8sKubectl_HelpAndKubercVerbs(t *testing.T) {
	r := budgetAPIRegistry(t, &faultAPI{})
	origKubectl := runKubectl
	t.Cleanup(func() { runKubectl = origKubectl })
	runKubectl = func(_ context.Context, _, _ string, _ time.Duration, args ...string) (string, error) {
		return "ok: " + strings.Join(args, " "), nil
	}

	for _, cmd := range [][]string{{"help", "get"}, {"kuberc", "view"}} {
		if got := secretsent.KubectlValues(cmd); len(got) != 0 {
			t.Errorf("secretsent.KubectlValues(%v) = %v, want empty", cmd, got)
		}
	}

	// help get is read-only and passes without USAGE or confirmation_required.
	for _, confirmed := range []bool{false, true} {
		args := map[string]any{"cluster_id": faultCluster, "args": "help get"}
		if confirmed {
			args["confirmed"] = true
		}
		text, isErr := r.handlers["k8s_kubectl"](context.Background(), args)
		if isErr {
			t.Fatalf("k8s_kubectl help get (confirmed=%v) returned error: %s", confirmed, text)
		}
		var ans map[string]any
		if err := json.Unmarshal([]byte(text), &ans); err != nil {
			t.Fatalf("invalid JSON (confirmed=%v): %v: %s", confirmed, err, text)
		}
		if ans["status"] != "ok" {
			t.Errorf("k8s_kubectl help get (confirmed=%v) status = %v, want ok (%s)", confirmed, ans["status"], text)
		}
		if out, _ := ans["output"].(string); !strings.Contains(out, "help get") {
			t.Errorf("k8s_kubectl help get (confirmed=%v) masked or lost args: %q", confirmed, out)
		}
	}

	// kuberc is a known verb (no false USAGE), but requires consent.
	unconfText, unconfErr := r.handlers["k8s_kubectl"](context.Background(), map[string]any{
		"cluster_id": faultCluster,
		"args":       "kuberc view",
	})
	if !unconfErr || !strings.Contains(unconfText, `"confirmation_required"`) || strings.Contains(unconfText, `"USAGE"`) {
		t.Fatalf("k8s_kubectl kuberc view without confirmed: got (isErr=%v) %s, want confirmation_required without USAGE", unconfErr, unconfText)
	}
	confText, confErr := r.handlers["k8s_kubectl"](context.Background(), map[string]any{
		"cluster_id": faultCluster,
		"args":       "kuberc view",
		"confirmed":  true,
	})
	if confErr || !strings.Contains(confText, `"ok"`) || !strings.Contains(confText, "kuberc view") {
		t.Fatalf("k8s_kubectl kuberc view with confirmed=true failed: (isErr=%v) %s", confErr, confText)
	}

	// Unknown verb still fails with USAGE before consent and without echo.
	for _, confirmed := range []bool{false, true} {
		args := map[string]any{"cluster_id": faultCluster, "args": "frobnicate"}
		if confirmed {
			args["confirmed"] = true
		}
		uText, uErr := r.handlers["k8s_kubectl"](context.Background(), args)
		if !uErr || !strings.Contains(uText, `"USAGE"`) || strings.Contains(uText, `"confirmation_required"`) || strings.Contains(uText, "frobnicate") {
			t.Fatalf("k8s_kubectl frobnicate (confirmed=%v): got (isErr=%v) %s, want USAGE without consent or echo", confirmed, uErr, uText)
		}
	}
}
