// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

// secretKey reports whether a string under key k is masked in any tool's
// result: the key holds a root and no exception for every tool applies (as
// redactValue decides for a tool without exceptions of its own).
func secretKey(k string) bool {
	return hasRoot(k) && !nonSecret("", k, nil)
}

// restrictionsFor expands HTTPRestrictions into "ID tool" for one setup:
// over HTTP or stdio, with or without --allow-secret-export and
// --read-only. A server setting (StdioToo) wraps handlers only with
// --read-only (H11); --read-only applies its entries (ReadOnlyToo) on
// either transport and leaves H5 to H11.
func restrictionsFor(s *Server, http, allowSecretExport, readOnly bool) []string {
	var out []string
	for _, r := range HTTPRestrictions {
		on := false
		switch {
		case r.StdioToo:
			on = readOnly
		case readOnly && r.ReadOnlyToo:
			on = true
		case http:
			on = !r.UnlessSecretExport || !allowSecretExport && !readOnly
		}
		if !on {
			continue
		}
		names := r.Tools
		if r.AllTools {
			names = nil
			for _, t := range s.reg.Tools() {
				names = append(names, t.Name)
			}
		}
		for _, n := range names {
			out = append(out, r.ID+" "+n)
		}
	}
	slices.Sort(out)
	return out
}

// containsNumberToken reports whether s contains token with no adjacent ASCII
// digits, so "33" or "320" does not match "32" and "14 MiB" does not match
// "4 MiB".
func containsNumberToken(s, token string) bool {
	re := regexp.MustCompile(`(^|[^0-9])` + regexp.QuoteMeta(token) + `($|[^0-9])`)
	return re.MatchString(s)
}

type policyProbe struct {
	name     string
	args     map[string]any
	binaryOK bool
	// wantRefusal computes the expected refusal (reason, detail substrings) for
	// one mode; empty detail means the probe must reach the tool's own handler.
	wantRefusal func(tool tools.Tool, http, allow, readOnly bool) (reason string, details []string)
}

func checkSinglePolicyCall(t *testing.T, s *Server, tool tools.Tool, probe policyProbe, http, allow, readOnly bool, reached map[string]int) {
	t.Helper()
	binaryAvailable = func(string) bool { return probe.binaryOK }

	reason, details := "", []string(nil)
	if probe.wantRefusal != nil {
		reason, details = probe.wantRefusal(tool, http, allow, readOnly)
	}

	for _, route := range []struct {
		name string
		call tools.Handler
	}{
		{"registry", tool.Handler},
		{"tools/call", tools.Handler(s.handlers[tool.Name])},
	} {
		if route.call == nil {
			t.Errorf("%s/%s (%s): nil handler", route.name, tool.Name, probe.name)
			continue
		}
		before := reached[tool.Name]
		text, isErr := route.call(t.Context(), probe.args)
		var result struct {
			Probe    string   `json:"probe"`
			Password string   `json:"password"`
			Redacted []string `json:"redacted"`
			Status   string   `json:"status"`
			Reason   string   `json:"reason"`
			Error    string   `json:"error"`
		}
		if err := json.Unmarshal([]byte(text), &result); err != nil {
			t.Errorf("%s/%s (%s): %v (%s)", route.name, tool.Name, probe.name, err, text)
			continue
		}
		if len(details) > 0 {
			missing := ""
			for _, d := range details {
				if !strings.Contains(result.Error, d) {
					missing = d
					break
				}
			}
			if !isErr || reached[tool.Name] != before || result.Status != "error" || result.Reason != reason || missing != "" {
				t.Errorf("%s/%s (%s): want refusal %s (%v) before tool, got isErr=%v reached=%d->%d body=%s",
					route.name, tool.Name, probe.name, reason, details, isErr, before, reached[tool.Name], text)
			}
			continue
		}

		wantPassword := "policy-probe-value"
		var wantRedacted []string
		if readOnly {
			wantPassword = readOnlyWording.mask
			wantRedacted = []string{"password"}
		} else if http && !allow {
			wantPassword = httpWording.mask
			wantRedacted = []string{"password"}
		}
		if isErr || reached[tool.Name] != before+1 || result.Probe != tool.Name || result.Password != wantPassword || !slices.Equal(result.Redacted, wantRedacted) {
			t.Errorf("%s/%s (%s): expected tool response probe=%q password=%q redacted=%v, got isErr=%v reached=%d->%d body=%s",
				route.name, tool.Name, probe.name, tool.Name, wantPassword, wantRedacted, isErr, before, reached[tool.Name], text)
		}
	}
}

