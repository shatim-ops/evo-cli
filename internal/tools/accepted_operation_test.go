// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"crypto/hmac"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
)

func checkpointCall(t *testing.T, r *Registry, tool string, args map[string]any, op, id, answer string) intent.Intent {
	t.Helper()
	ctx := withCallAuthPin(context.WithValue(t.Context(), callRecordsKey{}, &callRecords{}))
	end, err := r.beginIntent(ctx, tool, args)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := markSent(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if tool == "vpc_route_delete" {
		noteDeletedTarget(ctx, raProject, nil, parentRef("vpc_id", stringArg(args, "vpc_id")))
	}
	if failure := markAccepted(ctx, op, id); failure != "" {
		t.Fatal(failure)
	}
	end(answer, false)
	root, _ := r.stateDir()
	left := intent.Pending(intent.Dir(root))
	if len(left) == 0 {
		return intent.Intent{}
	}
	if len(left) != 1 {
		t.Fatal(left)
	}
	return left[0]
}

func TestAcceptedTerminalAnswers(t *testing.T) {
	faultToolsIsolate(t)
	for _, st := range []string{"updated", "changed", "resized", "deleted", "created", "already_deleted"} {
		t.Run(st, func(t *testing.T) {
			r := waitingRegistry(t, new(networkOperationAPI))
			if in := checkpointCall(t, r, "vpc_delete", map[string]any{"id": faultVPC}, receiptOperationID, faultVPC, fmt.Sprintf(`{"status":%q}`, st)); in.VerificationPending {
				t.Fatalf("open after %s", st)
			}
		})
	}
}

func TestAcceptedCertificateEnrichedProof(t *testing.T) {
	faultToolsIsolate(t)
	r := waitingRegistry(t, new(networkOperationAPI))
	root, _ := r.stateDir()
	if err := os.MkdirAll(intent.Dir(root), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(MadeDir(root), nil, 0600); err != nil {
		t.Fatal(err)
	}
	answer := fmt.Sprintf(`{"status":"issuing","certificate_id":%q,"operation":{"id":%q},"next_tool":"cert_operation","next_args":{"operation_id":%q}}`, resMine, receiptOperationID, receiptOperationID)
	in := checkpointCall(t, r, "cert_issue_le", map[string]any{"name": "example.org"}, receiptOperationID, "", answer)
	eng, _ := r.newEngine(nil)
	if in.AcceptedID != resMine || len(in.OperationMAC) == 0 || !hmac.Equal(in.OperationMAC, networkReceipt(in).operationMAC(eng)) {
		t.Fatal("certificate ID and proof disagree", in.AcceptedID)
	}
}

func TestAcceptedRestart(t *testing.T) {
	for _, tc := range []string{"poll", "preview", "no resource", "failed", "changed args", "parent create", "parent delete", "note", "subject"} {
		t.Run(tc, func(t *testing.T) {
			faultToolsIsolate(t)
			api := &networkOperationAPI{operation: map[string]any{"id": receiptOperationID, "done": true}}
			r := waitingRegistry(t, api)
			old := r.newEngine
			r.newEngine = func(a map[string]any) (*engine.Engine, error) {
				eng, err := old(a)
				eng.Auth = subToken{sub: resMine}
				return eng, err
			}
			root, _ := r.stateDir()
			name, args, id := "vpc_delete", map[string]any{"id": faultVPC}, faultVPC
			if tc == "failed" || tc == "no resource" || tc == "changed args" {
				name, args, id = "vpc_create", map[string]any{"name": "net", "description": "old"}, ""
			}
			in := checkpointCall(t, r, name, args, receiptOperationID, id, `{"status":"updating"}`)
			if !in.VerificationPending {
				t.Fatal("missing checkpoint")
			}
			fresh := waitingRegistry(t, api)
			fresh.SetStateDir(root)
			fresh.newEngine = r.newEngine
			switch tc {
			case "subject":
				if in.Key == nil || in.Key.ServiceAccountID != resMine {
					t.Fatal(in.Key)
				}
				return
			case "note":
				eng, _ := r.newEngine(nil)
				note, _ := r.pendingNote(in, eng)
				if !strings.Contains(note, receiptOperationID) || strings.Contains(note, "outcome is unknown") {
					t.Fatal(note)
				}
				return
			case "poll":
				name, args = "vpc_operation", map[string]any{"operation_id": receiptOperationID}
			case "failed":
				api.operation["error"] = map[string]any{"code": 13, "message": "refused"}
			case "changed args":
				args["description"] = "new"
				_, _, ok := fresh.resumeAcceptedNetwork(t.Context(), name, args)
				if !ok || api.polls != 0 {
					t.Fatal("different arguments adopted old operation")
				}
				return
			case "parent create", "parent delete":
				name, args = "vpc_route_create", map[string]any{"vpc_id": faultVPC, "subnet": "192.0.2.0/24", "next_hop_vip_id": resOther, "confirmed": true}
				if tc == "parent delete" {
					name, args = "vpc_route_delete", map[string]any{"vpc_id": faultVPC, "route_id": resMine, "confirmed": true}
				}
				_, text, bad := callNamed(t, fresh, name, args)
				if !bad || api.posts != 0 {
					t.Fatal(text)
				}
				return
			}
			_, text, bad := callNamed(t, fresh, name, args)
			if (tc == "failed") != bad || api.posts != 0 || api.polls == 0 || len(intent.Pending(intent.Dir(root))) != 0 {
				t.Fatal(text)
			}
		})
	}
}

func TestRotatedOperationNeedsLiveBinding(t *testing.T) {
	for _, tool := range []string{"vpc_route_create", "vpc_create", "vpc_delete", "dns_zone_create", "cert_issue_le"} {
		t.Run(tool, func(t *testing.T) {
			faultToolsIsolate(t)
			api := &networkOperationAPI{operation: map[string]any{"id": receiptOperationID, "resourceId": resOther, "done": true, "error": map[string]any{"code": 13, "message": "private detail"}}}
			r := waitingRegistry(t, api)
			r.SetProjectPolicy(projectscope.New([]string{raProject}))
			old := r.newEngine
			r.newEngine = func(a map[string]any) (*engine.Engine, error) {
				e, err := old(a)
				e.Auth = subToken{sub: resMine}
				return e, err
			}
			eng, _ := r.newEngine(nil)
			ctx := withCallAuthPin(t.Context())
			key, _ := effectiveMaker(ctx, eng)
			mc := madeCall{Tool: tool, Key: key, ID: faultVPC, Target: "vpc_id=" + faultVPC, KeyFingerprint: "changed", ProjectID: raProject, OperationID: receiptOperationID, OperationMAC: make([]byte, 32)}
			grp := groupOf(tool)
			if _, ok := r.verifySignedOperationReceipt(ctx, mc, tool, grp, receiptOperationID, eng); ok {
				t.Error("accepted an unbound operation")
			}
			root, _ := r.stateDir()
			_, err := intent.Open(intent.Dir(root), intent.Intent{Tool: tool, Key: key, KeyFingerprint: mc.KeyFingerprint, Target: mc.Target, ProjectID: raProject, AcceptedOperation: receiptOperationID, AcceptedID: mc.ID, OperationMAC: mc.OperationMAC, Sent: true, Ended: true, VerificationPending: true})
			if err != nil {
				t.Fatal(err)
			}
			_, answer, bad := callNamed(t, r, grp+"_operation", map[string]any{"operation_id": receiptOperationID})
			if !bad || strings.Contains(answer, "private detail") {
				t.Error("unverified operation returned")
			}
			if tool == "cert_issue_le" || tool == "vpc_create" || tool == "dns_zone_create" {
				missing := mc
				missing.Name, missing.ID, missing.Target = "test.example", "", ""
				missing.Next = grp + "_operation"
				missing.NextArgs = map[string]any{"operation_id": receiptOperationID}
				missing.StartedAt = time.Now()
				answer, _, handled := r.answerMadeRepeat(withCallProject(ctx, raProject), tool, missing.Name, map[string]any{"name": missing.Name}, eng, missing, func() { t.Error("unverified receipt forgotten") })
				if !handled || strings.Contains(answer, receiptOperationID) || strings.Contains(answer, "private detail") || !strings.Contains(answer, decls[tool].Created.list) {
					t.Errorf("missing binding must lead only to list: %s", answer)
				}
			}
			if tool == "vpc_delete" {
				_, bad, handled := r.resumeAcceptedNetwork(ctx, tool, map[string]any{"id": faultVPC})
				if !handled || !bad {
					t.Error("unverified deletion")
				}
			}
			if tool == "vpc_route_create" {
				if err := os.MkdirAll(MadeDir(root), 0700); err != nil {
					t.Fatal(err)
				}
				file := filepath.Join(MadeDir(root), networkMadeKey(mc))
				data, _ := json.Marshal(mc)
				if err := os.WriteFile(file, data, 0600); err != nil {
					t.Fatal(err)
				}
				if len(r.networkOperationProofs(ctx, tool, receiptOperationID)) != 0 {
					t.Error("unverified operation can be re-signed")
				}
				mc.ID = resOther
				if _, ok := r.verifySignedOperationReceipt(ctx, mc, tool, grp, receiptOperationID, eng); ok {
					t.Error("route absent from the alleged parent")
				}
			}
			if _, known := r.ops.lookup(grp, receiptOperationID); known {
				t.Fatal("owner registered")
			}
		})
	}
}

func TestAcceptedReadWindow(t *testing.T) {
	for _, err := range []error{syscall.ECONNABORTED, syscall.ENETUNREACH, syscall.EHOSTUNREACH, syscall.Errno(10054), errors.New("http2: server sent GOAWAY"), errors.New("stream error: stream ID 7; INTERNAL_ERROR; received from peer")} {
		if !temporaryOpRead(err) {
			t.Error(err)
		}
	}
	m, err := waitForOpJSON(t.Context(), 1, func(ctx context.Context) (map[string]any, error) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(1300 * time.Millisecond):
			return map[string]any{"done": false}, nil
		}
	})
	if err != nil || m["still_running"] != true {
		t.Fatal(m, err)
	}
}

