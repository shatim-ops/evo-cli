// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

func newDeleteRegressionRegistry(t *testing.T, rt http.RoundTripper, dir string) *Registry {
	t.Helper()
	stackHome(t)
	old := httpretry.DefaultBase
	httpretry.DefaultBase = rt
	t.Cleanup(func() { httpretry.DefaultBase = old })

	cloud := provision.NewCloudRuAdapter(&http.Client{Transport: rt}, "")
	cloud.Backoff = time.Millisecond
	r := New(func(map[string]any) (*engine.Engine, error) {
		var buf bytes.Buffer
		return &engine.Engine{
			Config:   config.Config{ProjectID: dbaasProject, KeyID: "k-reg", Secret: "s-reg"},
			Auth:     staticToken{},
			Cloud:    cloud,
			Printer:  output.NewWithWriter(&buf, output.ModeText, false),
			StateDir: dir,
		}, nil
	})
	r.SetStateDir(dir)
	return r
}

func jsonResponse(status int, body any) *http.Response {
	rec := httptest.NewRecorder()
	rec.Header().Set("Content-Type", "application/json")
	rec.WriteHeader(status)
	switch v := body.(type) {
	case string:
		_, _ = io.WriteString(rec, v)
	default:
		b, _ := json.Marshal(v)
		_, _ = rec.Write(b)
	}
	return rec.Result()
}

