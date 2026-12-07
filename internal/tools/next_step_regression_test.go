// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
)

// TestNextStep_GoingOnToolsClosed verifies the five tools closed out of
// noNextStep: ca_deploy, cert_issue_le, cert_renew, image_create, and
// vpc_route_delete. Each returns a machine next step (next_tool + next_args),
// never carries confirmed=true in next_args (R-85), and marks cloud-returned
// values in _untrusted.
func TestNextStep_GoingOnToolsClosed(t *testing.T) {
	t.Run("ca_deploy", func(t *testing.T) {
		r := budgetAPIRegistry(t, &faultAPI{})
		m, text, isErr := callNamed(t, r, "ca_deploy", map[string]any{
			"name": "web-app", "image": "nginx:1.27", "confirmed": true,
		})
		if isErr {
			t.Fatalf("ca_deploy returned error: %s", text)
		}
		assertNextStepAnswer(t, "ca_deploy", m, text, "deploying", "ca_get", "name", "web-app", false)
		if opID, _ := m["operation_id"].(string); opID == "" {
			t.Fatalf("ca_deploy missing operation_id: %s", text)
		}
	})

	t.Run("cert_issue_le", func(t *testing.T) {
		r := budgetAPIRegistry(t, &faultAPI{})
		m, text, isErr := callNamed(t, r, "cert_issue_le", map[string]any{
			"name": "site-cert", "dns_names": []any{"site.example.com"}, "confirmed": true,
		})
		if isErr {
			t.Fatalf("cert_issue_le returned error: %s", text)
		}
		assertNextStepAnswer(t, "cert_issue_le", m, text, "issuing", "cert_operation", "operation_id", "", true)
	})

	t.Run("cert_renew", func(t *testing.T) {
		faultToolsIsolate(t)
		const opID = "00000000-0000-4000-8000-0000000000c1"
		r := apiFakeRegistry(t, &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
			if req.Method == http.MethodPost && req.URL.Path == "/v1/certificate/"+resMine+":renew" {
				fmt.Fprintf(w, `{"id":%q,"done":false}`, opID)
				return true
			}
			return false
		}})
		m, text, isErr := callNamed(t, r, "cert_renew", map[string]any{
			"certificate_id": resMine, "confirmed": true,
		})
		if isErr {
			t.Fatalf("cert_renew returned error: %s", text)
		}
		assertNextStepAnswer(t, "cert_renew", m, text, "renewing", "cert_operation", "operation_id", opID, true)
	})

	t.Run("cert_renew_no_operation_id_fallback", func(t *testing.T) {
		faultToolsIsolate(t)
		r := apiFakeRegistry(t, &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
			if req.Method == http.MethodPost && req.URL.Path == "/v1/certificate/"+resMine+":renew" {
				io.WriteString(w, `{"done":false}`)
				return true
			}
			return false
		}})
		m, text, isErr := callNamed(t, r, "cert_renew", map[string]any{
			"certificate_id": resMine, "confirmed": true,
		})
		if isErr {
			t.Fatalf("cert_renew returned error: %s", text)
		}
		assertNextStepAnswer(t, "cert_renew", m, text, "renewing", "cert_get", "id", resMine, false)
	})

	t.Run("image_create", func(t *testing.T) {
		r := budgetAPIRegistry(t, &faultAPI{})
		m, text, isErr := callNamed(t, r, "image_create", map[string]any{
			"name": "app-img", "disk_id": faultDisk, "zone": "ru.AZ-1", "confirmed": true,
		})
		if isErr {
			t.Fatalf("image_create returned error: %s", text)
		}
		assertNextStepAnswer(t, "image_create", m, text, "building", "image_get", "image_id", "", true)
	})

	t.Run("vpc_route_delete", func(t *testing.T) {
		faultToolsIsolate(t)
		const opID = "00000000-0000-4000-8000-0000000000d1"
		routeList := "/v1/vpcs/" + faultVPC + "/routes/static"
		r := apiFakeRegistry(t, &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
			switch {
			case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/"+faultVPC:
				fmt.Fprintf(w, `{"id":%q,"projectId":%q}`, faultVPC, dbaasProject)
			case req.Method == http.MethodGet && req.URL.Path == routeList:
				fmt.Fprintf(w, `{"routes":[{"id":%q,"subnet":"198.51.100.0/24"}]}`, resMine)
			case req.Method == http.MethodDelete && req.URL.Path == routeList+"/"+resMine:
				fmt.Fprintf(w, `{"id":%q,"done":false,"resourceId":%q}`, opID, resMine)
			default:
				return false
			}
			return true
		}})
		m, text, isErr := callNamed(t, r, "vpc_route_delete", map[string]any{
			"vpc_id": faultVPC, "route_id": resMine, "confirmed": true,
		})
		if isErr {
			t.Fatalf("vpc_route_delete returned error: %s", text)
		}
		assertNextStepAnswer(t, "vpc_route_delete", m, text, "deleting", "vpc_operation", "operation_id", opID, true)
	})

	t.Run("vpc_route_delete_no_operation_id_fallback", func(t *testing.T) {
		faultToolsIsolate(t)
		routeList := "/v1/vpcs/" + faultVPC + "/routes/static"
		r := apiFakeRegistry(t, &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
			switch {
			case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/"+faultVPC:
				fmt.Fprintf(w, `{"id":%q,"projectId":%q}`, faultVPC, dbaasProject)
			case req.Method == http.MethodGet && req.URL.Path == routeList:
				fmt.Fprintf(w, `{"routes":[{"id":%q,"subnet":"198.51.100.0/24"}]}`, resMine)
			case req.Method == http.MethodDelete && req.URL.Path == routeList+"/"+resMine:
				io.WriteString(w, `{"done":false}`)
			default:
				return false
			}
			return true
		}})
		m, text, isErr := callNamed(t, r, "vpc_route_delete", map[string]any{
			"vpc_id": faultVPC, "route_id": resMine, "confirmed": true,
		})
		if isErr {
			t.Fatalf("vpc_route_delete returned error: %s", text)
		}
		assertNextStepAnswer(t, "vpc_route_delete", m, text, "deleting", "vpc_routes", "vpc_id", faultVPC, true)
	})
}

