// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/confirm"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/mcp"
)

// End-to-end CLI and MCP stdio regression test: after a transport drop on
// POST /api/v1.1/vms leaves an open sent provision receipt while GET /api/v1/vms
// is temporarily empty, repeating with the prior --yes or confirmed=true must
// stop without sending a second POST (total POST /api/v1.1/vms == 1).
func TestProvisionLostCreate_NoDuplicatePOST_CLIAndMCP(t *testing.T) {
	setupLostCreateWorld := func(t *testing.T) (parityWorld, func() int, func(bool)) {
		t.Helper()
		w, _ := withJSONWorld(t)
		prevEngine := toolEngine
		toolEngine = func(o map[string]any) (*engine.Engine, error) {
			e, err := prevEngine(o)
			if err != nil {
				return nil, err
			}
			if jc, ok := e.Cloud.(jsonCloud); ok {
				e.Cloud = cutProvisionCloud{jsonCloud: jc}
			}
			return e, nil
		}
		t.Cleanup(func() { toolEngine = prevEngine })

		var mu sync.Mutex
		postCount := 0
		dropPost := true
		inner := w.rt.extra
		w.rt.extra = func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "compute.api.cloud.ru" {
				p := r.URL.Path
				switch {
				case r.Method == http.MethodPost && (p == "/api/v1.1/vms" || p == "/api/v1/vms"):
					mu.Lock()
					postCount++
					n := postCount
					drop := dropPost
					mu.Unlock()
					if drop {
						return nil, errors.New("connection reset by peer")
					}
					id := fmt.Sprintf("dddddddd-dddd-4ddd-8ddd-%012d", n)
					rec := httptest.NewRecorder()
					rec.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprintf(rec, `{"id":%q,"name":"qa-lost","state":"creating"}`, id)
					return rec.Result(), nil
				case r.Method == http.MethodGet && (strings.HasPrefix(p, "/api/v1/vms/") || strings.HasPrefix(p, "/api/v1.1/vms/")):
					id := p[strings.LastIndex(p, "/")+1:]
					rec := httptest.NewRecorder()
					rec.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprintf(rec, `{"id":%q,"name":"qa-lost","state":"creating"}`, id)
					return rec.Result(), nil
				case r.Method == http.MethodGet && (p == "/api/v1/vms" || p == "/api/v1.1/vms"):
					// Temporarily empty list while accepted VM is not yet listed.
					rec := httptest.NewRecorder()
					rec.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(rec, `{"items":[]}`)
					return rec.Result(), nil
				}
			}
			return inner(r)
		}
		getPosts := func() int {
			mu.Lock()
			defer mu.Unlock()
			return postCount
		}
		setDrop := func(v bool) {
			mu.Lock()
			dropPost = v
			mu.Unlock()
		}
		return w, getPosts, setDrop
	}

	t.Run("CLI --yes repeat while list is empty keeps POST==1", func(t *testing.T) {
		w, posts, setDrop := setupLostCreateWorld(t)
		dir := intent.Dir(w.dir)
		oldTTY, oldIn := confirm.StdinIsTTY, confirm.Stdin
		t.Cleanup(func() { confirm.StdinIsTTY, confirm.Stdin = oldTTY, oldIn })
		confirm.StdinIsTTY = func() bool { return false }

		newProcess()
		code, _, _ := runCLI(t, "", "--json", "--yes", "vm", "create", "qa-lost",
			"--meta", "public_key="+vmCreateOwnerKey, "--no-public-ip", "--wait=false")
		if code == 0 || posts() != 1 {
			t.Fatalf("first lost vm create: code=%d posts=%d, want non-zero and posts=1", code, posts())
		}
		if left := intent.Pending(dir); len(left) != 1 || !left[0].Sent {
			t.Fatalf("expected 1 open sent receipt, got %+v", left)
		}
		setDrop(false)

		// Repeat with original --yes while list is still empty: must exit 3 and keep POST == 1.
		for attempt := 1; attempt <= 2; attempt++ {
			newProcess()
			code, out, errOut := runCLI(t, "", "--json", "--yes", "vm", "create", "qa-lost",
				"--meta", "public_key="+vmCreateOwnerKey, "--no-public-ip", "--wait=false")
			if code != 3 || posts() != 1 {
				t.Fatalf("CLI repeat #%d with --yes: code=%d posts=%d, want code=3 posts=1\nstdout: %s\nstderr: %s",
					attempt, code, posts(), out, errOut)
			}
			if len(intent.Pending(dir)) != 1 {
				t.Fatalf("CLI repeat #%d must keep open receipt: %+v", attempt, intent.Pending(dir))
			}
		}

		// Interactive person saying 'n' sends nothing and keeps the open receipt.
		confirm.StdinIsTTY = func() bool { return true }
		confirm.Stdin = strings.NewReader("n\n")
		newProcess()
		code, _, _ = runCLI(t, "", "vm", "create", "qa-lost",
			"--meta", "public_key="+vmCreateOwnerKey, "--no-public-ip", "--wait=false")
		if code != 3 || posts() != 1 || len(intent.Pending(dir)) != 1 {
			t.Fatalf("interactive decline: code=%d posts=%d pending=%+v", code, posts(), intent.Pending(dir))
		}

		// Interactive person explicitly approving 'y' authorizes one new POST.
		confirm.Stdin = strings.NewReader("y\n")
		newProcess()
		code, out, errOut := runCLI(t, "", "vm", "create", "qa-lost",
			"--meta", "public_key="+vmCreateOwnerKey, "--no-public-ip", "--wait=false")
		if code != 0 || posts() != 2 {
			t.Fatalf("interactive approval: code=%d posts=%d, want code=0 posts=2\nstdout: %s\nstderr: %s", code, posts(), out, errOut)
		}
	})

	t.Run("MCP confirmed=true repeat while list is empty keeps POST==1", func(t *testing.T) {
		w, posts, setDrop := setupLostCreateWorld(t)
		dir := intent.Dir(w.dir)
		newProcess()
		agent := mcp.New(toolEngine, "fixture")
		declareStateDir(agent)

		args := map[string]any{
			"name":           "qa-lost",
			"no_public_ip":   true,
			"wait":           false,
			"image_metadata": map[string]any{"public_key": vmCreateOwnerKey},
			"confirmed":      true,
		}
		r1, _ := createWithApproval(t, agent, map[string]any{"name": "provision", "arguments": args})
		if !r1.isErr || posts() != 1 {
			t.Fatalf("initial MCP lost create: %+v posts=%d", r1, posts())
		}
		if left := intent.Pending(dir); len(left) != 1 || !left[0].Sent {
			t.Fatalf("expected 1 open sent receipt, got %+v", left)
		}
		setDrop(false)

		// Blind retry with confirmed=true must stop and keep POST == 1.
		r2, _ := (roServers{}).stdio(t, agent, "tools/call", map[string]any{"name": "provision", "arguments": args})
		if !r2.isErr || posts() != 1 {
			t.Fatalf("MCP repeat #1: expected error and posts=1, got %+v posts=%d", r2, posts())
		}
		var m2 map[string]any
		_ = json.Unmarshal([]byte(r2.text), &m2)
		interrupted, _ := m2["interrupted"].(map[string]any)
		token, _ := interrupted["retry_confirmation"].(string)
		if m2["status"] != "confirmation_required" || token == "" {
			t.Fatalf("MCP repeat #1 missing confirmation_required + retry_confirmation: %s", r2.text)
		}

		// Second blind retry without token still keeps POST == 1.
		r3, _ := (roServers{}).stdio(t, agent, "tools/call", map[string]any{"name": "provision", "arguments": args})
		if !r3.isErr || posts() != 1 {
			t.Fatalf("MCP repeat #2 without token must keep posts=1: %+v posts=%d", r3, posts())
		}

		// Explicit retry_confirmation authorizes one new POST.
		approvedArgs := copyArgs(args)
		approvedArgs["retry_confirmation"] = token
		approvedArgs["preview_id"] = parseObject(r3.text)["preview_id"]
		r4, _ := (roServers{}).stdio(t, agent, "tools/call", map[string]any{"name": "provision", "arguments": approvedArgs})
		if r4.isErr || posts() != 2 {
			t.Fatalf("MCP retry with explicit token failed: %+v posts=%d", r4, posts())
		}
	})
}

