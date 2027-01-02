// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/shatim-ops/evo-cli/internal/i18n"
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
	tool Tool
	args map[string]any
}

func (s VerifiedReadStep) put(out map[string]any) {
	old := stringArg(out, "next_tool")
	if old != "" && old != s.tool.Name {
		delete(out, "next")
		if interrupted, ok := out["interrupted"].(map[string]any); ok && interrupted["read_tool"] == old {
			delete(interrupted, "read_tool")
		}
		for _, k := range []string{"note", "resource_status_note", "hint", "warning"} {
			if strings.Contains(stringArg(out, k), old) {
				delete(out, k)
			}
		}
		if strings.Contains(stringArg(out, "message"), old) {
			out["message"] = i18n.T("The outcome is uncertain. Do not retry the change.", "Исход неизвестен. Не повторяйте изменение.")
		}
		if s.tool.Name != "" {
			out["next"] = i18n.Tf("Check the resource with %s and next_args.", "Проверьте ресурс через %s с next_args.", s.tool.Name)
		}
	}
	if s.tool.Name == "" {
		delete(out, "next_tool")
		delete(out, "next_args")
		return
	}
	out["next_tool"], out["next_args"] = s.tool.Name, s.args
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
		for _, made := range allCreated() {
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
	if source == "cert_renew" {
		return r.resourceStep(ctx, source, call, "cert_get", map[string]any{"id": call["certificate_id"]})
	}
	return r.resourceStep(ctx, source, call, read, nil)
}

func (r *Registry) resourceStep(ctx context.Context, source string, call map[string]any, read string, args map[string]any) VerifiedReadStep {
	t, ok := r.Lookup(read)
	if !ok || operationRead(t) {
		return VerifiedReadStep{}
	}
	if args == nil {
		args = map[string]any{}
		props, _ := t.InputSchema["properties"].(map[string]any)
		for _, key := range []string{"id", "name", "path", "vm_id", "cluster_id", "nodepool_id", "backup_id", "record_id", "zone_id", "vpc_id", "type"} {
			if props[key] != nil && stringArg(call, key) != "" {
				args[key] = call[key]
			}
		}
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

func (r *Registry) freshOperationStep(ctx context.Context, out map[string]any, op, id string) {
	args := map[string]any{"operation_id": id, "wait_seconds": opWaitMaxSeconds}
	if ctx.Value(pendingOperationKey{}) != nil {
		nextStep(out, op, args)
		return
	}
	r.verifiedReadStep(ctx, op, nil, op, args).put(out)
}

// VerifyReadAnswer checks reads proposed by service handlers after the
// operation owner has been recorded. Independent consent workflows (such
// as attaching a newly created disk) are not read continuations.
func (r *Registry) VerifyReadAnswer(ctx context.Context, source string, call map[string]any, text string) string {
	if !strings.Contains(text, `"next_tool"`) && !strings.Contains(text, `"interrupted"`) && !strings.Contains(text, `"going_on"`) {
		return text
	}
	var out map[string]any
	if json.Unmarshal([]byte(text), &out) != nil {
		return text
	}
	next := stringArg(out, "next_tool")
	if next == "" {
		info, _ := out["interrupted"].(map[string]any)
		field := "read_tool"
		if info == nil {
			info, _ = out["going_on"].(map[string]any)
			field = "read"
		}
		read := stringArg(info, field)
		if read == "" {
			return text
		}
		step := r.resourceStep(ctx, source, call, read, nil)
		if step.tool.Name == "" {
			delete(info, field)
			out["message"] = i18n.T("An earlier request may still take effect. No verified read is available. Do not retry the change.", "Предыдущий запрос ещё может сработать. Нет доступного чтения для проверки. Не повторяйте изменение.")
		} else {
			step.put(out)
			cloudText(out, "next_args")
		}
		return toJSON(out)
	}
	raw, _ := out["next_args"].(map[string]any)
	t, found := r.Lookup(next)
	if found && t.Mutating && !r.readOnly && out["repeat_of"] == nil && out["interrupted"] == nil &&
		out["going_on"] == nil && out["verification_pending"] == nil && out["reason"] == nil &&
		(source == next || source == "disk_create" && next == "disk_attach" ||
			source == "open_ports" && next == "sg_rule_create" || source == "stack_status" && next == "stack_destroy") {
		return text
	}
	step := r.verifiedReadStep(ctx, source, call, next, raw)
	if found && t.Mutating && out["reason"] != nil && out["repeat_of"] == nil {
		step = r.resourceReadStep(ctx, source, call)
	}
	if step.tool.Name == "" && liveResourceCard(source, next) && found {
		// These cards use an ID from the live answer. They are never
		// eligible for automatic execution from a saved create.
		if args, ok := cleanReadArgs(t, raw); ok && r.stepAvailable(ctx, t, args) {
			step = VerifiedReadStep{t, args}
		}
	}
	step.put(out)
	return toJSON(out)
}

func liveResourceCard(source, next string) bool {
	switch source {
	case "ca_deploy":
		return next == "ca_get"
	case "image_create":
		return next == "image_get"
	case "cert_issue_le":
		return next == "cert_get"
	case "k8s_add_nodepool", "k8s_nodepool_scale":
		return next == "k8s_nodepool_get"
	case "dns_zone_create":
		return next == "dns_zone_get"
	case "dns_record_create":
		return next == "dns_record_get"
	case "vpc_create":
		return next == "vpc_get"
	case "open_ports":
		return next == "list_security_groups"
	case "provision", "vm_resize":
		return next == "vm_get"
	}
	return false
}
