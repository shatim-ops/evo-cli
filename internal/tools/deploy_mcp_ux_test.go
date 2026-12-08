// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/deployplan"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/secretsent"
	"github.com/shatim-ops/evo-cli/internal/stack"
	"github.com/shatim-ops/evo-cli/internal/state"
)

func TestDeployCard_ExplainsHTTPCheckVsStatus(t *testing.T) {
	cliCard, ok := GroupCard("deploy")
	if !ok {
		t.Fatal("missing deploy group card")
	}
	for _, want := range []string{"`status`", "HTTP", "`evo verify`", "public IP"} {
		if !strings.Contains(cliCard, want) {
			t.Errorf("CLI deploy card omits %q:\n%s", want, cliCard)
		}
	}

	r := New(nil)
	tl, ok := r.Lookup("agent_skill")
	if !ok {
		t.Fatal("missing agent_skill tool")
	}
	raw, isErr := tl.Handler(context.Background(), map[string]any{"group": "deploy"})
	if isErr {
		t.Fatalf("agent_skill(deploy) failed: %s", raw)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatal(err)
	}
	mcpCard, _ := m["skill"].(string)
	for _, want := range []string{"`status`", "HTTP", "MCP has no HTTP probe tool", "public IP"} {
		if !strings.Contains(mcpCard, want) {
			t.Errorf("MCP deploy card omits %q:\n%s", want, mcpCard)
		}
	}
	if strings.Contains(mcpCard, "`evo verify`") {
		t.Errorf("MCP deploy card must not contain terminal command pointer `evo verify`:\n%s", mcpCard)
	}
}

func TestAccessFileCards_InstructNotToReadPasswordFiles(t *testing.T) {
	for _, group := range []string{"vm", "deploy", "stack"} {
		cliCard, ok := GroupCard(group)
		if !ok {
			t.Fatalf("missing card for %s", group)
		}
		if !strings.Contains(cliCard, "do not read the password file") {
			t.Errorf("%s CLI card does not tell agent not to read password file:\n%s", group, cliCard)
		}
		mcpCard, ok := groupCard(group, false, nil, false)
		if !ok {
			t.Fatalf("missing MCP card for %s", group)
		}
		if !strings.Contains(mcpCard, "do not read the password file") {
			t.Errorf("%s MCP card does not tell agent not to read password file:\n%s", group, mcpCard)
		}
	}
}

