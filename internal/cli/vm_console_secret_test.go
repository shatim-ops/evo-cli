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
	"slices"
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
	bodies       map[string][]byte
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
	if b, ok := c.bodies[form]; ok {
		return b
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

type consoleFieldForms struct {
	field string
	forms []string
}

func compileConsoleForms(fields []string) []consoleFieldForms {
	out := make([]consoleFieldForms, len(fields))
	for i, f := range fields {
		raw := secretForms(consoleMark(f))
		uniq := make([]string, 0, len(raw))
		for _, form := range raw {
			if !slices.Contains(uniq, form) {
				uniq = append(uniq, form)
			}
		}
		out[i] = consoleFieldForms{field: f, forms: uniq}
	}
	return out
}

func consoleLeaksCompiled(text string, compiled []consoleFieldForms) []string {
	var out []string
	for _, cf := range compiled {
		for _, form := range cf.forms {
			if strings.Contains(text, form) {
				out = append(out, cf.field)
				break
			}
		}
	}
	return out
}

// consoleLeaks names the marks in text.
func consoleLeaks(text string, fields []string) []string {
	return consoleLeaksCompiled(text, compileConsoleForms(fields))
}

// consoleScan walks every file under root and reports each that holds a
// mark. Append-only logs (answers.jsonl, journal.jsonl, dated history/*.jsonl)
// are read by seeking to the newly appended tail with a consoleMargin
// overlap instead of re-reading from byte 0 on every call. Rewritten journals
// (live.jsonl, stray.jsonl) and every other file — including .evo/plans and
// .evo/stack-jobs — are read whole on every walk so an in-place overwrite
// between walks is always caught.
type consoleScan struct {
	read     map[string]int64
	fields   []string
	compiled []consoleFieldForms
}

// isConsoleAppendOnly reports strictly append-only log/journal files that only
// grow during the test: answers.jsonl, legacy journal.jsonl, and dated history
// journal files (YYYY-MM-DD.jsonl). Rewritten journals (live.jsonl, stray.jsonl)
// are excluded because pruning replaces them atomically.
func isConsoleAppendOnly(path, name string) bool {
	if name == "answers.jsonl" || name == "journal.jsonl" {
		return true
	}
	return filepath.Base(filepath.Dir(path)) == "history" &&
		len(name) == len("2006-01-02.jsonl") && strings.HasSuffix(name, ".jsonl") && name[4] == '-' && name[7] == '-'
}

func readFrom(path string, offset int64) ([]byte, error) {
	if offset <= 0 {
		return os.ReadFile(path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return nil, err
	}
	return io.ReadAll(f)
}

// consoleMargin is read again before what a file grew by: a mark cut at
// the end of the last walk is read whole.
const consoleMargin = 4096

func (c *consoleScan) formsFor(fields []string) []consoleFieldForms {
	if !slices.Equal(c.fields, fields) {
		c.fields = slices.Clone(fields)
		c.compiled = compileConsoleForms(fields)
	}
	return c.compiled
}

func (c *consoleScan) in(root string, fields []string) (bad []string, files int, err error) {
	if c.read == nil {
		c.read = map[string]int64{}
	}
	compiled := c.formsFor(fields)
	walkErr := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		files++
		name := d.Name()
		info, err := d.Info()
		if err != nil {
			return err
		}
		size := info.Size()
		if size == 0 {
			// An empty file cannot hold a console mark.
			c.read[p] = 0
			return nil
		}
		if isConsoleAppendOnly(p, name) {
			last, had := c.read[p]
			from := int64(0)
			if had && size >= last {
				from = max(0, last-consoleMargin)
			}
			b, err := readFrom(p, from)
			if err != nil {
				return err
			}
			c.read[p] = from + int64(len(b))
			if l := consoleLeaksCompiled(string(b), compiled); len(l) > 0 {
				rel, _ := filepath.Rel(root, p)
				bad = append(bad, fmt.Sprintf("file %s holds %v", rel, l))
			}
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if l := consoleLeaksCompiled(string(b), compiled); len(l) > 0 {
			rel, _ := filepath.Rel(root, p)
			bad = append(bad, fmt.Sprintf("file %s holds %v", rel, l))
		}
		return nil
	})
	return bad, files, walkErr
}

// full walks every file under root and scans every byte from offset 0.
func (c *consoleScan) full(root string, fields []string) (bad []string, files int, err error) {
	compiled := c.formsFor(fields)
	walkErr := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		files++
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if l := consoleLeaksCompiled(string(b), compiled); len(l) > 0 {
			rel, _ := filepath.Rel(root, p)
			bad = append(bad, fmt.Sprintf("file %s holds %v", rel, l))
		}
		return nil
	})
	return bad, files, walkErr
}

