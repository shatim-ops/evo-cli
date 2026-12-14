// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

// Package s3 is a client for Cloud.ru Object Storage (S3-compatible, SigV4),
// replacing the legacy python boto3 path in cloudru_api.py. Endpoint + keys
// come from the env (CLOUDRU_S3_ENDPOINT / _ACCESS_KEY / _SECRET_KEY / _REGION),
// exported by the MCP wrapper from .cloudru/credentials.json. Uses minio-go,
// which is purpose-built for S3-compatible endpoints like s3.cloud.ru.
package s3

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/minio/minio-go/v7/pkg/s3utils"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)

const maxS3ErrorBody = 64 << 10

var (
	safeS3MetaRe = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)
	s3UUIDRe     = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
)

// Client wraps a minio S3 client. Each method that takes a ctx is one
// operation (httpretry.Operation): minio makes its request anew for each
// attempt, and the attempts share one X-Request-Id.
type Client struct {
	mc        *minio.Client
	region    string
	secretKey string
}

// Config holds the S3 connection parameters.
type Config struct {
	Endpoint  string // full URL, e.g. https://s3.cloud.ru
	AccessKey string
	SecretKey string
	Region    string
}

// New builds an S3 client from config. Endpoint may include a scheme; the
// scheme decides TLS (https → Secure).
func New(cfg Config) (*Client, error) {
	if cfg.AccessKey == "" || cfg.SecretKey == "" {
		// A configuration problem, not an API error: exit 2, like a missing
		// Cloud.ru key.
		return nil, clierrors.New(clierrors.CodeConfigInvalid,
			i18n.T("S3 credentials not configured (set CLOUDRU_S3_ACCESS_KEY / CLOUDRU_S3_SECRET_KEY, or the s3 section of the profile)", "не заданы ключи S3 (CLOUDRU_S3_ACCESS_KEY / CLOUDRU_S3_SECRET_KEY или раздел s3 профиля)"),
			// How to set them (agent run M2, Ц-10: the refusal named the
			// variables only, and configure had no word of S3).
			i18n.T("The person sets them from the profile's access key and the tenant ID of Object Storage (console: Object Storage, API settings) with evo configure s3; see docs/auth.md, the S3 keys.",
				"Их задаёт человек из ключа доступа профиля и tenant ID Object Storage (консоль: Object Storage → Параметры работы с API) командой evo configure s3; подробнее — docs/auth.md, «Ключи Object Storage (S3)»."))
	}
	clierrors.PinProcessSecret(cfg.SecretKey)
	endpoint := cfg.Endpoint
	if endpoint == "" {
		endpoint = "https://s3.cloud.ru"
	}
	secure := true
	if strings.HasPrefix(endpoint, "http://") {
		secure = false
		endpoint = strings.TrimPrefix(endpoint, "http://")
	} else {
		endpoint = strings.TrimPrefix(endpoint, "https://")
	}
	endpoint = strings.TrimSuffix(endpoint, "/")
	region := cfg.Region
	if region == "" {
		region = "ru-central-1"
	}
	mc, err := minio.New(endpoint, &minio.Options{
		Creds:  credentials.NewStaticV4(cfg.AccessKey, cfg.SecretKey, ""),
		Secure: secure,
		Region: region,
		// evo's User-Agent, 2xx HTML as 502, bare 404 without S3 XML marked as
		// RouteNotFound while keeping HTTP 404, untrusted X-Request-Id filtering,
		// and fail-closed error body cap/sanitization before SDK parsing.
		Transport: s3Transport{
			base:      httpretry.UserAgent(s3HeaderGuard{secretKey: cfg.SecretKey}),
			secretKey: cfg.SecretKey,
		},
	})
	if err != nil {
		return nil, fmt.Errorf(i18n.T("init S3 client: %w", "инициализация клиента S3: %w"), err)
	}
	return &Client{mc: mc, region: region, secretKey: cfg.SecretKey}, nil
}

// s3HeaderGuard runs inside httpretry.UserAgent so untrusted or secret-bearing
// upstream X-Request-Id headers on S3 error responses are dropped before
// httpretry records FailedRequest metadata.
type s3HeaderGuard struct {
	base      http.RoundTripper
	secretKey string
}