func TestAccessFileHint_TellsAgentNotToReadContents(t *testing.T) {
	const fakeID = "0123456789abcdef0123456789abcdef"
	fakePath := config.VMAccessPath(fakeID)
	if fakePath == "" {
		t.Fatal("config.VMAccessPath returned empty for valid synthetic ID")
	}

	for _, tc := range []struct {
		lang       string
		wantGive   string
		wantNoRead string
	}{
		{i18n.EN, "give this path to the person", "do not read"},
		{i18n.RU, "передайте этот путь человеку", "не читайте"},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			prev := i18n.Lang()
			i18n.SetLang(tc.lang)
			t.Cleanup(func() { i18n.SetLang(prev) })

			// 1. provisionAccess.note() (used by provision, provisionCreating, deploy_apply).
			note := (provisionAccess{fileID: fakeID}).note()
			if !strings.Contains(note, tc.wantGive) || !strings.Contains(note, tc.wantNoRead) {
				t.Errorf("provisionAccess.note() = %q, want %q and %q", note, tc.wantGive, tc.wantNoRead)
			}

			// 2. errAnswer with accessFileError (e.g., appliedPlan repeat) AND
			// errAnswer with access.fields (plain CLIError, e.g., deploy_apply
			// VM error/stopped or provision interrupted/receipt write failed).
			for _, sub := range []struct {
				label string
				raw   string
			}{
				{
					label: "accessFileError",
					raw:   errAnswer(&accessFileError{err: errors.New("plan already applied"), path: fakePath}, nil),
				},
				{
					label: "access_fields_CLIError",
					raw:   errAnswer(clierrors.New(clierrors.CodeVMProvisionFailed, "VM is in error state", ""), (provisionAccess{fileID: fakeID}).fields(map[string]any{"vm_id": "vm-1"})),
				},
			} {
				var errObj map[string]any
				if err := json.Unmarshal([]byte(sub.raw), &errObj); err != nil {
					t.Fatal(err)
				}
				if errObj["access_file"] != fakePath {
					t.Errorf("%s access_file = %v, want %q", sub.label, errObj["access_file"], fakePath)
				}
				if n, _ := errObj["note"].(string); !strings.Contains(n, tc.wantGive) || !strings.Contains(n, tc.wantNoRead) {
					t.Errorf("%s note = %q, want %q and %q", sub.label, n, tc.wantGive, tc.wantNoRead)
				}
			}

			// 3. fipLeftAnswer with access_file.
			rawFIP := fipLeftAnswer(errors.New("create failed"), nil, nil, fakeID)
			var fipObj map[string]any
			if err := json.Unmarshal([]byte(rawFIP), &fipObj); err != nil {
				t.Fatal(err)
			}
			if fipObj["access_file"] != fakePath {
				t.Errorf("fipLeftAnswer access_file = %v, want %q", fipObj["access_file"], fakePath)
			}
			if n, _ := fipObj["note"].(string); !strings.Contains(n, tc.wantGive) || !strings.Contains(n, tc.wantNoRead) {
				t.Errorf("fipLeftAnswer note = %q, want %q and %q", n, tc.wantGive, tc.wantNoRead)
			}

			// 4. provisionNoPublicIP with access_file separates pure static
			// instruction into note (outside cloud-interpolated message).
			rawPartial := provisionNoPublicIP(map[string]any{"access_file": fakePath}, "vm-1", "fip-1", errors.New("attach failed"))
			var partialObj map[string]any
			if err := json.Unmarshal([]byte(rawPartial), &partialObj); err != nil {
				t.Fatal(err)
			}
			if n, _ := partialObj["note"].(string); !strings.Contains(n, tc.wantGive) || !strings.Contains(n, tc.wantNoRead) {
				t.Errorf("provisionNoPublicIP note = %q, want %q and %q", n, tc.wantGive, tc.wantNoRead)
			}
			if msg, _ := partialObj["message"].(string); strings.Contains(msg, tc.wantNoRead) {
				t.Errorf("provisionNoPublicIP message should not mix static access_file note into cloud-interpolated prose: %q", msg)
			}

			// 5. doctor / pendingAccessHint note (unbound and bound).
			for _, bound := range []bool{false, true} {
				reg := &Registry{projectBound: bound}
				locNote := reg.provisionAccessNote(state.VMAccessLocation{Name: "web", Path: fakePath})
				if !strings.Contains(locNote, fakePath) || !strings.Contains(locNote, tc.wantGive) || !strings.Contains(locNote, tc.wantNoRead) {
					t.Errorf("provisionAccessNote(bound=%v) = %q, want path, %q and %q", bound, locNote, tc.wantGive, tc.wantNoRead)
				}
			}

			// 6. stack.Job.Compact with synthetic VMAccess entry.
			job := &stack.Job{
				ID:     "job-1",
				Status: "done",
				VMAccess: map[string]stack.VMAccess{
					"vm": {ID: fakeID, Owner: "owner-1"},
				},
			}
			compact := job.Compact(false, "owner-1")
			files, _ := compact["access_files"].(map[string]string)
			if files["vm"] != fakePath {
				t.Errorf("stack Compact access_files = %v, want %q", files, fakePath)
			}
			afNote, _ := compact["access_files_note"].(string)
			if !strings.Contains(afNote, tc.wantNoRead) {
				t.Errorf("stack Compact access_files_note = %q, want %q", afNote, tc.wantNoRead)
			}
		})
	}
}

