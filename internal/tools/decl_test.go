// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Every declaration is of a tool the registry has: a declaration left
// after its tool was renamed or removed would say nothing of any tool,
// and the rule it carries would be lost without a failing test.
func TestDecl_NamesATool(t *testing.T) {
	r := New(nil)
	for name := range decls {
		if _, ok := r.Lookup(name); !ok {
			t.Errorf("decls names %q, which is not a tool", name)
		}
	}
}

// Keep the exceptions local to the tools that had them before the move to
// Decl. A create with its own list needs no second source for the same read.
func TestDecls_IntentPolicies(t *testing.T) {
	r := New(nil)
	for _, tool := range r.Tools() {
		name, d := tool.Name, tool.Decl
		if d.IntentZoneFromRegion != (name == "deploy") {
			t.Errorf("%s: unexpected IntentZoneFromRegion=%v", name, d.IntentZoneFromRegion)
		}
		if (d.PendingOutcome != nil) != (name == "ca_delete") {
			t.Errorf("%s: unexpected PendingOutcome declaration", name)
		}
		if (d.ResolveIntentName != nil) != (name == "subnet_delete") {
			t.Errorf("%s: unexpected ResolveIntentName declaration", name)
		}
		if d.IsolateNestedRecords != (name == "destroy") {
			t.Errorf("%s: unexpected IsolateNestedRecords=%v", name, d.IsolateNestedRecords)
		}
		if list := d.IntentListTool; list != "" {
			if _, ok := r.Lookup(list); !ok {
				t.Errorf("%s: IntentListTool %q is not registered", name, list)
			}
			if d.Created.list != "" {
				t.Errorf("%s: both IntentListTool and Created.list declared", name)
			}
		}
	}
}

// The command and the Russian description of a tool are read from its
// declaration (Decl.CLI, Decl.RU): the maps that hold their texts are
// read only by declareTexts, so a reader cannot see a text the
// declaration does not carry (PR 6 of the series Tool.Decl).
func TestDecl_TextsReadFromTheDeclaration(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	direct := regexp.MustCompile(`\b(cliSpecs|toolsRU)\[`)
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(b), "\n") {
			if direct.MatchString(line) {
				t.Errorf("%s:%d reads %s: read Decl.CLI or Decl.RU (commandOf)", f, i+1, direct.FindString(line))
			}
		}
	}
	for _, tl := range New(nil).Tools() {
		if tl.CLI.Verb != cliSpecs[tl.Name].Verb || tl.ShortRU != toolsRU[tl.Name].Short {
			t.Errorf("%s: the tool's command or description is not its declaration's", tl.Name)
		}
	}
}

func TestEffect_EveryDeleteIsDestructive(t *testing.T) {
	for _, tool := range New(nil).Tools() {
		if tool.Decl.Delete.arg != "" {
			if !IsDestructive(tool) || EffectOf(tool) != EffectDestructive {
				t.Errorf("%s: delete must be destructive", tool.Name)
			}
		} else if strings.HasSuffix(tool.Name, "_delete") {
			t.Errorf("%s: missing Delete.arg", tool.Name)
		}
	}
}
