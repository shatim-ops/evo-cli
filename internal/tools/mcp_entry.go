// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"github.com/shatim-ops/evo-cli/internal/gateway"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)

type MCPTool = gateway.MCPTool
type MCPAnnotations = gateway.MCPAnnotations

// annotations derives the hints from the registry (EffectOf, the
// decision the catalog's «Меняет» takes too): a read is read-only and
// idempotent, a mutation is destructive by IsDestructive. A tool that
// reveals a secret (IsSensitive: secret_value, cert_private_key) is
// not read-only, so the client asks the person before the call; it changes
// nothing, so it is idempotent and says destructiveHint false (the default
// of a tool that is not read-only is true). A read with side effects
// (HasSideEffects: stack_status) is neither
// read-only nor idempotent, and destroys nothing.
func (t Tool) MCPAnnotations() MCPAnnotations {
	// A provider's claim of read-only behavior is no basis for automatic
	// approval or retries. Make the external interaction explicit.
	if t.Decl.External && !t.Decl.Embedded {
		a := MCPAnnotations{OpenWorldHint: true}
		if IsDestructive(t) {
			a.DestructiveHint = new(true)
		}
		return a
	}
	no, yes := false, true
	switch EffectOf(t) {
	case EffectSecret:
		return MCPAnnotations{DestructiveHint: &no, IdempotentHint: true}
	case EffectSideEffects:
		// Not a read although it takes no consent: the stack advances.
		return MCPAnnotations{DestructiveHint: &no}
	case EffectDestructive:
		return MCPAnnotations{DestructiveHint: &yes}
	case EffectMutating:
		return MCPAnnotations{DestructiveHint: &no}
	}
	return MCPAnnotations{ReadOnlyHint: true, IdempotentHint: true}
}

// MCPEntry takes ownership of the schema, just like the stdio server.
// Admission uses an independent template per language. MCP serves English.
func (t Tool) MCPEntry() MCPTool {
	// Core descriptions are English in both modes. A gateway declaration
	// supplies localized wire labels too. Use the actual server schema,
	// including all arguments added by the registry.
	if t.Decl.Embedded && i18n.Lang() == i18n.RU {
		t.Description = t.ShortRU + ". " + t.DescriptionRU
		for key, raw := range t.InputSchema["properties"].(map[string]any) {
			if desc := t.ArgDescriptionsRU[key]; desc != "" {
				raw.(map[string]any)["description"] = desc
			}
		}
	}
	gateway.OmitRepeatedLabels(t.InputSchema)
	return MCPTool{Name: t.Name, Title: t.Title, Description: t.Description, InputSchema: t.InputSchema, Annotations: t.MCPAnnotations()}
}
