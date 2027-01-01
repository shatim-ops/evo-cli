// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package testrules

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"golang.org/x/mod/semver"
)

// The retro of the roles (owner's decision 27.10, docs/internal/handoff/
// README.md, «Ретро ролей»): each entry ends in a result the
// next version can see. These checks hold what the template asks (R1–R6,
// release plan 1.4.0): a retro of at most retroMaxWords words a role (R1);
// an outcome from the closed list and a reference a reader can follow (R2);
// a stumble that comes back in the next retro without the owner's decision
// (R3); an example kept past its version (R4); the count in handoff/N.md
// as the entries give it (R5); one template in the two files that show it
// (R6).

const (
	retroMaxWords = 150

	// Russian noun declension suffix patterns (all singular and plural cases,
	// excluding verbal, participial, and adjectival forms).
	ruMascHard  = `(?:а|у|ом|е|ы|ов|ам|ами|ах)?`
	ruMascVelar = `(?:а|у|ом|е|и|ов|ам|ами|ах)?`
	ruMascJ     = `(?:й|я|ю|ем|е|и|ев|ям|ями|ях)`
	ruMascIy    = `(?:й|я|ю|ем|и|ев|ям|ями|ях)`
	ruFemA      = `(?:а|ы|е|у|ой|ою|ам|ами|ах)?`
	ruFemVelarA = `(?:а|и|е|у|ой|ою|ам|ами|ах)?`
	ruFemKA     = `(?:ок|к(?:а|и|е|у|ой|ою|ам|ами|ах))`
	ruFemIya    = `(?:я|и|ю|ей|ею|й|ям|ями|ях)`
	ruNeutIye   = `(?:е|я|ю|ем|и|й|ям|ями|ях)`

	retroMagnitude = `(?:` +
		`единиц(?:а|ы|е|у|ей|ею|ам|ами|ах)?|` +
		`десят(?:ок|к(?:а|у|ом|е|и|ов|ам|ами|ах))|` +
		`сот(?:ен|н(?:я|и|е|ю|ей|ею|ям|ями|ях))|` +
		`тысяч(?:а|и|е|у|ей|ею|ью|ам|ами|ах)?|тыс\.?|` +
		`миллион` + ruMascHard + `|млн\.?|` +
		`миллиард` + ruMascHard + `|млрд\.?` +
		`)`
	retroUnitTail = `(?:[ \t]+(\p{L}+)|[ \t]*([$€₽%]))`
)

// retroOutcomes are the results an item may end in.
var retroOutcomes = []string{"правило", "проверка", "бэклог", "пример"}

// retroKnown are items written before the checks, each with what is to be
// done about it: "<version> «<role>»: <check>" → the work item. The list
// only shrinks: an item not here fails the test, and so does a line the
// journals no longer give.
// Closes by 1.10: moved from 1.8 by the owner's decision of 13.11 (#1590,
// question 19; release plan 1.9, «Просроченные убывающие списки»).
var retroKnown = map[string]string{}

