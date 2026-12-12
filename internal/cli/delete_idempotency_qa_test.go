// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

func TestDiskDelete_DeletingWhitespaceCLI(t *testing.T) {
	for _, state := range []string{" deleting ", "\tDELETING\n"} {
		t.Run(strings.TrimSpace(state), func(t *testing.T) {
			setup := func(t *testing.T) parityWorld {
				t.Helper()
				w := withParityWorld(t)
				w.rt.extra = func(r *http.Request) (*http.Response, error) {
					if r.URL.Path == "/api/v1/disks/"+parityVM {
						if r.Method == http.MethodGet {
							body, _ := json.Marshal(map[string]any{
								"id":    parityVM,
								"name":  "data-disk",
								"state": state,
								"vms":   []any{},
							})
							return contractRT{status: http.StatusOK, body: string(body)}.RoundTrip(r)
						}
						return contractRT{status: http.StatusConflict, body: `{"message":"unexpected delete"}`}.RoundTrip(r)
					}
					return nil, nil
				}
				return w
			}

			for _, argv := range [][]string{
				{"disk", "delete", parityVM, "--json"},
				{"disk", "delete", parityVM, "--yes", "--json"},
				{"tools", "call", "disk_delete", "--arg", "disk_id=" + parityVM, "--json"},
			} {
				w := setup(t)
				out, errOut, code := execCLI(t, argv...)
				if code != 0 {
					t.Fatalf("%v: exit %d, want 0; out=%q err=%q", argv, code, out, errOut)
				}
				if writes := w.rt.takeWrites(); len(writes) != 0 {
					t.Fatalf("%v: sent writes %v, want 0", argv, writes)
				}
				var m map[string]any
				if err := json.Unmarshal([]byte(out), &m); err != nil {
					t.Fatalf("%v: invalid JSON %q: %v", argv, out, err)
				}
				if m["status"] != "deleting" || m["already_deleting"] != true {
					t.Fatalf("%v: want already_deleting, got %s", argv, out)
				}
			}

			for _, tc := range []struct {
				lang string
				want string
			}{
				{i18n.RU, "уже удаляется"},
				{i18n.EN, "already being deleted"},
			} {
				oldLang := i18n.Lang()
				t.Setenv("EVO_LANG", tc.lang)
				i18n.SetLang(tc.lang)
				t.Cleanup(func() { i18n.SetLang(oldLang) })

				w := setup(t)
				out, errOut, code := execCLI(t, "disk", "delete", parityVM)
				if code != 0 || len(w.rt.takeWrites()) != 0 || !strings.Contains(out, tc.want) || strings.Contains(errOut, "confirmation") {
					t.Fatalf("human (%s): code=%d out=%q err=%q", tc.lang, code, out, errOut)
				}
			}
		})
	}
}

