// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/confirm"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/mcp"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

const (
	receiptDisk   = "00000019-c101-4100-8100-0000000000df"
	receiptZoneID = "00000019-c101-4100-8100-0000000000ab"
	receiptTypeID = "00000019-c101-4100-8100-0000000000cd"
)

type createReceiptWorld struct {
	loseDelete            atomic.Bool
	root, surface         string
	posts, cards, deletes atomic.Int32
	list                  atomic.Value
}

func newCreateReceiptWorld(t *testing.T, surface, kind string, lost bool) *createReceiptWorld {
	t.Helper()
	w, _ := withJSONWorld(t)
	prev, backoff := toolEngine, httpretry.DefaultBackoff
	httpretry.DefaultBackoff = time.Millisecond
	t.Cleanup(func() { toolEngine, httpretry.DefaultBackoff = prev, backoff })
	toolEngine = func(o map[string]any) (*engine.Engine, error) {
		e, err := prev(o)
		if err == nil {
			c := provision.NewCloudRuAdapter(&http.Client{Transport: w.rt}, "")
			c.Backoff = time.Millisecond
			c.SetToken("receipt-test-token")
			e.Cloud = c
		}
		return e, err
	}
	f := &createReceiptWorld{root: w.dir, surface: surface}
	f.list.Store("empty")
	path, envelope := "/api/v1/disks", `{"items":[%s],"total":%d}`
	if kind == "vpc" {
		path, envelope = "/v1/vpcs", `{"vpcs":[%s],"total":%d}`
	}
	const card = `{"id":"` + receiptDisk + `","name":"data","size":10,"state":"available","vms":[]}`
	inner := w.rt.extra
	w.rt.extra = func(r *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == path && r.Method == http.MethodPost:
			if f.posts.Add(1) == 1 && lost {
				return nil, io.ErrUnexpectedEOF
			}
			rec.WriteHeader(http.StatusCreated)
			io.WriteString(rec, card)
		case r.URL.Path == path && r.Method == http.MethodGet:
			switch status := f.list.Load().(string); status {
			case "404":
				rec.WriteHeader(http.StatusNotFound)
				io.WriteString(rec, `{"message":"not found"}`)
			case "empty":
				fmt.Fprintf(rec, envelope, "", 0)
			default:
				row := `{"id":"` + receiptDisk + `","name":"data","availability_zone":{"id":"` + receiptZoneID + `"}` + status + `}`
				fmt.Fprintf(rec, envelope, row, 1)
			}
		case r.URL.Path == path+"/"+receiptDisk && r.Method == http.MethodGet:
			f.cards.Add(1)
			if f.deletes.Load() > 0 {
				rec.WriteHeader(http.StatusNotFound)
				io.WriteString(rec, `{"message":"disk not found"}`)
			} else {
				io.WriteString(rec, card)
			}
		case r.URL.Path == path+"/"+receiptDisk && r.Method == http.MethodDelete:
			f.deletes.Add(1)
			if f.loseDelete.Load() {
				return nil, io.ErrUnexpectedEOF
			}
			rec.WriteHeader(http.StatusNoContent)
		case strings.HasSuffix(r.URL.Path, "/price-calculation"):
			io.WriteString(rec, `{"total":0}`)
		case r.URL.Path == "/api/v1/availability-zones":
			io.WriteString(rec, `{"items":[{"name":"zone-Xy","id":"`+receiptZoneID+`"},{"name":"zone-xy","id":"`+pvZone+`"}],"total":2}`)
		default:
			return inner(r)
		}
		return rec.Result(), nil
	}
	return f
}

func (f *createReceiptWorld) call(t *testing.T, wantErr bool, tool string, args map[string]any, argv ...string) map[string]any {
	t.Helper()
	newProcess()
	var m map[string]any
	var raw string
	var failed bool
	if f.surface == "cli" {
		code, out, stderr := runCLI(t, "", append([]string{"--json"}, argv...)...)
		raw, failed = out+stderr, code != 0
		if failed {
			e, ok := errorEnvelope(stderr)
			if !ok {
				t.Fatalf("%s: expected JSON error: %s", tool, raw)
			}
			m = e.Details
		} else if err := json.Unmarshal([]byte(out), &m); err != nil {
			t.Fatalf("%s: %v: %s", tool, err, raw)
		}
	} else {
		agent := mcp.New(toolEngine, "fixture")
		declareStateDir(agent)
		if tool == "disk_create" {
			delete(args, "confirmed")
			preview := stdioDetails(t, agent, tool, args)
			if id := preview["preview_id"]; id != nil {
				args["preview_id"] = id
			}
			args["confirmed"] = true
		}
		m, raw, failed = callStdioMCPTool(t, agent, tool, args)
	}
	if failed != wantErr {
		t.Fatalf("%s: error=%v, want %v: %s", tool, failed, wantErr, raw)
	}
	return m
}

