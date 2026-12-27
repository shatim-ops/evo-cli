// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/mcp"
)

func ledger(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/ledger.json")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestContractV10Unchanged(t *testing.T) {
	b := sample(t)
	f := newFixture(t, b)
	op := f.valid(t).Modules[0].Tools[0]
	out, err := op.ProjectResponse(map[string]any{"project_id": project, "id": object}, encode(t, map[string]any{"project_id": project, "id": object, "name": "alpha", "status": "ready"}))
	if err != nil || string(encode(t, out)) != `{"_untrusted":["module_answer"],"module_answer":{"id":"`+object+`","name":"alpha","status":"ready"}}` {
		t.Fatal(out, err)
	}
	for _, bad := range [][]byte{change(t, b, `"profile":`, `"args":[],"profile":`), change(t, b, `"name": "status"`, `"type":"string","name":"status"`), change(t, b, `"profile":`, `"project_proof":"object","profile":`)} {
		f.replaceFile(t, bad).isolatedFailure(t, errJSON)
	}
}

func TestMutationManifestRules(t *testing.T) {
	b := ledger(t)
	f := newFixture(t, b)
	f.valid(t)
	var doc map[string]any
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	source := encode(t, doc)
	for name := range reservedFields {
		f.replaceFile(t, change(t, source, `"name":"state"`, `"name":"`+name+`"`)).rejectRule(t)
	}
	for _, tc := range [][2]string{
		{`"name":"state"`, `"name":"wait"`}, {`"name":"state"`, `"name":"wait_seconds"`},
		{`"name":"state"`, `"name":"region"`}, {`"name":"state"`, `"name":"profile"`},
		{`"name":"state"`, `"name":"page_token"`}, {`"name":"state"`, `"name":"Bad"`},
		{`"name":"state"`, `"name":"` + strings.Repeat("a", 65) + `"`},
		{`"en":"State"`, `"en":"` + strings.Repeat("a", 129) + `"`},
		{`"name":"state"`, `"name":"state","format":"uri"`},
		{`"name":"state"`, `"name":"state","position":true`},
		{`"name":"state"`, `"name":"state","default":"open"`},
		{`"enum":["open","closed"]`, `"enum":["open","open"]`},
		{`"max_length":16`, `"max_length":16,"min_length":20`},
		{`"max_length":16,`, ""}, {`"max_items":32,`, ""}, {`"max_item_length":256,`, ""},
		{`"maximum":9007199254740991,`, ""},
		{`"maxLength":1024`, `"maxLength":1024,"enum":["` + strings.Repeat("x", 129) + `"]`},
		{`"type":"integer"`, `"type":"integer","enum":["a"]`},
		{`"kind":"create"`, `"kind":"create","target_arg":"name"`},
		{`"kind":"create"`, `"kind":"create","preflight_get":"ledger_entry_get"`},
		{`"kind":"update"`, `"kind":"update","delete_operation":"ledger_entry_delete"`},
		{`"kind":"update"`, `"kind":"other"`},
		{`"preflight_get":"ledger_entry_get",`, ""},
		{`"ref":"ledger_entry_get",`, ""},
		{`"cost":"unknown"`, `"cost":"paid","cost_source":"https://example.invalid"`},
		{`"effects":`, `"idempotent":true,"effects":`},
		{`"en":"Changes the entry"`, `"en":"` + strings.Repeat("x", 257) + `"`},
		{`"at_most_one":[["tags","settings"]]`, `"at_most_one":[["name","tags"],["tags","settings"],["name","settings"],["access_code","name"],["tags","access_code"]]`},
		{`"project_proof":"object",`, ""}, {`"object",`, `"bad",`},
		{`"profile":"object-list/1"`, `"profile":"other"`},
		{`"type":"integer"`, `"type":"number"`},
		{`"type":"boolean"`, `"type":"boolean","maxLength":20`},
		{`"type":"boolean"`, `"type":"boolean","maxLength":0`},
		{`"profile":"object-list/1"`, `"profile":"object-list/1","id":{}`},
		{`"max_length":16`, `"max_length":4097`},
		{`"max_items":32`, `"max_items":33`},
		{`"max_item_length":256`, `"max_item_length":257`},
		{`"maximum":9007199254740991`, `"maximum":9007199254740992`},
		{`"minimum":-10,`, ""},
		{`"ref":"ledger_entry_get"`, `"ref":"ledger_entry_list"`},
		{`"secret":true`, `"secret":true,"format":"uuid"`},
		{`"secret":true`, `"secret":true,"position":true`},
		{`"secret":true`, `"secret":true,"enum":["x"]`},
		{`"position":true`, `"position":true,"unknown":false`},
		{`"destructive":true`, `"destructive":false`},
		{`"destructive":false,`, ""},
		{`"preflight_get":"ledger_entry_get"`, `"preflight_get":"ledger_entry_list"`},
		{`"target_arg":"id"`, `"target_arg":"name"`},
		{`"read_after":"ledger_entry_get"`, `"read_after":"ledger_entry_delete"`},
		{`"read_after":"ledger_entry_get",`, ""},
		{`"delete_operation":"ledger_entry_delete",`, ""},
		{`"delete_operation":"ledger_entry_delete"`, `"delete_operation":"ledger_entry_update"`},
		{`"delete_operation":`, `"no_delete_reason":{"ru":"Нет","en":"None"},"delete_operation":`},
		{`"kind":"create"`, `"kind":"create","parent_preflight":{"operation":"ledger_entry_list","arg":"name"}`},
		{`"result_mode":"object"`, `"result_mode":"empty"`},
		{`"cost":"unknown"`, `"cost":"free"`},
		{`"cost":"unknown"`, `"cost":"free","cost_source":"http://example.invalid"`},
		{`"cost":"unknown"`, `"cost":"bad"`},
		{`"effects":`, `"confirm_mode":"auto","effects":`},
		{`"at_most_one":[["tags","settings"]]`, `"at_most_one":[["tags","absent"]]`},
		{`"at_most_one":[["tags","settings"]]`, `"at_most_one":[["tags","tags"]]`},
		{`"name":"state"`, `"name":"password"`},
		{`"name":"state"`, `"name":"limit"`},
		{`"name":"state"`, `"name":"id"`},
	} {
		bad := change(t, source, tc[0], tc[1])
		f.replaceFile(t, bad).rejectRule(t)
	}
}

