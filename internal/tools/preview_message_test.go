// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/deployplan"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

// gatedPreviewArgs adjusts contractArgs so the call gets past the checks
// before the gate: the type sweep fills every argument, and some pairs
// exclude each other (image and image_id) or need a valid value
// (master_count).
var gatedPreviewArgs = map[string]func(a map[string]any){
	"deploy":              func(a map[string]any) { delete(a, "image") },
	"provision":           func(a map[string]any) { delete(a, "image") },
	"destroy":             func(a map[string]any) { delete(a, "vm_id"); delete(a, "name") }, // the current deployment
	"image_create":        func(a map[string]any) { delete(a, "image_metadata") },
	"disk_create":         func(a map[string]any) { delete(a, "attach_to") },
	"backup_create":       func(a map[string]any) { delete(a, "vm_id") },                                // one source: the disk
	"dns_zone_create":     func(a map[string]any) { delete(a, "vpc_id"); a["domain"] = "example.com." }, // a public zone takes no VPC
	"release_floating_ip": func(a map[string]any) { delete(a, "ip_address") },
	"tg_create":           func(a map[string]any) { delete(a, "targets") },
	"vpc_route_create": func(a map[string]any) {
		delete(a, "next_hop_vip_id")
		delete(a, "next_hop_magic_router_id")
		delete(a, "next_hop_az")
	},
	"dns_record_create": func(a map[string]any) { delete(a, "values") },
	"cert_issue_le":     func(a map[string]any) { a["dns_names"] = []any{"web.example.com"} },
	"lb_create":         func(a map[string]any) { a["zone"] = contractID; delete(a, "subnet_id") },
}

// gatedPreviewBody is the 200 answer of the cloud for the tools whose
// preview finds its argument in a list (snat_delete: the gateway; lb_create:
// the zone).
const gatedPreviewBody = `{"items":[{"id":"` + contractID + `","name":"web","status":"ACTIVE"}],` +
	`"total":1,"id":"` + contractID + `","name":"web","done":true,"status":"ACTIVE"}`

