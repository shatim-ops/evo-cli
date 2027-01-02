// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
)

const receiptZone = "00000000-0000-4000-8000-0000000000a1"
const receiptOperationID = "00000000-0000-4000-8000-0000000000c1"

type networkOperationAPI struct {
	posts, polls   int
	onPost         func()
	postOpID       string
	postResourceID string
	operation      map[string]any
	opStatus       int
	incompleteList bool
	visibleRoute   string
}

func (a *networkOperationAPI) RoundTrip(req *http.Request) (*http.Response, error) {
	out := httptest.NewRecorder()
	switch path := req.URL.Path; {
	case req.Method == http.MethodPost:
		a.posts++
		if a.onPost != nil {
			a.onPost()
		}
		opID := a.postOpID
		if opID == "" {
			opID = receiptOperationID
		}
		resp := map[string]any{"id": opID, "done": false}
		if a.postResourceID != "" {
			resp["resourceId"] = a.postResourceID
		}
		_ = json.NewEncoder(out).Encode(resp)
	case strings.HasPrefix(path, "/v1/operations/") || strings.HasPrefix(path, "/v1/vpcs/operations/"):
		a.polls++
		if a.opStatus != 0 {
			out.Header().Set("Content-Type", "application/json")
			out.WriteHeader(a.opStatus)
			_, _ = io.WriteString(out, `{"message":"operation not found"}`)
			break
		}
		if !strings.HasSuffix(path, "/"+receiptOperationID) {
			http.NotFound(out, req)
			break
		}
		op := a.operation
		if op == nil {
			op = map[string]any{"id": receiptOperationID, "done": true}
		}
		_ = json.NewEncoder(out).Encode(op)
	case path == "/v1/publicZones":
		_ = json.NewEncoder(out).Encode(map[string]any{"zones": []map[string]any{{"id": receiptZone, "domain": "east.example.", "projectId": raProject}}})
	case path == "/v1/privateZones":
		_, _ = io.WriteString(out, `{"zones":[]}`)
	case path == "/v1/vpcs/"+faultVPC:
		_ = json.NewEncoder(out).Encode(map[string]any{"id": faultVPC, "projectId": raProject})
	case path == "/v1/publicRecordsSole":
		_, _ = io.WriteString(out, `{"records":[]}`)
	case strings.HasSuffix(path, "/routes/static"):
		if a.visibleRoute != "" {
			_ = json.NewEncoder(out).Encode(map[string]any{"routes": []any{map[string]any{"id": a.visibleRoute, "subnet": "198.51.100.0/24", "status": "ACTIVE"}}})
		} else if a.incompleteList {
			_, _ = io.WriteString(out, `{"routes":[{"subnet":"broken"}]}`)
		} else {
			_, _ = io.WriteString(out, `{"routes":[]}`)
		}
	default:
		http.NotFound(out, req)
	}
	return out.Result(), nil
}

