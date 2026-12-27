// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/auth"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/gatewayworld"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/intent"
)

type outcome struct {
	row                     int
	mode, reason            string
	exit, attempts, effects int
	pending                 bool
	variant                 gatewayworld.Variant
}

type variant = gatewayworld.Variant

// Each row fixes both the public contract and the independent provider and
// storage observations. Multiple faults can have the same public reason.
var outcomes = []outcome{
	{1, "argument", "USAGE", 1, 0, 0, false, variant{}},
	{1, "nested", "USAGE", 1, 0, 0, false, variant{}},
	{2, "consent", "CONFIRMATION_REQUIRED", 3, 0, 0, false, variant{}},
	{2, "expired", "CONFIRMATION_REQUIRED", 3, 0, 0, false, variant{}},
	{3, "missing", "NOT_FOUND", 4, 0, 0, false, variant{}},
	{3, "hidden", "NOT_FOUND", 4, 0, 0, false, variant{}},
	{4, "token", "CONFIG_INVALID", 2, 0, 0, false, variant{}},
	{4, "file", "CONFIG_INVALID", 2, 0, 0, false, variant{}},
	{4, "token-lost", "CONFIG_INVALID", 2, 0, 0, false, variant{}},
	{4, "file-lost", "CONFIG_INVALID", 2, 0, 0, false, variant{}},
	{4, "host", "CONFIG_INVALID", 2, 0, 0, false, variant{}},
	{4, "changed", "CONFIG_INVALID", 2, 0, 0, false, variant{}},
	{4, "signature", "CONFIG_INVALID", 2, 0, 0, false, variant{}},
	{5, "iam", "AUTH_FAILED", 2, 0, 0, false, variant{}},
	{5, "credentials", "AUTH_REQUIRED", 2, 0, 0, false, variant{}},
	{5, "credentials-lost", "AUTH_REQUIRED", 2, 0, 0, false, variant{}},
	{5, "iam-lost", "AUTH_FAILED", 2, 0, 0, false, variant{}},
	{5, "remote-iam", "AUTH_FAILED", 2, 0, 0, false, variant{}},
	{6, "quota", "API_RATE_LIMITED", 5, 0, 0, false, variant{}},
	{6, "quota-lost", "API_RATE_LIMITED", 5, 0, 0, false, variant{}},
	{6, "busy-lost", "API_RATE_LIMITED", 5, 0, 0, false, variant{}},
	{6, "busy", "API_RATE_LIMITED", 5, 0, 0, false, variant{}},
	{7, "connect", "API_UNREACHABLE", 1, 0, 0, false, variant{InitializeFault: true, Fault: gatewayworld.Drop}},
	{7, "discover", "API_ERROR", 5, 0, 0, false, variant{Drift: gatewayworld.Schema}},
	{8, "invalid", "API_ERROR", 5, 1, 0, false, variant{Reject: "invalid"}},
	{8, "conflict", "API_ERROR", 5, 1, 0, false, variant{Reject: "conflict"}},
	{9, "forbidden", "AUTH_FAILED", 2, 1, 0, false, variant{Reject: "forbidden"}},
	{10, "limited", "API_RATE_LIMITED", 5, 1, 0, false, variant{Reject: "rate_limited"}},
	{10, "http429", "API_RATE_LIMITED", 5, 1, 0, false, variant{MutationHTTP: 429}},
	{11, "http401", "API_ERROR", 5, 1, 0, false, variant{MutationHTTP: 401}},
	{11, "http403", "API_ERROR", 5, 1, 0, false, variant{MutationHTTP: 403}},
	{12, "absent", "NOT_FOUND", 4, 1, 0, false, variant{Reject: NotFoundOrHidden}},
	{13, "cut-before", "API_UNREACHABLE", 1, 1, 0, true, variant{MutationFault: gatewayworld.Drop}},
	{13, "cut-after", "API_UNREACHABLE", 1, 1, 1, true, variant{AfterWrite: gatewayworld.Drop}},
	{13, "timeout", "API_UNREACHABLE", 1, 1, 0, true, variant{MutationDelay: 30 * time.Second, MutationFault: gatewayworld.Drop}},
	{14, "cancel", "INTERRUPTED", 130, 1, 0, true, variant{MutationDelay: 30 * time.Second, MutationFault: gatewayworld.Drop}},
	{15, "http408", "API_ERROR", 5, 1, 0, true, variant{MutationHTTP: 408}},
	{15, "http503", "API_ERROR", 5, 1, 1, true, variant{AfterStatus: 503}},
	{15, "lost-session", "API_ERROR", 5, 1, 0, true, variant{MutationHTTP: 404}},
	{15, "unexpected", "API_ERROR", 5, 1, 0, true, variant{MutationHTTP: 202}},
	{15, "rejection", "API_ERROR", 5, 1, 0, true, variant{Reject: "other"}},
	{15, "malformed", "API_ERROR", 5, 1, 1, true, variant{AfterWrite: gatewayworld.Corrupt}},
	{15, "empty", "API_ERROR", 5, 1, 1, true, variant{AfterWrite: gatewayworld.Empty}},
	{15, "missing-result", "API_ERROR", 5, 1, 1, true, variant{MissingResult: true}},
	{15, "foreign", "API_ERROR", 5, 1, 1, true, variant{ForeignProject: true}},
	{15, "secret", "API_ERROR", 5, 1, 1, true, variant{ReflectSecret: true}},
	{15, "bearer", "API_ERROR", 5, 1, 1, true, variant{ReflectBearer: true}},
	{16, "created", "", 0, 1, 1, false, variant{}},
	{16, "read-back", "", 0, 1, 1, false, variant{ReadFault: gatewayworld.Drop}},
}

