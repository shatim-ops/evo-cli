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

// The reasons a measure of the wall clock in production code gives. A
// duration evo puts into its output — an answer, a progress line, a line
// of stderr — is none of them: it goes through clock.Since, so that two
// runs of one operation answer alike. Measured with time.Since, the CLI
// and MCP runs of one vm create printed «готова: … 0с» and «… 1с» (#380,
// Windows: the duration is rounded to the second).
const (
	// A wait, a deadline, an interval between reports, a TTL: the wall
	// clock is the point of it.
	wallWait = "wait or deadline"
	// A line of the server's log, not an answer.
	wallLog = "log"
)

// wallClockReads are the functions of production code that measure the
// wall clock — time.Since, time.Until or time.Now —
// "path<TAB>function" → how
// many times and why. A new one, or one more in a function, fails the
// test, and so does a line whose count is no longer there: a duration in
// the output goes through internal/clock, a wait or a log is declared
// here with its reason.
var wallClockReads = map[string]struct {
	n   int
	why string
}{
	"internal/auth/iam.go\tIAMProvider.exchangeOnce":               {1, wallWait},
	"internal/auth/token.go\tToken.IsValid":                        {1, wallWait},
	"internal/cli/mcp.go\tattachMCPUpdateCheck":                    {1, wallWait},
	"internal/config/profile.go\tlockProfiles":                     {2, wallWait},
	"internal/deployplan/apply.go\tfinishApply":                    {4, wallWait},
	"internal/deployplan/apply.go\twaitForSSHPort":                 {4, wallWait},
	"internal/deployplan/apply.go\tfipWait.poll":                   {2, wallWait},
	"internal/deployplan/apply.go\tensureFloatingIP":               {1, wallWait},
	"internal/engine/deploy.go\tEngine.Deploy":                     {1, wallWait},
	"internal/engine/deploy.go\tEngine.provisionVM":                {2, wallWait},
	"internal/engine/deploy.go\thasBudgetForNextPoll":              {1, wallWait},
	"internal/engine/deploy.go\tEngine.verifyExistingVMFloatingIP": {1, wallWait},
	"internal/engine/deploy.go\tEngine.waitForSSH":                 {4, wallWait},
	"internal/engine/deploy.go\tEngine.prepareDocker":              {2, wallWait},
	"internal/engine/deploy.go\tEngine.waitVMGone":                 {2, wallWait},
	"internal/engine/deploy_preview.go\tEngine.fipPreviewContext":  {1, wallWait},
	"internal/engine/destroy.go\tEngine.waitAndDeleteVM":           {4, wallWait},
	"internal/engine/stage.go\tEngine.past":                        {1, wallWait},
	"internal/engine/stage.go\tEngine.runStage":                    {3, wallWait},
	"internal/engine/timings.go\tnewPollTicker":                    {1, wallWait},
	"internal/history/prune.go\tPrune":                             {3, wallWait},
	"internal/httpretry/httpretry.go\tNoteWriteStrict":             {1, wallWait},
	"internal/intent/manual.go\tManualSnapshot.Apply":              {1, wallLog},
	"internal/journal/journal.go\tWrite":                           {1, wallLog},
	"internal/journal/journal.go\tlock":                            {2, wallWait},
	"internal/login/flow.go\thumanToken.Token":                     {1, wallWait},
	"internal/loginworld/world.go\tWorld.now":                      {1, "test provider token issuance and expiry"},
	"internal/mcp/http.go\tHTTPHandler.post":                       {1, wallWait},
	"internal/mcp/http.go\tHTTPHandler.dispatch":                   {2, wallLog},
	"internal/mcp/http.go\tHTTPHandler.newSession":                 {1, wallWait},
	"internal/mcp/http.go\tHTTPHandler.touchSession":               {2, wallWait},
	"internal/provision/adapter.go\tCloudRuAdapter.ListFlavors":    {2, wallWait},
	"internal/state/lock.go\tLockWait":                             {2, wallWait},
	"internal/state/lock.go\tFileLock":                             {2, wallWait},
	"internal/tools/completion.go\treadCompletionCache":            {1, wallWait},
	"internal/tools/completion.go\twriteCompletionCache":           {1, wallWait},
	"internal/tools/gate.go\tRegistry.executeExternal":             {1, wallWait},
	"internal/tools/journal.go\tjournaled":                         {2, wallLog},
	"internal/tools/opwait.go\twaitForOpJSON":                      {2, wallWait},
	"internal/tools/opwait.go\twaitState":                          {3, wallWait},
	"internal/tools/registry.go\twritePersistedDeployPinsLocked":   {1, "TTL of stored preview approvals"},
	"internal/tools/registry.go\tsavePersistedPlanPreview":         {1, "TTL of stored preview approvals"},
	"internal/tools/registry.go\tRegistry.withCallStart":           {1, wallWait},
	"internal/tools/registry.go\tbudgetLeft":                       {1, wallWait},
	"internal/tools/tools.go\tRegistry.handleDeploy":               {1, wallWait},
	"internal/tools/tools.go\tRegistry.handleLogs":                 {1, wallWait},
	"internal/tools/tools_deploy.go\tRegistry.applyWithPlanLock":   {1, wallWait},
	"internal/tools/tools_deploy.go\tRegistry.applyDeployPlan":     {1, wallWait},
	"internal/tools/tools_stack.go\tRegistry.handleStackStatus":    {2, wallWait},
	"internal/updatecheck/updatecheck.go\tpackage initialization":  {1, wallWait},
}

