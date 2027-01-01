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
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/provision"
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
		assertNextStepAnswer(t, r, "ca_deploy", m, text, "deploying", "ca_get", "name", "web-app", false)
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
		assertNextStepAnswer(t, r, "cert_issue_le", m, text, "issuing", "cert_operation", "operation_id", "", true)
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
		assertNextStepAnswer(t, r, "cert_renew", m, text, "renewing", "cert_operation", "operation_id", opID, true)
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
		assertNextStepAnswer(t, r, "cert_renew", m, text, "renewing", "cert_get", "id", resMine, false)
	})

	t.Run("image_create", func(t *testing.T) {
		r := budgetAPIRegistry(t, &faultAPI{})
		m, text, isErr := callNamed(t, r, "image_create", map[string]any{
			"name": "app-img", "disk_id": faultDisk, "zone": "ru.AZ-1", "confirmed": true,
		})
		if isErr {
			t.Fatalf("image_create returned error: %s", text)
		}
		assertNextStepAnswer(t, r, "image_create", m, text, "building", "image_get", "image_id", "", true)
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
		assertNextStepAnswer(t, r, "vpc_route_delete", m, text, "deleting", "vpc_operation", "operation_id", opID, true)
	})

	t.Run("vpc_route_delete_no_operation_id_unknown", func(t *testing.T) {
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
		if !isErr || m["reason"] != "API_ERROR" || !answerOutcomeUnknown(text) || m["operation_id"] != nil {
			t.Fatalf("unconfirmed deletion reported as accepted: %s", text)
		}
		assertNextStepAnswer(t, r, "vpc_route_delete", m, text, "error", "vpc_routes", "vpc_id", faultVPC, true)
	})
}

func assertNextStepAnswer(t *testing.T, r *Registry, tool string, m map[string]any, text, wantStatus, wantNextTool, wantArgKey, wantArgVal string, wantUntrusted bool) {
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
	if r == nil {
		t.Fatalf("%s assertNextStepAnswer requires a non-nil registry", tool)
	}
	target, found := r.Lookup(wantNextTool)
	if !found {
		t.Fatalf("%s next_tool %q not found in registry", tool, wantNextTool)
	}
	if target.Mutating {
		t.Errorf("%s next_tool %q must not be mutating", tool, wantNextTool)
	}
	if err := CheckArgs(target, maps.Clone(nextArgs)); err != nil {
		t.Errorf("%s next_args %v failed CheckArgs(%s): %v\n%s", tool, nextArgs, wantNextTool, err, text)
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
		posts, gets := 0, 0
		listed := false
		r := apiFakeRegistry(t, &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
			switch {
			case req.Method == http.MethodPost && req.URL.Path == "/v2/containers":
				posts++
				listed = true
				io.WriteString(w, `{}`)
			case req.Method == http.MethodGet && req.URL.Path == "/v2/containers":
				if listed {
					io.WriteString(w, `{"data":[{"id":"ca-1","name":"web-app","status":"DEPLOYING"}]}`)
				} else {
					io.WriteString(w, `{"data":[]}`)
				}
			case req.Method == http.MethodGet && req.URL.Path == "/v2/containers/web-app":
				gets++
				http.Error(w, `{"message":"not found"}`, http.StatusNotFound)
			default:
				return false
			}
			return true
		}})
		args := map[string]any{
			"name": "web-app", "image": "nginx:1.27", "confirmed": true,
		}
		m, text, isErr := callNamed(t, r, "ca_deploy", args)
		if isErr {
			t.Fatalf("ca_deploy lostCreate returned error: %s", text)
		}
		assertNextStepAnswer(t, r, "ca_deploy", m, text, "creating", "ca_get", "name", "web-app", false)
		if m["id"] != "ca-1" || !slices.Contains(stringList(m["_untrusted"]), "id") {
			t.Errorf("ca_deploy missing marked app id: %s", text)
		}
		if !slices.Contains(stringList(m["_untrusted"]), "resource_status") {
			t.Errorf("ca_deploy _untrusted missing resource_status: %s", text)
		}
		if posts != 1 || madeFiles(t, r) != 1 {
			t.Fatalf("ca_deploy after lostCreate: posts=%d madeFiles=%d, want 1 and 1", posts, madeFiles(t, r))
		}

		// Immediate confirmed repeat while ca_list is empty MUST NOT send a second POST.
		listed = false
		for _, confirmed := range []bool{true, false} {
			args["confirmed"] = confirmed
			m, text, isErr = callNamed(t, r, "ca_deploy", args)
			if isErr {
				t.Fatalf("ca_deploy repeat confirmed=%v returned error: %s", confirmed, text)
			}
			if posts != 1 {
				t.Fatalf("ca_deploy repeat confirmed=%v sent a second POST (%d total)\n%s", confirmed, posts, text)
			}
			if gets != 0 {
				t.Fatalf("ca_deploy repeat confirmed=%v called ca_get (%d times), want 0", confirmed, gets)
			}
			if msg, _ := m["message"].(string); strings.Contains(msg, "does not read this resource") || strings.Contains(msg, "не читает этот ресурс") {
				t.Errorf("ca_deploy repeat confirmed=%v contradicted its own next_tool: %s", confirmed, text)
			}
			if m["status"] != "waiting" {
				t.Errorf("ca_deploy repeat confirmed=%v status = %v, want waiting\n%s", confirmed, m["status"], text)
			}
			if m["next_tool"] != "ca_list" {
				t.Errorf("ca_deploy repeat confirmed=%v next_tool = %v, want ca_list\n%s", confirmed, m["next_tool"], text)
			}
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
		assertNextStepAnswer(t, r, "cert_issue_le", m, text, "creating", "cert_get", "id", certID, true)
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
		assertNextStepAnswer(t, r, "image_create", m, text, "creating", "image_get", "image_id", imgID, true)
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
		assertNextStepAnswer(t, r, "image_create", m, text, "creating", "image_get", "image_id", realID, true)
	})
}

type imageRepeatAPI struct {
	mu      sync.Mutex
	posts   int
	gets    int
	listed  bool
	getBody string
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
		if a.getBody != "" {
			io.WriteString(rec, a.getBody)
		} else {
			http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
		}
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

// TestImageCreate_RepeatUsesImageListAndNeverRunsImageGet verifies that
// repeating image_create while image_list is still empty (even if image_get
// would return 404) sends strictly 1 POST, keeps the made/ receipt, returns
// status="waiting" with next_tool="image_list", and never executes image_get
// (including full=true from a planted made/ file).
func TestImageCreate_RepeatUsesImageListAndNeverRunsImageGet(t *testing.T) {
	const imgID = "00000000-0000-4000-8000-000000000e99"

	t.Run("repeat_polls_image_list_when_unlisted_and_image_get_404", func(t *testing.T) {
		api := &imageRepeatAPI{imageID: imgID}
		r := waitingRegistry(t, api)
		args := map[string]any{
			"name": "app-img", "disk_id": faultDisk, "zone": "ru.AZ-1", "confirmed": true,
		}

		m, text, isErr := callNamed(t, r, "image_create", args)
		if isErr {
			t.Fatalf("first image_create failed: %s", text)
		}
		assertNextStepAnswer(t, r, "image_create", m, text, "building", "image_get", "image_id", imgID, true)
		if api.posts != 1 {
			t.Fatalf("first call sent %d POSTs, want 1", api.posts)
		}
		if n := madeFiles(t, r); n != 1 {
			t.Fatalf("expected 1 made/ file after first call, got %d", n)
		}

		for _, confirmed := range []bool{true, false} {
			args["confirmed"] = confirmed
			m, text, isErr = callNamed(t, r, "image_create", args)
			if isErr {
				t.Fatalf("repeat confirmed=%v returned error: %s", confirmed, text)
			}
			if api.posts != 1 {
				t.Fatalf("repeat confirmed=%v sent a second POST (%d total)", confirmed, api.posts)
			}
			if api.gets != 0 {
				t.Fatalf("repeat confirmed=%v called image_get (%d times), want 0", confirmed, api.gets)
			}
			if n := madeFiles(t, r); n != 1 {
				t.Fatalf("repeat confirmed=%v removed made/ file (%d left), want 1", confirmed, n)
			}
			if msg, _ := m["message"].(string); strings.Contains(msg, "does not read this resource") || strings.Contains(msg, "не читает этот ресурс") {
				t.Errorf("repeat confirmed=%v contradicted its own next_tool: %s", confirmed, text)
			}
			if rep, _ := m["repeat_of"].(map[string]any); rep["id"] != imgID {
				t.Errorf("repeat confirmed=%v missing repeat_of.id=%s: %s", confirmed, imgID, text)
			}
			if m["status"] != "waiting" {
				t.Errorf("repeat confirmed=%v status = %v, want waiting\n%s", confirmed, m["status"], text)
			}
			if m["next_tool"] != "image_list" {
				t.Errorf("repeat confirmed=%v next_tool = %v, want image_list\n%s", confirmed, m["next_tool"], text)
			}
		}

		// Once image_list shows the image, the repeat answers directly from the
		// first list read and keeps the receipt so a stale second list read
		// cannot allow another POST.
		api.mu.Lock()
		api.listed = true
		api.mu.Unlock()
		args["confirmed"] = true
		m, text, isErr = callNamed(t, r, "image_create", args)
		if !isErr || api.posts != 1 || m["existing_id"] != imgID {
			t.Errorf("once listed: isErr=%v posts=%d existing_id=%v\n%s", isErr, api.posts, m["existing_id"], text)
		}
		if n := madeFiles(t, r); n != 1 {
			t.Errorf("made/ file should stay while listed: %d", n)
		}
	})

	t.Run("planted_made_file_with_image_get_full_is_not_run", func(t *testing.T) {
		api := &imageRepeatAPI{
			imageID: imgID,
			getBody: fmt.Sprintf(`{"id":%q,"name":"app-img","type":"private","status":"building","user_data_template":"top-secret-template","metadata":{"secret":"hidden"}}`, imgID),
		}
		r := waitingRegistry(t, api)
		args := map[string]any{
			"name": "app-img", "disk_id": faultDisk, "zone": "ru.AZ-1", "confirmed": true,
		}
		resource, target, err := r.resourceOf(context.Background(), "image_create", args)
		if err != nil {
			t.Fatal(err)
		}
		eng, err := r.engineOfCall(args)
		if err != nil {
			t.Fatal(err)
		}
		project := projectOfCall(eng, intent.Intent{Tool: "image_create", Name: resource, Target: target}, args)
		rec := madeCall{
			Tool:      "image_create",
			Name:      resource,
			Target:    target,
			ProjectID: project,
			Key:       eng.Maker(),
			ID:        imgID,
			Next:      "image_get",
			NextArgs:  map[string]any{"image_id": imgID, "full": true},
			StartedAt: clock.Now().UTC(),
		}
		root, _ := r.stateDir()
		dir := MadeDir(root)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		body, _ := json.Marshal(rec)
		file := filepath.Join(dir, madeKey("image_create", r.canonArgs("image_create", args), resource, target))
		if err := os.WriteFile(file, body, 0o600); err != nil {
			t.Fatal(err)
		}

		m, text, isErr := callNamed(t, r, "image_create", args)
		if isErr {
			t.Fatalf("repeat with planted image_get failed: %s", text)
		}
		if api.posts != 0 || api.gets != 0 {
			t.Fatalf("planted image_get(full=true) ran HTTP requests: posts=%d gets=%d\n%s", api.posts, api.gets, text)
		}
		if m["status"] != "waiting" {
			t.Errorf("status = %v, want waiting\n%s", m["status"], text)
		}
		if strings.Contains(text, "top-secret-template") || strings.Contains(text, "user_data_template") {
			t.Errorf("planted image_get(full=true) leaked template data: %s", text)
		}
	})
}

type certRepeatAPI struct {
	mu     sync.Mutex
	posts  int
	gets   int
	listed bool
	certID string
}

func (a *certRepeatAPI) RoundTrip(r *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	rec.Header().Set("Content-Type", "application/json")
	a.mu.Lock()
	defer a.mu.Unlock()
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/v1/certificate:issue_lenc_cert":
		a.posts++
		a.listed = true
		io.WriteString(rec, `{}`)
	case r.Method == http.MethodGet && r.URL.Path == "/v1/certificate":
		if a.listed {
			fmt.Fprintf(rec, `{"certificates":[{"id":%q,"name":"site-cert","status":"PENDING"}]}`, a.certID)
		} else {
			io.WriteString(rec, `{"certificates":[]}`)
		}
	case r.Method == http.MethodGet && r.URL.Path == "/v1/certificate/"+a.certID:
		a.gets++
		http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
	default:
		http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
	}
	return rec.Result(), nil
}

// TestCertIssueLE_LostCreateRepeatUsesCertListWithoutContradiction verifies
// that when cert_issue_le recovers via lostCreate after {} (returning
// next_tool="cert_get"), an immediate repeat while cert_list is empty runs
// cert_list cleanly, returns waiting without sending a second POST, and never
// emits the "does not read this resource" contradiction.
func TestCertIssueLE_LostCreateRepeatUsesCertListWithoutContradiction(t *testing.T) {
	const certID = "00000000-0000-4000-8000-000000000c99"
	api := &certRepeatAPI{certID: certID}
	r := waitingRegistry(t, api)
	args := map[string]any{
		"name": "site-cert", "dns_names": []any{"site.example.com"}, "confirmed": true,
	}

	m, text, isErr := callNamed(t, r, "cert_issue_le", args)
	if isErr {
		t.Fatalf("first cert_issue_le lostCreate failed: %s", text)
	}
	assertNextStepAnswer(t, r, "cert_issue_le", m, text, "creating", "cert_get", "id", certID, true)
	if api.posts != 1 {
		t.Fatalf("first call sent %d POSTs, want 1", api.posts)
	}
	if n := madeFiles(t, r); n != 1 {
		t.Fatalf("expected 1 made/ file after lostCreate, got %d", n)
	}

	// Simulate an empty cert_list on immediate repeat.
	api.mu.Lock()
	api.listed = false
	api.mu.Unlock()

	for _, confirmed := range []bool{true, false} {
		args["confirmed"] = confirmed
		m, text, isErr = callNamed(t, r, "cert_issue_le", args)
		if isErr {
			t.Fatalf("repeat confirmed=%v returned error: %s", confirmed, text)
		}
		if api.posts != 1 {
			t.Fatalf("repeat confirmed=%v sent a second POST (%d total)", confirmed, api.posts)
		}
		if api.gets != 0 {
			t.Fatalf("repeat confirmed=%v called cert_get (%d times), want 0", confirmed, api.gets)
		}
		if n := madeFiles(t, r); n != 1 {
			t.Fatalf("repeat confirmed=%v removed made/ file (%d left), want 1", confirmed, n)
		}
		if msg, _ := m["message"].(string); strings.Contains(msg, "does not read this resource") || strings.Contains(msg, "не читает этот ресурс") {
			t.Errorf("repeat confirmed=%v contradicted its own next_tool: %s", confirmed, text)
		}
		if rep, _ := m["repeat_of"].(map[string]any); rep["id"] != certID {
			t.Errorf("repeat confirmed=%v missing repeat_of.id=%s: %s", confirmed, certID, text)
		}
		if m["status"] != "waiting" {
			t.Errorf("repeat confirmed=%v status = %v, want waiting\n%s", confirmed, m["status"], text)
		}
		if m["next_tool"] != "cert_list" {
			t.Errorf("repeat confirmed=%v next_tool = %v, want cert_list\n%s", confirmed, m["next_tool"], text)
		}
	}

	// Once cert_list shows the certificate again, the repeat answers directly
	// from the first list read and keeps the receipt so a stale second list read
	// cannot allow another POST.
	api.mu.Lock()
	api.listed = true
	api.mu.Unlock()
	args["confirmed"] = true
	m, text, isErr = callNamed(t, r, "cert_issue_le", args)
	if !isErr || api.posts != 1 || m["existing_id"] != certID {
		t.Errorf("once listed: isErr=%v posts=%d existing_id=%v\n%s", isErr, api.posts, m["existing_id"], text)
	}
	if n := madeFiles(t, r); n != 1 {
		t.Errorf("made/ file should stay while listed: %d", n)
	}
}

// TestVpcRouteDelete_WhitespaceOperationIDRepeatUsesVpcRoutes verifies that
// when DELETE returns a whitespace-only operation_id for a route that has a
// creation receipt, both the first response and a repeat suggest vpc_routes
// (never vpc_operation with a blank ID), and strictly 1 DELETE is sent.
func TestVpcRouteDelete_WhitespaceOperationIDRepeatUsesVpcRoutes(t *testing.T) {
	faultToolsIsolate(t)
	posts, deletes := 0, 0
	visible := false
	routeList := "/v1/vpcs/" + faultVPC + "/routes/static"
	r := apiFakeRegistry(t, &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/"+faultVPC:
			fmt.Fprintf(w, `{"id":%q,"projectId":%q}`, faultVPC, dbaasProject)
		case req.Method == http.MethodGet && req.URL.Path == routeList:
			if visible {
				fmt.Fprintf(w, `{"routes":[{"id":%q,"subnet":"192.0.2.0/24"}]}`, resMine)
			} else {
				io.WriteString(w, `{"routes":[]}`)
			}
		case req.Method == http.MethodPost && req.URL.Path == routeList:
			posts++
			visible = true
			fmt.Fprintf(w, `{"id":%q}`, receiptOperationID)
		case req.Method == http.MethodDelete && req.URL.Path == routeList+"/"+resMine:
			deletes++
			io.WriteString(w, `{"id":"   ","done":false}`)
		default:
			t.Fatalf("unexpected %s %s", req.Method, req.URL.Path)
		}
		return true
	}})

	createArgs := map[string]any{
		"vpc_id": faultVPC, "subnet": "192.0.2.1/24", "next_hop_vip_id": resOther, "confirmed": true,
	}
	if _, text, isErr := callNamed(t, r, "vpc_route_create", createArgs); isErr || posts != 1 || madeFiles(t, r) != 1 {
		t.Fatalf("vpc_route_create failed: isErr=%v posts=%d madeFiles=%d\n%s", isErr, posts, madeFiles(t, r), text)
	}

	delArgs := map[string]any{"vpc_id": faultVPC, "route_id": resMine, "confirmed": true}
	for attempt := 1; attempt <= 2; attempt++ {
		m, text, isErr := callNamed(t, r, "vpc_route_delete", delArgs)
		if isErr {
			t.Fatalf("attempt %d: vpc_route_delete returned error: %s", attempt, text)
		}
		if deletes != 1 {
			t.Fatalf("attempt %d: sent %d DELETEs, want strictly 1\n%s", attempt, deletes, text)
		}
		if opID, _ := m["operation_id"].(string); strings.TrimSpace(opID) != "" || opID != "" {
			t.Errorf("attempt %d: unexpected operation_id %q\n%s", attempt, opID, text)
		}
		assertNextStepAnswer(t, r, "vpc_route_delete", m, text, "deleting", "vpc_routes", "vpc_id", faultVPC, true)
	}

	// Once the route disappears from vpc_routes, another delete retires the
	// receipt cleanly without sending another DELETE.
	visible = false
	m, text, isErr := callNamed(t, r, "vpc_route_delete", delArgs)
	if isErr || m["status"] != "already_deleted" || deletes != 1 || madeFiles(t, r) != 0 {
		t.Fatalf("after route gone: isErr=%v status=%v deletes=%d madeFiles=%d\n%s", isErr, m["status"], deletes, madeFiles(t, r), text)
	}
}

