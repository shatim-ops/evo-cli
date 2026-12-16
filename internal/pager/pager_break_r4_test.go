// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package pager

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)

// Повтор токена обрывает список. Это не конец выборки: ошибка, и запросов
// конечное число.
func TestBreakR4_R4_6_RepeatedTokenIsError(t *testing.T) {
	n := 0
	more, err := Upto(10, func(token string) (string, error) {
		n++
		return "page-a", nil
	})
	if err == nil {
		t.Fatalf("repeated token ended the list: more=%v after %d fetches", more, n)
	}
	if n > 3 {
		t.Fatalf("fetches = %d, the walk is not bounded", n)
	}
}

func TestObjectPageOptionalFieldsAndRawTypes(t *testing.T) {
	type row struct {
		ID string `json:"id"`
	}
	for _, tc := range []struct {
		name, body string
		rows       int
		next       string
	}{
		{"omitted", `{}`, 0, ""}, {"empty", `{"items":[],"cursor":""}`, 0, ""},
		{"intermediate", `{"items":[],"cursor":"more"}`, 0, "more"},
		{"typed rows", `{"items":[{"id":"one"}],"cursor":"more"}`, 1, "more"},
		{"empty body", "", -1, ""}, {"null page", `null`, -1, ""}, {"bare array", `[]`, -1, ""},
		{"null list", `{"items":null}`, -1, ""}, {"non-array", `{"items":{}}`, -1, ""},
		{"null row", `{"items":[{"id":"one"},null]}`, -1, ""}, {"scalar row", `{"items":[42]}`, -1, ""},
		{"invalid row field", `{"items":[{"id":9}]}`, -1, ""},
		{"null cursor", `{"items":[{"id":"one"}],"cursor":null}`, -1, ""}, {"numeric cursor", `{"cursor":1}`, -1, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows, cursor, err := ObjectPage[row]([]byte(tc.body), "items", "cursor")
			if tc.rows < 0 {
				if rows != nil || cursor != "" || clierrors.Reason(err) != clierrors.CodeAPIError {
					t.Fatalf("partial page: %v %q %v", rows, cursor, err)
				}
			} else if err != nil || len(rows) != tc.rows || cursor != tc.next || len(rows) > 0 && rows[0].ID != "one" {
				t.Fatalf("valid page: %v %q %v", rows, cursor, err)
			}
		})
	}
}

func TestPageStatusPreservesScopeOfNotFound(t *testing.T) {
	serviceErr := errors.New("service refusal")
	for _, tc := range []struct {
		status       int
		continuation bool
		outcome      string
	}{
		{http.StatusOK, false, "complete"}, {http.StatusOK, true, "complete"},
		{http.StatusPartialContent, false, "incomplete"}, {http.StatusNoContent, true, "incomplete"},
		{http.StatusNotFound, false, "service"}, {http.StatusNotFound, true, "incomplete"},
		{http.StatusForbidden, false, "service"}, {http.StatusForbidden, true, "service"},
	} {
		err := PageStatus(tc.status, []byte("body"), tc.continuation, func(status int, data []byte) error {
			if status != tc.status || string(data) != "body" {
				t.Fatal("service lost status or body")
			}
			return serviceErr
		})
		if tc.outcome == "complete" && err != nil || tc.outcome == "service" && !errors.Is(err, serviceErr) || tc.outcome == "incomplete" && clierrors.Reason(err) != clierrors.CodeAPIError {
			t.Errorf("HTTP %d continuation=%t: %v", tc.status, tc.continuation, err)
		}
	}
}

