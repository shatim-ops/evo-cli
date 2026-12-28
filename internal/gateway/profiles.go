// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"fmt"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/secretsent"
)

const (
	getProfile      = "object-get/1"
	listProfile     = "object-list/1"
	mutationProfile = "mutation/1"
	maxSafeInteger  = 1<<53 - 1
)

type Argument struct {
	Name          string   `json:"name"`
	Type          string   `json:"type"`
	RU            string   `json:"ru"`
	EN            string   `json:"en"`
	Required      bool     `json:"required,omitempty"`
	Position      bool     `json:"position,omitempty"`
	Enum          []string `json:"enum,omitempty"`
	Format        string   `json:"format,omitempty"`
	MinLength     *int     `json:"min_length,omitempty"`
	MaxLength     *int     `json:"max_length,omitempty"`
	Minimum       *int     `json:"minimum,omitempty"`
	Maximum       *int     `json:"maximum,omitempty"`
	MaxItems      *int     `json:"max_items,omitempty"`
	MaxItemLength *int     `json:"max_item_length,omitempty"`
	Secret        bool     `json:"secret,omitempty"`
	Ref           string   `json:"ref,omitempty"`
}

type ObjectSpec struct {
	ID     Identifier `json:"id"`
	Fields []Field    `json:"fields"`
}

type ParentPreflight struct {
	Arg       string `json:"arg"`
	Operation string `json:"operation"`
}

type Mutation struct {
	Kind             string           `json:"kind"`
	Destructive      *bool            `json:"destructive"`
	TargetArg        string           `json:"target_arg,omitempty"`
	PreflightGet     string           `json:"preflight_get,omitempty"`
	ParentPreflight  *ParentPreflight `json:"parent_preflight,omitempty"`
	DeleteOperation  string           `json:"delete_operation,omitempty"`
	NoDeleteReason   *Text            `json:"no_delete_reason,omitempty"`
	ReadAfter        string           `json:"read_after,omitempty"`
	Cost             string           `json:"cost"`
	CostSource       string           `json:"cost_source,omitempty"`
	Effects          Text             `json:"effects"`
	ResultMode       string           `json:"result_mode"`
	ResultObjectKind string           `json:"result_object_kind,omitempty"`

	// Derived only from validated embedded routes, never supplied by a catalog.
	recoveryList string
}

func rule(name string) error {
	return fmt.Errorf(i18n.T("invalid module rule %s", "нарушено правило модуля %s"), name)
}

func validEnum(values []string, minLen, maxLen int) bool {
	if values == nil {
		return true
	}
	if len(values) == 0 || len(values) > maxEnum {
		return false
	}
	seen := map[string]bool{}
	for _, v := range values {
		if seen[v] || !bounded(v, min(maxLen, 128), 512) || utf8.RuneCountInString(v) < minLen {
			return false
		}
		seen[v] = true
	}
	return true
}

func (o ObjectSpec) validate(max int) error {
	id := o.ID
	if !(Text{id.RU, id.EN}).valid(128, 256) || id.MinLength < 1 || id.MaxLength < id.MinLength || id.MaxLength > maxIDRunes ||
		id.Format != "" && (id.Format != "uuid" || id.MinLength != 36 || id.MaxLength != 36) {
		return rule("id")
	}
	if o.Fields == nil || len(o.Fields) > max {
		return rule("fields")
	}
	seen := map[string]bool{}
	for _, f := range o.Fields {
		if !fieldName.MatchString(f.Name) || len(f.Name) > 64 || reservedField(f.Name) || seen[f.Name] || !(Text{f.RU, f.EN}).valid(128, 256) ||
			f.Note != nil && !f.Note.valid(maxNoteRunes, maxNoteBytes) {
			return rule("fields.name/text")
		}
		seen[f.Name] = true
		switch f.Type {
		case "string":
			if f.MaxLength < 1 || f.MaxLength > maxFieldRunes || !validEnum(f.Enum, 1, f.MaxLength) {
				return rule("fields.maxLength/enum")
			}
		case "integer", "boolean":
			if f.MaxLength != 0 || f.Enum != nil {
				return rule("fields.type")
			}
		default:
			return rule("fields.type")
		}
	}
	return nil
}

func httpsURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil && !strings.ContainsAny(s, "#\\") && safeText(s)
}

func (a Argument) validate(target string, write bool) error {
	if ReservedExternalCLIArg(a.Name) || a.Name == "limit" || a.Name == "page_token" || a.Name == "wait" || a.Name == "wait_seconds" {
		return rule("args.reserved")
	}
	if !fieldName.MatchString(a.Name) || len(a.Name) > 64 || reservedFields[a.Name] && (a.Name != "id" || target != "id") ||
		!a.Secret && secretsent.HasRoot(a.Name) {
		return rule("args.name")
	}
	if !(Text{a.RU, a.EN}).valid(128, 512) {
		return rule("args.ru/en")
	}
	if a.Position && (!a.Required || a.Type != "string") {
		return rule("args.position")
	}
	if a.Secret && (!write || a.Position || a.Enum != nil || a.Format != "" || a.Ref != "") {
		return rule("args.secret")
	}
	if a.Type != "string" && (a.MinLength != nil || a.MaxLength != nil || a.Enum != nil || a.Format != "" || a.Ref != "" || a.Secret) ||
		a.Type != "integer" && (a.Minimum != nil || a.Maximum != nil) ||
		a.Type != "string_array" && (a.MaxItems != nil || a.MaxItemLength != nil) {
		return rule("args.type")
	}
	switch a.Type {
	case "string":
		n := 0
		if a.MinLength != nil {
			n = *a.MinLength
		}
		if a.MaxLength == nil || *a.MaxLength < 1 || *a.MaxLength > 4096 || n < 0 || n > *a.MaxLength {
			return rule("args.min_length/max_length")
		}
		if !validEnum(a.Enum, n, *a.MaxLength) {
			return rule("args.enum")
		}
		if a.Format != "" && a.Format != "uuid" && a.Format != "https_url" {
			return rule("args.format")
		}
	case "integer":
		if a.Minimum == nil || a.Maximum == nil || *a.Minimum < -maxSafeInteger || *a.Maximum > maxSafeInteger || *a.Minimum > *a.Maximum {
			return rule("args.minimum/maximum")
		}
	case "string_array":
		if a.MaxItems == nil || a.MaxItemLength == nil || *a.MaxItems < 1 || *a.MaxItems > 32 || *a.MaxItemLength < 1 || *a.MaxItemLength > 256 {
			return rule("args.max_items/max_item_length")
		}
	case "boolean", "object":
	default:
		return rule("args.type")
	}
	return nil
}

func (m Manifest) operation(name string) Operation {
	for _, op := range m.Tools {
		if op.Name == name {
			return op
		}
	}
	return Operation{}
}

func (m Manifest) validateProfiles() error {
	for _, op := range m.Tools {
		if err := m.validateProfile(op); err != nil {
			return err
		}
	}
	return nil
}

func (m Manifest) validateProfile(op Operation) error {
	switch op.ProjectProof {
	case "object", "parent", "path_only":
	default:
		return rule("project_proof")
	}
	if op.Profile == getProfile {
		if op.Mutation != nil || op.Item != nil || op.Result != nil || op.Args != nil || op.AtMostOne != nil {
			return rule(getProfile)
		}
		return (ObjectSpec{op.ID, op.Fields}).validate(maxFields)
	}
	if op.ID != (Identifier{}) || op.Fields != nil {
		return rule("id/fields")
	}
	target := ""
	switch op.Profile {
	case listProfile:
		if op.Item == nil || op.Result != nil || op.Mutation != nil || len(op.Args) > 6 {
			return rule(listProfile)
		}
		if err := op.Item.validate(12); err != nil {
			return err
		}
	case mutationProfile:
		if op.Mutation == nil || op.Item != nil || len(op.Args) > 8 {
			return rule(mutationProfile)
		}
		target = op.Mutation.TargetArg
	default:
		return rule("profile")
	}
	args := map[string]Argument{}
	positional := false
	for _, a := range op.Args {
		if err := a.validate(target, op.Mutation != nil); err != nil {
			return err
		}
		if args[a.Name].Name != "" || a.Position && positional {
			return rule("args.name/position")
		}
		positional = positional || a.Position
		if a.Ref != "" && m.operation(a.Ref).Profile != getProfile {
			return rule("args.ref")
		}
		args[a.Name] = a
	}
	for _, a := range op.Args {
		if (a.Secret || a.Type == "object") && args[a.Name+"_file"].Name != "" {
			return rule("args.file")
		}
	}
	if len(op.AtMostOne) > 4 {
		return rule("at_most_one")
	}
	for _, group := range op.AtMostOne {
		if len(group) < 2 {
			return rule("at_most_one")
		}
		seen := map[string]bool{}
		for _, name := range group {
			if seen[name] || args[name].Name == "" {
				return rule("at_most_one")
			}
			seen[name] = true
		}
	}
	if op.Mutation == nil {
		return nil
	}
	return m.validateMutation(op, args)
}

