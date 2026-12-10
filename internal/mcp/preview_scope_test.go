// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/provision"
)

type interleavingFIPCloud struct {
	provisionCloud
	fipMu   sync.Mutex
	fips    []*provision.FloatingIP
	created []string
}

func (c *interleavingFIPCloud) ListFloatingIPs(context.Context, string) ([]*provision.FloatingIP, error) {
	c.fipMu.Lock()
	defer c.fipMu.Unlock()
	out := make([]*provision.FloatingIP, len(c.fips))
	copy(out, c.fips)
	return out, nil
}

func (c *interleavingFIPCloud) CreateFloatingIP(ctx context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	c.fipMu.Lock()
	c.created = append(c.created, req.Name)
	c.fipMu.Unlock()
	return c.provisionCloud.CreateFloatingIP(ctx, req)
}

// MEDIUM 3: Two interleaving HTTP MCP sessions sharing one Registry keep their
// last preview signatures isolated: Client B previewing an updated floating IP
// name must not overwrite Client A's remembered preview signature.
func TestHTTP_InterleavingClientsPreviewSigIsolated(t *testing.T) {
	cloud := &interleavingFIPCloud{}
	srv := provisionServer(t, cloud)
	h := NewHTTPHandler(srv, HTTPOptions{BearerToken: testToken})
	ts := httptest.NewServer(h)
	t.Cleanup(func() {
		h.Close()
		ts.Close()
	})

	openSession := func() string {
		resp := post(t, ts, initBody, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("initialize status = %d", resp.StatusCode)
		}
		sid := resp.Header.Get(headerSessionID)
		if sid == "" {
			t.Fatal("initialize returned empty Mcp-Session-Id")
		}
		return sid
	}
	callTool := func(sid string, id int, args map[string]any) (map[string]any, string) {
		t.Helper()
		rawArgs, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		reqBody, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      "provision",
				"arguments": json.RawMessage(rawArgs),
			},
		})
		resp := post(t, ts, string(reqBody), map[string]string{headerSessionID: sid})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("tools/call status = %d", resp.StatusCode)
		}
		var rpc struct {
			Result struct {
				Content []struct{ Text string }
				IsError bool
			}
		}
		decodeBody(t, resp, &rpc)
		if len(rpc.Result.Content) != 1 {
			t.Fatalf("unexpected content: %+v", rpc)
		}
		text := rpc.Result.Content[0].Text
		var obj map[string]any
		if err := json.Unmarshal([]byte(text), &obj); err != nil {
			t.Fatalf("decode tool answer %q: %v", text, err)
		}
		return obj, text
	}

	sessA := openSession()
	sessB := openSession()
	if sessA == sessB {
		t.Fatalf("expected distinct sessions, got %q", sessA)
	}

	baseName := provision.DefaultBootFIPName("web")
	nextName := provision.NextFIPName(baseName, 1)
	ownerMeta := map[string]any{"public_key": provisionOwnerKey}

	// 1. Client A previews -> sees baseName.
	prevA, rawA := callTool(sessA, 1, map[string]any{"name": "web", "image_metadata": ownerMeta})
	if prevA["status"] != "confirmation_required" || !strings.Contains(rawA, baseName) {
		t.Fatalf("client A preview = %s, want confirmation_required with %q", rawA, baseName)
	}

	// 2. Cloud state changes: baseName is now occupied by another VM.
	cloud.fipMu.Lock()
	cloud.fips = []*provision.FloatingIP{{ID: "fip-busy", Name: baseName, IPAddress: "203.0.113.44", State: "in_use", VM: json.RawMessage(`{"id":"vm-other"}`)}}
	cloud.fipMu.Unlock()

	// 3. Client B previews -> sees nextName. This must NOT overwrite Client A's signature!
	prevB, rawB := callTool(sessB, 2, map[string]any{"name": "web", "image_metadata": ownerMeta})
	if prevB["status"] != "confirmation_required" || !strings.Contains(rawB, nextName) {
		t.Fatalf("client B preview = %s, want confirmation_required with %q", rawB, nextName)
	}

	// 4. Client A confirms with stale approval for baseName -> MUST get updated preview, 0 POSTs!
	driftA, rawDriftA := callTool(sessA, 3, map[string]any{"name": "web", "image_metadata": ownerMeta, "confirmed": true})
	if driftA["status"] != "confirmation_required" || !strings.Contains(rawDriftA, nextName) {
		t.Fatalf("client A stale confirm = %s, want confirmation_required with %q", rawDriftA, nextName)
	}
	cloud.mu.Lock()
	writesAfterA := cloud.vmCreates + cloud.fipCreates
	cloud.mu.Unlock()
	if writesAfterA != 0 {
		t.Fatalf("client A stale confirm caused %d writes, want 0", writesAfterA)
	}

	// 5. Client B confirms -> matches Client B's preview (nextName) and succeeds!
	doneB, rawDoneB := callTool(sessB, 4, map[string]any{"name": "web", "image_metadata": ownerMeta, "confirmed": true})
	if doneB["status"] == "confirmation_required" || doneB["status"] == "error" {
		t.Fatalf("client B confirm failed: %s", rawDoneB)
	}
	cloud.fipMu.Lock()
	created := append([]string(nil), cloud.created...)
	cloud.fipMu.Unlock()
	if len(created) != 1 || created[0] != nextName {
		t.Fatalf("created FIPs = %v, want [%s]", created, nextName)
	}
}
