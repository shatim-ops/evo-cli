// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

func gatewayRegistry(root, endpoint string) *Registry {
	r := New(func(map[string]any) (*engine.Engine, error) {
		return &engine.Engine{Config: config.Config{ProjectID: dbaasProject, Region: "ru.AZ-1", KeyID: "network-test-key", Secret: "test"}, Auth: staticToken{}, Cloud: provision.NewCloudRuAdapter(nil, endpoint), StateDir: root, Printer: output.NewWithWriter(io.Discard, output.ModeText, false)}, nil
	})
	r.SetStateDir(root)
	return r
}

func gatewayServer(t *testing.T, post http.HandlerFunc) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/availability-zones", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"items":[{"id":%q,"name":"ru.AZ-1"},{"id":%q,"name":"ru.AZ-2"}],"total":2}`, zoneAZ1, zoneAZ2)
	})
	mux.HandleFunc("GET /api/v1/nat-gateways", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("project_id") != dbaasProject {
			t.Errorf("wrong list project: %s", r.URL)
		}
		io.WriteString(w, `{"items":[],"total":0}`)
	})
	mux.HandleFunc("POST /api/v1/nat-gateways", post)
	s := httptest.NewServer(mux)
	t.Cleanup(s.Close)
	return s
}

func TestGatewayRetryBoundToAllInterruptedSends(t *testing.T) {
	root := t.TempDir()
	t.Setenv(config.EnvConfigDir, t.TempDir())
	var writes atomic.Int32
	s := gatewayServer(t, func(w http.ResponseWriter, req *http.Request) {
		writes.Add(1)
		var body map[string]any
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil || body["name"] != "egress" || body["nat_type"] != provision.NATTypePublicSNAT || body["availability_zone_id"] != zoneAZ1 || body["project_id"] != dbaasProject || req.URL.Query().Get("project_id") != dbaasProject {
			t.Errorf("unexpected create: %s %v", req.URL, body)
		}
		http.Error(w, `{"message":"gateway timeout"}`, http.StatusGatewayTimeout)
	})
	r := gatewayRegistry(root, s.URL)
	args := map[string]any{"name": "egress", "confirmed": true}
	call := func(args map[string]any) map[string]any {
		t.Helper()
		m, _, _ := callNamed(t, r, "snat_create", args)
		return m
	}
	ask := func(args map[string]any, n int32) string {
		t.Helper()
		m := call(args)
		in, _ := m["interrupted"].(map[string]any)
		token := stringArg(in, "retry_confirmation")
		if m["status"] != "confirmation_required" || token == "" || in["read_tool"] != "snat_list" || writes.Load() != n {
			t.Fatalf("want question after %d writes; got %d: %v", n, writes.Load(), m)
		}
		return token
	}
	if got := call(args); got["reason"] == nil || writes.Load() != 1 {
		t.Fatalf("first create: %v, %d writes", got, writes.Load())
	}
	first := ask(args, 1)
	r = gatewayRegistry(root, s.URL)
	fresh := ask(args, 1)
	retry := maps.Clone(args)
	retry["retry_confirmation"] = first
	if ask(retry, 1) != fresh || fresh == first {
		t.Fatal("previous process authorized a write")
	}
	sameTarget := maps.Clone(args)
	sameTarget["availability_zone_id"] = zoneAZ1
	sameTarget["retry_confirmation"] = fresh
	if ask(sameTarget, 1) == fresh {
		t.Fatal("decision crossed argument sets for the same target")
	}
	other := maps.Clone(args)
	other["name"] = "other"
	other["retry_confirmation"] = fresh
	if ask(other, 1) == fresh {
		t.Fatal("decision crossed gateway names")
	}
	other = maps.Clone(args)
	other["zone"] = "ru.AZ-2"
	other["retry_confirmation"] = fresh
	if ask(other, 1) == fresh {
		t.Fatal("decision crossed availability zones")
	}
	dir := intent.Dir(root)
	pending := intent.Pending(dir)
	if len(pending) != 1 || !pending[0].Sent || !pending[0].Ended {
		t.Fatalf("earlier send missing: %+v", pending)
	}
	for _, key := range []struct{ name, zone string }{{"egress", zoneAZ2}, {"other", zoneAZ1}} {
		source := pending[0]
		source.Name, source.Target = key.name, "availability_zone_id="+key.zone
		if _, err := intent.Open(dir, source); err != nil {
			t.Fatal(err)
		}
		retry["retry_confirmation"] = fresh
		next := ask(retry, 1)
		if next == fresh {
			t.Fatal("new interrupted source did not invalidate decision")
		}
		fresh = next
	}
	if len(intent.Pending(dir)) != 3 {
		t.Fatal("issuing a question retired its sources")
	}
	retry["retry_confirmation"] = fresh
	if got := call(retry); got["reason"] == nil || writes.Load() != 2 {
		t.Fatalf("new human decision: %v, %d writes", got, writes.Load())
	}
	ask(retry, 2)
	if kept := intent.Pending(dir); len(kept) != 1 || kept[0].ID == pending[0].ID || !kept[0].Sent {
		t.Fatalf("remaining records: %+v", kept)
	}
}

