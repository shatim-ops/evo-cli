// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"context"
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

	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/mcp"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

// cutProvisionCloud delegates VM and floating IP calls directly to the HTTP
// CloudRuAdapter so TestIntent_CutProvisionClosedByVMDeleteByUUID_CLIAndMCP
// exercises the real HTTP endpoints rather than parityCloud's static VM stub.
type cutProvisionCloud struct {
	jsonCloud
}

func (c cutProvisionCloud) ListVMsInProject(ctx context.Context, project string) ([]*provision.VM, error) {
	return c.parityCloud.previewCloud.CloudAPI.ListVMsInProject(ctx, project)
}

func (c cutProvisionCloud) ListFloatingIPs(ctx context.Context, project string) ([]*provision.FloatingIP, error) {
	return c.parityCloud.previewCloud.CloudAPI.ListFloatingIPs(ctx, project)
}

func (c cutProvisionCloud) DeleteVMInProject(ctx context.Context, id, project string) error {
	return c.parityCloud.previewCloud.CloudAPI.DeleteVMInProject(ctx, id, project)
}

func (c cutProvisionCloud) GetVM(ctx context.Context, id string) (*provision.VM, error) {
	return c.parityCloud.previewCloud.CloudAPI.GetVM(ctx, id)
}

func doctorHasPending(t *testing.T, out string) bool {
	t.Helper()
	var doc struct {
		Checks []struct {
			Name   string `json:"name"`
			Detail string `json:"detail"`
		} `json:"checks"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("decode doctor JSON: %v\n%s", err, out)
	}
	for _, c := range doc.Checks {
		if strings.Contains(c.Name, "pending operation") {
			return true
		}
	}
	return false
}

func journalLines(t *testing.T, root string) []history.Line {
	t.Helper()
	j, err := history.ReadAll(history.DirOf(intent.Dir(root)), nil)
	if err != nil {
		t.Fatalf("read journal: %v", err)
	}
	return j.Lines
}

func assertReceiptFilesAbsent(t *testing.T, dir, id string) {
	t.Helper()
	for _, suffix := range []string{".json", ".lock"} {
		path := filepath.Join(dir, id+suffix)
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("expected receipt file %s to be removed, stat err = %v", path, err)
		}
	}
}

func assertReceiptPresent(t *testing.T, dir, id string) {
	t.Helper()
	if !slices.ContainsFunc(intent.Pending(dir), func(p intent.Intent) bool { return p.ID == id }) {
		t.Fatalf("expected receipt %s to remain open, pending = %+v", id, intent.Pending(dir))
	}
	if _, err := os.Stat(filepath.Join(dir, id+".json")); err != nil {
		t.Errorf("expected receipt json %s.json to exist: %v", id, err)
	}
}

// End-to-end regression test (CLI RU/EN/--json + MCP + evo doctor + .evo/intents files):
// an interrupted disk_create (no cloud ID returned) is closed by a confirmed
// disk_delete by UUID in the same project with the same key, while negative
// cases (other disk UUID, other project, other key, already_deleted 404) leave
// the receipt intact.
func TestIntent_CutDiskCreateClosedByDiskDeleteByUUID_CLIAndMCP(t *testing.T) {
	const (
		diskMine   = "77777777-7777-4777-8777-777777777701"
		diskOther  = "77777777-7777-4777-8777-777777777702"
		diskProjB  = "77777777-7777-4777-8777-777777777703"
		diskGone   = "77777777-7777-4777-8777-777777777704"
		otherProj  = "22222222-2222-4222-8222-222222222222"
		otherKeyID = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	)

	type diskEntry struct {
		id, name, project string
	}

	setupCutDisk := func(t *testing.T) (parityWorld, string, *sync.Mutex, map[string]diskEntry) {
		t.Helper()
		w, _ := withJSONWorld(t)
		var mu sync.Mutex
		disks := map[string]diskEntry{
			diskOther: {id: diskOther, name: "data-other", project: pvProject},
			diskProjB: {id: diskProjB, name: "data-del", project: otherProj},
		}
		postCut := true
		inner := w.rt.extra
		w.rt.extra = func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "compute.api.cloud.ru" {
				p := r.URL.Path
				switch {
				case r.Method == http.MethodPost && p == "/api/v1/disks":
					mu.Lock()
					cut := postCut
					if cut {
						// Server created the disk, then connection broke before response.
						disks[diskMine] = diskEntry{id: diskMine, name: "data-del", project: pvProject}
					}
					mu.Unlock()
					if cut {
						return nil, errors.New("connection reset by peer")
					}
				case r.Method == http.MethodGet && p == "/api/v1/disks":
					// During lostCreate check, pretend the list does not show the disk yet
					// so disk_create exits with unknown outcome and keeps its intent open.
					mu.Lock()
					cut := postCut
					proj := r.URL.Query().Get("project_id")
					var rows []map[string]any
					for _, d := range disks {
						if cut && d.id == diskMine {
							continue
						}
						if proj != "" && d.project != proj {
							continue
						}
						rows = append(rows, map[string]any{
							"id": d.id, "name": d.name, "project_id": d.project,
							"size": 10, "state": "available", "bootable": false,
						})
					}
					mu.Unlock()
					rec := httptest.NewRecorder()
					rec.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(rec).Encode(map[string]any{"items": rows})
					return rec.Result(), nil
				case r.Method == http.MethodGet && strings.HasPrefix(p, "/api/v1/disks/"):
					id := strings.TrimPrefix(p, "/api/v1/disks/")
					mu.Lock()
					d, ok := disks[id]
					mu.Unlock()
					rec := httptest.NewRecorder()
					rec.Header().Set("Content-Type", "application/json")
					if !ok {
						rec.WriteHeader(http.StatusNotFound)
						_, _ = io.WriteString(rec, `{"detail":"disk not found"}`)
						return rec.Result(), nil
					}
					_, _ = fmt.Fprintf(rec, `{"id":%q,"name":%q,"project_id":%q,"size":10,"state":"available","vms":[]}`, d.id, d.name, d.project)
					return rec.Result(), nil
				case r.Method == http.MethodDelete && strings.HasPrefix(p, "/api/v1/disks/"):
					id := strings.TrimPrefix(p, "/api/v1/disks/")
					mu.Lock()
					_, ok := disks[id]
					delete(disks, id)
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

		// Step 1: interrupted disk create leaves open receipt without AcceptedID.
		newProcess()
		code, _, _ := runCLI(t, "", "--json", "--yes", "disk", "create", "data-del", "--size-gb", "10")
		if code == 0 {
			t.Fatalf("expected cut disk create to fail, got exit 0")
		}
		mu.Lock()
		postCut = false
		mu.Unlock()

		dir := intent.Dir(w.dir)
		pending := intent.Pending(dir)
		if len(pending) != 1 || pending[0].Tool != "disk_create" || pending[0].Name != "data-del" || pending[0].AcceptedID != "" {
			t.Fatalf("expected 1 open disk_create receipt without AcceptedID, got %+v", pending)
		}
		// Ensure the .lock sibling is present on disk as after SIGKILL/End.
		lockPath := filepath.Join(dir, pending[0].ID+".lock")
		if _, err := os.Stat(lockPath); os.IsNotExist(err) {
			if err := os.WriteFile(lockPath, nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return w, pending[0].ID, &mu, disks
	}

	for _, lang := range []string{"ru", "en"} {
		t.Run("CLI disk delete by UUID closes cut disk_create ("+lang+")", func(t *testing.T) {
			t.Setenv("EVO_LANG", lang)
			w, recID, _, _ := setupCutDisk(t)
			dir := intent.Dir(w.dir)

			// Confirm doctor sees the open receipt before deletion (without list closing it:
			// omit diskMine from list only if needed — here diskMine IS in list? Wait:
			// disk_delete runs BEFORE doctor, matching QA scenario 5!).
			newProcess()
			code, out, errOut := runCLI(t, "", "--json", "--yes", "disk", "delete", diskMine)
			if code != 0 || !strings.Contains(out, `"status": "deleted"`) && !strings.Contains(out, `"status":"deleted"`) {
				t.Fatalf("disk delete failed (code %d):\nstdout: %s\nstderr: %s", code, out, errOut)
			}

			assertReceiptFilesAbsent(t, dir, recID)
			if left := intent.Pending(dir); len(left) != 0 {
				t.Fatalf("expected 0 pending intents after disk delete, got %+v", left)
			}
			lines := journalLines(t, w.dir)
			if !slices.ContainsFunc(lines, func(l history.Line) bool {
				return l.IntentID == recID && l.Tool == "disk_create" && l.Outcome == history.Deleted && l.ResourceID == diskMine
			}) {
				t.Errorf("journal has no deleted line for %s (disk %s): %+v", recID, diskMine, lines)
			}

			newProcess()
			code, docOut, docErr := runCLI(t, "", "--json", "doctor")
			if code != 0 {
				t.Fatalf("doctor failed (code %d): %s %s", code, docOut, docErr)
			}
			if doctorHasPending(t, docOut) {
				t.Errorf("doctor still reports pending operation after confirmed disk delete:\n%s", docOut)
			}

			// Fresh MCP session sees no pending_operations.
			agent := mcp.New(toolEngine, "fixture")
			declareStateDir(agent)
			reply, _ := (roServers{}).stdio(t, agent, "tools/call", map[string]any{"name": "disk_list", "arguments": map[string]any{}})
			if reply.isErr || strings.Contains(reply.text, "pending_operations") {
				t.Errorf("MCP disk_list unexpectedly reported pending_operations: %+v", reply)
			}
		})
	}

	t.Run("MCP disk_delete by UUID closes cut disk_create and clears pending_operations", func(t *testing.T) {
		w, recID, _, _ := setupCutDisk(t)
		dir := intent.Dir(w.dir)

		agent := mcp.New(toolEngine, "fixture")
		declareStateDir(agent)
		reply, _ := (roServers{}).stdio(t, agent, "tools/call", map[string]any{
			"name":      "disk_delete",
			"arguments": map[string]any{"disk_id": diskMine, "confirmed": true},
		})
		if reply.isErr || reply.rpcErr != "" || !strings.Contains(reply.text, `"deleted"`) {
			t.Fatalf("MCP disk_delete failed: %+v", reply)
		}
		if strings.Contains(reply.text, "pending_operations") {
			t.Errorf("MCP disk_delete still returned pending_operations for closed receipt: %s", reply.text)
		}
		assertReceiptFilesAbsent(t, dir, recID)

		newProcess()
		code, docOut, docErr := runCLI(t, "", "--json", "doctor")
		if code != 0 || doctorHasPending(t, docOut) {
			t.Errorf("doctor after MCP disk_delete (code %d): pending=%v\n%s\n%s", code, doctorHasPending(t, docOut), docOut, docErr)
		}
	})

	t.Run("negative invariants keep cut disk_create open", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			diskID     string
			otherKey   bool
			extraFlags []string
		}{
			{"other disk UUID", diskOther, false, nil},
			{"same name in other project", diskProjB, false, nil},
			{"already_deleted 404", diskGone, false, nil},
			{"same disk UUID under different CLOUDRU_KEY_ID", diskMine, true, nil},
			{"same disk UUID with different --project-id", diskMine, false, []string{"--project-id", otherProj}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				w, recID, _, _ := setupCutDisk(t)
				dir := intent.Dir(w.dir)
				if tc.otherKey {
					t.Setenv("CLOUDRU_KEY_ID", otherKeyID)
				}
				args := append([]string{"--json", "--yes"}, tc.extraFlags...)
				args = append(args, "disk", "delete", tc.diskID)
				newProcess()
				code, out, errOut := runCLI(t, "", args...)
				if code != 0 {
					t.Fatalf("disk delete %s failed (code %d): %s %s", tc.diskID, code, out, errOut)
				}
				assertReceiptPresent(t, dir, recID)
			})
		}
	})
}

// End-to-end regression test (CLI + MCP + evo doctor + .evo/intents files):
// an interrupted provision (evo vm create) without AcceptedID is closed by a
// confirmed vm delete / MCP destroy by UUID (without cleanup_pending), while
// negative cases (other VM UUID, release_ip=false, retained non-evo FIP,
// already_deleted 404, different key) leave the receipt open.
func TestIntent_CutProvisionClosedByVMDeleteByUUID_CLIAndMCP(t *testing.T) {
	const (
		vmMine     = "dddddddd-dddd-4ddd-8ddd-ddddddddd009"
		vmOther    = "dddddddd-dddd-4ddd-8ddd-ddddddddd010"
		vmGone     = "dddddddd-dddd-4ddd-8ddd-ddddddddd099"
		otherKeyID = "cccccccccccccccccccccccccccccccc"
	)

	type vmEntry struct {
		id, name, publicIP string
	}

	setupCutProvision := func(t *testing.T, withForeignFIP bool) (parityWorld, string) {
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
		vms := map[string]vmEntry{
			vmOther: {id: vmOther, name: "vm-other"},
		}
		postCut := true
		inner := w.rt.extra
		w.rt.extra = func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "compute.api.cloud.ru" {
				p := r.URL.Path
				switch {
				case r.Method == http.MethodPost && (p == "/api/v1.1/vms" || p == "/api/v1/vms"):
					mu.Lock()
					cut := postCut
					if cut {
						pubIP := ""
						if withForeignFIP {
							pubIP = "203.0.113.55"
						}
						vms[vmMine] = vmEntry{id: vmMine, name: "vm-clean", publicIP: pubIP}
					}
					mu.Unlock()
					if cut {
						return nil, errors.New("connection reset by peer")
					}
				case r.Method == http.MethodGet && (p == "/api/v1/vms" || p == "/api/v1.1/vms"):
					mu.Lock()
					cut := postCut
					var items []map[string]any
					for _, v := range vms {
						if cut && v.id == vmMine {
							continue
						}
						iface := map[string]any{
							"id": parityNIC, "name": "eth0", "type": "regular",
							"ip_address": "192.0.2.5", "primary": true, "state": "created",
						}
						row := map[string]any{
							"id": v.id, "name": v.name, "state": "running",
							"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
							"flavor":            map[string]any{"id": pvFlavor, "name": "gen-2-4"},
							"interfaces":        []any{iface},
						}
						if v.publicIP != "" {
							row["floating_ip"] = v.publicIP
						}
						items = append(items, row)
					}
					mu.Unlock()
					rec := httptest.NewRecorder()
					rec.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(rec).Encode(map[string]any{"items": items})
					return rec.Result(), nil
				case r.Method == http.MethodGet && (strings.HasPrefix(p, "/api/v1/vms/") || strings.HasPrefix(p, "/api/v1.1/vms/")):
					id := p[strings.LastIndex(p, "/")+1:]
					mu.Lock()
					v, ok := vms[id]
					mu.Unlock()
					rec := httptest.NewRecorder()
					rec.Header().Set("Content-Type", "application/json")
					if !ok {
						rec.WriteHeader(http.StatusNotFound)
						_, _ = io.WriteString(rec, `{"detail":"vm not found"}`)
						return rec.Result(), nil
					}
					_, _ = fmt.Fprintf(rec, `{"id":%q,"name":%q,"state":"running"}`, v.id, v.name)
					return rec.Result(), nil
				case r.Method == http.MethodDelete && (strings.HasPrefix(p, "/api/v1/vms/") || strings.HasPrefix(p, "/api/v1.1/vms/")):
					id := p[strings.LastIndex(p, "/")+1:]
					mu.Lock()
					_, ok := vms[id]
					delete(vms, id)
					mu.Unlock()
					rec := httptest.NewRecorder()
					if !ok {
						rec.WriteHeader(http.StatusNotFound)
						return rec.Result(), nil
					}
					rec.WriteHeader(http.StatusNoContent)
					return rec.Result(), nil
				case r.Method == http.MethodGet && p == "/api/v1/floating-ips":
					rec := httptest.NewRecorder()
					rec.Header().Set("Content-Type", "application/json")
					if withForeignFIP {
						_, _ = io.WriteString(rec, `{"items":[{"id":"00000000-0000-4000-8000-000000000f55","name":"user-reserved-ip","ip_address":"203.0.113.55","state":"created"}]}`)
					} else {
						_, _ = io.WriteString(rec, `{"items":[]}`)
					}
					return rec.Result(), nil
				}
			}
			return inner(r)
		}

		// Step 1: interrupted vm create leaves open provision receipt without AcceptedID.
		newProcess()
		code, cOut, cErr := runCLI(t, "", "--json", "--yes", "vm", "create", "vm-clean",
			"--meta", "public_key="+vmCreateOwnerKey, "--no-public-ip", "--wait=false")
		if code == 0 {
			t.Fatalf("expected cut vm create to fail, got exit 0:\n%s\n%s", cOut, cErr)
		}
		mu.Lock()
		postCut = false
		mu.Unlock()

		dir := intent.Dir(w.dir)
		pending := intent.Pending(dir)
		if len(pending) != 1 || pending[0].Tool != "provision" || pending[0].Name != "vm-clean" || pending[0].AcceptedID != "" {
			t.Fatalf("expected 1 open provision receipt without AcceptedID, got %+v\ncreate stdout: %s\ncreate stderr: %s", pending, cOut, cErr)
		}
		lockPath := filepath.Join(dir, pending[0].ID+".lock")
		if _, err := os.Stat(lockPath); os.IsNotExist(err) {
			if err := os.WriteFile(lockPath, nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return w, pending[0].ID
	}

	t.Run("CLI vm delete by UUID closes cut provision and cleans doctor", func(t *testing.T) {
		w, recID := setupCutProvision(t, false)
		dir := intent.Dir(w.dir)

		newProcess()
		code, out, errOut := runCLI(t, "", "--json", "--yes", "vm", "delete", vmMine)
		if code != 0 || !strings.Contains(out, `"ok"`) {
			t.Fatalf("vm delete failed (code %d):\nstdout: %s\nstderr: %s", code, out, errOut)
		}
		if strings.Contains(out, `"cleanup_pending"`) {
			t.Fatalf("expected clean vm delete without cleanup_pending, got:\n%s", out)
		}
		assertReceiptFilesAbsent(t, dir, recID)
		if left := intent.Pending(dir); len(left) != 0 {
			t.Fatalf("expected 0 pending intents after vm delete, got %+v", left)
		}
		lines := journalLines(t, w.dir)
		if !slices.ContainsFunc(lines, func(l history.Line) bool {
			return l.IntentID == recID && l.Tool == "provision" && l.Outcome == history.Deleted && l.ResourceID == vmMine
		}) {
			t.Errorf("journal has no deleted line for %s (vm %s): %+v", recID, vmMine, lines)
		}

		newProcess()
		code, docOut, docErr := runCLI(t, "", "--json", "doctor")
		if code != 0 || doctorHasPending(t, docOut) {
			t.Errorf("doctor after vm delete (code %d): pending=%v\n%s\n%s", code, doctorHasPending(t, docOut), docOut, docErr)
		}
	})

	t.Run("MCP destroy by UUID closes cut provision and clears pending_operations", func(t *testing.T) {
		w, recID := setupCutProvision(t, false)
		dir := intent.Dir(w.dir)

		agent := mcp.New(toolEngine, "fixture")
		declareStateDir(agent)
		reply, _ := (roServers{}).stdio(t, agent, "tools/call", map[string]any{
			"name":      "destroy",
			"arguments": map[string]any{"vm_id": vmMine, "confirmed": true},
		})
		if reply.isErr || reply.rpcErr != "" || !strings.Contains(reply.text, `"ok"`) {
			t.Fatalf("MCP destroy failed: %+v", reply)
		}
		if strings.Contains(reply.text, "pending_operations") {
			t.Errorf("MCP destroy still returned pending_operations for closed receipt: %s", reply.text)
		}
		assertReceiptFilesAbsent(t, dir, recID)

		newProcess()
		code, docOut, docErr := runCLI(t, "", "--json", "doctor")
		if code != 0 || doctorHasPending(t, docOut) {
			t.Errorf("doctor after MCP destroy (code %d): pending=%v\n%s\n%s", code, doctorHasPending(t, docOut), docOut, docErr)
		}
	})

	t.Run("negative invariants keep cut provision open", func(t *testing.T) {
		for _, tc := range []struct {
			name           string
			vmID           string
			extraFlags     []string
			withForeignFIP bool
			otherKey       bool
			wantStatus     string
		}{
			{"other VM UUID", vmOther, nil, false, false, "ok"},
			{"release_ip false", vmMine, []string{"--release-ip=false"}, false, false, "ok"},
			{"retained non-evo FIP keeps cleanup_pending", vmMine, nil, true, false, "ok"},
			{"already_deleted 404", vmGone, nil, false, false, "already_deleted"},
			{"different CLOUDRU_KEY_ID", vmMine, nil, false, true, "ok"},
			{"same VM UUID with different --project-id", vmMine, []string{"--project-id", "22222222-2222-4222-8222-222222222222"}, false, false, "ok"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				w, recID := setupCutProvision(t, tc.withForeignFIP)
				dir := intent.Dir(w.dir)
				if tc.otherKey {
					t.Setenv("CLOUDRU_KEY_ID", otherKeyID)
				}
				args := append([]string{"--json", "--yes", "vm", "delete", tc.vmID}, tc.extraFlags...)
				newProcess()
				code, out, errOut := runCLI(t, "", args...)
				if code != 0 {
					t.Fatalf("vm delete %s failed (code %d): %s %s", tc.vmID, code, out, errOut)
				}
				var got map[string]any
				if err := json.Unmarshal([]byte(out), &got); err != nil {
					t.Fatalf("decode vm delete JSON: %v\n%s", err, out)
				}
				if got["status"] != tc.wantStatus {
					t.Fatalf("vm delete status = %v, want %q\n%s", got["status"], tc.wantStatus, out)
				}
				assertReceiptPresent(t, dir, recID)
			})
		}
	})
}

// End-to-end regression test for create retry warnings and deploy receipts:
//   - when a cut disk_create already created the disk, repeating disk create
//     refuses with USAGE (no duplicate created), stderr warning points to evo
//     doctor (not unconditionally promising repeat settlement), and evo doctor
//     closes the receipt;
//   - when deploy --image is cut mid-POST, its receipt records
//     sent=true and the actual VM name (not blank), doctor never suggests
//     searching vm_list for "image=...", repeating deploy refuses with
//     USAGE (no duplicate VM), and evo doctor closes the receipt once listed.
func TestIntent_RepeatCreateWarningAndDeployDoctor_CLI(t *testing.T) {
	const (
		diskMine = "77777777-7777-4777-8777-777777777711"
		vmMine   = "dddddddd-dddd-4ddd-8ddd-ddddddddd019"
	)

	t.Run("disk create repeat refuses safely and doctor closes cut receipt", func(t *testing.T) {
		w, _ := withJSONWorld(t)
		var mu sync.Mutex
		postCut := true
		postCount := 0
		disks := map[string]struct{ id, name string }{}
		inner := w.rt.extra
		w.rt.extra = func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "compute.api.cloud.ru" {
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/api/v1/disks":
					mu.Lock()
					postCount++
					cut := postCut
					if cut {
						disks[diskMine] = struct{ id, name string }{id: diskMine, name: "data-del"}
					}
					mu.Unlock()
					if cut {
						return nil, errors.New("connection reset by peer")
					}
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/disks":
					mu.Lock()
					cut := postCut
					rows := []map[string]any{}
					for _, d := range disks {
						if cut && d.id == diskMine {
							continue
						}
						rows = append(rows, map[string]any{
							"id": d.id, "name": d.name, "project_id": pvProject,
							"size": 10, "state": "available", "bootable": false,
						})
					}
					mu.Unlock()
					rec := httptest.NewRecorder()
					rec.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(rec).Encode(map[string]any{"items": rows})
					return rec.Result(), nil
				}
			}
			return inner(r)
		}

		// Step 1: cut disk create leaves open receipt.
		newProcess()
		code, _, _ := runCLI(t, "", "--json", "--yes", "disk", "create", "data-del", "--size-gb", "10")
		if code == 0 {
			t.Fatalf("expected cut disk create to fail")
		}
		mu.Lock()
		postCut = false
		mu.Unlock()

		dir := intent.Dir(w.dir)
		pending := intent.Pending(dir)
		if len(pending) != 1 || !pending[0].Sent {
			t.Fatalf("expected 1 sent disk_create receipt, got %+v", pending)
		}
		recID := pending[0].ID

		// Step 2: repeat disk create while disk is already listed -> USAGE, no 2nd POST,
		// warning points to evo doctor rather than unconditionally promising repeat settlement.
		newProcess()
		code, out, errOut := runCLI(t, "", "--json", "--yes", "disk", "create", "data-del", "--size-gb", "10")
		if code != 1 || !strings.Contains(out+errOut, "already exists") {
			t.Fatalf("repeat disk create: code=%d stdout=%s stderr=%s", code, out, errOut)
		}
		mu.Lock()
		posts := postCount
		mu.Unlock()
		if posts != 1 {
			t.Fatalf("repeat disk create sent %d POSTs, want 1 (no duplicate)", posts)
		}
		if !strings.Contains(errOut, "evo doctor") || !strings.Contains(errOut, "if it is not there") {
			t.Errorf("repeat disk create stderr warning did not match create contract:\n%s", errOut)
		}
		assertReceiptPresent(t, dir, recID)

		// Step 3: evo doctor checks disk_list and closes the receipt cleanly.
		newProcess()
		code, docOut, docErr := runCLI(t, "", "--json", "doctor")
		if code != 0 || !strings.Contains(docOut, "the create took effect; the record is closed") {
			t.Fatalf("doctor (code %d) did not close listed disk_create:\nstdout: %s\nstderr: %s", code, docOut, docErr)
		}
		assertReceiptFilesAbsent(t, dir, recID)
		newProcess()
		code, docOut2, _ := runCLI(t, "", "--json", "doctor")
		if code != 0 || doctorHasPending(t, docOut2) {
			t.Fatalf("second doctor still reports pending operation (code %d):\n%s", code, docOut2)
		}
	})

	t.Run("deploy cut mid-POST records sent=true and VM name and doctor never suggests image=", func(t *testing.T) {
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

		if err := os.WriteFile(filepath.Join(w.dir, "docker-compose.yml"), []byte("services:\n  web:\n    image: nginx:alpine\n    ports:\n      - \"80:80\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		var mu sync.Mutex
		postCut := true
		listShowsVM := false
		postCount := 0
		createdVMName := ""
		inner := w.rt.extra
		w.rt.extra = func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "compute.api.cloud.ru" {
				p := r.URL.Path
				switch {
				case r.Method == http.MethodPost && (p == "/api/v1.1/vms" || p == "/api/v1/vms"):
					body, _ := io.ReadAll(r.Body)
					var reqs []struct {
						Name string `json:"name"`
					}
					_ = json.Unmarshal(body, &reqs)
					mu.Lock()
					postCount++
					if len(reqs) > 0 && reqs[0].Name != "" {
						createdVMName = reqs[0].Name
					}
					cut := postCut
					mu.Unlock()
					if cut {
						return nil, errors.New("connection reset by peer")
					}
				case r.Method == http.MethodGet && (p == "/api/v1/vms" || p == "/api/v1.1/vms"):
					mu.Lock()
					show := listShowsVM
					vmName := createdVMName
					mu.Unlock()
					items := []map[string]any{}
					if show && vmName != "" {
						items = append(items, map[string]any{
							"id": vmMine, "name": vmName, "state": "running",
							"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
							"flavor":            map[string]any{"id": pvFlavor, "name": "gen-2-4"},
							"interfaces": []any{map[string]any{
								"id": parityNIC, "name": "eth0", "type": "regular",
								"ip_address": "192.0.2.5", "primary": true, "state": "created",
							}},
						})
					}
					rec := httptest.NewRecorder()
					rec.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(rec).Encode(map[string]any{"items": items})
					return rec.Result(), nil
				case r.Method == http.MethodGet && p == "/api/v1/floating-ips":
					rec := httptest.NewRecorder()
					rec.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(rec, `{"items":[]}`)
					return rec.Result(), nil
				}
			}
			return inner(r)
		}

		// Step 1: cut deploy --image "Ubuntu 22.04" mid-POST.
		newProcess()
		code, cOut, cErr := runCLI(t, "", "--json", "--yes", "deploy", "--image", "Ubuntu 22.04")
		if code == 0 {
			t.Fatalf("expected cut deploy to fail:\nstdout: %s\nstderr: %s", cOut, cErr)
		}
		mu.Lock()
		postCut = false
		vmName := createdVMName
		mu.Unlock()
		if vmName == "" {
			t.Fatalf("deploy did not reach CreateVM POST:\nstdout: %s\nstderr: %s", cOut, cErr)
		}

		dir := intent.Dir(w.dir)
		pending := intent.Pending(dir)
		if len(pending) != 1 || pending[0].Tool != "deploy" {
			t.Fatalf("expected 1 open deploy receipt, got %+v", pending)
		}
		if !pending[0].Sent || !pending[0].Counts {
			t.Errorf("deploy receipt missing sent/counts: %+v", pending[0])
		}
		if pending[0].Name != vmName {
			t.Errorf("deploy receipt Name = %q, want %q", pending[0].Name, vmName)
		}
		recID := pending[0].ID

		// Step 2: before VM is listed, doctor warns with the real VM name (never image=Ubuntu 22.04).
		newProcess()
		code, docBefore, docErr := runCLI(t, "", "--json", "doctor")
		if code != 0 {
			t.Fatalf("doctor before VM listed failed (code %d): %s %s", code, docBefore, docErr)
		}
		if strings.Contains(docBefore, "image=Ubuntu 22.04") {
			t.Errorf("doctor suggested searching vm_list for image=Ubuntu 22.04:\n%s", docBefore)
		}
		if !strings.Contains(docBefore, vmName) {
			t.Errorf("doctor before VM listed did not name VM %q:\n%s", vmName, docBefore)
		}
		assertReceiptPresent(t, dir, recID)

		// Step 3: once VM appears in vm_list, repeating deploy refuses with USAGE (no 2nd VM),
		// and warning does NOT promise repeat deploy settles it.
		mu.Lock()
		listShowsVM = true
		mu.Unlock()
		newProcess()
		code, repOut, repErr := runCLI(t, "", "--json", "--yes", "deploy", "--image", "Ubuntu 22.04")
		if code != 1 || !strings.Contains(repOut+repErr, "already exists") {
			t.Fatalf("repeat deploy: code=%d stdout=%s stderr=%s", code, repOut, repErr)
		}
		mu.Lock()
		posts := postCount
		mu.Unlock()
		if posts != 1 {
			t.Fatalf("repeat deploy sent %d CreateVM POSTs, want 1", posts)
		}
		if strings.Contains(repErr, "image=Ubuntu 22.04") || strings.Contains(repErr, "settles it") {
			t.Errorf("repeat deploy stderr had bad warning text:\n%s", repErr)
		}
		assertReceiptPresent(t, dir, recID)

		// Step 4: evo doctor sees the unique VM in vm_list and closes the deploy receipt.
		newProcess()
		code, docAfter, docErr := runCLI(t, "", "--json", "doctor")
		if code != 0 || !strings.Contains(docAfter, "the create took effect; the record is closed") {
			t.Fatalf("doctor after VM listed (code %d) did not close deploy receipt:\nstdout: %s\nstderr: %s", code, docAfter, docErr)
		}
		assertReceiptFilesAbsent(t, dir, recID)
		newProcess()
		code, docClean, _ := runCLI(t, "", "--json", "doctor")
		if code != 0 || doctorHasPending(t, docClean) {
			t.Fatalf("doctor still reports pending operation after closing deploy receipt:\n%s", docClean)
		}
	})
}