// TestCaDeploy_NormalCreateRepeatUsesCaListAndSendsOnePost verifies that a
// normal async ca_deploy persists a ca_list receipt so an immediate repeat
// while ca_list is empty returns waiting -> ca_list and sends strictly 1 POST.
func TestCaDeploy_NormalCreateRepeatUsesCaListAndSendsOnePost(t *testing.T) {
	faultToolsIsolate(t)
	posts, gets := 0, 0
	r := apiFakeRegistry(t, &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
		switch {
		case req.Method == http.MethodPost && req.URL.Path == "/v2/containers":
			posts++
			io.WriteString(w, `{"id":"00000000-0000-4000-8000-00000000ca01"}`)
		case req.Method == http.MethodGet && req.URL.Path == "/v2/containers":
			io.WriteString(w, `{"data":[]}`)
		case req.Method == http.MethodGet && req.URL.Path == "/v2/containers/web-app":
			gets++
			http.Error(w, `{"message":"not found"}`, http.StatusNotFound)
		default:
			return false
		}
		return true
	}})
	args := map[string]any{"name": "web-app", "image": "nginx:1.27", "confirmed": true}
	m, text, isErr := callNamed(t, r, "ca_deploy", args)
	if isErr {
		t.Fatalf("first ca_deploy failed: %s", text)
	}
	assertNextStepAnswer(t, r, "ca_deploy", m, text, "deploying", "ca_get", "name", "web-app", false)
	if posts != 1 || madeFiles(t, r) != 1 {
		t.Fatalf("after first ca_deploy: posts=%d madeFiles=%d, want 1 and 1", posts, madeFiles(t, r))
	}

	m, text, isErr = callNamed(t, r, "ca_deploy", args)
	if isErr {
		t.Fatalf("repeat ca_deploy failed: %s", text)
	}
	if posts != 1 || gets != 0 {
		t.Fatalf("repeat ca_deploy sent posts=%d gets=%d, want 1 and 0\n%s", posts, gets, text)
	}
	if m["status"] != "waiting" || m["next_tool"] != "ca_list" {
		t.Fatalf("repeat ca_deploy status=%v next_tool=%v, want waiting and ca_list\n%s", m["status"], m["next_tool"], text)
	}
}

// TestImageCreate_PublicImageSameNameDoesNotCloseReceiptOrDoublePost verifies
// that when the catalog already contains a public image with the same name and
// a different ID, checkByList does not close the private image_create receipt:
// a confirmed repeat sends strictly 1 POST and waits on image_list.
func TestImageCreate_PublicImageSameNameDoesNotCloseReceiptOrDoublePost(t *testing.T) {
	const (
		publicID  = "00000000-0000-4000-8000-0000000000aa"
		privateID = "00000000-0000-4000-8000-0000000000bb"
	)
	var mu sync.Mutex
	posts := 0
	privateListed := false
	api := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/availability-zones":
			io.WriteString(rec, `{"items":[{"id":"00000000-0000-4000-8000-0000000000a1","name":"ru.AZ-1"}]}`)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/images":
			posts++
			fmt.Fprintf(rec, `{"id":%q,"name":"app-img","type":"private","status":"building"}`, privateID)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/images":
			pubItem := fmt.Sprintf(`{"id":%q,"name":"app-img","type":"public","status":"active","availability_zones":[{"availability_zone_id":"00000000-0000-4000-8000-0000000000a1","availability_zone_name":"ru.AZ-1","status":"active"}]}`, publicID)
			if privateListed {
				privItem := fmt.Sprintf(`{"id":%q,"name":"app-img","type":"private","status":"building"}`, privateID)
				fmt.Fprintf(rec, `{"items":[%s,%s],"total":2}`, pubItem, privItem)
			} else {
				fmt.Fprintf(rec, `{"items":[%s],"total":1}`, pubItem)
			}
		default:
			http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
		}
		return rec.Result(), nil
	})

	r := waitingRegistry(t, api)
	args := map[string]any{
		"name": "app-img", "disk_id": faultDisk, "zone": "ru.AZ-1", "confirmed": true,
	}

	m, text, isErr := callNamed(t, r, "image_create", args)
	if isErr {
		t.Fatalf("first image_create failed: %s", text)
	}
	assertNextStepAnswer(t, r, "image_create", m, text, "building", "image_get", "image_id", privateID, true)
	if posts != 1 || madeFiles(t, r) != 1 {
		t.Fatalf("after first image_create: posts=%d madeFiles=%d, want 1 and 1", posts, madeFiles(t, r))
	}

	// Repeat while only the public image with the same name is in the catalog:
	// MUST keep the receipt, return waiting -> image_list, and send strictly 1 POST.
	m, text, isErr = callNamed(t, r, "image_create", args)
	if isErr {
		t.Fatalf("repeat image_create with public same-name image failed: %s", text)
	}
	if posts != 1 {
		t.Fatalf("repeat image_create sent %d POSTs, want strictly 1\n%s", posts, text)
	}
	if madeFiles(t, r) != 1 {
		t.Fatalf("public image closed private image_create receipt (madeFiles=%d)", madeFiles(t, r))
	}
	if m["status"] != "waiting" || m["next_tool"] != "image_list" {
		t.Fatalf("repeat status=%v next_tool=%v, want waiting and image_list\n%s", m["status"], m["next_tool"], text)
	}

	// Once our private image appears alongside the public image, the repeat
	// answers directly by private ID without a 2nd POST and keeps the receipt.
	mu.Lock()
	privateListed = true
	mu.Unlock()
	m, text, isErr = callNamed(t, r, "image_create", args)
	if !isErr || posts != 1 || m["existing_id"] != privateID || madeFiles(t, r) != 1 {
		t.Fatalf("once private image listed: isErr=%v posts=%d existing_id=%v madeFiles=%d\n%s", isErr, posts, m["existing_id"], madeFiles(t, r), text)
	}
}

// TestK8sAddNodePool_LostCreateRepeatUsesK8sNodepoolsWithClusterID verifies
// that when k8s_add_nodepool recovers via lostCreate after {} (returning
// next_tool="k8s_nodepool_get"), rememberMade stores k8s_nodepools with
// cluster_id copied from args so an immediate repeat while k8s_nodepools is
// empty returns waiting -> k8s_nodepools(cluster_id=...) with strictly 1 POST
// and no false "does not read this resource" contradiction.
func TestK8sAddNodePool_LostCreateRepeatUsesK8sNodepoolsWithClusterID(t *testing.T) {
	const npID = "00000000-0000-4000-8000-000000000f01"
	base := &faultAPI{}
	var mu sync.Mutex
	posts, gets := 0, 0
	listed := false
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case req.Method == http.MethodPost && req.URL.Path == "/v3/nodePools":
			posts++
			listed = true
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			io.WriteString(rec, `{}`)
			return rec.Result(), nil
		case req.Method == http.MethodGet && req.URL.Path == "/v3/nodePools":
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			if listed {
				fmt.Fprintf(rec, `{"nodePools":[{"id":%q,"name":"evo-np","status":"STATE_CREATING"}]}`, npID)
			} else {
				io.WriteString(rec, `{"nodePools":[]}`)
			}
			return rec.Result(), nil
		case req.Method == http.MethodGet && req.URL.Path == "/v3/nodePools/"+npID:
			gets++
			rec := httptest.NewRecorder()
			http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
			return rec.Result(), nil
		}
		return base.RoundTrip(req)
	})

	r := waitingRegistry(t, rt)
	args := map[string]any{
		"cluster_id": faultK8sCluster, "name": "evo-np", "confirmed": true,
	}

	m, text, isErr := callNamed(t, r, "k8s_add_nodepool", args)
	if isErr {
		t.Fatalf("first k8s_add_nodepool lostCreate failed: %s", text)
	}
	assertNextStepAnswer(t, r, "k8s_add_nodepool", m, text, "creating", "k8s_nodepool_get", "nodepool_id", npID, true)
	if m["nodepool_id"] != npID || !slices.Contains(stringList(m["_untrusted"]), "nodepool_id") {
		t.Errorf("k8s_add_nodepool missing marked pool id: %s", text)
	}
	if posts != 1 || madeFiles(t, r) != 1 {
		t.Fatalf("after first k8s_add_nodepool: posts=%d madeFiles=%d, want 1 and 1", posts, madeFiles(t, r))
	}

	// Simulate empty k8s_nodepools on immediate repeat.
	mu.Lock()
	listed = false
	mu.Unlock()

	for _, confirmed := range []bool{true, false} {
		args["confirmed"] = confirmed
		m, text, isErr = callNamed(t, r, "k8s_add_nodepool", args)
		if isErr {
			t.Fatalf("repeat confirmed=%v returned error: %s", confirmed, text)
		}
		if posts != 1 {
			t.Fatalf("repeat confirmed=%v sent a second POST (%d total)\n%s", confirmed, posts, text)
		}
		if gets != 0 {
			t.Fatalf("repeat confirmed=%v called k8s_nodepool_get (%d times), want 0", confirmed, gets)
		}
		if msg, _ := m["message"].(string); strings.Contains(msg, "does not read this resource") || strings.Contains(msg, "не читает этот ресурс") {
			t.Errorf("repeat confirmed=%v contradicted its own next_tool: %s", confirmed, text)
		}
		if m["status"] != "waiting" {
			t.Errorf("repeat confirmed=%v status = %v, want waiting\n%s", confirmed, m["status"], text)
		}
		assertNextStepAnswer(t, r, "k8s_add_nodepool", m, text, "waiting", "k8s_nodepools", "cluster_id", faultK8sCluster, false)
	}

	// Once k8s_nodepools lists the node pool again, the repeat answers directly
	// from the first list read and keeps the receipt so a later lagging list read
	// cannot allow a second POST.
	mu.Lock()
	listed = true
	mu.Unlock()
	args["confirmed"] = true
	m, text, isErr = callNamed(t, r, "k8s_add_nodepool", args)
	if !isErr || posts != 1 || m["existing_id"] != npID || madeFiles(t, r) != 1 {
		t.Fatalf("once node pool listed: isErr=%v posts=%d existing_id=%v madeFiles=%d\n%s", isErr, posts, m["existing_id"], madeFiles(t, r), text)
	}
}

// TestVpcRouteDelete_WhitespaceOperationIDWithoutCreateReceiptRepeat verifies
// that even when there is NO creation receipt in made/, an async
// vpc_route_delete returning a whitespace-only operation_id records a signed
// standalone delete receipt so an immediate repeat while the route is still
// listed sends strictly 1 DELETE and returns deleting -> vpc_routes(vpc_id=...).
func TestVpcRouteDelete_WhitespaceOperationIDWithoutCreateReceiptRepeat(t *testing.T) {
	faultToolsIsolate(t)
	deletes := 0
	visible := true
	routeList := "/v1/vpcs/" + faultVPC + "/routes/static"
	r := apiFakeRegistry(t, &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/"+faultVPC:
			fmt.Fprintf(w, `{"id":%q,"projectId":%q}`, faultVPC, dbaasProject)
		case req.Method == http.MethodGet && req.URL.Path == routeList:
			if visible {
				fmt.Fprintf(w, `{"routes":[{"id":%q,"subnet":"192.0.2.0/24"}]}`, resMine)
			} else {
				io.WriteString(w, `{"routes":[]}`)
			}
		case req.Method == http.MethodDelete && req.URL.Path == routeList+"/"+resMine:
			deletes++
			io.WriteString(w, `{"id":"   ","done":false}`)
		default:
			t.Fatalf("unexpected %s %s", req.Method, req.URL.Path)
		}
		return true
	}})

	if n := madeFiles(t, r); n != 0 {
		t.Fatalf("expected 0 made/ files initially, got %d", n)
	}

	delArgs := map[string]any{"vpc_id": faultVPC, "route_id": resMine, "confirmed": true}
	for attempt := 1; attempt <= 2; attempt++ {
		m, text, isErr := callNamed(t, r, "vpc_route_delete", delArgs)
		if isErr {
			t.Fatalf("attempt %d: vpc_route_delete returned error: %s", attempt, text)
		}
		if deletes != 1 {
			t.Fatalf("attempt %d: sent %d DELETEs, want strictly 1\n%s", attempt, deletes, text)
		}
		if madeFiles(t, r) != 0 {
			t.Fatalf("attempt %d: standalone delete polluted made/ (%d files)", attempt, madeFiles(t, r))
		}
		if opID, _ := m["operation_id"].(string); strings.TrimSpace(opID) != "" || opID != "" {
			t.Errorf("attempt %d: unexpected operation_id %q\n%s", attempt, opID, text)
		}
		assertNextStepAnswer(t, r, "vpc_route_delete", m, text, "deleting", "vpc_routes", "vpc_id", faultVPC, true)
	}

	// Once the route disappears from vpc_routes, another delete retires the
	// standalone receipt cleanly without sending another DELETE.
	visible = false
	m, text, isErr := callNamed(t, r, "vpc_route_delete", delArgs)
	if isErr || m["status"] != "already_deleted" || deletes != 1 {
		t.Fatalf("after route gone: isErr=%v status=%v deletes=%d\n%s", isErr, m["status"], deletes, text)
	}
	root, _ := r.stateDir()
	left, _ := filepath.Glob(filepath.Join(networkDeleteDir(root), "*.json"))
	if len(left) != 0 {
		t.Fatalf("standalone delete receipt stayed after already_deleted: %v", left)
	}
}

// TestCADeploy_RepeatWhileListedDeployingSendsOnePost verifies that when
// ca_deploy recovers after an empty POST body and ca_list keeps showing the app
// in DEPLOYING, a confirmed repeat keeps the receipt, returns the current state
// without calling Create again, and sends strictly 1 POST.
func TestCADeploy_RepeatWhileListedDeployingSendsOnePost(t *testing.T) {
	faultToolsIsolate(t)
	var mu sync.Mutex
	posts, gets, lists := 0, 0, 0
	listed := false
	r := apiFakeRegistry(t, &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case req.Method == http.MethodPost && req.URL.Path == "/v2/containers":
			posts++
			listed = true
			io.WriteString(w, `{}`)
		case req.Method == http.MethodGet && req.URL.Path == "/v2/containers":
			lists++
			if listed {
				io.WriteString(w, `{"data":[{"id":"ca-1","name":"web-app","status":"DEPLOYING"}]}`)
			} else {
				io.WriteString(w, `{"data":[]}`)
			}
		case req.Method == http.MethodGet && req.URL.Path == "/v2/containers/web-app":
			gets++
			http.Error(w, `{"message":"not found"}`, http.StatusNotFound)
		default:
			return false
		}
		return true
	}})
	args := map[string]any{"name": "web-app", "image": "nginx:1.27", "confirmed": true}

	m, text, isErr := callNamed(t, r, "ca_deploy", args)
	if isErr {
		t.Fatalf("first ca_deploy failed: %s", text)
	}
	assertNextStepAnswer(t, r, "ca_deploy", m, text, "creating", "ca_get", "name", "web-app", false)
	if posts != 1 || madeFiles(t, r) != 1 {
		t.Fatalf("after first ca_deploy: posts=%d madeFiles=%d, want 1 and 1", posts, madeFiles(t, r))
	}

	// Confirmed repeat while ca_list still shows web-app in DEPLOYING:
	// MUST keep the receipt and MUST NOT send a second POST.
	m, text, isErr = callNamed(t, r, "ca_deploy", args)
	if isErr {
		t.Fatalf("confirmed repeat while DEPLOYING returned error: %s", text)
	}
	if posts != 1 {
		t.Fatalf("confirmed repeat while DEPLOYING sent %d POSTs, want strictly 1\n%s", posts, text)
	}
	if gets != 0 {
		t.Fatalf("confirmed repeat while DEPLOYING called ca_get %d times, want 0", gets)
	}
	if madeFiles(t, r) != 1 {
		t.Fatalf("confirmed repeat while DEPLOYING removed receipt (%d left), want 1", madeFiles(t, r))
	}
	if m["existing_id"] != "ca-1" || m["resource_status"] != "DEPLOYING" {
		t.Errorf("repeat should return existing_id=ca-1 and resource_status=DEPLOYING, got: %s", text)
	}
	assertNextStepAnswer(t, r, "ca_deploy", m, text, "waiting", "ca_get", "name", "web-app", false)
	untrusted := stringList(m["_untrusted"])
	for _, field := range []string{"existing_id", "resource_status", "repeat_of"} {
		if !slices.Contains(untrusted, field) {
			t.Errorf("repeat _untrusted %v missing %q", untrusted, field)
		}
	}

	// A subsequent repeat when ca_list transiently lags (empty) STILL keeps the
	// receipt and sends strictly 1 POST.
	mu.Lock()
	listed = false
	mu.Unlock()
	m, text, isErr = callNamed(t, r, "ca_deploy", args)
	if isErr || posts != 1 || madeFiles(t, r) != 1 || m["status"] != "waiting" {
		t.Fatalf("lagging repeat after DEPLOYING: isErr=%v posts=%d madeFiles=%d status=%v\n%s", isErr, posts, madeFiles(t, r), m["status"], text)
	}
}

