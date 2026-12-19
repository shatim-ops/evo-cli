// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/shatim-ops/evo-cli/internal/i18n"
)

func TestRedisOperation_WaitAcrossSurfaces(t *testing.T) {
	w, _ := withJSONWorld(t)
	defer i18n.SetLang(i18n.Lang())
	const (
		clusterID      = "00000000-0000-4000-8000-000000000022"
		resourceStatus = "READY\ncloud-status"
	)
	var done bool
	var latestDeadline time.Time
	fallback := w.rt.extra
	w.rt.extra = func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "redis.api.cloud.ru" {
			return fallback(r)
		}
		if latestDeadline.IsZero() {
			latestDeadline = time.Now().Add(time.Second)
		}
		deadline, ok := r.Context().Deadline()
		if r.Method != http.MethodGet || !ok || deadline.After(latestDeadline) {
			t.Errorf("%s %s: expected a read within --wait-seconds 1, deadline %v", r.Method, r.URL.Path, deadline)
		}
		switch r.URL.Path {
		case "/v1/operations/" + parityVM:
			if done {
				return contractRT{200, fmt.Sprintf(`{"id":%q,"resource_id":%q,"done":true,"error":{"code":8,"message":"quota exceeded"}}`, parityVM, clusterID)}.RoundTrip(r)
			}
			return contractRT{200, fmt.Sprintf(`{"id":%q,"resource_id":%q,"done":false}`, parityVM, clusterID)}.RoundTrip(r)
		case "/v1/clusters/" + clusterID:
			return contractRT{200, fmt.Sprintf(`{"id":%q,"status":%q}`, clusterID, resourceStatus)}.RoundTrip(r)
		default:
			return fallback(r)
		}
	}
	args := []string{"redis", "operation", parityVM, "--wait-seconds", "1"}
	for _, lang := range []string{i18n.RU, i18n.EN} {
		t.Run(lang, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				t.Setenv("EVO_LANG", lang)
				i18n.SetLang(lang)
				latestDeadline = time.Time{}
				newProcess()
				out, stderr, code := runDeleteCLIContext(t, t.Context(), args...)
				if code != 0 {
					t.Fatalf("exit %d: %s", code, stderr)
				}
				if !strings.Contains(stderr, i18n.T("(running)", "(выполняется)")) || strings.Contains(stderr, "done=false") {
					t.Errorf("missing localized progress in %q", stderr)
				}
				for _, fragment := range []string{parityVM, "READY", "cloud-status", i18n.T("last check", "последней проверке")} {
					if !strings.Contains(out, fragment) {
						t.Errorf("missing %q in %s", fragment, out)
					}
				}
				if strings.Contains(out, resourceStatus) || strings.Contains(out, "_untrusted") {
					t.Errorf("raw cloud status or machine marker in human output: %q", out)
				}
				if lang == i18n.RU && (!strings.Contains(out, "Завершена") || !strings.Contains(out, "Состояние ресурса") || strings.Contains(out, "resource_status")) {
					t.Errorf("Russian operation labels: %s", out)
				}
			})
		})
	}

	// runCLI and callStdioTool exercise startup's language selection. The
	// process signal handler they install runs outside a synctest bubble.
	for _, tc := range []struct {
		name string
		done bool
	}{{"pending JSON", false}, {"quota failure JSON", true}} {
		t.Run(tc.name, func(t *testing.T) {
			done = tc.done
			t.Setenv("EVO_LANG", i18n.RU)
			i18n.SetLang(i18n.RU)
			latestDeadline = time.Time{}
			newProcess()
			code, out, stderr := runCLI(t, "", append(args, "--json")...)
			if code != 0 {
				t.Fatalf("JSON exit %d, stdout %q, stderr %q", code, out, stderr)
			}
			latestDeadline = time.Time{}
			a := callStdioTool(t, "redis_operation", map[string]any{"operation_id": parityVM, "wait_seconds": 1})
			got := parseObject(out)
			if a.isErr || !reflect.DeepEqual(got, parseObject(a.text)) {
				t.Fatalf("CLI %s, MCP isError=%t %s", out, a.isErr, a.text)
			}
			if got["done"] != done || got["id"] != parityVM || got["resource_id"] != clusterID || got["resource_status"] != resourceStatus ||
				got["elapsed_note"] != "the operation carries no time of its creation" {
				t.Fatalf("incorrect operation or language: %s", out)
			}
			wantMarkers := []string{"id", "resource_id", "done", "resource_status"}
			if done {
				wantMarkers = append(wantMarkers, "error", "hint")
				if !reflect.DeepEqual(got["details"], map[string]any{"cause": "quota", "platform_code": float64(8)}) {
					t.Errorf("missing quota classification: %s", out)
				}
			} else if got["still_running"] != true || got["note"] != "The wait expired. The operation was still running at the last check. Check again with the same ID." {
				t.Errorf("missing pending state or English waiting note: %s", out)
			}
			marked, _ := got["_untrusted"].([]any)
			if len(marked) != len(wantMarkers) {
				t.Errorf("_untrusted %v, want exactly %v", marked, wantMarkers)
			}
			for _, key := range wantMarkers {
				if !slices.Contains(marked, any(key)) {
					t.Errorf("field %s missing from _untrusted %v", key, marked)
				}
			}
		})
	}
}
