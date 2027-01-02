// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

// Package httpretry is an http.RoundTripper that repeats requests Cloud.ru
// did not apply: a dropped connection on a read, 429, and 502/503/504 on a
// read. The compute adapter keeps its own loop (internal/provision); the
// other service clients get this transport.
package httpretry

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"encoding/xml"
	"errors"
	"io"
	"math"
	"mime"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/product"
)

// HTTP/2 health check of the base transport: a connection that read
// nothing for h2ReadIdle is pinged, and one that does not answer the ping
// in h2PingTimeout is closed, so the next request dials again. Without it a
// long-lived server (evo mcp) kept a connection that died behind a proxy,
// and every call on it waited for its client's timeout (60 s) until the
// server was restarted (LLM run of Grok on 1.6.0, G2-6).
const (
	h2ReadIdle    = 30 * time.Second
	h2PingTimeout = 15 * time.Second
)

// MinTLS is the oldest TLS evo speaks: its own declaration, not the default
// of the Go release it is built with (release plan 1.9). TLS 1.3 as the
// minimum waits for a probe of every address evo calls.
const MinTLS = tls.VersionTLS12

// NewBaseTransport is a new transport with the settings of
// http.DefaultTransport (the proxy of the environment, dial and TLS
// timeouts, HTTP/2), the minimum of TLS (MinTLS) and the health check of an
// HTTP/2 connection. Each call makes its own, for a caller that changes it
// (verify's TLS).
func NewBaseTransport() *http.Transport {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if tr.TLSClientConfig == nil {
		tr.TLSClientConfig = &tls.Config{}
	}
	tr.TLSClientConfig.MinVersion = MinTLS
	tr.HTTP2 = &http.HTTP2Config{SendPingTimeout: h2ReadIdle, PingTimeout: h2PingTimeout}
	return tr
}

// DefaultBase is the transport under every HTTP client of evo that sets no
// Base of its own: the retrying Transport, UserAgent and the clients built
// on them. It is read at each request, so a test that answers for the cloud
// replaces it alone.
var DefaultBase http.RoundTripper = NewBaseTransport()

// DefaultBackoff is the initial retry delay used by Transport when
// Transport.Backoff is zero. Tests may shorten it to avoid multi-second waits.
var DefaultBackoff = time.Second

const (
	// MaxRetries is the number of repeats after the first attempt.
	MaxRetries = 3
	// maxRetryAfter caps a server-sent Retry-After.
	maxRetryAfter = 30 * time.Second
)

// Transport repeats a request on:
//   - a transport error (connection reset, EOF; not a certificate the system
//     does not trust) — GET and HEAD only: a POST,
//     PUT, PATCH or DELETE may have reached the server, and a repeated DELETE
//     answers 404, which the service clients report as an error;
//   - 429 — any method whose body can be replayed: the server refused it;
//   - 502, 503, 504 — GET and HEAD only.
//
// Waits double from Backoff (1 s by default); a Retry-After of up to 30 s
// replaces the wait. The request context stops the waits.
type Transport struct {
	Base    http.RoundTripper // nil: DefaultBase
	Backoff time.Duration     // first wait; 0: 1 s
	Policy  Policy            // what is repeated besides the above
}

// Policy widens what a Transport repeats, for an API whose answers allow
// it. The zero Policy repeats only what the Transport's doc lists.
type Policy struct {
	// DropMethods are methods besides GET and HEAD repeated after a
	// transport error: e.g. a Compute DELETE retried with WriteRetry tracking
	// so a subsequent 404 is not misread as "already absent".
	DropMethods []string
	// ReadStatuses are statuses besides 502, 503 and 504 a GET or HEAD is
	// repeated on: a 500 of an API that answers it under load.
	ReadStatuses []int
	// BackoffOnly ignores Retry-After: the waits stay the doubling backoff
	// (an API whose Retry-After would hold a create for minutes).
	BackoffOnly bool
	// Keep404 leaves a 404 without the service's body as it is
	// (RouteNotFoundAsBadGateway): an API that answers 404 to a property
	// of the key rather than to a resource, in a form not probed.
	Keep404 bool
}

