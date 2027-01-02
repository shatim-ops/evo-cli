// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"unicode"

	"github.com/shatim-ops/evo-cli/internal/engine"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

// The answer of a change says whether the change is over (CLAUDE.md §6,
// axis 2; owner's decision 11.11, Н3; D99, П5). The status of a call with
// consent is one of two vocabularies, and a word of neither fails: a new
// tool says which its statuses are.

// statusGoingOn are the statuses of a change the cloud is still making:
// the call has answered, the resource is not there yet (or not gone yet).
var statusGoingOn = map[string]bool{
	"backing_up": true, "building": true, "creating": true, "deleting": true,
	"deploying": true, "installing": true, "issuing": true, "renewing": true, "unlinking": true,
	// vm_start (D99): the VM is on its way; and the state of another
	// change has not settled by the limit of the call.
	"starting": true, "waiting": true,
	// backup_restore: the platform took the restore, the disk is on its
	// way or not listed yet.
	"restoring": true,
	// vm_stop (D99, §4).
	"stopping": true,
	// k8s_nodepool_scale (D99): the pool is on its way to the count.
	"scaling": true,
	// vm_reboot (D99, §5).
	"rebooting": true,
	// vm_resize (§6.4): the VM is updating to the flavor.
	"resizing": true,
	// k8s_upgrade / k8s_nodepool_upgrade: the cluster or node pool is upgrading.
	"upgrading": true,
	// Gateway actions and deletes are acknowledged before they settle.
	// Updating an application may still be deploying the new revision.
	"accepted": true, "deletion_requested": true, "updated": true,
}

// statusOver are the statuses of a change that is over, as far as the
// call goes: made, or found made already (already_<outcome>).
var statusOver = map[string]bool{
	"applied": true, "attached": true, "created": true, "deleted": true,
	"destroyed": true, "detached": true, "done": true, "imported": true,
	"none": true, "ok": true, "resized": true, "running": true, "unlinked": true,
	"version_added": true,
	"started":       true,
	"stopped":       true,
	"scaled":        true,
	"upgraded":      true,
	// vm_reboot (D99, §5): the reboot seen to its end; and a command the
	// platform took whose transition evo did not see — over as far as the
	// call goes, with the read of the VM as the step.
	"rebooted": true, "reboot_accepted": true,
}

// noNextStep are the tools shipped before the invariant whose answer says
// the change is going on and names no next step for the machine: the agent
// polls a list blindly (R-17). "tool" → what the answer has. It only
// shrinks, and a new tool does not join it. Closes by 1.10 (release plan
// 1.9, «Сроки храповиков «к 1.7–1.9»», #1590 question 19 (c)); release plan
// 1.9, «Инварианты до новых изменяющих операций», Н3; R-17: next_tool and
// next_args are additive, not breaking).
var noNextStep = map[string]string{}

// resourceStateNamed are the creates whose answer, while the cloud makes
// the resource, names its state now (resource_status), beside the step
// (release plan 1.9, «Честный ход», #1816; Астра, #1815).
var resourceStateNamed = map[string]bool{
	"ar_create": true, "k8s_add_addon": true, "k8s_add_nodepool": true, "k8s_create": true, "kafka_create": true,
	"lb_create": true, "pg_backup_create": true, "pg_create": true, "redis_create": true, "tg_create": true,
	"vpc_create": true,
}

// afterOperation are the creates whose resource the read of the operation
// does not read (it knows only the operation's id): the note names the
// read after the operation ends (#1816; «релиз», §0 rule 6: no second
// field of the step in 1.9 — a convention of the step after an operation
// is the backlog of 1.10).
var afterOperation = map[string]string{"pg_backup_create": "pg_backups", "k8s_add_addon": "k8s_kubectl"}

type nextStepToolInfo struct {
	group    string
	mutating bool
	tool     tools.Tool
}

// nextStepArgsSchemaProblem validates next_args against the target tool's
// declared JSON schema (types, unknown keys, required fields, and
// RequiredOneOf groups) and forbids carrying confirmed=true in next_args.
func nextStepArgsSchemaProblem(next string, info nextStepToolInfo, args map[string]any) string {
	if confirmed, _ := args["confirmed"].(bool); confirmed {
		return "next_args carries confirmed=true"
	}
	if info.tool.InputSchema == nil {
		return ""
	}
	if err := tools.CheckArgs(info.tool, maps.Clone(args)); err != nil {
		return fmt.Sprintf("next_args for %s fail schema check: %v", next, err)
	}
	for k, v := range args {
		if s, ok := v.(string); ok {
			for _, r := range s {
				if unicode.IsControl(r) {
					return fmt.Sprintf("next_args[%q] for %s contains control characters", k, next)
				}
			}
			switch strings.ToLower(strings.TrimSpace(s)) {
			case "<nil>", "null", "nil", "undefined":
				return fmt.Sprintf("next_args[%q] for %s carries placeholder %q", k, next, s)
			}
		}
	}
	checkPresent := func(k string) bool {
		v, ok := args[k]
		if !ok || v == nil {
			return false
		}
		if s, isStr := v.(string); isStr {
			return strings.TrimSpace(s) != ""
		}
		return true
	}
	switch req := info.tool.InputSchema["required"].(type) {
	case []string:
		for _, k := range req {
			if !checkPresent(k) {
				return fmt.Sprintf("next_args for %s missing required argument %q", next, k)
			}
		}
	case []any:
		for _, raw := range req {
			if k, _ := raw.(string); k != "" && !checkPresent(k) {
				return fmt.Sprintf("next_args for %s missing required argument %q", next, k)
			}
		}
	}
	for _, group := range info.tool.Decl.RequiredOneOf {
		if len(group) == 0 {
			continue
		}
		anyPresent := false
		for _, k := range group {
			if checkPresent(k) {
				anyPresent = true
				break
			}
		}
		if !anyPresent {
			return fmt.Sprintf("next_args for %s missing one of %v", next, group)
		}
	}
	return ""
}

// operationCardFallback lists the exact tools whose platform API returns an
// operation_id even though the service has no *_operation read endpoint, so
// polling uses the service's card read tool instead. Every other tool that
// returns operation_id MUST point to its own group's read-only *_operation.
var operationCardFallback = map[string]string{
	"ca_deploy": "ca_get",
}

// answerNextStepOperationID extracts the operation identifier carried either
// at top-level operation_id or nested under operation.id (used by Certificate
// Manager tools such as cert_issue_le and cert_renew). Conflicting non-empty
// values are reported as an error.
func answerNextStepOperationID(answer map[string]any) (string, string) {
	top, _ := answer["operation_id"].(string)
	top = strings.TrimSpace(top)
	nested := ""
	if opObj, ok := answer["operation"].(map[string]any); ok {
		if raw, _ := opObj["id"].(string); strings.TrimSpace(raw) != "" {
			nested = strings.TrimSpace(raw)
		}
	}
	if top != "" && nested != "" && top != nested {
		return "", fmt.Sprintf("conflicting operation_id %q and operation.id %q", top, nested)
	}
	if top != "" {
		return top, ""
	}
	return nested, ""
}

