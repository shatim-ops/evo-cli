// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

// Package netguard checks literal and resolved destinations without doing I/O.
package netguard

import "net/netip"

var (
	compatible = netip.MustParsePrefix("::/96")
	nat64      = netip.MustParsePrefix("64:ff9b::/96")
	localNAT64 = netip.MustParsePrefix("64:ff9b:1::/48")
	sixToFour  = netip.MustParsePrefix("2002::/16")
	teredo     = netip.MustParsePrefix("2001::/32")
	globalV6   = netip.MustParsePrefix("2000::/3")
	special    = []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"),
		netip.MustParsePrefix("100.64.0.0/10"),
		netip.MustParsePrefix("192.0.0.0/24"),
		netip.MustParsePrefix("192.0.2.0/24"),
		netip.MustParsePrefix("192.88.99.0/24"),
		netip.MustParsePrefix("198.18.0.0/15"),
		netip.MustParsePrefix("198.51.100.0/24"),
		netip.MustParsePrefix("203.0.113.0/24"),
		netip.MustParsePrefix("240.0.0.0/4"),
		netip.MustParsePrefix("2001::/23"), // IETF protocol assignments
		netip.MustParsePrefix("2001:db8::/32"),
		netip.MustParsePrefix("3fff::/20"),
	}
)

// Public reports whether the destination and any embedded IPv4 endpoint
// are public unicast. Check every answer, including at connection time.
func Public(addr netip.Addr) bool {
	if addr.Zone() != "" {
		return false
	}
	addr = addr.Unmap()
	if addr.Is6() {
		b := addr.As16()
		switch {
		case compatible.Contains(addr), nat64.Contains(addr):
			addr = netip.AddrFrom4([4]byte(b[12:]))
		case localNAT64.Contains(addr):
			// RFC 6052 /48 skips the u octet. Reject ambiguous suffixes.
			if b[8] != 0 || [5]byte(b[11:]) != [5]byte{} {
				return false
			}
			addr = netip.AddrFrom4([4]byte{b[6], b[7], b[9], b[10]})
		case sixToFour.Contains(addr):
			addr = netip.AddrFrom4([4]byte(b[2:6]))
		case teredo.Contains(addr):
			// RFC 4380: server address and one's complement of the client.
			if !Public(netip.AddrFrom4([4]byte(b[4:8]))) {
				return false
			}
			addr = netip.AddrFrom4([4]byte{^b[12], ^b[13], ^b[14], ^b[15]})
		case !globalV6.Contains(addr):
			return false
		}
	}
	if !addr.IsGlobalUnicast() || addr.IsPrivate() {
		return false
	}
	for _, p := range special {
		if p.Contains(addr) {
			return false
		}
	}
	return true
}