var (
	retroHeading    = regexp.MustCompile(`^### Ретро «([^»·]+?) · ([^»]+)» \(`)
	retroRef        = regexp.MustCompile(`#\d+|\brun \d+|\bTest[A-Z]\w*`)
	retroTest       = regexp.MustCompile(`\bTest[A-Z]\w*`)
	retroOutcome    = regexp.MustCompile(`(?:Закрепить|Результат):\s*` + "`?" + `([\p{L}]+)`)
	retroExample    = regexp.MustCompile(`пример, до (\d+\.\d+(?:\.\d+)?)`)
	tallyPattern    = `: пунктов (\d+) — правил (\d+)[^,\n]*, проверок (\d+), бэклог (\d+), примеров (\d+), повторов (\d+), текстом (\d+)`
	retroCount      = regexp.MustCompile("Ретро \\(`handoff/[^`]+-journal\\.md`\\)" + tallyPattern)
	unifiedCount    = regexp.MustCompile(`(?m)^(?:- )?Ретро` + tallyPattern)
	retroNumber     = regexp.MustCompile(`\d`)
	retroVersionPRs = regexp.MustCompile(`объём версии:\s*(\d+)\s*PR\b`)
	retroNonCostRef = regexp.MustCompile(`(?i)#\d+|\brun\s+\d+|\bv?\d+\.\d+(?:\.\d+)?(?:-[a-z0-9.]+)?`)
	// retroCostUnitRe is the explicit allowlist of measurable cost units and
	// cost objects accepted by R2 in both numeric costs and qualitative
	// estimates. Standalone «с» is excluded here because it collides with the
	// Russian preposition and is handled separately for bare numbers only.
	retroCostUnitRe = regexp.MustCompile(`(?i)^(?:` +
		// Time.
		`сек|секунд` + ruFemA + `|мс|ms|мин|минут` + ruFemA + `|ч|час` + ruMascHard + `|дн(?:я|ю|[её]м|е|и|ей|ям|ями|ях)|день|сут(?:ки|ок|кам|ками|ках)|недел(?:я|и|е|ю|ей|ею|ь|ям|ями|ях)|месяц(?:а|у|ем|е|ы|ев|ам|ами|ах)?|h|m|s|days?|hours?|min(?:s|utes?)?|sec(?:s|onds?)?|` +
		// Tokens, size, memory.
		`токен` + ruMascHard + `|tokens?|байт` + ruMascHard + `|б|кб|мб|гб|тб|kb|mb|gb|tb|символ` + ruMascHard + `|строк` + ruFemVelarA + `|` +
		// Work, calls, process events.
		`пробуждени` + ruNeutIye + `|сесси` + ruFemIya + `|prs?|пулл` + ruMascHard + `|вызов` + ruMascHard + `|запрос` + ruMascHard + `|повтор` + ruMascHard + `|сбо` + ruMascJ + `|прогон` + ruMascHard + `|запуск` + ruMascVelar + `|шаг` + ruMascVelar + `|попыт` + ruFemKA + `|итераци` + ruFemIya + `|раунд` + ruMascHard + `|цикл` + ruMascHard + `|коммит` + ruMascHard + `|файл` + ruMascHard + `|тест` + ruMascHard + `|провер` + ruFemKA + `|ревью|прав` + ruFemKA + `|задач(?:а|и|е|у|ей|ею|ам|ами|ах)?|инструмент` + ruMascHard + `|агент` + ruMascHard + `|ошиб` + ruFemKA + `|дефект` + ruMascHard + `|баг` + ruMascVelar + `|случа` + ruMascJ + `|пункт` + ruMascHard + `|обращени` + ruNeutIye + `|перезапуск` + ruMascVelar + `|откат` + ruMascHard + `|событи` + ruNeutIye + `|уведомлени` + ruNeutIye + `|сообщени` + ruNeutIye + `|комментари` + ruMascIy + `|разбор` + ruMascHard + `|` +
		// Money and shares.
		`руб(?:л(?:ь|я|ю|[её]м|е|и|ей|ям|ями|ях))?|₽|\$|€|%|процент` + ruMascHard + `|копе(?:ек|йк(?:а|и|е|у|ой|ою|ам|ами|ах))|usd|rub|eur` +
		`)$`)
	// retroSecondsUnitNext matches the allowed context immediately after
	// standalone «с» when it stands for seconds: end of phrase, punctuation
	// or separator, or a closed allowlist of rate/comparison prepositions,
	// conjunctions, and duration nouns.
	retroSecondsUnitNext = regexp.MustCompile(`(?i)^(?:[ \t]*(?:$|\r?\n|[.,;:()—–/«\-])|[ \t]+(?:без|позже|на|в|за|до|и|или|вместо|против|ожидания|простоя|задержки|паузы|блокировки)(?:$|[^\p{L}\d]))`)
	retroNumericCost     = regexp.MustCompile(`(?i)(?:^|[^\p{L}\d])(\d+(?:,\d+)?\+?)((?:[ \t]+` + retroMagnitude + `)*)` + retroUnitTail)
	retroEstimateStart   = regexp.MustCompile(`(?i)(?:^|[^\p{L}])(?:историческая\s+)?оценка:`)
	retroMagAbbrevDot    = regexp.MustCompile(`(?i)(?:^|[^\p{L}\d])(?:тыс|млн|млрд)$`)
	retroMagnitudeUnit   = regexp.MustCompile(`(?i)(?:^|[^\p{L}\d])(` + retroMagnitude + `)(?:[ \t]+` + retroMagnitude + `)*` + retroUnitTail)
	handoffRangePRs      = regexp.MustCompile("PR в диапазоне `[^`]+`:\\s*(\\d+)\\.")
)

type retroItem struct {
	kind, text string
}

type retro struct {
	version, role string
	words         int
	items         []retroItem
}

const unifiedSince = "v1.12.0"

// The handoff check accepts both X.Y and X.Y.0. They identify one release.
var handoffName = regexp.MustCompile(`^(\d+\.\d+(?:\.\d+)?)(-journal|-relay)?\.md$`)

type handoffFile struct {
	version, name, text string
	unified             bool
}

func handoffFiles(t *testing.T, dir string) []handoffFile {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var files []handoffFile
	seen := map[string]string{}
	for _, entry := range entries {
		name := entry.Name()
		m := handoffName.FindStringSubmatch(name)
		if m == nil {
			continue
		}
		canonical := semver.Canonical("v" + m[1])
		unified := semver.Compare(canonical, unifiedSince) >= 0
		if unified {
			if m[2] != "" {
				t.Errorf("%s: use handoff/%s.md only", name, m[1])
				continue
			}
			if prev := seen[canonical]; prev != "" {
				t.Errorf("%s and %s describe the same release", prev, name)
			}
			seen[canonical] = name
		} else if m[2] != "-journal" {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, handoffFile{version: m[1], name: name, text: string(b), unified: unified})
	}
	return files
}

// A missing or repeated section must not silently remove entries from a check.
func (f handoffFile) section(title string) (string, error) {
	heading := "\n## " + title + "\n"
	text := "\n" + f.text + "\n"
	_, body, ok := strings.Cut(text, heading)
	if !ok && f.unified {
		return "", fmt.Errorf("%s: missing ## %s", f.name, title)
	}
	if f.unified && strings.Contains("\n"+body, heading) {
		return "", fmt.Errorf("%s: duplicate ## %s", f.name, title)
	}
	body, _, _ = strings.Cut("\n"+body, "\n## ")
	return body, nil
}

func readRetros(f handoffFile) ([]retro, error) {
	sec, err := f.section("Ретро")
	if err != nil {
		return nil, err
	}
	var out []retro
	var cur *retro
	for l := range strings.SplitSeq(sec, "\n") {
		if m := retroHeading.FindStringSubmatch(l); m != nil {
			if f.unified && semver.Compare("v"+m[2], "v"+f.version) != 0 {
				return nil, fmt.Errorf("%s: wrong retro version in %s", f.name, l)
			}
			out = append(out, retro{version: f.version, role: strings.TrimSpace(m[1])})
			cur = &out[len(out)-1]
			continue
		}
		if cur == nil {
			continue
		}
		cur.words += len(strings.Fields(l))
		if item, ok := strings.CutPrefix(l, "- "); ok {
			kind, _, _ := strings.Cut(item, ":")
			cur.items = append(cur.items, retroItem{kind: kind, text: item})
		}
	}
	if f.unified {
		if len(out) == 0 {
			return nil, fmt.Errorf("%s: no retro entries", f.name)
		}
		seen := map[string]bool{}
		for _, r := range out {
			if seen[r.role] {
				return nil, fmt.Errorf("%s: duplicate retro for %s", f.name, r.role)
			}
			seen[r.role] = true
			if len(r.items) == 0 {
				return nil, fmt.Errorf("%s: empty retro for %s", f.name, r.role)
			}
		}
	}
	return out, nil
}

