// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

// Every create tool that reads an inventory list before creating must fail
// closed with zero dependent write requests when that list is incomplete,
// malformed, has null pagination fields, or contains an unnamed item.
func TestCreateTools_IncompleteOrUnnamedListBlocksWrites(t *testing.T) {
	const (
		projID   = "00000000-0000-4000-8000-000000000001"
		zoneID   = "00000000-0000-4000-8000-0000000000a1"
		diskID   = "00000000-0000-4000-8000-0000000000d1"
		backupID = "00000000-0000-4000-8000-0000000000b1"
	)

	type listCase struct {
		name  string
		pages []string
		stat2 int
	}

	computeBad := []listCase{
		{"unnamed item", []string{`{"items":[{"id":"x1"}],"total":1}`}, 200},
		{"null items", []string{`{"items":null}`}, 200},
		{"null offset", []string{`{"items":[],"offset":null}`}, 200},
		{"null total", []string{`{"items":[],"total":null}`}, 200},
		{"missing total", []string{`{"items":[]}`}, 200},
		{"conflicting total and Total", []string{`{"items":[{"id":"x1","name":"other"}],"total":2,"Total":1}`}, 200},
		{"conflicting Total and total", []string{`{"items":[{"id":"x1","name":"other"}],"Total":1,"total":2}`}, 200},
		{"conflicting offset and Offset", []string{`{"items":[],"total":0,"offset":0,"Offset":100}`}, 200},
		{"conflicting Offset and offset", []string{`{"items":[],"total":0,"Offset":100,"offset":0}`}, 200},
		{"broken second page 206", []string{
			`{"items":[{"id":"x1","name":"other"}],"total":2,"offset":0}`,
			`{"items":[{"id":"x2","name":"two"}],"total":2,"offset":1}`,
		}, http.StatusPartialContent},
	}

	t.Run("disk_create", func(t *testing.T) {
		for _, tc := range computeBad {
			t.Run(tc.name, func(t *testing.T) {
				var pages, writes int
				fake := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
					switch {
					case r.Method != http.MethodGet:
						writes++
						http.Error(w, "unexpected write", http.StatusMethodNotAllowed)
					case r.URL.Path == "/api/v1/disks":
						pages++
						if pages == 2 {
							w.WriteHeader(tc.stat2)
						}
						_, _ = io.WriteString(w, tc.pages[pages-1])
					case r.URL.Path == "/api/v1/disk-types":
						_, _ = io.WriteString(w, `{"items":[{"id":"dt-1","name":"SSD"}],"total":1}`)
					case r.URL.Path == "/api/v1/availability-zones":
						_, _ = io.WriteString(w, fmt.Sprintf(`{"items":[{"id":%q,"name":"ru.AZ-1","enabled":true}],"total":1}`, zoneID))
					default:
						return false
					}
					return true
				}}
				got, raw, failed := callNamed(t, apiFakeRegistry(t, fake), "disk_create", map[string]any{
					"name": "data", "size_gb": 10, "zone": zoneID, "disk_type": "SSD", "confirmed": true,
				})
				if !failed || got["reason"] != "API_ERROR" || writes != 0 || pages != len(tc.pages) {
					t.Fatalf("failed=%v reason=%v writes=%d pages=%d (%s)", failed, got["reason"], writes, pages, raw)
				}
			})
		}
	})

	t.Run("backup_create", func(t *testing.T) {
		cases := []listCase{
			{"unnamed backup for source", []string{fmt.Sprintf(`{"items":[{"id":"b1","resource":{"resource_id":%q,"resource_type":"disk"}}],"total":1}`, diskID)}, 200},
			{"missing resource id", []string{`{"items":[{"id":"b1","name":"old"}],"total":1}`}, 200},
			{"non-UUID resource id", []string{`{"items":[{"id":"b1","name":"old","resource":{"resource_id":"not-a-uuid","resource_type":"disk"}}],"total":1}`}, 200},
			{"whitespace-padded resource id", []string{fmt.Sprintf(`{"items":[{"id":"b1","name":"old","resource":{"resource_id":" %s ","resource_type":"disk"}}],"total":1}`, diskID)}, 200},
			{"null items", []string{`{"items":null}`}, 200},
			{"null offset", []string{`{"items":[],"offset":null}`}, 200},
			{"broken second page 206", []string{
				fmt.Sprintf(`{"items":[{"id":"b1","name":"old","resource":{"resource_id":%q,"resource_type":"disk"}}],"total":2,"offset":0}`, diskID),
				fmt.Sprintf(`{"items":[{"id":"b2","name":"two","resource":{"resource_id":%q,"resource_type":"disk"}}],"total":2,"offset":1}`, diskID),
			}, http.StatusPartialContent},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var pages, writes int
				fake := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
					switch {
					case r.Method != http.MethodGet:
						writes++
						http.Error(w, "unexpected write", http.StatusMethodNotAllowed)
					case r.URL.Path == "/api/v1/disks/"+diskID:
						_, _ = io.WriteString(w, fmt.Sprintf(`{"id":%q,"name":"data","size":10,"project_id":%q,"availability_zone":{"name":"ru.AZ-1"}}`, diskID, dbaasProject))
					case r.URL.Path == "/api/v1/backups":
						pages++
						if pages == 2 {
							w.WriteHeader(tc.stat2)
						}
						_, _ = io.WriteString(w, tc.pages[pages-1])
					default:
						return false
					}
					return true
				}}
				got, raw, failed := callNamed(t, apiFakeRegistry(t, fake), "backup_create", map[string]any{
					"disk_id": diskID, "name": "nightly", "confirmed": true,
				})
				if !failed || got["reason"] != "API_ERROR" || writes != 0 || pages != len(tc.pages) {
					t.Fatalf("failed=%v reason=%v writes=%d pages=%d (%s)", failed, got["reason"], writes, pages, raw)
				}
			})
		}

		t.Run("uppercase UUID resource id gives already_exists with zero writes", func(t *testing.T) {
			var writes int
			fake := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
				switch {
				case r.Method != http.MethodGet:
					writes++
					http.Error(w, "unexpected write", http.StatusMethodNotAllowed)
				case r.URL.Path == "/api/v1/disks/"+diskID:
					_, _ = io.WriteString(w, fmt.Sprintf(`{"id":%q,"name":"data","size":10,"project_id":%q,"availability_zone":{"name":"ru.AZ-1"}}`, diskID, dbaasProject))
				case r.URL.Path == "/api/v1/backups":
					_, _ = io.WriteString(w, fmt.Sprintf(`{"items":[{"id":%q,"name":"nightly","state":"created","created_at":"2026-10-12T10:00:00Z","resource":{"resource_id":%q,"resource_type":"disk"}}],"total":1}`, backupID, strings.ToUpper(diskID)))
				default:
					return false
				}
				return true
			}}
			got, raw, failed := callNamed(t, apiFakeRegistry(t, fake), "backup_create", map[string]any{
				"disk_id": diskID, "name": "nightly", "confirmed": true,
			})
			if failed || got["status"] != "already_exists" || got["backup_id"] != backupID || writes != 0 {
				t.Fatalf("failed=%v status=%v backup_id=%v writes=%d (%s)", failed, got["status"], got["backup_id"], writes, raw)
			}
		})
	})

	t.Run("image_create_empty_type_private_parity", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			listBody   string
			wantReason string
		}{
			{"taken name with empty type", `{"items":[{"id":"img-1","name":"app-img","status":"active"}],"total":1}`, "USAGE"},
			{"unnamed image with empty type", `{"items":[{"id":"img-1","name":"","status":"active"}],"total":1}`, "API_ERROR"},
			{"conflicting total and Total", `{"items":[{"id":"img-1","name":"other","status":"active"}],"total":2,"Total":1}`, "API_ERROR"},
			{"conflicting Total and total", `{"items":[{"id":"img-1","name":"other","status":"active"}],"Total":1,"total":2}`, "API_ERROR"},
			{"conflicting offset and Offset", `{"items":[],"total":0,"offset":0,"Offset":100}`, "API_ERROR"},
			{"conflicting Offset and offset", `{"items":[],"total":0,"Offset":100,"offset":0}`, "API_ERROR"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var writes int
				fake := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
					switch {
					case r.Method != http.MethodGet:
						writes++
						http.Error(w, "unexpected write", http.StatusMethodNotAllowed)
					case r.URL.Path == "/api/v1/images":
						_, _ = io.WriteString(w, tc.listBody)
					case r.URL.Path == "/api/v1/availability-zones":
						_, _ = io.WriteString(w, fmt.Sprintf(`{"items":[{"id":%q,"name":"ru.AZ-1","enabled":true}],"total":1}`, zoneID))
					default:
						return false
					}
					return true
				}}
				got, raw, failed := callNamed(t, apiFakeRegistry(t, fake), "image_create", map[string]any{
					"name": "app-img", "disk_id": diskID, "zone": zoneID, "confirmed": true,
				})
				if !failed || writes != 0 || (tc.wantReason == "API_ERROR" && got["reason"] != "API_ERROR") ||
					(tc.wantReason == "USAGE" && !strings.Contains(raw, "already exists")) {
					t.Fatalf("failed=%v reason=%v writes=%d (%s)", failed, got["reason"], writes, raw)
				}
			})
		}
	})

	t.Run("backup_restore", func(t *testing.T) {
		for _, tc := range computeBad {
			t.Run(tc.name, func(t *testing.T) {
				var pages, writes int
				fake := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
					switch {
					case r.Method != http.MethodGet:
						writes++
						http.Error(w, "unexpected write", http.StatusMethodNotAllowed)
					case r.URL.Path == "/api/v1/disks":
						pages++
						if pages == 2 {
							w.WriteHeader(tc.stat2)
						}
						_, _ = io.WriteString(w, tc.pages[pages-1])
					case r.URL.Path == "/api/v1/backups/"+backupID:
						_, _ = io.WriteString(w, fmt.Sprintf(`{"id":%q,"state":"created","project_id":%q,"resource":{"resource_type":"disk","resource_state":{"size":10,"availability_zone":{"id":%q}}}}`, backupID, dbaasProject, zoneID))
					default:
						return false
					}
					return true
				}}
				got, raw, failed := callNamed(t, apiFakeRegistry(t, fake), "backup_restore", map[string]any{
					"backup_id": backupID, "name": "restored", "confirmed": true,
				})
				if !failed || got["reason"] != "API_ERROR" || writes != 0 || pages != len(tc.pages) {
					t.Fatalf("failed=%v reason=%v writes=%d pages=%d (%s)", failed, got["reason"], writes, pages, raw)
				}
			})
		}
	})

	type protoService struct {
		tool  string
		host  string
		path  string
		field string
		tok   string
		args  map[string]any
		extra func(w http.ResponseWriter, r *http.Request) bool
	}

	protoServices := []protoService{
		{
			tool: "ca_list", host: "containers.api.cloud.ru", path: "/v2/containers", field: "data", tok: "nextPageToken",
			args: map[string]any{},
		},
		{
			tool: "vpc_create", host: "vpc.api.cloud.ru", path: "/v1/vpcs", field: "vpcs", tok: "nextPageToken",
			args: map[string]any{"name": "vpc-new", "confirmed": true},
		},
		{
			tool: "dns_zone_create", host: "dns.api.cloud.ru", path: "/v1/publicZones", field: "zones", tok: "nextPageToken",
			args: map[string]any{"domain": "example.test.", "name": "example.test.", "confirmed": true},
		},
		{
			tool: "lb_create", host: "nlb.api.cloud.ru", path: "/v2/networkLoadBalancers", field: "balancers", tok: "next_page_token",
			args: map[string]any{"name": "nlb-new", "target_group_id": projID, "port": 80, "confirmed": true},
		},
		{
			tool: "cert_issue_le", host: "certificatemanager.api.cloud.ru", path: "/v1/certificate", field: "certificates", tok: "nextPageToken",
			args: map[string]any{"name": "tls-new", "dns_names": []any{"app.example.test"}, "confirmed": true},
		},
		{
			tool: "secret_create", host: "secretmanager.api.cloud.ru", path: "/v2/secret", field: "secrets", tok: "nextPageToken",
			args: map[string]any{"path": "app/db", "value": "topsecret-value", "confirmed": true},
		},
	}

	for _, svc := range protoServices {
		t.Run(svc.tool, func(t *testing.T) {
			cases := []listCase{
				{"null array", []string{fmt.Sprintf(`{%q:null}`, svc.field)}, 200},
				{"null element", []string{fmt.Sprintf(`{%q:[null]}`, svc.field)}, 200},
				{"null body", []string{`null`}, 200},
				{"null cursor", []string{fmt.Sprintf(`{%q:[],%q:null}`, svc.field, svc.tok)}, 200},
			}
			if svc.tool != "ca_list" {
				cases = append([]listCase{{"unnamed item", []string{fmt.Sprintf(`{%q:[{"id":"row-1"}]}`, svc.field)}, 200}}, cases...)
			}
			if svc.tool != "cert_issue_le" && svc.tool != "secret_create" {
				cases = append(cases, listCase{
					name: "broken second page 206",
					pages: []string{
						fmt.Sprintf(`{%q:[{"id":"row-1","name":"other"}],%q:"p2"}`, svc.field, svc.tok),
						fmt.Sprintf(`{%q:[]}`, svc.field),
					},
					stat2: http.StatusPartialContent,
				})
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					var pages, writes int
					fake := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
						if r.URL.Host == svc.host && r.Method != http.MethodGet {
							writes++
							http.Error(w, "unexpected write", http.StatusMethodNotAllowed)
							return true
						}
						if r.URL.Host == svc.host && r.URL.Path == svc.path {
							pages++
							if pages == 2 {
								w.WriteHeader(tc.stat2)
							}
							_, _ = io.WriteString(w, tc.pages[pages-1])
							return true
						}
						if svc.extra != nil && svc.extra(w, r) {
							return true
						}
						return false
					}}
					got, raw, failed := callNamed(t, apiFakeRegistry(t, fake), svc.tool, svc.args)
					if !failed || got["reason"] != "API_ERROR" || writes != 0 || pages != len(tc.pages) {
						t.Fatalf("failed=%v reason=%v writes=%d pages=%d (%s)", failed, got["reason"], writes, pages, raw)
					}
				})
			}
		})
	}

	t.Run("s3_bucket_create", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			status int
			body   string
		}{
			{"unnamed bucket", http.StatusOK, `<?xml version="1.0" encoding="UTF-8"?><ListAllMyBucketsResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Buckets><Bucket><Name></Name><CreationDate>2026-10-12T10:00:00Z</CreationDate></Bucket></Buckets></ListAllMyBucketsResult>`},
			{"other XML root", http.StatusOK, `<OtherResult/>`},
			{"partial status 206", http.StatusPartialContent, `<?xml version="1.0" encoding="UTF-8"?><ListAllMyBucketsResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Buckets></Buckets></ListAllMyBucketsResult>`},
			{"malformed xml", http.StatusOK, `<ListAllMyBucketsResult><Buckets>`},
			{"non-empty continuation token", http.StatusOK, `<?xml version="1.0" encoding="UTF-8"?><ListAllMyBucketsResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Buckets></Buckets><ContinuationToken>page-2</ContinuationToken></ListAllMyBucketsResult>`},
			{"explicit IsTruncated true", http.StatusOK, `<?xml version="1.0" encoding="UTF-8"?><ListAllMyBucketsResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Buckets></Buckets><IsTruncated>true</IsTruncated></ListAllMyBucketsResult>`},
			{"broken tail after closing root", http.StatusOK, `<?xml version="1.0" encoding="UTF-8"?><ListAllMyBucketsResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Buckets></Buckets></ListAllMyBucketsResult><broken`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var reads, writes int
				old := httpretry.DefaultBase
				httpretry.DefaultBase = roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if r.Method != http.MethodGet {
						writes++
						return &http.Response{StatusCode: http.StatusMethodNotAllowed, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}, Request: r}, nil
					}
					reads++
					return &http.Response{
						StatusCode: tc.status,
						Body:       io.NopCloser(strings.NewReader(tc.body)),
						Header:     http.Header{"Content-Type": {"application/xml"}},
						Request:    r,
					}, nil
				})
				t.Cleanup(func() { httpretry.DefaultBase = old })

				reg := New(func(map[string]any) (*engine.Engine, error) {
					return &engine.Engine{
						Config: config.Config{
							ProjectID: projID, KeyID: "k", Secret: "s",
							S3: config.S3Config{Endpoint: "http://s3.local.test", AccessKey: "ak", SecretKey: "fixture-s3-secret"},
						},
						Auth:    staticToken{},
						Cloud:   provision.NewCloudRuAdapter(&http.Client{}, ""),
						Printer: output.NewWithWriter(io.Discard, output.ModeText, false),
					}, nil
				})
				reg.SetStateDir(t.TempDir())
				got, raw, failed := callNamed(t, reg, "s3_bucket_create", map[string]any{"bucket": "new-bucket-123", "confirmed": true})
				if !failed || got["reason"] != "API_ERROR" || reads != 1 || writes != 0 || got["status"] == "created" {
					t.Fatalf("failed=%v reason=%v reads=%d writes=%d (%s)", failed, got["reason"], reads, writes, raw)
				}
			})
		}
	})

	t.Run("s3_contradictory_xml_blocks_bucket_delete_and_rm", func(t *testing.T) {
		xmlCases := []struct {
			name string
			body string
		}{
			{"other_xml_root", `<OtherResult/>`},
			{"foreign_bucket_name", `<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>other-bucket</Name><IsTruncated>false</IsTruncated></ListBucketResult>`},
			{"keycount_mismatch_zero_objects", `<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>demo-bucket-123</Name><KeyCount>1</KeyCount><IsTruncated>false</IsTruncated></ListBucketResult>`},
			{"broken_tail_after_root", `<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>demo-bucket-123</Name><IsTruncated>false</IsTruncated></ListBucketResult><broken`},
		}
		for _, tc := range []struct {
			tool string
			args map[string]any
		}{
			{"s3_bucket_delete", map[string]any{"bucket": "demo-bucket-123", "confirmed": true}},
			{"s3_rm", map[string]any{"bucket": "demo-bucket-123", "key": "a.txt", "confirmed": true}},
		} {
			for _, xc := range xmlCases {
				t.Run(tc.tool+"/"+xc.name, func(t *testing.T) {
					var reads, writes int
					old := httpretry.DefaultBase
					httpretry.DefaultBase = roundTripFunc(func(r *http.Request) (*http.Response, error) {
						if r.Method != http.MethodGet {
							writes++
							return &http.Response{StatusCode: http.StatusMethodNotAllowed, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}, Request: r}, nil
						}
						reads++
						return &http.Response{
							StatusCode: http.StatusOK,
							Body:       io.NopCloser(strings.NewReader(xc.body)),
							Header:     http.Header{"Content-Type": {"application/xml"}},
							Request:    r,
						}, nil
					})
					t.Cleanup(func() { httpretry.DefaultBase = old })

					reg := New(func(map[string]any) (*engine.Engine, error) {
						return &engine.Engine{
							Config: config.Config{
								ProjectID: projID, KeyID: "k", Secret: "s",
								S3: config.S3Config{Endpoint: "http://s3.local.test", AccessKey: "ak", SecretKey: "fixture-s3-secret"},
							},
							Auth:    staticToken{},
							Cloud:   provision.NewCloudRuAdapter(&http.Client{}, ""),
							Printer: output.NewWithWriter(io.Discard, output.ModeText, false),
						}, nil
					})
					reg.SetStateDir(t.TempDir())
					got, raw, failed := callNamed(t, reg, tc.tool, tc.args)
					if !failed || got["reason"] != "API_ERROR" || got["status"] == "already_deleted" || reads != 1 || writes != 0 {
						t.Fatalf("%s on %s: failed=%v reason=%v status=%v reads=%d writes=%d (%s)", tc.tool, xc.name, failed, got["reason"], got["status"], reads, writes, raw)
					}
				})
			}
		}
	})

	t.Run("s3_rm_canceled_context_not_already_deleted", func(t *testing.T) {
		var writes int
		old := httpretry.DefaultBase
		httpretry.DefaultBase = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method != http.MethodGet {
				writes++
			}
			return nil, r.Context().Err()
		})
		t.Cleanup(func() { httpretry.DefaultBase = old })

		reg := New(func(map[string]any) (*engine.Engine, error) {
			return &engine.Engine{
				Config: config.Config{
					ProjectID: projID, KeyID: "k", Secret: "s",
					S3: config.S3Config{Endpoint: "http://s3.local.test", AccessKey: "ak", SecretKey: "fixture-s3-secret"},
				},
				Auth:    staticToken{},
				Cloud:   provision.NewCloudRuAdapter(&http.Client{}, ""),
				Printer: output.NewWithWriter(io.Discard, output.ModeText, false),
			}, nil
		})
		reg.SetStateDir(t.TempDir())
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		raw, failed := reg.handlers["s3_rm"](ctx, map[string]any{"bucket": "demo-bucket-123", "key": "a.txt", "confirmed": true})
		got := decode(t, raw)
		if !failed || got["status"] == "already_deleted" || writes != 0 {
			t.Fatalf("s3_rm on canceled ctx must fail and not answer already_deleted: failed=%v status=%v writes=%d (%s)", failed, got["status"], writes, raw)
		}
	})
}

