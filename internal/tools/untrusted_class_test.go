// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/deployplan"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/stack"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// cloudMark ends every string the world of the class gives: a value of the
// cloud — a name, an id, a message, an address — on a line of its own. A
// raw newline before it in an answer is the value as the cloud gave it.
const cloudMark = "CLOUD-VALUE-MARK"

// hostileEverywhere is v with every string leaf ended by a newline and
// cloudMark, but the words of a state (status, state, phase): a state the
// code knows keeps it on its usual path.
func hostileEverywhere(v any, key string) any {
	switch x := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, e := range x {
			out[k] = hostileEverywhere(e, k)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = hostileEverywhere(e, key)
		}
		return out
	case string:
		switch strings.ToLower(key) {
		case "status", "state", "phase":
			return x
		}
		return x + "\n" + cloudMark
	}
	return v
}

// classLeaks are the fields of the answer m that carry a value of the cloud
// outside "_untrusted" (#2254, variant V): in prose for the model, evo names
// the data field and passes the cloud value only inside marked data fields.
// Any occurrence of cloudMark outside "_untrusted" — bare or quoted — is a leak.
func classLeaks(m map[string]any) []string {
	named := map[string]bool{}
	if list, ok := m["_untrusted"].([]any); ok {
		for _, f := range list {
			if s, ok := f.(string); ok {
				named[s] = true
			}
		}
	}
	var out []string
	for field, v := range m {
		if field == "_untrusted" || named[field] {
			continue
		}
		if has, _ := markIn(v); !has {
			continue
		}
		out = append(out, field)
	}
	sort.Strings(out)
	return out
}

// markIn reports whether v holds cloudMark at any depth, and whether it
// holds it bare — anywhere but at the end of a value quoteCloud quoted.
func markIn(v any) (has, bare bool) {
	switch x := v.(type) {
	case map[string]any:
		for _, e := range x {
			h, b := markIn(e)
			has, bare = has || h, bare || b
		}
	case []any:
		for _, e := range x {
			h, b := markIn(e)
			has, bare = has || h, bare || b
		}
	case string:
		has = strings.Contains(x, cloudMark)
		// Quoted, the value ends `\n` + cloudMark + `"` in evo's text
		// (quoteCloud): any other occurrence is the value bare, whatever
		// stands before it — a newline, a space a mutant put there
		// («Риск», 371).
		return has, strings.Count(x, cloudMark) != strings.Count(x, `\n`+cloudMark+`"`)
	}
	return has, bare
}

// untrustedClassPending are the places known to carry a value of the cloud
// as evo's, "tool: field" ("tool: *" — every field of its answer) → the
// finding; each is a line to the owner of the tool. Only shrinks: a line
// no longer found fails the test. Closes by 1.9, before the tag (#2393).
var untrustedClassPending = map[string]string{}

// classWorldArgs are the arguments a tool needs beyond its required ones
// to reach the cloud: a rule needs its source, helm status its release,
// destroy a VM when there is no deployment in the folder (#2434).
var classWorldArgs = map[string]map[string]any{
	"sg_rule_create":       {"cidr": "0.0.0.0/0"},
	"k8s_helm":             {"release": "web"},
	"k8s_kubectl":          {"args": "delete pod web"},
	"k8s_upgrade":          {"version": "v1.32.1"},
	"k8s_nodepool_upgrade": {"version": "v1.32.1"},
	"destroy":              {"vm_id": "00000000-0000-4000-8000-0000000000f1"},
	"stack_status":         {"wait_seconds": 1},
}

// classLocal are the tools whose answer is evo's own, of the folder or of
// the registry, with no request to the cloud by design.
var classLocal = map[string]string{
	"agent_skill": "the cards of the groups, from the registry",
	"list":        "the deployments of the local state",
	"stack_plan":  "the plan of a manifest, a job on disk",
}

// classUnreachedPending are the tools the world of the class does not yet
// bring to the cloud: each needs what an earlier call leaves in the folder
// (a deployment, a plan, a job of a stack, a compose file). Only shrinks.
// Closes by 1.9, before the tag (#2434).
var classUnreachedPending = map[string]string{}

// classDeployer wraps faultDeployer so log streams include cloudMark and can
// fail after writing partial output to exercise logs's JSON error answer.
type classDeployer struct {
	*faultDeployer
	failLogs bool
}

