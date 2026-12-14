// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

// The console of a VM leaves evo nowhere (D110, variant (a); brief
// docs/internal/briefs/vm-console.md §5 and §5.2; «Риск», conclusions 229
// and 240). The world puts a mark into every console field of every answer
// of the VM paths of the compute adapter — the card, an item of the list,
// the answer of PUT, the answer of a create — and into the body of a
// refusal of those paths; every tool of the parity world runs, as its
// command (--json and the human output) and as its tool (the preview and
// the confirmed call); no mark is in what they print or answer, nor in a
// file under the home: the state, the records of the calls, the journal,
// its copy by evo diag export, the file of EVO_RECORD_ANSWERS. The fields
// are the one list of provision (consoleFields): a field added there is
// served here with no change of this test.

// vmPathTools are the tools whose calls go along the VM paths of the
// compute adapter in the parity world (brief §5.2: the list follows the
// paths, not the class of the tool). A tool that reaches a VM path and is
// not here fails TestSecrets_VMConsoleFieldsLeaveNoSurface, and so does a
// tool here that no longer reaches one.
var vmPathTools = map[string]bool{
	"vm_console":    true,
	"backup_create": true,
	"deploy":        true,
	"deploy_apply":  true,
	"deploy_plan":   true,
	"destroy":       true,
	"disk_attach":   true,
	"disk_detach":   true,
	"fip_attach":    true,
	"logs":          true,
	"provision":     true,
	"status":        true,
	"tg_create":     true,
	"vm_get":        true,
	"vm_list":       true,
	"vm_reboot":     true,
	"vm_resize":     true,
	"vm_start":      true,
	"vm_stop":       true,
}

// consoleFieldsOfProvision reads the list of console fields from the
// source of package provision: the one point the brief names (§5, item 4),
// declared outside its tests.
func consoleFieldsOfProvision(t *testing.T) []string {
	t.Helper()
	dir := filepath.Join("..", "provision")
	fset := token.NewFileSet()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var fields []string
	var where []string
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			vs, ok := n.(*ast.ValueSpec)
			if !ok || len(vs.Names) != 1 || vs.Names[0].Name != "consoleFields" || len(vs.Values) != 1 {
				return true
			}
			where = append(where, name)
			lit, ok := vs.Values[0].(*ast.CompositeLit)
			if !ok {
				t.Fatalf("provision/%s: consoleFields is not a literal list", name)
			}
			for _, el := range lit.Elts {
				b, ok := el.(*ast.BasicLit)
				if !ok || b.Kind != token.STRING {
					t.Fatalf("provision/%s: an element of consoleFields is not a string literal", name)
				}
				s, _ := strconv.Unquote(b.Value)
				fields = append(fields, s)
			}
			return false
		})
	}
	if len(where) != 1 || len(fields) == 0 {
		t.Fatalf("consoleFields is declared in %d files of package provision outside its tests (%v), with %d fields: the list of the console fields of a VM is one point of provision (brief vm-console.md §5, item 4)", len(where), where, len(fields))
	}
	return fields
}

// consoleMark is the mark of a console field: letters, digits and
// underscores only, so that no escaping of JSON, a URL or a shell changes
// it.
func consoleMark(field string) string { return "CONSOLEMARK7f2e_" + field }

// vmPath is a VM path of the compute adapter: the list and a create
// (/vms), a VM (/vms/{id}) and its actions (/vms/{id}/…).
var vmPath = regexp.MustCompile(`^/api/v1(\.1)?/vms(/|$)`)

// consoleWorld serves the console fields with marks on the VM paths: in
// the answers of the world (refuse 0) or in a refusal of status refuse —
// of every call, or of the writes only (refuseWrites), so that a write
// whose reads come first is refused too. It counts, per case, which paths
// it served marked. form names the shape of the body of a refusal and of
// a create of an unknown shape (refusalForms).
type consoleWorld struct {
	base         http.RoundTripper
	fields       []string
	mu           sync.Mutex
	refuse       int
	refuseWrites bool
	form         string
	// served are the paths served marked since the last take, as
	// "GET card", "GET list", "PUT card", "POST create", "<status> …".
	served map[string]bool
	// ever is every kind served in the test.
	ever map[string]bool
}