func TestLedgerOutcomes(t *testing.T) {
	var rows [16]bool
	seen := map[string]bool{}
	for _, tc := range outcomes {
		if seen[tc.mode] {
			t.Fatalf("duplicate %s", tc.mode)
		}
		seen[tc.mode] = true
		rows[tc.row-1] = true
		t.Run(tc.mode, func(t *testing.T) {
			for _, surface := range []string{"tree", "call", "stdio"} {
				t.Run(surface, func(t *testing.T) { tc.check(t, surface) })
			}
		})
	}
	if slices.Contains(rows[:], false) {
		t.Fatal("incomplete outcome matrix", rows)
	}
}

// Availability can also change after the last plan, before dispatch.
func TestCreateWithoutParentRechecksAtDispatch(t *testing.T) {
	for _, mode := range []string{"token", "file", "iam", "busy", "quota"} {
		t.Run(mode, func(t *testing.T) {
			x, _ := newLedgerModule(t, "api.cloud.ru", ledger(t))
			mod := x.f.valid(t).Modules[0]
			op := mod.operation("ledger_entry_create")
			args := doc{"project_id": gatewayworld.A, "name": "one"}
			want := "CONFIG_INVALID"
			var revoke func()
			switch mode {
			case "token":
				revoke = func() { t.Setenv(mod.Auth, "") }
			case "file":
				dir, err := filepath.EvalSymlinks(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				x.tokens = FileTokenSource{Dir: dir}
				file := filepath.Join(dir, mod.Auth)
				mustWrite(t, file, []byte(x.creds.value))
				revoke = func() {
					if err := os.Remove(file); err != nil {
						t.Fatal(err)
					}
				}
			case "iam":
				want = "AUTH_FAILED"
				refused := false
				x.tokens = ProfileResolver(func() (ProfileTokenSource, string, error) {
					if refused {
						return nil, "", clerrors.New(clerrors.CodeAuthFailed, privateText, profileSecret)
					}
					return func(context.Context) (auth.Token, error) {
						t.Fatal("unexpected IAM call")
						return auth.Token{}, nil
					}, "fixture", nil
				})
				revoke = func() { refused = true }
			case "busy":
				want = "API_RATE_LIMITED"
				revoke = func() {
					for range maxProviderCalls {
						if !x.limits.acquire(mod.providerHost()) {
							t.Fatal("preview reserved a slot")
						}
					}
				}
			case "quota":
				want = "API_RATE_LIMITED"
				revoke = func() { fillGlobalSlots(x.limits) }
			}
			for range 2 {
				if _, err := x.plan(t.Context(), mod, op, args); err != nil {
					t.Fatal(err)
				}
			}
			revoke()
			text, bad := x.send(t.Context(), mod, op, args, func() error {
				t.Error("opened an intent after local refusal")
				return errOperation
			})
			got := x.Snapshot()
			if !bad || parseDoc(t, text)["reason"] != want || got.AuthChecks != 0 || got.Mutations != 0 || got.Writes != 0 {
				t.Fatalf("expected %s before dispatch, provider=%+v", want, got)
			}
		})
	}
}

func (h *harness) scan() {
	h.t.Helper()
	err := filepath.WalkDir(h.dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		b, err := os.ReadFile(path)
		h.clean(string(b))
		return err
	})
	if err != nil {
		h.t.Fatal(err)
	}
}

