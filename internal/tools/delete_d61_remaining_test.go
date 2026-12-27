// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/projectscope"
)

// The primary read is the cluster for PG, the project list for an untyped
// public zone, and the resource card otherwise. Keep the children present
// even while the parent is disappearing.
type d61Delete struct {
	tool, read, child, field       string
	live, creating, deleting, gone string
	args                           map[string]any
}

func d61Deletes() []d61Delete {
	return []d61Delete{
		{"pg_db_delete", "/v1/clusters/" + liveID, "databases", "status", "READY", "DEPLOYING", "ERASING", "ERASED",
			map[string]any{"cluster_id": liveID, "name": liveName}},
		{"pg_user_delete", "/v1/clusters/" + liveID, "users", "status", "READY", "DEPLOYING", "ERASING", "ERASED",
			map[string]any{"cluster_id": liveID, "name": liveName}},
		{"secret_delete", "/v2/secret/" + liveName, "", "state", "ENABLED", "CREATING", "DELETING", "DESTROYED",
			map[string]any{"path": liveName}},
		{"cert_delete", "/v1/certificate/" + liveID, "", "state", "CERTIFICATE_STATE_ACTIVE", "CERTIFICATE_STATE_CREATING", "CERTIFICATE_STATE_DELETING", "CERTIFICATE_STATE_DELETED",
			map[string]any{"id": liveID}},
		{"ca_delete", "/v2/containers/" + liveName, "", "status", "RUNNING", "DEPLOYING", "deleting", "DELETED",
			map[string]any{"name": liveName, "wait": false}},
		{"image_delete", "/api/v1/images/" + liveID, "", "state", "created", "creating", "deleting", "deleted",
			map[string]any{"image_id": liveID}},
		{"dns_zone_delete", "/v1/publicZones", "", "state", "ACTIVE", "creating", "deleting", "deleted",
			map[string]any{"id": liveID, "wait": false}},
		{"dns_zone_delete", "/v1/publicZones/" + liveID, "", "state", "ACTIVE", "creating", "deleting", "deleted",
			map[string]any{"id": liveID, "type": "public", "wait": false}},
		{"dns_zone_delete", "/v1/privateZones/" + liveID, "", "status", "running", "creating", "deleting", "deleted",
			map[string]any{"id": liveID, "type": "private", "wait": false}},
		{"dns_record_delete", "/v1/publicRecordsSole/" + liveID, "", "state", "ACTIVE", "creating", "deleting", "deleted",
			map[string]any{"record_id": liveID, "type": "public", "wait": false}},
	}
}

type d61World struct {
	d61Delete
	card             map[string]any
	missing, noChild bool
	failPath         string
	failCode         int
	reads            int
	swap             func(map[string]any)
}

func (d d61Delete) world(state string) *d61World {
	card := map[string]any{"id": liveID, "name": liveName, d.field: state}
	if d.child != "" || d.tool == "image_delete" {
		card["project_id"] = dbaasProject
	} else {
		card["projectId"] = dbaasProject
	}
	switch d.tool {
	case "secret_delete":
		card["path"] = liveName
	case "dns_record_delete":
		card["publicZoneId"] = zoneMine
	}
	return &d61World{d61Delete: d, card: card}
}

