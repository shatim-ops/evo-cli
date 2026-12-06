// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package errors

import (
	"strings"

	"github.com/shatim-ops/evo-cli/internal/i18n"
)

// cloudKnownRule maps a known Cloud.ru API error response to a specific
// CLIError code and actionable hint. Rules are evaluated in table order.
type cloudKnownRule struct {
	service string
	status  int
	needle  string // case-insensitive substring of the cloud response body
	code    string
	hint    func() string
}

var cloudKnown = []cloudKnownRule{
	{
		service: "container-apps",
		status:  499,
		needle:  "instance type by resources not found",
		code:    CodeUsage,
		hint:    caInstanceTypeHint,
	},
}

func matchCloudKnown(service string, status int, body string) (code, hint string, ok bool) {
	lower := strings.ToLower(body)
	for _, r := range cloudKnown {
		if r.service != service || r.status != status {
			continue
		}
		if r.needle != "" && !strings.Contains(lower, r.needle) {
			continue
		}
		h := ""
		if r.hint != nil {
			h = r.hint()
		}
		return r.code, h, true
	}
	return "", "", false
}

func caInstanceTypeHint() string {
	return i18n.T(
		"Container Apps accepts only fixed vCPU and RAM pairs (default: cpu=0.1, memory=256Mi). Pick a supported cpu and memory pair in the Cloud.ru Container Apps documentation: https://cloud.ru/docs/container-apps-evolution",
		"Container Apps принимает только фиксированные пары vCPU и RAM (по умолчанию --cpu 0.1 и --memory 256Mi). Выберите допустимую пару --cpu и --memory по документации Cloud.ru Container Apps: https://cloud.ru/docs/container-apps-evolution",
	)
}