// toolAllowsEmptyNextArgs reports whether a read-only target tool declares no
// required arguments and no target/filter properties in its schema, so an
// empty next_args map ({}) is the only valid call shape. Any list tool that
// declares filter properties (such as ids, name, or vpc_id) must pass a
// non-empty filter instead of polling the full list blindly.
func toolAllowsEmptyNextArgs(info nextStepToolInfo) bool {
	if info.mutating || info.tool.InputSchema == nil || len(info.tool.Decl.RequiredOneOf) > 0 {
		return false
	}
	switch req := info.tool.InputSchema["required"].(type) {
	case []string:
		if len(req) > 0 {
			return false
		}
	case []any:
		if len(req) > 0 {
			return false
		}
	}
	props, _ := info.tool.InputSchema["properties"].(map[string]any)
	return len(props) == 0
}

// nextStepProblem reads the answer of a change that is going on: "" when
// it names the machine's next step (D69, nextStep), else what is wrong.
// One rule for the ways the platform reports a change: with an operation
// (top-level operation_id or nested operation.id) — the next step is that
// group's read-only *_operation with the id of the answer (except the
// explicitly declared operationCardFallback surface where the platform has
// no *_operation endpoint, which must use that card read tool with the
// matching resource identifier/name); without one (a VM's power: 204 and no
// id, D99) — the tool itself, whose repeat reads the state and waits without
// a write, or a tool that only reads. In every case next_args must satisfy
// the target tool schema and provide a target/filter argument whenever the
// target schema declares any.
func nextStepProblem(tool string, answer map[string]any, registry map[string]nextStepToolInfo, groupOp map[string]bool) string {
	next, _ := answer["next_tool"].(string)
	args, hasArgs := answer["next_args"].(map[string]any)
	if next == "" {
		return "names no next_tool: the agent has nothing to call but a list"
	}
	nextInfo, known := registry[next]
	if !known {
		return "names next_tool " + next + ", which is not a tool of the registry"
	}
	if !hasArgs || args == nil || (len(args) == 0 && !toolAllowsEmptyNextArgs(nextInfo)) {
		return "names next_tool " + next + " without next_args"
	}
	if problem := nextStepArgsSchemaProblem(next, nextInfo, args); problem != "" {
		return problem
	}
	op, opProblem := answerNextStepOperationID(answer)
	if opProblem != "" {
		return opProblem
	}
	if op != "" {
		group := registry[tool].group
		if wantNext, allowed := operationCardFallback[tool]; allowed && !groupOp[group] {
			if next != wantNext || nextInfo.group != group || nextInfo.mutating {
				return fmt.Sprintf("has operation_id and %s uses card read %s, not %s (group=%s, mutating=%v)", tool, wantNext, next, nextInfo.group, nextInfo.mutating)
			}
			if problem := nextStepResourceMatch(group, answer, args); problem != "" {
				return problem
			}
			return ""
		}
		if !strings.HasSuffix(next, "_operation") || nextInfo.group != group || nextInfo.mutating {
			return fmt.Sprintf("has operation_id, and its next_tool is %s (group=%s, mutating=%v), not the read-only *_operation of group %s", next, nextInfo.group, nextInfo.mutating, group)
		}
		if args["operation_id"] != op {
			return fmt.Sprintf("next_args.operation_id is %v, the answer's operation_id is %s", args["operation_id"], op)
		}
		return ""
	}
	if nextInfo.mutating && next != tool {
		return "names next_tool " + next + ", another tool that changes the cloud: the next step of a change going on is the same call or a read"
	}
	return ""
}

// nextStepResourceMatch verifies that next_args targets the exact resource
// identified by answer (matching id/<group>_id, name, or path) with no
// contradictory resource identifier.
func nextStepResourceMatch(group string, answer, args map[string]any) string {
	type idPair struct {
		ansKeys []string
		argKeys []string
	}
	pairs := []idPair{
		{ansKeys: []string{group + "_id", "id"}, argKeys: []string{group + "_id", "id"}},
		{ansKeys: []string{"name"}, argKeys: []string{"name"}},
		{ansKeys: []string{"path"}, argKeys: []string{"path"}},
	}
	matched := false
	for _, p := range pairs {
		want := ""
		for _, k := range p.ansKeys {
			if s, _ := answer[k].(string); strings.TrimSpace(s) != "" {
				want = s
				break
			}
		}
		if want == "" {
			continue
		}
		for _, ak := range p.argKeys {
			raw, exists := args[ak]
			if !exists {
				continue
			}
			got, _ := raw.(string)
			if got != want {
				return fmt.Sprintf("next_args.%s is %v, want %q from the answer", ak, raw, want)
			}
			matched = true
		}
	}
	if !matched {
		return fmt.Sprintf("next_args %v does not match the resource identifier or name in the answer", args)
	}
	return ""
}

func TestNextStepProblem_NoOperationGroup(t *testing.T) {
	reg := map[string]nextStepToolInfo{
		"ca_deploy":      {group: "ca", mutating: true},
		"ca_get":         {group: "ca", mutating: false},
		"ca_logs":        {group: "ca", mutating: false},
		"ca_list":        {group: "ca", mutating: false},
		"ca_delete":      {group: "ca", mutating: true},
		"cert_issue_le":  {group: "cert", mutating: true},
		"cert_get":       {group: "cert", mutating: false},
		"cert_operation": {group: "cert", mutating: false},
	}
	groupOp := map[string]bool{"cert": true}

	valid := map[string]any{
		"operation_id": "op-1",
		"name":         "web-app",
		"next_tool":    "ca_get",
		"next_args":    map[string]any{"name": "web-app"},
	}
	if got := nextStepProblem("ca_deploy", valid, reg, groupOp); got != "" {
		t.Fatalf("valid ca_deploy -> ca_get(name=web-app) failed: %s", got)
	}

	reject := []struct {
		label  string
		tool   string
		answer map[string]any
	}{
		{
			label: "ca_logs with unrelated app",
			tool:  "ca_deploy",
			answer: map[string]any{
				"operation_id": "op-1",
				"name":         "web-app",
				"next_tool":    "ca_logs",
				"next_args":    map[string]any{"name": "unrelated-app"},
			},
		},
		{
			label: "ca_logs with same app",
			tool:  "ca_deploy",
			answer: map[string]any{
				"operation_id": "op-1",
				"name":         "web-app",
				"next_tool":    "ca_logs",
				"next_args":    map[string]any{"name": "web-app"},
			},
		},
		{
			label: "ca_list instead of ca_get",
			tool:  "ca_deploy",
			answer: map[string]any{
				"operation_id": "op-1",
				"name":         "web-app",
				"next_tool":    "ca_list",
				"next_args":    map[string]any{"project_id": "p-1"},
			},
		},
		{
			label: "ca_get with mismatched name",
			tool:  "ca_deploy",
			answer: map[string]any{
				"operation_id": "op-1",
				"name":         "web-app",
				"next_tool":    "ca_get",
				"next_args":    map[string]any{"name": "unrelated-app"},
			},
		},
		{
			label: "ca_get without name arg",
			tool:  "ca_deploy",
			answer: map[string]any{
				"operation_id": "op-1",
				"name":         "web-app",
				"next_tool":    "ca_get",
				"next_args":    map[string]any{"project_id": "p-1"},
			},
		},
		{
			label: "ca_get when answer has no resource name or id",
			tool:  "ca_deploy",
			answer: map[string]any{
				"operation_id": "op-1",
				"next_tool":    "ca_get",
				"next_args":    map[string]any{"name": "web-app"},
			},
		},
		{
			label: "mutating tool in same group",
			tool:  "ca_deploy",
			answer: map[string]any{
				"operation_id": "op-1",
				"name":         "web-app",
				"next_tool":    "ca_delete",
				"next_args":    map[string]any{"name": "web-app"},
			},
		},
		{
			label: "group with operation tool must not fall back to *_get",
			tool:  "cert_issue_le",
			answer: map[string]any{
				"operation_id": "op-cert",
				"id":           "cert-1",
				"next_tool":    "cert_get",
				"next_args":    map[string]any{"id": "cert-1"},
			},
		},
	}
	for _, tc := range reject {
		if got := nextStepProblem(tc.tool, tc.answer, reg, groupOp); got == "" {
			t.Errorf("%s: nextStepProblem accepted invalid next step %v", tc.label, tc.answer)
		}
	}
}

