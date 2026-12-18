// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package certmanager

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
)

func TestOperationMasksCredentialsBeforeReturning(t *testing.T) {
	const opID = "00000000-0000-4000-8000-000000000001"
	c := New("fixture-client-value", "p", "")
	ctx := httpretry.WithActiveSecrets(context.Background(), "fixture-request-value")
	for _, description := range []string{
		"fixture-client-value fixture-request-value fixture-password",
		strings.Repeat("x", 70000) + " fixture-client-value",
	} {
		data, err := json.Marshal(map[string]any{
			"id": opID, "done": true, "description": description,
			"error": map[string]any{"code": 9, "password": "fixture-password"},
		})
		if err != nil {
			t.Fatal(err)
		}
		m, err := c.operation(ctx, data, http.StatusOK)
		if err != nil || m["id"] != opID || m["done"] != true || m["error"] == nil {
			t.Fatalf("lost operation identity or error: %v", err)
		}
		safe, err := json.Marshal(m)
		if err != nil || strings.Contains(string(safe), "fixture-") {
			t.Fatal("credential was not masked")
		}
	}
}

// L-17 (аудит релиза): API отказывает в списке версий без pageSize —
// 400 «PageSize: value must be inside range [1, 1000]», хотя в swagger
// параметр необязателен. Клиент шлёт pageSize=1000 и читает все страницы
// по nextPageToken.
func TestVersions_PageSizeAndPages(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/certificate/c-1/versions" {
			http.NotFound(w, r)
			return
		}
		q := r.URL.Query()
		got = append(got, q.Encode())
		if q.Get("pageSize") != "1000" {
			w.WriteHeader(400)
			_, _ = io.WriteString(w, `{"code":3,"message":"PageSize: value must be inside range [1, 1000]"}`)
			return
		}
		switch q.Get("pageToken") {
		case "":
			_, _ = io.WriteString(w, `{"versions":[{"id":"1"},{"id":"2"}],"nextPageToken":"t2"}`)
		case "t2":
			_, _ = io.WriteString(w, `{"versions":[{"id":"3"}]}`)
		default:
			w.WriteHeader(400)
		}
	}))
	defer srv.Close()

	c := New("tok", "p", srv.URL)
	out, err := c.Versions(context.Background(), "c-1")
	if err != nil {
		t.Fatal(err)
	}
	vs, _ := out["versions"].([]any)
	if len(vs) != 3 {
		t.Errorf("versions %v, want 3 from two pages", out)
	}
	if len(got) != 2 || got[0] != "pageSize=1000" || got[1] != "pageSize=1000&pageToken=t2" {
		t.Errorf("queries %v", got)
	}
}

// Сервер, повторяющий тот же токен, не зацикливает клиент: два запроса и
// ошибка «список не полон» (break r4, R4-7; раньше — успех).
func TestVersions_RepeatedTokenIsError(t *testing.T) {
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n++
		_, _ = io.WriteString(w, `{"versions":[{"id":"`+string(rune('0'+n))+`"}],"nextPageToken":"same"}`)
	}))
	defer srv.Close()
	out, err := New("tok", "p", srv.URL).Versions(context.Background(), "c-1")
	if err == nil || n != 2 {
		t.Fatalf("requests %d, err %v, out %v", n, err, out)
	}
}

func TestCertListAndVersions_PageShapes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		body   string
		status int
		want   int
	}{
		{"omitted field", `{}`, 200, 0},
		{"empty array", `{"certificates":[]}`, 200, 0},
		{"valid item", `{"certificates":[{"id":"c1","name":"tls"}]}`, 200, 1},
		{"null array", `{"certificates":null}`, 200, -1},
		{"null element", `{"certificates":[null]}`, 200, -1},
		{"null body", `null`, 200, -1},
		{"null cursor", `{"certificates":[],"nextPageToken":null}`, 200, -1},
		{"unexpected cursor", `{"certificates":[],"nextPageToken":"p2"}`, 200, -1},
		{"partial HTTP 206", `{"certificates":[]}`, http.StatusPartialContent, -1},
	} {
		t.Run("list/"+tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			got, err := New("tok", "p", srv.URL).List(context.Background(), ListOptions{})
			if tc.want < 0 {
				if got != nil || clierrors.Reason(err) != clierrors.CodeAPIError {
					t.Fatalf("got=%v err=%v, want nil and API_ERROR", got, err)
				}
			} else if err != nil || len(got) != tc.want {
				t.Fatalf("got=%v err=%v, want %d", got, err, tc.want)
			}
		})
	}

	for _, tc := range []struct {
		name  string
		body2 string
		stat2 int
	}{
		{"null body on page 2", `null`, 200},
		{"null array on page 2", `{"versions":null}`, 200},
		{"null row on page 2", `{"versions":[null]}`, 200},
		{"null cursor on page 2", `{"versions":[],"nextPageToken":null}`, 200},
		{"partial HTTP 206 on page 2", `{"versions":[]}`, http.StatusPartialContent},
		{"404 on page 2", `{"message":"gone"}`, http.StatusNotFound},
	} {
		t.Run("versions/"+tc.name, func(t *testing.T) {
			reads := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				reads++
				if reads == 1 {
					io.WriteString(w, `{"versions":[{"id":"v1"}],"nextPageToken":"p2"}`)
					return
				}
				w.WriteHeader(tc.stat2)
				io.WriteString(w, tc.body2)
			}))
			defer srv.Close()
			out, err := New("tok", "p", srv.URL).Versions(context.Background(), "c-1")
			if reads != 2 || out != nil || clierrors.Reason(err) != clierrors.CodeAPIError {
				t.Fatalf("reads=%d out=%v err=%v, want 2 reads, nil, API_ERROR", reads, out, err)
			}
		})
	}
}
