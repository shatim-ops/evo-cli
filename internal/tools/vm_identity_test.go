// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"fmt"
	"net/http"
	"testing"
)

func TestVMIdentityBeforeMutation(t *testing.T) {
	const fipID = "00000000-0000-4000-8000-000000000042"
	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"backup_create", map[string]any{"vm_id": liveID, "name": "copy"}},
		{"fip_attach", map[string]any{"vm": liveID, "fip": fipID}},
		{"destroy", map[string]any{"vm_id": liveID}},
		{"vm_stop", map[string]any{"vm_id": liveID}},
		{"vm_resize", map[string]any{"vm_id": liveID, "flavor": "large"}},
		{"tg_create", map[string]any{"vm_id": liveID, "name": "group"}},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			for _, field := range []string{"", `"id":"",`, `"id":"   ",`, fmt.Sprintf(`"id":%q,`, goneID)} {
				for _, confirmed := range []bool{false, true} {
					reads, writes := 0, 0
					f := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
						switch {
						case r.Method != http.MethodGet:
							writes++
							http.Error(w, "unexpected write", http.StatusBadRequest)
						case r.URL.Path == "/api/v1/vms/"+liveID:
							reads++
							fmt.Fprintf(w, `{%s"name":"web","state":"running","interfaces":[{"id":%q,"primary":true}]}`, field, faultID(0x43))
						case r.URL.Path == "/api/v1/vms":
							fmt.Fprintf(w, `{"items":[{"id":%q,"name":"web"}],"total":1}`, liveID)
						case r.URL.Path == "/api/v1/floating-ips":
							fmt.Fprintf(w, `{"items":[{"id":%q,"ip_address":"203.0.113.1","state":"available"}],"total":1}`, fipID)
						default:
							fmt.Fprint(w, `{"items":[],"total":0,"target_groups":[]}`)
						}
						return true
					}}
					m, raw, failed := callNamed(t, apiFakeRegistry(t, f), tc.tool, withConfirmed(tc.args, confirmed))
					if reads != 1 || writes != 0 || !failed || m["reason"] != "API_ERROR" {
						t.Errorf("field=%s confirmed=%v reads=%d writes=%d answer=%s", field, confirmed, reads, writes, raw)
					}
				}
			}
		})
	}
}

func TestVMIdentityAfterTransientState(t *testing.T) {
	reads, writes := 0, 0
	f := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
		switch {
		case r.Method != http.MethodGet:
			writes++
			http.Error(w, "unexpected write", http.StatusBadRequest)
		case r.URL.Path == "/api/v1/vms/"+liveID:
			reads++
			if reads == 1 {
				fmt.Fprintf(w, `{"id":%q,"state":"creating"}`, liveID)
			} else {
				fmt.Fprint(w, `{"state":"running"}`)
			}
		default:
			return false
		}
		return true
	}}
	m, raw, failed := callNamed(t, apiFakeRegistry(t, f), "vm_stop", map[string]any{"vm_id": liveID, "confirmed": true})
	if reads != 2 || writes != 0 || !failed || m["reason"] != "API_ERROR" {
		t.Errorf("reads=%d writes=%d answer=%s", reads, writes, raw)
	}
}
