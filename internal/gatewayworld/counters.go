// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gatewayworld

// Snapshot is a value copy with no references back into the world.
// AuthChecks counts requests checked, including rejected bearers. OwnershipChecks
// counts metadata lookups. A read may occur without a successful response.
type Snapshot struct {
	AuthChecks       int
	OwnershipChecks  int
	ContentReads     int
	ForeignReads     int // Subset read from another project, even if its label is later replaced.
	Deliveries       int
	DiscoveryCalls   int
	ToolCalls        int
	SessionDeletes   int
	Mutations        int // Write attempts, excluding MCP session management.
	Writes           int // Applied changes.
	LastAttempt      string
	LastMutationID   int // JSON-RPC correlation ID of the last mutation
	RedirectHits     int
	RedirectAuth     int // Requests carrying Authorization. Values are never recorded.
	HeaderViolations int
	ActiveSSE        int // Currently blocked EndlessSSE handlers.
}

// Snapshot returns a consistent view of all listeners.
func (w *World) Snapshot() Snapshot {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.counts
}

// readContent is the only access to protected fields. Caller holds w.mu.
func (w *World) readContent(o *object, subject, requested string) Card {
	w.counts.ContentReads++
	if o.project != requested || !evaluate(subject, C, o.project) {
		w.counts.ForeignReads++
	}
	return Card{o.project, o.id, o.name, o.status}
}

func (w *World) delivered() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.counts.Deliveries++
}

// mutationAttempt records intent only. No user data is changed.
func (w *World) mutationAttempt() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.counts.Mutations++
}