func TestReleaseFloatingIPByIP_ReceiptSettledOnRepeat(t *testing.T) {
	const (
		fipID = "22222222-2222-4222-8222-222222222222"
		fipIP = "203.0.113.11"
	)

	t.Run("settled_when_absent_after_503", func(t *testing.T) {
		var mu sync.Mutex
		phase := "live"
		deletes := 0
		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			mu.Lock()
			cur := phase
			mu.Unlock()
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips":
				if cur == "live" {
					return jsonResponse(http.StatusOK, map[string]any{
						"items": []any{map[string]any{
							"id":         fipID,
							"ip_address": fipIP,
							"state":      "free",
							"project_id": dbaasProject,
						}},
						"total": 1,
					}), nil
				}
				return jsonResponse(http.StatusOK, map[string]any{"items": []any{}, "total": 0}), nil
			case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/floating-ips/"+fipID:
				mu.Lock()
				deletes++
				phase = "absent"
				mu.Unlock()
				return jsonResponse(http.StatusServiceUnavailable, `{"message":"gateway unavailable"}`), nil
			default:
				return jsonResponse(http.StatusNotFound, `{"code":"not_found","message":"not found"}`), nil
			}
		})

		dir := t.TempDir()
		r := newDeleteRegressionRegistry(t, rt, dir)

		// 1. Confirmed call hits 503 after DELETE is sent.
		first, firstText, firstErr := callNamed(t, r, "release_floating_ip", map[string]any{
			"ip_address": fipIP,
			"confirmed":  true,
		})
		if !firstErr || first["reason"] != clerrors.CodeAPIError {
			t.Fatalf("first call: want API_ERROR, got err=%v %s", firstErr, firstText)
		}
		if hint, _ := first["hint"].(string); !strings.Contains(hint, "503") || !strings.Contains(hint, "list_floating_ips") {
			t.Fatalf("first call hint must report uncertain 503 outcome and list_floating_ips: %q", hint)
		}
		if deletes != 1 {
			t.Fatalf("deletes = %d, want 1", deletes)
		}

		pending := intent.Pending(intent.Dir(dir))
		if len(pending) != 1 {
			t.Fatalf("pending intents = %d, want 1: %+v", len(pending), pending)
		}
		if pending[0].Name != fipIP || pending[0].Target != "id="+fipID || pending[0].ProjectID != dbaasProject || !pending[0].Sent {
			t.Fatalf("receipt missing ip/uuid/project/sent: %+v", pending[0])
		}
		notes := r.PendingNotes(dir)
		if len(notes) != 1 {
			t.Fatalf("PendingNotes = %v, want 1 note", notes)
		}
		if strings.Contains(notes[0], "(no name)") || strings.Contains(notes[0], "(без имени)") {
			t.Fatalf("PendingNotes must not print (no name): %q", notes[0])
		}
		for _, want := range []string{fipIP, fipID, "list_floating_ips"} {
			if !strings.Contains(notes[0], want) {
				t.Fatalf("PendingNotes %q missing %q", notes[0], want)
			}
		}

		// 2. Unconfirmed repeat keeps the receipt open and surfaces pending_operations.
		unconf, unconfText, unconfErr := callNamed(t, r, "release_floating_ip", map[string]any{
			"ip_address": fipIP,
		})
		if unconfErr || unconf["status"] != "already_deleted" || deletes != 1 {
			t.Fatalf("unconfirmed repeat: err=%v deletes=%d text=%s", unconfErr, deletes, unconfText)
		}
		if _, hasPending := unconf["pending_operations"]; !hasPending {
			t.Fatalf("unconfirmed repeat should report pending_operations: %s", unconfText)
		}
		if got := intent.Pending(intent.Dir(dir)); len(got) != 1 {
			t.Fatalf("unconfirmed repeat must keep receipt open, got %d", len(got))
		}

		// 3. Confirmed repeat with the same arguments settles the receipt cleanly.
		again, againText, againErr := callNamed(t, r, "release_floating_ip", map[string]any{
			"ip_address": fipIP,
			"confirmed":  true,
		})
		if againErr || again["status"] != "already_deleted" || again["existed"] != false || deletes != 1 {
			t.Fatalf("confirmed repeat: err=%v deletes=%d text=%s", againErr, deletes, againText)
		}
		if got := intent.Pending(intent.Dir(dir)); len(got) != 0 {
			t.Fatalf("confirmed repeat did not close receipt: %+v", got)
		}
		if _, hasPending := again["pending_operations"]; hasPending {
			t.Fatalf("confirmed repeat still returned pending_operations: %s", againText)
		}
		prev, _ := again["previous_delete"].(map[string]any)
		if prev == nil || prev["sent"] != true || prev["settled"] != true || prev["name"] != fipIP || prev["target"] != "id="+fipID {
			t.Fatalf("confirmed repeat missing settled previous_delete facts: %s", againText)
		}
		if !slices.Contains(stringList(again["_untrusted"]), "previous_delete") {
			t.Fatalf("previous_delete must be listed in _untrusted: %s", againText)
		}
		if note, _ := again["note"].(string); strings.Contains(note, "is wrong") || strings.Contains(note, "указан неверно") {
			t.Fatalf("confirmed repeat after prior DELETE must not suggest wrong IP/ID: %q", note)
		}

		// 4. Subsequent repeat sees no lingering receipt.
		r2 := newDeleteRegressionRegistry(t, rt, dir)
		third, thirdText, thirdErr := callNamed(t, r2, "release_floating_ip", map[string]any{
			"ip_address": fipIP,
			"confirmed":  true,
		})
		if thirdErr || third["status"] != "already_deleted" {
			t.Fatalf("third call: err=%v text=%s", thirdErr, thirdText)
		}
		if _, hasPending := third["pending_operations"]; hasPending {
			t.Fatalf("third call must have no pending_operations: %s", thirdText)
		}
	})

	t.Run("not_settled_on_incomplete_list_read", func(t *testing.T) {
		var mu sync.Mutex
		phase := "live"
		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			mu.Lock()
			cur := phase
			mu.Unlock()
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips":
				if cur == "live" {
					return jsonResponse(http.StatusOK, map[string]any{
						"items": []any{map[string]any{
							"id": fipID, "ip_address": fipIP, "state": "free", "project_id": dbaasProject,
						}},
						"total": 1,
					}), nil
				}
				// Incomplete page: total=2 with 0 items must fail and keep receipt open.
				return jsonResponse(http.StatusOK, map[string]any{"items": []any{}, "total": 2}), nil
			case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/floating-ips/"+fipID:
				mu.Lock()
				phase = "incomplete"
				mu.Unlock()
				return jsonResponse(http.StatusServiceUnavailable, `{"message":"gateway unavailable"}`), nil
			default:
				return jsonResponse(http.StatusNotFound, `{"code":"not_found","message":"not found"}`), nil
			}
		})

		dir := t.TempDir()
		r := newDeleteRegressionRegistry(t, rt, dir)
		_, _, firstErr := callNamed(t, r, "release_floating_ip", map[string]any{"ip_address": fipIP, "confirmed": true})
		if !firstErr {
			t.Fatal("expected first call to fail with 503")
		}
		_, secondText, secondErr := callNamed(t, r, "release_floating_ip", map[string]any{"ip_address": fipIP, "confirmed": true})
		if !secondErr {
			t.Fatalf("incomplete list read must fail rather than settle: %s", secondText)
		}
		if got := intent.Pending(intent.Dir(dir)); len(got) != 1 {
			t.Fatalf("incomplete list read must keep receipt open, got %d", len(got))
		}
	})
}

