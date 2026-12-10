// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/deployplan"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// computeProvisionMockCloud embeds a real HTTP CloudRuAdapter for CreateVM and
// DeleteFloatingIP (so secretsent and HTTP StatusError behave identically to
// production) while supplying deterministic discovery stubs.
type computeProvisionMockCloud struct {
	progressCloud
	httpAdapter *provision.CloudRuAdapter
	fip         *provision.FloatingIP
}

func (c *computeProvisionMockCloud) CreateFloatingIP(context.Context, provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	return c.fip, nil
}

func (c *computeProvisionMockCloud) GetFloatingIP(context.Context, string) (*provision.FloatingIP, error) {
	return c.fip, nil
}

func (c *computeProvisionMockCloud) DeleteFloatingIP(ctx context.Context, id, projectID string) error {
	return c.httpAdapter.DeleteFloatingIP(ctx, id, projectID)
}

func (c *computeProvisionMockCloud) CreateVM(ctx context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
	c.createReq = req
	return c.httpAdapter.CreateVM(ctx, req)
}

func (c *computeProvisionMockCloud) ListVMsInProject(context.Context, string) ([]*provision.VM, error) {
	return nil, nil
}

// HIGH-2: Even if an active deployment appears in state AFTER the pre-check
// (BoundDestroyTarget / recordedTarget) reads empty active state and BEFORE
// eng.Destroy acquires state.Lock, untargeted confirmed destroy refuses with
// USAGE (H15) naming the active VM and sends zero DeleteVM calls.
func TestDestroy_UntargetedConfirmedTOCTOUUnderStateLock(t *testing.T) {
	const (
		projectID = "00000000-0000-4000-8000-000000000001"
		vmID      = "00000000-0000-4000-8000-000000000099"
	)
	var deletes atomic.Int32
	dir := t.TempDir()
	statePath := state.DefaultPath(dir)
	cfg := config.Config{ProjectID: projectID, Region: "ru.AZ-1", KeyID: "test-key", Secret: "test-secret"}
	// Write a legacy destroyed record with a pending rule (ProjectID == "") so
	// BoundDestroyTarget verifies security-group ownership via Cloud after
	// reading state. On that cloud read, simulate a concurrent deploy writing
	// an active deployment before eng.Destroy acquires state.Lock.
	initialSF := &state.File{
		Deployments: []state.DeploymentRecord{{
			ID:     "vm-old-destroyed",
			VMID:   "vm-old-destroyed",
			VMName: "evo-old",
			Status: "destroyed",
			OpenedRules: []state.SGRule{{
				SecurityGroupID: "sg-1",
				ID:              "r-pending-1",
				Port:            "80/tcp",
			}},
			CreatedAt: time.Now().Add(-time.Hour),
			UpdatedAt: time.Now().Add(-time.Hour),
		}},
	}
	if err := state.Write(statePath, initialSF); err != nil {
		t.Fatal(err)
	}
	var injected atomic.Bool
	cloud := &deleteCountingCloud{
		vm:      &provision.VM{ID: vmID, Name: "evo-race", Status: "active"},
		deletes: &deletes,
		onListSG: func() {
			if injected.CompareAndSwap(false, true) {
				sf := &state.File{
					Deployments: []state.DeploymentRecord{{
						ID:        vmID,
						VMID:      vmID,
						VMName:    "evo-race",
						ProjectID: projectID,
						Status:    "running",
						CreatedAt: time.Now(),
						UpdatedAt: time.Now(),
					}},
				}
				_ = state.Write(statePath, sf)
			}
		},
	}
	r := New(func(map[string]any) (*engine.Engine, error) {
		return &engine.Engine{
			Config:   cfg,
			Auth:     staticToken{},
			Cloud:    cloud,
			StateDir: dir,
			Printer:  output.NewWithWriter(io.Discard, output.ModeText, false),
		}, nil
	})
	r.SetStateDir(dir)
	r.SetProjectBound()

	text, isErr := r.handlers["destroy"](context.Background(), map[string]any{"confirmed": true})
	if !injected.Load() {
		t.Fatal("TOCTOU injection hook did not fire")
	}
	if !isErr {
		t.Fatalf("destroy({confirmed:true}) succeeded across TOCTOU race: %s", text)
	}
	m := decode(t, text)
	if m["reason"] != clierrors.CodeUsage {
		t.Fatalf("reason = %v, want USAGE: %s", m["reason"], text)
	}
	if hint, _ := m["hint"].(string); !strings.Contains(hint, vmID) {
		t.Errorf("hint = %q, want target vm_id %s", hint, vmID)
	}
	if deletes.Load() != 0 {
		t.Fatalf("DeleteVM calls = %d, want 0", deletes.Load())
	}
}

