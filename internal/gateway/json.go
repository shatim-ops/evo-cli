// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/shatim-ops/evo-cli/internal/i18n"
)

var (
	errSize = i18n.Err("empty or oversized gateway document", "пустой или слишком большой документ шлюза")
	errJSON = i18n.Err("invalid or ambiguous gateway JSON", "некорректный или неоднозначный JSON шлюза")
)

// Read once, including a possible overflow byte. No reader error (which
// might include input data) is forwarded to the operator.
func readDocument(r io.Reader, limit int64) ([]byte, error) {
	if r == nil || limit <= 0 {
		return nil, errSize
	}
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil || len(b) == 0 || int64(len(b)) > limit {
		return nil, errSize
	}
	return b, nil
}

func invisible(r rune) bool {
	return r == utf8.RuneError || r == '\u2800' || unicode.IsControl(r) ||
		unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp, unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector)
}

// Only free-form provider values may contain formatting controls. Preserve
// the object but make the exact control visible, including in terminal text.
func visibleText(s string) string {
	var out strings.Builder
	for _, r := range s {
		switch {
		case r == '\n':
			out.WriteString(`\n`)
		case r == '\r':
			out.WriteString(`\r`)
		case r == '\t':
			out.WriteString(`\t`)
		case !invisible(r):
			out.WriteRune(r)
		case r <= 0xffff:
			fmt.Fprintf(&out, `\u%04x`, r)
		default:
			fmt.Fprintf(&out, `\U%08x`, r)
		}
	}
	return out.String()
}

func safeText(s string) bool {
	if !utf8.ValidString(s) || strings.TrimSpace(s) == "" {
		return false
	}
	for _, r := range s {
		// encoding/json replaces lone UTF-16 surrogates with RuneError.
		if invisible(r) {
			return false
		}
	}
	return true
}

func bounded(s string, chars, octets int) bool {
	return len(s) <= octets && utf8.RuneCountInString(s) <= chars && safeText(s)
}

// encoding/json alone folds field names, accepts null and overwrites
// duplicate keys. Check decoded tokens before binding the same bytes.
// Only tagged structs, slices and flat maps of scalar values are used here.
func decode[T any](b []byte, dst *T) error {
	if !utf8.Valid(b) {
		return errJSON
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	if !checkValue(dec, reflect.TypeFor[T]()) {
		return errJSON
	}
	if _, err := dec.Token(); err != io.EOF {
		return errJSON
	}
	dec = json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	if dec.Decode(dst) != nil {
		return errJSON
	}
	return nil
}

func checkValue(dec *json.Decoder, typ reflect.Type) bool {
	// Index entries are checked separately, after authentication and version selection.
	if typ == reflect.TypeFor[json.RawMessage]() {
		var raw json.RawMessage
		return dec.Decode(&raw) == nil
	}
	tok, err := dec.Token()
	if err != nil || tok == nil {
		return false
	}
	if typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	switch tok {
	case json.Delim('{'):
		if typ.Kind() == reflect.Interface {
			typ = reflect.TypeFor[map[string]any]()
		}
		if typ.Kind() != reflect.Struct && typ.Kind() != reflect.Map {
			return false
		}
		seen := map[string]bool{}
		var kind string
		for dec.More() {
			token, err := dec.Token()
			k, ok := token.(string)
			if err != nil || !ok || !safeText(k) || seen[k] {
				return false
			}
			seen[k] = true
			var child reflect.Type
			if typ.Kind() == reflect.Map {
				child = typ.Elem()
			} else {
				for i := range typ.NumField() {
					f := typ.Field(i)
					name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
					if name == k {
						child = f.Type
						break
					}
				}
			}
			if typ == reflect.TypeFor[Field]() && k == "type" {
				if dec.Decode(&kind) != nil || !safeText(kind) {
					return false
				}
				continue
			}
			if child == nil || !checkValue(dec, child) {
				return false
			}
		}
		// Do not let an explicit zero look like an omitted property.
		if typ == reflect.TypeFor[Field]() && kind != "" && kind != "string" && seen["maxLength"] ||
			typ == reflect.TypeFor[Identifier]() && len(seen) == 0 {
			return false
		}
		end, err := dec.Token()
		return err == nil && end == json.Delim('}')
	case json.Delim('['):
		if typ.Kind() == reflect.Interface {
			typ = reflect.TypeFor[[]any]()
		}
		if typ.Kind() != reflect.Slice {
			return false
		}
		for dec.More() {
			if !checkValue(dec, typ.Elem()) {
				return false
			}
		}
		end, err := dec.Token()
		return err == nil && end == json.Delim(']')
	default:
		s, isString := tok.(string)
		// Dynamic object values are checked by Schema.Validate, which
		// distinguishes free text from identifiers and enumerations.
		return !isString || typ.Kind() == reflect.Interface || safeText(s)
	}
}
