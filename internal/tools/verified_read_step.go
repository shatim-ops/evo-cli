// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
)

type stepAvailabilityKey struct{}

// WithStepAvailability carries the transport's argument-dependent restrictions
// through nested calls. Registry.served covers the published tool set.
func WithStepAvailability(ctx context.Context, available func(Tool, map[string]any) bool) context.Context {
	return context.WithValue(ctx, stepAvailabilityKey{}, available)
}

// VerifiedReadStep holds the exact arguments checked before following or
// publishing a read. Its zero value removes any earlier suggestion.
type VerifiedReadStep struct {
	tool     Tool
	args     map[string]any
	rejected string // the original suggestion may appear only in the prose
}

func removeSuggestion(out map[string]any, name string) {
	if name == "" {
		return
	}
	for _, key := range []string{"next", "hint", "note", "resource_status_note", "warning", "message", "error"} {
		value, _ := out[key].(string)
		if !strings.Contains(value, name) {
			continue
		}
		switch key {
		case "message", "error":
			// Keep the original question, price and diagnostic. Only the
			// reference to a tool that cannot be called is obsolete.
			label := i18n.T("an unavailable tool", "недоступный инструмент")
			if name == "list_floating_ips" {
				label = i18n.T("the floating IP list", "список плавающих IP")
			}
			out[key] = strings.ReplaceAll(value, name, label)
		default:
			delete(out, key)
		}
	}
}

func (s VerifiedReadStep) put(out map[string]any) {
	old := stringArg(out, "next_tool")
	if s.rejected != old {
		removeSuggestion(out, s.rejected)
	}
	if old != "" && old != s.tool.Name {
		delete(out, "next")
		if old == "deploy" || old == "deploy_apply" {
			args, _ := out["next_args"].(map[string]any)
			removeSuggestion(out, stringArg(args, "compose_file"))
		}
		removeSuggestion(out, old)
		if s.tool.Name != "" {
			out["next"] = i18n.Tf("Check the resource with %s and next_args.", "Проверьте ресурс через %s с next_args.", s.tool.Name)
		}
	}
	if s.tool.Name != "" {
		out["next_tool"], out["next_args"] = s.tool.Name, s.args
		return
	}
	delete(out, "next_tool")
	delete(out, "next_args")
	fields, ok := out["_untrusted"].([]string)
	if !ok {
		fields = stringList(out["_untrusted"])
	}
	if slices.Contains(fields, "next_args") {
		fields = slices.DeleteFunc(fields, func(k string) bool { return k == "next_args" })
		if len(fields) == 0 {
			delete(out, "_untrusted")
		} else {
			out["_untrusted"] = fields
		}
	}
}

func operationRead(t Tool) bool {
	return slices.ContainsFunc(t.Decl.IDArgs, func(a idArg) bool { return a.kind == kindOperation })
}

// Use the very same ownership check as a real poll. The scratch call
// receives any admitted project and upgrade metadata. No owner is registered.
func (r *Registry) canReadOperation(ctx context.Context, group, id string) bool {
	if !r.projectBound {
		return true
	}
	ctx, cancel := context.WithTimeout(httpretry.Once(ctx), goingOnLimit)
	defer cancel()
	c := &ownerCall{r: r, group: group, pin: callAuthPinOf(ctx)}
	return kindOperation.check(ctx, c, kindOperation, id) == nil
}