func TestAcceptedTypedPoll(t *testing.T) {
	for _, rate := range []bool{false, true} {
		t.Run(fmt.Sprint(rate), func(t *testing.T) {
			faultToolsIsolate(t)
			defer func(d time.Duration) { opWaitFirstDelay = d }(opWaitFirstDelay)
			opWaitFirstDelay = time.Millisecond
			reads := 0
			api := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
				reads++
				switch {
				case !rate:
					fmt.Fprintf(w, `{"id":%q,"error":{"code":13}}`, receiptOperationID)
				case reads == 1:
					fmt.Fprintf(w, `{"id":%q,"done":false}`, receiptOperationID)
				default:
					w.Header().Set("Retry-After", "30")
					w.WriteHeader(429)
					io.WriteString(w, `{"message":"slow"}`)
				}
				return true
			}}
			r := waitingRegistry(t, api)
			m, text, bad := callNamed(t, r, "vpc_operation", map[string]any{"operation_id": receiptOperationID, "wait_seconds": 1})
			if bad || rate && (reads != 2 || m["still_running"] != true) || !rate && (reads != 1 || m["still_running"] == true) {
				t.Fatal(reads, text)
			}
		})
	}
}

func TestAcceptedDeleteOutcomes(t *testing.T) {
	for _, name := range []string{"vpc_delete", "dns_zone_delete", "dns_record_delete", "vpc_route_delete"} {
		for _, op := range []string{receiptOperationID, "", "opaque"} {
			t.Run(name+"/"+op, func(t *testing.T) {
				faultToolsIsolate(t)
				gone := false
				writes := 0
				id := faultVPC
				args := map[string]any{decls[name].Delete.arg: id, "confirmed": true}
				if strings.HasPrefix(name, "dns") {
					args["type"] = "public"
				}
				if name == "vpc_route_delete" {
					args = map[string]any{"vpc_id": faultVPC, "route_id": resMine, "confirmed": true}
					id = resMine
				}
				f := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
					switch {
					case req.Method == "DELETE":
						writes++
						w.WriteHeader(202)
						if op == receiptOperationID && (name == "dns_record_delete" || name == "vpc_route_delete") {
							fmt.Fprintf(w, `{"id":%q,"done":true,"error":{"code":7,"message":"denied"}}`, op)
						} else {
							fmt.Fprintf(w, `{"id":%q,"done":false}`, op)
						}
					case strings.Contains(req.URL.Path, "/operations/"):
						fmt.Fprintf(w, `{"id":%q,"done":true,"error":{"code":7,"message":"denied"}}`, op)
					case strings.HasSuffix(req.URL.Path, "/routes/static"):
						if gone {
							io.WriteString(w, `{"routes":[]}`)
							break
						}
						fmt.Fprintf(w, `{"routes":[{"id":%q,"subnet":"192.0.2.0/24","status":"ACTIVE"}]}`, resMine)
					case gone && name != "vpc_route_delete":
						w.WriteHeader(404)
						io.WriteString(w, `{"code":5,"message":"not found"}`)
					default:
						fmt.Fprintf(w, `{"id":%q,"projectId":%q,"name":"test","publicZoneId":%q,"type":"A","status":"ACTIVE"}`, faultVPC, raProject, receiptZone)
					}
					return true
				}}
				r := waitingRegistry(t, f)
				root, _ := r.stateDir()
				if op == receiptOperationID {
					for n := 1; n <= 2; n++ {
						_, text, bad := callNamed(t, r, name, args)
						if !bad || writes != n || len(intent.Pending(intent.Dir(root))) != 0 || strings.Contains(text, apiRefusedField) {
							t.Fatal(writes, text)
						}
					}
					return
				}
				if name != "vpc_route_delete" {
					args["wait"] = false
				}
				m, text, bad := callNamed(t, r, name, args)
				if op == "" && strings.HasPrefix(name, "vpc_") {
					// A blank ID is an unknown outcome at the VPC client boundary.
					if !bad || writes != 1 || m["reason"] != clierrors.CodeAPIError || !answerOutcomeUnknown(text) || m["operation_id"] != nil {
						t.Fatal(writes, text)
					}
					if name == "vpc_delete" {
						for _, absent := range []bool{false, true} {
							gone = absent
							report := doctorOnFake(t, r)
							left := intent.Pending(intent.Dir(root))
							if writes != 1 || len(left) > 1 || (len(left) == 0) != gone {
								t.Fatal(len(left), report)
							}
						}
						return
					}
					if m["next_tool"] != "vpc_routes" {
						t.Fatal(text)
					}
				} else if bad || writes != 1 {
					t.Fatal(text)
				}
				for _, absent := range []bool{false, true} {
					gone = absent
					m, text, bad := callNamed(t, r, name, args)
					next := strings.TrimSuffix(name, "_delete") + "_get"
					if name == "vpc_route_delete" {
						next = "vpc_routes"
					}
					if bad || writes != 1 || (!gone && (m["status"] != "deleting" || m["next_tool"] != next)) || gone && (m["status"] != "already_deleted" || len(intent.Pending(intent.Dir(root))) != 0) {
						t.Fatal(id, text)
					}
				}
			})
		}
	}
}

