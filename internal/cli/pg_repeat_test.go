// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"encoding/json"
	"net/http"
	"sync/atomic"
	"testing"
)

func TestPGCreateRepeatAcrossTransports(t *testing.T) {
	w, _ := withJSONWorld(t)
	var posts, lists atomic.Int32
	prev := w.rt.extra
	w.rt.extra = func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "postgresql.api.cloud.ru" && req.URL.Path == "/v1/clusters" {
			if req.Method == "POST" {
				posts.Add(1)
				return consentJSON(200, `{"id":"`+parityPGSpec+`","resource_id":"`+parityVM+`","done":false}`), nil
			}
			if posts.Load() > 0 && lists.Add(1) == 1 {
				return consentJSON(200, `{"clusters":[{"name":"web","id":"`+parityVM+`","status":"READY"}]}`), nil
			}
			return consentJSON(200, `{"clusters":[]}`), nil
		}
		return prev(req)
	}
	create := func() (int, string, string) {
		return runCLI(t, "", "--json", "pg", "create", "web", "--specification-id", parityPGSpec, "--yes")
	}
	if exit, out, stderr := create(); exit != 0 || posts.Load() != 1 {
		t.Fatalf("seed exit=%d, posts=%d: %s %s", exit, posts.Load(), out, stderr)
	}
	servers := parityServers(t)
	for _, surface := range []string{"stdio", "http", "cli"} {
		lists.Store(0)
		var m map[string]any
		if surface == "cli" {
			exit, _, stderr := create()
			e, ok := errorEnvelope(stderr)
			if exit != 1 || !ok || e.Reason != "USAGE" {
				t.Fatalf("CLI exit=%d: %s", exit, stderr)
			}
			m = e.Details
		} else {
			args := map[string]any{"name": "web", "specification_id": parityPGSpec, "confirmed": true}
			var raw []byte
			if surface == "stdio" {
				raw = stdioRaw(t, servers.stdio, "pg_create", args)
			} else {
				raw = httpRaw(t, servers.http, "pg_create", args)
			}
			reply, _ := roDecode(t, raw)
			if json.Unmarshal([]byte(reply.text), &m) != nil || !reply.isErr || m["reason"] != "USAGE" {
				t.Fatalf("%s: %s", surface, reply.text)
			}
		}
		if m["existing_id"] != parityVM || posts.Load() != 1 || lists.Load() != 1 {
			t.Errorf("%s: %v posts=%d lists=%d", surface, m, posts.Load(), lists.Load())
		}
	}
}
