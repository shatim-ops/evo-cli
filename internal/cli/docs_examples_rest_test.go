// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"unicode"

	"github.com/spf13/cobra"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/mcp"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

// toolCountClaim finds a tool count stated in prose: a number in front of
// the word "инструмент", with the word that marks it as a round figure,
// or the aside "(их более N)".
var toolCountClaim = regexp.MustCompile(`(более чем |более |около )?(\d+) инструмент|их более (\d+)\)`)

// modelToolLimit is a figure about tools that is not a count of the
// registry: the limit of a client (VS Code with GitHub Copilot).
const modelToolLimit = 128

// listSizeClaims find, in docs/mcp.md, the size of tools/list in KB next
// to each mode of the server it is stated for.
var listSizeClaims = map[string][]*regexp.Regexp{
	"all": {
		regexp.MustCompile(`Это около (\d+) КБ`),
		regexp.MustCompile(`без него — более \d+, ~(\d+) КБ`),
	},
	"--read-only": {
		regexp.MustCompile(`остаётся около \d+ инструментов \(~(\d+) КБ\)`),
		regexp.MustCompile(`` + "`--read-only`" + ` — около \d+, ~(\d+) КБ схем`),
	},
	"--toolsets deploy,vm,vpc":                 {regexp.MustCompile(`# около \d+ инструментов, ~(\d+) КБ`)},
	"--read-only --toolsets vm,vpc,disk,image": {regexp.MustCompile(`\d+ инструментов на чтение, ~(\d+) КБ`)},
}

// listSizeTolerance is how far a size in the docs may be from the size
// measured, as a share of the measured one: the docs state a round number
// of KB, and a tool is about 0.8 KB, so a pull request that adds one does
// not edit them.
const listSizeTolerance = 0.10

// TestDocsExamples_Counts keeps the figures about tools in the hand-written
// docs true without pinning them to the registry size. The exact count
// lives in the generated docs (docs/tools.md, the parity inventory);
// README, docs/mcp.md and the dogfood protocol state:
//
//   - the whole registry and the slices that grow with every new tool —
//     as round figures: "более N" (the count rounded down to 50), "около N"
//     (to the nearest 10), so that a pull request which adds a tool edits
//     none of their lines; an exact count there fails;
//   - the read-only tools of vm,vpc,disk,image — exactly: the figure is
//     small, rounding it says less, and it changes only with a new read of
//     these four groups;
//   - the sizes of tools/list in KB — within listSizeTolerance of the size
//     measured here.
func TestDocsExamples_Counts(t *testing.T) {
	list := newRegistry().Tools()
	groups := map[string]int{}
	readOnly := 0
	readOnlySlice := 0
	for _, tl := range list {
		groups[tl.Group]++
		if tools.AlwaysNeedsConsent(tl) {
			continue
		}
		readOnly++
		switch tl.Group {
		case "vm", "vpc", "disk", "image":
			readOnlySlice++
		}
	}
	subset := groups["deploy"] + groups["vm"] + groups["vpc"]
	if got := len(tools.Groups()); got != len(groups) {
		t.Errorf("tools.Groups() lists %d names, the registry uses %d", got, len(groups))
	}

	nearest10 := func(n int) int { return (n + 5) / 10 * 10 }
	total := strconv.Itoa(len(list) / 50 * 50)
	about := map[string]bool{
		strconv.Itoa(nearest10(readOnly)): true,
		strconv.Itoa(nearest10(subset)):   true,
	}
	exactSlice := fmt.Sprintf("%d инструментов на чтение", readOnlySlice)

	flat := func(rel string) string {
		return strings.Join(strings.Fields(string(mustReadRepo(t, rel))), " ")
	}
	docs := map[string]string{}
	for _, rel := range []string{"README.md", "docs/mcp.md", "docs/internal/dogfood-protocol.md"} {
		text := flat(rel)
		docs[rel] = text
		sized := false
		for _, m := range toolCountClaim.FindAllStringSubmatchIndex(text, -1) {
			group := func(i int) string {
				if m[2*i] < 0 {
					return ""
				}
				return text[m[2*i]:m[2*i+1]]
			}
			claim, round, n, aside := group(0), group(1), group(2), group(3)
			switch {
			case aside != "" || strings.HasPrefix(round, "более"):
				if aside+n != total {
					t.Errorf("%s says %q; the binary has %d tools — «более %s»", rel, claim, len(list), total)
				}
				sized = true
			case round == "около ":
				if !about[n] {
					t.Errorf("%s says %q; the binary has %d tools without consent and %d in deploy,vm,vpc", rel, claim, readOnly, subset)
				}
			case n == strconv.Itoa(modelToolLimit):
			case round == "" && strings.HasPrefix(text[m[0]:], exactSlice):
			default:
				t.Errorf("%s states an exact tool count (%q): say «более N» or «около N» — the exact count is in docs/tools.md; the one exact figure is the %d read-only tools of vm,vpc,disk,image", rel, claim, readOnlySlice)
			}
		}
		if !sized {
			t.Errorf("%s no longer states the size of the registry («более %s»)", rel, total)
		}
	}

	// The sentences that explain --read-only and --toolsets keep their figure.
	mcpDoc, dog := docs["docs/mcp.md"], docs["docs/internal/dogfood-protocol.md"]
	for _, want := range []string{
		fmt.Sprintf("остаётся около %d инструмент", nearest10(readOnly)),
		fmt.Sprintf("# около %d инструмент", nearest10(subset)),
		exactSlice,
	} {
		if !strings.Contains(mcpDoc, want) {
			t.Errorf("docs/mcp.md no longer says %q", want)
		}
	}
	if want := fmt.Sprintf("агент видит около %d инструмент", nearest10(subset)); !strings.Contains(dog, want) {
		t.Errorf("docs/internal/dogfood-protocol.md no longer says %q", want)
	}

	// The sizes of tools/list, as a server in each mode answers it.
	measure := func(readOnly bool, toolsets ...string) float64 {
		s := mcp.New(nil, "test")
		if readOnly {
			s.SetReadOnly()
		}
		if len(toolsets) > 0 {
			if err := s.SetToolsets(toolsets); err != nil {
				t.Fatal(err)
			}
		}
		b, err := json.Marshal(s.ListTools())
		if err != nil {
			t.Fatal(err)
		}
		return float64(len(b)) / 1024
	}
	sizes := map[string]float64{
		"all":                      measure(false),
		"--read-only":              measure(true),
		"--toolsets deploy,vm,vpc": measure(false, "deploy", "vm", "vpc"),
		"--read-only --toolsets vm,vpc,disk,image": measure(true, "vm", "vpc", "disk", "image"),
	}
	for mode, claims := range listSizeClaims {
		for _, re := range claims {
			m := re.FindStringSubmatch(mcpDoc)
			if m == nil {
				t.Errorf("docs/mcp.md no longer states the size of tools/list of %q (%s)", mode, re)
				continue
			}
			stated, _ := strconv.ParseFloat(m[1], 64)
			if got := sizes[mode]; stated < got*(1-listSizeTolerance) || stated > got*(1+listSizeTolerance) {
				t.Errorf("docs/mcp.md says %q; tools/list of %q is %.1f KB — state it within %.0f%%", m[0], mode, got, listSizeTolerance*100)
			}
		}
	}
}

