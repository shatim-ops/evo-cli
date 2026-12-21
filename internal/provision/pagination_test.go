// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package provision

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)

// QA-9: a server that ignores offset answers the first page again. The
// walk stops on the page with no new id after two requests — and that is
// an error, the list is not complete: 100 distinct VMs of total 300 were a
// success before, and destroy and cleanup decided from them (break r4,
// R4-3). The same without a total: after a full page, a page of VMs
// already read is an error too.
func TestCompute_ListIgnoresOffsetIsError(t *testing.T) {
	for _, total := range []int{300, 0} {
		calls := 0
		srv, a := setupTestServer(func(w http.ResponseWriter, r *http.Request) {
			calls++
			var items []map[string]any
			for i := range 100 {
				items = append(items, map[string]any{"id": fmt.Sprintf("vm-%d", i), "name": fmt.Sprintf("n%d", i)})
			}
			body := map[string]any{"items": items}
			if total > 0 {
				body["total"] = total
			}
			_ = json.NewEncoder(w).Encode(body)
		})
		vms, err := a.ListVMsInProject(context.Background(), "p")
		srv.Close()
		var ce *clierrors.CLIError
		if !errors.As(err, &ce) || ce.Code != clierrors.CodeAPIError || !strings.Contains(err.Error(), "/api/v1/vms") {
			t.Fatalf("total %d: vms = %d, err = %v; want an incomplete-list error", total, len(vms), err)
		}
		if calls != 2 {
			t.Fatalf("total %d: requests = %d, want 2", total, calls)
		}
	}
}