func (g s3HeaderGuard) RoundTrip(req *http.Request) (*http.Response, error) {
	base := g.base
	if base == nil {
		base = httpretry.DefaultBase
	}
	resp, err := base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 && resp.Header != nil {
		if id := resp.Header.Get(httpretry.RequestIDHeader); id != "" {
			if !s3UUIDRe.MatchString(id) || clierrors.EchoesActiveSecret(id, g.secretKey) {
				resp.Header = resp.Header.Clone()
				resp.Header.Del(httpretry.RequestIDHeader)
			}
		}
	}
	return resp, nil
}

// CanonicalEndpoint returns a normalized, non-secret S3 endpoint identifier
// (scheme://host[:port][path]) matching the defaults of New. Userinfo, query
// parameters, fragments, and default ports are stripped.
func CanonicalEndpoint(raw string) string {
	ep := strings.TrimSpace(raw)
	if ep == "" {
		ep = "https://s3.cloud.ru"
	}
	if !strings.Contains(ep, "://") {
		ep = "https://" + ep
	}
	u, err := url.Parse(ep)
	if err != nil || u.Host == "" {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return ""
	}
	port := u.Port()
	if (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
		port = ""
	}
	authority := host
	if port != "" {
		authority = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		authority = "[" + host + "]"
	}
	path := strings.TrimRight(u.EscapedPath(), "/")
	return scheme + "://" + authority + path
}

type removeObserverKey struct{}

// PutResult reports the uploaded byte count and any object version returned by S3.
type PutResult struct {
	Size      int64
	VersionID string
}

// RemoveResult reports whether S3 placed a delete marker instead of removing an
// object version permanently, along with any version ID returned by the server.
type RemoveResult struct {
	DeleteMarker bool
	VersionID    string
}

// s3Transport wraps httpretry.UserAgent so a bare gateway 404 (not an S3
// <Error> response) carries the RouteNotFound XML error while preserving HTTP
// 404 before minio synthesizes NoSuchBucket, and non-2xx error bodies are
// bounded (64 KiB + 1) and sanitized before minio parses or truncates them.
type s3Transport struct {
	base      http.RoundTripper
	secretKey string
}

func (t s3Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	req, err := bufferSmallS3RequestBody(req)
	if err != nil {
		return nil, err
	}
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	origStatus := resp.StatusCode
	resp = httpretry.S3RouteNotFoundAsBadGateway(req, resp)
	if origStatus == http.StatusNotFound && resp.StatusCode == http.StatusBadGateway {
		// Preserve the original HTTP 404 numeric status while keeping the
		// synthetic S3 XML RouteNotFound body so callers classify it as
		// API_ERROR rather than NOT_FOUND.
		resp.StatusCode = http.StatusNotFound
		resp.Status = "404 Not Found"
		return resp, nil
	}
	if req.Method == http.MethodDelete && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if obs, ok := req.Context().Value(removeObserverKey{}).(*RemoveResult); ok && obs != nil {
			obs.DeleteMarker = strings.EqualFold(strings.TrimSpace(resp.Header.Get("X-Amz-Delete-Marker")), "true")
			obs.VersionID = strings.TrimSpace(resp.Header.Get("X-Amz-Version-Id"))
		}
	}
	if resp.StatusCode >= 400 && req.Method != http.MethodHead && resp.Body != nil {
		b, rerr := io.ReadAll(io.LimitReader(resp.Body, maxS3ErrorBody+1))
		resp.Body.Close()
		var replacement string
		switch {
		case rerr != nil || (resp.ContentLength > 0 && int64(len(b)) != resp.ContentLength):
			replacement = s3OmittedXML(clierrors.OmittedBodyIncomplete())
		case len(b) > maxS3ErrorBody:
			replacement = s3OmittedXML(clierrors.OmittedBodyTooLarge())
		default:
			clean := clierrors.SanitizeCloudBodyWithExtra(string(b), t.secretKey)
			if clierrors.IsOmittedBody(clean) {
				replacement = s3OmittedXMLWithCode(extractSafeS3Code(b, t.secretKey), clean)
			} else {
				resp.Body = io.NopCloser(strings.NewReader(clean))
				resp.ContentLength = int64(len(clean))
				return resp, nil
			}
		}
		resp.Header = resp.Header.Clone()
		resp.Header.Set("Content-Type", "application/xml")
		resp.Body = io.NopCloser(strings.NewReader(replacement))
		resp.ContentLength = int64(len(replacement))
	}
	return resp, nil
}

