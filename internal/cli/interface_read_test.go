// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/output"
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

	// Uppercase UUID -> matches existing interface.
	fake.reset()
	newProcess()
	code, out, errOut = runCLI(t, "", "--json", "vpc", "interface-get", strings.ToUpper(parityFreeNIC))
	if code != 0 {
		t.Fatalf("uppercase interface-get failed: code=%d stderr=%s", code, errOut)
	}
	var upperCard map[string]any
	if err := json.Unmarshal([]byte(out), &upperCard); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, out)
	}
	if upperCard["id"] != parityFreeNIC {
		t.Fatalf("uppercase interface-get id = %v, want %s", upperCard["id"], parityFreeNIC)
	}

	// Filtered JSON includes "filters" in "_untrusted".
	fake.reset()
	newProcess()
	code, out, errOut = runCLI(t, "", "--json", "vpc", "interfaces", "--security-group-id", "00000000-0000-0000-0000-0000000000c1")
	if code != 0 {
		t.Fatalf("evo vpc interfaces --security-group-id failed: code=%d stderr=%s", code, errOut)
	}
	var sgFiltered map[string]any
	if err := json.Unmarshal([]byte(out), &sgFiltered); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, out)
	}
	untrusted, _ := sgFiltered["_untrusted"].([]any)
	if !slices.Contains(untrusted, any("filters")) || !slices.Contains(untrusted, any("interfaces")) {
		t.Fatalf("filtered interfaces _untrusted = %v, want filters and interfaces", untrusted)
	}
}

func TestRenderAnswer_SelectionLineSanitizesHostileFilterCloudNames(t *testing.T) {
	hostileSG := "shared-sg\nFAKE\rLINE\x1b[31m\u202eBIDI\u2028SEP\u200bZW (" + parityAppSG + ")"
	hostileSubnet := "sub\x1b[2J\u2029PARA (" + paritySubnet + ")"
	payload, err := json.Marshal(map[string]any{
		"interfaces": []map[string]any{
			{"id": parityRunningNIC, "name": "api-nic", "state": "created"},
		},
		"filters": map[string]any{
			"security_group_id": hostileSG,
			"subnet_id":         hostileSubnet,
		},
		"count":       1,
		"total":       2,
		"filtered_by": "evo",
		"_untrusted":  []string{"interfaces", "filters"},
	})
	if err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	p := output.NewWithWriter(&buf, output.ModeText, false)
	if err := renderAnswer(p, &buf, string(payload), tableView{Columns: []string{"id", "name", "state"}}); err != nil {
		t.Fatal(err)
	}
	rendered := buf.String()
	if why := unclean(rendered); why != "" {
		t.Fatalf("selection line printed unsanitized cloud text (%s):\n%q", why, rendered)
	}
	firstLine, _, _ := strings.Cut(rendered, "\n")
	if !strings.Contains(firstLine, "security_group_id") || !strings.Contains(firstLine, "subnet_id") || strings.Contains(firstLine, "\x1b") || strings.Contains(firstLine, "\r") {
		t.Fatalf("unexpected selection line: %q", firstLine)
	}
}
