// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package tools

import (
	"os"
	"testing"
)

func TestD119_StateBoundarySymlinkRejected(t *testing.T) {
	verifyStateBoundaryLinkRejected(t, func(t *testing.T, target, link string) {
		t.Helper()
		if err := os.Symlink(target, link); err != nil {
			t.Fatalf("os.Symlink(%s, %s): %v", target, link, err)
		}
	})
}
