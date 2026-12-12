// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/httpretry"
)

func TestVPC_SecurityGroupsMissingTotal_CLIAndMCP(t *testing.T) {
	const sgID = "22222222-2222-4222-8222-222222222222"

	for _, tc := range []struct {
		name       string
		body       string
		wantCode   int
		wantReason string
	}{
		{"missing_total_with_match", `{"items":[{"id":"` + sgID + `","name":"qa-sg","project_id":"` + allowedProject + `"}]}`, 5, "API_ERROR"},
		{"missing_total_empty", `{"items":[]}`, 5, "API_ERROR"},
		{"valid_empty_total_zero", `{"items":[],"total":0}`, 4, "NOT_FOUND"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupCLI(t)
			saveProfile(t, "default", allowedProject)
			var posts atomic.Int32
			prev := httpretry.DefaultBase
			httpretry.DefaultBase = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if !strings.HasSuffix(r.URL.Hostname(), ".cloud.ru") {
					return prev.RoundTrip(r)
				}
				rec := httptest.NewRecorder()
				rec.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method != http.MethodGet:
					posts.Add(1)
					http.Error(rec, `{"message":"unexpected write"}`, http.StatusMethodNotAllowed)
				case r.URL.Path == "/api/v1/security-groups":
					_, _ = io.WriteString(rec, tc.body)
				case r.URL.Path == "/api/v1/security-groups/"+sgID+"/rules":
					_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
				default:
					http.Error(rec, "unexpected "+r.URL.Path, http.StatusInternalServerError)
				}
				return rec.Result(), nil
			})
			t.Cleanup(func() { httpretry.DefaultBase = prev })

			code, out, errOut := runCLI(t, "", "vpc", "open-ports", "qa-sg", "--port", "80", "--cidr", "10.1.0.0/16", "--yes", "--json")
			if code != tc.wantCode {
				t.Fatalf("cli exit code = %d, want %d (out=%s err=%s)", code, tc.wantCode, out, errOut)
			}
			var cliResp struct {
				Error struct {
					Reason string `json:"reason"`
				} `json:"error"`
			}
			if err := json.Unmarshal([]byte(strings.TrimSpace(out+errOut)), &cliResp); err != nil {
				t.Fatalf("cli json decode: %v (out=%q err=%q)", err, out, errOut)
			}
			if cliResp.Error.Reason != tc.wantReason {
				t.Fatalf("cli reason = %q, want %s (%s)", cliResp.Error.Reason, tc.wantReason, out+errOut)
			}

			for transport, call := range mcpTransports(t, nil) {
				ans := call("open_ports", map[string]any{
					"security_group": "qa-sg",
					"ports":          []any{float64(80)},
					"cidr":           "10.1.0.0/16",
					"confirmed":      true,
				})
				if !ans.isErr {
					t.Fatalf("mcp %s: expected error, got %s", transport, ans.text)
				}
				var m map[string]any
				if err := json.Unmarshal([]byte(ans.text), &m); err != nil {
					t.Fatalf("mcp %s decode: %v (%s)", transport, err, ans.text)
				}
				if m["reason"] != tc.wantReason {
					t.Fatalf("mcp %s reason = %v, want %s (%s)", transport, m["reason"], tc.wantReason, ans.text)
				}
			}

			if posts.Load() != 0 {
				t.Fatalf("expected 0 writes, got %d", posts.Load())
			}
		})
	}
}

