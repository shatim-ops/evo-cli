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
	"sort"
	"strconv"
	"strings"
	"testing"
)

// execSites are the places of production code that start a process:
// "file<TAB>function" → what they run and why. Anything else that starts
// one fails the build.
var execSites = map[string]string{
	"internal/cli/login.go\tbrowserCommand": "system browser opener for the login URL, with config.BrowserChildEnv",
	"internal/kubetools/kubetools.go\trun":  "kubectl or helm (execTools), with KUBECONFIG and an env without evo's secrets (config.KubeChildEnv)",
}

// execTools are the programs evo runs, by the name the site above is
// given: the workload tools of Managed Kubernetes, which evo drives and
// does not reimplement (internal/kubetools).
var execTools = map[string]bool{"kubectl": true, "helm": true}

// processStarts are the calls that start a process, by package path.
// LookPath is not one: finding a file in PATH runs nothing.
var processStarts = map[string]map[string]bool{
	"os/exec":                  {"Command": true, "CommandContext": true},
	"os":                       {"StartProcess": true},
	"syscall":                  {"Exec": true, "ForkExec": true, "StartProcess": true},
	"golang.org/x/sys/unix":    {"Exec": true, "ForkExec": true},
	"golang.org/x/sys/windows": {"CreateProcess": true, "CreateProcessAsUser": true},
}

// The finding on #771 («1.7 — релиз», 03.11; release plan 1.7, block A):
// evo doctor ran the second evo it found in PATH to read its version, with
// the whole environment — the access key went to a file evo does not own.
// evo runs no file it finds in PATH but the declared tools: a process is
// started only in execSites (an exec.Cmd literal counts as a start too),
// and the kubetools site runs a name of execTools, given as a literal by
// every caller. Reading a file (debug/buildinfo) or finding it
// (exec.LookPath) is not running it.
func TestExec_NoForeignFileFromPATH(t *testing.T) {
	root := filepath.Join("..", "..")
	found := map[string][]string{}
	var bad []string
	for _, dir := range []string{"cmd", "internal"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, path)
			rel = filepath.ToSlash(rel)
			collectExecSites(fset, f, rel, found)
			if rel == "internal/kubetools/kubetools.go" {
				bad = append(bad, checkToolNames(fset, f)...)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for k, at := range found {
		if _, ok := execSites[k]; !ok {
			bad = append(bad, strings.Replace(k, "\t", ": ", 1)+" starts a process outside execSites — evo runs no file it finds in PATH but the declared tools (#771); read the file instead (debug/buildinfo), or declare the site with why:\n    "+strings.Join(at, "\n    "))
		}
	}
	for k := range execSites {
		if _, ok := found[k]; !ok {
			bad = append(bad, strings.Replace(k, "\t", ": ", 1)+": in execSites, but starts no process there; take the line out")
		}
	}
	sort.Strings(bad)
	for _, b := range bad {
		t.Error(b)
	}
}

// Only the actual result node is allowed. A parameter, local type or
// nested function mentioning Cmd has a different node, even in login.go.
func browserResult(f *ast.File, path string) *ast.SelectorExpr {
	if path != "internal/cli/login.go" {
		return nil
	}
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Recv != nil || fn.Name.Name != "browserCommand" || fn.Type.Results == nil || len(fn.Type.Results.List) != 1 {
			continue
		}
		field := fn.Type.Results.List[0]
		ptr, ok := field.Type.(*ast.StarExpr)
		if !ok || len(field.Names) > 1 {
			return nil
		}
		sel, _ := ptr.X.(*ast.SelectorExpr)
		return sel
	}
	return nil
}

// A package initializer, including a function stored in a variable,
// has no approved function site. Inspect the whole file, not just bodies.
func collectExecSites(fset *token.FileSet, f *ast.File, rel string, found map[string][]string) {
	local := importNames(f)
	result := browserResult(f, rel)
	ast.PreorderStack(f, nil, func(n ast.Node, stack []ast.Node) bool {
		var what string
		switch x := n.(type) {
		case *ast.SelectorExpr:
			if id, ok := x.X.(*ast.Ident); ok {
				pkg := local[id.Name]
				if processStarts[pkg][x.Sel.Name] || pkg == "os/exec" && x.Sel.Name == "Cmd" && x != result {
					what = pkg + "." + x.Sel.Name
				}
			}
		}
		if what != "" {
			site := "<package>"
			for _, parent := range stack {
				if fd, ok := parent.(*ast.FuncDecl); ok {
					site = funcName(fd)
					break
				}
			}
			if what == "os/exec.Cmd" {
				// No constructor approval permits a raw command, even
				// within an approved function.
				site = "<package>"
			}
			key := rel + "\t" + site
			found[key] = append(found[key], fset.Position(n.Pos()).String()+": "+what)
		}
		return true
	})
}

func TestExec_CommandType(t *testing.T) {
	const src = `package cli
import ex "os/exec"
func browserCommand() *ex.Cmd {
  var c ex.Cmd
  _ = new(ex.Cmd)
  _ = func() *ex.Cmd {return nil}
  return &ex.Cmd{}
}`
	fs := token.NewFileSet()
	f, err := parser.ParseFile(fs, "login.go", src, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"internal/cli/login.go", "internal/kubetools/kubetools.go", "internal/other.go"} {
		found := map[string][]string{}
		collectExecSites(fs, f, path, found)
		want := 5
		if path == "internal/cli/login.go" {
			want = 4
		}
		if len(found[path+"\t<package>"]) != want || len(unsafeChildCommands(f, path)) != want {
			t.Errorf("%s: %v", path, found)
		}
	}
}

func TestExec_PackageInitializers(t *testing.T) {
	const src = `package cli
import ex "os/exec"
var raw = ex.Command("raw")
var openBrowser = func() { ex.CommandContext(ctx, "browser").Start() }
var literal = &ex.Cmd{}
func browserCommand() { ex.Command("approved") }`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "login.go", src, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	found := map[string][]string{}
	const path = "internal/cli/login.go"
	collectExecSites(fset, f, path, found)
	if len(found[path+"\t<package>"]) != 3 || len(found[path+"\tbrowserCommand"]) != 1 {
		t.Fatalf("misclassified exec sites: %v", found)
	}
}

// importNames maps the local name of each import to its path.
func importNames(f *ast.File) map[string]string {
	out := map[string]string{}
	for _, im := range f.Imports {
		p, _ := strconv.Unquote(im.Path.Value)
		name := p[strings.LastIndex(p, "/")+1:]
		if im.Name != nil {
			name = im.Name.Name
		}
		out[name] = p
	}
	return out
}

// checkToolNames holds the one site to execTools: every call of run in
// kubetools gives the program's name (its fifth argument) as a literal of
// execTools, not a name from a caller.
func checkToolNames(fset *token.FileSet, f *ast.File) []string {
	var bad []string
	calls := 0
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if id, ok := call.Fun.(*ast.Ident); !ok || id.Name != "run" {
			return true
		}
		calls++
		at := fset.Position(call.Pos()).String()
		if len(call.Args) < 5 {
			return true
		}
		lit, ok := call.Args[4].(*ast.BasicLit)
		name, err := "", error(nil)
		if ok && lit.Kind == token.STRING {
			name, err = strconv.Unquote(lit.Value)
		}
		if !ok || err != nil || !execTools[name] {
			bad = append(bad, at+": kubetools.run is given a program that is not a literal of execTools (kubectl, helm)")
		}
		return true
	})
	if calls == 0 {
		bad = append(bad, "internal/kubetools/kubetools.go: no call of run — the check of the program's name sees nothing; follow the site")
	}
	return bad
}
