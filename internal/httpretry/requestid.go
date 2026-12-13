// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package httpretry

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"unicode"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
)

// RequestIDHeader is the header that names a request to Cloud.ru: evo
// sends a new UUID in it with every request (withHeaders), and the error
// of a call names it (FailedRequest), so support finds the request by it
// (release plan 1.9). Most services answer an id of their own in it.
const RequestIDHeader = "X-Request-Id"

// NewRequestID is a random UUID, version 4: the X-Request-Id of a request
// a caller repeats itself (the IAM exchange), so its attempts share one.
func NewRequestID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

type operationKey struct{}

type operation struct {
	mu  sync.Mutex
	ids map[string]string // by the method and the URL of a request
}

// Operation is ctx for one operation of a client that makes its request
// anew for each attempt (minio, the client of S3): a request with the
// method and the URL of one sent before it in ctx is its repeat and takes
// its X-Request-Id, so the attempts of the operation share one, as the
// attempts of Transport do (#1934). Another request — a page, the next
// step — gets an id of its own.
func Operation(ctx context.Context) context.Context {
	return context.WithValue(ctx, operationKey{}, &operation{ids: map[string]string{}})
}

// requestID is the X-Request-Id of req: a new one, or, in an Operation,
// the one of the request it repeats.
func requestID(req *http.Request) string {
	op, ok := req.Context().Value(operationKey{}).(*operation)
	if !ok || req.URL == nil {
		return NewRequestID()
	}
	key := req.Method + " " + req.URL.String()
	op.mu.Lock()
	defer op.mu.Unlock()
	if id := op.ids[key]; id != "" {
		return id
	}
	id := NewRequestID()
	op.ids[key] = id
	return id
}

// Failed is a request of a call the API answered with an error, or did not
// answer (Status 0): the id evo sent and the id the answer carried, "" when
// it carried none, or one not in the form of an id.
type Failed struct {
	Status   int
	Sent     string
	Answered string
	// write: the request was not a read (readMethod).
	write bool
}

