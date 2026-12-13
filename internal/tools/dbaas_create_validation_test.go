// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

func TestPGCreate_NonPositiveArgsRefusedBeforeNetwork(t *testing.T) {
	t.Cleanup(func() { i18n.SetLang(i18n.EN) })
	for _, lang := range []string{i18n.EN, i18n.RU} {
		t.Run(lang, func(t *testing.T) {
			i18n.SetLang(lang)
			var engineCalls atomic.Int32
			r := New(func(map[string]any) (*engine.Engine, error) {
				engineCalls.Add(1)
				return nil, errors.New("must not call cloud")
			})
			r.SetStateDir(t.TempDir())
			for _, tc := range []struct {
				label     string
				args      map[string]any
				wantArg   string
				forbidden []string
			}{
				{"cpu negative", map[string]any{"name": "pgneg", "cpu": float64(-7), "ram": float64(4)}, "cpu", []string{"-7"}},
				{"cpu zero", map[string]any{"name": "pgzero", "cpu": float64(0), "ram": float64(4)}, "cpu", nil},
				{"ram zero", map[string]any{"name": "pgram0", "cpu": float64(2), "ram": float64(0)}, "ram", nil},
				{"ram negative", map[string]any{"name": "pgramneg", "cpu": float64(2), "ram": float64(-4)}, "ram", []string{"-4"}},
				{"instances zero", map[string]any{"name": "pginst0", "instances": float64(0)}, "instances", nil},
				{"instances negative", map[string]any{"name": "pginstneg", "instances": float64(-2)}, "instances", []string{"-2"}},
				{"storage_gb zero", map[string]any{"name": "pgst0", "storage_gb": float64(0)}, "storage_gb", nil},
				{"storage_gb negative", map[string]any{"name": "pgstneg", "storage_gb": float64(-10)}, "storage_gb", []string{"-10"}},
			} {
				m, text, isErr := callNamed(t, r, "pg_create", tc.args)
				if !isErr {
					t.Fatalf("%s: expected USAGE error, got: %s", tc.label, text)
				}
				wantReason(t, tc.label, m, text, clierrors.CodeUsage)
				if !strings.Contains(text, tc.wantArg) {
					t.Errorf("%s: refusal must name %q: %s", tc.label, tc.wantArg, text)
				}
				for _, tok := range tc.forbidden {
					if strings.Contains(text, tok) {
						t.Errorf("%s: refusal echoed %q: %s", tc.label, tok, text)
					}
				}
				// Direct planner call (e.g. from stackCost) must also refuse before cloud.
				if _, err := r.planPgCreate(context.Background(), tc.args); err == nil {
					t.Errorf("%s: direct planPgCreate did not refuse", tc.label)
				} else {
					var ce *clierrors.CLIError
					if !errors.As(err, &ce) || ce.Code != clierrors.CodeUsage {
						t.Errorf("%s: direct planPgCreate err = %v, want USAGE", tc.label, err)
					}
				}
			}
			if n := engineCalls.Load(); n != 0 {
				t.Errorf("pg_create built engine %d times for invalid numeric args, want 0", n)
			}
		})
	}
}

