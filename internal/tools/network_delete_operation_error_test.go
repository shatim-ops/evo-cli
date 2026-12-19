// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/intent"
)

func TestNetworkDeleteRejectsAnOperationAlreadyInError(t *testing.T) {
	record := map[string]any{"zone_id": receiptZone, "type": "public", "name": "www", "record_type": "A", "value": "192.0.2.1"}
	for _, tc := range []struct {
		name                   string
		create, remove         string
		createArgs, deleteArgs map[string]any
		poll, unreadable       bool
	}{
		{"DNS refused on DELETE", "dns_record_create", "dns_record_delete", record,
			map[string]any{"record_id": resMine, "type": "public", "wait": false}, false, false},
		{"DNS refused in the wait", "dns_record_create", "dns_record_delete", record,
			map[string]any{"record_id": resMine, "type": "public"}, true, false},
		{"DNS operation unreadable", "dns_record_create", "dns_record_delete", record,
			map[string]any{"record_id": resMine, "type": "public"}, true, true},
		{"VPC route refused on DELETE", "vpc_route_create", "vpc_route_delete",
			map[string]any{"vpc_id": faultVPC, "subnet": "192.0.2.0/24", "next_hop_vip_id": resOther},
			map[string]any{"vpc_id": faultVPC, "route_id": resMine}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			faultToolsIsolate(t)
			visible := false
			posts, deletes := 0, 0
			r := apiFakeRegistry(t, &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
				switch req.Method {
				case http.MethodPost:
					posts++
					visible = true
					fmt.Fprintf(w, `{"id":%q,"resourceId":%q}`, receiptOperationID, resMine)
				case http.MethodDelete:
					deletes++
					if tc.poll {
						fmt.Fprintf(w, `{"id":%q,"done":false}`, resOther)
					} else {
						fmt.Fprintf(w, `{"id":%q,"done":true,"error":{"code":9,"message":"deletion refused"}}`, resOther)
					}
				case http.MethodGet:
					switch req.URL.Path {
					case "/v1/operations/" + resOther:
						if !tc.poll {
							t.Fatalf("read a terminal operation: %s", req.URL.Path)
						}
						if tc.unreadable {
							http.Error(w, `{"message":"cannot read operation"}`, http.StatusForbidden)
						} else {
							fmt.Fprintf(w, `{"id":%q,"done":true,"error":{"code":9,"message":"deletion refused"}}`, resOther)
						}
					case "/v1/publicZones":
						fmt.Fprintf(w, `{"zones":[{"id":%q,"domain":"east.example."}]}`, receiptZone)
					case "/v1/publicRecordsSole":
						io.WriteString(w, `{"records":[]}`)
					case "/v1/publicRecordsSole/" + resMine:
						if visible {
							fmt.Fprintf(w, `{"id":%q,"publicZoneId":%q,"name":"www","type":"A"}`, resMine, receiptZone)
						} else {
							http.Error(w, `{"message":"record not found"}`, http.StatusNotFound)
						}
					case "/v1/vpcs/" + faultVPC:
						fmt.Fprintf(w, `{"id":%q,"projectId":%q}`, faultVPC, dbaasProject)
					case "/v1/vpcs/" + faultVPC + "/routes/static":
						if visible {
							fmt.Fprintf(w, `{"routes":[{"id":%q,"subnet":"192.0.2.0/24"}]}`, resMine)
						} else {
							io.WriteString(w, `{"routes":[]}`)
						}
					default:
						t.Fatalf("unexpected read: %s", req.URL.Path)
					}
				default:
					t.Fatalf("unexpected %s %s", req.Method, req.URL.Path)
				}
				return true
			}})
			tc.createArgs["confirmed"], tc.deleteArgs["confirmed"] = true, true
			if _, text, bad := callNamed(t, r, tc.create, tc.createArgs); bad || posts != 1 {
				t.Fatal(text)
			}
			root, _ := r.stateDir()
			files, err := filepath.Glob(filepath.Join(MadeDir(root), "*.json"))
			if err != nil || len(files) != 1 {
				t.Fatal(files, err)
			}
			before, err := os.ReadFile(files[0])
			if err != nil {
				t.Fatal(err)
			}
			m, text, bad := callNamed(t, r, tc.remove, tc.deleteArgs)
			if tc.unreadable {
				current, err := os.ReadFile(files[0])
				var receipt madeCall
				if bad || m["status"] != "deleting" || err != nil || json.Unmarshal(current, &receipt) != nil ||
					receipt.DeleteOperation != resOther || receipt.OperationID != receiptOperationID || deletes != 1 {
					t.Fatalf("failed poll discarded the pending operation: %s, receipt %s (%v)", text, current, err)
				}
				return
			}
			if !bad || m["reason"] != "API_ERROR" || !strings.Contains(stringArg(m, "error"), "deletion refused") || m[apiRefusedField] != nil || deletes != 1 {
				t.Fatalf("reported terminal refusal: %s", text)
			}
			if pending := intent.Pending(intent.Dir(root)); len(pending) != 0 {
				t.Fatalf("known refusal left an interrupted deletion: %+v", pending)
			}
			visible = false
			m, text, bad = callNamed(t, r, tc.remove, tc.deleteArgs)
			if bad || m["status"] != "already_deleted" || deletes != 1 {
				t.Fatalf("unlisted: %s", text)
			}
			after, err := os.ReadFile(files[0])
			if err != nil || !bytes.Equal(before, after) {
				t.Fatalf("failed deletion changed the accepted creation receipt: %v", err)
			}
		})
	}
}
