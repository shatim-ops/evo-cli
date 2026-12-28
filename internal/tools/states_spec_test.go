// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"testing"
)

// The world of a change carries its resource in every state of the
// specification (release plan 1.9, «Мир каждого ресурса несёт каждое
// состояние из спецификации»): on 12.11 three defects of one class were
// found by live runs and probes, not by tests — a finished operation with
// an error, a rule in the window of its deletion, a backup that is not
// «created» — and in each the world of the test had the resource only as
// ready. The states are Cloud.ru's own: scripts/api-contract-states.json
// holds the enums of its published specifications for the resources evo
// changes. Every tool that asks for consent names the enum its answer is
// decided by, and has a row — what it answers — for every state of it.

// specStatesOf names, for a tool that changes the cloud, the enum of the
// states of the resource its answer is decided by: a key of
// scripts/api-contract-states.json.
var specStatesOf = map[string]string{
	"ar_create": "ar:v1RegistryStatus", "ar_delete": "ar:v1RegistryStatus",

	"cert_delete": "certificatemanager:v1CertificateState", "cert_import": "certificatemanager:v1CertificateState",
	"cert_issue_le": "certificatemanager:v1CertificateState", "cert_renew": "certificatemanager:v1CertificateState",

	"close_ports": "compute:SecurityGroupRuleState", "open_ports": "compute:SecurityGroupRuleState",
	"sg_rule_create": "compute:SecurityGroupRuleState", "sg_rule_delete": "compute:SecurityGroupRuleState",

	"deploy": "compute:VmState", "deploy_apply": "compute:VmState", "destroy": "compute:VmState", "provision": "compute:VmState",
	"vm_start": "compute:VmState", "vm_stop": "compute:VmState", "vm_reboot": "compute:VmState", "vm_resize": "compute:VmState",

	"disk_attach": "compute:DiskState", "disk_create": "compute:DiskState", "disk_delete": "compute:DiskState",
	"disk_detach": "compute:DiskState", "disk_resize": "compute:DiskState",

	"fip_attach": "compute:FloatingIpState", "release_floating_ip": "compute:FloatingIpState",
	"snat_create": "compute:NATGatewayState", "snat_delete": "compute:NATGatewayState",
	"subnet_create": "compute:SubnetState", "subnet_delete": "compute:SubnetState",
	"vpc_route_create": "vpc:StaticRoute.status", "vpc_route_delete": "vpc:StaticRoute.status",

	"k8s_create": "mk8s:cloudru.containers.mk8s.v3.Cluster.status", "k8s_delete": "mk8s:cloudru.containers.mk8s.v3.Cluster.status", "k8s_upgrade": "mk8s:cloudru.containers.mk8s.v3.Cluster.status",
	"k8s_add_nodepool": "mk8s:cloudru.containers.mk8s.v3.NodePool.status", "k8s_nodepool_delete": "mk8s:cloudru.containers.mk8s.v3.NodePool.status", "k8s_nodepool_scale": "mk8s:cloudru.containers.mk8s.v3.NodePool.status", "k8s_nodepool_upgrade": "mk8s:cloudru.containers.mk8s.v3.NodePool.status",
	"k8s_add_addon": "mk8s:cloudru.containers.mk8s.v3.ClusterAddon.status",

	"kafka_create": "kafka:cloudru.dbaas.kafka.v1.Cluster.status", "kafka_delete": "kafka:cloudru.dbaas.kafka.v1.Cluster.status",
	"redis_create": "redis:cloudru.dbaas.redis.v1.Cluster.status", "redis_delete": "redis:cloudru.dbaas.redis.v1.Cluster.status",
	"pg_create": "postgresql:cloudru.dbaas.postgresql.v1.Cluster.status", "pg_delete": "postgresql:cloudru.dbaas.postgresql.v1.Cluster.status",
	"pg_db_create": "postgresql:cloudru.dbaas.postgresql.v1.Cluster.status", "pg_db_delete": "postgresql:cloudru.dbaas.postgresql.v1.Cluster.status",
	"pg_user_create": "postgresql:cloudru.dbaas.postgresql.v1.Cluster.status", "pg_user_delete": "postgresql:cloudru.dbaas.postgresql.v1.Cluster.status",
	"pg_backup_create": "postgresql:cloudru.dbaas.postgresql.v1.Backup.status",

	"backup_create":  "compute:BackupState",
	"backup_restore": "compute:BackupState",
	"backup_delete":  "compute:BackupState",

	"lb_create": "nlb:v2NLBStatus", "lb_delete": "nlb:v2NLBStatus",
	"tg_create": "nlb:v2TargetGroupStatus", "tg_delete": "nlb:v2TargetGroupStatus",

	"secret_create": "secretmanager:v1State", "secret_delete": "secretmanager:v1State",
	"secret_add_version": "secretmanager:v2VersionState",

	"wf_run_stop":   "wf:GET /project/{project_id}/run/{id} status",
	"wf_app_update": "wf:GET /project/{project_id}/application/{id} run.status",
}

