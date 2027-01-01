// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"

	"time"

	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/gatewayworld"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/stack"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// The fake world of the parity tests (TestContract_PreviewParity,
// TestParity_JSONEqualsTool, TestParity_NewCommandsJSONEqualsToolsCall):
// the arguments of each tool, what some need on disk first, and one fixture
// per API host with the least the previews read (spec.md R2). Every ID is
// fake (00000000-…), every address in 192.0.2.0/24 or 203.0.113.0/24 —
// but a new subnet's network, which the API takes only private
// (10.10.0.0/24) — every domain example.com.

// parityArgs are the arguments of every tool, as an agent would pass them:
// one table for the previews of the tools that ask for consent (Mutating or
// tools.IsSensitive, REQ-6) and for the answers of every tool with a command
// (REQ-8). A tool without an entry fails TestParity_JSONEqualsTool (and,
// when it asks for consent, TestContract_PreviewParity); so does an entry
// that is no tool. What a tool needs on disk first comes from paritySetup,
// which may replace an argument here (stack_apply: the job it plans).
var parityArgs = map[string]map[string]any{
	// vm, deploy
	"provision":    {"name": "app", "image_metadata": map[string]any{"public_key": vmCreateOwnerKey}}, // web is the world's VM: a taken name is refused (D73)
	"destroy":      {"vm_id": parityVM},
	"deploy":       {},
	"deploy_apply": {"plan_id": "plan-0123456789ab"},
	"deploy_plan":  {},
	"status":       {},
	"list":         {},
	"logs":         {"tail": float64(100)},
	"vm_get":       {"vm_id": parityVM},
	"vm_history":   {"vm_id": parityVM},
	"vm_console":   {"vm_id": parityVM},
	"vm_start":     {"vm_id": parityStoppedVM},
	"vm_stop":      {"vm_id": parityRunningVM},
	"vm_reboot":    {"vm_id": parityRunningVM},
	"vm_resize":    {"vm_id": parityResizeVM, "flavor": "lowcost10-4-8"},
	"vm_list":      {},
	"list_zones":   {},
	"list_flavors": {},
	"list_images":  {},
	// image, marketplace
	"image_list":       {"query": "ubuntu"},
	"image_get":        {"image_id": pvImage},
	"marketplace_list": {},
	"image_create":     {"name": "img-web", "disk_id": parityVM},
	"image_delete":     {"image_id": parityVM},
	// disk
	"disk_create":     {"name": "data", "size_gb": float64(20)},
	"disk_attach":     {"disk_id": parityVM, "vm": "web"},
	"disk_detach":     {"disk_id": parityAttachedDisk, "vm": "web"},
	"disk_resize":     {"disk_id": parityVM, "size_gb": float64(50)},
	"disk_delete":     {"disk_id": parityVM},
	"disk_list":       {},
	"disk_get":        {"disk_id": parityAttachedDisk},
	"backup_list":     {},
	"backup_get":      {"backup_id": parityVM},
	"backup_create":   {"vm_id": parityVM, "name": "web-backup"},
	"backup_delete":   {"backup_id": parityVM},
	"backup_restore":  {"backup_id": parityDiskBackup, "name": "restored"},
	"list_disk_types": {},
	// vpc
	// The zone's group, in the worlds of the previews and of the answers
	// alike: open_ports reads it before the question (G13-23).
	// The web ports to the whole internet on the zone's group: with the
	// person's word for it (D105).
	"open_ports":           {"security_group": "SSH-access_ru.AZ-1", "ports": []any{float64(80), float64(443)}, "allow_internet_on_shared_group": true},
	"close_ports":          {"security_group": "SSH-access_ru.AZ-1", "ports": []any{float64(80)}},
	"sg_rule_create":       {"security_group": "SSH-access_ru.AZ-1", "direction": "ingress", "protocol": "tcp", "ports": "8443", "cidr": "10.0.0.0/8"},
	"sg_rule_delete":       {"security_group": "SSH-access_ru.AZ-1", "rule_id": parityNIC},
	"vpc_list":             {},
	"vpc_get":              {"id": parityVM},
	"vpc_operation":        {"operation_id": parityVM},
	"vpc_routes":           {"vpc_id": parityVM},
	"list_subnets":         {},
	"list_security_groups": {},
	"list_floating_ips":    {},
	"list_interfaces":      {},
	"interface_get":        {"interface_id": parityRunningNIC},
	"snat_list":            {},
	"fip_attach":           {"fip": parityVM, "vm": "web"},
	"release_floating_ip":  {"id": parityVM},
	"vpc_create":           {"name": "net"},
	"vpc_delete":           {"id": parityVM},
	"vpc_route_create":     {"vpc_id": parityVM, "subnet": "192.0.2.0/24", "next_hop_vm_id": parityVM, "next_hop_interface_id": parityNIC},
	"vpc_route_delete":     {"vpc_id": parityVM, "route_id": parityVM},
	"snat_create":          {"name": "nat-new", "availability_zone_id": pvZone},
	"snat_delete":          {"id": parityVM},
	"subnet_create":        {"name": "sub-new", "cidr": "10.10.0.0/24", "zone": "ru.AZ-1", "dns_servers": []any{"192.0.2.53"}},
	"subnet_delete":        {"subnet_id": parityVM},
	// k8s
	"k8s_create":       {"name": "k8s-web", "zone": pvZone, "cluster_sa_id": parityVM},
	"k8s_plan":         {"name": "k8s-web", "zone": pvZone, "cluster_sa_id": parityVM},
	"k8s_list":         {},
	"k8s_get":          {"cluster_id": addonClusterID},
	"k8s_options":      {},
	"k8s_kubeconfig":   {"cluster_id": addonClusterID},
	"k8s_operation":    {"operation_id": parityVM},
	"k8s_nodepools":    {"cluster_id": addonClusterID},
	"k8s_nodepool_get": {"nodepool_id": parityVM},
	// The pool of the world has two nodes: three is a scale up.
	"k8s_nodepool_scale":   {"nodepool_id": parityVM, "count": 3},
	"k8s_nodepool_upgrade": {"nodepool_id": parityVM, "version": "v1.32.1"},
	"k8s_nodepool_delete":  {"nodepool_id": parityVM},
	"k8s_upgrade":          {"cluster_id": addonClusterID, "version": "v1.32.1"},
	"k8s_addons":           {"query": "cert"},
	"k8s_addon_versions":   {"name": "cert-manager"},
	"k8s_delete":           {"cluster_id": addonClusterID},
	"k8s_add_nodepool":     {"cluster_id": addonClusterID, "name": "pool-2", "zone": pvZone},
	"k8s_add_addon":        {"cluster_id": addonClusterID, "name": "cert-manager"},
	// A verb that changes the cluster: a read verb runs without consent.
	"k8s_kubectl": {"cluster_id": addonClusterID, "args": "delete pod web"},
	"k8s_apply":   {"cluster_id": addonClusterID, "manifest": "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: web\n"},
	"k8s_helm":    {"cluster_id": addonClusterID, "action": "uninstall", "release": "web"},
	// pg
	"pg_create":        {"name": "web", "specification_id": parityPGSpec},
	"pg_delete":        {"cluster_id": parityVM},
	"pg_db_create":     {"cluster_id": parityVM, "name": "app", "owner": "app"},
	"pg_db_delete":     {"cluster_id": parityVM, "name": "old"},
	"pg_user_create":   {"cluster_id": parityVM, "name": "app", "password": "Parity-Pass-0"},
	"pg_user_delete":   {"cluster_id": parityVM, "name": "old"},
	"pg_backup_create": {"cluster_id": parityVM, "name": "nightly"},
	"pg_list":          {},
	"pg_get":           {"cluster_id": parityVM},
	"pg_versions":      {},
	"pg_specs":         {},
	"pg_operation":     {"operation_id": parityVM},
	"pg_databases":     {"cluster_id": parityVM},
	"pg_users":         {"cluster_id": parityVM},
	"pg_backups":       {"cluster_id": parityVM},
	// kafka, redis
	"kafka_create":    {"name": "c1", "cpu": float64(2), "ram": float64(4)},
	"kafka_delete":    {"cluster_id": parityVM},
	"redis_create":    {"name": "c1", "cpu": float64(2), "ram": float64(4)},
	"redis_delete":    {"cluster_id": parityVM},
	"kafka_list":      {},
	"kafka_get":       {"cluster_id": parityVM},
	"kafka_versions":  {},
	"kafka_specs":     {},
	"kafka_operation": {"operation_id": parityVM},
	"redis_list":      {},
	"redis_get":       {"cluster_id": parityVM},
	"redis_versions":  {},
	"redis_specs":     {},
	"redis_operation": {"operation_id": parityVM},
	// lb, tg
	"tg_create":    {"name": "tg-web", "vm_id": parityVM},
	"tg_delete":    {"id": parityVM},
	"lb_create":    {"name": "lb-web", "target_group_id": parityVM, "port": float64(80), "vpc_id": parityVM, "zone": pvZone},
	"lb_delete":    {"id": parityVM},
	"lb_list":      {},
	"lb_get":       {"id": parityVM},
	"lb_operation": {"operation_id": parityVM},
	"tg_list":      {},
	"tg_get":       {"id": parityVM},
	// dns
	"dns_zone_create":   {"domain": "example.com."},
	"dns_zone_delete":   {"id": parityVM, "type": "public"},
	"dns_zone_unlink":   {"zone_id": parityPrivateZoneID, "vpc_id": parityVM},
	"dns_record_create": {"zone_id": parityVM, "name": "www", "record_type": "A", "value": "192.0.2.10"},
	"dns_record_delete": {"record_id": parityVM, "type": "public"},
	"dns_zones":         {},
	"dns_zone_get":      {"id": parityVM},
	"dns_operation":     {"operation_id": parityVM},
	"dns_records":       {"zone_id": parityVM},
	"dns_record_get":    {"record_id": parityVM},
	// secret
	"secret_value":       {"path": "app/db"},
	"secret_create":      {"path": "app/db", "value": "parity-value"},
	"secret_add_version": {"path": "app/db", "value": "parity-value-2"},
	"secret_delete":      {"path": "app/db"},
	"secret_list":        {},
	"secret_get":         {"path": "app/db"},
	// ar, ca
	"ar_create":    {"name": "reg"},
	"ar_delete":    {"id": parityVM},
	"ca_deploy":    {"name": "app", "image": "nginx:1.27"},
	"ca_delete":    {"name": "app"},
	"ca_start":     {"name": "app"},
	"ca_stop":      {"name": "app"},
	"ar_list":      {},
	"ar_get":       {"id": parityVM},
	"ar_operation": {"operation_id": parityVM},
	"ca_list":      {},
	"ca_get":       {"name": "app"},
	"ca_logs":      {"name": "app"},
	// cert
	"cert_issue_le":    {"name": "site", "dns_names": []any{"web.example.com"}},
	"cert_import":      {"name": "byo", "server_certificate": "Y2VydA==", "private_key": "a2V5"},
	"cert_renew":       {"certificate_id": parityVM},
	"cert_delete":      {"id": parityVM},
	"cert_private_key": {"certificate_id": parityVM},
	"cert_list":        {},
	"cert_get":         {"id": parityVM},
	"cert_usage":       {"id": parityVM},
	"cert_versions":    {"certificate_id": parityVM},
	"cert_operation":   {"operation_id": parityVM},
	// s3
	"s3_put":           {"bucket": "bucket-web", "key": "k.txt", "content": "hello"},
	"s3_rm":            {"bucket": "bucket-web", "key": "k.txt"},
	"s3_bucket_create": {"bucket": "bucket-new"},
	"s3_bucket_delete": {"bucket": "bucket-empty"},
	"s3_buckets":       {},
	"s3_ls":            {"bucket": "bucket-web"},
	"s3_get":           {"bucket": "bucket-web", "key": "k.txt"},
	// stack: the job of apply, destroy and status comes from paritySetup;
	// the id here is what a command line without one gets.
	// stack_plan: a priced line (PostgreSQL by the tariff, its size given)
	// beside one without a price (VPC) — the cost invariant reads both.
	"stack_plan": {"manifest": map[string]any{"name": "s", "vpc": map[string]any{"name": "v"},
		"postgres": map[string]any{"name": "p", "cpu": 2, "ram": 8, "storage_gb": 20}}},
	"stack_apply":   {"job_id": "stk-0123456789"},
	"stack_destroy": {"job_id": "stk-0123456789"},
	"stack_status":  {"job_id": "stk-0123456789"},
	// billing, audit, org, iam, metrics. project_id of these is a filter
	// of what is read, given with --project-id of the command.
	"billing_balance":      {},
	"billing_consumption":  {"project_id": pvProject, "start": "2026-07-01"},
	"billing_finops":       {"project_id": pvProject},
	"audit_events":         {},
	"org_projects":         {},
	"org_quotas":           {"project_id": pvProject},
	"iam_service_accounts": {"project_id": pvProject},
	"metrics_history":      {"match": "up"},
	"metrics_scrape":       {},
	// auth
	"whoami":      {},
	"agent_skill": {"group": "pg"},
	"doctor":      {},
	"history":     {"since": "2026-01-01"},
}

