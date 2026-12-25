// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/auth"
	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/gatewayworld"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/mcp"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

func writeFixture(t *testing.T, dir string, f fixture) {
	t.Helper()
	for name, b := range map[string][]byte{"index.json": f.index, "index.sig": f.sign(t, "first"), "record.json": f.files[0]} {
		if err := os.WriteFile(filepath.Join(dir, name), b, 0600); err != nil {
			t.Fatal(err)
		}
	}
}

type rotatingToken struct {
	calls atomic.Int32
	value string
}

func (r *rotatingToken) Token(_ context.Context, ref string) (string, error) {
	r.calls.Add(1)
	if ref != "EVO_MODULE_WIDGET_TOKEN" {
		return "", errToken
	}
	return r.value, nil
}

type bench struct {
	*mount
	*gatewayworld.World
	f     fixture
	creds *rotatingToken
	at    time.Time
	roots int
}

func newBench(t *testing.T) *bench {
	t.Helper()
	return newBenchForHost(t, "widget.invalid")
}

func newBenchForHost(t *testing.T, host string) *bench {
	t.Helper()
	w := gatewayworld.New(t)
	dest, _ := url.Parse(w.MCPURL(gatewayworld.C))
	b, err := os.ReadFile("testdata/widget.json")
	if err != nil {
		t.Fatal(err)
	}
	b = change(t, b, "widget.invalid", host)
	b = change(t, b, "/mcp", dest.Path)
	f := newFixture(t, b)
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeFixture(t, dir, f)
	client := moduleHTTP()
	tr := client.Transport.(*http.Transport)
	tr.TLSClientConfig = w.TLSConfig()
	tr.TLSClientConfig.ServerName = dest.Hostname()
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != host+":443" {
			return nil, errNetwork
		}
		return (&net.Dialer{}).DialContext(ctx, network, dest.Host)
	}
	x := &bench{World: w, f: f, creds: &rotatingToken{value: w.Token(gatewayworld.S1)}, at: now}
	old := clock.Now
	clock.Now = func() time.Time { return x.at }
	t.Cleanup(func() { clock.Now = old })
	x.mount = &mount{catalog: &catalog{dir: dir, core: core, names: f.names, trust: func() (TrustRoot, error) { x.roots++; return x.f.root, nil }}, tokens: x.creds, client: client, limits: &slots{}}
	return x
}

func (x *bench) registry(t *testing.T) *tools.Registry {
	t.Helper()
	snap, reads, err := x.register()
	if err != nil || len(reads) != 1 {
		t.Fatalf("admission %v %v", err, snap.Rejected)
	}
	r, err := tools.NewWithExternal(func(o map[string]any) (*engine.Engine, error) {
		e := &engine.Engine{}
		e.Config.ProjectID = gatewayworld.A
		if p, ok := o["ProjectID"].(string); ok {
			e.Config.ProjectID = p
		}
		return e, nil
	}, reads)
	if err != nil {
		t.Fatal(err)
	}
	r.SetStateDir(t.TempDir())
	return r
}

func (x *bench) handler(t *testing.T) tools.Handler {
	tool, ok := x.registry(t).Lookup("widget_item_get")
	if !ok {
		t.Fatal("missing read")
	}
	return tool.Handler
}

