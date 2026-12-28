// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"regexp"
	"slices"
	"strings"

	"github.com/shatim-ops/evo-cli/internal/secretsent"
)

// This is the closed subset of adapter/2 used by the embedded packs.
// All selectors are named fields. No general expression language, URL
// substitution, credential source or caller-supplied header is supported.
type adapterBinding struct {
	Schema   string `json:"schema"`
	Module   string `json:"module"`
	Upstream struct {
		BaseURL    string `json:"base_url"`
		Credential string `json:"credential"`
	} `json:"upstream"`
	Operations []adapterRoute `json:"operations"`
}

type adapterRoute struct {
	Name      string            `json:"name"`
	Guard     string            `json:"guard"`
	GuardArg  string            `json:"guard_arg"`
	Preflight *ParentPreflight  `json:"preflight"`
	NoRefs    bool              `json:"no_external_refs"`
	Hint      *Text             `json:"hint"`
	State     *adapterState     `json:"state"`
	Request   adapterRequest    `json:"request"`
	Response  adapterResponse   `json:"response"`
	Rejected  map[string]string `json:"rejected"`
}

type adapterState struct {
	Field     string            `json:"field"`
	AlsoCheck string            `json:"also_check"`
	AlsoAllow []string          `json:"also_allow"`
	Already   map[string]string `json:"already"`
	Reject    []string          `json:"reject"`
	Allow     []string          `json:"allow"`
	Message   Text              `json:"message"`
}

func (s adapterState) valid(get Operation, kind string) bool {
	hasField := func(name string) bool {
		return slices.ContainsFunc(get.Fields, func(f Field) bool { return f.Name == name && f.Type == "string" })
	}
	for key, status := range s.Already {
		validStatus := kind == "delete" && status == "already_deleting" || kind == "action" && status == "already_stopped"
		if !validStatus || key == "" || key != strings.ToLower(strings.TrimSpace(key)) ||
			slices.Contains(s.Allow, key) || slices.Contains(s.Reject, key) {
			return false
		}
	}
	return len(s.Reject)+len(s.Allow)+len(s.Already) > 0 && (len(s.Reject) == 0 || len(s.Allow) == 0) &&
		s.Message.valid(256, 512) && hasField(s.Field) &&
		(s.AlsoCheck == "") == (len(s.AlsoAllow) == 0) &&
		(s.AlsoCheck == "" || s.AlsoCheck != s.Field && hasField(s.AlsoCheck))
}

type adapterSource struct {
	Arg   string `json:"arg"`
	Const string `json:"const"`
}

type adapterRequest struct {
	Method        string                   `json:"method"`
	Path          string                   `json:"path"`
	Query         map[string]adapterSource `json:"query"`
	Body          map[string]adapterSource `json:"body"`
	AttemptHeader string                   `json:"attempt_header"`
	Timeout       int                      `json:"timeout_ms"`
	Page          *adapterPagination       `json:"page"`
}

type adapterPagination struct {
	Mode   string `json:"mode"`
	Limit  string `json:"limit"`
	Offset string `json:"offset"`
	Total  string `json:"total"`
	Cursor string `json:"cursor"`
	Next   string `json:"next"`
}

type adapterResponse struct {
	Success []int             `json:"success"`
	Fields  map[string]string `json:"fields"`
	Items   string            `json:"items"`
	Empty   bool              `json:"empty"`
	Assert  map[string]string `json:"assert_equals"`
	Require []struct {
		Field    string `json:"field"`
		Equals   string `json:"equals"`
		Required string `json:"required"`
	} `json:"required_if"`
	Project adapterProject `json:"project"`
}

type adapterProject struct {
	Kind       string `json:"kind"`
	Path       string `json:"path"`
	PrefixPath string `json:"prefix_path,omitempty"`
	Link       string `json:"link"`
	Lookup     string `json:"lookup"`
	EmbeddedID string `json:"embedded_id"`
	// A prefix proof must omit this parent option, even when false.
	ZeroForGuardedParent *bool `json:"zero_for_guarded_parent,omitempty"`
}

func (p adapterProject) allowsZero() bool {
	return p.ZeroForGuardedParent != nil && *p.ZeroForGuardedParent
}

