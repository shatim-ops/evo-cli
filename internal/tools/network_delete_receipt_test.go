// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
)

func TestRecordDeletionReleasesOnlyItsAcceptedCreation(t *testing.T) {
	for _, transition := range []string{"deleted", "async_done", "async_absent", "other_type", "other_parent", "refused", "replacement", "unknown_id", "incomplete", "operation_names_neighbor", "known_id_incomplete_fields", "foreign_receipt", "external_after_done", "external_recent_done"} {
		t.Run(transition, func(t *testing.T) {
			faultToolsIsolate(t)
			posts, deletes := 0, 0
			visible := false
			done := transition != "async_done" && transition != "async_absent"
			root := t.TempDir()
			var snapshot []byte
			var file string
			row := func() map[string]any {
				zone, typ := receiptZone, "A"
				if transition == "other_type" {
					typ = "AAAA"
				}
				if transition == "other_parent" {
					zone = zoneOther
				}
				m := map[string]any{"id": resMine, "publicZoneId": zone, "name": "WwW.EaSt.ExAmPlE.", "type": typ}
				if transition == "known_id_incomplete_fields" {
					delete(m, "type")
				}
				if transition == "incomplete" {
					delete(m, "publicZoneId")
				}
				return m
			}
			f := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
				switch req.URL.Path {
				case "/v1/publicZones":
					fmt.Fprintf(w, `{"zones":[{"id":%q,"domain":"east.example."},{"id":%q,"domain":"west.example."}]}`, receiptZone, zoneOther)
				case "/v1/publicRecordsSole":
					if req.Method == http.MethodPost {
						posts++
						visible = true
						fmt.Fprintf(w, `{"id":%q}`, receiptOperationID)
					} else if transition == "incomplete" && posts > 0 {
						http.Error(w, "unavailable", http.StatusForbidden)
					} else if visible && req.URL.Query().Get("public_zone_id") == row()["publicZoneId"] {
						_ = json.NewEncoder(w).Encode(map[string]any{"records": []map[string]any{row()}})
					} else {
						io.WriteString(w, `{"records":[]}`)
					}
				case "/v1/publicRecordsSole/" + resMine:
					if !visible {
						http.Error(w, `{"code":5,"message":"record not found"}`, http.StatusNotFound)
						break
					}
					if req.Method == http.MethodDelete {
						deletes++
						if transition == "refused" {
							http.Error(w, "refused", http.StatusForbidden)
							break
						}
						if transition == "replacement" {
							var mc madeCall
							if err := json.Unmarshal(snapshot, &mc); err != nil {
								t.Fatal(err)
							}
							mc.StartedAt = mc.StartedAt.Add(time.Nanosecond)
							replaced, err := json.Marshal(mc)
							if err != nil {
								t.Fatal(err)
							}
							if err = os.WriteFile(file, replaced, 0600); err != nil {
								t.Fatal(err)
							}
							snapshot = replaced
						}
						visible = false
						fmt.Fprintf(w, `{"id":%q}`, resOther)
					} else {
						_ = json.NewEncoder(w).Encode(row())
					}
				case "/v1/publicRecordsSole/" + resForeign:
					http.Error(w, `{"code":5,"message":"record not found"}`, http.StatusNotFound)
				case "/v1/operations/" + receiptOperationID:
					if transition == "operation_names_neighbor" || transition == "known_id_incomplete_fields" || transition == "external_after_done" || transition == "external_recent_done" {
						resource := resMine
						if transition == "operation_names_neighbor" {
							resource = resForeign
						}
						fmt.Fprintf(w, `{"id":%q,"done":true,"resourceId":%q}`, receiptOperationID, resource)
					} else {
						fmt.Fprintf(w, `{"id":%q,"done":true}`, receiptOperationID)
					}
				case "/v1/privateZones":
					io.WriteString(w, `{"zones":[]}`)
				case "/v1/privateRecordsSole/" + resForeign:
					http.Error(w, `{"code":5,"message":"record not found"}`, http.StatusNotFound)
				case "/v1/operations/" + resOther:
					fmt.Fprintf(w, `{"id":%q,"done":%t}`, resOther, done)
				default:
					t.Fatalf("unexpected %s %s", req.Method, req.URL)
				}
				return true
			}}
			fresh := func() *Registry { r := apiFakeRegistry(t, f); r.SetStateDir(root); return r }
			r := fresh()
			create := map[string]any{"zone_id": receiptZone, "type": "public", "name": "www", "record_type": "a", "value": "192.0.2.1", "confirmed": true}
			if m, reply, bad := callNamed(t, r, "dns_record_create", create); bad || posts != 1 || m["record_id"] != nil {
				t.Fatalf("first create posts=%d: %s", posts, reply)
			}
			if _, reply, bad := callNamed(t, r, "dns_operation", map[string]any{"operation_id": receiptOperationID}); bad {
				t.Fatal(reply)
			}
			files, err := filepath.Glob(filepath.Join(MadeDir(root), "*.json"))
			if err != nil || len(files) != 1 {
				t.Fatal(files, err)
			}
			file = files[0]
			snapshot, err = os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			var foreignPath string
			var foreignBytes []byte
			if transition == "foreign_receipt" {
				var other madeCall
				if err := json.Unmarshal(snapshot, &other); err != nil {
					t.Fatal(err)
				}
				eng, err := r.newEngine(nil)
				if err != nil {
					t.Fatal(err)
				}
				other.ProjectID = ownOther
				other.OperationMAC = other.operationMAC(eng)
				foreignPath = filepath.Join(MadeDir(root), networkMadeKey(other))
				foreignBytes, err = json.Marshal(other)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(foreignPath, foreignBytes, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if transition == "external_after_done" || transition == "external_recent_done" {
				visible = false
				if transition == "external_after_done" {
					later := clock.Now().Add(madeListGrace + time.Minute)
					before := clock.Now
					clock.Now = func() time.Time { return later }
					t.Cleanup(func() { clock.Now = before })
				}
			}
			deleteID := resMine
			if transition == "unknown_id" {
				deleteID = resForeign
			}
			del := map[string]any{"record_id": deleteID, "type": "public", "confirmed": true}
			if transition == "async_done" || transition == "async_absent" {
				del["wait"] = false
			}
			out, text, bad := callNamed(t, r, "dns_record_delete", del)
			if bad != (transition == "refused") {
				t.Fatalf("delete: %s", text)
			}
			if transition == "async_done" || transition == "async_absent" {
				if out["status"] != "deleting" || madeFiles(t, r) != 1 {
					t.Fatalf("pending delete: %s", text)
				}
				visible = true
				m, reply, _ := callNamed(t, r, "dns_record_create", create)
				if posts != 1 || m["existing_id"] != resMine || madeFiles(t, r) != 1 {
					t.Fatalf("record still visible during delete: posts=%d: %s", posts, reply)
				}
				visible = false
				r = fresh()
				m, reply, _ = callNamed(t, r, "dns_record_create", create)
				next, _ := m["next_args"].(map[string]any)
				if posts != 1 || m["status"] != "waiting" || m["next_tool"] != "dns_operation" || next["operation_id"] != resOther || madeFiles(t, r) != 1 {
					t.Fatalf("record no longer listed during delete: posts=%d: %s", posts, reply)
				}
				done = true
				if transition == "async_done" {
					r.SetProjectPolicy(projectscope.New([]string{dbaasProject}))
					if _, reply, bad := callNamed(t, r, "dns_operation", map[string]any{"operation_id": resOther}); bad {
						t.Fatal(reply)
					}
				} else if m, reply, bad := callNamed(t, r, "dns_record_delete", del); bad || m["status"] != "already_deleted" {
					t.Fatal(reply)
				}
			}
			switch transition {
			case "deleted", "async_done", "async_absent", "known_id_incomplete_fields", "foreign_receipt", "external_after_done":
				wantReceipts := 0
				if transition == "foreign_receipt" {
					wantReceipts = 1
					got, err := os.ReadFile(foreignPath)
					if err != nil || !bytes.Equal(got, foreignBytes) {
						t.Fatalf("foreign receipt changed: %v", err)
					}
				}
				wantDeletes := 1
				if transition == "external_after_done" {
					wantDeletes = 0
				}
				if deletes != wantDeletes || madeFiles(t, r) != wantReceipts {
					t.Fatalf("delete count=%d, receipts=%d: %s", deletes, madeFiles(t, r), text)
				}
				later := clock.Now().Add(48 * time.Hour)
				before := clock.Now
				clock.Now = func() time.Time { return later }
				t.Cleanup(func() { clock.Now = before })
				r = fresh()
				if _, reply, bad := callNamed(t, r, "dns_record_create", create); bad || posts != 2 {
					t.Fatalf("recreate posts=%d: %s", posts, reply)
				}
			default:
				now, err := os.ReadFile(file)
				if err != nil || !bytes.Equal(snapshot, now) {
					t.Fatalf("unrelated or unproven receipt changed: %v, %s", err, text)
				}
			}
		})
	}
}