func TestDeploy422_HiddenDetailsHintConsistentInJSONAndText(t *testing.T) {
	const canarySecret = "S3cr3t-Canary-422-Value"

	for _, tc := range []struct {
		lang       string
		wantHidden string
		wantNoRep  string
	}{
		{i18n.EN, "the service's details are hidden", "Do not repeat the same call unchanged"},
		{i18n.RU, "детали ответа сервиса скрыты", "Не повторяйте тот же вызов без изменений"},
	} {
		t.Run(tc.lang+"/secret_422", func(t *testing.T) {
			prev := i18n.Lang()
			i18n.SetLang(tc.lang)
			t.Cleanup(func() { i18n.SetLang(prev) })

			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = w.Write([]byte(`{"code":"validation_error","message":"bad metadata: ` + canarySecret + `"}`))
			}))
			defer srv.Close()

			adapter := provision.NewCloudRuAdapter(srv.Client(), srv.URL)
			ctx := secretsent.Watch(context.Background())
			caller := &Caller{}
			ctx = WithCaller(ctx, caller)

			_, createErr := adapter.CreateVM(ctx, provision.CreateVMRequest{
				ProjectID:      "p1",
				Name:           "evo-demo",
				SecretMetadata: true,
				ImageMetadata:  map[string]string{"linux_password": canarySecret},
			})
			if createErr == nil {
				t.Fatal("CreateVM succeeded, want 422 error")
			}
			if gotCalls := calls.Load(); gotCalls != 1 {
				t.Errorf("HTTP 422 was retried: calls = %d, want 1", gotCalls)
			}
			if !secretsent.Sent(ctx) {
				t.Fatal("expected secretsent mark on SecretMetadata request")
			}

			raw := failed(ctx, createErr, nil)
			got := secretWriteAnswer(ctx, "deploy", map[string]any{"confirmed": true}, raw, true)
			got = withoutAPIStatus(got)

			// Neither JSON nor CLI Caller.Err may leak the canary secret.
			if strings.Contains(got, canarySecret) {
				t.Fatalf("JSON answer leaked canary secret: %s", got)
			}
			var m map[string]any
			if err := json.Unmarshal([]byte(got), &m); err != nil {
				t.Fatal(err)
			}
			if m["reason"] != clierrors.CodeAPIError {
				t.Errorf("JSON reason = %v, want API_ERROR", m["reason"])
			}
			hint, _ := m["hint"].(string)
			if provision.IsRejectedSeeMessageHint(hint) {
				t.Errorf("JSON hint %q contradicts hidden error details", hint)
			}
			if !strings.Contains(hint, tc.wantHidden) || !strings.Contains(hint, tc.wantNoRep) {
				t.Errorf("JSON hint = %q, want %q and %q", hint, tc.wantHidden, tc.wantNoRep)
			}

			// Verify CLI text error (Caller.Err) matches JSON and hides the secret.
			var ce *clierrors.CLIError
			if !errors.As(caller.Err, &ce) {
				t.Fatalf("Caller.Err = %T (%v), want *CLIError", caller.Err, caller.Err)
			}
			if strings.Contains(ce.Error()+ce.Hint, canarySecret) {
				t.Fatalf("CLI Caller.Err leaked canary secret: msg=%q hint=%q", ce.Message, ce.Hint)
			}
			if ce.Code != clierrors.CodeAPIError {
				t.Errorf("CLI Caller.Err code = %q, want API_ERROR", ce.Code)
			}
			if provision.IsRejectedSeeMessageHint(ce.Hint) {
				t.Errorf("CLI Caller.Err hint %q contradicts hidden error details", ce.Hint)
			}
			if ce.Hint != hint {
				t.Errorf("CLI hint %q != JSON hint %q", ce.Hint, hint)
			}
		})

		t.Run(tc.lang+"/secret_422_quota_preserves_quota_hint", func(t *testing.T) {
			prev := i18n.Lang()
			i18n.SetLang(tc.lang)
			t.Cleanup(func() { i18n.SetLang(prev) })

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = w.Write([]byte(`[{"code":"organization_quota_exceeded","message":"quota exceeded: ` + canarySecret + `"}]`))
			}))
			defer srv.Close()

			adapter := provision.NewCloudRuAdapter(srv.Client(), srv.URL)
			ctx := secretsent.Watch(context.Background())
			_, createErr := adapter.CreateVM(ctx, provision.CreateVMRequest{
				ProjectID:      "p1",
				Name:           "evo-demo",
				SecretMetadata: true,
			})
			raw := errAnswer(createErr, nil)
			got := withoutAPIStatus(secretWriteAnswer(ctx, "deploy", map[string]any{"confirmed": true}, raw, true))
			if strings.Contains(got, canarySecret) {
				t.Fatalf("quota 422 leaked canary secret: %s", got)
			}
			var m map[string]any
			if err := json.Unmarshal([]byte(got), &m); err != nil {
				t.Fatal(err)
			}
			details, _ := m["details"].(map[string]any)
			if details["cause"] != "quota" {
				t.Errorf("quota 422 details.cause = %v, want quota", details["cause"])
			}
			if m["hint"] != quotaHint(false) {
				t.Errorf("quota 422 hint = %q, want quotaHint", m["hint"])
			}
		})

		t.Run(tc.lang+"/non_secret_422_marks_untrusted", func(t *testing.T) {
			prev := i18n.Lang()
			i18n.SetLang(tc.lang)
			t.Cleanup(func() { i18n.SetLang(prev) })

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = w.Write([]byte(`{"code":"wrong_az","message":"zone unavailable"}`))
			}))
			defer srv.Close()

			adapter := provision.NewCloudRuAdapter(srv.Client(), srv.URL)
			ctx := secretsent.Watch(context.Background())
			_, createErr := adapter.CreateVM(ctx, provision.CreateVMRequest{
				ProjectID:      "p1",
				Name:           "evo-demo",
				SecretMetadata: false,
			})
			raw := errAnswer(createErr, nil)
			got := withoutAPIStatus(secretWriteAnswer(ctx, "deploy", map[string]any{"confirmed": true}, raw, true))
			var m map[string]any
			if err := json.Unmarshal([]byte(got), &m); err != nil {
				t.Fatal(err)
			}
			if m["reason"] != clierrors.CodeAPIError {
				t.Errorf("non-secret 422 reason = %v, want API_ERROR", m["reason"])
			}
			if !untrustedError(m) {
				t.Errorf("non-secret 422 error must be marked _untrusted: %s", got)
			}
		})
	}
}