func (f fixture) rejectRule(t *testing.T) {
	t.Helper()
	got, err := f.verify(f.sign(t, "first"))
	if err != nil || len(got.Modules) != 0 || len(got.Rejected) != 1 || got.Rejected[0].Cause == nil {
		t.Errorf("invalid declaration accepted: %s", f.files[0])
	}
}

func TestContractV11Bounds(t *testing.T) {
	f := newFixture(t, ledger(t))
	mod := f.valid(t).Modules[0]
	old := f
	old.index = change(t, old.index, `"min_core":"1.11.0"`, `"min_core":"1.10.9"`)
	old.isolatedFailure(t, errCore)
	for _, n := range []int{32, 33} {
		m := mod.Manifest
		op := m.Tools[0]
		m.Tools = nil
		for i := range n {
			op.CLI.Verb = fmt.Sprintf("get%d", i)
			op.Name = m.Prefix + op.CLI.Verb
			op.UpstreamName = op.Name
			m.Tools = append(m.Tools, op)
		}
		g := f.replaceFile(t, encode(t, m))
		if n == 32 {
			g.valid(t)
		} else {
			g.isolatedFailure(t, errManifest)
		}
	}
	for _, i := range []int{1, 2} {
		op := mod.Tools[i]
		max := 6
		if i == 2 {
			max = 8
		}
		for j := len(op.Args); j <= max; j++ {
			op.Args = append(op.Args, Argument{Name: fmt.Sprintf("arg%d", j), Type: "boolean", RU: "Ф", EN: "F"})
		}
		if mod.validateProfile(op) == nil {
			t.Fatal("too many arguments")
		}
		op.Args = op.Args[:max]
		if err := mod.validateProfile(op); err != nil {
			t.Fatal(err)
		}
	}
	item := *mod.Tools[1].Item
	for j := len(item.Fields); j < 13; j++ {
		item.Fields = append(item.Fields, Field{Name: fmt.Sprintf("flag%d", j), Type: "boolean", RU: "Ф", EN: "F"})
	}
	if item.validate(12) == nil {
		t.Fatal("too many item fields")
	}
	item.Fields = item.Fields[:12]
	if err := item.validate(12); err != nil {
		t.Fatal(err)
	}
}