func TestDeleteConfirmedRepeat_PreservesPriorSendContext(t *testing.T) {
	const (
		resID = "22222222-2222-4222-8222-222222222222"
		vpcID = "33333333-3333-4333-8333-333333333333"
	)

	targets := []struct {
		name      string
		tool      string
		args      map[string]any
		liveState string
		delState  string
		termState string
		buildRT   func(phase *string, deletes *int) http.RoundTripper
	}{
		{
			name:      "disk_delete",
			tool:      "disk_delete",
			args:      map[string]any{"disk_id": resID},
			liveState: "available",
			delState:  "deleting",
			termState: "deleted",
			buildRT: func(phase *string, deletes *int) http.RoundTripper {
				return roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if r.URL.Path == "/api/v1/disks/"+resID {
						if r.Method == http.MethodDelete {
							*deletes++
							return jsonResponse(http.StatusServiceUnavailable, `{"message":"gateway unavailable"}`), nil
						}
						switch *phase {
						case "live":
							return jsonResponse(http.StatusOK, map[string]any{"id": resID, "name": "data-disk", "state": "available", "vms": []any{}}), nil
						case "deleting":
							return jsonResponse(http.StatusOK, map[string]any{"id": resID, "name": "data-disk", "state": "deleting", "vms": []any{}}), nil
						case "terminal":
							return jsonResponse(http.StatusOK, map[string]any{"id": resID, "name": "data-disk", "state": "deleted", "vms": []any{}}), nil
						default:
							return jsonResponse(http.StatusNotFound, `{"code":"disk_not_found","message":"disk not found"}`), nil
						}
					}
					return jsonResponse(http.StatusNotFound, `{"code":"not_found","message":"not found"}`), nil
				})
			},
		},
		{
			name:      "release_floating_ip_by_id",
			tool:      "release_floating_ip",
			args:      map[string]any{"id": resID},
			liveState: "free",
			delState:  "deleting",
			termState: "deleted",
			buildRT: func(phase *string, deletes *int) http.RoundTripper {
				return roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if r.URL.Path == "/api/v1/floating-ips/"+resID {
						if r.Method == http.MethodDelete {
							*deletes++
							return jsonResponse(http.StatusServiceUnavailable, `{"message":"gateway unavailable"}`), nil
						}
						switch *phase {
						case "live":
							return jsonResponse(http.StatusOK, map[string]any{"id": resID, "ip_address": "203.0.113.20", "state": "free", "project_id": dbaasProject}), nil
						case "deleting":
							return jsonResponse(http.StatusOK, map[string]any{"id": resID, "ip_address": "203.0.113.20", "state": "deleting", "project_id": dbaasProject}), nil
						case "terminal":
							return jsonResponse(http.StatusOK, map[string]any{"id": resID, "ip_address": "203.0.113.20", "state": "deleted", "project_id": dbaasProject}), nil
						default:
							return jsonResponse(http.StatusNotFound, `{"code":"floating_ip_not_found","message":"floating ip not found"}`), nil
						}
					}
					return jsonResponse(http.StatusNotFound, `{"code":"not_found","message":"not found"}`), nil
				})
			},
		},
		{
			name:      "vpc_route_delete",
			tool:      "vpc_route_delete",
			args:      map[string]any{"vpc_id": vpcID, "route_id": resID},
			liveState: "ROUTE_STATUS_CREATED",
			delState:  "ROUTE_STATUS_DELETING",
			termState: "ROUTE_STATUS_DELETED",
			buildRT: func(phase *string, deletes *int) http.RoundTripper {
				return roundTripFunc(func(r *http.Request) (*http.Response, error) {
					switch {
					case r.Method == http.MethodGet && r.URL.Path == "/v1/vpcs/"+vpcID:
						return jsonResponse(http.StatusOK, map[string]any{"id": vpcID, "name": "main-vpc", "projectId": dbaasProject}), nil
					case r.Method == http.MethodGet && r.URL.Path == "/v1/vpcs/"+vpcID+"/routes/static":
						switch *phase {
						case "live":
							return jsonResponse(http.StatusOK, map[string]any{"routes": []any{map[string]any{"id": resID, "subnet": "192.0.2.0/24", "status": "ROUTE_STATUS_CREATED"}}}), nil
						case "deleting":
							return jsonResponse(http.StatusOK, map[string]any{"routes": []any{map[string]any{"id": resID, "subnet": "192.0.2.0/24", "status": "ROUTE_STATUS_DELETING"}}}), nil
						case "terminal":
							return jsonResponse(http.StatusOK, map[string]any{"routes": []any{map[string]any{"id": resID, "subnet": "192.0.2.0/24", "status": "ROUTE_STATUS_DELETED"}}}), nil
						default:
							return jsonResponse(http.StatusOK, map[string]any{"routes": []any{}}), nil
						}
					case r.Method == http.MethodDelete && r.URL.Path == "/v1/vpcs/"+vpcID+"/routes/static/"+resID:
						*deletes++
						return jsonResponse(http.StatusServiceUnavailable, `{"message":"gateway unavailable"}`), nil
					default:
						return jsonResponse(http.StatusNotFound, `{"code":5,"message":"vpc resource not found"}`), nil
					}
				})
			},
		},
		{
			name:      "vpc_delete",
			tool:      "vpc_delete",
			args:      map[string]any{"id": resID, "wait": false},
			liveState: "CREATED",
			delState:  "DELETING",
			termState: "DELETED",
			buildRT: func(phase *string, deletes *int) http.RoundTripper {
				return roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if r.URL.Path == "/v1/vpcs/"+resID {
						if r.Method == http.MethodDelete {
							*deletes++
							return jsonResponse(http.StatusServiceUnavailable, `{"message":"gateway unavailable"}`), nil
						}
						switch *phase {
						case "live":
							return jsonResponse(http.StatusOK, map[string]any{"id": resID, "name": "test-vpc", "status": "CREATED", "projectId": dbaasProject}), nil
						case "deleting":
							return jsonResponse(http.StatusOK, map[string]any{"id": resID, "name": "test-vpc", "status": "DELETING", "projectId": dbaasProject}), nil
						case "terminal":
							return jsonResponse(http.StatusOK, map[string]any{"id": resID, "name": "test-vpc", "status": "DELETED", "projectId": dbaasProject}), nil
						default:
							return jsonResponse(http.StatusNotFound, `{"code":5,"message":"vpc not found"}`), nil
						}
					}
					return jsonResponse(http.StatusNotFound, `{"code":5,"message":"not found"}`), nil
				})
			},
		},
	}

	for _, tc := range targets {
		for _, nextPhase := range []string{"absent", "terminal", "deleting"} {
			t.Run(tc.name+"/"+nextPhase, func(t *testing.T) {
				phase := "live"
				deletes := 0
				rt := tc.buildRT(&phase, &deletes)
				dir := t.TempDir()
				r := newDeleteRegressionRegistry(t, rt, dir)

				confArgs := make(map[string]any, len(tc.args)+1)
				for k, v := range tc.args {
					confArgs[k] = v
				}
				confArgs["confirmed"] = true

				_, firstText, firstErr := callNamed(t, r, tc.tool, confArgs)
				if !firstErr || deletes != 1 {
					t.Fatalf("first call: err=%v deletes=%d text=%s", firstErr, deletes, firstText)
				}
				if got := intent.Pending(intent.Dir(dir)); len(got) != 1 {
					t.Fatalf("expected 1 open receipt after 503, got %d", len(got))
				}

				phase = nextPhase
				again, againText, againErr := callNamed(t, r, tc.tool, confArgs)
				if againErr || deletes != 1 {
					t.Fatalf("repeat (%s): err=%v deletes=%d text=%s", nextPhase, againErr, deletes, againText)
				}
				if got := intent.Pending(intent.Dir(dir)); len(got) != 0 {
					t.Fatalf("repeat (%s) must settle receipt, left %d", nextPhase, len(got))
				}
				prev, _ := again["previous_delete"].(map[string]any)
				if prev == nil || prev["sent"] != true || prev["settled"] != true || prev["tool"] != tc.tool {
					t.Fatalf("repeat (%s) missing previous_delete: %s", nextPhase, againText)
				}
				if !slices.Contains(stringList(again["_untrusted"]), "previous_delete") {
					t.Fatalf("previous_delete must be marked untrusted: %s", againText)
				}
				switch nextPhase {
				case "absent":
					if again["status"] != "already_deleted" || again["existed"] != false {
						t.Fatalf("absent repeat: %s", againText)
					}
					note, _ := again["note"].(string)
					if strings.Contains(note, "is wrong") || strings.Contains(note, "указан неверно") || !strings.Contains(note, "no longer visible") {
						t.Fatalf("absent repeat note must report absence after prior delete without wrong-ID hypothesis: %q", note)
					}
				case "terminal":
					if again["status"] != "already_deleted" || again["existed"] != false || again["resource_status"] != tc.termState {
						t.Fatalf("terminal repeat: %s", againText)
					}
					note, _ := again["note"].(string)
					if strings.Contains(note, "is wrong") || strings.Contains(note, "указан неверно") || !strings.Contains(note, "terminal deleted state") {
						t.Fatalf("terminal repeat note must report terminal state after prior delete: %q", note)
					}
				case "deleting":
					if again["status"] != "deleting" || again["already_deleting"] != true {
						t.Fatalf("deleting repeat: %s", againText)
					}
				}
			})
		}
	}
}

