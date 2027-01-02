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
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
)

// A delete answers how it ended, not only that it started (D74, as D66 for
// dns_zone_delete; axis 3: «deleted» is a resource that is gone). The
// delete reads its operation within the call's budget (D69):
// done is deleted, an error is
// a refusal with Cloud.ru's text, a wait the caller cancelled is
// INTERRUPTED naming the delete already started, an operation still
// running — or one that cannot be read — is deleting with the tool that
// shows its end.

// deleteWatch is a started delete whose end the answer waits for.
type deleteWatch struct {
	tool  string         // the delete tool, a key of Decl.Delete
	ref   string         // the resource as the call named it
	ident map[string]any // the fields naming the resource in the answer
	opID  string         // the operation of the delete
	// read reads the operation, in the form of *_operation's answer.
	read func(context.Context) (map[string]any, error)
	// next is the tool that shows the end of a delete still running, with
	// its arguments.
	next     string
	nextArgs map[string]any
	// hint is where the person sees the resource after a refusal; "" is
	// the console or Cloud.ru's support.
	hintEN, hintRU string
}

// deleteOutcomeWait is how long, in seconds, a delete waits for its
// operation. A variable only so that tests can shorten it.
var deleteOutcomeWait = opWaitMaxSeconds

// acceptedDeleteOutcome saves the receipt before any poll. A completed
// DELETE response goes through the same resource check as a GET result.
// With wait=false, deleteOutcome leaves verification to a later call.
func acceptedDeleteOutcome(ctx context.Context, args map[string]any, w deleteWatch, op any) (string, bool) {
	initial := opToMap(op)
	if msg, code, failed := opFailure(initial["error"]); failed {
		return deleteOperationRefused(ctx, w, msg, code)
	}
	if failure := markAccepted(ctx, stringArg(initial, "id"), w.ref); failure != "" {
		return failure, true
	}
	if _, ok := validCloudUUID(w.opID); ok && w.read != nil && initial["done"] == true {
		w.read = func(context.Context) (map[string]any, error) { return initial, nil }
	}
	return deleteOutcome(ctx, args, w)
}

// deleteOutcome is the answer of the delete w after the wait for its end;
// with wait=false in the call's args it is deleting at once, reading
// nothing (a script deleting many keeps its speed; the owner's decision
// 03.11).
func deleteOutcome(ctx context.Context, args map[string]any, w deleteWatch) (string, bool) {
	// A delete with no operation (goneWatch: the resource is read until it
	// is gone) names none: an empty operation_id read as one to wait for.
	fields := map[string]any{}
	if w.opID != "" {
		fields["operation_id"] = w.opID
	}
	maps.Copy(fields, w.ident)
	for _, k := range slices.Sorted(maps.Keys(w.ident)) {
		if k != "visibility" {
			cloudText(fields, k)
		}
	}
	if waitOff(args) || w.read == nil {
		return deleting(fields, w)
	}
	wait := deleteOutcomeWait
	readCtx := ctx
	if w.tool == "ca_delete" && boolArg(args, "wait", false) {
		wait = int(2 * time.Minute / time.Second)
		if _, mcp := budgetLeft(ctx); mcp {
			wait = opWaitMaxSeconds
		}
		// A GET started near the end of the polling window must end with it.
		// Only the outcome reads inherit this deadline; DELETE has already returned.
		var cancel context.CancelFunc
		readCtx, cancel = context.WithTimeout(ctx, time.Duration(wait)*time.Second)
		defer cancel()
	}
	options := opWaitText{resourceRead: !strings.HasSuffix(w.next, "_operation")}
	if w.tool == "dns_record_delete" || w.tool == "vpc_delete" || w.tool == "dns_zone_delete" {
		options.verify = func(_ context.Context, m map[string]any) (verificationState, error) {
			var ids []string
			for _, key := range []string{"resource_id", "resourceId"} {
				if id := stringArg(m, key); id != "" {
					ids = append(ids, canonicalResourceIDKey(id))
				}
			}
			if len(ids) == 0 {
				return Desired, nil
			}
			return classifySet(ids, []string{canonicalResourceIDKey(w.ref)}, nil), nil
		}
	}
	m, err := waitForOpJSON(readCtx, wait, w.read, options)
	// A transport can return the MCP cancellation cause instead of context.Canceled.
	// Only the caller's cancellation interrupts a started delete; a read timeout leaves it pending.
	if err != nil && callerErr(ctx) == context.Canceled {
		err = context.Canceled
	}
	if errors.Is(err, context.Canceled) {
		// The delete is started: the answer names it (FB160-14).
		if w.tool == "ca_delete" {
			nextStep(fields, w.next, w.nextArgs)
		}
		return errAnswer(err, fields), true
	}
	if errors.Is(err, errVerificationConflict) {
		fields["warning"] = err.Error()
	}
	if err == nil && m != nil && m["still_running"] != true {
		if msg, code, failed := opFailure(m["error"]); opTerminal(m) && failed {
			return deleteOperationRefused(ctx, w, msg, code)
		}
		if done, _ := m["done"].(bool); done && isOpOKError(m["error"]) {
			fields["status"] = "deleted"
			return toJSON(fields), false
		}
	}
	return deleting(fields, w)
}

