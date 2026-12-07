// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/i18n"
)

func TestCLI_VPCInterfacesReadOnlyENAndRU(t *testing.T) {
	_, fake := withJSONWorld(t)
	defer i18n.SetLang(i18n.Lang())

	// EN list: shows both attached and free interfaces.
	i18n.SetLang(i18n.EN)
	fake.reset()
	newProcess()
	code, out, errOut := runCLI(t, "", "vpc", "interfaces")
	if code != 0 {
		t.Fatalf("evo vpc interfaces failed: code=%d stderr=%s", code, errOut)
	}
	for _, want := range []string{parityRunningNIC, "api-nic", "192.0.2.7", "203.0.113.10", "api", parityFreeNIC, "spare-nic", "192.0.2.9", "true", "false"} {
		if !strings.Contains(out, want) {
			t.Errorf("EN list missing %q:\n%s", want, out)
		}
	}

	// RU list: Russian headers and да/нет for free/primary.
	i18n.SetLang(i18n.RU)
	fake.reset()
	newProcess()
	code, out, errOut = runCLI(t, "", "vpc", "interfaces")
	if code != 0 {
		t.Fatalf("RU evo vpc interfaces failed: code=%d stderr=%s", code, errOut)
	}
	for _, want := range []string{"Свободен", "ВМ", "Подсеть", "Группы безопасности", "да", "нет", "spare-nic", "api-nic"} {
		if !strings.Contains(out, want) {
			t.Errorf("RU list missing %q:\n%s", want, out)
		}
	}

	// Filter --free returns only the free interface.
	i18n.SetLang(i18n.EN)
	fake.reset()
	newProcess()
	code, out, errOut = runCLI(t, "", "--json", "vpc", "interfaces", "--free")
	if code != 0 {
		t.Fatalf("evo vpc interfaces --free failed: code=%d stderr=%s", code, errOut)
	}
	var filtered map[string]any
	if err := json.Unmarshal([]byte(out), &filtered); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, out)
	}
	rows, _ := filtered["interfaces"].([]any)
	if len(rows) != 1 || rows[0].(map[string]any)["id"] != parityFreeNIC {
		t.Fatalf("--free returned %v, want only %s", rows, parityFreeNIC)
	}

	// Card for free interface: no panic, shows free=true and empty pairs.
	fake.reset()
	newProcess()
	code, out, errOut = runCLI(t, "", "--json", "vpc", "interface-get", parityFreeNIC)
	if code != 0 {
		t.Fatalf("evo vpc interface-get free failed: code=%d stderr=%s", code, errOut)
	}
	var freeCard map[string]any
	if err := json.Unmarshal([]byte(out), &freeCard); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, out)
	}
	if freeCard["free"] != true || freeCard["vm"] != nil {
		t.Fatalf("free card mismatch: %v", freeCard)
	}

	// Missing UUID -> exit 4 (NOT_FOUND).
	fake.reset()
	newProcess()
	code, _, errOut = runCLI(t, "", "vpc", "interface-get", "00000000-0000-4000-8000-000000000999")
	if code != 4 {
		t.Fatalf("missing interface exit=%d, want 4; stderr=%s", code, errOut)
	}

	// Malformed UUID -> exit 1 (USAGE).
	fake.reset()
	newProcess()
	code, _, errOut = runCLI(t, "", "vpc", "interface-get", "not-a-uuid")
	if code != 1 {
		t.Fatalf("malformed interface exit=%d, want 1; stderr=%s", code, errOut)
	}
}
