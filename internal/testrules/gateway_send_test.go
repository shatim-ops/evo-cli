// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package testrules

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Close the call graph from the HTTP sink up through request and post.
// Dynamic RPC names and taking a method value would escape this proof.
func gatewaySends(files map[string][]byte) error {
	want := map[string]int{
		"moduleHTTP DialContext":                          1,
		"session.request Do":                              1,
		"session.close request http.MethodDelete":         1,
		"session.post request http.MethodPost":            1,
		"session.open post \"initialize\"":                1,
		"session.open post \"notifications/initialized\"": 1,
		"session.discover post \"tools/list\"":            1,
		"session.read post \"tools/call\"":                1,
		"session.sendMutation post \"tools/call\"":        1,
		"session.sendMutation NoteWriteStrict":            1,
		"mount.register send":                             1,
		"mount.call exchange read":                        1,
		"mount.plan exchange read":                        1,
		"mount.send exchange write":                       1,
		"mount.exchange sendMutation":                     1,
		"mount.exchange read":                             1,
	}
	fs := token.NewFileSet()
	render := func(n ast.Node) string {
		var b bytes.Buffer
		if format.Node(&b, fs, n) != nil {
			return ""
		}
		return b.String()
	}
	for name, src := range files {
		file, err := parser.ParseFile(fs, name, src, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		imports := importNames(file)
		for _, decl := range file.Decls {
			owner := ""
			fd, ok := decl.(*ast.FuncDecl)
			if ok {
				owner = funcName(fd)
			}
			calls := map[*ast.SelectorExpr]*ast.CallExpr{}
			ast.Inspect(decl, func(node ast.Node) bool {
				if c, ok := node.(*ast.CallExpr); ok {
					if sel, ok := c.Fun.(*ast.SelectorExpr); ok {
						calls[sel] = c
					}
				}
				sel, ok := node.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				k := owner + " " + sel.Sel.Name
				c := calls[sel]
				switch sel.Sel.Name {
				case "post", "request", "Do", "RoundTrip", "sendMutation", "read", "NoteWriteStrict", "exchange", "send",
					"Post", "Head", "PostForm", "Dial", "DialTimeout", "DialTCP", "DialIP", "DialUDP", "DialWithDialer":
				case "DialContext":
					if owner == "moduleHTTP" && render(sel) == "dialer.DialContext" && want[k] == 1 {
						delete(want, k)
						return true
					}
				case "Get":
					if x, ok := sel.X.(*ast.SelectorExpr); ok && (x.Sel.Name == "Header" || x.Sel.Name == "Tag") {
						return true
					}
				default:
					return true
				}
				if c == nil {
					err = fmt.Errorf("indirect send at %v", fs.Position(sel.Pos()))
					return false
				}
				switch sel.Sel.Name {
				case "exchange":
					// The write receives the receipt opener. Only the
					// preflight and standalone call may issue reads.
					if len(c.Args) != 7 {
						err = fmt.Errorf("invalid exchange at %v", fs.Position(c.Pos()))
						return false
					}
					switch render(c.Args[6]) {
					case "nil":
						k += " read"
					case "begin":
						// A single call site in a closure can still execute twice.
						if fd == nil || fd.Body == nil || render(c.Args[2]) != "op" || !directExchange(fd.Body, c) {
							err = fmt.Errorf("indirect mutation exchange at %v", fs.Position(c.Pos()))
							return false
						}
						k += " write"
					default:
						err = fmt.Errorf("unexpected receipt opener at %v", fs.Position(c.Pos()))
						return false
					}
				case "post", "request":
					if len(c.Args) < 2 {
						err = fmt.Errorf("invalid call at %v", fs.Position(c.Pos()))
						return false
					}
					arg := 0
					if sel.Sel.Name == "request" {
						arg = 1
					}
					k += " " + render(c.Args[arg])
				case "NoteWriteStrict":
					if imports[render(sel.X)] != "github.com/shatim-ops/evo-cli/internal/httpretry" {
						err = fmt.Errorf("wrong counter at %v", fs.Position(c.Pos()))
					}
				}
				if want[k] != 1 {
					err = fmt.Errorf("unexpected gateway edge %s at %v", k, fs.Position(c.Pos()))
				}
				delete(want, k)
				return true
			})
			if err != nil {
				return err
			}
			if ok && fd.Body != nil {
				var inLoop error
				iife := map[*ast.FuncLit]bool{}
				var checkLoops func(n ast.Node, loop bool)
				checkLoops = func(n ast.Node, loop bool) {
					if n == nil || inLoop != nil {
						return
					}
					switch x := n.(type) {
					case *ast.BranchStmt:
						if x.Tok == token.GOTO {
							inLoop = fmt.Errorf("goto in gateway %s at %v", owner, fs.Position(x.Pos()))
							return
						}
					case *ast.ForStmt, *ast.RangeStmt:
						loop = true
					case *ast.FuncLit:
						if !iife[x] {
							loop = false
						}
					case *ast.CallExpr:
						if fl, ok := x.Fun.(*ast.FuncLit); ok {
							iife[fl] = true
						}
						if sel, ok := x.Fun.(*ast.SelectorExpr); ok {
							// Forbid direct recursion on send-carrying methods.
							if _, method, hasDot := strings.Cut(owner, "."); hasDot && method == sel.Sel.Name {
								switch method {
								case "sendMutation", "exchange", "send", "mutation", "post", "request":
									inLoop = fmt.Errorf("recursive gateway send %s at %v", owner, fs.Position(sel.Pos()))
									return
								}
							}
							if loop {
								switch sel.Sel.Name {
								case "sendMutation", "exchange", "send", "mutation":
									inLoop = fmt.Errorf("looped gateway send %s.%s at %v", owner, sel.Sel.Name, fs.Position(sel.Pos()))
									return
								case "post", "request", "Do", "RoundTrip":
									if owner != "session.discover" {
										inLoop = fmt.Errorf("looped gateway send %s.%s at %v", owner, sel.Sel.Name, fs.Position(sel.Pos()))
										return
									}
								}
							}
						}
					}
					ast.Inspect(n, func(child ast.Node) bool {
						if child == n || child == nil || inLoop != nil {
							return child == n
						}
						checkLoops(child, loop)
						return false
					})
				}
				checkLoops(fd.Body, false)
				if inLoop != nil {
					return inLoop
				}
			}
			if owner != "session.read" && owner != "session.sendMutation" {
				continue
			}
			stmts := fd.Body.List
			if len(stmts) < 2 {
				return fmt.Errorf("missing guard %s", owner)
			}
			if owner == "session.read" {
				// Only the positively classified read may supply the upstream name.
				if render(stmts[0]) != "if op.Profile != getProfile && op.Profile != listProfile {\n\treturn nil, errOperation\n}" ||
					render(stmts[1]) != `result, err := s.post("tools/call", map[string]any{"name": op.UpstreamName, "arguments": args})` {
					return fmt.Errorf("unguarded read path")
				}
				continue
			}
			// A direct top-level guard must dominate the sole unconditional RPC.
			checked := false
			for i, stmt := range stmts {
				if render(stmt) == `result, err := s.post("tools/call", params)` && i >= 2 {
					checked = render(stmts[i-2]) == "if err := httpretry.NoteWriteStrict(s.ctx); err != nil {\n\treturn nil, err\n}" && render(stmts[i-1]) == "s.sent = true"
				}
			}
			if !checked {
				return fmt.Errorf("missing strict write guard")
			}
		}
	}
	if len(want) > 0 {
		return fmt.Errorf("missing gateway edges %v", want)
	}
	return nil
}

func directExchange(body *ast.BlockStmt, call *ast.CallExpr) bool {
	for _, stmt := range body.List {
		if a, ok := stmt.(*ast.AssignStmt); ok && len(a.Rhs) == 1 && a.Rhs[0] == call {
			return true
		}
	}
	return false
}

func TestGatewaySend(t *testing.T) {
	paths, err := filepath.Glob(filepath.Join("..", "gateway", "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{}
	for _, p := range paths {
		if strings.HasSuffix(p, "_test.go") {
			continue
		}
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		files[filepath.Base(p)] = data
	}
	if err := gatewaySends(files); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"nil", "httpretry.NoteWrite(s.ctx)"} {
		mutant := maps.Clone(files)
		mutant["client.go"] = bytes.Replace(files["client.go"], []byte("httpretry.NoteWriteStrict(s.ctx)"), []byte(bad), 1)
		if gatewaySends(mutant) == nil {
			t.Fatal("uncounted write passed")
		}
	}
	loopMutant := maps.Clone(files)
	loopMutant["mount.go"] = bytes.Replace(files["mount.go"], []byte("result.out, err = s.sendMutation(op, args)"), []byte("for range 1 { result.out, err = s.sendMutation(op, args) }"), 1)
	if gatewaySends(loopMutant) == nil {
		t.Fatal("looped sendMutation passed")
	}
	sendLoopMutant := maps.Clone(files)
	sendLoopMutant["mutation.go"] = bytes.Replace(files["mutation.go"], []byte("result, err := m.exchange(ctx, mod, op, args, secrets, mutationBudget, begin)"), []byte("var result exchangeResult; var err error; for range 1 { result, err = m.exchange(ctx, mod, op, args, secrets, mutationBudget, begin) }"), 1)
	if gatewaySends(sendLoopMutant) == nil {
		t.Fatal("looped exchange in send passed")
	}
	const exchange = "m.exchange(ctx, mod, op, args, secrets, mutationBudget, begin)"
	extraRead := maps.Clone(files)
	extraRead["mutation.go"] = bytes.Replace(files["mutation.go"], []byte(exchange), []byte(exchange+"; m.exchange(ctx, mod, op, args, secrets, readBudget, nil)"), 1)
	if err := gatewaySends(extraRead); err == nil || !strings.Contains(err.Error(), "unexpected gateway edge mount.send exchange read") {
		t.Fatalf("unexpected read after mutation: %v", err)
	}
	closure := "run := func() (exchangeResult, error) { return " + exchange + " }; result, err := run(); result, err = run()"
	wrapped := maps.Clone(files)
	wrapped["mutation.go"] = bytes.Replace(files["mutation.go"], []byte("result, err := "+exchange), []byte(closure), 1)
	if err := gatewaySends(wrapped); err == nil || !strings.Contains(err.Error(), "indirect mutation exchange") {
		t.Fatalf("reused mutation closure: %v", err)
	}
	doubleExchangeMutant := maps.Clone(files)
	doubleExchangeMutant["mutation.go"] = bytes.Replace(files["mutation.go"], []byte(exchange), []byte(exchange+"; result, err = "+exchange), 1)
	if err := gatewaySends(doubleExchangeMutant); err == nil || !strings.Contains(err.Error(), "unexpected gateway edge mount.send exchange write") {
		t.Fatalf("two sequential mutation exchanges: %v", err)
	}
	dialMutant := maps.Clone(files)
	dialMutant["client.go"] = bytes.Replace(files["client.go"], []byte("dialer.DialContext"), []byte("(&net.Dialer{Timeout: dialer.Timeout}).DialContext"), 1)
	if gatewaySends(dialMutant) == nil {
		t.Fatal("dialer without destination guard passed")
	}
	doubleSendMutant := maps.Clone(files)
	doubleSendMutant["mount.go"] = bytes.Replace(files["mount.go"], []byte("result.out, err = s.sendMutation(op, args)"), []byte("result.out, err = s.sendMutation(op, args); result.out, err = s.sendMutation(op, args)"), 1)
	if gatewaySends(doubleSendMutant) == nil {
		t.Fatal("two sequential sendMutation calls passed")
	}
	gotoMutant := maps.Clone(files)
	gotoMutant["mount.go"] = bytes.Replace(files["mount.go"], []byte("result.out, err = s.sendMutation(op, args)"), []byte("again:\nresult.out, err = s.sendMutation(op, args)\nif err != nil { goto again }"), 1)
	if gatewaySends(gotoMutant) == nil {
		t.Fatal("goto retry passed")
	}
}