type s3BodyReadCloser struct {
	io.Reader
	io.Closer
}

func isStreamingS3Request(req *http.Request) bool {
	if req == nil {
		return false
	}
	if strings.Contains(strings.ToLower(req.Header.Get("Content-Encoding")), "aws-chunked") {
		return true
	}
	if strings.HasPrefix(strings.ToUpper(req.Header.Get("X-Amz-Content-Sha256")), "STREAMING-") {
		return true
	}
	return req.Header.Get("X-Amz-Decoded-Content-Length") != ""
}

// bufferSmallS3RequestBody makes small, fixed-length, non-streaming S3 request
// bodies (such as MakeBucket's CreateBucketConfiguration XML) replayable via
// GetBody so httpretry's X-Request-Id echo filter can verify the body and keep
// safe response UUIDs instead of dropping them fail-closed.
func bufferSmallS3RequestBody(req *http.Request) (*http.Request, error) {
	if req == nil || req.GetBody != nil || req.Body == nil || req.Body == http.NoBody {
		return req, nil
	}
	if req.ContentLength <= 0 || req.ContentLength > maxS3ErrorBody || isStreamingS3Request(req) {
		return req, nil
	}
	origBody := req.Body
	b, err := io.ReadAll(io.LimitReader(origBody, maxS3ErrorBody+1))
	if err != nil {
		_ = origBody.Close()
		return nil, err
	}
	cloned := req.Clone(req.Context())
	if int64(len(b)) <= maxS3ErrorBody {
		_ = origBody.Close()
		cloned.Body = io.NopCloser(bytes.NewReader(b))
		cloned.ContentLength = int64(len(b))
		cloned.GetBody = func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(b)), nil
		}
		return cloned, nil
	}
	cloned.Body = s3BodyReadCloser{
		Reader: io.MultiReader(bytes.NewReader(b), origBody),
		Closer: origBody,
	}
	return cloned, nil
}

func s3OmittedXML(msg string) string {
	return s3OmittedXMLWithCode("Error", msg)
}

func s3OmittedXMLWithCode(code, msg string) string {
	if code == "" {
		code = "Error"
	}
	var codeBuf, msgBuf bytes.Buffer
	_ = xml.EscapeText(&codeBuf, []byte(code))
	_ = xml.EscapeText(&msgBuf, []byte(msg))
	return `<?xml version="1.0" encoding="UTF-8"?><Error><Code>` + codeBuf.String() + `</Code><Message>` + msgBuf.String() + `</Message></Error>`
}

func extractSafeS3Code(raw []byte, secretKey string) string {
	var e struct {
		XMLName xml.Name
		Code    string `xml:"Code"`
	}
	if xml.Unmarshal(bytes.TrimSpace(raw), &e) != nil || e.XMLName.Local != "Error" || e.Code == "" {
		return "Error"
	}
	if !safeS3MetaRe.MatchString(e.Code) {
		return "Error"
	}
	if clierrors.SanitizeCloudBodyWithExtra(e.Code, secretKey) != e.Code {
		return "Error"
	}
	return e.Code
}

// Bucket describes a bucket.
type Bucket struct {
	Name    string `json:"name"`
	Created string `json:"created,omitempty"`
}

// ListBuckets lists all buckets.
func (c *Client) ListBuckets(ctx context.Context) ([]Bucket, error) {
	ctx = httpretry.Operation(ctx)
	bs, err := c.mc.ListBuckets(ctx)
	if err != nil {
		return nil, fmt.Errorf(i18n.T("list buckets: %w", "список бакетов: %w"), c.sanitizeErr(err))
	}
	out := make([]Bucket, 0, len(bs))
	for _, b := range bs {
		out = append(out, Bucket{Name: b.Name, Created: b.CreationDate.Format(time.RFC3339)})
	}
	return out, nil
}

// Object describes an object entry.
type Object struct {
	Key          string `json:"key"`
	Size         int64  `json:"size"`
	LastModified string `json:"last_modified,omitempty"`
}

