// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"net/http"
	"net/netip"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/secretsent"
)

// fieldSet are the keys of an object a surface may show; a key's own set,
// when not nil, the keys of the object (or of each object of the list) it
// holds. A key with no set keeps a scalar or a list of scalars only.
type fieldSet map[string]fieldSet

// anyKey in a set is any key of the object: the object is a free map of
// what the call itself set (labels), shown as its scalar values only — a
// value that is an object or a list is dropped. A list under such a key
// keeps its scalar elements only (freeScalars).
const anyKey = "*"

// scalarMap is the set of such a map.
var scalarMap = fieldSet{anyKey: nil}

// publicObject is what of the answer of a write with a secret input is
// public: the object the service answered, under field, with keys.
type publicObject struct {
	field string
	keys  fieldSet
}

func noteModuleSecrets(op *ExternalOp, ctx context.Context) {
	if len(op.SecretArgs) > 0 || len(op.ObjectArgs) > 0 {
		secretsent.Note(ctx)
	}
}

// secretWrites are the tools with a secret input (CLISpec.SecretFiles):
// the service that took the secret may quote it back, in the text of a
// refusal or in a field of what it made. Their answer shows of the
// service's only the fields the specification of the object declares (the
// requests of scripts/api-contract-fields.json), and a refusal of the
// service by its class, not its text (Астра, full audit of 14.11, findings
// 02 and 03). TestSecretWrites_EveryToolWithASecretInput keeps the list
// closed.
var secretWrites = map[string]publicObject{
	"secret_create":      {field: "secret", keys: secretKeys},
	"secret_add_version": {field: "version", keys: secretVersionKeys},
	"pg_user_create":     {field: "user", keys: pgUserKeys},
	"cert_import":        {field: "certificate", keys: certificateKeys},
}

var (
	secretVersionKeys = fieldSet{"id": nil, "createdAt": nil, "state": nil}
	secretKeys        = fieldSet{"id": nil, "path": nil, "name": nil, "description": nil, "projectId": nil, "folderId": nil,
		"serviceInstanceId": nil, "kmsKeyId": nil, "labels": scalarMap, "createdAt": nil, "primary": secretVersionKeys, "versions": secretVersionKeys}
	pgRoleKeys = fieldSet{"name": nil}
	pgUserKeys = fieldSet{"id": nil, "name": nil, "cluster_id": nil, "status": nil, "created_at": nil,
		"granted_roles": pgRoleKeys, "supported_roles": pgRoleKeys}
	certificateVersionKeys = fieldSet{"id": nil, "certificateId": nil, "authorityKeyId": nil, "commonName": nil, "dnsNames": nil,
		"issuer": nil, "status": nil, "enabled": nil, "errorCode": nil, "privateKeyAlgorithm": nil, "createdAt": nil, "expiresAt": nil,
		"serverCertificate": nil, "intermediateCertificate": nil}
	certificateKeys = fieldSet{"id": nil, "name": nil, "description": nil, "type": nil, "status": nil, "errorCode": nil,
		"projectId": nil, "serviceInstanceId": nil, "kmsKeyId": nil, "labels": scalarMap, "createdAt": nil, "updatedAt": nil, "expiresAt": nil,
		"primary": certificateVersionKeys, "issueState": fieldSet{"current": certificateVersionKeys, "processing": certificateVersionKeys}}
)

// refusalKeys are the fields of a refusal of a secret write that are evo's,
// not the service's: its class, its status, what to do, which argument.
// hint and warning are kept as texts of evo only: a hint or a warning that
// quotes the service is a defect of the code that writes it, not of this
// list.
var refusalKeys = map[string]bool{
	"status": true, "reason": true, "hint": true, "warning": true, "argument": true, "format": true,
	"access_denied": true, "http_status": true, apiStatusField: true, apiLocalTimeoutField: true,
	"access_file": true, "access_file_note": true,
	"floating_ip_release_unconfirmed": true, "floating_ip_retained": true, "floating_ip_status": true,
}

// untrustedError reports an error answer whose text is a service's: its
// error or refusals marked untrusted (errAnswer, serviceText).
func untrustedError(m map[string]any) bool {
	marked, _ := m["_untrusted"].([]any)
	for _, f := range marked {
		if f == "error" || f == "refusals" {
			return true
		}
	}
	return false
}

