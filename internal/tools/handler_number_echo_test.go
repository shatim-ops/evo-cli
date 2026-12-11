// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

// Every handler-level numeric USAGE refusal names the argument and the rule or
// bound, never the caller's number — before consent and without writing to the
// cloud (#2583: numeric arguments across handlers, storage minimums,
// master_count and stack manifest kafka brokers, in both EN and RU).
func TestHandlers_NumberRefusalDoesNotEchoTheValue(t *testing.T) {
	t.Cleanup(func() { i18n.SetLang(i18n.EN) })
	for _, lang := range []string{i18n.EN, i18n.RU} {
		i18n.SetLang(lang)
		t.Run(lang, checkHandlerNumberRefusals)
	}
}

func checkHandlerNumberRefusals(t *testing.T) {
	const (
		canary    = 271836509
		canaryStr = "271836509"
		canarySci = "2.71836509"
		canary2   = 271836510
		canary2S  = "271836510"
	)

	assertNoNumberEcho := func(t *testing.T, label string, m map[string]any, text string, isErr bool, forbidden ...string) {
		t.Helper()
		if !isErr {
			t.Fatalf("%s: expected USAGE error, got non-error: %s", label, text)
		}
		if m["status"] == "confirmation_required" {
			t.Fatalf("%s: asked for consent instead of refusing: %s", label, text)
		}
		wantReason(t, label, m, text, "USAGE")
		for _, tok := range forbidden {
			if strings.Contains(text, tok) {
				t.Errorf("%s: refusal echoes caller number %q: %s", label, tok, text)
			}
		}
	}

	// 1-3: ca_deploy (port, min_instances, max_instances) — refused before any cloud call.
	rNoCloud := New(nil)
	for _, tc := range []struct {
		label   string
		args    map[string]any
		bad     []string
		wantArg string
	}{
		{"ca_deploy.port out of range", map[string]any{"name": "app", "image": "nginx:1", "port": float64(canary)}, []string{canaryStr, canarySci}, ""},
		{"ca_deploy.port reserved", map[string]any{"name": "app", "image": "nginx:1", "port": float64(9091)}, []string{"port 9091", "порт 9091"}, ""},
		{"ca_deploy.min_instances", map[string]any{"name": "app", "image": "nginx:1", "min_instances": float64(canary), "max_instances": float64(1)}, []string{canaryStr, canarySci}, ""},
		{"ca_deploy.max_instances", map[string]any{"name": "app", "image": "nginx:1", "min_instances": float64(canary2), "max_instances": float64(canary)}, []string{canaryStr, canarySci, canary2S}, ""},
		// 4: deploy_plan.disk_gb
		{"deploy_plan.disk_gb", map[string]any{"product": "app", "disk_gb": float64(-canary)}, []string{canaryStr, canarySci}, "disk_gb"},
		// 5: disk_create.size_gb
		{"disk_create.size_gb over max", map[string]any{"name": "data", "size_gb": float64(canary)}, []string{canaryStr, canarySci}, ""},
		// 6: disk_resize.size_gb (over max)
		{"disk_resize.size_gb over max", map[string]any{"disk_id": "00000000-0000-4000-8000-000000000001", "size_gb": float64(canary)}, []string{canaryStr, canarySci}, ""},
		// 13a: kafka_create.brokers negative
		{"kafka_create.brokers negative", map[string]any{"name": "events", "brokers": float64(-canary)}, []string{canaryStr, canarySci}, ""},
		// 21-22: redis_create.replicas, redis_create.shards
		{"redis_create.replicas", map[string]any{"name": "cache", "replicas": float64(canary)}, []string{canaryStr, canarySci}, ""},
		{"redis_create.shards", map[string]any{"name": "cache", "shards": float64(canary)}, []string{canaryStr, canarySci}, ""},
		// stack_plan manifest.kafka.brokers
		{"stack_plan.kafka.brokers", map[string]any{"manifest": map[string]any{"name": "app", "kafka": map[string]any{"brokers": float64(-canary)}}}, []string{canaryStr, canarySci}, "manifest.kafka.brokers"},
	} {
		m, text, isErr := callNamed(t, rNoCloud, strings.Split(tc.label, ".")[0], tc.args)
		assertNoNumberEcho(t, tc.label, m, text, isErr, tc.bad...)
		if tc.wantArg != "" && !strings.Contains(text, tc.wantArg) {
			t.Errorf("%s: refusal must name %q: %s", tc.label, tc.wantArg, text)
		}
	}

	// 16: logs.tail negative — refused in Engine.Logs before reading state or SSH.
	rLogs := raRegistry(t, &raAPI{}, raCloud{}, nil)
	m, text, isErr := callNamed(t, rLogs, "logs", map[string]any{"tail": float64(-canary)})
	assertNoNumberEcho(t, "logs.tail", m, text, isErr, canaryStr, canarySci)

	// 6b: disk_resize.size_gb smaller than or equal to current disk size.
	diskID := "00000000-0000-4000-8000-0000000000d1"
	var diskMutating []string
	fDisk := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
			diskMutating = append(diskMutating, r.Method+" "+r.URL.Path)
		}
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/disks/"+diskID) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(fmt.Sprintf(`{"id":%q,"name":"data","size":500,"state":"available"}`, diskID)))
			return true
		}
		return false
	}}
	rDisk := apiFakeRegistry(t, fDisk)
	m, text, isErr = callNamed(t, rDisk, "disk_resize", map[string]any{"disk_id": diskID, "size_gb": float64(317)})
	assertNoNumberEcho(t, "disk_resize.size_gb smaller", m, text, isErr, "317")
	m, text, isErr = callNamed(t, rDisk, "disk_resize", map[string]any{"disk_id": diskID, "size_gb": float64(500)})
	assertNoNumberEcho(t, "disk_resize.size_gb equal", m, text, isErr, "500")
	if !strings.Contains(text, "size_gb") {
		t.Errorf("disk_resize.size_gb equal: refusal must name size_gb: %s", text)
	}
	if len(diskMutating) != 0 {
		t.Errorf("disk_resize sent mutating HTTP requests on USAGE refusal: %v", diskMutating)
	}

	// 7-12: k8s_plan, k8s_create, k8s_add_nodepool (cpu, ram_gb) + master_count.
	fK8s := &raAPI{flavors: `[{"flavorId":"fl-2-4","name":"gen-2-4","cpu":2,"ram":4}]`}
	rK8s := raRegistry(t, fK8s, raCloud{
		subnets: raSubnets(),
		sgs:     []*provision.SecurityGroup{{ID: "sg-az1", Name: "SSH-access_ru.AZ-1", AvailabilityZoneID: raAZ1}},
	}, nil)
	for _, tc := range []struct {
		label string
		tool  string
		args  map[string]any
	}{
		{"k8s_plan.cpu", "k8s_plan", map[string]any{"zone": "ru.AZ-1", "cluster_sa_id": "sa-1", "cpu": float64(canary)}},
		{"k8s_plan.ram_gb", "k8s_plan", map[string]any{"zone": "ru.AZ-1", "cluster_sa_id": "sa-1", "ram_gb": float64(canary)}},
		{"k8s_create.cpu", "k8s_create", map[string]any{"zone": "ru.AZ-1", "cluster_sa_id": "sa-1", "cpu": float64(canary)}},
		{"k8s_create.ram_gb", "k8s_create", map[string]any{"zone": "ru.AZ-1", "cluster_sa_id": "sa-1", "ram_gb": float64(canary)}},
		{"k8s_create.master_count", "k8s_create", map[string]any{"zone": "ru.AZ-1", "cluster_sa_id": "sa-1", "master_count": float64(canary)}},
		{"k8s_add_nodepool.cpu", "k8s_add_nodepool", map[string]any{"cluster_id": "cl-1", "cpu": float64(canary)}},
		{"k8s_add_nodepool.ram_gb", "k8s_add_nodepool", map[string]any{"cluster_id": "cl-1", "ram_gb": float64(canary)}},
	} {
		m, text, isErr := callNamed(t, rK8s, tc.tool, tc.args)
		assertNoNumberEcho(t, tc.label, m, text, isErr, canaryStr, canarySci)
	}
	if n := fK8s.postCount(); n != 0 {
		t.Errorf("k8s refusals sent %d POST", n)
	}

	// 13-15, 17-20: kafka_create (brokers, cpu, ram, storage_gib), pg_create (instances, cpu, ram, storage_gb), redis_create (cpu, ram, storage_gb).
	fDbaas := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodGet {
			return false
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/v1/clusters") && strings.Contains(r.URL.Host, "postgresql"):
			_, _ = w.Write([]byte(`{"clusters":[]}`))
			return true
		case strings.Contains(r.URL.Host, "postgresql") && strings.HasSuffix(r.URL.Path, "/versions"):
			_, _ = w.Write([]byte(`{"versions":[{"name":"16"}]}`))
			return true
		case strings.Contains(r.URL.Host, "postgresql") && strings.HasSuffix(r.URL.Path, "/specifications"):
			_, _ = w.Write([]byte(`{"specifications":[{"id":"sp-pg","cpu":2,"memory":4,"deployment_mode":"standard","min_storage_gb":50,"max_hosts":2}]}`))
			return true
		case strings.Contains(r.URL.Host, "kafka") && strings.HasSuffix(r.URL.Path, "/specifications"):
			_, _ = w.Write([]byte(`{"specifications":[{"id":"sp-k","cpu":2,"memory":4,"min_storage_gb":40,"min_brokers":1,"max_brokers":5}]}`))
			return true
		case strings.Contains(r.URL.Host, "redis") && strings.HasSuffix(r.URL.Path, "/specifications"):
			_, _ = w.Write([]byte(`{"specifications":[{"id":"sp-r","cpu":2,"memory":4,"min_storage_gb":40}]}`))
			return true
		}
		return false
	}}
	rDbaas := apiFakeRegistry(t, fDbaas)
	for _, tc := range []struct {
		label string
		tool  string
		args  map[string]any
		bad   []string
	}{
		{"kafka_create.brokers over max", "kafka_create", map[string]any{"name": "events", "specification_id": "sp-k", "brokers": float64(canary)}, []string{canaryStr, canarySci}},
		{"kafka_create.cpu", "kafka_create", map[string]any{"name": "events", "cpu": float64(canary), "ram": float64(4)}, []string{canaryStr, canarySci}},
		{"kafka_create.ram", "kafka_create", map[string]any{"name": "events", "cpu": float64(2), "ram": float64(canary)}, []string{canaryStr, canarySci}},
		{"kafka_create.storage_gib below min", "kafka_create", map[string]any{"name": "events", "specification_id": "sp-k", "storage_gib": float64(17)}, []string{"17"}},
		{"pg_create.instances over max", "pg_create", map[string]any{"name": "appdb", "specification_id": "sp-pg", "instances": float64(canary)}, []string{canaryStr, canarySci}},
		{"pg_create.cpu", "pg_create", map[string]any{"name": "appdb", "cpu": float64(canary), "ram": float64(4)}, []string{canaryStr, canarySci}},
		{"pg_create.ram", "pg_create", map[string]any{"name": "appdb", "cpu": float64(2), "ram": float64(canary)}, []string{canaryStr, canarySci}},
		{"pg_create.storage_gb below min", "pg_create", map[string]any{"name": "appdb", "specification_id": "sp-pg", "storage_gb": float64(19)}, []string{"19"}},
		{"redis_create.cpu", "redis_create", map[string]any{"name": "cache", "cpu": float64(canary), "ram": float64(4)}, []string{canaryStr, canarySci}},
		{"redis_create.ram", "redis_create", map[string]any{"name": "cache", "cpu": float64(2), "ram": float64(canary)}, []string{canaryStr, canarySci}},
		{"redis_create.storage_gb below min", "redis_create", map[string]any{"name": "cache", "specification_id": "sp-r", "storage_gb": float64(23)}, []string{"23"}},
	} {
		m, text, isErr := callNamed(t, rDbaas, tc.tool, tc.args)
		assertNoNumberEcho(t, tc.label, m, text, isErr, tc.bad...)
	}
	if _, posted := fDbaas.posted(""); posted {
		t.Errorf("dbaas refusals sent POST")
	}
}
