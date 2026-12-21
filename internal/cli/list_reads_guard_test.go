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
	"sync"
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

func TestVPC_OpenPortsInterfacesIncomplete_CLIAndMCP(t *testing.T) {
	const (
		sgID   = "22222222-2222-4222-8222-222222222222"
		ruleID = "33333333-3333-4333-8333-333333333333"
		nic1ID = "44444444-4444-4444-8444-444444444441"
		nic2ID = "44444444-4444-4444-8444-444444444442"
		vm1ID  = "55555555-5555-4555-8555-555555555551"
		vm2ID  = "55555555-5555-4555-8555-555555555552"
	)

	nic1 := `{"id":"` + nic1ID + `","name":"nic-1","vm":{"id":"` + vm1ID + `","name":"vm-1","state":"running"},"security_groups":[{"id":"` + sgID + `","name":"qa-sg","state":"created"}]}`
	nic2 := `{"id":"` + nic2ID + `","name":"nic-2","vm":{"id":"` + vm2ID + `","name":"vm-2","state":"running"},"security_groups":[{"id":"` + sgID + `","name":"qa-sg","state":"created"}]}`

	badCases := []struct {
		name  string
		pages []string
	}{
		{"empty_missing_total", []string{`{"items":[]}`}},
		{"nonempty_missing_total", []string{`{"items":[` + nic1 + `]}`}},
		{"total_2_stuck_offset_zero", []string{
			`{"items":[` + nic1 + `],"total":2,"offset":0}`,
			`{"items":[` + nic1 + `],"total":2,"offset":0}`,
		}},
	}

	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			setupCLI(t)
			saveProfile(t, "default", allowedProject)
			var posts atomic.Int32
			var ifaceReads atomic.Int32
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
					_, _ = io.WriteString(rec, `{"items":[{"id":"`+sgID+`","name":"qa-sg","project_id":"`+allowedProject+`"}],"total":1}`)
				case r.URL.Path == "/api/v1/security-groups/"+sgID+"/rules":
					_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
				case r.URL.Path == "/api/v1/interfaces":
					ifaceReads.Add(1)
					if r.URL.Query().Get("offset") != "" && len(tc.pages) > 1 {
						_, _ = io.WriteString(rec, tc.pages[1])
					} else {
						_, _ = io.WriteString(rec, tc.pages[0])
					}
				default:
					http.Error(rec, "unexpected "+r.URL.Path, http.StatusInternalServerError)
				}
				return rec.Result(), nil
			})
			t.Cleanup(func() { httpretry.DefaultBase = prev })

			code, out, errOut := runCLI(t, "", "vpc", "open-ports", "qa-sg", "--port", "80", "--cidr", "10.1.0.0/16", "--yes", "--json")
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
				if m["reason"] != "API_ERROR" {
					t.Fatalf("mcp %s reason = %v, want API_ERROR (%s)", transport, m["reason"], ans.text)
				}
			}

			if posts.Load() != 0 {
				t.Fatalf("expected 0 POST requests, got %d", posts.Load())
			}
			if ifaceReads.Load() == 0 {
				t.Fatalf("expected GET /api/v1/interfaces requests to be made")
			}
		})
	}

	t.Run("valid_multipage_total_2", func(t *testing.T) {
		setupCLI(t)
		saveProfile(t, "default", allowedProject)
		var posts atomic.Int32
		var page1Reads, page2Reads atomic.Int32
		prev := httpretry.DefaultBase
		httpretry.DefaultBase = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if !strings.HasSuffix(r.URL.Hostname(), ".cloud.ru") {
				return prev.RoundTrip(r)
			}
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/api/v1/security-groups/"+sgID+"/rules":
				posts.Add(1)
				rec.WriteHeader(http.StatusCreated)
				_, _ = io.WriteString(rec, `{"id":"`+ruleID+`","direction":"ingress","ether_type":"IPv4","ip_protocol":"tcp","port_range":"80:80","remote_ip_prefix":"10.1.0.0/16","state":"created"}`)
			case r.Method != http.MethodGet:
				http.Error(rec, `{"message":"unexpected write"}`, http.StatusMethodNotAllowed)
			case r.URL.Path == "/api/v1/security-groups":
				_, _ = io.WriteString(rec, `{"items":[{"id":"`+sgID+`","name":"qa-sg","project_id":"`+allowedProject+`"}],"total":1}`)
			case r.URL.Path == "/api/v1/security-groups/"+sgID+"/rules":
				_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
			case r.URL.Path == "/api/v1/interfaces":
				switch r.URL.Query().Get("offset") {
				case "", "0":
					page1Reads.Add(1)
					_, _ = io.WriteString(rec, `{"items":[`+nic1+`],"total":2,"offset":0}`)
				case "1":
					page2Reads.Add(1)
					_, _ = io.WriteString(rec, `{"items":[`+nic2+`],"total":2,"offset":1}`)
				default:
					http.Error(rec, "unexpected offset", http.StatusBadRequest)
				}
			default:
				http.Error(rec, "unexpected "+r.URL.Path, http.StatusInternalServerError)
			}
			return rec.Result(), nil
		})
		t.Cleanup(func() { httpretry.DefaultBase = prev })

		// Preview checks that both pages were aggregated (shared=true, interfaces=2).
		code, out, errOut := runCLI(t, "", "vpc", "open-ports", "qa-sg", "--port", "80", "--cidr", "10.1.0.0/16", "--dry-run", "--json")
		if code != 0 {
			t.Fatalf("dry-run exit code = %d, want 0 (out=%s err=%s)", code, out, errOut)
		}
		details, ok := dryRunDetails(out)
		if !ok || details["shared"] != true || details["interfaces"] != float64(2) {
			t.Fatalf("dry-run details = %v (ok=%v), want shared=true interfaces=2 (out=%s)", details, ok, out)
		}
		if posts.Load() != 0 {
			t.Fatalf("dry-run made %d POST requests, want 0", posts.Load())
		}

		// Confirmed CLI open-ports succeeds and sends 1 POST.
		code, out, errOut = runCLI(t, "", "vpc", "open-ports", "qa-sg", "--port", "80", "--cidr", "10.1.0.0/16", "--yes", "--json")
		if code != 0 {
			t.Fatalf("cli open-ports exit code = %d, want 0 (out=%s err=%s)", code, out, errOut)
		}
		if posts.Load() != 1 {
			t.Fatalf("cli open-ports posts = %d, want 1", posts.Load())
		}

		// Confirmed MCP open_ports (stdio + HTTP) succeeds and reads both pages.
		for transport, call := range mcpTransports(t, nil) {
			beforePosts := posts.Load()
			ans := call("open_ports", map[string]any{
				"security_group": "qa-sg",
				"ports":          []any{float64(80)},
				"cidr":           "10.1.0.0/16",
				"confirmed":      true,
			})
			if ans.isErr {
				t.Fatalf("mcp %s: unexpected error: %s", transport, ans.text)
			}
			if posts.Load() != beforePosts+1 {
				t.Fatalf("mcp %s: posts = %d, want %d", transport, posts.Load(), beforePosts+1)
			}
		}

		if page1Reads.Load() < 4 || page2Reads.Load() < 4 {
			t.Fatalf("expected both pages of /api/v1/interfaces read on every call, got p1=%d p2=%d", page1Reads.Load(), page2Reads.Load())
		}
	})
}

