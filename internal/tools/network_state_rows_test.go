// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

// A create sees a listed resource of the requested name (destination for
// routes). A delete sees the requested ID. These are client decisions;
// an accepted simulated write does not establish provider transition rules.
var networkOccupiedCompute = map[string]string{"created": "occupied", "error": "occupied", "error_creating": "occupied", "error_deleting": "occupied", "creating": "occupied", "deleting": "occupied", "updating": "occupied"}
var networkDeleteCompute = map[string]string{"created": "send", "error": "send", "error_creating": "send", "error_deleting": "send", "creating": "refuse", "deleting": "underway", "updating": "send"}
var networkStateContractRows = map[string]map[string]string{
	"fip_attach":          {"available": "send", "in_use": "refuse", "error": "refuse", "error_creating": "refuse", "error_deleting": "refuse", "creating": "refuse", "deleting": "refuse", "updating": "refuse", "attaching": "refuse", "detaching": "refuse"},
	"release_floating_ip": {"available": "send", "in_use": "refuse", "error": "send", "error_creating": "send", "error_deleting": "send", "creating": "refuse", "deleting": "underway", "updating": "send", "attaching": "send", "detaching": "send"},
	"snat_create":         networkOccupiedCompute, "subnet_create": networkOccupiedCompute,
	"snat_delete": networkDeleteCompute, "subnet_delete": networkDeleteCompute,
	"vpc_route_create": {"ROUTE_STATUS_UNSPECIFIED": "occupied", "ROUTE_STATUS_NEW": "occupied", "ROUTE_STATUS_CREATING": "occupied", "ROUTE_STATUS_CREATED": "occupied", "ROUTE_STATUS_FAILED_CREATE": "occupied", "ROUTE_STATUS_DELETING": "occupied", "ROUTE_STATUS_DELETED": "occupied", "ROUTE_STATUS_FAILED_DELETE": "occupied"},
	"vpc_route_delete": {"ROUTE_STATUS_UNSPECIFIED": "send", "ROUTE_STATUS_NEW": "send", "ROUTE_STATUS_CREATING": "send", "ROUTE_STATUS_CREATED": "send", "ROUTE_STATUS_FAILED_CREATE": "send", "ROUTE_STATUS_DELETING": "underway", "ROUTE_STATUS_DELETED": "already", "ROUTE_STATUS_FAILED_DELETE": "send"},
}

const networkRoutePath = "/v1/vpcs/" + subnetVPC + "/routes/static"
const networkDest = "192.0.2.0/24"

type networkStateCall struct {
	args                  map[string]any
	method, path, success string
	body                  map[string]any
}

var networkStateCalls = map[string]networkStateCall{
	"fip_attach":          {map[string]any{"fip": subnetOld, "vm": "web"}, "PUT", "/api/v1/floating-ips/" + subnetOld, "attached", map[string]any{"name": "old", "interface_id": subnetNew}},
	"release_floating_ip": {map[string]any{"id": subnetOld}, "DELETE", "/api/v1/floating-ips/" + subnetOld, "ok", nil},
	"snat_create":         {map[string]any{"name": "old", "availability_zone_id": subnetZone}, "POST", "/api/v1/nat-gateways", "created", map[string]any{"name": "old", "availability_zone_id": subnetZone, "project_id": raProject, "nat_type": provision.NATTypePublicSNAT}},
	"snat_delete":         {map[string]any{"id": subnetOld}, "DELETE", "/api/v1/nat-gateways/" + subnetOld, "deleted", nil},
	"subnet_create":       {map[string]any{"name": "old", "availability_zone_id": subnetZone, "vpc_id": subnetVPC, "cidr": "10.10.0.0/24"}, "POST", "/api/v1/subnets", "created", map[string]any{"name": "old", "availability_zone_id": subnetZone, "project_id": raProject, "vpc_id": subnetVPC, "subnet_address": "10.10.0.0/24", "routed_network": true}},
	"subnet_delete":       {map[string]any{"subnet_id": subnetOld}, "DELETE", "/api/v1/subnets/" + subnetOld, "deleted", nil},
	"vpc_route_create":    {map[string]any{"subnet": networkDest, "vpc_id": subnetVPC, "next_hop_vip_id": subnetZone}, "POST", networkRoutePath, "creating", map[string]any{"subnet": networkDest, "vpcId": subnetVPC, "projectId": raProject, "nextHop": map[string]any{"vip": map[string]any{"vips": []any{map[string]any{"id": subnetZone}}}}}},
	"vpc_route_delete":    {map[string]any{"vpc_id": subnetVPC, "route_id": subnetOld}, "DELETE", networkRoutePath + "/" + subnetOld, "deleting", nil},
}

