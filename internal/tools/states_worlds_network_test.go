// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
)

// netStateRow describes what a network tool answers for a resource in a
// specification state — a row of its table «state → answer».
type netStateRow string

const (
	// Name/destination taken: USAGE with existing_id naming the state; 0 writes.
	netRowTakenUsage netStateRow = "refused: name taken"
	// Resource in a state the action refuses before the question (not free,
	// in_use, or still creating): USAGE naming the state; 0 writes.
	netRowRefusedUsage netStateRow = "refused: state"
	// Still being created (D61 passingRefusal): USAGE with resource_status; 0 writes.
	netRowPassingRefused netStateRow = "refused: still creating"
	// Platform is already deleting it (D61): status deleting, already_deleting=true; 0 writes.
	netRowAlreadyDeleting netStateRow = "under way"
	// Platform reports it already deleted (D61): status already_deleted, existed=false; 0 writes.
	netRowAlreadyDeleted netStateRow = "already_deleted"
	// Asks for confirmation without a state warning; 1 write after confirmed=true.
	netRowAsks netStateRow = "asks"
	// Asks for confirmation with a warning naming the state; 1 write after confirmed=true.
	netRowAsksWarned netStateRow = "asks with warning"
)

// networkStateRows is the table «state → answer» of the Compute networking and
// VPC static route tools, one row per state of scripts/api-contract-states.json.
var networkStateRows = map[string]map[string]netStateRow{
	"fip_attach": {
		"available":      netRowAsks,
		"in_use":         netRowRefusedUsage,
		"error":          netRowRefusedUsage,
		"error_creating": netRowRefusedUsage,
		"error_deleting": netRowRefusedUsage,
		"creating":       netRowRefusedUsage,
		"deleting":       netRowRefusedUsage,
		"updating":       netRowRefusedUsage,
		"attaching":      netRowRefusedUsage,
		"detaching":      netRowRefusedUsage,
	},
	"release_floating_ip": {
		"available":      netRowAsks,
		"in_use":         netRowRefusedUsage,
		"error":          netRowAsksWarned,
		"error_creating": netRowAsks,
		"error_deleting": netRowAsksWarned,
		"creating":       netRowPassingRefused,
		"deleting":       netRowAlreadyDeleting,
		"updating":       netRowAsks,
		"attaching":      netRowAsks,
		"detaching":      netRowAsks,
	},
	"snat_create": {
		"created":        netRowTakenUsage,
		"error":          netRowTakenUsage,
		"error_creating": netRowTakenUsage,
		"error_deleting": netRowTakenUsage,
		"creating":       netRowTakenUsage,
		"deleting":       netRowTakenUsage,
		"updating":       netRowTakenUsage,
	},
	"snat_delete": {
		"created":        netRowAsks,
		"error":          netRowAsksWarned,
		"error_creating": netRowAsks,
		"error_deleting": netRowAsksWarned,
		"creating":       netRowPassingRefused,
		"deleting":       netRowAlreadyDeleting,
		"updating":       netRowAsks,
	},
	"subnet_create": {
		"created":        netRowTakenUsage,
		"error":          netRowTakenUsage,
		"error_creating": netRowTakenUsage,
		"error_deleting": netRowTakenUsage,
		"creating":       netRowTakenUsage,
		"deleting":       netRowTakenUsage,
		"updating":       netRowTakenUsage,
	},
	"subnet_delete": {
		"created":        netRowAsks,
		"error":          netRowAsksWarned,
		"error_creating": netRowAsks,
		"error_deleting": netRowAsksWarned,
		"creating":       netRowPassingRefused,
		"deleting":       netRowAlreadyDeleting,
		"updating":       netRowAsks,
	},
	"vpc_route_create": {
		"ROUTE_STATUS_UNSPECIFIED":   netRowTakenUsage,
		"ROUTE_STATUS_NEW":           netRowTakenUsage,
		"ROUTE_STATUS_CREATING":      netRowTakenUsage,
		"ROUTE_STATUS_CREATED":       netRowTakenUsage,
		"ROUTE_STATUS_FAILED_CREATE": netRowTakenUsage,
		"ROUTE_STATUS_DELETING":      netRowTakenUsage,
		"ROUTE_STATUS_DELETED":       netRowTakenUsage,
		"ROUTE_STATUS_FAILED_DELETE": netRowTakenUsage,
	},
	"vpc_route_delete": {
		"ROUTE_STATUS_UNSPECIFIED":   netRowAsks,
		"ROUTE_STATUS_NEW":           netRowAsks,
		"ROUTE_STATUS_CREATING":      netRowAsks,
		"ROUTE_STATUS_CREATED":       netRowAsks,
		"ROUTE_STATUS_FAILED_CREATE": netRowAsks,
		"ROUTE_STATUS_DELETING":      netRowAlreadyDeleting,
		"ROUTE_STATUS_DELETED":       netRowAlreadyDeleted,
		"ROUTE_STATUS_FAILED_DELETE": netRowAsks,
	},
}

