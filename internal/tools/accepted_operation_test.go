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
			if name == "vpc_route_delete" && op != receiptOperationID {
				continue
			}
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
						fmt.Fprintf(w, `{"routes":[{"id":%q,"subnet":"192.0.2.0/24","status":"ACTIVE"}]}`, resMine)
					case gone:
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
				args["wait"] = false
				if _, text, bad := callNamed(t, r, name, args); bad || writes != 1 {
					t.Fatal(text)
				}
				for _, absent := range []bool{false, true} {
					gone = absent
					m, text, bad := callNamed(t, r, name, args)
					if bad || writes != 1 || (!gone && (m["status"] != "deleting" || m["next_tool"] != strings.TrimSuffix(name, "_delete")+"_get")) || gone && (m["status"] != "already_deleted" || len(intent.Pending(intent.Dir(root))) != 0) {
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