func (m Manifest) validateMutation(op Operation, args map[string]Argument) error {
	mu := op.Mutation
	if mu.Destructive == nil || mu.Kind == "delete" && !*mu.Destructive {
		return rule("mutation.destructive")
	}
	if !mu.Effects.valid(256, 1024) {
		return rule("mutation.effects")
	}
	switch mu.Cost {
	case "unknown", "paid":
		if mu.CostSource != "" {
			return rule("mutation.cost_source")
		}
	case "free":
		if !httpsURL(mu.CostSource) {
			return rule("mutation.cost_source")
		}
	default:
		return rule("mutation.cost")
	}
	switch mu.Kind {
	case "create":
		if mu.TargetArg != "" || mu.PreflightGet != "" || mu.ResultMode != "object" {
			return rule("mutation.create")
		}
		if (mu.DeleteOperation == "") == (mu.NoDeleteReason == nil) {
			return rule("mutation.delete_operation/no_delete_reason")
		}
		if mu.NoDeleteReason != nil {
			if !mu.NoDeleteReason.valid(256, 1024) {
				return rule("mutation.no_delete_reason")
			}
		} else {
			del := m.operation(mu.DeleteOperation)
			if del.Profile != mutationProfile || del.Mutation == nil || del.Mutation.Kind != "delete" || del.ObjectKind != op.ObjectKind {
				return rule("mutation.delete_operation")
			}
		}
		if p := mu.ParentPreflight; p != nil {
			a := args[p.Arg]
			if !a.Required || a.Type != "string" || a.Secret || m.operation(p.Operation).Profile != getProfile || a.Ref != "" && a.Ref != p.Operation {
				return rule("mutation.parent_preflight")
			}
		}
	case "update", "action", "delete":
		a := args[mu.TargetArg]
		get := m.operation(mu.PreflightGet)
		if !a.Required || a.Type != "string" || a.Secret || a.Ref != mu.PreflightGet || get.Profile != getProfile || get.ObjectKind != op.ObjectKind {
			return rule("mutation.target_arg/preflight_get")
		}
		if mu.ParentPreflight != nil || mu.DeleteOperation != "" || mu.NoDeleteReason != nil {
			return rule("mutation.kind")
		}
	default:
		return rule("mutation.kind")
	}
	if mu.ReadAfter != "" || mu.Kind == "create" || mu.Kind == "action" {
		read := m.operation(mu.ReadAfter)
		if read.Profile != getProfile && read.Profile != listProfile {
			return rule("mutation.read_after")
		}
	}
	if mu.ResultObjectKind != "" && (mu.Kind != "action" ||
		mu.ResultMode != "object" || !fieldName.MatchString(mu.ResultObjectKind) || len(mu.ResultObjectKind) > 64) {
		return rule("mutation.result_object_kind")
	}
	switch mu.ResultMode {
	case "object":
		if op.Result == nil {
			return rule("result")
		}
		return op.Result.validate(maxFields)
	case "empty":
		if op.Result != nil {
			return rule("mutation.result_mode")
		}
	default:
		return rule("mutation.result_mode")
	}
	return nil
}
