// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/secretsent"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

func TestA03OneChange(t *testing.T) {
	b := sample(t)
	f := newFixture(t, b, rename(t, b, "other"))
	f.valid(t)
	for _, tc := range []struct {
		name, from, to string
		want           error
	}{
		{"contract", "1.0", "2.0", errManifest},
		{"unknown minor", "1.0", "1.7", errManifest},
		{"optional type", `"name": "status"`, `"name":"status","optional":"true"`, errJSON},
		{"module", `"module": "sample"`, `"module": "../sample"`, errManifest},
		{"version", "1.2.0", "1.2", errManifest},
		{"owner", `"owner": "example-team",`, "", errManifest},
		{"on call", "example-duty", " ", errJSON},
		{"prefix", "sample_", "Sample_", errManifest},
		{"group", `"group": "sample"`, `"group": "other"`, errManifest},
		{"help", `"en": "Example records"`, `"en": null`, errJSON},
		{"unknown", `"contract":`, `"trusted":true,"contract":`, errJSON},
		{"case", `"owner":`, `"OWNER":`, errJSON},
		{"duplicate", `"owner":`, `"owner":"other","owner":`, errJSON},
		{"escaped duplicate", `"verb":`, `"verb":"get","v\u0065rb":`, errJSON},
		{"utf8", "example-duty", string([]byte{0xff}), errJSON},
		{"surrogate", "example-team", `\ud800`, errJSON},
		{"nul", "example-duty", `example\u0000duty`, errJSON},
		{"control", "Example records", `x\u001fy`, errJSON},
		{"bidi", "Read a record", `Read\u202e a record`, errJSON},
		{"isolate", "Record ID", "A\u2066B", errJSON},
		{"ansi", "Example records", `x\u001b[0m`, errJSON},
		{"C1", "Record state", `\u009b31m`, errJSON},
		{"enum escape", "ready", `r\u0009eady`, errJSON},
		{"label", "Название", `\u200eНазвание`, errJSON},
		{"profile", "object-get/1", "list/1", errOperation},
		{"object kind", `"object_kind": "record",`, "", errOperation},
		{"upstream", "get_object", "get/object", errOperation},
		{"verb", "\"get\"", "\"get--item\"", errOperation},
		{"name", "sample_get", "sample_other", errOperation},
		{"title", "Read a record", "", errJSON},
		{"description", `"en": "Read a record by ID"`, `"en": ""`, errJSON},
		{"id format", "uuid", "uri", errField},
		{"min", `"minLength": 36`, `"minLength": 35`, errField},
		{"max", `"maxLength": 36`, `"maxLength": 35`, errField},
		{"float", `"maxLength": 128`, `"maxLength": 128.0`, errJSON},
		{"negative", `"maxLength": 128`, `"maxLength": -1`, errField},
		{"empty enum", `["ready", "pending"]`, "[]", errField},
		{"repeat enum", "pending", "ready", errField},
		{"enum too long", "pending", strings.Repeat("x", 17), errField},
		{"repeat field", `"name": "status"`, `"name": "name"`, errField},
		{"note incomplete", `"ru": "Состояние записи",`, "", errField},
		{"note runes", "Состояние записи", strings.Repeat("x", maxNoteRunes+1), errField},
		{"note bytes", "Record state", strings.Repeat("界", maxNoteBytes/3+1), errField},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.replaceFile(t, change(t, b, tc.from, tc.to)).isolatedFailure(t, tc.want)
		})
	}
	for _, member := range []string{`"project_bound":false`, `"project_arg":"project_id"`, `"class":"read"`, `"input_schema":{}`, `"output_schema":{}`, `"trusted":true`, `"aliases":[]`} {
		f.replaceFile(t, change(t, b, `"profile":`, member+`,"profile":`)).isolatedFailure(t, errJSON)
	}
	for _, bad := range []string{"none", "CLOUDRU_API_KEY", "EVOLUTION_KEY", "MCP_BEARER_TOKEN", "canary-value", "EVO_MODULE_OTHER_TOKEN", "EVO_MODULE_SAMPLE__TOKEN"} {
		f.replaceFile(t, change(t, b, "EVO_MODULE_SAMPLE_TOKEN", bad)).isolatedFailure(t, errAuth)
	}
	for _, field := range []string{"id", "project_id", "confirmed", "approval", "confirmation_required", "next_tool", "hint", "error", "pending_operations", "config_changed", "module_answer", "_untrusted", "user_password", "access_token", "next_args"} {
		f.replaceFile(t, change(t, b, `"name": "status"`, `"name": "`+field+`"`)).isolatedFailure(t, errField)
	}
	for _, root := range secretsent.Fields {
		if !reservedField(root.Name) {
			t.Errorf("unprotected secret root %q", root.Name)
		}
	}
	for _, bad := range [][]byte{append(bytes.Clone(b), '{'), append(bytes.Clone(b), []byte("{}")...), bytes.Repeat([]byte("["), 200)} {
		f.replaceFile(t, bad).isolatedFailure(t, errJSON)
	}
	for _, valid := range [][]byte{
		change(t, b, `"title": "Read a record",`, ""),
		change(t, b, "Состояние записи", strings.Repeat("я", maxNoteRunes)),
	} {
		f.replaceFile(t, valid).valid(t)
	}
}