func TestFipRelease_DeletingWhitespaceCLI(t *testing.T) {
	const ip = "203.0.113.55"
	for _, state := range []string{" deleting ", "\tDELETING\n"} {
		for _, sel := range []struct {
			name string
			argv []string
		}{
			{"by_id", []string{"vpc", "fip-release", parityVM}},
			{"by_ip", []string{"vpc", "fip-release", "--ip-address", ip}},
		} {
			t.Run(strings.TrimSpace(state)+"/"+sel.name, func(t *testing.T) {
				setup := func(t *testing.T) parityWorld {
					t.Helper()
					w := withParityWorld(t)
					item := map[string]any{
						"id":         parityVM,
						"ip_address": ip,
						"state":      state,
						"project_id": pvProject,
					}
					w.rt.extra = func(r *http.Request) (*http.Response, error) {
						if r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips/"+parityVM {
							b, _ := json.Marshal(item)
							return contractRT{status: http.StatusOK, body: string(b)}.RoundTrip(r)
						}
						if r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips" {
							b, _ := json.Marshal(map[string]any{"items": []any{item}, "total": 1})
							return contractRT{status: http.StatusOK, body: string(b)}.RoundTrip(r)
						}
						if r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/v1/floating-ips/") {
							return contractRT{status: http.StatusConflict, body: `{"message":"unexpected delete"}`}.RoundTrip(r)
						}
						return nil, nil
					}
					// Route ListFloatingIPs through the HTTP mock rather than parityCloud's empty stub.
					compute := provision.NewCloudRuAdapter(&http.Client{Transport: w.rt}, "")
					compute.SetToken("fake-token")
					prevEngine := toolEngine
					toolEngine = func(o map[string]any) (*engine.Engine, error) {
						e, err := prevEngine(o)
						if err != nil {
							return nil, err
						}
						e.Cloud = compute
						return e, nil
					}
					t.Cleanup(func() { toolEngine = prevEngine })
					return w
				}

				for _, extra := range [][]string{{"--json"}, {"--yes", "--json"}} {
					w := setup(t)
					argv := append(append([]string{}, sel.argv...), extra...)
					out, errOut, code := execCLI(t, argv...)
					if code != 0 {
						t.Fatalf("%v: exit %d, want 0; out=%q err=%q", argv, code, out, errOut)
					}
					if writes := w.rt.takeWrites(); len(writes) != 0 {
						t.Fatalf("%v: sent writes %v, want 0", argv, writes)
					}
					var m map[string]any
					if err := json.Unmarshal([]byte(out), &m); err != nil {
						t.Fatalf("%v: invalid JSON %q: %v", argv, out, err)
					}
					if m["status"] != "deleting" || m["already_deleting"] != true {
						t.Fatalf("%v: want already_deleting, got %s", argv, out)
					}
				}

				// Human text without --yes
				w := setup(t)
				out, errOut, code := execCLI(t, sel.argv...)
				if code != 0 || len(w.rt.takeWrites()) != 0 || !strings.Contains(out, "already being deleted") || strings.Contains(errOut, "confirmation") {
					t.Fatalf("human %v: code=%d out=%q err=%q", sel.argv, code, out, errOut)
				}
			})
		}
	}
}

func TestVpcRouteDelete_IncompleteTotalCLI(t *testing.T) {
	for _, status := range []string{"ROUTE_STATUS_CREATED", "ROUTE_STATUS_DELETING"} {
		t.Run(status, func(t *testing.T) {
			for _, extra := range [][]string{{"--json"}, {"--yes", "--json"}} {
				w := withParityWorld(t)
				w.rt.extra = func(r *http.Request) (*http.Response, error) {
					if r.URL.Host != "vpc.api.cloud.ru" {
						return nil, nil
					}
					if r.Method == http.MethodGet && r.URL.Path == "/v1/vpcs/"+parityVM {
						return contractRT{status: http.StatusOK, body: fmt.Sprintf(`{"id":%q,"name":"default","projectId":%q}`, parityVM, pvProject)}.RoundTrip(r)
					}
					if r.Method == http.MethodGet && r.URL.Path == "/v1/vpcs/"+parityVM+"/routes/static" {
						return contractRT{status: http.StatusOK, body: fmt.Sprintf(`{"routes":[{"id":%q,"subnet":"192.0.2.0/24","status":%q,"vpcId":%q}],"total":4}`, parityVM, status, parityVM)}.RoundTrip(r)
					}
					if r.Method == http.MethodDelete {
						return contractRT{status: http.StatusConflict, body: `{"message":"unexpected delete"}`}.RoundTrip(r)
					}
					return nil, nil
				}
				argv := append([]string{"vpc", "route-delete", parityVM, parityVM}, extra...)
				code, out, errOut := runCLI(t, "", argv...)
				if code != 5 {
					t.Fatalf("%v: exit %d, want 5 (API_ERROR); out=%q err=%q", argv, code, out, errOut)
				}
				if writes := w.rt.takeWrites(); len(writes) != 0 {
					t.Fatalf("%v: sent writes %v, want 0", argv, writes)
				}
				payload := errOut
				if strings.TrimSpace(payload) == "" {
					payload = out
				}
				var env struct {
					Error struct {
						Code   int    `json:"code"`
						Reason string `json:"reason"`
					} `json:"error"`
				}
				if err := json.Unmarshal([]byte(payload), &env); err != nil {
					t.Fatalf("%v: invalid JSON %q (out=%q err=%q): %v", argv, payload, out, errOut, err)
				}
				if env.Error.Code != 5 || env.Error.Reason != "API_ERROR" {
					t.Fatalf("%v: want error code=5 reason=API_ERROR, got %s", argv, payload)
				}
			}
		})
	}
}

