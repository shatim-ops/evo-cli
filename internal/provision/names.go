// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package provision

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)

// MaxNameLen is the longest name of a VM, a disk or a floating IP
// (maxLength 64 in the compute spec: PublicDiskCreateRequest,
// PublicFloatingIpCreateRequest, VmCreateNewDiskItem).
const MaxNameLen = 64

// nameRe is the compute name pattern (PublicVmCreateRequest,
// PublicDiskCreateRequest, PublicNATGatewayCreateRequest, …).
var nameRe = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9.\-_]*$`)

// ValidName refuses a VM, disk, image or gateway name the compute API
// rejects with 422 — before anything billable is made: a boot floating IP
// created first and released after the 422 can stick in error_deleting
// (release QA, C-api 4; register NET-7).
func ValidName(kind, name string) error {
	if len(name) <= MaxNameLen && nameRe.MatchString(name) {
		return nil
	}
	return clierrors.New(clierrors.CodeUsage,
		i18n.Tf("the %s name is not accepted by Cloud.ru: %s", "Cloud.ru не примет имя %s: %s", kind, NameFault(name, MaxNameLen)),
		i18n.Tf("Use 1-%d characters: a Latin letter first, then Latin letters, digits, '.', '-', '_'.",
			"Допустимо 1–%d символов: первая — латинская буква, дальше латинские буквы, цифры, '.', '-', '_'.", MaxNameLen))
}

// NameDefect is what is wrong with name whatever the rule of its resource:
// empty once trimmed, a space or a line break at an end, a control
// character, longer than max characters — in words, never the name
// itself: a value given in the wrong place may be a secret (#2459; the
// owner's rule: the form, without the value). What a person cannot see is
// named, so the refusal still points at it. ok is false for a name with
// none of these.
func NameDefect(name string, max int) (why string, ok bool) {
	trimmed := strings.TrimSpace(name)
	switch {
	case trimmed == "":
		return i18n.T("it is empty", "оно пустое"), true
	case trimmed != name:
		return i18n.T("it starts or ends with a space", "в начале или в конце пробел"), true
	case strings.ContainsFunc(name, unicode.IsControl):
		return i18n.T("it has a control character", "в нём управляющий символ"), true
	case utf8.RuneCountInString(name) > max:
		return i18n.Tf("it is longer than %d characters", "оно длиннее %d символов", max), true
	}
	return "", false
}

// NameFault is NameDefect, or, for a name a stricter rule of its resource
// refuses, that it has a character or a form the rule does not take.
func NameFault(name string, max int) string {
	if why, ok := NameDefect(name, max); ok {
		return why
	}
	return i18n.T("it has a character or a form the rule does not take", "в нём символ или форма, которых правило не допускает")
}

// FitName is base+suffix within MaxNameLen: a long base is cut and gets a
// short hash of itself, so two long names that differ only at the end do
// not become one name. The suffix ("-boot") is kept whole.
func FitName(base, suffix string) string {
	return fitBase(base, len(suffix)) + suffix
}

// fitBase cuts base so that reserve more characters still fit.
func fitBase(base string, reserve int) string {
	if len(base)+reserve <= MaxNameLen {
		return base
	}
	sum := sha256.Sum256([]byte(base))
	h := hex.EncodeToString(sum[:3])
	cut := MaxNameLen - reserve - len(h) - 1
	if cut < 1 {
		cut = 1
	}
	return strings.TrimRight(base[:cut], "-._") + "-" + h
}

// bootFIPStampLen bounds the base-36 Unix time of BootFIPName (7 digits
// last until the year 4400).
const bootFIPStampLen = 7

// BootFIPName is the name of the floating IP made for VM vmName at t:
// BootFIPPrefix(vmName) and the base-36 Unix time, within MaxNameLen.
func BootFIPName(vmName string, t time.Time) string {
	return BootFIPPrefix(vmName) + strconv.FormatInt(t.Unix(), 36)
}

// DefaultBootFIPName is the deterministic name of a boot floating IP made
// for VM vmName: BootFIPPrefix(vmName) + "boot", within MaxNameLen and
// matched by IsBootFIPOf and IsEvoFIPOf.
func DefaultBootFIPName(vmName string) string {
	return BootFIPPrefix(vmName) + "boot"
}

// NextFIPName returns the deterministic n-th fallback name (n >= 1) when
// base is already held by a lost-address receipt.
//
// For a DefaultBootFIPName ("fip-<vm>-boot"), the index is appended in
// base-36 without a hyphen within bootFIPStampLen so IsBootFIPOf and
// IsEvoFIPOf still recognize the address. For any other base ("<vm>-fip",
// "fip-<vm id>"), "-<n>" is fitted within MaxNameLen and recognized by
// IsEvoFIPOf.
func NextFIPName(base string, n int) string {
	if n <= 0 {
		return base
	}
	if prefix, ok := bootFIPBasePrefix(base); ok {
		tag := strconv.FormatInt(int64(n), 36)
		if len("boot")+len(tag) <= bootFIPStampLen {
			return prefix + "boot" + tag
		}
		if len(tag) <= bootFIPStampLen {
			return prefix + tag
		}
	}
	return FitName(base, "-"+strconv.Itoa(n))
}

func bootFIPBasePrefix(base string) (string, bool) {
	if !strings.HasPrefix(base, "fip-") || !strings.HasSuffix(base, "-boot") || len(base) <= len("fip-")+len("-boot") {
		return "", false
	}
	prefix := strings.TrimSuffix(base, "boot")
	if len(prefix)+bootFIPStampLen > MaxNameLen {
		return "", false
	}
	return prefix, true
}

// isNumberedVariant reports whether fipName is base or FitName(base, "-<n>")
// for a positive decimal integer n (no leading zero).
func isNumberedVariant(fipName, base string) bool {
	if fipName == base {
		return true
	}
	i := strings.LastIndexByte(fipName, '-')
	if i <= 0 || i == len(fipName)-1 {
		return false
	}
	n := fipName[i+1:]
	if len(n) > bootFIPStampLen || n[0] < '1' || n[0] > '9' {
		return false
	}
	for _, c := range n[1:] {
		if c < '0' || c > '9' {
			return false
		}
	}
	return fipName == FitName(base, "-"+n)
}

// BootFIPPrefix is what every BootFIPName of vmName starts with: destroy
// finds the VM's floating IP by it.
func BootFIPPrefix(vmName string) string {
	return fitBase("fip-"+vmName, bootFIPStampLen+1) + "-"
}

// IsBootFIPOf reports whether name is a BootFIPName of vmName: the prefix
// and only the base-36 time after it. A prefix alone also matches the FIP
// of VM "<vmName>-2" ("fip-web-" starts "fip-web-2-…"), which left the FIP
// of "web" unfound and billed when both existed (ревью Fable, A6).
func IsBootFIPOf(name, vmName string) bool {
	rest, ok := strings.CutPrefix(name, BootFIPPrefix(vmName))
	if !ok || rest == "" || len(rest) > bootFIPStampLen {
		return false
	}
	for _, c := range rest {
		if (c < '0' || c > '9') && (c < 'a' || c > 'z') {
			return false
		}
	}
	return true
}

// IsEvoFIPOf reports a floating IP evo made for the VM: deploy's
// "fip-<vm id>" after boot, provision's and deploy's BootFIPName, and
// deploy_apply's "<vm name>-fip" (including their numbered NextFIPName
// fallbacks). destroy releases an address it finds only on the VM when it
// is one of these: another address on the VM may be one the user reserved
// (release QA, B-lifecycle 5).
func IsEvoFIPOf(fipName, vmID, vmName string) bool {
	if fipName == "" {
		return false
	}
	if vmID != "" && isNumberedVariant(fipName, "fip-"+vmID) {
		return true
	}
	return vmName != "" && (IsBootFIPOf(fipName, vmName) || isNumberedVariant(fipName, FitName(vmName, "-fip")))
}
