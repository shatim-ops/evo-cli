// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)

// listBudget is the budget of a list of a read answer: n, the objects the
// world of TestParity_JSONEqualsTool answers in it, and perObject, the
// bytes of compact JSON one of them may take on average.
type listBudget struct{ n, perObject int }

// answerBudget is the budget of every list of objects a read tool answers
// on the world, "tool key" (the key of the list in the answer; "tool" for
// an answer that is the list). The numbers are measured on the world at
// 17.11 (1.9) plus about a quarter, rounded up to ten bytes: an answer that
// outgrows its line fails the build, and the line is raised in the PR that
// grows it, with a line «бюджет ответа: <list> — <why>» in its description
// — as maxToolsListBytes (internal/mcp/limits_test.go), never by cutting
// fields or rows without a word («Риск», conclusion 49, Р3).
var answerBudget = map[string]listBudget{
	// "tool key": {n, budget}, // measured bytes per object
	"ar_list registries":                    {1, 170}, // 131
	"audit_events events":                   {1, 110}, // 87
	"backup_list backups":                   {2, 330}, // 263
	"billing_consumption by_service":        {2, 70},  // 58
	"billing_finops by_service":             {2, 70},  // 58
	"ca_list containers":                    {1, 110}, // 81
	"ca_logs logs":                          {1, 50},  // 40
	"cert_usage usage":                      {1, 120}, // 93
	"cert_versions versions":                {1, 70},  // 49
	"disk_get not_checked":                  {1, 160}, // 127
	"disk_get vms":                          {1, 120}, // 92
	"disk_list disks":                       {1, 140}, // 112
	"dns_records records":                   {1, 130}, // 103
	"dns_zones zones":                       {2, 220}, // 172
	"doctor checks":                         {8, 120}, // 102, including the journal of changes
	"history lines":                         {3, 330}, // 264
	"history live":                          {1, 360}, // 284
	"iam_service_accounts service_accounts": {1, 170}, // 130
	"image_get fields":                      {3, 160}, // 122
	"image_list images":                     {1, 110}, // 84
	"interface_get allowed_address_pairs":   {1, 80},  // 61
	"interface_get security_groups":         {1, 100}, // 79
	"k8s_addon_versions releases":           {2, 240}, // 190
	"k8s_addons addons":                     {1, 230}, // 182
	"k8s_list clusters":                     {1, 100}, // 74
	"k8s_nodepools node_pools":              {1, 190}, // 145
	"k8s_options flavors":                   {1, 110}, // 85
	"kafka_list clusters":                   {1, 210}, // 168
	"kafka_specs specifications":            {1, 170}, // 132
	"kafka_versions versions":               {1, 70},  // 56
	"lb_list load_balancers":                {1, 200}, // 156
	"list deployments":                      {1, 310}, // 247
	"list_disk_types disk_types":            {1, 80},  // 58
	"list_flavors flavors":                  {3, 190}, // 147
	"list_floating_ips floating_ips":        {1, 180}, // 140
	"list_images images":                    {1, 110}, // 87
	"list_interfaces interfaces":            {2, 380}, // 354
	"list_security_groups security_groups":  {2, 210}, // 163
	"list_subnets subnets":                  {1, 210}, // 167
	"list_zones zones":                      {1, 80},  // 62
	"marketplace_list items":                {4, 260}, // 208
	"metrics_history series":                {1, 120}, // 89
	"org_projects projects":                 {1, 140}, // 105
	"org_quotas quota_usages":               {1, 60},  // 44
	"pg_databases databases":                {1, 20},  // 14
	"pg_list clusters":                      {1, 140}, // 109
	"pg_specs specifications":               {1, 180}, // 137
	"pg_users users":                        {1, 20},  // 14
	"pg_versions versions":                  {1, 30},  // 24
	"redis_list clusters":                   {1, 180}, // 139
	"redis_specs specifications":            {1, 170}, // 132
	"redis_versions versions":               {1, 70},  // 56
	"s3_buckets buckets":                    {2, 60},  // 41
	"s3_ls objects":                         {1, 70},  // 49
	"secret_list secrets":                   {1, 140}, // 106
	"snat_list nat_gateways":                {1, 190}, // 145
	"tg_list target_groups":                 {1, 160}, // 127
	"vm_get interfaces":                     {1, 170}, // 134
	"vm_get not_checked":                    {1, 200}, // 160
	"vm_history tasks":                      {1, 140}, // 109
	"vm_list vms":                           {1, 110}, // 86
	"vpc_list vpcs":                         {1, 120}, // 89
	"vpc_routes routes":                     {1, 140}, // 107

	// The gateway wraps the product list inside its untrusted answer.
	"cnapp_exception_list module_answer.items": {1, 160}, // 128
	"cnapp_finding_list module_answer.items":   {1, 280}, // 217
	"cnapp_resource_list module_answer.items":  {1, 170}, // 132
	"repo_git_list module_answer.items":        {1, 80},  // 62
	"wf_app_deployments module_answer.items":   {1, 120}, // 93
	"wf_app_list module_answer.items":          {1, 260}, // 207
	"wf_pipeline_list module_answer.items":     {1, 110}, // 81
	"wf_run_list module_answer.items":          {1, 170}, // 133
}

