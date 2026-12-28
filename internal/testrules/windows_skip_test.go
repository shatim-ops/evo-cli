// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package testrules

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A declaration covers one skip site. A second one in the same function
// needs review too, even when it is hidden inside a subtest.
var declaredWindowsSkips = map[string]string{
	"internal/bootstrap/install_break_r4_test.go:runBreakInstall":                                  "the install script runs on a Linux VM",
	"internal/bootstrap/install_break_r4_test.go:TestBreakR4_R4_18_CloudInitWaitIsBounded":         "the install script runs on a Linux VM",
	"internal/bootstrap/install_run_test.go:runInstall":                                            "the install script runs on a Linux VM",
	"internal/bootstrap/install_why_test.go:TestRunWhy_NamesTheKillTheStepAndTheTime":              "no POSIX sh",
	"internal/cli/agent_test.go:TestAgentSetup_RulesMode":                                          "no Unix modes",
	"internal/cli/agent_test.go:TestAgentSetup_OpenCode":                                           "no symbolic links here",
	"internal/cli/doctor_path_test.go:TestDoctor_OtherEvoLinkedTwiceNamedOnce":                     "symbolic links need a privilege on Windows",
	"internal/cli/doctor_path_test.go:TestDoctor_OtherEvoIsNotRun":                                 "a shell script is not an evo PATHEXT finds",
	"internal/cli/sec_sshkey_test.go:TestSSHKey_ExistingLooseFileGetsPrivateMode":                  "права 0600 на Windows не выставляются",
	"internal/config/config_test.go:TestSaveProfile_FileModes":                                     "Unix file modes are not enforced on Windows",
	"internal/config/config_test.go:TestReadCredentials_WarnsOnLooseMode":                          "Unix file modes are not enforced on Windows",
	"internal/config/sec_dir_test.go:TestReadCredentials_WarnsOnWritableDir":                       "Unix file modes are not enforced on Windows",
	"internal/engine/compose_path_test.go:TestComposeRefusal_SameFileUnderAnotherName":             "symbolic links need a privilege on Windows",
	"internal/engine/r2_state_test.go:TestDestroy_SymlinkedDataDirRefused":                         "directory symlink is not a file mode Lstat can reject the same way",
	"internal/gateway/mount_test.go:TestUnsafeDirectoryAndFiles":                                   "Unix modes",
	"internal/gateway/token_test.go:TestTokenSources":                                              "symlink privilege unavailable on Windows",
	"internal/history/history_test.go:TestAppend_ALinkIsRefused":                                   "symbolic links need a privilege on Windows",
	"internal/httpretry/record_test.go:TestRecordAnswers_NotThroughALink":                          "symlinks need a privilege on Windows",
	"internal/httpretry/record_test.go:TestRecordAnswers_ExistingFileIs0600":                       "Windows has no Unix modes",
	"internal/loginworld/probe_script_test.go:TestLoginWorld_ProbeScript":                          "the probe is a bash script for macOS and Linux",
	"internal/loginworld/probe_script_test.go:TestLoginWorld_ProbeScriptExtraRefused":              "the probe is a bash script for macOS and Linux",
	"internal/mcp/project_provision_test.go:TestProjectProvisionStream":                            "private access file requires Unix modes over stdio",
	"internal/repolayout/install_sh_test.go:TestInstallSh_CompletionFilesAndUninstall":             "install.sh is for Linux and macOS",
	"internal/repolayout/install_sh_test.go:TestInstallSh_NoBrokenPipeOnEarlyReaderClose":          "install.sh is for Linux and macOS",
	"internal/repolayout/install_sh_test.go:TestInstallSh_OnlyInstalledShellsAndBashCompletion":    "install.sh is for Linux and macOS",
	"internal/repolayout/install_sh_test.go:TestInstallSh_ZshrcSymlinkUntouched":                   "install.sh is for Linux and macOS",
	"internal/repolayout/install_sh_test.go:TestInstallSh_PreservesUserCustomCompletions":          "install.sh is for Linux and macOS",
	"internal/repolayout/install_sh_test.go:TestInstallSh_UninstallRemovesLegacyEvoCompletions":    "install.sh is for Linux and macOS",
	"internal/repolayout/install_sh_test.go:TestInstallSh_SkipsZshPluginDirectories":               "install.sh is for Linux and macOS",
	"internal/repolayout/install_sh_test.go:TestInstallSh_XDGStateHomeSafety":                      "install.sh is for Linux and macOS",
	"internal/repolayout/install_sh_test.go:TestInstallSh_NamedPipeDoesNotBlock":                   "install.sh is for Linux and macOS",
	"internal/repolayout/install_sh_test.go:TestInstallSh_HonestCompletionFailureWithoutZshrcEdit": "install.sh is for Linux and macOS",
	"internal/repolayout/install_sh_test.go:TestInstallSh_BashCompletionInNixProfile":              "install.sh is for Linux and macOS",
	"internal/repolayout/install_sh_test.go:TestInstallSh_ManualZshLinesZfuncAndDollarPath":        "install.sh is for Linux and macOS",
	"internal/repolayout/install_sh_test.go:TestInstallSh_CompletionFilesCalledOnce":               "install.sh is for Linux and macOS",
	"internal/repolayout/install_sh_test.go:TestInstallSh_ZshrcUnblockKeepsAnExistingBackup":       "install.sh is for Linux and macOS",
	"internal/stack/sec_store_test.go:TestJobSave_PrivateModes":                                    "Unix permissions only",
	"internal/stack/sec_store_test.go:TestLoadJobRejectsSymlink":                                   "cannot create a symlink on this runner",
	"internal/state/sec_dir_test.go:TestStateDirIsPrivate":                                         "Unix permissions only",
	"internal/state/state_qa_test.go:TestWrite_ConcurrentWritersNeverFailOrCorrupt":                "concurrent rename onto one file is not reliable on Windows",
	"internal/state/state_qa_test.go:TestWrite_ReadOnlyDirIsStateError":                            "directory permissions are not enforced here",
	"internal/workflows/api_rid_test.go:TestScripts_APIRidNamesOnlyRequestIDs":                     "POSIX shell step exercised on Linux",
	"internal/workflows/ci_guards_test.go:TestWorkflows_BuildRejectsWrongCheckout":                 "POSIX shell step exercised on Linux",
	"internal/workflows/ci_guards_test.go:TestWorkflows_CloudE2EAreasFromBranch":                   "POSIX shell step exercised on Linux",
	"internal/workflows/ci_guards_test.go:TestWorkflows_MutationRequiresSelectedFailure":           "POSIX shell step exercised on Linux",
	"internal/workflows/dns_linked_test.go:TestScripts_DNSLinkedKnowsTheRefusalOfEvo":              "POSIX shell step exercised on Linux",
	"internal/workflows/fake_evo_test.go:TestWorkflows_FakeEvoAnswersLikeEvo":                      "POSIX shell step exercised on Linux",
	"internal/workflows/post_destroy_disks_test.go:TestPostDestroyDiskEvidence":                    "POSIX shell step exercised on Linux",
	"internal/workflows/probe_timeouts_test.go:TestNetCleanup_LocalPreflight":                      "POSIX shell step exercised on Linux",
	"internal/workflows/vm_meta_test.go:TestScripts_VMMetaNamesTheErrorOfImageGet":                 "POSIX shell step exercised on Linux",
	"internal/workflows/workflows_test.go:TestWorkflows_BuildMetadata":                             "POSIX shell step exercised on Linux",
	"internal/workflows/workflows_test.go:TestWorkflows_EvoErrPrintsTheRedactedReason":             "POSIX shell step exercised on Linux",
}

