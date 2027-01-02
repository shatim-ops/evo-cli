// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
)

func TestNetworkRetryReadsAcceptedDeleteOutcome(t *testing.T) {
	for _, resource := range []string{"record", "route"} {
		for _, scenario := range []string{"recreate", "rotated", "rotated_wrong_resource", "rotated_wrong_parent", "retry_delete_absent", "retry_delete_refused", "create_after_refusal", "pending", "still_visible", "different_resource", "different_operation", "incomplete_list"} {
			t.Run(resource+"/"+scenario, func(t *testing.T) {
				faultToolsIsolate(t)
				record := resource == "record"
				postPath := "/v1/vpcs/" + faultVPC + "/routes/static"
				operationPath := "/v1/vpcs/operations/"
				create, remove := "vpc_route_create", "vpc_route_delete"
				createArgs := map[string]any{"vpc_id": faultVPC, "subnet": "192.0.2.3/24", "next_hop_vip_id": resForeign, "confirmed": true}
				deleteArgs := map[string]any{"vpc_id": faultVPC, "route_id": resMine, "confirmed": true}
				if record {
					postPath, operationPath = "/v1/publicRecordsSole", "/v1/operations/"
					create, remove = "dns_record_create", "dns_record_delete"
					createArgs = map[string]any{"zone_id": receiptZone, "type": "public", "name": "www", "record_type": "A", "value": "192.0.2.3", "confirmed": true}
					deleteArgs = map[string]any{"record_id": resMine, "type": "public", "wait": false, "confirmed": true}
				}
				root := t.TempDir()
				visible, incomplete := false, false
				posts, deletes, polls := 0, 0, 0
				row := map[string]any{"id": resMine}
				if record {
					row["publicZoneId"], row["name"], row["type"] = receiptZone, "www", "A"
				} else {
					row["subnet"] = "192.0.2.0/24"
				}
				api := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
					switch {
					case req.Method == http.MethodPost && req.URL.Path == postPath:
						posts++
						visible = true
						fmt.Fprintf(w, `{"id":%q}`, receiptOperationID)
					case req.Method == http.MethodDelete && req.URL.Path == postPath+"/"+resMine:
						deletes++
						op := resOther
						if deletes > 1 {
							op = zoneOther
						}
						fmt.Fprintf(w, `{"id":%q}`, op)
					case req.Method == http.MethodGet && req.URL.Path == operationPath+resOther:
						polls++
						op := map[string]any{"id": resOther, "done": scenario != "pending"}
						switch scenario {
						case "retry_delete_refused", "create_after_refusal":
							op["error"] = map[string]any{"code": 9, "message": "deletion refused"}
						case "different_resource", "rotated_wrong_resource":
							op["resourceId"] = resForeign
						case "different_operation":
							op["id"] = resForeign
						case "retry_delete_absent", "rotated", "rotated_wrong_parent":
							op["resourceId"] = resMine
						}
						_ = json.NewEncoder(w).Encode(op)
					case req.Method == http.MethodGet && req.URL.Path == postPath:
						if incomplete {
							http.Error(w, "unavailable", http.StatusForbidden)
							break
						}
						key := "routes"
						if record {
							key = "records"
						}
						rows := []map[string]any{}
						if visible {
							rows = append(rows, row)
						}
						_ = json.NewEncoder(w).Encode(map[string]any{key: rows})
					case record && req.Method == http.MethodGet && req.URL.Path == postPath+"/"+resMine:
						if visible {
							_ = json.NewEncoder(w).Encode(row)
						} else {
							http.Error(w, `{"code":5,"message":"record not found"}`, http.StatusNotFound)
						}
					case req.URL.Path == "/v1/publicZones":
						if deletes > 0 && scenario == "rotated_wrong_parent" {
							io.WriteString(w, `{"zones":[]}`)
							break
						}
						fmt.Fprintf(w, `{"zones":[{"id":%q,"domain":"east.example."}]}`, receiptZone)
					case req.URL.Path == "/v1/privateZones":
						io.WriteString(w, `{"zones":[]}`)
					case req.URL.Path == "/v1/vpcs/"+faultVPC:
						if deletes > 0 && scenario == "rotated_wrong_parent" {
							fmt.Fprintf(w, `{"id":%q,"projectId":%q}`, faultVPC, ownOther)
							break
						}
						fmt.Fprintf(w, `{"id":%q,"projectId":%q}`, faultVPC, dbaasProject)
					default:
						t.Fatalf("unexpected %s %s", req.Method, req.URL)
					}
					return true
				}}
				fresh := func() *Registry { r := apiFakeRegistry(t, api); r.SetStateDir(root); return r }
				r := fresh()
				if _, reply, bad := callNamed(t, r, create, createArgs); bad || posts != 1 {
					t.Fatal(reply, posts)
				}
				if m, reply, bad := callNamed(t, r, remove, deleteArgs); bad || deletes != 1 || m["operation_id"] != resOther {
					t.Fatal(reply, deletes)
				}
				r = fresh()
				if strings.HasPrefix(scenario, "rotated") {
					rotateTestKey(r)
				}
				// A bound delete requires a live object to admit its ID. Exercise
				// already_deleted through the ordinary server's idempotent delete.
				if scenario != "retry_delete_absent" && scenario != "pending" {
					r.SetProjectPolicy(projectscope.New([]string{dbaasProject}))
				}
				visible = scenario == "retry_delete_refused" || scenario == "create_after_refusal" || scenario == "still_visible"
				incomplete = scenario == "incomplete_list"
				switch scenario {
				case "rotated_wrong_parent", "rotated_wrong_resource":
					callNamed(t, r, create, createArgs)
					if posts != 1 || deletes != 1 || madeFiles(t, r) != 1 {
						t.Fatal("unproven deletion")
					}
				case "retry_delete_absent":
					m, reply, bad := callNamed(t, r, remove, deleteArgs)
					if bad || m["status"] != "already_deleted" || madeFiles(t, r) != 0 || deletes != 1 || polls != 1 {
						t.Fatalf("delete: %s, deletes=%d polls=%d receipts=%d", reply, deletes, polls, madeFiles(t, r))
					}
					fallthrough
				case "recreate", "rotated":
					if _, reply, bad := callNamed(t, r, create, createArgs); bad || polls != 1 || posts != 2 || deletes != 1 {
						t.Fatalf("recreate: %s, posts=%d deletes=%d polls=%d", reply, posts, deletes, polls)
					}
					if scenario == "rotated" {
						if _, known := r.ops.lookup(groupOf(create), resOther); known {
							t.Fatal("delete owner published")
						}
					}
				case "create_after_refusal":
					if m, reply, _ := callNamed(t, r, create, createArgs); m["existing_id"] != resMine || polls != 1 || madeFiles(t, r) != 1 || posts != 1 {
						t.Fatalf("live resource after refusal: %s, posts=%d polls=%d receipts=%d", reply, posts, polls, madeFiles(t, r))
					}
					fallthrough
				case "retry_delete_refused":
					if m, reply, bad := callNamed(t, r, remove, deleteArgs); bad || m["operation_id"] != zoneOther || deletes != 2 || polls != 1 || posts != 1 {
						t.Fatalf("retry delete: %s, posts=%d deletes=%d polls=%d", reply, posts, deletes, polls)
					}
				default:
					m, reply, _ := callNamed(t, r, create, createArgs)
					if posts != 1 || deletes != 1 || madeFiles(t, r) != 1 {
						t.Fatalf("unproven deletion: %s, posts=%d deletes=%d", reply, posts, deletes)
					}
					if scenario != "incomplete_list" && (m["status"] != "waiting" || m["operation_id"] != resOther || polls != 1) {
						t.Fatalf("lost pending deletion: %s, polls=%d", reply, polls)
					}
					if scenario == "pending" {
						if m, reply, bad := callNamed(t, r, remove, deleteArgs); bad || m["status"] != "deleting" || polls != 2 || deletes != 1 || madeFiles(t, r) != 1 {
							t.Fatalf("pending delete: %s, deletes=%d polls=%d receipts=%d", reply, deletes, polls, madeFiles(t, r))
						}
					}
				}
			})
		}
	}
}

// When a VPC route already has a signed delete receipt with an in-flight
// operation and transitions into ROUTE_STATUS_DELETING, repeating
// vpc_route_delete (including after a restart) must read that operation and
// keep returning already_deleting, operation_id and next_tool=vpc_operation
// with zero new DELETEs — including when a previously deleted sibling route
// shares the same CIDR, while refusing receipt binding when a second live
// candidate shares the same CIDR.
func TestVpcRouteDelete_DeletingPreservesSignedDeleteReceipt(t *testing.T) {
	for _, tc := range []struct {
		name          string
		siblingStatus string
		wantBound     bool
	}{
		{name: "single_row", wantBound: true},
		{name: "with_deleted_sibling_prefixed", siblingStatus: "ROUTE_STATUS_DELETED", wantBound: true},
		{name: "with_deleted_sibling_bare", siblingStatus: "DELETED", wantBound: true},
		{name: "with_erased_sibling_prefixed", siblingStatus: "ROUTE_STATUS_ERASED", wantBound: true},
		{name: "with_live_sibling_refuses_binding", siblingStatus: "ROUTE_STATUS_CREATED", wantBound: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			faultToolsIsolate(t)
			postPath := "/v1/vpcs/" + faultVPC + "/routes/static"
			operationPath := "/v1/vpcs/operations/"
			createArgs := map[string]any{"vpc_id": faultVPC, "subnet": "192.0.2.3/24", "next_hop_vip_id": resForeign, "confirmed": true}
			deleteArgs := map[string]any{"vpc_id": faultVPC, "route_id": resMine, "confirmed": true}

			root := t.TempDir()
			visible := false
			showSibling := false
			routeStatus := "ROUTE_STATUS_CREATED"
			posts, deletes, polls := 0, 0, 0
			api := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
				switch {
				case req.Method == http.MethodPost && req.URL.Path == postPath:
					posts++
					visible = true
					fmt.Fprintf(w, `{"id":%q}`, receiptOperationID)
				case req.Method == http.MethodDelete && req.URL.Path == postPath+"/"+resMine:
					deletes++
					routeStatus = "ROUTE_STATUS_DELETING"
					fmt.Fprintf(w, `{"id":%q,"done":false}`, resOther)
				case req.Method == http.MethodGet && req.URL.Path == operationPath+resOther:
					polls++
					fmt.Fprintf(w, `{"id":%q,"done":false,"resourceId":%q}`, resOther, resMine)
				case req.Method == http.MethodGet && req.URL.Path == postPath:
					routes := []map[string]any{}
					if showSibling && tc.siblingStatus != "" {
						routes = append(routes, map[string]any{
							"id":     resForeign,
							"subnet": "192.0.2.0/24",
							"status": tc.siblingStatus,
							"vpcId":  faultVPC,
						})
					}
					if visible {
						routes = append(routes, map[string]any{
							"id":     resMine,
							"subnet": "192.0.2.0/24",
							"status": routeStatus,
							"vpcId":  faultVPC,
						})
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"routes": routes})
				case req.URL.Path == "/v1/vpcs/"+faultVPC:
					fmt.Fprintf(w, `{"id":%q,"projectId":%q}`, faultVPC, dbaasProject)
				default:
					t.Fatalf("unexpected %s %s", req.Method, req.URL)
				}
				return true
			}}

			fresh := func() *Registry { r := apiFakeRegistry(t, api); r.SetStateDir(root); return r }
			r := fresh()
			if _, reply, bad := callNamed(t, r, "vpc_route_create", createArgs); bad || posts != 1 || madeFiles(t, r) != 1 {
				t.Fatalf("create: %s (posts=%d receipts=%d)", reply, posts, madeFiles(t, r))
			}
			if m, reply, bad := callNamed(t, r, "vpc_route_delete", deleteArgs); bad || deletes != 1 || m["operation_id"] != resOther {
				t.Fatalf("first delete: %s (deletes=%d)", reply, deletes)
			}

			// Simulate restart: route is now in ROUTE_STATUS_DELETING, optionally
			// accompanied by a sibling route with the same CIDR.
			showSibling = true
			r = fresh()
			m, reply, bad := callNamed(t, r, "vpc_route_delete", deleteArgs)
			if bad || m["status"] != "deleting" || m["already_deleting"] != true {
				t.Fatalf("repeat delete in ROUTE_STATUS_DELETING: %s", reply)
			}
			if tc.wantBound {
				if m["operation_id"] != resOther || m["next_tool"] != "vpc_operation" || m["existing_id"] != resMine {
					t.Fatalf("repeat delete in ROUTE_STATUS_DELETING lost receipt operation: %s", reply)
				}
				if deletes != 1 || polls != 1 || madeFiles(t, r) != 1 {
					t.Fatalf("deletes=%d polls=%d receipts=%d, want 1, 1, 1: %s", deletes, polls, madeFiles(t, r), reply)
				}
			} else {
				if _, hasOp := m["operation_id"]; hasOp {
					t.Fatalf("ambiguous live sibling must not bind receipt operation_id: %s", reply)
				}
				if _, hasNext := m["next_tool"]; hasNext {
					t.Fatalf("ambiguous live sibling must not bind receipt next_tool: %s", reply)
				}
				if deletes != 1 || polls != 0 || madeFiles(t, r) != 1 {
					t.Fatalf("deletes=%d polls=%d receipts=%d, want 1, 0, 1: %s", deletes, polls, madeFiles(t, r), reply)
				}
			}
		})
	}
}