// NewClient returns an http.Client with this transport. timeout covers all
// attempts together, as http.Client.Timeout does.
func NewClient(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, Transport: &Transport{}}
}

func (t *Transport) base() http.RoundTripper {
	if t.Base != nil {
		return t.Base
	}
	return DefaultBase
}

func readMethod(m string) bool { return m == http.MethodGet || m == http.MethodHead }

type readAttemptsKey struct{}

type readAttempts struct {
	limit int64
	sent  atomic.Int64
}

// LimitReadAttempts caps the GET and HEAD attempts sent through Transport
// with ctx. The returned function reports how many reached the base transport.
func LimitReadAttempts(ctx context.Context, limit int) (context.Context, func() int) {
	a := &readAttempts{limit: int64(limit)}
	return context.WithValue(ctx, readAttemptsKey{}, a), func() int { return int(a.sent.Load()) }
}

func (a *readAttempts) take() bool {
	if a == nil {
		return true
	}
	for {
		n := a.sent.Load()
		if n >= a.limit {
			return false
		}
		if a.sent.CompareAndSwap(n, n+1) {
			return true
		}
	}
}

func (a *readAttempts) exhausted() bool {
	return a != nil && a.sent.Load() >= a.limit
}

type writesKey struct{}

// writes counts the writes of a call; mark is told before each write
// until it says the call is marked, and its error is the answer of every
// write of the call.
type writes struct {
	n      atomic.Int64
	mark   func() (marked bool, err error)
	mu     sync.Mutex
	marked bool
	err    error
}

// CountWrites is ctx for a call whose writes are counted: every request
// that is not a read, sent with this context through any client of evo
// (Transport or UserAgent), is one (Writes), and so is a write that goes
// out other than over HTTP, told by NoteWrite. mark, when not nil, is told
// before a write goes out, until it says the call is marked — a write
// before there is anything to mark does not spend it; an error of it keeps
// that write and every later one of the call from going out. A caller that
// must know whether anything was sent to change the cloud — a call cut
// before an answer changed nothing if it sent no write — counts by it.
func CountWrites(ctx context.Context, mark func() (marked bool, err error)) context.Context {
	return context.WithValue(ctx, writesKey{}, &writes{mark: mark})
}

// Writes is how many writes were sent with ctx since CountWrites; counted
// is false for a context that does not count.
func Writes(ctx context.Context) (n int, counted bool) {
	c, ok := ctx.Value(writesKey{}).(*writes)
	if !ok {
		return 0, false
	}
	return int(c.n.Load()), true
}

// WriteRefused is the error mark answered for the call of ctx: its writes
// were kept back (CountWrites), and the answer of the call is this error,
// not what its handler made of a request that never went out. nil when
// nothing was kept back.
func WriteRefused(ctx context.Context) error {
	if c, ok := ctx.Value(writesKey{}).(*writes); ok {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.err
	}
	return nil
}