func TestNetworkCreateOperationReceiptSurvivesRestart(t *testing.T) {
	for _, tc := range []struct {
		tool, op, idField, change string
		value                     any
		args                      map[string]any
	}{
		{"dns_record_create", "dns_operation", "record_id", "ttl", 600,
			map[string]any{"zone_id": receiptZone, "type": "public", "name": "www", "record_type": "A", "value": "192.0.2.1"}},
		{"vpc_route_create", "vpc_operation", "route_id", "next_hop_vip_id", "00000000-0000-4000-8000-000000000002",
			map[string]any{"vpc_id": faultVPC, "subnet": "192.0.2.3/24", "next_hop_vip_id": "00000000-0000-4000-8000-000000000001"}},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			api := new(networkOperationAPI)
			reg := waitingRegistry(t, api)
			first := maps.Clone(tc.args)
			first["confirmed"] = true
			m, answer, failed := callNamed(t, reg, tc.tool, first)
			if failed || api.posts != 1 || m[tc.idField] != nil || m["operation_id"] != receiptOperationID || m["next_tool"] != tc.op {
				t.Fatalf("first create: %d posts, %s", api.posts, answer)
			}
			root, _ := reg.stateDir()
			fresh := waitingRegistry(t, api)
			fresh.SetStateDir(root)
			later := clock.Now().Add(madeListGrace / 2)
			originalNow := clock.Now
			clock.Now = func() time.Time { return later }
			t.Cleanup(func() { clock.Now = originalNow })
			again := maps.Clone(first)
			again[tc.change] = tc.value
			for _, confirmed := range []bool{false, true} {
				again["confirmed"] = confirmed
				m, answer, failed = callNamed(t, fresh, tc.tool, again)
				ref, _ := m["repeat_of"].(map[string]any)
				next, _ := m["next_args"].(map[string]any)
				if failed || ref["operation_id"] != receiptOperationID || ref["id"] != nil || m["next_tool"] != tc.op ||
					next["operation_id"] != receiptOperationID || api.posts != 1 || madeFiles(t, fresh) != 1 || api.polls == 0 {
					t.Fatalf("confirmed=%v: %d posts, %d polls: %s", confirmed, api.posts, api.polls, answer)
				}
			}
			later = later.Add(madeMaxAge + time.Hour)
			for _, confirmed := range []bool{false, true} {
				again["confirmed"] = confirmed
				m, answer, _ = callNamed(t, fresh, tc.tool, again)
				if m["status"] != "confirmation_required" || retryTokenOf(m) == "" || api.posts != 1 || madeFiles(t, fresh) != 1 {
					t.Fatalf("expired receipt, confirmed=%v: %d posts: %s", confirmed, api.posts, answer)
				}
			}
		})
	}

	const nonUUIDOp = "op-123"
	const sampleResourceID = "00000000-0000-4000-8000-0000000000b1"
	for _, tc := range []struct {
		tool, fallbackTool, fallbackKey, fallbackVal, idField, change string
		value                                                         any
		args                                                          map[string]any
	}{
		{"dns_record_create", "dns_records", "zone_id", receiptZone, "record_id", "ttl", 600,
			map[string]any{"zone_id": receiptZone, "type": "public", "name": "www", "record_type": "A", "value": "192.0.2.1"}},
		{"vpc_route_create", "vpc_routes", "vpc_id", faultVPC, "route_id", "next_hop_vip_id", "00000000-0000-4000-8000-000000000002",
			map[string]any{"vpc_id": faultVPC, "subnet": "192.0.2.3/24", "next_hop_vip_id": "00000000-0000-4000-8000-000000000001"}},
	} {
		for _, opCase := range []struct {
			name, opID, forbidden string
		}{
			{"non_uuid_op", nonUUIDOp, nonUUIDOp},
			{"hostile_op", hostileName, hostileMarker},
		} {
			for _, bound := range []bool{false, true} {
				for _, resID := range []string{"", sampleResourceID} {
					mode := "unrestricted"
					if bound {
						mode = "project_bound"
					}
					idCase := "without_resource_id"
					if resID != "" {
						idCase = "with_resource_id"
					}
					t.Run(tc.tool+"_"+opCase.name+"_"+mode+"_"+idCase, func(t *testing.T) {
						api := &networkOperationAPI{postOpID: opCase.opID, postResourceID: resID}
						reg := waitingRegistry(t, api)
						policy := projectscope.New([]string{raProject})
						if bound {
							reg.SetProjectPolicy(policy)
						}
						first := maps.Clone(tc.args)
						first["confirmed"] = true
						m, answer, failed := callNamed(t, reg, tc.tool, first)
						if failed || api.posts != 1 || api.polls != 0 {
							t.Fatalf("first create: failed=%v posts=%d polls=%d answer=%s", failed, api.posts, api.polls, answer)
						}
						if m["operation_id"] != opCase.opID {
							t.Fatalf("first create operation_id=%v, want %q: %s", m["operation_id"], opCase.opID, answer)
						}
						if untrusted, _ := m["_untrusted"].([]any); !slices.Contains(untrusted, any("operation_id")) {
							t.Fatalf("first create missing operation_id in _untrusted: %s", answer)
						}
						if resID == "" {
							if m[tc.idField] != nil {
								t.Fatalf("first create unexpected %s=%v: %s", tc.idField, m[tc.idField], answer)
							}
						} else if m[tc.idField] != resID {
							t.Fatalf("first create %s=%v, want %q: %s", tc.idField, m[tc.idField], resID, answer)
						}
						verifyFallback := func(stepReg *Registry, stepMap map[string]any, stepAnswer string) {
							t.Helper()
							if stepMap["next_tool"] != tc.fallbackTool {
								t.Fatalf("next_tool=%v, want %q: %s", stepMap["next_tool"], tc.fallbackTool, stepAnswer)
							}
							nextArgs, _ := stepMap["next_args"].(map[string]any)
							if nextArgs[tc.fallbackKey] != tc.fallbackVal {
								t.Fatalf("next_args=%v, want %s=%q: %s", nextArgs, tc.fallbackKey, tc.fallbackVal, stepAnswer)
							}
							if nextJSON, err := json.Marshal(nextArgs); err != nil || strings.Contains(string(nextJSON), opCase.forbidden) || strings.ContainsAny(string(nextJSON), "\n\r") {
								t.Fatalf("next_args leaked operation id: %s", nextJSON)
							}
							if _, hasConfirmed := nextArgs["confirmed"]; hasConfirmed {
								t.Fatalf("next_args contains confirmed: %s", stepAnswer)
							}
							tl, ok := stepReg.Lookup(tc.fallbackTool)
							if !ok {
								t.Fatalf("missing fallback tool %q", tc.fallbackTool)
							}
							if err := CheckArgs(tl, maps.Clone(nextArgs)); err != nil {
								t.Fatalf("CheckArgs(%s, %v) failed: %v", tc.fallbackTool, nextArgs, err)
							}
							if _, readText, readErr := callNamed(t, stepReg, tc.fallbackTool, maps.Clone(nextArgs)); readErr {
								t.Fatalf("fallback read %s(%v) failed: %s", tc.fallbackTool, nextArgs, readText)
							}
						}
						verifyFallback(reg, m, answer)
						if madeFiles(t, reg) != 1 {
							t.Fatalf("expected 1 made receipt, got %d", madeFiles(t, reg))
						}
						root, _ := reg.stateDir()
						receipts, err := filepath.Glob(filepath.Join(MadeDir(root), "*.json"))
						if err != nil || len(receipts) != 1 {
							t.Fatalf("glob made receipts: %v (%v)", receipts, err)
						}
						receiptBytes, err := os.ReadFile(receipts[0])
						if err != nil {
							t.Fatalf("read made receipt: %v", err)
						}
						if strings.Contains(string(receiptBytes), opCase.forbidden) || strings.Contains(string(receiptBytes), opCase.opID) {
							t.Fatalf("made receipt leaked non-UUID operation id: %s", receiptBytes)
						}

						fresh := waitingRegistry(t, api)
						fresh.SetStateDir(root)
						if bound {
							fresh.SetProjectPolicy(policy)
						}
						later := clock.Now().Add(madeListGrace / 2)
						originalNow := clock.Now
						clock.Now = func() time.Time { return later }
						t.Cleanup(func() { clock.Now = originalNow })
						again := maps.Clone(first)
						again[tc.change] = tc.value
						for _, confirmed := range []bool{false, true} {
							again["confirmed"] = confirmed
							m, answer, failed = callNamed(t, fresh, tc.tool, again)
							if failed || api.posts != 1 || api.polls != 0 || madeFiles(t, fresh) != 1 {
								t.Fatalf("repeat confirmed=%v: failed=%v posts=%d polls=%d made=%d answer=%s",
									confirmed, failed, api.posts, api.polls, madeFiles(t, fresh), answer)
							}
							if m["status"] != "waiting" || strings.Contains(answer, opCase.forbidden) || strings.Contains(answer, opCase.opID) {
								t.Fatalf("repeat confirmed=%v unexpected answer: %s", confirmed, answer)
							}
							ref, _ := m["repeat_of"].(map[string]any)
							if ref["operation_id"] != nil {
								t.Fatalf("repeat confirmed=%v leaked operation_id in repeat_of: %s", confirmed, answer)
							}
							if resID == "" {
								if ref["id"] != nil {
									t.Fatalf("repeat confirmed=%v unexpected repeat_of.id=%v: %s", confirmed, ref["id"], answer)
								}
							} else if ref["id"] != resID {
								t.Fatalf("repeat confirmed=%v repeat_of.id=%v, want %q: %s", confirmed, ref["id"], resID, answer)
							}
							verifyFallback(fresh, m, answer)
						}

						later = later.Add(madeMaxAge + time.Hour)
						for _, confirmed := range []bool{false, true} {
							again["confirmed"] = confirmed
							m, answer, _ = callNamed(t, fresh, tc.tool, again)
							if m["status"] != "confirmation_required" || retryTokenOf(m) == "" || api.posts != 1 || api.polls != 0 || madeFiles(t, fresh) != 1 {
								t.Fatalf("expired receipt confirmed=%v: posts=%d polls=%d answer=%s", confirmed, api.posts, api.polls, answer)
							}
						}
					})
				}
			}
		}
	}
}

