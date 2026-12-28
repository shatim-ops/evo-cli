// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"context"
	"crypto/sha256"
	"fmt"
	"slices"
	"strings"
	"sync"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
)

// Only the six compiled-in documents can construct a REST adapter. External
// catalogs never supply a route, a request template or a response selector.
type adapterPlan struct {
	mod    Module
	routes map[string]adapterRoute
	ops    map[string]Operation
}

// Cache only immutable data. A registry gets its own transport, and no
// profile, caller credential or permission is retained between calls.
var adapterPlans = sync.OnceValues(compileAdapters)

func compileAdapters() (map[string]adapterPlan, error) {
	plans := map[string]adapterPlan{}
	for _, group := range embeddedGroups() {
		dir := "packs/" + group + "/"
		manifest, err := packFiles.ReadFile(dir + "manifest.json")
		if err != nil {
			return nil, errManifest
		}
		routes, err := packFiles.ReadFile(dir + "adapter.json")
		if err != nil {
			return nil, errBinding
		}
		a, err := compileAdapter(group, manifest, routes)
		if err != nil {
			return nil, fmt.Errorf(i18n.T("embedded module %s: %w", "встроенный модуль %s: %w"), group, err)
		}
		plans[group] = a
	}
	// Cross-module preflights can only name an embedded, project-proving GET.
	for _, a := range plans {
		for _, r := range a.routes {
			if p := r.Preflight; p != nil {
				group, _, _ := strings.Cut(p.Operation, "_")
				target := plans[group].mod.operation(p.Operation)
				if target.Profile != getProfile || target.ProjectProof != "object" || target.ID.Format != "uuid" {
					return nil, errBinding
				}
			}
		}
	}
	return plans, nil
}

func compileAdapter(group string, manifest, routes []byte) (adapterPlan, error) {
	var m Manifest
	if decode(manifest, &m) != nil || m.Module != group || m.Group != group || m.Auth != "profile" || !isPlatformHost(m.Endpoint) {
		return adapterPlan{}, errManifest
	}
	if err := m.validateEmbedded(); err != nil {
		return adapterPlan{}, err
	}
	var b adapterBinding
	if decode(routes, &b) != nil || b.Schema != "adapter/2" || b.Module != group || b.Upstream.BaseURL != m.Endpoint || b.Upstream.Credential != "caller_bearer" || len(b.Operations) != len(m.Tools) {
		return adapterPlan{}, errBinding
	}
	a := adapterPlan{
		mod:    Module{Manifest: m, ManifestSHA256: fmt.Sprintf("%x", sha256.Sum256(manifest))},
		routes: map[string]adapterRoute{}, ops: map[string]Operation{},
	}
	for _, op := range m.Tools {
		a.ops[op.UpstreamName] = op
	}
	for _, r := range b.Operations {
		if _, dup := a.routes[r.Name]; dup || !r.valid(a.ops) {
			return adapterPlan{}, fmt.Errorf(i18n.T("operation %s: %w", "операция %s: %w"), r.Name, errBinding)
		}
		a.routes[r.Name] = r
	}
	for _, op := range m.Tools {
		if op.Mutation == nil {
			continue
		}
		list, err := a.recoveryList(op)
		if err != nil {
			return adapterPlan{}, err
		}
		op.Mutation.recoveryList = list
	}
	return a, nil
}

func (a *adapter) preflight(op Operation) (string, string) {
	if p := a.routes[op.UpstreamName].Preflight; p != nil {
		return p.Operation, p.Arg
	}
	return "", ""
}

func (a *adapter) hint(op Operation) string {
	if h := a.routes[op.UpstreamName].Hint; h != nil {
		return i18n.T(h.EN, h.RU)
	}
	return ""
}

// A lost response hides the new ID. Creates can be checked in the
// object's own list. For a child action we know only its parent, so
// use the list guarded by the same parent GET as the action. Never
// guess between lists or require an argument the caller does not have.
func (a *adapterPlan) recoveryList(op Operation) (string, error) {
	mu := op.Mutation
	if mu.Kind != "create" && mu.ResultObjectKind == "" {
		return "", nil
	}
	guard := a.routes[op.UpstreamName].Guard
	var name string
	for _, read := range a.mod.Tools {
		if read.Profile != listProfile || guard == "" && read.ObjectKind != op.ObjectKind {
			continue
		}
		route := a.routes[read.UpstreamName]
		if route.Guard != guard || slices.ContainsFunc(read.Args, func(arg Argument) bool {
			return arg.Required && arg.Name != route.GuardArg
		}) {
			continue
		}
		if name != "" {
			return "", errBinding
		}
		name = read.Name
	}
	if name == "" {
		return "", errBinding
	}
	return name, nil
}