// Without a total, an empty page or a short page is the end of the list,
// not an error.
func TestCompute_ListWithoutTotalEnds(t *testing.T) {
	for _, last := range []int{0, 7} {
		calls := 0
		srv, a := setupTestServer(func(w http.ResponseWriter, r *http.Request) {
			calls++
			n := listPageSize
			if calls == 2 {
				n = last
			}
			items := []map[string]any{}
			for i := range n {
				items = append(items, map[string]any{"id": fmt.Sprintf("vm-%d-%d", calls, i)})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
		})
		vms, err := a.ListVMsInProject(context.Background(), "p")
		srv.Close()
		if err != nil || len(vms) != listPageSize+last || calls != 2 {
			t.Fatalf("last page %d: vms = %d, requests = %d, err = %v", last, len(vms), calls, err)
		}
	}
}

// QA-9: past listMaxPages the list is not complete — an error, not a list
// cut short without a word.
func TestCompute_ListPastMaxPagesFails(t *testing.T) {
	var limits []string
	a, done := pagedServer(t, "/api/v1/subnets", (listMaxPages+5)*listPageSize, &limits)
	defer done()
	l, err := a.ListSubnets(context.Background(), "p")
	if err == nil || !strings.Contains(err.Error(), "/api/v1/subnets") {
		t.Fatalf("subnets = %d, err = %v; want an incomplete-list error", len(l), err)
	}
	if len(limits) != listMaxPages {
		t.Errorf("requests = %d, want %d", len(limits), listMaxPages)
	}
}

// A list of exactly listMaxPages full pages is whole, and one of several
// pages arrives without duplicates.
func TestCompute_ListMaxPagesExactlyIsWhole(t *testing.T) {
	for _, total := range []int{250, listMaxPages * listPageSize} {
		var limits []string
		a, done := pagedServer(t, "/api/v1/subnets", total, &limits)
		l, err := a.ListSubnets(context.Background(), "p")
		done()
		if err != nil || len(l) != total {
			t.Fatalf("total %d: subnets = %d, err = %v", total, len(l), err)
		}
		seen := map[string]bool{}
		for _, s := range l {
			if seen[s.ID] {
				t.Fatalf("total %d: duplicate %s", total, s.ID)
			}
			seen[s.ID] = true
		}
	}
}

// pagedServer serves total items under path in documented pages (limit ≤
// 100) and records every limit it was sent.
func pagedServer(t *testing.T, path string, total int, limits *[]string) (*CloudRuAdapter, func()) {
	t.Helper()
	srv, a := setupTestServer(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != path {
			http.NotFound(w, r)
			return
		}
		*limits = append(*limits, r.URL.Query().Get("limit"))
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		if limit == 0 {
			limit = 50
		}
		if limit > 100 {
			http.Error(w, `{"detail":"limit: less than or equal to 100"}`, http.StatusUnprocessableEntity)
			return
		}
		var items []map[string]any
		for i := offset; i < total && i < offset+limit; i++ {
			items = append(items, map[string]any{"id": fmt.Sprintf("x%d", i), "name": fmt.Sprintf("n%d", i)})
		}
		if items == nil {
			items = []map[string]any{}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": items, "total": total})
	})
	return a, srv.Close
}

// Compute lists are read page by page with the documented maximum limit:
// 130 subnets, 230 flavors, 120 images all arrive (api-contract §4.5, §4.7).
func TestCompute_ListsReadEveryPage(t *testing.T) {
	cases := []struct {
		path  string
		total int
		list  func(*CloudRuAdapter) (int, error)
	}{
		{"/api/v1/subnets", 130, func(a *CloudRuAdapter) (int, error) {
			l, err := a.ListSubnets(context.Background(), "p")
			return len(l), err
		}},
		{"/api/v1/flavors", 230, func(a *CloudRuAdapter) (int, error) {
			l, err := a.ListFlavors(context.Background())
			return len(l), err
		}},
		{"/api/v1/images", 120, func(a *CloudRuAdapter) (int, error) {
			l, err := a.ListImages(context.Background())
			return len(l), err
		}},
		{"/api/v1/floating-ips", 101, func(a *CloudRuAdapter) (int, error) {
			l, err := a.ListFloatingIPs(context.Background(), "p")
			return len(l), err
		}},
		// Релизный QA (C-api 2): диски и NAT-шлюзы — тоже все страницы.
		{"/api/v1/disks", 130, func(a *CloudRuAdapter) (int, error) {
			l, err := a.ListDisks(context.Background(), "p")
			return len(l), err
		}},
		{"/api/v1/nat-gateways", 55, func(a *CloudRuAdapter) (int, error) {
			l, err := a.ListNATGateways(context.Background(), "p")
			return len(l), err
		}},
	}
	for _, c := range cases {
		var limits []string
		a, done := pagedServer(t, c.path, c.total, &limits)
		n, err := c.list(a)
		done()
		if err != nil || n != c.total {
			t.Errorf("%s: %d items, %v; want %d", c.path, n, err, c.total)
		}
		for _, l := range limits {
			if l != "100" {
				t.Errorf("%s: limit=%s, want 100", c.path, l)
			}
		}
	}
}

// disk-types has no limit/offset parameters: none are sent.
func TestCompute_DiskTypesNoLimit(t *testing.T) {
	var limits []string
	a, done := pagedServer(t, "/api/v1/disk-types", 3, &limits)
	defer done()
	l, err := a.ListDiskTypes(context.Background(), "p")
	if err != nil || len(l) != 3 {
		t.Fatalf("disk types = %d, %v", len(l), err)
	}
	if len(limits) != 1 || limits[0] != "" {
		t.Errorf("limits sent = %q, want none", limits)
	}
}

// The documented nested fields fill the flat ones evo reads (api-contract
// §4.3, §4.4, §4.6); old answers with flat fields still work.
func TestDecode_NestedSpecFields(t *testing.T) {
	var sn Subnet
	_ = json.Unmarshal([]byte(`{"id":"s","name":"backend-net","availability_zone":{"id":"z1","name":"ru.AZ-1"}}`), &sn)
	if sn.AvailabilityZoneID != "z1" {
		t.Errorf("subnet zone = %q, want z1 from availability_zone.id", sn.AvailabilityZoneID)
	}
	var sg SecurityGroup
	_ = json.Unmarshal([]byte(`{"id":"g","availability_zone":{"id":"z2"}}`), &sg)
	if sg.AvailabilityZoneID != "z2" {
		t.Errorf("security group zone = %q, want z2", sg.AvailabilityZoneID)
	}
	var flat Subnet
	_ = json.Unmarshal([]byte(`{"id":"s","availability_zone_id":"z9"}`), &flat)
	if flat.AvailabilityZoneID != "z9" {
		t.Errorf("flat zone lost: %q", flat.AvailabilityZoneID)
	}

	var vm VM
	_ = json.Unmarshal([]byte(`{"id":"v","state":"running","flavor":{"id":"f1"},"image":{"id":"i1"},
		"availability_zone":{"id":"z1"},
		"interfaces":[{"type":"regular","ip_address":"10.0.0.5","floating_ip":{"id":"fip","ip_address":"203.0.113.7"}}]}`), &vm)
	if vm.FlavorID != "f1" || vm.ImageID != "i1" || vm.FloatingIP != "203.0.113.7" || vm.PublicIP != "" || vm.ZoneID() != "z1" {
		t.Errorf("vm = %+v", vm)
	}
	var direct VM
	_ = json.Unmarshal([]byte(`{"id":"v","interfaces":[{"type":"direct_ip","ip_address":"198.51.100.4"}]}`), &direct)
	if direct.PublicIP != "198.51.100.4" {
		t.Errorf("direct_ip public address = %q", direct.PublicIP)
	}

	usable := func(js string) bool {
		var im Image
		_ = json.Unmarshal([]byte(js), &im)
		return im.Usable()
	}
	for js, want := range map[string]bool{
		`{"id":"i","availability_zones":[{"state":"created","enabled":true}]}`:  true,
		`{"id":"i","availability_zones":[{"state":"created","enabled":false}]}`: false,
		`{"id":"i","availability_zones":[{"state":"creating"}]}`:                false,
		`{"id":"i","availability_zones":[{"state":"created"}]}`:                 true,
		`{"id":"i","status":"deleted"}`:                                         false,
		`{"id":"i"}`:                                                            true,
	} {
		if got := usable(js); got != want {
			t.Errorf("Usable(%s) = %v, want %v", js, got, want)
		}
	}
}

// GetVM reads the state from a full answer with every key the live API
// sends (api-probe, 15.10.2026), whatever the timestamp format.
func TestGetVM_FullLiveShape(t *testing.T) {
	for _, created := range []string{"2026-10-15T20:48:44.123456Z", "2026-10-15T20:48:44.123456+03:00", "2026-10-15T20:48:44.123456", "2026-10-15T20:48:44"} {
		body := `{"additional_properties":{},"availability_zone":{"id":"z1","name":"ru.AZ-1"},"created_time":"` + created + `",
			"description":"","flavor":{"id":"f1","name":"lowcost10-2-4","cpu":2,"ram":4},"guest_agent_state":"ready","icon":"<svg/>",
			"id":"vm-1","image_id":"img-1","interfaces":[{"floating_ip":{"id":"fip-1","ip_address":"203.0.113.9","name":"fip","state":"in_use"},
			"id":"if-1","interface_security_enabled":true,"ip_address":"10.0.0.4","name":"eth0","primary":true,"security_groups":[{"id":"sg"}],
			"state":"created","subnet":{"id":"sn"},"type":"regular"}],"is_serial_ready":true,"locked":false,"metadata_fields":[],
			"modified_time":"` + created + `","name":"evo-e2e-app","project_id":"p","remote_console_protocol":"vnc","state":"running","tags":[]}`
		srv, a := setupTestServer(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(body)) })
		vm, err := a.GetVM(context.Background(), "vm-1")
		srv.Close()
		if err != nil || vm.Status != "running" || vm.FloatingIP != "203.0.113.9" || vm.FlavorID != "f1" || vm.ZoneID() != "z1" {
			t.Errorf("created_time %q: vm %+v, %v", created, vm, err)
		}
		if vm != nil && vm.CreatedAt.IsZero() {
			t.Errorf("created_time %q not parsed", created)
		}
	}
}