func assertNextStepAnswer(t *testing.T, tool string, m map[string]any, text, wantStatus, wantNextTool, wantArgKey, wantArgVal string, wantUntrusted bool) {
	t.Helper()
	if got := m["status"]; got != wantStatus {
		t.Fatalf("%s status = %v, want %q\n%s", tool, got, wantStatus, text)
	}
	if got := m["next_tool"]; got != wantNextTool {
		t.Fatalf("%s next_tool = %v, want %q\n%s", tool, got, wantNextTool, text)
	}
	nextArgs, ok := m["next_args"].(map[string]any)
	if !ok || len(nextArgs) == 0 {
		t.Fatalf("%s missing next_args\n%s", tool, text)
	}
	if _, hasConfirmed := nextArgs["confirmed"]; hasConfirmed {
		t.Errorf("%s next_args must never carry confirmed (R-85): %v", tool, nextArgs)
	}
	gotVal, _ := nextArgs[wantArgKey].(string)
	if gotVal == "" {
		t.Errorf("%s next_args[%q] is empty: %v", tool, wantArgKey, nextArgs)
	}
	if wantArgVal != "" && gotVal != wantArgVal {
		t.Errorf("%s next_args[%q] = %q, want %q", tool, wantArgKey, gotVal, wantArgVal)
	}
	if wantUntrusted {
		untrusted := stringList(m["_untrusted"])
		if !slices.Contains(untrusted, "next_args") {
			t.Errorf("%s _untrusted %v must contain \"next_args\"", tool, untrusted)
		}
	}
}

