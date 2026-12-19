// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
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
			_, _ = w.Write([]byte(`{"specifications":[{"id":"11111111-1111-1111-1111-111111111111","cpu":2,"memory":4,"deployment_mode":"standard","min_storage_gb":50,"max_hosts":2}]}`))
			return true
		case strings.Contains(host, "postgresql") && req.Method == http.MethodPost && strings.HasSuffix(path, "/v1/clusters"):
			posts.Add(1)
			http.Error(w, `{"message":"request timeout"}`, http.StatusRequestTimeout)
			return true
		}
		return false
	}})

	j := planJob(t, `{"name":"app","postgres":{"name":"db","specification_id":"11111111-1111-1111-1111-111111111111","storage_gb":50}}`)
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

	j := planJob(t, `{"name":"app","postgres":{"name":"db","specification_id":"11111111-1111-1111-1111-111111111111","storage_gb":50}}`)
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

// After HTTP 408 on pg_create, if the list contains two live clusters with
// the same name, neither lostCreate nor stack recovery may assign either ID,
// and a subsequent confirmed stack_destroy must send 0 DELETEs.
func TestStackPGCreate408_AmbiguousDuplicateNamesAssignNoIDAndDeleteNothing(t *testing.T) {
	stackHome(t)
	var posts, deletes, listCalls atomic.Int32
	const foreignA = "55555555-1111-4333-8444-5555555555a1"
	const foreignB = "55555555-1111-4333-8444-5555555555a2"

	r := apiFakeRegistry(t, &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
		if !strings.Contains(req.URL.Host, "postgresql") {
			return false
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/v1/clusters"):
			// First two reads (stack takenByName + planPgCreate) see empty list;
			// after POST 408 two clusters with the same name appear.
			if listCalls.Add(1) <= 2 {
				_, _ = w.Write([]byte(`{"clusters":[]}`))
			} else {
				_, _ = w.Write([]byte(`{"clusters":[{"id":"` + foreignA + `","name":"db","status":"READY"},{"id":"` + foreignB + `","name":"db","status":"READY"}]}`))
			}
			return true
		case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/versions"):
			_, _ = w.Write([]byte(`{"versions":[{"name":"16"}]}`))
			return true
		case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/specifications"):
			_, _ = w.Write([]byte(`{"specifications":[{"id":"11111111-1111-1111-1111-111111111111","cpu":2,"memory":4,"deployment_mode":"standard","min_storage_gb":50,"max_hosts":2}]}`))
			return true
		case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/v1/clusters"):
			posts.Add(1)
			http.Error(w, `{"message":"request timeout"}`, http.StatusRequestTimeout)
			return true
		case req.Method == http.MethodDelete:
			deletes.Add(1)
			_, _ = w.Write([]byte(`{}`))
			return true
		}
		return false
	}})

	j := planJob(t, `{"name":"app","postgres":{"name":"db","specification_id":"11111111-1111-1111-1111-111111111111","storage_gb":50}}`)
	got, _ := stackCall(t, r, "stack_apply", map[string]any{"job_id": j.ID, "confirmed": true})
	if got["status"] == "done" {
		t.Fatalf("ambiguous 408 must not complete as done: %v", got)
	}
	if n := posts.Load(); n != 1 {
		t.Fatalf("POST count = %d, want 1", n)
	}
	saved, err := stack.LoadJob(j.ID)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Steps[0].ResourceID != "" || saved.Outputs["postgres"] != "" {
		t.Fatalf("ambiguous 408 assigned an ID: ResourceID=%q output=%q", saved.Steps[0].ResourceID, saved.Outputs["postgres"])
	}
	if !saved.Steps[0].UnknownOutcome {
		t.Fatalf("ambiguous 408 must keep UnknownOutcome=true: %+v", saved.Steps[0])
	}

	// Confirmed stack_destroy must send 0 DELETEs and must not falsely report destroyed.
	destroyText, isErr := r.gated("stack_destroy", r.planStackDestroy)(context.Background(), map[string]any{"job_id": j.ID, "confirmed": true})
	destroyRes := decode(t, destroyText)
	if n := deletes.Load(); n != 0 {
		t.Fatalf("stack_destroy sent %d DELETEs on ambiguous 408, want 0", n)
	}
	if !isErr || destroyRes["status"] == "destroyed" {
		t.Fatalf("ambiguous unresolved destroy must not mark destroyed: isErr=%v res=%v", isErr, destroyRes)
	}
}

// After definite refusals (403 Forbidden and 429 Too Many Requests), a
// subsequently appearing foreign cluster with the same name must NOT be adopted
// or deleted by stack_destroy.
func TestStackPGCreate403And429_ForeignClusterNeverAdoptedOrDeleted(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
	}{
		{"403 forbidden", http.StatusForbidden},
		{"429 rate limited", http.StatusTooManyRequests},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stackHome(t)
			var posts, deletes atomic.Int32
			var foreignVisible atomic.Bool
			const foreignID = "55555555-3333-4333-8444-5555555555f9"

			r := apiFakeRegistry(t, &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
				if !strings.Contains(req.URL.Host, "postgresql") {
					return false
				}
				w.Header().Set("Content-Type", "application/json")
				switch {
				case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/v1/clusters"):
					if foreignVisible.Load() {
						_, _ = w.Write([]byte(`{"clusters":[{"id":"` + foreignID + `","name":"db","status":"READY"}]}`))
					} else {
						_, _ = w.Write([]byte(`{"clusters":[]}`))
					}
					return true
				case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/versions"):
					_, _ = w.Write([]byte(`{"versions":[{"name":"16"}]}`))
					return true
				case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/specifications"):
					_, _ = w.Write([]byte(`{"specifications":[{"id":"11111111-1111-1111-1111-111111111111","cpu":2,"memory":4,"deployment_mode":"standard","min_storage_gb":50,"max_hosts":2}]}`))
					return true
				case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/v1/clusters"):
					posts.Add(1)
					http.Error(w, `{"message":"refused"}`, tc.status)
					return true
				case req.Method == http.MethodDelete:
					deletes.Add(1)
					_, _ = w.Write([]byte(`{}`))
					return true
				}
				return false
			}})

			j := planJob(t, `{"name":"app","postgres":{"name":"db","specification_id":"11111111-1111-1111-1111-111111111111","storage_gb":50}}`)
			_, _ = stackCall(t, r, "stack_apply", map[string]any{"job_id": j.ID, "confirmed": true})
			if posts.Load() == 0 {
				t.Fatalf("expected at least 1 POST for %s", tc.name)
			}

			saved, err := stack.LoadJob(j.ID)
			if err != nil {
				t.Fatal(err)
			}
			st := saved.Steps[0]
			if st.ResourceID != "" || saved.Outputs["postgres"] != "" {
				t.Fatalf("%s assigned ResourceID=%q output=%q", tc.name, st.ResourceID, saved.Outputs["postgres"])
			}
			if st.MayHaveCreated() {
				t.Fatalf("%s must keep MayHaveCreated()=false: %+v", tc.name, st)
			}

			// A foreign cluster with the same name appears after the refusal.
			foreignVisible.Store(true)

			previewText, isErr := r.gated("stack_destroy", r.planStackDestroy)(context.Background(), map[string]any{"job_id": j.ID})
			if !isErr {
				t.Fatalf("%s: expected confirmation_required preview, got: %s", tc.name, previewText)
			}
			preview := decode(t, previewText)
			if res, _ := preview["resources"].([]any); len(res) != 0 {
				t.Fatalf("%s: stack_destroy preview targeted foreign cluster: %v", tc.name, res)
			}

			destroyText, destroyErr := r.gated("stack_destroy", r.planStackDestroy)(context.Background(), map[string]any{"job_id": j.ID, "confirmed": true})
			if destroyErr {
				t.Fatalf("%s: confirmed stack_destroy failed unexpectedly: %s", tc.name, destroyText)
			}
			if n := deletes.Load(); n != 0 {
				t.Fatalf("%s: stack_destroy sent %d DELETEs for foreign cluster, want 0", tc.name, n)
			}
		})
	}
}

// After HTTP 408 with visibility lag, repeated stack_apply previews
// separate UnknownOutcome into will_reconcile (excluded from will_create and
// steps_cost), send 0 second POSTs, stack_destroy refuses to mark the job
// destroyed while unresolved, and once the own unique resource appears
// stack_destroy deletes it with a confirmed DELETE.
func TestStackPGCreate408_VisibilityLagPreviewAndDelayedDestroy(t *testing.T) {
	stackHome(t)
	var posts, deletes atomic.Int32
	var visible atomic.Bool
	var deletedID string
	const ownID = "55555555-4444-4333-8444-5555555555d1"

	r := apiFakeRegistry(t, &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
		if !strings.Contains(req.URL.Host, "postgresql") {
			return false
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/v1/clusters"):
			if visible.Load() {
				_, _ = w.Write([]byte(`{"clusters":[{"id":"` + ownID + `","name":"db","status":"READY"}]}`))
			} else {
				_, _ = w.Write([]byte(`{"clusters":[]}`))
			}
			return true
		case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/v1/clusters/"+ownID):
			if visible.Load() {
				_, _ = w.Write([]byte(`{"id":"` + ownID + `","name":"db","status":"READY"}`))
			} else {
				http.Error(w, `{"message":"not found"}`, http.StatusNotFound)
			}
			return true
		case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/versions"):
			_, _ = w.Write([]byte(`{"versions":[{"name":"16"}]}`))
			return true
		case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/specifications"):
			_, _ = w.Write([]byte(`{"specifications":[{"id":"11111111-1111-1111-1111-111111111111","cpu":2,"memory":4,"deployment_mode":"standard","min_storage_gb":50,"max_hosts":2}]}`))
			return true
		case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/v1/clusters"):
			posts.Add(1)
			http.Error(w, `{"message":"request timeout"}`, http.StatusRequestTimeout)
			return true
		case req.Method == http.MethodDelete && strings.HasSuffix(req.URL.Path, "/v1/clusters/"+ownID):
			deletes.Add(1)
			deletedID = ownID
			visible.Store(false)
			_, _ = w.Write([]byte(`{"id":"op-del-1","done":true}`))
			return true
		}
		return false
	}})

	j := planJob(t, `{"name":"app","postgres":{"name":"db","specification_id":"11111111-1111-1111-1111-111111111111","storage_gb":50}}`)
	got, _ := stackCall(t, r, "stack_apply", map[string]any{"job_id": j.ID, "confirmed": true})
	if got["status"] != "running" || posts.Load() != 1 {
		t.Fatalf("after 408 want status=running posts=1, got status=%v posts=%d", got["status"], posts.Load())
	}

	// Re-preview of stack_apply must list the step in will_reconcile, NOT will_create,
	// and must not include it in steps_cost.
	previewText, _ := r.handlers["stack_apply"](context.Background(), map[string]any{"job_id": j.ID})
	if rows := continuationRows(t, previewText, "will_create"); len(rows) != 0 {
		t.Errorf("unknown-outcome step must not appear in will_create: %v", rows)
	}
	reconcileRows := continuationRows(t, previewText, "will_reconcile")
	if len(reconcileRows) != 1 || reconcileRows[0]["step"] != "postgres" {
		t.Errorf("unknown-outcome step must appear in will_reconcile, got %v\npreview: %s", reconcileRows, previewText)
	}
	if strings.Contains(previewText, `"component": "postgres"`) {
		t.Errorf("unknown-outcome step must be excluded from steps_cost:\n%s", previewText)
	}

	// Second confirmed stack_apply while lagging sends 0 additional POSTs.
	_, _ = stackCall(t, r, "stack_apply", map[string]any{"job_id": j.ID, "confirmed": true})
	if n := posts.Load(); n != 1 {
		t.Fatalf("re-apply sent extra POST: posts=%d, want 1", n)
	}

	// Confirmed stack_destroy while list is still empty MUST NOT return status=destroyed.
	destroyText, isErr := r.gated("stack_destroy", r.planStackDestroy)(context.Background(), map[string]any{"job_id": j.ID, "confirmed": true})
	destroyRes := decode(t, destroyText)
	if !isErr || destroyRes["status"] == "destroyed" {
		t.Fatalf("stack_destroy prematurely marked destroyed while UnknownOutcome unresolved: isErr=%v res=%v", isErr, destroyRes)
	}
	if deletes.Load() != 0 {
		t.Fatalf("expected 0 DELETEs while list is empty, got %d", deletes.Load())
	}
	saved, err := stack.LoadJob(j.ID)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Destroyed() || !saved.Steps[0].UnknownOutcome {
		t.Fatalf("unresolved job must remain non-destroyed with UnknownOutcome=true: status=%q step=%+v", saved.Status, saved.Steps[0])
	}

	// Own cluster becomes visible: next stack_destroy finds it and deletes it cleanly.
	visible.Store(true)
	destroyText, isErr = r.gated("stack_destroy", r.planStackDestroy)(context.Background(), map[string]any{"job_id": j.ID, "confirmed": true})
	destroyRes = decode(t, destroyText)
	if isErr {
		t.Fatalf("stack_destroy after resource appeared failed: %s", destroyText)
	}
	if deletes.Load() != 1 || deletedID != ownID {
		t.Fatalf("expected 1 DELETE targeting %s, got count=%d id=%q", ownID, deletes.Load(), deletedID)
	}
	if posts.Load() != 1 {
		t.Fatalf("total POSTs = %d, want 1", posts.Load())
	}
	if destroyRes["status"] != "destroyed" && destroyRes["status"] != "deleting" {
		t.Fatalf("expected confirmed teardown status destroyed/deleting, got: %v", destroyRes)
	}
}

