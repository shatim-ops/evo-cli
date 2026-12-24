// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package testrules

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// Require an unconditional assignment on the same command immediately
// after construction. A filter elsewhere in the function is no evidence.
// Inspect selectors too so an alias of the constructor cannot bypass this.
func unsafeChildCommands(f *ast.File, path string) []token.Pos {
	local := importNames(f)
	allowed := path == "internal/cli/login.go" || path == "internal/kubetools/kubetools.go"
	for _, imp := range f.Imports {
		name, _ := strconv.Unquote(imp.Path.Value)
		if imp.Name != nil && imp.Name.Name == "." && processStarts[name] != nil {
			return []token.Pos{imp.Pos()}
		}
	}
	safe := map[ast.Expr]bool{}
	allowedWrites := map[*ast.AssignStmt]bool{}
	var bad []token.Pos
	ast.PreorderStack(f, nil, func(node ast.Node, stack []ast.Node) bool {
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
				if pkg, ok := fn.X.(*ast.Ident); allowed && ok && local[pkg.Name] == "github.com/shatim-ops/evo-cli/internal/config" {
					safe[create.Fun] = true
					allowedWrites[set] = true
					// kubetools may append exactly its two local settings
					// immediately after filtering. Never bless arbitrary append.
					if path == "internal/kubetools/kubetools.go" && i+1 < len(n.List) {
						if extra, ok := n.List[i+1].(*ast.AssignStmt); ok && kubeEnvSettings(extra, id.Name) {
							allowedWrites[extra] = true
						}
					}
				}
			}
		case *ast.AssignStmt:
			if allowedWrites[n] {
				for x := range ast.Preorder(n) {
					if sel, ok := x.(*ast.SelectorExpr); ok && sel.Sel.Name == "Env" {
						safe[sel] = true
					}
				}
			}
		case *ast.SelectorExpr:
			if safe[n] {
				return true
			}
			pkg, ok := n.X.(*ast.Ident)
			if ok {
				path := local[pkg.Name]
				if processStarts[path][n.Sel.Name] || path == "os/exec" && n.Sel.Name == "Cmd" && !allowed {
					bad = append(bad, n.Pos())
				}
			}
			// An Env slice can escape through indexing, taking its address or
			// copying the slice header, even without importing os/exec.
			parent := stack[len(stack)-1]
			if call, ok := parent.(*ast.CallExpr); ok && (types.ExprString(call.Fun) == "len" || types.ExprString(call.Fun) == "cap") {
				return true
			}
			if stmt, ok := parent.(*ast.RangeStmt); ok && stmt.X == n {
				return true
			}
			if n.Sel.Name == "Env" && !(ok && local[pkg.Name] == "github.com/shatim-ops/evo-cli/internal/containerapp") {
				bad = append(bad, n.Pos())
			}
		}
		return true
	})
	return bad
}

func kubeEnvSettings(set *ast.AssignStmt, name string) bool {
	return set.Tok == token.ASSIGN && len(set.Lhs) == 1 && len(set.Rhs) == 1 &&
		types.ExprString(set.Lhs[0]) == name+".Env" &&
		types.ExprString(set.Rhs[0]) == "append("+name+`.Env, "KUBERC=off", "KUBECONFIG=" + f.Name())`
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
		rel, _ := filepath.Rel(root, path)
		for _, pos := range unsafeChildCommands(f, filepath.ToSlash(rel)) {
			t.Errorf("%s: set cmd.Env = config.ChildEnv() immediately after construction and do not overwrite it", fset.Position(pos))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestChildEnv_Mutants(t *testing.T) {
	for _, body := range []string{
		"", // positive control: only the clean command below
		`clean.Env = os.Environ()`,
		`if retry {clean.Env = nil}`,
		`alias := clean; alias.Env = os.Environ()`,
		`clean.Env = append(clean.Env, os.Environ()...)`,
		`clean.Env, err = os.Environ(), nil`,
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
		if got := unsafeChildCommands(f, "internal/cli/login.go"); (len(got) == 0) != (body == "") {
			t.Errorf("%s: found %d unsafe calls", body, len(got))
		}
	}
}

func TestChildEnv_Bypasses(t *testing.T) {
	for _, body := range []string{"var c ex.Cmd", "c:=new(ex.Cmd)", "c:=&ex.Cmd{Env:raw}", "start:=o.StartProcess", "s.Exec()", "w.CreateProcess()", "ptr:=&cmd.Env", "cmd.Env[0]=secret", "cmd.Env=raw", "alias:=cmd.Env;alias[0]=secret"} {
		src := "package p\n"
		if !strings.Contains(body, "cmd.Env") {
			src += `import (ex "os/exec"; o "os"; s "syscall"; w "golang.org/x/sys/windows")` + "\n"
		}
		f, err := parser.ParseFile(token.NewFileSet(), "mutant.go", src+"func launch(){"+body+"}", 0)
		if err != nil {
			t.Fatal(err)
		}
		if len(unsafeChildCommands(f, "internal/other.go")) == 0 {
			t.Errorf("missed %s", body)
		}
	}
}
