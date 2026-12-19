// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

const (
	cardsDir  = repoRoot + "/docs/agent-cards"
	cardsHint = "go test ./internal/cli -run TestGroupCardsDoc -update-docs"
)

// #515, option A, layer B: docs/agent-cards/<group>.md is the card 'evo agent
// skill --group <group>' prints, for every group and nothing else, as
// docs/agent-skill.md is the rules (the copies a person reads in the
// repository; the binary is the source).
func TestGroupCardsDoc(t *testing.T) {
	want := map[string]string{}
	for _, g := range tools.Groups() {
		card, _ := tools.GroupCard(g)
		want[g+".md"] = card
	}
	historyPath := filepath.Join(repoRoot, "internal", "tools", "tools_history.go")
	for _, msg := range validateAuthCardCheckResults(want["auth.md"], historyPath) {
		t.Error(msg)
	}
	if *updateDocs {
		_ = os.RemoveAll(cardsDir)
		if err := os.MkdirAll(cardsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		for name, card := range want {
			if err := os.WriteFile(filepath.Join(cardsDir, name), []byte(card), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return
	}
	entries, err := os.ReadDir(cardsDir)
	if err != nil {
		t.Fatalf("%v; generate them: %s", err, cardsHint)
	}
	for _, e := range entries {
		if _, ok := want[e.Name()]; !ok {
			t.Errorf("docs/agent-cards/%s: no group of that name; regenerate: %s", e.Name(), cardsHint)
		}
	}
	for name, card := range want {
		got, err := os.ReadFile(filepath.Join(cardsDir, name))
		got = bytes.ReplaceAll(got, []byte("\r\n"), []byte("\n"))
		if err != nil || string(got) != card {
			t.Errorf("docs/agent-cards/%s differs from 'evo agent skill --group'; regenerate: %s", name, cardsHint)
		}
	}
}

var (
	checkResultTaggedRe = regexp.MustCompile("`check_result:\\s*([a-z0-9_]+)`")
	backtickIdentRe     = regexp.MustCompile("`([a-z0-9_]+)`")
	parentheticalRe     = regexp.MustCompile(`\([^)]*\)`)
)

// validateAuthCardCheckResults compares the check_result values produced by
// internal/tools/tools_history.go (check* constants and string literals
// assigned in checkLive) with the values listed in the auth group card.
func validateAuthCardCheckResults(card, historyPath string) []string {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, historyPath, nil, 0)
	if err != nil {
		return []string{fmt.Sprintf("parse %s: %v", historyPath, err)}
	}

	consts := map[string]string{}
	for _, decl := range file.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, ident := range vs.Names {
				if !strings.HasPrefix(ident.Name, "check") || i >= len(vs.Values) {
					continue
				}
				lit, ok := vs.Values[i].(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					continue
				}
				val, err := strconv.Unquote(lit.Value)
				if err != nil {
					return []string{fmt.Sprintf("%s: unquote %s: %v", historyPath, ident.Name, err)}
				}
				consts[ident.Name] = val
			}
		}
	}
	if consts["checkThere"] == "" {
		return []string{fmt.Sprintf("%s: missing checkThere string constant", historyPath)}
	}

	requiredValues := map[string]bool{}
	producedValues := map[string]bool{}
	for name, val := range consts {
		if val == "" {
			continue
		}
		// checkGone is omitted from live and counted in checked.gone.
		if name == "checkGone" {
			continue
		}
		producedValues[val] = true
		// checkNotSeen is returned in live[].check_result and reported via would_close;
		// the card must document would_close and may also list not_seen explicitly,
		// without requiring a product card.go text change here.
		if name == "checkNotSeen" {
			continue
		}
		requiredValues[val] = true
	}

	liveLiterals := map[string]bool{}
	foundCheckLive := false
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name == nil || fn.Name.Name != "checkLive" || fn.Body == nil {
			continue
		}
		foundCheckLive = true
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			assign, ok := n.(*ast.AssignStmt)
			if !ok {
				return true
			}
			for i, lhs := range assign.Lhs {
				if !isCheckResultTarget(lhs) || i >= len(assign.Rhs) {
					continue
				}
				collectCheckResultLiterals(assign.Rhs[i], liveLiterals)
			}
			return true
		})
	}
	if !foundCheckLive {
		return []string{fmt.Sprintf("%s: missing checkLive function", historyPath)}
	}
	for v := range liveLiterals {
		requiredValues[v] = true
		producedValues[v] = true
	}

	var errs []string
	if !requiredValues["cleanup_unconfirmed"] {
		errs = append(errs, fmt.Sprintf("%s: check_result values must include cleanup_unconfirmed", filepath.Base(historyPath)))
	}

	var checkLine string
	for _, line := range strings.Split(card, "\n") {
		if strings.Contains(line, "`history` with `check`") {
			checkLine = line
			break
		}
	}
	if checkLine == "" {
		return append(errs, "auth card: missing `history` with `check` note")
	}
	if _, ok := consts["checkNotSeen"]; ok && !strings.Contains(checkLine, "`would_close`") {
		errs = append(errs, "auth card: missing `would_close` for checkNotSeen")
	}
	if _, ok := consts["checkGone"]; ok && !strings.Contains(checkLine, "`checked.gone`") {
		errs = append(errs, "auth card: missing `checked.gone` for checkGone")
	}

	docValues := map[string]bool{}
	for _, m := range checkResultTaggedRe.FindAllStringSubmatch(checkLine, -1) {
		docValues[m[1]] = true
	}
	_, tail, ok := strings.Cut(checkLine, "Other values:")
	if !ok {
		errs = append(errs, "auth card: missing 'Other values:' list in `history` with `check` note")
	} else {
		stripped := parentheticalRe.ReplaceAllString(tail, "")
		for _, m := range backtickIdentRe.FindAllStringSubmatch(stripped, -1) {
			docValues[m[1]] = true
		}
	}

	var requiredList []string
	for v := range requiredValues {
		requiredList = append(requiredList, v)
	}
	sort.Strings(requiredList)
	for _, v := range requiredList {
		if !docValues[v] {
			errs = append(errs, fmt.Sprintf("auth card: missing check_result value %q from %s", v, filepath.Base(historyPath)))
		}
	}

	var docList []string
	for v := range docValues {
		docList = append(docList, v)
	}
	sort.Strings(docList)
	for _, v := range docList {
		if !producedValues[v] {
			errs = append(errs, fmt.Sprintf("auth card: documented check_result value %q is not produced by %s", v, filepath.Base(historyPath)))
		}
	}
	return errs
}

