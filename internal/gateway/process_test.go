// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/auth"
	"github.com/shatim-ops/evo-cli/internal/clock"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/gatewayworld"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/intent"
)

type doc = map[string]any

const (
	privateValue  = "private-code-canary"
	otherValue    = "other-code-canary"
	privateText   = "untrusted-provider-canary"
	profileSecret = "private-profile-canary"
)

// ConfigureLedgerCommand runs only in a fresh child. Keep production admission,
// registration, session negotiation, retry policy and TLS verification.
func ConfigureLedgerCommand(t *testing.T) {
	mode := os.Getenv("LEDGER_CASE")
	syncFile := intent.DurableSyncFile
	intent.DurableSyncFile = func(f *os.File) error {
		if err := syncFile(f); err != nil {
			return err
		}
		return os.WriteFile("receipt-synced", []byte("yes"), 0600)
	}
	var expired atomic.Bool
	clock.Now = func() time.Time {
		if expired.Load() {
			return now.Add(time.Hour)
		}
		return now
	}
	httpretry.DefaultBase = transportFunc(func(*http.Request) (*http.Response, error) { return nil, errNetwork })
	if mode == "offline" {
		if os.Args[3] == "prune" {
			// Advance the retention horizon without rewriting any real receipts.
			dir := history.DirOf(intent.Dir("."))
			pruned, err := history.Prune(dir, now.AddDate(1, 0, 0), nil)
			if err != nil || len(pruned.Retired) == 0 {
				t.Fatalf("prune %v, %v", pruned, err)
			}
			os.Exit(0)
		}
		return
	}
	pub, err := base64.StdEncoding.DecodeString(os.Getenv("LEDGER_PUBLIC"))
	if err != nil || len(pub) != ed25519.PublicKeySize {
		t.Fatal("public key")
	}
	dest, err := url.Parse(os.Getenv("LEDGER_ENDPOINT"))
	if err != nil || !net.ParseIP(dest.Hostname()).IsLoopback() {
		t.Fatal("non-local destination")
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(os.Getenv("LEDGER_CA"))) {
		t.Fatal("local CA")
	}
	production := newMount
	newMount = func(dir, core string, names Namespace, tokens TokenSource) *mount {
		var refused atomic.Bool
		refused.Store(mode == "iam")
		if resolve, ok := tokens.(ProfileResolver); ok {
			tokens = ProfileResolver(func() (ProfileTokenSource, string, error) {
				_, fp, err := resolve()
				if err != nil {
					return nil, "", err
				}
				if refused.Load() {
					return nil, "", clerrors.New(clerrors.CodeAuthFailed, privateText, profileSecret)
				}
				return func(context.Context) (auth.Token, error) {
					mustWrite(t, "iam-request", []byte("yes"))
					if mode == "remote-iam" {
						return auth.Token{}, clerrors.New(clerrors.CodeAuthFailed, privateText, profileSecret)
					}
					return auth.Token{Value: os.Getenv("EVO_MODULE_LEDGER_TOKEN")}, nil
				}, fp, nil
			})
		}
		var tokenFile string
		if source, ok := tokens.(FileTokenSource); ok {
			if err := os.MkdirAll(source.Dir, 0700); err != nil {
				t.Fatal(err)
			}
			tokenFile = filepath.Join(source.Dir, "EVO_MODULE_LEDGER_TOKEN")
			if mode == "file-lost" {
				mustWrite(t, tokenFile, []byte(os.Getenv("EVO_MODULE_LEDGER_TOKEN")))
			}
		}
		m := production(dir, core, names, tokens)
		if mode == "quota" {
			fillGlobalSlots(m.limits)
		}
		loads := 0
		m.catalog.trust = func() (TrustRoot, error) {
			loads++
			// Registration, preview, then revalidation on confirmation.
			if loads == 3 {
				switch mode {
				case "credentials-lost":
					for _, key := range []string{"CLOUDRU_KEY_ID", "CLOUDRU_SECRET"} {
						if err := os.Unsetenv(key); err != nil {
							panic(err)
						}
					}
				case "quota-lost":
					fillGlobalSlots(m.limits)
				case "token-lost":
					if err := os.Unsetenv("EVO_MODULE_LEDGER_TOKEN"); err != nil {
						panic(err)
					}
				case "file-lost":
					if err := os.Remove(tokenFile); err != nil {
						panic(err)
					}
				case "iam-lost":
					refused.Store(true)
				case "busy-lost":
					for range maxProviderCalls {
						if !m.limits.acquire(os.Getenv("LEDGER_HOST")) {
							panic("slot unavailable before test")
						}
					}
				case "expired":
					expired.Store(true)
				case "signature":
					mustWrite(t, filepath.Join(dir, "index.sig"), []byte("{}"))
				case "changed":
					for _, file := range []string{"index.json", "index.sig", "record.json"} {
						data, err := os.ReadFile(filepath.Join(os.Getenv("LEDGER_NEXT"), file))
						if err != nil {
							panic(err)
						}
						mustWrite(t, filepath.Join(dir, file), data)
					}
				}
			}
			return TrustRoot{keys: map[string]ed25519.PublicKey{"first": pub}}, nil
		}
		tr := m.client.Transport.(*http.Transport)
		tr.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots, ServerName: dest.Hostname()}
		if mode == "timeout" {
			tr.ResponseHeaderTimeout = time.Second
		}
		ready := make(chan struct{}, maxProviderCalls)
		tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			if addr != os.Getenv("LEDGER_HOST")+":443" {
				return nil, errNetwork
			}
			if mode == "busy" {
				ready <- struct{}{}
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return (&net.Dialer{}).DialContext(ctx, network, dest.Host)
		}
		if mode == "busy" {
			// Hold the real per-host slots with in-flight reads, never change counters.
			snap, err := m.catalog.snapshot()
			if err != nil || len(snap.Modules) != 1 {
				t.Fatal("catalog")
			}
			mod := snap.Modules[0]
			for range maxProviderCalls {
				go m.call(t.Context(), mod, mod.operation("ledger_entry_get"), doc{"project_id": gatewayworld.A, "id": "X"})
			}
			for range maxProviderCalls {
				select {
				case <-ready:
				case <-time.After(5 * time.Second):
					t.Fatal("reads did not acquire slots")
				}
			}
		}
		return m
	}
}