var selector = regexp.MustCompile(`^(/[a-zA-Z][a-zA-Z0-9_]*){1,8}$`)

func (r adapterRoute) valid(ops map[string]Operation) bool {
	op, ok := ops[r.Name]
	if !ok || !r.Request.valid(op) || !r.Response.valid(op, r.Guard != "") {
		return false
	}
	if name := r.Response.Project.Lookup; name != "" {
		if ops[name].Profile != getProfile || ops[name].ProjectProof != "object" {
			return false
		}
	}
	for code, why := range r.Rejected {
		if op.Mutation == nil || !(why == "invalid" && (code == "400" || code == "422") || why == "conflict" && code == "409" || why == "forbidden" && code == "403" && r.NoRefs) {
			return false
		}
	}
	if r.Hint != nil && (op.Mutation == nil || op.Mutation.Kind != "action" || op.Mutation.ReadAfter == "" || !r.Hint.valid(256, 512)) {
		return false
	}
	get := ops[r.Guard]
	if r.State != nil && (op.Mutation == nil || !r.State.valid(get, op.Mutation.Kind)) {
		return false
	}
	if mu := op.Mutation; mu != nil && mu.Kind == "create" {
		if r.Guard != "" || r.GuardArg != "" || (r.Preflight == nil) != r.NoRefs {
			return false
		}
		if p := r.Preflight; p != nil {
			return slices.ContainsFunc(op.Args, func(a Argument) bool { return a.Name == p.Arg && a.Required && a.Format == "uuid" })
		}
		return !slices.ContainsFunc(op.Args, func(a Argument) bool { return a.Ref != "" || strings.HasSuffix(a.Name, "_id") })
	}
	if p := r.Response.Project; p.allowsZero() && (p.EmbeddedID != "/"+r.GuardArg || p.Link != "/"+get.ObjectKind+"/id") {
		return false
	}
	if r.NoRefs || r.Preflight != nil {
		return false
	}
	if op.Mutation != nil {
		return r.GuardArg == "" && get.Profile == getProfile && get.Name == op.Mutation.PreflightGet
	}
	if r.Guard == "" {
		return r.GuardArg == ""
	}
	return op.Profile == listProfile && op.ProjectProof == "parent" && get.Profile == getProfile && get.ProjectProof == "object" &&
		slices.ContainsFunc(op.Args, func(a Argument) bool { return a.Name == r.GuardArg && a.Required && a.Ref == get.Name })
}

func (r adapterRequest) valid(op Operation) bool {
	if op.Mutation == nil {
		if r.Method != "GET" || r.Body != nil || r.Timeout != 0 || r.AttemptHeader != "" {
			return false
		}
	} else {
		if r.AttemptHeader != "X-Request-Id" || r.Timeout < 1 || r.Timeout > 9000 {
			return false
		}
		switch op.Mutation.Kind {
		case "create", "action":
			if r.Method != "POST" {
				return false
			}
		case "delete":
			if r.Method != "DELETE" || r.Body != nil {
				return false
			}
		case "update":
			if r.Method != "PATCH" {
				return false
			}
		default:
			return false
		}
	}
	schema := op.ProviderInputSchema()
	used := map[string]bool{}
	if !strings.HasPrefix(r.Path, "/") {
		return false
	}
	for seg := range strings.SplitSeq(r.Path[1:], "/") {
		if upstreamName.MatchString(seg) {
			continue
		}
		key := strings.TrimSuffix(strings.TrimPrefix(seg, "{"), "}")
		if seg != "{"+key+"}" || used[key] || schema.Properties[key].Format != "uuid" || !slices.Contains(schema.Required, key) {
			return false
		}
		used[key] = true
	}
	if op.Profile == getProfile && !used["id"] || op.Mutation != nil && op.Mutation.TargetArg != "" && !used[op.Mutation.TargetArg] {
		return false
	}
	bind := func(src adapterSource) bool {
		if src.Const != "" {
			return src.Arg == "" && (op.Mutation == nil || strings.Contains(op.Mutation.Effects.EN, src.Const) && strings.Contains(op.Mutation.Effects.RU, src.Const))
		}
		p, ok := schema.Properties[src.Arg]
		if !ok || p.secret || src.Arg == "limit" || src.Arg == "page_token" || p.Type != "string" && p.Type != "integer" {
			return false
		}
		used[src.Arg] = true
		return true
	}
	for key, src := range r.Query {
		if !upstreamName.MatchString(key) || !bind(src) {
			return false
		}
	}
	for path, src := range r.Body {
		if !strings.HasPrefix(path, "/") || !fieldName.MatchString(path[1:]) || !bind(src) {
			return false
		}
	}
	if !used["project_id"] || (r.Page != nil) != (op.Profile == listProfile) {
		return false
	}
	for _, arg := range op.Args {
		if !used[arg.Name] {
			return false
		}
	}
	if p := r.Page; p != nil {
		free := func(k string) bool { _, bound := r.Query[k]; return !bound && upstreamName.MatchString(k) }
		if !free(p.Limit) {
			return false
		}
		switch p.Mode {
		case "offset":
			return free(p.Offset) && p.Offset != p.Limit && selector.MatchString(p.Total) && p.Cursor == "" && p.Next == ""
		case "cursor":
			return free(p.Cursor) && p.Cursor != p.Limit && selector.MatchString(p.Next) && p.Offset == "" && p.Total == ""
		default:
			return false
		}
	}
	return true
}

