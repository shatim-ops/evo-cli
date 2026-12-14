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
	c, err := New(Config{Endpoint: srv.URL, AccessKey: "a", SecretKey: "test-get-object-secret"})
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

	// 1. Short S3 SecretKey lengths 1..5 (fail-closed) and 6..8 (exact mask).
	for _, sec := range []string{"Q", "Q2", "Q3!", "q4!z", "q5!zw", "q6!zw1", "q7!zw12", "q8!zw123"} {
		t.Run(fmt.Sprintf("secret_len_%d", len(sec)), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/xml")
				w.Header().Set(httpretry.RequestIDHeader, r.Header.Get(httpretry.RequestIDHeader))
				w.WriteHeader(http.StatusForbidden)
				fmt.Fprintf(w, `<Error><Code>AccessDenied</Code><Message>badkey%send</Message></Error>`, sec)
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

	// 2. Active S3 client secret survives > 1024 ephemeral AND > 256 pinned registrations.
	t.Run("active_client_survives_both_fifo_overflows", func(t *testing.T) {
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
		for i := 0; i < 320; i++ {
			clierrors.PinProcessSecret(fmt.Sprintf("s3-rotated-pinned-sec-%05d", i))
		}
		_, err = c.ListBuckets(context.Background())
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if strings.Contains(err.Error(), activeSecret) {
			t.Fatalf("active S3 client secret leaked after both FIFO overflows: %q", err.Error())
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

	// 5. Upstream sending httpretry.Replaced cannot bypass pre-SDK sanitization
	// on >1024-byte non-XML/XML bodies or >64 KiB bodies; controls behave identically.
	t.Run("upstream_replaced_header_cannot_bypass_pre_sdk_sanitization", func(t *testing.T) {
		const (
			secret    = "S3-SPOOFED-HDR-SECRET-554433"
			firstHalf = "S3-SPOOFED-HDR-SEC"
		)
		pad1024 := strings.Repeat("p", 1024-len(firstHalf))
		cases := []struct {
			name        string
			contentType string
			body        string
			withHeader  bool
			forbid      []string
			wantSub     string
		}{
			{
				name:        "non_xml_over_1024_with_spoofed_header",
				contentType: "text/plain",
				body:        pad1024 + secret + " trailing",
				withHeader:  true,
				forbid:      []string{firstHalf, secret},
			},
			{
				name:        "xml_over_1024_with_spoofed_header",
				contentType: "application/xml",
				body:        `<Error><Code>InvalidRequest</Code><Message>` + pad1024 + secret + `</Message></Error>`,
				withHeader:  true,
				forbid:      []string{firstHalf, secret},
			},
			{
				name:        "oversized_64k_with_spoofed_header",
				contentType: "text/plain",
				body:        strings.Repeat("x", maxS3ErrorBody-len(firstHalf)) + secret + "tail",
				withHeader:  true,
				forbid:      []string{firstHalf, secret},
				wantSub:     clierrors.OmittedBodyTooLarge(),
			},
			{
				name:        "non_secret_control_without_header",
				contentType: "application/xml",
				body:        `<Error><Code>ServiceUnavailable</Code><Message>bucket quota reached</Message></Error>`,
				withHeader:  false,
				wantSub:     "bucket quota reached",
			},
			{
				name:        "non_secret_control_with_spoofed_header",
				contentType: "application/xml",
				body:        `<Error><Code>ServiceUnavailable</Code><Message>bucket quota reached</Message></Error>`,
				withHeader:  true,
				wantSub:     "bucket quota reached",
			},
		}

		var ctrlWithout, ctrlWith string
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if tc.withHeader {
						w.Header().Set(httpretry.Replaced, "1")
					}
					w.Header().Set("Content-Type", tc.contentType)
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(tc.body))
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
				got := err.Error()
				for _, bad := range tc.forbid {
					if strings.Contains(got, bad) {
						t.Fatalf("leaked %q despite spoofed header: %q", bad, got)
					}
				}
				if tc.wantSub != "" && !strings.Contains(got, tc.wantSub) {
					t.Errorf("got %q, want substring %q", got, tc.wantSub)
				}
				if !strings.Contains(got, "400") {
					t.Errorf("lost HTTP status 400 in %q", got)
				}
				if tc.name == "non_secret_control_without_header" {
					ctrlWithout = got
				} else if tc.name == "non_secret_control_with_spoofed_header" {
					ctrlWith = got
				}
			})
		}
		if ctrlWithout != ctrlWith {
			t.Errorf("non-secret control differed with vs without header:\nwithout: %q\nwith:    %q", ctrlWithout, ctrlWith)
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

	// 3. Transport error preserves errors.Is / errors.As (net.Error, *net.OpError,
	// context.DeadlineExceeded, context.Canceled) while sanitizing BOTH Error()
	// AND NetworkHint(err) through Unwrap().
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
	if ne != nil && (strings.Contains(ne.Error(), secret) || strings.Contains(ne.Error(), bearerTok)) {
		t.Errorf("unwrapped net.Error leaked secret: %q", ne.Error())
	}
	if hint := clierrors.NetworkHint(gotNet, "check network"); strings.Contains(hint, secret) || strings.Contains(hint, bearerTok) {
		t.Errorf("NetworkHint(gotNet) leaked secret: %q", hint)
	}

	// Proxy OpError wrapping a net.Error with a client-only secret (not registered globally).
	const clientOnlySecret = "S3-CLIENT-ONLY-UNREG-991188"
	proxyNetCause := &url.Error{
		Op:  "Get",
		URL: "https://s3.cloud.ru/?sig=" + clientOnlySecret,
		Err: &net.OpError{
			Op:  "proxyconnect",
			Net: "tcp",
			Err: &s3TimeoutNetErr{
				msg:   "proxy denied " + clientOnlySecret + ": i/o timeout",
				cause: context.DeadlineExceeded,
			},
		},
	}
	gotProxy := sanitizeErrWithSecret(proxyNetCause, clientOnlySecret)
	if strings.Contains(gotProxy.Error(), clientOnlySecret) {
		t.Fatalf("sanitized proxy error leaked secret: %q", gotProxy.Error())
	}
	proxyHint := clierrors.NetworkHint(gotProxy, "check network")
	if strings.Contains(proxyHint, clientOnlySecret) {
		t.Fatalf("NetworkHint(gotProxy) leaked secret via Unwrap: %q", proxyHint)
	}
	if !strings.Contains(proxyHint, "NO_PROXY") {
		t.Errorf("NetworkHint(gotProxy) lost proxy guidance: %q", proxyHint)
	}
	var opErr *net.OpError
	if !errors.As(gotProxy, &opErr) || opErr.Op != "proxyconnect" {
		t.Errorf("errors.As(*net.OpError) lost proxyconnect classification: %v", opErr)
	}
	var timeoutErr net.Error
	if !errors.As(gotProxy, &timeoutErr) || !timeoutErr.Timeout() {
		t.Errorf("errors.As(net.Error) lost Timeout() classification: %v", timeoutErr)
	}
	if !errors.Is(gotProxy, context.DeadlineExceeded) {
		t.Errorf("errors.Is(gotProxy, context.DeadlineExceeded) = false")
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

func TestS3_ResponseRequestIDMaskingAndNonXML404PreservesStatus404(t *testing.T) {
	prevRetry, prevUnit := minio.MaxRetry, minio.DefaultRetryUnit
	minio.MaxRetry, minio.DefaultRetryUnit = 1, 0
	t.Cleanup(func() { minio.MaxRetry, minio.DefaultRetryUnit = prevRetry, prevUnit })

	old := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(old) })
	i18n.SetLang(i18n.EN)

	const (
		s3Secret  = "qa-dummy-sec-OnlyS3"
		s3Prefix  = "qa-dummy-sec"
		validUUID = "4f1d2c3b-0000-4000-8000-00000000c0de"
	)

	// 1. S3 HTTP 404 with long text/plain (>1024 bytes), with and without secret,
	// preserves numeric status 404 (not 502) and API_ERROR classification.
	for _, tc := range []struct {
		name      string
		body      string
		respReqID string
		wantUUID  string
		forbid    []string
	}{
		{
			name:      "long_plain_404_with_secret_and_spoofed_reqid",
			body:      strings.Repeat("a", 1200) + " " + s3Secret + " " + strings.Repeat("b", 400),
			respReqID: s3Secret,
			forbid:    []string{s3Secret, s3Prefix, "s3 API 502"},
		},
		{
			name:      "long_plain_404_with_prefix_reqid",
			body:      strings.Repeat("x", 1500),
			respReqID: s3Prefix + "-hdr-404",
			forbid:    []string{s3Secret, s3Prefix, "s3 API 502"},
		},
		{
			name:      "long_plain_404_without_secret_valid_uuid",
			body:      strings.Repeat("y", 1500),
			respReqID: validUUID,
			wantUUID:  validUUID,
			forbid:    []string{"s3 API 502"},
		},
		{
			name:      "oversized_64k_plain_404_with_secret",
			body:      strings.Repeat("z", maxS3ErrorBody+256) + s3Secret,
			respReqID: s3Secret,
			forbid:    []string{s3Secret, s3Prefix, "s3 API 502"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/plain")
				if tc.respReqID != "" {
					w.Header().Set(httpretry.RequestIDHeader, tc.respReqID)
					w.Header().Set("X-Amz-Request-Id", tc.respReqID)
					w.Header().Set("X-Amz-Id-2", tc.respReqID)
				}
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()

			c, err := New(Config{Endpoint: srv.URL, AccessKey: "tenant:key", SecretKey: s3Secret})
			if err != nil {
				t.Fatal(err)
			}
			ctx := httpretry.TraceRequests(context.Background())
			_, err = c.ListBuckets(ctx)
			if err == nil {
				t.Fatal("expected error, got nil")
			}

			got := err.Error()
			if !strings.Contains(got, "s3 API 404:") {
				t.Errorf("expected s3 API 404 in %q", got)
			}
			for _, bad := range tc.forbid {
				if strings.Contains(got, bad) {
					t.Errorf("error contains forbidden %q: %q", bad, got)
				}
			}
			var ce *clierrors.CloudError
			if !errors.As(err, &ce) || ce.Status != http.StatusNotFound {
				t.Errorf("expected CloudError status 404, got %+v", ce)
			}
			var mr minio.ErrorResponse
			if !errors.As(err, &mr) || mr.StatusCode != http.StatusNotFound {
				t.Errorf("expected minio.ErrorResponse status 404, got %+v", mr)
			}
			if reason := clierrors.Reason(err); reason != clierrors.CodeAPIError {
				t.Errorf("clierrors.Reason(err) = %q, want %q", reason, clierrors.CodeAPIError)
			}
			f, ok := httpretry.FailedRequest(ctx, http.StatusNotFound)
			if !ok || f.Sent == "" {
				t.Fatalf("FailedRequest(ctx, 404) = (%+v, %v), want recorded 404", f, ok)
			}
			if tc.wantUUID != "" {
				if f.Answered != tc.wantUUID {
					t.Errorf("FailedRequest.Answered = %q, want %q", f.Answered, tc.wantUUID)
				}
			} else if f.Answered != "" {
				t.Errorf("FailedRequest.Answered = %q, want empty (dropped)", f.Answered)
			}

			// ListObjects on the same non-XML 404 must also remain API_ERROR, not NOT_FOUND.
			_, listErr := c.ListObjects(context.Background(), "mybucket", "", 10)
			if listErr == nil {
				t.Fatal("ListObjects: expected error, got nil")
			}
			if reason := clierrors.Reason(listErr); reason != clierrors.CodeAPIError {
				t.Errorf("ListObjects reason = %q, want %q (%v)", reason, clierrors.CodeAPIError, listErr)
			}
			if strings.Contains(listErr.Error(), "s3 API 502") {
				t.Errorf("ListObjects replaced 404 with 502: %q", listErr.Error())
			}
		})
	}
}

func TestMakeBucket_PreservesSafeResponseRequestIDAndDropsSecrets(t *testing.T) {
	prevRetry, prevUnit := minio.MaxRetry, minio.DefaultRetryUnit
	minio.MaxRetry, minio.DefaultRetryUnit = 1, 0
	t.Cleanup(func() { minio.MaxRetry, minio.DefaultRetryUnit = prevRetry, prevUnit })

	old := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(old) })
	i18n.SetLang(i18n.EN)

	const (
		s3Secret  = "qa-dummy-sec-MakeBucketS3"
		safeUUID  = "4f1d2c3b-0000-4000-8000-00000000b400"
		secretHdr = "qa-dummy-sec-MakeBucket"
	)

	cases := []struct {
		name      string
		respReqID string
		wantUUID  string
	}{
		{name: "safe_uuid_preserved", respReqID: safeUUID, wantUUID: safeUUID},
		{name: "secret_prefix_dropped", respReqID: secretHdr, wantUUID: ""},
		{name: "full_secret_dropped", respReqID: s3Secret, wantUUID: ""},
		{name: "non_uuid_header_dropped", respReqID: "plain-header-400", wantUUID: ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var sawPutBody int
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					w.Header().Set("Content-Type", "application/xml")
					_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><ListAllMyBucketsResult><Buckets></Buckets></ListAllMyBucketsResult>`)
					return
				}
				b, _ := io.ReadAll(r.Body)
				sawPutBody = len(b)
				w.Header().Set("Content-Type", "application/xml")
				w.Header().Set(httpretry.RequestIDHeader, tc.respReqID)
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `<Error><Code>InvalidBucketName</Code><Message>bad bucket request</Message></Error>`)
			}))
			defer srv.Close()

			c, err := New(Config{Endpoint: srv.URL, AccessKey: "tenant:key", SecretKey: s3Secret})
			if err != nil {
				t.Fatal(err)
			}
			ctx := httpretry.TraceRequests(context.Background())
			_, err = c.MakeBucket(ctx, "qa-bucket", "ru-central-1")
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if sawPutBody == 0 {
				t.Fatal("expected MakeBucket PUT request with XML body")
			}
			f, ok := httpretry.FailedRequest(ctx, http.StatusBadRequest)
			if !ok || f.Sent == "" {
				t.Fatalf("FailedRequest(ctx, 400) = (%+v, %v), want recorded 400", f, ok)
			}
			if f.Answered != tc.wantUUID {
				t.Errorf("FailedRequest.Answered = %q, want %q", f.Answered, tc.wantUUID)
			}
		})
	}

	t.Run("streaming_aws_chunked_request_stays_fail_closed", func(t *testing.T) {
		rawBody := io.NopCloser(strings.NewReader("chunked-stream-body"))
		req, err := http.NewRequest(http.MethodPut, "https://s3.cloud.ru/bucket/key", rawBody)
		if err != nil {
			t.Fatal(err)
		}
		req.ContentLength = int64(len("chunked-stream-body"))
		req.GetBody = nil
		req.Header.Set("Content-Encoding", "aws-chunked")
		req.Header.Set("X-Amz-Content-Sha256", "STREAMING-AWS4-HMAC-SHA256-PAYLOAD")

		out, err := bufferSmallS3RequestBody(req)
		if err != nil {
			t.Fatalf("bufferSmallS3RequestBody error: %v", err)
		}
		if out.GetBody != nil {
			t.Errorf("streaming aws-chunked request must not be buffered with GetBody")
		}
	})
}

func TestS3Client_NonXML404BoundariesAndGatewayJSON(t *testing.T) {
	prevRetry, prevUnit := minio.MaxRetry, minio.DefaultRetryUnit
	minio.MaxRetry, minio.DefaultRetryUnit = 1, 0
	t.Cleanup(func() { minio.MaxRetry, minio.DefaultRetryUnit = prevRetry, prevUnit })

	old := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(old) })
	i18n.SetLang(i18n.EN)

	const s3Secret = "qa-s3-404-boundary-secret-9988"

	nonXMLCases := []struct {
		name        string
		contentType string
		body        string
	}{
		{name: "plain_1024", contentType: "text/plain", body: strings.Repeat("a", 1024)},
		{name: "plain_1025", contentType: "text/plain", body: strings.Repeat("b", 1025)},
		{name: "plain_65535", contentType: "text/plain", body: strings.Repeat("c", maxS3ErrorBody-1)},
		{name: "plain_65536_exact", contentType: "text/plain", body: strings.Repeat("d", maxS3ErrorBody)},
		{name: "plain_65537", contentType: "text/plain", body: strings.Repeat("e", maxS3ErrorBody+1)},
		{name: "gateway_json_message", contentType: "application/json", body: `{"message":"not found"}`},
		{name: "gateway_json_error", contentType: "application/json", body: `{"error":"route not found"}`},
		{name: "gateway_html", contentType: "text/html", body: `<html><body>404 Not Found</body></html>`},
	}

	checkAPIError404 := func(t *testing.T, op string, err error) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s: expected error, got nil", op)
		}
		if reason := clierrors.Reason(err); reason != clierrors.CodeAPIError {
			t.Errorf("%s: reason = %q, want %q (err=%v)", op, reason, clierrors.CodeAPIError, err)
		}
		var ce *clierrors.CloudError
		if !errors.As(err, &ce) || ce.Status != http.StatusNotFound {
			t.Errorf("%s: expected CloudError status 404, got %+v (err=%v)", op, ce, err)
		}
		var mr minio.ErrorResponse
		if !errors.As(err, &mr) || mr.StatusCode != http.StatusNotFound {
			t.Errorf("%s: expected minio.ErrorResponse status 404, got %+v", op, mr)
		}
		if strings.Contains(err.Error(), "s3 API 502") {
			t.Errorf("%s: replaced HTTP 404 with 502: %q", op, err.Error())
		}
	}

	for _, tc := range nonXMLCases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tc.contentType)
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()

			c, err := New(Config{Endpoint: srv.URL, AccessKey: "tenant:key", SecretKey: s3Secret})
			if err != nil {
				t.Fatal(err)
			}

			_, err = c.ListBuckets(context.Background())
			checkAPIError404(t, "ListBuckets", err)

			_, err = c.ListObjects(context.Background(), "audit-test-bucket", "", 10)
			checkAPIError404(t, "ListObjects", err)

			_, err = c.GetObject(context.Background(), "audit-test-bucket", "audit-key", 4096)
			checkAPIError404(t, "GetObject(limit=4096)", err)

			_, err = c.GetObject(context.Background(), "audit-test-bucket", "audit-key", 0)
			checkAPIError404(t, "GetObject(limit=0)", err)
		})
	}

	// Genuine S3 XML NoSuchBucket / NoSuchKey responses must still classify as NOT_FOUND.
	t.Run("real_s3_xml_NoSuchBucket_and_NoSuchKey", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			code string
			call func(c *Client) error
		}{
			{
				name: "ListObjects_NoSuchBucket",
				code: "NoSuchBucket",
				call: func(c *Client) error {
					_, err := c.ListObjects(context.Background(), "missing-bucket", "", 10)
					return err
				},
			},
			{
				name: "GetObject_NoSuchBucket",
				code: "NoSuchBucket",
				call: func(c *Client) error {
					_, err := c.GetObject(context.Background(), "missing-bucket", "k", 4096)
					return err
				},
			},
			{
				name: "GetObject_NoSuchKey",
				code: "NoSuchKey",
				call: func(c *Client) error {
					_, err := c.GetObject(context.Background(), "existing-bucket", "missing-key", 4096)
					return err
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/xml")
					w.WriteHeader(http.StatusNotFound)
					_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>%s</Code><Message>The specified resource does not exist.</Message></Error>`, tc.code)
				}))
				defer srv.Close()

				c, err := New(Config{Endpoint: srv.URL, AccessKey: "tenant:key", SecretKey: s3Secret})
				if err != nil {
					t.Fatal(err)
				}
				err = tc.call(c)
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				if reason := clierrors.Reason(err); reason != clierrors.CodeNotFound {
					t.Errorf("reason = %q, want %q (err=%v)", reason, clierrors.CodeNotFound, err)
				}
			})
		}
	})
}