func TestMountedReadAndRotation(t *testing.T) {
	x := newBench(t)
	read := x.handler(t)
	for _, args := range []map[string]any{{}, {"id": ""}, {"id": "\u3164"}, {"id": "X", "project_id": nil}, {"id": "X", "confirmed": true}, {"id": "X", "unknown": "canary"}} {
		text, failed := read(t.Context(), args)
		if !failed || !strings.Contains(text, "USAGE") || strings.Contains(text, "canary") {
			t.Errorf("arguments: %s", text)
		}
	}
	if x.creds.calls.Load() != 0 || x.Snapshot().AuthChecks != 0 {
		t.Fatal("credentials or network during admission/validation")
	}
	for i, v := range []gatewayworld.Variant{
		{StrictMCPHeaders: true}, {InitializeFault: true, SSE: true}, {SSE: true, ListChanged: true, DeleteStatus: 405},
		{Drift: gatewayworld.Title}, {Drift: gatewayworld.Description}, {Drift: gatewayworld.Enum}, {Drift: gatewayworld.Schema},
		{Mutant: gatewayworld.StructuredTextDesync},
	} {
		x.Configure(v)
		text, failed := read(t.Context(), map[string]any{"id": "X"})
		if failed || !strings.Contains(text, "alpha") || strings.Contains(text, "project_id") || strings.Contains(text, "\"Y\"") || !strings.Contains(text, "_untrusted") {
			t.Fatalf("variant %d: %s", i, text)
		}
		s := x.Snapshot()
		if s.DiscoveryCalls != (i+1)*2 || s.ToolCalls != i+1 || s.SessionDeletes != i+1 || s.HeaderViolations+s.Mutations+s.ForeignReads != 0 {
			t.Fatalf("cycle: %+v", s)
		}
	}
	x.Configure(gatewayworld.Variant{})
	x.creds.value = x.Token(gatewayworld.S2)
	for _, tc := range []struct{ project, want string }{{gatewayworld.A, "NOT_FOUND"}, {gatewayworld.B, "beta"}, {gatewayworld.A, "NOT_FOUND"}} {
		text, _ := read(t.Context(), map[string]any{"id": "X", "project_id": tc.project})
		if !strings.Contains(text, tc.want) || strings.Contains(text, x.creds.value) {
			t.Fatalf("rotated: %s", text)
		}
	}
	if x.Snapshot().ForeignReads != 0 || int(x.creds.calls.Load()) != x.Snapshot().ToolCalls {
		t.Fatal("stale credential or foreign read")
	}
}

func TestMountRefreshAndRollback(t *testing.T) {
	x := newBench(t)
	read := x.handler(t)
	call := func(ok bool) {
		t.Helper()
		before, n := x.Snapshot().AuthChecks, x.creds.calls.Load()
		text, failed := read(t.Context(), map[string]any{"id": "X"})
		if failed == ok || !ok && (before != x.Snapshot().AuthChecks || n != x.creds.calls.Load()) {
			t.Fatalf("refresh: %s", text)
		}
	}
	x.at = now.Add(maxLifetime - time.Second)
	call(true)
	x.at = now.Add(maxLifetime - time.Nanosecond)
	if _, err := x.catalog.snapshot(); err != nil {
		t.Fatal(err)
	}
	x.at = now.Add(maxLifetime)
	call(false)
	f := x.f
	f.index = change(t, change(t, change(t, f.index, "2027-01-02", "2027-01-03"), "2027-01-01", "2027-01-02"), "\"sequence\":7", "\"sequence\":6")
	writeFixture(t, x.catalog.dir, f)
	call(false)
	f.index = change(t, f.index, "\"sequence\":6", "\"sequence\":7")
	writeFixture(t, x.catalog.dir, f)
	if _, err := x.catalog.snapshot(); err != errRollback {
		t.Fatalf("renewal reused sequence: %v", err)
	}
	f.index = change(t, f.index, "\"sequence\":7", "\"sequence\":8")
	writeFixture(t, x.catalog.dir, f)
	x.f.root = TrustRoot{}
	call(false)
	x.f.root = f.root
	call(true)
	// The invalid signature under the empty trust root gets one retry.
	if x.roots != 9 || x.catalog.current.Sequence != 8 {
		t.Fatalf("reloads %d", x.roots)
	}
	x.at = now.Add(2 * maxLifetime)
	b := bytes.ReplaceAll(f.files[0], []byte("1.2.0"), []byte("1.3.0"))
	x.f = newFixture(t, b)
	x.f.index = change(t, change(t, change(t, x.f.index, "2027-01-02", "2027-01-04"), "2027-01-01", "2027-01-03"), "\"sequence\":7", "\"sequence\":9")
	writeFixture(t, x.catalog.dir, x.f)
	call(true)
	if x.Snapshot().SessionDeletes != 3 {
		t.Fatal("sessions reused across admissions")
	}
}

