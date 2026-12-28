// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/journal"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

func installFakeKubeBin(t *testing.T) {
	t.Helper()
	bin := ensureMCPFakeKubeBinDir(t)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, name := range []string{"kubectl", "helm"} {
		if p, err := exec.LookPath(name); err != nil || filepath.Dir(p) != bin {
			t.Fatalf("fake %s is not first on PATH: %q, %v", name, p, err)
		}
	}
}

// The HTTP policy names a refused kubectl flag or misplaced argument by its
// position and gives a safe next step without repeating any flag value or
// unknown word (#2353, #2410).
func TestKubectlCheck_NamesTheFlagNotItsValue(t *testing.T) {
	const (
		secret  = "s3cr3tHTTP27183650904512"
		secret2 = "s3cr3tSecond99887766"
	)
	origBin := binaryAvailable
	binaryAvailable = func(string) bool { return true }
	t.Cleanup(func() { binaryAvailable = origBin })

	for _, w := range []wording{httpWording, readOnlyWording} {
		for _, f := range []string{
			"--" + secret + "file=x", "--" + secret + "-dir=x", "--" + secret + "_file",
			"--" + secret + "_file=x", "--" + secret + "file", "--token=" + secret,
			"--kubeconfig=" + secret, "--server=https://" + secret, "-s" + secret,
			"--password=" + secret, "--client-key=" + secret, "--edit=" + secret,
			"--v=" + secret, "-v" + secret,
			"--json=" + secret, "--yes=" + secret, "-y=" + secret,
			"--verbose=" + secret, "--no-color=" + secret, "--project-id=" + secret, "--region=" + secret,
		} {
			for _, tc := range []struct {
				fields   []string
				wantWord string
				wantStep string
			}{
				{[]string{"get", "pods", f}, "word 3", ""},
				{[]string{f, "get", "pods"}, "word 1", "put the kubectl command first, flags after it"},
				{[]string{"-n", secret2, f, "get", "pods"}, "word 1", "put the kubectl command first, flags after it"},
			} {
				err := kubectlCheck(tc.fields, false, w)
				if err == nil {
					t.Fatalf("%v: want a refusal", tc.fields)
				}
				low := strings.ToLower(err.Error())
				if strings.Contains(low, "s3cr3t") {
					t.Errorf("%v: the refusal repeats the value: %v", tc.fields, err)
				}
				if !strings.Contains(err.Error(), tc.wantWord) {
					t.Errorf("%v: want %q in %q", tc.fields, tc.wantWord, err.Error())
				}
				if tc.wantStep != "" && !strings.Contains(err.Error(), tc.wantStep) {
					t.Errorf("%v: want safe step %q in %q", tc.fields, tc.wantStep, err.Error())
				}
			}
		}
		// Non-flag unknown word first, and -o with file or secret format:
		// named by word position, never echoed.
		for _, tc := range []struct {
			fields   []string
			wantWord string
			wantStep string
		}{
			{[]string{secret, "get", "pods"}, "word 1", "put the command first, flags after it"},
			{[]string{"token=" + secret, "get", "pods"}, "word 1", "put the command first, flags after it"},
			{[]string{"get", "pods", "-o", "go-template-file=" + secret}, "word 4", "use -o json, -o yaml, -o wide or -o name"},
			{[]string{"get", "pods", "-oJSONPATH-FILE=" + secret}, "word 3", "use -o json, -o yaml, -o wide or -o name"},
			{[]string{"get", "pods", "-o", secret}, "word 4", "use -o json, -o yaml, -o wide or -o name"},
			{[]string{"get", "pods", "-o" + secret}, "word 3", "use -o json, -o yaml, -o wide or -o name"},
			{[]string{"get", "pods", "--output=" + secret}, "word 3", "use -o json, -o yaml, -o wide or -o name"},
			{[]string{"get", "pods", "-o"}, "word 3", "use -o json, -o yaml, -o wide or -o name"},
			{[]string{"get", "secret", "db", "-o", "jsonpath={.data." + secret + "}"}, "word 5", "use -o name or -o wide"},
		} {
			err := kubectlCheck(tc.fields, false, w)
			if err == nil {
				t.Fatalf("%v: want a refusal", tc.fields)
			}
			if strings.Contains(strings.ToLower(err.Error()), "s3cr3t") {
				t.Errorf("%v: the refusal repeats the value: %v", tc.fields, err)
			}
			if !strings.Contains(err.Error(), tc.wantWord) || !strings.Contains(err.Error(), tc.wantStep) {
				t.Errorf("%v: want %q and %q in %q", tc.fields, tc.wantWord, tc.wantStep, err.Error())
			}
		}
		// A flag of the closed list is still named, its value is not.
		err := kubectlCheck([]string{"get", "pods", "--kubeconfig=" + secret}, false, w)
		if err == nil || !strings.Contains(err.Error(), "--kubeconfig") || !strings.Contains(err.Error(), "word 3") || strings.Contains(err.Error(), "s3cr3t") {
			t.Errorf("--kubeconfig: want the flag and word 3 named without its value: %v", err)
		}
		// kubectl explain -o plaintext and -o plaintext-openapiv2 are allowed,
		// while get secret -o plaintext remains refused without --allow-secret-export.
		for _, okFields := range [][]string{
			{"explain", "pods", "-o", "plaintext"},
			{"explain", "pods", "--output=plaintext-openapiv2"},
		} {
			if err := kubectlCheck(okFields, false, w); err != nil {
				t.Errorf("%v: valid explain format refused: %v", okFields, err)
			}
		}
		if err := kubectlCheck([]string{"get", "secret", "db", "-o", "plaintext"}, false, w); err == nil {
			t.Errorf("get secret db -o plaintext allowed without --allow-secret-export")
		}
	}

	// End-to-end through the HTTP policy handler: synthetic credentials before
	// the command never appear anywhere in the JSON tool result.
	s := newTestServer(t)
	s.restrictForHTTP(false)
	for _, rawArgs := range []string{
		"--token=" + secret + " get pods",
		"-n " + secret2 + " --kubeconfig=" + secret + " get pods",
		"--server=https://" + secret + ".example.invalid get pods",
	} {
		text, isErr := call(s, "k8s_kubectl", map[string]any{
			"cluster_id": "00000000-0000-4000-8000-0000000000c1",
			"args":       rawArgs,
		})
		if !isErr {
			t.Fatalf("%q: expected error over HTTP, got: %s", rawArgs, text)
		}
		low := strings.ToLower(text)
		if strings.Contains(low, "s3cr3t") {
			t.Errorf("%q: marker leaked in HTTP response: %s", rawArgs, text)
		}
		if !strings.Contains(text, "word 1") || !strings.Contains(text, "put the kubectl command first, flags after it") {
			t.Errorf("%q: missing position or safe next step in HTTP response: %s", rawArgs, text)
		}
	}
}

