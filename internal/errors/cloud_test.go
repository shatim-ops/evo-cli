// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package errors

import (
	stderrors "errors"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/i18n"
)

func TestCloudError_FormattingByLanguage(t *testing.T) {
	old := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(old) })

	cases := []struct {
		name    string
		lang    string
		service string
		status  int
		body    string
		want    string
	}{
		{
			name:    "en standard body",
			lang:    i18n.EN,
			service: "dns",
			status:  500,
			body:    "Request failed",
			want:    "dns API 500: Request failed",
		},
		{
			name:    "en empty body",
			lang:    i18n.EN,
			service: "vpc",
			status:  502,
			body:    "",
			want:    "vpc API 502: ",
		},
		{
			name:    "en whitespace body",
			lang:    i18n.EN,
			service: "vpc",
			status:  503,
			body:    "   \n\t ",
			want:    "vpc API 503:    \n\t ",
		},
		{
			name:    "ru standard body",
			lang:    i18n.RU,
			service: "dns",
			status:  500,
			body:    "Request failed",
			want:    "Ошибка DNS (dns API 500). Запрос мог выполниться. Ответ облака: «Request failed»",
		},
		{
			name: "ru DNS empty body", lang: i18n.RU, service: "dns", status: 500, want: "Ошибка DNS (dns API 500). Запрос мог выполниться.",
		}, {
			name:    "ru empty body",
			lang:    i18n.RU,
			service: "vpc",
			status:  502,
			body:    "",
			want:    "Cloud.ru отклонил запрос (vpc API 502).",
		},
		{
			name:    "ru whitespace body",
			lang:    i18n.RU,
			service: "vpc",
			status:  503,
			body:    "   \n\t ",
			want:    "Cloud.ru отклонил запрос (vpc API 503).",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			i18n.SetLang(tc.lang)
			err := Cloud(tc.service, tc.status, tc.body)
			if got := err.Error(); got != tc.want {
				t.Errorf("Error() = %q, want %q", got, tc.want)
			}
			var ce *CloudError
			if !stderrors.As(err, &ce) {
				t.Fatalf("errors.As(*CloudError) = false for %T", err)
			}
			if ce.Service != tc.service || ce.Status != tc.status || ce.Body != tc.body {
				t.Errorf("CloudError = %+v, want {%s %d %q}", ce, tc.service, tc.status, tc.body)
			}
		})
	}
}