// Pre-write compute list reads that guard paid creations (image_create,
// disk_create, backup_create, backup_restore) must reject {"items":[]} without
// total and {"items":[],"total":null} with API_ERROR and 0 POSTs, while
// accepting {"items":[],"total":0} as a valid empty list.
func TestPreWriteComputeLists_RequireTotal(t *testing.T) {
	const (
		zoneID   = "00000000-0000-4000-8000-0000000000a1"
		diskID   = "00000000-0000-4000-8000-0000000000d1"
		backupID = "00000000-0000-4000-8000-0000000000b1"
		newID    = "00000000-0000-4000-8000-000000000099"
	)

	cases := []struct {
		name      string
		listBody  string
		wantError bool
	}{
		{"missing_total", `{"items":[]}`, true},
		{"null_total", `{"items":[],"total":null}`, true},
		{"zero_total", `{"items":[],"total":0}`, false},
	}

	tools := []struct {
		name     string
		tool     string
		listPath string
		postPath string
		postBody string
		args     map[string]any
		extra    func(w http.ResponseWriter, r *http.Request) bool
	}{
		{
			name:     "image_create",
			tool:     "image_create",
			listPath: "/api/v1/images",
			postPath: "/api/v1/images",
			postBody: fmt.Sprintf(`{"id":%q,"name":"app-img","status":"creating"}`, newID),
			args:     map[string]any{"name": "app-img", "disk_id": diskID, "zone": zoneID, "confirmed": true},
		},
		{
			name:     "disk_create",
			tool:     "disk_create",
			listPath: "/api/v1/disks",
			postPath: "/api/v1/disks",
			postBody: fmt.Sprintf(`{"id":%q,"name":"data","state":"available"}`, newID),
			args:     map[string]any{"name": "data", "size_gb": 10, "zone": zoneID, "disk_type": "SSD", "confirmed": true},
			extra: func(w http.ResponseWriter, r *http.Request) bool {
				if r.Method == http.MethodGet && r.URL.Path == "/api/v1/disks/"+newID {
					_, _ = io.WriteString(w, fmt.Sprintf(`{"id":%q,"name":"data","state":"available"}`, newID))
					return true
				}
				return false
			},
		},
		{
			name:     "backup_create",
			tool:     "backup_create",
			listPath: "/api/v1/backups",
			postPath: "/api/v1/backups",
			postBody: fmt.Sprintf(`{"id":%q,"name":"nightly","state":"created"}`, newID),
			args:     map[string]any{"disk_id": diskID, "name": "nightly", "wait": false, "confirmed": true},
			extra: func(w http.ResponseWriter, r *http.Request) bool {
				if r.Method == http.MethodGet && r.URL.Path == "/api/v1/disks/"+diskID {
					_, _ = io.WriteString(w, fmt.Sprintf(`{"id":%q,"name":"data","size":10,"project_id":%q,"availability_zone":{"name":"ru.AZ-1"}}`, diskID, dbaasProject))
					return true
				}
				return false
			},
		},
		{
			name:     "backup_restore",
			tool:     "backup_restore",
			listPath: "/api/v1/disks",
			postPath: "/api/v1/backups/" + backupID + "/action",
			postBody: `{"status":"accepted"}`,
			args:     map[string]any{"backup_id": backupID, "name": "restored", "wait": false, "confirmed": true},
			extra: func(w http.ResponseWriter, r *http.Request) bool {
				if r.Method == http.MethodGet && r.URL.Path == "/api/v1/backups/"+backupID {
					_, _ = io.WriteString(w, fmt.Sprintf(`{"id":%q,"state":"created","project_id":%q,"resource":{"resource_type":"disk","resource_state":{"size":10,"availability_zone":{"id":%q}}}}`, backupID, dbaasProject, zoneID))
					return true
				}
				return false
			},
		},
	}

	for _, tool := range tools {
		for _, tc := range cases {
			t.Run(tool.name+"/"+tc.name, func(t *testing.T) {
				var posts int
				fake := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
					switch {
					case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/price-calculation"):
						http.NotFound(w, r)
					case r.Method == http.MethodPost && r.URL.Path == tool.postPath:
						posts++
						if tc.wantError {
							http.Error(w, "unexpected POST", http.StatusMethodNotAllowed)
							return true
						}
						w.WriteHeader(http.StatusCreated)
						_, _ = io.WriteString(w, tool.postBody)
					case r.Method != http.MethodGet:
						posts++
						http.Error(w, "unexpected write", http.StatusMethodNotAllowed)
					case r.Method == http.MethodGet && r.URL.Path == tool.listPath:
						_, _ = io.WriteString(w, tc.listBody)
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/availability-zones":
						_, _ = io.WriteString(w, fmt.Sprintf(`{"items":[{"id":%q,"name":"ru.AZ-1","enabled":true}],"total":1}`, zoneID))
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/disk-types":
						_, _ = io.WriteString(w, `{"items":[{"id":"dt-1","name":"SSD"}],"total":1}`)
					default:
						if tool.extra != nil && tool.extra(w, r) {
							return true
						}
						return false
					}
					return true
				}}
				got, raw, failed := callNamed(t, apiFakeRegistry(t, fake), tool.tool, tool.args)
				if tc.wantError {
					if !failed || got["reason"] != "API_ERROR" || posts != 0 {
						t.Fatalf("failed=%v reason=%v posts=%d, want API_ERROR and 0 POSTs (%s)", failed, got["reason"], posts, raw)
					}
					return
				}
				if failed || posts != 1 {
					t.Fatalf("failed=%v posts=%d, want success and 1 POST (%s)", failed, posts, raw)
				}
			})
		}
	}
}