// answeredID is the form of an id an answer may carry: the value is the
// service's, and it goes into the text of an error a model reads.
var answeredID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,63}$`)

type traceKey struct{}

type activeSecretsKey struct{}

// WithActiveSecrets attaches request-scoped active credentials to ctx so
// response X-Request-Id filtering can check them even after global secret FIFO
// eviction. Attached values are read-only on ctx and are never persisted into
// FailedRequest or public error metadata.
func WithActiveSecrets(ctx context.Context, secrets ...string) context.Context {
	if ctx == nil || len(secrets) == 0 {
		return ctx
	}
	existing := ActiveSecretsFromContext(ctx)
	seen := make(map[string]struct{}, len(existing)+len(secrets))
	merged := make([]string, 0, len(existing)+len(secrets))
	for _, s := range existing {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if _, dup := seen[s]; !dup {
			seen[s] = struct{}{}
			merged = append(merged, s)
		}
	}
	added := false
	for _, s := range secrets {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if _, dup := seen[s]; !dup {
			seen[s] = struct{}{}
			merged = append(merged, s)
			added = true
		}
	}
	if !added {
		return ctx
	}
	return context.WithValue(ctx, activeSecretsKey{}, merged)
}

// ActiveSecretsFromContext returns request-scoped active credentials attached
// via WithActiveSecrets (or nil when none were attached).
func ActiveSecretsFromContext(ctx context.Context) []string {
	if ctx == nil {
		return nil
	}
	v, _ := ctx.Value(activeSecretsKey{}).([]string)
	return v
}

type trace struct {
	mu     sync.Mutex
	failed []Failed
}

// TraceRequests is ctx for a call whose failed requests are kept
// (FailedRequest). Over a context that already traces, it is ctx: the
// steps of a call are the call's.
func TraceRequests(ctx context.Context) context.Context {
	if _, ok := ctx.Value(traceKey{}).(*trace); ok {
		return ctx
	}
	return context.WithValue(ctx, traceKey{}, &trace{})
}

// FailedRequest is the request of the call of ctx (TraceRequests) its
// error is about: the last write answered with status, or, with status 0,
// not answered at all — else the last read so answered. A call whose
// write is refused reads after it to say why, and that read may be
// answered alike (POST 403, then GET 403: #1754): the error is the
// write's.
func FailedRequest(ctx context.Context, status int) (Failed, bool) {
	t, ok := ctx.Value(traceKey{}).(*trace)
	if !ok {
		return Failed{}, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	var read *Failed
	for i := len(t.failed) - 1; i >= 0; i-- {
		f := &t.failed[i]
		switch {
		case f.Status != status:
		case f.write:
			return *f, true
		case read == nil:
			read = f
		}
	}
	if read != nil {
		return *read, true
	}
	return Failed{}, false
}

// maxFailed bounds what a trace keeps: a call that polls through a long
// failure does not grow it without end.
const maxFailed = 64

// traced notes the outcome of req, sent with its id: an error, or an
// answer of 400 and above.
func traced(req *http.Request, resp *http.Response, err error) {
	t, ok := req.Context().Value(traceKey{}).(*trace)
	if !ok {
		return
	}
	f := Failed{Sent: req.Header.Get(RequestIDHeader), write: !readMethod(req.Method)}
	switch {
	case err != nil:
	case resp.StatusCode >= 400:
		f.Status = resp.StatusCode
		if id := resp.Header.Get(RequestIDHeader); answeredID.MatchString(id) &&
			!inRequest(req, id) && (resp.Request == nil || !inRequest(resp.Request, id)) &&
			!clerrors.EchoesActiveSecret(id, requestActiveSecrets(req, resp.Request)...) {
			f.Answered = id
		}
	default:
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.failed) == maxFailed {
		t.failed = append(t.failed[:0], t.failed[1:]...)
	}
	t.failed = append(t.failed, f)
}

// inRequest reports whether id echoes what req sent other than its own
// X-Request-Id — a header, the query or the body: an answer that echoes a
// key or a token of the request (a short opaque token has the form of an
// id) names no request, and its value is a secret that must not reach the
// text of an error (#1751). The secret of a key exchange is in the body
// («Риск», conclusion 202). An echo is id within a value of the request,
// or a value within id — the secret with a prefix or a suffix around it
// («Риск», conclusion 249). Case does not tell them apart: a service that
// echoes the value in another case echoes the same secret. traced asks of
// the answer's request too: a renewed token is set on a clone of the
// caller's request (renewing).
func inRequest(req *http.Request, id string) bool {
	id = strings.ToLower(id)
	echoes := func(v string) bool {
		if strings.Contains(strings.ToLower(v), id) {
			return true
		}
		for _, part := range strings.FieldsFunc(v, valueSeparator) {
			if len(part) >= minEchoValue && strings.Contains(id, strings.ToLower(part)) {
				return true
			}
		}
		return false
	}
	for name, vs := range req.Header {
		if http.CanonicalHeaderKey(name) == RequestIDHeader {
			continue
		}
		for _, v := range vs {
			if echoes(v) {
				return true
			}
		}
	}
	if req.URL != nil {
		if q, err := url.QueryUnescape(req.URL.RawQuery); echoes(req.URL.RawQuery) || err == nil && echoes(q) {
			return true
		}
	}
	return inBody(req, echoes)
}

// minEchoValue is the shortest value of a request whose presence within an
// answered id makes it an echo: shorter ones (true, GET, a port) are in
// many an id that echoes nothing.
const minEchoValue = 8

// valueSeparator splits a header, a query or a form into its values: a
// scheme from its token (Bearer), a name from its value, one pair from
// the next.
func valueSeparator(r rune) bool {
	return unicode.IsSpace(r) || strings.ContainsRune(`,;=&"'`, r)
}

