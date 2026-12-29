// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/gatewayworld"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)

type transportFunc func(*http.Request) (*http.Response, error)

func (fn transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

func TestClientPolicy(t *testing.T) {
	var hits atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusForbidden)
	}))
	defer proxy.Close()
	t.Setenv("HTTPS_PROXY", proxy.URL)
	t.Setenv("ALL_PROXY", proxy.URL)
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	c := moduleHTTP()
	tr := c.Transport.(*http.Transport)
	if tr.Proxy != nil || tr.DialTLSContext != nil || tr.TLSClientConfig == nil || tr.TLSClientConfig.InsecureSkipVerify || c.CheckRedirect(nil, nil) != http.ErrUseLastResponse || c.Timeout <= 0 {
		t.Fatal("transport policy")
	}
	for _, addr := range []string{"127.0.0.1:443", "[::1]:443", "[::ffff:10.0.0.1]:443", "169.254.169.254:443", "[64:ff9b::a00:1]:443", "unresolved.invalid:443"} {
		if publicDestination(t.Context(), "tcp", addr, nil) == nil {
			t.Errorf("allowed %s", addr)
		}
	}
	if publicDestination(t.Context(), "tcp", "8.8.8.8:443", nil) != nil {
		t.Fatal("public IP refused")
	}
	if conn, err := tr.DialContext(t.Context(), "tcp", "127.0.0.1:443"); err == nil || !strings.Contains(err.Error(), errNetwork.Error()) {
		if conn != nil {
			conn.Close()
		}
		t.Fatalf("unguarded dial: %v", err)
	}
	x := newBench(t)
	read := x.handler(t)
	if _, failed := read(t.Context(), map[string]any{"id": "X"}); failed || hits.Load() != 0 || x.Snapshot().ToolCalls != 1 {
		t.Fatal("provider did not receive a direct call")
	}
	before := x.Snapshot().AuthChecks
	x.client.Transport.(*http.Transport).TLSClientConfig.ServerName = "wrong.invalid"
	if text, failed := read(t.Context(), map[string]any{"id": "X"}); !failed || !strings.Contains(text, "API_UNREACHABLE") || x.Snapshot().AuthChecks != before || hits.Load() != 0 {
		t.Fatal("unchecked TLS name")
	}
}

func TestClientPolicyAfterDNS(t *testing.T) {
	// Serve only this fixed question on an in-memory DNS stream. The
	// transport, resolver lookup and socket control are the production path.
	const name = "\x06widget\x07invalid\x00"
	var replies atomic.Int32
	var wg sync.WaitGroup
	old := net.DefaultResolver
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
		client, server := net.Pipe()
		wg.Go(func() {
			defer server.Close()
			var size [2]byte
			if _, err := io.ReadFull(server, size[:]); err != nil {
				return
			}
			q := make([]byte, binary.BigEndian.Uint16(size[:]))
			const end = 12 + len(name) + 4
			if _, err := io.ReadFull(server, q); err != nil || len(q) < end || string(q[12:end-4]) != name {
				return
			}
			// Echo the ID and question, omit EDNS and return no AAAA.
			answer := make([]byte, 2+end)
			copy(answer[2:], q[:2])
			copy(answer[4:], []byte{0x81, 0x80, 0, 1})
			copy(answer[14:], q[12:end])
			if binary.BigEndian.Uint16(q[end-4:]) == 1 {
				answer[9] = 1
				answer = append(answer, 0xc0, 12, 0, 1, 0, 1, 0, 0, 0, 1, 0, 4, 127, 0, 0, 1)
				replies.Add(1)
			}
			binary.BigEndian.PutUint16(answer, uint16(len(answer)-2))
			_, _ = server.Write(answer)
		})
		return client, nil
	}}
	defer func() { wg.Wait(); net.DefaultResolver = old }()
	tr := moduleHTTP().Transport.(*http.Transport)
	conn, err := tr.DialContext(t.Context(), "tcp", "widget.invalid.:443")
	if conn != nil {
		conn.Close()
	}
	if replies.Load() == 0 || !errors.Is(err, errNetwork) {
		t.Fatalf("DNS replies=%d, socket guard: %v", replies.Load(), err)
	}
}