// TestDocsExamples_ExitCodes checks the reason names in docs/exit-codes.md
// against ExitCode, and that evo --help prints the same numeric codes.
func TestDocsExamples_ExitCodes(t *testing.T) {
	text := string(mustReadRepo(t, "docs/exit-codes.md"))
	rows := exitCodeRows(text)
	if len(rows) < 7 {
		t.Fatalf("parsed %d exit-code rows", len(rows))
	}
	help := clerrors.ExitCodesHelp()
	for _, row := range rows {
		if !strings.Contains(help, strconv.Itoa(row.code)) {
			t.Errorf("evo --help does not list exit code %d", row.code)
		}
		for _, reason := range row.reasons {
			// The cell also names env vars in backticks (MCP_BEARER_TOKEN).
			// Only symbolic error reasons are exit codes.
			if !clerrors.IsCode(reason) {
				continue
			}
			got := clerrors.ExitCode(clerrors.New(reason, "m", ""))
			if got != row.code {
				t.Errorf("docs: %s exits %d; binary exits %d", reason, row.code, got)
			}
		}
	}
	// The JSON shape in the same document: code is the exit code of reason.
	for _, body := range jsonBodies(text) {
		var wrap struct {
			Error struct {
				Code   int    `json:"code"`
				Reason string `json:"reason"`
			} `json:"error"`
		}
		if json.Unmarshal([]byte(body), &wrap) != nil || wrap.Error.Reason == "" {
			continue
		}
		if got := clerrors.ExitCode(clerrors.New(wrap.Error.Reason, "m", "")); got != wrap.Error.Code {
			t.Errorf("sample JSON: reason %s is exit %d, the sample says %d", wrap.Error.Reason, got, wrap.Error.Code)
		}
	}
}

type exitRow struct {
	code    int
	reasons []string
}

var reasonToken = regexp.MustCompile("`([A-Z][A-Z0-9_]+)`")

func exitCodeRows(text string) []exitRow {
	var out []exitRow
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "|") {
			continue
		}
		cols := strings.Split(line, "|")
		if len(cols) < 5 {
			continue
		}
		raw := strings.Trim(cols[1], " `")
		code, err := strconv.Atoi(raw)
		if err != nil {
			continue
		}
		var reasons []string
		for _, m := range reasonToken.FindAllStringSubmatch(cols[3], -1) {
			reasons = append(reasons, m[1])
		}
		out = append(out, exitRow{code: code, reasons: reasons})
	}
	return out
}