// noSpecStates are the tools that change the cloud whose resource has no
// enum of states to carry: the reason. A closed list.
var noSpecStates = map[string]string{
	"repo_git_create": "the repository model declares no lifecycle enum",
	"repo_git_delete": "the repository model declares no lifecycle enum",
	"wf_app_create":   "a new application has no run yet and its repository has no lifecycle enum",
	"wf_app_delete":   "application.status is a string without an enum in the published specification",
	"wf_app_deploy":   "application.status has no enum and the requested deployment has no run yet",
	"wf_pipeline_run": "a pipeline has no lifecycle enum and the requested run is new",

	"ca_delete": "Container Apps: the published specification declares no enum of the app's state (read 12.11)",
	"ca_deploy": "Container Apps: no enum of the app's state in the specification",
	"ca_start":  "Container Apps: no enum of the app's state in the specification",
	"ca_stop":   "Container Apps: no enum of the app's state in the specification",

	"dns_record_create": "DNS: the specification declares no enum of a state of a zone or a record",
	"dns_record_delete": "DNS: no enum of a state in the specification",
	"dns_zone_create":   "DNS: no enum of a state in the specification",
	"dns_zone_delete":   "DNS: no enum of a state in the specification",
	"dns_zone_unlink":   "DNS: no enum of a state in the specification",

	"image_create": "Compute: the specification declares no enum of an image's state",
	"image_delete": "Compute: no enum of an image's state in the specification",

	"vpc_create": "VPC: the specification declares enums for routes, pools and addresses, none for the VPC itself",
	"vpc_delete": "VPC: no enum of the VPC's state in the specification",

	"k8s_apply": "acts inside a cluster through kubectl: the objects are the cluster's, not the cloud API's",
	"k8s_helm":  "acts inside a cluster through helm", "k8s_kubectl": "acts inside a cluster through kubectl",

	"s3_bucket_create": "S3: a bucket and an object have no state", "s3_bucket_delete": "S3: no state",
	"s3_put": "S3: no state", "s3_rm": "S3: no state",

	"stack_apply": "runs the tools of its steps: each has its own states", "stack_destroy": "runs the deletes of its resources: each has its own states",
}

// stateRowsOf are the rows «state → answer» a tool has, by the state: the
// tables the worlds run by. A table joins it from its own file, in an
// init — addStateRows(stateRowsOf, <the table>) — so that two tools' tables
// do not meet in this one.
var stateRowsOf = map[string]map[string]bool{}

// addStateRows names in out the states each tool of table has a row for. A
// tool with two tables is a mistake of the second: said by the test.
func addStateRows[R ~string](out map[string]map[string]bool, table map[string]map[string]R) {
	for tool, rows := range table {
		if out[tool] != nil {
			stateRowsTwice = append(stateRowsTwice, tool)
		}
		out[tool] = map[string]bool{}
		for state := range rows {
			out[tool][state] = true
		}
	}
}