func TestRedisCreate_NonPositiveArgsRefusedBeforeNetworkAndOmittedDefaults(t *testing.T) {
	t.Cleanup(func() { i18n.SetLang(i18n.EN) })
	for _, lang := range []string{i18n.EN, i18n.RU} {
		t.Run(lang, func(t *testing.T) {
			i18n.SetLang(lang)
			var engineCalls atomic.Int32
			r := New(func(map[string]any) (*engine.Engine, error) {
				engineCalls.Add(1)
				return nil, errors.New("must not call cloud")
			})
			r.SetStateDir(t.TempDir())
			for _, tc := range []struct {
				label     string
				args      map[string]any
				wantArg   string
				forbidden []string
			}{
				{"ram zero", map[string]any{"name": "rz", "cpu": float64(1), "ram": float64(0)}, "ram", nil},
				{"ram negative", map[string]any{"name": "rz", "cpu": float64(2), "ram": float64(-4)}, "ram", []string{"-4"}},
				{"cpu zero", map[string]any{"name": "rz", "cpu": float64(0), "ram": float64(4)}, "cpu", nil},
				{"cpu negative", map[string]any{"name": "rz", "cpu": float64(-1), "ram": float64(4)}, "cpu", []string{"-1"}},
				{"shards zero", map[string]any{"name": "rz", "shards": float64(0)}, "shards", nil},
				{"shards negative", map[string]any{"name": "rz", "shards": float64(-3)}, "shards", []string{"-3"}},
				{"replicas zero default MASTER_REPLICA", map[string]any{"name": "rz", "replicas": float64(0)}, "replicas", nil},
				{"replicas negative", map[string]any{"name": "rz", "replicas": float64(-1)}, "replicas", []string{"-1"}},
				{"storage_gb zero", map[string]any{"name": "rz", "storage_gb": float64(0)}, "storage_gb", nil},
				{"storage_gb negative", map[string]any{"name": "rz", "storage_gb": float64(-10)}, "storage_gb", []string{"-10"}},
			} {
				m, text, isErr := callNamed(t, r, "redis_create", tc.args)
				if !isErr {
					t.Fatalf("%s: expected USAGE error, got: %s", tc.label, text)
				}
				if m["status"] == "confirmation_required" {
					t.Fatalf("%s: built preview instead of refusing: %s", tc.label, text)
				}
				wantReason(t, tc.label, m, text, clierrors.CodeUsage)
				if !strings.Contains(text, tc.wantArg) {
					t.Errorf("%s: refusal must name %q: %s", tc.label, tc.wantArg, text)
				}
				for _, tok := range tc.forbidden {
					if strings.Contains(text, tok) {
						t.Errorf("%s: refusal echoed %q: %s", tc.label, tok, text)
					}
				}
			}
			if n := engineCalls.Load(); n != 0 {
				t.Errorf("redis_create built engine %d times for invalid numeric args, want 0", n)
			}
		})
	}

	// Omitted cpu/ram/shards/replicas/storage_gb preserves default spec selection and builds preview.
	f := &fakeDbaas{}
	r := dbaasRegistry(t, f, "")
	m, text, _ := callNamed(t, r, "redis_create", map[string]any{"name": "rz-default"})
	if m["status"] != "confirmation_required" {
		t.Fatalf("redis_create with omitted optional args: text=%s", text)
	}
	will, _ := m["will_create"].(map[string]any)
	if will["cpu"] != float64(2) || will["memory_gb"] != float64(4) {
		t.Errorf("redis_create default spec mismatch: will_create=%v", will)
	}

	// STANDALONE explicitly allows replicas=0.
	m, text, _ = callNamed(t, r, "redis_create", map[string]any{"name": "rz-sa", "type": "STANDALONE", "replicas": float64(0)})
	if m["status"] != "confirmation_required" {
		t.Fatalf("redis_create STANDALONE replicas=0: text=%s", text)
	}
}