// answerUnmeasured are the lists of read answers the world answers empty:
// their objects are not measured, and nothing holds their size. The list
// only shrinks: the world answers objects in the list (parityAnswers,
// parityEmptyLists), the line goes and a line of answerBudget comes. A line
// whose list the world answers with objects, or answers no more, fails the
// test. Closes by 1.10.
var answerUnmeasured = map[string]string{}

// Release plan 1.9, phase 0, И9 (бюджет ответа; «Риск», conclusion 49, Р3):
// an agent calls lists in a loop, and every byte of an object is paid in its
// context. For every read tool of the registry on the world of
// TestParity_JSONEqualsTool — its answer, which --json prints as it is
// (TestParity_JSONEqualsTool): one measure for CLI and MCP — each list of
// objects in the answer (a key whose value is an array of objects, or the
// answer itself) has a line of answerBudget: the world answers n objects in
// it, and their compact JSON is at most perObject bytes each on average.
// Measured, not estimated: the bytes of the answer, the paths of the
// directory of the test read as one.
func TestRead_AnswerWithinBudget(t *testing.T) {
	w, fake := withJSONWorld(t)
	reg := newRegistry()
	measured, empty := map[string]bool{}, map[string]bool{}
	var bad, table []string
	for _, tl := range reg.Tools() {
		args, ok := parityArgs[tl.Name]
		if tl.Mutating || !ok || textAnswer[tl.Name] != "" {
			continue
		}
		args = copyArgs(args)
		done := func() {}
		if setup := paritySetup[tl.Name]; setup != nil {
			extra, d := setup(t, w)
			for k, v := range extra {
				args[k] = v
			}
			done = d
		}
		if tl.Name == "image_get" {
			// Populate zones_ready and fields_required (string slices) without
			// blocking provision/deploy_plan on the shared world's default image.
			prev := toolEngine
			toolEngine = func(o map[string]any) (*engine.Engine, error) {
				e, err := prev(o)
				if err == nil {
					e.Cloud = imageGetCloud{e.Cloud}
				}
				return e, err
			}
			origDone := done
			done = func() {
				toolEngine = prev
				origDone()
			}
		}
		// A read that asks first (secret_value) answers what it read.
		args["confirmed"] = true
		fake.reset()
		newProcess()
		flagJSON, flagDryRun, flagYes = false, false, false
		text, isErr := tl.Handler(context.Background(), args)
		done()
		forgetRun(w)
		if isErr {
			bad = append(bad, tl.Name+": the tool fails on the world: "+clipLine(text))
			continue
		}
		var answer any
		if json.Unmarshal([]byte(budgetVolatile(text)), &answer) != nil {
			bad = append(bad, tl.Name+": the answer is no JSON: "+clipLine(text))
			continue
		}
		for key, objects := range objectLists(tl.Name, answer) {
			if len(objects) == 0 {
				empty[key] = true
				if _, ok := answerUnmeasured[key]; !ok {
					bad = append(bad, key+": the world answers the list empty, and it is not in answerUnmeasured — give the world objects in it, or a line with why")
				}
				continue
			}
			if _, ok := answerUnmeasured[key]; ok {
				bad = append(bad, key+": in answerUnmeasured, but the world answers objects in it: remove the line, measure it in answerBudget")
			}
			total := 0
			for _, o := range objects {
				var b bytes.Buffer
				enc := json.NewEncoder(&b)
				enc.SetEscapeHTML(false)
				_ = enc.Encode(o)
				total += len(bytes.TrimSpace(b.Bytes()))
			}
			per := (total + len(objects) - 1) / len(objects)
			measured[key] = true
			b, ok := answerBudget[key]
			table = append(table, fmt.Sprintf("%-40s n=%-3d %4d B/object, budget %d", key, len(objects), per, b.perObject))
			switch {
			case !ok:
				bad = append(bad, fmt.Sprintf("%s: a list of %d object(s), %d bytes each, without a line of answerBudget — add one (measured plus about a quarter)", key, len(objects), per))
			case b.n != len(objects):
				bad = append(bad, fmt.Sprintf("%s: the world answers %d object(s), the budget is set at %d — measure again and set the line", key, len(objects), b.n))
			case per > b.perObject:
				bad = append(bad, fmt.Sprintf("%s: %d bytes per object, budget %d — the answer grew: raise the line in the PR with «бюджет ответа: %s — <why>», or keep the object within it", key, per, b.perObject, key))
			}
		}
	}
	for key := range answerBudget {
		if !measured[key] {
			bad = append(bad, key+": a line of answerBudget, but no read tool answers that list on the world: remove the line")
		}
	}
	for key, why := range answerUnmeasured {
		if !empty[key] && !measured[key] {
			bad = append(bad, key+": in answerUnmeasured, but no read tool answers that list on the world: remove the line")
		}
		if why == "" {
			bad = append(bad, key+": a line of answerUnmeasured without why")
		}
	}
	t.Logf("lists measured: %d; answered empty (answerUnmeasured): %d", len(measured), len(answerUnmeasured))
	sort.Strings(table)
	t.Logf("lists of read answers on the world:\n%s", strings.Join(table, "\n"))
	if len(bad) > 0 {
		sort.Strings(bad)
		t.Fatal(strings.Join(bad, "\n"))
	}
}