// #2465: full MCP JSON-RPC answers over both stdio and HTTP when k8s_helm stops
// at the call budget during repo add:
//  1. benign values stay in next_args and confirmed stays true;
//  2. values with a secret are removed from next_args and confirmed is absent;
//  3. set with a secret pair split across 2 elements removes the secret from
//     the entire JSON and next_args, keeps safe set items, and drops confirmed.
func TestHelm_StoppedAtLimitNextArgs_StdioAndHTTP(t *testing.T) {
	const (
		clusterID     = "00000000-0000-4000-8000-0000000000c1"
		projectID     = "00000000-0000-4000-8000-000000000001"
		valSecret     = "CANARY_MCP_VAL_SEC_401"
		splitSec      = "CANARY_MCP_SPLIT_SEC_402"
		crossSetSec   = "CANARY_U1_CROSS_SET_403"
		crossMergeSec = "CANARY_U1_CROSS_MERGE_404"
		crossRevSec   = "CANARY_U1_CROSS_REV_405"
	)

	installFakeKubeBin(t)

	origBin := binaryAvailable
	binaryAvailable = func(string) bool { return true }
	t.Cleanup(func() { binaryAvailable = origBin })

	origLookup := lookupIP
	lookupIP = func(_ context.Context, host string) ([]net.IP, error) {
		if host == "charts.example.com" {
			return []net.IP{net.ParseIP("93.184.216.34")}, nil
		}
		return []net.IP{net.ParseIP("8.8.8.8")}, nil
	}
	t.Cleanup(func() { lookupIP = origLookup })

	oldBase := httpretry.DefaultBase
	httpretry.DefaultBase = roundTripper(func(r *http.Request) (*http.Response, error) {
		body := `{"access_token":"fake-kube-token"}`
		switch {
		case strings.HasSuffix(r.URL.Path, ":getKubeConfig"):
			body = `{"config":"apiVersion: v1\nkind: Config\nclusters:\n- name: c\n  cluster:\n    server: https://k8s.invalid\ncontexts:\n- name: c\n  context:\n    cluster: c\n    user: u\ncurrent-context: c\nusers:\n- name: u\n  user:\n    exec:\n      command: cloudlogin\n"}`
		case strings.HasPrefix(r.URL.Path, "/v3/clusters/"):
			body = `{"id":"` + clusterID + `","controlPlane":{"zones":["mk-az1"]}}`
		}
		return &http.Response{
			StatusCode:    http.StatusOK,
			Header:        http.Header{"Content-Type": []string{"application/json"}},
			Body:          io.NopCloser(strings.NewReader(body)),
			ContentLength: int64(len(body)),
			Request:       r,
		}, nil
	})
	t.Cleanup(func() { httpretry.DefaultBase = oldBase })

	callOver := func(t *testing.T, transport string, args map[string]any) (string, map[string]any) {
		t.Helper()
		dir := t.TempDir()
		s := New(func(map[string]any) (*engine.Engine, error) {
			return &engine.Engine{
				Config:   config.Config{ProjectID: projectID, KeyID: "k", Secret: "fixture-mcp-secret"},
				Auth:     breakToken{},
				StateDir: dir,
				Cloud:    provision.NewCloudRuAdapter(&http.Client{Transport: httpretry.DefaultBase}, ""),
			}, nil
		}, "test")
		s.SetStateDir(dir)
		s.reg.SetCallBudget(1500 * time.Millisecond)

		rawReq, err := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      2,
			"method":  "tools/call",
			"params":  map[string]any{"name": "k8s_helm", "arguments": args},
		})
		if err != nil {
			t.Fatal(err)
		}
		var rpc map[string]any
		var wire string
		if transport == "stdio" {
			rpc = roundTrip(t, s, string(rawReq))
			b, _ := json.Marshal(rpc)
			wire = string(b)
		} else {
			h := NewHTTPHandler(s, HTTPOptions{})
			defer h.Close()
			req := httptest.NewRequest(http.MethodPost, "http://localhost/mcp", strings.NewReader(string(rawReq)))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			wire = w.Body.String()
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &rpc) != nil {
				t.Fatalf("HTTP %d: %s", w.Code, wire)
			}
		}
		res, _ := rpc["result"].(map[string]any)
		if res["isError"] == true {
			t.Fatalf("%s returned tool error: %s", transport, wire)
		}
		blocks, _ := res["content"].([]any)
		if len(blocks) != 1 {
			t.Fatalf("%s missing content block: %s", transport, wire)
		}
		text, _ := blocks[0].(map[string]any)["text"].(string)
		var ans map[string]any
		if err := json.Unmarshal([]byte(text), &ans); err != nil {
			t.Fatalf("%s invalid JSON text: %s", transport, text)
		}
		if ans["status"] != "stopped_at_limit" || ans["stage"] != "repo add" {
			t.Fatalf("%s expected stopped_at_limit at repo add, got: %s", transport, text)
		}
		return wire, ans
	}

	for _, transport := range []string{"stdio", "http"} {
		t.Run(transport, func(t *testing.T) {
			// (1) Benign values (including quoted '<<' string key) + URLs with port
			// and '@' in path/query: kept in next_args and confirmed stays true.
			quotedMergeValues := "base: &b\n  name: API_TOKEN\ncfg:\n  '<<': *b\n  value: \"4096\"\nreplicaCount: 3\n"
			ipv6Chart := "https://[2001:4860:4860::8888]:8443/@x.io/y"
			if transport == "stdio" {
				ipv6Chart = "https://[::1]:8443/@x.io/y"
			}
			for _, safeCase := range []struct {
				chart   string
				repoURL string
			}{
				{"https://charts.example.com:8443/packages/@team.io/chart.tgz", "https://charts.example.com:8443/repo?maintainer=ops@example.com"},
				{"oci://reg.example.com:5000/@org.name/chart", "https://charts.example.com"},
				{ipv6Chart, "https://charts.example.com:8443/repo?maintainer=ops@example.com"},
			} {
				_, benignAns := callOver(t, transport, map[string]any{
					"cluster_id": clusterID,
					"action":     "install",
					"release":    "web",
					"chart":      safeCase.chart,
					"repo_url":   safeCase.repoURL,
					"values":     quotedMergeValues,
					"confirmed":  true,
				})
				bNext, _ := benignAns["next_args"].(map[string]any)
				if bNext["values"] != quotedMergeValues {
					t.Errorf("%s (%s) benign values dropped from next_args: %v", transport, safeCase.chart, bNext)
				}
				if bNext["chart"] != safeCase.chart || bNext["repo_url"] != safeCase.repoURL {
					t.Errorf("%s (%s) benign port+@ URL dropped from next_args: %v", transport, safeCase.chart, bNext)
				}
				if bNext["confirmed"] != true {
					t.Errorf("%s (%s) benign call lost confirmed=true in next_args: %v", transport, safeCase.chart, bNext)
				}
			}

			// (2) Secret values: removed from next_args AND confirmed is absent.
			valWire, valAns := callOver(t, transport, map[string]any{
				"cluster_id": clusterID,
				"action":     "install",
				"release":    "web",
				"chart":      "repo/web",
				"repo_url":   "https://charts.example.com",
				"values":     "auth:\n  api_token: " + valSecret + "\nreplicaCount: 2\n",
				"confirmed":  true,
			})
			if strings.Contains(valWire, valSecret) {
				t.Errorf("%s leaked values secret in wire JSON: %s", transport, valWire)
			}
			vNext, _ := valAns["next_args"].(map[string]any)
			if _, hasVals := vNext["values"]; hasVals {
				t.Errorf("%s kept secret values in next_args: %v", transport, vNext)
			}
			if _, hasConf := vNext["confirmed"]; hasConf {
				t.Errorf("%s kept confirmed in next_args after stripping secret values: %v", transport, vNext)
			}

			// (3) Split secret pair across 2 set elements: secret absent from
			// entire JSON and next_args, safe set kept, confirmed absent.
			setWire, setAns := callOver(t, transport, map[string]any{
				"cluster_id": clusterID,
				"action":     "install",
				"release":    "web",
				"chart":      "repo/web",
				"repo_url":   "https://charts.example.com",
				"set": []any{
					"env[0].name=API_TOKEN",
					"env[0].value=" + splitSec,
					"service.type=ClusterIP",
				},
				"confirmed": true,
			})
			if strings.Contains(setWire, splitSec) {
				t.Errorf("%s leaked split set secret in wire JSON: %s", transport, setWire)
			}
			sNext, _ := setAns["next_args"].(map[string]any)
			if _, hasConf := sNext["confirmed"]; hasConf {
				t.Errorf("%s kept confirmed in next_args after stripping split set secret: %v", transport, sNext)
			}
			sItems, _ := sNext["set"].([]any)
			foundSafe := false
			for _, it := range sItems {
				if s, _ := it.(string); s == "service.type=ClusterIP" {
					foundSafe = true
				}
				if s, _ := it.(string); strings.Contains(s, splitSec) {
					t.Errorf("%s kept split secret in next_args.set: %v", transport, sItems)
				}
			}
			if !foundSafe {
				t.Errorf("%s lost safe set element service.type=ClusterIP: %v", transport, sNext)
			}
			if transport == "stdio" {
				// (4) Over stdio, chart URL with unencoded '/' in password is masked in
				// output, stripped from next_args.chart, and drops confirmed.
				const slashChartPass = "Ab/Cd+Ef_STDIO_B64"
				cWire, cAns := callOver(t, "stdio", map[string]any{
					"cluster_id": clusterID,
					"action":     "install",
					"release":    "web",
					"chart":      "https://ops:" + slashChartPass + "@charts.example.com/app",
					"repo_url":   "https://charts.example.com",
					"confirmed":  true,
				})
				if strings.Contains(cWire, slashChartPass) || strings.Contains(cWire, "Ab/Cd") {
					t.Errorf("stdio leaked unencoded chart URL password in wire JSON: %s", cWire)
				}
				cNext, _ := cAns["next_args"].(map[string]any)
				if _, hasChart := cNext["chart"]; hasChart {
					t.Errorf("stdio kept credentialed chart in next_args: %v", cNext)
				}
				if _, hasConf := cNext["confirmed"]; hasConf {
					t.Errorf("stdio kept confirmed in next_args after stripping chart URL: %v", cNext)
				}
			}

			// (5) U1: cross-source values + set (values sets name: API_TOKEN and
			// merge-inherited DB_PASSWORD, set sets value; plus reverse case where
			// values sets value and set sets name: GITHUB_TOKEN), checking next_args,
			// all frames with progressToken, and session journal — 0 occurrences of
			// any marker, confirmed absent.
			t.Setenv(config.EnvConfigDir, filepath.Join(t.TempDir(), "evo"))
			if err := config.SetJournal(true); err != nil {
				t.Fatal(err)
			}
			if transport == "stdio" {
				journal.Begin(journal.SurfaceMCPStdio, "test")
			} else {
				journal.Begin(journal.SurfaceMCPHTTP, "test")
			}

			callWithProgress := func(s *Server, tool string, args map[string]any, token string) (string, []rpcMessage, map[string]any) {
				t.Helper()
				rawReq, err := json.Marshal(map[string]any{
					"jsonrpc": "2.0",
					"id":      2,
					"method":  "tools/call",
					"params": map[string]any{
						"name":      tool,
						"arguments": args,
						"_meta":     map[string]any{"progressToken": token},
					},
				})
				if err != nil {
					t.Fatal(err)
				}
				var wire string
				var finalRPC map[string]any
				var progressFrames []rpcMessage
				collectFrame := func(raw string) {
					var frame rpcMessage
					if json.Unmarshal([]byte(raw), &frame) == nil && frame.Method == "notifications/progress" {
						progressFrames = append(progressFrames, frame)
					}
				}
				if transport == "stdio" {
					var out bytes.Buffer
					if tool == "provision" {
						rawReq = []byte(approveStdio(t, s, string(rawReq)))
					}
					if err := s.Run(strings.NewReader(initLine+"\n"+string(rawReq)+"\n"), &out); err != nil {
						t.Fatal(err)
					}
					wire = out.String()
					for _, line := range strings.Split(strings.TrimSpace(wire), "\n") {
						collectFrame(line)
						var msg map[string]any
						if json.Unmarshal([]byte(line), &msg) == nil && msg["id"] != "init" && msg["result"] != nil {
							finalRPC = msg
						}
					}
				} else {
					h := NewHTTPHandler(s, HTTPOptions{})
					defer h.Close()
					sid := ""
					body := string(rawReq)
					if tool == "provision" {
						body, sid = approveRecorder(t, h, body)
					}
					req := httptest.NewRequest(http.MethodPost, "http://localhost/mcp", strings.NewReader(body))
					if sid != "" {
						req.Header.Set(headerSessionID, sid)
					}
					req.Header.Set("Content-Type", "application/json")
					req.Header.Set("Accept", "text/event-stream, application/json")
					w := httptest.NewRecorder()
					h.ServeHTTP(w, req)
					wire = w.Body.String()
					if w.Code != http.StatusOK {
						t.Fatalf("HTTP %d: %s", w.Code, wire)
					}
					if strings.Contains(w.Header().Get("Content-Type"), "text/event-stream") {
						for _, line := range strings.Split(wire, "\n") {
							if payload, ok := strings.CutPrefix(line, "data: "); ok {
								collectFrame(payload)
								var msg map[string]any
								if json.Unmarshal([]byte(payload), &msg) == nil && msg["result"] != nil {
									finalRPC = msg
								}
							}
						}
					} else if err := json.Unmarshal(w.Body.Bytes(), &finalRPC); err != nil {
						t.Fatalf("HTTP JSON: %v: %s", err, wire)
					}
				}
				res, _ := finalRPC["result"].(map[string]any)
				blocks, _ := res["content"].([]any)
				if len(blocks) != 1 {
					t.Fatalf("%s U1 missing content block: %s", transport, wire)
				}
				text, _ := blocks[0].(map[string]any)["text"].(string)
				var ans map[string]any
				if err := json.Unmarshal([]byte(text), &ans); err != nil {
					t.Fatalf("%s U1 invalid JSON text: %s", transport, text)
				}
				return wire, progressFrames, ans
			}

			newHelmServer := func() *Server {
				dir := t.TempDir()
				s := New(func(map[string]any) (*engine.Engine, error) {
					return &engine.Engine{
						Config:   config.Config{ProjectID: projectID, KeyID: "k", Secret: "fixture-mcp-secret"},
						Auth:     breakToken{},
						StateDir: dir,
						Cloud:    provision.NewCloudRuAdapter(&http.Client{Transport: httpretry.DefaultBase}, ""),
					}, nil
				}, "test")
				s.SetStateDir(dir)
				s.reg.SetCallBudget(1500 * time.Millisecond)
				return s
			}

			// Forward cross-source: values defines name: API_TOKEN + merge-inherited DB_PASSWORD, set supplies values.
			u1Wire, u1Prog, u1Ans := callWithProgress(newHelmServer(), "k8s_helm", map[string]any{
				"cluster_id": clusterID,
				"action":     "install",
				"release":    "web",
				"chart":      "repo/web",
				"repo_url":   "https://charts.example.com",
				"values":     "base: &b\n  name: DB_PASSWORD\nenv:\n  - name: API_TOKEN\n  - <<: *b\n",
				"set": []any{
					"env[0].value=" + crossSetSec,
					"env[1].value=" + crossMergeSec,
					"service.type=ClusterIP",
				},
				"confirmed": true,
			}, "u1-tok")
			if u1Ans["status"] != "stopped_at_limit" || u1Ans["stage"] != "repo add" {
				t.Fatalf("%s U1 forward expected stopped_at_limit at repo add, got: %v", transport, u1Ans)
			}
			for _, mk := range []string{crossSetSec, crossMergeSec} {
				if strings.Contains(u1Wire, mk) {
					t.Errorf("%s U1 forward leaked %q in frames:\n%s", transport, mk, u1Wire)
				}
				for _, pf := range u1Prog {
					if strings.Contains(pf.Params.Message, mk) {
						t.Errorf("%s U1 forward leaked %q in progress frame: %+v", transport, mk, pf)
					}
				}
			}
			u1Next, _ := u1Ans["next_args"].(map[string]any)
			if _, hasConf := u1Next["confirmed"]; hasConf {
				t.Errorf("%s U1 forward kept confirmed in next_args: %v", transport, u1Next)
			}
			u1Set, _ := u1Next["set"].([]any)
			if len(u1Set) != 1 || u1Set[0] != "service.type=ClusterIP" {
				t.Errorf("%s U1 forward next_args.set = %v, want [service.type=ClusterIP]", transport, u1Set)
			}

			// Reverse cross-source: values holds secret value, set supplies name: GITHUB_TOKEN.
			revWire, revProg, revAns := callWithProgress(newHelmServer(), "k8s_helm", map[string]any{
				"cluster_id": clusterID,
				"action":     "install",
				"release":    "web",
				"chart":      "repo/web",
				"repo_url":   "https://charts.example.com",
				"values":     "env:\n  - value: " + crossRevSec + "\n",
				"set":        []any{"env[0].name=GITHUB_TOKEN", "service.type=ClusterIP"},
				"confirmed":  true,
			}, "u1-tok")
			if revAns["status"] != "stopped_at_limit" || revAns["stage"] != "repo add" {
				t.Fatalf("%s U1 reverse expected stopped_at_limit at repo add, got: %v", transport, revAns)
			}
			if strings.Contains(revWire, crossRevSec) {
				t.Errorf("%s U1 reverse leaked %q in frames:\n%s", transport, crossRevSec, revWire)
			}
			for _, pf := range revProg {
				if strings.Contains(pf.Params.Message, crossRevSec) {
					t.Errorf("%s U1 reverse leaked %q in progress frame: %+v", transport, crossRevSec, pf)
				}
			}
			revNext, _ := revAns["next_args"].(map[string]any)
			if _, hasVals := revNext["values"]; hasVals {
				t.Errorf("%s U1 reverse kept secret values in next_args: %v", transport, revNext)
			}
			if _, hasConf := revNext["confirmed"]; hasConf {
				t.Errorf("%s U1 reverse kept confirmed in next_args: %v", transport, revNext)
			}

			// k8s_helm stopped_at_limit on repo add emits 0 progress frames, so
			// verify observable notifications/progress delivery on a real
			// progress-emitting call over the same transport (stdio / HTTP SSE)
			// and confirm zero secret leakage across every frame, output, and journal.
			cloud := &provisionCloud{}
			provWire, provFrames, provAns := callWithProgress(provisionServer(t, cloud), "provision", map[string]any{
				"name":           "web",
				"confirmed":      true,
				"image_metadata": map[string]any{"public_key": provisionOwnerKey},
			}, "u1-prog")
			if len(provFrames) == 0 {
				t.Fatalf("%s U1 expected observable notifications/progress frames, got 0:\n%s", transport, provWire)
			}
			pw := cloud.password()
			if pw == "" {
				t.Fatal("missing password in provision request")
			}
			var prevProg float64
			for _, pf := range provFrames {
				if string(pf.Params.ProgressToken) != `"u1-prog"` || pf.Params.Progress <= prevProg || pf.Params.Message == "" {
					t.Errorf("%s U1 invalid progress frame: %+v", transport, pf)
				}
				prevProg = pf.Params.Progress
				for _, sec := range []string{pw, crossSetSec, crossMergeSec, crossRevSec} {
					if strings.Contains(pf.Params.Message, sec) {
						t.Errorf("%s U1 leaked %q in progress frame: %+v", transport, sec, pf)
					}
				}
			}
			if strings.Contains(provWire, pw) {
				t.Errorf("%s U1 leaked generated password in wire output:\n%s", transport, provWire)
			}
			if _, hasPW := provAns["password"]; hasPW {
				t.Errorf("%s U1 exposed password in tool output: %v", transport, provAns)
			}

			// Journal must be readable, non-empty, and contain 0 occurrences of any marker.
			jb, err := os.ReadFile(journal.Path())
			if err != nil {
				t.Fatalf("%s U1 read session journal: %v", transport, err)
			}
			if len(bytes.TrimSpace(jb)) == 0 {
				t.Fatalf("%s U1 session journal is empty", transport)
			}
			jText := string(jb)
			for _, mk := range []string{crossSetSec, crossMergeSec, crossRevSec, pw} {
				if strings.Contains(jText, mk) {
					t.Errorf("%s U1 leaked %q in session journal:\n%s", transport, mk, jText)
				}
			}
		})
	}
}