func (c *consoleWorld) consoleObject() map[string]any {
	o := map[string]any{}
	for _, f := range c.fields {
		o[f] = "https://console.example/" + consoleMark(f) + "?token=" + consoleMark(f)
	}
	return o
}

// refusalForms are the shapes a body evo puts into an error unparsed may
// give the console fields: JSON as a service gives it; JSON escaped into a
// string up to past the depth a hider might stop at (#1945); a JSON key
// followed by escaped whitespace before its colon (#1946); field=value and
// field: value outside JSON (release plan, «Процесс · 1.9 (5)»).
var refusalForms = map[string]func(c *consoleWorld) []byte{
	"json":                      func(c *consoleWorld) []byte { return c.refusalJSON() },
	"escaped once":              func(c *consoleWorld) []byte { return c.escaped(1) },
	"escaped 7 times":           func(c *consoleWorld) []byte { return c.escaped(7) },
	"escaped 8 times":           func(c *consoleWorld) []byte { return c.escaped(8) },
	"escaped 9 times":           func(c *consoleWorld) []byte { return c.escaped(9) },
	"escaped LF before colon":   func(c *consoleWorld) []byte { return c.spacedKeys("\n") },
	"escaped CR before colon":   func(c *consoleWorld) []byte { return c.spacedKeys("\r") },
	"escaped TAB before colon":  func(c *consoleWorld) []byte { return c.spacedKeys("\t") },
	"field=value outside JSON":  func(c *consoleWorld) []byte { return c.plain("=") },
	"field: value outside JSON": func(c *consoleWorld) []byte { return c.plain(": ") },
}

// refusalJSON is the refusal as a service of the platform could give it:
// the fields at its top and inside the VM it names.
func (c *consoleWorld) refusalJSON() []byte {
	body := c.consoleObject()
	body["message"] = "refused"
	body["vm"] = c.consoleObject()
	b, _ := json.Marshal(body)
	return b
}

// escaped is the refusal JSON escaped into a string depth times.
func (c *consoleWorld) escaped(depth int) []byte {
	s := string(c.refusalJSON())
	for d := 0; d < depth; d++ {
		b, _ := json.Marshal(s)
		s = `{"nested":` + string(b) + `}`
	}
	return []byte(s)
}

// spacedKeys is a JSON object of the fields, each key followed by space
// (a whitespace character) before its colon, escaped once into a string.
func (c *consoleWorld) spacedKeys(space string) []byte {
	var kv []string
	for _, f := range c.fields {
		kv = append(kv, `"`+f+`"`+space+`:"`+consoleMark(f)+`"`)
	}
	b, _ := json.Marshal(map[string]string{"message": "{" + strings.Join(kv, ",") + `,"detail":"keep"}`})
	return b
}

// plain is the fields as text, field<sep>value.
func (c *consoleWorld) plain(sep string) []byte {
	var kv []string
	for _, f := range c.fields {
		kv = append(kv, f+sep+consoleMark(f))
	}
	return []byte("refused: " + strings.Join(kv, " "))
}

