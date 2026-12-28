// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bytes"
	"context"
	"crypto/hmac"
	"encoding/json"
	"math"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/secretsent"
)

func WithCaller(ctx context.Context, fp string) context.Context {
	return context.WithValue(ctx, externalCallerKey{}, fp)
}

type externalCallerKey struct{}

// CheckExternalCaller compares the credential selected for the exchange
// with the one bound to consent. Standalone reads have no pin.
func CheckExternalCaller(ctx context.Context, fingerprint string) error {
	if expected, ok := ctx.Value(externalCallerKey{}).(string); ok && !hmac.Equal([]byte(expected), []byte(fingerprint)) {
		return clierrors.New(clierrors.CodeConfirmationRequired, i18n.T("Module credentials changed. Request a new preview.", "Учётные данные модуля изменились. Запросите новое превью."), "")
	}
	return nil
}

// ReservedExternalCLIArg protects root and tools call flags in both
// signed manifests and directly registered operations. Cobra spells
// underscores as hyphens. A file input named args would claim --args-file.
func ReservedExternalCLIArg(name string) bool {
	switch strings.ReplaceAll(name, "-", "_") {
	case "dry_run", "yes", "json", "verbose", "no_color", "help", "version",
		"region", "profile", "wait", "wait_seconds", "modules", "module_token_source", "module_tokens_dir",
		"arg", "args", "args_json", "args_file", "confirm_preview":
		return true
	}
	return false
}

const RefusedField = "_api_refused"

func ExternalRefusal(message string) string {
	data, _ := json.Marshal(map[string]any{"error": message, "reason": clierrors.CodeAPIError, RefusedField: true})
	return string(data)
}

func CheckExternalJSON(raw []byte, secretArgs ...string) error {
	return CheckSource(raw, false, secretArgs)
}
func CheckSource(raw []byte, legacy bool, secretArgs []string) error {
	invalid := clierrors.New(clierrors.CodeUsage, i18n.T("expected a single JSON object with unique arguments", "ожидается один объект JSON без повторяющихся аргументов"), "")
	if len(raw) > 64<<10 || !utf8.Valid(raw) || !json.Valid(raw) {
		return invalid
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	if start, err := d.Token(); err != nil || start != json.Delim('{') {
		return invalid
	}
	seen := map[string]bool{}
	for d.More() {
		k, err := d.Token()
		name, ok := k.(string)
		if err != nil || !ok || seen[name] || (!legacy && (strings.TrimSpace(name) == "" || !externalText(name, false))) {
			return invalid
		}
		seen[name] = true
		var v json.RawMessage
		if d.Decode(&v) != nil {
			return invalid
		}
		if legacy {
			continue
		}
		obj := v[0] == '{'
		if obj && len(v) > 16<<10 {
			return invalid
		}
		check := externalValue{problem: invalid, d: json.NewDecoder(bytes.NewReader(v)), multiline: obj || slices.Contains(secretArgs, name), inObject: obj}
		check.d.UseNumber()
		if err := check.walk(1); err != nil {
			return err
		}
	}
	return nil
}

func externalText(s string, multiline bool) bool {
	if utf8.RuneCountInString(s) > 4096 {
		return false
	}
	for _, r := range s {
		if multiline && (r == '\n' || r == '\t') {
			continue
		}
		if r == utf8.RuneError || r == '\u2800' || unicode.IsControl(r) ||
			unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp, unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector) {
			return false
		}
	}
	return true
}

type externalValue struct {
	d           *json.Decoder
	problem     error
	nodes, keys int
	multiline   bool
	inObject    bool
}

func externalSecretKey(key string) bool {
	if secretsent.HasRoot(key) || secretsent.PairNameSecret("", key, false) {
		return true
	}
	n := secretsent.NormKey(key)
	switch n {
	case "dsn", "pass", "pwd", "auth", "пароль":
		return true
	}
	if strings.Contains(n, "пароль") || strings.HasSuffix(n, "dsn") {
		return true
	}
	words := secretsent.KeyWords(key)
	for len(words) > 1 && isAllASCIIDigits(words[len(words)-1]) {
		words = words[:len(words)-1]
	}
	if len(words) == 0 {
		return false
	}
	if slices.Contains(words, "dsn") {
		return true
	}
	last := strings.TrimRight(words[len(words)-1], "0123456789")
	return last == "dsn" || last == "auth"
}

func isAllASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func (v *externalValue) walk(depth int) error {
	v.nodes++
	x, err := v.d.Token()
	if err != nil || x == nil || v.nodes > 256 {
		return v.problem
	}
	switch token := x.(type) {
	case json.Number:
		if _, err := token.Int64(); err != nil {
			f, err := token.Float64()
			if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
				return v.problem
			}
		}
	case string:
		if !externalText(token, v.multiline) {
			return v.problem
		}
		if v.inObject && secretsent.HasURLUserinfo(token) {
			return clierrors.New(clierrors.CodeUsage, i18n.T("Secret value in object", "Секретное значение в объекте"), "")
		}
	case json.Delim:
		if depth > 4 {
			return v.problem
		}
		seen := map[string]bool{}
		for i := 0; v.d.More(); i++ {
			if token == '{' {
				k, err := v.d.Token()
				key, ok := k.(string)
				v.keys++
				if err != nil || !ok || strings.TrimSpace(key) == "" || v.keys > 64 || seen[key] || !externalText(key, false) {
					return v.problem
				}
				if externalSecretKey(key) {
					return clierrors.New(clierrors.CodeUsage, i18n.Tf("Secret key %q in object", "Секретный ключ %q в объекте", key), "")
				}
				seen[key] = true
			} else if i >= 64 {
				return v.problem
			}
			if err := v.walk(depth + 1); err != nil {
				return err
			}
		}
		if _, err := v.d.Token(); err != nil {
			return v.problem
		}
	}
	return nil
}