// All recovered Artifact Registry steps (both immediate recovery and after
// visibility lag via finalizeStep) must verify readiness via ar_get by ID, send
// 1 POST total, and require strictly ACTIVE: CREATING waits, FAILED and DELETING
// fail, unknown/empty status never reports done, and ACTIVE finishes as done.
func TestStackARCreate408_StrictActiveReadinessViaGetByID(t *testing.T) {
	for _, tc := range []struct {
		name        string
		lagList     bool     // true: list is empty on first 3 reads, appears on poll 4 (exercises finalizeStep)
		listStatus  string   // status reported by ar_list once visible
		getStatuses []string // statuses returned by ar_get on successive calls
		wantStatus  string   // "done", "error", or "running"
		wantOutput  bool
	}{
		{"lagged list CREATING then ACTIVE", true, "CREATING", []string{"CREATING", "ACTIVE"}, "done", true},
		{"lagged list ACTIVE verifies via GET", true, "ACTIVE", []string{"ACTIVE"}, "done", true},
		{"immediate recovery DELETING fails", false, "ACTIVE", []string{"DELETING"}, "error", false},
		{"lagged recovery DELETING fails", true, "DELETING", []string{"DELETING"}, "error", false},
		{"immediate recovery FAILED fails", false, "CREATING", []string{"FAILED"}, "error", false},
		{"unknown status never reports done", false, "ACTIVE", []string{"QUARANTINED"}, "running", false},
		{"empty status never reports done", false, "ACTIVE", []string{""}, "running", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stackHome(t)
			prevInterval := stackCrankInterval
			stackCrankInterval = time.Millisecond
			t.Cleanup(func() { stackCrankInterval = prevInterval })
			const registryID = "55555555-5555-4333-8444-5555555555e1"
			var posts, listCalls, getCalls atomic.Int32

			r := apiFakeRegistry(t, &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
				if !strings.Contains(req.URL.Host, "ar.api.cloud.ru") {
					return false
				}
				w.Header().Set("Content-Type", "application/json")
				switch {
				case req.Method == http.MethodGet && req.URL.Path == "/v1/registries":
					n := listCalls.Add(1)
					// Calls 1-2: takenByName + planArCreate.
					// If lagList: calls 3-4 (lostCreate + immediate findStepResource) stay empty;
					// call 5 (next stack_status crank) returns the registry.
					threshold := int32(2)
					if tc.lagList {
						threshold = 4
					}
					if n <= threshold {
						_, _ = w.Write([]byte(`{"registries":[]}`))
					} else {
						_, _ = fmt.Fprintf(w, `{"registries":[{"id":%q,"name":"myreg","status":%q}]}`, registryID, tc.listStatus)
					}
					return true
				case req.Method == http.MethodPost && req.URL.Path == "/v1/registries":
					posts.Add(1)
					http.Error(w, `{"message":"request timeout"}`, http.StatusRequestTimeout)
					return true
				case req.Method == http.MethodGet && req.URL.Path == "/v1/registries/"+registryID:
					idx := int(getCalls.Add(1)) - 1
					if idx >= len(tc.getStatuses) {
						idx = len(tc.getStatuses) - 1
					}
					_, _ = fmt.Fprintf(w, `{"id":%q,"name":"myreg","status":%q}`, registryID, tc.getStatuses[idx])
					return true
				}
				return false
			}})

			j := planJob(t, `{"name":"app","registry":{"name":"myreg"}}`)
			got, _ := stackCall(t, r, "stack_apply", map[string]any{"job_id": j.ID, "confirmed": true})
			for range 2 {
				if got["status"] == "done" || got["status"] == "error" {
					break
				}
				got, _ = stackCall(t, r, "stack_status", map[string]any{"job_id": j.ID, "wait_seconds": 1})
			}
			if got["status"] != tc.wantStatus {
				t.Fatalf("status = %v, want %q (full=%v)", got["status"], tc.wantStatus, got)
			}
			if n := posts.Load(); n != 1 {
				t.Errorf("POST count = %d, want 1", n)
			}
			if n := getCalls.Load(); n < 1 {
				t.Errorf("ar_get by ID count = %d, want >= 1", n)
			}
			outputs, _ := got["outputs"].(map[string]any)
			if tc.wantOutput {
				if outputs["registry"] != registryID {
					t.Errorf("outputs.registry = %v, want %s", outputs["registry"], registryID)
				}
			} else if outputs["registry"] != nil {
				t.Errorf("outputs.registry = %v, want nil when not ACTIVE", outputs["registry"])
			}
		})
	}
}

