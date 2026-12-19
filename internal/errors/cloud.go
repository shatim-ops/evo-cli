// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package errors

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/shatim-ops/evo-cli/internal/i18n"
)

// CloudError is a non-2xx HTTP response returned by a Cloud.ru service API.
// In English (EVO_LANG=en, --json, MCP) it renders as "<service> API <status>: <body>",
// preserving wire text byte-for-byte. In the Russian CLI it frames the verbatim
// cloud body in Russian (D6).
type CloudError struct {
	Service string
	Status  int
	Body    string
}

// Error renders the cloud response in the active CLI language.
func (e *CloudError) Error() string {
	body := SanitizeCloudBody(e.Body)
	if e.Service == "dns" && e.Status >= 500 && e.Status < 600 {
		if strings.TrimSpace(body) == "" {
			return i18n.Tf("%s API %d: %s", "Ошибка DNS (%s API %d). Запрос мог выполниться.%s", e.Service, e.Status, i18n.T(body, ""))
		}
		return i18n.Tf("%s API %d: %s", "Ошибка DNS (%s API %d). Запрос мог выполниться. Ответ облака: «%s»", e.Service, e.Status, body)
	}
	if e.Status == http.StatusRequestTimeout {
		if strings.TrimSpace(body) == "" {
			return i18n.Tf(
				"%s API %d: request timed out",
				"Истёк таймаут запроса (%s API %d).",
				e.Service, e.Status,
			)
		}
		return i18n.Tf(
			"%s API %d (request timed out): %s",
			"Истёк таймаут запроса (%s API %d). Ответ облака: «%s»",
			e.Service, e.Status, body,
		)
	}
	if strings.TrimSpace(body) == "" {
		return i18n.Tf(
			"%s API %d: %s",
			"Cloud.ru отклонил запрос (%s API %d).%s",
			e.Service, e.Status, i18n.T(body, ""),
		)
	}
	return i18n.Tf(
		"%s API %d: %s",
		"Cloud.ru отклонил запрос (%s API %d). Ответ облака: «%s»",
		e.Service, e.Status, body,
	)
}

// Cloud builds the error for a non-2xx Cloud.ru API response. If the response
// matches a known cloud error in cloudKnown, it returns a *CLIError with the
// mapped code and hint wrapping the *CloudError; otherwise it returns the
// *CloudError itself.
func Cloud(service string, status int, body string) error {
	return CloudWithExtra(service, status, body)
}

// CloudWithExtra is like Cloud, additionally masking any caller-supplied
// active secrets (such as the client's current bearer token or secret key)
// regardless of global registry eviction.
func CloudWithExtra(service string, status int, body string, extraSecrets ...string) error {
	clean := SanitizeCloudBodyWithExtra(body, extraSecrets...)
	return (&CloudError{Service: service, Status: status, Body: clean}).Classified()
}

// Classified maps an already sanitized response to a local error in the
// current language. Error still masks newly registered secrets at output.
func (ce *CloudError) Classified() error {
	if code, hint, ok := matchCloudKnown(ce.Service, ce.Status, ce.Body); ok {
		return Wrap(code, ce.Error(), hint, ce)
	}
	return ce
}

// CloudNote wraps a *CloudError in a *CLIError with a service-specific
// localized message and hint, appending " (<service> API <status>)". It keeps
// specialized 401/403/429 phrasing while exposing the HTTP status to
// errors.As(*CloudError).
func CloudNote(code, service string, status int, message, hint string) error {
	return Wrap(code, fmt.Sprintf("%s (%s API %d)", message, service, status), hint,
		&CloudError{Service: service, Status: status})
}
