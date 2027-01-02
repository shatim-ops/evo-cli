// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/gatewayworld"
)

// takenBefore is the resource of the world that was there before the call:
// its name is the one the create is given, it was made long ago, and it is
// in every list.
const takenBefore = "0f0f0000-0000-4000-8000-0000000000f0"

// takenArgs are the arguments of each create of Decl.Created that has a list
// (lostCreate looks its resource up by name there), its name the world's
// taken one ("web"), the rest as a valid call has them (parityArgs of
// internal/cli).
var takenArgs = map[string]map[string]any{
	"wf_app_create":     {"name": "web", "branch": "main", "repository_id": gatewayworld.EmbeddedArgs()["wf_app_create"]["repository_id"]},
	"repo_git_create":   {"name": "web"},
	"ar_create":         {"name": "web"},
	"ca_deploy":         {"name": "web", "image": "nginx:1.27"},
	"cert_import":       {"name": "web", "server_certificate": "LS0tLS1CRUdJTiBDRVJUSUZJQ0FURS0tLS0t", "private_key": "LS0tLS1CRUdJTiBQUklWQVRFIEtFWS0tLS0t"},
	"cert_issue_le":     {"name": "web", "dns_names": []any{"web.example.com"}},
	"disk_create":       {"name": "web", "size_gb": float64(20)},
	"backup_create":     {"name": "web", "disk_id": contractID},
	"backup_restore":    {"name": "web", "backup_id": contractID},
	"dns_record_create": {"zone_id": takenBefore, "name": "web", "record_type": "A", "value": "192.0.2.10"},
	"dns_zone_create":   {"name": "web", "domain": "web.example.com."},
	"image_create":      {"name": "web", "disk_id": contractID},
	"k8s_add_nodepool":  {"cluster_id": contractID, "name": "web", "zone": takenBefore},
	"k8s_create":        {"name": "web", "zone": contractID, "cluster_sa_id": contractID},
	"kafka_create":      {"name": "web"},
	"lb_create":         {"name": "web", "target_group_id": contractID, "port": float64(80), "vpc_id": contractID, "zone": takenBefore},
	"pg_backup_create":  {"cluster_id": contractID, "name": "web"},
	"pg_create":         {"name": "web"},
	"pg_db_create":      {"cluster_id": contractID, "name": "web", "owner": "web"},
	"pg_user_create":    {"cluster_id": contractID, "name": "web", "password": "Qwerty123456!"},
	"provision":         {"name": "web"},
	"redis_create":      {"name": "web"},
	"secret_create":     {"path": "web", "value": "v"},
	"snat_create":       {"name": "web", "availability_zone_id": contractID},
	"tg_create":         {"name": "web", "vm_id": contractID},
	"vpc_create":        {"name": "web"},
	"subnet_create":     {"name": "web", "cidr": "10.10.0.0/24", "vpc_id": takenBefore, "availability_zone_id": takenBefore},
	"vpc_route_create":  {"vpc_id": contractID, "subnet": "192.0.2.0/24", "next_hop_vm_id": contractID, "next_hop_interface_id": contractID},
}

// takenAdopts are the creates known to take the resource that was there
// before them for the one they made, when their answer is lost: the work
// item that fixes each. The list only shrinks.
var takenAdopts = map[string]string{}

// takenNotReached are the creates the world cannot bring to their write
// yet, with why: each is a case the test does not see until the world
// models it. The list only shrinks.
var takenNotReached = map[string]string{}

