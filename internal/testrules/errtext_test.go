// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package testrules

import (
	"cmp"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"unicode"
)

const (
	cliErrorsImport = "github.com/shatim-ops/evo-cli/internal/errors"
	i18nImport      = "github.com/shatim-ops/evo-cli/internal/i18n"
)

var (
	errorTextTerm  = regexp.MustCompile(`--?[A-Za-z][A-Za-z0-9_-]*|\b(API|HTTP|HTTPS|ID|UUID|DNS|VM|CPU|SSH|TCP|TLS|JSON|YAML|EOF|IP|IPv4|IPv6|VPC|URL|URI|CIDR|IAM|S3|RAM|GB|MB|KB|SSL|CA|MCP|CLI|SQL|CRUD)\b`)
	proseWord      = regexp.MustCompile(`[A-Za-z]{2,}`)
	errTextProduct = regexp.MustCompile(`\b(?:Managed Kubernetes|Container Apps?|Object Storage|Certificate Manager|Let's Encrypt|Evolution DNS|Virtual Machine|Security Group|Floating IP|Service Account|Cloud\.ru|OpenCode|GitHub|PostgreSQL|Kafka|Redis|Docker|Compose|Kubernetes|Rocky Linux|AlmaLinux|CentOS|Fedora|Debian|Ubuntu|Linux|macOS|Windows)\b|"Temporary failure in name resolution"|«Failed to fetch»|\((?:EOF, )?connection (?:refused|reset)\)`)
	errTextURL     = regexp.MustCompile(`https?://\S+`)
	errTextCommand = regexp.MustCompile(`'%s(?:\s+(?:configure|list|login|doctor|deploy|destroy|status|vm|vpc|disk|image|s3|pg|redis|kafka|k8s|ca|dns|nlb|sg|snat|secret|cert|backup|billing|finops|audit|monitoring|marketplace|stack|project|org|iam|tools|agent|mcp|cleanup|whoami|verify|logs|version|completion|help))+'|\b(?:openssl rand -hex 32|docker compose up|docker login|compose up|helm install|(?:kubectl )?get pods -A)\b|\bevo(?:\s+(?:(?:init|diag|on|off|list-zones|deploy|destroy|vm|vpc|disk|image|s3|pg|redis|kafka|k8s|ca|dns|nlb|sg|snat|secret|cert|backup|billing|finops|audit|monitoring|marketplace|stack|project|org|iam|tools|agent|mcp|cleanup|configure|login|logout|whoami|doctor|status|history|verify|logs|version|completion|help|list|get|create|delete|update|start|stop|reboot|resize|attach|detach|apply|plan|use|setup|skill|describe|keys|receipts|resolve|subnets|fips|open-ports|close-ports|user-create|operation|--[a-z][a-z0-9-]+|-[a-z])\b|<[a-z][a-z0-9_.-]*>))+`)
	errTextDocCmd  = regexp.MustCompile(`(?m)^## (evo \S[^\r\n]*)$`)
	errContraction = strings.NewReplacer("'", "", "’", "")
)

var exactDocumentedEvoCommands = sync.OnceValue(func() map[string]bool {
	cmds := map[string]bool{}
	data, err := os.ReadFile(filepath.Join("..", "..", "docs", "commands.md"))
	if err != nil {
		return cmds
	}
	for _, m := range errTextDocCmd.FindAllSubmatch(data, -1) {
		cmd := strings.TrimSpace(string(m[1]))
		if cmd != "" {
			cmds[cmd] = true
		}
	}
	return cmds
})

// englishWraps are the packages whose %w wraps are still English only, each
// with why it stays. The list only shrinks: a wrap elsewhere fails the test,
// and so does a line whose package has no English %w wrap left.
// Closes by 1.10.
var englishWraps = map[string]string{
	"internal/mcp": "stays: the MCP server speaks English (internal/cli/mcp.go sets i18n.EN; D6)",
}

// englishOnlyErrorTexts lists the exact documented error texts outside
// internal/mcp that never reach the Russian CLI surface (D6):
//   - internal/login/idtoken.go:Config.jwk is an unexported helper whose error
//     text is discarded by verifyIDToken in favor of localized eIDToken.
//
// Any new English text in either function, any extra occurrence, any stale
// entry, or any cloud status format ("... API %d") fails the test.
var englishOnlyErrorTexts = map[string]int{
	"internal/login/idtoken.go\tConfig.jwk\tmessage\tjwk":     1,
	"internal/login/idtoken.go\tConfig.jwk\tmessage\tjwks":    1,
	"internal/login/idtoken.go\tConfig.jwk\tmessage\tno key ": 1,
}

func cloudStatusFormat(s string) bool {
	return strings.Contains(s, " API %d") || strings.HasPrefix(s, "API %d")
}

// D6 (docs/exit-codes.md): evo's own text in errors, hints and
// Error() methods speaks the CLI's language, with or without %w, including
// text passed through local or package variables, nested fmt.Sprint/Sprintf/
// Fprintf calls, strings.Join (elements and separator), and strings.Builder.
// Service status envelopes ("<svc> API %d") belong only in internal/errors.
func TestErrorWrapsSpeakCLILanguage(t *testing.T) {
	root := filepath.Join("..", "..")
	counts := make(map[string]int)
	englishWrapLeft := make(map[string]int)
	englishOnlyCounts := make(map[string]int)

	for _, dir := range []string{"cmd", "internal"} {
		byDir := map[string][]string{}
		err := filepath.WalkDir(filepath.Join(root, dir), func(name string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				return err
			}
			pkgDir := filepath.Dir(name)
			byDir[pkgDir] = append(byDir[pkgDir], name)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}

		dirs := make([]string, 0, len(byDir))
		for d := range byDir {
			dirs = append(dirs, d)
		}
		sort.Strings(dirs)

		for _, pkgDir := range dirs {
			files := byDir[pkgDir]
			sort.Strings(files)
			relDir, err := filepath.Rel(root, pkgDir)
			if err != nil {
				t.Fatal(err)
			}
			relDir = filepath.ToSlash(relDir)

			fset := token.NewFileSet()
			parsed := make([]*ast.File, 0, len(files))
			rels := make([]string, 0, len(files))
			for _, name := range files {
				f, err := parser.ParseFile(fset, name, nil, 0)
				if err != nil {
					t.Fatal(err)
				}
				rel, err := filepath.Rel(root, name)
				if err != nil {
					t.Fatal(err)
				}
				parsed = append(parsed, f)
				rels = append(rels, filepath.ToSlash(rel))
			}

			pkgScope := collectPkgExprs(parsed)
			for i, f := range parsed {
				rel := rels[i]
				imports := errorTextImports(f)
				for _, decl := range f.Decls {
					owner := declOwner(decl)
					if englishWraps[relDir] != "" {
						englishWrapLeft[relDir] += countEnglishWraps(imports, decl)
					}
					checkErrorText(imports, pkgScope, decl, relDir, rel, owner, func(kind, msg string, pos token.Pos) {
						key := strings.Join([]string{rel, owner, kind, msg}, "\t")
						if kind != "cloud status" && englishOnlyErrorTexts[key] > 0 {
							englishOnlyCounts[key]++
							if englishOnlyCounts[key] <= englishOnlyErrorTexts[key] {
								return
							}
						}
						counts[key]++
						if counts[key] > inheritedErrorText[key] {
							t.Errorf("%s: D6: localize error text or move cloud status format into internal/errors: %q",
								errorTextLocation(root, fset, pos), key)
						}
					})
				}
			}
		}
	}

	keys := make([]string, 0, len(inheritedErrorText))
	for k := range inheritedErrorText {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		n := inheritedErrorText[k]
		if n <= 0 || counts[k] < n {
			t.Errorf("D6: remove fixed occurrence from inheritedErrorText: %q (found %d, allowed %d)", k, counts[k], n)
		}
	}

	wrapPkgs := make([]string, 0, len(englishWraps))
	for pkg := range englishWraps {
		wrapPkgs = append(wrapPkgs, pkg)
	}
	sort.Strings(wrapPkgs)
	for _, pkg := range wrapPkgs {
		if englishWrapLeft[pkg] == 0 {
			t.Errorf("D6: englishWraps names %s, which has no English wrap left: remove the line", pkg)
		}
	}

	exemptTexts := make([]string, 0, len(englishOnlyErrorTexts))
	for k := range englishOnlyErrorTexts {
		exemptTexts = append(exemptTexts, k)
	}
	sort.Strings(exemptTexts)
	for _, k := range exemptTexts {
		n := englishOnlyErrorTexts[k]
		if n <= 0 || englishOnlyCounts[k] < n {
			t.Errorf("D6: remove fixed occurrence from englishOnlyErrorTexts: %q (found %d, allowed %d)", k, englishOnlyCounts[k], n)
		}
	}
}

func errorTextLocation(root string, fset *token.FileSet, pos token.Pos) string {
	at := fset.Position(pos)
	if rel, err := filepath.Rel(root, at.Filename); err == nil {
		at.Filename = filepath.ToSlash(rel)
	}
	at.Column = 0
	return at.String()
}

// countEnglishWraps counts fmt.Errorf calls with %w and an English literal
// format (or copied English in i18n.T/Tf) so englishWraps entries fail when
// their package no longer has any English %w wrap left.
func countEnglishWraps(imports map[string]string, decl ast.Decl) int {
	n := 0
	ast.Inspect(decl, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok || len(call.Args) == 0 {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "Errorf" {
			return true
		}
		id, ok := sel.X.(*ast.Ident)
		if !ok || imports[id.Name] != "fmt" {
			return true
		}
		arg := call.Args[0]
		translated := false
		if tr, ok := arg.(*ast.CallExpr); ok && len(tr.Args) > 1 {
			if tsel, ok := tr.Fun.(*ast.SelectorExpr); ok && (tsel.Sel.Name == "T" || tsel.Sel.Name == "Tf") {
				if tid, ok := tsel.X.(*ast.Ident); ok && imports[tid.Name] == i18nImport {
					ru, ok := tr.Args[1].(*ast.BasicLit)
					if !ok || ru.Kind != token.STRING {
						return true
					}
					arg, translated = ru, true
				}
			}
		}
		lit, ok := arg.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return true
		}
		format, err := strconv.Unquote(lit.Value)
		if err != nil || !strings.Contains(format, "%w") {
			return true
		}
		if translated && cyrillic.MatchString(format) {
			return true
		}
		prose := wrapIdent.ReplaceAllString(wrapVerb.ReplaceAllString(format, " "), " ")
		if wrapWord.MatchString(prose) {
			n++
		}
		return true
	})
	return n
}

func declOwner(decl ast.Decl) string {
	fn, ok := decl.(*ast.FuncDecl)
	if !ok {
		return ""
	}
	owner := fn.Name.Name
	if fn.Recv != nil && len(fn.Recv.List) > 0 {
		recv := fn.Recv.List[0].Type
		if ptr, ok := recv.(*ast.StarExpr); ok {
			recv = ptr.X
		}
		if idx, ok := recv.(*ast.IndexExpr); ok {
			recv = idx.X
		}
		if idxList, ok := recv.(*ast.IndexListExpr); ok {
			recv = idxList.X
		}
		if typ, ok := recv.(*ast.Ident); ok {
			owner = typ.Name + "." + owner
		}
	}
	return owner
}

// errorTextImports maps each local import identifier to its full import path,
// distinguishing stdlib errors.New from internal/errors constructors even under aliases.
func errorTextImports(f *ast.File) map[string]string {
	imports := map[string]string{}
	for _, spec := range f.Imports {
		p, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			continue
		}
		name := path.Base(p)
		if spec.Name != nil {
			name = spec.Name.Name
		}
		imports[name] = p
	}
	return imports
}

type scopedExpr struct {
	expr  ast.Expr
	scope *exprScope
}

type pkgFunc struct {
	decl    *ast.FuncDecl
	imports map[string]string
}

type branchChoice struct {
	stmt ast.Node
	arm  int // >= 0: took arm; < 0: did not take arm (-arm - 1)
}

type builderOpKind int

const (
	builderOpWrite builderOpKind = iota
	builderOpReset
)

type builderOp struct {
	kind    builderOpKind
	expr    ast.Expr
	scope   *exprScope
	block   *lexicalScope
	choices []branchChoice
	pos     token.Pos
	end     token.Pos
	carried bool
}

type fieldPairSpec struct {
	keyField string
	valField string
}

type pkgExprs struct {
	decls            map[string]bool
	exprs            map[string][]scopedExpr
	builderOps       map[string][]builderOp
	stringFuncs      map[string]pkgFunc
	hasTableViewType bool
	tableViewVars    map[string]bool
	fieldLabelVars   map[string]bool
	fieldPairVars    map[string]fieldPairSpec
}

func collectPkgExprs(files []*ast.File) *pkgExprs {
	p := &pkgExprs{
		decls:          map[string]bool{},
		exprs:          map[string][]scopedExpr{},
		builderOps:     map[string][]builderOp{},
		stringFuncs:    map[string]pkgFunc{},
		tableViewVars:  map[string]bool{},
		fieldLabelVars: map[string]bool{},
		fieldPairVars:  map[string]fieldPairSpec{},
	}
	for _, f := range files {
		for _, decl := range f.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.TYPE {
				continue
			}
			for _, spec := range gd.Specs {
				if ts, ok := spec.(*ast.TypeSpec); ok && ts.Name != nil && ts.Name.Name == "tableView" {
					if _, isStruct := ts.Type.(*ast.StructType); isStruct {
						p.hasTableViewType = true
					}
				}
			}
		}
	}
	for _, f := range files {
		imports := errorTextImports(f)
		// Preserve each file's import aliases (e.g. import label "fmt") so
		// cross-file package-var initializers resolve calls with their defining
		// file's imports rather than the caller file's imports.
		fileScope := &exprScope{
			imports: imports,
			pkg:     p,
			root:    newLexicalScope(nil),
			scopeOf: map[ast.Node]*lexicalScope{},
		}
		for _, decl := range f.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil && fn.Body != nil &&
				fn.Type.Results != nil && len(fn.Type.Results.List) == 1 &&
				isStringIdent(fn.Type.Results.List[0].Type) {
				p.stringFuncs[fn.Name.Name] = pkgFunc{decl: fn, imports: imports}
				continue
			}
			gd, ok := decl.(*ast.GenDecl)
			if !ok || (gd.Tok != token.CONST && gd.Tok != token.VAR) {
				continue
			}
			for _, spec := range gd.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				typeIsTableView := isTableViewTypeInScope(vs.Type, nil, p)
				for i, n := range vs.Names {
					if n.Name == "_" {
						continue
					}
					p.decls[n.Name] = true
					if typeIsTableView {
						p.tableViewVars[n.Name] = true
					}
					if len(vs.Values) == len(vs.Names) {
						if exprMakesTableViewInScope(vs.Values[i], nil, p) {
							p.tableViewVars[n.Name] = true
						}
						p.exprs[n.Name] = append(p.exprs[n.Name], scopedExpr{expr: vs.Values[i], scope: fileScope})
					}
				}
			}
		}
	}
	// Collect assignments, builder operations, and verified tableView.Fields/Headers
	// bindings to package-level variables across all declarations.
	for _, f := range files {
		imports := errorTextImports(f)
		for _, decl := range f.Decls {
			sc := newExprScope(imports, p, decl, true)
			collectTableViewBindings(decl, sc, p, nil)
		}
	}
	return p
}

type lexicalScope struct {
	parent        *lexicalScope
	declPos       map[string]token.Pos
	exprs         map[string][]localWrite
	builderOps    map[string][]builderOp
	tableViewVars map[string]bool
	repeated      sourceSpan
	loopStmt      ast.Node
	excluded      sourceSpan
	closure       *ast.FuncLit
	deferred      bool
	inForPost     bool
	noReset       bool
}

type sourceSpan struct{ start, end token.Pos }

func (r sourceSpan) contains(p token.Pos) bool { return r.start <= p && p <= r.end }

type localWrite struct {
	value    ast.Expr
	block    *lexicalScope
	end      token.Pos
	additive bool
}

func newLexicalScope(parent *lexicalScope) *lexicalScope {
	block := &lexicalScope{
		parent:        parent,
		declPos:       map[string]token.Pos{},
		exprs:         map[string][]localWrite{},
		builderOps:    map[string][]builderOp{},
		tableViewVars: map[string]bool{},
	}
	if parent != nil {
		block.closure = parent.closure
		block.deferred = parent.deferred
		block.inForPost = parent.inForPost
		block.noReset = parent.noReset
	}
	return block
}

func (l *lexicalScope) declare(name string, pos token.Pos) {
	if name == "_" {
		return
	}
	if prev, ok := l.declPos[name]; !ok || pos < prev {
		l.declPos[name] = pos
	}
}

func (l *lexicalScope) lookup(name string, usePos token.Pos) *lexicalScope {
	for cur := l; cur != nil; cur = cur.parent {
		if pos, ok := cur.declPos[name]; ok && (usePos == token.NoPos || pos <= usePos) {
			return cur
		}
	}
	return nil
}

type scopeKey struct {
	scope *lexicalScope
	name  string
	use   token.Pos
}

type exprScope struct {
	imports     map[string]string
	pkg         *pkgExprs
	root        *lexicalScope
	funcScope   *lexicalScope
	paramValues map[string]scopedExpr
	scopeOf     map[ast.Node]*lexicalScope
	choicesOf   map[ast.Node][]branchChoice
	hasGoto     bool
	inHelper    bool
}

func (s *exprScope) scopeFor(n ast.Node) *lexicalScope {
	if sc := s.scopeOf[n]; sc != nil {
		return sc
	}
	return s.root
}