// TestDocsExamples_MCPConfig checks the Cursor and Claude Code MCP JSON:
// it parses, and an evo command's args are a real evo invocation.
func TestDocsExamples_MCPConfig(t *testing.T) {
	root := newRootCmd()
	root.InitDefaultHelpCmd()
	var n int
	for _, rel := range userDocs {
		text := string(mustReadRepo(t, rel))
		for _, body := range mcpJSONObjects(text) {
			n++
			if err := checkMCPJSON(root, body); err != nil {
				t.Errorf("%s: %s\n%s", rel, err, body)
			}
		}
		for _, args := range inlineMCPArgs(text) {
			n++
			if err := checkDocArgv(root, args, docInvocation{Fence: true}); err != nil {
				t.Errorf("%s: mcp args %v: %s", rel, args, err)
			}
		}
	}
	if n < 4 {
		t.Fatalf("only %d MCP configs parsed", n)
	}
}

// mcpJSONObjects returns every JSON object in the document that has an
// mcpServers field, fences and one-line prose alike. Brace matching stops
// at the object's end, so a trailing sentence is not part of the value.
func mcpJSONObjects(text string) []string {
	var out []string
	seen := map[string]bool{}
	rest := text
	for {
		i := strings.Index(rest, "mcpServers")
		if i < 0 {
			break
		}
		start := strings.LastIndex(rest[:i], "{")
		if start >= 0 {
			obj, ok := balancedObject(rest[start:])
			if ok && strings.Contains(obj, `"mcpServers"`) && !seen[obj] {
				seen[obj] = true
				out = append(out, obj)
			}
		}
		rest = rest[i+len("mcpServers"):]
	}
	return out
}

func balancedObject(s string) (string, bool) {
	depth := 0
	inStr, esc := false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inStr {
			if esc {
				esc = false
				continue
			}
			if c == '\\' {
				esc = true
				continue
			}
			if c == '"' {
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			inStr = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return s[:i+1], true
			}
		}
	}
	return "", false
}

func jsonBodies(text string) []string {
	var out []string
	rest := text
	for {
		i := strings.Index(rest, "```json")
		if i < 0 {
			break
		}
		rest = rest[i+7:]
		nl := strings.IndexByte(rest, '\n')
		if nl < 0 {
			break
		}
		rest = rest[nl+1:]
		end := strings.Index(rest, "```")
		if end < 0 {
			break
		}
		out = append(out, strings.TrimSpace(rest[:end]))
		rest = rest[end+3:]
	}
	// One-line configs live in prose and backticks.
	return append(out, regexp.MustCompile(`\{[^{}]*"mcpServers"\s*:\s*\{.*?\}\s*\}`).FindAllString(text, -1)...)
}

func inlineMCPArgs(text string) [][]string {
	var out [][]string
	for _, m := range regexp.MustCompile(`"args"\s*:\s*(\[[^]\n]*\])`).FindAllStringSubmatch(text, -1) {
		var args []string
		if json.Unmarshal([]byte(m[1]), &args) != nil {
			continue
		}
		out = append(out, args)
	}
	return out
}