func TestA03Endpoint(t *testing.T) {
	b := sample(t)
	f := newFixture(t, b)
	for _, to := range []string{
		"http://host.invalid/mcp", "//host.invalid/mcp", "https:///mcp", "https://user@host.invalid/mcp",
		"https://host.invalid/mcp#", "https://host.invalid/mcp?", "https://host.invalid/mcp?key=1",
		"https://host.invalid:/mcp", "https://host.invalid:0/mcp", "https://host.invalid:65536/mcp",
		"https://host.invalid/{id}", "https://host.invalid/../mcp", "https://host.invalid/%0a",
		"https://[64:ff9b::a9fe:a9fe]/mcp", "https://[2002:7f00:1::]/mcp", "https://[::7f00:1]/mcp",
		"https://0.1.2.3/mcp", "https://" + netip.AddrFrom4([4]byte{192, 0, 0, 192}).String() + "/mcp", "https://198.18.0.1/mcp",
		"https://240.0.0.1/mcp", "https://[fec0::1]/mcp", "https://192.0.2.1/mcp", "https://[2001:db8::1]/mcp",
		"https://localhost/mcp", "https://127.0.0.1/mcp", "https://127.1/mcp", "https://2130706433/mcp",
		"https://0x7f000001/mcp", "https://[::1]/mcp", "https://[::ffff:127.0.0.1]/mcp", "https://[fe80::1]/mcp",
		"https://[fc00::1]/mcp", "https://10.1.1.1/mcp", "https://192.168.1.2/mcp", "https://172.16.0.1/mcp",
		"https://169.254.169.254/mcp", "https://metadata.google.internal/mcp", "https://100.100.100.200/mcp",
	} {
		t.Run(to, func(t *testing.T) {
			f.replaceFile(t, change(t, b, "https://sample.invalid/mcp", to)).isolatedFailure(t, errEndpoint)
		})
	}
	for _, v := range []string{"https://example.invalid:8443/path/mcp", "https://8.8.8.8/mcp", "https://[2606:4700:4700::1111]/mcp"} {
		if !validEndpoint(v) {
			t.Errorf("rejected %s", v)
		}
	}
}

func TestA06Collisions(t *testing.T) {
	b := sample(t)
	good := rename(t, b, "widget")
	reg := tools.New(nil)
	if _, ok := reg.Lookup("sample_get"); ok || slices.Contains(reg.Groups(), "sample") {
		t.Fatal("sample namespace is taken")
	}
	for _, group := range []string{"vm", "nlb", "tg", "lb", "metrics", "configure", "cfg", "all", "help", "completion", "agent"} {
		f := newFixture(t, rename(t, b, group), good)
		f.isolatedFailure(t, errCollision)
	}
	// Same prefix with a different module identity. Neither wins.
	other := change(t, b, `"module": "sample"`, `"module": "second"`)
	f := newFixture(t, b, other, good)
	got, err := f.verify(f.sign(t, "first"))
	if err != nil || len(got.Modules) != 1 || got.Modules[0].Group != "widget" || len(got.Rejected) != 2 {
		t.Fatal("collision not isolated")
	}
	slices.Reverse(f.files)
	next, err := f.verify(f.sign(t, "first"))
	if err != nil || len(next.Modules) != 1 || next.Modules[0].Group != "widget" || len(next.Rejected) != 2 ||
		got.Rejected[0].Module != next.Rejected[0].Module || got.Rejected[0].FileIndex != 1 || next.Rejected[0].FileIndex != 3 ||
		got.Rejected[1] != next.Rejected[1] {
		t.Fatal("collision depends on order")
	}
	if _, ok := reg.Lookup("vm_get"); !ok {
		t.Fatal("lost built-in")
	}
	f = newFixture(t, b)
	f.files = append(f.files, b)
	if got, err := f.verify(f.sign(t, "first")); err != nil || len(got.Modules) != 0 || len(got.Rejected) != 2 {
		t.Fatal("duplicate file won")
	}
}

