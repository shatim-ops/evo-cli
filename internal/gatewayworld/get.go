// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gatewayworld

import (
	"encoding/json"
	"net/http"
	"strings"
)

func (w *World) get(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		rw.Header().Set("Allow", http.MethodGet)
		rw.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	parts := strings.Split(r.URL.EscapedPath(), "/")
	if len(parts) != 5 || parts[0] != "" || parts[1] != "projects" || (parts[2] != A && parts[2] != B) ||
		parts[3] != "objects" || parts[4] != X || r.URL.RawQuery != "" || r.URL.ForceQuery {
		rw.WriteHeader(http.StatusNotFound)
		return
	}
	subject, v := w.authenticate(r)
	if subject == "" {
		rw.WriteHeader(http.StatusUnauthorized)
		return
	}
	card, ok := w.fetch(rw, r, subject, C, parts[2], v)
	if !ok {
		return
	}
	rw.Header().Set("Content-Type", "application/json")
	if json.NewEncoder(rw).Encode(card) == nil {
		w.delivered()
	}
}

// fetch is common to both transports. A delay here lets a test cancel
// or revoke a token between the ownership check and the protected read.
func (w *World) fetch(rw http.ResponseWriter, r *http.Request, subject, connection, project string, v Variant) (Card, bool) {
	if !evaluate(subject, connection, project) {
		rw.WriteHeader(http.StatusForbidden)
		return Card{}, false
	}
	o := w.lookup(project)
	if o == nil {
		rw.WriteHeader(http.StatusNotFound)
		return Card{}, false
	}
	if v.BeforeRead != nil {
		v.BeforeRead()
	}
	if v.interrupt(rw, r) {
		return Card{}, false
	}
	card, status := w.read(r.Context(), subject, project, o, v)
	if status != http.StatusOK {
		rw.WriteHeader(status)
		return Card{}, false
	}
	return card, true
}
