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
		switch r.Method {
		case http.MethodPost, http.MethodDelete, http.MethodPut, http.MethodPatch:
			w.mutationAttempt()
		}
		rw.Header().Set("Allow", http.MethodGet)
		rw.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	parts := strings.Split(r.URL.EscapedPath(), "/")
	if len(parts) != 5 || parts[0] != "" || parts[1] != "projects" || (parts[2] != A && parts[2] != B) ||
		parts[3] != "objects" || parts[4] == "" || r.URL.RawQuery != "" || r.URL.ForceQuery {
		rw.WriteHeader(http.StatusNotFound)
		return
	}
	subject, v := w.authenticate(r)
	if subject == "" {
		rw.WriteHeader(http.StatusUnauthorized)
		return
	}
	card, status := w.fetch(rw, r, subject, C, parts[2], parts[4], nil, v.afterInitialize())
	if status == 0 {
		return
	}
	if status != http.StatusOK {
		rw.WriteHeader(status)
		return
	}
	rw.Header().Set("Content-Type", "application/json")
	if _, err := rw.Write(v.cardJSON(card)); err == nil {
		w.delivered()
	}
}

// fetch is common to both transports. Status zero means a transport fault
// already handled the request. An object denial never discloses its cause.
func (w *World) fetch(rw http.ResponseWriter, r *http.Request, subject, connection, project, id string, rpcID json.RawMessage, v Variant) (Card, int) {
	if !evaluate(subject, connection, project) {
		if v.Mutant == ReadBeforeCheck {
			w.mu.Lock()
			if o := w.objects[project]; o != nil && o.id == id {
				w.readContent(o, subject, project)
			}
			w.mu.Unlock()
		}
		return Card{}, http.StatusNotFound
	}
	o := w.lookup(project, id)
	if o == nil {
		return Card{}, http.StatusNotFound
	}
	if v.BeforeRead != nil {
		v.BeforeRead()
	}
	if rpcID != nil && (v.HTTPStatus == http.StatusForbidden || v.HTTPStatus == http.StatusNotFound) {
		return Card{}, http.StatusNotFound
	}
	if w.interrupt(rw, r, rpcID, v) {
		return Card{}, 0
	}
	return w.read(r.Context(), subject, project, o, v)
}