func testNetworkState(t *testing.T, tool, state, want string) {
	t.Helper()
	faultToolsIsolate(t)
	base := newSubnetAPI()
	call := networkStateCalls[tool]
	row := map[string]any{"id": subnetOld, "name": "old", "state": state, "project_id": raProject}
	made := false
	writes, stateReads := 0, 0
	tr := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		reply := func(v any) (*http.Response, error) {
			rec.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(rec).Encode(v); err != nil {
				return nil, err
			}
			return rec.Result(), nil
		}
		path := r.URL.Path
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			writes++
			var body map[string]any
			if r.Body != nil {
				data, err := io.ReadAll(r.Body)
				if err != nil {
					return nil, err
				}
				if len(data) > 0 {
					if err := json.Unmarshal(data, &body); err != nil {
						return nil, err
					}
				}
			}
			if r.Method != call.method || path != call.path || !reflect.DeepEqual(body, call.body) {
				t.Errorf("write %s %s body %#v; want %s %s %#v", r.Method, path, body, call.method, call.path, call.body)
			}
			if (strings.HasPrefix(path, "/api/v1/floating-ips/") || strings.HasPrefix(path, "/api/v1/nat-gateways")) && r.URL.Query().Get("project_id") != raProject {
				t.Errorf("unscoped write %s", r.URL)
			}
			if strings.HasPrefix(path, networkRoutePath) {
				return reply(map[string]any{"id": faultID(32), "resourceId": subnetNew, "done": false})
			}
			if r.Method == http.MethodDelete {
				rec.WriteHeader(http.StatusNoContent)
				return rec.Result(), nil
			}
			if tool == "fip_attach" {
				return reply(map[string]any{
					"id":         subnetOld,
					"name":       "old",
					"ip_address": "192.0.2.40",
					"state":      "in_use",
					"vm":         map[string]any{"id": subnetVPC},
					"interface":  map[string]any{"id": subnetNew},
				})
			}
			made = true
			return reply(map[string]any{"id": subnetNew, "name": "old", "state": "created"})
		}
		switch path {
		case "/api/v1/vms":
			return reply(map[string]any{"items": []any{map[string]any{"id": subnetVPC, "name": "web", "state": "running"}}, "total": 1})
		case "/api/v1/vms/" + subnetVPC:
			return reply(map[string]any{"id": subnetVPC, "name": "web", "interfaces": []any{map[string]any{"primary": true, "id": subnetNew}}})
		case "/v1/vpcs/" + subnetVPC:
			return reply(map[string]any{"id": subnetVPC, "name": "default", "projectId": raProject})
		case "/api/v1/floating-ips", "/api/v1/floating-ips/" + subnetOld:
			row["ip_address"] = "192.0.2.40"
		case "/api/v1/subnets", "/api/v1/subnets/" + subnetOld:
			row["can_delete"], row["vpc_id"], row["subnet_address"] = true, subnetVPC, "10.10.0.0/24"
		case "/api/v1/nat-gateways":
			row["availability_zone_id"] = subnetZone
		case networkRoutePath:
			row["subnet"], row["status"], row["vpcId"] = networkDest, state, subnetVPC
		default:
			return base.RoundTrip(r)
		}
		stateReads++
		if path == "/api/v1/floating-ips/"+subnetOld || path == "/api/v1/subnets/"+subnetOld {
			return reply(row)
		}
		rows := []any{row}
		if state == "" && !made {
			rows = []any{}
		}
		if made {
			rows = []any{map[string]any{"id": subnetNew, "name": "old", "state": "created", "availability_zone_id": subnetZone, "project_id": raProject}}
		}
		key := "items"
		if path == networkRoutePath {
			key = "routes"
		}
		return reply(map[string]any{key: rows, "total": len(rows)})
	})
	cloud := provision.NewCloudRuAdapter(&http.Client{Transport: tr}, "")
	cloud.SetToken("fixture-test-token")
	r := raRegistry(t, tr, cloud, nil)
	root, _ := r.stateDir()
	hdir := history.DirOf(intent.Dir(root))
	for _, yes := range []bool{false, true} {
		before := stateReads
		out, text, failed := callNamed(t, r, tool, withConfirmed(call.args, yes))
		expectedWrites := 0
		switch want {
		case "send":
			if yes {
				expectedWrites = 1
				if failed || out["status"] != call.success {
					t.Fatal(text)
				}
				if tool == "fip_attach" {
					fip, _ := out["floating_ip"].(map[string]any)
					if fip["id"] != subnetOld || out["vm_id"] != subnetVPC || out["interface_id"] != subnetNew {
						t.Fatal(text)
					}
				}
			} else if out["status"] != "confirmation_required" {
				t.Fatal(text)
			}
		case "occupied":
			if !failed || out["reason"] != "USAGE" || out["existing_id"] != subnetOld {
				t.Fatal(text)
			}
		case "refuse":
			if !failed || out["reason"] != "USAGE" {
				t.Fatal(text)
			}
		case "underway":
			target, _ := out["target"].(map[string]any)
			if failed || out["status"] != "deleting" || out["already_deleting"] != true || out["resource_status"] != state || target["id"] != subnetOld {
				t.Fatal(text)
			}
		case "already":
			if failed || out["status"] != "already_deleted" || out["existed"] != false {
				t.Fatal(text)
			}
		default:
			t.Fatal(want)
		}
		if writes != expectedWrites || stateReads == before {
			t.Fatalf("confirmed=%v reads %d, writes %d; %s", yes, stateReads-before, writes, text)
		}
		j, err := history.ReadAll(hdir, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range j.Lines {
			if expectedWrites == 0 && (line.Outcome == history.Created || line.Outcome == history.Deleted || line.Outcome == history.Changed) {
				t.Fatalf("recorded a write without dispatch: %+v", line)
			}
			if line.CreateReceipt && (expectedWrites == 0 || line.Tool != tool || line.ResourceID != subnetNew) {
				t.Fatalf("unearned create receipt %+v", line)
			}
		}
		if want == "send" && yes && strings.HasSuffix(tool, "_create") {
			if len(j.Lines) != 1 || j.Lines[0].Outcome != history.Created || j.Lines[0].CreateReceipt != (tool == "subnet_create") || j.Lines[0].ResourceID != subnetNew {
				t.Fatalf("expected create receipt for %s: %+v", subnetNew, j.Lines)
			}
		}
	}
}

func TestNetworkStates_PerSpec(t *testing.T) {
	for tool, rows := range networkStateContractRows {
		for state, want := range rows {
			t.Run(tool+"/"+state, func(t *testing.T) { testNetworkState(t, tool, state, want) })
		}
	}
	// With the same arguments but a free name/destination the create can reach
	// its write. The bound UUID, network and project are checked above.
	for _, tool := range []string{"snat_create", "subnet_create", "vpc_route_create"} {
		t.Run(fmt.Sprintf("%s/free", tool), func(t *testing.T) { testNetworkState(t, tool, "", "send") })
	}
}

