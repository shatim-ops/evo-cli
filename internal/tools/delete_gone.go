// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
)

// A repeated delete leads to the same result as the first one (owner's
// decision 22.10, D26): a resource the cloud does not have is answered as
// deleted — exit 0, status already_deleted, existed false — in the preview
// as after consent, with no question asked. Three things stay errors: an
// id of the wrong form (USAGE, before the cloud), a parent that is not
// there (NOT_FOUND: the call names the wrong place rather than repeats
// itself), and any delete of what is not there on a registry bound to its
// projects (--allow-project): NOT_FOUND, as the bound check answers a
// resource of another project (H9 option b: the two read alike).

// deleteTarget is what a delete tool deletes: the argument naming it, the
// argument naming the resource it lives in, and its kind for the answer.
type deleteTarget struct {
	arg        string // names the resource
	parent     string // names the resource it lives in; "" for none
	what, whRU string
	// statePrefix is what the service writes before the name of a status
	// ("OBJECT_STATUS_" of Managed Kubernetes): deletePlan reads the status
	// without it, so the states of every delete (D61, D26) are its too.
	// How a service writes a status says nothing of what it refuses: that
	// is creatingUnseen.
	statePrefix string
	// creatingUnseen is why a resource still being created is not refused
	// before the question (D61): no run has shown the service refuse that
	// delete, so the preview says the outcome is unknown instead of a
	// claim about the platform (the owner's decision 12.11). It names the
	// probe that will tell; "" is the rule of D61.
	creatingUnseen string
	// failedUnseen is why a resource in a failed state gets no warning of
	// a refusal and no way out of one (engine.DeleteWayOut): no run has
	// shown the service refuse that delete. "" is the rule of every
	// delete.
	failedUnseen string
}

// unseenBeforeProbe is the reason of creatingUnseen and failedUnseen of
// the deletes whose service writes a status with a prefix: the rules of
// D61 never applied to them, and D103 turns on only what the platform
// itself says — being deleted, deleted. What it
// refuses is for two runs of a probe to show (release plan 1.9, «Правило
// D61 действует у k8s_delete, lb_delete, tg_delete»).
const unseenBeforeProbe = "no run has shown the refusal: after two runs of probe Г-12 (release plan 1.9)"

// isGone reports whether err says the resource is not there: its reason,
// as the error answer gives it, is NOT_FOUND or VM_NOT_FOUND.
func isGone(err error) bool {
	switch reason, _, _ := errReason(err, nil); reason {
	case clierrors.CodeNotFound, clierrors.CodeVMNotFound:
		return true
	}
	return false
}

// alreadyDeleted is the answer of a delete tool to a call whose resource ref
// the cloud does not have (err says so, isGone); key names ref in the
// answer ("" for the tool's target argument). ok is false for any other
// error, which stays the tool's error. A parent that is not there is not
// asked here: the handler answers it as the error it is. Bound to its
// projects, the registry answers NOT_FOUND instead (isErr true).
func (s *Registry) alreadyDeleted(tool, key, ref string, err error) (out string, isErr, ok bool) {
	if err == nil || !isGone(err) {
		return "", false, false
	}
	t, ok := deleteOf(tool)
	if !ok {
		panic("tools: alreadyDeleted for " + tool + ", which Decl.Delete does not declare")
	}
	if key == "" {
		key = t.arg
	}
	what := i18n.T(t.what, t.whRU)
	if s.projectBound {
		return errResult(boundDeleteNotFound(tool, ref)), true, true
	}
	note := i18n.Tf("no %s with that %s: it was deleted earlier, or the %s is wrong — check it in the list before relying on it",
		"%s с указанным %s отсутствует: удаление уже выполнено раньше или %s указан неверно — проверьте по списку, прежде чем на это полагаться",
		what, key, key)
	if tool == "subnet_delete" && key == "name" {
		note = i18n.T("no subnet with that name: it was deleted earlier, or the name is wrong. Check the name in list_subnets.",
			"Подсеть с указанным именем отсутствует. Возможно, её уже удалили. Проверьте имя в evo vpc subnets.")
	}
	ans := map[string]any{
		"status":  "already_deleted",
		"existed": false,
		key:       ref,
		"note":    note,
	}
	cloudText(ans, key)
	return toJSON(ans), false, true
}

func boundDeleteNotFound(tool, ref string) error {
	t, _ := deleteOf(tool)
	return notInProject(&ownerKind{what: i18n.T(t.what, t.whRU),
		listTool: i18n.T("the list of the project's resources", "списка ресурсов проекта")}, ref)
}

// deleteFailed answers a delete tool's call that failed on its resource:
// already_deleted when the cloud does not have it, else the error.
func (s *Registry) deleteFailed(tool, ref string, err error) (string, bool) {
	return s.deleteFailedAs(tool, "", ref, err)
}