func init() { addStateRows(stateRowsOf, networkStateRows) }

const (
	stateFIPID    = "00000000-0000-4000-8000-0000000000f1"
	stateIfaceID  = "00000000-0000-4000-8000-00000000001f"
	stateSNATID   = "00000000-0000-4000-8000-000000000051"
	stateSubnetID = "00000000-0000-4000-8000-000000000052"
	stateRouteID  = "00000000-0000-4000-8000-000000000053"
)

func TestStates_Network_EveryStateOfTheSpecHasAWorld(t *testing.T) {
	for toolName, rows := range networkStateRows {
		for state, row := range rows {
			for _, confirmed := range []bool{false, true} {
				rt := networkStateWorld(toolName, state)
				r := stateWorldReg(t, rt)
				tl, ok := r.Lookup(toolName)
				if !ok {
					t.Fatalf("networkStateRows names %s, which is no tool", toolName)
				}
				args := networkStateArgs(toolName, confirmed)
				text, isErr, pan := contractCall(tl, args, 5*time.Second)
				if pan != "" {
					t.Fatalf("%s in %s confirmed=%v panicked: %s", toolName, state, confirmed, pan)
				}
				var m map[string]any
				_ = json.Unmarshal([]byte(text), &m)
				writes := rt.writes()
				wantWrites := 0
				var problem string
				switch row {
				case netRowTakenUsage:
					if !isErr || m["reason"] != clerrors.CodeUsage || m["existing_id"] == nil || !strings.Contains(text, state) {
						problem = "not USAGE naming existing_id and state"
					}
				case netRowRefusedUsage:
					if !isErr || m["reason"] != clerrors.CodeUsage {
						problem = "not USAGE refusal"
					} else if state != "in_use" && !strings.Contains(text, state) {
						problem = "USAGE refusal does not name state"
					}
				case netRowPassingRefused:
					if !isErr || m["reason"] != clerrors.CodeUsage || m["resource_status"] != state {
						problem = "not USAGE with resource_status"
					}
				case netRowAlreadyDeleting:
					if isErr || m["status"] != "deleting" || m["already_deleting"] != true || m["resource_status"] != state {
						problem = "not deleting with already_deleting and resource_status"
					}
				case netRowAlreadyDeleted:
					if isErr || m["status"] != "already_deleted" || m["existed"] != false {
						problem = "not already_deleted with existed=false"
					}
				case netRowAsks, netRowAsksWarned:
					if confirmed {
						wantWrites = 1
						if isErr {
							problem = "write after consent returned error"
						}
					} else if m["status"] != "confirmation_required" {
						problem = "no question"
					} else {
						warn, _ := m["warning"].(string)
						hasWarn := strings.Contains(warn, state)
						if (row == netRowAsksWarned) != hasWarn {
							problem = "warning mismatch: " + warn
						}
					}
				}
				if problem != "" {
					t.Errorf("%s in %s (%s), confirmed=%v: %s: %s", toolName, state, row, confirmed, problem, text)
				}
				if writes != wantWrites {
					t.Errorf("%s in %s (%s), confirmed=%v: %d writes, want %d: %v", toolName, state, row, confirmed, writes, wantWrites, rt.snapshot())
				}
			}
		}
	}
}