// Construct a new read using only parent IDs and selectors. Never forward
// the write's body or an unverified operation ID to the fallback.
func (r *Registry) resourceReadStep(ctx context.Context, source string, call map[string]any) VerifiedReadStep {
	from, ok := r.Lookup(source)
	if !ok {
		return VerifiedReadStep{}
	}
	d := from.Decl
	c := d.Created
	if d.Delete.arg != "" {
		for _, tool := range r.tools {
			made := tool.Decl.Created
			if made.delete == source && made.list != "" {
				c = made
				break
			}
		}
	}
	if c.list != "" {
		if args, ok := listArgsFromCall(c, call, ""); ok {
			if args == nil {
				args = map[string]any{}
			}
			if source == "cert_issue_le" && stringArg(call, "name") != "" {
				args = map[string]any{"name": stringArg(call, "name")}
			}
			if step := r.resourceStep(ctx, source, call, c.list, args); step.tool.Name != "" {
				return step
			}
		}
	}
	read := firstNonEmptyStr(c.read, d.changeRule().read)
	if base, ok := strings.CutSuffix(source, "_delete"); ok && d.Delete.arg != "" {
		read = base + "_get"
	}
	if spec, ok := k8sUpgradeTargetOf(source); ok {
		read = spec.readTool
	}
	if d.Embedded && d.Op != nil {
		read = d.Op.RecoveryRead()
	}
	switch source {
	case "k8s_nodepool_scale":
		if step := r.resourceStep(ctx, source, call, "k8s_nodepool_get", nil); step.tool.Name != "" {
			return step
		}
		read = "k8s_nodepools"
	case "dns_zone_unlink":
		if step := r.resourceStep(ctx, source, call, "dns_zone_get", map[string]any{"id": call["zone_id"]}); step.tool.Name != "" {
			return step
		}
		read = "dns_zones"
	case "k8s_add_addon":
		read = "k8s_get"
	case "vm_resize":
		read = "vm_get"
	case "cert_renew":
		return r.resourceStep(ctx, source, call, "cert_get", map[string]any{"id": call["certificate_id"]})
	}
	return r.resourceStep(ctx, source, call, read, nil)
}

func (r *Registry) resourceStep(ctx context.Context, source string, call map[string]any, read string, args map[string]any) VerifiedReadStep {
	t, ok := r.Lookup(read)
	if !ok || operationRead(t) {
		return VerifiedReadStep{}
	}
	props, _ := t.InputSchema["properties"].(map[string]any)
	if args == nil {
		// A write's name identifies its target, not a filter on the collection
		// used for recovery (a VM and its floating IP can have different names).
		from, _ := r.Lookup(source)
		if c := from.Decl.Created; c.list == read {
			args, ok = listArgsFromCall(c, call, "")
			if !ok {
				return VerifiedReadStep{}
			}
		}
		if args == nil {
			args = map[string]any{}
			required, _ := t.InputSchema["required"].([]string)
			for _, key := range []string{"id", "name", "path", "vm_id", "disk_id", "image_id", "cluster_id", "nodepool_id", "backup_id", "record_id", "zone_id", "vpc_id"} {
				if stringArg(call, key) != "" && (slices.Contains(required, key) ||
					slices.ContainsFunc(t.Decl.RequiredOneOf, func(group []string) bool { return slices.Contains(group, key) })) {
					args[key] = call[key]
				}
			}
		}
		if t.Group == "dns" && props["type"] != nil && stringArg(call, "type") != "" {
			args["type"] = call["type"]
		}
	}
	if t.Decl.Embedded && stringArg(call, "id") != "" {
		for _, parent := range []string{"app_id", "pipeline_id"} {
			if props[parent] != nil {
				args[parent] = call["id"]
			}
		}
	}
	if props["project_id"] != nil && stringArg(call, "project_id") != "" {
		args["project_id"] = call["project_id"]
	}
	return r.verifiedReadStep(ctx, source, call, read, args)
}

// WithResourceRead adds a read to a refusal without invoking a handler.
func (r *Registry) WithResourceRead(ctx context.Context, source string, args map[string]any, text string) string {
	step := r.resourceReadStep(ctx, source, args)
	var out map[string]any
	if step.tool.Name == "" || json.Unmarshal([]byte(text), &out) != nil || out == nil {
		return text
	}
	step.put(out)
	cloudText(out, "next_args")
	return toJSON(out)
}

// A freshly submitted operation is recorded after the handler returns.
// The bound registry finalizes its proposed read after recording ownership.
type pendingOperationKey struct{}
type pendingOperation struct {
	tool string
	sent bool
}

type operationSourceKey struct{}
type operationSource struct {
	name string
	args map[string]any
}

func (r *Registry) freshOperationStep(ctx context.Context, out map[string]any, op, id string) {
	args := map[string]any{"operation_id": id, "wait_seconds": opWaitMaxSeconds}
	nextStep(out, op, args)
	if ctx.Value(pendingOperationKey{}) != nil {
		if t, ok := r.Lookup(op); ok && r.stepServed(ctx, t, args) {
			return
		}
	}
	source, _ := ctx.Value(operationSourceKey{}).(operationSource)
	r.verifiedReadStep(ctx, firstNonEmptyStr(source.name, op), source.args, op, args).put(out)
}

