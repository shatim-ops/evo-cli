// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/shatim-ops/evo-cli/internal/auth"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
)

const maxTokenBytes = 8192

var errToken = i18n.Err("module token unavailable or unsafe", "токен модуля недоступен или небезопасен")

// TokenSource resolves a verified reference for one call. It is not a
// dependency of admission, schema generation or argument validation.
type TokenSource interface {
	Token(context.Context, string) (string, error)
}

var errProfileHost = i18n.Err("profile token is restricted to *.cloud.ru module hosts", "токен профиля передаётся только на хосты модулей *.cloud.ru")

// ProfileResolver reads local settings and checks that credentials are
// available. The fingerprint and token provider must describe the same
// snapshot. Only the returned source may contact IAM. Never retain it
// across preview, confirmation and dispatch.
type ProfileResolver func() (ProfileTokenSource, string, error)

var callerKey = sync.OnceValue(func() []byte {
	key := make([]byte, 32)
	rand.Read(key)
	return key
})

func callerMAC(kind, ref, value string) string {
	h := hmac.New(sha256.New, callerKey())
	h.Write([]byte(kind + "\x00" + ref + "\x00"))
	h.Write([]byte(value))
	return string(h.Sum(nil))
}

// ProfileFingerprint binds the local credentials, independent of IAM refresh.
func ProfileFingerprint(sa, keyID, secret string) string {
	return callerMAC("profile", sa, intent.KeyAuthDigest(keyID, secret))
}

func (m *mount) sourceKind() string {
	if m.embedded != nil {
		return "profile"
	}
	switch m.tokens.(type) {
	case profileSource:
		return "profile"
	case FileTokenSource, *FileTokenSource:
		return "file"
	default:
		return "env"
	}
}

// Resolve only the local credential. No IAM request or reusable bearer
// escapes into the planner, including for a create without a preflight.
func (m *mount) fingerprint(ctx context.Context, mod Module) (string, error) {
	tokens, _ := m.credentials(ctx)
	if source, ok := tokens.(profileSource); ok {
		if !isPlatformHost(mod.Endpoint) {
			return "", failureError(mod, "", errProfileHost)
		}
		_, fp, err := source.localProfile()
		if err != nil {
			return "", failureError(mod, "", err)
		}
		if fp == "" {
			return "", failureError(mod, "", errToken)
		}
		return fp, nil
	}
	token, err := tokens.Token(ctx, mod.Auth)
	if _, invalid := checkToken(token); err != nil || invalid != nil {
		return "", failureError(mod, "", errToken)
	}
	return callerMAC(m.sourceKind(), mod.Auth, token), nil
}

type profileSource interface {
	TokenSource
	localProfile() (ProfileTokenSource, string, error)
}

func (s ProfileResolver) localProfile() (ProfileTokenSource, string, error) {
	if s == nil {
		return nil, "", errToken
	}
	source, fp, err := s()
	if err != nil {
		return nil, "", profileTokenError(err)
	}
	if source == nil || fp == "" {
		return nil, "", errToken
	}
	return source, fp, nil
}

func (s ProfileResolver) Token(ctx context.Context, ref string) (string, error) {
	source, fp, err := s.localProfile()
	if err != nil {
		return "", err
	}
	if err := CheckExternalCaller(ctx, fp); err != nil {
		return "", err
	}
	return source.Token(ctx, ref)
}

// ProfileTokenSource gets only the access token. A manifest cannot choose
// a profile, credential or environment variable for this source.
type ProfileTokenSource func(context.Context) (auth.Token, error)

// A bare provider supports reads only. Mutation consent requires a resolver.
func (s ProfileTokenSource) localProfile() (ProfileTokenSource, string, error) {
	if s == nil {
		return nil, "", errToken
	}
	return s, "", nil
}

func (s ProfileTokenSource) Token(ctx context.Context, _ string) (string, error) {
	tok, err := s(ctx)
	if err != nil {
		return "", profileTokenError(err)
	}
	return checkToken(tok.Value)
}

