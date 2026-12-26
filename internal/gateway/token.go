// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/shatim-ops/evo-cli/internal/auth"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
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
// available. Only the returned source may contact IAM. Never retain it
// across preview, confirmation and dispatch.
type ProfileResolver func() (ProfileTokenSource, error)

type profileSource interface {
	TokenSource
	localProfile() (ProfileTokenSource, error)
}

func (s ProfileResolver) localProfile() (ProfileTokenSource, error) {
	if s == nil {
		return nil, errToken
	}
	source, err := s()
	if err != nil {
		return nil, profileTokenError(err)
	}
	return source.localProfile()
}

func (s ProfileResolver) Token(ctx context.Context, ref string) (string, error) {
	source, err := s.localProfile()
	if err != nil {
		return "", err
	}
	return source.Token(ctx, ref)
}

// ProfileTokenSource gets only the access token. A manifest cannot choose
// a profile, credential or environment variable for this source.
type ProfileTokenSource func(context.Context) (auth.Token, error)

func (s ProfileTokenSource) localProfile() (ProfileTokenSource, error) {
	if s == nil {
		return nil, errToken
	}
	return s, nil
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