func TestVpcRouteDelete_StandaloneReceiptCLI(t *testing.T) {
	const (
		vpcID      = parityVM
		routeID    = "11111111-1111-4111-8111-111111111111"
		otherRoute = "22222222-2222-4222-8222-222222222222"
		opID       = "33333333-3333-4333-8333-333333333333"
	)

	for _, omitVPCProject := range []bool{false, true} {
		name := "with_vpc_project"
		if omitVPCProject {
			name = "minimal_vpc_without_project"
		}
		t.Run(name, func(t *testing.T) {
			w := withParityWorld(t)
			t.Setenv("CLOUDRU_KEY_ID", "test-key-id")
			t.Setenv("CLOUDRU_SECRET", "test-key-secret")

			routeStatus := "ROUTE_STATUS_CREATED"
			deletes := 0
			w.rt.extra = func(r *http.Request) (*http.Response, error) {
				if r.URL.Host != "vpc.api.cloud.ru" {
					return nil, nil
				}
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/v1/vpcs/"+vpcID:
					if omitVPCProject {
						return contractRT{status: http.StatusOK, body: fmt.Sprintf(`{"id":%q,"name":"default"}`, vpcID)}.RoundTrip(r)
					}
					return contractRT{status: http.StatusOK, body: fmt.Sprintf(`{"id":%q,"name":"default","projectId":%q}`, vpcID, pvProject)}.RoundTrip(r)
				case r.Method == http.MethodGet && r.URL.Path == "/v1/vpcs/"+vpcID+"/routes/static":
					body := fmt.Sprintf(
						`{"routes":[{"id":%q,"subnet":"192.0.2.0/24","status":%q,"vpcId":%q},{"id":%q,"subnet":"192.0.2.0/24","status":"ROUTE_STATUS_DELETING","vpcId":%q}],"total":2}`,
						routeID, routeStatus, vpcID, otherRoute, vpcID,
					)
					return contractRT{status: http.StatusOK, body: body}.RoundTrip(r)
				case r.Method == http.MethodDelete && r.URL.Path == "/v1/vpcs/"+vpcID+"/routes/static/"+routeID:
					deletes++
					routeStatus = "ROUTE_STATUS_DELETING"
					return contractRT{status: http.StatusOK, body: fmt.Sprintf(`{"id":%q,"done":false,"resourceId":%q}`, opID, routeID)}.RoundTrip(r)
				case r.Method == http.MethodGet && r.URL.Path == "/v1/vpcs/operations/"+opID:
					return contractRT{status: http.StatusOK, body: fmt.Sprintf(`{"id":%q,"done":false,"resourceId":%q}`, opID, routeID)}.RoundTrip(r)
				}
				return nil, nil
			}

			// Step 1: initial DELETE with --yes in the shared HOME/workdir.
			code1, out1, errOut1 := runCLI(t, "", "vpc", "route-delete", vpcID, routeID, "--yes", "--json")
			if code1 != 0 || deletes != 1 {
				t.Fatalf("step 1: code=%d deletes=%d out=%q err=%q", code1, deletes, out1, errOut1)
			}
			var m1 map[string]any
			if err := json.Unmarshal([]byte(out1), &m1); err != nil {
				t.Fatalf("step 1 invalid JSON %q: %v", out1, err)
			}
			if m1["status"] != "deleting" || m1["operation_id"] != opID || m1["next_tool"] != "vpc_operation" {
				t.Fatalf("step 1: want status=deleting operation_id=%s next_tool=vpc_operation, got %s", opID, out1)
			}
			_ = w.rt.takeWrites()

			// Step 2a: repeat WITHOUT --yes in --json mode in the same HOME/workdir while route is ROUTE_STATUS_DELETING.
			code2, out2, errOut2 := runCLI(t, "", "vpc", "route-delete", vpcID, routeID, "--json")
			if code2 != 0 || deletes != 1 || len(w.rt.takeWrites()) != 0 {
				t.Fatalf("step 2 json: code=%d deletes=%d out=%q err=%q", code2, deletes, out2, errOut2)
			}
			var m2 map[string]any
			if err := json.Unmarshal([]byte(out2), &m2); err != nil {
				t.Fatalf("step 2 invalid JSON %q: %v", out2, err)
			}
			next2, _ := m2["next_args"].(map[string]any)
			if m2["status"] != "deleting" || m2["already_deleting"] != true ||
				m2["operation_id"] != opID || m2["next_tool"] != "vpc_operation" || next2["operation_id"] != opID {
				t.Fatalf("step 2 json lost receipt fields: %s", out2)
			}

			// Step 2b: repeat WITHOUT --yes in human output (EN and RU).
			for _, lang := range []string{i18n.EN, i18n.RU} {
				oldLang := i18n.Lang()
				t.Setenv("EVO_LANG", lang)
				i18n.SetLang(lang)
				codeH, outH, errH := runCLI(t, "", "vpc", "route-delete", vpcID, routeID)
				i18n.SetLang(oldLang)
				if codeH != 0 || deletes != 1 || len(w.rt.takeWrites()) != 0 {
					t.Fatalf("step 2 human (%s): code=%d deletes=%d out=%q err=%q", lang, codeH, deletes, outH, errH)
				}
				if !strings.Contains(outH, opID) || !strings.Contains(outH, "vpc_operation") {
					t.Fatalf("step 2 human (%s): want operation_id %s and vpc_operation in stdout, got %q", lang, opID, outH)
				}
			}

			// Step 2c (negative): different route ID in the same VPC/HOME must NOT get opID or next_tool.
			codeOther, outOther, errOther := runCLI(t, "", "vpc", "route-delete", vpcID, otherRoute, "--json")
			if codeOther != 0 || deletes != 1 || len(w.rt.takeWrites()) != 0 {
				t.Fatalf("other route: code=%d deletes=%d out=%q err=%q", codeOther, deletes, outOther, errOther)
			}
			var mOther map[string]any
			if err := json.Unmarshal([]byte(outOther), &mOther); err != nil {
				t.Fatalf("other route invalid JSON %q: %v", outOther, err)
			}
			if mOther["status"] != "deleting" || mOther["already_deleting"] != true {
				t.Fatalf("other route: want already_deleting, got %s", outOther)
			}
			if _, hasOp := mOther["operation_id"]; hasOp {
				t.Fatalf("other route must not inherit operation_id: %s", outOther)
			}
			if _, hasNext := mOther["next_tool"]; hasNext {
				t.Fatalf("other route must not inherit next_tool: %s", outOther)
			}
		})
	}
}