func (tc outcome) check(t *testing.T, surface string) {
	h := newHarness(t, tc.mode)
	dir := intent.Dir(h.dir)
	journal := history.DirOf(dir)
	// The daily prune and the receipt sync distinguish Discard from no Open.
	if err := os.MkdirAll(journal, 0700); err != nil {
		t.Fatal(err)
	}
	v := tc.variant
	v.Ledger, v.ProviderText = true, privateText
	var mu sync.Mutex
	var sent string
	var calls []string
	var cancel chan struct{}
	if tc.mode == "cancel" {
		cancel = make(chan struct{}, 1)
	}
	verb, args := "create", doc{"project_id": gatewayworld.A, "name": "one", "access_code": privateValue}
	switch tc.mode {
	case "argument":
		args["name"] = strings.Repeat("a", 129)
	case "nested":
		delete(args, "access_code")
		args["settings"] = doc{"nested": doc{"password": privateValue}}
	case "hidden", "missing":
		verb, args = "update", doc{"project_id": gatewayworld.A, "id": "X", "active": false}
		if tc.mode == "missing" {
			args["id"] = "absent"
		}
	}
	v.ObserveLedger = func(name string, raw json.RawMessage) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, name)
		if name != "entry.create" {
			return
		}
		var input doc
		if json.Unmarshal(raw, &input) != nil || !reflect.DeepEqual(input, args) {
			t.Error("wrong provider arguments")
		}
		records, err := intent.ReadRecords(dir, nil)
		if err != nil || len(records) != 1 || !records[0].External || !records[0].Sent || records[0].Ended || records[0].Tool != "ledger_entry_create" || records[0].TokenSource != h.source || records[0].ProjectID != gatewayworld.A || records[0].ID == "" {
			t.Error("missing durable Sent at provider")
		} else {
			sent = records[0].ID
		}
		if cancel != nil {
			select {
			case cancel <- struct{}{}:
			default:
			}
		}
	}
	h.Configure(v)
	var answer doc
	// A local refusal must precede consent. Changes injected after a
	// valid preview and a remote IAM denial must reach confirmation first.
	late := strings.HasSuffix(tc.mode, "-lost") || tc.mode == "remote-iam" || tc.mode == "signature" || tc.mode == "changed"
	localFailure := tc.row >= 4 && tc.row <= 6 && !late
	if surface == "stdio" {
		s := h.session()
		answer = s.call(verb, args, true, nil)
		if late && answer["status"] != "confirmation_required" {
			t.Fatal("expected a valid preview before the change")
		}
		if localFailure && (answer["status"] == "confirmation_required" || answer["preview_id"] != nil || answer["preview"] != nil) {
			t.Fatal("local refusal asked for consent")
		}
		if answer["status"] == "confirmation_required" {
			checkPreview(t, answer, verb, args)
		}
		if answer["status"] == "confirmation_required" && tc.mode != "consent" {
			id := answer["preview_id"]
			confirm := maps.Clone(args)
			confirm["confirmed"], confirm["preview_id"] = true, id
			answer = s.call(verb, confirm, tc.exit != 0, cancel)
			if tc.mode == "expired" && checkPreview(t, answer, verb, args) == id {
				t.Error("expired consent not rotated")
			}
		}
		if tc.mode != "cancel" {
			tc.checkMCP(t, answer)
		}
		if tc.row == 11 {
			if got := s.call("get", doc{"id": "X", "project_id": gatewayworld.A}, false, nil); got["module_answer"] == nil {
				t.Fatal("profile lost")
			}
		}
	} else {
		argv, stdin := h.arguments(surface, verb, args)
		if localFailure {
			code, out, diag := h.run(append(slices.Clone(argv), "--json"), stdin, nil)
			if code != tc.exit || out != "" || parseDoc(t, diag)["error"].(doc)["reason"] != tc.reason {
				t.Fatal("expected local refusal without a prompt")
			}
		}
		if tc.mode != "consent" {
			argv = append(argv, "--yes")
		}
		code, out, diag := h.run(append(argv, "--json"), stdin, cancel)
		if code != tc.exit {
			t.Fatalf("exit=%d want %d", code, tc.exit)
		}
		var failure doc
		approved := false
		for _, line := range strings.Split(diag, "\n") {
			if line == "" {
				continue
			}
			d := parseDoc(t, line)
			if d["status"] == "confirmed" && !approved && failure == nil {
				approved = true
				checkPreview(t, d["preview"].(doc)["details"].(doc), verb, args)
			} else if e, ok := d["error"].(doc); ok && failure == nil {
				failure = e
			} else {
				t.Fatalf("unexpected diagnostic %s", line)
			}
		}
		if (tc.row >= 7 || late) && !approved || localFailure && approved {
			t.Fatal("unexpected approval state")
		}
		if tc.exit == 0 {
			if failure != nil {
				t.Fatal(failure)
			}
			answer = parseDoc(t, out)
		} else {
			if failure["reason"] != tc.reason || failure["code"] != float64(tc.exit) {
				t.Fatalf("error %v", failure)
			}
			if tc.mode == "consent" {
				preview := parseDoc(t, out)
				if preview["status"] != "confirmation_required" {
					t.Fatal("no consent prompt")
				}
				checkPreview(t, preview["preview"].(doc)["details"].(doc), verb, args)
			} else if out != "" {
				t.Fatalf("unexpected stdout %s", out)
			}
			answer = failure
		}
	}
	mu.Lock()
	defer mu.Unlock()
	snapshot := h.Snapshot()
	if snapshot.Mutations != tc.attempts || snapshot.Writes != tc.effects || (snapshot.LastAttempt != "") != (tc.attempts == 1) {
		t.Fatalf("provider counts %+v", snapshot)
	}
	if row := h.Entry(gatewayworld.A, "e-1"); (row != nil) != (tc.effects == 1) || row != nil && row["name"] != "one" {
		t.Fatal("wrong state")
	}
	var expected []string
	if tc.row == 3 {
		expected = append(expected, "entry.get")
	}
	if tc.attempts == 1 {
		expected = append(expected, "entry.create")
	}
	if tc.exit == 0 || surface == "stdio" && tc.row == 11 {
		expected = append(expected, "entry.get")
	}
	if !slices.Equal(calls, expected) || snapshot.ToolCalls != len(expected) {
		t.Fatalf("calls %v want %v", calls, expected)
	}
	// The simulator puts the ledger on the second page of tools/list.
	if tc.row == 7 && (snapshot.AuthChecks == 0 || tc.mode == "discover" && snapshot.DiscoveryCalls != 2 || tc.mode == "connect" && snapshot.DiscoveryCalls != 0) {
		t.Fatal("did not reach expected discovery phase")
	}
	if tc.row >= 4 && tc.row <= 6 {
		_, err := os.Stat(filepath.Join(h.dir, "iam-request"))
		if err != nil && !os.IsNotExist(err) || (err == nil) != (tc.mode == "remote-iam") {
			t.Error("unexpected IAM request count")
		}
	}
	if tc.row != 3 && tc.row <= 6 && snapshot.AuthChecks != 0 {
		t.Error("early failure contacted provider")
	}
	if tc.exit == 0 {
		if answer["status"] != "created" || answer["id"] != "e-1" || answer["next_tool"] != "ledger_entry_get" || answer["next_args"].(doc)["id"] != "e-1" || answer["module_answer"].(doc)["id"] != "e-1" {
			t.Fatal(answer)
		}
	}
	if tc.pending && answer != nil && !strings.Contains(string(encode(t, answer)), "Outcome unknown. Check with ledger_entry_get. Do not retry blindly.") {
		t.Errorf("missing recovery guidance: %v", answer)
	}
	records, err := intent.ReadRecords(dir, nil)
	if err != nil || tc.pending && (len(records) != 1 || records[0].ID != sent || !records[0].Sent || !records[0].Ended) || !tc.pending && len(records) != 0 {
		t.Errorf("pending=%d err=%v", len(records), err)
	}
	j, err := history.ReadAll(journal, nil)
	if err != nil || len(j.Lines) != tc.attempts {
		t.Fatalf("history=%d err=%v", len(j.Lines), err)
	}
	if tc.attempts == 1 {
		line := j.Lines[0]
		want := history.Error
		if tc.pending {
			want = history.Unknown
		} else if tc.exit == 0 {
			want = history.Created
		}
		if line.IntentID != sent || line.Outcome != want || line.Reason != tc.reason || line.Kind != "ledger/entry" || tc.exit == 0 && line.ResourceID != "e-1" {
			t.Errorf("history %v", line)
		}
	}
	if _, err := os.Stat(filepath.Join(journal, "pruned")); err != nil && !os.IsNotExist(err) || (tc.row >= 7) != (err == nil) {
		t.Errorf("unexpected intent lifecycle: pruned=%v", err == nil)
	}
	if _, err := os.Stat(filepath.Join(h.dir, "receipt-synced")); err != nil && !os.IsNotExist(err) || (tc.row >= 7) != (err == nil) {
		t.Errorf("unexpected receipt sync=%v", err == nil)
	}
	h.scan()
}