// A plain assignment in an enclosing block supersedes earlier values.
// Conditional writes and += can leave the preceding value in the error.
func (s *exprScope) localValues(owner *lexicalScope, id *ast.Ident) []ast.Expr {
	writes := owner.exprs[id.Name]
	use, scope := id.Pos(), s.scopeFor(id)
	var last token.Pos
	var repeats, excluded []sourceSpan
	for block := scope; block != nil && block.closure == scope.closure; block = block.parent {
		for _, w := range writes {
			if w.block == block && !w.additive && w.end <= use && w.end > last {
				last = w.end
			}
		}
		if block.repeated.contains(use) {
			repeats = append(repeats, block.repeated)
		}
		if block.excluded.end != token.NoPos {
			excluded = append(excluded, block.excluded)
		}
		if block == owner {
			break
		}
	}
	var values []ast.Expr
	for _, w := range writes {
		before := last <= w.end && w.end <= use && !slices.ContainsFunc(excluded, func(r sourceSpan) bool {
			return r.contains(w.end)
		})
		// The preceding iteration can have taken another branch. An overwrite
		// before this use in the current iteration cuts off that path.
		carried := slices.ContainsFunc(repeats, func(r sourceSpan) bool {
			return last < r.start && r.contains(w.end)
		})
		// A closure reads captured variables when called. Its source position
		// alone cannot order writes in the enclosing function or another closure.
		captured := w.block.closure != scope.closure && (scope.closure != owner.closure && last == token.NoPos ||
			w.block.closure != nil && w.block.closure.Pos() < use)
		if before || carried || captured {
			values = append(values, w.value)
		}
	}
	return values
}

func (s *exprScope) callName(c *ast.CallExpr) string {
	sel, ok := c.Fun.(*ast.SelectorExpr)
	if !ok {
		return ""
	}
	id, ok := sel.X.(*ast.Ident)
	if !ok || s.scopeFor(id).lookup(id.Name, id.Pos()) != nil {
		return ""
	}
	pkgPath := s.imports[id.Name]
	if pkgPath == "" {
		return ""
	}
	return pkgPath + "." + sel.Sel.Name
}

func (s *exprScope) recordFieldList(sc *lexicalScope, fl *ast.FieldList) {
	if fl == nil {
		return
	}
	for _, f := range fl.List {
		tv := isTableViewTypeInScope(f.Type, sc, s.pkg)
		for _, name := range f.Names {
			s.scopeOf[name] = sc
			sc.declare(name.Name, name.Pos())
			if tv {
				sc.tableViewVars[name.Name] = true
			}
		}
	}
}

func stmtTerminates(stmt ast.Stmt) bool {
	switch st := stmt.(type) {
	case *ast.ReturnStmt:
		return true
	case *ast.BranchStmt:
		return st.Tok == token.BREAK || st.Tok == token.CONTINUE
	case *ast.BlockStmt:
		return len(st.List) > 0 && stmtTerminates(st.List[len(st.List)-1])
	}
	return false
}

func stmtMayExitViaBranch(st ast.Stmt) bool {
	found := false
	var inspect func(n ast.Node, inInnerLoop, inInnerSwitch bool)
	inspect = func(n ast.Node, inInnerLoop, inInnerSwitch bool) {
		if n == nil || found {
			return
		}
		switch x := n.(type) {
		case *ast.FuncLit:
			return
		case *ast.BranchStmt:
			if x.Tok == token.GOTO {
				found = true
				return
			}
			if x.Tok == token.BREAK && (x.Label != nil || (!inInnerLoop && !inInnerSwitch)) {
				found = true
				return
			}
			if x.Tok == token.CONTINUE && (x.Label != nil || !inInnerLoop) {
				found = true
				return
			}
		case *ast.ForStmt, *ast.RangeStmt:
			ast.Inspect(x, func(child ast.Node) bool {
				if child == nil || child == x {
					return true
				}
				inspect(child, true, inInnerSwitch)
				return false
			})
			return
		case *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.SelectStmt:
			ast.Inspect(x, func(child ast.Node) bool {
				if child == nil || child == x {
					return true
				}
				inspect(child, inInnerLoop, true)
				return false
			})
			return
		}
		ast.Inspect(n, func(child ast.Node) bool {
			if child == nil || child == n {
				return true
			}
			inspect(child, inInnerLoop, inInnerSwitch)
			return false
		})
	}
	inspect(st, false, false)
	return found
}

func isStringsBuilderType(s *exprScope, cur *lexicalScope, e ast.Expr) bool {
	sel, ok := e.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Builder" {
		return false
	}
	id, ok := sel.X.(*ast.Ident)
	if !ok {
		return false
	}
	if cur != nil && cur.lookup(id.Name, id.Pos()) != nil {
		return false
	}
	return s.imports[id.Name] == "strings"
}

func isFreshEmptyBuilderExpr(s *exprScope, cur *lexicalScope, e ast.Expr) bool {
	for {
		if p, ok := e.(*ast.ParenExpr); ok {
			e = p.X
			continue
		}
		break
	}
	switch x := e.(type) {
	case *ast.CompositeLit:
		return len(x.Elts) == 0 && isStringsBuilderType(s, cur, x.Type)
	case *ast.UnaryExpr:
		if x.Op == token.AND {
			if lit, ok := x.X.(*ast.CompositeLit); ok {
				return len(lit.Elts) == 0 && isStringsBuilderType(s, cur, lit.Type)
			}
		}
	case *ast.CallExpr:
		if id, ok := x.Fun.(*ast.Ident); ok && id.Name == "new" && len(x.Args) == 1 && (cur == nil || cur.lookup("new", id.Pos()) == nil) {
			return isStringsBuilderType(s, cur, x.Args[0])
		}
	}
	return false
}

func newExprScope(imports map[string]string, pkg *pkgExprs, decl ast.Decl, recordPkgWrites bool) *exprScope {
	root := newLexicalScope(nil)
	s := &exprScope{
		imports:   imports,
		pkg:       pkg,
		root:      root,
		scopeOf:   map[ast.Node]*lexicalScope{},
		choicesOf: map[ast.Node][]branchChoice{},
	}
	var calls []*ast.CallExpr
	var walk func(node ast.Node, cur *lexicalScope, choices []branchChoice)
	walk = func(node ast.Node, cur *lexicalScope, choices []branchChoice) {
		if node == nil {
			return
		}
		s.choicesOf[node] = choices
		switch n := node.(type) {
		case *ast.FuncDecl:
			sc := newLexicalScope(cur)
			s.funcScope = sc
			s.scopeOf[n] = sc
			s.recordFieldList(sc, n.Type.TypeParams)
			s.recordFieldList(sc, n.Recv)
			s.recordFieldList(sc, n.Type.Params)
			s.recordFieldList(sc, n.Type.Results)
			if n.Body != nil {
				walk(n.Body, sc, nil)
			}
			return
		case *ast.FuncLit:
			sc := newLexicalScope(cur)
			sc.closure = n
			sc.repeated = sourceSpan{n.Body.Pos(), n.Body.End()}
			s.scopeOf[n] = sc
			s.recordFieldList(sc, n.Type.Params)
			s.recordFieldList(sc, n.Type.Results)
			if n.Body != nil {
				walk(n.Body, sc, choices)
			}
			return
		case *ast.BlockStmt:
			sc := newLexicalScope(cur)
			s.scopeOf[n] = sc
			var priorCases sourceSpan
			curChoices := slices.Clone(choices)
			for _, st := range n.List {
				walk(st, sc, curChoices)
				handledIf := false
				if ifSt, ok := st.(*ast.IfStmt); ok {
					if ifSt.Else == nil && stmtTerminates(ifSt.Body) {
						curChoices = append(slices.Clone(curChoices), branchChoice{stmt: ifSt, arm: 1})
						handledIf = true
					} else if ifSt.Else != nil && stmtTerminates(ifSt.Else) && !stmtTerminates(ifSt.Body) {
						curChoices = append(slices.Clone(curChoices), branchChoice{stmt: ifSt, arm: 0})
						handledIf = true
					}
				}
				if !handledIf && stmtMayExitViaBranch(st) {
					sc.noReset = true
				}
				if clause, ok := st.(*ast.CaseClause); ok {
					if priorCases.start == token.NoPos {
						priorCases.start = clause.Pos()
					}
					s.scopeOf[clause].excluded = priorCases
					if len(clause.Body) > 0 {
						if b, ok := clause.Body[len(clause.Body)-1].(*ast.BranchStmt); ok && b.Tok == token.FALLTHROUGH {
							continue
						}
					}
					priorCases.end = clause.End()
				}
			}
			return
		case *ast.IfStmt:
			sc := newLexicalScope(cur)
			s.scopeOf[n] = sc
			walk(n.Init, sc, choices)
			walk(n.Cond, sc, choices)
			thenChoices := append(slices.Clone(choices), branchChoice{stmt: n, arm: 0})
			walk(n.Body, sc, thenChoices)
			if n.Else != nil {
				elseChoices := append(slices.Clone(choices), branchChoice{stmt: n, arm: 1})
				walk(n.Else, sc, elseChoices)
				s.scopeOf[n.Else].excluded = sourceSpan{n.Body.Pos(), n.Body.End()}
			}
			return
		case *ast.ForStmt:
			sc := newLexicalScope(cur)
			sc.repeated = sourceSpan{n.Pos(), n.End()}
			sc.loopStmt = n
			if n.Init != nil {
				sc.repeated.start = n.Init.End() + 1
			}
			s.scopeOf[n] = sc
			walk(n.Init, sc, choices)
			walk(n.Cond, sc, choices)
			bodyChoices := append(slices.Clone(choices), branchChoice{stmt: n, arm: 0})
			postSc := newLexicalScope(sc)
			postSc.inForPost = true
			walk(n.Post, postSc, bodyChoices)
			walk(n.Body, sc, bodyChoices)
			return
		case *ast.RangeStmt:
			sc := newLexicalScope(cur)
			sc.repeated = sourceSpan{n.Body.Pos(), n.Body.End()}
			sc.loopStmt = n
			s.scopeOf[n] = sc
			walk(n.X, cur, choices)
			if n.Tok == token.DEFINE {
				if id, ok := n.Key.(*ast.Ident); ok {
					sc.declare(id.Name, n.Body.Pos())
				}
				if id, ok := n.Value.(*ast.Ident); ok {
					sc.declare(id.Name, n.Body.Pos())
				}
			}
			bodyChoices := append(slices.Clone(choices), branchChoice{stmt: n, arm: 0})
			walk(n.Key, sc, bodyChoices)
			walk(n.Value, sc, bodyChoices)
			walk(n.Body, sc, bodyChoices)
			return
		case *ast.DeferStmt:
			sc := newLexicalScope(cur)
			sc.deferred = true
			s.scopeOf[n] = sc
			walk(n.Call, sc, choices)
			return
		case *ast.GoStmt:
			sc := newLexicalScope(cur)
			sc.deferred = true
			s.scopeOf[n] = sc
			walk(n.Call, sc, choices)
			return
		case *ast.SwitchStmt:
			sc := newLexicalScope(cur)
			s.scopeOf[n] = sc
			walk(n.Init, sc, choices)
			walk(n.Tag, sc, choices)
			if n.Body != nil {
				bodySc := newLexicalScope(sc)
				s.scopeOf[n.Body] = bodySc
				var priorCases sourceSpan
				arm := 0
				for _, st := range n.Body.List {
					clause, ok := st.(*ast.CaseClause)
					if !ok {
						walk(st, bodySc, choices)
						continue
					}
					armChoices := append(slices.Clone(choices), branchChoice{stmt: n, arm: arm})
					walk(clause, bodySc, armChoices)
					if priorCases.start == token.NoPos {
						priorCases.start = clause.Pos()
					}
					s.scopeOf[clause].excluded = priorCases
					if len(clause.Body) > 0 {
						if b, ok := clause.Body[len(clause.Body)-1].(*ast.BranchStmt); ok && b.Tok == token.FALLTHROUGH {
							continue
						}
					}
					priorCases.end = clause.End()
					arm++
				}
			}
			return
		case *ast.TypeSwitchStmt:
			sc := newLexicalScope(cur)
			s.scopeOf[n] = sc
			walk(n.Init, sc, choices)
			walk(n.Assign, sc, choices)
			if n.Body != nil {
				bodySc := newLexicalScope(sc)
				s.scopeOf[n.Body] = bodySc
				var priorCases sourceSpan
				arm := 0
				for _, st := range n.Body.List {
					clause, ok := st.(*ast.CaseClause)
					if !ok {
						walk(st, bodySc, choices)
						continue
					}
					armChoices := append(slices.Clone(choices), branchChoice{stmt: n, arm: arm})
					walk(clause, bodySc, armChoices)
					if priorCases.start == token.NoPos {
						priorCases.start = clause.Pos()
					}
					s.scopeOf[clause].excluded = priorCases
					priorCases.end = clause.End()
					arm++
				}
			}
			return
		case *ast.SelectStmt:
			sc := newLexicalScope(cur)
			s.scopeOf[n] = sc
			if n.Body != nil {
				bodySc := newLexicalScope(sc)
				s.scopeOf[n.Body] = bodySc
				for arm, st := range n.Body.List {
					armChoices := append(slices.Clone(choices), branchChoice{stmt: n, arm: arm})
					walk(st, bodySc, armChoices)
				}
			}
			return
		case *ast.CaseClause:
			sc := newLexicalScope(cur)
			s.scopeOf[n] = sc
			for _, e := range n.List {
				walk(e, sc, choices)
			}
			curChoices := slices.Clone(choices)
			for _, st := range n.Body {
				walk(st, sc, curChoices)
				handledIf := false
				if ifSt, ok := st.(*ast.IfStmt); ok {
					if ifSt.Else == nil && stmtTerminates(ifSt.Body) {
						curChoices = append(slices.Clone(curChoices), branchChoice{stmt: ifSt, arm: 1})
						handledIf = true
					} else if ifSt.Else != nil && stmtTerminates(ifSt.Else) && !stmtTerminates(ifSt.Body) {
						curChoices = append(slices.Clone(curChoices), branchChoice{stmt: ifSt, arm: 0})
						handledIf = true
					}
				}
				if !handledIf && stmtMayExitViaBranch(st) {
					sc.noReset = true
				}
			}
			return
		case *ast.CommClause:
			sc := newLexicalScope(cur)
			s.scopeOf[n] = sc
			walk(n.Comm, sc, choices)
			curChoices := slices.Clone(choices)
			for _, st := range n.Body {
				walk(st, sc, curChoices)
				handledIf := false
				if ifSt, ok := st.(*ast.IfStmt); ok {
					if ifSt.Else == nil && stmtTerminates(ifSt.Body) {
						curChoices = append(slices.Clone(curChoices), branchChoice{stmt: ifSt, arm: 1})
						handledIf = true
					} else if ifSt.Else != nil && stmtTerminates(ifSt.Else) && !stmtTerminates(ifSt.Body) {
						curChoices = append(slices.Clone(curChoices), branchChoice{stmt: ifSt, arm: 0})
						handledIf = true
					}
				}
				if !handledIf && stmtMayExitViaBranch(st) {
					sc.noReset = true
				}
			}
			return
		}

		s.scopeOf[node] = cur
		switch n := node.(type) {
		case *ast.BranchStmt:
			if n.Tok == token.GOTO {
				s.hasGoto = true
			}
		case *ast.TypeSpec:
			if cur != s.root && n.Name != nil && n.Name.Name != "_" {
				cur.declare(n.Name.Name, n.Name.Pos())
			}
		case *ast.ValueSpec:
			for _, v := range n.Values {
				walk(v, cur, choices)
			}
			typeIsTableView := isTableViewTypeInScope(n.Type, cur, pkg)
			for i, name := range n.Names {
				s.scopeOf[name] = cur
				if name.Name == "_" {
					continue
				}
				cur.declare(name.Name, n.End())
				if typeIsTableView {
					cur.tableViewVars[name.Name] = true
				}
				if len(n.Values) == len(n.Names) {
					if exprMakesTableViewInScope(n.Values[i], cur, pkg) {
						cur.tableViewVars[name.Name] = true
					}
					cur.exprs[name.Name] = append(cur.exprs[name.Name], localWrite{value: n.Values[i], block: cur, end: n.End()})
				}
			}
			return
		case *ast.AssignStmt:
			for _, rhs := range n.Rhs {
				walk(rhs, cur, choices)
			}
			if n.Tok == token.DEFINE {
				for _, lhs := range n.Lhs {
					if id, ok := lhs.(*ast.Ident); ok && id.Name != "_" {
						// In Go, := introduces a new local unless already declared
						// earlier in the exact same block. Its scope starts after
						// the AssignStmt so RHS refers to any outer variable.
						if prev, exists := cur.declPos[id.Name]; !exists || prev > n.Pos() {
							cur.declare(id.Name, n.End())
						}
					}
				}
			}
			for _, lhs := range n.Lhs {
				walk(lhs, cur, choices)
			}
			if len(n.Lhs) == len(n.Rhs) && (n.Tok == token.DEFINE || n.Tok == token.ASSIGN || n.Tok == token.ADD_ASSIGN) {
				for i, lhs := range n.Lhs {
					id, ok := lhs.(*ast.Ident)
					if !ok || id.Name == "_" {
						continue
					}
					owner := cur
					if n.Tok != token.DEFINE {
						owner = cur.lookup(id.Name, id.Pos())
					}
					if owner != nil {
						if exprMakesTableViewInScope(n.Rhs[i], cur, pkg) {
							owner.tableViewVars[id.Name] = true
						}
						w := localWrite{value: n.Rhs[i], block: cur, end: n.End(), additive: n.Tok == token.ADD_ASSIGN}
						owner.exprs[id.Name] = append(owner.exprs[id.Name], w)
						if n.Tok == token.ASSIGN && !cur.deferred && !cur.inForPost && !cur.noReset && isFreshEmptyBuilderExpr(s, cur, n.Rhs[i]) {
							op := builderOp{kind: builderOpReset, scope: s, block: cur, choices: slices.Clone(choices), pos: n.Pos(), end: n.End()}
							owner.builderOps[id.Name] = append(owner.builderOps[id.Name], op)
						}
					} else if recordPkgWrites && pkg != nil && pkg.decls[id.Name] {
						pkg.exprs[id.Name] = append(pkg.exprs[id.Name], scopedExpr{expr: n.Rhs[i], scope: s})
						if n.Tok == token.ASSIGN && !cur.deferred && !cur.inForPost && !cur.noReset && isFreshEmptyBuilderExpr(s, cur, n.Rhs[i]) {
							op := builderOp{kind: builderOpReset, scope: s, block: cur, choices: slices.Clone(choices), pos: n.Pos(), end: n.End()}
							pkg.builderOps[id.Name] = append(pkg.builderOps[id.Name], op)
						}
					}
				}
			}
			return
		case *ast.CallExpr:
			calls = append(calls, n)
		}

		ast.Inspect(node, func(child ast.Node) bool {
			if child == nil || child == node {
				return true
			}
			walk(child, cur, choices)
			return false
		})
	}
	walk(decl, root, nil)

	recordOp := func(id *ast.Ident, op builderOp) {
		if owner := s.scopeFor(id).lookup(id.Name, id.Pos()); owner != nil {
			owner.builderOps[id.Name] = append(owner.builderOps[id.Name], op)
		} else if recordPkgWrites && pkg != nil && pkg.decls[id.Name] {
			pkg.builderOps[id.Name] = append(pkg.builderOps[id.Name], op)
		}
	}

	for _, n := range calls {
		if sel, ok := n.Fun.(*ast.SelectorExpr); ok {
			if id, ok := sel.X.(*ast.Ident); ok {
				switch {
				case sel.Sel.Name == "Reset" && len(n.Args) == 0:
					if blk := s.scopeFor(n); !blk.deferred && !blk.inForPost && !blk.noReset {
						recordOp(id, builderOp{
							kind:    builderOpReset,
							scope:   s,
							block:   blk,
							choices: slices.Clone(s.choicesOf[n]),
							pos:     n.Pos(),
							end:     n.End(),
						})
					}
				case sel.Sel.Name == "WriteString" && len(n.Args) == 1:
					recordOp(id, builderOp{
						kind:    builderOpWrite,
						expr:    n.Args[0],
						scope:   s,
						block:   s.scopeFor(n),
						choices: slices.Clone(s.choicesOf[n]),
						pos:     n.Pos(),
						end:     n.End(),
					})
				}
			}
		}
		callee := s.callName(n)
		if (callee == "fmt.Fprintf" || callee == "fmt.Fprint" || callee == "fmt.Fprintln") && len(n.Args) >= 2 {
			target := n.Args[0]
			if u, ok := target.(*ast.UnaryExpr); ok && u.Op == token.AND {
				target = u.X
			}
			if id, ok := target.(*ast.Ident); ok {
				var written []ast.Expr
				if callee == "fmt.Fprintf" {
					// Keep the whole fmt.Fprintf call so extractLiterals inspects
					// both format (Args[1]) and interpolated arguments (Args[2:]).
					written = []ast.Expr{n}
				} else {
					written = n.Args[1:]
				}
				for _, w := range written {
					recordOp(id, builderOp{
						kind:    builderOpWrite,
						expr:    w,
						scope:   s,
						block:   s.scopeFor(n),
						choices: slices.Clone(s.choicesOf[n]),
						pos:     n.Pos(),
						end:     n.End(),
					})
				}
			}
		}
	}
	return s
}