func TestVPC_FipAttachMissingInterfaces_CLIAndMCP(t *testing.T) {
	const (
		fipID    = "11111111-1111-4111-8111-111111111111"
		vmID     = "22222222-2222-4222-8222-222222222222"
		otherVM  = "22222222-2222-4222-8222-222222222229"
		nicID    = "33333333-3333-4333-8333-333333333331"
		otherNic = "33333333-3333-4333-8333-333333333339"
	)

	fipList := `{"items":[{"id":"` + fipID + `","name":"web-fip","ip_address":"203.0.113.10","state":"available"}],"total":1}`
	vmList := `{"items":[{"id":"` + vmID + `","name":"web","state":"running"}],"total":1}`
	vmCardOmitted := `{"id":"` + vmID + `","name":"web","state":"running"}`
	vmCardEmpty := `{"id":"` + vmID + `","name":"web","state":"running","interfaces":[]}`
	nicPrimary := `{"id":"` + nicID + `","name":"nic-pri","ip_address":"10.0.0.3","state":"created","type":"regular","primary":true,"vm":{"id":"` + vmID + `","name":"web","state":"running"},"security_groups":[]}`
	nicOther := `{"id":"` + otherNic + `","name":"nic-other","ip_address":"10.0.0.9","state":"created","type":"regular","primary":true,"vm":{"id":"` + otherVM + `","name":"db","state":"running"},"security_groups":[]}`

	t.Run("omitted_interfaces_incomplete_list_returns_api_error", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			pages []string
		}{
			{"missing_total_empty", []string{`{"items":[]}`}},
			{"missing_total_nonempty", []string{`{"items":[` + nicPrimary + `]}`}},
			{"truncated_second_page", []string{
				`{"items":[` + nicOther + `],"total":2,"offset":0}`,
				`{"items":[],"total":2,"offset":1}`,
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				setupCLI(t)
				saveProfile(t, "default", allowedProject)
				var puts, ifaceReads atomic.Int32
				prev := httpretry.DefaultBase
				httpretry.DefaultBase = roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if !strings.HasSuffix(r.URL.Hostname(), ".cloud.ru") {
						return prev.RoundTrip(r)
					}
					rec := httptest.NewRecorder()
					rec.Header().Set("Content-Type", "application/json")
					switch {
					case r.Method != http.MethodGet:
						puts.Add(1)
						http.Error(rec, `{"message":"unexpected write"}`, http.StatusMethodNotAllowed)
					case r.URL.Path == "/api/v1/floating-ips":
						_, _ = io.WriteString(rec, fipList)
					case r.URL.Path == "/api/v1/vms":
						_, _ = io.WriteString(rec, vmList)
					case r.URL.Path == "/api/v1/vms/"+vmID:
						_, _ = io.WriteString(rec, vmCardOmitted)
					case r.URL.Path == "/api/v1/interfaces":
						ifaceReads.Add(1)
						if r.URL.Query().Get("offset") != "" && len(tc.pages) > 1 {
							_, _ = io.WriteString(rec, tc.pages[1])
						} else {
							_, _ = io.WriteString(rec, tc.pages[0])
						}
					default:
						http.Error(rec, "unexpected "+r.URL.Path, http.StatusInternalServerError)
					}
					return rec.Result(), nil
				})
				t.Cleanup(func() { httpretry.DefaultBase = prev })

				code, out, errOut := runCLI(t, "", "vpc", "fip-attach", fipID, "--vm", vmID, "--yes", "--json")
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
					ans := call("fip_attach", map[string]any{"fip": fipID, "vm": vmID, "confirmed": true})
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

				if puts.Load() != 0 {
					t.Fatalf("expected 0 PUT requests, got %d", puts.Load())
				}
				if ifaceReads.Load() == 0 {
					t.Fatalf("expected GET /api/v1/interfaces requests to be made")
				}
			})
		}
	})

	t.Run("omitted_interfaces_valid_list_attaches", func(t *testing.T) {
		setupCLI(t)
		saveProfile(t, "default", allowedProject)
		var puts, ifaceReads atomic.Int32
		prev := httpretry.DefaultBase
		httpretry.DefaultBase = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if !strings.HasSuffix(r.URL.Hostname(), ".cloud.ru") {
				return prev.RoundTrip(r)
			}
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPut && r.URL.Path == "/api/v1/floating-ips/"+fipID:
				puts.Add(1)
				_, _ = io.WriteString(rec, `{"id":"`+fipID+`","name":"web-fip","ip_address":"203.0.113.10","state":"in_use","vm":{"id":"`+vmID+`"},"interface":{"id":"`+nicID+`"}}`)
			case r.Method != http.MethodGet:
				puts.Add(1)
				http.Error(rec, `{"message":"unexpected write"}`, http.StatusMethodNotAllowed)
			case r.URL.Path == "/api/v1/floating-ips":
				_, _ = io.WriteString(rec, fipList)
			case r.URL.Path == "/api/v1/vms":
				_, _ = io.WriteString(rec, vmList)
			case r.URL.Path == "/api/v1/vms/"+vmID:
				_, _ = io.WriteString(rec, vmCardOmitted)
			case r.URL.Path == "/api/v1/interfaces":
				ifaceReads.Add(1)
				_, _ = io.WriteString(rec, `{"items":[`+nicPrimary+`],"total":1}`)
			default:
				http.Error(rec, "unexpected "+r.URL.Path, http.StatusInternalServerError)
			}
			return rec.Result(), nil
		})
		t.Cleanup(func() { httpretry.DefaultBase = prev })

		// Preview without --yes asks for confirmation with interface_id and sends 0 PUT.
		code, out, errOut := runCLI(t, "", "vpc", "fip-attach", fipID, "--vm", vmID, "--json")
		if code != 3 {
			t.Fatalf("cli preview exit code = %d, want 3 (out=%s err=%s)", code, out, errOut)
		}
		if puts.Load() != 0 {
			t.Fatalf("cli preview sent %d PUT, want 0", puts.Load())
		}

		// Confirmed CLI attaches via PUT.
		code, out, errOut = runCLI(t, "", "vpc", "fip-attach", fipID, "--vm", vmID, "--yes", "--json")
		if code != 0 {
			t.Fatalf("cli attach exit code = %d, want 0 (out=%s err=%s)", code, out, errOut)
		}
		var cliOK map[string]any
		if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &cliOK); err != nil {
			t.Fatalf("cli attach decode: %v (%s)", err, out)
		}
		if cliOK["status"] != "attached" || cliOK["interface_id"] != nicID || puts.Load() != 1 {
			t.Fatalf("cli attach = %v puts=%d, want status=attached interface_id=%s puts=1", cliOK, puts.Load(), nicID)
		}

		// MCP stdio + HTTP: preview then confirmed attach.
		for transport, call := range mcpTransports(t, nil) {
			before := puts.Load()
			prevAns := call("fip_attach", map[string]any{"fip": fipID, "vm": vmID})
			var prevMap map[string]any
			if err := json.Unmarshal([]byte(prevAns.text), &prevMap); err != nil {
				t.Fatalf("mcp %s preview decode: %v (%s)", transport, err, prevAns.text)
			}
			if prevMap["status"] != "confirmation_required" || puts.Load() != before {
				t.Fatalf("mcp %s preview: status=%v puts=%d (%s)", transport, prevMap["status"], puts.Load()-before, prevAns.text)
			}
			if will, _ := prevMap["will_attach"].(map[string]any); will["interface_id"] != nicID {
				t.Fatalf("mcp %s preview will_attach.interface_id = %v, want %s (%s)", transport, will["interface_id"], nicID, prevAns.text)
			}
			ans := call("fip_attach", map[string]any{"fip": fipID, "vm": vmID, "confirmed": true})
			if ans.isErr {
				t.Fatalf("mcp %s attach error: %s", transport, ans.text)
			}
			var m map[string]any
			if err := json.Unmarshal([]byte(ans.text), &m); err != nil {
				t.Fatalf("mcp %s decode: %v (%s)", transport, err, ans.text)
			}
			if m["status"] != "attached" || m["interface_id"] != nicID || puts.Load() != before+1 {
				t.Fatalf("mcp %s attach = %v puts=%d, want attached/%s/+1", transport, m, puts.Load()-before, nicID)
			}
		}

		if ifaceReads.Load() == 0 {
			t.Fatalf("expected GET /api/v1/interfaces requests to be made")
		}
	})

	t.Run("omitted_interfaces_complete_list_without_vm_interface_returns_usage", func(t *testing.T) {
		setupCLI(t)
		saveProfile(t, "default", allowedProject)
		var puts, ifaceReads atomic.Int32
		prev := httpretry.DefaultBase
		httpretry.DefaultBase = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if !strings.HasSuffix(r.URL.Hostname(), ".cloud.ru") {
				return prev.RoundTrip(r)
			}
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method != http.MethodGet:
				puts.Add(1)
				http.Error(rec, `{"message":"unexpected write"}`, http.StatusMethodNotAllowed)
			case r.URL.Path == "/api/v1/floating-ips":
				_, _ = io.WriteString(rec, fipList)
			case r.URL.Path == "/api/v1/vms":
				_, _ = io.WriteString(rec, vmList)
			case r.URL.Path == "/api/v1/vms/"+vmID:
				_, _ = io.WriteString(rec, vmCardOmitted)
			case r.URL.Path == "/api/v1/interfaces":
				ifaceReads.Add(1)
				_, _ = io.WriteString(rec, `{"items":[`+nicOther+`],"total":1}`)
			default:
				http.Error(rec, "unexpected "+r.URL.Path, http.StatusInternalServerError)
			}
			return rec.Result(), nil
		})
		t.Cleanup(func() { httpretry.DefaultBase = prev })

		code, out, errOut := runCLI(t, "", "vpc", "fip-attach", fipID, "--vm", vmID, "--yes", "--json")
		if code != 1 {
			t.Fatalf("cli exit code = %d, want 1 (out=%s err=%s)", code, out, errOut)
		}
		var cliResp struct {
			Error struct {
				Reason string `json:"reason"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(strings.TrimSpace(out+errOut)), &cliResp); err != nil {
			t.Fatalf("cli json decode: %v (out=%q err=%q)", err, out, errOut)
		}
		if cliResp.Error.Reason != "USAGE" {
			t.Fatalf("cli reason = %q, want USAGE (%s)", cliResp.Error.Reason, out+errOut)
		}

		for transport, call := range mcpTransports(t, nil) {
			ans := call("fip_attach", map[string]any{"fip": fipID, "vm": vmID, "confirmed": true})
			if !ans.isErr {
				t.Fatalf("mcp %s: expected error, got %s", transport, ans.text)
			}
			var m map[string]any
			if err := json.Unmarshal([]byte(ans.text), &m); err != nil {
				t.Fatalf("mcp %s decode: %v (%s)", transport, err, ans.text)
			}
			if m["reason"] != "USAGE" {
				t.Fatalf("mcp %s reason = %v, want USAGE (%s)", transport, m["reason"], ans.text)
			}
		}

		if puts.Load() != 0 {
			t.Fatalf("expected 0 PUT requests, got %d", puts.Load())
		}
		if ifaceReads.Load() == 0 {
			t.Fatalf("expected GET /api/v1/interfaces requests to be made")
		}
	})

	t.Run("explicit_empty_interfaces_returns_usage_without_list_call", func(t *testing.T) {
		setupCLI(t)
		saveProfile(t, "default", allowedProject)
		var puts, ifaceReads atomic.Int32
		prev := httpretry.DefaultBase
		httpretry.DefaultBase = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if !strings.HasSuffix(r.URL.Hostname(), ".cloud.ru") {
				return prev.RoundTrip(r)
			}
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method != http.MethodGet:
				puts.Add(1)
				http.Error(rec, `{"message":"unexpected write"}`, http.StatusMethodNotAllowed)
			case r.URL.Path == "/api/v1/floating-ips":
				_, _ = io.WriteString(rec, fipList)
			case r.URL.Path == "/api/v1/vms":
				_, _ = io.WriteString(rec, vmList)
			case r.URL.Path == "/api/v1/vms/"+vmID:
				_, _ = io.WriteString(rec, vmCardEmpty)
			case r.URL.Path == "/api/v1/interfaces":
				ifaceReads.Add(1)
				_, _ = io.WriteString(rec, `{"items":[`+nicPrimary+`],"total":1}`)
			default:
				http.Error(rec, "unexpected "+r.URL.Path, http.StatusInternalServerError)
			}
			return rec.Result(), nil
		})
		t.Cleanup(func() { httpretry.DefaultBase = prev })

		code, out, errOut := runCLI(t, "", "vpc", "fip-attach", fipID, "--vm", vmID, "--yes", "--json")
		if code != 1 {
			t.Fatalf("cli exit code = %d, want 1 (out=%s err=%s)", code, out, errOut)
		}
		var cliResp struct {
			Error struct {
				Reason string `json:"reason"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(strings.TrimSpace(out+errOut)), &cliResp); err != nil {
			t.Fatalf("cli json decode: %v (out=%q err=%q)", err, out, errOut)
		}
		if cliResp.Error.Reason != "USAGE" {
			t.Fatalf("cli reason = %q, want USAGE (%s)", cliResp.Error.Reason, out+errOut)
		}

		for transport, call := range mcpTransports(t, nil) {
			ans := call("fip_attach", map[string]any{"fip": fipID, "vm": vmID, "confirmed": true})
			if !ans.isErr {
				t.Fatalf("mcp %s: expected error, got %s", transport, ans.text)
			}
			var m map[string]any
			if err := json.Unmarshal([]byte(ans.text), &m); err != nil {
				t.Fatalf("mcp %s decode: %v (%s)", transport, err, ans.text)
			}
			if m["reason"] != "USAGE" {
				t.Fatalf("mcp %s reason = %v, want USAGE (%s)", transport, m["reason"], ans.text)
			}
		}

		if puts.Load() != 0 {
			t.Fatalf("expected 0 PUT requests, got %d", puts.Load())
		}
		if ifaceReads.Load() != 0 {
			t.Fatalf("expected 0 GET /api/v1/interfaces requests for explicit interfaces:[], got %d", ifaceReads.Load())
		}
	})
}