func (tc outcome) checkMCP(t *testing.T, answer doc) {
	t.Helper()
	reason, _ := answer["reason"].(string)
	if answer["status"] == "confirmation_required" && reason == "" {
		reason = clerrors.CodeConfirmationRequired
	}
	code := 0
	if reason != "" {
		code = clerrors.ExitCode(clerrors.New(reason, "", ""))
	}
	if reason != tc.reason || code != tc.exit {
		t.Fatalf("MCP reason=%s exit=%d want %s/%d, %v", reason, code, tc.reason, tc.exit, answer)
	}
}

func checkPreview(t *testing.T, preview doc, verb string, args doc) string {
	t.Helper()
	id, _ := preview["preview_id"].(string)
	p, ok := preview["preview"].(doc)
	visible := maps.Clone(args)
	if visible["access_code"] != nil {
		visible["access_code"] = "***"
	}
	if !ok || id == "" || preview["status"] != "confirmation_required" || !reflect.DeepEqual(preview["_untrusted"], []any{"preview"}) || p["operation"] != "ledger_entry_"+verb || p["project_id"] != gatewayworld.A || p["effects"] != "Changes the entry" || p["cost"] != "Price unknown, the resource may incur charges" || !reflect.DeepEqual(p["arguments"], visible) {
		t.Fatal("wrong preview, cost or visible arguments")
	}
	return id
}

func (h *harness) arguments(surface, verb string, args doc) ([]string, string) {
	a := maps.Clone(args)
	delete(a, "project_id")
	var stdin string
	var files []string
	for _, k := range []string{"access_code", "settings"} {
		if v, ok := a[k]; ok {
			files = append(files, "--"+strings.ReplaceAll(k, "_", "-")+"-file", "-")
			if k == "access_code" {
				stdin = v.(string)
			} else {
				stdin = string(encode(h.t, v))
			}
			delete(a, k)
		}
	}
	if surface == "call" {
		return append([]string{"tools", "call", "ledger_entry_" + verb, "--args-json", string(encode(h.t, a))}, files...), stdin
	}
	argv := []string{"ledger", "entry-" + verb}
	if id, ok := a["id"].(string); ok {
		argv = append(argv, id)
		delete(a, "id")
	}
	for _, k := range slices.Sorted(maps.Keys(a)) {
		flag := "--" + strings.ReplaceAll(k, "_", "-")
		if tags, ok := a[k].([]any); ok {
			for _, v := range tags {
				argv = append(argv, flag, v.(string))
			}
		} else {
			argv = append(argv, fmt.Sprintf("%s=%v", flag, a[k]))
		}
	}
	return append(argv, files...), stdin
}