// End-to-end CLI and MCP regression test: confirmed deletion of a private VM
// with --release-ip=false / release_ip=false settles its own pending provision
// receipt (both with accepted_id and with a unique ID-less cut receipt) while
// leaving an identically named VM's receipt in another project untouched.
func TestPrivateVMDelete_ReleaseIPFalseSettlesOwnReceiptOnly_CLIAndMCP(t *testing.T) {
	const (
		projA = pvProject
		projB = "22222222-2222-4222-8222-222222222222"
		vmA   = "dddddddd-dddd-4ddd-8ddd-ddddddddd501"
		vmB   = "dddddddd-dddd-4ddd-8ddd-ddddddddd502"
	)

	for _, tc := range []struct {
		name           string
		withAcceptedID bool
		viaMCP         bool
	}{
		{"CLI unique name without accepted_id", false, false},
		{"CLI with accepted_id", true, false},
		{"MCP unique name without accepted_id", false, true},
		{"MCP with accepted_id", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, _ := withJSONWorld(t)
			prevEngine := toolEngine
			toolEngine = func(o map[string]any) (*engine.Engine, error) {
				e, err := prevEngine(o)
				if err != nil {
					return nil, err
				}
				if jc, ok := e.Cloud.(jsonCloud); ok {
					e.Cloud = cutProvisionCloud{jsonCloud: jc}
				}
				return e, nil
			}
			t.Cleanup(func() { toolEngine = prevEngine })

			var mu sync.Mutex
			vms := map[string]map[string]string{
				projA: {vmA: "qa-same"},
				projB: {vmB: "qa-same"},
			}
			inner := w.rt.extra
			w.rt.extra = func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "compute.api.cloud.ru" {
					p := r.URL.Path
					proj := r.URL.Query().Get("project_id")
					switch {
					case r.Method == http.MethodGet && (p == "/api/v1/vms" || p == "/api/v1.1/vms"):
						mu.Lock()
						items := []map[string]any{}
						for id, name := range vms[proj] {
							items = append(items, map[string]any{
								"id": id, "name": name, "state": "running",
								"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
								"flavor":            map[string]any{"id": pvFlavor, "name": "gen-2-4"},
								"interfaces": []any{map[string]any{
									"id": parityNIC, "name": "eth0", "type": "regular",
									"ip_address": "192.0.2.5", "primary": true, "state": "created",
								}},
							})
						}
						mu.Unlock()
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						_ = json.NewEncoder(rec).Encode(map[string]any{"items": items, "total": len(items)})
						return rec.Result(), nil
					case r.Method == http.MethodGet && (strings.HasPrefix(p, "/api/v1/vms/") || strings.HasPrefix(p, "/api/v1.1/vms/")):
						id := p[strings.LastIndex(p, "/")+1:]
						mu.Lock()
						name := ""
						for _, m := range vms {
							if n, ok := m[id]; ok {
								name = n
								break
							}
						}
						mu.Unlock()
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						if name == "" {
							rec.WriteHeader(http.StatusNotFound)
							_, _ = io.WriteString(rec, `{"detail":"vm not found"}`)
							return rec.Result(), nil
						}
						_, _ = fmt.Fprintf(rec, `{"id":%q,"name":%q,"state":"running"}`, id, name)
						return rec.Result(), nil
					case r.Method == http.MethodDelete && (strings.HasPrefix(p, "/api/v1/vms/") || strings.HasPrefix(p, "/api/v1.1/vms/")):
						id := p[strings.LastIndex(p, "/")+1:]
						mu.Lock()
						found := false
						if proj != "" {
							if _, ok := vms[proj][id]; ok {
								delete(vms[proj], id)
								found = true
							}
						} else {
							for _, m := range vms {
								if _, ok := m[id]; ok {
									delete(m, id)
									found = true
									break
								}
							}
						}
						mu.Unlock()
						rec := httptest.NewRecorder()
						if !found {
							rec.WriteHeader(http.StatusNotFound)
							return rec.Result(), nil
						}
						rec.WriteHeader(http.StatusNoContent)
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/floating-ips":
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
						return rec.Result(), nil
					}
				}
				return inner(r)
			}

			dir := intent.Dir(w.dir)
			eng, err := toolEngine(nil)
			if err != nil {
				t.Fatal(err)
			}
			fp := intent.KeyFingerprint(eng.Config.KeyID)
			t0 := clock.Now().Add(-2 * time.Minute)
			recAIn := intent.Intent{
				Tool: "provision", Name: "qa-same", ProjectID: projA,
				Key: eng.Maker(), KeyFingerprint: fp,
				PID: 999999, StartedAt: t0, Sent: true, Ended: true,
			}
			recBIn := intent.Intent{
				Tool: "provision", Name: "qa-same", ProjectID: projB,
				Key: eng.Maker(), KeyFingerprint: fp,
				PID: 999999, StartedAt: t0, Sent: true, Ended: true,
			}
			if tc.withAcceptedID {
				recAIn.AcceptedID = vmA
				recBIn.AcceptedID = vmB
			}
			recA, err := intent.Open(dir, recAIn)
			if err != nil {
				t.Fatal(err)
			}
			recB, err := intent.Open(dir, recBIn)
			if err != nil {
				t.Fatal(err)
			}

			if tc.viaMCP {
				t.Setenv("CLOUDRU_PROJECT_ID", projB)
				newProcess()
				agent := mcp.New(toolEngine, "fixture")
				declareStateDir(agent)
				reply, _ := (roServers{}).stdio(t, agent, "tools/call", map[string]any{
					"name": "destroy",
					"arguments": map[string]any{
						"vm_id":      vmB,
						"release_ip": false,
						"confirmed":  true,
					},
				})
				if reply.isErr || reply.rpcErr != "" || !strings.Contains(reply.text, `"ok"`) {
					t.Fatalf("MCP destroy(release_ip=false) failed: %+v", reply)
				}
			} else {
				newProcess()
				code, out, errOut := runCLI(t, "", "--json", "--yes", "vm", "delete", vmB,
					"--project-id", projB, "--release-ip=false")
				if code != 0 || !strings.Contains(out, `"ok"`) {
					t.Fatalf("CLI vm delete --release-ip=false failed (code=%d): %s %s", code, out, errOut)
				}
			}

			assertReceiptFilesAbsent(t, dir, recB.ID)
			assertReceiptPresent(t, dir, recA.ID)
			left := intent.Pending(dir)
			if len(left) != 1 || left[0].ID != recA.ID {
				t.Fatalf("expected only project A receipt %s left, got %+v", recA.ID, left)
			}
		})
	}
}