type deleteCountingCloud struct {
	provision.CloudAPI
	vm       *provision.VM
	deletes  *atomic.Int32
	onListSG func()
}

func (c *deleteCountingCloud) SetToken(string) {}

func (c *deleteCountingCloud) ListSecurityGroups(context.Context, string) ([]*provision.SecurityGroup, error) {
	if c.onListSG != nil {
		c.onListSG()
	}
	return []*provision.SecurityGroup{{ID: "sg-1", Name: "default"}}, nil
}

func (c *deleteCountingCloud) ListVMsInProject(context.Context, string) ([]*provision.VM, error) {
	if c.vm == nil {
		return nil, nil
	}
	return []*provision.VM{c.vm}, nil
}

func (c *deleteCountingCloud) GetVM(_ context.Context, id string) (*provision.VM, error) {
	if c.vm != nil && c.vm.ID == id {
		return c.vm, nil
	}
	return nil, clierrors.New(clierrors.CodeVMNotFound, "not found", "")
}

func (c *deleteCountingCloud) DeleteVM(context.Context, string) error {
	c.deletes.Add(1)
	return nil
}

func (c *deleteCountingCloud) DeleteVMInProject(context.Context, string, string) error {
	c.deletes.Add(1)
	return nil
}

// M2: Full provision handler with real HTTP Compute adapter and secretsent:
// when POST /vms fails echoing a secret and DELETE /floating-ips fails,
// secretWriteAnswer keeps floating_ip_release_unconfirmed, validated
// floating_ip_id/floating_ip (marked _untrusted), static warning, and leaks no secret.
func TestProvision_FipLeftWithRealHTTPAdapterAndSecretSent(t *testing.T) {
	const (
		secretCanary = "SuperSecret-FipLeft-99!"
		fipID        = "fip-left-real-01"
		fipAddr      = "203.0.113.88"
	)
	var posts, cleanupAttempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/vms"):
			posts.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"message":"create failed with password ` + secretCanary + `"}`))
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/floating-ips/"):
			cleanupAttempts.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"message":"delete fip failed"}`))
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	adapter := provision.NewCloudRuAdapter(srv.Client(), srv.URL)
	adapter.Backoff = time.Millisecond
	cloud := &computeProvisionMockCloud{
		progressCloud: progressCloud{
			id:     faultID(0x72),
			fields: keyImageFields[2:3],
		},
		httpAdapter: adapter,
		fip:         &provision.FloatingIP{ID: fipID, IPAddress: fipAddr, State: "available"},
	}
	r, _ := fastRegistry(t, cloud, provisionCfg)
	text, isErr := r.handlers["provision"](context.Background(), map[string]any{
		"name":           "web",
		"image_metadata": map[string]any{"linux_password": secretCanary},
		"confirmed":      true,
	})
	if !isErr {
		t.Fatalf("expected error from provision: %s", text)
	}
	if strings.Contains(text, secretCanary) {
		t.Fatalf("provision leaked secret canary: %s", text)
	}
	if posts.Load() != 1 {
		t.Errorf("POST /vms count = %d, want 1", posts.Load())
	}
	if cleanupAttempts.Load() != 1 {
		t.Errorf("DELETE /floating-ips count = %d, want 1", cleanupAttempts.Load())
	}
	m := decode(t, text)
	if m["floating_ip_release_unconfirmed"] != true {
		t.Errorf("floating_ip_release_unconfirmed = %v, want true: %s", m["floating_ip_release_unconfirmed"], text)
	}
	if m["floating_ip_id"] != fipID || m["floating_ip"] != fipAddr {
		t.Errorf("floating_ip fields = (%v, %v), want (%s, %s): %s", m["floating_ip_id"], m["floating_ip"], fipID, fipAddr, text)
	}
	if warn, _ := m["warning"].(string); !strings.Contains(warn, "release_floating_ip") {
		t.Errorf("warning = %q, want static release_floating_ip warning: %s", warn, text)
	}
	marked := stringList(m["_untrusted"])
	for _, want := range []string{"floating_ip_id", "floating_ip"} {
		if !slices.Contains(marked, want) {
			t.Errorf("_untrusted = %v, missing %q: %s", marked, want, text)
		}
	}
}