// VerifyReadAnswer checks reads proposed by service handlers after the
// operation owner has been recorded. Independent consent workflows (such
// as attaching a newly created disk) are not read continuations.
func (r *Registry) VerifyReadAnswer(ctx context.Context, source string, call map[string]any, text string) string {
	if !strings.Contains(text, `"next_tool"`) && !strings.Contains(text, `"read_tool"`) &&
		!strings.Contains(text, `"going_on"`) && !strings.Contains(text, "k8s_kubectl") && !strings.Contains(text, "k8s_nodepools") {
		return text
	}
	var out map[string]any
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	if decoder.Decode(&out) != nil || out == nil || strings.TrimSpace(text[decoder.InputOffset():]) != "" {
		return text
	}
	next := stringArg(out, "next_tool")
	if next != "" && !r.liveModuleFollowUp(ctx, source, call, out, next) {
		r.answerStep(ctx, source, call, out, next).put(out)
	}
	interrupted, _ := out["interrupted"].(map[string]any)
	ongoing, _ := out["going_on"].(map[string]any)
	for _, ref := range []struct {
		fields      map[string]any
		key         string
		interrupted bool
	}{{out, "read_tool", false}, {interrupted, "read_tool", true}, {ongoing, "read", false}} {
		read := stringArg(ref.fields, ref.key)
		if read == "" || read == stringArg(out, "next_tool") {
			continue
		}
		if ref.interrupted {
			// A directory module may name a manual check without supplying
			// arguments. Never turn this reference into an automatic step.
			if op, t, ok := r.directoryModuleRead(source, read); ok && read == op.RecoveryRead() && r.readStepServed(ctx, t, nil) {
				continue
			}
		}
		step := r.resourceStep(ctx, source, call, read, nil)
		if read == next || step.tool.Name == "" {
			delete(ref.fields, ref.key)
			removeSuggestion(out, read)
		} else if out["next_tool"] == nil {
			step.put(out)
			cloudText(out, "next_args")
		}
	}
	// A second read may appear only in the prose of a Kubernetes answer.
	for _, name := range []string{"k8s_nodepools", "k8s_kubectl"} {
		if strings.Contains(text, name) && name != stringArg(out, "next_tool") {
			tool, _ := r.Lookup(name)
			if !r.stepAvailable(ctx, tool, map[string]any{"args": "get pods"}) {
				removeSuggestion(out, name)
			}
		}
	}
	return toJSON(out)
}

func (r *Registry) answerStep(ctx context.Context, source string, call, out map[string]any, next string) VerifiedReadStep {
	raw, _ := out["next_args"].(map[string]any)
	t, found := r.Lookup(next)
	if found && t.Mutating {
		if liveWriteStep(source, next, out) {
			if !r.readOnly && r.stepServed(ctx, t, raw) {
				return VerifiedReadStep{tool: t, args: raw}
			}
			if next == "vm_start" && (source == "deploy" || source == "logs") {
				// The engine selected the deployment. Neither call takes a VM ID.
				id := firstNonEmptyStr(stringArg(raw, "vm_id"), stringArg(out, "vm_id"))
				return r.liveCardStep(ctx, "vm_get", map[string]any{"vm_id": id})
			}
		}
		if next != "k8s_kubectl" && next != "k8s_helm" && out["reason"] != nil && out["repeat_of"] == nil {
			return r.resourceReadStep(ctx, source, call)
		}
	}
	step := r.verifiedReadStep(ctx, source, call, next, raw)
	if step.tool.Name == "" && liveResourceCard(source, next) {
		return r.liveCardStep(ctx, next, raw)
	}
	return step
}

// Directory module hints are for the caller only. They never authorize
// an automatic receipt read.
func (r *Registry) directoryModuleRead(source, next string) (*ExternalOp, Tool, bool) {
	from, ok := r.Lookup(source)
	op := from.Decl.Op
	if r.readOnly || !ok || !from.Mutating || !from.Decl.External || from.Decl.Embedded || op == nil || op.Kind != "mutation" {
		return nil, Tool{}, false
	}
	t, ok := r.Lookup(next)
	read := t.Decl.Op
	if !ok || !t.Decl.External || t.Decl.Embedded || t.Mutating || read == nil || (read.Kind != "get" && read.Kind != "list") ||
		read.Module != op.Module || read.ManifestSHA256 != op.ManifestSHA256 || t.Group != from.Group {
		return nil, Tool{}, false
	}
	return op, t, true
}