// End-to-end CLI regression test: after POST /api/v1.1/vms returns a VM UUID,
// repeated GET /api/v1/vms/<id> failures until poll timeout exit with
// VM_PROVISION_FAILED while preserving the open receipt with the exact same
// accepted_id and sent=true until explicit reconciliation or VM deletion.
func TestProvisionPollGETDropTimeout_KeepsAcceptedIDReceipt_CLI(t *testing.T) {
	const vmUUID = "dddddddd-dddd-4ddd-8ddd-ddddddddd601"
	w, _ := withJSONWorld(t)
	prevEngine := toolEngine
	toolEngine = func(o map[string]any) (*engine.Engine, error) {
		e, err := prevEngine(o)
		if err != nil {
			return nil, err
		}
		if jc, ok := e.Cloud.(jsonCloud); ok {
			e.Cloud = cutProvisionCloud{jsonCloud: jc}
		}
		e.Timings.VMPollTimeout = 80 * time.Millisecond
		e.Timings.VMPollInterval = 10 * time.Millisecond
		return e, nil
	}
	t.Cleanup(func() { toolEngine = prevEngine })

	var mu sync.Mutex
	dropGet := true
	vmPresent := false
	inner := w.rt.extra
	w.rt.extra = func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "compute.api.cloud.ru" {
			p := r.URL.Path
			switch {
			case r.Method == http.MethodPost && (p == "/api/v1.1/vms" || p == "/api/v1/vms"):
				mu.Lock()
				vmPresent = true
				mu.Unlock()
				rec := httptest.NewRecorder()
				rec.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(rec, `{"id":%q,"name":"qa-poll","state":"creating"}`, vmUUID)
				return rec.Result(), nil
			case r.Method == http.MethodGet && (strings.HasPrefix(p, "/api/v1/vms/") || strings.HasPrefix(p, "/api/v1.1/vms/")):
				mu.Lock()
				drop := dropGet
				present := vmPresent
				mu.Unlock()
				if drop {
					return nil, errors.New("connection reset by peer")
				}
				rec := httptest.NewRecorder()
				rec.Header().Set("Content-Type", "application/json")
				if !present {
					rec.WriteHeader(http.StatusNotFound)
					_, _ = io.WriteString(rec, `{"detail":"vm not found"}`)
					return rec.Result(), nil
				}
				_, _ = fmt.Fprintf(rec, `{"id":%q,"name":"qa-poll","state":"creating"}`, vmUUID)
				return rec.Result(), nil
			case r.Method == http.MethodGet && (p == "/api/v1/vms" || p == "/api/v1.1/vms"):
				mu.Lock()
				present := vmPresent && !dropGet
				mu.Unlock()
				rec := httptest.NewRecorder()
				rec.Header().Set("Content-Type", "application/json")
				if !present {
					_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
					return rec.Result(), nil
				}
				_ = json.NewEncoder(rec).Encode(map[string]any{"items": []map[string]any{{
					"id": vmUUID, "name": "qa-poll", "state": "creating",
					"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
					"flavor":            map[string]any{"id": pvFlavor, "name": "gen-2-4"},
					"interfaces": []any{map[string]any{
						"id": parityNIC, "name": "eth0", "type": "regular",
						"ip_address": "192.0.2.5", "primary": true, "state": "created",
					}},
				}}, "total": 1})
				return rec.Result(), nil
			case r.Method == http.MethodDelete && (strings.HasPrefix(p, "/api/v1/vms/") || strings.HasPrefix(p, "/api/v1.1/vms/")):
				mu.Lock()
				vmPresent = false
				mu.Unlock()
				rec := httptest.NewRecorder()
				rec.WriteHeader(http.StatusNoContent)
				return rec.Result(), nil
			case r.Method == http.MethodGet && p == "/api/v1/floating-ips":
				rec := httptest.NewRecorder()
				rec.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
				return rec.Result(), nil
			}
		}
		return inner(r)
	}

	newProcess()
	code, out, errOut := runCLI(t, "", "--json", "--yes", "vm", "create", "qa-poll",
		"--meta", "public_key="+vmCreateOwnerKey, "--no-public-ip", "--wait=true")
	if code != 1 || !strings.Contains(out+errOut, "VM_PROVISION_FAILED") {
		t.Fatalf("expected exit 1 VM_PROVISION_FAILED, got code=%d\nstdout: %s\nstderr: %s", code, out, errOut)
	}

	dir := intent.Dir(w.dir)
	pending := intent.Pending(dir)
	if len(pending) != 1 || pending[0].AcceptedID != vmUUID || !pending[0].Sent || !pending[0].Ended {
		t.Fatalf("expected preserved receipt with accepted_id=%s and sent=true, got %+v", vmUUID, pending)
	}
	recID := pending[0].ID

	// Next read warns with the same UUID.
	newProcess()
	listCode, _, listErr := runCLI(t, "", "--json", "vm", "list")
	if listCode != 0 || !strings.Contains(listErr, vmUUID) {
		t.Fatalf("expected vm list stderr warning naming %s (code=%d): %s", vmUUID, listCode, listErr)
	}

	// History records the same resource_id with outcome=unknown.
	lines := journalLines(t, w.dir)
	if !slices.ContainsFunc(lines, func(l history.Line) bool {
		return l.IntentID == recID && l.Outcome == history.Unknown && l.ResourceID == vmUUID
	}) {
		t.Fatalf("history missing unknown line for %s (vm %s): %+v", recID, vmUUID, lines)
	}

	// Confirmed VM delete (including --release-ip=false) closes the preserved receipt.
	mu.Lock()
	dropGet = false
	mu.Unlock()
	newProcess()
	delCode, delOut, delErr := runCLI(t, "", "--json", "--yes", "vm", "delete", vmUUID, "--release-ip=false")
	if delCode != 0 || !strings.Contains(delOut, `"ok"`) {
		t.Fatalf("vm delete failed (code=%d): %s %s", delCode, delOut, delErr)
	}
	assertReceiptFilesAbsent(t, dir, recID)
}