func TestExternalToolExactSize(t *testing.T) {
	b := ledger(t)
	f := newFixture(t, b)
	mod := f.valid(t).Modules[0]
	x, r := newLedger(t)
	s := mcp.NewWithRegistry(r, core)
	if err := s.SetToolsets([]string{"ledger"}); err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, entry := range s.ListTools() {
		if !strings.HasPrefix(entry.Name, mod.Prefix) {
			continue
		}
		count++
		op := mod.operation(entry.Name)
		e := mod.Declaration(op)
		if !bytes.Equal(encode(t, entry), encode(t, e.MCPEntry(false))) {
			t.Fatalf("%s differs from tools/list", entry.Name)
		}
		if op.Profile == mutationProfile && op.Mutation.Kind == "update" {
			p := e.InputSchema["properties"].(map[string]any)["amount"].(map[string]any)
			if _, ok := p["maximum"].(int); !ok {
				t.Fatal("non-integer schema")
			}
		}
	}
	if count != len(mod.Tools) {
		t.Fatal("incomplete catalog")
	}
	if x.Snapshot().AuthChecks != 0 {
		t.Fatal("listing connected to module")
	}
	op := mod.operation("ledger_entry_create")
	for _, ru := range []bool{false, true} {
		size := len(encode(t, mod.Declaration(op).MCPEntry(ru)))
		desc := op.Description.EN
		if ru {
			desc = op.Description.RU
		}
		padding := 1500 - size
		if padding < 0 {
			t.Fatal(size)
		}
		// Ampersands expand to six bytes, so a large wire entry can
		// comfortably pass every per-text character limit.
		exact := desc + strings.Repeat("&", padding/6) + strings.Repeat("x", padding%6)
		valid := change(t, b, desc, exact)
		loaded := f.replaceFile(t, valid).valid(t).Modules[0]
		measured := loaded.Declaration(loaded.operation(op.Name)).MCPEntry(ru)
		if n := len(encode(t, measured)); n != 1500 {
			t.Fatal(n)
		}
		g := f.replaceFile(t, change(t, b, desc, exact+"x"))
		got, err := g.verify(g.sign(t, "first"))
		if err != nil || len(got.Rejected) != 1 || len(got.Modules) != 0 || !strings.Contains(got.Rejected[0].Cause.Error(), "1500") {
			t.Errorf("size not enforced: %s %v", desc, got.Rejected)
		}
	}
}

func TestProfileValidationErrors(t *testing.T) {
	mod := newFixture(t, ledger(t)).valid(t).Modules[0]
	prev := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prev) })
	const canary = "invalid-input-canary"
	for _, lang := range []struct{ code, operation, field, data string }{
		{i18n.EN, "invalid module operation", "invalid module field", "invalid operation data (field %s)"},
		{i18n.RU, "некорректная операция модуля", "некорректное поле модуля", "некорректные данные операции (поле %s)"},
	} {
		i18n.SetLang(lang.code)
		if errOperation.Error() != lang.operation || errField.Error() != lang.field {
			t.Errorf("%s: unexpected manifest errors: %v, %v", lang.code, errOperation, errField)
		}
		for _, tc := range []struct {
			op, field string
			good, bad map[string]any
		}{
			{"ledger_entry_list", "state", map[string]any{"state": "open"}, map[string]any{"state": canary}},
			{"ledger_entry_create", "name", map[string]any{"name": "entry"}, map[string]any{"name": []string{canary}}},
		} {
			op := mod.operation(tc.op)
			t.Run(lang.code+"/"+op.Profile, func(t *testing.T) {
				schema, validate := op.UserInputSchema(), mod.Declaration(op).ValidateArgs
				if schema.Validate(tc.good) != nil || validate(tc.good) != nil {
					t.Fatal("valid arguments rejected")
				}
				want := fmt.Sprintf(lang.data, tc.field)
				_, decoded := schema.Decode(encode(t, tc.bad))
				for _, err := range []error{schema.Validate(tc.bad), decoded} {
					if !errors.Is(err, errObject) || err.Error() != want {
						t.Errorf("schema error = %v, want errObject with %q", err, want)
					}
				}
				var usage *clerrors.CLIError
				err := validate(tc.bad)
				if !errors.As(err, &usage) || usage.Code != clerrors.CodeUsage || usage.Message != want ||
					strings.Contains(err.Error(), "object-get/1") || strings.Contains(err.Error(), canary) {
					t.Errorf("ValidateArgs = %v, want USAGE with %q", err, want)
				}
			})
		}
	}
}