// TestNextStep_LostCreateEmptyPostIncludesNextStep covers the recovery path
// (namecheck.go lostCreate) when POST returns {} without an id, then the list
// shows the resource: the recovered answer (isErr=false, status="creating")
// must include a machine next step (next_tool + next_args without confirmed)
// and mark cloud-returned fields in _untrusted.
func TestNextStep_LostCreateEmptyPostIncludesNextStep(t *testing.T) {
	t.Run("ca_deploy", func(t *testing.T) {
		faultToolsIsolate(t)
		posted := false
		r := apiFakeRegistry(t, &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
			switch {
			case req.Method == http.MethodPost && req.URL.Path == "/v2/containers":
				posted = true
				io.WriteString(w, `{}`)
			case req.Method == http.MethodGet && req.URL.Path == "/v2/containers":
				if posted {
					io.WriteString(w, `{"data":[{"id":"ca-1","name":"web-app","status":"DEPLOYING"}]}`)
				} else {
					io.WriteString(w, `{"data":[]}`)
				}
			default:
				return false
			}
			return true
		}})
		m, text, isErr := callNamed(t, r, "ca_deploy", map[string]any{
			"name": "web-app", "image": "nginx:1.27", "confirmed": true,
		})
		if isErr {
			t.Fatalf("ca_deploy lostCreate returned error: %s", text)
		}
		assertNextStepAnswer(t, "ca_deploy", m, text, "creating", "ca_get", "name", "web-app", false)
		if !slices.Contains(stringList(m["_untrusted"]), "resource_status") {
			t.Errorf("ca_deploy _untrusted missing resource_status: %s", text)
		}
	})

	t.Run("cert_issue_le", func(t *testing.T) {
		faultToolsIsolate(t)
		const certID = "00000000-0000-4000-8000-000000000c01"
		posted := false
		r := apiFakeRegistry(t, &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
			switch {
			case req.Method == http.MethodPost && req.URL.Path == "/v1/certificate:issue_lenc_cert":
				posted = true
				io.WriteString(w, `{}`)
			case req.Method == http.MethodGet && req.URL.Path == "/v1/certificate":
				if posted {
					fmt.Fprintf(w, `{"certificates":[{"id":%q,"name":"site-cert","status":"PENDING"}]}`, certID)
				} else {
					io.WriteString(w, `{"certificates":[]}`)
				}
			default:
				return false
			}
			return true
		}})
		m, text, isErr := callNamed(t, r, "cert_issue_le", map[string]any{
			"name": "site-cert", "dns_names": []any{"site.example.com"}, "confirmed": true,
		})
		if isErr {
			t.Fatalf("cert_issue_le lostCreate returned error: %s", text)
		}
		assertNextStepAnswer(t, "cert_issue_le", m, text, "creating", "cert_get", "id", certID, true)
		if !slices.Contains(stringList(m["_untrusted"]), "resource_status") {
			t.Errorf("cert_issue_le _untrusted missing resource_status: %s", text)
		}
	})

	t.Run("image_create", func(t *testing.T) {
		faultToolsIsolate(t)
		const imgID = "00000000-0000-4000-8000-000000000e01"
		posted := false
		r := apiFakeRegistry(t, &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
			switch {
			case req.Method == http.MethodPost && req.URL.Path == "/api/v1/images":
				posted = true
				io.WriteString(w, `{}`)
			case req.Method == http.MethodGet && req.URL.Path == "/api/v1/images":
				if posted {
					fmt.Fprintf(w, `{"items":[{"id":%q,"name":"app-img","type":"private","status":"building"}],"total":1}`, imgID)
				} else {
					io.WriteString(w, `{"items":[],"total":0}`)
				}
			case req.Method == http.MethodGet && req.URL.Path == "/api/v1/availability-zones":
				io.WriteString(w, `{"items":[{"id":"00000000-0000-4000-8000-0000000000a1","name":"ru.AZ-1"}]}`)
			default:
				return false
			}
			return true
		}})
		m, text, isErr := callNamed(t, r, "image_create", map[string]any{
			"name": "app-img", "disk_id": faultDisk, "zone": "ru.AZ-1", "confirmed": true,
		})
		if isErr {
			t.Fatalf("image_create lostCreate returned error: %s", text)
		}
		assertNextStepAnswer(t, "image_create", m, text, "creating", "image_get", "image_id", imgID, true)
		if !slices.Contains(stringList(m["_untrusted"]), "resource_status") {
			t.Errorf("image_create _untrusted missing resource_status: %s", text)
		}
	})
}