func TestDeleteTerminalStatus_ReportsActualStateWithoutWrongID(t *testing.T) {
	const (
		resID = "22222222-2222-4222-8222-222222222222"
		vpcID = "33333333-3333-4333-8333-333333333333"
		fipIP = "203.0.113.33"
	)
	cases := []struct {
		name       string
		tool       string
		args       map[string]any
		wantStatus string
		rt         http.RoundTripper
	}{
		{
			name:       "disk_deleted",
			tool:       "disk_delete",
			args:       map[string]any{"disk_id": resID},
			wantStatus: "deleted",
			rt: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodGet && r.URL.Path == "/api/v1/disks/"+resID {
					return jsonResponse(http.StatusOK, map[string]any{"id": resID, "name": "old-disk", "state": "deleted", "vms": []any{}}), nil
				}
				return jsonResponse(http.StatusConflict, `{"message":"unexpected write"}`), nil
			}),
		},
		{
			name:       "fip_by_id_deleted",
			tool:       "release_floating_ip",
			args:       map[string]any{"id": resID},
			wantStatus: "deleted",
			rt: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips/"+resID {
					return jsonResponse(http.StatusOK, map[string]any{"id": resID, "ip_address": fipIP, "state": "deleted", "project_id": dbaasProject}), nil
				}
				return jsonResponse(http.StatusConflict, `{"message":"unexpected write"}`), nil
			}),
		},
		{
			name:       "fip_by_ip_deleted",
			tool:       "release_floating_ip",
			args:       map[string]any{"ip_address": fipIP},
			wantStatus: "DELETED",
			rt: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips" {
					return jsonResponse(http.StatusOK, map[string]any{
						"items": []any{map[string]any{"id": resID, "ip_address": fipIP, "state": "DELETED", "project_id": dbaasProject}},
						"total": 1,
					}), nil
				}
				return jsonResponse(http.StatusConflict, `{"message":"unexpected write"}`), nil
			}),
		},
		{
			name:       "vpc_route_deleted",
			tool:       "vpc_route_delete",
			args:       map[string]any{"vpc_id": vpcID, "route_id": resID},
			wantStatus: "DELETED",
			rt: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/v1/vpcs/"+vpcID:
					return jsonResponse(http.StatusOK, map[string]any{"id": vpcID, "name": "v", "projectId": dbaasProject}), nil
				case r.Method == http.MethodGet && r.URL.Path == "/v1/vpcs/"+vpcID+"/routes/static":
					return jsonResponse(http.StatusOK, map[string]any{
						"routes": []any{map[string]any{"id": resID, "subnet": "192.0.2.0/24", "status": "DELETED"}},
					}), nil
				default:
					return jsonResponse(http.StatusConflict, `{"message":"unexpected write"}`), nil
				}
			}),
		},
		{
			name:       "vpc_deleted",
			tool:       "vpc_delete",
			args:       map[string]any{"id": resID},
			wantStatus: "DELETED",
			rt: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodGet && r.URL.Path == "/v1/vpcs/"+resID {
					return jsonResponse(http.StatusOK, map[string]any{"id": resID, "name": "v", "status": "DELETED", "projectId": dbaasProject}), nil
				}
				return jsonResponse(http.StatusConflict, `{"message":"unexpected write"}`), nil
			}),
		},
	}

	for _, lang := range []string{i18n.EN, i18n.RU} {
		t.Run(lang, func(t *testing.T) {
			oldLang := i18n.Lang()
			i18n.SetLang(lang)
			t.Cleanup(func() { i18n.SetLang(oldLang) })

			for _, tc := range cases {
				for _, confirmed := range []bool{false, true} {
					r := newDeleteRegressionRegistry(t, tc.rt, t.TempDir())
					args := make(map[string]any, len(tc.args)+1)
					for k, v := range tc.args {
						args[k] = v
					}
					if confirmed {
						args["confirmed"] = true
					}
					m, text, isErr := callNamed(t, r, tc.tool, args)
					if isErr || m["status"] != "already_deleted" || m["existed"] != false {
						t.Fatalf("%s confirmed=%v: want already_deleted, got err=%v %s", tc.name, confirmed, isErr, text)
					}
					if m["resource_status"] != tc.wantStatus {
						t.Fatalf("%s confirmed=%v: resource_status=%v, want %q: %s", tc.name, confirmed, m["resource_status"], tc.wantStatus, text)
					}
					if !slices.Contains(stringList(m["_untrusted"]), "resource_status") {
						t.Fatalf("%s confirmed=%v: resource_status missing from _untrusted: %s", tc.name, confirmed, text)
					}
					note, _ := m["note"].(string)
					if strings.Contains(note, "is wrong") || strings.Contains(note, "указан неверно") {
						t.Fatalf("%s (%s) confirmed=%v: terminal deleted record must not suggest wrong ID: %q", tc.name, lang, confirmed, note)
					}
				}
			}
		})
	}
}

