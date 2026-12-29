// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"net/http"
	"testing"
)

func TestOrgQuotas_ForbiddenAcrossSurfaces(t *testing.T) {
	w := withParityWorld(t)
	w.rt.extra = httpFault(http.StatusForbidden, `{"message":"forbidden"}`)
	checkDenied := func(surface string, details map[string]any) {
		t.Helper()
		if details["http_status"] != float64(http.StatusForbidden) || details["access_denied"] != true ||
			details["quota_usages"] != nil || details["status"] == "unavailable" {
			t.Errorf("%s: expected denied quota read: %v", surface, details)
		}
	}
	for _, args := range [][]string{{"org", "quotas", "--json"}, {"tools", "call", "org_quotas", "--json"}} {
		code, stdout, stderr := runCLI(t, "", args...)
		env, ok := errorEnvelope(stderr)
		if !ok || code != 5 || env.Code != code || env.Reason != "API_ERROR" || stdout != "" {
			t.Errorf("%v: exit %d, stdout %q, stderr %q", args, code, stdout, stderr)
		}
		checkDenied(args[0], env.Details)
	}

	s := parityServers(t)
	for surface, raw := range map[string][]byte{
		"stdio": stdioRaw(t, s.stdio, "org_quotas", map[string]any{}),
		"http":  httpRaw(t, s.http, "org_quotas", map[string]any{}),
	} {
		answer, _ := roDecode(t, raw)
		obj := parseObject(answer.text)
		if !answer.isErr || obj["reason"] != "API_ERROR" {
			t.Errorf("%s: expected isError and API_ERROR: %s", surface, raw)
		}
		checkDenied(surface, obj)
	}
}