func TestS3_RmAndBucketDeleteIncompleteList_CLIAndMCP(t *testing.T) {
	const bucket = "qabucket"

	scenarios := []struct {
		name  string
		pages []string
		stat2 int
	}{
		{
			name: "duplicate_key",
			pages: []string{
				`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>` + bucket + `</Name><KeyCount>2</KeyCount><IsTruncated>false</IsTruncated><Contents><Key>dup</Key><Size>1</Size><LastModified>2026-10-12T10:00:00Z</LastModified></Contents><Contents><Key>dup</Key><Size>1</Size><LastModified>2026-10-12T10:00:00Z</LastModified></Contents></ListBucketResult>`,
			},
			stat2: http.StatusOK,
		},
		{
			name: "404_continuation",
			pages: []string{
				`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>` + bucket + `</Name><KeyCount>1</KeyCount><IsTruncated>true</IsTruncated><NextContinuationToken>NEXT</NextContinuationToken><Contents><Key>a</Key><Size>1</Size><LastModified>2026-10-12T10:00:00Z</LastModified></Contents></ListBucketResult>`,
				`<Error><Code>NoSuchBucket</Code><Message>gone</Message></Error>`,
			},
			stat2: http.StatusNotFound,
		},
		{
			name: "repeated_token",
			pages: []string{
				`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>` + bucket + `</Name><KeyCount>1</KeyCount><IsTruncated>true</IsTruncated><NextContinuationToken>SAME</NextContinuationToken><Contents><Key>a</Key><Size>1</Size><LastModified>2026-10-12T10:00:00Z</LastModified></Contents></ListBucketResult>`,
				`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>` + bucket + `</Name><KeyCount>1</KeyCount><IsTruncated>true</IsTruncated><NextContinuationToken>SAME</NextContinuationToken><Contents><Key>b</Key><Size>1</Size><LastModified>2026-10-12T10:00:01Z</LastModified></Contents></ListBucketResult>`,
			},
			stat2: http.StatusOK,
		},
	}

	commands := []struct {
		name    string
		cliArgs []string
		mcpTool string
		mcpArgs map[string]any
	}{
		{
			name:    "s3_rm_dup",
			cliArgs: []string{"s3", "rm", bucket, "dup", "--yes", "--json"},
			mcpTool: "s3_rm",
			mcpArgs: map[string]any{"bucket": bucket, "key": "dup", "confirmed": true},
		},
		{
			name:    "s3_rm_obj",
			cliArgs: []string{"s3", "rm", bucket, "obj", "--yes", "--json"},
			mcpTool: "s3_rm",
			mcpArgs: map[string]any{"bucket": bucket, "key": "obj", "confirmed": true},
		},
		{
			name:    "s3_bucket_delete",
			cliArgs: []string{"s3", "bucket-delete", bucket, "--yes", "--json"},
			mcpTool: "s3_bucket_delete",
			mcpArgs: map[string]any{"bucket": bucket, "confirmed": true},
		},
	}

	for _, cmd := range commands {
		for _, sc := range scenarios {
			t.Run(cmd.name+"/"+sc.name, func(t *testing.T) {
				setupCLI(t)
				saveProfile(t, "default", allowedProject)
				t.Setenv("CLOUDRU_S3_ENDPOINT", "http://s3.local.test")
				t.Setenv("CLOUDRU_S3_ACCESS_KEY", "test-access")
				t.Setenv("CLOUDRU_S3_SECRET_KEY", "test-secret")

				var deletes atomic.Int32
				var reqNum atomic.Int32
				prev := httpretry.DefaultBase
				httpretry.DefaultBase = roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if r.URL.Hostname() != "s3.local.test" {
						return prev.RoundTrip(r)
					}
					if r.Method != http.MethodGet {
						deletes.Add(1)
						return &http.Response{StatusCode: http.StatusMethodNotAllowed, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}, Request: r}, nil
					}
					idx := 0
					status := http.StatusOK
					if r.URL.Query().Get("continuation-token") != "" && len(sc.pages) > 1 {
						idx = 1
						status = sc.stat2
					}
					reqNum.Add(1)
					return &http.Response{
						StatusCode: status,
						Body:       io.NopCloser(strings.NewReader(sc.pages[idx])),
						Header:     http.Header{"Content-Type": {"application/xml"}},
						Request:    r,
					}, nil
				})
				t.Cleanup(func() { httpretry.DefaultBase = prev })

				code, out, errOut := runCLI(t, "", cmd.cliArgs...)
				if code != 5 {
					t.Fatalf("cli exit code = %d, want 5 (out=%s err=%s)", code, out, errOut)
				}
				var cliResp struct {
					Error struct {
						Reason string `json:"reason"`
					} `json:"error"`
				}
				if err := json.Unmarshal([]byte(strings.TrimSpace(out+errOut)), &cliResp); err != nil {
					t.Fatalf("cli json decode: %v (out=%q err=%q)", err, out, errOut)
				}
				if cliResp.Error.Reason != "API_ERROR" {
					t.Fatalf("cli reason = %q, want API_ERROR (%s)", cliResp.Error.Reason, out+errOut)
				}

				for transport, call := range mcpTransports(t, nil) {
					ans := call(cmd.mcpTool, cmd.mcpArgs)
					if !ans.isErr {
						t.Fatalf("mcp %s: expected error, got %s", transport, ans.text)
					}
					var m map[string]any
					if err := json.Unmarshal([]byte(ans.text), &m); err != nil {
						t.Fatalf("mcp %s decode: %v (%s)", transport, err, ans.text)
					}
					if m["reason"] != "API_ERROR" {
						t.Fatalf("mcp %s reason = %v, want API_ERROR (%s)", transport, m["reason"], ans.text)
					}
				}

				if deletes.Load() != 0 {
					t.Fatalf("expected 0 DELETE requests, got %d", deletes.Load())
				}
				if reqNum.Load() == 0 {
					t.Fatalf("expected S3 GET requests to be made")
				}
			})
		}
	}
}
