// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/stack"
)

// Holds the exact classification contract of createRefused: 408 and 429 are
// NOT definite stack refusals, while other 4xx statuses and local
// USAGE/NOT_FOUND/CONFIG_INVALID reasons are.
func TestCreateRefused_ClassificationTable(t *testing.T) {
	for _, tc := range []struct {
		name string
		res  map[string]any
		err  error
		want bool
	}{
		{"408 request timeout is unknown outcome", nil, &provision.StatusError{Status: http.StatusRequestTimeout}, false},
		{"429 rate limited stays retryable", nil, &provision.StatusError{Status: http.StatusTooManyRequests}, false},
		{"400 bad request is refused", nil, &provision.StatusError{Status: http.StatusBadRequest}, true},
		{"401 unauthorized is refused", nil, &provision.StatusError{Status: http.StatusUnauthorized}, true},
		{"403 forbidden is refused", nil, &provision.StatusError{Status: http.StatusForbidden}, true},
		{"404 not found is refused", nil, &provision.StatusError{Status: http.StatusNotFound}, true},
		{"409 conflict is refused", nil, &provision.StatusError{Status: http.StatusConflict}, true},
		{"422 unprocessable is refused", nil, &provision.StatusError{Status: http.StatusUnprocessableEntity}, true},
		{"500 internal error is unknown", nil, &provision.StatusError{Status: http.StatusInternalServerError}, false},
		{"502 bad gateway is unknown", nil, &provision.StatusError{Status: http.StatusBadGateway}, false},
		{"504 gateway timeout is unknown", nil, &provision.StatusError{Status: http.StatusGatewayTimeout}, false},
		{"plain network error is unknown", nil, errors.New("connection reset"), false},
		{"USAGE reason is refused", map[string]any{"reason": clierrors.CodeUsage}, errors.New("bad arg"), true},
		{"NOT_FOUND reason is refused", map[string]any{"reason": clierrors.CodeNotFound}, errors.New("missing"), true},
		{"CONFIG_INVALID reason is refused", map[string]any{"reason": clierrors.CodeConfigInvalid}, errors.New("bad cfg"), true},
		{"API_ERROR reason with 408 is not refused", map[string]any{"reason": clierrors.CodeAPIError}, &provision.StatusError{Status: http.StatusRequestTimeout}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := createRefused(tc.res, tc.err); got != tc.want {
				t.Errorf("createRefused(%v, %v) = %v, want %v", tc.res, tc.err, got, tc.want)
			}
		})
	}
}