func TestNextStepProblem_StrictGroupModeAndSchema(t *testing.T) {
	registry := map[string]nextStepToolInfo{}
	groupOp := map[string]bool{}
	for _, tl := range newRegistry().Tools() {
		registry[tl.Name] = nextStepToolInfo{group: tl.Group, mutating: tl.Mutating, tool: tl}
		if strings.HasSuffix(tl.Name, "_operation") {
			groupOp[tl.Group] = true
		}
	}

	// Valid real-schema cases.
	for _, tc := range []struct {
		label  string
		tool   string
		answer map[string]any
	}{
		{
			label: "ca_deploy -> ca_get with name",
			tool:  "ca_deploy",
			answer: map[string]any{
				"operation_id": "op-ca-1",
				"name":         "web-app",
				"next_tool":    "ca_get",
				"next_args":    map[string]any{"name": "web-app"},
			},
		},
		{
			label: "cert_issue_le -> cert_operation with operation_id",
			tool:  "cert_issue_le",
			answer: map[string]any{
				"operation_id": "00000000-0000-4000-8000-0000000000c1",
				"next_tool":    "cert_operation",
				"next_args":    map[string]any{"operation_id": "00000000-0000-4000-8000-0000000000c1"},
			},
		},
		{
			label: "cert_issue_le -> cert_operation with nested operation.id",
			tool:  "cert_issue_le",
			answer: map[string]any{
				"operation": map[string]any{"id": "00000000-0000-4000-8000-0000000000c2"},
				"next_tool": "cert_operation",
				"next_args": map[string]any{"operation_id": "00000000-0000-4000-8000-0000000000c2", "wait_seconds": 30},
			},
		},
		{
			label: "cert_renew -> cert_operation with nested operation.id",
			tool:  "cert_renew",
			answer: map[string]any{
				"operation": map[string]any{"id": "00000000-0000-4000-8000-0000000000c3"},
				"next_tool": "cert_operation",
				"next_args": map[string]any{"operation_id": "00000000-0000-4000-8000-0000000000c3", "wait_seconds": 30},
			},
		},
		{
			label: "subnet_create -> list_subnets with ids filter",
			tool:  "subnet_create",
			answer: map[string]any{
				"subnet_id": "00000000-0000-4000-8000-000000000511",
				"next_tool": "list_subnets",
				"next_args": map[string]any{"ids": []any{"00000000-0000-4000-8000-000000000511"}},
			},
		},
		{
			label: "snat_create -> snat_list with ids filter",
			tool:  "snat_create",
			answer: map[string]any{
				"nat_gateway_id": "00000000-0000-4000-8000-000000000512",
				"next_tool":      "snat_list",
				"next_args":      map[string]any{"ids": []any{"00000000-0000-4000-8000-000000000512"}},
			},
		},
		{
			label: "disk_create without operation_id -> disk_get with required disk_id",
			tool:  "disk_create",
			answer: map[string]any{
				"disk_id":   "00000000-0000-4000-8000-0000000000d1",
				"next_tool": "disk_get",
				"next_args": map[string]any{"disk_id": "00000000-0000-4000-8000-0000000000d1"},
			},
		},
	} {
		if got := nextStepProblem(tc.tool, tc.answer, registry, groupOp); got != "" {
			t.Errorf("%s: valid case rejected: %s", tc.label, got)
		}
	}

	// Invalid cases that MUST be rejected: non-exempt operation_id falling back
	// to *_get, wrong/missing required schema args, foreign service
	// *_operation, and mutating *_operation.
	for _, tc := range []struct {
		label  string
		tool   string
		answer map[string]any
	}{
		{
			label: "disk_create with operation_id -> disk_get(disk_id) must not bypass *_operation",
			tool:  "disk_create",
			answer: map[string]any{
				"operation_id": "op-disk-1",
				"disk_id":      "00000000-0000-4000-8000-0000000000d1",
				"next_tool":    "disk_get",
				"next_args":    map[string]any{"disk_id": "00000000-0000-4000-8000-0000000000d1"},
			},
		},
		{
			label: "disk_create -> disk_get(name=demo) missing required disk_id",
			tool:  "disk_create",
			answer: map[string]any{
				"operation_id": "op-disk-1",
				"name":         "demo",
				"next_tool":    "disk_get",
				"next_args":    map[string]any{"name": "demo"},
			},
		},
		{
			label: "disk_create without operation_id -> disk_get(name=demo)",
			tool:  "disk_create",
			answer: map[string]any{
				"name":      "demo",
				"next_tool": "disk_get",
				"next_args": map[string]any{"name": "demo"},
			},
		},
		{
			label: "cert_issue_le -> foreign group vpc_operation",
			tool:  "cert_issue_le",
			answer: map[string]any{
				"operation_id": "00000000-0000-4000-8000-0000000000c1",
				"next_tool":    "vpc_operation",
				"next_args":    map[string]any{"operation_id": "00000000-0000-4000-8000-0000000000c1"},
			},
		},
		{
			label: "vpc_route_delete -> foreign group dns_operation",
			tool:  "vpc_route_delete",
			answer: map[string]any{
				"operation_id": "00000000-0000-4000-8000-0000000000d1",
				"next_tool":    "dns_operation",
				"next_args":    map[string]any{"operation_id": "00000000-0000-4000-8000-0000000000d1"},
			},
		},
		{
			label: "image_create -> image_get with unknown arg id instead of image_id",
			tool:  "image_create",
			answer: map[string]any{
				"next_tool": "image_get",
				"next_args": map[string]any{"id": "00000000-0000-4000-8000-000000000501"},
			},
		},
		{
			label: "next_args carries confirmed=true",
			tool:  "ca_deploy",
			answer: map[string]any{
				"operation_id": "op-ca-1",
				"name":         "web-app",
				"next_tool":    "ca_get",
				"next_args":    map[string]any{"name": "web-app", "confirmed": true},
			},
		},
		{
			label: "cert_issue_le nested operation.id mismatch with next_args.operation_id",
			tool:  "cert_issue_le",
			answer: map[string]any{
				"operation": map[string]any{"id": "00000000-0000-4000-8000-0000000000c1"},
				"next_tool": "cert_operation",
				"next_args": map[string]any{"operation_id": "00000000-0000-4000-8000-0000000000c9"},
			},
		},
		{
			label: "cert_renew nested operation.id mismatch with next_args.operation_id",
			tool:  "cert_renew",
			answer: map[string]any{
				"operation": map[string]any{"id": "00000000-0000-4000-8000-0000000000c2"},
				"next_tool": "cert_operation",
				"next_args": map[string]any{"operation_id": "00000000-0000-4000-8000-0000000000c8"},
			},
		},
		{
			label: "cert_renew nested operation.id pointing to cert_get instead of cert_operation",
			tool:  "cert_renew",
			answer: map[string]any{
				"operation": map[string]any{"id": "00000000-0000-4000-8000-0000000000c2"},
				"next_tool": "cert_get",
				"next_args": map[string]any{"id": "00000000-0000-4000-8000-0000000000f1"},
			},
		},
		{
			label: "subnet_create -> list_subnets with empty next_args rejected when schema declares filters",
			tool:  "subnet_create",
			answer: map[string]any{
				"subnet_id": "00000000-0000-4000-8000-000000000511",
				"next_tool": "list_subnets",
				"next_args": map[string]any{},
			},
		},
		{
			label: "snat_create -> snat_list with empty next_args rejected when schema declares filters",
			tool:  "snat_create",
			answer: map[string]any{
				"nat_gateway_id": "00000000-0000-4000-8000-000000000512",
				"next_tool":      "snat_list",
				"next_args":      map[string]any{},
			},
		},
	} {
		if got := nextStepProblem(tc.tool, tc.answer, registry, groupOp); got == "" {
			t.Errorf("%s: nextStepProblem accepted invalid next step %v", tc.label, tc.answer)
		}
	}

	// Synthetic parameterless read-only list tool (zero properties) allows empty next_args={}.
	noFilterReg := map[string]nextStepToolInfo{
		"demo_create": {group: "demo", mutating: true},
		"demo_list": {
			group:    "demo",
			mutating: false,
			tool: tools.Tool{
				Name:        "demo_list",
				InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
			},
		},
	}
	if got := nextStepProblem("demo_create", map[string]any{
		"next_tool": "demo_list",
		"next_args": map[string]any{},
	}, noFilterReg, map[string]bool{}); got != "" {
		t.Errorf("parameterless read-only list tool with next_args={} was rejected: %s", got)
	}

	// Synthetic mutating *_operation in same group must also be rejected.
	synReg := map[string]nextStepToolInfo{
		"cert_issue_le":  {group: "cert", mutating: true},
		"cert_operation": {group: "cert", mutating: true},
	}
	if got := nextStepProblem("cert_issue_le", map[string]any{
		"operation_id": "op-1",
		"next_tool":    "cert_operation",
		"next_args":    map[string]any{"operation_id": "op-1"},
	}, synReg, map[string]bool{"cert": true}); got == "" {
		t.Error("mutating *_operation tool was accepted")
	}
}