// M3: Both provision and deploy_apply handlers preserve structured quota
// classification (details.cause="quota" and quotaHint) on HTTP 422
// organization_quota_exceeded even when secret metadata causes raw response
// bodies to be stripped, without leaking any secret or raw body.
func TestQuotaClassification_PreservedOnSecretVMCreateRefusals(t *testing.T) {
	const secretCanary = "SuperSecret-Quota422-77!"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/vms"):
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`[{"code":"organization_quota_exceeded","message":"quota hit for ` + secretCanary + `"}]`))
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/floating-ips/"):
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer srv.Close()

	adapter := provision.NewCloudRuAdapter(srv.Client(), srv.URL)
	adapter.Backoff = time.Millisecond

	t.Run("provision", func(t *testing.T) {
		cloud := &computeProvisionMockCloud{
			progressCloud: progressCloud{
				id:     faultID(0x73),
				fields: keyImageFields[2:3],
			},
			httpAdapter: adapter,
			fip:         &provision.FloatingIP{ID: "fip-q1", IPAddress: "203.0.113.89", State: "available"},
		}
		r, _ := fastRegistry(t, cloud, provisionCfg)
		text, isErr := r.handlers["provision"](context.Background(), map[string]any{
			"name":           "web",
			"image_metadata": map[string]any{"linux_password": secretCanary},
			"confirmed":      true,
		})
		if !isErr {
			t.Fatalf("expected error from provision on 422 quota: %s", text)
		}
		if strings.Contains(text, secretCanary) {
			t.Fatalf("provision leaked secret on 422 quota: %s", text)
		}
		m := decode(t, text)
		d, _ := m["details"].(map[string]any)
		if d["cause"] != "quota" {
			t.Errorf("provision details = %v, want cause=quota: %s", d, text)
		}
		if m["hint"] != quotaHint(false) {
			t.Errorf("provision hint = %q, want %q", m["hint"], quotaHint(false))
		}
	})

	t.Run("deploy_apply", func(t *testing.T) {
		dir := t.TempDir()
		plan := &deployplan.Plan{
			PlanID:             "plan-0123456789cd",
			ExpiresAt:          time.Now().Add(time.Hour),
			ProjectID:          provisionCfg.ProjectID,
			VM:                 deployplan.VMSpec{Name: "evo-quota-web"},
			Network:            deployplan.NetworkSpec{FloatingIP: true},
			MetaFields:         []string{"linux_password"},
			CallerMetaPassword: true,
			SensitiveFields:    []string{"linux_password"},
			SourceParams:       deployplan.Params{Meta: map[string]string{"linux_password": secretCanary}},
		}
		if err := deployplan.Save(dir, plan); err != nil {
			t.Fatal(err)
		}
		cloud := &computeProvisionMockCloud{
			progressCloud: progressCloud{
				id:     faultID(0x74),
				fields: keyImageFields[2:3],
			},
			httpAdapter: adapter,
			fip:         &provision.FloatingIP{ID: "fip-q2", IPAddress: "203.0.113.90", State: "available"},
		}
		r := New(func(map[string]any) (*engine.Engine, error) {
			return &engine.Engine{
				Config:   provisionCfg,
				Auth:     staticToken{},
				Cloud:    cloud,
				StateDir: dir,
				Printer:  output.NewWithWriter(io.Discard, output.ModeText, false),
			}, nil
		})
		r.SetStateDir(dir)
		text, isErr := r.handlers["deploy_apply"](context.Background(), map[string]any{
			"plan_id":   plan.PlanID,
			"confirmed": true,
		})
		if !isErr {
			t.Fatalf("expected error from deploy_apply on 422 quota: %s", text)
		}
		if strings.Contains(text, secretCanary) {
			t.Fatalf("deploy_apply leaked secret on 422 quota: %s", text)
		}
		m := decode(t, text)
		d, _ := m["details"].(map[string]any)
		if d["cause"] != "quota" {
			t.Errorf("deploy_apply details = %v, want cause=quota: %s", d, text)
		}
		if m["hint"] != quotaHint(false) {
			t.Errorf("deploy_apply hint = %q, want %q", m["hint"], quotaHint(false))
		}
	})
}

