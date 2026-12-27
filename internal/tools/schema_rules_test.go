// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"errors"
	"os"
	"regexp"
	"strings"
	"testing"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/journal"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

// schemaRule is a static rule of an argument the schema declares (D36):
// a bound of a number or the format of a string.
type schemaRule struct {
	min, max any // nil for none
	format   string
}

// schemaRules are the rules that handlers checked themselves before D36
// (minIntArg, portArg, uuidArg, checkedDelete, ranges inline): each is
// in the schema now, and CheckArgs checks it before the handler for MCP
// and the CLI alike.
var schemaRules = map[string]schemaRule{
	"deploy.disk_size":                {min: 0},
	"disk_create.size_gb":             {min: 1, max: provision.MaxDiskGB},
	"provision.disk_size":             {min: 0},
	"billing_finops.days":             {min: 1, max: maxFinopsDays},
	"image_create.min_cpu":            {min: 0},
	"image_create.min_ram":            {min: 0},
	"image_create.min_disk":           {min: 0},
	"k8s_add_nodepool.count":          {min: 1},
	"k8s_add_nodepool.cpu":            {min: 1},
	"k8s_add_nodepool.ram_gb":         {min: 1},
	"k8s_add_nodepool.disk_gb":        {min: 10},
	"pg_create.cpu":                   {min: 1},
	"pg_create.ram":                   {min: 1},
	"pg_create.storage_gb":            {min: 1},
	"pg_create.instances":             {min: 1},
	"pg_create.backup_retention_days": {min: 1, max: 30},
	"lb_create.port":                  {min: 1, max: 65535},
	"lb_create.target_port":           {min: 1, max: 65535},
	"lb_create.hc_port":               {min: 1, max: 65535},
	"kafka_get.cluster_id":            {format: "uuid"},
	"pg_get.id":                       {format: "uuid"},
	"pg_get.cluster_id":               {format: "uuid"},
	"redis_get.cluster_id":            {format: "uuid"},
	"vpc_get.id":                      {format: "uuid"},
	"vpc_routes.vpc_id":               {format: "uuid"},
	"destroy.vm_id":                   {format: "uuid"},
	"disk_delete.disk_id":             {format: "uuid"},
	"image_delete.image_id":           {format: "uuid"},
	"release_floating_ip.id":          {format: "uuid"},
	"snat_delete.id":                  {format: "uuid"},
	// G13-21, G13-22 (Grok, wave 2): what the specification of the
	// service states (the registry's id is a UUID by its description).
	"ar_delete.id": {format: "uuid"},
	// The other deletes of G13-21 (owner's decision 24.10, D36: the live
	// data of L-15 and of G13-21 — their get refuses another form with a
	// 400, their lists give UUIDs).
	"cert_delete.id":              {format: "uuid"},
	"dns_record_delete.record_id": {format: "uuid"},
	"dns_zone_delete.id":          {format: "uuid"},
	"k8s_delete.cluster_id":       {format: "uuid"},
	"kafka_delete.cluster_id":     {format: "uuid"},
	"lb_delete.id":                {format: "uuid"},
	"pg_delete.id":                {format: "uuid"},
	"pg_delete.cluster_id":        {format: "uuid"},
	"pg_db_delete.cluster_id":     {format: "uuid"},
	"pg_user_delete.cluster_id":   {format: "uuid"},
	"redis_delete.cluster_id":     {format: "uuid"},
	"tg_delete.id":                {format: "uuid"},
	"vpc_delete.id":               {format: "uuid"},
	"vpc_route_delete.route_id":   {format: "uuid"},
	"vpc_route_delete.vpc_id":     {format: "uuid"},
	// G13-3: a value no API takes made a preview, then failed after consent.
	"kafka_create.cpu":         {min: 1},
	"kafka_create.ram":         {min: 1},
	"kafka_create.brokers":     {min: 1},
	"kafka_create.storage_gib": {min: 1},
	"redis_create.cpu":         {min: 1},
	"redis_create.ram":         {min: 1},
	"redis_create.shards":      {min: 1, max: 8},
	"redis_create.replicas":    {min: 0},
	"redis_create.storage_gb":  {min: 1},
	"dns_record_create.ttl":    {min: 0},
	"open_ports.cidr":          {format: "cidr"},
	"vpc_route_create.subnet":  {format: "cidr"},
}

