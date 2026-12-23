// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gatewayworld

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type response struct {
	header http.Header
	body   []byte
}

func request(t *testing.T, method, url, token, body string, headers http.Header, status int) response {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for name, values := range headers {
		req.Header[name] = values
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if method == "POST" {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
	}
	client := http.Client{Timeout: 10 * time.Second}
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != status {
		t.Fatalf("%s %s: got %d, want %d", method, url, res.StatusCode, status)
	}
	if status != 200 && len(data) != 0 {
		t.Fatalf("unexpected body with status %d", status)
	}
	return response{res.Header, data}
}

func checkCounts(t *testing.T, w *World, want Snapshot) {
	t.Helper()
	if got := w.Snapshot(); got != want {
		t.Fatalf("counts = %+v, want %+v", got, want)
	}
}

func TestIndependentWorlds(t *testing.T) {
	a, b := New(t), New(t)
	for _, url := range []string{a.URL, b.URL, a.MCPURL(C), b.MCPURL(C)} {
		if !strings.HasPrefix(url, "http://127.0.0.1:") {
			t.Fatal("listener outside loopback")
		}
	}
	sessionA := start(t, a, S1, C)
	sessionB := start(t, b, S1, C)
	request(t, "GET", b.URL+"/projects/A/objects/X", a.Token(S1), "", nil, 401)
	sessionB.id = sessionA.id
	sessionB.post(t, list, 404)
	a.Configure(Variant{HTTPStatus: 429})
	a.Revoke(S2)
	t.Run("first", func(t *testing.T) {
		t.Parallel()
		get(t, a, S1, A, 429)
		get(t, a, S2, B, 401)
		checkCounts(t, a, Snapshot{AuthChecks: 4, OwnershipChecks: 1})
	})
	t.Run("second", func(t *testing.T) {
		t.Parallel()
		before := b.Snapshot()
		checkCard(t, get(t, b, S2, B, 200), card{"B", "X", "beta", "paused"})
		checkCounts(t, b, Snapshot{AuthChecks: 5, OwnershipChecks: 1, ContentReads: 1, Deliveries: 1})
		if before != (Snapshot{AuthChecks: 4}) {
			t.Fatal("earlier snapshot changed")
		}
	})
}

func TestParallelReads(t *testing.T) {
	w := New(t)
	const n = 20
	t.Run("requests", func(t *testing.T) {
		for i := range n {
			t.Run(fmt.Sprint(i), func(t *testing.T) {
				t.Parallel()
				get(t, w, S1, A, 200)
				get(t, w, S1, B, 403)
				s := w.Snapshot()
				if s.Deliveries > s.ContentReads || s.ContentReads > s.OwnershipChecks || s.OwnershipChecks > s.AuthChecks {
					t.Fatalf("inconsistent counts: %+v", s)
				}
			})
		}
	})
	checkCounts(t, w, Snapshot{AuthChecks: 2 * n, OwnershipChecks: n, ContentReads: n, Deliveries: n})
}

func TestFaults(t *testing.T) {
	w := New(t)
	for _, status := range []int{401, 403, 404, 429} {
		w.Configure(Variant{HTTPStatus: status})
		get(t, w, S1, A, status)
	}
	w.Configure(Variant{Fault: Empty})
	if len(get(t, w, S1, A, 200)) != 0 {
		t.Fatal("non-empty body")
	}
	w.Configure(Variant{Fault: Corrupt})
	if b := get(t, w, S1, A, 200); len(b) == 0 || json.Valid(b) {
		t.Fatal("expected malformed JSON")
	}
	w.Configure(Variant{Fault: Oversized})
	if b := get(t, w, S1, A, 200); len(b) <= 8<<20 || !json.Valid(b) {
		t.Fatal("expected oversized JSON")
	}
	w.Configure(Variant{Fault: Drop})
	req, err := http.NewRequestWithContext(t.Context(), "GET", w.URL+"/projects/A/objects/X", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+w.Token(S1))
	req.Close = true // a fresh connection prevents an automatic retry
	client := http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	res, err := client.Do(req)
	if err == nil {
		res.Body.Close()
		t.Fatal("expected dropped connection")
	}
	if !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	checkCounts(t, w, Snapshot{AuthChecks: 8, OwnershipChecks: 8})
	w.Configure(Variant{Delay: time.Millisecond})
	get(t, w, S1, A, 200)
	checkCounts(t, w, Snapshot{AuthChecks: 9, OwnershipChecks: 9, ContentReads: 1, Deliveries: 1})
}

func TestRevokeBeforeRead(t *testing.T) {
	w := New(t)
	w.Configure(Variant{BeforeRead: func() { w.Revoke(S1) }})
	get(t, w, S1, A, 401)
	checkCounts(t, w, Snapshot{AuthChecks: 1, OwnershipChecks: 1})
}

func TestCancelDuringDelay(t *testing.T) {
	var w *World
	t.Run("request", func(t *testing.T) {
		w = New(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		w.Configure(Variant{Delay: time.Minute, BeforeRead: cancel})
		req, err := http.NewRequestWithContext(ctx, "GET", w.URL+"/projects/A/objects/X", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+w.Token(S1))
		client := http.Client{Timeout: 10 * time.Second}
		res, err := client.Do(req)
		if err == nil {
			res.Body.Close()
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("want cancellation, got %v", err)
		}
	})
	// The subtest's cleanup has waited for the handler to finish.
	checkCounts(t, w, Snapshot{AuthChecks: 1, OwnershipChecks: 1})
}
