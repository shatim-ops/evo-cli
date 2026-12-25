// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
)

// On a bound server the planner may read a different card from the one
// admitted by H9. Check both spellings before returning even a state-only
// answer. Project-scoped requests also have to match the client's project.
func deleteProjectMatches(ctx context.Context, card map[string]any, project string) bool {
	if admitted := callProject(ctx); admitted != "" && !projectscope.SameExactID(admitted, project) {
		return false
	}
	for _, key := range []string{"project_id", "projectId"} {
		if _, ok := card[key]; ok && !projectscope.SameExactID(stringArg(card, key), project) {
			return false
		}
	}
	return projectField(card) != ""
}

func (d deleteTarget) unseen(state string) bool {
	return d.creatingUnseen != "" && engine.PassingDeleteState(state) ||
		d.failedUnseen != "" && inError(state)
}

func warnUnseenDelete(p *Plan, tool, status, id string) *Plan {
	decl := decls[tool].Delete
	p.Preview["warning"] = i18n.Tf("it is %s: whether Cloud.ru deletes a %s in this state no run has shown — the outcome of the delete is unknown; a refusal names the platform's answer",
		"он в состоянии %s: удаляет ли Cloud.ru ресурс (%s) в этом состоянии, ни один прогон не показал — исход удаления неизвестен; отказ назовёт ответ платформы",
		quoteCloud(status), i18n.T(decl.what, decl.whRU))
	p.Execute = withStatus(p.Execute, tool, status, id)
	return p
}

// Keep the service's own preview (force, versions, etc.) for a live target.
// A deletion reported in either field takes precedence over a stale live
// state. Match without the prefix but return the service's original spelling.
func (s *Registry) deleteWithState(tool, ref string, p *Plan, statuses ...string) *Plan {
	d := decls[tool].Delete
	var unseen string
	for _, status := range statuses {
		state := trimStatePrefix(status, d.statePrefix)
		if statusGone(state) {
			return answered(s.alreadyDeletedStatus(tool, "", ref, status))
		}
		if deleting := alreadyDeleting(ref, state, map[string]any{d.arg: ref, "status": status}); deleting != nil {
			return deleting
		}
		if d.unseen(state) && unseen == "" {
			unseen = status
		}
	}
	if unseen != "" {
		return warnUnseenDelete(p, tool, unseen, ref)
	}
	return p
}

// deletePlan is the plan of a *_delete tool (gate.go): one GET of the
// resource names what goes — its name and status next to the ID the
// caller passed — and an ID that is not there is already deleted, the
// answer of a repeated delete (D26), with no question (release audit,
// R-04); any other error of the GET is the answer. The message, in English
// (en) and Russian (ru) for the CLI's language, may have one %s: the resource
// as "name" (id), the name quoted on one line (quoteCloud). execute deletes
// it.
func (s *Registry) deletePlan(tool, en, ru, id string, get func() (map[string]any, error), execute func(context.Context) (string, bool)) *Plan {
	m, err := get()
	if err != nil {
		return answered(s.deleteFailed(tool, id, err))
	}
	name, _ := m["name"].(string)
	status, _ := m["status"].(string)
	if strings.TrimSpace(status) == "" {
		status, _ = m["state"].(string)
	}
	status = strings.TrimSpace(status)
	// Variant V (#2254): prose names the data field (target), while the
	// cloud-provided name and status stay in target under "_untrusted".
	label := id
	if name != "" {
		label = i18n.Tf("%s (see target)", "%s (см. target)", id)
	}
	// Deleted earlier: Cloud.ru keeps a DBaaS cluster readable in ERASED
	// for a while, and a second DELETE of it is a 500 FailedPrecondition
	// (Grok live run on 1.3.0, N1). It is gone: already_deleted, without the
	// question and without a DELETE (D26).
	// The state as every delete names it; status stays the service's own
	// word in the answer's fields.
	decl := decls[tool].Delete
	state := trimStatePrefix(status, decl.statePrefix)
	unseen := decl.unseen(state)
	if unseen {
		// No rule of this service for the state: no refusal and no way out
		// of one — the preview says the outcome is unknown (FB19I-7, -23).
		state = ""
	}
	if statusGone(state) {
		return answered(s.alreadyDeletedStatus(tool, "", id, status))
	}
	target := map[string]any{"id": id, "name": name, "status": status}
	if refused := passingRefusal(label, id, state, target); refused != nil {
		return refused
	}
	if deleting := alreadyDeleting(id, state, target); deleting != nil {
		return deleting
	}
	msg := i18n.T(en, ru)
	if strings.Contains(msg, "%s") {
		msg = fmt.Sprintf(msg, label)
	}
	out := map[string]any{
		"message":    msg,
		"target":     target,
		"provenance": unknownCreation(),
	}
	if warning, _ := engine.DeleteWayOut(state, id); warning != "" {
		out["warning"] = warning
	}
	p := &Plan{provenProject: projectField(m), provenNames: nonEmptyStrings(name), Preview: out, Execute: execute}
	p.journal = previewIdentity(m, id)
	if unseen {
		return warnUnseenDelete(p, tool, status, id)
	}
	p.Execute = withWayOut(execute, state, status, id)
	return p
}