// The rules a handler checked itself are in the schema (D36).
func TestArgs_SchemaRulesDeclared(t *testing.T) {
	r := New(nil)
	for key, want := range schemaRules {
		tool, arg, _ := strings.Cut(key, ".")
		tl, ok := r.Lookup(tool)
		if !ok {
			t.Errorf("%s: no tool %s", key, tool)
			continue
		}
		props, _ := tl.InputSchema["properties"].(map[string]any)
		p, _ := props[arg].(map[string]any)
		if p == nil {
			t.Errorf("%s: %s takes no %s", key, tool, arg)
			continue
		}
		if want.min != nil && p["minimum"] != want.min || want.max != nil && p["maximum"] != want.max {
			t.Errorf("%s: minimum %v maximum %v, want %v %v", key, p["minimum"], p["maximum"], want.min, want.max)
		}
		if p["format"] != nil || want.format != "" {
			if f, _ := p["format"].(string); f != want.format {
				t.Errorf("%s: format %q, want %q", key, f, want.format)
			}
		}
	}
}

// CheckArgs refuses a value out of the schema's bounds or of another
// format than the schema's, as USAGE naming the argument, before any
// handler; a value at the bound passes (D36). Every rule of every tool,
// not only those above.
func TestArgs_SchemaConstraintsEnforced(t *testing.T) {
	good := map[string]any{
		"uuid":         "00000000-0000-4000-8000-000000000001",
		"cidr":         "10.0.0.0/16",
		"plan-id":      "plan-0123456789ab",
		"stack-job-id": "stk-0123456789",
	}
	bad := map[string][]any{
		"uuid":         {"", "bad", "vm-1", "   ", "00000000-0000-4000-8000-00000000000g"},
		"cidr":         {"bad", "   ", "10.0.0.0", "10.0.0.0/33"},
		"plan-id":      {"", "bad", "   ", "plan-1", "../x", "plan-0123456789ag"},
		"stack-job-id": {"", "bad", "   ", "stk-1", "../../etc/passwd", "stk-012345678g"},
	}
	refused := func(t *testing.T, tl Tool, arg string, v any) {
		t.Helper()
		err := CheckArgs(tl, map[string]any{arg: v})
		var ce *clierrors.CLIError
		if !errors.As(err, &ce) || ce.Code != clierrors.CodeUsage || !strings.Contains(ce.Message, arg) {
			t.Errorf("%s %s=%v: %v, want USAGE naming %s", tl.Name, arg, v, err, arg)
		}
	}
	passed := func(t *testing.T, tl Tool, arg string, v any) {
		t.Helper()
		if err := CheckArgs(tl, map[string]any{arg: v}); err != nil {
			t.Errorf("%s %s=%v at the bound: %v", tl.Name, arg, v, err)
		}
	}
	rules := 0
	for _, tl := range New(nil).Tools() {
		props, _ := tl.InputSchema["properties"].(map[string]any)
		for arg, pv := range props {
			p, _ := pv.(map[string]any)
			if n, ok := p["minimum"].(int); ok {
				rules++
				refused(t, tl, arg, float64(n-1))
				passed(t, tl, arg, float64(n))
			}
			if n, ok := p["maximum"].(int); ok {
				rules++
				refused(t, tl, arg, float64(n+1))
				passed(t, tl, arg, float64(n))
			}
			if f, ok := p["format"].(string); ok && good[f] != nil {
				rules++
				for _, v := range bad[f] {
					refused(t, tl, arg, v)
				}
				passed(t, tl, arg, good[f])
			}
		}
	}
	if rules < len(schemaRules) {
		t.Errorf("%d rules in the schemas, fewer than the %d declared", rules, len(schemaRules))
	}
}