// D61: when a single VPC route is read in ROUTE_STATUS_DELETING after a restart
// and matches a signed delete receipt, the answer must keep resource_status and
// its _untrusted marking alongside already_deleting, operation_id and
// next_tool=vpc_operation, with zero additional DELETEs. When the route is
// already absent from the list, resource_status must not be invented.
func TestVpcRouteDelete_D61DeletingWithSignedReceiptKeepsResourceStatus(t *testing.T) {
	for _, tc := range []struct {
		name               string
		confirmed          bool
		absentAfterRestart bool
	}{
		{name: "deleting_confirmed_false", confirmed: false},
		{name: "deleting_confirmed_true", confirmed: true},
		{name: "absent_does_not_invent_resource_status", confirmed: true, absentAfterRestart: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			faultToolsIsolate(t)
			postPath := "/v1/vpcs/" + faultVPC + "/routes/static"
			operationPath := "/v1/vpcs/operations/"
			createArgs := map[string]any{"vpc_id": faultVPC, "subnet": "192.0.2.3/24", "next_hop_vip_id": resForeign, "confirmed": true}
			firstDeleteArgs := map[string]any{"vpc_id": faultVPC, "route_id": resMine, "confirmed": true}
			repeatDeleteArgs := map[string]any{"vpc_id": faultVPC, "route_id": resMine, "confirmed": tc.confirmed}

			root := t.TempDir()
			visible := false
			routeStatus := "ROUTE_STATUS_CREATED"
			posts, deletes, polls := 0, 0, 0
			api := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
				switch {
				case req.Method == http.MethodPost && req.URL.Path == postPath:
					posts++
					visible = true
					fmt.Fprintf(w, `{"id":%q}`, receiptOperationID)
				case req.Method == http.MethodDelete && req.URL.Path == postPath+"/"+resMine:
					deletes++
					routeStatus = "ROUTE_STATUS_DELETING"
					fmt.Fprintf(w, `{"id":%q,"done":false}`, resOther)
				case req.Method == http.MethodGet && req.URL.Path == operationPath+resOther:
					polls++
					fmt.Fprintf(w, `{"id":%q,"done":false,"resourceId":%q}`, resOther, resMine)
				case req.Method == http.MethodGet && req.URL.Path == postPath:
					routes := []map[string]any{}
					if visible {
						routes = append(routes, map[string]any{
							"id":     resMine,
							"subnet": "192.0.2.0/24",
							"status": routeStatus,
							"vpcId":  faultVPC,
						})
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"routes": routes})
				case req.URL.Path == "/v1/vpcs/"+faultVPC:
					fmt.Fprintf(w, `{"id":%q,"projectId":%q}`, faultVPC, dbaasProject)
				default:
					t.Fatalf("D61 %s: unexpected %s %s", tc.name, req.Method, req.URL)
				}
				return true
			}}

			fresh := func() *Registry { r := apiFakeRegistry(t, api); r.SetStateDir(root); return r }
			r := fresh()
			if _, reply, bad := callNamed(t, r, "vpc_route_create", createArgs); bad || posts != 1 || madeFiles(t, r) != 1 {
				t.Fatalf("D61 %s create: %s (posts=%d receipts=%d)", tc.name, reply, posts, madeFiles(t, r))
			}
			if m, reply, bad := callNamed(t, r, "vpc_route_delete", firstDeleteArgs); bad || deletes != 1 || m["operation_id"] != resOther {
				t.Fatalf("D61 %s first delete: %s (deletes=%d)", tc.name, reply, deletes)
			}

			if tc.absentAfterRestart {
				visible = false
			}
			r = fresh()
			m, reply, bad := callNamed(t, r, "vpc_route_delete", repeatDeleteArgs)
			if bad || m["status"] != "deleting" || m["already_deleting"] != true {
				t.Fatalf("D61 %s repeat delete: want status=deleting and already_deleting=true, got %s", tc.name, reply)
			}
			if m["operation_id"] != resOther || m["next_tool"] != "vpc_operation" {
				t.Fatalf("D61 %s repeat delete: want operation_id=%s and next_tool=vpc_operation, got %s", tc.name, resOther, reply)
			}
			if deletes != 1 || polls != 1 || madeFiles(t, r) != 1 {
				t.Fatalf("D61 %s repeat delete: total deletes=%d polls=%d receipts=%d, want 1, 1, 1: %s", tc.name, deletes, polls, madeFiles(t, r), reply)
			}
			if tc.absentAfterRestart {
				if _, hasStatus := m["resource_status"]; hasStatus {
					t.Fatalf("D61 %s absent route must not invent resource_status: %s", tc.name, reply)
				}
				return
			}
			if m["resource_status"] != "ROUTE_STATUS_DELETING" {
				t.Fatalf("D61 %s repeat delete lost resource_status: %s", tc.name, reply)
			}
			untrusted, _ := m["_untrusted"].([]any)
			if !slices.Contains(untrusted, any("resource_status")) {
				t.Fatalf("D61 %s repeat delete missing resource_status in _untrusted %v: %s", tc.name, untrusted, reply)
			}
		})
	}
}

// Equivalent paginated duplicate rows for the same route ID after a restart
// must collapse to one entry so receipt matching stays intact for both
// confirmed=true and confirmed=false: in CREATED it returns the original
// operation_id with one poll and one total DELETE (never sending a second
// DELETE), and in ROUTE_STATUS_DELETING it also preserves resource_status and
// its _untrusted marking alongside already_deleting, operation_id and
// next_tool=vpc_operation.
func TestVpcRouteDelete_DuplicatePagesPreserveSignedDeleteReceipt(t *testing.T) {
	const otherRouteID = "22220000-0000-4000-8000-000000000002"
	for _, tc := range []struct {
		name               string
		statusAfterRestart string
		wantResourceStatus string
	}{
		{name: "created_duplicate_pages", statusAfterRestart: "CREATED"},
		{name: "deleting_duplicate_pages", statusAfterRestart: "ROUTE_STATUS_DELETING", wantResourceStatus: "ROUTE_STATUS_DELETING"},
	} {
		for _, confirmed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/confirmed_%v", tc.name, confirmed), func(t *testing.T) {
				faultToolsIsolate(t)
				postPath := "/v1/vpcs/" + faultVPC + "/routes/static"
				operationPath := "/v1/vpcs/operations/"
				createArgs := map[string]any{"vpc_id": faultVPC, "subnet": "192.0.2.3/24", "next_hop_vip_id": resForeign, "confirmed": true}
				firstDeleteArgs := map[string]any{"vpc_id": faultVPC, "route_id": resMine, "confirmed": true}
				repeatDeleteArgs := map[string]any{"vpc_id": faultVPC, "route_id": resMine, "confirmed": confirmed}

				root := t.TempDir()
				visible := false
				duplicatePages := false
				routeStatus := "ROUTE_STATUS_CREATED"
				posts, deletes, polls := 0, 0, 0
				page1Reads, page2Reads := 0, 0

				routeRow := func(status string) map[string]any {
					return map[string]any{
						"id":          resMine,
						"subnet":      "192.0.2.0/24",
						"status":      status,
						"vpcId":       faultVPC,
						"nextHopType": "NEXT_HOP_TYPE_IP",
						"nextHop": map[string]any{
							"ip": map[string]any{"address": "10.0.0.1"},
						},
					}
				}

				api := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
					switch {
					case req.Method == http.MethodPost && req.URL.Path == postPath:
						posts++
						visible = true
						fmt.Fprintf(w, `{"id":%q}`, receiptOperationID)
					case req.Method == http.MethodDelete && req.URL.Path == postPath+"/"+resMine:
						deletes++
						op := resOther
						if deletes > 1 {
							op = zoneOther
						}
						fmt.Fprintf(w, `{"id":%q,"done":false}`, op)
					case req.Method == http.MethodGet && req.URL.Path == operationPath+resOther:
						polls++
						fmt.Fprintf(w, `{"id":%q,"done":false,"resourceId":%q}`, resOther, resMine)
					case req.Method == http.MethodGet && req.URL.Path == postPath:
						if duplicatePages {
							if req.URL.Query().Get("pageToken") == "page-2" {
								page2Reads++
								_ = json.NewEncoder(w).Encode(map[string]any{
									"routes": []map[string]any{
										routeRow(tc.statusAfterRestart),
										{
											"id":     otherRouteID,
											"subnet": "198.51.100.0/24",
											"status": "ROUTE_STATUS_CREATED",
											"vpcId":  faultVPC,
										},
									},
								})
								return true
							}
							page1Reads++
							_ = json.NewEncoder(w).Encode(map[string]any{
								"routes":        []map[string]any{routeRow(tc.statusAfterRestart)},
								"nextPageToken": "page-2",
							})
							return true
						}
						routes := []map[string]any{}
						if visible {
							routes = append(routes, routeRow(routeStatus))
						}
						_ = json.NewEncoder(w).Encode(map[string]any{"routes": routes})
					case req.URL.Path == "/v1/vpcs/"+faultVPC:
						fmt.Fprintf(w, `{"id":%q,"projectId":%q}`, faultVPC, dbaasProject)
					default:
						t.Fatalf("unexpected %s %s", req.Method, req.URL)
					}
					return true
				}}

				fresh := func() *Registry { r := apiFakeRegistry(t, api); r.SetStateDir(root); return r }
				r := fresh()
				if _, reply, bad := callNamed(t, r, "vpc_route_create", createArgs); bad || posts != 1 || madeFiles(t, r) != 1 {
					t.Fatalf("create: %s (posts=%d receipts=%d)", reply, posts, madeFiles(t, r))
				}
				if m, reply, bad := callNamed(t, r, "vpc_route_delete", firstDeleteArgs); bad || deletes != 1 || m["operation_id"] != resOther {
					t.Fatalf("first delete: %s (deletes=%d)", reply, deletes)
				}

				// Restart: paginated list returns two equivalent rows for the
				// same route ID across two pages.
				duplicatePages = true
				r = fresh()
				m, reply, bad := callNamed(t, r, "vpc_route_delete", repeatDeleteArgs)
				if page1Reads != 1 || page2Reads != 1 {
					t.Fatalf("page reads = (%d, %d), want (1, 1): %s", page1Reads, page2Reads, reply)
				}
				if bad || m["status"] != "deleting" || m["already_deleting"] != true {
					t.Fatalf("repeat delete: want status=deleting and already_deleting=true, got %s", reply)
				}
				if m["operation_id"] != resOther || m["next_tool"] != "vpc_operation" || m["existing_id"] != resMine {
					t.Fatalf("repeat delete lost receipt operation: %s", reply)
				}
				if deletes != 1 || polls != 1 || madeFiles(t, r) != 1 {
					t.Fatalf("total deletes=%d polls=%d receipts=%d, want 1, 1, 1: %s", deletes, polls, madeFiles(t, r), reply)
				}
				if tc.wantResourceStatus != "" {
					if m["resource_status"] != tc.wantResourceStatus {
						t.Fatalf("repeat delete lost resource_status %q: %s", tc.wantResourceStatus, reply)
					}
					untrusted, _ := m["_untrusted"].([]any)
					if !slices.Contains(untrusted, any("resource_status")) {
						t.Fatalf("repeat delete missing resource_status in _untrusted %v: %s", untrusted, reply)
					}
				}
			})
		}
	}
}