// Releasing a floating IP already in deleting must return already_deleting with
// zero DELETE requests, no confirmation prompt, selector-specific GET reads,
// and complete target metadata (including target.id), whether addressed by id
// or by ip_address.
func TestReleaseFloatingIP_DeletingByIDAndAddress(t *testing.T) {
	const ip = "192.0.2.40"
	for _, tc := range []struct {
		name string
		args map[string]any
		byID bool
	}{
		{"by_id", map[string]any{"id": liveID}, true},
		{"by_ip_address", map[string]any{"ip_address": ip}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, confirmed := range []bool{false, true} {
				reads, deletes := 0, 0
				f := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
					w.Header().Set("Content-Type", "application/json")
					if r.Method != http.MethodGet {
						deletes++
						w.WriteHeader(http.StatusConflict)
						_, _ = io.WriteString(w, `{"message":"unexpected write"}`)
						return true
					}
					item := fmt.Sprintf(`{"id":%q,"ip_address":%q,"state":"deleting","project_id":%q}`, liveID, ip, dbaasProject)
					if tc.byID && r.URL.Path == "/api/v1/floating-ips/"+liveID {
						reads++
						_, _ = io.WriteString(w, item)
						return true
					}
					if !tc.byID && r.URL.Path == "/api/v1/floating-ips" && r.URL.Query().Get("project_id") == dbaasProject {
						reads++
						_, _ = io.WriteString(w, `{"items":[`+item+`],"total":1}`)
						return true
					}
					t.Errorf("confirmed=%v: unexpected %s %s", confirmed, r.Method, r.URL)
					w.WriteHeader(http.StatusNotFound)
					_, _ = io.WriteString(w, `{"code":5,"message":"unexpected request"}`)
					return true
				}}
				r := apiFakeRegistry(t, f)
				out, text, isErr := callNamed(t, r, "release_floating_ip", withConfirmed(tc.args, confirmed))
				target, _ := out["target"].(map[string]any)
				if isErr || out["status"] != "deleting" || out["already_deleting"] != true || out["resource_status"] != "deleting" ||
					target["id"] != liveID || target["ip_address"] != ip || target["status"] != "deleting" {
					t.Errorf("confirmed=%v: want already_deleting with target.id=%s, got %s", confirmed, liveID, text)
				}
				if reads == 0 || deletes != 0 {
					t.Errorf("confirmed=%v: reads=%d writes=%d, want reads>0 writes=0: %v", confirmed, reads, deletes, f.calls)
				}
			}
		})
	}
}

// A floating IP bound to a SNAT gateway that is already in deleting must
// answer already_deleting with zero DELETE requests for both selectors and
// both confirmed values; a non-deleting SNAT floating IP must still be refused
// with USAGE.
func TestReleaseFloatingIP_DeletingOnNATGateway(t *testing.T) {
	const ip = "192.0.2.41"
	const natID = "33330000-0000-4000-8000-000000000003"
	for _, state := range []string{"deleting", "available"} {
		for _, tc := range []struct {
			name string
			args map[string]any
			byID bool
		}{
			{"by_id", map[string]any{"id": liveID}, true},
			{"by_ip_address", map[string]any{"ip_address": ip}, false},
		} {
			t.Run(state+"/"+tc.name, func(t *testing.T) {
				for _, confirmed := range []bool{false, true} {
					reads, deletes := 0, 0
					f := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
						w.Header().Set("Content-Type", "application/json")
						if r.Method != http.MethodGet {
							deletes++
							w.WriteHeader(http.StatusConflict)
							_, _ = io.WriteString(w, `{"message":"unexpected write"}`)
							return true
						}
						item := fmt.Sprintf(`{"id":%q,"ip_address":%q,"state":%q,"project_id":%q,"nat_gateway":{"id":%q,"name":"snat-1"}}`, liveID, ip, state, dbaasProject, natID)
						if tc.byID && r.URL.Path == "/api/v1/floating-ips/"+liveID {
							reads++
							_, _ = io.WriteString(w, item)
							return true
						}
						if !tc.byID && r.URL.Path == "/api/v1/floating-ips" && r.URL.Query().Get("project_id") == dbaasProject {
							reads++
							_, _ = io.WriteString(w, `{"items":[`+item+`],"total":1}`)
							return true
						}
						t.Errorf("confirmed=%v: unexpected %s %s", confirmed, r.Method, r.URL)
						w.WriteHeader(http.StatusNotFound)
						_, _ = io.WriteString(w, `{"code":5,"message":"unexpected request"}`)
						return true
					}}
					r := apiFakeRegistry(t, f)
					out, text, isErr := callNamed(t, r, "release_floating_ip", withConfirmed(tc.args, confirmed))
					if state == "deleting" {
						target, _ := out["target"].(map[string]any)
						if isErr || out["status"] != "deleting" || out["already_deleting"] != true || out["resource_status"] != "deleting" ||
							target["id"] != liveID || target["ip_address"] != ip || target["status"] != "deleting" {
							t.Errorf("confirmed=%v: want already_deleting for deleting SNAT IP, got %s", confirmed, text)
						}
					} else {
						if !isErr || out["reason"] != "USAGE" || out["status"] != "refused" {
							t.Errorf("confirmed=%v: want USAGE refusal for non-deleting SNAT IP, got %s", confirmed, text)
						}
					}
					if reads == 0 || deletes != 0 {
						t.Errorf("confirmed=%v: reads=%d writes=%d, want reads>0 writes=0", confirmed, reads, deletes)
					}
				}
			})
		}
	}
}

