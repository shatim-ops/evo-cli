// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
)

// k8sDbaasRow describes what a Managed Kubernetes or DBaaS tool answers for a
// resource in a specification state — a row of its table «state → answer».
type k8sDbaasRow string

const (
	// Name taken: refused before the question with USAGE naming existing_id and state; 0 writes.
	kdRowTakenUsage k8sDbaasRow = "refused: name taken"
	// Resource still being created (D61): USAGE with resource_status; 0 writes.
	kdRowPassingRefused k8sDbaasRow = "refused: still creating"
	// Platform is already deleting/erasing it (D61): status deleting, already_deleting=true; 0 writes.
	kdRowAlreadyDeleting k8sDbaasRow = "under way"
	// Resource is gone (ERASED, D26): status already_deleted; 0 writes.
	kdRowAlreadyDeleted k8sDbaasRow = "already_deleted"
	// Asks for confirmation without a state warning; 1 write after confirmed=true.
	kdRowAsks k8sDbaasRow = "asks"
	// Asks for confirmation with a warning naming the state (or already installed); 1 write after confirmed=true.
	kdRowAsksWarned k8sDbaasRow = "asks with warning"
)

// k8sDbaasStateRows is the table «state → answer» for Managed Kubernetes
// creates/addons and all DBaaS (Kafka, Redis, PostgreSQL) mutating tools, one
// row per state of scripts/api-contract-states.json.
var k8sDbaasStateRows = map[string]map[string]k8sDbaasRow{
	"k8s_create": {
		"OBJECT_STATUS_PENDING":      kdRowTakenUsage,
		"OBJECT_STATUS_PROVISIONING": kdRowTakenUsage,
		"OBJECT_STATUS_RUNNING":      kdRowTakenUsage,
		"OBJECT_STATUS_RESUMING":     kdRowTakenUsage,
		"OBJECT_STATUS_DELETING":     kdRowTakenUsage,
		"OBJECT_STATUS_ERROR":        kdRowTakenUsage,
		"OBJECT_STATUS_SCALING_UP":   kdRowTakenUsage,
		"OBJECT_STATUS_SCALING_DOWN": kdRowTakenUsage,
		"OBJECT_STATUS_STOPPING":     kdRowTakenUsage,
		"OBJECT_STATUS_STOPPED":      kdRowTakenUsage,
		"OBJECT_STATUS_SUSPENDING":   kdRowTakenUsage,
		"OBJECT_STATUS_SUSPENDED":    kdRowTakenUsage,
		"OBJECT_STATUS_UPGRADING":    kdRowTakenUsage,
		"OBJECT_STATUS_EDITING":      kdRowTakenUsage,
		"OBJECT_STATUS_ADDING":       kdRowTakenUsage,
		"OBJECT_STATUS_DELETED":      kdRowTakenUsage,
	},
	"k8s_add_nodepool": {
		"OBJECT_STATUS_PENDING":      kdRowTakenUsage,
		"OBJECT_STATUS_PROVISIONING": kdRowTakenUsage,
		"OBJECT_STATUS_RUNNING":      kdRowTakenUsage,
		"OBJECT_STATUS_RESUMING":     kdRowTakenUsage,
		"OBJECT_STATUS_DELETING":     kdRowTakenUsage,
		"OBJECT_STATUS_ERROR":        kdRowTakenUsage,
		"OBJECT_STATUS_SCALING_UP":   kdRowTakenUsage,
		"OBJECT_STATUS_SCALING_DOWN": kdRowTakenUsage,
		"OBJECT_STATUS_STOPPING":     kdRowTakenUsage,
		"OBJECT_STATUS_STOPPED":      kdRowTakenUsage,
		"OBJECT_STATUS_SUSPENDING":   kdRowTakenUsage,
		"OBJECT_STATUS_SUSPENDED":    kdRowTakenUsage,
		"OBJECT_STATUS_UPGRADING":    kdRowTakenUsage,
		"OBJECT_STATUS_EDITING":      kdRowTakenUsage,
		"OBJECT_STATUS_ADDING":       kdRowTakenUsage,
		"OBJECT_STATUS_DELETED":      kdRowTakenUsage,
	},
	"k8s_add_addon": {
		"OBJECT_STATUS_PENDING":      kdRowAsksWarned,
		"OBJECT_STATUS_PROVISIONING": kdRowAsksWarned,
		"OBJECT_STATUS_RUNNING":      kdRowAsksWarned,
		"OBJECT_STATUS_RESUMING":     kdRowAsksWarned,
		"OBJECT_STATUS_DELETING":     kdRowAsksWarned,
		"OBJECT_STATUS_ERROR":        kdRowAsksWarned,
		"OBJECT_STATUS_SCALING_UP":   kdRowAsksWarned,
		"OBJECT_STATUS_SCALING_DOWN": kdRowAsksWarned,
		"OBJECT_STATUS_STOPPING":     kdRowAsksWarned,
		"OBJECT_STATUS_STOPPED":      kdRowAsksWarned,
		"OBJECT_STATUS_SUSPENDING":   kdRowAsksWarned,
		"OBJECT_STATUS_SUSPENDED":    kdRowAsksWarned,
		"OBJECT_STATUS_UPGRADING":    kdRowAsksWarned,
		"OBJECT_STATUS_EDITING":      kdRowAsksWarned,
		"OBJECT_STATUS_ADDING":       kdRowAsksWarned,
		"OBJECT_STATUS_DELETED":      kdRowAsksWarned,
	},
	"kafka_create": {
		"STATUS_UNSPECIFIED": kdRowTakenUsage,
		"PENDING":            kdRowTakenUsage,
		"DEPLOYING":          kdRowTakenUsage,
		"FAILED":             kdRowTakenUsage,
		"UPDATING":           kdRowTakenUsage,
		"READY":              kdRowTakenUsage,
		"SUSPENDED":          kdRowTakenUsage,
		"SUSPENDING":         kdRowTakenUsage,
		"ERASED":             kdRowAsks,
		"ERASING":            kdRowTakenUsage,
		"ROLLING_BACK":       kdRowTakenUsage,
	},
	"kafka_delete": {
		"STATUS_UNSPECIFIED": kdRowAsks,
		"PENDING":            kdRowAsks,
		"DEPLOYING":          kdRowPassingRefused,
		"FAILED":             kdRowAsksWarned,
		"UPDATING":           kdRowAsks,
		"READY":              kdRowAsks,
		"SUSPENDED":          kdRowAsks,
		"SUSPENDING":         kdRowAsks,
		"ERASED":             kdRowAlreadyDeleted,
		"ERASING":            kdRowAlreadyDeleting,
		"ROLLING_BACK":       kdRowAsks,
	},
	"redis_create": {
		"STATUS_UNSPECIFIED": kdRowTakenUsage,
		"PENDING":            kdRowTakenUsage,
		"DEPLOYING":          kdRowTakenUsage,
		"FAILED":             kdRowTakenUsage,
		"UPDATING":           kdRowTakenUsage,
		"READY":              kdRowTakenUsage,
		"SUSPENDED":          kdRowTakenUsage,
		"SUSPENDING":         kdRowTakenUsage,
		"ERASED":             kdRowAsks,
		"ERASING":            kdRowTakenUsage,
		"ROLLING_BACK":       kdRowTakenUsage,
	},
	"redis_delete": {
		"STATUS_UNSPECIFIED": kdRowAsks,
		"PENDING":            kdRowAsks,
		"DEPLOYING":          kdRowPassingRefused,
		"FAILED":             kdRowAsksWarned,
		"UPDATING":           kdRowAsks,
		"READY":              kdRowAsks,
		"SUSPENDED":          kdRowAsks,
		"SUSPENDING":         kdRowAsks,
		"ERASED":             kdRowAlreadyDeleted,
		"ERASING":            kdRowAlreadyDeleting,
		"ROLLING_BACK":       kdRowAsks,
	},
	"pg_create": {
		"STATUS_UNSPECIFIED": kdRowTakenUsage,
		"PENDING":            kdRowTakenUsage,
		"DEPLOYING":          kdRowTakenUsage,
		"FAILED":             kdRowTakenUsage,
		"UPDATING":           kdRowTakenUsage,
		"READY":              kdRowTakenUsage,
		"SUSPENDED":          kdRowTakenUsage,
		"SUSPENDING":         kdRowTakenUsage,
		"ERASED":             kdRowAsks,
		"ERASING":            kdRowTakenUsage,
		"ROLLING_BACK":       kdRowTakenUsage,
	},
	"pg_delete": {
		"STATUS_UNSPECIFIED": kdRowAsks,
		"PENDING":            kdRowAsks,
		"DEPLOYING":          kdRowPassingRefused,
		"FAILED":             kdRowAsksWarned,
		"UPDATING":           kdRowAsks,
		"READY":              kdRowAsks,
		"SUSPENDED":          kdRowAsks,
		"SUSPENDING":         kdRowAsks,
		"ERASED":             kdRowAlreadyDeleted,
		"ERASING":            kdRowAlreadyDeleting,
		"ROLLING_BACK":       kdRowAsks,
	},
	"pg_db_create": {
		"STATUS_UNSPECIFIED": kdRowAsks,
		"PENDING":            kdRowAsks,
		"DEPLOYING":          kdRowAsks,
		"FAILED":             kdRowAsks,
		"UPDATING":           kdRowAsks,
		"READY":              kdRowAsks,
		"SUSPENDED":          kdRowAsks,
		"SUSPENDING":         kdRowAsks,
		"ERASED":             kdRowAsks,
		"ERASING":            kdRowAsks,
		"ROLLING_BACK":       kdRowAsks,
	},
	"pg_db_delete": {
		"STATUS_UNSPECIFIED": kdRowAsks,
		"PENDING":            kdRowAsks,
		"DEPLOYING":          kdRowPassingRefused,
		"FAILED":             kdRowAsks,
		"UPDATING":           kdRowAsks,
		"READY":              kdRowAsks,
		"SUSPENDED":          kdRowAsks,
		"SUSPENDING":         kdRowAsks,
		"ERASED":             kdRowAlreadyDeleted,
		"ERASING":            kdRowAlreadyDeleting,
		"ROLLING_BACK":       kdRowAsks,
	},
	"pg_user_create": {
		"STATUS_UNSPECIFIED": kdRowAsks,
		"PENDING":            kdRowAsks,
		"DEPLOYING":          kdRowAsks,
		"FAILED":             kdRowAsks,
		"UPDATING":           kdRowAsks,
		"READY":              kdRowAsks,
		"SUSPENDED":          kdRowAsks,
		"SUSPENDING":         kdRowAsks,
		"ERASED":             kdRowAsks,
		"ERASING":            kdRowAsks,
		"ROLLING_BACK":       kdRowAsks,
	},
	"pg_user_delete": {
		"STATUS_UNSPECIFIED": kdRowAsks,
		"PENDING":            kdRowAsks,
		"DEPLOYING":          kdRowPassingRefused,
		"FAILED":             kdRowAsks,
		"UPDATING":           kdRowAsks,
		"READY":              kdRowAsks,
		"SUSPENDED":          kdRowAsks,
		"SUSPENDING":         kdRowAsks,
		"ERASED":             kdRowAlreadyDeleted,
		"ERASING":            kdRowAlreadyDeleting,
		"ROLLING_BACK":       kdRowAsks,
	},
	"pg_backup_create": {
		"BACKUP_STATUS_UNSPECIFIED": kdRowTakenUsage,
		"BACKUP_STATUS_PENDING":     kdRowTakenUsage,
		"BACKUP_STATUS_STARTED":     kdRowTakenUsage,
		"BACKUP_STATUS_COMPLETED":   kdRowTakenUsage,
		"BACKUP_STATUS_FAILED":      kdRowTakenUsage,
	},
}

