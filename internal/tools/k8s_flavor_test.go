// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"strings"
	"testing"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/mk8s"
)

// The same public name can refer to different machines for masters and workers.
const k8sPurposeFlavors = `[
	{"flavorId":"gen-master","name":"gen-2-4","cpu":2,"ram":4,"purpose":"FLAVOR_PURPOSE_CONTROLPLANE"},
	{"flavorId":"low-master","name":"low-2-4","cpu":2,"ram":4,"purpose":"FLAVOR_PURPOSE_CONTROLPLANE"},
	{"flavorId":"low-worker","name":"low-2-4","cpu":2,"ram":4,"purpose":"FLAVOR_PURPOSE_DATAPLANE"},
	{"flavorId":"cost-worker","name":"lowcost10-2-4","cpu":2,"ram":4,"purpose":"FLAVOR_PURPOSE_DATAPLANE"},
	{"flavorId":"cost-master","name":"lowcost10-2-4","cpu":2,"ram":4,"purpose":"FLAVOR_PURPOSE_CONTROLPLANE"},
	{"flavorId":"worker-only","name":"worker-4-8","cpu":4,"ram":8,"purpose":"DATAPLANE"}
]`

func k8sFlavorArgs(tool, flavor string) map[string]any {
	args := map[string]any{}
	if tool == "k8s_add_nodepool" {
		args["cluster_id"], args["security_group_id"] = raCluster, "sg-1"
	} else {
		args["zone"], args["cluster_sa_id"] = "ru.AZ-1", raClusterSA
	}
	if flavor != "" {
		args["flavor"] = flavor
	}
	return args
}

func TestK8sFlavorPurpose_PlanPreviewAndRequest(t *testing.T) {
	for _, tc := range []struct{ tool, want, name, id string }{
		{"k8s_plan", "", "gen-2-4", "gen-master"},
		{"k8s_create", "", "gen-2-4", "gen-master"},
		{"k8s_add_nodepool", "", "low-2-4", "low-worker"},
		{"k8s_add_nodepool", "low-2-4", "low-2-4", "low-worker"},
		{"k8s_create", "low-2-4", "low-2-4", "low-master"},
		{"k8s_create", "lowcost10-2-4", "lowcost10-2-4", "cost-master"},
		{"k8s_plan", "lowcost10-2-4", "lowcost10-2-4", "cost-master"},
		{"k8s_add_nodepool", "lowcost10-2-4", "lowcost10-2-4", "cost-worker"},
	} {
		t.Run(tc.tool+"/"+tc.want, func(t *testing.T) {
			f := &raAPI{flavors: k8sPurposeFlavors}
			r := raRegistry(t, f, raCloud{subnets: raSubnets()}, nil)
			args := k8sFlavorArgs(tc.tool, tc.want)
			m, text, failed := callNamed(t, r, tc.tool, args)
			if f.postCount() != 0 {
				t.Fatal("write before consent")
			}
			if tc.tool == "k8s_plan" {
				if failed || m["flavor"] != tc.name || m["flavor_id"] != tc.id {
					t.Fatalf("want %s (%s) in plan: %s", tc.name, tc.id, text)
				}
				return
			}
			params := previewParams(t, m)
			if m["status"] != "confirmation_required" || params["flavor"] != tc.name || params["flavor_id"] != tc.id {
				t.Errorf("want %s (%s) in preview, got %v (%v)", tc.name, tc.id, params["flavor"], params["flavor_id"])
			}
			args["confirmed"] = true
			if id, ok := m["preview_id"].(string); ok {
				args["preview_id"] = id
			}
			if _, text, failed := callNamed(t, r, tc.tool, args); failed {
				t.Fatal(text)
			}
			var id any
			if tc.tool == "k8s_create" {
				cp, _ := f.post("/v3/clusters")["controlPlaneConfiguration"].(map[string]any)
				id = nested(cp, "sizingConfiguration", "flavorId")
			} else {
				id = nested(f.post("/v3/nodePools"), "machineConfiguration", "flavorId")
			}
			if f.postCount() != 1 || id != tc.id {
				t.Errorf("got %d POSTs, flavorId %v, want one POST with %s", f.postCount(), id, tc.id)
			}
		})
	}
}