// constString folds string literals, constant concatenations, sequential +=
// assignments, fmt.Sprint/Sprintf/Sprintln, strings.Join (on literal or
// variable slices), strings.Builder writes, and single-value local/package
// constants. Used for cloud status format detection and map keys.
func (s *exprScope) constString(expr ast.Expr, seen map[scopeKey]bool) (string, bool) {
	switch e := expr.(type) {
	case *ast.BasicLit:
		if e.Kind == token.STRING {
			v, err := strconv.Unquote(e.Value)
			return v, err == nil
		}
	case *ast.BinaryExpr:
		if e.Op == token.ADD {
			a, okA := s.constString(e.X, seen)
			b, okB := s.constString(e.Y, seen)
			return a + b, okA && okB
		}
	case *ast.ParenExpr:
		return s.constString(e.X, seen)
	case *ast.CallExpr:
		switch s.callName(e) {
		case "fmt.Sprint":
			var sb strings.Builder
			for _, a := range e.Args {
				part, ok := s.constString(a, seen)
				if !ok {
					return "", false
				}
				sb.WriteString(part)
			}
			return sb.String(), len(e.Args) > 0
		case "fmt.Sprintln":
			parts := make([]string, 0, len(e.Args))
			for _, a := range e.Args {
				part, ok := s.constString(a, seen)
				if !ok {
					return "", false
				}
				parts = append(parts, part)
			}
			return strings.Join(parts, " ") + "\n", len(e.Args) > 0
		case "fmt.Sprintf":
			if len(e.Args) >= 1 {
				formatStr, okFmt := s.constString(e.Args[0], seen)
				if !okFmt {
					return "", false
				}
				fmtArgs := make([]any, 0, len(e.Args)-1)
				for _, a := range e.Args[1:] {
					part, ok := s.constString(a, seen)
					if !ok {
						return "", false
					}
					fmtArgs = append(fmtArgs, part)
				}
				rendered := fmt.Sprintf(formatStr, fmtArgs...)
				if !strings.Contains(rendered, "%!") {
					return rendered, true
				}
			}
		case "fmt.Fprint":
			if len(e.Args) >= 2 {
				var sb strings.Builder
				for _, a := range e.Args[1:] {
					part, ok := s.constString(a, seen)
					if !ok {
						return "", false
					}
					sb.WriteString(part)
				}
				return sb.String(), true
			}
		case "fmt.Fprintln":
			if len(e.Args) >= 2 {
				parts := make([]string, 0, len(e.Args)-1)
				for _, a := range e.Args[1:] {
					part, ok := s.constString(a, seen)
					if !ok {
						return "", false
					}
					parts = append(parts, part)
				}
				return strings.Join(parts, " ") + "\n", true
			}
		case "fmt.Fprintf":
			if len(e.Args) >= 2 {
				formatStr, okFmt := s.constString(e.Args[1], seen)
				if !okFmt {
					return "", false
				}
				fmtArgs := make([]any, 0, len(e.Args)-2)
				for _, a := range e.Args[2:] {
					part, ok := s.constString(a, seen)
					if !ok {
						return "", false
					}
					fmtArgs = append(fmtArgs, part)
				}
				rendered := fmt.Sprintf(formatStr, fmtArgs...)
				if !strings.Contains(rendered, "%!") {
					return rendered, true
				}
			}
		case "strings.Join":
			if len(e.Args) == 2 {
				sep, okSep := s.constString(e.Args[1], seen)
				parts, okSlice := s.constStringSlice(e.Args[0], seen)
				if okSep && okSlice && len(parts) > 0 {
					return strings.Join(parts, sep), true
				}
			}
		default:
			if sel, ok := e.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "String" && len(e.Args) == 0 {
				if id, ok := sel.X.(*ast.Ident); ok {
					owner := s.scopeFor(id).lookup(id.Name, id.Pos())
					key := scopeKey{scope: owner, name: id.Name, use: e.Pos()}
					if !seen[key] {
						seen[key] = true
						defer delete(seen, key)
						paths := s.builderWritePaths(owner, id.Name, e)
						var nonEmpty [][]scopedExpr
						for _, p := range paths {
							if len(p) > 0 {
								nonEmpty = append(nonEmpty, p)
							}
						}
						if len(nonEmpty) == 1 {
							var sb strings.Builder
							for _, w := range nonEmpty[0] {
								target := s
								if w.scope != nil {
									target = w.scope
								}
								part, ok := target.constString(w.expr, seen)
								if !ok {
									return "", false
								}
								sb.WriteString(part)
							}
							return sb.String(), true
						}
					}
				}
			}
		}
	case *ast.Ident:
		owner := s.scopeFor(e).lookup(e.Name, e.Pos())
		key := scopeKey{scope: owner, name: e.Name, use: e.Pos()}
		if seen[key] {
			return "", false
		}
		seen[key] = true
		defer delete(seen, key)
		if owner != nil {
			exprs := s.localValues(owner, e)
			if len(exprs) == 1 {
				return s.constString(exprs[0], seen)
			}
			if len(exprs) > 1 && s.allSequentialAdditive(owner, e) {
				var sb strings.Builder
				for _, partExpr := range exprs {
					part, ok := s.constString(partExpr, seen)
					if !ok {
						return "", false
					}
					sb.WriteString(part)
				}
				return sb.String(), true
			}
			return "", false
		}
		if s.pkg != nil {
			if exprs := s.pkg.exprs[e.Name]; len(exprs) == 1 {
				target := s
				if exprs[0].scope != nil {
					target = exprs[0].scope
				}
				return target.constString(exprs[0].expr, seen)
			}
		}
	}
	return "", false
}

func (s *exprScope) constStringSlice(expr ast.Expr, seen map[scopeKey]bool) ([]string, bool) {
	switch e := expr.(type) {
	case *ast.CompositeLit:
		parts := make([]string, 0, len(e.Elts))
		for _, elt := range e.Elts {
			part, ok := s.constString(elt, seen)
			if !ok {
				return nil, false
			}
			parts = append(parts, part)
		}
		return parts, true
	case *ast.ParenExpr:
		return s.constStringSlice(e.X, seen)
	case *ast.CallExpr:
		if id, ok := e.Fun.(*ast.Ident); ok && id.Name == "append" && len(e.Args) >= 1 && s.scopeFor(id).lookup("append", id.Pos()) == nil {
			var base []string
			if baseID, isIdent := e.Args[0].(*ast.Ident); !isIdent || baseID.Name != "nil" {
				var okBase bool
				base, okBase = s.constStringSlice(e.Args[0], seen)
				if !okBase {
					return nil, false
				}
			}
			out := slices.Clone(base)
			for _, a := range e.Args[1:] {
				part, ok := s.constString(a, seen)
				if !ok {
					return nil, false
				}
				out = append(out, part)
			}
			return out, true
		}
	case *ast.Ident:
		owner := s.scopeFor(e).lookup(e.Name, e.Pos())
		key := scopeKey{scope: owner, name: e.Name, use: e.Pos()}
		if seen[key] {
			return nil, false
		}
		seen[key] = true
		defer delete(seen, key)
		if owner != nil {
			if exprs := s.localValues(owner, e); len(exprs) == 1 {
				return s.constStringSlice(exprs[0], seen)
			}
			return nil, false
		}
		if s.pkg != nil {
			if exprs := s.pkg.exprs[e.Name]; len(exprs) == 1 {
				target := s
				if exprs[0].scope != nil {
					target = exprs[0].scope
				}
				return target.constStringSlice(exprs[0].expr, seen)
			}
		}
	}
	return nil, false
}

func (s *exprScope) allSequentialAdditive(owner *lexicalScope, id *ast.Ident) bool {
	use, scope := id.Pos(), s.scopeFor(id)
	var last token.Pos
	for _, w := range owner.exprs[id.Name] {
		if w.block == scope && !w.additive && w.end <= use && w.end > last {
			last = w.end
		}
	}
	seenInit := false
	for _, w := range owner.exprs[id.Name] {
		if w.end < last || w.end > use {
			continue
		}
		if w.block != scope {
			return false
		}
		if !seenInit {
			seenInit = true
			continue
		}
		if !w.additive {
			return false
		}
	}
	return seenInit
}

// formatHasText reports whether expr resolves to a format string that already
// carries localized Russian text or English prose (as opposed to a pass-through
// verb like "%s" or "%s: %w").
func (s *exprScope) formatHasText(expr ast.Expr) bool {
	has := false
	s.extractLiterals(expr, false, false, map[scopeKey]bool{}, func(msg string, _ token.Pos, _, _ bool) {
		if cyrillic.MatchString(msg) || hasEnglishProse(msg, false, false) {
			has = true
		}
	})
	return has
}

// extractLiterals walks expr, resolving local/package variables, string
// concatenations, i18n.T/Tf Russian branches, fmt.Sprint/Sprintf/Sprintln/
// Fprintf, strings.Join (elements and separator), and strings.Builder writes.
func (s *exprScope) extractLiterals(
	expr ast.Expr,
	inFormatArg bool,
	inI18n bool,
	seen map[scopeKey]bool,
	emit func(msg string, pos token.Pos, formattedArg, fromI18n bool),
) {
	if expr == nil {
		return
	}
	switch e := expr.(type) {
	case *ast.BasicLit:
		if e.Kind == token.STRING {
			if v, err := strconv.Unquote(e.Value); err == nil {
				// Inside a package-level helper function (not traversed by
				// earlier rule versions), a bare documented CLI command path
				// passed as a %s argument into a localized Russian format
				// string (e.g. destroyRetry's "evo vm delete " + shellQuote(id))
				// is command syntax, never partial prose or an invalid command.
				if s.inHelper && inFormatArg && !inI18n && !cyrillic.MatchString(v) && exactDocumentedEvoCommands()[strings.TrimSpace(v)] {
					return
				}
				emit(v, e.Pos(), inFormatArg, inI18n)
			}
		}
	case *ast.ParenExpr:
		s.extractLiterals(e.X, inFormatArg, inI18n, seen, emit)
	case *ast.BinaryExpr:
		if e.Op == token.ADD {
			a, okA := s.constString(e.X, map[scopeKey]bool{})
			b, okB := s.constString(e.Y, map[scopeKey]bool{})
			if okA && okB && shouldFoldConcat(a, b) {
				emit(a+b, e.Pos(), inFormatArg, inI18n)
				return
			}
			s.extractLiterals(e.X, inFormatArg, inI18n, seen, emit)
			s.extractLiterals(e.Y, inFormatArg, inI18n, seen, emit)
		}
	case *ast.Ident:
		owner := s.scopeFor(e).lookup(e.Name, e.Pos())
		key := scopeKey{scope: owner, name: e.Name, use: e.Pos()}
		if seen[key] {
			return
		}
		seen[key] = true
		defer delete(seen, key)
		if owner != nil {
			for _, rhs := range s.localValues(owner, e) {
				s.extractLiterals(rhs, inFormatArg, inI18n, seen, emit)
			}
			if owner == s.funcScope && s.paramValues != nil && !s.isParamSuperseded(owner, e) {
				if pv, ok := s.paramValues[e.Name]; ok && pv.scope != nil {
					pv.scope.extractLiterals(pv.expr, inFormatArg, inI18n, seen, emit)
				}
			}
			return
		}
		if s.pkg != nil {
			for _, rhs := range s.pkg.exprs[e.Name] {
				target := s
				if rhs.scope != nil {
					target = rhs.scope
				}
				target.extractLiterals(rhs.expr, inFormatArg, inI18n, seen, emit)
			}
		}
	case *ast.CompositeLit:
		for _, elt := range e.Elts {
			s.extractLiterals(elt, inFormatArg, inI18n, seen, emit)
		}
	case *ast.CallExpr:
		callee := s.callName(e)
		switch callee {
		case i18nImport + ".T":
			if len(e.Args) >= 2 {
				s.extractLiterals(e.Args[1], false, true, seen, emit)
			}
		case i18nImport + ".Tf":
			if len(e.Args) >= 2 {
				s.extractLiterals(e.Args[1], false, true, seen, emit)
				argMode := s.formatHasText(e.Args[1])
				for _, a := range e.Args[2:] {
					s.extractLiterals(a, argMode, false, seen, emit)
				}
			}
		case "fmt.Sprintf":
			if len(e.Args) >= 1 {
				unescapeEmit := func(text string, pos token.Pos, fmtArg, i18n bool) {
					emit(strings.ReplaceAll(text, "%%", "%"), pos, fmtArg, i18n)
				}
				s.extractLiterals(e.Args[0], false, inI18n, seen, unescapeEmit)
				argMode := s.formatHasText(e.Args[0])
				for _, a := range e.Args[1:] {
					s.extractLiterals(a, argMode, inI18n, seen, emit)
				}
			}
		case "fmt.Fprintf":
			if len(e.Args) >= 2 {
				unescapeEmit := func(text string, pos token.Pos, fmtArg, i18n bool) {
					emit(strings.ReplaceAll(text, "%%", "%"), pos, fmtArg, i18n)
				}
				s.extractLiterals(e.Args[1], false, inI18n, seen, unescapeEmit)
				argMode := s.formatHasText(e.Args[1])
				for _, a := range e.Args[2:] {
					s.extractLiterals(a, argMode, inI18n, seen, emit)
				}
			}
		case "fmt.Sprint", "fmt.Sprintln":
			for _, a := range e.Args {
				s.extractLiterals(a, false, inI18n, seen, emit)
			}
		case "strings.Join":
			if len(e.Args) >= 1 {
				s.extractLiterals(e.Args[0], inFormatArg, inI18n, seen, emit)
			}
			if len(e.Args) >= 2 {
				s.extractLiterals(e.Args[1], false, inI18n, seen, emit)
			}
		case "strings.TrimSpace", "strings.TrimPrefix", "strings.TrimSuffix", "strings.Trim",
			"strings.ToLower", "strings.ToUpper", "strings.ReplaceAll", "strings.Replace":
			if len(e.Args) >= 1 {
				s.extractLiterals(e.Args[0], inFormatArg, inI18n, seen, emit)
			}
		default:
			if lit, ok := e.Fun.(*ast.FuncLit); ok && lit.Body != nil {
				s.extractFuncReturns(lit.Body, lit.Type.Results, inFormatArg, inI18n, seen, emit)
				return
			}
			if id, ok := e.Fun.(*ast.Ident); ok {
				owner := s.scopeFor(id).lookup(id.Name, id.Pos())
				if owner != nil {
					key := scopeKey{scope: owner, name: id.Name, use: id.Pos()}
					if !seen[key] {
						seen[key] = true
						defer delete(seen, key)
						for _, rhs := range s.localValues(owner, id) {
							if lit, ok := rhs.(*ast.FuncLit); ok && lit.Body != nil {
								s.extractFuncReturns(lit.Body, lit.Type.Results, inFormatArg, inI18n, seen, emit)
							}
						}
					}
					return
				}
				if id.Name == "string" && len(e.Args) == 1 && s.imports[id.Name] == "" {
					s.extractLiterals(e.Args[0], inFormatArg, inI18n, seen, emit)
					return
				}
				if s.imports[id.Name] == "" && s.pkg != nil && id.Name != "usageT" {
					if pf, ok := s.pkg.stringFuncs[id.Name]; ok {
						key := scopeKey{name: "func:" + id.Name}
						if !seen[key] {
							seen[key] = true
							defer delete(seen, key)
							fnScope := newExprScope(pf.imports, s.pkg, pf.decl, false)
							fnScope.inHelper = true
							fnScope.paramValues = bindCallParams(pf.decl, e.Args, s)
							fnScope.extractFuncReturns(pf.decl.Body, pf.decl.Type.Results, inFormatArg, inI18n, seen, emit)
						}
						return
					}
				}
			}
			if sel, ok := e.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "String" && len(e.Args) == 0 {
				if id, ok := sel.X.(*ast.Ident); ok {
					owner := s.scopeFor(id).lookup(id.Name, id.Pos())
					key := scopeKey{scope: owner, name: id.Name, use: e.Pos()}
					if !seen[key] {
						seen[key] = true
						defer delete(seen, key)
						paths := s.builderWritePaths(owner, id.Name, e)
						type emitKey struct {
							msg          string
							pos          token.Pos
							formattedArg bool
							fromI18n     bool
						}
						emitted := map[emitKey]bool{}
						dedupEmit := func(msg string, pos token.Pos, formattedArg, fromI18n bool) {
							k := emitKey{msg: msg, pos: pos, formattedArg: formattedArg, fromI18n: fromI18n}
							if !emitted[k] {
								emitted[k] = true
								emit(msg, pos, formattedArg, fromI18n)
							}
						}
						for _, pathWrites := range paths {
							if len(pathWrites) > 0 {
								extractBuilderWrites(pathWrites, e.Pos(), inFormatArg, inI18n, seen, dedupEmit)
							}
						}
					}
				}
			}
		}
	}
}