func checkRetroCount(text string, rs []retro) error {
	if len(rs) == 0 {
		return fmt.Errorf("R5: no retro entries to count")
	}
	pattern := retroCount
	if semver.Compare("v"+rs[0].version, unifiedSince) >= 0 {
		pattern = unifiedCount
	}
	matches := pattern.FindAllStringSubmatch(text, -1)
	if len(matches) != 1 {
		return fmt.Errorf("R5: found %d retro counts, want one", len(matches))
	}
	var got [7]int
	for k := range got {
		got[k], _ = strconv.Atoi(matches[0][k+1])
	}
	if want := retroTally(rs); got != want {
		return fmt.Errorf("R5: retro count %v, entries give %v", got, want)
	}
	return nil
}

func retros(t *testing.T, dir string) map[string][]retro {
	t.Helper()
	out := map[string][]retro{}
	for _, f := range handoffFiles(t, dir) {
		rs, err := readRetros(f)
		if err != nil {
			t.Error(err)
			continue
		}
		if len(rs) > 0 {
			out[f.version] = rs
		}
	}
	return out
}

// outcome is the first word after «Закрепить:» or «Результат:», "" when
// the item gives none.
func (it retroItem) outcome() string {
	if m := retroOutcome.FindStringSubmatch(it.text); m != nil {
		return m[1]
	}
	return ""
}

func (it retroItem) repeat() bool { return strings.HasPrefix(it.kind, "Повтор") }

// none: «Повтор из прошлого ретро: нет» — no repeat, not an item.
func (it retroItem) none() bool {
	_, rest, _ := strings.Cut(it.text, ":")
	return it.repeat() && strings.HasPrefix(strings.TrimSpace(rest), "нет")
}

func TestRetro_Rules(t *testing.T) {
	root := filepath.Join("..", "..")
	dir := filepath.Join(root, "docs", "internal", "handoff")
	all := retros(t, dir)
	tests := testNames(t, root)
	released := releasedVersions(t, root)
	found := map[string]bool{}
	flag := func(key, detail string) {
		found[key] = true
		if retroKnown[key] == "" {
			t.Errorf("%s: %s", key, detail)
		}
	}
	versions := make([]string, 0, len(all))
	for v := range all {
		versions = append(versions, v)
	}
	sort.Slice(versions, func(i, j int) bool { return versionLess(versions[i], versions[j]) })

	for i, v := range versions {
		for _, r := range all[v] {
			who := fmt.Sprintf("%s «%s»", v, roleName(r.role))
			if r.words > retroMaxWords {
				flag(who+": R1 over the words", fmt.Sprintf("%d words, at most %d", r.words, retroMaxWords))
			}
			for _, it := range r.items {
				if it.repeat() {
					continue
				}
				switch o := it.outcome(); {
				case o == "":
					flag(who+": R2 an item without an outcome", it.text)
				case !contains(retroOutcomes, o):
					flag(who+": R2 an outcome not in the list", fmt.Sprintf("%q in %q, want one of %v", o, it.text, retroOutcomes))
				}
				if strings.HasPrefix(it.kind, "Дороже") {
					if violation := retroCostViolation(it.text); violation != "" {
						flag(who+": "+violation, it.text)
					}
				} else if !retroRef.MatchString(it.text) {
					flag(who+": R2 an item without a reference", it.text)
				}
				for _, name := range retroTest.FindAllString(it.text, -1) {
					if !tests[name] {
						flag(who+": R2 a test that is not there", name)
					}
				}
				for _, m := range retroExample.FindAllStringSubmatch(it.text, -1) {
					if released[m[1]] {
						flag(who+": R4 «пример, до "+m[1]+"» after "+m[1]+" is out", it.text)
					}
				}
			}
			// R3: a stumble of the previous retro of the role whose
			// reference comes back without the owner's decision.
			if i == 0 {
				continue
			}
			for _, prev := range all[versions[i-1]] {
				if roleName(prev.role) != roleName(r.role) {
					continue
				}
				before := map[string]bool{}
				for _, it := range prev.items {
					if strings.HasPrefix(it.kind, "Споткнулись") {
						for _, ref := range retroRef.FindAllString(it.text, -1) {
							before[ref] = true
						}
					}
				}
				for _, it := range r.items {
					if !strings.HasPrefix(it.kind, "Споткнулись") || strings.Contains(it.text, "решени") {
						continue
					}
					for _, ref := range retroRef.FindAllString(it.text, -1) {
						if before[ref] {
							flag(who+": R3 "+ref+" again without the owner's decision", it.text)
						}
					}
				}
			}
		}
		// R5: the count of handoff/<version>.md.
		b, err := os.ReadFile(filepath.Join(dir, v+".md"))
		if err != nil {
			t.Fatal(err)
		}
		// R2 version PR volume: when a cost item cites the release volume
		// («объём версии: N PR»), it must match the exact PR count recorded in
		// handoff/<version>.md («PR в диапазоне ...: M.»).
		var wantVersionPRs int
		var hasVersionPRs bool
		if pm := handoffRangePRs.FindSubmatch(b); pm != nil {
			wantVersionPRs, _ = strconv.Atoi(string(pm[1]))
			hasVersionPRs = true
		}
		for _, r := range all[v] {
			who := fmt.Sprintf("%s «%s»", v, roleName(r.role))
			for _, it := range r.items {
				if !strings.HasPrefix(it.kind, "Дороже") {
					continue
				}
				for _, vm := range retroVersionPRs.FindAllStringSubmatch(it.text, -1) {
					gotPRs, _ := strconv.Atoi(vm[1])
					if !hasVersionPRs {
						flag(who+": R2 version PR count has no exact metric in handoff/"+v+".md", it.text)
					} else if gotPRs != wantVersionPRs {
						flag(who+": R2 version PR count does not match handoff/"+v+".md",
							fmt.Sprintf("%d PR in journal, handoff/%s.md gives %d", gotPRs, v, wantVersionPRs))
					}
				}
			}
		}
		if err := checkRetroCount(string(b), all[v]); err != nil {
			flag(v+": R5", err.Error())
		}
	}
	for k := range retroKnown {
		if !found[k] {
			t.Errorf("retroKnown names %q, which the journals no longer give: remove the line", k)
		}
	}
}