// stateRowsTwice are the tools two tables named.
var stateRowsTwice []string

// stateWorldsPendingShipped are the tools shipped before the invariant
// with no row for every state of the specification. Only shrinks, and a
// new tool does not join it. Closes by 1.10.
var stateWorldsPendingShipped = map[string]bool{}

func loadSpecStates(t *testing.T) map[string][]string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "scripts", "api-contract-states.json"))
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		States map[string][]string `json:"states"`
	}
	if err := json.Unmarshal(b, &file); err != nil || len(file.States) == 0 {
		t.Fatalf("scripts/api-contract-states.json: no states: %v", err)
	}
	return file.States
}

func TestStates_ComputeListFiltersMatchTheSpec(t *testing.T) {
	states := loadSpecStates(t)
	for key, values := range map[string][]string{"compute:VmState": vmStates, "compute:DiskState": diskStates} {
		if !slices.Equal(values, states[key]) {
			t.Errorf("%s filter: got %v, want %v", key, values, states[key])
		}
	}
}

func TestStates_EveryChangeHasAWorldForEveryStateOfTheSpec(t *testing.T) {
	statesMap := loadSpecStates(t)
	file := struct {
		States map[string][]string
	}{States: statesMap}
	for _, tool := range stateRowsTwice {
		t.Errorf("%s: two tables «state → answer» name it (addStateRows): one tool, one table", tool)
	}
	mutating := map[string]bool{}
	used := map[string]bool{}
	var names []string
	for _, tl := range New(nil).Tools() {
		if tl.Mutating {
			mutating[tl.Name] = true
			names = append(names, tl.Name)
		}
	}
	sort.Strings(names)
	covered, pending := 0, 0
	for _, name := range names {
		enum, named := specStatesOf[name]
		_, none := noSpecStates[name]
		switch {
		case named && none:
			t.Errorf("%s: in specStatesOf and in noSpecStates — one of the two", name)
			continue
		case !named && !none:
			t.Errorf("%s changes the cloud and names no enum of states: add it to specStatesOf (a key of scripts/api-contract-states.json) with a row for every state, or to noSpecStates with the reason", name)
			continue
		case none:
			continue
		}
		states := file.States[enum]
		if len(states) == 0 {
			t.Errorf("%s: specStatesOf names %q, which scripts/api-contract-states.json does not hold", name, enum)
			continue
		}
		used[enum] = true
		rows := stateRowsOf[name]
		isPending := stateWorldsPendingShipped[name]
		if rows == nil {
			if !isPending {
				t.Errorf("%s: no table «state → answer» (stateRowsOf) for the %d states of %s — a world for each: what the tool answers for a resource that is being made, in error, being deleted", name, len(states), enum)
			}
			pending++
			continue
		}
		if isPending {
			t.Errorf("%s has its table of states now: remove it from the pending list (the list only shrinks)", name)
		}
		for _, state := range states {
			if !rows[state] {
				t.Errorf("%s: the specification's state %q of %s has no row — say what the tool answers for it", name, state, enum)
			}
		}
		covered++
	}
	for _, list := range []map[string]bool{nameSetOf(specStatesOf), nameSetOf(noSpecStates), stateWorldsPendingShipped} {
		for name := range list {
			if !mutating[name] {
				t.Errorf("the lists of the test name %s, which is no tool that changes the cloud: remove the line", name)
			}
		}
	}
	for enum := range file.States {
		if !used[enum] {
			t.Errorf("scripts/api-contract-states.json holds %q, which no tool names (specStatesOf): remove it, or name the tool", enum)
		}
	}
	t.Logf("states of the specification: %d tools with a row for every state, %d pending", covered, pending)
}

// nameSetOf is the set of the keys of m.
func nameSetOf(m map[string]string) map[string]bool {
	out := map[string]bool{}
	for k := range m {
		out[k] = true
	}
	return out
}
