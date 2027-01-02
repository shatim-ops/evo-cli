// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/sgrules"
)

// The class of a value evo sends that its preview does not name (release
// plan 1.5, С1; audit blind-spots-1.5 §9): what the person agrees to
// without seeing it.
const (
	unnamedAccess = "доступ" // opens the resource to the internet or another party
	unnamedPrice  = "цена"   // what is paid for: size, count, retention
	unnamedWork   = "работа" // whether the resource works as meant
	unnamedNoise  = "шум"    // a form of what the preview already says: an id of a named thing, a name evo makes
	unnamedSecret = "секрет" // never in a preview: the test checks it is not there
)

// bodyUnnamed are the values the confirmed call sends the cloud that its
// preview does not name — "tool path" with the class and why. The list
// only shrinks: the preview of С4 («разработка», access first) names the
// value and the line goes; a line whose value the preview names now, or
// that is not sent any more, fails the test.
// Closes by 1.9, before rc.1 (owner's decision 13.11, #1590, question 19,
// (c); release plan 1.9, «Просроченные убывающие списки»): what stays is an
// exception declared with a reason «Риск · 1.9» accepted.
var bodyUnnamed = map[string]struct{ class, why string }{}

// bodySecrets is a closed list of permanent security exceptions, not a list
// of misses (D135): secret values must never appear in a preview, either in
// base64 or decoded. Every entry must be reached by a write and verified
// absent from the preview.
var bodySecrets = map[string]string{
	"secret_add_version payload": "значение секрета не может попадать в превью (D135)",
	"secret_create payload":      "значение секрета не может попадать в превью (D135)",
}

// bodyRuntimeGenerated is a closed list of permanent exceptions for values
// that do not exist yet at preview time, not a list of misses (D135):
// post-create cloud IDs only — the new VM's primary interface_id and the
// VM ID embedded in P6 SG rule labels, both issued by Cloud.ru only after
// POST /vms. Each entry is restricted by match to its exact API write and
// value form; any other unnamed field — or the same field on another write
// — fails the test, and an unreached entry fails too.
var bodyRuntimeGenerated = map[string]struct {
	why   string
	match func(write, value string) bool
}{
	"deploy interface_id": {
		why:   "UUID основного интерфейса новой ВМ выдаётся облаком только после POST /vms (D135)",
		match: isFloatingIPWrite,
	},
	"deploy description": {
		why:   "метка правила SG «evo: port <N> (vm <vmID>)» (P6) включает ID ВМ, которого нет до POST /vms (D135)",
		match: isDeploySGRuleLabel,
	},
	"deploy_apply interface_id": {
		why:   "UUID основного интерфейса новой ВМ выдаётся облаком только после POST /vms (D135)",
		match: isFloatingIPWrite,
	},
	"provision interface_id": {
		why:   "UUID основного интерфейса новой ВМ выдаётся облаком только после POST /vms (D135)",
		match: isFloatingIPWrite,
	},
}

// bodyNamedAs are the values the preview names under the argument of the
// tool they come from, not under the API's word: "tool path" → the key.
// The value must match, as for any key; a line no write reaches fails.
var bodyNamedAs = map[string]string{
	"ar_create isPublic":              "public",
	"sg_rule_create ip_protocol":      "protocol",
	"sg_rule_create remote_ip_prefix": "source",
	"vm_start state":                  "command",
	"vm_stop state":                   "command",
	"vm_reboot state":                 "command",
	"ca_deploy configuration.ingress.publiclyAccessible": "public",
	"lb_create external_address_spec.allocate":           "external",
	"dns_record_create public_zone_id":                   "zone_id",

	"ca_deploy template.containers.containerPort":          "port",
	"ca_deploy template.scaling.maxInstanceCount":          "max_instances",
	"ca_deploy template.scaling.minInstanceCount":          "min_instances",
	"disk_create disk_type_name":                           "type",
	"backup_restore resource.target_config.disk_type_name": "disk_type",
	"k8s_add_addon appVersion":                             "version",
	"k8s_add_nodepool machineConfiguration.disk.size":      "disk_gb",
	"k8s_add_nodepool updateConfiguration.strategy":        "update_strategy",
	"k8s_create networkConfiguration.privateVipSubnetId":   "subnet_id",
	"lb_create availability_zone_specs.subnet_ids":         "subnet_id",
	"subnet_create subnet_address":                         "cidr",
	"pg_create subnet_ids":                                 "subnet_id",
	"pg_create storage.pg_data_gb":                         "storage_gb",
	"pg_create backup.schedule":                            "backup_schedule",
	"pg_create backup.retention_policy_days":               "backup_retention_days",

	"open_ports remote_ip_prefix": "cidr",
	"open_ports ip_protocol":      "protocol",
	"deploy remote_ip_prefix":     "ports_source",

	"deploy availability_zone_id":                               "id",
	"deploy name":                                               "floating_ip_name",
	"deploy_apply availability_zone_id":                         "id",
	"deploy_apply name":                                         "floating_ip_name",
	"provision availability_zone_id":                            "id",
	"provision name":                                            "floating_ip_name",
	"disk_create availability_zone_id":                          "id",
	"disk_create size":                                          "size_gb",
	"disk_resize size":                                          "size_gb",
	"image_create availability_zones.availability_zone_id":      "id",
	"k8s_create controlPlaneConfiguration.zones":                "id",
	"lb_create rules.listeners.name":                            "listener_name",
	"lb_create rules.name":                                      "rule_name",
	"vpc_route_create nextHop.virtualMachine.interface.id":      "next_hop_interface_id",
	"vpc_route_create nextHop.virtualMachine.virtualMachine.id": "next_hop_vm_id",
}