// When a route has an active signed pending delete receipt and, after a
// restart, the route list shows two distinct live route IDs sharing the same
// CIDR (A still in CREATED on page 1, sibling B in CREATED on page 2),
// repeating vpc_route_delete for A must refuse before preview and write with
// API_ERROR (never sending a second DELETE for either confirmed=false or
// confirmed=true), and calling vpc_route_delete for sibling B must never bind
// A's receipt operation to B.
func TestVpcRouteDelete_LiveSiblingSameCIDRStopsBeforeSecondDelete(t *testing.T) {
	for _, confirmed := range []bool{false, true} {
		t.Run(fmt.Sprintf("confirmed_%v", confirmed), func(t *testing.T) {
			faultToolsIsolate(t)
			postPath := "/v1/vpcs/" + faultVPC + "/routes/static"
			operationPath := "/v1/vpcs/operations/"
			createArgs := map[string]any{"vpc_id": faultVPC, "subnet": "192.0.2.3/24", "next_hop_vip_id": resForeign, "confirmed": true}
			firstDeleteArgs := map[string]any{"vpc_id": faultVPC, "route_id": resMine, "confirmed": true}
			repeatDeleteArgs := map[string]any{"vpc_id": faultVPC, "route_id": resMine, "confirmed": confirmed}
			siblingPreviewArgs := map[string]any{"vpc_id": faultVPC, "route_id": resForeign, "confirmed": false}

			root := t.TempDir()
			visible := false
			showSiblingPages := false
			posts, deletes, polls := 0, 0, 0
			page1Reads, page2Reads := 0, 0

			api := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
				switch {
				case req.Method == http.MethodPost && req.URL.Path == postPath:
					posts++
					visible = true
					fmt.Fprintf(w, `{"id":%q}`, receiptOperationID)
				case req.Method == http.MethodDelete && req.URL.Path == postPath+"/"+resMine:
					deletes++
					op := resOther
					if deletes > 1 {
						op = zoneOther
					}
					fmt.Fprintf(w, `{"id":%q,"done":false}`, op)
				case req.Method == http.MethodGet && req.URL.Path == operationPath+resOther:
					polls++
					fmt.Fprintf(w, `{"id":%q,"done":false,"resourceId":%q}`, resOther, resMine)
				case req.Method == http.MethodGet && req.URL.Path == postPath:
					if showSiblingPages {
						if req.URL.Query().Get("pageToken") == "page-2" {
							page2Reads++
							_ = json.NewEncoder(w).Encode(map[string]any{
								"routes": []map[string]any{
									{
										"id":     resForeign,
										"subnet": "192.0.2.0/24",
										"status": "ROUTE_STATUS_CREATED",
										"vpcId":  faultVPC,
									},
								},
							})
							return true
						}
						page1Reads++
						_ = json.NewEncoder(w).Encode(map[string]any{
							"routes": []map[string]any{
								{
									"id":     resMine,
									"subnet": "192.0.2.0/24",
									"status": "ROUTE_STATUS_CREATED",
									"vpcId":  faultVPC,
								},
							},
							"nextPageToken": "page-2",
						})
						return true
					}
					routes := []map[string]any{}
					if visible {
						routes = append(routes, map[string]any{
							"id":     resMine,
							"subnet": "192.0.2.0/24",
							"status": "ROUTE_STATUS_CREATED",
							"vpcId":  faultVPC,
						})
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"routes": routes})
				case req.URL.Path == "/v1/vpcs/"+faultVPC:
					fmt.Fprintf(w, `{"id":%q,"projectId":%q}`, faultVPC, dbaasProject)
				default:
					t.Fatalf("unexpected %s %s", req.Method, req.URL)
				}
				return true
			}}

			fresh := func() *Registry { r := apiFakeRegistry(t, api); r.SetStateDir(root); return r }
			r := fresh()
			if _, reply, bad := callNamed(t, r, "vpc_route_create", createArgs); bad || posts != 1 || madeFiles(t, r) != 1 {
				t.Fatalf("create: %s (posts=%d receipts=%d)", reply, posts, madeFiles(t, r))
			}
			if m, reply, bad := callNamed(t, r, "vpc_route_delete", firstDeleteArgs); bad || deletes != 1 || m["operation_id"] != resOther {
				t.Fatalf("first delete: %s (deletes=%d)", reply, deletes)
			}

			// Restart: route A is still CREATED on page 1 and live sibling B
			// shares the same CIDR on page 2.
			showSiblingPages = true
			r = fresh()
			m, reply, bad := callNamed(t, r, "vpc_route_delete", repeatDeleteArgs)
			if page1Reads != 1 || page2Reads != 1 {
				t.Fatalf("page reads = (%d, %d), want (1, 1): %s", page1Reads, page2Reads, reply)
			}
			if !bad || m["reason"] != "API_ERROR" || m["status"] == "confirmation_required" {
				t.Fatalf("ambiguous live sibling with pending delete receipt must refuse with API_ERROR before preview/write: %s", reply)
			}
			if _, hasOp := m["operation_id"]; hasOp {
				t.Fatalf("ambiguous live sibling must not bind operation_id: %s", reply)
			}
			if deletes != 1 || polls != 0 || madeFiles(t, r) != 1 {
				t.Fatalf("total deletes=%d polls=%d receipts=%d, want 1, 0, 1: %s", deletes, polls, madeFiles(t, r), reply)
			}

			// Previewing deletion of sibling B must never bind A's receipt.
			r = fresh()
			mb, replyB, badB := callNamed(t, r, "vpc_route_delete", siblingPreviewArgs)
			if !badB || mb["status"] != "confirmation_required" {
				t.Fatalf("sibling B preview: want confirmation_required, got %s", replyB)
			}
			if _, hasOp := mb["operation_id"]; hasOp {
				t.Fatalf("sibling B must not inherit A's receipt operation_id: %s", replyB)
			}
			if deletes != 1 || polls != 0 || madeFiles(t, r) != 1 {
				t.Fatalf("after sibling B preview: deletes=%d polls=%d receipts=%d, want 1, 0, 1: %s", deletes, polls, madeFiles(t, r), replyB)
			}
		})
	}
}

// When the final list page (no nextPageToken) contains ONLY an equivalent
// duplicate of the route from page 1 (without any auxiliary route ID),
// vpc_route_delete must still observe the signed pending delete receipt in both
// CREATED and ROUTE_STATUS_DELETING for both confirmed=false and confirmed=true,
// returning the original operation_id with 1 poll and 1 total DELETE.
func TestVpcRouteDelete_TerminalDuplicateOnlyPagePreservesSignedDeleteReceipt(t *testing.T) {
	for _, tc := range []struct {
		name               string
		statusAfterRestart string
		wantResourceStatus string
	}{
		{name: "created_terminal_duplicate_only", statusAfterRestart: "CREATED"},
		{name: "deleting_terminal_duplicate_only", statusAfterRestart: "ROUTE_STATUS_DELETING", wantResourceStatus: "ROUTE_STATUS_DELETING"},
	} {
		for _, confirmed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/confirmed_%v", tc.name, confirmed), func(t *testing.T) {
				faultToolsIsolate(t)
				postPath := "/v1/vpcs/" + faultVPC + "/routes/static"
				operationPath := "/v1/vpcs/operations/"
				createArgs := map[string]any{"vpc_id": faultVPC, "subnet": "192.0.2.3/24", "next_hop_vip_id": resForeign, "confirmed": true}
				firstDeleteArgs := map[string]any{"vpc_id": faultVPC, "route_id": resMine, "confirmed": true}
				repeatDeleteArgs := map[string]any{"vpc_id": faultVPC, "route_id": resMine, "confirmed": confirmed}

				root := t.TempDir()
				visible := false
				terminalDuplicateOnly := false
				posts, deletes, polls := 0, 0, 0
				page1Reads, page2Reads := 0, 0

				routeRow := func(status string) map[string]any {
					return map[string]any{
						"id":          resMine,
						"subnet":      "192.0.2.0/24",
						"status":      status,
						"vpcId":       faultVPC,
						"nextHopType": "NEXT_HOP_TYPE_IP",
						"nextHop": map[string]any{
							"ip": map[string]any{"address": "10.0.0.1"},
						},
					}
				}

				api := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
					switch {
					case req.Method == http.MethodPost && req.URL.Path == postPath:
						posts++
						visible = true
						fmt.Fprintf(w, `{"id":%q}`, receiptOperationID)
					case req.Method == http.MethodDelete && req.URL.Path == postPath+"/"+resMine:
						deletes++
						op := resOther
						if deletes > 1 {
							op = zoneOther
						}
						fmt.Fprintf(w, `{"id":%q,"done":false}`, op)
					case req.Method == http.MethodGet && req.URL.Path == operationPath+resOther:
						polls++
						fmt.Fprintf(w, `{"id":%q,"done":false,"resourceId":%q}`, resOther, resMine)
					case req.Method == http.MethodGet && req.URL.Path == postPath:
						if terminalDuplicateOnly {
							if req.URL.Query().Get("pageToken") == "page-2" {
								page2Reads++
								// Final page with NO nextPageToken and NO auxiliary route ID.
								_ = json.NewEncoder(w).Encode(map[string]any{
									"routes": []map[string]any{routeRow(tc.statusAfterRestart)},
								})
								return true
							}
							page1Reads++
							_ = json.NewEncoder(w).Encode(map[string]any{
								"routes":        []map[string]any{routeRow(tc.statusAfterRestart)},
								"nextPageToken": "page-2",
							})
							return true
						}
						routes := []map[string]any{}
						if visible {
							routes = append(routes, routeRow("ROUTE_STATUS_CREATED"))
						}
						_ = json.NewEncoder(w).Encode(map[string]any{"routes": routes})
					case req.URL.Path == "/v1/vpcs/"+faultVPC:
						fmt.Fprintf(w, `{"id":%q,"projectId":%q}`, faultVPC, dbaasProject)
					default:
						t.Fatalf("unexpected %s %s", req.Method, req.URL)
					}
					return true
				}}

				fresh := func() *Registry { r := apiFakeRegistry(t, api); r.SetStateDir(root); return r }
				r := fresh()
				if _, reply, bad := callNamed(t, r, "vpc_route_create", createArgs); bad || posts != 1 || madeFiles(t, r) != 1 {
					t.Fatalf("create: %s (posts=%d receipts=%d)", reply, posts, madeFiles(t, r))
				}
				if m, reply, bad := callNamed(t, r, "vpc_route_delete", firstDeleteArgs); bad || deletes != 1 || m["operation_id"] != resOther {
					t.Fatalf("first delete: %s (deletes=%d)", reply, deletes)
				}

				terminalDuplicateOnly = true
				r = fresh()
				m, reply, bad := callNamed(t, r, "vpc_route_delete", repeatDeleteArgs)
				if page1Reads != 1 || page2Reads != 1 {
					t.Fatalf("page reads = (%d, %d), want (1, 1): %s", page1Reads, page2Reads, reply)
				}
				if bad || m["status"] != "deleting" || m["already_deleting"] != true {
					t.Fatalf("repeat delete on terminal duplicate page: want status=deleting and already_deleting=true, got %s", reply)
				}
				if m["operation_id"] != resOther || m["next_tool"] != "vpc_operation" || m["existing_id"] != resMine {
					t.Fatalf("repeat delete on terminal duplicate page lost receipt operation: %s", reply)
				}
				if deletes != 1 || polls != 1 || madeFiles(t, r) != 1 {
					t.Fatalf("total deletes=%d polls=%d receipts=%d, want 1, 1, 1: %s", deletes, polls, madeFiles(t, r), reply)
				}
				if tc.wantResourceStatus != "" {
					if m["resource_status"] != tc.wantResourceStatus {
						t.Fatalf("repeat delete lost resource_status %q: %s", tc.wantResourceStatus, reply)
					}
					untrusted, _ := m["_untrusted"].([]any)
					if !slices.Contains(untrusted, any("resource_status")) {
						t.Fatalf("repeat delete missing resource_status in _untrusted %v: %s", untrusted, reply)
					}
				}
			})
		}
	}
}

// Standalone vpc_route_delete (without any prior vpc_route_create receipt):
// step 1 (confirmed=true) sends DELETE and returns status=deleting,
// operation_id and next_tool=vpc_operation; step 2 in the same stateDir (with
// or without confirmed) when the route is in DELETING / ROUTE_STATUS_DELETING
// must return already_deleting=true, operation_id and next_tool=vpc_operation
// with 0 new DELETEs, while a different route ID or an empty stateDir must
// never inherit another route's operation_id.
func TestVpcRouteDelete_StandaloneReceiptPreservesOperationAndNextTool(t *testing.T) {
	for _, deletingStatus := range []string{"ROUTE_STATUS_DELETING", "DELETING"} {
		for _, repeatConfirmed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/confirmed_%v", deletingStatus, repeatConfirmed), func(t *testing.T) {
				faultToolsIsolate(t)
				postPath := "/v1/vpcs/" + faultVPC + "/routes/static"
				operationPath := "/v1/vpcs/operations/"
				root := t.TempDir()
				routeStatus := "ROUTE_STATUS_CREATED"
				deletes, polls := 0, 0

				api := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
					switch {
					case req.Method == http.MethodDelete && req.URL.Path == postPath+"/"+resMine:
						deletes++
						routeStatus = deletingStatus
						fmt.Fprintf(w, `{"id":%q,"done":false}`, resOther)
					case req.Method == http.MethodGet && req.URL.Path == operationPath+resOther:
						polls++
						fmt.Fprintf(w, `{"id":%q,"done":false,"resourceId":%q}`, resOther, resMine)
					case req.Method == http.MethodGet && req.URL.Path == postPath:
						_ = json.NewEncoder(w).Encode(map[string]any{
							"routes": []map[string]any{
								{
									"id":     resMine,
									"subnet": "192.0.2.0/24",
									"status": routeStatus,
									"vpcId":  faultVPC,
								},
								{
									"id":     resForeign,
									"subnet": "192.0.2.0/24",
									"status": deletingStatus,
									"vpcId":  faultVPC,
								},
							},
						})
					case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/"+faultVPC:
						fmt.Fprintf(w, `{"id":%q,"projectId":%q}`, faultVPC, dbaasProject)
					default:
						t.Fatalf("unexpected %s %s", req.Method, req.URL)
					}
					return true
				}}

				fresh := func(dir string) *Registry { r := apiFakeRegistry(t, api); r.SetStateDir(dir); return r }

				// Step 1: standalone DELETE (no prior vpc_route_create).
				r1 := fresh(root)
				m1, reply1, bad1 := callNamed(t, r1, "vpc_route_delete", map[string]any{
					"vpc_id":    faultVPC,
					"route_id":  resMine,
					"confirmed": true,
				})
				next1, _ := m1["next_args"].(map[string]any)
				if bad1 || m1["status"] != "deleting" || m1["operation_id"] != resOther || m1["next_tool"] != "vpc_operation" || next1["operation_id"] != resOther || deletes != 1 {
					t.Fatalf("step 1 delete: deletes=%d %s", deletes, reply1)
				}

				// Step 2: repeat delete in the same stateDir while route is deleting.
				r2 := fresh(root)
				m2, reply2, bad2 := callNamed(t, r2, "vpc_route_delete", map[string]any{
					"vpc_id":    faultVPC,
					"route_id":  resMine,
					"confirmed": repeatConfirmed,
				})
				next2, _ := m2["next_args"].(map[string]any)
				if bad2 || m2["status"] != "deleting" || m2["already_deleting"] != true ||
					m2["operation_id"] != resOther || m2["next_tool"] != "vpc_operation" ||
					next2["operation_id"] != resOther || m2["resource_status"] != deletingStatus {
					t.Fatalf("step 2 repeat delete lost operation_id/next_tool: %s", reply2)
				}
				if deletes != 1 || polls != 1 {
					t.Fatalf("step 2: deletes=%d polls=%d, want 1, 1: %s", deletes, polls, reply2)
				}

				// Negative 1: another route in the same VPC (even same CIDR) must NOT inherit resMine's operation_id.
				r3 := fresh(root)
				m3, reply3, bad3 := callNamed(t, r3, "vpc_route_delete", map[string]any{
					"vpc_id":    faultVPC,
					"route_id":  resForeign,
					"confirmed": false,
				})
				if bad3 || m3["status"] != "deleting" || m3["already_deleting"] != true {
					t.Fatalf("other route: want already_deleting, got %s", reply3)
				}
				if _, hasOp := m3["operation_id"]; hasOp {
					t.Fatalf("other route must not inherit operation_id: %s", reply3)
				}
				if _, hasNext := m3["next_tool"]; hasNext {
					t.Fatalf("other route must not inherit next_tool: %s", reply3)
				}

				// Negative 2: fresh empty stateDir without a receipt must NOT fabricate operation_id.
				r4 := fresh(t.TempDir())
				m4, reply4, bad4 := callNamed(t, r4, "vpc_route_delete", map[string]any{
					"vpc_id":    faultVPC,
					"route_id":  resMine,
					"confirmed": false,
				})
				if bad4 || m4["status"] != "deleting" || m4["already_deleting"] != true {
					t.Fatalf("empty stateDir: want already_deleting, got %s", reply4)
				}
				if _, hasOp := m4["operation_id"]; hasOp {
					t.Fatalf("empty stateDir must not invent operation_id: %s", reply4)
				}
				if deletes != 1 {
					t.Fatalf("total deletes=%d, want 1", deletes)
				}
			})
		}
	}
}