// Deleting a VPC static route already in DELETED / ROUTE_STATUS_DELETED or
// DELETING / ROUTE_STATUS_DELETING must settle without confirmation and with
// zero DELETE requests.
func TestVpcRouteDelete_DeletedAndDeletingStates(t *testing.T) {
	for _, tc := range []struct {
		status     string
		wantStatus string
		deleting   bool
	}{
		{"DELETED", "already_deleted", false},
		{"ROUTE_STATUS_DELETED", "already_deleted", false},
		{"DELETING", "deleting", true},
		{"ROUTE_STATUS_DELETING", "deleting", true},
	} {
		t.Run(tc.status, func(t *testing.T) {
			for _, confirmed := range []bool{false, true} {
				deletes := 0
				f := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
					w.Header().Set("Content-Type", "application/json")
					if r.Method != http.MethodGet {
						deletes++
						w.WriteHeader(http.StatusConflict)
						_, _ = io.WriteString(w, `{"message":"unexpected write"}`)
						return true
					}
					if strings.HasSuffix(r.URL.Path, "/routes/static") {
						_, _ = fmt.Fprintf(w, `{"routes":[{"id":%q,"subnet":"192.0.2.0/24","status":%q,"vpcId":%q}]}`, liveID, tc.status, liveID)
						return true
					}
					if strings.HasSuffix(r.URL.Path, "/vpcs/"+liveID) {
						_, _ = fmt.Fprintf(w, `{"id":%q,"name":"default","projectId":%q}`, liveID, dbaasProject)
						return true
					}
					return false
				}}
				r := apiFakeRegistry(t, f)
				out, text, isErr := callNamed(t, r, "vpc_route_delete", map[string]any{
					"vpc_id":    liveID,
					"route_id":  liveID,
					"confirmed": confirmed,
				})
				if isErr || out["status"] != tc.wantStatus {
					t.Errorf("confirmed=%v: want status %s, got %s", confirmed, tc.wantStatus, text)
				}
				if tc.deleting {
					if out["already_deleting"] != true || out["resource_status"] != tc.status {
						t.Errorf("confirmed=%v: want already_deleting and resource_status %s, got %s", confirmed, tc.status, text)
					}
					untrusted, _ := out["_untrusted"].([]any)
					for _, field := range []string{"target", "resource_status", "message"} {
						if !slices.Contains(untrusted, any(field)) {
							t.Errorf("confirmed=%v: want %q in _untrusted %v: %s", confirmed, field, untrusted, text)
						}
					}
				}
				if !tc.deleting && out["existed"] != false {
					t.Errorf("confirmed=%v: want existed=false, got %s", confirmed, text)
				}
				if deletes != 0 {
					t.Errorf("confirmed=%v: sent %d write(s), want 0: %v", confirmed, deletes, f.calls)
				}
			}
		})
	}
}

// D61: if the same route ID appears across multiple list pages with conflicting
// states (including DELETING or DELETED on either page), vpc_route_delete must
// refuse with API_ERROR and zero DELETE requests for both page orders and both
// confirmed values. A single active route still previews and deletes normally.
func TestVpcRouteDelete_D61ConflictingStatesAcrossPages(t *testing.T) {
	const otherRouteID = "22220000-0000-4000-8000-000000000002"
	for _, tc := range []struct {
		name        string
		page1Status string
		page2Status string
	}{
		{"created_then_deleting", "CREATED", "ROUTE_STATUS_DELETING"},
		{"deleting_then_created", "ROUTE_STATUS_DELETING", "CREATED"},
		{"created_then_deleted", "ROUTE_STATUS_CREATED", "ROUTE_STATUS_DELETED"},
		{"deleted_then_created", "ROUTE_STATUS_DELETED", "ROUTE_STATUS_CREATED"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, confirmed := range []bool{false, true} {
				page1Reads, page2Reads, deletes := 0, 0, 0
				f := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
					w.Header().Set("Content-Type", "application/json")
					if r.Method != http.MethodGet {
						deletes++
						w.WriteHeader(http.StatusConflict)
						_, _ = io.WriteString(w, `{"message":"unexpected write"}`)
						return true
					}
					if strings.HasSuffix(r.URL.Path, "/routes/static") {
						if r.URL.Query().Get("pageToken") == "page-2" {
							page2Reads++
							_, _ = fmt.Fprintf(w, `{"routes":[{"id":%q,"subnet":"192.0.2.0/24","status":%q,"vpcId":%q},{"id":%q,"subnet":"198.51.100.0/24","status":"ROUTE_STATUS_CREATED","vpcId":%q}]}`,
								liveID, tc.page2Status, liveID, otherRouteID, liveID)
							return true
						}
						page1Reads++
						_, _ = fmt.Fprintf(w, `{"routes":[{"id":%q,"subnet":"192.0.2.0/24","status":%q,"vpcId":%q}],"nextPageToken":"page-2"}`,
							liveID, tc.page1Status, liveID)
						return true
					}
					if strings.HasSuffix(r.URL.Path, "/vpcs/"+liveID) {
						_, _ = fmt.Fprintf(w, `{"id":%q,"name":"default","projectId":%q}`, liveID, dbaasProject)
						return true
					}
					return false
				}}
				r := apiFakeRegistry(t, f)
				out, text, isErr := callNamed(t, r, "vpc_route_delete", map[string]any{
					"vpc_id":    liveID,
					"route_id":  liveID,
					"confirmed": confirmed,
				})
				if page1Reads != 1 || page2Reads != 1 {
					t.Errorf("D61 %s confirmed=%v: page reads = (%d, %d), want (1, 1)", tc.name, confirmed, page1Reads, page2Reads)
				}
				if !isErr || out["reason"] != clierrors.CodeAPIError || out["status"] == "confirmation_required" {
					t.Errorf("D61 %s confirmed=%v: want API_ERROR without confirmation on conflicting route states, got %s", tc.name, confirmed, text)
				}
				if deletes != 0 {
					t.Errorf("D61 %s confirmed=%v: sent %d DELETE(s), want 0: %v", tc.name, confirmed, deletes, f.calls)
				}
			}
		})
	}

	t.Run("single_active_route_control", func(t *testing.T) {
		deletes := 0
		f := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/routes/static/"+liveID) {
				deletes++
				_, _ = fmt.Fprintf(w, `{"id":%q,"resourceId":%q,"done":false}`, faultID(33), liveID)
				return true
			}
			if r.Method != http.MethodGet {
				t.Errorf("D61 single_active_route_control: unexpected %s %s", r.Method, r.URL)
				return false
			}
			if strings.HasSuffix(r.URL.Path, "/routes/static") {
				_, _ = fmt.Fprintf(w, `{"routes":[{"id":%q,"subnet":"192.0.2.0/24","status":"ROUTE_STATUS_CREATED","vpcId":%q}]}`, liveID, liveID)
				return true
			}
			if strings.HasSuffix(r.URL.Path, "/vpcs/"+liveID) {
				_, _ = fmt.Fprintf(w, `{"id":%q,"name":"default","projectId":%q}`, liveID, dbaasProject)
				return true
			}
			return false
		}}
		r := apiFakeRegistry(t, f)
		out, text, isErr := callNamed(t, r, "vpc_route_delete", map[string]any{
			"vpc_id":    liveID,
			"route_id":  liveID,
			"confirmed": false,
		})
		if !isErr || out["status"] != "confirmation_required" || deletes != 0 {
			t.Fatalf("D61 single_active_route_control confirmed=false: want confirmation_required with 0 DELETEs, got deletes=%d %s", deletes, text)
		}
		out, text, isErr = callNamed(t, r, "vpc_route_delete", map[string]any{
			"vpc_id":    liveID,
			"route_id":  liveID,
			"confirmed": true,
		})
		if isErr || out["status"] != "deleting" || out["operation_id"] != faultID(33) || deletes != 1 {
			t.Fatalf("D61 single_active_route_control confirmed=true: want deleting with 1 DELETE, got deletes=%d %s", deletes, text)
		}
	})
}

