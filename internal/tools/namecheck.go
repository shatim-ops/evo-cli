// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	stderrors "errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/pager"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/receipt"
)

// namedResources requires a name on every row before deciding that a name
// is available. A display list may otherwise include an unnamed resource.
func namedResources(items []map[string]any, err error) ([]map[string]any, error) {
	if err != nil {
		return nil, err
	}
	for _, item := range items {
		if strings.TrimSpace(stringArg(item, "name")) == "" {
			return nil, pager.Incomplete(i18n.T("a resource in the list has no name to check", "у ресурса в списке нет имени для проверки"))
		}
	}
	return items, nil
}

// takenName finds a listed resource (cluster, registry) named name that is
// not gone. kafka_create with a name in use made a second billable cluster
// of the same name (rc 0 "creating"), which the API would not even delete
// while it was DEPLOYING (release audit, L-32); ar_create did the same with
// a registry (L-18). Names in Cloud.ru are not unique, so the create tools
// check the list themselves. Returns the id and status of the first match.
func takenName(items []map[string]any, name string) (id, status string, ok bool) {
	for _, m := range items {
		if n, _ := m["name"].(string); n != name {
			continue
		}
		st, _ := m["status"].(string)
		if st == "" {
			st, _ = m["state"].(string)
		}
		if statusGone(st) {
			continue // gone: the name is free again
		}
		id, _ = m["id"].(string)
		return id, st, true
	}
	return "", "", false
}

// rowStatus reads a list row's lifecycle status from either status or state.
func rowStatus(row map[string]any) string {
	return firstNonEmptyStr(stringArg(row, "status"), stringArg(row, "state"))
}

// uniqueLiveName checks a collection already scoped to the parent and kind.
// A row without an ID or a second live match cannot identify a resource.
func uniqueLiveName(items []map[string]any, name string) (map[string]any, error) {
	return uniqueLiveMatch(items, name, true)
}

// ambiguousMatchError marks a list reconciliation failure caused by two or
// more live candidates matching the same target name while preserving the
// underlying localized error text and CLIError code.
type ambiguousMatchError struct{ err error }

func (e ambiguousMatchError) Error() string { return e.err.Error() }
func (e ambiguousMatchError) Unwrap() error { return e.err }

func isAmbiguousMatch(err error) bool {
	var ae ambiguousMatchError
	return stderrors.As(err, &ae)
}

func unconfirmedStatusDetail() string {
	return i18n.T("the API did not return a valid resource status", "API не вернул корректный статус ресурса")
}

// intentRowRawStatus checks that optional status/state fields are valid
// non-placeholder strings without restricting to the closed lifecycle enum
// (used by lostCreate so arbitrary cloud status text is surfaced and marked
// _untrusted).
func intentRowRawStatus(item map[string]any) (string, bool) {
	if item == nil {
		return "", false
	}
	check := func(key string) (string, bool) {
		raw, present := item[key]
		if !present || raw == nil {
			return "", true
		}
		s, ok := raw.(string)
		if !ok {
			return "", false
		}
		if s == "" {
			return "", true
		}
		clean := strings.TrimSpace(s)
		if clean == "" {
			return "", false
		}
		switch strings.ToLower(clean) {
		case "<nil>", "null", "nil", "undefined", "!!":
			return "", false
		}
		return s, true
	}
	statusStr, ok := check("status")
	if !ok {
		return "", false
	}
	stateStr, ok := check("state")
	if !ok {
		return "", false
	}
	return firstNonEmptyStr(statusStr, stateStr), true
}

// uniqueLiveMatch finds the single non-gone resource named name in items.
// Incomplete responses are retryable. Only competing candidates or duplicate
// IDs establish a conflict that a later, shorter list cannot disprove.
func uniqueLiveMatch(items []map[string]any, name string, requireID bool) (map[string]any, error) {
	return uniqueLiveMatchMode(items, name, requireID, intentRowStatus)
}