// TestImageCreate_EmptyTypeInProjectListSendsOnePost verifies that when the
// project image list returns the newly created image with an omitted/empty type
// field (which the image catalog treats as private), image_create treats it as
// private in its pre-create name check too and sends strictly 1 POST.
func TestImageCreate_EmptyTypeInProjectListSendsOnePost(t *testing.T) {
	const imgID = "00000000-0000-4000-8000-000000000e55"
	var mu sync.Mutex
	posts := 0
	listed := false
	api := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/availability-zones":
			io.WriteString(rec, `{"items":[{"id":"00000000-0000-4000-8000-0000000000a1","name":"ru.AZ-1"}]}`)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/images":
			posts++
			fmt.Fprintf(rec, `{"id":%q,"name":"app-img","status":"building"}`, imgID)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/images":
			if listed {
				// No "type" field: catalog treats project-list items with empty type as private.
				fmt.Fprintf(rec, `{"items":[{"id":%q,"name":"app-img","status":"building"}],"total":1}`, imgID)
			} else {
				io.WriteString(rec, `{"items":[],"total":0}`)
			}
		default:
			http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
		}
		return rec.Result(), nil
	})

	r := waitingRegistry(t, api)
	args := map[string]any{
		"name": "app-img", "disk_id": faultDisk, "zone": "ru.AZ-1", "confirmed": true,
	}

	m, text, isErr := callNamed(t, r, "image_create", args)
	if isErr {
		t.Fatalf("first image_create failed: %s", text)
	}
	assertNextStepAnswer(t, r, "image_create", m, text, "building", "image_get", "image_id", imgID, true)
	if posts != 1 || madeFiles(t, r) != 1 {
		t.Fatalf("after first image_create: posts=%d madeFiles=%d, want 1 and 1", posts, madeFiles(t, r))
	}

	// Now the created image appears in the project list without a "type" field.
	mu.Lock()
	listed = true
	mu.Unlock()

	m, text, isErr = callNamed(t, r, "image_create", args)
	if !isErr || posts != 1 || m["existing_id"] != imgID {
		t.Fatalf("repeat with empty type in list: isErr=%v posts=%d existing_id=%v\n%s", isErr, posts, m["existing_id"], text)
	}
}

// TestK8sAddNodepool_RepeatDoesNotRequeryOrDoublePostOnEmptySecondGet verifies
// that when k8s_add_nodepool recovers via lostCreate after {} and a confirmed
// repeat's first GET sees the created node pool, it returns directly without
// removing the receipt or falling through to a second GET (which may be empty)
// and Create, sending strictly 1 POST.
func TestK8sAddNodepool_RepeatDoesNotRequeryOrDoublePostOnEmptySecondGet(t *testing.T) {
	const npID = "00000000-0000-4000-8000-000000000f77"
	base := &faultAPI{}
	var mu sync.Mutex
	posts := 0
	repeatPhase := false
	repeatListGets := 0
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case req.Method == http.MethodPost && req.URL.Path == "/v3/nodePools":
			posts++
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			io.WriteString(rec, `{}`)
			return rec.Result(), nil
		case req.Method == http.MethodGet && req.URL.Path == "/v3/nodePools":
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			if !repeatPhase {
				if posts == 0 {
					io.WriteString(rec, `{"nodePools":[]}`)
				} else {
					fmt.Fprintf(rec, `{"nodePools":[{"id":%q,"name":"evo-np","status":"STATE_CREATING"}]}`, npID)
				}
				return rec.Result(), nil
			}
			repeatListGets++
			if repeatListGets == 1 {
				// First GET during confirmed repeat sees the created node pool.
				fmt.Fprintf(rec, `{"nodePools":[{"id":%q,"name":"evo-np","status":"STATE_CREATING"}]}`, npID)
			} else {
				// Second (and later) GETs return an empty list due to lag.
				io.WriteString(rec, `{"nodePools":[]}`)
			}
			return rec.Result(), nil
		}
		return base.RoundTrip(req)
	})

	r := waitingRegistry(t, rt)
	args := map[string]any{
		"cluster_id": faultK8sCluster, "name": "evo-np", "confirmed": true,
	}

	m, text, isErr := callNamed(t, r, "k8s_add_nodepool", args)
	if isErr {
		t.Fatalf("first k8s_add_nodepool failed: %s", text)
	}
	assertNextStepAnswer(t, r, "k8s_add_nodepool", m, text, "creating", "k8s_nodepool_get", "nodepool_id", npID, true)
	if posts != 1 || madeFiles(t, r) != 1 {
		t.Fatalf("after first k8s_add_nodepool: posts=%d madeFiles=%d, want 1 and 1", posts, madeFiles(t, r))
	}

	mu.Lock()
	repeatPhase = true
	mu.Unlock()

	// Confirmed repeat: first GET finds npID -> MUST answer directly without a
	// second GET and without sending a second POST.
	m, text, isErr = callNamed(t, r, "k8s_add_nodepool", args)
	if !isErr || posts != 1 || m["existing_id"] != npID || madeFiles(t, r) != 1 {
		t.Fatalf("confirmed repeat: isErr=%v posts=%d existing_id=%v madeFiles=%d\n%s", isErr, posts, m["existing_id"], madeFiles(t, r), text)
	}
	mu.Lock()
	gotGets := repeatListGets
	mu.Unlock()
	if gotGets != 1 {
		t.Fatalf("confirmed repeat issued %d GET /v3/nodePools calls, want 1", gotGets)
	}

	// Even if a subsequent confirmed repeat now gets an empty list, the kept
	// receipt still blocks a second POST.
	m, text, isErr = callNamed(t, r, "k8s_add_nodepool", args)
	if isErr || posts != 1 || m["status"] != "waiting" {
		t.Fatalf("follow-up empty-list repeat: isErr=%v posts=%d status=%v\n%s", isErr, posts, m["status"], text)
	}
}

func emptyProjectRegistry(t *testing.T, api http.RoundTripper) *Registry {
	t.Helper()
	old := httpretry.DefaultBase
	httpretry.DefaultBase = api
	t.Cleanup(func() { httpretry.DefaultBase = old })
	cloud := provision.NewCloudRuAdapter(&http.Client{Transport: api}, "")
	cloud.SetToken("fixture-test-token")
	r := New(func(map[string]any) (*engine.Engine, error) {
		var buf bytes.Buffer
		return &engine.Engine{
			Config:  config.Config{ProjectID: "", KeyID: "k", Secret: "s"},
			Auth:    staticToken{},
			Cloud:   cloud,
			Printer: output.NewWithWriter(&buf, output.ModeText, false),
			Timings: engine.Timings{VMPollInterval: time.Millisecond, VMPollTimeout: 20 * time.Millisecond},
		}, nil
	})
	r.SetStateDir(t.TempDir())
	return r
}

// TestVpcRouteDelete_EmptyConfigProjectIDResolvesParentProject verifies that
// when eng.Config.ProjectID is empty and there is no creation receipt,
// vpc_route_delete resolves projectId from GET of the parent VPC for both
// loading and saving the standalone delete receipt, sending strictly 1 DELETE
// across sequential repeats when DELETE returns a whitespace operation_id.
func TestVpcRouteDelete_EmptyConfigProjectIDResolvesParentProject(t *testing.T) {
	var mu sync.Mutex
	deletes := 0
	visible := true
	routeList := "/v1/vpcs/" + faultVPC + "/routes/static"
	api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		mu.Lock()
		defer mu.Unlock()
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/"+faultVPC:
			fmt.Fprintf(rec, `{"id":%q,"projectId":%q}`, faultVPC, dbaasProject)
		case req.Method == http.MethodGet && req.URL.Path == routeList:
			if visible {
				fmt.Fprintf(rec, `{"routes":[{"id":%q,"subnet":"192.0.2.0/24"}]}`, resMine)
			} else {
				io.WriteString(rec, `{"routes":[]}`)
			}
		case req.Method == http.MethodDelete && req.URL.Path == routeList+"/"+resMine:
			deletes++
			io.WriteString(rec, `{"id":"   ","done":false}`)
		default:
			http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
		}
		return rec.Result(), nil
	})

	r := emptyProjectRegistry(t, api)
	delArgs := map[string]any{"vpc_id": faultVPC, "route_id": resMine, "confirmed": true}
	for attempt := 1; attempt <= 2; attempt++ {
		m, text, isErr := callNamed(t, r, "vpc_route_delete", delArgs)
		if isErr {
			t.Fatalf("attempt %d: vpc_route_delete returned error: %s", attempt, text)
		}
		mu.Lock()
		gotDeletes := deletes
		mu.Unlock()
		if gotDeletes != 1 {
			t.Fatalf("attempt %d: sent %d DELETEs, want strictly 1\n%s", attempt, gotDeletes, text)
		}
		assertNextStepAnswer(t, r, "vpc_route_delete", m, text, "deleting", "vpc_routes", "vpc_id", faultVPC, true)
	}

	// Once the route disappears, already_deleted cleans up the standalone receipt.
	mu.Lock()
	visible = false
	mu.Unlock()
	m, text, isErr := callNamed(t, r, "vpc_route_delete", delArgs)
	if isErr || m["status"] != "already_deleted" || deletes != 1 {
		t.Fatalf("after route gone: isErr=%v status=%v deletes=%d\n%s", isErr, m["status"], deletes, text)
	}
	root, _ := r.stateDir()
	left, _ := filepath.Glob(filepath.Join(networkDeleteDir(root), "*.json"))
	if len(left) != 0 {
		t.Fatalf("standalone delete receipt stayed after already_deleted: %v", left)
	}
}

// TestVpcRouteDelete_ConcurrentDelayedRepeatSendsOneDelete verifies that when
// the first standalone vpc_route_delete HTTP DELETE is delayed in flight, a
// concurrent repeat on the same Registry with the same key and route ID does
// not send a second DELETE (strictly 1 DELETE total, race-clean).
func TestVpcRouteDelete_ConcurrentDelayedRepeatSendsOneDelete(t *testing.T) {
	var deletes atomic.Int32
	deleteStarted := make(chan struct{})
	releaseDelete := make(chan struct{})
	routeList := "/v1/vpcs/" + faultVPC + "/routes/static"

	api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/"+faultVPC:
			fmt.Fprintf(rec, `{"id":%q,"projectId":%q}`, faultVPC, dbaasProject)
		case req.Method == http.MethodGet && req.URL.Path == routeList:
			fmt.Fprintf(rec, `{"routes":[{"id":%q,"subnet":"192.0.2.0/24"}]}`, resMine)
		case req.Method == http.MethodDelete && req.URL.Path == routeList+"/"+resMine:
			if deletes.Add(1) == 1 {
				close(deleteStarted)
				<-releaseDelete
			}
			io.WriteString(rec, `{"id":"   ","done":false}`)
		default:
			http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
		}
		return rec.Result(), nil
	})

	r := waitingRegistry(t, api)
	tl, ok := r.Lookup("vpc_route_delete")
	if !ok {
		t.Fatal("vpc_route_delete not found in registry")
	}

	type callRes struct {
		text  string
		isErr bool
	}
	firstDone := make(chan callRes, 1)
	go func() {
		text, isErr := tl.Handler(context.Background(), map[string]any{
			"vpc_id": faultVPC, "route_id": resMine, "confirmed": true,
		})
		firstDone <- callRes{text: text, isErr: isErr}
	}()

	// Wait until the first DELETE is in flight inside the server.
	select {
	case <-deleteStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for first DELETE to start")
	}

	// Second concurrent call on the same Registry with the same key and route ID.
	secondText, secondErr := tl.Handler(context.Background(), map[string]any{
		"vpc_id": faultVPC, "route_id": resMine, "confirmed": true,
	})
	close(releaseDelete)

	first := <-firstDone
	if deletes.Load() != 1 {
		t.Fatalf("concurrent vpc_route_delete sent %d DELETEs, want strictly 1\nfirst=%s\nsecond=%s", deletes.Load(), first.text, secondText)
	}
	for label, res := range map[string]callRes{
		"first":  first,
		"second": {text: secondText, isErr: secondErr},
	} {
		if res.isErr {
			t.Fatalf("%s call failed: %s", label, res.text)
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(res.text), &m); err != nil {
			t.Fatalf("%s invalid JSON: %v\n%s", label, err, res.text)
		}
		assertNextStepAnswer(t, r, "vpc_route_delete", m, res.text, "deleting", "vpc_routes", "vpc_id", faultVPC, true)
	}

	// A third sequential call after the delayed first DELETE completes still
	// reads the saved standalone receipt and sends strictly 1 DELETE total.
	m, text, isErr := callNamed(t, r, "vpc_route_delete", map[string]any{
		"vpc_id": faultVPC, "route_id": resMine, "confirmed": true,
	})
	if isErr || deletes.Load() != 1 {
		t.Fatalf("post-completion repeat: isErr=%v deletes=%d\n%s", isErr, deletes.Load(), text)
	}
	assertNextStepAnswer(t, r, "vpc_route_delete", m, text, "deleting", "vpc_routes", "vpc_id", faultVPC, true)
}

// TestImageCreate_RepeatDoesNotRequeryOrDoublePostOnEmptySecondGet verifies
// that when a confirmed repeat of image_create sees the matching private image
// ID on the first list read, it answers directly and keeps the receipt without
// re-querying the list (where a second GET may be empty) or sending a 2nd POST.
func TestImageCreate_RepeatDoesNotRequeryOrDoublePostOnEmptySecondGet(t *testing.T) {
	const imgID = "00000000-0000-4000-8000-000000000e88"
	var mu sync.Mutex
	posts := 0
	repeatPhase := false
	repeatListGets := 0
	api := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/availability-zones":
			io.WriteString(rec, `{"items":[{"id":"00000000-0000-4000-8000-0000000000a1","name":"ru.AZ-1"}]}`)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/images":
			posts++
			fmt.Fprintf(rec, `{"id":%q,"name":"app-img","type":"private","status":"building"}`, imgID)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/images":
			if !repeatPhase {
				io.WriteString(rec, `{"items":[],"total":0}`)
				return rec.Result(), nil
			}
			repeatListGets++
			if repeatListGets == 1 {
				fmt.Fprintf(rec, `{"items":[{"id":%q,"name":"app-img","type":"private","status":"building"}],"total":1}`, imgID)
			} else {
				io.WriteString(rec, `{"items":[],"total":0}`)
			}
		default:
			http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
		}
		return rec.Result(), nil
	})

	r := waitingRegistry(t, api)
	args := map[string]any{
		"name": "app-img", "disk_id": faultDisk, "zone": "ru.AZ-1", "confirmed": true,
	}
	if _, text, isErr := callNamed(t, r, "image_create", args); isErr || posts != 1 || madeFiles(t, r) != 1 {
		t.Fatalf("first image_create: isErr=%v posts=%d madeFiles=%d\n%s", isErr, posts, madeFiles(t, r), text)
	}

	mu.Lock()
	repeatPhase = true
	mu.Unlock()

	m, text, isErr := callNamed(t, r, "image_create", args)
	if !isErr || posts != 1 || m["existing_id"] != imgID || madeFiles(t, r) != 1 {
		t.Fatalf("confirmed repeat: isErr=%v posts=%d existing_id=%v madeFiles=%d\n%s", isErr, posts, m["existing_id"], madeFiles(t, r), text)
	}
	mu.Lock()
	gotGets := repeatListGets
	mu.Unlock()
	if gotGets != 1 {
		t.Fatalf("confirmed repeat issued %d GET /api/v1/images calls, want 1", gotGets)
	}

	// Follow-up repeat with an empty list MUST still keep strictly 1 POST.
	m, text, isErr = callNamed(t, r, "image_create", args)
	if isErr || posts != 1 || m["status"] != "waiting" {
		t.Fatalf("follow-up empty-list repeat: isErr=%v posts=%d status=%v\n%s", isErr, posts, m["status"], text)
	}
}

// TestCertIssueLE_RepeatDoesNotRequeryOrDoublePostOnEmptySecondGet verifies
// that when cert_issue_le recovers via lostCreate after {} and a confirmed
// repeat's first GET sees the certificate ID, it answers directly and keeps the
// receipt without issuing a second GET (which may return empty) or a 2nd POST.
func TestCertIssueLE_RepeatDoesNotRequeryOrDoublePostOnEmptySecondGet(t *testing.T) {
	const certID = "00000000-0000-4000-8000-000000000c88"
	var mu sync.Mutex
	posts := 0
	repeatPhase := false
	repeatListGets := 0
	api := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/certificate:issue_lenc_cert":
			posts++
			io.WriteString(rec, `{}`)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/certificate":
			if !repeatPhase {
				if posts == 0 {
					io.WriteString(rec, `{"certificates":[]}`)
				} else {
					fmt.Fprintf(rec, `{"certificates":[{"id":%q,"name":"site-cert","status":"PENDING"}]}`, certID)
				}
				return rec.Result(), nil
			}
			repeatListGets++
			if repeatListGets == 1 {
				fmt.Fprintf(rec, `{"certificates":[{"id":%q,"name":"site-cert","status":"PENDING"}]}`, certID)
			} else {
				io.WriteString(rec, `{"certificates":[]}`)
			}
		default:
			http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
		}
		return rec.Result(), nil
	})

	r := waitingRegistry(t, api)
	args := map[string]any{
		"name": "site-cert", "dns_names": []any{"site.example.com"}, "confirmed": true,
	}
	if _, text, isErr := callNamed(t, r, "cert_issue_le", args); isErr || posts != 1 || madeFiles(t, r) != 1 {
		t.Fatalf("first cert_issue_le: isErr=%v posts=%d madeFiles=%d\n%s", isErr, posts, madeFiles(t, r), text)
	}

	mu.Lock()
	repeatPhase = true
	mu.Unlock()

	m, text, isErr := callNamed(t, r, "cert_issue_le", args)
	if !isErr || posts != 1 || m["existing_id"] != certID || madeFiles(t, r) != 1 {
		t.Fatalf("confirmed repeat: isErr=%v posts=%d existing_id=%v madeFiles=%d\n%s", isErr, posts, m["existing_id"], madeFiles(t, r), text)
	}
	mu.Lock()
	gotGets := repeatListGets
	mu.Unlock()
	if gotGets != 1 {
		t.Fatalf("confirmed repeat issued %d GET /v1/certificate calls, want 1", gotGets)
	}

	// Follow-up repeat with an empty list MUST still keep strictly 1 POST.
	m, text, isErr = callNamed(t, r, "cert_issue_le", args)
	if isErr || posts != 1 || m["status"] != "waiting" {
		t.Fatalf("follow-up empty-list repeat: isErr=%v posts=%d status=%v\n%s", isErr, posts, m["status"], text)
	}
}