// After a paid POST returns HTTP 408 while the list lags, repeated stack_status
// cranks must NEVER send a second POST — they only read/reconcile until the
// created resource appears.
func TestStackStatus_408AfterSentPOSTNeverResendsWithVisibilityLag(t *testing.T) {
	stackHome(t)
	prevInterval := stackCrankInterval
	stackCrankInterval = time.Millisecond
	t.Cleanup(func() { stackCrankInterval = prevInterval })
	const clusterID = "55555555-2222-4333-8444-555555555501"
	var posts atomic.Int32
	var listCalls atomic.Int32
	var visible atomic.Bool

	r := apiFakeRegistry(t, &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
		w.Header().Set("Content-Type", "application/json")
		host := req.URL.Host
		path := req.URL.Path
		switch {
		case strings.Contains(host, "postgresql") && req.Method == http.MethodGet && strings.HasSuffix(path, "/v1/clusters"):
			listCalls.Add(1)
			if visible.Load() {
				_, _ = w.Write([]byte(`{"clusters":[{"id":"` + clusterID + `","name":"db","status":"READY"}]}`))
			} else {
				_, _ = w.Write([]byte(`{"clusters":[]}`))
			}
			return true
		case strings.Contains(host, "postgresql") && req.Method == http.MethodGet && strings.HasSuffix(path, "/v1/clusters/"+clusterID):
			_, _ = w.Write([]byte(`{"id":"` + clusterID + `","name":"db","status":"READY"}`))
			return true
		case strings.Contains(host, "postgresql") && req.Method == http.MethodGet && strings.HasSuffix(path, "/versions"):
			_, _ = w.Write([]byte(`{"versions":[{"name":"16"}]}`))
			return true
		case strings.Contains(host, "postgresql") && req.Method == http.MethodGet && strings.HasSuffix(path, "/specifications"):
			_, _ = w.Write([]byte(`{"specifications":[{"id":"sp-pg","cpu":2,"memory":4,"deployment_mode":"standard","min_storage_gb":50,"max_hosts":2}]}`))
			return true
		case strings.Contains(host, "postgresql") && req.Method == http.MethodPost && strings.HasSuffix(path, "/v1/clusters"):
			posts.Add(1)
			http.Error(w, `{"message":"request timeout"}`, http.StatusRequestTimeout)
			return true
		}
		return false
	}})

	j := planJob(t, `{"name":"app","postgres":{"name":"db","specification_id":"sp-pg","storage_gb":50}}`)
	got, _ := stackCall(t, r, "stack_apply", map[string]any{"job_id": j.ID, "confirmed": true})
	if got["status"] != "running" {
		t.Fatalf("after 408 with empty list want status=running, got: %v", got)
	}
	if n := posts.Load(); n != 1 {
		t.Fatalf("after stack_apply posts = %d, want 1", n)
	}

	// Multiple polls while list still lags must send ZERO additional POSTs.
	for i := range 3 {
		got, _ = stackCall(t, r, "stack_status", map[string]any{"job_id": j.ID, "wait_seconds": 1})
		if got["status"] != "running" {
			t.Fatalf("poll %d while lagging: want status=running, got: %v", i+1, got)
		}
		if n := posts.Load(); n != 1 {
			t.Fatalf("poll %d resent POST: posts = %d, want 1", i+1, n)
		}
	}

	saved, err := stack.LoadJob(j.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !saved.Steps[0].WriteSent || !saved.Steps[0].UnknownOutcome {
		t.Errorf("step must persist WriteSent and UnknownOutcome: %+v", saved.Steps[0])
	}

	// Visibility catches up: next poll adopts the cluster without a second POST.
	visible.Store(true)
	got, _ = stackCall(t, r, "stack_status", map[string]any{"job_id": j.ID, "wait_seconds": 1})
	if got["status"] != "done" {
		t.Fatalf("after visibility caught up: want status=done, got: %v", got)
	}
	if n := posts.Load(); n != 1 {
		t.Fatalf("total posts = %d, want 1", n)
	}
	outputs, _ := got["outputs"].(map[string]any)
	if outputs["postgres"] != clusterID {
		t.Errorf("outputs.postgres = %v, want %s", outputs["postgres"], clusterID)
	}
	if listCalls.Load() < 3 {
		t.Errorf("expected read polls during lag, got %d list calls", listCalls.Load())
	}
}

// A 408 on a pre-write read (pg_create ListVersions) happens before any POST is
// sent. A concurrent same-named cluster must NOT be adopted into ResourceID and
// must NOT become a stack_destroy target.
func TestStackStatus_408OnPreReadDoesNotAdoptForeignClusterOrTargetDestroy(t *testing.T) {
	stackHome(t)
	var posts atomic.Int32
	var deletes atomic.Int32
	var listCount atomic.Int32

	r := apiFakeRegistry(t, &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
		w.Header().Set("Content-Type", "application/json")
		host := req.URL.Host
		path := req.URL.Path
		switch {
		case strings.Contains(host, "postgresql") && req.Method == http.MethodGet && strings.HasSuffix(path, "/v1/clusters"):
			// First two reads (stack takenByName + planPgCreate initial check) see
			// empty list; after ListVersions fails with 408, another process has
			// created a cluster with the same name.
			if listCount.Add(1) <= 2 {
				_, _ = w.Write([]byte(`{"clusters":[]}`))
			} else {
				_, _ = w.Write([]byte(`{"clusters":[{"id":"foreign-pg-99","name":"db","status":"READY"}]}`))
			}
			return true
		case strings.Contains(host, "postgresql") && req.Method == http.MethodGet && strings.HasSuffix(path, "/versions"):
			http.Error(w, `{"message":"request timeout"}`, http.StatusRequestTimeout)
			return true
		case strings.Contains(host, "postgresql") && req.Method == http.MethodPost && strings.HasSuffix(path, "/v1/clusters"):
			posts.Add(1)
			http.Error(w, `{"message":"unexpected post"}`, http.StatusInternalServerError)
			return true
		case strings.Contains(host, "postgresql") && req.Method == http.MethodDelete:
			deletes.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
			return true
		}
		return false
	}})

	j := planJob(t, `{"name":"app","postgres":{"name":"db","specification_id":"sp-pg","storage_gb":50}}`)
	_, _ = stackCall(t, r, "stack_apply", map[string]any{"job_id": j.ID, "confirmed": true})

	if n := posts.Load(); n != 0 {
		t.Fatalf("pre-read 408 sent %d POSTs, want 0", n)
	}
	saved, err := stack.LoadJob(j.ID)
	if err != nil {
		t.Fatal(err)
	}
	st := saved.Steps[0]
	if st.ResourceID != "" {
		t.Fatalf("pre-read 408 adopted foreign cluster ResourceID=%q, want empty", st.ResourceID)
	}
	if st.MayHaveCreated() {
		t.Fatalf("pre-read 408 must not mark step MayHaveCreated: %+v", st)
	}
	if saved.Outputs["postgres"] != "" {
		t.Fatalf("pre-read 408 set output=%q, want empty", saved.Outputs["postgres"])
	}

	// stack_destroy preview must list 0 resources (foreign cluster is NOT a destroy target).
	previewText, isErr := r.gated("stack_destroy", r.planStackDestroy)(context.Background(), map[string]any{"job_id": j.ID})
	if !isErr {
		t.Fatalf("expected confirmation_required preview, got non-error: %s", previewText)
	}
	preview := decode(t, previewText)
	if res, _ := preview["resources"].([]any); len(res) != 0 {
		t.Fatalf("stack_destroy preview targeted foreign resource: %v", res)
	}

	// Confirmed stack_destroy must send 0 DELETEs.
	_, _ = r.gated("stack_destroy", r.planStackDestroy)(context.Background(), map[string]any{"job_id": j.ID, "confirmed": true})
	if n := deletes.Load(); n != 0 {
		t.Fatalf("stack_destroy sent %d DELETEs for foreign cluster, want 0", n)
	}
}

