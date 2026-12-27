// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package testrules

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/tools"
)

// toolNameBranchFiles are the shared tool layers where tool-specific behavior
// belongs in declarations (internal/tools/decl.go), not in branches comparing
// strings against registered tool names.
var toolNameBranchFiles = []string{
	gateFile,
	"internal/tools/project_bound.go",
	"internal/tools/tools_disk.go",
	"internal/tools/intent.go",
	"internal/tools/intent_targets.go",
	"internal/tools/completion.go",
}

type toolNameBranchEntry struct {
	count int
	why   string
}

// toolNameBranchesKnown is empty since 1.11. Keep tool-specific rules in Decl.
var toolNameBranchesKnown = map[string]toolNameBranchEntry{}

type toolNameBranchHit struct {
	key  string
	pos  string
	kind string
	tool string
}

// registeredToolNames returns the exact set of tool names registered in the
// tools registry, derived CLI aliases (Group + "_" + Verb with hyphens
// replaced by underscores, e.g. "vm_delete" for destroy and "vm_create" for
// provision), and the journal pseudo-tool "login", so ordinary field/status
// literals ("confirmed", "name", "vm_id", "creating", etc.) never trigger
// false positives.
func registeredToolNames(t *testing.T) map[string]bool {
	t.Helper()
	reg := tools.New(nil)
	out := make(map[string]bool, len(reg.Tools())+20)
	for _, tool := range reg.Tools() {
		out[tool.Name] = true
		if tool.CLI.Group != "" && tool.CLI.Verb != "" {
			out[tool.CLI.Group+"_"+strings.ReplaceAll(tool.CLI.Verb, "-", "_")] = true
		}
	}
	out["login"] = true
	if len(out) < 50 {
		t.Fatalf("registeredToolNames: found only %d tools, expected the full registry", len(out))
	}
	return out
}

func stringLiteralValue(e ast.Expr) (string, bool) {
	for {
		p, ok := e.(*ast.ParenExpr)
		if !ok {
			break
		}
		e = p.X
	}
	lit, ok := e.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	s, err := strconv.Unquote(lit.Value)
	if err != nil {
		return "", false
	}
	return s, true
}

func matchToolNameLiteral(e ast.Expr, toolNames map[string]bool, fold bool) (string, bool) {
	lit, ok := stringLiteralValue(e)
	if !ok {
		return "", false
	}
	head, _, _ := strings.Cut(lit, " ")
	if fold {
		if !toolNames[strings.ToLower(head)] {
			return "", false
		}
		return strings.ToLower(lit), true
	}
	if !toolNames[head] {
		return "", false
	}
	return lit, true
}

func isEqualFoldCall(call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	return ok && sel.Sel.Name == "EqualFold"
}

func findToolNameBranchesInSource(rel string, src []byte, toolNames map[string]bool) ([]toolNameBranchHit, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, rel, src, 0)
	if err != nil {
		return nil, err
	}
	return findToolNameBranches(rel, fset, f, toolNames), nil
}

func findToolNameBranches(rel string, fset *token.FileSet, f *ast.File, toolNames map[string]bool) []toolNameBranchHit {
	var hits []toolNameBranchHit
	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Body == nil {
				continue
			}
			collectToolNameBranches(rel, funcName(d), fset, d.Body, toolNames, &hits)
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for i, val := range vs.Values {
					owner := "?"
					if i < len(vs.Names) {
						owner = vs.Names[i].Name
					} else if len(vs.Names) > 0 {
						owner = vs.Names[0].Name
					}
					collectToolNameBranches(rel, owner, fset, val, toolNames, &hits)
				}
			}
		}
	}
	return hits
}