// policyProbesFor returns behavioral probes (both refused and allowed calls)
// for a tool across all policy wrappers (H1-H7, H10, H11).
func policyProbesFor(tool tools.Tool) []policyProbe {
	readOnlyRefuse := func() (string, []string) {
		return clierrors.CodeUsage, []string{"this server runs with --read-only"}
	}
	modeWhere := func(readOnly bool) string {
		if readOnly {
			return readOnlyWording.where
		}
		return httpWording.where
	}
	h5Tools := restriction("H5").Tools

	switch tool.Name {
	case "k8s_apply":
		return []policyProbe{
			{
				name: "missing-kubectl", args: map[string]any{}, binaryOK: false,
				wantRefusal: func(tl tools.Tool, http, allow, readOnly bool) (string, []string) {
					if readOnly && tools.NeedsConsent(tl, map[string]any{}) {
						return readOnlyRefuse()
					}
					if http {
						return clierrors.CodeConfigInvalid, []string{"kubectl is not installed"}
					}
					return "", nil
				},
			},
			{
				name: "binary-present", args: map[string]any{}, binaryOK: true,
				wantRefusal: func(tl tools.Tool, http, allow, readOnly bool) (string, []string) {
					if readOnly && tools.NeedsConsent(tl, map[string]any{}) {
						return readOnlyRefuse()
					}
					return "", nil
				},
			},
		}
	case "deploy":
		return []policyProbe{
			{
				name: "outside-workdir", args: map[string]any{"compose_file": "../outside.yml"}, binaryOK: true,
				wantRefusal: func(tl tools.Tool, http, allow, readOnly bool) (string, []string) {
					if readOnly && tools.NeedsConsent(tl, map[string]any{"compose_file": "../outside.yml"}) {
						return readOnlyRefuse()
					}
					if http {
						return clierrors.CodeUsage, []string{"outside the server's working directory"}
					}
					return "", nil
				},
			},
			{
				name: "default-workdir", args: map[string]any{}, binaryOK: true,
				wantRefusal: func(tl tools.Tool, http, allow, readOnly bool) (string, []string) {
					if readOnly && tools.NeedsConsent(tl, map[string]any{}) {
						return readOnlyRefuse()
					}
					return "", nil
				},
			},
		}
	case "k8s_kubectl":
		return []policyProbe{
			{
				name: "flag-before-command", args: map[string]any{"args": "-n example get pods"}, binaryOK: true,
				wantRefusal: func(tl tools.Tool, http, allow, readOnly bool) (string, []string) {
					if readOnly && tools.NeedsConsent(tl, map[string]any{"args": "-n example get pods"}) {
						return readOnlyRefuse()
					}
					if http {
						return clierrors.CodeUsage, []string{"put the kubectl command first", modeWhere(readOnly)}
					}
					return "", nil
				},
			},
			{
				name: "verbosity-flag", args: map[string]any{"args": "get pods -v=6"}, binaryOK: true,
				wantRefusal: func(tl tools.Tool, http, allow, readOnly bool) (string, []string) {
					if readOnly || http {
						return clierrors.CodeUsage, []string{"flag -v is not allowed", modeWhere(readOnly)}
					}
					return "", nil
				},
			},
			{
				name: "secret-yaml", args: map[string]any{"args": "get secret demo -o yaml"}, binaryOK: true,
				wantRefusal: func(tl tools.Tool, http, allow, readOnly bool) (string, []string) {
					if readOnly || (http && !allow) {
						return clierrors.CodeUsage, []string{"it prints the secret data", modeWhere(readOnly)}
					}
					return "", nil
				},
			},
			{
				name: "config-token", args: map[string]any{"args": "config view"}, binaryOK: true,
				wantRefusal: func(tl tools.Tool, http, allow, readOnly bool) (string, []string) {
					if readOnly || (http && !allow) {
						return clierrors.CodeUsage, []string{"k8s_kubectl config is disabled", modeWhere(readOnly)}
					}
					return "", nil
				},
			},
			{
				name: "read-missing-kubectl", args: map[string]any{"args": "get pods"}, binaryOK: false,
				wantRefusal: func(tl tools.Tool, http, allow, readOnly bool) (string, []string) {
					if http {
						return clierrors.CodeConfigInvalid, []string{"kubectl is not installed"}
					}
					return "", nil
				},
			},
			{
				name: "read-allowed", args: map[string]any{"args": "get pods"}, binaryOK: true,
			},
		}
	case "k8s_helm":
		return []policyProbe{
			{
				name: "local-chart-read", args: map[string]any{"action": "list", "chart": "./local-chart"}, binaryOK: true,
				wantRefusal: func(tl tools.Tool, http, allow, readOnly bool) (string, []string) {
					if http {
						return clierrors.CodeUsage, []string{"chart is a path on the MCP server"}
					}
					return "", nil
				},
			},
			{
				name: "local-chart-install", args: map[string]any{"action": "install", "chart": "./local-chart"}, binaryOK: true,
				wantRefusal: func(tl tools.Tool, http, allow, readOnly bool) (string, []string) {
					if readOnly && tools.NeedsConsent(tl, map[string]any{"action": "install", "chart": "./local-chart"}) {
						return readOnlyRefuse()
					}
					if http {
						return clierrors.CodeUsage, []string{"chart is a path on the MCP server"}
					}
					return "", nil
				},
			},
			{
				name: "read-missing-helm", args: map[string]any{"action": "list"}, binaryOK: false,
				wantRefusal: func(tl tools.Tool, http, allow, readOnly bool) (string, []string) {
					if http {
						return clierrors.CodeConfigInvalid, []string{"helm is not installed"}
					}
					return "", nil
				},
			},
			{
				name: "read-allowed", args: map[string]any{"action": "list"}, binaryOK: true,
			},
		}
	case "k8s_kubeconfig":
		return []policyProbe{
			{
				name: "embed-token-default", args: map[string]any{}, binaryOK: true,
				wantRefusal: func(tl tools.Tool, http, allow, readOnly bool) (string, []string) {
					if readOnly || (http && !allow) {
						return clierrors.CodeUsage, []string{"with an embedded token is disabled", modeWhere(readOnly)}
					}
					return "", nil
				},
			},
			{
				name: "no-embed-token", args: map[string]any{"embed_token": false}, binaryOK: true,
			},
		}
	case "doctor":
		return []policyProbe{
			{
				name: "default", args: map[string]any{}, binaryOK: true,
				wantRefusal: func(tl tools.Tool, http, allow, readOnly bool) (string, []string) {
					if http {
						return clierrors.CodeUsage, []string{"doctor is disabled over HTTP"}
					}
					return "", nil
				},
			},
		}
	default:
		return []policyProbe{
			{
				name: "default", args: map[string]any{}, binaryOK: false,
				wantRefusal: func(tl tools.Tool, http, allow, readOnly bool) (string, []string) {
					if readOnly && tools.NeedsConsent(tl, map[string]any{}) {
						return readOnlyRefuse()
					}
					if http && !allow && slices.Contains(h5Tools, tl.Name) {
						return clierrors.CodeUsage, []string{"is disabled over HTTP"}
					}
					return "", nil
				},
			},
		}
	}
}

