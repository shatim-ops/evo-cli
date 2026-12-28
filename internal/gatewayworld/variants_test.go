// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gatewayworld

import (
	"bytes"
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"testing"
)

func toolContent(t *testing.T, data []byte) (json.RawMessage, string) {
	t.Helper()
	var out struct {
		StructuredContent json.RawMessage
		Content           []struct{ Type, Text string }
	}
	if json.Unmarshal(result(t, data, `"read"`), &out) != nil || out.StructuredContent == nil || len(out.Content) != 1 || out.Content[0].Type != "text" {
		t.Fatalf("invalid tool response: %s", data)
	}
	return out.StructuredContent, out.Content[0].Text
}

func TestMCPToolSchemas(t *testing.T) {
	w := New(t)
	c := start(t, w, S1, C)
	type schema struct {
		Type                 string
		Properties           map[string]struct{ Type string }
		Required             []string
		AdditionalProperties *bool
	}
	checkSchema := func(s schema, want []string) {
		t.Helper()
		if s.Type != "object" || s.AdditionalProperties == nil || *s.AdditionalProperties || s.Properties == nil ||
			len(s.Properties) != len(want) || !slices.Equal(s.Required, want) {
			t.Fatalf("expected a closed object with fields %v, got %+v", want, s)
		}
		for _, k := range want {
			if s.Properties[k].Type != "string" {
				t.Fatalf("missing or non-string property %q", k)
			}
		}
	}
	for _, tc := range []struct {
		page, id, name, call string
		input, output        []string
	}{
		{list, "2", "ping", `{"jsonrpc":"2.0","id":"read","method":"tools/call","params":{"name":"ping"}}`, nil, []string{"reply"}},
		{`{"jsonrpc":"2.0","id":3,"method":"tools/list","params":{"cursor":"next"}}`, "3", "get_object", objectCall(A, X),
			[]string{"project_id", "id"}, []string{"project_id", "id", "name", "status"}},
	} {
		var page struct {
			Tools []struct {
				Name                      string
				InputSchema, OutputSchema schema
			}
		}
		if json.Unmarshal(result(t, c.post(t, tc.page, 200).body, tc.id), &page) != nil || len(page.Tools) != 1 || page.Tools[0].Name != tc.name {
			t.Fatalf("expected tool %s", tc.name)
		}
		tool := page.Tools[0]
		checkSchema(tool.InputSchema, tc.input)
		checkSchema(tool.OutputSchema, tc.output)
		raw, text := toolContent(t, c.post(t, tc.call, 200).body)
		var values map[string]any
		if string(raw) != text || json.Unmarshal(raw, &values) != nil || len(values) != len(tc.output) {
			t.Fatalf("unexpected %s output: %s", tc.name, raw)
		}
		for _, k := range tool.OutputSchema.Required {
			if _, ok := values[k].(string); !ok {
				t.Fatalf("missing or invalid %s in %s", k, raw)
			}
		}
	}
}

func TestObjectMutants(t *testing.T) {
	w := New(t)
	c := start(t, w, S1, C)
	for _, mutant := range []Mutant{SwappedID, MissingRequiredField, ExtraUndeclaredField, DuplicateJSONKey} {
		t.Run(string(mutant), func(t *testing.T) {
			w.Configure(Variant{Mutant: mutant})
			raw, text := toolContent(t, c.call(t, A, 200).body)
			if string(raw) != text || !bytes.Equal(raw, get(t, w, S1, A, 200)) {
				t.Fatal("object representations differ")
			}
			want := map[string]string{"project_id": A, "id": "X", "name": "alpha", "status": "ready"}
			switch mutant {
			case SwappedID:
				want["id"] = "Y"
			case MissingRequiredField:
				delete(want, "status")
			case ExtraUndeclaredField:
				want["extra"] = "undeclared"
			case DuplicateJSONKey:
				// A last-key-wins decoder alone cannot see the first project.
				if bytes.Count(raw, []byte(`"project_id":`)) != 2 ||
					!bytes.Contains(raw, []byte(`"project_id":"`+B+`","project_id":"`+A+`"`)) {
					t.Fatalf("missing conflicting keys: %s", raw)
				}
			}
			var got map[string]string
			if json.Unmarshal(raw, &got) != nil || !maps.Equal(got, want) {
				t.Fatalf("%s: got %s, want %v", mutant, raw, want)
			}
		})
	}
	w.Configure(Variant{Mutant: StructuredTextDesync})
	raw, text := toolContent(t, c.call(t, A, 200).body)
	checkCard(t, raw, card{A, "X", "alpha", "ready"})
	checkCard(t, []byte(text), card{A, "Y", "alpha", "ready"})
	checkCounts(t, w, Snapshot{AuthChecks: 11, ToolCalls: 5, OwnershipChecks: 9, ContentReads: 9, Deliveries: 9})
}