func TestA06CanonicalVerb(t *testing.T) {
	b := sample(t)
	f := newFixture(t, b)
	var m Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	op := m.Tools[0]
	op.Name = "sample_item_v2_get"
	op.CLI.Verb = "item-v2-get"
	op.UpstreamName = "read_item"
	m.Tools = append(m.Tools, op)
	f.replaceFile(t, encode(t, m)).valid(t)
	for _, verb := range []string{"item_v2_get", "item--v2-get", "item-V2-get", "-item-v2-get", "item-2-get", "item-v2-get-", "item v2 get", "help"} {
		m.Tools[1].CLI.Verb = verb
		m.Tools[1].Name = m.Prefix + strings.ReplaceAll(verb, "-", "_")
		f.replaceFile(t, encode(t, m)).isolatedFailure(t, errOperation)
	}
	m.Tools[1] = op
	m.Tools[1].UpstreamName = m.Tools[0].UpstreamName
	f.replaceFile(t, encode(t, m)).isolatedFailure(t, errCollision)
	m.Tools[1] = m.Tools[0]
	m.Tools[1].UpstreamName = op.UpstreamName
	f.replaceFile(t, encode(t, m)).isolatedFailure(t, errCollision)
}

func TestA03Cardinality(t *testing.T) {
	b := sample(t)
	f := newFixture(t, b)
	for _, n := range []int{0, maxLegacyTools, maxLegacyTools + 1} {
		var m Manifest
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatal(err)
		}
		op := m.Tools[0]
		m.Tools = []Operation{}
		for i := range n {
			op.CLI.Verb = fmt.Sprintf("get%d", i)
			op.Name = m.Prefix + op.CLI.Verb
			op.UpstreamName = op.Name
			m.Tools = append(m.Tools, op)
		}
		g := f.replaceFile(t, encode(t, m))
		if n == maxLegacyTools {
			g.valid(t)
		} else {
			g.isolatedFailure(t, errManifest)
		}
	}
}

func TestA03FieldLimits(t *testing.T) {
	b := sample(t)
	f := newFixture(t, b)
	var m Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	op := &m.Tools[0]
	field := op.Fields[0]
	op.Fields = []Field{}
	f.replaceFile(t, encode(t, m)).isolatedFailure(t, errField)
	for i := range maxFields {
		field.Name = fmt.Sprintf("attr%d", i)
		op.Fields = append(op.Fields, field)
	}
	f.replaceFile(t, encode(t, m)).valid(t)
	field.Name = "extra"
	op.Fields = append(op.Fields, field)
	f.replaceFile(t, encode(t, m)).isolatedFailure(t, errField)
	op.Fields = op.Fields[:1]
	for i := range maxEnum {
		op.Fields[0].Enum = append(op.Fields[0].Enum, fmt.Sprint(i))
	}
	f.replaceFile(t, encode(t, m)).valid(t)
	op.Fields[0].Enum = append(op.Fields[0].Enum, "extra")
	f.replaceFile(t, encode(t, m)).isolatedFailure(t, errField)
}

func TestOperationTextBudget(t *testing.T) {
	b := sample(t)
	f := newFixture(t, b)
	for _, lang := range []string{"en", "ru"} {
		t.Run(lang, func(t *testing.T) {
			var m Manifest
			if err := json.Unmarshal(b, &m); err != nil {
				t.Fatal(err)
			}
			op := &m.Tools[0]
			op.Title = "A&B" // JSON encodes the ampersand as six bytes.
			op.ID.EN, op.ID.RU = "ID", "ID"
			note := strings.Repeat("я", maxNoteRunes)
			op.Fields[0].Note = &Text{EN: note, RU: note}
			op.Fields[1].Note = &Text{EN: note, RU: note}
			size := len(`A\u0026BID name —  status — `) + 2*len(note)
			desc := &op.Description.EN
			if lang == "ru" {
				desc = &op.Description.RU
			}
			*desc = strings.Repeat("x", MaxOperationTextBytes-size)
			f.replaceFile(t, encode(t, m)).valid(t)
			*desc += "x"
			f.replaceFile(t, encode(t, m)).isolatedFailure(t, errOperation)
		})
	}
}
