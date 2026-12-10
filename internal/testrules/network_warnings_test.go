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
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// networkWarningsSource is the single file that defines the three network
// warning templates (subnet without DNS, security group without ingress
// TCP 22, security group without system egress) in EN and RU. Every other
// package must call provision.SubnetNoDNSWarning, provision.GroupNoSSHWarning,
// provision.GroupNoEgressWarning, or GroupGaps.Warnings.
const networkWarningsSource = "internal/provision/sgcheck.go"

type networkWarningPattern struct {
	id        string
	ownerFunc string
	what      string
	re        *regexp.Regexp
}

// networkWarningPatterns match the templates and distinctive fragments of the
// three network warnings in EN and RU. Each pattern is bound to its single
// owning formatter in internal/provision/sgcheck.go and requires warning
// phrasing (absence/blocking of DNS, TCP 22, or system egress) so positive
// diagnostics such as "security group %s allows TCP 22" do not false-positive.
var networkWarningPatterns = []networkWarningPattern{
	{
		id:        "subnet-no-dns-en",
		ownerFunc: "SubnetNoDNSWarning",
		what:      "subnet-without-DNS warning (EN)",
		re:        regexp.MustCompile(`(?i)has no DNS servers|will not resolve names|Docker and images will not download|Add a DNS server to the subnet|subnet\s+%[sqv].*\b(?:no|without|lacks|missing)\b.*DNS`),
	},
	{
		id:        "subnet-no-dns-ru",
		ownerFunc: "SubnetNoDNSWarning",
		what:      "subnet-without-DNS warning (RU)",
		re:        regexp.MustCompile(`(?i)не указаны DNS-серверы|не будет разрешать имена|Docker и образы не скачаются|Добавьте DNS-сервер в настройках подсети|подсет[иь]\s+%[sqv].*(?:^|[^а-яёА-ЯЁ])(?:нет|без|не\s+указаны|отсутствуют)(?:[^а-яёА-ЯЁ]|$).*DNS`),
	},
	{
		id:        "sg-no-ssh-en",
		ownerFunc: "GroupNoSSHWarning",
		what:      "SG-without-TCP-22 warning (EN)",
		re:        regexp.MustCompile(`(?i)has no ingress rule for TCP 22|SSH to the VM will not come up|Add an ingress TCP 22 rule|security group\s+%[sqv].*\b(?:no|without|lacks|missing|blocks|denies|does not allow)\b.*TCP 22`),
	},
	{
		id:        "sg-no-ssh-ru",
		ownerFunc: "GroupNoSSHWarning",
		what:      "SG-without-TCP-22 warning (RU)",
		re:        regexp.MustCompile(`(?i)нет входящего правила для TCP 22|SSH к ВМ не поднимется|Добавьте входящее правило TCP 22|групп[аеуы]\s+безопасности\s+%[sqv].*(?:^|[^а-яёА-ЯЁ])(?:нет|без|отсутствует|не\s+разрешает|не\s+пускает|блокирует)(?:[^а-яёА-ЯЁ]|$).*TCP 22`),
	},
	{
		id:        "sg-no-egress-en",
		ownerFunc: "GroupNoEgressWarning",
		what:      "SG-without-system-egress warning (EN)",
		re:        regexp.MustCompile(`(?i)does not allow the VM's system egress|metadata service 169\.254\.169\.254|169\.254\.169\.254(?:/32)?.*and\s+UDP 67|UDP 67 to the subnet gateway|gets no IP by DHCP|cloud-init does not run|Allow all egress|security group\s+%[sqv].*\b(?:no|without|lacks|missing|blocks|denies|does not allow)\b.*(?:system egress|169\.254\.169\.254|UDP 67)`),
	},
	{
		id:        "sg-no-egress-ru",
		ownerFunc: "GroupNoEgressWarning",
		what:      "SG-without-system-egress warning (RU)",
		re:        regexp.MustCompile(`(?i)не разрешает исходящий системный трафик|сервис метаданных 169\.254\.169\.254|169\.254\.169\.254(?:/32)?.*и\s+UDP 67|UDP 67 до шлюза подсети|не получит IP по DHCP|cloud-init не запустится|Разрешите весь исходящий трафик|групп[аеуы]\s+безопасности\s+%[sqv].*(?:^|[^а-яёА-ЯЁ])(?:нет|без|отсутствует|не\s+разрешает|не\s+пускает|блокирует)(?:[^а-яёА-ЯЁ]|$).*(?:исходящий системный трафик|169\.254\.169\.254|UDP 67)`),
	},
}

