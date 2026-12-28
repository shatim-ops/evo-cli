// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package workflows

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func guardFixture(t *testing.T, dir, name, contents string) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestWorkflows_BuildRejectsWrongCheckout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires bash")
	}
	dir := t.TempDir()
	const head = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const other = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	guardFixture(t, dir, "git", "#!/bin/sh\n[ \"$*\" = 'rev-parse HEAD' ] || exit 1\necho "+head+"\n")
	guardFixture(t, dir, "go", "#!/bin/sh\nexit 77\n")
	// Exercise the dispatch steps themselves. Only the mutation workflow
	// can explicitly select a revision other than the event's SHA.
	ws := readWorkflows(t)
	for _, tc := range []struct {
		workflow, job, event, sha, pin, index string
		success                               bool
	}{
		{"weekly-mutation.yml", "mutate", "workflow_dispatch", other, head, "", true},
		{"weekly-mutation.yml", "mutate", "workflow_dispatch", head, other, "", false},
		{"weekly-mutation.yml", "mutate", "schedule", other, head, "", false},
		{"cloud-e2e-modules.yml", "modules", "workflow_dispatch", head, head, strings.Repeat("a", 64), true},
		{"cloud-e2e-modules.yml", "modules", "workflow_dispatch", head, other, strings.Repeat("a", 64), false},
		{"cloud-e2e-modules.yml", "modules", "workflow_dispatch", other, head, strings.Repeat("a", 64), false},
		{"cloud-e2e-modules.yml", "modules", "workflow_dispatch", head, head, strings.Repeat("g", 64), false},
	} {
		steps := ws[tc.workflow].Jobs[tc.job].Steps
		if len(steps) < 2 {
			t.Fatalf("missing verification step in %s", tc.workflow)
		}
		cmd := exec.Command("bash", "-eo", "pipefail", "-c", steps[1].Run)
		cmd.Dir = "../.."
		cmd.Env = []string{"PATH=" + dir + ":" + os.Getenv("PATH"), "GITHUB_EVENT_NAME=" + tc.event, "GITHUB_SHA=" + tc.sha, "EVO_EXPECTED_COMMIT=" + tc.pin, "EXPECTED_INDEX_SHA256=" + tc.index}
		if out, err := cmd.CombinedOutput(); (err == nil) != tc.success {
			t.Errorf("dispatch pin %+v: %v %s", tc, err, out)
		}
	}
	var readonly string
	for _, step := range ws["cloud-readonly-os.yml"].Jobs["readonly"].Steps {
		if strings.Contains(step.Run, "go build ") {
			readonly = step.Run
		}
	}
	for name, script := range map[string]string{"cloud": ".github/scripts/build_evo.sh", "readonly": readonly} {
		for _, tc := range []struct {
			env  []string
			code int
		}{
			{nil, 77}, // Reached the go stub.
			{[]string{"GITHUB_SHA=" + head, "EVO_EXPECTED_COMMIT=" + head}, 77},
			{[]string{"GITHUB_SHA=" + other}, 1},
			{[]string{"GITHUB_SHA=" + other, "EVO_EXPECTED_COMMIT=" + head}, 1},
			{[]string{"GITHUB_SHA=" + head, "EVO_EXPECTED_COMMIT=" + other}, 1},
		} {
			cmd := exec.Command("bash", "-eo", "pipefail", "-c", script)
			cmd.Dir = "../.."
			cmd.Env = append([]string{"PATH=" + dir + ":" + os.Getenv("PATH"), "RUNNER_TEMP=" + dir}, tc.env...)
			out, err := cmd.CombinedOutput()
			if cmd.ProcessState.ExitCode() != tc.code || tc.code == 1 && !strings.Contains(string(out), "HEAD") {
				t.Errorf("%s %v: want exit %d, got %v: %s", name, tc.env, tc.code, err, out)
			}
		}
	}
}