func (f *createReceiptWorld) createDisk(t *testing.T, lost bool, zone, typ string) map[string]any {
	t.Helper()
	return f.call(t, lost, "disk_create", map[string]any{"name": "data", "size_gb": 10, "zone": zone, "disk_type": typ, "confirmed": true},
		"--yes", "disk", "create", "data", "--size-gb", "10", "--zone", zone, "--disk-type", typ)
}

func (f *createReceiptWorld) doctor(t *testing.T, original, want string) {
	t.Helper()
	m := f.call(t, false, "doctor", map[string]any{}, "doctor")
	var status string
	for _, entry := range m["checks"].([]any) {
		c := entry.(map[string]any)
		if c["name"] == "pending operation" {
			status, _ = c["status"].(string)
		}
	}
	left := intent.Pending(intent.Dir(f.root))
	closed := want == "ok"
	if status != want || closed && len(left) != 0 || !closed && (len(left) != 1 || left[0].ID != original) {
		t.Fatalf("want %s for %s, pending=%+v, checks=%v", want, original, left, m["checks"])
	}
	var found, unknown int
	for _, l := range journalLines(t, f.root) {
		if l.IntentID == original {
			switch l.Outcome {
			case history.Found:
				if l.ResourceID != receiptDisk {
					t.Fatalf("wrong resource: %+v", l)
				}
				found++
			case history.Unknown:
				unknown++
			}
		}
	}
	if unknown != 1 || closed && found != 1 || !closed && found != 0 {
		t.Fatalf("unknown=%d found=%d for %s", unknown, found, original)
	}
}

func TestDoctor_InvalidOrMissingResourceStatus_CLIAndMCP(t *testing.T) {
	for _, surface := range []string{"cli", "mcp"} {
		for _, kind := range []string{"disk", "vpc"} {
			t.Run(kind+"/"+surface, func(t *testing.T) {
				f := newCreateReceiptWorld(t, surface, kind, true)
				if kind == "disk" {
					f.createDisk(t, true, receiptZoneID, receiptTypeID)
				} else {
					f.call(t, true, "vpc_create", map[string]any{"name": "data", "confirmed": true}, "--yes", "vpc", "create", "data")
				}
				pending := intent.Pending(intent.Dir(f.root))
				if len(pending) != 1 || f.posts.Load() != 1 {
					t.Fatalf("POSTs=%d open=%+v", f.posts.Load(), pending)
				}
				for _, fields := range []string{
					"missing", `,"status":"???"`, `,"status":""`, `,"state":"???"`, `,"state":""`, `,"state":null`, `,"status":null`,
					`,"state":"active","status":"bad status"`, `,"status":"active","state":null`, `,"status":"active","state":"deleted"`,
				} {
					t.Run(fields, func(t *testing.T) {
						if fields == "missing" {
							fields = ""
						}
						f.list.Store(fields)
						for range 2 {
							f.doctor(t, pending[0].ID, "warn")
						}
					})
				}
				f.list.Store(`,"status":"active"`)
				if kind == "disk" {
					f.list.Store(`,"status":"available"`)
				}
				f.doctor(t, pending[0].ID, "ok")
			})
		}
	}
}

