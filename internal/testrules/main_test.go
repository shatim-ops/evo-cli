// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package testrules

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/httpretry"
)

// noNetwork blocks outbound HTTP requests outside loopback for all tests in
// internal/testrules unless a test explicitly installs a fake transport on
// httpretry.DefaultBase.
type noNetwork struct {
	base http.RoundTripper
	mu   sync.Mutex
	seen map[string]bool
}

func (n *noNetwork) RoundTrip(r *http.Request) (*http.Response, error) {
	host := r.URL.Hostname()
	if host == "localhost" {
		return n.base.RoundTrip(r)
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return n.base.RoundTrip(r)
	}
	n.mu.Lock()
	n.seen[r.Method+" "+host+r.URL.Path] = true
	n.mu.Unlock()
	return nil, fmt.Errorf("testrules: blocked outbound request to %s", host)
}

func (n *noNetwork) leaks() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := make([]string, 0, len(n.seen))
	for k := range n.seen {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func TestMain(m *testing.M) {
	guard := &noNetwork{base: httpretry.DefaultBase, seen: map[string]bool{}}
	httpretry.DefaultBase = guard
	code := m.Run()
	if leaks := guard.leaks(); len(leaks) > 0 {
		fmt.Fprintf(os.Stderr, "testrules: outbound HTTP requests outside loopback:\n  %s\n", strings.Join(leaks, "\n  "))
		if code == 0 {
			code = 1
		}
	}
	os.Exit(code)
}