func choicePairConflicts(a, b branchChoice) bool {
	if a.stmt != b.stmt {
		return false
	}
	if a.arm >= 0 && b.arm >= 0 {
		return a.arm != b.arm
	}
	if a.arm >= 0 && b.arm < 0 {
		return a.arm == -(b.arm + 1)
	}
	if a.arm < 0 && b.arm >= 0 {
		return b.arm == -(a.arm + 1)
	}
	return false
}

func choicesConflict(a, b []branchChoice) bool {
	for _, ca := range a {
		for _, cb := range b {
			if choicePairConflicts(ca, cb) {
				return true
			}
		}
	}
	return false
}

func choicesMissing(have, need []branchChoice) []branchChoice {
	var out []branchChoice
	for _, n := range need {
		found := false
		for _, h := range have {
			if h.stmt == n.stmt && h.arm == n.arm {
				found = true
				break
			}
		}
		if !found {
			out = append(out, n)
		}
	}
	return out
}

func negateChoice(c branchChoice) branchChoice {
	if _, ok := c.stmt.(*ast.IfStmt); ok {
		if c.arm == 0 {
			return branchChoice{stmt: c.stmt, arm: 1}
		}
		if c.arm == 1 {
			return branchChoice{stmt: c.stmt, arm: 0}
		}
	}
	return branchChoice{stmt: c.stmt, arm: -(c.arm + 1)}
}

type completedLoop struct {
	span sourceSpan
	stmt ast.Node
}

func completedLoopSpans(opBlock *lexicalScope, usePos token.Pos) []completedLoop {
	var loops []completedLoop
	for b := opBlock; b != nil; b = b.parent {
		if b.repeated.end != token.NoPos && b.closure == nil && !b.repeated.contains(usePos) {
			loops = append(loops, completedLoop{span: b.repeated, stmt: b.loopStmt})
		}
	}
	return loops
}

func stripLoopInternalChoices(choices []branchChoice, loops []completedLoop) []branchChoice {
	if len(loops) == 0 || len(choices) == 0 {
		return choices
	}
	var out []branchChoice
	for _, c := range choices {
		insideLoop := slices.ContainsFunc(loops, func(lp completedLoop) bool {
			return c.stmt != lp.stmt && lp.span.contains(c.stmt.Pos())
		})
		if !insideLoop {
			out = append(out, c)
		}
	}
	return out
}