// Security group resolvers and list reads must reject GET /api/v1/security-groups
// responses without total as API_ERROR with zero writes, whether a matching group
// appears on the page or items is empty.
func TestSecurityGroupList_MissingTotalBlocksWrites(t *testing.T) {
	const (
		sgID   = "22222222-2222-4222-8222-222222222222"
		ruleID = "33333333-3333-4333-8333-333333333333"
	)

	listBodies := []struct {
		name       string
		body       string
		wantReason string
	}{
		{"missing_total_with_match", fmt.Sprintf(`{"items":[{"id":%q,"name":"qa-sg","project_id":%q}]}`, sgID, dbaasProject), "API_ERROR"},
		{"missing_total_empty", `{"items":[]}`, "API_ERROR"},
		{"null_total_empty", `{"items":[],"total":null}`, "API_ERROR"},
		{"valid_empty_total_zero", `{"items":[],"total":0}`, "NOT_FOUND"},
	}

	toolCases := []struct {
		name string
		tool string
		args map[string]any
	}{
		{
			name: "open_ports",
			tool: "open_ports",
			args: map[string]any{"security_group": "qa-sg", "ports": []any{float64(80)}, "cidr": "10.1.0.0/16", "confirmed": true},
		},
		{
			name: "close_ports",
			tool: "close_ports",
			args: map[string]any{"security_group": "qa-sg", "ports": []any{float64(80)}, "cidr": "10.1.0.0/16", "confirmed": true},
		},
		{
			name: "sg_rule_create",
			tool: "sg_rule_create",
			args: map[string]any{"security_group": "qa-sg", "direction": "ingress", "protocol": "tcp", "ports": "80", "cidr": "10.1.0.0/16", "confirmed": true},
		},
		{
			name: "sg_rule_delete",
			tool: "sg_rule_delete",
			args: map[string]any{"security_group": "qa-sg", "rule_id": ruleID, "confirmed": true},
		},
		{
			name: "list_security_groups",
			tool: "list_security_groups",
			args: map[string]any{},
		},
	}

	for _, tc := range toolCases {
		for _, lb := range listBodies {
			t.Run(tc.name+"/"+lb.name, func(t *testing.T) {
				var writes int
				fake := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
					switch {
					case r.Method != http.MethodGet:
						writes++
						http.Error(w, "unexpected write", http.StatusMethodNotAllowed)
					case r.URL.Path == "/api/v1/security-groups":
						_, _ = io.WriteString(w, lb.body)
					case r.URL.Path == "/api/v1/security-groups/"+sgID+"/rules":
						_, _ = io.WriteString(w, `{"items":[],"total":0}`)
					default:
						return false
					}
					return true
				}}
				got, raw, failed := callNamed(t, apiFakeRegistry(t, fake), tc.tool, tc.args)
				if tc.tool == "list_security_groups" && lb.wantReason == "NOT_FOUND" {
					if failed || writes != 0 {
						t.Fatalf("failed=%v writes=%d, want valid empty list (%s)", failed, writes, raw)
					}
					return
				}
				if !failed || got["reason"] != lb.wantReason || writes != 0 {
					t.Fatalf("failed=%v reason=%v writes=%d, want %s and 0 writes (%s)", failed, got["reason"], writes, lb.wantReason, raw)
				}
			})
		}
	}
}