// End-to-end CLI and MCP regression tests for flip-list visibility ([] -> [VM]
// -> []) after a lost POST and unnamed MCP provision across seconds.
func TestProvisionAudit_FlipListCLIAndUnnamedMCP(t *testing.T) {
	t.Run("CLI --yes with [] -> [VM] -> [] list keeps POST==1", func(t *testing.T) {
		w, _ := withJSONWorld(t)
		prevEngine := toolEngine
		toolEngine = func(o map[string]any) (*engine.Engine, error) {
			e, err := prevEngine(o)
			if err != nil {
				return nil, err
			}
			if jc, ok := e.Cloud.(jsonCloud); ok {
				e.Cloud = cutProvisionCloud{jsonCloud: jc}
			}
			return e, nil
		}
		t.Cleanup(func() { toolEngine = prevEngine })

		const vmUUID = "dddddddd-dddd-4ddd-8ddd-ddddddddd901"
		var mu sync.Mutex
		postCount := 0
		dropPost := true
		listPhase := 0
		inner := w.rt.extra
		w.rt.extra = func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "compute.api.cloud.ru" {
				p := r.URL.Path
				switch {
				case r.Method == http.MethodPost && (p == "/api/v1.1/vms" || p == "/api/v1/vms"):
					mu.Lock()
					postCount++
					drop := dropPost
					mu.Unlock()
					if drop {
						return nil, errors.New("connection reset by peer")
					}
					rec := httptest.NewRecorder()
					rec.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprintf(rec, `{"id":%q,"name":"qa-flip","state":"creating"}`, vmUUID)
					return rec.Result(), nil
				case r.Method == http.MethodGet && (p == "/api/v1/vms" || p == "/api/v1.1/vms"):
					mu.Lock()
					phase := listPhase
					if phase == 1 {
						listPhase = 2
					}
					mu.Unlock()
					rec := httptest.NewRecorder()
					rec.Header().Set("Content-Type", "application/json")
					if phase == 1 {
						_, _ = fmt.Fprintf(rec, `{"items":[{"id":%q,"name":"qa-flip","state":"active"}]}`, vmUUID)
					} else {
						_, _ = io.WriteString(rec, `{"items":[]}`)
					}
					return rec.Result(), nil
				}
			}
			return inner(r)
		}

		oldTTY, oldIn := confirm.StdinIsTTY, confirm.Stdin
		t.Cleanup(func() { confirm.StdinIsTTY, confirm.Stdin = oldTTY, oldIn })
		confirm.StdinIsTTY = func() bool { return false }

		newProcess()
		code1, _, _ := runCLI(t, "", "--json", "--yes", "vm", "create", "qa-flip",
			"--meta", "public_key="+vmCreateOwnerKey, "--no-public-ip", "--wait=false")
		mu.Lock()
		p1 := postCount
		dropPost = false
		listPhase = 1
		mu.Unlock()
		if code1 == 0 || p1 != 1 {
			t.Fatalf("initial lost CLI create: code=%d posts=%d, want non-zero and posts=1", code1, p1)
		}

		// Repeat with --yes when vm_list flips [VM] -> []: must refuse without sending POST #2.
		newProcess()
		code2, out2, err2 := runCLI(t, "", "--json", "--yes", "vm", "create", "qa-flip",
			"--meta", "public_key="+vmCreateOwnerKey, "--no-public-ip", "--wait=false")
		mu.Lock()
		p2 := postCount
		mu.Unlock()
		if code2 == 0 || p2 != 1 {
			t.Fatalf("CLI --yes with flip-list sent duplicate POST: code=%d posts=%d\nstdout: %s\nstderr: %s", code2, p2, out2, err2)
		}
	})

	t.Run("MCP stdio unnamed provision repeat in next second keeps POST==1", func(t *testing.T) {
		w, _ := withJSONWorld(t)
		prevEngine := toolEngine
		toolEngine = func(o map[string]any) (*engine.Engine, error) {
			e, err := prevEngine(o)
			if err != nil {
				return nil, err
			}
			if jc, ok := e.Cloud.(jsonCloud); ok {
				e.Cloud = cutProvisionCloud{jsonCloud: jc}
			}
			return e, nil
		}
		t.Cleanup(func() { toolEngine = prevEngine })

		now := time.Date(2026, 12, 13, 13, 0, 0, 0, time.UTC)
		prevNow := clock.Now
		clock.Now = func() time.Time { return now }
		t.Cleanup(func() { clock.Now = prevNow })

		var mu sync.Mutex
		postCount := 0
		dropPost := true
		inner := w.rt.extra
		w.rt.extra = func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "compute.api.cloud.ru" {
				p := r.URL.Path
				switch {
				case r.Method == http.MethodPost && (p == "/api/v1.1/vms" || p == "/api/v1/vms"):
					mu.Lock()
					postCount++
					n := postCount
					drop := dropPost
					mu.Unlock()
					if drop {
						return nil, errors.New("connection reset by peer")
					}
					rec := httptest.NewRecorder()
					rec.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprintf(rec, `{"id":"dddddddd-dddd-4ddd-8ddd-%012d","name":"evo-next","state":"creating"}`, n)
					return rec.Result(), nil
				case r.Method == http.MethodGet && (p == "/api/v1/vms" || p == "/api/v1.1/vms"):
					rec := httptest.NewRecorder()
					rec.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(rec, `{"items":[]}`)
					return rec.Result(), nil
				}
			}
			return inner(r)
		}

		newProcess()
		agent := mcp.New(toolEngine, "fixture")
		declareStateDir(agent)

		args := map[string]any{
			"no_public_ip":   true,
			"wait":           false,
			"image_metadata": map[string]any{"public_key": vmCreateOwnerKey},
			"confirmed":      true,
		}
		r1, _ := createWithApproval(t, agent, map[string]any{"name": "provision", "arguments": args})
		mu.Lock()
		p1 := postCount
		dropPost = false
		mu.Unlock()
		if !r1.isErr || p1 != 1 {
			t.Fatalf("initial unnamed MCP create: err=%v posts=%d text=%s", r1.isErr, p1, r1.text)
		}

		// Retry in the next second without name: must require retry_confirmation and keep POST == 1.
		now = now.Add(2 * time.Second)
		r2, _ := (roServers{}).stdio(t, agent, "tools/call", map[string]any{"name": "provision", "arguments": args})
		mu.Lock()
		p2 := postCount
		mu.Unlock()
		var m2 map[string]any
		_ = json.Unmarshal([]byte(r2.text), &m2)
		interrupted, _ := m2["interrupted"].(map[string]any)
		token, _ := interrupted["retry_confirmation"].(string)
		if !r2.isErr || m2["status"] != "confirmation_required" || token == "" || p2 != 1 {
			t.Fatalf("unnamed MCP retry must stop with retry_confirmation and posts=1: err=%v posts=%d text=%s", r2.isErr, p2, r2.text)
		}
	})
}