// deleteFailedAs is deleteFailed for a resource named by another argument
// than the tool's target one (key).
func (s *Registry) deleteFailedAs(tool, key, ref string, err error) (string, bool) {
	if out, isErr, ok := s.alreadyDeleted(tool, key, ref, err); ok {
		return out, isErr
	}
	return errResult(err), true
}

// alreadyDeletedStatus answers a delete call when the API returned the
// resource itself in an explicit terminal deleted state (such as deleted,
// DELETED, ERASED or ROUTE_STATUS_DELETED). Unlike a 404 or missing list row,
// the resource identity is confirmed, so the note reports the observed state
// without suggesting a mistyped ID.
func (s *Registry) alreadyDeletedStatus(tool, key, ref, resourceStatus string) (string, bool) {
	return s.alreadyDeletedStatusWith(tool, key, ref, resourceStatus, nil)
}

func (s *Registry) alreadyDeletedStatusWith(tool, key, ref, resourceStatus string, extra map[string]any) (string, bool) {
	t, ok := deleteOf(tool)
	if !ok {
		panic("tools: alreadyDeletedStatus for " + tool + ", which Decl.Delete does not declare")
	}
	if s.projectBound {
		return errResult(boundDeleteNotFound(tool, ref)), true
	}
	if key == "" {
		key = t.arg
	}
	what := i18n.T(t.what, t.whRU)
	ans := map[string]any{
		"status":          "already_deleted",
		"existed":         false,
		key:               ref,
		"resource_status": resourceStatus,
		"note": i18n.Tf(
			"the %s with that %s is already in a terminal deleted state (see %s and resource_status); nothing was sent",
			"%s с указанным %s уже находится в терминальном состоянии (см. %s и resource_status); ничего не отправлено",
			what, key, key,
		),
	}
	marked := []string{key, "resource_status"}
	for k, v := range extra {
		if str, ok := v.(string); ok && str == "" {
			continue
		}
		ans[k] = v
		marked = append(marked, k)
	}
	cloudText(ans, marked...)
	return toJSON(ans), false
}

// enrichSettledDelete carries facts from a settled earlier sent DELETE receipt
// into a confirmed repeat's already_deleted or deleting answer, so the caller
// sees that a prior DELETE was sent rather than a generic wrong-ID caveat.
func enrichSettledDelete(tool, answer string, settled []intent.Intent) string {
	t, ok := deleteOf(tool)
	if !ok || len(settled) == 0 {
		return answer
	}
	var last intent.Intent
	hasSent := false
	for _, in := range settled {
		if in.Sent || !in.Counts {
			if !hasSent || in.StartedAt.After(last.StartedAt) {
				last = in
				hasSent = true
			}
		}
	}
	if !hasSent {
		return answer
	}
	st := answerStatus(answer)
	if st != "already_deleted" && st != "deleting" {
		return answer
	}
	var m map[string]any
	if json.Unmarshal([]byte(answer), &m) != nil || m == nil {
		return answer
	}
	prev := map[string]any{
		"tool":       last.Tool,
		"started_at": last.StartedAt.UTC().Format(time.RFC3339),
		"sent":       true,
		"settled":    true,
	}
	if last.Target != "" {
		prev["target"] = last.Target
	}
	if last.Name != "" {
		prev["name"] = last.Name
	}
	m["previous_delete"] = prev
	cloudText(m, "previous_delete")
	if st == "already_deleted" {
		what := i18n.T(t.what, t.whRU)
		if stringArg(m, "resource_status") != "" {
			m["note"] = i18n.Tf(
				"after an earlier %s was sent (see previous_delete), this %s is in a terminal deleted state (see resource_status); nothing was sent",
				"после ранее отправленного %s (см. previous_delete) этот %s находится в терминальном состоянии (см. resource_status); ничего не отправлено",
				tool, what,
			)
		} else {
			m["note"] = i18n.Tf(
				"after an earlier %s was sent (see previous_delete), this %s is no longer visible; its absence is observed now, though this read does not prove what removed it",
				"после ранее отправленного %s (см. previous_delete) этот %s больше не виден; сейчас фиксируется отсутствие, хотя само чтение не доказывает причину исчезновения",
				tool, what,
			)
		}
	}
	return toJSON(m)
}

