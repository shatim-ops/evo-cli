// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package provision

import (
	"fmt"
	"net/http"
	"testing"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
)

func TestGetDiskRequiresACompleteReply(t *testing.T) {
	const card = `{"id":"disk-test"}`
	for _, tc := range []struct {
		name, body         string
		status             int
		partial, truncated bool
		wantReason         string
	}{
		{"exact card", card, 200, false, false, ""},
		{"ambiguous JSON", card + card, 200, false, false, clierrors.CodeAPIError},
		{"truncated card", card, 200, false, true, clierrors.CodeAPIError},
		{"partial card", card, 206, false, false, clierrors.CodeAPIError},
		{"accepted", card, 202, false, false, clierrors.CodeAPIError},
		{"service absence", `{"message":"disk not found"}`, 404, false, false, clierrors.CodeNotFound},
		{"gateway without a service reply", "", 404, false, false, clierrors.CodeAPIError},
		{"gateway HTML", "<html>route not found</html>", 404, false, false, clierrors.CodeAPIError},
		{"truncated absence", `{"message":"disk not found"}`, 404, false, true, clierrors.CodeAPIError},
		{"partial absence", `{"message":"disk not found"}`, 404, true, false, clierrors.CodeAPIError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, adapter := setupTestServer(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/api/v1/disks/disk-test" {
					t.Error(r.Method, r.URL)
				}
				if tc.truncated {
					w.Header().Set("Content-Length", fmt.Sprint(len(tc.body)+1))
				}
				if tc.partial {
					w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/100", len(tc.body)-1))
				}
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			})
			defer srv.Close()
			m, err := adapter.GetDisk(t.Context(), "disk-test")
			if reason := clierrors.Reason(err); reason != tc.wantReason || (err != nil && m != nil) || (err == nil && m["id"] != "disk-test") {
				t.Fatalf("card=%v err=%v reason=%s, want %s", m, err, reason, tc.wantReason)
			}
		})
	}
}