// Fill other host buckets so only the process-wide limit can refuse.
func fillGlobalSlots(l *slots) {
	for i := range maxCalls {
		if !l.acquire(fmt.Sprintf("sample-%d.example.invalid", i)) {
			panic("could not fill global slots")
		}
	}
}

func mustWrite(t *testing.T, name string, data []byte) {
	t.Helper()
	if err := os.WriteFile(name, data, 0600); err != nil {
		t.Fatal(err)
	}
}

type harness struct {
	*bench
	t                             *testing.T
	dir, host, mode, source, next string
}

func newHarness(t *testing.T, mode string) *harness {
	host, source := "example.invalid", "env"
	switch mode {
	case "host":
		source = "profile"
	case "file", "file-lost":
		source = "file"
	case "iam", "iam-lost", "remote-iam", "credentials", "credentials-lost", "http401", "http403":
		host, source = "api.cloud.ru", "profile"
	}
	x, _ := newLedgerModule(t, host, ledger(t))
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{x, t, dir, host, mode, source, ""}
	if mode == "changed" {
		next := x.f.replaceFile(t, append(bytes.Clone(x.f.files[0]), ' '))
		next.index = change(t, next.index, `"sequence":7`, `"sequence":8`)
		h.next = t.TempDir()
		writeFixture(t, h.next, next)
	}
	return h
}