func (s *exprScope) builderWritePaths(owner *lexicalScope, name string, call *ast.CallExpr) [][]scopedExpr {
	var rawOps []builderOp
	if owner != nil {
		rawOps = slices.Clone(owner.builderOps[name])
	} else if s.pkg != nil {
		rawOps = slices.Clone(s.pkg.builderOps[name])
	}
	if len(rawOps) == 0 {
		return nil
	}
	slices.SortFunc(rawOps, func(a, b builderOp) int {
		return cmp.Compare(a.pos, b.pos)
	})
	if s.hasGoto {
		// Any goto in the function can bypass Reset() or jump backwards to form
		// an unstructured loop; conservatively preserve every write.
		var allWrites []scopedExpr
		for _, op := range rawOps {
			if op.kind == builderOpWrite {
				target := s
				if op.scope != nil {
					target = op.scope
				}
				allWrites = append(allWrites, scopedExpr{expr: op.expr, scope: target})
			}
		}
		if len(allWrites) == 0 {
			return nil
		}
		return [][]scopedExpr{allWrites}
	}
	usePos := call.Pos()
	useScope := s.scopeFor(call)
	useChoices := s.choicesOf[call]
	var enclosingRepeats []completedLoop
	if owner != nil {
		for b := useScope; b != nil && b.closure == useScope.closure; b = b.parent {
			if b.repeated.contains(usePos) {
				enclosingRepeats = append(enclosingRepeats, completedLoop{span: b.repeated, stmt: b.loopStmt})
			}
			if b == owner {
				break
			}
		}
	}

	var ops []builderOp
	for _, op := range rawOps {
		if op.kind == builderOpReset {
			// A Reset in a package-level builder, after the String() call,
			// inside defer/go/ForStmt.Post/completed loop/post-branch, or in
			// another closure/callback cannot be proved to clear bytes already
			// written before String() runs.
			if owner == nil || op.end > usePos {
				continue
			}
			if op.block != nil && (op.block.deferred || op.block.inForPost || op.block.noReset || op.block.closure != useScope.closure) {
				continue
			}
			if len(completedLoopSpans(op.block, usePos)) > 0 {
				continue
			}
			if choicesConflict(useChoices, op.choices) {
				continue
			}
			ops = append(ops, op)
			continue
		}
		if owner != nil {
			// A write inside a loop enclosing String() can run on a previous
			// iteration independently of branches taken on the current iteration.
			// Place a loop-carried copy at the start of the innermost enclosing
			// loop so it survives unless unconditionally Reset before String()
			// on every iteration.
			for _, lp := range enclosingRepeats {
				if lp.span.contains(op.end) {
					carriedOp := op
					carriedOp.carried = true
					carriedOp.pos = lp.span.start
					carriedOp.end = lp.span.start
					carriedOp.choices = stripLoopInternalChoices(op.choices, []completedLoop{lp})
					if !choicesConflict(useChoices, carriedOp.choices) {
						ops = append(ops, carriedOp)
					}
					break
				}
			}
			captured := op.block != nil && op.block.closure != useScope.closure &&
				(useScope.closure != owner.closure || (op.block.closure != nil && op.block.closure.Pos() < usePos))
			if op.end > usePos && !captured {
				continue
			}
			op.choices = stripLoopInternalChoices(op.choices, completedLoopSpans(op.block, usePos))
			if choicesConflict(useChoices, op.choices) {
				continue
			}
		}
		ops = append(ops, op)
	}
	if len(ops) == 0 {
		return nil
	}
	slices.SortFunc(ops, func(a, b builderOp) int {
		if c := cmp.Compare(a.pos, b.pos); c != 0 {
			return c
		}
		if a.carried != b.carried {
			if a.carried {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.end, b.end)
	})

	type simPath struct {
		choices []branchChoice
		writes  []scopedExpr
	}
	applyOp := func(p simPath, op builderOp) simPath {
		if op.kind == builderOpReset {
			p.writes = nil
			return p
		}
		target := s
		if op.scope != nil {
			target = op.scope
		}
		p.writes = append(p.writes, scopedExpr{expr: op.expr, scope: target})
		return p
	}

	paths := []simPath{{choices: slices.Clone(useChoices)}}
	const maxPaths = 256
	for _, op := range ops {
		var next []simPath
		for _, p := range paths {
			if choicesConflict(p.choices, op.choices) {
				next = append(next, p)
				continue
			}
			missing := choicesMissing(p.choices, op.choices)
			if len(missing) == 0 {
				next = append(next, applyOp(p, op))
				continue
			}
			if len(next)+len(missing)+1 > maxPaths {
				if op.kind == builderOpReset {
					// Never force an optional Reset when path budget is capped.
					next = append(next, p)
				} else {
					next = append(next, applyOp(p, op))
				}
				continue
			}
			taken := simPath{
				choices: append(slices.Clone(p.choices), missing...),
				writes:  slices.Clone(p.writes),
			}
			next = append(next, applyOp(taken, op))
			// Partition the entire complement of missing = [m_0, ..., m_{k-1}]
			// so reachable nested else/switch arms are never dropped.
			for idx := range missing {
				altChoices := slices.Clone(p.choices)
				altChoices = append(altChoices, missing[:idx]...)
				altChoices = append(altChoices, negateChoice(missing[idx]))
				next = append(next, simPath{
					choices: altChoices,
					writes:  slices.Clone(p.writes),
				})
			}
		}
		paths = next
	}

	out := make([][]scopedExpr, 0, len(paths))
	for _, p := range paths {
		if len(p.writes) > 0 {
			out = append(out, p.writes)
		}
	}
	return out
}

func extractBuilderWrites(
	writes []scopedExpr,
	callPos token.Pos,
	inFormatArg bool,
	inI18n bool,
	seen map[scopeKey]bool,
	emit func(msg string, pos token.Pos, formattedArg, fromI18n bool),
) {
	type emittedItem struct {
		msg          string
		pos          token.Pos
		formattedArg bool
		fromI18n     bool
	}
	var items []emittedItem
	var combined strings.Builder
	nonI18nFragments := 0
	wordWriteCount := 0
	for _, w := range writes {
		writeHasWord := false
		w.scope.extractLiterals(w.expr, inFormatArg, inI18n, seen, func(msg string, pos token.Pos, formattedArg, fromI18n bool) {
			items = append(items, emittedItem{msg: msg, pos: pos, formattedArg: formattedArg, fromI18n: fromI18n})
			if proseWord.MatchString(msg) {
				writeHasWord = true
			}
			if !fromI18n {
				combined.WriteString(msg)
				nonI18nFragments++
			}
		})
		if writeHasWord {
			wordWriteCount++
		}
	}
	// Multiple word-bearing writes into a strings.Builder (e.g. "Request " +
	// "failed") compose prose rather than substituting a single mask token.
	for _, it := range items {
		fmtArg := it.formattedArg
		if wordWriteCount > 1 {
			fmtArg = false
		}
		emit(it.msg, it.pos, fmtArg, it.fromI18n)
	}
	if nonI18nFragments >= 2 {
		emit(combined.String(), callPos, inFormatArg && wordWriteCount <= 1, false)
	}
}

func (s *exprScope) isParamSuperseded(owner *lexicalScope, id *ast.Ident) bool {
	use, scope := id.Pos(), s.scopeFor(id)
	for block := scope; block != nil && block.closure == scope.closure; block = block.parent {
		for _, w := range owner.exprs[id.Name] {
			if w.block == block && !w.additive && w.end <= use {
				return true
			}
		}
		if block == owner {
			break
		}
	}
	return false
}

func bindCallParams(fn *ast.FuncDecl, args []ast.Expr, caller *exprScope) map[string]scopedExpr {
	if fn.Type.Params == nil || len(args) == 0 {
		return nil
	}
	var out map[string]scopedExpr
	argIdx := 0
	for _, field := range fn.Type.Params.List {
		if _, variadic := field.Type.(*ast.Ellipsis); variadic {
			break
		}
		for _, name := range field.Names {
			if argIdx >= len(args) {
				return out
			}
			if name.Name != "_" {
				if out == nil {
					out = map[string]scopedExpr{}
				}
				out[name.Name] = scopedExpr{expr: args[argIdx], scope: caller}
			}
			argIdx++
		}
	}
	return out
}

func (s *exprScope) extractFuncReturns(
	body *ast.BlockStmt,
	results *ast.FieldList,
	inFormatArg bool,
	inI18n bool,
	seen map[scopeKey]bool,
	emit func(msg string, pos token.Pos, formattedArg, fromI18n bool),
) {
	if body == nil {
		return
	}
	ast.Inspect(body, func(node ast.Node) bool {
		if _, nested := node.(*ast.FuncLit); nested {
			return false
		}
		ret, ok := node.(*ast.ReturnStmt)
		if !ok {
			return true
		}
		if len(ret.Results) == 1 {
			s.extractLiterals(ret.Results[0], inFormatArg, inI18n, seen, emit)
		} else if len(ret.Results) == 0 && results != nil && len(results.List) == 1 && len(results.List[0].Names) == 1 {
			id := &ast.Ident{Name: results.List[0].Names[0].Name, NamePos: ret.Pos()}
			s.scopeOf[id] = s.scopeFor(ret)
			s.extractLiterals(id, inFormatArg, inI18n, seen, emit)
		}
		return true
	})
}

// shouldFoldConcat avoids folding a Cyrillic prefix with an untranslated
// English suffix (which would otherwise mask the English half).
func shouldFoldConcat(a, b string) bool {
	cA, cB := cyrillic.MatchString(a), cyrillic.MatchString(b)
	if cA == cB {
		return true
	}
	if cA && !hasEnglishProse(b, false, false) {
		return true
	}
	if cB && !hasEnglishProse(a, false, false) {
		return true
	}
	return false
}

func isPlainEnglishWord(w string) bool {
	if len(w) < 2 {
		return false
	}
	for i, r := range w {
		if r > unicode.MaxASCII || !unicode.IsLetter(r) {
			return false
		}
		if i > 0 && unicode.IsUpper(r) {
			return false
		}
	}
	return true
}

// A command can appear alongside a field name, tool or flag value in a hint.
func isCommandContextTerm(word string) bool {
	switch word {
	case "addons", "all", "apt", "args", "auto", "aws", "balance", "buckets", "call", "cp", "Debian",
		"deploy", "destroy", "endpoint", "evo", "flavor", "flavors", "floating", "id", "image",
		"Key", "keyring", "logs", "loopback", "ls", "Marketplace", "name", "nc", "nodepools", "none",
		"options", "Organization", "output", "printf", "rclone", "region", "Release", "running", "stable", "state", "stdin",
		"tenant", "ubuntu", "zone", "zones":
		return true
	}
	return false
}

func hasMixedEnglishPhrase(msg string) bool {
	body := errTextURL.ReplaceAllString(msg, " · ")
	s := errTextCommand.ReplaceAllString(body, " · ")
	commandRemoved := s != body
	s = errTextProduct.ReplaceAllString(s, " · ")
	s = wrapVerb.ReplaceAllString(s, " · ")
	var run int
	for _, tok := range strings.Fields(s) {
		core := strings.TrimLeft(tok, "<([{«\"'`")
		if core != tok {
			run = 0
		}
		trimmed := strings.TrimRight(core, ">,.;:!?)]}…»\"'`")
		if isPlainEnglishWord(errContraction.Replace(trimmed)) {
			run++
			if run >= 2 || (commandRemoved && !isCommandContextTerm(trimmed)) {
				return true
			}
		} else {
			run = 0
		}
		if trimmed != core {
			run = 0
		}
	}
	return false
}

func hasEnglishProse(msg string, formattedArg, inI18n bool) bool {
	if cyrillic.MatchString(msg) {
		if !inI18n {
			prose := wrapIdent.ReplaceAllString(wrapVerb.ReplaceAllString(msg, " "), " ")
			return proseWord.MatchString(errorTextTerm.ReplaceAllString(prose, " "))
		}
		return hasMixedEnglishPhrase(msg)
	}
	prose := wrapIdent.ReplaceAllString(wrapVerb.ReplaceAllString(msg, " "), " ")
	cleaned := errorTextTerm.ReplaceAllString(prose, " ")
	words := proseWord.FindAllString(cleaned, -1)
	if formattedArg {
		// Inside a localized Russian format string (e.g. "неверный %s"),
		// a single lowercase identifier token like "port" is data, whereas
		// multi-word prose like "request failed" is untranslated text.
		return len(words) >= 2
	}
	return len(words) >= 1
}

func checkErrorText(imports map[string]string, pkg *pkgExprs, decl ast.Decl, dir, rel, owner string, report func(string, string, token.Pos)) {
	scope := newExprScope(imports, pkg, decl, false)

	// Only the fmt.Errorf format itself can introduce a wrapped error.
	type textSource int
	const (
		otherText textSource = iota
		errorArgument
		errorFormat
	)
	emitChecked := func(kind, msg string, pos token.Pos, formattedArg, fromI18n bool, source textSource) {
		hasCyrillic := cyrillic.MatchString(msg)
		isWrap := source == errorFormat && strings.Contains(msg, "%w")
		bareCyrillic := hasCyrillic && (source != otherText || !strings.HasSuffix(rel, "_ru.go"))
		if !fromI18n && (bareCyrillic || (isWrap && englishWraps[dir] == "")) {
			report(kind, msg, pos)
			return
		}
		if dir != "internal/errors" && cloudStatusFormat(msg) {
			return // Checked separately as a cloud status format.
		}
		if isWrap {
			if englishWraps[dir] != "" {
				return
			}
			// A copied format must satisfy the original wrap rule even if its
			// only word is a technical term such as API.
			if !hasCyrillic && wrapWord.MatchString(wrapIdent.ReplaceAllString(wrapVerb.ReplaceAllString(msg, " "), " ")) {
				report(kind, msg, pos)
				return
			}
		} else if dir == "internal/mcp" {
			return
		}
		if hasEnglishProse(msg, formattedArg, fromI18n) {
			report(kind, msg, pos)
		}
	}

	read := func(kind string, expr ast.Expr) {
		scope.extractLiterals(expr, false, false, map[scopeKey]bool{}, func(msg string, pos token.Pos, formattedArg, fromI18n bool) {
			emitChecked(kind, msg, pos, formattedArg, fromI18n, otherText)
		})
	}

	readJSONOnly := func(kind string, expr ast.Expr) {
		scope.extractLiterals(expr, false, false, map[scopeKey]bool{}, func(msg string, pos token.Pos, _, fromI18n bool) {
			if !fromI18n && cyrillic.MatchString(msg) {
				report(kind, msg, pos)
			}
		})
	}

	readStdError := func(args []ast.Expr, source textSource) {
		if len(args) == 0 {
			return
		}
		scope.extractLiterals(args[0], false, false, map[scopeKey]bool{}, func(msg string, pos token.Pos, formattedArg, fromI18n bool) {
			emitChecked("message", msg, pos, formattedArg, fromI18n, source)
		})
		if len(args) == 1 {
			return
		}
		argMode := scope.formatHasText(args[0])
		for _, a := range args[1:] {
			scope.extractLiterals(a, argMode, false, map[scopeKey]bool{}, func(msg string, pos token.Pos, formattedArg, fromI18n bool) {
				emitChecked("message", msg, pos, formattedArg, fromI18n, errorArgument)
			})
		}
	}

	fn, isFunc := decl.(*ast.FuncDecl)
	if isFunc && fn.Body != nil && fn.Type.Results != nil && len(fn.Type.Results.List) == 1 {
		resField := fn.Type.Results.List[0]
		typ, ok := resField.Type.(*ast.Ident)
		name := fn.Name.Name
		kind := ""
		if ok && typ.Name == "string" {
			switch {
			case fn.Recv != nil && name == "Error" && fn.Type.Params.NumFields() == 0:
				kind = "Error()"
			case strings.HasPrefix(name, "hint") || strings.HasSuffix(name, "Hint"):
				kind = "hint"
			}
		}
		if kind != "" {
			ast.Inspect(fn.Body, func(node ast.Node) bool {
				if _, nested := node.(*ast.FuncLit); nested {
					return false
				}
				if ret, ok := node.(*ast.ReturnStmt); ok {
					if len(ret.Results) == 1 {
						read(kind, ret.Results[0])
					} else if len(ret.Results) == 0 && len(resField.Names) == 1 {
						// An implicit result reads the variable at the return statement.
						id := &ast.Ident{Name: resField.Names[0].Name, NamePos: ret.Pos()}
						scope.scopeOf[id] = scope.scopeFor(ret)
						read(kind, id)
					}
				}
				return true
			})
		}
	}

	// Mark KeyValueExprs of inner map[string]string tables inside
	// map[string]map[string]string (e.g. cloud state lookup tables) and Russian
	// tableView.Fields/Headers field-display tables so their "error"/"hint" keys
	// are not misclassified as error prose, while still walking every descendant
	// expression for cloud status formats.
	nestedStringMapKVs := map[*ast.KeyValueExpr]bool{}
	if dir == "internal/cli" {
		markDeclFieldLabelTableKVs(decl, pkg, nestedStringMapKVs)
		collectTableViewBindings(decl, scope, pkg, nestedStringMapKVs)
	}

	ast.Inspect(decl, func(node ast.Node) bool {
		switch e := node.(type) {
		case *ast.CompositeLit:
			if isNestedStringMap(e.Type) {
				for _, elt := range e.Elts {
					if kv, ok := elt.(*ast.KeyValueExpr); ok {
						if inner, ok := kv.Value.(*ast.CompositeLit); ok {
							for _, ielt := range inner.Elts {
								if ikv, ok := ielt.(*ast.KeyValueExpr); ok {
									nestedStringMapKVs[ikv] = true
								}
							}
						}
					}
				}
			}
			if isCLIErrorType(scope, dir, e.Type) && len(e.Elts) >= 2 {
				if _, keyed := e.Elts[0].(*ast.KeyValueExpr); !keyed {
					read("message", e.Elts[1])
					if len(e.Elts) >= 3 {
						read("hint", e.Elts[2])
					}
				}
			}
		case *ast.AssignStmt:
			if len(e.Lhs) == len(e.Rhs) {
				for i, lhs := range e.Lhs {
					switch k := lhs.(type) {
					case *ast.SelectorExpr:
						if k.Sel.Name == "Message" || k.Sel.Name == "Hint" || k.Sel.Name == "CleanupHint" {
							read(k.Sel.Name, e.Rhs[i])
						}
					case *ast.IndexExpr:
						if key, ok := scope.constString(k.Index, map[scopeKey]bool{}); ok && (key == "hint" || key == "cleanup_hint" || key == "error") {
							read(key, e.Rhs[i])
						}
					}
				}
			}
		case *ast.BinaryExpr:
			if dir != "internal/errors" && e.Op == token.ADD {
				if v, ok := scope.constString(e, map[scopeKey]bool{}); ok && cloudStatusFormat(v) {
					report("cloud status", v, e.Pos())
					return false
				}
			}
		case *ast.BasicLit:
			if dir != "internal/errors" && e.Kind == token.STRING {
				msg, _ := strconv.Unquote(e.Value)
				if cloudStatusFormat(msg) {
					report("cloud status", msg, e.Pos())
				}
			}
		case *ast.CallExpr:
			callee := scope.callName(e)
			localFunc := ""
			if id, ok := e.Fun.(*ast.Ident); ok && scope.scopeFor(id).lookup(id.Name, id.Pos()) == nil && scope.imports[id.Name] == "" {
				localFunc = id.Name
				if dir == "internal/errors" {
					callee = cliErrorsImport + "." + id.Name
				}
			}
			if dir != "internal/errors" {
				switch {
				case callee == "fmt.Sprint" || callee == "fmt.Sprintln" || callee == "strings.Join":
					if v, ok := scope.constString(e, map[scopeKey]bool{}); ok && cloudStatusFormat(v) {
						report("cloud status", v, e.Pos())
					}
				case isBuilderStringCall(e):
					for _, v := range scope.builderConstStrings(e) {
						if cloudStatusFormat(v) {
							report("cloud status", v, e.Pos())
							break
						}
					}
				case callee == "fmt.Sprintf" && len(e.Args) >= 1:
					f0, ok0 := scope.constString(e.Args[0], map[scopeKey]bool{})
					f0Unescaped := strings.ReplaceAll(f0, "%%", "%")
					if ok0 && !cloudStatusFormat(f0) && cloudStatusFormat(f0Unescaped) {
						report("cloud status", f0Unescaped, e.Pos())
					} else if !(ok0 && cloudStatusFormat(f0)) {
						if v, ok := scope.constString(e, map[scopeKey]bool{}); ok && cloudStatusFormat(v) {
							report("cloud status", v, e.Pos())
						}
					} else if id, ok := e.Args[0].(*ast.Ident); ok && !singleLiteralCloudStatus(scope, id) {
						report("cloud status", f0, id.Pos())
					}
				case callee == "fmt.Fprintf" && len(e.Args) >= 2:
					f1, ok1 := scope.constString(e.Args[1], map[scopeKey]bool{})
					f1Unescaped := strings.ReplaceAll(f1, "%%", "%")
					if ok1 && !cloudStatusFormat(f1) && cloudStatusFormat(f1Unescaped) {
						report("cloud status", f1Unescaped, e.Pos())
					} else if !(ok1 && cloudStatusFormat(f1)) {
						if v, ok := scope.constString(e, map[scopeKey]bool{}); ok && cloudStatusFormat(v) {
							report("cloud status", v, e.Pos())
						}
					} else if id, ok := e.Args[1].(*ast.Ident); ok && !singleLiteralCloudStatus(scope, id) {
						report("cloud status", f1, id.Pos())
					}
				case callee == "fmt.Errorf" && len(e.Args) >= 1:
					if id, ok := e.Args[0].(*ast.Ident); ok {
						if v, ok := scope.constString(id, map[scopeKey]bool{}); ok && cloudStatusFormat(v) && !singleLiteralCloudStatus(scope, id) {
							report("cloud status", v, id.Pos())
						}
					}
				}
			}
			if sel, ok := e.Fun.(*ast.SelectorExpr); ok {
				switch {
				case sel.Sel.Name == "Hint" && len(e.Args) > 0:
					read("hint", e.Args[0])
				case sel.Sel.Name == "Errorf" && callee != "fmt.Errorf":
					readStdError(e.Args, errorFormat)
				case sel.Sel.Name == "JSONError" && len(e.Args) >= 4:
					readJSONOnly("message", e.Args[2])
					readJSONOnly("hint", e.Args[3])
				}
			}
			if dir == "internal/tools" {
				switch localFunc {
				case "usageT", "usageErr":
					if len(e.Args) >= 2 {
						scope.extractLiterals(e.Args[1], false, true, map[scopeKey]bool{}, func(msg string, pos token.Pos, formattedArg, fromI18n bool) {
							emitChecked("message", msg, pos, formattedArg, fromI18n, otherText)
						})
						argMode := scope.formatHasText(e.Args[1])
						for _, a := range e.Args[2:] {
							scope.extractLiterals(a, argMode, false, map[scopeKey]bool{}, func(msg string, pos token.Pos, formattedArg, fromI18n bool) {
								emitChecked("message", msg, pos, formattedArg, fromI18n, errorArgument)
							})
						}
					}
				case "ruleErr":
					if len(e.Args) >= 3 {
						read("message", e.Args[2])
						for _, a := range e.Args[3:] {
							read("hint", a)
						}
					}
				case "addHint", "appendCleanupHint":
					if len(e.Args) >= 2 {
						read("hint", e.Args[1])
					}
				}
			}
			switch callee {
			case "fmt.Errorf":
				readStdError(e.Args, errorFormat)
			case "errors.New":
				readStdError(e.Args, errorArgument)
			case cliErrorsImport + ".Prefix":
				if len(e.Args) >= 1 {
					read("message", e.Args[0])
				}
			case cliErrorsImport + ".New", cliErrorsImport + ".Wrap":
				if len(e.Args) >= 3 {
					read("message", e.Args[1])
					read("hint", e.Args[2])
				}
			case cliErrorsImport + ".Suffix":
				if len(e.Args) >= 2 {
					read("message", e.Args[1])
				}
			case cliErrorsImport + ".NetworkHint":
				if len(e.Args) >= 2 {
					read("hint", e.Args[1])
				}
			}
		case *ast.KeyValueExpr:
			if nestedStringMapKVs[e] {
				return true
			}
			switch k := e.Key.(type) {
			case *ast.Ident:
				if k.Name == "Message" || k.Name == "Hint" || k.Name == "CleanupHint" {
					read(k.Name, e.Value)
				}
			case *ast.BasicLit:
				name, _ := strconv.Unquote(k.Value)
				if name == "hint" || name == "cleanup_hint" || name == "error" {
					read(name, e.Value)
				}
			}
		}
		return true
	})
}

func isCLIErrorType(scope *exprScope, dir string, expr ast.Expr) bool {
	switch t := expr.(type) {
	case *ast.Ident:
		return dir == "internal/errors" && t.Name == "CLIError" && scope.scopeFor(t).lookup(t.Name, t.Pos()) == nil
	case *ast.SelectorExpr:
		id, ok := t.X.(*ast.Ident)
		return ok && t.Sel.Name == "CLIError" && scope.scopeFor(id).lookup(id.Name, id.Pos()) == nil && scope.imports[id.Name] == cliErrorsImport
	}
	return false
}

func isBuilderStringCall(e *ast.CallExpr) bool {
	sel, ok := e.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "String" || len(e.Args) != 0 {
		return false
	}
	_, ok = sel.X.(*ast.Ident)
	return ok
}

// singleLiteralCloudStatus reports whether id resolves directly to a single
// BasicLit, BinaryExpr or CallExpr whose own node already reported the cloud status.
func singleLiteralCloudStatus(scope *exprScope, id *ast.Ident) bool {
	owner := scope.scopeFor(id).lookup(id.Name, id.Pos())
	if owner == nil {
		return true
	}
	vals := scope.localValues(owner, id)
	if len(vals) != 1 {
		return false
	}
	switch v := vals[0].(type) {
	case *ast.BasicLit, *ast.BinaryExpr:
		return true
	case *ast.CallExpr:
		callee := scope.callName(v)
		return callee == "fmt.Sprint" || callee == "fmt.Sprintln" || callee == "fmt.Sprintf" || callee == "strings.Join" || isBuilderStringCall(v)
	}
	return false
}

func isStringIdent(e ast.Expr) bool {
	id, ok := e.(*ast.Ident)
	return ok && id.Name == "string"
}

func isNestedStringMap(e ast.Expr) bool {
	outer, ok := e.(*ast.MapType)
	if !ok || !isStringIdent(outer.Key) {
		return false
	}
	inner, ok := outer.Value.(*ast.MapType)
	return ok && isStringIdent(inner.Key) && isStringIdent(inner.Value)
}

func (s *exprScope) builderConstStrings(call *ast.CallExpr) []string {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return nil
	}
	id, ok := sel.X.(*ast.Ident)
	if !ok {
		return nil
	}
	owner := s.scopeFor(id).lookup(id.Name, id.Pos())
	paths := s.builderWritePaths(owner, id.Name, call)
	seen := map[string]bool{}
	var out []string
	for _, p := range paths {
		var sb strings.Builder
		allConst := true
		for _, w := range p {
			target := s
			if w.scope != nil {
				target = w.scope
			}
			part, ok := target.constString(w.expr, map[scopeKey]bool{})
			if !ok {
				allConst = false
				break
			}
			sb.WriteString(part)
		}
		if allConst {
			v := sb.String()
			if !seen[v] {
				seen[v] = true
				out = append(out, v)
			}
		}
	}
	return out
}

var fieldIdentKey = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

func isTableViewTypeInScope(e ast.Expr, cur *lexicalScope, pkg *pkgExprs) bool {
	if pkg == nil || !pkg.hasTableViewType || e == nil {
		return false
	}
	for {
		switch x := e.(type) {
		case *ast.ParenExpr:
			e = x.X
			continue
		case *ast.StarExpr:
			e = x.X
			continue
		}
		break
	}
	id, ok := e.(*ast.Ident)
	if !ok || id.Name != "tableView" {
		return false
	}
	return cur == nil || cur.lookup("tableView", id.Pos()) == nil
}

func exprMakesTableViewInScope(e ast.Expr, cur *lexicalScope, pkg *pkgExprs) bool {
	for {
		switch x := e.(type) {
		case *ast.ParenExpr:
			e = x.X
			continue
		case *ast.UnaryExpr:
			if x.Op == token.AND {
				e = x.X
				continue
			}
		case *ast.CompositeLit:
			return isTableViewTypeInScope(x.Type, cur, pkg)
		case *ast.CallExpr:
			if id, ok := x.Fun.(*ast.Ident); ok && id.Name == "new" && len(x.Args) == 1 && (cur == nil || cur.lookup("new", id.Pos()) == nil) {
				return isTableViewTypeInScope(x.Args[0], cur, pkg)
			}
		}
		return false
	}
}

func isTableViewExpr(e ast.Expr, sc *exprScope, pkg *pkgExprs) bool {
	for {
		if p, ok := e.(*ast.ParenExpr); ok {
			e = p.X
			continue
		}
		break
	}
	var cur *lexicalScope
	if sc != nil {
		cur = sc.scopeFor(e)
	}
	if exprMakesTableViewInScope(e, cur, pkg) {
		return true
	}
	id, ok := e.(*ast.Ident)
	if !ok {
		return false
	}
	if sc != nil {
		if owner := sc.scopeFor(id).lookup(id.Name, id.Pos()); owner != nil {
			return owner.tableViewVars[id.Name]
		}
	}
	return pkg != nil && pkg.tableViewVars[id.Name]
}