// Once reconciliation observes two live same-named candidates
// after 408, AmbiguousOutcome is persisted in the stack job so later list
// shrinkage (2 -> 1, 2 -> 0 -> 1, or across a process restart) never
// auto-assigns an ID or sends an automatic DELETE. A reliably identified own
// resource (known ResourceID) still deletes normally.
func TestStackPGCreate408_PersistentAmbiguityBlocksAutoAssignAndDelete(t *testing.T) {
	const foreignA = "55555555-1111-4333-8444-5555555555b1"
	const foreignB = "55555555-1111-4333-8444-5555555555b2"
	const ownID = "55555555-1111-4333-8444-5555555555b3"

	makeServer := func(mode *atomic.Int32, posts, deletes *atomic.Int32, deletedID *atomic.Value) *apiFake {
		return &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
			if !strings.Contains(req.URL.Host, "postgresql") {
				return false
			}
			w.Header().Set("Content-Type", "application/json")
			switch {
			case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/v1/clusters"):
				switch mode.Load() {
				case 0: // pre-write empty
					_, _ = w.Write([]byte(`{"clusters":[]}`))
				case 1: // two live candidates
					_, _ = w.Write([]byte(`{"clusters":[{"id":"` + foreignA + `","name":"db","status":"READY"},{"id":"` + foreignB + `","name":"db","status":"READY"}]}`))
				case 2: // only one candidate remains
					_, _ = w.Write([]byte(`{"clusters":[{"id":"` + foreignB + `","name":"db","status":"READY"}]}`))
				case 3: // own cluster present alongside foreignB
					_, _ = w.Write([]byte(`{"clusters":[{"id":"` + ownID + `","name":"db","status":"READY"},{"id":"` + foreignB + `","name":"db","status":"READY"}]}`))
				}
				return true
			case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/v1/clusters/"+ownID):
				_, _ = w.Write([]byte(`{"id":"` + ownID + `","name":"db","status":"READY"}`))
				return true
			case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/versions"):
				_, _ = w.Write([]byte(`{"versions":[{"name":"16"}]}`))
				return true
			case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/specifications"):
				_, _ = w.Write([]byte(`{"specifications":[{"id":"11111111-1111-1111-1111-111111111111","cpu":2,"memory":4,"deployment_mode":"standard","min_storage_gb":50,"max_hosts":2}]}`))
				return true
			case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/v1/clusters"):
				posts.Add(1)
				if mode.Load() == 0 {
					mode.Store(1) // two candidates appear after POST
				}
				http.Error(w, `{"message":"request timeout"}`, http.StatusRequestTimeout)
				return true
			case req.Method == http.MethodDelete:
				deletes.Add(1)
				if deletedID != nil {
					deletedID.Store(req.URL.Path)
				}
				_, _ = w.Write([]byte(`{"id":"op-del-1","done":true}`))
				return true
			}
			return false
		}}
	}

	t.Run("two candidates then one candidate sends 0 automatic DELETEs", func(t *testing.T) {
		stackHome(t)
		prevInterval := stackCrankInterval
		stackCrankInterval = time.Millisecond
		t.Cleanup(func() { stackCrankInterval = prevInterval })
		var mode, posts, deletes atomic.Int32
		f := makeServer(&mode, &posts, &deletes, nil)
		r := apiFakeRegistry(t, f)

		j := planJob(t, `{"name":"app","postgres":{"name":"db","specification_id":"11111111-1111-1111-1111-111111111111","storage_gb":50}}`)
		got, _ := stackCall(t, r, "stack_apply", map[string]any{"job_id": j.ID, "confirmed": true})
		if got["status"] == "done" {
			t.Fatalf("ambiguous 408 must not finish done: %v", got)
		}
		saved, err := stack.LoadJob(j.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !saved.Steps[0].AmbiguousOutcome || !saved.Steps[0].UnknownOutcome || saved.Steps[0].ResourceID != "" {
			t.Fatalf("expected persisted AmbiguousOutcome=true UnknownOutcome=true ResourceID=\"\", got %+v", saved.Steps[0])
		}

		// One of the two candidates disappears, leaving only foreignB.
		mode.Store(2)

		// Polling must NOT adopt foreignB and must NOT send another POST.
		stRes, _ := stackCall(t, r, "stack_status", map[string]any{"job_id": j.ID, "wait_seconds": 1})
		if stRes["status"] == "done" {
			t.Fatalf("stack_status must not adopt remaining candidate after ambiguity: %v", stRes)
		}
		if posts.Load() != 1 {
			t.Fatalf("POST count = %d, want 1", posts.Load())
		}

		// Confirmed stack_destroy must send 0 DELETEs and stay unresolved.
		destroyText, isErr := r.gated("stack_destroy", r.planStackDestroy)(context.Background(), map[string]any{"job_id": j.ID, "confirmed": true})
		destroyRes := decode(t, destroyText)
		if deletes.Load() != 0 {
			t.Fatalf("stack_destroy sent %d DELETEs after 2->1 candidates, want 0", deletes.Load())
		}
		if !isErr || destroyRes["status"] == "destroyed" {
			t.Fatalf("ambiguous destroy must stay unresolved: isErr=%v res=%v", isErr, destroyRes)
		}
		persisted, err := stack.LoadJob(j.ID)
		if err != nil {
			t.Fatal(err)
		}
		if persisted.Destroyed() || !persisted.Steps[0].AmbiguousOutcome || persisted.Steps[0].ResourceID != "" {
			t.Fatalf("persisted state lost ambiguity or assigned ID: status=%q step=%+v", persisted.Status, persisted.Steps[0])
		}
	})

	t.Run("two candidates then empty list then one candidate sends 0 automatic DELETEs", func(t *testing.T) {
		stackHome(t)
		prevInterval := stackCrankInterval
		stackCrankInterval = time.Millisecond
		t.Cleanup(func() { stackCrankInterval = prevInterval })
		var mode, posts, deletes atomic.Int32
		f := makeServer(&mode, &posts, &deletes, nil)
		r := apiFakeRegistry(t, f)

		j := planJob(t, `{"name":"app","postgres":{"name":"db","specification_id":"11111111-1111-1111-1111-111111111111","storage_gb":50}}`)
		_, _ = stackCall(t, r, "stack_apply", map[string]any{"job_id": j.ID, "confirmed": true})

		// List becomes empty on intermediate poll.
		mode.Store(0)
		_, _ = stackCall(t, r, "stack_status", map[string]any{"job_id": j.ID, "wait_seconds": 1})

		// Later a single candidate appears.
		mode.Store(2)
		_, _ = stackCall(t, r, "stack_status", map[string]any{"job_id": j.ID, "wait_seconds": 1})
		destroyText, isErr := r.gated("stack_destroy", r.planStackDestroy)(context.Background(), map[string]any{"job_id": j.ID, "confirmed": true})
		destroyRes := decode(t, destroyText)
		if deletes.Load() != 0 {
			t.Fatalf("stack_destroy sent %d DELETEs after 2->0->1 candidates, want 0", deletes.Load())
		}
		if posts.Load() != 1 {
			t.Fatalf("POST count = %d, want 1", posts.Load())
		}
		if !isErr || destroyRes["status"] == "destroyed" {
			t.Fatalf("ambiguous 2->0->1 destroy must stay unresolved: isErr=%v res=%v", isErr, destroyRes)
		}
	})

	t.Run("process restart preserves persisted ambiguity", func(t *testing.T) {
		stackHome(t)
		prevInterval := stackCrankInterval
		stackCrankInterval = time.Millisecond
		t.Cleanup(func() { stackCrankInterval = prevInterval })
		var mode, posts, deletes atomic.Int32
		f := makeServer(&mode, &posts, &deletes, nil)
		r1 := apiFakeRegistry(t, f)

		j := planJob(t, `{"name":"app","postgres":{"name":"db","specification_id":"11111111-1111-1111-1111-111111111111","storage_gb":50}}`)
		_, _ = stackCall(t, r1, "stack_apply", map[string]any{"job_id": j.ID, "confirmed": true})

		// Restart with a fresh Registry while only one candidate remains.
		mode.Store(2)
		r2 := apiFakeRegistry(t, f)
		reloaded, err := stack.LoadJob(j.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !reloaded.Steps[0].AmbiguousOutcome {
			t.Fatalf("AmbiguousOutcome did not persist across restart: %+v", reloaded.Steps[0])
		}
		destroyText, isErr := r2.gated("stack_destroy", r2.planStackDestroy)(context.Background(), map[string]any{"job_id": j.ID, "confirmed": true})
		destroyRes := decode(t, destroyText)
		if deletes.Load() != 0 {
			t.Fatalf("after restart stack_destroy sent %d DELETEs, want 0", deletes.Load())
		}
		if !isErr || destroyRes["status"] == "destroyed" {
			t.Fatalf("after restart ambiguous destroy must stay unresolved: isErr=%v res=%v", isErr, destroyRes)
		}
	})

	t.Run("reliably identified own resource deletes normally", func(t *testing.T) {
		stackHome(t)
		var mode, posts, deletes atomic.Int32
		var deletedPath atomic.Value
		mode.Store(3)
		f := makeServer(&mode, &posts, &deletes, &deletedPath)
		r := apiFakeRegistry(t, f)

		j := planJob(t, `{"name":"app","postgres":{"name":"db","specification_id":"11111111-1111-1111-1111-111111111111","storage_gb":50}}`)
		j.Status = "running"
		j.Steps[0].Status = "waiting"
		j.Steps[0].ResourceID = ownID
		j.Steps[0].WriteSent = true
		if err := j.Save(); err != nil {
			t.Fatal(err)
		}

		destroyText, isErr := r.gated("stack_destroy", r.planStackDestroy)(context.Background(), map[string]any{"job_id": j.ID, "confirmed": true})
		destroyRes := decode(t, destroyText)
		if isErr {
			t.Fatalf("reliably identified resource destroy failed: %s", destroyText)
		}
		if deletes.Load() != 1 {
			t.Fatalf("DELETE count = %d, want 1", deletes.Load())
		}
		if gotPath, _ := deletedPath.Load().(string); !strings.HasSuffix(gotPath, "/v1/clusters/"+ownID) {
			t.Fatalf("DELETE targeted %q, want own cluster %s", gotPath, ownID)
		}
		if destroyRes["status"] != "destroyed" && destroyRes["status"] != "deleting" {
			t.Fatalf("expected destroyed/deleting status, got: %v", destroyRes)
		}
	})
}

// Network create steps (snat_create, vpc_create,
// dns_record_create) must not be prematurely marked destroyed by stack_destroy
// after 408 with an empty list / open intent; the unresolved state must
// survive process restart, repeated reconciliation must send 0 duplicate POSTs,
// SNAT zone/project ownership limits remain enforced, and confirmed cleanup of
// an own resource completes the job.
func TestStackNetworkCreate408_UnresolvedIntentBlocksPrematureDestroy(t *testing.T) {
	const azID = "11111111-1111-4111-8111-111111111111"
	const ownSNATID = "22222222-2222-4222-8222-222222222201"
	const ownVPCID = "33333333-3333-4333-8333-333333333301"
	const ownDNSID = "44444444-4444-4444-8444-444444444401"

	t.Run("snat_create 408 empty list keeps unresolved across destroy and restart", func(t *testing.T) {
		stackHome(t)
		stateDir := t.TempDir()
		var posts, deletes atomic.Int32
		var foreignVisible atomic.Bool

		f := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case req.Method == http.MethodGet && req.URL.Path == "/api/v1/availability-zones":
				_, _ = w.Write([]byte(`{"items":[{"id":"` + azID + `","name":"ru.AZ-1","enabled":true}],"total":1}`))
				return true
			case req.Method == http.MethodGet && req.URL.Path == "/api/v1/nat-gateways":
				if foreignVisible.Load() {
					_, _ = w.Write([]byte(`{"items":[{"id":"` + ownSNATID + `","name":"gw","nat_type":"public_snat","state":"created","availability_zone_id":"` + azID + `"}],"total":1}`))
				} else {
					_, _ = w.Write([]byte(`{"items":[],"total":0}`))
				}
				return true
			case req.Method == http.MethodPost && req.URL.Path == "/api/v1/nat-gateways":
				posts.Add(1)
				http.Error(w, `{"message":"request timeout"}`, http.StatusRequestTimeout)
				return true
			case req.Method == http.MethodDelete && strings.HasPrefix(req.URL.Path, "/api/v1/nat-gateways/"):
				deletes.Add(1)
				w.WriteHeader(http.StatusNoContent)
				return true
			}
			return false
		}}
		r := apiFakeRegistry(t, f)
		r.SetStateDir(stateDir)

		j := planJob(t, `{"name":"net","snat":{"name":"gw","zone":"ru.AZ-1"}}`)
		got, _ := stackCall(t, r, "stack_apply", map[string]any{"job_id": j.ID, "confirmed": true})
		if got["status"] == "done" {
			t.Fatalf("snat 408 must not complete done: %v", got)
		}
		if posts.Load() != 1 {
			t.Fatalf("POST count = %d, want 1", posts.Load())
		}
		saved, err := stack.LoadJob(j.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !saved.Steps[0].WriteSent || !saved.Steps[0].UnknownOutcome || saved.Steps[0].Attempts != 1 {
			t.Fatalf("snat 408 must persist WriteSent=true UnknownOutcome=true Attempts=1, got %+v", saved.Steps[0])
		}
		if pending := intent.Pending(intent.Dir(stateDir)); len(pending) != 1 {
			t.Fatalf("expected 1 open SNAT intent, got %d", len(pending))
		}

		// Preview lists snat in will_reconcile, not will_create.
		previewText, _ := r.handlers["stack_apply"](context.Background(), map[string]any{"job_id": j.ID})
		if rows := continuationRows(t, previewText, "will_create"); len(rows) != 0 {
			t.Errorf("unknown-outcome SNAT must not appear in will_create: %v", rows)
		}
		if rows := continuationRows(t, previewText, "will_reconcile"); len(rows) != 1 || rows[0]["step"] != "snat" {
			t.Errorf("unknown-outcome SNAT must appear in will_reconcile, got %v", rows)
		}

		// stack_destroy MUST NOT return destroyed while outcome is unknown / intent open.
		destroyText, isErr := r.gated("stack_destroy", r.planStackDestroy)(context.Background(), map[string]any{"job_id": j.ID, "confirmed": true})
		destroyRes := decode(t, destroyText)
		if !isErr || destroyRes["status"] == "destroyed" {
			t.Fatalf("snat 408 destroy prematurely returned destroyed: isErr=%v res=%v", isErr, destroyRes)
		}
		if deletes.Load() != 0 {
			t.Fatalf("DELETE count = %d, want 0", deletes.Load())
		}
		persisted, err := stack.LoadJob(j.ID)
		if err != nil {
			t.Fatal(err)
		}
		if persisted.Destroyed() || persisted.Status == stack.StatusDestroyed {
			t.Fatalf("persisted job must not be destroyed: status=%q", persisted.Status)
		}

		// Simulate process restart with the same stateDir: unresolved state persists,
		// repeated reconciliation sends 0 duplicate POSTs, and SNAT ownership limits
		// prevent auto-deleting a same-named gateway without ResourceID.
		r2 := apiFakeRegistry(t, f)
		r2.SetStateDir(stateDir)
		foreignVisible.Store(true)
		destroyText2, isErr2 := r2.gated("stack_destroy", r2.planStackDestroy)(context.Background(), map[string]any{"job_id": j.ID, "confirmed": true})
		destroyRes2 := decode(t, destroyText2)
		if !isErr2 || destroyRes2["status"] == "destroyed" {
			t.Fatalf("after restart SNAT without ResourceID must stay unresolved: isErr=%v res=%v", isErr2, destroyRes2)
		}
		if deletes.Load() != 0 {
			t.Fatalf("SNAT without ResourceID sent %d DELETEs, want 0", deletes.Load())
		}

		// Repeated status/reconcile sends 0 duplicate POSTs.
		_, _ = stackCall(t, r2, "stack_status", map[string]any{"job_id": j.ID, "wait_seconds": 1})
		if posts.Load() != 1 {
			t.Fatalf("repeated reconcile sent extra POST: posts=%d, want 1", posts.Load())
		}
	})

	t.Run("snat_create confirmed cleanup of own resource finishes destroyed", func(t *testing.T) {
		stackHome(t)
		var posts, deletes atomic.Int32
		var exists atomic.Bool
		var deletedPath string

		f := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case req.Method == http.MethodGet && req.URL.Path == "/api/v1/availability-zones":
				_, _ = w.Write([]byte(`{"items":[{"id":"` + azID + `","name":"ru.AZ-1","enabled":true}],"total":1}`))
				return true
			case req.Method == http.MethodGet && req.URL.Path == "/api/v1/nat-gateways":
				if exists.Load() {
					_, _ = w.Write([]byte(`{"items":[{"id":"` + ownSNATID + `","name":"gw","nat_type":"` + provision.NATTypePublicSNAT + `","state":"created","availability_zone_id":"` + azID + `"}],"total":1}`))
				} else {
					_, _ = w.Write([]byte(`{"items":[],"total":0}`))
				}
				return true
			case req.Method == http.MethodPost && req.URL.Path == "/api/v1/nat-gateways":
				posts.Add(1)
				exists.Store(true)
				_, _ = w.Write([]byte(`{"id":"` + ownSNATID + `","name":"gw","nat_type":"` + provision.NATTypePublicSNAT + `","state":"created","availability_zone_id":"` + azID + `"}`))
				return true
			case req.Method == http.MethodDelete && req.URL.Path == "/api/v1/nat-gateways/"+ownSNATID:
				deletes.Add(1)
				deletedPath = req.URL.Path
				exists.Store(false)
				w.WriteHeader(http.StatusNoContent)
				return true
			}
			return false
		}}
		r := apiFakeRegistry(t, f)

		j := planJob(t, `{"name":"net-own","snat":{"name":"gw","zone":"ru.AZ-1"}}`)
		got, isErr := stackCall(t, r, "stack_apply", map[string]any{"job_id": j.ID, "confirmed": true})
		if isErr || got["status"] != "done" || posts.Load() != 1 {
			t.Fatalf("own SNAT apply failed: isErr=%v posts=%d got=%v", isErr, posts.Load(), got)
		}
		destroyText, dErr := r.gated("stack_destroy", r.planStackDestroy)(context.Background(), map[string]any{"job_id": j.ID, "confirmed": true})
		destroyRes := decode(t, destroyText)
		if dErr || destroyRes["status"] != "destroyed" {
			t.Fatalf("own SNAT destroy failed: dErr=%v res=%v", dErr, destroyRes)
		}
		if deletes.Load() != 1 || deletedPath != "/api/v1/nat-gateways/"+ownSNATID {
			t.Fatalf("expected 1 DELETE of %s, got count=%d path=%q", ownSNATID, deletes.Load(), deletedPath)
		}
		persisted, err := stack.LoadJob(j.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !persisted.Destroyed() {
			t.Fatalf("persisted job must be destroyed after own SNAT cleanup, got status=%q", persisted.Status)
		}
	})

	t.Run("vpc_create 408 empty list blocks premature destroy then cleans up when visible", func(t *testing.T) {
		stackHome(t)
		var posts, deletes atomic.Int32
		var visible atomic.Bool

		f := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
			if !strings.Contains(req.URL.Host, "vpc") {
				return false
			}
			w.Header().Set("Content-Type", "application/json")
			switch {
			case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs":
				if visible.Load() {
					_, _ = w.Write([]byte(`{"vpcs":[{"id":"` + ownVPCID + `","name":"main-vpc","state":"ACTIVE"}]}`))
				} else {
					_, _ = w.Write([]byte(`{"vpcs":[]}`))
				}
				return true
			case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/"+ownVPCID:
				if visible.Load() {
					_, _ = w.Write([]byte(`{"id":"` + ownVPCID + `","name":"main-vpc","state":"ACTIVE"}`))
				} else {
					http.Error(w, `{"message":"not found"}`, http.StatusNotFound)
				}
				return true
			case req.Method == http.MethodPost && req.URL.Path == "/v1/vpcs":
				posts.Add(1)
				http.Error(w, `{"message":"request timeout"}`, http.StatusRequestTimeout)
				return true
			case req.Method == http.MethodDelete && req.URL.Path == "/v1/vpcs/"+ownVPCID:
				deletes.Add(1)
				visible.Store(false)
				_, _ = w.Write([]byte(`{"id":"op-vpc-del","done":true}`))
				return true
			}
			return false
		}}
		r := apiFakeRegistry(t, f)

		j := planJob(t, `{"name":"net-vpc","vpc":{"name":"main-vpc"}}`)
		_, _ = stackCall(t, r, "stack_apply", map[string]any{"job_id": j.ID, "confirmed": true})
		if posts.Load() != 1 {
			t.Fatalf("vpc POST count = %d, want 1", posts.Load())
		}

		// Destroy while list is empty must NOT mark destroyed.
		destroyText, isErr := r.gated("stack_destroy", r.planStackDestroy)(context.Background(), map[string]any{"job_id": j.ID, "confirmed": true})
		destroyRes := decode(t, destroyText)
		if !isErr || destroyRes["status"] == "destroyed" || deletes.Load() != 0 {
			t.Fatalf("vpc 408 empty list destroy must stay unresolved: isErr=%v deletes=%d res=%v", isErr, deletes.Load(), destroyRes)
		}

		// After restart and resource becoming visible, destroy cleans it up and finishes destroyed.
		r2 := apiFakeRegistry(t, f)
		visible.Store(true)
		destroyText, isErr = r2.gated("stack_destroy", r2.planStackDestroy)(context.Background(), map[string]any{"job_id": j.ID, "confirmed": true})
		destroyRes = decode(t, destroyText)
		if isErr || deletes.Load() != 1 || posts.Load() != 1 {
			t.Fatalf("vpc delayed destroy failed: isErr=%v deletes=%d posts=%d res=%v", isErr, deletes.Load(), posts.Load(), destroyRes)
		}
		if destroyRes["status"] != "destroyed" && destroyRes["status"] != "deleting" {
			t.Fatalf("expected destroyed/deleting status for vpc, got %v", destroyRes)
		}
	})

	t.Run("dns_record_create 408 empty list blocks premature destroy then cleans up when visible", func(t *testing.T) {
		stackHome(t)
		stateDir := t.TempDir()
		var posts, deletes atomic.Int32
		var visible atomic.Bool

		f := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case req.Method == http.MethodGet && req.URL.Path == "/v1/publicZones":
				_, _ = w.Write([]byte(`{"zones":[{"id":"22222222-2222-2222-2222-222222222222","domain":"east.example."}]}`))
				return true
			case req.Method == http.MethodGet && req.URL.Path == "/v1/publicRecordsSole":
				if visible.Load() {
					_, _ = w.Write([]byte(`{"records":[{"id":"` + ownDNSID + `","name":"www","type":"A","value":"192.0.2.1"}]}`))
				} else {
					_, _ = w.Write([]byte(`{"records":[]}`))
				}
				return true
			case req.Method == http.MethodGet && req.URL.Path == "/v1/publicRecordsSole/"+ownDNSID:
				if visible.Load() {
					_, _ = w.Write([]byte(`{"id":"` + ownDNSID + `","name":"www","type":"A","value":"192.0.2.1"}`))
				} else {
					http.Error(w, `{"message":"not found"}`, http.StatusNotFound)
				}
				return true
			case req.Method == http.MethodPost && req.URL.Path == "/v1/publicRecordsSole":
				posts.Add(1)
				http.Error(w, `{"message":"request timeout"}`, http.StatusRequestTimeout)
				return true
			case req.Method == http.MethodDelete && req.URL.Path == "/v1/publicRecordsSole/"+ownDNSID:
				deletes.Add(1)
				visible.Store(false)
				_, _ = w.Write([]byte(`{"id":"op-dns-del","done":true}`))
				return true
			}
			return false
		}}
		r := apiFakeRegistry(t, f)
		r.SetStateDir(stateDir)

		j := planJob(t, `{"name":"net-dns","dns":{"zone_id":"22222222-2222-2222-2222-222222222222","name":"www","target":"192.0.2.1"}}`)
		_, _ = stackCall(t, r, "stack_apply", map[string]any{"job_id": j.ID, "confirmed": true})
		if posts.Load() != 1 {
			t.Fatalf("dns POST count = %d, want 1", posts.Load())
		}

		// Destroy while list is empty must NOT mark destroyed.
		destroyText, isErr := r.gated("stack_destroy", r.planStackDestroy)(context.Background(), map[string]any{"job_id": j.ID, "confirmed": true})
		destroyRes := decode(t, destroyText)
		if !isErr || destroyRes["status"] == "destroyed" || deletes.Load() != 0 {
			t.Fatalf("dns 408 empty list destroy must stay unresolved: isErr=%v deletes=%d res=%v", isErr, deletes.Load(), destroyRes)
		}

		// Restart keeps unresolved state; repeated reconcile sends 0 duplicate POSTs.
		r2 := apiFakeRegistry(t, f)
		r2.SetStateDir(stateDir)
		_, _ = stackCall(t, r2, "stack_status", map[string]any{"job_id": j.ID, "wait_seconds": 1})
		if posts.Load() != 1 {
			t.Fatalf("dns repeated reconcile sent extra POST: posts=%d, want 1", posts.Load())
		}

		// Once the DNS record appears, stack_destroy deletes it and finishes destroyed.
		visible.Store(true)
		destroyText, isErr = r2.gated("stack_destroy", r2.planStackDestroy)(context.Background(), map[string]any{"job_id": j.ID, "confirmed": true})
		destroyRes = decode(t, destroyText)
		if isErr || deletes.Load() != 1 || posts.Load() != 1 {
			t.Fatalf("dns delayed destroy failed: isErr=%v deletes=%d posts=%d res=%v", isErr, deletes.Load(), posts.Load(), destroyRes)
		}
		if destroyRes["status"] != "destroyed" && destroyRes["status"] != "deleting" {
			t.Fatalf("expected destroyed/deleting status for dns, got %v", destroyRes)
		}
	})
}

