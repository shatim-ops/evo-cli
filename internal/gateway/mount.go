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
	"strconv"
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

func (l *slots) available(host string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.availableLocked(host)
}

func (l *slots) availableLocked(host string) bool {
	return l.total < maxCalls && l.hosts[host] < maxProviderCalls
}

func (l *slots) acquire(host string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.availableLocked(host) {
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

var newMount = func(dir, core string, names Namespace, tokens TokenSource) *mount {
	return &mount{catalog: &catalog{dir: dir, core: core, names: names, trust: SystemTrustRoot}, tokens: tokens, client: moduleHTTP(), limits: &processSlots}
}

type mount struct {
	catalog *catalog
	tokens  TokenSource
	client  *http.Client
	limits  *slots
}

// Mount is offline. Only a handler entered after validation and project
// admission can resolve a credential or contact a provider.
func Mount(dir, core string, names Namespace, tokens TokenSource) (Result, []tools.ExternalRead, error) {
	return newMount(dir, core, names, tokens).register()
}

func (m *mount) register() (Result, []tools.ExternalRead, error) {
	snapshot, err := m.catalog.snapshot()
	if err != nil {
		return Result{}, nil, err
	}
	var ops []tools.ExternalOp
	for _, mod := range snapshot.Modules {
		for _, op := range mod.Tools {
			e := mod.Declaration(op)
			if mod.Contract == currentContract {
				e.TokenSource = m.sourceKind()
			}
			if op.Profile == mutationProfile {
				e.CallerFingerprint = func(ctx context.Context) (string, error) {
					return m.fingerprint(ctx, mod)
				}
				e.Plan = func(ctx context.Context, args map[string]any) (map[string]any, error) {
					return m.plan(ctx, mod, op, args)
				}
				e.Send = func(ctx context.Context, args map[string]any, begin func() error) (string, bool) {
					return m.send(ctx, mod, op, args, begin)
				}
			} else {
				e.Handler = func(ctx context.Context, args map[string]any) (string, bool) { return m.call(ctx, mod, op, args) }
			}
			ops = append(ops, e)
		}
	}
	return snapshot, ops, nil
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
			if mod.Contract == currentContract && next.ManifestSHA256 != mod.ManifestSHA256 {
				return Module{}, Result{}, errManifestChanged
			}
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
	if op.Profile == mutationProfile {
		return failure(mod, "", errOperation)
	}
	result, err := m.exchange(parent, mod, op, args, nil, callTimeout, nil)
	if err != nil {
		return failure(mod, result.token, err)
	}
	return moduleAnswer(mod, result.token, result.out)
}

type exchangeResult struct {
	token string
	sent  bool
	out   map[string]any
}

func (mod Module) providerHost() string {
	u, _ := url.Parse(mod.Endpoint)
	host := strings.ToLower(u.Hostname())
	if addr, err := netip.ParseAddr(host); err == nil {
		host = addr.Unmap().String()
	}
	return host
}

// A parentless create has no preflight read. Check only local admission
// here. Availability is a snapshot, never a reservation across consent.
func (m *mount) checkLocal(ctx context.Context, mod Module) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	mod, _, err := m.admitted(mod)
	if err != nil {
		return err
	}
	if !m.limits.available(mod.providerHost()) {
		return errRate
	}
	fp, err := m.fingerprint(ctx, mod)
	if err != nil {
		return err
	}
	return tools.CheckExternalCaller(ctx, fp)
}

func (m *mount) exchange(parent context.Context, mod Module, op Operation, args map[string]any, secrets []string, timeout time.Duration, begin func() error) (exchangeResult, error) {
	var result exchangeResult
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	if err := op.ProviderInputSchema().Validate(args); err != nil {
		return result, errObject
	}
	host := mod.providerHost()
	if !m.limits.acquire(host) {
		return result, errRate
	}
	defer m.limits.release(host)
	current, admission, err := m.admitted(mod)
	if err != nil {
		return result, err
	}
	if ctx.Err() != nil {
		return result, ctx.Err()
	}
	_, profile := m.tokens.(profileSource)
	if profile && !isPlatformHost(current.Endpoint) {
		return result, errProfileHost
	}
	token, err := m.tokens.Token(ctx, current.Auth)
	result.token = token
	if parent.Err() != nil {
		return result, parent.Err()
	}
	if ctx.Err() != nil {
		return result, ctx.Err()
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return result, err
	}
	if ce, ok := err.(*clerrors.CLIError); profile && ok {
		// ProfileTokenSource returns only sanitized errors, local to evo.
		return result, ce
	}
	if _, invalid := checkToken(token); err != nil || invalid != nil {
		return result, errToken
	}
	// The resolver checks the key bound to its IAM provider. For file
	// and env compare the exact bytes selected for this HTTP exchange.
	if !profile {
		if err := tools.CheckExternalCaller(ctx, callerMAC(m.sourceKind(), current.Auth, token)); err != nil {
			return result, err
		}
	}
	started := clock.Now()
	if !admission.validAt(started) {
		return result, errTime
	}
	if op.Profile == mutationProfile {
		if begin == nil {
			return result, errOperation
		}
		if err := begin(); err != nil {
			return result, err
		}
	}
	budget := min(sessionLifetime, admission.ExpiresAt.Sub(started))
	sessionCtx, stop := context.WithTimeout(ctx, budget)
	defer stop()
	s := session{ctx: sessionCtx, client: m.client, endpoint: current.Endpoint, version: m.catalog.core, token: token, end: started.Add(budget)}
	defer s.close()
	if err := s.open(current, op); err != nil {
		if parent.Err() != nil {
			err = parent.Err()
		}
		return result, err
	}
	s.secrets = secrets
	if op.Profile == mutationProfile {
		// A signed catalog can change while discovery is in progress.
		if _, _, err := m.admitted(mod); err != nil {
			return result, err
		}
		result.out, err = s.sendMutation(op, args)
		result.sent = s.sent
	} else {
		result.out, err = s.read(op, args)
	}
	// Cancellation cannot undo a verified success or rejection.
	if canceled := parent.Err(); canceled != nil && (!s.sent || err != nil && !mutationRejected(err)) {
		err = canceled
	}
	if err == nil && reflected(result.out, token, secrets) {
		err = errProvider
	}
	return result, err
}

// Recheck after visibleText escaping, before encoding any response.
func reflected(value any, token string, secrets []string) bool {
	checkScalar := func(s string) bool {
		return token != "" && strings.Contains(s, token) || reflects(s, secrets)
	}
	switch v := value.(type) {
	case string:
		return checkScalar(v)
	case json.Number:
		return checkScalar(v.String())
	case int64:
		return checkScalar(strconv.FormatInt(v, 10))
	case int:
		return checkScalar(strconv.Itoa(v))
	case float64:
		return checkScalar(strconv.FormatFloat(v, 'f', -1, 64))
	case bool:
		return checkScalar(strconv.FormatBool(v))
	case map[string]any:
		for k, child := range v {
			if checkScalar(k) || reflected(child, token, secrets) {
				return true
			}
		}
	case []any:
		for _, child := range v {
			if reflected(child, token, secrets) {
				return true
			}
		}
	}
	return false
}

func moduleAnswer(mod Module, token string, out map[string]any) (string, bool) {
	if _, ok := out["module_answer"].(map[string]any); !ok || reflected(out, token, nil) {
		return failure(mod, token, errProvider)
	}
	data, err := json.Marshal(out)
	if err != nil || token != "" && strings.Contains(string(data), token) {
		return failure(mod, token, errProvider)
	}
	return string(data), false
}

// Never forward provider diagnostics, headers, URLs, token-source errors or
// response fragments. Contact details come only from the signed manifest.
func failure(mod Module, token string, err error) (string, bool) {
	ce := failureError(mod, token, err)
	return failureReply(ce.Code, ce.Message)
}

func failureError(mod Module, token string, err error) *clerrors.CLIError {
	if ce, ok := err.(*clerrors.CLIError); ok {
		return ce
	}
	code := clerrors.CodeAPIError
	why := i18n.T("request failed", "ошибка запроса")
	switch {
	case err == errPageSize || err == errRefused:
		why = err.Error()
	case err == errForbidden:
		code, why = clerrors.CodeAuthFailed, err.Error()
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
	return clerrors.New(code, message, "")
}

func failureReply(code, message string) (string, bool) {
	data, _ := json.Marshal(map[string]string{"error": message, "reason": code})
	return string(data), true
}
