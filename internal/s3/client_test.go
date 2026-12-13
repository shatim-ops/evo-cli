// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package s3

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/minio/minio-go/v7"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)

// GetObject с пределом: объект больше предела — TooLargeError с размером,
// а не чтение целиком (объект Object Storage бывает до 5 ТБ).
func TestGetObject_Limit(t *testing.T) {
	body := bytes.Repeat([]byte("x"), 2048)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.Header().Set("Last-Modified", "Mon, 12 Oct 2026 10:00:00 GMT")
		w.Header().Set("ETag", `"e"`)
		if r.Method == http.MethodHead {
			return
		}
		_, _ = w.Write(body)
	}))
	defer srv.Close()
	c, err := New(Config{Endpoint: srv.URL, AccessKey: "a", SecretKey: "s"})
	if err != nil {
		t.Fatal(err)
	}
	if data, err := c.GetObject(context.Background(), "bucket", "k", 4096); err != nil || len(data) != len(body) {
		t.Fatalf("under the limit: %d bytes, %v", len(data), err)
	}
	_, err = c.GetObject(context.Background(), "bucket", "k", 1024)
	var tl *TooLargeError
	if !errors.As(err, &tl) || tl.Limit != 1024 || tl.Size != int64(len(body)) {
		t.Fatalf("over the limit: %#v", err)
	}
}

func TestListBuckets_PreservesHTTPStatusAndMasksReflectedSecrets(t *testing.T) {
	old := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(old) })

	const (
		iamMarker    = "S3TEST-IAM-11223344"
		bearerMarker = "S3TEST-BRR-55667788"
		s3Marker     = "S3TEST-S3K-99001122"

		iamSecret    = iamMarker + `+/="qa`
		opaqueBearer = bearerMarker + `+/=qa`
		s3Secret     = s3Marker + `+/=qa`
	)

	t.Setenv("CLOUDRU_SECRET", iamSecret)
	t.Setenv("CLOUDRU_S3_SECRET_KEY", s3Secret)

	jsonSlash := func(s string) string {
		b, _ := json.Marshal(s)
		return strings.ReplaceAll(string(b[1:len(b)-1]), "/", `\/`)
	}

	rawMsg := fmt.Sprintf(
		"Authorization: Bearer %s CLOUDRU_SECRET=%s values %s | %s | %s | %s | %s | %s | %s | %s | %s",
		opaqueBearer, iamSecret,
		iamSecret, url.QueryEscape(iamSecret), jsonSlash(iamSecret),
		opaqueBearer, url.QueryEscape(opaqueBearer), jsonSlash(opaqueBearer),
		s3Secret, url.QueryEscape(s3Secret), jsonSlash(s3Secret),
	)
	xmlSecretBody := fmt.Sprintf(
		`<Error><Code>ServiceUnavailable</Code><Message>%s</Message></Error>`,
		strings.ReplaceAll(html.EscapeString(rawMsg), "&#34;", "&quot;"),
	)
	jsonSecretBytes, _ := json.Marshal(map[string]string{"message": rawMsg})

	cases := []struct {
		name        string
		status      int
		contentType string
		body        string
		wantSub     string
		expect408   bool
	}{
		{name: "xml 400 secrets", status: http.StatusBadRequest, contentType: "application/xml", body: xmlSecretBody},
		{name: "xml 403 secrets", status: http.StatusForbidden, contentType: "application/xml", body: xmlSecretBody},
		{name: "xml 408 secrets", status: http.StatusRequestTimeout, contentType: "application/xml", body: xmlSecretBody, expect408: true},
		{name: "xml 422 secrets", status: http.StatusUnprocessableEntity, contentType: "application/xml", body: xmlSecretBody},
		{name: "xml 503 control", status: http.StatusServiceUnavailable, contentType: "application/xml", body: `<Error><Code>ServiceUnavailable</Code><Message>quota exceeded for vm</Message></Error>`, wantSub: "quota exceeded for vm"},
		{name: "json 400 secrets", status: http.StatusBadRequest, contentType: "application/json", body: string(jsonSecretBytes)},
		{name: "json 408 secrets", status: http.StatusRequestTimeout, contentType: "application/json", body: string(jsonSecretBytes), expect408: true},
		{name: "json 422 secrets", status: http.StatusUnprocessableEntity, contentType: "application/json", body: string(jsonSecretBytes)},
		{name: "json 503 secrets", status: http.StatusServiceUnavailable, contentType: "application/json", body: string(jsonSecretBytes)},
	}

	for _, lang := range []string{i18n.EN, i18n.RU} {
		for _, tc := range cases {
			t.Run(lang+"/"+tc.name, func(t *testing.T) {
				i18n.SetLang(lang)
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", tc.contentType)
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(tc.body))
				}))
				defer srv.Close()

				c, err := New(Config{Endpoint: srv.URL, AccessKey: "tenant:key", SecretKey: s3Secret})
				if err != nil {
					t.Fatal(err)
				}
				_, err = c.ListBuckets(context.Background())
				if err == nil {
					t.Fatalf("expected error for HTTP %d, got nil", tc.status)
				}

				got := err.Error()
				statusStr := strconv.Itoa(tc.status)
				if !strings.Contains(got, statusStr) {
					t.Errorf("error lost numeric HTTP status %s: %q", statusStr, got)
				}
				for _, bad := range []string{iamMarker, bearerMarker, s3Marker, `[REDACTED]"qa`, `[REDACTED]\"qa`} {
					if strings.Contains(got, bad) {
						t.Errorf("leaked %q in: %q", bad, got)
					}
				}
				if tc.wantSub != "" && !strings.Contains(got, tc.wantSub) {
					t.Errorf("missing expected control text %q in: %q", tc.wantSub, got)
				}

				var ce *clierrors.CloudError
				if !errors.As(err, &ce) || ce.Status != tc.status || ce.Service != "s3" {
					t.Errorf("expected wrapped *CloudError{s3, %d}, got %+v", tc.status, ce)
				}
				var mr minio.ErrorResponse
				if !errors.As(err, &mr) || mr.StatusCode != tc.status {
					t.Errorf("expected wrapped minio.ErrorResponse with StatusCode %d, got %+v", tc.status, mr)
				}
				if tc.status == http.StatusForbidden && !AccessDenied(err) {
					t.Errorf("expected AccessDenied(err)=true for 403")
				}
				if tc.expect408 {
					var cliErr *clierrors.CLIError
					if !errors.As(err, &cliErr) || strings.TrimSpace(cliErr.Hint) == "" {
						t.Errorf("expected non-empty 408 hint on *CLIError, got %T (%v)", err, err)
					}
				}
			})
		}
	}
}
