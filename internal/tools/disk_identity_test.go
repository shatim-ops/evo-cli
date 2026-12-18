// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

func TestDiskDeleteRequiresProofBeforeSettlingReceipt(t *testing.T) {
	stackHome(t)
	a := &diskReadAPI{list: []string{faultDisk}, card: map[string]any{"id": faultDisk, "state": "available"}}
	writes := 0
	tr := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodDelete {
			writes++
			return nil, io.EOF
		}
		return a.RoundTrip(req)
	})
	cloud := provision.NewCloudRuAdapter(&http.Client{Transport: tr}, "")
	cloud.Backoff = time.Millisecond
	r := raRegistry(t, tr, cloud, nil)
	root, _ := r.stateDir()
	dir := intent.Dir(root)
	args := map[string]any{"disk_id": faultDisk, "confirmed": true}
	_, raw, failed := callNamed(t, r, "disk_delete", args)
	initial := intent.Pending(dir)
	if !failed || writes == 0 || len(initial) != 1 {
		t.Fatalf("lost response: pending=%d writes=%d: %s", len(initial), writes, raw)
	}
	sent := writes
	a.card = map[string]any{"id": goneID, "state": "deleted"}
	m, raw, failed := callNamed(t, r, "disk_delete", args)
	if p := intent.Pending(dir); !failed || m["reason"] != "API_ERROR" || writes != sent || len(p) != 1 || p[0].ID != initial[0].ID {
		t.Fatalf("mismatched card: pending=%d: %s", len(p), raw)
	}
	a.card["id"] = faultDisk
	m, raw, failed = callNamed(t, r, "disk_delete", args)
	if p := intent.Pending(dir); failed || m["status"] != "already_deleted" || writes != sent || len(p) != 0 {
		t.Fatalf("matching card: pending=%d: %s", len(p), raw)
	}
}

func TestDiskIdentityBeforeMutation(t *testing.T) {
	for _, tc := range []struct{ name, field string }{
		{"other", fmt.Sprintf(`"id":%q,`, goneID)},
		{"empty", `"id":"",`},
		{"missing", ""},
		{"blank", `"id":"   ",`},
		{"null", `"id":null,`},
	} {
		t.Run(tc.name, func(t *testing.T) { testDiskIdentityBeforeMutation(t, tc.field) })
	}
}

func testDiskIdentityBeforeMutation(t *testing.T, idField string) {
	for _, tool := range []string{"disk_attach", "disk_detach", "disk_resize", "disk_delete", "backup_create"} {
		for _, again := range []bool{false, true} {
			if again && (tool == "disk_delete" || tool == "backup_create") {
				continue
			}
			for _, confirmed := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/second=%v/confirmed=%v", tool, again, confirmed), func(t *testing.T) {
					reads, writes := 0, 0
					f := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
						switch {
						case r.Method != "GET":
							writes++
							http.Error(w, "unexpected write", 400)
						case r.URL.Path == "/api/v1/vms":
							fmt.Fprintf(w, `{"items":[{"id":%q,"name":"web"}],"total":1}`, liveID)
						case r.URL.Path == "/api/v1/disks":
							fmt.Fprintf(w, `{"items":[{"id":%q,"state":"available"}],"total":1}`, faultDisk)
						case r.URL.Path == "/api/v1/disks/"+faultDisk:
							reads++
							if again && reads == 1 {
								fmt.Fprintf(w, `{"id":%q,"state":"creating"}`, faultDisk)
							} else {
								fmt.Fprintf(w, `{%s"name":"other-card","size":10,"state":"deleted","vms":[]}`, idField)
							}
						default:
							return goneWorld(w, r)
						}
						return true
					}}
					args := map[string]any{"disk_id": faultDisk, "confirmed": confirmed}
					switch tool {
					case "disk_attach", "disk_detach":
						args["vm"] = "web"
					case "disk_resize":
						args["size_gb"] = 40
					case "backup_create":
						args["name"] = "copy"
					}
					m, raw, failed := callNamed(t, apiFakeRegistry(t, f), tool, args)
					wantReads := 1
					if again {
						wantReads++
					}
					if reads != wantReads || writes != 0 || !failed || m["reason"] != "API_ERROR" || m["status"] == "already_deleted" || strings.Contains(raw, "other-card") || strings.Contains(raw, goneID) {
						t.Errorf("reads=%d writes=%d answer=%s", reads, writes, raw)
					}
				})
			}
		}
	}
}

