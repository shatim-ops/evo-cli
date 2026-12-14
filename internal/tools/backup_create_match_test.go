// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

func newBackupMatchRegistry(t *testing.T, rt http.RoundTripper, root string) *Registry {
	t.Helper()
	cloud := provision.NewCloudRuAdapter(&http.Client{Transport: rt}, "")
	cloud.SetToken("fixture-test-token")
	old := httpretry.DefaultBase
	httpretry.DefaultBase = rt
	t.Cleanup(func() { httpretry.DefaultBase = old })
	r := New(func(map[string]any) (*engine.Engine, error) {
		return &engine.Engine{
			Config:   config.Config{ProjectID: raProject, KeyID: "k", Secret: "s"},
			Auth:     staticToken{},
			Cloud:    cloud,
			Printer:  output.NewWithWriter(ioDiscard{}, output.ModeText, false),
			StateDir: root,
		}, nil
	})
	r.SetStateDir(root)
	return r
}

func TestBackupCreate_IncompleteSourceRejectedPreCreateAndAfter408(t *testing.T) {
	const diskUUIDUpper = "11111111-2222-4333-8444-5555555555AA"
	const diskUUIDLower = "11111111-2222-4333-8444-5555555555aa"
	const bkID = "22222222-2222-4333-8444-5555555555bb"

	cases := []struct {
		name      string
		itemJSON  string
		doctorRow map[string]any
	}{
		{
			name:     "missing resource_type",
			itemJSON: `{"id":"` + bkID + `","name":"mycopy","state":"created","resource":{"resource_id":"` + diskUUIDLower + `"}}`,
			doctorRow: map[string]any{
				"id": bkID, "name": "mycopy", "state": "created", "resource_id": diskUUIDLower,
			},
		},
		{
			name:     "empty resource_type",
			itemJSON: `{"id":"` + bkID + `","name":"mycopy","state":"created","resource":{"resource_id":"` + diskUUIDLower + `","resource_type":""}}`,
			doctorRow: map[string]any{
				"id": bkID, "name": "mycopy", "state": "created", "resource_id": diskUUIDLower, "resource_type": "",
			},
		},
		{
			name:     "null resource_type",
			itemJSON: `{"id":"` + bkID + `","name":"mycopy","state":"created","resource":{"resource_id":"` + diskUUIDLower + `","resource_type":null}}`,
			doctorRow: map[string]any{
				"id": bkID, "name": "mycopy", "state": "created", "resource_id": diskUUIDLower, "resource_type": nil,
			},
		},
		{
			name:     "whitespace resource_type",
			itemJSON: `{"id":"` + bkID + `","name":"mycopy","state":"created","resource":{"resource_id":"` + diskUUIDLower + `","resource_type":"   "}}`,
			doctorRow: map[string]any{
				"id": bkID, "name": "mycopy", "state": "created", "resource_id": diskUUIDLower, "resource_type": "   ",
			},
		},
		{
			name:     "unknown resource_type",
			itemJSON: `{"id":"` + bkID + `","name":"mycopy","state":"created","resource":{"resource_id":"` + diskUUIDLower + `","resource_type":"unknown"}}`,
			doctorRow: map[string]any{
				"id": bkID, "name": "mycopy", "state": "created", "resource_id": diskUUIDLower, "resource_type": "unknown",
			},
		},
		{
			name:     "missing resource_id",
			itemJSON: `{"id":"` + bkID + `","name":"mycopy","state":"created","resource":{"resource_type":"disk"}}`,
			doctorRow: map[string]any{
				"id": bkID, "name": "mycopy", "state": "created", "resource_type": "disk",
			},
		},
		{
			name:     "null resource object",
			itemJSON: `{"id":"` + bkID + `","name":"mycopy","state":"created","resource":null}`,
			doctorRow: map[string]any{
				"id": bkID, "name": "mycopy", "state": "created",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name+"/pre_create", func(t *testing.T) {
			for _, confirmed := range []bool{false, true} {
				root := t.TempDir()
				var posts atomic.Int32
				rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
					rec := httptest.NewRecorder()
					rec.Header().Set("Content-Type", "application/json")
					switch {
					case req.Method == http.MethodGet && strings.HasPrefix(req.URL.Path, "/api/v1/disks/"):
						_, _ = rec.WriteString(`{"id":"` + diskUUIDLower + `","name":"data","size":10,"state":"available","project_id":"` + raProject + `","availability_zone":{"name":"ru.AZ-1"}}`)
					case req.Method == http.MethodGet && req.URL.Path == "/api/v1/backups":
						_, _ = rec.WriteString(`{"items":[` + tc.itemJSON + `],"total":1}`)
					case req.Method == http.MethodPost && req.URL.Path == "/api/v1/backups":
						posts.Add(1)
						rec.WriteHeader(http.StatusCreated)
						_, _ = rec.WriteString(`{"id":"unexpected","name":"mycopy","state":"created"}`)
					default:
						rec.WriteHeader(http.StatusNotFound)
					}
					return rec.Result(), nil
				})
				r := newBackupMatchRegistry(t, rt, root)
				m, text, isErr := callNamed(t, r, "backup_create", map[string]any{
					"disk_id":   diskUUIDUpper,
					"name":      "mycopy",
					"confirmed": confirmed,
					"wait":      false,
				})
				if !isErr || m["reason"] != clierrors.CodeAPIError {
					t.Fatalf("confirmed=%v: want API_ERROR, got isErr=%v text=%s", confirmed, isErr, text)
				}
				if m["status"] == "confirmation_required" || m["status"] == "already_exists" || m["will_create"] != nil {
					t.Errorf("confirmed=%v: must not return preview or already_exists: %s", confirmed, text)
				}
				if n := posts.Load(); n != 0 {
					t.Errorf("confirmed=%v: POST count = %d, want 0", confirmed, n)
				}
			}

			// Consistent with doctor: record stays open on incomplete source details.
			docReg, docRoot := historyRegistry(t, false)
			dir := intent.Dir(docRoot)
			if _, err := intent.Open(dir, intent.Intent{
				Tool: "backup_create", Name: "mycopy", Target: "disk_id=" + diskUUIDUpper,
			}); err != nil {
				t.Fatal(err)
			}
			bJSON, err := json.Marshal(map[string]any{"backups": []any{tc.doctorRow}})
			if err != nil {
				t.Fatal(err)
			}
			_ = doctorCheckWithList(t, docReg, "backup_list", string(bJSON))
			if pending := intent.Pending(dir); len(pending) != 1 {
				t.Errorf("doctor pending intents = %d, want 1", len(pending))
			}
		})

		t.Run(tc.name+"/post_408_repeat_zero_extra_posts", func(t *testing.T) {
			root := t.TempDir()
			var posts atomic.Int32
			var listCalls atomic.Int32
			rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				rec := httptest.NewRecorder()
				rec.Header().Set("Content-Type", "application/json")
				switch {
				case req.Method == http.MethodGet && strings.HasPrefix(req.URL.Path, "/api/v1/disks/"):
					_, _ = rec.WriteString(`{"id":"` + diskUUIDLower + `","name":"data","size":10,"state":"available","project_id":"` + raProject + `","availability_zone":{"name":"ru.AZ-1"}}`)
				case req.Method == http.MethodGet && req.URL.Path == "/api/v1/backups":
					if listCalls.Add(1) == 1 {
						_, _ = rec.WriteString(`{"items":[],"total":0}`)
					} else {
						_, _ = rec.WriteString(`{"items":[` + tc.itemJSON + `],"total":1}`)
					}
				case req.Method == http.MethodPost && req.URL.Path == "/api/v1/backups":
					posts.Add(1)
					rec.WriteHeader(http.StatusRequestTimeout)
					_, _ = rec.WriteString(`{"message":"request timeout"}`)
				default:
					rec.WriteHeader(http.StatusNotFound)
				}
				return rec.Result(), nil
			})
			r := newBackupMatchRegistry(t, rt, root)

			// 1. Initial confirmed create hits HTTP 408; post-408 list has incomplete source.
			_, text1, isErr1 := callNamed(t, r, "backup_create", map[string]any{
				"disk_id":   diskUUIDUpper,
				"name":      "mycopy",
				"confirmed": true,
				"wait":      false,
			})
			if !isErr1 {
				t.Fatalf("initial 408 call: expected error, got %s", text1)
			}
			if n := posts.Load(); n != 1 {
				t.Fatalf("initial 408 call: POST count = %d, want 1", n)
			}
			if pending := intent.Pending(intent.Dir(root)); len(pending) != 1 {
				t.Fatalf("initial 408 call: pending intents = %d, want 1", len(pending))
			}

			// 2. Preview repeat must fail with API_ERROR, keep intent open, and send 0 new POSTs.
			m2, text2, isErr2 := callNamed(t, r, "backup_create", map[string]any{
				"disk_id": diskUUIDUpper,
				"name":    "mycopy",
			})
			if !isErr2 || m2["reason"] != clierrors.CodeAPIError || m2["status"] == "confirmation_required" {
				t.Fatalf("preview repeat after 408: want API_ERROR, got isErr=%v text=%s", isErr2, text2)
			}
			if n := posts.Load(); n != 1 {
				t.Fatalf("preview repeat after 408: POST count = %d, want 1", n)
			}
			if pending := intent.Pending(intent.Dir(root)); len(pending) != 1 {
				t.Fatalf("preview repeat after 408: pending intents = %d, want 1", len(pending))
			}

			// 3. First confirmed repeat after 408 must return interrupted
			// confirmation_required without will_create, retire the asked intent,
			// and send 0 new POSTs.
			m3, text3, isErr3 := callNamed(t, r, "backup_create", map[string]any{
				"disk_id":   diskUUIDUpper,
				"name":      "mycopy",
				"confirmed": true,
				"wait":      false,
			})
			if !isErr3 || m3["status"] != "confirmation_required" || m3["interrupted"] == nil || m3["will_create"] != nil {
				t.Fatalf("first confirmed repeat after 408: want interrupted confirmation_required without will_create, got isErr=%v text=%s", isErr3, text3)
			}
			if pending := intent.Pending(intent.Dir(root)); len(pending) != 0 {
				t.Fatalf("first confirmed repeat after 408: pending intents = %d, want 0 after interrupted question", len(pending))
			}
			if n := posts.Load(); n != 1 {
				t.Fatalf("first confirmed repeat after 408: POST count = %d, want 1", n)
			}

			// 4. Subsequent confirmed repeat must still fail with API_ERROR, leave 0 pending intents, and send 0 new POSTs.
			m4, text4, isErr4 := callNamed(t, r, "backup_create", map[string]any{
				"disk_id":   diskUUIDUpper,
				"name":      "mycopy",
				"confirmed": true,
				"wait":      false,
			})
			if !isErr4 || m4["reason"] != clierrors.CodeAPIError || m4["status"] == "confirmation_required" || m4["status"] == "already_exists" {
				t.Fatalf("second confirmed repeat after 408: want API_ERROR, got isErr=%v text=%s", isErr4, text4)
			}
			if pending := intent.Pending(intent.Dir(root)); len(pending) != 0 {
				t.Fatalf("second confirmed repeat after 408: pending intents = %d, want 0", len(pending))
			}
			if n := posts.Load(); n != 1 {
				t.Fatalf("second confirmed repeat after 408: POST count = %d, want 1", n)
			}
		})
	}
}