func init() { addStateRows(stateRowsOf, k8sDbaasStateRows) }

const stateSpecID = "00000000-0000-4000-8000-000000000099"

func TestStates_K8sAndDBaaS_EveryStateOfTheSpecHasAWorld(t *testing.T) {
	for toolName, rows := range k8sDbaasStateRows {
		for state, row := range rows {
			for _, confirmed := range []bool{false, true} {
				rt := k8sDbaasStateWorld(toolName, state)
				r := stateWorldReg(t, rt)
				tl, ok := r.Lookup(toolName)
				if !ok {
					t.Fatalf("k8sDbaasStateRows names %s, which is no tool", toolName)
				}
				if tl.Decl.BindsPreview() {
					tl.Handler = withTestApproval(tl.Handler)
				}
				args := k8sDbaasStateArgs(toolName, confirmed)
				text, isErr, pan := contractCall(tl, args, 5*time.Second)
				if pan != "" {
					t.Fatalf("%s in %s confirmed=%v panicked: %s", toolName, state, confirmed, pan)
				}
				var m map[string]any
				_ = json.Unmarshal([]byte(text), &m)
				writes := rt.writes()
				wantWrites := 0
				var problem string
				switch row {
				case kdRowTakenUsage:
					if !isErr || m["reason"] != clerrors.CodeUsage || m["existing_id"] != contractID || !strings.Contains(text, state) {
						problem = "not USAGE naming existing_id and state"
					}
				case kdRowPassingRefused:
					if !isErr || m["reason"] != clerrors.CodeUsage || m["resource_status"] != state {
						problem = "not USAGE with resource_status"
					}
				case kdRowAlreadyDeleting:
					if isErr || m["status"] != "deleting" || m["already_deleting"] != true || m["resource_status"] != state {
						problem = "not deleting with already_deleting and resource_status"
					}
				case kdRowAlreadyDeleted:
					if isErr || m["status"] != "already_deleted" {
						problem = "not already_deleted"
					}
				case kdRowAsks, kdRowAsksWarned:
					if confirmed {
						wantWrites = 1
						if isErr {
							problem = "write after consent returned error"
						}
					} else if m["status"] != "confirmation_required" {
						problem = "no question"
					} else if row == kdRowAsksWarned {
						if toolName == "k8s_add_addon" {
							if !strings.Contains(text, "already installed") {
								problem = "missing already installed warning"
							}
						} else if warn, _ := m["warning"].(string); !strings.Contains(warn, state) {
							problem = "missing state warning: " + warn
						}
					} else if strings.HasSuffix(toolName, "_delete") {
						if warn, _ := m["warning"].(string); strings.Contains(warn, state) {
							problem = "unexpected state warning: " + warn
						}
					}
				}
				if problem != "" {
					t.Errorf("%s in %s (%s), confirmed=%v: %s: %s", toolName, state, row, confirmed, problem, text)
				}
				if writes != wantWrites {
					t.Errorf("%s in %s (%s), confirmed=%v: %d writes, want %d: %v", toolName, state, row, confirmed, writes, wantWrites, rt.snapshot())
				}
			}
		}
	}
}