func TestMutationAttempts(t *testing.T) {
	w := New(t)
	c := start(t, w, S1, C)
	c.post(t, list, 200)
	c.call(t, A, 200)
	checkCounts(t, w, Snapshot{AuthChecks: 4, DiscoveryCalls: 1, ToolCalls: 1, OwnershipChecks: 1, ContentReads: 1, Deliveries: 1})
	write := `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"delete_object","arguments":{"confirm":true}}}`
	if !bytes.Contains(c.post(t, write, 200).body, []byte(`"code":-32602`)) {
		t.Fatal("write was not rejected")
	}
	request(t, c.http, http.MethodPut, c.url, c.token, "", c.headers(), 405)
	request(t, c.http, http.MethodDelete, c.url, c.token, "", c.headers(), 204)
	checkCounts(t, w, Snapshot{AuthChecks: 6, DiscoveryCalls: 1, ToolCalls: 2, OwnershipChecks: 1, ContentReads: 1, Deliveries: 1, Mutations: 2, SessionDeletes: 1})
}

func TestSubjectOverrides(t *testing.T) {
	w := New(t)
	a, b := start(t, w, S1, C), start(t, w, S2, C)
	t.Run("concurrent", func(t *testing.T) {
		t.Run(S1, func(t *testing.T) {
			t.Parallel()
			w.ConfigureFor(S1, Variant{Mutant: SwappedID})
			checkResult(t, a.call(t, A, 200).body, card{A, "Y", "alpha", "ready"})
			checkCard(t, get(t, w, S1, A, 200), card{A, "Y", "alpha", "ready"})
		})
		t.Run(S2, func(t *testing.T) {
			t.Parallel()
			w.ConfigureFor(S2, Variant{HTTPStatus: 429})
			b.call(t, B, 429)
			get(t, w, S2, B, 429)
		})
	})
	w.Configure(Variant{})
	checkResult(t, a.call(t, A, 200).body, card{A, "X", "alpha", "ready"})
	checkResult(t, b.call(t, B, 200).body, card{B, "X", "beta", "paused"})
	checkCounts(t, w, Snapshot{AuthChecks: 10, ToolCalls: 4, OwnershipChecks: 6, ContentReads: 4, Deliveries: 4})
}

func TestResetObjects(t *testing.T) {
	w := New(t)
	c := start(t, w, S1, C)
	w.Configure(Variant{MoveBeforeRead: true})
	checkHidden(t, c.call(t, A, 200).body)
	w.Configure(Variant{})
	checkCard(t, get(t, w, S1, A, 200), card{A, "X", "beta", "paused"})
	w.ResetObjects()
	checkResult(t, c.call(t, A, 200).body, card{A, "X", "alpha", "ready"})
	checkCard(t, get(t, w, S2, B, 200), card{B, "X", "beta", "paused"})
	w.Configure(Variant{BeforeRead: w.ResetObjects})
	checkHidden(t, c.call(t, A, 200).body)
	checkCounts(t, w, Snapshot{AuthChecks: 7, ToolCalls: 3, OwnershipChecks: 5, ContentReads: 3, Deliveries: 3})
}