// idWithoutFormat are the string arguments named id or *_id that declare
// no format in the schema, each with its reason. The list only shrinks: a
// new id argument with no format fails the test, and so does a line whose
// argument declares one now or is gone (CLAUDE.md §6, axis 1: what can be
// known without a write is checked before the question).
// Closes by 1.10: moved from 1.8 by the owner's decision of 13.11 (#1590,
// question 19; release plan 1.9, «Просроченные убывающие списки»).
var idWithoutFormat = map[string]string{}

// idAcceptsName reports whether (tool, arg) is declared to accept a
// resource name in addition to a UUID: a name-resolved reference
// (Decl.RefArgs), a reference filter of a list (listSpecs filterRef), or a
// shipped VM reference that keeps taking a name in its id argument
// (shippedVMRefCalls). Such arguments must not declare format:uuid, which
// would refuse names before resolution.
func idAcceptsName(t Tool, arg string) bool {
	if t.Decl.takesName(arg) {
		return true
	}
	for _, f := range listSpecs[t.Name].filters {
		if f.arg == arg && f.kind == filterRef {
			return true
		}
	}
	if call, ok := shippedVMRefCalls[t.Name]; ok {
		if v, _ := call("name-probe")[arg].(string); v == "name-probe" {
			return true
		}
	}
	return false
}

// An id the description calls a UUID is a UUID in the schema too, so
// CheckArgs refuses another form before the call (D36): every string
// argument named id or *_id declares a format, outside name-taking
// references declared by idAcceptsName and idWithoutFormat.
func TestArgs_IDsDeclareTheirFormat(t *testing.T) {
	seen := map[string]bool{}
	for _, bound := range []bool{false, true} {
		mode := "unrestricted"
		r := New(nil)
		if bound {
			mode = "project-bound"
			r.SetProjectBound()
		}
		for _, tl := range r.Tools() {
			props, _ := tl.InputSchema["properties"].(map[string]any)
			for arg, pv := range props {
				p, _ := pv.(map[string]any)
				if typ, _ := p["type"].(string); typ != "string" || (arg != "id" && !strings.HasSuffix(arg, "_id")) {
					continue
				}
				key := tl.Name + "." + arg
				if idAcceptsName(tl, arg) {
					if p["format"] == "uuid" {
						t.Errorf("%s (%s): declared to accept a name, must not set format:uuid", key, mode)
					}
					continue
				}
				if p["format"] != nil {
					continue
				}
				seen[key] = true
				if idWithoutFormat[key] == "" {
					t.Errorf("%s (%s): an id with no format in the schema — uuidProp, so CheckArgs refuses another form before the call", key, mode)
				}
			}
		}
	}
	for key := range idWithoutFormat {
		if !seen[key] {
			t.Errorf("idWithoutFormat names %s, which declares a format now or is gone: remove the line", key)
		}
	}
}

