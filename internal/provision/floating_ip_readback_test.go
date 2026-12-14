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
		{name: "service detail floating ip not found", status: 404, body: `{"detail":"floating IP not found"}`, wantReason: clierrors.CodeNotFound},
		{name: "service detail floating ip with matching id not found", status: 404, body: `{"detail":"Floating IP fip-1 not found"}`, wantReason: clierrors.CodeNotFound},
		{name: "service detail floating ip with id syntax matching", status: 404, body: `{"detail":"Floating IP with id 'fip-1' does not exist."}`, wantReason: clierrors.CodeNotFound},
		{name: "service code floating_ip_not_found with short message", status: 404, body: `{"code":"floating_ip_not_found","message":"Not found"}`, wantReason: clierrors.CodeNotFound},
		{name: "service code floating_ip_not_found with resource not found", status: 404, body: `{"code":"floating_ip_not_found","message":"resource not found"}`, wantReason: clierrors.CodeNotFound},
		{name: "service numeric 404 with floating ip matching id", status: 404, body: `{"code":404,"message":"Floating IP fip-1 is not found"}`, wantReason: clierrors.CodeNotFound},
		{name: "service matching message and detail", status: 404, body: `{"message":"Floating IP fip-1 not found","detail":"floating ip fip-1 not found"}`, wantReason: clierrors.CodeNotFound},
		{name: "generic message resource not found without service code", status: 404, body: `{"message":"resource not found"}`, wantReason: clierrors.CodeAPIError},
		{name: "generic detail resource not found without service code", status: 404, body: `{"detail":"resource not found"}`, wantReason: clierrors.CodeAPIError},
		{name: "generic code 404 resource not found", status: 404, body: `{"code":404,"message":"resource not found"}`, wantReason: clierrors.CodeAPIError},
		{name: "generic string not_found resource not found", status: 404, body: `{"code":"not_found","message":"resource not found"}`, wantReason: clierrors.CodeAPIError},
		{name: "generic detail not found without resource proof", status: 404, body: `{"detail":"not found"}`, wantReason: clierrors.CodeAPIError},
		{name: "gateway detail route not found", status: 404, body: `{"detail":"route not found"}`, wantReason: clierrors.CodeAPIError},
		{name: "conflicting message and detail", status: 404, body: `{"message":"floating IP not found","detail":"route not found"}`, wantReason: clierrors.CodeAPIError},
		{name: "conflicting message and capitalized Detail", status: 404, body: `{"message":"floating IP not found","Detail":"other"}`, wantReason: clierrors.CodeAPIError},
		{name: "conflicting message and empty detail", status: 404, body: `{"message":"floating IP not found","detail":""}`, wantReason: clierrors.CodeAPIError},
		{name: "conflicting message and non-string detail", status: 404, body: `{"message":"floating IP not found","detail":{"reason":"other"}}`, wantReason: clierrors.CodeAPIError},
		{name: "conflicting message and detail with service code", status: 404, body: `{"code":"floating_ip_not_found","message":"floating IP not found","detail":"project not found"}`, wantReason: clierrors.CodeAPIError},
		{name: "conflicting message and capitalized Detail with service code", status: 404, body: `{"code":"floating_ip_not_found","message":"floating IP not found","Detail":"project not found"}`, wantReason: clierrors.CodeAPIError},
		{name: "foreign capitalized Code with floating ip message", status: 404, body: `{"Code":"project_not_found","message":"floating IP not found"}`, wantReason: clierrors.CodeAPIError},
		{name: "foreign capitalized Code with floating ip detail", status: 404, body: `{"Code":"project_not_found","detail":"Floating IP fip-1 not found"}`, wantReason: clierrors.CodeAPIError},
		{name: "case-conflicting duplicate detail keys", status: 404, body: `{"detail":"floating IP not found","Detail":"floating IP not found"}`, wantReason: clierrors.CodeAPIError},
		{name: "case-conflicting duplicate detail keys with conflict", status: 404, body: `{"detail":"floating IP not found","Detail":"other"}`, wantReason: clierrors.CodeAPIError},
		{name: "case-conflicting duplicate code keys", status: 404, body: `{"code":"floating_ip_not_found","Code":"project_not_found","message":"floating IP not found"}`, wantReason: clierrors.CodeAPIError},
		{name: "case-conflicting duplicate message keys", status: 404, body: `{"message":"floating IP not found","Message":"floating IP not found"}`, wantReason: clierrors.CodeAPIError},
		{name: "floating ip message with different id", status: 404, body: `{"detail":"Floating IP 10000000-0000-4000-8000-000000000009 not found"}`, wantReason: clierrors.CodeAPIError},
		{name: "capitalized Detail naming different id", status: 404, body: `{"Detail":"Floating IP fip-other not found"}`, wantReason: clierrors.CodeAPIError},
		{name: "service code floating_ip_not_found with different id", status: 404, body: `{"code":"floating_ip_not_found","message":"Floating IP fip-other not found"}`, wantReason: clierrors.CodeAPIError},
		{name: "code 5 resource not found with conflicting capitalized Detail", status: 404, body: `{"code":5,"message":"resource not found","Detail":"route not found"}`, wantReason: clierrors.CodeAPIError},
		{name: "gone with conflicting capitalized Detail", status: 404, body: `{"message":"gone","Detail":"route not found"}`, wantReason: clierrors.CodeAPIError},
		{name: "gone with foreign capitalized Code", status: 404, body: `{"Code":"project_not_found","message":"gone"}`, wantReason: clierrors.CodeAPIError},
		{name: "capitalized ERROR_MSG gateway field", status: 404, body: `{"ERROR_MSG":"Route not found","message":"floating IP not found"}`, wantReason: clierrors.CodeAPIError},
		{name: "dependent object interface for floating ip", status: 404, body: `{"detail":"interface for floating IP fip-1 not found"}`, wantReason: clierrors.CodeAPIError},
		{name: "dependent object floating ip interface", status: 404, body: `{"detail":"floating IP fip-1 interface not found"}`, wantReason: clierrors.CodeAPIError},
		{name: "dependent object floating ip attachment", status: 404, body: `{"message":"floating IP attachment does not exist"}`, wantReason: clierrors.CodeAPIError},
		{name: "dependent object subnet of floating ip", status: 404, body: `{"detail":"subnet of floating IP not found"}`, wantReason: clierrors.CodeAPIError},
		{name: "service absence without receipt proof", status: 404, body: `{"code":5,"message":"not found"}`, wantReason: clierrors.CodeAPIError},
		{name: "gateway not found", status: 404, body: `{"code":5,"message":"Not Found"}`, wantReason: clierrors.CodeAPIError},
		{name: "conflicting codes", status: 404, body: `{"code":"project_not_found","code":"floating_ip_not_found","message":"floating IP not found"}`, wantReason: clierrors.CodeAPIError},
		{name: "conflicting messages", status: 404, body: `[{"message":"route not found","message":"gone"}]`, wantReason: clierrors.CodeAPIError},
		{name: "mixed gateway and resource", status: 404, body: `{"error_msg":"Route not found","message":"gone"}`, wantReason: clierrors.CodeAPIError},
		{name: "gateway route not found", status: 404, body: `{"code":5,"message":"route not found"}`, wantReason: clierrors.CodeAPIError},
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

			got, err := ReadFloatingIPForCleanup(t.Context(), adapter, id)
			if reason := clierrors.Reason(err); reason != tc.wantReason {
				t.Fatalf("GetFloatingIP: reason %q, want %q (err %v)", reason, tc.wantReason, err)
			}
			if err != nil && got != nil || err == nil && (got == nil || got.ID != id) {
				t.Errorf("GetFloatingIP: card %+v, err %v", got, err)
			}
		})
	}
}