func TestRotatedRecordDeleteImmediatePoll(t *testing.T) {
	faultToolsIsolate(t)
	visible := false
	api := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
		row := map[string]any{"id": resMine, "publicZoneId": receiptZone, "name": "www.east.example.", "type": "A"}
		switch req.URL.Path {
		case "/v1/publicZones":
			fmt.Fprintf(w, `{"zones":[{"id":%q,"domain":"east.example.","projectId":%q}]}`, receiptZone, raProject)
		case "/v1/privateZones":
			io.WriteString(w, `{"zones":[]}`)
		case "/v1/publicZones/" + receiptZone:
			fmt.Fprintf(w, `{"id":%q,"domain":"east.example.","projectId":%q}`, receiptZone, raProject)
		case "/v1/publicRecordsSole":
			if req.Method == "POST" {
				visible = true
				fmt.Fprintf(w, `{"id":%q,"resourceId":%q}`, receiptOperationID, resMine)
			} else if visible {
				_ = json.NewEncoder(w).Encode(map[string]any{"records": []any{row}})
			} else {
				io.WriteString(w, `{"records":[]}`)
			}
		case "/v1/publicRecordsSole/" + resMine:
			if req.Method == "DELETE" {
				fmt.Fprintf(w, `{"id":%q,"resourceId":%q}`, resOther, resMine)
			} else {
				_ = json.NewEncoder(w).Encode(row)
			}
		case "/v1/operations/" + receiptOperationID, "/v1/operations/" + resOther:
			fmt.Fprintf(w, `{"id":%q,"resourceId":%q,"done":true}`, strings.TrimPrefix(req.URL.Path, "/v1/operations/"), resMine)
		default:
			w.WriteHeader(404)
		}
		return true
	}}
	r := waitingRegistry(t, api)
	r.SetProjectPolicy(projectscope.New([]string{raProject}))
	build := r.newEngine
	key := "one"
	r.newEngine = func(a map[string]any) (*engine.Engine, error) {
		e, err := build(a)
		e.Config.KeyID = key
		e.Config.Secret = "test-" + key
		e.Auth = subToken{sub: resForeign}
		return e, err
	}
	create := map[string]any{"zone_id": receiptZone, "type": "public", "name": "www", "record_type": "a", "value": "192.0.2.1", "confirmed": true}
	if _, ans, bad := callNamed(t, r, "dns_record_create", create); bad {
		t.Fatal(ans)
	}
	key = "two"
	if m, ans, bad := callNamed(t, r, "dns_record_delete", map[string]any{"record_id": resMine, "type": "public", "confirmed": true, "wait": false}); bad || m["status"] != "deleting" {
		t.Fatal(ans)
	}
	if _, ans, bad := callNamed(t, r, "dns_operation", map[string]any{"operation_id": resOther}); bad {
		t.Fatal(ans)
	}
	if o, ok := r.ops.lookup("dns", resOther); !ok || o.conflict || o.fingerprint != intent.KeyFingerprint(key) || o.saID != resForeign {
		t.Fatal(o)
	}
}

