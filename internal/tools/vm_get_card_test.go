// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"fmt"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
)

const (
	vmCardFlavor = "00000000-0000-4000-8000-000000000311"
	vmCardNIC    = "00000000-0000-4000-8000-000000000312"
	vmCardSG     = "00000000-0000-4000-8000-000000000313"
	vmCardSubnet = "00000000-0000-4000-8000-000000000314"
)

func vmCardAPI(flavor string) *apiFake {
	return &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
		switch req.URL.Path {
		case "/api/v1/vms":
			if req.URL.Query().Get("project_id") != dbaasProject {
				http.NotFound(w, req)
				break
			}
			fmt.Fprintf(w, `{"items":[{"id":%q,"name":"web"}],"total":1}`, resMine)
		case "/api/v1/vms/" + resMine:
			fmt.Fprintf(w, `{"id":%q,"name":"web","state":"running","interfaces":[{"id":%q,"ip_address":"192.0.2.1","primary":true,"type":"regular","state":"created"}],"image":{"id":"image","name":"system"}%s}`, resMine, vmCardNIC, flavor)
		case "/api/v1/interfaces":
			fmt.Fprintf(w, `[{"id":%q,"vm":{"id":%q},"security_groups":[{"id":%q,"name":"app-group","state":"created"}],"subnet":{"id":%q,"name":"app-subnet","state":"created"}}]`, vmCardNIC, resMine, vmCardSG, vmCardSubnet)
		case "/api/v1/security-groups/" + vmCardSG + "/rules":
			io.WriteString(w, `{"items":[],"total":0}`)
		case "/api/v1/flavors":
			io.WriteString(w, `{"items":[{"id":"decoy","name":"small"}],"total":1}`)
		default:
			http.NotFound(w, req)
		}
		return true
	}}
}

func vmCardUnchecked(m map[string]any) []string {
	var unchecked []string
	rows, _ := m["not_checked"].([]any)
	for _, entry := range rows {
		row := entry.(map[string]any)
		if check, ok := row["check"].(string); ok && row["why"] != nil && row["why"] != "" {
			unchecked = append(unchecked, check)
		}
	}
	return unchecked
}

func TestVMGet_CardRequestsAndFlavor(t *testing.T) {
	const compute = "GET compute.api.cloud.ru/api/v1/"
	for _, mode := range []string{"default", "full", "light"} {
		t.Run(mode, func(t *testing.T) {
			fake := vmCardAPI(fmt.Sprintf(`,"flavor":{"id":%q,"name":"small"}`, vmCardFlavor))
			reg := apiFakeRegistry(t, fake)
			args := map[string]any{"vm_id": resMine}
			if mode != "default" {
				args["light"] = mode == "light"
			}
			want := []string{compute + "vms/" + resMine}
			if mode != "light" {
				want = append(want, compute+"interfaces")
			}
			var previous map[string]any
			for range 2 {
				before := fake.count()
				m, raw, failed := callNamed(t, reg, "vm_get", args)
				if failed || m["flavor_id"] != vmCardFlavor || m["flavor_name"] != "small" || m["private_ip"] != "192.0.2.1" || m["image"].(map[string]any)["name"] != "system" {
					t.Fatalf("VM card or flavor: %s", raw)
				}
				if got := fake.calls[before:]; !slices.Equal(got, want) {
					t.Fatalf("requests = %v, want %v", got, want)
				}
				marked, _ := m["_untrusted"].([]any)
				for _, field := range []string{"flavor_id", "flavor_name"} {
					if !slices.Contains(marked, any(field)) {
						t.Errorf("missing marker for %s", field)
					}
				}
				row := firstRow(t, m)
				unchecked := vmCardUnchecked(m)
				if mode == "light" {
					for _, field := range []string{"security_groups", "subnet", "allowed_address_pairs"} {
						if _, present := row[field]; present || !slices.Contains(unchecked, field) {
							t.Errorf("light card must omit %s and explain it: %s", field, raw)
						}
					}
				} else if row["security_groups"].([]any)[0].(map[string]any)["name"] != "app-group" || row["subnet"].(map[string]any)["name"] != "app-subnet" || len(unchecked) != 0 {
					t.Errorf("full interface and subnet: %s", raw)
				}
				if previous != nil && !reflect.DeepEqual(previous, m) {
					t.Errorf("repeat changed the card: %s", raw)
				}
				previous = m
			}
		})
	}
}