func TestListFloatingIPs_WithCompleteListRequiresTotal(t *testing.T) {
	srv, adapter := setupTestServer(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/floating-ips" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"items":[{"id":"00000021-1111-4111-8111-000000000021","name":"fip-1","ip_address":"203.0.113.10","state":"in_use"}]}`)
	})
	defer srv.Close()

	// Compatible mode remains backward-compatible for read listings.
	if got, err := adapter.ListFloatingIPs(t.Context(), "p"); err != nil || len(got) != 1 {
		t.Fatalf("compatible ListFloatingIPs: got=%d err=%v", len(got), err)
	}
	// Complete-list mode fails closed when total is omitted.
	if _, err := adapter.ListFloatingIPs(WithCompleteList(t.Context()), "p"); err == nil || !IsIncompleteList(err) || clierrors.Reason(err) != clierrors.CodeAPIError {
		t.Fatalf("WithCompleteList ListFloatingIPs: expected incomplete API_ERROR, got %v", err)
	}
}

func TestListFloatingIPs_WithCompleteListEnvelopeMatrix(t *testing.T) {
	const (
		fip1 = `{"id":"00000021-1111-4111-8111-000000000021","name":"fip-1","ip_address":"203.0.113.10","state":"available"}`
		fip2 = `{"id":"00000021-1111-4111-8111-000000000022","name":"fip-2","ip_address":"203.0.113.11","state":"available"}`
	)

	cases := []struct {
		name           string
		pages          []string
		lastStatus     int
		wantStrictRows int // -1 means incomplete API_ERROR
		wantCompatRows int // -1 means error
	}{
		{
			name:           "short page without total",
			pages:          []string{`{"items":[` + fip1 + `]}`},
			lastStatus:     http.StatusOK,
			wantStrictRows: -1,
			wantCompatRows: 1,
		},
		{
			name:           "inconsistent total across pages",
			pages:          []string{`{"items":[` + fip1 + `],"total":3,"offset":0}`, `{"items":[` + fip2 + `],"total":2,"offset":1}`},
			lastStatus:     http.StatusOK,
			wantStrictRows: -1,
			wantCompatRows: -1,
		},
		{
			name:           "inconsistent total smaller than items",
			pages:          []string{`{"items":[` + fip1 + `,` + fip2 + `],"total":1}`},
			lastStatus:     http.StatusOK,
			wantStrictRows: -1,
			wantCompatRows: -1,
		},
		{
			name:           "incomplete page sequence (404 on page 2)",
			pages:          []string{`{"items":[` + fip1 + `],"total":2,"offset":0}`, `{"message":"not found"}`},
			lastStatus:     http.StatusNotFound,
			wantStrictRows: -1,
			wantCompatRows: -1,
		},
		{
			name:           "incomplete page sequence (empty page 2 before total)",
			pages:          []string{`{"items":[` + fip1 + `],"total":2,"offset":0}`, `{"items":[],"total":2,"offset":1}`},
			lastStatus:     http.StatusOK,
			wantStrictRows: -1,
			wantCompatRows: -1,
		},
		{
			name:           "bare JSON array rejected in strict mode, accepted in compatible mode",
			pages:          []string{`[` + fip1 + `]`},
			lastStatus:     http.StatusOK,
			wantStrictRows: -1,
			wantCompatRows: 1,
		},
		{
			name:           "empty bare JSON array rejected in strict mode, accepted in compatible mode",
			pages:          []string{`[]`},
			lastStatus:     http.StatusOK,
			wantStrictRows: -1,
			wantCompatRows: 0,
		},
		{
			name:           "row with missing id rejected in strict mode",
			pages:          []string{`{"items":[` + fip1 + `,{"name":"fip-2","ip_address":"203.0.113.11","state":"available"}],"total":2,"offset":0}`},
			lastStatus:     http.StatusOK,
			wantStrictRows: -1,
			wantCompatRows: 2,
		},
		{
			name:           "row with empty id rejected in strict mode",
			pages:          []string{`{"items":[` + fip1 + `,{"id":"","name":"fip-2","ip_address":"203.0.113.11","state":"available"}],"total":2,"offset":0}`},
			lastStatus:     http.StatusOK,
			wantStrictRows: -1,
			wantCompatRows: 2,
		},
		{
			name:           "row with whitespace id rejected in strict mode",
			pages:          []string{`{"items":[` + fip1 + `,{"id":"   ","name":"fip-2","ip_address":"203.0.113.11","state":"available"}],"total":2,"offset":0}`},
			lastStatus:     http.StatusOK,
			wantStrictRows: -1,
			wantCompatRows: 2,
		},
		{
			name:           "sole row with whitespace id rejected in strict mode",
			pages:          []string{`{"items":[{"id":"   ","name":"fip-1","ip_address":"203.0.113.10","state":"available"}],"total":1,"offset":0}`},
			lastStatus:     http.StatusOK,
			wantStrictRows: -1,
			wantCompatRows: 1,
		},
		{
			name:           "complete multi-page envelope",
			pages:          []string{`{"items":[` + fip1 + `],"total":2,"offset":0}`, `{"items":[` + fip2 + `],"total":2,"offset":1}`},
			lastStatus:     http.StatusOK,
			wantStrictRows: 2,
			wantCompatRows: 2,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runMode := func(strict bool, want int) {
				calls := 0
				srv, adapter := setupTestServer(func(w http.ResponseWriter, r *http.Request) {
					calls++
					idx := calls - 1
					if idx >= len(tc.pages) {
						idx = len(tc.pages) - 1
					}
					w.Header().Set("Content-Type", "application/json")
					if calls == len(tc.pages) {
						w.WriteHeader(tc.lastStatus)
					}
					_, _ = io.WriteString(w, tc.pages[idx])
				})
				defer srv.Close()

				ctx := t.Context()
				if strict {
					ctx = WithCompleteList(ctx)
				}
				got, err := adapter.ListFloatingIPs(ctx, "p")
				if want < 0 {
					if err == nil || clierrors.Reason(err) != clierrors.CodeAPIError || !IsIncompleteList(err) {
						t.Fatalf("strict=%v: got len=%d err=%v (reason=%s incomplete=%v), want incomplete API_ERROR",
							strict, len(got), err, clierrors.Reason(err), IsIncompleteList(err))
					}
					return
				}
				if err != nil || len(got) != want {
					t.Fatalf("strict=%v: got len=%d err=%v, want %d", strict, len(got), err, want)
				}
			}
			runMode(true, tc.wantStrictRows)
			runMode(false, tc.wantCompatRows)
		})
	}
}