func TestAcceptedRetryAfter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		reads := 0
		result, err := waitForOpJSON(t.Context(), 5, func(ctx context.Context) (map[string]any, error) {
			reads++
			if reads > 1 {
				return map[string]any{"done": true}, nil
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://example.invalid", nil)
			if err != nil {
				t.Fatal(err)
			}
			res := &http.Response{StatusCode: 429, Header: http.Header{"Retry-After": {"2"}}, Body: http.NoBody}
			_, status, err := httpretry.ReadAPIResponse(req, res, 0)
			if err != nil {
				t.Fatal(err)
			}
			return nil, &clierrors.CloudError{Status: status}
		})
		if err != nil || result["done"] != true || reads != 2 || time.Since(start) != 2*time.Second {
			t.Fatal(result, err, reads, time.Since(start))
		}
	})
}

func rotateTestKey(r *Registry) {
	build := r.newEngine
	r.newEngine = func(args map[string]any) (*engine.Engine, error) {
		eng, err := build(args)
		if eng != nil {
			eng.Config.KeyID, eng.Config.Secret = "rotated", "rotated-secret"
		}
		return eng, err
	}
}

func TestRotatedAbsentDelete(t *testing.T) {
	for _, name := range []string{"vpc_delete", "dns_zone_delete", "dns_record_delete", "vpc_route_delete"} {
		for _, mode := range []string{"repeat", "read", "missing_link", "pending", "refused", "bound"} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				faultToolsIsolate(t)
				id := resMine
				args := map[string]any{decls[name].Delete.arg: id, "confirmed": true}
				if name == "vpc_route_delete" {
					args["vpc_id"] = faultVPC
				}
				if strings.HasPrefix(name, "dns") {
					args["type"] = "public"
				}
				writes := 0
				initial := name != "vpc_route_delete"
				api := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
					switch {
					case initial && req.Method == "DELETE":
						writes++
						w.WriteHeader(202)
						fmt.Fprintf(w, `{"id":%q,"done":false}`, receiptOperationID)
					case initial && req.Method == "GET":
						fmt.Fprintf(w, `{"id":%q,"projectId":%q,"name":"test","publicZoneId":%q,"type":"A","status":"ACTIVE"}`, id, raProject, receiptZone)
					case req.Method != "GET":
						writes++
						w.WriteHeader(403)
					case strings.Contains(req.URL.Path, "/operations/"):
						op := map[string]any{"done": mode != "pending", "id": receiptOperationID, "resourceId": id, "description": "private body"}
						if mode == "missing_link" {
							delete(op, "resourceId")
						}
						if mode == "refused" {
							op["error"] = map[string]any{"code": 7, "message": "private body"}
						}
						json.NewEncoder(w).Encode(op)
					case req.URL.Path == "/v1/vpcs/"+faultVPC:
						fmt.Fprintf(w, `{"id":%q,"projectId":%q}`, faultVPC, raProject)
					case strings.HasSuffix(req.URL.Path, "/routes/static"):
						io.WriteString(w, `{"routes":[]}`)
					case req.URL.Path == "/v1/publicZones":
						fmt.Fprintf(w, `{"zones":[{"id":%q,"projectId":%q}]}`, receiptZone, raProject)
					case req.URL.Path == "/v1/privateZones":
						io.WriteString(w, `{"zones":[]}`)
					default:
						w.WriteHeader(404)
						io.WriteString(w, `{"code":5,"message":"not found"}`)
					}
					return true
				}}
				r := waitingRegistry(t, api)
				if initial {
					args["wait"] = false
					if _, answer, bad := callNamed(t, r, name, args); bad || writes != 1 {
						t.Fatal(answer)
					}
					initial = false
					writes = 0
				} else {
					checkpointCall(t, r, name, args, receiptOperationID, id, `{"status":"deleting"}`)
				}
				pending := intent.Pending(intent.Dir(r.StateDir()))
				if len(pending) != 1 || !pending[0].VerificationPending || pending[0].ProjectID != raProject {
					t.Fatal("missing accepted delete", pending)
				}
				fresh := waitingRegistry(t, api)
				fresh.SetStateDir(r.StateDir())
				rotateTestKey(fresh)
				if mode == "bound" {
					fresh.SetProjectPolicy(projectscope.New([]string{raProject}))
				}
				var answer string
				var bad bool
				if mode == "read" {
					_, answer, bad = callNamed(t, fresh, groupOf(name)+"_operation", map[string]any{"operation_id": receiptOperationID})
				} else {
					_, answer, bad = callNamed(t, fresh, name, args)
				}
				if mode == "bound" && (!bad || !madeNotFound(answer)) {
					t.Fatal(answer)
				}
				deny := mode == "missing_link" || mode == "pending" || mode == "refused"
				left := len(intent.Pending(intent.Dir(r.StateDir())))
				if left > 1 || (left == 1) != deny {
					t.Fatal(left, answer)
				}
				if writes != 0 || mode != "bound" && bad != deny || mode == "repeat" && answerStatus(answer) != "already_deleted" || mode != "read" && strings.Contains(answer, "private body") {
					t.Fatal(writes, answer)
				}
				if _, known := fresh.ops.lookup(groupOf(name), receiptOperationID); known {
					t.Fatal("private verification admitted public operation")
				}
			})
		}
	}
}

