// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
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
			if omitVPCProject {
				// PR #2909 hardened standaloneDeleteScope: a VPC response that omits
				// projectId must stop before sending DELETE rather than trusting the
				// mutable default project from config.
				if code1 != 5 || deletes != 0 || len(w.rt.takeWrites()) != 0 {
					t.Fatalf("minimal VPC without projectId must stop DELETE: code=%d deletes=%d out=%q err=%q", code1, deletes, out1, errOut1)
				}
				if !strings.Contains(errOut1, `"reason":"API_ERROR"`) || !strings.Contains(errOut1, "projectId") {
					t.Fatalf("minimal VPC without projectId: want API_ERROR mentioning projectId, got err=%q", errOut1)
				}
				return
			}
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
						if m["status"] != "already_deleted" || m["existed"] != false || m["resource_status"] != "deleted" {
							t.Fatalf("%v: want already_deleted with resource_status=deleted, got %s", argv, out)
						}
						if note, _ := m["note"].(string); strings.Contains(note, "is wrong") || strings.Contains(note, "указан неверно") {
							t.Fatalf("%v: terminal deleted record must not suggest wrong ID/IP: %q", argv, note)
						}
					}
				}

				for _, langCase := range []struct {
					lang         string
					wantDeleting string
					wantDeleted  string
					forbidWrong  string
				}{
					{i18n.RU, "уже удаляется", "терминальном состоянии", "указан неверно"},
					{i18n.EN, "already being deleted", "terminal deleted state", "is wrong"},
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
					if code != 0 || len(w.rt.takeWrites()) != 0 || !strings.Contains(out, want) || strings.Contains(out, langCase.forbidWrong) || strings.Contains(errOut, "confirmation") {
						t.Fatalf("human (%s) %v: code=%d out=%q err=%q", langCase.lang, sel.argv, code, out, errOut)
					}
				}
			})
		}
	}
}

