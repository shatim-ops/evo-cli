// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/mod/semver"
)

var (
	decisionRef = regexp.MustCompile(`\bD(\d{1,3})\b`)
	decisionRow = regexp.MustCompile(`(?m)^\| D(\d{1,3}) \|`)
)

// A decision cited in the documents or the code (D17, D19) has its row in
// DECISIONS.md: the plan, a CHANGELOG entry or a comment that names one
// the table lacks sends the next session to nothing (D17 was cited from
// 1.2.1 until #188 wrote it; process audit 1.2.1, PR 5). The audits keep
// the history as it was and are not checked.
func TestDocs_DecisionsCitedAreWritten(t *testing.T) {
	root := filepath.Join("..", "..")
	table, err := os.ReadFile(filepath.Join(root, "docs", "internal", "standalone", "DECISIONS.md"))
	if err != nil {
		t.Fatal(err)
	}
	written := map[string]bool{}
	for _, m := range decisionRow.FindAllStringSubmatch(string(table), -1) {
		written[m[1]] = true
	}
	if len(written) == 0 {
		t.Fatal("DECISIONS.md: no rows | Dn |")
	}
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, filepath.ToSlash(path))
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if rel == ".git" || rel == "docs/internal/audits" || d.Name() == "archive" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(rel, ".md") && !strings.HasSuffix(rel, ".go") {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for i, line := range strings.Split(string(b), "\n") {
			if !strings.Contains(line, "D") {
				continue
			}
			for _, m := range decisionRef.FindAllStringSubmatch(line, -1) {
				if !written[m[1]] {
					t.Errorf("%s:%d: D%s is cited, DECISIONS.md has no row | D%s |", rel, i+1, m[1], m[1])
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

var (
	reserveRow     = regexp.MustCompile(`(?m)^\| D(\d{1,3}) \| ([^|]*)\| \*\*Зарезервирован\*\*`)
	reserveVersion = regexp.MustCompile(`\((\d+\.\d+(?:\.\d+)?)\)`)
)

// releasedRow is the CHANGELOG heading that releases version v: a minor
// («1.3») is released by any of its tags, a patch («1.3.1») only by its
// own — a reserve for a patch of a released minor stays until that patch.
func releasedRow(v string) *regexp.Regexp {
	if strings.Count(v, ".") == 2 {
		return regexp.MustCompile(`(?m)^## \[` + regexp.QuoteMeta(v) + `\]`)
	}
	return regexp.MustCompile(`(?m)^## \[` + regexp.QuoteMeta(v) + `\.\d+\]`)
}

// reserveProblems checks the rows that hold an issued decision number
// until its PR writes the decision (CLAUDE.md §0, rule 4): a reserve names
// its version, gives way to the decision row instead of standing beside
// it, and does not outlive the release of its version.
func reserveProblems(table, changelog string) []string {
	rows := map[string]int{}
	for _, m := range decisionRow.FindAllStringSubmatch(table, -1) {
		rows[m[1]]++
	}
	var problems []string
	for _, m := range reserveRow.FindAllStringSubmatch(table, -1) {
		n := m[1]
		if rows[n] > 1 {
			problems = append(problems, fmt.Sprintf("D%s: reserve row beside the decision row — replace the reserve, do not add a second row", n))
		}
		v := reserveVersion.FindStringSubmatch(m[2])
		if v == nil {
			problems = append(problems, fmt.Sprintf("D%s: reserve row names no version, e.g. «(1.3)»", n))
			continue
		}
		if releasedRow(v[1]).MatchString(changelog) {
			problems = append(problems, fmt.Sprintf("D%s: still reserved, but CHANGELOG releases %s — write the decision or mark it «**Снят**»", n, v[1]))
		}
	}
	return problems
}

func TestDocs_DecisionReserves(t *testing.T) {
	root := filepath.Join("..", "..")
	table, err := os.ReadFile(filepath.Join(root, "docs", "internal", "standalone", "DECISIONS.md"))
	if err != nil {
		t.Fatal(err)
	}
	changelog, err := os.ReadFile(filepath.Join(root, "CHANGELOG.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range reserveProblems(string(table), string(changelog)) {
		t.Error("DECISIONS.md: " + p)
	}

	const reserve = "| D26 | Повторный delete (1.3) | **Зарезервирован** «1.3 — релизом»; решение пишет PR | правило 4 |\n"
	for _, c := range []struct {
		name, table, changelog string
		want                   int
	}{
		{"open version", reserve, "## [Не выпущено]\n## [1.2.3] — 2026-10-23\n", 0},
		{"rc is not a release", reserve, "## [Не выпущено]\n", 0},
		{"released version", reserve, "## [1.3.0] — 2026-11-01\n", 1},
		{"released patch", reserve, "## [1.3.1] — 2026-11-05\n", 1},
		{"patch reserve, minor released", "| D39 | Образ до вопроса (1.3.1) | **Зарезервирован** «1.3 — релизом» | правило 4 |\n", "## [Не выпущено]\n## [1.3.0] — 2026-10-24\n", 0},
		{"patch reserve, patch released", "| D39 | Образ до вопроса (1.3.1) | **Зарезервирован** «1.3 — релизом» | правило 4 |\n", "## [1.3.1] — 2026-11-05\n## [1.3.0] — 2026-10-24\n", 1},
		{"no version", "| D26 | Повторный delete | **Зарезервирован** «1.3 — релизом» | правило 4 |\n", "", 1},
		{"beside the decision", reserve + "| D26 | Повторный delete (1.3) | **Отказ не нужен** | … |\n", "", 1},
		{"written", "| D26 | Повторный delete (1.3) | **Отказ не нужен** | … |\n", "## [1.3.0] — 2026-11-01\n", 0},
		{"withdrawn", "| D26 | Повторный delete (1.3) | **Снят** | … |\n", "## [1.3.0] — 2026-11-01\n", 0},
	} {
		if got := reserveProblems(c.table, c.changelog); len(got) != c.want {
			t.Errorf("%s: %d problems %q, want %d", c.name, len(got), got, c.want)
		}
	}
}

var (
	migrationSection = regexp.MustCompile(`(?ms)^### Миграция\n(.*?)(?:^##+ |\z)`)
	migrationItem    = regexp.MustCompile(`(?m)^- `)
	itemTitle        = regexp.MustCompile(`\*\*([^*]+)\*\*`)
	decisionRowAny   = regexp.MustCompile(`(?m)^\| D(\d{1,3})\b[^|]*\|.*$`)
	stableHeading    = regexp.MustCompile(`(?m)^## \[(\d+)\.(\d+)\.\d+\]`)
	breakingWord     = regexp.MustCompile(`(?i)ломающ`)
)

// breakingDecisions are the numbers whose rows (any of them: D6, «D6
// (пересмотр)») say the change is breaking — «ломающее», not «не ломающее».
func breakingDecisions(table string) map[string]bool {
	out := map[string]bool{}
	for _, m := range decisionRowAny.FindAllStringSubmatch(table, -1) {
		row := strings.ToLower(m[0])
		for _, at := range breakingWord.FindAllStringIndex(row, -1) {
			if !strings.HasSuffix(row[:at[0]], "не ") {
				out[m[1]] = true
			}
		}
	}
	return out
}

// migrationItems are the items of the «Миграция» sections of text, each
// with its title (the first bold run, or its start).
func migrationItems(text string) map[string]string {
	out := map[string]string{}
	for _, sec := range migrationSection.FindAllStringSubmatch(text, -1) {
		for _, item := range migrationItem.Split(sec[1], -1)[1:] {
			title := item
			if m := itemTitle.FindStringSubmatch(item); m != nil {
				title = m[1]
			}
			out[title] = item
		}
	}
	return out
}

// A public fragment can name its decision by title without exposing an
// internal number. Bind the bold heading to exactly one breaking row, also
// after the release folds the fragment into CHANGELOG.md.
func migrationByTitle(table, item string) bool {
	return migrationDecision(table, item) != ""
}

func migrationDecision(table, item string) string {
	m := itemTitle.FindStringSubmatch(item)
	if m == nil || !strings.HasPrefix(item, m[0]) || decisionRef.MatchString(item) {
		return ""
	}
	found := ""
	for _, row := range decisionRowAny.FindAllStringSubmatch(table, -1) {
		if strings.Contains(row[0], "Миграция «"+m[1]+"»") {
			if found != "" || !breakingDecisions(row[0])[row[1]] {
				return ""
			}
			found = row[1]
		}
	}
	return found
}

func TestDocs_MigrationTitleIsUnambiguous(t *testing.T) {
	const decision = "| D90 | x | ломающее, Миграция «Обновите настройки» |\n"
	const item = "**Обновите настройки**. Укажите группу."
	if !migrationByTitle(decision, item) ||
		migrationByTitle(decision, "**Обновите**") ||
		migrationByTitle(decision, item+" (D91)") ||
		migrationByTitle(decision+decision, item) ||
		migrationByTitle(strings.Replace(decision, "ломающее", "не ломающее", 1), item) {
		t.Fatal("a public migration needs a unique, exact, breaking decision")
	}
}

// migrationsWithoutBreakingDecision are the items of «Миграция» known to
// cite no decision marked breaking, title → what is missing; each is a
// line to «релиз» (#2472, 1–2). Only shrinks. Closes by 1.9, before the
// stable tag (#2472).
var migrationsWithoutBreakingDecision = map[string]string{}

// A breaking change of the coming version — an item of «Миграция» in a
// fragment of changelog.d or in a section of CHANGELOG.md above the last
// stable release — cites a decision whose row says it is breaking: the
// table of breaking changes of docs/RELEASING.md and the audit before the
// tag read the decisions, and a migration without one is a break nobody
// decided (audit of 1.9 rc.1, A19-17; #2472).
func TestDocs_MigrationCitesABreakingDecision(t *testing.T) {
	root := filepath.Join("..", "..")
	table, err := os.ReadFile(filepath.Join(root, "docs", "internal", "standalone", "DECISIONS.md"))
	if err != nil {
		t.Fatal(err)
	}
	breaking := breakingDecisions(string(table))
	if len(breaking) == 0 {
		t.Fatal("DECISIONS.md: no row marked breaking")
	}
	changelog, err := os.ReadFile(filepath.Join(root, "CHANGELOG.md"))
	if err != nil {
		t.Fatal(err)
	}
	coming := string(changelog)
	if at := stableHeading.FindStringIndex(coming); at != nil {
		coming = coming[:at[0]]
	}
	sources := map[string]string{"CHANGELOG.md": coming}
	fragments, err := filepath.Glob(filepath.Join(root, "changelog.d", "*.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range fragments {
		if filepath.Base(f) == "README.md" {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		sources["changelog.d/"+filepath.Base(f)] = string(b)
	}
	found := map[string]bool{}
	for src, text := range sources {
		for title, item := range migrationItems(text) {
			ok := migrationByTitle(string(table), item)
			for _, m := range decisionRef.FindAllStringSubmatch(item, -1) {
				ok = ok || breaking[m[1]]
			}
			if ok {
				continue
			}
			found[title] = true
			if migrationsWithoutBreakingDecision[title] == "" {
				t.Errorf("%s: «Миграция» %q cites no decision marked breaking (DECISIONS.md, «ломающее») — write the decision, or cite it", src, title)
			}
		}
	}
	for title := range migrationsWithoutBreakingDecision {
		if !found[title] {
			t.Errorf("migrationsWithoutBreakingDecision names %q, which cites a breaking decision now or is gone: remove the line (the list only shrinks)", title)
		}
	}

	for _, c := range []struct {
		name, table string
		want        bool
	}{
		{"breaking", "| D90 | x | y; ломающее, «Миграция» |\n", true},
		{"not breaking", "| D90 | x | y. Не ломающее: код тот же |\n", false},
		{"both", "| D96 | x | не ломающее для CLI; ломающее для MCP |\n", true},
		{"a refinement row", "| D6 (уточнение 14.11) | x | Ломающее по RELEASING |\n", true},
	} {
		if got := breakingDecisions(c.table)[decisionRowAny.FindStringSubmatch(c.table)[1]]; got != c.want {
			t.Errorf("%s: breaking %v, want %v", c.name, got, c.want)
		}
	}
}

var (
	d134Row = regexp.MustCompile(`(?m)^\| D134\b[^|]*\|.*$`)
	d134Ref = regexp.MustCompile(`\bD134\b`)
)

// Only a missing fragment may fall back to the folded release. A mention in
// another version (including Unreleased) cannot satisfy a 1.10.0 check.
func readRelease110Doc(t *testing.T, root, rel string) (source, body string) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
	if err == nil {
		return rel, string(b)
	}
	if !os.IsNotExist(err) || !strings.HasPrefix(rel, "changelog.d/") {
		t.Fatal(err)
	}
	b, err = os.ReadFile(filepath.Join(root, "CHANGELOG.md"))
	if err != nil {
		t.Fatal(err)
	}
	section := regexp.MustCompile(`(?ms)^## \[1\.10\.0\][^\n]*\n(.*?)(?:^## |\z)`).FindSubmatch(b)
	if section == nil {
		t.Fatalf("CHANGELOG.md: missing [1.10.0] after folding %s", rel)
	}
	return "CHANGELOG.md [1.10.0]", string(section[1])
}

func checkD134Migration(decisionsMD, fragmentMD string) error {
	row := d134Row.FindString(decisionsMD)
	if row == "" {
		return fmt.Errorf("DECISIONS.md: missing row for D134")
	}
	if !breakingDecisions(decisionsMD)["134"] {
		return fmt.Errorf("DECISIONS.md: D134 must be marked as a breaking change («ломающее»)")
	}
	if !strings.Contains(row, "DSA") || !strings.Contains(row, "ssh-dss") {
		return fmt.Errorf("DECISIONS.md: D134 row must describe DSA and ssh-dss")
	}
	items := migrationItems(fragmentMD)
	if len(items) == 0 {
		return fmt.Errorf("missing ### Миграция section citing D134")
	}
	var titles []string
	for title, item := range items {
		titles = append(titles, title)
		if (strings.Contains(item, "DSA") || strings.Contains(item, "ssh-dss")) && d134Ref.MatchString(item) {
			return nil
		}
	}
	return fmt.Errorf("«Миграция» items %q must explicitly cite D134 for DSA (ssh-dss)", titles)
}

// TestDocs_D134_MigrationCitesExactDecision pins the breaking DSA (ssh-dss)
// migration entry before and after the 1.10.0 fold specifically to D134
// (replacing D134 with another breaking decision such as D131 must fail).
func TestDocs_D134_MigrationCitesExactDecision(t *testing.T) {
	root := filepath.Join("..", "..")
	table, err := os.ReadFile(filepath.Join(root, "docs", "internal", "standalone", "DECISIONS.md"))
	if err != nil {
		t.Fatal(err)
	}
	source, entry := readRelease110Doc(t, root, "changelog.d/deps-xcrypto-0590.md")
	if err := checkD134Migration(string(table), entry); err != nil {
		t.Fatalf("%s: %v", source, err)
	}

	// Mutant guard: substituting (D134) -> (D131) must fail and mention D134.
	mutated := strings.ReplaceAll(entry, "D134", "D131")
	mutErr := checkD134Migration(string(table), mutated)
	if mutErr == nil || !strings.Contains(mutErr.Error(), "D134") {
		t.Fatalf("mutant D134->D131 did not fail mentioning D134: err=%v", mutErr)
	}
}

var (
	// A single refusal must bind the Windows platform, public VM, password-only
	// access and error code. Do not join unrelated sentences or table cells.
	d135WindowsPersonalPublic = regexp.MustCompile(`Windows[^.!?\n|]*публичной\s+ВМ\s+(?:только\s+)?с\s+(?:генерируемым\s+)?паролем\s+\(?без\s+(?:публичного\s+)?SSH-ключа[^.!?\n|]*CONFIG_INVALID`)
	d135WindowsOverbroad      = regexp.MustCompile(`(?i)на\s+Windows\s+создание\s+ВМ\s+с\s+генерируемым\s+паролем`)
)

func checkD135WindowsPublicVMScope(body string) error {
	if d135WindowsOverbroad.MatchString(body) {
		return fmt.Errorf("overbroad Windows wording (must scope personal CLI refusal to public VM)")
	}
	if !d135WindowsPersonalPublic.MatchString(body) {
		return fmt.Errorf("D135 must tie Windows CONFIG_INVALID to a public VM with a password and no SSH key")
	}
	return nil
}

// TestDocs_D135_WindowsPublicVMScopeConsistent checks that user-facing docs
// (README, guide, release notes, changelog entry) agree with D135 and RELEASING.md
// that the Windows personal-CLI CONFIG_INVALID refusal applies specifically to
// public VMs created with a generated password and no SSH key.
func TestDocs_D135_WindowsPublicVMScopeConsistent(t *testing.T) {
	root := filepath.Join("..", "..")
	t.Run("docs/guide.md", func(t *testing.T) {
		b, err := os.ReadFile(filepath.Join(root, "docs", "guide.md"))
		if err != nil {
			t.Fatal(err)
		}
		// The guide states the requirement and its consequence in consecutive sentences.
		body := strings.Join(strings.Fields(string(b)), " ")
		const scope = "На Windows для публичной ВМ с генерируемым паролем нужен публичный SSH-ключ. " +
			"Без него evo возвращает `CONFIG_INVALID` (код выхода 2) до создания ресурсов. " +
			"Для приватной ВМ на Windows разовый показ пароля сохраняется."
		if !strings.Contains(body, scope) || d135WindowsOverbroad.MatchString(body) {
			t.Fatal("the guide must distinguish the public VM SSH key requirement from private VM password delivery on Windows")
		}
	})
	const previewEntry = "changelog.d/preview-body-unnamed-tail.md"
	paths := []string{
		"README.md",
		"docs/release-notes/v1.10.0.md",
		previewEntry,
		"docs/RELEASING.md",
		"docs/internal/standalone/DECISIONS.md",
	}
	for _, rel := range paths {
		source, body := readRelease110Doc(t, root, rel)
		if rel == previewEntry {
			// A similar warning in another migration cannot stand in for D135.
			found := false
			for _, item := range migrationItems(body) {
				title, _, _ := strings.Cut(item, "\n")
				if strings.Contains(title, "(D135)") && checkD135WindowsPublicVMScope(item) == nil {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("%s: missing D135 migration with the Windows public VM refusal", source)
			}
		}
		if err := checkD135WindowsPublicVMScope(body); err != nil {
			t.Fatalf("%s: %v", source, err)
		}
		// The two reference tables use the shorter wording "(без SSH-ключа)".
		withKey := strings.NewReplacer(
			"без публичного SSH-ключа", "с публичным SSH-ключом",
			"без SSH-ключа", "с SSH-ключом",
		).Replace(body)
		if withKey == body || checkD135WindowsPublicVMScope(withKey) == nil {
			t.Fatalf("%s: refusal with an SSH key unexpectedly passed", source)
		}
		if rel == "README.md" {
			overbroad := strings.ReplaceAll(body, "создание публичной ВМ с генерируемым паролем", "на Windows создание ВМ с генерируемым паролем")
			if overbroad == body || checkD135WindowsPublicVMScope(overbroad) == nil {
				t.Fatal("overbroad README wording unexpectedly passed")
			}
		}
	}
}

var breakingVersion = regexp.MustCompile(`(?i)ломающее изменение в (\d+\.\d+(?:\.\d+)?)\b`)

func breakingDecisionProblems(table string) (map[string]bool, []string) {
	seen := map[string]bool{}
	var problems []string
	for _, row := range decisionRowAny.FindAllStringSubmatch(table, -1) {
		cells := strings.SplitN(row[0], " | ", 4)
		if len(cells) < 2 {
			continue
		}
		m := breakingVersion.FindStringSubmatch(cells[1])
		if m == nil || !breakingDecisions(row[0])[row[1]] {
			continue
		}
		cmp := semver.Compare("v"+m[1], "v1.11")
		if cmp < 0 {
			continue
		}
		if cmp == 0 && decisionRow.MatchString(row[0]) {
			seen[row[1]] = true
		}
		if len(cells) != 4 {
			problems = append(problems, fmt.Sprintf("D%s: missing rationale", row[1]))
			continue
		}
		why := cells[3]
		for n := 1; n <= 5; n++ {
			marker := fmt.Sprintf("**%d.**", n)
			_, rest, ok := strings.Cut(why, marker)
			if !ok {
				problems = append(problems, fmt.Sprintf("D%s: missing or out of order %s in rationale", row[1], marker))
				break
			}
			why = rest
		}
	}
	return seen, problems
}

func TestDocs_BreakingDecisionsExplainAllConditions(t *testing.T) {
	data, err := os.ReadFile("../../docs/internal/standalone/DECISIONS.md")
	if err != nil {
		t.Fatal(err)
	}
	seen, problems := breakingDecisionProblems(string(data))
	for _, p := range problems {
		t.Error(p)
	}
	for n := 139; n <= 145; n++ {
		if !seen[strconv.Itoa(n)] {
			t.Errorf("missing breaking decision D%d for 1.11", n)
		}
	}
}

// CHANGELOG lists releases newest first. Skip Unreleased and release candidates.
func nextMinorRelease(t *testing.T, changelog string) string {
	t.Helper()
	m := stableHeading.FindStringSubmatch(changelog)
	if m == nil {
		t.Fatal("CHANGELOG.md: no stable release")
	}
	minor, err := strconv.Atoi(m[2])
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%s.%d.0", m[1], minor+1)
}

func releasingRows(releasing, version string) string {
	var rows []string
	for row := range strings.SplitSeq(releasing, "\n") {
		if strings.HasPrefix(row, "| "+version+" |") {
			rows = append(rows, row)
		}
	}
	return strings.Join(rows, "\n")
}

func missingMigrations(rows, table, fragment string) []string {
	listed := map[string]bool{}
	for _, m := range decisionRef.FindAllStringSubmatch(rows, -1) {
		listed[m[1]] = true
	}
	var missing []string
	for _, section := range migrationSection.FindAllStringSubmatch(fragment, -1) {
		for _, m := range decisionRef.FindAllStringSubmatch(section[1], -1) {
			if !listed[m[1]] {
				missing = append(missing, m[0])
			}
		}
	}
	// A public migration may use the exact title instead of the number.
	for title, item := range migrationItems(fragment) {
		if decisionRef.MatchString(item) {
			continue
		}
		id := migrationDecision(table, item)
		if id == "" || (!listed[id] && !strings.Contains(rows, "["+title+"](internal/standalone/DECISIONS.md")) {
			missing = append(missing, title)
		}
	}
	return missing
}

// A row must describe one change in full. An unrelated occurrence of the
// same decision in another row does not document the affected command.
func TestBreakingChangesAreInReleasing(t *testing.T) {
	b, err := os.ReadFile("../../docs/RELEASING.md")
	if err != nil {
		t.Fatal(err)
	}
	paths, err := filepath.Glob("../../changelog.d/*.md")
	if err != nil {
		t.Fatal(err)
	}
	changelog, err := os.ReadFile("../../CHANGELOG.md")
	if err != nil {
		t.Fatal(err)
	}
	table, err := os.ReadFile("../../docs/internal/standalone/DECISIONS.md")
	if err != nil {
		t.Fatal(err)
	}
	version := nextMinorRelease(t, string(changelog))
	rows := releasingRows(string(b), version)
	for _, path := range paths {
		if filepath.Base(path) == "README.md" {
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, missing := range missingMigrations(rows, string(table), string(data)) {
			t.Errorf("%s: %s missing from %s in RELEASING.md", path, missing, version)
		}
	}
	for _, want := range [][]string{
		{"D107", "disk_create", "CONFIRMATION_REQUIRED", "код 3", "retry_confirmation"},
		{"D132", "stack_plan", "CONFIG_INVALID", "код выхода 2", "API_ERROR", "код выхода 5", "USAGE"},
		{"D136", "ca_deploy", "API_ERROR", "код выхода 5"},
		{"D137", "s3_get", "NOT_FOUND", "API_ERROR", "код выхода 5"},
	} {
		found := false
		for row := range strings.SplitSeq(string(b), "\n") {
			if strings.HasPrefix(row, "| 1.10.0 |") && containsMigrationTerms(row, want) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("RELEASING.md lacks a 1.10.0 row covering %q", want)
		}
	}
}

func containsMigrationTerms(text string, terms []string) bool {
	for _, term := range terms {
		if !strings.Contains(text, term) {
			return false
		}
	}
	return true
}

// Read the assembled changelog as well as fragments, so publishing the
// release preserves the same check on each individual migration item.
func TestChangelogMigrationContracts(t *testing.T) {
	paths, err := filepath.Glob("../../changelog.d/*.md")
	if err != nil {
		t.Fatal(err)
	}
	var items []string
	for _, path := range append(paths, "../../CHANGELOG.md") {
		if filepath.Base(path) == "README.md" {
			continue
		}
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range migrationItems(string(b)) {
			items = append(items, item)
		}
	}
	for _, want := range [][]string{
		{"D107", "disk_create", "CONFIRMATION_REQUIRED", "код 3", "interrupted.retry_confirmation", "disk_list"},
		{"D132", "stack_plan", "--allow-project", "CONFIG_INVALID", "код выхода 2", "vm list --project-id bad", "API_ERROR", "код выхода 5", "USAGE", "content_base64", "availability_zone_id"},
	} {
		found := false
		for _, item := range items {
			if containsMigrationTerms(item, want) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("missing migration item covering %q", want)
		}
	}
}

func TestDocs_DecisionNumbersAreContiguous(t *testing.T) {
	table, err := os.ReadFile("../../docs/internal/standalone/DECISIONS.md")
	if err != nil {
		t.Fatal(err)
	}
	next := 1
	for _, row := range decisionRow.FindAllSubmatch(table, -1) {
		n := string(row[1])
		// D2 and D3 each have a historical revision after D9.
		if next == 10 && (n == "2" || n == "3") {
			continue
		}
		if n != fmt.Sprint(next) {
			t.Fatalf("expected D%d, found D%s", next, n)
		}
		next++
	}
	if next == 1 {
		t.Fatal("empty decision table")
	}
}

func TestDocs_DecisionReservesAfterNextMinorFold(t *testing.T) {
	table, err := os.ReadFile("../../docs/internal/standalone/DECISIONS.md")
	if err != nil {
		t.Fatal(err)
	}
	changelog, err := os.ReadFile("../../CHANGELOG.md")
	if err != nil {
		t.Fatal(err)
	}
	folded := foldNextMinor(t, string(changelog))
	if problems := reserveProblems(string(table), folded); len(problems) != 0 {
		t.Fatal(problems)
	}
}

func foldNextMinor(t *testing.T, changelog string) string {
	t.Helper()
	version := nextMinorRelease(t, changelog)
	const heading = "## [Не выпущено]"
	folded := strings.Replace(changelog, heading, heading+"\n\n## ["+version+"]", 1)
	if folded == changelog || !releasedRow(version).MatchString(folded) {
		t.Fatalf("missing simulated release %s", version)
	}
	return folded
}

func TestDocs_NextMinorChecks(t *testing.T) {
	const changelog = "## [Не выпущено]\n## [1.12.0-rc.1]\n## [1.11.1]\n## [1.11.0]\n"
	version := nextMinorRelease(t, changelog)
	if version != "1.12.0" {
		t.Fatal(version)
	}
	folded := foldNextMinor(t, changelog)
	if got := nextMinorRelease(t, folded); got != "1.13.0" {
		t.Fatal(got)
	}
	const reserve = "| D90 | x (1.12) | **Зарезервирован** | x |"
	if len(reserveProblems(reserve, changelog)) != 0 || len(reserveProblems(reserve, folded)) != 1 {
		t.Fatal("the fold must close the next minor's reserves")
	}

	const decision = "| D90 | x, ломающее изменение в 1.12 | Миграция «Смена формата» | **1.** **2.** **3.** **4.** **5.** |"
	if seen, p := breakingDecisionProblems(decision); len(p) != 0 || len(seen) != 0 {
		t.Fatalf("valid upcoming decision: %v, %v", seen, p)
	}
	for _, v := range []string{"1.12", "1.13.1", "2.0"} {
		bad := strings.Replace(strings.Replace(decision, "1.12", v, 1), "**3.**", "", 1)
		if _, p := breakingDecisionProblems(bad); len(p) != 1 || !strings.Contains(p[0], "**3.**") {
			t.Errorf("%s: %v", v, p)
		}
	}
	const public = "### Миграция\n- **Смена формата**\n"
	const linked = "| 1.12.0 | x | [Смена формата](internal/standalone/DECISIONS.md) |"
	if missing := missingMigrations(linked, decision, public); len(missing) != 0 {
		t.Fatal(missing)
	}
	for _, item := range []string{"x (D90)", "**Смена формата**"} {
		fragment := "### Миграция\n- " + item + "\n"
		for _, v := range []string{"1.11.0", "1.12.0", "1.12.1"} {
			rows := releasingRows("| "+v+" | x | D90 |", version)
			if missing := missingMigrations(rows, decision, fragment); (len(missing) == 0) != (v == version) {
				t.Errorf("%s, %s: missing %v", item, v, missing)
			}
		}
	}
}
