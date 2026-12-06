// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
)

func TestCompletedCreateUsesResourceIDFromItsSignedReceipt(t *testing.T) {
	for _, tc := range []struct {
		name, operationResource string
		wantReceipts, wantPosts int
	}{
		{"omitted", "", 0, 2},
		{"conflicting", resForeign, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			faultToolsIsolate(t)
			posts := 0
			api := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
				switch req.URL.Path {
				case "/v1/publicZones":
					fmt.Fprintf(w, `{"zones":[{"id":%q,"domain":"east.example."}]}`, receiptZone)
				case "/v1/privateZones":
					fmt.Fprint(w, `{"zones":[]}`)
				case "/v1/publicRecordsSole":
					if req.Method == http.MethodPost {
						posts++
						fmt.Fprintf(w, `{"id":%q,"resourceId":%q}`, receiptOperationID, resMine)
					} else {
						fmt.Fprint(w, `{"records":[]}`)
					}
				case "/v1/operations/" + receiptOperationID:
					if tc.operationResource == "" {
						fmt.Fprintf(w, `{"id":%q,"done":true}`, receiptOperationID)
					} else {
						fmt.Fprintf(w, `{"id":%q,"done":true,"resourceId":%q}`, receiptOperationID, tc.operationResource)
					}
				case "/v1/publicRecordsSole/" + resMine, "/v1/publicRecordsSole/" + resForeign, "/v1/privateRecordsSole/" + resForeign:
					if req.Method != http.MethodGet {
						t.Fatalf("unexpected %s after the record disappeared", req.Method)
					}
					http.Error(w, `{"code":5,"message":"record not found"}`, http.StatusNotFound)
				default:
					t.Fatalf("unexpected %s %s", req.Method, req.URL)
				}
				return true
			}}
			r := apiFakeRegistry(t, api)
			root, _ := r.stateDir()
			create := map[string]any{"zone_id": receiptZone, "type": "public", "name": "www", "record_type": "a", "value": "192.0.2.1", "confirmed": true}
			if m, text, failed := callNamed(t, r, "dns_record_create", create); failed || m["record_id"] != resMine || posts != 1 {
				t.Fatal(text, posts)
			}
			if m, text, failed := callNamed(t, r, "dns_operation", map[string]any{"operation_id": receiptOperationID}); failed || m["done"] != true {
				t.Fatal(text)
			}
			now := clock.Now().Add(2 * madeListGrace)
			oldClock := clock.Now
			clock.Now = func() time.Time { return now }
			t.Cleanup(func() { clock.Now = oldClock })
			r = apiFakeRegistry(t, api)
			r.SetStateDir(root)
			del := map[string]any{"record_id": resMine, "type": "public", "confirmed": true}
			if m, text, failed := callNamed(t, r, "dns_record_delete", del); failed || m["status"] != "already_deleted" || madeFiles(t, r) != tc.wantReceipts {
				t.Fatalf("receipts=%d, want %d: %s", madeFiles(t, r), tc.wantReceipts, text)
			}
			m, text, failed := callNamed(t, r, "dns_record_create", create)
			if posts != tc.wantPosts || (tc.wantReceipts == 0 && (failed || m["record_id"] != resMine)) {
				t.Fatalf("posts=%d, want %d: %s", posts, tc.wantPosts, text)
			}
			if tc.wantReceipts != 0 && (m["status"] != "confirmation_required" || m["existing_id"] != nil || m["record_id"] != nil) {
				t.Fatalf("conflicting completion identified a resource or bypassed fresh consent: %s", text)
			}
		})
	}
}
