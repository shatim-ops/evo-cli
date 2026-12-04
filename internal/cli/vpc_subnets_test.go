// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"encoding/json"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/intent"
)

const (
	subnetA = "00000000-0000-4000-8000-0000000000a1"
	subnetB = "00000000-0000-4000-8000-0000000000b2"
	subnetC = "00000000-0000-4000-8000-0000000000c3"
)

type subnetFixture struct {
	rows       []map[string]any
	deletes    []string
	listStatus int
}

func installSubnetFixture(t *testing.T, rows ...map[string]any) *subnetFixture {
	t.Helper()
	setupCLI(t)
	saveProfile(t, "default", allowedProject)
	t.Setenv("EVO_LANG", "en")
	f := &subnetFixture{rows: rows}
	base := httpretry.DefaultBase
	httpretry.DefaultBase = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Hostname() != "compute.api.cloud.ru" {
			return base.RoundTrip(r)
		}
		const path = "/api/v1/subnets"
		status := http.StatusOK
		var body any
		switch {
		case r.URL.Path == path && r.Method == http.MethodGet:
			if project := r.URL.Query().Get("project_id"); project != allowedProject {
				t.Errorf("subnet list project = %q, want %q", project, allowedProject)
			}
			// Return one subnet per page so duplicate names can span pages.
			offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
			body = map[string]any{"items": f.rows[offset:min(offset+1, len(f.rows))], "total": len(f.rows)}
			if f.listStatus != 0 {
				status, body = f.listStatus, map[string]any{"message": "project unavailable"}
			}
		default:
			id := strings.TrimPrefix(r.URL.Path, path+"/")
			if r.Method == http.MethodDelete {
				f.deletes = append(f.deletes, id)
				pending := intent.Pending(intent.Dir("."))
				if len(pending) != 1 || pending[0].Target != "subnet_id="+id {
					t.Errorf("DELETE %s has no matching intent: %+v", id, pending)
				}
			}
			i := slices.IndexFunc(f.rows, func(row map[string]any) bool { return row["id"] == id })
			switch {
			case i < 0:
				status = http.StatusNotFound
			case r.Method == http.MethodGet:
				body = f.rows[i]
			case r.Method == http.MethodDelete:
				f.rows = slices.Delete(f.rows, i, i+1)
				status = http.StatusNoContent
			default:
				t.Errorf("unexpected subnet request %s %s", r.Method, r.URL.Path)
				status = http.StatusMethodNotAllowed
			}
		}
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		return contractRT{status: status, body: string(b)}.RoundTrip(r)
	})
	t.Cleanup(func() { httpretry.DefaultBase = base })
	return f
}

func TestSubnetListNetworkFields(t *testing.T) {
	fixture := installSubnetFixture(t,
		map[string]any{"id": subnetA, "name": "minimal", "availability_zone_id": pvZone},
		map[string]any{"id": subnetB, "name": "full", "subnet_address": "10.0.4.0/25", "dns_servers": []string{"10.0.4.2", "10.0.4.3"}},
		map[string]any{"id": subnetC, "name": "empty-dns", "subnet_address": "10.0.5.0", "dns_servers": []string{}},
	)
	wantRows := []any{
		map[string]any{"id": subnetA, "name": "minimal", "availability_zone_id": pvZone},
		map[string]any{"id": subnetB, "name": "full", "availability_zone_id": "", "cidr": "10.0.4.0/25", "dns_servers": []any{"10.0.4.2", "10.0.4.3"}},
		map[string]any{"id": subnetC, "name": "empty-dns", "availability_zone_id": "", "dns_servers": []any{}},
	}
	for _, tc := range []struct {
		name string
		rows int
	}{{"mixed", 3}, {"omitted", 1}} {
		t.Run(tc.name, func(t *testing.T) {
			fixture.rows = fixture.rows[:tc.rows]
			code, out, errOut := runCLI(t, "", "vpc", "subnets")
			if code != 0 {
				t.Fatalf("vpc subnets: exit %d: %s", code, errOut)
			}
			lines := strings.Split(strings.TrimSpace(out), "\n")
			if len(lines) != tc.rows+1 || !slices.Equal(strings.Fields(lines[1]), []string{subnetA, "minimal", pvZone}) {
				t.Fatalf("subnet table:\n%s", out)
			}
			if tc.rows > 1 {
				if !strings.Contains(lines[0], "CIDR") || !strings.Contains(lines[0], "DNS") ||
					!strings.Contains(lines[2], "10.0.4.0/25") || !strings.Contains(lines[2], "10.0.4.2") || !strings.Contains(lines[2], "10.0.4.3") {
					t.Errorf("missing network settings in subnet table:\n%s", out)
				}
			}
			code, out, errOut = runCLI(t, "", "vpc", "subnets", "--json")
			if code != 0 {
				t.Fatalf("vpc subnets --json: exit %d: %s", code, errOut)
			}
			got := parseObject(out)
			mcp := stdioDetails(t, newMCPServer(nil), "list_subnets", map[string]any{})
			if !reflect.DeepEqual(got, mcp) || !reflect.DeepEqual(got["subnets"], wantRows[:tc.rows]) ||
				!reflect.DeepEqual(got["_untrusted"], []any{"subnets"}) {
				t.Errorf("unexpected subnet list: CLI %s, MCP %v", out, mcp)
			}
		})
	}
}

