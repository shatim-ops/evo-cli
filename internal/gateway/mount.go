// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"net/url"
	"reflect"
	"strings"
	"sync"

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
var errManifestChanged = i18n.Err("module declaration changed — restart evo mcp", "описание модуля изменилось — перезапустите evo mcp")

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
					read.FieldNotesRU = append(read.FieldNotesRU, field.Name+fieldNoteSeparator+field.Note.RU)
					read.FieldNotesEN = append(read.FieldNotesEN, field.Name+fieldNoteSeparator+field.Note.EN)
				}
			}
			reads = append(reads, read)
		}
	}
	return snapshot, reads, nil
}

// Keep the advertised contract and destination fixed for this registry.
// A new release with unchanged declarations may renew it in place.
func (m *mount) admitted(mod Module) (Module, Result, error) {
	snap, err := m.catalog.snapshot()
	if err != nil {
		if err == errSize {
			err = errCatalog
		}
		return Module{}, Result{}, err
	}
	for _, next := range snap.Modules {
		if next.Module == mod.Module {
			mod.Version = next.Version
			if reflect.DeepEqual(mod.Manifest, next.Manifest) {
				return next, snap, nil
			}
			return Module{}, Result{}, errManifestChanged
		}
	}
	return Module{}, Result{}, errCatalog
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
	current, admission, err := m.admitted(mod)
	if err != nil {
		return failure(mod, "", err)
	}
	if ctx.Err() != nil {
		return failure(mod, "", ctx.Err())
	}
	profile := false
	switch m.tokens.(type) {
	case ProfileTokenSource, *ProfileTokenSource:
		if !isPlatformHost(current.Endpoint) {
			return failure(mod, "", errProfileHost)
		}
		profile = true
	}
	token, err := m.tokens.Token(ctx, current.Auth)
	if parent.Err() != nil {
		return failure(mod, token, parent.Err())
	}
	if ctx.Err() != nil {
		return failure(mod, token, ctx.Err())
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return failure(mod, token, err)
	}
	if ce, ok := err.(*clerrors.CLIError); profile && ok {
		// ProfileTokenSource returns only sanitized errors, local to evo.
		return failureReply(ce.Code, ce.Message)
	}
	if _, invalid := checkToken(token); err != nil || invalid != nil {
		return failure(mod, token, errToken)
	}
	started := clock.Now()
	if !admission.validAt(started) {
		return failure(mod, token, errTime)
	}
	budget := min(sessionLifetime, admission.ExpiresAt.Sub(started))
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
	return moduleAnswer(mod, token, out)
}

func moduleAnswer(mod Module, token string, out map[string]any) (string, bool) {
	// ProjectResponse produces a flat string object. Check visibleText's
	// result before JSON escaping can split a reflected token.
	answer, ok := out["module_answer"].(map[string]any)
	if !ok {
		return failure(mod, token, errProvider)
	}
	for _, v := range answer {
		if value, ok := v.(string); !ok || strings.Contains(value, token) {
			return failure(mod, token, errProvider)
		}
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
	why := i18n.T("request failed", "ошибка запроса")
	switch {
	case err == errUnauthorized:
		why = errUnauthorized.Error()
	case err == errAbsent:
		code, why = clerrors.CodeNotFound, i18n.T("object not found or hidden", "объект не найден или скрыт")
	case err == errNetwork || errors.Is(err, context.DeadlineExceeded):
		code, why = clerrors.CodeAPIUnreachable, i18n.T("unreachable", "недоступен")
	case errors.Is(err, context.Canceled):
		code, why = clerrors.ReasonInterrupted, i18n.T("interrupted", "вызов прерван")
	case err == errRate:
		code, why = clerrors.CodeAPIRateLimited, i18n.T("request limit reached", "достигнут лимит вызовов")
	case err == errProfileHost || err == errManifestChanged || err == errToken || err == errRoot || err == errTime || err == errRollback || err == errDirectory ||
		err == errCatalog || err == errSignature || err == errIndex || err == errCore:
		code, why = clerrors.CodeConfigInvalid, err.Error()
	}
	message := why + " (" + mod.Module + ")"
	if code != clerrors.CodeConfigInvalid {
		// The contact labels are the literal keys in the signed manifest.
		message = i18n.Tf("External module — %s (%s, owner %s, on_call %s)",
			"Внешний модуль — %s (%s, owner %s, on_call %s)", why, mod.Module, mod.Owner, mod.OnCall)
	}
	if token != "" && strings.Contains(message, token) {
		message = why
	}
	return failureReply(code, message)
}

func failureReply(code, message string) (string, bool) {
	data, _ := json.Marshal(map[string]string{"error": message, "reason": code})
	return string(data), true
}
