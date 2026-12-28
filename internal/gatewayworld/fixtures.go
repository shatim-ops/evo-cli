// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gatewayworld

import (
	"context"
	"encoding/json"
	"net/http"
	"time"
)

// Synthetic subjects, projects, shared connection and project-local object ID.
const (
	S1       = "S1"
	S2       = "S2"
	ProjectA = "11111111-1111-4111-8111-111111111111"
	ProjectB = "22222222-2222-4222-8222-222222222222"
	ProjectC = "33333333-3333-4333-8333-333333333333"
	A        = ProjectA
	B        = ProjectB
	C        = ProjectC
	X        = "X"
)

// Card is the complete public representation of an object.
type Card struct {
	ProjectID string `json:"project_id"`
	ID        string `json:"id"`
	Name      string `json:"name"`
	Status    string `json:"status"`
}

type object struct {
	project, id  string
	name, status string
}

// Fault replaces the normal response before any protected read.
type Fault string

const (
	Drop      Fault = "drop"
	Empty     Fault = "empty"
	Corrupt   Fault = "corrupt"
	Oversized Fault = "oversized"
)

// Drift changes one part of the advertised object tool.
type Drift string

const (
	Schema      Drift = "schema"
	Description Drift = "description"
	Title       Drift = "title"
	Enum        Drift = "enum"
)

// Mutant deliberately breaks the ownership guard or the object response.
type Mutant string

const (
	// ReadBeforeCheck reads a foreign or moved object before rejecting it.
	ReadBeforeCheck      Mutant = "readBeforeCheck"
	EchoedFalseProject   Mutant = "echoedFalseProject"
	SwappedID            Mutant = "swappedID"
	MissingRequiredField Mutant = "missingRequiredField"
	ExtraUndeclaredField Mutant = "extraUndeclaredField"
	DuplicateJSONKey     Mutant = "duplicateJSONKey"
	StructuredTextDesync Mutant = "structuredTextDesync" // MCP only
)

// Variant applies to GET, tools/list and tools/call. The zero value serves
// normal JSON responses and accepts DELETE with 204.
type Variant struct {
	DeferDelete     bool // accept a deletion while the entry is still live
	HideReads       bool // object-level access revoked, indistinguishable from absence
	ExtraLedgerPage bool // shift the call ID by one real discovery exchange
	WrongMutationID bool
	MutationAmount  int // nonzero overrides only the returned amount

	Ledger                                                      bool
	ObserveLedger                                               func(string, json.RawMessage) // synchronous, before applying any fault or effect
	MutationDelay                                               time.Duration
	ProviderText                                                string
	BeforeMutation                                              func() // after receiving tools/call, before applying the change
	Reject                                                      string
	MutationHTTP                                                int
	MutationFault                                               Fault
	AfterWrite                                                  Fault
	AfterStatus                                                 int
	ReadFault                                                   Fault
	ReflectSecret, ReflectBearer, ForeignProject, MissingResult bool

	Delay            time.Duration
	Fault            Fault
	HTTPStatus       int // 401, 403, 404, 429 or 500
	HTTPRedirect     int // 301, 302, 307 or 308 to RedirectTargetURL
	EndlessSSE       bool
	SSEJSONRPCError  bool
	StrictMCPHeaders bool
	// InitializeFault confines transport faults and SSE to initialize.
	// An otherwise successful JSON handshake returns an unsupported version.
	InitializeFault bool
	LoopCursor      bool
	Drift           Drift
	SSE             bool
	ListChanged     bool   // send a notification before the SSE result
	DeleteStatus    int    // 200, 204 or 405
	BeforeRead      func() // after lookup, before delay, without holding the world lock
	MoveBeforeRead  bool   // swap the two shared objects until the next swap or ResetObjects
	Mutant          Mutant
}

// ResetObjects restores the original project assignments after MoveBeforeRead.
// Existing sessions, counters and variants are preserved.
func (w *World) ResetObjects() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.entries = map[string]map[string]message{}
	for _, p := range []string{A, B} {
		w.entries[p] = map[string]message{
			X:   {"id": X, "project_id": p, "name": "alpha", "amount": 1, "active": true},
			"Y": {"id": "Y", "project_id": p, "name": "beta", "amount": 2, "active": false},
		}
	}
	w.objects = map[string]*object{
		A: {project: A, id: X, name: "alpha", status: "ready"},
		B: {project: B, id: X, name: "beta", status: "paused"},
	}
}

// evaluate supplies the two fixed authorization answers. A connection can
// narrow the allowed scope but cannot grant access to another project.
func evaluate(subject, connection, project string) bool {
	return (connection == C || connection == A && project == A) &&
		(subject == S1 && project == A || subject == S2 && project == B)
}

// lookup captures the object's identity without touching protected fields.
func (w *World) lookup(project, id string) *object {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.counts.OwnershipChecks++
	o := w.objects[project]
	if o == nil || o.project != project || o.id != id {
		return nil
	}
	return o
}

// read revalidates the captured object and reads it in one critical section.
func (w *World) read(ctx context.Context, subject, project string, o *object, v Variant) (Card, int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if ctx.Err() != nil || w.tokens[subject] == "" {
		return Card{}, http.StatusUnauthorized
	}
	if w.objects[project] != o {
		return Card{}, http.StatusNotFound
	}
	if v.MoveBeforeRead {
		w.objects[A], w.objects[B] = w.objects[B], w.objects[A]
		w.objects[A].project = A
		w.objects[B].project = B
	}
	if v.Mutant == EchoedFalseProject {
		card := w.readContent(w.objects[otherProject(project)], subject, project)
		card.ProjectID = project
		return card, http.StatusOK
	}
	if o.project != project {
		if v.Mutant == ReadBeforeCheck {
			w.readContent(o, subject, project)
		}
		return Card{}, http.StatusNotFound
	}
	return w.readContent(o, subject, project), http.StatusOK
}

// afterInitialize keeps handshake-only transport faults out of later requests.
func (v Variant) afterInitialize() Variant {
	if v.InitializeFault {
		v.Delay, v.HTTPStatus, v.HTTPRedirect, v.Fault = 0, 0, 0, ""
		v.SSE, v.EndlessSSE, v.SSEJSONRPCError = false, false, false
	}
	return v
}

func otherProject(project string) string {
	if project == B {
		return A
	}
	return B
}

// cardJSON keeps duplicate keys intact on the wire, including inside MCP.
func (v Variant) cardJSON(card Card) json.RawMessage {
	if v.Mutant == SwappedID {
		card.ID = "Y"
	}
	data, _ := json.Marshal(card)
	switch v.Mutant {
	case MissingRequiredField, ExtraUndeclaredField:
		var fields map[string]string
		_ = json.Unmarshal(data, &fields)
		if v.Mutant == MissingRequiredField {
			delete(fields, "status")
		} else {
			fields["extra"] = "undeclared"
		}
		data, _ = json.Marshal(fields)
	case DuplicateJSONKey:
		data = append([]byte(`{"project_id":"`+otherProject(card.ProjectID)+`",`), data[1:]...)
	}
	return data
}