// A plan can rely on absence only after reading the entire project catalogue.
// Pass the real adapter through an interface wrapper, as CloudAPI callers may do.
func TestProjectImagesForSelection_CompletePages(t *testing.T) {
	const rowA = `{"id":"one","name":"first"}`
	const rowB = `{"id":"two","name":"second"}`
	const first = `{"items":[` + rowA + `],"total":2,"offset":0}`
	for _, tc := range []struct {
		name  string
		pages []string
		want  int // -1: no list, API_ERROR
	}{
		{"empty", []string{`{"items":[],"total":0}`}, 0},
		{"legacy_array", []string{`[` + rowA + `,` + rowB + `]`}, 2},
		{"two_pages", []string{first, `{"items":[` + rowB + `],"total":2,"offset":1}`}, 2},
		{"nameless_row", []string{`{"items":[{"id":"one","name":"","display_name":"Ubuntu Display Only"}],"total":1}`}, 1},
		{"nameless_id_only_row", []string{`{"items":[{"id":"one","name":""}],"total":1}`}, 1},
		{"missing_id", []string{`{"items":[{"name":"first"}],"total":1}`}, -1},
		{"blank_id", []string{`{"items":[{"id":"   ","name":"first"}],"total":1}`}, -1},
		{"duplicate_id_key_with_drift", []string{`{"items":[{"id":"one","id":"two"}],"total":0}`}, -1},
		{"missing_total", []string{`{"items":[]}`}, -1},
		{"null_total", []string{`{"items":[],"total":null}`}, -1},
		{"null_row", []string{`{"items":[null],"total":1}`}, -1},
		{"null_bare_list", []string{`null`}, -1},
		{"bare_duplicate", []string{`[` + rowA + `,` + rowA + `]`}, -1},
		{"total_changed", slices.Repeat([]string{first, `{"items":[],"total":0}`}, 3), -1},
		{"wrong_offset", []string{first, `{"items":[` + rowB + `],"total":2,"offset":0}`}, -1},
		{"page_replaced_by_array", []string{first, `[` + rowB + `]`}, -1},
		{"pages_overlap", slices.Repeat([]string{`{"items":[` + rowA + `],"total":3}`, `{"items":[` + rowA + `,` + rowB + `],"total":3}`}, 3), -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			srv, adapter := setupTestServer(func(w http.ResponseWriter, r *http.Request) {
				if calls >= len(tc.pages) {
					t.Error("request after last page")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if got, want := r.URL.Query().Get("offset"), []string{"", "1"}[calls%2]; got != want {
					t.Errorf("request %d offset = %q, want %q", calls+1, got, want)
				}
				_, _ = io.WriteString(w, tc.pages[calls])
				calls++
			})
			cloud := struct{ CloudAPI }{adapter}
			items, err := ProjectImagesForSelection(context.Background(), cloud, "project-for-test")
			srv.Close()
			if calls != len(tc.pages) {
				t.Errorf("read %d pages of %d", calls, len(tc.pages))
			}
			if tc.want == -1 {
				if items != nil || clierrors.Reason(err) != clierrors.CodeAPIError || clierrors.ExitCode(err) != clierrors.ExitAPI {
					t.Fatalf("invalid list returned %d images, %v", len(items), err)
				}
			} else if err != nil || len(items) != tc.want {
				t.Fatalf("read %d images, %v; want %d", len(items), err, tc.want)
			}
		})
	}
}

