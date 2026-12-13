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
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/minio/minio-go/v7"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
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

func TestS3Client_ShortSecretsPinnedSurvivalAndOversizedReadErrors(t *testing.T) {
	prevRetry, prevUnit := minio.MaxRetry, minio.DefaultRetryUnit
	minio.MaxRetry, minio.DefaultRetryUnit = 1, 0
	t.Cleanup(func() { minio.MaxRetry, minio.DefaultRetryUnit = prevRetry, prevUnit })

	old := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(old) })
	i18n.SetLang(i18n.EN)

	// 1. Short S3 SecretKey lengths 4, 5 (fail-closed) and 6, 7, 8 (exact mask).
	for _, sec := range []string{"q4!z", "q5!zw", "q6!zw1", "q7!zw12", "q8!zw123"} {
		t.Run(fmt.Sprintf("secret_len_%d", len(sec)), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/xml")
				w.Header().Set(httpretry.RequestIDHeader, r.Header.Get(httpretry.RequestIDHeader))
				w.WriteHeader(http.StatusForbidden)
				fmt.Fprintf(w, `<Error><Code>AccessDenied</Code><Message>bad key %s</Message></Error>`, sec)
			}))
			defer srv.Close()

			c, err := New(Config{Endpoint: srv.URL, AccessKey: "tenant:key", SecretKey: sec})
			if err != nil {
				t.Fatal(err)
			}
			_, err = c.ListBuckets(context.Background())
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if strings.Contains(err.Error(), sec) {
				t.Fatalf("leaked %d-byte S3 secret %q in %q", len(sec), sec, err.Error())
			}
			if !strings.Contains(err.Error(), "403") {
				t.Errorf("lost HTTP status 403 in %q", err.Error())
			}
			var mr minio.ErrorResponse
			if !errors.As(err, &mr) || strings.Contains(mr.Message, sec) {
				t.Errorf("minio.ErrorResponse missing or leaked secret: %+v", mr)
			}
		})
	}

	// 2. Active S3 client secret survives > 1024 ephemeral token registrations.
	t.Run("active_client_survives_1024_token_rotations", func(t *testing.T) {
		const activeSecret = "active-s3-pinned-secret-998877"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprintf(w, `<Error><Code>InvalidRequest</Code><Message>echo %s</Message></Error>`, activeSecret)
		}))
		defer srv.Close()

		c, err := New(Config{Endpoint: srv.URL, AccessKey: "tenant:key", SecretKey: activeSecret})
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 1200; i++ {
			clierrors.RegisterProcessSecret(fmt.Sprintf("s3-rotated-ephemeral-tok-%05d", i))
		}
		_, err = c.ListBuckets(context.Background())
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if strings.Contains(err.Error(), activeSecret) {
			t.Fatalf("active S3 client secret leaked after 1200 rotations: %q", err.Error())
		}
	})

	// 3. Oversized (> 64 KiB) S3 error body with secret straddling 64 KiB boundary.
	t.Run("oversized_boundary_body_fails_closed", func(t *testing.T) {
		const secret = "S3-BOUNDARY-HALF1-HALF2-776655"
		const firstHalf = "S3-BOUNDARY-HALF1"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusBadRequest)
			pad := maxS3ErrorBody - len(firstHalf)
			_, _ = w.Write([]byte(strings.Repeat("x", pad) + secret + "tail"))
		}))
		defer srv.Close()

		c, err := New(Config{Endpoint: srv.URL, AccessKey: "tenant:key", SecretKey: secret})
		if err != nil {
			t.Fatal(err)
		}
		_, err = c.ListBuckets(context.Background())
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if strings.Contains(err.Error(), firstHalf) || strings.Contains(err.Error(), secret) {
			t.Fatalf("leaked boundary secret in %q", err.Error())
		}
		if !strings.Contains(err.Error(), "400") {
			t.Errorf("lost HTTP status 400 in %q", err.Error())
		}
	})

	// 4. Incomplete read error in S3 error body fails closed without leaking partial bytes.
	t.Run("incomplete_read_body_fails_closed", func(t *testing.T) {
		const secret = "S3-PARTIAL-READ-SECRET-334455"
		rt := s3RoundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusServiceUnavailable,
				Header:     http.Header{"Content-Type": {"application/xml"}},
				Body: io.NopCloser(io.MultiReader(
					strings.NewReader("<Error><Code>ServiceUnavailable</Code><Message>"+secret[:15]),
					iotest.ErrReader(io.ErrUnexpectedEOF),
				)),
				Request: r,
			}, nil
		})
		tr := s3Transport{base: rt, secretKey: secret}
		req, _ := http.NewRequest(http.MethodGet, "https://s3.cloud.ru/", nil)
		resp, err := tr.RoundTrip(req)
		if err != nil {
			t.Fatalf("RoundTrip error: %v", err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if strings.Contains(string(body), secret[:15]) {
			t.Fatalf("s3Transport leaked partial secret on read error: %q", string(body))
		}
		if !strings.Contains(string(body), clierrors.OmittedBodyIncomplete()) {
			t.Errorf("expected omitted incomplete notice, got %q", string(body))
		}
	})
}