// TestNextStep_ImageCreateBlankIDDoesNotEmitBrokenImageGet verifies that a
// whitespace-only id returned by POST /api/v1/images is treated as a missing
// id (lostCreate -> image_list recovery/warning) rather than returning
// status="building" with image_get(image_id="   ").
func TestNextStep_ImageCreateBlankIDDoesNotEmitBrokenImageGet(t *testing.T) {
	t.Run("not_in_list_falls_back_to_image_list_warning", func(t *testing.T) {
		faultToolsIsolate(t)
		r := apiFakeRegistry(t, &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
			switch {
			case req.Method == http.MethodPost && req.URL.Path == "/api/v1/images":
				io.WriteString(w, `{"id":"   ","name":"app-img","status":"building"}`)
			case req.Method == http.MethodGet && req.URL.Path == "/api/v1/images":
				io.WriteString(w, `{"items":[],"total":0}`)
			case req.Method == http.MethodGet && req.URL.Path == "/api/v1/availability-zones":
				io.WriteString(w, `{"items":[{"id":"00000000-0000-4000-8000-0000000000a1","name":"ru.AZ-1"}]}`)
			default:
				return false
			}
			return true
		}})
		m, text, isErr := callNamed(t, r, "image_create", map[string]any{
			"name": "app-img", "disk_id": faultDisk, "zone": "ru.AZ-1", "confirmed": true,
		})
		if !isErr {
			t.Fatalf("expected error warning when POST returned whitespace id and list is empty, got: %s", text)
		}
		if m["status"] == "building" || m["next_tool"] == "image_get" {
			t.Fatalf("whitespace id produced broken building/image_get answer: %s", text)
		}
		if warn, _ := m["warning"].(string); !strings.Contains(warn, "image_list") {
			t.Errorf("warning should point to image_list, got: %s", text)
		}
	})

	t.Run("recovered_from_list_returns_valid_image_get", func(t *testing.T) {
		faultToolsIsolate(t)
		const realID = "00000000-0000-4000-8000-000000000e02"
		posted := false
		r := apiFakeRegistry(t, &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
			switch {
			case req.Method == http.MethodPost && req.URL.Path == "/api/v1/images":
				posted = true
				io.WriteString(w, `{"id":"   ","name":"app-img","status":"building"}`)
			case req.Method == http.MethodGet && req.URL.Path == "/api/v1/images":
				if posted {
					fmt.Fprintf(w, `{"items":[{"id":%q,"name":"app-img","type":"private","status":"building"}],"total":1}`, realID)
				} else {
					io.WriteString(w, `{"items":[],"total":0}`)
				}
			case req.Method == http.MethodGet && req.URL.Path == "/api/v1/availability-zones":
				io.WriteString(w, `{"items":[{"id":"00000000-0000-4000-8000-0000000000a1","name":"ru.AZ-1"}]}`)
			default:
				return false
			}
			return true
		}})
		m, text, isErr := callNamed(t, r, "image_create", map[string]any{
			"name": "app-img", "disk_id": faultDisk, "zone": "ru.AZ-1", "confirmed": true,
		})
		if isErr {
			t.Fatalf("expected recovered creating answer, got error: %s", text)
		}
		assertNextStepAnswer(t, "image_create", m, text, "creating", "image_get", "image_id", realID, true)
	})
}

type imageRepeatAPI struct {
	mu      sync.Mutex
	posts   int
	gets    int
	listed  bool
	imageID string
}