func k8sDbaasStateArgs(toolName string, confirmed bool) map[string]any {
	switch toolName {
	case "k8s_create":
		return map[string]any{"name": "k8s-main", "confirmed": confirmed}
	case "k8s_add_nodepool":
		return map[string]any{"cluster_id": contractID, "name": "workers", "confirmed": confirmed}
	case "k8s_add_addon":
		return map[string]any{"cluster_id": contractID, "name": "cert-manager", "confirmed": confirmed}
	case "kafka_create":
		return map[string]any{"name": "kf-main", "specification_id": stateSpecID, "subnet_id": stateSubnetID, "confirmed": confirmed}
	case "kafka_delete":
		return map[string]any{"cluster_id": contractID, "confirmed": confirmed}
	case "redis_create":
		return map[string]any{"name": "rd-main", "specification_id": stateSpecID, "subnet_id": stateSubnetID, "confirmed": confirmed}
	case "redis_delete":
		return map[string]any{"cluster_id": contractID, "confirmed": confirmed}
	case "pg_create":
		return map[string]any{"name": "pg-main", "specification_id": stateSpecID, "subnet_id": stateSubnetID, "confirmed": confirmed}
	case "pg_delete":
		return map[string]any{"id": contractID, "confirmed": confirmed}
	case "pg_db_create":
		return map[string]any{"cluster_id": contractID, "name": "appdb", "owner": "app", "confirmed": confirmed}
	case "pg_db_delete":
		return map[string]any{"cluster_id": contractID, "name": "appdb", "confirmed": confirmed}
	case "pg_user_create":
		return map[string]any{"cluster_id": contractID, "name": "app", "password": "Str0ng!Password", "confirmed": confirmed}
	case "pg_user_delete":
		return map[string]any{"cluster_id": contractID, "name": "app", "confirmed": confirmed}
	case "pg_backup_create":
		return map[string]any{"cluster_id": contractID, "name": "bk-1", "confirmed": confirmed}
	}
	return map[string]any{"confirmed": confirmed}
}