func TestProjectImagesForSelection_StrictBodyBoundary(t *testing.T) {
	const empty = `{"items":[],"total":0}`
	exact := empty + strings.Repeat(" ", maxListBody-len(empty))
	for _, tc := range []struct {
		name   string
		status int
		body   io.Reader
		reason string
	}{
		{"whole_page_at_limit", 200, strings.NewReader(exact), ""},
		{"valid_prefix_truncated", 200, strings.NewReader(exact + "!"), clierrors.CodeAPIError},
		{"partial_content", 206, strings.NewReader(empty), clierrors.CodeAPIError},
		{"read_timeout", 200, iotest.ErrReader(context.DeadlineExceeded), clierrors.CodeAPIUnreachable},
		{"read_cancelled", 200, iotest.ErrReader(context.Canceled), clierrors.ReasonInterrupted},
		{"read_error_after_valid_json", 200, io.MultiReader(strings.NewReader(empty), iotest.ErrReader(io.ErrUnexpectedEOF)), clierrors.CodeAPIError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &http.Response{StatusCode: tc.status, Body: io.NopCloser(tc.body)}
			data, err := readListPage(r, "/api/v1/images")
			if clierrors.Reason(err) != tc.reason || (tc.reason != "" && data != nil) {
				t.Fatalf("read %d bytes, %v; want reason %q", len(data), err, tc.reason)
			}
		})
	}
}