func TestCloudKnown_ContainerApps499InstanceType(t *testing.T) {
	old := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(old) })

	for _, tc := range []struct {
		lang        string
		wantMsg     string
		wantHintSub string
	}{
		{
			lang:        i18n.EN,
			wantMsg:     "container-apps API 499: Instance type by resources not found",
			wantHintSub: "cpu=0.1, memory=256Mi",
		},
		{
			lang:        i18n.RU,
			wantMsg:     "Cloud.ru отклонил запрос (container-apps API 499). Ответ облака: «Instance type by resources not found»",
			wantHintSub: "cpu=0.1, memory=256Mi",
		},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			i18n.SetLang(tc.lang)
			err := Cloud("container-apps", 499, "Instance type by resources not found")

			var cliErr *CLIError
			if !stderrors.As(err, &cliErr) {
				t.Fatalf("expected *CLIError, got %T", err)
			}
			if cliErr.Code != CodeUsage {
				t.Errorf("Code = %q, want %q", cliErr.Code, CodeUsage)
			}
			if got := ExitCode(err); got != ExitGeneral {
				t.Errorf("ExitCode = %d, want %d", got, ExitGeneral)
			}
			if got := Reason(err); got != CodeUsage {
				t.Errorf("Reason = %q, want %q", got, CodeUsage)
			}
			if cliErr.Message != tc.wantMsg {
				t.Errorf("Message = %q, want %q", cliErr.Message, tc.wantMsg)
			}
			if !strings.Contains(cliErr.Hint, tc.wantHintSub) {
				t.Errorf("Hint = %q, want substring %q", cliErr.Hint, tc.wantHintSub)
			}
			if !strings.Contains(cliErr.Hint, "https://cloud.ru/docs/container-apps-evolution/ug/topics/quickstart") {
				t.Errorf("Hint = %q, want quickstart documentation URL", cliErr.Hint)
			}
			if strings.Contains(cliErr.Hint, "--cpu") || strings.Contains(cliErr.Hint, "--memory") {
				t.Errorf("Hint = %q, must not leak CLI flags --cpu/--memory", cliErr.Hint)
			}
			var ce *CloudError
			if !stderrors.As(err, &ce) || ce.Service != "container-apps" || ce.Status != 499 {
				t.Errorf("unwrapped CloudError = %+v, want container-apps 499", ce)
			}
		})
	}

	t.Run("case-and-whitespace-exact-match", func(t *testing.T) {
		i18n.SetLang(i18n.EN)
		err := Cloud("container-apps", 499, "  instance type by resources not found \n")
		var cliErr *CLIError
		if !stderrors.As(err, &cliErr) || cliErr.Code != CodeUsage || ExitCode(err) != ExitGeneral {
			t.Fatalf("expected USAGE/1 for trimmed exact match, got %v", err)
		}
	})

	t.Run("substring-wrapper-does-not-get-usage", func(t *testing.T) {
		i18n.SetLang(i18n.EN)
		err := Cloud("container-apps", 499, "upstream: Instance type by resources not found; retry later")
		var cliErr *CLIError
		if stderrors.As(err, &cliErr) {
			t.Fatalf("expected non-exact 499 substring not to match USAGE rule, got *CLIError: %+v", cliErr)
		}
		var ce *CloudError
		if !stderrors.As(err, &ce) || ce.Status != 499 {
			t.Fatalf("expected *CloudError 499, got %T (%v)", err, err)
		}
	})

	// Other container-apps 499 responses stay unwrapped *CloudError so callers
	// classify missing apps as NOT_FOUND and unexpected responses as API_ERROR.
	t.Run("other-499-stays-unwrapped", func(t *testing.T) {
		i18n.SetLang(i18n.EN)
		for _, body := range []string{
			"Serverless with name app is not found",
			"499 Unexpected status",
		} {
			err := Cloud("container-apps", 499, body)
			var cliErr *CLIError
			if stderrors.As(err, &cliErr) {
				t.Fatalf("body %q: expected plain *CloudError, got *CLIError: %+v", body, cliErr)
			}
			var ce *CloudError
			if !stderrors.As(err, &ce) || ce.Status != 499 {
				t.Fatalf("body %q: expected *CloudError 499, got %T (%v)", body, err, err)
			}
		}
	})
}

func TestCloudNote_PreservesMessageAndExposesStatus(t *testing.T) {
	err := CloudNote(CodeAPIError, "audit", 403, "no access to audit logs", "check role")
	var cliErr *CLIError
	if !stderrors.As(err, &cliErr) {
		t.Fatalf("expected *CLIError, got %T", err)
	}
	if cliErr.Code != CodeAPIError || cliErr.Message != "no access to audit logs (audit API 403)" || cliErr.Hint != "check role" {
		t.Errorf("CLIError = %+v", cliErr)
	}
	var ce *CloudError
	if !stderrors.As(err, &ce) || ce.Service != "audit" || ce.Status != 403 {
		t.Errorf("CloudError = %+v, want audit 403", ce)
	}
}