// A failed diff or classifier must not look like an empty plan, even when
// the core job can run on its own.
func TestWorkflows_CloudE2EAreasFromBranch(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires bash")
	}
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("requires jq")
	}
	var plan string
	for _, step := range readWorkflows(t)["cloud-e2e.yml"].Jobs["live-plan"].Steps {
		if step.ID == "areas" {
			plan = step.Run
		}
	}
	for _, tc := range []struct {
		diff, classify string
		code           int
		want           string
	}{
		{"128", "0", 128, ""},
		{"0", "2", 2, ""},
		{"0", "0", 0, "areas=[\"dns\",\"s3\"]\n"},
	} {
		dir := t.TempDir()
		guardFixture(t, dir, "git", `#!/bin/sh
[ "$*" = "diff --name-only origin/main...HEAD" ] || exit 3
echo internal/dns/client.go
exit "$DIFF_CODE"
`)
		guardFixture(t, dir, ".github/scripts/classify.sh", `#!/bin/sh
read -r file
[ "$file" = internal/dns/client.go ] || exit 4
echo "before=dns e2e s3"
exit "$CLASSIFY_CODE"
`)
		guardFixture(t, dir, "output", "")
		cmd := exec.Command("bash", "-eo", "pipefail", "-c", plan)
		cmd.Dir = dir
		cmd.Env = []string{"PATH=" + dir + ":" + os.Getenv("PATH"), "E2E_CORE=true", "GITHUB_OUTPUT=output",
			"DIFF_CODE=" + tc.diff, "CLASSIFY_CODE=" + tc.classify}
		out, err := cmd.CombinedOutput()
		got, readErr := os.ReadFile(filepath.Join(dir, "output"))
		if readErr != nil || cmd.ProcessState.ExitCode() != tc.code || string(got) != tc.want {
			t.Errorf("live-plan %+v: %v, %s, output %q (%v)", tc, err, out, got, readErr)
		}
	}
}

func TestWorkflows_MutationRequiresSelectedFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires bash")
	}
	for _, bin := range []string{"jq", "python3"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("requires %s", bin)
		}
	}
	script, err := filepath.Abs("../../.github/scripts/mutate.sh")
	if err != nil {
		t.Fatal(err)
	}
	const target = `{"Action":"fail","Package":"p","Test":"TestTarget"}`
	for _, tc := range []struct {
		event string
		kill  bool
	}{
		{target, true},
		{`{"Action":"fail","Package":"p","Test":"TestOther"}`, false},
		{`{"Action":"fail","Package":"p","Test":"TestTarget/other"}` + "\n" + target, false},
		{`{"Action":"output","Package":"p","Output":"--- FAIL: TestTarget"}`, false},
		{`{"Action":"fail","Package":"p","FailedBuild":"p"}`, false},
	} {
		dir := t.TempDir()
		guardFixture(t, dir, "manifest", "sample\tfile\tbefore\tafter\t./p\t^TestTarget$\n")
		guardFixture(t, dir, "file", "before")
		guardFixture(t, dir, "git", "#!/bin/sh\nexit 0\n")
		guardFixture(t, dir, "go", `#!/bin/sh
[ "$1 $2" = "test -json" ] || exit 0
if [ "$(cat file)" = before ]; then
  echo '{"Action":"pass","Package":"p","Test":"TestTarget"}'
  echo '{"Action":"pass","Package":"p"}'
  exit 0
fi
printf '%s\n' "$EVENT"
echo '{"Action":"fail","Package":"p"}'
exit 1
`)
		cmd := exec.Command("bash", script, "manifest")
		cmd.Dir = dir
		cmd.Env = []string{"PATH=" + dir + ":" + os.Getenv("PATH"), "EVENT=" + tc.event, "GITHUB_STEP_SUMMARY=summary"}
		out, err := cmd.CombinedOutput()
		summary, readErr := os.ReadFile(filepath.Join(dir, "summary"))
		if readErr != nil || (err == nil) != tc.kill || strings.Contains(string(summary), "| убита |") != tc.kill {
			t.Errorf("%s: %v, %s, summary %q (%v)", tc.event, err, out, summary, readErr)
		}
	}
}