// bodyUnnamedEverywhere are fields no preview names, one line for every
// tool that sends them.
var bodyUnnamedEverywhere = map[string]struct{ class, why string }{
	// The project of the profile or the key: no preview names it, though a
	// wrong project is the costliest mistake of a create.
	"projectid": {unnamedWork, "проект профиля или ключа; превью его не называет"},
}

// Release plan 1.5, С1 (audit blind-spots-1.5, §9: «the preview does not
// say what evo chose»): every value the confirmed call of a mutating tool
// sends the cloud is named in its preview with the same value — a key of
// the preview (any depth, any of snake_case or camelCase) or an argument of
// the call — or is a line of bodyUnnamed with its class. A secret is the
// other way round: its value is never in the preview. On the world of
// TestParity_JSONEqualsTool: every mutating tool with the arguments of
// parityArgs.
func TestPreview_NamesWhatTheWriteSends(t *testing.T) {
	w, fake := withJSONWorld(t)
	cases, _, _ := jsonCases(t)
	reg := newRegistry()
	seen, tools := map[string]bool{}, map[string]bool{}
	var bad []string
	byClass := map[string]int{}
	for _, c := range cases {
		if !c.tool.Mutating || tools[c.tool.Name] || c.state != "" {
			continue
		}
		tools[c.tool.Name] = true
		tl, _ := reg.Lookup(c.tool.Name)
		call := func(confirmed bool) (string, []string) {
			args := copyArgs(c.args)
			done := func() {}
			if c.setup != nil {
				extra, d := c.setup(t, w)
				for k, v := range extra {
					args[k] = v
				}
				done = d
			}
			if confirmed {
				args["confirmed"] = true
			}
			fake.reset()
			newProcess()
			flagJSON, flagDryRun, flagYes = false, false, false
			text, _ := callWithApproval(tl, context.Background(), args)
			writes := fake.takeWrites()
			done()
			forgetRun(w)
			return text, writes
		}
		preview, _ := call(false)
		_, writes := call(true)
		named := namedValues(preview, c.args)
		for _, wr := range writes {
			for _, sv := range writeSent(wr) {
				path, value := sv.path, sv.value
				key := c.tool.Name + " " + path
				// The API stores the create receipt in description. Only this
				// generated value is independent of the person's choices.
				if path == "description" && strings.HasPrefix(wr, fipCreateWrite) {
					if (c.tool.Name == "deploy" || c.tool.Name == "deploy_apply" || c.tool.Name == "provision") && fipReceiptValue.MatchString(value) {
						byClass[unnamedNoise]++
						continue
					}
					// A different FIP description must be named in the preview;
					// deploy's separate SG-rule description exception is unrelated.
					key = c.tool.Name + " floating_ip.description"
				}
				last := path[strings.LastIndex(path, ".")+1:]
				if _, ok := bodySecrets[key]; ok {
					seen[key] = true
					// The API takes it base64: the preview has neither form.
					plain, _ := base64.StdEncoding.DecodeString(value)
					if strings.Contains(preview, value) || len(plain) > 0 && strings.Contains(preview, string(plain)) {
						bad = append(bad, key+": the secret value is in the preview")
					}
					continue
				}
				if d, ok := bodyUnnamed[key]; ok && d.class == unnamedSecret {
					seen[key] = true
					// The API takes it base64: the preview has neither form.
					plain, _ := base64.StdEncoding.DecodeString(value)
					if strings.Contains(preview, value) || len(plain) > 0 && strings.Contains(preview, string(plain)) {
						bad = append(bad, key+": the secret value is in the preview")
					}
					continue
				}
				if named[normKey(last)][value] {
					continue
				}
				if as, ok := bodyNamedAs[key]; ok && named[normKey(as)][value] {
					seen[key] = true
					continue
				}
				if d, ok := bodyRuntimeGenerated[key]; ok && d.match != nil && d.match(wr, value) {
					if !seen[key] {
						byClass[unnamedNoise]++
					}
					seen[key] = true
					continue
				}
				if d, ok := bodyUnnamedEverywhere[normKey(last)]; ok {
					if !seen[key] {
						byClass[d.class]++
					}
					seen[key], seen["* "+normKey(last)] = true, true
					continue
				}
				if d, ok := bodyUnnamed[key]; ok {
					if !seen[key] {
						byClass[d.class]++
					}
					seen[key] = true
					continue
				}
				bad = append(bad, fmt.Sprintf("%s = %s: sent, not in the preview — name it there, or a line of bodyUnnamed with its class", key, value))
			}
		}
	}
	for _, tl := range reg.Tools() {
		if tl.Mutating && !tools[tl.Name] {
			bad = append(bad, tl.Name+": a mutating tool without a case in parityArgs")
		}
	}
	for key, d := range bodyUnnamed {
		switch {
		case !seen[key]:
			bad = append(bad, key+": in bodyUnnamed, but sent named or not sent: remove the line")
		case d.why == "":
			bad = append(bad, key+": a line without why")
		}
		switch d.class {
		case unnamedAccess, unnamedPrice, unnamedWork, unnamedNoise, unnamedSecret:
		default:
			bad = append(bad, fmt.Sprintf("%s: class %q", key, d.class))
		}
	}
	for key, why := range bodySecrets {
		switch {
		case !seen[key]:
			bad = append(bad, key+": in bodySecrets (D135), but not sent: remove the line")
		case why == "":
			bad = append(bad, key+": in bodySecrets (D135) without why")
		}
	}
	for key, d := range bodyRuntimeGenerated {
		switch {
		case !seen[key]:
			bad = append(bad, key+": in bodyRuntimeGenerated (D135), but sent named or not sent: remove the line")
		case d.why == "":
			bad = append(bad, key+": in bodyRuntimeGenerated (D135) without why")
		case d.match == nil:
			bad = append(bad, key+": in bodyRuntimeGenerated (D135) without match")
		}
	}
	for key := range bodyNamedAs {
		if !seen[key] {
			bad = append(bad, key+": in bodyNamedAs, but not sent or not named so: remove the line")
		}
	}
	for seg := range bodyUnnamedEverywhere {
		if !seen["* "+seg] {
			bad = append(bad, seg+": in bodyUnnamedEverywhere, but no tool sends it unnamed: remove the line")
		}
	}
	t.Logf("mutating tools: %d; values not in the preview by class: %v", len(tools), byClass)
	if len(bad) > 0 {
		sort.Strings(bad)
		t.Fatal(strings.Join(bad, "\n"))
	}
}