func checkMCPJSON(root *cobra.Command, body string) error {
	if !json.Valid([]byte(body)) {
		return fmt.Errorf("invalid JSON")
	}
	var cfg struct {
		McpServers map[string]struct {
			Command string   `json:"command"`
			Args    []string `json:"args"`
			Type    string   `json:"type"`
			URL     string   `json:"url"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal([]byte(body), &cfg); err != nil {
		return err
	}
	srv, ok := cfg.McpServers["evo"]
	if !ok {
		return fmt.Errorf("mcpServers.evo is missing")
	}
	if srv.Command != "" && srv.Command != "evo" && srv.Command != "evo.exe" {
		return fmt.Errorf("command %q", srv.Command)
	}
	if srv.Command != "" {
		if err := checkDocArgv(root, srv.Args, docInvocation{Fence: true}); err != nil {
			return err
		}
	}
	if srv.URL != "" {
		u, err := url.Parse(srv.URL)
		if err != nil || u.Scheme == "" || u.Host == "" {
			return fmt.Errorf("url %q", srv.URL)
		}
	}
	if srv.Command == "" && srv.URL == "" {
		return fmt.Errorf("neither command nor url")
	}
	return nil
}

// TestDocsExamples_Links checks relative links and heading anchors between
// the user docs. Generated command pages are targets only.
func TestDocsExamples_Links(t *testing.T) {
	n, errs := validateDocLinks(repoRoot, userDocs)
	for _, msg := range errs {
		t.Error(msg)
	}
	if n < 20 {
		t.Fatalf("only %d relative links parsed", n)
	}
}

func validateDocLinks(root string, docs []string) (int, []string) {
	anchors := map[string]map[string]bool{}
	headingAnchors := func(rel string) map[string]bool {
		if a, ok := anchors[rel]; ok {
			return a
		}
		b, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			return nil
		}
		a := anchorSet(string(b))
		anchors[rel] = a
		return a
	}
	var n int
	var errs []string
	foundMigrationLink := false
	readmeChangelogLinks := 0
	for _, rel := range docs {
		b, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", rel, err))
			continue
		}
		text := string(b)
		for _, lnk := range markdownLinks(text) {
			if skipDocLink(lnk.raw) {
				continue
			}
			if !lnk.unusedDef {
				n++
			}
			target, frag := resolveDocLink(rel, lnk.raw)
			if !lnk.unusedDef && rel == "README.md" && lnk.label == "Миграция в CHANGELOG" {
				foundMigrationLink = true
				if target != "CHANGELOG.md" || frag != "миграция" {
					errs = append(errs, fmt.Sprintf("%s:%d: the 1.9.1 migration link must point to CHANGELOG.md#миграция, got %q", rel, lnk.line, lnk.raw))
				}
			}
			full := filepath.Join(root, target)
			st, err := os.Stat(full)
			if err != nil || st.IsDir() {
				errs = append(errs, fmt.Sprintf("%s:%d: %s does not resolve (%s)", rel, lnk.line, lnk.raw, target))
				continue
			}
			if rel == "README.md" && target == "CHANGELOG.md" {
				if !lnk.unusedDef {
					readmeChangelogLinks++
				}
				if frag == "" {
					errs = append(errs, fmt.Sprintf("%s:%d: link %q to CHANGELOG.md must include a heading anchor", rel, lnk.line, lnk.raw))
					continue
				}
			}
			if frag == "" {
				continue
			}
			if !strings.HasSuffix(target, ".md") {
				errs = append(errs, fmt.Sprintf("%s:%d: anchor on a non-markdown file %s", rel, lnk.line, lnk.raw))
				continue
			}
			if !headingAnchors(target)[frag] {
				errs = append(errs, fmt.Sprintf("%s:%d: no heading #%s in %s", rel, lnk.line, frag, target))
			}
		}
	}
	if !foundMigrationLink {
		errs = append(errs, "README.md: missing link to the 1.9.1 migration in CHANGELOG.md")
	}
	if readmeChangelogLinks == 0 {
		errs = append(errs, "README.md: missing links to CHANGELOG.md sections")
	}
	return n, errs
}

// TestDocsExamples_Links_ChangelogAnchors verifies that README links to
// CHANGELOG.md (both inline and reference-style) require an existing heading
// anchor and reject both missing and unknown anchors.
func TestDocsExamples_Links_ChangelogAnchors(t *testing.T) {
	changelog := "# Журнал изменений\n\n## [1.9.1] — 2026-11-27\n\n### Миграция\n\n## [1.9.0] — 2026-11-19\n\n### Миграция\n"
	cases := []struct {
		name      string
		readme    string
		wantError string
	}{
		{
			name:   "existing section passes",
			readme: "[Миграция в CHANGELOG](CHANGELOG.md#миграция)\n[CHANGELOG](CHANGELOG.md#миграция-1)\n",
		},
		{
			name:      "non-existent anchor fails",
			readme:    "[Миграция в CHANGELOG](CHANGELOG.md#миграция)\n[CHANGELOG](CHANGELOG.md#нет-такого-раздела)\n",
			wantError: "no heading #нет-такого-раздела in CHANGELOG.md",
		},
		{
			name:      "removed anchor fails",
			readme:    "[Миграция в CHANGELOG](CHANGELOG.md#миграция)\n[CHANGELOG](CHANGELOG.md)\n",
			wantError: `link "CHANGELOG.md" to CHANGELOG.md must include a heading anchor`,
		},
		{
			name:   "reference link existing section passes",
			readme: "[Миграция в CHANGELOG](CHANGELOG.md#миграция)\n[CHANGELOG][change-log]\n\n[change-log]: CHANGELOG.md#миграция-1\n",
		},
		{
			name:      "reference link non-existent anchor fails",
			readme:    "[Миграция в CHANGELOG](CHANGELOG.md#миграция)\n[CHANGELOG][change-log]\n\n[change-log]: CHANGELOG.md#нет-такого-раздела\n",
			wantError: "no heading #нет-такого-раздела in CHANGELOG.md",
		},
		{
			name:      "reference link removed anchor fails",
			readme:    "[Миграция в CHANGELOG](CHANGELOG.md#миграция)\n[CHANGELOG][change-log]\n\n[change-log]: CHANGELOG.md\n",
			wantError: `link "CHANGELOG.md" to CHANGELOG.md must include a heading anchor`,
		},
		{
			name:      "collapsed reference link non-existent anchor fails",
			readme:    "[Миграция в CHANGELOG](CHANGELOG.md#миграция)\n[CHANGELOG][]\n\n[changelog]: CHANGELOG.md#нет-такого-раздела\n",
			wantError: "no heading #нет-такого-раздела in CHANGELOG.md",
		},
		{
			name:      "shortcut reference link removed anchor fails",
			readme:    "[Миграция в CHANGELOG](CHANGELOG.md#миграция)\n[CHANGELOG]\n\n[changelog]: CHANGELOG.md\n",
			wantError: `link "CHANGELOG.md" to CHANGELOG.md must include a heading anchor`,
		},
		{
			name:      "multiline reference definition non-existent anchor fails",
			readme:    "[Миграция в CHANGELOG](CHANGELOG.md#миграция)\n[CHANGELOG][change-log]\n\n[change-log]:\n  CHANGELOG.md#нет-такого-раздела\n",
			wantError: "no heading #нет-такого-раздела in CHANGELOG.md",
		},
		{
			name:      "multiline reference definition removed anchor fails",
			readme:    "[Миграция в CHANGELOG](CHANGELOG.md#миграция)\n[CHANGELOG][change-log]\n\n[change-log]:\n  CHANGELOG.md\n",
			wantError: `link "CHANGELOG.md" to CHANGELOG.md must include a heading anchor`,
		},
		{
			name:   "multiline reference definition existing section passes",
			readme: "[Миграция в CHANGELOG](CHANGELOG.md#миграция)\n[CHANGELOG][change-log]\n\n[change-log]:\n  CHANGELOG.md#миграция-1\n",
		},
		{
			name:      "unused migration definition does not satisfy visible migration link",
			readme:    "[CHANGELOG](CHANGELOG.md#миграция-1)\n\n[Миграция в CHANGELOG]: CHANGELOG.md#миграция\n",
			wantError: "README.md: missing link to the 1.9.1 migration in CHANGELOG.md",
		},
		{
			name:   "used reference migration link passes",
			readme: "[Миграция в CHANGELOG][mig]\n[CHANGELOG](CHANGELOG.md#миграция-1)\n\n[mig]: CHANGELOG.md#миграция\n",
		},
		{
			name:      "html commented shortcut migration link with single-line definition fails",
			readme:    "<!-- [Миграция в CHANGELOG] -->\n[CHANGELOG](CHANGELOG.md#миграция-1)\n\n[Миграция в CHANGELOG]: CHANGELOG.md#миграция\n",
			wantError: "README.md: missing link to the 1.9.1 migration in CHANGELOG.md",
		},
		{
			name:      "multiline html commented reference migration link with multiline definition fails",
			readme:    "<!--\n[Миграция в CHANGELOG][mig]\n-->\n[CHANGELOG](CHANGELOG.md#миграция-1)\n\n[mig]:\n  CHANGELOG.md#миграция\n",
			wantError: "README.md: missing link to the 1.9.1 migration in CHANGELOG.md",
		},
		{
			name:      "inline code migration link with definition fails",
			readme:    "`[Миграция в CHANGELOG]`\n[CHANGELOG](CHANGELOG.md#миграция-1)\n\n[Миграция в CHANGELOG]: CHANGELOG.md#миграция\n",
			wantError: "README.md: missing link to the 1.9.1 migration in CHANGELOG.md",
		},
		{
			name:      "fenced code migration link with definition fails",
			readme:    "```markdown\n[Миграция в CHANGELOG][mig]\n```\n[CHANGELOG](CHANGELOG.md#миграция-1)\n\n[mig]: CHANGELOG.md#миграция\n",
			wantError: "README.md: missing link to the 1.9.1 migration in CHANGELOG.md",
		},
		{
			name:   "visible reference migration link with multiline definition passes",
			readme: "<!-- hidden comment -->\n[Миграция в CHANGELOG][mig]\n[CHANGELOG](CHANGELOG.md#миграция-1)\n\n[mig]:\n  CHANGELOG.md#миграция\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeFile(t, filepath.Join(dir, "CHANGELOG.md"), changelog)
			writeFile(t, filepath.Join(dir, "README.md"), tc.readme)
			_, errs := validateDocLinks(dir, []string{"README.md"})
			joined := strings.Join(errs, "\n")
			if tc.wantError == "" {
				if len(errs) != 0 {
					t.Fatalf("unexpected errors:\n%s", joined)
				}
				return
			}
			if !strings.Contains(joined, tc.wantError) {
				t.Fatalf("want error containing %q, got:\n%s", tc.wantError, joined)
			}
		})
	}
}

type docLink struct {
	label     string
	raw       string
	line      int
	unusedDef bool
}

type mdChunk struct {
	text      string
	startLine int
}

var (
	mdLink         = regexp.MustCompile(`\[([^\]\n]*)\]\(([^)\n]+)\)`)
	mdRefDef       = regexp.MustCompile(`(?m)^[ ]{0,3}\[([^\]\n]+)\]:[ \t]*(?:\n[ \t]*)?(?:<([^>\n]+)>|([^\s\n]+))`)
	mdRefLink      = regexp.MustCompile(`\[([^\]\n]*)\]\[([^\]\n]*)\]`)
	mdShortcutLink = regexp.MustCompile(`\[([^\]\n]+)\]`)
)

func normalizeRefLabel(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}

// maskNonLinkMarkdown blanks HTML comments (<!-- ... -->) and bracketed inline
// code spans while preserving newlines so link line numbers remain exact and
// commented-out or code-quoted Markdown is never treated as a visible link.
func maskNonLinkMarkdown(src string) string {
	var b strings.Builder
	b.Grow(len(src))
	mask := func(seg string) {
		for j := 0; j < len(seg); j++ {
			if seg[j] == '\n' {
				b.WriteByte('\n')
			} else {
				b.WriteByte(' ')
			}
		}
	}
	for i := 0; i < len(src); {
		if src[i] == '`' {
			k := 0
			for i+k < len(src) && src[i+k] == '`' {
				k++
			}
			closeStart := -1
			for j := i + k; j < len(src); {
				if src[j] != '`' {
					j++
					continue
				}
				run := 0
				for j+run < len(src) && src[j+run] == '`' {
					run++
				}
				if run == k {
					closeStart = j
					break
				}
				j += run
			}
			if closeStart >= 0 {
				end := closeStart + k
				seg := src[i:end]
				if strings.ContainsAny(seg, "[]()<>") {
					mask(seg)
				} else {
					b.WriteString(seg)
				}
				i = end
				continue
			}
			b.WriteString(src[i : i+k])
			i += k
			continue
		}
		if strings.HasPrefix(src[i:], "<!--") {
			end := len(src)
			if off := strings.Index(src[i+4:], "-->"); off >= 0 {
				end = i + 4 + off + 3
			}
			mask(src[i:end])
			i = end
			continue
		}
		b.WriteByte(src[i])
		i++
	}
	return b.String()
}