// If the same route ID appears across multiple list pages in CREATED with the
// same destination CIDR but conflicting next-hop or route attributes (such as
// nextHop.ip.address, VIP/VM/MagicRouter targets, nextHopType, or destination
// fields), vpc_route_delete must refuse with API_ERROR before preview and with
// zero DELETE requests for both page orders and both confirmed values.
func TestVpcRouteDelete_ConflictingRouteAttributesAcrossPages(t *testing.T) {
	const otherRouteID = "22220000-0000-4000-8000-000000000002"
	for _, tc := range []struct {
		name  string
		first map[string]any
		other map[string]any
	}{
		{
			name: "next_hop_ip_address",
			first: map[string]any{
				"id":          liveID,
				"subnet":      "192.0.2.0/24",
				"status":      "ROUTE_STATUS_CREATED",
				"vpcId":       liveID,
				"nextHopType": "NEXT_HOP_TYPE_IP",
				"nextHop":     map[string]any{"ip": map[string]any{"address": "10.0.0.1"}},
			},
			other: map[string]any{
				"id":          liveID,
				"subnet":      "192.0.2.0/24",
				"status":      "ROUTE_STATUS_CREATED",
				"vpcId":       liveID,
				"nextHopType": "NEXT_HOP_TYPE_IP",
				"nextHop":     map[string]any{"ip": map[string]any{"address": "10.0.0.2"}},
			},
		},
		{
			name: "next_hop_vip_id",
			first: map[string]any{
				"id":      liveID,
				"subnet":  "192.0.2.0/24",
				"status":  "CREATED",
				"vpcId":   liveID,
				"nextHop": map[string]any{"vip": map[string]any{"vips": []any{map[string]any{"id": faultID(1)}}}},
			},
			other: map[string]any{
				"id":      liveID,
				"subnet":  "192.0.2.0/24",
				"status":  "CREATED",
				"vpcId":   liveID,
				"nextHop": map[string]any{"vip": map[string]any{"vips": []any{map[string]any{"id": faultID(2)}}}},
			},
		},
		{
			name: "next_hop_vm_interface",
			first: map[string]any{
				"id":     liveID,
				"subnet": "192.0.2.0/24",
				"status": "ROUTE_STATUS_CREATED",
				"vpcId":  liveID,
				"nextHop": map[string]any{
					"virtualMachine": map[string]any{
						"virtualMachine": map[string]any{"id": faultID(3)},
						"interface":      map[string]any{"id": faultID(4)},
					},
				},
			},
			other: map[string]any{
				"id":     liveID,
				"subnet": "192.0.2.0/24",
				"status": "ROUTE_STATUS_CREATED",
				"vpcId":  liveID,
				"nextHop": map[string]any{
					"virtualMachine": map[string]any{
						"virtualMachine": map[string]any{"id": faultID(3)},
						"interface":      map[string]any{"id": faultID(5)},
					},
				},
			},
		},
		{
			name: "next_hop_magic_router_az",
			first: map[string]any{
				"id":     liveID,
				"subnet": "192.0.2.0/24",
				"status": "ROUTE_STATUS_CREATED",
				"vpcId":  liveID,
				"nextHop": map[string]any{
					"magicRouter": map[string]any{
						"magicRouter": map[string]any{"id": faultID(6)},
						"azName":      "ru.AZ-1",
					},
				},
			},
			other: map[string]any{
				"id":     liveID,
				"subnet": "192.0.2.0/24",
				"status": "ROUTE_STATUS_CREATED",
				"vpcId":  liveID,
				"nextHop": map[string]any{
					"magicRouter": map[string]any{
						"magicRouter": map[string]any{"id": faultID(6)},
						"azName":      "ru.AZ-2",
					},
				},
			},
		},
		{
			name: "next_hop_missing_on_one_page",
			first: map[string]any{
				"id":      liveID,
				"subnet":  "192.0.2.0/24",
				"status":  "ROUTE_STATUS_CREATED",
				"vpcId":   liveID,
				"nextHop": map[string]any{"ip": map[string]any{"address": "10.0.0.1"}},
			},
			other: map[string]any{
				"id":     liveID,
				"subnet": "192.0.2.0/24",
				"status": "ROUTE_STATUS_CREATED",
				"vpcId":  liveID,
			},
		},
		{
			name: "destination_subnet",
			first: map[string]any{
				"id":      liveID,
				"subnet":  "192.0.2.0/24",
				"status":  "ROUTE_STATUS_CREATED",
				"vpcId":   liveID,
				"nextHop": map[string]any{"ip": map[string]any{"address": "10.0.0.1"}},
			},
			other: map[string]any{
				"id":      liveID,
				"subnet":  "203.0.113.0/24",
				"status":  "ROUTE_STATUS_CREATED",
				"vpcId":   liveID,
				"nextHop": map[string]any{"ip": map[string]any{"address": "10.0.0.1"}},
			},
		},
	} {
		for _, order := range []struct {
			label string
			page1 map[string]any
			page2 map[string]any
		}{
			{"forward", tc.first, tc.other},
			{"reverse", tc.other, tc.first},
		} {
			t.Run(tc.name+"/"+order.label, func(t *testing.T) {
				for _, confirmed := range []bool{false, true} {
					page1Reads, page2Reads, deletes := 0, 0, 0
					f := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
						w.Header().Set("Content-Type", "application/json")
						if r.Method != http.MethodGet {
							deletes++
							w.WriteHeader(http.StatusConflict)
							_, _ = io.WriteString(w, `{"message":"unexpected write"}`)
							return true
						}
						if strings.HasSuffix(r.URL.Path, "/routes/static") {
							if r.URL.Query().Get("pageToken") == "page-2" {
								page2Reads++
								_ = json.NewEncoder(w).Encode(map[string]any{
									"routes": []map[string]any{
										order.page2,
										{
											"id":     otherRouteID,
											"subnet": "198.51.100.0/24",
											"status": "ROUTE_STATUS_CREATED",
											"vpcId":  liveID,
										},
									},
								})
								return true
							}
							page1Reads++
							_ = json.NewEncoder(w).Encode(map[string]any{
								"routes":        []map[string]any{order.page1},
								"nextPageToken": "page-2",
							})
							return true
						}
						if strings.HasSuffix(r.URL.Path, "/vpcs/"+liveID) {
							_, _ = fmt.Fprintf(w, `{"id":%q,"name":"default","projectId":%q}`, liveID, dbaasProject)
							return true
						}
						return false
					}}
					r := apiFakeRegistry(t, f)
					out, text, isErr := callNamed(t, r, "vpc_route_delete", map[string]any{
						"vpc_id":    liveID,
						"route_id":  liveID,
						"confirmed": confirmed,
					})
					if page1Reads != 1 || page2Reads != 1 {
						t.Errorf("%s/%s confirmed=%v: page reads = (%d, %d), want (1, 1)", tc.name, order.label, confirmed, page1Reads, page2Reads)
					}
					if !isErr || out["reason"] != clierrors.CodeAPIError || out["status"] == "confirmation_required" {
						t.Errorf("%s/%s confirmed=%v: want API_ERROR without confirmation on conflicting route attributes, got %s", tc.name, order.label, confirmed, text)
					}
					if deletes != 0 {
						t.Errorf("%s/%s confirmed=%v: sent %d DELETE(s), want 0: %v", tc.name, order.label, confirmed, deletes, f.calls)
					}
				}
			})
		}
	}
}