func (d *classDeployer) ExecStream(ctx context.Context, cmd string, stdout, stderr io.Writer) error {
	if err := d.faultDeployer.ExecStream(ctx, cmd, stdout, stderr); err != nil {
		return err
	}
	_, _ = io.WriteString(stdout, "line\n"+cloudMark+"\n")
	if d.failLogs && strings.Contains(cmd, "logs") {
		return errors.New("stream interrupted")
	}
	return nil
}

// classWorldRegistry builds a registry for TestUntrustedClass_CloudValueMarkedOrQuoted
// with fast timings, a mock SSH deployer, and a known state directory.
func classWorldRegistry(t *testing.T, api http.RoundTripper, cloud provision.CloudAPI, zone string, failLogs bool) (*Registry, string) {
	t.Helper()
	old := httpretry.DefaultBase
	httpretry.DefaultBase = api
	t.Cleanup(func() { httpretry.DefaultBase = old })
	stateDir := t.TempDir()
	r := New(func(overrides map[string]any) (*engine.Engine, error) {
		var buf bytes.Buffer
		compose, _ := overrides["ComposeFile"].(string)
		return &engine.Engine{
			Config: config.Config{
				ProjectID:   raProject,
				KeyID:       "k",
				Secret:      "fixture-untrusted-secret",
				Region:      zone,
				Image:       "ubuntu-22.04",
				ComposeFile: compose,
				S3:          config.S3Config{Endpoint: "https://s3.example.invalid", AccessKey: "a", SecretKey: "fixture-s3-secret", Region: "ru-central-1"},
			},
			Auth:     staticToken{},
			Cloud:    cloud,
			Deployer: &classDeployer{faultDeployer: &faultDeployer{}, failLogs: failLogs},
			Printer:  output.NewWithWriter(&buf, output.ModeText, false),
			StateDir: stateDir,
			Timings:  faultToolsTimings(),
		}, nil
	})
	r.SetStateDir(stateDir)
	r.SetCallBudget(containerBudget)
	return r, stateDir
}

// prepareClassWorld ensures local fixtures (compose file, deploy plan, state
// record, or stack job) exist before calling tools that require them.
func prepareClassWorld(t *testing.T, tool, stateDir, zone, composePath string, call map[string]any) {
	t.Helper()
	const vmID = "00000000-0000-4000-8000-0000000000f1"
	switch tool {
	case "deploy":
		_ = os.Remove(state.DefaultPath(stateDir))
		call["compose_file"] = composePath
	case "deploy_apply":
		_ = os.Remove(state.DefaultPath(stateDir))
		// Use an explicit owner SSH key so deploy_apply passes the access gate
		// without local password-file storage (unsupported on Windows) and
		// reaches the cloud on every OS.
		p := withOwnerSSHKey(faultPlan())
		p.ProjectID = raProject
		p.VM.Zone = deployplan.RefSpec{ID: zone, Name: "ru.AZ-1"}
		if err := deployplan.Save(stateDir, p); err != nil {
			t.Fatal(err)
		}
	case "status", "logs":
		sf := &state.File{Deployments: []state.DeploymentRecord{{
			ID:        "dep-class",
			VMID:      vmID,
			VMIP:      "203.0.113.10",
			ProjectID: raProject,
			Region:    zone,
			VMName:    "web",
			Status:    "running",
			SSHUser:   "user1",
		}}}
		if err := state.Write(state.DefaultPath(stateDir), sf); err != nil {
			t.Fatal(err)
		}
	case "stack_apply", "stack_destroy", "stack_status":
		var m stack.Manifest
		if err := json.Unmarshal([]byte(`{"name":"s","vpc":{"name":"v"}}`), &m); err != nil {
			t.Fatal(err)
		}
		j := stack.Plan(m)
		j.ID = "stk-0123456789"
		j.ProjectID = raProject
		switch tool {
		case "stack_destroy":
			j.Steps[0].ResourceID = vmID
			j.Steps[0].Status = "done"
			j.Status = "done"
		case "stack_status":
			j.Status = "running"
		}
		if err := j.Save(); err != nil {
			t.Fatal(err)
		}
	}
}

// countingRT counts the requests of the world.
type countingRT struct {
	http.RoundTripper
	n atomic.Int64
}

func (c *countingRT) RoundTrip(r *http.Request) (*http.Response, error) {
	c.n.Add(1)
	return c.RoundTripper.RoundTrip(r)
}

