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
			name:    "ru standard body",
			lang:    i18n.RU,
			service: "dns",
			status:  500,
			body:    "Request failed",
			want:    "Cloud.ru отклонил запрос (dns API 500). Ответ облака: «Request failed»",
		},
		{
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
			wantHintSub: "--cpu 0.1 и --memory 256Mi",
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
			var ce *CloudError
			if !stderrors.As(err, &ce) || ce.Service != "container-apps" || ce.Status != 499 {
				t.Errorf("unwrapped CloudError = %+v, want container-apps 499", ce)
			}
		})
	}

	// Other container-apps 499 responses (missing app) stay unwrapped *CloudError
	// so callers still classify them as NOT_FOUND.
	t.Run("other-499-stays-unwrapped", func(t *testing.T) {
		i18n.SetLang(i18n.EN)
		err := Cloud("container-apps", 499, "Serverless with name app is not found")
		var cliErr *CLIError
		if stderrors.As(err, &cliErr) {
			t.Fatalf("expected plain *CloudError for missing app 499, got *CLIError: %+v", cliErr)
		}
		var ce *CloudError
		if !stderrors.As(err, &ce) || ce.Status != 499 {
			t.Fatalf("expected *CloudError 499, got %T (%v)", err, err)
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