// When ar_create recovers a registry after HTTP 408 without an operation_id,
// stack advance must check readiness by ResourceID (ar_get) instead of failing
// with "missing operation id", and must finish with 1 POST total.
func TestStackStatus_ARCreateRecoveredWithoutOpIDChecksReadinessByID(t *testing.T) {
	for _, tc := range []struct {
		name     string
		statuses []string
	}{
		{"already ACTIVE", []string{"ACTIVE"}},
		{"CREATING then ACTIVE", []string{"CREATING", "ACTIVE"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stackHome(t)
			prevInterval := stackCrankInterval
			stackCrankInterval = time.Millisecond
			t.Cleanup(func() { stackCrankInterval = prevInterval })
			const registryID = "55555555-2222-4333-8444-555555555502"
			var posts atomic.Int32
			var listCalls atomic.Int32
			var getCalls atomic.Int32

			r := apiFakeRegistry(t, &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
				if !strings.Contains(req.URL.Host, "ar.api.cloud.ru") {
					return false
				}
				w.Header().Set("Content-Type", "application/json")
				switch {
				case req.Method == http.MethodGet && req.URL.Path == "/v1/registries":
					// First two reads (stack takenByName + planArCreate) return empty;
					// post-408 lostCreate read sees the created registry.
					if listCalls.Add(1) <= 2 {
						_, _ = w.Write([]byte(`{"registries":[]}`))
					} else {
						_, _ = w.Write([]byte(`{"registries":[{"id":"` + registryID + `","name":"myreg","status":"ACTIVE"}]}`))
					}
					return true
				case req.Method == http.MethodPost && req.URL.Path == "/v1/registries":
					posts.Add(1)
					http.Error(w, `{"message":"request timeout"}`, http.StatusRequestTimeout)
					return true
				case req.Method == http.MethodGet && req.URL.Path == "/v1/registries/"+registryID:
					idx := int(getCalls.Add(1)) - 1
					if idx >= len(tc.statuses) {
						idx = len(tc.statuses) - 1
					}
					_, _ = fmt.Fprintf(w, `{"id":%q,"name":"myreg","status":%q}`, registryID, tc.statuses[idx])
					return true
				}
				return false
			}})

			j := planJob(t, `{"name":"app","registry":{"name":"myreg"}}`)
			got, _ := stackCall(t, r, "stack_apply", map[string]any{"job_id": j.ID, "confirmed": true})
			for range len(tc.statuses) {
				if got["status"] == "done" || got["status"] == "error" {
					break
				}
				got, _ = stackCall(t, r, "stack_status", map[string]any{"job_id": j.ID, "wait_seconds": 1})
			}
			if got["status"] != "done" {
				t.Fatalf("want status=done (not missing operation id), got: %v", got)
			}
			if n := posts.Load(); n != 1 {
				t.Errorf("POST count = %d, want 1", n)
			}
			outputs, _ := got["outputs"].(map[string]any)
			if outputs["registry"] != registryID {
				t.Errorf("outputs.registry = %v, want %s", outputs["registry"], registryID)
			}
		})
	}
}