// ListObjects lists up to maxKeys objects under prefix.
func (c *Client) ListObjects(ctx context.Context, bucket, prefix string, maxKeys int) ([]Object, error) {
	ctx = httpretry.Operation(ctx)
	if maxKeys <= 0 {
		maxKeys = 1000
	}
	opts := minio.ListObjectsOptions{Prefix: prefix, Recursive: true, MaxKeys: maxKeys}
	var out []Object
	for obj := range c.mc.ListObjects(ctx, bucket, opts) {
		if obj.Err != nil {
			return nil, notFound(fmt.Errorf(i18n.T("list objects: %w", "список объектов: %w"), c.sanitizeErr(obj.Err)), bucket, prefix)
		}
		out = append(out, Object{Key: obj.Key, Size: obj.Size, LastModified: obj.LastModified.Format(time.RFC3339)})
		if len(out) >= maxKeys {
			break
		}
	}
	return out, nil
}

// TooLargeError: the object is over the limit GetObject was given.
type TooLargeError struct {
	Size  int64 // the object's size; 0 when unknown
	Limit int64
}

func (e *TooLargeError) Error() string {
	if e.Size > 0 {
		return fmt.Sprintf("object is %d bytes, over the %d-byte limit", e.Size, e.Limit)
	}
	return fmt.Sprintf("object is over the %d-byte limit", e.Limit)
}

// GetObject returns an object's bytes, at most limit of them (limit <= 0:
// no limit). A larger object is a *TooLargeError, read no further than
// the limit: an object can be up to 5 TB (docs, Object Storage limits).
func (c *Client) GetObject(ctx context.Context, bucket, key string, limit int64) ([]byte, error) {
	ctx = httpretry.Operation(ctx)
	obj, err := c.mc.GetObject(ctx, bucket, key, minio.GetObjectOptions{})
	if err != nil {
		return nil, notFound(fmt.Errorf(i18n.T("get object: %w", "чтение объекта: %w"), c.sanitizeErr(err)), bucket, key)
	}
	defer obj.Close()
	var r io.Reader = obj
	if limit > 0 {
		// The size from the answer's headers, before any body is read.
		st, serr := obj.Stat()
		if serr != nil {
			var mr minio.ErrorResponse
			if errors.As(serr, &mr) && mr.StatusCode == http.StatusNotFound {
				// HEAD 404 has no body and cannot distinguish a gateway/route
				// 404 from genuine S3 NoSuchBucket/NoSuchKey XML; fall through
				// to a bounded GET so S3RouteNotFoundAsBadGateway classifies
				// the response body before minio synthesizes NOT_FOUND.
				obj.Close()
				obj2, gerr := c.mc.GetObject(ctx, bucket, key, minio.GetObjectOptions{})
				if gerr != nil {
					return nil, notFound(fmt.Errorf(i18n.T("get object: %w", "чтение объекта: %w"), c.sanitizeErr(gerr)), bucket, key)
				}
				defer obj2.Close()
				r = io.LimitReader(obj2, limit+1)
			} else {
				var ce *clierrors.CLIError
				if e := notFound(c.sanitizeErr(serr), bucket, key); errors.As(e, &ce) {
					return nil, e
				}
				r = io.LimitReader(obj, limit+1)
			}
		} else if st.Size > limit {
			return nil, &TooLargeError{Size: st.Size, Limit: limit}
		} else {
			r = io.LimitReader(obj, limit+1)
		}
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, notFound(fmt.Errorf(i18n.T("read object %s/%s: %w", "чтение объекта %s/%s: %w"), bucket, key, c.sanitizeErr(err)), bucket, key)
	}
	if limit > 0 && int64(len(data)) > limit {
		return nil, &TooLargeError{Limit: limit}
	}
	return data, nil
}

