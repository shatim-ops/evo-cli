// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build windows

package tools

import (
	"os"
	"os/exec"
	"testing"
)

func TestD119_StateBoundaryJunctionRejected(t *testing.T) {
	verifyStateBoundaryLinkRejected(t, func(t *testing.T, target, link string) {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), "cmd", "/c", "mklink", "/J", link, target).CombinedOutput()
		if err != nil {
			t.Fatalf("mklink /J %s %s: %v (%s)", link, target, err, string(out))
		}
		t.Cleanup(func() { _ = os.Remove(link) })
	})
}