// TestProgress_ChangeGoingOnNamesTheNextStep: every command and tool with a
// case of parity, called with consent in the JSON world. A status of
// neither vocabulary fails; an answer whose status says the change is
// going on names the next step.
func TestProgress_ChangeGoingOnNamesTheNextStep(t *testing.T) {
	w, fake := withJSONWorld(t)
	cases, _, _ := jsonCases(t)
	registry := map[string]nextStepToolInfo{}
	groupOp := map[string]bool{}
	for _, tl := range newRegistry().Tools() {
		registry[tl.Name] = nextStepToolInfo{group: tl.Group, mutating: tl.Mutating, tool: tl}
		if strings.HasSuffix(tl.Name, "_operation") {
			groupOp[tl.Group] = true
		}
	}
	found := map[string]string{}
	goingOn := 0
	for _, c := range cases {
		if !c.tool.Mutating {
			continue
		}
		r := runJSONCase(t, c, w, fake)
		if r.isErr {
			continue
		}
		var answer map[string]any
		if err := json.Unmarshal([]byte(r.text), &answer); err != nil {
			continue
		}
		status, _ := answer["status"].(string)
		switch {
		case statusOver[status] || strings.HasPrefix(status, "already_"):
		case statusGoingOn[status]:
			goingOn++
			if problem := nextStepProblem(c.tool.Name, answer, registry, groupOp); problem != "" {
				found[c.tool.Name] = fmt.Sprintf("status %s, %s", status, problem)
			}
			// A create of the database and Kubernetes services names the
			// state of its resource as well as the step: the state of the
			// operation does not stand for it (Астра, #1815, class R).
			if resourceStateNamed[c.tool.Name] && answer["resource_status"] == nil && answer["resource_status_error"] == nil {
				t.Errorf("%s: status %s, and no resource_status: the agent sees the operation, not the resource", c.tool.Name, status)
			}
			// The state is the service's word: marked as its text (Астра,
			// #1925); "not_found" is evo's.
			if st, _ := answer["resource_status"].(string); resourceStateNamed[c.tool.Name] && st != "" && st != "not_found" {
				u, _ := answer["_untrusted"].([]any)
				if !slices.Contains(u, any("resource_status")) {
					t.Errorf("%s: resource_status %q is the service's text, and _untrusted %v does not name it", c.tool.Name, st, answer["_untrusted"])
				}
			}
			if want := afterOperation[c.tool.Name]; want != "" {
				if note, _ := answer["note"].(string); !strings.Contains(note, want) {
					t.Errorf("%s: the note does not name %s, the read after the operation ends: %s", c.tool.Name, want, note)
				}
			}
		default:
			t.Errorf("%s answers status %q, a word of neither vocabulary: add it to statusGoingOn (the cloud is still making the change — the answer then names next_tool) or to statusOver (the change is made)", c.tool.Name, status)
		}
	}
	if goingOn == 0 {
		t.Fatal("no answer of the JSON world says a change is going on: the check sees nothing")
	}
	names := make([]string, 0, len(found))
	for name := range found {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if noNextStep[name] == "" {
			t.Errorf("%s: %s — put next_tool and next_args into the answer (nextStep): the read of the operation when the platform gives its id, else the same call, whose repeat reads the state and does not write (D99, П5)", name, found[name])
		}
	}
	for name := range noNextStep {
		if found[name] == "" {
			t.Errorf("noNextStep names %s, whose answer names the next step now or is no longer going on: remove the line (the list only shrinks)", name)
		}
	}
}

