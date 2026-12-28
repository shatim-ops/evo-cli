// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package httpretry

import (
	"context"
	"testing"
	"time"
)

func TestExternalWriteNeedsCounter(t *testing.T) {
	if NoteWriteStrict(t.Context()) == nil {
		t.Fatal("allowed an uncounted write")
	}
	short, cancel := context.WithTimeout(CountWrites(t.Context(), nil), 9*time.Second)
	defer cancel()
	if NoteWriteStrict(short) == nil {
		t.Fatal("sent after discovery exhausted the budget")
	}
	if n, _ := Writes(short); n != 0 {
		t.Fatal("counted a refused write")
	}
	marked := 0
	ctx := CountWrites(t.Context(), func() (bool, error) { marked++; return true, nil })
	if err := NoteWriteStrict(ctx); err != nil {
		t.Fatal(err)
	}
	if n, _ := Writes(ctx); n != 1 || marked != 1 {
		t.Fatalf("counts %d, marks %d", n, marked)
	}
	if NoteWriteStrict(ctx) == nil || NoteWriteStrict(NotAChange(ctx)) == nil {
		t.Fatal("second or uncounted write admitted")
	}
}