func TestTypedArguments(t *testing.T) {
	mod := newFixture(t, ledger(t)).valid(t).Modules[0]
	create := mod.operation("ledger_entry_create")
	schema := create.UserInputSchema()
	for _, raw := range []string{
		`{"name":"n","settings":{"a":1,"a":2}}`,
		`{"name":"n","settings":{"a":[{"token":"canary"}]}}`,
		`{"name":"n","settings":{"a":null}}`,
		`{"name":"n","settings":{"a":[[[{}]]]}}`,
		`{"name":"n","settings":{},"tags":[]}`,
		`{"name":"n","tags":[true]}`,
		`{"name":"n","tags":["a\tb"]}`,
		`{"name":"n","tags":["` + strings.Repeat("x", 257) + `"]}`,
	} {
		if _, err := schema.Decode([]byte(raw)); err == nil {
			t.Fatal("accepted invalid input")
		}
	}
	good, err := schema.Decode([]byte(`{"name":"n","access_code":"x\ty","settings":{"a":[{"n":9007199254740993,"m":1.2300}]}}`))
	if err != nil || !strings.Contains(string(encode(t, good)), "1.2300") || !strings.Contains(string(encode(t, good)), "9007199254740993") {
		t.Fatal("lost object number", err)
	}
	list := mod.operation("ledger_entry_list").UserInputSchema()
	for _, args := range []map[string]any{{"state": "Open"}, {"limit": 0}, {"limit": 101}, {"limit": 1.25}, {"page_token": "a/"}, {"page_token": ""}} {
		if list.Validate(args) == nil {
			t.Fatal("invalid list arguments")
		}
	}
	create.Args[0].Format = "https_url"
	for _, s := range []string{"http://example.invalid", "https://a:b@example.invalid", "https://example.invalid#frag"} {
		if create.UserInputSchema().Validate(map[string]any{"name": s}) == nil {
			t.Fatal("invalid https_url")
		}
	}
}

func TestManifestReservedCLIArgs(t *testing.T) {
	b := ledger(t)
	f := newFixture(t, b)
	for _, name := range []string{
		"dry_run", "yes", "json", "verbose", "no_color", "help", "version",
		"modules", "module_token_source", "module_tokens_dir",
		"arg", "args", "args_json", "args_file", "confirm_preview",
	} {
		t.Run(name, func(t *testing.T) {
			bad := change(t, b, `"name": "state"`, `"name":"`+name+`"`)
			if name == "args" {
				bad = change(t, b, `"name": "access_code"`, `"name":"args"`)
			}
			g := f.replaceFile(t, bad)
			got, err := g.verify(g.sign(t, "first"))
			if err != nil || len(got.Modules) != 0 || len(got.Rejected) != 1 || !strings.Contains(got.Rejected[0].Cause.Error(), "args.reserved") {
				t.Fatalf("want args.reserved, got %v %v", got.Rejected, err)
			}
		})
	}
}

func TestMutationResultObjectKind(t *testing.T) {
	b := ledger(t)
	f := newFixture(t, b)
	for _, kind := range []string{"create", "update", "delete"} {
		t.Run(kind, func(t *testing.T) {
			mod := f.valid(t).Modules[0]
			for i, op := range mod.Tools {
				if op.Mutation != nil && op.Mutation.Kind == kind {
					mod.Tools[i].Mutation.ResultMode = "object"
					mod.Tools[i].Result = mod.operation("ledger_entry_update").Result
					mod.Tools[i].Mutation.ResultObjectKind = "other"
				}
			}
			g := f.replaceFile(t, encode(t, mod.Manifest))
			got, err := g.verify(g.sign(t, "first"))
			if err != nil || len(got.Modules) != 0 || len(got.Rejected) != 1 || !strings.Contains(got.Rejected[0].Cause.Error(), "mutation.result_object_kind") {
				t.Fatalf("want mutation.result_object_kind, got %v %v", got.Rejected, err)
			}
		})
	}
}