func init() {
	for name, args := range gatewayworld.EmbeddedArgs() {
		if _, exists := parityArgs[name]; exists {
			panic("duplicate parity fixture: " + name)
		}
		parityArgs[name] = args
	}
}

// paritySetup prepares what a preview reads from disk; it returns the
// arguments it adds and what undoes it.
var paritySetup = map[string]func(t *testing.T, w parityWorld) (map[string]any, func()){
	// A stack planned in this project (under HOME): apply runs its steps;
	// destroy lists what it created (one VPC).
	"stack_apply": func(t *testing.T, _ parityWorld) (map[string]any, func()) {
		return map[string]any{"job_id": parityStackJob(t, "").ID}, func() {}
	},
	"stack_destroy": func(t *testing.T, _ parityWorld) (map[string]any, func()) {
		return map[string]any{"job_id": parityStackJob(t, parityVM).ID}, func() {}
	},
	"stack_status": func(t *testing.T, _ parityWorld) (map[string]any, func()) {
		return map[string]any{"job_id": parityStackJob(t, "").ID}, func() {}
	},
	// history: the journal of the folder holds a resource made and live,
	// and one made and deleted — its lines and live are lists of objects
	// (И9 measures them, И1 reads their columns).
	"history": recordJournal,
	// status, list and logs of the deployment of the directory.
	"status": recordDeployment,
	"list":   recordListedDeployment,
	"logs":   recordDeployment,
	// A plan of deploy_plan (no compose file: a bare VM), which apply
	// executes; a plan the fake cannot make leaves the id of parityArgs.
	"deploy_apply": func(t *testing.T, _ parityWorld) (map[string]any, func()) {
		plan, _ := newRegistry().Lookup("deploy_plan")
		text, isErr := plan.Handler(context.Background(), map[string]any{"ssh_key": vmCreateOwnerKey})
		id, _ := parseObject(text)["plan_id"].(string)
		if isErr || id == "" {
			return nil, func() {}
		}
		return map[string]any{"plan_id": id}, func() {}
	},
	// k8s_nodepool_upgrade: a node pool can only upgrade to a version at or
	// below its cluster control plane (upgrade control plane first), so the
	// parity world serves the parent cluster already on v1.32.1.
	"k8s_nodepool_upgrade": func(t *testing.T, w parityWorld) (map[string]any, func()) {
		world := w.rt.extra
		w.rt.extra = func(r *http.Request) (*http.Response, error) {
			if world != nil {
				if resp, err := world(r); resp != nil || err != nil {
					return resp, err
				}
			}
			if r.URL.Host == "mk8s.api.cloud.ru" && r.Method == http.MethodGet && r.URL.Path == "/v3/clusters/"+addonClusterID {
				rec := httptest.NewRecorder()
				_, _ = io.WriteString(rec, `{"id":"`+addonClusterID+`","name":"k8s-dev","status":"OBJECT_STATUS_RUNNING","version":"v1.32.1","projectId":"`+pvProject+`","controlPlane":{"version":"v1.32.1"},"versionUpgrade":{"upgradeAvailable":false,"availableVersions":[]}}`)
				return rec.Result(), nil
			}
			return nil, nil
		}
		return nil, func() { w.rt.extra = world }
	},
	// fip_attach: a free floating IP (the preview world has none, so that
	// destroy bills none); it looks the address up before the question
	// (W6).
	"fip_attach": func(t *testing.T, _ parityWorld) (map[string]any, func()) {
		world := toolEngine
		toolEngine = func(o map[string]any) (*engine.Engine, error) {
			e, err := world(o)
			if err == nil {
				e.Cloud = freeFIPCloud{e.Cloud}
			}
			return e, err
		}
		return nil, func() { toolEngine = world }
	},
	// close_ports: the zone's group (in the worlds of the previews and of
	// the answers alike) holds the rule of port 80 that open_ports adds —
	// the world's groups have no rules, as open_ports needs. The world as
	// it was answers first, a failing cloud included
	// (TestParity_ErrorReasonEqualsTool).
	"close_ports": func(t *testing.T, w parityWorld) (map[string]any, func()) {
		world := w.rt.extra
		w.rt.extra = func(r *http.Request) (*http.Response, error) {
			if world != nil {
				if resp, err := world(r); resp != nil || err != nil {
					return resp, err
				}
			}
			if r.URL.Host != "compute.api.cloud.ru" || !strings.HasPrefix(r.URL.Path, "/api/v1/security-groups/") || !strings.Contains(r.URL.Path, "/rules") {
				return nil, nil
			}
			if r.Method == http.MethodDelete {
				return contractRT{status: http.StatusNoContent}.RoundTrip(r)
			}
			return contractRT{status: 200, body: `{"items":[{"id":"` + parityNIC + `","direction":"ingress","ip_protocol":"tcp",` +
				`"port_range":"80:80","remote_ip_prefix":"0.0.0.0/0"}],"total":1}`}.RoundTrip(r)
		}
		return nil, func() { w.rt.extra = world }
	},
	// sg_rule_create: the zone's group has no rule until the POST of the
	// call; after it the group lists the rule as created — the call sees
	// its outcome.
	"sg_rule_create": func(t *testing.T, w parityWorld) (map[string]any, func()) {
		world := w.rt.extra
		var mu sync.Mutex
		made := false
		w.rt.extra = func(r *http.Request) (*http.Response, error) {
			if world != nil {
				if resp, err := world(r); resp != nil || err != nil {
					return resp, err
				}
			}
			if r.URL.Host != "compute.api.cloud.ru" || !strings.HasPrefix(r.URL.Path, "/api/v1/security-groups/") || !strings.Contains(r.URL.Path, "/rules") {
				return nil, nil
			}
			mu.Lock()
			defer mu.Unlock()
			if r.Method == http.MethodPost {
				made = true
				return nil, nil // the world's answer to the write
			}
			if !made {
				return contractRT{status: 200, body: `{"items":[],"total":0}`}.RoundTrip(r)
			}
			return contractRT{status: 200, body: `{"items":[{"id":"` + parityVM + `","direction":"ingress","ip_protocol":"tcp",` +
				`"port_range":"8443:8443","remote_ip_prefix":"10.0.0.0/8","state":"created"}],"total":1}`}.RoundTrip(r)
		}
		return nil, func() { w.rt.extra = world }
	},
	// sg_rule_delete: the zone's group holds the rule of the call until
	// its DELETE; after it the group lists the rule no more — the call
	// sees it gone.
	"sg_rule_delete": func(t *testing.T, w parityWorld) (map[string]any, func()) {
		world := w.rt.extra
		var mu sync.Mutex
		deleted := false
		w.rt.extra = func(r *http.Request) (*http.Response, error) {
			if world != nil {
				if resp, err := world(r); resp != nil || err != nil {
					return resp, err
				}
			}
			if r.URL.Host != "compute.api.cloud.ru" || !strings.HasPrefix(r.URL.Path, "/api/v1/security-groups/") || !strings.Contains(r.URL.Path, "/rules") {
				return nil, nil
			}
			mu.Lock()
			defer mu.Unlock()
			if r.Method == http.MethodDelete {
				deleted = true
				return contractRT{status: http.StatusNoContent}.RoundTrip(r)
			}
			if deleted {
				return contractRT{status: 200, body: `{"items":[],"total":0}`}.RoundTrip(r)
			}
			return contractRT{status: 200, body: `{"items":[{"id":"` + parityNIC + `","direction":"ingress","ip_protocol":"tcp",` +
				`"port_range":"8080:8080","remote_ip_prefix":"0.0.0.0/0","state":"created"}],"total":1}`}.RoundTrip(r)
		}
		return nil, func() { w.rt.extra = world }
	},
	// deploy in a directory with no deployment: its compose file sizes
	// the VM (as evo deploy does), and the preview prices it.
	"deploy": func(t *testing.T, w parityWorld) (map[string]any, func()) {
		path := filepath.Join(w.dir, "docker-compose.yml")
		writeFile(t, path, "services:\n  web:\n    image: nginx:1.27\n    ports:\n      - \"80:80\"\n")
		return nil, func() { _ = os.Remove(path) }
	},
}