// One SNAT job must complete its entire lifecycle from POST 408
// through reconciliation (doctorRecords / snat_delete / stack_destroy) to
// persisted destroyed, already_destroyed, and clean stack_plan (0 duplicate
// warnings), including across disk restarts and for legacy jobs without
// UnknownOutcome/IntentID, while preserving strict conservative guards when
// ownership is unproven.
func TestStackSNAT408_FullLifecycleToDestroyed(t *testing.T) {
	const azID = "11111111-1111-4111-8111-111111111111"
	const azOtherID = "11111111-1111-4111-8111-111111111122"
	const ownSNATID = "22222222-2222-4222-8222-222222222211"
	const foreignSNATID = "22222222-2222-4222-8222-222222222299"

	newSNATFake := func(posts, deletes *atomic.Int32, visible *atomic.Bool, gwID, gwZone, gwType string) *apiFake {
		return &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case req.Method == http.MethodGet && req.URL.Path == "/api/v1/availability-zones":
				_, _ = w.Write([]byte(`{"items":[{"id":"` + azID + `","name":"ru.AZ-1","enabled":true},{"id":"` + azOtherID + `","name":"ru.AZ-2","enabled":true}],"total":2}`))
				return true
			case req.Method == http.MethodGet && req.URL.Path == "/api/v1/nat-gateways":
				if visible.Load() {
					_, _ = w.Write([]byte(`{"items":[{"id":"` + gwID + `","name":"gw","nat_type":"` + gwType + `","state":"created","availability_zone_id":"` + gwZone + `"}],"total":1}`))
				} else {
					_, _ = w.Write([]byte(`{"items":[],"total":0}`))
				}
				return true
			case req.Method == http.MethodPost && req.URL.Path == "/api/v1/nat-gateways":
				posts.Add(1)
				http.Error(w, `{"message":"request timeout"}`, http.StatusRequestTimeout)
				return true
			case req.Method == http.MethodDelete && req.URL.Path == "/api/v1/nat-gateways/"+gwID:
				deletes.Add(1)
				visible.Store(false)
				w.WriteHeader(http.StatusNoContent)
				return true
			}
			return false
		}}
	}

	planSNAT := func(t *testing.T, r *Registry, stackName string) map[string]any {
		t.Helper()
		res, isErr := stackCall(t, r, "stack_plan", map[string]any{
			"manifest": map[string]any{
				"name": stackName,
				"snat": map[string]any{"name": "gw", "zone": "ru.AZ-1"},
			},
		})
		if isErr {
			t.Fatalf("stack_plan failed: %v", res)
		}
		return res
	}

	runDoctor := func(t *testing.T, r *Registry, stateDir string) {
		t.Helper()
		eng, err := r.newEngine(nil)
		if err != nil {
			t.Fatalf("newEngine: %v", err)
		}
		_, _ = r.doctorRecords(context.Background(), stateDir, eng, eng.Config.ProjectID)
	}

	assertCleanReplan := func(t *testing.T, r *Registry, stackName string) {
		t.Helper()
		replan := planSNAT(t, r, stackName)
		if replan["warning"] != nil || replan["existing_jobs"] != nil {
			t.Fatalf("new stack_plan after destroyed must not warn of duplicates: %v", replan)
		}
	}

	for _, mode := range []string{"in_process", "restart_every_stage"} {
		t.Run("doctorRecords then snat_delete then stack_destroy ("+mode+")", func(t *testing.T) {
			stackHome(t)
			stateDir := t.TempDir()
			var posts, deletes atomic.Int32
			var visible atomic.Bool
			f := newSNATFake(&posts, &deletes, &visible, ownSNATID, azID, provision.NATTypePublicSNAT)

			reg := func() *Registry {
				r := apiFakeRegistry(t, f)
				r.SetStateDir(stateDir)
				return r
			}
			r := reg()
			nextReg := func() *Registry {
				if mode == "restart_every_stage" {
					return reg()
				}
				return r
			}

			// 1. stack_plan -> stack_apply (POST 408, empty list -> UnknownOutcome=true, 1 open intent)
			planned := planSNAT(t, nextReg(), "net-snat-lifecycle")
			jobID := stringArg(planned, "job_id")
			if jobID == "" {
				t.Fatalf("stack_plan missing job_id: %v", planned)
			}
			_, _ = stackCall(t, nextReg(), "stack_apply", map[string]any{"job_id": jobID, "confirmed": true})
			if posts.Load() != 1 {
				t.Fatalf("POST count = %d, want 1", posts.Load())
			}
			saved, err := stack.LoadJob(jobID)
			if err != nil {
				t.Fatal(err)
			}
			if !saved.Steps[0].UnknownOutcome || saved.Steps[0].IntentID == "" {
				t.Fatalf("expected UnknownOutcome=true and IntentID bound, got %+v", saved.Steps[0])
			}
			if pending := intent.Pending(intent.Dir(stateDir)); len(pending) != 1 {
				t.Fatalf("expected 1 open SNAT intent, got %d", len(pending))
			}

			// 2. Primary stack_destroy while empty -> destroy_failed, unresolved=[snat], 0 DELETEs
			d1, d1Err := stackCall(t, nextReg(), "stack_destroy", map[string]any{"job_id": jobID, "confirmed": true})
			if !d1Err || d1["status"] != "destroy_failed" || deletes.Load() != 0 {
				t.Fatalf("primary destroy must be destroy_failed with 0 DELETEs: err=%v deletes=%d res=%v", d1Err, deletes.Load(), d1)
			}
			// Re-planning while unresolved MUST still warn about duplicates.
			if warnPlan := planSNAT(t, nextReg(), "net-snat-lifecycle"); warnPlan["existing_jobs"] == nil {
				t.Fatalf("stack_plan while unresolved should warn of duplicates: %v", warnPlan)
			}

			// 3. Own SNAT gateway appears -> doctorRecords reconciles intent (pending=0)
			visible.Store(true)
			runDoctor(t, nextReg(), stateDir)
			if pending := intent.Pending(intent.Dir(stateDir)); len(pending) != 0 {
				t.Fatalf("expected 0 pending intents after doctorRecords, got %d", len(pending))
			}

			// 4. Confirmed snat_delete by ID -> deleted, 1 DELETE, snat_list empty
			delRes, delErr := stackCall(t, nextReg(), "snat_delete", map[string]any{"id": ownSNATID, "confirmed": true})
			if delErr || delRes["status"] != "deleted" || deletes.Load() != 1 {
				t.Fatalf("snat_delete failed: err=%v deletes=%d res=%v", delErr, deletes.Load(), delRes)
			}
			listRes, listErr := stackCall(t, nextReg(), "snat_list", map[string]any{})
			if listErr {
				t.Fatalf("snat_list failed: %v", listRes)
			}
			if gws, _ := listRes["nat_gateways"].([]any); len(gws) != 0 {
				t.Fatalf("expected empty snat_list after delete, got %v", gws)
			}

			// 5. Repeat stack_destroy -> destroyed, 0 extra DELETEs, 0 extra POSTs
			d2, d2Err := stackCall(t, nextReg(), "stack_destroy", map[string]any{"job_id": jobID, "confirmed": true})
			if d2Err || d2["status"] != "destroyed" {
				t.Fatalf("expected destroyed after confirmed snat_delete: err=%v res=%v", d2Err, d2)
			}
			if posts.Load() != 1 || deletes.Load() != 1 {
				t.Fatalf("unexpected HTTP writes: posts=%d deletes=%d, want 1/1", posts.Load(), deletes.Load())
			}
			persisted, err := stack.LoadJob(jobID)
			if err != nil {
				t.Fatal(err)
			}
			if !persisted.Destroyed() || persisted.Steps[0].UnknownOutcome || persisted.Steps[0].ResourceID != ownSNATID {
				t.Fatalf("persisted job not cleanly destroyed: status=%q step=%+v", persisted.Status, persisted.Steps[0])
			}

			// 6. Next stack_destroy -> already_destroyed
			d3, d3Err := stackCall(t, nextReg(), "stack_destroy", map[string]any{"job_id": jobID, "confirmed": true})
			if d3Err || d3["status"] != "already_destroyed" || deletes.Load() != 1 {
				t.Fatalf("expected already_destroyed with 0 extra DELETEs: err=%v deletes=%d res=%v", d3Err, deletes.Load(), d3)
			}

			// 7. New stack_plan with the same stack name -> NO duplicate warning
			assertCleanReplan(t, nextReg(), "net-snat-lifecycle")
		})
	}

	t.Run("direct snat_delete without doctorRecords settles intent and completes stack_destroy", func(t *testing.T) {
		stackHome(t)
		stateDir := t.TempDir()
		var posts, deletes atomic.Int32
		var visible atomic.Bool
		f := newSNATFake(&posts, &deletes, &visible, ownSNATID, azID, provision.NATTypePublicSNAT)
		reg := func() *Registry {
			r := apiFakeRegistry(t, f)
			r.SetStateDir(stateDir)
			return r
		}

		jobID := stringArg(planSNAT(t, reg(), "net-direct-del"), "job_id")
		_, _ = stackCall(t, reg(), "stack_apply", map[string]any{"job_id": jobID, "confirmed": true})
		d1, d1Err := stackCall(t, reg(), "stack_destroy", map[string]any{"job_id": jobID, "confirmed": true})
		if !d1Err || d1["status"] != "destroy_failed" || deletes.Load() != 0 {
			t.Fatalf("primary destroy should fail unresolved: err=%v deletes=%d res=%v", d1Err, deletes.Load(), d1)
		}

		// Gateway appears; user deletes it directly via snat_delete without doctorRecords.
		visible.Store(true)
		delRes, delErr := stackCall(t, reg(), "snat_delete", map[string]any{"id": ownSNATID, "confirmed": true})
		if delErr || delRes["status"] != "deleted" || deletes.Load() != 1 {
			t.Fatalf("direct snat_delete failed: err=%v deletes=%d res=%v", delErr, deletes.Load(), delRes)
		}
		if pending := intent.Pending(intent.Dir(stateDir)); len(pending) != 0 {
			t.Fatalf("direct snat_delete must settle matching open snat_create intent, pending=%d", len(pending))
		}

		// stack_destroy now verifies absence and completes destroyed.
		d2, d2Err := stackCall(t, reg(), "stack_destroy", map[string]any{"job_id": jobID, "confirmed": true})
		if d2Err || d2["status"] != "destroyed" || deletes.Load() != 1 || posts.Load() != 1 {
			t.Fatalf("stack_destroy after direct snat_delete failed: err=%v posts=%d deletes=%d res=%v", d2Err, posts.Load(), deletes.Load(), d2)
		}
		d3, d3Err := stackCall(t, reg(), "stack_destroy", map[string]any{"job_id": jobID, "confirmed": true})
		if d3Err || d3["status"] != "already_destroyed" {
			t.Fatalf("expected already_destroyed: err=%v res=%v", d3Err, d3)
		}
		assertCleanReplan(t, reg(), "net-direct-del")
	})

	t.Run("doctorRecords alone never auto-deletes SNAT without confirmed snat_delete", func(t *testing.T) {
		stackHome(t)
		stateDir := t.TempDir()
		var posts, deletes atomic.Int32
		var visible atomic.Bool
		f := newSNATFake(&posts, &deletes, &visible, ownSNATID, azID, provision.NATTypePublicSNAT)
		reg := func() *Registry {
			r := apiFakeRegistry(t, f)
			r.SetStateDir(stateDir)
			return r
		}

		jobID := stringArg(planSNAT(t, reg(), "net-doctor-destroy"), "job_id")
		_, _ = stackCall(t, reg(), "stack_apply", map[string]any{"job_id": jobID, "confirmed": true})
		_, _ = stackCall(t, reg(), "stack_destroy", map[string]any{"job_id": jobID, "confirmed": true})

		visible.Store(true)
		runDoctor(t, reg(), stateDir)
		if pending := intent.Pending(intent.Dir(stateDir)); len(pending) != 0 {
			t.Fatalf("expected 0 pending after doctorRecords, got %d", len(pending))
		}

		// Heuristic Found from doctorRecords does NOT prove ownership: stack_destroy
		// must stay destroy_failed with unresolved=[snat] and 0 DELETEs.
		d2, d2Err := stackCall(t, reg(), "stack_destroy", map[string]any{"job_id": jobID, "confirmed": true})
		if !d2Err || d2["status"] != "destroy_failed" || deletes.Load() != 0 || posts.Load() != 1 {
			t.Fatalf("stack_destroy after doctorRecords without snat_delete must stay unresolved: err=%v posts=%d deletes=%d res=%v", d2Err, posts.Load(), deletes.Load(), d2)
		}
		if unresolved, _ := d2["unresolved"].([]any); len(unresolved) != 1 || unresolved[0] != "snat" {
			t.Fatalf("expected unresolved=[snat], got %v", d2["unresolved"])
		}

		// Once operator explicitly confirms deletion by ID, stack_destroy completes destroyed.
		delRes, delErr := stackCall(t, reg(), "snat_delete", map[string]any{"id": ownSNATID, "confirmed": true})
		if delErr || delRes["status"] != "deleted" || deletes.Load() != 1 {
			t.Fatalf("explicit snat_delete failed: err=%v deletes=%d res=%v", delErr, deletes.Load(), delRes)
		}
		d3, d3Err := stackCall(t, reg(), "stack_destroy", map[string]any{"job_id": jobID, "confirmed": true})
		if d3Err || d3["status"] != "destroyed" || deletes.Load() != 1 {
			t.Fatalf("stack_destroy after confirmed snat_delete failed: err=%v deletes=%d res=%v", d3Err, deletes.Load(), d3)
		}
		d4, d4Err := stackCall(t, reg(), "stack_destroy", map[string]any{"job_id": jobID, "confirmed": true})
		if d4Err || d4["status"] != "already_destroyed" {
			t.Fatalf("expected already_destroyed: err=%v res=%v", d4Err, d4)
		}
		assertCleanReplan(t, reg(), "net-doctor-destroy")
	})

	t.Run("legacy job without UnknownOutcome or IntentID completes full lifecycle", func(t *testing.T) {
		for _, preBind := range []bool{true, false} {
			name := "primary_destroy_before_doctor"
			if !preBind {
				name = "doctor_before_destroy_legacy_history_match"
			}
			t.Run(name, func(t *testing.T) {
				stackHome(t)
				stateDir := t.TempDir()
				var posts, deletes atomic.Int32
				var visible atomic.Bool
				f := newSNATFake(&posts, &deletes, &visible, ownSNATID, azID, provision.NATTypePublicSNAT)
				reg := func() *Registry {
					r := apiFakeRegistry(t, f)
					r.SetStateDir(stateDir)
					return r
				}

				jobID := stringArg(planSNAT(t, reg(), "net-legacy"), "job_id")
				_, _ = stackCall(t, reg(), "stack_apply", map[string]any{"job_id": jobID, "confirmed": true})

				// Rewrite persisted job on disk to simulate legacy format without
				// UnknownOutcome and without IntentID.
				legacyJob, err := stack.LoadJob(jobID)
				if err != nil {
					t.Fatal(err)
				}
				legacyJob.Steps[0].UnknownOutcome = !preBind
				legacyJob.Steps[0].IntentID = ""
				if err := legacyJob.Save(); err != nil {
					t.Fatal(err)
				}

				if preBind {
					// Primary destroy recovers UnknownOutcome=true from open intent.
					d1, d1Err := stackCall(t, reg(), "stack_destroy", map[string]any{"job_id": jobID, "confirmed": true})
					if !d1Err || d1["status"] != "destroy_failed" || deletes.Load() != 0 {
						t.Fatalf("legacy primary destroy must fail unresolved: err=%v deletes=%d res=%v", d1Err, deletes.Load(), d1)
					}
				}

				// Gateway appears -> doctorRecords -> snat_delete -> stack_destroy.
				visible.Store(true)
				runDoctor(t, reg(), stateDir)
				delRes, delErr := stackCall(t, reg(), "snat_delete", map[string]any{"id": ownSNATID, "confirmed": true})
				if delErr || delRes["status"] != "deleted" || deletes.Load() != 1 {
					t.Fatalf("legacy snat_delete failed: err=%v deletes=%d res=%v", delErr, deletes.Load(), delRes)
				}

				d2, d2Err := stackCall(t, reg(), "stack_destroy", map[string]any{"job_id": jobID, "confirmed": true})
				if d2Err || d2["status"] != "destroyed" || deletes.Load() != 1 || posts.Load() != 1 {
					t.Fatalf("legacy stack_destroy failed: err=%v posts=%d deletes=%d res=%v", d2Err, posts.Load(), deletes.Load(), d2)
				}
				d3, d3Err := stackCall(t, reg(), "stack_destroy", map[string]any{"job_id": jobID, "confirmed": true})
				if d3Err || d3["status"] != "already_destroyed" {
					t.Fatalf("legacy expected already_destroyed: err=%v res=%v", d3Err, d3)
				}
				assertCleanReplan(t, reg(), "net-legacy")
			})
		}
	})

	t.Run("conservative guards: missing intent without ID, foreign gateway, and next job stay unresolved", func(t *testing.T) {
		// (a) Intent file disappears without any reconciled ID + empty list -> MUST stay destroy_failed.
		t.Run("removed intent file with empty list stays destroy_failed", func(t *testing.T) {
			stackHome(t)
			stateDir := t.TempDir()
			var posts, deletes atomic.Int32
			var visible atomic.Bool
			f := newSNATFake(&posts, &deletes, &visible, ownSNATID, azID, provision.NATTypePublicSNAT)
			r := apiFakeRegistry(t, f)
			r.SetStateDir(stateDir)

			jobID := stringArg(planSNAT(t, r, "net-no-id"), "job_id")
			_, _ = stackCall(t, r, "stack_apply", map[string]any{"job_id": jobID, "confirmed": true})
			// Remove all intent files directly without recording a reconciled ResourceID.
			for _, in := range intent.Pending(intent.Dir(stateDir)) {
				_ = os.Remove(filepath.Join(in.Dir, in.ID+".json"))
			}
			if pending := intent.Pending(intent.Dir(stateDir)); len(pending) != 0 {
				t.Fatalf("expected 0 pending after manual file removal, got %d", len(pending))
			}

			r2 := apiFakeRegistry(t, f)
			r2.SetStateDir(stateDir)
			d, dErr := stackCall(t, r2, "stack_destroy", map[string]any{"job_id": jobID, "confirmed": true})
			if !dErr || d["status"] != "destroy_failed" || deletes.Load() != 0 {
				t.Fatalf("disappeared intent + empty list MUST stay destroy_failed with 0 DELETEs: err=%v deletes=%d res=%v", dErr, deletes.Load(), d)
			}
		})

		// (b) Same-named foreign gateway in another zone -> doctorRecords & snat_delete(foreignID)
		// MUST NOT close the open snat_create intent or finish stack_destroy.
		t.Run("foreign same-named gateway in another zone stays destroy_failed", func(t *testing.T) {
			stackHome(t)
			stateDir := t.TempDir()
			var posts, deletes atomic.Int32
			var visible atomic.Bool
			f := newSNATFake(&posts, &deletes, &visible, foreignSNATID, azOtherID, provision.NATTypePublicSNAT)
			r := apiFakeRegistry(t, f)
			r.SetStateDir(stateDir)

			jobID := stringArg(planSNAT(t, r, "net-foreign-az"), "job_id")
			_, _ = stackCall(t, r, "stack_apply", map[string]any{"job_id": jobID, "confirmed": true})

			visible.Store(true)
			runDoctor(t, r, stateDir)
			if pending := intent.Pending(intent.Dir(stateDir)); len(pending) != 1 {
				t.Fatalf("foreign-zone gateway must not close intent: pending=%d", len(pending))
			}
			// Even deleting the foreign gateway by ID must not settle this job's intent.
			delRes, delErr := stackCall(t, r, "snat_delete", map[string]any{"id": foreignSNATID, "confirmed": true})
			if delErr || delRes["status"] != "deleted" {
				t.Fatalf("foreign snat_delete failed: err=%v res=%v", delErr, delRes)
			}
			if pending := intent.Pending(intent.Dir(stateDir)); len(pending) != 1 {
				t.Fatalf("deleting foreign-zone gateway must keep open intent: pending=%d", len(pending))
			}
			d, dErr := stackCall(t, r, "stack_destroy", map[string]any{"job_id": jobID, "confirmed": true})
			if !dErr || d["status"] != "destroy_failed" {
				t.Fatalf("job must stay destroy_failed after foreign gateway delete: err=%v res=%v", dErr, d)
			}
			if deletes.Load() != 1 || posts.Load() != 1 {
				t.Fatalf("expected only the manual foreign DELETE (1) and 1 POST, got posts=%d deletes=%d", posts.Load(), deletes.Load())
			}
		})

		// (c) Second job with the same stack/gateway name after Job 1 was destroyed
		// MUST NOT inherit Job 1's reconciled ID when Job 2 hits 408 with empty list.
		t.Run("second job after destroyed first job stays unresolved on 408", func(t *testing.T) {
			stackHome(t)
			stateDir := t.TempDir()
			var posts, deletes atomic.Int32
			var visible atomic.Bool
			f := newSNATFake(&posts, &deletes, &visible, ownSNATID, azID, provision.NATTypePublicSNAT)
			reg := func() *Registry {
				r := apiFakeRegistry(t, f)
				r.SetStateDir(stateDir)
				return r
			}

			// Complete Job 1 end-to-end.
			job1 := stringArg(planSNAT(t, reg(), "net-repeat"), "job_id")
			_, _ = stackCall(t, reg(), "stack_apply", map[string]any{"job_id": job1, "confirmed": true})
			visible.Store(true)
			runDoctor(t, reg(), stateDir)
			_, _ = stackCall(t, reg(), "snat_delete", map[string]any{"id": ownSNATID, "confirmed": true})
			d1, d1Err := stackCall(t, reg(), "stack_destroy", map[string]any{"job_id": job1, "confirmed": true})
			if d1Err || d1["status"] != "destroyed" {
				t.Fatalf("job1 destroy failed: err=%v res=%v", d1Err, d1)
			}

			// Job 2 hits 408 with empty list.
			job2 := stringArg(planSNAT(t, reg(), "net-repeat"), "job_id")
			_, _ = stackCall(t, reg(), "stack_apply", map[string]any{"job_id": job2, "confirmed": true})
			d2, d2Err := stackCall(t, reg(), "stack_destroy", map[string]any{"job_id": job2, "confirmed": true})
			if !d2Err || d2["status"] != "destroy_failed" || deletes.Load() != 1 {
				t.Fatalf("job2 must stay destroy_failed without inheriting job1: err=%v deletes=%d res=%v", d2Err, deletes.Load(), d2)
			}
		})
	})
}

