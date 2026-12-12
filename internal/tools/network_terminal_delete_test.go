// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/projectscope"
)

func TestNetworkRetryReadsAcceptedDeleteOutcome(t *testing.T) {
	for _, resource := range []string{"record", "route"} {
		for _, scenario := range []string{"recreate", "retry_delete_absent", "retry_delete_refused", "create_after_refusal", "pending", "still_visible", "different_resource", "different_operation", "incomplete_list"} {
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
						case "different_resource":
							op["resourceId"] = resForeign
						case "different_operation":
							op["id"] = resForeign
						case "retry_delete_absent":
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
				if m, reply, bad := callNamed(t, r, remove, deleteArgs); bad || deletes != 1 || m["operation_id"] != resOther {
					t.Fatal(reply, deletes)
				}
				r = fresh()
				// A bound delete requires a live object to admit its ID. Exercise
				// already_deleted through the ordinary server's idempotent delete.
				if scenario != "retry_delete_absent" && scenario != "pending" {
					r.SetProjectPolicy(projectscope.New([]string{dbaasProject}))
				}
				visible = scenario == "retry_delete_refused" || scenario == "create_after_refusal" || scenario == "still_visible"
				incomplete = scenario == "incomplete_list"
				switch scenario {
				case "retry_delete_absent":
					m, reply, bad := callNamed(t, r, remove, deleteArgs)
					if bad || m["status"] != "already_deleted" || madeFiles(t, r) != 0 || deletes != 1 || polls != 1 {
						t.Fatalf("delete: %s, deletes=%d polls=%d receipts=%d", reply, deletes, polls, madeFiles(t, r))
					}
					fallthrough
				case "recreate":
					if _, reply, bad := callNamed(t, r, create, createArgs); bad || polls != 1 || posts != 2 || deletes != 1 {
						t.Fatalf("recreate: %s, posts=%d deletes=%d polls=%d", reply, posts, deletes, polls)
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
