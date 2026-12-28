// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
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
	pageToken   = regexp.MustCompile(`^[A-Za-z0-9._~=-]{1,512}$`)
	errPageSize = i18n.Err("list exceeds 64 KiB, reduce limit", "список больше 64 КиБ, уменьшите limit")
	errObject   = i18n.Err("invalid operation data", "некорректные данные операции")
	errIdentity = i18n.Err("unexpected project or object", "проект или объект не совпадает с запросом")
)

// IsNotFoundOrHidden accepts only the provider's explicit MCP error.
// A transport status, including HTTP 403 or 404, says nothing about an object.
func IsNotFoundOrHidden(isError bool, meta map[string]any, hasStructuredContent bool) bool {
	status, ok := meta["cloud.ru/objectStatus"].(string)
	return isError && !hasStructuredContent && ok && status == NotFoundOrHidden
}

// Schema represents the complete closed subset used by the gateway.
// The renderer and validator use the same typed rules, never a provider
// schema or the permissive argument rules for built-in tools.
type Schema struct {
	groups               [][]string
	secrets              []string
	input                bool
	Type                 string              `json:"type"`
	Properties           map[string]Property `json:"properties"`
	Required             []string            `json:"required"`
	AdditionalProperties bool                `json:"additionalProperties"`
}

type Property struct {
	Minimum     *int      `json:"minimum,omitempty"`
	Maximum     *int      `json:"maximum,omitempty"`
	MaxItems    int       `json:"maxItems,omitempty"`
	Items       *Property `json:"items,omitempty"`
	ObjectItems *Schema   `json:"-"`
	Pattern     string    `json:"pattern,omitempty"`
	secret      bool
	ref         *Property
	Type        string   `json:"type"`
	Description string   `json:"description,omitempty"`
	Format      string   `json:"format,omitempty"`
	MinLength   int      `json:"minLength,omitempty"`
	MaxLength   int      `json:"maxLength,omitempty"`
	Enum        []string `json:"enum,omitempty"`
	maxBytes    int
	freeText    bool
}

// MarshalJSON preserves the explicit lower bound of legacy text fields
// and renders a closed object schema for each item of a list.
func (p Property) MarshalJSON() ([]byte, error) {
	type wire Property
	if p.ObjectItems != nil {
		return json.Marshal(struct {
			wire
			Items *Schema `json:"items"`
		}{wire(p), p.ObjectItems})
	}
	if p.Type == "string" && p.MinLength == 0 && p.Description != "" {
		return json.Marshal(struct {
			wire
			MinLength int `json:"minLength"`
		}{wire(p), 0})
	}
	return json.Marshal(wire(p))
}

func (id Identifier) property() Property {
	return Property{Type: "string", Description: id.EN, Format: id.Format, MinLength: id.MinLength, MaxLength: id.MaxLength, maxBytes: maxIDBytes}
}

func projectSchema() Schema {
	return Schema{Type: "object", Properties: map[string]Property{
		"project_id": {Type: "string", Description: "Project ID", Format: "uuid", MinLength: 36, MaxLength: 36, maxBytes: 36},
	}, Required: []string{"project_id"}}
}

func (op Operation) ProviderInputSchema() Schema {
	s := projectSchema()
	if op.Profile != mutationProfile && op.Profile != listProfile {
		s.Properties["id"] = op.ID.property()
		s.Required = append(s.Required, "id")
		return s
	}
	s.input = true
	s.groups = op.AtMostOne
	if op.Profile == listProfile {
		s.Properties["limit"] = Property{Type: "integer", Description: "Limit", Minimum: new(1), Maximum: new(100)}
		s.Properties["page_token"] = tokenProperty()
	}
	for _, a := range op.Args {
		p := Property{Type: a.Type, Description: a.EN, Enum: slices.Clone(a.Enum), Format: a.Format, Minimum: a.Minimum, Maximum: a.Maximum, secret: a.Secret}
		if a.Secret {
			s.secrets = append(s.secrets, a.Name)
		}
		if a.MinLength != nil {
			p.MinLength = *a.MinLength
		}
		if a.MaxLength != nil {
			p.MaxLength = *a.MaxLength
			p.maxBytes = 16 << 10
		}
		if a.Type == "string_array" {
			p.Type = "array"
			p.Items = &Property{Type: "string", MaxLength: *a.MaxItemLength, maxBytes: 1024}
			p.MaxItems = *a.MaxItems
		}
		s.Properties[a.Name] = p
		if a.Required {
			s.Required = append(s.Required, a.Name)
		}
	}
	return s
}