// overWithAChangeGoingOn reads an answer whose status says the change is
// over: "" when no resource the answer carries is still on its way, else
// what is. The status of the answer and the state of its resource say one
// thing (Астра, #1814: disk_create answered created with its disk
// creating).
func overWithAChangeGoingOn(answer map[string]any) string {
	keys := make([]string, 0, len(answer))
	for k := range answer {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		res, ok := answer[k].(map[string]any)
		if !ok {
			continue
		}
		for _, field := range []string{"status", "state"} {
			if s, _ := res[field].(string); statusGoingOn[strings.ToLower(s)] {
				return fmt.Sprintf("its %s is %s %q", k, field, s)
			}
		}
	}
	return ""
}

// unfinishedWorld turns the JSON world's answer of every write with an
// operation into one the platform has not finished (done: false), and
// tells whether the last such write of a case was read after: the reads
// of operations and resources still answer as before, so a tool that
// reads the operation or the resource sees it end.
type unfinishedWorld struct {
	mu sync.Mutex
	// pending: the last write answered done: false and nothing was read
	// since.
	pending bool
}

func (u *unfinishedWorld) wrap(next func(*http.Request) (*http.Response, error)) func(*http.Request) (*http.Response, error) {
	return func(r *http.Request) (*http.Response, error) {
		resp, err := next(r)
		read := r.Method == http.MethodGet || r.Method == http.MethodHead
		if read {
			u.mu.Lock()
			u.pending = false
			u.mu.Unlock()
		}
		if err != nil || resp == nil || resp.Body == nil || read {
			return resp, err
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if bytes.Contains(body, []byte(`"done":true`)) {
			body = bytes.ReplaceAll(body, []byte(`"done":true`), []byte(`"done":false`))
			u.mu.Lock()
			u.pending = true
			u.mu.Unlock()
		}
		resp.Body = io.NopCloser(bytes.NewReader(body))
		resp.ContentLength = int64(len(body))
		resp.Header.Del("Content-Length")
		return resp, nil
	}
}

// RoundTrip sees the reads the world answers before its fixtures (a
// resource gone after its delete: parityRT), as a read of the resource.
func (u *unfinishedWorld) spy(next http.RoundTripper) http.RoundTripper {
	return roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			u.mu.Lock()
			u.pending = false
			u.mu.Unlock()
		}
		return next.RoundTrip(r)
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func (u *unfinishedWorld) take() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	p := u.pending
	u.pending = false
	return p
}

// overWhileGoingOn are the tools shipped before this check whose answer
// says created while the resource it carries is still being made: found by
// it, out of the 1.9 scope of the owner's decision 14.11 (release plan 1.9,
// «Честный ход операций»: the false outcomes of Астра's inventory #1815).
// "tool" → what the answer has. It only shrinks, and a new tool does not
// join it. Closes by 1.9 (owner's decision 14.11: subnet_create and
// snat_create in 1.9, release plan 1.9, «Честный ход операций», (1)).
var overWhileGoingOn = map[string]string{}

// TestProgress_AnOverAnswerIsOver: the status of a change that is over
// (statusOver) is not an answer to a change the platform has not finished
// (owner's decision 14.11, release plan 1.9, «Честный ход операций», (1);
// Астра #1813, #1814). Two ways it lies: the answer carries its resource
// still on its way; or the platform answered the write with an operation
// not done, and the tool read neither it nor the resource after — it
// cannot know the change is over.
func TestProgress_AnOverAnswerIsOver(t *testing.T) {
	found := map[string]bool{}
	for _, unfinished := range []bool{false, true} {
		w, fake := withJSONWorld(t)
		u := &unfinishedWorld{}
		if unfinished {
			w.rt.extra = u.wrap(w.rt.extra)
			base := httpretry.DefaultBase
			httpretry.DefaultBase = u.spy(base)
			t.Cleanup(func() { httpretry.DefaultBase = base })
		}
		cases, _, _ := jsonCases(t)
		for _, c := range cases {
			if !c.tool.Mutating {
				continue
			}
			u.take()
			r := runJSONCase(t, c, w, fake)
			pending := u.take()
			if r.isErr {
				continue
			}
			var answer map[string]any
			if err := json.Unmarshal([]byte(r.text), &answer); err != nil {
				continue
			}
			status, _ := answer["status"].(string)
			if !statusOver[status] {
				continue
			}
			if problem := overWithAChangeGoingOn(answer); problem != "" {
				found[c.tool.Name] = true
				if overWhileGoingOn[c.tool.Name] != "" {
					continue
				}
				t.Errorf("%s answers status %q, and %s: name the state of the change (statusGoingOn) and the next step", c.tool.Name, status, problem)
			}
			if unfinished && pending {
				t.Errorf("%s answers status %q to a write whose operation the platform answered not done, and read neither the operation nor the resource after: name the operation (operation_id), its state and the next step", c.tool.Name, status)
			}
		}
	}
	for name := range overWhileGoingOn {
		if !found[name] {
			t.Errorf("overWhileGoingOn names %s, whose answer no longer says created with its resource being made: remove the line (the list only shrinks)", name)
		}
	}
}

type lostCreateCloud struct {
	jsonCloud
	mu            sync.Mutex
	subnetCreated bool
	snatCreated   bool
}

const (
	lostSubnetID = "00000000-0000-4000-8000-000000005101"
	lostSnatID   = "00000000-0000-4000-8000-000000005102"
	lostImageID  = "00000000-0000-4000-8000-000000005103"
	lostCertID   = "00000000-0000-4000-8000-000000005104"
	lostRouteID  = "00000000-0000-4000-8000-000000005105"
)

func (c *lostCreateCloud) ListSubnets(ctx context.Context, projectID string) ([]*provision.Subnet, error) {
	base, err := c.jsonCloud.ListSubnets(ctx, projectID)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	created := c.subnetCreated
	c.mu.Unlock()
	if !created {
		return base, nil
	}
	return append(base, &provision.Subnet{
		ID:                 lostSubnetID,
		Name:               "lost-net",
		SubnetAddress:      "10.88.0.0/24",
		State:              "creating",
		VPCID:              parityVM,
		AvailabilityZoneID: pvZone,
	}), nil
}

func (c *lostCreateCloud) CreateSubnet(_ context.Context, _ provision.CreateSubnetRequest) (map[string]any, error) {
	c.mu.Lock()
	c.subnetCreated = true
	c.mu.Unlock()
	return nil, io.ErrUnexpectedEOF
}

func (c *lostCreateCloud) ListNATGateways(ctx context.Context, projectID string) ([]map[string]any, error) {
	base, err := c.jsonCloud.ListNATGateways(ctx, projectID)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	created := c.snatCreated
	c.mu.Unlock()
	if !created {
		return base, nil
	}
	return append(base, map[string]any{
		"id":                   lostSnatID,
		"name":                 "lost-snat",
		"nat_type":             provision.NATTypePublicSNAT,
		"status":               "CREATING",
		"availability_zone_id": pvZone,
	}), nil
}

func (c *lostCreateCloud) CreateNATGateway(_ context.Context, _ provision.CreateNATGatewayRequest) (map[string]any, error) {
	c.mu.Lock()
	c.snatCreated = true
	c.mu.Unlock()
	return nil, io.ErrUnexpectedEOF
}