// evalStringConcat folds constant string literal expressions (single literals
// and binary '+' chains of string literals) so a template split across
// concatenated literals is still inspected as one string.
func evalStringConcat(expr ast.Expr) (string, bool) {
	switch e := expr.(type) {
	case *ast.BasicLit:
		if e.Kind != token.STRING {
			return "", false
		}
		s, err := strconv.Unquote(e.Value)
		if err != nil {
			return "", false
		}
		return s, true
	case *ast.ParenExpr:
		return evalStringConcat(e.X)
	case *ast.BinaryExpr:
		if e.Op != token.ADD {
			return "", false
		}
		l, lok := evalStringConcat(e.X)
		r, rok := evalStringConcat(e.Y)
		if !lok || !rok {
			return "", false
		}
		return l + r, true
	default:
		return "", false
	}
}

type networkWarningHit struct {
	file     string
	line     int
	funcName string
	pattern  networkWarningPattern
	text     string
}

func recvTypeName(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.StarExpr:
		return recvTypeName(e.X)
	case *ast.IndexExpr:
		return recvTypeName(e.X)
	case *ast.IndexListExpr:
		return recvTypeName(e.X)
	default:
		return ""
	}
}

func declFuncName(d ast.Decl) string {
	fn, ok := d.(*ast.FuncDecl)
	if !ok {
		return ""
	}
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return fn.Name.Name
	}
	if recv := recvTypeName(fn.Recv.List[0].Type); recv != "" {
		return recv + "." + fn.Name.Name
	}
	return "(method)." + fn.Name.Name
}

func scanFileForNetworkWarningLiterals(fset *token.FileSet, rel string, f *ast.File) []networkWarningHit {
	var hits []networkWarningHit
	for _, decl := range f.Decls {
		fnName := declFuncName(decl)
		ast.Inspect(decl, func(n ast.Node) bool {
			switch node := n.(type) {
			case *ast.BinaryExpr:
				if s, ok := evalStringConcat(node); ok {
					pos := fset.Position(node.Pos())
					for _, pat := range networkWarningPatterns {
						if pat.re.MatchString(s) {
							hits = append(hits, networkWarningHit{
								file:     rel,
								line:     pos.Line,
								funcName: fnName,
								pattern:  pat,
								text:     s,
							})
						}
					}
					// Already checked the whole folded concatenation.
					return false
				}
			case *ast.BasicLit:
				if node.Kind != token.STRING {
					return true
				}
				s, err := strconv.Unquote(node.Value)
				if err != nil {
					return true
				}
				pos := fset.Position(node.Pos())
				for _, pat := range networkWarningPatterns {
					if pat.re.MatchString(s) {
						hits = append(hits, networkWarningHit{
							file:     rel,
							line:     pos.Line,
							funcName: fnName,
							pattern:  pat,
							text:     s,
						})
					}
				}
			}
			return true
		})
	}
	return hits
}

func classifyNetworkWarningHits(hits []networkWarningHit) (sourceSeen map[string]int, bad []string) {
	sourceSeen = make(map[string]int, len(networkWarningPatterns))
	for _, h := range hits {
		if h.file == networkWarningsSource && h.funcName == h.pattern.ownerFunc {
			sourceSeen[h.pattern.id]++
			continue
		}
		loc := h.file + ":" + strconv.Itoa(h.line)
		if h.funcName != "" {
			loc += " (" + h.funcName + ")"
		}
		bad = append(bad, loc+": "+h.pattern.what+" "+strconv.Quote(h.text))
	}
	return sourceSeen, bad
}