// objectLists are the lists of objects of a read answer by their line of
// answerBudget: "tool key" for an array of objects under key, "tool" for an
// answer that is an array. An empty array is a list too: its objects are
// not known.
func objectLists(tool string, answer any) map[string][]any {
	out := map[string][]any{}
	isObjects := func(a []any) bool {
		for _, e := range a {
			if _, ok := e.(map[string]any); !ok {
				return false
			}
		}
		return true
	}
	switch x := answer.(type) {
	case []any:
		if isObjects(x) {
			out[tool] = x
		}
	case map[string]any:
		for k, e := range x {
			if a, ok := e.([]any); ok && isObjects(a) {
				out[tool+" "+k] = a
			}
			if k == "module_answer" {
				fields, _ := e.(map[string]any)
				for field, value := range fields {
					if a, ok := value.([]any); ok && isObjects(a) {
						out[tool+" module_answer."+field] = a
					}
				}
			}
		}
	}
	return out
}

// budgetVolatile reads as one what is not the answer's but the test's: a
// path in a directory of the test (doctor names the config directory and
// kubectl), whose length differs from one machine to another.
func budgetVolatile(s string) string {
	return testDir.ReplaceAllString(humanVolatile(s), "<dir>")
}

// The parts of the path are split by / or by \ — doubled in JSON, single
// in the human output on Windows.
var testDir = regexp.MustCompile(`[^"\s]*?Test\w+?\d+(/|\\+)+\d{3}`)

func TestHistoryRedisReadBudgetOnEachSurface(t *testing.T) {
	w, _ := withJSONWorld(t)
	newProcess()
	code, out, stderr := runCLI(t, "", "--json", "redis", "create", "own", "--cpu", "2", "--ram", "4", "--yes")
	if code != 0 || !strings.Contains(out, parityVM) {
		t.Fatal(out, stderr)
	}
	at := clock.Now().Add(time.Hour)
	clock.Now = func() time.Time { return at }
	old := w.rt.extra
	cards, pages := 0, 0
	w.rt.extra = func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet || r.URL.Host != "redis.api.cloud.ru" {
			return old(r)
		}
		switch r.URL.Path {
		case "/v1/clusters/" + parityVM:
			cards++
			return contractRT{status: 200, body: fmt.Sprintf(`{"id":%q,"status":"ERASED"}`, parityVM)}.RoundTrip(r)
		case "/v1/clusters":
			pages++
			id := fmt.Sprintf("00000000-0000-4000-8000-%012d", pages)
			return contractRT{status: 200, body: fmt.Sprintf(`{"clusters":[{"id":%q}],"next_page_token":"%d"}`, id, pages)}.RoundTrip(r)
		default:
			return old(r)
		}
	}
	for _, surface := range []string{"ru", "en", "json", "stdio"} {
		t.Run(surface, func(t *testing.T) {
			lang := "ru"
			if surface == "en" {
				lang = "en"
			}
			t.Setenv("EVO_LANG", lang)
			defer i18n.SetLang(i18n.Lang())
			i18n.SetLang(lang)
			cards, pages = 0, 0
			newProcess()
			var answer string
			switch surface {
			case "stdio":
				a := callStdioTool(t, "history", map[string]any{"check": true})
				if a.isErr || a.rpcErr != "" {
					t.Fatal(a)
				}
				answer = a.text
			default:
				args := []string{"history", "--check"}
				if surface == "json" {
					args = append(args, "--json")
				}
				code, o, e := runCLI(t, "", args...)
				if code != 0 {
					t.Fatal(code, o, e)
				}
				answer = o
			}
			if cards != 1 || pages != 49 {
				t.Fatalf("GET by ID=%d pages=%d", cards, pages)
			}
			if surface == "ru" || surface == "en" {
				want := "прочитано по id 1,"
				if surface == "en" {
					want = "1 read by id,"
				}
				if !strings.Contains(answer, want) {
					t.Errorf("want %q in %s", want, answer)
				}
				return
			}
			var v struct {
				Checked   struct{ Read int }
				CheckNote string `json:"check_note"`
				Live      []struct {
					Result string `json:"check_result"`
				}
			}
			if err := json.Unmarshal([]byte(answer), &v); err != nil {
				t.Fatal(err)
			}
			if v.Checked.Read != 1 || len(v.Live) != 1 || v.Live[0].Result != "read_failed" || !strings.Contains(v.CheckNote, "read by id") {
				t.Errorf("checked result: %+v", v)
			}
		})
	}
}