func TestAcceptedRouteRestart(t *testing.T) {
	for _, scenario := range []string{"immediate", "live", "gone", "incomplete", "terminal"} {
		t.Run(scenario, func(t *testing.T) {
			faultToolsIsolate(t)
			writes := 0
			api := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
				switch {
				case req.Method == "DELETE":
					writes++
					fmt.Fprintf(w, `{"id":%q,"done":true,"resourceId":%q}`, receiptOperationID, resMine)
				case strings.Contains(req.URL.Path, "/operations/"):
					fmt.Fprintf(w, `{"id":%q,"done":true,"resourceId":%q}`, receiptOperationID, resMine)
				case strings.HasSuffix(req.URL.Path, "/routes/static"):
					switch scenario {
					case "gone", "terminal":
						io.WriteString(w, `{"routes":[]}`)
					case "incomplete":
						w.WriteHeader(403)
					default:
						fmt.Fprintf(w, `{"routes":[{"id":%q,"subnet":"192.0.2.0/24","status":"ACTIVE"}]}`, resMine)
					}
				default:
					fmt.Fprintf(w, `{"id":%q,"projectId":%q}`, faultVPC, raProject)
				}
				return true
			}}
			r := waitingRegistry(t, api)
			args := map[string]any{"vpc_id": faultVPC, "route_id": resMine, "confirmed": true}
			if scenario != "immediate" {
				op := ""
				if scenario == "terminal" {
					op = receiptOperationID
				}
				checkpointCall(t, r, "vpc_route_delete", args, op, resMine, `{"status":"deleting"}`)
				fresh := waitingRegistry(t, api)
				fresh.SetStateDir(r.StateDir())
				r = fresh
			}
			m, answer, bad := callNamed(t, r, "vpc_route_delete", args)
			left := len(intent.Pending(intent.Dir(r.StateDir())))
			if scenario == "immediate" {
				log, err := history.ReadAll(history.DirOf(intent.Dir(r.StateDir())), nil)
				if err != nil || len(log.Lines) != 1 || log.Lines[0].Outcome != history.Deleted {
					t.Fatalf("expected deleted: %v %v", log, err)
				}
				if bad || writes != 1 || left != 0 {
					t.Fatal(answer, left)
				}
				return
			}
			if writes != 0 || bad != (scenario == "incomplete") {
				t.Fatal(answer)
			}
			switch scenario {
			case "live":
				if m["status"] != "deleting" || m["next_tool"] != "vpc_routes" || left != 1 {
					t.Fatal(answer)
				}
			case "incomplete":
				if left != 1 {
					t.Fatal("lost receipt")
				}
			default:
				if m["status"] != "already_deleted" || left != 0 {
					t.Fatal(answer)
				}
			}
		})
	}
}

