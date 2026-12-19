// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package provision

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// Searching a shorter view of backslash-heavy text must find exactly the
// same keys and escape depths, including in truncated and mixed bodies.
func TestConsoleMatchesEscapedBodies(t *testing.T) {
	for _, n := range []int{0, 1, 2, 3, 7, 31, 127, 255, 511} {
		slash := strings.Repeat(`\`, n)
		q := slash + `"`
		key := q + "VNC_URL" + q + slash + `\n:` + slash + `\t`
		for _, tail := range []string{
			key,
			key + q + "value" + q + "," + q + "vnc_ws" + q + ":",
			key + "{} vnc_ws=plain",
			"vnc_url='plain' " + key,
			key + q + slash + "cut",
		} {
			body := strings.Repeat(`\`, 1024) + "начало " + tail
			want := consolePlain.ReplaceAllString(body, "${1}"+hiddenValue)
			wantLocs := consoleKey.FindAllStringSubmatchIndex(want, -1)
			got, locs := consoleMatches(body)
			if got != want || !reflect.DeepEqual(locs, wantLocs) {
				t.Fatalf("%d backslashes: matched %v, want %v; text equal: %t", n, locs, wantLocs, got == want)
			}
		}
	}
}

func BenchmarkHideConsoleNested(b *testing.B) {
	vm := make(map[string]string)
	body := map[string]any{"vm": vm, "message": "refused"}
	for _, field := range consoleFields {
		vm[field] = "https://console.example/MARK_" + field + "?token=MARK_" + field
		body[field] = vm[field]
	}
	data, _ := json.Marshal(body)
	for range 9 {
		data, _ = json.Marshal(map[string]string{"nested": string(data)})
	}
	b.SetBytes(int64(len(data)))
	for b.Loop() {
		hideConsole(data)
	}
}