// D132: every ID format (uuid, plan-id, stack-job-id) distinguishes an
// omitted optional argument from an explicitly passed empty string,
// whitespace-only string, or malformed value, and accepts valid IDs.
func TestD132_IDFormatsEmptyBlankInvalidValidAndOmitted(t *testing.T) {
	r := New(nil)
	cases := []struct {
		format   string
		tool     string
		arg      string
		base     map[string]any
		valid    string
		invalid  string
		optional bool
	}{
		{
			format:   "uuid",
			tool:     "secret_create",
			arg:      "kms_key_id",
			base:     map[string]any{"path": "app/db", "value": "example-val"},
			valid:    "00000000-0000-4000-8000-000000000001",
			invalid:  "not-a-uuid",
			optional: true,
		},
		{
			format:   "plan-id",
			tool:     "deploy_plan",
			arg:      "base_plan_id",
			base:     map[string]any{},
			valid:    "plan-0123456789ab",
			invalid:  "plan-bad",
			optional: true,
		},
		{
			format:   "stack-job-id",
			tool:     "stack_status",
			arg:      "job_id",
			base:     map[string]any{},
			valid:    "stk-0123456789",
			invalid:  "stk-bad",
			optional: false,
		},
	}
	cloneWith := func(base map[string]any, key string, val any, set bool) map[string]any {
		out := make(map[string]any, len(base)+1)
		for k, v := range base {
			out[k] = v
		}
		if set {
			out[key] = val
		}
		return out
	}
	for _, tc := range cases {
		tl, ok := r.Lookup(tc.tool)
		if !ok {
			t.Fatalf("D132: tool %s not found", tc.tool)
		}
		for _, badVal := range []string{"", "   ", tc.invalid} {
			err := CheckArgs(tl, cloneWith(tc.base, tc.arg, badVal, true))
			var ce *clierrors.CLIError
			if !errors.As(err, &ce) || ce.Code != clierrors.CodeUsage || !strings.Contains(ce.Message, tc.arg) {
				t.Errorf("D132 %s %s.%s=%q: got %v, want USAGE naming %s", tc.format, tc.tool, tc.arg, badVal, err, tc.arg)
			}
		}
		if err := CheckArgs(tl, cloneWith(tc.base, tc.arg, tc.valid, true)); err != nil {
			t.Errorf("D132 %s %s.%s=%q: unexpected error for valid ID: %v", tc.format, tc.tool, tc.arg, tc.valid, err)
		}
		if tc.optional {
			if err := CheckArgs(tl, cloneWith(tc.base, tc.arg, nil, false)); err != nil {
				t.Errorf("D132 %s %s omitted optional %s: unexpected error: %v", tc.format, tc.tool, tc.arg, err)
			}
		}
	}
}

// D132: explicitly passed empty optional IDs (kms_key_id="", version_id="",
// base_plan_id="") are refused USAGE before any HTTP request, both with
// confirmed=false and confirmed=true, and never leak secret values into the
// response or journal.
func TestD132_EmptyOptionalIDRefusedWithoutHTTP(t *testing.T) {
	const secretCanary = "d132-secret-canary-49182736"
	cases := []struct {
		tool string
		args map[string]any
		arg  string
	}{
		{"secret_create", map[string]any{"path": "app/db", "value": secretCanary, "kms_key_id": ""}, "kms_key_id"},
		{"secret_create", map[string]any{"path": "app/db", "value": secretCanary, "kms_key_id": "", "confirmed": true}, "kms_key_id"},
		{"kafka_create", map[string]any{"name": "k1", "version_id": ""}, "version_id"},
		{"kafka_create", map[string]any{"name": "k1", "version_id": "", "confirmed": true}, "version_id"},
		{"redis_create", map[string]any{"name": "r1", "version_id": ""}, "version_id"},
		{"redis_create", map[string]any{"name": "r1", "version_id": "", "confirmed": true}, "version_id"},
		{"deploy_plan", map[string]any{"base_plan_id": ""}, "base_plan_id"},
		{"deploy_plan", map[string]any{"base_plan_id": "", "confirmed": true}, "base_plan_id"},
	}
	for _, tc := range cases {
		t.Run(tc.tool+"/"+tc.arg, func(t *testing.T) {
			journalOn(t)
			f := &apiFake{}
			r := apiFakeRegistry(t, f)
			m, text, isErr := callNamed(t, r, tc.tool, tc.args)
			errMsg, _ := m["error"].(string)
			if !isErr || m["reason"] != clierrors.CodeUsage || m["argument"] != tc.arg || !strings.Contains(errMsg, tc.arg) {
				t.Errorf("D132 %s %v: isErr=%v reason=%v argument=%v error=%q (%s)", tc.tool, tc.args, isErr, m["reason"], m["argument"], errMsg, text)
			}
			if n := f.count(); n != 0 {
				t.Errorf("D132 %s %v: made %d HTTP calls, want 0", tc.tool, tc.args, n)
			}
			if strings.Contains(text, secretCanary) {
				t.Errorf("D132 %s: secret value leaked into response: %s", tc.tool, text)
			}
			if data, err := os.ReadFile(journal.Path()); err == nil && strings.Contains(string(data), secretCanary) {
				t.Errorf("D132 %s: secret value leaked into journal: %s", tc.tool, string(data))
			}
		})
	}
}

