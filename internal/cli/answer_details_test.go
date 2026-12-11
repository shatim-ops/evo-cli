// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"context"
	stderrors "errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/output"
)

// #558: an engine command's --json error is the engine's error with what
// the tool's answer adds — access_denied as before, and now the fields the
// answer marks untrusted, with the marker: evo deploy --json carries the
// last lines of docker compose up as the MCP answer does, marked as the
// workload's words (process audit 1.2.1, П9).
func TestEngineError_CarriesTheAnswersUntrustedFields(t *testing.T) {
	ce := clerrors.New(clerrors.CodeSSHTimeout, "docker compose up failed", "")
	ce.Details = map[string]any{"output": "pull access denied"}
	text := `{"status":"error","reason":"SSH_TIMEOUT","log":"==> deploy","output":"pull access denied","_untrusted":["log","output"]}`
	err := withAnswerDetails(ce, text, "deploy")
	var got *clerrors.CLIError
	if !stderrors.As(err, &got) {
		t.Fatalf("err = %v", err)
	}
	if fmt.Sprint(got.Details["_untrusted"]) != "[log output]" || got.Details["output"] != "pull access denied" || got.Details["log"] != "==> deploy" {
		t.Errorf("details = %v", got.Details)
	}
	if got.Message != "docker compose up failed" {
		t.Errorf("message = %q: the engine's own error stays", got.Message)
	}
}

func TestCLI_JSONError_UntrustedMatchesErrorMessageField(t *testing.T) {
	// MCP tool error JSON uses "error" and "hint" and marks both in _untrusted.
	// CLI JSON error envelopes name the field error.message, so
	// error.details._untrusted must include "message" (and keep "error" for
	// 1.x compatibility) on both toolError and withAnswerDetails paths.
	mcpAnswer := `{"status":"error","reason":"API_ERROR","error":"cloud says fail","hint":"check quota","_untrusted":["error","hint"]}`

	for _, tc := range []struct {
		name string
		err  error
	}{
		{"toolError path", toolError(mcpAnswer, callHints("pg_create"))},
		{"withAnswerDetails path", withAnswerDetails(clerrors.New(clerrors.CodeAPIError, "cloud says fail", "check quota"), mcpAnswer, "deploy")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var errBuf bytes.Buffer
			handleError(output.NewWithWriter(&errBuf, output.ModeJSON, false), tc.err)
			got, ok := errorEnvelope(errBuf.String())
			if !ok {
				t.Fatalf("not a JSON error envelope: %s", errBuf.String())
			}
			if !strings.Contains(got.Message, "cloud says fail") || got.Hint != "check quota" {
				t.Fatalf("unexpected envelope fields: %+v", got)
			}
			marked, _ := got.Details["_untrusted"].([]any)
			has := func(field string) bool {
				for _, v := range marked {
					if s, _ := v.(string); s == field {
						return true
					}
				}
				return false
			}
			if !has("message") || !has("error") || !has("hint") {
				t.Errorf("_untrusted = %v, want message, error, and hint (raw=%s)", marked, errBuf.String())
			}
			if _, dup := got.Details["error"]; dup {
				t.Errorf("details must not duplicate top-level error field: %v", got.Details)
			}
			if _, dup := got.Details["hint"]; dup {
				t.Errorf("details must not duplicate top-level hint field: %v", got.Details)
			}
		})
	}
}

func TestPartialVMDetailsPreserveUncodedError(t *testing.T) {
	for _, tool := range []string{"deploy", "destroy"} {
		t.Run(tool, func(t *testing.T) {
			cause := stderrors.New("write failed")
			text := `{"vm_id":"vm-1","region":"zone-2"}`
			if tool == "destroy" {
				text = `{"vm_id":"vm-1","cleanup_pending":true}`
			}
			err := withAnswerDetails(cause, text, tool)
			var ce *clerrors.CLIError
			if !stderrors.Is(err, cause) || clerrors.Reason(err) != clerrors.Reason(cause) || clerrors.ExitCode(err) != clerrors.ExitCode(cause) {
				t.Fatalf("lost original failure: %v", err)
			}
			if !stderrors.As(err, &ce) || ce.Details["vm_id"] != "vm-1" {
				t.Fatalf("missing VM in error details: %+v", ce)
			}
		})
	}
}