// s3_rm and s3_bucket_delete must reject incomplete or contradictory ListObjects
// responses (duplicate key, 404 on continuation page, repeated continuation token,
// cross-page duplicate key) with API_ERROR and zero DELETE requests.
func TestS3RmAndBucketDelete_RejectIncompleteOrContradictoryList(t *testing.T) {
	const (
		projID = "00000000-0000-4000-8000-000000000001"
		bucket = "qabucket"
	)

	type s3Scenario struct {
		name      string
		pages     []string
		stat2     int
		wantReads int
	}

	scenarios := []s3Scenario{
		{
			name: "duplicate_key_page1",
			pages: []string{
				`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>` + bucket + `</Name><KeyCount>2</KeyCount><IsTruncated>false</IsTruncated><Contents><Key>dup</Key><Size>1</Size><LastModified>2026-10-12T10:00:00Z</LastModified></Contents><Contents><Key>dup</Key><Size>1</Size><LastModified>2026-10-12T10:00:00Z</LastModified></Contents></ListBucketResult>`,
			},
			stat2:     http.StatusOK,
			wantReads: 1,
		},
		{
			name: "404_on_continuation_page",
			pages: []string{
				`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>` + bucket + `</Name><KeyCount>1</KeyCount><IsTruncated>true</IsTruncated><NextContinuationToken>NEXT</NextContinuationToken><Contents><Key>a</Key><Size>1</Size><LastModified>2026-10-12T10:00:00Z</LastModified></Contents></ListBucketResult>`,
				`<Error><Code>NoSuchBucket</Code><Message>gone</Message></Error>`,
			},
			stat2:     http.StatusNotFound,
			wantReads: 2,
		},
		{
			name: "repeated_continuation_token",
			pages: []string{
				`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>` + bucket + `</Name><KeyCount>1</KeyCount><IsTruncated>true</IsTruncated><NextContinuationToken>SAME</NextContinuationToken><Contents><Key>a</Key><Size>1</Size><LastModified>2026-10-12T10:00:00Z</LastModified></Contents></ListBucketResult>`,
				`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>` + bucket + `</Name><KeyCount>1</KeyCount><IsTruncated>true</IsTruncated><NextContinuationToken>SAME</NextContinuationToken><Contents><Key>b</Key><Size>1</Size><LastModified>2026-10-12T10:00:01Z</LastModified></Contents></ListBucketResult>`,
			},
			stat2:     http.StatusOK,
			wantReads: 2,
		},
		{
			name: "duplicate_key_across_pages",
			pages: []string{
				`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>` + bucket + `</Name><KeyCount>1</KeyCount><IsTruncated>true</IsTruncated><NextContinuationToken>P2</NextContinuationToken><Contents><Key>dup</Key><Size>1</Size><LastModified>2026-10-12T10:00:00Z</LastModified></Contents></ListBucketResult>`,
				`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>` + bucket + `</Name><KeyCount>1</KeyCount><IsTruncated>false</IsTruncated><Contents><Key>dup</Key><Size>1</Size><LastModified>2026-10-12T10:00:01Z</LastModified></Contents></ListBucketResult>`,
			},
			stat2:     http.StatusOK,
			wantReads: 2,
		},
	}

	toolCases := []struct {
		name string
		tool string
		args map[string]any
	}{
		{"s3_rm_target_dup", "s3_rm", map[string]any{"bucket": bucket, "key": "dup", "confirmed": true}},
		{"s3_rm_other_key", "s3_rm", map[string]any{"bucket": bucket, "key": "obj", "confirmed": true}},
		{"s3_bucket_delete", "s3_bucket_delete", map[string]any{"bucket": bucket, "confirmed": true}},
	}

	for _, tc := range toolCases {
		for _, sc := range scenarios {
			t.Run(tc.name+"/"+sc.name, func(t *testing.T) {
				var reads, deletes int
				old := httpretry.DefaultBase
				httpretry.DefaultBase = roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if r.Method != http.MethodGet {
						deletes++
						return &http.Response{StatusCode: http.StatusMethodNotAllowed, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}, Request: r}, nil
					}
					reads++
					idx := min(reads-1, len(sc.pages)-1)
					status := http.StatusOK
					if reads >= 2 {
						status = sc.stat2
					}
					return &http.Response{
						StatusCode: status,
						Body:       io.NopCloser(strings.NewReader(sc.pages[idx])),
						Header:     http.Header{"Content-Type": {"application/xml"}},
						Request:    r,
					}, nil
				})
				t.Cleanup(func() { httpretry.DefaultBase = old })

				reg := New(func(map[string]any) (*engine.Engine, error) {
					return &engine.Engine{
						Config: config.Config{
							ProjectID: projID, KeyID: "k", Secret: "s",
							S3: config.S3Config{Endpoint: "http://s3.local.test", AccessKey: "ak", SecretKey: "fixture-s3-secret"},
						},
						Auth:    staticToken{},
						Cloud:   provision.NewCloudRuAdapter(&http.Client{}, ""),
						Printer: output.NewWithWriter(io.Discard, output.ModeText, false),
					}, nil
				})
				reg.SetStateDir(t.TempDir())
				got, raw, failed := callNamed(t, reg, tc.tool, tc.args)
				if !failed || got["reason"] != "API_ERROR" || got["status"] == "deleted" || got["status"] == "already_deleted" || deletes != 0 || reads != sc.wantReads {
					t.Fatalf("%s/%s: failed=%v reason=%v status=%v reads=%d (want %d) deletes=%d (%s)",
						tc.name, sc.name, failed, got["reason"], got["status"], reads, sc.wantReads, deletes, raw)
				}
			})
		}
	}
}