func TestNetworkCreateUnwritableReceiptKeepsSentIntent(t *testing.T) {
	api := new(networkOperationAPI)
	reg := waitingRegistry(t, api)
	policy := projectscope.New([]string{raProject})
	reg.SetProjectPolicy(policy)
	root, _ := reg.stateDir()
	api.onPost = func() {
		if err := os.WriteFile(MadeDir(root), []byte("blocked"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	args := map[string]any{"vpc_id": faultVPC, "subnet": "192.0.2.0/24", "next_hop_vip_id": "00000000-0000-4000-8000-000000000001", "confirmed": true}
	_, answer, failed := callNamed(t, reg, "vpc_route_create", args)
	if failed || api.posts != 1 {
		t.Fatalf("first create: %d posts, %s", api.posts, answer)
	}
	open := intent.Pending(intent.Dir(root))
	if len(open) != 1 || !open[0].Sent || !open[0].Ended || open[0].AcceptedOperation != receiptOperationID {
		t.Fatalf("accepted operation without a receipt lost its sent intent: %+v", open)
	}
	restarted := waitingRegistry(t, api)
	restarted.SetStateDir(root)
	restarted.SetProjectPolicy(policy)
	for _, repaired := range []bool{false, true} {
		if repaired {
			if err := os.Remove(MadeDir(root)); err != nil {
				t.Fatal(err)
			}
		}
		m, answer, failed := callNamed(t, restarted, "vpc_route_create", args)
		step, _ := m["next_args"].(map[string]any)
		if failed || api.posts != 1 || m["status"] != "waiting" || m["next_tool"] != "vpc_operation" || step["operation_id"] != receiptOperationID {
			t.Fatalf("replayed create after receipt failure: %d posts, %s", api.posts, answer)
		}
		if _, text, bad := callNamed(t, restarted, "vpc_operation", step); bad || api.polls == 0 {
			t.Fatalf("bound read of saved operation: %s", text)
		}
		if repaired && (len(intent.Pending(intent.Dir(root))) != 0 || madeFiles(t, restarted) != 1) {
			t.Fatal("terminal receipt was not handed off after storage recovered")
		}
	}
}

func TestNetworkReceiptCleanupRequiresMatchingProjectAndParent(t *testing.T) {
	const id = "shared-route"
	reg := apiFakeRegistry(t, &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
		switch req.URL.Path {
		case "/v1/vpcs/" + faultVPC:
			fmt.Fprintf(w, `{"id":%q,"projectId":"a1"}`, faultVPC)
		case "/v1/vpcs/" + faultVPC + "/routes/static":
			fmt.Fprintf(w, `{"routes":[{"id":%q,"subnet":"192.0.2.0/24"}]}`, id)
		default:
			t.Fatalf("unexpected route lookup: %s", req.URL)
		}
		return true
	}})
	base := reg.newEngine
	reg.newEngine = func(args map[string]any) (*engine.Engine, error) {
		eng, err := base(args)
		eng.Config.ProjectID = stringArg(args, "ProjectID")
		return eng, err
	}
	reg.SetProjectPolicy(projectscope.New([]string{"a1", "a2"}))
	root, _ := reg.stateDir()
	dir := MadeDir(root)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	eng, err := reg.newEngine(map[string]any{"ProjectID": "a1"})
	if err != nil {
		t.Fatal(err)
	}
	target := "vpc_id=" + faultVPC
	record := madeCall{Tool: "vpc_route_create", Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng), ProjectID: "a1",
		Target: target, Name: "192.0.2.0/24", ID: id, StartedAt: time.Unix(1, 0)}
	write := func(m madeCall) (string, []byte) {
		t.Helper()
		path := filepath.Join(dir, networkMadeKey(m))
		b, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, b, 0600); err != nil {
			t.Fatal(err)
		}
		return path, b
	}
	ours, _ := write(record)
	kept := map[string][]byte{}
	for _, change := range []func(*madeCall){
		func(m *madeCall) { m.ProjectID = "foreign" },
		func(m *madeCall) { m.ProjectID = "" },
		func(m *madeCall) { m.ProjectID = "a2" },
		func(m *madeCall) { m.Target = "vpc_id=another" },
		func(m *madeCall) { m.Tool = "pg_create" },
		func(m *madeCall) { m.Name = "10.0.0.0/8"; m.KeyFingerprint = "different-access-key" },
		func(m *madeCall) { m.Key = nil; m.Name = "198.51.100.0/24" },
	} {
		m := record
		change(&m)
		path, b := write(m)
		kept[path] = b
	}
	ctx := withCallProject(context.Background(), "a1")
	args := map[string]any{"vpc_id": faultVPC, "route_id": id}
	p, err := reg.networkDeletePlan("vpc_route_create", func(context.Context, map[string]any) (*Plan, error) {
		return &Plan{Execute: func(context.Context) (string, bool) { return `{"status":"deleted"}`, false }}, nil
	})(ctx, args)
	if err != nil {
		t.Fatal(err)
	}
	if _, failed := p.Execute(ctx); failed {
		t.Fatal("route delete failed")
	}
	if _, err := os.Stat(ours); !os.IsNotExist(err) {
		t.Fatalf("own receipt after successful delete: %v", err)
	}
	for p, b := range kept {
		after, err := os.ReadFile(p)
		if err != nil || !bytes.Equal(b, after) {
			t.Fatalf("unrelated receipt changed: %s %v", p, err)
		}
	}
}

