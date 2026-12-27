// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import "strings"

// MCPTool is an MCP tool definition advertised via tools/list.
type MCPTool struct {
	Title       string         `json:"title,omitempty"`
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
	Annotations MCPAnnotations `json:"annotations"`
}

// MCPAnnotations are the MCP tool hints (spec 2025-03-26+): clients read them
// to approve reads without asking and to always ask before a destructive
// call. They are hints, not the gate: mutating tools still need
// confirmed=true. Clients of older revisions ignore the field.
//
// External tools (D56 §6) explicitly set openWorldHint. Even for reads,
// readOnlyHint and idempotentHint are omitted. Only destructive changes set
// destructiveHint (true). Clients may assume true when it is absent.
//
// For built-ins, destructiveHint means something only for a mutation and defaults to true,
// so a mutation always carries it (false for one that only adds or changes
// in place) and a read leaves it out; readOnlyHint and idempotentHint
// default to false and are written only when true; openWorldHint defaults
// to true, which is what every evo tool is (cloud or state outside the
// conversation), so it is not written. tools/list goes to every session: no
// bytes for what the defaults already say.
type MCPAnnotations struct {
	OpenWorldHint   bool  `json:"openWorldHint,omitempty"`
	ReadOnlyHint    bool  `json:"readOnlyHint,omitempty"`
	DestructiveHint *bool `json:"destructiveHint,omitempty"`
	IdempotentHint  bool  `json:"idempotentHint,omitempty"`
}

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
	if t.Decl.External {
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

// Omit descriptions that just spell out the property name in tools/list.
// The server owns its registry's schema maps, including later additions
// for project-bound calls. CLI registries keep their help labels.
func omitRepeatedLabels(schema map[string]any) {
	props, _ := schema["properties"].(map[string]any)
	for key, raw := range props {
		prop, _ := raw.(map[string]any)
		desc, _ := prop["description"].(string)
		if strings.EqualFold(desc, strings.ReplaceAll(key, "_", " ")) {
			delete(prop, "description")
		}
	}
}

// MCPEntry takes ownership of the schema, just like the stdio server.
// Admission uses an independent template per language. MCP serves English.
func (t Tool) MCPEntry() MCPTool {
	omitRepeatedLabels(t.InputSchema)
	return MCPTool{Name: t.Name, Title: t.Title, Description: t.Description, InputSchema: t.InputSchema, Annotations: t.MCPAnnotations()}
}

func (e ExternalOp) MCPEntry(russian bool) MCPTool {
	t := e.tool()
	if russian {
		t.Description = t.ShortRU + ". " + t.DescriptionRU
		for key, raw := range t.InputSchema["properties"].(map[string]any) {
			if desc := t.ArgDescriptionsRU[key]; desc != "" {
				raw.(map[string]any)["description"] = desc
			}
		}
	}
	return t.MCPEntry()
}