// A service-reported refusal settles the deletion. A transport or polling
// error leaves the earlier create protected while the outcome is unknown.
func deleteOperationRefused(ctx context.Context, w deleteWatch, msg, code any) (string, bool) {
	err := deleteRefusal(ctx, w, msg, code)
	if acceptedDelete(w.tool) {
		return errAnswer(err, map[string]any{apiRefusedField: true}), true
	}
	return errResult(err), true
}

// deleting is the answer of the delete w still under way: its fields and
// the tool that shows its end. Cloud-originated values stay in next_args
// (marked under "_untrusted") rather than in unmarked prose.
func deleting(fields map[string]any, w deleteWatch) (string, bool) {
	fields["status"] = "deleting"
	fields["next"] = i18n.Tf("%s with next_args shows when the delete ends", "%s с next_args покажет, когда удаление закончится", w.next)
	nextStep(fields, w.next, w.nextArgs)
	return toJSON(fields), false
}

// opFailure reads the error of an operation: an object with message and
// code, a text, or a json.RawMessage holding either. A gRPC OK status object
// with zero code and empty message/details (e.g. {"code":0}) is not a failure.
func opFailure(v any) (msg, code any, failed bool) {
	if raw, ok := v.(json.RawMessage); ok {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			return nil, nil, false
		}
		var decoded any
		if err := json.Unmarshal(trimmed, &decoded); err != nil {
			return string(trimmed), nil, true
		}
		v = decoded
	}
	switch e := v.(type) {
	case map[string]any:
		if len(e) == 0 {
			return nil, nil, false
		}
		if isZeroStatusErrorMap(e) {
			return nil, nil, false
		}
		return e["message"], e["code"], true
	case string:
		return e, nil, strings.TrimSpace(e) != ""
	}
	return nil, nil, false
}

// isOpOKError reports whether an operation error field explicitly represents
// no error: absent/nil, JSON null, empty string/object, or a zero gRPC OK
// status (such as {"code":0,"message":""}). Non-OK or malformed payloads
// return false.
func isOpOKError(v any) bool {
	if v == nil {
		return true
	}
	if raw, ok := v.(json.RawMessage); ok {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			return true
		}
		var decoded any
		if err := json.Unmarshal(trimmed, &decoded); err != nil {
			return false
		}
		v = decoded
	}
	switch e := v.(type) {
	case nil:
		return true
	case map[string]any:
		return len(e) == 0 || isZeroStatusErrorMap(e)
	case string:
		return strings.TrimSpace(e) == ""
	default:
		return false
	}
}

func isZeroStatusErrorMap(e map[string]any) bool {
	if !isEmptyOpErrorVal(e["message"]) || !isEmptyOpErrorVal(e["details"]) {
		return false
	}
	if code, hasCode := e["code"]; hasCode && !isZeroOpErrorCode(code) {
		return false
	}
	for k, val := range e {
		if k == "code" || k == "message" || k == "details" {
			continue
		}
		if !isEmptyOpErrorVal(val) {
			return false
		}
	}
	return true
}

