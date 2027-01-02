// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

// optionalArgs are the values the second argument set of a mutating tool
// gives its optional arguments where the one optionalValue makes up would
// not reach the write in the world (a value of the world's catalogue, an
// address, a port a service allows): "tool" → argument → value.
var optionalArgs = map[string]map[string]any{
	"ca_deploy":        {"port": float64(8080)},
	"close_ports":      {"cidr": "0.0.0.0/0", "protocol": "tcp"},
	"open_ports":       {"cidr": "10.0.0.0/8"},
	"deploy":           {"flavor": "lowcost10-4-8", "image_id": pvImage, "region": pvZone, "project_id": pvProject, "compose_file": "docker-compose.yml", "cidr": "10.0.0.0/8"},
	"provision":        {"flavor": "lowcost10-4-8", "image_id": pvImage, "region": pvZone, "project_id": pvProject, "subnet_id": optionalSubnet, "cidr": "10.0.0.0/8"},
	"disk_create":      {"attach_to": parityVM, "zone": pvZone},
	"subnet_create":    {"availability_zone_id": pvZone},
	"image_create":     {"zone": pvZone},
	"k8s_add_addon":    {"resolve_mode": "OVERWRITE", "version": "1.1.0"},
	"k8s_add_nodepool": {"disk_gb": float64(20), "nodes_subnet_id": optionalSubnet},
	"k8s_create":       {"subnet_id": optionalSubnet, "master_count": float64(3), "version": "v1.31.4"},
	"k8s_helm":         {"repo_url": "https://charts.example.invalid"},
	"kafka_create":     {"version_id": parityDbaasVer, "specification_id": parityDbaasSpec, "subnet_id": optionalSubnet},
	"redis_create":     {"type": "MASTER_REPLICA", "replicas": float64(2), "version_id": parityDbaasVer, "specification_id": parityDbaasSpec, "subnet_id": optionalSubnet},
	"pg_create":        {"storage_gb": float64(30), "version": "17", "subnet_id": optionalSubnet, "backup_schedule": "0 3 * * *"},
	"lb_create":        {"subnet_id": optionalSubnet},
	"backup_restore":   {"disk_type": "SSD"},
	// The zone used by this preview belongs to the public catalogue.
	"dns_record_create": {"type": "public"},
}

// optionalSubnet is the subnet of the world's project.
const optionalSubnet = "00000000-0000-0000-0000-0000000000d1"

// optionalLeftOut are the optional arguments the second set leaves out:
// "tool argument" → why. An alternative of another argument (image or
// image_id) goes here, the other one is set.
var optionalLeftOut = map[string]string{
	"dns_record_create retry_confirmation":          "issued only after an interrupted record creation",
	"vpc_route_create retry_confirmation":           "issued only after an interrupted route creation",
	"snat_create retry_confirmation":                "issued only after an interrupted gateway creation",
	"deploy image":                                  "an alternative of image_id",
	"backup_create disk_id":                         "an alternative of vm_id: one backup is of one resource",
	"sg_rule_create remote_group":                   "an alternative of cidr",
	"sg_rule_create allow_internet_on_shared_group": "the word for a refusal (the internet on a shared group, D105), not a value the write takes: the preview says open_to_internet when it applies",
	"sg_rule_delete allow_cut_ssh":                  "the word for a refusal (the last rule that lets SSH in), not a value the write takes: the preview says cuts_ssh when it applies",
	"deploy compose_hash":                           "a check of the consent (R-38), not a value the write takes: another hash answers the preview",
	"deploy preview_token":                          "one-use preview token from confirmation_required, not a value the write takes",
	"deploy_apply vm_id":                            "the VM the step of a cut call goes on with (D102), not a value the write takes: a VM of another name is refused",
	"provision vm_id":                               "the VM the step of a cut call goes on with (D102), not a value the write takes: a VM of another name is refused",
	"provision image":                               "an alternative of image_id",
	"destroy name":                                  "an alternative of vm_id",
	"subnet_delete name":                            "an alternative of subnet_id for the preview; confirmation uses the UUID",
	"vm_start name":                                 "an alternative of vm_id",
	"vm_stop name":                                  "an alternative of vm_id",
	"vm_reboot name":                                "an alternative of vm_id",
	"vm_resize name":                                "an alternative of vm_id",
	"k8s_add_nodepool flavor":                       "an alternative of cpu and ram_gb",
	"k8s_create flavor":                             "an alternative of cpu and ram_gb",
	"release_floating_ip ip_address":                "an alternative of id",
	"s3_put content_base64":                         "an alternative of content",
	"vpc_route_create next_hop_vip_id":              "an alternative of next_hop_vm_id",
	"vpc_route_create next_hop_magic_router_id":     "an alternative of next_hop_vm_id",
}