func collectToolNameBranches(rel, owner string, fset *token.FileSet, root ast.Node, toolNames map[string]bool, hits *[]toolNameBranchHit) {
	ast.Inspect(root, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.CompositeLit:
			mt, ok := x.Type.(*ast.MapType)
			if !ok {
				return true
			}
			key, ok := ast.Unparen(mt.Key).(*ast.Ident)
			if !ok || key.Name != "string" {
				return true
			}
			if x == root && (owner == "decls" || owner == "cliSpecs" || owner == "toolsRU" || (owner == "vmPowerActions" && rel == "internal/tools/tools_vm.go")) {
				return true
			}
			var names []string
			for _, element := range x.Elts {
				if kv, ok := element.(*ast.KeyValueExpr); ok {
					if name, ok := stringLiteralValue(kv.Key); ok && toolNames[name] {
						names = append(names, name)
					}
				}
			}
			if len(names) >= 2 {
				sort.Strings(names)
				*hits = append(*hits, toolNameBranchHit{key: rel + ": " + owner + ": map: " + strings.Join(names, ", "), pos: fset.Position(x.Pos()).String(), kind: "map", tool: names[0]})
			}
		case *ast.BinaryExpr:
			if x.Op != token.EQL && x.Op != token.NEQ {
				return true
			}
			for _, side := range []ast.Expr{x.X, x.Y} {
				if lit, ok := matchToolNameLiteral(side, toolNames, false); ok {
					*hits = append(*hits, toolNameBranchHit{
						key:  rel + ": " + owner + ": compare: " + lit,
						pos:  fset.Position(x.Pos()).String(),
						kind: "compare",
						tool: lit,
					})
				}
			}
		case *ast.CaseClause:
			for _, expr := range x.List {
				if lit, ok := matchToolNameLiteral(expr, toolNames, false); ok {
					*hits = append(*hits, toolNameBranchHit{
						key:  rel + ": " + owner + ": case: " + lit,
						pos:  fset.Position(expr.Pos()).String(),
						kind: "case",
						tool: lit,
					})
				}
			}
		case *ast.CallExpr:
			fold := isEqualFoldCall(x)
			args := x.Args
			if !fold {
				if !isSel(x.Fun, "slices", "Contains") || len(args) != 2 {
					return true
				}
				// Either the needle or a literal list can encode the branch.
				args = x.Args[1:]
				if list, ok := ast.Unparen(x.Args[0]).(*ast.CompositeLit); ok {
					args = slices.Concat(list.Elts, args)
				}
			}
			for _, arg := range args {
				if lit, ok := matchToolNameLiteral(arg, toolNames, fold); ok {
					*hits = append(*hits, toolNameBranchHit{
						key:  rel + ": " + owner + ": compare: " + lit,
						pos:  fset.Position(x.Pos()).String(),
						kind: "compare",
						tool: lit,
					})
				}
			}
		}
		return true
	})
}

func diffToolNameBranches(hits []toolNameBranchHit, known map[string]toolNameBranchEntry) []string {
	counts := map[string]int{}
	locs := map[string][]string{}
	for _, h := range hits {
		counts[h.key]++
		locs[h.key] = append(locs[h.key], h.pos)
	}

	var bad []string
	seenKeys := make([]string, 0, len(counts))
	for k := range counts {
		seenKeys = append(seenKeys, k)
	}
	sort.Strings(seenKeys)
	for _, k := range seenKeys {
		entry, ok := known[k]
		if !ok {
			bad = append(bad, fmt.Sprintf("%s: new tool-name branch (%s) — declare tool behavior in internal/tools/decl.go instead of branching on tool names", k, strings.Join(locs[k], ", ")))
			continue
		}
		if counts[k] > entry.count {
			bad = append(bad, fmt.Sprintf("%s: found %d tool-name branch(es), ratchet allows %d (%s) — declare tool behavior in internal/tools/decl.go instead of adding branches", k, counts[k], entry.count, strings.Join(locs[k], ", ")))
		}
	}

	knownKeys := make([]string, 0, len(known))
	for k := range known {
		knownKeys = append(knownKeys, k)
	}
	sort.Strings(knownKeys)
	for _, k := range knownKeys {
		entry := known[k]
		switch {
		case entry.count <= 0:
			bad = append(bad, fmt.Sprintf("%s: invalid ratchet count %d — remove the line (the list only shrinks)", k, entry.count))
		case counts[k] == 0:
			bad = append(bad, fmt.Sprintf("%s: no longer appears in code — remove the line (the list only shrinks)", k))
		case counts[k] < entry.count:
			bad = append(bad, fmt.Sprintf("%s: found %d occurrence(s), ratchet lists %d — lower the count (the list only shrinks)", k, counts[k], entry.count))
		}
	}

	return bad
}

// TestToolNameBranches_OnlyShrink rejects new tool-name comparisons and
// switch cases in the shared layers listed in toolNameBranchFiles.
func TestToolNameBranches_OnlyShrink(t *testing.T) {
	if len(toolNameBranchesKnown) != 0 {
		t.Fatal("tool name branches must stay empty")
	}
	root := filepath.Join("..", "..")
	toolNames := registeredToolNames(t)
	var allHits []toolNameBranchHit
	for _, rel := range toolNameBranchFiles {
		src, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		hits, err := findToolNameBranchesInSource(rel, src, toolNames)
		if err != nil {
			t.Fatalf("parse %s: %v", rel, err)
		}
		allHits = append(allHits, hits...)
	}
	for _, msg := range diffToolNameBranches(allHits, toolNameBranchesKnown) {
		t.Error(msg)
	}
}