// secretWriteAnswer is the answer of tool, a write with a secret input or
// a call that sent the cloud a value that may be a secret (secretsent), as
// a surface shows it (outer): a refusal that may carry the service's text
// by its class and status, the CLI's error alike; a success of a secret
// write with the public fields of its object. Any other answer is as it
// is. ctx is the one outer gave the handler: secretsent.Sent reads the mark
// outer's secretsent.Watch set up for this call.
func secretWriteAnswer(ctx context.Context, tool string, args map[string]any, text string, isErr bool) string {
	o, ok := secretWrites[tool]
	if !ok && !(isErr && secretsent.Sent(ctx)) {
		return text
	}
	var m map[string]any
	if json.Unmarshal([]byte(text), &m) != nil {
		return text
	}
	if !isErr {
		// The fields beside the object are evo's (status, and the id, the
		// state and the notes of a create found after a lost answer,
		// lostCreate): only the object is the service's whole answer.
		if obj, ok := m[o.field].(map[string]any); ok {
			m[o.field] = publicFields(obj, o.keys)
		}
		return toJSON(m)
	}
	reason, _ := m["reason"].(string)
	_, answered := m[apiStatusField]
	refused, _ := m[apiRefusedField].(bool)
	if !answered && !refused && !untrustedError(m) {
		return text
	}
	status := 0
	if st, ok := m[apiStatusField].(float64); ok {
		status = int(st)
	}
	unknown := !refused && intent.OutcomeUnknown(reason, status)
	var msg string
	switch {
	case status == http.StatusRequestTimeout:
		msg = i18n.Tf("%s timed out, outcome is unknown (%s, HTTP %d): the service's text is not shown, the call carried a secret",
			"Таймаут %s, исход неизвестен (%s, HTTP %d): текст сервиса не показан — вызов нёс секрет", tool, reason, status)
	case unknown && status != 0:
		msg = i18n.Tf("%s outcome is unknown (%s, HTTP %d): the service's text is not shown, the call carried a secret",
			"Исход %s неизвестен (%s, HTTP %d): текст сервиса не показан — вызов нёс секрет", tool, reason, status)
	case unknown:
		msg = i18n.Tf("%s outcome is unknown (%s): the service's text is not shown, the call carried a secret",
			"Исход %s неизвестен (%s): текст сервиса не показан — вызов нёс секрет", tool, reason)
	case status != 0:
		msg = i18n.Tf("%s refused (%s, HTTP %d): the service's text is not shown, the call carried a secret",
			"Отказ %s (%s, HTTP %d): текст сервиса не показан — вызов нёс секрет", tool, reason, status)
	default:
		msg = i18n.Tf("%s refused (%s): the service's text is not shown, the call carried a secret",
			"Отказ %s (%s): текст сервиса не показан — вызов нёс секрет", tool, reason)
	}
	out := map[string]any{"error": msg}
	for k, v := range m {
		if refusalKeys[k] {
			out[k] = v
		}
	}
	// Preserve validated floating IP identifiers when a boot FIP was either
	// retained due to an unknown VM create outcome or could not be released,
	// and keep them marked _untrusted.
	unconfirmed, _ := m["floating_ip_release_unconfirmed"].(bool)
	retained, _ := m["floating_ip_retained"].(bool)
	if unconfirmed || retained {
		var untrustedOut []string
		if id, _ := m["floating_ip_id"].(string); safeFIPID(id) {
			out["floating_ip_id"] = id
			untrustedOut = append(untrustedOut, "floating_ip_id")
		}
		if ip, _ := m["floating_ip"].(string); safeFIPAddr(ip) {
			out["floating_ip"] = ip
			untrustedOut = append(untrustedOut, "floating_ip")
		}
		if len(untrustedOut) > 0 {
			out["_untrusted"] = untrustedOut
		}
	}
	// Keep evo's structured refusal cause (e.g. quota) while dropping platform
	// free-text. On an unknown outcome (such as HTTP 408 or 5xx), never carry
	// a definite-refusal cause.
	if !unknown {
		if d, _ := m["details"].(map[string]any); d != nil && d["cause"] != nil {
			out["details"] = map[string]any{"cause": d["cause"]}
		}
	}
	hint, _ := out["hint"].(string)
	switch {
	case status == http.StatusRequestTimeout:
		// 408 has an unknown outcome (intent.OutcomeUnknown == true): the
		// service may have applied the write (for example, added a secret
		// version or created a VM). Never leave an empty hint, a
		// "see message above" hint, a generic unredacted timeout hint, or a
		// definite-refusal quota hint; keep specific unknown-outcome hints
		// (such as pgCreateOfExisting or VM-list hints).
		if hint == "" || hint == clierrors.RequestTimeoutHint() || provision.IsRejectedSeeMessageHint(hint) || isQuotaHint(hint) {
			out["hint"] = hiddenTimeoutHint()
		}
	case unknown:
		// 5xx or a lost answer also has an unknown outcome: keep specific
		// domain hints (such as pgCreateOfExisting), replace empty or
		// definite-refusal hints with a generic unknown-outcome hint.
		if hint == "" || provision.IsRejectedSeeMessageHint(hint) || isQuotaHint(hint) {
			out["hint"] = hiddenUnknownHint()
		}
	case status == http.StatusTooManyRequests:
		// 429 is a temporary rate limit: never apply the "rejected,
		// do not repeat without changing parameters" hint. Drop a
		// "see message above" hint if an upstream adapter attached one
		// because the service message is hidden.
		if provision.IsRejectedSeeMessageHint(hint) {
			delete(out, "hint")
		}
	case provision.IsRejectedSeeMessageHint(hint) || (hint == "" && (refused || isHiddenClientRejection(status))):
		out["hint"] = hiddenRefusalHint(status)
	}
	if c := callerOf(ctx); c != nil && c.Err != nil {
		hint, _ := out["hint"].(string)
		ce := clierrors.New(reason, msg, hint)
		if af, ok := out["access_file"].(string); ok && af != "" {
			ce.Details = map[string]any{"access_file": af}
		}
		c.Err = ce
	}
	return toJSON(out)
}