// A non-platform predicate (e.g. an error check) can narrow a skip but
// cannot by itself select a Windows branch.
type windowsBranch int

const (
	unrelated  windowsBranch = 0
	onWindows  windowsBranch = 1
	offWindows windowsBranch = -1
)

type windowsScan struct {
	imports    map[string]string
	conditions map[ast.Expr]windowsBranch
}

func (s *windowsScan) goos(e ast.Expr) bool {
	sel, ok := ast.Unparen(e).(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "GOOS" {
		return false
	}
	id, ok := sel.X.(*ast.Ident)
	return ok && id.Obj == nil && s.imports[id.Name] == "runtime"
}

func platformCase(e ast.Expr) windowsBranch {
	name, _ := concat(e)
	switch name {
	case "windows":
		return onWindows
	case "linux", "darwin":
		return offWindows
	}
	return unrelated
}

// Use parser bindings so a shadowed variable cannot inherit a guard from
// another scope. The initializer can itself be a local function literal.
func windowsInitializer(id *ast.Ident) ast.Expr {
	if id.Obj == nil {
		return nil
	}
	switch d := id.Obj.Decl.(type) {
	case *ast.AssignStmt:
		for i, lhs := range d.Lhs {
			if name, ok := lhs.(*ast.Ident); ok && name.Obj == id.Obj && len(d.Lhs) == len(d.Rhs) {
				return d.Rhs[i]
			}
		}
	case *ast.ValueSpec:
		for i, name := range d.Names {
			if name.Obj == id.Obj && len(d.Names) == len(d.Values) {
				return d.Values[i]
			}
		}
	}
	return nil
}

func windowsHelper(call *ast.CallExpr) *ast.BlockStmt {
	fun := ast.Unparen(call.Fun)
	if id, ok := fun.(*ast.Ident); ok && id.Obj != nil {
		if fn, ok := id.Obj.Decl.(*ast.FuncDecl); ok {
			return fn.Body
		}
		fun = ast.Unparen(windowsInitializer(id))
	}
	if fn, ok := fun.(*ast.FuncLit); ok {
		return fn.Body
	}
	return nil
}

func (s *windowsScan) condition(e ast.Expr) windowsBranch {
	if e == nil {
		return unrelated
	}
	e = ast.Unparen(e)
	if result, ok := s.conditions[e]; ok {
		return result
	}
	// Break cycles through recursive helpers.
	s.conditions[e] = unrelated
	result := s.classify(e)
	s.conditions[e] = result
	return result
}

func (s *windowsScan) classify(e ast.Expr) windowsBranch {
	switch x := e.(type) {
	case *ast.Ident:
		return s.condition(windowsInitializer(x))
	case *ast.CallExpr:
		if body := windowsHelper(x); body != nil && len(body.List) != 0 {
			if ret, ok := body.List[len(body.List)-1].(*ast.ReturnStmt); ok && len(ret.Results) == 1 {
				return s.condition(ret.Results[0])
			}
		}
	case *ast.UnaryExpr:
		if x.Op == token.NOT {
			return -s.condition(x.X)
		}
	case *ast.BinaryExpr:
		switch x.Op {
		case token.LAND, token.LOR:
			a, b := s.condition(x.X), s.condition(x.Y)
			if a == unrelated {
				return b
			}
			if b == unrelated {
				return a
			}
			if x.Op == token.LAND {
				return min(a, b)
			}
			return max(a, b)
		case token.EQL, token.NEQ:
			var match windowsBranch
			if s.goos(x.X) {
				match = platformCase(x.Y)
			} else if s.goos(x.Y) {
				match = platformCase(x.X)
			}
			if x.Op == token.NEQ {
				return -match
			}
			return match
		}
	}
	return unrelated
}

// A tagless switch can have several Windows cases, each with its own
// additional predicate. A default is relevant only in a platform switch.
func (s *windowsScan) switchCases(sw *ast.SwitchStmt) []*ast.CaseClause {
	match := s.condition
	if sw.Tag != nil {
		if !s.goos(sw.Tag) {
			return nil
		}
		match = platformCase
	}
	var cases []*ast.CaseClause
	var fallback *ast.CaseClause
	hasPlatform := false
	for _, stmt := range sw.Body.List {
		c := stmt.(*ast.CaseClause)
		if c.List == nil {
			fallback = c
		}
		for _, expr := range c.List {
			branch := match(expr)
			if branch == onWindows {
				cases = append(cases, c)
				break
			}
			hasPlatform = hasPlatform || branch == offWindows
		}
	}
	if len(cases) == 0 && hasPlatform && fallback != nil {
		cases = append(cases, fallback)
	}
	return cases
}

func isTestingT(field *ast.Field) bool {
	ptr, ok := field.Type.(*ast.StarExpr)
	return ok && isSel(ptr.X, "testing", "T")
}

func testingReceiver(e ast.Expr) bool {
	id, ok := e.(*ast.Ident)
	if !ok || id.Obj == nil {
		return false
	}
	param, ok := id.Obj.Decl.(*ast.Field)
	return ok && isTestingT(param)
}

func isSubtestBody(fn *ast.FuncLit) bool {
	params := fn.Type.Params.List
	return len(params) == 1 && isTestingT(params[0])
}

// Count each site once, including nested guards. A return exits only its
// enclosing function. A Skip in a helper exits the calling test as well.
func (s *windowsScan) skips(fn *ast.FuncDecl) int {
	count := 0
	visited := map[ast.Node]bool{}
	var visit func(ast.Node, bool, bool)
	visit = func(root ast.Node, guarded, test bool) {
		if guarded {
			if visited[root] {
				return
			}
			visited[root] = true
		}
		// A Windows-specific assertion followed by return is a tested
		// outcome. Logging alone does not make a silent return a check.
		checked := false
		ast.Inspect(root, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.IfStmt:
				switch s.condition(x.Cond) {
				case onWindows:
					visit(x.Body, true, test)
					return false
				case offWindows:
					if x.Else != nil {
						visit(x.Else, true, test)
					}
					return false
				}
			case *ast.SwitchStmt:
				if cases := s.switchCases(x); len(cases) > 0 {
					for _, c := range cases {
						visit(c, true, test)
					}
					return false
				}
			case *ast.FuncLit:
				visit(x.Body, guarded, test && isSubtestBody(x))
				return false
			case *ast.ReturnStmt:
				if guarded && test && !checked && len(x.Results) == 0 {
					count++
				}
			case *ast.CallExpr:
				if !guarded {
					break
				}
				if sel, ok := ast.Unparen(x.Fun).(*ast.SelectorExpr); ok {
					switch sel.Sel.Name {
					case "Skip", "Skipf", "SkipNow":
						count++
					case "Error", "Errorf", "Fatal", "Fatalf", "Fail", "FailNow":
						checked = checked || testingReceiver(sel.X)
					}
				} else if body := windowsHelper(x); body != nil {
					visit(body, true, false)
				}
			}
			return true
		})
	}
	visit(fn.Body, false, strings.HasPrefix(fn.Name.Name, "Test"))
	return count
}