func TestLiveAdmission(t *testing.T) {
	x := newBench(t)
	read := x.handler(t)
	check := func(want error) {
		t.Helper()
		auth, tokens := x.Snapshot().AuthChecks, x.creds.calls.Load()
		res, err := x.catalog.snapshot()
		if err != want {
			t.Fatalf("snapshot: %v, want %v", err, want)
		}
		if err == nil && !res.IssuedAt.Equal(now) {
			t.Fatal("missing signed issue time")
		}
		text, failed := read(t.Context(), map[string]any{"id": "X"})
		if want == nil && res.Modules[0].Group == "widget" {
			if failed {
				t.Fatalf("valid catalog: %s", text)
			}
			return
		}
		if !failed || !strings.Contains(text, "CONFIG_INVALID") || x.Snapshot().AuthChecks != auth || x.creds.calls.Load() != tokens {
			t.Fatalf("revoked admission: %s", text)
		}
	}
	check(nil)
	active := x.f.root
	x.f.root = trusted(t, map[string]ed25519.PrivateKey{"replacement": key(t)}, "first")
	check(errSignature)
	x.f.root = active
	check(nil)
	x.at = now.Add(-time.Nanosecond)
	check(errTime)
	x.at = now.Add(time.Hour)
	for _, index := range [][]byte{
		append(bytes.Clone(x.f.index), '\n'),
		change(t, x.f.index, "2027-01-02T00:00:00Z", "2027-01-01T23:59:59Z"),
	} {
		dup := x.f
		dup.index = index
		writeFixture(t, x.catalog.dir, dup)
		check(errRollback)
	}
	writeFixture(t, x.catalog.dir, x.f)
	check(nil)
	// A valid replacement catalog explicitly omits the registered group.
	next := newFixture(t, sample(t))
	next.signing = x.f.signing
	next.index = change(t, next.index, "\"sequence\":7", "\"sequence\":8")
	writeFixture(t, x.catalog.dir, next)
	check(nil)
	writeFixture(t, x.catalog.dir, x.f)
	check(errRollback)
	if x.catalog.current.Sequence != 8 {
		t.Fatal("lost high-water mark")
	}
}

func TestLocalFailuresAndTokenCancellation(t *testing.T) {
	x := newBench(t)
	read := x.handler(t)
	mod := x.catalog.current.Modules[0]
	for _, err := range []error{errToken, errRoot, errDirectory, errCatalog, errSignature, errTime, errRollback, errIndex} {
		text, failed := failure(mod, "", err)
		if !failed || !strings.Contains(text, "CONFIG_INVALID") || strings.Contains(text, "on_call") {
			t.Errorf("%s", text)
		}
	}
	for _, tc := range []struct {
		err  error
		code string
	}{
		{errToken, "CONFIG_INVALID"},
		{context.Canceled, "INTERRUPTED"},
		{context.DeadlineExceeded, "API_UNREACHABLE"},
	} {
		x.tokens = budgetToken(func(context.Context, string) (string, error) { return "", fmt.Errorf("canary: %w", tc.err) })
		text, failed := read(t.Context(), map[string]any{"id": "X"})
		if !failed || !strings.Contains(text, tc.code) || strings.Contains(text, "canary") {
			t.Errorf("%v: %s", tc.err, text)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	x.tokens = budgetToken(func(context.Context, string) (string, error) { cancel(); return "", errToken })
	if text, failed := read(ctx, map[string]any{"id": "X"}); !failed || !strings.Contains(text, "INTERRUPTED") {
		t.Errorf("cancel during token lookup: %s", text)
	}
	x.tokens = budgetToken(func(context.Context, string) (string, error) {
		x.at = now.Add(-time.Nanosecond)
		return x.creds.value, nil
	})
	if text, failed := read(t.Context(), map[string]any{"id": "X"}); !failed || !strings.Contains(text, "CONFIG_INVALID") {
		t.Errorf("clock rollback: %s", text)
	}
	if x.Snapshot().AuthChecks != 0 {
		t.Fatal("provider reached after local refusal")
	}
}

func TestUnsafeDirectoryAndFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix modes")
	}
	x := newBench(t)
	dir := x.catalog.dir
	for _, name := range []string{"", "index.json", "index.sig", "record.json"} {
		p := filepath.Join(dir, name)
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, info.Mode()|0022); err != nil {
			t.Fatal(err)
		}
		if _, err := x.catalog.load(); err == nil {
			t.Errorf("writable %s", name)
		}
		if err := os.Chmod(p, info.Mode()); err != nil {
			t.Fatal(err)
		}
		other := filepath.Join(t.TempDir(), "target")
		if err := os.Rename(p, other); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(other, p); err != nil {
			t.Fatal(err)
		}
		if _, err := x.catalog.load(); err == nil {
			t.Errorf("link %s", name)
		}
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(other, p); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := x.catalog.load(); err != nil {
		t.Fatal(err)
	}
}