// The address recorded in state has its own resource ID.
const parityRecordedFIP = "00000000-0000-4000-8000-0000000000f6"

// recordListedDeployment writes a deployment record whose populated fields
// match the columns shown by 'evo deploy list'.
func recordListedDeployment(t *testing.T, w parityWorld) (map[string]any, func()) {
	t.Helper()
	path := state.DefaultPath(w.dir)
	at := time.Date(2026, 11, 17, 10, 0, 0, 0, time.UTC)
	f := &state.File{Deployments: []state.DeploymentRecord{{
		ID: "dep-parity", VMID: parityVM, VMIP: "203.0.113.10",
		VMName: "evo-web", FlavorName: "lowcost10-2-4", Status: "running",
		CreatedAt: at, UpdatedAt: at,
	}}}
	if err := state.Write(path, f); err != nil {
		t.Fatal(err)
	}
	return nil, func() { _ = os.Remove(path) }
}

// recordDeployment is deploy's other state: the directory has a running
// deployment, which deploy updates (no new VM, nothing priced).
func recordDeployment(t *testing.T, w parityWorld) (map[string]any, func()) {
	t.Helper()
	compose := filepath.Join(w.dir, "docker-compose.yml")
	writeFile(t, compose, "services:\n  web:\n    image: nginx:1.27\n    ports:\n      - \"80:80\"\n")
	path := state.DefaultPath(w.dir)
	f := &state.File{Deployments: []state.DeploymentRecord{{ID: "dep-parity", VMID: parityVM, VMIP: "203.0.113.10", FloatingIPID: parityRecordedFIP,
		ProjectID: pvProject, Region: pvZone, VMName: "evo-web", Status: "running", ComposeHash: "0000", SSHUser: "user1"}}}
	if err := state.Write(path, f); err != nil {
		t.Fatal(err)
	}
	prevExtra := w.rt.extra
	recordedActive := func() bool {
		sf, err := state.Read(path)
		if err != nil || sf == nil {
			return false
		}
		rec := sf.ActiveComposeDeployment()
		return rec != nil && rec.VMID == parityVM && rec.FloatingIPID == parityRecordedFIP && rec.Status != "destroying"
	}
	w.rt.extra = func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "compute.api.cloud.ru" && r.Method == http.MethodGet && recordedActive() {
			switch r.URL.Path {
			case "/api/v1/vms/" + parityVM:
				if prevExtra != nil {
					resp, err := prevExtra(r)
					if err != nil || resp == nil || resp.StatusCode != http.StatusOK {
						return resp, err
					}
					body, rerr := io.ReadAll(resp.Body)
					_ = resp.Body.Close()
					if rerr != nil {
						return nil, rerr
					}
					text := string(body)
					if !strings.Contains(text, `"floating_ip"`) {
						text = strings.Replace(text,
							`"primary":true,"state":"created"}]`,
							`"primary":true,"state":"created","floating_ip_id":"`+parityRecordedFIP+`","floating_ip":{"id":"`+parityRecordedFIP+`","ip_address":"203.0.113.10","state":"in_use"}}]`,
							1)
					}
					resp.Body = io.NopCloser(strings.NewReader(text))
					resp.ContentLength = int64(len(text))
					return resp, nil
				}
				return consentJSON(http.StatusOK, `{"id":"`+parityVM+`","name":"web","state":"running","flavor":{"id":"`+pvFlavor+`","name":"gen-2-4"},"interfaces":[{"id":"`+parityNIC+
					`","name":"eth0","type":"regular","ip_address":"192.0.2.5","primary":true,"state":"created","floating_ip_id":"`+parityRecordedFIP+
					`","floating_ip":{"id":"`+parityRecordedFIP+`","ip_address":"203.0.113.10","state":"in_use"}}]}`), nil
			case "/api/v1/floating-ips/" + parityRecordedFIP:
				if prevExtra != nil {
					return prevExtra(r)
				}
				return consentJSON(http.StatusOK, `{"id":"`+parityRecordedFIP+`","ip_address":"203.0.113.10","state":"in_use","vm":{"id":"`+parityVM+`"},"interface":{"id":"`+parityNIC+`"}}`), nil
			}
		}
		if prevExtra != nil {
			return prevExtra(r)
		}
		return nil, nil
	}
	return nil, func() {
		w.rt.extra = prevExtra
		_ = os.Remove(path)
		_ = os.Remove(compose)
	}
}