// #2410 / C.8: stdio and HTTP both refuse a leading flag before the kubectl
// command (e.g. "--MARKER_ARG_909 get pods") with reason USAGE, word 1, and
// 0 occurrences of the marker (never confirmation_required).
func TestK8sKubectl_LeadingFlag_StdioAndHTTP_Parity(t *testing.T) {
	const (
		clusterID = "00000000-0000-4000-8000-0000000000c1"
		marker    = "MARKER_ARG_909"
	)
	origBin := binaryAvailable
	binaryAvailable = func(string) bool { return true }
	t.Cleanup(func() { binaryAvailable = origBin })

	for _, transport := range []string{"stdio", "http"} {
		for _, confirmed := range []bool{false, true} {
			s := newTestServer(t)
			args := map[string]any{
				"cluster_id": clusterID,
				"args":       "--" + marker + " get pods",
			}
			if confirmed {
				args["confirmed"] = true
			}
			rawReq, err := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      1,
				"method":  "tools/call",
				"params":  map[string]any{"name": "k8s_kubectl", "arguments": args},
			})
			if err != nil {
				t.Fatal(err)
			}
			var rpc map[string]any
			var wire string
			if transport == "stdio" {
				rpc = roundTrip(t, s, string(rawReq))
				b, _ := json.Marshal(rpc)
				wire = string(b)
			} else {
				h := NewHTTPHandler(s, HTTPOptions{})
				req := httptest.NewRequest(http.MethodPost, "http://localhost/mcp", strings.NewReader(string(rawReq)))
				req.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				h.ServeHTTP(w, req)
				h.Close()
				wire = w.Body.String()
				if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &rpc) != nil {
					t.Fatalf("HTTP %d: %s", w.Code, wire)
				}
			}
			if strings.Contains(wire, marker) {
				t.Errorf("%s (confirmed=%v) leaked %s in wire JSON: %s", transport, confirmed, marker, wire)
			}
			if strings.Contains(wire, "confirmation_required") {
				t.Errorf("%s (confirmed=%v) returned confirmation_required instead of USAGE: %s", transport, confirmed, wire)
			}
			res, _ := rpc["result"].(map[string]any)
			if res["isError"] != true {
				t.Fatalf("%s (confirmed=%v) expected isError=true: %s", transport, confirmed, wire)
			}
			blocks, _ := res["content"].([]any)
			if len(blocks) != 1 {
				t.Fatalf("%s (confirmed=%v) missing content block: %s", transport, confirmed, wire)
			}
			text, _ := blocks[0].(map[string]any)["text"].(string)
			var ans map[string]any
			if err := json.Unmarshal([]byte(text), &ans); err != nil {
				t.Fatalf("%s invalid tool JSON: %s", transport, text)
			}
			if ans["reason"] != "USAGE" {
				t.Errorf("%s (confirmed=%v) reason = %v, want USAGE (%s)", transport, confirmed, ans["reason"], text)
			}
			if !strings.Contains(text, "word 1") {
				t.Errorf("%s (confirmed=%v) missing word 1 in %s", transport, confirmed, text)
			}
		}
	}
}

