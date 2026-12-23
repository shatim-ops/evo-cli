// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gatewayworld

import (
	"context"
	"net/http"
	"strings"
	"time"
)

// Synthetic subjects, projects, shared connection and project-local object ID.
const (
	S1 = "S1"
	S2 = "S2"
	A  = "A"
	B  = "B"
	C  = "C"
	X  = "X"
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

// Mutant deliberately breaks the ownership guard for negative controls.
type Mutant string

const (
	// ReadBeforeCheck reads a moved object before rejecting the stale
	// lookup. A direct denial still stops before any lookup.
	ReadBeforeCheck    Mutant = "readBeforeCheck"
	EchoedFalseProject Mutant = "echoedFalseProject"
)

// Variant applies to GET, tools/list and tools/call. The zero value serves
// normal JSON responses and accepts DELETE with 204.
type Variant struct {
	Delay          time.Duration
	Fault          Fault
	HTTPStatus     int // 401, 403, 404 or 429
	LoopCursor     bool
	Drift          Drift
	SSE            bool
	ListChanged    bool   // send a notification before the SSE result
	DeleteStatus   int    // 200, 204 or 405
	BeforeRead     func() // after lookup, before delay, without holding the world lock
	MoveBeforeRead bool   // swap the two objects after the metadata lookup
	Mutant         Mutant
}

// interrupt returns true if the caller must stop processing this request.
func (v Variant) interrupt(rw http.ResponseWriter, r *http.Request) bool {
	if v.Delay > 0 {
		select {
		case <-r.Context().Done():
			return true
		case <-time.After(v.Delay):
		}
	}
	if r.Context().Err() != nil {
		return true
	}
	switch v.HTTPStatus {
	case 401, 403, 404, 429:
		rw.WriteHeader(v.HTTPStatus)
		return true
	}
	switch v.Fault {
	case Drop:
		panic(http.ErrAbortHandler)
	case Empty:
		rw.WriteHeader(http.StatusOK)
	case Corrupt, Oversized:
		rw.Header().Set("Content-Type", "application/json")
		body := "{"
		if v.Fault == Oversized {
			body = `{"padding":"` + strings.Repeat("x", 8<<20) + `"}`
		}
		_, _ = rw.Write([]byte(body))
	default:
		return false
	}
	return true
}

// evaluate supplies the two fixed authorization answers. A connection can
// narrow the allowed scope but cannot grant access to another project.
func evaluate(subject, connection, project string) bool {
	return (connection == C || connection == A && project == A) &&
		(subject == S1 && project == A || subject == S2 && project == B)
}

// lookup captures the object's identity without touching protected fields.
func (w *World) lookup(project string) *object {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.counts.OwnershipChecks++
	o := w.objects[project]
	if o == nil || o.project != project || o.id != X {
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
	if v.MoveBeforeRead {
		w.objects[A], w.objects[B] = w.objects[B], w.objects[A]
		w.objects[A].project = A
		w.objects[B].project = B
	}
	if v.Mutant == EchoedFalseProject {
		foreign := w.objects[B]
		if project == B {
			foreign = w.objects[A]
		}
		card := w.readContent(foreign, project)
		card.ProjectID = project
		return card, http.StatusOK
	}
	if o.project != project {
		if v.Mutant == ReadBeforeCheck {
			w.readContent(o, project)
		}
		return Card{}, http.StatusForbidden
	}
	return w.readContent(o, project), http.StatusOK
}