func TestFipRelease_ReleasedInUntrustedCLI(t *testing.T) {
	const ip = "203.0.113.88"
	w := withParityWorld(t)
	deletes := 0
	w.rt.extra = func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/api/v1/floating-ips/"+parityVM {
			if r.Method == http.MethodGet {
				return contractRT{
					status: http.StatusOK,
					body:   fmt.Sprintf(`{"id":%q,"ip_address":%q,"state":"available","project_id":%q}`, parityVM, ip, pvProject),
				}.RoundTrip(r)
			}
			if r.Method == http.MethodDelete {
				deletes++
				return contractRT{status: http.StatusNoContent, body: ""}.RoundTrip(r)
			}
		}
		return nil, nil
	}
	out, errOut, code := execCLI(t, "vpc", "fip-release", parityVM, "--yes", "--json")
	if code != 0 || deletes != 1 {
		t.Fatalf("fip-release: code=%d deletes=%d out=%q err=%q", code, deletes, out, errOut)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		t.Fatalf("invalid JSON %q: %v", out, err)
	}
	if m["status"] != "ok" || m["released"] != ip {
		t.Fatalf("unexpected response: %s", out)
	}
	untrusted, _ := m["_untrusted"].([]any)
	for _, field := range []string{"released", "id", "message"} {
		if !slices.Contains(untrusted, any(field)) {
			t.Errorf("missing %q in _untrusted %v: %s", field, untrusted, out)
		}
	}
}