func uniqueLiveMatchMode(items []map[string]any, name string, requireID bool, statusOf func(map[string]any) (string, bool)) (map[string]any, error) {
	var match map[string]any
	var missingID, invalidStatus bool
	seenIDs := make(map[string]bool, len(items))
	for _, row := range items {
		if row == nil {
			return nil, pager.Incomplete(i18n.T("the list does not identify a unique live resource for this target", "список не позволяет однозначно определить действующий ресурс для этой цели"))
		}
		st, stOK := statusOf(row)
		if !stOK {
			// A later row may still prove a persistent identity conflict.
			invalidStatus = true
		}
		if statusGone(st) {
			continue
		}
		rawName, hasName := row["name"]
		nameStr, nameOK := rawName.(string)
		if !hasName || !nameOK || strings.TrimSpace(nameStr) == "" {
			return nil, pager.Incomplete(i18n.T("a resource in the list has no valid name", "у ресурса в списке нет корректного имени"))
		}
		if requireID {
			if cleanID, ok := intentRowID(row); ok {
				idKey := canonicalResourceIDKey(cleanID)
				if seenIDs[idKey] {
					return nil, ambiguousMatchError{pager.Incomplete(i18n.T("the list returned duplicate live resource IDs", "список вернул дублирующиеся ID действующих ресурсов"))}
				}
				seenIDs[idKey] = true
			} else if nameStr == name {
				missingID = true
			}
		}
		if nameStr != name {
			continue
		}
		if match != nil {
			return nil, ambiguousMatchError{pager.Incomplete(i18n.T("the list does not identify a unique live resource for this target", "список не позволяет однозначно определить действующий ресурс для этой цели"))}
		}
		match = row
	}
	if invalidStatus {
		return nil, pager.Incomplete(unconfirmedStatusDetail())
	}
	if missingID {
		return nil, pager.Incomplete(i18n.T("the list does not identify a unique live resource for this target", "список не позволяет однозначно определить действующий ресурс для этой цели"))
	}
	return match, nil
}

// statusGone reports a status that means the resource is gone though the
// API still lists or reads it: DELETED, or ERASED, in which Cloud.ru keeps a
// DBaaS cluster readable after its deletion (Grok live run on 1.3.0, N1).
// The one rule of the name check (takenName), the stack's name lookups and
// the delete plan (deletePlan, D26/D44).
func statusGone(status string) bool {
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "DELETED", "ERASED":
		return true
	}
	return false
}

// nameFree is the refusal of a create whose name a listed resource already
// has (takenName), before the question: USAGE with existing_id
// (nameTakenResult), and true; "" and false when the name is free. A list
// that cannot be read refuses the call too: the create could not tell a
// resource it made from one that was there before (lostCreate, D28, D49).
func nameFree(ctx context.Context, list func(context.Context) ([]map[string]any, error), kind, name, getHint string) (string, bool) {
	items, err := list(pager.InventoryRead(ctx))
	if err != nil {
		return errResult(fmt.Errorf(i18n.T("check the name is free: %w", "проверка, что имя свободно: %w"), err)), true
	}
	if id, st, ok := takenName(items, name); ok {
		return nameTakenResult(kind, name, id, st, getHint)
	}
	return "", false
}

// nameTakenResult is the answer of a create tool whose name is in use: USAGE
// (the call is wrong, nothing was sent to create anything) with the existing
// id in existing_id, so a stack step knows the resource is not its own.
// The name and the status are the cloud's words in evo's text: quoted
// («Риск», conclusion 232).
func nameTakenResult(kind, name, id, status, getHint string) (string, bool) {
	status = strings.TrimSpace(status)
	var msg string
	if status == "" {
		msg = i18n.Tf("a %s named %s already exists (id %s); a second one would be billed separately",
			"%s с именем %s уже есть (id %s); второй оплачивался бы отдельно",
			kind, quoteCloud(name), quoteCloud(id))
	} else {
		msg = i18n.Tf("a %s named %s already exists (id %s, status %s); a second one would be billed separately",
			"%s с именем %s уже есть (id %s, статус %s); второй оплачивался бы отдельно",
			kind, quoteCloud(name), quoteCloud(id), quoteCloud(status))
	}
	return errAnswer(clierrors.New(clierrors.CodeUsage, msg,
		i18n.Tf("Use the existing one (%s), or pick another name.", "Используйте существующий (%s) или выберите другое имя.", getHint)),
		map[string]any{"existing_id": id}), true
}

// noID is the error of a create the API answered with success but no id
// of what it made (operation or resource): the API's fault, API_ERROR, not
// the caller's.
func noID(what string) error {
	return clierrors.New(clierrors.CodeAPIError,
		i18n.Tf("the API answered no %s id", "в ответе API нет идентификатора (тип «%s»)", what), "")
}