func deleteReceiptEntries(t *testing.T, root string) []string {
	t.Helper()
	entries, err := os.ReadDir(networkDeleteDir(root))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatalf("read deleting receipt dir: %v", err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	slices.Sort(names)
	return names
}

// Standalone vpc_route_delete receipts in deleting/ must:
//  1. keep returning operation_id and next_tool=vpc_operation while done:false
//     with no second DELETE,
//  2. be removed from deleting/ when the operation finishes with an error and
//     the route remains CREATED,
//  3. allow a subsequent confirmed delete attempt to send exactly one new
//     DELETE and save the new receipt,
//  4. never be removed if a newer generation replaced the file on disk after
//     the snapshot was taken.
func TestDeleteStandaloneVpcRouteReceiptRetirement(t *testing.T) {
	postPath := "/v1/vpcs/" + faultVPC + "/routes/static"
	operationPath := "/v1/vpcs/operations/"
	deleteArgs := func(confirmed bool) map[string]any {
		return map[string]any{"vpc_id": faultVPC, "route_id": resMine, "confirmed": confirmed}
	}

	for _, mode := range []string{"poll_then_retry", "preview_then_retry", "direct_confirmed_retry"} {
		t.Run(mode, func(t *testing.T) {
			faultToolsIsolate(t)
			root := t.TempDir()
			routeStatus := "ROUTE_STATUS_CREATED"
			op1Done := false
			op1Failed := false
			deletes, polls := 0, 0
			sawCleanDirBeforeSecondDelete := false

			api := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
				switch {
				case req.Method == http.MethodDelete && req.URL.Path == postPath+"/"+resMine:
					deletes++
					if deletes == 2 {
						entries := deleteReceiptEntries(t, root)
						if len(entries) == 1 {
							if raw, err := os.ReadFile(filepath.Join(networkDeleteDir(root), entries[0])); err == nil {
								var inFlight madeCall
								if json.Unmarshal(raw, &inFlight) == nil {
									sawCleanDirBeforeSecondDelete = inFlight.DeleteOperation == "" && inFlight.DeleteSender != "" && inFlight.DeleteStartedAt != 0
								}
							}
						}
					}
					op := resOther
					if deletes > 1 {
						op = zoneOther
					}
					routeStatus = "ROUTE_STATUS_DELETING"
					fmt.Fprintf(w, `{"id":%q,"done":false}`, op)
				case req.Method == http.MethodGet && req.URL.Path == operationPath+resOther:
					polls++
					op := map[string]any{"id": resOther, "done": op1Done, "resourceId": resMine}
					if op1Failed {
						op["error"] = map[string]any{"code": 13, "message": "delete failed"}
					}
					_ = json.NewEncoder(w).Encode(op)
				case req.Method == http.MethodGet && req.URL.Path == postPath:
					_ = json.NewEncoder(w).Encode(map[string]any{
						"routes": []map[string]any{{
							"id":     resMine,
							"subnet": "192.0.2.0/24",
							"status": routeStatus,
							"vpcId":  faultVPC,
						}},
					})
				case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/"+faultVPC:
					fmt.Fprintf(w, `{"id":%q,"projectId":%q}`, faultVPC, dbaasProject)
				case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/"+resMine:
					http.Error(w, `{"code":5,"message":"not a VPC"}`, http.StatusNotFound)
				default:
					t.Fatalf("unexpected %s %s", req.Method, req.URL)
				}
				return true
			}}
			fresh := func() *Registry { r := apiFakeRegistry(t, api); r.SetStateDir(root); return r }

			// Step 1: initial standalone DELETE (no prior vpc_route_create receipt).
			m1, reply1, bad1 := callNamed(t, fresh(), "vpc_route_delete", deleteArgs(true))
			next1, _ := m1["next_args"].(map[string]any)
			if bad1 || m1["status"] != "deleting" || m1["operation_id"] != resOther || m1["next_tool"] != "vpc_operation" || next1["operation_id"] != resOther || deletes != 1 {
				t.Fatalf("step 1 delete: deletes=%d %s", deletes, reply1)
			}
			if files := deleteReceiptEntries(t, root); len(files) != 1 {
				t.Fatalf("step 1 expected 1 deleting receipt, got %v", files)
			}

			// Outcome 1 (done:false): repeat confirmed delete preserves operation_id and next_tool with deletes=1.
			m2, reply2, bad2 := callNamed(t, fresh(), "vpc_route_delete", deleteArgs(true))
			next2, _ := m2["next_args"].(map[string]any)
			if bad2 || m2["status"] != "deleting" || m2["already_deleting"] != true ||
				m2["operation_id"] != resOther || m2["next_tool"] != "vpc_operation" || next2["operation_id"] != resOther {
				t.Fatalf("outcome 1 (done:false): %s", reply2)
			}
			if deletes != 1 || polls != 1 {
				t.Fatalf("outcome 1 counts: deletes=%d polls=%d, want 1, 1", deletes, polls)
			}

			// Transition to terminal refusal: done:true with error, route back in CREATED.
			op1Done = true
			op1Failed = true
			routeStatus = "ROUTE_STATUS_CREATED"

			switch mode {
			case "poll_then_retry":
				// Outcome 2: polling the refused operation removes the stale receipt from deleting/.
				mPoll, replyPoll, badPoll := callNamed(t, fresh(), "vpc_operation", map[string]any{
					"operation_id": resOther,
					"wait_seconds": 0,
				})
				if badPoll || mPoll["done"] != true {
					t.Fatalf("outcome 2 poll: %s", replyPoll)
				}
				if files := deleteReceiptEntries(t, root); len(files) != 0 {
					t.Fatalf("outcome 2 expected deleting receipt removed after poll, got %v", files)
				}

				// Outcome 3: new confirmed delete sends exactly 1 new DELETE (total 2) and writes the new receipt.
				m3, reply3, bad3 := callNamed(t, fresh(), "vpc_route_delete", deleteArgs(true))
				next3, _ := m3["next_args"].(map[string]any)
				if bad3 || m3["status"] != "deleting" || m3["operation_id"] != zoneOther || m3["next_tool"] != "vpc_operation" || next3["operation_id"] != zoneOther {
					t.Fatalf("outcome 3 retry delete: %s", reply3)
				}
			case "preview_then_retry":
				// Outcome 2: unconfirmed preview leaves deleting/ and deleting-gen/ untouched
				// while returning confirmation_required with 0 additional DELETEs.
				beforePreview := snapshotDirFiles(t, intent.Dir(root))
				mPrev, replyPrev, badPrev := callNamed(t, fresh(), "vpc_route_delete", deleteArgs(false))
				if !badPrev || mPrev["status"] != "confirmation_required" || deletes != 1 {
					t.Fatalf("outcome 2 preview: deletes=%d %s", deletes, replyPrev)
				}
				assertDirFilesUnchanged(t, "preview_then_retry unconfirmed preview", beforePreview, snapshotDirFiles(t, intent.Dir(root)))
				if files := deleteReceiptEntries(t, root); len(files) != 1 {
					t.Fatalf("outcome 2 expected deleting receipt preserved after unconfirmed preview, got %v", files)
				}

				// Outcome 3: confirmed delete retires the refused receipt and sends exactly 1 new DELETE (total 2).
				m3, reply3, bad3 := callNamed(t, fresh(), "vpc_route_delete", deleteArgs(true))
				next3, _ := m3["next_args"].(map[string]any)
				if bad3 || m3["status"] != "deleting" || m3["operation_id"] != zoneOther || m3["next_tool"] != "vpc_operation" || next3["operation_id"] != zoneOther {
					t.Fatalf("outcome 3 retry delete: %s", reply3)
				}
			case "direct_confirmed_retry":
				// Outcomes 2 & 3 in one confirmed call: old receipt is removed from deleting/
				// and excluded from the current delete plan, allowing exactly 1 new DELETE.
				m3, reply3, bad3 := callNamed(t, fresh(), "vpc_route_delete", deleteArgs(true))
				next3, _ := m3["next_args"].(map[string]any)
				if bad3 || m3["status"] != "deleting" || m3["operation_id"] != zoneOther || m3["next_tool"] != "vpc_operation" || next3["operation_id"] != zoneOther {
					t.Fatalf("outcomes 2+3 direct confirmed retry: %s", reply3)
				}
			}

			if deletes != 2 {
				t.Fatalf("expected total deletes=2, got %d", deletes)
			}
			if !sawCleanDirBeforeSecondDelete {
				t.Fatalf("expected old deleting receipt to be gone from disk before second DELETE")
			}
			files := deleteReceiptEntries(t, root)
			if len(files) != 1 {
				t.Fatalf("expected 1 new deleting receipt after second DELETE, got %v", files)
			}
			data, err := os.ReadFile(filepath.Join(networkDeleteDir(root), files[0]))
			if err != nil {
				t.Fatalf("read new deleting receipt: %v", err)
			}
			var saved madeCall
			if err := json.Unmarshal(data, &saved); err != nil || saved.DeleteOperation != zoneOther {
				t.Fatalf("expected new receipt for %s, got %s (%v)", zoneOther, data, err)
			}
		})
	}

	// Race / generation mismatch: if the file in deleting/ changed on disk after
	// snapshot, cleanup must NOT delete the newer generation.
	for _, caller := range []string{"vpc_route_delete", "vpc_operation"} {
		t.Run("generation_mismatch/"+caller, func(t *testing.T) {
			faultToolsIsolate(t)
			root := t.TempDir()
			routeStatus := "ROUTE_STATUS_CREATED"
			deletes := 0
			var receiptPath string
			var replacedBytes []byte

			api := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
				switch {
				case req.Method == http.MethodDelete && req.URL.Path == postPath+"/"+resMine:
					deletes++
					fmt.Fprintf(w, `{"id":%q,"done":false}`, resOther)
				case req.Method == http.MethodGet && req.URL.Path == operationPath+resOther:
					if receiptPath != "" && len(replacedBytes) == 0 {
						raw, err := os.ReadFile(receiptPath)
						if err != nil {
							t.Fatalf("read receipt before swap: %v", err)
						}
						var newer madeCall
						if err := json.Unmarshal(raw, &newer); err != nil {
							t.Fatalf("unmarshal receipt before swap: %v", err)
						}
						newer.DeleteOperation = zoneOther
						newer.DeleteStartedAt++
						replacedBytes, err = json.Marshal(newer)
						if err != nil {
							t.Fatalf("marshal replacement receipt: %v", err)
						}
						if err := os.WriteFile(receiptPath, replacedBytes, 0600); err != nil {
							t.Fatalf("write replacement receipt: %v", err)
						}
					}
					_ = json.NewEncoder(w).Encode(map[string]any{
						"id":         resOther,
						"done":       true,
						"resourceId": resMine,
						"error":      map[string]any{"code": 13, "message": "delete failed"},
					})
				case req.Method == http.MethodGet && req.URL.Path == postPath:
					_ = json.NewEncoder(w).Encode(map[string]any{
						"routes": []map[string]any{{
							"id":     resMine,
							"subnet": "192.0.2.0/24",
							"status": routeStatus,
							"vpcId":  faultVPC,
						}},
					})
				case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/"+faultVPC:
					fmt.Fprintf(w, `{"id":%q,"projectId":%q}`, faultVPC, dbaasProject)
				case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/"+resMine:
					http.Error(w, `{"code":5,"message":"not a VPC"}`, http.StatusNotFound)
				default:
					t.Fatalf("unexpected %s %s", req.Method, req.URL)
				}
				return true
			}}
			fresh := func() *Registry { r := apiFakeRegistry(t, api); r.SetStateDir(root); return r }

			if _, reply1, bad1 := callNamed(t, fresh(), "vpc_route_delete", deleteArgs(true)); bad1 || deletes != 1 {
				t.Fatalf("step 1 delete: deletes=%d %s", deletes, reply1)
			}
			files := deleteReceiptEntries(t, root)
			if len(files) != 1 {
				t.Fatalf("expected 1 receipt after step 1, got %v", files)
			}
			receiptPath = filepath.Join(networkDeleteDir(root), files[0])

			if caller == "vpc_route_delete" {
				m, reply, bad := callNamed(t, fresh(), "vpc_route_delete", deleteArgs(true))
				if !bad || m["reason"] != "CONFIRMATION_REQUIRED" || deletes != 1 {
					t.Fatalf("expected safe stop on generation mismatch without second DELETE, got deletes=%d %s", deletes, reply)
				}
			} else {
				m, reply, bad := callNamed(t, fresh(), "vpc_operation", map[string]any{
					"operation_id": resOther,
					"wait_seconds": 0,
				})
				if bad || m["done"] != true {
					t.Fatalf("poll during generation mismatch: %s", reply)
				}
			}

			if len(replacedBytes) == 0 {
				t.Fatal("test setup error: receipt was not replaced during operation poll")
			}
			stillThere, err := os.ReadFile(receiptPath)
			if err != nil {
				t.Fatalf("replacement receipt was unexpectedly removed: %v", err)
			}
			if !bytes.Equal(stillThere, replacedBytes) {
				t.Fatalf("replacement receipt content changed: got %s, want %s", stillThere, replacedBytes)
			}
		})
	}
}