type pgUsersHTTPWorld struct {
	mu           sync.Mutex
	postStatus   int
	postBody     string
	listedUsers  []string
	postCount    int
	listAfterErr bool
}

func (w *pgUsersHTTPWorld) RoundTrip(r *http.Request) (*http.Response, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	rec := httptest.NewRecorder()
	rec.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/users"):
		w.postCount++
		rec.WriteHeader(w.postStatus)
		_, _ = io.WriteString(rec, w.postBody)
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/users"):
		var items []map[string]any
		if w.postCount > 0 || !w.listAfterErr {
			for _, u := range w.listedUsers {
				items = append(items, map[string]any{"name": u})
			}
		}
		b, _ := json.Marshal(map[string]any{"users": items})
		_, _ = rec.Write(b)
	default:
		_, _ = io.WriteString(rec, `{"id":"00000000-0000-4000-8000-0000000000e1","name":"pg-main","status":"READY","project_id":"p"}`)
	}
	return rec.Result(), nil
}

// M4 & LOW-3:
//   - M4: pg_user_create on HTTP 500 reports "outcome is unknown" (EN) / "Исход ... неизвестен" (RU)
//     in both JSON and CLI Caller.Err, preserves pgCreateOfExisting hint, and leaks no secret.
//   - LOW-3: pg_user_create on HTTP 408 with a username containing the quota phrase
//     ("will fail the same way") preserves pgCreateOfExisting hint (exact isQuotaHint).
func TestSecretWrite_PGUserCreateUnknownOutcomesAndExactQuotaHint(t *testing.T) {
	const (
		cluster      = "00000000-0000-4000-8000-0000000000e1"
		secretCanary = "PgPass!Secret999"
	)

	for _, tc := range []struct {
		lang        string
		wantUnknown string
		wantRefused string
		wantExists  string
	}{
		{i18n.EN, "outcome is unknown", "refused", "may have created it"},
		{i18n.RU, "Исход pg_user_create неизвестен", "Отказ pg_user_create", "мог создать этот вызов"},
	} {
		t.Run("500/"+tc.lang, func(t *testing.T) {
			prev := i18n.Lang()
			i18n.SetLang(tc.lang)
			t.Cleanup(func() { i18n.SetLang(prev) })

			w := &pgUsersHTTPWorld{
				postStatus:   http.StatusInternalServerError,
				postBody:     `{"message":"internal error for password ` + secretCanary + `"}`,
				listedUsers:  []string{"app"},
				listAfterErr: true,
			}
			r := dbaasRegistry(t, &fakeDbaas{}, "")
			bare := httpretry.DefaultBase
			httpretry.DefaultBase = w
			t.Cleanup(func() { httpretry.DefaultBase = bare })

			caller := &Caller{Err: clierrors.New(clierrors.CodeAPIError, "raw 500 echoing "+secretCanary, "")}
			ctx := WithCaller(context.Background(), caller)
			text, isErr := r.handlers["pg_user_create"](ctx, map[string]any{
				"cluster_id": cluster,
				"name":       "app",
				"password":   secretCanary,
				"confirmed":  true,
			})
			if !isErr {
				t.Fatalf("expected error on HTTP 500: %s", text)
			}
			if strings.Contains(text, secretCanary) {
				t.Fatalf("pg_user_create 500 leaked secret: %s", text)
			}
			m := decode(t, text)
			errMsg, _ := m["error"].(string)
			if !strings.Contains(errMsg, tc.wantUnknown) || strings.Contains(errMsg, tc.wantRefused) {
				t.Errorf("JSON error = %q, want %q and no %q", errMsg, tc.wantUnknown, tc.wantRefused)
			}
			hint, _ := m["hint"].(string)
			if !strings.Contains(hint, tc.wantExists) {
				t.Errorf("JSON hint = %q, want preserved pgCreateOfExisting (%q)", hint, tc.wantExists)
			}
			var ce *clierrors.CLIError
			if !errors.As(caller.Err, &ce) {
				t.Fatalf("Caller.Err = %T (%v), want *CLIError", caller.Err, caller.Err)
			}
			if !strings.Contains(ce.Message, tc.wantUnknown) || strings.Contains(ce.Message, tc.wantRefused) || strings.Contains(ce.Message+ce.Hint, secretCanary) {
				t.Errorf("Caller.Err = (msg=%q hint=%q), want %q and no secret", ce.Message, ce.Hint, tc.wantUnknown)
			}
		})
	}

	// LOW-3: HTTP 408 with a username literally equal to the old substring match.
	for _, user := range []string{"will fail the same way", "app"} {
		t.Run("408_exact_quota_hint/"+user, func(t *testing.T) {
			prev := i18n.Lang()
			i18n.SetLang(i18n.EN)
			t.Cleanup(func() { i18n.SetLang(prev) })

			w := &pgUsersHTTPWorld{
				postStatus:   http.StatusRequestTimeout,
				postBody:     `{"message":"timed out ` + secretCanary + `"}`,
				listedUsers:  []string{user},
				listAfterErr: true,
			}
			r := dbaasRegistry(t, &fakeDbaas{}, "")
			bare := httpretry.DefaultBase
			httpretry.DefaultBase = w
			t.Cleanup(func() { httpretry.DefaultBase = bare })

			text, isErr := r.handlers["pg_user_create"](context.Background(), map[string]any{
				"cluster_id": cluster,
				"name":       user,
				"password":   secretCanary,
				"confirmed":  true,
			})
			if !isErr {
				t.Fatalf("expected error on HTTP 408: %s", text)
			}
			m := decode(t, text)
			hint, _ := m["hint"].(string)
			if !strings.Contains(hint, "may have created it") {
				t.Errorf("pg_user_create(user=%q) 408 clobbered pgCreateOfExisting hint: %q", user, hint)
			}
		})
	}
}

