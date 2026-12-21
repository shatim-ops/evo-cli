// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package errors

import (
	"net/http"
	"strings"

	"github.com/shatim-ops/evo-cli/internal/i18n"
)

// cloudKnownRule maps a known Cloud.ru API error response to a specific
// CLIError code and actionable hint. Rules are evaluated in table order.
type cloudKnownRule struct {
	service string
	status  int
	exact   string // case-insensitive exact match of the trimmed cloud response body
	code    string
	hint    func() string
}

var cloudKnown = []cloudKnownRule{
	{
		service: "container-apps",
		status:  499,
		exact:   "instance type by resources not found",
		code:    CodeUsage,
		hint:    caInstanceTypeHint,
	},
}

func matchCloudKnown(service string, status int, body string) (code, hint string, ok bool) {
	trimmed := strings.TrimSpace(body)
	for _, r := range cloudKnown {
		if r.service != service || r.status != status {
			continue
		}
		if r.exact != "" && !strings.EqualFold(trimmed, r.exact) {
			continue
		}
		h := ""
		if r.hint != nil {
			h = r.hint()
		}
		return r.code, h, true
	}
	if status == http.StatusRequestTimeout {
		return CodeAPIError, RequestTimeoutHint(), true
	}
	return "", "", false
}

// RequestTimeoutHint is the actionable hint for HTTP 408 Request Timeout:
// unlike 400/409/422, a 408 leaves the outcome unknown because the request may
// already have been applied in Cloud.ru.
func RequestTimeoutHint() string {
	return i18n.T(
		"Request timed out (HTTP 408); the outcome is unknown. Check the actual result in Cloud.ru before retrying.",
		"Истёк таймаут запроса (HTTP 408); исход операции неизвестен. Проверьте фактический результат в Cloud.ru перед повтором.",
	)
}

func caInstanceTypeHint() string {
	return i18n.T(
		"Container Apps accepts only fixed vCPU and RAM pairs (default: cpu=0.1, memory=256Mi). Pick a supported cpu and memory pair in the Cloud.ru Container Apps documentation: https://cloud.ru/docs/container-apps-evolution/ug/topics/quickstart",
		"Container Apps принимает только фиксированные пары vCPU и RAM (по умолчанию cpu=0.1, memory=256Mi). Выберите допустимую пару параметров cpu и memory по документации Cloud.ru Container Apps: https://cloud.ru/docs/container-apps-evolution/ug/topics/quickstart",
	)
}
