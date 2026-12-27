// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"syscall"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/netguard"
)

const (
	protocol        = "2025-06-18"
	sessionHeader   = "MCP-Session-Id"
	versionHeader   = "MCP-Protocol-Version"
	callTimeout     = 30 * time.Second
	sessionLifetime = 25 * time.Second
	closeTimeout    = time.Second
	maxSessionID    = 256
)

var (
	errRefused      = i18n.Err("module refused the request", "модуль отклонил запрос")
	errForbidden    = i18n.Err("operation not authorized", "операция не разрешена")
	errUnauthorized = i18n.Err("token rejected by module — refresh evo login or module token", "модуль отклонил токен — обновите вход evo или токен модуля")
	errNetwork      = i18n.Err("unreachable", "недоступен")
	errProvider     = i18n.Err("provider failure", "ошибка поставщика")
	errRate         = i18n.Err("rate limited", "лимит запросов")
	errAbsent       = i18n.Err("absent or hidden", "отсутствует или скрыт")
)

func publicDestination(_ context.Context, _ string, address string, _ syscall.RawConn) error {
	addr, err := netip.ParseAddrPort(address)
	if err != nil || !netguard.Public(addr.Addr()) {
		return errNetwork
	}
	return nil
}

func moduleHTTP() *http.Client {
	dialer := &net.Dialer{ControlContext: publicDestination, Timeout: 5 * time.Second}
	tr := httpretry.NewBaseTransport()
	// Dial the module directly so the socket guard checks the destination.
	tr.Proxy = nil
	tr.DialContext = dialer.DialContext
	tr.DialTLSContext = nil
	tr.TLSClientConfig = &tls.Config{MinVersion: httpretry.MinTLS}
	tr.TLSHandshakeTimeout = 5 * time.Second
	tr.MaxResponseHeaderBytes = 32 << 10
	// Preserve one HTTP/1.1 connection per request, without HTTP/2 retries.
	tr.ForceAttemptHTTP2 = false
	tr.DisableKeepAlives = true
	return &http.Client{
		Transport:     tr,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       callTimeout,
	}
}

// Each call owns a fresh MCP session. IDs and credentials never enter a
// shared pool. There is no replay, including after a session HTTP 404.
type session struct {
	legacy                       bool
	secrets                      []string
	sent                         bool
	ctx                          context.Context
	client                       *http.Client
	endpoint, token, id, version string
	end                          time.Time
	serial                       int
}

func (s *session) request(ctx context.Context, method string, body []byte) (*http.Response, error) {
	if ctx.Err() != nil || !clock.Now().Before(s.end) {
		return nil, errNetwork
	}
	req, err := http.NewRequestWithContext(ctx, method, s.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, errProvider
	}
	req.Header.Set("Authorization", "Bearer "+s.token)
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set(versionHeader, protocol)
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	if s.id != "" {
		req.Header.Set(sessionHeader, s.id)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, errNetwork
	}
	return resp, nil
}

func (s *session) close() {
	if s.id == "" {
		return
	}
	ctx, cancel := context.WithTimeout(s.ctx, closeTimeout)
	defer cancel()
	if resp, err := s.request(ctx, http.MethodDelete, nil); err == nil {
		resp.Body.Close()
	}
}

func (s *session) post(method string, params any) (objectMap, error) {
	initialized := method == "notifications/initialized"
	msg := map[string]any{"jsonrpc": "2.0", "method": method}
	if !initialized {
		s.serial++
		msg["id"] = s.serial
		msg["params"] = params
	}
	body, err := json.Marshal(msg)
	if err != nil {
		return nil, errJSON
	}
	resp, err := s.request(s.ctx, http.MethodPost, body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	// Never run Cloud.ru's rejection/renewal hooks for a module response.
	if s.sent && (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) {
		return nil, errRefused
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, errUnauthorized
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, errRate
	}
	if initialized && resp.StatusCode == http.StatusAccepted {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK || initialized {
		return nil, errProvider
	}
	if ids := resp.Header.Values(sessionHeader); len(ids) > 0 {
		if len(ids) != 1 || len(ids[0]) > maxSessionID {
			return nil, errProvider
		}
		if _, e := checkToken(ids[0]); e != nil {
			return nil, errProvider
		}
		if method == "initialize" {
			s.id = ids[0]
		} else if s.id != ids[0] {
			return nil, errProvider
		}
	}
	media, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || len(resp.Header.Values("Content-Type")) != 1 || media != "application/json" && media != "text/event-stream" {
		return nil, errProvider
	}
	var result objectMap
	if s.legacy {
		result, err = readRPC(resp.Body, media == "text/event-stream", s.serial, s.token)
	} else {
		guard := responseGuard{token: s.token, secrets: s.secrets}
		result, err = guard.readRPC(resp.Body, media == "text/event-stream", s.serial)
	}
	if s.ctx.Err() != nil || !clock.Now().Before(s.end) {
		return nil, errNetwork
	}
	return result, err
}

func (s *session) open(m Module, op Operation) error {
	s.legacy = m.Contract == legacyContract
	init, err := s.post("initialize", map[string]any{
		"protocolVersion": protocol, "capabilities": struct{}{},
		"clientInfo": map[string]string{"name": "evo", "version": s.version},
	})
	if err != nil {
		return err
	}
	if stringField(init["protocolVersion"]) != protocol || asObject(asObject(init["capabilities"])["tools"]) == nil {
		return errProvider
	}
	if _, err := s.post("notifications/initialized", nil); err != nil {
		return err
	}
	if err := s.discover(m.Tools, op.UpstreamName); err != nil {
		return err
	}
	return nil
}

func (s *session) read(op Operation, args map[string]any) (map[string]any, error) {
	if op.Profile != getProfile && op.Profile != listProfile {
		return nil, errOperation
	}
	result, err := s.post("tools/call", map[string]any{"name": op.UpstreamName, "arguments": args})
	if err != nil {
		return nil, err
	}
	return op.projectResult(args, result)
}

// sendMutation is the only transition from an authenticated, discovered
// session to a write. No retry or session repair follows this point.
func (s *session) sendMutation(op Operation, args map[string]any) (map[string]any, error) {
	if op.Profile != mutationProfile {
		return nil, errOperation
	}
	var id [16]byte
	rand.Read(id[:])
	id[6] = id[6]&0x0f | 0x40
	id[8] = id[8]&0x3f | 0x80
	attempt := fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:])
	params := map[string]any{"name": op.UpstreamName, "arguments": args, "_meta": map[string]string{"cloud.ru/attemptId": attempt}}
	if err := httpretry.NoteWriteStrict(s.ctx); err != nil {
		return nil, err
	}
	s.sent = true
	result, err := s.post("tools/call", params)
	if err != nil {
		return nil, err
	}
	return op.projectResult(args, result)
}
