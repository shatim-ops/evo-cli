// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/secretsent"
)

// Distinguish a missing optional field from a malformed parent. In
// particular, a null object must not trigger a fallback ownership lookup.
func selectField(doc map[string]any, path string) (any, bool) {
	var cur any = doc
	for k := range strings.SplitSeq(strings.TrimPrefix(path, "/"), "/") {
		obj, ok := cur.(map[string]any)
		if !ok {
			return nil, true
		}
		cur, ok = obj[k]
		if !ok {
			return nil, false
		}
	}
	return cur, true
}

func matchesUUID(value any, id string) bool {
	s, ok := value.(string)
	return ok && projectscope.IsNonZeroUUID(s) && strings.EqualFold(s, id)
}

// A qualified name proves ownership only in its original two-segment
// form. Never normalize the path or expose its suffix as project evidence.
func matchesPrefixUUID(value any, project string) (string, bool) {
	s, ok := value.(string)
	if !ok {
		return "", false
	}
	prefix, rest, ok := strings.Cut(s, "/")
	if !ok || !matchesUUID(prefix, project) {
		return "", false
	}
	if rest == "." || rest == ".." || strings.ContainsAny(rest, `/\`) || strings.TrimSpace(rest) != rest || !safeText(rest) {
		return "", false
	}
	return prefix, true
}

func consistentOwner(row map[string]any, project string) bool {
	for _, k := range []string{"project_id", "projectId"} {
		if value, present := row[k]; present && !matchesUUID(value, project) {
			return false
		}
	}
	return true
}

// A parent is established by a verified GET and an exact link. A zero
// placeholder can never prove ownership. Only the explicitly declared
// nested field may omit a redundant proof after a successful guard.
func (c *adapterCall) owner(ctx context.Context, row map[string]any) (string, error) {
	p := c.route.Response.Project
	if !consistentOwner(row, c.project) {
		return "", errIdentity
	}
	if p.PrefixPath != "" {
		value, exists := selectField(row, p.PrefixPath)
		prefix, ok := matchesPrefixUUID(value, c.project)
		if !exists || !ok {
			return "", errIdentity
		}
		return prefix, nil
	}
	var owner string
	if p.Path != "" {
		value, exists := selectField(row, p.Path)
		switch {
		case exists && matchesUUID(value, c.project):
			owner = value.(string)
		case c.guard != nil && p.allowsZero() && (!exists || value == projectscope.NilUUID):
		case !exists && p.Lookup != "":
		default:
			return "", errIdentity
		}
	}
	if p.Link != "" {
		value, _ := selectField(row, p.Link)
		id, _ := value.(string)
		if !projectscope.IsNonZeroUUID(id) || c.guard != nil && !matchesUUID(c.guard["id"], id) {
			return "", errIdentity
		}
		if p.EmbeddedID != "" {
			if other, exists := selectField(row, p.EmbeddedID); exists && !matchesUUID(other, id) {
				return "", errIdentity
			}
		}
		if owner == "" && p.Lookup != "" {
			parent, err := c.lookup(ctx, p.Lookup, id)
			if err != nil {
				return "", err
			}
			owner, _ = parent["project_id"].(string)
		}
	}
	if owner == "" && c.guard != nil {
		owner, _ = c.guard["project_id"].(string)
	}
	if !matchesUUID(owner, c.project) {
		return "", errIdentity
	}
	return owner, nil
}

func (c *adapterCall) projectRow(ctx context.Context, row map[string]any) (map[string]any, error) {
	r := c.route.Response
	owner, err := c.owner(ctx, row)
	if err != nil {
		return nil, err
	}
	for path, want := range r.Assert {
		if got, _ := selectField(row, path); got != want {
			if c.op.Mutation == nil {
				return nil, errAbsent
			}
			return nil, errIdentity
		}
	}
	value, _ := selectField(row, r.Fields["id"])
	id, _ := value.(string)
	if !projectscope.IsNonZeroUUID(id) {
		return nil, errIdentity
	}
	out := map[string]any{"project_id": owner, "id": id}
	fields := c.op.Fields
	if c.op.Item != nil {
		fields = c.op.Item.Fields
	}
	if c.op.Result != nil {
		fields = c.op.Result.Fields
	}
	for _, f := range fields {
		v, exists := selectField(row, r.Fields[f.Name])
		s, isText := v.(string)
		if f.Optional && (!exists || v == nil || isText && f.Type == "string" && strings.TrimSpace(s) == "") {
			continue
		}
		if isText && (!safeText(s) || secretsent.HasURLUserinfo(s)) {
			return nil, errObject
		}
		if f.Type == "integer" {
			n, ok := integer(v)
			if !ok || n < -maxSafeInteger || n > maxSafeInteger {
				return nil, errObject
			}
		}
		out[f.Name] = v
	}
	for _, cond := range r.Require {
		if out[cond.Field] == cond.Equals && out[cond.Required] == nil {
			return nil, errObject
		}
	}
	return out, nil
}

func (c *adapterCall) projectPage(ctx context.Context, doc map[string]any) (map[string]any, error) {
	raw, _ := selectField(doc, c.route.Response.Items)
	rows, ok := raw.([]any)
	if !ok || !consistentOwner(doc, c.project) {
		return nil, errIdentity
	}
	next, err := c.page.next(doc, len(rows))
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, len(rows))
	for _, v := range rows {
		row, ok := v.(map[string]any)
		if !ok {
			return nil, errObject
		}
		item, err := c.projectRow(ctx, row)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	out := map[string]any{"project_id": c.project, "items": items}
	if next != "" {
		out["next_page_token"] = next
	}
	return out, nil
}

// The shared projector enforces the full output schema, rejects duplicate
// IDs and wrong targets and wraps only checked fields as untrusted data.
func (c *adapterCall) projectOutput(ctx context.Context, doc map[string]any) (map[string]any, error) {
	var data map[string]any
	var err error
	switch {
	case c.route.Response.Empty:
		data = map[string]any{"project_id": c.guard["project_id"]}
	case c.op.Profile == listProfile:
		data, err = c.projectPage(ctx, doc)
	default:
		data, err = c.projectRow(ctx, doc)
	}
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return nil, errObject
	}
	out, err := c.op.projectResult(c.args, objectMap{"structuredContent": raw})
	if err != nil {
		return nil, err
	}
	if reflected(out, c.token, nil) {
		return nil, errProvider
	}
	if c.op.Profile == getProfile {
		c.provenOwner = data["project_id"].(string)
	}
	return out, nil
}
