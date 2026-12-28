// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"github.com/shatim-ops/evo-cli/internal/auth"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/mcp"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

// roAnswer is what a server answered a tools/call: the tool's text and
// isError, or the message of a JSON-RPC error.
type roAnswer struct {
	text   string
	isErr  bool
	rpcErr string
}

// roRequest is the JSON-RPC body of one request.
func roRequest(method string, params any) []byte {
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	return b
}

// roDecode reads the answer of a tools/call (or the tools of a tools/list).
func roDecode(t *testing.T, raw []byte) (roAnswer, []string) {
	t.Helper()
	var resp struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
			Tools   []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("not a JSON-RPC answer: %s", clipLine(string(raw)))
	}
	var a roAnswer
	switch {
	case resp.Error != nil:
		a.rpcErr = resp.Error.Message
	case len(resp.Result.Content) > 0:
		a.text, a.isErr = resp.Result.Content[0].Text, resp.Result.IsError
	}
	var names []string
	for _, tl := range resp.Result.Tools {
		names = append(names, tl.Name)
	}
	return a, names
}

// roServers are the MCP servers of TestReadOnly_EveryTool on the engines of
// the fake world: without --read-only, and with it over stdio and HTTP.
type roServers struct {
	plain, ro *mcp.Server
	roHTTP    *httptest.Server
}

func newROServers(t *testing.T) roServers {
	t.Helper()
	factory := func(o map[string]any) (*engine.Engine, error) {
		if o == nil {
			o = map[string]any{}
		}
		return toolEngine(o)
	}
	newServer := func() *mcp.Server {
		s := mcp.New(factory, "test")
		declareStateDir(s)
		return s
	}
	ro := newServer()
	ro.SetReadOnly()
	behindHTTP := newServer()
	behindHTTP.SetReadOnly()
	h := mcp.NewHTTPHandler(behindHTTP, mcp.HTTPOptions{BearerToken: "parity-token"})
	ts := httptest.NewServer(h)
	t.Cleanup(func() {
		h.Close()
		ts.Close()
	})
	return roServers{plain: newServer(), ro: ro, roHTTP: ts}
}

func (r roServers) stdio(t *testing.T, s *mcp.Server, method string, params any) (roAnswer, []string) {
	t.Helper()
	flagJSON, flagDryRun, flagYes = false, false, false
	return roDecode(t, runStdio(t, s, roRequest(method, params)))
}