func TestObjectPageAliases(t *testing.T) {
	alias := PageFields{Items: "service_accounts", Token: "next_page_token"}
	for _, tc := range []struct {
		body  string
		valid bool
	}{
		{`{"service_accounts":[{"id":"one"}],"next_page_token":"more"}`, true},
		{`{"serviceAccounts":[{"id":"one"}],"next_page_token":"more"}`, true},
		{`{"serviceAccounts":[],"service_accounts":[{"id":"one"}]}`, false},
		{`{"nextPageToken":"","next_page_token":"more"}`, false},
	} {
		rows, next, err := ObjectPage[map[string]any]([]byte(tc.body), "serviceAccounts", "nextPageToken", alias)
		if tc.valid {
			if err != nil || len(rows) != 1 || rows[0]["id"] != "one" || next != "more" {
				t.Fatalf("valid aliases: %v %q %v", rows, next, err)
			}
		} else if err == nil || rows != nil || next != "" {
			t.Fatalf("ambiguous aliases: %v %q %v", rows, next, err)
		}
	}
}

func TestNoNewItemsRussianParameterNames(t *testing.T) {
	defer i18n.SetLang(i18n.Lang())
	i18n.SetLang(i18n.RU)
	for _, tc := range []struct {
		name  string
		read  int
		total int
		want  string
	}{
		{"unknown total", 10, -1, "страница повторяет уже прочитанные объекты (10): сервер игнорирует offset или page_token"},
		{"known total", 10, 25, "страница повторяет уже прочитанные объекты (10 из 25): сервер игнорирует offset или page_token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := NoNewItems(tc.read, tc.total)
			if clierrors.Reason(err) != clierrors.CodeAPIError {
				t.Fatalf("reason = %q, want %q", clierrors.Reason(err), clierrors.CodeAPIError)
			}
			if !strings.Contains(err.Message, tc.want) {
				t.Errorf("message = %q, want substring %q", err.Message, tc.want)
			}
			if strings.Contains(err.Message, "токен страницы") {
				t.Errorf("message mixes offset with translated token phrase: %q", err.Message)
			}
		})
	}
}

func TestD119_ObjectPageRejectsUnprovenErrorPayload(t *testing.T) {
	for _, tc := range []struct {
		name   string
		body   string
		strict bool
		wantOK bool
	}{
		{"empty protobuf object non-strict", `{}`, false, true},
		{"empty protobuf object strict", `{}`, true, true},
		{"cursor only strict", `{"nextPageToken":"p2"}`, true, true},
		{"empty array with null error strict", `{"records":[],"error":null,"code":0,"message":""}`, true, true},
		{"http 200 message non-strict", `{"message":"catalog temporarily unavailable"}`, false, false},
		{"http 200 message strict", `{"message":"catalog temporarily unavailable"}`, true, false},
		{"http 200 error strict", `{"error":"temporarily unavailable"}`, true, false},
		{"http 200 code+message strict", `{"code":14,"message":"unavailable"}`, true, false},
		{"unrelated non-empty object strict", `{"other_field":[]}`, true, false},
		{"empty array with error object non-strict", `{"records":[],"error":{"code":14,"message":"unavailable"}}`, false, false},
		{"empty array with error object strict", `{"records":[],"error":{"code":14,"message":"unavailable"}}`, true, false},
		{"empty array with message strict", `{"records":[],"message":"catalog temporarily unavailable"}`, true, false},
		{"empty array with non-zero code strict", `{"records":[],"code":14}`, true, false},
		{"empty array with errors list strict", `{"records":[],"errors":[{"message":"partial"}]}`, true, false},
		{"non-empty array with error object strict", `{"records":[{"id":"r1"}],"error":{"code":14,"message":"partial"}}`, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			if tc.strict {
				ctx = WithStrictEmpty(ctx)
			}
			rows, next, err := ObjectPageCtx[map[string]any](ctx, []byte(tc.body), "records", "nextPageToken")
			if tc.wantOK {
				if err != nil {
					t.Fatalf("D119: expected valid empty protobuf page for %s, got err=%v", tc.body, err)
				}
			} else if rows != nil || next != "" || clierrors.Reason(err) != clierrors.CodeAPIError {
				t.Fatalf("D119: unproven page %s must fail with API_ERROR, got rows=%v next=%q err=%v", tc.body, rows, next, err)
			}
		})
	}
}