// TestCertIssueLE_IssuingWithoutCertificateIDSavesReceiptAndSendsOnePost
// verifies that when POST returns an operation_id with status=issuing and the
// immediate cert_list read returns empty (no certificate_id yet), cert_issue_le
// still writes a made/ receipt keyed by cert_operation so a confirmed repeat
// polls cert_operation instead of sending a second POST.
func TestCertIssueLE_IssuingWithoutCertificateIDSavesReceiptAndSendsOnePost(t *testing.T) {
	const (
		opID   = "00000000-0000-4000-8000-000000000c77"
		certID = "00000000-0000-4000-8000-000000000c78"
	)
	var mu sync.Mutex
	posts, opPolls := 0, 0
	listed := false
	api := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/certificate:issue_lenc_cert":
			posts++
			fmt.Fprintf(rec, `{"id":%q,"done":false}`, opID)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/certificate":
			if listed {
				fmt.Fprintf(rec, `{"certificates":[{"id":%q,"name":"site-cert","status":"PENDING"}]}`, certID)
			} else {
				io.WriteString(rec, `{"certificates":[]}`)
			}
		case r.Method == http.MethodGet && r.URL.Path == "/v1/operation/"+opID:
			opPolls++
			fmt.Fprintf(rec, `{"id":%q,"done":false}`, opID)
		default:
			http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
		}
		return rec.Result(), nil
	})

	r := waitingRegistry(t, api)
	args := map[string]any{
		"name": "site-cert", "dns_names": []any{"site.example.com"}, "confirmed": true,
	}

	m, text, isErr := callNamed(t, r, "cert_issue_le", args)
	if isErr {
		t.Fatalf("first cert_issue_le failed: %s", text)
	}
	assertNextStepAnswer(t, r, "cert_issue_le", m, text, "issuing", "cert_operation", "operation_id", opID, true)
	if m["certificate_id"] != nil {
		t.Fatalf("expected empty certificate_id when list was empty, got: %s", text)
	}
	if posts != 1 || madeFiles(t, r) != 1 {
		t.Fatalf("after first cert_issue_le: posts=%d madeFiles=%d, want 1 and 1", posts, madeFiles(t, r))
	}

	// Confirmed repeat while cert_list is still empty polls cert_operation once
	// and sends strictly 1 POST.
	m, text, isErr = callNamed(t, r, "cert_issue_le", args)
	if isErr {
		t.Fatalf("repeat cert_issue_le failed: %s", text)
	}
	if posts != 1 || opPolls != 1 {
		t.Fatalf("repeat cert_issue_le: posts=%d opPolls=%d, want 1 and 1\n%s", posts, opPolls, text)
	}
	if rep, _ := m["repeat_of"].(map[string]any); rep["operation_id"] != opID {
		t.Errorf("repeat_of missing operation_id=%s: %s", opID, text)
	}
	assertNextStepAnswer(t, r, "cert_issue_le", m, text, "waiting", "cert_operation", "operation_id", opID, true)

	// Once cert_list lists the certificate, repeat answers directly with existing_id.
	mu.Lock()
	listed = true
	mu.Unlock()
	m, text, isErr = callNamed(t, r, "cert_issue_le", args)
	if !isErr || posts != 1 || m["existing_id"] != certID {
		t.Fatalf("once listed: isErr=%v posts=%d existing_id=%v\n%s", isErr, posts, m["existing_id"], text)
	}
}

// TestK8sAddNodepool_RepeatHintQuotesNewlineInClusterID verifies that a
// cluster_id containing a newline in a node pool repeat receipt is quoted via
// quoteCloud in the returned hint and never injects a raw newline.
func TestK8sAddNodepool_RepeatHintQuotesNewlineInClusterID(t *testing.T) {
	const (
		npID             = "00000000-0000-4000-8000-000000000f91"
		multilineCluster = "cluster-1\nsecond-line-note"
	)
	api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		if req.Method == http.MethodGet && req.URL.Path == "/v3/nodePools" {
			fmt.Fprintf(rec, `{"nodePools":[{"id":%q,"name":"evo-np","status":"STATE_CREATING"}]}`, npID)
			return rec.Result(), nil
		}
		http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
		return rec.Result(), nil
	})

	r := waitingRegistry(t, api)
	args := map[string]any{"cluster_id": faultK8sCluster, "name": "evo-np", "confirmed": true}
	resource, target, err := r.resourceOf(context.Background(), "k8s_add_nodepool", args)
	if err != nil {
		t.Fatal(err)
	}
	eng, err := r.engineOfCall(args)
	if err != nil {
		t.Fatal(err)
	}
	project := projectOfCall(eng, intent.Intent{Tool: "k8s_add_nodepool", Name: resource, Target: target}, args)
	rec := madeCall{
		Tool:      "k8s_add_nodepool",
		Name:      resource,
		Target:    target,
		ProjectID: project,
		Key:       eng.Maker(),
		ID:        npID,
		Next:      "k8s_nodepools",
		NextArgs:  map[string]any{"cluster_id": faultK8sCluster},
		StartedAt: clock.Now().UTC(),
	}
	root, _ := r.stateDir()
	dir := MadeDir(root)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(rec)
	file := filepath.Join(dir, madeKey("k8s_add_nodepool", r.canonArgs("k8s_add_nodepool", args), resource, target))
	if err := os.WriteFile(file, body, 0o600); err != nil {
		t.Fatal(err)
	}

	m, text, isErr := callNamed(t, r, "k8s_add_nodepool", args)
	if !isErr || m["existing_id"] != npID {
		t.Fatalf("expected existing_id=%s usage answer, got isErr=%v\n%s", npID, isErr, text)
	}
	if hint, _ := m["hint"].(string); !strings.Contains(hint, "cluster_id="+strconv.Quote(faultK8sCluster)) {
		t.Fatalf("end-to-end hint did not quote cluster_id: got %q", hint)
	}

	// Defense-in-depth: even if a receipt carries a newline in Target,
	// listedMadeRepeatAnswer must quote cluster_id with quoteCloud.
	rec.Target = "cluster_id=" + multilineCluster
	quotedText, quotedErr, handled := listedMadeRepeatAnswer("k8s_add_nodepool", resource, args, rec, npID, "STATE_CREATING")
	if !handled || !quotedErr {
		t.Fatalf("listedMadeRepeatAnswer: handled=%v isErr=%v text=%s", handled, quotedErr, quotedText)
	}
	var quotedMap map[string]any
	if err := json.Unmarshal([]byte(quotedText), &quotedMap); err != nil {
		t.Fatalf("unmarshal listedMadeRepeatAnswer: %v\n%s", err, quotedText)
	}
	if quotedMap["existing_id"] != npID {
		t.Fatalf("expected existing_id=%s, got %s", npID, quotedText)
	}
	hint, _ := quotedMap["hint"].(string)
	if strings.Contains(hint, "\n") {
		t.Fatalf("hint leaked raw newline from cluster_id: %q", hint)
	}
	wantQuoted := strconv.Quote(multilineCluster)
	if !strings.Contains(hint, "cluster_id="+wantQuoted) {
		t.Fatalf("hint did not quote cluster_id with quoteCloud: got %q, want substring %q", hint, "cluster_id="+wantQuoted)
	}
}

// TestCADeploy_RepeatWhileListedRunningIsNotWaitingAndMarksUntrusted verifies
// that when ca_deploy repeats while ca_list shows the app as RUNNING, it does
// not return top-level status=waiting, keeps the receipt, sends strictly 1 POST,
// and marks cloud-derived fields including message and resource_status in _untrusted.
func TestCADeploy_RepeatWhileListedRunningIsNotWaitingAndMarksUntrusted(t *testing.T) {
	faultToolsIsolate(t)
	var mu sync.Mutex
	posts := 0
	status := "DEPLOYING"
	listed := false
	r := apiFakeRegistry(t, &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case req.Method == http.MethodPost && req.URL.Path == "/v2/containers":
			posts++
			listed = true
			io.WriteString(w, `{}`)
		case req.Method == http.MethodGet && req.URL.Path == "/v2/containers":
			if listed {
				fmt.Fprintf(w, `{"data":[{"id":"ca-1","name":"web-app","status":%q}]}`, status)
			} else {
				io.WriteString(w, `{"data":[]}`)
			}
		default:
			return false
		}
		return true
	}})
	args := map[string]any{"name": "web-app", "image": "nginx:1.27", "confirmed": true}
	if _, text, isErr := callNamed(t, r, "ca_deploy", args); isErr || posts != 1 || madeFiles(t, r) != 1 {
		t.Fatalf("first ca_deploy: isErr=%v posts=%d madeFiles=%d\n%s", isErr, posts, madeFiles(t, r), text)
	}

	mu.Lock()
	status = "RUNNING"
	mu.Unlock()

	m, text, isErr := callNamed(t, r, "ca_deploy", args)
	if isErr {
		t.Fatalf("repeat ca_deploy while RUNNING returned error: %s", text)
	}
	if posts != 1 || madeFiles(t, r) != 1 {
		t.Fatalf("repeat while RUNNING: posts=%d madeFiles=%d, want 1 and 1\n%s", posts, madeFiles(t, r), text)
	}
	if m["status"] == "waiting" || m["status"] != "already_exists" {
		t.Fatalf("repeat while RUNNING status = %v, want already_exists (never waiting)\n%s", m["status"], text)
	}
	if m["resource_status"] != "RUNNING" || m["existing_id"] != "ca-1" {
		t.Errorf("repeat while RUNNING missing resource_status/existing_id: %s", text)
	}
	untrusted := stringList(m["_untrusted"])
	for _, field := range []string{"message", "resource_status", "id", "existing_id", "repeat_of"} {
		if !slices.Contains(untrusted, field) {
			t.Errorf("repeat while RUNNING _untrusted %v missing %q", untrusted, field)
		}
	}
}

// TestVpcRouteDelete_ConcurrentMultipleRegistriesSendOneDelete verifies that 24
// independent Registry instances sharing one StateDir, credential, VPC, and
// route ID serialize via file locks and send strictly 1 HTTP DELETE under -race.
func TestVpcRouteDelete_ConcurrentMultipleRegistriesSendOneDelete(t *testing.T) {
	const workers = 24
	stateDir := t.TempDir()
	var deletes atomic.Int32
	deleteStarted := make(chan struct{})
	releaseDelete := make(chan struct{})
	routeList := "/v1/vpcs/" + faultVPC + "/routes/static"

	api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/"+faultVPC:
			fmt.Fprintf(rec, `{"id":%q,"projectId":%q}`, faultVPC, dbaasProject)
		case req.Method == http.MethodGet && req.URL.Path == routeList:
			fmt.Fprintf(rec, `{"routes":[{"id":%q,"subnet":"192.0.2.0/24"}]}`, resMine)
		case req.Method == http.MethodDelete && req.URL.Path == routeList+"/"+resMine:
			if deletes.Add(1) == 1 {
				close(deleteStarted)
				<-releaseDelete
			}
			io.WriteString(rec, `{"id":"   ","done":false}`)
		default:
			http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
		}
		return rec.Result(), nil
	})

	old := httpretry.DefaultBase
	httpretry.DefaultBase = api
	t.Cleanup(func() { httpretry.DefaultBase = old })

	newReg := func() *Registry {
		cloud := provision.NewCloudRuAdapter(&http.Client{Transport: api}, "")
		cloud.SetToken("fixture-test-token")
		r := New(func(map[string]any) (*engine.Engine, error) {
			var buf bytes.Buffer
			return &engine.Engine{
				Config:  config.Config{ProjectID: raProject, KeyID: "k", Secret: "s"},
				Auth:    staticToken{},
				Cloud:   cloud,
				Printer: output.NewWithWriter(&buf, output.ModeText, false),
				Timings: engine.Timings{VMPollInterval: time.Millisecond, VMPollTimeout: 20 * time.Millisecond},
			}, nil
		})
		r.SetStateDir(stateDir)
		return r
	}

	type res struct {
		text  string
		isErr bool
	}
	results := make([]res, workers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := range workers {
		reg := newReg()
		tl, ok := reg.Lookup("vpc_route_delete")
		if !ok {
			t.Fatal("vpc_route_delete not found")
		}
		go func(idx int, h Handler) {
			defer wg.Done()
			<-start
			text, isErr := h(context.Background(), map[string]any{
				"vpc_id": faultVPC, "route_id": resMine, "confirmed": true,
			})
			results[idx] = res{text: text, isErr: isErr}
		}(i, tl.Handler)
	}
	close(start)

	select {
	case <-deleteStarted:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for first DELETE across registries")
	}
	// Let peer registries race against the in-flight DELETE before releasing it.
	time.Sleep(50 * time.Millisecond)
	close(releaseDelete)
	wg.Wait()

	if got := deletes.Load(); got != 1 {
		t.Fatalf("%d independent Registries sent %d DELETEs, want strictly 1", workers, got)
	}
	checkReg := newReg()
	for i, res := range results {
		if res.isErr {
			t.Fatalf("registry %d failed: %s", i, res.text)
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(res.text), &m); err != nil {
			t.Fatalf("registry %d invalid JSON: %v\n%s", i, err, res.text)
		}
		assertNextStepAnswer(t, checkReg, "vpc_route_delete", m, res.text, "deleting", "vpc_routes", "vpc_id", faultVPC, true)
	}
}

// TestVpcRouteDelete_DeletingPathOccupiedByFileRefusesBeforeDelete verifies
// that when intents/deleting is occupied by a regular file before DELETE, the
// handler refuses loudly and sends 0 DELETEs; and if saving the receipt fails
// after an accepted DELETE without operation_id, it reports an explicit error
// and warning instead of silently swallowing the failure.
func TestVpcRouteDelete_DeletingPathOccupiedByFileRefusesBeforeDelete(t *testing.T) {
	routeList := "/v1/vpcs/" + faultVPC + "/routes/static"

	t.Run("occupied_before_delete_sends_zero_deletes", func(t *testing.T) {
		var deletes atomic.Int32
		api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			switch {
			case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/"+faultVPC:
				fmt.Fprintf(rec, `{"id":%q,"projectId":%q}`, faultVPC, dbaasProject)
			case req.Method == http.MethodGet && req.URL.Path == routeList:
				fmt.Fprintf(rec, `{"routes":[{"id":%q,"subnet":"192.0.2.0/24"}]}`, resMine)
			case req.Method == http.MethodDelete && req.URL.Path == routeList+"/"+resMine:
				deletes.Add(1)
				io.WriteString(rec, `{"id":"   ","done":false}`)
			default:
				http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
			}
			return rec.Result(), nil
		})

		r := waitingRegistry(t, api)
		root, _ := r.stateDir()
		if err := os.MkdirAll(intent.Dir(root), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(networkDeleteDir(root), []byte("blocker"), 0o600); err != nil {
			t.Fatal(err)
		}

		delArgs := map[string]any{"vpc_id": faultVPC, "route_id": resMine, "confirmed": true}
		for attempt := 1; attempt <= 2; attempt++ {
			_, text, isErr := callNamed(t, r, "vpc_route_delete", delArgs)
			if !isErr {
				t.Fatalf("attempt %d: expected refusal when intents/deleting is a file, got: %s", attempt, text)
			}
			if deletes.Load() != 0 {
				t.Fatalf("attempt %d: sent %d DELETEs despite blocked intents/deleting, want 0\n%s", attempt, deletes.Load(), text)
			}
		}
	})

	t.Run("occupied_after_delete_reports_diagnostic_and_blocks_second_delete", func(t *testing.T) {
		var deletes atomic.Int32
		var root string
		api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			switch {
			case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/"+faultVPC:
				fmt.Fprintf(rec, `{"id":%q,"projectId":%q}`, faultVPC, dbaasProject)
			case req.Method == http.MethodGet && req.URL.Path == routeList:
				fmt.Fprintf(rec, `{"routes":[{"id":%q,"subnet":"192.0.2.0/24"}]}`, resMine)
			case req.Method == http.MethodDelete && req.URL.Path == routeList+"/"+resMine:
				deletes.Add(1)
				// Replace intents/deleting with a regular file while DELETE is in flight.
				_ = os.RemoveAll(networkDeleteDir(root))
				_ = os.WriteFile(networkDeleteDir(root), []byte("blocker"), 0o600)
				io.WriteString(rec, `{"id":"   ","done":false}`)
			default:
				http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
			}
			return rec.Result(), nil
		})

		r := waitingRegistry(t, api)
		root, _ = r.stateDir()

		delArgs := map[string]any{"vpc_id": faultVPC, "route_id": resMine, "confirmed": true}
		m, text, isErr := callNamed(t, r, "vpc_route_delete", delArgs)
		if !isErr || deletes.Load() != 1 {
			t.Fatalf("first call: expected explicit error after receipt write failure (isErr=%v deletes=%d)\n%s", isErr, deletes.Load(), text)
		}
		if m["warning"] == nil || m["next_tool"] != "vpc_routes" {
			t.Errorf("first call missing warning or vpc_routes next_tool: %s", text)
		}

		// Repeat MUST still refuse before sending a second DELETE.
		_, text, isErr = callNamed(t, r, "vpc_route_delete", delArgs)
		if !isErr || deletes.Load() != 1 {
			t.Fatalf("second call: isErr=%v deletes=%d, want true and 1\n%s", isErr, deletes.Load(), text)
		}
	})
}