func isZeroOpErrorCode(v any) bool {
	switch c := v.(type) {
	case nil:
		return true
	case float64:
		return c == 0
	case int:
		return c == 0
	case int64:
		return c == 0
	case json.Number:
		n, err := c.Int64()
		return err == nil && n == 0
	case string:
		s := strings.TrimSpace(c)
		return s == "" || s == "0" || strings.EqualFold(s, "OK")
	default:
		return false
	}
}

func isEmptyOpErrorVal(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case string:
		return strings.TrimSpace(x) == ""
	case []any:
		return len(x) == 0
	case map[string]any:
		return len(x) == 0
	default:
		return false
	}
}

// nonPlaceholderCloudID trims a cloud-supplied identifier and rejects
// empty/blank values and stringified nil/null placeholders ("<nil>", "null",
// "nil", "undefined", case-insensitive).
func nonPlaceholderCloudID(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false
	}
	switch strings.ToLower(s) {
	case "<nil>", "null", "nil", "undefined", "!!":
		return "", false
	}
	return s, true
}

// validCloudID trims a cloud-supplied identifier and rejects empty/blank
// values, control characters (including newlines and Unicode line/paragraph
// separators), and stringified nil/null placeholders ("<nil>", "null", "nil",
// "undefined", "!!", case-insensitive).
func validCloudID(raw string) (string, bool) {
	return projectscope.ValidResourceID(raw)
}

// validCloudUUID validates that a cloud-supplied identifier is non-empty, free
// of control characters/placeholders, and matches the UUID format enforced by
// CheckArgs (isUUID).
func validCloudUUID(raw string) (string, bool) {
	s, ok := validCloudID(raw)
	if !ok || !isUUID(s) {
		return "", false
	}
	return s, true
}

// sanitizeOpID trims, validates, and masks reflected active secrets in a
// cloud-supplied operation ID before it is shown in user diagnostics or error
// fields. Invalid placeholder IDs ("<nil>", "null", "nil", "undefined") and
// control characters are rejected.
func sanitizeOpID(ctx context.Context, rawID string) string {
	id, ok := validCloudID(rawID)
	if !ok {
		return ""
	}
	return clierrors.SanitizeCloudIdentifier(id, httpretry.ActiveSecretsFromContext(ctx)...)
}

// safeOpID returns rawID only when it is a valid, single-token cloud
// identifier free of placeholders, control characters, redaction markers, and
// active/pattern secrets.
func safeOpID(ctx context.Context, rawID string) string {
	id, ok := validCloudID(rawID)
	if !ok {
		return ""
	}
	if strings.ContainsAny(id, " \t\r\n") || strings.Contains(id, "[REDACTED]") || clierrors.IsOmittedBody(id) {
		return ""
	}
	extra := httpretry.ActiveSecretsFromContext(ctx)
	if clierrors.EchoesActiveSecret(id, extra...) {
		return ""
	}
	return id
}

// safeOpErrorCode returns code only when it is a safe non-zero numeric code or
// short identifier token (^[A-Za-z0-9_]{1,64}$) that does not echo secrets or
// placeholder strings. Arbitrary untrusted error values are dropped.
func safeOpErrorCode(ctx context.Context, code any) any {
	if code == nil || isZeroOpErrorCode(code) {
		return nil
	}
	extra := httpretry.ActiveSecretsFromContext(ctx)
	if n, ok := opCodeInt64(code); ok {
		if n == 0 || clierrors.EchoesActiveSecret(strconv.FormatInt(n, 10), extra...) {
			return nil
		}
		return code
	}
	if s, ok := code.(string); ok {
		clean, valid := validCloudID(s)
		if !valid || !operationToken.MatchString(clean) || clierrors.EchoesActiveSecret(clean, extra...) {
			return nil
		}
		return clean
	}
	return nil
}

// formatSafeOpFailureDetail returns a deterministic, localized platform
// failure description that never reflects untrusted operation error messages
// or details, optionally including a verified safe error code.
func formatSafeOpFailureDetail(ctx context.Context, code any) (string, any) {
	cleanCode := safeOpErrorCode(ctx, code)
	if cleanCode != nil {
		if n, ok := opCodeInt64(cleanCode); ok {
			return i18n.Tf("operation failed with code %d", "операция завершилась ошибкой, код %d", n), cleanCode
		}
		return i18n.Tf("operation failed with code %s", "операция завершилась ошибкой, код %s", quoteCloud(fmt.Sprint(cleanCode))), cleanCode
	}
	return i18n.T("operation failed", "операция завершилась ошибкой"), nil
}

