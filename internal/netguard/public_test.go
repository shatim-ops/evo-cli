// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package netguard

import (
	"net/netip"
	"testing"
)

func TestPublic(t *testing.T) {
	if Public(netip.Addr{}) {
		t.Fatal("invalid address")
	}
	// IETF protocol assignments and the deprecated 6to4 relay.
	for _, octets := range [][4]byte{{192, 0, 0, 192}, {192, 88, 99, 1}} {
		if addr := netip.AddrFrom4(octets); Public(addr) {
			t.Errorf("accepted %s", addr)
		}
	}
	for _, raw := range []string{
		"0.1.2.3", "10.0.0.1", "100.64.0.1", "127.0.0.1", "169.254.169.254", "172.31.0.1",
		"192.0.2.1", "192.168.0.1", "198.18.0.1", "198.51.100.1",
		"203.0.113.1", "224.0.0.1", "240.0.0.1", "255.255.255.255",
		"::", "::1", "fc00::1", "fe80::1", "fec0::1", "ff02::1", "2001:db8::1", "3fff::1", "100::1",
		"::ffff:127.0.0.1", "::7f00:1", "64:ff9b::a9fe:a9fe", "64:ff9b:1::a9fe:a9fe",
		"64:ff9b:1:a9fe:a9:fe00::", "2002:7f00:1::", "2001:0:808:808::80ff:fffe",
		"2001:0:7f00:1::f7f7:f7f7", "2606:4700:4700::1111%lo0",
		// RFC 8215 allows longer prefixes. Even a public-looking /48
		// interpretation can point at a private address under /56 or /64.
		"64:ff9b:1:80a:0:100::", "64:ff9b:1:808:a9:fe00::", "64:ff9b:1::8.8.8.8",
		"64:ff9b:1:808:8:800::", "::8.8.8.8", "2002:0808:0808::1", "2002:808:808::",
		"2001:0000:4136:e378:8000:63bf:3fff:fdd2", "2001:0:101:101::f7f7:f7f7",
	} {
		if Public(netip.MustParseAddr(raw)) {
			t.Errorf("accepted %s", raw)
		}
	}
	for _, raw := range []string{"8.8.8.8", "2606:4700:4700::1111", "::ffff:8.8.8.8", "64:ff9b::808:808"} {
		if !Public(netip.MustParseAddr(raw)) {
			t.Errorf("rejected %s", raw)
		}
	}
}