func TestAcceptedSNATReceiptGuardsItsNameAndZone(t *testing.T) {
	const id = "00000000-0000-4000-8000-0000000000e2"
	const other = "00000000-0000-4000-8000-0000000000a2"
	api := &natWaitAPI{readyOnPost: true}
	reg := waitingRegistry(t, api)
	first := map[string]any{"name": "evo-n", "availability_zone_id": receiptZone, "confirmed": true}
	m, answer, failed := callNamed(t, reg, "snat_create", first)
	if failed || api.posts != 1 || m["status"] != "created" {
		t.Fatalf("first create: %d posts, %s", api.posts, answer)
	}
	for _, tc := range []struct{ name, zone, listedID, listedZone string }{
		{"egress-two", receiptZone, "", ""},
		{"evo-n", other, "", ""},
		{"evo-n", receiptZone, other, receiptZone},
		{"evo-n", receiptZone, id, other},
	} {
		api.listed = tc.listedID != ""
		api.listedID, api.listedZone = tc.listedID, tc.listedZone
		args := map[string]any{"name": tc.name, "availability_zone_id": tc.zone, "confirmed": true}
		m, answer, failed = callNamed(t, reg, "snat_create", args)
		rep, _ := m["repeat_of"].(map[string]any)
		if failed || rep["id"] != id || m["existing_id"] != nil || madeFiles(t, reg) != 1 || api.posts != 1 {
			t.Fatalf("overlapping or unproved gateway %+v: %d posts, %s", tc, api.posts, answer)
		}
	}
	api.listedID, api.listedZone = id, receiptZone
	m, answer, failed = callWithoutNewApproval(t, reg, "snat_create", first)
	if !failed || m["existing_id"] != id || madeFiles(t, reg) != 0 || api.posts != 1 {
		t.Fatalf("listed: %d posts, %s", api.posts, answer)
	}
}

func TestBoundNetworkOperationReceiptAfterRestart(t *testing.T) {
	for _, changed := range []bool{false, true} {
		t.Run(map[bool]string{false: "saved operation", true: "modified operation"}[changed], func(t *testing.T) {
			api := new(networkOperationAPI)
			reg := waitingRegistry(t, api)
			policy := projectscope.New([]string{raProject})
			reg.SetProjectPolicy(policy)
			args := map[string]any{"vpc_id": faultVPC, "subnet": "192.0.2.0/24", "next_hop_vip_id": "00000000-0000-4000-8000-000000000001", "confirmed": true}
			m, answer, failed := callNamed(t, reg, "vpc_route_create", args)
			if failed || m["operation_id"] != receiptOperationID || api.posts != 1 {
				t.Fatalf("first create: %d posts, %s", api.posts, answer)
			}
			root, _ := reg.stateDir()
			fresh := waitingRegistry(t, api)
			fresh.SetStateDir(root)
			fresh.SetProjectPolicy(policy)
			const other = "another-operation"
			if changed {
				files, err := filepath.Glob(filepath.Join(MadeDir(root), "*.json"))
				if err != nil || len(files) != 1 {
					t.Fatal(files, err)
				}
				data, err := os.ReadFile(files[0])
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(files[0], bytes.ReplaceAll(data, []byte(receiptOperationID), []byte(other)), 0600); err != nil {
					t.Fatal(err)
				}
			}
			m, answer, failed = callNamed(t, fresh, "vpc_route_create", args)
			if api.posts != 1 {
				t.Fatalf("duplicate create: %s", answer)
			}
			if changed {
				if !failed || api.polls != 0 || strings.Contains(answer, other) || m["interrupted"] == nil {
					t.Fatalf("modified receipt used: %s", answer)
				}
			} else if failed || api.polls != 1 || m["next_tool"] != "vpc_operation" {
				t.Fatalf("accepted operation lost after restart: %d polls, %s", api.polls, answer)
			}
		})
	}
}