func isStringMap(e ast.Expr) bool {
	mt, ok := e.(*ast.MapType)
	return ok && isStringIdent(mt.Key) && isStringIdent(mt.Value)
}

func isValidRussianFieldTitle(val string) bool {
	trimmed := strings.TrimSpace(val)
	if trimmed == "" || !cyrillic.MatchString(trimmed) {
		return false
	}
	if strings.ContainsAny(trimmed, ".!?") || len(strings.Fields(trimmed)) > 5 {
		return false
	}
	return !hasEnglishProse(trimmed, false, false) && !cloudStatusFormat(trimmed)
}

func isNonErrorFieldKey(key string) bool {
	switch key {
	case "error", "hint", "cleanup_hint", "reason", "code", "message", "status":
		return false
	}
	return fieldIdentKey.MatchString(key)
}

func isFieldLabelKVs(kvs []*ast.KeyValueExpr) bool {
	if len(kvs) < 2 {
		return false
	}
	hasNonErrorField := false
	for _, kv := range kvs {
		kLit, okK := kv.Key.(*ast.BasicLit)
		vLit, okV := kv.Value.(*ast.BasicLit)
		if !okK || !okV || kLit.Kind != token.STRING || vLit.Kind != token.STRING {
			return false
		}
		key, errK := strconv.Unquote(kLit.Value)
		val, errV := strconv.Unquote(vLit.Value)
		if errK != nil || errV != nil || !fieldIdentKey.MatchString(key) || !isValidRussianFieldTitle(val) {
			return false
		}
		if isNonErrorFieldKey(key) {
			hasNonErrorField = true
		}
	}
	return hasNonErrorField
}

func markFieldLabelMapLit(lit *ast.CompositeLit, out map[*ast.KeyValueExpr]bool) {
	if !isStringMap(lit.Type) {
		return
	}
	kvs := make([]*ast.KeyValueExpr, 0, len(lit.Elts))
	for _, elt := range lit.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			return
		}
		kvs = append(kvs, kv)
	}
	if isFieldLabelKVs(kvs) {
		for _, kv := range kvs {
			out[kv] = true
		}
	}
}

func markFieldLabelPairSliceLit(lit *ast.CompositeLit, spec fieldPairSpec, out map[*ast.KeyValueExpr]bool) {
	arr, ok := lit.Type.(*ast.ArrayType)
	if !ok || arr.Len != nil || len(lit.Elts) < 2 {
		return
	}
	// Never exempt slices of CLIError or map payloads.
	if _, isMap := arr.Elt.(*ast.MapType); isMap {
		return
	}
	elemType := arr.Elt
	if star, ok := elemType.(*ast.StarExpr); ok {
		elemType = star.X
	}
	switch t := elemType.(type) {
	case *ast.Ident:
		if t.Name == "CLIError" {
			return
		}
	case *ast.SelectorExpr:
		if t.Sel.Name == "CLIError" {
			return
		}
	}
	var pairKVs []*ast.KeyValueExpr
	hasNonErrorField := false
	for _, elt := range lit.Elts {
		inner, ok := elt.(*ast.CompositeLit)
		if !ok || len(inner.Elts) != 2 {
			return
		}
		kv0, ok0 := inner.Elts[0].(*ast.KeyValueExpr)
		kv1, ok1 := inner.Elts[1].(*ast.KeyValueExpr)
		if !ok0 || !ok1 {
			return
		}
		kName0, okK0 := kv0.Key.(*ast.Ident)
		kName1, okK1 := kv1.Key.(*ast.Ident)
		if !okK0 || !okK1 {
			return
		}
		var keyKV, valKV *ast.KeyValueExpr
		switch {
		case kName0.Name == spec.keyField && kName1.Name == spec.valField:
			keyKV, valKV = kv0, kv1
		case kName1.Name == spec.keyField && kName0.Name == spec.valField:
			keyKV, valKV = kv1, kv0
		default:
			return
		}
		kLit, okK := keyKV.Value.(*ast.BasicLit)
		vLit, okV := valKV.Value.(*ast.BasicLit)
		if !okK || !okV || kLit.Kind != token.STRING || vLit.Kind != token.STRING {
			return
		}
		key, errK := strconv.Unquote(kLit.Value)
		val, errV := strconv.Unquote(vLit.Value)
		if errK != nil || errV != nil || !fieldIdentKey.MatchString(key) || !isValidRussianFieldTitle(val) {
			return
		}
		if isNonErrorFieldKey(key) {
			hasNonErrorField = true
		}
		pairKVs = append(pairKVs, keyKV, valKV)
	}
	if hasNonErrorField {
		for _, kv := range pairKVs {
			out[kv] = true
		}
	}
}

type localMapUse struct {
	owner *lexicalScope
	id    *ast.Ident
}

type localPairUse struct {
	owner *lexicalScope
	id    *ast.Ident
	spec  fieldPairSpec
}

// localTableViewReachingWrites returns only same-closure, non-deferred writes
// to id that precede and can reach the specific tableView binding at id.Pos().
// Subsequent reassignments (e.g. reusing a local variable for response data
// after populating tableView.Fields) are never exempted.
func localTableViewReachingWrites(sc *exprScope, owner *lexicalScope, id *ast.Ident) []ast.Expr {
	writes := owner.exprs[id.Name]
	use, scope := id.Pos(), sc.scopeFor(id)
	var last token.Pos
	var excluded []sourceSpan
	for block := scope; block != nil && block.closure == scope.closure; block = block.parent {
		for _, w := range writes {
			if w.block == block && !w.additive && !w.block.deferred && w.end <= use && w.end > last {
				last = w.end
			}
		}
		if block.excluded.end != token.NoPos {
			excluded = append(excluded, block.excluded)
		}
		if block == owner {
			break
		}
	}
	var values []ast.Expr
	for _, w := range writes {
		if w.block.closure != scope.closure || w.block.deferred {
			continue
		}
		if last <= w.end && w.end <= use && !slices.ContainsFunc(excluded, func(r sourceSpan) bool {
			return r.contains(w.end)
		}) {
			values = append(values, w.value)
		}
	}
	return values
}

// collectTableViewBindings finds maps and pair slices genuinely bound to a
// verified package-level internal/cli.tableView.Fields or Headers field. When
// out is non-nil it marks qualifying KeyValueExprs inside decl; otherwise it
// records package-level variable bindings into pkg.
func collectTableViewBindings(decl ast.Decl, sc *exprScope, pkg *pkgExprs, out map[*ast.KeyValueExpr]bool) {
	if pkg == nil || !pkg.hasTableViewType {
		return
	}
	var localMapUses []localMapUse
	var localPairUses []localPairUse

	recordMapBinding := func(expr ast.Expr) {
		switch rhs := expr.(type) {
		case *ast.CompositeLit:
			if out != nil {
				markFieldLabelMapLit(rhs, out)
			}
		case *ast.Ident:
			if owner := sc.scopeFor(rhs).lookup(rhs.Name, rhs.Pos()); owner != nil {
				localMapUses = append(localMapUses, localMapUse{owner: owner, id: rhs})
			} else if pkg != nil && pkg.decls[rhs.Name] {
				pkg.fieldLabelVars[rhs.Name] = true
			}
		}
	}

	recordPairBinding := func(src ast.Expr, spec fieldPairSpec) {
		switch x := src.(type) {
		case *ast.CompositeLit:
			if out != nil {
				markFieldLabelPairSliceLit(x, spec, out)
			}
		case *ast.Ident:
			if owner := sc.scopeFor(x).lookup(x.Name, x.Pos()); owner != nil {
				localPairUses = append(localPairUses, localPairUse{owner: owner, id: x, spec: spec})
			} else if pkg != nil && pkg.decls[x.Name] {
				pkg.fieldPairVars[x.Name] = spec
			}
		}
	}

	// Pass 1: direct tableView{Fields: ...} and tv.Fields = ... assignments.
	ast.Inspect(decl, func(node ast.Node) bool {
		switch n := node.(type) {
		case *ast.CompositeLit:
			if isTableViewTypeInScope(n.Type, sc.scopeFor(n), pkg) {
				for _, elt := range n.Elts {
					if kv, ok := elt.(*ast.KeyValueExpr); ok {
						if k, ok := kv.Key.(*ast.Ident); ok && (k.Name == "Fields" || k.Name == "Headers") {
							recordMapBinding(kv.Value)
						}
					}
				}
			}
		case *ast.AssignStmt:
			if len(n.Lhs) == len(n.Rhs) {
				for i, lhs := range n.Lhs {
					if sel, ok := lhs.(*ast.SelectorExpr); ok && (sel.Sel.Name == "Fields" || sel.Sel.Name == "Headers") && isTableViewExpr(sel.X, sc, pkg) {
						recordMapBinding(n.Rhs[i])
					}
				}
			}
		}
		return true
	})

	isTargetMap := func(expr ast.Expr) bool {
		switch x := expr.(type) {
		case *ast.SelectorExpr:
			return (x.Sel.Name == "Fields" || x.Sel.Name == "Headers") && isTableViewExpr(x.X, sc, pkg)
		case *ast.Ident:
			if owner := sc.scopeFor(x).lookup(x.Name, x.Pos()); owner != nil {
				for _, u := range localMapUses {
					if u.owner != owner || u.id.Name != x.Name {
						continue
					}
					if len(owner.exprs[x.Name]) == 0 {
						return true
					}
					useVals := localTableViewReachingWrites(sc, u.owner, u.id)
					curVals := localTableViewReachingWrites(sc, owner, x)
					for _, cv := range curVals {
						if slices.Contains(useVals, cv) {
							return true
						}
					}
				}
			}
		}
		return false
	}

	matchElemField := func(expr ast.Expr, elemName, idxName string, src ast.Expr) (string, bool) {
		sel, ok := expr.(*ast.SelectorExpr)
		if !ok {
			return "", false
		}
		if elemName != "" {
			if id, ok := sel.X.(*ast.Ident); ok && id.Name == elemName {
				return sel.Sel.Name, true
			}
		}
		if idxName != "" {
			if ix, ok := sel.X.(*ast.IndexExpr); ok {
				if idxID, ok := ix.Index.(*ast.Ident); ok && idxID.Name == idxName {
					if srcID, okS := src.(*ast.Ident); okS {
						if baseID, okB := ix.X.(*ast.Ident); okB && baseID.Name == srcID.Name {
							return sel.Sel.Name, true
						}
					}
				}
			}
		}
		return "", false
	}

	// Pass 2: range / indexed loops populating a verified tableView.Fields/Headers
	// map (or a local map assigned to one) from a slice of key/label pairs.
	ast.Inspect(decl, func(node ast.Node) bool {
		switch n := node.(type) {
		case *ast.RangeStmt:
			if n.Body == nil {
				return true
			}
			var idxName, elemName string
			if id, ok := n.Key.(*ast.Ident); ok && id.Name != "_" {
				idxName = id.Name
			}
			if id, ok := n.Value.(*ast.Ident); ok && id.Name != "_" {
				elemName = id.Name
			}
			ast.Inspect(n.Body, func(inner ast.Node) bool {
				as, ok := inner.(*ast.AssignStmt)
				if !ok || as.Tok != token.ASSIGN || len(as.Lhs) != 1 || len(as.Rhs) != 1 {
					return true
				}
				ix, ok := as.Lhs[0].(*ast.IndexExpr)
				if !ok || !isTargetMap(ix.X) {
					return true
				}
				kField, okK := matchElemField(ix.Index, elemName, idxName, n.X)
				vField, okV := matchElemField(as.Rhs[0], elemName, idxName, n.X)
				if okK && okV && kField != vField {
					recordPairBinding(n.X, fieldPairSpec{keyField: kField, valField: vField})
				}
				return true
			})
		case *ast.ForStmt:
			if n.Body == nil {
				return true
			}
			var idxName string
			var srcExpr ast.Expr
			if bin, ok := n.Cond.(*ast.BinaryExpr); ok && bin.Op == token.LSS {
				if id, ok := bin.X.(*ast.Ident); ok {
					if call, ok := bin.Y.(*ast.CallExpr); ok && len(call.Args) == 1 {
						if fn, ok := call.Fun.(*ast.Ident); ok && fn.Name == "len" {
							idxName = id.Name
							srcExpr = call.Args[0]
						}
					}
				}
			}
			if idxName == "" || srcExpr == nil {
				return true
			}
			ast.Inspect(n.Body, func(inner ast.Node) bool {
				as, ok := inner.(*ast.AssignStmt)
				if !ok || as.Tok != token.ASSIGN || len(as.Lhs) != 1 || len(as.Rhs) != 1 {
					return true
				}
				ix, ok := as.Lhs[0].(*ast.IndexExpr)
				if !ok || !isTargetMap(ix.X) {
					return true
				}
				kField, okK := matchElemField(ix.Index, "", idxName, srcExpr)
				vField, okV := matchElemField(as.Rhs[0], "", idxName, srcExpr)
				if okK && okV && kField != vField {
					recordPairBinding(srcExpr, fieldPairSpec{keyField: kField, valField: vField})
				}
				return true
			})
		}
		return true
	})

	if out == nil {
		return
	}
	for _, u := range localMapUses {
		for _, expr := range localTableViewReachingWrites(sc, u.owner, u.id) {
			if lit, ok := expr.(*ast.CompositeLit); ok {
				markFieldLabelMapLit(lit, out)
			}
		}
	}
	for _, u := range localPairUses {
		for _, expr := range localTableViewReachingWrites(sc, u.owner, u.id) {
			if lit, ok := expr.(*ast.CompositeLit); ok {
				markFieldLabelPairSliceLit(lit, u.spec, out)
			}
		}
	}
}

// markDeclFieldLabelTableKVs marks KeyValueExprs belonging to a package-level
// Russian field/column display table in internal/cli that is genuinely bound to
// tableView.Fields or tableView.Headers, without exempting JSON/map answer
// literals, []CLIError, or any value containing English prose.
func markDeclFieldLabelTableKVs(decl ast.Decl, pkg *pkgExprs, out map[*ast.KeyValueExpr]bool) {
	gd, ok := decl.(*ast.GenDecl)
	if !ok || gd.Tok != token.VAR || pkg == nil {
		return
	}
	for _, spec := range gd.Specs {
		vs, ok := spec.(*ast.ValueSpec)
		if !ok || len(vs.Names) != len(vs.Values) {
			continue
		}
		for i, name := range vs.Names {
			lit, ok := vs.Values[i].(*ast.CompositeLit)
			if !ok {
				continue
			}
			if pkg.fieldLabelVars[name.Name] {
				markFieldLabelMapLit(lit, out)
			} else if pairSpec, ok := pkg.fieldPairVars[name.Name]; ok {
				markFieldLabelPairSliceLit(lit, pairSpec, out)
			}
		}
	}
}