func TestX12CoreIndependentModule(t *testing.T) {
	x := newBench(t)
	r := x.registry(t)
	srv := mcp.NewWithRegistry(r, core)
	srv.SetReadOnly()
	for _, groups := range [][]string{nil, {"all"}, {"vm"}, {"all", "widget"}, {"widget", "all"}, {"widget"}} {
		if err := srv.SetToolsets(groups); err != nil {
			t.Fatal(err)
		}
		enabled := strings.Contains(strings.Join(groups, ","), "widget")
		listed, _ := json.Marshal(srv.ListTools())
		if strings.Contains(string(listed), "widget") != enabled {
			t.Errorf("group visibility %v", groups)
		}
		skill, _ := r.Lookup("agent_skill")
		for _, args := range []map[string]any{{}, {"group": "widget"}} {
			text, _ := skill.Handler(t.Context(), args)
			if strings.Contains(text, "widget") != enabled {
				t.Errorf("card visibility %v", groups)
			}
			if enabled && len(args) > 0 && !strings.Contains(text, "Record state") {
				t.Error("note missing")
			}
		}
	}
	if x.Snapshot().AuthChecks != 0 || x.creds.calls.Load() != 0 {
		t.Fatal("non-local listing")
	}
}

func TestStdioToTLS(t *testing.T) {
	x := newBench(t)
	r := x.registry(t)
	srv := mcp.NewWithRegistry(r, core)
	srv.SetReadOnly()
	for _, selected := range []bool{false, true} {
		if selected {
			if err := srv.SetToolsets([]string{"widget", "all"}); err != nil {
				t.Fatal(err)
			}
		}
		input := "{\"jsonrpc\":\"2.0\",\"id\":0,\"method\":\"initialize\",\"params\":{\"protocolVersion\":\"2025-06-18\"}}\n{\"jsonrpc\":\"2.0\",\"method\":\"notifications/initialized\"}\n{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"tools/call\",\"params\":{\"name\":\"widget_item_get\",\"arguments\":{\"id\":\"X\"}}}\n"
		var out bytes.Buffer
		if err := srv.RunContext(t.Context(), strings.NewReader(input), &out); err != nil {
			t.Fatal(err)
		}
		_, reply, ok := strings.Cut(out.String(), "\n")
		if !ok || !json.Valid([]byte(reply)) {
			t.Fatal("invalid stdio response")
		}
		for _, s := range []string{"alpha", "_untrusted", "module_answer"} {
			if strings.Contains(reply, s) != selected {
				t.Errorf("unexpected %s visibility", s)
			}
		}
		if strings.Contains(out.String(), "-32602") == selected || strings.Contains(out.String(), x.creds.value) {
			t.Fatal("protocol refusal or credential")
		}
	}
	if x.Snapshot().ToolCalls != 1 || x.creds.calls.Load() != 1 {
		t.Fatal("unselected provider called")
	}
}

