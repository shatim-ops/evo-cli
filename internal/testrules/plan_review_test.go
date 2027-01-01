// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package testrules

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The plan review (owner's decision 29.10, docs/internal/handoff/README.md,
// «Сводка плана»): every release session that closes writes what of the
// plan is done, what lags behind and what to do with it; the owner decides
// the lagging rows in one issue with a default for each. The retro is one
// per role and version (owner's decision 29.10, #578), so a review is told
// by its own heading, not paired with a retro. These checks hold what the
// template asks: a version with a retro of «релиз» from planReviewSince on
// has a review, and no two reviews share a heading (S1); the counts of the version and of
// the next one, what the session added and, in journals, the issue (S2); a row
// that names its plan line and ends in a default from the closed list
// (S3); at most planReviewMaxRows rows, so that the owner reads it (S4).

const (
	planReviewSince   = "1.5"
	planReviewMaxRows = 12
)

var (
	planReviewHeading = regexp.MustCompile(`^### Сводка плана «релиз · ([^»]+)» (\(.*\))$`)
	releaseRetro      = regexp.MustCompile(`^### Ретро «релиз · ([^»]+)» (\(.*\))$`)
	planReviewCount   = regexp.MustCompile(`^- \d+\.\d+(?:\.\d+)?: строк \d+ — сделано \d+, в PR \d+, не начато \d+`)
	planReviewNext    = regexp.MustCompile(`^- \d+\.\d+(?:\.\d+)?, следующая: строк \d+ — в PR \d+, не начато \d+; первым блоком — \S`)
	planReviewNew     = regexp.MustCompile(`^- Новое за сессию: строк \d+`)
	planReviewIssue   = regexp.MustCompile(`^- Решения владельца: (?:#\d+|нет отстающих)`)
	planReviewRef     = regexp.MustCompile("`release-plan\\.md:\\d+`|#\\d+")
	planReviewDefault = regexp.MustCompile(`^(?:держим|в \d+\.\d+(?:\.\d+)?|снять)(?:$|[\s,])`)
)

type planReview struct {
	key     string // version and the parentheses of the heading
	lines   []string
	unified bool
	twice   bool // another review has the same heading
}

// A unified handoff has one summary for the whole version.
func unifiedReview(f handoffFile) (planReview, error) {
	body, err := f.section("Сводка плана")
	if err != nil {
		return planReview{}, err
	}
	return planReview{key: f.version, unified: true, lines: strings.Split(body, "\n")}, nil
}

func planReviews(t *testing.T, dir string) (reviews map[string]planReview, retros []string) {
	t.Helper()
	reviews = map[string]planReview{}
	for _, f := range handoffFiles(t, dir) {
		if f.unified {
			r, err := unifiedReview(f)
			if err != nil {
				t.Error(err)
				continue
			}
			reviews[r.key] = r
			continue
		}
		var cur string
		for _, l := range strings.Split(f.text, "\n") {
			if m := releaseRetro.FindStringSubmatch(l); m != nil {
				retros = append(retros, m[1]+" "+m[2])
			}
			if strings.HasPrefix(l, "#") {
				cur = ""
			}
			if m := planReviewHeading.FindStringSubmatch(l); m != nil {
				cur = m[1] + " " + m[2]
				_, seen := reviews[cur]
				reviews[cur] = planReview{key: cur, twice: seen}
				continue
			}
			if cur != "" {
				r := reviews[cur]
				r.lines = append(r.lines, l)
				reviews[cur] = r
			}
		}
	}
	return reviews, retros
}

func TestPlanReview_Rules(t *testing.T) {
	dir := filepath.Join("..", "..", "docs", "internal", "handoff")
	reviews, retros := planReviews(t, dir)
	reviewed := map[string]bool{}
	for key := range reviews {
		version, _, _ := strings.Cut(key, " ")
		reviewed[version] = true
	}
	for _, key := range retros {
		version, _, _ := strings.Cut(key, " ")
		if !versionLess(version, planReviewSince) && !reviewed[version] {
			t.Errorf("S1: «релиз · %s» has a retro and no «### Сводка плана «релиз · %s» (<дата, сессия>)» (handoff/README.md, «Сводка плана»)", version, version)
		}
	}

	for _, r := range reviews {
		for _, p := range reviewProblems(r) {
			t.Error(p)
		}
	}
}

func reviewProblems(r planReview) []string {
	var problems []string
	report := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	key := r.key
	if r.twice {
		report("S1 %s: two reviews share the heading — name the session in the parentheses", key)
	}
	need := map[string]*regexp.Regexp{
		"the counts of the version": planReviewCount,
		"the counts of the next":    planReviewNext,
		"what the session added":    planReviewNew,
	}
	if !r.unified {
		need["the owner's issue"] = planReviewIssue
	}
	for what, re := range need {
		count := 0
		for _, line := range r.lines {
			if re.MatchString(line) {
				count++
			}
		}
		if count == 0 {
			report("S2 %s: no line with %s (handoff/README.md, «Сводка плана»)", key, what)
		} else if r.unified && count > 1 {
			report("S2 %s: duplicate line with %s", key, what)
		}
	}
	rows := 0
	for _, l := range r.lines {
		cells, ok := planReviewRow(l)
		if !ok {
			continue
		}
		rows++
		if !planReviewRef.MatchString(cells[0]) {
			report("S3 %s: a row names no plan line (`release-plan.md:N` or #N): %s", key, l)
		}
		if !planReviewDefault.MatchString(cells[len(cells)-1]) {
			report("S3 %s: a row ends in no default (держим, в <версия>, снять): %s", key, l)
		}
	}
	if rows > planReviewMaxRows {
		report("S4 %s: %d lagging rows, at most %d — group them", key, rows, planReviewMaxRows)
	}

	return problems
}

// planReviewRow are the cells of a body row of the table, false for the
// header, the rule and any other line.
func planReviewRow(l string) ([]string, bool) {
	if !strings.HasPrefix(l, "| ") || strings.HasPrefix(l, "|---") || strings.HasPrefix(l, "| Отстаёт") {
		return nil, false
	}
	parts := strings.Split(strings.Trim(l, "| "), " | ")
	if len(parts) < 2 {
		return nil, false
	}
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	return parts, true
}

// The template of the review is the one the journals follow.
func TestPlanReview_TemplateFollowsTheRules(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "docs", "internal", "handoff", "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, rest, ok := strings.Cut(string(b), "### Сводка плана «релиз · <версия>» (<дата>)\n")
	if !ok {
		t.Fatal("handoff/README.md: no template of the plan review")
	}
	body, _, _ := strings.Cut(rest, "```")
	filled := strings.NewReplacer(
		"<версия>", "1.5", "<следующая>", "1.6", "<N>", "10", "<A>", "1", "<B>", "2", "<C>", "3",
		"<K>", "4", "<откуда>", "аудит", "<блок>", "слепые зоны", "<строка>", "12", "<суть>", "что",
		"<роль>", "разработка", "<почему стоит>", "ждёт пробы", "<умолчание>", "в 1.6", "#<issue>", "#1",
	).Replace(body)
	for _, p := range reviewProblems(planReview{key: "template", lines: strings.Split(filled, "\n")}) {
		t.Error(p)
	}
}

func TestPlanReview_UnifiedHandoff(t *testing.T) {
	const body = `## Сводка плана
- 1.12.0: строк 3 — сделано 3, в PR 0, не начато 0.
- 1.13, следующая: строк 1 — в PR 0, не начато 1; первым блоком — справка.
- Новое за сессию: строк 1.
`
	f := syntheticHandoff(t, body)
	r, err := unifiedReview(f)
	if err != nil {
		t.Fatal(err)
	}
	if got := reviewProblems(r); len(got) != 0 {
		t.Fatal(got)
	}
	r.unified = false
	if got := reviewProblems(r); len(got) != 1 || !strings.Contains(got[0], "issue") {
		t.Errorf("journal without issue: %v", got)
	}
	r.unified = true
	r.lines = append(r.lines, "- Новое за сессию: строк 2.")
	if got := reviewProblems(r); len(got) != 1 || !strings.Contains(got[0], "duplicate") {
		t.Errorf("duplicate additions: %v", got)
	}
	r.lines = r.lines[:3]
	if got := reviewProblems(r); len(got) != 1 || !strings.Contains(got[0], "session added") {
		t.Errorf("missing additions: %v", got)
	}
	for _, text := range []string{"# Передача", body + body} {
		f.text = text
		if _, err := unifiedReview(f); err == nil {
			t.Errorf("accepted missing or duplicate review in %q", text)
		}
	}
}