func TestDeleteUncertainAndSettledReceiptsCLI(t *testing.T) {
	const fipIP = "203.0.113.11"

	t.Run("fip_by_ip_503_then_confirmed_repeat_settles", func(t *testing.T) {
		w := withParityWorld(t)
		t.Setenv("CLOUDRU_KEY_ID", "cli-test-key-id")
		t.Setenv("CLOUDRU_SECRET", "cli-test-secret")
		live := true
		w.rt.extra = func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips" {
				if live {
					b, _ := json.Marshal(map[string]any{
						"items": []any{map[string]any{
							"id": parityVM, "ip_address": fipIP, "state": "free", "project_id": pvProject,
						}},
						"total": 1,
					})
					return contractRT{status: http.StatusOK, body: string(b)}.RoundTrip(r)
				}
				return contractRT{status: http.StatusOK, body: `{"items":[],"total":0}`}.RoundTrip(r)
			}
			if r.Method == http.MethodDelete && r.URL.Path == "/api/v1/floating-ips/"+parityVM {
				live = false
				return contractRT{status: http.StatusServiceUnavailable, body: `{"message":"gateway unavailable"}`}.RoundTrip(r)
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

		// 1. First confirmed call gets 503 -> exit 5, uncertain delete hint naming evo vpc fips.
		code, out, errOut := runCLI(t, "", "vpc", "fip-release", "--ip-address", fipIP, "--yes", "--json")
		if code != 5 {
			t.Fatalf("first call exit %d, want 5; out=%q err=%q", code, out, errOut)
		}
		payload := strings.TrimSpace(errOut)
		if payload == "" {
			payload = strings.TrimSpace(out)
		}
		lines := strings.Split(payload, "\n")
		lastLine := strings.TrimSpace(lines[len(lines)-1])
		var errEnv struct {
			Error struct {
				Reason string `json:"reason"`
				Hint   string `json:"hint"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(lastLine), &errEnv); err != nil {
			t.Fatalf("invalid error json %q: %v", lastLine, err)
		}
		if errEnv.Error.Reason != "API_ERROR" || !strings.Contains(errEnv.Error.Hint, "503") || !strings.Contains(errEnv.Error.Hint, "evo vpc fips") {
			t.Fatalf("unexpected 503 error envelope: %+v", errEnv.Error)
		}

		// 2. Confirmed repeat sees empty list -> exit 0, settles receipt, reports previous_delete, no wrong-ID note.
		code, out, errOut = runCLI(t, "", "vpc", "fip-release", "--ip-address", fipIP, "--yes", "--json")
		if code != 0 {
			t.Fatalf("repeat exit %d, want 0; out=%q err=%q", code, out, errOut)
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(out), &m); err != nil {
			t.Fatalf("invalid repeat json %q: %v", out, err)
		}
		if m["status"] != "already_deleted" || m["existed"] != false {
			t.Fatalf("repeat status mismatch: %s", out)
		}
		prev, _ := m["previous_delete"].(map[string]any)
		if prev == nil || prev["sent"] != true || prev["settled"] != true || prev["name"] != fipIP || prev["target"] != "id="+parityVM {
			t.Fatalf("repeat missing previous_delete: %s", out)
		}
		if note, _ := m["note"].(string); strings.Contains(note, "is wrong") || strings.Contains(note, "указан неверно") {
			t.Fatalf("repeat note must not suggest wrong IP/ID: %q", note)
		}

		// 3. Third call has no lingering receipt warning in stderr.
		code, out, errOut = runCLI(t, "", "vpc", "fip-release", "--ip-address", fipIP, "--yes", "--json")
		if code != 0 || strings.Contains(errOut, "(no name)") || strings.Contains(errOut, "settles") {
			t.Fatalf("third call still warned about receipt: code=%d out=%q err=%q", code, out, errOut)
		}
	})

	t.Run("disk_delete_503_and_repeat_ru_en_json", func(t *testing.T) {
		for _, lang := range []string{i18n.RU, i18n.EN} {
			t.Run(lang, func(t *testing.T) {
				oldLang := i18n.Lang()
				t.Setenv("EVO_LANG", lang)
				i18n.SetLang(lang)
				t.Cleanup(func() { i18n.SetLang(oldLang) })

				w := withParityWorld(t)
				t.Setenv("CLOUDRU_KEY_ID", "cli-test-key-id")
				t.Setenv("CLOUDRU_SECRET", "cli-test-secret")
				live := true
				w.rt.extra = func(r *http.Request) (*http.Response, error) {
					if r.URL.Path == "/api/v1/disks/"+parityVM {
						if r.Method == http.MethodGet {
							if live {
								b, _ := json.Marshal(map[string]any{"id": parityVM, "name": "d1", "state": "available", "vms": []any{}})
								return contractRT{status: http.StatusOK, body: string(b)}.RoundTrip(r)
							}
							return contractRT{status: http.StatusNotFound, body: `{"code":"disk_not_found","message":"disk not found"}`}.RoundTrip(r)
						}
						if r.Method == http.MethodDelete {
							live = false
							return contractRT{status: http.StatusServiceUnavailable, body: `{"message":"gateway unavailable"}`}.RoundTrip(r)
						}
					}
					return nil, nil
				}

				code, out, errOut := runCLI(t, "", "disk", "delete", parityVM, "--yes")
				if code != 5 {
					t.Fatalf("503 exit %d, want 5; out=%q err=%q", code, out, errOut)
				}
				combined := out + errOut
				if lang == i18n.EN && (!strings.Contains(combined, "may have already removed") || !strings.Contains(combined, "evo disk get")) {
					t.Fatalf("EN 503 output missing uncertain delete hint: %q", combined)
				}
				if lang == i18n.RU && (!strings.Contains(combined, "мог быть удалён") || !strings.Contains(combined, "evo disk get")) {
					t.Fatalf("RU 503 output missing uncertain delete hint: %q", combined)
				}

				code, out, errOut = runCLI(t, "", "disk", "delete", parityVM, "--yes", "--json")
				if code != 0 {
					t.Fatalf("repeat exit %d, want 0; out=%q err=%q", code, out, errOut)
				}
				var m map[string]any
				if err := json.Unmarshal([]byte(out), &m); err != nil {
					t.Fatalf("invalid json %q: %v", out, err)
				}
				if m["status"] != "already_deleted" || m["previous_delete"] == nil {
					t.Fatalf("repeat json missing previous_delete: %s", out)
				}
				if note, _ := m["note"].(string); strings.Contains(note, "is wrong") || strings.Contains(note, "указан неверно") {
					t.Fatalf("repeat note must not suggest wrong ID: %q", note)
				}
			})
		}
	})

	t.Run("disk_delete_terminal_deleted_vs_404_cli", func(t *testing.T) {
		for _, mode := range []string{"deleted", "404"} {
			t.Run(mode, func(t *testing.T) {
				w := withParityWorld(t)
				t.Setenv("CLOUDRU_KEY_ID", "cli-test-key-id")
				t.Setenv("CLOUDRU_SECRET", "cli-test-secret")
				w.rt.extra = func(r *http.Request) (*http.Response, error) {
					if r.URL.Path == "/api/v1/disks/"+parityVM && r.Method == http.MethodGet {
						if mode == "deleted" {
							b, _ := json.Marshal(map[string]any{"id": parityVM, "name": "d1", "state": "deleted", "vms": []any{}})
							return contractRT{status: http.StatusOK, body: string(b)}.RoundTrip(r)
						}
						return contractRT{status: http.StatusNotFound, body: `{"code":"disk_not_found","message":"disk not found"}`}.RoundTrip(r)
					}
					return nil, nil
				}
				out, errOut, code := execCLI(t, "disk", "delete", parityVM, "--json")
				if code != 0 || len(w.rt.takeWrites()) != 0 {
					t.Fatalf("%s: code=%d out=%q err=%q", mode, code, out, errOut)
				}
				var m map[string]any
				if err := json.Unmarshal([]byte(out), &m); err != nil {
					t.Fatalf("%s: invalid json %q: %v", mode, out, err)
				}
				note, _ := m["note"].(string)
				if mode == "deleted" {
					if m["resource_status"] != "deleted" || strings.Contains(note, "is wrong") {
						t.Fatalf("deleted mode must report resource_status without wrong-ID caveat: %s", out)
					}
				} else {
					if _, hasStatus := m["resource_status"]; hasStatus || !strings.Contains(note, "is wrong") {
						t.Fatalf("404 mode must retain wrong-ID caveat and omit resource_status: %s", out)
					}
				}
			})
		}
	})
}

func TestFipReleaseByIP_UUIDMismatchStopsRepeatCLI(t *testing.T) {
	const (
		fipA  = "11111111-1111-4111-8111-111111111111"
		fipB  = "22222222-2222-4222-8222-222222222222"
		fipIP = "203.0.113.123"
	)

	w := withParityWorld(t)
	t.Setenv("CLOUDRU_KEY_ID", "cli-test-key-id")
	t.Setenv("CLOUDRU_SECRET", "cli-test-secret")

	currentID := fipA
	deletesA, deletesB := 0, 0
	w.rt.extra = func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips":
			b, _ := json.Marshal(map[string]any{
				"items": []any{map[string]any{
					"id": currentID, "ip_address": fipIP, "state": "free", "project_id": pvProject,
				}},
				"total": 1,
			})
			return contractRT{status: http.StatusOK, body: string(b)}.RoundTrip(r)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips/"+fipB:
			b, _ := json.Marshal(map[string]any{
				"id": fipB, "ip_address": fipIP, "state": "free", "project_id": pvProject,
			})
			return contractRT{status: http.StatusOK, body: string(b)}.RoundTrip(r)
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/floating-ips/"+fipA:
			deletesA++
			currentID = fipB
			return contractRT{status: http.StatusServiceUnavailable, body: `{"message":"gateway unavailable"}`}.RoundTrip(r)
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/floating-ips/"+fipB:
			deletesB++
			return contractRT{status: http.StatusNoContent, body: ""}.RoundTrip(r)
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

	// 1. First --yes call targets A and gets 503.
	code, out, errOut := runCLI(t, "", "vpc", "fip-release", "--ip-address", fipIP, "--yes", "--json")
	if code != 5 || deletesA != 1 || deletesB != 0 {
		t.Fatalf("step 1: code=%d delA=%d delB=%d out=%q err=%q", code, deletesA, deletesB, out, errOut)
	}
	if pending := intent.Pending(intent.Dir(w.dir)); len(pending) != 1 || pending[0].Target != "id="+fipA {
		t.Fatalf("step 1 pending = %+v, want 1 receipt for A", pending)
	}

	// 2. Repeat --yes by --ip-address now sees B -> must refuse (exit 1, USAGE), 0 DELETE for B, receipt A kept.
	code, out, errOut = runCLI(t, "", "vpc", "fip-release", "--ip-address", fipIP, "--yes", "--json")
	if code != 1 || deletesB != 0 {
		t.Fatalf("step 2 mismatch repeat: want exit 1 and delB=0, got code=%d delB=%d out=%q err=%q", code, deletesB, out, errOut)
	}
	if pending := intent.Pending(intent.Dir(w.dir)); len(pending) != 1 || pending[0].Target != "id="+fipA {
		t.Fatalf("step 2 must preserve receipt for A, got %+v", pending)
	}

	// 3. Explicit --yes by UUID B works independently while keeping receipt A.
	code, out, errOut = runCLI(t, "", "vpc", "fip-release", fipB, "--yes", "--json")
	if code != 0 || deletesB != 1 {
		t.Fatalf("step 3 explicit UUID B: want exit 0 and delB=1, got code=%d delB=%d out=%q err=%q", code, deletesB, out, errOut)
	}
	if pending := intent.Pending(intent.Dir(w.dir)); len(pending) != 1 || pending[0].Target != "id="+fipA {
		t.Fatalf("step 3 explicit UUID B must keep receipt for A, got %+v", pending)
	}
}

func TestFipRelease_GET403PreservesReceiptCLI(t *testing.T) {
	const fipIP = "203.0.113.124"

	for _, tc := range []struct {
		name string
		argv []string
	}{
		{"by_ip", []string{"vpc", "fip-release", "--ip-address", fipIP, "--yes", "--json"}},
		{"by_uuid", []string{"vpc", "fip-release", parityVM, "--yes", "--json"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := withParityWorld(t)
			t.Setenv("CLOUDRU_KEY_ID", "cli-test-key-id")
			t.Setenv("CLOUDRU_SECRET", "cli-test-secret")

			phase := "live"
			deletes := 0
			w.rt.extra = func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodGet && (r.URL.Path == "/api/v1/floating-ips" || r.URL.Path == "/api/v1/floating-ips/"+parityVM) {
					switch phase {
					case "live":
						if r.URL.Path == "/api/v1/floating-ips" {
							b, _ := json.Marshal(map[string]any{
								"items": []any{map[string]any{"id": parityVM, "ip_address": fipIP, "state": "free", "project_id": pvProject}},
								"total": 1,
							})
							return contractRT{status: http.StatusOK, body: string(b)}.RoundTrip(r)
						}
						b, _ := json.Marshal(map[string]any{"id": parityVM, "ip_address": fipIP, "state": "free", "project_id": pvProject})
						return contractRT{status: http.StatusOK, body: string(b)}.RoundTrip(r)
					case "forbidden":
						return contractRT{status: http.StatusForbidden, body: `{"message":"forbidden"}`}.RoundTrip(r)
					default:
						if r.URL.Path == "/api/v1/floating-ips" {
							return contractRT{status: http.StatusOK, body: `{"items":[],"total":0}`}.RoundTrip(r)
						}
						return contractRT{status: http.StatusNotFound, body: `{"code":"floating_ip_not_found","message":"floating ip not found"}`}.RoundTrip(r)
					}
				}
				if r.Method == http.MethodDelete && r.URL.Path == "/api/v1/floating-ips/"+parityVM {
					deletes++
					phase = "forbidden"
					return contractRT{status: http.StatusServiceUnavailable, body: `{"message":"gateway unavailable"}`}.RoundTrip(r)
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

			// 1. 503 leaves 1 receipt.
			code, out, errOut := runCLI(t, "", tc.argv...)
			if code != 5 || deletes != 1 {
				t.Fatalf("step 1: code=%d deletes=%d out=%q err=%q", code, deletes, out, errOut)
			}
			if pending := intent.Pending(intent.Dir(w.dir)); len(pending) != 1 {
				t.Fatalf("step 1 pending = %d, want 1", len(pending))
			}

			// 2. GET 403 returns exit 2 (AUTH_FAILED) and preserves the receipt.
			code, out, errOut = runCLI(t, "", tc.argv...)
			if code != 2 || deletes != 1 {
				t.Fatalf("step 2 (403): code=%d deletes=%d out=%q err=%q", code, deletes, out, errOut)
			}
			if pending := intent.Pending(intent.Dir(w.dir)); len(pending) != 1 {
				t.Fatalf("step 2 (403) pending = %d, want 1", len(pending))
			}

			// 3. Absence settles the receipt with previous_delete and 0 additional DELETEs.
			phase = "gone"
			code, out, errOut = runCLI(t, "", tc.argv...)
			if code != 0 || deletes != 1 {
				t.Fatalf("step 3 (gone): code=%d deletes=%d out=%q err=%q", code, deletes, out, errOut)
			}
			var m map[string]any
			if err := json.Unmarshal([]byte(out), &m); err != nil {
				t.Fatalf("step 3 invalid json %q: %v", out, err)
			}
			prev, _ := m["previous_delete"].(map[string]any)
			if m["status"] != "already_deleted" || prev == nil || prev["sent"] != true || prev["settled"] != true {
				t.Fatalf("step 3 missing previous_delete: %s", out)
			}
			if pending := intent.Pending(intent.Dir(w.dir)); len(pending) != 0 {
				t.Fatalf("step 3 left receipts open: %+v", pending)
			}
		})
	}
}

func TestFipRelease_WhitespaceReassignedCLI(t *testing.T) {
	const (
		fipA     = parityVM
		fipB     = "00000000-0000-4000-8000-0000000000b3"
		fipIP    = "203.0.113.129"
		spacedIP = "  203.0.113.129  "
	)
	w := withParityWorld(t)
	t.Setenv("CLOUDRU_KEY_ID", "cli-test-key-id")
	t.Setenv("CLOUDRU_SECRET", "cli-test-secret")

	currentID := fipA
	deletesA, deletesB := 0, 0
	w.rt.extra = func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips":
			b, _ := json.Marshal(map[string]any{
				"items": []any{map[string]any{"id": currentID, "ip_address": fipIP, "state": "free", "project_id": pvProject}},
				"total": 1,
			})
			return contractRT{status: http.StatusOK, body: string(b)}.RoundTrip(r)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips/"+fipB:
			b, _ := json.Marshal(map[string]any{"id": fipB, "ip_address": fipIP, "state": "free", "project_id": pvProject})
			return contractRT{status: http.StatusOK, body: string(b)}.RoundTrip(r)
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/floating-ips/"+fipA:
			deletesA++
			currentID = fipB
			return contractRT{status: http.StatusServiceUnavailable, body: `{"message":"gateway unavailable"}`}.RoundTrip(r)
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/floating-ips/"+fipB:
			deletesB++
			return contractRT{status: http.StatusNoContent, body: ""}.RoundTrip(r)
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

	// 1. Padded ip_address deletes A and receives 503.
	code, out, errOut := runCLI(t, "", "vpc", "fip-release", "--ip-address", spacedIP, "--yes", "--json")
	if code != 5 || deletesA != 1 || deletesB != 0 {
		t.Fatalf("step 1: code=%d delA=%d delB=%d out=%q err=%q", code, deletesA, deletesB, out, errOut)
	}
	if pending := intent.Pending(intent.Dir(w.dir)); len(pending) != 1 || pending[0].Name != fipIP || pending[0].Target != "id="+fipA {
		t.Fatalf("step 1 expected normalized receipt for A, got %+v", pending)
	}

	// 2. Both padded and trimmed repeats stop with exit 1, 0 DELETE for B, and keep receipt A.
	for _, repeatIP := range []string{spacedIP, fipIP} {
		code, out, errOut = runCLI(t, "", "vpc", "fip-release", "--ip-address", repeatIP, "--yes", "--json")
		if code != 1 || deletesB != 0 {
			t.Fatalf("step 2 (%q): want exit 1 and delB=0, got code=%d delB=%d out=%q err=%q", repeatIP, code, deletesB, out, errOut)
		}
		if pending := intent.Pending(intent.Dir(w.dir)); len(pending) != 1 || pending[0].Target != "id="+fipA {
			t.Fatalf("step 2 (%q) must preserve receipt A, got %+v", repeatIP, pending)
		}
	}

	// 3. Explicit UUID B release works and preserves receipt A.
	code, out, errOut = runCLI(t, "", "vpc", "fip-release", fipB, "--yes", "--json")
	if code != 0 || deletesB != 1 {
		t.Fatalf("step 3 explicit UUID B: code=%d delB=%d out=%q err=%q", code, deletesB, out, errOut)
	}
	if pending := intent.Pending(intent.Dir(w.dir)); len(pending) != 1 || pending[0].Target != "id="+fipA {
		t.Fatalf("step 3 must keep receipt A, got %+v", pending)
	}
}

func TestFipRelease_ConflictingCardProjectCLI(t *testing.T) {
	const (
		fipB           = "00000000-0000-4000-8000-0000000000b4"
		fipIP          = "203.0.113.130"
		foreignProject = "99999999-9999-4999-8999-999999999999"
	)

	for _, tc := range []struct {
		name        string
		cardProject string
		wantCode    int
		wantDeletes int
	}{
		{"conflicting_card_project_refused", foreignProject, 5, 0},
		{"consistent_card_project_succeeds", pvProject, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := withParityWorld(t)
			t.Setenv("CLOUDRU_KEY_ID", "cli-test-key-id")
			t.Setenv("CLOUDRU_SECRET", "cli-test-secret")

			deletes := 0
			w.rt.extra = func(r *http.Request) (*http.Response, error) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips":
					b, _ := json.Marshal(map[string]any{
						"items": []any{map[string]any{"id": fipB, "ip_address": fipIP, "state": "free", "project_id": pvProject}},
						"total": 1,
					})
					return contractRT{status: http.StatusOK, body: string(b)}.RoundTrip(r)
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips/"+fipB:
					b, _ := json.Marshal(map[string]any{"id": fipB, "ip_address": fipIP, "state": "free", "project_id": tc.cardProject})
					return contractRT{status: http.StatusOK, body: string(b)}.RoundTrip(r)
				case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/floating-ips/"+fipB:
					deletes++
					return contractRT{status: http.StatusNoContent, body: ""}.RoundTrip(r)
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

			code, out, errOut := runCLI(t, "", "vpc", "fip-release", fipB, "--yes", "--json")
			if code != tc.wantCode || deletes != tc.wantDeletes {
				t.Fatalf("%s: want code=%d deletes=%d, got code=%d deletes=%d out=%q err=%q",
					tc.name, tc.wantCode, tc.wantDeletes, code, deletes, out, errOut)
			}
		})
	}
}

func TestFipRelease_DuplicateOrConflictingProjectJSONCLI(t *testing.T) {
	const (
		fipB           = "00000000-0000-4000-8000-0000000000b5"
		fipIP          = "203.0.113.131"
		foreignProject = "99999999-9999-4999-8999-999999999999"
	)

	cases := []struct {
		name        string
		cardBody    string
		listRowBody string
		argv        []string
		wantCode    int
		wantDeletes int
	}{
		{
			name:        "card_dup_other_then_active",
			cardBody:    fmt.Sprintf(`{"id":%q,"ip_address":%q,"state":"free","project_id":%q,"project_id":%q}`, fipB, fipIP, foreignProject, pvProject),
			listRowBody: fmt.Sprintf(`{"id":%q,"ip_address":%q,"state":"free","project_id":%q}`, fipB, fipIP, pvProject),
			argv:        []string{"vpc", "fip-release", fipB, "--yes", "--json"},
			wantCode:    5,
			wantDeletes: 0,
		},
		{
			name:        "card_dup_active_then_other",
			cardBody:    fmt.Sprintf(`{"id":%q,"ip_address":%q,"state":"free","project_id":%q,"project_id":%q}`, fipB, fipIP, pvProject, foreignProject),
			listRowBody: fmt.Sprintf(`{"id":%q,"ip_address":%q,"state":"free","project_id":%q}`, fipB, fipIP, pvProject),
			argv:        []string{"vpc", "fip-release", fipB, "--yes", "--json"},
			wantCode:    5,
			wantDeletes: 0,
		},
		{
			name:        "card_project_id_vs_nested_uuid",
			cardBody:    fmt.Sprintf(`{"id":%q,"ip_address":%q,"state":"free","project":{"uuid":%q},"project_id":%q}`, fipB, fipIP, foreignProject, pvProject),
			listRowBody: fmt.Sprintf(`{"id":%q,"ip_address":%q,"state":"free","project_id":%q}`, fipB, fipIP, pvProject),
			argv:        []string{"vpc", "fip-release", fipB, "--yes", "--json"},
			wantCode:    5,
			wantDeletes: 0,
		},
		{
			name:        "list_by_ip_dup_other_then_active",
			cardBody:    fmt.Sprintf(`{"id":%q,"ip_address":%q,"state":"free","project_id":%q}`, fipB, fipIP, pvProject),
			listRowBody: fmt.Sprintf(`{"id":%q,"ip_address":%q,"state":"free","project_id":%q,"project_id":%q}`, fipB, fipIP, foreignProject, pvProject),
			argv:        []string{"vpc", "fip-release", "--ip-address", fipIP, "--yes", "--json"},
			wantCode:    5,
			wantDeletes: 0,
		},
		{
			name:        "consistent_nested_project_succeeds",
			cardBody:    fmt.Sprintf(`{"id":%q,"ip_address":%q,"state":"free","project_id":%q,"project":{"id":%q}}`, fipB, fipIP, pvProject, pvProject),
			listRowBody: fmt.Sprintf(`{"id":%q,"ip_address":%q,"state":"free","project_id":%q,"project":{"id":%q}}`, fipB, fipIP, pvProject, pvProject),
			argv:        []string{"vpc", "fip-release", fipB, "--yes", "--json"},
			wantCode:    0,
			wantDeletes: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := withParityWorld(t)
			t.Setenv("CLOUDRU_KEY_ID", "cli-test-key-id")
			t.Setenv("CLOUDRU_SECRET", "cli-test-secret")

			deletes := 0
			w.rt.extra = func(r *http.Request) (*http.Response, error) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips":
					return contractRT{status: http.StatusOK, body: fmt.Sprintf(`{"items":[%s],"total":1}`, tc.listRowBody)}.RoundTrip(r)
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips/"+fipB:
					return contractRT{status: http.StatusOK, body: tc.cardBody}.RoundTrip(r)
				case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/floating-ips/"+fipB:
					deletes++
					return contractRT{status: http.StatusNoContent, body: ""}.RoundTrip(r)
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

			code, out, errOut := runCLI(t, "", tc.argv...)
			if code != tc.wantCode || deletes != tc.wantDeletes {
				t.Fatalf("%s: want code=%d deletes=%d, got code=%d deletes=%d out=%q err=%q",
					tc.name, tc.wantCode, tc.wantDeletes, code, deletes, out, errOut)
			}
		})
	}
}

func TestDeleteRepeat_NestedForeignProject410CLI(t *testing.T) {
	const (
		resID          = "00000000-0000-4000-8000-0000000000b6"
		fipIP          = "203.0.113.132"
		foreignProject = "99999999-9999-4999-8999-999999999999"
	)

	projectKeys := []string{"id", "project_id", "projectId", "uuid", "projectID", "ID"}
	targets := []struct {
		name       string
		argv       []string
		getPath    string
		delPath    string
		liveBody   string
		code410    string
		msg410     string
		idField    string
		genuine410 string
	}{
		{
			name:       "disk",
			argv:       []string{"disk", "delete", resID, "--yes", "--json"},
			getPath:    "/api/v1/disks/" + resID,
			delPath:    "/api/v1/disks/" + resID,
			liveBody:   fmt.Sprintf(`{"id":%q,"name":"d1","state":"available","vms":[]}`, resID),
			code410:    "disk_gone",
			msg410:     "disk gone",
			idField:    "disk_id",
			genuine410: fmt.Sprintf(`{"code":"disk_gone","message":"disk gone","disk_id":%q,"project":{"uuid":%q}}`, resID, pvProject),
		},
		{
			name:       "fip",
			argv:       []string{"vpc", "fip-release", resID, "--yes", "--json"},
			getPath:    "/api/v1/floating-ips/" + resID,
			delPath:    "/api/v1/floating-ips/" + resID,
			liveBody:   fmt.Sprintf(`{"id":%q,"ip_address":%q,"state":"free","project_id":%q}`, resID, fipIP, pvProject),
			code410:    "floating_ip_gone",
			msg410:     "floating ip gone",
			idField:    "floating_ip_id",
			genuine410: fmt.Sprintf(`{"code":"floating_ip_gone","message":"floating ip gone","floating_ip_id":%q,"project":{"uuid":%q}}`, resID, pvProject),
		},
	}

	for _, target := range targets {
		for _, lang := range []string{i18n.RU, i18n.EN} {
			t.Run(target.name+"/"+lang, func(t *testing.T) {
				oldLang := i18n.Lang()
				t.Setenv("EVO_LANG", lang)
				i18n.SetLang(lang)
				t.Cleanup(func() { i18n.SetLang(oldLang) })

				w := withParityWorld(t)
				t.Setenv("CLOUDRU_KEY_ID", "cli-test-key-id")
				t.Setenv("CLOUDRU_SECRET", "cli-test-secret")

				mode := "live"
				body410 := ""
				deletes := 0
				w.rt.extra = func(r *http.Request) (*http.Response, error) {
					if r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips" {
						if mode == "live" {
							return contractRT{status: http.StatusOK, body: fmt.Sprintf(`{"items":[%s],"total":1}`, target.liveBody)}.RoundTrip(r)
						}
						return contractRT{status: http.StatusOK, body: `{"items":[],"total":0}`}.RoundTrip(r)
					}
					if r.Method == http.MethodGet && r.URL.Path == target.getPath {
						switch mode {
						case "live":
							return contractRT{status: http.StatusOK, body: target.liveBody}.RoundTrip(r)
						case "410":
							return contractRT{status: http.StatusGone, body: body410}.RoundTrip(r)
						}
					}
					if r.Method == http.MethodDelete && r.URL.Path == target.delPath {
						deletes++
						mode = "410"
						return contractRT{status: http.StatusServiceUnavailable, body: `{"message":"gateway unavailable"}`}.RoundTrip(r)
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

				// Step 1: initial DELETE hits 503 -> 1 open receipt.
				code, out, errOut := runCLI(t, "", target.argv...)
				if code != 5 || deletes != 1 {
					t.Fatalf("step 1: code=%d deletes=%d out=%q err=%q", code, deletes, out, errOut)
				}
				if pending := intent.Pending(intent.Dir(w.dir)); len(pending) != 1 {
					t.Fatalf("step 1 pending = %d, want 1", len(pending))
				}

				// Step 2: every nested foreign project variant in 410 returns API_ERROR (exit 5),
				// preserves the single open receipt, and sends 0 additional DELETEs.
				for _, pk := range projectKeys {
					body410 = fmt.Sprintf(`{"code":%q,"message":%q,%q:%q,"project":{%q:%q}}`,
						target.code410, target.msg410, target.idField, resID, pk, foreignProject)
					code, out, errOut = runCLI(t, "", target.argv...)
					if code != 5 || deletes != 1 {
						t.Fatalf("foreign project.%s: want exit 5 and deletes=1, got code=%d deletes=%d out=%q err=%q",
							pk, code, deletes, out, errOut)
					}
					if pending := intent.Pending(intent.Dir(w.dir)); len(pending) != 1 {
						t.Fatalf("foreign project.%s closed receipt: got %d, want 1", pk, len(pending))
					}
				}

				// Step 3: genuine 410 with matching project settles the receipt (1 -> 0) and sends 0 new DELETEs.
				body410 = target.genuine410
				code, out, errOut = runCLI(t, "", target.argv...)
				if code != 0 || deletes != 1 {
					t.Fatalf("genuine 410: want exit 0 and deletes=1, got code=%d deletes=%d out=%q err=%q",
						code, deletes, out, errOut)
				}
				var m map[string]any
				if err := json.Unmarshal([]byte(out), &m); err != nil {
					t.Fatalf("genuine 410 invalid JSON %q: %v", out, err)
				}
				prev, _ := m["previous_delete"].(map[string]any)
				if m["status"] != "already_deleted" || prev == nil || prev["sent"] != true || prev["settled"] != true {
					t.Fatalf("genuine 410 missing previous_delete: %s", out)
				}
				if pending := intent.Pending(intent.Dir(w.dir)); len(pending) != 0 {
					t.Fatalf("genuine 410 left receipts open: %+v", pending)
				}
			})
		}
	}
}

func TestFipRelease_LegacyR2SpacedReceiptCLI(t *testing.T) {
	const (
		fipA     = "00000000-0000-4000-8000-0000000000b7"
		fipB     = "00000000-0000-4000-8000-0000000000b8"
		fipIP    = "203.0.113.133"
		spacedIP = "  203.0.113.133  "
	)

	for _, repeatIP := range []string{spacedIP, fipIP} {
		t.Run("absent/"+strings.TrimSpace(repeatIP)+"/"+fmt.Sprintf("spaced_%v", repeatIP == spacedIP), func(t *testing.T) {
			w := withParityWorld(t)
			t.Setenv("CLOUDRU_KEY_ID", "cli-test-key-id")
			t.Setenv("CLOUDRU_SECRET", "cli-test-secret")

			deletes := 0
			w.rt.extra = func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips" {
					return contractRT{status: http.StatusOK, body: `{"items":[],"total":0}`}.RoundTrip(r)
				}
				if r.Method == http.MethodDelete {
					deletes++
					return contractRT{status: http.StatusNoContent, body: ""}.RoundTrip(r)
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

			eng, err := toolEngine(nil)
			if err != nil {
				t.Fatalf("toolEngine: %v", err)
			}
			legacy, err := intent.Open(intent.Dir(w.dir), intent.Intent{
				Tool:           "release_floating_ip",
				Name:           spacedIP,
				Target:         "id=" + fipA,
				ProjectID:      pvProject,
				Key:            eng.Maker(),
				KeyFingerprint: intent.KeyFingerprint(eng.Config.KeyID),
				StartedAt:      clock.Now().Add(-time.Minute),
				Counts:         true,
				Sent:           true,
				Canon:          []byte(fmt.Sprintf(`{"ip_address":%q}`, spacedIP)),
			})
			if err != nil {
				t.Fatalf("open legacy receipt: %v", err)
			}
			intent.End(legacy, history.Outcome{Result: history.Unknown})

			code, out, errOut := runCLI(t, "", "vpc", "fip-release", "--ip-address", repeatIP, "--yes", "--json")
			if code != 0 || deletes != 0 {
				t.Fatalf("absent repeat (%q): want exit 0 and 0 DELETE, got code=%d deletes=%d out=%q err=%q",
					repeatIP, code, deletes, out, errOut)
			}
			var m map[string]any
			if err := json.Unmarshal([]byte(out), &m); err != nil {
				t.Fatalf("invalid json %q: %v", out, err)
			}
			prev, _ := m["previous_delete"].(map[string]any)
			if m["status"] != "already_deleted" || prev == nil || prev["sent"] != true || prev["settled"] != true {
				t.Fatalf("absent repeat (%q) missing settled previous_delete: %s", repeatIP, out)
			}
			if pending := intent.Pending(intent.Dir(w.dir)); len(pending) != 0 {
				t.Fatalf("absent repeat (%q) left receipts open: %+v", repeatIP, pending)
			}
		})

		t.Run("reassigned/"+fmt.Sprintf("spaced_%v", repeatIP == spacedIP), func(t *testing.T) {
			w := withParityWorld(t)
			t.Setenv("CLOUDRU_KEY_ID", "cli-test-key-id")
			t.Setenv("CLOUDRU_SECRET", "cli-test-secret")

			deletesB := 0
			w.rt.extra = func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips" {
					body := fmt.Sprintf(`{"items":[{"id":%q,"ip_address":%q,"state":"free","project_id":%q}],"total":1}`, fipB, fipIP, pvProject)
					return contractRT{status: http.StatusOK, body: body}.RoundTrip(r)
				}
				if r.Method == http.MethodDelete && r.URL.Path == "/api/v1/floating-ips/"+fipB {
					deletesB++
					return contractRT{status: http.StatusNoContent, body: ""}.RoundTrip(r)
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

			eng, err := toolEngine(nil)
			if err != nil {
				t.Fatalf("toolEngine: %v", err)
			}
			legacy, err := intent.Open(intent.Dir(w.dir), intent.Intent{
				Tool:           "release_floating_ip",
				Name:           spacedIP,
				Target:         "id=" + fipA,
				ProjectID:      pvProject,
				Key:            eng.Maker(),
				KeyFingerprint: intent.KeyFingerprint(eng.Config.KeyID),
				StartedAt:      clock.Now().Add(-time.Minute),
				Counts:         true,
				Sent:           true,
				Canon:          []byte(fmt.Sprintf(`{"ip_address":%q}`, spacedIP)),
			})
			if err != nil {
				t.Fatalf("open legacy receipt: %v", err)
			}
			intent.End(legacy, history.Outcome{Result: history.Unknown})

			code, out, errOut := runCLI(t, "", "vpc", "fip-release", "--ip-address", repeatIP, "--yes", "--json")
			if code != 1 || deletesB != 0 {
				t.Fatalf("reassigned repeat (%q): want exit 1 and 0 DELETE for B, got code=%d delB=%d out=%q err=%q",
					repeatIP, code, deletesB, out, errOut)
			}
			if pending := intent.Pending(intent.Dir(w.dir)); len(pending) != 1 || pending[0].Target != "id="+fipA {
				t.Fatalf("reassigned repeat (%q) must preserve legacy receipt A, got %+v", repeatIP, pending)
			}
		})
	}
}

func snapshotCLIDirFiles(t *testing.T, root string) map[string][]byte {
	t.Helper()
	snap := make(map[string][]byte)
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == root {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if d.IsDir() {
			snap[rel+"/"] = nil
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		snap[rel] = data
		return nil
	})
	if err != nil && !os.IsNotExist(err) {
		t.Fatalf("snapshot %s: %v", root, err)
	}
	return snap
}

func TestDryRunVpcRouteDeleteReceiptImmutableCLI(t *testing.T) {
	const (
		vpcID   = "11111111-1111-4111-8111-111111111111"
		routeID = "22222222-2222-4222-8222-222222222222"
		opID1   = "33333333-3333-4333-8333-333333333333"
		opID2   = "44444444-4444-4444-8444-444444444444"
	)

	cases := []struct {
		name              string
		routeStatus       string
		opDone            bool
		opFailed          bool
		readonlyGenDir    bool
		blockGenWithFile  bool
		wantStatus        string
		wantPreview       bool
		wantOpID          string
		wantNextTool      string
		verifyNormalRetry bool
	}{
		{
			name:              "refused_standalone_receipt",
			routeStatus:       "ROUTE_STATUS_CREATED",
			opDone:            true,
			opFailed:          true,
			wantStatus:        "dry_run",
			wantPreview:       true,
			verifyNormalRetry: true,
		},
		{
			name:           "readonly_deleting_gen",
			routeStatus:    "ROUTE_STATUS_CREATED",
			opDone:         true,
			opFailed:       true,
			readonlyGenDir: true,
			wantStatus:     "dry_run",
			wantPreview:    true,
		},
		{
			name:             "blocked_deleting_gen_file",
			routeStatus:      "ROUTE_STATUS_CREATED",
			opDone:           true,
			opFailed:         true,
			blockGenWithFile: true,
			wantStatus:       "dry_run",
			wantPreview:      true,
		},
		{
			name:         "pending_operation",
			routeStatus:  "ROUTE_STATUS_DELETING",
			opDone:       false,
			opFailed:     false,
			wantStatus:   "deleting",
			wantOpID:     opID1,
			wantNextTool: "vpc_operation",
		},
		{
			name:        "terminal_resource_already_deleted",
			routeStatus: "ROUTE_STATUS_DELETED",
			opDone:      true,
			opFailed:    false,
			wantStatus:  "already_deleted",
		},
		{
			name:        "deleting_status_refused_operation",
			routeStatus: "ROUTE_STATUS_DELETING",
			opDone:      true,
			opFailed:    true,
			wantStatus:  "deleting",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := withParityWorld(t)
			t.Setenv("CLOUDRU_KEY_ID", "test-key-id")
			t.Setenv("CLOUDRU_SECRET", "test-key-secret")

			routeStatus := "ROUTE_STATUS_CREATED"
			opDone := false
			opFailed := false
			deletes := 0

			w.rt.extra = func(r *http.Request) (*http.Response, error) {
				if r.URL.Host != "vpc.api.cloud.ru" {
					return nil, nil
				}
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/v1/vpcs/"+vpcID:
					return contractRT{status: http.StatusOK, body: fmt.Sprintf(`{"id":%q,"name":"default","projectId":%q}`, vpcID, pvProject)}.RoundTrip(r)
				case r.Method == http.MethodGet && r.URL.Path == "/v1/vpcs/"+vpcID+"/routes/static":
					body := fmt.Sprintf(
						`{"routes":[{"id":%q,"subnet":"192.0.2.0/24","status":%q,"vpcId":%q}],"total":1}`,
						routeID, routeStatus, vpcID,
					)
					return contractRT{status: http.StatusOK, body: body}.RoundTrip(r)
				case r.Method == http.MethodDelete && r.URL.Path == "/v1/vpcs/"+vpcID+"/routes/static/"+routeID:
					deletes++
					op := opID1
					if deletes > 1 {
						op = opID2
					}
					routeStatus = "ROUTE_STATUS_DELETING"
					return contractRT{status: http.StatusOK, body: fmt.Sprintf(`{"id":%q,"done":false,"resourceId":%q}`, op, routeID)}.RoundTrip(r)
				case r.Method == http.MethodGet && r.URL.Path == "/v1/vpcs/operations/"+opID1:
					op := map[string]any{"id": opID1, "done": opDone, "resourceId": routeID}
					if opFailed {
						op["error"] = map[string]any{"code": 13, "message": "delete failed"}
					}
					b, _ := json.Marshal(op)
					return contractRT{status: http.StatusOK, body: string(b)}.RoundTrip(r)
				}
				return nil, nil
			}

			// Step 1: initial confirmed DELETE creates standalone receipt and generation file.
			code1, out1, errOut1 := runCLI(t, "", "vpc", "route-delete", vpcID, routeID, "--yes", "--json")
			if code1 != 0 || deletes != 1 {
				t.Fatalf("step 1: code=%d deletes=%d out=%q err=%q", code1, deletes, out1, errOut1)
			}
			_ = w.rt.takeWrites()

			// Transition to target test state.
			routeStatus = tc.routeStatus
			opDone = tc.opDone
			opFailed = tc.opFailed

			genDir := filepath.Join(intent.Dir(w.dir), "deleting-gen")
			if tc.blockGenWithFile {
				if err := os.RemoveAll(genDir); err != nil {
					t.Fatalf("remove deleting-gen dir: %v", err)
				}
				if err := os.WriteFile(genDir, []byte("blocked"), 0o600); err != nil {
					t.Fatalf("write deleting-gen blocker file: %v", err)
				}
			}
			if tc.readonlyGenDir && runtime.GOOS != "windows" && os.Geteuid() != 0 {
				if err := os.Chmod(genDir, 0o500); err != nil {
					t.Fatalf("chmod deleting-gen read-only: %v", err)
				}
				t.Cleanup(func() { _ = os.Chmod(genDir, 0o700) })
			}

			before := snapshotCLIDirFiles(t, intent.Dir(w.dir))

			// Step 2: --dry-run --json must exit 0, send 0 DELETEs, and leave all local state unchanged.
			codeDry, outDry, errDry := runCLI(t, "", "--dry-run", "--json", "vpc", "route-delete", vpcID, routeID)
			if codeDry != 0 || deletes != 1 || len(w.rt.takeWrites()) != 0 {
				t.Fatalf("dry-run: code=%d deletes=%d out=%q err=%q", codeDry, deletes, outDry, errDry)
			}
			var mDry map[string]any
			if err := json.Unmarshal([]byte(outDry), &mDry); err != nil {
				t.Fatalf("dry-run invalid JSON %q: %v", outDry, err)
			}
			if mDry["status"] != tc.wantStatus {
				t.Fatalf("dry-run status=%v, want %s: %s", mDry["status"], tc.wantStatus, outDry)
			}
			if tc.wantPreview && mDry["preview"] == nil {
				t.Fatalf("dry-run expected preview, got: %s", outDry)
			}
			if tc.wantOpID != "" {
				nextDry, _ := mDry["next_args"].(map[string]any)
				if mDry["operation_id"] != tc.wantOpID || mDry["next_tool"] != tc.wantNextTool || nextDry["operation_id"] != tc.wantOpID {
					t.Fatalf("dry-run pending operation lost fields: %s", outDry)
				}
			}
			after := snapshotCLIDirFiles(t, intent.Dir(w.dir))
			if !maps.EqualFunc(before, after, bytes.Equal) {
				t.Fatalf("dry-run %s mutated local state:\nbefore keys=%v\nafter  keys=%v",
					tc.name, slices.Sorted(maps.Keys(before)), slices.Sorted(maps.Keys(after)))
			}

			if tc.verifyNormalRetry {
				// Unconfirmed CLI preview (without --yes) leaves receipts and generation files untouched with 0 additional DELETEs.
				beforePrev := snapshotCLIDirFiles(t, intent.Dir(w.dir))
				codePrev, outPrev, errPrev := runCLI(t, "", "--json", "vpc", "route-delete", vpcID, routeID)
				if codePrev != 3 || deletes != 1 || len(w.rt.takeWrites()) != 0 {
					t.Fatalf("normal preview: code=%d deletes=%d out=%q err=%q", codePrev, deletes, outPrev, errPrev)
				}
				afterPrev := snapshotCLIDirFiles(t, intent.Dir(w.dir))
				if !maps.EqualFunc(beforePrev, afterPrev, bytes.Equal) {
					t.Fatalf("normal preview %s mutated local state:\nbefore keys=%v\nafter  keys=%v",
						tc.name, slices.Sorted(maps.Keys(beforePrev)), slices.Sorted(maps.Keys(afterPrev)))
				}
				deletingDir := filepath.Join(intent.Dir(w.dir), "deleting")
				entries, err := os.ReadDir(deletingDir)
				if err != nil {
					t.Fatalf("read deleting dir: %v", err)
				}
				if len(entries) != 1 {
					t.Fatalf("normal preview expected refused receipt preserved, got %d files", len(entries))
				}

				// Subsequent confirmed delete retires the refused receipt, sends 1 new DELETE, and stores the new receipt.
				codeRetry, outRetry, errRetry := runCLI(t, "", "--yes", "--json", "vpc", "route-delete", vpcID, routeID)
				if codeRetry != 0 || deletes != 2 {
					t.Fatalf("confirmed retry: code=%d deletes=%d out=%q err=%q", codeRetry, deletes, outRetry, errRetry)
				}
				var mRetry map[string]any
				if err := json.Unmarshal([]byte(outRetry), &mRetry); err != nil {
					t.Fatalf("confirmed retry invalid JSON %q: %v", outRetry, err)
				}
				if mRetry["status"] != "deleting" || mRetry["operation_id"] != opID2 || mRetry["next_tool"] != "vpc_operation" {
					t.Fatalf("confirmed retry unexpected answer: %s", outRetry)
				}
			}
		})
	}
}

func readSingleStandaloneDeleteGen(t *testing.T, stateRoot string) uint64 {
	t.Helper()
	genDir := filepath.Join(intent.Dir(stateRoot), "deleting-gen")
	entries, err := os.ReadDir(genDir)
	if err != nil {
		t.Fatalf("read deleting-gen dir: %v", err)
	}
	var genFiles []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".gen") {
			genFiles = append(genFiles, e.Name())
		}
	}
	if len(genFiles) != 1 {
		t.Fatalf("expected 1 deleting-gen file, got %v", genFiles)
	}
	raw, err := os.ReadFile(filepath.Join(genDir, genFiles[0]))
	if err != nil {
		t.Fatalf("read deleting-gen file: %v", err)
	}
	v, err := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil {
		t.Fatalf("parse deleting-gen %q: %v", raw, err)
	}
	return v
}

func TestVpcRouteDelete_CLIYesDelayedFirstOpPollStopsAfterConcurrentHTTP400(t *testing.T) {
	const (
		vpcID   = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaa81"
		routeID = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaa82"
		opID1   = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaa83"
		opID3   = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaa85"
	)

	cases := []struct {
		name              string
		competitor        string
		thirdDeleteStatus int
		thirdDeleteBody   string
	}{
		{
			name:              "cli_a_and_cli_b/third_delete_rejected",
			competitor:        "cli",
			thirdDeleteStatus: http.StatusConflict,
			thirdDeleteBody:   `{"code":9,"message":"unexpected third delete"}`,
		},
		{
			name:              "cli_a_and_cli_b/third_delete_accepted",
			competitor:        "cli",
			thirdDeleteStatus: http.StatusOK,
			thirdDeleteBody:   fmt.Sprintf(`{"id":%q,"done":false,"resourceId":%q}`, opID3, routeID),
		},
		{
			name:              "cli_a_and_mcp_b/third_delete_rejected",
			competitor:        "mcp",
			thirdDeleteStatus: http.StatusConflict,
			thirdDeleteBody:   `{"code":9,"message":"unexpected third delete"}`,
		},
		{
			name:              "cli_a_and_mcp_b/third_delete_accepted",
			competitor:        "mcp",
			thirdDeleteStatus: http.StatusOK,
			thirdDeleteBody:   fmt.Sprintf(`{"id":%q,"done":false,"resourceId":%q}`, opID3, routeID),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := withParityWorld(t)
			t.Setenv("CLOUDRU_KEY_ID", "test-key-id")
			t.Setenv("CLOUDRU_SECRET", "test-key-secret")

			var (
				deletes             atomic.Int32
				op1Polls            atomic.Int32
				delayNextOp1Poll    atomic.Bool
				op1Failed           atomic.Bool
				routeStatusMu       sync.Mutex
				routeStatus         = "ROUTE_STATUS_CREATED"
				aInFirstOpPoll      = make(chan struct{})
				releaseAFirstOpPoll = make(chan struct{})
				aInPollOnce         sync.Once
			)

			w.rt.extra = func(r *http.Request) (*http.Response, error) {
				if r.URL.Host != "vpc.api.cloud.ru" {
					return nil, nil
				}
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/v1/vpcs/"+vpcID:
					return contractRT{status: http.StatusOK, body: fmt.Sprintf(`{"id":%q,"name":"default","projectId":%q}`, vpcID, pvProject)}.RoundTrip(r)
				case r.Method == http.MethodGet && r.URL.Path == "/v1/vpcs/"+vpcID+"/routes/static":
					routeStatusMu.Lock()
					st := routeStatus
					routeStatusMu.Unlock()
					body := fmt.Sprintf(
						`{"routes":[{"id":%q,"subnet":"192.0.2.0/24","status":%q,"vpcId":%q}],"total":1}`,
						routeID, st, vpcID,
					)
					return contractRT{status: http.StatusOK, body: body}.RoundTrip(r)
				case r.Method == http.MethodDelete && r.URL.Path == "/v1/vpcs/"+vpcID+"/routes/static/"+routeID:
					switch deletes.Add(1) {
					case 1:
						return contractRT{status: http.StatusOK, body: fmt.Sprintf(`{"id":%q,"done":false,"resourceId":%q}`, opID1, routeID)}.RoundTrip(r)
					case 2:
						return contractRT{status: http.StatusBadRequest, body: `{"code":3,"message":"invalid route state"}`}.RoundTrip(r)
					default:
						return contractRT{status: tc.thirdDeleteStatus, body: tc.thirdDeleteBody}.RoundTrip(r)
					}
				case r.Method == http.MethodGet && r.URL.Path == "/v1/vpcs/operations/"+opID1:
					n := op1Polls.Add(1)
					if delayNextOp1Poll.Load() && n == 1 {
						// Delay CLI A's 1st GET op1 inside its preview/plan phase.
						aInPollOnce.Do(func() { close(aInFirstOpPoll) })
						<-releaseAFirstOpPoll
					}
					op := map[string]any{"id": opID1, "done": op1Failed.Load(), "resourceId": routeID}
					if op1Failed.Load() {
						op["error"] = map[string]any{"code": 13, "message": "delete failed"}
					}
					b, _ := json.Marshal(op)
					return contractRT{status: http.StatusOK, body: string(b)}.RoundTrip(r)
				}
				return nil, nil
			}

			// Step 1: initial confirmed CLI DELETE creates op1 (done:false) at gen == 2.
			code1, out1, errOut1 := runCLI(t, "", "vpc", "route-delete", vpcID, routeID, "--yes", "--json")
			if code1 != 0 || deletes.Load() != 1 {
				t.Fatalf("initial delete: code=%d deletes=%d out=%q err=%q", code1, deletes.Load(), out1, errOut1)
			}
			genBeforeRace := readSingleStandaloneDeleteGen(t, w.dir)
			if genBeforeRace == 0 {
				t.Fatalf("expected non-zero deleting-gen after initial delete")
			}

			// Transition op1 to refused while route remains live, and arm delay on A's 1st GET op1.
			op1Failed.Store(true)
			delayNextOp1Poll.Store(true)

			// Step 2: start CLI A (`evo vpc route-delete ... --yes --json`) and pause it in its 1st GET op1.
			var (
				codeA   int
				outA    string
				errOutA string
				doneA   = make(chan struct{})
			)
			go func() {
				defer close(doneA)
				codeA, outA, errOutA = runCLI(t, "", "vpc", "route-delete", vpcID, routeID, "--yes", "--json")
			}()
			<-aInFirstOpPoll

			// Step 3: while A is paused in its 1st GET op1, competitor B observes op1 refused,
			// sends DELETE #2 -> HTTP 400 (removing receipt and advancing deleting-gen/), and exits.
			regB := newRegistry()
			tlB, ok := regB.Lookup("vpc_route_delete")
			if !ok {
				close(releaseAFirstOpPoll)
				<-doneA
				t.Fatal("missing vpc_route_delete tool")
			}
			switch tc.competitor {
			case "cli":
				cmdB := &cobra.Command{Use: "route-delete"}
				var outB, errBufB bytes.Buffer
				cmdB.SetOut(&outB)
				cmdB.SetErr(&errBufB)
				cmdB.SetContext(withRegistry(context.Background(), regB))
				textB, errB := invokeTool(cmdB.Context(), cmdB, tlB, map[string]any{"vpc_id": vpcID, "route_id": routeID}, true, toolHints{})
				if errB == nil {
					close(releaseAFirstOpPoll)
					<-doneA
					t.Fatalf("CLI B expected HTTP 400 error, got nil text=%q out=%q err=%q", textB, outB.String(), errBufB.String())
				}
			case "mcp":
				textB, isErrB := tlB.Handler(context.Background(), map[string]any{"vpc_id": vpcID, "route_id": routeID, "confirmed": true})
				if !isErrB {
					close(releaseAFirstOpPoll)
					<-doneA
					t.Fatalf("MCP B expected HTTP 400 error, got ok text=%q", textB)
				}
			default:
				close(releaseAFirstOpPoll)
				<-doneA
				t.Fatalf("unknown competitor %q", tc.competitor)
			}

			if got := deletes.Load(); got != 2 {
				close(releaseAFirstOpPoll)
				<-doneA
				t.Fatalf("after competitor B: expected 2 DELETEs, got %d", got)
			}
			genAfterB := readSingleStandaloneDeleteGen(t, w.dir)
			if genAfterB <= genBeforeRace {
				close(releaseAFirstOpPoll)
				<-doneA
				t.Fatalf("expected deleting-gen to advance after competitor B: before=%d after=%d", genBeforeRace, genAfterB)
			}
			if entries, err := os.ReadDir(filepath.Join(intent.Dir(w.dir), "deleting")); err == nil && len(entries) != 0 {
				close(releaseAFirstOpPoll)
				<-doneA
				t.Fatalf("expected deleting/ empty after competitor B HTTP 400, got %v", entries)
			}

			// Step 4: release CLI A; A MUST preserve its pre-preview generation snapshot into
			// the --yes execution phase, stop with CONFIRMATION_REQUIRED, and send NO 3rd DELETE.
			close(releaseAFirstOpPoll)
			<-doneA

			if got := deletes.Load(); got != 2 {
				t.Fatalf("stale CLI A sent a 3rd DELETE: total deletes=%d, want 2 (codeA=%d outA=%q errA=%q)", got, codeA, outA, errOutA)
			}
			if codeA != clerrors.ExitConfirmationRequired {
				t.Fatalf("stale CLI A exit code=%d, want %d (CONFIRMATION_REQUIRED); out=%q err=%q", codeA, clerrors.ExitConfirmationRequired, outA, errOutA)
			}
			var errObj map[string]any
			dec := json.NewDecoder(strings.NewReader(errOutA))
			for dec.More() {
				var obj map[string]any
				if err := dec.Decode(&obj); err != nil {
					t.Fatalf("stale CLI A emitted invalid JSON on stderr: %q (%v)", errOutA, err)
				}
				if e, ok := obj["error"].(map[string]any); ok {
					errObj = e
				}
			}
			if errObj == nil || errObj["reason"] != clerrors.CodeConfirmationRequired {
				t.Fatalf("stale CLI A expected CONFIRMATION_REQUIRED error payload, got out=%q err=%q", outA, errOutA)
			}
			details, _ := errObj["details"].(map[string]any)
			if details["status"] != "confirmation_required" {
				t.Fatalf("stale CLI A expected confirmation_required details, got out=%q err=%q", outA, errOutA)
			}
			genAfterA := readSingleStandaloneDeleteGen(t, w.dir)
			if genAfterA != genAfterB {
				t.Fatalf("stale CLI A mutated deleting-gen/: afterB=%d afterA=%d", genAfterB, genAfterA)
			}
			if entries, err := os.ReadDir(filepath.Join(intent.Dir(w.dir), "deleting")); err == nil && len(entries) != 0 {
				t.Fatalf("stale CLI A recreated receipt in deleting/: %v", entries)
			}
		})
	}
}