// sanitizeOpCode masks reflected secrets in an operation error code while
// preserving safe numeric codes for machine fields (platform_code).
func sanitizeOpCode(ctx context.Context, code any) any {
	if code == nil {
		return nil
	}
	extra := httpretry.ActiveSecretsFromContext(ctx)
	switch c := code.(type) {
	case string:
		s := strings.TrimSpace(c)
		if s == "" {
			return nil
		}
		clean := clierrors.SanitizeCloudBodyWithExtra(s, extra...)
		if clierrors.IsOmittedBody(clean) || clierrors.EchoesActiveSecret(clean, extra...) {
			return "[REDACTED]"
		}
		return clean
	default:
		rendered := fmt.Sprint(code)
		if rendered != "" && clierrors.SanitizeCloudBodyWithExtra(rendered, extra...) != rendered {
			return "[REDACTED]"
		}
		return code
	}
}

func opCodeInt64(code any) (int64, bool) {
	switch c := code.(type) {
	case int:
		return int64(c), true
	case int64:
		return c, true
	case float64:
		if !math.IsNaN(c) && !math.IsInf(c, 0) && c == math.Trunc(c) && c >= math.MinInt64 && c <= math.MaxInt64 {
			return int64(c), true
		}
	case json.Number:
		if n, err := c.Int64(); err == nil {
			return n, true
		}
	}
	return 0, false
}

// formatOpFailureDetail sanitizes a cloud operation's error message and code
// and returns a safe, localized failure description that never prints "<nil>".
func formatOpFailureDetail(ctx context.Context, msg, code any) (string, any) {
	cleanCode := sanitizeOpCode(ctx, code)
	extra := httpretry.ActiveSecretsFromContext(ctx)
	var msgText string
	switch m := msg.(type) {
	case nil:
	case string:
		msgText = strings.TrimSpace(m)
	default:
		msgText = strings.TrimSpace(fmt.Sprint(m))
	}
	if msgText != "" {
		return quoteCloud(clierrors.SanitizeCloudBodyWithExtra(msgText, extra...)), cleanCode
	}
	if cleanCode != nil && !isZeroOpErrorCode(cleanCode) {
		if n, ok := opCodeInt64(cleanCode); ok {
			return i18n.Tf("operation failed with code %d", "операция завершилась ошибкой, код %d", n), cleanCode
		}
		return i18n.Tf("operation failed with code %s", "операция завершилась ошибкой, код %s", quoteCloud(fmt.Sprint(cleanCode))), cleanCode
	}
	return i18n.T("operation failed", "операция завершилась ошибкой"), cleanCode
}

