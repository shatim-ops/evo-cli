// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package provision

import (
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
)

func TestGetFloatingIP_RequiresCompleteCardOrServiceAbsence(t *testing.T) {
	const id = "fip-1"
	const card = `{"id":"fip-1"}`
	const absent = `[{"message":"floating IP not found"}]`
	fullAtLimit := absent + strings.Repeat(" ", maxErrorBody-len(absent))
	for _, tc := range []struct {
		name         string
		status       int
		body         string
		contentRange string
		truncated    bool
		wantReason   string
	}{
		{name: "complete card", status: 200, body: card},
		{name: "two JSON values", status: 200, body: card + `{}`, wantReason: clierrors.CodeAPIError},
		{name: "partial content", status: 206, body: card, wantReason: clierrors.CodeAPIError},
		{name: "accepted without final card", status: 202, body: card, wantReason: clierrors.CodeAPIError},
		{name: "other address", status: 200, body: `{"id":"fip-2"}`, wantReason: clierrors.CodeAPIError},
		{name: "connection ends after valid card", status: 200, body: card, truncated: true, wantReason: clierrors.CodeAPIError},
		{name: "complete service error at limit", status: 404, body: fullAtLimit, wantReason: clierrors.CodeNotFound},
		{name: "service error past limit", status: 404, body: fullAtLimit + " ", wantReason: clierrors.CodeAPIError},
		{name: "partial service error", status: 404, body: absent, contentRange: "bytes 0-" + strconv.Itoa(len(absent)-1) + "/100", wantReason: clierrors.CodeAPIError},
		{name: "connection ends after valid service error", status: 404, body: absent, truncated: true, wantReason: clierrors.CodeAPIError},
		{name: "service resource not found", status: 404, body: `{"code":5,"message":"resource not found"}`, wantReason: clierrors.CodeNotFound},
		{name: "service absence without receipt proof", status: 404, body: `{"code":5,"message":"not found"}`, wantReason: clierrors.CodeAPIError},
		{name: "gateway not found", status: 404, body: `{"code":5,"message":"Not Found"}`, wantReason: clierrors.CodeAPIError},
		{name: "conflicting codes", status: 404, body: `{"code":"project_not_found","code":"floating_ip_not_found","message":"floating IP not found"}`, wantReason: clierrors.CodeAPIError},
		{name: "conflicting messages", status: 404, body: `[{"message":"route not found","message":"gone"}]`, wantReason: clierrors.CodeAPIError},
		{name: "mixed gateway and resource", status: 404, body: `{"error_msg":"Route not found","message":"gone"}`, wantReason: clierrors.CodeAPIError},
		{name: "gateway route not found", status: 404, body: `{"code":5,"message":"route not found"}`, wantReason: clierrors.CodeAPIError},
		{name: "service 410 floating ip gone", status: 410, body: `{"code":"floating_ip_gone","message":"floating ip gone"}`, wantReason: clierrors.CodeNotFound},
		{name: "service 410 floating ip deleted", status: 410, body: `[{"message":"floating IP deleted"}]`, wantReason: clierrors.CodeNotFound},
		{name: "service 410 code 5 resource gone", status: 410, body: `{"code":5,"message":"resource gone"}`, wantReason: clierrors.CodeNotFound},
		{name: "ambiguous 410 empty", status: 410, body: "", wantReason: clierrors.CodeAPIError},
		{name: "ambiguous 410 gateway html", status: 410, body: "<html>410 Gone</html>", wantReason: clierrors.CodeAPIError},
		{name: "ambiguous 410 bare gone without code", status: 410, body: `{"message":"gone"}`, wantReason: clierrors.CodeAPIError},
		{name: "ambiguous 410 route not found", status: 410, body: `{"code":"route_not_found","message":"route not found"}`, wantReason: clierrors.CodeAPIError},
		{name: "ambiguous 410 parent project not found", status: 410, body: `{"code":"project_not_found","message":"project not found"}`, wantReason: clierrors.CodeAPIError},
		{name: "ambiguous 410 wrong resource code", status: 410, body: `{"code":"disk_gone","message":"disk gone"}`, wantReason: clierrors.CodeAPIError},
		{name: "ambiguous 410 gateway error_msg", status: 410, body: `{"error_msg":"Route not found","message":"floating ip gone"}`, wantReason: clierrors.CodeAPIError},
		{name: "ambiguous 410 partial content range", status: 410, body: `{"code":"floating_ip_gone","message":"floating ip gone"}`, contentRange: "bytes 0-10/100", wantReason: clierrors.CodeAPIError},
		{name: "ambiguous 410 truncated", status: 410, body: `{"code":"floating_ip_gone","message":"floating ip gone"}`, truncated: true, wantReason: clierrors.CodeAPIError},
		{name: "ambiguous 410 bare resource gone", status: 410, body: `{"message":"resource gone"}`, wantReason: clierrors.CodeAPIError},
		{name: "ambiguous 410 generic code resource gone", status: 410, body: `{"code":"resource_gone","message":"resource gone"}`, wantReason: clierrors.CodeAPIError},
		{name: "ambiguous 410 resource gone foreign id", status: 410, body: `{"code":5,"message":"resource gone","id":"fip-other"}`, wantReason: clierrors.CodeAPIError},
		{name: "ambiguous 410 resource gone foreign resource_id", status: 410, body: `{"code":5,"message":"resource gone","resource_id":"fip-other"}`, wantReason: clierrors.CodeAPIError},
		{name: "ambiguous 410 resource gone foreign uuid", status: 410, body: `{"code":5,"message":"resource gone","uuid":"fip-other"}`, wantReason: clierrors.CodeAPIError},
		{name: "ambiguous 410 resource gone foreign project_id", status: 410, body: `{"code":5,"message":"resource gone","project_id":"proj-other"}`, wantReason: clierrors.CodeAPIError},
		{name: "ambiguous 410 profile code foreign floating_ip_id", status: 410, body: `{"code":"floating_ip_gone","message":"floating ip gone","floating_ip_id":"fip-other"}`, wantReason: clierrors.CodeAPIError},
		{name: "ambiguous 410 profile code foreign id", status: 410, body: `{"code":"floating_ip_gone","message":"floating ip gone","id":"fip-other"}`, wantReason: clierrors.CodeAPIError},
		{name: "ambiguous 410 profile code foreign project_id", status: 410, body: `{"code":"floating_ip_gone","message":"floating ip gone","project_id":"proj-other"}`, wantReason: clierrors.CodeAPIError},
		{name: "ambiguous 410 wrong resource id field", status: 410, body: `{"code":"floating_ip_gone","message":"floating ip gone","disk_id":"fip-1"}`, wantReason: clierrors.CodeAPIError},
		{name: "service 410 matching id and project", status: 410, body: `{"code":"floating_ip_gone","message":"floating ip gone","floating_ip_id":"fip-1","project_id":"proj-want"}`, wantReason: clierrors.CodeNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, adapter := setupTestServer(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/api/v1/floating-ips/"+id {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
				}
				w.Header().Set("Content-Type", "application/json")
				if tc.contentRange != "" {
					w.Header().Set("Content-Range", tc.contentRange)
				}
				if tc.truncated {
					// The JSON value fits in the body. The HTTP response does not.
					w.Header().Set("Content-Length", strconv.Itoa(len(tc.body)+1))
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			})
			defer srv.Close()

			got, err := ReadFloatingIPForCleanup(WithExpectedProject(t.Context(), "proj-want"), adapter, id)
			if reason := clierrors.Reason(err); reason != tc.wantReason {
				t.Fatalf("GetFloatingIP: reason %q, want %q (err %v)", reason, tc.wantReason, err)
			}
			if err != nil && got != nil || err == nil && (got == nil || got.ID != id) {
				t.Errorf("GetFloatingIP: card %+v, err %v", got, err)
			}
		})
	}
}
