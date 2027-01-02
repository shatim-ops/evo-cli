// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package patch_test

import (
	"os/exec"
	"testing"
)

// Compile the contract in package cli so it can exercise the real command
// constructors without exporting them or installing a production tool.
func TestPatchSurfaces(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "go", "test", "-count=1", "-overlay=testdata/overlay.json", "-run", "^TestPatchContract$", "../cli")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("CLI and MCP contract: %v\n%s", err, out)
	}
}
