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
)

// The retro of the roles (owner's decision 27.10, docs/internal/handoff/
// README.md, «Ретро ролей»): each role writes it in handoff/<version>-
// journal.md before the handoff, and each item of it ends in a result the
// next version can see. These checks hold what the template asks (R1–R6,
// release plan 1.4.0): a retro of at most retroMaxWords words a role (R1);
// an outcome from the closed list and a reference a reader can follow (R2);
// a stumble that comes back in the next retro without the owner's decision
// (R3); an example kept past its version (R4); the count in handoff/N.md
// as the journal gives it (R5); one template in the two files that show it
// (R6).

const (
	retroMaxWords  = 150
	retroMagnitude = `(?:единиц\p{L}*|десят(?:ок|к\p{L}+)|сот(?:ен|н\p{L}+)|тысяч\p{L}*|тыс\.?|миллион\p{L}*|млн\.?|миллиард\p{L}*|млрд\.?)`
	retroUnitTail  = `(?:[ \t]+(\p{L}+)(?:$|[^\p{L}])|[ \t]*([$€₽%]))`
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
	retroCount      = regexp.MustCompile("Ретро \\(`handoff/[^`]+-journal\\.md`\\): пунктов (\\d+) — правил (\\d+)[^,]*, проверок (\\d+), бэклог (\\d+), примеров (\\d+), повторов (\\d+), текстом (\\d+)")
	retroNumber     = regexp.MustCompile(`\d`)
	retroVersionPRs = regexp.MustCompile(`объём версии:\s*(\d+)\s*PR\b`)
	retroNonCostRef = regexp.MustCompile(`(?i)#\d+|\brun\s+\d+|\bv?\d+\.\d+(?:\.\d+)?(?:-[a-z0-9.]+)?`)
	// retroCostUnitRe is the explicit allowlist of measurable cost units and
	// cost objects accepted by R2 in both numeric costs and qualitative
	// estimates.
	retroCostUnitRe = regexp.MustCompile(`(?i)^(?:` +
		// Time.
		`с|сек|секунд\p{L}*|мс|ms|мин|минут\p{L}*|ч|час(?:[ауеы]|о[вм]|ам(?:и)?|ах)?|дн(?:[яюеи]|ём|ем|ей|ям(?:и)?|ях)|ден\p{L}*|сут(?:ки|ок|к\p{L}+)|недел\p{L}*|месяц\p{L}*|h|m|s|days?|hours?|min(?:s|utes?)?|sec(?:s|onds?)?|` +
		// Tokens, size, memory.
		`токен\p{L}*|tokens?|байт\p{L}*|б|кб|мб|гб|тб|kb|mb|gb|tb|символ\p{L}*|строк\p{L}*|` +
		// Work, calls, process events.
		`пробужден\p{L}*|сесси\p{L}*|prs?|пулл\p{L}*|вызов\p{L}*|запрос\p{L}*|прогон\p{L}*|запуск\p{L}*|шаг\p{L}*|попыт\p{L}*|итерац\p{L}*|раунд\p{L}*|цикл\p{L}*|коммит\p{L}*|файл\p{L}*|тест\p{L}*|провер(?:ок|к\p{L}*)|ревью|прав(?:ок|к\p{L}*)|задач\p{L}*|инструмент\p{L}*|агент\p{L}*|ошиб(?:ок|к\p{L}*)|дефект\p{L}*|баг\p{L}*|случа(?:[йяюеи]|ем|ев|ям(?:и)?|ях)|пункт\p{L}*|обращен\p{L}*|перезапуск\p{L}*|откат\p{L}*|событи\p{L}*|уведомлен\p{L}*|сообщен\p{L}*|комментар\p{L}*|разбор\p{L}*|` +
		// Money and shares.
		`руб\p{L}*|₽|\$|€|%|процент\p{L}*|копе\p{L}*|usd|rub|eur` +
		`)$`)
	retroNumericCost  = regexp.MustCompile(`(?i)(?:^|[^\p{L}\d])\d+(?:,\d+)?\+?(?:[ \t]+` + retroMagnitude + `)*` + retroUnitTail)
	retroCostEstimate = regexp.MustCompile(`(?i)(?:^|[^\p{L}])(?:историческая\s+)?оценка:[^;.\n]*?[^\p{L}]` + retroMagnitude + `(?:[ \t]+` + retroMagnitude + `)*` + retroUnitTail)
	handoffRangePRs   = regexp.MustCompile("PR в диапазоне `[^`]+`:\\s*(\\d+)\\.")
)

type retroItem struct {
	kind, text string
}

type retro struct {
	version, role string
	words         int
	items         []retroItem
}

// retros reads the section «Ретро» of each journal, in the order of its
// versions.
func retros(t *testing.T, dir string) map[string][]retro {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join(dir, "*-journal.md"))
	out := map[string][]retro{}
	for _, f := range files {
		version := strings.TrimSuffix(filepath.Base(f), "-journal.md")
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		_, sec, ok := strings.Cut(string(b), "\n## Ретро\n")
		if !ok {
			continue
		}
		sec, _, _ = strings.Cut(sec, "\n## ")
		var cur *retro
		for _, l := range strings.Split(sec, "\n") {
			if m := retroHeading.FindStringSubmatch(l); m != nil {
				out[version] = append(out[version], retro{version: version, role: strings.TrimSpace(m[1])})
				cur = &out[version][len(out[version])-1]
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
			continue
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
		m := retroCount.FindStringSubmatch(string(b))
		if m == nil {
			flag(v+": R5 no count in handoff/"+v+".md", "the line «Ретро (`handoff/"+v+"-journal.md`): пунктов N — …»")
			continue
		}
		want := retroTally(all[v])
		var got [7]int
		for k := range got {
			got[k], _ = strconv.Atoi(m[k+1])
		}
		if got != want {
			flag(v+": R5 the count in handoff/"+v+".md is not the journal's",
				fmt.Sprintf("пунктов, правил, проверок, бэклог, примеров, повторов, текстом: %v, the journal gives %v", got, want))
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
	cleaned := retroNonCostRef.ReplaceAllString(costWithoutVolume, "; ")
	for _, m := range retroNumericCost.FindAllStringSubmatch(cleaned, -1) {
		if isRetroCostUnit(firstNonEmpty(m[1], m[2])) {
			return true
		}
	}
	return false
}

func hasRetroCostEstimate(costWithoutVolume string) bool {
	for _, m := range retroCostEstimate.FindAllStringSubmatch(costWithoutVolume, -1) {
		if isRetroCostUnit(firstNonEmpty(m[1], m[2])) {
			return true
		}
	}
	return false
}

func isRetroCostUnit(unit string) bool {
	return unit != "" && retroCostUnitRe.MatchString(unit)
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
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
