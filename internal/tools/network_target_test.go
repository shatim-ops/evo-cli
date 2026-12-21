// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/auth"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

func TestRouteDestinationUsesCompleteCanonicalPrefixes(t *testing.T) {
	for _, tc := range []struct {
		input, secondPage, reason, existing string
	}{
		{"10.20.30.5/24", `{"routes":[{"id":"match","subnet":"10.20.30.0/24"}]}`, "USAGE", "match"},
		{"2001:0db8:0:0::a/64", `{"routes":[{"id":"match","subnet":"2001:db8::1/64"}]}`, "USAGE", "match"},
		{"10.20.30.5/24", `{"routes":[{"id":"","subnet":"192.0.2.0/24"}]}`, "API_ERROR", ""},
		{"10.20.30.5/24", `{"routes":[{"id":"bad","subnet":"broken"}]}`, "API_ERROR", ""},
		{"10.20.30.5/24", `{"routes":null}`, "API_ERROR", ""},
		{"10.20.30.5/24", `{"routes":[{"id":"a","subnet":"10.20.30.0/24"},{"id":"b","subnet":"10.20.30.2/24"}]}`, "API_ERROR", ""},
		{"invalid", "", "USAGE", ""},
	} {
		t.Run(tc.input+tc.secondPage, func(t *testing.T) {
			faultToolsIsolate(t)
			pages, posts := 0, 0
			f := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
				if r.Method == http.MethodPost {
					posts++
				}
				if r.URL.Path != "/v1/vpcs/"+resMine+"/routes/static" || r.Method != http.MethodGet {
					t.Fatalf("unexpected request %s %s", r.Method, r.URL)
				}
				pages++
				if r.URL.Query().Get("pageToken") == "" {
					cursor := "nextPageToken"
					if strings.Contains(tc.input, ":") {
						cursor = "next_page_token"
					}
					fmt.Fprintf(w, `{"routes":[{"id":"first","subnet":"192.0.2.0/24"}],%q:"rest"}`, cursor)
				} else {
					fmt.Fprint(w, tc.secondPage)
				}
				return true
			}}
			r := apiFakeRegistry(t, f)
			out, text, failed := callNamed(t, r, "vpc_route_create", map[string]any{"vpc_id": resMine, "subnet": tc.input, "next_hop_vip_id": resMine, "confirmed": true})
			wantPages := 2
			if tc.input == "invalid" {
				wantPages = 0
			}
			if !failed || pages != wantPages || posts != 0 || out["reason"] != tc.reason || stringArg(out, "existing_id") != tc.existing {
				t.Fatalf("pages=%d posts=%d: %s", pages, posts, text)
			}
		})
	}
}

type operationProjectToken string

func (p operationProjectToken) Token(context.Context) (auth.Token, error) {
	return auth.Token{Value: "project-token-" + string(p)}, nil
}

func networkRegistryWithoutDefault(t *testing.T, f *apiFake) *Registry {
	t.Helper()
	r := apiFakeRegistry(t, f)
	base := r.newEngine
	r.newEngine = func(over map[string]any) (*engine.Engine, error) {
		p := stringArg(over, "ProjectID")
		if p != ownProject && p != ownOther {
			return nil, ErrProjectNotAllowed
		}
		e, err := base(over)
		e.Config.ProjectID = p
		e.Auth = operationProjectToken(p)
		e.Cloud = provision.NewCloudRuAdapter(&http.Client{Transport: f}, "")
		return e, err
	}
	r.SetProjectPolicy(projectscope.New([]string{ownProject, ownOther}))
	return r
}