func markdownLinks(src string) []docLink {
	src = strings.ReplaceAll(src, "\r\n", "\n")
	var chunks []mdChunk
	line := 1
	for {
		i := strings.Index(src, "```")
		if i < 0 {
			chunks = append(chunks, mdChunk{text: src, startLine: line})
			break
		}
		chunks = append(chunks, mdChunk{text: src[:i], startLine: line})
		line += strings.Count(src[:i], "\n")
		src = src[i+3:]
		nl := strings.IndexByte(src, '\n')
		if nl < 0 {
			break
		}
		line++
		src = src[nl+1:]
		end := strings.Index(src, "```")
		if end < 0 {
			break
		}
		line += strings.Count(src[:end], "\n")
		src = src[end+3:]
	}

	for i := range chunks {
		chunks[i].text = maskNonLinkMarkdown(chunks[i].text)
	}

	defs := map[string]docLink{}
	var defKeys []string
	for _, ch := range chunks {
		for _, m := range mdRefDef.FindAllStringSubmatchIndex(ch.text, -1) {
			label := ch.text[m[2]:m[3]]
			key := normalizeRefLabel(label)
			if _, exists := defs[key]; exists {
				continue
			}
			var raw string
			if m[4] >= 0 {
				raw = ch.text[m[4]:m[5]]
			} else {
				raw = ch.text[m[6]:m[7]]
			}
			defs[key] = docLink{
				label: label,
				raw:   strings.TrimSpace(raw),
				line:  ch.startLine + strings.Count(ch.text[:m[0]], "\n"),
			}
			defKeys = append(defKeys, key)
		}
	}

	var out []docLink
	used := map[string]bool{}
	for _, ch := range chunks {
		out = append(out, linksIn(ch.text, ch.startLine, defs, used)...)
	}
	for _, key := range defKeys {
		if !used[key] {
			d := defs[key]
			d.unusedDef = true
			out = append(out, d)
		}
	}
	return out
}