func TestModuleAnswerReflectedTokenBeforeEscaping(t *testing.T) {
	mod := newFixture(t, sample(t)).valid(t).Modules[0]
	args := map[string]any{"project_id": project, "id": object}
	const token = `test\u200bvalue`
	for _, name := range []string{"prefix test\u200bvalue suffix", "prefix " + token + " suffix"} {
		reply := map[string]any{"project_id": project, "id": object, "name": name, "status": "ready"}
		out, err := mod.Tools[0].ProjectResponse(args, encode(t, reply))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(encode(t, out)), token) {
			t.Fatal("fixture must bypass the serialized check")
		}
		text, failed := moduleAnswer(mod, token, out)
		if !failed || !strings.Contains(text, "API_ERROR") || strings.Contains(text, "module_answer") {
			t.Fatal("reflected token was not rejected")
		}
	}
}

func TestModuleProfileIAMAndTLS(t *testing.T) {
	x := newBenchForHost(t, "widget.cloud.ru")
	creds := auth.Credentials{KeyID: "fixture-key-id", Secret: "fixture-secret"}
	bearer := x.Token(gatewayworld.S1)
	var exchanges atomic.Int32
	iam := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		exchanges.Add(1)
		var got struct{ KeyID, Secret string }
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/auth/token" || json.NewDecoder(r.Body).Decode(&got) != nil || got.KeyID != creds.KeyID || got.Secret != creds.Secret {
			t.Error("unexpected IAM exchange")
			http.Error(w, "refused", http.StatusUnauthorized)
			return
		}
		fmt.Fprintf(w, `{"access_token":%q,"expires_in":3600}`, bearer)
	}))
	t.Cleanup(iam.Close)
	old, lang := auth.IAMEndpoint, i18n.Lang()
	t.Cleanup(func() { auth.IAMEndpoint = old; i18n.SetLang(lang) })
	auth.IAMEndpoint = iam.URL + "/api/v1/auth/token"
	cache := auth.FileCache{Path: filepath.Join(t.TempDir(), "token.json")}
	provider := auth.NewIAMProvider(creds, iam.Client(), cache)
	x.tokens = ProfileTokenSource(provider.Token)
	base := x.client.Transport
	x.client.Transport = transportFunc(func(r *http.Request) (*http.Response, error) {
		raw, err := httputil.DumpRequest(r, true)
		if err != nil || bytes.Contains(raw, []byte(creds.KeyID)) || bytes.Contains(raw, []byte(creds.Secret)) ||
			len(r.Header.Values("Authorization")) != 1 || r.Header.Get("Authorization") != "Bearer "+bearer || bytes.Count(raw, []byte(bearer)) != 1 {
			t.Fatal("unexpected credentials in module request")
		}
		return base.RoundTrip(r)
	})
	read := x.handler(t)
	if exchanges.Load() != 0 || x.Snapshot().AuthChecks != 0 {
		t.Fatal("mount authenticated")
	}
	args := map[string]any{"id": "X"}
	if out, failed := read(t.Context(), args); failed || !strings.Contains(out, "module_answer") || !strings.Contains(out, "alpha") || strings.Contains(out, bearer) {
		t.Fatal("profile read failed or leaked token")
	}
	x.Configure(gatewayworld.Variant{InitializeFault: true, HTTPStatus: http.StatusUnauthorized})
	for lang, hint := range map[string]string{
		"en": "token rejected by module — refresh evo login or module token",
		"ru": "модуль отклонил токен — обновите вход evo или токен модуля",
	} {
		i18n.SetLang(lang)
		before := x.Snapshot().AuthChecks
		out, failed := read(t.Context(), args)
		if !failed || !strings.Contains(out, "API_ERROR") || !strings.Contains(out, hint+" (widget, owner widget-team, on_call example-duty)") || strings.Contains(out, bearer) || x.Snapshot().AuthChecks != before+1 {
			t.Fatal("unsafe or retried 401", lang)
		}
		if tok, ok := cache.Load(auth.CacheKey(creds)); !ok || tok.Value != bearer {
			t.Fatal("module rejection evicted disk cache")
		}
		if tok, err := provider.Token(t.Context()); err != nil || tok.Value != bearer || exchanges.Load() != 1 {
			t.Fatal("module rejection triggered another IAM exchange")
		}
	}
	// Reflect the IAM token in a valid object reply.
	x.Configure(gatewayworld.Variant{})
	x.client.Transport = transportFunc(func(r *http.Request) (*http.Response, error) {
		raw, err := httputil.DumpRequest(r, true)
		if err == nil && bytes.Contains(raw, []byte("tools/call")) {
			return rpcResponse(4, map[string]any{"content": []any{}, "structuredContent": map[string]any{
				"project_id": gatewayworld.A, "id": "X", "name": bearer, "status": "ready",
			}}), nil
		}
		return base.RoundTrip(r)
	})
	if out, failed := read(t.Context(), args); !failed || !strings.Contains(out, "API_ERROR") || strings.Contains(out, bearer) || strings.Contains(out, "module_answer") {
		t.Fatal("reflected profile token")
	}
}

