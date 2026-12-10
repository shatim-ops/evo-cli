// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package provision

import (
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
)

var quotaCodePattern = regexp.MustCompile(`^[a-z0-9_]{0,50}quota_exceeded$`)

// IsQuotaError reports whether an error looks like a Cloud.ru quota rejection.
func IsQuotaError(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "quota") || strings.Contains(s, "organization_quota_exceeded")
}

// QuotaCategory reports whether err is a structured Cloud.ru quota refusal
// (explicitly flagged on StatusError or carrying a valid *quota_exceeded code
// in its JSON body). HTTP 408 (unknown outcome) is never a quota refusal.
func QuotaCategory(err error) bool {
	var se *StatusError
	if !errors.As(err, &se) || se.Status == http.StatusRequestTimeout {
		return false
	}
	if se.Quota {
		return true
	}
	var body []struct {
		Code string `json:"code"`
	}
	if json.Unmarshal([]byte(se.Body), &body) != nil || len(body) == 0 {
		return false
	}
	return quotaCodePattern.MatchString(body[0].Code)
}