// Full DNS job lifecycle from POST 408 -> delayed appearance ->
// DELETE -> deleting -> confirmed absence -> destroyed -> already_destroyed must
// consistently close the linked dns_record_create intent (pending=0 even after
// doctorRecords) while leaving unrelated open intents untouched.
func TestStackDNS408_FullLifecycleClosesIntentAndIsolatesOthers(t *testing.T) {
	const ownDNSID = "44444444-4444-4444-8444-444444444411"
	const azID = "11111111-1111-4111-8111-111111111111"

	for _, withUnrelated := range []bool{false, true} {
		name := "clean_pending_zero"
		if withUnrelated {
			name = "isolates_unrelated_open_intents"
		}
		t.Run(name, func(t *testing.T) {
			stackHome(t)
			stateDir := t.TempDir()
			var posts, deletes atomic.Int32
			var visible atomic.Bool

			f := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case req.Method == http.MethodGet && req.URL.Path == "/v1/publicZones":
					_, _ = w.Write([]byte(`{"zones":[{"id":"22222222-2222-2222-2222-222222222222","domain":"east.example."}]}`))
					return true
				case req.Method == http.MethodGet && req.URL.Path == "/v1/privateZones":
					_, _ = w.Write([]byte(`{"zones":[]}`))
					return true
				case req.Method == http.MethodGet && req.URL.Path == "/v1/publicRecordsSole":
					if visible.Load() {
						_, _ = w.Write([]byte(`{"records":[{"id":"` + ownDNSID + `","name":"www","type":"A","value":"192.0.2.1"}]}`))
					} else {
						_, _ = w.Write([]byte(`{"records":[]}`))
					}
					return true
				case req.Method == http.MethodGet && req.URL.Path == "/v1/publicRecordsSole/"+ownDNSID:
					if visible.Load() {
						_, _ = w.Write([]byte(`{"id":"` + ownDNSID + `","name":"www","type":"A","value":"192.0.2.1"}`))
					} else {
						http.Error(w, `{"code":5,"message":"record not found"}`, http.StatusNotFound)
					}
					return true
				case req.Method == http.MethodGet && req.URL.Path == "/v1/privateRecordsSole/"+ownDNSID:
					http.Error(w, `{"code":5,"message":"record not found"}`, http.StatusNotFound)
					return true
				case req.Method == http.MethodPost && req.URL.Path == "/v1/publicRecordsSole":
					posts.Add(1)
					http.Error(w, `{"message":"request timeout"}`, http.StatusRequestTimeout)
					return true
				case req.Method == http.MethodDelete && req.URL.Path == "/v1/publicRecordsSole/"+ownDNSID:
					deletes.Add(1)
					visible.Store(false)
					_, _ = w.Write([]byte(`{"id":"op-dns-del","done":false}`))
					return true
				case req.Method == http.MethodGet && req.URL.Path == "/v1/operations/op-dns-del":
					_, _ = w.Write([]byte(`{"id":"op-dns-del","done":false}`))
					return true
				case req.Method == http.MethodGet && req.URL.Path == "/api/v1/nat-gateways":
					_, _ = w.Write([]byte(`{"items":[],"total":0}`))
					return true
				}
				return false
			}}

			reg := func() *Registry {
				r := apiFakeRegistry(t, f)
				r.SetStateDir(stateDir)
				return r
			}

			r := reg()
			planned, planErr := stackCall(t, r, "stack_plan", map[string]any{
				"manifest": map[string]any{
					"name": "net-dns-lifecycle",
					"dns":  map[string]any{"zone_id": "22222222-2222-2222-2222-222222222222", "name": "www", "target": "192.0.2.1"},
				},
			})
			if planErr {
				t.Fatalf("stack_plan failed: %v", planned)
			}
			jobID := stringArg(planned, "job_id")
			_, _ = stackCall(t, r, "stack_apply", map[string]any{"job_id": jobID, "confirmed": true})
			if posts.Load() != 1 {
				t.Fatalf("POST count = %d, want 1", posts.Load())
			}

			var foreignDNSID, foreignSNATIntentID string
			if withUnrelated {
				eng, err := r.newEngine(nil)
				if err != nil {
					t.Fatal(err)
				}
				rec1, err := intent.Open(intent.Dir(stateDir), intent.Intent{
					Tool: "dns_record_create", Name: "other\x00a", Target: "zone_id=22222222-2222-2222-2222-222222222222",
					ProjectID: eng.Config.ProjectID, Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
					Surface: "mcp", PID: os.Getpid(), StartedAt: time.Now(), Sent: true, Ended: true, Counts: true,
				})
				if err != nil {
					t.Fatal(err)
				}
				foreignDNSID = rec1.ID
				rec2, err := intent.Open(intent.Dir(stateDir), intent.Intent{
					Tool: "snat_create", Name: "unrelated-gw", Target: "availability_zone_id=" + azID,
					ProjectID: eng.Config.ProjectID, Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
					Surface: "mcp", PID: os.Getpid(), StartedAt: time.Now(), Sent: true, Ended: true, Counts: true,
				})
				if err != nil {
					t.Fatal(err)
				}
				foreignSNATIntentID = rec2.ID
			}

			// 1. Primary destroy while empty -> destroy_failed, 0 DELETEs.
			d1, d1Err := stackCall(t, reg(), "stack_destroy", map[string]any{"job_id": jobID, "confirmed": true})
			if !d1Err || d1["status"] != "destroy_failed" || deletes.Load() != 0 {
				t.Fatalf("primary DNS destroy must be destroy_failed: err=%v deletes=%d res=%v", d1Err, deletes.Load(), d1)
			}

			// 2. DNS record appears -> first destroy issues DELETE and enters deleting.
			visible.Store(true)
			oldWait := deleteOutcomeWait
			deleteOutcomeWait = 0
			t.Cleanup(func() { deleteOutcomeWait = oldWait })

			d2, d2Err := stackCall(t, reg(), "stack_destroy", map[string]any{"job_id": jobID, "confirmed": true})
			if d2Err || d2["status"] != "deleting" || deletes.Load() != 1 {
				t.Fatalf("expected deleting after 1 DELETE: err=%v deletes=%d res=%v", d2Err, deletes.Load(), d2)
			}

			// 3. Record is now absent on both DNS surfaces -> next destroy finishes destroyed.
			d3, d3Err := stackCall(t, reg(), "stack_destroy", map[string]any{"job_id": jobID, "confirmed": true})
			if d3Err || d3["status"] != "destroyed" {
				t.Fatalf("expected destroyed after absence confirmed: err=%v res=%v", d3Err, d3)
			}
			if posts.Load() != 1 || deletes.Load() != 1 {
				t.Fatalf("unexpected writes: posts=%d deletes=%d, want 1/1", posts.Load(), deletes.Load())
			}
			persisted, err := stack.LoadJob(jobID)
			if err != nil {
				t.Fatal(err)
			}
			if !persisted.Destroyed() {
				t.Fatalf("persisted DNS job must be destroyed, got status=%q deleting=%v", persisted.Status, persisted.Deleting)
			}

			// 4. Subsequent stack_destroy -> already_destroyed, 0 extra DELETEs.
			d4, d4Err := stackCall(t, reg(), "stack_destroy", map[string]any{"job_id": jobID, "confirmed": true})
			if d4Err || d4["status"] != "already_destroyed" || deletes.Load() != 1 {
				t.Fatalf("expected already_destroyed: err=%v deletes=%d res=%v", d4Err, deletes.Load(), d4)
			}

			// 5. Verify pending intents BEFORE and AFTER doctorRecords.
			checkPending := func(stage string) {
				t.Helper()
				pending := intent.Pending(intent.Dir(stateDir))
				if !withUnrelated {
					if len(pending) != 0 {
						t.Fatalf("%s: expected 0 pending intents, got %d: %+v", stage, len(pending), pending)
					}
					return
				}
				if len(pending) != 2 {
					t.Fatalf("%s: expected only the 2 unrelated intents to remain, got %d: %+v", stage, len(pending), pending)
				}
				seen := map[string]bool{}
				for _, in := range pending {
					seen[in.ID] = true
				}
				if !seen[foreignDNSID] || !seen[foreignSNATIntentID] {
					t.Fatalf("%s: unrelated intents were altered: got %+v", stage, pending)
				}
			}
			checkPending("after destroyed")

			rDoc := reg()
			eng, err := rDoc.newEngine(nil)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = rDoc.doctorRecords(context.Background(), stateDir, eng, eng.Config.ProjectID)
			checkPending("after doctorRecords")

			// 6. New stack_plan with the same stack name must not warn of duplicates.
			replan, rpErr := stackCall(t, reg(), "stack_plan", map[string]any{
				"manifest": map[string]any{
					"name": "net-dns-lifecycle",
					"dns":  map[string]any{"zone_id": "22222222-2222-2222-2222-222222222222", "name": "www", "target": "192.0.2.1"},
				},
			})
			if rpErr || replan["warning"] != nil || replan["existing_jobs"] != nil {
				t.Fatalf("replan after destroyed DNS stack should have no duplicate warning: err=%v res=%v", rpErr, replan)
			}
		})
	}
}

