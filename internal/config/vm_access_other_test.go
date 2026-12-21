// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build !unix

package config

import (
	"errors"
	"os"
	"testing"

	clierr "github.com/shatim-ops/evo-cli/internal/errors"
)

func TestVMAccessUnsupportedPlatform(t *testing.T) {
	root := t.TempDir()
	t.Setenv(EnvConfigDir, root)
	_, err := CreateVMAccess("generated")
	for _, got := range []error{CheckVMAccess(), err} {
		var e *clierr.CLIError
		if !errors.As(got, &e) || e.Code != clierr.CodeConfigInvalid {
			t.Fatal("expected a local configuration refusal")
		}
	}
	left, err := os.ReadDir(root)
	if err != nil || len(left) != 0 {
		t.Fatal("access file created without verified owner-only permissions")
	}
}
