// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
)

func TestCloudReceiptsRedactedAcrossCLIAndMCP(t *testing.T) {
	const canary = "sensitive-fixture-"
	const fields = `"data":[{"password":"sensitive-fixture-pwd","secret":"sensitive-fixture-secret","token":"sensitive-fixture-token","private_key":"sensitive-fixture-key","privateKey":"sensitive-fixture-camel","note":"Bearer sensitive-fixture-bearer","pem":"-----BEGIN PRIVATE KEY-----\nsensitive-fixture-pem\n-----END PRIVATE KEY-----","nested":{"token":["sensitive-fixture-array"]}}],"label":"ordinary"`
	for _, tc := range []struct {
		name, tool, method, path, body, status, next string
		args                                         map[string]any
	}{
		{"issue", "cert_issue_le", "POST", "/v1/certificate:issue_lenc_cert", `"done":false`, "issuing", "cert_operation", map[string]any{"name": "test-cert", "dns_names": []any{"site.example.com"}}},
		{"renew", "cert_renew", "POST", "/v1/certificate/" + parityVM + ":renew", `"error":{"code":0,"message":""},"done":false`, "renewing", "cert_operation", map[string]any{"certificate_id": parityVM}},
		{"renew refused", "cert_renew", "POST", "/v1/certificate/" + parityVM + ":renew", `"error":{"code":9,"message":"password=sensitive-fixture-embedded"},"done":true`, "error", "", map[string]any{"certificate_id": parityVM}},
		{"renew malformed", "cert_renew", "POST", "/v1/certificate/" + parityVM + ":renew", `"error":[1],"done":false`, "error", "", map[string]any{"certificate_id": parityVM}},
		{"poll", "cert_operation", "GET", "/v1/operation/" + parityVM, `"error":{"code":9,"message":"token=sensitive-fixture-embedded"},"done":true`, "", "", map[string]any{"operation_id": parityVM, "wait_seconds": 1}},
		{"build", "image_create", "POST", "/api/v1/images", `"user_data_template":"sensitive-fixture-template","image_metadata":[{"default_value":"sensitive-fixture-default"}]`, "building", "image_get", map[string]any{"name": "test-image", "disk_id": parityVM, "zone": "ru.AZ-1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, _ := withJSONWorld(t)
			srv := parityServers(t)
			orig := w.rt.extra
			var reads atomic.Int32
			w.rt.extra = func(req *http.Request) (*http.Response, error) {
				switch {
				case req.Method == tc.method && req.URL.Path == tc.path:
					reads.Add(1)
					return httpFault(200, fmt.Sprintf(`{"id":%q,%s,%s}`, parityVM, fields, tc.body))(req)
				case req.Method == "GET" && req.URL.Path == "/v1/certificate":
					return httpFault(200, `{"certificates":[]}`)(req)
				case req.Method == "GET" && req.URL.Path == "/api/v1/images":
					return httpFault(200, `{"items":[],"total":0}`)(req)
				}
				return orig(req)
			}
			check := func(where, raw string, m map[string]any, failed bool) {
				t.Helper()
				if strings.Contains(raw, canary) || failed != (tc.status == "error") {
					t.Fatalf("%s failed=%v: %s", where, failed, raw)
				}
				if failed {
					if m["reason"] != clerrors.CodeAPIError || m["status"] == "renewing" || m["next_tool"] != nil {
						t.Fatalf("%s: %s", where, raw)
					}
					return
				}
				if !strings.Contains(raw, "ordinary") || !strings.Contains(raw, "[REDACTED]") {
					t.Fatalf("%s missing sanitized data: %s", where, raw)
				}
				if tc.tool == "cert_operation" {
					if m["id"] != parityVM || m["done"] != true || m["error"] == nil {
						t.Fatalf("%s: %s", where, raw)
					}
				} else if m["status"] != tc.status || m["next_tool"] != tc.next {
					t.Fatalf("%s: %s", where, raw)
				}
			}
			args := maps.Clone(tc.args)
			if tc.method == "POST" {
				args["confirmed"] = true
			}
			checkMCP := func(where string, raw []byte) {
				t.Helper()
				result, _ := parseObject(string(raw))["result"].(map[string]any)
				check(where, string(raw), toolTextDetails(t, tc.tool, raw), result["isError"] == true)
			}
			stdio, httpCall := stdioRaw, httpRaw
			if tc.tool == "image_create" {
				stdio, httpCall = approvedStdioRaw, approvedHTTPRaw
			}
			checkMCP("MCP stdio", stdio(t, srv.stdio, tc.tool, args))
			forgetRun(w)
			checkMCP("MCP HTTP", httpCall(t, srv.http, tc.tool, args))
			forgetRun(w)
			argJSON, _ := json.Marshal(tc.args)
			code, out, errOut := runCLI(t, "", "tools", "call", tc.tool, "--args-json", string(argJSON), "--yes", "--json")
			if tc.status == "error" {
				if c, reason, _ := cliJSONError(t, errOut); code != 5 || c != 5 || reason != clerrors.CodeAPIError || out != "" {
					t.Fatalf("exit %d: %s%s", code, out, errOut)
				}
				lines := strings.Split(strings.TrimSpace(errOut), "\n")
				failure, _ := parseObject(lines[len(lines)-1])["error"].(map[string]any)
				check("CLI", out+errOut, failure, true)
			} else {
				if code != 0 {
					t.Fatalf("exit %d: %s%s", code, out, errOut)
				}
				check("CLI", out+errOut, parseObject(out), false)
			}
			if reads.Load() != 3 {
				t.Fatalf("observed %d %s calls, want 3", reads.Load(), tc.method)
			}
		})
	}
}
