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
	"strings"
	"sync/atomic"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/config"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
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

			// 2. errAnswer with accessFileError (e.g., appliedPlan repeat).
			rawErr := errAnswer(&accessFileError{err: errors.New("plan already applied"), path: fakePath}, nil)
			var errObj map[string]any
			if err := json.Unmarshal([]byte(rawErr), &errObj); err != nil {
				t.Fatal(err)
			}
			if errObj["access_file"] != fakePath {
				t.Errorf("errAnswer access_file = %v, want %q", errObj["access_file"], fakePath)
			}
			if n, _ := errObj["note"].(string); !strings.Contains(n, tc.wantGive) || !strings.Contains(n, tc.wantNoRead) {
				t.Errorf("errAnswer note = %q, want %q and %q", n, tc.wantGive, tc.wantNoRead)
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

			// 4. provisionNoPublicIP with access_file.
			rawPartial := provisionNoPublicIP(map[string]any{"access_file": fakePath}, "vm-1", "", errors.New("attach failed"))
			var partialObj map[string]any
			if err := json.Unmarshal([]byte(rawPartial), &partialObj); err != nil {
				t.Fatal(err)
			}
			if msg, _ := partialObj["message"].(string); !strings.Contains(msg, tc.wantGive) || !strings.Contains(msg, tc.wantNoRead) {
				t.Errorf("provisionNoPublicIP message = %q, want %q and %q", msg, tc.wantGive, tc.wantNoRead)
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