func TestDeleteForgetMadeOfGuards(t *testing.T) {
	root := t.TempDir()
	journal := intent.Dir(root)
	validName := "0123456789abcdef01234567.json"

	delDir := networkDeleteDir(root)
	otherDir := filepath.Join(journal, "other")
	for _, dir := range []string{delDir, otherDir} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}

	// Regular receipt file in deleting/ is removed.
	validFile := filepath.Join(delDir, validName)
	if err := os.WriteFile(validFile, []byte(`{"ok":true}`), 0600); err != nil {
		t.Fatal(err)
	}
	forgetMadeOf(journal, validFile)
	if _, err := os.Lstat(validFile); !os.IsNotExist(err) {
		t.Fatalf("expected valid deleting receipt to be removed, err=%v", err)
	}

	// File with invalid name in deleting/ must NOT be removed.
	badNameFile := filepath.Join(delDir, "not-a-receipt.json")
	if err := os.WriteFile(badNameFile, []byte(`keep`), 0600); err != nil {
		t.Fatal(err)
	}
	forgetMadeOf(journal, badNameFile)
	if _, err := os.Lstat(badNameFile); err != nil {
		t.Fatalf("non-receipt file in deleting/ must not be removed: %v", err)
	}

	// Regular file with valid receipt name in an unrelated directory must NOT be removed.
	otherFile := filepath.Join(otherDir, validName)
	if err := os.WriteFile(otherFile, []byte(`keep`), 0600); err != nil {
		t.Fatal(err)
	}
	forgetMadeOf(journal, otherFile)
	if _, err := os.Lstat(otherFile); err != nil {
		t.Fatalf("file outside receipt dirs must not be removed: %v", err)
	}

	// Symlink in deleting/ must NOT be removed and its target must stay intact.
	targetFile := filepath.Join(root, "target.txt")
	if err := os.WriteFile(targetFile, []byte(`keep`), 0600); err != nil {
		t.Fatal(err)
	}
	linkFile := filepath.Join(delDir, validName)
	if err := os.Symlink(targetFile, linkFile); err == nil {
		forgetMadeOf(journal, linkFile)
		if info, err := os.Lstat(linkFile); err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("symlink in deleting/ must not be removed: info=%v err=%v", info, err)
		}
		if _, err := os.Stat(targetFile); err != nil {
			t.Fatalf("symlink target must remain intact: %v", err)
		}
	}
}

// Explicit zero gRPC OK status error={"code":0,"message":""} on done=true
// network delete operations must be handled identically to an omitted error
// across delete, direct operation polling, and receipt recovery (DNS record
// and VPC route: retry_delete_absent -> already_deleted, and recreate).
func TestNetworkRetryReadsAcceptedDeleteOutcome_ZeroStatusError(t *testing.T) {
	for _, resource := range []string{"record", "route"} {
		for _, errorMode := range []string{"absent_error", "zero_status_error"} {
			scenarios := []string{"retry_delete_absent", "recreate", "direct_operation_poll"}
			if resource == "record" {
				scenarios = append(scenarios, "sync_delete_wait")
			}
			for _, scenario := range scenarios {
				t.Run(resource+"/"+errorMode+"/"+scenario, func(t *testing.T) {
					faultToolsIsolate(t)
					record := resource == "record"
					postPath := "/v1/vpcs/" + faultVPC + "/routes/static"
					operationPath := "/v1/vpcs/operations/"
					create, remove, opTool := "vpc_route_create", "vpc_route_delete", "vpc_operation"
					createArgs := map[string]any{"vpc_id": faultVPC, "subnet": "192.0.2.3/24", "next_hop_vip_id": resForeign, "confirmed": true}
					deleteArgs := map[string]any{"vpc_id": faultVPC, "route_id": resMine, "confirmed": true}
					if record {
						postPath, operationPath = "/v1/publicRecordsSole", "/v1/operations/"
						create, remove, opTool = "dns_record_create", "dns_record_delete", "dns_operation"
						createArgs = map[string]any{"zone_id": receiptZone, "type": "public", "name": "www", "record_type": "A", "value": "192.0.2.3", "confirmed": true}
						deleteArgs = map[string]any{"record_id": resMine, "type": "public", "wait": scenario == "sync_delete_wait", "confirmed": true}
					}
					root := t.TempDir()
					visible := false
					posts, deletes, polls := 0, 0, 0
					row := map[string]any{"id": resMine}
					if record {
						row["publicZoneId"], row["name"], row["type"] = receiptZone, "www", "A"
					} else {
						row["subnet"] = "192.0.2.0/24"
					}
					api := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
						switch {
						case req.Method == http.MethodPost && req.URL.Path == postPath:
							posts++
							visible = true
							fmt.Fprintf(w, `{"id":%q}`, receiptOperationID)
						case req.Method == http.MethodDelete && req.URL.Path == postPath+"/"+resMine:
							deletes++
							if scenario == "sync_delete_wait" {
								visible = false
							}
							fmt.Fprintf(w, `{"id":%q}`, resOther)
						case req.Method == http.MethodGet && req.URL.Path == operationPath+resOther:
							polls++
							op := map[string]any{
								"id":         resOther,
								"resourceId": resMine,
								"done":       true,
							}
							if errorMode == "zero_status_error" {
								op["error"] = map[string]any{"code": 0, "message": ""}
							}
							_ = json.NewEncoder(w).Encode(op)
						case req.Method == http.MethodGet && req.URL.Path == postPath:
							key := "routes"
							if record {
								key = "records"
							}
							rows := []map[string]any{}
							if visible {
								rows = append(rows, row)
							}
							_ = json.NewEncoder(w).Encode(map[string]any{key: rows})
						case record && req.Method == http.MethodGet && req.URL.Path == postPath+"/"+resMine:
							if visible {
								_ = json.NewEncoder(w).Encode(row)
							} else {
								http.Error(w, `{"code":5,"message":"record not found"}`, http.StatusNotFound)
							}
						case record && req.Method == http.MethodGet && req.URL.Path == "/v1/privateRecordsSole/"+resMine:
							http.Error(w, `{"code":5,"message":"record not found"}`, http.StatusNotFound)
						case !record && req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/"+resMine:
							http.Error(w, `{"code":5,"message":"vpc not found"}`, http.StatusNotFound)
						case req.URL.Path == "/v1/publicZones":
							fmt.Fprintf(w, `{"zones":[{"id":%q,"domain":"east.example."}]}`, receiptZone)
						case req.URL.Path == "/v1/privateZones":
							io.WriteString(w, `{"zones":[]}`)
						case req.URL.Path == "/v1/vpcs/"+faultVPC:
							fmt.Fprintf(w, `{"id":%q,"projectId":%q}`, faultVPC, dbaasProject)
						default:
							t.Fatalf("unexpected %s %s", req.Method, req.URL)
						}
						return true
					}}
					fresh := func() *Registry { r := apiFakeRegistry(t, api); r.SetStateDir(root); return r }
					r := fresh()
					if _, reply, bad := callNamed(t, r, create, createArgs); bad || posts != 1 {
						t.Fatal(reply, posts)
					}

					if scenario == "sync_delete_wait" {
						// Synchronous DNS delete (wait=true): done=true with absent or zero-status error
						// must report deleted and clear the receipt.
						m, reply, bad := callNamed(t, r, remove, deleteArgs)
						if bad || m["status"] != "deleted" || deletes != 1 || polls != 1 || madeFiles(t, r) != 0 {
							t.Fatalf("sync delete: %s, deletes=%d polls=%d receipts=%d", reply, deletes, polls, madeFiles(t, r))
						}
						return
					}

					if m, reply, bad := callNamed(t, r, remove, deleteArgs); bad || deletes != 1 || m["operation_id"] != resOther {
						t.Fatal(reply, deletes)
					}
					r = fresh()
					if scenario == "recreate" || scenario == "direct_operation_poll" {
						r.SetProjectPolicy(projectscope.New([]string{dbaasProject}))
					}
					visible = false

					switch scenario {
					case "retry_delete_absent":
						m, reply, bad := callNamed(t, r, remove, deleteArgs)
						if bad || m["status"] != "already_deleted" || madeFiles(t, r) != 0 || deletes != 1 || polls != 1 {
							t.Fatalf("retry_delete_absent: %s, deletes=%d polls=%d receipts=%d", reply, deletes, polls, madeFiles(t, r))
						}
						if _, reply, bad := callNamed(t, r, create, createArgs); bad || polls != 1 || posts != 2 || deletes != 1 {
							t.Fatalf("recreate after already_deleted: %s, posts=%d deletes=%d polls=%d", reply, posts, deletes, polls)
						}
					case "recreate":
						if _, reply, bad := callNamed(t, r, create, createArgs); bad || polls != 1 || posts != 2 || deletes != 1 {
							t.Fatalf("recreate: %s, posts=%d deletes=%d polls=%d", reply, posts, deletes, polls)
						}
					case "direct_operation_poll":
						// Direct *_operation poll of done=true with zero-status error must clear the receipt.
						if _, reply, bad := callNamed(t, r, opTool, map[string]any{"operation_id": resOther}); bad || polls != 1 || madeFiles(t, r) != 0 {
							t.Fatalf("direct_operation_poll: %s, polls=%d receipts=%d", reply, polls, madeFiles(t, r))
						}
					}
				})
			}
		}
	}
}

func snapshotDirFiles(t *testing.T, root string) map[string][]byte {
	t.Helper()
	snap := make(map[string][]byte)
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == root {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if d.IsDir() {
			snap[rel+"/"] = nil
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		snap[rel] = data
		return nil
	})
	if err != nil && !os.IsNotExist(err) {
		t.Fatalf("snapshot %s: %v", root, err)
	}
	return snap
}

func assertDirFilesUnchanged(t *testing.T, label string, before, after map[string][]byte) {
	t.Helper()
	if !maps.EqualFunc(before, after, bytes.Equal) {
		t.Fatalf("%s mutated local state:\nbefore keys=%v\nafter  keys=%v", label, slices.Sorted(maps.Keys(before)), slices.Sorted(maps.Keys(after)))
	}
}

func callNamedWithCtx(t *testing.T, ctx context.Context, r *Registry, name string, args map[string]any) (map[string]any, string, bool) {
	t.Helper()
	tool, ok := r.Lookup(name)
	if !ok {
		t.Fatalf("tool %q missing", name)
	}
	reply, bad := tool.Handler(ctx, args)
	var m map[string]any
	if err := json.Unmarshal([]byte(reply), &m); err != nil {
		t.Fatalf("%s returned invalid JSON %q: %v", name, reply, err)
	}
	return m, reply, bad
}