// checkPolicyCalls probes both entry points (registry and tools/call dispatch)
// with a tool-specific response. Refused calls must stop before the tool;
// allowed calls must return the tool's own response, with credentials masked
// exactly in the modes specified by H7.
func checkPolicyCalls(t *testing.T, s *Server, http, allow, readOnly bool, reached map[string]int) {
	t.Helper()
	for _, tool := range s.reg.Tools() {
		for _, probe := range policyProbesFor(tool) {
			checkSinglePolicyCall(t, s, tool, probe, http, allow, readOnly, reached)
		}
	}
}

// checkReadOnlyList verifies H11's tools/list filtering: --read-only omits
// every tool that always needs consent and keeps every other tool.
func checkReadOnlyList(t *testing.T, s *Server, readOnly bool) {
	t.Helper()
	var want []string
	for _, tool := range s.reg.Tools() {
		if !readOnly || !tools.AlwaysNeedsConsent(tool) {
			want = append(want, tool.Name)
		}
	}
	var got []string
	for _, tool := range s.ListTools() {
		got = append(got, tool.Name)
	}
	slices.Sort(want)
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("tools/list mismatch (readOnly=%v): got %d tools, want %d", readOnly, len(got), len(want))
	}
}

// checkHTTPBodyLimit verifies H12 behaviorally at the exact httpMaxBody
// boundary without opening a network listener.
func checkHTTPBodyLimit(t *testing.T, h *HTTPHandler) {
	t.Helper()
	send := func(size int) int {
		payload := []byte(`{"jsonrpc":"2.0","id":1,"method":"ping"}`)
		buf := make([]byte, size)
		copy(buf, payload)
		copy(buf[len(payload):], bytes.Repeat([]byte(" "), size-len(payload)))
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/mcp", bytes.NewReader(buf))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	if code := send(httpMaxBody); code != http.StatusOK {
		t.Errorf("H12: body of %d bytes got status %d, want %d", httpMaxBody, code, http.StatusOK)
	}
	if code := send(httpMaxBody + 1); code != http.StatusRequestEntityTooLarge {
		t.Errorf("H12: body of %d bytes got status %d, want %d", httpMaxBody+1, code, http.StatusRequestEntityTooLarge)
	}
}

// unwrapTargetField extracts the selector field name (e.g. "handlers" or
// "gated") from an assignment LHS or call argument such as s.handlers[k],
// *s.gated[k], or s.handlers.
func unwrapTargetField(expr ast.Expr) string {
	for {
		switch e := expr.(type) {
		case *ast.ParenExpr:
			expr = e.X
		case *ast.StarExpr:
			expr = e.X
		case *ast.IndexExpr:
			expr = e.X
		case *ast.SelectorExpr:
			return e.Sel.Name
		default:
			return ""
		}
	}
}

