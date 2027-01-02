// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package httpretry_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/nlb"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/vpc"
)

// The first completed stream gets RST_STREAM(PROTOCOL_ERROR), the next
// gets 200. net/http's handler API cannot choose the stream error code.
type resetPeer struct {
	requests atomic.Int32
}

func (p *resetPeer) serve(_ *http.Server, c *tls.Conn, _ http.Handler) {
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	const preface = "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"
	var start [len(preface)]byte
	if _, err := io.ReadFull(c, start[:]); err != nil || string(start[:]) != preface {
		return
	}
	// Empty SETTINGS, then acknowledge the client's SETTINGS.
	if _, err := c.Write([]byte{0, 0, 0, 4, 0, 0, 0, 0, 0, 0, 0, 0, 4, 1, 0, 0, 0, 0}); err != nil {
		return
	}
	for {
		var h [9]byte
		if _, err := io.ReadFull(c, h[:]); err != nil {
			return
		}
		size := binary.BigEndian.Uint32(h[:4]) >> 8
		if _, err := io.CopyN(io.Discard, c, int64(size)); err != nil {
			return
		}
		// END_STREAM on HEADERS (no body) or the last DATA frame.
		if (h[3] != 1 && h[3] != 0) || h[4]&1 == 0 {
			continue
		}
		// HEADERS with END_HEADERS | END_STREAM and HPACK indexed :status 200.
		reply := []byte{0, 0, 1, 1, 5, 0, 0, 0, 0, 0x88}
		if p.requests.Add(1) == 1 {
			reply = []byte{0, 0, 4, 3, 0, 0, 0, 0, 0, 0, 0, 0, 1}
		}
		copy(reply[5:9], h[5:9])
		if _, err := c.Write(reply); err != nil {
			return
		}
	}
}

func TestDefaultBaseIsHTTPTransport(t *testing.T) {
	if _, ok := httpretry.DefaultBase.(*http.Transport); !ok {
		t.Fatalf("SingleSend needs a concrete transport, got %T", httpretry.DefaultBase)
	}
}

func dualServer(t *testing.T, handler http.HandlerFunc) (*httptest.Server, *resetPeer, *atomic.Int32) {
	t.Helper()
	var h1 atomic.Int32
	peer := new(resetPeer)
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h1.Add(1)
		if r.Proto != "HTTP/1.1" || r.TLS.NegotiatedProtocol != "http/1.1" || !r.Close {
			t.Errorf("protocol=%s ALPN=%q close=%v", r.Proto, r.TLS.NegotiatedProtocol, r.Close)
		}
		_, _ = io.Copy(io.Discard, r.Body)
		handler(w, r)
	}))
	s.EnableHTTP2 = true
	s.TLS = &tls.Config{MinVersion: httpretry.MinTLS, NextProtos: []string{"h2", "http/1.1"}}
	s.Config.TLSNextProto = map[string]func(*http.Server, *tls.Conn, http.Handler){"h2": peer.serve}
	s.StartTLS()
	t.Cleanup(s.Close)
	s.Client().Timeout = 10 * time.Second
	s.Client().Transport.(*http.Transport).HTTP2 = httpretry.NewBaseTransport().HTTP2
	old := httpretry.DefaultBase
	httpretry.DefaultBase = s.Client().Transport
	t.Cleanup(func() { httpretry.DefaultBase = old })
	return s, peer, &h1
}

func writeRequest(t *testing.T, url string, body bool) *http.Request {
	t.Helper()
	var reader io.Reader
	method := http.MethodDelete
	if body {
		method = http.MethodPut
		reader = bytes.NewReader([]byte(`{"size":30}`))
	}
	req, err := http.NewRequestWithContext(t.Context(), method, url, reader)
	if err != nil {
		t.Fatal(err)
	}
	return req
}