func tokenProperty() Property {
	return Property{Type: "string", Description: "Page token", Pattern: pageToken.String(), MinLength: 1, MaxLength: 512, maxBytes: 512}
}

func (op Operation) UserInputSchema() Schema {
	s := op.ProviderInputSchema()
	s.Required = s.Required[1:]
	return s
}

// Build the registry map directly. In particular, bounds stay Go integers.
func (s Schema) registrySchema() map[string]any {
	props := map[string]any{}
	for k, p := range s.Properties {
		v := map[string]any{"type": p.Type, "description": p.Description}
		if p.Format != "" {
			v["format"] = p.Format
		}
		if p.Pattern != "" {
			v["pattern"] = p.Pattern
		}
		if p.MinLength != 0 {
			v["minLength"] = p.MinLength
		}
		if p.MaxLength != 0 {
			v["maxLength"] = p.MaxLength
		}
		if p.Enum != nil {
			enum := make([]any, len(p.Enum))
			for i, value := range p.Enum {
				enum[i] = value
			}
			v["enum"] = enum
		}
		if p.Minimum != nil {
			v["minimum"] = *p.Minimum
			v["maximum"] = *p.Maximum
		}
		if p.Items != nil {
			v["items"] = map[string]any{"type": p.Items.Type, "maxLength": p.Items.MaxLength}
			v["maxItems"] = p.MaxItems
		}
		props[k] = v
	}
	return map[string]any{"type": "object", "properties": props, "required": slices.Clone(s.Required), "additionalProperties": false}
}

func (o ObjectSpec) schema() Schema {
	s := projectSchema()
	s.Properties["id"] = o.ID.property()
	s.Required = append(s.Required, "id")
	for _, f := range o.Fields {
		p := Property{Type: f.Type, Description: f.EN}
		if f.Type == "" || f.Type == "string" {
			p.Type = "string"
			if f.Enum != nil {
				p.MinLength = 1
			}
			p.MaxLength = f.MaxLength
			p.Enum = slices.Clone(f.Enum)
			p.maxBytes = maxFieldBytes
			p.freeText = f.Enum == nil
		}
		s.Properties[f.Name] = p
		if !f.Optional {
			s.Required = append(s.Required, f.Name)
		}
	}
	return s
}

func (op Operation) ProviderOutputSchema() Schema {
	switch op.Profile {
	case listProfile:
		s := projectSchema()
		item := op.Item.schema()
		s.Properties["items"] = Property{Type: "array", ObjectItems: &item, MaxItems: 100}
		s.Properties["next_page_token"] = tokenProperty()
		s.Required = append(s.Required, "items")
		return s
	case mutationProfile:
		if op.Result == nil {
			return projectSchema()
		}
		return op.Result.schema()
	default:
		return (ObjectSpec{op.ID, op.Fields}).schema()
	}
}

// UserOutputSchema describes the contents of module_answer only. In v1 evo
// does not advertise an MCP outputSchema for the surrounding envelope.
func (op Operation) UserOutputSchema() Schema {
	return op.ProviderOutputSchema().userOutput()
}

func (s Schema) userOutput() Schema {
	delete(s.Properties, "project_id")
	// A code point can render as ten ASCII characters (\Uxxxxxxxx).
	// The original, tighter limits apply before escaping.
	for k, p := range s.Properties {
		if p.ObjectItems != nil {
			item := p.ObjectItems.userOutput()
			p.ObjectItems = &item
			s.Properties[k] = p
		}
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
	limit := maxObjectBytes
	if s.Properties["items"].ObjectItems != nil {
		limit = maxReplyBytes
	}
	if len(b) == 0 || len(b) > limit {
		return nil, errSize
	}
	if s.input {
		if err := CheckExternalJSON(b, s.secrets...); err != nil {
			return nil, err
		}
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
	if s.Type != "object" || obj == nil {
		return errObject
	}
	for _, k := range s.Required {
		if _, ok := obj[k]; !ok {
			return fmt.Errorf(i18n.T("%w (field %s)", "%w (поле %s)"), errObject, k)
		}
	}
	for _, group := range s.groups {
		found := false
		for _, name := range group {
			if _, present := obj[name]; present {
				if found {
					return rule("at_most_one")
				}
				found = true
			}
		}
	}
	for k, v := range obj {
		p, known := s.Properties[k]
		if !known {
			return errObject
		}
		if !p.valid(v) {
			return fmt.Errorf(i18n.T("%w (field %s)", "%w (поле %s)"), errObject, k)
		}
	}
	return nil
}

func integer(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), int64(int(n)) == n
	case json.Number:
		i, e := strconv.Atoi(n.String())
		return i, e == nil
	case float64:
		return int(n), float64(int(n)) == n
	}
	return 0, false
}