type gateK8sHit struct {
	pos    string
	kind   string
	value  string
	marker string
}

var gateK8sMarkers = []string{"kubernetes", "node_pool", "nodepool", "k8s", "kube"}

func matchGateK8sMarker(s string) (string, bool) {
	low := strings.ToLower(s)
	for _, m := range gateK8sMarkers {
		if strings.Contains(low, m) {
			return m, true
		}
	}
	return "", false
}

func findGateK8sRefsInSource(rel string, src []byte) ([]gateK8sHit, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, rel, src, 0)
	if err != nil {
		return nil, err
	}
	return findGateK8sRefs(fset, f), nil
}

func findGateK8sRefs(fset *token.FileSet, f *ast.File) []gateK8sHit {
	var hits []gateK8sHit
	ast.Inspect(f, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.Ident:
			if m, ok := matchGateK8sMarker(x.Name); ok {
				hits = append(hits, gateK8sHit{
					pos:    fset.Position(x.Pos()).String(),
					kind:   "identifier",
					value:  x.Name,
					marker: m,
				})
			}
		case *ast.BasicLit:
			if x.Kind != token.STRING {
				return true
			}
			val, err := strconv.Unquote(x.Value)
			if err != nil {
				val = x.Value
			}
			if m, ok := matchGateK8sMarker(val); ok {
				hits = append(hits, gateK8sHit{
					pos:    fset.Position(x.Pos()).String(),
					kind:   "string literal",
					value:  val,
					marker: m,
				})
			}
		}
		return true
	})
	return hits
}

// TestGateGo_NoK8sCode ensures internal/tools/gate.go stays free of
// Kubernetes-specific code (criterion 4: tool-specific logic belongs in its
// own tool file, never in the consent gate).
func TestGateGo_NoK8sCode(t *testing.T) {
	root := filepath.Join("..", "..")
	src, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(gateFile)))
	if err != nil {
		t.Fatalf("read %s: %v", gateFile, err)
	}
	hits, err := findGateK8sRefsInSource(gateFile, src)
	if err != nil {
		t.Fatalf("parse %s: %v", gateFile, err)
	}
	for _, h := range hits {
		t.Errorf("%s: %s %q contains k8s-specific marker %q in %s — keep tool-specific code out of the consent gate (criterion 4: move k8s logic into its own tool file)", h.pos, h.kind, h.value, h.marker, gateFile)
	}
}