func TestRouteOwnsItsNextHopAndWriteProject(t *testing.T) {
	const routeOpUUID = "00000000-0000-4000-8000-0000000000b2"
	for _, hop := range []string{resOther, resMine, resForeign} {
		t.Run(hop, func(t *testing.T) {
			faultToolsIsolate(t)
			posts, lists := 0, 0
			f := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
				switch r.URL.Path {
				case "/v1/vpcs/" + resOther:
					fmt.Fprintf(w, `{"id":%q,"projectId":%q}`, resOther, ownOther)
				case "/api/v1/vms":
					if p := r.URL.Query().Get("project_id"); p != ownOther {
						t.Errorf("queried VMs of %s", p)
					}
					lists++
					fmt.Fprintf(w, `{"items":[{"id":%q,"name":"hop"}],"total":1}`, resOther)
				case "/v1/vpcs/" + resOther + "/routes/static":
					if r.Method == http.MethodPost {
						posts++
						var body struct {
							ProjectID, VpcID, Subnet string
							NextHop                  struct {
								VirtualMachine struct{ VirtualMachine, Interface struct{ ID string } }
							}
						}
						if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.ProjectID != ownOther || body.VpcID != resOther || body.Subnet != "10.20.30.0/24" || body.NextHop.VirtualMachine.VirtualMachine.ID != resOther || body.NextHop.VirtualMachine.Interface.ID != resMine {
							t.Errorf("route body=%+v err=%v", body, err)
						}
						fmt.Fprintf(w, `{"id":%q}`, routeOpUUID)
					} else {
						fmt.Fprint(w, `{"routes":[]}`)
					}
				default:
					t.Fatalf("unexpected %s", r.URL)
				}
				return true
			}}
			r := networkRegistryWithoutDefault(t, f)
			out, text, failed := callNamed(t, r, "vpc_route_create", map[string]any{"vpc_id": resOther, "subnet": "10.20.30.5/24", "next_hop_vm_id": hop, "next_hop_interface_id": resMine, "confirmed": true})
			if lists != 1 {
				t.Errorf("next-hop ownership lookups=%d", lists)
			}
			if hop == resOther {
				nextArgs, _ := out["next_args"].(map[string]any)
				if failed || posts != 1 || out["operation_id"] != routeOpUUID || out["next_tool"] != "vpc_operation" || nextArgs["operation_id"] != routeOpUUID {
					t.Fatalf("posts=%d: %s", posts, text)
				}
			} else if !failed || posts != 0 || out["reason"] != "NOT_FOUND" {
				t.Fatalf("cross-project hop, posts=%d: %s", posts, text)
			}
		})
	}
	t.Run("non_uuid_operation_falls_back_to_vpc_routes", func(t *testing.T) {
		faultToolsIsolate(t)
		posts := 0
		f := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
			switch r.URL.Path {
			case "/v1/vpcs/" + resOther:
				fmt.Fprintf(w, `{"id":%q,"projectId":%q}`, resOther, ownOther)
			case "/api/v1/vms":
				fmt.Fprintf(w, `{"items":[{"id":%q,"name":"hop"}],"total":1}`, resOther)
			case "/v1/vpcs/" + resOther + "/routes/static":
				if r.Method == http.MethodPost {
					posts++
					fmt.Fprint(w, `{"id":"accepted"}`)
				} else {
					fmt.Fprint(w, `{"routes":[]}`)
				}
			default:
				t.Fatalf("unexpected %s", r.URL)
			}
			return true
		}}
		r := networkRegistryWithoutDefault(t, f)
		out, text, failed := callNamed(t, r, "vpc_route_create", map[string]any{"vpc_id": resOther, "subnet": "10.20.30.5/24", "next_hop_vm_id": resOther, "next_hop_interface_id": resMine, "confirmed": true})
		nextArgs, _ := out["next_args"].(map[string]any)
		if failed || posts != 1 || out["operation_id"] != "accepted" || out["next_tool"] != "vpc_routes" || nextArgs["vpc_id"] != resOther {
			t.Fatalf("posts=%d: %s", posts, text)
		}
		if untrusted, _ := out["_untrusted"].([]any); !slices.Contains(untrusted, any("operation_id")) {
			t.Fatalf("operation_id missing from _untrusted: %s", text)
		}
		tl, ok := r.Lookup("vpc_routes")
		if !ok {
			t.Fatal("missing vpc_routes tool")
		}
		if err := CheckArgs(tl, maps.Clone(nextArgs)); err != nil {
			t.Fatalf("CheckArgs(vpc_routes, %v) failed: %v", nextArgs, err)
		}
		if readText, readErr := tl.Handler(withCallProject(context.Background(), ownOther), maps.Clone(nextArgs)); readErr {
			t.Fatalf("vpc_routes(%v) failed: %s", nextArgs, readText)
		}
	})
}

