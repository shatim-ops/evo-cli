// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package workflows

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The review of Qwen comes by itself only on a PR that touches the rules of
// the workflows (.github/, internal/workflows/) or the code of secrets and
// consent; /qwen review runs on any; critical, high and secrets, consent and
// workflows are findings beyond the cap of five (owner's decision 29.10,
// audit #578, item 9; before — #485, П1 (б)); on a push to a PR it comes
// when the push changes a sensitive path of the PR's diff — a merge of the
// base does not count (owner's decision 03.11, refining #578). ci tests the
// choice with git and gh faked (qwen_review_scope_test.sh), and the script
// holds it.
func TestWorkflows_QwenReviewScope(t *testing.T) {
	if !runsStep(readWorkflows(t)["ci.yml"], ".github/scripts/qwen_review_scope_test.sh") {
		t.Error("ci: which PRs Qwen reviews is not tested (qwen_review_scope_test.sh)")
	}
	s := qwenScript(t)
	for _, want := range []string{".github/* | internal/workflows/*) found=1", "*_test.go) ;;",
		`comm -12 <(sort -u <<<"$changed") <(sort -u <<<"$pushed")`,
		`"${COMMENT_ID:-}"`, "не больше пяти находок", "«Гипотезы»", "всегда находкой, даже сверх пяти"} {
		if !strings.Contains(s, want) {
			t.Errorf("qwen-review.sh: no %s — the scope or the cap of #485 is gone", want)
		}
	}
}

// The scope of the review that comes by itself names the code of secrets
// and consent, and every path of it is there: a file renamed out of the
// list would leave its changes without review.
func TestWorkflows_QwenScopeCoversSensitiveCode(t *testing.T) {
	s := qwenScript(t)
	for file := range sensitiveCode {
		if !strings.Contains(s, file) {
			t.Errorf("qwen-review.sh: %s, code of secrets or consent, is not in the scope of the review", file)
		}
	}
	for _, dir := range []string{"internal/auth", "internal/confirm", "internal/config", "internal/gateway"} {
		if !strings.Contains(s, dir+"/*") {
			t.Errorf("qwen-review.sh: %s/* is not in the scope of the review", dir)
		}
	}
}

func qwenScript(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", ".github", "scripts", "qwen-review.sh"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestWorkflows_QwenScopeFindsPolicyCode(t *testing.T) {
	s := qwenScript(t)
	for rel, why := range policyFiles(t) {
		dir := filepath.ToSlash(filepath.Dir(rel))
		if !strings.Contains(s, rel) && !strings.Contains(s, dir+"/*") {
			t.Errorf("%s %s, but is not in the scope of the review", rel, why)
		}
	}
}