func TestFIPRelease_StatusFallbackCLI(t *testing.T) {
	const ip = "203.0.113.10"
	cases := []struct {
		name      string
		hasState  bool
		stateVal  string
		statusVal string
		deleting  bool
	}{
		{"omitted_state_deleting", false, "", "deleting", true},
		{"empty_state_deleting", true, "", "deleting", true},
		{"spaces_state_padded_deleting", true, "   ", " deleting ", true},
		{"empty_state_padded_deleted", true, "", " deleted ", false},
		{"spaces_state_padded_deleted", true, "   ", " deleted ", false},
	}
	for _, tc := range cases {
		for _, sel := range []struct {
			name string
			argv []string
		}{
			{"by_id", []string{"vpc", "fip-release", parityVM}},
			{"by_ip", []string{"vpc", "fip-release", "--ip-address", ip}},
		} {
			t.Run(tc.name+"/"+sel.name, func(t *testing.T) {
				setup := func(t *testing.T) parityWorld {
					t.Helper()
					w := withParityWorld(t)
					item := map[string]any{
						"id":         parityVM,
						"ip_address": ip,
						"status":     tc.statusVal,
						"project_id": pvProject,
					}
					if tc.hasState {
						item["state"] = tc.stateVal
					}
					w.rt.extra = func(r *http.Request) (*http.Response, error) {
						if r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips/"+parityVM {
							b, _ := json.Marshal(item)
							return contractRT{status: http.StatusOK, body: string(b)}.RoundTrip(r)
						}
						if r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips" {
							b, _ := json.Marshal(map[string]any{"items": []any{item}, "total": 1})
							return contractRT{status: http.StatusOK, body: string(b)}.RoundTrip(r)
						}
						if r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/v1/floating-ips/") {
							return contractRT{status: http.StatusConflict, body: `{"message":"unexpected delete"}`}.RoundTrip(r)
						}
						return nil, nil
					}
					compute := provision.NewCloudRuAdapter(&http.Client{Transport: w.rt}, "")
					compute.SetToken("fake-token")
					prevEngine := toolEngine
					toolEngine = func(o map[string]any) (*engine.Engine, error) {
						e, err := prevEngine(o)
						if err != nil {
							return nil, err
						}
						e.Cloud = compute
						return e, nil
					}
					t.Cleanup(func() { toolEngine = prevEngine })
					return w
				}

				for _, extra := range [][]string{{"--json"}, {"--yes", "--json"}} {
					w := setup(t)
					argv := append(append([]string{}, sel.argv...), extra...)
					out, errOut, code := execCLI(t, argv...)
					if code != 0 {
						t.Fatalf("%v: exit %d, want 0; out=%q err=%q", argv, code, out, errOut)
					}
					if writes := w.rt.takeWrites(); len(writes) != 0 {
						t.Fatalf("%v: sent writes %v, want 0", argv, writes)
					}
					var m map[string]any
					if err := json.Unmarshal([]byte(out), &m); err != nil {
						t.Fatalf("%v: invalid JSON %q: %v", argv, out, err)
					}
					if tc.deleting {
						if m["status"] != "deleting" || m["already_deleting"] != true || m["resource_status"] != "deleting" {
							t.Fatalf("%v: want already_deleting, got %s", argv, out)
						}
					} else {
						if m["status"] != "already_deleted" || m["existed"] != false {
							t.Fatalf("%v: want already_deleted, got %s", argv, out)
						}
					}
				}

				for _, langCase := range []struct {
					lang         string
					wantDeleting string
					wantDeleted  string
				}{
					{i18n.RU, "уже удаляется", "отсутствует"},
					{i18n.EN, "already being deleted", "deleted earlier"},
				} {
					oldLang := i18n.Lang()
					t.Setenv("EVO_LANG", langCase.lang)
					i18n.SetLang(langCase.lang)
					t.Cleanup(func() { i18n.SetLang(oldLang) })

					w := setup(t)
					out, errOut, code := execCLI(t, sel.argv...)
					want := langCase.wantDeleted
					if tc.deleting {
						want = langCase.wantDeleting
					}
					if code != 0 || len(w.rt.takeWrites()) != 0 || !strings.Contains(out, want) || strings.Contains(errOut, "confirmation") {
						t.Fatalf("human (%s) %v: code=%d out=%q err=%q", langCase.lang, sel.argv, code, out, errOut)
					}
				}
			})
		}
	}
}