// REQ-9 (spec.md): HTTP mode differs from stdio only as HTTPRestrictions
// lists, and docs/mcp.md lists the same. A new wrap, a new disabled tool or
// masking outside the list fails here.
func TestHTTPPolicy_ClosedList(t *testing.T) {
	ids := map[string]bool{}
	reg := newTestServer(t).reg
	for i, r := range HTTPRestrictions {
		if want := fmt.Sprintf("H%d", i+1); r.ID != want {
			t.Errorf("entry %d: ID %s, want %s (in order, no gaps)", i, r.ID, want)
		}
		ids[r.ID] = true
		if r.Summary == "" || r.Where == "" || r.Symbol == "" {
			t.Errorf("%s: Summary, Where and Symbol are required", r.ID)
		}
		if r.AllTools && len(r.Tools) > 0 {
			t.Errorf("%s: AllTools and Tools", r.ID)
		}
		for _, n := range r.Tools {
			if _, ok := reg.Lookup(n); !ok {
				t.Errorf("%s: no tool %s", r.ID, n)
			}
		}
		// The code the entry names exists and still holds the symbol.
		src, err := os.ReadFile(filepath.Join("..", "..", r.Where))
		if err != nil {
			t.Errorf("%s: %v", r.ID, err)
		} else if !strings.Contains(string(src), r.Symbol) {
			t.Errorf("%s: %s has no %q", r.ID, r.Where, r.Symbol)
		}
	}
	if !containsNumberToken(restriction("H8").Summary, strconv.Itoa(httpMaxToolCalls)) {
		t.Errorf("H8 does not name the limit %d: %s", httpMaxToolCalls, restriction("H8").Summary)
	}
	if httpMaxBody%(1<<20) != 0 {
		t.Errorf("httpMaxBody %d is not a whole number of MiB", httpMaxBody)
	}
	if maxMessageSize%(1<<20) != 0 {
		t.Errorf("maxMessageSize %d is not a whole number of MiB", maxMessageSize)
	}
	if body := fmt.Sprintf("%d MiB", httpMaxBody>>20); !containsNumberToken(restriction("H12").Summary, body) {
		t.Errorf("H12 does not name the limit %s: %s", body, restriction("H12").Summary)
	}
	if stdio := fmt.Sprintf("%d MiB", maxMessageSize>>20); !containsNumberToken(restriction("H12").Summary, stdio) {
		t.Errorf("H12 does not name the stdio limit %s: %s", stdio, restriction("H12").Summary)
	}
	if tools.MCPCallBudget%time.Second != 0 {
		t.Errorf("MCPCallBudget %v is not a whole number of seconds", tools.MCPCallBudget)
	}
	budgetSec := int(tools.MCPCallBudget / time.Second)
	if budget := fmt.Sprintf("%d s", budgetSec); !containsNumberToken(restriction("H14").Summary, budget) {
		t.Errorf("H14 does not name the limit %s: %s", budget, restriction("H14").Summary)
	}

	// The handlers: exactly the listed wraps are applied, and every tool
	// behaves as listed across both entry points (registry and tools/call) in
	// all combinations of transport, --allow-secret-export, and --read-only.
	originalBinaryAvailable := binaryAvailable
	t.Cleanup(func() { binaryAvailable = originalBinaryAvailable })
	for _, setup := range []struct{ http, allow, readOnly bool }{
		{false, false, false},
		{true, false, false},
		{true, true, false},
		{false, false, true},
		{true, false, true},
		{true, true, true},
	} {
		name := fmt.Sprintf("http=%v allow-secret-export=%v read-only=%v", setup.http, setup.allow, setup.readOnly)
		t.Run(name, func(t *testing.T) {
			s := newTestServer(t)
			if got := s.reg.CallBudget(); got != tools.MCPCallBudget {
				t.Errorf("call budget %v, want %v (H14)", got, tools.MCPCallBudget)
			}
			reached := map[string]int{}
			for _, tool := range s.reg.Tools() {
				toolName := tool.Name
				s.wrapHandler(toolName, func(tools.Handler) tools.Handler {
					return func(context.Context, map[string]any) (string, bool) {
						reached[toolName]++
						return fmt.Sprintf(`{"probe":%q,"password":"policy-probe-value"}`, toolName), false
					}
				})
			}
			if setup.readOnly {
				s.SetReadOnly()
			}
			if setup.http {
				h := NewHTTPHandler(s, HTTPOptions{AllowSecretExport: setup.allow})
				if got := cap(h.calls); got != httpMaxToolCalls {
					t.Errorf("HTTP concurrency semaphore cap %d, want %d (H8)", got, httpMaxToolCalls)
				}
				if !setup.allow && !setup.readOnly {
					checkHTTPBodyLimit(t, h)
				}
				h.Close()
			}
			got := slices.Clone(s.httpApplied)
			slices.Sort(got)
			if want := restrictionsFor(s, setup.http, setup.allow, setup.readOnly); !slices.Equal(got, want) {
				t.Errorf("applied\n%v\nwant\n%v", got, want)
			}
			checkReadOnlyList(t, s, setup.readOnly)
			checkPolicyCalls(t, s, setup.http, setup.allow, setup.readOnly, reached)
		})
	}

	// In the code, handlers are wrapped only through restrict, dispatch/gate
	// tables are not mutated directly outside registration, and results are
	// masked only through H7: a direct wrapHandler / reg.Wrap / redactSecrets
	// or table replacement elsewhere would bypass the list.
	fset := token.NewFileSet()
	files, _ := filepath.Glob("*.go")
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range file.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if a, ok := n.(*ast.AssignStmt); ok {
					for _, lhs := range a.Lhs {
						switch unwrapTargetField(lhs) {
						case "handlers":
							if fn.Name.Name != "New" && fn.Name.Name != "wrapHandler" {
								t.Errorf("%s: %s assigns the dispatch table outside New/wrapHandler", fset.Position(lhs.Pos()), fn.Name.Name)
							}
						case "gated":
							if fn.Name.Name != "SetReadOnly" && fn.Name.Name != "wrapHandler" {
								t.Errorf("%s: %s assigns gated handlers outside SetReadOnly/wrapHandler", fset.Position(lhs.Pos()), fn.Name.Name)
							}
						case "httpApplied":
							if fn.Name.Name != "restrict" {
								t.Errorf("%s: %s assigns httpApplied outside restrict", fset.Position(lhs.Pos()), fn.Name.Name)
							}
						}
					}
				}
				c, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				name := ""
				switch f := c.Fun.(type) {
				case *ast.SelectorExpr:
					name = f.Sel.Name
					// Wrap of the registry (x.reg.Wrap), not clierrors.Wrap.
					if x, ok := f.X.(*ast.SelectorExpr); name == "Wrap" && (!ok || x.Sel.Name != "reg") {
						name = ""
					}
				case *ast.Ident:
					name = f.Name
				}
				if (name == "delete" || name == "clear") && len(c.Args) > 0 {
					switch unwrapTargetField(c.Args[0]) {
					case "handlers":
						if fn.Name.Name != "New" && fn.Name.Name != "wrapHandler" {
							t.Errorf("%s: %s mutates the dispatch table with %s outside New/wrapHandler", fset.Position(c.Pos()), fn.Name.Name, name)
						}
					case "gated":
						if fn.Name.Name != "SetReadOnly" && fn.Name.Name != "wrapHandler" {
							t.Errorf("%s: %s mutates gated handlers with %s outside SetReadOnly/wrapHandler", fset.Position(c.Pos()), fn.Name.Name, name)
						}
					case "httpApplied":
						if fn.Name.Name != "restrict" {
							t.Errorf("%s: %s mutates httpApplied with %s outside restrict", fset.Position(c.Pos()), fn.Name.Name, name)
						}
					}
				}
				allowed := map[string]string{"wrapHandler": "restrict", "Wrap": "wrapHandler", "redactSecrets": "restrictSecrets"}
				if in, ok := allowed[name]; ok && fn.Name.Name != in {
					t.Errorf("%s: %s calls %s; only %s may (HTTPRestrictions)", fset.Position(c.Pos()), fn.Name.Name, name, in)
				}
				return true
			})
		}
	}

	// docs/mcp.md: one row per entry, nothing more, naming the entry's tools,
	// numeric limits, and the masked fields.
	doc, err := os.ReadFile(filepath.Join("..", "..", "docs", "mcp.md"))
	if err != nil {
		t.Fatal(err)
	}
	rows := map[string]string{}
	for _, m := range regexp.MustCompile(`(?m)^\| (H\d+) \|(.*)$`).FindAllStringSubmatch(string(doc), -1) {
		if _, dup := rows[m[1]]; dup {
			t.Errorf("docs/mcp.md: two rows %s", m[1])
		}
		rows[m[1]] = m[2]
	}
	for id := range rows {
		if !ids[id] {
			t.Errorf("docs/mcp.md has %s, HTTPRestrictions does not", id)
		}
	}
	for _, r := range HTTPRestrictions {
		row, ok := rows[r.ID]
		if !ok {
			t.Errorf("docs/mcp.md: no row %s", r.ID)
			continue
		}
		for _, n := range r.Tools {
			if !strings.Contains(row, "`"+n+"`") {
				t.Errorf("docs/mcp.md row %s does not name `%s`", r.ID, n)
			}
		}
	}
	if !containsNumberToken(rows["H8"], strconv.Itoa(httpMaxToolCalls)) {
		t.Errorf("docs/mcp.md row H8 does not name the limit %d: %s", httpMaxToolCalls, rows["H8"])
	}
	if body := fmt.Sprintf("%d МБ", httpMaxBody>>20); !containsNumberToken(rows["H12"], body) {
		t.Errorf("docs/mcp.md row H12 does not name the HTTP limit %s: %s", body, rows["H12"])
	}
	if stdio := fmt.Sprintf("%d МБ", maxMessageSize>>20); !containsNumberToken(rows["H12"], stdio) {
		t.Errorf("docs/mcp.md row H12 does not name the stdio limit %s: %s", stdio, rows["H12"])
	}
	if budget := fmt.Sprintf("%d с", budgetSec); !containsNumberToken(rows["H14"], budget) {
		t.Errorf("docs/mcp.md row H14 does not name the budget %s: %s", budget, rows["H14"])
	}
	for _, w := range []string{"HTTPRestrictions", "HTTPSecretFields", "HTTPNonSecretFields", "`redacted`"} {
		if !strings.Contains(string(doc), w) {
			t.Errorf("docs/mcp.md does not mention %s", w)
		}
	}
	for _, f := range HTTPSecretFields {
		if !strings.Contains(string(doc), "`"+f.Name+"`") {
			t.Errorf("docs/mcp.md does not list the root `%s`", f.Name)
		}
	}
	// The exceptions: each is a row of the docs table of HTTPNonSecretFields,
	// and the table has no others.
	const excHeader = "| Исключение | Инструменты | Почему не секрет |"
	exc := map[string]bool{}
	_, table, ok := strings.Cut(string(doc), excHeader+"\n")
	if !ok {
		t.Errorf("docs/mcp.md: no table %q", excHeader)
	}
	row := regexp.MustCompile("^\\| `([A-Za-z_]+)` \\|")
	for _, line := range strings.Split(table, "\n") {
		line = strings.TrimLeft(line, " ") // the table may sit in a list item
		if !strings.HasPrefix(line, "|") {
			break
		}
		if m := row.FindStringSubmatch(line); m != nil {
			exc[m[1]] = true
		}
	}
	for _, f := range HTTPNonSecretFields {
		if !exc[f.Name] {
			t.Errorf("docs/mcp.md: no row `%s` in the table of HTTPNonSecretFields", f.Name)
		}
		delete(exc, f.Name)
		if f.Why == "" {
			t.Errorf("%s: no reason", f.Name)
		}
		if strings.HasPrefix(f.Name, "_") != f.Suffix {
			t.Errorf("%s: a suffix is written with a leading _, a whole key without", f.Name)
		}
	}
	for n := range exc {
		t.Errorf("docs/mcp.md lists the exception `%s`, HTTPNonSecretFields does not", n)
	}
}