// #2465 / C.9: stdio and HTTP both refuse invalid, 64-level merged, cyclic,
// and 8^6 anchor-expanded YAML in k8s_helm with early USAGE before consent and
// with 0 secret echo.
func TestK8sHelm_PathologicalYAML_StdioAndHTTP_EarlyUsage(t *testing.T) {
	const clusterID = "00000000-0000-4000-8000-0000000000c1"
	origBin := binaryAvailable
	binaryAvailable = func(string) bool { return true }
	t.Cleanup(func() { binaryAvailable = origBin })

	var deep strings.Builder
	deep.WriteString("m0: &m0\n  password: DEEP_MCP_SEC_1\n")
	for i := 1; i <= 64; i++ {
		deep.WriteString("m" + strconv.Itoa(i) + ": &m" + strconv.Itoa(i) + "\n  <<: *m" + strconv.Itoa(i-1) + "\n")
	}
	bomb := strings.Join([]string{
		"a: &a [BOMB_MCP_SEC_1, 1, 1, 1, 1, 1, 1, 1]",
		"b: &b [*a, *a, *a, *a, *a, *a, *a, *a]",
		"c: &c [*b, *b, *b, *b, *b, *b, *b, *b]",
		"d: &d [*c, *c, *c, *c, *c, *c, *c, *c]",
		"e: &e [*d, *d, *d, *d, *d, *d, *d, *d]",
		"f: &f [*e, *e, *e, *e, *e, *e, *e, *e]",
	}, "\n")

	cases := []struct {
		name   string
		values string
		secret string
	}{
		{"invalid syntax", ": [\npassword: SYNTAX_MCP_SEC_1", "SYNTAX_MCP_SEC_1"},
		{"64-level merge", deep.String(), "DEEP_MCP_SEC_1"},
		{"cyclic merge", "base: &base\n  password: CYCLE_MCP_SEC_1\n  <<: *base\n", "CYCLE_MCP_SEC_1"},
		{"8^6 anchor bomb", bomb, "BOMB_MCP_SEC_1"},
	}

	for _, transport := range []string{"stdio", "http"} {
		for _, tc := range cases {
			s := newTestServer(t)
			rawReq, err := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      1,
				"method":  "tools/call",
				"params": map[string]any{
					"name": "k8s_helm",
					"arguments": map[string]any{
						"cluster_id": clusterID,
						"action":     "install",
						"release":    "web",
						"chart":      "repo/web",
						"values":     tc.values,
					},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			var rpc map[string]any
			var wire string
			if transport == "stdio" {
				rpc = roundTrip(t, s, string(rawReq))
				b, _ := json.Marshal(rpc)
				wire = string(b)
			} else {
				h := NewHTTPHandler(s, HTTPOptions{})
				req := httptest.NewRequest(http.MethodPost, "http://localhost/mcp", strings.NewReader(string(rawReq)))
				req.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				h.ServeHTTP(w, req)
				h.Close()
				wire = w.Body.String()
				if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &rpc) != nil {
					t.Fatalf("HTTP %d: %s", w.Code, wire)
				}
			}
			if strings.Contains(wire, tc.secret) || strings.Contains(wire, "confirmation_required") {
				t.Errorf("%s %s leaked secret or returned confirmation_required: %s", transport, tc.name, wire)
			}
			res, _ := rpc["result"].(map[string]any)
			blocks, _ := res["content"].([]any)
			if res["isError"] != true || len(blocks) != 1 {
				t.Fatalf("%s %s expected tool error: %s", transport, tc.name, wire)
			}
			text, _ := blocks[0].(map[string]any)["text"].(string)
			var ans map[string]any
			if err := json.Unmarshal([]byte(text), &ans); err != nil || ans["reason"] != "USAGE" {
				t.Errorf("%s %s expected reason=USAGE, got: %s", transport, tc.name, text)
			}
		}
	}
}