func networkStateArgs(toolName string, confirmed bool) map[string]any {
	switch toolName {
	case "fip_attach":
		return map[string]any{"fip": stateFIPID, "vm": stateVMID, "confirmed": confirmed}
	case "release_floating_ip":
		return map[string]any{"id": stateFIPID, "confirmed": confirmed}
	case "snat_create":
		return map[string]any{"name": "gw", "confirmed": confirmed}
	case "snat_delete":
		return map[string]any{"id": stateSNATID, "confirmed": confirmed}
	case "subnet_create":
		return map[string]any{"name": "app", "cidr": "10.0.2.0/24", "vpc_id": contractID, "confirmed": confirmed}
	case "subnet_delete":
		return map[string]any{"subnet_id": stateSubnetID, "confirmed": confirmed}
	case "vpc_route_create":
		return map[string]any{"vpc_id": contractID, "subnet": "10.20.0.0/24", "next_hop_vm_id": stateVMID, "next_hop_interface_id": stateIfaceID, "confirmed": confirmed}
	case "vpc_route_delete":
		return map[string]any{"vpc_id": contractID, "route_id": stateRouteID, "confirmed": confirmed}
	}
	return map[string]any{"confirmed": confirmed}
}

func networkStateWorld(toolName, state string) *stateWorldRT {
	fipJSON := `{"id":"` + stateFIPID + `","name":"fip-web","ip_address":"203.0.113.10","state":"` + state + `"}`
	snatJSON := `{"id":"` + stateSNATID + `","name":"gw","state":"` + state + `","availability_zone":{"id":"` + contractID + `","name":"ru.AZ-1"}}`
	subnetJSON := `{"id":"` + stateSubnetID + `","name":"app","state":"` + state + `","vpc_id":"` + contractID + `","subnet_address":"10.0.1.0/24","availability_zone_id":"` + contractID + `","can_delete":true}`
	routeJSON := `{"id":"` + stateRouteID + `","subnet":"10.20.0.0/24","status":"` + state + `"}`
	return &stateWorldRT{handle: func(r *http.Request) (int, string) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/api/v1/floating-ips/"+stateFIPID):
			return 200, fipJSON
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/api/v1/floating-ips"):
			return 200, `{"items":[` + fipJSON + `],"total":1}`
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/api/v1/vms"):
			return 200, `{"items":[{"id":"` + stateVMID + `","name":"web","state":"running"}],"total":1}`
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/api/v1/vms/"+stateVMID):
			return 200, `{"id":"` + stateVMID + `","name":"web","state":"running","interfaces":[{"id":"` + stateIfaceID + `","name":"eth0","primary":true}]}`
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/api/v1/nat-gateways"):
			return 200, `{"items":[` + snatJSON + `],"total":1}`
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/api/v1/subnets/"+stateSubnetID):
			return 200, subnetJSON
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/api/v1/subnets"):
			return 200, `{"items":[` + subnetJSON + `],"total":1}`
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/availability-zones"):
			return 200, `{"items":[{"id":"` + contractID + `","name":"ru.AZ-1"}],"total":1}`
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/routes/static"):
			return 200, `{"routes":[` + routeJSON + `]}`
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/v1/vpcs/"+contractID):
			return 200, `{"id":"` + contractID + `","name":"main","projectId":"` + contractID + `"}`
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/v1/vpcs"):
			return 200, `{"vpcs":[{"id":"` + contractID + `","name":"main","default":true}]}`
		case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/api/v1/floating-ips/"):
			return 200, `{"id":"` + stateFIPID + `","name":"fip-web","ip_address":"203.0.113.10","state":"in_use","vm":{"id":"` + stateVMID + `"},"interface":{"id":"` + stateIfaceID + `"}}`
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/api/v1/floating-ips/"):
			return 200, fipJSON
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/routes/static/"):
			return 200, `{"id":"op-route-1","done":true,"resourceId":"` + stateRouteID + `"}`
		case r.Method == http.MethodDelete:
			return 204, ``
		}
		return 200, `{"items":[],"total":0,"id":"` + contractID + `","done":true}`
	}}
}
