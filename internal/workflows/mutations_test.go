// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package workflows

import (
	"errors"
	"go/constant"
	"go/token"
	"go/types"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// The weekly mutation run (release plan 1.6) breaks each place of
// .github/mutations.tsv and wants its test red.
func TestWorkflows_WeeklyMutation(t *testing.T) {
	w := weeklyWorkflow(t, "weekly-mutation.yml")
	if !runsStep(w, mutationCommand) {
		t.Error("weekly-mutation: no step runs .github/scripts/mutate.sh .github/mutations.tsv")
	}
	job := w.Jobs["mutate"]
	dispatch, _ := w.On["workflow_dispatch"].(map[string]any)
	inputs, _ := dispatch["inputs"].(map[string]any)
	sha, _ := inputs["expected_sha"].(map[string]any)
	if sha["type"] != "string" || sha["required"] != false || job.If != "github.ref == 'refs/heads/main' || github.event_name == 'workflow_dispatch'" {
		t.Error("weekly-mutation: missing optional candidate SHA or dispatch gate")
	}
	if len(job.Steps) < 2 || !strings.HasPrefix(job.Steps[0].Uses, "actions/checkout@") || job.Steps[0].With["ref"] != "${{ inputs.expected_sha || github.ref }}" ||
		job.Steps[1].Env["EVO_EXPECTED_COMMIT"] != "${{ inputs.expected_sha || github.sha }}" || !strings.Contains(job.Steps[1].Run, ".github/scripts/build_commit.sh") {
		t.Error("weekly-mutation: verify checkout before running the candidate")
	}
	report := w.Jobs["report"]
	if report.Uses != "./.github/workflows/weekly-issue.yml" || report.With["expected_sha"] != "${{ inputs.expected_sha }}" {
		t.Error("weekly-mutation: forward the candidate SHA to the issue workflow")
	}
	issue := readWorkflows(t)["weekly-issue.yml"]
	call, _ := issue.On["workflow_call"].(map[string]any)
	params, _ := call["inputs"].(map[string]any)
	pin, _ := params["expected_sha"].(map[string]any)
	if pin["type"] != "string" || pin["required"] != false || pin["default"] != "" {
		t.Error("weekly-issue: other weekly workflows omit the SHA")
	}
	gate := issue.Jobs["issue"].If
	const onlyMain = "github.ref == 'refs/heads/main' && (github.event_name == 'schedule' || inputs.expected_sha == '' || inputs.expected_sha == github.sha)"
	if gate != onlyMain {
		t.Errorf("weekly-issue: unexpected ref or SHA gate %q", gate)
	}
	// An explicit candidate does not change the event ref. Evaluate the
	// reusable workflow's actual condition with the caller's event context.
	const main = "refs/heads/main"
	const branch = "refs/heads/candidate"
	head, other := strings.Repeat("a", 40), strings.Repeat("b", 40)
	for _, tc := range []struct {
		ref, event, pin string
		want            bool
	}{
		{main, "schedule", "", true},
		{main, "workflow_dispatch", "", true},
		{main, "workflow_dispatch", head, true},
		{main, "workflow_dispatch", other, false},
		{branch, "workflow_dispatch", "", false},
		{branch, "workflow_dispatch", head, false},
		{branch, "schedule", "", false},
	} {
		expr := strings.NewReplacer("github.ref", strconv.Quote(tc.ref), "github.event_name", strconv.Quote(tc.event),
			"github.sha", strconv.Quote(head), "inputs.expected_sha", strconv.Quote(tc.pin), "'", `"`).Replace(gate)
		result, err := types.Eval(token.NewFileSet(), nil, token.NoPos, expr)
		if err != nil || result.Value == nil || result.Value.Kind() != constant.Bool || constant.BoolVal(result.Value) != tc.want {
			t.Errorf("weekly-issue %+v: got %v (%v)", tc, result.Value, err)
		}
	}
}

// WindowsApps may resolve python3 to a Store stub. Probe the interpreter
// in the same isolated UTF-8 mode used by both offline checks.
func findPython3(goos string, probe func(string) bool) (string, error) {
	candidates := []string{"python3", "python"}
	if goos == "windows" {
		slices.Reverse(candidates)
	}
	for _, cand := range candidates {
		if probe(cand) {
			return cand, nil
		}
	}
	return "", errors.New("no working Python 3 interpreter with isolated UTF-8 mode")
}

var python3Command = sync.OnceValues(func() (string, error) {
	return findPython3(runtime.GOOS, func(cand string) bool {
		const check = "import sys; raise SystemExit(0 if sys.version_info[0] >= 3 else 1)"
		return exec.Command(cand, "-I", "-X", "utf8", "-c", check).Run() == nil
	})
})

func isolatedPython(t *testing.T, args ...string) *exec.Cmd {
	t.Helper()
	python, err := python3Command()
	if err != nil {
		t.Fatal(err)
	}
	return exec.Command(python, append([]string{"-I", "-X", "utf8"}, args...)...)
}

func TestWorkflows_Python3Interpreter(t *testing.T) {
	for _, tc := range []struct {
		os, working, probes string
	}{
		{"windows", "python", "python"},
		{"windows", "python3", "python python3"},
		{"linux", "python", "python3 python"},
		{"windows", "", "python python3"},
	} {
		var probes []string
		got, err := findPython3(tc.os, func(cand string) bool {
			probes = append(probes, cand)
			return cand == tc.working
		})
		if got != tc.working || (err != nil) != (tc.working == "") || strings.Join(probes, " ") != tc.probes {
			t.Errorf("Python selection %+v: tried %v, got %q (%v)", tc, probes, got, err)
		}
	}
	cmd := isolatedPython(t, "-c", `import sys
assert sys.flags.isolated and sys.flags.utf8_mode
assert sys.stdin.read() == "проверка"`)
	cmd.Stdin = strings.NewReader("проверка")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("isolated UTF-8 Python: %v: %s", err, out)
	}
}

