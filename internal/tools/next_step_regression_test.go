// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/intent"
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
		assertNextStepAnswer(t, "image_create", m, text, "building", "image_get", "image_id", imgID, true)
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
	assertNextStepAnswer(t, "cert_issue_le", m, text, "creating", "cert_get", "id", certID, true)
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

	// Once cert_list shows the certificate again, the repeat retires the made/
	// file and refuses the duplicate by name without sending a second POST.
	api.mu.Lock()
	api.listed = true
	api.mu.Unlock()
	args["confirmed"] = true
	m, text, isErr = callNamed(t, r, "cert_issue_le", args)
	if !isErr || api.posts != 1 || m["existing_id"] != certID {
		t.Errorf("once listed: isErr=%v posts=%d existing_id=%v\n%s", isErr, api.posts, m["existing_id"], text)
	}
	if n := madeFiles(t, r); n != 0 {
		t.Errorf("made/ file stayed after cert appeared in cert_list: %d", n)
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
		assertNextStepAnswer(t, "vpc_route_delete", m, text, "deleting", "vpc_routes", "vpc_id", faultVPC, true)
	}

	// Once the route disappears from vpc_routes, another delete retires the
	// receipt cleanly without sending another DELETE.
	visible = false
	m, text, isErr := callNamed(t, r, "vpc_route_delete", delArgs)
	if isErr || m["status"] != "already_deleted" || deletes != 1 || madeFiles(t, r) != 0 {
		t.Fatalf("after route gone: isErr=%v status=%v deletes=%d madeFiles=%d\n%s", isErr, m["status"], deletes, madeFiles(t, r), text)
	}
}