// lostCreate answers a create whose answer was lost by the resource with
// its name, "free before the create" (namecheck.go). A resource that was
// there before the call is not the call's: taken as made, its id goes to a
// stack step and to the person, and stack_destroy or a cleanup deletes
// what someone else made (QA R3/R8; the VM of a stack:
// TestStackVMStep_ForeignVMWithSameNameIsNotAdopted). Every create of
// Decl.Created with a list, its name taken long before and its write's answer
// lost: it refuses the taken name, or answers the error, and never names
// the resource that was there as the one it made. Release plan 1.5, «„ресурс
// был до нас“ для каждого create».
func TestCreate_NeverTakesWhatWasThereBefore(t *testing.T) {
	// The object is every list's: a zone the DNS record, the balancer and
	// the node pool are made in (zoneId: the zones of Managed Kubernetes),
	// a flavor of the node pool (cpu, ram, no GPU).
	obj := `{"id":"` + takenBefore + `","flavorId":"` + takenBefore + `","zoneId":"` + takenBefore + `","name":"web","path":"web","status":"ACTIVE","state":"active","cpu":2,"ram":4,"created_at":"2020-01-01T00:00:00Z"}`
	fields := map[string]bool{"items": true, "flavors": true, "zones": true}
	for _, c := range allCreated() {
		if c.field != "" {
			fields[c.field] = true
		}
	}
	var parts []string
	for f := range fields {
		// Compute backup rows carry a source resource reference; the DNS
		// zone row carries a domain; the DNS record's key includes its type;
		// a route is keyed by destination, which need not appear in the other
		// service rows.
		row := obj
		switch f {
		case "items":
			row = strings.Replace(obj, `"name":"web"`, `"name":"web","resource":{"resource_id":"`+takenBefore+`","resource_type":"disk"}`, 1)
		case "zones":
			row = strings.Replace(obj, `"name":"web"`, `"name":"web","domain":"example.test."`, 1)
		case "records":
			row = fmt.Sprintf(`{"id":%q,"name":"web","type":"a"}`, takenBefore)
		case "routes":
			row = fmt.Sprintf(`{"id":%q,"subnet":"192.0.2.0/24"}`, takenBefore)
		}
		parts = append(parts, fmt.Sprintf("%q:[%s]", f, row))
	}
	sort.Strings(parts)
	// The disk card identifies the requested source (contractID). The
	// same-named backup in items belongs to another disk (takenBefore).
	// The answer to the write is cut short: the create cannot read what it
	// made, and lostCreate looks it up by name.
	rt := &contractRT{kind: "200", embeddedTaken: takenBefore,
		body:      "{" + strings.Join(parts, ",") + `,"total":1,"id":"` + contractID + `","name":"web","status":"ACTIVE","done":true}`,
		writeBody: `{"truncated`}
	reg := contractReg(t, rt)
	names := []string{}
	for n, c := range allCreated() {
		if c.list != "" {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	for _, n := range names {
		tl, ok := reg.Lookup(n)
		if !ok {
			t.Errorf("Decl.Created names %s, which is no tool", n)
			continue
		}
		a, ok := takenArgs[n]
		if !ok {
			t.Errorf("%s: a create with a list and no line in takenArgs", n)
			continue
		}
		args := copyArgsMap(a)
		args["confirmed"] = true
		if tl.Decl.BindsPreview() {
			tl.Handler = withTestApproval(tl.Handler)
		}
		text, isErr, pan := contractCall(tl, args, contractCallLimit)
		writes := contractWrites(rt.take())
		if pan != "" {
			t.Errorf("%s: panicked", n)
			continue
		}
		var m map[string]any
		_ = json.Unmarshal([]byte(text), &m)
		msg, _ := m["error"].(string)
		reached := writes > 0 || strings.Contains(msg, "already exists")
		takes := !isErr && strings.Contains(text, takenBefore)
		switch {
		case takes && takenAdopts[n] == "":
			t.Errorf("%s: its answer lost, it takes the resource that was there before for the one it made: %s", n, clip(text))
		case !takes && takenAdopts[n] != "":
			t.Errorf("takenAdopts names %s, which no longer takes what was there before: remove the line", n)
		}
		switch {
		case !reached && takenNotReached[n] == "":
			t.Errorf("%s: the world did not bring it to its write (%s): fix takenArgs, or say why in takenNotReached", n, clip(msg))
		case reached && takenNotReached[n] != "":
			t.Errorf("takenNotReached names %s, which the world brings to its write now: remove the line", n)
		}
	}
	for n := range takenArgs {
		if c, ok := createdOf(n); !ok || c.list == "" {
			t.Errorf("takenArgs names %s, which is no create of Decl.Created with a list", n)
		}
	}
}

// TestBackupCreate_SameSourceCreatedPreventsDuplicateWrite proves that an
// existing backup in state "created" for the same disk blocks a duplicate POST
// with status=already_exists and the existing backup's ID, while a same-named
// backup of a different disk does not.
func TestBackupCreate_SameSourceCreatedPreventsDuplicateWrite(t *testing.T) {
	foreignBackup := `{"id":"0f0f0000-0000-4000-8000-0000000000f1","name":"web","state":"created","created_at":"2020-01-01T00:00:00Z","resource":{"resource_id":"` + takenBefore + `","resource_type":"disk"}}`
	sameDiskBackup := `{"id":"` + takenBefore + `","name":"web","state":"created","created_at":"2020-01-01T00:00:00Z","resource":{"resource_id":"` + contractID + `","resource_type":"disk"}}`
	rt := &contractRT{
		kind:      "200",
		body:      `{"items":[` + foreignBackup + `,` + sameDiskBackup + `],"total":2,"id":"` + contractID + `","name":"data","size":10,"availability_zone":{"name":"ru.AZ-1"}}`,
		writeBody: `{"truncated`,
	}
	reg := contractReg(t, rt)
	tl, ok := reg.Lookup("backup_create")
	if !ok {
		t.Fatal("backup_create not registered")
	}
	text, isErr, pan := contractCall(tl, map[string]any{"name": "web", "disk_id": contractID, "confirmed": true}, contractCallLimit)
	writes := contractWrites(rt.take())
	if pan != "" {
		t.Fatalf("backup_create panicked: %s", pan)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(text), &m); err != nil {
		t.Fatalf("decode answer: %v (%s)", err, text)
	}
	if isErr || m["status"] != "already_exists" || m["backup_id"] != takenBefore || writes != 0 {
		t.Fatalf("same-source created backup must return already_exists with existing ID and 0 POSTs: isErr=%v status=%v backup_id=%v writes=%d (%s)", isErr, m["status"], m["backup_id"], writes, text)
	}
}
