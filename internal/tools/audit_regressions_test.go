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
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/deploy"
	"github.com/shatim-ops/evo-cli/internal/deployplan"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
	"github.com/shatim-ops/evo-cli/internal/verify"
	"github.com/shatim-ops/evo-cli/internal/vmstage"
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
// when POST /vms is definitely refused (HTTP 422) echoing a secret and
// DELETE /floating-ips fails, secretWriteAnswer keeps
// floating_ip_release_unconfirmed, validated floating_ip_id/floating_ip
// (marked _untrusted), static warning, and leaks no secret.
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
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"message":"create rejected with password ` + secretCanary + `"}`))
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
	text, isErr := withTestApproval(r.handlers["provision"])(context.Background(), map[string]any{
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
	var vmPosts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/vms"):
			vmPosts.Add(1)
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
		beforePosts := vmPosts.Load()
		cloud := &computeProvisionMockCloud{
			progressCloud: progressCloud{
				id:     faultID(0x73),
				fields: keyImageFields[2:3],
			},
			httpAdapter: adapter,
			fip:         &provision.FloatingIP{ID: "fip-q1", IPAddress: "203.0.113.89", State: "available"},
		}
		r, _ := fastRegistry(t, cloud, provisionCfg)
		text, isErr := withTestApproval(r.handlers["provision"])(context.Background(), map[string]any{
			"name":           "web",
			"image_metadata": map[string]any{"linux_password": secretCanary},
			"confirmed":      true,
		})
		if !isErr {
			t.Fatalf("expected error from provision on 422 quota: %s", text)
		}
		if vmPosts.Load() != beforePosts+1 {
			t.Fatalf("provision POST /vms delta = %d, want 1", vmPosts.Load()-beforePosts)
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

	// Portable across macOS, Linux and Windows: verified owner-supplied
	// password in MetaStatic needs no local password file, so deploy_apply
	// always reaches HTTP 422 and exercises structured quota classification.
	t.Run("deploy_apply", func(t *testing.T) {
		beforePosts := vmPosts.Load()
		dir := t.TempDir()
		plan := &deployplan.Plan{
			PlanID:             "plan-0123456789cd",
			ExpiresAt:          time.Now().Add(time.Hour),
			ProjectID:          provisionCfg.ProjectID,
			VM:                 deployplan.VMSpec{Name: "evo-quota-web"},
			Network:            deployplan.NetworkSpec{FloatingIP: true},
			MetaSchemaVerified: true,
			CallerMetaPassword: true,
			MetaStatic:         map[string]string{"linux_password": secretCanary},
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
		if vmPosts.Load() != beforePosts+1 {
			t.Fatalf("deploy_apply POST /vms delta = %d, want 1 (must reach HTTP 422 on all OSes): %s", vmPosts.Load()-beforePosts, text)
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

	// Separate verification of Windows safe refusal when a plan needs a local
	// password file (unverified schema / generated password).
	t.Run("deploy_apply_unverified_password_safe_refusal_on_windows", func(t *testing.T) {
		beforePosts := vmPosts.Load()
		dir := t.TempDir()
		plan := &deployplan.Plan{
			PlanID:             "plan-0123456789ce",
			ExpiresAt:          time.Now().Add(time.Hour),
			ProjectID:          provisionCfg.ProjectID,
			VM:                 deployplan.VMSpec{Name: "evo-win-safe"},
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
				id:     faultID(0x75),
				fields: keyImageFields[2:3],
			},
			httpAdapter: adapter,
			fip:         &provision.FloatingIP{ID: "fip-q3", IPAddress: "203.0.113.91", State: "available"},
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
			t.Fatalf("expected error from deploy_apply: %s", text)
		}
		if strings.Contains(text, secretCanary) {
			t.Fatalf("deploy_apply leaked secret: %s", text)
		}
		m := decode(t, text)
		if !config.VMAccessSupported() {
			if m["reason"] != clierrors.CodeConfigInvalid {
				t.Errorf("windows safe refusal reason = %v, want CONFIG_INVALID: %s", m["reason"], text)
			}
			if vmPosts.Load() != beforePosts {
				t.Errorf("windows safe refusal sent POST /vms (%d), want 0", vmPosts.Load()-beforePosts)
			}
			return
		}
		d, _ := m["details"].(map[string]any)
		if d["cause"] != "quota" {
			t.Errorf("unix deploy_apply details = %v, want cause=quota: %s", d, text)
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

	// Settled pending operation in the active project with remaining VM access
	// receipt: warning check "VM access" is preserved, path appears once, and
	// access_file_note is emitted in the doctor answer.
	t.Run("settled_active_project", func(t *testing.T) {
		faultToolsIsolate(t)
		setDiagnosticProbe(t, reachableProbe())
		r2 := ownerRegistry(t, &ownerFake{}, false, ownProject)
		root2, _ := r2.stateDir()
		eng2, err := r2.newEngine(nil)
		if err != nil {
			t.Fatal(err)
		}
		const (
			settledReceipt = "f00000000000000000000000000000ab"
			settledOp      = "00000000000000ab"
		)
		wantSettledPath := config.VMAccessPath(settledReceipt)
		vmName := stringArg(ownerObject(resMine), "name")
		in2 := intent.Intent{
			ID:             settledOp,
			Tool:           "provision",
			ProjectID:      ownProject,
			Name:           vmName,
			Ended:          true,
			Key:            eng2.Maker(),
			KeyFingerprint: makerFingerprint(eng2),
		}
		writeDiagnosticIntent(t, intent.Dir(root2), in2)
		sf2 := &state.File{}
		sf2.NoteVMAccess(settledReceipt, ownProject, vmName, settledOp, eng2.Maker())
		if err := state.Write(state.DefaultPath(root2), sf2); err != nil {
			t.Fatal(err)
		}
		raw, isErr := r2.handlers["doctor"](context.Background(), nil)
		if isErr {
			t.Fatalf("doctor returned error: %s", raw)
		}
		if count := strings.Count(raw, wantSettledPath); count != 1 {
			t.Fatalf("settled active-project doctor mentions %s %d times, want 1: %s", wantSettledPath, count, raw)
		}
		m := decode(t, raw)
		if note, _ := m["access_file_note"].(string); note == "" {
			t.Fatalf("settled active-project doctor missing access_file_note: %s", raw)
		}
		var ans struct{ Checks []DoctorCheck }
		if err := json.Unmarshal([]byte(raw), &ans); err != nil {
			t.Fatal(err)
		}
		var hasOK, hasWarnAccess bool
		for _, c := range ans.Checks {
			if c.Name == "pending operation" && c.Status == CheckOK {
				hasOK = true
			}
			if c.Name == "VM access" && c.Status == CheckWarn && strings.Contains(c.Detail, wantSettledPath) {
				hasWarnAccess = true
			}
		}
		if !hasOK || !hasWarnAccess {
			t.Fatalf("expected CheckOK pending operation and CheckWarn VM access with path: %s", raw)
		}
	})
}

// MEDIUM 5: doctor reports unresolved Engine.Deploy attempts and their held
// floating IP with operator guidance.
func TestDoctor_PendingEngineDeployAttemptShowsHeldFIP(t *testing.T) {
	faultToolsIsolate(t)
	setDiagnosticProbe(t, reachableProbe())
	r := ownerRegistry(t, &ownerFake{}, false, ownProject)
	root, _ := r.stateDir()
	eng, err := r.newEngine(nil)
	if err != nil {
		t.Fatal(err)
	}
	sf := &state.File{Version: state.CurrentVersion}
	sf.NoteEngineDeployAttempt(state.EngineDeployAttempt{
		ProjectID:    ownProject,
		VMName:       "evo-held-app",
		Description:  "evo-vm-held-408",
		FloatingIPID: "fip-held-408",
		FloatingIP:   "203.0.113.108",
		StartedAt:    time.Now().Add(-30 * time.Minute),
	}, eng.Maker())
	if err := state.Write(state.DefaultPath(root), sf); err != nil {
		t.Fatal(err)
	}
	raw, isErr := r.handlers["doctor"](context.Background(), nil)
	if isErr {
		t.Fatalf("doctor returned error: %s", raw)
	}
	var ans struct{ Checks []DoctorCheck }
	if err := json.Unmarshal([]byte(raw), &ans); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range ans.Checks {
		if c.Name == "pending deploy attempt" && c.Status == CheckWarn &&
			strings.Contains(c.Detail, "evo-vm-held-408") &&
			strings.Contains(c.Detail, "fip-held-408") &&
			strings.Contains(c.Detail, "203.0.113.108") &&
			strings.Contains(c.Detail, "evo cleanup resolve") {
			found = true
		}
	}
	if !found {
		t.Fatalf("doctor missing pending deploy attempt warning with held FIP: %s", raw)
	}
}

type noopToolsDeployer struct {
	mu       sync.Mutex
	connects int
	uploads  int
	stages   map[string]vmstage.Stage
}

func (d *noopToolsDeployer) Connect(context.Context, string, int, string, []byte, string) error {
	d.mu.Lock()
	d.connects++
	d.mu.Unlock()
	return nil
}
func (d *noopToolsDeployer) Upload(context.Context, []deploy.FileEntry) error {
	d.mu.Lock()
	d.uploads++
	d.mu.Unlock()
	return nil
}
func (d *noopToolsDeployer) Exec(context.Context, string) (string, error) {
	return "Docker Compose version v2.24.0", nil
}
func (d *noopToolsDeployer) ExecStream(context.Context, string, io.Writer, io.Writer) error {
	return nil
}
func (d *noopToolsDeployer) Start(_ context.Context, name, input, _ string) (bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.stages == nil {
		d.stages = map[string]vmstage.Stage{}
	}
	d.stages[name] = vmstage.Stage{State: "done", Input: input}
	return true, nil
}
func (d *noopToolsDeployer) Read(_ context.Context, name string) (vmstage.Stage, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if st, ok := d.stages[name]; ok {
		return st, nil
	}
	return vmstage.Stage{State: "absent"}, nil
}
func (d *noopToolsDeployer) HostKeyFingerprint() string { return "SHA256:test" }
func (d *noopToolsDeployer) Close() error               { return nil }

func noopToolsProbe(_ context.Context, _ string, ports []int, _ time.Duration) []verify.ProbeResult {
	res := make([]verify.ProbeResult, len(ports))
	for i, p := range ports {
		res[i] = verify.ProbeResult{Port: p, StatusCode: 200, Healthy: true, Protocol: "http"}
	}
	return res
}

type late408MCPCloud struct {
	progressCloud
	vm          *provision.VM
	fip         *provision.FloatingIP
	createCalls int
	fipCreates  int
	addedRules  int
	fipGets     int
	vmGets      int
}

func (c *late408MCPCloud) ListVMsInProject(context.Context, string) ([]*provision.VM, error) {
	if c.vm == nil {
		return nil, nil
	}
	cp := *c.vm
	return []*provision.VM{&cp}, nil
}
func (c *late408MCPCloud) GetVM(_ context.Context, id string) (*provision.VM, error) {
	c.vmGets++
	return &provision.VM{ID: id, Name: c.vm.Name, Status: "active", PublicIP: c.fip.IPAddress, CreatedAt: c.vm.CreatedAt}, nil
}
func (c *late408MCPCloud) GetVMDetail(_ context.Context, id string) (*provision.VMDetail, error) {
	iface := provision.VMInterface{
		ID:        "iface-1",
		IPAddress: "10.0.0.10",
		Primary:   true,
		State:     "created",
	}
	if c.fip != nil {
		iface.FloatingIP = &provision.IfaceFloatingIP{
			ID:        c.fip.ID,
			IPAddress: c.fip.IPAddress,
			State:     "in_use",
		}
	}
	name := ""
	if c.vm != nil {
		name = c.vm.Name
	}
	return &provision.VMDetail{
		ID:         id,
		Name:       name,
		State:      "active",
		Interfaces: []provision.VMInterface{iface},
	}, nil
}
func (c *late408MCPCloud) GetFloatingIP(context.Context, string) (*provision.FloatingIP, error) {
	c.fipGets++
	cp := *c.fip
	cp.State = "in_use"
	return &cp, nil
}
func (c *late408MCPCloud) CreateVM(context.Context, provision.CreateVMRequest) (*provision.VM, error) {
	c.createCalls++
	return nil, errors.New("must not create duplicate VM")
}
func (c *late408MCPCloud) CreateFloatingIP(context.Context, provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	c.fipCreates++
	return nil, errors.New("must not create duplicate FIP")
}
func (c *late408MCPCloud) ListSecurityGroups(context.Context, string) ([]*provision.SecurityGroup, error) {
	return []*provision.SecurityGroup{{ID: "sg-1", Name: "default"}}, nil
}
func (c *late408MCPCloud) GetSecurityGroup(context.Context, string) (*provision.SecurityGroup, error) {
	return &provision.SecurityGroup{ID: "sg-1", Name: "default"}, nil
}
func (c *late408MCPCloud) AddSecurityGroupRule(_ context.Context, _, _ string, r provision.SGRule) (*provision.SGRule, error) {
	c.addedRules++
	r.ID = "rule-1"
	return &r, nil
}

// MEDIUM 1: MCP deploy preview and confirmed execution resolve the exact same
// VM UUID after late visibility following HTTP 408, with a read-only preview
// and full standard completion stages on execution.
func TestMCPDeploy_LateVisible408_PreviewAndExecutionShareSameUUID(t *testing.T) {
	const (
		vmID   = "00000000-0000-4000-8000-000000000408"
		marker = "evo-vm-mcp-408"
	)
	dir := t.TempDir()
	composeFile := filepath.Join(dir, "docker-compose.yml")
	if err := os.WriteFile(composeFile, []byte("services:\n  web:\n    image: nginx:alpine\n    ports:\n      - \"8080:80\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := provisionCfg
	cfg.ProjectName = "app"
	cfg.ComposeFile = composeFile
	cfg.ImageID = "img-1"
	cfg.Region = "az-1"

	cloud := &late408MCPCloud{
		progressCloud: progressCloud{id: vmID},
		vm: &provision.VM{
			ID:                  vmID,
			Name:                "evo-app",
			Status:              "active",
			PublicIP:            "203.0.113.148",
			CreatedAt:           time.Now().Add(-time.Minute),
			CreationDescription: marker,
		},
		fip: &provision.FloatingIP{ID: "fip-mcp-408", IPAddress: "203.0.113.148", State: "in_use", VM: json.RawMessage(`{"id":"` + vmID + `"}`)},
	}
	dep := &noopToolsDeployer{}
	newEng := func(map[string]any) (*engine.Engine, error) {
		return &engine.Engine{
			Config:    cfg,
			Auth:      staticToken{},
			Cloud:     cloud,
			Deployer:  dep,
			Probe:     noopToolsProbe,
			StateDir:  dir,
			SSHKeyPEM: []byte("fake-key"),
			SSHPubKey: "ssh-ed25519 AAAA",
			Printer:   output.NewWithWriter(io.Discard, output.ModeText, false),
			Timings:   engine.Timings{VMPollInterval: time.Millisecond, FIPPollInterval: time.Millisecond, SettleDelay: time.Millisecond, VerifyTimeout: time.Millisecond},
		}, nil
	}
	sf := &state.File{Version: state.CurrentVersion}
	sf.NoteEngineDeployAttempt(state.EngineDeployAttempt{
		ProjectID:         cfg.ProjectID,
		VMName:            "evo-app",
		Description:       marker,
		FloatingIPID:      cloud.fip.ID,
		FloatingIP:        cloud.fip.IPAddress,
		SSHUser:           "ubuntu",
		Region:            cfg.Region,
		SecurityGroupID:   "sg-1",
		SecurityGroupName: "default",
		StartedAt:         time.Now().Add(-2 * time.Minute),
	}, state.NewMaker("", cfg.KeyID))
	statePath := state.DefaultPath(dir)
	if err := state.Write(statePath, sf); err != nil {
		t.Fatal(err)
	}
	beforeBytes, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}

	r := New(newEng)
	r.SetStateDir(dir)

	// 1. MCP preview (unconfirmed): must report update=true with the exact VM UUID
	// and leave state.json byte-for-byte untouched with 0 SSH/uploads/mutations.
	prevText, prevErr := r.handlers["deploy"](context.Background(), map[string]any{})
	if !prevErr {
		t.Fatalf("expected confirmation_required from unconfirmed deploy: %s", prevText)
	}
	prev := decode(t, prevText)
	if prev["status"] != "confirmation_required" || prev["update"] != true || prev["vm_id"] != vmID {
		t.Fatalf("MCP preview = %s, want confirmation_required update=true vm_id=%s", prevText, vmID)
	}
	afterPreviewBytes, _ := os.ReadFile(statePath)
	if !bytes.Equal(beforeBytes, afterPreviewBytes) {
		t.Fatalf("MCP preview modified state.json")
	}
	if dep.connects != 0 || dep.uploads != 0 || cloud.createCalls != 0 || cloud.fipCreates != 0 || cloud.addedRules != 0 {
		t.Fatalf("MCP preview mutated resources: connects=%d uploads=%d creates=%d fips=%d rules=%d",
			dep.connects, dep.uploads, cloud.createCalls, cloud.fipCreates, cloud.addedRules)
	}

	// 2. Confirmed MCP execution: reconciles the exact same UUID, checks FIP,
	// opens SG ports, connects SSH, uploads Compose, and creates 0 duplicates.
	execText, execErr := r.handlers["deploy"](context.Background(), map[string]any{"confirmed": true})
	if execErr {
		t.Fatalf("confirmed deploy failed: %s", execText)
	}
	execAns := decode(t, execText)
	if execAns["status"] != "ok" || execAns["vm_id"] != vmID {
		t.Fatalf("confirmed deploy answer = %s, want status=ok vm_id=%s", execText, vmID)
	}
	if cloud.createCalls != 0 || cloud.fipCreates != 0 {
		t.Fatalf("duplicate creates: vm=%d fip=%d", cloud.createCalls, cloud.fipCreates)
	}
	if cloud.fipGets == 0 || cloud.addedRules == 0 || dep.connects == 0 || dep.uploads == 0 {
		t.Fatalf("expected full completion stages: fipGets=%d addedRules=%d connects=%d uploads=%d",
			cloud.fipGets, cloud.addedRules, dep.connects, dep.uploads)
	}
}

// M7 (direct Registry): A failed delete by vm_id must NOT clear the preview
// pin before deletion is confirmed.
func TestDestroy_DirectRegistryFailedDeleteKeepsPinUntilConfirmed(t *testing.T) {
	const (
		vmA = "00000000-0000-4000-8000-0000000000e1"
		vmB = "00000000-0000-4000-8000-0000000000e2"
	)
	var mu sync.Mutex
	vms := []*provision.VM{{ID: vmA, Name: "web", Status: "active", CreatedAt: time.Now().Add(-time.Hour)}}
	delErr := errors.New("backend 500")
	var deleted []string
	cloud := &pinRetryCloud{
		listFn: func() []*provision.VM {
			mu.Lock()
			defer mu.Unlock()
			out := make([]*provision.VM, len(vms))
			copy(out, vms)
			return out
		},
		deleteFn: func(id string) error {
			mu.Lock()
			defer mu.Unlock()
			if delErr != nil {
				return delErr
			}
			deleted = append(deleted, id)
			return nil
		},
	}
	r, _ := fastRegistry(t, cloud, provisionCfg)

	// 1. Preview by name pins vmA.
	pText, pErr := r.handlers["destroy"](context.Background(), map[string]any{"name": "web"})
	if !pErr || decode(t, pText)["status"] != "confirmation_required" {
		t.Fatalf("preview = %s", pText)
	}
	// 2. Delete by vm_id fails with 500 -> pin must NOT be cleared.
	fText, fErr := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmA, "confirmed": true})
	if !fErr {
		t.Fatalf("expected failed delete on 500, got %s", fText)
	}
	// 3. Name swaps to vmB; retry by name must still be refused with USAGE.
	mu.Lock()
	delErr = nil
	vms = []*provision.VM{
		{ID: vmA, Name: "web-old", Status: "active", CreatedAt: time.Now().Add(-time.Hour)},
		{ID: vmB, Name: "web", Status: "active", CreatedAt: time.Now()},
	}
	mu.Unlock()
	rText, rErr := r.handlers["destroy"](context.Background(), map[string]any{"name": "web", "confirmed": true})
	if !rErr || decode(t, rText)["reason"] != clierrors.CodeUsage {
		t.Fatalf("retry by name after failed delete = %s, want USAGE", rText)
	}
	if len(deleted) != 0 {
		t.Fatalf("unexpected deletes: %v", deleted)
	}
}

type pinRetryCloud struct {
	progressCloud
	listFn   func() []*provision.VM
	deleteFn func(string) error
}

func (c *pinRetryCloud) ListVMsInProject(context.Context, string) ([]*provision.VM, error) {
	return c.listFn(), nil
}
func (c *pinRetryCloud) GetVM(_ context.Context, id string) (*provision.VM, error) {
	for _, v := range c.listFn() {
		if v.ID == id {
			return v, nil
		}
	}
	return nil, clierrors.New(clierrors.CodeVMNotFound, "not found", "")
}
func (c *pinRetryCloud) GetVMDetail(ctx context.Context, id string) (*provision.VMDetail, error) {
	v, err := c.GetVM(ctx, id)
	if err != nil {
		return nil, err
	}
	return &provision.VMDetail{ID: v.ID, Name: v.Name, State: v.Status}, nil
}
func (c *pinRetryCloud) DeleteVMInProject(_ context.Context, id, _ string) error {
	return c.deleteFn(id)
}
func (c *pinRetryCloud) DeleteVM(_ context.Context, id string) error {
	return c.deleteFn(id)
}
func (*pinRetryCloud) ListInterfaces(context.Context, string) ([]*provision.Interface, error) {
	return nil, nil
}
func (*pinRetryCloud) ListSecurityGroups(context.Context, string) ([]*provision.SecurityGroup, error) {
	return nil, nil
}

type provisionMatrixCloud struct {
	progressCloud
	createErr error
	listFn    func(req provision.CreateVMRequest) ([]*provision.VM, error)
	fip       *provision.FloatingIP
	delFIPs   []string
}

func (c *provisionMatrixCloud) CreateFloatingIP(context.Context, provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	return c.fip, nil
}
func (c *provisionMatrixCloud) GetFloatingIP(context.Context, string) (*provision.FloatingIP, error) {
	return c.fip, nil
}
func (c *provisionMatrixCloud) DeleteFloatingIP(_ context.Context, id, _ string) error {
	c.delFIPs = append(c.delFIPs, id)
	return nil
}
func (c *provisionMatrixCloud) CreateVM(_ context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
	c.createReq = req
	return nil, c.createErr
}
func (c *provisionMatrixCloud) ListVMsInProject(context.Context, string) ([]*provision.VM, error) {
	return c.listFn(c.createReq)
}

// Adjacent inherited risk (Item 10): For every unknown CreateVM outcome
// (HTTP 408, HTTP 5xx, connection drop) x (found, not yet visible, list error),
// provision must NEVER release the boot FIP while the VM's fate is unproven.
func TestProvision_UnknownCreateOutcomeMatrix_NeverReleasesBootFIP(t *testing.T) {
	const secretCanary = "SuperSecret-Matrix-10!"
	causes := []struct {
		name string
		err  error
	}{
		{"408", clierrors.Wrap(clierrors.CodeAPIError, "request timed out", "", &provision.StatusError{Status: http.StatusRequestTimeout})},
		{"500", clierrors.Wrap(clierrors.CodeAPIError, "server error", "", &provision.StatusError{Status: http.StatusInternalServerError})},
		{"drop", errors.New("connection reset by peer")},
	}
	visibilities := []string{"found", "not_yet_visible", "list_error"}

	for _, c := range causes {
		for _, vis := range visibilities {
			t.Run(c.name+"_"+vis, func(t *testing.T) {
				cloud := &provisionMatrixCloud{
					progressCloud: progressCloud{
						id:     faultID(0x76),
						fields: keyImageFields[2:3],
					},
					createErr: c.err,
					fip:       &provision.FloatingIP{ID: "fip-prov-mat", IPAddress: "203.0.113.199", State: "available"},
					listFn: func(req provision.CreateVMRequest) ([]*provision.VM, error) {
						if req.Description == "" {
							return nil, nil
						}
						switch vis {
						case "found":
							return []*provision.VM{{
								ID:                  "vm-prov-mat-found",
								Name:                req.Name,
								CreatedAt:           time.Now(),
								CreationDescription: req.Description,
							}}, nil
						case "list_error":
							return nil, errors.New("list failed")
						default:
							return nil, nil
						}
					},
				}
				r, dir := fastRegistry(t, cloud, provisionCfg)
				text, isErr := withTestApproval(r.handlers["provision"])(context.Background(), map[string]any{
					"name":           "web",
					"image_metadata": map[string]any{"linux_password": secretCanary},
					"confirmed":      true,
				})
				if !isErr {
					t.Fatalf("expected error for %s/%s: %s", c.name, vis, text)
				}
				if strings.Contains(text, secretCanary) {
					t.Fatalf("leaked secret on %s/%s: %s", c.name, vis, text)
				}
				if len(cloud.delFIPs) != 0 {
					t.Fatalf("provision released boot FIP on unknown outcome %s/%s: %v", c.name, vis, cloud.delFIPs)
				}
				m := decode(t, text)
				if vis == "found" {
					if m["vm_id"] != "vm-prov-mat-found" {
						t.Fatalf("found VM missing vm_id: %s", text)
					}
					sf, err := state.Read(state.DefaultPath(dir))
					if err != nil || sf.FindDeployment("vm-prov-mat-found") == nil || sf.FindDeployment("vm-prov-mat-found").FloatingIPID != "fip-prov-mat" {
						t.Fatalf("found VM not recorded with fip-prov-mat: sf=%+v err=%v", sf, err)
					}
				} else {
					if m["floating_ip_id"] != "fip-prov-mat" || m["floating_ip"] != "203.0.113.199" {
						t.Fatalf("unknown outcome missing retained FIP info: %s", text)
					}
				}
			})
		}
	}
}