func TestLostGatewayNeedsUniqueLiveNameTypeAndZone(t *testing.T) {
	const name = "egress"
	row := func(id, n, typ, zone, status string) map[string]any {
		return map[string]any{"id": id, "name": n, "nat_type": typ, "availability_zone": map[string]any{"id": zone}, "state": status}
	}
	exact := row(resMine, name, provision.NATTypePublicSNAT, zoneAZ, "created")
	wrongZone := row(resOther, name, provision.NATTypePublicSNAT, zoneOther, "created")
	for _, tc := range []struct {
		name  string
		rows  []map[string]any
		found bool
	}{
		{"live", []map[string]any{exact}, true},
		{"other_zone", []map[string]any{wrongZone}, false},
		{"other_kind", []map[string]any{row(resMine, name, "private", zoneAZ, "created")}, false},
		{"other_name", []map[string]any{row(resMine, "neighbor", provision.NATTypePublicSNAT, zoneAZ, "created")}, false},
		{"gone", []map[string]any{row(resMine, name, provision.NATTypePublicSNAT, zoneAZ, "DELETED")}, false},
		{"missing_id", []map[string]any{exact, row("", name, provision.NATTypePublicSNAT, zoneAZ, "creating")}, false},
		{"missing_type", []map[string]any{exact, row(resOther, name, "", zoneAZ, "created")}, false},
		{"ambiguous", []map[string]any{exact, row(resOther, name, provision.NATTypePublicSNAT, zoneAZ, "created")}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			faultToolsIsolate(t)
			posts, zones := 0, 0
			f := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
				switch r.URL.Path {
				case "/api/v1/availability-zones":
					zones++
					fmt.Fprintf(w, `[{"id":%q,"name":"ru.AZ-1"}]`, zoneAZ)
				case "/api/v1/nat-gateways":
					if p := r.URL.Query().Get("project_id"); p != raProject {
						t.Errorf("project=%q", p)
					}
					switch {
					case r.Method == http.MethodPost:
						posts++
						var body provision.CreateNATGatewayRequest
						if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Name != name || body.ProjectID != raProject || body.NATType != provision.NATTypePublicSNAT || body.AvailabilityZoneID != zoneAZ || body.AvailabilityZoneName != "" {
							t.Errorf("POST body=%+v err=%v", body, err)
						}
						http.Error(w, `{"message":"gateway timeout"}`, http.StatusGatewayTimeout)
					case posts == 0:
						io.WriteString(w, `{"items":[],"total":0}`)
					default:
						_ = json.NewEncoder(w).Encode(map[string]any{"items": tc.rows, "total": len(tc.rows)})
					}
				default:
					t.Fatalf("unexpected %s", r.URL)
				}
				return true
			}}
			cloud := provision.NewCloudRuAdapter(&http.Client{Transport: f}, "")
			r := raRegistry(t, f, cloud, func(c *config.Config) { c.Region = "ru.AZ-1" })
			out, text, failed := callNamed(t, r, "snat_create", map[string]any{"name": name, "confirmed": true})
			root, _ := r.stateDir()
			open := intent.Pending(intent.Dir(root))
			if posts != 1 || zones != 1 || failed == tc.found || (stringArg(out, "nat_gateway_id") == resMine) != tc.found || (len(open) == 0) != tc.found {
				t.Fatalf("posts=%d zones=%d open=%+v: %s", posts, zones, open, text)
			}
			if tc.found && historyOutcome("snat_create", nil, text).Result != history.Found {
				t.Fatal("a gateway observed in the list was attributed to this caller")
			}
			if !tc.found {
				repeat, text, failed := callNamed(t, r, "snat_create", map[string]any{"name": name, "confirmed": true})
				if !failed || posts != 1 || repeat["interrupted"] == nil || len(intent.Pending(intent.Dir(root))) != 1 {
					t.Fatalf("inconclusive gateway list settled the interrupted create: posts=%d: %s", posts, text)
				}
			}
		})
	}
}