// CheckBucketName refuses a name of an existing bucket that S3 cannot take
// ("../x", "a/b") — by the client's own rule (s3utils.CheckValidBucketName),
// which minio applies to every call anyway: USAGE in the language of the
// CLI, before the preview and the request. minio's English text reached
// the person, and minio-go 7.4 added a check of path-shaped names (CI of
// Dependabot #166). The stricter rule of a new bucket is bucketName in
// internal/tools.
func CheckBucketName(bucket string) error {
	if s3utils.CheckValidBucketName(bucket) == nil {
		return nil
	}
	return clierrors.New(clierrors.CodeUsage,
		i18n.T("the bucket name is not a valid S3 bucket name", "имя бакета не подходит для S3"),
		i18n.T("The buckets of these keys are listed by s3_buckets; a name has no '/' or '\\'.",
			"Бакеты этих ключей — в выводе s3_buckets; в имени нет '/' и '\\'."))
}

// notFound gives a missing bucket or object its code: NOT_FOUND (exit 4),
// not API_ERROR (release audit, L-15: s3_get of a missing object was rc 5).
// Any other error is returned as it is.
func notFound(err error, bucket, key string) error {
	if httpretry.RouteNotFound(err) {
		return err
	}
	var resp minio.ErrorResponse
	if !errors.As(err, &resp) {
		return err
	}
	switch {
	case resp.Code == "NoSuchBucket":
		return clierrors.Wrap(clierrors.CodeNotFound, i18n.Tf("bucket %q not found", "бакет %q не найден", bucket),
			i18n.T("s3_buckets lists the buckets of these keys.", "Бакеты этих ключей — в выводе s3_buckets."), err)
	case resp.Code == "NoSuchKey":
		return clierrors.Wrap(clierrors.CodeNotFound, i18n.Tf("object %s/%s not found", "объект %s/%s не найден", bucket, key),
			i18n.T("s3_ls lists the objects of the bucket.", "Объекты бакета — в выводе s3_ls."), err)
	}
	return err
}

// PutObjectMeta uploads bytes to bucket/key and returns size and version metadata.
func (c *Client) PutObjectMeta(ctx context.Context, bucket, key string, data []byte, contentType string) (PutResult, error) {
	ctx = httpretry.Operation(ctx)
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	info, err := c.mc.PutObject(ctx, bucket, key, bytes.NewReader(data), int64(len(data)), minio.PutObjectOptions{ContentType: contentType})
	if err != nil {
		return PutResult{}, fmt.Errorf(i18n.T("put object: %w", "загрузка объекта: %w"), c.sanitizeErr(err))
	}
	return PutResult{Size: info.Size, VersionID: info.VersionID}, nil
}

// RemoveObjectMeta deletes bucket/key and reports whether S3 only added a
// delete marker (versioned bucket).
func (c *Client) RemoveObjectMeta(ctx context.Context, bucket, key string) (RemoveResult, error) {
	ctx = httpretry.Operation(ctx)
	var res RemoveResult
	ctx = context.WithValue(ctx, removeObserverKey{}, &res)
	if err := c.mc.RemoveObject(ctx, bucket, key, minio.RemoveObjectOptions{}); err != nil {
		return RemoveResult{}, fmt.Errorf(i18n.T("remove object: %w", "удаление объекта: %w"), c.sanitizeErr(err))
	}
	return res, nil
}

// AccessDenied tells an error of S3 that refuses the request to this key
// (403 AccessDenied): the key may not do this, which says nothing of the
// resource.
func AccessDenied(err error) bool {
	var resp minio.ErrorResponse
	return errors.As(err, &resp) && (resp.Code == "AccessDenied" || resp.StatusCode == http.StatusForbidden)
}

// MakeBucket creates a bucket. region defaults to the client's configured
// region. existed tells a bucket S3 refused to create because the caller
// has it already: not an error, and not a bucket this call made. The
// bucket is the caller's only when S3 says so (BucketAlreadyOwnedByYou)
// or the caller's own list holds it: a HEAD answers for a bucket of
// another account with public read as well, so it does not tell
// («Риск», conclusion 130).
func (c *Client) MakeBucket(ctx context.Context, bucket, region string) (existed bool, err error) {
	ctx = httpretry.Operation(ctx)
	if region == "" {
		region = c.region
	}
	if err := c.mc.MakeBucket(ctx, bucket, minio.MakeBucketOptions{Region: region}); err != nil {
		if minio.ToErrorResponse(err).Code == "BucketAlreadyOwnedByYou" {
			return true, nil
		}
		if own, errList := c.ListBuckets(ctx); errList == nil {
			for _, b := range own {
				if b.Name == bucket {
					return true, nil
				}
			}
		}
		return false, fmt.Errorf(i18n.T("create bucket: %w", "создание бакета: %w"), c.sanitizeErr(err))
	}
	return false, nil
}

