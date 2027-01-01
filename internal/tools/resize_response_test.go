// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"net/http"
	"sync/atomic"
	"testing"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/intent"
)

type resizeProxy struct {
	*stateWorldRT
	mime  string
	empty bool
}

func (p resizeProxy) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := p.stateWorldRT.RoundTrip(req)
	if err == nil && req.Method == http.MethodPut {
		if p.mime != "" {
			resp.Header.Set("Content-Type", p.mime)
		}
		if p.empty {
			resp.Body.Close()
			resp.Body = http.NoBody
		}
	}
	return resp, err
}

// A second PUT would succeed, concealing the first answer from the caller.
func TestDiskResize_Response(t *testing.T) {
	const api = clierrors.CodeAPIError
	for _, tc := range []struct {
		name             string
		status           int
		mime, body, want string
	}{
		{"redirect", 307, "", "", api},
		{"rate", 429, "", "", clierrors.CodeAPIRateLimited},
		{"proxy", 403, "text/html", "<html>", api},
		{"empty-proxy", 403, "text/html", "", api},
		{"empty-login", 401, "application/xhtml+xml", "", api},
		{"plain-401", 401, "text/plain", "Unauthorized", clierrors.CodeAuthExpired},
		{"plain-429", 429, "text/plain", "Too Many Requests", clierrors.CodeAPIRateLimited},
		{"plain-html", 429, "text/plain", "<html>busy</html>", api},
		{"empty", 200, "", "", api},
		{"object", 200, "", "{}", api},
		{"null", 200, "", "null", api},
		{"partial", 206, "", `{"size":30}`, api},
		{"trailing", 200, "", `{"size":30}{}`, api},
		{"maintenance", 200, "", `{"message":"maintenance"}`, api},
		{"error", 200, "", `{"error":{"code":"failed"},"size":30}`, api},
		{"error-text", 200, "", `{"error":"failed","size":30}`, api},
		{"other-disk", 200, "", `{"id":"other","size":30}`, api},
		{"invalid-id", 200, "", `{"id":null,"size":30}`, api},
		{"null-size", 200, "", `{"size":null}`, api},
		{"string-size", 200, "", `{"size":"30"}`, api},
		{"zero-size", 200, "", `{"size":0}`, api},
		{"negative-size", 200, "", `{"size":-1}`, api},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var rejected atomic.Int32
			old := httpretry.OnTokenRejected(func(string) { rejected.Add(1) })
			t.Cleanup(func() { httpretry.OnTokenRejected(old) })
			rt := diskStateWorld("disk_resize", "available")
			read := rt.handle
			rt.handle = func(r *http.Request) (int, string) {
				if r.Method == http.MethodPut && rt.writes() == 1 {
					return tc.status, tc.body
				}
				return read(r)
			}
			m, answer, failed := callNamed(t, stateWorldReg(t, resizeProxy{rt, tc.mime, tc.body == ""}), "disk_resize", diskStateArgs("disk_resize", true))
			pending := intent.Pending(contractRecords)
			if tc.want != api {
				if len(pending) != 0 {
					t.Fatal("receipt kept after a definite refusal")
				}
			} else if len(pending) != 1 || !pending[0].Sent || pending[0].Tool != "disk_resize" {
				t.Fatal("missing sent receipt")
			}
			reason, _ := m["reason"].(string)
			if tc.status == 401 && rejected.Load() != 1 {
				t.Fatalf("rejected hook called %d times", rejected.Load())
			}
			if !failed || rt.writes() != 1 || reason != tc.want || answerOutcomeUnknown(answer) != (tc.want == api) {
				t.Fatalf("writes=%d answer=%s", rt.writes(), answer)
			}
		})
	}
}