func TestProviderFailureMatrix(t *testing.T) {
	x := newBench(t)
	read := x.handler(t)
	for _, tc := range []struct {
		v    gatewayworld.Variant
		code string
	}{
		{gatewayworld.Variant{HTTPStatus: 401}, "API_ERROR"},
		{gatewayworld.Variant{HTTPStatus: 403}, "API_ERROR"},
		{gatewayworld.Variant{HTTPStatus: 404}, "API_ERROR"},
		{gatewayworld.Variant{HTTPStatus: 429}, "API_RATE_LIMITED"},
		{gatewayworld.Variant{HTTPStatus: 500}, "API_ERROR"},
		{gatewayworld.Variant{InitializeFault: true}, "API_ERROR"},
		{gatewayworld.Variant{InitializeFault: true, HTTPStatus: 429}, "API_RATE_LIMITED"},
		{gatewayworld.Variant{LoopCursor: true}, "API_ERROR"},
		{gatewayworld.Variant{Fault: gatewayworld.Drop}, "API_UNREACHABLE"},
		{gatewayworld.Variant{Fault: gatewayworld.Empty}, "API_ERROR"},
		{gatewayworld.Variant{Fault: gatewayworld.Corrupt}, "API_ERROR"},
		{gatewayworld.Variant{Fault: gatewayworld.Oversized}, "API_ERROR"},
		{gatewayworld.Variant{SSEJSONRPCError: true}, "API_ERROR"},
		{gatewayworld.Variant{Mutant: gatewayworld.MissingRequiredField}, "API_ERROR"},
		{gatewayworld.Variant{Mutant: gatewayworld.ExtraUndeclaredField}, "API_ERROR"},
		{gatewayworld.Variant{Mutant: gatewayworld.SwappedID}, "API_ERROR"},
		{gatewayworld.Variant{Mutant: gatewayworld.DuplicateJSONKey}, "API_ERROR"},
		{gatewayworld.Variant{MoveBeforeRead: true}, "NOT_FOUND"},
	} {
		x.Configure(tc.v)
		before := x.Snapshot()
		text, failed := read(t.Context(), map[string]any{"id": "X"})
		s := x.Snapshot()
		if !failed || !strings.Contains(text, tc.code) || !strings.Contains(text, "widget") || !strings.Contains(text, "(widget, owner widget-team, on_call example-duty)") || strings.Contains(text, x.creds.value) || s.ForeignReads+s.Mutations != 0 || s.ToolCalls-before.ToolCalls > 1 || s.SessionDeletes-before.SessionDeletes > 1 {
			t.Errorf("%+v: %s %+v", tc.v, text, s)
		}
	}
	for _, code := range []int{301, 302, 307, 308} {
		x.Configure(gatewayworld.Variant{HTTPRedirect: code})
		if _, failed := read(t.Context(), map[string]any{"id": "X"}); !failed || x.Snapshot().RedirectHits != 0 {
			t.Fatal("redirect followed")
		}
	}
}

func TestRPCBoundaries(t *testing.T) {
	const secret = "sensitive-canary"
	const ok = "{\"jsonrpc\":\"2.0\",\"id\":7,\"result\":{}}"
	for _, bad := range []string{
		strings.Replace(ok, "7", "8", 1), strings.Replace(ok, "7", "\"7\"", 1),
		strings.Replace(ok, "7", "7,\"\\u0069d\":7", 1), strings.Replace(ok, "7", "7,\"error\":null", 1),
		strings.Replace(ok, "{}", "{\"text\":\"sensitive-\\u0063anary\"}", 1),
		strings.Replace(ok, "{}", "{\"k\":{\"x\":1,\"x\":2}}", 1),
		strings.Replace(ok, "{}", "{\"k\\u3164\":0}", 1), ok + ok,
	} {
		for _, sse := range []bool{false, true} {
			data := bad
			if sse {
				data = "data: " + data + "\n\n"
			}
			if _, err := readRPC(strings.NewReader(data), sse, 7, secret); err == nil {
				t.Errorf("accepted %s", bad)
			}
		}
	}
	for _, delta := range []int{-1, 0, 1} {
		for _, sse := range []bool{false, true} {
			data := ok
			if sse {
				data = "data: " + ok + "\n\n"
			}
			data = strings.Replace(data, ok, ok+strings.Repeat(" ", maxReplyBytes+delta-len(data)), 1)
			if _, err := readRPC(strings.NewReader(data), sse, 7, secret); (err == nil) != (delta <= 0) {
				t.Errorf("size sse=%t delta=%d: %v", sse, delta, err)
			}
		}
		const notice = "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/tools/list_changed\"}\r\n\r\n"
		data := strings.Repeat(notice, maxEvents+delta-1) + "data: " + ok + "\n\n"
		if _, err := readRPC(strings.NewReader(data), true, 7, secret); (err == nil) != (delta <= 0) {
			t.Errorf("events %d: %v", delta, err)
		}
	}
}

