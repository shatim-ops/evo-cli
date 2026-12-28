// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
)

func TestMutationCountedBeforeCall(t *testing.T) {
	op := newFixture(t, ledger(t)).valid(t).Modules[0].Tools[2]
	for _, mode := range []string{"absent", "refused", "expired", "allowed"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			marks, calls := 0, 0
			if mode != "absent" {
				ctx = httpretry.CountWrites(ctx, func() (bool, error) { marks++; return mode == "allowed", nil })
			}
			if mode == "expired" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 9*time.Second)
				defer cancel()
			}
			s := session{ctx: ctx, endpoint: "https://example.invalid", token: "canary-token", client: &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				if n, ok := httpretry.Writes(r.Context()); !ok || n != 1 || marks != 1 {
					t.Fatal("uncounted call")
				}
				return nil, errNetwork
			})}}
			s.end = clock.Now().Add(sessionLifetime)
			_, _ = s.sendMutation(op, map[string]any{"project_id": project, "name": "item"})
			if mode == "expired" && marks != 0 || calls != 0 && mode != "allowed" || mode == "allowed" && (marks != 1 || calls != 1) {
				t.Fatalf("marks %d calls %d", marks, calls)
			}
		})
	}
}

func TestListProjectMismatchRefusesAll(t *testing.T) {
	op := newFixture(t, ledger(t)).valid(t).Modules[0].Tools[1]
	args := map[string]any{"project_id": project, "limit": 2, "page_token": "first"}
	row := func(id, p string) map[string]any {
		return map[string]any{"project_id": p, "id": id, "name": "one", "active": true, "amount": 42}
	}
	page := func(rows ...any) map[string]any {
		return map[string]any{"project_id": project, "items": rows, "next_page_token": "second"}
	}
	first := row("1", project)
	second := row("2", project)
	for _, valid := range []map[string]any{page(first, second), page([]any{}...)} {
		out, err := op.ProjectResponse(args, encode(t, valid))
		if err != nil || strings.Contains(string(encode(t, out)), "project_id") {
			t.Fatal(out, err)
		}
	}
	badProject, repeat := page(first), page(first)
	badProject["project_id"], repeat["next_page_token"] = object, "first"
	extra := row("2", project)
	extra["hidden"] = "canary"
	for _, bad := range []map[string]any{badProject, repeat, page(first, row("2", object)), page(first, first), page(first, extra), page(first, second, row("3", project)), page(first, row("", project))} {
		if out, err := op.ProjectResponse(args, encode(t, bad)); err == nil || out != nil {
			t.Fatal("partial list")
		}
	}
	args["limit"] = 100
	rows := []any{}
	for i := range 65 {
		r := row(fmt.Sprint(i), project)
		r["name"] = strings.Repeat("a", 1024)
		rows = append(rows, r)
	}
	if _, err := op.ProjectResponse(args, encode(t, page(rows...))); err != errPageSize {
		t.Fatal(err)
	}
}

func TestSecretReflection(t *testing.T) {
	for _, tc := range []struct {
		secret, value string
		blocked       bool
	}{
		{"abcdefgh", "zabcdefgh", true}, {"abcdefg", "zabcdefg", false}, {"abcdefg", "abcdefg", true}, {"&<>sample", "escaped &<>sample", true}, {"x\ny", "x\ny", true},
	} {
		raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "result": map[string]any{"discarded": tc.value}})
		_, err := responseGuard{token: "bearer-canary", secrets: []string{tc.secret}}.readRPC(strings.NewReader(string(raw)), false, 1)
		if (err != nil) != tc.blocked {
			t.Errorf("reflection length %d: %v", len(tc.secret), err)
		}
	}
}

func TestShortBearerReflectionContract11(t *testing.T) {
	const shortTok = "tok123"
	raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "result": map[string]any{"discarded": "Bearer " + shortTok}})
	if _, err := (responseGuard{token: shortTok}).readRPC(strings.NewReader(string(raw)), false, 1); err == nil {
		t.Fatal("short Bearer token (< 8 B) bypassed contract 1.1 responseGuard")
	}
	out := map[string]any{"module_answer": map[string]any{"title": "auth=" + shortTok}}
	if !reflected(out, shortTok, nil) {
		t.Fatal("short Bearer token bypassed reflected")
	}
	mod := Module{Manifest: Manifest{Contract: currentContract, Module: "m", Owner: "o", OnCall: "c"}}
	if _, isErr := moduleAnswer(mod, shortTok, out); !isErr {
		t.Fatal("short Bearer token bypassed moduleAnswer on contract 1.1")
	}
}