func TestSecrets_VMConsoleFieldsLeaveNoSurface(t *testing.T) {
	fields := consoleFieldsOfProvision(t)
	compiled := compileConsoleForms(fields)
	w, fake := withJSONWorld(t)
	pinStateDir(t)
	answers := filepath.Join(w.dir, "answers.jsonl")
	t.Setenv(httpretry.EnvRecordAnswers, answers)
	if code, out, errOut := runCLI(t, "", "diag", "on"); code != 0 {
		t.Fatalf("diag on: exit %d: %s%s", code, out, errOut)
	}

	world := &consoleWorld{base: w.rt, fields: fields, bodies: map[string][]byte{}}
	// A form that lost its marks would pass without testing anything.
	for _, form := range formNames() {
		body := refusalForms[form](world)
		if got := consoleLeaksCompiled(string(body), compiled); len(got) != len(fields) {
			t.Fatalf("refusal form %q carries the marks of %v, not of every field %v", form, got, fields)
		}
		world.bodies[form] = body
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
		// Shorten the 422 delete-retry poll window: destroy still hits and
		// retries 422 DELETE card and surfaces the refused body, without
		// spinning 50 ms on every 422 refusal form.
		e.Timings.DeletableWaitTimeout = 2 * time.Millisecond
		return e, nil
	}
	t.Cleanup(func() { toolEngine = prev })

	cases, _, bad := jsonCases(t)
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
			if l := consoleLeaksCompiled(text, compiled); len(l) > 0 {
				bad = append(bad, fmt.Sprintf("%s: %s holds the console fields %v: %s", name, what, l, clipLine(text)))
			}
		}
		files := func(after string) {
			b, n, err := scan.in(w.dir, fields)
			if err != nil {
				bad = append(bad, fmt.Sprintf("%s, after %s: walk %s: %v", name, after, w.dir, err))
			}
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

	// The journal and its copy, plus a full from-zero pass over every file.
	if code, out, errOut := runCLI(t, "", "diag", "export", "--out", "journal-copy.jsonl"); code != 0 {
		t.Errorf("diag export: exit %d: %s%s", code, out, errOut)
	}
	b, n, err := scan.full(w.dir, fields)
	if err != nil {
		bad = append(bad, fmt.Sprintf("final full walk %s: %v", w.dir, err))
	}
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
	if bad, _, err := scan.in(dir, fields); err != nil || len(bad) != 0 {
		t.Fatalf("clean files: bad=%v err=%v", bad, err)
	}
	// Cut by the last walk: half of the mark before it.
	write(journal, mark[:len(mark)/2], true)
	if bad, _, err := scan.in(dir, fields); err != nil || len(bad) != 0 {
		t.Fatalf("half a mark: bad=%v err=%v", bad, err)
	}
	write(journal, mark[len(mark)/2:]+"\n", true)
	if bad, _, err := scan.in(dir, fields); err != nil || len(bad) != 1 {
		t.Errorf("a mark cut by the last walk is not found: bad=%v err=%v", bad, err)
	}
	// Rewritten at the same size: read whole.
	write(state, `{"a":"`+mark[:5]+`"}`, false)
	if _, _, err := scan.in(dir, fields); err != nil {
		t.Fatalf("walk after state write: %v", err)
	}
	write(state, `{"a":"`+mark+`"}`, false)
	bad, _, err := scan.in(dir, fields)
	if err != nil {
		t.Fatalf("walk after state rewrite: %v", err)
	}
	found := false
	for _, b := range bad {
		found = found || strings.Contains(b, "state.json")
	}
	if !found {
		t.Errorf("a mark in a rewritten file is not found: %v", bad)
	}
	// History JSONL under history/: seek-based incremental read catches a cut mark.
	histDir := filepath.Join(dir, ".evo", "history")
	if err := os.MkdirAll(histDir, 0o700); err != nil {
		t.Fatal(err)
	}
	hist := filepath.Join(histDir, "2026-01-01.jsonl")
	write(hist, strings.Repeat("y", 3*consoleMargin), false)
	if bad, _, err := scan.in(histDir, fields); err != nil || len(bad) != 0 {
		t.Fatalf("clean history file: bad=%v err=%v", bad, err)
	}
	write(hist, mark[:len(mark)/2], true)
	if bad, _, err := scan.in(histDir, fields); err != nil || len(bad) != 0 {
		t.Fatalf("half a mark in history: bad=%v err=%v", bad, err)
	}
	write(hist, mark[len(mark)/2:]+"\n", true)
	if bad, _, err := scan.in(histDir, fields); err != nil || len(bad) != 1 {
		t.Errorf("a mark cut by the last walk in history is not found: bad=%v err=%v", bad, err)
	}
	if bad, _, err := scan.full(histDir, fields); err != nil || len(bad) != 1 {
		t.Errorf("full scan did not find mark in history: bad=%v err=%v", bad, err)
	}
}