// When one page carries whitespace-only status with state="ROUTE_STATUS_DELETING"
// and another page carries status="ROUTE_STATUS_DELETING", vpc_route_delete
// must produce the same safe already_deleting answer with zero DELETEs in both
// page orders and for both confirmed values.
func TestVpcRouteDelete_WhitespaceStatusFallbackOrderIndependent(t *testing.T) {
	rowWhitespaceStatus := map[string]any{
		"id":     liveID,
		"subnet": "192.0.2.0/24",
		"status": " ",
		"state":  "ROUTE_STATUS_DELETING",
		"vpcId":  liveID,
	}
	rowDirectStatus := map[string]any{
		"id":     liveID,
		"subnet": "192.0.2.0/24",
		"status": "ROUTE_STATUS_DELETING",
		"vpcId":  liveID,
	}
	for _, order := range []struct {
		name  string
		page1 map[string]any
		page2 map[string]any
	}{
		{"whitespace_first", rowWhitespaceStatus, rowDirectStatus},
		{"direct_first", rowDirectStatus, rowWhitespaceStatus},
	} {
		t.Run(order.name, func(t *testing.T) {
			for _, confirmed := range []bool{false, true} {
				page1Reads, page2Reads, deletes := 0, 0, 0
				f := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
					w.Header().Set("Content-Type", "application/json")
					if r.Method != http.MethodGet {
						deletes++
						w.WriteHeader(http.StatusConflict)
						_, _ = io.WriteString(w, `{"message":"unexpected write"}`)
						return true
					}
					if strings.HasSuffix(r.URL.Path, "/routes/static") {
						if r.URL.Query().Get("pageToken") == "page-2" {
							page2Reads++
							_ = json.NewEncoder(w).Encode(map[string]any{
								"routes": []map[string]any{order.page2},
							})
							return true
						}
						page1Reads++
						_ = json.NewEncoder(w).Encode(map[string]any{
							"routes":        []map[string]any{order.page1},
							"nextPageToken": "page-2",
						})
						return true
					}
					if strings.HasSuffix(r.URL.Path, "/vpcs/"+liveID) {
						_, _ = fmt.Fprintf(w, `{"id":%q,"name":"default","projectId":%q}`, liveID, dbaasProject)
						return true
					}
					return false
				}}
				r := apiFakeRegistry(t, f)
				out, text, isErr := callNamed(t, r, "vpc_route_delete", map[string]any{
					"vpc_id":    liveID,
					"route_id":  liveID,
					"confirmed": confirmed,
				})
				if page1Reads != 1 || page2Reads != 1 {
					t.Errorf("%s confirmed=%v: page reads = (%d, %d), want (1, 1)", order.name, confirmed, page1Reads, page2Reads)
				}
				target, _ := out["target"].(map[string]any)
				if isErr || out["status"] != "deleting" || out["already_deleting"] != true || out["resource_status"] != "ROUTE_STATUS_DELETING" || target["status"] != "ROUTE_STATUS_DELETING" {
					t.Errorf("%s confirmed=%v: want already_deleting with resource_status=ROUTE_STATUS_DELETING, got %s", order.name, confirmed, text)
				}
				untrusted, _ := out["_untrusted"].([]any)
				if !slices.Contains(untrusted, any("resource_status")) {
					t.Errorf("%s confirmed=%v: missing resource_status in _untrusted %v: %s", order.name, confirmed, untrusted, text)
				}
				if deletes != 0 {
					t.Errorf("%s confirmed=%v: sent %d DELETE(s), want 0: %v", order.name, confirmed, deletes, f.calls)
				}
			}
		})
	}
}