func TestGatewayRetryIncludesBothOverlappingReceipts(t *testing.T) {
	t.Setenv(config.EnvConfigDir, t.TempDir())
	var posts atomic.Int32
	server := gatewayServer(t, func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"id":"00000000-0000-4000-8000-%012d","status":"CREATED"}`, posts.Add(1))
	})
	root, backup := t.TempDir(), t.TempDir()
	reg := gatewayRegistry(root, server.URL)
	create := func(r *Registry, name, zone, token string) map[string]any {
		t.Helper()
		args := map[string]any{"name": name, "availability_zone_id": zone, "confirmed": true}
		if token != "" {
			args["retry_confirmation"] = token
		}
		result, _, _ := callNamed(t, r, "snat_create", args)
		return result
	}
	for _, start := range []struct {
		reg        *Registry
		name, zone string
	}{{reg, "east", zoneAZ1}, {gatewayRegistry(backup, server.URL), "west", zoneAZ2}} {
		if m := create(start.reg, start.name, start.zone, ""); m["status"] != "created" {
			t.Fatalf("initial create: %v", m)
		}
	}
	then := clock.Now().Add(48 * time.Hour)
	now := clock.Now
	clock.Now = func() time.Time { return then }
	t.Cleanup(func() { clock.Now = now })
	question := func(token string) string {
		t.Helper()
		m := create(reg, "east", zoneAZ2, token)
		cut, _ := m["interrupted"].(map[string]any)
		fresh := stringArg(cut, "retry_confirmation")
		if m["status"] != "confirmation_required" || fresh == "" || posts.Load() != 2 {
			t.Fatalf("expected a fresh decision before sending, posts=%d: %v", posts.Load(), m)
		}
		return fresh
	}
	original := question("")
	// Restore another accepted create for the same zone under a different name.
	// A decision issued before it appeared no longer covers the complete history.
	files, err := filepath.Glob(filepath.Join(MadeDir(backup), "*.json"))
	if err != nil || len(files) != 1 {
		t.Fatalf("backup receipt: %v, %v", files, err)
	}
	if err := os.Rename(files[0], filepath.Join(MadeDir(root), filepath.Base(files[0]))); err != nil {
		t.Fatal(err)
	}
	fresh := question(original)
	if original == fresh {
		t.Fatal("the additional overlapping receipt did not invalidate the earlier decision")
	}
	if m := create(reg, "east", zoneAZ2, fresh); m["status"] != "created" || posts.Load() != 3 || madeFiles(t, reg) != 1 {
		t.Fatalf("approved replacement, posts=%d, receipts=%d: %v", posts.Load(), madeFiles(t, reg), m)
	}
	create(reg, "east", zoneAZ2, fresh)
	if posts.Load() != 3 {
		t.Fatalf("replayed decision caused POST %d", posts.Load())
	}
}

func TestGatewayConcurrentProcesses(t *testing.T) {
	const env = "EVO_TEST_NETWORK_CREATE_DIR"
	if root := os.Getenv(env); root != "" {
		var start [1]byte
		if _, err := io.ReadFull(os.Stdin, start[:]); err != nil {
			t.Fatal(err)
		}
		r := gatewayRegistry(root, os.Getenv("EVO_TEST_NETWORK_ENDPOINT"))
		m, _, _ := callNamed(t, r, "snat_create", map[string]any{"name": "egress", "confirmed": true})
		if m["going_on"] == nil && m["reason"] != "API_ERROR" {
			t.Fatalf("unexpected result: %v", m)
		}
		if m["going_on"] != nil {
			fmt.Println("observed active creator")
		}
		return
	}
	root := t.TempDir()
	t.Setenv(config.EnvConfigDir, t.TempDir())
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	var writes atomic.Int32
	release := make(chan struct{})
	var once sync.Once
	finish := func() { once.Do(func() { close(release) }) }
	s := gatewayServer(t, func(w http.ResponseWriter, _ *http.Request) {
		if writes.Add(1) == 1 {
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
		http.Error(w, `{"message":"gateway timeout"}`, http.StatusGatewayTimeout)
	})
	defer finish()
	type process struct {
		cmd *exec.Cmd
		in  io.WriteCloser
		log bytes.Buffer
	}
	children := make([]process, 2)
	done := make(chan int, 2)
	for i := range children {
		c := &children[i]
		c.cmd = exec.CommandContext(ctx, os.Args[0], "-test.run=^TestGatewayConcurrentProcesses$")
		c.cmd.Env = append(os.Environ(), env+"="+root, "EVO_TEST_NETWORK_ENDPOINT="+s.URL)
		c.cmd.Stdout, c.cmd.Stderr = &c.log, &c.log
		var err error
		if c.in, err = c.cmd.StdinPipe(); err != nil {
			t.Fatal(err)
		}
		if err = c.cmd.Start(); err != nil {
			t.Fatal(err)
		}
		go func() { _ = c.cmd.Wait(); done <- i }()
	}
	for i := range children {
		if _, err := children[i].in.Write([]byte("x")); err != nil {
			t.Fatal(err)
		}
		children[i].in.Close()
	}
	first := <-done
	finish()
	<-done
	for i := range children {
		c := &children[i]
		if !c.cmd.ProcessState.Success() {
			t.Errorf("child %d: %s", i, c.log.String())
		}
	}
	if writes.Load() != 1 || !strings.Contains(children[first].log.String(), "observed active creator") {
		t.Fatalf("incoming POSTs %d, first result %s", writes.Load(), children[first].log.String())
	}
	records := intent.Pending(intent.Dir(root))
	if len(records) != 1 || !records[0].Sent || !records[0].Ended {
		t.Fatalf("missing interrupted send: %+v", records)
	}
}

// A call waiting for the lock can be cancelled before it opens a receipt.
// The second descriptor represents a separate client of the same state.
func TestCreateReservationHonorsLockAndCancellation(t *testing.T) {
	root := t.TempDir()
	t.Setenv(config.EnvConfigDir, t.TempDir())
	dir := intent.Dir(root)
	first, err := intent.LockCreate(t.Context(), dir, "snat_create\x00"+dbaasProject)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	var writes atomic.Int32
	s := gatewayServer(t, func(w http.ResponseWriter, _ *http.Request) {
		writes.Add(1)
		http.Error(w, "unavailable", http.StatusGatewayTimeout)
	})
	r := gatewayRegistry(root, s.URL)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	tool, _ := r.Lookup("snat_create")
	answer, failed := tool.Handler(ctx, map[string]any{"name": "egress", "availability_zone_id": zoneAZ1, "confirmed": true})
	if !failed || answerReason(answer) != "INTERRUPTED" || writes.Load() != 0 || len(intent.Pending(dir)) != 0 {
		t.Fatalf("cancelled reservation: %s, writes=%d", answer, writes.Load())
	}
	locks, err := filepath.Glob(filepath.Join(dir, "create-*.lock"))
	if err != nil || len(locks) != 1 {
		t.Fatalf("locks %v: %v", locks, err)
	}
}

func TestNetworkCreateStopsWhenJournalCannotBeListed(t *testing.T) {
	root := t.TempDir()
	t.Setenv(config.EnvConfigDir, t.TempDir())
	if err := os.WriteFile(intent.ConfigDir(), []byte("unavailable"), 0600); err != nil {
		t.Fatal(err)
	}
	var writes atomic.Int32
	s := gatewayServer(t, func(w http.ResponseWriter, _ *http.Request) {
		writes.Add(1)
		http.Error(w, "unavailable", http.StatusGatewayTimeout)
	})
	r := gatewayRegistry(root, s.URL)
	out, text, failed := callNamed(t, r, "snat_create", map[string]any{"name": "egress", "confirmed": true})
	if !failed || out["reason"] != "CONFIG_INVALID" || writes.Load() != 0 || strings.Contains(text, intent.ConfigDir()) {
		t.Fatalf("unreadable journal, writes=%d: %s", writes.Load(), text)
	}
}

func TestNetworkCreateStopsOnUnreadableReceipt(t *testing.T) {
	root := t.TempDir()
	t.Setenv(config.EnvConfigDir, t.TempDir())
	dir := intent.Dir(root)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "0123456789abcdef.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	var writes atomic.Int32
	s := gatewayServer(t, func(w http.ResponseWriter, _ *http.Request) {
		writes.Add(1)
		w.WriteHeader(http.StatusAccepted)
	})
	out, text, failed := callNamed(t, gatewayRegistry(root, s.URL), "snat_create", map[string]any{"name": "egress", "confirmed": true})
	if !failed || out["reason"] != "CONFIG_INVALID" || writes.Load() != 0 {
		t.Fatalf("unreadable receipt, writes=%d: %s", writes.Load(), text)
	}
}

func TestGatewayChecksInterruptedRecordsUnderTheCreateLock(t *testing.T) {
	root := t.TempDir()
	t.Setenv(config.EnvConfigDir, t.TempDir())
	var verified bool
	r := gatewayRegistry(root, "")
	eng, err := r.newEngine(nil)
	if err != nil {
		t.Fatal(err)
	}
	dir := intent.Dir(root)
	_, err = intent.Open(dir, intent.Intent{Tool: "snat_create", Name: "egress", Target: "availability_zone_id=" + zoneAZ1, ProjectID: dbaasProject, Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng), Sent: true, Ended: true})
	if err != nil {
		t.Fatal(err)
	}
	r.Wrap("snat_list", func(Handler) Handler {
		return func(ctx context.Context, _ map[string]any) (string, bool) {
			cancelled, cancel := context.WithCancel(ctx)
			cancel()
			other, err := intent.LockCreate(cancelled, dir, "snat_create\x00"+dbaasProject)
			if err == nil {
				other.Close()
				t.Fatal("another process could enter during the interrupted-resource lookup")
			}
			verified = true
			return `{"nat_gateways":[]}`, false
		}
	})
	f := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
		if req.Method != http.MethodGet {
			t.Errorf("unexpected write: %s", req.Method)
		}
		if req.URL.Path == "/api/v1/availability-zones" {
			fmt.Fprintf(w, `{"items":[{"name":"ru.AZ-1","id":%q}],"total":1}`, zoneAZ1)
		} else {
			io.WriteString(w, `{"items":[],"total":0}`)
		}
		return true
	}}
	build := r.newEngine
	r.newEngine = func(over map[string]any) (*engine.Engine, error) {
		eng, err := build(over)
		eng.Cloud = provision.NewCloudRuAdapter(&http.Client{Transport: f}, "")
		return eng, err
	}
	out, text, _ := callNamed(t, r, "snat_create", map[string]any{"name": "egress", "confirmed": true})
	if !verified || out["interrupted"] == nil {
		t.Fatalf("missing locked lookup or warning: %s", text)
	}
}

// Simulate a disconnect between the durable send mark and delivery to the
// receiving API. An empty list cannot distinguish it from a lost response.
func TestGatewayMarkedButUndelivered(t *testing.T) {
	root := t.TempDir()
	t.Setenv(config.EnvConfigDir, t.TempDir())
	var writes atomic.Int32
	s := gatewayServer(t, func(w http.ResponseWriter, _ *http.Request) {
		writes.Add(1)
		http.Error(w, "unavailable", http.StatusGatewayTimeout)
	})
	r := gatewayRegistry(root, s.URL)
	build := r.newEngine
	checkedPreflight := false
	marked := false
	r.newEngine = func(over map[string]any) (*engine.Engine, error) {
		eng, err := build(over)
		eng.Cloud = provision.NewCloudRuAdapter(&http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/api/v1/nat-gateways" && !marked {
				// Try the reservation once at the last list and at the first send.
				probe, cancel := context.WithCancel(req.Context())
				cancel()
				lock, err := intent.LockCreate(probe, intent.Dir(root), networkLockScope("snat_create", dbaasProject, ""))
				if err == nil {
					lock.Close()
				}
				if req.Method == http.MethodGet {
					if !errors.Is(err, context.Canceled) {
						t.Fatalf("reservation during preflight: %v", err)
					}
					checkedPreflight = true
				} else if err != nil {
					t.Fatalf("reservation after the sent mark: %v", err)
				}
			}
			if req.Method == http.MethodPost {
				records := intent.Pending(intent.Dir(root))
				if len(records) != 1 || !records[0].Sent {
					t.Fatalf("before delivery: %+v", records)
				}
				marked = true
				return nil, context.Canceled
			}
			return http.DefaultTransport.RoundTrip(req)
		})}, s.URL)
		return eng, err
	}
	args := map[string]any{"name": "egress", "confirmed": true}
	callNamed(t, r, "snat_create", args)
	next := gatewayRegistry(root, s.URL)
	out, text, _ := callNamed(t, next, "snat_create", args)
	if !checkedPreflight || !marked || writes.Load() != 0 || out["interrupted"] == nil {
		t.Fatalf("preflight=%t marked=%t delivered=%d after restart: %s", checkedPreflight, marked, writes.Load(), text)
	}
}

func TestGatewayRecoveryRequiresOneLiveCompleteRow(t *testing.T) {
	r := New(nil)
	in := intent.Intent{Tool: "snat_create", Name: "egress", Target: "availability_zone_id=" + zoneAZ1, ProjectID: dbaasProject}
	row := map[string]any{"name": in.Name, "nat_type": provision.NATTypePublicSNAT, "availability_zone_id": zoneAZ1, "status": "ACTIVE", "id": "gateway"}
	var rows []map[string]any
	r.Wrap("snat_list", func(Handler) Handler {
		return func(context.Context, map[string]any) (string, bool) {
			return toJSON(map[string]any{"nat_gateways": rows}), false
		}
	})
	for _, tc := range []struct {
		field, value string
		extra        bool
	}{
		{"status", "DELETED", false}, {"id", "", true}, {"availability_zone_id", zoneAZ2, false}, {"nat_type", "Private", false}, {"name", "other", false},
	} {
		bad := maps.Clone(row)
		bad[tc.field] = tc.value
		rows = []map[string]any{bad}
		if tc.extra {
			rows = append(rows, row)
		}
		if _, ok, id := r.checkByList(t.Context(), in, dbaasProject); ok || id != "" {
			t.Fatalf("accepted %v: %q", rows, id)
		}
	}
	rows = []map[string]any{row}
	if _, ok, id := r.checkByList(t.Context(), in, dbaasProject); !ok || id != "gateway" {
		t.Fatalf("missed live gateway: %q", id)
	}
	in.AcceptedID = "other-gateway"
	if _, ok, _ := r.checkByList(t.Context(), in, dbaasProject); ok {
		t.Fatal("the recorded ID was replaced by a different gateway")
	}
}

func TestNetworkRetryChecksHistoricalRecordsAfterParentAdmission(t *testing.T) {
	for _, tool := range []string{"dns_record_create", "vpc_route_create"} {
		for _, scenario := range []string{"matching request", "missing identity", "other parties", "foreign project"} {
			t.Run(tool+"/"+scenario, func(t *testing.T) {
				t.Setenv(config.EnvConfigDir, t.TempDir())
				api := new(networkOperationAPI)
				r := waitingRegistry(t, api)
				r.SetProjectPolicy(projectscope.New([]string{raProject}))
				eng, _ := r.newEngine(nil)
				root, _ := r.stateDir()
				args := map[string]any{"zone_id": receiptZone, "type": "public", "name": "WWW.EAST.EXAMPLE.", "record_type": "a", "value": "192.0.2.1", "confirmed": true}
				old := intent.Intent{Tool: tool, Name: "WWW.EAST.EXAMPLE.", Target: "zone_id=" + strings.ToUpper(receiptZone),
					Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng), Sent: true, Ended: true, Surface: "historical-private-surface"}
				if tool == "vpc_route_create" {
					args = map[string]any{"vpc_id": faultVPC, "subnet": "192.0.2.0/24", "next_hop_vip_id": resMine, "confirmed": true}
					old.Name, old.Target = "", "vpc_id="+strings.ToUpper(faultVPC)
				}
				if scenario != "missing identity" {
					old.Canon = r.canonArgs(tool, args)
				}
				if scenario == "other parties" {
					old.Parties = []string{"other=" + resOther}
				}
				if scenario == "foreign project" {
					old.ProjectID = ownOther
				}
				in, err := intent.Open(intent.Dir(root), old)
				if err != nil {
					t.Fatal(err)
				}
				path := filepath.Join(in.Dir, in.ID+".json")
				before, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				out, answer, failed := callNamed(t, r, tool, args)
				recovery, _ := out["interrupted"].(map[string]any)
				token := stringArg(recovery, "retry_confirmation")
				if scenario == "foreign project" {
					if failed || api.posts != 1 || out["interrupted"] != nil {
						t.Fatalf("independent project, posts=%d: %s", api.posts, answer)
					}
				} else if out["status"] != "confirmation_required" || api.posts != 0 || (token != "") != (scenario == "matching request") {
					t.Fatalf("historical record, posts=%d: %s", api.posts, answer)
				}
				if token != "" {
					args["retry_confirmation"] = token
					_, answer, failed = callNamed(t, r, tool, args)
					if failed || api.posts != 1 {
						t.Fatalf("fresh consent, posts=%d: %s", api.posts, answer)
					}
				}
				after, err := os.ReadFile(path)
				if err != nil || !bytes.Equal(before, after) || strings.Contains(answer, old.Surface) || strings.Contains(answer, in.Dir) {
					t.Fatalf("historical record was changed or exposed: %s, %v", answer, err)
				}
			})
		}
	}
}