// isHiddenClientRejection reports an HTTP 4xx status that is a definite
// rejection of request parameters or resource state rather than an unknown
// outcome (408 Request Timeout) or a temporary rate limit (429 Too Many
// Requests).
func isHiddenClientRejection(status int) bool {
	return intent.DefiniteRefusal(status) && status != http.StatusTooManyRequests
}

// isQuotaHint reports an exact quota-refusal hint (quotaHint) claiming that
// repeating the call will fail the same way. Exact matching ensures a cloud
// resource name embedded in another hint (e.g. pgCreateOfExisting) is never
// misclassified as a quota hint.
func isQuotaHint(hint string) bool {
	return hint == quotaHintEN(false) || hint == quotaHintRU(false) ||
		hint == quotaHintEN(true) || hint == quotaHintRU(true)
}

func hiddenTimeoutHint() string {
	return i18n.T(
		"Request timed out (HTTP 408) and the outcome is unknown; the service's details are hidden because the call carried a secret. Check the actual result before retrying to avoid duplicates.",
		"Истекло время ожидания запроса (HTTP 408), исход операции неизвестен; детали ответа сервиса скрыты, так как вызов нёс секрет. Проверьте фактический результат перед повтором, чтобы избежать дублей.")
}

func hiddenUnknownHint() string {
	return i18n.T(
		"The outcome is unknown; the service's details are hidden because the call carried a secret. Check the actual result before retrying to avoid duplicates.",
		"Исход операции неизвестен; детали ответа сервиса скрыты, так как вызов нёс секрет. Проверьте фактический результат перед повтором, чтобы избежать дублей.")
}

func safeFIPID(id string) bool {
	if len(id) == 0 || len(id) > 128 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.') {
			return false
		}
	}
	return true
}

func safeFIPAddr(ip string) bool {
	if ip == "" {
		return false
	}
	_, err := netip.ParseAddr(ip)
	return err == nil
}

func hiddenRefusalHint(status int) string {
	if isHiddenClientRejection(status) {
		return i18n.T(
			"Cloud.ru rejected the request; the service's details are hidden because the call carried a secret. Do not repeat the same call unchanged: check the request parameters and resource state, or inspect the error in the Cloud.ru console.",
			"Cloud.ru отклонил запрос; детали ответа сервиса скрыты, так как вызов нёс секрет. Не повторяйте тот же вызов без изменений: проверьте параметры запроса и состояние ресурсов или посмотрите ошибку в консоли Cloud.ru.")
	}
	return i18n.T(
		"The service's details are hidden because the call carried a secret. Do not repeat the same call unchanged: check the request parameters and resource state, or inspect the error in the Cloud.ru console.",
		"Детали ответа сервиса скрыты, так как вызов нёс секрет. Не повторяйте тот же вызов без изменений: проверьте параметры запроса и состояние ресурсов или посмотрите ошибку в консоли Cloud.ru.")
}

// publicFields is obj with the keys of keys only: an object or a list of
// objects under a key with a set of its own the same way, a value under a
// key with none only when it is no object.
func publicFields(obj map[string]any, keys fieldSet) map[string]any {
	out := make(map[string]any, len(keys))
	for k, sub := range keys {
		v, ok := obj[k]
		if !ok {
			continue
		}
		if kept, ok := publicValue(v, sub); ok {
			out[k] = kept
		}
	}
	return out
}

func publicValue(v any, keys fieldSet) (any, bool) {
	if _, free := keys[anyKey]; free {
		return freeScalars(v), true
	}
	switch x := v.(type) {
	case map[string]any:
		if keys == nil {
			return nil, false
		}
		return publicFields(x, keys), true
	case []any:
		out := make([]any, 0, len(x))
		for _, e := range x {
			if kept, ok := publicValue(e, keys); ok {
				out = append(out, kept)
			}
		}
		return out, true
	default:
		return v, true
	}
}

// freeScalars is v under a key of a free map (anyKey): a map keeps its
// pairs whose value is a scalar, a list its scalar elements; an object or
// a list inside either is dropped, at any depth.
func freeScalars(v any) any {
	scalar := func(e any) bool {
		switch e.(type) {
		case map[string]any, []any:
			return false
		}
		return true
	}
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			if scalar(e) {
				out[k] = e
			}
		}
		return out
	case []any:
		out := make([]any, 0, len(x))
		for _, e := range x {
			if scalar(e) {
				out = append(out, e)
			}
		}
		return out
	default:
		return v
	}
}