// A same-named foreign SNAT gateway in the SAME zone appearing after
// HTTP 408 and observed by doctorRecords (history.Found) MUST remain untouched
// (0 DELETEs, destroy_failed, unresolved=[snat], warning preserved in stack_plan)
// both in-process and after restarting state from disk, including for legacy
// jobs without UnknownOutcome/IntentID. Meanwhile, a gateway with a known own
// ResourceID from POST still honors D26 (already_deleted -> destroyed).
func TestStackSNAT408_SameZoneForeignGatewayUntouchedAfterDoctor(t *testing.T) {
	const azID = "11111111-1111-4111-8111-111111111111"
	const foreignSameZoneID = "22222222-2222-4222-8222-2222222222f1"
	const ownKnownID = "22222222-2222-4222-8222-2222222222d6"

	runDoctor := func(t *testing.T, r *Registry, stateDir string) {
		t.Helper()
		eng, err := r.newEngine(nil)
		if err != nil {
			t.Fatalf("newEngine: %v", err)
		}
		_, _ = r.doctorRecords(context.Background(), stateDir, eng, eng.Config.ProjectID)
	}

	for _, legacy := range []bool{false, true} {
		name := "bound_intent"
		if legacy {
			name = "legacy_without_unknown_or_intent_id"
		}
		t.Run(name, func(t *testing.T) {
			stackHome(t)
			stateDir := t.TempDir()
			var posts, deletes atomic.Int32
			var foreignVisible atomic.Bool

			f := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case req.Method == http.MethodGet && req.URL.Path == "/api/v1/availability-zones":
					_, _ = w.Write([]byte(`{"items":[{"id":"` + azID + `","name":"ru.AZ-1","enabled":true}],"total":1}`))
					return true
				case req.Method == http.MethodGet && req.URL.Path == "/api/v1/nat-gateways":
					if foreignVisible.Load() {
						_, _ = w.Write([]byte(`{"items":[{"id":"` + foreignSameZoneID + `","name":"gw","nat_type":"` + provision.NATTypePublicSNAT + `","state":"created","availability_zone_id":"` + azID + `"}],"total":1}`))
					} else {
						_, _ = w.Write([]byte(`{"items":[],"total":0}`))
					}
					return true
				case req.Method == http.MethodPost && req.URL.Path == "/api/v1/nat-gateways":
					posts.Add(1)
					http.Error(w, `{"message":"request timeout"}`, http.StatusRequestTimeout)
					return true
				case req.Method == http.MethodDelete && strings.HasPrefix(req.URL.Path, "/api/v1/nat-gateways/"):
					deletes.Add(1)
					w.WriteHeader(http.StatusNoContent)
					return true
				}
				return false
			}}

			reg := func() *Registry {
				r := apiFakeRegistry(t, f)
				r.SetStateDir(stateDir)
				return r
			}

			planned, planErr := stackCall(t, reg(), "stack_plan", map[string]any{
				"manifest": map[string]any{
					"name": "net-snat-foreign",
					"snat": map[string]any{"name": "gw", "zone": "ru.AZ-1"},
				},
			})
			if planErr {
				t.Fatalf("stack_plan failed: %v", planned)
			}
			jobID := stringArg(planned, "job_id")
			_, _ = stackCall(t, reg(), "stack_apply", map[string]any{"job_id": jobID, "confirmed": true})
			if posts.Load() != 1 {
				t.Fatalf("POST count = %d, want 1", posts.Load())
			}

			if legacy {
				j, err := stack.LoadJob(jobID)
				if err != nil {
					t.Fatal(err)
				}
				j.Steps[0].UnknownOutcome = false
				j.Steps[0].IntentID = ""
				if err := j.Save(); err != nil {
					t.Fatal(err)
				}
			}

			// Foreign same-named gateway in the SAME zone appears; doctorRecords closes
			// the open intent with history.Found (pending=0).
			foreignVisible.Store(true)
			runDoctor(t, reg(), stateDir)
			if pending := intent.Pending(intent.Dir(stateDir)); len(pending) != 0 {
				t.Fatalf("expected pending=0 after doctorRecords, got %d", len(pending))
			}

			// In-process AND after restarting from disk: stack_destroy MUST NOT delete
			// the foreign gateway and MUST stay destroy_failed with unresolved=[snat].
			for _, stage := range []string{"after_doctor", "after_disk_restart"} {
				d, dErr := stackCall(t, reg(), "stack_destroy", map[string]any{"job_id": jobID, "confirmed": true})
				if !dErr || d["status"] != "destroy_failed" {
					t.Fatalf("%s: expected destroy_failed, got err=%v res=%v", stage, dErr, d)
				}
				if unresolved, _ := d["unresolved"].([]any); len(unresolved) != 1 || unresolved[0] != "snat" {
					t.Fatalf("%s: expected unresolved=[snat], got %v", stage, d["unresolved"])
				}
				if deletes.Load() != 0 {
					t.Fatalf("%s: foreign same-zone SNAT received %d DELETEs, want 0", stage, deletes.Load())
				}
				saved, err := stack.LoadJob(jobID)
				if err != nil {
					t.Fatal(err)
				}
				if saved.Destroyed() || !saved.Steps[0].UnknownOutcome || saved.Steps[0].ResourceID != "" || saved.Outputs["snat"] != "" {
					t.Fatalf("%s: job must remain unresolved with empty ResourceID, got status=%q outputs=%v step=%+v", stage, saved.Status, saved.Outputs, saved.Steps[0])
				}
			}

			// New stack_plan must still warn of the unresolved job.
			replan, rpErr := stackCall(t, reg(), "stack_plan", map[string]any{
				"manifest": map[string]any{
					"name": "net-snat-foreign",
					"snat": map[string]any{"name": "gw", "zone": "ru.AZ-1"},
				},
			})
			if rpErr || replan["existing_jobs"] == nil {
				t.Fatalf("expected duplicate warning while unresolved, got err=%v res=%v", rpErr, replan)
			}
		})
	}

	// Preserve D26 for a gateway whose own ResourceID was authoritatively returned by POST.
	t.Run("known own ResourceID from POST preserves D26 when already gone", func(t *testing.T) {
		stackHome(t)
		stateDir := t.TempDir()
		var posts, deletes atomic.Int32
		var exists atomic.Bool

		f := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case req.Method == http.MethodGet && req.URL.Path == "/api/v1/availability-zones":
				_, _ = w.Write([]byte(`{"items":[{"id":"` + azID + `","name":"ru.AZ-1","enabled":true}],"total":1}`))
				return true
			case req.Method == http.MethodGet && req.URL.Path == "/api/v1/nat-gateways":
				if exists.Load() {
					_, _ = w.Write([]byte(`{"items":[{"id":"` + ownKnownID + `","name":"gw-d26","nat_type":"` + provision.NATTypePublicSNAT + `","state":"created","availability_zone_id":"` + azID + `"}],"total":1}`))
				} else {
					_, _ = w.Write([]byte(`{"items":[],"total":0}`))
				}
				return true
			case req.Method == http.MethodPost && req.URL.Path == "/api/v1/nat-gateways":
				posts.Add(1)
				exists.Store(true)
				_, _ = w.Write([]byte(`{"id":"` + ownKnownID + `","name":"gw-d26","nat_type":"` + provision.NATTypePublicSNAT + `","state":"created","availability_zone_id":"` + azID + `"}`))
				return true
			case req.Method == http.MethodDelete && req.URL.Path == "/api/v1/nat-gateways/"+ownKnownID:
				deletes.Add(1)
				exists.Store(false)
				w.WriteHeader(http.StatusNoContent)
				return true
			}
			return false
		}}
		r := apiFakeRegistry(t, f)
		r.SetStateDir(stateDir)

		planned, _ := stackCall(t, r, "stack_plan", map[string]any{
			"manifest": map[string]any{
				"name": "net-d26",
				"snat": map[string]any{"name": "gw-d26", "zone": "ru.AZ-1"},
			},
		})
		jobID := stringArg(planned, "job_id")
		applied, aErr := stackCall(t, r, "stack_apply", map[string]any{"job_id": jobID, "confirmed": true})
		if aErr || applied["status"] != "done" || posts.Load() != 1 {
			t.Fatalf("apply failed: err=%v posts=%d res=%v", aErr, posts.Load(), applied)
		}

		// Simulate gateway already removed externally before stack_destroy (D26).
		exists.Store(false)
		d1, d1Err := stackCall(t, r, "stack_destroy", map[string]any{"job_id": jobID, "confirmed": true})
		if d1Err || d1["status"] != "destroyed" || deletes.Load() != 0 {
			t.Fatalf("D26 already-gone destroy failed: err=%v deletes=%d res=%v", d1Err, deletes.Load(), d1)
		}
		d2, d2Err := stackCall(t, r, "stack_destroy", map[string]any{"job_id": jobID, "confirmed": true})
		if d2Err || d2["status"] != "already_destroyed" {
			t.Fatalf("D26 repeat destroy expected already_destroyed: err=%v res=%v", d2Err, d2)
		}
	})
}

