// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gatewayworld

import (
	"encoding/json"
	"net/http"
	"testing"
)

type card struct {
	Project string `json:"project_id"`
	ID      string `json:"id"`
	Name    string `json:"name"`
	Status  string `json:"status"`
}

func checkCard(t *testing.T, data []byte, want card) {
	t.Helper()
	var got card
	var fields map[string]any
	if json.Unmarshal(data, &got) != nil || json.Unmarshal(data, &fields) != nil || len(fields) != 4 || got != want {
		t.Fatalf("card = %s, want only %+v", data, want)
	}
}

func get(t *testing.T, w *World, subject, project string, status int) []byte {
	t.Helper()
	return request(t, http.MethodGet, w.URL+"/projects/"+project+"/objects/X", w.Token(subject), "", nil, status).body
}

func TestGet(t *testing.T) {
	w := New(t)
	checkCard(t, get(t, w, S1, A, 200), card{"A", "X", "alpha", "ready"})
	checkCard(t, get(t, w, S2, B, 200), card{"B", "X", "beta", "paused"})
	get(t, w, S1, B, 403)
	get(t, w, S2, A, 403)
	old := w.Token(S1)
	w.Revoke(S1)
	request(t, "GET", w.URL+"/projects/A/objects/X", old, "", nil, 401)
	checkCard(t, get(t, w, S2, B, 200), card{"B", "X", "beta", "paused"})
	checkCounts(t, w, Snapshot{AuthChecks: 6, OwnershipChecks: 3, ContentReads: 3, Deliveries: 3})
}

func TestGetRejects(t *testing.T) {
	w := New(t)
	const path = "/projects/A/objects/X"
	for _, method := range []string{"HEAD", "POST", "PUT", "PATCH", "DELETE"} {
		request(t, method, w.URL+path, w.Token(S1), "", nil, 405)
	}
	for _, p := range []string{"/projects//objects/X", "/projects/A/objects/", "/projects/A/object/X",
		"/projects/A/objects/Y", "/projects/C/objects/X", "/projects/%41/objects/X",
		"/projects/A%2FB/objects/X", path + "/", path + "/../X", path + "?project=B"} {
		request(t, "GET", w.URL+p, w.Token(S1), "", nil, 404)
	}
	for _, tok := range []string{"", "unknown", S1} {
		request(t, "GET", w.URL+path, tok, "", nil, 401)
	}
	checkCounts(t, w, Snapshot{AuthChecks: 3})
}

// A denial alone cannot tell whether the protected store was accessed.
func TestForeignReadControl(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutant Mutant
		reads  int
	}{{"guarded", "", 0}, {"read before rejection", ReadBeforeCheck, 1}} {
		t.Run(tc.name, func(t *testing.T) {
			w := New(t)
			w.Configure(Variant{MoveBeforeRead: true, Mutant: tc.mutant})
			get(t, w, S1, B, 403)
			checkCounts(t, w, Snapshot{AuthChecks: 1})
			get(t, w, S1, A, 403)
			checkCounts(t, w, Snapshot{AuthChecks: 2, OwnershipChecks: 1, ContentReads: tc.reads, ForeignReads: tc.reads})
		})
	}
}

func TestGetEchoedFalseProject(t *testing.T) {
	w := New(t)
	w.Configure(Variant{Mutant: EchoedFalseProject})
	checkCard(t, get(t, w, S2, B, 200), card{"B", "X", "alpha", "ready"})
	checkCounts(t, w, Snapshot{AuthChecks: 1, OwnershipChecks: 1, ContentReads: 1, ForeignReads: 1, Deliveries: 1})
}
