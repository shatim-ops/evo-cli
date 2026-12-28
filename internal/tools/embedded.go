// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import "github.com/shatim-ops/evo-cli/internal/gateway"

// Only immutable schemas and closures independent of a particular profile
// are shared. The engine comes from this call's project admission.
var embeddedTemplates []Tool

func declareEmbedded(commands map[string]CLISpec, descriptions map[string]toolRU) {
	ops, err := gateway.Embedded(embeddedProfile)
	if err != nil {
		panic(err)
	}
	for _, e := range ops {
		if _, dup := decls[e.Name]; dup || !validExternal(e) {
			panic("invalid embedded tool: " + e.Name)
		}
		if e.MutationKind == "delete" {
			consentWords[e.Name] = consentDeletes
		}
		t := externalTool(e, true)
		declareEmbeddedList(t)
		// The CLI scope and filters cannot be blank. UUID format and
		// the original provider schema still validate the entire value.
		noEmptyValue(&t, scopeArgs...)
		noEmptyValue(&t, listSpecs[t.Name].own...)
		decls[t.Name] = t.Decl
		commands[t.Name], descriptions[t.Name] = t.CLI, t.Decl.RU
		embeddedTemplates = append(embeddedTemplates, t)
	}
}