// noReceipt gives err, when it is a 2xx with no receipt (receipt.ErrUnusable:
// the outcome is unknown), the hint of the read to make before any repeat;
// any other err as it is. One point for the creates whose answer names
// what they made (Астра, the full audit of 14.11, findings 06 and 07).
func noReceipt(err error, read string) error {
	var ce *clierrors.CLIError
	if !stderrors.Is(err, receipt.ErrUnusable) || !stderrors.As(err, &ce) {
		return err
	}
	return clierrors.Wrap(ce.Code, ce.Message, read, err)
}

// strictCreateReconcile reports tools whose lostCreate lookup callback performs
// strict domain reconciliation (matching source identity, uniqueness, and a
// usable resource ID) rather than matching by name alone.
func strictCreateReconcile(tool string) bool {
	return tool == "backup_create"
}

// lostCreate answers a create that sent its request but got no usable
// answer — an error after the request went out, or a success without an
// operation id; createErr says which. The service may have made the
// resource, and then it is billed: list reads the resources again, and one
// with the name (free before the create, takenName) is answered as made,
// by its id under the field Decl.Created declares for tool (fault matrix,
// process audit 1.2.1). When the list cannot be read either, the error
// says the resource may exist and where to look, the list tool Decl.Created
// declares; and so does it when the list does not show it (yet): the
// answer names the read, it does not invite a repeat («Риск», conclusion
// 179, У6).
//
// A refusal the API gave on purpose is not a lost answer: a 4xx (the path
// is taken, 409; the body is wrong, 400; no right, 403; too fast, 429)
// means the request was read and declined, and nothing was made. It is
// answered as the error it is, with the reason of its status (errReason):
// secret_create on a path that existed found the secret by its path and
// answered "creating … exists and is billed", isError false (Grok live run
// on 1.3.0, G130-15; D42). Only an answer that did not come back — no
// status at all (the connection, a deadline, a cut body) or a 5xx a gateway
// may have given for a backend that applied the request — and a success
// without an id are reconciled by name.
func lostCreate(ctx context.Context, tool string, list func(context.Context) ([]map[string]any, error), kind, name string, created map[string]any, getHint string, createErr error) (string, bool) {
	c := decls[tool].Created
	idField, listTool := c.lostField(), c.list
	if idField == "" || listTool == "" {
		panic("tools: lostCreate for " + tool + ", whose Decl.Created declare no id field or list")
	}
	statusCode := apiStatus(createErr)
	network := networkCreate(tool)
	declined := intent.DefiniteRefusal(statusCode)
	if network {
		declined = declined || clierrors.Reason(createErr) == clierrors.CodeNotFound
	}
	// A stack that needs a confirmed lifecycle adopts the resource only
	// through stackNamedResource, which also verifies its card.
	if declined || c.requireStatus && ctx.Value(stepExecKey{}) != nil {
		return errResult(createErr), true
	}
	items, err := list(pager.InventoryRead(ctx))
	var id, status string
	var ok bool
	if err == nil {
		var match map[string]any
		match, err = uniqueLiveMatchMode(items, name, c.arg == "", intentRowRawStatus)
		if isAmbiguousMatch(err) {
			noteStepAmbiguous(ctx)
		}
		if err == nil && match != nil {
			id = stringArg(match, "id")
			if network {
				status = madeState(match)
			} else {
				status = rowStatus(match)
			}
			ok = true
		}
	}
	if tool == "dns_record_create" && (err != nil || !ok) {
		owner, typ, _ := strings.Cut(name, "\x00")
		return errAnswer(createErr, map[string]any{"warning": i18n.Tf(
			"The DNS record %s (%s) may already exist. Check dns_records in its zone before another create.",
			"DNS-запись %s (%s) могла уже появиться. Перед повторным созданием проверьте dns_records в её зоне.",
			quoteCloud(owner), quoteCloud(strings.ToUpper(typ)))}), true
	}
	// A server-assigned identity must actually be in the recovered row.
	// A resource keyed by its input (such as a secret path) is identified by that match.
	cleanID, hasValidID := validCloudID(id)
	if err != nil || (ok && c.arg == "" && !hasValidID) {
		return errAnswer(createErr, map[string]any{"warning": i18n.Tf(
			"the %s %q may have been made and be billed: check %s by its name before any repeat — a repeat while it is not listed there may make a second",
			"%s %q мог быть создан и оплачиваться: до любого повтора проверьте %s по имени — повтор, пока его там нет, может создать второй",
			kind, name, listTool)}), true
	}
	if !ok {
		// The request went out and the list does not show what it may
		// have made: the answer sends to the read, not to a repeat.
		return errAnswer(createErr, map[string]any{"warning": i18n.Tf(
			"the create request was sent and got no answer: the %s %q may have been made though %s does not show it now — check %s again before any repeat",
			"запрос на создание отправлен, ответ не получен: %s %q мог быть создан, хотя %s сейчас его не показывает — до любого повтора проверьте %s ещё раз",
			kind, name, listTool, listTool)}), true
	}
	if !network && !strictCreateReconcile(tool) && statusCode == http.StatusRequestTimeout {
		// On HTTP 408 the create outcome is unknown: finding an entry with the
		// same name does not prove this attempt created it. Report the timeout
		// error with a read-only check hint instead of attributing creation.
		return errAnswer(createErr, map[string]any{"warning": i18n.Tf(
			"The create request timed out (HTTP 408). %s now lists %s %q, but a matching name alone does not confirm this attempt created it — inspect it with %s before retrying.",
			"Запрос на создание завершился по таймауту (HTTP 408). В %s теперь есть %s %q, но совпадение имени само по себе не подтверждает, что ресурс создала эта попытка — проверьте его через %s перед повтором.",
			listTool, kind, name, getHint)}), true
	}
	if hasValidID {
		id = cleanID
	}
	answer := "creating"
	if resourceFailed(status) {
		// A script that reads status alone must not wait for it to come up.
		answer = "failed"
	}
	out := map[string]any{"status": answer, idField: id, "resource_status": status, "created": created,
		"warning": i18n.Tf("the create answer did not come back, but the %s %q exists (id %s, status %s) and is billed", "ответ на создание не пришёл, но %s %q есть (id %s, статус %s) и оплачивается", kind, name, quoteCloud(id), quoteCloud(status)),
		"note":    i18n.Tf("Poll %s for its status.", "Статус — %s.", getHint)}
	if network {
		delete(out, "created")
		out["existing_id"] = id
		out["warning"] = i18n.Tf("The create response was lost. %s now lists the requested %s (id %s). Its creator is unknown.", "Ответ на создание потерян. Теперь %s показывает запрошенный ресурс (%s, id %s). Кто его создал, неизвестно.", listTool, kind, quoteCloud(id))
	}
	if answer == "creating" {
		if stepTool, stepArgs, cloudArg := lostCreateNextStep(tool, id, name, getHint, c); stepTool != "" {
			nextStep(out, stepTool, stepArgs)
			if cloudArg {
				cloudText(out, "next_args")
			}
		}
	}
	// The state is the list's word, the service's: marked as goingOn marks
	// it (Астра, #1952).
	cloudText(out, "resource_status")
	// Some recovered resources use a plain id rather than a typed ID.
	// Mark that field only when it came from the cloud list.
	if idField == "id" {
		cloudText(out, idField)
	}
	return toJSON(out), false
}

