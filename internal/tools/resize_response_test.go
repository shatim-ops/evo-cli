// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"net/http"
	"testing"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/intent"
)

type resizeProxy struct{ *stateWorldRT }

func (p resizeProxy) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := p.stateWorldRT.RoundTrip(req)
	if err == nil && resp.StatusCode == http.StatusForbidden {
		resp.Header.Set("Content-Type", "text/html")
	}
	return resp, err
}

// A second PUT would succeed, concealing the first answer from the caller.
func TestDiskResize_Response(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"redirect", 307, ""},
		{"rate", 429, ""},
		{"proxy", 403, "<html>"},
		{"empty", 200, ""},
		{"object", 200, "{}"},
		{"null", 200, "null"},
		{"partial", 206, `{"size":30}`},
		{"trailing", 200, `{"size":30}{}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := diskStateWorld("disk_resize", "available")
			read := rt.handle
			rt.handle = func(r *http.Request) (int, string) {
				if r.Method == http.MethodPut && rt.writes() == 1 {
					return tc.status, tc.body
				}
				return read(r)
			}
			m, answer, failed := callNamed(t, stateWorldReg(t, resizeProxy{rt}), "disk_resize", diskStateArgs("disk_resize", true))
			pending := intent.Pending(contractRecords)
			if tc.status == http.StatusTooManyRequests {
				if len(pending) != 0 {
					t.Fatal("receipt kept after a definite refusal")
				}
			} else if len(pending) != 1 || !pending[0].Sent || pending[0].Tool != "disk_resize" {
				t.Fatal("missing sent receipt")
			}
			reason, _ := m["reason"].(string)
			want := clierrors.CodeAPIError
			if tc.status == http.StatusTooManyRequests {
				want = clierrors.CodeAPIRateLimited
			}
			if !failed || rt.writes() != 1 || reason != want || answerOutcomeUnknown(answer) != (want == clierrors.CodeAPIError) {
				t.Fatalf("writes=%d answer=%s", rt.writes(), answer)
			}
		})
	}
}
