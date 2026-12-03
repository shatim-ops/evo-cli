// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package testrules

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

const (
	cliErrorsImport = "github.com/shatim-ops/evo-cli/internal/errors"
	i18nImport      = "github.com/shatim-ops/evo-cli/internal/i18n"
)

var (
	errorTextTerm = regexp.MustCompile(`--?[A-Za-z][A-Za-z0-9_-]*|\b(API|HTTP|HTTPS|ID|UUID|DNS|VM|CPU|SSH|TCP|TLS|JSON|YAML|EOF|IP|IPv4|IPv6|VPC|URL|URI|CIDR|IAM|S3|RAM|GB|MB|KB|SSL|CA|MCP|CLI|SQL|CRUD)\b`)
	proseWord     = regexp.MustCompile(`[A-Za-z]{2,}`)
)

func cloudStatusFormat(s string) bool {
	return strings.Contains(s, " API %d") || strings.HasPrefix(s, "API %d")
}

// D6 (docs/exit-codes.md): evo's own text in errors, hints and
// Error() methods speaks the CLI's language, with or without %w, including
// text passed through local variables or nested fmt.Sprint/fmt.Sprintf calls.
// Service status envelopes ("<svc> API %d") belong only in internal/errors.
func TestErrorWrapsSpeakCLILanguage(t *testing.T) {
	root := filepath.Join("..", "..")
	counts := make(map[string]int)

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
					checkErrorText(imports, pkgScope, decl, relDir, func(kind, msg string, pos token.Pos) {
						key := strings.Join([]string{rel, owner, kind, msg}, "\t")
						counts[key]++
						if counts[key] > inheritedErrorText[key] {
							t.Errorf("%s:%d: D6: localize error text or move cloud status format into internal/errors: %q",
								rel, fset.Position(pos).Line, key)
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

type pkgExprs struct {
	exprs map[string][]ast.Expr
}

func collectPkgExprs(files []*ast.File) *pkgExprs {
	p := &pkgExprs{
		exprs: map[string][]ast.Expr{},
	}
	for _, f := range files {
		for _, decl := range f.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || (gd.Tok != token.CONST && gd.Tok != token.VAR) {
				continue
			}
			for _, spec := range gd.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok || len(vs.Values) != len(vs.Names) {
					continue
				}
				for i, n := range vs.Names {
					p.exprs[n.Name] = append(p.exprs[n.Name], vs.Values[i])
				}
			}
		}
	}
	return p
}

type lexicalScope struct {
	parent        *lexicalScope
	decl          map[string]bool
	exprs         map[string][]ast.Expr
	builderWrites map[string][]ast.Expr
}

func newLexicalScope(parent *lexicalScope) *lexicalScope {
	return &lexicalScope{
		parent:        parent,
		decl:          map[string]bool{},
		exprs:         map[string][]ast.Expr{},
		builderWrites: map[string][]ast.Expr{},
	}
}

func (l *lexicalScope) lookup(name string) *lexicalScope {
	for cur := l; cur != nil; cur = cur.parent {
		if cur.decl[name] {
			return cur
		}
	}
	return nil
}

type scopeKey struct {
	scope *lexicalScope
	name  string
}

type exprScope struct {
	imports map[string]string
	pkg     *pkgExprs
	root    *lexicalScope
	scopeOf map[ast.Node]*lexicalScope
}

func (s *exprScope) scopeFor(n ast.Node) *lexicalScope {
	if sc := s.scopeOf[n]; sc != nil {
		return sc
	}
	return s.root
}

func (s *exprScope) callName(c *ast.CallExpr) string {
	sel, ok := c.Fun.(*ast.SelectorExpr)
	if !ok {
		return ""
	}
	id, ok := sel.X.(*ast.Ident)
	if !ok || s.scopeFor(id).lookup(id.Name) != nil {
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
		for _, name := range f.Names {
			s.scopeOf[name] = sc
			if name.Name != "_" {
				sc.decl[name.Name] = true
			}
		}
	}
}

func newExprScope(imports map[string]string, pkg *pkgExprs, decl ast.Decl) *exprScope {
	root := newLexicalScope(nil)
	s := &exprScope{
		imports: imports,
		pkg:     pkg,
		root:    root,
		scopeOf: map[ast.Node]*lexicalScope{},
	}
	var calls []*ast.CallExpr
	var walk func(node ast.Node, cur *lexicalScope)
	walk = func(node ast.Node, cur *lexicalScope) {
		if node == nil {
			return
		}
		switch n := node.(type) {
		case *ast.FuncDecl:
			sc := newLexicalScope(cur)
			s.scopeOf[n] = sc
			s.recordFieldList(sc, n.Recv)
			s.recordFieldList(sc, n.Type.Params)
			s.recordFieldList(sc, n.Type.Results)
			if n.Body != nil {
				walk(n.Body, sc)
			}
			return
		case *ast.FuncLit:
			sc := newLexicalScope(cur)
			s.scopeOf[n] = sc
			s.recordFieldList(sc, n.Type.Params)
			s.recordFieldList(sc, n.Type.Results)
			if n.Body != nil {
				walk(n.Body, sc)
			}
			return
		case *ast.BlockStmt:
			sc := newLexicalScope(cur)
			s.scopeOf[n] = sc
			for _, st := range n.List {
				walk(st, sc)
			}
			return
		case *ast.IfStmt:
			sc := newLexicalScope(cur)
			s.scopeOf[n] = sc
			walk(n.Init, sc)
			walk(n.Cond, sc)
			walk(n.Body, sc)
			walk(n.Else, sc)
			return
		case *ast.ForStmt:
			sc := newLexicalScope(cur)
			s.scopeOf[n] = sc
			walk(n.Init, sc)
			walk(n.Cond, sc)
			walk(n.Post, sc)
			walk(n.Body, sc)
			return
		case *ast.RangeStmt:
			sc := newLexicalScope(cur)
			s.scopeOf[n] = sc
			walk(n.X, cur)
			if n.Tok == token.DEFINE {
				if id, ok := n.Key.(*ast.Ident); ok && id.Name != "_" {
					sc.decl[id.Name] = true
				}
				if id, ok := n.Value.(*ast.Ident); ok && id.Name != "_" {
					sc.decl[id.Name] = true
				}
			}
			walk(n.Key, sc)
			walk(n.Value, sc)
			walk(n.Body, sc)
			return
		case *ast.SwitchStmt:
			sc := newLexicalScope(cur)
			s.scopeOf[n] = sc
			walk(n.Init, sc)
			walk(n.Tag, sc)
			walk(n.Body, sc)
			return
		case *ast.TypeSwitchStmt:
			sc := newLexicalScope(cur)
			s.scopeOf[n] = sc
			walk(n.Init, sc)
			walk(n.Assign, sc)
			walk(n.Body, sc)
			return
		case *ast.CaseClause:
			sc := newLexicalScope(cur)
			s.scopeOf[n] = sc
			for _, e := range n.List {
				walk(e, sc)
			}
			for _, st := range n.Body {
				walk(st, sc)
			}
			return
		case *ast.CommClause:
			sc := newLexicalScope(cur)
			s.scopeOf[n] = sc
			walk(n.Comm, sc)
			for _, st := range n.Body {
				walk(st, sc)
			}
			return
		}

		s.scopeOf[node] = cur
		switch n := node.(type) {
		case *ast.ValueSpec:
			for _, v := range n.Values {
				walk(v, cur)
			}
			for i, name := range n.Names {
				s.scopeOf[name] = cur
				if name.Name == "_" {
					continue
				}
				cur.decl[name.Name] = true
				if len(n.Values) == len(n.Names) {
					cur.exprs[name.Name] = append(cur.exprs[name.Name], n.Values[i])
				}
			}
			return
		case *ast.AssignStmt:
			for _, rhs := range n.Rhs {
				walk(rhs, cur)
			}
			if n.Tok == token.DEFINE {
				for _, lhs := range n.Lhs {
					if id, ok := lhs.(*ast.Ident); ok && id.Name != "_" {
						cur.decl[id.Name] = true
					}
				}
			}
			for _, lhs := range n.Lhs {
				walk(lhs, cur)
			}
			if len(n.Lhs) == len(n.Rhs) && (n.Tok == token.DEFINE || n.Tok == token.ASSIGN || n.Tok == token.ADD_ASSIGN) {
				for i, lhs := range n.Lhs {
					if id, ok := lhs.(*ast.Ident); ok && id.Name != "_" {
						owner := cur.lookup(id.Name)
						if owner == nil {
							owner = cur
						}
						owner.exprs[id.Name] = append(owner.exprs[id.Name], n.Rhs[i])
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
			walk(child, cur)
			return false
		})
	}
	walk(decl, root)

	for _, n := range calls {
		if sel, ok := n.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "WriteString" && len(n.Args) == 1 {
			if id, ok := sel.X.(*ast.Ident); ok {
				if owner := s.scopeFor(id).lookup(id.Name); owner != nil {
					owner.builderWrites[id.Name] = append(owner.builderWrites[id.Name], n.Args[0])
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
				if owner := s.scopeFor(id).lookup(id.Name); owner != nil {
					if callee == "fmt.Fprintf" {
						owner.builderWrites[id.Name] = append(owner.builderWrites[id.Name], n.Args[1])
					} else {
						owner.builderWrites[id.Name] = append(owner.builderWrites[id.Name], n.Args[1:]...)
					}
				}
			}
		}
	}
	return s
}

// constString folds string literals, constant concatenations, and single-value
// local/package constants. Used for cloud status format detection and map keys.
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
	case *ast.Ident:
		owner := s.scopeFor(e).lookup(e.Name)
		key := scopeKey{scope: owner, name: e.Name}
		if seen[key] {
			return "", false
		}
		seen[key] = true
		defer delete(seen, key)
		if owner != nil {
			if exprs := owner.exprs[e.Name]; len(exprs) == 1 {
				return s.constString(exprs[0], seen)
			}
			return "", false
		}
		if s.pkg != nil {
			if exprs := s.pkg.exprs[e.Name]; len(exprs) == 1 {
				return s.constString(exprs[0], seen)
			}
		}
	}
	return "", false
}

// formatHasText reports whether expr resolves to a format string that already
// carries localized Russian text or English prose (as opposed to a pass-through
// verb like "%s" or "%s: %w").
func (s *exprScope) formatHasText(expr ast.Expr) bool {
	has := false
	s.extractLiterals(expr, false, map[scopeKey]bool{}, func(msg string, _ token.Pos, _ bool) {
		if cyrillic.MatchString(msg) || hasEnglishProse(msg, false) {
			has = true
		}
	})
	return has
}

// extractLiterals walks expr, resolving local/package variables, string
// concatenations, i18n.T/Tf Russian branches, fmt.Sprint/Sprintf/Sprintln,
// strings.Join, and strings.Builder writes.
func (s *exprScope) extractLiterals(
	expr ast.Expr,
	inFormatArg bool,
	seen map[scopeKey]bool,
	emit func(msg string, pos token.Pos, formattedArg bool),
) {
	if expr == nil {
		return
	}
	switch e := expr.(type) {
	case *ast.BasicLit:
		if e.Kind == token.STRING {
			if v, err := strconv.Unquote(e.Value); err == nil {
				emit(v, e.Pos(), inFormatArg)
			}
		}
	case *ast.ParenExpr:
		s.extractLiterals(e.X, inFormatArg, seen, emit)
	case *ast.BinaryExpr:
		if e.Op == token.ADD {
			a, okA := s.constString(e.X, map[scopeKey]bool{})
			b, okB := s.constString(e.Y, map[scopeKey]bool{})
			if okA && okB && shouldFoldConcat(a, b) {
				emit(a+b, e.Pos(), inFormatArg)
				return
			}
			s.extractLiterals(e.X, inFormatArg, seen, emit)
			s.extractLiterals(e.Y, inFormatArg, seen, emit)
		}
	case *ast.Ident:
		owner := s.scopeFor(e).lookup(e.Name)
		key := scopeKey{scope: owner, name: e.Name}
		if seen[key] {
			return
		}
		seen[key] = true
		defer delete(seen, key)
		if owner != nil {
			for _, rhs := range owner.exprs[e.Name] {
				s.extractLiterals(rhs, inFormatArg, seen, emit)
			}
			return
		}
		if s.pkg != nil {
			for _, rhs := range s.pkg.exprs[e.Name] {
				s.extractLiterals(rhs, inFormatArg, seen, emit)
			}
		}
	case *ast.CompositeLit:
		for _, elt := range e.Elts {
			s.extractLiterals(elt, inFormatArg, seen, emit)
		}
	case *ast.CallExpr:
		callee := s.callName(e)
		switch callee {
		case i18nImport + ".T":
			if len(e.Args) >= 2 {
				s.extractLiterals(e.Args[1], false, seen, emit)
			}
		case i18nImport + ".Tf":
			if len(e.Args) >= 2 {
				s.extractLiterals(e.Args[1], false, seen, emit)
				argMode := s.formatHasText(e.Args[1])
				for _, a := range e.Args[2:] {
					s.extractLiterals(a, argMode, seen, emit)
				}
			}
		case "fmt.Sprintf":
			if len(e.Args) >= 1 {
				s.extractLiterals(e.Args[0], false, seen, emit)
				argMode := s.formatHasText(e.Args[0])
				for _, a := range e.Args[1:] {
					s.extractLiterals(a, argMode, seen, emit)
				}
			}
		case "fmt.Sprint", "fmt.Sprintln":
			for _, a := range e.Args {
				s.extractLiterals(a, false, seen, emit)
			}
		case "strings.Join":
			if len(e.Args) >= 1 {
				s.extractLiterals(e.Args[0], inFormatArg, seen, emit)
			}
		case "strings.TrimSpace", "strings.TrimPrefix", "strings.TrimSuffix", "strings.Trim",
			"strings.ToLower", "strings.ToUpper", "strings.ReplaceAll", "strings.Replace":
			if len(e.Args) >= 1 {
				s.extractLiterals(e.Args[0], inFormatArg, seen, emit)
			}
		default:
			if sel, ok := e.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "String" && len(e.Args) == 0 {
				if id, ok := sel.X.(*ast.Ident); ok {
					if owner := s.scopeFor(id).lookup(id.Name); owner != nil {
						key := scopeKey{scope: owner, name: id.Name}
						if !seen[key] && len(owner.builderWrites[id.Name]) > 0 {
							seen[key] = true
							defer delete(seen, key)
							for _, w := range owner.builderWrites[id.Name] {
								s.extractLiterals(w, false, seen, emit)
							}
						}
					}
				}
			}
		}
	}
}

// shouldFoldConcat avoids folding a Cyrillic prefix with an untranslated
// English suffix (which would otherwise mask the English half).
func shouldFoldConcat(a, b string) bool {
	cA, cB := cyrillic.MatchString(a), cyrillic.MatchString(b)
	if cA == cB {
		return true
	}
	if cA && !hasEnglishProse(b, false) {
		return true
	}
	if cB && !hasEnglishProse(a, false) {
		return true
	}
	return false
}

func hasEnglishProse(msg string, formattedArg bool) bool {
	if cyrillic.MatchString(msg) {
		return false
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

func checkErrorText(imports map[string]string, pkg *pkgExprs, decl ast.Decl, dir string, report func(string, string, token.Pos)) {
	scope := newExprScope(imports, pkg, decl)

	read := func(kind string, expr ast.Expr) {
		// The MCP server always runs in English (D6).
		if dir == "internal/mcp" {
			return
		}
		scope.extractLiterals(expr, false, map[scopeKey]bool{}, func(msg string, pos token.Pos, formattedArg bool) {
			if dir != "internal/errors" && cloudStatusFormat(msg) {
				return
			}
			if hasEnglishProse(msg, formattedArg) {
				report(kind, msg, pos)
			}
		})
	}

	readFormatCall := func(kind string, args []ast.Expr) {
		if len(args) == 0 {
			return
		}
		read(kind, args[0])
		if dir == "internal/mcp" {
			return
		}
		argMode := scope.formatHasText(args[0])
		for _, a := range args[1:] {
			scope.extractLiterals(a, argMode, map[scopeKey]bool{}, func(msg string, pos token.Pos, formattedArg bool) {
				if dir != "internal/errors" && cloudStatusFormat(msg) {
					return
				}
				if hasEnglishProse(msg, formattedArg) {
					report(kind, msg, pos)
				}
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
						read(kind, resField.Names[0])
					}
				}
				return true
			})
		}
	}

	ast.Inspect(decl, func(node ast.Node) bool {
		switch e := node.(type) {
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
			if id, ok := e.Fun.(*ast.Ident); ok && dir == "internal/errors" {
				callee = cliErrorsImport + "." + id.Name
			}
			if sel, ok := e.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Hint" && len(e.Args) > 0 {
				read("hint", e.Args[0])
			}
			switch callee {
			case "fmt.Errorf":
				readFormatCall("message", e.Args)
			case "errors.New", cliErrorsImport + ".Prefix":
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
		case *ast.CompositeLit:
			if isNestedStringMap(e.Type) {
				// Still descend for cloudStatusFormat on BasicLit, just do not
				// treat state-table keys like "error": "problem" as prose.
				for _, elt := range e.Elts {
					if kv, ok := elt.(*ast.KeyValueExpr); ok {
						if inner, ok := kv.Value.(*ast.CompositeLit); ok {
							for _, ielt := range inner.Elts {
								if ikv, ok := ielt.(*ast.KeyValueExpr); ok {
									if lit, ok := ikv.Value.(*ast.BasicLit); ok && dir != "internal/errors" && lit.Kind == token.STRING {
										msg, _ := strconv.Unquote(lit.Value)
										if cloudStatusFormat(msg) {
											report("cloud status", msg, lit.Pos())
										}
									}
								}
							}
						}
					}
				}
				return false
			}
		case *ast.KeyValueExpr:
			switch k := e.Key.(type) {
			case *ast.Ident:
				if k.Name == "Message" || k.Name == "Hint" {
					read(k.Name, e.Value)
				}
			case *ast.BasicLit:
				name, _ := strconv.Unquote(k.Value)
				if name == "hint" || name == "error" {
					read(name, e.Value)
				}
			}
		case *ast.AssignStmt:
			if len(e.Lhs) == len(e.Rhs) {
				for i, lhs := range e.Lhs {
					switch k := lhs.(type) {
					case *ast.SelectorExpr:
						if k.Sel.Name == "Message" || k.Sel.Name == "Hint" {
							read(k.Sel.Name, e.Rhs[i])
						}
					case *ast.IndexExpr:
						if key, ok := scope.constString(k.Index, map[scopeKey]bool{}); ok && (key == "hint" || key == "error") {
							read(key, e.Rhs[i])
						}
					}
				}
			}
		}
		return true
	})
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

// TestErrorTextRule_D6 verifies the static D6 checker directly on synthetic
// Go declarations: literals, local variables, reassignments, nested fmt.Sprint
// / fmt.Sprintf, Error() methods, hints, cloud status formats, and clean i18n.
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
			checkErrorText(imports, pkg, decl, dir, func(kind, msg string, _ token.Pos) {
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
		{"copied-en-in-i18n", "internal/tools", `func f() error { return errors.New(i18n.T("request failed", "request failed")) }`, true},
		{"local-var-error", "internal/tools", `func f() error { msg := "request failed"; return errors.New(msg) }`, true},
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
		{"strings-join-error", "internal/tools", `func f() error { return errors.New(strings.Join([]string{"request failed", "retry"}, ": ")) }`, true},
		{"network-hint-fallback", "internal/tools", `func f(e error) string { return clierrors.NetworkHint(e, "check your network") }`, true},
		{"local-var-with-sprint", "internal/tools", `func f() error { msg := fmt.Sprint("request failed"); return errors.New(msg) }`, true},
		{"local-var-with-sprintf", "internal/tools", `func f(n int) error { msg := fmt.Sprintf("request failed: %d", n); return errors.New(msg) }`, true},
		{"package-var-error", "internal/tools", `var errText = "request failed"
		func f() error { return errors.New(errText) }`, true},
		{"concat-ru-and-en", "internal/tools", `func f() error { return errors.New("Ошибка: " + "request failed") }`, true},
		{"cloud-status-outside-errors", "internal/vpc", `func f() error { return fmt.Errorf("foo API %d", 500) }`, true},
		{"cloud-status-via-var-outside-errors", "internal/vpc", `func f() error { msg := "foo API %d"; return fmt.Errorf(msg, 500) }`, true},
		{"cloud-status-concat-outside-errors", "internal/vpc", `func f() error { svc := "foo"; return fmt.Errorf(svc+" API %d", 500) }`, true},
		{"cloud-status-inside-errors-i18n", "internal/errors", `func f(svc, body string, code int) error { return fmt.Errorf(i18n.T("%s API %d: %s", "Cloud.ru отклонил запрос (%s API %d). Ответ облака: «%s»"), svc, code, body) }`, false},
		{"cloud-status-inside-errors-plain", "internal/errors", `func f(svc, body string, code int) error { return fmt.Errorf("%s API %d: %s", svc, code, body) }`, false},
		{"http-status-with-ru", "internal/vpc", `func f() error { return fmt.Errorf(i18n.T("HTTP %d", "Ответ HTTP %d"), 500) }`, false},
		{"clean-i18n-direct", "internal/tools", `func f() error { return errors.New(i18n.T("request failed", "запрос отклонён")) }`, false},
		{"clean-i18n-local-var-branches", "internal/tools", `func f(ok bool) error {
			hint := i18n.T("retry", "повторите")
			if ok {
				hint = i18n.Tf("retry %s", "повторите %s", "disk")
			}
			return clierrors.New(clierrors.CodeAPIError, i18n.T("failed", "сбой"), hint)
		}`, false},
		{"clean-i18n-error-method-var", "internal/tools", `type e struct{}
		func (e) Error() string { msg := i18n.T("failed", "сбой"); return msg }`, false},
		{"clean-i18n-sprint", "internal/tools", `func f() error { return errors.New(fmt.Sprint(i18n.T("failed", "сбой"))) }`, false},
		{"mcp-package-english-allowed", "internal/mcp", `func f() error { return errors.New("request failed") }`, false},
		{"mcp-package-cloud-status-forbidden", "internal/mcp", `func f() error { return fmt.Errorf("foo API %d", 500) }`, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hits := run(t, tc.dir, header+tc.body)
			if gotHit := len(hits) > 0; gotHit != tc.wantHit {
				t.Errorf("D6 check on %s: got hits=%v (hit=%v), want hit=%v", tc.name, hits, gotHit, tc.wantHit)
			}
		})
	}
}