func TestDryRunStandaloneVpcRouteReceiptImmutable(t *testing.T) {
	postPath := "/v1/vpcs/" + faultVPC + "/routes/static"
	operationPath := "/v1/vpcs/operations/"
	deleteArgs := func(confirmed bool) map[string]any {
		return map[string]any{"vpc_id": faultVPC, "route_id": resMine, "confirmed": confirmed}
	}

	type scenario struct {
		name              string
		routeStatus       string
		opDone            bool
		opFailed          bool
		readonlyGenDir    bool
		blockGenWithFile  bool
		wantStatus        string
		wantErr           bool
		wantOpID          string
		wantNextTool      string
		verifyNormalRetry bool
	}

	cases := []scenario{
		{
			name:              "refused_standalone_receipt",
			routeStatus:       "ROUTE_STATUS_CREATED",
			opDone:            true,
			opFailed:          true,
			wantStatus:        "confirmation_required",
			wantErr:           true,
			verifyNormalRetry: true,
		},
		{
			name:           "readonly_deleting_gen",
			routeStatus:    "ROUTE_STATUS_CREATED",
			opDone:         true,
			opFailed:       true,
			readonlyGenDir: true,
			wantStatus:     "confirmation_required",
			wantErr:        true,
		},
		{
			name:             "blocked_deleting_gen_file",
			routeStatus:      "ROUTE_STATUS_CREATED",
			opDone:           true,
			opFailed:         true,
			blockGenWithFile: true,
			wantStatus:       "confirmation_required",
			wantErr:          true,
		},
		{
			name:         "pending_operation",
			routeStatus:  "ROUTE_STATUS_DELETING",
			opDone:       false,
			opFailed:     false,
			wantStatus:   "deleting",
			wantErr:      false,
			wantOpID:     resOther,
			wantNextTool: "vpc_operation",
		},
		{
			name:        "terminal_resource_already_deleted",
			routeStatus: "ROUTE_STATUS_DELETED",
			opDone:      true,
			opFailed:    false,
			wantStatus:  "already_deleted",
			wantErr:     false,
		},
		{
			name:        "terminal_resource_refused_operation",
			routeStatus: "ROUTE_STATUS_DELETED",
			opDone:      true,
			opFailed:    true,
			wantStatus:  "already_deleted",
			wantErr:     false,
		},
		{
			name:        "deleting_status_refused_operation",
			routeStatus: "ROUTE_STATUS_DELETING",
			opDone:      true,
			opFailed:    true,
			wantStatus:  "deleting",
			wantErr:     false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			faultToolsIsolate(t)
			root := t.TempDir()
			routeStatus := "ROUTE_STATUS_CREATED"
			opDone := false
			opFailed := false
			deletes := 0

			api := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
				switch {
				case req.Method == http.MethodDelete && req.URL.Path == postPath+"/"+resMine:
					deletes++
					op := resOther
					if deletes > 1 {
						op = zoneOther
					}
					routeStatus = "ROUTE_STATUS_DELETING"
					fmt.Fprintf(w, `{"id":%q,"done":false,"resourceId":%q}`, op, resMine)
				case req.Method == http.MethodGet && req.URL.Path == operationPath+resOther:
					op := map[string]any{"id": resOther, "done": opDone, "resourceId": resMine}
					if opFailed {
						op["error"] = map[string]any{"code": 13, "message": "delete failed"}
					}
					_ = json.NewEncoder(w).Encode(op)
				case req.Method == http.MethodGet && req.URL.Path == postPath:
					_ = json.NewEncoder(w).Encode(map[string]any{
						"routes": []map[string]any{{
							"id":     resMine,
							"subnet": "192.0.2.0/24",
							"status": routeStatus,
							"vpcId":  faultVPC,
						}},
					})
				case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/"+faultVPC:
					fmt.Fprintf(w, `{"id":%q,"projectId":%q}`, faultVPC, dbaasProject)
				case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/"+resMine:
					http.Error(w, `{"code":5,"message":"not a VPC"}`, http.StatusNotFound)
				default:
					t.Fatalf("unexpected %s %s", req.Method, req.URL)
				}
				return true
			}}
			fresh := func() *Registry { r := apiFakeRegistry(t, api); r.SetStateDir(root); return r }

			// Step 1: create standalone delete receipt via confirmed DELETE.
			m1, reply1, bad1 := callNamed(t, fresh(), "vpc_route_delete", deleteArgs(true))
			if bad1 || m1["status"] != "deleting" || m1["operation_id"] != resOther || deletes != 1 {
				t.Fatalf("step 1 delete: deletes=%d %s", deletes, reply1)
			}
			if files := deleteReceiptEntries(t, root); len(files) != 1 {
				t.Fatalf("step 1 expected 1 deleting receipt, got %v", files)
			}

			// Transition to target test state.
			routeStatus = tc.routeStatus
			opDone = tc.opDone
			opFailed = tc.opFailed

			genDir := standaloneDeleteGenDir(intent.Dir(root))
			if tc.blockGenWithFile {
				if err := os.RemoveAll(genDir); err != nil {
					t.Fatalf("remove deleting-gen dir: %v", err)
				}
				if err := os.WriteFile(genDir, []byte("blocked"), 0o600); err != nil {
					t.Fatalf("write deleting-gen blocker file: %v", err)
				}
			}
			if tc.readonlyGenDir && config.PermissionsEnforced() && os.Geteuid() != 0 {
				if err := os.Chmod(genDir, 0o500); err != nil {
					t.Fatalf("chmod deleting-gen read-only: %v", err)
				}
				t.Cleanup(func() { _ = os.Chmod(genDir, 0o700) })
			}

			before := snapshotDirFiles(t, intent.Dir(root))

			// Step 2: dry-run preview must not mutate receipts, generation, or journal, and must send 0 additional DELETEs.
			dryCtx := WithCaller(context.Background(), &Caller{DryRun: true})
			mDry, replyDry, badDry := callNamedWithCtx(t, dryCtx, fresh(), "vpc_route_delete", deleteArgs(false))
			if badDry != tc.wantErr || mDry["status"] != tc.wantStatus {
				t.Fatalf("dry-run: bad=%v status=%v (want bad=%v status=%s): %s", badDry, mDry["status"], tc.wantErr, tc.wantStatus, replyDry)
			}
			if tc.wantOpID != "" {
				nextDry, _ := mDry["next_args"].(map[string]any)
				if mDry["operation_id"] != tc.wantOpID || mDry["next_tool"] != tc.wantNextTool || nextDry["operation_id"] != tc.wantOpID {
					t.Fatalf("dry-run pending operation lost fields: %s", replyDry)
				}
			}
			if deletes != 1 {
				t.Fatalf("dry-run sent extra DELETE: deletes=%d, want 1", deletes)
			}
			after := snapshotDirFiles(t, intent.Dir(root))
			assertDirFilesUnchanged(t, "dry-run "+tc.name, before, after)

			if tc.verifyNormalRetry {
				// Unconfirmed MCP preview must leave receipts and generation counters untouched with 0 additional DELETEs.
				beforePrev := snapshotDirFiles(t, intent.Dir(root))
				mPrev, replyPrev, badPrev := callNamed(t, fresh(), "vpc_route_delete", deleteArgs(false))
				if !badPrev || mPrev["status"] != "confirmation_required" || deletes != 1 {
					t.Fatalf("normal preview: deletes=%d %s", deletes, replyPrev)
				}
				assertDirFilesUnchanged(t, "unconfirmed preview "+tc.name, beforePrev, snapshotDirFiles(t, intent.Dir(root)))
				if files := deleteReceiptEntries(t, root); len(files) != 1 {
					t.Fatalf("normal preview expected refused receipt preserved on disk, got %v", files)
				}

				// Subsequent confirmed delete retires the refused receipt, sends 1 new DELETE, and stores the new receipt.
				mRetry, replyRetry, badRetry := callNamed(t, fresh(), "vpc_route_delete", deleteArgs(true))
				nextRetry, _ := mRetry["next_args"].(map[string]any)
				if badRetry || mRetry["status"] != "deleting" || mRetry["operation_id"] != zoneOther ||
					mRetry["next_tool"] != "vpc_operation" || nextRetry["operation_id"] != zoneOther || deletes != 2 {
					t.Fatalf("confirmed retry: deletes=%d %s", deletes, replyRetry)
				}
			}
		})
	}
}

type fileTreeEntry struct {
	isDir   bool
	mode    os.FileMode
	size    int64
	modTime time.Time
	sha256  string
	data    []byte
}

func snapshotDirTree(t *testing.T, root string) map[string]fileTreeEntry {
	t.Helper()
	snap := make(map[string]fileTreeEntry)
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == root {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if d.IsDir() {
			snap[rel+"/"] = fileTreeEntry{
				isDir:   true,
				mode:    info.Mode(),
				modTime: info.ModTime(),
			}
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(data)
		snap[rel] = fileTreeEntry{
			mode:    info.Mode(),
			size:    info.Size(),
			modTime: info.ModTime(),
			sha256:  hex.EncodeToString(sum[:]),
			data:    data,
		}
		return nil
	})
	if err != nil && !os.IsNotExist(err) {
		t.Fatalf("snapshot tree %s: %v", root, err)
	}
	return snap
}

func assertDirTreeUnchanged(t *testing.T, label string, before, after map[string]fileTreeEntry) {
	t.Helper()
	if len(before) != len(after) {
		t.Fatalf("%s changed file set:\nbefore=%v\nafter =%v", label, slices.Sorted(maps.Keys(before)), slices.Sorted(maps.Keys(after)))
	}
	for k, bv := range before {
		av, ok := after[k]
		if !ok {
			t.Fatalf("%s removed entry %q", label, k)
		}
		if bv.isDir != av.isDir || bv.mode != av.mode || bv.size != av.size || !bv.modTime.Equal(av.modTime) ||
			bv.sha256 != av.sha256 || !bytes.Equal(bv.data, av.data) {
			t.Fatalf("%s modified entry %q:\nbefore={dir:%v mode:%v size:%d mtime:%s sha256:%s data:%q}\nafter ={dir:%v mode:%v size:%d mtime:%s sha256:%s data:%q}",
				label, k,
				bv.isDir, bv.mode, bv.size, bv.modTime.UTC().Format(time.RFC3339Nano), bv.sha256, bv.data,
				av.isDir, av.mode, av.size, av.modTime.UTC().Format(time.RFC3339Nano), av.sha256, av.data)
		}
	}
}