// End-to-end CLI (RU, EN, --json) and MCP stdio regression test:
//   - deleting a public VM with floating IP using --release-ip=false /
//     release_ip=false leaves the floating IP in the project and keeps open
//     interrupted provision (ID-less and with accepted_id) and deploy receipts
//     open across all surfaces, preserving pending warnings and omitting a
//     closing create->deleted journal line;
//   - deleting a private VM without floating IP using release_ip=false closes
//     the open receipt;
//   - deleting a public VM with release_ip=true and confirmed FIP release
//     closes the open receipt and clears pending warnings.
func TestPublicVMDelete_ReleaseIPFalseKeepsOpenCreateReceipt_CLIAndMCP(t *testing.T) {
	const (
		vmID  = "00000009-1111-4111-8111-000000000009"
		fipID = "00000020-1111-4111-8111-000000000020"
		pubIP = "192.0.2.3"
	)

	type surfaceMode string
	const (
		surfCLIJSON surfaceMode = "cli_json"
		surfCLIRU   surfaceMode = "cli_ru"
		surfCLIEN   surfaceMode = "cli_en"
		surfMCP     surfaceMode = "mcp_stdio"
	)

	cases := []struct {
		name               string
		tool               string
		withAcceptedID     bool
		publicVM           bool
		fipOnlyOnInterface bool
		releaseIP          bool
		omitFIPTotal       bool
		surface            surfaceMode
		wantClosed         bool
	}{
		{"public provision accepted_id release_ip=false CLI JSON", "provision", true, true, false, false, false, surfCLIJSON, false},
		{"public provision accepted_id release_ip=false CLI RU", "provision", true, true, false, false, false, surfCLIRU, false},
		{"public provision accepted_id release_ip=false CLI EN", "provision", true, true, false, false, false, surfCLIEN, false},
		{"public provision accepted_id release_ip=false MCP stdio", "provision", true, true, false, false, false, surfMCP, false},
		{"public provision ID-less release_ip=false CLI JSON", "provision", false, true, false, false, false, surfCLIJSON, false},
		{"public provision ID-less release_ip=false MCP stdio", "provision", false, true, false, false, false, surfMCP, false},
		{"public provision interface-only FIP release_ip=false CLI JSON", "provision", true, true, true, false, false, surfCLIJSON, false},
		{"public provision interface-only FIP release_ip=false MCP stdio", "provision", true, true, true, false, false, surfMCP, false},
		{"public deploy release_ip=false CLI JSON", "deploy", true, true, false, false, false, surfCLIJSON, false},
		{"public deploy release_ip=false MCP stdio", "deploy", true, true, false, false, false, surfMCP, false},
		{"public deploy interface-only FIP release_ip=false CLI JSON", "deploy", true, true, true, false, false, surfCLIJSON, false},
		{"public deploy interface-only FIP release_ip=false MCP stdio", "deploy", true, true, true, false, false, surfMCP, false},
		{"private provision release_ip=false CLI JSON", "provision", true, false, false, false, false, surfCLIJSON, true},
		{"private provision release_ip=false MCP stdio", "provision", true, false, false, false, false, surfMCP, true},
		{"private provision missing FIP total CLI JSON", "provision", true, false, false, false, true, surfCLIJSON, false},
		{"public provision release_ip=true CLI JSON", "provision", true, true, false, true, false, surfCLIJSON, true},
		{"public provision release_ip=true MCP stdio", "provision", true, true, false, true, false, surfMCP, true},
		{"public provision release_ip=true missing FIP total MCP stdio", "provision", true, true, false, true, true, surfMCP, false},
		{"public deploy release_ip=true CLI JSON", "deploy", true, true, false, true, false, surfCLIJSON, true},
		{"public deploy release_ip=true MCP stdio", "deploy", true, true, false, true, false, surfMCP, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w, _ := withJSONWorld(t)
			prevEngine := toolEngine
			toolEngine = func(o map[string]any) (*engine.Engine, error) {
				e, err := prevEngine(o)
				if err != nil {
					return nil, err
				}
				if jc, ok := e.Cloud.(jsonCloud); ok {
					e.Cloud = cutProvisionCloud{jsonCloud: jc}
				}
				return e, nil
			}
			t.Cleanup(func() { toolEngine = prevEngine })

			var mu sync.Mutex
			vmAlive := true
			fipAlive := tc.publicVM
			fipDeletes := 0
			inner := w.rt.extra
			w.rt.extra = func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "compute.api.cloud.ru" {
					p := r.URL.Path
					switch {
					case r.Method == http.MethodGet && (p == "/api/v1/vms" || p == "/api/v1.1/vms"):
						mu.Lock()
						alive := vmAlive
						hasFIP := fipAlive
						mu.Unlock()
						items := []map[string]any{}
						if alive {
							iface := map[string]any{
								"id": parityNIC, "name": "eth0", "type": "regular",
								"ip_address": "10.0.0.15", "primary": true, "state": "created",
							}
							if hasFIP && !tc.fipOnlyOnInterface {
								iface["floating_ip"] = map[string]any{
									"id": fipID, "name": "fip-qa-test-1", "ip_address": pubIP, "state": "in_use",
								}
							}
							row := map[string]any{
								"id": vmID, "name": "qa-test", "state": "running",
								"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
								"flavor":            map[string]any{"id": pvFlavor, "name": "gen-2-4"},
								"interfaces":        []any{iface},
							}
							items = append(items, row)
						}
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						_ = json.NewEncoder(rec).Encode(map[string]any{"items": items, "total": len(items)})
						return rec.Result(), nil
					case r.Method == http.MethodGet && (strings.HasPrefix(p, "/api/v1/vms/") || strings.HasPrefix(p, "/api/v1.1/vms/")):
						id := p[strings.LastIndex(p, "/")+1:]
						mu.Lock()
						alive := vmAlive && id == vmID
						mu.Unlock()
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						if !alive {
							rec.WriteHeader(http.StatusNotFound)
							_, _ = io.WriteString(rec, `{"detail":"vm not found"}`)
							return rec.Result(), nil
						}
						_, _ = fmt.Fprintf(rec, `{"id":%q,"name":"qa-test","state":"running"}`, vmID)
						return rec.Result(), nil
					case r.Method == http.MethodDelete && (strings.HasPrefix(p, "/api/v1/vms/") || strings.HasPrefix(p, "/api/v1.1/vms/")):
						id := p[strings.LastIndex(p, "/")+1:]
						mu.Lock()
						ok := vmAlive && id == vmID
						if ok {
							vmAlive = false
						}
						mu.Unlock()
						rec := httptest.NewRecorder()
						if !ok {
							rec.WriteHeader(http.StatusNotFound)
							return rec.Result(), nil
						}
						rec.WriteHeader(http.StatusNoContent)
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/floating-ips":
						mu.Lock()
						hasFIP := fipAlive
						alive := vmAlive
						mu.Unlock()
						items := []map[string]any{}
						if hasFIP {
							row := map[string]any{
								"id": fipID, "name": "fip-qa-test-1", "ip_address": pubIP,
							}
							if alive {
								row["state"] = "in_use"
								if tc.fipOnlyOnInterface {
									row["name"] = "user-custom-fip"
									row["interface"] = map[string]any{"id": parityNIC, "name": "eth0"}
								} else {
									row["vm"] = map[string]any{"id": vmID, "name": "qa-test"}
								}
							} else {
								row["state"] = "available"
							}
							items = append(items, row)
						}
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						payload := map[string]any{"items": items}
						if !tc.omitFIPTotal {
							payload["total"] = len(items)
						}
						_ = json.NewEncoder(rec).Encode(payload)
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/floating-ips/"+fipID:
						mu.Lock()
						hasFIP := fipAlive
						alive := vmAlive
						mu.Unlock()
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						if !hasFIP {
							rec.WriteHeader(http.StatusNotFound)
							_, _ = io.WriteString(rec, `[{"code":"floating_ip_not_found","message":"floating IP not found"}]`)
							return rec.Result(), nil
						}
						if alive {
							_, _ = fmt.Fprintf(rec, `{"id":%q,"name":"fip-qa-test-1","ip_address":%q,"state":"in_use","vm":{"id":%q}}`, fipID, pubIP, vmID)
						} else {
							_, _ = fmt.Fprintf(rec, `{"id":%q,"name":"fip-qa-test-1","ip_address":%q,"state":"available"}`, fipID, pubIP)
						}
						return rec.Result(), nil
					case r.Method == http.MethodDelete && p == "/api/v1/floating-ips/"+fipID:
						mu.Lock()
						fipDeletes++
						ok := fipAlive
						fipAlive = false
						mu.Unlock()
						rec := httptest.NewRecorder()
						if !ok {
							rec.WriteHeader(http.StatusNotFound)
							return rec.Result(), nil
						}
						rec.WriteHeader(http.StatusNoContent)
						return rec.Result(), nil
					}
				}
				return inner(r)
			}

			dir := intent.Dir(w.dir)
			eng, err := toolEngine(nil)
			if err != nil {
				t.Fatal(err)
			}
			openIn := intent.Intent{
				Tool:           tc.tool,
				Name:           "qa-test",
				ProjectID:      pvProject,
				Key:            eng.Maker(),
				KeyFingerprint: intent.KeyFingerprint(eng.Config.KeyID),
				PID:            999999,
				StartedAt:      clock.Now().Add(-2 * time.Minute),
				Sent:           true,
				Ended:          true,
			}
			if tc.withAcceptedID {
				openIn.AcceptedID = vmID
			}
			opened, err := intent.Open(dir, openIn)
			if err != nil {
				t.Fatal(err)
			}

			switch tc.surface {
			case surfCLIJSON:
				newProcess()
				code, out, errOut := runCLI(t, "", "--json", "--yes", "vm", "delete", vmID, fmt.Sprintf("--release-ip=%t", tc.releaseIP))
				if code != 0 || !strings.Contains(out, `"ok"`) {
					t.Fatalf("CLI --json vm delete failed (code=%d):\nstdout: %s\nstderr: %s", code, out, errOut)
				}
				if strings.Contains(out, "_floating_ip_retained") {
					t.Errorf("internal _floating_ip_retained leaked into CLI JSON: %s", out)
				}
			case surfCLIRU:
				t.Setenv("EVO_LANG", "ru")
				newProcess()
				code, out, errOut := runCLI(t, "", "--yes", "vm", "delete", vmID, fmt.Sprintf("--release-ip=%t", tc.releaseIP))
				if code != 0 {
					t.Fatalf("CLI RU vm delete failed (code=%d):\nstdout: %s\nstderr: %s", code, out, errOut)
				}
			case surfCLIEN:
				t.Setenv("EVO_LANG", "en")
				newProcess()
				code, out, errOut := runCLI(t, "", "--yes", "vm", "delete", vmID, fmt.Sprintf("--release-ip=%t", tc.releaseIP))
				if code != 0 {
					t.Fatalf("CLI EN vm delete failed (code=%d):\nstdout: %s\nstderr: %s", code, out, errOut)
				}
			case surfMCP:
				newProcess()
				agent := mcp.New(toolEngine, "fixture")
				declareStateDir(agent)
				reply, _ := (roServers{}).stdio(t, agent, "tools/call", map[string]any{
					"name": "destroy",
					"arguments": map[string]any{
						"vm_id":      vmID,
						"release_ip": tc.releaseIP,
						"confirmed":  true,
					},
				})
				if reply.isErr || reply.rpcErr != "" || !strings.Contains(reply.text, `"ok"`) {
					t.Fatalf("MCP destroy failed: %+v", reply)
				}
				if strings.Contains(reply.text, "_floating_ip_retained") {
					t.Errorf("internal _floating_ip_retained leaked into MCP output: %s", reply.text)
				}
			}

			mu.Lock()
			gotFIPDeletes := fipDeletes
			gotFIPAlive := fipAlive
			mu.Unlock()
			if tc.publicVM && !tc.releaseIP {
				if gotFIPDeletes != 0 || !gotFIPAlive {
					t.Fatalf("release_ip=false must leave floating IP in project: deletes=%d alive=%t", gotFIPDeletes, gotFIPAlive)
				}
			}
			if tc.publicVM && tc.releaseIP {
				if tc.omitFIPTotal {
					if gotFIPDeletes != 0 || !gotFIPAlive {
						t.Fatalf("incomplete floating-ips list must not delete floating IP: deletes=%d alive=%t", gotFIPDeletes, gotFIPAlive)
					}
				} else if gotFIPDeletes != 1 || gotFIPAlive {
					t.Fatalf("release_ip=true must delete floating IP: deletes=%d alive=%t", gotFIPDeletes, gotFIPAlive)
				}
			}

			if tc.wantClosed {
				assertReceiptFilesAbsent(t, dir, opened.ID)
				if left := intent.Pending(dir); len(left) != 0 {
					t.Fatalf("expected receipt closed, got %+v", left)
				}
			} else {
				assertReceiptPresent(t, dir, opened.ID)
				left := intent.Pending(dir)
				if tc.omitFIPTotal {
					hasOpened := false
					hasUnknownDestroy := false
					for _, rec := range left {
						if rec.ID == opened.ID {
							hasOpened = true
						}
						if rec.Tool == "destroy" && rec.FloatingIPRetained && rec.RetainedFloatingIPUnknown {
							hasUnknownDestroy = true
						}
					}
					if len(left) != 2 || !hasOpened || !hasUnknownDestroy {
						t.Fatalf("incomplete floating-ips list must keep both create receipt %s and unknown-retained destroy receipt, got %+v", opened.ID, left)
					}
				} else {
					hasOpened := slices.ContainsFunc(left, func(rec intent.Intent) bool { return rec.ID == opened.ID })
					hasRetainedDestroy := slices.ContainsFunc(left, func(rec intent.Intent) bool {
						return rec.Tool == "destroy" && rec.FloatingIPRetained && slices.Contains(rec.RetainedFloatingIPIDs, fipID)
					})
					if len(left) != 2 || !hasOpened || !hasRetainedDestroy {
						t.Fatalf("expected create receipt %s and retained-FIP destroy receipt (%s) to remain open, got %+v", opened.ID, fipID, left)
					}
				}
			}

			// Verify CLI doctor --json warning parity.
			newProcess()
			docCode, docOut, docErr := runCLI(t, "", "--json", "doctor")
			if docCode != 0 {
				t.Fatalf("doctor --json failed (code=%d): %s %s", docCode, docOut, docErr)
			}
			if hasPend := doctorHasPending(t, docOut); hasPend == tc.wantClosed {
				t.Errorf("doctorHasPending = %t, want %t:\n%s", hasPend, !tc.wantClosed, docOut)
			}

			// Verify MCP vm_list pending_operations parity.
			newProcess()
			agent := mcp.New(toolEngine, "fixture")
			declareStateDir(agent)
			listReply, _ := (roServers{}).stdio(t, agent, "tools/call", map[string]any{
				"name":      "vm_list",
				"arguments": map[string]any{},
			})
			if listReply.isErr || listReply.rpcErr != "" {
				t.Fatalf("MCP vm_list failed: %+v", listReply)
			}
			hasMCPPending := strings.Contains(listReply.text, "pending_operations")
			if hasMCPPending == tc.wantClosed {
				t.Errorf("MCP vm_list pending_operations=%t, want %t:\n%s", hasMCPPending, !tc.wantClosed, listReply.text)
			}

			// Verify CLI history --json records no closing create->deleted when FIP retained.
			newProcess()
			histCode, histOut, histErr := runCLI(t, "", "--json", "history")
			if histCode != 0 {
				t.Fatalf("history --json failed (code=%d): %s %s", histCode, histOut, histErr)
			}
			var hist struct {
				Lines []struct {
					Tool    string `json:"tool"`
					Outcome string `json:"outcome"`
				} `json:"lines"`
			}
			if err := json.Unmarshal([]byte(histOut), &hist); err != nil {
				t.Fatalf("decode history JSON: %v\n%s", err, histOut)
			}
			hasClosingCreate := false
			for _, l := range hist.Lines {
				if l.Tool == tc.tool && l.Outcome == "deleted" {
					hasClosingCreate = true
				}
			}
			if hasClosingCreate != tc.wantClosed {
				t.Errorf("history closing %s->deleted = %t, want %t:\n%s", tc.tool, hasClosingCreate, tc.wantClosed, histOut)
			}
		})
	}
}

