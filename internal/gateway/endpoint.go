// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/shatim-ops/evo-cli/internal/netguard"
)

var (
	label       = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)
	fixedPath   = regexp.MustCompile(`^(/[a-zA-Z0-9._~-]+)*/?$`)
	numericHost = regexp.MustCompile(`(?i)^(0x[0-9a-f]+|[0-9]+)(\.(0x[0-9a-f]+|[0-9]+))*$`)
)

// isPlatformHost further restricts an already validated module endpoint.
func isPlatformHost(endpoint string) bool {
	u, err := url.Parse(endpoint)
	if err != nil {
		return false
	}
	const suffix = ".cloud.ru"
	host := strings.ToLower(u.Hostname())
	return len(host) > len(suffix) && strings.HasSuffix(host, suffix)
}

// This is a syntax and literal-address check only. No DNS resolution.
// The client checks resolved destinations again at connection time.
func validEndpoint(raw string) bool {
	if len(raw) > 2048 || !strings.HasPrefix(raw, "https://") || strings.ContainsAny(raw, "?#%\\") {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Host == "" || strings.HasSuffix(u.Host, ":") || !fixedPath.MatchString(u.Path) {
		return false
	}
	for seg := range strings.SplitSeq(u.Path, "/") {
		if seg == "." || seg == ".." {
			return false
		}
	}
	if port := u.Port(); port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 || port[0] == '0' {
			return false
		}
	}
	host := u.Hostname()
	if addr, err := netip.ParseAddr(host); err == nil {
		if addr.Is4() && strings.HasPrefix(u.Host, "[") {
			return false
		}
		return netguard.Public(addr)
	}
	if strings.HasPrefix(u.Host, "[") || len(host) > 253 || numericHost.MatchString(host) {
		return false
	}
	for part := range strings.SplitSeq(host, ".") {
		if !label.MatchString(part) {
			return false
		}
	}
	host = strings.ToLower(host)
	return host != "localhost" && !strings.HasSuffix(host, ".localhost") &&
		host != "metadata" && host != "metadata.google.internal"
}
