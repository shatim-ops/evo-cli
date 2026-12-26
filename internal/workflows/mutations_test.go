// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package workflows

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The weekly mutation run (release plan 1.6) breaks each place of
// .github/mutations.tsv and wants its test red.
func TestWorkflows_WeeklyMutation(t *testing.T) {
	w := weeklyWorkflow(t, "weekly-mutation.yml")
	if !runsStep(w, ".github/scripts/mutate.sh .github/mutations.tsv") {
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
	if readWorkflows(t)["weekly-issue.yml"].Jobs["issue"].If != "github.ref == 'refs/heads/main'" {
		t.Error("weekly-issue: only main can publish failures")
	}
}

// Windows installations may expose Python 3 as python.exe only.
func python3Command() string {
	if _, err := exec.LookPath("python3"); err != nil {
		return "python"
	}
	return "python3"
}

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
				if strings.TrimSpace(step.Run) != `PATH="$(go env GOPATH)/bin:$PATH" python3 scripts/check-gateway.py` || step.ContinueOnError || !installed {
					continue
				}
				if name == "ci.yml" {
					found = step.If == "runner.os == 'Linux'"
				} else {
					found = i > 0 && job.Steps[i-1].Run == ".github/scripts/mutate.sh .github/mutations.tsv" && step.If == ""
				}
			}
		}
		if !found {
			t.Errorf("%s: missing gateway checks after setup", name)
		}
	}
	cmd := exec.Command(python3Command(), "-I", "-c", `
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