const (
	gatewayCommand  = `PATH="$(go env GOPATH)/bin:$PATH" python3 scripts/check-gateway.py`
	mutationCommand = ".github/scripts/mutate.sh .github/mutations.tsv"
)

// Use the script's actual list and its baseline check: -run alone also
// succeeds when a nested subtest disappears.
func TestWorkflows_GatewayNegativeControls(t *testing.T) {
	ws := readWorkflows(t)
	for _, name := range []string{"ci.yml", "weekly-mutation.yml"} {
		found := false
		for _, job := range ws[name].Jobs {
			installed := false
			for i, step := range job.Steps {
				if strings.Contains(step.Run, "go install golang.org/x/tools/cmd/deadcode@v0.38.0") {
					installed = true
				}
				if strings.TrimSpace(step.Run) != gatewayCommand || step.ContinueOnError || !installed {
					continue
				}
				if name == "ci.yml" {
					found = step.If == "runner.os == 'Linux'"
				} else {
					found = i > 0 && job.Steps[i-1].Run == mutationCommand && step.If == ""
				}
			}
		}
		if !found {
			t.Errorf("%s: missing gateway checks after setup", name)
		}
	}
	cmd := isolatedPython(t, "-c", `
import runpy
g = runpy.run_path("scripts/check-gateway.py")
controls = g["CONTROLS"]
if len(controls) < 6:
    raise ValueError("missing controls")
for package, test in sorted({(c[3], c[4]) for c in controls}):
    g["check"](g["ROOT"], package, test)
`)
	cmd.Dir = "../.."
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("gateway targets: %v: %s", err, out)
	}
}

// The release must run both checks in order, with neither failure ignored.
func releaseMutationStep(ci workflow) int {
	job := ci.Jobs["test"]
	if _, ok := ci.On["workflow_call"]; !ok || job.ContinueOnError {
		return -1
	}
	for i, step := range job.Steps {
		if i == 0 || step.ContinueOnError || !slices.ContainsFunc(strings.Split(step.Run, "\n"), func(line string) bool {
			return strings.TrimSpace(line) == mutationCommand
		}) {
			continue
		}
		prev := job.Steps[i-1]
		if strings.TrimSpace(prev.Run) == gatewayCommand && prev.If == "runner.os == 'Linux'" && !prev.ContinueOnError {
			return i
		}
	}
	return -1
}