// recordJournal writes three lines to the journal of changes of the
// world's folder: a disk made and live, a VPC made and deleted.
func recordJournal(t *testing.T, w parityWorld) (map[string]any, func()) {
	t.Helper()
	dir := history.DirOf(intent.Dir(w.dir))
	// The calls the world made before write their own lines here: each
	// surface reads these three only. The folder is the world's, under
	// the test's temporary directory — never a journal of the machine.
	if rel, err := filepath.Rel(os.TempDir(), dir); err != nil || strings.HasPrefix(rel, "..") {
		t.Fatalf("the journal of the world %s is not under the temporary directory %s", dir, os.TempDir())
	}
	_ = os.RemoveAll(dir)
	// A fixed time, the same for every surface the world answers: since
	// of parityArgs takes it in, whatever the day the test runs.
	at := "2026-11-17T10:00:00Z"
	for _, l := range []history.Line{
		{Time: at, Tool: "disk_create", Surface: "cli", ProjectID: pvProject, Zone: pvZone, Name: "jdisk", Kind: "disk",
			ResourceID: "00000000-0000-4000-8000-0000000d1001", Outcome: history.Created, IntentID: "0000000000000a01"},
		{Time: at, Tool: "vpc_create", Surface: "mcp", ProjectID: pvProject, Name: "net", Kind: "VPC",
			ResourceID: "00000000-0000-4000-8000-0000000d1002", Outcome: history.Created, IntentID: "0000000000000a02"},
		{Time: at, Tool: "vpc_delete", Surface: "mcp", ProjectID: pvProject, Target: "id=00000000-0000-4000-8000-0000000d1002", Kind: "VPC",
			ResourceID: "00000000-0000-4000-8000-0000000d1002", Outcome: history.Deleted, IntentID: "0000000000000a03"},
	} {
		if err := history.Append(dir, l); err != nil {
			t.Fatal(err)
		}
	}
	return nil, func() { _ = os.RemoveAll(dir) }
}

// parityStackJob saves a planned stack with one VPC; built is the ID of the
// VPC it has created ("" for none).
func parityStackJob(t *testing.T, built string) *stack.Job {
	t.Helper()
	var m stack.Manifest
	if err := json.Unmarshal([]byte(`{"name":"s","vpc":{"name":"v"}}`), &m); err != nil {
		t.Fatal(err)
	}
	j := stack.Plan(m)
	j.ProjectID = pvProject
	j.Steps[0].ResourceID = built
	if err := j.Save(); err != nil {
		t.Fatal(err)
	}
	return j
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// parityRT answers the APIs the previews read, one fixture per host; any
// other request gets 200 with an empty list. It records every request that
// is not a read: a preview creates nothing.
type parityRT struct {
	addon *addonAPI
	// extra answers first when set (TestParity_JSONEqualsTool: the APIs
	// the answers read beyond the previews; TestParity_ErrorReasonEqualsTool:
	// a failing cloud); nil and no error pass the request on.
	extra  func(r *http.Request) (*http.Response, error)
	mu     sync.Mutex
	writes []string
	// unknown are the requests no fixture answers (parityAnswers,
	// parityEmptyLists): withParityWorld fails the test on them.
	unknown map[string]bool
	// gone is a container app the call deleted: the next read of it is a
	// 404, so that ca_delete, which reads the app until it is gone (D74),
	// does not wait as in production; the read after that sees the world
	// as it was, as every other resource of the world, which a delete does
	// not remove. A delete with wait=false reads nothing after it: the test
	// starts the next call with newCall.
	gone map[string]bool
	// after changes every answer before the client reads it when set
	// (TestHumanOutput_CloudTextIsClean: the cloud's text carries the
	// characters a terminal must not get).
	after func(*http.Response) *http.Response
}

// newCall forgets what the last call deleted (gone).
func (p *parityRT) newCall() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.gone = nil
}

// takeWrites returns the writes recorded since the last call.
func (p *parityRT) takeWrites() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	w := p.writes
	p.writes = nil
	return w
}

func (p *parityRT) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := p.answer(r)
	if err == nil && resp != nil && p.after != nil {
		resp = p.after(resp)
	}
	return resp, err
}