// A caller's selector cannot substitute for a missing or conflicting card ID.
// Some services establish project membership separately via a list.
func previewIdentity(card map[string]any, id string) journalTarget {
	if id == "" || stringArg(card, "id") != id {
		return journalTarget{}
	}
	project := projectField(card)
	for _, key := range []string{"project_id", "projectId"} {
		if v, present := card[key]; present && (project == "" || v != project) {
			return journalTarget{}
		}
	}
	return journalTarget{id: id, project: project}
}

func trimStatePrefix(status, prefix string) string {
	s := strings.TrimSpace(status)
	if prefix != "" && len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix) {
		return strings.TrimSpace(s[len(prefix):])
	}
	return s
}

// inError reports whether state is an error of the resource: one Cloud.ru
// does not delete in (engine.FinalDeleteState), or another error state of
// the service, such as error_creating of a backup.
func inError(state string) bool {
	return engine.FinalDeleteState(state) || strings.HasPrefix(strings.ToUpper(strings.TrimSpace(state)), "ERROR")
}

// withStatus is execute whose refusal, of a resource in a state no run
// has shown (FB19I-7), names the status read before the question
// (resource_status) and what is known of this request («Риск», 181, У1):
// a refusal of the platform (intent.DefiniteRefusal) — the resource
// stays, the same call is refused the same way while its state holds, the
// way is Cloud.ru support; no answer or a 5xx — the outcome is unknown, a
// read of the resource tells. Not a claim of what Cloud.ru does with a
// resource in the state: no run has shown it. An error the state does not
// explain (notTheState) keeps its own hint.
func withStatus(execute func(context.Context) (string, bool), tool, status, id string) func(context.Context) (string, bool) {
	decl := decls[tool].Delete
	read := strings.TrimSuffix(tool, "_delete") + "_get"
	readEN, readRU := read, read
	if _, ok := commandOf(read); ok {
		readRU = cliCommand(read)
	} else {
		readEN, readRU = "a read of it", "чтение"
	}
	return func(ctx context.Context) (string, bool) {
		text, isErr := execute(ctx)
		if !isErr {
			return text, isErr
		}
		var m map[string]any
		if json.Unmarshal([]byte(text), &m) != nil {
			return text, isErr
		}
		m["resource_status"] = status
		reason, _ := m["reason"].(string)
		switch code := answerHTTPStatus(text); {
		case (code == http.StatusUnauthorized || code == http.StatusForbidden) && !notTheState[reason]:
			// The right of the key, not the state of the resource
			// («Риск», 181, У3).
			m["hint"] = i18n.T(
				fmt.Sprintf("Cloud.ru denied the delete to this key (HTTP %d): the key was not accepted, or it or the role of its service account has no right to delete the %s; it stays, and a billable one is still billed. Try the delete with a key that has that right.", code, decl.what),
				fmt.Sprintf("Cloud.ru отказал этому ключу в удалении (HTTP %d): ключ не принят либо у него или у роли его сервисного аккаунта нет права удалять ресурс (%s); ресурс остаётся, платный — тарифицируется. Попробуйте удалить ключом с этим правом.", code, decl.whRU))
		case intent.DefiniteRefusal(code) && !notTheState[reason]:
			m["hint"] = i18n.T(
				fmt.Sprintf("Cloud.ru refused the delete of the %s in %s: it stays, and a billable one is still billed; the same call gets the same refusal while its state holds. What to do with it is the person's decision; the way is Cloud.ru support, with its id %s.", decl.what, quoteCloud(status), quoteCloud(id)),
				fmt.Sprintf("Cloud.ru отклонил удаление: ресурс (%s) в состоянии %s остаётся, платный ресурс тарифицируется; тот же вызов получит тот же отказ, пока состояние не сменится. Что с ним делать, решает человек; путь — поддержка Cloud.ru с id ресурса %s.", decl.whRU, quoteCloud(status), quoteCloud(id)))
		case !notTheState[reason] || reason == clierrors.CodeAPIUnreachable:
			m["hint"] = i18n.T(
				fmt.Sprintf("The outcome of the delete is unknown: the request may have been taken. %s %s shows whether the %s is gone.", readEN, id, decl.what),
				fmt.Sprintf("Исход удаления неизвестен: запрос мог быть принят. Удалён ли ресурс (%s), покажет %s %s.", decl.whRU, readRU, id))
		}
		return toJSON(m), true
	}
}