func isCheckResultTarget(expr ast.Expr) bool {
	if id, ok := expr.(*ast.Ident); ok && id.Name == "why" {
		return true
	}
	if idx, ok := expr.(*ast.IndexExpr); ok {
		if id, ok := idx.X.(*ast.Ident); ok && id.Name == "results" {
			return true
		}
	}
	return false
}

func collectCheckResultLiterals(expr ast.Expr, out map[string]bool) {
	switch e := expr.(type) {
	case *ast.BasicLit:
		if e.Kind == token.STRING {
			if val, err := strconv.Unquote(e.Value); err == nil && val != "" {
				out[val] = true
			}
		}
	case *ast.IndexExpr:
		collectCheckResultLiterals(e.X, out)
	case *ast.CompositeLit:
		for _, elt := range e.Elts {
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				collectCheckResultLiterals(kv.Value, out)
			} else {
				collectCheckResultLiterals(elt, out)
			}
		}
	}
}

func findHistoryCheckConstLiteral(src []byte, constName string) (val string, start, end int, err error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "tools_history.go", src, 0)
	if err != nil {
		return "", 0, 0, err
	}
	for _, decl := range file.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, ident := range vs.Names {
				if ident.Name != constName || i >= len(vs.Values) {
					continue
				}
				lit, ok := vs.Values[i].(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					return "", 0, 0, fmt.Errorf("%s is not a string literal", constName)
				}
				v, err := strconv.Unquote(lit.Value)
				if err != nil {
					return "", 0, 0, err
				}
				return v, fset.Position(lit.Pos()).Offset, fset.Position(lit.End()).Offset, nil
			}
		}
	}
	return "", 0, 0, fmt.Errorf("%s constant not found", constName)
}