func (h *harness) command(argv ...string) *exec.Cmd {
	exe, err := os.Executable()
	if err != nil {
		h.t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(h.t.Context()), 2*time.Minute)
	h.t.Cleanup(cancel)
	args := []string{"-test.run=^TestLedgerCommand$", "--"}
	if h.mode != "offline" {
		args = append(args, "--modules", h.catalog.dir, "--module-token-source", h.source)
	}
	cmd := exec.CommandContext(ctx, exe, append(args, argv...)...)
	cmd.Dir = h.dir
	cmd.Env = []string{
		"LEDGER_CHILD=1", "LEDGER_CASE=" + h.mode,
		"HOME=" + h.dir, "USERPROFILE=" + h.dir, "TMPDIR=" + h.dir, "APPDATA=" + h.dir,
		"CLOUDRU_CONFIG_DIR=" + filepath.Join(h.dir, "config"),
		"EVO_LANG=en", "CI=true", "GORACE=atexit_sleep_ms=0", "EVO_NO_UPDATE_CHECK=1",
	}
	if h.mode == "offline" {
		return cmd
	}
	cmd.Env = append(cmd.Env, "CLOUDRU_PROJECT_ID="+gatewayworld.A, "LEDGER_HOST="+h.host, "LEDGER_ENDPOINT="+h.MCPURL(gatewayworld.C), "LEDGER_NEXT="+h.next,
		"LEDGER_PUBLIC="+base64.StdEncoding.EncodeToString(h.f.root.keys["first"]), "LEDGER_CA="+string(h.RootCAPEM()))
	if h.mode != "token" {
		token := h.creds.value
		if h.mode == "hidden" {
			token = h.Token(gatewayworld.S2)
		}
		cmd.Env = append(cmd.Env, "EVO_MODULE_LEDGER_TOKEN="+token)
	}
	if h.source == "profile" && h.mode != "credentials" {
		cmd.Env = append(cmd.Env, "CLOUDRU_KEY_ID="+gatewayworld.B, "CLOUDRU_SECRET="+profileSecret)
	}
	return cmd
}

func (h *harness) clean(data string) {
	for _, value := range []string{privateValue, otherValue, privateText, profileSecret, h.creds.value, h.Token(gatewayworld.S2), "_api_refused"} {
		if value != "" && strings.Contains(data, value) {
			h.t.Fatal("sensitive data or internal field exposed")
		}
	}
}

func (h *harness) run(args []string, input string, interrupt <-chan struct{}) (int, string, string) {
	h.t.Helper()
	cmd := h.command(args...)
	var out, diag bytes.Buffer
	cmd.Stdout, cmd.Stderr, cmd.Stdin = &out, &diag, strings.NewReader(input)
	if interrupt != nil {
		prepareInterrupt(cmd)
	}
	if err := cmd.Start(); err != nil {
		h.t.Fatal(err)
	}
	if interrupt != nil {
		select {
		case <-interrupt:
			if err := interruptCommand(cmd); err != nil {
				h.t.Error(err)
			}
		case <-time.After(10 * time.Second):
			h.t.Error("provider never reached")
		}
	}
	var exit *exec.ExitError
	if err := cmd.Wait(); err != nil && !errors.As(err, &exit) {
		h.t.Fatal(err)
	}
	h.clean(out.String())
	h.clean(diag.String())
	return cmd.ProcessState.ExitCode(), strings.TrimSpace(out.String()), strings.TrimSpace(diag.String())
}

type stdio struct {
	*harness
	input    io.WriteCloser
	lines    *bufio.Scanner
	id       int
	progress []string
}