// Pre-write S3 completeness reads (s3_rm and s3_bucket_delete) must continue
// past a full 1000-key first page when IsTruncated=true:
//   - with a valid final page 2 -> 2 GETs and normal behavior;
//   - with HTTP 404 on page 2 -> 2 GETs, API_ERROR, and 0 DELETEs (both preview
//     and confirmed).
func TestS3PreWrite_FullPage1000Continuation(t *testing.T) {
	const (
		projID = "00000000-0000-4000-8000-000000000001"
		bucket = "qabucket"
		target = "item"
	)

	var p1 strings.Builder
	p1.WriteString(`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>` + bucket + `</Name><KeyCount>1000</KeyCount><IsTruncated>true</IsTruncated><NextContinuationToken>p2</NextContinuationToken>`)
	p1.WriteString(`<Contents><Key>` + target + `</Key><Size>1</Size><LastModified>2026-10-12T10:00:00Z</LastModified></Contents>`)
	for i := 1; i < 1000; i++ {
		fmt.Fprintf(&p1, `<Contents><Key>%s/%04d</Key><Size>1</Size><LastModified>2026-10-12T10:00:00Z</LastModified></Contents>`, target, i)
	}
	p1.WriteString(`</ListBucketResult>`)
	page1 := p1.String()
	page2OK := `<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>` + bucket + `</Name><KeyCount>1</KeyCount><IsTruncated>false</IsTruncated><Contents><Key>` + target + `/1000</Key><Size>1</Size><LastModified>2026-10-12T10:00:01Z</LastModified></Contents></ListBucketResult>`
	page2NotFound := `<Error><Code>NoSuchBucket</Code><Message>gone</Message></Error>`

	newS3Reg := func(t *testing.T, handler func(r *http.Request) (*http.Response, error)) *Registry {
		t.Helper()
		old := httpretry.DefaultBase
		httpretry.DefaultBase = roundTripFunc(handler)
		t.Cleanup(func() { httpretry.DefaultBase = old })

		reg := New(func(map[string]any) (*engine.Engine, error) {
			return &engine.Engine{
				Config: config.Config{
					ProjectID: projID, KeyID: "k", Secret: "s",
					S3: config.S3Config{Endpoint: "http://s3.local.test", AccessKey: "ak", SecretKey: "fixture-s3-secret"},
				},
				Auth:    staticToken{},
				Cloud:   provision.NewCloudRuAdapter(&http.Client{}, ""),
				Printer: output.NewWithWriter(io.Discard, output.ModeText, false),
			}, nil
		})
		reg.SetStateDir(t.TempDir())
		return reg
	}

	t.Run("s3_rm_valid_final_page2", func(t *testing.T) {
		var reads, deletes int
		reg := newS3Reg(t, func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodDelete {
				deletes++
				return &http.Response{StatusCode: http.StatusNoContent, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}, Request: r}, nil
			}
			reads++
			body := page1
			if reads >= 2 {
				if tok := r.URL.Query().Get("continuation-token"); tok != "p2" {
					t.Errorf("page 2 continuation-token = %q, want p2", tok)
				}
				body = page2OK
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(body)),
				Header:     http.Header{"Content-Type": {"application/xml"}},
				Request:    r,
			}, nil
		})

		prev, prevRaw, _ := callNamed(t, reg, "s3_rm", map[string]any{"bucket": bucket, "key": target})
		if prev["status"] != "confirmation_required" || reads != 2 || deletes != 0 {
			t.Fatalf("preview: status=%v reads=%d deletes=%d (%s)", prev["status"], reads, deletes, prevRaw)
		}

		reads = 0
		got, raw, failed := callNamed(t, reg, "s3_rm", map[string]any{"bucket": bucket, "key": target, "confirmed": true})
		if failed || got["status"] != "deleted" || reads != 2 || deletes != 1 {
			t.Fatalf("confirmed: failed=%v status=%v reads=%d deletes=%d (%s)", failed, got["status"], reads, deletes, raw)
		}
	})

	t.Run("s3_bucket_delete_valid_final_page2_reports_not_empty", func(t *testing.T) {
		var reads, deletes int
		reg := newS3Reg(t, func(r *http.Request) (*http.Response, error) {
			if r.Method != http.MethodGet {
				deletes++
				return &http.Response{StatusCode: http.StatusMethodNotAllowed, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}, Request: r}, nil
			}
			reads++
			body := page1
			if reads >= 2 {
				body = page2OK
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(body)),
				Header:     http.Header{"Content-Type": {"application/xml"}},
				Request:    r,
			}, nil
		})

		got, raw, failed := callNamed(t, reg, "s3_bucket_delete", map[string]any{"bucket": bucket, "confirmed": true})
		if !failed || got["reason"] != "USAGE" || reads != 2 || deletes != 0 {
			t.Fatalf("bucket_delete valid page 2: failed=%v reason=%v reads=%d deletes=%d (%s)", failed, got["reason"], reads, deletes, raw)
		}
	})

	for _, tc := range []struct {
		name string
		tool string
		args map[string]any
	}{
		{"s3_rm_preview_404_page2", "s3_rm", map[string]any{"bucket": bucket, "key": target}},
		{"s3_rm_confirmed_404_page2", "s3_rm", map[string]any{"bucket": bucket, "key": target, "confirmed": true}},
		{"s3_bucket_delete_preview_404_page2", "s3_bucket_delete", map[string]any{"bucket": bucket}},
		{"s3_bucket_delete_confirmed_404_page2", "s3_bucket_delete", map[string]any{"bucket": bucket, "confirmed": true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reads, deletes int
			reg := newS3Reg(t, func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodGet {
					deletes++
					return &http.Response{StatusCode: http.StatusMethodNotAllowed, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}, Request: r}, nil
				}
				reads++
				status := http.StatusOK
				body := page1
				if reads >= 2 {
					status = http.StatusNotFound
					body = page2NotFound
				}
				return &http.Response{
					StatusCode: status,
					Body:       io.NopCloser(strings.NewReader(body)),
					Header:     http.Header{"Content-Type": {"application/xml"}},
					Request:    r,
				}, nil
			})

			got, raw, failed := callNamed(t, reg, tc.tool, tc.args)
			if !failed || got["reason"] != "API_ERROR" || got["status"] == "confirmation_required" || got["status"] == "deleted" || got["status"] == "already_deleted" || reads != 2 || deletes != 0 {
				t.Fatalf("%s: failed=%v reason=%v status=%v reads=%d deletes=%d (%s)",
					tc.name, failed, got["reason"], got["status"], reads, deletes, raw)
			}
		})
	}
}

