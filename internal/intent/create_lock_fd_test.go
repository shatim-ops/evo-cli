// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build darwin || linux

package intent

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestCountOpenFDs_TracksOpenDescriptor(t *testing.T) {
	before, ok := countOpenFDs(t)
	if !ok {
		t.Fatalf("countOpenFDs returned ok=false on %s", runtime.GOOS)
	}
	f, err := os.Create(filepath.Join(t.TempDir(), "probe"))
	if err != nil {
		t.Fatal(err)
	}
	during, ok := countOpenFDs(t)
	if !ok {
		_ = f.Close()
		t.Fatalf("countOpenFDs returned ok=false while file open on %s", runtime.GOOS)
	}
	if during <= before {
		_ = f.Close()
		t.Fatalf("countOpenFDs did not detect open file descriptor: before=%d during=%d", before, during)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	after, ok := countOpenFDs(t)
	if !ok || after > before {
		t.Fatalf("countOpenFDs did not return to baseline after close: ok=%v before=%d after=%d", ok, before, after)
	}
}
