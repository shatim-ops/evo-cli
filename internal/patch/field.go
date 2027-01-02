// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

// Package patch distinguishes omitted fields, new values and explicit clears.
package patch

import (
	"encoding/json"

	"github.com/shatim-ops/evo-cli/internal/i18n"
)

type FieldState uint8

const (
	StateKeep FieldState = iota
	StateSet
	StateClear
)

// Field's zero value keeps the current value, including for non-pointer fields.
type Field[T any] struct {
	state FieldState
	value T
}

func Set[T any](v T) Field[T] { return Field[T]{state: StateSet, value: v} }
func Clear[T any]() Field[T]  { return Field[T]{state: StateClear} }

func (f Field[T]) State() FieldState { return f.state }
func (f Field[T]) IsKeep() bool      { return f.state == StateKeep }
func (f Field[T]) IsSet() bool       { return f.state == StateSet }
func (f Field[T]) IsClear() bool     { return f.state == StateClear }
func (f Field[T]) Value() (T, bool)  { return f.value, f.IsSet() }

// Apply resolves a field for a full PUT using the endpoint's clear value.
func (f Field[T]) Apply(current, clearValue T) T {
	switch f.state {
	case StateSet:
		return f.value
	case StateClear:
		return clearValue
	default:
		return current
	}
}

// MergeMap adds only requested fields to a PATCH body. The endpoint may
// require a different clear value for each field (e.g. "" or an empty list).
func (f Field[T]) MergeMap(body map[string]any, name string, clearValue T) {
	switch f.state {
	case StateSet:
		body[name] = f.value
	case StateClear:
		body[name] = clearValue
	}
}

var errKeepCannotMarshal = i18n.Err(
	"Cannot encode an unchanged field. Omit it or use its current value.",
	"Нельзя кодировать неизменённое поле. Пропустите его или подставьте текущее значение.")

// MarshalJSON must also run for non-addressable struct fields. A JSON
// marshaler cannot omit the surrounding key, so Keep must fail here.
func (f Field[T]) MarshalJSON() ([]byte, error) {
	switch f.state {
	case StateSet:
		return json.Marshal(f.value)
	case StateClear:
		return []byte("null"), nil
	default:
		return nil, errKeepCannotMarshal
	}
}