// lostCreateNextStep returns the machine read step (next_tool, next_args) for
// a resource recovered in lostCreate, and whether next_args carries a
// cloud-returned identifier that must be marked in _untrusted.
func lostCreateNextStep(tool, id, name, getHint string, c created) (string, map[string]any, bool) {
	trimmedID, _ := validCloudID(id)
	switch tool {
	case "ca_deploy":
		return "ca_get", map[string]any{"name": name}, false
	case "secret_create":
		return "secret_get", map[string]any{"path": name}, false
	case "cert_issue_le", "cert_import":
		if uid, ok := validCloudUUID(trimmedID); ok {
			return "cert_get", map[string]any{"id": uid}, true
		}
		if trimmedName := strings.TrimSpace(name); trimmedName != "" {
			return "cert_list", map[string]any{"name": trimmedName}, false
		}
	case "image_create":
		if uid, ok := validCloudUUID(trimmedID); ok {
			return "image_get", map[string]any{"image_id": uid}, true
		}
		if trimmedName := strings.TrimSpace(name); trimmedName != "" {
			return "image_list", map[string]any{"query": trimmedName, "type": provision.ImageTypePrivate, "all": true}, false
		}
	case "ar_create":
		if trimmedID != "" {
			return "ar_get", map[string]any{"id": trimmedID}, true
		}
	case "backup_create":
		if trimmedID != "" {
			return "backup_get", map[string]any{"backup_id": trimmedID}, true
		}
	case "disk_create":
		if trimmedID != "" {
			return "disk_get", map[string]any{"disk_id": trimmedID}, true
		}
	case "dns_zone_create":
		if trimmedID != "" {
			args := map[string]any{"id": trimmedID}
			for _, field := range strings.Fields(getHint) {
				if k, v, ok := strings.Cut(field, "="); ok && k == "type" && (v == "private" || v == "public") {
					args["type"] = v
				}
			}
			return "dns_zone_get", args, true
		}
	case "dns_record_create":
		if trimmedID != "" {
			return "dns_record_get", map[string]any{"record_id": trimmedID}, true
		}
	case "k8s_create":
		if trimmedID != "" {
			return "k8s_get", map[string]any{"cluster_id": trimmedID}, true
		}
	case "k8s_add_nodepool":
		if trimmedID != "" {
			return "k8s_nodepool_get", map[string]any{"nodepool_id": trimmedID}, true
		}
	case "kafka_create":
		if trimmedID != "" {
			return "kafka_get", map[string]any{"cluster_id": trimmedID}, true
		}
	case "lb_create":
		if trimmedID != "" {
			return "lb_get", map[string]any{"id": trimmedID}, true
		}
	case "pg_create":
		if trimmedID != "" {
			return "pg_get", map[string]any{"id": trimmedID}, true
		}
	case "redis_create":
		if trimmedID != "" {
			return "redis_get", map[string]any{"cluster_id": trimmedID}, true
		}
	case "tg_create":
		if trimmedID != "" {
			return "tg_get", map[string]any{"id": trimmedID}, true
		}
	case "subnet_create":
		if isUUID(trimmedID) {
			return "list_subnets", map[string]any{"ids": []any{trimmedID}}, true
		}
		if trimmedName := strings.TrimSpace(name); trimmedName != "" {
			return "list_subnets", map[string]any{"name": trimmedName}, false
		}
	case "snat_create":
		if isUUID(trimmedID) {
			return "snat_list", map[string]any{"ids": []any{trimmedID}}, true
		}
		if trimmedName := strings.TrimSpace(name); trimmedName != "" {
			return "snat_list", map[string]any{"name": trimmedName}, false
		}
	case "vpc_create":
		if trimmedID != "" {
			return "vpc_get", map[string]any{"id": trimmedID}, true
		}
	}
	args := map[string]any{}
	if len(c.listArgs) > 0 {
		for _, field := range strings.Fields(getHint) {
			if k, v, ok := strings.Cut(field, "="); ok && slices.Contains(c.listArgs, k) && v != "" {
				args[k] = v
			}
		}
	}
	if len(args) == 0 {
		if spec, ok := listSpecs[c.list]; ok {
			if isUUID(trimmedID) && spec.noIDs == "" {
				return c.list, map[string]any{"ids": []any{trimmedID}}, true
			}
			if trimmedName := strings.TrimSpace(name); trimmedName != "" && !strings.ContainsRune(trimmedName, '\x00') && slices.Contains(spec.args(), "name") {
				return c.list, map[string]any{"name": trimmedName}, false
			}
		}
	}
	return c.list, args, false
}