func TestPendingMutationBeforeConsent(t *testing.T) {
	for _, tc := range []struct {
		pending, tool, arg, parent string
		resolved                   bool
	}{
		{"cert_issue_le", "cert_renew", "certificate_id", "", false},
		{"cert_issue_le", "cert_delete", "id", "", false},
		{"dns_zone_delete", "dns_record_delete", "record_id", "zone_id=" + resMine, false},
		{"dns_record_delete", "dns_zone_delete", "id", "", false},
		{"vpc_create", "dns_zone_create", "vpc_id", "", false},
		{"vpc_delete", "dns_zone_unlink", "vpc_id", "", false},
		{"vpc_delete", "lb_create", "", "", true},
		{"vpc_delete", "subnet_delete", "subnet_id", "", true},
		{"vpc_delete", "subnet_create", "", "", true},
	} {
		t.Run(tc.pending+"/"+tc.tool, func(t *testing.T) {
			faultToolsIsolate(t)
			r := waitingRegistry(t, new(networkOperationAPI))
			in := intent.Intent{Tool: tc.pending, AcceptedID: resMine, ProjectID: raProject, VerificationPending: true, Sent: true, Ended: true}
			if tc.pending == "dns_record_delete" {
				in.Target = "zone_id=" + resMine
				in.AcceptedID = resOther
			}
			if _, err := intent.Open(intent.Dir(r.StateDir()), in); err != nil {
				t.Fatal(err)
			}
			args := map[string]any{}
			if tc.arg != "" {
				args[tc.arg] = strings.ToUpper(resMine)
			}
			if tc.arg == "record_id" || tc.arg == "subnet_id" {
				args[tc.arg] = resOther
			}
			h := r.gated(tc.tool, func(context.Context, map[string]any) (*Plan, error) {
				p := &Plan{provenProject: raProject, provenParent: tc.parent, Preview: map[string]any{"message": "preview"}, Execute: func(context.Context) (string, bool) { t.Fatal("executed"); return "", false }}
				if tc.resolved {
					p.provenVPCIDs = []string{resOther, resMine}
				}
				return p, nil
			})
			for _, confirmed := range []bool{false, true} {
				args["confirmed"] = confirmed
				answer, bad := h(t.Context(), args)
				if !bad || answerReason(answer) != clierrors.CodeConfigInvalid || answerStatus(answer) == "confirmation_required" {
					t.Fatal(answer)
				}
			}
		})
	}
}