func TestBackupCreate_BlankIDAndAmbiguityOrderIndependentAndConsistentWithDoctor(t *testing.T) {
	const diskUUIDUpper = "AAAAAAAA-BBBB-4CCC-8DDD-EEEEEEEEEEEE"
	const diskUUIDLower = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	const validID1 = "11111111-1111-4111-8111-111111111111"
	const validID2 = "22222222-2222-4222-8222-222222222222"

	// Direct guard on backupOfTheName itself.
	for _, invalid := range []string{"", " ", "\t\n ", "not-uuid"} {
		text, isErr := backupOfTheName(map[string]any{"id": invalid, "name": "mycopy", "status": "created"})
		var m map[string]any
		if err := json.Unmarshal([]byte(text), &m); err != nil {
			t.Fatalf("backupOfTheName(%q): invalid JSON %v: %s", invalid, err, text)
		}
		if !isErr || m["reason"] != clierrors.CodeAPIError || m["status"] == "already_exists" {
			t.Errorf("backupOfTheName(%q): want API_ERROR not already_exists, got isErr=%v text=%s", invalid, isErr, text)
		}
	}

	// Single row with blank or non-UUID ID must fail with API_ERROR (not already_exists).
	for _, tc := range []struct {
		name string
		id   string
	}{
		{"space_id", " "},
		{"empty_id", ""},
		{"tabs_spaces_id", " \t "},
		{"not_uuid_id", "not-uuid"},
	} {
		t.Run("single_"+tc.name, func(t *testing.T) {
			itemJSON := `{"id":` + jsonString(t, tc.id) + `,"name":"mycopy","state":"created","resource":{"resource_id":"` + diskUUIDLower + `","resource_type":"disk"}}`
			for _, confirmed := range []bool{false, true} {
				root := t.TempDir()
				var posts atomic.Int32
				rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
					rec := httptest.NewRecorder()
					rec.Header().Set("Content-Type", "application/json")
					switch {
					case req.Method == http.MethodGet && strings.HasPrefix(req.URL.Path, "/api/v1/disks/"):
						_, _ = rec.WriteString(`{"id":"` + diskUUIDLower + `","name":"data","size":10,"state":"available","project_id":"` + raProject + `","availability_zone":{"name":"ru.AZ-1"}}`)
					case req.Method == http.MethodGet && req.URL.Path == "/api/v1/backups":
						_, _ = rec.WriteString(`{"items":[` + itemJSON + `],"total":1}`)
					case req.Method == http.MethodPost && req.URL.Path == "/api/v1/backups":
						posts.Add(1)
						rec.WriteHeader(http.StatusCreated)
						_, _ = rec.WriteString(`{"id":"unexpected","name":"mycopy","state":"created"}`)
					default:
						rec.WriteHeader(http.StatusNotFound)
					}
					return rec.Result(), nil
				})
				r := newBackupMatchRegistry(t, rt, root)
				m, text, isErr := callNamed(t, r, "backup_create", map[string]any{
					"disk_id":   diskUUIDUpper,
					"name":      "mycopy",
					"confirmed": confirmed,
					"wait":      false,
				})
				if !isErr || m["reason"] != clierrors.CodeAPIError || m["status"] == "already_exists" {
					t.Fatalf("confirmed=%v: want API_ERROR (not already_exists), got isErr=%v text=%s", confirmed, isErr, text)
				}
				if n := posts.Load(); n != 0 {
					t.Errorf("confirmed=%v: POST count = %d, want 0", confirmed, n)
				}
			}

			// Doctor agrees: intent remains open.
			docReg, docRoot := historyRegistry(t, false)
			dir := intent.Dir(docRoot)
			if _, err := intent.Open(dir, intent.Intent{
				Tool: "backup_create", Name: "mycopy", Target: "disk_id=" + diskUUIDUpper,
			}); err != nil {
				t.Fatal(err)
			}
			bJSON, _ := json.Marshal(map[string]any{"backups": []any{
				map[string]any{"id": tc.id, "name": "mycopy", "state": "created", "resource_id": diskUUIDLower, "resource_type": "disk"},
			}})
			out := doctorCheckWithList(t, docReg, "backup_list", string(bJSON))
			if out.Status != CheckWarn {
				t.Errorf("doctor status = %v, want %v (%+v)", out.Status, CheckWarn, out)
			}
			if pending := intent.Pending(dir); len(pending) != 1 {
				t.Errorf("doctor pending intents = %d, want 1", len(pending))
			}
		})
	}

	// Order-independent pairs: both [rowA, rowB] and [rowB, rowA] must return
	// identical API_ERROR responses, send 0 POSTs, and match doctor behavior.
	type pairCase struct {
		name string
		aAPI string
		bAPI string
		aDoc map[string]any
		bDoc map[string]any
	}
	pairs := []pairCase{
		{
			name: "blank_id_and_valid_uuid",
			aAPI: `{"id":" ","name":"mycopy","state":"created","resource":{"resource_id":"` + diskUUIDLower + `","resource_type":"disk"}}`,
			bAPI: `{"id":"` + validID1 + `","name":"mycopy","state":"created","resource":{"resource_id":"` + diskUUIDLower + `","resource_type":"disk"}}`,
			aDoc: map[string]any{"id": " ", "name": "mycopy", "state": "created", "resource_id": diskUUIDLower, "resource_type": "disk"},
			bDoc: map[string]any{"id": validID1, "name": "mycopy", "state": "created", "resource_id": diskUUIDLower, "resource_type": "disk"},
		},
		{
			name: "exact_and_missing_resource_type",
			aAPI: `{"id":"` + validID1 + `","name":"mycopy","state":"created","resource":{"resource_id":"` + diskUUIDLower + `","resource_type":"disk"}}`,
			bAPI: `{"id":"` + validID2 + `","name":"mycopy","state":"created","resource":{"resource_id":"` + diskUUIDLower + `"}}`,
			aDoc: map[string]any{"id": validID1, "name": "mycopy", "state": "created", "resource_id": diskUUIDLower, "resource_type": "disk"},
			bDoc: map[string]any{"id": validID2, "name": "mycopy", "state": "created", "resource_id": diskUUIDLower},
		},
		{
			name: "exact_and_null_resource_type",
			aAPI: `{"id":"` + validID1 + `","name":"mycopy","state":"created","resource":{"resource_id":"` + diskUUIDLower + `","resource_type":"disk"}}`,
			bAPI: `{"id":"` + validID2 + `","name":"mycopy","state":"created","resource":{"resource_id":"` + diskUUIDLower + `","resource_type":null}}`,
			aDoc: map[string]any{"id": validID1, "name": "mycopy", "state": "created", "resource_id": diskUUIDLower, "resource_type": "disk"},
			bDoc: map[string]any{"id": validID2, "name": "mycopy", "state": "created", "resource_id": diskUUIDLower, "resource_type": nil},
		},
		{
			name: "exact_and_unknown_resource_type",
			aAPI: `{"id":"` + validID1 + `","name":"mycopy","state":"created","resource":{"resource_id":"` + diskUUIDLower + `","resource_type":"disk"}}`,
			bAPI: `{"id":"` + validID2 + `","name":"mycopy","state":"created","resource":{"resource_id":"` + diskUUIDLower + `","resource_type":"unknown"}}`,
			aDoc: map[string]any{"id": validID1, "name": "mycopy", "state": "created", "resource_id": diskUUIDLower, "resource_type": "disk"},
			bDoc: map[string]any{"id": validID2, "name": "mycopy", "state": "created", "resource_id": diskUUIDLower, "resource_type": "unknown"},
		},
		{
			name: "not_uuid_id_and_valid_uuid",
			aAPI: `{"id":"not-uuid","name":"mycopy","state":"created","resource":{"resource_id":"` + diskUUIDLower + `","resource_type":"disk"}}`,
			bAPI: `{"id":"` + validID1 + `","name":"mycopy","state":"created","resource":{"resource_id":"` + diskUUIDLower + `","resource_type":"disk"}}`,
			aDoc: map[string]any{"id": "not-uuid", "name": "mycopy", "state": "created", "resource_id": diskUUIDLower, "resource_type": "disk"},
			bDoc: map[string]any{"id": validID1, "name": "mycopy", "state": "created", "resource_id": diskUUIDLower, "resource_type": "disk"},
		},
		{
			name: "two_valid_exact_matches",
			aAPI: `{"id":"` + validID2 + `","name":"mycopy","state":"created","resource":{"resource_id":"` + diskUUIDLower + `","resource_type":"disk"}}`,
			bAPI: `{"id":"` + validID1 + `","name":"mycopy","state":"created","resource":{"resource_id":"` + diskUUIDLower + `","resource_type":"disk"}}`,
			aDoc: map[string]any{"id": validID2, "name": "mycopy", "state": "created", "resource_id": diskUUIDLower, "resource_type": "disk"},
			bDoc: map[string]any{"id": validID1, "name": "mycopy", "state": "created", "resource_id": diskUUIDLower, "resource_type": "disk"},
		},
	}

	for _, tc := range pairs {
		t.Run("order_"+tc.name, func(t *testing.T) {
			for _, confirmed := range []bool{false, true} {
				var texts [2]string
				for i, order := range [][]string{{tc.aAPI, tc.bAPI}, {tc.bAPI, tc.aAPI}} {
					root := t.TempDir()
					var posts atomic.Int32
					body := `{"items":[` + strings.Join(order, ",") + `],"total":2}`
					rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						switch {
						case req.Method == http.MethodGet && strings.HasPrefix(req.URL.Path, "/api/v1/disks/"):
							_, _ = rec.WriteString(`{"id":"` + diskUUIDLower + `","name":"data","size":10,"state":"available","project_id":"` + raProject + `","availability_zone":{"name":"ru.AZ-1"}}`)
						case req.Method == http.MethodGet && req.URL.Path == "/api/v1/backups":
							_, _ = rec.WriteString(body)
						case req.Method == http.MethodPost && req.URL.Path == "/api/v1/backups":
							posts.Add(1)
							rec.WriteHeader(http.StatusCreated)
							_, _ = rec.WriteString(`{"id":"unexpected","name":"mycopy","state":"created"}`)
						default:
							rec.WriteHeader(http.StatusNotFound)
						}
						return rec.Result(), nil
					})
					r := newBackupMatchRegistry(t, rt, root)
					m, text, isErr := callNamed(t, r, "backup_create", map[string]any{
						"disk_id":   diskUUIDUpper,
						"name":      "mycopy",
						"confirmed": confirmed,
						"wait":      false,
					})
					if !isErr || m["reason"] != clierrors.CodeAPIError || m["status"] == "already_exists" {
						t.Fatalf("confirmed=%v order=%d: want API_ERROR (not already_exists), got isErr=%v text=%s", confirmed, i, isErr, text)
					}
					if n := posts.Load(); n != 0 {
						t.Errorf("confirmed=%v order=%d: POST count = %d, want 0", confirmed, i, n)
					}
					texts[i] = text
				}
				if texts[0] != texts[1] {
					t.Errorf("confirmed=%v: result depends on API row order:\norder0=%s\norder1=%s", confirmed, texts[0], texts[1])
				}
			}

			// Doctor produces identical detail and keeps intent open for both orders.
			var docDetails [2]string
			for i, order := range [][]any{{tc.aDoc, tc.bDoc}, {tc.bDoc, tc.aDoc}} {
				docReg, docRoot := historyRegistry(t, false)
				dir := intent.Dir(docRoot)
				if _, err := intent.Open(dir, intent.Intent{
					Tool: "backup_create", Name: "mycopy", Target: "disk_id=" + diskUUIDUpper,
				}); err != nil {
					t.Fatal(err)
				}
				bJSON, _ := json.Marshal(map[string]any{"backups": order})
				out := doctorCheckWithList(t, docReg, "backup_list", string(bJSON))
				if pending := intent.Pending(dir); len(pending) != 1 {
					t.Errorf("doctor order=%d: pending intents = %d, want 1", i, len(pending))
				}
				docDetails[i] = out.Detail
			}
			if docDetails[0] != docDetails[1] {
				t.Errorf("doctor detail depends on API row order:\norder0=%q\norder1=%q", docDetails[0], docDetails[1])
			}
		})
	}

	// Positive control: unique exact match with case-insensitive UUID and trimmed ID.
	t.Run("unique_exact_match_trims_id", func(t *testing.T) {
		root := t.TempDir()
		var mu sync.Mutex
		var posts int
		rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			switch {
			case req.Method == http.MethodGet && strings.HasPrefix(req.URL.Path, "/api/v1/disks/"):
				_, _ = rec.WriteString(`{"id":"` + diskUUIDLower + `","name":"data","size":10,"state":"available","project_id":"` + raProject + `","availability_zone":{"name":"ru.AZ-1"}}`)
			case req.Method == http.MethodGet && req.URL.Path == "/api/v1/backups":
				_, _ = rec.WriteString(`{"items":[{"id":" ` + validID1 + ` ","name":"mycopy","state":"created","created_at":"2026-11-12T10:00:00Z","resource":{"resource_id":"` + diskUUIDLower + `","resource_type":"disk"}}],"total":1}`)
			case req.Method == http.MethodPost && req.URL.Path == "/api/v1/backups":
				mu.Lock()
				posts++
				mu.Unlock()
				rec.WriteHeader(http.StatusCreated)
			default:
				rec.WriteHeader(http.StatusNotFound)
			}
			return rec.Result(), nil
		})
		r := newBackupMatchRegistry(t, rt, root)
		m, text, isErr := callNamed(t, r, "backup_create", map[string]any{
			"disk_id":   diskUUIDUpper,
			"name":      "mycopy",
			"confirmed": true,
			"wait":      false,
		})
		if isErr || m["status"] != "already_exists" || m["backup_id"] != validID1 {
			t.Fatalf("want already_exists with trimmed backup_id=%q, got isErr=%v text=%s", validID1, isErr, text)
		}
		if posts != 0 {
			t.Errorf("POST count = %d, want 0", posts)
		}
	})
}