func k8sDbaasStateWorld(toolName, state string) *stateWorldRT {
	return &stateWorldRT{handle: func(r *http.Request) (int, string) {
		p := r.URL.Path
		switch {
		// Managed Kubernetes
		case toolName == "k8s_create" && r.Method == http.MethodGet && strings.HasSuffix(p, "/v3/clusters"):
			return 200, `{"clusters":[{"id":"` + contractID + `","name":"k8s-main","status":"` + state + `"}]}`
		case toolName == "k8s_add_nodepool" && r.Method == http.MethodGet && strings.HasSuffix(p, "/v3/nodePools"):
			return 200, `{"nodePools":[{"id":"` + contractID + `","name":"workers","status":"` + state + `"}]}`
		case toolName == "k8s_add_addon":
			switch {
			case r.Method == http.MethodGet && strings.HasSuffix(p, "/v3/addons"):
				return 200, `{"addons":[{"name":"cert-manager","displayName":"cert-manager"}]}`
			case r.Method == http.MethodGet && strings.HasSuffix(p, "/v3/addons/cert-manager"):
				return 200, `{"releases":[{"appVersion":"v1.14.0","addonVersion":"v1.14.0","mode":"ACTIVE","addonNamespace":"cert-manager","requirements":{"kubeVersions":">=1.25.0","readyWorkers":1}}]}`
			case r.Method == http.MethodGet && strings.Contains(p, "/v3/clusters/"):
				return 200, `{"id":"` + contractID + `","name":"k8s-main","kubernetesVersion":"1.29.0","status":"OBJECT_STATUS_RUNNING"}`
			case r.Method == http.MethodGet && strings.HasSuffix(p, "/v3/nodePools"):
				return 200, `{"nodePools":[{"id":"` + contractID + `","clusterId":"` + contractID + `","scalePolicy":{"fixedScale":{"count":2}}}]}`
			case r.Method == http.MethodGet && strings.HasSuffix(p, "/v3/clusterAddons"):
				return 200, `{"clusterAddons":[{"id":"` + contractID + `","name":"cert-manager","addonName":"cert-manager","status":"` + state + `"}]}`
			case r.Method == http.MethodPost && strings.HasSuffix(p, "/v3/clusterAddons"):
				return 200, `{"id":"op-addon-1","resourceId":"` + contractID + `","done":true}`
			}

		// Compute subnet & zone lookups for DBaaS creates/deletes
		case r.Method == http.MethodGet && strings.Contains(p, "/api/v1/subnets"):
			return 200, `{"items":[{"id":"` + stateSubnetID + `","name":"app","vpc_id":"` + contractID + `","subnet_address":"10.0.1.0/24","availability_zone_id":"` + contractID + `","availability_zone":{"id":"` + contractID + `","name":"ru.AZ-1"}}],"total":1}`
		case r.Method == http.MethodGet && strings.Contains(p, "/availability-zones"):
			return 200, `{"items":[{"id":"` + contractID + `","name":"ru.AZ-1"}],"total":1}`

		// DBaaS clusters, versions, specifications, operations
		case r.Method == http.MethodGet && strings.HasSuffix(p, "/v1/clusters"):
			name := "pg-main"
			if strings.HasPrefix(toolName, "kafka_") {
				name = "kf-main"
			} else if strings.HasPrefix(toolName, "redis_") {
				name = "rd-main"
			}
			return 200, `{"clusters":[{"id":"` + contractID + `","name":"` + name + `","status":"` + state + `"}]}`
		case r.Method == http.MethodGet && strings.HasSuffix(p, "/v1/clusters/"+contractID):
			return 200, `{"id":"` + contractID + `","name":"main","status":"` + state + `","subnet_ids":["` + stateSubnetID + `"]}`
		case r.Method == http.MethodGet && strings.Contains(p, "/v1/versions"):
			return 200, `{"versions":[{"id":"ver-1","name":"16"}]}`
		case r.Method == http.MethodGet && strings.Contains(p, "/v1/specifications"):
			return 200, `{"specifications":[{"id":"` + stateSpecID + `","cpu":2,"memory":4,"min_storage_gib":40,"max_storage_gib":200,"min_storage_gb":40,"max_storage_gb":200,"min_storage":50,"max_storage":500,"min_brokers":1,"max_brokers":3}]}`
		case r.Method == http.MethodGet && strings.HasSuffix(p, "/databases"):
			if toolName == "pg_db_delete" {
				return 200, `{"databases":[{"name":"appdb","owner":"app"}]}`
			}
			return 200, `{"databases":[]}`
		case r.Method == http.MethodPost && strings.HasSuffix(p, "/databases"):
			return 200, `{"name":"appdb","owner":"app"}`
		case r.Method == http.MethodDelete && strings.Contains(p, "/databases/"):
			return 200, `{}`
		case r.Method == http.MethodGet && strings.HasSuffix(p, "/users"):
			if toolName == "pg_user_delete" {
				return 200, `{"users":[{"name":"app"}]}`
			}
			return 200, `{"users":[]}`
		case r.Method == http.MethodPost && strings.HasSuffix(p, "/users"):
			return 200, `{"name":"app"}`
		case r.Method == http.MethodDelete && strings.Contains(p, "/users/"):
			return 200, `{}`
		case r.Method == http.MethodGet && strings.HasSuffix(p, "/backups"):
			return 200, `{"backups":[{"id":"` + contractID + `","name":"bk-1","status":"` + state + `"}]}`
		case r.Method == http.MethodPost && strings.HasSuffix(p, "/v1/clusters"):
			return 200, `{"id":"op-dbaas-1","resource_id":"` + contractID + `","done":true}`
		case r.Method == http.MethodDelete && strings.HasSuffix(p, "/v1/clusters/"+contractID):
			return 200, `{"id":"op-dbaas-del-1","done":true}`
		case r.Method == http.MethodGet && strings.Contains(p, "/operations"):
			return 200, `{"id":"op-1","done":true}`
		}
		return 200, `{"items":[],"total":0,"id":"` + contractID + `","done":true}`
	}}
}