func (p *parityRT) answer(r *http.Request) (*http.Response, error) {
	// The resources whose delete is read until they are gone (goneWatch):
	// an app of Container Apps, a backup of Compute. After their DELETE the
	// next read is a 404, as the platform's.
	app := r.URL.Host == "containers.api.cloud.ru" && strings.Count(r.URL.Path, "/") == 3 ||
		r.URL.Host == "compute.api.cloud.ru" && strings.HasPrefix(r.URL.Path, "/api/v1/backups/") && strings.Count(r.URL.Path, "/") == 4
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		p.mu.Lock()
		p.writes = append(p.writes, r.Method+" "+r.URL.Host+r.URL.Path)
		if app && r.Method == http.MethodDelete {
			if p.gone == nil {
				p.gone = map[string]bool{}
			}
			p.gone[r.URL.Path] = true
		}
		p.mu.Unlock()
	} else if app {
		p.mu.Lock()
		gone := p.gone[r.URL.Path]
		delete(p.gone, r.URL.Path)
		p.mu.Unlock()
		if gone {
			return contractRT{status: http.StatusNotFound, body: `{"message":"container not found"}`}.RoundTrip(r)
		}
	}
	if p.extra != nil {
		if resp, err := p.extra(r); resp != nil || err != nil {
			return resp, err
		}
	}
	if resp, ok := gatewayworld.EmbeddedResponse(r, pvProject); ok {
		return resp, nil
	}
	switch r.URL.Host {
	case "mk8s.api.cloud.ru":
		if r.URL.Path == "/v3/productConfiguration" {
			// The catalogue the preview of k8s_create resolves its plan
			// from, and k8s_add_nodepool its flavor (D29).
			return contractRT{status: 200, body: k8sProductConfiguration}.RoundTrip(r)
		}
		return p.noPath(r)(p.addon.RoundTrip(r))
	case "postgresql.api.cloud.ru":
		return p.noPath(r)(pgParity(r))
	case "kafka.api.cloud.ru", "redis.api.cloud.ru":
		return p.noPath(r)(dbaasParity(r))
	case "compute.api.cloud.ru":
		if w := computeParity(r); w != nil {
			return w.Result(), nil
		}
	case "s3.cloud.ru":
		return s3Parity(r), nil
	case "vpc.api.cloud.ru":
		// The route vpc_route_delete removes: its preview looks it up (D26).
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/routes/static") {
			return contractRT{status: 200, body: `{"routes":[{"id":"` + parityVM + `","subnet":"198.51.100.0/24"}]}`}.RoundTrip(r)
		}
	}
	key := parityRequest(r)
	if body, ok := parityAnswers[key]; ok {
		return contractRT{status: 200, body: body}.RoundTrip(r)
	}
	if _, ok := parityEmptyLists[key]; !ok {
		p.markUnknown(key)
	}
	return contractRT{status: 200, body: `{"items":[],"total":0}`}.RoundTrip(r)
}

// k8sProductConfiguration is the catalogue of Managed Kubernetes of the
// parity worlds: one zone, one flavor, one version. A zone names its
// flavors by name, as the platform does (K8S-16, platform-answers.json).
const k8sProductConfiguration = `{"defaultZone":"` + pvZone + `","defaultChannel":"stable","defaultDiskType":"SSD",` +
	`"zones":[{"zoneId":"` + pvZone + `","name":"ru.AZ-1","availableFlavors":["gen-2-4"]}],` +
	`"flavors":[{"flavorId":"` + pvFlavor + `","name":"gen-2-4","cpu":2,"ram":4}],` +
	`"channels":[{"channel":"stable","availableVersions":["v1.31.4"]}]}`

func (p *parityRT) markUnknown(key string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.unknown == nil {
		p.unknown = map[string]bool{}
	}
	p.unknown[key] = true
}

// noPath names the requests the fakes of one API (mk8s, PostgreSQL, Kafka
// and Redis) answer 404 for want of a path: since D26 a 404 on a delete is
// «already deleted», code 0, and would pass as silently as an empty list.
func (p *parityRT) noPath(r *http.Request) func(*http.Response, error) (*http.Response, error) {
	return func(resp *http.Response, err error) (*http.Response, error) {
		if err == nil && resp.StatusCode == http.StatusNotFound {
			p.markUnknown(parityRequest(r))
		}
		return resp, err
	}
}

// takeUnknown returns the requests no fixture answers, sorted.
func (p *parityRT) takeUnknown() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []string
	for k := range p.unknown {
		out = append(out, k)
	}
	p.unknown = nil
	sort.Strings(out)
	return out
}

var uuidInPath = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)

// parityRequest names a request as the fixtures do: the method, the host and
// the path with every ID as {id}.
func parityRequest(r *http.Request) string {
	return r.Method + " " + r.URL.Host + uuidInPath.ReplaceAllString(r.URL.Path, "{id}")
}

// parityObject is one resource of the world: the fields the tools read
// first, in the shape most Cloud.ru APIs use. It names its project in both
// spellings, as the cards of these APIs do (scripts/api-contract-fields.json:
// project_id of a balancer and a target group, projectId of a VPC and a
// certificate): the preview of a change addressed by id reads it
// (namedProject).
const parityObject = `{"id":"` + parityVM + `","name":"web","status":"ACTIVE","state":"ACTIVE","project_id":"` + pvProject + `","projectId":"` + pvProject + `"}`

const parityPrivateZoneID = "00000000-0000-4000-8000-0000000000de"
const parityPrivateZone = `{"id":"` + parityPrivateZoneID + `","name":"corp","domain":"corp.example.","state":"ok","projectId":"` + pvProject + `","linkedVpcIds":["` + parityVM + `"]}`