func (a *adapter) already(op Operation, proof map[string]any) string {
	if rule := a.routes[op.UpstreamName].State; rule != nil {
		state, _ := proof[rule.Field].(string)
		return rule.Already[strings.ToLower(strings.TrimSpace(state))]
	}
	return ""
}

// The same status rule applies to the consent preview and to the fresh
// guard read immediately preceding dispatch.
func (a *adapter) checkState(op Operation, proof map[string]any) error {
	rule := a.routes[op.UpstreamName].State
	if rule == nil || a.already(op, proof) != "" {
		return nil
	}
	stateOf := func(field string) string {
		state, _ := proof[field].(string)
		return strings.ToLower(strings.TrimSpace(state))
	}
	state := stateOf(rule.Field)
	refused := state == "" || slices.Contains(rule.Reject, state) || len(rule.Allow) > 0 && !slices.Contains(rule.Allow, state)
	if rule.AlsoCheck != "" && proof[rule.AlsoCheck] != nil {
		refused = refused || !slices.Contains(rule.AlsoAllow, stateOf(rule.AlsoCheck))
	}
	if refused {
		return clerrors.New(clerrors.CodeUsage, i18n.T(rule.Message.EN, rule.Message.RU), "")
	}
	return nil
}

func (a *adapter) invoke(ctx context.Context, op Operation, args map[string]any, token string, pageKey [16]byte, begin func() error) (map[string]any, bool, error) {
	actual, ok := a.ops[op.UpstreamName]
	if !ok || actual.Name != op.Name || actual.Profile != op.Profile || (op.Profile == mutationProfile) != (begin != nil) {
		return nil, false, errOperation
	}
	op = actual
	project, _ := args["project_id"].(string)
	if !projectscope.IsNonZeroUUID(project) || op.ProviderInputSchema().Validate(args) != nil {
		return nil, false, errObject
	}
	r := a.routes[op.UpstreamName]
	call := adapterCall{adapter: a, op: op, route: r, args: args, project: project, token: token}
	if r.Request.Page != nil {
		if err := call.page.init(a.mod, op, *r.Request.Page, args, pageKey); err != nil {
			return nil, false, err
		}
	}
	if r.Guard != "" {
		arg := r.GuardArg
		if op.Mutation != nil {
			arg = op.Mutation.TargetArg
		}
		id, _ := args[arg].(string)
		guard, err := call.lookup(ctx, r.Guard, id)
		if err != nil {
			return nil, false, err
		}
		if err := a.checkState(op, guard); err != nil {
			return nil, false, err
		}
		// Consent for an earlier state never authorizes a repeat after
		// a concurrent actor has reached the requested state.
		if a.already(op, guard) != "" {
			return nil, false, clerrors.New(clerrors.CodeUsage, i18n.T("The object state changed. Read it again.", "Состояние объекта изменилось. Проверьте его снова."), "")
		}
		call.guard = guard
	}
	return call.execute(ctx, begin)
}

type adapterCall struct {
	*adapter
	op                          Operation
	route                       adapterRoute
	args, guard                 map[string]any
	project, token, provenOwner string
	page                        adapterPage
}

// Guard requests have a separate, strictly read-only call frame. The GET
// projection verifies the original ID and project before returning proof.
func (c *adapterCall) lookup(ctx context.Context, name, id string) (map[string]any, error) {
	op := c.ops[name]
	if op.Profile != getProfile || !projectscope.IsNonZeroUUID(id) {
		return nil, errIdentity
	}
	args := map[string]any{"id": id, "project_id": c.project}
	child := adapterCall{adapter: c.adapter, op: op, route: c.routes[name], args: args, project: c.project, token: c.token}
	out, _, err := child.execute(ctx, nil)
	if err != nil {
		return nil, err
	}
	fields, ok := out["module_answer"].(map[string]any)
	if !ok {
		return nil, errIdentity
	}
	fields["project_id"] = child.provenOwner
	return fields, nil
}
