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

// bootFIPStampLen bounds the base-36 stamp of a boot floating IP name
// (7 digits fit legacy Unix-time stamps until the year 4400, "boot", and
// NextFIPName fallbacks).
const bootFIPStampLen = 7

// DefaultBootFIPName is the deterministic name of a boot floating IP made
// for VM vmName: BootFIPPrefix(vmName) + "boot", within MaxNameLen and
// matched by IsBootFIPOf and IsEvoFIPOf.
func DefaultBootFIPName(vmName string) string {
	return BootFIPPrefix(vmName) + "boot"
}

// NextFIPName returns the deterministic n-th fallback name (n >= 1) when
// base is already held by a lost-address receipt or an occupied floating IP.
//
// For a DefaultBootFIPName ("fip-<vm>-boot"), the index is appended in
// base-36 without a hyphen within bootFIPStampLen so IsBootFIPOf and
// IsEvoFIPOf still recognize the address. For any other base ("<vm>-fip",
// "fip-<vm id>"), "-r<n>" is fitted within MaxNameLen. Numbered "-r<n>"
// fallbacks are tracked by recorded ID or creation receipt rather than matched
// by name alone in IsEvoFIPOf.
func NextFIPName(base string, n int) string {
	if n <= 0 {
		return base
	}
	if prefix, ok := bootFIPBasePrefix(base); ok {
		tag := strconv.FormatInt(int64(n), 36)
		if len("boot")+len(tag) <= bootFIPStampLen {
			return prefix + "boot" + tag
		}
	}
	return FitName(base, "-r"+strconv.Itoa(n))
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

// BootFIPPrefix is what every boot floating IP name of vmName starts with:
// destroy finds the VM's floating IP by it.
func BootFIPPrefix(vmName string) string {
	return fitBase("fip-"+vmName, bootFIPStampLen+1) + "-"
}

// IsBootFIPOf reports whether name is a boot floating IP name of vmName:
// the prefix followed by "boot", "boot<base36 n>" (deterministic NextFIPName
// fallback), or a legacy 6-7 char base-36 Unix-time stamp. Short user suffixes
// like "fip-web-r1" or "fip-web-prod" are rejected so user-owned addresses are
// not treated as evo boot FIPs. A prefix alone also matches the FIP of VM
// "<vmName>-2" ("fip-web-" starts "fip-web-2-…"), which left the FIP of
// "web" unfound and billed when both existed.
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
	if rest == "boot" {
		return true
	}
	if tag, ok := strings.CutPrefix(rest, "boot"); ok {
		return tag != "" && tag[0] != '0'
	}
	// Legacy base-36 Unix timestamps (years 2020..4400) are 6-7 chars without a
	// leading zero.
	return len(rest) >= 6 && rest[0] != '0'
}

// IsEvoFIPOf reports a floating IP evo made for the VM by its canonical name:
// deploy's "fip-<vm id>" after boot, provision's and deploy's boot floating IP
// (DefaultBootFIPName, its fallbacks, and legacy time-stamped names), and
// deploy_apply's "<vm name>-fip". destroy releases an address it finds only on
// the VM when it is one of these (or confirmed by a local receipt): another
// address on the VM, including user names ending in "-r<n>", may be one the
// user reserved and stays by default unless release_ip=true is passed.
func IsEvoFIPOf(fipName, vmID, vmName string) bool {
	return fipName != "" && (vmID != "" && fipName == "fip-"+vmID ||
		vmName != "" && (IsBootFIPOf(fipName, vmName) || fipName == FitName(vmName, "-fip")))
}

// IsRecordedEvoFIPOf reports whether fipName is either a canonical evo name
// (IsEvoFIPOf) or a numbered "-r<n>" fallback name generated by NextFIPName
// for the VM's canonical evo bases ("fip-<vm id>" or "<vm name>-fip"). Unlike
// IsEvoFIPOf, this is only valid when the floating IP ID is also recorded in
// local deployment state (legacy records written before FloatingIPOwned
// provenance tracking).
func IsRecordedEvoFIPOf(fipName, vmID, vmName string) bool {
	if IsEvoFIPOf(fipName, vmID, vmName) {
		return true
	}
	if fipName == "" {
		return false
	}
	idx := strings.LastIndex(fipName, "-r")
	if idx <= 0 || idx+2 >= len(fipName) {
		return false
	}
	suffix := fipName[idx+2:]
	if suffix[0] == '0' {
		return false
	}
	n, err := strconv.Atoi(suffix)
	if err != nil || n <= 0 {
		return false
	}
	if vmID != "" && fipName == NextFIPName("fip-"+vmID, n) {
		return true
	}
	if vmName != "" && fipName == NextFIPName(FitName(vmName, "-fip"), n) {
		return true
	}
	return false
}