func TestRouteRetryScopedToCanonicalPrefixAndVPC(t *testing.T) {
	for _, tc := range []struct{ first, alias, network string }{
		{"10.20.30.5/24", "10.20.30.6/24", "10.20.30.0/24"},
		{"2001:0db8:0:0::a/64", "2001:db8::b/64", "2001:db8::/64"},
	} {
		t.Run(tc.first, func(t *testing.T) {
			faultToolsIsolate(t)
			started, release := make(chan struct{}), make(chan struct{})
			var submitted atomic.Int32
			var other atomic.Int32
			var listed atomic.Bool
			var finish sync.Once
			defer finish.Do(func() { close(release) })
			f := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
				switch r.URL.Path {
				case "/v1/vpcs/" + resMine + "/routes/static":
					if r.Method == http.MethodPost {
						if submitted.Add(1) == 1 {
							close(started)
							<-release
						}
						http.Error(w, `{"message":"upstream timeout"}`, http.StatusGatewayTimeout)
					} else if listed.Load() {
						fmt.Fprintf(w, `{"routes":[{"id":"observed","subnet":%q}]}`, tc.network)
					} else {
						io.WriteString(w, `{"routes":[]}`)
					}
				case "/v1/vpcs/" + resOther + "/routes/static":
					if r.Method == http.MethodPost {
						other.Add(1)
						fmt.Fprint(w, `{"id":"other-operation"}`)
					} else {
						fmt.Fprint(w, `{"routes":[]}`)
					}
				case "/v1/vpcs/" + resMine, "/v1/vpcs/" + strings.ToUpper(resMine):
					fmt.Fprintf(w, `{"id":%q,"projectId":%q}`, resMine, dbaasProject)
				default:
					t.Errorf("unexpected request %s", r.URL)
					http.Error(w, "unknown", 400)
				}
				return true
			}}
			r := apiFakeRegistry(t, f)
			args := func(vpc, subnet, hop string) map[string]any {
				return map[string]any{"vpc_id": vpc, "subnet": subnet, "next_hop_vip_id": hop, "confirmed": true}
			}
			done := make(chan string, 1)
			go func() {
				text, _ := r.handlers["vpc_route_create"](context.Background(), args(resMine, tc.first, resMine))
				done <- text
			}()
			select {
			case <-started:
			case out := <-done:
				t.Fatalf("first create stopped before POST: %s", out)
			case <-time.After(5 * time.Second):
				t.Fatal("first create did not start")
			}
			if m, text, _ := callNamed(t, r, "vpc_route_create", args(resMine, tc.alias, resOther)); m["going_on"] == nil || submitted.Load() != 1 {
				t.Fatalf("concurrent equivalent subnet: %s", text)
			}
			if _, text, failed := callNamed(t, r, "vpc_route_create", args(resOther, tc.alias, resOther)); failed || other.Load() != 1 {
				t.Fatalf("independent VPC: %s", text)
			}
			finish.Do(func() { close(release) })
			<-done
			root, _ := r.stateDir()
			open := intent.Pending(intent.Dir(root))
			if len(open) != 1 || open[0].Name != tc.network || open[0].Target != "vpc_id="+resMine {
				t.Fatalf("route target: %+v", open)
			}
			if m, text, _ := callNamed(t, r, "vpc_route_create", args(strings.ToUpper(resMine), tc.alias, resOther)); m["interrupted"] == nil || submitted.Load() != 1 {
				t.Fatalf("changed next hop after timeout: %s", text)
			}
			listed.Store(true)
			if m, text, _ := callNamed(t, r, "vpc_route_create", args(resMine, tc.alias, resOther)); m["existing_id"] != "observed" || submitted.Load() != 1 || len(intent.Pending(intent.Dir(root))) != 0 {
				t.Fatalf("observed route: %s", text)
			}
		})
	}
}

func TestGatewayRetryIntersectsByNameOrResolvedZone(t *testing.T) {
	faultToolsIsolate(t)
	posts := 0
	f := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case "/api/v1/availability-zones":
			fmt.Fprintf(w, `[{"id":%q,"name":"ru.AZ-1"},{"id":%q,"name":"ru.AZ-2"}]`, zoneAZ, zoneOther)
		case "/api/v1/nat-gateways":
			if r.Method == http.MethodPost {
				posts++
				http.Error(w, `{"message":"unknown outcome"}`, http.StatusGatewayTimeout)
			} else {
				io.WriteString(w, `{"items":[],"total":0}`)
			}
		default:
			t.Fatalf("unexpected %s", r.URL)
		}
		return true
	}}
	cloud := provision.NewCloudRuAdapter(&http.Client{Transport: f}, "")
	r := raRegistry(t, f, cloud, func(c *config.Config) { c.Region = "ru.AZ-1" })
	_, text, failed := callNamed(t, r, "snat_create", map[string]any{"name": "egress", "confirmed": true})
	if !failed || posts != 1 {
		t.Fatalf("first create posts=%d: %s", posts, text)
	}
	for _, a := range []map[string]any{
		{"name": "another", "availability_zone_id": zoneAZ},
		{"name": "egress", "zone": "ru.AZ-2"},
		{"name": "egress", "availability_zone_id": zoneAZ},
	} {
		a["confirmed"] = true
		out, text, failed := callNamed(t, r, "snat_create", a)
		if !failed || posts != 1 || out["status"] != "confirmation_required" || out["interrupted"] == nil {
			t.Fatalf("overlap, posts=%d: %s", posts, text)
		}
	}
	_, text, _ = callNamed(t, r, "snat_create", map[string]any{"name": "another", "zone": "ru.AZ-2", "confirmed": true})
	if posts != 2 {
		t.Fatalf("independent gateway could not reach POST: %s", text)
	}
}