func linksIn(src string, start int, defs map[string]docLink, used map[string]bool) []docLink {
	type span struct{ start, end int }
	var covered []span
	overlaps := func(a, b int) bool {
		for _, s := range covered {
			if a < s.end && b > s.start {
				return true
			}
		}
		return false
	}

	for _, m := range mdRefDef.FindAllStringSubmatchIndex(src, -1) {
		covered = append(covered, span{m[0], m[1]})
	}

	var out []docLink
	for _, m := range mdLink.FindAllStringSubmatchIndex(src, -1) {
		covered = append(covered, span{m[0], m[1]})
		out = append(out, docLink{
			label: src[m[2]:m[3]],
			raw:   strings.TrimSpace(src[m[4]:m[5]]),
			line:  start + strings.Count(src[:m[0]], "\n"),
		})
	}
	if len(defs) == 0 {
		return out
	}

	for _, m := range mdRefLink.FindAllStringSubmatchIndex(src, -1) {
		if overlaps(m[0], m[1]) {
			continue
		}
		label := src[m[2]:m[3]]
		ref := src[m[4]:m[5]]
		if ref == "" {
			ref = label
		}
		key := normalizeRefLabel(ref)
		def, ok := defs[key]
		if !ok {
			continue
		}
		covered = append(covered, span{m[0], m[1]})
		used[key] = true
		out = append(out, docLink{
			label: label,
			raw:   def.raw,
			line:  start + strings.Count(src[:m[0]], "\n"),
		})
	}

	for _, m := range mdShortcutLink.FindAllStringSubmatchIndex(src, -1) {
		if overlaps(m[0], m[1]) {
			continue
		}
		if m[1] < len(src) && (src[m[1]] == '(' || src[m[1]] == '[' || src[m[1]] == ':') {
			continue
		}
		label := src[m[2]:m[3]]
		key := normalizeRefLabel(label)
		def, ok := defs[key]
		if !ok {
			continue
		}
		used[key] = true
		out = append(out, docLink{
			label: label,
			raw:   def.raw,
			line:  start + strings.Count(src[:m[0]], "\n"),
		})
	}
	return out
}