func TestWorkflows_ReleaseMutationGate(t *testing.T) {
	ws := readWorkflows(t)
	ci := ws["ci.yml"]
	release := ws["release.yml"]
	if release.Jobs["ci"].Uses != "./.github/workflows/ci.yml" {
		t.Fatal("release.yml: ci must call ci.yml")
	}
	index := releaseMutationStep(ci)
	if index < 0 {
		t.Fatal("ci.yml: workflow_call must run gateway controls followed by the mutation gate")
	}
	job := ci.Jobs["test"]
	// workflow_call keeps the caller's workflow and event. A direct CI
	// dispatch on the same tag must not run the release-only step.
	const tag = "refs/tags/v1.11.0"
	for _, tc := range []struct {
		caller, event, ref, os string
		want                   bool
	}{
		{release.Name, "push", tag, "Linux", true},
		{release.Name, "workflow_dispatch", tag, "Linux", true},
		{release.Name, "workflow_dispatch", "refs/heads/main", "Linux", false},
		{release.Name, "push", tag, "Windows", false},
		{release.Name, "push", tag, "macOS", false},
		{ci.Name, "workflow_dispatch", tag, "Linux", false},
		{ci.Name, "pull_request", "refs/pull/1/merge", "Linux", false},
		{ci.Name, "push", "refs/heads/main", "Linux", false},
		{ci.Name, "schedule", "refs/heads/main", "Linux", false},
	} {
		expr := strings.NewReplacer(
			"startsWith(github.ref, 'refs/tags/v')", strconv.FormatBool(strings.HasPrefix(tc.ref, "refs/tags/v")),
			"github.workflow", strconv.Quote(tc.caller), "github.event_name", strconv.Quote(tc.event),
			"runner.os", strconv.Quote(tc.os), "'", `"`,
		).Replace(job.Steps[index].If)
		result, err := types.Eval(token.NewFileSet(), nil, token.NoPos, expr)
		if err != nil || result.Value == nil || result.Value.Kind() != constant.Bool || constant.BoolVal(result.Value) != tc.want {
			t.Errorf("release mutations %+v: got %v (%v)", tc, result.Value, err)
		}
	}
	for _, i := range []int{index - 1, index} {
		step := job.Steps[i]
		t.Run("without "+step.Name, func(t *testing.T) {
			short := job
			short.Steps = slices.Delete(slices.Clone(job.Steps), i, i+1)
			ci.Jobs["test"] = short
			if releaseMutationStep(ci) >= 0 {
				t.Errorf("missing %q went unnoticed", step.Name)
			}
		})
	}
}

// A mutation that no longer applies rots silently until the weekly run:
// on every change, each line of .github/mutations.tsv finds its text in
// its file exactly once, its replacement differs, and the test its -run
// names exists in its package.
func TestWorkflows_MutationsApply(t *testing.T) {
	root := filepath.Join("..", "..")
	b, err := os.ReadFile(filepath.Join(root, ".github", "mutations.tsv"))
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{}
	n := 0
	for i, line := range strings.Split(string(b), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Split(line, "\t")
		if len(f) != 6 {
			t.Errorf("mutations.tsv:%d: %d fields, want 6 (id, file, find, replace, package, -run)", i+1, len(f))
			continue
		}
		id, file, find, replace, pkg, run := f[0], f[1], f[2], f[3], f[4], f[5]
		n++
		if ids[id] {
			t.Errorf("mutations.tsv:%d: id %s twice", i+1, id)
		}
		ids[id] = true
		src, err := os.ReadFile(filepath.Join(root, file))
		switch {
		case err != nil:
			t.Errorf("%s: %v", id, err)
		case strings.Count(string(src), find) != 1:
			t.Errorf("%s: %q is in %s %d times, want once — the code moved: follow it", id, find, file, strings.Count(string(src), find))
		case find == replace:
			t.Errorf("%s: the replacement is the text itself", id)
		}
		if _, err := regexp.Compile(run); err != nil {
			t.Errorf("%s: -run %q: %v", id, run, err)
			continue
		}
		if !testExists(t, filepath.Join(root, strings.TrimPrefix(pkg, "./")), run) {
			t.Errorf("%s: no test of %s matches -run %s", id, pkg, run)
		}
	}
	if n == 0 {
		t.Error("mutations.tsv: no mutation")
	}
}

// testExists reports whether a Test function of the package in dir matches
// the -run expression run.
func testExists(t *testing.T, dir, run string) bool {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	re := regexp.MustCompile(run)
	fn := regexp.MustCompile(`(?m)^func (Test\w+)\(t \*testing\.T\)`)
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range fn.FindAllStringSubmatch(string(b), -1) {
			if re.MatchString(m[1]) {
				return true
			}
		}
	}
	return false
}

// Release plan 1.6, «храповики со сроком»: the deadlines of the lists of
// misses fail a weekly run, not a PR — EVO_MISS_DEADLINE=1 only there.
func TestWorkflows_WeeklyMisses(t *testing.T) {
	w := weeklyWorkflow(t, "weekly-misses.yml")
	if !runsStep(w, "-run '^TestMisses_HaveADeadline$'") {
		t.Error("weekly-misses: no step runs TestMisses_HaveADeadline")
	}
	strict := false
	for _, j := range w.Jobs {
		for _, s := range j.Steps {
			strict = strict || strings.Contains(s.Run, "TestMisses_HaveADeadline") && s.Env["EVO_MISS_DEADLINE"] == "1"
		}
	}
	if !strict {
		t.Error("weekly-misses: TestMisses_HaveADeadline without EVO_MISS_DEADLINE=1 only logs")
	}
	for name, wf := range readWorkflows(t) {
		if name == "weekly-misses.yml" {
			continue
		}
		for _, j := range wf.Jobs {
			for _, s := range j.Steps {
				if s.Env["EVO_MISS_DEADLINE"] != "" || strings.Contains(s.Run, "EVO_MISS_DEADLINE") {
					t.Errorf("%s, %s: the deadlines fail the weekly run only", name, s.Name)
				}
			}
		}
	}
}