// TestProgress_LostCreateRecoveredNextStep extends the general next_step
// invariant (nextStepProblem) to recovered lostCreate answers across compute,
// network, image, Container Apps, Certificate Manager, and VPC routes.
func TestProgress_LostCreateRecoveredNextStep(t *testing.T) {
	w, _ := withJSONWorld(t)
	registry := map[string]nextStepToolInfo{}
	groupOp := map[string]bool{}
	for _, tl := range newRegistry().Tools() {
		registry[tl.Name] = nextStepToolInfo{group: tl.Group, mutating: tl.Mutating, tool: tl}
		if strings.HasSuffix(tl.Name, "_operation") {
			groupOp[tl.Group] = true
		}
	}

	var mu sync.Mutex
	posted := map[string]bool{}
	baseExtra := w.rt.extra
	w.rt.extra = func(r *http.Request) (*http.Response, error) {
		p := r.URL.Path
		host := r.URL.Host
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		jsonResp := func(status int, body string) *http.Response {
			rec.WriteHeader(status)
			_, _ = io.WriteString(rec, body)
			return rec.Result()
		}
		mu.Lock()
		switch {
		case host == "compute.api.cloud.ru" && p == "/api/v1/images" && r.Method == http.MethodPost:
			posted["image"] = true
			mu.Unlock()
			return jsonResp(http.StatusBadGateway, `{"message":"lost image response"}`), nil
		case host == "compute.api.cloud.ru" && p == "/api/v1/images" && r.Method == http.MethodGet:
			isPosted := posted["image"]
			mu.Unlock()
			if isPosted {
				return jsonResp(http.StatusOK, fmt.Sprintf(`{"items":[{"id":%q,"name":"lost-img","state":"creating"}],"total":1}`, lostImageID)), nil
			}
			return jsonResp(http.StatusOK, `{"items":[],"total":0}`), nil
		case host == "containers.api.cloud.ru" && p == "/v2/containers" && r.Method == http.MethodPost:
			posted["ca"] = true
			mu.Unlock()
			return jsonResp(http.StatusBadGateway, `{"message":"lost ca response"}`), nil
		case host == "containers.api.cloud.ru" && p == "/v2/containers" && r.Method == http.MethodGet:
			isPosted := posted["ca"]
			mu.Unlock()
			if isPosted {
				return jsonResp(http.StatusOK, `{"data":[{"name":"lost-app","status":"CREATING"}]}`), nil
			}
			return jsonResp(http.StatusOK, `{"data":[]}`), nil
		case host == "certificatemanager.api.cloud.ru" && p == "/v1/certificate:issue_lenc_cert" && r.Method == http.MethodPost:
			posted["cert"] = true
			mu.Unlock()
			return jsonResp(http.StatusBadGateway, `{"message":"lost cert response"}`), nil
		case host == "certificatemanager.api.cloud.ru" && p == "/v1/certificate" && r.Method == http.MethodGet:
			isPosted := posted["cert"]
			mu.Unlock()
			if isPosted {
				return jsonResp(http.StatusOK, fmt.Sprintf(`{"certificates":[{"id":%q,"name":"lost-cert","status":"CREATING"}]}`, lostCertID)), nil
			}
			return jsonResp(http.StatusOK, `{"certificates":[]}`), nil
		case host == "vpc.api.cloud.ru" && p == "/v1/vpcs/"+parityVM+"/routes/static" && r.Method == http.MethodPost:
			posted["route"] = true
			mu.Unlock()
			return jsonResp(http.StatusBadGateway, `{"message":"lost route response"}`), nil
		case host == "vpc.api.cloud.ru" && p == "/v1/vpcs/"+parityVM+"/routes/static" && r.Method == http.MethodGet:
			isPosted := posted["route"]
			mu.Unlock()
			if isPosted {
				return jsonResp(http.StatusOK, fmt.Sprintf(`{"routes":[{"id":%q,"subnet":"10.99.0.0/24","state":"creating"}]}`, lostRouteID)), nil
			}
			return jsonResp(http.StatusOK, `{"routes":[]}`), nil
		}
		mu.Unlock()
		return baseExtra(r)
	}

	cloud := &lostCreateCloud{}
	prevEngine := toolEngine
	toolEngine = func(o map[string]any) (*engine.Engine, error) {
		e, err := prevEngine(o)
		if err != nil {
			return nil, err
		}
		if jc, ok := e.Cloud.(jsonCloud); ok {
			cloud.jsonCloud = jc
			e.Cloud = cloud
		}
		return e, nil
	}
	t.Cleanup(func() { toolEngine = prevEngine })

	cases := []struct {
		tool          string
		args          map[string]any
		wantNextTool  string
		wantUntrusted bool
	}{
		{
			tool:          "subnet_create",
			args:          map[string]any{"name": "lost-net", "cidr": "10.88.0.0/24", "vpc_id": parityVM, "confirmed": true},
			wantNextTool:  "list_subnets",
			wantUntrusted: true,
		},
		{
			tool:          "snat_create",
			args:          map[string]any{"name": "lost-snat", "availability_zone_id": pvZone, "confirmed": true},
			wantNextTool:  "snat_list",
			wantUntrusted: true,
		},
		{
			tool:          "image_create",
			args:          map[string]any{"name": "lost-img", "disk_id": parityVM, "confirmed": true},
			wantNextTool:  "image_get",
			wantUntrusted: true,
		},
		{
			tool:          "ca_deploy",
			args:          map[string]any{"name": "lost-app", "image": "nginx:1.27", "confirmed": true},
			wantNextTool:  "ca_get",
			wantUntrusted: false,
		},
		{
			tool:          "cert_issue_le",
			args:          map[string]any{"name": "lost-cert", "dns_names": []any{"lost.example.com"}, "confirmed": true},
			wantNextTool:  "cert_get",
			wantUntrusted: true,
		},
		{
			tool:          "vpc_route_create",
			args:          map[string]any{"vpc_id": parityVM, "subnet": "10.99.0.0/24", "next_hop_vip_id": parityVM, "confirmed": true},
			wantNextTool:  "vpc_routes",
			wantUntrusted: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.tool, func(t *testing.T) {
			tl, ok := newRegistry().Lookup(tc.tool)
			if !ok {
				t.Fatalf("tool %q not found", tc.tool)
			}
			text, isErr := callWithApproval(tl, context.Background(), tc.args)
			if isErr {
				t.Fatalf("%s lostCreate returned error: %s", tc.tool, text)
			}
			var answer map[string]any
			if err := json.Unmarshal([]byte(text), &answer); err != nil {
				t.Fatalf("unmarshal %s answer: %v\n%s", tc.tool, err, text)
			}
			if answer["status"] != "creating" {
				t.Fatalf("%s status = %v, want creating\n%s", tc.tool, answer["status"], text)
			}
			if answer["next_tool"] != tc.wantNextTool {
				t.Fatalf("%s next_tool = %v, want %q\n%s", tc.tool, answer["next_tool"], tc.wantNextTool, text)
			}
			if problem := nextStepProblem(tc.tool, answer, registry, groupOp); problem != "" {
				t.Fatalf("%s lostCreate failed nextStepProblem: %s\n%s", tc.tool, problem, text)
			}
			u, _ := answer["_untrusted"].([]any)
			hasUntrusted := slices.Contains(u, any("next_args"))
			if tc.wantUntrusted && !hasUntrusted {
				t.Fatalf("%s lostCreate next_args missing from _untrusted: %v\n%s", tc.tool, u, text)
			}
		})
	}
}