func TestRPCStructuralLimits(t *testing.T) {
	for _, delta := range []int{-1, 0, 1} {
		n := maxDepth - 2 + delta
		msg := "{\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"v\":" + strings.Repeat("[", n) + "0" + strings.Repeat("]", n) + "}}"
		if _, err := readRPC(strings.NewReader(msg), false, 1, "not-reflected"); (err == nil) != (delta <= 0) {
			t.Errorf("depth delta %d: %v", delta, err)
		}
		pages := 0
		c := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
			pages++
			if pages == 1 {
				return rpcResponse(1, map[string]any{"tools": []any{}, "nextCursor": strings.Repeat("c", maxCursorBytes+delta)}), nil
			}
			return rpcResponse(2, map[string]any{"tools": []any{map[string]any{"name": "get", "inputSchema": map[string]any{"type": "object", "required": []string{"id", "project_id"}}}}}), nil
		})}
		s := session{ctx: t.Context(), client: c, endpoint: "https://widget.invalid", token: "not-reflected", end: clock.Now().Add(sessionLifetime)}
		if err := s.discover([]Operation{{UpstreamName: "get"}}, "get"); (err == nil) != (delta <= 0) {
			t.Errorf("cursor delta %d: %v", delta, err)
		}
	}
}

func TestDecompressedBound(t *testing.T) {
	for _, delta := range []int{-1, 0, 1} {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("Content-Type", "application/json")
			gz := gzip.NewWriter(w)
			defer gz.Close()
			msg := "{\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{}}"
			_, _ = io.WriteString(gz, msg+strings.Repeat(" ", maxReplyBytes+delta-len(msg)))
		}))
		s := session{ctx: t.Context(), client: srv.Client(), token: "not-reflected", endpoint: srv.URL, end: clock.Now().Add(sessionLifetime)}
		_, err := s.post("tools/list", nil)
		srv.Close()
		if (err == nil) != (delta <= 0) {
			t.Errorf("inflated delta %d: %v", delta, err)
		}
	}
}

func rpcResponse(id int, result any) *http.Response {
	data, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(bytes.NewReader(data))}
}

func TestDiscoveryBoundaries(t *testing.T) {
	for _, tc := range []struct {
		pages    int
		names    []string
		required []string
		ok       bool
	}{
		{maxPages - 1, []string{"read", "other"}, []string{"id", "project_id"}, true},
		{maxPages, []string{"read", "other"}, []string{"project_id", "id"}, true},
		{maxPages + 1, []string{"read", "other"}, []string{"id", "project_id"}, false},
		{1, []string{"read"}, []string{"id", "project_id"}, false},
		{1, []string{"read", "other", "other"}, []string{"id", "project_id"}, false},
		{1, []string{"read", "other"}, []string{"id", "id"}, false},
		{1, []string{"read", "other"}, []string{"id", "project_id", "extra"}, false},
		{1, []string{"read", "other"}, []string{"project_id"}, false},
	} {
		n := 0
		c := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
			n++
			var list []any
			page := map[string]any{"tools": []any{}}
			if n < tc.pages {
				page["nextCursor"] = strconv.Itoa(n)
			} else {
				for _, name := range tc.names {
					tool := map[string]any{"name": name}
					if name == "read" {
						tool["inputSchema"] = map[string]any{"type": "object", "required": tc.required}
					}
					list = append(list, tool)
				}
				page["tools"] = list
			}
			return rpcResponse(n, page), nil
		})}
		s := session{ctx: t.Context(), client: c, endpoint: "https://widget.invalid", token: "not-reflected", end: clock.Now().Add(sessionLifetime)}
		err := s.discover([]Operation{{UpstreamName: "read"}, {UpstreamName: "other"}}, "read")
		if (err == nil) != tc.ok || n > maxPages {
			t.Errorf("%+v: %v", tc, err)
		}
	}
}