// Doctor reconciling a pending backup_create intent must require a complete
// backup_list page (WithCompleteList): missing total, total: null, and
// offset: null must all keep the intent open (CheckWarn), while a subsequent
// complete page with total and a unique exact created UUID backup closes it
// (CheckOK).
func TestDoctor_BackupCreate_RequiresCompleteListPage(t *testing.T) {
	const (
		diskUUID = "11111111-2222-4333-8444-5555555555aa"
		bkUUID   = "22222222-2222-4333-8444-5555555555bb"
	)
	item := `{"id":"` + bkUUID + `","name":"mycopy","state":"created","resource":{"resource_id":"` + diskUUID + `","resource_type":"disk"}}`

	incompletePages := []struct {
		name string
		body string
	}{
		{"missing_total", `{"items":[` + item + `]}`},
		{"null_total", `{"items":[` + item + `],"total":null}`},
		{"null_offset", `{"items":[` + item + `],"total":1,"offset":null}`},
	}

	root := t.TempDir()
	dir := intent.Dir(root)
	if _, err := intent.Open(dir, intent.Intent{
		Tool: "backup_create", Name: "mycopy", Target: "disk_id=" + diskUUID, ProjectID: raProject,
	}); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var replyBody string
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		if req.Method == http.MethodGet && req.URL.Path == "/api/v1/backups" {
			mu.Lock()
			body := replyBody
			mu.Unlock()
			_, _ = rec.WriteString(body)
		} else {
			rec.WriteHeader(http.StatusNotFound)
		}
		return rec.Result(), nil
	})
	r := newBackupMatchRegistry(t, rt, root)
	eng, err := r.newEngine(nil)
	if err != nil {
		t.Fatal(err)
	}

	findPending := func(checks []DoctorCheck) (DoctorCheck, bool) {
		for _, c := range checks {
			if c.Name == "pending operation" {
				return c, true
			}
		}
		return DoctorCheck{}, false
	}

	for _, tc := range incompletePages {
		t.Run(tc.name, func(t *testing.T) {
			mu.Lock()
			replyBody = tc.body
			mu.Unlock()
			checks, _ := r.doctorRecords(t.Context(), root, eng, raProject)
			chk, ok := findPending(checks)
			if !ok || chk.Status != CheckWarn {
				t.Fatalf("%s: want pending operation CheckWarn, got ok=%v check=%+v", tc.name, ok, chk)
			}
			if pending := intent.Pending(dir); len(pending) != 1 {
				t.Fatalf("%s: pending intents = %d, want 1", tc.name, len(pending))
			}
		})
	}

	// Subsequent complete page with total settles and closes the intent.
	mu.Lock()
	replyBody = `{"items":[` + item + `],"total":1}`
	mu.Unlock()
	checks, _ := r.doctorRecords(t.Context(), root, eng, raProject)
	chk, ok := findPending(checks)
	if !ok || chk.Status != CheckOK {
		t.Fatalf("complete page: want pending operation CheckOK, got ok=%v check=%+v", ok, chk)
	}
	if pending := intent.Pending(dir); len(pending) != 0 {
		t.Fatalf("complete page: pending intents = %d, want 0", len(pending))
	}
}

func jsonString(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