// parityAnswers answer the reads of one resource and the writes that the
// fixtures above do not model: an empty list there would be no resource at
// all, and a tool that misreads it would still pass parity (delta audit
// 1.2.3). A request neither here, in the fixtures nor in parityEmptyLists
// fails the test that made it (withParityWorld).
var parityAnswers = map[string]string{
	"GET audit.api.cloud.ru/events/list/{id}":            `{"logs":[{"eventId":"event-1","eventType":"create","eventSource":"compute","eventTime":"2026-10-15T11:00:00Z"}]}`,
	"GET monitoring.api.cloud.ru/v1/{id}/export_metrics": `{"metric":{"__name__":"up","instance":"test-vm"},"values":[0,1],"timestamps":[1000,2000]}`,
	"GET monitoring.api.cloud.ru/v2/{id}/scrape_metrics": "up 0\n",
	// Reachability probes of doctor and whoami.
	"GET compute.api.cloud.ru/": `{}`,
	"GET iam.api.cloud.ru/":     `{}`,
	// One resource.
	"GET billing.api.cloud.ru/v1/agreement/{id}":                                    `{"balance":1000,"active":true}`,
	"GET ar.api.cloud.ru/v1/registries":                                             `{"registries":[{"id":"` + parityVM + `","name":"reg-old","registryType":"DOCKER","status":"ACTIVE","isPublic":false,"tariff":"standard"}]}`,
	"GET ar.api.cloud.ru/v1/registries/{id}":                                        parityObject,
	"GET certificatemanager.api.cloud.ru/v1/certificate/{id}":                       parityObject,
	"GET certificatemanager.api.cloud.ru/v1/certificate/{id}:usage":                 `{"usage":[{"service":"nlb","resourceId":"` + parityVM + `","resourceName":"lb-web"}]}`,
	"GET certificatemanager.api.cloud.ru/v1/certificate/{id}/versions":              `{"versions":[{"id":"v1","state":"ACTIVE","createdAt":"2026-10-15T11:00:00Z"}]}`,
	"GET certificatemanager.api.cloud.ru/v1/certificate/{id}/version/0:private_key": `{"private_key":"-----BEGIN PRIVATE KEY-----\nparity\n-----END PRIVATE KEY-----\n"}`,
	"GET certificatemanager.api.cloud.ru/v1/operation/{id}":                         jsonOp,
	"GET compute.api.cloud.ru/api/v1/tasks":                                         `{"items":[{"id":"` + parityNIC + `","entity_id":"` + parityVM + `","entity_type":"vm","name":"Create VM","status":"complete","created_time":"2026-11-12T10:00:00Z"}],"total":1}`,
	"GET compute.api.cloud.ru/api/v1/backups/{id}": `{"id":"` + parityVM + `","project_id":"` + pvProject + `","name":"web-copy","state":"created","type":"full","size":20480,"created_at":"2026-11-12T10:00:00Z","tags":[],` +
		`"resource":{"resource_id":"` + parityVM + `","resource_type":"virtual_machine","resource_exists":true,"resource_state":{"name":"web"}}}`,
	"GET compute.api.cloud.ru/api/v1/disks/{id}":         `{"id":"` + parityVM + `","name":"old","size":20,"state":"available"}`,
	"GET compute.api.cloud.ru/api/v1/floating-ips/{id}":  `{"id":"` + parityVM + `","ip_address":"203.0.113.10","state":"available"}`,
	"GET containers.api.cloud.ru/v2/containers":          `{"data":[{"id":"` + parityVM + `","name":"app-old","status":"RUNNING"}]}`,
	"GET containers.api.cloud.ru/v2/containers/app":      `{"name":"app","status":"RUNNING"}`,
	"GET containers.api.cloud.ru/v2/containers/app/logs": `{"data":[{"timestamp":"2026-10-15T11:00:00Z","message":"ready"}]}`,
	"GET dns.api.cloud.ru/v1/publicRecordsSole":          `{"records":[{"id":"` + parityVM + `","name":"api","type":"A","ttl":300,"values":["192.0.2.20"]}]}`,
	"GET dns.api.cloud.ru/v1/publicRecordsSole/{id}":     `{"id":"` + parityVM + `","name":"www","type":"A","values":["192.0.2.5"]}`,
	"GET dns.api.cloud.ru/v1/publicZones/{id}":           `{"id":"` + parityVM + `","name":"example","domain":"example.com.","state":"ok"}`,
	"GET dns.api.cloud.ru/v1/privateZones/{id}":          parityPrivateZone,
	"GET dns.api.cloud.ru/v1/privateZones":               `{"zones":[` + parityPrivateZone + `]}`,
	// The zone dns_record_create adds to: it looks the zone up before the
	// question (W6).
	"GET dns.api.cloud.ru/v1/publicZones":               `{"zones":[{"id":"` + parityVM + `","name":"example","domain":"example.com.","state":"ok"}]}`,
	"GET iam.api.cloud.ru/api/v2/serviceAccounts":       `{"serviceAccounts":[{"id":"` + parityVM + `","name":"sa-web","email":"sa-web@example.com","type":"SERVICE_ACCOUNT","enabled":true}]}`,
	"GET nlb.api.cloud.ru/v2/networkLoadBalancers":      `{"balancers":[{"id":"` + parityVM + `","name":"lb-old","status":"ACTIVE","vpc_id":"` + parityVM + `","external_address":{"ipv4":"203.0.113.20"}}]}`,
	"GET nlb.api.cloud.ru/v2/networkLoadBalancers/{id}": parityObject,
	"GET nlb.api.cloud.ru/v2/targetGroups":              `{"target_groups":[{"id":"` + parityVM + `","name":"tg-old","status":"ACTIVE","vpc_id":"` + parityVM + `"}]}`,
	"GET nlb.api.cloud.ru/v2/targetGroups/{id}":         parityObject,
	"GET organization.api.cloud.ru/v2/consumption":      `{"consumptions":[{"servname":"Compute","resource_name":"VM","amount":197,"amount_nds":236.4},{"servname":"Storage","resource_name":"Disk","amount":103,"amount_nds":123.6}]}`,
	"GET organization.api.cloud.ru/v3/projects":         `{"projects":[{"id":"` + pvProject + `","name":"prod","status":"ACTIVE"}]}`,
	"GET organization.api.cloud.ru/v3/quotas/usages":    `{"usages":[{"resource_type_code":"vm_count","individual_limit":10,"individual_usage":1}]}`,
	"GET secretmanager.api.cloud.ru/v2/secret":          `{"secrets":[{"id":"` + parityVM + `","name":"old","path":"app/old","description":"service secret"}]}`,
	"GET secretmanager.api.cloud.ru/v2/secret/app/db":   `{"secret":{"id":"` + parityVM + `","path":"app/db"}}`,
	"GET vpc.api.cloud.ru/v1/vpcs/{id}":                 parityObject,
	// The project's default VPC: subnet_create puts its subnet there.
	"GET vpc.api.cloud.ru/v1/vpcs": `{"vpcs":[{"id":"` + parityVM + `","name":"default","default":true}],"total":1}`,
	// A DNS server in the default VPC: dns_zone_create links a private zone
	// to it.
	"GET dns.api.cloud.ru/v1/dnsServers":              `{"servers":[{"id":"dns-1","vpcId":"` + parityVM + `","subnetId":"sub-1"}]}`,
	"GET compute.api.cloud.ru/api/v1/subnets/{id}":    `{"id":"` + parityVM + `","name":"sub","state":"created","can_delete":true}`,
	"DELETE compute.api.cloud.ru/api/v1/subnets/{id}": `{}`,
	// Writes: the operation or the empty body the API answers with.
	"DELETE ar.api.cloud.ru/v1/registries/{id}":                      jsonOp,
	"DELETE containers.api.cloud.ru/v2/containers/app":               jsonOp,
	"DELETE dns.api.cloud.ru/v1/publicRecordsSole/{id}":              jsonOp,
	"DELETE dns.api.cloud.ru/v1/publicZones/{id}":                    jsonOp,
	"PATCH dns.api.cloud.ru/v1/privateZones/{id}":                    jsonOp,
	"DELETE nlb.api.cloud.ru/v2/networkLoadBalancers/{id}":           jsonOp,
	"DELETE nlb.api.cloud.ru/v2/targetGroups/{id}":                   jsonOp,
	"DELETE vpc.api.cloud.ru/v1/vpcs/{id}":                           jsonOp,
	"DELETE certificatemanager.api.cloud.ru/v1/certificate/{id}":     jsonOp,
	"POST certificatemanager.api.cloud.ru/v1/certificate/{id}:renew": jsonOp,
	"DELETE compute.api.cloud.ru/api/v1/disks/{id}":                  `{}`,
	"PUT compute.api.cloud.ru/api/v1/disks/{id}":                     `{"id":"` + parityVM + `","size":50,"state":"available"}`,
	"POST compute.api.cloud.ru/api/v1/disks/{id}/attach":             `{}`,
	// backup_create: the backup the platform took, already made.
	"POST compute.api.cloud.ru/api/v1/backups":             `{"id":"` + parityVM + `","name":"web-backup","state":"created","type":"full","size":20480}`,
	"POST compute.api.cloud.ru/api/v1/backups/{id}/action": `{"id":"` + parityDiskBackup + `","state":"created"}`,
	"DELETE compute.api.cloud.ru/api/v1/backups/{id}":      `{}`,
	"POST compute.api.cloud.ru/api/v1/disks/{id}/detach":   `{}`,
	"DELETE compute.api.cloud.ru/api/v1/floating-ips/{id}": `{}`,
	"DELETE compute.api.cloud.ru/api/v1/images/{id}":       `{}`,
	"DELETE compute.api.cloud.ru/api/v1/nat-gateways/{id}": `{}`,
	"DELETE secretmanager.api.cloud.ru/v2/secret/app/db":   `{}`,
	"POST secretmanager.api.cloud.ru/v2/version":           `{"secret":{"id":"` + parityVM + `","path":"app/db"},"version":{"id":2,"state":"ENABLED"}}`,
}

// parityEmptyLists are the lists the world leaves empty on purpose: the
// answer {"items":[],"total":0} is the model, and the reason says why
// nothing in it is enough for the tool. Only lists (a GET whose last segment
// is no {id} and no :action, TestParityWorld_EmptyListsAreLists).
var parityEmptyLists = map[string]string{
	"GET certificatemanager.api.cloud.ru/v1/certificate":         "no certificate yet: cert_import and cert_issue_le names are free",
	"GET compute.api.cloud.ru/api/v1/floating-ips":               "no allocated addresses: deploy can select a free floating IP name",
	"GET compute.api.cloud.ru/api/v1/images":                     "no private image: image_create's name is free, image_list empty",
	"GET compute.api.cloud.ru/api/v1/security-groups/{id}/rules": "a group without rules: open_ports adds them all",
	"GET organization.api.cloud.ru/v3/quotas/resourceTypes":      "no quota types: rows keep their codes",
	"GET secretmanager.api.cloud.ru/v2/version/app/db":           "no version of the secret: secret_value finds none",
}