// Corrupted or unreadable intent receipt files in an accessible intents
// directory must fail closed on both CLI (--yes) and MCP (confirmed=true),
// sending zero VM create POST requests.
func TestProvisionRetry_CorruptedOrUnreadableReceiptBlocksCreate_CLIAndMCP(t *testing.T) {
	for _, mode := range []string{"truncated_json_with_valid", "unreadable_0000", "directory_at_receipt_path"} {
		for _, surface := range []string{"cli_yes", "mcp_confirmed"} {
			t.Run(mode+"/"+surface, func(t *testing.T) {
				w, _ := withJSONWorld(t)
				prevEngine := toolEngine
				toolEngine = func(o map[string]any) (*engine.Engine, error) {
					e, err := prevEngine(o)
					if err != nil {
						return nil, err
					}
					if jc, ok := e.Cloud.(jsonCloud); ok {
						e.Cloud = cutProvisionCloud{jsonCloud: jc}
					}
					return e, nil
				}
				t.Cleanup(func() { toolEngine = prevEngine })

				var mu sync.Mutex
				createPosts := 0
				inner := w.rt.extra
				w.rt.extra = func(r *http.Request) (*http.Response, error) {
					if r.URL.Host == "compute.api.cloud.ru" && r.Method == http.MethodPost &&
						(r.URL.Path == "/api/v1/vms" || r.URL.Path == "/api/v1.1/vms") {
						mu.Lock()
						createPosts++
						mu.Unlock()
					}
					return inner(r)
				}

				dir := intent.Dir(w.dir)
				eng, err := toolEngine(nil)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				if mode == "truncated_json_with_valid" {
					if _, err := intent.Open(dir, intent.Intent{
						Tool:           "provision",
						Name:           "other-vm",
						ProjectID:      pvProject,
						Key:            eng.Maker(),
						KeyFingerprint: intent.KeyFingerprint(eng.Config.KeyID),
						PID:            999999,
						StartedAt:      clock.Now().Add(-2 * time.Minute),
						Sent:           true,
						Ended:          true,
					}); err != nil {
						t.Fatal(err)
					}
				}
				badPath := filepath.Join(dir, "0123456789abcdef.json")
				switch mode {
				case "truncated_json_with_valid":
					if err := os.WriteFile(badPath, []byte(`{"id":"0123456789abcdef","tool":"provision"`), 0o600); err != nil {
						t.Fatal(err)
					}
				case "directory_at_receipt_path":
					if err := os.Mkdir(badPath, 0o700); err != nil {
						t.Fatal(err)
					}
				default:
					if err := os.WriteFile(badPath, []byte(`{"id":"0123456789abcdef","tool":"provision"}`), 0o600); err != nil {
						t.Fatal(err)
					}
					if err := os.Chmod(badPath, 0o000); err != nil {
						t.Fatal(err)
					}
					if _, rerr := os.ReadFile(badPath); rerr == nil {
						// On Windows or when running as root, chmod 0000 does not block reads.
						// Replacing the receipt path with a directory triggers a read error on every OS.
						_ = os.Chmod(badPath, 0o600)
						if err := os.Remove(badPath); err != nil {
							t.Fatal(err)
						}
						if err := os.Mkdir(badPath, 0o700); err != nil {
							t.Fatal(err)
						}
					} else {
						t.Cleanup(func() { _ = os.Chmod(badPath, 0o600) })
					}
				}

				switch surface {
				case "cli_yes":
					newProcess()
					code, out, errOut := runCLI(t, "", "--json", "--yes", "vm", "create", "fresh-vm",
						"--meta", "public_key="+vmCreateOwnerKey, "--no-public-ip", "--wait=false")
					if code != 2 {
						t.Fatalf("expected exit code 2 (CONFIG_INVALID) on corrupted/unreadable receipt, got code=%d:\nstdout: %s\nstderr: %s", code, out, errOut)
					}
					if !strings.Contains(out+errOut, "CONFIG_INVALID") {
						t.Errorf("expected CONFIG_INVALID diagnostic, got:\nstdout: %s\nstderr: %s", out, errOut)
					}
				case "mcp_confirmed":
					newProcess()
					agent := mcp.New(toolEngine, "fixture")
					declareStateDir(agent)
					reply, _ := (roServers{}).stdio(t, agent, "tools/call", map[string]any{
						"name": "provision",
						"arguments": map[string]any{
							"name":           "fresh-vm",
							"no_public_ip":   true,
							"image_metadata": map[string]any{"public_key": vmCreateOwnerKey},
							"wait":           false,
							"confirmed":      true,
						},
					})
					if !reply.isErr || !strings.Contains(reply.text, "CONFIG_INVALID") {
						t.Fatalf("expected MCP CONFIG_INVALID error, got %+v", reply)
					}
				}

				mu.Lock()
				gotPosts := createPosts
				mu.Unlock()
				if gotPosts != 0 {
					t.Fatalf("expected 0 POST /vms requests on corrupted/unreadable receipt, got %d", gotPosts)
				}
			})
		}
	}
}