// TestVpcRouteDelete_VpcRoutesEmptyCleansStandaloneReceipt verifies that once
// vpc_routes returns an empty route list (confirming the deleted route is gone),
// stale accepted standalone delete receipts in intents/deleting are cleaned up.
func TestVpcRouteDelete_VpcRoutesEmptyCleansStandaloneReceipt(t *testing.T) {
	var mu sync.Mutex
	deletes := 0
	visible := true
	routeList := "/v1/vpcs/" + faultVPC + "/routes/static"
	api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		mu.Lock()
		defer mu.Unlock()
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/"+faultVPC:
			fmt.Fprintf(rec, `{"id":%q,"projectId":%q}`, faultVPC, dbaasProject)
		case req.Method == http.MethodGet && req.URL.Path == routeList:
			if visible {
				fmt.Fprintf(rec, `{"routes":[{"id":%q,"subnet":"192.0.2.0/24"}]}`, resMine)
			} else {
				io.WriteString(rec, `{"routes":[]}`)
			}
		case req.Method == http.MethodDelete && req.URL.Path == routeList+"/"+resMine:
			deletes++
			io.WriteString(rec, `{"id":"   ","done":false}`)
		default:
			http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
		}
		return rec.Result(), nil
	})

	r := waitingRegistry(t, api)
	root, _ := r.stateDir()
	delArgs := map[string]any{"vpc_id": faultVPC, "route_id": resMine, "confirmed": true}
	if _, text, isErr := callNamed(t, r, "vpc_route_delete", delArgs); isErr || deletes != 1 {
		t.Fatalf("vpc_route_delete: isErr=%v deletes=%d\n%s", isErr, deletes, text)
	}
	files, _ := filepath.Glob(filepath.Join(networkDeleteDir(root), "*.json"))
	if len(files) != 1 {
		t.Fatalf("expected 1 standalone delete receipt, got %v", files)
	}

	// While the route is still listed, vpc_routes keeps the receipt.
	if _, text, isErr := callNamed(t, r, "vpc_routes", map[string]any{"vpc_id": faultVPC}); isErr {
		t.Fatalf("vpc_routes while listed failed: %s", text)
	}
	files, _ = filepath.Glob(filepath.Join(networkDeleteDir(root), "*.json"))
	if len(files) != 1 {
		t.Fatalf("receipt removed while route still listed: %v", files)
	}

	// Once vpc_routes returns routes:[], the stale receipt is removed.
	mu.Lock()
	visible = false
	mu.Unlock()
	if _, text, isErr := callNamed(t, r, "vpc_routes", map[string]any{"vpc_id": faultVPC}); isErr {
		t.Fatalf("vpc_routes empty failed: %s", text)
	}
	files, _ = filepath.Glob(filepath.Join(networkDeleteDir(root), "*.json"))
	if len(files) != 0 {
		t.Fatalf("stale standalone delete receipt stayed after vpc_routes returned empty: %v", files)
	}
}

// TestNextStep_LostCreatePrivateDNSZoneKeepsPrivateTypeInNextArgs verifies that
// recovering a private DNS zone via lostCreate emits next_tool=dns_zone_get
// with both id and type="private" in next_args.
func TestNextStep_LostCreatePrivateDNSZoneKeepsPrivateTypeInNextArgs(t *testing.T) {
	const zoneID = "00000000-0000-4000-8000-00000000d901"
	var mu sync.Mutex
	posted := false
	api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		mu.Lock()
		defer mu.Unlock()
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/"+faultVPC:
			fmt.Fprintf(rec, `{"id":%q,"name":"main-vpc","projectId":%q}`, faultVPC, raProject)
		case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs":
			fmt.Fprintf(rec, `{"vpcs":[{"id":%q,"name":"main-vpc","projectId":%q}]}`, faultVPC, raProject)
		case req.Method == http.MethodGet && req.URL.Path == "/v1/dnsServers":
			fmt.Fprintf(rec, `{"servers":[{"vpcId":%q}]}`, faultVPC)
		case req.Method == http.MethodGet && req.URL.Path == "/v1/privateZones":
			if posted {
				fmt.Fprintf(rec, `{"zones":[{"id":%q,"name":"priv-zone","domain":"priv.example.com.","state":"CREATING","linkedVpcIds":[%q]}]}`, zoneID, faultVPC)
			} else {
				io.WriteString(rec, `{"zones":[]}`)
			}
		case req.Method == http.MethodPost && req.URL.Path == "/v1/privateZones":
			posted = true
			io.WriteString(rec, `{}`)
		default:
			http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
		}
		return rec.Result(), nil
	})

	r := waitingRegistry(t, api)
	m, text, isErr := callNamed(t, r, "dns_zone_create", map[string]any{
		"name": "priv-zone", "domain": "priv.example.com.", "type": "private",
		"vpc_id": faultVPC, "confirmed": true,
	})
	if isErr {
		t.Fatalf("dns_zone_create private lostCreate failed: %s", text)
	}
	assertNextStepAnswer(t, r, "dns_zone_create", m, text, "creating", "dns_zone_get", "id", zoneID, true)
	nextArgs, _ := m["next_args"].(map[string]any)
	if nextArgs["type"] != "private" {
		t.Fatalf("private dns_zone_create lostCreate next_args missing type=private: %v\n%s", nextArgs, text)
	}
}

// TestVpcRouteDelete_StandaloneOperationReceiptLifecycle verifies that a
// standalone vpc_route_delete (no creation receipt in made/) which receives an
// unfinished operation_id persists a signed receipt in intents/deleting/ so:
//   - a repeat vpc_route_delete does not send a second DELETE and returns
//     deleting -> vpc_operation with the original operation_id;
//   - vpc_operation with done=true (success) retires the standalone receipt;
//   - vpc_operation with done=true and error (deleteRefused) retires the
//     standalone receipt so a subsequent vpc_route_delete can send a new DELETE;
//   - already_deleted while the standalone operation is still done=false returns
//     deleting with operation_id and keeps the receipt intact until completion.
func TestVpcRouteDelete_StandaloneOperationReceiptLifecycle(t *testing.T) {
	routeList := "/v1/vpcs/" + faultVPC + "/routes/static"

	t.Run("repeat_pending_sends_one_delete_and_succeeds_via_vpc_operation", func(t *testing.T) {
		const opID = "00000000-0000-4000-8000-00000000e101"
		var mu sync.Mutex
		deletes := 0
		opGets := 0
		opDone := false
		visible := true
		api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			mu.Lock()
			defer mu.Unlock()
			switch {
			case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/"+faultVPC:
				fmt.Fprintf(rec, `{"id":%q,"projectId":%q}`, faultVPC, raProject)
			case req.Method == http.MethodGet && req.URL.Path == routeList:
				if visible {
					fmt.Fprintf(rec, `{"routes":[{"id":%q,"subnet":"192.0.2.0/24"}]}`, resMine)
				} else {
					io.WriteString(rec, `{"routes":[]}`)
				}
			case req.Method == http.MethodDelete && req.URL.Path == routeList+"/"+resMine:
				deletes++
				fmt.Fprintf(rec, `{"id":%q,"done":false,"resourceId":%q}`, opID, resMine)
			case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/operations/"+opID:
				opGets++
				fmt.Fprintf(rec, `{"id":%q,"done":%t,"resourceId":%q}`, opID, opDone, resMine)
			default:
				http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
			}
			return rec.Result(), nil
		})

		r := waitingRegistry(t, api)
		root, _ := r.stateDir()
		delArgs := map[string]any{"vpc_id": faultVPC, "route_id": resMine, "confirmed": true}

		// First call: sends 1 DELETE and persists standalone receipt in deleting/.
		m, text, isErr := callNamed(t, r, "vpc_route_delete", delArgs)
		if isErr || deletes != 1 {
			t.Fatalf("first vpc_route_delete: isErr=%v deletes=%d\n%s", isErr, deletes, text)
		}
		if madeFiles(t, r) != 0 {
			t.Fatalf("standalone delete polluted made/: %d files", madeFiles(t, r))
		}
		if m["operation_id"] != opID {
			t.Fatalf("first call operation_id = %v, want %q\n%s", m["operation_id"], opID, text)
		}
		assertNextStepAnswer(t, r, "vpc_route_delete", m, text, "deleting", "vpc_operation", "operation_id", opID, true)
		files, _ := filepath.Glob(filepath.Join(networkDeleteDir(root), "*.json"))
		if len(files) != 1 {
			t.Fatalf("expected 1 standalone delete receipt in deleting/, got %v", files)
		}

		// Repeat call while operation is still done=false: MUST NOT send a second DELETE.
		m, text, isErr = callNamed(t, r, "vpc_route_delete", delArgs)
		if isErr {
			t.Fatalf("repeat vpc_route_delete returned error: %s", text)
		}
		if deletes != 1 {
			t.Fatalf("repeat vpc_route_delete sent %d DELETEs, want strictly 1\n%s", deletes, text)
		}
		if opGets == 0 {
			t.Fatalf("repeat vpc_route_delete did not check operation %q before answering", opID)
		}
		if m["operation_id"] != opID {
			t.Fatalf("repeat call operation_id = %v, want %q\n%s", m["operation_id"], opID, text)
		}
		assertNextStepAnswer(t, r, "vpc_route_delete", m, text, "deleting", "vpc_operation", "operation_id", opID, true)
		files, _ = filepath.Glob(filepath.Join(networkDeleteDir(root), "*.json"))
		if len(files) != 1 {
			t.Fatalf("standalone delete receipt disappeared while operation still pending: %v", files)
		}

		// Once vpc_operation reports done=true (success) while the route still
		// appears in a lagging list, the standalone receipt keeps succeeded
		// evidence so a repeat vpc_route_delete sends NO second DELETE.
		mu.Lock()
		opDone = true
		mu.Unlock()
		if _, text, isErr := callNamed(t, r, "vpc_operation", map[string]any{"operation_id": opID}); isErr {
			t.Fatalf("vpc_operation failed: %s", text)
		}
		files, _ = filepath.Glob(filepath.Join(networkDeleteDir(root), "*.json"))
		if len(files) != 1 {
			t.Fatalf("standalone succeeded receipt dropped before lagging route list caught up: %v", files)
		}
		m, text, isErr = callNamed(t, r, "vpc_route_delete", delArgs)
		if isErr || deletes != 1 || m["status"] != "deleted" {
			t.Fatalf("repeat after succeeded vpc_operation while list lags: isErr=%v deletes=%d status=%v\n%s", isErr, deletes, m["status"], text)
		}

		// Once a fresh complete route list confirms the route is gone,
		// vpc_routes retires the succeeded standalone receipt.
		mu.Lock()
		visible = false
		mu.Unlock()
		if _, text, isErr := callNamed(t, r, "vpc_routes", map[string]any{"vpc_id": faultVPC}); isErr {
			t.Fatalf("vpc_routes failed: %s", text)
		}
		files, _ = filepath.Glob(filepath.Join(networkDeleteDir(root), "*.json"))
		if len(files) != 0 {
			t.Fatalf("standalone succeeded receipt stayed after fresh empty vpc_routes: %v", files)
		}
	})

	t.Run("refused_via_vpc_operation_and_repeat_allows_new_delete", func(t *testing.T) {
		const (
			op1 = "00000000-0000-4000-8000-00000000e201"
			op2 = "00000000-0000-4000-8000-00000000e202"
			op3 = "00000000-0000-4000-8000-00000000e203"
		)
		var mu sync.Mutex
		deletes := 0
		op1Refused := false
		op2Refused := false
		api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			mu.Lock()
			defer mu.Unlock()
			switch {
			case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/"+faultVPC:
				fmt.Fprintf(rec, `{"id":%q,"projectId":%q}`, faultVPC, raProject)
			case req.Method == http.MethodGet && req.URL.Path == routeList:
				fmt.Fprintf(rec, `{"routes":[{"id":%q,"subnet":"192.0.2.0/24"}]}`, resMine)
			case req.Method == http.MethodDelete && req.URL.Path == routeList+"/"+resMine:
				deletes++
				op := op1
				if deletes == 2 {
					op = op2
				} else if deletes >= 3 {
					op = op3
				}
				fmt.Fprintf(rec, `{"id":%q,"done":false,"resourceId":%q}`, op, resMine)
			case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/operations/"+op1:
				if op1Refused {
					fmt.Fprintf(rec, `{"id":%q,"done":true,"resourceId":%q,"error":{"code":9,"message":"route in use"}}`, op1, resMine)
				} else {
					fmt.Fprintf(rec, `{"id":%q,"done":false,"resourceId":%q}`, op1, resMine)
				}
			case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/operations/"+op2:
				if op2Refused {
					fmt.Fprintf(rec, `{"id":%q,"done":true,"resourceId":%q,"error":{"code":9,"message":"route still busy"}}`, op2, resMine)
				} else {
					fmt.Fprintf(rec, `{"id":%q,"done":false,"resourceId":%q}`, op2, resMine)
				}
			case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/operations/"+op3:
				fmt.Fprintf(rec, `{"id":%q,"done":false,"resourceId":%q}`, op3, resMine)
			default:
				http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
			}
			return rec.Result(), nil
		})

		r := waitingRegistry(t, api)
		root, _ := r.stateDir()
		delArgs := map[string]any{"vpc_id": faultVPC, "route_id": resMine, "confirmed": true}

		if _, text, isErr := callNamed(t, r, "vpc_route_delete", delArgs); isErr || deletes != 1 {
			t.Fatalf("first vpc_route_delete: isErr=%v deletes=%d\n%s", isErr, deletes, text)
		}
		files, _ := filepath.Glob(filepath.Join(networkDeleteDir(root), "*.json"))
		if len(files) != 1 {
			t.Fatalf("expected 1 standalone receipt after first DELETE, got %v", files)
		}

		// Operation 1 fails -> vpc_operation deletes the standalone receipt.
		mu.Lock()
		op1Refused = true
		mu.Unlock()
		if _, text, isErr := callNamed(t, r, "vpc_operation", map[string]any{"operation_id": op1}); isErr {
			t.Fatalf("vpc_operation refused call failed: %s", text)
		}
		files, _ = filepath.Glob(filepath.Join(networkDeleteDir(root), "*.json"))
		if len(files) != 0 {
			t.Fatalf("standalone receipt stayed after vpc_operation refused: %v", files)
		}

		// Retry after vpc_operation refusal sends a new DELETE (op2).
		m, text, isErr := callNamed(t, r, "vpc_route_delete", delArgs)
		if isErr || deletes != 2 || m["operation_id"] != op2 {
			t.Fatalf("retry after vpc_operation refusal: isErr=%v deletes=%d op=%v\n%s", isErr, deletes, m["operation_id"], text)
		}
		assertNextStepAnswer(t, r, "vpc_route_delete", m, text, "deleting", "vpc_operation", "operation_id", op2, true)

		// Operation 2 fails -> direct repeat vpc_route_delete detects refusal,
		// retires the old receipt, and sends a fresh DELETE (op3).
		mu.Lock()
		op2Refused = true
		mu.Unlock()
		m, text, isErr = callNamed(t, r, "vpc_route_delete", delArgs)
		if isErr || deletes != 3 || m["operation_id"] != op3 {
			t.Fatalf("direct retry after op2 refusal: isErr=%v deletes=%d op=%v\n%s", isErr, deletes, m["operation_id"], text)
		}
		assertNextStepAnswer(t, r, "vpc_route_delete", m, text, "deleting", "vpc_operation", "operation_id", op3, true)
	})

	t.Run("already_deleted_while_operation_pending_keeps_receipt_and_returns_deleting", func(t *testing.T) {
		const opID = "00000000-0000-4000-8000-00000000e301"
		var mu sync.Mutex
		deletes := 0
		visible := true
		opDone := false
		api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			mu.Lock()
			defer mu.Unlock()
			switch {
			case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/"+faultVPC:
				fmt.Fprintf(rec, `{"id":%q,"projectId":%q}`, faultVPC, raProject)
			case req.Method == http.MethodGet && req.URL.Path == routeList:
				if visible {
					fmt.Fprintf(rec, `{"routes":[{"id":%q,"subnet":"192.0.2.0/24"}]}`, resMine)
				} else {
					io.WriteString(rec, `{"routes":[]}`)
				}
			case req.Method == http.MethodDelete && req.URL.Path == routeList+"/"+resMine:
				deletes++
				fmt.Fprintf(rec, `{"id":%q,"done":false,"resourceId":%q}`, opID, resMine)
			case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/operations/"+opID:
				fmt.Fprintf(rec, `{"id":%q,"done":%t,"resourceId":%q}`, opID, opDone, resMine)
			default:
				http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
			}
			return rec.Result(), nil
		})

		r := waitingRegistry(t, api)
		root, _ := r.stateDir()
		delArgs := map[string]any{"vpc_id": faultVPC, "route_id": resMine, "confirmed": true}

		if _, text, isErr := callNamed(t, r, "vpc_route_delete", delArgs); isErr || deletes != 1 {
			t.Fatalf("first vpc_route_delete: isErr=%v deletes=%d\n%s", isErr, deletes, text)
		}

		// Route disappears from list while operation is still in progress.
		mu.Lock()
		visible = false
		mu.Unlock()

		// vpc_routes reconciliation must NOT remove an operation-tracked standalone receipt.
		if _, text, isErr := callNamed(t, r, "vpc_routes", map[string]any{"vpc_id": faultVPC}); isErr {
			t.Fatalf("vpc_routes failed: %s", text)
		}
		files, _ := filepath.Glob(filepath.Join(networkDeleteDir(root), "*.json"))
		if len(files) != 1 {
			t.Fatalf("vpc_routes prematurely removed operation-tracked standalone receipt: %v", files)
		}

		// already_deleted path checks the operation: still done=false -> returns deleting
		// with operation_id and keeps the receipt intact.
		m, text, isErr := callNamed(t, r, "vpc_route_delete", delArgs)
		if isErr || deletes != 1 {
			t.Fatalf("already_deleted while op pending: isErr=%v deletes=%d\n%s", isErr, deletes, text)
		}
		if m["operation_id"] != opID {
			t.Fatalf("already_deleted while op pending operation_id = %v, want %q\n%s", m["operation_id"], opID, text)
		}
		assertNextStepAnswer(t, r, "vpc_route_delete", m, text, "deleting", "vpc_operation", "operation_id", opID, true)
		files, _ = filepath.Glob(filepath.Join(networkDeleteDir(root), "*.json"))
		if len(files) != 1 {
			t.Fatalf("already_deleted prematurely removed standalone receipt while op pending: %v", files)
		}

		// Once operation finishes (done=true), already_deleted cleans up the receipt.
		mu.Lock()
		opDone = true
		mu.Unlock()
		m, text, isErr = callNamed(t, r, "vpc_route_delete", delArgs)
		if isErr || m["status"] != "already_deleted" || deletes != 1 {
			t.Fatalf("already_deleted after op done: isErr=%v status=%v deletes=%d\n%s", isErr, m["status"], deletes, text)
		}
		files, _ = filepath.Glob(filepath.Join(networkDeleteDir(root), "*.json"))
		if len(files) != 0 {
			t.Fatalf("standalone receipt stayed after already_deleted with op done=true: %v", files)
		}
	})

	t.Run("receipt_write_failure_with_operation_id_reports_vpc_operation_next_step", func(t *testing.T) {
		const opID = "00000000-0000-4000-8000-00000000e401"
		var deletes atomic.Int32
		var root string
		api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			switch {
			case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/"+faultVPC:
				fmt.Fprintf(rec, `{"id":%q,"projectId":%q}`, faultVPC, raProject)
			case req.Method == http.MethodGet && req.URL.Path == routeList:
				fmt.Fprintf(rec, `{"routes":[{"id":%q,"subnet":"192.0.2.0/24"}]}`, resMine)
			case req.Method == http.MethodDelete && req.URL.Path == routeList+"/"+resMine:
				deletes.Add(1)
				_ = os.RemoveAll(networkDeleteDir(root))
				_ = os.WriteFile(networkDeleteDir(root), []byte("blocker"), 0o600)
				fmt.Fprintf(rec, `{"id":%q,"done":false,"resourceId":%q}`, opID, resMine)
			default:
				http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
			}
			return rec.Result(), nil
		})

		r := waitingRegistry(t, api)
		root, _ = r.stateDir()
		delArgs := map[string]any{"vpc_id": faultVPC, "route_id": resMine, "confirmed": true}
		m, text, isErr := callNamed(t, r, "vpc_route_delete", delArgs)
		if !isErr || deletes.Load() != 1 {
			t.Fatalf("expected explicit error after receipt write failure (isErr=%v deletes=%d)\n%s", isErr, deletes.Load(), text)
		}
		if m["status"] != "deleting" || m["route_id"] != resMine || m["operation_id"] != opID || m["warning"] == nil || m["next_tool"] != "vpc_operation" {
			t.Fatalf("unexpected error payload after op_id receipt write failure: %s", text)
		}
		nextArgs, _ := m["next_args"].(map[string]any)
		if nextArgs["operation_id"] != opID {
			t.Fatalf("next_args missing operation_id %q: %v\n%s", opID, nextArgs, text)
		}
	})
}