func TestSingleSendPeerReset(t *testing.T) {
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		t.Run(method, func(t *testing.T) {
			body := method == http.MethodPut
			s, peer, h1 := dualServer(t, func(w http.ResponseWriter, _ *http.Request) {
				conn, _, err := http.NewResponseController(w).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				conn.Close()
			})
			resp, err := s.Client().Do(writeRequest(t, s.URL, body))
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.ProtoMajor != 2 || peer.requests.Load() != 2 || h1.Load() != 0 {
				t.Fatalf("control: %s h2=%d h1=%d", resp.Proto, peer.requests.Load(), h1.Load())
			}
			t.Logf("control: %s RST_STREAM(PROTOCOL_ERROR), requests=%d", resp.Proto, peer.requests.Load())
			for _, base := range []http.RoundTripper{s.Client().Transport, httpretry.UserAgent(nil)} {
				before := h1.Load()
				client := httpretry.NewClient(10 * time.Second)
				client.Transport = &httpretry.Transport{Base: base, Policy: httpretry.Policy{DropMethods: []string{method}}}
				ctx := httpretry.SingleSend(httpretry.CountWrites(t.Context(), nil))
				r := writeRequest(t, s.URL, body).WithContext(ctx)
				resp, err := client.Do(r)
				if resp != nil {
					resp.Body.Close()
				}
				n, _ := httpretry.Writes(ctx)
				if err == nil || !intent.OutcomeUnknown(clierrors.Reason(err), 0) || h1.Load() != before+1 || peer.requests.Load() != 2 || n != 1 {
					t.Fatalf("%T: err=%v HTTP/1.1=%d h2=%d writes=%d", base, err, h1.Load()-before, peer.requests.Load(), n)
				}
				t.Logf("SingleSend via %T: HTTP/1.1 requests=%d, outcome unknown", base, h1.Load()-before)
			}
			// The original transport must still negotiate HTTP/2 on reads.
			resp, err = httpretry.NewClient(10 * time.Second).Get(s.URL)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.ProtoMajor != 2 || peer.requests.Load() != 3 {
				t.Fatalf("GET: %s", resp.Proto)
			}
		})
	}
}