// redactedOf returns the "redacted" field of a JSON result (nil if absent).
func redactedOf(t *testing.T, text string) []string {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(text), &m); err != nil {
		t.Fatalf("not a JSON object: %s", text)
	}
	raw, ok := m["redacted"]
	if !ok {
		return nil
	}
	list, ok := raw.([]any)
	if !ok {
		t.Fatalf("redacted is not a list: %s", text)
	}
	out := []string{}
	for _, x := range list {
		s, ok := x.(string)
		if !ok {
			t.Fatalf("redacted holds a non-string: %s", text)
		}
		out = append(out, s)
	}
	return out
}

// Q5 (spec.md §8): a masked result names the masked fields in redacted —
// paths, not values; a result with nothing masked is left as the tool wrote
// it, and stdio or --allow-secret-export never adds the field.
func TestSec_RedactedListsMaskedFields(t *testing.T) {
	results := map[string]string{
		"pg_users":     `{"users":[{"name":"a","password":"pw-a"},{"name":"b","password":"pw-b"}],"cluster":{"admin":{"rootPassword":"pw-r"}}}`,
		"kafka_get":    `{"id":"k","name":"n","status":"RUNNING"}`,
		"cert_get":     `{"id":"c","privateKeyPem":"-----BEGIN PRIVATE KEY-----x","private_key_id":"kid"}`,
		"stack_status": `{"vm":{"password":"pw-vm"},"redacted":["earlier.token"]}`,
		"redis_list":   `[{"id":"r","password":"pw-list"}]`,
		"logs":         `password=plain text, not JSON`,
	}
	newServer := func() *Server {
		s := newTestServer(t)
		for name, text := range results {
			fakeResult(s, name, text)
		}
		return s
	}
	s := newServer()
	s.restrictForHTTP(false)

	want := map[string][]string{
		"pg_users":     {"cluster.admin.rootPassword", "users[].password"},
		"cert_get":     {"privateKeyPem"},
		"stack_status": {"vm.password"}, // the tool's own redacted is replaced, not merged (RP-2)
	}
	for name, paths := range want {
		text, _ := call(s, name, nil)
		if got := redactedOf(t, text); !slices.Equal(got, paths) {
			t.Errorf("%s: redacted %v, want %v: %s", name, got, paths, text)
		}
		for _, v := range []string{"pw-a", "pw-b", "pw-r", "BEGIN PRIVATE KEY", "pw-vm"} {
			if strings.Contains(text, v) {
				t.Errorf("%s leaks %s: %s", name, v, text)
			}
		}
	}
	if text, _ := call(s, "cert_get", nil); !strings.Contains(text, `"kid"`) {
		t.Errorf("cert_get: private_key_id is an id, not a key: %s", text)
	}
	// Nothing to mask: byte for byte the tool's answer, no redacted.
	if text, _ := call(s, "kafka_get", nil); text != results["kafka_get"] {
		t.Errorf("kafka_get changed: %s", text)
	}
	// A list result is masked; it has no object to carry redacted.
	if text, _ := call(s, "redis_list", nil); strings.Contains(text, "pw-list") || !json.Valid([]byte(text)) {
		t.Errorf("redis_list: %s", text)
	}
	// Text that is not JSON is not touched (as before).
	if text, _ := call(s, "logs", nil); text != results["logs"] {
		t.Errorf("logs changed: %s", text)
	}

	for _, srv := range []*Server{func() *Server { s := newServer(); s.restrictForHTTP(true); return s }(), newServer()} {
		if text, _ := call(srv, "pg_users", nil); text != results["pg_users"] {
			t.Errorf("stdio / --allow-secret-export changed the result: %s", text)
		}
	}
}