// maxEchoBody bounds the body inRequest reads again: a key exchange or a
// form is small, an upload is not where a credential goes.
const maxEchoBody = 64 << 10

// inBody reports whether the body req sent may hold what has looks for:
// read again (GetBody), as sent, form-decoded, or in a string of it as
// JSON, decoded (an escape does not hide a value). A body that cannot be
// read again whole — no GetBody, over maxEchoBody, a read that fails —
// may hold it: an answered value not shown absent from the request is no
// id (#1933).
func inBody(req *http.Request, has func(string) bool) bool {
	if req.GetBody == nil {
		return req.Body != nil && req.Body != http.NoBody
	}
	if req.ContentLength > maxEchoBody {
		return true
	}
	rc, err := req.GetBody()
	if err != nil {
		return true
	}
	defer rc.Close()
	b, _, err := peek(rc, maxEchoBody+1)
	if err != nil || len(b) > maxEchoBody {
		return true
	}
	if has(string(b)) {
		return true
	}
	if q, err := url.QueryUnescape(string(b)); err == nil && has(q) {
		return true
	}
	return inJSON(b, has)
}

// inJSON reports whether a string or a number of b, read as JSON, holds
// what has looks for: keys and values alike. A body that is not JSON
// holds none.
func inJSON(b []byte, has func(string) bool) bool {
	if !json.Valid(b) {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	for {
		tok, err := d.Token()
		if err != nil {
			return false
		}
		switch v := tok.(type) {
		case string:
			if has(v) {
				return true
			}
		case json.Number:
			if has(v.String()) {
				return true
			}
		}
	}
}

var requestSecretFieldSet = map[string]bool{
	"secret":                               true,
	"client_secret":                        true,
	"clientsecret":                         true,
	"password":                             true,
	"passwd":                               true,
	"pass":                                 true,
	"token":                                true,
	"access_token":                         true,
	"accesstoken":                          true,
	"refresh_token":                        true,
	"refreshtoken":                         true,
	"id_token":                             true,
	"idtoken":                              true,
	"bearer_token":                         true,
	"bearertoken":                          true,
	"api_key":                              true,
	"apikey":                               true,
	"api_secret":                           true,
	"apisecret":                            true,
	"secret_key":                           true,
	"secretkey":                            true,
	"private_key":                          true,
	"privatekey":                           true,
	"x-api-key":                            true,
	"x_api_key":                            true,
	"cloudru_secret":                       true,
	"cloudru_key_secret":                   true,
	"cloudru_api_key":                      true,
	"cloudru_access_token":                 true,
	"cloudru_s3_secret_key":                true,
	"evolution_service_account_key_secret": true,
	"mcp_bearer_token":                     true,
}

// requestActiveSecrets gathers request-scoped credentials from ctx, credential
// headers (Authorization, X-Api-Key, etc.), secret query parameters, and
// replayable JSON/form secret fields for both the initial request and any
// renewed request on resp. Values are used only transiently to filter response
// X-Request-Id and are never persisted.
func requestActiveSecrets(req, respReq *http.Request) []string {
	seen := map[string]struct{}{}
	var out []string
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" {
			return
		}
		if _, dup := seen[s]; dup {
			return
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	collectFrom := func(r *http.Request) {
		if r == nil {
			return
		}
		for _, s := range ActiveSecretsFromContext(r.Context()) {
			add(s)
		}
		for name, vs := range r.Header {
			canon := http.CanonicalHeaderKey(name)
			if canon == RequestIDHeader {
				continue
			}
			low := strings.ToLower(canon)
			switch {
			case canon == "Authorization" || canon == "Proxy-Authorization":
				for _, v := range vs {
					extractAuthorizationSecrets(v, add)
				}
			case isCredentialHeaderName(low):
				for _, v := range vs {
					extractCredentialHeaderValue(v, add)
				}
			}
		}
		if r.URL != nil && r.URL.RawQuery != "" {
			if q, err := url.ParseQuery(r.URL.RawQuery); err == nil {
				for k, vs := range q {
					if requestSecretFieldSet[strings.ToLower(k)] {
						for _, v := range vs {
							add(v)
						}
					}
				}
			}
		}
		extractBodySecrets(r, add)
	}
	collectFrom(req)
	if respReq != nil && respReq != req {
		collectFrom(respReq)
	}
	return out
}

func isCredentialHeaderName(low string) bool {
	if strings.HasPrefix(low, "content-") || strings.HasPrefix(low, "accept") || low == "user-agent" || low == "host" {
		return false
	}
	for _, needle := range []string{"api-key", "apikey", "token", "secret", "password", "passwd", "credential"} {
		if strings.Contains(low, needle) {
			return true
		}
	}
	return false
}

func extractAuthorizationSecrets(v string, add func(string)) {
	trim := strings.TrimSpace(v)
	if trim == "" {
		return
	}
	scheme, rest, hasSpace := strings.Cut(trim, " ")
	if !hasSpace {
		add(trim)
		return
	}
	rest = strings.TrimSpace(rest)
	if rest == "" {
		return
	}
	switch strings.ToLower(scheme) {
	case "aws4-hmac-sha256":
		for _, part := range strings.Split(rest, ",") {
			k, val, ok := strings.Cut(strings.TrimSpace(part), "=")
			if ok && strings.EqualFold(strings.TrimSpace(k), "Signature") {
				add(val)
			}
		}
	case "basic":
		add(rest)
		if dec, err := base64.StdEncoding.DecodeString(rest); err == nil {
			if _, pass, ok := strings.Cut(string(dec), ":"); ok && pass != "" {
				add(pass)
			}
		}
	default:
		add(rest)
	}
}

func extractCredentialHeaderValue(v string, add func(string)) {
	trim := strings.TrimSpace(v)
	if trim == "" {
		return
	}
	// Cloud.ru composite keyId:secret format — avoid treating the public keyId
	// portion as a prefix secret while protecting the secret portion.
	if _, sec, ok := strings.Cut(trim, ":"); ok && sec != "" {
		add(sec)
		return
	}
	add(trim)
}

func extractBodySecrets(req *http.Request, add func(string)) {
	if req.GetBody == nil || req.ContentLength > maxEchoBody {
		return
	}
	rc, err := req.GetBody()
	if err != nil {
		return
	}
	defer rc.Close()
	b, _, err := peek(rc, maxEchoBody+1)
	if err != nil || len(b) == 0 || len(b) > maxEchoBody {
		return
	}
	trimmed := bytes.TrimSpace(b)
	if len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') && json.Valid(trimmed) {
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		dec.UseNumber()
		var root any
		if dec.Decode(&root) == nil {
			extractJSONSecretValues(root, 0, add)
		}
		return
	}
	if q, err := url.ParseQuery(string(b)); err == nil {
		for k, vs := range q {
			if requestSecretFieldSet[strings.ToLower(k)] {
				for _, v := range vs {
					add(v)
				}
			}
		}
	}
}

func extractJSONSecretValues(node any, depth int, add func(string)) {
	if depth > 16 {
		return
	}
	switch x := node.(type) {
	case map[string]any:
		for k, val := range x {
			low := strings.ToLower(k)
			isAuth := low == "authorization" || low == "proxy-authorization"
			isSecret := requestSecretFieldSet[low]
			switch tv := val.(type) {
			case string:
				if isAuth {
					extractAuthorizationSecrets(tv, add)
				} else if isSecret {
					add(tv)
				}
			case json.Number:
				if isSecret {
					add(tv.String())
				}
			default:
				extractJSONSecretValues(val, depth+1, add)
			}
		}
	case []any:
		for _, item := range x {
			extractJSONSecretValues(item, depth+1, add)
		}
	}
}
