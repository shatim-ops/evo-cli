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
		"moduleDiagnostics.RoundTrip RoundTrip":           1,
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
		"mount.exchange invoke":                           1,
		"mount.checkName exchange read":                   1,
		"adapterHTTP NewBaseTransport":                    1,
		"adapter.invoke execute":                          1,
		"adapterCall.lookup execute":                      1,
		"adapterCall.execute roundTrip":                   1,
		"adapter.roundTrip Do":                            1,
		"adapter.roundTrip NoteWriteStrict":               1,
		"catalogTransport.invoke sendMutation":            1,
		"catalogTransport.invoke read":                    1,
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
				if assignment, ok := node.(*ast.AssignStmt); ok {
					for _, lhs := range assignment.Lhs {
						if field, ok := lhs.(*ast.SelectorExpr); ok && field.Sel.Name == "Endpoint" {
							err = fmt.Errorf("gateway endpoint override at %v", fs.Position(lhs.Pos()))
							return false
						}
					}
				}
				if id, ok := node.(*ast.Ident); ok && id.Name == "adapterHTTP" && owner != "loadAdapters" && owner != "adapterHTTP" {
					err = fmt.Errorf("adapter transport outside embedded packs at %v", fs.Position(id.Pos()))
					return false
				}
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
				case "invoke", "execute", "roundTrip", "post", "request", "Do", "RoundTrip", "sendMutation", "read", "NoteWriteStrict", "exchange", "send",
					"Post", "Head", "PostForm", "Dial", "DialTimeout", "DialTCP", "DialIP", "DialUDP", "DialWithDialer":
				case "NewBaseTransport", "Proxy", "DialTLS", "DialTLSContext", "ControlContext", "DialContext":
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
				case "NoteWriteStrict", "NewBaseTransport":
					if imports[render(sel.X)] != "github.com/shatim-ops/evo-cli/internal/httpretry" {
						err = fmt.Errorf("wrong transport package at %v", fs.Position(c.Pos()))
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
								case "invoke", "execute", "roundTrip", "sendMutation", "exchange", "send", "mutation", "post", "request":
									inLoop = fmt.Errorf("recursive gateway send %s at %v", owner, fs.Position(sel.Pos()))
									return
								}
							}
							if loop {
								switch sel.Sel.Name {
								case "invoke", "execute", "roundTrip", "sendMutation", "exchange", "send", "mutation":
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
			if ok && fd.Body != nil {
				if err := checkAdapterPath(owner, fd.Body.List, render); err != nil {
					return err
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

// The complete top-level statements are matched, so a closure, a second
// caller, a method value or a conditional bypass cannot stand in for a send.
func checkAdapterPath(owner string, stmts []ast.Stmt, render func(ast.Node) string) error {
	contains := func(seq ...string) bool {
		for i := 0; i+len(seq) <= len(stmts); i++ {
			match := true
			for j, want := range seq {
				if render(stmts[i+j]) != want {
					match = false
					break
				}
			}
			if match {
				return true
			}
		}
		return false
	}
	var safe bool
	switch owner {
	case "mount.exchange":
		safe = contains("if (op.Profile == mutationProfile) != (begin != nil) {\n\treturn result, errOperation\n}", "result.out, result.sent, err = transport.invoke(ctx, op, args, token, pageKey, begin)")
	case "adapter.invoke":
		safe = contains("return call.execute(ctx, begin)")
	case "adapterCall.lookup":
		safe = contains("op := c.ops[name]", "if op.Profile != getProfile || !projectscope.IsNonZeroUUID(id) {\n\treturn nil, errIdentity\n}") &&
			contains("out, _, err := child.execute(ctx, nil)")
	case "adapterCall.execute":
		safe = contains("resp, sent, err := c.roundTrip(ctx, req, c.op, begin)")
	case "publicDestination":
		safe = contains("addr, err := netip.ParseAddrPort(address)", "if err != nil || !netguard.Public(addr.Addr()) {\n\treturn errNetwork\n}")
	case "moduleHTTP":
		safe = contains("dialer := &net.Dialer{ControlContext: publicDestination, Timeout: 5 * time.Second}",
			"tr := &http.Transport{Proxy: nil, DialContext: dialer.DialContext}")
	case "moduleDiagnostics.RoundTrip":
		safe = contains("resp, err := d.base.RoundTrip(req)")
	case "compileAdapters":
		// The platform transport is reserved for the fixed, embedded routes.
		for _, stmt := range stmts {
			loop, ok := stmt.(*ast.RangeStmt)
			if !ok || render(loop.X) != "embeddedGroups()" || len(loop.Body.List) < 6 {
				continue
			}
			body := loop.Body.List
			safe = render(body[0]) == `dir := "packs/" + group + "/"` &&
				render(body[1]) == `manifest, err := packFiles.ReadFile(dir + "manifest.json")` &&
				render(body[3]) == `routes, err := packFiles.ReadFile(dir + "adapter.json")` &&
				render(body[5]) == "a, err := compileAdapter(group, manifest, routes)"
		}
	case "loadAdapters":
		safe = contains("plans, err := adapterPlans()") && contains(`for group, plan := range plans {
	out[group] = &adapter{adapterPlan: plan, client: adapterHTTP()}
}`)
	case "adapterHTTP":
		safe = contains("tr := httpretry.NewBaseTransport()", "tr.TLSHandshakeTimeout = 5 * time.Second",
			"tr.MaxResponseHeaderBytes = 32 << 10", "tr.DisableKeepAlives = true", "tr.DisableCompression = true",
			"tr.ForceAttemptHTTP2 = false", "tr.Protocols = new(http.Protocols)", "tr.Protocols.SetHTTP1(true)",
			`tr.TLSClientConfig = &tls.Config{MinVersion: tr.TLSClientConfig.MinVersion, NextProtos: []string{"http/1.1"}}`)
	case "adapter.roundTrip":
		const destination = `if !known || actual.Name != op.Name || actual.Profile != op.Profile || req.Method != route.Request.Method ||
	req.URL == nil || req.Host != req.URL.Host || !strings.HasPrefix(req.URL.String(), a.mod.Endpoint+"/") {
	return nil, false, errOperation
}`
		const guard = `if write {
	if begin == nil || req.Method == http.MethodGet {
		return nil, false, errOperation
	}
	if err := begin(); err != nil {
		return nil, false, err
	}
	if err := httpretry.NoteWriteStrict(ctx); err != nil {
		return nil, false, err
	}
} else if begin != nil || req.Method != http.MethodGet || op.Profile != getProfile && op.Profile != listProfile {
	return nil, false, errOperation
}`
		safe = contains(destination) && contains("write := op.Profile == mutationProfile", guard, "resp, err := client.Do(req)")
	default:
		return nil
	}
	if !safe {
		return fmt.Errorf("unsafe adapter path %s", owner)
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
	for _, m := range []struct{ file, old, replacement string }{
		{"adapter_transport.go", "httpretry.NoteWriteStrict(ctx)", "httpretry.NoteWrite(ctx)"},
		{"adapter_transport.go", "req.Method != http.MethodGet", "req.Method == http.MethodGet"},
		{"adapter_transport.go", "if err := begin();", "if err := error(nil);"},
		{"adapter_transport.go", "resp, err := client.Do(req)", "client.Do(req); resp, err := client.Do(req)"},
		{"adapter_transport.go", "tr := httpretry.NewBaseTransport()", "tr := httpretry.NewBaseTransport(); tr.Proxy = nil"},
		{"adapter_transport.go", "tr.DisableCompression = true", "tr.DisableCompression = false"},
		{"adapter_transport.go", "req.Host != req.URL.Host", "false"},
		{"adapter_transport.go", "a.mod.Endpoint+", "req.URL.Host+"},
		{"adapter.go", "manifest, err := packFiles.ReadFile", "manifest, err := os.ReadFile"},
		{"adapter.go", "routes, err := packFiles.ReadFile", "routes, err := os.ReadFile"},
		{"adapter.go", "plans[group] = a", `a.mod.Endpoint = os.Getenv("URL"); plans[group] = a`},
		{"client.go", "!netguard.Public(addr.Addr())", "false"},
		{"client.go", "ControlContext: publicDestination", "ControlContext: nil"},
		{"client.go", "Proxy: nil", "Proxy: http.ProxyFromEnvironment"},
		{"client.go", "Transport:     tr,", "Transport:     adapterHTTP().Transport,"},
		{"adapter.go", "child.execute(ctx, nil)", "child.execute(ctx, begin)"},
		{"adapter.go", "op.Profile != getProfile || !projectscope.IsNonZeroUUID(id)", "!projectscope.IsNonZeroUUID(id)"},
		{"adapter.go", "return call.execute(ctx, begin)", "for { return call.execute(ctx, begin) }"},
	} {
		mutant := maps.Clone(files)
		mutant[m.file] = bytes.Replace(files[m.file], []byte(m.old), []byte(m.replacement), 1)
		if bytes.Equal(files[m.file], mutant[m.file]) || gatewaySends(mutant) == nil {
			t.Fatalf("missing or undetected adapter mutation %s %s", m.file, m.old)
		}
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
	if err := gatewaySends(dialMutant); err == nil || !strings.Contains(err.Error(), "indirect send at client.go") {
		t.Fatalf("dialer without destination guard: %v", err)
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
