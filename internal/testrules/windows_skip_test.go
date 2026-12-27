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
	"strconv"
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

func windowsCondition(expr ast.Expr, runtimeName string) bool {
	for node := range ast.Preorder(expr) {
		cmp, ok := node.(*ast.BinaryExpr)
		if !ok || cmp.Op != token.EQL {
			continue
		}
		for _, pair := range [][2]ast.Expr{{cmp.X, cmp.Y}, {cmp.Y, cmp.X}} {
			lit, ok := ast.Unparen(pair[1]).(*ast.BasicLit)
			if !ok {
				continue
			}
			value, _ := strconv.Unquote(lit.Value)
			if value != "windows" {
				continue
			}
			if sel, ok := ast.Unparen(pair[0]).(*ast.SelectorExpr); ok && sel.Sel.Name == "GOOS" {
				if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == runtimeName {
					return true
				}
			}
		}
	}
	return false
}

func windowsSkips(t *testing.T, path string, src any) []string {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), path, src, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	runtimeName := "runtime"
	for _, i := range file.Imports {
		if i.Path.Value == `"runtime"` && i.Name != nil {
			runtimeName = i.Name.Name
		}
	}
	var found []string
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		seen := map[*ast.CallExpr]bool{}
		for node := range ast.Preorder(fn.Body) {
			branch, ok := node.(*ast.IfStmt)
			if !ok || !windowsCondition(branch.Cond, runtimeName) {
				continue
			}
			for n := range ast.Preorder(branch.Body) {
				call, ok := n.(*ast.CallExpr)
				if !ok || seen[call] {
					continue
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if ok && (sel.Sel.Name == "Skip" || sel.Sel.Name == "Skipf" || sel.Sel.Name == "SkipNow") {
					seen[call] = true
					found = append(found, path+":"+fn.Name.Name)
				}
			}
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