func TestRecordUsesTheProjectOwningItsZoneWithoutADefault(t *testing.T) {
	faultToolsIsolate(t)
	posts := 0
	f := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case "/v1/publicZones", "/v1/privateZones":
			switch p := r.URL.Query().Get("project_id"); {
			case p != ownProject && p != ownOther:
				t.Errorf("queried a nonmember project %q", p)
			case p == ownOther && r.URL.Path == "/v1/publicZones":
				fmt.Fprintf(w, `{"zones":[{"id":%q,"domain":"east.test."}]}`, zoneOther)
				return true
			}
			io.WriteString(w, `{"zones":[]}`)
		case "/v1/publicRecordsSole":
			if r.Method == http.MethodPost {
				posts++
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["public_zone_id"] != zoneOther {
					t.Errorf("record body=%v err=%v", body, err)
				}
				fmt.Fprint(w, `{"id":"accepted"}`)
			} else {
				if r.URL.Query().Get("public_zone_id") != zoneOther {
					t.Errorf("foreign read %s", r.URL)
				}
				io.WriteString(w, `{"records":[]}`)
			}
		default:
			t.Fatalf("unexpected %s", r.URL)
		}
		return true
	}}
	r := networkRegistryWithoutDefault(t, f)
	request := func(zone string) (map[string]any, string, bool) {
		return callNamed(t, r, "dns_record_create", map[string]any{"zone_id": zone, "name": "www", "record_type": "A", "value": "192.0.2.1", "type": "public", "confirmed": true})
	}
	if out, text, failed := request(zoneForeign); !failed || posts != 0 || out["reason"] != "NOT_FOUND" {
		t.Fatalf("foreign record: %s", text)
	}
	if out, text, failed := request(zoneOther); failed || posts != 1 || out["operation_id"] != "accepted" {
		t.Fatalf("permitted record: %s", text)
	}
}

func TestGatewayCreateRefusalsAndIncompleteReceipts(t *testing.T) {
	for _, tc := range []struct {
		status    int
		reply     string
		uncertain bool
	}{
		{403, `{"message":"forbidden"}`, false},
		{404, `{"code":5,"message":"resource not found"}`, false},
		{422, `{"message":"refused"}`, false},
		{429, `{"message":"slow down"}`, false},
		{408, `{"message":"timeout"}`, true},
		{206, `{"id":"partial"}`, true},
		{200, `{"id":"partial"}oops`, true},
		{200, `{}`, true},
	} {
		t.Run(fmt.Sprint(tc.status)+tc.reply, func(t *testing.T) {
			faultToolsIsolate(t)
			posts, readsAfter := 0, 0
			f := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
				switch r.URL.Path {
				case "/api/v1/availability-zones":
					fmt.Fprintf(w, `[{"id":%q,"name":"ru.AZ-1"}]`, zoneAZ)
				case "/api/v1/nat-gateways":
					if r.Method == http.MethodPost {
						posts++
						w.Header().Set("Retry-After", "0")
						w.WriteHeader(tc.status)
						io.WriteString(w, tc.reply)
					} else {
						if posts > 0 {
							readsAfter++
						}
						fmt.Fprint(w, `{"items":[],"total":0}`)
					}
				default:
					t.Fatalf("unexpected %s", r.URL)
				}
				return true
			}}
			cloud := provision.NewCloudRuAdapter(&http.Client{Transport: f}, "")
			cloud.Backoff = time.Millisecond
			r := raRegistry(t, f, cloud, nil)
			out, text, failed := callNamed(t, r, "snat_create", map[string]any{"availability_zone_id": zoneAZ, "name": "egress", "confirmed": true})
			root, _ := r.stateDir()
			if !failed || posts != 1 || out["nat_gateway_id"] != nil || (readsAfter > 0) != tc.uncertain || (len(intent.Pending(intent.Dir(root))) == 1) != tc.uncertain {
				t.Fatalf("posts=%d recovery reads=%d: %s", posts, readsAfter, text)
			}
		})
	}
}