func TestKafkaCreate_NonPositiveArgsRefusedBeforeNetworkAndOmittedDefaults(t *testing.T) {
	t.Cleanup(func() { i18n.SetLang(i18n.EN) })
	for _, lang := range []string{i18n.EN, i18n.RU} {
		t.Run(lang, func(t *testing.T) {
			i18n.SetLang(lang)
			var engineCalls atomic.Int32
			r := New(func(map[string]any) (*engine.Engine, error) {
				engineCalls.Add(1)
				return nil, errors.New("must not call cloud")
			})
			r.SetStateDir(t.TempDir())
			for _, tc := range []struct {
				label     string
				args      map[string]any
				wantArg   string
				forbidden []string
			}{
				{"cpu zero", map[string]any{"name": "kz", "cpu": float64(0), "ram": float64(4)}, "cpu", nil},
				{"cpu negative", map[string]any{"name": "kz", "cpu": float64(-7), "ram": float64(4)}, "cpu", []string{"-7"}},
				{"ram zero", map[string]any{"name": "kz", "cpu": float64(2), "ram": float64(0)}, "ram", nil},
				{"ram negative", map[string]any{"name": "kz", "cpu": float64(2), "ram": float64(-4)}, "ram", []string{"-4"}},
				{"brokers zero", map[string]any{"name": "kz", "brokers": float64(0)}, "brokers", nil},
				{"brokers negative", map[string]any{"name": "kz", "brokers": float64(-3)}, "brokers", []string{"-3"}},
				{"storage_gib zero", map[string]any{"name": "kz", "storage_gib": float64(0)}, "storage_gib", nil},
				{"storage_gib negative", map[string]any{"name": "kz", "storage_gib": float64(-10)}, "storage_gib", []string{"-10"}},
			} {
				m, text, isErr := callNamed(t, r, "kafka_create", tc.args)
				if !isErr {
					t.Fatalf("%s: expected USAGE error, got: %s", tc.label, text)
				}
				if m["status"] == "confirmation_required" {
					t.Fatalf("%s: built preview instead of refusing: %s", tc.label, text)
				}
				wantReason(t, tc.label, m, text, clierrors.CodeUsage)
				if !strings.Contains(text, tc.wantArg) {
					t.Errorf("%s: refusal must name %q: %s", tc.label, tc.wantArg, text)
				}
				for _, tok := range tc.forbidden {
					if strings.Contains(text, tok) {
						t.Errorf("%s: refusal echoed %q: %s", tc.label, tok, text)
					}
				}
			}
			if n := engineCalls.Load(); n != 0 {
				t.Errorf("kafka_create built engine %d times for invalid numeric args, want 0", n)
			}
		})
	}

	// Omitted cpu/ram/brokers/storage_gib preserves default selection and builds preview.
	f := &fakeDbaas{}
	r := dbaasRegistry(t, f, "")
	m, text, _ := callNamed(t, r, "kafka_create", map[string]any{"name": "kz-default"})
	if m["status"] != "confirmation_required" {
		t.Fatalf("kafka_create with omitted optional args: text=%s", text)
	}
}