func TestNetworkDeletePreviewImmutableReceipts(t *testing.T) {
	t.Run("vpc_route_delete/after_delete_202", func(t *testing.T) {
		postPath := "/v1/vpcs/" + faultVPC + "/routes/static"
		operationPath := "/v1/vpcs/operations/"

		cases := []struct {
			name         string
			routeAbsent  bool
			routeStatus  string
			opDone       bool
			opFailed     bool
			wantStatus   string
			wantErr      bool
			settleOnYes  bool
			wantOpID     string
			wantNextTool string
		}{
			{
				name:        "absent_op_succeeded",
				routeAbsent: true,
				opDone:      true,
				wantStatus:  "already_deleted",
				settleOnYes: true,
			},
			{
				name:        "deleted_status_op_succeeded",
				routeStatus: "ROUTE_STATUS_DELETED",
				opDone:      true,
				wantStatus:  "already_deleted",
				settleOnYes: true,
			},
			{
				name:        "absent_op_refused",
				routeAbsent: true,
				opDone:      true,
				opFailed:    true,
				wantStatus:  "already_deleted",
				settleOnYes: true,
			},
			{
				name:        "deleted_status_op_refused",
				routeStatus: "ROUTE_STATUS_DELETED",
				opDone:      true,
				opFailed:    true,
				wantStatus:  "already_deleted",
				settleOnYes: true,
			},
			{
				name:         "deleting_status_op_pending",
				routeStatus:  "ROUTE_STATUS_DELETING",
				opDone:       false,
				wantStatus:   "deleting",
				wantOpID:     resOther,
				wantNextTool: "vpc_operation",
			},
			{
				name:        "deleting_status_op_refused",
				routeStatus: "ROUTE_STATUS_DELETING",
				opDone:      true,
				opFailed:    true,
				wantStatus:  "deleting",
			},
			{
				name:        "live_op_refused",
				routeStatus: "ROUTE_STATUS_CREATED",
				opDone:      true,
				opFailed:    true,
				wantStatus:  "confirmation_required",
				wantErr:     true,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				faultToolsIsolate(t)
				root := t.TempDir()
				routeAbsent := false
				routeStatus := "ROUTE_STATUS_CREATED"
				opDone := false
				opFailed := false
				deletes := 0

				api := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
					switch {
					case req.Method == http.MethodDelete && req.URL.Path == postPath+"/"+resMine:
						deletes++
						routeStatus = "ROUTE_STATUS_DELETING"
						w.WriteHeader(http.StatusAccepted)
						fmt.Fprintf(w, `{"id":%q,"done":false,"resourceId":%q}`, resOther, resMine)
					case req.Method == http.MethodGet && req.URL.Path == operationPath+resOther:
						op := map[string]any{"id": resOther, "done": opDone, "resourceId": resMine}
						if opFailed {
							op["error"] = map[string]any{"code": 13, "message": "delete failed"}
						}
						_ = json.NewEncoder(w).Encode(op)
					case req.Method == http.MethodGet && req.URL.Path == postPath:
						routes := []map[string]any{}
						if !routeAbsent {
							routes = append(routes, map[string]any{
								"id":     resMine,
								"subnet": "192.0.2.0/24",
								"status": routeStatus,
								"vpcId":  faultVPC,
							})
						}
						_ = json.NewEncoder(w).Encode(map[string]any{"routes": routes})
					case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/"+faultVPC:
						fmt.Fprintf(w, `{"id":%q,"projectId":%q}`, faultVPC, dbaasProject)
					case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/"+resMine:
						http.Error(w, `{"code":5,"message":"not a VPC"}`, http.StatusNotFound)
					default:
						t.Fatalf("unexpected %s %s", req.Method, req.URL)
					}
					return true
				}}
				fresh := func() *Registry { r := apiFakeRegistry(t, api); r.SetStateDir(root); return r }

				// Seed standalone delete receipt and generation counter via confirmed DELETE 202.
				m1, reply1, bad1 := callNamed(t, fresh(), "vpc_route_delete", map[string]any{
					"vpc_id": faultVPC, "route_id": resMine, "confirmed": true,
				})
				if bad1 || m1["status"] != "deleting" || m1["operation_id"] != resOther || deletes != 1 {
					t.Fatalf("seed delete: deletes=%d %s", deletes, reply1)
				}
				delDir := networkDeleteDir(root)
				genDir := standaloneDeleteGenDir(intent.Dir(root))
				if files := deleteReceiptEntries(t, root); len(files) != 1 {
					t.Fatalf("expected 1 receipt after seed delete, got %v", files)
				}

				routeAbsent = tc.routeAbsent
				routeStatus = tc.routeStatus
				opDone = tc.opDone
				opFailed = tc.opFailed

				beforeDel := snapshotDirTree(t, delDir)
				beforeGen := snapshotDirTree(t, genDir)
				beforeAll := snapshotDirFiles(t, intent.Dir(root))

				previewCalls := []struct {
					label string
					ctx   context.Context
					args  map[string]any
				}{
					{
						label: "mcp_confirmed_false",
						ctx:   context.Background(),
						args:  map[string]any{"vpc_id": faultVPC, "route_id": resMine, "confirmed": false},
					},
					{
						label: "mcp_confirmed_omitted",
						ctx:   context.Background(),
						args:  map[string]any{"vpc_id": faultVPC, "route_id": resMine},
					},
					{
						label: "cli_dry_run",
						ctx:   WithCaller(context.Background(), &Caller{DryRun: true}),
						args:  map[string]any{"vpc_id": faultVPC, "route_id": resMine},
					},
					{
						label: "cli_unconfirmed",
						ctx:   WithCaller(context.Background(), &Caller{Yes: false, DryRun: false}),
						args:  map[string]any{"vpc_id": faultVPC, "route_id": resMine},
					},
				}

				for _, pc := range previewCalls {
					m, reply, bad := callNamedWithCtx(t, pc.ctx, fresh(), "vpc_route_delete", pc.args)
					if bad != tc.wantErr || m["status"] != tc.wantStatus {
						t.Fatalf("%s: bad=%v status=%v (want bad=%v status=%s): %s", pc.label, bad, m["status"], tc.wantErr, tc.wantStatus, reply)
					}
					if tc.wantOpID != "" && (m["operation_id"] != tc.wantOpID || m["next_tool"] != tc.wantNextTool) {
						t.Fatalf("%s: expected operation_id=%s next_tool=%s, got %s", pc.label, tc.wantOpID, tc.wantNextTool, reply)
					}
					if deletes != 1 {
						t.Fatalf("%s sent extra DELETE: deletes=%d, want 1", pc.label, deletes)
					}
					assertDirTreeUnchanged(t, pc.label+" deleting/", beforeDel, snapshotDirTree(t, delDir))
					assertDirTreeUnchanged(t, pc.label+" deleting-gen/", beforeGen, snapshotDirTree(t, genDir))
					assertDirFilesUnchanged(t, pc.label+" intents/", beforeAll, snapshotDirFiles(t, intent.Dir(root)))
				}

				if tc.settleOnYes {
					// Confirmed call (confirmed=true) is allowed to retire the receipt.
					mConf, replyConf, badConf := callNamed(t, fresh(), "vpc_route_delete", map[string]any{
						"vpc_id": faultVPC, "route_id": resMine, "confirmed": true,
					})
					if badConf || mConf["status"] != "already_deleted" || deletes != 1 {
						t.Fatalf("confirmed settle: deletes=%d %s", deletes, replyConf)
					}
					if files := deleteReceiptEntries(t, root); len(files) != 0 {
						t.Fatalf("expected receipt retired on confirmed=true, got %v", files)
					}
				}
			})
		}
	})

	t.Run("vpc_route_delete/after_interrupted_delete", func(t *testing.T) {
		postPath := "/v1/vpcs/" + faultVPC + "/routes/static"

		cases := []struct {
			name        string
			routeAbsent bool
			routeStatus string
			wantStatus  string
			wantErr     bool
			settleOnYes bool
		}{
			{
				name:        "absent",
				routeAbsent: true,
				wantStatus:  "already_deleted",
				settleOnYes: true,
			},
			{
				name:        "deleted_status",
				routeStatus: "ROUTE_STATUS_DELETED",
				wantStatus:  "already_deleted",
				settleOnYes: true,
			},
			{
				name:        "deleting_status",
				routeStatus: "ROUTE_STATUS_DELETING",
				wantStatus:  "deleting",
			},
			{
				name:        "live",
				routeStatus: "ROUTE_STATUS_CREATED",
				wantStatus:  "confirmation_required",
				wantErr:     true,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				faultToolsIsolate(t)
				root := t.TempDir()
				routeAbsent := false
				routeStatus := "ROUTE_STATUS_CREATED"
				deletes := 0

				api := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
					switch {
					case req.Method == http.MethodDelete && req.URL.Path == postPath+"/"+resMine:
						deletes++
						http.Error(w, `{"code":14,"message":"upstream unavailable"}`, http.StatusServiceUnavailable)
					case req.Method == http.MethodGet && req.URL.Path == postPath:
						routes := []map[string]any{}
						if !routeAbsent {
							routes = append(routes, map[string]any{
								"id":     resMine,
								"subnet": "192.0.2.0/24",
								"status": routeStatus,
								"vpcId":  faultVPC,
							})
						}
						_ = json.NewEncoder(w).Encode(map[string]any{"routes": routes})
					case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/"+faultVPC:
						fmt.Fprintf(w, `{"id":%q,"projectId":%q}`, faultVPC, dbaasProject)
					case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/"+resMine:
						http.Error(w, `{"code":5,"message":"not a VPC"}`, http.StatusNotFound)
					default:
						t.Fatalf("unexpected %s %s", req.Method, req.URL)
					}
					return true
				}}
				fresh := func() *Registry { r := apiFakeRegistry(t, api); r.SetStateDir(root); return r }

				// Seed standalone receipt left behind by an interrupted/unknown DELETE (HTTP 503).
				_, reply1, bad1 := callNamed(t, fresh(), "vpc_route_delete", map[string]any{
					"vpc_id": faultVPC, "route_id": resMine, "confirmed": true,
				})
				if !bad1 || deletes != 1 {
					t.Fatalf("seed interrupted delete: deletes=%d bad=%v %s", deletes, bad1, reply1)
				}
				delDir := networkDeleteDir(root)
				genDir := standaloneDeleteGenDir(intent.Dir(root))
				files := deleteReceiptEntries(t, root)
				if len(files) != 1 {
					t.Fatalf("expected 1 receipt after interrupted delete, got %v", files)
				}
				rawReceipt, err := os.ReadFile(filepath.Join(delDir, files[0]))
				if err != nil {
					t.Fatalf("read receipt: %v", err)
				}
				var mc madeCall
				if err := json.Unmarshal(rawReceipt, &mc); err != nil || mc.DeleteSender != deleteReturnedUnknown {
					t.Fatalf("expected DeleteSender=%q in receipt, got %s (%v)", deleteReturnedUnknown, rawReceipt, err)
				}

				routeAbsent = tc.routeAbsent
				routeStatus = tc.routeStatus

				beforeDel := snapshotDirTree(t, delDir)
				beforeGen := snapshotDirTree(t, genDir)
				beforeAll := snapshotDirFiles(t, intent.Dir(root))

				previewCalls := []struct {
					label string
					ctx   context.Context
					args  map[string]any
				}{
					{
						label: "mcp_confirmed_false",
						ctx:   context.Background(),
						args:  map[string]any{"vpc_id": faultVPC, "route_id": resMine, "confirmed": false},
					},
					{
						label: "cli_dry_run",
						ctx:   WithCaller(context.Background(), &Caller{DryRun: true}),
						args:  map[string]any{"vpc_id": faultVPC, "route_id": resMine},
					},
					{
						label: "cli_unconfirmed",
						ctx:   WithCaller(context.Background(), &Caller{Yes: false, DryRun: false}),
						args:  map[string]any{"vpc_id": faultVPC, "route_id": resMine},
					},
				}

				for _, pc := range previewCalls {
					m, reply, bad := callNamedWithCtx(t, pc.ctx, fresh(), "vpc_route_delete", pc.args)
					if bad != tc.wantErr || m["status"] != tc.wantStatus {
						t.Fatalf("%s: bad=%v status=%v (want bad=%v status=%s): %s", pc.label, bad, m["status"], tc.wantErr, tc.wantStatus, reply)
					}
					if deletes != 1 {
						t.Fatalf("%s sent extra DELETE: deletes=%d, want 1", pc.label, deletes)
					}
					assertDirTreeUnchanged(t, pc.label+" deleting/", beforeDel, snapshotDirTree(t, delDir))
					assertDirTreeUnchanged(t, pc.label+" deleting-gen/", beforeGen, snapshotDirTree(t, genDir))
					assertDirFilesUnchanged(t, pc.label+" intents/", beforeAll, snapshotDirFiles(t, intent.Dir(root)))
				}

				if tc.settleOnYes {
					// CLI --yes without --dry-run on already_deleted is confirmed and may retire the receipt.
					yesCtx := WithCaller(context.Background(), &Caller{Yes: true, DryRun: false})
					mYes, replyYes, badYes := callNamedWithCtx(t, yesCtx, fresh(), "vpc_route_delete", map[string]any{
						"vpc_id": faultVPC, "route_id": resMine,
					})
					if badYes || mYes["status"] != "already_deleted" || deletes != 1 {
						t.Fatalf("cli --yes settle: deletes=%d %s", deletes, replyYes)
					}
					if remaining := deleteReceiptEntries(t, root); len(remaining) != 0 {
						t.Fatalf("expected receipt retired on CLI --yes already_deleted, got %v", remaining)
					}
				}
			})
		}
	})

	t.Run("all_network_delete_tools", func(t *testing.T) {
		const (
			sgID   = "66666666-6666-4666-8666-666666666666"
			ruleID = "77777777-7777-4777-8777-777777777777"
			fipIP  = "203.0.113.55"
		)

		type toolCase struct {
			tool       string
			state      string
			args       map[string]any
			wantStatus string
			wantErr    bool
			rt         http.RoundTripper
		}

		makeRT := func(fn func(r *http.Request) (*http.Response, error)) http.RoundTripper {
			return roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodDelete || r.Method == http.MethodPost || r.Method == http.MethodPut {
					t.Errorf("unexpected write %s %s during preview", r.Method, r.URL.Path)
					return jsonResponse(http.StatusConflict, `{"message":"unexpected write"}`), nil
				}
				return fn(r)
			})
		}

		cases := []toolCase{
			// 1. vpc_delete
			{
				tool: "vpc_delete", state: "absent",
				args:       map[string]any{"id": faultVPC},
				wantStatus: "already_deleted",
				rt: makeRT(func(r *http.Request) (*http.Response, error) {
					return jsonResponse(http.StatusNotFound, `{"code":5,"message":"not found"}`), nil
				}),
			},
			{
				tool: "vpc_delete", state: "deleted",
				args:       map[string]any{"id": faultVPC},
				wantStatus: "already_deleted",
				rt: makeRT(func(r *http.Request) (*http.Response, error) {
					return jsonResponse(http.StatusOK, map[string]any{"id": faultVPC, "name": "v", "status": "DELETED", "projectId": dbaasProject}), nil
				}),
			},
			{
				tool: "vpc_delete", state: "deleting",
				args:       map[string]any{"id": faultVPC},
				wantStatus: "deleting",
				rt: makeRT(func(r *http.Request) (*http.Response, error) {
					return jsonResponse(http.StatusOK, map[string]any{"id": faultVPC, "name": "v", "status": "DELETING", "projectId": dbaasProject}), nil
				}),
			},
			{
				tool: "vpc_delete", state: "live",
				args:       map[string]any{"id": faultVPC},
				wantStatus: "confirmation_required", wantErr: true,
				rt: makeRT(func(r *http.Request) (*http.Response, error) {
					return jsonResponse(http.StatusOK, map[string]any{"id": faultVPC, "name": "v", "status": "ACTIVE", "projectId": dbaasProject}), nil
				}),
			},
			// 2. subnet_delete
			{
				tool: "subnet_delete", state: "absent",
				args:       map[string]any{"subnet_id": resMine},
				wantStatus: "already_deleted",
				rt: makeRT(func(r *http.Request) (*http.Response, error) {
					return jsonResponse(http.StatusNotFound, `{"message":"not found"}`), nil
				}),
			},
			{
				tool: "subnet_delete", state: "deleted",
				args:       map[string]any{"subnet_id": resMine},
				wantStatus: "already_deleted",
				rt: makeRT(func(r *http.Request) (*http.Response, error) {
					return jsonResponse(http.StatusOK, map[string]any{"id": resMine, "name": "sub", "state": "deleted", "can_delete": true}), nil
				}),
			},
			{
				tool: "subnet_delete", state: "deleting",
				args:       map[string]any{"subnet_id": resMine},
				wantStatus: "deleting",
				rt: makeRT(func(r *http.Request) (*http.Response, error) {
					return jsonResponse(http.StatusOK, map[string]any{"id": resMine, "name": "sub", "state": "deleting", "can_delete": true}), nil
				}),
			},
			{
				tool: "subnet_delete", state: "live",
				args:       map[string]any{"subnet_id": resMine},
				wantStatus: "confirmation_required", wantErr: true,
				rt: makeRT(func(r *http.Request) (*http.Response, error) {
					return jsonResponse(http.StatusOK, map[string]any{"id": resMine, "name": "sub", "state": "created", "can_delete": true}), nil
				}),
			},
			// 3. release_floating_ip
			{
				tool: "release_floating_ip", state: "absent",
				args:       map[string]any{"id": resMine},
				wantStatus: "already_deleted",
				rt: makeRT(func(r *http.Request) (*http.Response, error) {
					return jsonResponse(http.StatusNotFound, `{"message":"not found"}`), nil
				}),
			},
			{
				tool: "release_floating_ip", state: "deleted",
				args:       map[string]any{"id": resMine},
				wantStatus: "already_deleted",
				rt: makeRT(func(r *http.Request) (*http.Response, error) {
					return jsonResponse(http.StatusOK, map[string]any{"id": resMine, "ip_address": fipIP, "state": "deleted", "project_id": dbaasProject}), nil
				}),
			},
			{
				tool: "release_floating_ip", state: "deleting",
				args:       map[string]any{"id": resMine},
				wantStatus: "deleting",
				rt: makeRT(func(r *http.Request) (*http.Response, error) {
					return jsonResponse(http.StatusOK, map[string]any{"id": resMine, "ip_address": fipIP, "state": "deleting", "project_id": dbaasProject}), nil
				}),
			},
			{
				tool: "release_floating_ip", state: "live",
				args:       map[string]any{"id": resMine},
				wantStatus: "confirmation_required", wantErr: true,
				rt: makeRT(func(r *http.Request) (*http.Response, error) {
					return jsonResponse(http.StatusOK, map[string]any{"id": resMine, "ip_address": fipIP, "state": "created", "project_id": dbaasProject}), nil
				}),
			},
			// 4. sg_rule_delete
			{
				tool: "sg_rule_delete", state: "absent",
				args:       map[string]any{"security_group": sgID, "rule_id": ruleID},
				wantStatus: "already_deleted",
				rt: makeRT(func(r *http.Request) (*http.Response, error) {
					switch r.URL.Path {
					case "/api/v1/security-groups":
						return jsonResponse(http.StatusOK, map[string]any{
							"items": []any{map[string]any{"id": sgID, "name": "web-sg", "project_id": dbaasProject}},
							"total": 1,
						}), nil
					case "/api/v1/security-groups/" + sgID + "/rules":
						return jsonResponse(http.StatusOK, map[string]any{"items": []any{}, "total": 0}), nil
					default:
						return jsonResponse(http.StatusOK, map[string]any{"items": []any{}, "total": 0}), nil
					}
				}),
			},
			{
				tool: "sg_rule_delete", state: "deleted",
				args:       map[string]any{"security_group": sgID, "rule_id": ruleID},
				wantStatus: "already_deleted",
				rt: makeRT(func(r *http.Request) (*http.Response, error) {
					switch r.URL.Path {
					case "/api/v1/security-groups":
						return jsonResponse(http.StatusOK, map[string]any{
							"items": []any{map[string]any{"id": sgID, "name": "web-sg", "project_id": dbaasProject}},
							"total": 1,
						}), nil
					case "/api/v1/security-groups/" + sgID + "/rules":
						return jsonResponse(http.StatusOK, map[string]any{
							"items": []any{map[string]any{"id": ruleID, "direction": "ingress", "ether_type": "IPv4", "ip_protocol": "tcp", "port_range": "80", "remote_ip_prefix": "0.0.0.0/0", "state": "deleted"}},
							"total": 1,
						}), nil
					default:
						return jsonResponse(http.StatusOK, map[string]any{"items": []any{}, "total": 0}), nil
					}
				}),
			},
			{
				tool: "sg_rule_delete", state: "deleting",
				args:       map[string]any{"security_group": sgID, "rule_id": ruleID},
				wantStatus: "deleting",
				rt: makeRT(func(r *http.Request) (*http.Response, error) {
					switch r.URL.Path {
					case "/api/v1/security-groups":
						return jsonResponse(http.StatusOK, map[string]any{
							"items": []any{map[string]any{"id": sgID, "name": "web-sg", "project_id": dbaasProject}},
							"total": 1,
						}), nil
					case "/api/v1/security-groups/" + sgID + "/rules":
						return jsonResponse(http.StatusOK, map[string]any{
							"items": []any{map[string]any{"id": ruleID, "direction": "ingress", "ether_type": "IPv4", "ip_protocol": "tcp", "port_range": "80", "remote_ip_prefix": "0.0.0.0/0", "state": "deleting"}},
							"total": 1,
						}), nil
					default:
						return jsonResponse(http.StatusOK, map[string]any{"items": []any{}, "total": 0}), nil
					}
				}),
			},
			{
				tool: "sg_rule_delete", state: "live",
				args:       map[string]any{"security_group": sgID, "rule_id": ruleID},
				wantStatus: "confirmation_required", wantErr: true,
				rt: makeRT(func(r *http.Request) (*http.Response, error) {
					switch r.URL.Path {
					case "/api/v1/security-groups":
						return jsonResponse(http.StatusOK, map[string]any{
							"items": []any{map[string]any{"id": sgID, "name": "web-sg", "project_id": dbaasProject}},
							"total": 1,
						}), nil
					case "/api/v1/security-groups/" + sgID + "/rules":
						return jsonResponse(http.StatusOK, map[string]any{
							"items": []any{map[string]any{"id": ruleID, "direction": "ingress", "ether_type": "IPv4", "ip_protocol": "tcp", "port_range": "80", "remote_ip_prefix": "0.0.0.0/0", "state": "created"}},
							"total": 1,
						}), nil
					default:
						return jsonResponse(http.StatusOK, map[string]any{"items": []any{}, "total": 0}), nil
					}
				}),
			},
			// 5. vpc_route_delete
			{
				tool: "vpc_route_delete", state: "absent",
				args:       map[string]any{"vpc_id": faultVPC, "route_id": resMine},
				wantStatus: "already_deleted",
				rt: makeRT(func(r *http.Request) (*http.Response, error) {
					switch r.URL.Path {
					case "/v1/vpcs/" + faultVPC:
						return jsonResponse(http.StatusOK, map[string]any{"id": faultVPC, "projectId": dbaasProject}), nil
					case "/v1/vpcs/" + faultVPC + "/routes/static":
						return jsonResponse(http.StatusOK, map[string]any{"routes": []any{}}), nil
					default:
						return jsonResponse(http.StatusNotFound, `{"code":5,"message":"not found"}`), nil
					}
				}),
			},
			{
				tool: "vpc_route_delete", state: "deleted",
				args:       map[string]any{"vpc_id": faultVPC, "route_id": resMine},
				wantStatus: "already_deleted",
				rt: makeRT(func(r *http.Request) (*http.Response, error) {
					switch r.URL.Path {
					case "/v1/vpcs/" + faultVPC:
						return jsonResponse(http.StatusOK, map[string]any{"id": faultVPC, "projectId": dbaasProject}), nil
					case "/v1/vpcs/" + faultVPC + "/routes/static":
						return jsonResponse(http.StatusOK, map[string]any{
							"routes": []any{map[string]any{"id": resMine, "subnet": "192.0.2.0/24", "status": "ROUTE_STATUS_DELETED"}},
						}), nil
					default:
						return jsonResponse(http.StatusNotFound, `{"code":5,"message":"not found"}`), nil
					}
				}),
			},
			// 6. snat_delete (uses networkDeletePlan)
			{
				tool: "snat_delete", state: "absent",
				args:       map[string]any{"id": resMine},
				wantStatus: "already_deleted",
				rt: makeRT(func(r *http.Request) (*http.Response, error) {
					return jsonResponse(http.StatusOK, map[string]any{"items": []any{}, "total": 0}), nil
				}),
			},
			{
				tool: "snat_delete", state: "deleted",
				args:       map[string]any{"id": resMine},
				wantStatus: "already_deleted",
				rt: makeRT(func(r *http.Request) (*http.Response, error) {
					return jsonResponse(http.StatusOK, map[string]any{
						"items": []any{map[string]any{"id": resMine, "name": "gw", "state": "deleted", "availability_zone": map[string]any{"id": zoneOther}}},
						"total": 1,
					}), nil
				}),
			},
			// 7. dns_record_delete (uses networkDeletePlan)
			{
				tool: "dns_record_delete", state: "absent",
				args:       map[string]any{"record_id": resMine, "type": "public"},
				wantStatus: "already_deleted",
				rt: makeRT(func(r *http.Request) (*http.Response, error) {
					switch r.URL.Path {
					case "/v1/publicZones":
						return jsonResponse(http.StatusOK, map[string]any{
							"zones": []any{map[string]any{"id": receiptZone, "domain": "east.example."}},
						}), nil
					case "/v1/publicRecordsSole":
						return jsonResponse(http.StatusOK, map[string]any{"records": []any{}}), nil
					default:
						return jsonResponse(http.StatusNotFound, `{"code":5,"message":"not found"}`), nil
					}
				}),
			},
		}

		for _, tc := range cases {
			t.Run(tc.tool+"/"+tc.state, func(t *testing.T) {
				faultToolsIsolate(t)
				root := t.TempDir()
				delDir := networkDeleteDir(root)
				genDir := standaloneDeleteGenDir(intent.Dir(root))
				if err := os.MkdirAll(delDir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(genDir, 0o700); err != nil {
					t.Fatal(err)
				}

				// Seed a valid signed standalone deleting receipt and generation counter so any
				// unintended mutation or retirement by preview calls is immediately caught.
				rSeed := newDeleteRegressionRegistry(t, tc.rt, root)
				eng, err := rSeed.engineFor(context.Background(), nil)
				if err != nil {
					t.Fatalf("seed engine: %v", err)
				}
				seedMC := madeCall{
					Tool:            "vpc_route_create",
					Target:          "vpc_id=" + faultVPC,
					ProjectID:       eng.Config.ProjectID,
					Key:             eng.Maker(),
					KeyFingerprint:  makerFingerprint(eng),
					ID:              resMine,
					DeleteStartedAt: time.Now().Add(-time.Minute).UnixNano(),
					DeleteSender:    deleteReturnedUnknown,
					StartedAt:       time.Now().Add(-time.Minute),
				}
				seedMC.DeleteMAC = seedMC.deleteMAC(eng)
				seedKey := standaloneDeleteKey(seedMC.Tool, seedMC.ProjectID, seedMC.Target, seedMC.ID)
				seedJSON, err := json.Marshal(seedMC)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(delDir, seedKey), seedJSON, 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(standaloneDeleteGenFile(intent.Dir(root), seedKey), []byte("2"), 0o600); err != nil {
					t.Fatal(err)
				}

				// For snat_delete / dns_record_delete, also seed a matching signed receipt that
				// a confirmed already_deleted call would retire, proving preview keeps it intact.
				madeDir := MadeDir(root)
				obsDir := readyGatewayDir(root)
				var expectedRetireFile string
				if tc.tool == "snat_delete" || tc.tool == "dns_record_delete" {
					var targetDir string
					var madeMC madeCall
					if tc.tool == "snat_delete" {
						targetDir = obsDir
						madeMC = madeCall{
							Tool:           "snat_create",
							Name:           "gw",
							Target:         "availability_zone_id=" + zoneOther,
							ProjectID:      eng.Config.ProjectID,
							Key:            eng.Maker(),
							KeyFingerprint: makerFingerprint(eng),
							ID:             resMine,
							StartedAt:      time.Now().Add(-time.Minute),
						}
					} else {
						targetDir = madeDir
						madeMC = madeCall{
							Tool:            "dns_record_create",
							Name:            "www\x00a",
							Target:          "zone_id=" + receiptZone,
							ProjectID:       eng.Config.ProjectID,
							Key:             eng.Maker(),
							KeyFingerprint:  makerFingerprint(eng),
							ID:              resMine,
							DeleteStartedAt: time.Now().Add(-time.Minute).UnixNano(),
							DeleteSender:    deleteReturnedUnknown,
							StartedAt:       time.Now().Add(-time.Minute),
						}
						madeMC.DeleteMAC = madeMC.deleteMAC(eng)
					}
					if err := os.MkdirAll(targetDir, 0o700); err != nil {
						t.Fatal(err)
					}
					madeBytes, err := json.Marshal(madeMC)
					if err != nil {
						t.Fatal(err)
					}
					expectedRetireFile = filepath.Join(targetDir, networkMadeKey(madeMC))
					if err := os.WriteFile(expectedRetireFile, madeBytes, 0o600); err != nil {
						t.Fatal(err)
					}
				}

				beforeDel := snapshotDirTree(t, delDir)
				beforeGen := snapshotDirTree(t, genDir)
				beforeMade := snapshotDirTree(t, madeDir)
				beforeObs := snapshotDirTree(t, obsDir)
				beforeAll := snapshotDirFiles(t, intent.Dir(root))

				channels := []struct {
					name      string
					ctx       context.Context
					confirmed bool
					setFlag   bool
				}{
					{name: "mcp_confirmed_false", ctx: context.Background(), confirmed: false, setFlag: true},
					{name: "cli_dry_run", ctx: WithCaller(context.Background(), &Caller{DryRun: true})},
				}

				for _, ch := range channels {
					args := maps.Clone(tc.args)
					if ch.setFlag {
						args["confirmed"] = ch.confirmed
					}
					r := newDeleteRegressionRegistry(t, tc.rt, root)
					m, reply, bad := callNamedWithCtx(t, ch.ctx, r, tc.tool, args)
					if bad != tc.wantErr || m["status"] != tc.wantStatus {
						t.Fatalf("%s (%s): bad=%v status=%v (want bad=%v status=%s): %s",
							tc.tool, ch.name, bad, m["status"], tc.wantErr, tc.wantStatus, reply)
					}
					assertDirTreeUnchanged(t, tc.tool+"/"+tc.state+"/"+ch.name+" deleting/", beforeDel, snapshotDirTree(t, delDir))
					assertDirTreeUnchanged(t, tc.tool+"/"+tc.state+"/"+ch.name+" deleting-gen/", beforeGen, snapshotDirTree(t, genDir))
					assertDirTreeUnchanged(t, tc.tool+"/"+tc.state+"/"+ch.name+" made/", beforeMade, snapshotDirTree(t, madeDir))
					assertDirTreeUnchanged(t, tc.tool+"/"+tc.state+"/"+ch.name+" observed/", beforeObs, snapshotDirTree(t, obsDir))
					assertDirFilesUnchanged(t, tc.tool+"/"+tc.state+"/"+ch.name+" intents/", beforeAll, snapshotDirFiles(t, intent.Dir(root)))
				}

				if expectedRetireFile != "" {
					args := maps.Clone(tc.args)
					args["confirmed"] = true
					r := newDeleteRegressionRegistry(t, tc.rt, root)
					m, reply, bad := callNamed(t, r, tc.tool, args)
					if bad || m["status"] != "already_deleted" {
						t.Fatalf("%s confirmed settle: bad=%v %s", tc.tool, bad, reply)
					}
					if _, err := os.Lstat(expectedRetireFile); !os.IsNotExist(err) {
						t.Fatalf("%s confirmed=true expected receipt %s retired, err=%v", tc.tool, expectedRetireFile, err)
					}
				}
			})
		}
	})
}