func (r roServers) http(t *testing.T, method string, params any) (roAnswer, []string) {
	t.Helper()
	flagJSON, flagDryRun, flagYes = false, false, false
	req, err := http.NewRequest(http.MethodPost, r.roHTTP.URL+"/mcp", bytes.NewReader(roRequest(method, params)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer parity-token")
	resp, err := r.roHTTP.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return roDecode(t, raw)
}

// stackID is the id of a job stack_plan saves: each call makes a new one.
var stackID = regexp.MustCompile(`stk-[0-9a-f]{6,}`)

// roSame is a text with what differs between two calls made the same:
// sameVolatile, and the id of a planned stack.
func roSame(s string) string { return stackID.ReplaceAllString(sameVolatile(s), "stk-…") }

// roStackPlanNext is the stack_plan answer of a --read-only server (ro) and
// of one without the flag (plain), each without next and message (its
// copy until 2.0): the read-only one says stack_apply needs another
// server, the other asks for consent (A9). why says what is not.
func roStackPlanNext(ro, plain string) (string, string, string) {
	r, p := parseObject(ro), parseObject(plain)
	if r == nil || p == nil {
		return ro, plain, ""
	}
	var why []string
	if next, _ := r["next"].(string); !strings.Contains(next, "--read-only") {
		why = append(why, "the read-only next does not name --read-only")
	}
	if next, _ := p["next"].(string); !strings.Contains(next, "explicit approval") || strings.Contains(next, "confirmed=true") {
		why = append(why, "next without --read-only must ask for explicit approval without confirmed=true")
	}
	for _, m := range []map[string]any{r, p} {
		if m["message"] != m["next"] {
			why = append(why, "message is not next")
		}
		delete(m, "next")
		delete(m, "message")
	}
	rb, _ := json.Marshal(r)
	pb, _ := json.Marshal(p)
	return string(rb), string(pb), strings.Join(why, "; ")
}

// roUnsavedPlan is the deploy_plan answer of a --read-only server (ro) and
// of one without the flag (plain), each without what saving the plan adds
// (break 1.2, B12-9): the read-only plan is the same plan, priced the same,
// with no plan_id or expires_at (no plan file, no deploy key is written)
// and a note that says why; next tells the user so. why says what is not.
func roUnsavedPlan(ro, plain string) (string, string, string) {
	r, p := parseObject(ro), parseObject(plain)
	if r == nil || p == nil {
		return ro, plain, ""
	}
	var why []string
	if _, ok := r["plan_id"]; ok {
		why = append(why, "the read-only plan has a plan_id")
	}
	if _, ok := r["expires_at"]; ok {
		why = append(why, "the read-only plan has expires_at")
	}
	if note, _ := r["note"].(string); !strings.Contains(note, "--read-only") {
		why = append(why, "no note of --read-only")
	}
	if id, _ := p["plan_id"].(string); id == "" {
		why = append(why, "the plan without --read-only has no plan_id: the case proves nothing")
	}
	for _, k := range []string{"plan_id", "expires_at", "note", "next"} {
		delete(r, k)
		delete(p, k)
	}
	rb, _ := json.Marshal(r)
	pb, _ := json.Marshal(p)
	return string(rb), string(pb), strings.Join(why, "; ")
}

// roRefused reports whether a answers the refusal of H11.
func roRefused(a roAnswer) bool {
	obj := parseObject(a.text)
	msg, _ := obj["error"].(string)
	return a.isErr && obj["reason"] == "USAGE" && strings.Contains(msg, "this server runs with --read-only")
}

// Q12 (spec.md §8): evo mcp --read-only, for every tool of the registry, in
// the fake world of TestParity_JSONEqualsTool, where every call with
// confirmed=true succeeds and every write is recorded. A tool every call of
// which needs consent (tools.AlwaysNeedsConsent) is not in tools/list, and
// a call of it — with confirmed=true or without — is refused before it
// reaches anything: no write, no preview, no secret. Any other tool answers
// as without the flag, over stdio and HTTP alike (H7 masking aside, and
// H10 over HTTP); k8s_kubectl and k8s_helm run their reads and refuse the
// rest. The gate of the handlers and tools.NeedsConsent are one decision:
// a call answers confirmation_required without the flag exactly when
// NeedsConsent says so.
func TestReadOnly_EveryTool(t *testing.T) {
	w, fake := withJSONWorld(t)
	srv := newROServers(t)
	takeWrites := func() []string {
		fake.reset()
		ws := w.rt.takeWrites()
		sort.Strings(ws)
		return ws
	}

	listOf := func(names []string) map[string]bool {
		out := map[string]bool{}
		for _, n := range names {
			out[n] = true
		}
		return out
	}
	_, stdioNames := srv.stdio(t, srv.ro, "tools/list", map[string]any{})
	_, httpNames := srv.http(t, "tools/list", map[string]any{})
	stdioList, httpList := listOf(stdioNames), listOf(httpNames)

	var bad, hidden, mixed []string
	for _, tl := range newRegistry().Tools() {
		args, ok := parityArgs[tl.Name]
		if !ok {
			bad = append(bad, tl.Name+": no entry in parityArgs")
			continue
		}
		always := tools.AlwaysNeedsConsent(tl)
		if stdioList[tl.Name] == always || httpList[tl.Name] != (!always && !tl.Decl.Embedded) {
			bad = append(bad, fmt.Sprintf("%s: listed over stdio %v, over HTTP %v; every call needs consent: %v",
				tl.Name, stdioList[tl.Name], httpList[tl.Name], always))
		}
		switch {
		case always:
			hidden = append(hidden, tl.Name)
		case tl.Mutating:
			mixed = append(mixed, tl.Name)
		}
		bad = append(bad, roCase(t, srv, w, tl, args, takeWrites)...)
	}

	// k8s_kubectl and k8s_helm stay for their reads; what changes the
	// cluster, or prints a credential, is refused.
	for _, c := range []struct {
		tool    string
		args    map[string]any
		refused string // "" runs as without the flag
	}{
		{"k8s_kubectl", map[string]any{"args": "get pods -A"}, ""},
		{"k8s_kubectl", map[string]any{"args": "delete pod web"}, "this server runs with --read-only"},
		{"k8s_kubectl", map[string]any{"args": "delete pod web", "confirmed": true}, "this server runs with --read-only"},
		{"k8s_kubectl", map[string]any{"args": "get pods -f https://example.com/x.yaml"}, "this server runs with --read-only"},
		{"k8s_kubectl", map[string]any{"args": "config view --raw"}, "on this --read-only server"},
		{"k8s_kubectl", map[string]any{"args": "get secret db -o yaml"}, "on this --read-only server"},
		{"k8s_kubectl", map[string]any{"args": "get secret db"}, ""},
		{"k8s_helm", map[string]any{"action": "list"}, ""},
		{"k8s_helm", map[string]any{"action": "install", "release": "web", "chart": "repo/web", "confirmed": true}, "this server runs with --read-only"},
		{"k8s_kubeconfig", map[string]any{}, "on this --read-only server"},
		{"k8s_kubeconfig", map[string]any{"embed_token": false}, ""},
	} {
		args := copyArgs(c.args)
		args["cluster_id"] = addonClusterID
		name := fmt.Sprintf("%s %v", c.tool, c.args)
		params := map[string]any{"name": c.tool, "arguments": args}
		takeWrites()
		plain, _ := srv.stdio(t, srv.plain, "tools/call", params)
		plainWrites := takeWrites()
		for _, surface := range []string{"stdio", "http"} {
			var a roAnswer
			if surface == "http" {
				a = first(srv.http(t, "tools/call", params))
			} else {
				a = first(srv.stdio(t, srv.ro, "tools/call", params))
			}
			writes := takeWrites()
			switch {
			case c.refused == "":
				if roSame(a.text) != roSame(plain.text) || a.isErr != plain.isErr {
					bad = append(bad, fmt.Sprintf("%s over %s: not the answer without --read-only:\n  ro:    %s\n  plain: %s", name, surface, clipLine(a.text), clipLine(plain.text)))
				}
			case !a.isErr || !strings.Contains(a.text, c.refused) || parseObject(a.text)["reason"] != "USAGE":
				bad = append(bad, fmt.Sprintf("%s over %s: not refused (%q): %s", name, surface, c.refused, clipLine(a.text)))
			}
			if c.refused != "" && len(writes) > 0 || c.refused == "" && strings.Join(writes, "|") != strings.Join(plainWrites, "|") {
				bad = append(bad, fmt.Sprintf("%s over %s: writes %v (without --read-only %v)", name, surface, writes, plainWrites))
			}
		}
	}

	// A running stack: stack_status reports it and does not advance it
	// (its steps would create resources on stack_apply's consent); without
	// the flag the same poll creates the next step.
	job := parityStackJob(t, "")
	job.Status = "running"
	if err := job.Save(); err != nil {
		t.Fatal(err)
	}
	params := map[string]any{"name": "stack_status", "arguments": map[string]any{"job_id": job.ID, "wait_seconds": float64(1)}}
	takeWrites()
	for surface, a := range map[string]roAnswer{
		"stdio": first(srv.stdio(t, srv.ro, "tools/call", params)),
		"http":  first(srv.http(t, "tools/call", params)),
	} {
		if note, _ := parseObject(a.text)["note"].(string); a.isErr || !strings.Contains(note, "--read-only") {
			bad = append(bad, "stack_status of a running stack over "+surface+": no note of --read-only: "+clipLine(a.text))
		}
	}
	if ws := takeWrites(); len(ws) > 0 {
		bad = append(bad, fmt.Sprintf("stack_status of a running stack advanced it with --read-only: %v", ws))
	}
	srv.stdio(t, srv.plain, "tools/call", params)
	if ws := takeWrites(); len(ws) == 0 {
		bad = append(bad, "stack_status without --read-only did not advance the running stack: the case above proves nothing")
	}

	sort.Strings(hidden)
	sort.Strings(mixed)
	t.Logf("read-only: %d tools of %d listed; hidden (%d): %s; listed with refused calls (%d): %s",
		len(stdioNames), len(newRegistry().Tools()), len(hidden), strings.Join(hidden, ", "), len(mixed), strings.Join(mixed, ", "))
	if len(bad) > 0 {
		t.Fatal(strings.Join(bad, "\n"))
	}
}

// first is the answer of a tools/call, without the tools of a tools/list.
func first(a roAnswer, _ []string) roAnswer { return a }

// roCase checks one tool with its arguments of parityArgs: without the
// flag, the call gates on confirmed exactly when tools.NeedsConsent says so,
// and with confirmed=true it goes past the gate; with the flag, a call that
// needs consent is refused with confirmed and without, writing nothing, and
// any other call answers, and reads, as without the flag.
func roCase(t *testing.T, srv roServers, w parityWorld, tl tools.Tool, args map[string]any, takeWrites func() []string) []string {
	t.Helper()
	var bad []string
	var deployToken string
	callWith := func(confirmed bool, extraArgs map[string]any, do func(params any) roAnswer) (roAnswer, []string) {
		a := copyArgs(args)
		teardown := func() {}
		if setup := paritySetup[tl.Name]; setup != nil {
			extra, done := setup(t, w)
			for k, v := range extra {
				a[k] = v
			}
			teardown = done
		}
		for k, v := range extraArgs {
			a[k] = v
		}
		if confirmed {
			a["confirmed"] = true
			if deployToken != "" {
				a["preview_token"] = deployToken
			}
		}
		takeWrites()
		ans := do(map[string]any{"name": tl.Name, "arguments": a})
		writes := takeWrites()
		teardown()
		return ans, writes
	}
	call := func(confirmed bool, do func(params any) roAnswer) (roAnswer, []string) {
		return callWith(confirmed, nil, do)
	}
	plainCall := func(params any) roAnswer { return first(srv.stdio(t, srv.plain, "tools/call", params)) }
	roStdio := func(params any) roAnswer { return first(srv.stdio(t, srv.ro, "tools/call", params)) }
	roHTTP := func(params any) roAnswer { return first(srv.http(t, "tools/call", params)) }

	needs := tools.NeedsConsent(tl, args)
	plain, plainWrites := call(false, plainCall)
	if tl.Name == "deploy" {
		deployToken, _ = parseObject(plain.text)["preview_token"].(string)
	}
	if gated := parseObject(plain.text)["status"] == "confirmation_required"; gated != needs {
		bad = append(bad, fmt.Sprintf("%s: without confirmed the handler gates: %v, tools.NeedsConsent: %v: %s", tl.Name, gated, needs, clipLine(plain.text)))
	}
	if !needs {
		for surface, do := range map[string]func(any) roAnswer{"stdio": roStdio, "http": roHTTP} {
			a, writes := call(false, do)
			want := plain.text
			if surface == "http" && tl.Decl.Embedded {
				if !a.isErr || !h18Refused(parseObject(a.text)) || len(writes) > 0 {
					bad = append(bad, tl.Name+": expected H18 refusal without writes over HTTP: "+clipLine(a.text))
				}
				continue
			}
			if surface == "http" && tl.Name == "doctor" {
				continue // H10: doctor is disabled over HTTP, --read-only or not
			}
			got := parseObject(a.text)
			if _, masked := got["redacted"]; masked {
				// H7 on a --read-only server: the masked fields are the
				// only difference.
				unmasked, why := unmaskHTTP(got, parseObject(plain.text))
				if why != "" {
					bad = append(bad, tl.Name+" over "+surface+": "+why)
				}
				b, _ := json.Marshal(unmasked)
				p, _ := json.Marshal(parseObject(plain.text))
				a.text, want = string(b), string(p)
			}
			if tl.Name == "deploy_plan" {
				var why string
				if a.text, want, why = roUnsavedPlan(a.text, want); why != "" {
					bad = append(bad, tl.Name+" over "+surface+": "+why)
				}
			}
			if tl.Name == "stack_plan" {
				var why string
				if a.text, want, why = roStackPlanNext(a.text, want); why != "" {
					bad = append(bad, tl.Name+" over "+surface+": "+why)
				}
			}
			if tl.Name == "agent_skill" {
				// The card marks each tool --read-only does not serve
				// («Риск», conclusion 160): the rest is the same card.
				if !strings.Contains(a.text, cardNotServed) {
					bad = append(bad, tl.Name+" over "+surface+": the card under --read-only marks no tool the server does not serve")
				}
				a.text = strings.ReplaceAll(strings.ReplaceAll(a.text, cardNotServed, ""), cardServerNote, "")
			}
			if roSame(a.text) != roSame(want) || a.isErr != plain.isErr {
				bad = append(bad, fmt.Sprintf("%s over %s: a read answers otherwise with --read-only: %s", tl.Name, surface, textDiff(roSame(a.text), roSame(want))))
			}
			if roSame(strings.Join(writes, "|")) != roSame(strings.Join(plainWrites, "|")) {
				bad = append(bad, fmt.Sprintf("%s over %s: sent %v with --read-only, %v without", tl.Name, surface, writes, plainWrites))
			}
		}
		return bad
	}
	var confirmExtra map[string]any
	if pid, _ := parseObject(plain.text)["preview_id"].(string); pid != "" {
		confirmExtra = map[string]any{"preview_id": pid}
	}
	if a, _ := callWith(true, confirmExtra, plainCall); parseObject(a.text)["status"] == "confirmation_required" || roRefused(a) {
		bad = append(bad, tl.Name+": with confirmed=true and without --read-only it does not go past its gate: the refusal below proves nothing: "+clipLine(a.text))
	}
	for _, confirmed := range []bool{false, true} {
		for surface, do := range map[string]func(any) roAnswer{"stdio": roStdio, "http": roHTTP} {
			a, writes := call(confirmed, do)
			refused := roRefused(a)
			if surface == "http" && tl.Decl.Embedded {
				refused = a.isErr && h18Refused(parseObject(a.text))
			}
			if tools.IsSensitive(tl) && !tools.AlwaysNeedsConsent(tl) {
				refused = a.isErr && parseObject(a.text)["reason"] == "USAGE" && strings.Contains(a.text, "embedded token is disabled on this --read-only server")
			}
			if !refused {
				bad = append(bad, fmt.Sprintf("%s over %s (confirmed=%v): not the refusal of --read-only: %s", tl.Name, surface, confirmed, clipLine(a.text)))
			}
			if len(writes) > 0 {
				bad = append(bad, fmt.Sprintf("%s over %s (confirmed=%v): wrote with --read-only: %v", tl.Name, surface, confirmed, writes))
			}
		}
	}
	return bad
}

// stdioInit is the initialize a client sends first on stdio (D89): the
// worlds put it before their call and drop its answer.
const stdioInit = `{"jsonrpc":"2.0","id":"init","method":"initialize","params":{"protocolVersion":"2025-06-18"}}` + "\n"

// callStdioTool starts evo mcp against the world's state directory and cached test token.
func callStdioTool(t *testing.T, name string, args map[string]any, flags ...string) roAnswer {
	t.Helper()
	newProcess()
	defer i18n.SetLang(i18n.Lang())
	eng, err := toolEngine(nil)
	if err != nil {
		t.Fatal(err)
	}
	cache := auth.FileCache{Path: config.TokenCachePath(eng.Config.Profile)}
	key := auth.CacheKey(auth.Credentials{KeyID: eng.Config.KeyID, Secret: eng.Config.Secret})
	if err := cache.Store(key, auth.Token{Value: "fake-token", ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	body := roRequest("tools/call", map[string]any{"name": name, "arguments": args})
	code, out, stderr := runCLI(t, stdioInit+string(body)+"\n", append([]string{"mcp"}, flags...)...)
	if code != 0 {
		t.Fatalf("evo mcp: exit %d: %s", code, stderr)
	}
	_, reply, ok := strings.Cut(out, "\n")
	if !ok {
		t.Fatalf("missing initialize response: %s", out)
	}
	a, _ := roDecode(t, []byte(reply))
	if a.rpcErr != "" {
		t.Fatal(a.rpcErr)
	}
	return a
}

// runStdio runs one stdio session of s — initialize, then body — and is
// the answers after initialize's.
func runStdio(t *testing.T, s *mcp.Server, body []byte) []byte {
	t.Helper()
	out := &bytes.Buffer{}
	if err := s.Run(io.MultiReader(strings.NewReader(stdioInit), bytes.NewReader(append(body, '\n'))), out); err != nil {
		t.Fatalf("stdio: %v", err)
	}
	_, rest, _ := bytes.Cut(out.Bytes(), []byte("\n"))
	return rest
}

// cardNotServed and cardServerNote are what a card of agent_skill adds on
// a server that serves a part of the tools, as the JSON of the answer
// carries them.
const (
	cardNotServed  = " (not on this server)"
	cardServerNote = `What this server serves is the person's choice: a tool that is not on this server is not to be reached another way. Tools named in the other columns may be absent too: tools/list is what this server has.\n\n`
)