type deployAccessStatusCloud struct {
	progressCloud
	vmState string
}

func (c *deployAccessStatusCloud) ListVMsInProject(context.Context, string) ([]*provision.VM, error) {
	return nil, nil
}

func (c *deployAccessStatusCloud) GetVM(_ context.Context, id string) (*provision.VM, error) {
	return &provision.VM{ID: id, Name: "web", Status: c.vmState}, nil
}

func (c *deployAccessStatusCloud) CreateVM(ctx context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
	c.createReq = req
	return &provision.VM{ID: c.id, Name: req.Name, Status: c.vmState}, nil
}

func TestAccessFileExits_AlwaysCarryNote(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("local password files require Unix permissions")
	}

	assertAccessFileNote := func(t *testing.T, label, text string, m map[string]any) {
		t.Helper()
		af, _ := m["access_file"].(string)
		if !strings.HasPrefix(af, "vm-access/") {
			t.Fatalf("%s missing access_file: %s", label, text)
		}
		note, _ := m["note"].(string)
		if !strings.Contains(note, "give this path to the person") || !strings.Contains(note, "do not read") {
			t.Errorf("%s returned access_file without handling instruction in note (%q): %s", label, note, text)
		}
	}

	// 1. deploy_apply: VM transitions to error AND stopped (default branch).
	for _, vmState := range []string{"error", "stopped"} {
		t.Run("deploy_apply_"+vmState, func(t *testing.T) {
			t.Setenv(config.EnvConfigDir, filepath.Join(t.TempDir(), "evo"))
			dir := t.TempDir()
			cloud := &deployAccessStatusCloud{
				progressCloud: progressCloud{id: faultID(0x51), fields: keyImageFields[2:3]},
				vmState:       vmState,
			}
			r := New(func(map[string]any) (*engine.Engine, error) {
				return &engine.Engine{
					Config:   config.Config{ProjectID: "p", KeyID: "k", Secret: "s"},
					Auth:     staticToken{},
					Cloud:    cloud,
					Printer:  output.NewWithWriter(&bytes.Buffer{}, output.ModeText, false),
					StateDir: dir,
					Timings:  engine.Timings{VMPollTimeout: time.Second, VMPollInterval: time.Millisecond},
				}, nil
			})
			r.SetStateDir(dir)
			plan := &deployplan.Plan{
				PlanID:     "plan-0123456789ab",
				ExpiresAt:  time.Now().Add(time.Hour),
				ProjectID:  "p",
				VM:         deployplan.VMSpec{Name: "web"},
				MetaFields: []string{"linux_password"},
			}
			if err := deployplan.Save(dir, plan); err != nil {
				t.Fatal(err)
			}
			text, isErr := r.handlers["deploy_apply"](context.Background(), map[string]any{"plan_id": plan.PlanID, "confirmed": true})
			if !isErr {
				t.Fatalf("deploy_apply(%s) succeeded, want error: %s", vmState, text)
			}
			m := decode(t, text)
			if pw := cloud.createReq.ImageMetadata["linux_password"]; pw == "" || strings.Contains(text, pw) {
				t.Fatalf("deploy_apply(%s) leaked or skipped password", vmState)
			}
			assertAccessFileNote(t, "deploy_apply/"+vmState, text, m)
		})
	}

	// 2. provision: interrupted after VM creation (cancel during poll).
	t.Run("provision_interrupted", func(t *testing.T) {
		privateVMConfig(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		cloud := &progressCloud{
			id:     faultID(0x52),
			states: []string{"creating"},
			fields: keyImageFields[2:3],
			onPoll: func(int) { cancel() },
		}
		r, _ := fastRegistry(t, cloud, provisionCfg)
		text, isErr := r.handlers["provision"](ctx, map[string]any{"name": "web", "confirmed": true, "no_public_ip": true})
		if !isErr {
			t.Fatalf("provision cancel succeeded, want error: %s", text)
		}
		m := decode(t, text)
		if m["reason"] != clierrors.ReasonInterrupted {
			t.Fatalf("provision cancel reason = %v, want INTERRUPTED: %s", m["reason"], text)
		}
		if pw := cloud.createReq.ImageMetadata["linux_password"]; pw == "" || strings.Contains(text, pw) {
			t.Fatalf("provision cancel leaked or skipped password")
		}
		assertAccessFileNote(t, "provision/interrupted", text, m)
	})
}