func TestDeleteUncertainOutcome_502_503_504_EOF_AndLocalTimeout(t *testing.T) {
	const (
		resID = "22222222-2222-4222-8222-222222222222"
		vpcID = "33333333-3333-4333-8333-333333333333"
	)

	type targetSpec struct {
		name     string
		tool     string
		args     map[string]any
		wantRead string
		delPath  string
		getRT    func(r *http.Request) *http.Response
	}
	specs := []targetSpec{
		{
			name:     "disk_delete",
			tool:     "disk_delete",
			args:     map[string]any{"disk_id": resID, "confirmed": true},
			wantRead: "disk_get",
			delPath:  "/api/v1/disks/" + resID,
			getRT: func(r *http.Request) *http.Response {
				return jsonResponse(http.StatusOK, map[string]any{"id": resID, "name": "d1", "state": "available", "vms": []any{}})
			},
		},
		{
			name:     "release_floating_ip",
			tool:     "release_floating_ip",
			args:     map[string]any{"id": resID, "confirmed": true},
			wantRead: "list_floating_ips",
			delPath:  "/api/v1/floating-ips/" + resID,
			getRT: func(r *http.Request) *http.Response {
				return jsonResponse(http.StatusOK, map[string]any{"id": resID, "ip_address": "203.0.113.44", "state": "free", "project_id": dbaasProject})
			},
		},
		{
			name:     "vpc_route_delete",
			tool:     "vpc_route_delete",
			args:     map[string]any{"vpc_id": vpcID, "route_id": resID, "confirmed": true},
			wantRead: "vpc_routes",
			delPath:  "/v1/vpcs/" + vpcID + "/routes/static/" + resID,
			getRT: func(r *http.Request) *http.Response {
				if r.URL.Path == "/v1/vpcs/"+vpcID {
					return jsonResponse(http.StatusOK, map[string]any{"id": vpcID, "name": "v1", "projectId": dbaasProject})
				}
				return jsonResponse(http.StatusOK, map[string]any{"routes": []any{map[string]any{"id": resID, "subnet": "192.0.2.0/24", "status": "ROUTE_STATUS_CREATED"}}})
			},
		},
		{
			name:     "vpc_delete",
			tool:     "vpc_delete",
			args:     map[string]any{"id": resID, "wait": false, "confirmed": true},
			wantRead: "vpc_get",
			delPath:  "/v1/vpcs/" + resID,
			getRT: func(r *http.Request) *http.Response {
				return jsonResponse(http.StatusOK, map[string]any{"id": resID, "name": "v1", "status": "CREATED", "projectId": dbaasProject})
			},
		},
	}

	for _, tc := range specs {
		// 1. 502 / 503 / 504 on DELETE in both EN and RU.
		for _, status := range []int{http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout} {
			for _, lang := range []string{i18n.EN, i18n.RU} {
				t.Run(tc.name+"/"+lang+"/"+http.StatusText(status), func(t *testing.T) {
					oldLang := i18n.Lang()
					i18n.SetLang(lang)
					t.Cleanup(func() { i18n.SetLang(oldLang) })

					rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
						if r.Method == http.MethodDelete && r.URL.Path == tc.delPath {
							return jsonResponse(status, `{"message":"upstream failure"}`), nil
						}
						return tc.getRT(r), nil
					})
					r := newDeleteRegressionRegistry(t, rt, t.TempDir())
					m, text, isErr := callNamed(t, r, tc.tool, tc.args)
					if !isErr || m["reason"] != clerrors.CodeAPIError {
						t.Fatalf("want API_ERROR, got err=%v %s", isErr, text)
					}
					hint, _ := m["hint"].(string)
					if !strings.Contains(hint, tc.wantRead) || strings.Contains(hint, "status page") || strings.Contains(hint, "страницу статуса") {
						t.Fatalf("hint must name %s and warn of uncertain delete outcome (not status page): %q", tc.wantRead, hint)
					}
					if lang == i18n.EN && !strings.Contains(hint, "may have already removed") {
						t.Fatalf("EN hint must warn of uncertain delete outcome: %q", hint)
					}
					if lang == i18n.RU && !strings.Contains(hint, "мог быть удалён") {
						t.Fatalf("RU hint must warn of uncertain delete outcome: %q", hint)
					}
				})
			}
		}

		// 2. EOF on DELETE.
		t.Run(tc.name+"/eof", func(t *testing.T) {
			rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodDelete && r.URL.Path == tc.delPath {
					return nil, io.EOF
				}
				return tc.getRT(r), nil
			})
			r := newDeleteRegressionRegistry(t, rt, t.TempDir())
			m, text, isErr := callNamed(t, r, tc.tool, tc.args)
			if !isErr || m["reason"] != clerrors.CodeAPIUnreachable {
				t.Fatalf("EOF: want API_UNREACHABLE, got err=%v %s", isErr, text)
			}
			hint, _ := m["hint"].(string)
			if !strings.Contains(hint, "may have already removed") || !strings.Contains(hint, tc.wantRead) {
				t.Fatalf("EOF hint must warn of uncertain delete outcome and name %s: %q", tc.wantRead, hint)
			}
		})

		// 3. Local timeout while holding DELETE response (must NOT claim "The operation was cancelled.").
		t.Run(tc.name+"/local_timeout", func(t *testing.T) {
			rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodDelete && r.URL.Path == tc.delPath {
					<-r.Context().Done()
					return nil, r.Context().Err()
				}
				return tc.getRT(r), nil
			})
			dir := t.TempDir()
			r := newDeleteRegressionRegistry(t, rt, dir)
			r.SetCallBudget(500 * time.Millisecond)

			tl, ok := r.Lookup(tc.tool)
			if !ok {
				t.Fatalf("missing tool %s", tc.tool)
			}
			text, isErr := tl.Handler(context.Background(), tc.args)
			var m map[string]any
			if err := json.Unmarshal([]byte(text), &m); err != nil {
				t.Fatalf("invalid json %q: %v", text, err)
			}
			if !isErr || m["reason"] != clerrors.CodeAPIUnreachable {
				t.Fatalf("local timeout: want API_UNREACHABLE, got err=%v %s", isErr, text)
			}
			for _, forbidden := range []string{"The operation was cancelled.", "Операция отменена.", "request cancelled", "запрос отменён"} {
				if strings.Contains(text, forbidden) {
					t.Fatalf("local timeout must not contain misleading %q: %s", forbidden, text)
				}
			}
			hint, _ := m["hint"].(string)
			if !strings.Contains(hint, "Local timeout") || !strings.Contains(hint, "may have already removed") || !strings.Contains(hint, tc.wantRead) {
				t.Fatalf("local timeout hint must state local timeout, uncertain outcome, and %s: %q", tc.wantRead, hint)
			}
			if got := intent.Pending(intent.Dir(dir)); len(got) != 1 {
				t.Fatalf("local timeout after sent DELETE must leave 1 open receipt, got %d", len(got))
			}
		})
	}

	// 4. Passing control: Compute DELETE EOF followed by service 404 preserves the drop-then-404 hint.
	t.Run("compute_drop_then_404_control", func(t *testing.T) {
		var mu sync.Mutex
		delAttempt := 0
		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/api/v1/disks/"+resID {
				if r.Method == http.MethodGet {
					return jsonResponse(http.StatusOK, map[string]any{"id": resID, "name": "d1", "state": "available", "vms": []any{}}), nil
				}
				if r.Method == http.MethodDelete {
					mu.Lock()
					delAttempt++
					n := delAttempt
					mu.Unlock()
					if n == 1 {
						return nil, errors.New("unexpected EOF")
					}
					return jsonResponse(http.StatusNotFound, `{"code":"disk_not_found","message":"disk not found"}`), nil
				}
			}
			return jsonResponse(http.StatusNotFound, `{"code":"not_found","message":"not found"}`), nil
		})
		r := newDeleteRegressionRegistry(t, rt, t.TempDir())
		m, text, isErr := callNamed(t, r, "disk_delete", map[string]any{"disk_id": resID, "confirmed": true})
		if !isErr || m["reason"] != clerrors.CodeAPIUnreachable {
			t.Fatalf("drop->404: want API_UNREACHABLE, got err=%v %s", isErr, text)
		}
		if hint, _ := m["hint"].(string); !strings.Contains(hint, "The first delete request may have already removed the resource.") {
			t.Fatalf("drop->404 hint changed unexpectedly: %q", hint)
		}
	})
}