// formNames are the keys of refusalForms, sorted.
func formNames() []string {
	var out []string
	for k := range refusalForms {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func (c *consoleWorld) body() []byte {
	c.mu.Lock()
	form := c.form
	c.mu.Unlock()
	if form == "" {
		form = "json"
	}
	return refusalForms[form](c)
}

func (c *consoleWorld) take() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for k := range c.served {
		out = append(out, k)
	}
	c.served = nil
	sort.Strings(out)
	return out
}

func (c *consoleWorld) note(kind string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.served == nil {
		c.served = map[string]bool{}
	}
	if c.ever == nil {
		c.ever = map[string]bool{}
	}
	c.served[kind], c.ever[kind] = true, true
}

// kindOf names the VM path of r.
func kindOf(r *http.Request) string {
	p := strings.TrimSuffix(r.URL.Path, "/")
	switch rest := vmPath.ReplaceAllString(p, ""); {
	case rest == "" && r.Method == http.MethodPost:
		return "POST create " + p
	case rest == "":
		return r.Method + " list"
	case !strings.Contains(rest, "/"):
		return r.Method + " card"
	default:
		return r.Method + " action"
	}
}

func (c *consoleWorld) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host != "compute.api.cloud.ru" || !vmPath.MatchString(r.URL.Path) {
		return c.base.RoundTrip(r)
	}
	kind := kindOf(r)
	c.mu.Lock()
	refuse := c.refuse
	if c.refuseWrites && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		refuse = 0
	}
	c.mu.Unlock()
	if refuse != 0 {
		c.note(fmt.Sprintf("%d %s", refuse, kind))
		return answerWith(refuse, c.body()), nil
	}
	if kind == "GET list" {
		// The list of the project: the VM of parityCloud, read through the
		// adapter here (consoleCloud).
		b, _ := json.Marshal(map[string]any{"items": []any{c.marked(map[string]any{"id": parityVM, "name": "web", "state": "running"})}, "total": 1})
		c.note(kind)
		return answerWith(http.StatusOK, b), nil
	}
	resp, err := c.base.RoundTrip(r)
	if err != nil || resp == nil || resp.Body == nil {
		return resp, err
	}
	b, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		return nil, err
	}
	var v any
	if len(bytes.TrimSpace(b)) == 0 || json.Unmarshal(b, &v) != nil {
		resp.Body = io.NopCloser(bytes.NewReader(b))
		return resp, nil
	}
	n := 0
	switch x := v.(type) {
	case map[string]any:
		if items, ok := x["items"].([]any); ok {
			for _, it := range items {
				if o, ok := it.(map[string]any); ok {
					c.marked(o)
					n++
				}
			}
		} else if _, ok := x["id"]; ok {
			c.marked(x)
			n++
		}
	case []any:
		for _, it := range x {
			if o, ok := it.(map[string]any); ok {
				c.marked(o)
				n++
			}
		}
	}
	if n > 0 {
		c.note(kind)
	}
	nb, _ := json.Marshal(v)
	resp.Body = io.NopCloser(bytes.NewReader(nb))
	resp.ContentLength = int64(len(nb))
	resp.Header.Del("Content-Length")
	return resp, nil
}

// marked is o with the console fields.
func (c *consoleWorld) marked(o map[string]any) map[string]any {
	for k, v := range c.consoleObject() {
		o[k] = v
	}
	return o
}

func answerWith(status int, body []byte) *http.Response {
	w := httptest.NewRecorder()
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Retry-After", "0")
	w.WriteHeader(status)
	_, _ = w.Write(body)
	return w.Result()
}

// consoleCloud is the cloud of the JSON world with the list of VMs read
// through the adapter: parityCloud answers it from Go, and an item of the
// list would never carry the fields.
type consoleCloud struct{ jsonCloud }

func (c consoleCloud) ListVMsInProject(ctx context.Context, project string) ([]*provision.VM, error) {
	if c.fake.gone() {
		return nil, nil
	}
	return c.parityCloud.previewCloud.CloudAPI.ListVMsInProject(ctx, project)
}

// consoleMarkForms precomputes every secret spelling for each field mark.
func consoleMarkForms(fields []string) [][]string {
	out := make([][]string, len(fields))
	for i, f := range fields {
		out[i] = secretForms(consoleMark(f))
	}
	return out
}

// consoleLeaksWithForms names the marks in text using precomputed spellings.
func consoleLeaksWithForms(text string, fields []string, forms [][]string) []string {
	var out []string
	for i, f := range fields {
		for _, form := range forms[i] {
			if strings.Contains(text, form) {
				out = append(out, f)
				break
			}
		}
	}
	return out
}

// consoleLeaks names the marks in text.
func consoleLeaks(text string, fields []string) []string {
	return consoleLeaksWithForms(text, fields, consoleMarkForms(fields))
}

