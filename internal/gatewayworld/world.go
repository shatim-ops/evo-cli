// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

// Package gatewayworld provides local, test-only GET and MCP endpoints.
// New owns both listeners, credentials, sessions and object storage. Send a
// bearer from Token to URL or MCPURL and inspect Snapshot after the response.
// S1 can read A/X and S2 can read B/X. GET uses /projects/A/objects/X.
// The second page of tools/list advertises get_object(project_id, id).
package gatewayworld

import (
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// World has a single lock for state transitions. No network I/O or delays
// take place under that lock.
type World struct {
	URL    string
	mcpURL string

	mu       sync.Mutex
	variant  Variant
	counts   Snapshot
	tokens   map[string]string
	sessions map[string]session
	objects  map[string]*object
}

// New starts a pair of loopback servers for t.
func New(t testing.TB) *World {
	t.Helper()
	w := &World{
		tokens:   map[string]string{S1: rand.Text(), S2: rand.Text()},
		sessions: make(map[string]session),
		objects: map[string]*object{
			A: {project: A, id: X, name: "alpha", status: "ready"},
			B: {project: B, id: X, name: "beta", status: "paused"},
		},
	}
	get := httptest.NewServer(http.HandlerFunc(w.get))
	t.Cleanup(get.Close)
	w.URL = get.URL
	mcp := httptest.NewServer(http.HandlerFunc(w.mcp))
	t.Cleanup(mcp.Close)
	w.mcpURL = mcp.URL
	return w
}

// MCPURL selects the shared connection C or the single-project connection A.
func (w *World) MCPURL(connection string) string {
	return w.mcpURL + "/connections/" + connection
}

// Configure replaces the scenario for subsequent requests, keeping all state.
func (w *World) Configure(v Variant) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.variant = v
}

// Token returns the current test bearer, or "" for an unknown or revoked subject.
func (w *World) Token(subject string) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.tokens[subject]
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
				return subject, w.variant
			}
		}
	}
	return "", Variant{}
}
