// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/minio/minio-go/v7"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

// Релизный аудит, A-003: ошибка без кода получала API_ERROR (код 5, «API
// Cloud.ru ответил ошибкой»), даже когда в облако ничего не уходило:
// stack_apply job_id=../../etc/passwd, helm с относительным repo_url.
// Теперь причина — по происхождению ошибки, коды — из docs/exit-codes.md.
func TestUncodedReason(t *testing.T) {
	exitErr := &exec.ExitError{ProcessState: new(os.ProcessState)}
	for _, tt := range []struct {
		name   string
		err    error
		fields map[string]any
		want   string
		exit   int
	}{
		// Ответ API — по HTTP-статусу.
		{"статус compute", fmt.Errorf("x: %w", &provision.StatusError{Status: 422, Body: "bad"}), nil, clierrors.CodeAPIError, 5},
		{"404 клиента сервиса", errors.New("nlb API 404: no such balancer"), nil, clierrors.CodeNotFound, 4},
		{"429 клиента сервиса", errors.New("secret API 429: slow down"), nil, clierrors.CodeAPIRateLimited, 5},
		{"5xx клиента сервиса", fmt.Errorf("create zone: %w", errors.New("dns API 500: internal")), nil, clierrors.CodeAPIError, 5},
		{"HTTP: 502", errors.New("HTTP: 502"), nil, clierrors.CodeAPIError, 5},
		// The status decides, not the words of the answer (cloud-e2e
		// 24.10, run 40123320696: pg_create met 429 ResourceExhausted «…
		// not found …» and answered NOT_FOUND, code 4). The words count
		// only for a 4xx with no code of its own.
		{"429 со словами not found", errors.New("postgresql API 429: rpc error: code = ResourceExhausted desc = reserve resources: shared cluster not found"), nil, clierrors.CodeAPIRateLimited, 5},
		{"5xx со словами not found", errors.New("kafka API 500: upstream not found"), nil, clierrors.CodeAPIError, 5},
		{"статус compute 503 со словами not found", fmt.Errorf("x: %w", &provision.StatusError{Status: 503, Body: "backend not found"}), nil, clierrors.CodeAPIError, 5},
		{"S3 503 со словами not found", fmt.Errorf("get: %w", minio.ErrorResponse{Code: "SlowDown", Message: "not found", StatusCode: 503}), nil, clierrors.CodeAPIError, 5},
		{"400 со словами not found", errors.New("vpc API 400: subnet not found"), nil, clierrors.CodeNotFound, 4},
		{"API returned status", errors.New("VM v1 was created, but the create call failed (API_ERROR: API returned status 500: x)"), nil, clierrors.CodeAPIError, 5},
		{"Organization API", &adminHTTPError{Status: 503, Msg: "down"}, nil, clierrors.CodeAPIError, 5},
		{"S3", fmt.Errorf("list buckets: %w", minio.ErrorResponse{Code: "AccessDenied", StatusCode: 403}), nil, clierrors.CodeAPIError, 5},
		{"CloudError 404", fmt.Errorf("get balancer: %w", clierrors.Cloud("nlb", 404, "no such balancer")), nil, clierrors.CodeNotFound, 4},
		{"CloudError 429", clierrors.Cloud("secret", 429, "slow down"), nil, clierrors.CodeAPIRateLimited, 5},
		{"CloudError 499 instance type", clierrors.Cloud("container-apps", 499, "Instance type by resources not found"), nil, clierrors.CodeUsage, 1},
		{"CloudError 499 missing app", clierrors.Cloud("container-apps", 499, "Serverless with name app is not found"), nil, clierrors.CodeNotFound, 4},
		{"CloudError 499 wrapped instance type", clierrors.Cloud("container-apps", 499, "upstream: Instance type by resources not found; retry later"), nil, clierrors.CodeNotFound, 4},
		{"CloudError 499 unexpected status", clierrors.Cloud("container-apps", 499, "499 Unexpected status"), nil, clierrors.CodeAPIError, 5},
		// Ответа нет — сеть.
		{"сеть", fmt.Errorf("vpc request failed: %w", &url.Error{Op: "Get", URL: "https://vpc.api.cloud.ru", Err: &net.OpError{Op: "dial", Err: errors.New("refused")}}), nil, clierrors.CodeAPIUnreachable, 1},
		{"DNS", &net.DNSError{Err: "no such host", Name: "x"}, nil, clierrors.CodeAPIUnreachable, 1},
		{"срок", fmt.Errorf("kubectl timed out after 1m30s: %w", context.DeadlineExceeded), nil, clierrors.CodeAPIUnreachable, 1},
		// Адрес, который не разобрать, — ошибка вызова, не сети.
		{"URL не разбирается", &url.Error{Op: "parse", URL: "::", Err: errors.New("missing protocol scheme")}, nil, clierrors.CodeUsage, 1},
		// Операция облака завершилась ошибкой.
		{"операция", errors.New("mk8s operation op-1 failed: quota exceeded"), nil, clierrors.CodeAPIError, 5},
		{"операция (RU)", errors.New("операция mk8s op-1 завершилась ошибкой: quota exceeded"), nil, clierrors.CodeAPIError, 5},
		{"операция в кавычках", errors.New(`mk8s operation "op-3" failed: addon install failed`), nil, clierrors.CodeAPIError, 5},
		{"операция в кавычках (RU)", errors.New(`операция mk8s "op-3" завершилась ошибкой: addon install failed`), nil, clierrors.CodeAPIError, 5},
		{"операция с экранированным ID", errors.New(`mk8s operation "op-\n3" failed: quota exceeded`), nil, clierrors.CodeAPIError, 5},
		{"операция с экранированным ID (RU)", errors.New(`операция mk8s "op-\n3" завершилась ошибкой: quota exceeded`), nil, clierrors.CodeAPIError, 5},
		// kubectl / helm.
		{"kubectl: сервер отказал", exitErr, map[string]any{"output": "Error from server (Forbidden): pods is forbidden"}, clierrors.CodeAPIError, 5},
		{"kubectl: не найдено", exitErr, map[string]any{"output": `Error from server (NotFound): pods "x" not found`}, clierrors.CodeNotFound, 4},
		{"kubectl: нет связи", exitErr, map[string]any{"output": "Unable to connect to the server: dial tcp 10.0.0.1:6443: i/o timeout"}, clierrors.CodeAPIUnreachable, 1},
		{"kubectl: неизвестный флаг", exitErr, map[string]any{"output": "error: unknown flag: --nope"}, clierrors.CodeUsage, 1},
		{"helm: относительный URL", exitErr, map[string]any{"stage": "repo add", "output": `Error: could not find protocol handler for: non-absolute URLs are not supported`}, clierrors.CodeUsage, 1},
		{"helm: прочее", exitErr, map[string]any{"output": "Error: INSTALLATION FAILED: rendered manifests contain a resource that already exists"}, clierrors.CodeAPIError, 5},
		{"kubectl не установлен", &exec.Error{Name: "kubectl", Err: exec.ErrNotFound}, nil, clierrors.CodeConfigInvalid, 2},
		// ВМ создана, но не поднялась — как у deploy_apply.
		{"ВМ provision", errors.New("VM v1 created but did not become active within 5m0s"), map[string]any{"status": "timeout", "vm_id": "v1"}, clierrors.CodeVMProvisionFailed, 1},
		// Локальные ошибки: в облако ничего не уходило.
		{"job_id", fmt.Errorf("invalid job_id %q (want stk-<10 hex digits>, as stack_plan returns)", "../../etc/passwd"), nil, clierrors.CodeUsage, 1},
		{"манифест", fmt.Errorf("invalid manifest: %w", &json.SyntaxError{}), nil, clierrors.CodeUsage, 1},
		{"ответ API не JSON", fmt.Errorf("cert_versions: parse certmanager response: %w", &json.SyntaxError{}), nil, clierrors.CodeAPIError, 5},
		{"ответ mk8s не JSON", fmt.Errorf("parse cluster: %w", &json.SyntaxError{}), nil, clierrors.CodeAPIError, 5},
		{"ответ Container Apps не JSON", fmt.Errorf("parse containers: %w", &json.SyntaxError{}), nil, clierrors.CodeAPIError, 5},
		{"каталог плагинов mk8s не JSON", fmt.Errorf("parse addon releases: %w", &json.SyntaxError{}), nil, clierrors.CodeAPIError, 5},
		{"ответ OIDC не JSON", fmt.Errorf("embed_token: OIDC token exchange failed: %w", fmt.Errorf("parse oidc token: %w", &json.SyntaxError{})), nil, clierrors.CodeAPIError, 5},
		{"ответ API не той формы", fmt.Errorf("parse vpcs: %w", &json.UnmarshalTypeError{Value: "string"}), nil, clierrors.CodeAPIError, 5},
		{"план не найден", errors.New("plan p-1 not found or expired"), nil, clierrors.CodeNotFound, 4},
		{"подбор", errors.New("no matching node flavor (cpu>=64 ram>=512); see k8s_options"), nil, clierrors.CodeUsage, 1},
	} {
		var got map[string]any
		if err := json.Unmarshal([]byte(errAnswer(tt.err, tt.fields)), &got); err != nil {
			t.Fatal(err)
		}
		if got["reason"] != tt.want {
			t.Errorf("%s: reason %v, want %s (%v)", tt.name, got["reason"], tt.want, got)
		}
		if exit := clierrors.ExitCode(clierrors.New(tt.want, "", "")); exit != tt.exit {
			t.Errorf("%s: %s exits %d, docs/exit-codes.md says %d", tt.name, tt.want, exit, tt.exit)
		}
	}
}