func TestPendingRecordParent(t *testing.T) {
	faultToolsIsolate(t)
	writes, checks := 0, 0
	gone := false
	api := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
		switch {
		case req.Method == "DELETE":
			writes++
			fmt.Fprintf(w, `{"id":%q,"done":false}`, receiptOperationID)
		case strings.HasSuffix(req.URL.Path, "/"+resMine):
			if gone {
				checks++
				w.WriteHeader(http.StatusNotFound)
				io.WriteString(w, `{"code":5,"message":"not found"}`)
				break
			}
			fmt.Fprintf(w, `{"id":%q,"publicZoneId":%q,"type":"A","name":"www.example.org."}`, resMine, receiptZone)
		default:
			fmt.Fprintf(w, `{"id":%q,"projectId":%q,"name":"example.org.","status":"ACTIVE"}`, receiptZone, raProject)
		}
		return true
	}}
	r := waitingRegistry(t, api)
	if _, a, bad := callNamed(t, r, "dns_record_delete", map[string]any{"record_id": resMine, "type": "public", "wait": false, "confirmed": true}); bad {
		t.Fatal(a)
	}
	left := intent.Pending(intent.Dir(r.StateDir()))
	target := "record_id=" + resMine
	if len(left) != 1 || left[0].Target != target || left[0].AcceptedParent != "zone_id="+receiptZone || !strings.Contains(strings.Join(r.PendingNotes(r.StateDir()), " "), target) {
		t.Error("missing record target")
	}
	fresh := waitingRegistry(t, api)
	fresh.SetStateDir(r.StateDir())
	_, a, bad := callNamed(t, fresh, "dns_zone_delete", map[string]any{"id": receiptZone, "type": "public"})
	if !bad || answerReason(a) != clierrors.CodeConfigInvalid || writes != 1 {
		t.Fatal(a)
	}

	gone = true
	text := doctorOnFake(t, fresh)
	dir := intent.Dir(r.StateDir())
	if checks == 0 || writes != 1 || len(intent.Pending(dir)) != 0 {
		t.Fatal(checks, writes, text)
	}
	log, err := history.ReadAll(history.DirOf(dir), nil)
	if err != nil {
		t.Fatal(err)
	}
	closed := false
	for _, line := range log.Lines {
		if line.Tool == "dns_record_delete" {
			if line.Target != target {
				t.Fatal(line.Target)
			}
			closed = closed || line.Outcome == history.Deleted
		}
	}
	if !closed {
		t.Fatal("missing terminal record deletion in history")
	}
}

func TestPendingCertificateAllowsSensitiveRead(t *testing.T) {
	faultToolsIsolate(t)
	api := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
		if req.Method != "GET" || strings.Contains(req.URL.Path, "private_key") {
			t.Error("unexpected request before consent")
		}
		fmt.Fprintf(w, `{"id":%q,"name":"web"}`, resMine)
		return true
	}}
	r := waitingRegistry(t, api)
	checkpointCall(t, r, "cert_issue_le", map[string]any{"name": "web"}, receiptOperationID, resMine, `{"status":"issuing"}`)
	m, answer, bad := callNamed(t, r, "cert_private_key", map[string]any{"certificate_id": resMine})
	if !bad || m["status"] != "confirmation_required" || len(intent.Pending(intent.Dir(r.StateDir()))) != 1 {
		t.Fatal(answer)
	}
}

func TestSettleAcceptedVPCDelete(t *testing.T) {
	for _, scoped := range []bool{false, true} {
		t.Run(fmt.Sprint(scoped), func(t *testing.T) {
			faultToolsIsolate(t)
			writes := 0
			api := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
				switch {
				case req.Method == "DELETE":
					writes++
					fmt.Fprintf(w, `{"id":%q,"done":true,"resourceId":%q}`, receiptOperationID, faultVPC)
				case strings.Contains(req.URL.Path, "/operations/"):
					fmt.Fprintf(w, `{"id":%q,"done":true,"resourceId":%q}`, receiptOperationID, faultVPC)
				default:
					fmt.Fprintf(w, `{"id":%q,"projectId":%q,"status":"ACTIVE"}`, faultVPC, raProject)
				}
				return true
			}}
			r := waitingRegistry(t, api)
			args := map[string]any{"id": faultVPC, "confirmed": true}
			own := &callRecords{}
			ctx := withCallAuthPin(context.WithValue(t.Context(), callRecordsKey{}, own))
			if scoped {
				r.SetProjectPolicy(projectscope.New([]string{raProject}))
				ctx = withCallProject(ctx, raProject)
			}
			if _, err := r.beginIntent(ctx, "vpc_delete", args); err != nil {
				t.Fatal(err)
			}
			noteDeletedTarget(ctx, raProject, nil, "")
			if marked, err := markSent(ctx, nil); err != nil || !marked {
				t.Fatal(err)
			}
			intent.End(own.open, history.Outcome{Result: history.Unknown})
			dir := intent.Dir(r.StateDir())
			if left := intent.Pending(dir); len(left) != 1 || left[0].AcceptedID != "" || !left[0].Sent {
				t.Fatal("missing interrupted request")
			}
			// A terminal result for a different maker cannot settle this send.
			other := own.open
			other.ID, other.AcceptedID, other.ProjectID = "another", faultVPC, raProject
			other.Key, other.KeyFingerprint = nil, ""
			if settled := r.settleCall(ctx, dir, other, history.Outcome{Result: history.AlreadyDeleted}); len(settled) != 0 || len(intent.Pending(dir)) != 1 {
				t.Fatal("settled without a verified owner")
			}
			m, answer, bad := callNamed(t, r, "vpc_delete", args)
			if bad || m["status"] != "deleted" || writes != 1 || len(intent.Pending(dir)) != 0 {
				t.Fatal(writes, answer)
			}
		})
	}
}