func TestNetworkReceiptsRequireTheOriginalAccessKey(t *testing.T) {
	api := &natWaitAPI{readyOnPost: true}
	root := t.TempDir()
	registry := func(key string) *Registry {
		r := waitingRegistry(t, api)
		r.SetStateDir(root)
		build := r.newEngine
		r.newEngine = func(over map[string]any) (*engine.Engine, error) {
			eng, err := build(over)
			if eng != nil {
				eng.Config.ServiceAccountID = "same-account"
				// Neither credential has a verified subject. Equal profile
				// strings alone must not authorize the second key.
				eng.Auth = subToken{}
				eng.Config.KeyID = key
			}
			return eng, err
		}
		return r
	}
	args := map[string]any{"name": "evo-n", "availability_zone_id": receiptZone, "confirmed": true}
	first := registry("first-key")
	if _, text, bad := callNamed(t, first, "snat_create", args); bad || api.posts != 1 {
		t.Fatalf("first create: %s", text)
	}
	files, err := filepath.Glob(filepath.Join(MadeDir(root), "*.json"))
	if err != nil || len(files) != 1 {
		t.Fatal(files, err)
	}
	before, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	other := registry("second-key")
	m, text, bad := callNamed(t, other, "snat_create", args)
	if !bad || m["interrupted"] == nil || m["repeat_of"] != nil || api.posts != 1 {
		t.Fatalf("another key read or repeated the create: %s", text)
	}
	eng, err := other.engineOfCall(args)
	if err != nil {
		t.Fatal(err)
	}
	rec := intent.Intent{Tool: "snat_create", Name: "evo-n", Target: "availability_zone_id=" + receiptZone, ProjectID: eng.Config.ProjectID, Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng)}
	if other.rememberMade(t.Context(), rec, nil, `{"status":"created","nat_gateway":{"id":"other"}}`, eng) {
		t.Fatal("another key replaced the receipt")
	}
	after, err := os.ReadFile(files[0])
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("original receipt changed: %v", err)
	}
}

