// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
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

// ObjectStatus is the adapter's object-level mapping. No other error
// implies absence, including a provider error with no status marker.
func ObjectStatus(code int) string {
	if code == 403 || code == 404 {
		return NotFoundOrHidden
	}
	return ""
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
		s.Properties[f.Name] = Property{Type: "string", Description: f.EN, MinLength: 1, MaxLength: f.MaxLength, Enum: slices.Clone(f.Enum), maxBytes: maxFieldBytes}
		s.Required = append(s.Required, f.Name)
	}
	return s
}

func (op Operation) UserOutputSchema() Schema {
	s := op.ProviderOutputSchema()
	delete(s.Properties, "project_id")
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
	if s.Type != "object" || len(s.Required) == 0 || len(obj) > len(s.Properties) {
		return errObject
	}
	for _, k := range s.Required {
		if _, ok := obj[k]; !ok {
			return errObject
		}
	}
	for k, v := range obj {
		p, known := s.Properties[k]
		str, ok := v.(string)
		if !known || !ok || !bounded(str, p.MaxLength, p.maxBytes) || utf8.RuneCountInString(str) < p.MinLength ||
			(p.Format != "" && (p.Format != "uuid" || !projectscope.IsUUID(str))) ||
			(p.Enum != nil && !slices.Contains(p.Enum, str)) {
			return errObject
		}
	}
	return nil
}

// ProjectResponse accepts only the provider's structured object. The
// returned values are still untrusted and subject to secret masking.
func (op Operation) ProjectResponse(args map[string]any, b []byte) (map[string]any, error) {
	input := op.ProviderInputSchema()
	if err := input.Validate(args); err != nil {
		return nil, err
	}
	obj, err := op.ProviderOutputSchema().Decode(b)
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
	return obj, nil
}