// Visibility transitions empty -> visible -> doctorRecords -> empty ->
// stack_destroy -> visible -> stack_destroy without a confirmed snat_delete
// MUST send 0 DELETEs, NEVER transition to destroyed/already_destroyed, keep
// destroy_failed with unresolved=[snat], and preserve duplicate warnings in a
// new stack_plan (even if snat_delete was called during the transient empty list).
func TestStackSNAT408_TransientEmptyListAfterDoctorNeverMarksDestroyed(t *testing.T) {
	const azID = "11111111-1111-4111-8111-111111111111"
	const gwID = "22222222-2222-4222-8222-2222222222f2"

	stackHome(t)
	stateDir := t.TempDir()
	var posts, deletes atomic.Int32
	var visible atomic.Bool

	f := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/api/v1/availability-zones":
			_, _ = w.Write([]byte(`{"items":[{"id":"` + azID + `","name":"ru.AZ-1","enabled":true}],"total":1}`))
			return true
		case req.Method == http.MethodGet && req.URL.Path == "/api/v1/nat-gateways":
			if visible.Load() {
				_, _ = w.Write([]byte(`{"items":[{"id":"` + gwID + `","name":"gw","nat_type":"` + provision.NATTypePublicSNAT + `","state":"created","availability_zone_id":"` + azID + `"}],"total":1}`))
			} else {
				_, _ = w.Write([]byte(`{"items":[],"total":0}`))
			}
			return true
		case req.Method == http.MethodPost && req.URL.Path == "/api/v1/nat-gateways":
			posts.Add(1)
			http.Error(w, `{"message":"request timeout"}`, http.StatusRequestTimeout)
			return true
		case req.Method == http.MethodDelete && strings.HasPrefix(req.URL.Path, "/api/v1/nat-gateways/"):
			deletes.Add(1)
			w.WriteHeader(http.StatusNoContent)
			return true
		}
		return false
	}}

	reg := func() *Registry {
		r := apiFakeRegistry(t, f)
		r.SetStateDir(stateDir)
		return r
	}
	assertUnresolved := func(stage string, jobID string) {
		t.Helper()
		d, dErr := stackCall(t, reg(), "stack_destroy", map[string]any{"job_id": jobID, "confirmed": true})
		if !dErr || d["status"] != "destroy_failed" {
			t.Fatalf("%s: expected destroy_failed (never destroyed/already_destroyed), got err=%v res=%v", stage, dErr, d)
		}
		if unresolved, _ := d["unresolved"].([]any); len(unresolved) != 1 || unresolved[0] != "snat" {
			t.Fatalf("%s: expected unresolved=[snat], got %v", stage, d["unresolved"])
		}
		if deletes.Load() != 0 {
			t.Fatalf("%s: expected 0 DELETEs, got %d", stage, deletes.Load())
		}
		saved, err := stack.LoadJob(jobID)
		if err != nil {
			t.Fatal(err)
		}
		if saved.Destroyed() || !saved.Steps[0].UnknownOutcome || saved.Steps[0].ResourceID != "" {
			t.Fatalf("%s: job must stay non-destroyed and unresolved, got status=%q step=%+v", stage, saved.Status, saved.Steps[0])
		}
	}

	// 1. Empty list -> stack_apply gets 408 -> primary stack_destroy fails unresolved.
	planned, planErr := stackCall(t, reg(), "stack_plan", map[string]any{
		"manifest": map[string]any{
			"name": "net-snat-transient",
			"snat": map[string]any{"name": "gw", "zone": "ru.AZ-1"},
		},
	})
	if planErr {
		t.Fatalf("stack_plan failed: %v", planned)
	}
	jobID := stringArg(planned, "job_id")
	_, _ = stackCall(t, reg(), "stack_apply", map[string]any{"job_id": jobID, "confirmed": true})
	if posts.Load() != 1 {
		t.Fatalf("POST count = %d, want 1", posts.Load())
	}
	assertUnresolved("primary_empty", jobID)

	// 2. Gateway becomes visible -> doctorRecords observes it (pending=0).
	visible.Store(true)
	rDoc := reg()
	eng, err := rDoc.newEngine(nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = rDoc.doctorRecords(context.Background(), stateDir, eng, eng.Config.ProjectID)
	if pending := intent.Pending(intent.Dir(stateDir)); len(pending) != 0 {
		t.Fatalf("expected pending=0 after doctorRecords, got %d", len(pending))
	}

	// 3. Gateway transiently vanishes from list -> stack_destroy MUST NOT mark destroyed.
	visible.Store(false)
	assertUnresolved("transient_empty_after_doctor", jobID)

	// Even a snat_delete call during the transient empty list (NOT_FOUND / already_deleted,
	// 0 HTTP DELETEs) does not prove deletion and must not resolve the step.
	_, _ = stackCall(t, reg(), "snat_delete", map[string]any{"id": gwID, "confirmed": true})
	assertUnresolved("after_not_found_snat_delete", jobID)

	// 4. Gateway becomes visible again -> stack_destroy STILL fails unresolved (not already_destroyed).
	visible.Store(true)
	assertUnresolved("reappeared_visible_again", jobID)

	// 5. New stack_plan still warns about the unfinished job.
	replan, rpErr := stackCall(t, reg(), "stack_plan", map[string]any{
		"manifest": map[string]any{
			"name": "net-snat-transient",
			"snat": map[string]any{"name": "gw", "zone": "ru.AZ-1"},
		},
	})
	if rpErr || replan["existing_jobs"] == nil {
		t.Fatalf("stack_plan must continue warning of unresolved job: err=%v res=%v", rpErr, replan)
	}
}

