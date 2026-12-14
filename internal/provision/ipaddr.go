// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package provision

import (
	"encoding/json"
	"net/netip"
	"slices"
	"strings"
)

// IPKind classifies a raw IP address string after trimming whitespace and
// unmapping IPv4-mapped IPv6 addresses.
type IPKind uint8

const (
	// IPEmpty is an empty or whitespace-only value.
	IPEmpty IPKind = iota
	// IPExternal is a valid global unicast non-private IP address.
	IPExternal
	// IPPrivate is a valid non-external IP address (private, loopback,
	// link-local, multicast, unspecified, etc.).
	IPPrivate
	// IPInvalid is a non-empty value that could not be parsed as an IP address.
	IPInvalid
)

// ClassifyIP trims raw, parses it with netip.ParseAddr, unmaps IPv4-mapped
// IPv6 addresses, and classifies the result.
func ClassifyIP(raw string) (kind IPKind, canonical string, addr netip.Addr) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return IPEmpty, "", netip.Addr{}
	}
	a, err := netip.ParseAddr(s)
	if err != nil {
		return IPInvalid, s, netip.Addr{}
	}
	a = a.Unmap()
	if a.IsGlobalUnicast() && !a.IsPrivate() {
		return IPExternal, a.String(), a
	}
	return IPPrivate, a.String(), a
}

// IsExternalIP reports whether raw parses to a global unicast non-private IP
// address after trimming and IPv4-mapped IPv6 unmapping.
func IsExternalIP(raw string) bool {
	kind, _, _ := ClassifyIP(raw)
	return kind == IPExternal
}

// IsExternalOrUnknownIP reports whether raw is either an external IP or an
// unparseable non-empty string (kept conservatively for reconciliation).
// Empty/whitespace-only values and valid private/non-routable IPs return false.
func IsExternalOrUnknownIP(raw string) bool {
	kind, _, _ := ClassifyIP(raw)
	return kind == IPExternal || kind == IPInvalid
}

// SameIP reports whether a and b both parse as valid IP addresses and represent
// the same unmapped address.
func SameIP(a, b string) bool {
	ka, _, pa := ClassifyIP(a)
	kb, _, pb := ClassifyIP(b)
	return (ka == IPExternal || ka == IPPrivate) && (kb == IPExternal || kb == IPPrivate) && pa == pb
}

// SameExternalIP reports whether a and b both parse as external IP addresses
// and represent the same unmapped address.
func SameExternalIP(a, b string) bool {
	ka, _, pa := ClassifyIP(a)
	kb, _, pb := ClassifyIP(b)
	return ka == IPExternal && kb == IPExternal && pa == pb
}

// RefState classifies a raw JSON reference field (such as FloatingIP.VM or
// FloatingIP.Interface) that may be absent, an object with "id", a string ID,
// or an unrecognized non-empty value.
type RefState uint8

const (
	// RefEmpty means the field is absent, null, "", {}, or [].
	RefEmpty RefState = iota
	// RefID means the field carried a non-empty trimmed ID as an object {"id":...}
	// or a JSON string.
	RefID
	// RefUnknown means the field is non-empty JSON that does not carry a
	// parseable ID.
	RefUnknown
)

// ParseRawID extracts a trimmed ID from a raw JSON object ({"id": "..."}) or
// JSON string ("..."), distinguishing empty fields from unrecognized non-empty
// shapes.
func ParseRawID(raw json.RawMessage) (string, RefState) {
	if isEmptyRaw(raw) {
		return "", RefEmpty
	}
	var obj struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(raw, &obj) == nil && strings.TrimSpace(obj.ID) != "" {
		return strings.TrimSpace(obj.ID), RefID
	}
	var s string
	if json.Unmarshal(raw, &s) == nil && strings.TrimSpace(s) != "" {
		return strings.TrimSpace(s), RefID
	}
	return "", RefUnknown
}

// VMAddressInfo summarizes external and unrecognized IP sources found across a
// VM's flat fields and network interfaces, checked independently so an invalid
// or private first field never hides a valid external address in another field.
type VMAddressInfo struct {
	ExternalIPs []string
	UnknownIPs  []string
	IfaceFIPs   []IfaceFloatingIP
}

// ExternalAddresses inspects FloatingIP, PublicIP, InterfaceFloatingIPs, and
// DirectIPs independently, normalizing valid external IPs and preserving any
// unparseable non-empty values in UnknownIPs.
func (v *VM) ExternalAddresses() VMAddressInfo {
	if v == nil {
		return VMAddressInfo{}
	}
	var info VMAddressInfo
	addIP := func(raw string) {
		kind, canon, _ := ClassifyIP(raw)
		switch kind {
		case IPExternal:
			if !slices.Contains(info.ExternalIPs, canon) {
				info.ExternalIPs = append(info.ExternalIPs, canon)
			}
		case IPInvalid:
			if !slices.Contains(info.UnknownIPs, canon) {
				info.UnknownIPs = append(info.UnknownIPs, canon)
			}
		}
	}
	addIP(v.FloatingIP)
	addIP(v.PublicIP)
	for _, in := range v.InterfaceFloatingIPs {
		cp := IfaceFloatingIP{
			ID:        strings.TrimSpace(in.ID),
			Name:      strings.TrimSpace(in.Name),
			IPAddress: strings.TrimSpace(in.IPAddress),
			State:     strings.TrimSpace(in.State),
		}
		if cp.ID != "" || cp.IPAddress != "" {
			info.IfaceFIPs = append(info.IfaceFIPs, cp)
		}
		addIP(cp.IPAddress)
	}
	for _, dip := range v.DirectIPs {
		addIP(dip)
	}
	return info
}

// FirstExternalIP returns the first canonical external IP in info, or "".
func (info VMAddressInfo) FirstExternalIP() string {
	if len(info.ExternalIPs) > 0 {
		return info.ExternalIPs[0]
	}
	return ""
}

// FirstExternalIP returns the first canonical external IP across all VM
// address sources, or "" when none is external.
func (v *VM) FirstExternalIP() string {
	return v.ExternalAddresses().FirstExternalIP()
}
