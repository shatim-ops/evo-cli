// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package intent

import (
	"strings"
	"testing"
)

func TestStartTicks(t *testing.T) {
	prefix := "123 (name with ) and\nspaces) S " + strings.Repeat("0 ", 18)
	if ticks, ok := startTicks(prefix + "421 999"); !ok || ticks != 421 {
		t.Fatalf("field 22 = %d, ok = %v", ticks, ok)
	}
	for _, broken := range []string{"123", prefix, prefix + "-1", prefix + "?"} {
		if _, ok := startTicks(broken); ok {
			t.Errorf("accepted incomplete or invalid stat %q", broken)
		}
	}
}
