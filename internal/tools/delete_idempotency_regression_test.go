// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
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

func TestReleaseFloatingIPByIP_UUIDMismatchStopsRepeatAndPreservesReceipt(t *testing.T) {
	const (
		fipA  = "22222222-2222-4222-8222-222222222221"
		fipB  = "22222222-2222-4222-8222-222222222222"
		fipIP = "203.0.113.77"
	)

	t.Run("reassigned_uuid_stops_repeat_and_allows_explicit_id", func(t *testing.T) {
		var mu sync.Mutex
		currentID := fipA
		deletesA, deletesB := 0, 0
		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			mu.Lock()
			cur := currentID
			mu.Unlock()
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips":
				return jsonResponse(http.StatusOK, map[string]any{
					"items": []any{map[string]any{
						"id":         cur,
						"ip_address": fipIP,
						"state":      "free",
						"project_id": dbaasProject,
					}},
					"total": 1,
				}), nil
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips/"+fipB:
				return jsonResponse(http.StatusOK, map[string]any{
					"id":         fipB,
					"ip_address": fipIP,
					"state":      "free",
					"project_id": dbaasProject,
				}), nil
			case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/floating-ips/"+fipA:
				mu.Lock()
				deletesA++
				currentID = fipB
				mu.Unlock()
				return jsonResponse(http.StatusServiceUnavailable, `{"message":"gateway unavailable"}`), nil
			case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/floating-ips/"+fipB:
				mu.Lock()
				deletesB++
				mu.Unlock()
				return jsonResponse(http.StatusNoContent, ""), nil
			default:
				return jsonResponse(http.StatusNotFound, `{"code":"floating_ip_not_found","message":"floating ip not found"}`), nil
			}
		})

		dir := t.TempDir()
		r := newDeleteRegressionRegistry(t, rt, dir)

		// 1. Confirmed call by ip_address targets UUID A and gets 503.
		first, firstText, firstErr := callNamed(t, r, "release_floating_ip", map[string]any{
			"ip_address": fipIP,
			"confirmed":  true,
		})
		if !firstErr || first["reason"] != clerrors.CodeAPIError || deletesA != 1 || deletesB != 0 {
			t.Fatalf("first call: err=%v delA=%d delB=%d text=%s", firstErr, deletesA, deletesB, firstText)
		}
		pending := intent.Pending(intent.Dir(dir))
		if len(pending) != 1 || pending[0].Target != "id="+fipA || pending[0].Name != fipIP || !pending[0].Sent {
			t.Fatalf("expected 1 sent receipt for A, got %+v", pending)
		}

		// 2. Confirmed repeat by ip_address now sees UUID B -> must refuse with 0 DELETE for B and preserve receipt A.
		repeat, repeatText, repeatErr := callNamed(t, r, "release_floating_ip", map[string]any{
			"ip_address": fipIP,
			"confirmed":  true,
		})
		if !repeatErr || repeat["reason"] != clerrors.CodeUsage || repeat["status"] != "refused" || deletesB != 0 {
			t.Fatalf("repeat by ip_address must stop on UUID mismatch with 0 DELETE for B: err=%v delB=%d text=%s", repeatErr, deletesB, repeatText)
		}
		if repeat["id"] != fipB || repeat["previous_id"] != fipA {
			t.Fatalf("mismatch refusal must name both current and previous IDs: %s", repeatText)
		}
		if got := intent.Pending(intent.Dir(dir)); len(got) != 1 || got[0].Target != "id="+fipA {
			t.Fatalf("receipt for A must be preserved, got %+v", got)
		}

		// 3. Explicit confirmed call by UUID B works independently without disturbing receipt A.
		explicit, explicitText, explicitErr := callNamed(t, r, "release_floating_ip", map[string]any{
			"id":        fipB,
			"confirmed": true,
		})
		if explicitErr || explicit["status"] != "ok" || deletesB != 1 {
			t.Fatalf("explicit release by UUID B failed: err=%v delB=%d text=%s", explicitErr, deletesB, explicitText)
		}
		if got := intent.Pending(intent.Dir(dir)); len(got) != 1 || got[0].Target != "id="+fipA {
			t.Fatalf("explicit release of B must still preserve receipt A, got %+v", got)
		}
	})

	t.Run("conflicting_project_id_in_list_row_refused", func(t *testing.T) {
		deletes := 0
		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips" {
				return jsonResponse(http.StatusOK, map[string]any{
					"items": []any{map[string]any{
						"id":         fipB,
						"ip_address": fipIP,
						"state":      "free",
						"project_id": "99999999-9999-4999-8999-999999999999",
					}},
					"total": 1,
				}), nil
			}
			if r.Method == http.MethodDelete {
				deletes++
				return jsonResponse(http.StatusNoContent, ""), nil
			}
			return jsonResponse(http.StatusNotFound, `{}`), nil
		})
		r := newDeleteRegressionRegistry(t, rt, t.TempDir())
		m, text, isErr := callNamed(t, r, "release_floating_ip", map[string]any{
			"ip_address": fipIP,
			"confirmed":  true,
		})
		if !isErr || m["reason"] != clerrors.CodeAPIError || deletes != 0 {
			t.Fatalf("conflicting project_id must refuse with API_ERROR and 0 DELETE: err=%v deletes=%d text=%s", isErr, deletes, text)
		}
	})
}

func TestDeleteRepeat_GET403PreservesReceiptAndFinalCallSettles(t *testing.T) {
	const (
		resID = "33333333-3333-4333-8333-333333333333"
		fipIP = "203.0.113.88"
	)

	cases := []struct {
		name    string
		tool    string
		args    map[string]any
		getPath string
		delPath string
		liveRT  func() *http.Response
		goneRT  func() *http.Response
	}{
		{
			name:    "fip_by_ip",
			tool:    "release_floating_ip",
			args:    map[string]any{"ip_address": fipIP, "confirmed": true},
			getPath: "/api/v1/floating-ips",
			delPath: "/api/v1/floating-ips/" + resID,
			liveRT: func() *http.Response {
				return jsonResponse(http.StatusOK, map[string]any{
					"items": []any{map[string]any{"id": resID, "ip_address": fipIP, "state": "free", "project_id": dbaasProject}},
					"total": 1,
				})
			},
			goneRT: func() *http.Response {
				return jsonResponse(http.StatusOK, map[string]any{"items": []any{}, "total": 0})
			},
		},
		{
			name:    "fip_by_uuid",
			tool:    "release_floating_ip",
			args:    map[string]any{"id": resID, "confirmed": true},
			getPath: "/api/v1/floating-ips/" + resID,
			delPath: "/api/v1/floating-ips/" + resID,
			liveRT: func() *http.Response {
				return jsonResponse(http.StatusOK, map[string]any{"id": resID, "ip_address": fipIP, "state": "free", "project_id": dbaasProject})
			},
			goneRT: func() *http.Response {
				return jsonResponse(http.StatusNotFound, `{"code":"floating_ip_not_found","message":"floating ip not found"}`)
			},
		},
		{
			name:    "disk_by_uuid",
			tool:    "disk_delete",
			args:    map[string]any{"disk_id": resID, "confirmed": true},
			getPath: "/api/v1/disks/" + resID,
			delPath: "/api/v1/disks/" + resID,
			liveRT: func() *http.Response {
				return jsonResponse(http.StatusOK, map[string]any{"id": resID, "name": "data", "state": "available", "vms": []any{}})
			},
			goneRT: func() *http.Response {
				return jsonResponse(http.StatusNotFound, `{"code":"disk_not_found","message":"disk not found"}`)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			phase := "live"
			deletes := 0
			rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				mu.Lock()
				cur := phase
				mu.Unlock()
				if r.Method == http.MethodGet && r.URL.Path == tc.getPath {
					switch cur {
					case "live":
						return tc.liveRT(), nil
					case "forbidden":
						return jsonResponse(http.StatusForbidden, `{"message":"forbidden"}`), nil
					default:
						return tc.goneRT(), nil
					}
				}
				if r.Method == http.MethodDelete && r.URL.Path == tc.delPath {
					mu.Lock()
					deletes++
					phase = "forbidden"
					mu.Unlock()
					return jsonResponse(http.StatusServiceUnavailable, `{"message":"gateway unavailable"}`), nil
				}
				return jsonResponse(http.StatusNotFound, `{}`), nil
			})

			dir := t.TempDir()
			r := newDeleteRegressionRegistry(t, rt, dir)

			// 1. Confirmed DELETE returns 503 -> 1 sent receipt.
			first, firstText, firstErr := callNamed(t, r, tc.tool, tc.args)
			if !firstErr || first["reason"] != clerrors.CodeAPIError || deletes != 1 {
				t.Fatalf("step 1 (503): err=%v deletes=%d text=%s", firstErr, deletes, firstText)
			}
			if got := intent.Pending(intent.Dir(dir)); len(got) != 1 {
				t.Fatalf("step 1 pending = %d, want 1", len(got))
			}

			// 2. Confirmed repeat hits GET 403 -> AUTH_FAILED, receipt stays 1 -> 1, 0 extra DELETEs.
			second, secondText, secondErr := callNamed(t, r, tc.tool, tc.args)
			if !secondErr || second["reason"] != clerrors.CodeAuthFailed || deletes != 1 {
				t.Fatalf("step 2 (403): err=%v deletes=%d text=%s", secondErr, deletes, secondText)
			}
			if got := intent.Pending(intent.Dir(dir)); len(got) != 1 {
				t.Fatalf("step 2 (403) destroyed prior delete receipt: got %d, want 1", len(got))
			}

			// 3. Confirmed repeat observes absence -> settles receipt with previous_delete, 0 extra DELETEs.
			mu.Lock()
			phase = "gone"
			mu.Unlock()
			third, thirdText, thirdErr := callNamed(t, r, tc.tool, tc.args)
			if thirdErr || third["status"] != "already_deleted" || deletes != 1 {
				t.Fatalf("step 3 (gone): err=%v deletes=%d text=%s", thirdErr, deletes, thirdText)
			}
			prev, _ := third["previous_delete"].(map[string]any)
			if prev == nil || prev["sent"] != true || prev["settled"] != true {
				t.Fatalf("step 3 missing settled previous_delete: %s", thirdText)
			}
			if got := intent.Pending(intent.Dir(dir)); len(got) != 0 {
				t.Fatalf("step 3 left receipts open: %+v", got)
			}
		})
	}
}