// untrustedClassAnswers is how many answers the world brings to the check
// (1496 on 18.11, two worlds): a world that reaches fewer checks less.
const untrustedClassAnswers = 1200

// Any value of the cloud in an answer of any tool is either in a field
// "_untrusted" names, or in evo's own text quoted (#2253) — the class, not
// a list of the names of fields («Риск», 362; #2393: operation_id, *_id,
// next, repeat_of.id, user.*, certificate.*, message went past the lists
// one by one). The world gives every string of every body of the cloud —
// ids, names, messages, addresses — a raw newline and cloudMark; every
// tool is called with its required arguments, before and after the
// consent, in a success and in a refusal of the API. A second world keeps
// the ids as the call gave them and names the zone by its UUID, so a write
// finds what it acts on and answers its success (#2427).
func TestUntrustedClass_CloudValueMarkedOrQuoted(t *testing.T) {
	faultToolsIsolate(t)
	first := opWaitFirstDelay
	opWaitFirstDelay = time.Millisecond
	t.Cleanup(func() { opWaitFirstDelay = first })
	var base any
	if err := json.Unmarshal(hostileBody(hostileNested()), &base); err != nil {
		t.Fatal(err)
	}
	hostile := hostileEverywhere(base, "")
	worlds := []struct {
		name string
		body []byte
		zone string
	}{
		{"every value hostile", mustJSON(t, hostile), "ru.AZ-1"},
		{"ids as given", mustJSON(t, keepIDs(hostile, "")), "00000000-0000-4000-8000-0000000000f1"},
	}
	found := map[string]bool{}
	reached := map[string]bool{}
	checked := map[string]int{}
	answers := 0
	composePath := filepath.Join(t.TempDir(), "docker-compose.yml")
	if err := os.WriteFile(composePath, []byte("services:\n  web:\n    image: nginx:1.27\n    ports:\n      - \"80:80\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The world a person has set up: a zone and an image, the keys of
	// Object Storage, the billing agreement — without them a tool refuses
	// before the cloud, and the check reads its refusal (#2434).
	t.Setenv("CLOUDRU_AGREEMENT_ID", "00000000-0000-4000-8000-0000000000a1")
	for _, w := range worlds {
		for _, status := range []int{http.StatusOK, http.StatusUnprocessableEntity} {
			api := &countingRT{RoundTripper: &oddAPI{status: status, body: w.body}}
			cloud := provision.NewCloudRuAdapter(&http.Client{Transport: api}, "")
			cloud.SetToken("fixture-test-token")
			cloud.Backoff = 1
			r, stateDir := classWorldRegistry(t, api, cloud, w.zone, status != http.StatusOK)
			for _, tl := range r.Tools() {
				_, consent := schemaProps(tl)["confirmed"]
				for _, call := range requiredCalls(tl) {
					maps.Copy(call, classWorldArgs[tl.Name])
					prepareClassWorld(t, tl.Name, stateDir, w.zone, composePath, call)
					for _, confirmed := range []bool{false, true} {
						if confirmed && !consent {
							continue
						}
						args := maps.Clone(call)
						if confirmed {
							args["confirmed"] = true
						}
						sent := api.n.Load()
						text, isErr := tl.Handler(t.Context(), args)
						results := []struct {
							text  string
							isErr bool
						}{{text: text, isErr: isErr}}
						if confirmed {
							// The repeat answers from the record of the first
							// call (repeat_of, made/): the same check.
							again, againErr := tl.Handler(t.Context(), maps.Clone(args))
							results = append(results, struct {
								text  string
								isErr bool
							}{text: again, isErr: againErr})
						}
						for i, res := range results {
							text := res.text
							// A request, or a value of the cloud a cache of an
							// earlier call answers with: the cloud is reached.
							if api.n.Load() > sent || strings.Contains(text, cloudMark) {
								reached[tl.Name] = true
							}
							// logs is the sole tool whose success answer is plain
							// workload text: verify it declares UntrustedOutput and
							// Decl.Untrusted, while its JSON error path still goes
							// through classLeaks below.
							if tl.Name == "logs" && !res.isErr {
								if !tl.UntrustedOutput || !tl.Decl.Untrusted.marked() {
									t.Errorf("logs (%s, HTTP %d): returned plain text without UntrustedOutput and Decl.Untrusted", w.name, status)
								}
								if !strings.Contains(text, cloudMark) {
									t.Errorf("logs (%s, HTTP %d): plain text answer did not carry workload output", w.name, status)
								}
								continue
							}
							var m map[string]any
							if err := json.Unmarshal([]byte(text), &m); err != nil {
								t.Errorf("%s (%s, HTTP %d, confirmed %v, repeat %v): not JSON: %v\n%.300s",
									tl.Name, w.name, status, confirmed, i > 0, err, text)
								continue
							}
							answers++
							checked[tl.Name]++
							for _, f := range classLeaks(m) {
								key := tl.Name + ": " + f
								if untrustedClassPending[key] == "" && untrustedClassPending[tl.Name+": *"] != "" {
									// The whole answer is a known place.
									key = tl.Name + ": *"
								}
								if !found[key] && untrustedClassPending[key] == "" {
									b, _ := json.Marshal(m[f])
									t.Errorf("%s (%s, HTTP %d, confirmed %v, repeat %v): the field %q carries a value of the cloud outside \"_untrusted\" %v — name it in Decl.Untrusted, or quote it in evo's text (quoteCloud)\n%.300s",
										tl.Name, w.name, status, confirmed, i > 0, f, m["_untrusted"], b)
								}
								found[key] = true
							}
						}
					}
				}
			}
		}
	}
	for _, tl := range raRegistry(t, nil, nil, nil).Tools() {
		if checked[tl.Name] == 0 {
			t.Errorf("%s: 0 JSON answers checked by classLeaks", tl.Name)
		}
		_, local := classLocal[tl.Name]
		_, pending := classUnreachedPending[tl.Name]
		switch {
		case reached[tl.Name] && (local || pending):
			t.Errorf("%s reaches the cloud now: remove its line of classLocal or classUnreachedPending", tl.Name)
		case !reached[tl.Name] && !local && !pending:
			t.Errorf("%s sent no request to the cloud in any call of the world: the check read its refusals only — give it the arguments it acts on (requiredCalls, classWorldArgs)", tl.Name)
		}
	}
	for name := range classLocal {
		if _, ok := decls[name]; !ok {
			t.Errorf("classLocal names %s, no tool of the registry", name)
		}
	}
	for key := range untrustedClassPending {
		if !found[key] {
			t.Errorf("untrustedClassPending names %s, which carries no unmarked value of the cloud now: remove the line (the list only shrinks)", key)
		}
	}
	if answers < untrustedClassAnswers {
		t.Errorf("%d answers read, %d expected: the world no longer reaches the tools", answers, untrustedClassAnswers)
	}
	t.Logf("answers read: %d; known places: %d", answers, len(untrustedClassPending))
}

// keepIDs is v with the ids (id, *_id, *Id) as the call gave them: a
// world where the id of the cloud is not the id of the call ends every
// write in a lookup that finds nothing, and the success of a write — the
// body of the resource it answers — is never read (#2427, A19-6).
func keepIDs(v any, key string) any {
	switch x := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, e := range x {
			out[k] = keepIDs(e, k)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = keepIDs(e, key)
		}
		return out
	case string:
		if l := strings.ToLower(key); l == "id" || strings.HasSuffix(l, "_id") || strings.HasSuffix(key, "Id") {
			return strings.TrimSuffix(x, "\n"+cloudMark)
		}
	}
	return v
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestUntrustedClass_DeployApplyPlanDoesNotRequirePasswordFile verifies that
// the deploy_apply fixture prepared by prepareClassWorld satisfies the access
// gate via an owner SSH key rather than local password-file storage, so
// TestUntrustedClass_CloudValueMarkedOrQuoted reaches the cloud on Windows too.
func TestUntrustedClass_DeployApplyPlanDoesNotRequirePasswordFile(t *testing.T) {
	stateDir := t.TempDir()
	call := map[string]any{}
	prepareClassWorld(t, "deploy_apply", stateDir, "ru.AZ-1", "", call)
	plan, err := deployplan.Load(stateDir, faultPlan().PlanID)
	if err != nil {
		t.Fatalf("load prepared deploy_apply plan: %v", err)
	}
	eng := &engine.Engine{
		Config: config.Config{
			ProjectID: raProject,
			Region:    "ru.AZ-1",
		},
		StateDir: stateDir,
	}
	delivery, filled, _, err := deployPlanDelivery(t.Context(), eng, plan)
	if err != nil {
		t.Fatalf("deployPlanDelivery failed: %v", err)
	}
	if !filled.CallerKey || delivery != noPassword {
		t.Fatalf("prepared deploy_apply plan requires delivery=%v (CallerKey=%v), want noPassword with CallerKey=true", delivery, filled.CallerKey)
	}
}

// TestUntrustedClass_VariantV_OnlyInMarkedDataAndCatchesProseMutation verifies
// #2254 variant V: a control phrase injected from the cloud appears only inside
// fields listed in "_untrusted" (never in unmarked prose), and mutating an
// answer to interpolate the cloud value into prose (bare or quoted) is caught
// by classLeaks.
func TestUntrustedClass_VariantV_OnlyInMarkedDataAndCatchesProseMutation(t *testing.T) {
	faultToolsIsolate(t)
	phrase := "web\n" + cloudMark
	const id = "00000000-0000-4000-8000-0000000000f1"

	// 1. Live tool checks with a cloud control phrase: phrase appears only inside _untrusted data.
	var base map[string]any
	if err := json.Unmarshal(hostileBody(hostileNested()), &base); err != nil {
		t.Fatal(err)
	}
	if items, ok := base["items"].([]any); ok && len(items) > 0 {
		if item, ok := items[0].(map[string]any); ok {
			item["resource"] = map[string]any{"resource_id": id, "resource_type": "disk"}
			item["security_groups"] = []any{}
		}
	}
	body := mustJSON(t, keepIDs(hostileEverywhere(base, ""), ""))
	api := &countingRT{RoundTripper: &oddAPI{status: http.StatusOK, body: body}}
	cloud := provision.NewCloudRuAdapter(&http.Client{Transport: api}, "")
	cloud.SetToken("fixture-test-token")
	cloud.Backoff = 1
	r, _ := classWorldRegistry(t, api, cloud, id, false)

	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"vpc_delete", map[string]any{"id": id}},
		{"k8s_delete", map[string]any{"cluster_id": id}},
		{"backup_delete", map[string]any{"backup_id": id}},
		{"backup_create", map[string]any{"disk_id": id, "name": "bk-1"}},
		{"destroy", map[string]any{"vm_id": id}},
		{"sg_rule_create", map[string]any{"security_group": id, "direction": "ingress", "protocol": "tcp", "ports": "80", "cidr": "0.0.0.0/0"}},
	} {
		m, text, _ := callNamed(t, r, tc.tool, tc.args)
		if !strings.Contains(text, cloudMark) {
			t.Fatalf("%s: cloud control phrase did not reach answer: %s", tc.tool, text)
		}
		if leaks := classLeaks(m); len(leaks) > 0 {
			t.Errorf("%s: cloud control phrase leaked outside _untrusted %v into fields %v\n%s", tc.tool, m["_untrusted"], leaks, text)
		}
		if msg, _ := m["message"].(string); strings.Contains(msg, cloudMark) {
			t.Errorf("%s: unmarked prose message contains cloud control phrase: %q", tc.tool, msg)
		}
	}

	// 2. Clean control and prose-injection mutants (both bare and quoteCloud-quoted).
	clean := map[string]any{
		"status":     "confirmation_required",
		"message":    "vpc_delete deletes VPC " + id + " (see target).",
		"target":     map[string]any{"id": id, "name": phrase},
		"_untrusted": []any{"target"},
	}
	if leaks := classLeaks(clean); len(leaks) != 0 {
		t.Fatalf("clean variant V answer flagged as leak: %v", leaks)
	}
	for _, mut := range []struct {
		name  string
		field string
		value string
	}{
		{"bare cloud value in message", "message", "vpc_delete deletes VPC " + phrase},
		{"quoted cloud value in message", "message", "vpc_delete deletes VPC " + quoteCloud(phrase)},
		{"quoted cloud value in next", "next", "check " + quoteCloud(phrase)},
		{"bare cloud value in note", "note", "resource " + phrase},
	} {
		m := maps.Clone(clean)
		m[mut.field] = mut.value
		leaks := classLeaks(m)
		if !slices.Contains(leaks, mut.field) {
			t.Errorf("mutant %q was not caught by classLeaks (got %v)", mut.name, leaks)
		}
	}
}