// gatedPreviewFixtures drive the tools whose preview needs answers of their
// own API that the generic sweep has not (the addon catalogue, the DBaaS
// specifications): each builds its registry on its fake (which takes
// httpretry.DefaultBase) and returns the tool's answer.
var gatedPreviewFixtures = map[string]func(t *testing.T) string{
	// A delete asks consent for what the cloud has; what it does not have
	// is already deleted (D26): these look their resource up in its list.
	"disk_delete": func(t *testing.T) string { return liveDelete(t, "disk_delete", map[string]any{"disk_id": liveID}) },
	// backup_restore reads the backup — a disk's, created — and the disks
	// of the project before its question.
	"backup_restore": func(t *testing.T) string {
		_, text, _ := backupRestore(t, &restoreWorld{}, nil)
		return text
	},
	// subnet_create needs the project's VPC and zone (subnet_test.go).
	"subnet_create": func(t *testing.T) string {
		_, text, _ := callNamed(t, subnetRegistry(t, newSubnetAPI()), "subnet_create", map[string]any{"name": "web", "cidr": "10.10.0.0/24", "zone": "ru.AZ-1"})
		return text
	},
	"pg_db_delete": func(t *testing.T) string {
		return liveDelete(t, "pg_db_delete", map[string]any{"cluster_id": liveID, "name": liveName})
	},
	"pg_user_delete": func(t *testing.T) string {
		return liveDelete(t, "pg_user_delete", map[string]any{"cluster_id": liveID, "name": liveName})
	},
	"vpc_route_delete": func(t *testing.T) string {
		return liveDelete(t, "vpc_route_delete", map[string]any{"vpc_id": liveID, "route_id": liveID})
	},
	// s3_bucket_create reads the profile's buckets before its question
	// (D101): Object Storage of the fake, with no bucket of this name.
	"s3_bucket_create": func(t *testing.T) string {
		_, text, _ := callNamed(t, apiFakeS3Registry(t, &apiFake{own: liveWorld}), "s3_bucket_create", map[string]any{"bucket": "new-bucket"})
		return text
	},
	"s3_rm": func(t *testing.T) string {
		return liveDelete(t, "s3_rm", map[string]any{"bucket": liveName, "key": liveName})
	},
	// S3 deletes only an empty bucket: the plan refuses one with objects
	// before the question (W6), so the bucket of the preview is empty.
	"s3_bucket_delete": func(t *testing.T) string {
		f := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Host != "s3.cloud.ru" && !strings.HasSuffix(r.URL.Host, ".s3.cloud.ru") {
				return liveWorld(w, r)
			}
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">`+
				`<Name>`+liveName+`</Name><KeyCount>0</KeyCount><MaxKeys>1</MaxKeys><IsTruncated>false</IsTruncated></ListBucketResult>`)
			return true
		}}
		_, text, _ := callNamed(t, apiFakeS3Registry(t, f), "s3_bucket_delete", map[string]any{"bucket": liveName})
		return text
	},
	// The preview of a new VM reads the flavors, the image and the price
	// (spec REQ-7): on the generic answers the image is not the project's,
	// and the preview refuses it, as provision would after consent.
	// The preview of a cluster resolves its plan, of a node pool its
	// flavor, from the catalogue of Managed Kubernetes (D29).
	"k8s_create": func(t *testing.T) string {
		_, text, _ := callNamed(t, raRegistry(t, &raAPI{}, raCloud{subnets: raSubnets()}, nil), "k8s_create",
			map[string]any{"zone": "ru.AZ-1", "cluster_sa_id": raClusterSA})
		return text
	},
	"k8s_add_nodepool": func(t *testing.T) string {
		_, text, _ := callNamed(t, raRegistry(t, &raAPI{}, raCloud{subnets: raSubnets()}, nil), "k8s_add_nodepool",
			map[string]any{"cluster_id": raCluster, "security_group_id": "sg-1"})
		return text
	},
	"provision": func(t *testing.T) string {
		r, _ := cancelRegistry(t, &productCloud{})
		_, text, _ := callNamed(t, r, "provision", map[string]any{"name": "web", "image_metadata": map[string]any{"admin_email": "ops@example.test"}})
		return text
	},
	"deploy": func(t *testing.T) string {
		r, _ := cancelRegistry(t, &productCloud{})
		_, text, _ := callNamed(t, r, "deploy", map[string]any{})
		return text
	},
	// open_ports reads its group and the group's rules before the question
	// (G13-23, D35): the zone's group of the fault cloud.
	"open_ports": func(t *testing.T) string {
		r, _ := faultToolsRegistry(t, &faultCloud{})
		_, text, _ := callNamed(t, r, "open_ports", map[string]any{"security_group": "SSH-access_ru.AZ-1", "ports": []any{float64(8080)}, allowInternetArg: true})
		return text
	},
	// fip_attach finds the address and the VM before the question (W6): a
	// free address and a VM with its interface in the fault cloud.
	"fip_attach": func(t *testing.T) string {
		c := &faultCloud{
			vms:  []faultVM{{ID: faultID(0x41), Name: "web", Status: "running"}},
			fips: []faultFIP{{ID: faultID(0x42), IP: "203.0.113.10", State: "available"}},
		}
		r, _ := faultToolsRegistry(t, c)
		_, text, _ := callNamed(t, r, "fip_attach", map[string]any{"fip": "203.0.113.10", "vm": faultID(0x41)})
		return text
	},
	// disk_attach and disk_detach find the VM and read the disk's state
	// before the question (D53): a VM and a settled disk.
	"disk_resize": func(t *testing.T) string {
		r := transientDiskRegistry(t, &transientDiskCloud{faultCloud: &faultCloud{}, from: "available"})
		_, text, _ := callNamed(t, r, "disk_resize", map[string]any{"disk_id": faultDisk, "size_gb": 40})
		return text
	},
	"disk_attach": func(t *testing.T) string {
		r := transientDiskRegistry(t, &transientDiskCloud{faultCloud: &faultCloud{}, from: "available"})
		_, text, _ := callNamed(t, r, "disk_attach", diskChanges["disk_attach"])
		return text
	},
	"disk_detach": func(t *testing.T) string {
		r := transientDiskRegistry(t, &transientDiskCloud{faultCloud: &faultCloud{}, from: "in_use"})
		_, text, _ := callNamed(t, r, "disk_detach", diskChanges["disk_detach"])
		return text
	},
	// k8s_nodepool_scale reads the pool before the question (D99): a
	// running pool of two nodes, scaled to three.
	"k8s_nodepool_scale": func(t *testing.T) string {
		w := &poolWorld{status: poolRunning}
		w.setCount(2)
		_, text, _ := scale(t, w, 3, false)
		return text
	},
	"k8s_upgrade": func(t *testing.T) string {
		r := upgradeRegistry(t, defaultUpgradeWorld())
		_, text, _ := callNamed(t, r, "k8s_upgrade", map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1"})
		return text
	},
	"k8s_nodepool_upgrade": func(t *testing.T) string {
		w := defaultUpgradeWorld()
		w.clusterVersion = "v1.32.1"
		r := upgradeRegistry(t, w)
		_, text, _ := callNamed(t, r, "k8s_nodepool_upgrade", map[string]any{"nodepool_id": upgradePoolID, "version": "v1.32.1"})
		return text
	},
	// k8s_nodepool_delete reads the pool and the pools of its cluster
	// before the question: a running pool next to another one.
	"k8s_nodepool_delete": func(t *testing.T) string {
		w := &poolWorld{status: poolRunning, others: []string{poolRunning}}
		w.setCount(2)
		_, text, _ := poolDelete(t, w, false)
		return text
	},
	// vm_start reads the VM before the question (D99): a stopped VM.
	"vm_start": func(t *testing.T) string {
		r, _ := vmStartWorld(t, "stopped")
		_, text, _ := callNamed(t, r, "vm_start", map[string]any{"name": "web"})
		return text
	},
	// vm_stop reads the VM before the question (D99): a running VM.
	"vm_stop": func(t *testing.T) string {
		r, _ := vmStartWorld(t, "running")
		_, text, _ := callNamed(t, r, "vm_stop", map[string]any{"name": "web"})
		return text
	},
	// vm_reboot reads the VM before the question (D99): a running VM.
	"vm_reboot": func(t *testing.T) string {
		r, _ := vmStartWorld(t, "running")
		_, text, _ := callNamed(t, r, "vm_reboot", map[string]any{"name": "web"})
		return text
	},
	// vm_resize reads the VM and the flavors before the question: a
	// running VM and a flavor it is not on.
	"vm_resize": func(t *testing.T) string {
		r, _, _ := vmResizeWorld(t, "running")
		_, text, _ := callNamed(t, r, "vm_resize", map[string]any{"name": "web", "flavor": "low-2-4"})
		return text
	},
	// destroy with no deployment answers status none with no question, as
	// the CLI (W5): its preview needs a deployment in the state.
	"destroy": func(t *testing.T) string {
		r, _ := targetRegistry(t, &targetCloud{})
		_, text, _ := callNamed(t, r, "destroy", map[string]any{})
		return text
	},
	// sg_rule_create reads the group, its rules and its interfaces before
	// the question.
	"sg_rule_create": func(t *testing.T) string {
		r, _ := sgRegistryOver(t, newSGMakeWorld())
		_, text, _ := callNamed(t, r, "sg_rule_create", map[string]any{"security_group": sgZoneGroup, "direction": "ingress", "protocol": "tcp", "ports": "8080", "cidr": "10.0.0.0/8"})
		return text
	},
	// sg_rule_delete reads the group and its rules before the question.
	"sg_rule_delete": func(t *testing.T) string {
		r, _ := sgRuleRegistry(t, newSGWorld())
		_, text, _ := callNamed(t, r, "sg_rule_delete", map[string]any{"security_group": sgZoneGroup, "rule_id": sgRuleWeb})
		return text
	},
	// close_ports reads its group and the rules it would delete before the
	// question (D37): the zone's group with the rule of port 80.
	"close_ports": func(t *testing.T) string {
		r, _ := faultToolsRegistry(t, &faultCloud{rules: []provision.SGRule{
			{ID: faultID(0x72), Direction: "ingress", IPProtocol: "tcp", PortRange: "80:80", RemoteIPPrefix: "0.0.0.0/0"},
		}})
		_, text, _ := callNamed(t, r, "close_ports", map[string]any{"security_group": "SSH-access_ru.AZ-1", "ports": []any{float64(80)}})
		return text
	},
	// The preview of deploy_apply is its saved plan (B12-8): a plan_id
	// with no plan file is refused before the gate.
	"deploy_apply": func(t *testing.T) string {
		r, dir := faultToolsRegistry(t, &faultCloud{})
		plan := withOwnerSSHKey(faultPlan())
		if err := deployplan.Save(dir, plan); err != nil {
			t.Fatal(err)
		}
		_, text, _ := callNamed(t, r, "deploy_apply", map[string]any{"plan_id": plan.PlanID})
		return text
	},
	"k8s_add_addon": func(t *testing.T) string {
		f := &fakeMK8s{pools: `{"nodePools":[{"clusterId":"` + addonCluster + `","scalePolicy":{"fixedScale":{"count":2}}}]}`}
		_, text, _ := callNamed(t, addonRegistry(t, f), "k8s_add_addon", map[string]any{"cluster_id": addonCluster, "name": "cert-manager"})
		return text
	},
	"kafka_create": func(t *testing.T) string {
		_, text, _ := callNamed(t, dbaasRegistry(t, &fakeDbaas{}, ""), "kafka_create", map[string]any{"name": "c1", "cpu": 2, "ram": 4})
		return text
	},
	"redis_create": func(t *testing.T) string {
		_, text, _ := callNamed(t, dbaasRegistry(t, &fakeDbaas{}, ""), "redis_create", map[string]any{"name": "c1", "cpu": 2, "ram": 4})
		return text
	},
	"pg_create": func(t *testing.T) string {
		f := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Host != "postgresql.api.cloud.ru" {
				return false
			}
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/v1/clusters":
				_, _ = io.WriteString(w, `{"clusters":[]}`)
			case r.Method == http.MethodGet && r.URL.Path == "/v1/versions":
				_, _ = io.WriteString(w, `{"versions":[{"id":"v17","name":"17"}]}`)
			case r.Method == http.MethodGet && r.URL.Path == "/v1/specifications":
				_, _ = io.WriteString(w, `{"specifications":[{"id":"`+pgFakeStd+`","display_name":"std","cpu":2,"memory":4,"deployment_mode":"STANDARD","min_storage_gb":20,"max_hosts":2}]}`)
			default:
				http.Error(w, `{"message":"no such path"}`, 404)
			}
			return true
		}}
		_, text, _ := callNamed(t, apiFakeRegistry(t, f), "pg_create", map[string]any{"name": "web", "specification_id": pgFakeStd})
		return text
	},
}