func TestDamagedGatewayReceiptStillGuardsBothSlots(t *testing.T) {
	api := &natWaitAPI{readyOnPost: true}
	reg := waitingRegistry(t, api)
	root, _ := reg.stateDir()
	create := func(name, zone string) (map[string]any, string, bool) {
		return callNamed(t, reg, "snat_create", map[string]any{"name": name, "availability_zone_id": zone, "confirmed": true})
	}
	if _, text, bad := create("evo-n", receiptZone); bad || api.posts != 1 {
		t.Fatalf("first create: %s", text)
	}
	files, err := filepath.Glob(filepath.Join(MadeDir(root), "*.json"))
	if err != nil || len(files) != 1 {
		t.Fatal(files, err)
	}
	const otherZone = "00000000-0000-4000-8000-0000000000a2"
	for _, data := range []string{"{", "{}"} {
		if err := os.WriteFile(files[0], []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		for _, c := range []struct{ name, zone string }{{"valid-other-name", receiptZone}, {"evo-n", otherZone}} {
			m, text, bad := create(c.name, c.zone)
			if !bad || m["interrupted"] == nil || api.posts != 1 {
				t.Fatalf("damaged receipt, overlapping gateway: %d posts, %s", api.posts, text)
			}
		}
	}
	if _, text, bad := create("independent", otherZone); bad || api.posts != 2 {
		t.Fatalf("independent create: %d posts, %s", api.posts, text)
	}
}

func retryTokenOf(m map[string]any) string {
	cut, _ := m["interrupted"].(map[string]any)
	return stringArg(cut, "retry_confirmation")
}

func TestNetworkReceiptDirectoryMustBeADirectory(t *testing.T) {
	for _, directory := range []struct {
		name string
		path func(string) string
	}{{"pending", MadeDir}, {"observed", readyGatewayDir}} {
		t.Run(directory.name, func(t *testing.T) {
			api := &natWaitAPI{readyOnPost: true}
			r := waitingRegistry(t, api)
			root, _ := r.stateDir()
			if err := os.MkdirAll(intent.Dir(root), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(directory.path(root), []byte("blocked"), 0600); err != nil {
				t.Fatal(err)
			}
			m, answer, bad := callNamed(t, r, "snat_create", map[string]any{"name": "evo-n", "availability_zone_id": receiptZone, "confirmed": true})
			if !bad || m["interrupted"] == nil || api.posts != 0 {
				t.Fatalf("invalid receipt directory: %d sends: %s", api.posts, answer)
			}
		})
	}
}

func TestAcceptedNetworkOperationNeedsFreshConsentToRecreate(t *testing.T) {
	for _, evidence := range []string{"operation receipt", "sent intent"} {
		t.Run(evidence, func(t *testing.T) {
			for _, tc := range []struct {
				name       string
				age        time.Duration
				op         map[string]any
				opStatus   int
				incomplete bool
				ask        bool
			}{
				{"running despite error", 0, map[string]any{"done": false, "error": map[string]any{"code": 7, "message": "refused"}}, 0, false, false},
				{"operation failed", 0, map[string]any{"done": true, "error": map[string]any{"code": 7, "message": "refused"}}, 0, false, true},
				{"done and absent after grace", madeListGrace + time.Second, map[string]any{"done": true}, 0, false, true},
				{"operation missing after grace", madeListGrace + time.Second, nil, http.StatusNotFound, false, true},
				{"running past lifetime", madeMaxAge + time.Hour, map[string]any{"done": false}, 0, false, true},
				{"operation missing within grace", time.Minute, nil, http.StatusNotFound, false, false},
				{"done with incomplete resource list", madeListGrace + time.Second, map[string]any{"done": true}, 0, true, false},
			} {
				t.Run(tc.name, func(t *testing.T) {
					api := new(networkOperationAPI)
					r := waitingRegistry(t, api)
					root, _ := r.stateDir()
					policy := projectscope.New([]string{raProject})
					r.SetProjectPolicy(policy)
					if evidence == "sent intent" {
						api.onPost = func() {
							if err := os.WriteFile(MadeDir(root), []byte("blocked"), 0600); err != nil {
								t.Fatal(err)
							}
						}
					}
					args := map[string]any{"vpc_id": faultVPC, "subnet": "192.0.2.0/24", "next_hop_vip_id": "00000000-0000-4000-8000-000000000001", "confirmed": true}
					if _, text, bad := callNamed(t, r, "vpc_route_create", args); bad || api.posts != 1 {
						t.Fatalf("first create: %s", text)
					}
					if evidence == "sent intent" && tc.name != "operation failed" {
						if err := os.Remove(MadeDir(root)); err != nil {
							t.Fatal(err)
						}
						api.onPost = nil
					}
					api.opStatus, api.operation, api.incompleteList = tc.opStatus, tc.op, tc.incomplete
					if api.operation != nil {
						api.operation["id"] = receiptOperationID
					}
					now := clock.Now().Add(tc.age)
					restore := clock.Now
					clock.Now = func() time.Time { return now }
					t.Cleanup(func() { clock.Now = restore })
					fresh := waitingRegistry(t, api)
					fresh.SetStateDir(root)
					fresh.SetProjectPolicy(policy)
					first, text, _ := callNamed(t, fresh, "vpc_route_create", args)
					token := retryTokenOf(first)
					if api.posts != 1 || api.polls == 0 || (token != "") != tc.ask {
						t.Fatalf("%d sends, %d polls: %s", api.posts, api.polls, text)
					}
					if !tc.ask {
						if first["status"] != "waiting" {
							t.Fatalf("unproven: %s", text)
						}
						return
					}
					if first["status"] != "confirmation_required" {
						t.Fatal(text)
					}
					if m, text, _ := callNamed(t, fresh, "vpc_route_create", args); retryTokenOf(m) == "" || api.posts != 1 {
						t.Fatalf("bare confirmation: %s", text)
					}
					args["retry_confirmation"] = token
					if _, text, bad := callNamed(t, fresh, "vpc_route_create", args); bad || api.posts != 2 {
						t.Fatalf("approved: %d sends: %s", api.posts, text)
					}
					if _, text, _ := callNamed(t, fresh, "vpc_route_create", args); api.posts != 2 {
						t.Fatalf("replayed: %d sends: %s", api.posts, text)
					}
				})
			}
		})
	}
}

func TestReadyGatewayRemovedOutsideTheStateDirectory(t *testing.T) {
	for _, evidence := range []string{"ready on a later repeat", "ready in the create wait", "accepted ID without receipt"} {
		t.Run(evidence, func(t *testing.T) {
			api := &natWaitAPI{readyOnPost: evidence != "ready in the create wait", listAfterPost: evidence == "ready in the create wait"}
			r := waitingRegistry(t, api)
			root, _ := r.stateDir()
			if evidence == "accepted ID without receipt" {
				api.onPost = func() {
					if err := os.WriteFile(MadeDir(root), []byte("blocked"), 0600); err != nil {
						t.Fatal(err)
					}
				}
			}
			args := map[string]any{"name": "evo-n", "availability_zone_id": receiptZone, "confirmed": true}
			if m, text, bad := callNamed(t, r, "snat_create", args); bad || m["status"] != "created" || api.posts != 1 {
				t.Fatalf("first: %d posts: %s", api.posts, text)
			}
			api.listed = true
			if evidence == "ready on a later repeat" {
				if m, text, _ := callWithoutNewApproval(t, r, "snat_create", args); m["existing_id"] == nil {
					t.Fatal(text)
				}
			}
			if evidence == "accepted ID without receipt" {
				open := intent.Pending(intent.Dir(root))
				if len(open) != 1 || open[0].AcceptedID == "" || open[0].AcceptedOperation != "" {
					t.Fatalf("missing accepted ID: %+v", open)
				}
			} else {
				ready, err := os.ReadDir(readyGatewayDir(root))
				if err != nil || len(ready) != 1 || madeFiles(t, r) != 0 {
					t.Fatalf("completed gateway still pending or missing its observation: %v, %v", ready, err)
				}
			}
			other := waitingRegistry(t, api)
			if m, text, bad := callNamed(t, other, "snat_delete", map[string]any{"id": "00000000-0000-4000-8000-0000000000e2", "confirmed": true}); bad || m["status"] != "deleted" {
				t.Fatalf("delete in a different state directory: %s", text)
			}
			now := clock.Now().Add(48 * time.Hour)
			restore := clock.Now
			clock.Now = func() time.Time { return now }
			t.Cleanup(func() { clock.Now = restore })
			fresh := waitingRegistry(t, api)
			fresh.SetStateDir(root)
			m, text, _ := callNamed(t, fresh, "snat_create", args)
			token := retryTokenOf(m)
			if token == "" || m["status"] != "confirmation_required" || api.posts != 1 {
				t.Fatalf("out-of-band deletion: %d posts: %s", api.posts, text)
			}
			args["retry_confirmation"] = token
			if _, text, bad := callNamed(t, fresh, "snat_create", args); bad || api.posts != 2 {
				t.Fatalf("approved: %d posts: %s", api.posts, text)
			}
			if _, text, _ := callNamed(t, fresh, "snat_create", args); api.posts != 2 {
				t.Fatalf("duplicate: %s", text)
			}
		})
	}
}

func assertDecodedCleanStrings(t *testing.T, label string, v any, forbidden ...string) {
	t.Helper()
	switch x := v.(type) {
	case string:
		if hasDisallowedReceiptIDRune(x) {
			t.Fatalf("%s contains control or disallowed rune: %q", label, x)
		}
		for _, bad := range forbidden {
			if bad != "" && strings.Contains(x, bad) {
				t.Fatalf("%s leaked forbidden value %q in %q", label, bad, x)
			}
		}
	case map[string]any:
		for k, val := range x {
			assertDecodedCleanStrings(t, label+"."+k, val, forbidden...)
		}
	case []any:
		for i, val := range x {
			assertDecodedCleanStrings(t, fmt.Sprintf("%s[%d]", label, i), val, forbidden...)
		}
	}
}

func readSingleMadeCall(t *testing.T, root string) madeCall {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(MadeDir(root), "*.json"))
	if err != nil || len(files) != 1 {
		t.Fatalf("expected 1 made receipt, got %v (%v)", files, err)
	}
	raw, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatalf("read made receipt %s: %v", files[0], err)
	}
	var mc madeCall
	if err := json.Unmarshal(raw, &mc); err != nil {
		t.Fatalf("unmarshal made receipt %s: %v", files[0], err)
	}
	return mc
}