func TestDestroyError_KeepsFailedRulesWithoutMarker(t *testing.T) {
	const answer = `{"cleanup_pending":true,"security_group_rules":{"failed":["53/udp: denied"],"failed_details":[{"port":"53/udp","reason":"denied","rule_id":"rule-1","security_group_id":"group-1"}]}}`
	err := withAnswerDetails(clerrors.New(clerrors.CodeStateCorrupted, "save failed", ""), answer, "destroy")
	var ce *clerrors.CLIError
	if !stderrors.As(err, &ce) || !reflect.DeepEqual(ce.Details["security_group_rules"], parseObject(answer)["security_group_rules"]) {
		t.Fatalf("lost rule failure in destroy error: %+v", ce)
	}
}

func TestPartialVMCancellationOutput(t *testing.T) {
	oldVerbose := flagVerbose
	t.Cleanup(func() { flagVerbose = oldVerbose })
	defer i18n.SetLang(i18n.Lang())
	for _, lang := range []string{i18n.EN, i18n.RU} {
		i18n.SetLang(lang)
		for _, tc := range []struct {
			tool, answer string
			details      map[string]any
		}{
			{"deploy", `{"vm_id":"vm-1","region":"zone-2"}`, map[string]any{"vm_id": "vm-1", "region": "zone-2"}},
			{"destroy", `{"vm_id":"vm-1","cleanup_pending":true,"lost_floating_ip_ids_unconfirmed":["ip-a","ip-b"]}`,
				map[string]any{"vm_id": "vm-1", "cleanup_pending": true, "lost_floating_ip_ids_unconfirmed": []any{"ip-a", "ip-b"}}},
		} {
			for _, cause := range []error{
				context.Canceled,
				fmt.Errorf("request aborted: %w", context.Canceled),
				clerrors.Wrap(clerrors.CodeVMProvisionFailed, i18n.T("VM created", "ВМ создана"), i18n.T("Check the VM", "Проверьте ВМ"), context.Canceled),
			} {
				err := withAnswerDetails(cause, tc.answer, tc.tool)
				for _, verbose := range []bool{false, true} {
					flagVerbose = verbose
					var plainText, actualText bytes.Buffer
					handleError(output.NewWithWriter(&plainText, output.ModeText, false), cause)
					handleError(output.NewWithWriter(&actualText, output.ModeText, false), err)
					if plainText.String() != actualText.String() {
						t.Errorf("%s/%s verbose=%t: text %q, want %q", lang, tc.tool, verbose, actualText.String(), plainText.String())
					}
				}

				var envelope bytes.Buffer
				handleError(output.NewWithWriter(&envelope, output.ModeJSON, false), err)
				got, ok := errorEnvelope(envelope.String())
				message, hint := i18n.T("interrupted", "прервано"), ""
				if ce, ok := cause.(*clerrors.CLIError); ok {
					message += ": " + ce.Message
					hint = ce.Hint
				}
				if !ok || got.Code != clerrors.ExitInterrupted || got.Reason != clerrors.ReasonInterrupted ||
					got.Message != message || got.Hint != hint || !reflect.DeepEqual(got.Details, tc.details) || !stderrors.Is(err, cause) {
					t.Errorf("%s/%s: cancellation of %v: %s", lang, tc.tool, cause, envelope.String())
				}
			}
		}
	}
}

// The marker "_untrusted" is for a client of the JSON: the table a person
// reads has no line of it — a list stays one table, a resource has no
// FIELD _untrusted — and the delete's question has no line of it either.
func TestRenderAnswer_NoMarkerForAPerson(t *testing.T) {
	for _, text := range []string{
		`{"clusters":[{"id":"a","name":"web","status":"RUNNING"}],"_untrusted":["clusters"]}`,
		`{"id":"a","name":"web","status":"RUNNING","access":"x","_untrusted":["id","name","status"]}`,
	} {
		var b bytes.Buffer
		if err := renderAnswer(output.NewWithWriter(&b, output.ModeText, false), &b, text, tableView{}); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(b.String(), "_untrusted") || !strings.Contains(b.String(), "web") {
			t.Errorf("%s:\n%s", text, b.String())
		}
	}
	p := toolPreview("k8s_delete", map[string]any{"status": "confirmation_required", "message": "deletes",
		"target": map[string]any{"id": "a", "name": "web"}, "_untrusted": []any{"target"}})
	if lines := strings.Join(p.Lines, "\n"); strings.Contains(lines, "_untrusted") || !strings.Contains(lines, "web") {
		t.Errorf("the question of a delete:\n%s", lines)
	}
}
