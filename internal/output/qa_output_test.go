// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package output

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// Имена и описания ресурсов приходят из облака: ESC-последовательность в
// имени ВМ перекрашивала или стирала терминал, табуляция ломала колонки,
// невалидный UTF-8 уходил в терминал как есть.
func TestTable_SanitizesCells(t *testing.T) {
	var buf bytes.Buffer
	p := NewWithWriter(&buf, ModePlain, false)
	p.Table([]string{"ID", "NAME"}, [][]string{
		{"vm-1", "evil\x1b[2J\x1b[31mname\tx\ry\nz\x07\x9b"},
		{"vm-2", "ok \xff\xfe имя"},
	})
	got := buf.String()
	if clean := SanitizeCell("до\x1b[38;5;160mимя\x1b[0m\u009b?25l после [31m"); clean != "доимя после [31m" {
		t.Errorf("CSI: %q", clean)
	}
	for _, bad := range []string{"[31m", "[2J", "\x1b", "\r", "\x07", "\t", "\xff", "\u009b"} {
		if strings.Contains(got, bad) {
			t.Errorf("table output contains %q:\n%q", bad, got)
		}
	}
	lines := strings.Split(strings.TrimSuffix(got, "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("a cell broke the table into %d lines:\n%s", len(lines), got)
	}
	if !strings.Contains(got, "имя") || !strings.Contains(got, "name") {
		t.Errorf("printable text lost:\n%s", got)
	}
	// Цвет заголовков — наш, его санитайзер не трогает.
	buf.Reset()
	NewWithWriter(&buf, ModeText, true).Table([]string{"ID"}, [][]string{{"x"}})
	if !strings.Contains(buf.String(), colorBold) {
		t.Errorf("header color lost: %q", buf.String())
	}
}

func TestSanitizeTerminalText(t *testing.T) {
	const controls = "[31m\x1b[31mred\u009b0m\x1b]0;title\x07\nend\x1b["
	// Diagnostic cells still mark stray controls, including partial CSI.
	if got := SanitizeCell(controls); got != "[31mred?]0;title? end?[" {
		t.Errorf("diagnostic cell: %q", got)
	}
	for _, tc := range []struct{ input, want string }{
		{controls, "[31mred end"},
		{"\x1b]8;;https://evil\x1b\\ссылка\x1b]8;;\x1b\\!", "ссылка!"},
		{"до\u009d0;title\u009cпосле\u009b31", "допосле"},
		{"a\x1b]0;cut\rb\x1b]0;cut\nc\x1b]0;cut\u2028d\x1b]0;cut\u2029e", "a b c d e"},
		{"[31m\x1b\t\x07\u202e\x00\xff", "[31m ???\ufffd"},
	} {
		if got := SanitizeTerminalText(tc.input); got != tc.want {
			t.Errorf("SanitizeTerminalText(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}
}

// С --json предупреждения не пропадают и не ломают stderr: строка JSON
// {"warning": "..."}. Раньше Warning в режиме JSON молчал — «Could not open
// ports …» и «VM … left running» после deploy --json терялись.
func TestWarning_JSON(t *testing.T) {
	var out, errOut bytes.Buffer
	p := NewWithWriters(&out, &errOut, ModeJSON, false)
	p.Warning("ports 80 not opened")
	if out.Len() != 0 {
		t.Errorf("stdout: %q", out.String())
	}
	var w struct {
		Warning   string   `json:"warning"`
		Untrusted []string `json:"_untrusted"`
	}
	if err := json.Unmarshal(errOut.Bytes(), &w); err != nil || w.Warning != "ports 80 not opened" || len(w.Untrusted) != 1 || w.Untrusted[0] != "warning" {
		t.Errorf("stderr %q: %v", errOut.String(), err)
	}
}

// NO_COLOR по no-color.org: отключает цвет, когда задан и не пуст.
func TestColorAllowed_EmptyNoColorKeepsColor(t *testing.T) {
	t.Setenv("TERM", "xterm")
	t.Setenv("NO_COLOR", "")
	if !colorAllowed(false) {
		t.Error("NO_COLOR= (empty) disabled color")
	}
	t.Setenv("NO_COLOR", "0")
	if colorAllowed(false) {
		t.Error("NO_COLOR=0 must disable color")
	}
}

// Error color is decided by stderr rather than stdout:
// running "evo ... 2>err.log" in a terminal used to write ANSI codes to the file.
func TestNew_ErrorColorFollowsStderr(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "xterm")
	f, err := os.CreateTemp(t.TempDir(), "stderr")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	old := os.Stderr
	os.Stderr = f
	p := New(false, false)
	os.Stderr = old
	if p.errColor {
		t.Error("stderr is a file: no color for errors")
	}
	p.Errorf("boom")
	data, _ := os.ReadFile(f.Name())
	if strings.Contains(string(data), "\x1b") {
		t.Errorf("ANSI in a redirected stderr: %q", data)
	}
}

// Разделители строки и абзаца (U+2028, U+2029) терминал переносит как
// перевод строки, а форматный символ (U+202E — разворот направления)
// перестраивает видимый текст: в ячейке таблицы и строке карточки их нет —
// тот же класс, что в превью (#1882; Астра, #1950).
func TestTable_SeparatorsAndFormatCharacters(t *testing.T) {
	cell := "a\u2028PROBE\u2029b\u202ec\u200bd"
	got := SanitizeCell(cell)
	if strings.ContainsAny(got, "\u2028\u2029\u202e\u200b") {
		t.Errorf("SanitizeCell(%q) = %q keeps a separator or a format character", cell, got)
	}
	if !strings.Contains(got, "PROBE") {
		t.Errorf("printable text lost: %q", got)
	}
	var buf bytes.Buffer
	NewWithWriter(&buf, ModePlain, false).Table([]string{"NAME"}, [][]string{{cell}})
	if out := buf.String(); strings.ContainsAny(out, "\u2028\u2029\u202e") || len(strings.Split(strings.TrimSuffix(out, "\n"), "\n")) != 2 {
		t.Errorf("the table keeps a separator or a format character:\n%q", out)
	}
}