func skipDocLink(raw string) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return true
	}
	lower := strings.ToLower(raw)
	return strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") ||
		strings.HasPrefix(lower, "mailto:") || strings.HasPrefix(lower, "irc:")
}

func resolveDocLink(from, raw string) (path, frag string) {
	raw = strings.TrimSpace(raw)
	if i := strings.IndexAny(raw, " \t"); i >= 0 {
		raw = raw[:i]
	}
	pathPart, frag, _ := strings.Cut(raw, "#")
	frag = strings.TrimSpace(frag)
	if pathPart == "" {
		return from, frag
	}
	dir := filepath.Dir(from)
	if dir == "." {
		dir = ""
	}
	joined := filepath.Clean(filepath.Join(dir, pathPart))
	return joined, frag
}

func anchorSet(src string) map[string]bool {
	seen := map[string]int{}
	out := map[string]bool{}
	for _, h := range atxHeadings(src) {
		base := githubAnchor(h)
		n := seen[base]
		seen[base]++
		slug := base
		if n > 0 {
			slug = fmt.Sprintf("%s-%d", base, n)
		}
		out[slug] = true
	}
	return out
}

func atxHeadings(src string) []string {
	var out []string
	inFence := false
	for _, line := range strings.Split(src, "\n") {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "```") {
			inFence = !inFence
			continue
		}
		if inFence || !strings.HasPrefix(trim, "#") {
			continue
		}
		i := 0
		for i < len(trim) && trim[i] == '#' {
			i++
		}
		if i == 0 || i > 6 || i == len(trim) || trim[i] != ' ' {
			continue
		}
		text := strings.TrimSpace(trim[i:])
		text = strings.TrimRight(text, "#")
		text = strings.TrimSpace(text)
		if text != "" {
			out = append(out, text)
		}
	}
	return out
}

// githubAnchor is the slug GitHub gives an ATX heading: lowercase, no
// punctuation, spaces become one hyphen. Hyphens already in the heading
// stay, so "чтение --read-only" is "чтение---read-only".
func githubAnchor(h string) string {
	h = strings.ReplaceAll(h, "`", "")
	h = strings.ReplaceAll(h, "**", "")
	h = strings.ReplaceAll(h, "__", "")
	var b strings.Builder
	space := false
	for _, r := range strings.ToLower(strings.TrimSpace(h)) {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_':
			if space && b.Len() > 0 {
				b.WriteByte('-')
				space = false
			}
			b.WriteRune(r)
		case unicode.IsSpace(r):
			space = true
		default:
			// punctuation is dropped and does not become a hyphen
		}
	}
	return b.String()
}