func TestModuleProfileHost(t *testing.T) {
	if !isPlatformHost("https://a.Widget.CLOUD.RU:8443/mcp") {
		t.Fatal("nested platform host refused")
	}
	for _, host := range []string{"widget.invalid", "evil-cloud.ru", "cloud.ru.evil.com", "cloud.ru"} {
		t.Run(host, func(t *testing.T) {
			x := newBenchForHost(t, host)
			x.tokens = ProfileTokenSource(func(context.Context) (auth.Token, error) {
				t.Fatal("IAM reached")
				return auth.Token{}, nil
			})
			read := x.handler(t)
			base := x.client.Transport
			guard := &blockedTransport{}
			x.client.Transport = guard
			args := map[string]any{"id": "X"}
			out, failed := read(t.Context(), args)
			if !failed || !strings.Contains(out, "CONFIG_INVALID") || !strings.Contains(out, errProfileHost.Error()) ||
				strings.Contains(out, "owner") || strings.Contains(out, "on_call") || guard.calls.Load() != 0 {
				t.Fatalf("profile host check: %s", out)
			}

			x.client.Transport = base
			const ref = "EVO_MODULE_WIDGET_TOKEN"
			t.Setenv(ref, x.creds.value)
			dir, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if err := config.WriteFileAtomic(filepath.Join(dir, ref), []byte(x.creds.value), 0600); err != nil {
				t.Fatal(err)
			}
			for _, src := range []TokenSource{FileTokenSource{Dir: dir}, EnvTokenSource{}} {
				x.tokens = src
				if out, failed := read(t.Context(), args); failed || !strings.Contains(out, "alpha") {
					t.Fatalf("%T: %s", src, out)
				}
			}
		})
	}
}