// TestNextStep_InvalidIDsAcrossCLIAndMCP verifies end-to-end across CLI --json
// and MCP stdio that placeholder IDs ("<nil>", "null", "nil", "   ") are never
// propagated into next_args or top-level operation_id/image_id for async tools
// (cert_issue_le, cert_renew, vpc_route_delete, image_create, ca_deploy), and
// that non-UUID image_create IDs ("qa-op-17", "123") never emit image_get with
// a non-UUID image_id and never cause a USAGE error when invoking next_tool.
func TestNextStep_InvalidIDsAcrossCLIAndMCP(t *testing.T) {
	registry := map[string]nextStepToolInfo{}
	groupOp := map[string]bool{}
	for _, tl := range newRegistry().Tools() {
		registry[tl.Name] = nextStepToolInfo{group: tl.Group, mutating: tl.Mutating, tool: tl}
		if strings.HasSuffix(tl.Name, "_operation") && !tl.Mutating {
			groupOp[tl.Group] = true
		}
	}

	callMCPJSON := func(t *testing.T, srv parityMCP, tool string, args map[string]any) (map[string]any, bool, string) {
		t.Helper()
		invoke := stdioRaw
		if tool == "image_create" && args["confirmed"] == true {
			invoke = approvedStdioRaw
		}
		raw := string(invoke(t, srv.stdio, tool, args))
		var env struct {
			Result struct {
				IsError bool `json:"isError"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		if err := json.Unmarshal([]byte(raw), &env); err != nil {
			t.Fatalf("MCP %s invalid JSON: %v (%q)", tool, err, raw)
		}
		if len(env.Result.Content) == 0 {
			t.Fatalf("MCP %s empty content: %s", tool, raw)
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(env.Result.Content[0].Text), &payload); err != nil {
			t.Fatalf("MCP %s content invalid JSON: %v (%q)", tool, err, env.Result.Content[0].Text)
		}
		return payload, env.Result.IsError, env.Result.Content[0].Text
	}

	verifyNoInvalidIDAndCallableNextStep := func(t *testing.T, srv parityMCP, tool, badID string, payload map[string]any, isErr bool, rawText string) {
		t.Helper()
		trimmedBad := strings.TrimSpace(badID)
		if nextTool, _ := payload["next_tool"].(string); nextTool != "" {
			if problem := nextStepProblem(tool, payload, registry, groupOp); problem != "" {
				t.Fatalf("%s(%q) failed nextStepProblem: %s\n%s", tool, badID, problem, rawText)
			}
			nextArgs, _ := payload["next_args"].(map[string]any)
			if tool == "image_create" && nextTool == "image_get" {
				t.Fatalf("image_create(%q) must not emit image_get with non-UUID/placeholder id: %s", badID, rawText)
			}
			if trimmedBad != "" {
				for k, v := range nextArgs {
					if s, ok := v.(string); ok && strings.EqualFold(strings.TrimSpace(s), trimmedBad) {
						t.Fatalf("%s(%q) leaked invalid id into next_args[%q]=%q: %s", tool, badID, k, s, rawText)
					}
				}
			}
			// Invoke the emitted next_tool over MCP stdio and assert it never fails with USAGE.
			followPayload, followErr, followRaw := callMCPJSON(t, srv, nextTool, nextArgs)
			if followErr && followPayload["reason"] == clerrors.CodeUsage {
				t.Fatalf("%s(%q) emitted next_tool=%s next_args=%v which failed MCP with USAGE:\n%s", tool, badID, nextTool, nextArgs, followRaw)
			}
		} else if !isErr {
			t.Fatalf("%s(%q) succeeded without next_tool: %s", tool, badID, rawText)
		}
		if opID, _ := payload["operation_id"].(string); opID != "" && trimmedBad != "" && strings.EqualFold(strings.TrimSpace(opID), trimmedBad) {
			t.Fatalf("%s(%q) leaked invalid operation_id=%q: %s", tool, badID, opID, rawText)
		}
	}

	placeholders := []string{"<nil>", "null", "nil", "   "}

	t.Run("placeholders_across_five_async_tools", func(t *testing.T) {
		toolCases := []struct {
			tool      string
			args      map[string]any
			cliArgs   []string
			method    string
			pathMatch func(string) bool
			wantErr   bool
		}{
			{
				tool:      "cert_issue_le",
				args:      map[string]any{"name": "cert-bad-id", "dns_names": []any{"bad.example.com"}},
				cliArgs:   []string{"tools", "call", "cert_issue_le", "--args-json", `{"name":"cert-bad-id","dns_names":["bad.example.com"]}`, "--yes", "--json"},
				method:    http.MethodPost,
				pathMatch: func(p string) bool { return p == "/v1/certificate:issue_lenc_cert" },
				wantErr:   true,
			},
			{
				tool:      "cert_renew",
				args:      map[string]any{"certificate_id": parityVM},
				cliArgs:   []string{"tools", "call", "cert_renew", "--args-json", fmt.Sprintf(`{"certificate_id":%q}`, parityVM), "--yes", "--json"},
				method:    http.MethodPost,
				pathMatch: func(p string) bool { return p == "/v1/certificate/"+parityVM+":renew" },
				wantErr:   false,
			},
			{
				tool:      "vpc_route_delete",
				args:      map[string]any{"vpc_id": parityVM, "route_id": parityVM},
				cliArgs:   []string{"tools", "call", "vpc_route_delete", "--args-json", fmt.Sprintf(`{"vpc_id":%q,"route_id":%q}`, parityVM, parityVM), "--yes", "--json"},
				method:    http.MethodDelete,
				pathMatch: func(p string) bool { return p == "/v1/vpcs/"+parityVM+"/routes/static/"+parityVM },
				wantErr:   false,
			},
			{
				tool:      "image_create",
				args:      map[string]any{"name": "img-bad-id", "disk_id": parityVM, "zone": "ru.AZ-1"},
				cliArgs:   []string{"tools", "call", "image_create", "--args-json", fmt.Sprintf(`{"name":"img-bad-id","disk_id":%q,"zone":"ru.AZ-1"}`, parityVM), "--yes", "--json"},
				method:    http.MethodPost,
				pathMatch: func(p string) bool { return p == "/api/v1/images" },
				wantErr:   true,
			},
			{
				tool:      "ca_deploy",
				args:      map[string]any{"name": "ca-bad-id", "image": "nginx:1.27"},
				cliArgs:   []string{"ca", "deploy", "ca-bad-id", "--image", "nginx:1.27", "--yes", "--json"},
				method:    http.MethodPost,
				pathMatch: func(p string) bool { return p == "/v2/containers" },
				wantErr:   true,
			},
		}

		for _, tc := range toolCases {
			ids := placeholders
			if tc.tool == "vpc_route_delete" {
				ids = append(slices.Clone(ids), "")
			}
			for _, badID := range ids {
				t.Run(fmt.Sprintf("%s_%q", tc.tool, badID), func(t *testing.T) {
					blankRouteOp := tc.tool == "vpc_route_delete" && strings.TrimSpace(badID) == ""
					wantErr := tc.wantErr || blankRouteOp
					w, _ := withJSONWorld(t)
					origExtra := w.rt.extra
					w.rt.extra = func(r *http.Request) (*http.Response, error) {
						if r.Method == tc.method && tc.pathMatch(r.URL.Path) {
							return httpFault(http.StatusOK, fmt.Sprintf(`{"id":%q,"done":false}`, badID))(r)
						}
						if tc.tool == "ca_deploy" && r.Method == http.MethodGet && r.URL.Path == "/v2/containers" {
							return httpFault(http.StatusOK, `{"data":[]}`)(r)
						}
						if tc.tool == "cert_issue_le" && r.Method == http.MethodGet && r.URL.Path == "/v1/certificate" {
							return httpFault(http.StatusOK, `{"items":[]}`)(r)
						}
						if tc.tool == "image_create" && r.Method == http.MethodGet && r.URL.Path == "/api/v1/images" {
							return httpFault(http.StatusOK, `{"items":[],"total":0}`)(r)
						}
						return origExtra(r)
					}
					srv := parityServers(t)

					// 1. MCP stdio
					mcpArgs := maps.Clone(tc.args)
					mcpArgs["confirmed"] = true
					payload, isErr, rawText := callMCPJSON(t, srv, tc.tool, mcpArgs)
					if isErr != wantErr {
						t.Fatalf("MCP %s(%q): isErr=%v, want %v\n%s", tc.tool, badID, isErr, wantErr, rawText)
					}
					if blankRouteOp {
						reason, _ := payload["reason"].(string)
						if reason != clerrors.CodeAPIError || !intent.OutcomeUnknown(reason, 0) || payload["next_tool"] != "vpc_routes" || payload["operation_id"] != nil {
							t.Fatalf("expected unknown route deletion and a route lookup: %s", rawText)
						}
					}
					verifyNoInvalidIDAndCallableNextStep(t, srv, tc.tool, badID, payload, isErr, rawText)

					// 2. CLI --json
					forgetRun(w)
					code, out, errOut := runCLI(t, "", tc.cliArgs...)
					if wantErr {
						if blankRouteOp {
							env, ok := errorEnvelope(errOut)
							if !ok || env.Reason != clerrors.CodeAPIError || code != clerrors.ExitAPI {
								t.Fatalf("CLI %s(%q): expected API_ERROR, exit=%d (stdout=%s stderr=%s)", tc.tool, badID, code, out, errOut)
							}
						}
						if code == 0 {
							t.Fatalf("CLI %s(%q): expected non-zero exit, got 0 (stdout=%s stderr=%s)", tc.tool, badID, out, errOut)
						}
						if strings.Contains(out+"\n"+errOut, "<nil>") {
							t.Fatalf("CLI %s(%q) leaked <nil>: stdout=%s stderr=%s", tc.tool, badID, out, errOut)
						}
					} else {
						if code != 0 {
							t.Fatalf("CLI %s(%q): expected exit 0, got %d (stdout=%s stderr=%s)", tc.tool, badID, code, out, errOut)
						}
						var cliPayload map[string]any
						if err := json.Unmarshal([]byte(out), &cliPayload); err != nil {
							t.Fatalf("CLI %s(%q) invalid JSON stdout: %v (%q)", tc.tool, badID, err, out)
						}
						verifyNoInvalidIDAndCallableNextStep(t, srv, tc.tool, badID, cliPayload, false, out)
					}
				})
			}
		}
	})

	t.Run("image_create_non_uuid_ids_never_emit_broken_image_get", func(t *testing.T) {
		for _, nonUUID := range []string{"qa-op-17", "123"} {
			for _, listed := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s_listed_%v", nonUUID, listed), func(t *testing.T) {
					w, _ := withJSONWorld(t)
					origExtra := w.rt.extra
					posted := false
					w.rt.extra = func(r *http.Request) (*http.Response, error) {
						switch {
						case r.Method == http.MethodPost && r.URL.Path == "/api/v1/images":
							posted = true
							return httpFault(http.StatusOK, fmt.Sprintf(`{"id":%q,"name":"img-non-uuid","status":"building"}`, nonUUID))(r)
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/images":
							if posted && listed {
								return httpFault(http.StatusOK, fmt.Sprintf(`{"items":[{"id":%q,"name":"img-non-uuid","type":"private","status":"building"}],"total":1}`, nonUUID))(r)
							}
							return httpFault(http.StatusOK, `{"items":[],"total":0}`)(r)
						default:
							return origExtra(r)
						}
					}
					srv := parityServers(t)

					// 1. MCP stdio
					payload, isErr, rawText := callMCPJSON(t, srv, "image_create", map[string]any{
						"name": "img-non-uuid", "disk_id": parityVM, "zone": "ru.AZ-1", "confirmed": true,
					})
					if listed {
						if isErr {
							t.Fatalf("MCP image_create(%q, listed=true) returned error: %s", nonUUID, rawText)
						}
						if payload["next_tool"] != "image_list" {
							t.Fatalf("MCP image_create(%q, listed=true) next_tool = %v, want image_list: %s", nonUUID, payload["next_tool"], rawText)
						}
					} else if !isErr || payload["reason"] != clerrors.CodeAPIError {
						t.Fatalf("MCP image_create(%q, listed=false) want API_ERROR, got isErr=%v: %s", nonUUID, isErr, rawText)
					}
					verifyNoInvalidIDAndCallableNextStep(t, srv, "image_create", nonUUID, payload, isErr, rawText)

					// 2. CLI --json
					forgetRun(w)
					posted = false
					argsJSON := fmt.Sprintf(`{"name":"img-non-uuid","disk_id":%q,"zone":"ru.AZ-1"}`, parityVM)
					code, out, errOut := runCLI(t, "", "tools", "call", "image_create", "--args-json", argsJSON, "--yes", "--json")
					if listed {
						if code != 0 {
							t.Fatalf("CLI image_create(%q, listed=true) exit=%d: stdout=%s stderr=%s", nonUUID, code, out, errOut)
						}
						var cliPayload map[string]any
						if err := json.Unmarshal([]byte(out), &cliPayload); err != nil {
							t.Fatalf("CLI image_create(%q, listed=true) invalid JSON: %v (%q)", nonUUID, err, out)
						}
						if cliPayload["next_tool"] != "image_list" {
							t.Fatalf("CLI image_create(%q, listed=true) next_tool=%v, want image_list: %s", nonUUID, cliPayload["next_tool"], out)
						}
						verifyNoInvalidIDAndCallableNextStep(t, srv, "image_create", nonUUID, cliPayload, false, out)
					} else if code != clerrors.ExitAPI {
						t.Fatalf("CLI image_create(%q, listed=false) exit=%d, want %d: stdout=%s stderr=%s", nonUUID, code, clerrors.ExitAPI, out, errOut)
					}
				})
			}
		}
	})
}