// deleteUncertainAnswer refines the error hint when a confirmed DELETE was
// already sent and ended with an uncertain outcome (502/503/504/5xx, 408,
// transport EOF/drop, or local timeout) rather than a definite refusal or
// caller cancellation.
func (r *Registry) deleteUncertainAnswer(ctx context.Context, tool string, args map[string]any, text string) string {
	if _, isDelete := deleteOf(tool); !isDelete {
		return text
	}
	if !callSent(ctx) || answerOperationID(text) != "" || !answerOutcomeUnknown(text) {
		return text
	}
	if errors.Is(callerErr(ctx), context.Canceled) {
		return text
	}
	var m map[string]any
	if json.Unmarshal([]byte(text), &m) != nil || m == nil {
		return text
	}
	// Preserve a specialized deadline rewrite that already points to a read step.
	if context.Cause(ctx) == errDeleteDeadline && stringArg(m, "next_tool") != "" {
		return text
	}
	msg := stringArg(m, "error")
	hint := stringArg(m, "hint")
	if httpretry.RouteNotFound(errors.New(msg)) {
		return text
	}
	// Preserve the drop-then-404 uncertainty hint, unseen-state hints, and TLS trust hints.
	for _, keep := range []string{
		"The first delete request may have already removed the resource",
		"Первый запрос уже мог удалить ресурс",
		"The outcome of the delete is unknown:",
		"Исход удаления неизвестен:",
		"SSL_CERT_FILE",
		"TLS certificate",
		"Сертификат TLS",
		"корневые сертификаты",
	} {
		if strings.Contains(hint, keep) {
			return text
		}
	}
	readEN, readRU := r.deleteReadHint(ctx, tool)
	read := i18n.T(readEN, readRU)
	st := answerHTTPStatus(text)
	switch {
	case context.Cause(ctx) == errDeleteDeadline || errors.Is(ctx.Err(), context.DeadlineExceeded) || isDeleteLocalTimeout(msg):
		m["reason"] = clierrors.CodeAPIUnreachable
		if msg == "" || strings.Contains(msg, "request cancelled") || strings.Contains(msg, "запрос отменён") || strings.Contains(msg, "context canceled") {
			m["error"] = i18n.T("delete request timed out locally before a response arrived", "истекло локальное время ожидания ответа на запрос удаления")
		}
		m["hint"] = i18n.Tf(
			"Local timeout after the delete request was sent: it may have already removed the resource. Check its state with %s before retrying.",
			"Истекло локальное время ожидания после отправки запроса удаления: ресурс уже мог быть удалён. Проверьте его состояние через %s перед повтором.",
			read,
		)
	case st == http.StatusBadGateway || st == http.StatusServiceUnavailable || st == http.StatusGatewayTimeout || st == http.StatusRequestTimeout:
		if stringArg(m, "resource_status") != "" {
			return text
		}
		m["hint"] = i18n.Tf(
			"The delete request was sent and got HTTP %d; it may have already removed the resource. Check its state with %s before retrying.",
			"Запрос удаления был отправлен и получил HTTP %d; ресурс уже мог быть удалён. Проверьте его состояние через %s перед повтором.",
			st, read,
		)
	case stringArg(m, "reason") == clierrors.CodeAPIUnreachable:
		m["hint"] = i18n.Tf(
			"The delete request was sent and may have already removed the resource before the connection broke. Check its state with %s before retrying.",
			"Запрос удаления был отправлен и мог уже удалить ресурс до обрыва соединения. Проверьте его состояние через %s перед повтором.",
			read,
		)
	default:
		return text
	}
	return toJSON(m)
}

func isDeleteLocalTimeout(msg string) bool {
	lower := strings.ToLower(msg)
	return strings.Contains(lower, "client.timeout") ||
		strings.Contains(lower, "deadline exceeded") ||
		strings.Contains(lower, "i/o timeout") ||
		strings.Contains(lower, "timed out") ||
		strings.Contains(lower, "время ожидания")
}

func (r *Registry) deleteReadHint(ctx context.Context, tool string) (en, ru string) {
	read := ""
	if base, ok := strings.CutSuffix(tool, "_delete"); ok {
		if _, found := r.Lookup(base + "_get"); found {
			read = base + "_get"
		}
	}
	if read == "" {
		for _, c := range allCreated() {
			if c.delete == tool && c.list != "" {
				read = c.list
				break
			}
		}
	}
	if read == "" {
		if l := r.listToolOf(tool); l != "" && l != tool {
			read = l
		}
	}
	if read == "" {
		return "a read of the resource", "чтение ресурса"
	}
	if callerOf(ctx) != nil {
		if cmd := cliCommand(read); cmd != "" {
			return cmd, cmd
		}
	}
	return read, read
}

// Container Apps can be read by name even when its DELETE returned no
// receipt. Keep platform refusals and errors that already identify the
// operation, and never infer an operation ID from the app name.
func deleteDeadlineAnswer(tool string, args map[string]any, text string) string {
	if tool != "ca_delete" || answerOperationID(text) != "" {
		return text
	}
	switch answerReason(text) {
	case clierrors.CodeAPIUnreachable, clierrors.ReasonInterrupted:
	default:
		return text
	}
	fields := map[string]any{"name": args["name"]}
	nextStep(fields, "ca_get", map[string]any{"name": args["name"]})
	err := clierrors.New(clierrors.CodeAPIUnreachable,
		i18n.T("The delete request timed out before its outcome was known.", "Истекло время ожидания ответа на запрос удаления. Его исход неизвестен."),
		i18n.T("Read the app before deciding whether to retry the delete.", "Проверьте состояние приложения перед повторным удалением."))
	return errAnswer(err, fields)
}
