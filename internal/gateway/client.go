// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"syscall"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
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
	return &http.Client{
		Transport: &http.Transport{Proxy: nil, DialContext: dialer.DialContext,
			TLSHandshakeTimeout: 5 * time.Second, MaxResponseHeaderBytes: 32 << 10,
			DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       callTimeout,
	}
}

// Each call owns a fresh MCP session. IDs and credentials never enter a
// shared pool. There is no replay, including after a session HTTP 404.
type session struct {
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
	result, err := readRPC(resp.Body, media == "text/event-stream", s.serial, s.token)
	if s.ctx.Err() != nil || !clock.Now().Before(s.end) {
		return nil, errNetwork
	}
	return result, err
}

func (s *session) read(m Module, op Operation, args map[string]any) (map[string]any, error) {
	defer s.close()
	init, err := s.post("initialize", map[string]any{
		"protocolVersion": protocol, "capabilities": struct{}{},
		"clientInfo": map[string]string{"name": "evo", "version": s.version},
	})
	if err != nil {
		return nil, err
	}
	if stringField(init["protocolVersion"]) != protocol || asObject(asObject(init["capabilities"])["tools"]) == nil {
		return nil, errProvider
	}
	if _, err := s.post("notifications/initialized", nil); err != nil {
		return nil, err
	}
	if err := s.discover(m.Tools, op.UpstreamName); err != nil {
		return nil, err
	}
	result, err := s.post("tools/call", map[string]any{"name": op.UpstreamName, "arguments": args})
	if err != nil {
		return nil, err
	}
	return op.projectResult(args, result)
}