type fipAttachFailCloud struct {
	progressCloud
	fipID string
}

func (c *fipAttachFailCloud) CreateFloatingIP(context.Context, provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	return &provision.FloatingIP{ID: c.fipID, IPAddress: "203.0.113.77", State: "available"}, nil
}

func (c *fipAttachFailCloud) GetFloatingIP(context.Context, string) (*provision.FloatingIP, error) {
	return &provision.FloatingIP{ID: c.fipID, IPAddress: "203.0.113.77", State: "error"}, nil
}

func (c *fipAttachFailCloud) GetVMDetail(_ context.Context, id string) (*provision.VMDetail, error) {
	return nil, errors.New("attach failed")
}

func (c *fipAttachFailCloud) AttachFloatingIP(context.Context, string, string, string, string) (*provision.FloatingIP, error) {
	return nil, errors.New("attach failed")
}

func TestUntrusted_ProvisionNoPublicIPAndDestroyResources(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("local password files require Unix permissions")
	}

	// 1. provisionNoPublicIP marks message and floating_ip_id in _untrusted,
	// while keeping the pure static access_file instruction in note outside
	// _untrusted.
	t.Run("provision_no_public_ip", func(t *testing.T) {
		privateVMConfig(t)
		cloud := &fipAttachFailCloud{
			progressCloud: progressCloud{
				id:     faultID(0x61),
				states: []string{"active"},
				fields: keyImageFields[2:3],
			},
			fipID: "fip-cloud-id-01",
		}
		r, _ := fastRegistry(t, cloud, provisionCfg)
		text, isErr := r.handlers["provision"](context.Background(), map[string]any{"name": "web", "confirmed": true})
		if !isErr {
			t.Fatalf("expected partial error when floating IP attach fails: %s", text)
		}
		m := decode(t, text)
		if m["status"] != "partial" {
			t.Fatalf("status = %v, want partial: %s", m["status"], text)
		}
		if af, _ := m["access_file"].(string); !strings.HasPrefix(af, "vm-access/") {
			t.Fatalf("missing access_file: %s", text)
		}
		note, _ := m["note"].(string)
		if !strings.Contains(note, "give this path to the person") || !strings.Contains(note, "do not read") {
			t.Errorf("provision partial note = %q, want access_file instruction", note)
		}
		marked := stringList(m["_untrusted"])
		for _, want := range []string{"message", "floating_ip_id", "vm_id", "error", "hint"} {
			if !slices.Contains(marked, want) {
				t.Errorf("provision partial _untrusted = %v, missing %q: %s", marked, want, text)
			}
		}
		if slices.Contains(marked, "note") {
			t.Errorf("provision partial _untrusted must not taint static note field: %v", marked)
		}
	})

	// 2. destroy({}) untargeted preview marks resources in _untrusted.
	t.Run("destroy_untargeted_preview", func(t *testing.T) {
		dir := t.TempDir()
		sf := &state.File{
			Deployments: []state.DeploymentRecord{{
				ID:        faultID(0x62),
				VMID:      faultID(0x62),
				VMName:    "cloud-vm-name",
				ProjectID: "00000000-0000-4000-8000-000000000001",
				Status:    "running",
				CreatedAt: time.Now().Add(-time.Hour),
				UpdatedAt: time.Now(),
			}},
		}
		if err := state.Write(state.DefaultPath(dir), sf); err != nil {
			t.Fatal(err)
		}
		r := New(func(map[string]any) (*engine.Engine, error) {
			return &engine.Engine{
				Config:   config.Config{ProjectID: "00000000-0000-4000-8000-000000000001"},
				Printer:  output.NewWithWriter(&bytes.Buffer{}, output.ModeText, false),
				StateDir: dir,
			}, nil
		})
		r.SetStateDir(dir)
		text, isErr := r.handlers["destroy"](context.Background(), map[string]any{})
		if !isErr {
			t.Fatalf("destroy({}) expected confirmation_required error: %s", text)
		}
		m := decode(t, text)
		if m["status"] != "confirmation_required" {
			t.Fatalf("status = %v, want confirmation_required: %s", m["status"], text)
		}
		marked := stringList(m["_untrusted"])
		if !slices.Contains(marked, "resources") {
			t.Errorf("destroy({}) preview _untrusted = %v, want resources marked: %s", marked, text)
		}
		if slices.Contains(marked, "message") {
			t.Errorf("destroy({}) preview _untrusted must not taint static message: %v", marked)
		}
	})
}