func TestCompute_OrdinaryInventoryRejectsIncompletePages(t *testing.T) {
	const good = `{"items":[],"total":0}`
	const first = `{"items":[{"id":"a"}],"total":2}`
	for _, tc := range []struct {
		name          string
		status        int
		initial, last string
		ok            bool
	}{
		{"empty envelope", 200, "", good, true}, {"empty array", 200, "", `[]`, true},
		{"empty body", 200, "", "", false}, {"null", 200, "", `null`, false}, {"null items", 200, "", `{"items":null,"total":0}`, false},
		{"null row", 200, "", `{"items":[null],"total":1}`, false}, {"null array row", 200, "", `[null]`, false},
		{"206", 206, "", good, false}, {"204", 204, "", "", false}, {"too long", 200, "", good + strings.Repeat(" ", maxListBody), false},
		{"missing continuation", 404, first, `{"message":"not found"}`, false}, {"array on continuation", 200, first, `[]`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			srv, adapter := setupTestServer(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if calls == 1 && tc.initial != "" {
					io.WriteString(w, tc.initial)
					return
				}
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.last)
			})
			defer srv.Close()
			vms, err := adapter.ListVMsInProject(t.Context(), "p")
			if tc.ok && err != nil || !tc.ok && (vms != nil || clierrors.Reason(err) != clierrors.CodeAPIError) {
				t.Fatalf("rows=%v err=%v", vms, err)
			}
		})
	}
}

// These catalog endpoints do not support a next offset. The compatibility
// envelope must therefore contain its entire declared result in one response.
func TestUnpagedComputeCatalogRequiresAllRows(t *testing.T) {
	for _, catalog := range []struct {
		name string
		read func(*CloudRuAdapter) (int, error)
	}{
		{"zones", func(a *CloudRuAdapter) (int, error) {
			v, err := a.ListAvailabilityZones(t.Context())
			return len(v), err
		}},
		{"disk types", func(a *CloudRuAdapter) (int, error) {
			v, err := a.ListDiskTypes(t.Context(), "p")
			return len(v), err
		}},
	} {
		t.Run(catalog.name, func(t *testing.T) {
			for _, tc := range []struct {
				total, rows int
				reason      string
			}{{1, 1, ""}, {2, 0, clierrors.CodeAPIError}} {
				srv, a := setupTestServer(func(w http.ResponseWriter, r *http.Request) {
					fmt.Fprintf(w, `{"items":[{"id":"first"}],"total":%d}`, tc.total)
				})
				n, err := catalog.read(a)
				srv.Close()
				if n != tc.rows || clierrors.Reason(err) != tc.reason {
					t.Errorf("total=%d: rows=%d error=%v", tc.total, n, err)
				}
			}
		})
	}
}

