// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package gateway

import (
	"os"
	"testing"
)

func TestA03SystemStore(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "store")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	t.Setenv("EVO_GATEWAY_TRUST_ROOT", f.Name())
	t.Setenv("EVO_MODULES", f.Name())
	if path, err := systemPath(); err != nil || path != "/etc/evo-gateway-trust.json" {
		t.Fatal("system path changed")
	}
	if (checkRootFile(f) == nil) != (os.Geteuid() == 0) {
		t.Fatal("trust store ownership")
	}
	if err := f.Chmod(0666); err != nil {
		t.Fatal(err)
	}
	if checkRootFile(f) == nil || checkTokenFile(f) == nil {
		t.Fatal("world-writable file")
	}
}
