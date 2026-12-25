// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
)

const (
	maxObjectBytes   = 64 << 10
	NotFoundOrHidden = "not_found_or_hidden"
)

var (
	errObject   = i18n.Err("invalid object-get/1 data", "данные не соответствуют object-get/1")
	errIdentity = i18n.Err("unexpected project or object", "проект или объект не совпадает с запросом")
)

// IsNotFoundOrHidden accepts only the provider's explicit MCP error.
// A transport status, including HTTP 403 or 404, says nothing about an object.
func IsNotFoundOrHidden(isError bool, meta map[string]any, hasStructuredContent bool) bool {
	status, ok := meta["cloud.ru/objectStatus"].(string)
	return isError && !hasStructuredContent && ok && status == NotFoundOrHidden
}

// Schema represents the complete closed subset used by object-get/1.
// The renderer and validator use the same typed rules, never a provider
// schema or the permissive argument rules for built-in tools.
type Schema struct {
	Type                 string              `json:"type"`
	Properties           map[string]Property `json:"properties"`
	Required             []string            `json:"required"`
	AdditionalProperties bool                `json:"additionalProperties"`
}

type Property struct {
	Type        string   `json:"type"`
	Description string   `json:"description"`
	Format      string   `json:"format,omitempty"`
	MinLength   int      `json:"minLength"`
	MaxLength   int      `json:"maxLength"`
	Enum        []string `json:"enum,omitempty"`
	maxBytes    int
	freeText    bool
}

func (op Operation) ProviderInputSchema() Schema {
	return Schema{Type: "object", Properties: map[string]Property{
		"project_id": {Type: "string", Description: "Project ID", Format: "uuid", MinLength: 36, MaxLength: 36, maxBytes: 36},
		"id":         {Type: "string", Description: op.ID.EN, Format: op.ID.Format, MinLength: op.ID.MinLength, MaxLength: op.ID.MaxLength, maxBytes: maxIDBytes},
	}, Required: []string{"project_id", "id"}}
}

func (op Operation) UserInputSchema() Schema {
	s := op.ProviderInputSchema()
	s.Required = s.Required[1:]
	return s
}

func (op Operation) ProviderOutputSchema() Schema {
	s := op.ProviderInputSchema()
	for _, f := range op.Fields {
		minLength := 1
		if f.Enum == nil {
			minLength = 0
		}
		s.Properties[f.Name] = Property{Type: "string", Description: f.EN, MinLength: minLength, MaxLength: f.MaxLength, Enum: slices.Clone(f.Enum), maxBytes: maxFieldBytes, freeText: f.Enum == nil}
		if !f.Optional {
			s.Required = append(s.Required, f.Name)
		}
	}
	return s
}

// UserOutputSchema describes the contents of module_answer only. In v1 evo
// does not advertise an MCP outputSchema for the surrounding envelope.
func (op Operation) UserOutputSchema() Schema {
	s := op.ProviderOutputSchema()
	delete(s.Properties, "project_id")
	// A code point can render as ten ASCII characters (\Uxxxxxxxx).
	// The original, tighter limits apply before escaping.
	for k, p := range s.Properties {
		if p.freeText {
			p.freeText = false
			p.MaxLength *= 10
			p.maxBytes = p.MaxLength
			s.Properties[k] = p
		}
	}
	s.Required = s.Required[1:]
	return s
}

// Decode checks the original JSON before duplicate keys can disappear.
func (s Schema) Decode(b []byte) (map[string]any, error) {
	if len(b) == 0 || len(b) > maxObjectBytes {
		return nil, errSize
	}
	var obj map[string]any
	if err := decode(b, &obj); err != nil {
		return nil, err
	}
	if err := s.Validate(obj); err != nil {
		return nil, err
	}
	return obj, nil
}

// Validate checks an already constructed argument set. Use Decode at
// JSON boundaries. Never repair an explicit empty project from context.
func (s Schema) Validate(obj map[string]any) error {
	if s.Type != "object" || len(s.Required) == 0 {
		return errObject
	}
	for _, k := range s.Required {
		if _, ok := obj[k]; !ok {
			return fmt.Errorf(i18n.T("%w (field %s)", "%w (поле %s)"), errObject, k)
		}
	}
	for k, v := range obj {
		p, known := s.Properties[k]
		str, ok := v.(string)
		if !known {
			return errObject
		} // Never echo untrusted keys.
		if !ok || !p.validText(str) ||
			(p.Format != "" && (p.Format != "uuid" || !projectscope.IsUUID(str))) ||
			(p.Enum != nil && !slices.Contains(p.Enum, str)) {
			return fmt.Errorf(i18n.T("%w (field %s)", "%w (поле %s)"), errObject, k)
		}
	}
	return nil
}

func (p Property) validText(s string) bool {
	if len(s) > p.maxBytes {
		return false
	}
	n := utf8.RuneCountInString(s)
	if n < p.MinLength || n > p.MaxLength {
		return false
	}
	if p.freeText {
		return utf8.ValidString(s)
	}
	if p.MinLength == 0 {
		return utf8.ValidString(s) && !strings.ContainsFunc(s, invisible)
	}
	return safeText(s)
}

// ProjectResponse verifies the provider's structured object and isolates
// it from evo fields in {"module_answer": {...}, "_untrusted":["module_answer"]}.
func (op Operation) ProjectResponse(args map[string]any, b []byte) (map[string]any, error) {
	input := op.ProviderInputSchema()
	if err := input.Validate(args); err != nil {
		return nil, err
	}
	output := op.ProviderOutputSchema()
	obj, err := output.Decode(b)
	if err != nil {
		return nil, err
	}
	for _, k := range input.Required {
		want, got := args[k].(string), obj[k].(string)
		if want != got && !(input.Properties[k].Format == "uuid" && strings.EqualFold(want, got)) {
			return nil, errIdentity
		}
	}
	delete(obj, "project_id")
	for k, v := range obj {
		if output.Properties[k].freeText {
			obj[k] = visibleText(v.(string))
		}
	}
	if err := op.UserOutputSchema().Validate(obj); err != nil {
		return nil, err
	}
	return map[string]any{"module_answer": obj, "_untrusted": []string{"module_answer"}}, nil
}
