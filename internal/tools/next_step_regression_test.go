// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"fmt"
	"io"
	"net/http"
	"slices"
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
