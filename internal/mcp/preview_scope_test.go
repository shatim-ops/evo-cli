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
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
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

// Two interleaving HTTP MCP sessions sharing one Registry keep their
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
	driftA, rawDriftA := callTool(sessA, 3, map[string]any{"name": "web", "image_metadata": ownerMeta, "confirmed": true, "preview_id": prevA["preview_id"]})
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
	doneB, rawDoneB := callTool(sessB, 4, map[string]any{"name": "web", "image_metadata": ownerMeta, "confirmed": true, "preview_id": prevB["preview_id"]})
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

// Two stateless HTTP clients (no Mcp-Session-Id) must not share a single
// preview signature slot, and an expired session preview must not confirm
// silently without re-checking the updated preview.
func TestHTTP_StatelessClientsIsolatedAndExpiredPreviewReconfirms(t *testing.T) {
	callTool := func(t *testing.T, ts *httptest.Server, headers map[string]string, id int, args map[string]any) (map[string]any, string) {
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
		resp := post(t, ts, string(reqBody), headers)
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

	t.Run("two_stateless_clients_do_not_overwrite_each_other", func(t *testing.T) {
		cloud := &interleavingFIPCloud{}
		srv := provisionServer(t, cloud)
		h := NewHTTPHandler(srv, HTTPOptions{BearerToken: testToken})
		ts := httptest.NewServer(h)
		t.Cleanup(func() {
			h.Close()
			ts.Close()
		})

		baseName := provision.DefaultBootFIPName("web")
		nextName := provision.NextFIPName(baseName, 1)
		ownerMeta := map[string]any{"public_key": provisionOwnerKey}

		// Client A (stateless, no Mcp-Session-Id) previews -> sees baseName.
		prevA, rawA := callTool(t, ts, nil, 1, map[string]any{"name": "web", "image_metadata": ownerMeta})
		if prevA["status"] != "confirmation_required" || !strings.Contains(rawA, baseName) {
			t.Fatalf("stateless client A preview = %s, want confirmation_required with %q", rawA, baseName)
		}

		// Cloud state changes: baseName is now occupied by another VM.
		cloud.fipMu.Lock()
		cloud.fips = []*provision.FloatingIP{{ID: "fip-busy", Name: baseName, IPAddress: "203.0.113.44", State: "in_use", VM: json.RawMessage(`{"id":"vm-other"}`)}}
		cloud.fipMu.Unlock()

		// Client B (also stateless, no Mcp-Session-Id) previews -> sees nextName.
		// This must not overwrite Client A's remembered preview.
		prevB, rawB := callTool(t, ts, nil, 2, map[string]any{"name": "web", "image_metadata": ownerMeta})
		if prevB["status"] != "confirmation_required" || !strings.Contains(rawB, nextName) {
			t.Fatalf("stateless client B preview = %s, want confirmation_required with %q", rawB, nextName)
		}

		// Client A sends confirmed=true (stateless) -> must get confirmation_required, 0 writes.
		driftA, rawDriftA := callTool(t, ts, nil, 3, map[string]any{"name": "web", "image_metadata": ownerMeta, "confirmed": true})
		if driftA["status"] != "confirmation_required" || !strings.Contains(rawDriftA, nextName) {
			t.Fatalf("stateless client A stale confirm = %s, want confirmation_required with %q", rawDriftA, nextName)
		}
		cloud.mu.Lock()
		writesAfterA := cloud.vmCreates + cloud.fipCreates
		cloud.mu.Unlock()
		if writesAfterA != 0 {
			t.Fatalf("stateless client A stale confirm caused %d writes, want 0", writesAfterA)
		}
	})

	t.Run("expired_preview_requires_fresh_confirmation", func(t *testing.T) {
		now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
		oldNow := clock.Now
		clock.Now = func() time.Time { return now }
		t.Cleanup(func() { clock.Now = oldNow })

		cloud := &interleavingFIPCloud{}
		srv := provisionServer(t, cloud)
		h := NewHTTPHandler(srv, HTTPOptions{BearerToken: testToken})
		ts := httptest.NewServer(h)
		t.Cleanup(func() {
			h.Close()
			ts.Close()
		})

		resp := post(t, ts, initBody, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("initialize status = %d", resp.StatusCode)
		}
		sid := resp.Header.Get(headerSessionID)
		if sid == "" {
			t.Fatal("initialize returned empty Mcp-Session-Id")
		}
		hdr := map[string]string{headerSessionID: sid}

		baseName := provision.DefaultBootFIPName("web")
		nextName := provision.NextFIPName(baseName, 1)
		ownerMeta := map[string]any{"public_key": provisionOwnerKey}

		// Preview succeeds at t=0.
		prev, rawPrev := callTool(t, ts, hdr, 1, map[string]any{"name": "web", "image_metadata": ownerMeta})
		if prev["status"] != "confirmation_required" || !strings.Contains(rawPrev, baseName) {
			t.Fatalf("initial preview = %s, want confirmation_required with %q", rawPrev, baseName)
		}

		// Advance past TTL and change cloud state.
		now = now.Add(20 * time.Minute)
		cloud.fipMu.Lock()
		cloud.fips = []*provision.FloatingIP{{ID: "fip-busy", Name: baseName, IPAddress: "203.0.113.45", State: "in_use", VM: json.RawMessage(`{"id":"vm-other"}`)}}
		cloud.fipMu.Unlock()

		// Expired confirmation must NOT pass silently; 0 writes and updated preview returned.
		expiredAns, rawExpired := callTool(t, ts, hdr, 2, map[string]any{"name": "web", "image_metadata": ownerMeta, "confirmed": true, "preview_id": prev["preview_id"]})
		if expiredAns["status"] != "confirmation_required" || !strings.Contains(rawExpired, nextName) {
			t.Fatalf("expired confirm = %s, want confirmation_required with %q", rawExpired, nextName)
		}
		cloud.mu.Lock()
		writesAfterExpired := cloud.vmCreates + cloud.fipCreates
		cloud.mu.Unlock()
		if writesAfterExpired != 0 {
			t.Fatalf("expired confirm caused %d writes, want 0", writesAfterExpired)
		}

		// Confirming the refreshed preview succeeds with nextName.
		done, rawDone := callTool(t, ts, hdr, 3, map[string]any{"name": "web", "image_metadata": ownerMeta, "confirmed": true, "preview_id": expiredAns["preview_id"]})
		if done["status"] == "confirmation_required" || done["status"] == "error" {
			t.Fatalf("confirm after refreshed preview failed: %s", rawDone)
		}
		cloud.fipMu.Lock()
		created := append([]string(nil), cloud.created...)
		cloud.fipMu.Unlock()
		if len(created) != 1 || created[0] != nextName {
			t.Fatalf("created FIPs = %v, want [%s]", created, nextName)
		}
	})

	t.Run("stateless_client_b_refresh_does_not_authorize_client_a_and_restart_rejects_token", func(t *testing.T) {
		cloud := &interleavingFIPCloud{}
		srv := provisionServer(t, cloud)
		h := NewHTTPHandler(srv, HTTPOptions{BearerToken: testToken})
		ts := httptest.NewServer(h)
		t.Cleanup(func() {
			h.Close()
			ts.Close()
		})

		baseName := provision.DefaultBootFIPName("web")
		nextName := provision.NextFIPName(baseName, 1)
		ownerMeta := map[string]any{"public_key": provisionOwnerKey}

		// Client A (stateless) previews -> sees baseName and receives preview_token.
		prevA, rawA := callTool(t, ts, nil, 1, map[string]any{"name": "web", "image_metadata": ownerMeta})
		tokA, _ := prevA["preview_token"].(string)
		if prevA["status"] != "confirmation_required" || !strings.Contains(rawA, baseName) || tokA == "" {
			t.Fatalf("stateless client A preview = %s, want confirmation_required with %q and preview_token", rawA, baseName)
		}

		// Cloud state changes: baseName is now occupied by another VM.
		cloud.fipMu.Lock()
		cloud.fips = []*provision.FloatingIP{{ID: "fip-busy", Name: baseName, IPAddress: "203.0.113.46", State: "in_use", VM: json.RawMessage(`{"id":"vm-other"}`)}}
		cloud.fipMu.Unlock()

		// Client B (stateless) previews -> sees nextName and gets its own preview_token.
		prevB, rawB := callTool(t, ts, nil, 2, map[string]any{"name": "web", "image_metadata": ownerMeta})
		tokB, _ := prevB["preview_token"].(string)
		if prevB["status"] != "confirmation_required" || !strings.Contains(rawB, nextName) || tokB == "" || tokB == tokA {
			t.Fatalf("stateless client B preview = %s, want confirmation_required with %q and distinct preview_token", rawB, nextName)
		}

		// Client B refreshes without token (gets conflict/updated preview) — must NOT erase Client A's entry.
		refreshB, rawRefreshB := callTool(t, ts, nil, 3, map[string]any{"name": "web", "image_metadata": ownerMeta, "confirmed": true})
		if refreshB["status"] != "confirmation_required" {
			t.Fatalf("stateless client B untokenized confirm = %s, want confirmation_required", rawRefreshB)
		}

		// Client A confirms with its stale tokenA -> must be rejected, 0 writes.
		driftATok, rawDriftATok := callTool(t, ts, nil, 4, map[string]any{"name": "web", "image_metadata": ownerMeta, "confirmed": true, "preview_token": tokA})
		if driftATok["status"] != "confirmation_required" || !strings.Contains(rawDriftATok, nextName) {
			t.Fatalf("stateless client A confirm with stale tokenA = %s, want confirmation_required with %q", rawDriftATok, nextName)
		}

		// Client A confirms WITHOUT token -> still sees conflict, 0 writes.
		driftANoTok, rawDriftANoTok := callTool(t, ts, nil, 5, map[string]any{"name": "web", "image_metadata": ownerMeta, "confirmed": true})
		if driftANoTok["status"] != "confirmation_required" || !strings.Contains(rawDriftANoTok, nextName) {
			t.Fatalf("stateless client A untokenized confirm after B refresh = %s, want confirmation_required with %q", rawDriftANoTok, nextName)
		}

		cloud.mu.Lock()
		writesBeforeB := cloud.vmCreates + cloud.fipCreates
		cloud.mu.Unlock()
		if writesBeforeB != 0 {
			t.Fatalf("stale stateless confirms caused %d writes, want 0", writesBeforeB)
		}

		// Simulate server restart (brand-new Server / Registry) with tokB from before restart:
		// must reject tokB as stale with 0 writes.
		srvRestarted := provisionServer(t, cloud)
		hRestarted := NewHTTPHandler(srvRestarted, HTTPOptions{BearerToken: testToken})
		tsRestarted := httptest.NewServer(hRestarted)
		t.Cleanup(func() {
			hRestarted.Close()
			tsRestarted.Close()
		})
		afterRestart, rawAfterRestart := callTool(t, tsRestarted, nil, 6, map[string]any{"name": "web", "image_metadata": ownerMeta, "confirmed": true, "preview_token": tokB})
		if afterRestart["status"] != "confirmation_required" {
			t.Fatalf("confirm with pre-restart preview_token = %s, want confirmation_required", rawAfterRestart)
		}
		cloud.mu.Lock()
		writesAfterRestart := cloud.vmCreates + cloud.fipCreates
		cloud.mu.Unlock()
		if writesAfterRestart != 0 {
			t.Fatalf("pre-restart preview_token caused %d writes, want 0", writesAfterRestart)
		}

		// Client B confirming with its valid tokenB on the live server succeeds with nextName.
		doneB, rawDoneB := callTool(t, ts, nil, 7, map[string]any{"name": "web", "image_metadata": ownerMeta, "confirmed": true, "preview_token": tokB})
		if doneB["status"] == "confirmation_required" || doneB["status"] == "error" {
			t.Fatalf("stateless client B confirm with valid tokenB failed: %s", rawDoneB)
		}
		cloud.fipMu.Lock()
		created := append([]string(nil), cloud.created...)
		cloud.fipMu.Unlock()
		if len(created) != 1 || created[0] != nextName {
			t.Fatalf("created FIPs = %v, want [%s]", created, nextName)
		}
	})

	t.Run("stateless_identical_preview_confirm_preserves_peer_and_next_args", func(t *testing.T) {
		cloud := &statelessUnnamedCloud{}
		srv := provisionServer(t, cloud)
		h := NewHTTPHandler(srv, HTTPOptions{BearerToken: testToken})
		ts := httptest.NewServer(h)
		t.Cleanup(func() {
			h.Close()
			ts.Close()
		})

		ownerMeta := map[string]any{"public_key": provisionOwnerKey}
		baseFIP := provision.DefaultBootFIPName("evo-vm")
		secondFIP := provision.DefaultBootFIPName("evo-vm-2")

		// 1. Stateless Client A previews unnamed provision (wait=false) -> evo-vm + tokA.
		prevA, rawA := callTool(t, ts, nil, 1, map[string]any{"wait": false, "image_metadata": ownerMeta})
		tokA, _ := prevA["preview_token"].(string)
		if prevA["status"] != "confirmation_required" || !strings.Contains(rawA, baseFIP) || tokA == "" {
			t.Fatalf("stateless client A preview = %s, want confirmation_required with %q and preview_token", rawA, baseFIP)
		}

		// 2. Stateless Client B previews identical unnamed provision -> same (key, sig), distinct tokB.
		prevB, rawB := callTool(t, ts, nil, 2, map[string]any{"wait": false, "image_metadata": ownerMeta})
		tokB, _ := prevB["preview_token"].(string)
		if prevB["status"] != "confirmation_required" || !strings.Contains(rawB, baseFIP) || tokB == "" || tokB == tokA {
			t.Fatalf("stateless client B preview = %s, want confirmation_required with %q and distinct preview_token", rawB, baseFIP)
		}

		// 3. Client A confirms with tokA -> creates 1 VM (evo-vm) and 1 FIP, returns creating + next_args.
		resA, rawResA := callTool(t, ts, nil, 3, map[string]any{"wait": false, "image_metadata": ownerMeta, "confirmed": true, "preview_token": tokA})
		if resA["status"] != "creating" || resA["name"] != "evo-vm" {
			t.Fatalf("stateless client A confirm = %s, want status=creating name=evo-vm", rawResA)
		}
		nextArgs, _ := resA["next_args"].(map[string]any)
		if nextArgs == nil {
			t.Fatalf("stateless client A creating response missing next_args: %s", rawResA)
		}
		cloud.mu.Lock()
		vmAfterA, fipAfterA := cloud.vmCreates, cloud.fipCreates
		cloud.mu.Unlock()
		if vmAfterA != 1 || fipAfterA != 1 {
			t.Fatalf("writes after client A = (vm=%d, fip=%d), want (1, 1)", vmAfterA, fipAfterA)
		}

		// 4. Client A's VM becomes active and Client A finishes it via next_args
		// over stateless HTTP -> succeeds with 0 extra VM/FIP creates, and evo-vm
		// is now a provisioned VM in the cloud list (so next unnamed is evo-vm-2).
		cloud.setFirstVMActive()
		finishA, rawFinishA := callTool(t, ts, nil, 4, nextArgs)
		if finishA["status"] == "confirmation_required" || finishA["status"] == "error" {
			t.Fatalf("stateless client A next_args failed: %s", rawFinishA)
		}
		cloud.mu.Lock()
		vmAfterFinishA, fipAfterFinishA := cloud.vmCreates, cloud.fipCreates
		cloud.mu.Unlock()
		if vmAfterFinishA != 1 || fipAfterFinishA != 1 {
			t.Fatalf("client A next_args caused extra writes: vm=%d fip=%d, want (1, 1)", vmAfterFinishA, fipAfterFinishA)
		}

		// 5. Client B confirms WITHOUT preview_token -> must get confirmation_required for evo-vm-2, 0 extra writes.
		driftNoTok, rawDriftNoTok := callTool(t, ts, nil, 5, map[string]any{"wait": false, "image_metadata": ownerMeta, "confirmed": true})
		if driftNoTok["status"] != "confirmation_required" || !strings.Contains(rawDriftNoTok, "evo-vm-2") || !strings.Contains(rawDriftNoTok, secondFIP) {
			t.Fatalf("stateless client B untokenized confirm = %s, want confirmation_required for evo-vm-2/%s", rawDriftNoTok, secondFIP)
		}

		// 6. Client B confirms WITH its stale tokB -> must get confirmation_required for evo-vm-2, 0 extra writes.
		driftTokB, rawDriftTokB := callTool(t, ts, nil, 6, map[string]any{"wait": false, "image_metadata": ownerMeta, "confirmed": true, "preview_token": tokB})
		if driftTokB["status"] != "confirmation_required" || !strings.Contains(rawDriftTokB, "evo-vm-2") || !strings.Contains(rawDriftTokB, secondFIP) {
			t.Fatalf("stateless client B stale tokB confirm = %s, want confirmation_required for evo-vm-2/%s", rawDriftTokB, secondFIP)
		}

		cloud.mu.Lock()
		vmFinal, fipFinal := cloud.vmCreates, cloud.fipCreates
		cloud.mu.Unlock()
		if vmFinal != 1 || fipFinal != 1 {
			t.Fatalf("client B stale confirms caused extra writes: vm=%d fip=%d, want (1, 1)", vmFinal, fipFinal)
		}
	})
}

type statelessUnnamedCloud struct {
	provisionCloud
	listMu sync.Mutex
	vms    []*provision.VM
	fips   []*provision.FloatingIP
}

func (c *statelessUnnamedCloud) CreateFloatingIP(ctx context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	f, err := c.provisionCloud.CreateFloatingIP(ctx, req)
	if err != nil {
		return nil, err
	}
	f.Name = req.Name
	c.listMu.Lock()
	c.fips = append(c.fips, f)
	c.listMu.Unlock()
	return f, nil
}

func (c *statelessUnnamedCloud) ListFloatingIPs(context.Context, string) ([]*provision.FloatingIP, error) {
	c.listMu.Lock()
	defer c.listMu.Unlock()
	out := make([]*provision.FloatingIP, len(c.fips))
	copy(out, c.fips)
	return out, nil
}

func (c *statelessUnnamedCloud) CreateVM(ctx context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
	vm, err := c.provisionCloud.CreateVM(ctx, req)
	if err != nil {
		return nil, err
	}
	vm.Name = req.Name
	c.listMu.Lock()
	c.vms = append(c.vms, &provision.VM{ID: vm.ID, Name: vm.Name, Status: "creating"})
	c.listMu.Unlock()
	return vm, nil
}

func (c *statelessUnnamedCloud) ListVMsInProject(context.Context, string) ([]*provision.VM, error) {
	c.listMu.Lock()
	defer c.listMu.Unlock()
	out := make([]*provision.VM, len(c.vms))
	for i, v := range c.vms {
		cp := *v
		out[i] = &cp
	}
	return out, nil
}

func (c *statelessUnnamedCloud) GetVM(_ context.Context, id string) (*provision.VM, error) {
	c.listMu.Lock()
	defer c.listMu.Unlock()
	for _, v := range c.vms {
		if v.ID == id {
			cp := *v
			return &cp, nil
		}
	}
	return &provision.VM{ID: id, Status: "active"}, nil
}

func (c *statelessUnnamedCloud) GetVMDetail(ctx context.Context, id string) (*provision.VMDetail, error) {
	vm, err := c.GetVM(ctx, id)
	if err != nil {
		return nil, err
	}
	return &provision.VMDetail{ID: vm.ID, Name: vm.Name, State: vm.Status}, nil
}

func (c *statelessUnnamedCloud) setFirstVMActive() {
	c.listMu.Lock()
	defer c.listMu.Unlock()
	if len(c.vms) > 0 {
		c.vms[0].Status = "active"
	}
}