// A value of the time that goes into an answer goes through internal/clock
// (CLAUDE.md §5); internal/clock covered the names (of a VM, a plan, a
// floating IP), not the durations, and TestNoUnguardedWallClockBounds reads
// only the tests. In production code of internal and cmd, every
// time.Since, time.Until and time.Now is declared in wallClockReads.
func TestWallClockReadsDeclared(t *testing.T) {
	root := filepath.Join("..", "..")
	got := map[string]int{}
	for _, dir := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, path)
			if filepath.ToSlash(filepath.Dir(rel)) == "internal/clock" {
				return nil
			}
			imports := importNames(f)
			for _, decl := range f.Decls {
				name := "package initialization"
				if fd, ok := decl.(*ast.FuncDecl); ok {
					name = funcName(fd)
				}
				key := filepath.ToSlash(rel) + "\t" + name
				ast.Inspect(decl, func(n ast.Node) bool {
					if sel, ok := n.(*ast.SelectorExpr); ok && readsWallClock(sel, imports) {
						got[key]++
						if wallClockReads[key].n == 0 {
							t.Errorf("%s:%d: %s measures the wall clock — a duration in the output through internal/clock; a wait or a log declared in wallClockReads (wallWait, wallLog)",
								filepath.ToSlash(rel), fset.Position(sel.Pos()).Line, name)
						}
					}
					return true
				})
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for key, want := range wallClockReads {
		if n := got[key]; n != want.n {
			t.Errorf("wallClockReads: %q (%s) measures the wall clock %d times, the line says %d — update or remove the line", key, want.why, n, want.n)
		}
	}
}

// Count each reference once, whether called directly or saved for later.
func readsWallClock(sel *ast.SelectorExpr, imports map[string]string) bool {
	id, ok := ast.Unparen(sel.X).(*ast.Ident)
	if !ok || imports[id.Name] != "time" {
		return false
	}
	switch sel.Sel.Name {
	case "Now", "Since", "Until":
		return true
	}
	return false
}

func TestWallClockReadsDeclared_DetectsAllForms(t *testing.T) {
	for _, tc := range []struct {
		imp, decl string
		want      int
	}{
		{`"time"`, "func f(){ time.Since(t) }", 1},
		{`"time"`, "func f(){ time.Until(t) }", 1},
		{`"time"`, "func f(){ time.Now().Sub(t) }", 1},
		{`"time"`, "func f(){ t.Before(time.Now().Add(d)) }", 1},
		{`"time"`, "func f(){ x := time.Now() }", 1},
		{`"time"`, "func f(){ fn := time.Now }", 1},
		{`"time"`, "var x = time.Now", 1},
		{`tm "time"`, "var x = tm.Now", 1},
		{`tm "time"`, "func f(){ fn := tm.Since; tm.Until(tm.Now()) }", 3},
		{`"time"`, "func f(){ time.Sleep(time.Second) }", 0},
		{`"example/clock"`, "func f(){ clock.Now() }", 0},
		{`time "example/clock"`, "var x = time.Now", 0},
	} {
		f, err := parser.ParseFile(token.NewFileSet(), "probe.go", "package probe\nimport "+tc.imp+"\n"+tc.decl, 0)
		if err != nil {
			t.Fatal(err)
		}
		imports := importNames(f)
		reads := 0
		ast.Inspect(f, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok && readsWallClock(sel, imports) {
				reads++
			}
			return true
		})
		if reads != tc.want {
			t.Errorf("%s: got %d reads, want %d", tc.decl, reads, tc.want)
		}
	}
}

// funcName is a function's name, with its receiver's type for a method.
func funcName(fd *ast.FuncDecl) string {
	if fd.Recv == nil || len(fd.Recv.List) == 0 {
		return fd.Name.Name
	}
	typ := fd.Recv.List[0].Type
	if st, ok := typ.(*ast.StarExpr); ok {
		typ = st.X
	}
	if id, ok := typ.(*ast.Ident); ok {
		return id.Name + "." + fd.Name.Name
	}
	return fd.Name.Name
}
