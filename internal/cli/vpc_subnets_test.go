// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"encoding/json"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/confirm"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

const (
	subnetA = "00000000-0000-4000-8000-0000000000a1"
	subnetB = "00000000-0000-4000-8000-0000000000b2"
	subnetC = "00000000-0000-4000-8000-0000000000c3"
)

type subnetFixture struct {
	cloud      *fakeCloud
	requests   atomic.Int32
	rows       []map[string]any
	deletes    []string
	listStatus int
}

func installSubnetFixture(t *testing.T, rows ...map[string]any) *subnetFixture {
	t.Helper()
	cloud := setupCLI(t)
	saveProfile(t, "default", allowedProject)
	t.Setenv("EVO_LANG", "en")
	f := &subnetFixture{cloud: cloud, rows: rows}
	base := httpretry.DefaultBase
	httpretry.DefaultBase = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		f.requests.Add(1)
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
			call := func(key, ref string, wantErr bool) map[string]any {
				t.Helper()
				if surface == "MCP" {
					answer, _ := roDecode(t, stdioRaw(t, srv, "subnet_delete", map[string]any{key: ref, "confirmed": true}))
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
			ambiguous := call("name", "web", true)
			msg, _ := ambiguous["error"].(string)
			hint, _ := ambiguous["hint"].(string)
			if ambiguous["reason"] != "USAGE" || !strings.Contains(msg, subnetA) || !strings.Contains(msg, subnetB) ||
				!strings.Contains(strings.ToLower(hint), "uuid") || len(f.deletes) != 0 {
				t.Errorf("ambiguous: %v, DELETE %v", ambiguous, f.deletes)
			}
			for i, target := range []struct{ ref, id string }{{subnetB, subnetB}, {"web", subnetA}} {
				ref := target.ref
				if target.ref == "web" && surface == "MCP" {
					preview := stdioDetails(t, srv, "subnet_delete", map[string]any{"name": ref})
					shown, _ := preview["target"].(map[string]any)
					if preview["status"] != "confirmation_required" || shown["id"] != target.id {
						t.Fatalf("name preview: %v", preview)
					}
					ref = shown["id"].(string)
				}
				got := call("subnet_id", ref, false)
				if got["status"] != "deleted" || got["subnet_id"] != target.id || len(f.deletes) != i+1 || f.deletes[i] != target.id {
					t.Fatalf("delete %s: %v, DELETE %v", target.ref, got, f.deletes)
				}
			}
			for key, ref := range map[string]string{"name": "web", "subnet_id": subnetB} {
				got := call(key, ref, false)
				if got["status"] != "already_deleted" || got["existed"] != false || len(f.deletes) != 2 {
					t.Fatalf("repeat %s: %v, DELETE %v", ref, got, f.deletes)
				}
			}
		})
	}
}