// retroCostViolation checks the R2 cost-metric requirement for a «Дороже …»
// retro item (the part before «Закрепить:» / «Результат:»). A cost item needs
// a number in its cost body; when it cites the release PR volume
// («объём версии: N PR»), that volume alone does not satisfy R2 — the item
// must also state an independent numeric cost with a measurable unit (ignoring
// issue/PR refs like #405 and version numbers like 1.4.0) or an explicit
// qualitative cost estimate with a measurable unit (e.g. «оценка: сотни тысяч
// токенов …»).
func retroCostViolation(text string) string {
	costText := text
	if loc := retroOutcome.FindStringIndex(text); loc != nil {
		costText = text[:loc[0]]
	}
	if !retroNumber.MatchString(costText) {
		return "R2 a cost without a number"
	}
	if retroVersionPRs.MatchString(costText) {
		costWithoutVolume := retroVersionPRs.ReplaceAllString(costText, "; ")
		if !hasIndependentNumericCost(costWithoutVolume) && !hasRetroCostEstimate(costWithoutVolume) {
			return "R2 a cost cites only version PR volume without a cost metric or estimate"
		}
	}
	return ""
}

func hasIndependentNumericCost(costWithoutVolume string) bool {
	// Replace non-cost refs (dates, versions, issue/run refs) with a
	// non-punctuation marker so «5 с 01.12.2026» is not rewritten into a
	// synthetic clause break right after «с».
	cleaned := retroNonCostRef.ReplaceAllString(costWithoutVolume, "@")
	for offset := 0; offset < len(cleaned); {
		loc := retroNumericCost.FindStringSubmatchIndex(cleaned[offset:])
		if loc == nil {
			return false
		}
		numEnd := offset + loc[3]
		if loc[0] == 0 && offset > 0 && isWordOrDigitBefore(cleaned, offset) {
			offset = numEnd
			continue
		}
		var magnitude string
		if loc[4] >= 0 {
			magnitude = cleaned[offset+loc[4] : offset+loc[5]]
		}
		if loc[6] >= 0 {
			unitStart, unitEnd := offset+loc[6], offset+loc[7]
			unit := cleaned[unitStart:unitEnd]
			if !isWordOrDigitAt(cleaned, unitEnd) &&
				!hasSentenceBreakAfterDot(cleaned[numEnd:unitEnd]) &&
				isRetroNumericCostUnit(unit, magnitude, cleaned[unitEnd:]) {
				return true
			}
		} else if loc[8] >= 0 {
			if !hasSentenceBreakAfterDot(cleaned[numEnd:offset+loc[9]]) &&
				isRetroCostUnit(cleaned[offset+loc[8]:offset+loc[9]]) {
				return true
			}
		}
		offset = numEnd
	}
	return false
}

func hasRetroCostEstimate(costWithoutVolume string) bool {
	for _, start := range retroEstimateStart.FindAllStringIndex(costWithoutVolume, -1) {
		clause := retroEstimateClause(costWithoutVolume[start[1]:])
		for offset := 0; offset < len(clause); {
			loc := retroMagnitudeUnit.FindStringSubmatchIndex(clause[offset:])
			if loc == nil {
				break
			}
			magEnd := offset + loc[3]
			if loc[0] == 0 && offset > 0 && isWordOrDigitBefore(clause, offset) {
				offset = magEnd
				continue
			}
			if loc[4] >= 0 {
				unitStart, unitEnd := offset+loc[4], offset+loc[5]
				if !isWordOrDigitAt(clause, unitEnd) && isRetroCostUnit(clause[unitStart:unitEnd]) {
					return true
				}
			} else if loc[6] >= 0 {
				if isRetroCostUnit(clause[offset+loc[6] : offset+loc[7]]) {
					return true
				}
			}
			offset = magEnd
		}
	}
	return false
}

// retroEstimateClause returns the text of an estimate clause up to its
// terminator (';', '\n', or '.'), ignoring dots that close a known magnitude
// abbreviation («тыс.», «млн.», «млрд.») unless the next word starts a new
// sentence with an uppercase letter.
func retroEstimateClause(rest string) string {
	for i := 0; i < len(rest); i++ {
		switch rest[i] {
		case ';', '\n':
			return rest[:i]
		case '.':
			if !retroMagAbbrevDot.MatchString(rest[:i]) || isSentenceStartAfterDot(rest[i+1:]) {
				return rest[:i]
			}
		}
	}
	return rest
}

func isSentenceStartAfterDot(afterDot string) bool {
	trimmed := strings.TrimLeft(afterDot, " \t")
	if trimmed == "" {
		return false
	}
	for _, unit := range []string{"МБ", "ГБ", "USD", "PR"} {
		if strings.HasPrefix(trimmed, unit) && !isWordOrDigitAt(trimmed, len(unit)) {
			return false
		}
	}
	r, _ := utf8.DecodeRuneInString(trimmed)
	return unicode.IsUpper(r)
}

