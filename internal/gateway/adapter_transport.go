// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/netguard"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
)

type adapter struct {
	adapterPlan
	client *http.Client
}

func loadAdapters() (map[string]*adapter, error) {
	plans, err := adapterPlans()
	if err != nil {
		return nil, err
	}
	out := make(map[string]*adapter, len(plans))
	for group, plan := range plans {
		out[group] = &adapter{adapterPlan: plan, client: adapterHTTP()}
	}
	return out, nil
}

func adapterHTTP() *http.Client {
	// Keep the platform transport and TLS floor. The adapter owns
	// destination checks, TLS negotiation and HTTP/1.1 policy.
	tr := httpretry.NewBaseTransport()
	tr.Proxy = nil
	tr.DialContext = adapterDial
	tr.DialTLSContext = nil
	tr.TLSHandshakeTimeout = 5 * time.Second
	tr.MaxResponseHeaderBytes = 32 << 10
	tr.DisableKeepAlives = true
	tr.DisableCompression = true
	tr.ForceAttemptHTTP2 = false
	tr.Protocols = new(http.Protocols)
	tr.Protocols.SetHTTP1(true)
	tr.TLSClientConfig = &tls.Config{MinVersion: tr.TLSClientConfig.MinVersion, NextProtos: []string{"http/1.1"}}
	client := &http.Client{
		Transport: tr, Timeout: 9 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return client
}

func allPublic(addrs []netip.Addr) bool {
	for _, addr := range addrs {
		if !netguard.Public(addr) {
			return false
		}
	}
	return len(addrs) > 0
}

// Reject the entire answer if any address is non-public. Dial numeric
// addresses only, retaining TLS verification of the original hostname.
func adapterDial(ctx context.Context, network, address string) (net.Conn, error) {
	ctx, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	host, port, err := net.SplitHostPort(address)
	if err != nil || port != "443" {
		return nil, errNetwork
	}
	addrs, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil || !allPublic(addrs) {
		return nil, errNetwork
	}
	dialer := net.Dialer{ControlContext: publicDestination}
	for _, addr := range addrs {
		conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(addr.Unmap().String(), port))
		if err == nil {
			return conn, nil
		}
		if ctx.Err() != nil {
			break
		}
	}
	return nil, errNetwork
}

func (c *adapterCall) value(src adapterSource) (any, bool) {
	if src.Const != "" {
		return src.Const, true
	}
	v, ok := c.args[src.Arg]
	return v, ok
}

func (c *adapterCall) newRequest(ctx context.Context) (*http.Request, error) {
	r := c.route.Request
	parts := strings.Split(r.Path, "/")
	for i, part := range parts {
		if strings.HasPrefix(part, "{") {
			id, _ := c.args[part[1:len(part)-1]].(string)
			if !projectscope.IsNonZeroUUID(id) {
				return nil, errIdentity
			}
			parts[i] = url.PathEscape(id)
		}
	}
	query := url.Values{}
	for name, src := range r.Query {
		if v, ok := c.value(src); ok {
			value, ok := v.(string)
			if !ok {
				return nil, errObject
			}
			query.Set(name, value)
		}
	}
	if r.Page != nil {
		c.page.query(query)
	}
	var body []byte
	if r.Body != nil {
		data := map[string]any{}
		for path, src := range r.Body {
			if v, ok := c.value(src); ok {
				data[path[1:]] = v
			}
		}
		var err error
		body, err = json.Marshal(data)
		if err != nil {
			return nil, errObject
		}
	}
	req, err := http.NewRequestWithContext(ctx, r.Method, c.mod.Endpoint+strings.Join(parts, "/"), bytes.NewReader(body))
	if err != nil {
		return nil, errOperation
	}
	req.URL.RawQuery = query.Encode()
	req.GetBody = nil
	req.Close = true
	req.Header.Set(httpretry.RequestIDHeader, httpretry.NewRequestID())
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req, nil
}