func TestModuleProfileRefusedBeforeNetwork(t *testing.T) {
	x := newBenchForHost(t, "widget.cloud.ru")
	read := x.handler(t)
	old, lang := auth.IAMEndpoint, i18n.Lang()
	t.Cleanup(func() { auth.IAMEndpoint = old; i18n.SetLang(lang) })
	i18n.SetLang(i18n.EN)
	guard := &blockedTransport{}
	x.client.Transport = guard
	const login = "cannot get IAM token for active profile — check evo login"
	for _, tc := range []struct {
		status        int
		source        ProfileTokenSource
		code, message string
		exit          int
	}{
		{503, nil, clerrors.CodeAPIError, "IAM temporarily unavailable", 5},
		{429, nil, clerrors.CodeAPIRateLimited, "IAM rate limited", 5},
		{403, nil, clerrors.CodeAuthFailed, "IAM rejected profile credentials", 2},
		{0, auth.NewIAMProvider(auth.Credentials{}, nil, nil).Token, clerrors.CodeAuthRequired, login, 2},
		{0, func(context.Context) (auth.Token, error) {
			return auth.Token{}, fmt.Errorf("canary: %w", clerrors.New(clerrors.CodeAPIUnreachable, "canary", "canary"))
		}, clerrors.CodeAPIUnreachable, "IAM unreachable", 1},
		{0, func(context.Context) (auth.Token, error) { return auth.Token{}, fmt.Errorf("private-path-canary") }, clerrors.CodeConfigInvalid, login, 2},
		{0, func(context.Context) (auth.Token, error) { return auth.Token{Value: "canary\nheader"}, nil }, clerrors.CodeConfigInvalid, errToken.Error(), 2},
	} {
		t.Run(tc.code, func(t *testing.T) {
			x.tokens = tc.source
			if tc.status != 0 {
				iam := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					http.Error(w, "raw-iam-canary", tc.status)
				}))
				defer iam.Close()
				auth.IAMEndpoint = iam.URL
				creds := auth.Credentials{KeyID: "key-canary", Secret: "secret-canary"}
				x.tokens = ProfileTokenSource(auth.NewIAMProvider(creds, iam.Client(), nil).Token)
			}
			out, failed := read(t.Context(), map[string]any{"id": "X"})
			var reply struct{ Reason, Error string }
			if !failed || json.Unmarshal([]byte(out), &reply) != nil || reply.Reason != tc.code ||
				clerrors.ExitCode(clerrors.New(reply.Reason, "", "")) != tc.exit || !strings.Contains(reply.Error, tc.message) ||
				strings.Contains(out, "canary") || strings.Contains(out, "owner") || strings.Contains(out, "on_call") || guard.calls.Load() != 0 {
				t.Errorf("unsafe or incorrect IAM refusal: %s", out)
			}
		})
	}
}

func TestModuleCatalogRetry(t *testing.T) {
	x := newBench(t)
	// The first read sees a new index alongside the previous signature.
	if err := os.WriteFile(filepath.Join(x.catalog.dir, "index.json"), append(bytes.Clone(x.f.index), '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	trust := x.catalog.trust
	x.catalog.trust = func() (TrustRoot, error) {
		if x.roots == 1 {
			writeFixture(t, x.catalog.dir, x.f)
		}
		return trust()
	}
	if snap, err := x.catalog.snapshot(); err != nil || len(snap.Modules) != 1 || x.roots != 2 {
		t.Fatalf("transient mismatch: %v, reads %d", err, x.roots)
	}
	x.catalog.trust = trust
	for _, tc := range []struct {
		path string
		want error
	}{
		{"index.sig", errSignature},
		{"unexpected.txt", errCatalog},
	} {
		writeFixture(t, x.catalog.dir, x.f)
		if err := os.WriteFile(filepath.Join(x.catalog.dir, tc.path), []byte("bad"), 0600); err != nil {
			t.Fatal(err)
		}
		before := x.roots
		if _, err := x.catalog.snapshot(); err != tc.want || x.roots-before != 2 {
			t.Fatalf("%s: %v, reads %d", tc.path, err, x.roots-before)
		}
	}
}

func TestModuleManifestChanged(t *testing.T) {
	x := newBench(t)
	read := x.handler(t)
	next := newFixture(t, change(t, x.f.files[0], "Record state", "Item state"))
	next.signing = x.f.signing
	next.index = change(t, next.index, `"sequence":7`, `"sequence":8`)
	writeFixture(t, x.catalog.dir, next)
	out, failed := read(t.Context(), map[string]any{"id": "X"})
	if !failed || !strings.Contains(out, "CONFIG_INVALID") || !strings.Contains(out, errManifestChanged.Error()) ||
		strings.Contains(out, "on_call") || x.creds.calls.Load() != 0 || x.Snapshot().AuthChecks != 0 {
		t.Fatalf("declaration change: %s", out)
	}
}