func TestSubnetDeleteByNameOrUUID(t *testing.T) {
	for _, surface := range []string{"CLI", "MCP"} {
		t.Run(surface, func(t *testing.T) {
			f := installSubnetFixture(t,
				map[string]any{"id": subnetA, "name": "web"},
				map[string]any{"id": subnetB, "name": "web"},
			)
			srv := newMCPServer(nil)
			call := func(ref string, wantErr bool) map[string]any {
				t.Helper()
				if surface == "MCP" {
					answer, _ := roDecode(t, stdioRaw(t, srv, "subnet_delete", map[string]any{"subnet_id": ref, "confirmed": true}))
					if answer.rpcErr != "" || answer.isErr != wantErr {
						t.Fatalf("subnet_delete %s: %+v, DELETE %v", ref, answer, f.deletes)
					}
					return parseObject(answer.text)
				}
				code, out, errOut := runCLI(t, "", "vpc", "subnet-delete", ref, "--json", "--yes")
				if wantErr {
					e, ok := errorEnvelope(errOut)
					if code != 1 || !ok {
						t.Fatalf("subnet-delete %s: exit %d: %s%s, DELETE %v", ref, code, out, errOut, f.deletes)
					}
					return map[string]any{"reason": e.Reason, "error": e.Message, "hint": e.Hint}
				}
				if code != 0 {
					t.Fatalf("subnet-delete %s: exit %d: %s%s, DELETE %v", ref, code, out, errOut, f.deletes)
				}
				return parseObject(out)
			}
			ambiguous := call("web", true)
			msg, _ := ambiguous["error"].(string)
			hint, _ := ambiguous["hint"].(string)
			if ambiguous["reason"] != "USAGE" || !strings.Contains(msg, subnetA) || !strings.Contains(msg, subnetB) ||
				!strings.Contains(strings.ToLower(hint), "uuid") || len(f.deletes) != 0 {
				t.Errorf("ambiguous: %v, DELETE %v", ambiguous, f.deletes)
			}
			for i, target := range []struct{ ref, id string }{{subnetB, subnetB}, {"web", subnetA}} {
				got := call(target.ref, false)
				if got["status"] != "deleted" || got["subnet_id"] != target.id || len(f.deletes) != i+1 || f.deletes[i] != target.id {
					t.Fatalf("delete %s: %v, DELETE %v", target.ref, got, f.deletes)
				}
			}
			for _, ref := range []string{"web", subnetB} {
				got := call(ref, false)
				if got["status"] != "already_deleted" || got["existed"] != false || len(f.deletes) != 2 {
					t.Fatalf("repeat %s: %v, DELETE %v", ref, got, f.deletes)
				}
			}
		})
	}
}

func TestSubnetDeleteByNameChecksProject(t *testing.T) {
	f := installSubnetFixture(t, map[string]any{"id": subnetA, "name": "web"})
	args := map[string]any{"subnet_id": "WEB"}
	srv := newMCPServer([]string{allowedProject})
	preview := stdioDetails(t, srv, "subnet_delete", args)
	target, _ := preview["target"].(map[string]any)
	if preview["status"] != "confirmation_required" || target["id"] != subnetA || preview["project_id"] != allowedProject || len(f.deletes) != 0 {
		t.Fatalf("bound preview: %v, DELETE %v", preview, f.deletes)
	}
	args["confirmed"] = true
	got := stdioDetails(t, srv, "subnet_delete", args)
	if got["subnet_id"] != subnetA || !slices.Equal(f.deletes, []string{subnetA}) {
		t.Fatalf("bound delete: %v, DELETE %v", got, f.deletes)
	}
	got = stdioDetails(t, srv, "subnet_delete", args)
	if got["reason"] != "NOT_FOUND" || len(f.deletes) != 1 {
		t.Fatalf("bound repeat: %v, DELETE %v", got, f.deletes)
	}
	f.listStatus = http.StatusNotFound
	got = stdioDetails(t, newMCPServer(nil), "subnet_delete", args)
	if got["status"] != "error" || got["reason"] == "USAGE" || len(f.deletes) != 1 {
		t.Fatalf("failed project list: %v, DELETE %v", got, f.deletes)
	}
}

func TestSubnetDeleteKeepsPreviewUUID(t *testing.T) {
	f := installSubnetFixture(t, map[string]any{"id": subnetA, "name": "web"}, map[string]any{"id": subnetB, "name": "other"})
	base := httpretry.DefaultBase
	moved := false
	httpretry.DefaultBase = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		resp, err := base.RoundTrip(r)
		if !moved && r.Method == http.MethodGet && r.URL.Path == "/api/v1/subnets/"+subnetA {
			// The preview has read subnet A. By the time the CLI confirms,
			// subnet B has taken the name.
			f.rows[0]["name"], f.rows[1]["name"] = "previous", "web"
			moved = true
		}
		return resp, err
	})
	code, out, errOut := runCLI(t, "", "vpc", "subnet-delete", "web", "--yes", "--json")
	if code != 0 || !moved || parseObject(out)["subnet_id"] != subnetA || !slices.Equal(f.deletes, []string{subnetA}) {
		t.Fatalf("exit %d: %s%s, moved=%v, DELETE %v", code, out, errOut, moved, f.deletes)
	}
}