// TestErrorTextRule_D6 verifies the static D6 checker directly on synthetic
// Go declarations: literals, mixed Cyrillic+English strings, local variables
// with position-aware shadowing, package variables assigned in init(), nested
// fmt.Sprint/Sprintf/Fprintf, strings.Join elements and separator,
// strings.Builder, Error() methods, hints, cloud status formats (including
// inside nested maps), and clean i18n.
func TestErrorTextRule_D6(t *testing.T) {
	run := func(t *testing.T, dir, src string) []string {
		t.Helper()
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, "fixture.go", src, 0)
		if err != nil {
			t.Fatalf("parse fixture: %v", err)
		}
		imports := errorTextImports(f)
		pkg := collectPkgExprs([]*ast.File{f})
		var got []string
		for _, decl := range f.Decls {
			owner := declOwner(decl)
			checkErrorText(imports, pkg, decl, dir, dir+"/fixture.go", owner, func(kind, msg string, _ token.Pos) {
				got = append(got, strings.Join([]string{owner, kind, msg}, "\t"))
			})
		}
		return got
	}

	const header = `package p
import (
	"errors"
	"fmt"
	"strings"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)
`
	cases := []struct {
		name    string
		dir     string
		body    string
		wantHit bool
	}{
		{"literal-errors-new", "internal/tools", `func f() error { return errors.New("request failed") }`, true},
		{"literal-fmt-errorf-no-wrap", "internal/tools", `func f() error { return fmt.Errorf("request failed: %d", 500) }`, true},
		{"literal-fmt-errorf-wrap", "internal/tools", `func f(e error) error { return fmt.Errorf("request failed: %w", e) }`, true},
		{"bare-ru-error", "internal/tools", `func f() error { return errors.New("Ошибка") }`, true},
		{"mcp-bare-ru-error", "internal/mcp", `func f() error { return errors.New("Ошибка") }`, true},
		{"bare-ru-http-wrap", "internal/tools", `func f(e error) error { return fmt.Errorf("Нет ответа HTTP: %w", e) }`, true},
		{"bare-api-wrap", "internal/tools", `func f(e error) error { return fmt.Errorf("API: %w", e) }`, true},
		{"bare-verbs-wrap", "internal/tools", `func f(e error) error { return fmt.Errorf("%w", e) }`, true},
		{"copied-api-wrap", "internal/tools", `func f(e error) error { return fmt.Errorf(i18n.T("API: %w", "API: %w"), e) }`, true},
		{"command-angle-prose", "internal/tools", `func f(e error) error { return fmt.Errorf(i18n.T("error: %w", "Ошибка: evo <Request failed already> status: %w"), e) }`, true},
		{"command-short-angle-prose", "internal/tools", `func f(e error) error { return fmt.Errorf(i18n.T("error: %w", "Ошибка: evo <Request failed> status: %w"), e) }`, true},
		{"command-single-error-word", "internal/tools", `func f(e error) error { return fmt.Errorf(i18n.T("error: %w", "Ошибка: docker login failed: %w"), e) }`, true},
		{"command-final-placeholder", "internal/tools", `func f() error { return errors.New(i18n.T("run evo pg status <cluster-id>", "Запустите evo pg status <cluster-id>")) }`, false},
		{"command-localized-error", "internal/tools", `func f(e error) error { return fmt.Errorf(i18n.T("error: %w", "Ошибка: команда docker login завершилась сбоем: %w"), e) }`, false},
		{"mixed-cyrillic-english-wrap", "internal/tools", `func f(e error) error { return fmt.Errorf("Ошибка: Request failed: %w", e) }`, true},
		{"mixed-cyrillic-english-in-i18n", "internal/tools", `func f(e error) error { return fmt.Errorf(i18n.T("Error: %w", "Ошибка: Request failed: %w"), e) }`, true},
		{"mixed-git-prose-wrap", "internal/tools", `func f(e error) error { return fmt.Errorf("Ошибка: git is not installed: %w", e) }`, true},
		{"mixed-docker-prose-wrap", "internal/tools", `func f(e error) error { return fmt.Errorf("Ошибка: docker daemon is unavailable: %w", e) }`, true},
		{"mixed-git-prose-in-i18n", "internal/tools", `func f(e error) error { return fmt.Errorf(i18n.T("git missing: %w", "Ошибка: git is not installed: %w"), e) }`, true},
		{"mixed-docker-prose-in-i18n", "internal/tools", `func f(e error) error { return fmt.Errorf(i18n.T("docker unavailable: %w", "Ошибка: docker daemon is unavailable: %w"), e) }`, true},
		{"copied-en-in-i18n", "internal/tools", `func f() error { return errors.New(i18n.T("request failed", "request failed")) }`, true},
		{"local-var-error", "internal/tools", `func f() error { msg := "request failed"; return errors.New(msg) }`, true},
		{"local-var-write-after-error", "internal/tools", `func f() error {
			msg := i18n.T("ready", "готово")
			err := errors.New(msg)
			msg = "Request failed"
			return err
		}`, false},
		{"local-var-overwritten-before-error", "internal/tools", `func f() error {
			msg := "Request failed"
			msg = i18n.T("ready", "готово")
			return errors.New(msg)
		}`, false},
		{"local-var-dependent-reassignment", "internal/tools", `func f() error {
			msg := "Request failed"
			msg = strings.TrimSpace(msg)
			return errors.New(msg)
		}`, true},
		{"local-var-loop-carried-error", "internal/tools", `func f(items []int) {
			msg := i18n.T("ready", "готово")
			for range items {
				_ = errors.New(msg)
				msg = "Request failed"
			}
		}`, true},
		{"local-var-overwritten-each-iteration", "internal/tools", `func f(items []int) {
			var msg string
			for range items {
				msg = i18n.T("ready", "готово")
				_ = errors.New(msg)
				msg = "Request failed"
			}
		}`, false},
		{"local-var-exclusive-if-arms", "internal/tools", `func f(ok bool) error {
			msg := i18n.T("ready", "готово")
			if ok {
				msg = "Request failed"
			} else {
				return errors.New(msg)
			}
			return nil
		}`, false},
		{"local-var-exclusive-cases", "internal/tools", `func f(code int) error {
			msg := i18n.T("ready", "готово")
			switch code {
			case 1: msg = "Request failed"
			case 2: return errors.New(msg)
			}
			return nil
		}`, false},
		{"local-var-switch-join", "internal/tools", `func f(code int) error {
			msg := i18n.T("ready", "готово")
			switch code { case 1: msg = "Request failed" }
			return errors.New(msg)
		}`, true},
		{"local-var-case-fallthrough", "internal/tools", `func f(code int) error {
			msg := i18n.T("ready", "готово")
			switch code {
			case 1: msg = "Request failed"; fallthrough
			case 2: return errors.New(msg)
			}
			return nil
		}`, true},
		{"local-var-loop-condition", "internal/tools", `func f() {
			msg := i18n.T("ready", "готово")
			for errors.New(msg) != nil { msg = "Request failed" }
		}`, true},
		{"local-var-loop-post", "internal/tools", `func f() {
			msg := i18n.T("ready", "готово")
			for ; errors.New(msg) != nil; msg = "Request failed" {}
		}`, true},
		{"local-var-captured-by-closure", "internal/tools", `func f() error {
			msg := i18n.T("ready", "готово")
			makeErr := func() error { return errors.New(msg) }
			msg = "Request failed"
			return makeErr()
		}`, true},
		{"local-var-later-shadow-does-not-hide-outer", "internal/tools", `func f() error {
			msg := "Request failed"
			{
				err := errors.New(msg)
				msg := "готово"
				_ = msg
				return err
			}
		}`, true},
		{"local-var-fmt-errorf-passthrough", "internal/tools", `func f() error { msg := "request failed"; return fmt.Errorf("%s", msg) }`, true},
		{"local-var-reassigned-hint", "internal/tools", `func f(ok bool) error {
			hint := i18n.T("retry", "повторите")
			if ok {
				hint = "check your network"
			}
			return clierrors.New(clierrors.CodeAPIError, i18n.T("failed", "сбой"), hint)
		}`, true},
		{"local-var-append-hint", "internal/tools", `func f() error {
			hint := i18n.T("retry", "повторите")
			hint += "; check settings"
			return clierrors.New(clierrors.CodeAPIError, i18n.T("failed", "сбой"), hint)
		}`, true},
		{"local-var-error-method", "internal/tools", `type e struct{}
		func (e) Error() string { msg := "request failed"; return msg }`, true},
		{"named-return-error-method", "internal/tools", `type e struct{}
		func (e) Error() (msg string) { msg = "request failed"; return }`, true},
		{"nested-sprint-error", "internal/tools", `func f() error { return errors.New(fmt.Sprint("request failed")) }`, true},
		{"nested-sprint-in-errorf", "internal/tools", `func f() error { return fmt.Errorf("%s", fmt.Sprint("request failed")) }`, true},
		{"nested-sprint-in-ru-errorf", "internal/tools", `func f() error { return fmt.Errorf(i18n.T("failed: %s", "сбой: %s"), fmt.Sprint("request failed")) }`, true},
		{"nested-sprint-hint", "internal/tools", `func f() error { return clierrors.New(clierrors.CodeAPIError, i18n.T("failed", "сбой"), fmt.Sprint("try again")) }`, true},
		{"nested-sprint-error-method", "internal/tools", `type e struct{}
		func (e) Error() string { return fmt.Sprint("request failed") }`, true},
		{"strings-builder-error-method", "internal/tools", `type e struct{}
		func (e) Error() string { var b strings.Builder; b.WriteString("request failed"); return b.String() }`, true},
		{"strings-builder-fprintf-arg", "internal/tools", `type e struct{}
		func (e) Error() string { var b strings.Builder; fmt.Fprintf(&b, "%s", "Request failed"); return b.String() }`, true},
		{"strings-join-error", "internal/tools", `func f() error { return errors.New(strings.Join([]string{"request failed", "retry"}, ": ")) }`, true},
		{"strings-join-separator-error", "internal/tools", `func f(a, b string) error { return errors.New(strings.Join([]string{a, b}, " failed to reach ")) }`, true},
		{"network-hint-fallback", "internal/tools", `func f(e error) string { return clierrors.NetworkHint(e, "check your network") }`, true},
		{"local-var-with-sprint", "internal/tools", `func f() error { msg := fmt.Sprint("request failed"); return errors.New(msg) }`, true},
		{"local-var-with-sprintf", "internal/tools", `func f(n int) error { msg := fmt.Sprintf("request failed: %d", n); return errors.New(msg) }`, true},
		{"package-var-error", "internal/tools", `var errText = "request failed"
		func f() error { return errors.New(errText) }`, true},
		{"package-var-assigned-in-init", "internal/tools", `var pkgText string
		func init() { pkgText = "Request failed" }
		func f() error { return errors.New(pkgText) }`, true},
		{"concat-ru-and-en", "internal/tools", `func f() error { return errors.New("Ошибка: " + "request failed") }`, true},
		{"cloud-status-outside-errors", "internal/vpc", `func f() error { return fmt.Errorf("foo API %d", 500) }`, true},
		{"cloud-status-via-var-outside-errors", "internal/vpc", `func f() error { msg := "foo API %d"; return fmt.Errorf(msg, 500) }`, true},
		{"cloud-status-concat-outside-errors", "internal/vpc", `func f() error { svc := "foo"; return fmt.Errorf(svc+" API %d", 500) }`, true},
		{"cloud-status-in-nested-map-sprintf", "internal/tools", `func f(code int) any { return map[string]map[string]string{"vm": {"error": fmt.Sprintf("foo API %d", code)}} }`, true},
		{"cloud-status-inside-errors-i18n", "internal/errors", `func f(svc, body string, code int) error { return fmt.Errorf(i18n.T("%s API %d: %s", "Cloud.ru отклонил запрос (%s API %d). Ответ облака: «%s»"), svc, code, body) }`, false},
		{"cloud-status-inside-errors-plain", "internal/errors", `func f(svc, body string, code int) error { return fmt.Errorf("%s API %d: %s", svc, code, body) }`, false},
		{"http-status-with-ru", "internal/vpc", `func f() error { return fmt.Errorf(i18n.T("HTTP %d", "Ответ HTTP %d"), 500) }`, false},
		{"clean-i18n-direct", "internal/tools", `func f() error { return errors.New(i18n.T("request failed", "запрос отклонён")) }`, false},
		{"clean-i18n-product-name", "internal/tools", `func f() error { return errors.New(i18n.T("Managed Kubernetes unavailable", "Каталог Managed Kubernetes недоступен")) }`, false},
		{"clean-i18n-command", "internal/tools", `func f() error { return errors.New(i18n.T("Run evo vm list", "Запустите 'evo vm list' и повторите")) }`, false},
		{"clean-i18n-local-var-branches", "internal/tools", `func f(ok bool) error {
			hint := i18n.T("retry", "повторите")
			if ok {
				hint = i18n.Tf("retry %s", "повторите %s", "disk")
			}
			return clierrors.New(clierrors.CodeAPIError, i18n.T("failed", "сбой"), hint)
		}`, false},
		{"clean-i18n-error-method-var", "internal/tools", `type e struct{}
		func (e) Error() string { msg := i18n.T("failed", "сбой"); return msg }`, false},
		{"clean-composed-ru-branch", "internal/tools", `func f() error { return errors.New(i18n.T("ready", fmt.Sprint("готово"))) }`, false},
		{"clean-formatted-ru-branch", "internal/tools", `func f() error { return errors.New(i18n.T("ready", fmt.Sprintf("%s", "готово"))) }`, false},
		{"raw-ru-interpolation", "internal/tools", `func f() error { return errors.New(i18n.Tf("status: %s", "статус: %s", "готово")) }`, true},
		{"clean-i18n-sprint", "internal/tools", `func f() error { return errors.New(fmt.Sprint(i18n.T("failed", "сбой"))) }`, false},
		{"mcp-package-english-allowed", "internal/mcp", `func f() error { return errors.New("request failed") }`, false},
		{"mcp-package-cloud-status-forbidden", "internal/mcp", `func f() error { return fmt.Errorf("foo API %d", 500) }`, true},
		{"bare-ru-hint", "internal/tools", `func f() error { return clierrors.New(clierrors.CodeUsage, i18n.T("failed", "сбой"), "Проверьте аргументы") }`, true},
		{"bare-ru-error-method", "internal/tools", `type e struct{}
		func (e) Error() string { return "Ошибка запроса" }`, true},
		{"positional-clierror-message", "internal/tools", `func f() error { return &clierrors.CLIError{clierrors.CodeUsage, "request failed", "", nil, nil} }`, true},
		{"positional-clierror-hint", "internal/tools", `func f() error { return &clierrors.CLIError{clierrors.CodeUsage, i18n.T("failed", "сбой"), "try again", nil, nil} }`, true},
		{"usage-err-copied-en", "internal/tools", `func usageErr(en, ru string, args ...any) error { return nil }
		func f() error { return usageErr("request failed", "request failed") }`, true},
		{"usage-err-clean-i18n", "internal/tools", `func usageErr(en, ru string, args ...any) error { return nil }
		func f() error { return usageErr("request failed", "запрос отклонён") }`, false},
		{"rule-err-message-and-hint", "internal/tools", `func ruleErr(k string, p map[string]any, msg string, hint ...string) error { return nil }
		func f() error { msg := "request failed"; return ruleErr("name", nil, msg) }`, true},
		{"rule-err-hint-via-sprint", "internal/tools", `func ruleErr(k string, p map[string]any, msg string, hint ...string) error { return nil }
		func f() error { return ruleErr("name", nil, i18n.T("bad", "неверно"), fmt.Sprint("check input")) }`, true},
		{"add-hint-helper-local-var", "internal/tools", `func addHint(m map[string]any, hint string) {}
		func f(m map[string]any) { h := "check filters"; addHint(m, h) }`, true},
		{"cleanup-hint-map-key", "internal/tools", `func f() map[string]any { return map[string]any{"cleanup_hint": "delete manually"} }`, true},
		{"printer-errorf-method", "internal/cli", `type printer struct{}
		func (printer) Errorf(string, ...any) {}
		func f(p printer) { p.Errorf("request failed: %d", 1) }`, true},
		{"printer-json-error-english-allowed", "internal/cli", `type printer struct{}
		func (printer) IsJSON() bool { return true }
		func (printer) JSONError(int, string, string, string, map[string]any) error { return nil }
		func f(p printer) error {
			if p.IsJSON() {
				return p.JSONError(1, "USAGE", "Request failed", "try again", nil)
			}
			return nil
		}`, false},
		{"printer-json-branch-map-localized-allowed", "internal/cli", `type printer struct{}
		func (printer) IsJSON() bool { return true }
		func (printer) JSON(any) error { return nil }
		func f(p printer) error {
			if p.IsJSON() {
				return p.JSON(map[string]any{"error": i18n.T("Request failed", "Запрос отклонён"), "hint": i18n.T("try again", "повторите")})
			}
			return nil
		}`, false},
		{"printer-json-branch-raw-english-map-rejected", "internal/cli", `type printer struct{}
		func (printer) IsJSON() bool { return true }
		func (printer) JSON(any) error { return nil }
		func f(p printer) error {
			if p.IsJSON() {
				return p.JSON(map[string]any{"error": "Request failed", "hint": "try again"})
			}
			return nil
		}`, true},
		{"input-isjson-does-not-disable-human-check", "internal/cli", `type inputDoc struct{}
		func (inputDoc) IsJSON() bool { return true }
		func f(input inputDoc) map[string]any {
			if input.IsJSON() {
				return map[string]any{"error": "Request failed"}
			}
			return nil
		}`, true},
		{"printer-json-error-bare-cyrillic-rejected", "internal/cli", `type printer struct{}
		func (printer) JSONError(int, string, string, string, map[string]any) error { return nil }
		func f(p printer) error { return p.JSONError(1, "USAGE", "Ошибка запроса", "", nil) }`, true},
		{"printer-human-branch-after-json-branch-rejected", "internal/cli", `type printer struct{}
		func (printer) IsJSON() bool { return false }
		func (printer) JSONError(int, string, string, string, map[string]any) error { return nil }
		func (printer) Errorf(string, ...any) {}
		func f(p printer) {
			if p.IsJSON() {
				_ = p.JSONError(1, "USAGE", "Request failed", "", nil)
				return
			}
			p.Errorf("Request failed")
		}`, true},
		{"helper-func-into-error", "internal/tools", `func badText() string { return "request failed" }
		func f() error { return errors.New(badText()) }`, true},
		{"helper-func-with-arg-untranslated", "internal/cli", `type printer struct{}
		func (printer) Errorf(string, ...any) {}
		func vmPasswordLine(password string) string { return fmt.Sprintf("Request failed: %s", password) }
		func f(p printer, pw string) { p.Errorf("%s", vmPasswordLine(pw)) }`, true},
		{"helper-func-with-arg-clean-i18n", "internal/cli", `type printer struct{}
		func (printer) Errorf(string, ...any) {}
		func vmPasswordLine(password string) string { return i18n.Tf("VM password: %s", "Пароль ВМ: %s", password) }
		func f(p printer, pw string) { p.Errorf("%s", vmPasswordLine(pw)) }`, false},
		{"helper-func-with-arg-forwarding-untranslated-literal", "internal/cli", `type printer struct{}
		func (printer) Errorf(string, ...any) {}
		func wrapLine(s string) string { return s }
		func f(p printer) { p.Errorf("%s", wrapLine("Request failed")) }`, true},
		{"helper-func-recursive-cycle-safe", "internal/tools", `func rec(n int) string {
			if n <= 0 { return "Request failed" }
			return rec(n - 1)
		}
		func f() error { return errors.New(rec(3)) }`, true},
		{"helper-func-into-hint-clean", "internal/tools", `func okHint() string { return i18n.T("retry", "повторите") }
		func f() error { return clierrors.New(clierrors.CodeAPIError, i18n.T("failed", "сбой"), okHint()) }`, false},
		{"closure-call-into-error-method", "internal/tools", `type e struct{}
		func (e) Error() string { makeMsg := func() string { return "request failed" }; return makeMsg() }`, true},
		{"iife-into-hint", "internal/tools", `func f() error {
			return clierrors.New(clierrors.CodeAPIError, i18n.T("failed", "сбой"), func() string { return "check network" }())
		}`, true},
		{"nested-sprintf-error-method", "internal/tools", `type e struct{}
		func (e) Error() string { return fmt.Sprintf("request failed: %d", 500) }`, true},
		{"clean-nested-sprintf-error-method", "internal/tools", `type e struct{}
		func (e) Error() string { return i18n.Tf("request failed: %d", "запрос отклонён: %d", 500) }`, false},
		{"cloud-status-via-add-assign", "internal/vpc", `func f() error { msg := "VPC API "; msg += "%d"; return fmt.Errorf(msg, 500) }`, true},
		{"cloud-status-via-sprint", "internal/vpc", `func f() error { return fmt.Errorf(fmt.Sprint("VPC API ", "%d"), 500) }`, true},
		{"cloud-status-via-sprintf", "internal/vpc", `func f() error { return fmt.Errorf(fmt.Sprintf("%s %s", "VPC API", "%d"), 500) }`, true},
		{"cloud-status-via-sprintf-escaped-percent", "internal/vpc", `func f() error { return fmt.Errorf(fmt.Sprintf("VPC API %%d"), 500) }`, true},
		{"cloud-status-via-sprintf-escaped-percent-local-var", "internal/vpc", `func f() error { msg := fmt.Sprintf("VPC API %%d"); return fmt.Errorf(msg, 500) }`, true},
		{"cloud-status-via-sprintf-escaped-percent-runtime-arg", "internal/vpc", `func f(s string) error { return fmt.Errorf(fmt.Sprintf("VPC API %%d: %s", s), 500) }`, true},
		{"cloud-status-via-join", "internal/vpc", `func f() error { return fmt.Errorf(strings.Join([]string{"VPC API", "%d"}, " "), 500) }`, true},
		{"cloud-status-via-join-local-slice", "internal/vpc", `func f() error { parts := []string{"VPC API", "%d"}; return fmt.Errorf(strings.Join(parts, " "), 500) }`, true},
		{"cloud-status-via-join-appended-slice", "internal/vpc", `func f() error { parts := []string{"VPC API"}; parts = append(parts, "%d"); return fmt.Errorf(strings.Join(parts, " "), 500) }`, true},
		{"cloud-status-via-builder", "internal/vpc", `func f() error { var b strings.Builder; b.WriteString("VPC API "); b.WriteString("%d"); return fmt.Errorf(b.String(), 500) }`, true},
		{"cloud-status-via-fprintf-escaped-percent-builder", "internal/vpc", `func f() error { var b strings.Builder; fmt.Fprintf(&b, "Billing API %%d"); return fmt.Errorf(b.String(), 500) }`, true},
		{"builder-split-phrase-in-i18n-format-arg", "internal/tools", `func f() error { var b strings.Builder; b.WriteString("Request "); b.WriteString("failed"); return fmt.Errorf(i18n.T("err: %s", "ошибка: %s"), b.String()) }`, true},
		{"builder-split-phrase-with-runtime-in-i18n-format-arg", "internal/tools", `func f(s string) error { var b strings.Builder; b.WriteString(s); b.WriteString("Request "); b.WriteString("failed"); return fmt.Errorf(i18n.T("err: %s", "ошибка: %s"), b.String()) }`, true},
		{"builder-single-mask-token-in-i18n-format-arg", "internal/provision", `const hiddenValue = "hidden"
		func hide(s string) string { var b strings.Builder; b.WriteString(s); b.WriteString("\"" + hiddenValue + "\""); return b.String() }
		func f(raw string) error { return fmt.Errorf("%s", i18n.Tf("body: %s", "ответ: %s", hide(raw))) }`, false},
		{"builder-if-else-mutually-exclusive-tokens", "internal/tools", `func f(cond bool) error {
			var b strings.Builder
			if cond {
				b.WriteString("port")
			} else {
				b.WriteString("name")
			}
			return fmt.Errorf(i18n.T("bad field: %s", "неверное поле: %s"), b.String())
		}`, false},
		{"builder-switch-mutually-exclusive-tokens", "internal/tools", `func f(k int) error {
			var b strings.Builder
			switch k {
			case 1:
				b.WriteString("port")
			case 2:
				b.WriteString("name")
			default:
				b.WriteString("zone")
			}
			return fmt.Errorf(i18n.T("bad field: %s", "неверное поле: %s"), b.String())
		}`, false},
		{"builder-write-after-read-and-reset", "internal/tools", `func f() (error, error) {
			var b strings.Builder
			b.WriteString("port")
			err1 := fmt.Errorf(i18n.T("bad field: %s", "неверное поле: %s"), b.String())
			b.Reset()
			b.WriteString("name")
			err2 := fmt.Errorf(i18n.T("bad field: %s", "неверное поле: %s"), b.String())
			return err1, err2
		}`, false},
		{"builder-reset-clears-earlier-prose", "internal/tools", `func f() error {
			var b strings.Builder
			b.WriteString("Request ")
			b.Reset()
			b.WriteString("port")
			return fmt.Errorf(i18n.T("bad field: %s", "неверное поле: %s"), b.String())
		}`, false},
		{"builder-defer-reset-does-not-hide-error", "internal/tools", `func f() error {
			var b strings.Builder
			b.WriteString("Request failed")
			defer b.Reset()
			return errors.New(b.String())
		}`, true},
		{"builder-zero-iter-loop-reset-does-not-hide-error", "internal/tools", `func f(items []int) error {
			var b strings.Builder
			b.WriteString("Request failed")
			for range items {
				b.Reset()
			}
			return errors.New(b.String())
		}`, true},
		{"builder-uncalled-callback-reset-does-not-hide-error", "internal/tools", `func f() error {
			var b strings.Builder
			b.WriteString("Request failed")
			cb := func() { b.Reset() }
			_ = cb
			return errors.New(b.String())
		}`, true},
		{"builder-nested-if-else-branch-reachable", "internal/tools", `func f(hasField, known bool) error {
			var b strings.Builder
			if hasField {
				if known {
					b.WriteString("port")
				} else {
					b.WriteString("Request failed")
				}
			}
			return fmt.Errorf(i18n.T("bad field: %s", "неверное поле: %s"), b.String())
		}`, true},
		{"builder-conditional-reset-inside-loop-rejected", "internal/tools", `func f(xs []bool) error {
			var b strings.Builder
			for _, x := range xs {
				b.WriteString("Request failed")
				if x {
					b.Reset()
				}
			}
			return errors.New(b.String())
		}`, true},
		{"builder-pre-loop-write-conditional-reset-inside-loop-rejected", "internal/tools", `func f(xs []bool) error {
			var b strings.Builder
			b.WriteString("Request failed")
			for _, x := range xs {
				if x {
					b.Reset()
				}
			}
			return errors.New(b.String())
		}`, true},
		{"builder-read-on-next-iteration-else-branch-rejected", "internal/tools", `func f(xs []bool) error {
			var b strings.Builder
			for _, x := range xs {
				if x {
					b.WriteString("Request failed")
				} else {
					return errors.New(b.String())
				}
			}
			return nil
		}`, true},
		{"builder-reset-in-for-post-runs-after-body-rejected", "internal/tools", `func f(ok bool) error {
			var b strings.Builder
			b.WriteString("Request failed")
			for ; ok; b.Reset() {
				return errors.New(b.String())
			}
			return nil
		}`, true},
		{"builder-alias-pointer-reassignment-not-reset-rejected", "internal/tools", `func f() error {
			b := new(strings.Builder)
			b.WriteString("Request failed")
			alias := b
			b = alias
			return errors.New(b.String())
		}`, true},
		{"builder-goto-skips-reset-rejected", "internal/tools", `func f(ok bool) error {
			var b strings.Builder
			b.WriteString("Request failed")
			if ok {
				goto done
			}
			b.Reset()
		done:
			return errors.New(b.String())
		}`, true},
		{"builder-switch-else-break-skips-reset-rejected", "internal/tools", `func f(k int, ok bool) error {
			var b strings.Builder
			switch k {
			case 1:
				b.WriteString("Request failed")
				if ok {
				} else {
					break
				}
				b.Reset()
			}
			return errors.New(b.String())
		}`, true},
		{"invalid-evo-flag-in-i18n-ru-rejected", "internal/tools", `func f() error { return errors.New(i18n.T("Request failed", "evo --h")) }`, true},
		{"evo-command-plus-prose-format-arg-rejected", "internal/tools", `func f() error { return fmt.Errorf(i18n.T("Reason: %s", "Причина: %s"), "evo status failed") }`, true},
		{"bare-evo-command-non-helper-format-arg-rejected", "internal/tools", `func f() error { return fmt.Errorf(i18n.T("Reason: %s", "Причина: %s"), "evo status") }`, true},
		{"tableview-reassigned-pair-slice-after-loop-rejected", "internal/cli", `type tableView struct{ Fields map[string]string }
		type auditRow struct{ Hint, Label string }
		func f(v *tableView) []auditRow {
			rows := []auditRow{{Hint: "id", Label: "ID"}, {Hint: "error", Label: "Ошибка"}}
			for _, r := range rows {
				v.Fields[r.Hint] = r.Label
			}
			rows = []auditRow{{Hint: "expired", Label: "Сессия истекла"}, {Hint: "error", Label: "Ошибка"}}
			return rows
		}`, true},
		{"tableview-reassigned-map-after-bind-rejected", "internal/cli", `type tableView struct{ Fields map[string]string }
		func f(v *tableView) map[string]string {
			m := map[string]string{"id": "ID", "error": "Ошибка"}
			v.Fields = m
			m = map[string]string{"expired": "Сессия истекла", "error": "Ошибка"}
			return m
		}`, true},
		{"local-shadowed-tableview-type-rejected", "internal/cli", `type tableView struct{ Fields map[string]string }
		func f() any {
			type tableView struct{ Fields map[string]string }
			v := tableView{Fields: map[string]string{"id": "ID", "error": "Ошибка"}}
			return v
		}`, true},
		{"local-shadowed-tableview-var-assign-rejected", "internal/cli", `type tableView struct{ Fields map[string]string }
		func f() any {
			type tableView struct{ Fields map[string]string }
			var v tableView
			v.Fields = map[string]string{"id": "ID", "error": "Ошибка"}
			return v
		}`, true},
		{"non-cli-package-tableview-rejected", "internal/tools", `type tableView struct{ Fields map[string]string }
		func f() tableView {
			return tableView{Fields: map[string]string{"id": "ID", "error": "Ошибка"}}
		}`, true},
		{"field-label-map-ru-allowed", "internal/cli", `type tableView struct{ Fields map[string]string }
		var opFieldsRU = map[string]string{"id": "ID операции", "error": "Ошибка", "hint": "Подсказка"}
		func use(v tableView) { v.Fields = opFieldsRU }`, false},
		{"field-label-pair-slice-tableview-ru-allowed", "internal/cli", `type tableView struct{ Fields map[string]string }
		type col struct{ Key, Hint string }
		var colsRU = []col{{Key: "id", Hint: "ID операции"}, {Key: "error", Hint: "Ошибка"}}
		func fill(v *tableView) {
			v.Fields = map[string]string{}
			for _, c := range colsRU {
				v.Fields[c.Key] = c.Hint
			}
		}`, false},
		{"table-view-inline-fields-ru-allowed", "internal/cli", `type tableView struct{ Fields map[string]string }
		func view() tableView { return tableView{Fields: map[string]string{"id": "ID операции", "error": "Ошибка"}} }`, false},
		{"non-tableview-named-fields-ru-map-rejected", "internal/cli", `var auditReplyFieldsRU = map[string]string{"id": "ID", "error": "Сервис Redis недоступен"}
		func f() any { return auditReplyFieldsRU }`, true},
		{"non-tableview-struct-fields-rejected", "internal/cli", `type otherReply struct{ Fields map[string]string }
		func f(r otherReply) any {
			r.Fields = map[string]string{"id": "ID", "error": "Сбой «Failed to fetch»"}
			return r
		}`, true},
		{"tableview-map-with-product-word-rejected", "internal/cli", `type tableView struct{ Fields map[string]string }
		var badOpFieldsRU = map[string]string{"id": "ID", "error": "Сервис Redis недоступен"}
		func use(v tableView) { v.Fields = badOpFieldsRU }`, true},
		{"unbound-pair-slice-rejected", "internal/cli", `type col struct{ Key, Hint string }
		var colsRU = []col{{Key: "id", Hint: "ID операции"}, {Key: "error", Hint: "Ошибка"}}`, true},
		{"answer-map-status-and-mixed-error-rejected", "internal/cli", `func f() map[string]string { return map[string]string{"status": "Отказ", "error": "Запрос failed"} }`, true},
		{"answer-any-map-status-and-mixed-error-rejected", "internal/tools", `func f() map[string]any { return map[string]any{"status": "Отказ", "error": "Запрос failed"} }`, true},
		{"slice-of-clierrors-with-english-words-rejected", "internal/cli", `func f() []*clierrors.CLIError {
			return []*clierrors.CLIError{
				{Code: "expired", Message: "Сессия expired"},
				{Code: "failed", Message: "Запрос failed"},
			}
		}`, true},
		{"slice-of-any-maps-with-english-words-rejected", "internal/tools", `func f() []map[string]any {
			return []map[string]any{
				{"status": "expired", "error": "Сессия expired"},
				{"status": "failed", "error": "Запрос failed"},
			}
		}`, true},
		{"single-entry-error-map-bare-ru-rejected", "internal/cli", `func f() map[string]string { return map[string]string{"error": "Ошибка"} }`, true},
		{"error-payload-map-with-reason-rejected", "internal/cli", `func f() map[string]string { return map[string]string{"reason": "USAGE", "error": "Ошибка"} }`, true},
		{"field-label-map-english-error-rejected", "internal/cli", `var badFieldsRU = map[string]string{"id": "ID операции", "error": "Request failed"}`, true},
		{"field-label-map-single-english-word-rejected", "internal/cli", `var badFieldsRU = map[string]string{"id": "ID операции", "error": "Запрос failed"}`, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hits := run(t, tc.dir, header+tc.body)
			if gotHit := len(hits) > 0; gotHit != tc.wantHit {
				t.Errorf("D6 check on %s: got hits=%v (hit=%v), want hit=%v", tc.name, hits, gotHit, tc.wantHit)
			}
			if tc.wantHit && strings.HasPrefix(tc.name, "cloud-status-") {
				hasCloudStatus := false
				for _, h := range hits {
					if strings.Contains(h, "\tcloud status\t") {
						hasCloudStatus = true
						break
					}
				}
				if !hasCloudStatus {
					t.Errorf("D6 check on %s: expected cloud status diagnostic, got hits=%v", tc.name, hits)
				}
			}
		})
	}
}