// sent is one value a write sends the cloud: a leaf of its JSON body
// (arrays without an index) or a parameter of its URL, under "query."
// and its name.
type sent struct{ path, value string }

// writeSent is what a write recorded by jsonFake ("METHOD url body")
// sends: every leaf of the body and every value of every URL parameter,
// a repeated one as many times as it goes (Астра, full audit 14.11,
// finding 08: the body alone did not see force=true of a DELETE, and the
// preview that did not name it passed).
func writeSent(write string) []sent {
	var out []sent
	method, rest, _ := strings.Cut(write, " ")
	target, body, _ := strings.Cut(rest, " ")
	if method == "" || target == "" {
		return nil
	}
	if u, err := url.Parse("//" + target); err == nil {
		q := u.Query()
		for _, k := range slices.Sorted(maps.Keys(q)) {
			for _, v := range q[k] {
				out = append(out, sent{"query." + k, v})
			}
		}
	}
	var v any
	if json.Unmarshal([]byte(body), &v) == nil {
		if _, ok := v.(map[string]any); ok {
			leaves(v, "", func(path, value string) { out = append(out, sent{path, value}) })
		}
	}
	return out
}

// namedValues are the values the preview and the arguments of the call
// name, by key in one form (normKey).
func namedValues(preview string, args map[string]any) map[string]map[string]bool {
	out := map[string]map[string]bool{}
	add := func(path, value string) {
		k := normKey(path[strings.LastIndex(path, ".")+1:])
		if out[k] == nil {
			out[k] = map[string]bool{}
		}
		out[k][value] = true
	}
	var v any
	if json.Unmarshal([]byte(preview), &v) == nil {
		leaves(v, "", add)
		params(v, add)
	}
	for k, a := range args {
		leaves(a, k, add)
	}
	return out
}

// params names the parameters of a preview (engine.PreviewParam, a list of
// {"key": k, "value": v}) by their keys: the value v under the key k.
func params(v any, add func(path, value string)) {
	switch x := v.(type) {
	case map[string]any:
		if k, ok := x["key"].(string); ok && len(x) == 2 {
			if val, ok := x["value"]; ok {
				leaves(val, k, add)
				return
			}
		}
		for _, e := range x {
			params(e, add)
		}
	case []any:
		for _, e := range x {
			params(e, add)
		}
	}
}

