// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/intent"
)

func TestNetworkDeleteAfterLostResponse(t *testing.T) {
	for _, resource := range []string{"record", "route"} {
		for _, tc := range []struct {
			name   string
			status int
			gone   bool
		}{
			{"bad_gateway", http.StatusBadGateway, false},
			{"unavailable", http.StatusServiceUnavailable, false},
			{"timeout", http.StatusGatewayTimeout, false},
			{"request_timeout", http.StatusRequestTimeout, false},
			{"connection_lost", 0, false},
			{"interrupted", 0, false},
			{"deleted_despite_error", http.StatusServiceUnavailable, true},
			{"create_after_lost_delete", http.StatusServiceUnavailable, true},
			{"zero_writes", 0, false},
			{"orphaned_sender", 0, false},
			{"delete_after_orphaned_send", 0, true},
			{"create_after_orphaned_send", 0, true},
			{"orphaned_unsent_absent", 0, true},
			{"create_after_unsent_delete", 0, true},
			{"create_while_delete_in_flight", 0, true},
			{"legacy_sender", 0, false},
			{"legacy_sender_active", 0, false},
			{"legacy_sender_absent", 0, true},
			{"forged_return", 0, true},
		} {
			t.Run(resource+"/"+tc.name, func(t *testing.T) {
				faultToolsIsolate(t)
				live := true
				root := t.TempDir()
				deletes, creates := 0, 0
				f := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
					switch req.Method {
					case http.MethodPost:
						if req.URL.Path != "/v1/publicRecordsSole" && req.URL.Path != "/v1/vpcs/"+faultVPC+"/routes/static" {
							t.Fatalf("unexpected POST %s", req.URL.Path)
						}
						creates++
						fmt.Fprintf(w, `{"id":%q}`, zoneOther)
					case http.MethodDelete:
						live = false
						fmt.Fprintf(w, `{"id":%q,"done":true,"resourceId":%q}`, resOther, resMine)
					case http.MethodGet:
						switch req.URL.Path {
						case "/v1/publicZones":
							fmt.Fprintf(w, `{"zones":[{"id":%q,"domain":"east.example."}]}`, receiptZone)
						case "/v1/publicRecordsSole/" + resMine:
							if live {
								fmt.Fprintf(w, `{"id":%q,"name":"www","publicZoneId":%q,"type":"A"}`, resMine, receiptZone)
							} else {
								http.Error(w, `{"code":5,"message":"record not found"}`, http.StatusNotFound)
							}
						case "/v1/publicRecordsSole":
							if live {
								fmt.Fprintf(w, `{"records":[{"id":%q,"name":"www","type":"A"}]}`, resMine)
							} else {
								io.WriteString(w, `{"records":[]}`)
							}
						case "/v1/operations/" + resOther:
							fmt.Fprintf(w, `{"id":%q,"done":true,"resourceId":%q}`, resOther, resMine)
						case "/v1/vpcs/" + faultVPC:
							fmt.Fprintf(w, `{"id":%q,"projectId":%q}`, faultVPC, dbaasProject)
						case "/v1/vpcs/" + faultVPC + "/routes/static":
							if live {
								fmt.Fprintf(w, `{"routes":[{"id":%q,"subnet":"192.0.2.0/24"}]}`, resMine)
							} else {
								io.WriteString(w, `{"routes":[]}`)
							}
						default:
							t.Fatalf("unexpected GET %s", req.URL.Path)
						}
					default:
						t.Fatalf("unexpected %s %s", req.Method, req.URL.Path)
					}
					return true
				}}
				fresh := func() *Registry {
					r := apiFakeRegistry(t, f)
					r.SetStateDir(root)
					return r
				}
				r := fresh()
				tool := "dns_record_delete"
				args := map[string]any{"type": "public", "record_id": resMine, "confirmed": true}
				createArgs := map[string]any{"type": "public", "zone_id": receiptZone, "name": "www", "record_type": "A", "value": "192.0.2.1", "confirmed": true}
				mc := madeCall{Tool: "dns_record_create", Name: "www\x00a", Target: "zone_id=" + receiptZone, ID: resMine, OperationID: receiptOperationID, ProjectID: dbaasProject, StartedAt: clock.Now()}
				plan := r.planDnsRecordDelete
				if resource == "route" {
					mc.Tool, mc.Name, mc.Target = "vpc_route_create", "192.0.2.0/24", "vpc_id="+faultVPC
					tool, args, plan = "vpc_route_delete", map[string]any{"vpc_id": faultVPC, "route_id": resMine, "confirmed": true}, r.planVpcRouteDelete
					createArgs = map[string]any{"vpc_id": faultVPC, "subnet": "192.0.2.0/24", "next_hop_vip_id": resForeign, "confirmed": true}
				}
				eng, err := r.newEngine(nil)
				if err != nil {
					t.Fatal(err)
				}
				mc.Key, mc.KeyFingerprint = eng.Maker(), makerFingerprint(eng)
				mc.Next, mc.NextArgs = receiptOperation(mc.Tool), map[string]any{"operation_id": mc.OperationID}
				mc.OperationMAC = mc.operationMAC(eng)
				var old intent.Intent
				switch tc.name {
				case "delete_after_orphaned_send", "create_after_orphaned_send", "orphaned_unsent_absent", "create_after_unsent_delete", "create_while_delete_in_flight":
					// An unfinished delete by ID has no journal project. A
					// live sender still holds its lock even when the ID is gone.
					_, target := decls[tool].intentResource(args)
					in := intent.Intent{Tool: tool, Target: target, Canon: r.canonArgs(tool, args), Key: eng.Maker(), StartedAt: clock.Now()}
					if tc.name == "create_while_delete_in_flight" {
						in.PID = os.Getpid()
					}
					old, err = intent.Open(intent.Dir(root), in)
					if err != nil {
						t.Fatal(err)
					}
					if old.OpenedHere() {
						t.Cleanup(func() { intent.End(old, history.Outcome{Result: history.Unknown}) })
					}
					if tc.name != "orphaned_unsent_absent" && tc.name != "create_after_unsent_delete" {
						if err := intent.MarkSent(old); err != nil {
							t.Fatal(err)
						}
					}
					mc.DeleteStartedAt, mc.DeleteSender = clock.Now().UnixNano(), old.ID
					mc.DeleteMAC = mc.deleteMAC(eng)
					live = false
				case "legacy_sender", "legacy_sender_active", "legacy_sender_absent", "orphaned_sender", "forged_return":
					// A legacy receipt has the timestamp but no signed sender ID.
					_, target := decls[tool].intentResource(args)
					old, err = intent.Open(intent.Dir(root), intent.Intent{Tool: tool, Target: target, Canon: r.canonArgs(tool, args), Key: eng.Maker(), ProjectID: dbaasProject, StartedAt: clock.Now(), PID: os.Getpid()})
					if err != nil {
						t.Fatal(err)
					}
					if tc.name == "orphaned_sender" {
						mc.DeleteSender = old.ID
					}
					if tc.name != "legacy_sender_active" {
						intent.End(old, history.Outcome{Result: history.Unknown})
					}
					mc.DeleteStartedAt = clock.Now().UnixNano()
					mc.DeleteMAC = mc.deleteMAC(eng)
					if tc.gone {
						mc.CreateDoneAt = clock.Now().Add(-2 * madeListGrace).UnixNano()
						mc.CreateDoneMAC = mc.createDoneMAC(eng)
					}
					if tc.name == "forged_return" {
						mc.DeleteSender = deleteReturnedUnknown
					}
					live = !tc.gone
				}
				if !r.saveMade(t.Context(), MadeDir(root), networkMadeKey(mc), mc, eng) {
					t.Fatal("cannot save receipt")
				}
				file := filepath.Join(MadeDir(root), networkMadeKey(mc))
				before, err := os.ReadFile(file)
				if err != nil {
					t.Fatal(err)
				}
				if tc.name == "zero_writes" {
					ctx := httpretry.CountWrites(t.Context(), func() (bool, error) { return false, errors.New("write marker unavailable") })
					p, err := r.networkDeletePlan(mc.Tool, plan)(ctx, args)
					if err != nil || p == nil || p.Execute == nil {
						t.Fatalf("plan: %v, %v", p, err)
					}
					if reply, failed := p.Execute(ctx); !failed || httpretry.WriteRefused(ctx) == nil {
						t.Fatal(reply)
					}
					after, err := os.ReadFile(file)
					if err != nil || !bytes.Equal(before, after) {
						t.Fatalf("unsent DELETE left a marker: %s (%v)", after, err)
					}
				} else if mc.DeleteStartedAt == 0 {
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					httpretry.DefaultBase = roundTripFunc(func(req *http.Request) (*http.Response, error) {
						if req.Method != http.MethodDelete {
							return f.RoundTrip(req)
						}
						deletes++
						live = !tc.gone
						switch tc.name {
						case "connection_lost":
							return nil, io.ErrUnexpectedEOF
						case "interrupted":
							cancel()
							return nil, context.Canceled
						}
						return &http.Response{StatusCode: tc.status, Header: http.Header{}, Body: io.NopCloser(bytes.NewBufferString(`{"message":"delete response lost"}`))}, nil
					})
					command, _ := r.Lookup(tool)
					reply, failed := command.Handler(ctx, args)
					if !failed || deletes != 1 {
						t.Fatalf("DELETE requests=%d: %s", deletes, reply)
					}
					raw, err := os.ReadFile(file)
					var got madeCall
					if err != nil || json.Unmarshal(raw, &got) != nil || got.DeleteOperation != "" || got.DeleteSender != deleteReturnedUnknown || !got.deleting(eng) {
						t.Fatalf("lost response receipt: %s (%v)", raw, err)
					}
				}
				r = fresh()
				deletes = 0
				httpretry.DefaultBase = roundTripFunc(func(req *http.Request) (*http.Response, error) {
					if req.Method == http.MethodDelete {
						deletes++
					}
					return f.RoundTrip(req)
				})
				if tc.name == "legacy_sender_active" {
					out, reply, failed := callNamed(t, r, tool, args)
					intent.End(old, history.Outcome{Result: history.Unknown})
					if failed || out["status"] != "deleting" || deletes != 0 {
						t.Fatalf("legacy DELETE still in flight: %d attempts, %s", deletes, reply)
					}
				}
				switch tc.name {
				case "create_after_lost_delete", "create_after_orphaned_send":
					out, reply, failed := callNamed(t, r, mc.Tool, createArgs)
					if failed || out["operation_id"] != zoneOther || creates != 1 || deletes != 0 {
						t.Fatalf("direct create: POST=%d DELETE=%d: %s", creates, deletes, reply)
					}
					return
				case "create_after_unsent_delete", "create_while_delete_in_flight":
					_, reply, _ := callNamed(t, r, mc.Tool, createArgs)
					after, err := os.ReadFile(file)
					if creates != 0 || deletes != 0 || err != nil || !bytes.Equal(before, after) {
						t.Fatalf("unproven deletion changed receipt: POST=%d DELETE=%d: %s (%v)", creates, deletes, reply, err)
					}
					return
				}
				out, reply, failed := callNamed(t, r, tool, args)
				if tc.gone && tc.status == 0 && tc.name != "delete_after_orphaned_send" {
					after, err := os.ReadFile(file)
					if failed || out["status"] != "already_deleted" || deletes != 0 || err != nil || !bytes.Equal(before, after) {
						t.Fatalf("unproven deletion changed receipt: %d attempts, %v, %s", deletes, err, reply)
					}
					return
				}
				if failed || live || madeFiles(t, r) != 0 {
					t.Fatalf("retry left live=%t, receipts=%d: %s", live, madeFiles(t, r), reply)
				}
				if tc.gone && (deletes != 0 || out["status"] != "already_deleted") || !tc.gone && deletes != 1 {
					t.Fatalf("retry DELETE requests=%d: %s", deletes, reply)
				}
			})
		}
	}
}
