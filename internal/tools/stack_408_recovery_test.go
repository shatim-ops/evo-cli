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

// R1a: After HTTP 408 on pg_create, if the list contains two live clusters with
// the same name, neither lostCreate nor stack recovery may assign either ID,
// and a subsequent confirmed stack_destroy must send 0 DELETEs.
func TestR1_PGCreate408_AmbiguousDuplicateNamesAssignNoIDAndDeleteNothing(t *testing.T) {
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
			_, _ = w.Write([]byte(`{"specifications":[{"id":"sp-pg","cpu":2,"memory":4,"deployment_mode":"standard","min_storage_gb":50,"max_hosts":2}]}`))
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

	j := planJob(t, `{"name":"app","postgres":{"name":"db","specification_id":"sp-pg","storage_gb":50}}`)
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

// R1b: After definite refusals (403 Forbidden and 429 Too Many Requests), a
// subsequently appearing foreign cluster with the same name must NOT be adopted
// or deleted by stack_destroy.
func TestR1_PGCreate403And429_ForeignClusterNeverAdoptedOrDeleted(t *testing.T) {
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
					_, _ = w.Write([]byte(`{"specifications":[{"id":"sp-pg","cpu":2,"memory":4,"deployment_mode":"standard","min_storage_gb":50,"max_hosts":2}]}`))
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

			j := planJob(t, `{"name":"app","postgres":{"name":"db","specification_id":"sp-pg","storage_gb":50}}`)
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

// R1c + R2: After HTTP 408 with visibility lag, repeated stack_apply previews
// separate UnknownOutcome into will_reconcile (excluded from will_create and
// steps_cost), send 0 second POSTs, stack_destroy refuses to mark the job
// destroyed while unresolved, and once the own unique resource appears
// stack_destroy deletes it with a confirmed DELETE.
func TestR2_PGCreate408_VisibilityLagPreviewAndDelayedDestroy(t *testing.T) {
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
			_, _ = w.Write([]byte(`{"specifications":[{"id":"sp-pg","cpu":2,"memory":4,"deployment_mode":"standard","min_storage_gb":50,"max_hosts":2}]}`))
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

	j := planJob(t, `{"name":"app","postgres":{"name":"db","specification_id":"sp-pg","storage_gb":50}}`)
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

// R3: All recovered Artifact Registry steps (both immediate recovery and after
// visibility lag via finalizeStep) must verify readiness via ar_get by ID, send
// 1 POST total, and require strictly ACTIVE: CREATING waits, FAILED and DELETING
// fail, unknown/empty status never reports done, and ACTIVE finishes as done.
func TestR3_ARCreate408_StrictActiveReadinessViaGetByID(t *testing.T) {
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

// R1 (audit R2): Once reconciliation observes two live same-named candidates
// after 408, AmbiguousOutcome is persisted in the stack job so later list
// shrinkage (2 -> 1, 2 -> 0 -> 1, or across a process restart) never
// auto-assigns an ID or sends an automatic DELETE. A reliably identified own
// resource (known ResourceID) still deletes normally.
func TestR1_PGCreate408_PersistentAmbiguityBlocksAutoAssignAndDelete(t *testing.T) {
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
				_, _ = w.Write([]byte(`{"specifications":[{"id":"sp-pg","cpu":2,"memory":4,"deployment_mode":"standard","min_storage_gb":50,"max_hosts":2}]}`))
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

		j := planJob(t, `{"name":"app","postgres":{"name":"db","specification_id":"sp-pg","storage_gb":50}}`)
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

		j := planJob(t, `{"name":"app","postgres":{"name":"db","specification_id":"sp-pg","storage_gb":50}}`)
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

		j := planJob(t, `{"name":"app","postgres":{"name":"db","specification_id":"sp-pg","storage_gb":50}}`)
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

		j := planJob(t, `{"name":"app","postgres":{"name":"db","specification_id":"sp-pg","storage_gb":50}}`)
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

// R2 (audit R2): Network create steps (snat_create, vpc_create,
// dns_record_create) must not be prematurely marked destroyed by stack_destroy
// after 408 with an empty list / open intent; the unresolved state must
// survive process restart, repeated reconciliation must send 0 duplicate POSTs,
// SNAT zone/project ownership limits remain enforced, and confirmed cleanup of
// an own resource completes the job.
func TestR2_NetworkCreate408_UnresolvedIntentBlocksPrematureDestroy(t *testing.T) {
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
					_, _ = w.Write([]byte(`{"items":[{"id":"` + ownSNATID + `","name":"gw","nat_type":"public_snat","state":"created","availability_zone_id":"` + azID + `"}],"total":1}`))
				} else {
					_, _ = w.Write([]byte(`{"items":[],"total":0}`))
				}
				return true
			case req.Method == http.MethodPost && req.URL.Path == "/api/v1/nat-gateways":
				posts.Add(1)
				exists.Store(true)
				_, _ = w.Write([]byte(`{"id":"` + ownSNATID + `","name":"gw","nat_type":"public_snat","state":"created","availability_zone_id":"` + azID + `"}`))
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
					_, _ = w.Write([]byte(`{"vpcs":[{"id":"` + ownVPCID + `","name":"main-vpc"}]}`))
				} else {
					_, _ = w.Write([]byte(`{"vpcs":[]}`))
				}
				return true
			case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/"+ownVPCID:
				if visible.Load() {
					_, _ = w.Write([]byte(`{"id":"` + ownVPCID + `","name":"main-vpc"}`))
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
				_, _ = w.Write([]byte(`{"zones":[{"id":"east","domain":"east.example."}]}`))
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

		j := planJob(t, `{"name":"net-dns","dns":{"zone_id":"east","name":"www","target":"192.0.2.1"}}`)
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