// RemoveBucket deletes an EMPTY bucket.
func (c *Client) RemoveBucket(ctx context.Context, bucket string) error {
	ctx = httpretry.Operation(ctx)
	if err := c.mc.RemoveBucket(ctx, bucket); err != nil {
		return fmt.Errorf(i18n.T("remove bucket: %w", "удаление бакета: %w"), c.sanitizeErr(err))
	}
	return nil
}

type s3StatusError struct {
	cloud error
	resp  minio.ErrorResponse
}

func (e *s3StatusError) Error() string {
	var ce *clierrors.CLIError
	if errors.As(e.cloud, &ce) {
		return ce.Message
	}
	return e.cloud.Error()
}

func (e *s3StatusError) Unwrap() []error { return []error{e.cloud, e.resp} }

type sanitizedTransportError struct {
	msg   string
	cause error
}

func (e *sanitizedTransportError) Error() string { return e.msg }

func (e *sanitizedTransportError) Unwrap() error { return e.cause }

type sanitizedMultiError struct {
	msg    string
	causes []error
}

func (e *sanitizedMultiError) Error() string   { return e.msg }
func (e *sanitizedMultiError) Unwrap() []error { return e.causes }

type sanitizedNetError struct {
	msg       string
	timeout   bool
	temporary bool
	cause     error
}

func (e *sanitizedNetError) Error() string   { return e.msg }
func (e *sanitizedNetError) Timeout() bool   { return e.timeout }
func (e *sanitizedNetError) Temporary() bool { return e.temporary }
func (e *sanitizedNetError) Unwrap() error   { return e.cause }

func sanitizeTransportCause(err error, secretKey string, depth int) (error, bool) {
	if err == nil || err == context.Canceled || err == context.DeadlineExceeded {
		return err, false
	}
	if _, ok := err.(syscall.Errno); ok {
		return err, false
	}
	if depth > 32 {
		msg := err.Error()
		if clean := clierrors.SanitizeCloudBodyWithExtra(msg, secretKey); clean != msg {
			return errors.New(clean), true
		}
		return err, false
	}
	switch e := err.(type) {
	case *url.Error:
		cleanURL := clierrors.SanitizeCloudBodyWithExtra(e.URL, secretKey)
		inner, innerChanged := sanitizeTransportCause(e.Err, secretKey, depth+1)
		if cleanURL == e.URL && !innerChanged {
			return err, false
		}
		return &url.Error{Op: e.Op, URL: cleanURL, Err: inner}, true
	case *net.OpError:
		inner, innerChanged := sanitizeTransportCause(e.Err, secretKey, depth+1)
		if !innerChanged {
			return err, false
		}
		cp := *e
		cp.Err = inner
		return &cp, true
	case *net.DNSError:
		cleanErr := clierrors.SanitizeCloudBodyWithExtra(e.Err, secretKey)
		cleanName := clierrors.SanitizeCloudBodyWithExtra(e.Name, secretKey)
		cleanServer := clierrors.SanitizeCloudBodyWithExtra(e.Server, secretKey)
		if cleanErr == e.Err && cleanName == e.Name && cleanServer == e.Server {
			return err, false
		}
		cp := *e
		cp.Err = cleanErr
		cp.Name = cleanName
		cp.Server = cleanServer
		return &cp, true
	case *tls.CertificateVerificationError:
		inner, innerChanged := sanitizeTransportCause(e.Err, secretKey, depth+1)
		if !innerChanged {
			return err, false
		}
		cp := *e
		cp.Err = inner
		return &cp, true
	case x509.SystemRootsError:
		inner, innerChanged := sanitizeTransportCause(e.Err, secretKey, depth+1)
		if !innerChanged {
			return err, false
		}
		return x509.SystemRootsError{Err: inner}, true
	case net.Error:
		msg := e.Error()
		clean := clierrors.SanitizeCloudBodyWithExtra(msg, secretKey)
		var inner error
		var innerChanged bool
		if u := errors.Unwrap(err); u != nil {
			inner, innerChanged = sanitizeTransportCause(u, secretKey, depth+1)
		}
		if clean == msg && !innerChanged {
			return err, false
		}
		isTemp := false
		if tmp, ok := err.(interface{ Temporary() bool }); ok {
			isTemp = tmp.Temporary()
		}
		return &sanitizedNetError{
			msg:       clean,
			timeout:   e.Timeout(),
			temporary: isTemp,
			cause:     inner,
		}, true
	default:
		msg := err.Error()
		clean := clierrors.SanitizeCloudBodyWithExtra(msg, secretKey)
		if multi, ok := err.(interface{ Unwrap() []error }); ok {
			orig := multi.Unwrap()
			sanitized := make([]error, len(orig))
			anyChanged := false
			for i, ch := range orig {
				sc, changed := sanitizeTransportCause(ch, secretKey, depth+1)
				sanitized[i] = sc
				if changed {
					anyChanged = true
				}
			}
			if clean == msg && !anyChanged {
				return err, false
			}
			return &sanitizedMultiError{msg: clean, causes: sanitized}, true
		}
		if u := errors.Unwrap(err); u != nil {
			inner, innerChanged := sanitizeTransportCause(u, secretKey, depth+1)
			if clean == msg && !innerChanged {
				return err, false
			}
			return &sanitizedTransportError{msg: clean, cause: inner}, true
		}
		if clean != msg {
			return errors.New(clean), true
		}
		return err, false
	}
}