// Cloud.ru /api/v1/backups returns nested resource:{resource_id, resource_type}.
// backup_list extracts those fields via backupRow and doctor closes the pending
// backup_create receipt once state=="created".
func TestDoctor_BackupListRealResourceObjectClosesIntent(t *testing.T) {
	t.Setenv(config.EnvConfigDir, t.TempDir())
	root := t.TempDir()
	const vmID = "00000000-0000-4000-8000-0000000000bb"
	const backupID = "00000000-0000-4000-8000-0000000000cc"

	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		if req.Method == http.MethodGet && req.URL.Path == "/api/v1/backups" {
			_, _ = rec.WriteString(`{"items":[{"id":"` + backupID + `","name":"bak408","state":"created","type":"manual","size":1024,"created_at":"2026-12-12T00:00:00Z","resource":{"resource_id":"` + vmID + `","resource_type":"virtual_machine","resource_exists":true,"resource_state":{"name":"web"}}}],"total":1}`)
			return rec.Result(), nil
		}
		rec.WriteHeader(http.StatusNotFound)
		_, _ = rec.WriteString(`{"message":"not found"}`)
		return rec.Result(), nil
	})
	old := httpretry.DefaultBase
	httpretry.DefaultBase = rt
	t.Cleanup(func() { httpretry.DefaultBase = old })

	cloud := provision.NewCloudRuAdapter(&http.Client{Transport: rt}, "")
	cloud.SetToken("fake-token")
	eng := &engine.Engine{
		Config:   config.Config{ProjectID: raProject, KeyID: "k", Secret: "s"},
		Auth:     staticToken{},
		Cloud:    cloud,
		Printer:  output.NewWithWriter(ioDiscard{}, output.ModeText, false),
		StateDir: root,
	}
	r := New(func(map[string]any) (*engine.Engine, error) { return eng, nil })
	r.SetStateDir(root)

	// Confirm backup_list exposes resource_id and resource_type extracted from resource.{...}.
	m, text, isErr := callNamed(t, r, "backup_list", nil)
	if isErr {
		t.Fatalf("backup_list failed: %s", text)
	}
	raw, _ := json.Marshal(m["backups"])
	if !strings.Contains(string(raw), vmID) || !strings.Contains(string(raw), `"virtual_machine"`) {
		t.Fatalf("backup_list missing resource_id/resource_type: %s", raw)
	}

	dir := intent.Dir(root)
	in, err := intent.Open(dir, intent.Intent{Tool: "backup_create", Name: "bak408", Target: "vm_id=" + vmID, ProjectID: raProject})
	if err != nil {
		t.Fatal(err)
	}
	checks := r.doctorRecords(context.Background(), root, eng, raProject)
	var pending *DoctorCheck
	for i := range checks {
		if checks[i].Name == "pending operation" {
			pending = &checks[i]
			break
		}
	}
	if pending == nil || pending.Status != CheckOK {
		t.Fatalf("doctor did not close backup_create intent: %+v", checks)
	}
	if got := len(intent.Pending(dir)); got != 0 {
		t.Errorf("pending intents = %d, want 0", got)
	}
	j, err := history.ReadAll(history.DirOf(dir), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(j.Lines) != 1 || j.Lines[0].IntentID != in.ID || j.Lines[0].Outcome != history.Found || j.Lines[0].ResourceID != backupID {
		t.Errorf("journal = %+v, want Found %s", j.Lines, backupID)
	}
}