// These fixtures serve one row per page. Each retry must restart at zero.
func interfaceGuardPage(t *testing.T, r *http.Request, pages []string, read int) string {
	t.Helper()
	page := (read - 1) % len(pages)
	offset := r.URL.Query().Get("offset")
	if offset == "" {
		offset = "0"
	}
	if offset != fmt.Sprint(page) {
		t.Errorf("interface read %d: offset = %q, want %d", read, offset, page)
	}
	return pages[page]
}

// Security group mutations that read GET /api/v1/interfaces for blast-radius
// checks (open_ports, sg_rule_create, sg_rule_delete) must fail closed with
// API_ERROR and zero POST/DELETE requests when the interface list omits total
// or breaks pagination, and must paginate completely when valid.
func TestInterfacesList_IncompleteBlocksSGWrites(t *testing.T) {
	const (
		sgID   = "22222222-2222-4222-8222-222222222222"
		ruleID = "33333333-3333-4333-8333-333333333333"
		nic1ID = "44444444-4444-4444-8444-444444444441"
		nic2ID = "44444444-4444-4444-8444-444444444442"
		vm1ID  = "55555555-5555-4555-8555-555555555551"
		vm2ID  = "55555555-5555-4555-8555-555555555552"
	)

	nic1 := fmt.Sprintf(`{"id":%q,"name":"nic-1","vm":{"id":%q,"name":"vm-1","state":"running"},"security_groups":[{"id":%q,"name":"qa-sg","state":"created"}]}`, nic1ID, vm1ID, sgID)
	nic2 := fmt.Sprintf(`{"id":%q,"name":"nic-2","vm":{"id":%q,"name":"vm-2","state":"running"},"security_groups":[{"id":%q,"name":"qa-sg","state":"created"}]}`, nic2ID, vm2ID, sgID)

	badScenarios := []struct {
		name      string
		pages     []string
		stat2     int
		wantReads int
	}{
		{
			name:      "empty_missing_total",
			pages:     []string{`{"items":[]}`},
			stat2:     http.StatusOK,
			wantReads: 1,
		},
		{
			name:      "nonempty_missing_total",
			pages:     []string{`{"items":[` + nic1 + `]}`},
			stat2:     http.StatusOK,
			wantReads: 1,
		},
		{
			name: "total_2_stuck_offset_zero",
			pages: []string{
				`{"items":[` + nic1 + `],"total":2,"offset":0}`,
				`{"items":[` + nic1 + `],"total":2,"offset":0}`,
			},
			stat2:     http.StatusOK,
			wantReads: 2,
		},
		{
			name: "total_2_repeated_item_no_progress",
			pages: []string{
				`{"items":[` + nic1 + `],"total":2,"offset":0}`,
				`{"items":[` + nic1 + `],"total":2,"offset":1}`,
			},
			stat2:     http.StatusOK,
			wantReads: 2,
		},
		{
			name: "total_2_empty_second_page",
			pages: []string{
				`{"items":[` + nic1 + `],"total":2,"offset":0}`,
				`{"items":[],"total":2,"offset":1}`,
			},
			stat2:     http.StatusOK,
			wantReads: 3 * 2,
		},
		{
			name:      "drift_then_404_on_restart",
			pages:     []string{`{"items":[],"total":1,"offset":0}`},
			stat2:     http.StatusNotFound,
			wantReads: 2,
		},
		{
			name: "total_2_second_page_404",
			pages: []string{
				`{"items":[` + nic1 + `],"total":2,"offset":0}`,
				`{"message":"not found"}`,
			},
			stat2:     http.StatusNotFound,
			wantReads: 2,
		},
	}

	toolCases := []struct {
		name      string
		tool      string
		args      map[string]any
		rulesBody string
	}{
		{
			name:      "open_ports",
			tool:      "open_ports",
			args:      map[string]any{"security_group": "qa-sg", "ports": []any{float64(80)}, "cidr": "10.1.0.0/16", "confirmed": true},
			rulesBody: `{"items":[],"total":0}`,
		},
		{
			name:      "sg_rule_create",
			tool:      "sg_rule_create",
			args:      map[string]any{"security_group": "qa-sg", "direction": "ingress", "protocol": "tcp", "ports": "80", "cidr": "10.1.0.0/16", "confirmed": true},
			rulesBody: `{"items":[],"total":0}`,
		},
		{
			name:      "sg_rule_delete",
			tool:      "sg_rule_delete",
			args:      map[string]any{"security_group": "qa-sg", "rule_id": ruleID, "confirmed": true},
			rulesBody: fmt.Sprintf(`{"items":[{"id":%q,"direction":"ingress","ether_type":"IPv4","ip_protocol":"tcp","port_range":"80:80","remote_ip_prefix":"10.1.0.0/16","state":"created"}],"total":1}`, ruleID),
		},
	}

	for _, tc := range toolCases {
		for _, sc := range badScenarios {
			t.Run(tc.name+"/"+sc.name, func(t *testing.T) {
				var writes, ifaceReads int
				fake := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
					switch {
					case r.Method != http.MethodGet:
						writes++
						http.Error(w, "unexpected write", http.StatusMethodNotAllowed)
					case r.URL.Path == "/api/v1/security-groups":
						_, _ = io.WriteString(w, fmt.Sprintf(`{"items":[{"id":%q,"name":"qa-sg","project_id":%q}],"total":1}`, sgID, dbaasProject))
					case r.URL.Path == "/api/v1/security-groups/"+sgID+"/rules":
						_, _ = io.WriteString(w, tc.rulesBody)
					case r.URL.Path == "/api/v1/interfaces":
						ifaceReads++
						if ifaceReads >= 2 && sc.stat2 != http.StatusOK {
							w.WriteHeader(sc.stat2)
						}
						_, _ = io.WriteString(w, interfaceGuardPage(t, r, sc.pages, ifaceReads))
					default:
						return false
					}
					return true
				}}
				got, raw, failed := callNamed(t, apiFakeRegistry(t, fake), tc.tool, tc.args)
				if !failed || got["reason"] != "API_ERROR" || writes != 0 || ifaceReads != sc.wantReads {
					t.Fatalf("%s/%s: failed=%v reason=%v writes=%d ifaceReads=%d (want %d) (%s)",
						tc.name, sc.name, failed, got["reason"], writes, ifaceReads, sc.wantReads, raw)
				}
			})
		}

		t.Run(tc.name+"/valid_multipage_total_2", func(t *testing.T) {
			var writes, ifaceReads int
			var deleted bool
			fake := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/api/v1/security-groups/"+sgID+"/rules":
					writes++
					w.WriteHeader(http.StatusCreated)
					_, _ = io.WriteString(w, fmt.Sprintf(`{"id":%q,"direction":"ingress","ether_type":"IPv4","ip_protocol":"tcp","port_range":"80:80","remote_ip_prefix":"10.1.0.0/16","state":"created"}`, ruleID))
				case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/security-groups/"+sgID+"/rules/"+ruleID:
					writes++
					deleted = true
					w.WriteHeader(http.StatusNoContent)
				case r.Method != http.MethodGet:
					writes++
					http.Error(w, "unexpected write", http.StatusMethodNotAllowed)
				case r.URL.Path == "/api/v1/security-groups":
					_, _ = io.WriteString(w, fmt.Sprintf(`{"items":[{"id":%q,"name":"qa-sg","project_id":%q}],"total":1}`, sgID, dbaasProject))
				case r.URL.Path == "/api/v1/security-groups/"+sgID+"/rules":
					if deleted {
						_, _ = io.WriteString(w, `{"items":[],"total":0}`)
					} else {
						_, _ = io.WriteString(w, tc.rulesBody)
					}
				case r.URL.Path == "/api/v1/interfaces":
					ifaceReads++
					switch r.URL.Query().Get("offset") {
					case "", "0":
						_, _ = io.WriteString(w, `{"items":[`+nic1+`],"total":2,"offset":0}`)
					case "1":
						_, _ = io.WriteString(w, `{"items":[`+nic2+`],"total":2,"offset":1}`)
					default:
						http.Error(w, "unexpected offset", http.StatusBadRequest)
					}
				default:
					return false
				}
				return true
			}}
			reg := apiFakeRegistry(t, fake)
			if tc.tool == "open_ports" {
				previewArgs := map[string]any{"security_group": "qa-sg", "ports": []any{float64(80)}, "cidr": "10.1.0.0/16"}
				prev, prevRaw, _ := callNamed(t, reg, tc.tool, previewArgs)
				if prev["status"] != "confirmation_required" || prev["shared"] != true || prev["interfaces"] != float64(2) || writes != 0 || ifaceReads != 2 {
					t.Fatalf("preview: status=%v shared=%v interfaces=%v writes=%d ifaceReads=%d (%s)",
						prev["status"], prev["shared"], prev["interfaces"], writes, ifaceReads, prevRaw)
				}
				ifaceReads = 0
			}
			got, raw, failed := callNamed(t, reg, tc.tool, tc.args)
			if failed || writes != 1 || ifaceReads != 2 {
				t.Fatalf("%s valid multipage: failed=%v writes=%d ifaceReads=%d got=%v (%s)",
					tc.name, failed, writes, ifaceReads, got, raw)
			}
		})
	}
}