// optionalUnnamed are the optional arguments known to reach the write
// unnamed by the preview: "tool argument" → the work item of the release
// plan that names them. The list only shrinks: an argument not here fails
// the test, and so does a line whose argument the preview names now.
var optionalUnnamed = map[string]string{}

// optionalSummarized are the optional arguments the preview names by a
// summary under their own key, not by the text sent (tools.echoedArg.summary:
// a PEM chain, a cloud-init template are too long for a line of the
// question): the summary carries the SHA-256 of what goes, or, for a
// template that may carry a secret, its size and lines alone (risk
// conclusion 299: a hash of a short secret is found by a dictionary).
var optionalSummarized = map[string]bool{
	"cert_import intermediate_certificate": true,
	"image_create user_data_template":      true,
}

// optionalValue is a value of an optional argument from its schema: the
// last of an enum that is not the default, true for a boolean that is not
// true by default, the minimum plus one for a number, an id of the world
// for a uuid, else a plain string.
func optionalValue(p map[string]any) (any, bool) {
	if e, ok := p["enum"].([]any); ok && len(e) > 0 {
		v := e[len(e)-1]
		if d, ok := p["default"]; ok && fmt.Sprint(d) == fmt.Sprint(v) && len(e) > 1 {
			v = e[0]
		}
		return v, true
	}
	switch p["type"] {
	case "boolean":
		d, _ := p["default"].(bool)
		return !d, true
	case "integer", "number":
		if m, ok := p["minimum"].(float64); ok {
			return m + 1, true
		}
		return float64(2), true
	case "string":
		switch p["format"] {
		case "uuid":
			return parityVM, true
		case "plan-id":
			return "plan-0123456789ab", true
		case "stack-job-id":
			return "stk-0123456789", true
		}
		return "evo-opt", true
	}
	return nil, false
}