func TestToolNameBranches_DetectsMutants(t *testing.T) {
	toolNames := registeredToolNames(t)

	t.Run("intent_new_compare_vm_delete", func(t *testing.T) {
		src := []byte(`package tools
func check(name string) bool {
	if name == "vm_delete" {
		return true
	}
	return false
}
`)
		hits, err := findToolNameBranchesInSource("internal/tools/intent.go", src, toolNames)
		if err != nil {
			t.Fatal(err)
		}
		if len(hits) != 1 || hits[0].key != "internal/tools/intent.go: check: compare: vm_delete" {
			t.Fatalf("unexpected hits: %+v", hits)
		}
		if bad := diffToolNameBranches(hits, map[string]toolNameBranchEntry{}); len(bad) != 1 {
			t.Fatalf("expected 1 violation, got %v", bad)
		}
	})

	t.Run("intent_new_compare_registered_tool", func(t *testing.T) {
		src := []byte(`package tools
func check(name string) bool {
	if name == "vm_reboot" {
		return true
	}
	return false
}
`)
		hits, err := findToolNameBranchesInSource("internal/tools/intent.go", src, toolNames)
		if err != nil {
			t.Fatal(err)
		}
		if len(hits) != 1 || hits[0].key != "internal/tools/intent.go: check: compare: vm_reboot" {
			t.Fatalf("unexpected hits: %+v", hits)
		}
		if bad := diffToolNameBranches(hits, toolNameBranchesKnown); len(bad) == 0 {
			t.Fatalf("expected violation against toolNameBranchesKnown, got none")
		}
	})

	t.Run("completion_new_case_disk_delete", func(t *testing.T) {
		src := []byte(`package tools
func complete(tool string) string {
	switch tool {
	case "disk_delete":
		return "disk_list"
	}
	return ""
}
`)
		hits, err := findToolNameBranchesInSource("internal/tools/completion.go", src, toolNames)
		if err != nil {
			t.Fatal(err)
		}
		if len(hits) != 1 || hits[0].key != "internal/tools/completion.go: complete: case: disk_delete" {
			t.Fatalf("unexpected hits: %+v", hits)
		}
		if bad := diffToolNameBranches(hits, map[string]toolNameBranchEntry{}); len(bad) != 1 {
			t.Fatalf("expected 1 violation, got %v", bad)
		}
	})

	t.Run("intent_targets_new_compare_vpc_create", func(t *testing.T) {
		src := []byte(`package tools
func resolveTarget(tool string) bool {
	if tool == "vpc_create" || "vpc_create" != tool {
		return true
	}
	return false
}
`)
		hits, err := findToolNameBranchesInSource("internal/tools/intent_targets.go", src, toolNames)
		if err != nil {
			t.Fatal(err)
		}
		if len(hits) != 2 {
			t.Fatalf("expected 2 hits, got %+v", hits)
		}
		for _, h := range hits {
			if h.key != "internal/tools/intent_targets.go: resolveTarget: compare: vpc_create" {
				t.Fatalf("unexpected hit key: %+v", h)
			}
		}
		if bad := diffToolNameBranches(hits, map[string]toolNameBranchEntry{}); len(bad) != 1 {
			t.Fatalf("expected 1 violation, got %v", bad)
		}
	})

	t.Run("func_lit_in_var_decl", func(t *testing.T) {
		src := []byte(`package tools
var (
	first = 1
	hook = func(tool string) bool {
		return tool == "vpc_create"
	}
)
`)
		hits, err := findToolNameBranchesInSource("internal/tools/intent.go", src, toolNames)
		if err != nil {
			t.Fatal(err)
		}
		if len(hits) != 1 || hits[0].key != "internal/tools/intent.go: hook: compare: vpc_create" {
			t.Fatalf("unexpected hits: %+v", hits)
		}
	})

	t.Run("equal_fold_and_compound_tool_arg", func(t *testing.T) {
		src := []byte(`package tools
import "strings"
func check(tool, pair string) bool {
	if strings.EqualFold(tool, "vm_delete") || strings.EqualFold("VM_CREATE", tool) || strings.EqualFold(tool, "login") {
		return true
	}
	if pair == "s3_get key" {
		return true
	}
	switch pair {
	case "disk_delete disk_id":
		return true
	}
	return false
}
`)
		hits, err := findToolNameBranchesInSource("internal/tools/completion.go", src, toolNames)
		if err != nil {
			t.Fatal(err)
		}
		wantKeys := []string{
			"internal/tools/completion.go: check: compare: vm_delete",
			"internal/tools/completion.go: check: compare: vm_create",
			"internal/tools/completion.go: check: compare: login",
			"internal/tools/completion.go: check: compare: s3_get key",
			"internal/tools/completion.go: check: case: disk_delete disk_id",
		}
		if len(hits) != len(wantKeys) {
			t.Fatalf("expected %d hits, got %+v", len(wantKeys), hits)
		}
		for i, want := range wantKeys {
			if hits[i].key != want {
				t.Fatalf("hit[%d]: got %q, want %q", i, hits[i].key, want)
			}
		}
		if bad := diffToolNameBranches(hits, map[string]toolNameBranchEntry{}); len(bad) != len(wantKeys) {
			t.Fatalf("expected %d violations, got %v", len(wantKeys), bad)
		}
	})

	t.Run("neutral_strings_do_not_trigger", func(t *testing.T) {
		src := []byte(`package tools
import "strings"
func neutral(status, field string) bool {
	if status == "creating" || status == "updating" || field == "name" || strings.EqualFold(status, "creating") || field == "confirmed key" {
		return true
	}
	switch field {
	case "confirmed", "vm_id", "confirmation_required":
		return true
	}
	return false
}
`)
		hits, err := findToolNameBranchesInSource("internal/tools/intent.go", src, toolNames)
		if err != nil {
			t.Fatal(err)
		}
		if len(hits) != 0 {
			t.Fatalf("expected 0 hits for neutral literals, got %+v", hits)
		}
	})

	t.Run("shrink_and_count_growth_detected", func(t *testing.T) {
		known := map[string]toolNameBranchEntry{
			"internal/tools/intent.go: f: compare: deploy":    {1, "legacy"},
			"internal/tools/intent.go: f: compare: ca_delete": {2, "legacy"},
		}
		// Only one ca_delete and no deploy -> both stale/shrunk entries must fail.
		shrunk := []toolNameBranchHit{
			{key: "internal/tools/intent.go: f: compare: ca_delete", pos: "internal/tools/intent.go:10:1", kind: "compare", tool: "ca_delete"},
		}
		bad := diffToolNameBranches(shrunk, known)
		if len(bad) != 2 {
			t.Fatalf("expected 2 shrink errors, got %v", bad)
		}

		// Three ca_delete occurrences when ratchet allows 2 -> growth must fail.
		grown := []toolNameBranchHit{
			{key: "internal/tools/intent.go: f: compare: deploy", pos: "internal/tools/intent.go:5:1", kind: "compare", tool: "deploy"},
			{key: "internal/tools/intent.go: f: compare: ca_delete", pos: "internal/tools/intent.go:10:1", kind: "compare", tool: "ca_delete"},
			{key: "internal/tools/intent.go: f: compare: ca_delete", pos: "internal/tools/intent.go:11:1", kind: "compare", tool: "ca_delete"},
			{key: "internal/tools/intent.go: f: compare: ca_delete", pos: "internal/tools/intent.go:12:1", kind: "compare", tool: "ca_delete"},
		}
		bad = diffToolNameBranches(grown, known)
		if len(bad) != 1 || !strings.Contains(bad[0], "found 3") {
			t.Fatalf("expected 1 count-growth error, got %v", bad)
		}
	})
}