// Every root of HTTPSecretFields, in the spellings an API uses and anywhere
// in the key, is masked over HTTP, in every tool's result; so are the
// fields the tools are known to return. Unknown fields of the cloud are
// masked by default: a leak costs more than a mask too many.
func TestSec_KnownSecretFieldsMasked(t *testing.T) {
	camel := func(s string) string {
		parts := strings.Split(s, "_")
		for i := 1; i < len(parts); i++ {
			parts[i] = strings.ToUpper(parts[i][:1]) + parts[i][1:]
		}
		return strings.Join(parts, "")
	}
	for _, f := range HTTPSecretFields {
		keys := []string{f.Name, camel(f.Name), strings.ToUpper(f.Name), strings.ReplaceAll(f.Name, "_", "-")}
		if !f.Exact {
			keys = append(keys, "admin_"+f.Name, "db"+camel("_"+f.Name), f.Name+"_pem", camel(f.Name)+"Base64",
				f.Name+"_hash", "new_"+f.Name+"_confirm", f.Name+"s", f.Name+"_2", f.Name+"_old", camel(f.Name)+"Temp",
				f.Name+"_expires_at_raw", f.Name+"expiresat")
		}
		for _, k := range keys {
			if !secretKey(k) {
				t.Errorf("%s (%s) is not masked", k, f.Name)
			}
		}
	}
	for _, k := range []string{
		"password_new", "new_password_confirm", "root_password_1", "passwordTemp", "passwords",
		"private_key_2", "secret_old", "password_expires_at_raw", "passwordreset", "secret_path",
		"accessToken", "idToken", "admin_api_key", "client_secret", "secretKey", "secret_key", "TOKEN", "Token",
	} {
		if !secretKey(k) {
			t.Errorf("%s is not masked", k)
		}
	}

	// Lists and objects under a credential key: every string and number
	// inside (Cursor review 21.10, RP-3).
	unknown := `{"passwords":["S3cret-a","S3cret-b"],"secret_old":{"v":"S3cret-c","n":[1000000004,"S3cret-d"],"updated_at":"S3cret-e"},"private_key_2":"S3cret-f","count":2}`
	got := redactSecrets("kafka_get", unknown, httpWording)
	if strings.Contains(got, "S3cret") {
		t.Errorf("unknown credential fields leak: %s", got)
	}
	if want := []string{"passwords[]", "private_key_2", "secret_old.n[]", "secret_old.updated_at", "secret_old.v"}; !slices.Equal(redactedOf(t, got), want) {
		t.Errorf("redacted %v, want %v", redactedOf(t, got), want)
	}
	if strings.Contains(got, "1000000004") || !strings.Contains(got, `"count": 2`) {
		t.Errorf("a number under a credential key is masked, one under another key is not: %s", got)
	}

	// Results as the tools build them (internal/tools), and cloud objects
	// with credentials the API might send.
	known := map[string]string{
		"deploy_apply": `{"vm_id":"v","public_ip":"1.2.3.4","ssh":"ssh user1@1.2.3.4","password":"S3cret-VM"}`,
		"pg_get":       `{"id":"p","users":[{"name":"u","password":"S3cret-PG"}]}`,
		"redis_get":    `{"id":"r","password":"S3cret-RD"}`,
		"kafka_get":    `{"id":"k","users":[{"user_name":"u","userPassword":"S3cret-KF"}]}`,
		"k8s_get":      `{"id":"c","auth":{"client_secret":"S3cret-OIDC","id_token":"S3cret-ID","accessToken":"S3cret-AT"}}`,
		"s3_buckets":   `{"credentials":{"access_key":"AK","secret_access_key":"S3cret-S3","secretKey":"S3cret-S3b"}}`,
		"vm_get":       `{"id":"v","metadata":{"admin_password":"S3cret-MD","linux_password":"S3cret-LX"}}`,
		"ar_get":       `{"id":"a","token":"S3cret-TK","api_key":"S3cret-AK"}`,
	}
	s := newTestServer(t)
	for name, text := range known {
		fakeResult(s, name, text)
	}
	s.restrictForHTTP(false)
	for name := range known {
		text, _ := call(s, name, nil)
		if strings.Contains(text, "S3cret") {
			t.Errorf("%s over HTTP leaks a credential: %s", name, text)
		}
		if len(redactedOf(t, text)) == 0 {
			t.Errorf("%s: no redacted field: %s", name, text)
		}
	}
	if text, _ := call(s, "s3_buckets", nil); !strings.Contains(text, `"AK"`) {
		t.Errorf("access_key is an id, not a secret: %s", text)
	}
}