func (p adapterProject) valid(op Operation, guarded, empty bool) bool {
	if p.Kind != op.ProjectProof || p.Kind != "object" && p.Kind != "parent" {
		return false
	}
	// With no response body the guard is the only possible proof.
	if empty {
		return guarded && p == (adapterProject{Kind: p.Kind})
	}
	if p.Kind == "object" {
		if p.Link != "" || p.EmbeddedID != "" || p.Lookup != "" || p.ZeroForGuardedParent != nil {
			return false
		}
		if p.PrefixPath != "" {
			return p.Path == "" && selector.MatchString(p.PrefixPath)
		}
		return selector.MatchString(p.Path)
	}
	if p.PrefixPath != "" || p.Lookup == "" && !guarded {
		return false
	}
	if p.Link == "" && (op.Profile == listProfile || p.EmbeddedID != "") {
		return false
	}
	if p.Lookup != "" && (op.Profile != getProfile || p.Link == "" || p.Path == "") {
		return false
	}
	for _, path := range []string{p.Path, p.Link, p.EmbeddedID} {
		if path != "" && !selector.MatchString(path) {
			return false
		}
	}
	if p.allowsZero() {
		parent, ok := strings.CutSuffix(p.Path, "/project_id")
		return ok && op.Profile == listProfile && guarded && p.Lookup == "" &&
			strings.Count(parent, "/") == 1 && p.Link == parent+"/id" && p.EmbeddedID == parent+"_id"
	}
	return true
}

func (r adapterResponse) valid(op Operation, guarded bool) bool {
	if len(r.Success) == 0 || r.Empty != (op.Mutation != nil && op.Mutation.ResultMode == "empty") {
		return false
	}
	if !r.Project.valid(op, guarded, r.Empty) {
		return false
	}
	for _, code := range r.Success {
		if code != 200 && !(code == 201 && op.Mutation != nil && op.Mutation.Kind == "create") && !(code == 204 && r.Empty) {
			return false
		}
	}
	if (op.Profile == listProfile) != (r.Items != "") || r.Items != "" && !selector.MatchString(r.Items) {
		return false
	}
	if r.Empty {
		return len(r.Fields)+len(r.Assert)+len(r.Require) == 0
	}
	shape := op.ProviderOutputSchema()
	if op.Profile == listProfile {
		shape = *shape.Properties["items"].ObjectItems
	}
	if len(r.Fields) != len(shape.Properties)-1 || r.Fields["id"] == "" {
		return false
	}
	for name, path := range r.Fields {
		if name == "project_id" || shape.Properties[name].Type == "" || !selector.MatchString(path) {
			return false
		}
		for key := range strings.SplitSeq(path[1:], "/") {
			if secretsent.HasRoot(key) {
				return false
			}
		}
	}
	for path := range r.Assert {
		if !selector.MatchString(path) {
			return false
		}
	}
	for _, cond := range r.Require {
		if r.Fields[cond.Field] == "" || r.Fields[cond.Required] == "" || cond.Equals == "" {
			return false
		}
	}
	return true
}
