// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/netip"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

const (
	maxCalls         = 16
	maxProviderCalls = 4
)

type slots struct {
	mu    sync.Mutex
	total int
	hosts map[string]int
}

func (l *slots) acquire(host string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.total >= maxCalls || l.hosts[host] >= maxProviderCalls {
		return false
	}
	if l.hosts == nil {
		l.hosts = make(map[string]int)
	}
	l.total++
	l.hosts[host]++
	return true
}

func (l *slots) release(host string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.total--
	l.hosts[host]--
	if l.hosts[host] == 0 {
		delete(l.hosts, host)
	}
}

var processSlots slots

type mount struct {
	catalog *catalog
	tokens  TokenSource
	client  *http.Client
	limits  *slots
}

// Mount is offline. Only a handler entered after validation and project
// admission can resolve a credential or contact a provider.
func Mount(dir, core string, names Namespace, tokens TokenSource) (Result, []tools.ExternalRead, error) {
	m := mount{catalog: &catalog{dir: dir, core: core, names: names, trust: SystemTrustRoot}, tokens: tokens, client: moduleHTTP(), limits: &processSlots}
	return m.register()
}

func (m *mount) register() (Result, []tools.ExternalRead, error) {
	snapshot, err := m.catalog.snapshot()
	if err != nil {
		return Result{}, nil, err
	}
	var reads []tools.ExternalRead
	for _, mod := range snapshot.Modules {
		for _, op := range mod.Tools {
			input := op.UserInputSchema()
			raw, err := json.Marshal(input)
			var schema map[string]any
			if err != nil || json.Unmarshal(raw, &schema) != nil {
				return Result{}, nil, errObject
			}
			read := tools.ExternalRead{
				External: true, Name: op.Name, Group: mod.Group, Verb: op.CLI.Verb, Title: op.Title,
				GroupHelpRU: mod.GroupHelp.RU, GroupHelpEN: mod.GroupHelp.EN,
				DescriptionRU: op.Description.RU, DescriptionEN: op.Description.EN,
				IDArgName: "id", IDDescriptionRU: op.ID.RU, InputSchema: schema,
				ValidateArgs: func(args map[string]any) error {
					if err := input.Validate(args); err != nil {
						return clerrors.New(clerrors.CodeUsage, err.Error(), "")
					}
					return nil
				},
				Handler: func(ctx context.Context, args map[string]any) (string, bool) { return m.call(ctx, mod, op, args) },
			}
			for _, field := range op.Fields {
				if field.Note != nil {
					read.FieldNotesRU = append(read.FieldNotesRU, field.Name+" — "+field.Note.RU)
					read.FieldNotesEN = append(read.FieldNotesEN, field.Name+" — "+field.Note.EN)
				}
			}
			reads = append(reads, read)
		}
	}
	return snapshot, reads, nil
}

// Keep the advertised contract and destination fixed for this registry.
// A new release with unchanged declarations may renew it in place.
func (m *mount) admitted(mod Module) (Module, time.Time, error) {
	snap, err := m.catalog.snapshot()
	if err != nil {
		return Module{}, time.Time{}, err
	}
	for _, next := range snap.Modules {
		if next.Module == mod.Module {
			mod.Version = next.Version
			if reflect.DeepEqual(mod.Manifest, next.Manifest) {
				return next, snap.ExpiresAt, nil
			}
			break
		}
	}
	return Module{}, time.Time{}, errBinding
}

func (m *mount) call(parent context.Context, mod Module, op Operation, args map[string]any) (string, bool) {
	ctx, cancel := context.WithTimeout(parent, callTimeout)
	defer cancel()
	if err := op.ProviderInputSchema().Validate(args); err != nil {
		return failure(mod, "", errObject)
	}
	u, _ := url.Parse(mod.Endpoint)
	host := strings.ToLower(u.Hostname())
	if addr, err := netip.ParseAddr(host); err == nil {
		host = addr.Unmap().String()
	}
	if !m.limits.acquire(host) {
		return failure(mod, "", errRate)
	}
	defer m.limits.release(host)
	current, expires, err := m.admitted(mod)
	if err != nil {
		return failure(mod, "", err)
	}
	if ctx.Err() != nil {
		return failure(mod, "", ctx.Err())
	}
	token, err := m.tokens.Token(ctx, current.Auth)
	if err != nil {
		return failure(mod, "", errToken)
	}
	if _, err := checkToken(token); err != nil {
		return failure(mod, "", errToken)
	}
	if !validUntil(expires) {
		return failure(mod, token, errTime)
	}
	started := clock.Now()
	budget := min(sessionLifetime, expires.Sub(started))
	sessionCtx, stop := context.WithTimeout(ctx, budget)
	defer stop()
	s := session{ctx: sessionCtx, client: m.client, endpoint: current.Endpoint, version: m.catalog.core, token: token, end: started.Add(budget)}
	request := map[string]any{"project_id": args["project_id"], "id": args["id"]}
	out, err := s.read(current, op, request)
	if parent.Err() != nil {
		err = parent.Err()
	}
	if err != nil {
		return failure(mod, token, err)
	}
	data, err := json.Marshal(out)
	if err != nil || strings.Contains(string(data), token) {
		return failure(mod, token, errProvider)
	}
	return string(data), false
}

// Never forward provider diagnostics, headers, URLs, token-source errors or
// response fragments. Contact details come only from the signed manifest.
func failure(mod Module, token string, err error) (string, bool) {
	code := clerrors.CodeAPIError
	why := i18n.T("module request failed", "ошибка запроса к модулю")
	switch err {
	case errAbsent:
		code, why = clerrors.CodeNotFound, i18n.T("object not found or hidden", "объект не найден или скрыт")
	case errNetwork, context.DeadlineExceeded:
		code, why = clerrors.CodeAPIUnreachable, i18n.T("module unreachable", "модуль недоступен")
	case context.Canceled:
		code, why = clerrors.ReasonInterrupted, i18n.T("interrupted", "вызов прерван")
	case errRate:
		code, why = clerrors.CodeAPIRateLimited, i18n.T("module request limit reached", "достигнут лимит вызовов модуля")
	case errToken, errTime, errRollback, errDirectory, errRoot, errCatalog, errSignature:
		why = err.Error()
	}
	message := why + " (" + mod.Module + ", on_call " + mod.OnCall + ")"
	if token != "" && strings.Contains(message, token) {
		message = why
	}
	data, _ := json.Marshal(map[string]string{"error": message, "reason": code})
	return string(data), true
}
