// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/httpretry"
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

// nextStepProblem reads the answer of a change that is going on: "" when
// it names the machine's next step (D69, nextStep), else what is wrong.
// One rule for the ways the platform reports a change: with an operation —
// the next step is that group's read-only *_operation with the id of the
// answer (except the explicitly declared operationCardFallback surface where
// the platform has no *_operation endpoint, which must use that card read
// tool with the matching resource identifier/name); without one (a VM's
// power: 204 and no id, D99) — the tool itself, whose repeat reads the state
// and waits without a write, or a tool that only reads. In every case
// next_args must satisfy the target tool schema.
func nextStepProblem(tool string, answer map[string]any, registry map[string]nextStepToolInfo, groupOp map[string]bool) string {
	next, _ := answer["next_tool"].(string)
	args, _ := answer["next_args"].(map[string]any)
	switch {
	case next == "":
		return "names no next_tool: the agent has nothing to call but a list"
	case len(args) == 0:
		return "names next_tool " + next + " without next_args"
	}
	nextInfo, known := registry[next]
	if !known {
		return "names next_tool " + next + ", which is not a tool of the registry"
	}
	if problem := nextStepArgsSchemaProblem(next, nextInfo, args); problem != "" {
		return problem
	}
	if op, _ := answer["operation_id"].(string); op != "" {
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
	} {
		if got := nextStepProblem(tc.tool, tc.answer, registry, groupOp); got == "" {
			t.Errorf("%s: nextStepProblem accepted invalid next step %v", tc.label, tc.answer)
		}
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