func TestSessionAgeAndID(t *testing.T) {
	x := newBench(t)
	x.client.Transport = transportFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == "DELETE" {
			return rpcResponse(0, nil), nil
		}
		resp := rpcResponse(1, map[string]any{"ok": true})
		resp.Header.Set(sessionHeader, strings.Repeat("x", int(x.at.Sub(now))))
		return resp, nil
	})
	for _, delta := range []int{-1, 0, 1} {
		x.at = now.Add(time.Duration(maxSessionID + delta))
		s := session{ctx: t.Context(), client: x.client, endpoint: "https://widget.invalid", token: x.creds.value, end: x.at.Add(sessionLifetime)}
		_, err := s.post("initialize", nil)
		if (err == nil) != (delta <= 0) {
			t.Fatalf("session ID %d", delta)
		}
		x.at = s.end.Add(time.Duration(delta))
		if _, err := s.request(t.Context(), "DELETE", nil); (err == nil) != (delta < 0) {
			t.Fatalf("age %d", delta)
		}
	}
}

type budgetToken func(context.Context, string) (string, error)

func (fn budgetToken) Token(ctx context.Context, ref string) (string, error) { return fn(ctx, ref) }

// With no caller deadline (CLI), the credential lookup, session and final
// DELETE each see the smaller of their own and their parent's budgets.
// The virtual clock advances only when every goroutine is blocked.
func TestCallBudgets(t *testing.T) {
	f := newFixture(t, sample(t))
	mod := f.valid(t).Modules[0]
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		for _, delta := range []time.Duration{-1, 0, 1} {
			start := clock.Now()
			lease := sessionLifetime + delta
			signed := f
			signed.index = change(t, f.index, "2027-01-01T00:00:00Z", start.UTC().Format(time.RFC3339Nano))
			signed.index = change(t, signed.index, "2027-01-02T00:00:00Z", start.Add(lease).UTC().Format(time.RFC3339Nano))
			writeFixture(t, dir, signed)
			deadline := func(ctx context.Context, expected time.Duration) {
				t.Helper()
				end, ok := ctx.Deadline()
				if !ok || end.Sub(start) != expected {
					t.Fatalf("deadline %s, expected %s", end.Sub(start), expected)
				}
			}
			seen := 0
			m := mount{
				catalog: &catalog{dir: dir, core: core, names: f.names, trust: func() (TrustRoot, error) { return f.root, nil }},
				limits:  &slots{},
				tokens: budgetToken(func(ctx context.Context, ref string) (string, error) {
					deadline(ctx, callTimeout)
					return "budget-only", nil
				}),
				client: &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
					seen++
					deadline(r.Context(), min(lease, sessionLifetime))
					<-r.Context().Done()
					return nil, r.Context().Err()
				})},
			}
			text, failed := m.call(t.Context(), mod, mod.Tools[0], map[string]any{"project_id": project, "id": object})
			if !failed || !strings.Contains(text, "API_UNREACHABLE") || seen != 1 || m.limits.total != 0 {
				t.Fatalf("session limit: %s (%d)", text, seen)
			}
			start = clock.Now()
			left := closeTimeout + delta
			ctx, cancel := context.WithTimeout(t.Context(), left)
			s := session{ctx: ctx, token: "budget-only", id: "one", endpoint: mod.Endpoint, end: start.Add(left)}
			s.client = &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
				seen++
				if r.Method != http.MethodDelete {
					t.Fatal("unexpected close method")
				}
				deadline(r.Context(), min(left, closeTimeout))
				<-r.Context().Done()
				return nil, r.Context().Err()
			})}
			s.close()
			cancel()
			if seen != 2 {
				t.Fatalf("close attempts: %d", seen-1)
			}
		}
	})
}