// R4: All 7 non-positive / invalid-shape scenarios across stack_plan, k8s_create
// and redis_create (with a subnet name) must refuse with USAGE before any HTTP
// call, preview or persisted job, while omitted fields keep defaults and
// STANDALONE with replicas=0 remains valid.
func TestR4_NonPositiveAndShapeValidationBeforeNetworkAndConsent(t *testing.T) {
	t.Run("stack_plan refuses non-positive params with 0 HTTP and 0 saved jobs", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			manifest map[string]any
			wantArg  string
			forbid   []string
		}{
			{
				name:     "postgres.cpu=-7",
				manifest: map[string]any{"name": "app", "postgres": map[string]any{"name": "db", "cpu": float64(-7)}},
				wantArg:  "manifest.postgres.cpu",
				forbid:   []string{"-7"},
			},
			{
				name:     "redis.ram=0",
				manifest: map[string]any{"name": "app", "redis": map[string]any{"name": "rd", "ram": float64(0)}},
				wantArg:  "manifest.redis.ram",
			},
			{
				name:     "kafka.brokers=0",
				manifest: map[string]any{"name": "app", "kafka": map[string]any{"name": "kf", "brokers": float64(0)}},
				wantArg:  "manifest.kafka.brokers",
			},
			{
				name:     "redis.replicas=0 default type",
				manifest: map[string]any{"name": "app", "redis": map[string]any{"name": "rd", "replicas": float64(0)}},
				wantArg:  "manifest.redis",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				home := stackHome(t)
				var httpCalls atomic.Int32
				r := apiFakeRegistry(t, &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
					httpCalls.Add(1)
					return false
				}})
				m, text, isErr := callNamed(t, r, "stack_plan", map[string]any{"manifest": tc.manifest})
				if !isErr {
					t.Fatalf("expected USAGE error, got: %s", text)
				}
				wantReason(t, tc.name, m, text, clierrors.CodeUsage)
				if !strings.Contains(text, tc.wantArg) {
					t.Errorf("error must name %q: %s", tc.wantArg, text)
				}
				for _, tok := range tc.forbid {
					if strings.Contains(text, tok) {
						t.Errorf("error leaked %q: %s", tok, text)
					}
				}
				if m["job_id"] != nil {
					t.Errorf("refused stack_plan returned job_id=%v", m["job_id"])
				}
				if n := httpCalls.Load(); n != 0 {
					t.Errorf("refused stack_plan sent %d HTTP requests, want 0", n)
				}
				if entries, err := os.ReadDir(filepath.Join(home, ".evo", "stack-jobs")); err == nil && len(entries) != 0 {
					t.Errorf("refused stack_plan saved %d job file(s), want 0", len(entries))
				}
			})
		}
	})

	t.Run("stack_plan positive controls: omitted defaults and STANDALONE replicas=0", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			manifest map[string]any
		}{
			{
				name: "omitted optional numeric fields",
				manifest: map[string]any{
					"name":     "app",
					"postgres": map[string]any{"name": "db"},
					"kafka":    map[string]any{"name": "kf"},
					"redis":    map[string]any{"name": "rd"},
					"k8s":      map[string]any{"name": "k8s-app"},
				},
			},
			{
				name: "STANDALONE redis with replicas=0",
				manifest: map[string]any{
					"name":  "app",
					"redis": map[string]any{"name": "rd", "type": "STANDALONE", "replicas": float64(0)},
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				stackHome(t)
				r := apiFakeRegistry(t, &apiFake{})
				m, text, isErr := callNamed(t, r, "stack_plan", map[string]any{"manifest": tc.manifest})
				if isErr || m["status"] != "planned" || m["job_id"] == nil {
					t.Fatalf("%s: want planned job, got isErr=%v: %s", tc.name, isErr, text)
				}
			})
		}
	})

	t.Run("k8s_create refuses cpu=-7 and ram_gb=0 with 0 HTTP and 0 preview", func(t *testing.T) {
		var engineCalls atomic.Int32
		r := New(func(map[string]any) (*engine.Engine, error) {
			engineCalls.Add(1)
			return nil, errors.New("unexpected engine creation")
		})
		r.SetStateDir(t.TempDir())
		for _, tc := range []struct {
			label   string
			args    map[string]any
			wantArg string
			forbid  []string
		}{
			{"cpu=-7", map[string]any{"name": "k8s-test", "cpu": float64(-7)}, "cpu", []string{"-7"}},
			{"ram_gb=0", map[string]any{"name": "k8s-test", "ram_gb": float64(0)}, "ram_gb", nil},
		} {
			m, text, isErr := callNamed(t, r, "k8s_create", tc.args)
			if !isErr {
				t.Fatalf("%s: expected USAGE error, got: %s", tc.label, text)
			}
			if m["status"] == "confirmation_required" {
				t.Fatalf("%s: built preview instead of refusing: %s", tc.label, text)
			}
			wantReason(t, tc.label, m, text, clierrors.CodeUsage)
			if !strings.Contains(text, tc.wantArg) {
				t.Errorf("%s: refusal must name %q: %s", tc.label, tc.wantArg, text)
			}
			for _, tok := range tc.forbid {
				if strings.Contains(text, tok) {
					t.Errorf("%s: refusal echoed %q: %s", tc.label, tok, text)
				}
			}
		}
		if n := engineCalls.Load(); n != 0 {
			t.Errorf("k8s_create built engine %d times for invalid numeric args, want 0", n)
		}
	})

	t.Run("redis_create replicas=0 with subnet name refuses before subnet resolution (0 HTTP)", func(t *testing.T) {
		var engineCalls atomic.Int32
		r := New(func(map[string]any) (*engine.Engine, error) {
			engineCalls.Add(1)
			return nil, errors.New("unexpected engine creation / subnet lookup")
		})
		r.SetStateDir(t.TempDir())
		m, text, isErr := callNamed(t, r, "redis_create", map[string]any{
			"name":      "rd",
			"replicas":  float64(0),
			"subnet_id": "main",
		})
		if !isErr {
			t.Fatalf("expected USAGE error, got: %s", text)
		}
		if m["status"] == "confirmation_required" {
			t.Fatalf("built preview instead of refusing: %s", text)
		}
		wantReason(t, "redis_create replicas=0 with subnet name", m, text, clierrors.CodeUsage)
		if !strings.Contains(text, "replicas") {
			t.Errorf("refusal must name replicas: %s", text)
		}
		if n := engineCalls.Load(); n != 0 {
			t.Errorf("redis_create built engine %d times before redisShape refusal, want 0", n)
		}

		// Positive control: STANDALONE with replicas=0 and subnet name passes static validation and builds preview.
		f := &fakeDbaas{}
		rOK := dbaasRegistry(t, f, "")
		mOK, textOK, _ := callNamed(t, rOK, "redis_create", map[string]any{
			"name":      "rd-sa",
			"type":      "STANDALONE",
			"replicas":  float64(0),
			"subnet_id": "sn-1",
		})
		if mOK["status"] != "confirmation_required" {
			t.Fatalf("STANDALONE redis_create with replicas=0 and subnet name must reach preview, got: %s", textOK)
		}
	})
}