// #2465: over HTTP, publicURL and helmHTTPCheck accept URLs with an explicit
// port and '@' in the path or query string, while still rejecting URLs with
// userinfo (including unencoded '/', '?' and '#' in the password) without
// echoing the credential.
func TestPublicURL_PortWithAtInPathOrQuery_AndCredentialedURLs(t *testing.T) {
	origLookup := lookupIP
	lookupIP = func(_ context.Context, host string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("93.184.216.34")}, nil
	}
	t.Cleanup(func() { lookupIP = origLookup })

	for _, safe := range []string{
		"https://charts.example.com:8443/packages/@team.io/chart.tgz",
		"oci://reg.example.com:5000/@org.name/chart",
		"https://[2001:4860:4860::8888]:8443/@x.io/y",
		"https://charts.example.com:8443/repo?maintainer=ops@example.com",
	} {
		if err := publicURL(context.Background(), safe); err != nil {
			t.Errorf("publicURL(%q) unexpected error: %v", safe, err)
		}
		if err := helmHTTPCheck(context.Background(), map[string]any{"chart": safe}); err != nil {
			t.Errorf("helmHTTPCheck(chart=%q) unexpected error: %v", safe, err)
		}
	}

	// Loopback IPv6 with port and '@' in path must NOT be misclassified as
	// malformed userinfo ("not a valid URL"); it reaches the loopback SSRF guard.
	if err := publicURL(context.Background(), "https://[::1]:8443/@x.io/y"); err == nil || !strings.Contains(err.Error(), "loopback") {
		t.Errorf("publicURL([::1]:8443/@x.io/y) = %v, want loopback refusal", err)
	}

	for _, cred := range []struct {
		raw  string
		pass string
	}{
		{"https://ops:Ab/Cd+Ef_B64PASS@charts.example.com/app", "Ab/Cd+Ef_B64PASS"},
		{"https://ops:p?q#r_QHPASS@charts.example.com/app", "p?q#r_QHPASS"},
		{"https://ops:?q#r_LEADQ@charts.example.com/app", "?q#r_LEADQ"},
	} {
		err := publicURL(context.Background(), cred.raw)
		if err == nil {
			t.Fatalf("publicURL(%q) = nil, want error", cred.raw)
		}
		if strings.Contains(err.Error(), cred.pass) || strings.Contains(err.Error(), "Ab/Cd") || strings.Contains(err.Error(), "q#r") {
			t.Errorf("publicURL leaked credential in error: %v", err)
		}
	}
}

