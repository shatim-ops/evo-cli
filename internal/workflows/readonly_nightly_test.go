// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package workflows

import (
	"fmt"
	"go/constant"
	"go/token"
	"go/types"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// cloud-e2e runs each night from main with the read-only key alone (plan
// 1.7, #717 p. 4): the job readonly — the reads of the API, the read-only
// tools, MCP over stdio and HTTP — and nothing that creates. The nightly
// run creates no resource and spends nothing, so it needs no approval; a
// job with the key of changes (environment cloud-e2e) or with a resource
// of its own is off on schedule. Its concurrency group is its own: a run
// waiting for the owner's approval does not hold the nightly reads back,
// and the nightly reads do not hold a run back. A red nightly run reaches
// the issue «main красный: cloud-e2e» (main-red.yml), as a red ci does.
func TestWorkflows_NightlyCloudIsReadOnly(t *testing.T) {
	ws := readWorkflows(t)
	w := ws["cloud-e2e.yml"]
	if s, _ := w.On["schedule"].([]any); len(s) != 1 {
		t.Fatalf("cloud-e2e: schedule %v, want one nightly run", w.On["schedule"])
	}
	if strings.ReplaceAll(w.Concurrency.Group, " ", "") != "${{github.event_name=='schedule'&&'cloud-readonly-nightly'||inputs.cleanup_only&&'cloud-e2e-cleanup'||'cloud-e2e'}}" {
		t.Errorf("cloud-e2e: concurrency group %q, want its own group for the nightly run", w.Concurrency.Group)
	}
	ro, ok := w.Jobs["readonly"]
	if !ok || ro.Environment != "cloud-readonly" || strings.Contains(ro.If, "schedule") {
		t.Errorf("cloud-e2e: job readonly (environment %q, if %q) does not run on schedule with the read-only key", ro.Environment, ro.If)
	}
	// Pin the entire expression around the ref comparison as well. A valid
	// pair buried inside a wider OR must not grant the key to another ref.
	const pair = "(github.ref == 'refs/heads/main' || github.ref == 'refs/heads/release/1.11-gateway-integration')"
	if ro.If != "${{ !inputs.cleanup_only && "+pair+" && (github.event_name == 'workflow_dispatch' || github.ref == 'refs/heads/main') }}" {
		t.Errorf("readonly: unexpected event, ref or cleanup gate %q", ro.If)
	}
	pf := w.Jobs["preflight"]
	if pf.Environment != "${{ "+pair+" && 'cloud-readonly' || 'cloud-e2e' }}" || pf.If != "${{ github.event_name != 'schedule' && !inputs.cleanup_only }}" {
		t.Errorf("preflight: unexpected environment or trigger: %q, %q", pf.Environment, pf.If)
	}
	skipped := w.Jobs["readonly-skipped"]
	perm, ok := skipped.Permissions.(map[string]any)
	if !ok || len(perm) != 0 || skipped.Environment != "" || len(skipped.Env) != 0 || len(skipped.Steps) != 1 || len(skipped.Steps[0].Env) != 0 ||
		!strings.Contains(skipped.Steps[0].Run, "::notice::") || !strings.Contains(skipped.Steps[0].Run, "$GITHUB_STEP_SUMMARY") || strings.Contains(skipped.Steps[0].Run, "secrets.") {
		t.Error("expected an unprivileged readonly skip notice")
	}
	// Comparisons and boolean operators used by this gate have the same
	// truth table in Go. Substitute the event context into the YAML itself.
	for _, tc := range []struct {
		ref, event    string
		cleanup, want bool
	}{
		{"refs/heads/main", "workflow_dispatch", false, true},
		{"refs/heads/release/1.11-gateway-integration", "workflow_dispatch", false, true},
		{"refs/heads/release/other", "workflow_dispatch", false, false},
		{"refs/heads/release/other", "workflow_dispatch", true, false},
		{"refs/heads/release/1.10-integration", "workflow_dispatch", false, false},
		{"refs/pull/1/merge", "workflow_dispatch", false, false},
		{"refs/heads/main", "schedule", false, true},
		{"refs/heads/release/1.11-gateway-integration", "schedule", false, false},
		{"refs/heads/main", "workflow_dispatch", true, false},
		{"refs/heads/release/1.11-gateway-integration", "workflow_dispatch", true, false},
	} {
		for name, gate := range map[string]string{"readonly": ro.If, "readonly-skipped": skipped.If} {
			want := tc.want
			if name == "readonly-skipped" {
				want = tc.event == "workflow_dispatch" && !tc.cleanup && !tc.want
			}
			expr := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(gate, "${{"), "}}"))
			expr = strings.NewReplacer("github.ref", strconv.Quote(tc.ref), "github.event_name", strconv.Quote(tc.event),
				"inputs.cleanup_only", strconv.FormatBool(tc.cleanup), "'", `"`).Replace(expr)
			value, err := types.Eval(token.NewFileSet(), nil, token.NoPos, expr)
			if err != nil || value.Value.Kind() != constant.Bool || constant.BoolVal(value.Value) != want {
				t.Errorf("%s(ref=%s, event=%s, cleanup=%t): %v, %v; want %t", name, tc.ref, tc.event, tc.cleanup, value.Value, err, want)
			}
		}
	}
	if osJob := ws["cloud-readonly-os.yml"].Jobs["readonly"]; osJob.If != "${{ github.ref == 'refs/heads/main' }}" || osJob.Environment != "cloud-readonly" {
		t.Errorf("cloud-readonly-os: unexpected environment or ref: %q, %q", osJob.Environment, osJob.If)
	}
	if cleanup := w.Jobs["cleanup"]; len(needsOf(cleanup.Needs)) != 0 || cleanup.If != "${{ inputs.cleanup_only }}" {
		t.Errorf("cleanup must run independently: needs %v, if %q", cleanup.Needs, cleanup.If)
	}
	// off: the job does not run on schedule — its if says so, or it asks
	// for an input set to true (inputs are empty on schedule), or it needs
	// a job that is off.
	off := map[string]bool{}
	for changed := true; changed; {
		changed = false
		for name, j := range w.Jobs {
			if off[name] {
				continue
			}
			o := (name == "readonly-skipped" && strings.HasPrefix(j.If, "${{ github.event_name == 'workflow_dispatch' && ")) || strings.Contains(j.If, "github.event_name != 'schedule'") || strings.HasPrefix(j.If, "${{ inputs.")
			// A job skipped in its needs is skipped too, unless its if
			// runs it anyway (always(), !cancelled()).
			if !strings.Contains(j.If, "always()") && !strings.Contains(j.If, "cancelled()") {
				for _, n := range needsOf(j.Needs) {
					o = o || off[n]
				}
			}
			if o {
				off[name], changed = true, true
			}
		}
	}
	for name := range w.Jobs {
		if name != "readonly" && !off[name] {
			t.Errorf("cloud-e2e: job %s runs on schedule; the nightly run is the job readonly alone", name)
		}
	}

	red := ws["main-red.yml"]
	trig, _ := red.On["workflow_run"].(map[string]any)
	// The whole list is TestWorkflows_RedMainOpensAnIssue's; here — that the
	// nightly reading is in it.
	if followed, _ := trig["workflows"].([]any); !slices.Contains(followed, any("cloud-e2e")) {
		t.Errorf("main-red: follows %v, want cloud-e2e among them — a red nightly reading reaches no one", trig["workflows"])
	}
	for name, j := range red.Jobs {
		for _, s := range j.Steps {
			if strings.Contains(s.Run, "main_red.sh") && s.Env["WORKFLOW"] != "${{ github.event.workflow_run.name }}" {
				t.Errorf("main-red: job %s does not name the workflow of the run (WORKFLOW %q): a red cloud-e2e would be filed as ci", name, s.Env["WORKFLOW"])
			}
		}
	}
}

func needsOf(n any) []string {
	switch v := n.(type) {
	case string:
		return []string{v}
	case []any:
		out := make([]string, 0, len(v))
		for _, x := range v {
			out = append(out, fmt.Sprint(x))
		}
		return out
	}
	return nil
}
