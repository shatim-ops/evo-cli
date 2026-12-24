// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bytes"
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func sampleOperation(t *testing.T) Operation {
	t.Helper()
	return newFixture(t, sample(t)).valid(t).Modules[0].Tools[0]
}

func TestA06ClosedSchemas(t *testing.T) {
	op := sampleOperation(t)
	for _, tc := range []struct {
		schema          Schema
		props, required []string
	}{
		{op.ProviderInputSchema(), []string{"project_id", "id"}, []string{"project_id", "id"}},
		{op.UserInputSchema(), []string{"project_id", "id"}, []string{"id"}},
		{op.ProviderOutputSchema(), []string{"project_id", "id", "name", "status"}, []string{"project_id", "id", "name", "status"}},
		{op.UserOutputSchema(), []string{"id", "name", "status"}, []string{"id", "name", "status"}},
	} {
		var shape struct {
			Type                 string
			AdditionalProperties *bool
			Properties           map[string]Property
			Required             []string
		}
		if err := json.Unmarshal(encode(t, tc.schema), &shape); err != nil {
			t.Fatal(err)
		}
		if shape.Type != "object" || shape.AdditionalProperties == nil || *shape.AdditionalProperties || !slices.Equal(shape.Required, tc.required) || len(shape.Properties) != len(tc.props) {
			t.Fatalf("schema: %s", encode(t, tc.schema))
		}
		for _, k := range tc.props {
			if shape.Properties[k].Type != "string" {
				t.Errorf("missing %s", k)
			}
		}
	}
	user := op.UserOutputSchema()
	provider := op.ProviderOutputSchema()
	delete(provider.Properties, "project_id")
	provider.Required = provider.Required[1:]
	if !reflect.DeepEqual(provider, user) {
		t.Fatal("not an exact projection")
	}
	user.Properties["status"].Enum[0] = "changed"
	if provider.Properties["status"].Enum[0] != "ready" || op.Fields[1].Enum[0] != "ready" {
		t.Fatal("shared enum")
	}
}

func TestA06ArgumentsAndResponse(t *testing.T) {
	op := sampleOperation(t)
	args := map[string]any{"project_id": project, "id": object}
	reply := map[string]any{"project_id": project, "id": object, "name": "Пример", "status": "ready"}
	idOnly := map[string]any{"id": object}
	if op.UserInputSchema().Validate(idOnly) != nil || op.ProviderInputSchema().Validate(idOnly) == nil {
		t.Fatal("project boundary")
	}
	out, err := op.ProjectResponse(args, encode(t, reply))
	if err != nil || !reflect.DeepEqual(out, map[string]any{"id": object, "name": "Пример", "status": "ready"}) {
		t.Fatalf("projection: %v %v", out, err)
	}
	for _, s := range []Schema{op.UserInputSchema(), op.ProviderInputSchema(), op.ProviderOutputSchema(), op.UserOutputSchema()} {
		valid := maps.Clone(args)
		if len(s.Properties) > 2 {
			valid = maps.Clone(reply)
		}
		if _, ok := s.Properties["project_id"]; !ok {
			delete(valid, "project_id")
		}
		if s.Validate(valid) != nil || s.Validate(nil) == nil {
			t.Fatal("validity control")
		}
		for _, k := range s.Required {
			bad := maps.Clone(valid)
			delete(bad, k)
			if s.Validate(bad) == nil {
				t.Errorf("missing %s", k)
			}
		}
		for k := range s.Properties {
			for _, v := range []any{nil, "", "  ", false, 3, []any{"a"}, "\t", "x\u2066", string([]byte{0xff})} {
				bad := maps.Clone(valid)
				bad[k] = v
				if s.Validate(bad) == nil {
					t.Errorf("accepted invalid %s", k)
				}
			}
		}
		for _, k := range []string{"confirmed", "extra"} {
			bad := maps.Clone(valid)
			bad[k] = true
			if s.Validate(bad) == nil {
				t.Errorf("accepted %s", k)
			}
		}
	}
	for k, values := range map[string][]any{
		"id": {project, "invalid", nil}, "project_id": {object, "bad"}, "name": {strings.Repeat("я", 129)}, "status": {"Ready", " ready ", "READY", "other"}, "hint": {"go"},
	} {
		for _, v := range values {
			bad := maps.Clone(reply)
			bad[k] = v
			if data, err := op.ProjectResponse(args, encode(t, bad)); err == nil || data != nil {
				t.Errorf("unverified %s escaped", k)
			}
		}
	}
	if data, err := op.ProjectResponse(idOnly, encode(t, reply)); err == nil || data != nil {
		t.Fatal("unchecked arguments")
	}
	for _, b := range [][]byte{
		change(t, encode(t, reply), `"id":`, `"\u0069d":"a","id":`),
		bytes.Repeat([]byte(" "), maxObjectBytes+1), []byte("null"), []byte("{}{}"),
	} {
		if data, err := op.ProjectResponse(args, b); err == nil || data != nil {
			t.Fatal("ambiguous response")
		}
	}
	if ObjectStatus(403) != NotFoundOrHidden || ObjectStatus(404) != NotFoundOrHidden || ObjectStatus(401) != "" || ObjectStatus(500) != "" || NotFoundOrHidden != "not_found_or_hidden" {
		t.Fatal("object status")
	}
}