type s3RoundTripFunc func(*http.Request) (*http.Response, error)

func (f s3RoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type s3TimeoutNetErr struct {
	msg   string
	cause error
}

func (e *s3TimeoutNetErr) Error() string   { return e.msg }
func (e *s3TimeoutNetErr) Timeout() bool   { return true }
func (e *s3TimeoutNetErr) Temporary() bool { return true }
func (e *s3TimeoutNetErr) Unwrap() error   { return e.cause }

func TestSanitizeErr_ErrorResponseMetaAndTransportUnwrap(t *testing.T) {
	const (
		secret    = "S3-META-SECRET-66554433"
		bearerTok = "S3-META-BEARER-22110099"
	)

	// 1. Safe RequestID / HostID / Region without secrets are preserved.
	safeResp := minio.ErrorResponse{
		Code:       "AccessDenied",
		Message:    "Access Denied",
		StatusCode: http.StatusForbidden,
		RequestID:  "req-1234.abc:01",
		HostID:     "host_99.node-1",
		Region:     "ru-central-1",
	}
	gotSafe := sanitizeErrWithSecret(safeResp, secret)
	var parsedSafe minio.ErrorResponse
	if !errors.As(gotSafe, &parsedSafe) {
		t.Fatalf("expected minio.ErrorResponse via errors.As, got %T", gotSafe)
	}
	if parsedSafe.RequestID != safeResp.RequestID || parsedSafe.HostID != safeResp.HostID || parsedSafe.Region != safeResp.Region {
		t.Errorf("safe metadata unexpectedly altered: %+v", parsedSafe)
	}

	// 2. RequestID / HostID / Region carrying secrets are sanitized.
	leakyResp := minio.ErrorResponse{
		Code:       "InvalidRequest",
		Message:    "bad request",
		StatusCode: http.StatusBadRequest,
		RequestID:  "req-" + secret,
		HostID:     "Authorization: Bearer " + bearerTok,
		Region:     "ru-" + secret,
	}
	gotLeaky := sanitizeErrWithSecret(leakyResp, secret)
	var parsedLeaky minio.ErrorResponse
	if !errors.As(gotLeaky, &parsedLeaky) {
		t.Fatalf("expected minio.ErrorResponse via errors.As, got %T", gotLeaky)
	}
	for field, val := range map[string]string{
		"RequestID": parsedLeaky.RequestID,
		"HostID":    parsedLeaky.HostID,
		"Region":    parsedLeaky.Region,
	} {
		if strings.Contains(val, secret) || strings.Contains(val, bearerTok) {
			t.Errorf("minio.ErrorResponse.%s leaked secret: %q", field, val)
		}
	}

	// 3. Transport error preserves errors.Is / errors.As (net.Error, context.DeadlineExceeded, context.Canceled)
	// while sanitizing Error().
	netCause := &s3TimeoutNetErr{
		msg:   fmt.Sprintf("dial tcp: Authorization: Bearer %s secret=%s: i/o timeout", bearerTok, secret),
		cause: context.DeadlineExceeded,
	}
	gotNet := sanitizeErrWithSecret(netCause, secret)
	if strings.Contains(gotNet.Error(), secret) || strings.Contains(gotNet.Error(), bearerTok) {
		t.Fatalf("sanitized transport error leaked secret: %q", gotNet.Error())
	}
	if !errors.Is(gotNet, context.DeadlineExceeded) {
		t.Errorf("errors.Is(gotNet, context.DeadlineExceeded) = false")
	}
	var ne net.Error
	if !errors.As(gotNet, &ne) || !ne.Timeout() {
		t.Errorf("errors.As(gotNet, &net.Error) failed or Timeout()=false: %v", ne)
	}

	cancelCause := fmt.Errorf("request failed with %s: %w", secret, context.Canceled)
	gotCancel := sanitizeErrWithSecret(cancelCause, secret)
	if strings.Contains(gotCancel.Error(), secret) {
		t.Fatalf("sanitized canceled error leaked secret: %q", gotCancel.Error())
	}
	if !errors.Is(gotCancel, context.Canceled) {
		t.Errorf("errors.Is(gotCancel, context.Canceled) = false")
	}
}