func (r *Registry) liveModuleFollowUp(ctx context.Context, source string, call, out map[string]any, next string) bool {
	if out["module_answer"] == nil {
		return false
	}
	op, t, ok := r.directoryModuleRead(source, next)
	if !ok || op.ReadAfter != next {
		return false
	}
	status := map[string]string{"create": "created", "update": "updated", "action": "accepted", "delete": "deletion_requested"}
	if out["status"] != status[op.MutationKind] || out["error"] != nil || out["reason"] != nil ||
		out["repeat_of"] != nil || out["interrupted"] != nil || out["going_on"] != nil || out["verification_pending"] != nil {
		return false
	}
	raw, _ := out["next_args"].(map[string]any)
	// The planner fills the profile default and normalizes UUIDs in its
	// own input. The transport still has the original arguments.
	project := stringArg(raw, "project_id")
	if !projectscope.IsUUID(project) || project != projectscope.Canonical(project) || !r.admitRecordProject(project) {
		return false
	}
	if id := stringArg(call, "project_id"); id != "" && projectscope.Canonical(id) != project {
		return false
	}
	if id := callProject(ctx); id != "" && id != project {
		return false
	}
	read := t.Decl.Op
	if read.Kind == "get" && stringArg(raw, "id") != stringArg(out, "id") {
		return false
	}
	args, ok := cleanReadArgs(t, raw)
	return ok && len(args) == len(raw) && read.ValidateArgs(args) == nil && r.readStepServed(ctx, t, args)
}

// IDs from a live answer never expand the saved create allowlist.
func (r *Registry) liveCardStep(ctx context.Context, next string, raw map[string]any) VerifiedReadStep {
	if t, found := r.Lookup(next); found {
		if args, ok := cleanReadArgs(t, raw); ok && r.stepAvailable(ctx, t, args) {
			return VerifiedReadStep{tool: t, args: args}
		}
	}
	return VerifiedReadStep{}
}

func liveWriteStep(source, next string, out map[string]any) bool {
	if out["repeat_of"] != nil || out["interrupted"] != nil || out["going_on"] != nil || out["verification_pending"] != nil {
		return false
	}
	if next == "vm_start" && (source == "vm_resize" || source == "vm_reboot" ||
		(source == "deploy" || source == "logs") && out["cause"] == "vm_stopped") {
		return true
	}
	if source == "logs" && out["reason"] == clierrors.CodeDeployInProgress {
		return next == "deploy" || next == "deploy_apply"
	}
	if out["reason"] != nil {
		return false
	}
	if source == next {
		switch next {
		case "k8s_kubectl":
			return false
		case "k8s_helm":
			// A timeout during repository setup precedes the cluster change.
			return out["status"] == "stopped_at_limit" && strings.HasPrefix(stringArg(out, "stage"), "repo ")
		}
		return true
	}
	return source == "disk_create" && next == "disk_attach" ||
		source == "open_ports" && next == "sg_rule_create" || source == "stack_status" && next == "stack_destroy"
}

func liveResourceCard(source, next string) bool {
	switch source {
	case "k8s_operation":
		return next == "k8s_get" || next == "k8s_nodepool_get"
	case "pg_create", "k8s_create", "kafka_create", "redis_create", "lb_create", "tg_create", "ar_create", "disk_create", "secret_create", "backup_create":
		return next == strings.TrimSuffix(source, "_create")+"_get"
	case "ca_deploy", "ca_start", "ca_stop":
		return next == "ca_get"
	case "image_create":
		return next == "image_get"
	case "cert_issue_le", "cert_import":
		return next == "cert_get"
	case "k8s_add_nodepool":
		return next == "k8s_nodepool_get"
	case "dns_zone_create":
		return next == "dns_zone_get"
	case "dns_record_create":
		return next == "dns_record_get"
	case "vpc_create":
		return next == "vpc_get"
	case "open_ports":
		return next == "list_security_groups"
	case "provision", "logs":
		return next == "vm_get"
	}
	return false
}