func hasSentenceBreakAfterDot(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] == '.' && isSentenceStartAfterDot(s[i+1:]) {
			return true
		}
	}
	return false
}

func isRetroCostUnit(unit string) bool {
	return unit != "" && retroCostUnitRe.MatchString(unit)
}

func isRetroNumericCostUnit(unit, magnitude, tail string) bool {
	if isRetroCostUnit(unit) {
		return true
	}
	return strings.EqualFold(unit, "с") && magnitude == "" && retroSecondsUnitNext.MatchString(tail)
}

func isWordOrDigitBefore(s string, idx int) bool {
	r, _ := utf8.DecodeLastRuneInString(s[:idx])
	return unicode.IsLetter(r) || unicode.IsDigit(r)
}

func isWordOrDigitAt(s string, idx int) bool {
	if idx >= len(s) {
		return false
	}
	r, _ := utf8.DecodeRuneInString(s[idx:])
	return unicode.IsLetter(r) || unicode.IsDigit(r)
}

func TestRetro_AbbreviatedUnits(t *testing.T) {
	for _, unit := range []string{"МБ", "ГБ", "USD", "PR"} {
		if isSentenceStartAfterDot(" "+unit+";") || !hasSentenceBreakAfterDot("тыс. "+unit+"ами") {
			t.Errorf("unit boundary: %s", unit)
		}
	}
	for _, tail := range []string{" без ответа", " позже", " «готово»"} {
		if !isRetroNumericCostUnit("с", "", tail) {
			t.Errorf("seconds not recognized before %q", tail)
		}
	}
}