func TestGateGo_NoK8sCode_DetectsMutants(t *testing.T) {
	t.Run("detects_k8s_identifier_and_literal", func(t *testing.T) {
		src := []byte(`package tools
func reserveK8sUpgrade(tool string) bool {
	return tool == "k8s_upgrade"
}
`)
		hits, err := findGateK8sRefsInSource(gateFile, src)
		if err != nil {
			t.Fatal(err)
		}
		if len(hits) != 2 {
			t.Fatalf("expected 2 hits (ident + literal), got %+v", hits)
		}
	})

	t.Run("detects_kubernetes_nodepool_kube_case_insensitive", func(t *testing.T) {
		src := []byte(`package tools
func check(NodePoolID string) string {
	_ = "Kubernetes"
	_ = "node_pool"
	kubeClient := NodePoolID
	return kubeClient
}
`)
		hits, err := findGateK8sRefsInSource(gateFile, src)
		if err != nil {
			t.Fatal(err)
		}
		if len(hits) < 4 {
			t.Fatalf("expected at least 4 hits, got %+v", hits)
		}
	})

	t.Run("neutral_gate_code_passes", func(t *testing.T) {
		src := []byte(`package tools
// Generic consent gate.
func gate(args map[string]any) bool {
	confirmed, _ := args["confirmed"].(bool)
	return confirmed
}
`)
		hits, err := findGateK8sRefsInSource(gateFile, src)
		if err != nil {
			t.Fatal(err)
		}
		if len(hits) != 0 {
			t.Fatalf("expected 0 hits for neutral gate code, got %+v", hits)
		}
	})
}

func TestToolNameBranches_Map(t *testing.T) {
	hits, err := findToolNameBranchesInSource("internal/tools/tools_disk.go", []byte(`package tools
 var strict = map[string]bool{"vm_start":true, "vm_stop":true}
 var decls = map[string]int{"vm_start":1, "vm_stop":2}
 func f(){ _ = map[string]int{"vm_start":1, "state":2}
 _ = map[string]int{"vm_start":1, "vm_stop":2} }
`), registeredToolNames(t))
	if err != nil || len(hits) != 2 || hits[0].kind != "map" || hits[1].kind != "map" {
		t.Fatalf("hits=%+v err=%v", hits, err)
	}
}

func TestToolNameBranches_SlicesContains(t *testing.T) {
	src := []byte(`package tools
import "slices"
func check(names []string, name string) bool {
	return slices.Contains(names,"vm_reboot") || slices.Contains([]string{"vm_stop","other"},name) || slices.Contains(names,"confirmed")
}`)
	hits, err := findToolNameBranchesInSource("internal/tools/intent.go", src, registeredToolNames(t))
	if err != nil || len(hits) != 2 || hits[0].tool != "vm_reboot" || hits[1].tool != "vm_stop" || len(diffToolNameBranches(hits, toolNameBranchesKnown)) != 2 {
		t.Fatalf("unexpected hits: %+v, %v", hits, err)
	}
}
