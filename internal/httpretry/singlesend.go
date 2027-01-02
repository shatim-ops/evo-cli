// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package httpretry

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
)

type singleSendKey struct{}

// SingleSend marks a write expecting a JSON object or operation. Use Do
// with this context and verify the complete response against the endpoint
// contract. Reads and token exchanges keep their usual transport.
func SingleSend(ctx context.Context) context.Context {
	return context.WithValue(ctx, singleSendKey{}, true)
}

// IsSingleSend reports whether req is a write marked by SingleSend.
func IsSingleSend(req *http.Request) bool {
	ctx := req.Context()
	return !readMethod(req.Method) && ctx.Value(singleSendKey{}) != nil && ctx.Value(notAChangeKey{}) == nil
}

// Do also disables redirects at the client boundary, without changing a
// shared client. Transport itself must stop redirects even for client.Do.
func Do(client *http.Client, req *http.Request) (*http.Response, error) {
	if IsSingleSend(req) {
		c := *client
		c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		if _, ok := c.Transport.(*Transport); !ok {
			c.Transport = &Transport{Base: c.Transport}
		}
		client = &c
	}
	resp, err := client.Do(req)
	// Client.Do adds the full URL to transport errors. Keep the original
	// typed error and its request ID without exposing the URL to callers.
	var u *url.Error
	var unknown *clierrors.UnknownResponseError
	if errors.As(err, &u) && errors.As(u.Err, &unknown) {
		return nil, u.Err
	}
	return resp, err
}

func singleRequest(req *http.Request) *http.Request {
	if !IsSingleSend(req) {
		return req
	}
	r := req.Clone(NoStatusRetries(Once(req.Context())))
	r.GetBody = nil
	r.Close = true
	return r
}

// send is shared by Transport and UserAgent. Compute stacks the two, so
// configure the concrete transport where it is reached. A fresh HTTP/1.1
// connection prevents both stale-connection retries and HTTP/2 stream
// retries (even a bodyless request can be replayed after a peer reset).
func send(base http.RoundTripper, req *http.Request) (*http.Response, error) {
	if !IsSingleSend(req) {
		return base.RoundTrip(req)
	}
	if _, wrapped := base.(uaTransport); wrapped {
		// The inner send checks the original reply before HTMLAsBadGateway.
		return base.RoundTrip(req)
	}
	if tr, ok := base.(*http.Transport); ok {
		one := tr.Clone()
		one.DisableKeepAlives = true
		one.ForceAttemptHTTP2 = false
		one.Protocols = new(http.Protocols)
		one.Protocols.SetHTTP1(true)
		one.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
		if one.TLSClientConfig == nil {
			one.TLSClientConfig = &tls.Config{MinVersion: MinTLS}
		}
		one.TLSClientConfig.NextProtos = []string{"http/1.1"}
		base = one
	}
	resp, err := base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	reportRejectedToken(req, resp)
	// Never give Client.do a Location it could follow using the original
	// request's GetBody. Leave endpoint-specific JSON checks to the caller.
	if !jsonReply(resp) {
		if resp.Body != nil {
			resp.Body.Close()
		}
		return nil, clierrors.UnknownResponseWithID(resp.StatusCode, req.Header.Get(RequestIDHeader))
	}
	if resp.Request == nil {
		resp.Request = req
	}
	return resp, nil
}

// An inequality in plain text (for example, "retry in < 1 second") is
// not an HTML tag, comment, doctype, or XML declaration.
var markupStart = regexp.MustCompile(`<[!?/a-zA-Z]`)

func jsonReply(resp *http.Response) bool {
	failure := resp.StatusCode >= 400
	if !failure && resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
		return false
	}
	contentType := resp.Header.Get("Content-Type")
	mt, _, err := mime.ParseMediaType(contentType)
	if err == nil && (mt == "application/json" || strings.HasPrefix(mt, "application/") && strings.HasSuffix(mt, "+json")) {
		return true
	}
	// Check the type even for Content-Length: 0. An empty HTML page
	// cannot prove that the service refused the request.
	if failure {
		if contentType != "" && (err != nil || mt != "text/plain") {
			return false
		}
		if resp.Body == nil || resp.Body == http.NoBody {
			return true
		}
		head, body, readErr := peek(resp.Body, maxServiceBody+1)
		resp.Body = body
		if readErr != nil || len(head) > maxServiceBody {
			return false
		}
		head = bytes.TrimSpace(head)
		if len(head) == 0 {
			return true
		}
		// Authentication and rate limits may be plain text. Reject markup
		// anywhere in the bounded body, including pages with a text prefix.
		if mt == "text/plain" && (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusTooManyRequests) {
			return !markupStart.Match(head)
		}
		// Compute quota refusals can carry a JSON array under text/plain.
		return (head[0] == '{' || head[0] == '[') && json.Valid(head)
	}
	if contentType != "" || resp.Body == nil {
		return false
	}
	// With no media type, reject pages here. Leave the full object and
	// any read error for the endpoint's JSON decoder.
	head, body, _ := peek(resp.Body, 512)
	resp.Body = body
	return bytes.HasPrefix(bytes.TrimSpace(head), []byte("{"))
}