// Живые примеры аудита: stack_apply с чужим job_id и helm с относительным
// repo_url — USAGE до любого обращения к облаку.
func TestUncodedReason_AuditExamples(t *testing.T) {
	r := New(nilFactory)
	r.SetStateDir(t.TempDir())
	_, text, isErr := callNamed(t, r, "stack_apply", map[string]any{"job_id": "../../etc/passwd", "confirmed": true})
	if !isErr || !strings.Contains(text, `"reason": "USAGE"`) || !strings.Contains(text, "invalid job_id") {
		t.Errorf("stack_apply job_id=../../etc/passwd: %s", text)
	}
	_, text, isErr = callNamed(t, r, "k8s_helm", map[string]any{"cluster_id": "00000000-0000-4000-8000-000000000001", "action": "install", "release": "r", "chart": "repo/app", "repo_url": "charts/local", "confirmed": true})
	if !isErr || !strings.Contains(text, `"reason": "USAGE"`) || !strings.Contains(text, "repo_url") {
		t.Errorf("k8s_helm repo_url=charts/local: %s", text)
	}
	_, text, isErr = callNamed(t, r, "image_create", map[string]any{"name": "img1", "disk_id": "00000000-0000-4000-8000-000000000001", "image_metadata": "nope", "confirmed": true})
	if !isErr || !strings.Contains(text, `"reason": "USAGE"`) || !strings.Contains(text, "image_metadata") {
		t.Errorf("image_create image_metadata=nope: %s", text)
	}
}