func TestSubnetDeleteByNameChecksProject(t *testing.T) {
	f := installSubnetFixture(t, map[string]any{"id": subnetA, "name": "web"})
	args := map[string]any{"name": "WEB"}
	srv := newMCPServer([]string{allowedProject})
	preview := stdioDetails(t, srv, "subnet_delete", args)
	target, _ := preview["target"].(map[string]any)
	if preview["status"] != "confirmation_required" || target["id"] != subnetA || preview["project_id"] != allowedProject || len(f.deletes) != 0 {
		t.Fatalf("bound preview: %v, DELETE %v", preview, f.deletes)
	}
	got := stdioDetails(t, srv, "subnet_delete", map[string]any{"subnet_id": target["id"], "confirmed": true})
	args["confirmed"] = true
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

func TestSubnetDeleteRejectsMalformedUUIDBeforeCloud(t *testing.T) {
	const alpha = "ffffffff-0000-4000-aaaa-000000000001"
	for _, ref := range []string{
		"f47ac10b-58cc-4372-a567-0e02b2c3d47g",
		"g" + alpha[1:], alpha[:35] + "g", alpha[:35], alpha[:23], alpha[:8], alpha[:1], alpha[5:], alpha[19:],
		alpha[:8] + "g" + alpha[9:], strings.Replace(alpha, "-", "", 1), strings.ReplaceAll(alpha, "-", ""),
		subnetA[:35] + "g", subnetA[:35], subnetA[:23],
	} {
		t.Run(ref, func(t *testing.T) {
			f := installSubnetFixture(t, map[string]any{"id": subnetA, "name": ref})
			code, out, stderr := runCLI(t, "", "vpc", "subnet-delete", ref, "--yes", "--json")
			e, ok := errorEnvelope(stderr)
			if code != 1 || !ok || e.Reason != "USAGE" || strings.Contains(out, "already_deleted") {
				t.Errorf("CLI: exit %d: %s %s", code, out, stderr)
			}
			srv := newMCPServer(nil)
			for _, key := range []string{"subnet_id", "name"} {
				got := stdioDetails(t, srv, "subnet_delete", map[string]any{key: ref, "confirmed": true})
				if got["status"] != "error" || got["reason"] != "USAGE" {
					t.Errorf("MCP %s: %v", key, got)
				}
			}
			if f.requests.Load() != 0 || f.cloud.iamCalls.Load() != 0 {
				t.Errorf("malformed reference reached the cloud: %d requests, %d IAM calls, DELETE %v", f.requests.Load(), f.cloud.iamCalls.Load(), f.deletes)
			}
		})
	}
}

func TestSubnetDeleteHyphenatedNames(t *testing.T) {
	installSubnetFixture(t, map[string]any{"id": subnetA, "name": "web-prod"}, map[string]any{"id": subnetB, "name": "ab-cd"})
	for name, id := range map[string]string{"web-prod": subnetA, "ab-cd": subnetB} {
		code, out, stderr := runCLI(t, "", "vpc", "subnet-delete", name, "--dry-run", "--json")
		preview, _ := dryRunDetails(out)
		target, _ := preview["target"].(map[string]any)
		if code != 0 || target["id"] != id {
			t.Errorf("preview of name %s: exit %d: %s%s", name, code, out, stderr)
		}
	}
}

func TestSubnetDeleteRequiresOneSelector(t *testing.T) {
	f := installSubnetFixture(t, map[string]any{"id": subnetA, "name": "web"})
	srv := newMCPServer(nil)
	for _, args := range []map[string]any{
		{"confirmed": true},
		{"subnet_id": " ", "confirmed": true},
		{"name": "", "subnet_id": subnetA, "confirmed": true},
		{"name": "web", "subnet_id": "", "confirmed": true},
		{"name": "web", "subnet_id": subnetA, "confirmed": true},
	} {
		got := stdioDetails(t, srv, "subnet_delete", args)
		if got["reason"] != "USAGE" || f.requests.Load() != 0 || f.cloud.iamCalls.Load() != 0 {
			t.Errorf("invalid selector %v: %v, %d requests, %d IAM calls", args, got, f.requests.Load(), f.cloud.iamCalls.Load())
		}
	}
}

func TestSubnetDeleteValidatesSharedArgs(t *testing.T) {
	tool, _ := tools.New(nil).Lookup("subnet_delete")
	args := map[string]any{"name": "web"}
	var calls sync.WaitGroup
	for range 2 {
		calls.Go(func() {
			if err := tools.CheckArgs(tool, args); err != nil {
				t.Errorf("validate shared subnet arguments: %v", err)
			}
		})
	}
	calls.Wait()
}

func TestSubnetDeleteKeepsCallerArgs(t *testing.T) {
	f := installSubnetFixture(t, map[string]any{"id": subnetA, "name": "web"})
	tool, _ := newRegistry().Lookup("subnet_delete")
	args := map[string]any{"name": "web"}
	input := maps.Clone(args)
	text, _ := tool.Handler(t.Context(), args)
	if parseObject(text)["status"] != "confirmation_required" || !maps.Equal(args, input) {
		t.Fatalf("name preview changed caller's arguments: %v, answer %s", args, text)
	}

	args["confirmed"] = true
	confirmedInput := maps.Clone(args)
	text, _ = tool.Handler(t.Context(), args)
	if parseObject(text)["reason"] != "USAGE" || !maps.Equal(args, confirmedInput) || len(f.deletes) != 0 {
		t.Fatalf("confirmed name changed caller's arguments or deleted a subnet: %v, answer %s, DELETE %v", args, text, f.deletes)
	}
}

func TestSubnetDeleteMCPConfirmsPreviewUUID(t *testing.T) {
	f := installSubnetFixture(t, map[string]any{"id": subnetA, "name": "web"}, map[string]any{"id": subnetB, "name": "other"})
	srv := newMCPServer(nil)
	p := stdioDetails(t, srv, "subnet_delete", map[string]any{"name": "web"})
	target, _ := p["target"].(map[string]any)
	if p["status"] != "confirmation_required" || target["id"] != subnetA {
		t.Fatalf("preview: %v", p)
	}
	f.rows[0]["name"], f.rows[1]["name"] = "previous", "web"
	got := stdioDetails(t, srv, "subnet_delete", map[string]any{"name": "web", "confirmed": true})
	if got["reason"] != "USAGE" || len(f.deletes) != 0 {
		t.Fatalf("confirmed name after rename: %v, DELETE %v", got, f.deletes)
	}
	got = stdioDetails(t, srv, "subnet_delete", map[string]any{"subnet_id": target["id"], "confirmed": true})
	if got["status"] != "deleted" || got["subnet_id"] != subnetA || !slices.Equal(f.deletes, []string{subnetA}) {
		t.Fatalf("confirmed UUID after rename: %v, DELETE %v", got, f.deletes)
	}
}

func TestSubnetDeleteMissingNameSettlesIntent(t *testing.T) {
	f := installSubnetFixture(t, map[string]any{"id": subnetA, "name": "live"})
	dir := intent.Dir(".")
	old, err := intent.Open(dir, intent.Intent{
		Tool: "subnet_delete", Name: "web", ProjectID: allowedProject, StartedAt: clock.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	intent.End(old, history.Outcome{})
	if len(intent.Pending(dir)) != 1 {
		t.Fatal("expected an interrupted delete")
	}

	got := stdioDetails(t, newMCPServer(nil), "subnet_delete", map[string]any{"name": "web", "confirmed": true})
	if got["status"] != "already_deleted" || got["name"] != "web" || got["existed"] != false || len(f.deletes) != 0 {
		t.Fatalf("missing name: %v, DELETE %v", got, f.deletes)
	}
	journal, err := history.ReadAll(history.DirOf(dir), func(l history.Line) bool {
		return l.Tool == "subnet_delete" && l.Surface == "mcp" && l.Name == "web" && l.Outcome == history.AlreadyDeleted
	})
	if err != nil || len(journal.Lines) != 2 || journal.Lines[0].IntentID == journal.Lines[1].IntentID || len(intent.Pending(dir)) != 0 {
		t.Fatalf("repeat did not record its outcome and settle the interrupted delete: %v, history %+v, pending %+v", err, journal.Lines, intent.Pending(dir))
	}
}

func TestSubnetDeleteIncompleteList(t *testing.T) {
	for _, tc := range []struct{ id, name string }{{subnetB, ""}, {"broken-id", "web"}} {
		t.Run(tc.id, func(t *testing.T) {
			f := installSubnetFixture(t, map[string]any{"id": tc.id, "name": tc.name})
			got := stdioDetails(t, newMCPServer(nil), "subnet_delete", map[string]any{"name": "web"})
			msg, _ := got["error"].(string)
			if got["reason"] != "API_ERROR" || !strings.Contains(msg, "not complete") || len(f.deletes) != 0 {
				t.Fatalf("invalid subnet in list: %v, DELETE %v", got, f.deletes)
			}
		})
	}
}

func TestSubnetDeleteNameBeforeConsent(t *testing.T) {
	for _, tc := range []struct {
		name      string
		canDelete bool
		dryRun    bool
		wantCode  int
		ask       bool
	}{
		{"in use", false, false, 1, false},
		{"dry run", true, true, 0, false},
		{"decline", true, false, 3, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := installSubnetFixture(t, map[string]any{"id": subnetA, "name": "web", "can_delete": tc.canDelete})
			answer := strings.NewReader("n\n")
			prevTTY, prevIn := confirm.StdinIsTTY, confirm.Stdin
			t.Cleanup(func() { confirm.StdinIsTTY, confirm.Stdin = prevTTY, prevIn })
			confirm.StdinIsTTY, confirm.Stdin = func() bool { return true }, answer
			args := []string{"vpc", "subnet-delete", "web"}
			if tc.dryRun {
				args = append(args, "--dry-run", "--yes")
			}
			code, out, stderr := runCLI(t, "", args...)
			if code != tc.wantCode || (answer.Len() == 0) != tc.ask || len(f.deletes) != 0 {
				t.Fatalf("exit %d, input bytes remaining %d, DELETE %v: %s%s", code, answer.Len(), f.deletes, out, stderr)
			}
			if !tc.canDelete && !strings.Contains(stderr, "can_delete false") ||
				tc.dryRun && !strings.Contains(out, subnetA) {
				t.Errorf("unexpected subnet preview or refusal: %s%s", out, stderr)
			}
		})
	}
}

func TestSubnetsRussianCLI(t *testing.T) {
	installSubnetFixture(t, map[string]any{
		"id": subnetA, "name": "web", "subnet_address": "10.0.4.0/25", "dns_servers": []string{"10.0.4.2"},
	})
	t.Setenv("EVO_LANG", "ru")
	prev := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prev) })
	i18n.SetLang("ru")
	code, out, stderr := runCLI(t, "", "vpc", "subnets")
	if code != 0 || !strings.Contains(out, "DNS-серверы") || !strings.Contains(out, "10.0.4.2") || !strings.Contains(out, "10.0.4.0/25") {
		t.Errorf("Russian table: exit %d: %s%s", code, out, stderr)
	}
	code, out, stderr = runCLI(t, "", "vpc", "subnet-delete", "missing", "--yes")
	if code != 0 || !strings.Contains(out, "missing") || !strings.Contains(out, "имя") || strings.Contains(out, "name указан") {
		t.Errorf("Russian repeat: exit %d: %s%s", code, out, stderr)
	}
	code, out, stderr = runCLI(t, "", "vpc", "subnet-delete", "missing", "--yes", "--json")
	got := parseObject(out)
	note, _ := got["note"].(string)
	i18n.SetLang("en")
	mcp := stdioDetails(t, newMCPServer(nil), "subnet_delete", map[string]any{"name": "missing", "confirmed": true})
	if code != 0 || got["status"] != "already_deleted" || got["name"] != "missing" || !strings.Contains(note, "name") || !reflect.DeepEqual(got, mcp) {
		t.Errorf("repeat in JSON: exit %d: %s%s, MCP %v", code, out, stderr, mcp)
	}
}