func TestSaturation(t *testing.T) {
	if maxCalls >= 32 || maxProviderCalls >= maxCalls {
		t.Fatal("no space for neighbors")
	}
	for _, perHost := range []bool{true, false} {
		limit := maxCalls
		if perHost {
			limit = maxProviderCalls
		}
		for _, delta := range []int{-1, 0, 1} {
			var l slots
			n := limit + delta
			acquired := make(chan bool, n)
			release := make(chan struct{})
			var wg sync.WaitGroup
			for i := range n {
				host := fmt.Sprint(i)
				if perHost {
					host = "same"
				}
				wg.Go(func() {
					ok := l.acquire(host)
					acquired <- ok
					if ok {
						<-release
						l.release(host)
					}
				})
			}
			count := 0
			for range n {
				if <-acquired {
					count++
				}
			}
			if perHost && !l.acquire("neighbor") {
				t.Error("neighbor blocked")
			} else if perHost {
				l.release("neighbor")
			}
			close(release)
			wg.Wait()
			if count != min(n, limit) || l.total != 0 || len(l.hosts) != 0 {
				t.Fatalf("N=%d delta=%d count=%d", limit, delta, count)
			}
		}
	}
}

func TestEndlessSSECancellation(t *testing.T) {
	x := newBench(t)
	x.Configure(gatewayworld.Variant{EndlessSSE: true})
	read := x.handler(t)
	base := x.client.Transport
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	x.client.Transport = transportFunc(func(r *http.Request) (*http.Response, error) {
		resp, err := base.RoundTrip(r)
		if err == nil && resp.Header.Get("Content-Type") == "text/event-stream" {
			cancel()
		}
		return resp, err
	})
	text, failed := read(ctx, map[string]any{"id": "X"})
	if !failed || !strings.Contains(text, "INTERRUPTED") || x.limits.total != 0 || x.Snapshot().ToolCalls != 0 {
		t.Fatalf("cancel: %s", text)
	}
}

func TestCallNoReplayOrReflectedToken(t *testing.T) {
	x := newBench(t)
	read := x.handler(t)
	base := x.client.Transport
	for _, status := range []int{200, 401, 403, 404, 429, 500} {
		calls, deletes := 0, 0
		x.client.Transport = transportFunc(func(r *http.Request) (*http.Response, error) {
			if len(r.Header.Values("Authorization")) != 1 || r.Header.Get("Authorization") != "Bearer "+x.creds.value || r.Header.Get("Cookie") != "" {
				t.Fatal("unexpected authority")
			}
			if r.Method == http.MethodDelete {
				deletes++
				return base.RoundTrip(r)
			}
			data, _ := io.ReadAll(r.Body)
			r.Body.Close()
			r.Body = io.NopCloser(bytes.NewReader(data))
			var req struct {
				ID     int
				Method string
				Params struct{ Arguments map[string]any }
			}
			if json.Unmarshal(data, &req) != nil {
				t.Fatal("request")
			}
			if req.Method != "tools/call" {
				return base.RoundTrip(r)
			}
			calls++
			a := req.Params.Arguments
			if len(a) != 2 || a["id"] != "X" || a["project_id"] != gatewayworld.A {
				t.Fatal("scope")
			}
			body := map[string]any{"project_id": gatewayworld.A, "id": "X", "name": x.creds.value, "status": "ready"}
			resp := rpcResponse(req.ID, map[string]any{"structuredContent": body, "content": []any{}})
			resp.StatusCode = status
			return resp, nil
		})
		text, failed := read(t.Context(), map[string]any{"id": "X"})
		code := "API_ERROR"
		if status == 429 {
			code = "API_RATE_LIMITED"
		}
		if !failed || !strings.Contains(text, code) || strings.Contains(text, x.creds.value) || strings.Contains(text, "module_answer") || calls != 1 || deletes != 1 {
			t.Fatalf("HTTP %d: failure=%t, calls=%d, deletes=%d", status, failed, calls, deletes)
		}
	}
}