// camelWords writes "_expires_at" as "ExpiresAt".
func camelWords(s string) string {
	out := ""
	for _, w := range strings.Split(strings.Trim(s, "_"), "_") {
		out += strings.ToUpper(w[:1]) + w[1:]
	}
	return out
}

// The exceptions of HTTPNonSecretFields stay: a key with a root whose value
// is not a credential (an id, a timestamp, a policy, a flag, a page cursor).
func TestSec_NonSecretFieldsKept(t *testing.T) {
	for _, f := range HTTPNonSecretFields {
		if f.Container || !f.Suffix {
			continue
		}
		for _, k := range []string{"password" + f.Name, "secret" + strings.ToUpper(f.Name), "privateKey" + camelWords(f.Name), "api-key" + strings.ReplaceAll(f.Name, "_", "-")} {
			if secretKey(k) {
				t.Errorf("%s (%s) is masked", k, f.Name)
			}
		}
	}
	for _, k := range []string{
		"password_expires_at", "passwordExpiresAt", "PASSWORD_EXPIRES_AT", "passwordPolicy", "password_updated_at", "password_created_at",
		"private_key_id", "privateKeyAlgorithm", "private_key_alg", "secret_key_id", "secretKeyID", "client_secret_expires_at",
		"secret_id", "secret_ids", "secret_name", "secret_ref", "secret_version", "access_token_type", "token_kind",
		"password_length", "password_status", "password_enabled", "password_required", "password_set",
		"next_page_token", "nextPageToken", "page_token", "pageToken", "verification_token", "token_expires_at", "token_source",
		"kubeconfig", "access_key", "key_id", "name", "id",
	} {
		if secretKey(k) {
			t.Errorf("%s is masked", k)
		}
	}

	// Secret Manager answers metadata under secret / secrets: kept for its
	// tools, masked for any other tool (whose object might hold a value).
	list := `{"secrets":[{"id":"1","name":"db","path":"app/db","description":"d"}]}`
	if got := redactSecrets("secret_list", list, httpWording); got != list {
		t.Errorf("secret_list metadata masked: %s", got)
	}
	created := `{"secret":{"id":"1","path":"app/db"},"status":"created"}`
	if got := redactSecrets("secret_create", created, httpWording); got != created {
		t.Errorf("secret_create metadata masked: %s", got)
	}
	if got := redactSecrets("secret_create", `{"secret":"S3cret-x"}`, httpWording); strings.Contains(got, "S3cret") {
		t.Errorf("a string under secret is a credential even for secret_create: %s", got)
	}
	if got := redactSecrets("secret_list", `{"secrets":["S3cret-y"]}`, httpWording); strings.Contains(got, "S3cret") {
		t.Errorf("strings under secrets are credentials: %s", got)
	}
	if got := redactSecrets("kafka_get", `{"secret":{"value":"S3cret-z"}}`, httpWording); strings.Contains(got, "S3cret") {
		t.Errorf("the Secret Manager exception holds outside its tools: %s", got)
	}
	const kubeconfig = `{"auth":"cloudlogin exec-plugin (must be installed)","kubeconfig":"apiVersion: v1\nusers:\n- name: u\n  user:\n    exec:\n      command: cloudlogin\n"}`
	s := newTestServer(t)
	fakeResult(s, "k8s_kubeconfig", kubeconfig)
	s.restrictForHTTP(false)
	if text, _ := call(s, "k8s_kubeconfig", map[string]any{"cluster_id": "c", "embed_token": false}); text != kubeconfig {
		t.Errorf("k8s_kubeconfig embed_token=false (the HTTP alternative, no credentials inside) changed: %s", text)
	}
}