// parityNIC is the network interface of the VM parityVM.
const parityNIC = "00000000-0000-4000-8000-0000000000f1"

// parityAttachedDisk is a data disk the VM parityVM has: disk_detach
// detaches it. The project's other disk (parityVM) no VM has — for it
// disk_detach is a repeat, already_detached (D81).
const parityAttachedDisk = "00000000-0000-4000-8000-0000000000f2"

// parityDiskBackup is a backup of a disk, created: what backup_restore
// restores (the backup of the world, parityVM's, is a VM's).
const parityDiskBackup = "00000000-0000-4000-8000-0000000000c9"

// parityRestored is the name of the disk the last restore of the world
// made, listed by the next read of the disks only.
var parityRestored struct {
	sync.Mutex
	name string
}

// parityDiskBackupJSON is the card of parityDiskBackup.
const parityDiskBackupJSON = `{"id":"` + parityDiskBackup + `","project_id":"` + pvProject + `","name":"data-copy","state":"created","type":"full","size":10240,"created_at":"2026-11-12T10:00:00Z",` +
	`"resource":{"resource_id":"` + parityAttachedDisk + `","resource_type":"disk","resource_exists":true,"resource_state":{"name":"data","size":20,` +
	`"disk_type":{"id":"` + parityVM + `","name":"SSD"},"availability_zone":{"id":"` + pvZone + `","name":"ru.AZ-1"}}}}`

// parityStoppedVM is a second VM of the project, stopped: vm_start starts
// it (the VM parityVM runs — for it vm_start is a repeat).
const parityStoppedVM = "00000000-0000-4000-8000-0000000000f3"

// stoppedVMJSON is the VM parityStoppedVM as the compute API reads it, in
// state.
func stoppedVMJSON(state string) string {
	return `{"id":"` + parityStoppedVM + `","name":"batch","state":"` + state + `","interfaces":[{"id":"` + parityNIC +
		`","name":"eth0","type":"regular","ip_address":"192.0.2.6","primary":true,"state":"created"}]}`
}

// parityRunningVM is a third VM of the project, running: vm_stop stops it.
// Not parityVM: the other tools of the world read that one running, and a
// stop of it would change their world.
const parityRunningVM = "00000000-0000-4000-8000-0000000000f4"

// runningVMJSON is the VM parityRunningVM as the compute API reads it, in
// state.
func runningVMJSON(state string) string {
	return `{"id":"` + parityRunningVM + `","name":"cron","state":"` + state + `","interfaces":[{"id":"` + parityNIC +
		`","name":"eth0","type":"regular","ip_address":"192.0.2.7","primary":true,"state":"created"}]}`
}

// parityRunningNIC is an attached interface of parityRunningVM and
// parityFreeNIC is an unattached (free) interface in the parity world.
const (
	parityRunningNIC = "00000000-0000-4000-8000-0000000000f6"
	parityFreeNIC    = "00000000-0000-4000-8000-0000000000f7"
	parityAppSG      = "00000000-0000-4000-8000-0000000000f8"
	paritySubnet     = "00000000-0000-4000-8000-0000000000f9"
)

// parityResizeVM is a fourth VM of the project, running on lowcost10-2-4:
// vm_resize takes it to lowcost10-4-8 (the flavors of previewCloud).
const parityResizeVM = "00000000-0000-4000-8000-0000000000f5"

// resizeVMJSON is the VM parityResizeVM as the compute API reads it, in
// state, on the flavor of the catalogue of previewCloud named.
func resizeVMJSON(state, flavor string) string {
	id, cpu, ram := pvFlavor, 2, 4
	if flavor == "lowcost10-4-8" {
		id, cpu, ram = "00000000-0000-0000-0000-0000000000e5", 4, 8
	}
	return fmt.Sprintf(`{"id":"%s","name":"queue","state":"%s","flavor":{"id":"%s","name":"%s","cpu":%d,"ram":%d,"gpu":0,"oversubscription":"1:10","free_tier":false},`+
		`"availability_zone":{"id":"%s","name":"ru.AZ-1"},"interfaces":[{"id":"%s","name":"eth0","type":"regular","ip_address":"192.0.2.8","primary":true,"state":"created"}]}`,
		parityResizeVM, state, id, flavor, cpu, ram, pvZone, parityNIC)
}