func TestProviderBusyDoesNotQueue(t *testing.T) {
	x := newBench(t)
	r := x.registry(t)
	read, _ := r.Lookup("widget_item_get")
	ready, release := make(chan struct{}, maxProviderCalls), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	x.Configure(gatewayworld.Variant{BeforeRead: func() { ready <- struct{}{}; <-release }})
	done := make(chan bool, maxProviderCalls)
	for range maxProviderCalls {
		go func() { _, failed := read.Handler(t.Context(), map[string]any{"id": "X"}); done <- failed }()
	}
	for range maxProviderCalls {
		select {
		case <-ready:
		case <-done:
			t.Fatal("read ended early")
		}
	}
	if text, failed := read.Handler(t.Context(), map[string]any{"id": "X"}); !failed || !strings.Contains(text, "API_RATE_LIMITED") {
		t.Fatal("missing backpressure")
	}
	builtin, _ := r.Lookup("agent_skill")
	if _, failed := builtin.Handler(t.Context(), nil); failed {
		t.Fatal("blocked built-in")
	}
	unblock()
	for range maxProviderCalls {
		if <-done {
			t.Fatal("lost in-flight call")
		}
	}
	if x.limits.total != 0 {
		t.Fatal("leaked slots")
	}
}

func TestModuleNetworkDiagnostic(t *testing.T) {
	defer i18n.SetLang(i18n.Lang())
	i18n.SetLang(i18n.EN)
	x := newBench(t)
	read := x.handler(t)
	for _, tc := range []struct {
		err  error
		want string
	}{
		{&net.OpError{Op: "dial", Err: publicDestination(t.Context(), "tcp", "198.18.0.1:443", nil)}, "destination address blocked by outbound network policy"},
		{&net.DNSError{Name: "widget.invalid", Server: "127.0.0.1"}, "the host does not resolve"},
	} {
		x.client.Transport = transportFunc(func(*http.Request) (*http.Response, error) { return nil, tc.err })
		args := map[string]any{"id": "X"}
		plain, failed := read(t.Context(), args)
		if !failed || !strings.Contains(plain, "API_UNREACHABLE") || strings.Contains(plain, tc.want) {
			t.Fatalf("unexpected module answer: %q", plain)
		}
		var got string
		ctx := WithNetworkDiagnostic(t.Context(), func(class string) { got += class })
		if text, failed := read(ctx, args); !failed || text != plain || got != tc.want {
			t.Errorf("module answer %q, diagnostic %q, want %q", text, got, tc.want)
		}
	}
}

func TestModuleHTTPPolicy(t *testing.T) {
	c := moduleHTTP()
	tr := c.Transport.(*http.Transport)
	if tr.Proxy != nil || tr.TLSClientConfig == nil || tr.TLSClientConfig.MinVersion < tls.VersionTLS12 {
		t.Fatal("unsafe module transport")
	}
	if !tr.DisableKeepAlives || tr.ForceAttemptHTTP2 || tr.HTTP2 != nil {
		t.Fatal("module requests must not inherit connection pooling or cloud HTTP/2 settings")
	}
	for _, ip := range []string{"8.8.8.8", "2606:4700:4700::1111", "127.0.0.1", "::1", "10.0.0.1", "169.254.169.254", "::ffff:127.0.0.1", "100.64.0.1", "198.18.0.1"} {
		want := errNetwork
		if ip == "8.8.8.8" || ip == "2606:4700:4700::1111" {
			want = nil
		}
		if err := publicDestination(t.Context(), "tcp", net.JoinHostPort(ip, "443"), nil); err != want {
			t.Errorf("%s: %v", ip, err)
		}
	}
	if conn, err := tr.DialContext(t.Context(), "tcp", "127.0.0.1:443"); !errors.Is(err, errNetwork) {
		if conn != nil {
			conn.Close()
		}
		t.Fatal("dialer bypassed destination check")
	}
	for _, code := range []int{301, 302, 307} {
		req, err := http.NewRequestWithContext(t.Context(), "GET", "https://other.invalid", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Response = &http.Response{StatusCode: code}
		if c.CheckRedirect(req, []*http.Request{{}}) != http.ErrUseLastResponse {
			t.Errorf("followed %d", code)
		}
	}
}