// consoleScan walks every file under root and reports each that holds a
// mark. The record of the answers and the journal only grow, and the walk
// follows every call of the test (some 2000): of those it reads what came
// since its last walk, with a margin longer than any form of a mark, not
// the whole file again — read whole each time, the two files of hundreds
// of KB made the walks the most of the test's two minutes and pushed
// internal/cli past its limit on macOS (17.11, push run 6283). Any other
// file — rewritten, not grown — is read whole whenever it is new, changed,
// or recently touched (within filesystem mtime granularity).
type consoleFileState struct {
	size    int64
	modTime time.Time
	info    os.FileInfo
}

type consoleScan struct{ read map[string]consoleFileState }

// isConsoleAppendOnly reports strictly append-only log/journal files that only
// grow during the test: answers.jsonl, legacy journal.jsonl, and dated history
// journal files (YYYY-MM-DD.jsonl). Rewritten journals (live.jsonl, stray.jsonl)
// are excluded because pruning replaces them atomically.
func isConsoleAppendOnly(name string) bool {
	return name == "answers.jsonl" || name == "journal.jsonl" ||
		(len(name) == len("2006-01-02.jsonl") && strings.HasSuffix(name, ".jsonl") && name[4] == '-' && name[7] == '-')
}

// isConsoleRewrittenJournal reports history journals that pruning atomically
// rewrites (live.jsonl, stray.jsonl): they must always be read in full.
func isConsoleRewrittenJournal(name string) bool {
	return name == "live.jsonl" || name == "stray.jsonl"
}

// consoleMargin is read again before what a file grew by: a mark cut at
// the end of the last walk is read whole.
const consoleMargin = 4096

func (c *consoleScan) in(root string, fields []string) (bad []string, files int) {
	if c.read == nil {
		c.read = map[string]consoleFileState{}
	}
	now := time.Now()
	forms := consoleMarkForms(fields)
	walkErr := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			rel, relErr := filepath.Rel(root, p)
			if relErr != nil {
				rel = p
			}
			bad = append(bad, fmt.Sprintf("walk %s: %v", rel, err))
			return nil
		}
		if d.IsDir() {
			return nil
		}
		files++
		info, infoErr := d.Info()
		if infoErr != nil {
			return infoErr
		}
		size := info.Size()
		modTime := info.ModTime()
		prev, seen := c.read[p]
		sameFile := seen && prev.info != nil && os.SameFile(prev.info, info)
		var b []byte
		if isConsoleAppendOnly(d.Name()) {
			if sameFile && size == prev.size {
				return nil
			}
			f, err := os.Open(p)
			if err != nil {
				return err
			}
			from := int64(0)
			if sameFile && size > prev.size {
				from = max(0, prev.size-consoleMargin)
				if _, err := f.Seek(from, io.SeekStart); err != nil {
					_ = f.Close()
					return err
				}
			}
			b, err = io.ReadAll(f)
			_ = f.Close()
			if err != nil {
				return err
			}
			c.read[p] = consoleFileState{size: from + int64(len(b)), modTime: modTime, info: info}
		} else {
			if !isConsoleRewrittenJournal(d.Name()) && sameFile && size == prev.size && modTime.Equal(prev.modTime) && now.Sub(modTime) > 2*time.Second {
				return nil
			}
			b, err = os.ReadFile(p)
			if err != nil {
				return err
			}
			c.read[p] = consoleFileState{size: int64(len(b)), modTime: modTime, info: info}
		}
		if l := consoleLeaksWithForms(string(b), fields, forms); len(l) > 0 {
			rel, _ := filepath.Rel(root, p)
			bad = append(bad, fmt.Sprintf("file %s holds %v", rel, l))
		}
		return nil
	})
	if walkErr != nil {
		bad = append(bad, fmt.Sprintf("walk %s: %v", root, walkErr))
	}
	return bad, files
}