// deleteRefusal is the error of a delete Cloud.ru's operation ended with.
// The platform's words and code are data, quoted on one line in the
// sentence of evo (quoteCloud), as at k8s_nodepool_scale (FB19I-8).
func deleteRefusal(ctx context.Context, w deleteWatch, msg, code any) error {
	extra := httpretry.ActiveSecretsFromContext(ctx)
	cleanMsg := ""
	switch m := msg.(type) {
	case nil:
	case string:
		cleanMsg = strings.TrimSpace(m)
	default:
		cleanMsg = strings.TrimSpace(fmt.Sprint(m))
	}
	quoted := i18n.T("operation failed", "операция завершилась ошибкой")
	if cleanMsg != "" {
		quoted = quoteCloud(clierrors.SanitizeCloudBodyWithExtra(cleanMsg, extra...))
	}
	cleanCode := sanitizeOpCode(ctx, code)
	opID := sanitizeOpID(ctx, w.opID)
	t := decls[w.tool].Delete
	what := i18n.T(t.what, t.whRU)
	hint := i18n.T(w.hintEN, w.hintRU)
	if w.hintEN == "" {
		if opID != "" {
			hint = i18n.Tf("Delete it in the console; if Cloud.ru keeps refusing, contact Cloud.ru support with its id %s and the operation %s.",
				"Удалите его в личном кабинете; если Cloud.ru снова откажет, обратитесь в поддержку Cloud.ru с его id %s и операцией %s.", quoteCloud(w.ref), quoteCloud(opID))
		} else {
			hint = i18n.Tf("Delete it in the console; if Cloud.ru keeps refusing, contact Cloud.ru support with its id %s.",
				"Удалите его в личном кабинете; если Cloud.ru снова откажет, обратитесь в поддержку Cloud.ru с его id %s.", quoteCloud(w.ref))
		}
	}
	switch {
	case cleanCode == nil && opID != "":
		return clierrors.New(clierrors.CodeAPIError,
			i18n.Tf("Cloud.ru did not delete %s %s: %s (operation %s)", "Cloud.ru не удалил %s %s: %s (операция %s)",
				what, w.ref, quoted, quoteCloud(opID)), hint)
	case cleanCode == nil:
		return clierrors.New(clierrors.CodeAPIError,
			i18n.Tf("Cloud.ru did not delete %s %s: %s", "Cloud.ru не удалил %s %s: %s",
				what, w.ref, quoted), hint)
	case opID != "":
		return clierrors.New(clierrors.CodeAPIError,
			i18n.Tf("Cloud.ru did not delete %s %s: %s (code %s, operation %s)", "Cloud.ru не удалил %s %s: %s (код %s, операция %s)",
				what, w.ref, quoted, quoteCloud(fmt.Sprint(cleanCode)), quoteCloud(opID)), hint)
	default:
		return clierrors.New(clierrors.CodeAPIError,
			i18n.Tf("Cloud.ru did not delete %s %s: %s (code %s)", "Cloud.ru не удалил %s %s: %s (код %s)",
				what, w.ref, quoted, quoteCloud(fmt.Sprint(cleanCode))), hint)
	}
}

// opWatch is a deleteWatch whose operation is read by get and later by the
// *_operation tool opTool.
func opWatch[T any](tool, ref string, ident map[string]any, opID, opTool string, get func(context.Context, string) (T, error)) deleteWatch {
	if _, present := nonPlaceholderCloudID(opID); !present {
		// The DELETE went out. Without an operation ID only a read of
		// the original resource can show whether it is gone.
		return deleteWatch{tool: tool, ref: ref, ident: ident,
			next:     strings.TrimSuffix(tool, "_delete") + "_get",
			nextArgs: map[string]any{decls[tool].Delete.arg: ref}}
	}
	w := deleteWatch{tool: tool, ref: ref, ident: ident, opID: opID, next: opTool}
	// Preserve opaque values verbatim in the two marked response fields.
	// Only a valid, normalized identifier may be polled automatically.
	if clean, ok := validCloudID(opID); ok {
		w.opID = clean
		w.read = func(ctx context.Context) (map[string]any, error) {
			op, err := get(ctx, clean)
			if err != nil {
				return nil, err
			}
			return opToMap(op), nil
		}
	}
	w.nextArgs = map[string]any{"operation_id": w.opID, "wait_seconds": opWaitMaxSeconds}
	return w
}

// goneWatch is a deleteWatch for a resource whose delete has no operation
// to read: the resource itself is read until it is gone, and getTool shows
// it later.
func goneWatch(tool, ref string, ident map[string]any, opID, getTool string, get func(context.Context) (map[string]any, error)) deleteWatch {
	arg := decls[tool].Delete.arg
	return deleteWatch{tool: tool, ref: ref, ident: ident, opID: opID,
		read: func(ctx context.Context) (map[string]any, error) {
			m, err := get(ctx)
			if err != nil && isGone(err) {
				return map[string]any{"done": true}, nil
			}
			if err != nil {
				return nil, err
			}
			// The resource's state is the wait line's, unless it reads as
			// the end of an operation: a resource still there is not done.
			state := map[string]any{"done": false}
			s, _ := m["status"].(string)
			if s == "" {
				s, _ = m["state"].(string)
			}
			if s != "" && !opTerminalStates[strings.ToUpper(s)] {
				state["state"] = s
			}
			return state, nil
		},
		next: getTool, nextArgs: map[string]any{arg: ref}}
}
