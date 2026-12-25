// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"context"
	"time"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/tools"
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
	if name == "" {
		// Even without a parent, do not ask for consent to a stale declaration
		// or a module host forbidden by the active profile token source.
		current, _, err := m.admitted(mod)
		if err != nil {
			return nil, failureError(mod, "", err)
		}
		switch m.tokens.(type) {
		case ProfileTokenSource, *ProfileTokenSource:
			if !isPlatformHost(current.Endpoint) {
				return nil, failureError(mod, "", errProfileHost)
			}
		}
		return nil, nil
	}
	read := mod.operation(name)
	input := map[string]any{"project_id": args["project_id"], "id": args[arg]}
	result, err := m.exchange(ctx, mod, read, input, op.secrets(args), readBudget, nil)
	if err != nil {
		return nil, failureError(mod, result.token, err)
	}
	return result.out["module_answer"].(map[string]any), nil
}

func (mu Mutation) unknownOutcome() string {
	return i18n.Tf("Outcome unknown. Check with %s. Do not retry blindly.", "Исход неизвестен. Проверьте через %s. Не повторяйте вслепую.", mu.readAfter())
}

func (m *mount) send(ctx context.Context, mod Module, op Operation, args map[string]any, begin func() error) (string, bool) {
	secrets := op.secrets(args)
	result, err := m.exchange(ctx, mod, op, args, secrets, mutationBudget, begin)
	if err != nil {
		ce := failureError(mod, result.token, err)
		if result.sent {
			switch err {
			case errRefused:
				return tools.ExternalRefusal(ce.Message), true
			case errAbsent, errForbidden, errRate:
			// Only an explicit rejection can retire a failed attempt.
			default:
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
	// The mutation has already succeeded. The follow-up gets its own
	// session and deadline, and cannot turn success into a retry.
	_, check := m.exchange(ctx, mod, read, next, secrets, readBudget, nil)
	switch mu.Kind {
	case "create":
		out["status"] = "created"
	case "update":
		out["status"] = "updated"
	case "action":
		out["status"] = "accepted"
	case "delete":
		out["status"] = "deletion_requested"
		if check == errAbsent && read.Profile == getProfile && read.ObjectKind == op.ObjectKind {
			out["status"] = "deleted"
			delete(out, "next_tool")
			delete(out, "next_args")
		}
	}
	if reflected(out, result.token, secrets) {
		return failureReply(clerrors.CodeAPIError, mu.unknownOutcome())
	}
	return moduleAnswer(mod, result.token, out)
}