// stack_plan JSON decode errors (fractional or overflowing numbers) must return
// localized USAGE naming the field path and expected type without echoing the
// caller's number or raw English decoder text in either EN or RU.
func TestStackPlan_DecodeErrorNoNumberEchoBothLocales(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	r := New(nil)
	for _, lang := range []string{i18n.EN, i18n.RU} {
		t.Run(lang, func(t *testing.T) {
			i18n.SetLang(lang)
			for _, tc := range []struct {
				label string
				val   any
				bad   []string
			}{
				{"fractional brokers", float64(3.75), []string{"3.75", "cannot unmarshal", "Go struct"}},
				{"overflowing brokers", float64(1e30), []string{"1e+30", "1e30", "1000000000", "cannot unmarshal", "Go struct"}},
			} {
				t.Run(tc.label, func(t *testing.T) {
					m, text, isErr := callNamed(t, r, "stack_plan", map[string]any{
						"manifest": map[string]any{
							"name":  "app",
							"kafka": map[string]any{"name": "k", "brokers": tc.val},
						},
					})
					if !isErr {
						t.Fatalf("expected error, got: %s", text)
					}
					if m["reason"] != clierrors.CodeUsage {
						t.Errorf("reason = %v, want USAGE (%s)", m["reason"], text)
					}
					if !strings.Contains(text, "manifest.kafka.brokers") {
						t.Errorf("error must name manifest.kafka.brokers: %s", text)
					}
					for _, bad := range tc.bad {
						if strings.Contains(text, bad) {
							t.Errorf("response leaked %q: %s", bad, text)
						}
					}
					if lang == i18n.RU && !strings.Contains(text, "целым числом") {
						t.Errorf("RU response must use Russian type wording: %s", text)
					}
					if lang == i18n.EN && !strings.Contains(text, "integer") {
						t.Errorf("EN response must use English type wording: %s", text)
					}
				})
			}
		})
	}
}

// Nested choice fields in stack_plan (k8s.flavor, vm.flavor,
// postgres/kafka/redis specification_id) must reject "" and whitespace with
// USAGE before saving a plan, while omitted fields pass validation.
func TestStackPlan_NestedChoiceFieldsValidation(t *testing.T) {
	paths := []struct {
		section  string
		field    string
		fullPath string
		base     map[string]any
	}{
		{"k8s", "flavor", "manifest.k8s.flavor", map[string]any{"name": "k8s-app"}},
		{"postgres", "specification_id", "manifest.postgres.specification_id", map[string]any{"name": "pg-app"}},
		{"kafka", "specification_id", "manifest.kafka.specification_id", map[string]any{"name": "kf-app"}},
		{"redis", "specification_id", "manifest.redis.specification_id", map[string]any{"name": "rd-app"}},
	}

	for _, p := range paths {
		for _, tc := range []struct {
			label   string
			present bool
			val     string
			wantErr bool
		}{
			{"omitted", false, "", false},
			{"empty", true, "", true},
			{"whitespace", true, "   \t ", true},
		} {
			t.Run(p.fullPath+"/"+tc.label, func(t *testing.T) {
				stackHome(t)
				r := apiFakeRegistry(t, &apiFake{})
				sec := map[string]any{}
				for k, v := range p.base {
					sec[k] = v
				}
				if tc.present {
					sec[p.field] = tc.val
				}
				m, text, isErr := callNamed(t, r, "stack_plan", map[string]any{
					"manifest": map[string]any{
						"name":    "app",
						p.section: sec,
					},
				})
				if tc.wantErr {
					if !isErr || m["reason"] != clierrors.CodeUsage {
						t.Fatalf("want USAGE refusal for %s=%q, got isErr=%v: %s", p.fullPath, tc.val, isErr, text)
					}
					if !strings.Contains(text, p.fullPath) {
						t.Errorf("refusal must name %s: %s", p.fullPath, text)
					}
					if m["job_id"] != nil {
						t.Errorf("refused manifest must not save a job: %s", text)
					}
				} else {
					if isErr {
						t.Fatalf("omitted %s should plan cleanly, got error: %s", p.fullPath, text)
					}
					if m["status"] != "planned" || m["job_id"] == nil {
						t.Errorf("omitted %s want planned job, got: %s", p.fullPath, text)
					}
				}
			})
		}
	}
}