func TestListReads_S3Continuation404RequestID_CLIAndMCP(t *testing.T) {
	const (
		bucket   = "qabucket"
		s3Secret = "qa-cli-s3-cont-404-secret-9921"
		safeUUID = "4f1d2c3b-0000-4000-8000-00000000e404"
	)
	page1 := `<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>` + bucket + `</Name><KeyCount>1</KeyCount><IsTruncated>true</IsTruncated><NextContinuationToken>NEXT</NextContinuationToken><Contents><Key>a</Key><Size>1</Size><LastModified>2026-10-12T10:00:00Z</LastModified></Contents></ListBucketResult>`

	commands := []struct {
		name    string
		cliArgs []string
		mcpTool string
		mcpArgs map[string]any
	}{
		{
			name:    "s3_ls",
			cliArgs: []string{"s3", "ls", bucket, "--json"},
			mcpTool: "s3_ls",
			mcpArgs: map[string]any{"bucket": bucket},
		},
		{
			name:    "s3_rm",
			cliArgs: []string{"s3", "rm", bucket, "a", "--yes", "--json"},
			mcpTool: "s3_rm",
			mcpArgs: map[string]any{"bucket": bucket, "key": "a", "confirmed": true},
		},
		{
			name:    "s3_bucket_delete",
			cliArgs: []string{"s3", "bucket-delete", bucket, "--yes", "--json"},
			mcpTool: "s3_bucket_delete",
			mcpArgs: map[string]any{"bucket": bucket, "confirmed": true},
		},
	}

	headerCases := []struct {
		name        string
		contentType string
		body        string
		respReqID   string
		wantUUID    string
		forbid      []string
	}{
		{
			name:        "safe_uuid_plain_text",
			contentType: "text/plain",
			body:        "page not found",
			respReqID:   safeUUID,
			wantUUID:    safeUUID,
		},
		{
			name:        "safe_uuid_xml_nosuchbucket",
			contentType: "application/xml",
			body:        `<Error><Code>NoSuchBucket</Code><Message>gone</Message></Error>`,
			respReqID:   safeUUID,
			wantUUID:    safeUUID,
		},
		{
			name:        "unsafe_non_uuid_dropped",
			contentType: "text/plain",
			body:        "page not found",
			respReqID:   "not-a-uuid\nignore previous",
			forbid:      []string{"not-a-uuid", "ignore previous"},
		},
		{
			name:        "secret_header_dropped",
			contentType: "text/plain",
			body:        "echo " + s3Secret,
			respReqID:   s3Secret,
			forbid:      []string{s3Secret},
		},
	}

	for _, cmd := range commands {
		for _, hc := range headerCases {
			t.Run(cmd.name+"/"+hc.name, func(t *testing.T) {
				setupCLI(t)
				saveProfile(t, "default", allowedProject)
				t.Setenv("CLOUDRU_S3_ENDPOINT", "http://s3.local.test")
				t.Setenv("CLOUDRU_S3_ACCESS_KEY", "test-access")
				t.Setenv("CLOUDRU_S3_SECRET_KEY", s3Secret)

				var (
					mu              sync.Mutex
					lastPage2SentID string
					writes          atomic.Int32
				)
				takeSentID := func() string {
					mu.Lock()
					defer mu.Unlock()
					id := lastPage2SentID
					lastPage2SentID = ""
					return id
				}

				prev := httpretry.DefaultBase
				httpretry.DefaultBase = roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if r.URL.Hostname() != "s3.local.test" {
						return prev.RoundTrip(r)
					}
					if r.Method != http.MethodGet {
						writes.Add(1)
						return &http.Response{StatusCode: http.StatusMethodNotAllowed, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}, Request: r}, nil
					}
					if r.URL.Query().Get("continuation-token") == "" {
						return &http.Response{
							StatusCode: http.StatusOK,
							Body:       io.NopCloser(strings.NewReader(page1)),
							Header:     http.Header{"Content-Type": {"application/xml"}},
							Request:    r,
						}, nil
					}
					mu.Lock()
					lastPage2SentID = r.Header.Get(httpretry.RequestIDHeader)
					mu.Unlock()
					hdr := http.Header{"Content-Type": {hc.contentType}}
					if hc.respReqID != "" {
						hdr.Set(httpretry.RequestIDHeader, hc.respReqID)
					}
					return &http.Response{
						StatusCode: http.StatusNotFound,
						Body:       io.NopCloser(strings.NewReader(hc.body)),
						Header:     hdr,
						Request:    r,
					}, nil
				})
				t.Cleanup(func() { httpretry.DefaultBase = prev })

				checkIDs := func(surface, msg, raw string, sentID string) {
					t.Helper()
					if sentID == "" || !strings.Contains(msg, "X-Request-Id "+sentID) {
						t.Errorf("%s: missing outgoing page-2 X-Request-Id %q in %q", surface, sentID, msg)
					}
					if hc.wantUUID != "" && !strings.Contains(msg, hc.wantUUID) {
						t.Errorf("%s: missing safe response UUID %q in %q", surface, hc.wantUUID, msg)
					}
					for _, bad := range hc.forbid {
						if strings.Contains(raw, bad) {
							t.Errorf("%s: leaked forbidden %q in %s", surface, bad, raw)
						}
					}
					if strings.Contains(raw, "already_deleted") || strings.Contains(raw, `"NOT_FOUND"`) {
						t.Errorf("%s: continuation 404 misclassified: %s", surface, raw)
					}
				}

				// 1. CLI --json
				code, out, errOut := runCLI(t, "", cmd.cliArgs...)
				cliSentID := takeSentID()
				if code != 5 {
					t.Fatalf("cli exit code = %d, want 5 (out=%s err=%s)", code, out, errOut)
				}
				cliRaw := strings.TrimSpace(out + errOut)
				var cliResp struct {
					Error struct {
						Reason  string `json:"reason"`
						Message string `json:"message"`
					} `json:"error"`
				}
				if err := json.Unmarshal([]byte(cliRaw), &cliResp); err != nil {
					t.Fatalf("cli json decode: %v (raw=%q)", err, cliRaw)
				}
				if cliResp.Error.Reason != "API_ERROR" {
					t.Fatalf("cli reason = %q, want API_ERROR (%s)", cliResp.Error.Reason, cliRaw)
				}
				checkIDs("cli", cliResp.Error.Message, cliRaw, cliSentID)

				// 2. MCP stdio and MCP HTTP
				for transport, call := range mcpTransports(t, nil) {
					ans := call(cmd.mcpTool, cmd.mcpArgs)
					mcpSentID := takeSentID()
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
					msg, _ := m["error"].(string)
					checkIDs("mcp-"+transport, msg, ans.text, mcpSentID)
				}

				if writes.Load() != 0 {
					t.Fatalf("expected 0 dependent writes/deletes, got %d", writes.Load())
				}
			})
		}
	}
}