func TestGroupCardsDoc_CheckResultSync(t *testing.T) {
	historyBytes := mustReadRepo(t, "internal/tools/tools_history.go")
	historyPath := filepath.Join(repoRoot, "internal", "tools", "tools_history.go")
	authCard, ok := tools.GroupCard("auth")
	if !ok {
		t.Fatal("missing auth card")
	}

	origThere, start, end, err := findHistoryCheckConstLiteral(historyBytes, "checkThere")
	if err != nil {
		t.Fatal(err)
	}
	mutatedVal := origThere + "_mutated"
	mutatedHistory := string(historyBytes[:start]) + strconv.Quote(mutatedVal) + string(historyBytes[end:])
	mutatedPath := filepath.Join(t.TempDir(), "tools_history.go")
	writeFile(t, mutatedPath, mutatedHistory)

	if errs := validateAuthCardCheckResults(authCard, mutatedPath); len(errs) == 0 {
		t.Fatal("expected mismatch when checkThere changes without updating the auth card")
	}

	syncedCard := strings.Replace(authCard, "`"+origThere+"`", "`"+mutatedVal+"`", 1)
	if syncedCard == authCard {
		t.Fatalf("auth card does not contain `%s`", origThere)
	}
	if errs := validateAuthCardCheckResults(syncedCard, mutatedPath); len(errs) != 0 {
		t.Fatalf("expected synced card to pass, got:\n%s", strings.Join(errs, "\n"))
	}

	notSeenVal, _, _, err := findHistoryCheckConstLiteral(historyBytes, "checkNotSeen")
	if err != nil {
		t.Fatal(err)
	}
	withNotSeen := strings.Replace(authCard, "Other values: ", "Other values: `"+notSeenVal+"`, ", 1)
	if errs := validateAuthCardCheckResults(withNotSeen, historyPath); len(errs) != 0 {
		t.Fatalf("expected card listing valid %q value to pass, got:\n%s", notSeenVal, strings.Join(errs, "\n"))
	}

	withBogus := strings.Replace(authCard, "Other values: ", "Other values: `not_a_real_result`, ", 1)
	if errs := validateAuthCardCheckResults(withBogus, historyPath); len(errs) == 0 {
		t.Fatal("expected failure when auth card documents an unknown check_result value")
	}

	withoutUnconfirmed := strings.Replace(authCard, "`check_result: cleanup_unconfirmed`", "`check_result: removed`", 1)
	if errs := validateAuthCardCheckResults(withoutUnconfirmed, historyPath); len(errs) == 0 {
		t.Fatal("expected failure when cleanup_unconfirmed is missing from the auth card")
	}
}

// 'evo agent skill --group <g>' prints the card of a group; --json wraps it
// as the rules; a group that is not there is USAGE with the groups.
func TestAgentSkill_GroupPrintsTheCard(t *testing.T) {
	card, _ := tools.GroupCard("pg")
	if code, stdout, stderr := runCLI(t, "", "agent", "skill", "--group", "pg"); code != 0 || stdout != card {
		t.Errorf("exit %d: %s%s", code, stdout, stderr)
	}
	var doc struct{ Skill string }
	code, stdout, _ := runCLI(t, "", "agent", "skill", "--group", "pg", "--json")
	if err := json.Unmarshal([]byte(stdout), &doc); err != nil || code != 0 || doc.Skill != card {
		t.Errorf("--json: exit %d, %v", code, err)
	}
	code, stdout, stderr := runCLI(t, "", "agent", "skill", "--group", "nope")
	if code != clerrors.ExitGeneral || !strings.Contains(stdout+stderr, "pg") {
		t.Errorf("unknown group: exit %d: %s%s", code, stdout, stderr)
	}
}

// 'evo agent setup --skill' for a client whose rules are a skill of their
// own writes the cards of the groups the agent sees next to SKILL.md, and
// the rules say where they are (progressive disclosure: the rules always,
// a card when the task needs its group).
func TestAgentSetup_SkillWritesTheCardsOfTheToolsets(t *testing.T) {
	setupAgent(t)
	if code, _, stderr := runCLI(t, "", "agent", "setup", "--client", "claude-code", "--skill", "--toolsets", "pg,vpc", "--yes"); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	dir := filepath.Join(".claude", "skills", "evo", "cards")
	for _, g := range []string{"pg", "vpc"} {
		card, _ := tools.GroupCard(g)
		if got := string(fileBytes(t, filepath.Join(dir, g+".md"))); got != card {
			t.Errorf("cards/%s.md is not the card:\n%s", g, got)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "k8s.md")); err == nil {
		t.Error("cards/k8s.md written for a group the agent does not see")
	}
	if skill := string(fileBytes(t, filepath.Join(".claude", "skills", "evo", "SKILL.md"))); !strings.Contains(skill, "evo agent skill --group") {
		t.Error("the rules do not say where the cards are")
	}
}

func TestGroupCards_TerminalCommandsMatchCLISpec(t *testing.T) {
	registry := tools.New(nil)
	for _, group := range tools.Groups() {
		card, ok := tools.GroupCard(group)
		if !ok {
			t.Fatal(group)
		}
		for _, tool := range registry.Tools() {
			if tool.Group != group {
				continue
			}
			command := toolCommandPath(tool)
			row := "| `" + tool.Name + "` | `" + command + "` |"
			if command == "" || !strings.Contains(card, row) {
				t.Errorf("%s: want %s", group, row)
			}
		}
	}
}