func TestAcceptedDeleteInitialOutcome(t *testing.T) {
	for _, tool := range []string{"vpc_delete", "dns_zone_delete", "dns_record_delete"} {
		for _, scenario := range []string{"done", "no_op_id", "placeholder_op_id", "no_resource", "other_resource", "wait_false", "pending"} {
			t.Run(tool+"/"+scenario, func(t *testing.T) {
				faultToolsIsolate(t)
				writes, polls := 0, 0
				api := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
					switch {
					case req.Method == http.MethodDelete:
						writes++
						op := map[string]any{"id": receiptOperationID, "done": scenario != "pending", "resourceId": resMine}
						switch scenario {
						case "no_op_id":
							op = map[string]any{"done": true}
						case "placeholder_op_id":
							op["id"] = "null"
						case "no_resource":
							delete(op, "resourceId")
						case "other_resource":
							op["resourceId"] = resOther
						}
						json.NewEncoder(w).Encode(op)
					case strings.Contains(req.URL.Path, "/operations/"):
						polls++
						if scenario != "pending" && scenario != "wait_false" {
							w.WriteHeader(http.StatusNotFound)
							break
						}
						fmt.Fprintf(w, `{"id":%q,"done":false,"resourceId":%q}`, receiptOperationID, resMine)
					default:
						fmt.Fprintf(w, `{"id":%q,"projectId":%q,"publicZoneId":%q,"name":"www","type":"A","status":"ACTIVE"}`, resMine, raProject, receiptZone)
					}
					return true
				}}
				r := waitingRegistry(t, api)
				noWait := scenario == "wait_false" || scenario == "pending"
				args := map[string]any{decls[tool].Delete.arg: resMine, "confirmed": true}
				if noWait {
					args["wait"] = false
				}
				if strings.HasPrefix(tool, "dns") {
					args["type"] = "public"
				}
				dir := intent.Dir(r.StateDir())
				m, answer, bad := callNamed(t, r, tool, args)
				left := intent.Pending(dir)
				if writes != 1 || polls != 0 {
					t.Fatal(writes, polls, answer)
				}
				if scenario == "no_op_id" && tool == "vpc_delete" {
					// The VPC client rejects a missing ID before acceptance.
					if !bad || m["reason"] != clierrors.CodeAPIError || !answerOutcomeUnknown(answer) || len(left) != 1 || !left[0].Sent || left[0].VerificationPending {
						t.Fatal(len(left), answer)
					}
					return
				}
				if bad {
					t.Fatal(answer)
				}
				if scenario == "no_op_id" || scenario == "placeholder_op_id" {
					if m["status"] != "deleting" || m["operation_id"] != nil || len(left) != 1 || !left[0].VerificationPending || left[0].AcceptedOperation != "" || left[0].AcceptedID != resMine {
						t.Fatal(len(left), answer)
					}
					return
				}
				if m["operation_id"] != receiptOperationID {
					t.Fatal(answer)
				}
				if !noWait && scenario != "other_resource" {
					if m["status"] != "deleted" || len(left) != 0 {
						t.Fatal(answer)
					}
					return
				}
				if m["status"] != "deleting" || len(left) != 1 || !left[0].VerificationPending || len(left[0].OperationMAC) == 0 {
					t.Fatal(answer)
				}
				if noWait {
					fresh := waitingRegistry(t, api)
					fresh.SetStateDir(r.StateDir())
					m, answer, bad = callNamed(t, fresh, tool, args)
					if bad || m["status"] != "deleting" || writes != 1 || polls != 1 || len(intent.Pending(dir)) != 1 {
						t.Fatal(writes, polls, answer)
					}
				}
			})
		}
	}
}
