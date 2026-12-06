// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"fmt"
	"net/http"
	"testing"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
)

type privateRecordDeletion struct {
	posts, deletes, publicZoneReads, privateRecordReads int
	visible, byIDOnly, failList                         bool
	readError, deleteError                              int
	listedZone                                          string
}

func (d *privateRecordDeletion) registry(t *testing.T) *Registry {
	t.Helper()
	api := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
		switch req.Method + " " + req.URL.Path {
		case "GET /v1/publicZones":
			d.publicZoneReads++
			http.Error(w, `{"code":7,"message":"permission denied"}`, http.StatusForbidden)
		case "GET /v1/publicRecordsSole/" + dnsPrivRec:
			http.Error(w, `{"code":7,"message":"permission denied"}`, http.StatusForbidden)
		case "GET /v1/privateZones":
			if req.URL.Query().Get("project_id") != dbaasProject {
				t.Fatalf("private zone catalogue outside the expected project: %s", req.URL)
			}
			fmt.Fprintf(w, `{"zones":[{"id":%q,"domain":"east.example."}]}`, firstNonEmptyStr(d.listedZone, dnsPrivZone))
		case "GET /v1/privateRecordsSole":
			if req.URL.Query().Get("private_zone_id") != dnsPrivZone {
				t.Fatalf("unexpected zone: %s", req.URL)
			}
			if d.failList {
				http.Error(w, `{"message":"list forbidden"}`, http.StatusForbidden)
			} else if d.visible {
				fmt.Fprintf(w, `{"records":[{"id":%q,"name":"www","type":"a"}]}`, dnsPrivRec)
			} else {
				fmt.Fprint(w, `{"records":[]}`)
			}
		case "GET /v1/privateRecordsSole/" + dnsPrivRec:
			d.privateRecordReads++
			if d.readError == http.StatusBadRequest {
				http.Error(w, `{"code":9,"message":"failed precondition: record not found"}`, d.readError)
				break
			}
			if d.readError == http.StatusForbidden {
				http.Error(w, http.StatusText(d.readError), d.readError)
				break
			}
			if !d.visible && !d.byIDOnly {
				http.Error(w, `{"code":5,"message":"record not found"}`, http.StatusNotFound)
				break
			}
			fmt.Fprintf(w, `{"id":%q,"privateZoneId":%q,"name":"www.east.example.","type":"A"}`, dnsPrivRec, dnsPrivZone)
		case "POST /v1/privateRecordsSole":
			if d.visible {
				t.Fatal("duplicate create of a live record")
			}
			d.posts++
			d.visible = true
			fmt.Fprintf(w, `{"id":%q}`, receiptOperationID)
		case "DELETE /v1/privateRecordsSole/" + dnsPrivRec:
			if !d.visible {
				t.Fatal("delete of an absent record")
			}
			d.deletes++
			d.visible = false
			if d.deleteError != 0 {
				http.Error(w, `{"message":"response lost"}`, d.deleteError)
				break
			}
			fmt.Fprintf(w, `{"id":%q}`, resOther)
		case "GET /v1/operations/" + resOther:
			fmt.Fprintf(w, `{"id":%q,"resourceId":%q,"done":true}`, resOther, dnsPrivRec)
		default:
			t.Fatalf("unexpected %s %s", req.Method, req.URL)
		}
		return true
	}}
	return apiFakeRegistry(t, api)
}

func privateRecordCreate() map[string]any {
	return map[string]any{"zone_id": dnsPrivZone, "type": "private", "name": "www", "record_type": "a", "value": "192.0.2.1", "confirmed": true}
}

func TestPrivateRecordDeletionWithoutTypeReleasesCreation(t *testing.T) {
	for _, bound := range []bool{false, true} {
		t.Run(fmt.Sprintf("project_bound_%t", bound), func(t *testing.T) {
			faultToolsIsolate(t)
			d := &privateRecordDeletion{}
			r := d.registry(t)
			wantReads := 1
			if bound {
				r.SetProjectPolicy(projectscope.New([]string{dbaasProject}))
				wantReads++ // authorization reads its own copy of the record
			}
			create := privateRecordCreate()
			if m, text, failed := callNamed(t, r, "dns_record_create", create); failed || m["operation_id"] != receiptOperationID || d.posts != 1 || madeFiles(t, r) != 1 {
				t.Fatalf("first create posts=%d receipts=%d: %s", d.posts, madeFiles(t, r), text)
			}
			del := map[string]any{"record_id": dnsPrivRec, "confirmed": true}
			if m, text, failed := callNamed(t, r, "dns_record_delete", del); failed || m["status"] != "deleted" || d.deletes != 1 || d.visible || madeFiles(t, r) != 0 {
				t.Fatalf("delete requests=%d visible=%v receipts=%d: %s", d.deletes, d.visible, madeFiles(t, r), text)
			}
			if d.publicZoneReads != 0 || d.privateRecordReads != wantReads {
				t.Fatalf("public zone catalog reads=%d, private record reads=%d, want 0 and %d", d.publicZoneReads, d.privateRecordReads, wantReads)
			}
			if m, text, failed := callNamed(t, r, "dns_record_create", create); failed || m["operation_id"] != receiptOperationID || d.posts != 2 || !d.visible {
				t.Fatalf("second create posts=%d visible=%v: %s", d.posts, d.visible, text)
			}
		})
	}
}

