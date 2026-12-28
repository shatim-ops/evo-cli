// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

// The key can read the card of any disk. The only ownership evidence
// before reading that card is the list scoped to the current project.
type diskReadAPI struct {
	card                   map[string]any
	list                   []string
	cardStatus, listStatus int
	requests               []string
}

func (a *diskReadAPI) RoundTrip(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	path := req.URL.Path
	call := req.Method + " " + path
	if path == "/api/v1/disks" {
		call += "?project_id=" + req.URL.Query().Get("project_id")
	}
	a.requests = append(a.requests, call)
	switch {
	case req.Method != http.MethodGet:
		rec.WriteHeader(http.StatusMethodNotAllowed)
	case path == "/api/v1/disks" && req.URL.Query().Get("project_id") == raProject:
		if a.listStatus != 0 {
			rec.WriteHeader(a.listStatus)
		}
		items := []map[string]string{}
		for _, id := range a.list {
			items = append(items, map[string]string{"id": id})
		}
		_ = json.NewEncoder(rec).Encode(map[string]any{"items": items, "total": len(items)})
	case strings.HasPrefix(path, "/api/v1/disks/"):
		if a.cardStatus != 0 {
			rec.WriteHeader(a.cardStatus)
		}
		_ = json.NewEncoder(rec).Encode(a.card)
	default:
		rec.WriteHeader(http.StatusNotFound)
	}
	return rec.Result(), nil
}

func (a *diskReadAPI) registry(t *testing.T, bound bool) *Registry {
	t.Helper()
	cloud := provision.NewCloudRuAdapter(&http.Client{Transport: a}, "")
	cloud.Backoff = 1
	r := raRegistry(t, a, cloud, nil)
	if bound {
		r.SetProjectBound()
	}
	return r
}

func TestDiskGetCard(t *testing.T) {
	vms := []any{
		map[string]any{"id": resMine, "name": "batch\nVM", "state": "stopped", "primary": false},
		map[string]any{"id": resOther, "name": "worker", "state": "running", "primary": true},
	}
	raw := map[string]any{
		"id": faultDisk, "name": "data", "state": "in_use", "size": float64(20), "bootable": false,
		"disk_type": map[string]any{"name": "SSD"}, "availability_zone": map[string]any{"name": "zone-a"},
		"encrypted": true, "readonly": false, "shared": true, "serial_id": "serial\nnumber", "vms": vms,
		"project": map[string]any{"id": ownForeign}, "description": "out-of-card",
	}
	a := &diskReadAPI{card: raw}
	r := a.registry(t, false)
	want := map[string]any{
		"id": faultDisk, "name": "data", "state": "in_use", "size_gb": float64(20), "bootable": false,
		"disk_type": "SSD", "zone": "zone-a", "encrypted": true, "readonly": false, "shared": true, "serial_id": "serial\nnumber", "vms": vms,
	}
	for i := 1; i <= 2; i++ {
		got, text, failed := callNamed(t, r, "disk_get", map[string]any{"disk_id": faultDisk})
		if len(a.requests) != i || a.requests[i-1] != "GET /api/v1/disks/"+faultDisk {
			t.Fatalf("read %d: unexpected request trace %v", i, a.requests)
		}
		marked, _ := got["_untrusted"].([]any)
		for _, field := range []string{"id", "name", "state", "disk_type", "zone", "serial_id", "vms"} {
			if !slices.Contains(marked, any(field)) {
				t.Errorf("missing marker for %s: %s", field, text)
			}
		}
		delete(got, "_untrusted")
		if failed || !reflect.DeepEqual(got, want) {
			t.Fatalf("card %d: %s", i, text)
		}
	}
}

