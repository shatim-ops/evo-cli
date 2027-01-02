// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/pager"
)

func TestDNSRecordZoneInventoryCacheIsolation(t *testing.T) {
	reads := 0
	r := waitingRegistry(t, &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
		if req.Method != "GET" || req.URL.Path != "/v1/privateZones" {
			t.Fatalf("unexpected request %s %s", req.Method, req.URL)
		}
		reads++
		if pager.IsInventoryRead(req.Context()) {
			io.WriteString(w, `{"zones":[],"nextPageToken":"p2"}`)
		} else {
			fmt.Fprintf(w, `{"zones":[{"id":%q,"domain":"east.example."}]}`, receiptZone)
		}
		return true
	}})
	ctx := context.WithValue(t.Context(), callRecordsKey{}, &callRecords{})
	for range 2 {
		if z, err := r.dnsRecordZone(ctx, receiptZone, "private"); err != nil || z.domain != "east.example" {
			t.Fatalf("preview: domain=%q err=%v", z.domain, err)
		}
		if _, err := r.dnsRecordZone(pager.InventoryRead(ctx), receiptZone, ""); !pager.IsIncomplete(err) {
			t.Fatalf("inventory reused a preview result: %v", err)
		}
	}
	if reads != 2 {
		t.Fatalf("zone requests=%d, want one per mode", reads)
	}
}

// A matching first row alone can neither settle the intent nor authorize
// a retry. The route list must reach a proven end first.
func TestNetworkRetryInventoryRequiresEnd(t *testing.T) {
	in := intent.Intent{ProjectID: raProject, Tool: "vpc_route_create", Target: "vpc_id=" + faultVPC, Name: "192.0.2.0/24"}
	for _, tc := range []struct {
		name     string
		calls    int
		complete bool
	}{
		{"end", 2, true},
		{"page limit", pager.MaxPages, false},
		{"last page error", 2, false},
		{"cycle", 3, false},
		{"empty continuation", 2, false},
		{"cursor only", 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			r := waitingRegistry(t, &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
				calls++
				if !pager.IsInventoryRead(req.Context()) || req.Method != "GET" || req.URL.Path != "/v1/vpcs/"+faultVPC+"/routes/static" {
					t.Fatalf("unexpected request or mode: %s %s", req.Method, req.URL)
				}
				if calls == 1 {
					io.WriteString(w, `{"routes":[{"id":"match","subnet":"192.0.2.0/24"}],"nextPageToken":"p2"}`)
					return true
				}
				if token := req.URL.Query().Get("pageToken"); token != fmt.Sprintf("p%d", calls) || calls > tc.calls {
					t.Fatalf("unexpected page %d, token %q", calls, token)
				}
				switch tc.name {
				case "end":
					io.WriteString(w, `{"routes":[]}`)
				case "last page error":
					w.WriteHeader(http.StatusNotFound)
				case "empty continuation":
					io.WriteString(w, `{"routes":[],"nextPageToken":"p3"}`)
				case "cursor only":
					io.WriteString(w, `{"nextPageToken":"p3"}`)
				default:
					next := calls + 1
					if tc.name == "cycle" && calls == 3 {
						next = 2
					}
					fmt.Fprintf(w, `{"routes":[{"id":"other-%d","subnet":"198.51.100.0/24"}],"nextPageToken":"p%d"}`, calls, next)
				}
				return true
			}})
			id, row, complete := r.observeNetwork(t.Context(), in, raProject)
			if calls != tc.calls || complete != tc.complete || complete && id != "match" || !complete && (id != "" || row != nil) {
				t.Fatalf("calls=%d complete=%v id=%q row=%v", calls, complete, id, row)
			}
		})
	}
}

func TestIntentDNSInventoryGapCannotConfirmAbsence(t *testing.T) {
	in := intent.Intent{ProjectID: raProject, Tool: "dns_record_create", Target: "zone_id=" + receiptZone, Name: "www\x00a"}
	reads := 0
	r := waitingRegistry(t, &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
		if req.Method != "GET" || !pager.IsInventoryRead(req.Context()) {
			t.Fatalf("expected inventory GET, got %s %s", req.Method, req.URL)
		}
		switch req.URL.Path {
		case "/v1/publicZones":
			fmt.Fprintf(w, `{"zones":[{"id":%q,"domain":"east.example.","projectId":%q}]}`, receiptZone, raProject)
		case "/v1/publicRecordsSole":
			reads++
			if reads == 1 {
				io.WriteString(w, `{"records":[{"id":"other","name":"other.east.example.","type":"A"}],"nextPageToken":"p2"}`)
			} else {
				io.WriteString(w, `{"records":[],"nextPageToken":"p3"}`)
			}
		default:
			t.Fatalf("unexpected request %s", req.URL)
		}
		return true
	}})
	_, settled, id, _, row, absent := r.checkListedResourceDetail(t.Context(), in, raProject, "")
	if reads != 2 || settled || id != "" || row != nil || absent {
		t.Fatalf("reads=%d settled=%v id=%q row=%v absent=%v", reads, settled, id, row, absent)
	}
}