// A whitespace-only identifier is refused USAGE by CheckArgs before the
// handler runs, with zero HTTP calls (D132 / D133).
func TestArgs_BlankIDRefusedWithoutHTTP(t *testing.T) {
	cases := []struct {
		tool    string
		args    map[string]any
		arg     string
		wantErr string
	}{
		{"dns_zone_delete", map[string]any{"id": "   "}, "id", "empty value of id"},
		{"dns_zone_delete", map[string]any{"id": "   ", "confirmed": true}, "id", "empty value of id"},
		{"dns_zone_get", map[string]any{"id": "   "}, "id", "id is empty"},
		{"kafka_get", map[string]any{"cluster_id": "   "}, "cluster_id", "cluster_id is empty"},
		{"redis_get", map[string]any{"cluster_id": "   "}, "cluster_id", "cluster_id is empty"},
		{"vpc_get", map[string]any{"id": "   "}, "id", "id is empty"},
		{"k8s_get", map[string]any{"cluster_id": "   "}, "cluster_id", "cluster_id is empty"},
	}
	for _, tc := range cases {
		f := &apiFake{}
		r := apiFakeRegistry(t, f)
		m, text, isErr := callNamed(t, r, tc.tool, tc.args)
		errMsg, _ := m["error"].(string)
		if !isErr || m["reason"] != clierrors.CodeUsage || m["argument"] != tc.arg || !strings.Contains(errMsg, tc.wantErr) {
			t.Errorf("D132 %s %v: isErr=%v reason=%v argument=%v error=%q want %q (%s)", tc.tool, tc.args, isErr, m["reason"], m["argument"], errMsg, tc.wantErr, text)
		}
		if n := f.count(); n != 0 {
			t.Errorf("D132 %s %v: made %d HTTP calls, want 0", tc.tool, tc.args, n)
		}
	}
}