func (h *harness) session(flags ...string) *stdio {
	t := h.t
	cmd := h.command(append([]string{"mcp", "--toolsets", "ledger"}, flags...)...)
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var diag bytes.Buffer
	cmd.Stderr = &diag
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	s := &stdio{harness: h, input: in, lines: bufio.NewScanner(out)}
	s.lines.Buffer(nil, 1<<20)
	t.Cleanup(func() {
		in.Close()
		for s.lines.Scan() {
			h.clean(s.lines.Text())
			t.Error("unexpected trailing frame")
		}
		err := cmd.Wait()
		h.clean(diag.String())
		if err != nil || s.lines.Err() != nil {
			t.Errorf("stdio %v %v stderr=%s", err, s.lines.Err(), diag.String())
		}
	})
	s.send("initialize", doc{"protocolVersion": protocol, "capabilities": doc{}, "clientInfo": doc{"name": "sample", "version": "1"}})
	if s.receive()["protocolVersion"] != protocol {
		t.Fatal("initialize")
	}
	s.send("notifications/initialized", doc{})
	s.send("tools/list", doc{})
	list := s.receive()["tools"].([]any)
	var names []string
	for _, item := range list {
		if name := item.(doc)["name"].(string); strings.HasPrefix(name, "ledger_") {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	want := []string{"ledger_entry_create", "ledger_entry_delete", "ledger_entry_get", "ledger_entry_list", "ledger_entry_run", "ledger_entry_update"}
	if slices.Contains(flags, "--read-only") {
		want = want[2:4]
	}
	if !slices.Equal(names, want) {
		t.Fatalf("unexpected tools %v", names)
	}
	return s
}

func (s *stdio) send(method string, params doc) {
	msg := doc{"jsonrpc": "2.0", "method": method, "params": params}
	if !strings.HasPrefix(method, "notifications/") {
		s.id++
		msg["id"] = s.id
	}
	if err := json.NewEncoder(s.input).Encode(msg); err != nil {
		s.t.Fatal(err)
	}
}

func (s *stdio) receive() doc {
	s.t.Helper()
	for s.lines.Scan() {
		line := s.lines.Text()
		s.clean(line)
		var m struct {
			JSONRPC, Method string
			ID              int
			Result          doc
			Params          struct {
				ProgressToken, Message string
				Progress               int
			}
		}
		if json.Unmarshal([]byte(line), &m) != nil || m.JSONRPC != "2.0" {
			s.t.Fatalf("bad frame %s", line)
		}
		if m.Method == "notifications/progress" {
			if m.Params.ProgressToken != "watch" || m.Params.Progress != len(s.progress)+1 || m.Params.Message == "" {
				s.t.Fatalf("progress %s", line)
			}
			s.progress = append(s.progress, m.Params.Message)
			continue
		}
		if m.ID != s.id || m.Result == nil {
			s.t.Fatalf("unexpected frame %s", line)
		}
		return m.Result
	}
	s.t.Fatal("missing stdio reply")
	return nil
}

func (s *stdio) call(verb string, args doc, bad bool, interrupt <-chan struct{}) doc {
	s.t.Helper()
	s.progress = nil
	s.send("tools/call", doc{"name": "ledger_entry_" + verb, "arguments": args, "_meta": doc{"progressToken": "watch"}})
	if interrupt != nil {
		select {
		case <-interrupt:
		case <-time.After(10 * time.Second):
			s.t.Fatal("provider never reached")
		}
		s.send("notifications/cancelled", doc{"requestId": s.id})
		// A cancelled call has no response. A subsequent ping is the barrier.
		s.send("ping", doc{})
		if len(s.receive()) != 0 {
			s.t.Fatal("ping")
		}
		return nil
	}
	result := s.receive()
	content, ok := result["content"].([]any)
	if !ok || len(content) != 1 || result["isError"] != bad {
		s.t.Fatalf("unexpected result for %s, isError=%v, want %v", verb, result["isError"], bad)
	}
	item := content[0].(doc)
	if item["type"] != "text" {
		s.t.Fatal("wrong content type")
	}
	return parseDoc(s.t, item["text"].(string))
}

func parseDoc(t *testing.T, data string) doc {
	t.Helper()
	var d doc
	if json.Unmarshal([]byte(data), &d) != nil || d == nil {
		t.Fatalf("expected JSON object: %q", data)
	}
	return d
}