func sanitizeS3Meta(v, secretKey string) string {
	if v == "" {
		return ""
	}
	if clierrors.EchoesActiveSecret(v, secretKey) {
		return "[REDACTED]"
	}
	clean := clierrors.SanitizeCloudBodyWithExtra(v, secretKey)
	if clean == v && safeS3MetaRe.MatchString(v) {
		return v
	}
	return clean
}

// sanitizeErr masks reflected secrets in S3 error responses while preserving
// both the numeric HTTP status (via clierrors.Cloud) and minio.ErrorResponse
// fields (Code, StatusCode) for callers using errors.As, as well as the
// underlying transport cause for errors.Is / errors.As.
func (c *Client) sanitizeErr(err error) error {
	return sanitizeErrWithSecret(err, c.secretKey)
}

func sanitizeErrWithSecret(err error, secretKey string) error {
	if err == nil {
		return nil
	}
	var resp minio.ErrorResponse
	if errors.As(err, &resp) {
		resp.Message = clierrors.SanitizeCloudBodyWithExtra(resp.Message, secretKey)
		resp.Code = clierrors.SanitizeCloudBodyWithExtra(resp.Code, secretKey)
		resp.Resource = clierrors.SanitizeCloudBodyWithExtra(resp.Resource, secretKey)
		resp.Key = clierrors.SanitizeCloudBodyWithExtra(resp.Key, secretKey)
		resp.BucketName = clierrors.SanitizeCloudBodyWithExtra(resp.BucketName, secretKey)
		resp.Server = clierrors.SanitizeCloudBodyWithExtra(resp.Server, secretKey)
		resp.RequestID = sanitizeS3Meta(resp.RequestID, secretKey)
		resp.HostID = sanitizeS3Meta(resp.HostID, secretKey)
		resp.Region = sanitizeS3Meta(resp.Region, secretKey)
		if resp.StatusCode > 0 {
			msg := resp.Message
			if msg == "" {
				msg = resp.Code
			}
			cloud := clierrors.CloudWithExtra("s3", resp.StatusCode, msg, secretKey)
			if httpretry.RouteNotFound(cloud) {
				cloud = clierrors.Wrap(clierrors.CodeAPIError, cloud.Error(), clierrors.RouteNotFoundHint(), cloud)
			} else if resp.StatusCode == http.StatusNotFound && resp.Code != "NoSuchBucket" && resp.Code != "NoSuchKey" {
				cloud = clierrors.Wrap(clierrors.CodeAPIError, cloud.Error(), "", cloud)
			}
			return &s3StatusError{
				cloud: cloud,
				resp:  resp,
			}
		}
		return resp
	}
	if sanitized, changed := sanitizeTransportCause(err, secretKey, 0); changed {
		return sanitized
	}
	return err
}
