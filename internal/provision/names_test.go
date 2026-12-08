// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package provision

import (
	"regexp"
	"strings"
	"testing"
	"time"
)

// Имена диска и floating IP — не длиннее 64 (maxLength в спецификации
// compute): имя ВМ до 63 символов плюс «-boot» или «fip-…-<время>» давали
// 422 при создании.
func TestFitNameAndBootFIPName(t *testing.T) {
	valid := regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9.\-_]*$`)
	long := "evo-" + strings.Repeat("a", 59)
	other := "evo-" + strings.Repeat("a", 58) + "b"
	if got := FitName("web", "-boot"); got != "web-boot" {
		t.Errorf("short name changed: %q", got)
	}
	d1, d2 := FitName(long, "-boot"), FitName(other, "-boot")
	for _, n := range []string{d1, d2} {
		if len(n) > MaxNameLen || !strings.HasSuffix(n, "-boot") || !valid.MatchString(n) {
			t.Errorf("disk name %q (%d)", n, len(n))
		}
	}
	if d1 == d2 {
		t.Errorf("two VMs, one disk name: %q", d1)
	}
	now := time.Unix(1792000000, 0)
	if got := BootFIPName("web", now); !strings.HasPrefix(got, "fip-web-") {
		t.Errorf("short FIP name: %q", got)
	}
	f := BootFIPName(long, now)
	if len(f) > MaxNameLen || !strings.HasPrefix(f, BootFIPPrefix(long)) || !valid.MatchString(f) {
		t.Errorf("FIP name %q (%d), prefix %q", f, len(f), BootFIPPrefix(long))
	}
	if far := BootFIPName(long, time.Unix(1<<35, 0)); len(far) > MaxNameLen {
		t.Errorf("FIP name of a far date: %q (%d)", far, len(far))
	}
	if got := DefaultBootFIPName("web"); got != "fip-web-boot" {
		t.Errorf("DefaultBootFIPName(web) = %q, want fip-web-boot", got)
	}
	if dl := DefaultBootFIPName(long); len(dl) > MaxNameLen || !strings.HasPrefix(dl, BootFIPPrefix(long)) || !valid.MatchString(dl) {
		t.Errorf("DefaultBootFIPName(long) = %q (%d)", dl, len(dl))
	}
}

// Имя FIP ВМ «web-2» — не имя FIP ВМ «web», хотя начинается с «fip-web-».
func TestIsBootFIPOf(t *testing.T) {
	now := time.Unix(1792000000, 0)
	long := "evo-" + strings.Repeat("a", 59)
	for _, tc := range []struct {
		name, vm string
		want     bool
	}{
		{BootFIPName("web", now), "web", true},
		{DefaultBootFIPName("web"), "web", true},
		{NextFIPName(DefaultBootFIPName("web"), 1), "web", true},
		{NextFIPName(DefaultBootFIPName("web"), 2), "web", true},
		{NextFIPName(DefaultBootFIPName("web-2"), 1), "web", false},
		{NextFIPName(DefaultBootFIPName("web"), 1), "web-2", false},
		{NextFIPName(DefaultBootFIPName(long), 1), long, true},
		{DefaultBootFIPName("web-2"), "web", false},
		{DefaultBootFIPName("web"), "web-2", false},
		{DefaultBootFIPName(long), long, true},
		{BootFIPName("web-2", now), "web", false},
		{BootFIPName("web", now), "web-2", false},
		{BootFIPName(long, now), long, true},
		{BootFIPName(long, time.Unix(1<<35, 0)), long, true},
		{"fip-web-", "web", false},
		{"fip-web-ABC", "web", false},
		{"fip-web-12345678", "web", false},
		{"fip-web", "web", false},
	} {
		if got := IsBootFIPOf(tc.name, tc.vm); got != tc.want {
			t.Errorf("IsBootFIPOf(%q, %q) = %v", tc.name, tc.vm, got)
		}
	}
}

func TestNextFIPNameAndIsEvoFIPOf(t *testing.T) {
	valid := regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9.\-_]*$`)
	long := "evo-" + strings.Repeat("a", 59)
	otherLong := "evo-" + strings.Repeat("a", 58) + "b"

	for _, vm := range []string{"web", "web-2", "my-boot", "web-fip", long} {
		bootBase := DefaultBootFIPName(vm)
		boot1 := NextFIPName(bootBase, 1)
		boot2 := NextFIPName(bootBase, 2)
		if boot1 == bootBase || boot2 == boot1 || boot2 == bootBase {
			t.Fatalf("boot variants for %q not distinct: %q, %q, %q", vm, bootBase, boot1, boot2)
		}
		for _, n := range []string{boot1, boot2} {
			if len(n) > MaxNameLen || !valid.MatchString(n) {
				t.Errorf("invalid boot variant %q (len %d)", n, len(n))
			}
			if !IsBootFIPOf(n, vm) || !IsEvoFIPOf(n, "", vm) {
				t.Errorf("boot variant %q not recognized for VM %q", n, vm)
			}
		}

		planBase := FitName(vm, "-fip")
		plan1 := NextFIPName(planBase, 1)
		plan2 := NextFIPName(planBase, 2)
		if plan1 == planBase || plan2 == plan1 || plan2 == planBase {
			t.Fatalf("plan variants for %q not distinct: %q, %q, %q", vm, planBase, plan1, plan2)
		}
		for _, n := range []string{plan1, plan2} {
			if len(n) > MaxNameLen || !valid.MatchString(n) {
				t.Errorf("invalid plan variant %q (len %d)", n, len(n))
			}
			if !IsEvoFIPOf(n, "", vm) {
				t.Errorf("plan variant %q not recognized by IsEvoFIPOf for VM %q", n, vm)
			}
		}
	}

	vmID := "0000a1a1-0000-4000-8000-000000000001"
	id1 := NextFIPName("fip-"+vmID, 1)
	if id1 == "fip-"+vmID || !IsEvoFIPOf(id1, vmID, "") {
		t.Errorf("vmID variant %q not recognized by IsEvoFIPOf", id1)
	}

	for _, tc := range []struct {
		fip, vmID, vmName string
		want              bool
	}{
		{NextFIPName(FitName("web-2", "-fip"), 1), "", "web", false},
		{NextFIPName(FitName("web", "-fip"), 1), "", "web-2", false},
		{FitName("web-fip", "-fip"), "", "web", false},
		{NextFIPName(FitName(otherLong, "-fip"), 1), "", long, false},
		{NextFIPName(DefaultBootFIPName(otherLong), 1), "", long, false},
		{"web-fip-0", "", "web", false},
		{"web-fip-01", "", "web", false},
		{"web-fip-prod", "", "web", false},
		{"my-static-ip", vmID, "web", false},
		{id1, "0000a1a1-0000-4000-8000-000000000002", "", false},
	} {
		if got := IsEvoFIPOf(tc.fip, tc.vmID, tc.vmName); got != tc.want {
			t.Errorf("IsEvoFIPOf(%q, %q, %q) = %v, want %v", tc.fip, tc.vmID, tc.vmName, got, tc.want)
		}
	}
}