func TestA04OpaqueIDsAndLengths(t *testing.T) {
	b := rename(t, sample(t), "widget")
	b = change(t, b, "widget_get", "widget_item_get")
	b = change(t, b, `"verb": "get"`, `"verb": "item-get"`)
	b = change(t, b, `"format": "uuid", "minLength": 36, "maxLength": 36`, `"minLength": 3, "maxLength": 256`)
	b = change(t, b, `"maxLength": 128`, `"maxLength": 1024`)
	b = change(t, b, `"fields": [`, `"fields": [{"name":"caption","ru":"Подпись","en":"Caption","maxLength":3},`)
	op := newFixture(t, b).valid(t).Modules[0].Tools[0]
	if op.Name != "widget_item_get" || op.ID.Format != "" {
		t.Fatal("synthetic operation changed")
	}
	s := op.UserInputSchema()
	for _, tc := range []struct {
		id string
		ok bool
	}{
		{"яя", false}, {"яяя", true}, {strings.Repeat("я", 256), true}, {strings.Repeat("x", 257), false}, {strings.Repeat("界", 171), false},
	} {
		if (s.Validate(map[string]any{"id": tc.id}) == nil) != tc.ok {
			t.Errorf("size %d", len(tc.id))
		}
	}
	for _, uuid := range []bool{false, true} {
		test := op
		if uuid {
			test = sampleOperation(t)
		}
		for _, id := range []string{"  abc ", "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"} {
			if uuid && len(id) != 36 {
				continue
			}
			pr := "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
			args := map[string]any{"project_id": pr, "id": id}
			reply := map[string]any{"project_id": strings.ToUpper(pr), "id": id, "name": "one", "status": "ready"}
			if !uuid {
				reply["caption"] = "раз"
			}
			if _, err := test.ProjectResponse(args, encode(t, reply)); err != nil {
				t.Fatal(err)
			}
			reply["id"] = strings.ToUpper(strings.TrimSpace(id))
			if _, err := test.ProjectResponse(args, encode(t, reply)); (err == nil) != uuid {
				t.Errorf("format %q: %v", test.ID.Format, err)
			}
		}
	}
}

func TestA06RawArguments(t *testing.T) {
	op := sampleOperation(t)
	s := op.UserInputSchema()
	valid := encode(t, map[string]any{"id": object})
	for _, b := range [][]byte{
		change(t, valid, `"id":`, `"i\u0064":"bad","id":`),
		change(t, valid, `"id":`, `"project_id":null,"id":`),
		change(t, valid, `"id":`, `"confirmed":true,"id":`),
		change(t, valid, `"id":`, `"project_id":"","id":`),
		change(t, valid, `"id":`, `"ID":`),
	} {
		if data, err := s.Decode(b); err == nil || data != nil {
			t.Fatal("ambiguous input")
		}
	}
	for _, n := range []int{maxObjectBytes - 1, maxObjectBytes, maxObjectBytes + 1} {
		if _, err := s.Decode(pad(valid, n)); (err == nil) != (n <= maxObjectBytes) {
			t.Errorf("object size %d: %v", n, err)
		}
	}
}