func leaves(v any, path string, f func(path, value string)) {
	switch x := v.(type) {
	case map[string]any:
		for k, e := range x {
			p := k
			if path != "" {
				p = path + "." + k
			}
			leaves(e, p, f)
		}
	case []any:
		for _, e := range x {
			leaves(e, path, f)
		}
	default:
		f(path, fmt.Sprint(x))
	}
}

// normKey is a key in one form: snake_case and camelCase alike.
func normKey(k string) string {
	return strings.ToLower(strings.NewReplacer("_", "", "-", "").Replace(k))
}

func isFloatingIPWrite(write, value string) bool {
	if value != parityNIC {
		return false
	}
	method, rest, ok := strings.Cut(write, " ")
	if !ok {
		return false
	}
	target, _, _ := strings.Cut(rest, " ")
	path, _, _ := strings.Cut(target, "?")
	switch method {
	case "POST":
		return path == "compute.api.cloud.ru/api/v1/floating-ips"
	case "PUT":
		fipID, matched := strings.CutPrefix(path, "compute.api.cloud.ru/api/v1/floating-ips/")
		return matched && fipID == parityVM && !strings.Contains(fipID, "/")
	default:
		return false
	}
}

func isDeploySGRuleLabel(write, value string) bool {
	if value != sgrules.RuleLabel("80", parityVM) {
		return false
	}
	method, rest, ok := strings.Cut(write, " ")
	if !ok || method != "POST" {
		return false
	}
	target, _, _ := strings.Cut(rest, " ")
	path, _, _ := strings.Cut(target, "?")
	mid, matched := strings.CutPrefix(path, "compute.api.cloud.ru/api/v1/security-groups/")
	if !matched {
		return false
	}
	sgID, hasSuffix := strings.CutSuffix(mid, "/rules")
	return hasSuffix && sgID != "" && !strings.Contains(sgID, "/")
}

func TestPreviewBody_D135RuntimeMatch(t *testing.T) {
	if !isFloatingIPWrite(fipCreateWrite+"project_id=p {}", parityNIC) {
		t.Fatal("D135: expected floating IP create write with fixture primary NIC to match")
	}
	if !isFloatingIPWrite("PUT compute.api.cloud.ru/api/v1/floating-ips/"+parityVM+"? {}", parityNIC) {
		t.Fatal("D135: expected floating IP attach write with fixture FIP and primary NIC to match")
	}
	if isFloatingIPWrite(fipCreateWrite+"project_id=p {}", "00000000-0000-4000-8000-000000000999") {
		t.Fatal("D135: unrelated NIC must not match floating IP interface_id exception")
	}
	if isFloatingIPWrite("PUT compute.api.cloud.ru/api/v1/floating-ips/"+parityVM+"/extra? {}", parityNIC) {
		t.Fatal("D135: PUT with extra path segment must not match floating IP interface_id exception")
	}
	if isFloatingIPWrite("PUT compute.api.cloud.ru/api/v1/floating-ips/00000000-0000-4000-8000-000000000999? {}", parityNIC) {
		t.Fatal("D135: PUT to unrelated FIP ID must not match floating IP interface_id exception")
	}
	if isFloatingIPWrite("POST compute.api.cloud.ru/api/v1.1/vms? {}", parityNIC) {
		t.Fatal("D135: VM create write must not match floating IP interface_id exception")
	}

	sgWrite := "POST compute.api.cloud.ru/api/v1/security-groups/sg-1/rules?project_id=p {}"
	if !isDeploySGRuleLabel(sgWrite, sgrules.RuleLabel("80", parityVM)) {
		t.Fatal("D135: expected P6 SG rule label for fixture VM and port 80 to match")
	}
	if isDeploySGRuleLabel(sgWrite, sgrules.RuleLabel("80", "00000000-0000-4000-8000-000000000999")) {
		t.Fatal("D135: SG rule label with unrelated VM ID must not match")
	}
	if isDeploySGRuleLabel(sgWrite, sgrules.RuleLabel("443", parityVM)) {
		t.Fatal("D135: SG rule label with unexpected port must not match")
	}
	if isDeploySGRuleLabel("POST compute.api.cloud.ru/api/v1/security-groups/sg-1/extra/rules?project_id=p {}", sgrules.RuleLabel("80", parityVM)) {
		t.Fatal("D135: SG write with extra path segment must not match")
	}
	if isDeploySGRuleLabel(sgWrite, "opened via open_ports") ||
		isDeploySGRuleLabel(fipCreateWrite+"project_id=p {}", sgrules.RuleLabel("80", parityVM)) {
		t.Fatal("D135: non-label description or non-SG write must not match")
	}
}