// Disks in deleting/deleted states padded with spaces, tabs, or newlines must
// settle idempotently (already_deleting / already_deleted) with zero DELETEs
// and no confirmation prompt.
func TestDiskDelete_DeletingWhitespace(t *testing.T) {
	for _, tc := range []struct {
		name       string
		state      string
		wantStatus string
		deleting   bool
	}{
		{"spaces_deleting", " deleting ", "deleting", true},
		{"tab_newline_DELETING", "\tDELETING\n", "deleting", true},
		{"spaces_deleted", " deleted ", "already_deleted", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, confirmed := range []bool{false, true} {
				reads, deletes := 0, 0
				f := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
					w.Header().Set("Content-Type", "application/json")
					if r.Method != http.MethodGet {
						deletes++
						w.WriteHeader(http.StatusConflict)
						_, _ = io.WriteString(w, `{"message":"unexpected write"}`)
						return true
					}
					if r.URL.Path == "/api/v1/disks/"+liveID {
						reads++
						_ = json.NewEncoder(w).Encode(map[string]any{
							"id":    liveID,
							"name":  "data-disk",
							"state": tc.state,
							"vms":   []any{},
						})
						return true
					}
					return false
				}}
				r := apiFakeRegistry(t, f)
				out, text, isErr := callNamed(t, r, "disk_delete", map[string]any{
					"disk_id":   liveID,
					"confirmed": confirmed,
				})
				if isErr || out["status"] != tc.wantStatus {
					t.Errorf("confirmed=%v: want status %s, got %s", confirmed, tc.wantStatus, text)
				}
				if tc.deleting && out["already_deleting"] != true {
					t.Errorf("confirmed=%v: want already_deleting=true, got %s", confirmed, text)
				}
				if !tc.deleting && out["existed"] != false {
					t.Errorf("confirmed=%v: want existed=false, got %s", confirmed, text)
				}
				if reads == 0 || deletes != 0 {
					t.Errorf("confirmed=%v: reads=%d writes=%d, want reads>0 writes=0: %v", confirmed, reads, deletes, f.calls)
				}
			}
		})
	}
}

// Floating IPs addressed by id or ip_address with whitespace-padded deleting
// or deleted states must settle idempotently with zero DELETEs and no
// confirmation prompt.
func TestReleaseFloatingIP_DeletingWhitespaceByIDAndAddress(t *testing.T) {
	const ip = "192.0.2.42"
	for _, state := range []string{" deleting ", "\tDELETING\n", " deleted "} {
		deleting := strings.EqualFold(strings.TrimSpace(state), "deleting")
		for _, tc := range []struct {
			name string
			args map[string]any
			byID bool
		}{
			{"by_id", map[string]any{"id": liveID}, true},
			{"by_ip_address", map[string]any{"ip_address": ip}, false},
		} {
			t.Run(strings.TrimSpace(state)+"/"+tc.name, func(t *testing.T) {
				for _, confirmed := range []bool{false, true} {
					reads, deletes := 0, 0
					f := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
						w.Header().Set("Content-Type", "application/json")
						if r.Method != http.MethodGet {
							deletes++
							w.WriteHeader(http.StatusConflict)
							_, _ = io.WriteString(w, `{"message":"unexpected write"}`)
							return true
						}
						item := map[string]any{
							"id":         liveID,
							"ip_address": ip,
							"state":      state,
							"project_id": dbaasProject,
						}
						if tc.byID && r.URL.Path == "/api/v1/floating-ips/"+liveID {
							reads++
							_ = json.NewEncoder(w).Encode(item)
							return true
						}
						if !tc.byID && r.URL.Path == "/api/v1/floating-ips" && r.URL.Query().Get("project_id") == dbaasProject {
							reads++
							_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{item}, "total": 1})
							return true
						}
						return false
					}}
					r := apiFakeRegistry(t, f)
					out, text, isErr := callNamed(t, r, "release_floating_ip", withConfirmed(tc.args, confirmed))
					if deleting {
						if isErr || out["status"] != "deleting" || out["already_deleting"] != true {
							t.Errorf("confirmed=%v: want already_deleting, got %s", confirmed, text)
						}
					} else {
						if isErr || out["status"] != "already_deleted" || out["existed"] != false {
							t.Errorf("confirmed=%v: want already_deleted, got %s", confirmed, text)
						}
					}
					if reads == 0 || deletes != 0 {
						t.Errorf("confirmed=%v: reads=%d writes=%d, want reads>0 writes=0", confirmed, reads, deletes)
					}
				}
			})
		}
	}
}

