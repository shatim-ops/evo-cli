// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

// Package gatewayworld provides local, test-only GET and MCP endpoints.
// New owns the listeners, credentials, sessions and object storage. Send a
// bearer from Token to URL or MCPURL and inspect Snapshot after the response.
// S1 can read A/X and S2 can read B/X. GET uses /projects/{project UUID}/objects/X.
// The second page of tools/list advertises get_object(project_id, id).
package gatewayworld

import (
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// World has a single lock for state transitions. No network I/O or delays
// take place under that lock.
type World struct {
	// URL and the listener configuration are immutable after New.
	URL         string
	mcpURL      string
	redirectURL string
	getServer   *httptest.Server

	mu        sync.Mutex
	variant   Variant
	bySubject map[string]Variant
	counts    Snapshot
	tokens    map[string]string
	sessions  map[string]session
	objects   map[string]*object
	entries   map[string]map[string]message
	serial    int
}

// New starts HTTPS loopback servers for GET, MCP and the redirect target.
func New(t testing.TB) *World {
	t.Helper()
	w := &World{
		tokens:    map[string]string{S1: rand.Text(), S2: rand.Text()},
		sessions:  make(map[string]session),
		bySubject: make(map[string]Variant),
	}
	w.ResetObjects()
	trap := httptest.NewTLSServer(http.HandlerFunc(w.redirectTarget))
	t.Cleanup(trap.Close)
	w.redirectURL = trap.URL
	// NewTLSServer uses the same localhost certificate for all listeners.
	w.getServer = httptest.NewTLSServer(http.HandlerFunc(w.get))
	t.Cleanup(w.getServer.Close)
	w.URL = w.getServer.URL
	mcp := httptest.NewTLSServer(http.HandlerFunc(w.mcp))
	t.Cleanup(mcp.Close)
	t.Cleanup(mcp.CloseClientConnections) // also cancel abandoned SSE requests
	w.mcpURL = mcp.URL
	return w
}

// RootCAPEM returns a fresh PEM encoding of the test-only trust anchor.
func (w *World) RootCAPEM() []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: w.getServer.Certificate().Raw})
}

// TLSConfig trusts only the local test certificate.
func (w *World) TLSConfig() *tls.Config {
	roots := x509.NewCertPool()
	roots.AddCert(w.getServer.Certificate())
	return &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
}

// HTTPClient returns a client sharing the server's verified transport.
// Redirects are returned to the caller without forwarding credentials.
func (w *World) HTTPClient() *http.Client {
	client := *w.getServer.Client()
	client.Timeout = 10 * time.Second
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &client
}

// RedirectTargetURL returns the fixed, separate HTTPS origin used by HTTPRedirect.
func (w *World) RedirectTargetURL() string { return w.redirectURL }

func (w *World) redirectTarget(rw http.ResponseWriter, r *http.Request) {
	w.mu.Lock()
	w.counts.RedirectHits++
	if len(r.Header.Values("Authorization")) != 0 {
		w.counts.RedirectAuth++
	}
	w.mu.Unlock()
	rw.WriteHeader(http.StatusNoContent)
}

// MCPURL selects the shared connection C or the single-project connection A.
func (w *World) MCPURL(connection string) string {
	return w.mcpURL + "/connections/" + connection
}

// Configure replaces the scenario for all subjects, clearing overrides.
func (w *World) Configure(v Variant) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.variant = v
	clear(w.bySubject)
}

// ConfigureFor overrides the scenario for one subject until the next Configure.
// Authentication captures one variant for the lifetime of each request.
func (w *World) ConfigureFor(subject string, v Variant) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.bySubject[subject] = v
}

// Token returns the current test bearer, or "" for an unknown or revoked subject.
func (w *World) Token(subject string) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.tokens[subject]
}

// Refresh issues a new bearer for the same test subject.
func (w *World) Refresh(subject string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, ok := w.tokens[subject]; ok {
		w.tokens[subject] = rand.Text()
	}
}

// Revoke invalidates the bearer even for previously initialized sessions.
func (w *World) Revoke(subject string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.tokens, subject)
}

func (w *World) authenticate(r *http.Request) (string, Variant) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.counts.AuthChecks++
	if len(r.Header.Values("Authorization")) == 1 {
		bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		for subject, token := range w.tokens {
			if ok && token == bearer {
				if v, ok := w.bySubject[subject]; ok {
					return subject, v
				}
				return subject, w.variant
			}
		}
	}
	return "", Variant{}
}
