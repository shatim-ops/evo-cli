// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

// intentFiles are the files of intent of root (intent.Dir): what a
// consented call that the process did not finish leaves.
func intentFiles(root string) []string {
	m, _ := filepath.Glob(filepath.Join(intent.Dir(root), "*.json"))
	sort.Strings(m)
	return m
}

// atFirstWrite is what the directory of the state held when the cloud got
// the first write of a call.
type atFirstWrite struct {
	mu    sync.Mutex
	seen  bool
	files map[string]string // path → content
}

func (a *atFirstWrite) reset() {
	a.mu.Lock()
	a.seen, a.files = false, nil
	a.mu.Unlock()
}

// intentKeeps are the arguments whose value an intent holds by design:
// the resource, the project and the zone it names (package intent).
var intentKeeps = map[string]bool{"name": true, "project_id": true, "zone": true, "availability_zone_id": true}

// argValues are the values of the arguments a file of intent must not
// hold: the strings of four and more characters (a short one — "1",
// "HDD" — is also the text of a field) but those of intentKeeps.
func argValues(args map[string]any) []string {
	var out []string
	for k, v := range args {
		if s, ok := v.(string); ok && len(s) >= 4 && !intentKeeps[k] {
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

// intentRandom are the fields of a record that evo makes itself and that
// carry no argument by construction: the id (8 random bytes, hex), the
// print (a SHA-256 of the id and the canonical arguments, hex — the values
// are not written into it, intent.Intent.Print), the start (the clock) and
// the process (the system's number). A value of four characters of digits
// or hex — «8443», the port of the world's sg_rule_create, the only such
// value of the world — is found in them by chance. Measured on 60000
// records of that call written by intent.Open (13.11): 70 hold «8443», 11
// in the id and 59 in the print, none elsewhere — 13 and 61 places out of
// 16⁴ give 12 and 56. About 1 record in 860, 1 run of this test in 430;
// before the print (#1620), 1 run in 2700. The fall in CI (1 of 158 calls,
// PR #1635, 13.11) named no field, and some 500 runs of the test in a loop
// did not repeat it — which those odds allow 1 time in 3: that it was
// this, and not a value in another field, is the likely reading, not a
// proven one. Hence the fields are named when it falls. The start and the
// process hold digits too (6 places of the nanoseconds out of 10⁴) and
// depend on no argument. Every other field — and one added later — is
// read for the values.
var intentRandom = []string{"id", "print", "started_at", "pid"}

// intentSays is the record without intentRandom, field by field: where a
// value of an argument is looked for.
func intentSays(t *testing.T, body string) map[string]string {
	t.Helper()
	var rec map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &rec); err != nil {
		return map[string]string{"(the whole record)": body}
	}
	for _, k := range intentRandom {
		if _, ok := rec[k]; !ok {
			t.Errorf("the record has no field %q: intentRandom names a field the layer no longer writes", k)
		}
		delete(rec, k)
	}
	out := map[string]string{}
	for k, v := range rec {
		out[k] = string(v)
	}
	return out
}

// fieldsHolding are the fields of said whose text holds v, sorted.
func fieldsHolding(said map[string]string, v string) []string {
	var in []string
	for k, text := range said {
		if strings.Contains(text, v) {
			in = append(in, k)
		}
	}
	sort.Strings(in)
	return in
}

// intentSays leaves out chance and nothing else: a value in any other
// field of the record is still found.
func TestGate_IntentSaysLeavesOutOnlyChance(t *testing.T) {
	body := `{"id":"a8443b","tool":"sg_rule_create","args":["ports"],"name":"web","note":"x 8443 y","surface":"mcp","pid":18443,"started_at":"2026-11-13T07:08:08.084430Z","print":"ff8443aa"}`
	if in := fieldsHolding(intentSays(t, body), "8443"); len(in) != 1 || in[0] != "note" {
		t.Errorf("a value in a field evo does not make of chance: want it found in note alone, found in %v", in)
	}
	if in := fieldsHolding(intentSays(t, strings.Replace(body, `"note":"x 8443 y",`, "", 1)), "8443"); len(in) != 0 {
		t.Errorf("the id, the print, the start or the process is still read for the values: %v", in)
	}
}

// R-59 (round 3 of Grok, F1; cloud-e2e 181, R3F1 1 of 2): a SIGKILL of evo
// after «Confirmed» and before the cloud answers left a paid disk in the
// cloud and nothing in evo — the journal writes a call when it returns.
// Decision of the owner 10.11 (plan 1.8, B-5): the gate D35 writes the
// intent before it executes and removes it on the answer. Every consented
// call of the JSON world, on both surfaces: when the cloud gets the call's
// first write, a file of intent is in intent.Dir, names the tool, the
// surface and the process and holds no value of an argument but the
// resource, the project and the zone. A terminal answer retires it.
// A gateway delete answers deletion_requested without proof of absence:
// its receipt stays open for review. A refusal before consent leaves none.
func TestGate_IntentBeforeTheCloudGoneAfter(t *testing.T) {
	w, fake := withJSONWorld(t)
	seen := &atFirstWrite{}
	inner := w.rt.extra
	w.rt.extra = func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			seen.mu.Lock()
			if !seen.seen {
				seen.seen = true
				seen.files = map[string]string{}
				for _, p := range intentFiles(w.dir) {
					b, _ := os.ReadFile(p)
					seen.files[p] = string(b)
				}
			}
			seen.mu.Unlock()
		}
		return inner(r)
	}
	cases, _, _ := jsonCases(t)
	found := map[string][]string{}
	note := func(key, f string, a ...any) { found[key] = append(found[key], fmt.Sprintf(f, a...)) }
	checked := 0
	for _, c := range cases {
		if !c.tool.Mutating || !tools.NeedsConsent(c.tool, c.args) {
			continue
		}
		key := c.path
		if c.state != "" {
			key += " (" + c.state + ")"
		}
		for _, surface := range []string{"cli", "mcp"} {
			args := copyArgs(c.args)
			done := func() {}
			if c.setup != nil {
				extra, teardown := c.setup(t, w)
				for k, v := range extra {
					args[k] = v
				}
				done = teardown
			}
			fake.reset()
			seen.reset()
			newProcess()
			var answer string
			if surface == "cli" {
				line := c.line
				if line == nil {
					cmd := commandsByTool()[c.tool.Name]
					line = parityCommandOf(t, cmd.group, cmd.cmd, c.tool, args).tree
				}
				_, answer, _ = runCLI(t, c.stdin, append([]string{"--json", "--yes"}, line...)...)
			} else {
				flagJSON, flagDryRun, flagYes = false, false, false
				a := copyArgs(args)
				a["confirmed"] = true
				tl, _ := newRegistry().Lookup(c.tool.Name)
				if tl.Decl.Embedded {
					text, _ := tl.Handler(t.Context(), args)
					id, _ := parseObject(text)["preview_id"].(string)
					if id == "" || len(intentFiles(w.dir)) > 0 {
						t.Fatalf("%s: expected a preview ID without an intent", key)
					}
					a["preview_id"] = id
				}
				if tl.Decl.BindsPreview() {
					refusal, failed := tl.Handler(context.Background(), copyArgs(a))
					seen.mu.Lock()
					wrote := seen.seen
					seen.mu.Unlock()
					if !failed || parseObject(refusal)["reason"] != "CONFIRMATION_REQUIRED" || wrote || len(intentFiles(w.dir)) != 0 {
						t.Fatalf("%s: expected refusal without a session, no write or intent: %s", key, clipLine(refusal))
					}
				}
				answer, _ = callWithApproval(tl, context.Background(), a)
			}
			done()
			seen.mu.Lock()
			wrote, files := seen.seen, seen.files
			seen.mu.Unlock()
			if (c.tool.Decl.Embedded || c.tool.Decl.BindsPreview()) && !wrote {
				note(key, "%s: no write after consent: %s", surface, clipLine(answer))
			}
			if c.tool.Decl.Embedded && c.tool.Decl.Op.MutationKind == "delete" {
				left, err := intent.ReadRecords(intent.Dir(w.dir), nil)
				if err != nil || len(left) != 1 || parseObject(answer)["status"] != "deletion_requested" ||
					left[0].Tool != c.tool.Name || left[0].ProjectID != pvProject || left[0].Surface != surface ||
					!left[0].Sent || !left[0].Ended || left[0].InFlight() || files[filepath.Join(intent.Dir(w.dir), left[0].ID+".json")] == "" {
					note(key, "%s: expected the sent receipt to stay open for review: %d receipts, error %v", surface, len(left), err)
				}
			} else if left := intentFiles(w.dir); len(left) > 0 {
				note(key, "%s: the call answered, and the intent is still there: %v", surface, left)
				for _, p := range left {
					_ = os.Remove(p)
				}
			}
			forgetRun(w)
			if !wrote {
				continue // nothing reached the cloud: nothing to leave behind
			}
			checked++
			if len(files) == 0 {
				note(key, "%s: the cloud got the first write, and no intent was in the directory of the state", surface)
				continue
			}
			for p, body := range files {
				var rec intent.Intent
				if err := json.Unmarshal([]byte(body), &rec); err != nil {
					note(key, "%s: %s is not an intent: %v", surface, filepath.Base(p), err)
					continue
				}
				if rec.Tool != c.tool.Name {
					note(key, "%s: the intent names the tool %q", surface, rec.Tool)
				}
				if rec.PID != os.Getpid() {
					note(key, "%s: the intent names the process %d, not this one", surface, rec.PID)
				}
				if rec.Surface != surface {
					note(key, "%s: the intent names the surface %q", surface, rec.Surface)
				}
				// The id of the resource a call on an existing one names
				// (Target, «Риск», conclusion 46, condition 2: no secret) and
				// the declared name argument are where to look.
				named := map[string]bool{rec.Name: true}
				if _, id, ok := strings.Cut(rec.Target, "="); ok {
					named[id] = true
				}
				said := intentSays(t, body)
				for _, v := range argValues(args) {
					if named[v] {
						continue
					}
					// The fields and the whole record are named: the
					// world's values are no secrets, and a case that
					// comes once must not stay a guess.
					if in := fieldsHolding(said, v); len(in) > 0 {
						note(key, "%s: the intent holds the value of an argument (%d characters) in %v; the record: %s", surface, len(v), in, body)
					}
				}
			}
		}
	}
	// Refused before consent: the preview of every such call, no file.
	for _, c := range cases {
		if !c.tool.Mutating || !tools.NeedsConsent(c.tool, c.args) || c.setup != nil {
			continue
		}
		newProcess()
		flagJSON, flagDryRun, flagYes = false, false, false
		tl, _ := newRegistry().Lookup(c.tool.Name)
		tl.Handler(context.Background(), copyArgs(c.args))
		if left := intentFiles(w.dir); len(left) > 0 {
			note(c.path, "the preview, without consent, left an intent: %v", left)
			for _, p := range left {
				_ = os.Remove(p)
			}
		}
	}
	t.Logf("%d consented calls that wrote to the cloud checked", checked)
	if checked < 10 {
		t.Fatalf("%d consented calls reached the cloud: the test proves little", checked)
	}
	keys := make([]string, 0, len(found))
	for k := range found {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		for _, m := range found[k] {
			t.Errorf("%s: %s", k, m)
		}
	}
}