// TestDocsExamples_Offline runs the commands the docs describe as usable
// without the cloud and checks the exit codes the docs name.
func TestDocsExamples_Offline(t *testing.T) {
	out, errOut, code := execOffline(t, "version")
	if code != 0 || !strings.Contains(out+errOut, "evo") {
		t.Fatalf("evo version: exit %d\n%s%s", code, out, errOut)
	}
	_, _, code = execOffline(t, "completion", "bash")
	if code != 0 {
		t.Fatalf("evo completion bash: exit %d", code)
	}
	out, errOut, code = execOffline(t, "mcp", "--help")
	if code != 0 || !strings.Contains(out, "--read-only") || !strings.Contains(out, "--toolsets") {
		t.Fatalf("evo mcp --help: exit %d\n%s%s", code, out, errOut)
	}
	// docs/mcp.md: an unknown group is exit 1, and --read-only does not
	// combine with --allow-secret-export (exit 1).
	_, _, code = execOffline(t, "mcp", "--toolsets", "not-a-group")
	if code != clerrors.ExitGeneral {
		t.Errorf("unknown --toolsets group: exit %d, docs say 1", code)
	}
	_, _, code = execOffline(t, "mcp", "--read-only", "--allow-secret-export")
	if code != clerrors.ExitGeneral {
		t.Errorf("--read-only with --allow-secret-export: exit %d, docs say 1", code)
	}
	_, _, code = execOffline(t, "no-such-command")
	if code != clerrors.ExitGeneral {
		t.Errorf("unknown command: exit %d, docs say 1", code)
	}
	help, _, code := execOffline(t, "--help")
	if code != 0 {
		t.Fatalf("evo --help: exit %d", code)
	}
	for _, want := range []string{"0", "1", "2", "3", "4", "5", "130"} {
		if !strings.Contains(help, want) {
			t.Errorf("evo --help does not mention exit code %s", want)
		}
	}
}

func execOffline(t *testing.T, args ...string) (string, string, int) {
	t.Helper()
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("HOME", dir)
	t.Setenv("CLOUDRU_CONFIG_DIR", dir)
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:9")
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:9")
	t.Setenv("ALL_PROXY", "")
	t.Setenv("NO_PROXY", "")
	t.Setenv("CLOUDRU_KEY_ID", "00000000000000000000000000000000")
	t.Setenv("CLOUDRU_SECRET", "fake-secret")
	t.Setenv("CLOUDRU_API_KEY", "")
	t.Setenv("CLOUDRU_PROJECT_ID", "00000000-0000-0000-0000-000000000000")
	// The completion command closes over stdout at the moment the command
	// tree is built, so the pipe has to be in place before newRootCmd.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = w
	var leaked bytes.Buffer
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(&leaked, r)
		close(done)
	}()
	root := newRootCmd()
	root.SetArgs(args)
	var out, errOut strings.Builder
	root.SetOut(&out)
	root.SetErr(&errOut)
	_, runErr := root.ExecuteContextC(context.Background())
	os.Stdout = old
	_ = w.Close()
	<-done
	_ = r.Close()
	if runErr != nil {
		errOut.WriteString(runErr.Error())
	}
	out.Write(leaked.Bytes())
	return out.String(), errOut.String(), clerrors.ExitCode(runErr)
}

// TestDocsExamples_ImageNotInProjectPreview pins a 1.2 behaviour the user
// docs still describe as 1.1: an image the project cannot use is refused
// on the unconfirmed preview, and that preview reads the catalogue.
// docs/exit-codes.md and docs/mcp.md say the check happens only with
// confirmed=true and that the preview does not call the cloud.
func TestDocsExamples_ImageNotInProjectPreview(t *testing.T) {
	for _, tool := range []string{"provision", "deploy"} {
		t.Run(tool, func(t *testing.T) {
			cloud := withVMCreateCloud(t)
			cloud.hidden[imgID(1)] = true
			args := []string{"--json", "tools", "call", tool, "--arg", "image=" + imgID(1)}
			if tool == "provision" {
				args = append(args, "--arg", "name=web")
			} else {
				// deploy reads its compose file first (D48).
				compose := filepath.Join(t.TempDir(), "docker-compose.yml")
				writeFile(t, compose, "services:\n  web:\n    image: nginx\n    ports: [\"80:80\"]\n")
				t.Setenv("CLOUDRU_COMPOSE_FILE", compose)
			}
			out, errOut, code := execCLI(t, args...)
			body := out + errOut
			if code != clerrors.ExitNotFound || strings.Contains(body, "confirmation_required") || !strings.Contains(body, "NOT_FOUND") {
				t.Fatalf("unconfirmed %s: exit %d, want 4 NOT_FOUND before confirmation\n%s", tool, code, body)
			}
			noMutations(t, cloud)
		})
	}

	falseClaim := []struct{ file, phrase string }{
		{"docs/exit-codes.md", "превью в облако не ходит"},
		{"docs/mcp.md", "превью без подтверждения в облако не ходит"},
	}
	for _, c := range falseClaim {
		flat := strings.Join(strings.Fields(string(mustReadRepo(t, c.file))), " ")
		if strings.Contains(flat, c.phrase) {
			t.Errorf("%s still says %q, but an unconfirmed provision and deploy already exit 4 NOT_FOUND after reading the project catalogue", c.file, c.phrase)
		}
	}
}