// needSpecResult is the answer of pg_create, kafka_create and redis_create
// when no specification matches the call: an error (USAGE) with the menu to
// choose from. It was status need_specification with rc 0, even with --yes:
// a create that created nothing read as success (release audit, L-30).
// fields carries the menu and what was resolved (version, zone).
func needSpecResult(specsTool, specID string, cpu, ram int, fields map[string]any) (string, bool) {
	msg := i18n.T("a specification is needed: pass specification_id, or cpu+ram matching one of available_specifications",
		"нужна конфигурация: укажите specification_id или cpu+ram одной из available_specifications")
	switch {
	case specID != "":
		msg = i18n.Tf("specification_id %q is not one of available_specifications",
			"specification_id %q нет среди available_specifications", specID)
	case cpu > 0 && ram > 0:
		msg = i18n.T("no specification matches the requested cpu and ram; pick one of available_specifications",
			"нет конфигурации с указанными cpu и ram; выберите одну из available_specifications")
	}
	fields["status"] = "need_specification"
	return errAnswer(clierrors.New(clierrors.CodeUsage, msg,
		i18n.Tf("Pass specification_id (or cpu+ram) of one of available_specifications; %s lists them all.",
			"Укажите specification_id (или cpu+ram) одной из available_specifications; полный список — %s.", specsTool)), fields), true
}

// resourceFailed reports a status of a resource that will not come up:
// FAILED of the managed services, ERROR or error_<step> of compute
// (provision.VMFailed).
func resourceFailed(status string) bool {
	return strings.Contains(strings.ToLower(status), "fail") || provision.VMFailed(status)
}