// Temporary in-place overwrites inside .evo/plans and .evo/stack-jobs (which
// leave the parent directory's mtime unchanged and may later be overwritten
// back to clean content before the final full scan) MUST be caught on the
// intermediate walk, and walk/read errors must never be silently ignored.
func TestConsoleScan_CatchesInPlaceOverwriteInPlansAndStackJobs(t *testing.T) {
	fields := []string{"vnc_url"}
	mark := consoleMark("vnc_url")
	clean := `{"status":"clean","pad":"` + strings.Repeat("0", len(mark)) + `"}`
	dirty := `{"status":"clean","pad":"` + mark + `"}`

	for _, rel := range []string{
		filepath.Join(".evo", "plans", "plan-a.json"),
		filepath.Join(".evo", "stack-jobs", "stk-a.json"),
	} {
		t.Run(filepath.ToSlash(rel), func(t *testing.T) {
			root := t.TempDir()
			p := filepath.Join(root, rel)
			if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
				t.Fatal(err)
			}
			writeInPlace := func(content string) {
				t.Helper()
				f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := f.WriteString(content); err != nil {
					f.Close()
					t.Fatal(err)
				}
				if err := f.Close(); err != nil {
					t.Fatal(err)
				}
			}

			var scan consoleScan
			// 1. Clean content, first walk.
			writeInPlace(clean)
			if bad, n, err := scan.in(root, fields); err != nil || len(bad) != 0 || n != 1 {
				t.Fatalf("initial clean walk: bad=%v n=%d err=%v", bad, n, err)
			}
			// 2. Overwrite in-place with console mark (same size, parent dir mtime unchanged).
			writeInPlace(dirty)
			bad, n, err := scan.in(root, fields)
			if err != nil {
				t.Fatalf("intermediate walk error: %v", err)
			}
			if n != 1 || len(bad) != 1 || !strings.Contains(bad[0], rel) {
				t.Fatalf("intermediate walk missed in-place overwrite in %s: n=%d bad=%v", rel, n, bad)
			}
			// 3. Overwrite back to clean content before final full walk.
			writeInPlace(clean)
			if bad, n, err := scan.full(root, fields); err != nil || len(bad) != 0 || n != 1 {
				t.Fatalf("final clean full walk: bad=%v n=%d err=%v", bad, n, err)
			}
		})
	}

	t.Run("walk_error_not_ignored", func(t *testing.T) {
		var scan consoleScan
		missing := filepath.Join(t.TempDir(), "does-not-exist")
		if _, _, err := scan.in(missing, fields); err == nil {
			t.Fatal("scan.in ignored missing root error")
		}
		if _, _, err := scan.full(missing, fields); err == nil {
			t.Fatal("scan.full ignored missing root error")
		}
	})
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
	if bad, _, err := scan.in(dir, fields); err != nil || len(bad) != 0 {
		t.Fatalf("clean journals reported leaks: bad=%v err=%v", bad, err)
	}

	for _, name := range []string{"live.jsonl", "stray.jsonl"} {
		atomicReplace(filepath.Join(dir, name), leakLine)
	}
	bad, _, err := scan.in(dir, fields)
	if err != nil {
		t.Fatalf("scan after atomic replace failed: %v", err)
	}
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
	if walkBad, _, err := scan.in(missing, fields); err == nil && len(walkBad) == 0 {
		t.Errorf("expected WalkDir error for %s, got none", missing)
	}
}