func TestDiskCreate_CompletedReceipt_CLIAndMCP(t *testing.T) {
	for _, surface := range []string{"cli", "mcp"} {
		t.Run("profiles/"+surface, func(t *testing.T) {
			f := newCreateReceiptWorld(t, surface, "disk", false)
			for i, scope := range []struct{ project, key string }{
				{pvProject, "0"}, {receiptZoneID, "0"}, {pvProject, "1"}, {pvProject, "0"},
			} {
				t.Setenv("CLOUDRU_KEY_ID", strings.Repeat(scope.key, 32))
				t.Setenv("CLOUDRU_PROJECT_ID", scope.project)
				got := f.createDisk(t, false, receiptZoneID, receiptTypeID)
				if i < 3 && got["status"] != "created" || i == 3 && (got["repeat_of"] == nil || f.posts.Load() != 3) {
					t.Fatalf("profile %d: posts=%d result=%v", i, f.posts.Load(), got)
				}
			}
		})
		t.Run("older_intent/"+surface, func(t *testing.T) {
			f := newCreateReceiptWorld(t, surface, "disk", true)
			f.createDisk(t, true, receiptZoneID, receiptTypeID)
			dir := intent.Dir(f.root)
			left := intent.Pending(dir)
			if len(left) != 1 || left[0].Print == "" {
				t.Fatalf("pending=%+v", left)
			}
			old := left[0]
			old.MadeFingerprint = ""
			b, err := json.Marshal(old)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, old.ID+".json"), b, 0o600); err != nil {
				t.Fatal(err)
			}
			f.list.Store(`,"status":"available"`)
			f.doctor(t, old.ID, "ok")
			f.list.Store("empty")
			got := f.createDisk(t, true, receiptZoneID, receiptTypeID)
			if got["status"] != "confirmation_required" || got["repeat_of"] == nil || f.posts.Load() != 1 {
				t.Fatalf("unverified old arguments: posts=%d result=%v", f.posts.Load(), got)
			}
		})
		for _, source := range []string{"created", "found"} {
			t.Run(source+"/"+surface, func(t *testing.T) {
				lost := source == "found"
				f := newCreateReceiptWorld(t, surface, "disk", lost)
				first := f.createDisk(t, lost, receiptZoneID, receiptTypeID)
				if lost {
					left := intent.Pending(intent.Dir(f.root))
					if len(left) != 1 {
						t.Fatalf("pending=%+v", left)
					}
					f.list.Store(`,"state":"available"`)
					f.doctor(t, left[0].ID, "ok")
				} else if first["status"] != "created" {
					t.Fatalf("initial create: %v", first)
				}
				for _, mode := range []string{"empty", "404"} {
					f.list.Store(mode)
					for _, upper := range []bool{false, true} {
						zone, typ := receiptZoneID, receiptTypeID
						if upper {
							zone, typ = strings.ToUpper(zone), strings.ToUpper(typ)
						}
						before := f.cards.Load()
						got := f.createDisk(t, false, zone, typ)
						rep, _ := got["repeat_of"].(map[string]any)
						if f.posts.Load() != 1 || f.cards.Load() <= before || rep["id"] != receiptDisk || got["status"] != "waiting" || mode == "404" && got["resource_status_error"] != "NOT_FOUND" {
							t.Fatalf("list=%q upper=%v posts=%d cards=%d: %v", mode, upper, f.posts.Load(), f.cards.Load()-before, got)
						}
					}
				}
				f.list.Store("empty")
				del := f.call(t, false, "disk_delete", map[string]any{"disk_id": receiptDisk, "confirmed": true}, "--yes", "disk", "delete", receiptDisk)
				if del["status"] != "deleted" || f.deletes.Load() != 1 {
					t.Fatalf("delete: %v", del)
				}
				got := f.createDisk(t, false, receiptZoneID, receiptTypeID)
				if got["status"] != "created" || got["repeat_of"] != nil || f.posts.Load() != 2 {
					t.Fatalf("recreate: %v", got)
				}
			})
		}
		for _, verify := range []string{"doctor", "delete"} {
			t.Run("verified_delete/"+verify+"/"+surface, func(t *testing.T) {
				f := newCreateReceiptWorld(t, surface, "disk", false)
				f.createDisk(t, false, receiptZoneID, receiptTypeID)
				f.loseDelete.Store(true)
				f.call(t, true, "disk_delete", map[string]any{"disk_id": receiptDisk, "confirmed": true}, "--yes", "disk", "delete", receiptDisk)
				pending := intent.Pending(intent.Dir(f.root))
				if len(pending) != 1 || !pending[0].Sent || pending[0].Tool != "disk_delete" {
					t.Fatalf("unresolved delete: %+v", pending)
				}
				before, sent := f.cards.Load(), f.deletes.Load()
				if verify == "doctor" {
					f.call(t, false, "doctor", map[string]any{}, "doctor")
				} else {
					del := f.call(t, false, "disk_delete", map[string]any{"disk_id": receiptDisk, "confirmed": true}, "--yes", "disk", "delete", receiptDisk)
					if del["status"] != "already_deleted" || del["previous_delete"] == nil {
						t.Fatalf("repeat delete: %v", del)
					}
				}
				if len(intent.Pending(intent.Dir(f.root))) != 0 || f.cards.Load() <= before || sent == 0 || f.deletes.Load() != sent {
					t.Fatal("delete did not settle by ID")
				}
				got := f.createDisk(t, false, receiptZoneID, receiptTypeID)
				if got["status"] != "created" || got["repeat_of"] != nil || f.posts.Load() != 2 {
					t.Fatalf("recreate: %v", got)
				}
			})
		}
		t.Run("opaque/"+surface, func(t *testing.T) {
			f := newCreateReceiptWorld(t, surface, "disk", false)
			for _, zone := range []string{"zone-Xy", "zone-xy"} {
				if got := f.createDisk(t, false, zone, receiptTypeID); got["status"] != "created" || got["repeat_of"] != nil {
					t.Fatalf("zone=%s: %v", zone, got)
				}
			}
			if f.posts.Load() != 2 {
				t.Fatalf("POSTs=%d", f.posts.Load())
			}
		})
	}
}