// An omitted, null or wrongly typed value is unknown. A real false or
// empty attachment list is known, and strings returned in another type's
// place can never enter the explanation.
func TestDiskGetUnknownFields(t *testing.T) {
	fields := []string{"name", "state", "size_gb", "bootable", "disk_type", "zone", "encrypted", "readonly", "shared", "serial_id", "vms"}
	for _, kind := range []string{"missing", "available without vms", "Bare Metal without vms", "null", "wrong type", "false and empty", "partial attachment", "invalid attachment"} {
		t.Run(kind, func(t *testing.T) {
			raw := map[string]any{"id": faultDisk}
			want := maps.Clone(raw)
			missing := slices.Clone(fields)
			switch kind {
			case "available without vms":
				raw["state"], want["state"] = "available", "available"
				missing = slices.DeleteFunc(missing, func(k string) bool { return k == "state" })
			case "Bare Metal without vms":
				servers := []any{map[string]any{"id": "server-1", "name": "bm-1"}}
				raw["servers"], want["servers"] = servers, servers
			case "null":
				for _, key := range []string{"name", "state", "size", "bootable", "disk_type", "availability_zone", "encrypted", "readonly", "shared", "serial_id", "vms"} {
					raw[key] = nil
				}
			case "wrong type":
				for _, key := range []string{"name", "state", "serial_id"} {
					raw[key] = true
				}
				raw["disk_type"] = map[string]any{"name": true}
				raw["availability_zone"] = []any{"bad-payload"}
				for _, key := range []string{"size", "bootable", "encrypted", "readonly", "shared", "vms"} {
					raw[key] = "bad-payload"
				}
			case "false and empty":
				for _, k := range []string{"bootable", "encrypted", "readonly", "shared"} {
					raw[k] = false
					want[k] = false
				}
				raw["vms"], want["vms"] = []any{}, []any{}
				missing = []string{"name", "state", "size_gb", "disk_type", "zone", "serial_id"}
			case "partial attachment":
				raw["vms"] = []any{map[string]any{"id": resMine, "primary": "bad-payload", "state": false, "unread": "bad-payload"}}
				want["vms"] = []any{map[string]any{"id": resMine}}
				missing = append(missing[:len(missing)-1], "vms[0].name", "vms[0].primary", "vms[0].state")
			case "invalid attachment":
				raw["vms"] = []any{"bad-payload"}
			}
			a := &diskReadAPI{card: raw}
			got, text, failed := callNamed(t, a.registry(t, false), "disk_get", map[string]any{"disk_id": faultDisk})
			if failed || strings.Contains(text, "bad-payload") {
				t.Fatalf("bad card: %s", text)
			}
			unknowns, _ := got["not_checked"].([]any)
			var names []string
			for _, entry := range unknowns {
				check, _ := entry.(map[string]any)
				name, _ := check["check"].(string)
				why, _ := check["why"].(string)
				if name == "" || why == "" {
					t.Fatalf("incomplete explanation: %#v", entry)
				}
				names = append(names, name)
			}
			delete(got, "not_checked")
			delete(got, "_untrusted")
			slices.Sort(missing)
			slices.Sort(names)
			if !slices.Equal(names, missing) || !reflect.DeepEqual(got, want) {
				t.Fatalf("want fields %v, unknowns %v; got %s", want, missing, text)
			}
		})
	}
}

func TestDiskGetRequiresUUIDBeforeFactory(t *testing.T) {
	r := New(func(map[string]any) (*engine.Engine, error) {
		t.Fatal("invalid request reached the engine factory")
		return nil, nil
	})
	r.SetProjectBound()
	for _, args := range []map[string]any{nil, {"disk_id": nil}, {"disk_id": ""}, {"disk_id": "  "}, {"disk_id": "data"}, {"disk_id": faultDisk[:30]}, {"disk_id": faultDisk[:35] + "x"}, {"disk_id": faultDisk, "extra": true}} {
		m, text, failed := callNamed(t, r, "disk_get", args)
		if !failed || m["reason"] != clierrors.CodeUsage {
			t.Fatalf("args %v: %s", args, text)
		}
	}
}

func TestDiskGetProjectAdmission(t *testing.T) {
	const listCall = "GET /api/v1/disks?project_id=" + raProject
	for _, tc := range []struct {
		name       string
		id         string
		list       []string
		project    any
		listStatus int
		wantReason string
		wantCard   bool
	}{
		{"allowed", faultDisk, []string{faultDisk}, map[string]any{"id": raProject}, 0, "", true},
		{"no project field", faultDisk, []string{faultDisk}, nil, 0, "", true},
		{"different project on card", faultDisk, []string{faultDisk}, map[string]any{"id": ownForeign}, 0, clierrors.CodeNotFound, true},
		{"invalid project on card", faultDisk, []string{faultDisk}, map[string]any{"id": 47}, 0, clierrors.CodeNotFound, true},
		{"foreign", resForeign, nil, map[string]any{"id": ownForeign}, 0, clierrors.CodeNotFound, false},
		{"absent", resGone, nil, nil, 0, clierrors.CodeNotFound, false},
		{"unread list", faultDisk, []string{faultDisk}, nil, http.StatusForbidden, clierrors.CodeAuthFailed, false},
		{"missing list", faultDisk, []string{faultDisk}, nil, http.StatusNotFound, clierrors.CodeAPIError, false},
		{"unidentified list entry", faultDisk, []string{""}, nil, 0, clierrors.CodeAPIError, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &diskReadAPI{card: map[string]any{"id": tc.id, "project": tc.project, "name": "private-disk-name"}, list: tc.list, listStatus: tc.listStatus}
			m, text, failed := callNamed(t, a.registry(t, true), "disk_get", map[string]any{"disk_id": tc.id})
			want := []string{listCall}
			if tc.wantCard {
				want = append(want, "GET /api/v1/disks/"+tc.id)
			}
			if !slices.Equal(a.requests, want) {
				t.Fatalf("requests %v, want %v", a.requests, want)
			}
			if tc.wantReason == "" {
				if failed || m["id"] != tc.id {
					t.Fatalf("allowed disk: %s", text)
				}
			} else if !failed || m["reason"] != tc.wantReason || strings.Contains(text, ownForeign) || strings.Contains(text, "private-disk-name") {
				t.Fatalf("want refusal %s with no card fields: %s", tc.wantReason, text)
			}
		})
	}
}

