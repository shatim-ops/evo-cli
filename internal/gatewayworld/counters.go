// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gatewayworld

// Snapshot is a value copy with no references back into the world.
// AuthChecks counts requests checked, including rejected bearers. OwnershipChecks
// counts metadata lookups. A read may occur without a successful response.
type Snapshot struct {
	AuthChecks      int
	OwnershipChecks int
	ContentReads    int
	ForeignReads    int // Subset read from another project, even if its label is later replaced.
	Deliveries      int
	DiscoveryCalls  int
	ToolCalls       int
	SessionDeletes  int
	Mutations       int // No endpoint writes user data. Fixture changes are out of band.
}

// Snapshot returns a consistent view of both servers.
func (w *World) Snapshot() Snapshot {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.counts
}

// readContent is the only access to protected fields. Caller holds w.mu.
func (w *World) readContent(o *object, requested string) Card {
	w.counts.ContentReads++
	if o.project != requested {
		w.counts.ForeignReads++
	}
	return Card{o.project, o.id, o.name, o.status}
}

func (w *World) delivered() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.counts.Deliveries++
}