func windowsSkips(t *testing.T, path string, src any) []string {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), path, src, 0)
	if err != nil {
		t.Fatal(err)
	}
	scan := windowsScan{imports: importNames(file), conditions: map[ast.Expr]windowsBranch{}}
	var found []string
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		for range scan.skips(fn) {
			found = append(found, path+":"+fn.Name.Name)
		}
	}
	return found
}

func TestWindowsSkips_AreDeclared(t *testing.T) {
	t.Run("undeclared", func(t *testing.T) {
		got := windowsSkips(t, "new_test.go", `package example
 import "runtime"
 func TestNew(t *testing.T) { if runtime.GOOS == "windows" { t.Skip("new") } }`)
		if len(got) != 1 || got[0] != "new_test.go:TestNew" || declaredWindowsSkips[got[0]] != "" {
			t.Fatalf("expected one undeclared skip: %v", got)
		}
	})
	root := filepath.Join("..", "..")
	seen := map[string]bool{}
	err := fs.WalkDir(os.DirFS(root), ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && d.Name() == ".git" {
			return fs.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(path, "_test.go") {
			return nil
		}
		data, err := os.ReadFile(filepath.Join(root, path))
		if err != nil {
			return err
		}
		for _, key := range windowsSkips(t, path, data) {
			if declaredWindowsSkips[key] == "" || seen[key] {
				t.Errorf("undeclared Windows skip: %s", key)
			}
			seen[key] = true
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for key := range declaredWindowsSkips {
		if !seen[key] {
			t.Errorf("stale Windows skip: %s", key)
		}
	}
}

func TestWindowsSkips_Branches(t *testing.T) {
	for _, tc := range []struct{ name, helpers, body string }{
		{"direct", "", `if runtime.GOOS == "windows" { t.Skip("new") }`},
		{"else", "", `if runtime.GOOS != "windows" { checkUnixMode() } else { t.SkipNow() }`},
		{"non-linux", "", `if runtime.GOOS != "linux" { t.SkipNow() }`},
		{"non-darwin", "", `if "darwin" != runtime.GOOS { t.SkipNow() }`},
		{"conjunction", "", `if runtime.GOOS != "linux" && runtime.GOOS != "darwin" { t.Skipf("new") }`},
		{"disjunction", "", `if runtime.GOOS == "linux" || runtime.GOOS == "darwin" {} else { t.SkipNow() }`},
		{"switch", "", `switch runtime.GOOS { case "windows": t.SkipNow() }`},
		{"default", "", `switch runtime.GOOS { case "linux", "darwin": checkUnixMode(); default: t.SkipNow() }`},
		{"tagless", "", `switch { case runtime.GOOS == "windows": t.SkipNow() }`},
		{"local", "", `isWindows := runtime.GOOS == "windows"; if isWindows { t.SkipNow() }`},
		{"constant", "", `const unix = runtime.GOOS != "windows"; if !unix { t.SkipNow() }`},
		{"variable", "", `var win = runtime.GOOS == "windows"; if win && enabled { t.SkipNow() }`},
		{"predicate", `func isWindows() bool { return runtime.GOOS == "windows" }`, `if isWindows() { t.SkipNow() }`},
		{"helper", `func skipOnWindows(t *testing.T) { t.SkipNow() }`, `if runtime.GOOS == "windows" { skipOnWindows(t) }`},
		{"closure", "", `skip := func() { t.SkipNow() }; if runtime.GOOS == "windows" { skip() }`},
		{"silent", "", `if runtime.GOOS == "windows" { return }; checkUnixMode()`},
		{"local predicate", "", `isWindows := func() bool { return runtime.GOOS == "windows" }; if isWindows() { t.SkipNow() }`},
		{"logged return", "", `if runtime.GOOS == "windows" { t.Log("unsupported"); return }`},
		{"subtest", "", `t.Run("child", func(t *testing.T) { if runtime.GOOS == "windows" { return } })`},
		{"nested", "", `if runtime.GOOS == "windows" { if runtime.GOOS != "darwin" { t.SkipNow() } }`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := "package p\nimport \"runtime\"\n" + tc.helpers + "\nfunc TestNew(t *testing.T) { " + tc.body + " }"
			if got := windowsSkips(t, "new_test.go", src); len(got) != 1 || got[0] != "new_test.go:TestNew" {
				t.Fatalf("want one Windows skip in TestNew, got %v", got)
			}
		})
	}
}

func TestWindowsSkips_Scope(t *testing.T) {
	const src = `package p
import rt "runtime"
func skipOnWindows(t *testing.T) { if rt.GOOS == "windows" { t.SkipNow() } }
func TestNew(t *testing.T) {
	skipOnWindows(t)
	if rt.GOOS != "windows" { checkUnixMode() }
	if rt.GOOS != "windows" { t.SkipNow() }
	if rt.GOOS == "windows" { checkWindows() } else { t.SkipNow() }
	switch rt.GOOS { case "windows": checkWindows(); default: t.SkipNow() }
	if rt.GOOS == "windows" { f := func() { return }; f() }
	if enabled { return }
	if rt.GOOS == "windows" {
		if !gotWindowsResult { t.Fatalf("unexpected result") }
		return
	}
}`
	if got := windowsSkips(t, "new_test.go", src); len(got) != 1 || got[0] != "new_test.go:skipOnWindows" {
		t.Fatalf("only the helper skips on Windows, got %v", got)
	}
}

func TestWindowsSkips_EachSiteNeedsReview(t *testing.T) {
	const src = `package p
import "runtime"
func TestNew(t *testing.T) {
	switch {
	case runtime.GOOS == "windows" && first: t.SkipNow()
	case runtime.GOOS == "windows" && second: t.Skip("another")
	}
}`
	if got := windowsSkips(t, "new_test.go", src); len(got) != 2 {
		t.Fatalf("want two separate skip sites, got %v", got)
	}
}
