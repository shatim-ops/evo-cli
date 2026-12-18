// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
)

func TestCertOperationErrorsEnvelope(t *testing.T) {
	first := opWaitFirstDelay
	opWaitFirstDelay = time.Millisecond
	t.Cleanup(func() { opWaitFirstDelay = first })
	const (
		done  = `"id":"` + resMine + `","done":true,`
		array = `"errors":[{"code":"RENEW_FAILED","message":"unsafe-reflection"}]`
	)
	for _, step := range []struct {
		tool, status string
		args         map[string]any
	}{
		{"cert_renew", "renewing", map[string]any{"certificate_id": resMine, "confirmed": true}},
		{"cert_issue_le", "issuing", map[string]any{"name": "site-cert", "dns_names": []any{"site.example.com"}, "confirmed": true}},
		{"cert_operation", "", map[string]any{"operation_id": resMine, "wait_seconds": 5}},
	} {
		poll := step.tool == "cert_operation"
		for _, tc := range []struct {
			name, response string
			wantError      bool
		}{
			{"no_id", `{` + array + `}`, true},
			{"done", `{` + done + array + `}`, true},
			{"null_singular", `{"error":null,` + array + `}`, true},
			{"zero_singular", `{` + done + `"error":{"code":0},` + array + `}`, true},
			{"object", `{` + done + `"errors":{"message":"unsafe-reflection"}}`, true},
			{"object_zero_code", `{"errors":{"code":0}}`, true},
			{"string", `{"errors":"unsafe-reflection"}`, true},
			{"nonempty_array", `{"errors":[{}]}`, true},
			{"large", `{` + done + array + `,"description":"` + strings.Repeat("x", 70000) + `"}`, true},
			{"singular", `{` + done + `"error":{"code":9,"message":"password=unsafe-reflection"}}`, !poll},
			{"empty_array", `{` + done + `"error":{"code":0},"errors":[]}`, false},
			{"empty_string", `{` + done + `"errors":" "}`, false},
			{"empty_object", `{` + done + `"errors":{}}`, false},
			{"null", `{` + done + `"errors":null}`, false},
		} {
			t.Run(step.tool+"/"+tc.name, func(t *testing.T) {
				faultToolsIsolate(t)
				var posts, reads atomic.Int32
				api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
					rec := httptest.NewRecorder()
					rec.Header().Set("Content-Type", "application/json")
					switch req.Method + " " + req.URL.Path {
					case "GET /v1/certificate":
						io.WriteString(rec, `{"certificates":[]}`)
					case "POST /v1/certificate:issue_lenc_cert", "POST /v1/certificate/" + resMine + ":renew":
						posts.Add(1)
						io.WriteString(rec, tc.response)
					case "GET /v1/operation/" + resMine:
						switch reads.Add(1) {
						case 1:
							fmt.Fprintf(rec, `{"id":%q,"done":false,"errors":[]}`, resMine)
						case 2:
							io.WriteString(rec, tc.response)
						default:
							t.Error("polled again after the operation answered")
							io.WriteString(rec, `{"done":true}`)
						}
					default:
						t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
						rec.WriteHeader(http.StatusBadRequest)
					}
					return rec.Result(), nil
				})
				m, text, isErr := callNamed(t, waitingRegistry(t, api), step.tool, step.args)
				if strings.Contains(text, "unsafe-reflection") {
					t.Fatal("returned the unsafe service message")
				}
				if poll && (reads.Load() != 2 || posts.Load() != 0) || !poll && (reads.Load() != 0 || posts.Load() != 1) {
					t.Fatalf("posts=%d operation reads=%d, response %.500s", posts.Load(), reads.Load(), text)
				}
				if isErr != tc.wantError {
					t.Fatalf("isError=%v, want %v: %.500s", isErr, tc.wantError, text)
				}
				switch {
				case tc.wantError:
					if m["reason"] != clierrors.CodeAPIError || m["next_tool"] != nil || m["status"] == "renewing" || m["status"] == "issuing" {
						t.Errorf("expected API_ERROR without a success step: %.500s", text)
					}
				case poll:
					if m["done"] != true || m["id"] != resMine || (tc.name == "singular" && m["error"] == nil) {
						t.Errorf("lost the terminal operation: %.500s", text)
					}
				default:
					if m["status"] != step.status || m["next_tool"] != "cert_operation" {
						t.Errorf("lost the operation step: %.500s", text)
					}
				}
			})
		}
	}
}

func TestCertificateCreateChecksRedactedNames(t *testing.T) {
	for _, tool := range []string{"cert_issue_le", "cert_import"} {
		t.Run(tool, func(t *testing.T) {
			faultToolsIsolate(t)
			var lists, writes atomic.Int32
			api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				rec := httptest.NewRecorder()
				if req.Method == http.MethodGet && req.URL.Path == "/v1/certificate" {
					lists.Add(1)
					fmt.Fprintf(rec, `{"certificates":[{"name":"Bearer name-probe","id":%q}]}`, resMine)
				} else {
					writes.Add(1)
					rec.WriteHeader(http.StatusBadRequest)
				}
				return rec.Result(), nil
			})
			args := map[string]any{"name": "site-cert", "confirmed": true}
			if tool == "cert_issue_le" {
				args["dns_names"] = []any{"site.example.com"}
			} else {
				args["server_certificate"], args["private_key"] = "cHVibGlj", "cHJpdmF0ZQ=="
			}
			_, text, isErr := callNamed(t, waitingRegistry(t, api), tool, args)
			if !isErr || lists.Load() != 1 || writes.Load() != 0 || strings.Contains(text, "name-probe") {
				t.Fatalf("inconclusive name check: isError=%v lists=%d writes=%d", isErr, lists.Load(), writes.Load())
			}
		})
	}
}