func TestMadeReceiptID(t *testing.T) {
	const validUUID = "00000000-0000-4000-8000-0000000000b1"
	for _, tool := range []string{"dns_record_create", "vpc_route_create"} {
		if got := madeReceiptID(tool, validUUID); got != validUUID {
			t.Fatalf("madeReceiptID(%s, UUID)=%q, want %q", tool, got, validUUID)
		}
		if got := madeReceiptID(tool, "  "+validUUID+"  "); got != validUUID {
			t.Fatalf("madeReceiptID(%s, padded UUID)=%q, want %q", tool, got, validUUID)
		}
		for _, bad := range []string{
			"", "   ", "null", "<nil>", "nil", "undefined",
			"rec-nonuuid-1", "backup-nonuuid-1",
			hostileName,
			validUUID + "\n", validUUID + "\r", "\t" + validUUID,
			"res-\x1b[31mred", "res-\x7fdel", "res-\x00nul",
			"res-\u2028sep", "res-\u2029sep",
		} {
			if got := madeReceiptID(tool, bad); got != "" {
				t.Fatalf("madeReceiptID(%s, %q)=%q, want empty", tool, bad, got)
			}
		}
	}
	for _, tool := range []string{"pg_backup_create", "dns_zone_create", "cert_issue_le"} {
		if got := madeReceiptID(tool, validUUID); got != validUUID {
			t.Fatalf("madeReceiptID(%s, UUID)=%q, want %q", tool, got, validUUID)
		}
		if got := madeReceiptID(tool, "backup-nonuuid-1"); got != "backup-nonuuid-1" {
			t.Fatalf("madeReceiptID(%s, opaque)=%q, want %q", tool, got, "backup-nonuuid-1")
		}
		if got := madeReceiptID(tool, "  backup-nonuuid-1  "); got != "backup-nonuuid-1" {
			t.Fatalf("madeReceiptID(%s, padded opaque)=%q, want %q", tool, got, "backup-nonuuid-1")
		}
		for _, bad := range []string{
			"", "   ", "null", "<nil>", "nil", "undefined",
			hostileName,
			"backup-1\n", "backup-1\r", "\tbackup-1",
			"backup-\x1b[31mred", "backup-\x7fdel", "backup-\x00nul",
			"backup-\u2028sep", "backup-\u2029sep",
		} {
			if got := madeReceiptID(tool, bad); got != "" {
				t.Fatalf("madeReceiptID(%s, %q)=%q, want empty", tool, bad, got)
			}
		}
	}
}