func TestK8sKubectl_OptionsAllowed(t *testing.T) {
	origBin := binaryAvailable
	binaryAvailable = func(string) bool { return true }
	t.Cleanup(func() { binaryAvailable = origBin })

	for _, w := range []wording{httpWording, readOnlyWording} {
		if err := kubectlCheck([]string{"options"}, false, w); err != nil {
			t.Errorf("kubectlCheck([options]) refused: %v", err)
		}
	}

	s := newTestServer(t)
	s.restrictForHTTP(false)
	text, _ := call(s, "k8s_kubectl", map[string]any{
		"cluster_id": "00000000-0000-4000-8000-0000000000c1",
		"args":       "options",
	})
	if strings.Contains(text, "not a known kubectl command") ||
		strings.Contains(text, "not a built-in kubectl command") ||
		strings.Contains(text, "confirmation_required") {
		t.Fatalf("k8s_kubectl options was unexpectedly blocked: %s", text)
	}
	if !strings.Contains(text, "no engine in tests") {
		t.Fatalf("expected execution to reach engine lookup, got: %s", text)
	}
}

func TestK8sKubectl_HelpAndKubercPolicy(t *testing.T) {
	origBin := binaryAvailable
	binaryAvailable = func(string) bool { return true }
	t.Cleanup(func() { binaryAvailable = origBin })

	for _, w := range []wording{httpWording, readOnlyWording} {
		if err := kubectlCheck([]string{"help", "get"}, false, w); err != nil {
			t.Errorf("kubectlCheck([help get]) refused: %v", err)
		}
		err := kubectlCheck([]string{"kuberc", "view"}, false, w)
		if err == nil || !strings.Contains(err.Error(), `"kuberc"`) || !strings.Contains(err.Error(), "not a built-in kubectl command allowed in this mode") {
			t.Errorf("kubectlCheck([kuberc view]) = %v, want known-verb HTTP refusal", err)
		}
	}

	const cid = "00000000-0000-4000-8000-0000000000c1"

	// Stdio: help get needs no confirmation; kuberc requires confirmation (no USAGE); frobnicate returns USAGE before consent.
	stdioSrv := newTestServer(t)
	helpStdio, _ := call(stdioSrv, "k8s_kubectl", map[string]any{"cluster_id": cid, "args": "help get"})
	if strings.Contains(helpStdio, "not a known kubectl command") ||
		strings.Contains(helpStdio, "not a built-in kubectl command") ||
		strings.Contains(helpStdio, "confirmation_required") ||
		!strings.Contains(helpStdio, "no engine in tests") {
		t.Fatalf("stdio help get unexpected response: %s", helpStdio)
	}
	kubercStdio, _ := call(stdioSrv, "k8s_kubectl", map[string]any{"cluster_id": cid, "args": "kuberc view"})
	if !strings.Contains(kubercStdio, `"confirmation_required"`) || strings.Contains(kubercStdio, `"USAGE"`) {
		t.Fatalf("stdio kuberc view without confirmed = %s, want confirmation_required without USAGE", kubercStdio)
	}
	frobStdio, frobErr := call(stdioSrv, "k8s_kubectl", map[string]any{"cluster_id": cid, "args": "frobnicate"})
	if !frobErr || !strings.Contains(frobStdio, `"USAGE"`) || strings.Contains(frobStdio, "confirmation_required") || strings.Contains(frobStdio, "frobnicate") {
		t.Fatalf("stdio frobnicate = (isErr=%v) %s, want USAGE before consent without echo", frobErr, frobStdio)
	}

	// HTTP (both default and --allow-secret-export): help get is allowed, kuberc is refused with USAGE.
	for _, allowExport := range []bool{false, true} {
		httpSrv := newTestServer(t)
		httpSrv.restrictForHTTP(allowExport)

		helpHTTP, _ := call(httpSrv, "k8s_kubectl", map[string]any{"cluster_id": cid, "args": "help get"})
		if strings.Contains(helpHTTP, "not a known kubectl command") ||
			strings.Contains(helpHTTP, "not a built-in kubectl command") ||
			strings.Contains(helpHTTP, "confirmation_required") ||
			!strings.Contains(helpHTTP, "no engine in tests") {
			t.Fatalf("HTTP (allowExport=%v) help get unexpected response: %s", allowExport, helpHTTP)
		}

		for _, confirmed := range []bool{false, true} {
			args := map[string]any{"cluster_id": cid, "args": "kuberc view"}
			if confirmed {
				args["confirmed"] = true
			}
			kubercHTTP, isErr := call(httpSrv, "k8s_kubectl", args)
			if !isErr || !strings.Contains(kubercHTTP, `"USAGE"`) || !strings.Contains(kubercHTTP, "not a built-in kubectl command allowed in this mode") || strings.Contains(kubercHTTP, "confirmation_required") {
				t.Fatalf("HTTP (allowExport=%v, confirmed=%v) kuberc view = (isErr=%v) %s, want USAGE refusal", allowExport, confirmed, isErr, kubercHTTP)
			}
		}

		frobHTTP, frobHTTPErr := call(httpSrv, "k8s_kubectl", map[string]any{"cluster_id": cid, "args": "frobnicate"})
		if !frobHTTPErr || !strings.Contains(frobHTTP, `"USAGE"`) || strings.Contains(frobHTTP, "confirmation_required") || strings.Contains(frobHTTP, "frobnicate") {
			t.Fatalf("HTTP (allowExport=%v) frobnicate = (isErr=%v) %s, want USAGE before consent without echo", allowExport, frobHTTPErr, frobHTTP)
		}
	}
}

func TestKubectlFlattenRequiresSecretExport(t *testing.T) {
	orig := binaryAvailable
	binaryAvailable = func(string) bool { return true }
	t.Cleanup(func() { binaryAvailable = orig })
	for _, ro := range []bool{false, true} {
		s := newTestServer(t)
		w := httpWording
		if ro {
			s.SetReadOnly()
			w = readOnlyWording
		} else {
			s.restrictForHTTP(false)
		}
		for _, flag := range []string{"--flatten", "--flatten=1"} {
			args := "config view " + flag
			if err := kubectlCheck(strings.Fields(args), false, w); err == nil || !strings.Contains(err.Error(), "--flatten is disabled") {
				t.Errorf("%s: %v", args, err)
			}
			text, failed := s.handlers["k8s_kubectl"](t.Context(), map[string]any{"cluster_id": "00000000-0000-4000-8000-000000000001", "args": args, "confirmed": true})
			if !failed || !strings.Contains(text, "USAGE") || !strings.Contains(text, map[bool]string{true: "--read-only", false: "--allow-secret-export"}[ro]) {
				t.Errorf("%s: %s", args, text)
			}
		}
	}
}