// Mutually exclusive arguments (including a blank ID paired with an alternative
// argument) and disagreeing alias pairs must be refused USAGE before reference
// resolution, project-ownership probes (--allow-project), or handler execution,
// with zero HTTP calls in both unrestricted and bound modes.
func TestOneOf_ConflictingAndBlankIDRefusedWithoutHTTP(t *testing.T) {
	const (
		id1 = "00000000-0000-4000-8000-000000000001"
		id2 = "00000000-0000-4000-8000-000000000002"
	)
	cases := []struct {
		name    string
		tool    string
		args    map[string]any
		wantErr string
	}{
		{
			name:    "provision image + blank image_id + subnet name",
			tool:    "provision",
			args:    map[string]any{"name": "web", "image": "ubuntu", "image_id": " ", "subnet_id": "prod-subnet"},
			wantErr: "not both",
		},
		{
			name:    "vpc_route_create two next hops",
			tool:    "vpc_route_create",
			args:    map[string]any{"vpc_id": id1, "subnet": "10.1.0.0/24", "next_hop_vip_id": id1, "next_hop_magic_router_id": id2},
			wantErr: "pass one next hop",
		},
		{
			name:    "vpc_route_create blank next_hop_vm_id + next_hop_vip_id",
			tool:    "vpc_route_create",
			args:    map[string]any{"vpc_id": id1, "subnet": "10.1.0.0/24", "next_hop_vm_id": " ", "next_hop_vip_id": id2},
			wantErr: "pass one next hop",
		},
		{
			name:    "backup_create blank vm_id + disk_id",
			tool:    "backup_create",
			args:    map[string]any{"name": "bk", "vm_id": " ", "disk_id": id1},
			wantErr: "not both",
		},
		{
			name:    "backup_create valid vm_id + disk_id",
			tool:    "backup_create",
			args:    map[string]any{"name": "bk", "vm_id": id1, "disk_id": id2},
			wantErr: "not both",
		},
		{
			name:    "vm_start blank vm_id + name",
			tool:    "vm_start",
			args:    map[string]any{"vm_id": " ", "name": "web"},
			wantErr: "not both",
		},
		{
			name:    "vm_start valid vm_id + name",
			tool:    "vm_start",
			args:    map[string]any{"vm_id": id1, "name": "web"},
			wantErr: "not both",
		},
		{
			name:    "subnet_delete blank subnet_id + name",
			tool:    "subnet_delete",
			args:    map[string]any{"subnet_id": " ", "name": "prod"},
			wantErr: "only one of subnet_id or name",
		},
		{
			name:    "pg_get blank id + cluster_id keeps REL-10",
			tool:    "pg_get",
			args:    map[string]any{"id": " ", "cluster_id": id1},
			wantErr: "empty value of id",
		},
		{
			name:    "pg_get disagreeing aliases",
			tool:    "pg_get",
			args:    map[string]any{"id": id1, "cluster_id": id2},
			wantErr: "disagree",
		},
		{
			name:    "tg_create blank vm_id + targets keeps REL-11",
			tool:    "tg_create",
			args:    map[string]any{"name": "tg", "vm_id": " ", "targets": []any{map[string]any{"id": id1}}},
			wantErr: "empty value of vm_id",
		},
		{
			name:    "tg_create valid vm_id + targets",
			tool:    "tg_create",
			args:    map[string]any{"name": "tg", "vm_id": id1, "targets": []any{map[string]any{"id": id2}}},
			wantErr: "not both",
		},
		{
			name:    "dns_record_create value + values",
			tool:    "dns_record_create",
			args:    map[string]any{"zone_id": id1, "name": "www", "record_type": "a", "value": "192.0.2.1", "values": []any{"192.0.2.2"}},
			wantErr: "not both",
		},
	}

	for _, bound := range []bool{false, true} {
		mode := "unrestricted"
		if bound {
			mode = "allow-project"
		}
		for _, tc := range cases {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				f := &apiFake{}
				r := apiFakeRegistry(t, f)
				if bound {
					r.SetProjectBound()
				}
				m, text, isErr := callNamed(t, r, tc.tool, tc.args)
				errMsg, _ := m["error"].(string)
				if !isErr || m["reason"] != clierrors.CodeUsage || !strings.Contains(errMsg, tc.wantErr) {
					t.Errorf("%s %s %v: isErr=%v reason=%v error=%q want USAGE containing %q (%s)",
						mode, tc.tool, tc.args, isErr, m["reason"], errMsg, tc.wantErr, text)
				}
				if n := f.count(); n != 0 {
					t.Errorf("%s %s %v: made %d HTTP calls, want 0", mode, tc.tool, tc.args, n)
				}
			})
		}
	}
}

func TestToolDescriptions_ReferencedToolsExist(t *testing.T) {
	r := New(nil)
	ref := regexp.MustCompile(`(?:^|[ (])(?i:from|call|use|with)\s+([a-z][a-z0-9]*_[a-z0-9_]+)\b`)
	missing := func(desc string) []string {
		var bad []string
		for _, m := range ref.FindAllStringSubmatch(desc, -1) {
			// These are fields of requests or replies, not tool names.
			switch m[1] {
			case "cloud_error", "next_tool", "tariff_url", "available_in_project", "filled_by", "preview_token", "next_args", "subnet_id", "upgrade_versions", "operation_id", "no_public_ip":
				continue
			}
			if _, ok := r.Lookup(m[1]); !ok {
				bad = append(bad, m[1])
			}
		}
		return bad
	}
	for _, tl := range r.Tools() {
		check := func(desc string) {
			if bad := missing(desc); len(bad) > 0 {
				t.Errorf("%s: unknown %v in %q", tl.Name, bad, desc)
			}
		}
		check(tl.Description)
		for _, v := range tl.InputSchema["properties"].(map[string]any) {
			prop, _ := v.(map[string]any)
			check(stringArg(prop, "description"))
		}
	}
	for _, word := range []string{"from", "call", "use", "with"} {
		if bad := missing(word + " disk_types"); len(bad) != 1 || bad[0] != "disk_types" {
			t.Errorf("%s missed invalid reference", word)
		}
	}
}