func TestD119_ListNATGatewaysRequiresEnvelopeAndCompletePagination(t *testing.T) {
	bare100 := make([]map[string]any, listPageSize)
	for i := range bare100 {
		bare100[i] = map[string]any{"id": fmt.Sprintf("gw-%03d", i), "name": fmt.Sprintf("other-%03d", i), "nat_type": NATTypePublicSNAT}
	}
	bare100Body, err := json.Marshal(bare100)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		body string
	}{
		{"bare empty array", `[]`},
		{"bare 100-item array", string(bare100Body)},
		{"missing total", `{"items":[]}`},
		{"http 200 error message", `{"message":"catalog temporarily unavailable"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, adapter := setupTestServer(func(w http.ResponseWriter, r *http.Request) {
				io.WriteString(w, tc.body)
			})
			defer srv.Close()
			rows, err := adapter.ListNATGateways(t.Context(), "p")
			if rows != nil || clierrors.Reason(err) != clierrors.CodeAPIError {
				t.Fatalf("D119: ListNATGateways accepted unproven shape %s: rows=%d err=%v", tc.name, len(rows), err)
			}
		})
	}

	t.Run("mixed_envelope", func(t *testing.T) {
		firstPage := map[string]any{"items": bare100, "total": listPageSize + 1}
		firstPageBody, err := json.Marshal(firstPage)
		if err != nil {
			t.Fatal(err)
		}
		secondItem := map[string]any{
			"id":       fmt.Sprintf("gw-%03d", listPageSize),
			"name":     fmt.Sprintf("other-%03d", listPageSize),
			"nat_type": NATTypePublicSNAT,
		}
		secondItemJSON, err := json.Marshal(secondItem)
		if err != nil {
			t.Fatal(err)
		}
		t.Run("valid_two_pages_without_error", func(t *testing.T) {
			secondValidBody := fmt.Sprintf(`{"items":[%s],"total":%d}`, secondItemJSON, listPageSize+1)
			srv, adapter := setupTestServer(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("offset") == "" {
					w.Write(firstPageBody)
					return
				}
				io.WriteString(w, secondValidBody)
			})
			defer srv.Close()
			rows, err := adapter.ListNATGateways(t.Context(), "p")
			if err != nil || len(rows) != listPageSize+1 {
				t.Fatalf("D119: ListNATGateways rejected valid 2-page response: rows=%d err=%v", len(rows), err)
			}
		})
		for _, tc := range []struct {
			name string
			body string
		}{
			{"error_object", `{"items":[],"total":0,"error":{"code":14,"message":"catalog unavailable"}}`},
			{"errors_array", `{"items":[],"total":0,"errors":["backend unavailable"]}`},
			{"message_string", `{"items":[],"total":0,"message":"temporary failure"}`},
			{"detail_string", `{"items":[],"total":0,"detail":"gateway backend error"}`},
			{"details_array", `{"items":[],"total":0,"details":[{"reason":"OVERLOADED"}]}`},
			{"code_number", `{"items":[],"total":0,"code":503}`},
		} {
			t.Run("first_page/"+tc.name, func(t *testing.T) {
				srv, adapter := setupTestServer(func(w http.ResponseWriter, r *http.Request) {
					io.WriteString(w, tc.body)
				})
				defer srv.Close()
				rows, err := adapter.ListNATGateways(t.Context(), "p")
				if rows != nil || clierrors.Reason(err) != clierrors.CodeAPIError {
					t.Fatalf("D119: ListNATGateways accepted mixed error envelope on page 1 (%s): rows=%d err=%v", tc.name, len(rows), err)
				}
			})
			t.Run("second_page/"+tc.name, func(t *testing.T) {
				// Return the complete 101st unique item alongside the error field so
				// completeness checks pass and only page-error rejection catches it.
				secondBody := strings.Replace(tc.body, `"items":[]`, fmt.Sprintf(`"items":[%s]`, secondItemJSON), 1)
				secondBody = strings.Replace(secondBody, `"total":0`, fmt.Sprintf(`"total":%d`, listPageSize+1), 1)
				srv, adapter := setupTestServer(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Query().Get("offset") == "" {
						w.Write(firstPageBody)
						return
					}
					io.WriteString(w, secondBody)
				})
				defer srv.Close()
				rows, err := adapter.ListNATGateways(t.Context(), "p")
				if rows != nil || clierrors.Reason(err) != clierrors.CodeAPIError {
					t.Fatalf("D119: ListNATGateways accepted mixed error envelope on page 2 (%s): rows=%d err=%v", tc.name, len(rows), err)
				}
			})
		}
		t.Run("valid_empty_envelope", func(t *testing.T) {
			for _, body := range []string{
				`{"items":[],"total":0}`,
				`{"items":[],"total":0,"error":null,"errors":[],"message":"","detail":"","details":{},"code":0}`,
			} {
				srv, adapter := setupTestServer(func(w http.ResponseWriter, r *http.Request) {
					io.WriteString(w, body)
				})
				rows, err := adapter.ListNATGateways(t.Context(), "p")
				srv.Close()
				if err != nil || len(rows) != 0 {
					t.Fatalf("D119: ListNATGateways rejected valid empty envelope %s: rows=%d err=%v", body, len(rows), err)
				}
			}
		})
	})
}

func TestListPages_SnapshotDrift(t *testing.T) {
	const path = "/api/v1/floating-ips"
	type page struct {
		offset string
		status int
		body   string
	}
	stale := page{"", 200, `{"items":[{"id":"a"},{"id":"b"},{"id":"c"}],"total":2}`}
	first := page{"", 200, `{"items":[{"id":"old"}],"total":3}`}
	start := page{"", 200, `{"items":[{"id":"a"},{"id":"b"}],"total":3,"offset":0}`}
	end := page{"2", 200, `{"items":[{"id":"c"}],"total":3,"offset":2}`}
	want := []string{"a", "b", "c"}
	for _, tc := range []struct {
		name  string
		pages []page
		ids   []string // nil requires an incomplete list error and no rows
	}{
		{"single page", []page{stale, {"", 200, `{"items":[{"id":"a"},{"id":"b"},{"id":"c"}],"total":3}`}}, want},
		{"changed total", []page{first, {"1", 200, `{"items":[{"id":"b"}],"total":2}`}, start, end}, want},
		{"partial overlap", []page{first, {"1", 200, `{"items":[{"id":"old"},{"id":"b"}],"total":3}`}, start, end}, want},
		{"early end", []page{first, {"1", 200, `{"items":[],"total":3}`}, start, end}, want},
		{"persistent", []page{stale, stale, stale}, nil},
		{"null row", []page{{"", 200, `{"items":[null],"total":0}`}}, nil},
		{"duplicate key", []page{{"", 200, `{"items":[],"total":1,"total":2}`}}, nil},
		{"error field", []page{{"", 200, `{"items":[],"total":1,"error":"failed"}`}}, nil},
		{"invalid limit", []page{{"", 200, `{"items":[],"total":1,"limit":0}`}}, nil},
		{"zero limit with matching total", []page{{"", 200, `{"items":[{"id":"a"}],"total":1,"limit":0}`}}, nil},
		{"invalid offset", []page{first, {"1", 200, `{"items":[],"total":0,"offset":0}`}}, nil},
		{"blank id", []page{{"", 200, `{"items":[{"id":" "}],"total":0}`}}, nil},
		{"duplicate on page", []page{first, {"1", 200, `{"items":[{"id":"b"},{"id":"b"}],"total":3}`}}, nil},
		{"ignored offset", []page{first, {"1", 200, `{"items":[{"id":"old"}],"total":1}`}}, nil},
		{"partial status", []page{{"", 206, stale.body}}, nil},
		{"missing page", []page{first, {"1", 404, `{"message":"not found"}`}}, nil},
		{"missing on restart", []page{stale, {"", 404, `{"message":"not found"}`}}, nil},
		{"no total on restart", []page{stale, {"", 200, `{"items":[]}`}}, nil},
		{"array on restart", []page{stale, {"", 200, `[]`}}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			a := NewCloudRuAdapter(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				q := r.URL.Query()
				if calls >= len(tc.pages) || r.Method != http.MethodGet || r.URL.Path != path ||
					q.Get("project_id") != "p" || q.Get("name") != "web" || q.Get("limit") != "100" || q.Get("offset") != tc.pages[calls].offset {
					t.Fatalf("unexpected request %d: %s %s", calls+1, r.Method, r.URL)
				}
				p := tc.pages[calls]
				calls++
				return &http.Response{StatusCode: p.status, Body: io.NopCloser(strings.NewReader(p.body)), Request: r}, nil
			})}, "https://compute.example")
			a.Backoff = time.Millisecond
			rows, err := a.ListFloatingIPs(Narrowed(t.Context(), path, "name", "web"), "p")
			if calls != len(tc.pages) {
				t.Fatalf("requests = %d, want %d, error %v", calls, len(tc.pages), err)
			}
			if tc.ids == nil {
				if rows != nil || !IsIncompleteList(err) || clierrors.Reason(err) != clierrors.CodeAPIError {
					t.Fatalf("rows=%v err=%v, want nil and incomplete API_ERROR", rows, err)
				}
				return
			}
			var ids []string
			for _, row := range rows {
				ids = append(ids, row.ID)
			}
			if err != nil || !slices.Equal(ids, tc.ids) {
				t.Fatalf("ids=%v err=%v, want %v", ids, err, tc.ids)
			}
		})
	}
}

func TestListPages_DriftBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls int
		a := NewCloudRuAdapter(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			body := `{"items":[{"id":"a"}],"total":0}`
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
		})}, "https://compute.example")
		read := func(ctx context.Context) (bool, error) {
			rows, err := a.ListFloatingIPs(WithCompleteList(ctx), "p")
			if rows != nil || !IsIncompleteList(err) {
				t.Fatalf("rows=%v err=%v, want nil and incomplete list", rows, err)
			}
			return false, err
		}
		start := time.Now()
		_, err := PollRead(t.Context(), time.Second, nil, read)
		if calls != 1 || !time.Now().Equal(start) || clierrors.Reason(err) != clierrors.CodeAPIError {
			t.Fatalf("PollRead: %d requests in %v, error %v", calls, time.Since(start), err)
		}

		calls = 0
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		wait := httpretry.DefaultBackoff / 8
		time.AfterFunc(wait, cancel)
		_, err = read(ctx)
		if calls != 1 || time.Since(start) != wait || !errors.Is(err, context.Canceled) {
			t.Fatalf("cancel: %d requests in %v, error %v", calls, time.Since(start), err)
		}

		calls = 0
		start = time.Now()
		_, err = read(t.Context())
		if calls != 3 || time.Since(start) != 3*httpretry.DefaultBackoff/4 || clierrors.Reason(err) != clierrors.CodeAPIError {
			t.Fatalf("persistent drift: %d requests in %v, error %v", calls, time.Since(start), err)
		}
	})
}

func TestListPages_ExpiredContextLocalized(t *testing.T) {
	origLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(origLang) })

	srv, a := setupTestServer(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected HTTP request %s %s with expired context", r.Method, r.URL.Path)
	})
	defer srv.Close()

	for _, lang := range []string{i18n.RU, i18n.EN} {
		t.Run(lang, func(t *testing.T) {
			i18n.SetLang(lang)

			expiredCtx, cancelExpired := context.WithDeadline(context.Background(), time.Time{})
			defer cancelExpired()
			_, err := a.ListImages(expiredCtx)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("deadline: err=%v, want context.DeadlineExceeded", err)
			}
			if got := clierrors.Reason(err); got != clierrors.CodeAPIUnreachable {
				t.Fatalf("deadline: reason=%q, want %q (err=%v)", got, clierrors.CodeAPIUnreachable, err)
			}
			wantSub := i18n.T("timed out reading /api/v1/images", "истекло время ожидания ответа /api/v1/images")
			if !strings.Contains(err.Error(), wantSub) {
				t.Errorf("deadline: err=%q, want substring %q", err.Error(), wantSub)
			}
			if lang == i18n.RU && strings.Contains(err.Error(), "context deadline exceeded") {
				t.Errorf("deadline: raw English leaked in ru error: %q", err.Error())
			}

			canceledCtx, cancelNow := context.WithCancel(context.Background())
			cancelNow()
			_, err = a.ListImages(canceledCtx)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled: err=%v, want context.Canceled", err)
			}
			if got := clierrors.Reason(err); got != clierrors.ReasonInterrupted {
				t.Fatalf("canceled: reason=%q, want %q (err=%v)", got, clierrors.ReasonInterrupted, err)
			}
			wantCancel := i18n.T("request cancelled", "запрос отменён")
			if !strings.Contains(err.Error(), wantCancel) {
				t.Errorf("canceled: err=%q, want substring %q", err.Error(), wantCancel)
			}
		})
	}
}

func TestListPages_InFlightDeadlineAndCancelLocalized(t *testing.T) {
	origLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(origLang) })

	srv, a := setupTestServer(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	})
	defer srv.Close()

	for _, lang := range []string{i18n.RU, i18n.EN} {
		t.Run(lang, func(t *testing.T) {
			i18n.SetLang(lang)

			// Deadline expires while the HTTP request is in flight.
			dlCtx, dlCancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
			defer dlCancel()
			_, err := a.ListImages(dlCtx)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("in-flight deadline: err=%v, want context.DeadlineExceeded", err)
			}
			if got := clierrors.Reason(err); got != clierrors.CodeAPIUnreachable {
				t.Fatalf("in-flight deadline: reason=%q, want %q (err=%v)", got, clierrors.CodeAPIUnreachable, err)
			}
			wantTimeout := i18n.T("timed out reading /api/v1/images", "истекло время ожидания ответа /api/v1/images")
			if !strings.Contains(err.Error(), wantTimeout) {
				t.Errorf("in-flight deadline: err=%q, want substring %q", err.Error(), wantTimeout)
			}
			for _, bad := range []string{srv.URL, "Client.Timeout", "context deadline exceeded", "request cancelled", "запрос отменён"} {
				if strings.Contains(err.Error(), bad) {
					t.Errorf("in-flight deadline: unexpected substring %q in %q", bad, err.Error())
				}
			}

			// Explicit cancellation while the HTTP request is in flight.
			cCtx, cCancel := context.WithCancel(context.Background())
			time.AfterFunc(25*time.Millisecond, cCancel)
			_, err = a.ListImages(cCtx)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("in-flight cancel: err=%v, want context.Canceled", err)
			}
			if got := clierrors.Reason(err); got != clierrors.ReasonInterrupted {
				t.Fatalf("in-flight cancel: reason=%q, want %q (err=%v)", got, clierrors.ReasonInterrupted, err)
			}
			wantCancel := i18n.T("request cancelled", "запрос отменён")
			if !strings.Contains(err.Error(), wantCancel) {
				t.Errorf("in-flight cancel: err=%q, want substring %q", err.Error(), wantCancel)
			}
		})
	}
}