// Release plan 1.6 (С1, second argument set; FB150-5 of the full audit of
// 1.5: secret_create sent kms_key_id and description its preview did not
// name, and С1 did not see it — the world passed no optional argument).
// Every mutating tool is called a second time with each of its optional
// arguments set (optionalValue, optionalArgs, minus optionalLeftOut): the
// call reaches the write, and each optional argument the write sends is
// named in the preview with the value sent — the preview alone, not the
// arguments of the call — or is a line of optionalUnnamed.
func TestPreview_NamesEveryOptionalArgument(t *testing.T) {
	w, fake := withJSONWorld(t)
	cases, _, _ := jsonCases(t)
	reg := newRegistry()
	done := map[string]bool{}
	used := map[string]bool{}
	found := map[string]string{}
	var bad []string
	for _, c := range cases {
		if !c.tool.Mutating || done[c.tool.Name] || c.state != "" {
			continue
		}
		done[c.tool.Name] = true
		full, set := fullOptionalArgs(c.tool, c.args, used)
		if c.tool.Name == "subnet_create" {
			// The first case uses zone. Exercise the other selector here.
			delete(full, "zone")
		}
		if len(set) == 0 {
			continue
		}
		tl, _ := reg.Lookup(c.tool.Name)
		needsRetryToken := slices.Contains(set, "retry_confirmation")
		if needsRetryToken {
			delete(full, "retry_confirmation")
			eng, err := toolEngine(nil)
			if err != nil {
				t.Fatal(err)
			}
			name, _ := full["name"].(string)
			project, _ := full["project_id"].(string)
			if project == "" {
				project = pvProject
			}
			if _, err := intent.Open(intent.Dir(w.dir), intent.Intent{
				Tool:      c.tool.Name,
				Name:      name,
				ProjectID: project,
				Key:       eng.Maker(),
				StartedAt: time.Now().Add(-time.Minute),
				Sent:      true,
				Ended:     true,
			}); err != nil {
				t.Fatalf("%s: seed interrupted intent: %v", c.tool.Name, err)
			}
		}
		// Approval must refer to the same plan as the preview. Set up the
		// fixture once and use only the token issued for this call.
		needsPreviewToken := slices.Contains(set, "preview_token")
		delete(full, "preview_token")
		end := func() {}
		if c.setup != nil {
			extra, done := c.setup(t, w)
			for k, v := range extra {
				full[k] = v
			}
			end = done
		}
		ctx := tools.WithConsentSession(context.Background(), tools.NewEphemeralConsentSession("test"))
		call := func(confirmed bool) (string, []string) {
			args := copyArgs(full)
			if confirmed {
				args["confirmed"] = true
			}
			fake.reset()
			newProcess()
			flagJSON, flagDryRun, flagYes = false, false, false
			text, _ := tl.Handler(ctx, args)
			return text, fake.takeWrites()
		}
		preview, before := call(false)
		if len(before) != 0 {
			t.Fatalf("%s: preview sent %d writes", c.tool.Name, len(before))
		}
		if needsPreviewToken {
			tok, _ := parseObject(preview)["preview_token"].(string)
			if tok == "" {
				t.Fatalf("%s: missing preview token", c.tool.Name)
			}
			full["preview_token"] = tok
		}
		if slices.Contains(set, "preview_id") {
			if pid, _ := parseObject(preview)["preview_id"].(string); pid != "" {
				full["preview_id"] = pid
			}
		}
		if needsRetryToken {
			interrupted, _ := parseObject(preview)["interrupted"].(map[string]any)
			tok, _ := interrupted["retry_confirmation"].(string)
			if tok == "" {
				t.Fatalf("%s: no retry token for the interrupted request: %s", c.tool.Name, preview)
			}
			full["retry_confirmation"] = tok
		}
		answer, writes := call(true)
		end()
		forgetRun(w)
		if len(writes) == 0 {
			bad = append(bad, fmt.Sprintf("%s: the call with every optional argument writes nothing — a value of optionalArgs, or a line of optionalLeftOut: %s", c.tool.Name, clipLine(answer)))
			continue
		}
		// The preview alone: an argument is not named by being given.
		named := namedValues(preview, nil)
		for _, wr := range writes {
			for _, sv := range writeSent(wr) {
				path, value := sv.path, sv.value
				last := normKey(path[strings.LastIndex(path, ".")+1:])
				for _, a := range set {
					if normKey(a) != last || fmt.Sprint(full[a]) != value || named[last][value] {
						continue
					}
					if optionalSummarized[c.tool.Name+" "+a] && summarized(named[last]) {
						continue
					}
					found[c.tool.Name+" "+a] = value
				}
			}
		}
	}
	for tool, args := range optionalArgs {
		for a := range args {
			if !used[tool+" "+a] {
				bad = append(bad, tool+" "+a+": in optionalArgs, but not an optional argument of a mutating tool: remove the line")
			}
		}
	}
	for key := range optionalLeftOut {
		if !used[key] {
			bad = append(bad, key+": in optionalLeftOut, but not an optional argument of a mutating tool: remove the line")
		}
	}
	for key, value := range found {
		if optionalUnnamed[key] == "" {
			bad = append(bad, fmt.Sprintf("%s = %s: sent, not in the preview — name it there, or, while the plan moves it, a line of optionalUnnamed with the work item", key, value))
		}
	}
	for key := range optionalUnnamed {
		if found[key] == "" {
			bad = append(bad, key+": in optionalUnnamed, but the preview names it now (or it is not sent): remove the line")
		}
	}
	if len(bad) > 0 {
		sort.Strings(bad)
		t.Fatal(strings.Join(bad, "\n"))
	}
	w.rt.takeUnknown()
}

// summarized: a value of the key is a summary — with a SHA-256, or of
// the size and the lines.
func summarized(values map[string]bool) bool {
	for v := range values {
		if strings.Contains(v, "SHA-256 ") || sizeLines.MatchString(v) {
			return true
		}
	}
	return false
}

// sizeLines is the summary of a text by its size and lines.
var sizeLines = regexp.MustCompile(`^\d+ bytes, \d+ lines`)

// fullOptionalArgs is base with every optional argument of tl set, and the
// names of those set; used records the lines of optionalArgs and
// optionalLeftOut it took.
func fullOptionalArgs(tl tools.Tool, base map[string]any, used map[string]bool) (map[string]any, []string) {
	full := copyArgs(base)
	var set []string
	for k, raw := range schemaProps(tl) {
		key := tl.Name + " " + k
		if _, has := base[k]; has || k == "confirmed" {
			continue
		}
		if _, out := optionalLeftOut[key]; out {
			used[key] = true
			continue
		}
		// Gateways prove membership against the project in the request.
		// The world cannot serve a different project for this second case.
		if tl.Decl.Embedded && k == "project_id" {
			full[k] = pvProject
			set = append(set, k)
			continue
		}
		v, ok := optionalArgs[tl.Name][k]
		if ok {
			used[key] = true
		} else {
			p, _ := raw.(map[string]any)
			if v, ok = optionalValue(p); !ok {
				continue
			}
		}
		full[k] = v
		set = append(set, k)
	}
	sort.Strings(set)
	return full, set
}