func TestRetro_CostRule(t *testing.T) {
	cases := []struct {
		name    string
		text    string
		wantErr string
	}{
		{
			name: "numeric cost",
			text: "Дороже всего: время владельца — 3 вопроса из-за противоречий каналов. Результат: правило (#368).",
		},
		{
			name: "historical estimate with 1.3.1 volume",
			text: "Дороже всего: события PR — оценка: сотни тысяч токенов на сессию; объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
		},
		{
			name: "historical estimate with 1.4.0 volume",
			text: "Дороже всего: события PR и ожидание CI — историческая оценка: десятки пробуждений на PR; объём версии: 26 PR (метрики передачи). Результат: бэклог 1.5.",
		},
		{
			name: "numeric cost plus version volume",
			text: "Дороже всего: события PR — 9 PR за день; объём версии: 26 PR. Результат: бэклог 1.5.",
		},
		{
			name: "decimal numeric cost plus version volume",
			text: "Дороже всего: события PR — 2,5 ч ожидания; объём версии: 26 PR. Результат: бэклог 1.5.",
		},
		{
			name: "numeric magnitude with unit plus version volume",
			text: "Дороже всего: события PR — 500 тыс. токенов; объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
		},
		{
			name: "numeric full magnitude with unit plus version volume",
			text: "Дороже всего: события PR — 500 тысяч токенов на сессию; объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
		},
		{
			name: "numeric currency symbol plus version volume",
			text: "Дороже всего: аудит — 15 $; объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
		},
		{
			name: "numeric magnitude with currency symbol plus version volume",
			text: "Дороже всего: инфраструктура — 500 тыс. ₽; объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
		},
		{
			name: "bare numeric seconds abbreviation before preposition",
			text: "Дороже всего: события PR — 5 с на повтор; объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
		},
		{
			name: "bare numeric seconds abbreviation before semicolon",
			text: "Дороже всего: события PR — 5 с; объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
		},
		{
			name: "bare numeric seconds abbreviation before period",
			text: "Дороже всего: события PR — 5 с. объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
		},
		{
			name: "bare numeric seconds abbreviation at end of cost text",
			text: "Дороже всего: события PR — объём версии: 50 PR; 5 с Результат: бэклог 1.4.0.",
		},
		{
			name: "bare numeric seconds abbreviation before waiting noun",
			text: "Дороже всего: события PR — 5 с ожидания; объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
		},
		{
			name: "bare numeric seconds abbreviation before idle noun",
			text: "Дороже всего: события PR — 5 с простоя; объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
		},
		{
			name: "bare numeric full seconds before waiting noun",
			text: "Дороже всего: события PR — 5 секунд ожидания; объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
		},
		{
			name: "numeric unit followed by preposition с понедельника",
			text: "Дороже всего: события PR — 5 запросов с понедельника; объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
		},
		{
			name: "numeric unit followed by preposition с date",
			text: "Дороже всего: события PR — 5 запросов с 01.12.2026; объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
		},
		{
			name: "numeric unit followed by preposition с version",
			text: "Дороже всего: события PR — 5 запросов с 1.4.0; объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
		},
		{
			name: "qualitative estimate with dotted magnitude abbreviation",
			text: "Дороже всего: события PR — оценка: сотни тыс. токенов; объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
		},
		{
			name: "qualitative estimate with undotted magnitude abbreviation",
			text: "Дороже всего: события PR — оценка: сотни тыс токенов; объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
		},
		{
			name: "qualitative estimate with dotted million abbreviation",
			text: "Дороже всего: события PR — оценка: сотни млн. токенов; объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
		},
		{
			name: "qualitative estimate with dotted billion abbreviation",
			text: "Дороже всего: события PR — оценка: сотни млрд. токенов; объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
		},
		{
			name: "bare numeric hours with version volume",
			text: "Дороже всего: события PR — 5 часов ожидания; объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
		},
		{
			name: "numeric range hours with version volume",
			text: "Дороже всего: события PR — от 2 до 5 часов ожидания; объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
		},
		{
			name: "qualitative range estimate with version volume",
			text: "Дороже всего: события PR — оценка: от десятков до сотен токенов; объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
		},
		{
			name: "numeric magnitude with noun запросов",
			text: "Дороже всего: события PR — 500 тысяч запросов за ночь; объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
		},
		{
			name:    "only version volume without estimate (1.3.1 mutant)",
			text:    "Дороже всего: события PR — объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
			wantErr: "R2 a cost cites only version PR volume without a cost metric or estimate",
		},
		{
			name:    "only version volume without estimate (1.4.0 mutant)",
			text:    "Дороже всего: события PR и ожидание CI — объём версии: 26 PR (метрики передачи). Результат: бэклог 1.5.",
			wantErr: "R2 a cost cites only version PR volume without a cost metric or estimate",
		},
		{
			name:    "vague non-quantitative estimate with version volume",
			text:    "Дороже всего: события PR — оценка: дорого; объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
			wantErr: "R2 a cost cites only version PR volume without a cost metric or estimate",
		},
		{
			name:    "issue ref instead of cost metric with version volume",
			text:    "Дороже всего: события PR и ожидание CI — см. #405; объём версии: 26 PR (метрики передачи). Результат: бэклог 1.5.",
			wantErr: "R2 a cost cites only version PR volume without a cost metric or estimate",
		},
		{
			name:    "version number instead of cost metric with version volume",
			text:    "Дороже всего: события PR и ожидание CI — в 1.4.0; объём версии: 26 PR (метрики передачи). Результат: бэклог 1.5.",
			wantErr: "R2 a cost cites only version PR volume without a cost metric or estimate",
		},
		{
			name:    "version number followed by word with version volume",
			text:    "Дороже всего: события PR и ожидание CI — в 1.4.0 релизе; объём версии: 26 PR (метрики передачи). Результат: бэклог 1.5.",
			wantErr: "R2 a cost cites only version PR volume without a cost metric or estimate",
		},
		{
			name:    "bare number without unit with version volume",
			text:    "Дороже всего: события PR и ожидание CI — см. 405; объём версии: 26 PR (метрики передачи). Результат: бэклог 1.5.",
			wantErr: "R2 a cost cites only version PR volume without a cost metric or estimate",
		},
		{
			name:    "compound magnitude without measurable unit",
			text:    "Дороже всего: события PR — оценка: сотни тысяч; объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
			wantErr: "R2 a cost cites only version PR volume without a cost metric or estimate",
		},
		{
			name:    "compound magnitude followed by preposition instead of unit",
			text:    "Дороже всего: события PR — оценка: сотни тысяч на сессию; объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
			wantErr: "R2 a cost cites only version PR volume without a cost metric or estimate",
		},
		{
			name:    "single magnitude without measurable unit",
			text:    "Дороже всего: события PR и ожидание CI — историческая оценка: десятки; объём версии: 26 PR (метрики передачи). Результат: бэклог 1.5.",
			wantErr: "R2 a cost cites only version PR volume without a cost metric or estimate",
		},
		{
			name:    "numeric magnitude without measurable unit",
			text:    "Дороже всего: события PR — 500 тысяч; объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
			wantErr: "R2 a cost cites only version PR volume without a cost metric or estimate",
		},
		{
			name:    "numeric magnitude followed by preposition instead of unit (case h)",
			text:    "Дороже всего: события PR — 500 тысяч на сессию; объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
			wantErr: "R2 a cost cites only version PR volume without a cost metric or estimate",
		},
		{
			name:    "compound magnitude followed by adverb instead of unit (case i)",
			text:    "Дороже всего: события PR — оценка: сотни тысяч всего; объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
			wantErr: "R2 a cost cites only version PR volume without a cost metric or estimate",
		},
		{
			name:    "compound magnitude followed by vague pronoun instead of unit",
			text:    "Дороже всего: события PR — оценка: сотни тысяч чего-то; объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
			wantErr: "R2 a cost cites only version PR volume without a cost metric or estimate",
		},
		{
			name:    "numeric magnitude followed by non-unit adverb потом",
			text:    "Дороже всего: события PR — 500 тысяч потом; объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
			wantErr: "R2 a cost cites only version PR volume without a cost metric or estimate",
		},
		{
			name:    "numeric magnitude followed by non-unit adverb уже",
			text:    "Дороже всего: события PR — 500 тысяч уже; объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
			wantErr: "R2 a cost cites only version PR volume without a cost metric or estimate",
		},
		{
			name:    "compound magnitude followed by non-unit adverb там",
			text:    "Дороже всего: события PR — оценка: сотни тысяч там; объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
			wantErr: "R2 a cost cites only version PR volume without a cost metric or estimate",
		},
		{
			name:    "compound magnitude followed by non-unit adverb часто",
			text:    "Дороже всего: события PR — оценка: сотни тысяч часто; объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
			wantErr: "R2 a cost cites only version PR volume without a cost metric or estimate",
		},
		{
			name:    "compound magnitude followed by preposition с учётом",
			text:    "Дороже всего: события PR — оценка: сотни тысяч с учётом повторов; объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
			wantErr: "R2 a cost cites only version PR volume without a cost metric or estimate",
		},
		{
			name:    "numeric magnitude followed by preposition с учётом",
			text:    "Дороже всего: события PR — 500 тысяч с учётом повторов; объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
			wantErr: "R2 a cost cites only version PR volume without a cost metric or estimate",
		},
		{
			name:    "numeric magnitude followed by preposition с начала",
			text:    "Дороже всего: события PR — 500 тысяч с начала недели; объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
			wantErr: "R2 a cost cites only version PR volume without a cost metric or estimate",
		},
		{
			name:    "compound magnitude followed by preposition с начала",
			text:    "Дороже всего: события PR — оценка: сотни тысяч с начала недели; объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
			wantErr: "R2 a cost cites only version PR volume without a cost metric or estimate",
		},
		{
			name:    "bare number followed by preposition с начала",
			text:    "Дороже всего: события PR — 5 с начала недели; объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
			wantErr: "R2 a cost cites only version PR volume without a cost metric or estimate",
		},
		{
			name:    "bare number followed by preposition с учётом",
			text:    "Дороже всего: события PR — 5 с учётом повторов; объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
			wantErr: "R2 a cost cites only version PR volume without a cost metric or estimate",
		},
		{
			name:    "bare number followed by preposition с понедельника",
			text:    "Дороже всего: события PR — 5 с понедельника; объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
			wantErr: "R2 a cost cites only version PR volume without a cost metric or estimate",
		},
		{
			name:    "bare number followed by preposition с каждого запуска",
			text:    "Дороже всего: события PR — 12 с каждого запуска; объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
			wantErr: "R2 a cost cites only version PR volume without a cost metric or estimate",
		},
		{
			name:    "bare number followed by preposition с запуска",
			text:    "Дороже всего: события PR — 5 с запуска; объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
			wantErr: "R2 a cost cites only version PR volume without a cost metric or estimate",
		},
		{
			name:    "bare number followed by preposition с date",
			text:    "Дороже всего: события PR — 5 с 01.12.2026; объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
			wantErr: "R2 a cost cites only version PR volume without a cost metric or estimate",
		},
		{
			name:    "bare number followed by preposition с version",
			text:    "Дороже всего: события PR — 5 с 1.4.0; объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
			wantErr: "R2 a cost cites only version PR volume without a cost metric or estimate",
		},
		{
			name:    "bare number followed by preposition с утра",
			text:    "Дороже всего: события PR — 5 с утра; объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
			wantErr: "R2 a cost cites only version PR volume without a cost metric or estimate",
		},
		{
			name:    "bare number followed by preposition с прошлой недели",
			text:    "Дороже всего: события PR — 5 с прошлой недели; объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
			wantErr: "R2 a cost cites only version PR volume without a cost metric or estimate",
		},
		{
			name:    "qualitative estimate stops at sentence period",
			text:    "Дороже всего: события PR — оценка: дорого. Сотни токенов; объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
			wantErr: "R2 a cost cites only version PR volume without a cost metric or estimate",
		},
		{
			name:    "qualitative estimate with dotted magnitude abbreviation without unit",
			text:    "Дороже всего: события PR — оценка: сотни тыс.; объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
			wantErr: "R2 a cost cites only version PR volume without a cost metric or estimate",
		},
		{
			name:    "qualitative estimate with dotted magnitude followed by capitalized sentence tokens",
			text:    "Дороже всего: события PR — оценка: сотни тыс. Токены считали отдельно; объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
			wantErr: "R2 a cost cites only version PR volume without a cost metric or estimate",
		},
		{
			name:    "qualitative estimate with dotted magnitude followed by capitalized sentence minutes",
			text:    "Дороже всего: события PR — оценка: сотни тыс. Минуты учтены отдельно; объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
			wantErr: "R2 a cost cites only version PR volume without a cost metric or estimate",
		},
		{
			name:    "qualitative estimate with dotted million followed by capitalized sentence",
			text:    "Дороже всего: события PR — оценка: сотни млн. Токены считали отдельно; объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
			wantErr: "R2 a cost cites only version PR volume without a cost metric or estimate",
		},
		{
			name:    "qualitative estimate with full magnitude sentence boundary before capitalized unit",
			text:    "Дороже всего: события PR — оценка: сотни. Токены считали отдельно; объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
			wantErr: "R2 a cost cites only version PR volume without a cost metric or estimate",
		},
		{
			name:    "numeric dotted magnitude followed by capitalized sentence",
			text:    "Дороже всего: события PR — 500 тыс. Токены считали отдельно; объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
			wantErr: "R2 a cost cites only version PR volume without a cost metric or estimate",
		},
		{
			name:    "historical estimate followed by verb запросили",
			text:    "Дороже всего: события PR и ожидание CI — историческая оценка: десятки запросили за ночь; объём версии: 26 PR (метрики передачи). Результат: бэклог 1.5.",
			wantErr: "R2 a cost cites only version PR volume without a cost metric or estimate",
		},
		{
			name:    "numeric magnitude followed by verb запросили",
			text:    "Дороже всего: события PR — 500 тысяч запросили за ночь; объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
			wantErr: "R2 a cost cites only version PR volume without a cost metric or estimate",
		},
		{
			name:    "numeric magnitude followed by verb повторили",
			text:    "Дороже всего: события PR — 500 тысяч повторили за ночь; объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
			wantErr: "R2 a cost cites only version PR volume without a cost metric or estimate",
		},
		{
			name:    "estimate followed by verb вызовут",
			text:    "Дороже всего: события PR — оценка: десятки вызовут задержку; объём версии: 50 PR (передача). Результат: бэклог 1.4.0.",
			wantErr: "R2 a cost cites only version PR volume without a cost metric or estimate",
		},
		{
			name:    "estimate without any number",
			text:    "Дороже всего: события PR — оценка: сотни тысяч токенов на сессию (передача). Результат: бэклог 1.4.0.",
			wantErr: "R2 a cost without a number",
		},
		{
			name:    "number only in outcome",
			text:    "Дороже всего: время владельца — несколько вопросов. Результат: бэклог 1.4.0.",
			wantErr: "R2 a cost without a number",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := retroCostViolation(tc.text); got != tc.wantErr {
				t.Errorf("retroCostViolation(%q) = %q, want %q", tc.text, got, tc.wantErr)
			}
		})
	}
}

