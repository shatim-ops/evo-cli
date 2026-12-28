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
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode"

	"github.com/spf13/cobra"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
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
	},
	"--http": {
		regexp.MustCompile(`без него — более \d+, ~(\d+) КБ`),
	},
	"--read-only": {
		regexp.MustCompile(`остаётся около \d+ инструментов \(~(\d+) КБ\)`),
	},
	"--http --read-only": {
		regexp.MustCompile(`` + "`--read-only`" + ` — около \d+, ~(\d+) КБ схем`),
	},
	"--toolsets deploy,vm,vpc":                 {regexp.MustCompile(`# около \d+ инструментов, ~(\d+) КБ`)},
	"--read-only --toolsets vm,vpc,disk,image": {regexp.MustCompile(`\d+ инструмент(?:а|ов)? на чтение, ~(\d+) КБ`)},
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
		switch {
		case tl.Group == "vm" || tl.Group == "vpc" || tl.Group == "disk" || tl.Group == "image" || tools.AlwaysListed(tl):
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
	exactSlice := fmt.Sprintf("%d %s на чтение", readOnlySlice, i18n.Plural(readOnlySlice, "инструмент", "инструмента", "инструментов"))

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
	measure := func(overHTTP, readOnly bool, toolsets ...string) float64 {
		s := mcp.New(nil, "test")
		if readOnly {
			s.SetReadOnly()
		}
		if len(toolsets) > 0 {
			if err := s.SetToolsets(toolsets); err != nil {
				t.Fatal(err)
			}
		}
		if overHTTP {
			// H18 changes both toolsets and agent_skill's schema.
			h := mcp.NewHTTPHandler(s, mcp.HTTPOptions{BearerToken: "docs-token"})
			defer h.Close()
			if readOnly {
				if want := fmt.Sprintf("`--read-only` — около %d,", nearest10(len(s.ListTools()))); !strings.Contains(mcpDoc, want) {
					t.Errorf("docs/mcp.md: missing HTTP count %q", want)
				}
			} else if want := fmt.Sprintf("без него — более %d,", len(s.ListTools())/50*50); !strings.Contains(mcpDoc, want) {
				t.Errorf("docs/mcp.md: missing HTTP count %q", want)
			}
		}
		b, err := json.Marshal(s.ListTools())
		if err != nil {
			t.Fatal(err)
		}
		return float64(len(b)) / 1024
	}
	sizes := map[string]float64{
		"all":                      measure(false, false),
		"--read-only":              measure(false, true),
		"--http":                   measure(true, false),
		"--http --read-only":       measure(true, true),
		"--toolsets deploy,vm,vpc": measure(false, false, "deploy", "vm", "vpc"),
		"--read-only --toolsets vm,vpc,disk,image": measure(false, true, "vm", "vpc", "disk", "image"),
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

	// Verify the documented read-only slice count against live tools/list on
	// both evo mcp transports (stdio and Streamable HTTP).
	newSliceServer := func() *mcp.Server {
		s := mcp.New(nil, "test")
		s.SetReadOnly()
		if err := s.SetToolsets([]string{"vm", "vpc", "disk", "image"}); err != nil {
			t.Fatal(err)
		}
		return s
	}
	stdioAns, stdioNames := roDecode(t, runStdio(t, newSliceServer(), roRequest("tools/list", map[string]any{})))
	if stdioAns.rpcErr != "" {
		t.Fatalf("stdio tools/list error: %s", stdioAns.rpcErr)
	}
	if len(stdioNames) != readOnlySlice {
		t.Errorf("stdio tools/list returned %d tools (%v), want %d", len(stdioNames), stdioNames, readOnlySlice)
	}
	for _, always := range []string{"agent_skill", "history"} {
		if !slices.Contains(stdioNames, always) {
			t.Errorf("stdio tools/list missing AlwaysListed tool %q: %v", always, stdioNames)
		}
	}

	h := mcp.NewHTTPHandler(newSliceServer(), mcp.HTTPOptions{BearerToken: "docs-token"})
	ts := httptest.NewServer(h)
	t.Cleanup(func() {
		h.Close()
		ts.Close()
	})
	req, err := http.NewRequest(http.MethodPost, ts.URL+"/mcp", bytes.NewReader(roRequest("tools/list", map[string]any{})))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer docs-token")
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	rawHTTP, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("HTTP tools/list status %d: %s", resp.StatusCode, string(rawHTTP))
	}
	httpAns, httpNames := roDecode(t, rawHTTP)
	if httpAns.rpcErr != "" {
		t.Fatalf("HTTP tools/list error: %s", httpAns.rpcErr)
	}
	if len(httpNames) != readOnlySlice || !slices.Equal(stdioNames, httpNames) {
		t.Errorf("HTTP tools/list returned %d tools (%v), want %d matching stdio (%v)", len(httpNames), httpNames, readOnlySlice, stdioNames)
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
	checkTarget := func(rel string, lnk docLink, countChangelog bool) {
		target, frag := resolveDocLink(rel, lnk.raw)
		full := filepath.Join(root, target)
		st, err := os.Stat(full)
		if err != nil || st.IsDir() {
			errs = append(errs, fmt.Sprintf("%s:%d: %s does not resolve (%s)", rel, lnk.line, lnk.raw, target))
			return
		}
		if rel == "README.md" && target == "CHANGELOG.md" {
			if countChangelog {
				readmeChangelogLinks++
			}
			if frag == "" {
				errs = append(errs, fmt.Sprintf("%s:%d: link %q to CHANGELOG.md must include a heading anchor", rel, lnk.line, lnk.raw))
				return
			}
		}
		if frag == "" {
			return
		}
		if !strings.HasSuffix(target, ".md") {
			errs = append(errs, fmt.Sprintf("%s:%d: anchor on a non-markdown file %s", rel, lnk.line, lnk.raw))
			return
		}
		if !headingAnchors(target)[frag] {
			errs = append(errs, fmt.Sprintf("%s:%d: no heading #%s in %s", rel, lnk.line, frag, target))
		}
	}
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
			n++
			target, frag := resolveDocLink(rel, lnk.raw)
			if rel == "README.md" && lnk.label == "Миграция в CHANGELOG" {
				foundMigrationLink = true
				if target != "CHANGELOG.md" || frag != "миграция" {
					errs = append(errs, fmt.Sprintf("%s:%d: the 1.9.1 migration link must point to CHANGELOG.md#миграция, got %q", rel, lnk.line, lnk.raw))
				}
			}
			checkTarget(rel, lnk, true)
		}
		for _, def := range markdownRefDefs(text) {
			if skipDocLink(def.raw) {
				continue
			}
			checkTarget(rel, def, false)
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

// TestDocsExamples_Links_ChangelogAnchors verifies that README inline links
// and reference link definitions targeting CHANGELOG.md require an existing
// heading anchor, reject missing or unknown anchors, and never satisfy the
// required inline migration link through a reference definition alone.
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
			name:      "escaped backticks around inline link with bad anchor fail",
			readme:    "[Миграция в CHANGELOG](CHANGELOG.md#миграция)\n\\` [Ссылка](CHANGELOG.md#раздел-аудита-отсутствует) \\`\n",
			wantError: "no heading #раздел-аудита-отсутствует in CHANGELOG.md",
		},
		{
			name:      "unused migration definition does not satisfy required inline migration link",
			readme:    "[CHANGELOG](CHANGELOG.md#миграция-1)\n\n[Миграция в CHANGELOG]: CHANGELOG.md#миграция\n",
			wantError: "README.md: missing link to the 1.9.1 migration in CHANGELOG.md",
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
			name:      "html comment spanning fenced block with migration reference fails",
			readme:    "<!--\n```text\nexample\n```\n[Миграция в CHANGELOG]\n-->\n[CHANGELOG](CHANGELOG.md#миграция-1)\n\n[Миграция в CHANGELOG]: CHANGELOG.md#миграция\n",
			wantError: "README.md: missing link to the 1.9.1 migration in CHANGELOG.md",
		},
		{
			name:      "inline code migration link with definition fails",
			readme:    "`[Миграция в CHANGELOG]`\n[CHANGELOG](CHANGELOG.md#миграция-1)\n\n[Миграция в CHANGELOG]: CHANGELOG.md#миграция\n",
			wantError: "README.md: missing link to the 1.9.1 migration in CHANGELOG.md",
		},
		{
			name:      "backtick fenced code migration link with definition fails",
			readme:    "```markdown\n[Миграция в CHANGELOG][mig]\n```\n[CHANGELOG](CHANGELOG.md#миграция-1)\n\n[mig]: CHANGELOG.md#миграция\n",
			wantError: "README.md: missing link to the 1.9.1 migration in CHANGELOG.md",
		},
		{
			name:      "tilde fenced code migration link with definition fails",
			readme:    "~~~text\n[Миграция в CHANGELOG]\n~~~\n[CHANGELOG](CHANGELOG.md#миграция-1)\n\n[Миграция в CHANGELOG]: CHANGELOG.md#миграция\n",
			wantError: "README.md: missing link to the 1.9.1 migration in CHANGELOG.md",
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

// TestDocsExamples_Links_MarkdownLinksIgnoresRefDefs verifies that markdownLinks
// returns only inline Markdown links so other callers (such as
// TestParity_ReadmeExceptionCount) do not treat a reference definition as a
// visible link.
func TestDocsExamples_Links_MarkdownLinksIgnoresRefDefs(t *testing.T) {
	const target = "docs/mcp.md#ответ-инструмента-и---json-команды"
	refOnly := "- Исключений семь.\n[Форматы ответов всех семи команд]: " + target + "\n"
	if got := markdownLinks(refOnly); len(got) != 0 {
		t.Fatalf("markdownLinks returned %d links for a reference definition only: %+v", len(got), got)
	}
	if got := markdownRefDefs(refOnly); len(got) != 1 || got[0].raw != target {
		t.Fatalf("markdownRefDefs = %+v, want single definition targeting %q", got, target)
	}
	inline := "- Исключений семь ([Форматы ответов всех семи команд](" + target + ")).\n"
	if got := markdownLinks(inline); len(got) != 1 || got[0].raw != target {
		t.Fatalf("markdownLinks = %+v, want single inline link targeting %q", got, target)
	}
}

type docLink struct {
	label string
	raw   string
	line  int
}

var (
	mdLink   = regexp.MustCompile(`\[([^\]\n]*)\]\(([^)\n]+)\)`)
	mdRefDef = regexp.MustCompile(`(?m)^[ ]{0,3}\[([^\]\n]+)\]:[ \t]*(?:\n[ \t]*)?(?:<([^>\n]+)>|([^\s\n]+))`)
)

func outsideFences(src string, visit func(chunk string, start int)) {
	src = strings.ReplaceAll(src, "\r\n", "\n")
	line := 1
	for {
		i := strings.Index(src, "```")
		if i < 0 {
			visit(src, line)
			break
		}
		visit(src[:i], line)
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
}

func markdownLinks(src string) []docLink {
	var out []docLink
	outsideFences(src, func(chunk string, start int) {
		out = append(out, linksIn(chunk, start)...)
	})
	return out
}

func markdownRefDefs(src string) []docLink {
	var out []docLink
	outsideFences(src, func(chunk string, start int) {
		out = append(out, refDefsIn(chunk, start)...)
	})
	return out
}

func linksIn(src string, start int) []docLink {
	var out []docLink
	for _, m := range mdLink.FindAllStringSubmatchIndex(src, -1) {
		out = append(out, docLink{
			label: src[m[2]:m[3]],
			raw:   strings.TrimSpace(src[m[4]:m[5]]),
			line:  start + strings.Count(src[:m[0]], "\n"),
		})
	}
	return out
}

func refDefsIn(src string, start int) []docLink {
	var out []docLink
	for _, m := range mdRefDef.FindAllStringSubmatchIndex(src, -1) {
		var raw string
		if m[4] >= 0 {
			raw = src[m[4]:m[5]]
		} else {
			raw = src[m[6]:m[7]]
		}
		out = append(out, docLink{
			label: src[m[2]:m[3]],
			raw:   strings.TrimSpace(raw),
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
