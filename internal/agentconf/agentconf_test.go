// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package agentconf

import (
	"bytes"
	"encoding/json"
	stderrors "errors"
	"strings"
	"testing"
)

// The golden files of every client and case are in internal/cli
// (TestAgentSetup_Golden); these are the edge cases of the formats.

var evo = Entry{{"command", "evo"}, {"args", []string{"mcp", "--toolsets", "vm"}}}

// owned are the keys evo writes in an entry, in either of its forms: the
// rest of an entry already there is the user's.
var owned = []string{"type", "command", "args", "url", "headers"}

func TestJSON(t *testing.T) {
	for _, tc := range []struct {
		name, old, want string
		comments        bool
		state           State
	}{
		{name: "empty", old: "", state: Added,
			want: "{\n  \"mcpServers\": {\n    \"evo\": {\n      \"command\": \"evo\",\n      \"args\": [\n        \"mcp\",\n        \"--toolsets\",\n        \"vm\"\n      ]\n    }\n  }\n}\n"},
		{name: "empty root object", old: "{}\n", state: Added,
			want: "{\n  \"mcpServers\": {\n    \"evo\": {\n      \"command\": \"evo\",\n      \"args\": [\n        \"mcp\",\n        \"--toolsets\",\n        \"vm\"\n      ]\n    }\n  }\n}\n"},
		{name: "one line keeps one line", old: `{"theme":"dark","mcpServers":{}}`, state: Added,
			want: `{"theme":"dark","mcpServers":{"evo":{"command":"evo","args":["mcp","--toolsets","vm"]}}}`},
		{name: "tabs and CRLF", old: "{\r\n\t\"mcpServers\": {\r\n\t\t\"x\": {\"command\": \"x\"}\r\n\t}\r\n}\r\n", state: Added,
			want: "{\r\n\t\"mcpServers\": {\r\n\t\t\"x\": {\"command\": \"x\"},\r\n\t\t\"evo\": {\r\n\t\t\t\"command\": \"evo\",\r\n\t\t\t\"args\": [\r\n\t\t\t\t\"mcp\",\r\n\t\t\t\t\"--toolsets\",\r\n\t\t\t\t\"vm\"\r\n\t\t\t]\r\n\t\t}\r\n\t}\r\n}\r\n"},
		{name: "same entry, other order and layout", old: `{"mcpServers": {"evo": {"args": ["mcp", "--toolsets", "vm"], "command": "evo"}}}`, state: Same,
			want: `{"mcpServers": {"evo": {"args": ["mcp", "--toolsets", "vm"], "command": "evo"}}}`},
		{name: "the user's keys do not count", state: Same,
			old:  `{"mcpServers": {"evo": {"command": "evo", "env": {"A": "1"}, "args": ["mcp", "--toolsets", "vm"], "timeout": 60}}}`,
			want: `{"mcpServers": {"evo": {"command": "evo", "env": {"A": "1"}, "args": ["mcp", "--toolsets", "vm"], "timeout": 60}}}`},
		{name: "replaced: evo's keys first, the user's kept, evo's not in the entry gone", state: Replaced,
			old:  "{\n  \"mcpServers\": {\n    \"evo\": {\n      \"type\": \"http\",\n      \"env\": {\"A\": \"1\"},\n      \"url\": \"http://x/mcp\",\n      \"timeout\": 60\n    }\n  }\n}\n",
			want: "{\n  \"mcpServers\": {\n    \"evo\": {\n      \"command\": \"evo\",\n      \"args\": [\n        \"mcp\",\n        \"--toolsets\",\n        \"vm\"\n      ],\n      \"env\": {\n        \"A\": \"1\"\n      },\n      \"timeout\": 60\n    }\n  }\n}\n"},
		{name: "replaced in JSONC: the user's keys and comments kept", comments: true, state: Replaced,
			old:  "{\"servers\": {\"evo\": {\"command\": \"old\", /* mine */ \"disabled\": false,},},}",
			want: "{\"servers\": {\"evo\": {\"command\":\"evo\",\"args\":[\"mcp\",\"--toolsets\",\"vm\"], /* mine */ \"disabled\":false},},}"},
		{name: "replaced in pretty JSONC: line and block comments before user keys kept", comments: true, state: Replaced,
			old:  "{\n  \"servers\": {\n    \"evo\": {\n      \"command\": \"old\",\n      // keep disabled\n      /* mine */ \"disabled\": false\n    }\n  }\n}\n",
			want: "{\n  \"servers\": {\n    \"evo\": {\n      \"command\": \"evo\",\n      \"args\": [\n        \"mcp\",\n        \"--toolsets\",\n        \"vm\"\n      ],\n      // keep disabled\n      /* mine */ \"disabled\": false\n    }\n  }\n}\n"},
		{name: "replaced in pretty JSONC: multi-line block comment right after comma kept valid", comments: true, state: Replaced,
			old:  "{\n  \"servers\": {\n    \"evo\": {\n      \"command\": \"old\", /* first line\n      second line */\n      \"disabled\": false\n    }\n  }\n}\n",
			want: "{\n  \"servers\": {\n    \"evo\": {\n      \"command\": \"evo\",\n      \"args\": [\n        \"mcp\",\n        \"--toolsets\",\n        \"vm\"\n      ],\n      /* first line\n      second line */\n      \"disabled\": false\n    }\n  }\n}\n"},
		{name: "replaced in pretty JSONC: consecutive line comments right after comma kept valid", comments: true, state: Replaced,
			old:  "{\n  \"servers\": {\n    \"evo\": {\n      \"command\": \"old\", // first note\n      // second note\n      \"disabled\": false\n    }\n  }\n}\n",
			want: "{\n  \"servers\": {\n    \"evo\": {\n      \"command\": \"evo\",\n      \"args\": [\n        \"mcp\",\n        \"--toolsets\",\n        \"vm\"\n      ],\n      // first note\n      // second note\n      \"disabled\": false\n    }\n  }\n}\n"},
		{name: "replaced in pretty JSONC: comments inside kept user object value kept", comments: true, state: Replaced,
			old:  "{\n  \"servers\": {\n    \"evo\": {\n      \"command\": \"old\",\n      /* mine */ \"environment\": {\n        // inner line comment\n        \"FOO\": \"bar\" /* inner block comment */\n      }\n    }\n  }\n}\n",
			want: "{\n  \"servers\": {\n    \"evo\": {\n      \"command\": \"evo\",\n      \"args\": [\n        \"mcp\",\n        \"--toolsets\",\n        \"vm\"\n      ],\n      /* mine */ \"environment\": {\n        // inner line comment\n        \"FOO\": \"bar\" /* inner block comment */\n      }\n    }\n  }\n}\n"},
		{name: "replaced in pretty JSONC: inline comments before and after scalar value kept", comments: true, state: Replaced,
			old:  "{\n  \"servers\": {\n    \"evo\": {\n      \"command\": \"old\",\n      \"disabled\": /* до */ false /* после */,\n      \"timeout\": /* t1 */ 60 // t2\n    }\n  }\n}\n",
			want: "{\n  \"servers\": {\n    \"evo\": {\n      \"command\": \"evo\",\n      \"args\": [\n        \"mcp\",\n        \"--toolsets\",\n        \"vm\"\n      ],\n      \"disabled\": /* до */ false /* после */,\n      \"timeout\": /* t1 */ 60 // t2\n    }\n  }\n}\n"},
		{name: "replaced in pretty JSONC: trailing line comment before next user key embeds comma", comments: true, state: Replaced,
			old:  "{\n  \"servers\": {\n    \"evo\": {\n      \"command\": \"old\",\n      \"disabled\": /* до */ false // после\n      , \"timeout\": 60 /* конец */\n    }\n  }\n}\n",
			want: "{\n  \"servers\": {\n    \"evo\": {\n      \"command\": \"evo\",\n      \"args\": [\n        \"mcp\",\n        \"--toolsets\",\n        \"vm\"\n      ],\n      \"disabled\": /* до */ false, // после\n      \"timeout\": 60 /* конец */\n    }\n  }\n}\n"},
		{name: "replaced in pretty JSONC: comment between key and colon kept", comments: true, state: Replaced,
			old:  "{\n  \"servers\": {\n    \"evo\": {\n      \"command\": \"old\",\n      \"disabled\" /* keep-disabled */ : false\n    }\n  }\n}\n",
			want: "{\n  \"servers\": {\n    \"evo\": {\n      \"command\": \"evo\",\n      \"args\": [\n        \"mcp\",\n        \"--toolsets\",\n        \"vm\"\n      ],\n      \"disabled\" /* keep-disabled */ : false\n    }\n  }\n}\n"},
		{name: "replaced in pretty JSONC: trailing line comment after comma on last user key kept", comments: true, state: Replaced,
			old:  "{\n  \"servers\": {\n    \"evo\": {\n      \"command\": \"old\",\n      \"disabled\": false, // keep-disabled\n    }\n  }\n}\n",
			want: "{\n  \"servers\": {\n    \"evo\": {\n      \"command\": \"evo\",\n      \"args\": [\n        \"mcp\",\n        \"--toolsets\",\n        \"vm\"\n      ],\n      \"disabled\": false, // keep-disabled\n    }\n  }\n}\n"},
		{name: "replaced in pretty JSONC: multiple consecutive trailing comment lines before closing brace kept", comments: true, state: Replaced,
			old:  "{\n  \"servers\": {\n    \"evo\": {\n      \"command\": \"old\",\n      \"disabled\": false, // keep-disabled-1\n      // keep-disabled-2\n      // keep-disabled-3\n    }\n  }\n}\n",
			want: "{\n  \"servers\": {\n    \"evo\": {\n      \"command\": \"evo\",\n      \"args\": [\n        \"mcp\",\n        \"--toolsets\",\n        \"vm\"\n      ],\n      \"disabled\": false, // keep-disabled-1\n      // keep-disabled-2\n      // keep-disabled-3\n    }\n  }\n}\n"},
		{name: "replaced in pretty JSONC: consecutive trailing comment lines without comma on last user key kept", comments: true, state: Replaced,
			old:  "{\n  \"servers\": {\n    \"evo\": {\n      \"command\": \"old\",\n      \"disabled\": false // keep-disabled-1\n      // keep-disabled-2\n    }\n  }\n}\n",
			want: "{\n  \"servers\": {\n    \"evo\": {\n      \"command\": \"evo\",\n      \"args\": [\n        \"mcp\",\n        \"--toolsets\",\n        \"vm\"\n      ],\n      \"disabled\": false // keep-disabled-1\n      // keep-disabled-2\n    }\n  }\n}\n"},
		{name: "replaced in pretty JSONC: standalone trailing comment lines after last owned key kept", comments: true, state: Replaced,
			old:  "{\n  \"servers\": {\n    \"evo\": {\n      \"disabled\": false,\n      \"command\": \"old\"\n      // tail-after-cmd-1\n      // tail-after-cmd-2\n    }\n  }\n}\n",
			want: "{\n  \"servers\": {\n    \"evo\": {\n      \"command\": \"evo\",\n      \"args\": [\n        \"mcp\",\n        \"--toolsets\",\n        \"vm\"\n      ],\n      \"disabled\": false\n      // tail-after-cmd-1\n      // tail-after-cmd-2\n    }\n  }\n}\n"},
		{name: "replaced in pretty JSONC: standalone trailing comment lines after last owned key with comma and no user keys kept", comments: true, state: Replaced,
			old:  "{\n  \"servers\": {\n    \"evo\": {\n      \"command\": \"old\",\n      // tail-only-1\n      // tail-only-2\n    }\n  }\n}\n",
			want: "{\n  \"servers\": {\n    \"evo\": {\n      \"command\": \"evo\",\n      \"args\": [\n        \"mcp\",\n        \"--toolsets\",\n        \"vm\"\n      ]\n      // tail-only-1\n      // tail-only-2\n    }\n  }\n}\n"},
		{name: "replaced in compact JSONC: trailing comment after last owned key kept", comments: true, state: Replaced,
			old:  "{\"servers\": {\"evo\": {\"disabled\": false, \"command\": \"old\" /* compact-tail */}}}",
			want: "{\"servers\": {\"evo\": {\"command\":\"evo\",\"args\":[\"mcp\",\"--toolsets\",\"vm\"],\"disabled\":false /* compact-tail */}}}"},
		{name: "replaced in pretty JSONC: key-colon and post-comma comments across multiple user keys kept", comments: true, state: Replaced,
			old:  "{\n  \"servers\": {\n    \"evo\": {\n      \"disabled\" /* keep-disabled */ : false, // keep-disabled-line\n      \"command\": \"old\",\n      \"timeout\": 60, /* keep-timeout */\n    }\n  }\n}\n",
			want: "{\n  \"servers\": {\n    \"evo\": {\n      \"command\": \"evo\",\n      \"args\": [\n        \"mcp\",\n        \"--toolsets\",\n        \"vm\"\n      ],\n      \"disabled\" /* keep-disabled */ : false, // keep-disabled-line\n      \"timeout\": 60, /* keep-timeout */\n    }\n  }\n}\n"},
		{name: "replaced in compact JSONC: inline comments before and after value kept", comments: true, state: Replaced,
			old:  "{\"servers\": {\"evo\": {\"command\": \"old\", \"disabled\": /* до */ false /* после */,},},}",
			want: "{\"servers\": {\"evo\": {\"command\":\"evo\",\"args\":[\"mcp\",\"--toolsets\",\"vm\"],\"disabled\": /* до */ false /* после */},},}"},
		{name: "replaced in compact JSONC: comment between key and colon and after comma kept", comments: true, state: Replaced,
			old:  "{\"servers\": {\"evo\": {\"command\": \"old\", \"disabled\" /* keep-disabled */ : false, /* keep-after-comma */},},}",
			want: "{\"servers\": {\"evo\": {\"command\":\"evo\",\"args\":[\"mcp\",\"--toolsets\",\"vm\"],\"disabled\" /* keep-disabled */ : false, /* keep-after-comma */},},}"},
		{name: "JSONC with CRLF: a line comment keeps its line ending", comments: true, state: Added,
			old:  "{\r\n  \"servers\": {\r\n    \"x\": {\"command\": \"x\"} // mine\r\n  }\r\n}\r\n",
			want: "{\r\n  \"servers\": {\r\n    \"x\": {\"command\": \"x\"},\r\n    \"evo\": {\r\n      \"command\": \"evo\",\r\n      \"args\": [\r\n        \"mcp\",\r\n        \"--toolsets\",\r\n        \"vm\"\r\n      ]\r\n    } // mine\r\n  }\r\n}\r\n"},
		{name: "JSONC comments and trailing commas kept", comments: true, state: Added,
			old:  "{\n  // servers\n  \"servers\": {\n    \"x\": {\"command\": \"x\"}, /* last */\n  },\n}\n",
			want: "{\n  // servers\n  \"servers\": {\n    \"x\": {\"command\": \"x\"},\n    \"evo\": {\n      \"command\": \"evo\",\n      \"args\": [\n        \"mcp\",\n        \"--toolsets\",\n        \"vm\"\n      ]\n    }, /* last */\n  },\n}\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			servers := "mcpServers"
			if tc.comments {
				servers = "servers"
			}
			r, err := JSON([]byte(tc.old), servers, "evo", evo, owned, tc.comments)
			if err != nil {
				t.Fatal(err)
			}
			if r.State != tc.state || string(r.Data) != tc.want {
				t.Errorf("state %d, got:\n%s\nwant:\n%s", r.State, r.Data, tc.want)
			}
			if tc.comments && tc.state == Replaced {
				again, err := JSON(r.Data, servers, "evo", evo, owned, true)
				if err != nil || again.State != Same || string(again.Data) != tc.want {
					t.Errorf("repeat after JSONC replace: state %d, err %v, got:\n%s", again.State, err, again.Data)
				}
				next := Entry{{"command", "evo"}, {"args", []string{"mcp", "--toolsets", "k8s"}}}
				second, err := JSON(r.Data, servers, "evo", next, owned, true)
				if err != nil || second.State != Replaced {
					t.Fatalf("second JSONC replace failed: state %d, err %v, got:\n%s", second.State, err, second.Data)
				}
				for _, marker := range []string{"/* mine */", "/* first line", "second line */", "// first note", "// second note", "// inner line comment", "/* inner block comment */", "/* до */ false /* после */", "/* t1 */ 60 // t2", "// после", "/* конец */", "/* keep-disabled */", "// keep-disabled", "// keep-disabled-1", "// keep-disabled-2", "// keep-disabled-3", "// keep-disabled-line", "/* keep-timeout */", "/* keep-after-comma */", "// tail-after-cmd-1", "// tail-after-cmd-2", "// tail-only-1", "// tail-only-2", "/* compact-tail */"} {
					if strings.Contains(tc.old, marker) && !strings.Contains(string(second.Data), marker) {
						t.Errorf("second JSONC replace lost %q:\n%s", marker, second.Data)
					}
				}
			}
		})
	}

	opencodeEvo := Entry{{"type", "local"}, {"command", []string{"evo", "mcp", "--toolsets", "vm"}}}
	opencodeOwned := []string{"type", "command", "url", "oauth", "headers"}
	for _, tc := range []struct {
		name, old, want string
		state           State
	}{
		{name: "nested empty", old: "", state: Added,
			want: "{\n  \"mcp\": {\n    \"servers\": {\n      \"evo\": {\n        \"type\": \"local\",\n        \"command\": [\n          \"evo\",\n          \"mcp\",\n          \"--toolsets\",\n          \"vm\"\n        ]\n      }\n    }\n  }\n}\n"},
		{name: "nested adds mcp.servers when mcp absent", old: "{\n  \"model\": \"x\"\n}\n", state: Added,
			want: "{\n  \"model\": \"x\",\n  \"mcp\": {\n    \"servers\": {\n      \"evo\": {\n        \"type\": \"local\",\n        \"command\": [\n          \"evo\",\n          \"mcp\",\n          \"--toolsets\",\n          \"vm\"\n        ]\n      }\n    }\n  }\n}\n"},
		{name: "nested adds servers when mcp exists without servers", old: "{\n  \"mcp\": {\n    \"timeout\": {\n      \"startup\": 30000\n    }\n  }\n}\n", state: Added,
			want: "{\n  \"mcp\": {\n    \"timeout\": {\n      \"startup\": 30000\n    },\n    \"servers\": {\n      \"evo\": {\n        \"type\": \"local\",\n        \"command\": [\n          \"evo\",\n          \"mcp\",\n          \"--toolsets\",\n          \"vm\"\n        ]\n      }\n    }\n  }\n}\n"},
		{name: "nested same with user keys", old: `{"mcp": {"servers": {"evo": {"type": "local", "command": ["evo", "mcp", "--toolsets", "vm"], "disabled": false}}}}`, state: Same,
			want: `{"mcp": {"servers": {"evo": {"type": "local", "command": ["evo", "mcp", "--toolsets", "vm"], "disabled": false}}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := JSON([]byte(tc.old), "mcp.servers", "evo", opencodeEvo, opencodeOwned, true)
			if err != nil {
				t.Fatal(err)
			}
			if r.State != tc.state || string(r.Data) != tc.want {
				t.Errorf("state %d, got:\n%s\nwant:\n%s", r.State, r.Data, tc.want)
			}
		})
	}
}

func TestJSON_Refuses(t *testing.T) {
	for _, tc := range []struct {
		name, old, want string
		comments        bool
		line            int
	}{
		{name: "syntax", old: "{\n  \"a\": 1,\n  \"b\" 2\n}\n", want: "invalid JSON", line: 3},
		{name: "comment in strict JSON", old: "{\n  // c\n  \"a\": 1\n}\n", want: "invalid JSON", line: 2},
		{name: "not an object", old: "[1]\n", want: "not a JSON object", line: 1},
		{name: "servers not an object", old: "{\"mcpServers\": [1]}", want: `"mcpServers" is not an object`, line: 1},
		{name: "duplicate entry", old: "{\"mcpServers\": {\n\"evo\": {},\n\"evo\": {}}}", want: `key "evo" appears twice`, line: 3},
		{name: "duplicate key of the entry", old: "{\"mcpServers\": {\"evo\": {\n\"env\": {},\n\"env\": {}}}}", want: `key "env" appears twice`, line: 3},
		{name: "duplicate nested key in environment", old: "{\"mcpServers\": {\"evo\": {\"command\": \"evo\", \"environment\": {\n\"LOG_LEVEL\": \"info\",\n\"LOG_LEVEL\": \"debug\"\n}}}}", want: `key "LOG_LEVEL" appears twice`, line: 3},
		{name: "duplicate nested key inside array object", old: "{\"mcpServers\": {\"evo\": {\"command\": \"evo\", \"extra\": [{\n\"k\": 1,\n\"k\": 2\n}]}}}", want: `key "k" appears twice`, line: 3},
		{name: "duplicate nested key when entry is array", old: "{\"mcpServers\": {\"evo\": [{\n\"a\": 1,\n\"a\": 2\n}]}}", want: `key "a" appears twice`, line: 3},
		{name: "unterminated comment", old: "{ /* x", comments: true, want: "unterminated /* comment", line: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := JSON([]byte(tc.old), "mcpServers", "evo", evo, owned, tc.comments)
			var fe *FileError
			if !stderrors.As(err, &fe) || !strings.Contains(fe.Msg, tc.want) || fe.Line != tc.line {
				t.Errorf("got %v (%+v), want %q at line %d", err, fe, tc.want, tc.line)
			}
		})
	}
	for _, tc := range []struct {
		name, old, want string
		line            int
	}{
		{name: "nested parent not an object", old: "{\n  \"mcp\": true\n}\n", want: `"mcp" is not an object`, line: 2},
		{name: "nested child not an object", old: "{\n  \"mcp\": {\n    \"servers\": []\n  }\n}\n", want: `"servers" is not an object`, line: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := JSON([]byte(tc.old), "mcp.servers", "evo", evo, owned, true)
			var fe *FileError
			if !stderrors.As(err, &fe) || !strings.Contains(fe.Msg, tc.want) || fe.Line != tc.line {
				t.Errorf("got %v (%+v), want %q at line %d", err, fe, tc.want, tc.line)
			}
		})
	}
}

func TestJSONPaired(t *testing.T) {
	opencodeEvo := Entry{{"type", "local"}, {"command", []string{"evo", "mcp", "--toolsets", "vm"}}}
	opencodeOwned := []string{"type", "command", "url", "oauth", "headers"}

	t.Run("preserves user keys from base on override", func(t *testing.T) {
		target := []byte("{}\n")
		base := []byte("{\n  \"mcp\": {\n    \"servers\": {\n      \"evo\": {\n        \"type\": \"local\",\n        \"command\": [\"manual\"],\n        \"disabled\": true,\n        \"environment\": {\n          \"LOG_LEVEL\": \"debug\"\n        },\n        \"url\": \"http://drop\"\n      }\n    }\n  }\n}\n")
		pr, fromBase, err := JSONPaired(target, base, true, "mcp.servers", "evo", opencodeEvo, opencodeOwned, true)
		if err != nil || fromBase || !pr.BaseConflict || pr.BaseSame || !pr.BaseCopiedKeys || !pr.BaseCopiedEnv {
			t.Fatalf("got err=%v fromBase=%v conflict=%v same=%v copied=%v copiedEnv=%v", err, fromBase, pr.BaseConflict, pr.BaseSame, pr.BaseCopiedKeys, pr.BaseCopiedEnv)
		}
		if strings.Contains(string(pr.PlainData), "LOG_LEVEL") || strings.Contains(string(pr.PlainData), "disabled") {
			t.Fatalf("PlainData leaked base user fields:\n%s", pr.PlainData)
		}
		var doc struct {
			MCP struct {
				Servers map[string]map[string]any `json:"servers"`
			} `json:"mcp"`
		}
		if err := json.Unmarshal(pr.Data, &doc); err != nil {
			t.Fatalf("invalid merged JSON: %v\n%s", err, pr.Data)
		}
		got := doc.MCP.Servers["evo"]
		if got["disabled"] != true {
			t.Errorf("disabled = %v, want true:\n%s", got["disabled"], pr.Data)
		}
		env, _ := got["environment"].(map[string]any)
		if env["LOG_LEVEL"] != "debug" {
			t.Errorf("environment = %v, want LOG_LEVEL=debug:\n%s", got["environment"], pr.Data)
		}
		if _, hasURL := got["url"]; hasURL {
			t.Errorf("owned key url not stripped:\n%s", pr.Data)
		}
	})

	t.Run("exact base entry reports BaseSame", func(t *testing.T) {
		target := []byte("{}\n")
		base := []byte("{\n  \"mcp\": {\n    \"servers\": {\n      \"evo\": {\n        \"type\": \"local\",\n        \"command\": [\"evo\", \"mcp\", \"--toolsets\", \"vm\"]\n      }\n    }\n  }\n}\n")
		pr, fromBase, err := JSONPaired(target, base, true, "mcp.servers", "evo", opencodeEvo, opencodeOwned, true)
		if err != nil || fromBase || !pr.BaseSame || pr.BaseConflict || pr.State != Same || !bytes.Equal(pr.Data, base) {
			t.Fatalf("got err=%v fromBase=%v same=%v conflict=%v state=%d", err, fromBase, pr.BaseSame, pr.BaseConflict, pr.State)
		}
	})

	t.Run("matching evo keys with disabled user key reports BaseConflict", func(t *testing.T) {
		target := []byte("{}\n")
		base := []byte("{\n  \"mcp\": {\n    \"servers\": {\n      \"evo\": {\n        \"type\": \"local\",\n        \"command\": [\"evo\", \"mcp\", \"--toolsets\", \"vm\"],\n        \"disabled\": true\n      }\n    }\n  }\n}\n")
		pr, fromBase, err := JSONPaired(target, base, true, "mcp.servers", "evo", opencodeEvo, opencodeOwned, true)
		if err != nil || fromBase || pr.BaseSame || !pr.BaseConflict || !pr.BaseCopiedKeys || pr.BaseCopiedEnv {
			t.Fatalf("got err=%v fromBase=%v same=%v conflict=%v copied=%v copiedEnv=%v", err, fromBase, pr.BaseSame, pr.BaseConflict, pr.BaseCopiedKeys, pr.BaseCopiedEnv)
		}
	})

	t.Run("duplicate key in base evo entry refused", func(t *testing.T) {
		target := []byte("{}\n")
		base := []byte("{\n  \"mcp\": {\n    \"servers\": {\n      \"evo\": {\n        \"type\": \"local\",\n        \"command\": [\"a\"],\n        \"command\": [\"b\"]\n      }\n    }\n  }\n}\n")
		_, fromBase, err := JSONPaired(target, base, true, "mcp.servers", "evo", opencodeEvo, opencodeOwned, true)
		var fe *FileError
		if !fromBase || !stderrors.As(err, &fe) || !strings.Contains(fe.Msg, `key "command" appears twice`) {
			t.Fatalf("got fromBase=%v err=%v (%+v), want FileError from base", fromBase, err, fe)
		}
	})

	t.Run("duplicate nested key in base environment refused", func(t *testing.T) {
		target := []byte("{}\n")
		base := []byte("{\n  \"mcp\": {\n    \"servers\": {\n      \"evo\": {\n        \"type\": \"local\",\n        \"command\": [\"manual\"],\n        \"environment\": {\n          \"LOG_LEVEL\": \"info\",\n          \"LOG_LEVEL\": \"debug\"\n        }\n      }\n    }\n  }\n}\n")
		_, fromBase, err := JSONPaired(target, base, true, "mcp.servers", "evo", opencodeEvo, opencodeOwned, true)
		var fe *FileError
		if !fromBase || !stderrors.As(err, &fe) || !strings.Contains(fe.Msg, `key "LOG_LEVEL" appears twice`) {
			t.Fatalf("got fromBase=%v err=%v (%+v), want FileError from base", fromBase, err, fe)
		}
	})

	t.Run("duplicate nested key when base evo entry is array refused", func(t *testing.T) {
		target := []byte("{}\n")
		base := []byte("{\n  \"mcp\": {\n    \"servers\": {\n      \"evo\": [\n        {\n          \"a\": 1,\n          \"a\": 2\n        }\n      ]\n    }\n  }\n}\n")
		_, fromBase, err := JSONPaired(target, base, true, "mcp.servers", "evo", opencodeEvo, opencodeOwned, true)
		var fe *FileError
		if !fromBase || !stderrors.As(err, &fe) || !strings.Contains(fe.Msg, `key "a" appears twice`) {
			t.Fatalf("got fromBase=%v err=%v (%+v), want FileError from base", fromBase, err, fe)
		}
	})

	t.Run("duplicate nested key when target evo entry is array refused", func(t *testing.T) {
		target := []byte("{\n  \"mcp\": {\n    \"servers\": {\n      \"evo\": [\n        {\n          \"a\": 1,\n          \"a\": 2\n        }\n      ]\n    }\n  }\n}\n")
		base := []byte("{}\n")
		_, fromBase, err := JSONPaired(target, base, true, "mcp.servers", "evo", opencodeEvo, opencodeOwned, true)
		var fe *FileError
		if fromBase || !stderrors.As(err, &fe) || !strings.Contains(fe.Msg, `key "a" appears twice`) {
			t.Fatalf("got fromBase=%v err=%v (%+v), want FileError from target", fromBase, err, fe)
		}
	})
}

func TestRedactJSONSecrets(t *testing.T) {
	in := []byte("{\n  \"mcp\": {\n    \"servers\": {\n      \"other\": {\n        \"type\": \"local\",\n        \"command\": [\"other\"],\n        \"env\": {\n          \"OTHER_ENV_SECRET\": \"canary-other-env\"\n        },\n        \"environment\": {\n          \"OTHER_SECRET\": \"canary-other-environment\"\n        }\n      },\n      \"evo\": {\n        \"type\": \"local\",\n        \"command\": [\"evo\", \"mcp\"],\n        \"disabled\": true,\n        \"environment\": {\n          \"APP_TOKEN\": \"canary-secret-123\",\n          \"NESTED\": {\"k\": \"canary-nested\"}\n        }\n      }\n    }\n  }\n}\n")
	got := string(RedactJSONSecrets(in, "mcp.servers", "evo", true))
	for _, secret := range []string{"canary-secret-123", "canary-nested", "canary-other-env", "canary-other-environment"} {
		if strings.Contains(got, secret) {
			t.Fatalf("secret %q leaked after redaction:\n%s", secret, got)
		}
	}
	for _, want := range []string{
		`"disabled": true`,
		`"APP_TOKEN": "[redacted]"`,
		`"NESTED": "[redacted]"`,
		`"OTHER_ENV_SECRET": "[redacted]"`,
		`"OTHER_SECRET": "[redacted]"`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("redacted output missing %q:\n%s", want, got)
		}
	}
	if _, err := JSON([]byte(got), "mcp.servers", "evo", Entry{{"type", "local"}, {"command", []string{"evo", "mcp"}}}, []string{"type", "command"}, true); err != nil {
		t.Fatalf("redacted JSON is invalid: %v\n%s", err, got)
	}

	// Neighboring server secrets are also redacted when the evo entry is absent
	// (e.g. first-time add diff context).
	noEvo := []byte("{\n  \"mcp\": {\n    \"servers\": {\n      \"other\": {\n        \"type\": \"local\",\n        \"command\": [\"other\"],\n        \"env\": {\n          \"SECRET\": \"canary-no-evo\"\n        }\n      }\n    }\n  }\n}\n")
	gotNoEvo := string(RedactJSONSecrets(noEvo, "mcp.servers", "evo", true))
	if strings.Contains(gotNoEvo, "canary-no-evo") || !strings.Contains(gotNoEvo, `"SECRET": "[redacted]"`) {
		t.Fatalf("neighboring server secret not redacted without evo entry:\n%s", gotNoEvo)
	}
}

var codexTable = []string{"mcp_servers", "evo"}

func TestTOML(t *testing.T) {
	block := "[mcp_servers.evo]\ncommand = \"evo\"\nargs = [\"mcp\", \"--toolsets\", \"vm\"]\n"
	for _, tc := range []struct {
		name, old, want string
		state           State
	}{
		{name: "empty", old: "\n", want: block, state: Added},
		{name: "no trailing newline", old: `model = "x"`, want: "model = \"x\"\n\n" + block, state: Added},
		{name: "after the last server, before other tables",
			old:   "model = \"x\"\n\n[mcp_servers.a]\ncommand = \"a\" # note\n\n# profiles\n[profiles.p]\nmodel = \"y\"\n",
			want:  "model = \"x\"\n\n[mcp_servers.a]\ncommand = \"a\" # note\n\n" + block + "\n# profiles\n[profiles.p]\nmodel = \"y\"\n",
			state: Added},
		{name: "same, other quoting and layout",
			old:   "[mcp_servers.evo]\nargs = [\n  'mcp', # flags\n  \"--toolsets\", \"vm\",\n]\n\"command\" = '''evo'''\n",
			want:  "[mcp_servers.evo]\nargs = [\n  'mcp', # flags\n  \"--toolsets\", \"vm\",\n]\n\"command\" = '''evo'''\n",
			state: Same},
		{name: "replaced: evo's keys first, the user's keys and sub-table kept, comments around kept",
			old:   "# top\n[mcp_servers.evo]\ncommand = \"old\" # mine\nstartup_timeout_sec = 30\nurl = \"http://x\"\n\n[mcp_servers.evo.env]\nA = \"1\"\n\n# tail\n[other]\nk = 1979-05-27 07:32:00Z\n",
			want:  "# top\n" + block + "startup_timeout_sec = 30\n\n[mcp_servers.evo.env]\nA = \"1\"\n\n# tail\n[other]\nk = 1979-05-27 07:32:00Z\n",
			state: Replaced},
		{name: "replaced: a sub-table of evo's key goes",
			old:   "[mcp_servers.evo]\nurl = \"http://x\"\n\n[mcp_servers.evo.headers]\nAuthorization = \"Bearer x\"\n",
			want:  block,
			state: Replaced},
		{name: "replaced: the sub-table before the table stays",
			old:   "[mcp_servers.evo.env]\nA = \"1\"\n\n[mcp_servers.evo]\ncommand = \"old\"\n",
			want:  "[mcp_servers.evo.env]\nA = \"1\"\n\n" + block,
			state: Replaced},
		{name: "only a sub-table: the table goes before it",
			old:   "x = 1\n[mcp_servers.evo.env]\nA = \"1\"\n",
			want:  "x = 1\n" + block + "[mcp_servers.evo.env]\nA = \"1\"\n",
			state: Added},
		{name: "only sub-tables of evo's keys: they go, the table comes",
			old:   "x = 1\n\n[mcp_servers.evo.headers]\nAuthorization = \"x\"\n",
			want:  "x = 1\n" + block,
			state: Replaced},
		{name: "the user's keys and sub-tables do not count",
			old:   "[mcp_servers.evo]\ncommand = \"evo\"\nstartup_timeout_sec = 30\nargs = [\"mcp\", \"--toolsets\", \"vm\"]\n[mcp_servers.evo.env]\nA = \"1\"\n",
			want:  "[mcp_servers.evo]\ncommand = \"evo\"\nstartup_timeout_sec = 30\nargs = [\"mcp\", \"--toolsets\", \"vm\"]\n[mcp_servers.evo.env]\nA = \"1\"\n",
			state: Same},
		{name: "multi-line strings that look like headers",
			old:   "s = \"\"\"\n[mcp_servers.evo]\n\"\"\"\nt = '''\n[x]'''\n",
			want:  "s = \"\"\"\n[mcp_servers.evo]\n\"\"\"\nt = '''\n[x]'''\n\n" + block,
			state: Added},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := TOML([]byte(tc.old), codexTable, evo, owned)
			if err != nil {
				t.Fatal(err)
			}
			if r.State != tc.state || string(r.Data) != tc.want {
				t.Errorf("state %d, got:\n%s\nwant:\n%s", r.State, r.Data, tc.want)
			}
		})
	}
}

func TestTOML_Refuses(t *testing.T) {
	for _, tc := range []struct {
		name, old, want string
		line            int
	}{
		{name: "unterminated string", old: "a = 1\nb = \"x\n", want: "line break in a string", line: 2},
		{name: "unterminated multi-line string", old: "a = '''x\n\n", want: "unterminated string", line: 1},
		{name: "bad header", old: "[a\n", want: `expected "]"`, line: 1},
		{name: "garbage after value", old: "a = 1 2\n", want: "expected the end of the line", line: 1},
		{name: "invalid escape", old: "a = \"\\q\"\n", want: "invalid escape", line: 1},
		{name: "dotted keys", old: "[mcp_servers]\nevo.command = \"evo\"\n", want: "dotted key or an inline table", line: 2},
		{name: "inline table", old: "[mcp_servers]\nevo = { command = \"evo\" }\n", want: "dotted key or an inline table", line: 2},
		{name: "servers as a value", old: "mcp_servers = {}\n", want: "is set as a value", line: 1},
		{name: "array of tables", old: "[[mcp_servers]]\nx = 1\n", want: "array of tables", line: 1},
		{name: "twice", old: "[mcp_servers.evo]\n[mcp_servers.evo]\n", want: "appears twice", line: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := TOML([]byte(tc.old), codexTable, evo, owned)
			var fe *FileError
			if !stderrors.As(err, &fe) || !strings.Contains(fe.Msg, tc.want) || fe.Line != tc.line {
				t.Errorf("got %v (%+v), want %q at line %d", err, fe, tc.want, tc.line)
			}
		})
	}
}

func TestSection(t *testing.T) {
	body := "rule 1\n"
	sec := sectionBegin + "\nrule 1\n" + sectionEnd + "\n"
	for _, tc := range []struct {
		name, old, want string
		state           State
	}{
		{name: "new file", old: "", want: sec, state: Added},
		{name: "appended after a blank line", old: "# Mine\n", want: "# Mine\n\n" + sec, state: Added},
		{name: "no final newline", old: "# Mine", want: "# Mine\n\n" + sec, state: Added},
		{name: "same", old: "a\n" + sec + "b\n", want: "a\n" + sec + "b\n", state: Same},
		{name: "replaced, text around kept", old: "a\n" + SectionBeginPrefix + " old -->\nrule 0\n" + sectionEnd + "\nb\n", want: "a\n" + sec + "b\n", state: Replaced},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := Section([]byte(tc.old), body)
			if err != nil {
				t.Fatal(err)
			}
			if r.State != tc.state || string(r.Data) != tc.want {
				t.Errorf("state %d, got:\n%q\nwant:\n%q", r.State, r.Data, tc.want)
			}
		})
	}
	for _, old := range []string{"a\n" + sectionEnd + "\n", sectionBegin + "\n", sec + sec, sectionEnd + "\n" + sectionBegin + "\n"} {
		var fe *FileError
		if _, err := Section([]byte(old), body); !stderrors.As(err, &fe) || fe.Line == 0 {
			t.Errorf("%q: got %v, want a FileError with a line", old, err)
		}
	}
}

func TestWhole(t *testing.T) {
	if r := Whole(nil, []byte("x\n")); r.State != Added {
		t.Errorf("absent: %d", r.State)
	}
	if r := Whole([]byte("x\r\n"), []byte("x\n")); r.State != Same || string(r.Data) != "x\r\n" {
		t.Errorf("same: %d %q", r.State, r.Data)
	}
	if r := Whole([]byte("y\n"), []byte("x\n")); r.State != Replaced || string(r.Data) != "x\n" {
		t.Errorf("other: %d %q", r.State, r.Data)
	}
}

func TestDiff(t *testing.T) {
	old := "1\n2\n3\n4\n5\n6\n7\n8\n"
	got := strings.Join(Diff("f", []byte(old), []byte("1\n2\n3\n4\nX\n6\n7\n8\n")), "\n")
	want := "--- f\n+++ f\n@@ -2,7 +2,7 @@\n 2\n 3\n 4\n-5\n+X\n 6\n 7\n 8"
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	got = strings.Join(Diff("f", nil, []byte("a\n")), "\n")
	if want := "--- /dev/null\n+++ f\n@@ -0,0 +1,1 @@\n+a"; got != want {
		t.Errorf("new file: got:\n%s\nwant:\n%s", got, want)
	}
	if d := Diff("f", []byte(old), []byte(old)); d != nil {
		t.Errorf("equal: %q", d)
	}
}