func (a *imageRepeatAPI) RoundTrip(r *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	rec.Header().Set("Content-Type", "application/json")
	a.mu.Lock()
	defer a.mu.Unlock()
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/availability-zones":
		io.WriteString(rec, `{"items":[{"id":"00000000-0000-4000-8000-0000000000a1","name":"ru.AZ-1"}]}`)
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/images":
		a.posts++
		fmt.Fprintf(rec, `{"id":%q,"name":"app-img","type":"private","status":"building"}`, a.imageID)
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/images/"+a.imageID:
		a.gets++
		fmt.Fprintf(rec, `{"id":%q,"name":"app-img","type":"private","status":"building","availability_zones":[{"availability_zone_id":"00000000-0000-4000-8000-0000000000a1","availability_zone_name":"ru.AZ-1","state":"creating"}]}`, a.imageID)
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/images":
		if a.listed {
			fmt.Fprintf(rec, `{"items":[{"id":%q,"name":"app-img","type":"private","status":"building"}],"total":1}`, a.imageID)
		} else {
			io.WriteString(rec, `{"items":[],"total":0}`)
		}
	default:
		http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
	}
	return rec.Result(), nil
}

// TestImageCreate_RepeatReadsImageGetWithoutContradiction verifies that
// repeating image_create while the new image is not yet visible in image_list
// runs image_get cleanly, sends no second POST, and never emits the
// "does not read this resource" contradiction.
func TestImageCreate_RepeatReadsImageGetWithoutContradiction(t *testing.T) {
	const imgID = "00000000-0000-4000-8000-000000000e99"
	api := &imageRepeatAPI{imageID: imgID}
	r := waitingRegistry(t, api)
	args := map[string]any{
		"name": "app-img", "disk_id": faultDisk, "zone": "ru.AZ-1", "confirmed": true,
	}

	m, text, isErr := callNamed(t, r, "image_create", args)
	if isErr {
		t.Fatalf("first image_create failed: %s", text)
	}
	assertNextStepAnswer(t, "image_create", m, text, "building", "image_get", "image_id", imgID, true)
	if api.posts != 1 {
		t.Fatalf("first call sent %d POSTs, want 1", api.posts)
	}

	for _, confirmed := range []bool{true, false} {
		args["confirmed"] = confirmed
		beforeGets := api.gets
		m, text, isErr = callNamed(t, r, "image_create", args)
		if isErr {
			t.Fatalf("repeat confirmed=%v returned error: %s", confirmed, text)
		}
		if api.posts != 1 {
			t.Fatalf("repeat confirmed=%v sent a second POST (%d total)", confirmed, api.posts)
		}
		if api.gets <= beforeGets {
			t.Errorf("repeat confirmed=%v did not run image_get: %s", confirmed, text)
		}
		if msg, _ := m["message"].(string); strings.Contains(msg, "does not read this resource") || strings.Contains(msg, "не читает этот ресурс") {
			t.Errorf("repeat confirmed=%v contradicted its own next_tool: %s", confirmed, text)
		}
		if rep, _ := m["repeat_of"].(map[string]any); rep["id"] != imgID {
			t.Errorf("repeat confirmed=%v missing repeat_of.id=%s: %s", confirmed, imgID, text)
		}
		assertNextStepAnswer(t, "image_create", m, text, "waiting", "image_get", "image_id", imgID, true)
	}

	// Once image_list shows the image, the repeat retires the made/ file and
	// refuses the duplicate by name without sending a second POST.
	api.mu.Lock()
	api.listed = true
	api.mu.Unlock()
	args["confirmed"] = true
	m, text, isErr = callNamed(t, r, "image_create", args)
	if !isErr || api.posts != 1 || m["existing_id"] != imgID {
		t.Errorf("once listed: isErr=%v posts=%d existing_id=%v\n%s", isErr, api.posts, m["existing_id"], text)
	}
	if n := madeFiles(t, r); n != 0 {
		t.Errorf("made/ file stayed after image appeared in image_list: %d", n)
	}
}