func TestSecretWriteAnswer_StatusBoundaries(t *testing.T) {
	const canary = "S3cr3t-Boundary-Canary"

	for _, tc := range []struct {
		lang            string
		wantNoRep       string
		wantHidden      string
		wantRejected    string
		wantCheckParm   string
		wantRefused     string
		wantUnknownErr  string
		wantUnknownHint string
		wantCheckResult string
		wantBeforeRetry string
		wantTryLater    string
	}{
		{
			lang:            i18n.EN,
			wantNoRep:       "Do not repeat the same call unchanged",
			wantHidden:      "the service's details are hidden",
			wantRejected:    "Cloud.ru rejected the request",
			wantCheckParm:   "check the request parameters",
			wantRefused:     "refused",
			wantUnknownErr:  "outcome is unknown",
			wantUnknownHint: "outcome is unknown",
			wantCheckResult: "Check the actual result",
			wantBeforeRetry: "before retrying",
			wantTryLater:    "try again later",
		},
		{
			lang:            i18n.RU,
			wantNoRep:       "Не повторяйте тот же вызов без изменений",
			wantHidden:      "детали ответа сервиса скрыты",
			wantRejected:    "Cloud.ru отклонил запрос",
			wantCheckParm:   "проверьте параметры запроса",
			wantRefused:     "Отказ",
			wantUnknownErr:  "неизвестен",
			wantUnknownHint: "исход операции неизвестен",
			wantCheckResult: "Проверьте фактический результат",
			wantBeforeRetry: "перед повтором",
			wantTryLater:    "повторите позже",
		},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			prev := i18n.Lang()
			i18n.SetLang(tc.lang)
			t.Cleanup(func() { i18n.SetLang(prev) })

			// 1. 408 Request Timeout (unknown outcome) through the real
			// secret_add_version handler on a fake HTTP transport:
			// must hide canary secret, avoid "refused"/"Отказ", report unknown
			// outcome in both error and hint, and ask to check the actual result
			// before retrying (JSON and CLI Caller.Err).
			t.Run("408_secret_add_version_unknown_outcome", func(t *testing.T) {
				home := t.TempDir()
				t.Setenv("HOME", home)
				t.Setenv("USERPROFILE", home)
				t.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))
				t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
				t.Setenv(config.EnvConfigDir, filepath.Join(home, "config", "evo"))

				var posts atomic.Int32
				r := apiFakeRegistry(t, &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
					if req.URL.Host != "secretmanager.api.cloud.ru" || req.Method != http.MethodPost {
						return false
					}
					posts.Add(1)
					w.WriteHeader(http.StatusRequestTimeout)
					_, _ = w.Write([]byte(`{"message":"timed out while saving ` + canary + `"}`))
					return true
				}})
				caller := &Caller{}
				ctx := WithCaller(context.Background(), caller)
				got, isErr := r.handlers["secret_add_version"](ctx, map[string]any{
					"path":      "app/db",
					"value":     canary,
					"confirmed": true,
				})
				if !isErr {
					t.Fatalf("secret_add_version 408 succeeded: %s", got)
				}
				if gotPosts := posts.Load(); gotPosts != 1 {
					t.Fatalf("secret_add_version 408 POST count = %d, want 1", gotPosts)
				}
				if strings.Contains(got, canary) {
					t.Fatalf("408 leaked canary secret: %s", got)
				}
				m := decode(t, got)
				if m["reason"] != clierrors.CodeAPIError {
					t.Errorf("408 reason = %v, want %s", m["reason"], clierrors.CodeAPIError)
				}
				errMsg, _ := m["error"].(string)
				if strings.Contains(errMsg, tc.wantRefused) {
					t.Errorf("408 secret_add_version error %q must not say %q", errMsg, tc.wantRefused)
				}
				for _, want := range []string{"secret_add_version", "HTTP 408", tc.wantUnknownErr} {
					if !strings.Contains(errMsg, want) {
						t.Errorf("408 secret_add_version error %q missing %q", errMsg, want)
					}
				}
				hint, _ := m["hint"].(string)
				if hint == "" {
					t.Fatalf("408 secret_add_version hint is empty: %s", got)
				}
				for _, want := range []string{tc.wantUnknownHint, tc.wantHidden, tc.wantCheckResult, tc.wantBeforeRetry} {
					if !strings.Contains(hint, want) {
						t.Errorf("408 secret_add_version hint %q missing %q", hint, want)
					}
				}
				for _, bad := range []string{tc.wantNoRep, tc.wantRejected, tc.wantCheckParm, tc.wantTryLater, tc.wantRefused} {
					if strings.Contains(hint, bad) {
						t.Errorf("408 secret_add_version hint %q must not contain %q", hint, bad)
					}
				}
				if caller.Err != nil {
					var ce *clierrors.CLIError
					if !errors.As(caller.Err, &ce) {
						t.Fatalf("Caller.Err = %T (%v), want *CLIError", caller.Err, caller.Err)
					}
					if strings.Contains(ce.Error()+ce.Hint, canary) {
						t.Fatalf("CLI Caller.Err leaked canary secret: msg=%q hint=%q", ce.Message, ce.Hint)
					}
					if ce.Message != errMsg || ce.Hint != hint {
						t.Errorf("CLI Caller.Err (msg=%q hint=%q) != JSON (msg=%q hint=%q)", ce.Message, ce.Hint, errMsg, hint)
					}
				}
			})

			// 2. 408 Request Timeout through real Compute CreateVM (with secret
			// metadata) + secretWriteAnswer: verifies both raw Compute adapter
			// hint and secret-filtered JSON/CLI output ask to check the actual
			// result before retrying (not "try again later" or parameter rejection).
			t.Run("408_compute_create_vm_unknown_outcome", func(t *testing.T) {
				var calls atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					calls.Add(1)
					w.WriteHeader(http.StatusRequestTimeout)
					_, _ = w.Write([]byte(`{"message":"timed out creating VM: ` + canary + `"}`))
				}))
				defer srv.Close()

				adapter := provision.NewCloudRuAdapter(srv.Client(), srv.URL)
				ctx := secretsent.Watch(context.Background())
				caller := &Caller{}
				ctx = WithCaller(ctx, caller)

				_, createErr := adapter.CreateVM(ctx, provision.CreateVMRequest{
					ProjectID:      "p1",
					Name:           "evo-demo",
					SecretMetadata: true,
					ImageMetadata:  map[string]string{"linux_password": canary},
				})
				if createErr == nil {
					t.Fatal("CreateVM succeeded, want 408 error")
				}
				if gotCalls := calls.Load(); gotCalls != 1 {
					t.Errorf("408 CreateVM retried: calls = %d, want 1", gotCalls)
				}
				var rawCE *clierrors.CLIError
				if !errors.As(createErr, &rawCE) {
					t.Fatalf("CreateVM err = %T (%v), want *CLIError", createErr, createErr)
				}
				if provision.IsRejectedSeeMessageHint(rawCE.Hint) {
					t.Errorf("Compute 408 raw hint %q must not be a client-rejection hint", rawCE.Hint)
				}
				for _, want := range []string{tc.wantUnknownHint, tc.wantCheckResult, tc.wantBeforeRetry} {
					if !strings.Contains(rawCE.Hint, want) {
						t.Errorf("Compute 408 raw hint %q missing %q", rawCE.Hint, want)
					}
				}
				for _, bad := range []string{tc.wantTryLater, tc.wantRejected, tc.wantNoRep} {
					if strings.Contains(rawCE.Hint, bad) {
						t.Errorf("Compute 408 raw hint %q must not contain %q", rawCE.Hint, bad)
					}
				}

				raw := failed(ctx, createErr, nil)
				got := withoutAPIStatus(secretWriteAnswer(ctx, "deploy", map[string]any{"confirmed": true}, raw, true))
				if strings.Contains(got, canary) {
					t.Fatalf("408 CreateVM leaked canary secret: %s", got)
				}
				m := decode(t, got)
				if m["reason"] != clierrors.CodeAPIError {
					t.Errorf("408 CreateVM reason = %v, want %s", m["reason"], clierrors.CodeAPIError)
				}
				errMsg, _ := m["error"].(string)
				if strings.Contains(errMsg, tc.wantRefused) {
					t.Errorf("408 CreateVM error %q must not say %q", errMsg, tc.wantRefused)
				}
				for _, want := range []string{"deploy", "HTTP 408", tc.wantUnknownErr} {
					if !strings.Contains(errMsg, want) {
						t.Errorf("408 CreateVM error %q missing %q", errMsg, want)
					}
				}
				hint, _ := m["hint"].(string)
				for _, want := range []string{tc.wantUnknownHint, tc.wantCheckResult, tc.wantBeforeRetry} {
					if !strings.Contains(hint, want) {
						t.Errorf("408 CreateVM hint %q missing %q", hint, want)
					}
				}
				for _, bad := range []string{tc.wantTryLater, tc.wantRejected, tc.wantNoRep, tc.wantCheckParm} {
					if strings.Contains(hint, bad) {
						t.Errorf("408 CreateVM hint %q must not contain %q", hint, bad)
					}
				}
				var ce *clierrors.CLIError
				if !errors.As(caller.Err, &ce) {
					t.Fatalf("Caller.Err = %T (%v), want *CLIError", caller.Err, caller.Err)
				}
				if strings.Contains(ce.Error()+ce.Hint, canary) {
					t.Fatalf("CLI Caller.Err leaked canary secret: msg=%q hint=%q", ce.Message, ce.Hint)
				}
				if ce.Message != errMsg || ce.Hint != hint {
					t.Errorf("CLI Caller.Err (msg=%q hint=%q) != JSON (msg=%q hint=%q)", ce.Message, ce.Hint, errMsg, hint)
				}
			})

			// 2. 429 Too Many Requests (temporary rate limit) in secret_add_version:
			// must keep API_RATE_LIMITED, hide canary secret, and NOT advise changing parameters.
			t.Run("429_rate_limited", func(t *testing.T) {
				err429 := &clierrors.CloudError{Status: http.StatusTooManyRequests, Body: "slow down: " + canary}
				raw := errAnswer(err429, nil)
				got := withoutAPIStatus(secretWriteAnswer(context.Background(), "secret_add_version", map[string]any{"confirmed": true}, raw, true))
				if strings.Contains(got, canary) {
					t.Fatalf("429 leaked canary secret: %s", got)
				}
				m := decode(t, got)
				if m["reason"] != clierrors.CodeAPIRateLimited {
					t.Errorf("429 reason = %v, want %s", m["reason"], clierrors.CodeAPIRateLimited)
				}
				hint, _ := m["hint"].(string)
				for _, bad := range []string{tc.wantNoRep, tc.wantRejected, tc.wantCheckParm} {
					if strings.Contains(hint, bad) {
						t.Errorf("429 secret write must not emit parameter-rejection hint %q, got %q", bad, hint)
					}
				}
			})

			// 3. 429 from Compute adapter preserves its own rate-limit hint.
			t.Run("429_compute_preserves_rate_limit_hint", func(t *testing.T) {
				rateHint := "Wait a moment and retry."
				err429 := clierrors.Wrap(clierrors.CodeAPIRateLimited, "API rate limit exceeded", rateHint, &provision.StatusError{Status: http.StatusTooManyRequests})
				ctx := secretsent.Watch(context.Background())
				secretsent.Mark(ctx)
				raw := errAnswer(err429, nil)
				got := withoutAPIStatus(secretWriteAnswer(ctx, "deploy", map[string]any{"confirmed": true}, raw, true))
				m := decode(t, got)
				if m["hint"] != rateHint {
					t.Errorf("429 compute hint = %q, want preserved %q", m["hint"], rateHint)
				}
			})

			// 4. 422 Unprocessable Entity in secret_add_version (empty upstream hint):
			// must hide canary secret and emit hiddenRefusalHint(422).
			t.Run("422_secret_add_version", func(t *testing.T) {
				err422 := &clierrors.CloudError{Status: http.StatusUnprocessableEntity, Body: "bad payload: " + canary}
				raw := errAnswer(err422, nil)
				got := withoutAPIStatus(secretWriteAnswer(context.Background(), "secret_add_version", map[string]any{"confirmed": true}, raw, true))
				if strings.Contains(got, canary) {
					t.Fatalf("422 leaked canary secret: %s", got)
				}
				m := decode(t, got)
				hint, _ := m["hint"].(string)
				for _, want := range []string{tc.wantRejected, tc.wantHidden, tc.wantNoRep} {
					if !strings.Contains(hint, want) {
						t.Errorf("422 secret_add_version hint = %q, want %q", hint, want)
					}
				}
			})
		})
	}
}