// R4 (audit R2): Conflicting case-variants of the same logical manifest section
// or field must be rejected with USAGE before decoding (0 HTTP, 0 saved jobs),
// while non-conflicting case-variants, omitted fields and explicit 0 values
// validate through the single canonical representation and shared validators.
func TestR4_StackPlanCaseFoldConflictsAndValidCaseVariants(t *testing.T) {
	t.Run("conflicting case-variants refuse with USAGE, 0 HTTP and 0 saved jobs", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			manifest map[string]any
			wantPath string
			forbid   []string
		}{
			{
				name: "kafka + Kafka with brokers=-1",
				manifest: map[string]any{
					"name":  "app",
					"kafka": map[string]any{"name": "kf"},
					"Kafka": map[string]any{"brokers": float64(-1)},
				},
				wantPath: "manifest.kafka",
				forbid:   []string{"-1"},
			},
			{
				name: "redis + Redis with replicas=-1",
				manifest: map[string]any{
					"name":  "app",
					"redis": map[string]any{"name": "rd"},
					"Redis": map[string]any{"replicas": float64(-1)},
				},
				wantPath: "manifest.redis",
				forbid:   []string{"-1"},
			},
			{
				name: "k8s + K8s with master_count=2",
				manifest: map[string]any{
					"name": "app",
					"k8s":  map[string]any{"name": "k8s-app"},
					"K8s":  map[string]any{"master_count": float64(2)},
				},
				wantPath: "manifest.k8s",
			},
			{
				name: "postgres + Postgres with cpu=-7",
				manifest: map[string]any{
					"name":     "app",
					"postgres": map[string]any{"name": "db"},
					"Postgres": map[string]any{"cpu": float64(-7)},
				},
				wantPath: "manifest.postgres",
				forbid:   []string{"-7"},
			},
			{
				name: "nested cpu + CPU inside postgres",
				manifest: map[string]any{
					"name":     "app",
					"postgres": map[string]any{"name": "db", "cpu": float64(2), "CPU": float64(-7)},
				},
				wantPath: "manifest.postgres.cpu",
				forbid:   []string{"-7"},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				home := stackHome(t)
				var httpCalls atomic.Int32
				r := apiFakeRegistry(t, &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
					httpCalls.Add(1)
					return false
				}})
				m, text, isErr := callNamed(t, r, "stack_plan", map[string]any{"manifest": tc.manifest})
				if !isErr {
					t.Fatalf("expected USAGE error, got: %s", text)
				}
				wantReason(t, tc.name, m, text, clierrors.CodeUsage)
				if !strings.Contains(text, tc.wantPath) {
					t.Errorf("error must name %q: %s", tc.wantPath, text)
				}
				for _, tok := range tc.forbid {
					if strings.Contains(text, tok) {
						t.Errorf("error leaked %q: %s", tok, text)
					}
				}
				if m["job_id"] != nil {
					t.Errorf("refused manifest returned job_id=%v", m["job_id"])
				}
				if n := httpCalls.Load(); n != 0 {
					t.Errorf("refused manifest sent %d HTTP requests, want 0", n)
				}
				if entries, err := os.ReadDir(filepath.Join(home, ".evo", "stack-jobs")); err == nil && len(entries) != 0 {
					t.Errorf("refused manifest saved %d job file(s), want 0", len(entries))
				}
			})
		}
	})

	t.Run("non-conflicting case-variants validate explicit 0 and invalid values with USAGE", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			manifest map[string]any
		}{
			{
				name:     "Postgres CPU=0",
				manifest: map[string]any{"Name": "app", "Postgres": map[string]any{"Name": "db", "CPU": float64(0)}},
			},
			{
				name:     "Kafka Brokers=0",
				manifest: map[string]any{"Name": "app", "Kafka": map[string]any{"Name": "kf", "Brokers": float64(0)}},
			},
			{
				name:     "Redis Replicas=0 default type",
				manifest: map[string]any{"Name": "app", "Redis": map[string]any{"Name": "rd", "Replicas": float64(0)}},
			},
			{
				name:     "K8s Master_Count=2",
				manifest: map[string]any{"Name": "app", "K8s": map[string]any{"Name": "k8s-app", "Master_Count": float64(2)}},
			},
			{
				name:     "K8s Master_Count=0",
				manifest: map[string]any{"Name": "app", "K8s": map[string]any{"Name": "k8s-app", "Master_Count": float64(0)}},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				home := stackHome(t)
				var httpCalls atomic.Int32
				r := apiFakeRegistry(t, &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
					httpCalls.Add(1)
					return false
				}})
				m, text, isErr := callNamed(t, r, "stack_plan", map[string]any{"manifest": tc.manifest})
				if !isErr {
					t.Fatalf("%s: expected USAGE error, got: %s", tc.name, text)
				}
				wantReason(t, tc.name, m, text, clierrors.CodeUsage)
				if m["job_id"] != nil || httpCalls.Load() != 0 {
					t.Errorf("%s: job_id=%v http=%d, want nil and 0", tc.name, m["job_id"], httpCalls.Load())
				}
				if entries, err := os.ReadDir(filepath.Join(home, ".evo", "stack-jobs")); err == nil && len(entries) != 0 {
					t.Errorf("%s: saved %d job file(s), want 0", tc.name, len(entries))
				}
			})
		}
	})

	t.Run("non-conflicting case-variants with valid values and omitted params plan cleanly", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			manifest map[string]any
		}{
			{
				name: "valid mixed-case sections with explicit values",
				manifest: map[string]any{
					"Name":     "app",
					"Postgres": map[string]any{"Name": "db", "CPU": float64(2)},
					"Kafka":    map[string]any{"Name": "kf", "Brokers": float64(3)},
					"Redis":    map[string]any{"Name": "rd", "Type": "STANDALONE", "Replicas": float64(0)},
					"K8s":      map[string]any{"Name": "k8s-app", "Master_Count": float64(3)},
				},
			},
			{
				name: "mixed-case sections with omitted optional params",
				manifest: map[string]any{
					"Name":     "app",
					"Postgres": map[string]any{"Name": "db"},
					"K8s":      map[string]any{"Name": "k8s-app"},
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				stackHome(t)
				r := apiFakeRegistry(t, &apiFake{})
				m, text, isErr := callNamed(t, r, "stack_plan", map[string]any{"manifest": tc.manifest})
				if isErr || m["status"] != "planned" || m["job_id"] == nil {
					t.Fatalf("%s: want planned job, got isErr=%v: %s", tc.name, isErr, text)
				}
			})
		}
	})
}