// A service client that could not read the API's answer wraps the JSON
// error as "parse <what>: …"; in the Russian CLI the wrap is
// "разбор <что>: …" (i18n.T, 1.3.1). Both are the cloud answering wrong —
// API_ERROR, exit 5 — and a local file that does not parse stays the
// caller's. The reason must not depend on the language of the CLI: with
// the English pattern only, a gateway's HTML page in the Russian CLI was
// USAGE, exit 1 (review of #354).
func TestUncodedReason_ParseWrapInBothLanguages(t *testing.T) {
	t.Cleanup(func() { i18n.SetLang(i18n.EN) })
	syntax := &json.SyntaxError{Offset: 1}
	for _, lang := range []string{i18n.EN, i18n.RU} {
		i18n.SetLang(lang)
		for _, tt := range []struct {
			name string
			err  error
			want string
		}{
			{"service client", fmt.Errorf(i18n.T("parse clusters: %w", "разбор кластеров: %w"), syntax), clierrors.CodeAPIError},
			{"service client, field", fmt.Errorf(i18n.T("parse %s: %w", "разбор %s: %w"), "zones", syntax), clierrors.CodeAPIError},
			{"wrapped again", fmt.Errorf(i18n.T("list versions: %w", "список версий: %w"),
				fmt.Errorf(i18n.T("parse response: %w", "разбор ответа: %w"), syntax)), clierrors.CodeAPIError},
			{"local job file", fmt.Errorf("parse job %s: %w", "abc-1", syntax), clierrors.CodeUsage},
		} {
			if got := uncodedReason(tt.err, nil); got != tt.want {
				t.Errorf("%s/%s: %q → %s, want %s", lang, tt.name, tt.err, got, tt.want)
			}
		}
	}
}