// Unconfirmed destroy preview with release_ip=false must check ListFloatingIPs
// before asking for consent (with 0 mutating requests) and display a floating
// IP bound only via interface.id even when the VM card omits floating_ip.
func TestDestroyPreview_ReleaseIPFalseShowsFloatingIPFromList_CLIAndMCP(t *testing.T) {
	const (
		vmID  = "00000009-1111-4111-8111-000000000049"
		fipID = "00000020-1111-4111-8111-000000000049"
		pubIP = "192.0.2.49"
	)

	for _, surface := range []string{"cli_json", "mcp_stdio"} {
		t.Run(surface, func(t *testing.T) {
			w, _ := withJSONWorld(t)
			prevEngine := toolEngine
			toolEngine = func(o map[string]any) (*engine.Engine, error) {
				e, err := prevEngine(o)
				if err != nil {
					return nil, err
				}
				if jc, ok := e.Cloud.(jsonCloud); ok {
					e.Cloud = cutProvisionCloud{jsonCloud: jc}
				}
				return e, nil
			}
			t.Cleanup(func() { toolEngine = prevEngine })

			var mu sync.Mutex
			mutations := 0
			inner := w.rt.extra
			w.rt.extra = func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "compute.api.cloud.ru" {
					if r.Method == http.MethodDelete || r.Method == http.MethodPost || r.Method == http.MethodPut {
						mu.Lock()
						mutations++
						mu.Unlock()
					}
					p := r.URL.Path
					switch {
					case r.Method == http.MethodGet && p == "/api/v1/vms/"+vmID:
						return consentJSON(http.StatusOK, `{"id":"`+vmID+`","state":"running"}`), nil
					case r.Method == http.MethodGet && (p == "/api/v1/vms" || p == "/api/v1.1/vms"):
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						_ = json.NewEncoder(rec).Encode(map[string]any{
							"items": []map[string]any{{
								"id": vmID, "name": "qa-prev", "state": "running",
								"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
								"flavor":            map[string]any{"id": pvFlavor, "name": "gen-2-4"},
								"interfaces": []any{map[string]any{
									"id": parityNIC, "name": "eth0", "type": "regular",
									"ip_address": "10.0.0.15", "primary": true, "state": "created",
								}},
							}},
							"total": 1,
						})
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/floating-ips":
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						_ = json.NewEncoder(rec).Encode(map[string]any{
							"items": []map[string]any{{
								"id": fipID, "name": "custom-prev-fip", "ip_address": pubIP,
								"state":     "in_use",
								"interface": map[string]any{"id": parityNIC, "name": "eth0"},
							}},
							"total": 1,
						})
						return rec.Result(), nil
					}
				}
				return inner(r)
			}

			var raw string
			switch surface {
			case "cli_json":
				newProcess()
				code, out, errOut := runCLI(t, "", "--json", "vm", "delete", vmID, "--release-ip=false")
				if code == 0 {
					t.Fatalf("expected confirmation_required exit on unconfirmed CLI preview:\nstdout: %s\nstderr: %s", out, errOut)
				}
				raw = out
			case "mcp_stdio":
				newProcess()
				agent := mcp.New(toolEngine, "fixture")
				declareStateDir(agent)
				reply, _ := (roServers{}).stdio(t, agent, "tools/call", map[string]any{
					"name": "destroy",
					"arguments": map[string]any{
						"vm_id":      vmID,
						"release_ip": false,
					},
				})
				if !reply.isErr || reply.rpcErr != "" {
					t.Fatalf("expected MCP confirmation_required preview, got %+v", reply)
				}
				raw = reply.text
			}

			if !strings.Contains(raw, pubIP) || !strings.Contains(raw, fipID) {
				t.Errorf("preview must show floating IP %s (%s) from ListFloatingIPs:\n%s", pubIP, fipID, raw)
			}
			if strings.Contains(raw, "no floating IP of this VM is known") || strings.Contains(raw, "не известен") {
				t.Errorf("preview must not claim floating IP is unknown:\n%s", raw)
			}
			mu.Lock()
			gotMutations := mutations
			mu.Unlock()
			if gotMutations != 0 {
				t.Fatalf("unconfirmed preview must send 0 mutating requests, got %d", gotMutations)
			}
		})
	}
}