// TestNextStep_LostCreateAllCallersProduceValidNextStep checks every tool that
// recovers through lostCreate against the real tool schema, ensuring every
// recovered creating answer carries a valid non-empty next_tool/next_args pair
// with no confirmed=true and proper _untrusted marking for cloud-returned IDs.
func TestNextStep_LostCreateAllCallersProduceValidNextStep(t *testing.T) {
	const sampleID = "00000000-0000-4000-8000-00000000aa01"
	const sampleParent = "00000000-0000-4000-8000-00000000bb01"
	r := newTestServer(t)

	cases := []struct {
		name          string
		tool          string
		itemID        string
		itemName      string
		getHint       string
		wantNextTool  string
		wantUntrusted bool
	}{
		{"ar_create", "ar_create", sampleID, "reg-1", "ar_get id", "ar_get", true},
		{"backup_create", "backup_create", sampleID, "bk-1", "backup_get backup_id", "backup_get", true},
		{"ca_deploy", "ca_deploy", sampleID, "app-1", "ca_get name", "ca_get", false},
		{"cert_import", "cert_import", sampleID, "cert-1", "cert_get id", "cert_get", true},
		{"cert_issue_le", "cert_issue_le", sampleID, "cert-le", "cert_get id", "cert_get", true},
		{"disk_create", "disk_create", sampleID, "disk-1", "disk_list", "disk_get", true},
		{"dns_record_create", "dns_record_create", sampleID, "www\x00a", "dns_records zone_id=" + sampleParent, "dns_record_get", true},
		{"dns_zone_create_public", "dns_zone_create", sampleID, "pub.example.", "dns_zone_get zone_id", "dns_zone_get", true},
		{"dns_zone_create_private", "dns_zone_create", sampleID, "priv.example.", "dns_zone_get zone_id type=private", "dns_zone_get", true},
		{"image_create", "image_create", sampleID, "img-1", "image_get id", "image_get", true},
		{"k8s_add_nodepool", "k8s_add_nodepool", sampleID, "np-1", "k8s_nodepools cluster_id=" + sampleParent, "k8s_nodepool_get", true},
		{"k8s_create", "k8s_create", sampleID, "k8s-1", "k8s_get cluster_id", "k8s_get", true},
		{"kafka_create", "kafka_create", sampleID, "kf-1", "kafka_get cluster_id", "kafka_get", true},
		{"lb_create", "lb_create", sampleID, "lb-1", "lb_get id", "lb_get", true},
		{"pg_backup_create", "pg_backup_create", sampleID, "pgb-1", "pg_backups cluster_id=" + sampleParent, "pg_backups", false},
		{"pg_create", "pg_create", sampleID, "pg-1", "pg_get id", "pg_get", true},
		{"redis_create", "redis_create", sampleID, "rd-1", "redis_get cluster_id", "redis_get", true},
		{"secret_create", "secret_create", sampleID, "app/db", "secret_get path", "secret_get", false},
		{"snat_create_uuid", "snat_create", sampleID, "gw-1", "snat_list", "snat_list", true},
		{"snat_create_non_uuid", "snat_create", "gw-opaque-1", "gw-1", "snat_list", "snat_list", false},
		{"subnet_create_uuid", "subnet_create", sampleID, "net-1", "list_subnets", "list_subnets", true},
		{"subnet_create_non_uuid", "subnet_create", "net-opaque-1", "net-1", "list_subnets", "list_subnets", false},
		{"tg_create", "tg_create", sampleID, "tg-1", "tg_list", "tg_get", true},
		{"vpc_create", "vpc_create", sampleID, "vpc-1", "vpc_list", "vpc_get", true},
		{"vpc_route_create", "vpc_route_create", sampleID, "10.99.0.0/24", "vpc_routes vpc_id=" + sampleParent, "vpc_routes", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			list := func(context.Context) ([]map[string]any, error) {
				return []map[string]any{{"id": tc.itemID, "name": tc.itemName, "status": "CREATING"}}, nil
			}
			raw, isErr := lostCreate(context.Background(), tc.tool, list, "resource", tc.itemName, nil, tc.getHint, io.ErrUnexpectedEOF)
			if isErr {
				t.Fatalf("lostCreate(%s) returned error: %s", tc.tool, raw)
			}
			var answer map[string]any
			if err := json.Unmarshal([]byte(raw), &answer); err != nil {
				t.Fatalf("unmarshal %s: %v\n%s", tc.tool, err, raw)
			}
			if answer["status"] != "creating" {
				t.Fatalf("%s status = %v, want creating\n%s", tc.tool, answer["status"], raw)
			}
			nextTool, _ := answer["next_tool"].(string)
			nextArgs, _ := answer["next_args"].(map[string]any)
			if nextTool != tc.wantNextTool {
				t.Fatalf("%s next_tool = %q, want %q\n%s", tc.tool, nextTool, tc.wantNextTool, raw)
			}
			if len(nextArgs) == 0 {
				t.Fatalf("%s emitted empty next_args for %s\n%s", tc.tool, nextTool, raw)
			}
			if confirmed, _ := nextArgs["confirmed"].(bool); confirmed {
				t.Fatalf("%s next_args carries confirmed=true\n%s", tc.tool, raw)
			}
			target, ok := r.Lookup(nextTool)
			if !ok {
				t.Fatalf("%s next_tool %q not found in registry", tc.tool, nextTool)
			}
			if target.Mutating {
				t.Fatalf("%s next_tool %q is mutating", tc.tool, nextTool)
			}
			if err := CheckArgs(target, maps.Clone(nextArgs)); err != nil {
				t.Fatalf("%s next_args %v failed CheckArgs(%s): %v", tc.tool, nextArgs, nextTool, err)
			}
			if req, ok := target.InputSchema["required"].([]string); ok {
				for _, k := range req {
					if v, exists := nextArgs[k]; !exists || v == nil || strings.TrimSpace(fmt.Sprint(v)) == "" {
						t.Fatalf("%s next_args missing required %q for %s: %v", tc.tool, k, nextTool, nextArgs)
					}
				}
			}
			u, _ := answer["_untrusted"].([]any)
			hasUntrusted := slices.Contains(u, any("next_args"))
			if tc.wantUntrusted && !hasUntrusted {
				t.Fatalf("%s next_args missing from _untrusted: %v\n%s", tc.tool, u, raw)
			}
		})
	}
}