func TestErrorTextRule_EnglishWrapsCount(t *testing.T) {
	count := func(t *testing.T, src string) int {
		t.Helper()
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, "fixture.go", src, 0)
		if err != nil {
			t.Fatalf("parse fixture: %v", err)
		}
		imports := errorTextImports(f)
		n := 0
		for _, decl := range f.Decls {
			n += countEnglishWraps(imports, decl)
		}
		return n
	}

	const header = `package mcp
import (
	"fmt"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)
`
	if got := count(t, header+`func f(err error) error { return fmt.Errorf("write response: %w", err) }`); got != 1 {
		t.Errorf("D6: expected 1 English wrap, got %d", got)
	}
	if got := count(t, header+`func f(err error) error { return fmt.Errorf(i18n.T("write response: %w", "запись ответа: %w"), err) }`); got != 0 {
		t.Errorf("D6: expected 0 English wraps after localization, got %d", got)
	}
}

func TestErrorTextRule_CrossFileImportAlias(t *testing.T) {
	fset := token.NewFileSet()
	fa, err := parser.ParseFile(fset, "internal/tools/a.go", `package p
import label "fmt"
`+strings.Repeat("\n", 17)+`var initial = label.Sprint("Request failed")`, 0)
	if err != nil {
		t.Fatal(err)
	}
	fb, err := parser.ParseFile(fset, "internal/tools/b.go", `package p
import "errors"
func f() error { return errors.New(initial) }
`, 0)
	if err != nil {
		t.Fatal(err)
	}
	pkg := collectPkgExprs([]*ast.File{fa, fb})
	imports := errorTextImports(fb)
	var hits []string
	for _, decl := range fb.Decls {
		owner := declOwner(decl)
		checkErrorText(imports, pkg, decl, "internal/tools", "internal/tools/b.go", owner, func(kind, msg string, pos token.Pos) {
			hits = append(hits, errorTextLocation(".", fset, pos)+"\t"+kind+"\t"+msg)
		})
	}
	const want = "internal/tools/a.go:20\tmessage\tRequest failed"
	if len(hits) != 1 || hits[0] != want {
		t.Errorf("D6: got %q, want one diagnostic %q", hits, want)
	}
}

func TestErrorTextRule_EnglishWrapsGating(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "server.go", `package mcp
import "fmt"
func f(err error) error { return fmt.Errorf("write response: %w", err) }
`, 0)
	if err != nil {
		t.Fatal(err)
	}
	imports := errorTextImports(f)
	pkg := collectPkgExprs([]*ast.File{f})

	saved, had := englishWraps["internal/mcp"]
	delete(englishWraps, "internal/mcp")
	t.Cleanup(func() {
		if had {
			englishWraps["internal/mcp"] = saved
		}
	})

	var hits []string
	for _, decl := range f.Decls {
		owner := declOwner(decl)
		checkErrorText(imports, pkg, decl, "internal/mcp", "internal/mcp/server.go", owner, func(kind, msg string, _ token.Pos) {
			hits = append(hits, kind+"\t"+msg)
		})
	}
	if len(hits) == 0 {
		t.Fatal("D6: expected %w wrap in internal/mcp to fail once removed from englishWraps, got 0 hits")
	}
}