// retroTally counts the items of a version: all, then by outcome —
// правило, проверка, бэклог, пример, a repeat, none of these.
func retroTally(rs []retro) (n [7]int) {
	for _, r := range rs {
		for _, it := range r.items {
			if it.none() {
				continue
			}
			n[0]++
			switch {
			case it.repeat():
				n[5]++
			case contains(retroOutcomes, it.outcome()):
				n[1+indexOf(retroOutcomes, it.outcome())]++
			default:
				n[6]++
			}
		}
	}
	return n
}

// R6: the template of the retro is the same in the two files that show it.
func TestRetro_OneTemplate(t *testing.T) {
	root := filepath.Join("..", "..")
	block := func(path string) string {
		b, err := os.ReadFile(filepath.Join(root, path))
		if err != nil {
			t.Fatal(err)
		}
		_, rest, ok := strings.Cut(string(b), "### Ретро «<роль> · <версия>» (<дата>)")
		if !ok {
			t.Fatalf("%s: no template of the retro", path)
		}
		body, _, _ := strings.Cut(rest, "```")
		return strings.TrimSpace(body)
	}
	readme, handoff := block("docs/internal/handoff/README.md"), block("docs/internal/audits/process-handoff.md")
	if readme != handoff {
		t.Errorf("the template of the retro differs:\nhandoff/README.md:\n%s\nprocess-handoff.md:\n%s", readme, handoff)
	}
}