// A temporary filesystem failure removing the linked dns_record_create
// intent file when the DNS stack job transitions to destroyed MUST NOT leave
// the intent permanently stuck pending. Once filesystem access recovers,
// repeating stack_destroy sends 0 new cloud DELETEs, returns already_destroyed,
// closes the linked intent (pending=0 and doctorRecords sees 0), and preserves
// unrelated open intents. Cross-platform without any t.Skip.
func TestStackDNS408_RepeatableIntentCleanupAfterFSFailure(t *testing.T) {
	const ownDNSID = "44444444-4444-4444-8444-4444444444f3"
	const azID = "11111111-1111-4111-8111-111111111111"

	runScenario := func(t *testing.T, withUnrelated bool, usePOSIXChmod bool) {
		stackHome(t)
		stateDir := t.TempDir()
		var posts, deletes atomic.Int32
		var visible atomic.Bool

		f := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case req.Method == http.MethodGet && req.URL.Path == "/v1/publicZones":
				_, _ = w.Write([]byte(`{"zones":[{"id":"22222222-2222-2222-2222-222222222222","domain":"east.example."}]}`))
				return true
			case req.Method == http.MethodGet && req.URL.Path == "/v1/privateZones":
				_, _ = w.Write([]byte(`{"zones":[]}`))
				return true
			case req.Method == http.MethodGet && req.URL.Path == "/v1/publicRecordsSole":
				if visible.Load() {
					_, _ = w.Write([]byte(`{"records":[{"id":"` + ownDNSID + `","name":"www","type":"A","value":"192.0.2.1"}]}`))
				} else {
					_, _ = w.Write([]byte(`{"records":[]}`))
				}
				return true
			case req.Method == http.MethodGet && req.URL.Path == "/v1/publicRecordsSole/"+ownDNSID:
				if visible.Load() {
					_, _ = w.Write([]byte(`{"id":"` + ownDNSID + `","name":"www","type":"A","value":"192.0.2.1"}`))
				} else {
					http.Error(w, `{"code":5,"message":"record not found"}`, http.StatusNotFound)
				}
				return true
			case req.Method == http.MethodGet && req.URL.Path == "/v1/privateRecordsSole/"+ownDNSID:
				http.Error(w, `{"code":5,"message":"record not found"}`, http.StatusNotFound)
				return true
			case req.Method == http.MethodPost && req.URL.Path == "/v1/publicRecordsSole":
				posts.Add(1)
				http.Error(w, `{"message":"request timeout"}`, http.StatusRequestTimeout)
				return true
			case req.Method == http.MethodDelete && req.URL.Path == "/v1/publicRecordsSole/"+ownDNSID:
				deletes.Add(1)
				visible.Store(false)
				_, _ = w.Write([]byte(`{"id":"op-dns-del-fs","done":false}`))
				return true
			case req.Method == http.MethodGet && req.URL.Path == "/v1/operations/op-dns-del-fs":
				_, _ = w.Write([]byte(`{"id":"op-dns-del-fs","done":false}`))
				return true
			case req.Method == http.MethodGet && req.URL.Path == "/api/v1/nat-gateways":
				_, _ = w.Write([]byte(`{"items":[],"total":0}`))
				return true
			}
			return false
		}}

		reg := func() *Registry {
			r := apiFakeRegistry(t, f)
			r.SetStateDir(stateDir)
			return r
		}

		r0 := reg()
		planned, planErr := stackCall(t, r0, "stack_plan", map[string]any{
			"manifest": map[string]any{
				"name": "net-dns-fs",
				"dns":  map[string]any{"zone_id": "22222222-2222-2222-2222-222222222222", "name": "www", "target": "192.0.2.1"},
			},
		})
		if planErr {
			t.Fatalf("stack_plan failed: %v", planned)
		}
		jobID := stringArg(planned, "job_id")
		_, _ = stackCall(t, r0, "stack_apply", map[string]any{"job_id": jobID, "confirmed": true})
		if posts.Load() != 1 {
			t.Fatalf("POST count = %d, want 1", posts.Load())
		}

		var foreignDNSID, foreignSNATID string
		if withUnrelated {
			eng, err := r0.newEngine(nil)
			if err != nil {
				t.Fatal(err)
			}
			rec1, err := intent.Open(intent.Dir(stateDir), intent.Intent{
				Tool: "dns_record_create", Name: "other\x00a", Target: "zone_id=22222222-2222-2222-2222-222222222222",
				ProjectID: eng.Config.ProjectID, Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
				Surface: "mcp", PID: os.Getpid(), StartedAt: time.Now(), Sent: true, Ended: true, Counts: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			foreignDNSID = rec1.ID
			rec2, err := intent.Open(intent.Dir(stateDir), intent.Intent{
				Tool: "snat_create", Name: "unrelated-gw", Target: "availability_zone_id=" + azID,
				ProjectID: eng.Config.ProjectID, Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
				Surface: "mcp", PID: os.Getpid(), StartedAt: time.Now(), Sent: true, Ended: true, Counts: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			foreignSNATID = rec2.ID
		}

		// Record appears -> first stack_destroy issues 1 DELETE and enters deleting.
		visible.Store(true)
		oldWait := deleteOutcomeWait
		deleteOutcomeWait = 0
		t.Cleanup(func() { deleteOutcomeWait = oldWait })

		d1, d1Err := stackCall(t, reg(), "stack_destroy", map[string]any{"job_id": jobID, "confirmed": true})
		if d1Err || d1["status"] != "deleting" || deletes.Load() != 1 {
			t.Fatalf("expected deleting after 1 DELETE: err=%v deletes=%d res=%v", d1Err, deletes.Load(), d1)
		}

		// Inject a temporary filesystem failure in the intents directory during the
		// deleting -> destroyed transition.
		intentsDir := intent.Dir(stateDir)
		var failClose atomic.Bool
		if usePOSIXChmod {
			if err := os.Chmod(intentsDir, 0o500); err != nil {
				t.Fatalf("chmod 0500 %s: %v", intentsDir, err)
			}
			t.Cleanup(func() { _ = os.Chmod(intentsDir, 0o700) })
		} else {
			failClose.Store(true)
			origClose := closeIntent
			closeIntent = func(in intent.Intent, out history.Outcome) error {
				if failClose.Load() {
					return os.ErrPermission
				}
				return origClose(in, out)
			}
			t.Cleanup(func() { closeIntent = origClose })
		}

		d2, d2Err := stackCall(t, reg(), "stack_destroy", map[string]any{"job_id": jobID, "confirmed": true})
		if d2Err || d2["status"] != "destroyed" || deletes.Load() != 1 {
			t.Fatalf("expected destroyed when absence confirmed: err=%v deletes=%d res=%v", d2Err, deletes.Load(), d2)
		}

		// Verify the linked dns_record_create intent survived the temporary FS failure
		// and Step.IntentID is still persisted on the destroyed job.
		saved, err := stack.LoadJob(jobID)
		if err != nil {
			t.Fatal(err)
		}
		linkedIntentID := saved.Steps[0].IntentID
		if !saved.Destroyed() || linkedIntentID == "" {
			t.Fatalf("destroyed job must preserve Step.IntentID, got status=%q step=%+v", saved.Status, saved.Steps[0])
		}
		foundStillOpen := false
		for _, in := range intent.Pending(intentsDir) {
			if in.ID == linkedIntentID {
				foundStillOpen = true
			}
		}
		if !foundStillOpen {
			t.Fatalf("expected linked intent %s to still be open after simulated FS failure", linkedIntentID)
		}

		// Restore filesystem access and repeat stack_destroy -> already_destroyed,
		// 0 new cloud DELETEs, linked intent closed, unrelated intents preserved.
		if usePOSIXChmod {
			if err := os.Chmod(intentsDir, 0o700); err != nil {
				t.Fatalf("chmod 0700 %s: %v", intentsDir, err)
			}
		} else {
			failClose.Store(false)
		}

		d3, d3Err := stackCall(t, reg(), "stack_destroy", map[string]any{"job_id": jobID, "confirmed": true})
		if d3Err || d3["status"] != "already_destroyed" {
			t.Fatalf("repeat stack_destroy expected already_destroyed: err=%v res=%v", d3Err, d3)
		}
		if deletes.Load() != 1 || posts.Load() != 1 {
			t.Fatalf("repeat stack_destroy must send 0 new cloud writes: posts=%d deletes=%d, want 1/1", posts.Load(), deletes.Load())
		}

		checkPending := func(stage string) {
			t.Helper()
			pending := intent.Pending(intentsDir)
			if !withUnrelated {
				if len(pending) != 0 {
					t.Fatalf("%s: expected 0 pending intents, got %d: %+v", stage, len(pending), pending)
				}
				return
			}
			if len(pending) != 2 {
				t.Fatalf("%s: expected only the 2 unrelated intents to remain, got %d: %+v", stage, len(pending), pending)
			}
			seen := map[string]bool{}
			for _, in := range pending {
				seen[in.ID] = true
			}
			if !seen[foreignDNSID] || !seen[foreignSNATID] || seen[linkedIntentID] {
				t.Fatalf("%s: unexpected pending intents: got %+v", stage, pending)
			}
		}
		checkPending("after recovery stack_destroy")

		rDoc := reg()
		eng, err := rDoc.newEngine(nil)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = rDoc.doctorRecords(context.Background(), stateDir, eng, eng.Config.ProjectID)
		checkPending("after doctorRecords")
	}

	t.Run("cross_platform_hook_clean", func(t *testing.T) {
		runScenario(t, false, false)
	})
	t.Run("cross_platform_hook_preserves_unrelated", func(t *testing.T) {
		runScenario(t, true, false)
	})
	if config.PermissionsEnforced() && os.Geteuid() != 0 {
		t.Run("posix_chmod_0500_recovers_and_preserves_unrelated", func(t *testing.T) {
			runScenario(t, true, true)
		})
	}
}

// Repeating stack_destroy on an already-destroyed legacy DNS job that
// has no Step.IntentID MUST NOT match and close an open create intent belonging
// to a newer DNS job reusing the same record name/zone, and MUST NOT write an
// erroneous history.Deleted entry for the newer intent.
func TestStackDNS408_OldDestroyedJobWithoutIntentIDPreservesNewDNSIntent(t *testing.T) {
	const oldDNSID = "55555555-5555-4555-8555-5555555555f1"

	runCase := func(t *testing.T, legacyWithoutIntentID bool) {
		stackHome(t)
		stateDir := t.TempDir()
		var posts, deletes atomic.Int32
		var visible atomic.Bool
		var postMode atomic.Int32 // 0: create oldDNSID OK, 1: 408 timeout

		f := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case req.Method == http.MethodGet && req.URL.Path == "/v1/publicZones":
				_, _ = w.Write([]byte(`{"zones":[{"id":"22222222-2222-2222-2222-222222222222","domain":"east.example."}]}`))
				return true
			case req.Method == http.MethodGet && req.URL.Path == "/v1/privateZones":
				_, _ = w.Write([]byte(`{"zones":[]}`))
				return true
			case req.Method == http.MethodGet && req.URL.Path == "/v1/publicRecordsSole":
				if visible.Load() {
					_, _ = w.Write([]byte(`{"records":[{"id":"` + oldDNSID + `","name":"www","type":"A","value":"192.0.2.1"}]}`))
				} else {
					_, _ = w.Write([]byte(`{"records":[]}`))
				}
				return true
			case req.Method == http.MethodGet && req.URL.Path == "/v1/publicRecordsSole/"+oldDNSID:
				if visible.Load() {
					_, _ = w.Write([]byte(`{"id":"` + oldDNSID + `","name":"www","type":"A","value":"192.0.2.1"}`))
				} else {
					http.Error(w, `{"code":5,"message":"record not found"}`, http.StatusNotFound)
				}
				return true
			case req.Method == http.MethodGet && req.URL.Path == "/v1/privateRecordsSole/"+oldDNSID:
				http.Error(w, `{"code":5,"message":"record not found"}`, http.StatusNotFound)
				return true
			case req.Method == http.MethodPost && req.URL.Path == "/v1/publicRecordsSole":
				posts.Add(1)
				if postMode.Load() == 0 {
					visible.Store(true)
					_, _ = w.Write([]byte(`{"id":"op-dns-create-legacy","done":true,"resourceId":"` + oldDNSID + `"}`))
				} else {
					http.Error(w, `{"message":"request timeout"}`, http.StatusRequestTimeout)
				}
				return true
			case req.Method == http.MethodGet && req.URL.Path == "/v1/operations/op-dns-create-legacy":
				_, _ = w.Write([]byte(`{"id":"op-dns-create-legacy","done":true,"resourceId":"` + oldDNSID + `"}`))
				return true
			case req.Method == http.MethodDelete && req.URL.Path == "/v1/publicRecordsSole/"+oldDNSID:
				deletes.Add(1)
				visible.Store(false)
				_, _ = w.Write([]byte(`{"id":"op-dns-del-legacy","done":true,"resourceId":"` + oldDNSID + `"}`))
				return true
			case req.Method == http.MethodGet && req.URL.Path == "/v1/operations/op-dns-del-legacy":
				_, _ = w.Write([]byte(`{"id":"op-dns-del-legacy","done":true,"resourceId":"` + oldDNSID + `"}`))
				return true
			}
			return false
		}}

		reg := func() *Registry {
			r := apiFakeRegistry(t, f)
			r.SetStateDir(stateDir)
			return r
		}

		// 1. Create and destroy the first DNS job for zone=east, name=www.
		plan1, err1 := stackCall(t, reg(), "stack_plan", map[string]any{
			"manifest": map[string]any{
				"name": "net-dns-old",
				"dns":  map[string]any{"zone_id": "22222222-2222-2222-2222-222222222222", "name": "www", "target": "192.0.2.1"},
			},
		})
		if err1 {
			t.Fatalf("old stack_plan failed: %v", plan1)
		}
		oldJobID := stringArg(plan1, "job_id")
		_, _ = stackCall(t, reg(), "stack_apply", map[string]any{"job_id": oldJobID, "confirmed": true})

		dOld, dOldErr := stackCall(t, reg(), "stack_destroy", map[string]any{"job_id": oldJobID, "confirmed": true})
		if dOldErr || dOld["status"] != "destroyed" || deletes.Load() != 1 {
			t.Fatalf("old stack_destroy expected destroyed: err=%v deletes=%d res=%v", dOldErr, deletes.Load(), dOld)
		}

		oldJob, err := stack.LoadJob(oldJobID)
		if err != nil {
			t.Fatal(err)
		}
		if legacyWithoutIntentID {
			// Persist old destroyed job in pre-IntentID legacy format.
			oldJob.Steps[0].IntentID = ""
			if err := oldJob.Save(); err != nil {
				t.Fatal(err)
			}
		} else if oldJob.Steps[0].IntentID == "" {
			t.Fatalf("expected current destroyed job to persist Step.IntentID, got %+v", oldJob.Steps[0])
		}

		// 2. Start a second independent DNS job for the same record that receives
		// HTTP 408 (unknown create outcome) and leaves its own open local intent.
		postMode.Store(1)
		plan2, err2 := stackCall(t, reg(), "stack_plan", map[string]any{
			"manifest": map[string]any{
				"name": "net-dns-new",
				"dns":  map[string]any{"zone_id": "22222222-2222-2222-2222-222222222222", "name": "www", "target": "192.0.2.1"},
			},
		})
		if err2 {
			t.Fatalf("new stack_plan failed: %v", plan2)
		}
		newJobID := stringArg(plan2, "job_id")
		_, _ = stackCall(t, reg(), "stack_apply", map[string]any{"job_id": newJobID, "confirmed": true})

		newJob, err := stack.LoadJob(newJobID)
		if err != nil {
			t.Fatal(err)
		}
		newIntentID := newJob.Steps[0].IntentID
		if newIntentID == "" {
			t.Fatalf("expected new DNS job to bind its own IntentID, got step=%+v", newJob.Steps[0])
		}

		intentsDir := intent.Dir(stateDir)
		pendingBefore := intent.Pending(intentsDir)
		if len(pendingBefore) != 1 || pendingBefore[0].ID != newIntentID {
			t.Fatalf("expected new intent %s to be sole pending before repeat destroy, got %+v", newIntentID, pendingBefore)
		}

		postsBeforeRepeat := posts.Load()
		deletesBeforeRepeat := deletes.Load()

		// 3. Repeat stack_destroy on the old destroyed job (both preview and confirmed=true).
		for _, confirmed := range []bool{false, true} {
			res, isErr := stackCall(t, reg(), "stack_destroy", map[string]any{
				"job_id":    oldJobID,
				"confirmed": confirmed,
			})
			if isErr || res["status"] != "already_destroyed" {
				t.Fatalf("repeat old stack_destroy (confirmed=%v) expected already_destroyed: err=%v res=%v", confirmed, isErr, res)
			}
		}

		// 6. Zero additional cloud writes during repeat stack_destroy.
		if posts.Load() != postsBeforeRepeat || deletes.Load() != deletesBeforeRepeat {
			t.Fatalf("repeat old stack_destroy sent cloud writes: posts %d->%d deletes %d->%d",
				postsBeforeRepeat, posts.Load(), deletesBeforeRepeat, deletes.Load())
		}

		// 4. Original ID of the new job's open intent MUST be preserved.
		pendingAfter := intent.Pending(intentsDir)
		if len(pendingAfter) != 1 || pendingAfter[0].ID != newIntentID {
			t.Fatalf("expected only new intent %s to remain pending, got %+v", newIntentID, pendingAfter)
		}

		// 5. No erroneous history.Deleted entry for the new intent (nor linking it to oldDNSID).
		lines, _ := historyOf(t, stateDir)
		for _, l := range lines {
			if l.IntentID == newIntentID && (l.Outcome == history.Deleted || l.ResourceID == oldDNSID) {
				t.Fatalf("unexpected history line closing new intent %s from old job: %+v", newIntentID, l)
			}
		}
	}

	t.Run("legacy_destroyed_job_without_intent_id", func(t *testing.T) {
		runCase(t, true)
	})
	t.Run("current_destroyed_job_with_intent_id", func(t *testing.T) {
		runCase(t, false)
	})
}
