// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package testrules

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var readyConsentHintRE = regexp.MustCompile(`(?i)(\bconfirmed\s*[:=]\s*true\b|"confirmed"\s*:\s*true)`)

// hintConsentScope are the packages whose error hints and user-facing refusal
// guidance reach agents over CLI or MCP.
var hintConsentScope = []string{
	"internal/tools",
	"internal/engine",
	"internal/errors",
	"internal/kubetools",
	"internal/confirm",
}

// findReadyConsentHints checks both human-facing hints and the arguments
// of a suggested next call. Neither may supply the user's approval.
func findReadyConsentHints(fset *token.FileSet, f *ast.File) []string {
	var bad []string
	checkExpr := func(pos token.Pos, e ast.Expr, where string) {
		ast.Inspect(e, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.KeyValueExpr:
				key, _ := concat(x.Key)
				value, ok := ast.Unparen(x.Value).(*ast.Ident)
				if strings.EqualFold(key, "confirmed") && ok && value.Name == "true" {
					bad = append(bad, fset.Position(x.Pos()).String()+" ("+where+"): confirmed=true")
				}
			case *ast.BinaryExpr, *ast.BasicLit:
				if s, ok := concat(n.(ast.Expr)); ok {
					if readyConsentHintRE.MatchString(s) {
						bad = append(bad, fset.Position(pos).String()+" ("+where+"): "+s)
					}
					return false
				}
			}
			return true
		})
	}
	ast.Inspect(f, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.KeyValueExpr:
			if key, _ := concat(x.Key); key == "hint" || key == "next_args" {
				checkExpr(x.Pos(), x.Value, key)
			} else if id, ok := x.Key.(*ast.Ident); ok && (id.Name == "Hint" || id.Name == "NextArgs") {
				checkExpr(x.Pos(), x.Value, id.Name)
			}
		case *ast.AssignStmt:
			for i, lhs := range x.Lhs {
				if i >= len(x.Rhs) {
					continue
				}
				switch l := lhs.(type) {
				case *ast.IndexExpr:
					if key, _ := concat(l.Index); key == "hint" || key == "next_args" {
						checkExpr(l.Pos(), x.Rhs[i], key)
					}
				case *ast.SelectorExpr:
					if l.Sel.Name == "Hint" || l.Sel.Name == "NextArgs" {
						checkExpr(l.Pos(), x.Rhs[i], l.Sel.Name)
					}
				}
			}
		case *ast.CallExpr:
			sel, ok := x.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			// clierrors.New(code, msg, hint) or clierrors.Wrap(code, msg, hint, err)
			if (sel.Sel.Name == "New" || sel.Sel.Name == "Wrap") && len(x.Args) >= 3 {
				if pkg, ok := sel.X.(*ast.Ident); ok && (pkg.Name == "clierrors" || pkg.Name == "clerrors" || pkg.Name == "errors") {
					checkExpr(x.Args[2].Pos(), x.Args[2], pkg.Name+"."+sel.Sel.Name+" hint")
				}
			}
		}
		return true
	})
	return bad
}

// TestHints_NoConfirmedTrue ensures no hint in production code hands the model
// ready consent (confirmed=true).
func TestHints_NoConfirmedTrue(t *testing.T) {
	root := filepath.Join("..", "..")
	filesChecked := 0
	for _, dir := range hintConsentScope {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return err
			}
			filesChecked++
			for _, hit := range findReadyConsentHints(fset, f) {
				t.Errorf("hint or next arguments carry ready consent: %s", hit)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if filesChecked < 50 {
		t.Fatalf("only %d files scanned; scope check broken", filesChecked)
	}
}

// TestHints_NoConfirmedTrue_CatchesMutant proves the AST invariant detects
// synthetic mutants introducing confirmed=true into hints or next_args.
func TestHints_NoConfirmedTrue_CatchesMutant(t *testing.T) {
	mutant := `package p
func f(m map[string]any) {
	_ = map[string]any{"hint": "Retry with confirmed=true"}
	m["hint"] = "Pass " + "\"confirmed\": true"
	_ = CLIError{Hint: "Call again with confirmed=true"}
	_ = clierrors.New("USAGE", "bad", "Repeat with confirmed=true")
	_ = map[string]any{"next_args": map[string]any{"confirmed": true}}
	_ = Reply{NextArgs: map[string]any{"CONFIRMED": true}}
	m["next_args"] = "confirmed=" + "true"
	reply.NextArgs = "confirmed: true"
}`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "mutant.go", mutant, 0)
	if err != nil {
		t.Fatal(err)
	}
	hits := findReadyConsentHints(fset, f)
	if len(hits) != 8 {
		t.Fatalf("expected 8 mutant hits, got %d: %v", len(hits), hits)
	}

	clean := `package p
func g(m map[string]any) {
	_ = map[string]any{"hint": "Ask the person before retrying."}
	m["hint"] = "Read vm_list first."
	_ = CLIError{Hint: "Check project_id."}
	_ = clierrors.New("USAGE", "bad", "Pass a valid UUID.")
	_ = map[string]any{"next_args": map[string]any{"vm_id": "v-1"}}
	_ = Reply{NextArgs: map[string]any{"confirmed": false}}
	m["next_args"] = "confirmed=false"
	reply.NextArgs = map[string]any{"wait": true}
	_ = map[string]any{"confirmed": true}
}`
	fset2 := token.NewFileSet()
	f2, err := parser.ParseFile(fset2, "clean.go", clean, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := findReadyConsentHints(fset2, f2); len(got) != 0 {
		t.Errorf("clean code triggered false positives: %v", got)
	}
}