func TestVMGet_NameAndDiagnosisStillReadNetworkFacts(t *testing.T) {
	const compute = "GET compute.api.cloud.ru/api/v1/"
	for _, diagnose := range []bool{false, true} {
		fake := vmCardAPI("")
		reg := apiFakeRegistry(t, fake)
		reg.SetProjectBound()
		m, raw, failed := callNamed(t, reg, "vm_get", map[string]any{"name": "web", "diagnose": diagnose})
		want := []string{compute + "vms", compute + "vms/" + resMine, compute + "interfaces"}
		if diagnose {
			want = append(want, compute+"security-groups/"+vmCardSG+"/rules")
		}
		if failed || !slices.Equal(fake.calls, want) || m["id"] != resMine || !slices.Contains(vmCardUnchecked(m), "flavor_id") {
			t.Fatalf("diagnose=%v, requests %v, card %s", diagnose, fake.calls, raw)
		}
		if diagnose && (m["result"] != "ok" || m["exposure"] == nil) {
			t.Errorf("missing flavor should preserve network diagnosis: %s", raw)
		}
	}
}

func TestVMGet_ReportsOnlyKnownFlavorFields(t *testing.T) {
	for _, tc := range []struct {
		name, json, id, label string
	}{
		{"missing", "", "", ""},
		{"null", `,"flavor":null`, "", ""},
		{"id", fmt.Sprintf(`,"flavor":{"id":%q}`, vmCardFlavor), vmCardFlavor, ""},
		{"name", `,"flavor":{"name":"small"}`, "", "small"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := vmCardAPI(tc.json)
			m, raw, failed := callNamed(t, apiFakeRegistry(t, fake), "vm_get", map[string]any{"vm_id": resMine, "light": true})
			if failed || fake.count() != 1 {
				t.Fatalf("card: %s, requests: %v", raw, fake.calls)
			}
			unchecked := vmCardUnchecked(m)
			for field, want := range map[string]string{"flavor_id": tc.id, "flavor_name": tc.label} {
				got, exists := m[field]
				if exists != (want != "") || (exists && got != want) || slices.Contains(unchecked, field) != (want == "") {
					t.Errorf("%s = %v, unchecked = %v, want %q", field, got, unchecked, want)
				}
			}
		})
	}
}

func TestVMGet_ConflictingModesBeforeProjectLookup(t *testing.T) {
	fake := vmCardAPI("")
	r := apiFakeRegistry(t, fake)
	r.SetProjectBound()
	m, raw, failed := callNamed(t, r, "vm_get", map[string]any{"vm_id": resMine, "light": true, "diagnose": true})
	message, _ := m["error"].(string)
	if !failed || m["reason"] != "USAGE" || !strings.Contains(message, "light") || !strings.Contains(message, "diagnose") || fake.count() != 0 {
		t.Fatalf("conflicting modes: %s, requests %v", raw, fake.calls)
	}
}

func TestVMRead_ProjectChecksNormalizedSelectors(t *testing.T) {
	for _, tool := range []string{"vm_get", "vm_console"} {
		f := &ownerFake{}
		r := ownerRegistry(t, f, true, ownProject)
		for _, ref := range []string{resForeign, " " + resForeign + " "} {
			m, text, failed := callNamed(t, r, tool, map[string]any{"name": ref})
			if !failed || m["reason"] != "NOT_FOUND" {
				t.Errorf("%s: expected project refusal, got %s", tool, text)
			}
		}
		for _, request := range f.log() {
			if request != "GET compute.api.cloud.ru/api/v1/vms" {
				t.Errorf("%s: project admission made an unexpected request: %s", tool, request)
			}
		}
	}
}