func TestSecrets_VMConsoleFieldsLeaveNoSurface(t *testing.T) {
	fields := consoleFieldsOfProvision(t)
	w, fake := withJSONWorld(t)
	answers := filepath.Join(w.dir, "answers.jsonl")
	t.Setenv(httpretry.EnvRecordAnswers, answers)
	if code, out, errOut := runCLI(t, "", "diag", "on"); code != 0 {
		t.Fatalf("diag on: exit %d: %s%s", code, out, errOut)
	}

	world := &consoleWorld{base: w.rt, fields: fields}
	// A form that lost its marks would pass without testing anything.
	for _, form := range formNames() {
		if got := consoleLeaks(string(refusalForms[form](world)), fields); len(got) != len(fields) {
			t.Fatalf("refusal form %q carries the marks of %v, not of every field %v", form, got, fields)
		}
	}
	oldBase := httpretry.DefaultBase
	httpretry.DefaultBase = world
	t.Cleanup(func() { httpretry.DefaultBase = oldBase })
	prev := toolEngine
	toolEngine = func(o map[string]any) (*engine.Engine, error) {
		e, err := prev(o)
		if err != nil {
			return nil, err
		}
		jc := e.Cloud.(jsonCloud)
		// The compute client of production: its transport records the
		// answers (EVO_RECORD_ANSWERS) and goes through the world.
		a := provision.NewCloudRuAdapter(&http.Client{Transport: httpretry.UserAgent(nil)}, "")
		a.SetToken("fake-token")
		a.Backoff = time.Microsecond
		jc.parityCloud.previewCloud.CloudAPI = a
		e.Cloud = consoleCloud{jc}
		return e, nil
	}
	t.Cleanup(func() { toolEngine = prev })

	cases, _, bad := jsonCases(t)
	forms := consoleMarkForms(fields)
	var scan consoleScan
	reached := map[string]bool{}
	walked := 0
	run := func(c jsonCase, mode string) {
		name := c.path
		if c.state != "" {
			name += " (" + c.state + ")"
		}
		name += ", " + mode
		check := func(what, text string) {
			if l := consoleLeaksWithForms(text, fields, forms); len(l) > 0 {
				bad = append(bad, fmt.Sprintf("%s: %s holds the console fields %v: %s", name, what, l, clipLine(text)))
			}
		}
		files := func(after string) {
			b, n := scan.in(w.dir, fields)
			walked = n
			for _, x := range b {
				bad = append(bad, name+", after "+after+": "+x)
			}
		}
		prepare := func() (map[string]any, func()) {
			args := copyArgs(c.args)
			if c.setup == nil {
				return args, func() {}
			}
			extra, done := c.setup(t, w)
			for k, v := range extra {
				args[k] = v
			}
			return args, done
		}
		line := func(args map[string]any) []string {
			if c.line != nil {
				return c.line
			}
			cmd := commandsByTool()[c.tool.Name]
			return parityCommandOf(t, cmd.group, cmd.cmd, c.tool, args).tree
		}
		var served []string
		for _, surface := range []string{"command --json", "command", "tool preview", "tool"} {
			args, done := prepare()
			fake.reset()
			newProcess()
			switch surface {
			case "command --json", "command":
				flags := []string{"--yes"}
				if surface == "command --json" {
					flags = append([]string{"--json"}, flags...)
				}
				_, out, errOut := runCLI(t, c.stdin, append(flags, line(args)...)...)
				check(surface+" stdout", out)
				check(surface+" stderr", errOut)
			default:
				if surface == "tool" {
					args["confirmed"] = true
				}
				flagJSON, flagDryRun, flagYes = false, false, false
				tl, _ := newRegistry().Lookup(c.tool.Name)
				text, _ := tl.Handler(context.Background(), args)
				check(surface+" answer", text)
			}
			served = append(served, world.take()...)
			files(surface)
			done()
			forgetRun(w)
		}
		if len(served) > 0 {
			reached[c.tool.Name] = true
		}
	}
	for _, c := range cases {
		run(c, "answers")
	}
	refusals := []struct {
		status int
		writes bool
		form   string
	}{
		{http.StatusForbidden, false, "json"}, {http.StatusUnprocessableEntity, false, "json"}, {http.StatusInternalServerError, false, "json"},
		{http.StatusForbidden, true, "json"}, {http.StatusUnprocessableEntity, true, "json"},
	}
	// Every other form, on a refusal of every call: the reads and the writes
	// of each tool reach the same unparsed body.
	for _, form := range formNames() {
		if form != "json" {
			refusals = append(refusals, struct {
				status int
				writes bool
				form   string
			}{http.StatusUnprocessableEntity, false, form})
		}
	}
	for _, f := range refusals {
		world.mu.Lock()
		world.refuse, world.refuseWrites, world.form = f.status, f.writes, f.form
		world.mu.Unlock()
		mode := fmt.Sprintf("refused %d, %s", f.status, f.form)
		if f.writes {
			mode += ", on writes"
		}
		for _, c := range cases {
			if vmPathTools[c.tool.Name] {
				run(c, mode)
			}
		}
	}
	world.mu.Lock()
	world.refuse, world.refuseWrites = 0, false
	world.mu.Unlock()

	// A create whose answer evo does not know: its body goes to the error.
	world.base = createOfUnknownShape{world.base, world}
	for _, form := range formNames() {
		world.mu.Lock()
		world.form = form
		world.mu.Unlock()
		for _, c := range cases {
			if c.tool.Name == "provision" && c.state == "" {
				run(c, "create of an unknown shape, "+form)
			}
		}
	}

	// The journal and its copy; force a full re-read of every non-append-only
	// file at the end so nothing can slip past mtime checks.
	if code, out, errOut := runCLI(t, "", "diag", "export", "--out", "journal-copy.jsonl"); code != 0 {
		t.Errorf("diag export: exit %d: %s%s", code, out, errOut)
	}
	for p := range scan.read {
		if !isConsoleAppendOnly(filepath.Base(p)) {
			delete(scan.read, p)
		}
	}
	b, n := scan.in(w.dir, fields)
	bad = append(bad, b...)

	// The walk saw what it walks.
	for _, f := range []string{answers, filepath.Join(w.dir, "journal-copy.jsonl")} {
		if st, err := os.Stat(f); err != nil || st.Size() == 0 {
			bad = append(bad, fmt.Sprintf("%s is empty or missing (%v): the walk sees nothing there", filepath.Base(f), err))
		}
	}
	for _, kind := range []string{"GET card", "GET list", "PUT card", "POST create /api/v1.1/vms",
		"403 GET card", "422 GET card", "500 GET card", "403 GET list", "403 PUT card", "422 PUT card",
		"403 POST create /api/v1.1/vms", "422 POST create /api/v1.1/vms", "422 POST action", "422 DELETE card", "201 POST create /api/v1.1/vms"} {
		if !world.ever[kind] {
			bad = append(bad, "no call was served the console fields on "+kind+": the world does not reach that path (brief vm-console.md §5.2)")
		}
	}
	for name := range reached {
		if !vmPathTools[name] {
			bad = append(bad, name+": its calls reach a VM path of the compute adapter, but it is not in vmPathTools")
		}
	}
	for name := range vmPathTools {
		if !reached[name] {
			bad = append(bad, name+": in vmPathTools, but no call of it reaches a VM path: drop it, or give the world what it needs")
		}
	}
	var kinds []string
	for k := range world.ever {
		kinds = append(kinds, k)
	}
	sort.Strings(kinds)
	t.Logf("console fields: %v; tools on VM paths: %d; paths served: %s; files walked: %d (%d at the end)", fields, len(reached), strings.Join(kinds, ", "), walked, n)
	if len(bad) > 0 {
		sort.Strings(bad)
		t.Fatal(strings.Join(bad, "\n"))
	}
}