func TestDiskCreate_LostPostAndEmptyListRequiresNewDecision(t *testing.T) {
	for _, surface := range []string{"cli", "mcp"} {
		t.Run(surface, func(t *testing.T) {
			f := newCreateReceiptWorld(t, surface, "disk", true)
			f.createDisk(t, true, receiptZoneID, receiptTypeID)
			if f.posts.Load() != 1 || len(intent.Pending(intent.Dir(f.root))) != 1 {
				t.Fatal("lost create must leave one receipt after exactly one POST")
			}
			if surface == "cli" {
				argv := []string{"disk", "create", "data", "--size-gb", "10", "--zone", receiptZoneID, "--disk-type", receiptTypeID}
				for range 2 {
					newProcess()
					code, out, stderr := runCLI(t, "", append([]string{"--yes", "--json"}, argv...)...)
					e, ok := errorEnvelope(stderr)
					if code != 3 || !ok || e.Code != 3 || e.Reason != "CONFIRMATION_REQUIRED" || f.posts.Load() != 1 {
						t.Fatalf("blind retry: exit %d POSTs=%d %s %s", code, f.posts.Load(), out, stderr)
					}
				}
				oldTTY, oldIn := confirm.StdinIsTTY, confirm.Stdin
				t.Cleanup(func() { confirm.StdinIsTTY, confirm.Stdin = oldTTY, oldIn })
				confirm.StdinIsTTY = func() bool { return true }
				confirm.Stdin = strings.NewReader("y\n")
				newProcess()
				if code, out, stderr := runCLI(t, "", argv...); code != 0 {
					t.Fatalf("explicit approval: exit %d %s %s", code, out, stderr)
				}
			} else {
				s := mcp.New(toolEngine, "fixture")
				declareStateDir(s)
				args := map[string]any{"name": "data", "size_gb": 10, "zone": receiptZoneID, "disk_type": receiptTypeID, "confirmed": true}
				ask := func() (string, any) {
					t.Helper()
					m, raw, failed := callStdioMCPTool(t, s, "disk_create", args)
					cut, _ := m["interrupted"].(map[string]any)
					token, _ := cut["retry_confirmation"].(string)
					if !failed || m["status"] != "confirmation_required" || m["reason"] != "CONFIRMATION_REQUIRED" || cut["read_tool"] != "disk_list" || token == "" || f.posts.Load() != 1 {
						t.Fatalf("blind retry: POSTs=%d %s", f.posts.Load(), raw)
					}
					return token, m["preview_id"]
				}
				token, _ := ask()
				_, pid := ask()
				args["retry_confirmation"] = token
				args["size_gb"] = 11
				if next, _ := ask(); next == token {
					t.Fatal("decision was not bound to the displayed disk size")
				}
				args["size_gb"] = 10
				args["preview_id"] = pid
				if m, raw, failed := callStdioMCPTool(t, s, "disk_create", args); failed || m["status"] != "created" {
					t.Fatalf("approved retry: %s", raw)
				}
				if m, raw, failed := callStdioMCPTool(t, s, "disk_create", args); !failed || m["status"] != "confirmation_required" {
					t.Fatalf("spent token accepted: %s", raw)
				}
			}
			if f.posts.Load() != 2 || len(intent.Pending(intent.Dir(f.root))) != 0 {
				t.Fatalf("expected one additional POST and no open receipts: POSTs=%d pending=%v", f.posts.Load(), intent.Pending(intent.Dir(f.root)))
			}
		})
	}
}