// Keep only known reason codes. The original error, hint and details may
// contain local paths or IAM diagnostics and must not reach a module answer.
func profileTokenError(err error) *clerrors.CLIError {
	code := clerrors.CodeConfigInvalid
	var ce *clerrors.CLIError
	if errors.As(err, &ce) {
		code = ce.Code
	}
	var message string
	switch code {
	case clerrors.CodeAPIError:
		message = i18n.T("IAM temporarily unavailable", "IAM временно недоступен")
	case clerrors.CodeAPIRateLimited:
		message = i18n.T("IAM rate limited", "превышен лимит запросов к IAM")
	case clerrors.CodeAPIUnreachable:
		message = i18n.T("IAM unreachable", "не удалось подключиться к IAM")
	case clerrors.CodeAuthFailed:
		message = i18n.T("IAM rejected profile credentials", "IAM отклонил учётные данные профиля")
	default:
		if code != clerrors.CodeAuthRequired {
			code = clerrors.CodeConfigInvalid
		}
		message = i18n.T("cannot get IAM token for active profile — check evo login", "не удалось получить токен IAM активного профиля — проверьте вход через evo login")
	}
	return clerrors.New(code, message, "")
}

// FileTokenSource reads <Dir>/<ref> afresh. Dir is a trusted host setting,
// never a manifest value. Unix files must be owned by the caller
// with mode 0400 or 0600. Rotation can replace the file atomically.
type FileTokenSource struct{ Dir string }

func (s FileTokenSource) Token(ctx context.Context, ref string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if !tokenRef.MatchString(ref) || !filepath.IsAbs(s.Dir) {
		return "", errToken
	}
	dir, err := openDirectory(s.Dir)
	if err != nil {
		return "", errToken
	}
	defer dir.Close()
	b, err := readChild(dir, ref, maxTokenBytes, checkTokenFile)
	if err != nil {
		return "", errToken
	}
	defer clear(b)
	value, crlf := strings.CutSuffix(string(b), "\r\n")
	if !crlf {
		value = strings.TrimSuffix(value, "\n")
	}
	return checkToken(value)
}

// EnvTokenSource is for CI and tests. There is no implicit fallback.
type EnvTokenSource struct{}

func (EnvTokenSource) Token(ctx context.Context, ref string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if !tokenRef.MatchString(ref) {
		return "", errToken
	}
	return checkToken(os.Getenv(ref))
}

func checkToken(s string) (string, error) {
	if len(s) == 0 || len(s) > maxTokenBytes {
		return "", errToken
	}
	for i := range len(s) {
		if s[i] < 0x21 || s[i] > 0x7e {
			return "", errToken
		}
	}
	return s, nil
}

func (m *mount) credentials(ctx context.Context) (TokenSource, [16]byte) {
	if m.embedded == nil {
		return m.tokens, [16]byte{}
	}
	if m.resolve == nil {
		return ProfileResolver(nil), [16]byte{}
	}
	return m.resolve(ctx)
}

// ExternalOp is verified by the module loader. Plan only reads the current
// object (nil for a create without a parent). Send owns discovery and must
// open the receipt after local admission, before discovery, and call
// httpretry.NoteWriteStrict immediately before the mutation RPC.
type ExternalOp struct {
	recoveryList                                                 string
	input                                                        *Schema
	IDLists                                                      map[string]string
	DeleteOperation, ListOperation                               string
	Kind, Module, Version, ManifestSHA256, Address, TokenSource  string
	ObjectKind, MutationKind, TargetArg, ProjectProof, ReadAfter string
	Destructive                                                  bool
	Cost, CostSource, EffectsEN, EffectsRU                       string
	NoDeleteReasonEN, NoDeleteReasonRU                           string
	SecretArgs, ObjectArgs                                       []string
	ArgDescriptionsRU                                            map[string]string
	Already                                                      func(map[string]any) string
	CallerFingerprint                                            func(context.Context) (string, error) `json:"-"`
	Plan                                                         func(context.Context, map[string]any) (map[string]any, error)
	Send                                                         func(ctx context.Context, args map[string]any, begin func() error) (string, bool)
	External                                                     bool
	Name, Group, Verb, Title                                     string
	GroupHelpRU, GroupHelpEN                                     string
	DescriptionRU, DescriptionEN                                 string
	FieldNotesRU, FieldNotesEN                                   []string
	IDArgName, IDDescriptionRU                                   string
	InputSchema                                                  map[string]any
	ValidateArgs                                                 func(map[string]any) error
	Handler                                                      func(context.Context, map[string]any) (string, bool)
}

func (e ExternalOp) Keyless() bool { return e.TokenSource == "env" || e.TokenSource == "file" }

// RecoveryRead names the check possible without the provider's reply.
// ReadAfter still names the follow-up with the returned ID on success.
func (e ExternalOp) RecoveryRead() string { return cmp.Or(e.recoveryList, e.ReadAfter) }