func TestDiskGetRefusesUnreadOrMismatchedCard(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		cardID any
		reason string
	}{
		{"not found", 404, faultDisk, clierrors.CodeNotFound}, {"forbidden", 403, faultDisk, clierrors.CodeAuthFailed}, {"server error", 503, faultDisk, clierrors.CodeAPIError},
		{"wrong disk", 200, resForeign, clierrors.CodeAPIError}, {"missing disk ID", 200, nil, clierrors.CodeAPIError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &diskReadAPI{cardStatus: tc.status, card: map[string]any{"id": tc.cardID, "name": "wrong-card-name"}}
			m, text, failed := callNamed(t, a.registry(t, false), "disk_get", map[string]any{"disk_id": faultDisk})
			if !failed || m["reason"] != tc.reason || (tc.status == 200 && strings.Contains(text, "wrong-card-name")) {
				t.Fatalf("want %s without another disk's card: %s", tc.reason, text)
			}
		})
	}
}

func TestDiskGetWaitsForEveryProjectPage(t *testing.T) {
	for _, broken := range []bool{false, true} {
		var calls []string
		api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			w := httptest.NewRecorder()
			path := req.URL.Path
			offset := req.URL.Query().Get("offset")
			calls = append(calls, req.Method+" "+path+" "+offset)
			switch {
			case path == "/api/v1/disks" && req.URL.Query().Get("project_id") == raProject && offset == "":
				_ = json.NewEncoder(w).Encode(map[string]any{"items": []map[string]any{{"id": faultDisk}}, "total": 2})
			case path == "/api/v1/disks" && req.URL.Query().Get("project_id") == raProject && offset == "1":
				if broken {
					w.WriteHeader(http.StatusNotFound)
				} else {
					_ = json.NewEncoder(w).Encode(map[string]any{"items": []map[string]any{{"id": resOther}}, "total": 2})
				}
			case path == "/api/v1/disks/"+faultDisk:
				_ = json.NewEncoder(w).Encode(map[string]any{"id": faultDisk, "project": map[string]string{"id": raProject}})
			default:
				t.Errorf("unexpected request %s", req.URL)
				w.WriteHeader(http.StatusNotFound)
			}
			return w.Result(), nil
		})
		r := waitingRegistry(t, api)
		r.SetProjectBound()
		m, text, failed := callNamed(t, r, "disk_get", map[string]any{"disk_id": faultDisk})
		want := []string{"GET /api/v1/disks ", "GET /api/v1/disks 1"}
		if broken {
			if !failed || m["reason"] != clierrors.CodeAPIError {
				t.Errorf("broken page gave %s", text)
			}
		} else {
			want = append(want, "GET /api/v1/disks/"+faultDisk+" ")
			if failed || m["id"] != faultDisk {
				t.Errorf("complete list gave %s", text)
			}
		}
		if !slices.Equal(calls, want) {
			t.Fatalf("broken=%v: calls %v, want %v", broken, calls, want)
		}
	}
}

func TestDiskGetPinsAdmittedProject(t *testing.T) {
	a := &diskReadAPI{list: []string{faultDisk}, card: map[string]any{"id": faultDisk, "project": map[string]string{"id": raProject}}}
	r := a.registry(t, true)
	factory := r.newEngine
	var selected []string
	r.newEngine = func(overrides map[string]any) (*engine.Engine, error) {
		eng, err := factory(overrides)
		if err != nil {
			return nil, err
		}
		p := stringArg(overrides, "ProjectID")
		if p == "" {
			p = raProject
			if len(selected) > 0 {
				p = ownOther
			}
		}
		eng.Config.ProjectID = p
		selected = append(selected, p)
		return eng, nil
	}
	m, text, failed := callNamed(t, r, "disk_get", map[string]any{"disk_id": faultDisk})
	if failed || m["id"] != faultDisk || len(selected) == 0 || slices.ContainsFunc(selected, func(p string) bool { return p != raProject }) {
		t.Fatalf("the profile default changed after admission: projects %v, answer %s", selected, text)
	}
}