// NoteWriteStrict admits a single external mutation. The sender calls it
// immediately before tools/call, after discovery and all read-only checks.
func NoteWriteStrict(ctx context.Context) error {
	c, ok := ctx.Value(writesKey{}).(*writes)
	_, read := ctx.Value(notAChangeKey{}).(bool)
	if !ok || read {
		return i18n.Err("external write requires a write counter", "для внешнего изменения нужен счётчик отправок")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return c.err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Discovery and the write share one deadline. Keep at least ten
	// seconds for the RPC before marking the intent as sent.
	if until, ok := ctx.Deadline(); ok && until.Before(time.Now().Add(10*time.Second)) {
		return context.DeadlineExceeded
	}
	if c.n.Load() != 0 {
		return i18n.Err("external write already counted", "отправка внешнего изменения уже учтена")
	}
	if c.mark != nil {
		c.marked, c.err = c.mark()
		if c.err != nil {
			return c.err
		}
		if !c.marked {
			return i18n.Err("external write requires an open intent", "для внешнего изменения нужно открытое намерение")
		}
	}
	c.n.Add(1)
	return nil
}

// NoteWrite counts one write of ctx right before it goes out. A write
// that goes out other than over HTTP — kubectl, helm, a command over ssh
// — is told by its sender; evo's HTTP clients tell their own. An error:
// the write must not go out (CountWrites).
func NoteWrite(ctx context.Context) error {
	if _, no := ctx.Value(notAChangeKey{}).(bool); no {
		return nil
	}
	c, ok := ctx.Value(writesKey{}).(*writes)
	if !ok {
		return nil
	}
	c.mu.Lock()
	if c.err == nil && c.mark != nil && !c.marked {
		c.marked, c.err = c.mark()
	}
	err := c.err
	c.mu.Unlock()
	if err != nil {
		return err
	}
	c.n.Add(1)
	return nil
}

type notAChangeKey struct{}

// NotAChange is ctx for a request that changes nothing in the cloud
// though it is not a read: the POST for a token (IAM, the OIDC of a
// cluster). It is not counted as a write of the call.
func NotAChange(ctx context.Context) context.Context {
	return context.WithValue(ctx, notAChangeKey{}, true)
}

type onceKey struct{}

// Once is ctx for a request sent once: an error or a status the Transport
// would repeat is the answer at once. For a read beside the one a call is
// for, whose failure the call names instead of waiting it out («Риск»,
// conclusion 209, У1: the interfaces vm_get reads beside the card).
func Once(ctx context.Context) context.Context {
	return context.WithValue(ctx, onceKey{}, true)
}

// IsOnce reports whether a request under ctx is sent once (Once).
func IsOnce(ctx context.Context) bool {
	_, once := ctx.Value(onceKey{}).(bool)
	return once
}

type noStatusRetriesKey struct{}

// NoStatusRetries returns each HTTP response to the caller's retry loop.
// Connection errors still follow the transport's replay policy.
func NoStatusRetries(ctx context.Context) context.Context {
	return context.WithValue(ctx, noStatusRetriesKey{}, true)
}

type countedKey struct{}

// noteWrite counts req when it is a write of a counting context, once: a
// Transport over UserAgent (the Compute client) counts it at the Transport,
// and the request it hands down says so (counted). An error: req must not
// go out.
func noteWrite(req *http.Request) (counted *http.Request, err error) {
	if readMethod(req.Method) || req.Context().Value(countedKey{}) != nil {
		return req, nil
	}
	if err := NoteWrite(req.Context()); err != nil {
		return nil, err
	}
	return req.WithContext(context.WithValue(req.Context(), countedKey{}, true)), nil
}

// UserAgent wraps base (nil: DefaultBase) so that a request
// without a User-Agent carries evo's (product.UserAgent), a request without
// an X-Request-Id a new one, and counts its writes and keeps its failures
// as Transport does (CountWrites, TraceRequests). For the clients that keep their
// own retry loop: the compute adapter, S3 and IAM.
func UserAgent(base http.RoundTripper) http.RoundTripper { return uaTransport{base} }

type uaTransport struct{ base http.RoundTripper }

func (t uaTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	base := t.base
	if base == nil {
		base = DefaultBase
	}
	req, err := noteWrite(singleRequest(withHeaders(req)))
	if err != nil {
		return nil, err
	}
	resp, err := send(base, req)
	if err != nil {
		traced(req, nil, err)
		return nil, err
	}
	resp = answer(req, recordedBy(req, resp))
	traced(req, resp, nil)
	return resp, nil
}

// tokenRejected is told the bearer token of a request a Cloud.ru API
// answered 401 to (OnTokenRejected).
var tokenRejected atomic.Pointer[func(token string)]

// OnTokenRejected sets f to be told the bearer token of every request a
// Cloud.ru API answers 401 to, whichever client sent it: the token
// provider drops that token, so the next call exchanges the key again
// instead of sending a token the services reject until its deadline
// (G140-3). nil stops it. The previous hook is returned for restoration.
func OnTokenRejected(f func(token string)) func(string) {
	var next *func(string)
	if f != nil {
		next = &f
	}
	if prev := tokenRejected.Swap(next); prev != nil {
		return *prev
	}
	return nil
}

// tokenRenewed is asked for the token that replaces a refused one
// (OnTokenRenewed).
var tokenRenewed atomic.Pointer[func(ctx context.Context, token string) (string, bool)]

// OnTokenRenewed sets f to be asked, for the bearer token a service
// refused, the token that replaces it: a new one from the provider that
// issued it, and the request goes once more with that. It returns the
// previously installed hook (nil if none) so tests can restore it.
// A service client takes its token once, when it is built; after
// the machine slept the services refuse it, and a wait would end with
// the 401 of one poll while the operation goes on (process backlog 1.6,
// priority 1). nil stops it.
func OnTokenRenewed(f func(ctx context.Context, token string) (string, bool)) func(ctx context.Context, token string) (string, bool) {
	var next *func(ctx context.Context, token string) (string, bool)
	if f != nil {
		next = &f
	}
	prev := tokenRenewed.Swap(next)
	if prev == nil {
		return nil
	}
	return *prev
}

// renewedToken is req with the bearer token its provider renewed, or req
// as it is.
func renewedToken(req *http.Request) *http.Request {
	tok, ok := strings.CutPrefix(req.Header.Get("Authorization"), "Bearer ")
	f := tokenRenewed.Load()
	if !ok || f == nil {
		return req
	}
	fresh, ok := (*f)(context.WithValue(req.Context(), writeRetryKey{}, (*WriteRetry)(nil)), tok)
	if !ok || fresh == tok {
		return req
	}
	r := req.Clone(req.Context())
	r.Header.Set("Authorization", "Bearer "+fresh)
	return r
}

// answer is the response both transports return: an HTML page as a 502
// (HTMLAsBadGateway), and a 401 to a bearer token reported to
// OnTokenRejected.
func answer(req *http.Request, resp *http.Response) *http.Response {
	// SingleSend reports a 401 at the innermost transport, before it
	// can discard a proxy response. Compute stacks both transports.
	if !IsSingleSend(req) {
		reportRejectedToken(req, resp)
	}
	return HTMLAsBadGateway(resp)
}

func reportRejectedToken(req *http.Request, resp *http.Response) {
	if resp.StatusCode == http.StatusUnauthorized {
		if tok, ok := strings.CutPrefix(req.Header.Get("Authorization"), "Bearer "); ok {
			if f := tokenRejected.Load(); f != nil {
				(*f)(tok)
			}
		}
	}
}

// HTMLAsBadGateway turns a 2xx answer with an HTML page into a 502: the
// APIs of Cloud.ru answer JSON (S3 — XML), so an HTML page is a gateway's
// or a proxy's, not the service's. Read as a success it reported a delete,
// a create or a start that never happened (break r3b, R3B-1); every client
// reports a 502 as an API error. Transport applies it to every answer it
// returns.
func HTMLAsBadGateway(resp *http.Response) *http.Response {
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return resp
	}
	mt, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if !strings.EqualFold(mt, "text/html") {
		return resp
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	resp.Body.Close()
	return badGateway(resp, `{"message":"Cloud.ru answered an HTML page with HTTP `+strconv.Itoa(resp.StatusCode)+` instead of the API's answer"}`)
}

// RouteNotFoundAsBadGateway turns a 404 the service did not write into a
// 502 (D63): a route or an address that is not there, not a resource that
// is gone. Read as «not found», a moved API answered a delete with
// already_deleted while the resource lived on (E1). The service's 404 is
// JSON: an array (compute) or an object with its code and message (VPC,
// NLB, DNS, mk8s, AR, Secret Manager; api-probe 33 and 34, 2 of 2). The
// gateway's is empty, HTML, plain text, {"error_msg": …} (VPC, NLB,
// Container Apps), or grpc-gateway's routing error — code 5 with the
// message "Not Found" and nothing else (DNS, mk8s, AR), which no service
// gives a resource. A HEAD has no body to tell them by and stays a 404.
func RouteNotFoundAsBadGateway(req *http.Request, resp *http.Response) *http.Response {
	if resp.StatusCode != http.StatusNotFound || req.Method == http.MethodHead {
		return resp
	}
	head, body, _ := peek(resp.Body, maxServiceBody)
	// A gateway's answer is short: one that fills the read is the service's.
	if len(head) == maxServiceBody || serviceNotFound(head) {
		resp.Body = body
		return resp
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	resp.Body.Close()
	message := i18n.T(routeNotFoundEN, routeNotFoundRU)
	return badGateway(resp, `{"message":"`+message+`"}`)
}

// S3RouteNotFoundAsBadGateway turns a 404 without a confirmed S3 XML missing-
// resource error (NoSuchBucket / NoSuchKey within maxServiceBody) into a 502
// Bad Gateway with an S3 XML error body carrying the RouteNotFound message.
// HEAD responses have no body and pass through unchanged; broken reads pass
// through with their read error intact so callers fail closed.
func S3RouteNotFoundAsBadGateway(req *http.Request, resp *http.Response) *http.Response {
	if resp.StatusCode != http.StatusNotFound || req.Method == http.MethodHead {
		return resp
	}
	head, body, rerr := peek(resp.Body, maxServiceBody+1)
	if rerr != nil {
		resp.Body = body
		return resp
	}
	if len(head) <= maxServiceBody && s3ServiceNotFound(head) {
		resp.Body = body
		return resp
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	resp.Body.Close()
	var msg bytes.Buffer
	_ = xml.EscapeText(&msg, []byte(i18n.T(routeNotFoundEN, routeNotFoundRU)))
	out := badGateway(resp, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>BadGateway</Code><Message>`+msg.String()+`</Message></Error>`)
	out.Header.Set("Content-Type", "application/xml")
	return out
}

func s3ServiceNotFound(body []byte) bool {
	var e struct {
		XMLName xml.Name
		Code    string `xml:"Code"`
	}
	if xml.Unmarshal(bytes.TrimSpace(body), &e) != nil || e.XMLName.Local != "Error" {
		return false
	}
	return e.Code == "NoSuchBucket" || e.Code == "NoSuchKey"
}

// peek reads the first n bytes of body at most. It returns them and the
// body to give the caller in its place: those bytes, then the rest of
// body — or, when the read ended with an error, that error, not an end
// that reads as the whole answer (#1746, #1769). Every layer of Transport
// that reads a body before its caller does reads it through peek.
func peek(body io.ReadCloser, n int64) ([]byte, io.ReadCloser, error) {
	head, err := io.ReadAll(io.LimitReader(body, n))
	rest := io.Reader(body)
	if err != nil {
		rest = brokenBody{err}
	}
	return head, struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(head), rest), body}, err
}

// brokenBody reads as the error the read of a body ended with.
type brokenBody struct{ err error }

func (b brokenBody) Read([]byte) (int, error) { return 0, b.err }

// Only the transport writes these messages. A service body passes through unchanged.
const (
	routeNotFoundEN = "Cloud.ru answered 404 without the service's answer: the route or the address of the service is not there, and the resource was not checked"
	routeNotFoundRU = "Шлюз Cloud.ru вернул 404 без ответа сервиса. Маршрут или адрес сервиса недоступен. Ресурс не проверен."
)

// RouteNotFound reports whether err carries the answer of
// RouteNotFoundAsBadGateway: whatever the client wrapped it in, its message
// keeps the body.
func RouteNotFound(err error) bool {
	if err == nil {
		return false
	}
	message := err.Error()
	return strings.Contains(message, routeNotFoundEN) || strings.Contains(message, routeNotFoundRU)
}

// Replaced is the header of an answer the transport wrote in place of the
// API's (HTMLAsBadGateway, RouteNotFoundAsBadGateway): a 502 that was not
// repeated, whatever its method.
const Replaced = "Evo-Replaced-Answer"

type writeRetryKey struct{}

// WriteRetry records whether a non-read attempt in a logical HTTP call was
// retried following a transport drop. Attached to a request context with
// WithWriteRetry before client.Do, it spans transport retries, 401 token
// renewals, and HTTP redirects, and cannot be spoofed by a server header.
type WriteRetry struct {
	retried atomic.Bool
}

// RetriedAfterDrop reports whether a non-read attempt in this logical call was
// retried after a transport drop.
func (w *WriteRetry) RetriedAfterDrop() bool {
	return w != nil && w.retried.Load()
}

// WithWriteRetry returns ctx carrying a new WriteRetry tracker and that tracker.
func WithWriteRetry(ctx context.Context) (context.Context, *WriteRetry) {
	w := &WriteRetry{}
	return context.WithValue(ctx, writeRetryKey{}, w), w
}

// maxServiceBody is how much of a 404 serviceNotFound reads.
const maxServiceBody = 64 << 10

// serviceNotFound reports whether body is a service's answer to a resource
// that is not there (RouteNotFoundAsBadGateway).
func serviceNotFound(body []byte) bool {
	body = bytes.TrimSpace(body)
	if len(body) > 0 && body[0] == '[' {
		return json.Valid(body)
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(body, &obj) != nil {
		return false
	}
	_, code := obj["code"]
	_, message := obj["message"]
	if _, gw := obj["error_msg"]; gw && !code && !message {
		return false
	}
	var routing struct {
		Code    json.Number `json:"code"`
		Message string      `json:"message"`
	}
	_ = json.Unmarshal(body, &routing)
	return routing.Code != "5" || routing.Message != http.StatusText(http.StatusNotFound)
}

// badGateway is resp replaced by a 502 with body, a JSON message.
func badGateway(resp *http.Response, body string) *http.Response {
	h := resp.Header.Clone()
	h.Set("Content-Type", "application/json")
	h.Set(Replaced, "1")
	h.Del("Content-Length")
	return &http.Response{
		Status:        "502 Bad Gateway",
		StatusCode:    http.StatusBadGateway,
		Proto:         resp.Proto,
		ProtoMajor:    resp.ProtoMajor,
		ProtoMinor:    resp.ProtoMinor,
		Header:        h,
		Body:          io.NopCloser(strings.NewReader(body)),
		ContentLength: int64(len(body)),
		Request:       resp.Request,
	}
}

// withHeaders returns req with evo's User-Agent and a new X-Request-Id
// (RequestIDHeader), or req itself when it already has both: those of the
// caller stay. A RoundTripper must not change the caller's request.
func withHeaders(req *http.Request) *http.Request {
	ua, id := req.Header.Get("User-Agent") == "", req.Header.Get(RequestIDHeader) == ""
	if !ua && !id {
		return req
	}
	r := req.Clone(req.Context())
	if ua {
		r.Header.Set("User-Agent", product.UserAgent())
	}
	if id {
		r.Header.Set(RequestIDHeader, requestID(req))
	}
	return r
}

// RoundTrip implements http.RoundTripper.
func (t *Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	// One id for every attempt of the request: support sees them as one.
	req = singleRequest(withHeaders(req))
	var reads *readAttempts
	if readMethod(req.Method) {
		reads, _ = req.Context().Value(readAttemptsKey{}).(*readAttempts)
	}
	resp, err := t.renewing(req, reads)
	// The answer RoundTrip gives, whichever way it came — the first one or
	// the one to the renewed token (FB160-1) — is read for a 404 the
	// service did not write (D63).
	if err == nil && !t.Policy.Keep404 {
		resp = RouteNotFoundAsBadGateway(req, resp)
	}
	traced(req, resp, err)
	return resp, err
}

// renewing is roundTrip with one more try of a refused token, renewed.
func (t *Transport) renewing(req *http.Request, reads *readAttempts) (*http.Response, error) {
	retryStatus := req.Context().Value(noStatusRetriesKey{}) == nil
	resp, err := t.roundTrip(req, reads, retryStatus)
	if err != nil || resp.StatusCode != http.StatusUnauthorized || reads.exhausted() || !retryStatus {
		return resp, err
	}
	// A refused token (answer has reported it) is tried once with the
	// one its provider renews: a 401 applied nothing. Refused again, it is
	// the key's, and the 401 is the answer.
	again := renewedToken(req)
	if again == req || (req.Body != nil && req.Body != http.NoBody && req.GetBody == nil) {
		return resp, nil
	}
	if req.Body != nil && req.Body != http.NoBody {
		body, err := req.GetBody()
		if err != nil {
			return resp, nil
		}
		again.Body = body
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	resp.Body.Close()
	return t.roundTrip(again, reads, retryStatus)
}

func (t *Transport) roundTrip(req *http.Request, reads *readAttempts, retryStatus bool) (*http.Response, error) {
	backoff := t.Backoff
	if backoff <= 0 {
		backoff = DefaultBackoff
		if backoff <= 0 {
			backoff = time.Second
		}
	}
	replayable := req.Body == nil || req.Body == http.NoBody || req.GetBody != nil
	for attempt := 0; ; attempt++ {
		r := req
		if attempt > 0 && req.Body != nil && req.Body != http.NoBody {
			body, err := req.GetBody()
			if err != nil {
				return nil, err
			}
			r = req.Clone(req.Context())
			r.Body = body
		}
		wait := backoff
		r, err := noteWrite(r)
		if err != nil {
			return nil, err
		}
		r, below := recordBelow(r)
		if !reads.take() {
			if r.Body != nil {
				r.Body.Close()
			}
			return nil, errors.New(i18n.T("read attempt limit reached", "достигнут предел попыток чтения"))
		}
		resp, err := send(t.base(), r)
		if err == nil && !*below {
			// The API's answer, before the transport reads it: each
			// attempt is one (EnvRecordAnswers).
			resp = recorded(r, resp)
		}
		last := attempt == MaxRetries || IsOnce(req.Context()) || req.Context().Err() != nil || reads.exhausted()
		if err != nil {
			// A certificate the system does not trust stays untrusted.
			resend := readMethod(req.Method) || slices.Contains(t.Policy.DropMethods, req.Method)
			if last || !resend || !replayable || !RetryableTransport(err) {
				return nil, err
			}
			if !readMethod(req.Method) {
				if w, _ := req.Context().Value(writeRetryKey{}).(*WriteRetry); w != nil {
					w.retried.Store(true)
				}
			}
		} else {
			retry := replayable && (resp.StatusCode == http.StatusTooManyRequests ||
				readMethod(req.Method) && (resp.StatusCode == http.StatusBadGateway ||
					resp.StatusCode == http.StatusServiceUnavailable ||
					resp.StatusCode == http.StatusGatewayTimeout ||
					slices.Contains(t.Policy.ReadStatuses, resp.StatusCode)))
			if !retry || last || !retryStatus {
				return answer(req, resp), nil
			}
			if d, ok := retryAfter(resp.Header.Get("Retry-After")); ok && !t.Policy.BackoffOnly {
				wait = d
			}
			// Drain a little so the connection can be reused.
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
		}
		timer := time.NewTimer(wait)
		select {
		case <-req.Context().Done():
			timer.Stop()
			return nil, req.Context().Err()
		case <-timer.C:
		}
		backoff *= 2
	}
}

// retryAfter parses Retry-After in seconds; dates are ignored.
func retryAfter(v string) (time.Duration, bool) {
	if v == "" {
		return 0, false
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return 0, false
	}
	d := time.Duration(n) * time.Second
	if d > maxRetryAfter {
		d = maxRetryAfter
	}
	return d, true
}

// readComplete permits at most limit bytes when a client caps response size.
// One extra byte distinguishes a complete response at the cap from a prefix.
func readComplete(resp *http.Response, limit int64) ([]byte, error) {
	if resp.StatusCode == http.StatusPartialContent || (resp.StatusCode >= 200 && resp.StatusCode < 300 && resp.Header.Get("Content-Range") != "") {
		return nil, io.ErrUnexpectedEOF
	}
	n := int64(math.MaxInt64)
	if limit > 0 && limit < n {
		n = limit + 1
	}
	data, _, err := peek(resp.Body, n)
	if err != nil {
		return nil, err
	}
	if limit > 0 && int64(len(data)) > limit {
		return nil, io.ErrShortBuffer
	}
	if resp.ContentLength > 0 && int64(len(data)) != resp.ContentLength {
		return nil, io.ErrUnexpectedEOF
	}
	return data, nil
}

// ReadAPIResponse supplies the complete body and HTTP status to a service
// client. A nonzero limit bounds the read. When the body of a refusal is
// incomplete, the status alone still carries the refusal, but a partial
// GET or DELETE 404 cannot establish that the addressed resource is gone.
// No body bytes are returned for an incomplete response, and the caller
// remains responsible for closing it.
func ReadAPIResponse(req *http.Request, resp *http.Response, limit int64) ([]byte, int, error) {
	data, err := readComplete(resp, limit)
	status := resp.StatusCode
	if poll, ok := req.Context().Value(pollKey{}).(*PollResponse); ok && req.Method == http.MethodGet {
		if status == http.StatusTooManyRequests {
			if seconds, e := strconv.ParseUint(strings.TrimSpace(resp.Header.Get("Retry-After")), 10, 63); e == nil {
				poll.RetryAfter = time.Duration(min(seconds, uint64(math.MaxInt64/int64(time.Second)))) * time.Second
			} else if until, err := http.ParseTime(resp.Header.Get("Retry-After")); err == nil {
				poll.RetryAt = until
			}
		} else if err == nil && status >= 200 && status < 300 {
			var fields struct{ Done json.RawMessage }
			poll.DoneAbsent = json.Unmarshal(data, &fields) == nil && fields.Done == nil
		}
	}
	if err == nil {
		return data, status, nil
	}
	if ctxErr := req.Context().Err(); ctxErr != nil {
		return nil, status, ctxErr
	}
	// http.Client.Timeout sets a deadline on its own copy of req. Its body
	// can time out while the caller's context is still live.
	var timeout net.Error
	if errors.Is(err, context.Canceled) || errors.As(err, &timeout) && timeout.Timeout() {
		return nil, status, err
	}
	if status >= 400 && (status != http.StatusNotFound || (req.Method != http.MethodGet && req.Method != http.MethodDelete)) {
		return nil, status, nil
	}
	return nil, status, clerrors.Wrap(clerrors.CodeAPIError,
		i18n.T("Could not read the complete API response.", "Не удалось полностью прочитать ответ API."), "", err)
}

// PollResponse preserves only the information lost by typed operation
// clients. A single synchronous GET owns the value for its lifetime.
type PollResponse struct {
	DoneAbsent bool
	RetryAfter time.Duration
	RetryAt    time.Time
}
type pollKey struct{}

// ObservePoll captures the response metadata of one synchronous operation GET.
func ObservePoll(ctx context.Context) (context.Context, *PollResponse) {
	p := new(PollResponse)
	return context.WithValue(ctx, pollKey{}, p), p
}

// RetryableTransport excludes caller cancellation, certificate errors and
// invalid service addresses. Callers still decide whether replay is safe.
func RetryableTransport(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || clerrors.TLSUntrusted(err) {
		return false
	}
	var addr *url.Error
	if errors.As(err, &addr) && addr.Op == "parse" {
		return false
	}
	var dns *net.DNSError
	return !errors.As(err, &dns) || !dns.IsNotFound
}