func TestSingleSendAnswers(t *testing.T) {
	var renewals atomic.Int32
	prev := httpretry.OnTokenRenewed(func(context.Context, string) (string, bool) { renewals.Add(1); return "replacement", true })
	t.Cleanup(func() { httpretry.OnTokenRenewed(prev) })
	var rejected atomic.Int32
	oldReject := httpretry.OnTokenRejected(func(token string) {
		if token != "fixture-single-send" {
			t.Error("wrong token rejected")
		}
		rejected.Add(1)
	})
	t.Cleanup(func() { httpretry.OnTokenRejected(oldReject) })
	const api = clierrors.CodeAPIError
	const jsonType = "application/json"
	const disk = `{"size":30}`
	for _, tc := range []struct {
		name               string
		status             int
		mime, body, reason string
	}{
		{"redirect307", 307, jsonType, "", api},
		{"redirect308", 308, jsonType, "", api},
		{"unauthorized", 401, jsonType, "{}", clierrors.CodeAuthExpired},
		{"limited", 429, jsonType, "{}", clierrors.CodeAPIRateLimited},
		{"empty-proxy", 403, "text/html", "", api},
		{"empty-xhtml", 403, "application/xhtml+xml", "", api},
		{"empty-401", 401, "text/html", "", api},
		{"plain-401", 401, "text/plain; charset=utf-8", "Unauthorized", clierrors.CodeAuthExpired},
		{"plain-429", 429, "text/plain", "Too Many Requests, retry in < 1 second", clierrors.CodeAPIRateLimited},
		{"plain-page-401", 401, "text/plain", "proxy: <html>denied</html>", api},
		{"plain-page-429", 429, "text/plain", "<!DOCTYPE html>", api},
		{"unavailable", 503, jsonType, "{}", api},
		{"short", 200, jsonType, disk, api},
		{"html", 200, "text/html", "<html>", api},
		{"xhtml", 200, "application/xhtml+xml", "<html>", api},
		{"plain", 200, "text/plain", "<html>", api},
		{"no-type", 200, "", "<html>", api},
		{"wrong-type", 200, "text/plain", disk, api},
		{"no-content", 204, jsonType, "", api},
		{"partial", 206, jsonType, disk, api},
		{"unexpected", 299, jsonType, disk, api},
		{"empty", 200, jsonType, "", api},
		{"accepted", 202, jsonType, disk, api},
		{"ok", 200, jsonType + "; charset=utf-8", disk, ""},
		{"nlb-ok", 202, jsonType, `{"id":"op-1"}`, ""},
		{"vpc-ok", 200, jsonType, `{"id":"op-1"}`, ""},
		{"nlb-no-id", 200, jsonType, "{}", api},
		{"vpc-no-id", 202, jsonType, "{}", api},
		{"vpc-blank-id", 200, jsonType, `{"id":"   ","done":false}`, api},
		{"nlb-blank-id", 202, jsonType, `{"id":"   ","done":false}`, api},
		{"vpc-redirect", 307, jsonType, "", api},
		{"nlb-redirect", 308, jsonType, "", api},
		{"disk-mismatch", 200, jsonType, `{"id":"other","size":30}`, api},
		{"disk-by-id", 200, jsonType, `{"id":"disk","error":null}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rejected.Store(0)
			var sent atomic.Value
			s, peer, h1 := dualServer(t, func(w http.ResponseWriter, r *http.Request) {
				sent.Store(r.Header.Get(httpretry.RequestIDHeader))
				w.Header().Set(httpretry.RequestIDHeader, "untrusted-response-id")
				if tc.body == "" {
					w.Header().Set("Content-Length", "0")
				}
				if r.URL.Path == "/moved" {
					t.Error("redirect followed")
					return
				}
				w.Header().Set("Content-Type", tc.mime)
				if tc.status == 307 || tc.status == 308 {
					w.Header().Set("Location", "/moved")
				}
				if tc.name == "short" {
					w.Header().Set("Content-Length", "100")
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			})
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			var err error
			switch {
			case strings.HasPrefix(tc.name, "nlb-"):
				_, err = nlb.New("", "", s.URL).CreateNLB(httpretry.SingleSend(ctx), map[string]any{})
			case strings.HasPrefix(tc.name, "vpc-"):
				_, err = vpc.New("", "", s.URL).DeleteVPC(httpretry.SingleSend(ctx), "vpc")
			default:
				a := provision.NewCloudRuAdapter(nil, s.URL)
				a.SetTokenSource(func(context.Context) (string, error) { return "fixture-single-send", nil })
				_, err = a.ResizeDisk(ctx, "disk", 30, "project")
			}
			reason := clierrors.Reason(err)
			if reason != tc.reason || h1.Load() != 1 || peer.requests.Load() != 0 || renewals.Load() != 0 {
				t.Fatalf("err=%v reason=%q HTTP/1.1=%d h2=%d renewals=%d", err, reason, h1.Load(), peer.requests.Load(), renewals.Load())
			}
			var wantRejected int32
			if tc.status == 401 {
				wantRejected = 1
			}
			if rejected.Load() != wantRejected {
				t.Fatalf("token rejected %d times, want %d", rejected.Load(), wantRejected)
			}
			status := tc.status
			var unknown *clierrors.UnknownResponseError
			if errors.As(err, &unknown) {
				var urlErr *url.Error
				if errors.As(err, &urlErr) || strings.Contains(err.Error(), s.URL) || unknown.Status != tc.status || unknown.RequestID == "" || unknown.RequestID != sent.Load() {
					t.Fatalf("lost request identity or exposed URL for %s", tc.name)
				}
				// A proxy's status is not a service refusal.
				status = 0
			} else if reason == api && tc.name != "short" && tc.status < 500 {
				t.Fatalf("want typed unknown response: %v", err)
			}
			if reason == api && !intent.OutcomeUnknown(reason, status) {
				t.Fatalf("lost unknown outcome: %v", err)
			}
			if tc.name == "short" && !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("want short read: %v", err)
			}
			t.Logf("HTTP/1.1 requests=%d status=%d reason=%q unknown=%t", h1.Load(), tc.status, reason, intent.OutcomeUnknown(reason, status))
		})
	}
}

type redirectBody struct {
	io.Reader
	closed bool
}

func (b *redirectBody) Close() error {
	b.closed = true
	return nil
}

func TestSingleSendWithoutRedirectPolicy(t *testing.T) {
	for _, status := range []int{300, 301, 302, 303, 304, 307, 308, 399} {
		for _, body := range []bool{false, true} {
			reply := &redirectBody{Reader: bytes.NewReader(nil)}
			calls := 0
			base := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.Body != nil {
					r.Body.Close()
				}
				if calls != 1 || !r.Close || r.GetBody != nil || !httpretry.IsOnce(r.Context()) {
					t.Fatalf("%d: calls=%d close=%t getBody=%t", status, calls, r.Close, r.GetBody != nil)
				}
				return &http.Response{StatusCode: status, Body: reply, Header: http.Header{"Location": {"/moved"}}}, nil
			})
			client := &http.Client{Transport: &httpretry.Transport{Base: base}, Timeout: time.Second}
			r := writeRequest(t, "https://example.invalid/", body).WithContext(httpretry.SingleSend(t.Context()))
			resp, err := client.Do(r)
			var unknown *clierrors.UnknownResponseError
			if resp != nil || !errors.As(err, &unknown) || unknown.Status != status || clierrors.Reason(err) != clierrors.CodeAPIError || !reply.closed || calls != 1 || r.Close || (r.GetBody != nil) != body {
				t.Fatalf("%d: err=%v closed=%t calls=%d", status, err, reply.closed, calls)
			}
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