func (d *d61World) serve(w http.ResponseWriter, r *http.Request) bool {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Retry-After", "0")
	path := r.URL.Path
	switch {
	case r.Method == http.MethodDelete:
		_, _ = io.WriteString(w, `{"id":"`+opNew+`","done":false}`)
	case path == d.failPath:
		w.WriteHeader(d.failCode)
		_, _ = io.WriteString(w, `{"message":"read failed"}`)
	case d.child != "" && path == d.read+"/"+d.child:
		children := []any{}
		if !d.noChild {
			children = append(children, map[string]any{"name": liveName})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{d.child: children})
	case path == "/v1/publicZones" || path == "/v1/privateZones":
		zones := []any{}
		if path == d.read {
			d.reads++
			if !d.missing {
				zones = append(zones, d.card)
			}
		} else if d.tool == "dns_record_delete" && path == "/v1/publicZones" {
			zones = append(zones, map[string]any{"id": zoneMine, "projectId": dbaasProject})
		} else if path+"/"+liveID == d.read && !d.missing {
			zones = append(zones, map[string]any{"id": liveID, "projectId": dbaasProject})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"zones": zones})
	case path == d.read && !d.missing:
		d.reads++
		card := maps.Clone(d.card)
		if d.swap != nil && d.reads > 1 {
			d.swap(card)
		}
		if d.tool == "secret_delete" {
			card = map[string]any{"secret": card}
		}
		_ = json.NewEncoder(w).Encode(card)
	case path == "/v1/vpcs":
		_, _ = io.WriteString(w, `{"vpcs":[]}`)
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"code":5,"message":"not found"}`)
	}
	return true
}

// Exercise both sides of the actual consent gate on the same registry.
// Only a live confirmed target may reach a write, and it must be a DELETE.
func (d *d61World) check(t *testing.T, bound bool, want, status string) {
	t.Helper()
	f := &apiFake{own: d.serve}
	reg := apiFakeRegistry(t, f)
	if bound {
		reg.SetProjectPolicy(projectscope.New([]string{dbaasProject}))
	}
	for _, confirmed := range []bool{false, true} {
		args := maps.Clone(d.args)
		args["confirmed"] = confirmed
		before := f.count()
		m, text, failed := callNamed(t, reg, d.tool, args)
		calls := f.calls[before:]
		writes := 0
		ok := false
		switch want {
		case "live", "warn":
			if !confirmed {
				ok = m["status"] == "confirmation_required" && (want != "warn" || strings.Contains(stringArg(m, "warning"), status))
				if force, set := args["force"]; set && m["force"] != force {
					t.Errorf("force missing from preview: %s", text)
				}
			} else {
				writes = 1
				expected := "deleted"
				if args["wait"] == false {
					expected = "deleting"
				}
				ok = !failed && m["status"] == expected && m["already_deleting"] == nil
			}
		case "deleting":
			ok = !failed && m["status"] == want && m["already_deleting"] == true
			for _, key := range []string{"resource_status", "target", "message"} {
				if !slices.Contains(marked(m), key) {
					t.Errorf("%s not marked: %s", key, text)
				}
			}
			if strings.HasPrefix(d.tool, "dns_") {
				next, _ := m["next_args"].(map[string]any)
				ok = ok && m["next_tool"] == strings.TrimSuffix(d.tool, "_delete")+"_get" && next["type"] == dnsVisibility(args) && next[decls[d.tool].Delete.arg] == liveID
			}
		case "already_deleted":
			ok = !failed && m["status"] == want && m["existed"] == false
		case "read error":
			ok = failed && m["status"] == "error" && (m["reason"] == "API_ERROR" || m["reason"] == "AUTH_EXPIRED")
		default:
			ok = failed && m["reason"] == want
			if want == "NOT_FOUND" && (m["resource_status"] != nil || strings.Contains(text, ownForeign)) {
				t.Errorf("leaked foreign card: %s", text)
			}
		}
		if status != "" && want != "warn" && (m["resource_status"] != status || !slices.Contains(marked(m), "resource_status")) {
			t.Errorf("want marked resource_status=%s: %s", status, text)
		}
		for _, call := range calls {
			if !strings.HasPrefix(call, "GET ") && !strings.HasPrefix(call, "DELETE ") {
				t.Errorf("unexpected request %s", call)
			}
			if d.child != "" && status != "" && strings.HasSuffix(call, "/"+d.child) {
				t.Errorf("read children in %s: %s", status, call)
			}
		}
		if !ok || len(calls) == 0 || contractWrites(calls) != writes {
			t.Fatalf("confirmed=%v: want %s and %d DELETE, got %v %s", confirmed, want, writes, calls, text)
		}
	}
}

func TestDeleteD61Remaining(t *testing.T) {
	stackHome(t)
	for _, d := range d61Deletes() {
		t.Run(d.tool+"/"+stringArg(d.args, "type"), func(t *testing.T) {
			d.world(d.live).check(t, false, "live", "")
			d.world(d.live).check(t, true, "live", "")
			switch {
			case d.child != "":
				d.world(d.creating).check(t, false, "USAGE", d.creating)
				w := d.world(d.live)
				w.noChild = true
				w.check(t, false, "already_deleted", "")
			case strings.HasPrefix(d.tool, "dns_"):
				d.world(d.creating).check(t, false, "live", "")
			default:
				d.world(d.creating).check(t, false, "warn", d.creating)
			}
			d.world(d.deleting).check(t, false, "deleting", d.deleting)
			d.world(d.gone).check(t, false, "already_deleted", d.gone)
			d.world(d.gone).check(t, true, "NOT_FOUND", "")
			missing := d.world(d.live)
			missing.missing = true
			if d.child != "" {
				missing.check(t, false, "NOT_FOUND", "")
			} else {
				missing.check(t, false, "already_deleted", "")
			}
			missing.check(t, true, "NOT_FOUND", "")
			for _, state := range []string{d.live, d.deleting} {
				foreign := d.world(state)
				if _, ok := foreign.card["project_id"]; ok {
					foreign.card["project_id"] = ownForeign
				} else {
					foreign.card["projectId"] = ownForeign
				}
				foreign.check(t, true, "NOT_FOUND", "")
			}
			for _, code := range []int{401, 500} {
				w := d.world(d.live)
				w.failCode, w.failPath = code, d.read
				w.check(t, false, "read error", "")
				if d.child != "" {
					w.failPath += "/" + d.child
					w.check(t, false, "read error", "")
				}
			}
		})
	}
}

func TestDeleteD61ServiceStates(t *testing.T) {
	stackHome(t)
	for _, d := range d61Deletes() {
		t.Run(d.tool, func(t *testing.T) {
			switch d.tool {
			case "secret_delete":
				d.world("DISABLED").check(t, false, "live", "")
				d.field = "status"
				d.world("DELETED").check(t, false, "already_deleted", "DELETED")
				d.world("DESTROYED").check(t, false, "already_deleted", "DESTROYED")
			case "cert_delete":
				d.args["force"] = true
				d.world("CERTIFICATE_STATE_EXPIRED").check(t, false, "live", "")
				d.world("CERTIFICATE_STATE_FAILED").check(t, false, "warn", "CERTIFICATE_STATE_FAILED")
				d.field = "status"
				d.world("DELETING").check(t, false, "deleting", "DELETING")
				d.world("deleted").check(t, false, "already_deleted", "deleted")
			case "ca_delete":
				d.world("CREATING").check(t, false, "warn", "CREATING")
				d.field = "state"
				for _, state := range []string{"DELETING", "erasing"} {
					d.world(state).check(t, false, "deleting", state)
				}
			case "dns_zone_delete":
				if d.args["type"] == "private" {
					w := d.world("running")
					w.card["linkedVpcIds"] = []string{resMine}
					w.check(t, false, "USAGE", "")
					w.card[d.field] = "deleting"
					w.check(t, false, "deleting", "deleting")
				}
			case "image_delete":
				d.field = "status"
				d.world("deleting").check(t, false, "deleting", "deleting")
				d.world("deleted").check(t, false, "already_deleted", "deleted")
				for _, tc := range []struct{ first, second, want string }{
					{"created", "created", "live"}, {"creating", "creating", "warn"},
					{"deleting", "DELETING", "deleting"}, {"deleted", "deleted", "already_deleted"},
					{"deleting", "created", "live"}, {"deleted", "", "live"},
				} {
					w := d.world("")
					w.card["availability_zones"] = []map[string]string{{"state": tc.first}, {"state": tc.second}}
					status := tc.first
					if tc.want == "live" {
						status = ""
					}
					w.check(t, false, tc.want, status)
				}
				for _, fields := range []map[string]any{{"public": true}, {"type": "public"}, {"type": "marketplace"}} {
					w := d.world(d.deleting)
					maps.Copy(w.card, fields)
					w.card["project_id"] = ownForeign
					w.check(t, true, "NOT_FOUND", "")
				}
			}
		})
	}
}

// An honest preview and another honest admission on confirmation must not
// authorize the planner's fresh card if its identity or owner has changed.
func TestDeleteD61FreshCard(t *testing.T) {
	stackHome(t)
	for _, d := range d61Deletes() {
		if d.read == "/v1/publicZones" {
			continue
		}
		t.Run(d.tool, func(t *testing.T) {
			w := d.world(d.live)
			f := &apiFake{own: w.serve}
			reg := apiFakeRegistry(t, f)
			reg.SetProjectPolicy(projectscope.New([]string{dbaasProject}))
			args := maps.Clone(d.args)
			if m, text, _ := callNamed(t, reg, d.tool, args); m["status"] != "confirmation_required" || contractWrites(f.calls) != 0 {
				t.Fatalf("preview: %v %s", f.calls, text)
			}
			changes := map[string]string{"projectId": ownForeign, "id": goneID}
			switch d.tool {
			case "secret_delete", "ca_delete":
				// The planner is the only project-scoped read.
				delete(changes, "id")
			case "image_delete":
				changes = map[string]string{"project_id": ownForeign, "id": goneID, "type": "marketplace"}
			case "pg_db_delete", "pg_user_delete":
				changes["project_id"] = ownForeign
			case "dns_record_delete":
				changes["publicZoneId"] = zoneForeign
			}
			args["confirmed"] = true
			for key, value := range changes {
				w.reads = 0
				w.swap = func(card map[string]any) { card[key] = value }
				if d.tool == "ca_delete" || d.tool == "secret_delete" || d.tool == "dns_zone_delete" {
					w.card[key] = value // admission reads no individual card
				}
				m, text, failed := callNamed(t, reg, d.tool, args)
				if !failed || m["reason"] != "NOT_FOUND" || contractWrites(f.calls) != 0 || strings.Contains(text, ownForeign) {
					t.Fatalf("changed %s: %v %s", key, f.calls, text)
				}
				if d.tool == "dns_zone_delete" {
					w.card = d.world(d.live).card
				}
			}
		})
	}
}

// S3 XML has no creating/deleting axis. Absence of a bucket needs
// NoSuchBucket, while an empty listing proves absence of an object key.
func TestDeleteD61StatelessS3(t *testing.T) {
	stackHome(t)
	for _, tool := range []string{"s3_bucket_delete", "s3_rm"} {
		t.Run(tool, func(t *testing.T) {
			if statelessS3Deletes[tool] == "" {
				t.Fatal("missing S3 protocol exception")
			}
			object := tool == "s3_rm"
			for _, tc := range []struct {
				name        string
				code        int
				xmlCode     string
				bound       bool
				bucket, key string
			}{
				{"live", 200, "", false, "live", "live"},
				{"empty", 200, "", false, "live", "already_deleted"},
				{"nonempty", 200, "", false, "USAGE", "live"},
				{"no-bucket", 404, "NoSuchBucket", false, "already_deleted", "NOT_FOUND"},
				{"unconfirmed-404", 404, "", false, "API_ERROR", ""},
				{"bound", 404, "NoSuchBucket", true, "NOT_FOUND", "NOT_FOUND"},
				{"bound-no-key", 200, "", true, "", "NOT_FOUND"},
				{"unauthorized", 401, "InvalidAccessKeyId", false, "error", "error"},
				{"forbidden", 403, "AccessDenied", false, "error", "error"},
				{"server-error", 500, "InternalError", false, "error", "error"},
			} {
				want := tc.bucket
				if object {
					want = tc.key
				}
				if want == "" {
					continue
				}
				t.Run(tc.name, func(t *testing.T) {
					f := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
						if r.Method == http.MethodDelete {
							if object {
								w.Header().Set("X-Amz-Delete-Marker", "true")
							}
							w.WriteHeader(http.StatusNoContent)
							return true
						}
						if tc.code != 200 {
							w.Header().Set("Content-Type", "application/xml")
							w.Header().Set("Retry-After", "0")
							w.WriteHeader(tc.code)
							if tc.xmlCode != "" {
								_, _ = io.WriteString(w, "<Error><Code>"+tc.xmlCode+"</Code><Message>read failed</Message></Error>")
							}
							return true
						}
						if tc.name == "nonempty" || tc.name == "live" && object {
							return liveWorld(w, r)
						}
						return goneWorld(w, r)
					}}
					reg := apiFakeS3Registry(t, f)
					if tc.bound {
						reg.SetProjectBound()
					}
					for _, confirmed := range []bool{false, true} {
						args := map[string]any{"bucket": liveName, "confirmed": confirmed}
						if object {
							args["key"] = liveName
						}
						before := f.count()
						m, text, failed := callNamed(t, reg, tool, args)
						calls := f.calls[before:]
						writes := 0
						ok := failed && m["reason"] == want
						switch want {
						case "live":
							ok = m["status"] == "confirmation_required"
							if confirmed {
								writes = 1
								ok = !failed && m["status"] == "deleted" && (!object || m["delete_marker"] == true)
							}
						case "already_deleted":
							ok = !failed && m["status"] == want && m["existed"] == false
						case "error":
							ok = failed && m["status"] == "error" && m["reason"] != "NOT_FOUND"
						}
						if !ok || len(calls) == 0 || contractWrites(calls) != writes || writes == 1 && !strings.HasPrefix(calls[len(calls)-1], "DELETE ") {
							t.Fatalf("confirmed=%v: want %s and %d DELETE, got %v %s", confirmed, want, writes, calls, text)
						}
					}
				})
			}
		})
	}
}
