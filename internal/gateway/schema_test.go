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
	if user.Properties["name"].MaxLength != 10*provider.Properties["name"].MaxLength {
		t.Fatal("no room for visible escapes")
	}
	delete(user.Properties, "name")
	delete(provider.Properties, "name")
	if !reflect.DeepEqual(provider, user) {
		t.Fatal("unexpected change to identity or enum")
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
	if err != nil || !reflect.DeepEqual(out, map[string]any{"module_answer": map[string]any{"id": object, "name": "Пример", "status": "ready"}, "_untrusted": []string{"module_answer"}}) {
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
				visible := s.Properties[k].freeText && (v == "x\u2066" || v == "\t") || s.Properties[k].MinLength == 0 && (v == "" || v == "  ")
				if (s.Validate(bad) == nil) != visible {
					t.Errorf("wrong validity of %s for %q", k, v)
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
}

func TestMCPNotFoundOrHidden(t *testing.T) {
	const key = "cloud.ru/objectStatus"
	meta := map[string]any{key: "not_found_or_hidden"}
	if !IsNotFoundOrHidden(true, meta, false) || IsNotFoundOrHidden(false, meta, false) || IsNotFoundOrHidden(true, meta, true) || IsNotFoundOrHidden(true, nil, false) {
		t.Fatal("incorrect MCP error predicate")
	}
	for _, v := range []any{nil, 401, 403, 404, 429, "NOT_FOUND_OR_HIDDEN", "not_found_or_hidden ", []string{NotFoundOrHidden}} {
		if IsNotFoundOrHidden(true, map[string]any{key: v}, false) {
			t.Errorf("accepted %v", v)
		}
	}
}

func TestOptionalAndVisibleResponse(t *testing.T) {
	b := change(t, sample(t), `"name": "status"`, `"name":"status","optional":true`)
	op := newFixture(t, b).valid(t).Modules[0].Tools[0]
	for _, s := range []Schema{op.ProviderOutputSchema(), op.UserOutputSchema()} {
		if slices.Contains(s.Required, "status") || s.Properties["status"].Type != "string" {
			t.Fatal("optional field lost or required")
		}
	}
	args := map[string]any{"project_id": project, "id": object}
	reply := maps.Clone(args)
	reply["name"] = "a\u200b\u202e\n\t\u001b\u2028\u00ad\U000e0001"
	out, err := op.ProjectResponse(args, encode(t, reply))
	if err != nil {
		t.Fatal(err)
	}
	answer := out["module_answer"].(map[string]any)
	if _, ok := answer["status"]; ok || answer["name"] != `a\u200b\u202e\n\t\u001b\u2028\u00ad\U000e0001` || op.UserOutputSchema().Validate(answer) != nil {
		t.Fatalf("unexpected answer %v", out)
	}
	for _, v := range []any{nil, "", "ready\u200b", "other", strings.Repeat("x", 17)} {
		reply["status"] = v
		if _, err := op.ProjectResponse(args, encode(t, reply)); err == nil {
			t.Errorf("accepted optional value %q", v)
		}
	}
	reply["status"] = "ready"
	reply["name"] = "\n"
	if out, err := op.ProjectResponse(args, encode(t, reply)); err != nil || out["module_answer"].(map[string]any)["name"] != `\n` {
		t.Fatal("newline hid the object")
	}
	reply["name"] = strings.Repeat("\u200b", 128)
	if _, err := op.ProjectResponse(args, encode(t, reply)); err != nil {
		t.Fatal(err)
	}
	reply["name"] = strings.Repeat("\u200b", 129)
	if _, err := op.ProjectResponse(args, encode(t, reply)); err == nil {
		t.Fatal("unchecked length")
	}
	op.ID = Identifier{MinLength: 1, MaxLength: 36}
	if op.UserInputSchema().Validate(map[string]any{"id": "a\u200b"}) == nil {
		t.Fatal("invisible ID")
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

func TestFreeTextAndStrictIdentity(t *testing.T) {
	op := sampleOperation(t)
	op.ID = Identifier{MinLength: 1, MaxLength: 36}
	args := map[string]any{"project_id": project, "id": "opaque"}
	for _, val := range []string{"", "  ", "\ufffd", "\u3164", "\u034f", "\ufe00", "\ufe0f", "\U000e0100", "\U000e01ef", "\u115f", "\uffa0", "\u2800"} {
		reply := maps.Clone(args)
		reply["name"], reply["status"] = val, "ready"
		out, err := op.ProjectResponse(args, encode(t, reply))
		if err != nil {
			t.Fatal(err)
		}
		got := out["module_answer"].(map[string]any)
		if op.UserOutputSchema().Validate(got) != nil || got["name"] != visibleText(val) || strings.TrimSpace(val) != "" && got["name"] == val {
			t.Errorf("free text %q: %q", val, got["name"])
		}
		if strings.TrimSpace(val) == "" {
			continue
		}
		if op.UserInputSchema().Validate(map[string]any{"id": "a" + val}) == nil || safeText("ready"+val) || decode(encode(t, map[string]string{"name" + val: "x"}), &map[string]string{}) == nil {
			t.Errorf("unsafe identity/key %q", val)
		}
	}
	for _, key := range []string{"id", "project_id"} {
		err := op.UserInputSchema().Validate(map[string]any{"id": "ok", key: "\u3164canary"})
		if err == nil || !strings.Contains(err.Error(), key) || strings.Contains(err.Error(), "canary") {
			t.Errorf("unsafe error %v", err)
		}
	}
}

func TestProjectResponseUUIDCase(t *testing.T) {
	mod := newFixture(t, ledger(t)).valid(t).Modules[0]
	const projectID = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	const targetID = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	upperProject, upperTarget := strings.ToUpper(projectID), strings.ToUpper(targetID)
	id := Identifier{Format: "uuid", MinLength: 36, MaxLength: 36, EN: "ID", RU: "Код"}
	list := mod.operation("ledger_entry_list")
	list.Item.ID = id
	row := map[string]any{"id": targetID, "project_id": projectID, "name": "one"}
	page := map[string]any{"project_id": projectID, "items": []any{row}}
	args := map[string]any{"project_id": upperProject}
	for _, top := range []string{projectID, upperProject} {
		page["project_id"] = top
		if _, err := list.ProjectResponse(args, encode(t, page)); err != nil {
			t.Errorf("list %s: %v", top, err)
		}
	}
	second := maps.Clone(row)
	second["id"] = upperTarget
	page["items"] = []any{row, second}
	if _, err := list.ProjectResponse(args, encode(t, page)); err != errIdentity {
		t.Errorf("duplicate UUID: %v", err)
	}
	args["id"] = upperTarget
	for _, verb := range []string{"get", "update", "delete", "run"} {
		t.Run(verb, func(t *testing.T) {
			op := mod.operation("ledger_entry_" + verb)
			if op.Mutation == nil {
				op.ID = id
			} else {
				op.Mutation.ResultMode = "object"
				op.Mutation.ResultObjectKind = ""
				op.Result = &ObjectSpec{ID: id, Fields: mod.operation("ledger_entry_get").Fields}
			}
			for _, p := range []string{projectID, upperProject} {
				reply := maps.Clone(row)
				reply["project_id"] = p
				if _, err := op.ProjectResponse(args, encode(t, reply)); err != nil {
					t.Errorf("project %s: %v", p, err)
				}
			}
		})
	}
}

func TestActionResultIdentity(t *testing.T) {
	op := newFixture(t, ledger(t)).valid(t).Modules[0].operation("ledger_entry_run")
	args := map[string]any{"project_id": project, "id": "Alpha"}
	reply := map[string]any{"project_id": project, "id": "run-1"}
	if _, err := op.ProjectResponse(args, encode(t, reply)); err != nil {
		t.Fatal(err)
	}
	op.Mutation.ResultObjectKind = ""
	for _, id := range []string{"run-1", "alpha", "Alpha"} {
		reply["id"] = id
		_, err := op.ProjectResponse(args, encode(t, reply))
		if id == "Alpha" && err != nil || id != "Alpha" && err != errIdentity {
			t.Errorf("id %s: %v", id, err)
		}
	}
}