// When GET /v1/vpcs/<vpc>/routes/static reports total > len(routes) with an
// empty next_page_token, vpc_route_delete must refuse with API_ERROR and zero
// DELETE requests for both CREATED and DELETING rows and both confirmed values.
func TestVpcRouteDelete_IncompleteTotalStopsBeforeDelete(t *testing.T) {
	for _, status := range []string{"ROUTE_STATUS_CREATED", "ROUTE_STATUS_DELETING"} {
		for _, totalField := range []string{"total", "total_count"} {
			t.Run(status+"/"+totalField, func(t *testing.T) {
				for _, confirmed := range []bool{false, true} {
					deletes := 0
					f := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
						w.Header().Set("Content-Type", "application/json")
						if r.Method != http.MethodGet {
							deletes++
							w.WriteHeader(http.StatusConflict)
							_, _ = io.WriteString(w, `{"message":"unexpected write"}`)
							return true
						}
						if strings.HasSuffix(r.URL.Path, "/routes/static") {
							_ = json.NewEncoder(w).Encode(map[string]any{
								"routes": []map[string]any{{
									"id":     liveID,
									"subnet": "192.0.2.0/24",
									"status": status,
									"vpcId":  liveID,
								}},
								totalField: 4,
							})
							return true
						}
						if strings.HasSuffix(r.URL.Path, "/vpcs/"+liveID) {
							_, _ = fmt.Fprintf(w, `{"id":%q,"name":"default","projectId":%q}`, liveID, dbaasProject)
							return true
						}
						return false
					}}
					r := apiFakeRegistry(t, f)
					out, text, isErr := callNamed(t, r, "vpc_route_delete", map[string]any{
						"vpc_id":    liveID,
						"route_id":  liveID,
						"confirmed": confirmed,
					})
					if !isErr || out["reason"] != clierrors.CodeAPIError || out["status"] == "confirmation_required" {
						t.Errorf("confirmed=%v: want API_ERROR without confirmation, got %s", confirmed, text)
					}
					if deletes != 0 {
						t.Errorf("confirmed=%v: sent %d DELETE(s), want 0", confirmed, deletes)
					}
				}
			})
		}
	}
}

// After release_floating_ip reaches DELETE, the cloud-provided IP address in
// "released" must be marked in "_untrusted".
func TestReleaseFloatingIP_ReleasedFieldInUntrusted(t *testing.T) {
	const ip = "198.51.100.77"
	deletes := 0
	f := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/floating-ips/"+liveID {
			if r.Method == http.MethodGet {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id":         liveID,
					"ip_address": ip,
					"state":      "available",
					"project_id": dbaasProject,
				})
				return true
			}
			if r.Method == http.MethodDelete {
				deletes++
				w.WriteHeader(http.StatusNoContent)
				return true
			}
		}
		return false
	}}
	r := apiFakeRegistry(t, f)
	out, text, isErr := callNamed(t, r, "release_floating_ip", map[string]any{
		"id":        liveID,
		"confirmed": true,
	})
	if isErr || out["status"] != "ok" || out["released"] != ip || deletes != 1 {
		t.Fatalf("want released=%s with 1 DELETE, got deletes=%d %s", ip, deletes, text)
	}
	untrusted, _ := out["_untrusted"].([]any)
	for _, field := range []string{"released", "id", "message"} {
		if !slices.Contains(untrusted, any(field)) {
			t.Errorf("missing %q in _untrusted %v: %s", field, untrusted, text)
		}
	}
}

// Floating IPs whose state is omitted, empty, or whitespace-only must fall back
// to status (with strings.TrimSpace), settling deleting/deleted idempotently
// with zero DELETEs and no confirmation prompt for both id and ip_address.
func TestReleaseFloatingIP_StatusFallbackByIDAndAddress(t *testing.T) {
	const ip = "203.0.113.10"
	cases := []struct {
		name      string
		hasState  bool
		stateVal  string
		statusVal string
		wantState string
		deleting  bool
	}{
		{"omitted_state_deleting", false, "", "deleting", "deleting", true},
		{"empty_state_deleting", true, "", "deleting", "deleting", true},
		{"spaces_state_padded_deleting", true, "   ", " deleting ", "deleting", true},
		{"omitted_state_padded_deleted", false, "", " deleted ", "deleted", false},
		{"empty_state_padded_deleted", true, "", " deleted ", "deleted", false},
		{"spaces_state_upper_deleted", true, "   ", "\tDELETED\n", "DELETED", false},
		{"state_precedence_deleting", true, " deleting ", "available", "deleting", true},
	}
	for _, tc := range cases {
		for _, sel := range []struct {
			name string
			args map[string]any
			byID bool
		}{
			{"by_id", map[string]any{"id": liveID}, true},
			{"by_ip_address", map[string]any{"ip_address": ip}, false},
		} {
			t.Run(tc.name+"/"+sel.name, func(t *testing.T) {
				for _, confirmed := range []bool{false, true} {
					reads, deletes := 0, 0
					f := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
						w.Header().Set("Content-Type", "application/json")
						if r.Method != http.MethodGet {
							deletes++
							w.WriteHeader(http.StatusConflict)
							_, _ = io.WriteString(w, `{"message":"unexpected write"}`)
							return true
						}
						item := map[string]any{
							"id":         liveID,
							"ip_address": ip,
							"status":     tc.statusVal,
							"project_id": dbaasProject,
						}
						if tc.hasState {
							item["state"] = tc.stateVal
						}
						if sel.byID && r.URL.Path == "/api/v1/floating-ips/"+liveID {
							reads++
							_ = json.NewEncoder(w).Encode(item)
							return true
						}
						if !sel.byID && r.URL.Path == "/api/v1/floating-ips" && r.URL.Query().Get("project_id") == dbaasProject {
							reads++
							_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{item}, "total": 1})
							return true
						}
						return false
					}}
					r := apiFakeRegistry(t, f)
					out, text, isErr := callNamed(t, r, "release_floating_ip", withConfirmed(sel.args, confirmed))
					if tc.deleting {
						target, _ := out["target"].(map[string]any)
						if isErr || out["status"] != "deleting" || out["already_deleting"] != true ||
							out["resource_status"] != tc.wantState || target["id"] != liveID ||
							target["ip_address"] != ip || target["status"] != tc.wantState {
							t.Errorf("confirmed=%v: want already_deleting (%s), got %s", confirmed, tc.wantState, text)
						}
					} else {
						if isErr || out["status"] != "already_deleted" || out["existed"] != false {
							t.Errorf("confirmed=%v: want already_deleted, got %s", confirmed, text)
						}
					}
					if reads == 0 || deletes != 0 {
						t.Errorf("confirmed=%v: reads=%d writes=%d, want reads>0 writes=0", confirmed, reads, deletes)
					}
				}
			})
		}
	}
}