func TestCloud_HTTP408ReturnsUnknownOutcomeHint(t *testing.T) {
	old := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(old) })

	for _, tc := range []struct {
		name        string
		lang        string
		body        string
		wantMsg     string
		wantMsgSub  []string
		wantHintSub []string
		forbid      []string
	}{
		{
			name:        "en non-empty body",
			lang:        i18n.EN,
			body:        "gateway timeout",
			wantMsg:     "vpc API 408 (request timed out): gateway timeout",
			wantMsgSub:  []string{"408", "timed out"},
			wantHintSub: []string{"outcome is unknown", "before retrying"},
			forbid:      []string{"refused", "rejected", "отклонил запрос", "Отказ"},
		},
		{
			name:        "en empty body",
			lang:        i18n.EN,
			body:        "",
			wantMsg:     "vpc API 408: request timed out",
			wantMsgSub:  []string{"408", "timed out"},
			wantHintSub: []string{"outcome is unknown", "before retrying"},
			forbid:      []string{"refused", "rejected", "отклонил запрос", "Отказ"},
		},
		{
			name:        "ru non-empty body",
			lang:        i18n.RU,
			body:        "gateway timeout",
			wantMsg:     "Истёк таймаут запроса (vpc API 408). Ответ облака: «gateway timeout»",
			wantMsgSub:  []string{"408", "таймаут"},
			wantHintSub: []string{"исход операции неизвестен", "перед повтором"},
			forbid:      []string{"отклонил запрос", "Отказ", "refused", "rejected"},
		},
		{
			name:        "ru empty body",
			lang:        i18n.RU,
			body:        "",
			wantMsg:     "Истёк таймаут запроса (vpc API 408).",
			wantMsgSub:  []string{"408", "таймаут"},
			wantHintSub: []string{"исход операции неизвестен", "перед повтором"},
			forbid:      []string{"отклонил запрос", "Отказ", "refused", "rejected"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			i18n.SetLang(tc.lang)
			err := Cloud("vpc", 408, tc.body)

			var cliErr *CLIError
			if !stderrors.As(err, &cliErr) {
				t.Fatalf("expected *CLIError for 408, got %T (%v)", err, err)
			}
			if cliErr.Code != CodeAPIError {
				t.Errorf("Code = %q, want %q", cliErr.Code, CodeAPIError)
			}
			if got := ExitCode(err); got != ExitAPI {
				t.Errorf("ExitCode = %d, want %d", got, ExitAPI)
			}
			if cliErr.Message != tc.wantMsg {
				t.Errorf("Message = %q, want %q", cliErr.Message, tc.wantMsg)
			}
			for _, sub := range tc.wantMsgSub {
				if !strings.Contains(strings.ToLower(cliErr.Message), strings.ToLower(sub)) {
					t.Errorf("Message = %q, want substring %q", cliErr.Message, sub)
				}
			}
			for _, sub := range tc.wantHintSub {
				if !strings.Contains(cliErr.Hint, sub) {
					t.Errorf("Hint = %q, want substring %q", cliErr.Hint, sub)
				}
			}
			full := cliErr.Message + "\n" + cliErr.Hint + "\n" + err.Error()
			for _, bad := range tc.forbid {
				if strings.Contains(full, bad) {
					t.Errorf("HTTP 408 must not contain %q in:\n%s", bad, full)
				}
			}
			var ce *CloudError
			if !stderrors.As(err, &ce) || ce.Service != "vpc" || ce.Status != 408 {
				t.Errorf("CloudError = %+v, want vpc 408", ce)
			}
		})
	}
}

func TestCloudRedirectDoesNotClaimRefusal(t *testing.T) {
	old := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(old) })
	i18n.SetLang(i18n.RU)
	err := Cloud("vpc", 307, "proxy page")
	var refusal *CloudError
	var unknown *UnknownResponseError
	if stderrors.As(err, &refusal) || !stderrors.As(err, &unknown) || unknown.Status != 307 || Reason(err) != CodeAPIError {
		t.Fatalf("redirect: %v", err)
	}
	if strings.Contains(err.Error(), "proxy page") || !strings.Contains(err.Error(), "Исход операции неизвестен") {
		t.Fatalf("redirect message: %v", err)
	}
}
