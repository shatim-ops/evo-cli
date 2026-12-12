// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package provision

import (
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

func legacyBootFIP(vmName string, t time.Time) string {
	return BootFIPPrefix(vmName) + strconv.FormatInt(t.Unix(), 36)
}

// Имена диска и floating IP — не длиннее 64 (maxLength в спецификации
// compute): имя ВМ до 63 символов плюс «-boot» или «fip-…-<штамп>» давали
// 422 при создании.
func TestFitNameAndDefaultBootFIPName(t *testing.T) {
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
	if got := DefaultBootFIPName("web"); got != "fip-web-boot" {
		t.Errorf("DefaultBootFIPName(web) = %q, want fip-web-boot", got)
	}
	if dl := DefaultBootFIPName(long); len(dl) > MaxNameLen || !strings.HasPrefix(dl, BootFIPPrefix(long)) || !valid.MatchString(dl) {
		t.Errorf("DefaultBootFIPName(long) = %q (%d)", dl, len(dl))
	}
	if far := legacyBootFIP(long, time.Unix(1<<35, 0)); len(far) > MaxNameLen || !valid.MatchString(far) {
		t.Errorf("legacy FIP name of a far date: %q (%d)", far, len(far))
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
		{legacyBootFIP("web", now), "web", true},
		{DefaultBootFIPName("web"), "web", true},
		{NextFIPName(DefaultBootFIPName("web"), 1), "web", true},
		{NextFIPName(DefaultBootFIPName("web"), 2), "web", true},
		{NextFIPName(DefaultBootFIPName("web-2"), 1), "web", false},
		{NextFIPName(DefaultBootFIPName("web"), 1), "web-2", false},
		{NextFIPName(DefaultBootFIPName(long), 1), long, true},
		{DefaultBootFIPName("web-2"), "web", false},
		{DefaultBootFIPName("web"), "web-2", false},
		{DefaultBootFIPName(long), long, true},
		{legacyBootFIP("web-2", now), "web", false},
		{legacyBootFIP("web", now), "web-2", false},
		{legacyBootFIP(long, now), long, true},
		{legacyBootFIP(long, time.Unix(1<<35, 0)), long, true},
		{"fip-web-", "web", false},
		{"fip-web-ABC", "web", false},
		{"fip-web-12345678", "web", false},
		{"fip-web", "web", false},
		// Short user suffixes must not be treated as boot FIPs.
		{"fip-web-r1", "web", false},
		{"fip-web-1", "web", false},
		{"fip-web-prod", "web", false},
		{"fip-web-test", "web", false},
		{"fip-web-012345", "web", false},
		{"fip-web-boot0", "web", false},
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

	if got := NextFIPName(DefaultBootFIPName("web"), 1); got != "fip-web-boot1" {
		t.Errorf("NextFIPName(fip-web-boot, 1) = %q, want fip-web-boot1", got)
	}
	if got := NextFIPName(FitName("web", "-fip"), 1); got != "web-fip-r1" {
		t.Errorf("NextFIPName(web-fip, 1) = %q, want web-fip-r1", got)
	}
	if got := NextFIPName(FitName("web", "-fip"), 2); got != "web-fip-r2" {
		t.Errorf("NextFIPName(web-fip, 2) = %q, want web-fip-r2", got)
	}

	for _, vm := range []string{"web", "web-2", "my-boot", "web-fip", "app-r", long} {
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
			// Numbered -r<n> fallbacks must not be matched by name alone so
			// user-reserved IPs with that suffix are kept by default.
			if IsEvoFIPOf(n, "", vm) {
				t.Errorf("plan variant %q must not be matched by IsEvoFIPOf by name alone for VM %q", n, vm)
			}
		}
		if !IsEvoFIPOf(planBase, "", vm) {
			t.Errorf("canonical plan base %q not recognized by IsEvoFIPOf for VM %q", planBase, vm)
		}
	}

	vmID := "0000a1a1-0000-4000-8000-000000000001"
	if !IsEvoFIPOf("fip-"+vmID, vmID, "") {
		t.Errorf("canonical vmID base fip-%s not recognized by IsEvoFIPOf", vmID)
	}
	id1 := NextFIPName("fip-"+vmID, 1)
	if id1 != "fip-"+vmID+"-r1" {
		t.Errorf("NextFIPName(fip-%s, 1) = %q, want fip-%s-r1", vmID, id1, vmID)
	}
	if IsEvoFIPOf(id1, vmID, "") {
		t.Errorf("vmID -r1 variant %q must not be matched by IsEvoFIPOf by name alone", id1)
	}

	for _, tc := range []struct {
		fip, vmID, vmName string
		want              bool
	}{
		{FitName("web", "-fip"), "", "web", true},
		{FitName(long, "-fip"), "", long, true},
		{"fip-" + vmID, vmID, "", true},
		{DefaultBootFIPName("web"), "", "web", true},
		{NextFIPName(DefaultBootFIPName("web"), 1), "", "web", true},
		// Новые -r<n> имена не признаются адресами evo по одному совпадению имени.
		{NextFIPName(FitName("web", "-fip"), 1), "", "web", false},
		{NextFIPName(FitName("web", "-fip"), 2), "", "web", false},
		{NextFIPName(FitName("web", "-fip"), 9999999), "", "web", false},
		{NextFIPName(FitName(long, "-fip"), 1), "", long, false},
		{NextFIPName(FitName(long, "-fip"), 2), "", long, false},
		{NextFIPName(FitName("web-2", "-fip"), 1), "", "web", false},
		{NextFIPName(FitName("web", "-fip"), 1), "", "web-2", false},
		{FitName("web-fip", "-fip"), "", "web", false},
		{NextFIPName(FitName(otherLong, "-fip"), 1), "", long, false},
		{NextFIPName(DefaultBootFIPName(otherLong), 1), "", long, false},
		// Пользовательские адреса с десятичным суффиксом не принадлежат evo.
		{"web-fip-1", "", "web", false},
		{"web-fip-443", "", "web", false},
		{"web-fip-2026", "", "web", false},
		{"fip-" + vmID + "-1", vmID, "", false},
		{"app-r-fip-1", "", "app-r", false},
		// Неверные форматы -r<n>.
		{"web-fip-r", "", "web", false},
		{"web-fip-r0", "", "web", false},
		{"web-fip-r01", "", "web", false},
		{"web-fip-r12345678", "", "web", false},
		{"web-fip-r1a", "", "web", false},
		{"web-fip-R1", "", "web", false},
		{"web-fip-0", "", "web", false},
		{"web-fip-01", "", "web", false},
		{"web-fip-prod", "", "web", false},
		{"my-static-ip", vmID, "web", false},
		{"fip-web-r1", vmID, "web", false},
		{"fip-web-prod", vmID, "web", false},
		{id1, "0000a1a1-0000-4000-8000-000000000002", "", false},
	} {
		if got := IsEvoFIPOf(tc.fip, tc.vmID, tc.vmName); got != tc.want {
			t.Errorf("IsEvoFIPOf(%q, %q, %q) = %v, want %v", tc.fip, tc.vmID, tc.vmName, got, tc.want)
		}
	}
}