// M5: secret_create on HTTP 408 runs one safe GET list read, never sends a
// second POST, and even when a secret with the same name appears in the list
// does NOT claim status="creating" / isErr=false (name match alone does not
// confirm this attempt created it).
func TestSecretCreate_HTTP408ReadsListAndNeverClaimsCreated(t *testing.T) {
	const secretCanary = "TopSecret-408-Canary!"
	var posts, gets atomic.Int32
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		switch {
		case req.Method == http.MethodPost && strings.Contains(req.URL.Path, "/v2/secret"):
			posts.Add(1)
			rec.WriteHeader(http.StatusRequestTimeout)
			_, _ = io.WriteString(rec, `{"message":"timeout echoing `+secretCanary+`"}`)
		case req.Method == http.MethodGet && strings.Contains(req.URL.Path, "/v2/secret"):
			n := gets.Add(1)
			// Pre-check before POST sees empty list; post-408 read sees a secret
			// with the same path (could belong to a concurrent actor).
			if n == 1 {
				_, _ = io.WriteString(rec, `{"secrets":[]}`)
			} else {
				_, _ = io.WriteString(rec, `{"secrets":[{"id":"00000000-0000-4000-8000-0000000000s1","path":"app/db","name":"app/db"}]}`)
			}
		default:
			_, _ = io.WriteString(rec, `{}`)
		}
		return rec.Result(), nil
	})
	bare := httpretry.DefaultBase
	httpretry.DefaultBase = rt
	t.Cleanup(func() { httpretry.DefaultBase = bare })

	dir := t.TempDir()
	r := New(func(map[string]any) (*engine.Engine, error) {
		return &engine.Engine{
			Config:   provisionCfg,
			Auth:     staticToken{},
			StateDir: dir,
			Printer:  output.NewWithWriter(io.Discard, output.ModeText, false),
		}, nil
	})
	r.SetStateDir(dir)
	text, isErr := r.handlers["secret_create"](context.Background(), map[string]any{
		"path":      "app/db",
		"value":     secretCanary,
		"confirmed": true,
	})
	if !isErr {
		t.Fatalf("secret_create on HTTP 408 must return error, never status=creating: %s", text)
	}
	if strings.Contains(text, secretCanary) {
		t.Fatalf("secret_create on HTTP 408 leaked secret: %s", text)
	}
	if posts.Load() != 1 {
		t.Errorf("POST /v2/secret count = %d, want 1 (must not retry POST)", posts.Load())
	}
	if gets.Load() < 2 {
		t.Errorf("GET /v2/secret count = %d, want >= 2 (pre-check + safe post-408 read)", gets.Load())
	}
	m := decode(t, text)
	if m["status"] == "creating" {
		t.Errorf("secret_create on HTTP 408 returned status=creating: %s", text)
	}
	if warn, _ := m["warning"].(string); !strings.Contains(warn, "408") || !strings.Contains(warn, "matching name alone") {
		t.Errorf("secret_create 408 warning = %q, want warning that 408 name match alone does not confirm creation: %s", warn, text)
	}
}