func TestVpcRouteDelete_ConcurrentStandaloneCallsSendSingleDelete(t *testing.T) {
	const (
		vpcID   = "44444444-4444-4444-8444-444444444441"
		routeID = "44444444-4444-4444-8444-444444444442"
		op1     = "44444444-4444-4444-8444-444444444443"
		op2     = "44444444-4444-4444-8444-444444444444"
	)

	for _, callers := range []int{2, 10} {
		t.Run(fmt.Sprintf("concurrent_%d", callers), func(t *testing.T) {
			var (
				deletes     atomic.Int32
				firstDelHit = make(chan struct{})
				releaseDel  = make(chan struct{})
				delOnce     sync.Once
			)
			rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/v1/vpcs/"+vpcID:
					return jsonResponse(http.StatusOK, map[string]any{"id": vpcID, "name": "v1", "projectId": dbaasProject}), nil
				case r.Method == http.MethodGet && r.URL.Path == "/v1/vpcs/"+vpcID+"/routes/static":
					return jsonResponse(http.StatusOK, map[string]any{
						"routes": []any{map[string]any{"id": routeID, "subnet": "192.0.2.0/24", "status": "ROUTE_STATUS_CREATED", "vpcId": vpcID}},
						"total":  1,
					}), nil
				case r.Method == http.MethodDelete && r.URL.Path == "/v1/vpcs/"+vpcID+"/routes/static/"+routeID:
					n := deletes.Add(1)
					if n == 1 {
						delOnce.Do(func() { close(firstDelHit) })
						<-releaseDel
					}
					return jsonResponse(http.StatusOK, map[string]any{"id": op1, "done": false, "resourceId": routeID}), nil
				case r.Method == http.MethodGet && r.URL.Path == "/v1/vpcs/operations/"+op1:
					return jsonResponse(http.StatusOK, map[string]any{"id": op1, "done": false, "resourceId": routeID}), nil
				default:
					return jsonResponse(http.StatusNotFound, `{"code":5,"message":"not found"}`), nil
				}
			})

			dir := t.TempDir()
			r := newDeleteRegressionRegistry(t, rt, dir)
			tl, ok := r.Lookup("vpc_route_delete")
			if !ok {
				t.Fatal("missing vpc_route_delete")
			}

			type callRes struct {
				text  string
				isErr bool
				data  map[string]any
			}
			results := make([]callRes, callers)
			start := make(chan struct{})
			othersDone := make(chan int, callers)
			var wg sync.WaitGroup
			for i := 0; i < callers; i++ {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					<-start
					text, isErr := tl.Handler(context.Background(), map[string]any{
						"vpc_id":    vpcID,
						"route_id":  routeID,
						"confirmed": true,
					})
					var m map[string]any
					_ = json.Unmarshal([]byte(text), &m)
					results[idx] = callRes{text: text, isErr: isErr, data: m}
					othersDone <- idx
				}(i)
			}

			close(start)
			// Wait for the single winning DELETE to hit the network barrier.
			<-firstDelHit
			// Wait for all remaining n-1 callers to finish while the winning DELETE is still blocked.
			for i := 0; i < callers-1; i++ {
				select {
				case <-othersDone:
				case <-time.After(10 * time.Second):
					close(releaseDel)
					t.Fatalf("timed out waiting for non-winning concurrent caller %d/%d", i+1, callers-1)
				}
			}
			close(releaseDel)
			wg.Wait()

			if got := deletes.Load(); got != 1 {
				t.Fatalf("expected strictly 1 DELETE for %d concurrent callers, got %d", callers, got)
			}
			winners, inProgressOrStopped := 0, 0
			for i, res := range results {
				if !res.isErr && res.data["status"] == "deleting" && res.data["operation_id"] == op1 && res.data["next_tool"] == "vpc_operation" {
					winners++
				} else if (!res.isErr && res.data["status"] == "deleting" && res.data["already_deleting"] == true) ||
					(res.isErr && res.data["reason"] == clerrors.CodeConfirmationRequired) {
					inProgressOrStopped++
				} else {
					t.Errorf("caller %d unexpected result: isErr=%v text=%s", i, res.isErr, res.text)
				}
			}
			if winners != 1 || inProgressOrStopped != callers-1 {
				t.Fatalf("winners=%d inProgressOrStopped=%d, want 1 and %d", winners, inProgressOrStopped, callers-1)
			}
			entries, err := os.ReadDir(networkDeleteDir(dir))
			if err != nil || len(entries) != 1 {
				t.Fatalf("expected 1 standalone receipt, got %v (%v)", entries, err)
			}
			raw, err := os.ReadFile(filepath.Join(networkDeleteDir(dir), entries[0].Name()))
			if err != nil {
				t.Fatalf("read receipt: %v", err)
			}
			var saved madeCall
			if err := json.Unmarshal(raw, &saved); err != nil || saved.DeleteOperation != op1 {
				t.Fatalf("saved receipt = %s (%v), want operation %s", raw, err, op1)
			}
		})
	}

	t.Run("late_response_does_not_overwrite_newer_receipt", func(t *testing.T) {
		firstDelHit := make(chan struct{})
		releaseDel := make(chan struct{})
		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/v1/vpcs/"+vpcID:
				return jsonResponse(http.StatusOK, map[string]any{"id": vpcID, "name": "v1", "projectId": dbaasProject}), nil
			case r.Method == http.MethodGet && r.URL.Path == "/v1/vpcs/"+vpcID+"/routes/static":
				return jsonResponse(http.StatusOK, map[string]any{
					"routes": []any{map[string]any{"id": routeID, "subnet": "192.0.2.0/24", "status": "ROUTE_STATUS_CREATED", "vpcId": vpcID}},
					"total":  1,
				}), nil
			case r.Method == http.MethodDelete && r.URL.Path == "/v1/vpcs/"+vpcID+"/routes/static/"+routeID:
				close(firstDelHit)
				<-releaseDel
				return jsonResponse(http.StatusOK, map[string]any{"id": op1, "done": false, "resourceId": routeID}), nil
			default:
				return jsonResponse(http.StatusNotFound, `{"code":5,"message":"not found"}`), nil
			}
		})

		dir := t.TempDir()
		r := newDeleteRegressionRegistry(t, rt, dir)
		eng, err := r.newEngine(nil)
		if err != nil {
			t.Fatalf("newEngine: %v", err)
		}
		tl, _ := r.Lookup("vpc_route_delete")

		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = tl.Handler(context.Background(), map[string]any{
				"vpc_id":    vpcID,
				"route_id":  routeID,
				"confirmed": true,
			})
		}()

		<-firstDelHit
		entries, err := os.ReadDir(networkDeleteDir(dir))
		if err != nil || len(entries) != 1 {
			close(releaseDel)
			t.Fatalf("expected pre-send standalone receipt on disk before DELETE completes, got %v (%v)", entries, err)
		}
		receiptFile := filepath.Join(networkDeleteDir(dir), entries[0].Name())
		raw, err := os.ReadFile(receiptFile)
		if err != nil {
			close(releaseDel)
			t.Fatalf("read pre-send receipt: %v", err)
		}
		var newer madeCall
		if err := json.Unmarshal(raw, &newer); err != nil {
			close(releaseDel)
			t.Fatalf("unmarshal pre-send receipt: %v", err)
		}
		newer.DeleteOperation = op2
		newer.DeleteSender = ""
		newer.DeleteStartedAt++
		newer.DeleteMAC = newer.deleteMAC(eng)
		newerBytes, err := json.Marshal(newer)
		if err != nil {
			close(releaseDel)
			t.Fatalf("marshal newer receipt: %v", err)
		}
		if err := os.WriteFile(receiptFile, newerBytes, 0o600); err != nil {
			close(releaseDel)
			t.Fatalf("write newer receipt: %v", err)
		}

		close(releaseDel)
		<-done

		after, err := os.ReadFile(receiptFile)
		if err != nil {
			t.Fatalf("read receipt after late response: %v", err)
		}
		if !bytes.Equal(after, newerBytes) {
			t.Fatalf("late DELETE response overwrote newer receipt: got %s, want %s", after, newerBytes)
		}
	})
}