func TestNetworkCreateHostileOrInvalidResourceIDReceiptAndRepeat(t *testing.T) {
	const nonUUIDResource = "rec-nonuuid-1"
	const ansiResource = "res-ansi-\x1b[31mred"
	for _, tc := range []struct {
		tool, opTool, listTool, listKey, listVal, idField, change string
		value                                                     any
		args                                                      map[string]any
	}{
		{
			tool: "dns_record_create", opTool: "dns_operation", listTool: "dns_records",
			listKey: "zone_id", listVal: receiptZone, idField: "record_id", change: "ttl", value: 600,
			args: map[string]any{"zone_id": receiptZone, "type": "public", "name": "www", "record_type": "A", "value": "192.0.2.1"},
		},
		{
			tool: "vpc_route_create", opTool: "vpc_operation", listTool: "vpc_routes",
			listKey: "vpc_id", listVal: faultVPC, idField: "route_id", change: "next_hop_vip_id", value: "00000000-0000-4000-8000-000000000002",
			args: map[string]any{"vpc_id": faultVPC, "subnet": "192.0.2.3/24", "next_hop_vip_id": "00000000-0000-4000-8000-000000000001"},
		},
	} {
		for _, opCase := range []struct {
			name, opID string
			uuidOp     bool
		}{
			{"uuid_op", receiptOperationID, true},
			{"hostile_op", hostileName, false},
		} {
			for _, resCase := range []struct {
				name, resID, forbidden string
			}{
				{"hostile_res", hostileName, hostileMarker},
				{"non_uuid_res", nonUUIDResource, nonUUIDResource},
				{"ansi_res", ansiResource, "res-ansi-"},
			} {
				for _, bound := range []bool{false, true} {
					mode := "unrestricted"
					if bound {
						mode = "project_bound"
					}
					t.Run(tc.tool+"_"+opCase.name+"_"+resCase.name+"_"+mode, func(t *testing.T) {
						api := &networkOperationAPI{postOpID: opCase.opID, postResourceID: resCase.resID}
						reg := waitingRegistry(t, api)
						policy := projectscope.New([]string{raProject})
						if bound {
							reg.SetProjectPolicy(policy)
						}
						first := maps.Clone(tc.args)
						first["confirmed"] = true
						m, answer, failed := callNamed(t, reg, tc.tool, first)
						if failed || api.posts != 1 || api.polls != 0 {
							t.Fatalf("first create: failed=%v posts=%d polls=%d answer=%s", failed, api.posts, api.polls, answer)
						}
						// First answer must preserve cloud IDs and _untrusted marking (Risk #353/#357).
						if m[tc.idField] != resCase.resID {
							t.Fatalf("first create %s=%v, want %q: %s", tc.idField, m[tc.idField], resCase.resID, answer)
						}
						if m["operation_id"] != opCase.opID {
							t.Fatalf("first create operation_id=%v, want %q: %s", m["operation_id"], opCase.opID, answer)
						}
						untrusted, _ := m["_untrusted"].([]any)
						if !slices.Contains(untrusted, any(tc.idField)) {
							t.Fatalf("first create missing %s in _untrusted: %s", tc.idField, answer)
						}
						if !opCase.uuidOp && !slices.Contains(untrusted, any("operation_id")) {
							t.Fatalf("first create missing operation_id in _untrusted: %s", answer)
						}

						wantNextTool := tc.listTool
						if opCase.uuidOp {
							wantNextTool = tc.opTool
						}
						if m["next_tool"] != wantNextTool {
							t.Fatalf("first create next_tool=%v, want %q: %s", m["next_tool"], wantNextTool, answer)
						}
						firstNextArgs, _ := m["next_args"].(map[string]any)
						assertDecodedCleanStrings(t, "first.next_args", firstNextArgs, hostileMarker, hostileName, resCase.resID, resCase.forbidden)

						// Inspect the DECODED made/*.json receipt on disk.
						root, _ := reg.stateDir()
						mc := readSingleMadeCall(t, root)
						if mc.ID != "" {
							t.Fatalf("decoded madeCall.ID=%q, want empty", mc.ID)
						}
						if opCase.uuidOp {
							if mc.OperationID != receiptOperationID {
								t.Fatalf("decoded madeCall.OperationID=%q, want %q", mc.OperationID, receiptOperationID)
							}
						} else if mc.OperationID != "" {
							t.Fatalf("decoded madeCall.OperationID=%q, want empty", mc.OperationID)
						}
						if mc.Next != wantNextTool {
							t.Fatalf("decoded madeCall.Next=%q, want %q", mc.Next, wantNextTool)
						}
						assertDecodedCleanStrings(t, "made.ID", mc.ID, hostileMarker, hostileName, resCase.resID, resCase.forbidden)
						assertDecodedCleanStrings(t, "made.OperationID", mc.OperationID, hostileMarker, hostileName, resCase.resID, resCase.forbidden)
						assertDecodedCleanStrings(t, "made.NextArgs", mc.NextArgs, hostileMarker, hostileName, resCase.resID, resCase.forbidden)
						if opCase.uuidOp {
							if mc.NextArgs["operation_id"] != receiptOperationID {
								t.Fatalf("decoded made.NextArgs=%v, want operation_id=%q", mc.NextArgs, receiptOperationID)
							}
						} else if mc.NextArgs[tc.listKey] != tc.listVal {
							t.Fatalf("decoded made.NextArgs=%v, want %s=%q", mc.NextArgs, tc.listKey, tc.listVal)
						}

						// Restart registry and repeat with confirmed=false and confirmed=true.
						fresh := waitingRegistry(t, api)
						fresh.SetStateDir(root)
						if bound {
							fresh.SetProjectPolicy(policy)
						}
						later := clock.Now().Add(madeListGrace / 2)
						originalNow := clock.Now
						clock.Now = func() time.Time { return later }
						t.Cleanup(func() { clock.Now = originalNow })
						again := maps.Clone(first)
						again[tc.change] = tc.value
						for _, confirmed := range []bool{false, true} {
							again["confirmed"] = confirmed
							m, answer, failed = callNamed(t, fresh, tc.tool, again)
							if failed || api.posts != 1 || madeFiles(t, fresh) != 1 {
								t.Fatalf("repeat confirmed=%v: failed=%v posts=%d made=%d answer=%s",
									confirmed, failed, api.posts, madeFiles(t, fresh), answer)
							}
							if m["status"] != "waiting" || m["next_tool"] != wantNextTool {
								t.Fatalf("repeat confirmed=%v unexpected answer: %s", confirmed, answer)
							}
							ref, _ := m["repeat_of"].(map[string]any)
							if ref["id"] != nil {
								t.Fatalf("repeat confirmed=%v leaked repeat_of.id=%v: %s", confirmed, ref["id"], answer)
							}
							if opCase.uuidOp {
								if ref["operation_id"] != receiptOperationID || api.polls == 0 {
									t.Fatalf("repeat confirmed=%v expected operation poll: polls=%d answer=%s", confirmed, api.polls, answer)
								}
							} else if ref["operation_id"] != nil || api.polls != 0 {
								t.Fatalf("repeat confirmed=%v unexpected operation_id or polls=%d: %s", confirmed, api.polls, answer)
							}
							assertDecodedCleanStrings(t, "repeat.repeat_of", ref, hostileMarker, hostileName, resCase.resID, resCase.forbidden)
							assertDecodedCleanStrings(t, "repeat.next_args", m["next_args"], hostileMarker, hostileName, resCase.resID, resCase.forbidden)
						}

						// Expired receipt still asks for explicit retry confirmation without sending a second POST.
						later = later.Add(madeMaxAge + time.Hour)
						for _, confirmed := range []bool{false, true} {
							again["confirmed"] = confirmed
							m, answer, _ = callNamed(t, fresh, tc.tool, again)
							if m["status"] != "confirmation_required" || retryTokenOf(m) == "" || api.posts != 1 || madeFiles(t, fresh) != 1 {
								t.Fatalf("expired receipt confirmed=%v: posts=%d answer=%s", confirmed, api.posts, answer)
							}
						}
					})
				}
			}
		}
	}
}
