// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package workflows

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func TestWorkflows_CloudModules(t *testing.T) {
	w := readWorkflows(t)["cloud-e2e-modules.yml"]
	dispatch, ok := w.On["workflow_dispatch"].(map[string]any)
	inputs, _ := dispatch["inputs"].(map[string]any)
	if len(w.On) != 1 || !ok || len(inputs) > 8 {
		t.Fatal("modules must be manual only, with <=8 inputs")
	}
	for _, key := range []string{"expected_cli_sha", "expected_index_sha256", "catalog_bundle_path", "modules", "probe_stage"} {
		v, _ := inputs[key].(map[string]any)
		if v["required"] != true {
			t.Errorf("missing required %s", key)
		}
	}
	for key, opts := range map[string]string{
		"modules":             "[ledger]",
		"module_token_source": "[profile file env]",
		"probe_stage":         "[readonly isolation_neg crud_e2e]",
	} {
		v, _ := inputs[key].(map[string]any)
		if v["type"] != "choice" || fmt.Sprint(v["options"]) != opts {
			t.Errorf("unexpected choices for %s", key)
		}
	}
	cleanup, _ := inputs["cleanup_only"].(map[string]any)
	source, _ := inputs["module_token_source"].(map[string]any)
	if cleanup["type"] != "boolean" || cleanup["default"] != false || source["default"] != "profile" {
		t.Error("unsafe module defaults")
	}
	job := w.Jobs["modules"]
	perms, _ := job.Permissions.(map[string]any)
	if len(w.Jobs) != 1 || len(perms) != 1 || perms["contents"] != "read" || job.RunsOn != "ubuntu-24.04" || job.Environment != "cloud-e2e" || job.ContinueOnError {
		t.Fatal("modules job privileges or environment")
	}
	steps := job.Steps
	if len(steps) < 7 || !strings.HasPrefix(steps[0].Uses, "actions/checkout@") || steps[0].With["persist-credentials"] != false || steps[0].With["ref"] != "${{ github.sha }}" {
		t.Fatal("expected credential-free checkout of event commit")
	}
	gate := steps[1]
	if gate.Env["EVO_EXPECTED_COMMIT"] != "${{ inputs.expected_cli_sha }}" || gate.Env["EXPECTED_INDEX_SHA256"] != "${{ inputs.expected_index_sha256 }}" || gate.If != "" || gate.ContinueOnError ||
		!strings.Contains(gate.Run, ".github/scripts/build_commit.sh") || !strings.Contains(steps[3].Run, "cloud-modules.py verify") || steps[3].If != "" || steps[3].Env["EXPECTED_INDEX_SHA256"] != "${{ inputs.expected_index_sha256 }}" {
		t.Fatal("verify both pins immediately after checkout")
	}
	var order []string
	for _, s := range steps {
		if strings.HasPrefix(s.Uses, "actions/checkout@") && s.With["persist-credentials"] != false {
			t.Fatal("checkout must not retain credentials")
		}
		if strings.Contains(s.Run, "build_evo.sh") && s.Env["EVO_BUILD_VERSION"] != "1.11.0-ci" {
			t.Error("expected a pinned non-dev release line")
		}
		if s.ContinueOnError || len(rawToLog(s.Run)) > 0 {
			t.Errorf("unsafe step %q", s.Name)
		}
		for _, cmd := range []string{"build_commit.sh", "cloud-modules.py verify", "build_evo.sh", "cloud-modules.py admit", "configure_safe.sh", "cloud-modules.py probe", "cloud-modules.py cleanup"} {
			if strings.Contains(s.Run, cmd) {
				order = append(order, cmd)
			}
		}
	}
	if strings.Join(order, " ") != "build_commit.sh cloud-modules.py verify build_evo.sh cloud-modules.py admit configure_safe.sh cloud-modules.py probe cloud-modules.py cleanup" || steps[len(steps)-1].If != "always()" {
		t.Fatalf("missing or reordered module gates: %v", order)
	}
}

func TestWorkflows_ModuleControls(t *testing.T) {
	script := filepath.Join("..", "..", ".github", "scripts", "cloud-modules_test.py")
	dispatch, _ := readWorkflows(t)["cloud-e2e-modules.yml"].On["workflow_dispatch"].(map[string]any)
	inputs, _ := dispatch["inputs"].(map[string]any)
	modules, _ := inputs["modules"].(map[string]any)
	if modules["type"] != "choice" {
		t.Fatal("expected module choices")
	}
	cmd := isolatedPython(t, script, fmt.Sprint(modules["options"]))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("offline module controls: %v: %s", err, out)
	}
}