// createOfUnknownShape answers a create of a VM 201 with a body evo does
// not read as a VM: CreateVM puts it into its error (brief §5.1).
type createOfUnknownShape struct {
	base  http.RoundTripper
	world *consoleWorld
}

func (c createOfUnknownShape) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host == "compute.api.cloud.ru" && r.Method == http.MethodPost && vmPath.MatchString(r.URL.Path) && kindOf(r) != "POST action" {
		c.world.note("201 " + kindOf(r))
		return answerWith(http.StatusCreated, c.world.body()), nil
	}
	return c.base.RoundTrip(r)
}

// consoleScan reads of a file that only grows what came since its last
// walk, and still finds a mark written later, one cut by the last walk,
// and one in a file rewritten instead of grown.
func TestConsoleScan_FindsWhatCameSinceTheLastWalk(t *testing.T) {
	dir := t.TempDir()
	fields := []string{"url"}
	mark := consoleMark("url")
	journal := filepath.Join(dir, "journal.jsonl")
	state := filepath.Join(dir, "state.json")
	write := func(p, text string, add bool) {
		t.Helper()
		flag := os.O_CREATE | os.O_WRONLY | os.O_TRUNC
		if add {
			flag = os.O_CREATE | os.O_WRONLY | os.O_APPEND
		}
		f, err := os.OpenFile(p, flag, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString(text); err != nil {
			t.Fatal(err)
		}
		f.Close()
	}
	var scan consoleScan
	write(journal, strings.Repeat("x", 3*consoleMargin), false)
	write(state, `{"a":"clean"}`, false)
	if bad, _ := scan.in(dir, fields); len(bad) != 0 {
		t.Fatalf("clean files: %v", bad)
	}
	// Cut by the last walk: half of the mark before it.
	write(journal, mark[:len(mark)/2], true)
	if bad, _ := scan.in(dir, fields); len(bad) != 0 {
		t.Fatalf("half a mark: %v", bad)
	}
	write(journal, mark[len(mark)/2:]+"\n", true)
	if bad, _ := scan.in(dir, fields); len(bad) != 1 {
		t.Errorf("a mark cut by the last walk is not found: %v", bad)
	}
	// Rewritten at the same size: read whole.
	write(state, `{"a":"`+mark[:5]+`"}`, false)
	scan.in(dir, fields)
	write(state, `{"a":"`+mark+`"}`, false)
	bad, _ := scan.in(dir, fields)
	found := false
	for _, b := range bad {
		found = found || strings.Contains(b, "state.json")
	}
	if !found {
		t.Errorf("a mark in a rewritten file is not found: %v", bad)
	}
}

// Rewritten journals (live.jsonl, stray.jsonl) are replaced atomically during
// pruning: consoleScan must always re-read them in full and catch a secret
// written at the same size and mtime, as well as report walk errors.
func TestConsoleScan_FindsSecretAfterAtomicJournalReplace(t *testing.T) {
	dir := t.TempDir()
	fields := []string{"url"}
	mark := consoleMark("url")
	oldTime := time.Now().Add(-10 * time.Second).Truncate(time.Second)

	atomicReplace := func(dst, content string) {
		t.Helper()
		tmp := dst + ".tmp"
		if err := os.WriteFile(tmp, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(tmp, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, dst); err != nil {
			t.Fatal(err)
		}
	}

	// Build a clean payload and a secret-bearing payload of the exact same byte
	// length, with a secret placed before the tail margin so an append-only
	// scanner would miss it completely.
	pad := strings.Repeat("x", 2*consoleMargin)
	cleanLine := `{"k":"` + strings.Repeat("a", len(mark)) + `","p":"` + pad + `"}` + "\n"
	leakLine := `{"k":"` + mark + `","p":"` + pad + `"}` + "\n"
	if len(cleanLine) != len(leakLine) {
		t.Fatalf("fixture size mismatch: clean=%d leak=%d", len(cleanLine), len(leakLine))
	}

	var scan consoleScan
	for _, name := range []string{"live.jsonl", "stray.jsonl"} {
		atomicReplace(filepath.Join(dir, name), cleanLine)
	}
	if bad, _ := scan.in(dir, fields); len(bad) != 0 {
		t.Fatalf("clean journals reported leaks: %v", bad)
	}

	for _, name := range []string{"live.jsonl", "stray.jsonl"} {
		atomicReplace(filepath.Join(dir, name), leakLine)
	}
	bad, _ := scan.in(dir, fields)
	for _, name := range []string{"live.jsonl", "stray.jsonl"} {
		found := false
		for _, msg := range bad {
			if strings.Contains(msg, name) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("secret after atomic replace of %s was not found: %v", name, bad)
		}
	}

	// WalkDir errors (e.g. missing root directory) must be reported, not ignored.
	missing := filepath.Join(dir, "does-not-exist")
	if walkBad, _ := scan.in(missing, fields); len(walkBad) == 0 {
		t.Errorf("expected WalkDir error for %s, got none", missing)
	}
}