func TestK8sFlavorPurpose_RefusedBeforeConsent(t *testing.T) {
	prev := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prev) })
	for _, lang := range []string{i18n.EN, i18n.RU} {
		i18n.SetLang(lang)
		for _, tc := range []struct{ tool, flavor, role string }{
			{"k8s_plan", "worker-4-8", i18n.T("control plane", "мастер")},
			{"k8s_create", "worker-4-8", i18n.T("control plane", "мастер")},
			{"k8s_add_nodepool", "gen-2-4", i18n.T("worker", "рабоч")},
		} {
			t.Run(lang+"/"+tc.tool, func(t *testing.T) {
				f := &raAPI{flavors: k8sPurposeFlavors}
				r := raRegistry(t, f, raCloud{subnets: raSubnets()}, nil)
				args := k8sFlavorArgs(tc.tool, tc.flavor)
				for _, confirmed := range []bool{false, true} {
					if confirmed {
						if tc.tool == "k8s_plan" {
							break
						}
						args["confirmed"] = true
					}
					m, text, failed := callNamed(t, r, tc.tool, args)
					msg := stringArg(m, "error")
					if !failed || m["reason"] != clierrors.CodeUsage || m["status"] == "confirmation_required" || m["preview"] != nil || f.postCount() != 0 ||
						!strings.Contains(msg, tc.flavor) || !strings.Contains(msg, tc.role) || !strings.Contains(stringArg(m, "hint"), i18n.T("k8s_options", "evo k8s options")) {
						t.Errorf("confirmed=%v, POSTs=%d: %s", confirmed, f.postCount(), text)
					}
				}
			})
		}
	}
}

// A missing purpose is the legacy catalogue format. An unrecognized value
// is not a declaration that the flavor works for either plane.
func TestPickK8sFlavorPurpose(t *testing.T) {
	for _, tc := range []struct {
		purpose          string
		masters, workers bool
	}{
		{"", true, true},
		{"controlPlane", true, false},
		{"FLAVOR_PURPOSE_controlplane", true, false},
		{"DataPlane", false, true},
		{"flavor_purpose_DATAPLANE", false, true},
		{"FLAVOR_PURPOSE_UNSPECIFIED", false, false},
		{"OTHER_DATAPLANE", false, false},
	} {
		for plane, allowed := range map[k8sFlavorPurpose]bool{k8sControlPlane: tc.masters, k8sDataPlane: tc.workers} {
			for _, want := range []string{"", "test"} {
				flavors := []mk8s.Flavor{{FlavorID: "fixture", Name: "test", CPU: 2, RAM: 4, Purpose: tc.purpose}}
				got, err := pickK8sFlavor(flavors, plane, want, 2, 4)
				if allowed && (err != nil || got.FlavorID != "fixture") || !allowed && (err == nil || got.FlavorID != "") {
					t.Errorf("purpose=%q for %s, want=%q: flavor=%q err=%v", tc.purpose, plane, want, got.FlavorID, err)
				}
			}
		}
	}
}

func TestK8sOptions_KeepsSameNameAcrossPurposes(t *testing.T) {
	f := &raAPI{flavors: k8sPurposeFlavors}
	r := raRegistry(t, f, raCloud{}, nil)
	m, text, failed := callNamed(t, r, "k8s_options", map[string]any{})
	if failed {
		t.Fatal(text)
	}
	rows, _ := m["flavors"].([]any)
	byID := map[string]string{}
	for _, row := range rows {
		flavor := row.(map[string]any)
		if flavor["name"] == "low-2-4" {
			byID[stringArg(flavor, "flavor_id")] = stringArg(flavor, "purpose")
		}
	}
	if len(byID) != 2 || byID["low-master"] != "FLAVOR_PURPOSE_CONTROLPLANE" || byID["low-worker"] != "FLAVOR_PURPOSE_DATAPLANE" {
		t.Fatal(text)
	}
}