func TestDeleteRepeat_Service410GoneVsAmbiguous410(t *testing.T) {
	const (
		resID = "55555555-5555-4555-8555-555555555555"
		fipIP = "203.0.113.99"
	)

	cases := []struct {
		name           string
		tool           string
		args           map[string]any
		getPath        string
		delPath        string
		liveRT         func() *http.Response
		service410Body string
	}{
		{
			name:    "disk_delete",
			tool:    "disk_delete",
			args:    map[string]any{"disk_id": resID, "confirmed": true},
			getPath: "/api/v1/disks/" + resID,
			delPath: "/api/v1/disks/" + resID,
			liveRT: func() *http.Response {
				return jsonResponse(http.StatusOK, map[string]any{"id": resID, "name": "d1", "state": "available", "vms": []any{}})
			},
			service410Body: `{"code":"disk_gone","message":"disk gone"}`,
		},
		{
			name:    "release_floating_ip",
			tool:    "release_floating_ip",
			args:    map[string]any{"id": resID, "confirmed": true},
			getPath: "/api/v1/floating-ips/" + resID,
			delPath: "/api/v1/floating-ips/" + resID,
			liveRT: func() *http.Response {
				return jsonResponse(http.StatusOK, map[string]any{"id": resID, "ip_address": fipIP, "state": "free", "project_id": dbaasProject})
			},
			service410Body: `{"code":"floating_ip_gone","message":"floating ip gone"}`,
		},
	}

	ambiguous410s := []struct {
		name string
		body string
	}{
		{"gateway_html", "<html>410 Gone</html>"},
		{"empty_body", ""},
		{"bare_gone", `{"message":"gone"}`},
		{"bare_resource_gone", `{"message":"resource gone"}`},
		{"generic_code_resource_gone", `{"code":"resource_gone","message":"resource gone"}`},
		{"route_not_found", `{"code":"route_not_found","message":"route not found"}`},
		{"parent_missing", `{"code":"project_not_found","message":"project not found"}`},
		{"resource_gone_foreign_id", `{"code":5,"message":"resource gone","id":"99999999-9999-4999-8999-999999999999"}`},
		{"resource_gone_foreign_resource_id", `{"code":5,"message":"resource gone","resource_id":"99999999-9999-4999-8999-999999999999"}`},
		{"resource_gone_foreign_uuid", `{"code":5,"message":"resource gone","uuid":"99999999-9999-4999-8999-999999999999"}`},
		{"resource_gone_foreign_project", `{"code":5,"message":"resource gone","project_id":"99999999-9999-4999-8999-999999999999"}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			extraAmbig := []struct {
				name string
				body string
			}{}
			if tc.tool == "disk_delete" {
				extraAmbig = append(extraAmbig,
					struct{ name, body string }{"profile_code_foreign_disk_id", `{"code":"disk_gone","message":"disk gone","disk_id":"99999999-9999-4999-8999-999999999999"}`},
					struct{ name, body string }{"profile_code_foreign_id", `{"code":"disk_gone","message":"disk gone","id":"99999999-9999-4999-8999-999999999999"}`},
					struct{ name, body string }{"profile_code_foreign_project", `{"code":"disk_gone","message":"disk gone","project_id":"99999999-9999-4999-8999-999999999999"}`},
					struct{ name, body string }{"nested_project_id", `{"code":"disk_gone","message":"disk gone","disk_id":"` + resID + `","project":{"id":"99999999-9999-4999-8999-999999999999"}}`},
					struct{ name, body string }{"nested_project_project_id", `{"code":"disk_gone","message":"disk gone","disk_id":"` + resID + `","project":{"project_id":"99999999-9999-4999-8999-999999999999"}}`},
					struct{ name, body string }{"nested_project_projectId", `{"code":"disk_gone","message":"disk gone","disk_id":"` + resID + `","project":{"projectId":"99999999-9999-4999-8999-999999999999"}}`},
					struct{ name, body string }{"nested_project_uuid", `{"code":"disk_gone","message":"disk gone","disk_id":"` + resID + `","project":{"uuid":"99999999-9999-4999-8999-999999999999"}}`},
					struct{ name, body string }{"nested_project_projectID", `{"code":"disk_gone","message":"disk gone","disk_id":"` + resID + `","project":{"projectID":"99999999-9999-4999-8999-999999999999"}}`},
					struct{ name, body string }{"nested_project_ID", `{"code":"disk_gone","message":"disk gone","disk_id":"` + resID + `","project":{"ID":"99999999-9999-4999-8999-999999999999"}}`},
					struct{ name, body string }{"nested_project_conflicting_uuid", `{"code":"disk_gone","message":"disk gone","disk_id":"` + resID + `","project":{"id":"` + dbaasProject + `","uuid":"99999999-9999-4999-8999-999999999999"}}`},
					struct{ name, body string }{"deep_details_project_uuid", `{"code":"disk_gone","message":"disk gone","disk_id":"` + resID + `","details":{"project":{"uuid":"99999999-9999-4999-8999-999999999999"}}}`},
				)
			} else {
				extraAmbig = append(extraAmbig,
					struct{ name, body string }{"profile_code_foreign_fip_id", `{"code":"floating_ip_gone","message":"floating ip gone","floating_ip_id":"99999999-9999-4999-8999-999999999999"}`},
					struct{ name, body string }{"profile_code_foreign_id", `{"code":"floating_ip_gone","message":"floating ip gone","id":"99999999-9999-4999-8999-999999999999"}`},
					struct{ name, body string }{"profile_code_foreign_project", `{"code":"floating_ip_gone","message":"floating ip gone","project_id":"99999999-9999-4999-8999-999999999999"}`},
					struct{ name, body string }{"nested_project_id", `{"code":"floating_ip_gone","message":"floating ip gone","floating_ip_id":"` + resID + `","project":{"id":"99999999-9999-4999-8999-999999999999"}}`},
					struct{ name, body string }{"nested_project_project_id", `{"code":"floating_ip_gone","message":"floating ip gone","floating_ip_id":"` + resID + `","project":{"project_id":"99999999-9999-4999-8999-999999999999"}}`},
					struct{ name, body string }{"nested_project_projectId", `{"code":"floating_ip_gone","message":"floating ip gone","floating_ip_id":"` + resID + `","project":{"projectId":"99999999-9999-4999-8999-999999999999"}}`},
					struct{ name, body string }{"nested_project_uuid", `{"code":"floating_ip_gone","message":"floating ip gone","floating_ip_id":"` + resID + `","project":{"uuid":"99999999-9999-4999-8999-999999999999"}}`},
					struct{ name, body string }{"nested_project_projectID", `{"code":"floating_ip_gone","message":"floating ip gone","floating_ip_id":"` + resID + `","project":{"projectID":"99999999-9999-4999-8999-999999999999"}}`},
					struct{ name, body string }{"nested_project_ID", `{"code":"floating_ip_gone","message":"floating ip gone","floating_ip_id":"` + resID + `","project":{"ID":"99999999-9999-4999-8999-999999999999"}}`},
					struct{ name, body string }{"nested_project_conflicting_uuid", `{"code":"floating_ip_gone","message":"floating ip gone","floating_ip_id":"` + resID + `","project":{"id":"` + dbaasProject + `","uuid":"99999999-9999-4999-8999-999999999999"}}`},
					struct{ name, body string }{"deep_details_project_uuid", `{"code":"floating_ip_gone","message":"floating ip gone","floating_ip_id":"` + resID + `","details":{"project":{"uuid":"99999999-9999-4999-8999-999999999999"}}}`},
				)
			}
			allAmbig := append(append([]struct{ name, body string }{}, ambiguous410s...), extraAmbig...)

			var mu sync.Mutex
			mode := "live"
			ambigBody := ""
			deletes := 0
			rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				mu.Lock()
				curMode := mode
				curBody := ambigBody
				mu.Unlock()
				if r.Method == http.MethodGet && r.URL.Path == tc.getPath {
					switch curMode {
					case "live":
						return tc.liveRT(), nil
					case "ambiguous_410":
						return jsonResponse(http.StatusGone, curBody), nil
					case "service_410":
						return jsonResponse(http.StatusGone, tc.service410Body), nil
					}
				}
				if r.Method == http.MethodDelete && r.URL.Path == tc.delPath {
					mu.Lock()
					deletes++
					mode = "ambiguous_410"
					mu.Unlock()
					return jsonResponse(http.StatusServiceUnavailable, `{"message":"gateway unavailable"}`), nil
				}
				return jsonResponse(http.StatusNotFound, `{}`), nil
			})

			dir := t.TempDir()
			r := newDeleteRegressionRegistry(t, rt, dir)

			// 1. Confirmed DELETE returns 503 -> 1 receipt.
			first, firstText, firstErr := callNamed(t, r, tc.tool, tc.args)
			if !firstErr || first["reason"] != clerrors.CodeAPIError || deletes != 1 {
				t.Fatalf("step 1 (503): err=%v deletes=%d text=%s", firstErr, deletes, firstText)
			}
			if got := intent.Pending(intent.Dir(dir)); len(got) != 1 {
				t.Fatalf("step 1 pending = %d, want 1", len(got))
			}

			// 2. Ambiguous 410s must return API_ERROR, send 0 DELETEs, and preserve the receipt.
			for _, amb := range allAmbig {
				mu.Lock()
				mode = "ambiguous_410"
				ambigBody = amb.body
				mu.Unlock()
				m, text, isErr := callNamed(t, r, tc.tool, tc.args)
				if !isErr || m["reason"] != clerrors.CodeAPIError || deletes != 1 {
					t.Fatalf("ambiguous 410 (%s): want API_ERROR and deletes=1, got err=%v deletes=%d text=%s", amb.name, isErr, deletes, text)
				}
				if got := intent.Pending(intent.Dir(dir)); len(got) != 1 {
					t.Fatalf("ambiguous 410 (%s) must preserve receipt, got %d", amb.name, len(got))
				}
			}

			// 3. Service-confirmed 410 settles the receipt cleanly with previous_delete and 0 new DELETEs.
			mu.Lock()
			mode = "service_410"
			mu.Unlock()
			final, finalText, finalErr := callNamed(t, r, tc.tool, tc.args)
			if finalErr || final["status"] != "already_deleted" || final["existed"] != false || deletes != 1 {
				t.Fatalf("service 410: err=%v deletes=%d text=%s", finalErr, deletes, finalText)
			}
			prev, _ := final["previous_delete"].(map[string]any)
			if prev == nil || prev["sent"] != true || prev["settled"] != true {
				t.Fatalf("service 410 missing previous_delete.sent=true: %s", finalText)
			}
			if got := intent.Pending(intent.Dir(dir)); len(got) != 0 {
				t.Fatalf("service 410 left receipt open: %+v", got)
			}
		})
	}

	t.Run("list_410_stays_api_error_and_preserves_receipt", func(t *testing.T) {
		var mu sync.Mutex
		phase := "live"
		deletes := 0
		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			mu.Lock()
			cur := phase
			mu.Unlock()
			if r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips" {
				if cur == "live" {
					return jsonResponse(http.StatusOK, map[string]any{
						"items": []any{map[string]any{"id": resID, "ip_address": fipIP, "state": "free", "project_id": dbaasProject}},
						"total": 1,
					}), nil
				}
				return jsonResponse(http.StatusGone, `{"code":"floating_ip_gone","message":"floating ip gone"}`), nil
			}
			if r.Method == http.MethodDelete && r.URL.Path == "/api/v1/floating-ips/"+resID {
				mu.Lock()
				deletes++
				phase = "list_410"
				mu.Unlock()
				return jsonResponse(http.StatusServiceUnavailable, `{"message":"gateway unavailable"}`), nil
			}
			return jsonResponse(http.StatusNotFound, `{}`), nil
		})
		dir := t.TempDir()
		r := newDeleteRegressionRegistry(t, rt, dir)
		_, _, firstErr := callNamed(t, r, "release_floating_ip", map[string]any{"ip_address": fipIP, "confirmed": true})
		if !firstErr || deletes != 1 {
			t.Fatalf("first call failed unexpectedly: err=%v deletes=%d", firstErr, deletes)
		}
		m, text, isErr := callNamed(t, r, "release_floating_ip", map[string]any{"ip_address": fipIP, "confirmed": true})
		if !isErr || m["reason"] != clerrors.CodeAPIError || deletes != 1 {
			t.Fatalf("list 410 must stay API_ERROR: err=%v deletes=%d text=%s", isErr, deletes, text)
		}
		if got := intent.Pending(intent.Dir(dir)); len(got) != 1 {
			t.Fatalf("list 410 must preserve receipt, got %d", len(got))
		}
	})
}

type fakeTimeoutNetErr struct{}

func (fakeTimeoutNetErr) Error() string   { return "i/o timeout" }
func (fakeTimeoutNetErr) Timeout() bool   { return true }
func (fakeTimeoutNetErr) Temporary() bool { return true }

func TestDeleteUncertain_HTTP5xxWithTimeoutBodyNotClassifiedAsLocalTimeout(t *testing.T) {
	const diskID = "66666666-6666-4666-8666-666666666666"

	bodies := []struct {
		name string
		body string
	}{
		{"timed_out", `{"message":"upstream request timed out"}`},
		{"deadline_exceeded", `{"message":"upstream deadline exceeded"}`},
		{"client_timeout_text", `{"message":"Client.Timeout exceeded while waiting"}`},
		{"ru_timeout", `{"message":"превышено время ожидания ответа от шлюза"}`},
		{"ru_expired", `{"message":"истекло время ожидания"}`},
	}

	for _, status := range []int{http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout} {
		for _, b := range bodies {
			t.Run(fmt.Sprintf("http_%d/%s", status, b.name), func(t *testing.T) {
				rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if r.URL.Path == "/api/v1/disks/"+diskID {
						if r.Method == http.MethodGet {
							return jsonResponse(http.StatusOK, map[string]any{"id": diskID, "name": "d1", "state": "available", "vms": []any{}}), nil
						}
						if r.Method == http.MethodDelete {
							return jsonResponse(status, b.body), nil
						}
					}
					return jsonResponse(http.StatusNotFound, `{}`), nil
				})
				r := newDeleteRegressionRegistry(t, rt, t.TempDir())
				m, text, isErr := callNamed(t, r, "disk_delete", map[string]any{"disk_id": diskID, "confirmed": true})
				if !isErr || m["reason"] != clerrors.CodeAPIError {
					t.Fatalf("HTTP %d (%s): want API_ERROR, got err=%v text=%s", status, b.name, isErr, text)
				}
				if strings.Contains(text, apiLocalTimeoutField) {
					t.Fatalf("internal marker leaked into answer: %s", text)
				}
				hint, _ := m["hint"].(string)
				wantHTTP := fmt.Sprintf("HTTP %d", status)
				if !strings.Contains(hint, wantHTTP) || strings.Contains(hint, "Local timeout") || strings.Contains(hint, "локальное время ожидания") {
					t.Fatalf("HTTP %d (%s) hint must report %s, not local timeout: %q", status, b.name, wantHTTP, hint)
				}
			})
		}
	}

	for _, tc := range []struct {
		name string
		err  error
	}{
		{"context_deadline_exceeded", context.DeadlineExceeded},
		{"net_error_timeout", fakeTimeoutNetErr{}},
	} {
		t.Run("real_local_timeout/"+tc.name, func(t *testing.T) {
			rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/api/v1/disks/"+diskID {
					if r.Method == http.MethodGet {
						return jsonResponse(http.StatusOK, map[string]any{"id": diskID, "name": "d1", "state": "available", "vms": []any{}}), nil
					}
					if r.Method == http.MethodDelete {
						return nil, tc.err
					}
				}
				return jsonResponse(http.StatusNotFound, `{}`), nil
			})
			r := newDeleteRegressionRegistry(t, rt, t.TempDir())
			m, text, isErr := callNamed(t, r, "disk_delete", map[string]any{"disk_id": diskID, "confirmed": true})
			if !isErr || m["reason"] != clerrors.CodeAPIUnreachable {
				t.Fatalf("real local timeout (%s): want API_UNREACHABLE, got err=%v text=%s", tc.name, isErr, text)
			}
			if strings.Contains(text, apiLocalTimeoutField) {
				t.Fatalf("internal marker leaked into answer: %s", text)
			}
			if hint, _ := m["hint"].(string); !strings.Contains(hint, "Local timeout") {
				t.Fatalf("real local timeout (%s) hint must say Local timeout: %q", tc.name, hint)
			}
		})
	}
}

func TestReleaseFloatingIPByIP_WhitespaceNormalizedStopsRepeatAndPreservesReceipt(t *testing.T) {
	const (
		fipA     = "77777777-7777-4777-8777-777777777771"
		fipB     = "77777777-7777-4777-8777-777777777772"
		fipIP    = "203.0.113.78"
		spacedIP = "  203.0.113.78  "
	)

	t.Run("spaced_first_then_spaced_and_trimmed_repeats_stop_on_reassigned_uuid", func(t *testing.T) {
		var mu sync.Mutex
		currentID := fipA
		deletesA, deletesB := 0, 0
		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			mu.Lock()
			cur := currentID
			mu.Unlock()
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips":
				return jsonResponse(http.StatusOK, map[string]any{
					"items": []any{map[string]any{
						"id":         cur,
						"ip_address": fipIP,
						"state":      "free",
						"project_id": dbaasProject,
					}},
					"total": 1,
				}), nil
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips/"+fipB:
				return jsonResponse(http.StatusOK, map[string]any{
					"id":         fipB,
					"ip_address": fipIP,
					"state":      "free",
					"project_id": dbaasProject,
				}), nil
			case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/floating-ips/"+fipA:
				mu.Lock()
				deletesA++
				currentID = fipB
				mu.Unlock()
				return jsonResponse(http.StatusServiceUnavailable, `{"message":"gateway unavailable"}`), nil
			case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/floating-ips/"+fipB:
				mu.Lock()
				deletesB++
				mu.Unlock()
				return jsonResponse(http.StatusNoContent, ""), nil
			default:
				return jsonResponse(http.StatusNotFound, `{"code":"floating_ip_not_found","message":"floating ip not found"}`), nil
			}
		})

		dir := t.TempDir()
		r := newDeleteRegressionRegistry(t, rt, dir)

		// 1. Confirmed call with padded ip_address hits 503 on A.
		first, firstText, firstErr := callNamed(t, r, "release_floating_ip", map[string]any{
			"ip_address": spacedIP,
			"confirmed":  true,
		})
		if !firstErr || first["reason"] != clerrors.CodeAPIError || deletesA != 1 || deletesB != 0 {
			t.Fatalf("first call: err=%v delA=%d delB=%d text=%s", firstErr, deletesA, deletesB, firstText)
		}
		pending := intent.Pending(intent.Dir(dir))
		if len(pending) != 1 || pending[0].Name != fipIP || pending[0].Target != "id="+fipA || !pending[0].Sent {
			t.Fatalf("expected 1 normalized sent receipt for A, got %+v", pending)
		}

		// 2. Both padded and trimmed repeats must stop with 0 DELETE for B and preserve receipt A.
		for _, repeatIP := range []string{spacedIP, fipIP} {
			rep, repText, repErr := callNamed(t, r, "release_floating_ip", map[string]any{
				"ip_address": repeatIP,
				"confirmed":  true,
			})
			if !repErr || rep["reason"] != clerrors.CodeUsage || rep["status"] != "refused" || deletesB != 0 {
				t.Fatalf("repeat %q must stop on UUID mismatch with 0 DELETE for B: err=%v delB=%d text=%s", repeatIP, repErr, deletesB, repText)
			}
			if rep["id"] != fipB || rep["previous_id"] != fipA {
				t.Fatalf("repeat %q mismatch refusal must name B and A: %s", repeatIP, repText)
			}
			if got := intent.Pending(intent.Dir(dir)); len(got) != 1 || got[0].Target != "id="+fipA {
				t.Fatalf("repeat %q must preserve receipt A, got %+v", repeatIP, got)
			}
		}

		// 3. Explicit confirmed release by UUID B still succeeds and preserves receipt A.
		explicit, explicitText, explicitErr := callNamed(t, r, "release_floating_ip", map[string]any{
			"id":        fipB,
			"confirmed": true,
		})
		if explicitErr || explicit["status"] != "ok" || deletesB != 1 {
			t.Fatalf("explicit UUID B failed: err=%v delB=%d text=%s", explicitErr, deletesB, explicitText)
		}
		if got := intent.Pending(intent.Dir(dir)); len(got) != 1 || got[0].Target != "id="+fipA {
			t.Fatalf("explicit UUID B must preserve receipt A, got %+v", got)
		}
	})

	t.Run("legacy_spaced_receipt_on_disk_stops_both_spaced_and_trimmed_repeats", func(t *testing.T) {
		deletesB := 0
		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips":
				return jsonResponse(http.StatusOK, map[string]any{
					"items": []any{map[string]any{
						"id":         fipB,
						"ip_address": fipIP,
						"state":      "free",
						"project_id": dbaasProject,
					}},
					"total": 1,
				}), nil
			case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/floating-ips/"+fipB:
				deletesB++
				return jsonResponse(http.StatusNoContent, ""), nil
			default:
				return jsonResponse(http.StatusNotFound, `{"code":"floating_ip_not_found","message":"floating ip not found"}`), nil
			}
		})

		dir := t.TempDir()
		r := newDeleteRegressionRegistry(t, rt, dir)
		eng, err := r.newEngine(nil)
		if err != nil {
			t.Fatalf("newEngine: %v", err)
		}
		legacy, err := intent.Open(intent.Dir(dir), intent.Intent{
			Tool:           "release_floating_ip",
			Name:           spacedIP,
			Target:         "id=" + fipA,
			ProjectID:      dbaasProject,
			Key:            eng.Maker(),
			KeyFingerprint: makerFingerprint(eng),
			StartedAt:      time.Now().Add(-time.Minute),
			Counts:         true,
			Sent:           true,
			Canon:          []byte(`{"ip_address":"  203.0.113.78  "}`),
		})
		if err != nil {
			t.Fatalf("open legacy receipt: %v", err)
		}
		intent.End(legacy, history.Outcome{Result: history.Unknown})

		for _, repeatIP := range []string{spacedIP, fipIP} {
			rep, repText, repErr := callNamed(t, r, "release_floating_ip", map[string]any{
				"ip_address": repeatIP,
				"confirmed":  true,
			})
			if !repErr || rep["reason"] != clerrors.CodeUsage || rep["status"] != "refused" || deletesB != 0 {
				t.Fatalf("legacy receipt repeat %q must refuse with 0 DELETE: err=%v delB=%d text=%s", repeatIP, repErr, deletesB, repText)
			}
			if got := intent.Pending(intent.Dir(dir)); len(got) != 1 || got[0].Target != "id="+fipA {
				t.Fatalf("legacy receipt must stay preserved after %q, got %+v", repeatIP, got)
			}
		}
	})

	t.Run("spaced_first_then_trimmed_repeat_settles_when_absent", func(t *testing.T) {
		var mu sync.Mutex
		live := true
		deletes := 0
		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			mu.Lock()
			isLive := live
			mu.Unlock()
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips":
				if isLive {
					return jsonResponse(http.StatusOK, map[string]any{
						"items": []any{map[string]any{"id": fipA, "ip_address": fipIP, "state": "free", "project_id": dbaasProject}},
						"total": 1,
					}), nil
				}
				return jsonResponse(http.StatusOK, map[string]any{"items": []any{}, "total": 0}), nil
			case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/floating-ips/"+fipA:
				mu.Lock()
				deletes++
				live = false
				mu.Unlock()
				return jsonResponse(http.StatusServiceUnavailable, `{"message":"gateway unavailable"}`), nil
			default:
				return jsonResponse(http.StatusNotFound, `{}`), nil
			}
		})

		dir := t.TempDir()
		r := newDeleteRegressionRegistry(t, rt, dir)
		_, _, firstErr := callNamed(t, r, "release_floating_ip", map[string]any{"ip_address": spacedIP, "confirmed": true})
		if !firstErr || deletes != 1 {
			t.Fatalf("first call: err=%v deletes=%d", firstErr, deletes)
		}
		again, againText, againErr := callNamed(t, r, "release_floating_ip", map[string]any{"ip_address": fipIP, "confirmed": true})
		if againErr || again["status"] != "already_deleted" || deletes != 1 {
			t.Fatalf("trimmed repeat: err=%v deletes=%d text=%s", againErr, deletes, againText)
		}
		prev, _ := again["previous_delete"].(map[string]any)
		if prev == nil || prev["sent"] != true || prev["settled"] != true {
			t.Fatalf("trimmed repeat must settle normalized receipt: %s", againText)
		}
		if got := intent.Pending(intent.Dir(dir)); len(got) != 0 {
			t.Fatalf("trimmed repeat left open receipts: %+v", got)
		}
	})
}

func TestReleaseFloatingIPByID_ConflictingProjectRefused(t *testing.T) {
	const (
		fipB           = "88888888-8888-4888-8888-888888888882"
		fipIP          = "203.0.113.82"
		foreignProject = "99999999-9999-4999-8999-999999999999"
	)

	makeRT := func(listProject, cardProject string, cardGets, deletes *int) http.RoundTripper {
		return roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips":
				item := map[string]any{"id": fipB, "ip_address": fipIP, "state": "free"}
				if listProject != "" {
					item["project_id"] = listProject
				}
				return jsonResponse(http.StatusOK, map[string]any{"items": []any{item}, "total": 1}), nil
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips/"+fipB:
				*cardGets++
				card := map[string]any{"id": fipB, "ip_address": fipIP, "state": "free"}
				if cardProject != "" {
					card["project_id"] = cardProject
				}
				return jsonResponse(http.StatusOK, card), nil
			case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/floating-ips/"+fipB:
				*deletes++
				return jsonResponse(http.StatusNoContent, ""), nil
			default:
				return jsonResponse(http.StatusNotFound, `{}`), nil
			}
		})
	}

	t.Run("mcp_unbound_card_project_mismatch", func(t *testing.T) {
		cardGets, deletes := 0, 0
		r := newDeleteRegressionRegistry(t, makeRT(dbaasProject, foreignProject, &cardGets, &deletes), t.TempDir())
		m, text, isErr := callNamed(t, r, "release_floating_ip", map[string]any{"id": fipB, "confirmed": true})
		if !isErr || m["reason"] != clerrors.CodeAPIError || deletes != 0 {
			t.Fatalf("unbound card project mismatch: want API_ERROR and 0 DELETE, got err=%v deletes=%d text=%s", isErr, deletes, text)
		}
	})

	t.Run("mcp_allow_project_card_project_mismatch", func(t *testing.T) {
		cardGets, deletes := 0, 0
		r := newDeleteRegressionRegistry(t, makeRT(dbaasProject, foreignProject, &cardGets, &deletes), t.TempDir())
		r.SetProjectPolicy(projectscope.New([]string{dbaasProject}))
		m, text, isErr := callNamed(t, r, "release_floating_ip", map[string]any{"id": fipB, "confirmed": true})
		if !isErr || m["reason"] != clerrors.CodeNotFound || deletes != 0 {
			t.Fatalf("allow-project card project mismatch: want NOT_FOUND and 0 DELETE, got err=%v deletes=%d text=%s", isErr, deletes, text)
		}
		if strings.Contains(text, foreignProject) {
			t.Fatalf("allow-project refusal must not leak foreign project ID: %s", text)
		}
	})

	t.Run("mcp_allow_project_list_row_project_mismatch", func(t *testing.T) {
		cardGets, deletes := 0, 0
		r := newDeleteRegressionRegistry(t, makeRT(foreignProject, dbaasProject, &cardGets, &deletes), t.TempDir())
		r.SetProjectPolicy(projectscope.New([]string{dbaasProject}))
		m, text, isErr := callNamed(t, r, "release_floating_ip", map[string]any{"id": fipB, "confirmed": true})
		if !isErr || m["reason"] != clerrors.CodeNotFound || cardGets != 0 || deletes != 0 {
			t.Fatalf("allow-project list row mismatch: want NOT_FOUND, 0 card GET, 0 DELETE; got err=%v cardGets=%d deletes=%d text=%s", isErr, cardGets, deletes, text)
		}
	})

	for _, tc := range []struct {
		name        string
		bound       bool
		cardProject string
	}{
		{"unbound_consistent_project", false, dbaasProject},
		{"unbound_empty_card_project", false, ""},
		{"allow_project_consistent_project", true, dbaasProject},
		{"allow_project_empty_card_project", true, ""},
	} {
		t.Run("control/"+tc.name, func(t *testing.T) {
			cardGets, deletes := 0, 0
			r := newDeleteRegressionRegistry(t, makeRT(dbaasProject, tc.cardProject, &cardGets, &deletes), t.TempDir())
			if tc.bound {
				r.SetProjectPolicy(projectscope.New([]string{dbaasProject}))
			}
			m, text, isErr := callNamed(t, r, "release_floating_ip", map[string]any{"id": fipB, "confirmed": true})
			if isErr || m["status"] != "ok" || deletes != 1 {
				t.Fatalf("control %s: want status=ok and 1 DELETE, got err=%v deletes=%d text=%s", tc.name, isErr, deletes, text)
			}
		})
	}
}

func TestVpcRouteDelete_ConcurrentStaleGETBarrierSendsSingleDelete(t *testing.T) {
	const (
		vpcID   = "44444444-4444-4444-8444-444444444451"
		routeID = "44444444-4444-4444-8444-444444444452"
		op1     = "44444444-4444-4444-8444-444444444453"
	)

	outcomes := []struct {
		name      string
		delStatus int
		delBody   any
	}{
		{"done_false", http.StatusOK, map[string]any{"id": op1, "done": false, "resourceId": routeID}},
		{"http_503", http.StatusServiceUnavailable, `{"message":"gateway unavailable"}`},
		{"done_true", http.StatusOK, map[string]any{"id": op1, "done": true, "resourceId": routeID}},
	}

	for _, outcome := range outcomes {
		for _, callers := range []int{2, 10} {
			t.Run(fmt.Sprintf("%s/callers_%d", outcome.name, callers), func(t *testing.T) {
				var (
					getsArrived     atomic.Int32
					deletes         atomic.Int32
					allGETsEntered  = make(chan struct{})
					allGETsOnce     sync.Once
					winnerFinished  = make(chan struct{})
					winnerCallerIdx atomic.Int32
				)
				winnerCallerIdx.Store(-1)

				rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
					switch {
					case r.Method == http.MethodGet && r.URL.Path == "/v1/vpcs/"+vpcID:
						return jsonResponse(http.StatusOK, map[string]any{"id": vpcID, "name": "v1", "projectId": dbaasProject}), nil
					case r.Method == http.MethodGet && r.URL.Path == "/v1/vpcs/"+vpcID+"/routes/static":
						seq := getsArrived.Add(1)
						if int(seq) == callers {
							allGETsOnce.Do(func() { close(allGETsEntered) })
						}
						// Wait until all callers have started GET with the pre-delete generation.
						<-allGETsEntered
						// Let caller #1 proceed to DELETE while all other callers hold their
						// stale ROUTE_STATUS_CREATED response until caller #1 has completely finished.
						if seq > 1 {
							<-winnerFinished
						}
						return jsonResponse(http.StatusOK, map[string]any{
							"routes": []any{map[string]any{"id": routeID, "subnet": "192.0.2.0/24", "status": "ROUTE_STATUS_CREATED", "vpcId": vpcID}},
							"total":  1,
						}), nil
					case r.Method == http.MethodDelete && r.URL.Path == "/v1/vpcs/"+vpcID+"/routes/static/"+routeID:
						deletes.Add(1)
						return jsonResponse(outcome.delStatus, outcome.delBody), nil
					case r.Method == http.MethodGet && r.URL.Path == "/v1/vpcs/operations/"+op1:
						return jsonResponse(http.StatusOK, map[string]any{"id": op1, "done": false, "resourceId": routeID}), nil
					default:
						return jsonResponse(http.StatusNotFound, `{"code":5,"message":"not found"}`), nil
					}
				})

				dir := t.TempDir()
				r := newDeleteRegressionRegistry(t, rt, dir)
				tl, ok := r.Lookup("vpc_route_delete")
				if !ok {
					t.Fatal("missing vpc_route_delete")
				}

				type callRes struct {
					text  string
					isErr bool
					data  map[string]any
				}
				results := make([]callRes, callers)
				winnerDoneOnce := sync.Once{}
				var wg sync.WaitGroup
				for i := 0; i < callers; i++ {
					wg.Add(1)
					go func(idx int) {
						defer wg.Done()
						text, isErr := tl.Handler(context.Background(), map[string]any{
							"vpc_id":    vpcID,
							"route_id":  routeID,
							"confirmed": true,
						})
						var m map[string]any
						_ = json.Unmarshal([]byte(text), &m)
						results[idx] = callRes{text: text, isErr: isErr, data: m}
						if winnerCallerIdx.CompareAndSwap(-1, int32(idx)) {
							winnerDoneOnce.Do(func() { close(winnerFinished) })
						}
					}(i)
				}
				wg.Wait()

				if got := deletes.Load(); got != 1 {
					t.Fatalf("%s (%d callers): expected strictly 1 DELETE, got %d", outcome.name, callers, got)
				}

				winner := int(winnerCallerIdx.Load())
				for i, res := range results {
					if i == winner {
						switch outcome.name {
						case "done_false":
							if res.isErr || res.data["status"] != "deleting" || res.data["operation_id"] != op1 {
								t.Errorf("winner %d (%s): unexpected %v %s", i, outcome.name, res.isErr, res.text)
							}
						case "http_503":
							if !res.isErr || res.data["reason"] != clerrors.CodeAPIError {
								t.Errorf("winner %d (%s): unexpected %v %s", i, outcome.name, res.isErr, res.text)
							}
						case "done_true":
							if res.isErr || (res.data["status"] != "deleted" && res.data["status"] != "deleting") || res.data["operation_id"] != op1 {
								t.Errorf("winner %d (%s): unexpected %v %s", i, outcome.name, res.isErr, res.text)
							}
						}
						continue
					}
					switch outcome.name {
					case "done_false":
						if !((!res.isErr && res.data["status"] == "deleting" && res.data["operation_id"] == op1) ||
							(res.isErr && res.data["reason"] == clerrors.CodeConfirmationRequired)) {
							t.Errorf("stale caller %d (%s): unexpected %v %s", i, outcome.name, res.isErr, res.text)
						}
					case "http_503", "done_true":
						if !res.isErr || res.data["reason"] != clerrors.CodeConfirmationRequired {
							t.Errorf("stale caller %d (%s): want safe stop CONFIRMATION_REQUIRED, got err=%v %s", i, outcome.name, res.isErr, res.text)
						}
					}
				}

				entries, err := os.ReadDir(networkDeleteDir(dir))
				switch outcome.name {
				case "done_false":
					if err != nil || len(entries) != 1 {
						t.Fatalf("done_false: expected 1 standalone receipt, got %v (%v)", entries, err)
					}
				case "http_503":
					if err != nil || len(entries) != 1 {
						t.Fatalf("http_503: expected 1 standalone receipt, got %v (%v)", entries, err)
					}
					raw, rErr := os.ReadFile(filepath.Join(networkDeleteDir(dir), entries[0].Name()))
					var saved madeCall
					if rErr != nil || json.Unmarshal(raw, &saved) != nil || saved.DeleteSender != deleteReturnedUnknown {
						t.Fatalf("http_503: expected deleteReturnedUnknown receipt, got %s (%v)", raw, rErr)
					}
					if pending := intent.Pending(intent.Dir(dir)); len(pending) != 1 {
						t.Fatalf("http_503: expected 1 open intent receipt, got %d", len(pending))
					}
				case "done_true":
					if err != nil || len(entries) != 1 {
						t.Fatalf("done_true: expected 1 signed deleteSucceededMarker receipt while list lags, got %v (%v)", entries, err)
					}
					raw, rErr := os.ReadFile(filepath.Join(networkDeleteDir(dir), entries[0].Name()))
					var saved madeCall
					eng, engErr := r.newEngine(nil)
					if rErr != nil || engErr != nil || json.Unmarshal(raw, &saved) != nil ||
						saved.DeleteSender != deleteSucceededMarker || saved.DeleteOperation != op1 ||
						saved.ID != routeID || !saved.deleting(eng) {
						t.Fatalf("done_true: expected signed deleteSucceededMarker receipt for %s/%s, got %s (readErr=%v engErr=%v)", routeID, op1, raw, rErr, engErr)
					}
				}
			})
		}
	}
}

func TestReleaseFloatingIP_ConflictingOrDuplicateProjectJSONRefused(t *testing.T) {
	const (
		fipID          = "88888888-8888-4888-8888-888888888891"
		fipIP          = "203.0.113.91"
		foreignProject = "99999999-9999-4999-8999-999999999999"
	)

	goodCard := fmt.Sprintf(`{"id":%q,"ip_address":%q,"state":"free","project_id":%q}`, fipID, fipIP, dbaasProject)
	goodList := fmt.Sprintf(`{"items":[%s],"total":1}`, goodCard)

	conflictPayloads := []struct {
		name string
		body string
	}{
		{"dup_project_id_other_then_active", fmt.Sprintf(`{"id":%q,"ip_address":%q,"state":"free","project_id":%q,"project_id":%q}`, fipID, fipIP, foreignProject, dbaasProject)},
		{"dup_project_id_active_then_other", fmt.Sprintf(`{"id":%q,"ip_address":%q,"state":"free","project_id":%q,"project_id":%q}`, fipID, fipIP, dbaasProject, foreignProject)},
		{"project_id_vs_projectId_other_first", fmt.Sprintf(`{"id":%q,"ip_address":%q,"state":"free","project_id":%q,"projectId":%q}`, fipID, fipIP, foreignProject, dbaasProject)},
		{"project_id_vs_projectId_active_first", fmt.Sprintf(`{"id":%q,"ip_address":%q,"state":"free","project_id":%q,"projectId":%q}`, fipID, fipIP, dbaasProject, foreignProject)},
		{"project_id_vs_projectID_other_first", fmt.Sprintf(`{"id":%q,"ip_address":%q,"state":"free","project_id":%q,"projectID":%q}`, fipID, fipIP, foreignProject, dbaasProject)},
		{"project_id_vs_projectID_active_first", fmt.Sprintf(`{"id":%q,"ip_address":%q,"state":"free","project_id":%q,"projectID":%q}`, fipID, fipIP, dbaasProject, foreignProject)},
		{"project_id_vs_nested_id_other_first", fmt.Sprintf(`{"id":%q,"ip_address":%q,"state":"free","project":{"id":%q},"project_id":%q}`, fipID, fipIP, foreignProject, dbaasProject)},
		{"project_id_vs_nested_id_active_first", fmt.Sprintf(`{"id":%q,"ip_address":%q,"state":"free","project_id":%q,"project":{"id":%q}}`, fipID, fipIP, dbaasProject, foreignProject)},
		{"project_id_vs_nested_uuid_other_first", fmt.Sprintf(`{"id":%q,"ip_address":%q,"state":"free","project":{"uuid":%q},"project_id":%q}`, fipID, fipIP, foreignProject, dbaasProject)},
		{"project_id_vs_nested_uuid_active_first", fmt.Sprintf(`{"id":%q,"ip_address":%q,"state":"free","project_id":%q,"project":{"uuid":%q}}`, fipID, fipIP, dbaasProject, foreignProject)},
		{"nested_id_vs_projectID_other_first", fmt.Sprintf(`{"id":%q,"ip_address":%q,"state":"free","project":{"id":%q,"projectID":%q}}`, fipID, fipIP, foreignProject, dbaasProject)},
		{"nested_id_vs_projectID_active_first", fmt.Sprintf(`{"id":%q,"ip_address":%q,"state":"free","project":{"id":%q,"projectID":%q}}`, fipID, fipIP, dbaasProject, foreignProject)},
	}

	for _, tc := range conflictPayloads {
		t.Run("card_mcp_unbound/"+tc.name, func(t *testing.T) {
			deletes := 0
			rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips/"+fipID:
					return jsonResponse(http.StatusOK, tc.body), nil
				case r.Method == http.MethodDelete:
					deletes++
					return jsonResponse(http.StatusNoContent, ""), nil
				default:
					return jsonResponse(http.StatusNotFound, `{}`), nil
				}
			})
			r := newDeleteRegressionRegistry(t, rt, t.TempDir())
			m, text, isErr := callNamed(t, r, "release_floating_ip", map[string]any{"id": fipID, "confirmed": true})
			if !isErr || m["reason"] != clerrors.CodeAPIError || deletes != 0 {
				t.Fatalf("card unbound (%s): want API_ERROR and 0 DELETE, got err=%v deletes=%d text=%s", tc.name, isErr, deletes, text)
			}
		})

		t.Run("card_mcp_allow_project/"+tc.name, func(t *testing.T) {
			deletes := 0
			rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips":
					return jsonResponse(http.StatusOK, goodList), nil
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips/"+fipID:
					return jsonResponse(http.StatusOK, tc.body), nil
				case r.Method == http.MethodDelete:
					deletes++
					return jsonResponse(http.StatusNoContent, ""), nil
				default:
					return jsonResponse(http.StatusNotFound, `{}`), nil
				}
			})
			r := newDeleteRegressionRegistry(t, rt, t.TempDir())
			r.SetProjectPolicy(projectscope.New([]string{dbaasProject}))
			m, text, isErr := callNamed(t, r, "release_floating_ip", map[string]any{"id": fipID, "confirmed": true})
			if !isErr || m["reason"] != clerrors.CodeAPIError || deletes != 0 {
				t.Fatalf("card allow-project (%s): want API_ERROR and 0 DELETE, got err=%v deletes=%d text=%s", tc.name, isErr, deletes, text)
			}
			if strings.Contains(text, foreignProject) {
				t.Fatalf("card allow-project (%s) leaked foreign project ID: %s", tc.name, text)
			}
		})

		t.Run("list_mcp_allow_project_by_id/"+tc.name, func(t *testing.T) {
			cardGets, deletes := 0, 0
			rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips":
					return jsonResponse(http.StatusOK, fmt.Sprintf(`{"items":[%s],"total":1}`, tc.body)), nil
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips/"+fipID:
					cardGets++
					return jsonResponse(http.StatusOK, goodCard), nil
				case r.Method == http.MethodDelete:
					deletes++
					return jsonResponse(http.StatusNoContent, ""), nil
				default:
					return jsonResponse(http.StatusNotFound, `{}`), nil
				}
			})
			r := newDeleteRegressionRegistry(t, rt, t.TempDir())
			r.SetProjectPolicy(projectscope.New([]string{dbaasProject}))
			m, text, isErr := callNamed(t, r, "release_floating_ip", map[string]any{"id": fipID, "confirmed": true})
			if !isErr || m["reason"] != clerrors.CodeAPIError || cardGets != 0 || deletes != 0 {
				t.Fatalf("list allow-project (%s): want API_ERROR, 0 card GET, 0 DELETE; got err=%v cardGets=%d deletes=%d text=%s",
					tc.name, isErr, cardGets, deletes, text)
			}
			if strings.Contains(text, foreignProject) {
				t.Fatalf("list allow-project (%s) leaked foreign project ID: %s", tc.name, text)
			}
		})

		t.Run("list_mcp_by_ip/"+tc.name, func(t *testing.T) {
			for _, bound := range []bool{false, true} {
				deletes := 0
				rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
					switch {
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips":
						return jsonResponse(http.StatusOK, fmt.Sprintf(`{"items":[%s],"total":1}`, tc.body)), nil
					case r.Method == http.MethodDelete:
						deletes++
						return jsonResponse(http.StatusNoContent, ""), nil
					default:
						return jsonResponse(http.StatusNotFound, `{}`), nil
					}
				})
				r := newDeleteRegressionRegistry(t, rt, t.TempDir())
				if bound {
					r.SetProjectPolicy(projectscope.New([]string{dbaasProject}))
				}
				m, text, isErr := callNamed(t, r, "release_floating_ip", map[string]any{"ip_address": fipIP, "confirmed": true})
				if !isErr || m["reason"] != clerrors.CodeAPIError || deletes != 0 {
					t.Fatalf("list by ip (bound=%v %s): want API_ERROR and 0 DELETE, got err=%v deletes=%d text=%s",
						bound, tc.name, isErr, deletes, text)
				}
			}
		})
	}

	// Control: consistent project across project_id and nested project.id still allows confirmed release.
	for _, bound := range []bool{false, true} {
		t.Run(fmt.Sprintf("control_consistent_nested/bound_%v", bound), func(t *testing.T) {
			consistent := fmt.Sprintf(`{"id":%q,"ip_address":%q,"state":"free","project_id":%q,"project":{"id":%q,"uuid":%q}}`,
				fipID, fipIP, dbaasProject, dbaasProject, dbaasProject)
			deletes := 0
			rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips":
					return jsonResponse(http.StatusOK, fmt.Sprintf(`{"items":[%s],"total":1}`, consistent)), nil
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips/"+fipID:
					return jsonResponse(http.StatusOK, consistent), nil
				case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/floating-ips/"+fipID:
					deletes++
					return jsonResponse(http.StatusNoContent, ""), nil
				default:
					return jsonResponse(http.StatusNotFound, `{}`), nil
				}
			})
			r := newDeleteRegressionRegistry(t, rt, t.TempDir())
			if bound {
				r.SetProjectPolicy(projectscope.New([]string{dbaasProject}))
			}
			m, text, isErr := callNamed(t, r, "release_floating_ip", map[string]any{"id": fipID, "confirmed": true})
			if isErr || m["status"] != "ok" || deletes != 1 {
				t.Fatalf("consistent control (bound=%v): want ok and 1 DELETE, got err=%v deletes=%d text=%s", bound, isErr, deletes, text)
			}
		})
	}
}

func TestReleaseFloatingIPByIP_LegacyR2SpacedReceiptSettlesOnAbsenceAndStopsOnReassign(t *testing.T) {
	const (
		fipA     = "77777777-7777-4777-8777-777777777781"
		fipB     = "77777777-7777-4777-8777-777777777782"
		fipIP    = "203.0.113.79"
		spacedIP = "  203.0.113.79  "
	)

	writeLegacyReceipt := func(t *testing.T, r *Registry, dir string) {
		t.Helper()
		eng, err := r.newEngine(nil)
		if err != nil {
			t.Fatalf("newEngine: %v", err)
		}
		legacy, err := intent.Open(intent.Dir(dir), intent.Intent{
			Tool:           "release_floating_ip",
			Name:           spacedIP,
			Target:         "id=" + fipA,
			ProjectID:      dbaasProject,
			Key:            eng.Maker(),
			KeyFingerprint: makerFingerprint(eng),
			StartedAt:      time.Now().Add(-time.Minute),
			Counts:         true,
			Sent:           true,
			Canon:          []byte(fmt.Sprintf(`{"ip_address":%q}`, spacedIP)),
		})
		if err != nil {
			t.Fatalf("open legacy receipt: %v", err)
		}
		intent.End(legacy, history.Outcome{Result: history.Unknown})
	}

	for _, repeatIP := range []string{spacedIP, fipIP} {
		t.Run(fmt.Sprintf("absent/repeat_%q", repeatIP), func(t *testing.T) {
			deletes := 0
			rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips":
					return jsonResponse(http.StatusOK, map[string]any{"items": []any{}, "total": 0}), nil
				case r.Method == http.MethodDelete:
					deletes++
					return jsonResponse(http.StatusNoContent, ""), nil
				default:
					return jsonResponse(http.StatusNotFound, `{}`), nil
				}
			})
			dir := t.TempDir()
			r := newDeleteRegressionRegistry(t, rt, dir)
			writeLegacyReceipt(t, r, dir)

			m, text, isErr := callNamed(t, r, "release_floating_ip", map[string]any{
				"ip_address": repeatIP,
				"confirmed":  true,
			})
			if isErr || m["status"] != "already_deleted" || deletes != 0 {
				t.Fatalf("absent repeat %q: want already_deleted and 0 DELETE, got err=%v deletes=%d text=%s", repeatIP, isErr, deletes, text)
			}
			prev, _ := m["previous_delete"].(map[string]any)
			if prev == nil || prev["sent"] != true || prev["settled"] != true || prev["target"] != "id="+fipA {
				t.Fatalf("absent repeat %q: missing settled previous_delete facts: %s", repeatIP, text)
			}
			if pending := intent.Pending(intent.Dir(dir)); len(pending) != 0 {
				t.Fatalf("absent repeat %q: legacy receipt not closed, got %+v", repeatIP, pending)
			}
		})

		t.Run(fmt.Sprintf("allow_project_deleting/repeat_%q", repeatIP), func(t *testing.T) {
			deletes := 0
			rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips":
					return jsonResponse(http.StatusOK, map[string]any{
						"items": []any{map[string]any{
							"id":         fipA,
							"ip_address": fipIP,
							"state":      "deleting",
							"project_id": dbaasProject,
						}},
						"total": 1,
					}), nil
				case r.Method == http.MethodDelete:
					deletes++
					return jsonResponse(http.StatusNoContent, ""), nil
				default:
					return jsonResponse(http.StatusNotFound, `{}`), nil
				}
			})
			dir := t.TempDir()
			r := newDeleteRegressionRegistry(t, rt, dir)
			r.SetProjectPolicy(projectscope.New([]string{dbaasProject}))
			writeLegacyReceipt(t, r, dir)

			m, text, isErr := callNamed(t, r, "release_floating_ip", map[string]any{
				"ip_address": repeatIP,
				"confirmed":  true,
			})
			if isErr || m["status"] != "deleting" || m["already_deleting"] != true || deletes != 0 {
				t.Fatalf("allow-project deleting repeat %q: want status=deleting and 0 DELETE, got err=%v deletes=%d text=%s", repeatIP, isErr, deletes, text)
			}
			prev, _ := m["previous_delete"].(map[string]any)
			if prev == nil || prev["sent"] != true || prev["settled"] != true || prev["target"] != "id="+fipA {
				t.Fatalf("allow-project deleting repeat %q: missing settled previous_delete facts: %s", repeatIP, text)
			}
			if pending := intent.Pending(intent.Dir(dir)); len(pending) != 0 {
				t.Fatalf("allow-project deleting repeat %q: legacy receipt not closed, got %+v", repeatIP, pending)
			}
		})

		t.Run(fmt.Sprintf("reassigned/repeat_%q", repeatIP), func(t *testing.T) {
			deletesB := 0
			rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips":
					return jsonResponse(http.StatusOK, map[string]any{
						"items": []any{map[string]any{
							"id":         fipB,
							"ip_address": fipIP,
							"state":      "free",
							"project_id": dbaasProject,
						}},
						"total": 1,
					}), nil
				case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/floating-ips/"+fipB:
					deletesB++
					return jsonResponse(http.StatusNoContent, ""), nil
				default:
					return jsonResponse(http.StatusNotFound, `{}`), nil
				}
			})
			dir := t.TempDir()
			r := newDeleteRegressionRegistry(t, rt, dir)
			writeLegacyReceipt(t, r, dir)

			m, text, isErr := callNamed(t, r, "release_floating_ip", map[string]any{
				"ip_address": repeatIP,
				"confirmed":  true,
			})
			if !isErr || m["reason"] != clerrors.CodeUsage || m["status"] != "refused" || deletesB != 0 {
				t.Fatalf("reassigned repeat %q: want USAGE refusal and 0 DELETE for B, got err=%v delB=%d text=%s", repeatIP, isErr, deletesB, text)
			}
			if pending := intent.Pending(intent.Dir(dir)); len(pending) != 1 || pending[0].Target != "id="+fipA {
				t.Fatalf("reassigned repeat %q: legacy receipt must stay open, got %+v", repeatIP, pending)
			}
		})
	}

	// Legacy by-ID receipt with padded id settles cleanly on trimmed repeat.
	spacedID := "  " + fipA + "  "
	t.Run("legacy_spaced_id_absent", func(t *testing.T) {
		deletes := 0
		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips/"+fipA:
				return jsonResponse(http.StatusNotFound, `{"code":"floating_ip_not_found","message":"floating ip not found"}`), nil
			case r.Method == http.MethodDelete:
				deletes++
				return jsonResponse(http.StatusNoContent, ""), nil
			default:
				return jsonResponse(http.StatusNotFound, `{}`), nil
			}
		})
		dir := t.TempDir()
		r := newDeleteRegressionRegistry(t, rt, dir)
		eng, err := r.newEngine(nil)
		if err != nil {
			t.Fatalf("newEngine: %v", err)
		}
		legacy, err := intent.Open(intent.Dir(dir), intent.Intent{
			Tool:           "release_floating_ip",
			Target:         "id=" + spacedID,
			Key:            eng.Maker(),
			KeyFingerprint: makerFingerprint(eng),
			StartedAt:      time.Now().Add(-time.Minute),
			Counts:         true,
			Sent:           true,
			Canon:          []byte(fmt.Sprintf(`{"id":%q}`, spacedID)),
		})
		if err != nil {
			t.Fatalf("open legacy by-id receipt: %v", err)
		}
		intent.End(legacy, history.Outcome{Result: history.Unknown})

		m, text, isErr := callNamed(t, r, "release_floating_ip", map[string]any{
			"id":        fipA,
			"confirmed": true,
		})
		if isErr || m["status"] != "already_deleted" || deletes != 0 {
			t.Fatalf("legacy spaced id repeat: want already_deleted and 0 DELETE, got err=%v deletes=%d text=%s", isErr, deletes, text)
		}
		prev, _ := m["previous_delete"].(map[string]any)
		if prev == nil || prev["sent"] != true || prev["settled"] != true {
			t.Fatalf("legacy spaced id repeat: missing settled previous_delete: %s", text)
		}
		if pending := intent.Pending(intent.Dir(dir)); len(pending) != 0 {
			t.Fatalf("legacy spaced id repeat: legacy receipt not closed, got %+v", pending)
		}
	})
}

func TestVpcRouteDelete_StandaloneImmediateDoneTrueRetainsSucceededMarkerAcrossRegistries(t *testing.T) {
	const (
		vpcID   = "44444444-4444-4444-8444-444444444461"
		routeID = "44444444-4444-4444-8444-444444444462"
		op1     = "44444444-4444-4444-8444-444444444463"
	)

	var (
		routeListed atomic.Bool
		deletes     atomic.Int32
		opPolls     atomic.Int32
	)
	routeListed.Store(true)

	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/vpcs/"+vpcID:
			return jsonResponse(http.StatusOK, map[string]any{"id": vpcID, "name": "v1", "projectId": dbaasProject}), nil
		case r.Method == http.MethodGet && r.URL.Path == "/v1/vpcs/"+vpcID+"/routes/static":
			if routeListed.Load() {
				return jsonResponse(http.StatusOK, map[string]any{
					"routes": []any{map[string]any{"id": routeID, "subnet": "192.0.2.0/24", "status": "ROUTE_STATUS_CREATED", "vpcId": vpcID}},
					"total":  1,
				}), nil
			}
			return jsonResponse(http.StatusOK, map[string]any{"routes": []any{}, "total": 0}), nil
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/vpcs/"+vpcID+"/routes/static/"+routeID:
			deletes.Add(1)
			return jsonResponse(http.StatusOK, map[string]any{"id": op1, "done": true, "resourceId": routeID}), nil
		case r.Method == http.MethodGet && r.URL.Path == "/v1/vpcs/operations/"+op1:
			opPolls.Add(1)
			return jsonResponse(http.StatusOK, map[string]any{"id": op1, "done": true, "resourceId": routeID}), nil
		default:
			return jsonResponse(http.StatusNotFound, `{"code":5,"message":"not found"}`), nil
		}
	})

	dir := t.TempDir()
	fileKey := standaloneDeleteKey("vpc_route_create", dbaasProject, "vpc_id="+vpcID, routeID)

	// 1. Standalone confirmed DELETE completes immediately with done:true while vpc_routes still lags.
	r1 := newDeleteRegressionRegistry(t, rt, dir)
	m1, text1, err1 := callNamed(t, r1, "vpc_route_delete", map[string]any{
		"vpc_id":    vpcID,
		"route_id":  routeID,
		"confirmed": true,
	})
	if err1 || deletes.Load() != 1 || m1["operation_id"] != op1 {
		t.Fatalf("first delete: want 1 DELETE and operation_id=%s, got err=%v deletes=%d text=%s", op1, err1, deletes.Load(), text1)
	}
	if madeFiles, _ := filepath.Glob(filepath.Join(MadeDir(dir), "*.json")); len(madeFiles) != 0 {
		t.Fatalf("expected standalone scenario (0 made/ receipts), got %v", madeFiles)
	}

	receiptPath := filepath.Join(networkDeleteDir(dir), fileKey)
	raw1, err := os.ReadFile(receiptPath)
	if err != nil {
		t.Fatalf("expected signed deleteSucceededMarker receipt after immediate done:true: %v", err)
	}
	eng, err := r1.newEngine(nil)
	if err != nil {
		t.Fatalf("newEngine: %v", err)
	}
	var saved madeCall
	if err := json.Unmarshal(raw1, &saved); err != nil ||
		saved.DeleteSender != deleteSucceededMarker || saved.DeleteOperation != op1 ||
		saved.ID != routeID || !saved.deleting(eng) {
		t.Fatalf("saved receipt = %s (%v), want signed deleteSucceededMarker for %s/%s", raw1, err, routeID, op1)
	}
	genAfterFirst, genOK := readStandaloneDeleteGen(intent.Dir(dir), fileKey)
	if !genOK || genAfterFirst < 2 {
		t.Fatalf("expected deleting-gen >= 2 after immediate done:true, got gen=%d ok=%v", genAfterFirst, genOK)
	}

	// 2. Confirmed repeat on a fresh Registry sharing the state directory while
	// vpc_routes still lists the route must return status=deleted with 0 extra DELETEs.
	r2 := newDeleteRegressionRegistry(t, rt, dir)
	m2, text2, err2 := callNamed(t, r2, "vpc_route_delete", map[string]any{
		"vpc_id":    vpcID,
		"route_id":  routeID,
		"confirmed": true,
	})
	if err2 || m2["status"] != "deleted" || m2["operation_id"] != op1 || m2["route_id"] != routeID {
		t.Fatalf("confirmed repeat on fresh Registry: want status=deleted op=%s, got err=%v text=%s", op1, err2, text2)
	}
	if got := deletes.Load(); got != 1 {
		t.Fatalf("confirmed repeat on lagging list sent extra DELETE: got %d, want 1", got)
	}
	if got := opPolls.Load(); got != 0 {
		t.Fatalf("confirmed repeat with deleteSucceededMarker polled operation unnecessarily: got %d polls", got)
	}
	raw2, err := os.ReadFile(receiptPath)
	if err != nil || !bytes.Equal(raw1, raw2) {
		t.Fatalf("deleteSucceededMarker receipt changed while list still lags: err=%v", err)
	}

	// 3. Unconfirmed preview on another fresh Registry also reports status=deleted without touching disk.
	r3 := newDeleteRegressionRegistry(t, rt, dir)
	m3, text3, err3 := callNamed(t, r3, "vpc_route_delete", map[string]any{
		"vpc_id":    vpcID,
		"route_id":  routeID,
		"confirmed": false,
	})
	if err3 || m3["status"] != "deleted" || m3["operation_id"] != op1 || deletes.Load() != 1 {
		t.Fatalf("preview repeat on fresh Registry: want status=deleted and 1 DELETE, got err=%v deletes=%d text=%s", err3, deletes.Load(), text3)
	}

	// 4. Fresh complete vpc_routes list without the route reconciles and removes the marker.
	routeListed.Store(false)
	r4 := newDeleteRegressionRegistry(t, rt, dir)
	if _, text4, err4 := callNamed(t, r4, "vpc_routes", map[string]any{"vpc_id": vpcID}); err4 {
		t.Fatalf("vpc_routes reconcile failed: %s", text4)
	}
	if _, err := os.Stat(receiptPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected deleteSucceededMarker reconciled after route vanished from vpc_routes, stat err=%v", err)
	}
	genAfterReconcile, genOK := readStandaloneDeleteGen(intent.Dir(dir), fileKey)
	if !genOK || genAfterReconcile <= genAfterFirst {
		t.Fatalf("expected deleting-gen to advance on reconcile: before=%d after=%d ok=%v", genAfterFirst, genAfterReconcile, genOK)
	}

	// 5. Repeat after route disappeared converges to already_deleted with still 1 DELETE total.
	r5 := newDeleteRegressionRegistry(t, rt, dir)
	m5, text5, err5 := callNamed(t, r5, "vpc_route_delete", map[string]any{
		"vpc_id":    vpcID,
		"route_id":  routeID,
		"confirmed": true,
	})
	if err5 || m5["status"] != "already_deleted" || deletes.Load() != 1 {
		t.Fatalf("post-reconcile repeat: want already_deleted and 1 DELETE, got err=%v deletes=%d text=%s", err5, deletes.Load(), text5)
	}
}

func TestVpcRouteDelete_StaleCallerRechecksGenAfterOperationPoll(t *testing.T) {
	const (
		vpcID   = "44444444-4444-4444-8444-444444444471"
		routeID = "44444444-4444-4444-8444-444444444472"
		op1     = "44444444-4444-4444-8444-444444444473"
		op2     = "44444444-4444-4444-8444-444444444474"
	)

	cases := []struct {
		name               string
		secondDelStatus    int
		secondDelBody      any
		reconcileBeforeA   bool
		wantBIsErr         bool
		wantReceiptSurvive bool
	}{
		{
			name:               "concurrent_B_done_true",
			secondDelStatus:    http.StatusOK,
			secondDelBody:      map[string]any{"id": op2, "done": true, "resourceId": routeID},
			reconcileBeforeA:   false,
			wantBIsErr:         false,
			wantReceiptSurvive: true,
		},
		{
			name:               "concurrent_B_done_true_then_reconciled",
			secondDelStatus:    http.StatusOK,
			secondDelBody:      map[string]any{"id": op2, "done": true, "resourceId": routeID},
			reconcileBeforeA:   true,
			wantBIsErr:         false,
			wantReceiptSurvive: false,
		},
		{
			name:               "concurrent_B_http_400",
			secondDelStatus:    http.StatusBadRequest,
			secondDelBody:      map[string]any{"code": 3, "message": "invalid route state"},
			reconcileBeforeA:   false,
			wantBIsErr:         true,
			wantReceiptSurvive: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var (
				routeListed      atomic.Bool
				deletes          atomic.Int32
				op1Polls         atomic.Int32
				callerAInPoll    = make(chan struct{})
				releaseCallerA   = make(chan struct{})
				callerAInPollEnd sync.Once
			)
			routeListed.Store(true)

			rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/v1/vpcs/"+vpcID:
					return jsonResponse(http.StatusOK, map[string]any{"id": vpcID, "name": "v1", "projectId": dbaasProject}), nil
				case r.Method == http.MethodGet && r.URL.Path == "/v1/vpcs/"+vpcID+"/routes/static":
					if routeListed.Load() {
						return jsonResponse(http.StatusOK, map[string]any{
							"routes": []any{map[string]any{"id": routeID, "subnet": "192.0.2.0/24", "status": "ROUTE_STATUS_CREATED", "vpcId": vpcID}},
							"total":  1,
						}), nil
					}
					return jsonResponse(http.StatusOK, map[string]any{"routes": []any{}, "total": 0}), nil
				case r.Method == http.MethodDelete && r.URL.Path == "/v1/vpcs/"+vpcID+"/routes/static/"+routeID:
					n := deletes.Add(1)
					if n == 1 {
						return jsonResponse(http.StatusOK, map[string]any{"id": op1, "done": false, "resourceId": routeID}), nil
					}
					return jsonResponse(tc.secondDelStatus, tc.secondDelBody), nil
				case r.Method == http.MethodGet && r.URL.Path == "/v1/vpcs/operations/"+op1:
					if op1Polls.Add(1) == 1 {
						// Block stale caller A inside readDeleteOperation(op1) with lock released.
						callerAInPollEnd.Do(func() { close(callerAInPoll) })
						<-releaseCallerA
					}
					return jsonResponse(http.StatusOK, map[string]any{
						"id":         op1,
						"done":       true,
						"resourceId": routeID,
						"error":      map[string]any{"code": 13, "message": "delete failed"},
					}), nil
				default:
					return jsonResponse(http.StatusNotFound, `{"code":5,"message":"not found"}`), nil
				}
			})

			dir := t.TempDir()
			fileKey := standaloneDeleteKey("vpc_route_create", dbaasProject, "vpc_id="+vpcID, routeID)
			receiptPath := filepath.Join(networkDeleteDir(dir), fileKey)
			delArgs := map[string]any{"vpc_id": vpcID, "route_id": routeID, "confirmed": true}

			// Step 1: initial DELETE #1 creates standalone receipt with op1 (done:false).
			rInit := newDeleteRegressionRegistry(t, rt, dir)
			mInit, textInit, errInit := callNamed(t, rInit, "vpc_route_delete", delArgs)
			if errInit || deletes.Load() != 1 || mInit["operation_id"] != op1 {
				t.Fatalf("initial delete: err=%v deletes=%d text=%s", errInit, deletes.Load(), textInit)
			}
			genBeforeRace, ok := readStandaloneDeleteGen(intent.Dir(dir), fileKey)
			if !ok || genBeforeRace == 0 {
				t.Fatalf("expected non-zero deleting-gen after initial delete, got gen=%d ok=%v", genBeforeRace, ok)
			}

			// Step 2: start caller A; wait until A releases the lock and enters readDeleteOperation(op1).
			var (
				resAMap  map[string]any
				resAText string
				resAErr  bool
				doneA    = make(chan struct{})
			)
			rA := newDeleteRegressionRegistry(t, rt, dir)
			go func() {
				defer close(doneA)
				resAMap, resAText, resAErr = callNamed(t, rA, "vpc_route_delete", delArgs)
			}()
			<-callerAInPoll

			// Step 3: while A is blocked in readDeleteOperation(op1), concurrent caller B polls op1
			// (deleteRefused), retires op1, sends DELETE #2, and finishes with tc outcome.
			rB := newDeleteRegressionRegistry(t, rt, dir)
			mB, textB, errB := callNamed(t, rB, "vpc_route_delete", delArgs)
			if errB != tc.wantBIsErr {
				close(releaseCallerA)
				<-doneA
				t.Fatalf("caller B: err=%v (want %v), text=%s", errB, tc.wantBIsErr, textB)
			}
			if !tc.wantBIsErr && mB["operation_id"] != op2 {
				close(releaseCallerA)
				<-doneA
				t.Fatalf("caller B: expected operation_id=%s, got %s", op2, textB)
			}
			if got := deletes.Load(); got != 2 {
				close(releaseCallerA)
				<-doneA
				t.Fatalf("after caller B: expected 2 DELETEs, got %d", got)
			}

			if tc.reconcileBeforeA {
				routeListed.Store(false)
				rRec := newDeleteRegressionRegistry(t, rt, dir)
				if _, textRec, errRec := callNamed(t, rRec, "vpc_routes", map[string]any{"vpc_id": vpcID}); errRec {
					close(releaseCallerA)
					<-doneA
					t.Fatalf("vpc_routes reconcile before A: %s", textRec)
				}
			}

			genAfterB, ok := readStandaloneDeleteGen(intent.Dir(dir), fileKey)
			if !ok || genAfterB <= genBeforeRace {
				close(releaseCallerA)
				<-doneA
				t.Fatalf("expected deleting-gen to advance after caller B: before=%d after=%d ok=%v", genBeforeRace, genAfterB, ok)
			}
			var receiptAfterB []byte
			if tc.wantReceiptSurvive {
				var err error
				receiptAfterB, err = os.ReadFile(receiptPath)
				if err != nil {
					close(releaseCallerA)
					<-doneA
					t.Fatalf("expected caller B receipt on disk before releasing A: %v", err)
				}
				var savedB madeCall
				engB, engErr := rB.newEngine(nil)
				if engErr != nil || json.Unmarshal(receiptAfterB, &savedB) != nil ||
					savedB.DeleteSender != deleteSucceededMarker || savedB.DeleteOperation != op2 || !savedB.deleting(engB) {
					close(releaseCallerA)
					<-doneA
					t.Fatalf("caller B receipt = %s (engErr=%v), want signed deleteSucceededMarker for %s", receiptAfterB, engErr, op2)
				}
			} else if _, err := os.Stat(receiptPath); !errors.Is(err, os.ErrNotExist) {
				close(releaseCallerA)
				<-doneA
				t.Fatalf("expected no receipt on disk before releasing A, stat err=%v", err)
			}

			// Step 4: release caller A; A receives deleteRefused, re-acquires the lock,
			// re-checks deleting-gen/, and MUST stop safely without sending a 3rd DELETE.
			close(releaseCallerA)
			<-doneA

			if got := deletes.Load(); got != 2 {
				t.Fatalf("stale caller A sent a 3rd DELETE: total deletes=%d, want 2", got)
			}
			if !resAErr || resAMap["reason"] != clerrors.CodeConfirmationRequired {
				t.Fatalf("stale caller A: want CONFIRMATION_REQUIRED, got err=%v text=%s", resAErr, resAText)
			}
			genAfterA, ok := readStandaloneDeleteGen(intent.Dir(dir), fileKey)
			if !ok || genAfterA != genAfterB {
				t.Fatalf("stale caller A mutated deleting-gen/: afterB=%d afterA=%d ok=%v", genAfterB, genAfterA, ok)
			}
			if tc.wantReceiptSurvive {
				receiptAfterA, err := os.ReadFile(receiptPath)
				if err != nil || !bytes.Equal(receiptAfterA, receiptAfterB) {
					t.Fatalf("stale caller A altered caller B receipt: err=%v got=%s want=%s", err, receiptAfterA, receiptAfterB)
				}
			} else if _, err := os.Stat(receiptPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("stale caller A recreated receipt file: stat err=%v", err)
			}
		})
	}
}

func TestVpcRouteDelete_StaleCallerDoesNotOverwriteWinnerReceiptOnSucceededPoll(t *testing.T) {
	const (
		vpcID   = "44444444-4444-4444-8444-444444444481"
		routeID = "44444444-4444-4444-8444-444444444482"
		op1     = "44444444-4444-4444-8444-444444444483"
	)

	var (
		routeGets  atomic.Int32
		deletes    atomic.Int32
		op1Polls   atomic.Int32
		aInGET     = make(chan struct{})
		releaseA   = make(chan struct{})
		aInGETOnce sync.Once
	)

	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/vpcs/"+vpcID:
			return jsonResponse(http.StatusOK, map[string]any{"id": vpcID, "name": "v1", "projectId": dbaasProject}), nil
		case r.Method == http.MethodGet && r.URL.Path == "/v1/vpcs/"+vpcID+"/routes/static":
			if routeGets.Add(1) == 1 {
				// Delay caller A's pre-delete GET after it snapshotted deleting-gen == 0.
				aInGETOnce.Do(func() { close(aInGET) })
				<-releaseA
			}
			return jsonResponse(http.StatusOK, map[string]any{
				"routes": []any{map[string]any{"id": routeID, "subnet": "192.0.2.0/24", "status": "ROUTE_STATUS_CREATED", "vpcId": vpcID}},
				"total":  1,
			}), nil
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/vpcs/"+vpcID+"/routes/static/"+routeID:
			deletes.Add(1)
			return jsonResponse(http.StatusOK, map[string]any{"id": op1, "done": false, "resourceId": routeID}), nil
		case r.Method == http.MethodGet && r.URL.Path == "/v1/vpcs/operations/"+op1:
			op1Polls.Add(1)
			return jsonResponse(http.StatusOK, map[string]any{"id": op1, "done": true, "resourceId": routeID}), nil
		default:
			return jsonResponse(http.StatusNotFound, `{"code":5,"message":"not found"}`), nil
		}
	})

	dir := t.TempDir()
	fileKey := standaloneDeleteKey("vpc_route_create", dbaasProject, "vpc_id="+vpcID, routeID)
	receiptPath := filepath.Join(networkDeleteDir(dir), fileKey)
	delArgs := map[string]any{"vpc_id": vpcID, "route_id": routeID, "confirmed": true}

	// Step 1: start caller A when deleting-gen == 0; pause A inside its pre-delete GET.
	var (
		resAMap  map[string]any
		resAText string
		resAErr  bool
		doneA    = make(chan struct{})
	)
	rA := newDeleteRegressionRegistry(t, rt, dir)
	go func() {
		defer close(doneA)
		resAMap, resAText, resAErr = callNamed(t, rA, "vpc_route_delete", delArgs)
	}()
	<-aInGET

	// Step 2: winner B runs from gen == 0, sends DELETE #1 (done:false), and writes receipt at gen == 2.
	rB := newDeleteRegressionRegistry(t, rt, dir)
	mB, textB, errB := callNamed(t, rB, "vpc_route_delete", delArgs)
	if errB || mB["status"] != "deleting" || mB["operation_id"] != op1 || deletes.Load() != 1 {
		close(releaseA)
		<-doneA
		t.Fatalf("winner B: err=%v deletes=%d text=%s", errB, deletes.Load(), textB)
	}
	genAfterB, ok := readStandaloneDeleteGen(intent.Dir(dir), fileKey)
	if !ok || genAfterB != 2 {
		close(releaseA)
		<-doneA
		t.Fatalf("expected deleting-gen == 2 after winner B, got gen=%d ok=%v", genAfterB, ok)
	}
	receiptAfterB, err := os.ReadFile(receiptPath)
	if err != nil {
		close(releaseA)
		<-doneA
		t.Fatalf("read winner B receipt: %v", err)
	}
	var savedB madeCall
	if err := json.Unmarshal(receiptAfterB, &savedB); err != nil || savedB.DeleteOperation != op1 || savedB.DeleteSender != "" {
		close(releaseA)
		<-doneA
		t.Fatalf("unexpected winner B receipt: %s (%v)", receiptAfterB, err)
	}

	// Step 3: resume stale caller A; A loads B's receipt, polls op1 -> done:true,
	// re-acquires the lock, detects curGen (2) != expectedGen (0), and MUST NOT
	// overwrite B's receipt or advance deleting-gen/.
	close(releaseA)
	<-doneA

	if got := op1Polls.Load(); got != 1 {
		t.Fatalf("expected caller A to poll op1 once, got %d", got)
	}
	if got := deletes.Load(); got != 1 {
		t.Fatalf("expected strictly 1 DELETE total, got %d", got)
	}
	if !resAErr || resAMap["reason"] != clerrors.CodeConfirmationRequired {
		t.Fatalf("stale caller A: want CONFIRMATION_REQUIRED, got err=%v text=%s", resAErr, resAText)
	}
	genAfterA, ok := readStandaloneDeleteGen(intent.Dir(dir), fileKey)
	if !ok || genAfterA != 2 {
		t.Fatalf("stale caller A mutated deleting-gen/: afterB=%d afterA=%d ok=%v", genAfterB, genAfterA, ok)
	}
	receiptAfterA, err := os.ReadFile(receiptPath)
	if err != nil || !bytes.Equal(receiptAfterA, receiptAfterB) {
		t.Fatalf("stale caller A mutated winner B receipt: err=%v\ngot:  %s\nwant: %s", err, receiptAfterA, receiptAfterB)
	}
}

func TestVpcRouteDelete_StaleCallerMadeSuccessPollStopsOnAdvancedGenWithoutNewReceipt(t *testing.T) {
	const (
		vpcID    = "44444444-4444-4444-8444-444444444491"
		routeID  = "44444444-4444-4444-8444-444444444492"
		createOp = "44444444-4444-4444-8444-444444444493"
		oldDelOp = "44444444-4444-4444-8444-444444444494"
		newDelOp = "44444444-4444-4444-8444-444444444495"
	)

	cases := []struct {
		name      string
		mutate    func(t *testing.T, r *Registry, eng *engine.Engine, dir string, base madeCall, madeKey string)
		wantErr   bool
		wantNewOp string
	}{
		{
			name:    "unchanged_made_old_op",
			mutate:  nil,
			wantErr: true,
		},
		{
			name: "rewritten_made_same_old_op",
			mutate: func(t *testing.T, r *Registry, eng *engine.Engine, dir string, base madeCall, madeKey string) {
				t.Helper()
				sameOp := base
				sameOp.DeleteStartedAt += int64(time.Second)
				sameOp.DeleteMAC = sameOp.deleteMAC(eng)
				if !r.saveMade(t.Context(), MadeDir(dir), madeKey, sameOp, eng) {
					t.Fatal("failed to rewrite made/ receipt with same DeleteOperation")
				}
			},
			wantErr: true,
		},
		{
			name: "rewritten_made_new_active_op",
			mutate: func(t *testing.T, r *Registry, eng *engine.Engine, dir string, base madeCall, madeKey string) {
				t.Helper()
				fresh := base
				fresh.DeleteOperation = newDelOp
				fresh.DeleteStartedAt += int64(time.Second)
				fresh.DeleteMAC = fresh.deleteMAC(eng)
				if !r.saveMade(t.Context(), MadeDir(dir), madeKey, fresh, eng) {
					t.Fatal("failed to rewrite made/ receipt with new DeleteOperation")
				}
			},
			wantErr:   false,
			wantNewOp: newDelOp,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var (
				deletes     atomic.Int32
				opPolls     atomic.Int32
				inPoll      = make(chan struct{})
				releasePoll = make(chan struct{})
				inPollOnce  sync.Once
			)

			rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/v1/vpcs/"+vpcID:
					return jsonResponse(http.StatusOK, map[string]any{"id": vpcID, "name": "v1", "projectId": dbaasProject}), nil
				case r.Method == http.MethodGet && r.URL.Path == "/v1/vpcs/"+vpcID+"/routes/static":
					return jsonResponse(http.StatusOK, map[string]any{
						"routes": []any{map[string]any{"id": routeID, "subnet": "192.0.2.0/24", "status": "ROUTE_STATUS_CREATED", "vpcId": vpcID}},
						"total":  1,
					}), nil
				case r.Method == http.MethodGet && r.URL.Path == "/v1/vpcs/operations/"+oldDelOp:
					opPolls.Add(1)
					inPollOnce.Do(func() { close(inPoll) })
					<-releasePoll
					return jsonResponse(http.StatusOK, map[string]any{"id": oldDelOp, "done": true, "resourceId": routeID}), nil
				case r.Method == http.MethodDelete && r.URL.Path == "/v1/vpcs/"+vpcID+"/routes/static/"+routeID:
					deletes.Add(1)
					return jsonResponse(http.StatusInternalServerError, `{"message":"unexpected delete"}`), nil
				default:
					return jsonResponse(http.StatusNotFound, `{"code":5,"message":"not found"}`), nil
				}
			})

			dir := t.TempDir()
			r := newDeleteRegressionRegistry(t, rt, dir)
			eng, err := r.newEngine(nil)
			if err != nil {
				t.Fatalf("newEngine: %v", err)
			}
			target := "vpc_id=" + vpcID
			mc := madeCall{
				Tool:            "vpc_route_create",
				Name:            "192.0.2.0/24",
				Target:          target,
				ProjectID:       dbaasProject,
				Key:             eng.Maker(),
				KeyFingerprint:  makerFingerprint(eng),
				ID:              routeID,
				OperationID:     createOp,
				DeleteOperation: oldDelOp,
				DeleteStartedAt: time.Now().UnixNano(),
				Next:            "vpc_operation",
				NextArgs:        map[string]any{"operation_id": createOp},
				StartedAt:       time.Now(),
			}
			mc.OperationMAC = mc.operationMAC(eng)
			mc.DeleteMAC = mc.deleteMAC(eng)
			madeKey := networkMadeKey(mc)
			if !r.saveMade(t.Context(), MadeDir(dir), madeKey, mc, eng) {
				t.Fatal("failed to save seeded made/ receipt")
			}
			madePath := filepath.Join(MadeDir(dir), madeKey)
			fileKey := standaloneDeleteKey("vpc_route_create", dbaasProject, target, routeID)
			deletingPath := filepath.Join(networkDeleteDir(dir), fileKey)

			var (
				resAMap  map[string]any
				resAText string
				resAErr  bool
				doneA    = make(chan struct{})
			)
			go func() {
				defer close(doneA)
				resAMap, resAText, resAErr = callNamed(t, r, "vpc_route_delete", map[string]any{
					"vpc_id":    vpcID,
					"route_id":  routeID,
					"confirmed": true,
				})
			}()
			<-inPoll

			// Simulate a concurrent caller advancing deleting-gen/ without leaving a
			// deleting/ receipt (e.g. write failure after bumping generation).
			lock, err := intent.LockCreate(context.Background(), intent.Dir(dir), standaloneDeleteLockScope(fileKey))
			if err != nil {
				close(releasePoll)
				<-doneA
				t.Fatalf("lock standalone delete scope: %v", err)
			}
			genBumped, ok := bumpStandaloneDeleteGenLocked(intent.Dir(dir), fileKey)
			_ = lock.Close()
			if !ok || genBumped != 1 {
				close(releasePoll)
				<-doneA
				t.Fatalf("expected deleting-gen to advance to 1, got gen=%d ok=%v", genBumped, ok)
			}
			if tc.mutate != nil {
				tc.mutate(t, r, eng, dir, mc, madeKey)
			}
			madeBeforeRelease, err := os.ReadFile(madePath)
			if err != nil {
				close(releasePoll)
				<-doneA
				t.Fatalf("read made/ receipt before release: %v", err)
			}

			close(releasePoll)
			<-doneA

			if got := opPolls.Load(); got != 1 {
				t.Fatalf("expected 1 poll of oldDelOp, got %d", got)
			}
			if got := deletes.Load(); got != 0 {
				t.Fatalf("expected 0 DELETE requests, got %d", got)
			}
			if _, err := os.Stat(deletingPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expected deleting/ receipt to remain absent, stat err=%v", err)
			}
			genAfterA, ok := readStandaloneDeleteGen(intent.Dir(dir), fileKey)
			if !ok || genAfterA != genBumped {
				t.Fatalf("caller A mutated deleting-gen/: before=%d after=%d ok=%v", genBumped, genAfterA, ok)
			}
			madeAfterA, err := os.ReadFile(madePath)
			if err != nil || !bytes.Equal(madeAfterA, madeBeforeRelease) {
				t.Fatalf("caller A mutated made/ receipt: err=%v\ngot:  %s\nwant: %s", err, madeAfterA, madeBeforeRelease)
			}

			if tc.wantErr {
				if !resAErr || resAMap["reason"] != clerrors.CodeConfirmationRequired {
					t.Fatalf("caller A: want CONFIRMATION_REQUIRED (isErr=true), got err=%v text=%s", resAErr, resAText)
				}
				if resAMap["status"] == "deleting" || resAMap["operation_id"] == oldDelOp {
					t.Fatalf("caller A must not report stale deleting/oldDelOp: %s", resAText)
				}
			} else {
				if resAErr || resAMap["status"] != "deleting" || resAMap["operation_id"] != tc.wantNewOp {
					t.Fatalf("caller A: want status=deleting operation_id=%s, got err=%v text=%s", tc.wantNewOp, resAErr, resAText)
				}
			}
		})
	}
}
