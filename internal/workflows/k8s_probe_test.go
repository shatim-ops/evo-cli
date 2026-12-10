// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package workflows

import (
	"strings"
	"testing"
)

// The cluster of k8s-smoke is deleted by k8s-delete.sh, which repeats a
// refused delete when the state of the cluster changes and names what is
// left; with the probe Г-12 the wait covers an upgrade of the version too,
// and the project is counted before the cluster and after its delete: what
// the service itself makes (nodes, their disks, groups, balancers) no
// guard by the cluster's name sees (risk note 189, У2, У3). One delete and
// thirty minutes of reading left a billable cluster when the platform
// refused it once.
func TestWorkflows_K8sClusterDeleteOutlastsTheProbe(t *testing.T) {
	j, ok := readWorkflows(t)["cloud-e2e.yml"].Jobs["k8s-smoke"]
	if !ok {
		t.Fatal("cloud-e2e: no job k8s-smoke")
	}
	var del, save, check bool
	saveAt, createAt := -1, -1
	for i, s := range j.Steps {
		switch {
		case strings.Contains(s.Run, "k8s-delete.sh"):
			del = true
			if !strings.HasPrefix(s.If, "always()") {
				t.Errorf("k8s-smoke, %s: the delete runs only with if: always(), got %q", s.Name, s.If)
			}
			w := s.Env["K8S_DEL_WAIT"]
			if !strings.Contains(w, "g12") || !strings.Contains(w, "4200") {
				t.Errorf("k8s-smoke, %s: K8S_DEL_WAIT does not give the probe g12 the wait of an upgrade (4200 s): %q", s.Name, w)
			}
		case strings.Contains(s.Run, "k8s-footprint.sh save"):
			save, saveAt = true, i
		case strings.Contains(s.Run, "k8s-footprint.sh check"):
			check = true
			if !strings.HasPrefix(s.If, "always()") {
				t.Errorf("k8s-smoke, %s: the count after the delete runs only with if: always(), got %q", s.Name, s.If)
			}
		}
		if strings.Contains(s.Run, "k8s create") && createAt < 0 {
			createAt = i
		}
	}
	if !del {
		t.Error("k8s-smoke: the cluster is not deleted by k8s-delete.sh")
	}
	if !save || !check {
		t.Error("k8s-smoke: no count of the project before the cluster and after its delete (k8s-footprint.sh save, check)")
	}
	if save && createAt >= 0 && saveAt > createAt {
		t.Error("k8s-smoke: the count of the project comes after the cluster is created")
	}
	// 40 (cluster) + 30 (pool) + 35 (checks) + 90 (probe) + 70 (delete).
	if j.TimeoutMinutes < 265 {
		t.Errorf("k8s-smoke: timeout-minutes %d leaves no room for the delete after the probe g12", j.TimeoutMinutes)
	}
}

// Both upgrade paths share one cluster creation and the subsequent always()
// delete. A failed operation must leave time for that delete to finish.
func TestWorkflows_K8sUpgradeUsesExistingCluster(t *testing.T) {
	job := readWorkflows(t)["cloud-e2e.yml"].Jobs["k8s-smoke"]
	var catalog, create, raw, upgrade, cleanup int
	for i, step := range job.Steps {
		switch {
		case strings.Contains(step.Run, "evo k8s options --json"):
			catalog = i + 1
			if !strings.Contains(step.If, "' k8supgrade '") || !strings.Contains(step.Run, "./.github/scripts/k8sversion") ||
				!strings.Contains(step.Run, `"$RUNNER_TEMP/k8s-versions" catalog`) || !strings.Contains(step.Run, `"K8S_VERSION=$base"`) {
				t.Error("the upgrade slot must choose its base cluster version from the catalogue with the product comparator")
			}
		case strings.Contains(step.Run, "k8s create --name"):
			if create != 0 {
				t.Fatal("k8s-smoke creates a second cluster")
			}
			create = i + 1
		case strings.Contains(step.Run, "cloud-live.sh k8schange"):
			raw = i + 1
			if !strings.Contains(step.If, "!contains(format(' {0} ', inputs.probes), ' k8supgrade ')") {
				t.Error("the raw upgrade can run in the product upgrade slot")
			}
		case strings.Contains(step.Run, "cloud-live.sh k8supgrade"):
			upgrade = i + 1
			if !strings.Contains(step.If, "' k8supgrade '") || !strings.Contains(step.If, "!contains(format(' {0} ', inputs.probes), ' g12 ')") ||
				!strings.Contains(step.Run, `K8S_CLUSTER_ID="$CLUSTER_ID"`) {
				t.Error("the upgrade slot is unguarded or does not use this job's cluster")
			}
			budget := atoi(t, step.Env["K8S_BUDGET"])
			if budget <= 0 || step.TimeoutMinutes*60 <= budget || 40+30+35+step.TimeoutMinutes+70 > job.TimeoutMinutes {
				t.Error("the upgrade deadline leaves insufficient time for cleanup")
			}
		case strings.Contains(step.Run, "k8s-delete.sh"):
			cleanup = i + 1
			if !strings.HasPrefix(step.If, "always()") || !strings.Contains(step.Env["K8S_DEL_WAIT"], "' k8supgrade '") || !strings.Contains(step.Env["K8S_DEL_WAIT"], "4200") {
				t.Error("the upgrade cluster has no unconditional 70-minute delete")
			}
		}
	}
	if !(catalog > 0 && create > catalog && raw > create && upgrade > create && cleanup > upgrade && cleanup > raw) {
		t.Error("the base version must precede cluster creation and both upgrade paths must precede cleanup")
	}
}
