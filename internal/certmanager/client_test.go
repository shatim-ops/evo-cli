// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package certmanager

import (
	"context"
	"encoding/base64"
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
		m, err := c.receipt(ctx, data, http.StatusOK)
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

func TestImportMasksReflectedPrivateKey(t *testing.T) {
	const (
		id     = "00000000-0000-4000-8000-000000000022"
		token  = "client-auth-probe"
		active = "request-credential-probe"
	)
	key := base64.StdEncoding.EncodeToString([]byte("opaque-key-material-for-import"))
	for _, status := range []int{http.StatusOK, http.StatusBadRequest} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				if r.Method != http.MethodPost || r.URL.Path != "/v1/certificate" ||
					json.NewDecoder(r.Body).Decode(&body) != nil || body["privateKey"] != key || body["projectId"] != "project" {
					t.Error("import request lost its private key or project")
				}
				// No named secret field in the response: the client must
				// remember the value it sent, even when the API renames it.
				w.WriteHeader(status)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id": id, "name": "site", "message": key + " " + token + " " + active,
					"metadata": []any{map[string]any{"copy": key}},
				})
			}))
			defer server.Close()
			ctx := httpretry.WithActiveSecrets(t.Context(), active)
			c := New(token, "project", server.URL)
			result, err := c.Import(ctx, map[string]any{"name": "site", "privateKey": key})
			if status == http.StatusOK && (err != nil || result["id"] != id || result["name"] != "site") {
				t.Fatal("import lost the identity of the certificate")
			}
			if status != http.StatusOK && (err == nil || result != nil) {
				t.Fatal("import accepted a refused request")
			}
			data, marshalErr := json.Marshal(result)
			if marshalErr != nil {
				t.Fatal(marshalErr)
			}
			text := string(data)
			if err != nil {
				text += err.Error()
			}
			for _, secret := range []string{token, active, key} {
				if strings.Contains(text, secret) {
					t.Fatal("import exposed a request credential")
				}
			}
		})
	}
}

func TestCertificateReadsMaskEachCardAndKeepExplicitExport(t *testing.T) {
	const (
		id     = "00000000-0000-4000-8000-000000000023"
		other  = "00000000-0000-4000-8000-000000000024"
		token  = "client-credential-probe"
		active = "runtime-credential-probe"
		public = "-----BEGIN CERTIFICATE-----\nUHVibGlj\n-----END CERTIFICATE-----\n"
		key    = "-----BEGIN PRIVATE KEY-----\nprivate-probe\n-----END PRIVATE KEY-----\n"
	)
	card := map[string]any{
		"id": id, "name": "Bearer name-probe", "display_name": "client_secret=display-probe",
		"description": "Authorization: Bearer auth-probe", "primaryVersion": map[string]any{"pem": key},
		"url":   "https://example.test/?token=query-probe&password=password-probe",
		"chain": public, "metadata": []any{active, token},
	}
	big := map[string]any{"id": other, "description": strings.Repeat("x", 70000) + active}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var response any
		switch r.URL.Path {
		case "/v1/certificate":
			response = map[string]any{"certificates": []any{big, card}}
		case "/v1/certificate/" + id, "/v1/certificate/" + id + ":usage":
			response = card
		case "/v1/certificate/" + id + "/versions":
			response = map[string]any{"versions": []any{big, card}}
		case "/v1/certificate/" + id + "/version/0:private_key":
			response = map[string]any{"privateKey": key}
		default:
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(response)
	}))
	defer srv.Close()
	c := New(token, "p", srv.URL)
	ctx := httpretry.WithActiveSecrets(t.Context(), active)
	check := func(label string, got map[string]any, err error) {
		t.Helper()
		if err != nil || got["id"] != id || got["chain"] != public {
			t.Fatalf("%s lost a public certificate or ID", label)
		}
		raw, err := json.Marshal(got)
		if err != nil || strings.Contains(string(raw), "-probe") || strings.Contains(string(raw), "BEGIN PRIVATE KEY") {
			t.Fatalf("%s exposed credentials", label)
		}
	}
	got, err := c.Get(ctx, id)
	check("get", got, err)
	got, err = c.Usage(ctx, id)
	check("usage", got, err)
	rows, err := c.List(ctx, ListOptions{})
	raw, marshalErr := json.Marshal(rows)
	if err != nil || marshalErr != nil || len(rows) != 2 || rows[0]["id"] != other || strings.Contains(string(raw), active) {
		t.Fatal("listing did not preserve the separate sanitized records")
	}
	check("list", rows[1], nil)
	versions, err := c.Versions(ctx, id)
	values, _ := versions["versions"].([]any)
	if err != nil || len(values) != 2 {
		t.Fatal("expected two versions")
	}
	version, _ := values[1].(map[string]any)
	check("versions", version, nil)
	export, err := c.PrivateKey(ctx, id, 0)
	if err != nil || export["privateKey"] != key {
		t.Fatal("explicit private-key export was altered")
	}
}
