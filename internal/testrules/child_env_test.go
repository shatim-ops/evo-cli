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
	"strings"
	"testing"
)

// Require an unconditional assignment on the same command immediately
// after construction. A filter elsewhere in the function is no evidence.
// Inspect selectors too so an alias of the constructor cannot bypass this.
func unsafeChildCommands(f *ast.File) []token.Pos {
	local := importNames(f)
	if local["."] == "os/exec" {
		return []token.Pos{f.Pos()}
	}
	safe := map[ast.Expr]bool{}
	var bad []token.Pos
	for node := range ast.Preorder(f) {
		switch n := node.(type) {
		case *ast.BlockStmt:
			for i := 1; i < len(n.List); i++ {
				init, ok := n.List[i-1].(*ast.AssignStmt)
				set, okSet := n.List[i].(*ast.AssignStmt)
				if !ok || !okSet || len(init.Lhs) != 1 || len(init.Rhs) != 1 || len(set.Lhs) != 1 || len(set.Rhs) != 1 {
					continue
				}
				id, ok := init.Lhs[0].(*ast.Ident)
				create, called := init.Rhs[0].(*ast.CallExpr)
				lhs, field := set.Lhs[0].(*ast.SelectorExpr)
				rhs, filtered := set.Rhs[0].(*ast.CallExpr)
				if !ok || !called || !field || !filtered || lhs.Sel.Name != "Env" || set.Tok != token.ASSIGN {
					continue
				}
				recv, ok := lhs.X.(*ast.Ident)
				fn, sel := rhs.Fun.(*ast.SelectorExpr)
				if !ok || recv.Name != id.Name || !sel || fn.Sel.Name != "ChildEnv" {
					continue
				}
				if pkg, ok := fn.X.(*ast.Ident); ok && local[pkg.Name] == "github.com/shatim-ops/evo-cli/internal/config" {
					safe[create.Fun] = true
				}
			}
		case *ast.SelectorExpr:
			if pkg, ok := n.X.(*ast.Ident); ok && local[pkg.Name] == "os/exec" && processStarts["os/exec"][n.Sel.Name] && !safe[n] {
				bad = append(bad, n.Pos())
			}
		}
	}
	return bad
}

func TestChildEnv_AllCommands(t *testing.T) {
	root := filepath.Join("..", "..")
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (d.Name() == ".git" || d.Name() == "vendor" || d.Name() == "node_modules") {
			return filepath.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		for _, pos := range unsafeChildCommands(f) {
			t.Errorf("%s: set cmd.Env = config.ChildEnv() immediately after construction", fset.Position(pos))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestChildEnv_Mutants(t *testing.T) {
	for _, body := range []string{
		`ex.Command("raw").Start()`,
		`cmd := ex.CommandContext(ctx,"raw"); other.Env = config.ChildEnv()`,
		`cmd := ex.Command("raw"); cmd.Start(); cmd.Env = config.ChildEnv()`,
		`cmd := ex.Command("raw"); cmd.Env = os.Environ()`,
		`makeCmd := ex.Command; makeCmd("raw")`,
	} {
		f, err := parser.ParseFile(token.NewFileSet(), "mutant.go", `package p
import ex "os/exec"
import "github.com/shatim-ops/evo-cli/internal/config"
var launch = func(){ clean := ex.Command("ok"); clean.Env = config.ChildEnv(); `+body+` }`, 0)
		if err != nil {
			t.Fatal(err)
		}
		if got := unsafeChildCommands(f); len(got) != 1 {
			t.Errorf("%s: found %d unsafe calls", body, len(got))
		}
	}
}