func (p Property) valid(v any) bool {
	switch p.Type {
	case "integer":
		n, ok := integer(v)
		return ok && (p.Minimum == nil || n >= *p.Minimum) && (p.Maximum == nil || n <= *p.Maximum)
	case "boolean":
		_, ok := v.(bool)
		return ok
	case "array":
		arr, ok := v.([]any)
		if !ok || arr == nil || len(arr) > p.MaxItems {
			return false
		}
		for _, el := range arr {
			if p.ObjectItems != nil {
				child, _ := el.(map[string]any)
				if p.ObjectItems.Validate(child) != nil {
					return false
				}
			} else if p.Items == nil || !p.Items.valid(el) {
				return false
			}
		}
		return true
	case "object":
		obj, ok := v.(map[string]any)
		if !ok || obj == nil {
			return false
		}
		raw, err := json.Marshal(map[string]any{"arg": obj})
		return err == nil && CheckExternalJSON(raw) == nil
	case "string":
		str, ok := v.(string)
		return ok && p.validText(str) && (p.Format == "" || p.Format == "uuid" && projectscope.IsUUID(str) || p.Format == "https_url" && httpsURL(str)) &&
			(p.Enum == nil || slices.Contains(p.Enum, str)) && (p.Pattern == "" || pageToken.MatchString(str)) && (p.ref == nil || p.ref.valid(str))
	}
	return false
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
	if p.secret {
		return utf8.ValidString(s) && !strings.ContainsFunc(s, func(r rune) bool { return r != '\n' && r != '\t' && invisible(r) })
	}
	if p.MinLength == 0 {
		return utf8.ValidString(s) && !strings.ContainsFunc(s, invisible)
	}
	return safeText(s)
}

// Only UUIDs have case-insensitive identity. Opaque IDs are byte-exact.
func (p Property) sameID(want, got string) bool {
	return want == got || p.Format == "uuid" && strings.EqualFold(want, got)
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
	want, got := args["project_id"].(string), obj["project_id"].(string)
	if !strings.EqualFold(want, got) {
		return nil, errIdentity
	}
	delete(obj, "project_id")
	switch op.Profile {
	case listProfile:
		if err := projectList(args, obj, *output.Properties["items"].ObjectItems); err != nil {
			return nil, err
		}
	case mutationProfile:
		mu := op.Mutation
		if mu.ResultMode == "object" && mu.Kind != "create" && mu.ResultObjectKind == "" &&
			!output.Properties["id"].sameID(args[mu.TargetArg].(string), obj["id"].(string)) {
			return nil, errIdentity
		}
		escapeFields(output, obj)
	default:
		if !output.Properties["id"].sameID(args["id"].(string), obj["id"].(string)) {
			return nil, errIdentity
		}
		escapeFields(output, obj)
	}
	if err := op.UserOutputSchema().Validate(obj); err != nil {
		return nil, err
	}
	out := map[string]any{"module_answer": obj, "_untrusted": []string{"module_answer"}}
	if op.Profile == listProfile {
		raw, err := json.Marshal(out)
		if err != nil || len(raw) > maxObjectBytes {
			return nil, errPageSize
		}
	}
	return out, nil
}

func escapeFields(s Schema, obj map[string]any) {
	for k, v := range obj {
		if s.Properties[k].freeText {
			obj[k] = visibleText(v.(string))
		}
	}
}

func projectList(args, obj map[string]any, item Schema) error {
	limit := 50
	if n, ok := integer(args["limit"]); ok {
		limit = n
	}
	rows := obj["items"].([]any)
	if len(rows) > limit || obj["next_page_token"] != nil && obj["next_page_token"] == args["page_token"] {
		return errObject
	}
	seen := map[string]bool{}
	for _, row := range rows {
		fields := row.(map[string]any)
		id := fields["id"].(string)
		if item.Properties["id"].Format == "uuid" {
			id = strings.ToLower(id)
		}
		if !strings.EqualFold(fields["project_id"].(string), args["project_id"].(string)) || seen[id] {
			return errIdentity
		}
		seen[id] = true
		delete(fields, "project_id")
		escapeFields(item, fields)
	}
	return nil
}