// passingRefusal is the answer of a delete of a resource still being
// created (engine.PassingDeleteState): Cloud.ru refuses it until the
// resource is ready, so it is refused before the question — USAGE, exit
// code 1, the way out is to wait (D61); nil in any other status. target
// names the resource in the answer.
func passingRefusal(label, id, status string, target map[string]any) *Plan {
	if !engine.PassingDeleteState(status) {
		return nil
	}
	_, hint := engine.DeleteWayOut(status, id)
	return answered(errAnswer(clierrors.New(clierrors.CodeUsage,
		i18n.Tf("%s is still being created (%s): Cloud.ru does not delete it until it is ready; nothing was done",
			"%s ещё создаётся (%s): Cloud.ru не удалит его, пока он не будет готов; ничего не сделано", label, status), hint),
		map[string]any{"resource_status": target["status"], "target": target}), true)
}

// alreadyDeleting is the answer of a delete of a resource Cloud.ru is
// already deleting (engine.DeletingState): nothing to send and nothing to
// ask — status deleting, exit code 0, as a repeated delete is answered
// (D61, D26); nil in any other status.
func alreadyDeleting(id, status string, target map[string]any) *Plan {
	cleanStatus := strings.TrimSpace(status)
	if !engine.DeletingState(cleanStatus) {
		return nil
	}
	return answered(toJSON(alreadyDeletingFields(id, target)), false)
}

func alreadyDeletingFields(id string, target map[string]any) map[string]any {
	out := map[string]any{
		"status":           "deleting",
		"already_deleting": true,
		"resource_status":  target["status"],
		"target":           target,
		"message": i18n.Tf("%s is already being deleted by Cloud.ru (see target and resource_status); nothing was sent — check later that it is gone",
			"%s уже удаляется Cloud.ru (см. target и resource_status); ничего не отправлено — позже проверьте, что его нет", id),
	}
	cloudText(out, "resource_status", "target", "message")
	return out
}

// notTheState are the reasons of an error that the status of the resource
// does not explain: the key, the role, the rate limit, the connection. Their
// own hint stays (FB150-2): «delete it in the console» does not fix an
// expired key. resource_status is added all the same: the status read
// before the question is still true.
var notTheState = map[string]bool{
	clierrors.CodeAuthRequired:   true,
	clierrors.CodeAuthExpired:    true,
	clierrors.CodeAuthFailed:     true,
	clierrors.CodeAPIRateLimited: true,
	clierrors.CodeAPIUnreachable: true,
}

// withWayOut is execute whose refusal, of a resource read in state (status
// as its service writes it) before the question, says what the preview said: the status and the way
// out (engine.DeleteWayOut), not the platform's bare error. The reason stays the
// platform's (owner's decision 28.10, #455, option (б)); an error the
// status does not explain (notTheState) keeps its own hint, with the status.
func withWayOut(execute func(context.Context) (string, bool), state, status, id string) func(context.Context) (string, bool) {
	_, hint := engine.DeleteWayOut(state, id)
	if hint == "" {
		return execute
	}
	return func(ctx context.Context) (string, bool) {
		text, isErr := execute(ctx)
		if !isErr {
			return text, isErr
		}
		var m map[string]any
		if json.Unmarshal([]byte(text), &m) != nil {
			return text, isErr
		}
		m["resource_status"] = status
		if reason, _ := m["reason"].(string); !notTheState[reason] {
			m["hint"] = hint
		}
		return toJSON(m), true
	}
}