func TestNetworkOperationUsesItsAcceptedProjectAcrossRestarts(t *testing.T) {
	for _, tc := range []struct {
		tool, opPath string
		args         map[string]any
	}{
		{"dns_record_create", "/v1/operations/", map[string]any{"zone_id": zoneOther, "name": "www", "record_type": "A", "value": "192.0.2.1", "type": "public", "confirmed": true}},
		{"vpc_route_create", "/v1/vpcs/operations/", map[string]any{"vpc_id": resOther, "subnet": "192.0.2.0/24", "next_hop_vip_id": resMine, "confirmed": true}},
	} {
		for _, storage := range []string{"receipt", "accepted_intent"} {
			t.Run(tc.tool+"/"+storage, func(t *testing.T) {
				faultToolsIsolate(t)
				root := t.TempDir()
				posts, polls := 0, 0
				f := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
					switch req.URL.Path {
					case "/v1/publicZones", "/v1/privateZones":
						if req.URL.Query().Get("project_id") == ownOther && req.URL.Path == "/v1/publicZones" {
							fmt.Fprintf(w, `{"zones":[{"id":%q,"domain":"east.test."}]}`, zoneOther)
						} else {
							io.WriteString(w, `{"zones":[]}`)
						}
					case "/v1/vpcs/" + resOther:
						fmt.Fprintf(w, `{"id":%q,"projectId":%q}`, resOther, ownOther)
					case "/v1/publicRecordsSole", "/v1/vpcs/" + resOther + "/routes/static":
						if req.Method == http.MethodPost {
							posts++
							if storage == "accepted_intent" {
								if err := os.WriteFile(MadeDir(root), []byte("unavailable"), 0600); err != nil {
									t.Fatal(err)
								}
							}
							fmt.Fprintf(w, `{"id":%q}`, resMine)
						} else if req.URL.Path == "/v1/publicRecordsSole" {
							io.WriteString(w, `{"records":[]}`)
						} else {
							io.WriteString(w, `{"routes":[]}`)
						}
					case tc.opPath + resMine:
						polls++
						if req.Method != http.MethodGet || req.Header.Get("Authorization") != "Bearer project-token-"+ownOther {
							t.Errorf("operation poll requested with the wrong project: %s %s", req.Method, req.Header.Get("Authorization"))
						}
						fmt.Fprintf(w, `{"id":%q,"done":true}`, resMine)
					default:
						t.Fatalf("unexpected %s %s", req.Method, req.URL)
					}
					return true
				}}
				fresh := func() *Registry {
					r := networkRegistryWithoutDefault(t, f)
					r.SetStateDir(root)
					return r
				}
				reg := fresh()
				out, reply, failed := callNamed(t, reg, tc.tool, tc.args)
				op := stringArg(out, "next_tool")
				next, _ := out["next_args"].(map[string]any)
				if failed || op != receiptOperation(tc.tool) || next["operation_id"] != resMine || posts != 1 {
					t.Fatalf("create did not provide its accepted operation: %s", reply)
				}
				for i, r := range []*Registry{reg, fresh()} {
					if _, reply, failed := callNamed(t, r, op, next); failed || polls != i+1 {
						t.Fatalf("poll #%d after one write: %s", i+1, reply)
					}
				}
				if storage == "receipt" {
					files, err := filepath.Glob(filepath.Join(MadeDir(root), "*.json"))
					if err != nil || len(files) != 1 {
						t.Fatalf("receipts=%v err=%v", files, err)
					}
					data, err := os.ReadFile(files[0])
					if err != nil {
						t.Fatal(err)
					}
					var mc madeCall
					if err := json.Unmarshal(data, &mc); err != nil {
						t.Fatal(err)
					}
					mc.OperationID = resForeign
					data, err = json.Marshal(mc)
					if err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(files[0], data, 0600); err != nil {
						t.Fatal(err)
					}
				}
				r := fresh()
				for _, id := range []string{resOther, resForeign} {
					before := f.count()
					out, reply, rejected := callNamed(t, r, op, map[string]any{"operation_id": id})
					if !rejected || out["reason"] != "CONFIG_INVALID" || f.count() != before || posts != 1 {
						t.Fatalf("unrecognized operation %s: %s", id, reply)
					}
				}
			})
		}
	}
}