// The only REST send point. A guard never receives a receipt opener.
// The write counter is consumable once, including across nested calls.
func (a *adapter) roundTrip(ctx context.Context, req *http.Request, op Operation, begin func() error) (*http.Response, bool, error) {
	route := a.routes[op.UpstreamName]
	actual, known := a.ops[op.UpstreamName]
	if !known || actual.Name != op.Name || actual.Profile != op.Profile || req.Method != route.Request.Method ||
		req.URL == nil || req.Host != req.URL.Host || !strings.HasPrefix(req.URL.String(), a.mod.Endpoint+"/") {
		return nil, false, errOperation
	}
	// The offline API worlds replace DefaultBase with an in-memory responder.
	// The standard *http.Transport must never replace the guarded direct dialer.
	client := a.client
	if base := httpretry.DefaultBase; base != nil {
		if _, standard := base.(*http.Transport); !standard {
			copy := *client
			copy.Transport = base
			client = &copy
		}
	}
	write := op.Profile == mutationProfile
	if write {
		if begin == nil || req.Method == http.MethodGet {
			return nil, false, errOperation
		}
		if err := begin(); err != nil {
			return nil, false, err
		}
		if err := httpretry.NoteWriteStrict(ctx); err != nil {
			return nil, false, err
		}
	} else if begin != nil || req.Method != http.MethodGet || op.Profile != getProfile && op.Profile != listProfile {
		return nil, false, errOperation
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, write, errNetwork
	}
	return resp, write, nil
}

func (c *adapterCall) execute(ctx context.Context, begin func() error) (map[string]any, bool, error) {
	budget := readBudget
	if c.route.Request.Timeout > 0 {
		budget = time.Duration(c.route.Request.Timeout) * time.Millisecond
	}
	// The receipt guard checks the caller's remaining mutation budget. The
	// provider's shorter request timeout covers just this HTTPS operation.
	reqCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	req, err := c.newRequest(reqCtx)
	if err != nil {
		return nil, false, err
	}
	resp, sent, err := c.roundTrip(ctx, req, c.op, begin)
	if err != nil {
		return nil, sent, err
	}
	// A bare routing 404 is not a provider answer and gives no evidence
	// about the target (D63), even when checking a delete.
	if resp.StatusCode == http.StatusNotFound {
		resp = httpretry.RouteNotFoundAsBadGateway(req, resp)
		if resp.StatusCode != http.StatusNotFound {
			resp.Body.Close()
			return nil, sent, clerrors.New(clerrors.CodeAPIError, i18n.T("Service route not found", "Маршрут сервиса не найден"), clerrors.RouteNotFoundHint())
		}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxReplyBytes+1))
	if err != nil || len(raw) > maxReplyBytes {
		return nil, sent, errProvider
	}
	if err := c.status(resp.StatusCode); err != nil {
		return nil, sent, err
	}
	var doc map[string]any
	if c.route.Response.Empty {
		if c.guard == nil || len(bytes.TrimSpace(raw)) != 0 {
			return nil, sent, errProvider
		}
	} else {
		media, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
		if err != nil || media != "application/json" || len(resp.Header.Values("Content-Type")) != 1 || len(resp.Header.Values("Content-Encoding")) > 0 {
			return nil, sent, errProvider
		}
		doc, err = adapterDocument(raw, c.token)
		if err != nil {
			return nil, sent, err
		}
	}
	out, err := c.projectOutput(ctx, doc)
	return out, sent, err
}

func (c *adapterCall) status(code int) error {
	if slices.Contains(c.route.Response.Success, code) {
		return nil
	}
	switch code {
	case http.StatusUnauthorized:
		if c.op.Mutation != nil {
			return errForbidden
		}
		return errUnauthorized
	case http.StatusForbidden:
		if c.route.Rejected["403"] == "forbidden" {
			return errForbidden
		}
		return errAbsent
	case http.StatusNotFound:
		return errAbsent
	case http.StatusTooManyRequests:
		return errRate
	}
	if c.route.Rejected[strconv.Itoa(code)] != "" {
		return errRefused
	}
	return errProvider
}

// REST objects may have null fields and their own string ID. Scan the
// entire document as an untrusted JSON value, with no RPC correlation ID.
func adapterDocument(raw []byte, token string) (map[string]any, error) {
	guard := responseGuard{token: token}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if !utf8.Valid(raw) || bytes.Contains(raw, []byte(token)) || !guard.checkResponseValue(d, 0, "") {
		return nil, errJSON
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, errJSON
	}
	d = json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var doc map[string]any
	if d.Decode(&doc) != nil || doc == nil {
		return nil, errJSON
	}
	return doc, nil
}