// fip_attach must distinguish an omitted/null "interfaces" field on
// GET /api/v1/vms/{id} from an explicit empty array "interfaces": []:
//   - explicit "interfaces": [] -> USAGE, 0 PUT, 0 GET /api/v1/interfaces;
//   - omitted/null "interfaces" -> read complete GET /api/v1/interfaces:
//   - incomplete/corrupt list (or omitted vm ownership) -> API_ERROR, 0 PUT;
//   - complete list with VM's interface -> preview / successful PUT;
//   - complete list with no interface for the VM -> USAGE, 0 PUT.
func TestFipAttach_MissingInterfacesFallback(t *testing.T) {
	const (
		fipID     = "11111111-1111-4111-8111-111111111111"
		vmID      = "22222222-2222-4222-8222-222222222222"
		otherVMID = "22222222-2222-4222-8222-222222222229"
		nic1ID    = "33333333-3333-4333-8333-333333333331"
		nic2ID    = "33333333-3333-4333-8333-333333333332"
		otherNic  = "33333333-3333-4333-8333-333333333339"
	)

	fipList := fmt.Sprintf(`{"items":[{"id":%q,"name":"web-fip","ip_address":"203.0.113.10","state":"available"}],"total":1}`, fipID)
	vmList := fmt.Sprintf(`{"items":[{"id":%q,"name":"web","state":"running"}],"total":1}`, vmID)
	vmCardOmitted := fmt.Sprintf(`{"id":%q,"name":"web","state":"running"}`, vmID)
	vmCardNull := fmt.Sprintf(`{"id":%q,"name":"web","state":"running","interfaces":null}`, vmID)
	vmCardEmpty := fmt.Sprintf(`{"id":%q,"name":"web","state":"running","interfaces":[]}`, vmID)

	nicSecondary := fmt.Sprintf(`{"id":%q,"name":"nic-sec","ip_address":"10.0.0.2","state":"created","type":"regular","primary":false,"vm":{"id":%q,"name":"web","state":"running"},"security_groups":[]}`, nic1ID, vmID)
	nicPrimary := fmt.Sprintf(`{"id":%q,"name":"nic-pri","ip_address":"10.0.0.3","state":"created","type":"regular","primary":true,"vm":{"id":%q,"name":"web","state":"running"},"security_groups":[]}`, nic2ID, vmID)
	nicOther := fmt.Sprintf(`{"id":%q,"name":"nic-other","ip_address":"10.0.0.9","state":"created","type":"regular","primary":true,"vm":{"id":%q,"name":"db","state":"running"},"security_groups":[]}`, otherNic, otherVMID)
	nicUnknownVM := fmt.Sprintf(`{"id":%q,"name":"nic-unknown","ip_address":"10.0.0.8","state":"created","type":"regular","security_groups":[]}`, otherNic)

	badLists := []struct {
		name      string
		vmCard    string
		pages     []string
		wantReads int
	}{
		{"omitted_missing_total_empty", vmCardOmitted, []string{`{"items":[]}`}, 1},
		{"omitted_missing_total_nonempty", vmCardOmitted, []string{`{"items":[` + nicPrimary + `]}`}, 1},
		{"omitted_total_null", vmCardOmitted, []string{`{"items":[` + nicPrimary + `],"total":null}`}, 1},
		{"omitted_total_zero_with_item", vmCardOmitted, []string{`{"items":[` + nicPrimary + `],"total":0}`}, 3},
		{"omitted_truncated_page2", vmCardOmitted, []string{
			`{"items":[` + nicOther + `],"total":2,"offset":0}`,
			`{"items":[],"total":2,"offset":1}`,
		}, 3 * 2},
		{"omitted_shrinking_total", vmCardOmitted, []string{
			`{"items":[` + nicOther + `],"total":2,"offset":0}`,
			`{"items":[],"total":0,"offset":1}`,
		}, 3 * 2},
		{"omitted_vm_unknown_on_interface", vmCardOmitted, []string{`{"items":[` + nicUnknownVM + `],"total":1}`}, 1},
		{"null_interfaces_missing_total", vmCardNull, []string{`{"items":[]}`}, 1},
	}

	for _, tc := range badLists {
		t.Run(tc.name, func(t *testing.T) {
			var puts, ifaceReads int
			fake := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
				switch {
				case r.Method != http.MethodGet:
					puts++
					http.Error(w, "unexpected write", http.StatusMethodNotAllowed)
				case r.URL.Path == "/api/v1/floating-ips":
					_, _ = io.WriteString(w, fipList)
				case r.URL.Path == "/api/v1/vms":
					_, _ = io.WriteString(w, vmList)
				case r.URL.Path == "/api/v1/vms/"+vmID:
					_, _ = io.WriteString(w, tc.vmCard)
				case r.URL.Path == "/api/v1/interfaces":
					ifaceReads++
					_, _ = io.WriteString(w, interfaceGuardPage(t, r, tc.pages, ifaceReads))
				default:
					return false
				}
				return true
			}}
			got, raw, failed := callNamed(t, apiFakeRegistry(t, fake), "fip_attach", map[string]any{
				"fip": fipID, "vm": vmID, "confirmed": true,
			})
			if !failed || got["reason"] != "API_ERROR" || puts != 0 || ifaceReads != tc.wantReads {
				t.Fatalf("%s: failed=%v reason=%v puts=%d ifaceReads=%d (want %d) (%s)",
					tc.name, failed, got["reason"], puts, ifaceReads, tc.wantReads, raw)
			}
		})
	}

	t.Run("omitted_valid_multipage_attaches_primary", func(t *testing.T) {
		var puts, ifaceReads int
		var putBody map[string]string
		fake := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
			switch {
			case r.Method == http.MethodPut && r.URL.Path == "/api/v1/floating-ips/"+fipID:
				puts++
				_ = json.NewDecoder(r.Body).Decode(&putBody)
				_, _ = io.WriteString(w, fmt.Sprintf(`{"id":%q,"name":"web-fip","ip_address":"203.0.113.10","state":"in_use","vm":{"id":%q},"interface":{"id":%q}}`, fipID, vmID, nic2ID))
			case r.Method != http.MethodGet:
				puts++
				http.Error(w, "unexpected write", http.StatusMethodNotAllowed)
			case r.URL.Path == "/api/v1/floating-ips":
				_, _ = io.WriteString(w, fipList)
			case r.URL.Path == "/api/v1/vms":
				_, _ = io.WriteString(w, vmList)
			case r.URL.Path == "/api/v1/vms/"+vmID:
				_, _ = io.WriteString(w, vmCardOmitted)
			case r.URL.Path == "/api/v1/interfaces":
				ifaceReads++
				switch r.URL.Query().Get("offset") {
				case "", "0":
					_, _ = io.WriteString(w, `{"items":[`+nicSecondary+`],"total":2,"offset":0}`)
				case "1":
					_, _ = io.WriteString(w, `{"items":[`+nicPrimary+`],"total":2,"offset":1}`)
				default:
					http.Error(w, "unexpected offset", http.StatusBadRequest)
				}
			default:
				return false
			}
			return true
		}}
		reg := apiFakeRegistry(t, fake)

		prev, prevRaw, _ := callNamed(t, reg, "fip_attach", map[string]any{"fip": fipID, "vm": vmID})
		if prev["status"] != "confirmation_required" || puts != 0 || ifaceReads != 2 {
			t.Fatalf("preview: status=%v puts=%d ifaceReads=%d (%s)", prev["status"], puts, ifaceReads, prevRaw)
		}
		if will, _ := prev["will_attach"].(map[string]any); will["interface_id"] != nic2ID {
			t.Fatalf("preview will_attach.interface_id = %v, want %s (%s)", will["interface_id"], nic2ID, prevRaw)
		}

		ifaceReads = 0
		got, raw, failed := callNamed(t, reg, "fip_attach", map[string]any{"fip": fipID, "vm": vmID, "confirmed": true})
		if failed || got["status"] != "attached" || got["interface_id"] != nic2ID || puts != 1 || ifaceReads != 2 || putBody["interface_id"] != nic2ID {
			t.Fatalf("attach: failed=%v status=%v iface=%v puts=%d ifaceReads=%d putBody=%v (%s)",
				failed, got["status"], got["interface_id"], puts, ifaceReads, putBody, raw)
		}
	})

	t.Run("omitted_valid_complete_list_without_vm_interface_is_usage", func(t *testing.T) {
		var puts, ifaceReads int
		fake := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
			switch {
			case r.Method != http.MethodGet:
				puts++
				http.Error(w, "unexpected write", http.StatusMethodNotAllowed)
			case r.URL.Path == "/api/v1/floating-ips":
				_, _ = io.WriteString(w, fipList)
			case r.URL.Path == "/api/v1/vms":
				_, _ = io.WriteString(w, vmList)
			case r.URL.Path == "/api/v1/vms/"+vmID:
				_, _ = io.WriteString(w, vmCardOmitted)
			case r.URL.Path == "/api/v1/interfaces":
				ifaceReads++
				_, _ = io.WriteString(w, `{"items":[`+nicOther+`],"total":1}`)
			default:
				return false
			}
			return true
		}}
		got, raw, failed := callNamed(t, apiFakeRegistry(t, fake), "fip_attach", map[string]any{
			"fip": fipID, "vm": vmID, "confirmed": true,
		})
		if !failed || got["reason"] != "USAGE" || puts != 0 || ifaceReads != 1 {
			t.Fatalf("complete list without VM iface: failed=%v reason=%v puts=%d ifaceReads=%d (%s)",
				failed, got["reason"], puts, ifaceReads, raw)
		}
	})

	t.Run("explicit_empty_interfaces_is_usage_without_list_call", func(t *testing.T) {
		var puts, ifaceReads int
		fake := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
			switch {
			case r.Method != http.MethodGet:
				puts++
				http.Error(w, "unexpected write", http.StatusMethodNotAllowed)
			case r.URL.Path == "/api/v1/floating-ips":
				_, _ = io.WriteString(w, fipList)
			case r.URL.Path == "/api/v1/vms":
				_, _ = io.WriteString(w, vmList)
			case r.URL.Path == "/api/v1/vms/"+vmID:
				_, _ = io.WriteString(w, vmCardEmpty)
			case r.URL.Path == "/api/v1/interfaces":
				ifaceReads++
				_, _ = io.WriteString(w, `{"items":[`+nicPrimary+`],"total":1}`)
			default:
				return false
			}
			return true
		}}
		got, raw, failed := callNamed(t, apiFakeRegistry(t, fake), "fip_attach", map[string]any{
			"fip": fipID, "vm": vmID, "confirmed": true,
		})
		if !failed || got["reason"] != "USAGE" || puts != 0 || ifaceReads != 0 {
			t.Fatalf("explicit empty interfaces: failed=%v reason=%v puts=%d ifaceReads=%d (%s)",
				failed, got["reason"], puts, ifaceReads, raw)
		}
	})
}