func TestLostPrivateRecordDeletionRequiresReadableAbsence(t *testing.T) {
	for _, absentStatus := range []int{http.StatusNotFound, http.StatusBadRequest} {
		t.Run(http.StatusText(absentStatus), func(t *testing.T) {
			faultToolsIsolate(t)
			d := &privateRecordDeletion{deleteError: http.StatusGatewayTimeout}
			r := d.registry(t)
			root, _ := r.stateDir()
			create := privateRecordCreate()
			del := map[string]any{"record_id": dnsPrivRec, "confirmed": true}
			if _, text, failed := callNamed(t, r, "dns_record_create", create); failed || d.posts != 1 {
				t.Fatal(text, d.posts)
			}
			if _, text, failed := callNamed(t, r, "dns_record_delete", del); !failed || d.deletes != 1 || d.visible || madeFiles(t, r) != 1 {
				t.Fatalf("lost DELETE, visible=%v receipts=%d: %s", d.visible, madeFiles(t, r), text)
			}
			r = d.registry(t)
			r.SetStateDir(root)
			for _, step := range []struct {
				name         string
				readError    int
				listedZone   string
				failList     bool
				wantReceipts int
			}{
				{"record forbidden", http.StatusForbidden, dnsPrivZone, false, 1},
				{"private zone missing", absentStatus, zoneOther, false, 1},
				{"record absent but list incomplete", absentStatus, dnsPrivZone, true, 1},
				{"record absent with complete list", absentStatus, dnsPrivZone, false, 0},
			} {
				d.readError, d.listedZone, d.failList = step.readError, step.listedZone, step.failList
				m, text, failed := callNamed(t, r, "dns_record_delete", del)
				if d.deletes != 1 || madeFiles(t, r) != step.wantReceipts || step.wantReceipts == 0 && (failed || m["status"] != "already_deleted") {
					t.Fatalf("%s: deletes=%d receipts=%d: %s", step.name, d.deletes, madeFiles(t, r), text)
				}
			}
			if m, text, failed := callNamed(t, r, "dns_record_create", create); failed || m["status"] != "creating" || d.posts != 2 {
				t.Fatalf("recreate posts=%d: %s", d.posts, text)
			}
		})
	}
}

func TestBoundRecordCreateAfterLostDelete(t *testing.T) {
	for _, scenario := range []string{"direct_create", "retry_delete_then_create", "require_readable_absence"} {
		t.Run(scenario, func(t *testing.T) {
			faultToolsIsolate(t)
			d := &privateRecordDeletion{deleteError: http.StatusServiceUnavailable}
			r := d.registry(t)
			root, _ := r.stateDir()
			r.SetProjectPolicy(projectscope.New([]string{dbaasProject}))
			create := privateRecordCreate()
			del := map[string]any{"record_id": dnsPrivRec, "confirmed": true}
			if _, text, failed := callNamed(t, r, "dns_record_create", create); failed || d.posts != 1 {
				t.Fatal(text, d.posts)
			}
			if _, text, failed := callNamed(t, r, "dns_record_delete", del); !failed || d.deletes != 1 || d.visible || madeFiles(t, r) != 1 {
				t.Fatalf("lost DELETE, visible=%t receipts=%d: %s", d.visible, madeFiles(t, r), text)
			}
			r = d.registry(t)
			r.SetStateDir(root)
			r.SetProjectPolicy(projectscope.New([]string{dbaasProject}))
			switch scenario {
			case "retry_delete_then_create":
				m, text, failed := callNamed(t, r, "dns_record_delete", del)
				if !failed || m["reason"] != clierrors.CodeNotFound || d.deletes != 1 {
					t.Fatalf("bound DELETE on an absent record: deletes=%d: %s", d.deletes, text)
				}
			case "require_readable_absence":
				for _, step := range []struct {
					name       string
					byIDOnly   bool
					readError  int
					listedZone string
					failList   bool
				}{
					{"still readable by ID", true, 0, dnsPrivZone, false},
					{"record unreadable", false, http.StatusForbidden, dnsPrivZone, false},
					{"zone absent", false, 0, zoneOther, false},
					{"incomplete list", false, 0, dnsPrivZone, true},
				} {
					d.byIDOnly, d.readError, d.listedZone, d.failList = step.byIDOnly, step.readError, step.listedZone, step.failList
					_, text, _ := callNamed(t, r, "dns_record_create", create)
					if d.posts != 1 || madeFiles(t, r) != 1 {
						t.Fatalf("%s: posts=%d receipts=%d: %s", step.name, d.posts, madeFiles(t, r), text)
					}
				}
				d.failList = false
			}
			if m, text, failed := callNamed(t, r, "dns_record_create", create); failed || m["status"] != "creating" || d.posts != 2 || d.deletes != 1 {
				t.Fatalf("recreate: posts=%d deletes=%d: %s", d.posts, d.deletes, text)
			}
		})
	}
}