// Exercise all three checks on the same document, including the example tally.
func TestRetro_UnifiedTemplate(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "docs", "internal", "handoff", "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, rest, ok := strings.Cut(string(b), "```markdown\n")
	if !ok {
		t.Fatal("missing handoff template")
	}
	body, _, _ := strings.Cut(rest, "```")
	f := syntheticHandoff(t, body)
	rs, err := readRetros(f)
	if err != nil {
		t.Fatal(err)
	}
	if err := checkRetroCount(body, rs); err != nil {
		t.Error(err)
	}
	review, err := unifiedReview(f)
	if err != nil {
		t.Fatal(err)
	}
	if p := reviewProblems(review); len(p) != 0 {
		t.Error(p)
	}
	if n, p := escapedTableProblems(f, map[string]bool{"TestRetro_Rules": true}); n != 1 || len(p) != 0 {
		t.Errorf("template: %d rows: %v", n, p)
	}
}

// roleName is the role of a heading: «Процесс · 1.3.1 и 1.4» is Процесс.
func roleName(r string) string {
	r, _, _ = strings.Cut(r, " ")
	return r
}

// testNames are the test functions of the repository, by the AST.
func testNames(t *testing.T, root string) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && strings.HasPrefix(d.Name(), ".") && path != root {
			return filepath.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		for _, decl := range f.Decls {
			if fd, ok := decl.(*ast.FuncDecl); ok && fd.Recv == nil && strings.HasPrefix(fd.Name.Name, "Test") {
				out[fd.Name.Name] = true
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// releasedVersions are the versions CHANGELOG.md has a release section
// for, each also as its minor ("1.4" for 1.4.0).
func releasedVersions(t *testing.T, root string) map[string]bool {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, "CHANGELOG.md"))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for _, m := range regexp.MustCompile(`(?m)^## \[(\d+)\.(\d+)\.(\d+)\]`).FindAllStringSubmatch(string(b), -1) {
		out[m[1]+"."+m[2]+"."+m[3]] = true
		if m[3] == "0" {
			out[m[1]+"."+m[2]] = true
		}
	}
	return out
}

func versionLess(a, b string) bool {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(pa) && i < len(pb); i++ {
		x, _ := strconv.Atoi(pa[i])
		y, _ := strconv.Atoi(pb[i])
		if x != y {
			return x < y
		}
	}
	return len(pa) < len(pb)
}

func contains(list []string, s string) bool { return indexOf(list, s) >= 0 }

func indexOf(list []string, s string) int {
	for i, v := range list {
		if v == s {
			return i
		}
	}
	return -1
}

func syntheticHandoff(t *testing.T, body string) handoffFile {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "1.12.0.md"), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	files := handoffFiles(t, dir)
	if len(files) != 1 || !files[0].unified {
		t.Fatalf("expected one unified handoff, got %v", files)
	}
	return files[0]
}

func TestRetro_UnifiedHandoff(t *testing.T) {
	const body = `# Передача
- Ретро: пунктов 1 — правил 0, проверок 1, бэклог 0, примеров 0, повторов 0, текстом 0
## Ретро
### Ретро «Документы · 1.12.0» (01.01)
- Сработало: TestRetro_Rules. Закрепить: проверка.
`
	f := syntheticHandoff(t, body)
	got, err := readRetros(f)
	if err != nil || len(got) != 1 {
		t.Fatalf("read %d retros: %v", len(got), err)
	}
	if err := checkRetroCount(body, got); err != nil {
		t.Fatal(err)
	}
	if err := checkRetroCount(strings.Replace(body, "проверок 1", "проверок 2", 1), got); err == nil {
		t.Error("accepted a count that differs from the retro")
	}
	for want, text := range map[string]string{
		"missing":          strings.Replace(body, "## Ретро\n", "", 1),
		"duplicate":        body + "## Ретро\n",
		"no retro entries": strings.Replace(body, "### Ретро", "### Запись", 1),
		"duplicate retro":  body + "### Ретро «Документы · 1.12.0» (02.01)\n",
	} {
		f.text = text
		if _, err := readRetros(f); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want %q, got %v", want, err)
		}
	}
}