// fip_attach must validate every entry in the VM card's explicit interfaces
// array before choosing an interface: an empty or whitespace-only ID on a
// primary (or any other) interface must fail closed with API_ERROR and 0 PUTs
// in both preview and confirmed calls, never falling back to a secondary NIC.
func TestFipAttach_RejectsInterfaceWithoutID(t *testing.T) {
	const (
		fipID  = "11111111-1111-4111-8111-111111111111"
		vmID   = "22222222-2222-4222-8222-222222222222"
		nicSec = "33333333-3333-4333-8333-333333333331"
		nicPri = "33333333-3333-4333-8333-333333333332"
	)

	fipList := fmt.Sprintf(`{"items":[{"id":%q,"name":"qa-fip","ip_address":"203.0.113.10","state":"available"}],"total":1}`, fipID)
	vmList := fmt.Sprintf(`{"items":[{"id":%q,"name":"web","state":"running"}],"total":1}`, vmID)

	validSec := fmt.Sprintf(`{"id":%q,"name":"nic-sec","ip_address":"10.0.0.2","primary":false}`, nicSec)
	validPri := fmt.Sprintf(`{"id":%q,"name":"nic-pri","ip_address":"10.0.0.3","primary":true}`, nicPri)
	emptyPri := `{"id":"","name":"nic-pri","ip_address":"10.0.0.3","primary":true}`
	spacePri := `{"id":"  \t ","name":"nic-pri","ip_address":"10.0.0.3","primary":true}`
	omittedPri := `{"name":"nic-pri","ip_address":"10.0.0.3","primary":true}`
	spaceSec := `{"id":"   ","name":"nic-sec","ip_address":"10.0.0.2","primary":false}`

	cases := []struct {
		name   string
		ifaces string
	}{
		{"primary_empty_then_valid_secondary", emptyPri + "," + validSec},
		{"valid_secondary_then_primary_empty", validSec + "," + emptyPri},
		{"primary_whitespace_then_valid_secondary", spacePri + "," + validSec},
		{"valid_secondary_then_primary_whitespace", validSec + "," + spacePri},
		{"primary_omitted_id_then_valid_secondary", omittedPri + "," + validSec},
		{"valid_primary_then_secondary_whitespace", validPri + "," + spaceSec},
	}

	for _, tc := range cases {
		for _, confirmed := range []bool{false, true} {
			mode := "preview"
			if confirmed {
				mode = "confirmed"
			}
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				var puts, ifaceReads int
				vmCard := fmt.Sprintf(`{"id":%q,"name":"web","state":"running","interfaces":[%s]}`, vmID, tc.ifaces)
				fake := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
					switch {
					case r.Method != http.MethodGet:
						puts++
						http.Error(w, "unexpected write", http.StatusMethodNotAllowed)
					case r.URL.Path == "/api/v1/floating-ips":
						_, _ = io.WriteString(w, fipList)
					case r.URL.Path == "/api/v1/vms":
						_, _ = io.WriteString(w, vmList)
					case r.URL.Path == "/api/v1/vms/"+vmID:
						_, _ = io.WriteString(w, vmCard)
					case r.URL.Path == "/api/v1/interfaces":
						ifaceReads++
						_, _ = io.WriteString(w, `{"items":[],"total":0}`)
					default:
						return false
					}
					return true
				}}
				args := map[string]any{"fip": fipID, "vm": vmID}
				if confirmed {
					args["confirmed"] = true
				}
				got, raw, failed := callNamed(t, apiFakeRegistry(t, fake), "fip_attach", args)
				if !failed || got["reason"] != "API_ERROR" || puts != 0 || ifaceReads != 0 {
					t.Fatalf("%s (%s): failed=%v reason=%v puts=%d ifaceReads=%d (%s)",
						tc.name, mode, failed, got["reason"], puts, ifaceReads, raw)
				}
			})
		}
	}
}
