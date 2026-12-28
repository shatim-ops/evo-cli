// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"encoding/json"
	"fmt"
	"slices"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)

func (mod Module) listFor(kind string) Operation {
	for _, candidate := range mod.Tools {
		if candidate.Profile == listProfile && candidate.ObjectKind == kind {
			return candidate
		}
	}
	return Operation{}
}

func (mod Module) checkEntrySize(op Operation) error {
	e := mod.Declaration(op)
	for _, ru := range []bool{false, true} {
		raw, err := json.Marshal(e.MCPEntry(ru))
		if err != nil || len(raw) > 1500 {
			lang := "EN"
			if ru {
				lang = "RU"
			}
			return fmt.Errorf(i18n.T("%s exceeds 1500 bytes in tools/list (%s, %d)", "%s превышает 1500 байт в tools/list (%s, %d)"), op.Name, lang, len(raw))
		}
	}
	return nil
}

// Declaration builds the offline registry metadata for an admitted operation.
// Only register attaches handlers with access to the module transport.
func (mod Module) Declaration(op Operation) ExternalOp {
	input := op.UserInputSchema()
	e := ExternalOp{
		External: true, Name: op.Name, Group: mod.Group, Verb: op.CLI.Verb, Title: op.Title,
		GroupHelpRU: mod.GroupHelp.RU, GroupHelpEN: mod.GroupHelp.EN,
		DescriptionRU: op.Description.RU, DescriptionEN: op.Description.EN,
		ProjectProof: op.ProjectProof, ArgDescriptionsRU: map[string]string{},
		input: &input, InputSchema: input.registrySchema(),
		ValidateArgs: func(args map[string]any) error {
			if err := input.Validate(args); err != nil {
				return clerrors.New(clerrors.CodeUsage, err.Error(), "")
			}
			return nil
		},
	}
	if mod.Contract == currentContract {
		e.Module, e.Version, e.ManifestSHA256, e.Address = mod.Module, mod.Version, mod.ManifestSHA256, mod.Endpoint
		e.ObjectKind = op.ObjectKind
	}
	e.ListOperation = mod.listFor(op.ObjectKind).Name
	fields := op.Fields
	switch op.Profile {
	case getProfile:
		e.IDArgName, e.IDDescriptionRU = "id", op.ID.RU
		if mod.Contract == currentContract {
			e.Kind = "get"
		}
	case listProfile:
		e.Kind = "list"
		fields = op.Item.Fields
		e.DescriptionEN += " Pages are not a snapshot."
		e.DescriptionRU += " Страницы не образуют снимок."
		e.ArgDescriptionsRU["limit"] = "Размер страницы"
		e.ArgDescriptionsRU["page_token"] = "Токен страницы"
	case mutationProfile:
		mu := op.Mutation
		e.DeleteOperation = mu.DeleteOperation
		e.Kind, e.MutationKind, e.Destructive = "mutation", mu.Kind, *mu.Destructive
		e.TargetArg, e.ReadAfter = mu.TargetArg, mu.readAfter()
		e.recoveryList = mu.recoveryList
		e.Cost, e.CostSource = mu.Cost, mu.CostSource
		e.EffectsEN, e.EffectsRU = mu.Effects.EN, mu.Effects.RU
		if reason := mu.NoDeleteReason; reason != nil {
			e.NoDeleteReasonEN, e.NoDeleteReasonRU = reason.EN, reason.RU
		}
		if op.Result != nil {
			fields = op.Result.Fields
		}
	}
	for _, a := range op.Args {
		e.ArgDescriptionsRU[a.Name] = a.RU
		if a.Position {
			e.IDArgName, e.IDDescriptionRU = a.Name, a.RU
		}
		if a.Secret {
			e.SecretArgs = append(e.SecretArgs, a.Name)
		}
		if a.Type == "object" {
			e.ObjectArgs = append(e.ObjectArgs, a.Name)
		}
		if a.Ref != "" {
			p := input.Properties[a.Name]
			ref := mod.operation(a.Ref).ID.property()
			p.ref = &ref
			input.Properties[a.Name] = p
		}
	}
	for _, field := range fields {
		if field.Note != nil {
			e.FieldNotesRU = append(e.FieldNotesRU, field.Name+fieldNoteSeparator+field.Note.RU)
			e.FieldNotesEN = append(e.FieldNotesEN, field.Name+fieldNoteSeparator+field.Note.EN)
		}
	}
	return e
}

// ValidCreateReceiptName checks the recorded name against the same typed
// input as ValidateArgs. An empty receipt field represents an omitted argument.
func (e ExternalOp) ValidCreateReceiptName(name string) bool {
	if e.MutationKind != "create" || e.input == nil {
		return false
	}
	if name == "" {
		return !slices.Contains(e.input.Required, "name")
	}
	return e.input.Properties["name"].valid(name)
}

func (mu Mutation) readAfter() string {
	if mu.ReadAfter != "" {
		return mu.ReadAfter
	}
	return mu.PreflightGet
}