func TestAlreadyDeletedGatewayNeedsPriorObservation(t *testing.T) {
	for _, tc := range []struct {
		name     string
		observed bool
		list     string
		cleared  bool
	}{
		{"observed", true, `{"items":[],"total":0}`, true},
		{"recent_acceptance", false, `{"items":[],"total":0}`, false},
		{"incomplete", true, `{"items":[],"total":1}`, false},
		{"empty_id", true, `{"items":[{"name":"neighbor"}],"total":1}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			faultToolsIsolate(t)
			reads := 0
			r := apiFakeRegistry(t, &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
				if req.URL.Path != "/api/v1/nat-gateways" || req.URL.Query().Get("project_id") != dbaasProject || req.Method != http.MethodGet {
					t.Fatalf("unexpected %s %s", req.Method, req.URL)
				}
				reads++
				io.WriteString(w, tc.list)
				return true
			}})
			root, _ := r.stateDir()
			eng, err := r.newEngine(nil)
			if err != nil {
				t.Fatal(err)
			}
			mc := madeCall{Tool: "snat_create", Name: "egress", Target: "availability_zone_id=" + receiptZone, ProjectID: dbaasProject, Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng), ID: resMine, Next: "snat_list", StartedAt: clock.Now()}
			dir := MadeDir(root)
			if tc.observed {
				dir = readyGatewayDir(root)
			}
			if !r.saveMade(t.Context(), dir, networkMadeKey(mc), mc, eng) {
				t.Fatal("could not save gateway receipt")
			}
			path := filepath.Join(dir, networkMadeKey(mc))
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			out, reply, failed := callNamed(t, r, "snat_delete", map[string]any{"id": resMine, "confirmed": true})
			if tc.name != "incomplete" && (failed || out["status"] != "already_deleted" || reads != 1) {
				t.Fatalf("reads=%d: %s", reads, reply)
			}
			after, err := os.ReadFile(path)
			if tc.cleared && !os.IsNotExist(err) || !tc.cleared && (err != nil || !bytes.Equal(before, after)) {
				t.Fatalf("unexpected receipt: %v, %s", err, reply)
			}
		})
	}
}

func TestGoneRouteUsesItsCompletedOperationAndParent(t *testing.T) {
	faultToolsIsolate(t)
	posts := 0
	f := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
		switch req.URL.Path {
		case "/v1/vpcs/" + faultVPC, "/v1/vpcs/" + resOther:
			fmt.Fprintf(w, `{"id":%q,"projectId":%q}`, strings.TrimPrefix(req.URL.Path, "/v1/vpcs/"), dbaasProject)
		case "/v1/vpcs/" + faultVPC + "/routes/static", "/v1/vpcs/" + resOther + "/routes/static":
			if req.Method == http.MethodPost {
				posts++
				fmt.Fprintf(w, `{"id":%q}`, receiptOperationID)
			} else {
				io.WriteString(w, `{"routes":[]}`)
			}
		case "/v1/vpcs/operations/" + receiptOperationID:
			fmt.Fprintf(w, `{"id":%q,"done":true,"resourceId":%q}`, receiptOperationID, resMine)
		case "/v1/vpcs/" + resMine:
			http.Error(w, `{"code":5,"message":"not a VPC"}`, http.StatusNotFound)
		default:
			t.Fatalf("unexpected %s %s", req.Method, req.URL)
		}
		return true
	}}
	r := apiFakeRegistry(t, f)
	root, _ := r.stateDir()
	create := map[string]any{"vpc_id": faultVPC, "subnet": "192.0.2.1/24", "next_hop_vip_id": resOther, "confirmed": true}
	if _, reply, bad := callNamed(t, r, "vpc_route_create", create); bad || posts != 1 {
		t.Fatal(reply, posts)
	}
	if _, reply, bad := callNamed(t, r, "vpc_operation", map[string]any{"operation_id": receiptOperationID}); bad {
		t.Fatal(reply)
	}
	now := clock.Now()
	original := clock.Now
	clock.Now = func() time.Time { return now }
	t.Cleanup(func() { clock.Now = original })
	r = apiFakeRegistry(t, f)
	r.SetStateDir(root)
	for _, step := range []struct {
		vpc, id string
		elapsed time.Duration
		left    int
	}{
		{faultVPC, resMine, 0, 1}, {resOther, resMine, 2 * madeListGrace, 1}, {faultVPC, resForeign, 0, 1}, {faultVPC, resMine, 0, 0},
	} {
		now = now.Add(step.elapsed)
		m, reply, bad := callNamed(t, r, "vpc_route_delete", map[string]any{"vpc_id": step.vpc, "route_id": step.id, "confirmed": true})
		if bad || m["status"] != "already_deleted" || madeFiles(t, r) != step.left {
			t.Fatalf("route %s in %s, receipts=%d: %s", step.id, step.vpc, madeFiles(t, r), reply)
		}
	}
	if _, reply, bad := callNamed(t, r, "vpc_route_create", create); bad || posts != 2 {
		t.Fatal(reply, posts)
	}
}

func TestPendingRecordDeletionGuardsCreate(t *testing.T) {
	for _, outcome := range []string{"done", "missing", "expired", "refused"} {
		t.Run(outcome, func(t *testing.T) {
			faultToolsIsolate(t)
			now := clock.Now()
			original := clock.Now
			clock.Now = func() time.Time { return now }
			t.Cleanup(func() { clock.Now = original })
			posts, deletes, polls := 0, 0, 0
			visible, terminal := false, false
			root := t.TempDir()
			var duringDelete func()
			record := map[string]any{"id": resMine, "publicZoneId": receiptZone, "name": "www", "type": "A"}
			f := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
				switch req.URL.Path {
				case "/v1/publicZones":
					fmt.Fprintf(w, `{"zones":[{"id":%q,"domain":"east.example."}]}`, receiptZone)
				case "/v1/privateZones":
					io.WriteString(w, `{"zones":[]}`)
				case "/v1/publicRecordsSole":
					if req.Method == http.MethodPost {
						posts++
						visible = true
						fmt.Fprintf(w, `{"id":%q}`, receiptOperationID)
					} else if visible {
						_ = json.NewEncoder(w).Encode(map[string]any{"records": []map[string]any{record}})
					} else {
						io.WriteString(w, `{"records":[]}`)
					}
				case "/v1/publicRecordsSole/" + resMine:
					if req.Method == http.MethodDelete {
						deletes++
						duringDelete()
						fmt.Fprintf(w, `{"id":%q}`, resOther)
					} else if visible {
						_ = json.NewEncoder(w).Encode(record)
					} else {
						http.Error(w, `{"code":5,"message":"record not found"}`, http.StatusNotFound)
					}
				case "/v1/operations/" + resOther:
					polls++
					switch {
					case outcome == "missing":
						http.Error(w, `{"code":5,"message":"operation not found"}`, http.StatusNotFound)
					case outcome == "refused" && terminal:
						fmt.Fprintf(w, `{"id":%q,"done":true,"error":{"code":9,"message":"refused"}}`, resOther)
					default:
						fmt.Fprintf(w, `{"id":%q,"done":%t}`, resOther, terminal)
					}
				case "/v1/operations/" + receiptOperationID:
					fmt.Fprintf(w, `{"id":%q,"done":true}`, receiptOperationID)
				default:
					t.Fatalf("unexpected %s %s", req.Method, req.URL)
				}
				return true
			}}
			fresh := func() *Registry { r := apiFakeRegistry(t, f); r.SetStateDir(root); return r }
			create := map[string]any{"zone_id": receiptZone, "type": "public", "name": "www", "record_type": "a", "value": "192.0.2.1", "confirmed": true}
			del := map[string]any{"record_id": resMine, "type": "public", "wait": false, "confirmed": true}
			first := fresh()
			concurrent := fresh()
			if _, text, bad := callNamed(t, first, "dns_record_create", create); bad || posts != 1 {
				t.Fatal(text, posts)
			}
			duringDelete = func() {
				if deletes != 1 {
					t.Fatal("the pending DELETE was sent twice")
				}
				if m, reply, bad := callNamed(t, concurrent, "dns_record_delete", del); bad || m["status"] != "deleting" || deletes != 1 {
					t.Fatal(reply, deletes)
				}
				for _, show := range []bool{true, false} {
					visible = show
					m, text, _ := callNamed(t, concurrent, "dns_record_create", create)
					if m["status"] != "waiting" || posts != 1 || madeFiles(t, first) != 1 {
						t.Fatalf("while DELETE runs, visible=%t, posts=%d: %s", show, posts, text)
					}
				}
			}
			if m, text, bad := callNamed(t, first, "dns_record_delete", del); bad || m["status"] != "deleting" || deletes != 1 {
				t.Fatal(text, deletes)
			}
			r := fresh()
			r.SetProjectPolicy(projectscope.New([]string{dbaasProject}))
			now = now.Add(madeListGrace + time.Minute)
			if outcome == "expired" {
				now = now.Add(madeMaxAge)
			}
			m, text, _ := callNamed(t, r, "dns_record_create", create)
			if posts != 1 || madeFiles(t, r) != 1 {
				t.Fatalf("premature create posts=%d: %s", posts, text)
			}
			if outcome == "missing" || outcome == "expired" {
				interrupted, _ := m["interrupted"].(map[string]any)
				token := stringArg(interrupted, "retry_confirmation")
				if m["status"] != "confirmation_required" || token == "" {
					t.Fatal(text)
				}
				next := maps.Clone(create)
				next["retry_confirmation"] = token
				if _, reply, bad := callNamed(t, r, "dns_record_create", next); bad || posts != 2 {
					t.Fatal(reply, posts)
				}
				return
			}
			next, _ := m["next_args"].(map[string]any)
			if m["status"] != "waiting" || m["next_tool"] != "dns_operation" || next["operation_id"] != resOther || polls != 1 {
				t.Fatal(text, polls)
			}
			terminal = true
			if _, reply, bad := callNamed(t, r, "dns_operation", next); bad {
				t.Fatal(reply)
			}
			if outcome == "refused" {
				if madeFiles(t, r) != 1 {
					t.Fatal("failed deletion discarded its creation")
				}
				m, reply, _ := callNamed(t, r, "dns_record_create", create)
				if m["status"] != "confirmation_required" || m["interrupted"] == nil || posts != 1 {
					t.Fatal(reply, posts)
				}
			} else if _, reply, bad := callNamed(t, r, "dns_record_create", create); bad || posts != 2 {
				t.Fatal(reply, posts)
			}
		})
	}
}

func TestRouteDeleteKeepsAsyncAnswerOnImmediateCompletion(t *testing.T) {
	for _, tc := range []struct {
		name, completedResource string
		wantReceipts, wantPosts int
	}{
		{"requested route", resMine, 0, 2},
		{"different route", resForeign, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			faultToolsIsolate(t)
			posts, deletes := 0, 0
			visible := false
			routeList := "/v1/vpcs/" + faultVPC + "/routes/static"
			polls := 0
			r := apiFakeRegistry(t, &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
				switch {
				case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/"+faultVPC:
					fmt.Fprintf(w, `{"id":%q,"projectId":%q}`, faultVPC, dbaasProject)
				case req.Method == http.MethodGet && req.URL.Path == routeList:
					if visible {
						fmt.Fprintf(w, `{"routes":[{"id":%q,"subnet":"192.0.2.0/24"}]}`, resMine)
					} else {
						io.WriteString(w, `{"routes":[]}`)
					}
				case req.Method == http.MethodPost && req.URL.Path == routeList:
					posts++
					visible = true
					fmt.Fprintf(w, `{"id":%q}`, receiptOperationID)
				case req.Method == http.MethodDelete && req.URL.Path == routeList+"/"+resMine:
					deletes++
					visible = false
					fmt.Fprintf(w, `{"id":%q,"done":true,"resourceId":%q}`, resOther, tc.completedResource)
				case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/operations/"+resOther:
					polls++
					fmt.Fprintf(w, `{"id":%q,"done":true,"resourceId":%q}`, resOther, tc.completedResource)
				default:
					t.Fatalf("unexpected %s %s", req.Method, req.URL)
				}
				return true
			}})
			create := map[string]any{"vpc_id": faultVPC, "subnet": "192.0.2.1/24", "next_hop_vip_id": resOther, "confirmed": true}
			if _, text, bad := callNamed(t, r, "vpc_route_create", create); bad || posts != 1 || madeFiles(t, r) != 1 {
				t.Fatal(text, posts)
			}
			m, text, bad := callNamed(t, r, "vpc_route_delete", map[string]any{"vpc_id": faultVPC, "route_id": resMine, "confirmed": true})
			if bad || m["status"] != "deleting" || m["operation_id"] != resOther || m["route_id"] != resMine || deletes != 1 || madeFiles(t, r) != tc.wantReceipts {
				t.Fatalf("deletes=%d receipts=%d: %s", deletes, madeFiles(t, r), text)
			}
			if _, text, bad := callNamed(t, r, "vpc_route_create", create); posts != tc.wantPosts || (posts == 2 && bad) {
				t.Fatalf("recreate posts=%d: %s", posts, text)
			}
			if polls != tc.wantReceipts {
				t.Fatalf("read a retained delete operation %d times, want %d", polls, tc.wantReceipts)
			}
		})
	}
}