// computeParity: the compute API beyond previewCloud — the VM with its
// interface (tg_create picks it), the project's disks and SNAT gateway
// (disk_delete and snat_delete look them up; image_create takes the zone
// of the disk, which the API always names); nil for the rest.
func computeParity(r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	switch r.URL.Path {
	case "/api/v1/vms/" + parityVM:
		_, _ = io.WriteString(w, `{"id":"`+parityVM+`","name":"web","state":"running","interfaces":[{"id":"`+parityNIC+`","name":"eth0","type":"regular","ip_address":"192.0.2.5"}]}`)
	case "/api/v1/floating-ips/" + parityRecordedFIP:
		if r.Method != http.MethodGet {
			return nil
		}
		_, _ = io.WriteString(w, `{"id":"`+parityRecordedFIP+`","ip_address":"203.0.113.10","state":"in_use","vm":{"id":"`+parityVM+`"}}`)
	case "/api/v1/vms/" + parityStoppedVM:
		if r.Method != http.MethodGet {
			return nil
		}
		_, _ = io.WriteString(w, stoppedVMJSON("stopped"))
	case "/api/v1/vms/" + parityRunningVM:
		if r.Method != http.MethodGet {
			return nil
		}
		_, _ = io.WriteString(w, runningVMJSON("running"))
	case "/api/v1/vms/" + parityResizeVM:
		if r.Method != http.MethodGet {
			return nil
		}
		_, _ = io.WriteString(w, resizeVMJSON("running", "lowcost10-2-4"))
	case "/api/v1/backups/" + parityDiskBackup + "/action":
		// The restore makes a disk: the next read of the disks lists it,
		// once (parityRestored), as the platform's would.
		var body struct {
			Resource struct {
				TargetConfig struct {
					Name string `json:"name"`
				} `json:"target_config"`
			} `json:"resource"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		parityRestored.Lock()
		parityRestored.name = body.Resource.TargetConfig.Name
		parityRestored.Unlock()
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, parityDiskBackupJSON)
	case "/api/v1/backups":
		if r.Method != http.MethodGet {
			return nil
		}
		// The backups of the project: the disk's, which backup_restore
		// addresses by id (the call's project holds it).
		_, _ = io.WriteString(w, `{"items":[`+parityDiskBackupJSON+`],"total":1}`)
	case "/api/v1/backups/" + parityDiskBackup:
		if r.Method != http.MethodGet {
			return nil
		}
		_, _ = io.WriteString(w, parityDiskBackupJSON)
	case "/api/v1/disks/" + parityAttachedDisk:
		if r.Method != http.MethodGet {
			return nil
		}
		_, _ = io.WriteString(w, `{"id":"`+parityAttachedDisk+`","name":"data","size":20,"state":"in_use","disk_type":{"name":"SSD"},"availability_zone":{"name":"zone-a"},`+
			`"bootable":false,"encrypted":true,"readonly":false,"serial_id":"test-serial","vms":[{"id":"`+parityVM+`","name":"web","primary":false,"state":"running"}]}`)
	case "/api/v1/disks":
		if r.Method != http.MethodPost {
			items := `{"id":"` + parityVM + `","name":"old","size":20,"state":"available","vms":[],"availability_zone":{"id":"` + pvZone + `"}}`
			total := 1
			parityRestored.Lock()
			if parityRestored.name != "" {
				total++
				items += `,{"id":"` + parityDiskBackup + `","name":"` + parityRestored.name + `","size":20,"state":"available"}`
				parityRestored.name = ""
			}
			parityRestored.Unlock()
			_, _ = fmt.Fprintf(w, `{"items":[%s],"total":%d}`, items, total)
			break
		}
		_, _ = io.WriteString(w, `{"id":"`+parityVM+`","name":"data","size":20,"status":"creating"}`)
	case "/api/v1/subnets":
		// The list is previewCloud's; the create answers the new subnet,
		// and refuses the network and its size together, as the platform
		// does (cloud-e2e run 150).
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if _, size := body["prefix_length"]; size && body["subnet_address"] != nil {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = io.WriteString(w, `{"detail":"Either subnet_address or prefix_length should be submitted, not both"}`)
			break
		}
		_, _ = io.WriteString(w, `{"id":"`+parityVM+`","name":"sub-new","state":"creating"}`)
	case "/api/v1/interfaces":
		if r.Method != http.MethodGet {
			return nil
		}
		_, _ = io.WriteString(w, `{"items":[`+
			`{"id":"`+parityRunningNIC+`","name":"api-nic","description":"primary interface","ip_address":"192.0.2.7","state":"created","type":"regular","primary":true,`+
			`"created_time":"2026-01-02T00:00:00Z","modified_time":"2026-01-02T01:00:00Z",`+
			`"vm":{"id":"`+parityRunningVM+`","name":"api","state":"running"},`+
			`"subnet":{"id":"`+paritySubnet+`","name":"default","subnet_address":"192.0.2.0/24","state":"created","routed_network":true},`+
			`"floating_ip":{"id":"`+parityVM+`","name":"api-fip","ip_address":"203.0.113.10","state":"in_use"},`+
			`"security_groups":[{"id":"`+parityAppSG+`","name":"app-sg","state":"created"}],`+
			`"allowed_address_pairs":[{"ip_address":"192.0.2.50","mac_address":"02:00:00:00:00:01"}]},`+
			`{"id":"`+parityFreeNIC+`","name":"spare-nic","ip_address":"192.0.2.9","state":"created","type":"regular","primary":false,`+
			`"vm":null,`+
			`"subnet":{"id":"`+paritySubnet+`","name":"default","subnet_address":"192.0.2.0/24","state":"created"},`+
			`"security_groups":[{"id":"`+parityAppSG+`","name":"app-sg","state":"created"}],`+
			`"allowed_address_pairs":[]}`+
			`],"total":2}`)
	case "/api/v1/nat-gateways":
		if r.Method == http.MethodPost {
			_, _ = io.WriteString(w, `{"id":"`+parityVM+`","name":"nat-new","status":"CREATING"}`)
			break
		}
		_, _ = io.WriteString(w, `{"items":[{"id":"`+parityVM+`","name":"nat","status":"ACTIVE"}],"total":1}`)
	default:
		return nil
	}
	return w
}

// dbaasParity: the versions and the specifications a create picks from
// (Managed Kafka and Redis answer alike).
func dbaasParity(r *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	switch r.URL.Path {
	case "/v1/clusters":
		_, _ = io.WriteString(w, `{"clusters":[{"id":"`+parityVM+`","name":"dbaas-old","status":"RUNNING","version":"1","brokers_count":1}]}`)
	case "/v1/clusters/" + parityVM:
		_, _ = io.WriteString(w, `{"id":"`+parityVM+`","name":"c1","status":"RUNNING"}`)
	case "/v1/versions":
		_, _ = io.WriteString(w, `{"versions":[{"id":"`+parityDbaasVer+`","name":"1"}]}`)
	case "/v1/specifications":
		_, _ = io.WriteString(w, `{"specifications":[{"id":"`+parityDbaasSpec+`","name":"small","cpu":2,"memory":4}]}`)
	default:
		http.Error(w, `{"message":"no such path"}`, 404)
	}
	return w.Result(), nil
}

func pgParity(r *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	switch {
	case r.URL.Path == "/v1/clusters":
		_, _ = io.WriteString(w, `{"clusters":[{"id":"`+parityVM+`","name":"pg-old","status":"RUNNING","version":"17","project_id":"`+pvProject+`"}]}`)
	case r.URL.Path == "/v1/clusters/"+parityVM:
		_, _ = io.WriteString(w, `{"id":"`+parityVM+`","name":"web","status":"RUNNING","project_id":"`+pvProject+`"}`)
	case r.URL.Path == "/v1/versions":
		_, _ = io.WriteString(w, `{"versions":[{"id":"v17","name":"17"}]}`)
	case r.URL.Path == "/v1/specifications":
		_, _ = io.WriteString(w, `{"specifications":[{"id":"`+parityPGSpec+`","display_name":"std","cpu":2,"memory":4,"deployment_mode":"STANDARD","min_storage_gb":20,"max_hosts":2}]}`)
	case strings.HasSuffix(r.URL.Path, "/databases") && r.Method == http.MethodGet:
		_, _ = io.WriteString(w, `{"databases":[{"name":"old"}]}`) // pg_db_delete looks it up (D26)
	case strings.HasSuffix(r.URL.Path, "/users") && r.Method == http.MethodGet:
		_, _ = io.WriteString(w, `{"users":[{"name":"old"}]}`) // pg_user_delete looks it up (D26)
	case strings.HasSuffix(r.URL.Path, "/backups") && r.Method == http.MethodGet:
		_, _ = io.WriteString(w, `{"backups":[]}`) // pg_backup_create checks the name is free
	default:
		http.Error(w, `{"message":"no such path"}`, 404)
	}
	return w.Result(), nil
}

const (
	parityPGSpec    = "00000000-0000-4000-8000-000000000055"
	parityDbaasSpec = "00000000-0000-4000-8000-000000000056"
	parityDbaasVer  = "00000000-0000-4000-8000-000000000057"
)

type freeFIPCloud struct{ provision.CloudAPI }

func (freeFIPCloud) ListFloatingIPs(context.Context, string) ([]*provision.FloatingIP, error) {
	return []*provision.FloatingIP{{ID: parityVM, IPAddress: "203.0.113.10", State: "available"}}, nil
}

// Use the same filtered HTTP reader in the CLI and MCP parity worlds.
func (p parityCloud) VMTasks(ctx context.Context, project, vm string, offset, limit int) (*provision.VMTaskPage, error) {
	return p.CloudAPI.(provision.VMTaskReader).VMTasks(ctx, project, vm, offset, limit)
}

// imageGetCloud returns an image ready in a zone with one required custom
// metadata field for image_get.
type imageGetCloud struct{ provision.CloudAPI }

func (imageGetCloud) GetImage(_ context.Context, id string) (*provision.ImageDetail, error) {
	return &provision.ImageDetail{
		ID:      id,
		Name:    "Ubuntu 22.04",
		MinDisk: 20,
		AvailZones: []provision.ImageAvailZone{
			{AvailabilityZoneID: pvZone, AvailabilityZoneName: "ru.AZ-1", State: "created", Uploaded: true},
		},
		MetadataFields: []provision.ImageMetadataField{
			{Name: "name", FieldType: "linux_login", DefaultValue: "user1", MandatoryGroup: "name"},
			{Name: "public_key", FieldType: "public_key", MandatoryGroup: "authentication"},
			{Name: "app_domain", FieldType: "string", MandatoryGroup: "app"},
		},
	}, nil
}