// TestNetworkWarningTemplates_OnlyInProvision enforces the single-source
// invariant for the three network warning templates (subnet without DNS,
// security group without ingress TCP 22, security group without system egress):
// each EN/RU template must exist exactly once in its owning formatter inside
// internal/provision/sgcheck.go and nowhere else in non-test Go code (including
// other functions in sgcheck.go).
func TestNetworkWarningTemplates_OnlyInProvision(t *testing.T) {
	root := filepath.Join("..", "..")
	fset := token.NewFileSet()
	var allHits []networkWarningHit
	filesScanned := 0

	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (d.Name() == ".git" || d.Name() == "vendor" || d.Name() == "node_modules") {
			return filepath.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		rel = filepath.ToSlash(rel)
		f, err := parser.ParseFile(fset, p, nil, 0)
		if err != nil {
			return err
		}
		filesScanned++
		allHits = append(allHits, scanFileForNetworkWarningLiterals(fset, rel, f)...)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if filesScanned == 0 {
		t.Fatal("no non-test .go files scanned")
	}
	sourceSeen, bad := classifyNetworkWarningHits(allHits)
	for _, pat := range networkWarningPatterns {
		switch n := sourceSeen[pat.id]; {
		case n == 0:
			t.Fatalf("%s (%s) did not match pattern %q (%s): the source moved or the pattern drifted",
				networkWarningsSource, pat.ownerFunc, pat.id, pat.what)
		case n > 1:
			t.Errorf("%s (%s) matched pattern %q (%s) %d times, want exactly 1 (remove duplicate template)",
				networkWarningsSource, pat.ownerFunc, pat.id, pat.what, n)
		}
	}
	sort.Strings(bad)
	for _, b := range bad {
		t.Errorf("%s — reuse internal/provision (SubnetNoDNSWarning / GroupNoSSHWarning / GroupNoEgressWarning)", b)
	}
}

// TestNetworkWarningTemplates_DetectorCatchesCopies verifies that the AST
// scanner catches local copies (including concatenated string literals) of all
// six templates (EN and RU) outside internal/provision.
func TestNetworkWarningTemplates_DetectorCatchesCopies(t *testing.T) {
	cases := []struct {
		name   string
		src    string
		wantID string
	}{
		{
			name:   "dns-en",
			src:    `package tools; func f() string { return "subnet %s has no DNS servers: the VM will not resolve names — Docker and images will not download. Add a DNS server to the subnet in the Cloud.ru console" }`,
			wantID: "subnet-no-dns-en",
		},
		{
			name:   "dns-ru",
			src:    `package tools; func f() string { return "в подсети %s не указаны DNS-серверы: ВМ не будет разрешать имена — Docker и образы не скачаются. Добавьте DNS-сервер в настройках подсети в консоли Cloud.ru" }`,
			wantID: "subnet-no-dns-ru",
		},
		{
			name:   "dns-en-concat",
			src:    `package tools; func f() string { return "subnet %s has no D" + "NS servers" }`,
			wantID: "subnet-no-dns-en",
		},
		{
			name:   "ssh-en",
			src:    `package tools; func f() string { return "security group %s has no ingress rule for TCP 22: SSH to the VM will not come up." }`,
			wantID: "sg-no-ssh-en",
		},
		{
			name:   "ssh-en-paraphrase",
			src:    `package tools; func f() string { return "security group %s lacks TCP 22" }`,
			wantID: "sg-no-ssh-en",
		},
		{
			name:   "ssh-ru",
			src:    `package tools; func f() string { return "в группе безопасности %s нет входящего правила для TCP 22: SSH к ВМ не поднимется." }`,
			wantID: "sg-no-ssh-ru",
		},
		{
			name:   "ssh-ru-paraphrase",
			src:    `package tools; func f() string { return "группа безопасности %s не разрешает TCP 22" }`,
			wantID: "sg-no-ssh-ru",
		},
		{
			name:   "egress-en",
			src:    `package tools; func f() string { return "security group %s does not allow the VM's system egress (the metadata service 169.254.169.254/32 and UDP 67 to the subnet gateway)" }`,
			wantID: "sg-no-egress-en",
		},
		{
			name:   "egress-en-paraphrase",
			src:    `package tools; func f() string { return "allow egress to 169.254.169.254/32 and UDP 67" }`,
			wantID: "sg-no-egress-en",
		},
		{
			name:   "egress-ru",
			src:    `package tools; func f() string { return "группа безопасности %s не разрешает исходящий системный трафик ВМ: ВМ не получит IP по DHCP, cloud-init не запустится." }`,
			wantID: "sg-no-egress-ru",
		},
		{
			name:   "egress-ru-paraphrase",
			src:    `package tools; func f() string { return "сервис метаданных 169.254.169.254/32 и UDP 67 до шлюза подсети" }`,
			wantID: "sg-no-egress-ru",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, "internal/tools/fake.go", tc.src, 0)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			hits := scanFileForNetworkWarningLiterals(fset, "internal/tools/fake.go", f)
			found := false
			for _, h := range hits {
				if h.pattern.id == tc.wantID {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("scanner missed %s in %s; got hits %+v", tc.wantID, tc.src, hits)
			}
		})
	}
}