// TestNextStep_RejectsPlaceholderAndNonUUIDIDs verifies that async tools
// reject placeholder/blank/control-char IDs ("<nil>", "null", "nil",
// "undefined", "   ", control chars) before publishing next_args or top-level
// operation_id/image_id, validate UUID format for image_create -> image_get,
// and require UUID operation_id for cert_operation and vpc_operation (falling
// back to callable read tools that pass CheckArgs for non-UUID operation IDs
// such as "op-123").
func TestNextStep_RejectsPlaceholderAndNonUUIDIDs(t *testing.T) {
	invalidIDs := []string{"<nil>", "null", "NULL", "nil", "undefined", "   ", "op\n1"}

	t.Run("cert_issue_le_rejects_placeholder_operation_ids", func(t *testing.T) {
		type badOpCase struct {
			name string
			body string
			leak string
		}
		cases := []badOpCase{
			{name: "empty", body: `{"id":"","done":false}`},
			{name: "omitted_id", body: `{"done":false}`},
		}
		for _, badID := range invalidIDs {
			cases = append(cases, badOpCase{
				name: fmt.Sprintf("%q", badID),
				body: fmt.Sprintf(`{"id":%q,"done":false}`, badID),
				leak: strings.TrimSpace(badID),
			})
		}
		for _, bound := range []bool{false, true} {
			mode := "unrestricted"
			if bound {
				mode = "project_bound"
			}
			t.Run(mode, func(t *testing.T) {
				for _, tc := range cases {
					t.Run(tc.name, func(t *testing.T) {
						faultToolsIsolate(t)
						var posts, opGets atomic.Int32
						api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							switch {
							case req.Method == http.MethodGet && req.URL.Path == "/v1/certificate":
								io.WriteString(rec, `{"certificates":[]}`)
							case req.Method == http.MethodPost && req.URL.Path == "/v1/certificate:issue_lenc_cert":
								posts.Add(1)
								io.WriteString(rec, tc.body)
							case strings.HasPrefix(req.URL.Path, "/v1/operation/"):
								opGets.Add(1)
								http.Error(rec, `{"message":"unexpected operation poll"}`, http.StatusBadRequest)
							default:
								http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
							}
							return rec.Result(), nil
						})
						newReg := func(stateDir string) *Registry {
							r := asyncReceiptRegistry(t, stateDir, raProject, "key-cert-badop", "secret-cert-badop", api)
							if bound {
								r.SetProjectBound()
								r.projects = projectscope.New([]string{raProject})
							}
							return r
						}
						stateDir := t.TempDir()
						r1 := newReg(stateDir)
						args := map[string]any{
							"name": "site-cert", "dns_names": []any{"site.example.com"}, "confirmed": true,
						}
						m, text, isErr := callNamed(t, r1, "cert_issue_le", args)
						if !isErr || m["reason"] != "API_ERROR" {
							t.Fatalf("cert_issue_le(%s/%s): want API_ERROR, got isErr=%v text=%s", mode, tc.name, isErr, text)
						}
						if m["status"] != "error" {
							t.Fatalf("cert_issue_le(%s/%s): want status=error, got status=%v: %s", mode, tc.name, m["status"], text)
						}
						if m["next_tool"] != "cert_list" {
							t.Fatalf("cert_issue_le(%s/%s): next_tool=%v, want cert_list: %s", mode, tc.name, m["next_tool"], text)
						}
						nextArgs, _ := m["next_args"].(map[string]any)
						if nextArgs["name"] != "site-cert" {
							t.Fatalf("cert_issue_le(%s/%s): next_args=%v, want name=site-cert: %s", mode, tc.name, nextArgs, text)
						}
						if _, hasConfirmed := nextArgs["confirmed"]; hasConfirmed {
							t.Fatalf("cert_issue_le(%s/%s): next_args contains confirmed: %s", mode, tc.name, text)
						}
						if tc.leak != "" && strings.Contains(text, tc.leak) {
							t.Fatalf("cert_issue_le(%s/%s): leaked placeholder ID %q: %s", mode, tc.name, tc.leak, text)
						}
						tl, ok := r1.Lookup("cert_list")
						if !ok {
							t.Fatal("missing cert_list tool")
						}
						if err := CheckArgs(tl, maps.Clone(nextArgs)); err != nil {
							t.Fatalf("cert_issue_le(%s/%s): CheckArgs(cert_list, %v) failed: %v", mode, tc.name, nextArgs, err)
						}
						if _, listText, listErr := callNamed(t, r1, "cert_list", maps.Clone(nextArgs)); listErr {
							t.Fatalf("cert_issue_le(%s/%s): cert_list(%v) failed: %s", mode, tc.name, nextArgs, listText)
						}
						open := intent.Pending(intent.Dir(stateDir))
						if len(open) != 1 || !open[0].Sent {
							t.Fatalf("cert_issue_le(%s/%s): expected 1 sent intent preserved, got %+v", mode, tc.name, open)
						}
						if posts.Load() != 1 || opGets.Load() != 0 {
							t.Fatalf("cert_issue_le(%s/%s): posts=%d opGets=%d, want 1 and 0", mode, tc.name, posts.Load(), opGets.Load())
						}

						// Restarted registry repeat while list is still empty must send 0 second POSTs.
						r2 := newReg(stateDir)
						repMap, repText, repErr := callNamed(t, r2, "cert_issue_le", args)
						if !repErr || repMap["status"] != "confirmation_required" || repMap["next_tool"] != "cert_list" {
							t.Fatalf("restarted repeat cert_issue_le(%s/%s): isErr=%v text=%s", mode, tc.name, repErr, repText)
						}
						repNext, _ := repMap["next_args"].(map[string]any)
						if repNext["name"] != "site-cert" {
							t.Fatalf("restarted repeat next_args=%v, want name=site-cert: %s", repNext, repText)
						}
						if err := CheckArgs(tl, maps.Clone(repNext)); err != nil {
							t.Fatalf("restarted repeat CheckArgs(cert_list, %v) failed: %v", repNext, err)
						}
						if _, listText, listErr := callNamed(t, r2, "cert_list", maps.Clone(repNext)); listErr {
							t.Fatalf("restarted repeat cert_list(%v) failed: %s", repNext, listText)
						}
						if posts.Load() != 1 || opGets.Load() != 0 {
							t.Fatalf("restarted repeat(%s/%s): posts=%d opGets=%d, want 1 and 0", mode, tc.name, posts.Load(), opGets.Load())
						}
					})
				}
			})
		}
	})

	t.Run("cert_renew_rejects_placeholder_operation_ids_and_falls_back_safely", func(t *testing.T) {
		for _, badID := range invalidIDs {
			t.Run(fmt.Sprintf("uuid_cert_%q", badID), func(t *testing.T) {
				faultToolsIsolate(t)
				r := apiFakeRegistry(t, &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
					if req.Method == http.MethodPost && req.URL.Path == "/v1/certificate/"+resMine+":renew" {
						fmt.Fprintf(w, `{"id":%q,"done":false}`, badID)
						return true
					}
					return false
				}})
				m, text, isErr := callNamed(t, r, "cert_renew", map[string]any{
					"certificate_id": resMine, "confirmed": true,
				})
				if isErr {
					t.Fatalf("cert_renew(%q) returned error: %s", badID, text)
				}
				assertNextStepAnswer(t, r, "cert_renew", m, text, "renewing", "cert_get", "id", resMine, false)
				if opObj, _ := m["operation"].(map[string]any); opObj["id"] != nil {
					t.Fatalf("cert_renew(%q) kept bogus operation.id=%v: %s", badID, opObj["id"], text)
				}
				tl, _ := r.Lookup("cert_get")
				if err := CheckArgs(tl, maps.Clone(m["next_args"].(map[string]any))); err != nil {
					t.Fatalf("cert_renew(%q) next_args fail cert_get CheckArgs: %v", badID, err)
				}
			})
		}

		t.Run("invalid_certificate_id_rejected_before_http", func(t *testing.T) {
			rejectedIDs := append(slices.Clone(invalidIDs), "cert-opaque-1", "  "+resMine+"  ")
			for _, mode := range []string{"unrestricted", "project_bound"} {
				t.Run(mode, func(t *testing.T) {
					for _, badID := range rejectedIDs {
						for _, confirmed := range []bool{false, true} {
							t.Run(fmt.Sprintf("%q_confirmed_%v", badID, confirmed), func(t *testing.T) {
								faultToolsIsolate(t)
								f := &apiFake{}
								r := apiFakeRegistry(t, f)
								if mode == "project_bound" {
									r.SetProjectPolicy(projectscope.New([]string{dbaasProject}))
								}
								m, text, isErr := callNamed(t, r, "cert_renew", map[string]any{
									"certificate_id": badID, "confirmed": confirmed,
								})
								if !isErr || m["reason"] != "USAGE" {
									t.Fatalf("cert_renew(%s, certificate_id=%q, confirmed=%v): want USAGE error, got isErr=%v text=%s", mode, badID, confirmed, isErr, text)
								}
								if f.count() != 0 {
									t.Fatalf("cert_renew(%s, certificate_id=%q, confirmed=%v) made HTTP requests before refusal: %v", mode, badID, confirmed, f.calls)
								}
								if m["status"] == "confirmation_required" || m["next_tool"] != nil || m["next_args"] != nil {
									t.Fatalf("cert_renew(%s, certificate_id=%q, confirmed=%v) returned preview or next step: %s", mode, badID, confirmed, text)
								}
							})
						}
					}
				})
			}
		})

		t.Run("project_bound_valid_uuid_falls_back_to_cert_get", func(t *testing.T) {
			faultToolsIsolate(t)
			var gets, renews []string
			r := apiFakeRegistry(t, &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
				switch {
				case req.Method == http.MethodGet && req.URL.Path == "/v1/certificate/"+resMine:
					gets = append(gets, req.URL.Path)
					fmt.Fprintf(w, `{"id":%q,"projectId":%q}`, resMine, dbaasProject)
					return true
				case req.Method == http.MethodPost && req.URL.Path == "/v1/certificate/"+resMine+":renew":
					renews = append(renews, req.URL.Path)
					fmt.Fprintf(w, `{"id":"null","done":false}`)
					return true
				}
				return false
			}})
			r.SetProjectPolicy(projectscope.New([]string{dbaasProject}))
			m, text, isErr := callNamed(t, r, "cert_renew", map[string]any{
				"certificate_id": resMine, "confirmed": true,
			})
			if isErr {
				t.Fatalf("project-bound cert_renew failed: %s", text)
			}
			if len(gets) != 1 || len(renews) != 1 {
				t.Fatalf("expected 1 ownership GET and 1 renew POST, got gets=%v renews=%v", gets, renews)
			}
			assertNextStepAnswer(t, r, "cert_renew", m, text, "renewing", "cert_get", "id", resMine, false)
			tl, _ := r.Lookup("cert_get")
			if err := CheckArgs(tl, maps.Clone(m["next_args"].(map[string]any))); err != nil {
				t.Fatalf("project-bound cert_renew next_args fail cert_get CheckArgs: %v", err)
			}
		})
	})

	t.Run("vpc_route_delete_rejects_placeholder_operation_ids", func(t *testing.T) {
		routeList := "/v1/vpcs/" + faultVPC + "/routes/static"
		for _, badID := range invalidIDs {
			t.Run(fmt.Sprintf("%q", badID), func(t *testing.T) {
				faultToolsIsolate(t)
				r := apiFakeRegistry(t, &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
					switch {
					case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/"+faultVPC:
						fmt.Fprintf(w, `{"id":%q,"projectId":%q}`, faultVPC, dbaasProject)
					case req.Method == http.MethodGet && req.URL.Path == routeList:
						fmt.Fprintf(w, `{"routes":[{"id":%q,"subnet":"198.51.100.0/24"}]}`, resMine)
					case req.Method == http.MethodDelete && req.URL.Path == routeList+"/"+resMine:
						fmt.Fprintf(w, `{"id":%q,"done":false}`, badID)
					default:
						return false
					}
					return true
				}})
				m, text, isErr := callNamed(t, r, "vpc_route_delete", map[string]any{
					"vpc_id": faultVPC, "route_id": resMine, "confirmed": true,
				})
				if isErr {
					t.Fatalf("vpc_route_delete(%q) returned error: %s", badID, text)
				}
				assertNextStepAnswer(t, r, "vpc_route_delete", m, text, "deleting", "vpc_routes", "vpc_id", faultVPC, true)
				if opID, _ := m["operation_id"].(string); opID != "" {
					t.Fatalf("vpc_route_delete(%q) kept operation_id=%q: %s", badID, opID, text)
				}
				tl, _ := r.Lookup("vpc_routes")
				if err := CheckArgs(tl, maps.Clone(m["next_args"].(map[string]any))); err != nil {
					t.Fatalf("vpc_route_delete(%q) next_args fail vpc_routes CheckArgs: %v", badID, err)
				}
			})
		}
	})

	t.Run("ca_deploy_rejects_placeholder_operation_ids", func(t *testing.T) {
		for _, badID := range []string{"<nil>", "null", "NULL", "nil", "undefined", "   "} {
			t.Run(fmt.Sprintf("%q", badID), func(t *testing.T) {
				faultToolsIsolate(t)
				r := apiFakeRegistry(t, &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
					switch {
					case req.Method == http.MethodPost && req.URL.Path == "/v2/containers":
						fmt.Fprintf(w, `{"id":%q,"done":false}`, badID)
					case req.Method == http.MethodGet && req.URL.Path == "/v2/containers":
						io.WriteString(w, `{"data":[]}`)
					default:
						return false
					}
					return true
				}})
				m, text, isErr := callNamed(t, r, "ca_deploy", map[string]any{
					"name": "web-app", "image": "nginx:1.27", "confirmed": true,
				})
				if !isErr || m["reason"] != "API_ERROR" {
					t.Fatalf("ca_deploy(%q): want API_ERROR, got isErr=%v text=%s", badID, isErr, text)
				}
				if m["operation_id"] != nil || m["status"] == "deploying" {
					t.Fatalf("ca_deploy(%q) accepted invalid operation_id: %s", badID, text)
				}
			})
		}
	})

	t.Run("image_create_rejects_placeholders_and_non_uuid_ids", func(t *testing.T) {
		badImageIDs := append(slices.Clone(invalidIDs), "qa-op-17", "123")
		for _, badID := range badImageIDs {
			t.Run("not_in_list_"+fmt.Sprintf("%q", badID), func(t *testing.T) {
				faultToolsIsolate(t)
				r := apiFakeRegistry(t, &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
					switch {
					case req.Method == http.MethodPost && req.URL.Path == "/api/v1/images":
						fmt.Fprintf(w, `{"id":%q,"name":"app-img","status":"building"}`, badID)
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
				if !isErr || m["reason"] != "API_ERROR" {
					t.Fatalf("image_create(%q): want API_ERROR when list empty, got isErr=%v text=%s", badID, isErr, text)
				}
				if m["next_tool"] == "image_get" || m["status"] == "building" {
					t.Fatalf("image_create(%q) emitted broken image_get/building: %s", badID, text)
				}
			})
		}

		// When the list also carries a non-UUID id ("qa-op-17" or "123"),
		// lostCreate must fall back to image_list with valid filter args
		// rather than emitting image_get(image_id=<non-uuid>).
		for _, nonUUID := range []string{"qa-op-17", "123"} {
			t.Run("listed_non_uuid_falls_back_to_image_list_"+nonUUID, func(t *testing.T) {
				faultToolsIsolate(t)
				posted := false
				r := apiFakeRegistry(t, &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
					switch {
					case req.Method == http.MethodPost && req.URL.Path == "/api/v1/images":
						posted = true
						fmt.Fprintf(w, `{"id":%q,"name":"app-img","status":"building"}`, nonUUID)
					case req.Method == http.MethodGet && req.URL.Path == "/api/v1/images":
						if posted {
							fmt.Fprintf(w, `{"items":[{"id":%q,"name":"app-img","type":"private","status":"building"}],"total":1}`, nonUUID)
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
					t.Fatalf("image_create(%q) returned unexpected error: %s", nonUUID, text)
				}
				if m["next_tool"] == "image_get" {
					t.Fatalf("image_create(%q) must not emit image_get with non-UUID id: %s", nonUUID, text)
				}
				assertNextStepAnswer(t, r, "image_create", m, text, "creating", "image_list", "query", "app-img", false)
				tl, _ := r.Lookup("image_list")
				nextArgs := maps.Clone(m["next_args"].(map[string]any))
				if err := CheckArgs(tl, nextArgs); err != nil {
					t.Fatalf("image_create(%q) fallback next_args fail image_list CheckArgs: %v", nonUUID, err)
				}
				// Execute the emitted next_tool with next_args to verify it never fails with USAGE.
				nextResp, nextErr := tl.Handler(context.Background(), nextArgs)
				if nextErr {
					t.Fatalf("image_list(%v) returned error: %s", nextArgs, nextResp)
				}
			})
		}
	})

	t.Run("cert_and_vpc_operation_id_uuid_contract_and_callable_fallbacks", func(t *testing.T) {
		const (
			certUUID   = "00000000-0000-4000-8000-00000000c111"
			issueOpID  = "00000000-0000-4000-8000-00000000c222"
			renewOpID  = "00000000-0000-4000-8000-00000000c333"
			deleteOpID = "00000000-0000-4000-8000-00000000d444"
		)
		routeList := "/v1/vpcs/" + faultVPC + "/routes/static"

		newReg := func(t *testing.T, stateDir string, bound bool, api http.RoundTripper) *Registry {
			t.Helper()
			r := asyncReceiptRegistry(t, stateDir, raProject, "key-uuid", "secret-uuid", api)
			if bound {
				r.SetProjectBound()
				r.projects = projectscope.New([]string{raProject})
			}
			return r
		}

		invokeNextStep := func(t *testing.T, r *Registry, sourceTool string, m map[string]any) {
			t.Helper()
			nextTool, _ := m["next_tool"].(string)
			nextArgs, _ := m["next_args"].(map[string]any)
			followMap, followText, followErr := callNamed(t, r, nextTool, maps.Clone(nextArgs))
			if followErr {
				t.Fatalf("%s -> %s(%v) failed (reason=%v): %s", sourceTool, nextTool, nextArgs, followMap["reason"], followText)
			}
		}

		for _, bound := range []bool{false, true} {
			mode := "unrestricted"
			if bound {
				mode = "project_bound"
			}
			t.Run(mode, func(t *testing.T) {
				// 1 & 2. Valid UUID and whitespace-padded UUID operation IDs across all 3 tools.
				for _, tc := range []struct {
					name      string
					issueRaw  string
					renewRaw  string
					deleteRaw string
				}{
					{"valid_uuid", issueOpID, renewOpID, deleteOpID},
					{"padded_uuid", "  " + issueOpID + "  ", "  " + renewOpID + "  ", "  " + deleteOpID + "  "},
				} {
					t.Run(tc.name, func(t *testing.T) {
						var issuePosts, renewPosts, routeDeletes atomic.Int32
						api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							switch {
							case req.Method == http.MethodGet && req.URL.Path == "/v1/certificate":
								io.WriteString(rec, `{"certificates":[]}`)
							case req.Method == http.MethodPost && req.URL.Path == "/v1/certificate:issue_lenc_cert":
								issuePosts.Add(1)
								fmt.Fprintf(rec, `{"id":%q,"done":false}`, tc.issueRaw)
							case req.Method == http.MethodGet && req.URL.Path == "/v1/operation/"+issueOpID:
								fmt.Fprintf(rec, `{"id":%q,"done":true}`, issueOpID)
							case req.Method == http.MethodGet && req.URL.Path == "/v1/certificate/"+resMine:
								fmt.Fprintf(rec, `{"id":%q,"projectId":%q,"name":"existing-cert"}`, resMine, raProject)
							case req.Method == http.MethodPost && req.URL.Path == "/v1/certificate/"+resMine+":renew":
								renewPosts.Add(1)
								fmt.Fprintf(rec, `{"id":%q,"done":false}`, tc.renewRaw)
							case req.Method == http.MethodGet && req.URL.Path == "/v1/operation/"+renewOpID:
								fmt.Fprintf(rec, `{"id":%q,"done":true}`, renewOpID)
							case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/"+faultVPC:
								fmt.Fprintf(rec, `{"id":%q,"projectId":%q}`, faultVPC, raProject)
							case req.Method == http.MethodGet && req.URL.Path == routeList:
								fmt.Fprintf(rec, `{"routes":[{"id":%q,"subnet":"198.51.100.0/24"}]}`, resMine)
							case req.Method == http.MethodDelete && req.URL.Path == routeList+"/"+resMine:
								routeDeletes.Add(1)
								fmt.Fprintf(rec, `{"id":%q,"done":false,"resourceId":%q}`, tc.deleteRaw, resMine)
							case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/operations/"+deleteOpID:
								fmt.Fprintf(rec, `{"id":%q,"done":true,"resourceId":%q}`, deleteOpID, resMine)
							default:
								http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
							}
							return rec.Result(), nil
						})
						r := newReg(t, t.TempDir(), bound, api)

						m1, text1, err1 := callNamed(t, r, "cert_issue_le", map[string]any{
							"name": "site-cert", "dns_names": []any{"site.example.com"}, "confirmed": true,
						})
						if err1 {
							t.Fatalf("cert_issue_le(%s) failed: %s", tc.name, text1)
						}
						assertNextStepAnswer(t, r, "cert_issue_le", m1, text1, "issuing", "cert_operation", "operation_id", issueOpID, true)
						if opObj, _ := m1["operation"].(map[string]any); opObj["id"] != issueOpID {
							t.Errorf("cert_issue_le(%s) operation.id = %v, want %q", tc.name, opObj["id"], issueOpID)
						}
						invokeNextStep(t, r, "cert_issue_le", m1)
						if issuePosts.Load() != 1 {
							t.Fatalf("cert_issue_le(%s) sent %d POSTs, want 1", tc.name, issuePosts.Load())
						}

						m2, text2, err2 := callNamed(t, r, "cert_renew", map[string]any{
							"certificate_id": resMine, "confirmed": true,
						})
						if err2 {
							t.Fatalf("cert_renew(%s) failed: %s", tc.name, text2)
						}
						assertNextStepAnswer(t, r, "cert_renew", m2, text2, "renewing", "cert_operation", "operation_id", renewOpID, true)
						if opObj, _ := m2["operation"].(map[string]any); opObj["id"] != renewOpID {
							t.Errorf("cert_renew(%s) operation.id = %v, want %q", tc.name, opObj["id"], renewOpID)
						}
						invokeNextStep(t, r, "cert_renew", m2)
						if renewPosts.Load() != 1 {
							t.Fatalf("cert_renew(%s) sent %d POSTs, want 1", tc.name, renewPosts.Load())
						}

						m3, text3, err3 := callNamed(t, r, "vpc_route_delete", map[string]any{
							"vpc_id": faultVPC, "route_id": resMine, "confirmed": true,
						})
						if err3 {
							t.Fatalf("vpc_route_delete(%s) failed: %s", tc.name, text3)
						}
						assertNextStepAnswer(t, r, "vpc_route_delete", m3, text3, "deleting", "vpc_operation", "operation_id", deleteOpID, true)
						if m3["operation_id"] != deleteOpID {
							t.Errorf("vpc_route_delete(%s) operation_id = %v, want %q", tc.name, m3["operation_id"], deleteOpID)
						}
						invokeNextStep(t, r, "vpc_route_delete", m3)
						if routeDeletes.Load() != 1 {
							t.Fatalf("vpc_route_delete(%s) sent %d DELETEs, want 1", tc.name, routeDeletes.Load())
						}
					})
				}

				// 3. Non-UUID ("op-123"), empty, and placeholder operation IDs:
				// never emit cert_operation/vpc_operation; emit callable fallback reads with 0 extra writes.
				t.Run("non_uuid_op_123_falls_back_to_callable_reads_and_blocks_repeat_writes", func(t *testing.T) {
					const nonUUIDOp = "op-123"
					for _, listMode := range []string{"unlisted", "listed_uuid_cert", "listed_non_uuid_cert"} {
						t.Run("cert_issue_le_"+listMode, func(t *testing.T) {
							var mu sync.Mutex
							posts := 0
							opGets := 0
							posted := false
							showListed := true
							api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
								rec := httptest.NewRecorder()
								rec.Header().Set("Content-Type", "application/json")
								mu.Lock()
								defer mu.Unlock()
								switch {
								case req.Method == http.MethodGet && req.URL.Path == "/v1/certificate":
									if posted && showListed {
										switch listMode {
										case "listed_uuid_cert":
											fmt.Fprintf(rec, `{"certificates":[{"id":%q,"name":"site-cert","status":"PENDING"}]}`, certUUID)
										case "listed_non_uuid_cert":
											io.WriteString(rec, `{"certificates":[{"id":"cert-opaque-1","name":"site-cert","status":"PENDING"}]}`)
										default:
											io.WriteString(rec, `{"certificates":[]}`)
										}
									} else {
										io.WriteString(rec, `{"certificates":[]}`)
									}
								case req.Method == http.MethodGet && req.URL.Path == "/v1/certificate/"+certUUID:
									fmt.Fprintf(rec, `{"id":%q,"projectId":%q,"name":"site-cert","status":"PENDING"}`, certUUID, raProject)
								case req.Method == http.MethodPost && req.URL.Path == "/v1/certificate:issue_lenc_cert":
									posts++
									posted = true
									fmt.Fprintf(rec, `{"id":%q,"done":false}`, nonUUIDOp)
								case strings.HasPrefix(req.URL.Path, "/v1/operation/"):
									opGets++
									http.Error(rec, `{"message":"unexpected operation poll"}`, http.StatusBadRequest)
								default:
									http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
								}
								return rec.Result(), nil
							})

							stateDir := t.TempDir()
							r1 := newReg(t, stateDir, bound, api)
							args := map[string]any{"name": "site-cert", "dns_names": []any{"site.example.com"}, "confirmed": true}
							m, text, isErr := callNamed(t, r1, "cert_issue_le", args)
							if isErr {
								t.Fatalf("cert_issue_le(%s) failed: %s", listMode, text)
							}
							if opObj, _ := m["operation"].(map[string]any); opObj["id"] != nil {
								t.Fatalf("cert_issue_le(%s) leaked non-UUID operation.id=%v: %s", listMode, opObj["id"], text)
							}
							if strings.Contains(text, nonUUIDOp) {
								t.Fatalf("cert_issue_le(%s) leaked %q in answer: %s", listMode, nonUUIDOp, text)
							}
							if listMode == "listed_uuid_cert" {
								assertNextStepAnswer(t, r1, "cert_issue_le", m, text, "issuing", "cert_get", "id", certUUID, true)
							} else {
								assertNextStepAnswer(t, r1, "cert_issue_le", m, text, "issuing", "cert_list", "name", "site-cert", false)
							}
							invokeNextStep(t, r1, "cert_issue_le", m)
							if posts != 1 || opGets != 0 || madeFiles(t, r1) != 1 {
								t.Fatalf("after first call + next_step: posts=%d opGets=%d madeFiles=%d", posts, opGets, madeFiles(t, r1))
							}

							// Simulate restart + empty list: confirmed repeat must send 0 extra POSTs
							// and return a callable cert_list next step.
							mu.Lock()
							showListed = false
							mu.Unlock()
							r2 := newReg(t, stateDir, bound, api)
							repMap, repText, repErr := callNamed(t, r2, "cert_issue_le", args)
							if repErr {
								t.Fatalf("restarted repeat cert_issue_le(%s) failed: %s", listMode, repText)
							}
							assertNextStepAnswer(t, r2, "cert_issue_le", repMap, repText, "waiting", "cert_list", "name", "site-cert", false)
							invokeNextStep(t, r2, "cert_issue_le", repMap)
							if posts != 1 || opGets != 0 {
								t.Fatalf("restarted repeat(%s): posts=%d opGets=%d, want 1 and 0", listMode, posts, opGets)
							}
						})
					}

					t.Run("cert_renew_op_123_and_empty_fall_back_to_cert_get", func(t *testing.T) {
						for _, rawOp := range []string{nonUUIDOp, "", "null"} {
							t.Run(fmt.Sprintf("%q", rawOp), func(t *testing.T) {
								var posts, opGets atomic.Int32
								api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
									rec := httptest.NewRecorder()
									rec.Header().Set("Content-Type", "application/json")
									switch {
									case req.Method == http.MethodGet && req.URL.Path == "/v1/certificate/"+resMine:
										fmt.Fprintf(rec, `{"id":%q,"projectId":%q,"name":"existing-cert","status":"ACTIVE"}`, resMine, raProject)
									case req.Method == http.MethodPost && req.URL.Path == "/v1/certificate/"+resMine+":renew":
										posts.Add(1)
										fmt.Fprintf(rec, `{"id":%q,"done":false}`, rawOp)
									case strings.HasPrefix(req.URL.Path, "/v1/operation/"):
										opGets.Add(1)
										http.Error(rec, `{"message":"unexpected operation poll"}`, http.StatusBadRequest)
									default:
										http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
									}
									return rec.Result(), nil
								})
								r := newReg(t, t.TempDir(), bound, api)
								m, text, isErr := callNamed(t, r, "cert_renew", map[string]any{
									"certificate_id": resMine, "confirmed": true,
								})
								if isErr {
									t.Fatalf("cert_renew(%q) failed: %s", rawOp, text)
								}
								if opObj, _ := m["operation"].(map[string]any); opObj["id"] != nil {
									t.Fatalf("cert_renew(%q) kept non-UUID operation.id=%v: %s", rawOp, opObj["id"], text)
								}
								assertNextStepAnswer(t, r, "cert_renew", m, text, "renewing", "cert_get", "id", resMine, false)
								invokeNextStep(t, r, "cert_renew", m)
								if posts.Load() != 1 || opGets.Load() != 0 {
									t.Fatalf("cert_renew(%q): posts=%d opGets=%d, want 1 and 0", rawOp, posts.Load(), opGets.Load())
								}
							})
						}
					})

					t.Run("vpc_route_delete_checks_operation_id_across_restart", func(t *testing.T) {
						for _, rawOp := range []string{nonUUIDOp, "", "null"} {
							t.Run(fmt.Sprintf("%q", rawOp), func(t *testing.T) {
								var mu sync.Mutex
								deletes := 0
								opGets := 0
								visible := true
								api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
									rec := httptest.NewRecorder()
									rec.Header().Set("Content-Type", "application/json")
									mu.Lock()
									defer mu.Unlock()
									switch {
									case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/"+faultVPC:
										fmt.Fprintf(rec, `{"id":%q,"projectId":%q}`, faultVPC, raProject)
									case req.Method == http.MethodGet && req.URL.Path == routeList:
										if visible {
											fmt.Fprintf(rec, `{"routes":[{"id":%q,"subnet":"198.51.100.0/24"}]}`, resMine)
										} else {
											io.WriteString(rec, `{"routes":[]}`)
										}
									case req.Method == http.MethodDelete && req.URL.Path == routeList+"/"+resMine:
										deletes++
										fmt.Fprintf(rec, `{"id":%q,"done":false}`, rawOp)
									case strings.HasPrefix(req.URL.Path, "/v1/vpcs/operations/"):
										opGets++
										http.Error(rec, `{"message":"unexpected operation poll"}`, http.StatusBadRequest)
									default:
										http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
									}
									return rec.Result(), nil
								})
								stateDir := t.TempDir()
								delArgs := map[string]any{"vpc_id": faultVPC, "route_id": resMine, "confirmed": true}
								r1 := newReg(t, stateDir, bound, api)
								m1, text1, err1 := callNamed(t, r1, "vpc_route_delete", delArgs)
								wantStatus := "deleting"
								if rawOp == "" {
									wantStatus = "error"
									pending := intent.Pending(intent.Dir(stateDir))
									if !err1 || m1["reason"] != "API_ERROR" || !answerOutcomeUnknown(text1) || len(pending) != 1 || !pending[0].Sent {
										t.Fatalf("expected unknown outcome with a sent receipt: %s", text1)
									}
								} else if err1 {
									t.Fatalf("vpc_route_delete(%q) failed: %s", rawOp, text1)
								}
								if opID, _ := m1["operation_id"].(string); opID != "" {
									t.Fatalf("vpc_route_delete(%q) leaked operation_id=%q: %s", rawOp, opID, text1)
								}
								assertNextStepAnswer(t, r1, "vpc_route_delete", m1, text1, wantStatus, "vpc_routes", "vpc_id", faultVPC, true)
								invokeNextStep(t, r1, "vpc_route_delete", m1)
								if deletes != 1 || opGets != 0 {
									t.Fatalf("after first call + next_step: deletes=%d opGets=%d, want 1 and 0", deletes, opGets)
								}

								// Restarted registry repeat while route is still listed: 0 extra DELETEs.
								r2 := newReg(t, stateDir, bound, api)
								m2, text2, err2 := callNamed(t, r2, "vpc_route_delete", delArgs)
								if err2 {
									t.Fatalf("restarted repeat vpc_route_delete(%q) failed: %s", rawOp, text2)
								}
								if opID, _ := m2["operation_id"].(string); opID != "" {
									t.Fatalf("restarted repeat vpc_route_delete(%q) leaked operation_id=%q: %s", rawOp, opID, text2)
								}
								assertNextStepAnswer(t, r2, "vpc_route_delete", m2, text2, "deleting", "vpc_routes", "vpc_id", faultVPC, true)
								invokeNextStep(t, r2, "vpc_route_delete", m2)
								if deletes != 1 || opGets != 0 {
									t.Fatalf("restarted repeat(%q): deletes=%d opGets=%d, want 1 and 0", rawOp, deletes, opGets)
								}

								// Once route disappears, repeat sends 0 extra DELETEs.
								// Unrestricted returns already_deleted; project_bound returns NOT_FOUND.
								mu.Lock()
								visible = false
								mu.Unlock()
								m3, text3, err3 := callNamed(t, r2, "vpc_route_delete", delArgs)
								if bound {
									if !err3 || m3["reason"] != "NOT_FOUND" || deletes != 1 || opGets != 0 {
										t.Fatalf("project_bound after route gone(%q): err=%v reason=%v deletes=%d opGets=%d\n%s", rawOp, err3, m3["reason"], deletes, opGets, text3)
									}
									// Fresh empty vpc_routes retires the standalone receipt in project_bound mode too.
									if _, listText, listErr := callNamed(t, r2, "vpc_routes", map[string]any{"vpc_id": faultVPC}); listErr {
										t.Fatalf("vpc_routes after route gone(%q) failed: %s", rawOp, listText)
									}
								} else if err3 || m3["status"] != "already_deleted" || deletes != 1 || opGets != 0 {
									t.Fatalf("after route gone(%q): err=%v status=%v deletes=%d opGets=%d\n%s", rawOp, err3, m3["status"], deletes, opGets, text3)
								}
								left, _ := filepath.Glob(filepath.Join(networkDeleteDir(stateDir), "*.json"))
								if len(left) != 0 {
									t.Fatalf("standalone receipt stayed after route gone(%q): %v", rawOp, left)
								}
							})
						}
					})
				})

				// 4. Legacy receipts on disk with non-UUID operation_id ("op-123")
				// must never poll *_operation with "op-123", must emit callable
				// fallbacks passing CheckArgs, and must block duplicate writes.
				t.Run("legacy_non_uuid_receipts_fall_back_safely_with_zero_writes", func(t *testing.T) {
					const legacyOp = "op-123"

					t.Run("cert_issue_le_legacy_made_receipt", func(t *testing.T) {
						var posts, opGets atomic.Int32
						api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							switch {
							case req.Method == http.MethodGet && req.URL.Path == "/v1/certificate":
								io.WriteString(rec, `{"certificates":[]}`)
							case req.Method == http.MethodPost && req.URL.Path == "/v1/certificate:issue_lenc_cert":
								posts.Add(1)
								fmt.Fprintf(rec, `{"id":%q,"done":false}`, issueOpID)
							case strings.HasPrefix(req.URL.Path, "/v1/operation/"):
								opGets.Add(1)
								http.Error(rec, `{"message":"unexpected operation poll"}`, http.StatusBadRequest)
							default:
								http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
							}
							return rec.Result(), nil
						})
						stateDir := t.TempDir()
						r := newReg(t, stateDir, bound, api)
						args := map[string]any{"name": "site-cert", "dns_names": []any{"site.example.com"}, "confirmed": true}
						resource, target, err := r.resourceOf(context.Background(), "cert_issue_le", args)
						if err != nil {
							t.Fatal(err)
						}
						eng, err := r.engineOfCall(args)
						if err != nil {
							t.Fatal(err)
						}
						mc := madeCall{
							Tool:           "cert_issue_le",
							Name:           resource,
							Target:         target,
							ProjectID:      raProject,
							Key:            eng.Maker(),
							KeyFingerprint: makerFingerprint(eng),
							OperationID:    legacyOp,
							Next:           "cert_operation",
							NextArgs:       map[string]any{"operation_id": legacyOp, "wait_seconds": opWaitMaxSeconds},
							StartedAt:      clock.Now().UTC(),
						}
						mc.OperationMAC = mc.operationMAC(eng)
						dir := MadeDir(stateDir)
						if err := os.MkdirAll(dir, 0o700); err != nil {
							t.Fatal(err)
						}
						key := madeKey("cert_issue_le", r.canonArgs("cert_issue_le", args), resource, target)
						if bound {
							key = projectMadeKey(key, raProject)
						}
						raw, _ := json.Marshal(mc)
						if err := os.WriteFile(filepath.Join(dir, key), raw, 0o600); err != nil {
							t.Fatal(err)
						}

						m, text, isErr := callNamed(t, r, "cert_issue_le", args)
						if isErr {
							t.Fatalf("legacy cert_issue_le receipt repeat failed: %s", text)
						}
						assertNextStepAnswer(t, r, "cert_issue_le", m, text, "waiting", "cert_list", "name", "site-cert", false)
						if strings.Contains(text, legacyOp) {
							t.Fatalf("legacy cert_issue_le receipt leaked %q: %s", legacyOp, text)
						}
						invokeNextStep(t, r, "cert_issue_le", m)
						if posts.Load() != 0 || opGets.Load() != 0 {
							t.Fatalf("legacy cert_issue_le receipt: posts=%d opGets=%d, want 0 and 0", posts.Load(), opGets.Load())
						}
					})

					t.Run("vpc_route_delete_legacy_standalone_and_made_receipts", func(t *testing.T) {
						for _, kind := range []string{"standalone", "made"} {
							t.Run(kind, func(t *testing.T) {
								var mu sync.Mutex
								deletes := 0
								opGets := 0
								visible := true
								api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
									rec := httptest.NewRecorder()
									rec.Header().Set("Content-Type", "application/json")
									mu.Lock()
									defer mu.Unlock()
									switch {
									case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/"+faultVPC:
										fmt.Fprintf(rec, `{"id":%q,"projectId":%q}`, faultVPC, raProject)
									case req.Method == http.MethodGet && req.URL.Path == routeList:
										if visible {
											fmt.Fprintf(rec, `{"routes":[{"id":%q,"subnet":"198.51.100.0/24"}]}`, resMine)
										} else {
											io.WriteString(rec, `{"routes":[]}`)
										}
									case req.Method == http.MethodDelete && req.URL.Path == routeList+"/"+resMine:
										deletes++
										fmt.Fprintf(rec, `{"id":%q,"done":false}`, deleteOpID)
									case strings.HasPrefix(req.URL.Path, "/v1/vpcs/operations/"):
										opGets++
										http.Error(rec, `{"message":"unexpected operation poll"}`, http.StatusBadRequest)
									default:
										http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
									}
									return rec.Result(), nil
								})
								stateDir := t.TempDir()
								r := newReg(t, stateDir, bound, api)
								delArgs := map[string]any{"vpc_id": faultVPC, "route_id": resMine, "confirmed": true}
								eng, err := r.engineOfCall(delArgs)
								if err != nil {
									t.Fatal(err)
								}
								target := "vpc_id=" + projectscope.Canonical(faultVPC)
								if kind == "standalone" {
									mc := madeCall{
										Tool:            "vpc_route_create",
										Target:          target,
										ProjectID:       raProject,
										Key:             eng.Maker(),
										KeyFingerprint:  makerFingerprint(eng),
										ID:              resMine,
										DeleteOperation: legacyOp,
										DeleteStartedAt: clock.Now().UnixNano(),
									}
									mc.DeleteMAC = mc.deleteMAC(eng)
									dir := networkDeleteDir(stateDir)
									if err := os.MkdirAll(dir, 0o700); err != nil {
										t.Fatal(err)
									}
									fileKey := standaloneDeleteKey("vpc_route_create", raProject, target, resMine)
									raw, _ := json.Marshal(mc)
									if err := os.WriteFile(filepath.Join(dir, fileKey), raw, 0o600); err != nil {
										t.Fatal(err)
									}
								} else {
									mc := madeCall{
										Tool:            "vpc_route_create",
										Name:            "198.51.100.0/24",
										Target:          target,
										ProjectID:       raProject,
										Key:             eng.Maker(),
										KeyFingerprint:  makerFingerprint(eng),
										ID:              resMine,
										OperationID:     receiptOperationID,
										Next:            "vpc_operation",
										NextArgs:        map[string]any{"operation_id": receiptOperationID, "wait_seconds": opWaitMaxSeconds},
										StartedAt:       clock.Now().UTC(),
										DeleteOperation: legacyOp,
										DeleteStartedAt: clock.Now().UnixNano(),
									}
									mc.OperationMAC = mc.operationMAC(eng)
									mc.DeleteMAC = mc.deleteMAC(eng)
									dir := MadeDir(stateDir)
									if err := os.MkdirAll(dir, 0o700); err != nil {
										t.Fatal(err)
									}
									raw, _ := json.Marshal(mc)
									if err := os.WriteFile(filepath.Join(dir, networkMadeKey(mc)), raw, 0o600); err != nil {
										t.Fatal(err)
									}
								}

								// While route is still listed: blocks duplicate DELETE, falls back to vpc_routes.
								m1, text1, err1 := callNamed(t, r, "vpc_route_delete", delArgs)
								if err1 {
									t.Fatalf("legacy %s vpc_route_delete repeat failed: %s", kind, text1)
								}
								if opID, _ := m1["operation_id"].(string); opID != "" {
									t.Fatalf("legacy %s repeat leaked operation_id=%q: %s", kind, opID, text1)
								}
								assertNextStepAnswer(t, r, "vpc_route_delete", m1, text1, "deleting", "vpc_routes", "vpc_id", faultVPC, true)
								invokeNextStep(t, r, "vpc_route_delete", m1)
								if deletes != 0 || opGets != 0 {
									t.Fatalf("legacy %s repeat while listed: deletes=%d opGets=%d, want 0 and 0", kind, deletes, opGets)
								}

								// Once route disappears from vpc_routes: sends 0 extra DELETEs and retires legacy receipt.
								mu.Lock()
								visible = false
								mu.Unlock()
								m2, text2, err2 := callNamed(t, r, "vpc_route_delete", delArgs)
								if bound {
									if !err2 || m2["reason"] != "NOT_FOUND" || deletes != 0 || opGets != 0 {
										t.Fatalf("legacy %s project_bound after route gone: err=%v reason=%v deletes=%d opGets=%d\n%s", kind, err2, m2["reason"], deletes, opGets, text2)
									}
									if kind == "standalone" {
										if _, listText, listErr := callNamed(t, r, "vpc_routes", map[string]any{"vpc_id": faultVPC}); listErr {
											t.Fatalf("legacy %s vpc_routes failed: %s", kind, listText)
										}
										left, _ := filepath.Glob(filepath.Join(networkDeleteDir(stateDir), "*.json"))
										if len(left) != 0 {
											t.Fatalf("legacy standalone receipt stayed after empty vpc_routes: %v", left)
										}
									}
								} else {
									if err2 || m2["status"] != "already_deleted" || deletes != 0 || opGets != 0 {
										t.Fatalf("legacy %s after route gone: err=%v status=%v deletes=%d opGets=%d\n%s", kind, err2, m2["status"], deletes, opGets, text2)
									}
									if kind == "standalone" {
										left, _ := filepath.Glob(filepath.Join(networkDeleteDir(stateDir), "*.json"))
										if len(left) != 0 {
											t.Fatalf("legacy standalone receipt stayed after already_deleted: %v", left)
										}
									} else if madeFiles(t, r) != 0 {
										t.Fatalf("legacy made receipt stayed after already_deleted: %d", madeFiles(t, r))
									}
								}
							})
						}
					})
				})
			})
		}
	})
}