// LOW-4: errAnswer derives top-level http_status, access_denied, and internal
// API status strictly from the primary refusal (all[0]), never a secondary one.
func TestErrAnswer_MultiRefusalPrimaryStatusAndAccessDenied(t *testing.T) {
	usageErr := clierrors.New(clierrors.CodeUsage, "bad argument", "fix argument")
	err403 := clierrors.Wrap(clierrors.CodeAuthFailed, "forbidden", "check IAM", &provision.StatusError{Status: http.StatusForbidden})

	t.Run("usage_primary_403_secondary", func(t *testing.T) {
		raw := errAnswer(clierrors.Refusals{usageErr, err403}, nil)
		m := decode(t, raw)
		if m["reason"] != clierrors.CodeUsage {
			t.Errorf("reason = %v, want USAGE", m["reason"])
		}
		if _, ok := m["access_denied"]; ok {
			t.Errorf("secondary 403 leaked access_denied onto primary USAGE: %s", raw)
		}
		if _, ok := m["http_status"]; ok {
			t.Errorf("secondary 403 leaked http_status onto primary USAGE: %s", raw)
		}
		if _, ok := m[apiStatusField]; ok {
			t.Errorf("secondary 403 leaked %s onto primary USAGE: %s", apiStatusField, raw)
		}
		refusals, _ := m["refusals"].([]any)
		if len(refusals) != 2 {
			t.Errorf("refusals len = %d, want 2: %s", len(refusals), raw)
		}
	})

	t.Run("403_primary_usage_secondary", func(t *testing.T) {
		raw := errAnswer(clierrors.Refusals{err403, usageErr}, nil)
		m := decode(t, raw)
		if m["reason"] != clierrors.CodeAuthFailed {
			t.Errorf("reason = %v, want AUTH_FAILED", m["reason"])
		}
		if m["access_denied"] != true || m["http_status"] != float64(403) {
			t.Errorf("primary 403 missing access_denied/http_status: %s", raw)
		}
		if m[apiStatusField] != float64(403) {
			t.Errorf("primary 403 missing %s=403: %s", apiStatusField, raw)
		}
		refusals, _ := m["refusals"].([]any)
		if len(refusals) != 2 {
			t.Errorf("refusals len = %d, want 2: %s", len(refusals), raw)
		}
	})
}

// LOW-5: When doctor runs with an active project and an unsettled pending
// intent references a VM access receipt, that receipt path is shown once
// (not duplicated between "pending operation" and "VM access").
func TestDoctor_ActiveProjectReceiptNotDuplicatedBetweenPendingAndVMAccess(t *testing.T) {
	faultToolsIsolate(t)
	setDiagnosticProbe(t, reachableProbe())
	r := ownerRegistry(t, &ownerFake{}, false, ownProject)
	root, _ := r.stateDir()
	eng, err := r.newEngine(nil)
	if err != nil {
		t.Fatal(err)
	}
	const (
		receipt   = "f00000000000000000000000000000aa"
		operation = "00000000000000aa"
	)
	wantPath := config.VMAccessPath(receipt)
	in := intent.Intent{
		ID:             operation,
		Tool:           "provision",
		ProjectID:      ownProject,
		Name:           "unsettled-vm-not-listed",
		Ended:          true,
		Key:            eng.Maker(),
		KeyFingerprint: makerFingerprint(eng),
	}
	writeDiagnosticIntent(t, intent.Dir(root), in)
	sf := &state.File{}
	sf.NoteVMAccess(receipt, ownProject, "unsettled-vm-not-listed", operation, eng.Maker())
	if err := state.Write(state.DefaultPath(root), sf); err != nil {
		t.Fatal(err)
	}

	checks, hasAccess := r.doctorRecords(context.Background(), root, eng, ownProject)
	if !hasAccess {
		t.Fatalf("doctorRecords hasAccess = false, want true: %+v", checks)
	}
	hits := 0
	for _, c := range checks {
		if strings.Contains(c.Detail, wantPath) {
			hits++
		}
	}
	if hits != 1 {
		t.Fatalf("checks mentioning receipt %s = %d, want 1 (no duplicate between pending operation and VM access): %+v", wantPath, hits, checks)
	}
}