// TestNetworkWarningTemplates_DetectorAllowsBareConstants verifies that moving
// non-warning constants such as metadataIP ("169.254.169.254") outside
// internal/provision/sgcheck.go does not trigger a false positive.
func TestNetworkWarningTemplates_DetectorAllowsBareConstants(t *testing.T) {
	cases := []struct {
		name string
		src  string
	}{
		{
			name: "metadata-ip-var",
			src:  `package netcheck; import "net/netip"; var metadataIP = netip.MustParseAddr("169.254.169.254")`,
		},
		{
			name: "metadata-cidr-const",
			src:  `package netcheck; const metadataCIDR = "169.254.169.254/32"`,
		},
		{
			name: "bare-udp-67",
			src:  `package netcheck; const dhcpRule = "UDP 67"`,
		},
		{
			name: "sg-allows-tcp-22-en",
			src:  `package netcheck; import "fmt"; func f(name string) string { return fmt.Sprintf("security group %s allows TCP 22", name) }`,
		},
		{
			name: "sg-allows-tcp-22-ru",
			src:  `package netcheck; import "fmt"; func f(name string) string { return fmt.Sprintf("группа безопасности %s разрешает TCP 22", name) }`,
		},
		{
			name: "subnet-uses-dns-en",
			src:  `package netcheck; import "fmt"; func f(name string) string { return fmt.Sprintf("subnet %s uses DNS", name) }`,
		},
		{
			name: "sg-allows-udp-67-en",
			src:  `package netcheck; import "fmt"; func f(name string) string { return fmt.Sprintf("security group %s allows UDP 67", name) }`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, "internal/netcheck/constants.go", tc.src, 0)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if hits := scanFileForNetworkWarningLiterals(fset, "internal/netcheck/constants.go", f); len(hits) != 0 {
				t.Errorf("unexpected false positive on %s: %+v", tc.src, hits)
			}
		})
	}
}

// TestNetworkWarningTemplates_RejectsDuplicatesInSource verifies that a second
// copy of a warning template inside internal/provision/sgcheck.go itself — in
// another function/method (such as GroupGaps.Warnings), at package level, or as
// a duplicate literal inside the owning formatter — is caught.
func TestNetworkWarningTemplates_RejectsDuplicatesInSource(t *testing.T) {
	t.Run("duplicate-in-GroupGaps-Warnings", func(t *testing.T) {
		src := `package provision
type GroupGaps struct{}
func GroupNoSSHWarning(name string) string {
	return "security group %s has no ingress rule for TCP 22: SSH to the VM will not come up."
}
func (g GroupGaps) Warnings(name string) []string {
	return []string{
		"security group %s has no ingress rule for TCP 22: SSH to the VM will not come up.",
		"в группе безопасности %s нет входящего правила для TCP 22: SSH к ВМ не поднимется.",
	}
}`
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, networkWarningsSource, src, 0)
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		sourceSeen, bad := classifyNetworkWarningHits(scanFileForNetworkWarningLiterals(fset, networkWarningsSource, f))
		if sourceSeen["sg-no-ssh-en"] != 1 {
			t.Fatalf("sourceSeen[sg-no-ssh-en] = %d, want 1", sourceSeen["sg-no-ssh-en"])
		}
		if len(bad) != 2 {
			t.Fatalf("expected 2 disallowed hits in GroupGaps.Warnings, got %d: %v", len(bad), bad)
		}
	})

	t.Run("duplicate-inside-owner-func", func(t *testing.T) {
		src := `package provision
func GroupNoSSHWarning(name string) string {
	_ = "security group %s has no ingress rule for TCP 22: SSH to the VM will not come up."
	return "security group %s has no ingress rule for TCP 22: SSH to the VM will not come up."
}`
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, networkWarningsSource, src, 0)
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		sourceSeen, bad := classifyNetworkWarningHits(scanFileForNetworkWarningLiterals(fset, networkWarningsSource, f))
		if len(bad) != 0 {
			t.Fatalf("unexpected bad hits: %v", bad)
		}
		if sourceSeen["sg-no-ssh-en"] != 2 {
			t.Fatalf("sourceSeen[sg-no-ssh-en] = %d, want 2 (caught by n > 1 check)", sourceSeen["sg-no-ssh-en"])
		}
	})

	t.Run("copy-at-package-level", func(t *testing.T) {
		src := `package provision
const dup = "security group %s has no ingress rule for TCP 22: SSH to the VM will not come up."`
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, networkWarningsSource, src, 0)
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		_, bad := classifyNetworkWarningHits(scanFileForNetworkWarningLiterals(fset, networkWarningsSource, f))
		if len(bad) != 1 {
			t.Fatalf("expected 1 disallowed package-level hit, got %d: %v", len(bad), bad)
		}
	})
}
