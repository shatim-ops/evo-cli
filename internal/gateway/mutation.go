// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"cmp"
	"context"
	"strings"
	"time"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)

const (
	readBudget     = 8 * time.Second
	mutationBudget = 22 * time.Second
)

func (op Operation) secrets(args map[string]any) []string {
	var secrets []string
	for _, a := range op.Args {
		if a.Secret {
			if v, ok := args[a.Name].(string); ok && v != "" {
				secrets = append(secrets, v)
			}
		}
	}
	return secrets
}

func (m *mount) plan(ctx context.Context, mod Module, op Operation, args map[string]any) (map[string]any, error) {
	mu := op.Mutation
	name, arg := mu.PreflightGet, mu.TargetArg
	if parent := mu.ParentPreflight; parent != nil {
		name, arg = parent.Operation, parent.Arg
	}
	owner := mod
	a := m.embedded[mod.Group]
	if a != nil {
		if other, field := a.preflight(op); other != "" {
			group, _, _ := strings.Cut(other, "_")
			dest := m.embedded[group]
			if dest == nil || dest.mod.operation(other).Profile != getProfile {
				return nil, errBinding
			}
			owner, name, arg = dest.mod, other, field
		}
	}
	if name == "" {
		if err := m.checkLocal(ctx, mod); err != nil {
			return nil, failureError(mod, "", err)
		}
		return nil, m.checkName(ctx, mod, op, args)
	}
	read := owner.operation(name)
	input := map[string]any{"project_id": args["project_id"], "id": args[arg]}
	result, err := m.exchange(ctx, owner, read, input, op.secrets(args), readBudget, nil)
	if err != nil {
		return nil, failureError(mod, result.token, err)
	}
	proof, ok := result.out["module_answer"].(map[string]any)
	if !ok {
		return nil, failureError(owner, result.token, errIdentity)
	}
	if a != nil {
		if err := a.checkState(op, proof); err != nil {
			return nil, err
		}
	}
	return proof, m.checkName(ctx, mod, op, args)
}

func (mu Mutation) unknownOutcome() string {
	read := cmp.Or(mu.recoveryList, mu.readAfter())
	return i18n.Tf("Outcome unknown. Check with %s. Do not retry blindly.", "Исход неизвестен. Проверьте через %s. Не повторяйте вслепую.", read)
}

// Only explicit provider rejections establish that a sent write had no effect.
func mutationRejected(err error) bool {
	return err == errAbsent || err == errForbidden || err == errRate || err == errRefused
}

func (m *mount) send(ctx context.Context, mod Module, op Operation, args map[string]any, begin func() error) (string, bool) {
	secrets := op.secrets(args)
	result, err := m.exchange(ctx, mod, op, args, secrets, mutationBudget, begin)
	if err != nil {
		ce := failureError(mod, result.token, err)
		if result.sent {
			if err == errRefused {
				return ExternalRefusal(ce.Message), true
			}
			if !mutationRejected(err) {
				ce.Message = op.Mutation.unknownOutcome()
			}
		}
		return failureReply(ce.Code, ce.Message)
	}
	mu := op.Mutation
	out := result.out
	id := args[mu.TargetArg]
	if mu.ResultMode == "object" {
		id = out["module_answer"].(map[string]any)["id"]
	}
	out["id"] = id
	read := mod.operation(mu.readAfter())
	next := map[string]any{"project_id": args["project_id"]}
	if read.Profile == getProfile {
		next["id"] = id
	} else {
		for _, filter := range read.Args {
			if filter.Required && args[filter.Name] != nil && !filter.Secret {
				for _, a := range op.Args {
					if a.Name == filter.Name && !a.Secret {
						next[a.Name] = args[a.Name]
					}
				}
			}
		}
	}
	out["next_tool"], out["next_args"] = read.Name, next
	switch mu.Kind {
	case "create":
		out["status"] = "created"
	case "update":
		out["status"] = "updated"
	case "action":
		out["status"] = "accepted"
	case "delete":
		// A read cannot distinguish deletion from revoked access.
		out["status"] = "deletion_requested"
	}
	if a := m.embedded[mod.Group]; a != nil {
		if hint := a.hint(op); hint != "" {
			out["hint"] = hint
		}
	}
	if reflected(out, result.token, secrets) {
		return failureReply(clerrors.CodeAPIError, mu.unknownOutcome())
	}
	return moduleAnswer(mod, result.token, out)
}

// A name match never proves that a previous create succeeded. Check the
// provider's scoped search before consent and again when confirming. A
// truncated result cannot prove the name was free.
func (m *mount) checkName(ctx context.Context, mod Module, op Operation, args map[string]any) error {
	name, _ := args["name"].(string)
	if m.embedded == nil || op.Mutation.Kind != "create" || name == "" {
		return nil
	}
	read := mod.listFor(op.ObjectKind)
	if read.Profile != listProfile || read.ObjectKind != op.ObjectKind {
		return errBinding
	}
	input := map[string]any{"project_id": args["project_id"]}
	for _, arg := range read.Args {
		if arg.Name == "search" && arg.MaxLength != nil {
			chars := []rune(name)
			input[arg.Name] = string(chars[:min(len(chars), *arg.MaxLength)])
		}
	}
	result, err := m.exchange(ctx, mod, read, input, op.secrets(args), readBudget, nil)
	if err != nil {
		return failureError(mod, result.token, err)
	}
	page, _ := result.out["module_answer"].(map[string]any)
	items, ok := page["items"].([]any)
	if !ok {
		return failureError(mod, result.token, errIdentity)
	}
	for _, item := range items {
		row, _ := item.(map[string]any)
		existing, _ := row["name"].(string)
		if strings.EqualFold(existing, name) {
			return clerrors.New(clerrors.CodeUsage, i18n.T("An object with this name already exists", "Объект с таким именем уже существует"), "")
		}
	}
	if page["next_page_token"] != nil {
		return clerrors.New(clerrors.CodeUsage, i18n.T("Cannot verify the name on a partial page. Choose a more specific name.", "Не удалось проверить имя по неполной странице. Выберите более точное имя."), "")
	}
	return nil
}