func TestDiskCreateRequiresUsableID(t *testing.T) {
	for _, id := range []string{"<nil>", "null", "   ", "00000000-0000-0000-0000-000000000000", "not-a-uuid"} {
		f := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method == "POST" {
				fmt.Fprintf(w, `{"id":%q,"state":"available"}`, id)
			} else {
				_, _ = io.WriteString(w, `{"items":[],"total":0}`)
			}
			return true
		}}
		m, raw, failed := callNamed(t, apiFakeRegistry(t, f), "disk_create", map[string]any{"name": "data", "size_gb": 10, "disk_type": "SSD", "zone": liveID, "confirmed": true})
		if !failed || m["reason"] != "API_ERROR" || m["status"] == "created" {
			t.Errorf("ID %q: %s", id, raw)
		}
	}
}

func TestDiskCardUUIDCaseAndProject(t *testing.T) {
	const id = "abcdefab-0000-4000-8000-000000000001"
	for _, tc := range []struct {
		name, cardID, project, reason string
		bound                         bool
	}{
		{"upper case", strings.ToUpper(id), raProject, "", false},
		{"mismatch", goneID, raProject, "API_ERROR", true},
		{"foreign", goneID, ownForeign, "NOT_FOUND", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &diskReadAPI{list: []string{id}, card: map[string]any{"id": tc.cardID, "project_id": tc.project, "name": "private-card"}}
			m, raw, failed := callNamed(t, a.registry(t, tc.bound), "disk_get", map[string]any{"disk_id": id})
			if tc.reason == "" {
				if failed || m["id"] != id {
					t.Fatal(raw)
				}
			} else if !failed || m["reason"] != tc.reason || strings.Contains(raw, "private-card") {
				t.Fatal(raw)
			}
		})
	}
}

func TestDiskCreateRejectsAnotherCardAfterWrite(t *testing.T) {
	for _, attach := range []bool{false, true} {
		created := false
		f := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
			switch {
			case r.URL.Path == "/api/v1/vms":
				fmt.Fprintf(w, `{"items":[{"id":%q,"name":"web","availability_zone":{"id":%q}}],"total":1}`, liveID, raAZ1)
			case r.Method == "POST" && r.URL.Path == "/api/v1/disks":
				var req provision.CreateDiskReq
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.AvailabilityZoneID != raAZ1 {
					t.Errorf("attach=%v: disk zone=%q, want %q (decode: %v)", attach, req.AvailabilityZoneID, raAZ1, err)
				}
				created = true
				fmt.Fprintf(w, `{"id":%q,"state":"creating"}`, faultDisk)
			case r.Method == "POST":
				fmt.Fprint(w, `{"state":"attaching"}`)
			case r.URL.Path == "/api/v1/disks" && !created:
				fmt.Fprint(w, `{"items":[],"total":0}`)
			case r.URL.Path == "/api/v1/disks":
				fmt.Fprintf(w, `{"items":[{"id":%q,"state":"available"}],"total":1}`, faultDisk)
			default:
				fmt.Fprintf(w, `{"id":%q,"state":"available","name":"wrong-card"}`, goneID)
			}
			return true
		}}
		args := map[string]any{"name": "data", "size_gb": 10, "disk_type": "SSD", "confirmed": true}
		if attach {
			args["attach_to"] = "web"
		} else {
			args["zone"] = raAZ1
		}
		m, raw, failed := callNamed(t, apiFakeRegistry(t, f), "disk_create", args)
		if !created || !failed || m["reason"] != "API_ERROR" || m["disk_id"] != faultDisk || m["next_tool"] != "disk_list" || strings.Contains(raw, "wrong-card") || strings.Contains(raw, goneID) {
			t.Errorf("attach=%v: %s", attach, raw)
		}
	}
}