// The message of a preview (status confirmation_required) describes the
// action; it does not tell the caller to call again with confirmed=true. The
// instruction is the transport's: MCP adds "approval", the CLI says --yes
// (docs/internal/cli-mcp-parity/spec.md, REQ-5; analysis.md PAR-15). Every
// tool that asks for consent (Mutating, and the two that reveal a secret) is
// driven to its preview, in English and in Russian; a tool not driven there
// fails the test, so a new gated tool needs its case here.
func TestContract_PreviewMessageHasNoConfirmedHint(t *testing.T) {
	prev := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prev) })

	rt := &contractRT{kind: "200"}
	reg := contractReg(t, rt)
	stackHome(t)
	planned := planJob(t, `{"name":"s","vpc":{"name":"v"}}`)
	built := planJob(t, `{"name":"b","vpc":{"name":"v"}}`)
	built.Steps[0].ResourceID = contractID
	if err := built.Save(); err != nil {
		t.Fatal(err)
	}

	var gated []Tool
	for _, tl := range reg.Tools() {
		if tl.Mutating || IsSensitive(tl) {
			gated = append(gated, tl)
		}
	}
	checkMessage := func(t *testing.T, lang, name, text string, m map[string]any) string {
		t.Helper()
		msg, _ := m["message"].(string)
		if msg == "" {
			t.Errorf("%s %s: a preview without a message: %.200s", lang, name, text)
		}
		if strings.Contains(strings.ToLower(msg), "confirmed") {
			t.Errorf("%s %s: the preview message tells to call again with confirmed: %q", lang, name, msg)
		}
		return msg
	}
	reached := map[string]map[string]int{i18n.EN: {}, i18n.RU: {}}
	check := func(lang, name, text string) {
		t.Helper()
		var m map[string]any
		if json.Unmarshal([]byte(text), &m) != nil || m["status"] != "confirmation_required" {
			return
		}
		reached[lang][name]++
		checkMessage(t, lang, name, text, m)
	}
	last := map[string]string{}
	for _, lang := range []string{i18n.EN, i18n.RU} {
		i18n.SetLang(lang)
		for _, tl := range gated {
			if gatedPreviewFixtures[tl.Name] != nil {
				continue
			}
			args := contractArgs(tl)
			if fix := gatedPreviewArgs[tl.Name]; fix != nil {
				fix(args)
			}
			rt.body = ""
			switch tl.Name {
			case "dns_record_create":
				rt.body = `{"zones":[{"id":"` + contractID + `","domain":"example.test."}],"records":[]}`
			case "snat_delete", "lb_create":
				rt.body = gatedPreviewBody
			case "stack_apply":
				// Its preview refuses a job that is not there (D35).
				args["job_id"] = planned.ID
			case "stack_destroy":
				// Both previews: a stack that holds a resource, and one
				// that has created nothing.
				args["job_id"] = built.ID
				text, _, _ := contractCall(tl, args, time.Second)
				check(lang, tl.Name, text)
				args["job_id"] = planned.ID
			}
			text, _, pan := contractCall(tl, args, time.Second)
			if pan != "" {
				t.Errorf("%s %s: panic", lang, tl.Name)
			}
			check(lang, tl.Name, text)
			last[lang+" "+tl.Name] = text
		}
		rt.body = ""
	}
	// The fixtures take httpretry.DefaultBase: after the sweep.
	for _, lang := range []string{i18n.EN, i18n.RU} {
		i18n.SetLang(lang)
		for name, run := range gatedPreviewFixtures {
			text := run(t)
			check(lang, name, text)
			last[lang+" "+name] = text
		}
		// destroy(vm_id) builds its own message. The deployment preview
		// above must not count as reaching this consent prompt (or vice versa).
		for _, tc := range []struct {
			name     string
			cloud    *openLeftCloud
			wantLeft string
		}{
			{"open", &openLeftCloud{rules: []*provision.SGRule{
				{ID: "r-ssh", Direction: "ingress", IPProtocol: "tcp", PortRange: "22:22", RemoteIPPrefix: "0.0.0.0/0", State: "created"},
			}}, "groups"},
			{"none", &openLeftCloud{}, ""},
			{"unread", &openLeftCloud{rulesErr: clerrors.New(clerrors.CodeAPIUnreachable, "unreachable", "")}, "unread"},
		} {
			t.Run(lang+"/destroy(vm_id)/"+tc.name, func(t *testing.T) {
				r, _ := targetRegistry(t, tc.cloud)
				m, text, _ := callNamed(t, r, "destroy", map[string]any{"vm_id": openLeftVM})
				if tc.cloud.deletes != 0 {
					t.Errorf("preview sent %d deletes, want 0", tc.cloud.deletes)
				}
				target, _ := m["target"].(map[string]any)
				if m["status"] != "confirmation_required" || target["id"] != openLeftVM {
					t.Fatalf("want confirmation_required for %s: %s", openLeftVM, text)
				}
				msg := checkMessage(t, lang, "destroy(vm_id)", text, m)
				ask := strings.Index(msg, i18n.T("Get the user's approval", "Получите согласие"))
				warn := strings.Index(msg, "open_to_internet_left")
				left, _ := m["open_to_internet_left"].(map[string]any)
				if ask < 0 {
					t.Errorf("missing approval prompt: %q", msg)
				}
				if tc.wantLeft == "" {
					if m["open_to_internet_left"] != nil || warn >= 0 {
						t.Errorf("unexpected open_to_internet_left: %s", text)
					}
				} else if left[tc.wantLeft] == nil || warn < 0 || warn >= ask {
					t.Errorf("want open_to_internet_left.%s and warning before approval: %s", tc.wantLeft, text)
				}
			})
		}
	}
	for _, lang := range []string{i18n.EN, i18n.RU} {
		for _, tl := range gated {
			if reached[lang][tl.Name] == 0 {
				t.Errorf("%s %s: not driven to its preview (give it a case: gatedPreviewArgs or gatedPreviewFixtures): %.300s",
					lang, tl.Name, last[lang+" "+tl.Name])
			}
		}
		t.Logf("%s: %d of %d gated tools reached their preview", lang, len(reached[lang]), len(gated))
	}
	if len(gated) < 60 {
		t.Fatalf("gated tools: %d", len(gated))
	}
}
