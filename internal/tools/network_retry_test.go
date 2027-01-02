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
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/i18n"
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
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	restoreNow := clock.Now
	clock.Now = func() time.Time { return now }
	t.Cleanup(func() { clock.Now = restoreNow })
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
	early := call(args)
	earlyCut, _ := early["interrupted"].(map[string]any)
	if early["status"] != "confirmation_required" || early["reason"] != "CONFIRMATION_REQUIRED" || earlyCut["wait_seconds"] == nil || stringArg(earlyCut, "retry_confirmation") != "" || writes.Load() != 1 {
		t.Fatalf("expected visibility window wait: %v", early)
	}
	now = now.Add(networkVisibilityWindow)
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
	now = now.Add(networkVisibilityWindow)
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
	out, text, _ := callWithoutNewApproval(t, r, "snat_create", map[string]any{"name": "egress", "confirmed": true})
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
			if req.URL.Path == "/api/v1/nat-gateways" && !marked && confirmAttempted(req.Context()) {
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
				now := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
				restore := clock.Now
				clock.Now = func() time.Time { return now }
				t.Cleanup(func() { clock.Now = restore })

				api := new(networkOperationAPI)
				policy := projectscope.New([]string{raProject})
				r := waitingRegistry(t, api)
				r.SetProjectPolicy(policy)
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
				} else if scenario == "matching request" {
					wait, _ := recovery["wait_seconds"].(float64)
					if !failed || out["status"] != "confirmation_required" || api.posts != 0 || token != "" || int(wait) != 60 {
						t.Fatalf("historical record first observation expected wait_seconds=60 without token, posts=%d: %s", api.posts, answer)
					}
					// Process restart at +30s: wait drops to 30s (scoped observation persisted without mutating the historical receipt).
					now = now.Add(30 * time.Second)
					rMid := waitingRegistry(t, api)
					rMid.SetStateDir(root)
					rMid.SetProjectPolicy(policy)
					out, answer, failed = callNamed(t, rMid, tool, args)
					recovery, _ = out["interrupted"].(map[string]any)
					wait, _ = recovery["wait_seconds"].(float64)
					if !failed || out["status"] != "confirmation_required" || api.posts != 0 || stringArg(recovery, "retry_confirmation") != "" || int(wait) != 30 {
						t.Fatalf("historical record after restart at +30s expected wait_seconds=30, posts=%d: %s", api.posts, answer)
					}
					// Process restart at +61s: complete empty read opens preview + retry_confirmation token.
					now = now.Add(31 * time.Second)
					rAfter := waitingRegistry(t, api)
					rAfter.SetStateDir(root)
					rAfter.SetProjectPolicy(policy)
					out, answer, failed = callNamed(t, rAfter, tool, args)
					recovery, _ = out["interrupted"].(map[string]any)
					token = stringArg(recovery, "retry_confirmation")
					if !failed || out["status"] != "confirmation_required" || api.posts != 0 || token == "" {
						t.Fatalf("historical record after window and restart expected token, posts=%d: %s", api.posts, answer)
					}
					args["retry_confirmation"] = token
					_, answer, failed = callNamed(t, rAfter, tool, args)
					if failed || api.posts != 1 {
						t.Fatalf("fresh consent, posts=%d: %s", api.posts, answer)
					}
				} else if out["status"] != "confirmation_required" || api.posts != 0 || token != "" {
					t.Fatalf("historical record, posts=%d: %s", api.posts, answer)
				}
				after, err := os.ReadFile(path)
				if err != nil || !bytes.Equal(before, after) || strings.Contains(answer, old.Surface) || strings.Contains(answer, in.Dir) {
					t.Fatalf("historical record was changed or exposed: %s, %v", answer, err)
				}
			})
		}
	}
}

func TestSNATLegacyEmptyZoneReceiptIsolation(t *testing.T) {
	for _, tc := range []struct {
		name      string
		curName   string
		curTarget string
		oldName   string
		oldTarget string
		want      bool
	}{
		{"legacy empty zone different name", "new-gw", "availability_zone_id=" + zoneAZ1, "old-gw", "", false},
		{"legacy empty zone same name", "old-gw", "availability_zone_id=" + zoneAZ1, "old-gw", "", true},
		{"new empty zone different name", "new-gw", "", "old-gw", "availability_zone_id=" + zoneAZ1, false},
		{"rename in same zone", "new-gw", "availability_zone_id=" + zoneAZ1, "old-gw", "availability_zone_id=" + zoneAZ1, true},
		{"same name different zone", "old-gw", "availability_zone_id=" + zoneAZ2, "old-gw", "availability_zone_id=" + zoneAZ1, true},
		{"different name and zone", "new-gw", "availability_zone_id=" + zoneAZ2, "old-gw", "availability_zone_id=" + zoneAZ1, false},
		{"both empty", "", "", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := networkTargetsOverlap("snat_create", tc.curName, tc.curTarget, tc.oldName, tc.oldTarget); got != tc.want {
				t.Fatalf("networkTargetsOverlap(%q, %q, %q, %q) = %v, want %v", tc.curName, tc.curTarget, tc.oldName, tc.oldTarget, got, tc.want)
			}
		})
	}

	root := t.TempDir()
	t.Setenv(config.EnvConfigDir, t.TempDir())
	var posts atomic.Int32
	s := gatewayServer(t, func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"id":"00000000-0000-4000-8000-%012d","status":"CREATED"}`, posts.Add(1))
	})
	r := gatewayRegistry(root, s.URL)
	eng, err := r.newEngine(nil)
	if err != nil {
		t.Fatal(err)
	}
	dir := intent.Dir(root)
	if _, err := intent.Open(dir, intent.Intent{
		Tool:           "snat_create",
		Name:           "legacy-gw",
		Target:         "",
		ProjectID:      dbaasProject,
		Key:            eng.Maker(),
		KeyFingerprint: makerFingerprint(eng),
		Sent:           true,
		Ended:          true,
		StartedAt:      clock.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	// Unrelated name in an explicit zone must not be blocked by an old receipt without a zone.
	m, text, failed := callNamed(t, r, "snat_create", map[string]any{"name": "fresh-gw", "availability_zone_id": zoneAZ1, "confirmed": true})
	if failed || m["status"] != "created" || posts.Load() != 1 {
		t.Fatalf("independent gateway blocked by empty-zone receipt, posts=%d: %s", posts.Load(), text)
	}

	// Same name must still be blocked by the old receipt without a zone.
	m, text, failed = callNamed(t, r, "snat_create", map[string]any{"name": "legacy-gw", "availability_zone_id": zoneAZ2, "confirmed": true})
	if !failed || m["status"] != "confirmation_required" || posts.Load() != 1 {
		t.Fatalf("same-name gateway was not blocked by empty-zone receipt, posts=%d: %s", posts.Load(), text)
	}
}

func TestNetworkRetryVisibilityWindowAndListVerification(t *testing.T) {
	type scenario struct {
		tool     string
		readTool string
		billed   bool
		setup    func(t *testing.T) (r *Registry, args map[string]any, posts *atomic.Int32, setFailPost func(bool), setListMode func(string))
	}
	scenarios := []scenario{
		{
			tool:     "snat_create",
			readTool: "snat_list",
			billed:   true,
			setup: func(t *testing.T) (*Registry, map[string]any, *atomic.Int32, func(bool), func(string)) {
				var posts atomic.Int32
				var failPost atomic.Bool
				failPost.Store(true)
				var listMode atomic.Value
				listMode.Store("empty")
				mux := http.NewServeMux()
				mux.HandleFunc("GET /api/v1/availability-zones", func(w http.ResponseWriter, _ *http.Request) {
					fmt.Fprintf(w, `{"items":[{"id":%q,"name":"ru.AZ-1"},{"id":%q,"name":"ru.AZ-2"}],"total":2}`, zoneAZ1, zoneAZ2)
				})
				mux.HandleFunc("GET /api/v1/nat-gateways", func(w http.ResponseWriter, _ *http.Request) {
					switch listMode.Load().(string) {
					case "error":
						w.Header().Set("Retry-After", "0")
						http.Error(w, `{"message":"list unavailable"}`, http.StatusServiceUnavailable)
					case "incomplete":
						fmt.Fprintf(w, `{"items":[{"name":"egress","nat_type":%q,"availability_zone_id":%q}],"total":1}`, provision.NATTypePublicSNAT, zoneAZ1)
					default:
						io.WriteString(w, `{"items":[],"total":0}`)
					}
				})
				mux.HandleFunc("POST /api/v1/nat-gateways", func(w http.ResponseWriter, _ *http.Request) {
					n := posts.Add(1)
					if failPost.Load() {
						http.Error(w, `{"message":"gateway timeout"}`, http.StatusGatewayTimeout)
						return
					}
					fmt.Fprintf(w, `{"id":"00000000-0000-4000-8000-%012d","status":"CREATED"}`, n)
				})
				s := httptest.NewServer(mux)
				t.Cleanup(s.Close)
				r := gatewayRegistry(t.TempDir(), s.URL)
				base := r.newEngine
				r.newEngine = func(over map[string]any) (*engine.Engine, error) {
					eng, err := base(over)
					if eng != nil {
						cloud := provision.NewCloudRuAdapter(nil, s.URL)
						cloud.Backoff = time.Millisecond
						eng.Cloud = cloud
					}
					return eng, err
				}
				args := map[string]any{"name": "egress", "availability_zone_id": zoneAZ1, "confirmed": true}
				return r, args, &posts, failPost.Store, func(mode string) { listMode.Store(mode) }
			},
		},
		{
			tool:     "vpc_route_create",
			readTool: "vpc_routes",
			billed:   true,
			setup: func(t *testing.T) (*Registry, map[string]any, *atomic.Int32, func(bool), func(string)) {
				var posts atomic.Int32
				var failPost atomic.Bool
				failPost.Store(true)
				var listMode atomic.Value
				listMode.Store("empty")
				f := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
					switch req.URL.Path {
					case "/v1/vpcs/" + faultVPC:
						fmt.Fprintf(w, `{"id":%q,"projectId":%q}`, faultVPC, raProject)
					case "/v1/vpcs/" + faultVPC + "/routes/static":
						if req.Method == http.MethodPost {
							posts.Add(1)
							if failPost.Load() {
								http.Error(w, `{"message":"upstream timeout"}`, http.StatusGatewayTimeout)
								return true
							}
							fmt.Fprintf(w, `{"id":%q,"done":false}`, receiptOperationID)
							return true
						}
						switch listMode.Load().(string) {
						case "error":
							w.Header().Set("Retry-After", "0")
							http.Error(w, `{"message":"routes unavailable"}`, http.StatusServiceUnavailable)
						case "incomplete":
							io.WriteString(w, `{"routes":[{"subnet":"broken"}]}`)
						default:
							io.WriteString(w, `{"routes":[]}`)
						}
					default:
						http.NotFound(w, req)
					}
					return true
				}}
				r := waitingRegistry(t, f)
				args := map[string]any{"vpc_id": faultVPC, "subnet": "192.0.2.0/24", "next_hop_vip_id": resMine, "confirmed": true}
				return r, args, &posts, failPost.Store, func(mode string) { listMode.Store(mode) }
			},
		},
		{
			tool:     "dns_record_create",
			readTool: "dns_records",
			billed:   false,
			setup: func(t *testing.T) (*Registry, map[string]any, *atomic.Int32, func(bool), func(string)) {
				var posts atomic.Int32
				var failPost atomic.Bool
				failPost.Store(true)
				var listMode atomic.Value
				listMode.Store("empty")
				f := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
					switch req.URL.Path {
					case "/v1/publicZones":
						fmt.Fprintf(w, `{"zones":[{"id":%q,"domain":"east.example.","projectId":%q}]}`, receiptZone, raProject)
					case "/v1/privateZones":
						io.WriteString(w, `{"zones":[]}`)
					case "/v1/publicRecordsSole":
						if req.Method == http.MethodPost {
							posts.Add(1)
							if failPost.Load() {
								http.Error(w, `{"message":"upstream timeout"}`, http.StatusGatewayTimeout)
								return true
							}
							fmt.Fprintf(w, `{"id":%q,"done":false}`, receiptOperationID)
							return true
						}
						switch listMode.Load().(string) {
						case "error":
							w.Header().Set("Retry-After", "0")
							http.Error(w, `{"message":"records unavailable"}`, http.StatusServiceUnavailable)
						case "incomplete":
							io.WriteString(w, `{"records":[{"name":"www","type":"A"}]}`)
						default:
							io.WriteString(w, `{"records":[]}`)
						}
					default:
						http.NotFound(w, req)
					}
					return true
				}}
				r := waitingRegistry(t, f)
				args := map[string]any{"zone_id": receiptZone, "type": "public", "name": "www", "record_type": "A", "value": "192.0.2.1", "confirmed": true}
				return r, args, &posts, failPost.Store, func(mode string) { listMode.Store(mode) }
			},
		},
	}

	for _, sc := range scenarios {
		t.Run(sc.tool, func(t *testing.T) {
			t.Setenv(config.EnvConfigDir, t.TempDir())
			now := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
			restoreNow := clock.Now
			clock.Now = func() time.Time { return now }
			t.Cleanup(func() { clock.Now = restoreNow })
			origLang := i18n.Lang()
			t.Cleanup(func() { i18n.SetLang(origLang) })

			r, args, posts, setFailPost, setListMode := sc.setup(t)
			// 1. Interrupted first create.
			first, text, failed := callNamed(t, r, sc.tool, args)
			if !failed || first["reason"] == nil || posts.Load() != 1 {
				t.Fatalf("first create, posts=%d: %s", posts.Load(), text)
			}
			setFailPost(false)

			// 2. Before visibility window elapses: no retry_confirmation issued, wait_seconds returned, passing a token does nothing.
			now = now.Add(networkVisibilityWindow - 15*time.Second)
			for _, lang := range []string{i18n.EN, i18n.RU} {
				i18n.SetLang(lang)
				attempt := maps.Clone(args)
				attempt["retry_confirmation"] = "arbitrary-token"
				out, text, failed := callNamed(t, r, sc.tool, attempt)
				cut, _ := out["interrupted"].(map[string]any)
				wait, _ := cut["wait_seconds"].(float64)
				if !failed || out["status"] != "confirmation_required" || out["reason"] != "CONFIRMATION_REQUIRED" ||
					cut["read_tool"] != sc.readTool || int(wait) != 15 || stringArg(cut, "retry_confirmation") != "" || posts.Load() != 1 {
					t.Fatalf("lang=%s within window, posts=%d: %s", lang, posts.Load(), text)
				}
				msg := stringArg(out, "message")
				if !strings.Contains(msg, sc.readTool) || (lang == i18n.RU && !strings.Contains(msg, "Окно видимости")) || (lang == i18n.EN && !strings.Contains(msg, "visibility window")) {
					t.Fatalf("lang=%s unexpected message: %s", lang, msg)
				}
			}
			i18n.SetLang(i18n.EN)

			// 3. After visibility window elapses, list failure or incomplete response must NOT prove absence or issue retry_confirmation.
			now = now.Add(15 * time.Second)
			for _, badList := range []string{"error", "incomplete"} {
				setListMode(badList)
				out, text, failed := callNamed(t, r, sc.tool, args)
				cut, _ := out["interrupted"].(map[string]any)
				if !failed || out["status"] != "confirmation_required" || out["reason"] != "CONFIRMATION_REQUIRED" ||
					cut["read_tool"] != sc.readTool || stringArg(cut, "retry_confirmation") != "" || posts.Load() != 1 {
					t.Fatalf("list=%s should not authorize retry, posts=%d: %s", badList, posts.Load(), text)
				}
			}

			// 4. Complete empty list after visibility window issues one-use retry_confirmation + preview.
			setListMode("empty")
			out, text, failed := callNamed(t, r, sc.tool, args)
			cut, _ := out["interrupted"].(map[string]any)
			token := stringArg(cut, "retry_confirmation")
			if !failed || out["status"] != "confirmation_required" || out["reason"] != "CONFIRMATION_REQUIRED" ||
				cut["read_tool"] != sc.readTool || token == "" || posts.Load() != 1 {
				t.Fatalf("expected retry_confirmation after window + complete empty read, posts=%d: %s", posts.Load(), text)
			}
			if out["preview"] == nil && out["will_create"] == nil {
				t.Fatalf("expected preview alongside retry_confirmation: %s", text)
			}
			if key := map[string]string{"dns_records": "zone_id", "vpc_routes": "vpc_id"}[sc.readTool]; key != "" {
				id := stringArg(args, key)
				if id == "" || !strings.Contains(stringArg(out, "message"), sc.readTool+" "+key+"="+id) {
					t.Fatalf("missing parent in follow-up read: %s", text)
				}
			}
			if sc.billed && !strings.Contains(stringArg(out, "message"), "billed") {
				t.Fatalf("expected billing warning for %s: %s", sc.tool, text)
			}

			// 5. If list read fails when the caller submits the valid token, the token must NOT be spent and no POST is sent.
			setListMode("error")
			withToken := maps.Clone(args)
			withToken["retry_confirmation"] = token
			out, text, failed = callNamed(t, r, sc.tool, withToken)
			if !failed || out["status"] != "confirmation_required" || posts.Load() != 1 {
				t.Fatalf("list error with valid token sent or failed wrong, posts=%d: %s", posts.Load(), text)
			}

			// 6. If a newer overlapping interrupted receipt appears before retry, the earlier token is neither accepted nor spent during the new window.
			root, _ := r.stateDir()
			open := intent.Pending(intent.Dir(root))
			if len(open) != 1 {
				t.Fatalf("expected 1 open intent, got %+v", open)
			}
			newer := open[0]
			newer.StartedAt = now
			newerRec, err := intent.Open(intent.Dir(root), newer)
			if err != nil {
				t.Fatal(err)
			}
			setListMode("empty")
			out, text, failed = callNamed(t, r, sc.tool, withToken)
			cut, _ = out["interrupted"].(map[string]any)
			if !failed || out["status"] != "confirmation_required" || cut["wait_seconds"] == nil || stringArg(cut, "retry_confirmation") != "" || posts.Load() != 1 {
				t.Fatalf("newer receipt did not re-open visibility window, posts=%d: %s", posts.Load(), text)
			}
			// Remove the synthetic newer receipt so the original token's binding matches again and verify it was NOT spent!
			if err := os.Remove(filepath.Join(newerRec.Dir, newerRec.ID+".json")); err != nil {
				t.Fatal(err)
			}

			// 7. With complete empty list after window, the unspent token allows exactly ONE new send.
			_, text, failed = callNamed(t, r, sc.tool, withToken)
			if failed || posts.Load() != 2 {
				t.Fatalf("approved retry with unspent token failed, posts=%d: %s", posts.Load(), text)
			}

			// 8. Replaying the same token is rejected (0 extra POSTs).
			_, text, _ = callNamed(t, r, sc.tool, withToken)
			if posts.Load() != 2 {
				t.Fatalf("replayed retry_confirmation caused another POST, posts=%d: %s", posts.Load(), text)
			}
		})
	}
}

func TestNetworkVisibilityWaitZeroStartedAt(t *testing.T) {
	if got := networkVisibilityWaitAt(time.Time{}, clock.Now()); got != 60 {
		t.Fatalf("networkVisibilityWaitAt(time.Time{}, now) = %d, want 60", got)
	}
}

func TestD119_VisibilityWaitFractionalCeiling(t *testing.T) {
	base := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name    string
		elapsed time.Duration
		want    int
	}{
		{"14.5s remaining rounds up to 15", networkVisibilityWindow - 14500*time.Millisecond, 15},
		{"15.0s remaining stays 15", networkVisibilityWindow - 15*time.Second, 15},
		{"0.1s remaining rounds up to 1", networkVisibilityWindow - 100*time.Millisecond, 1},
		{"59.5s remaining rounds up to 60", 500 * time.Millisecond, 60},
		{"exact boundary is 0", networkVisibilityWindow, 0},
		{"negative clock skew returns full window", -5 * time.Second, 60},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := networkVisibilityWaitAt(base, base.Add(tc.elapsed)); got != tc.want {
				t.Fatalf("D119: networkVisibilityWaitAt(elapsed=%v) = %d, want %d", tc.elapsed, got, tc.want)
			}
		})
	}

	// End-to-end fractional boundary (14.5s remaining -> wait_seconds=15) catches floor-rounding mutants.
	t.Setenv(config.EnvConfigDir, t.TempDir())
	now := base
	restoreNow := clock.Now
	clock.Now = func() time.Time { return now }
	t.Cleanup(func() { clock.Now = restoreNow })
	s := gatewayServer(t, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"message":"gateway timeout"}`, http.StatusGatewayTimeout)
	})
	r := gatewayRegistry(t.TempDir(), s.URL)
	args := map[string]any{"name": "egress", "availability_zone_id": zoneAZ1, "confirmed": true}
	if _, text, failed := callNamed(t, r, "snat_create", args); !failed {
		t.Fatalf("D119: expected initial timeout: %s", text)
	}
	now = now.Add(networkVisibilityWindow - 14500*time.Millisecond)
	out, text, failed := callNamed(t, r, "snat_create", args)
	cut, _ := out["interrupted"].(map[string]any)
	wait, _ := cut["wait_seconds"].(float64)
	if !failed || out["status"] != "confirmation_required" || int(wait) != 15 || stringArg(cut, "retry_confirmation") != "" {
		t.Fatalf("D119: remaining=14.5s expected wait_seconds=15 without token, got %s", text)
	}
}

func TestD119_SlowPostAndCrashRequireFullVisibilityWindow(t *testing.T) {
	t.Run("slow_post_504_anchors_at_end", func(t *testing.T) {
		t.Setenv(config.EnvConfigDir, t.TempDir())
		var mu sync.Mutex
		now := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
		restoreNow := clock.Now
		clock.Now = func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		}
		t.Cleanup(func() { clock.Now = restoreNow })
		advance := func(d time.Duration) {
			mu.Lock()
			now = now.Add(d)
			mu.Unlock()
		}

		var posts atomic.Int32
		s := gatewayServer(t, func(w http.ResponseWriter, _ *http.Request) {
			posts.Add(1)
			advance(65 * time.Second)
			http.Error(w, `{"message":"gateway timeout"}`, http.StatusGatewayTimeout)
		})
		r := gatewayRegistry(t.TempDir(), s.URL)
		args := map[string]any{"name": "egress", "availability_zone_id": zoneAZ1, "confirmed": true}
		if _, text, failed := callNamed(t, r, "snat_create", args); !failed || posts.Load() != 1 {
			t.Fatalf("D119: initial slow POST: posts=%d %s", posts.Load(), text)
		}

		// Immediately after the 65s 504: full 60s window must remain, no token!
		out, text, failed := callNamed(t, r, "snat_create", args)
		cut, _ := out["interrupted"].(map[string]any)
		wait, _ := cut["wait_seconds"].(float64)
		if !failed || out["status"] != "confirmation_required" || int(wait) != 60 || stringArg(cut, "retry_confirmation") != "" || posts.Load() != 1 {
			t.Fatalf("D119: immediate retry after 65s 504 must require full 60s window, posts=%d: %s", posts.Load(), text)
		}

		// At 59s after the 504: still 1s remaining, no token.
		advance(59 * time.Second)
		out, text, failed = callNamed(t, r, "snat_create", args)
		cut, _ = out["interrupted"].(map[string]any)
		wait, _ = cut["wait_seconds"].(float64)
		if !failed || int(wait) != 1 || stringArg(cut, "retry_confirmation") != "" || posts.Load() != 1 {
			t.Fatalf("D119: 59s after slow 504 must wait 1s without token, posts=%d: %s", posts.Load(), text)
		}

		// At 60s after the 504: complete empty list now issues token + preview.
		advance(time.Second)
		out, text, failed = callNamed(t, r, "snat_create", args)
		cut, _ = out["interrupted"].(map[string]any)
		if !failed || stringArg(cut, "retry_confirmation") == "" || out["preview"] == nil || posts.Load() != 1 {
			t.Fatalf("D119: 60s after slow 504 expected token+preview, posts=%d: %s", posts.Load(), text)
		}
	})

	t.Run("abnormal_crash_without_end_anchors_at_first_observation", func(t *testing.T) {
		t.Setenv(config.EnvConfigDir, t.TempDir())
		now := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
		restoreNow := clock.Now
		clock.Now = func() time.Time { return now }
		t.Cleanup(func() { clock.Now = restoreNow })

		var posts atomic.Int32
		s := gatewayServer(t, func(w http.ResponseWriter, _ *http.Request) {
			posts.Add(1)
			http.Error(w, `{"message":"unexpected"}`, http.StatusGatewayTimeout)
		})
		root := t.TempDir()
		r := gatewayRegistry(root, s.URL)
		eng, err := r.newEngine(nil)
		if err != nil {
			t.Fatal(err)
		}
		// Simulate a process killed after MarkSent (Ended=false, PID dead/not owner, StartedAt 66s ago).
		if _, err := intent.Open(intent.Dir(root), intent.Intent{
			Tool:           "snat_create",
			Name:           "egress",
			Target:         "availability_zone_id=" + zoneAZ1,
			ProjectID:      dbaasProject,
			Key:            eng.Maker(),
			KeyFingerprint: makerFingerprint(eng),
			PID:            99999999,
			Sent:           true,
			Counts:         true,
			Ended:          false,
			StartedAt:      now,
			SentAt:         now.Add(time.Second),
		}); err != nil {
			t.Fatal(err)
		}

		now = now.Add(66 * time.Second)
		args := map[string]any{"name": "egress", "availability_zone_id": zoneAZ1, "confirmed": true}
		out, text, failed := callNamed(t, r, "snat_create", args)
		cut, _ := out["interrupted"].(map[string]any)
		wait, _ := cut["wait_seconds"].(float64)
		if !failed || int(wait) != 60 || stringArg(cut, "retry_confirmation") != "" || posts.Load() != 0 {
			t.Fatalf("D119: crashed receipt first observation must start full 60s window, posts=%d: %s", posts.Load(), text)
		}

		// Across process restart, ObservedAt is preserved on disk.
		now = now.Add(59 * time.Second)
		r2 := gatewayRegistry(root, s.URL)
		out, text, failed = callNamed(t, r2, "snat_create", args)
		cut, _ = out["interrupted"].(map[string]any)
		wait, _ = cut["wait_seconds"].(float64)
		if !failed || int(wait) != 1 || stringArg(cut, "retry_confirmation") != "" || posts.Load() != 0 {
			t.Fatalf("D119: crashed receipt 59s after observation must wait 1s, posts=%d: %s", posts.Load(), text)
		}

		now = now.Add(time.Second)
		r3 := gatewayRegistry(root, s.URL)
		out, text, failed = callNamed(t, r3, "snat_create", args)
		cut, _ = out["interrupted"].(map[string]any)
		if !failed || stringArg(cut, "retry_confirmation") == "" || out["preview"] == nil || posts.Load() != 0 {
			t.Fatalf("D119: crashed receipt 60s after observation should issue token+preview, posts=%d: %s", posts.Load(), text)
		}
	})
}

func TestD119_EmptyReadStartingBeforeWindowDoesNotAuthorize(t *testing.T) {
	t.Setenv(config.EnvConfigDir, t.TempDir())
	var mu sync.Mutex
	now := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
	restoreNow := clock.Now
	clock.Now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	t.Cleanup(func() { clock.Now = restoreNow })

	var posts atomic.Int32
	var failPost atomic.Bool
	failPost.Store(true)
	var listStage atomic.Value
	listStage.Store("initial")
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/availability-zones", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"items":[{"id":%q,"name":"ru.AZ-1"}],"total":1}`, zoneAZ1)
	})
	mux.HandleFunc("GET /api/v1/nat-gateways", func(w http.ResponseWriter, _ *http.Request) {
		switch listStage.Load().(string) {
		case "crossing":
			// Retry GET started at 59s, crosses boundary and finishes at 61s with stale empty snapshot.
			mu.Lock()
			now = now.Add(2 * time.Second)
			mu.Unlock()
			io.WriteString(w, `{"items":[],"total":0}`)
		case "live":
			// Next read after boundary sees the live SNAT gateway!
			fmt.Fprintf(w, `{"items":[{"id":"00000000-0000-4000-8000-000000000099","name":"egress","nat_type":%q,"availability_zone_id":%q,"status":"CREATED"}],"total":1}`, provision.NATTypePublicSNAT, zoneAZ1)
		default:
			io.WriteString(w, `{"items":[],"total":0}`)
		}
	})
	mux.HandleFunc("POST /api/v1/nat-gateways", func(w http.ResponseWriter, _ *http.Request) {
		n := posts.Add(1)
		if failPost.Load() {
			http.Error(w, `{"message":"gateway timeout"}`, http.StatusGatewayTimeout)
			return
		}
		fmt.Fprintf(w, `{"id":"00000000-0000-4000-8000-%012d","name":"egress","status":"CREATED"}`, n)
	})
	s := httptest.NewServer(mux)
	t.Cleanup(s.Close)

	root := t.TempDir()
	r := gatewayRegistry(root, s.URL)
	args := map[string]any{"name": "egress", "availability_zone_id": zoneAZ1, "confirmed": true}
	if _, text, failed := callNamed(t, r, "snat_create", args); !failed || posts.Load() != 1 {
		t.Fatalf("D119: initial create, posts=%d: %s", posts.Load(), text)
	}

	// Start retry at 59s; GET returns stale empty snapshot at 61s -> MUST NOT issue token!
	mu.Lock()
	now = now.Add(59 * time.Second)
	mu.Unlock()
	listStage.Store("crossing")
	out, text, failed := callWithoutNewApproval(t, r, "snat_create", args)
	cut, _ := out["interrupted"].(map[string]any)
	if !failed || out["status"] != "confirmation_required" || out["reason"] != "CONFIRMATION_REQUIRED" ||
		cut["read_tool"] != "snat_list" || cut["wait_seconds"] != nil || out["preview"] != nil ||
		stringArg(cut, "retry_confirmation") != "" || posts.Load() != 1 {
		t.Fatalf("GET crossing 59->61s must NOT issue retry_confirmation or stale wait_seconds, posts=%d: %s", posts.Load(), text)
	}

	// Subsequent retry started at 61s sees the live SNAT, persists it in observed/, closes intent, and refuses duplicate creation.
	listStage.Store("live")
	out, text, failed = callWithoutNewApproval(t, r, "snat_create", args)
	if !failed || out["existing_id"] != "00000000-0000-4000-8000-000000000099" || posts.Load() != 1 {
		t.Fatalf("D119: post-window read should observe live SNAT, posts=%d: %s", posts.Load(), text)
	}
	if observed, err := os.ReadDir(readyGatewayDir(root)); err != nil || len(observed) != 1 {
		t.Fatalf("D119: observed SNAT must be persisted in observed/ before closing intent: err=%v entries=%v", err, observed)
	}
	if pending := intent.Pending(intent.Dir(root)); len(pending) != 0 {
		t.Fatalf("D119: settled SNAT intent should be closed after persisting observed/: %+v", pending)
	}

	// After restart and a subsequent full empty list (e.g. out-of-band deletion), old confirmed=true MUST NOT send a 2nd POST!
	failPost.Store(false)
	listStage.Store("initial")
	fresh := gatewayRegistry(root, s.URL)
	out, text, _ = callNamed(t, fresh, "snat_create", args)
	if out["status"] != "waiting" || posts.Load() != 1 {
		t.Fatalf("D119: within grace after restart, empty list must keep posts=1 and wait, posts=%d: %s", posts.Load(), text)
	}
	mu.Lock()
	now = now.Add(madeListGrace + time.Minute)
	mu.Unlock()
	freshAfterGrace := gatewayRegistry(root, s.URL)
	out, text, failed = callNamed(t, freshAfterGrace, "snat_create", args)
	cut, _ = out["interrupted"].(map[string]any)
	token := stringArg(cut, "retry_confirmation")
	if !failed || out["status"] != "confirmation_required" || token == "" || (out["preview"] == nil && out["will_create"] == nil) || posts.Load() != 1 {
		t.Fatalf("D119: after grace and restart, old confirmed=true must require new preview+token without POST, posts=%d: %s", posts.Load(), text)
	}
	withToken := maps.Clone(args)
	withToken["retry_confirmation"] = token
	if _, text, failed := callNamed(t, freshAfterGrace, "snat_create", withToken); failed || posts.Load() != 2 {
		t.Fatalf("D119: second POST allowed only with new retry_confirmation, posts=%d: %s", posts.Load(), text)
	}

	// Early read before window (at +10s) that observes an already-created resource settles immediately without waiting.
	failPost.Store(true)
	listStage.Store("initial")
	earlyRoot := t.TempDir()
	rEarly := gatewayRegistry(earlyRoot, s.URL)
	if _, text, failed := callNamed(t, rEarly, "snat_create", args); !failed || posts.Load() != 3 {
		t.Fatalf("D119: third initial create, posts=%d: %s", posts.Load(), text)
	}
	mu.Lock()
	now = now.Add(10 * time.Second)
	mu.Unlock()
	listStage.Store("live")
	out, text, failed = callWithoutNewApproval(t, rEarly, "snat_create", args)
	if !failed || out["existing_id"] != "00000000-0000-4000-8000-000000000099" || posts.Load() != 3 {
		t.Fatalf("D119: early read observing live SNAT must settle immediately, posts=%d: %s", posts.Load(), text)
	}
	if observed, err := os.ReadDir(readyGatewayDir(earlyRoot)); err != nil || len(observed) != 1 {
		t.Fatalf("D119: early observed SNAT must also be persisted in observed/: err=%v entries=%v", err, observed)
	}
}

func TestD119_LegacyAndAcceptedReceiptsRequireCompleteList(t *testing.T) {
	t.Run("legacy_vpc_route_incomplete_list", func(t *testing.T) {
		t.Setenv(config.EnvConfigDir, t.TempDir())
		now := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
		restore := clock.Now
		clock.Now = func() time.Time { return now }
		t.Cleanup(func() { clock.Now = restore })

		api := new(networkOperationAPI)
		api.incompleteList = true
		r := waitingRegistry(t, api)
		r.SetProjectPolicy(projectscope.New([]string{raProject}))
		eng, _ := r.newEngine(nil)
		root, _ := r.stateDir()
		args := map[string]any{"vpc_id": faultVPC, "subnet": "192.0.2.0/24", "next_hop_vip_id": resMine, "confirmed": true}
		old := intent.Intent{
			Tool:           "vpc_route_create",
			Name:           "",
			Target:         "vpc_id=" + strings.ToUpper(faultVPC),
			Key:            eng.Maker(),
			KeyFingerprint: makerFingerprint(eng),
			Sent:           true,
			Ended:          true,
			StartedAt:      now.Add(-time.Hour),
			Canon:          r.canonArgs("vpc_route_create", args),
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
		// First observation records scoped ObservedAt and waits 60s.
		out, text, failed := callNamed(t, r, "vpc_route_create", args)
		cut, _ := out["interrupted"].(map[string]any)
		if !failed || out["status"] != "confirmation_required" || stringArg(cut, "retry_confirmation") != "" || api.posts != 0 {
			t.Fatalf("D119: legacy receipt first observation must not issue token, posts=%d: %s", api.posts, text)
		}
		// After the 60s window elapses, an incomplete list STILL refuses a token and omits wait_seconds.
		now = now.Add(networkVisibilityWindow + time.Second)
		out, text, failed = callNamed(t, r, "vpc_route_create", args)
		cut, _ = out["interrupted"].(map[string]any)
		if !failed || out["status"] != "confirmation_required" || stringArg(cut, "retry_confirmation") != "" || cut["wait_seconds"] != nil || stringArg(cut, "read_tool") != "vpc_routes" || api.posts != 0 {
			t.Fatalf("D119: legacy receipt past window with incomplete list must report only read_tool without token, posts=%d: %s", api.posts, text)
		}
		after, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(before, after) {
			t.Fatalf("D119: legacy receipt file was modified: %v", err)
		}
	})

	for _, evidence := range []string{"operation receipt", "sent intent"} {
		for _, tc := range []struct {
			name     string
			age      time.Duration
			op       map[string]any
			opStatus int
		}{
			{"accepted_404_after_grace_incomplete_list", madeListGrace + 5*time.Minute, nil, http.StatusNotFound},
			{"accepted_past_max_age_incomplete_list", madeMaxAge + time.Hour, map[string]any{"id": receiptOperationID, "done": false}, 0},
			{"accepted_failed_incomplete_list", 0, map[string]any{"id": receiptOperationID, "done": true, "error": map[string]any{"code": 7, "message": "refused"}}, 0},
		} {
			t.Run(evidence+"/"+tc.name, func(t *testing.T) {
				t.Setenv(config.EnvConfigDir, t.TempDir())
				api := new(networkOperationAPI)
				r := waitingRegistry(t, api)
				root, _ := r.stateDir()
				policy := projectscope.New([]string{raProject})
				r.SetProjectPolicy(policy)
				if evidence == "sent intent" {
					api.onPost = func() {
						if err := os.WriteFile(MadeDir(root), []byte("blocked"), 0600); err != nil {
							t.Fatal(err)
						}
					}
				}
				args := map[string]any{"vpc_id": faultVPC, "subnet": "192.0.2.0/24", "next_hop_vip_id": resMine, "confirmed": true}
				if _, text, bad := callNamed(t, r, "vpc_route_create", args); bad || api.posts != 1 {
					t.Fatalf("D119: first create: %s", text)
				}
				if evidence == "sent intent" && tc.name != "accepted_failed_incomplete_list" {
					if err := os.Remove(MadeDir(root)); err != nil {
						t.Fatal(err)
					}
					api.onPost = nil
				}
				api.opStatus, api.operation, api.incompleteList = tc.opStatus, tc.op, true
				now := clock.Now().Add(tc.age)
				restore := clock.Now
				clock.Now = func() time.Time { return now }
				t.Cleanup(func() { clock.Now = restore })

				fresh := waitingRegistry(t, api)
				fresh.SetStateDir(root)
				fresh.SetProjectPolicy(policy)
				out, text, failed := callNamed(t, fresh, "vpc_route_create", args)
				cut, _ := out["interrupted"].(map[string]any)
				if !failed || out["status"] != "confirmation_required" || stringArg(cut, "retry_confirmation") != "" || api.posts != 1 {
					t.Fatalf("D119: %s/%s with incomplete list must not issue token, posts=%d: %s", evidence, tc.name, api.posts, text)
				}
			})
		}
	}
}

func TestD119_UnprovenListShapeRefusesRetryConfirmation(t *testing.T) {
	bare100 := make([]map[string]any, 100)
	for i := range bare100 {
		bare100[i] = map[string]any{
			"id":                   fmt.Sprintf("00000000-0000-4000-8000-%012d", i+1),
			"name":                 fmt.Sprintf("other-gw-%03d", i),
			"nat_type":             provision.NATTypePublicSNAT,
			"availability_zone_id": zoneAZ2,
			"status":               "ACTIVE",
		}
	}
	bare100Body, err := json.Marshal(bare100)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("snat_bare_100_array", func(t *testing.T) {
		t.Setenv(config.EnvConfigDir, t.TempDir())
		now := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
		restore := clock.Now
		clock.Now = func() time.Time { return now }
		t.Cleanup(func() { clock.Now = restore })

		var posts atomic.Int32
		var bare atomic.Bool
		mux := http.NewServeMux()
		mux.HandleFunc("GET /api/v1/availability-zones", func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprintf(w, `{"items":[{"id":%q,"name":"ru.AZ-1"}],"total":1}`, zoneAZ1)
		})
		mux.HandleFunc("GET /api/v1/nat-gateways", func(w http.ResponseWriter, _ *http.Request) {
			if bare.Load() {
				_, _ = w.Write(bare100Body)
				return
			}
			io.WriteString(w, `{"items":[],"total":0}`)
		})
		mux.HandleFunc("POST /api/v1/nat-gateways", func(w http.ResponseWriter, _ *http.Request) {
			posts.Add(1)
			http.Error(w, `{"message":"timeout"}`, http.StatusGatewayTimeout)
		})
		s := httptest.NewServer(mux)
		t.Cleanup(s.Close)

		r := gatewayRegistry(t.TempDir(), s.URL)
		args := map[string]any{"name": "egress", "availability_zone_id": zoneAZ1, "confirmed": true}
		if _, text, failed := callNamed(t, r, "snat_create", args); !failed || posts.Load() != 1 {
			t.Fatalf("D119: initial snat_create: %s", text)
		}
		now = now.Add(networkVisibilityWindow + time.Second)
		bare.Store(true)
		out, text, failed := callNamed(t, r, "snat_create", args)
		cut, _ := out["interrupted"].(map[string]any)
		if !failed || out["status"] != "confirmation_required" || stringArg(cut, "retry_confirmation") != "" || posts.Load() != 1 {
			t.Fatalf("D119: bare 100-item SNAT array must not authorize retry, posts=%d: %s", posts.Load(), text)
		}
	})

	t.Run("vpc_route_http_200_error_message", func(t *testing.T) {
		t.Setenv(config.EnvConfigDir, t.TempDir())
		now := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
		restore := clock.Now
		clock.Now = func() time.Time { return now }
		t.Cleanup(func() { clock.Now = restore })

		var posts atomic.Int32
		var unknownPayload atomic.Bool
		f := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
			switch req.URL.Path {
			case "/v1/vpcs/" + faultVPC:
				fmt.Fprintf(w, `{"id":%q,"projectId":%q}`, faultVPC, raProject)
			case "/v1/vpcs/" + faultVPC + "/routes/static":
				if req.Method == http.MethodPost {
					posts.Add(1)
					http.Error(w, `{"message":"timeout"}`, http.StatusGatewayTimeout)
					return true
				}
				if unknownPayload.Load() {
					io.WriteString(w, `{"message":"catalog temporarily unavailable"}`)
				} else {
					io.WriteString(w, `{"routes":[]}`)
				}
			default:
				http.NotFound(w, req)
			}
			return true
		}}
		r := waitingRegistry(t, f)
		args := map[string]any{"vpc_id": faultVPC, "subnet": "192.0.2.0/24", "next_hop_vip_id": resMine, "confirmed": true}
		if _, text, failed := callNamed(t, r, "vpc_route_create", args); !failed || posts.Load() != 1 {
			t.Fatalf("D119: initial vpc_route_create: %s", text)
		}
		now = now.Add(networkVisibilityWindow + time.Second)
		unknownPayload.Store(true)
		out, text, failed := callNamed(t, r, "vpc_route_create", args)
		cut, _ := out["interrupted"].(map[string]any)
		if !failed || out["status"] != "confirmation_required" || stringArg(cut, "retry_confirmation") != "" || posts.Load() != 1 {
			t.Fatalf("D119: HTTP 200 error payload for VPC routes must not authorize retry, posts=%d: %s", posts.Load(), text)
		}
	})

	t.Run("dns_record_http_200_error_message", func(t *testing.T) {
		t.Setenv(config.EnvConfigDir, t.TempDir())
		now := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
		restore := clock.Now
		clock.Now = func() time.Time { return now }
		t.Cleanup(func() { clock.Now = restore })

		var posts atomic.Int32
		var unknownPayload atomic.Bool
		f := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
			switch req.URL.Path {
			case "/v1/publicZones":
				fmt.Fprintf(w, `{"zones":[{"id":%q,"domain":"east.example.","projectId":%q}]}`, receiptZone, raProject)
			case "/v1/privateZones":
				io.WriteString(w, `{"zones":[]}`)
			case "/v1/publicRecordsSole":
				if req.Method == http.MethodPost {
					posts.Add(1)
					http.Error(w, `{"message":"timeout"}`, http.StatusGatewayTimeout)
					return true
				}
				if unknownPayload.Load() {
					io.WriteString(w, `{"message":"catalog temporarily unavailable"}`)
				} else {
					io.WriteString(w, `{"records":[]}`)
				}
			default:
				http.NotFound(w, req)
			}
			return true
		}}
		r := waitingRegistry(t, f)
		args := map[string]any{"zone_id": receiptZone, "type": "public", "name": "www", "record_type": "A", "value": "192.0.2.1", "confirmed": true}
		if _, text, failed := callNamed(t, r, "dns_record_create", args); !failed || posts.Load() != 1 {
			t.Fatalf("D119: initial dns_record_create: %s", text)
		}
		now = now.Add(networkVisibilityWindow + time.Second)
		unknownPayload.Store(true)
		out, text, failed := callNamed(t, r, "dns_record_create", args)
		cut, _ := out["interrupted"].(map[string]any)
		if !failed || out["status"] != "confirmation_required" || stringArg(cut, "retry_confirmation") != "" || posts.Load() != 1 {
			t.Fatalf("D119: HTTP 200 error payload for DNS records must not authorize retry, posts=%d: %s", posts.Load(), text)
		}
	})
}

func TestD119_PreviewFailureNoTokenAndPreservesValidToken(t *testing.T) {
	t.Run("preview_503_returns_api_error_without_token", func(t *testing.T) {
		t.Setenv(config.EnvConfigDir, t.TempDir())
		now := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
		restore := clock.Now
		clock.Now = func() time.Time { return now }
		t.Cleanup(func() { clock.Now = restore })

		var posts atomic.Int32
		var failSecondList atomic.Bool
		var listSeq atomic.Int32
		mux := http.NewServeMux()
		mux.HandleFunc("GET /api/v1/availability-zones", func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprintf(w, `{"items":[{"id":%q,"name":"ru.AZ-1"}],"total":1}`, zoneAZ1)
		})
		mux.HandleFunc("GET /api/v1/nat-gateways", func(w http.ResponseWriter, _ *http.Request) {
			n := listSeq.Add(1)
			if failSecondList.Load() && n >= 2 {
				w.Header().Set("Retry-After", "0")
				http.Error(w, `{"message":"preview list unavailable"}`, http.StatusServiceUnavailable)
				return
			}
			io.WriteString(w, `{"items":[],"total":0}`)
		})
		mux.HandleFunc("POST /api/v1/nat-gateways", func(w http.ResponseWriter, _ *http.Request) {
			posts.Add(1)
			http.Error(w, `{"message":"timeout"}`, http.StatusGatewayTimeout)
		})
		s := httptest.NewServer(mux)
		t.Cleanup(s.Close)

		r := gatewayRegistry(t.TempDir(), s.URL)
		base := r.newEngine
		r.newEngine = func(over map[string]any) (*engine.Engine, error) {
			eng, err := base(over)
			if eng != nil {
				cloud := provision.NewCloudRuAdapter(nil, s.URL)
				cloud.Backoff = time.Millisecond
				eng.Cloud = cloud
			}
			return eng, err
		}
		args := map[string]any{"name": "egress", "availability_zone_id": zoneAZ1, "confirmed": true}
		if _, text, failed := callNamed(t, r, "snat_create", args); !failed || posts.Load() != 1 {
			t.Fatalf("D119: initial create: %s", text)
		}
		now = now.Add(networkVisibilityWindow + time.Second)
		listSeq.Store(0)
		failSecondList.Store(true)
		out, text, failed := callNamed(t, r, "snat_create", args)
		if !failed || out["status"] != "error" || out["reason"] != "API_ERROR" || out["interrupted"] != nil || posts.Load() != 1 {
			t.Fatalf("D119: preview 503 must return API_ERROR without token, posts=%d: %s", posts.Load(), text)
		}
	})

	t.Run("preview_occupied_target_returns_usage_without_token", func(t *testing.T) {
		t.Setenv(config.EnvConfigDir, t.TempDir())
		now := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
		restore := clock.Now
		clock.Now = func() time.Time { return now }
		t.Cleanup(func() { clock.Now = restore })

		var posts atomic.Int32
		var occupySecondList atomic.Bool
		var listSeq atomic.Int32
		mux := http.NewServeMux()
		mux.HandleFunc("GET /api/v1/availability-zones", func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprintf(w, `{"items":[{"id":%q,"name":"ru.AZ-1"}],"total":1}`, zoneAZ1)
		})
		mux.HandleFunc("GET /api/v1/nat-gateways", func(w http.ResponseWriter, _ *http.Request) {
			n := listSeq.Add(1)
			if occupySecondList.Load() && n >= 2 {
				fmt.Fprintf(w, `{"items":[{"id":"00000000-0000-4000-8000-000000000077","name":"egress","nat_type":%q,"availability_zone_id":%q,"status":"ACTIVE"}],"total":1}`, provision.NATTypePublicSNAT, zoneAZ1)
				return
			}
			io.WriteString(w, `{"items":[],"total":0}`)
		})
		mux.HandleFunc("POST /api/v1/nat-gateways", func(w http.ResponseWriter, _ *http.Request) {
			posts.Add(1)
			http.Error(w, `{"message":"timeout"}`, http.StatusGatewayTimeout)
		})
		s := httptest.NewServer(mux)
		t.Cleanup(s.Close)

		r := gatewayRegistry(t.TempDir(), s.URL)
		args := map[string]any{"name": "egress", "availability_zone_id": zoneAZ1, "confirmed": true}
		if _, text, failed := callNamed(t, r, "snat_create", args); !failed || posts.Load() != 1 {
			t.Fatalf("D119: initial create: %s", text)
		}
		now = now.Add(networkVisibilityWindow + time.Second)
		listSeq.Store(0)
		occupySecondList.Store(true)
		out, text, failed := callNamed(t, r, "snat_create", args)
		if !failed || out["status"] != "error" || out["reason"] != "USAGE" || out["interrupted"] != nil || posts.Load() != 1 {
			t.Fatalf("D119: preview finding occupied target must return USAGE without token, posts=%d: %s", posts.Load(), text)
		}
	})

	t.Run("valid_token_preserved_when_plan_fails_before_post", func(t *testing.T) {
		t.Setenv(config.EnvConfigDir, t.TempDir())
		now := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
		restore := clock.Now
		clock.Now = func() time.Time { return now }
		t.Cleanup(func() { clock.Now = restore })

		var posts atomic.Int32
		var failPost atomic.Bool
		failPost.Store(true)
		var failPlanList atomic.Bool
		var listSeq atomic.Int32
		mux := http.NewServeMux()
		mux.HandleFunc("GET /api/v1/availability-zones", func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprintf(w, `{"items":[{"id":%q,"name":"ru.AZ-1"}],"total":1}`, zoneAZ1)
		})
		mux.HandleFunc("GET /api/v1/nat-gateways", func(w http.ResponseWriter, _ *http.Request) {
			n := listSeq.Add(1)
			if failPlanList.Load() && n >= 2 {
				w.Header().Set("Retry-After", "0")
				http.Error(w, `{"message":"plan list unavailable"}`, http.StatusServiceUnavailable)
				return
			}
			io.WriteString(w, `{"items":[],"total":0}`)
		})
		mux.HandleFunc("POST /api/v1/nat-gateways", func(w http.ResponseWriter, _ *http.Request) {
			n := posts.Add(1)
			if failPost.Load() {
				http.Error(w, `{"message":"timeout"}`, http.StatusGatewayTimeout)
				return
			}
			fmt.Fprintf(w, `{"id":"00000000-0000-4000-8000-%012d","status":"CREATED"}`, n)
		})
		s := httptest.NewServer(mux)
		t.Cleanup(s.Close)

		r := gatewayRegistry(t.TempDir(), s.URL)
		base := r.newEngine
		r.newEngine = func(over map[string]any) (*engine.Engine, error) {
			eng, err := base(over)
			if eng != nil {
				cloud := provision.NewCloudRuAdapter(nil, s.URL)
				cloud.Backoff = time.Millisecond
				eng.Cloud = cloud
			}
			return eng, err
		}
		args := map[string]any{"name": "egress", "availability_zone_id": zoneAZ1, "confirmed": true}
		if _, text, failed := callNamed(t, r, "snat_create", args); !failed || posts.Load() != 1 {
			t.Fatalf("D119: initial create: %s", text)
		}
		failPost.Store(false)
		now = now.Add(networkVisibilityWindow + time.Second)

		// Obtain valid token with preview.
		out, text, failed := callNamed(t, r, "snat_create", args)
		cut, _ := out["interrupted"].(map[string]any)
		token := stringArg(cut, "retry_confirmation")
		if !failed || token == "" || out["preview"] == nil {
			t.Fatalf("D119: expected token+preview: %s", text)
		}

		// Present valid token while plan list returns 503 before POST -> API_ERROR, 0 new POSTs, token PRESERVED!
		listSeq.Store(0)
		failPlanList.Store(true)
		withToken := maps.Clone(args)
		withToken["retry_confirmation"] = token
		out, text, failed = callNamed(t, r, "snat_create", withToken)
		if !failed || out["reason"] != "API_ERROR" || posts.Load() != 1 {
			t.Fatalf("D119: pre-send plan failure expected API_ERROR and 0 new POSTs, posts=%d: %s", posts.Load(), text)
		}

		// API recovers -> the SAME original token must still be valid and authorize exactly 1 new POST!
		failPlanList.Store(false)
		out, text, failed = callNamed(t, r, "snat_create", withToken)
		if failed || out["status"] != "created" || posts.Load() != 2 {
			t.Fatalf("D119: preserved token should authorize retry after plan error, posts=%d: %s", posts.Load(), text)
		}

		// Replaying the now-spent token must not send another POST.
		_, text, _ = callNamed(t, r, "snat_create", withToken)
		if posts.Load() != 2 {
			t.Fatalf("D119: spent token was replayed, posts=%d: %s", posts.Load(), text)
		}
	})
}

func TestD119_ZeroStartedAtObservedOnceAcrossRestarts(t *testing.T) {
	t.Setenv(config.EnvConfigDir, t.TempDir())
	now := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
	restore := clock.Now
	clock.Now = func() time.Time { return now }
	t.Cleanup(func() { clock.Now = restore })

	var posts atomic.Int32
	s := gatewayServer(t, func(w http.ResponseWriter, _ *http.Request) {
		posts.Add(1)
		http.Error(w, `{"message":"unexpected"}`, http.StatusGatewayTimeout)
	})
	root := t.TempDir()
	r1 := gatewayRegistry(root, s.URL)
	eng, err := r1.newEngine(nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := intent.Open(intent.Dir(root), intent.Intent{
		Tool:           "snat_create",
		Name:           "egress",
		Target:         "availability_zone_id=" + zoneAZ1,
		ProjectID:      dbaasProject,
		Key:            eng.Maker(),
		KeyFingerprint: makerFingerprint(eng),
		Sent:           true,
		Ended:          true,
		// StartedAt intentionally zero.
	}); err != nil {
		t.Fatal(err)
	}

	args := map[string]any{"name": "egress", "availability_zone_id": zoneAZ1, "confirmed": true}
	// First observation: conservative 60s wait and persists ObservedAt.
	out, text, failed := callNamed(t, r1, "snat_create", args)
	cut, _ := out["interrupted"].(map[string]any)
	wait, _ := cut["wait_seconds"].(float64)
	if !failed || int(wait) != 60 || stringArg(cut, "retry_confirmation") != "" || posts.Load() != 0 {
		t.Fatalf("D119: zero StartedAt first observation expected wait_seconds=60 without token: %s", text)
	}

	// After restart at +30s: wait drops to 30s (proving persisted ObservedAt, not infinite wait).
	now = now.Add(30 * time.Second)
	r2 := gatewayRegistry(root, s.URL)
	out, text, failed = callNamed(t, r2, "snat_create", args)
	cut, _ = out["interrupted"].(map[string]any)
	wait, _ = cut["wait_seconds"].(float64)
	if !failed || int(wait) != 30 || stringArg(cut, "retry_confirmation") != "" || posts.Load() != 0 {
		t.Fatalf("D119: zero StartedAt after restart at +30s expected wait_seconds=30: %s", text)
	}

	// After restart at +61s: full empty list issues token + preview.
	now = now.Add(31 * time.Second)
	r3 := gatewayRegistry(root, s.URL)
	out, text, failed = callNamed(t, r3, "snat_create", args)
	cut, _ = out["interrupted"].(map[string]any)
	if !failed || stringArg(cut, "retry_confirmation") == "" || out["preview"] == nil || posts.Load() != 0 {
		t.Fatalf("D119: zero StartedAt after restart at +61s expected token+preview: %s", text)
	}
}

func TestD119_SNATLegacyEmptyZonePreflightCatalogue503(t *testing.T) {
	t.Setenv(config.EnvConfigDir, t.TempDir())
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/availability-zones", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "0")
		http.Error(w, `{"message":"zones unavailable"}`, http.StatusServiceUnavailable)
	})
	s := httptest.NewServer(mux)
	t.Cleanup(s.Close)

	makeReg := func(root string) *Registry {
		r := gatewayRegistry(root, s.URL)
		base := r.newEngine
		r.newEngine = func(over map[string]any) (*engine.Engine, error) {
			eng, err := base(over)
			if eng != nil {
				cloud := provision.NewCloudRuAdapter(nil, s.URL)
				cloud.Backoff = time.Millisecond
				eng.Cloud = cloud
			}
			return eng, err
		}
		return r
	}

	// Baseline without receipt: unrelated-gw returns API_ERROR on catalogue 503.
	baselineReg := makeReg(t.TempDir())
	baseOut, baseText, baseFailed := callNamed(t, baselineReg, "snat_create", map[string]any{"name": "unrelated-gw", "zone": "ru.AZ-1", "confirmed": true})
	if !baseFailed || baseOut["reason"] != "API_ERROR" {
		t.Fatalf("D119: baseline expected API_ERROR: %s", baseText)
	}

	// With legacy empty-zone receipt for legacy-gw: unrelated-gw MUST STILL return API_ERROR, not CONFIRMATION_REQUIRED!
	root := t.TempDir()
	r := makeReg(root)
	eng, err := r.newEngine(nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := intent.Open(intent.Dir(root), intent.Intent{
		Tool:           "snat_create",
		Name:           "legacy-gw",
		Target:         "",
		ProjectID:      dbaasProject,
		Key:            eng.Maker(),
		KeyFingerprint: makerFingerprint(eng),
		Sent:           true,
		Ended:          true,
		StartedAt:      clock.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	out, text, failed := callNamed(t, r, "snat_create", map[string]any{"name": "unrelated-gw", "zone": "ru.AZ-1", "confirmed": true})
	if !failed || out["reason"] != "API_ERROR" || out["interrupted"] != nil {
		t.Fatalf("D119: legacy empty-zone receipt changed unrelated-gw 503 reason from API_ERROR: %s", text)
	}

	// Same name (legacy-gw) MUST still return CONFIRMATION_REQUIRED.
	sameOut, sameText, sameFailed := callNamed(t, r, "snat_create", map[string]any{"name": "legacy-gw", "zone": "ru.AZ-1", "confirmed": true})
	if !sameFailed || sameOut["reason"] != "CONFIRMATION_REQUIRED" || sameOut["interrupted"] == nil {
		t.Fatalf("D119: legacy empty-zone receipt must still guard same name on catalogue 503: %s", sameText)
	}
}

func TestD119_LegacyEndedWithoutEndedAtRequiresFullWindowFromObservation(t *testing.T) {
	for _, tc := range []struct {
		name      string
		legacy    bool
		projectID string
	}{
		{"modern_with_ended_at", false, raProject},
		{"legacy_ended_without_ended_at_with_project", true, raProject},
		{"legacy_ended_without_ended_at_projectless", true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(config.EnvConfigDir, t.TempDir())
			start := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
			now := start.Add(65 * time.Second)
			restore := clock.Now
			clock.Now = func() time.Time { return now }
			t.Cleanup(func() { clock.Now = restore })

			api := new(networkOperationAPI)
			policy := projectscope.New([]string{raProject})
			r := waitingRegistry(t, api)
			r.SetProjectPolicy(policy)
			eng, err := r.newEngine(nil)
			if err != nil {
				t.Fatal(err)
			}
			root, _ := r.stateDir()
			args := map[string]any{"vpc_id": faultVPC, "subnet": "192.0.2.0/24", "next_hop_vip_id": resMine, "confirmed": true}
			rec := intent.Intent{
				Tool:           "vpc_route_create",
				Name:           "192.0.2.0/24",
				Target:         "vpc_id=" + faultVPC,
				ProjectID:      tc.projectID,
				Key:            eng.Maker(),
				KeyFingerprint: makerFingerprint(eng),
				Sent:           true,
				Ended:          true,
				StartedAt:      start,
				SentAt:         start.Add(time.Second),
				Canon:          r.canonArgs("vpc_route_create", args),
			}
			if !tc.legacy {
				rec.EndedAt = now
			}
			opened, err := intent.Open(intent.Dir(root), rec)
			if err != nil {
				t.Fatal(err)
			}
			receiptPath := filepath.Join(opened.Dir, opened.ID+".json")
			before, err := os.ReadFile(receiptPath)
			if err != nil {
				t.Fatal(err)
			}

			// At t=0 (65s after StartedAt, 0s after simulated end): full 60s wait, no token, 0 POSTs.
			out, text, failed := callNamed(t, r, "vpc_route_create", args)
			cut, _ := out["interrupted"].(map[string]any)
			wait, _ := cut["wait_seconds"].(float64)
			if !failed || out["status"] != "confirmation_required" || int(wait) != 60 || stringArg(cut, "retry_confirmation") != "" || out["preview"] != nil || api.posts != 0 {
				t.Fatalf("D119 %s at t=0 expected wait_seconds=60 without token/preview, posts=%d: %s", tc.name, api.posts, text)
			}

			// At +59s (across process restart): still 1s remaining, no token, 0 POSTs.
			now = now.Add(59 * time.Second)
			r59 := waitingRegistry(t, api)
			r59.SetStateDir(root)
			r59.SetProjectPolicy(policy)
			out, text, failed = callNamed(t, r59, "vpc_route_create", args)
			cut, _ = out["interrupted"].(map[string]any)
			wait, _ = cut["wait_seconds"].(float64)
			if !failed || out["status"] != "confirmation_required" || int(wait) != 1 || stringArg(cut, "retry_confirmation") != "" || out["preview"] != nil || api.posts != 0 {
				t.Fatalf("D119 %s at +59s expected wait_seconds=1 without token/preview, posts=%d: %s", tc.name, api.posts, text)
			}

			// At +60s (across process restart): full empty list read started at +60s opens preview + token.
			now = now.Add(time.Second)
			r60 := waitingRegistry(t, api)
			r60.SetStateDir(root)
			r60.SetProjectPolicy(policy)
			out, text, failed = callNamed(t, r60, "vpc_route_create", args)
			cut, _ = out["interrupted"].(map[string]any)
			token := stringArg(cut, "retry_confirmation")
			if !failed || out["status"] != "confirmation_required" || token == "" || out["preview"] == nil || api.posts != 0 {
				t.Fatalf("D119 %s at +60s expected preview+token, posts=%d: %s", tc.name, api.posts, text)
			}

			if tc.projectID == "" {
				after, err := os.ReadFile(receiptPath)
				if err != nil || !bytes.Equal(before, after) {
					t.Fatalf("D119 %s modified projectless historical receipt: %v", tc.name, err)
				}
			}
		})
	}
}

func TestD119_MixedEmptyArrayAndErrorPayloadBlocksRetryAndPreservesToken(t *testing.T) {
	snatPage1 := make([]map[string]any, 100)
	for i := range snatPage1 {
		snatPage1[i] = map[string]any{
			"id":                   fmt.Sprintf("00000000-0000-4000-8000-%012d", i+1),
			"name":                 fmt.Sprintf("other-%03d", i),
			"nat_type":             provision.NATTypePublicSNAT,
			"availability_zone_id": zoneAZ2,
			"status":               "CREATED",
		}
	}
	snatPage1Body, err := json.Marshal(map[string]any{"items": snatPage1, "total": 101})
	if err != nil {
		t.Fatal(err)
	}

	for _, tool := range []string{"vpc_route_create", "dns_record_create", "snat_create"} {
		for _, pageMode := range []string{"first_page_error", "last_page_error"} {
			t.Run(tool+"/"+pageMode, func(t *testing.T) {
				t.Setenv(config.EnvConfigDir, t.TempDir())
				now := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
				restore := clock.Now
				clock.Now = func() time.Time { return now }
				t.Cleanup(func() { clock.Now = restore })

				var posts atomic.Int32
				var failPost atomic.Bool
				failPost.Store(true)
				var listMode atomic.Value
				listMode.Store("protobuf_empty")

				f := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
					switch req.URL.Path {
					case "/api/v1/availability-zones":
						fmt.Fprintf(w, `{"items":[{"id":%q,"name":"ru.AZ-1"}],"total":1}`, zoneAZ1)
					case "/api/v1/nat-gateways":
						if req.Method == http.MethodPost {
							posts.Add(1)
							if failPost.Load() {
								http.Error(w, `{"message":"timeout"}`, http.StatusGatewayTimeout)
								return true
							}
							io.WriteString(w, `{"id":"00000000-0000-4000-8000-0000000000aa","name":"egress","status":"CREATED"}`)
							return true
						}
						switch listMode.Load().(string) {
						case "protobuf_empty":
							io.WriteString(w, `{"items":[],"total":0}`)
						case "first_page_error":
							io.WriteString(w, `{"items":[],"total":0,"error":{"code":14,"message":"catalog unavailable"}}`)
						case "last_page_error":
							if req.URL.Query().Get("offset") == "" {
								w.Write(snatPage1Body)
							} else {
								io.WriteString(w, `{"items":[],"total":101,"message":"page 2 unavailable"}`)
							}
						}
					case "/v1/vpcs/" + faultVPC:
						fmt.Fprintf(w, `{"id":%q,"projectId":%q}`, faultVPC, raProject)
					case "/v1/vpcs/" + faultVPC + "/routes/static":
						if req.Method == http.MethodPost {
							posts.Add(1)
							if failPost.Load() {
								http.Error(w, `{"message":"timeout"}`, http.StatusGatewayTimeout)
								return true
							}
							io.WriteString(w, `{"id":"route-created-1","subnet":"192.0.2.0/24"}`)
							return true
						}
						switch listMode.Load().(string) {
						case "protobuf_empty":
							io.WriteString(w, `{}`)
						case "first_page_error":
							io.WriteString(w, `{"routes":[],"error":{"code":14,"message":"catalog unavailable"}}`)
						case "last_page_error":
							if req.URL.Query().Get("pageToken") == "" {
								io.WriteString(w, `{"routes":[{"id":"other-route","subnet":"198.51.100.0/24"}],"nextPageToken":"p2"}`)
							} else {
								io.WriteString(w, `{"routes":[],"error":{"code":14,"message":"page 2 unavailable"}}`)
							}
						}
					case "/v1/publicZones":
						fmt.Fprintf(w, `{"zones":[{"id":%q,"domain":"east.example.","projectId":%q}]}`, receiptZone, raProject)
					case "/v1/privateZones":
						io.WriteString(w, `{"zones":[]}`)
					case "/v1/publicRecordsSole":
						if req.Method == http.MethodPost {
							posts.Add(1)
							if failPost.Load() {
								http.Error(w, `{"message":"timeout"}`, http.StatusGatewayTimeout)
								return true
							}
							io.WriteString(w, `{"id":"record-created-1"}`)
							return true
						}
						switch listMode.Load().(string) {
						case "protobuf_empty":
							io.WriteString(w, `{}`)
						case "first_page_error":
							io.WriteString(w, `{"records":[],"error":{"code":14,"message":"catalog unavailable"}}`)
						case "last_page_error":
							if req.URL.Query().Get("pageToken") == "" {
								io.WriteString(w, `{"records":[{"id":"other-rec","name":"other.east.example.","type":"A"}],"nextPageToken":"p2"}`)
							} else {
								io.WriteString(w, `{"records":[],"error":{"code":14,"message":"page 2 unavailable"}}`)
							}
						}
					default:
						http.NotFound(w, req)
					}
					return true
				}}

				r := waitingRegistry(t, f)
				args := map[string]any{"vpc_id": faultVPC, "subnet": "192.0.2.0/24", "next_hop_vip_id": resMine, "confirmed": true}
				switch tool {
				case "dns_record_create":
					args = map[string]any{"zone_id": receiptZone, "type": "public", "name": "www", "record_type": "A", "value": "192.0.2.1", "confirmed": true}
				case "snat_create":
					args = map[string]any{"name": "egress", "availability_zone_id": zoneAZ1, "confirmed": true}
				}
				if _, text, failed := callNamed(t, r, tool, args); !failed || posts.Load() != 1 {
					t.Fatalf("D119 initial %s: posts=%d %s", tool, posts.Load(), text)
				}
				now = now.Add(networkVisibilityWindow + time.Second)

				// Mixed empty-array + non-zero error must be treated as incomplete: no token, no preview, no wait_seconds, 0 extra POSTs.
				listMode.Store(pageMode)
				out, text, failed := callNamed(t, r, tool, args)
				cut, _ := out["interrupted"].(map[string]any)
				if !failed || out["status"] != "confirmation_required" || stringArg(cut, "retry_confirmation") != "" || cut["wait_seconds"] != nil || out["preview"] != nil || posts.Load() != 1 {
					t.Fatalf("D119 %s/%s must refuse retry on empty array + error, posts=%d: %s", tool, pageMode, posts.Load(), text)
				}

				// Valid empty protobuf page {} still works and issues preview + token.
				listMode.Store("protobuf_empty")
				out, text, failed = callNamed(t, r, tool, args)
				cut, _ = out["interrupted"].(map[string]any)
				token := stringArg(cut, "retry_confirmation")
				if !failed || out["status"] != "confirmation_required" || token == "" || (out["preview"] == nil && out["will_create"] == nil) || posts.Load() != 1 {
					t.Fatalf("D119 %s valid empty protobuf {} should issue token+preview, posts=%d: %s", tool, posts.Load(), text)
				}

				// Presenting the valid token while the list returns empty array + error must NOT burn the token or POST.
				failPost.Store(false)
				listMode.Store(pageMode)
				withToken := maps.Clone(args)
				withToken["retry_confirmation"] = token
				out, text, failed = callNamed(t, r, tool, withToken)
				cut, _ = out["interrupted"].(map[string]any)
				if !failed || out["status"] != "confirmation_required" || stringArg(cut, "retry_confirmation") != "" || posts.Load() != 1 {
					t.Fatalf("D119 %s/%s with valid token must block without POST, posts=%d: %s", tool, pageMode, posts.Load(), text)
				}

				// Once the list recovers to {}, the SAME preserved token authorizes exactly 1 new POST.
				listMode.Store("protobuf_empty")
				_, text, failed = callNamed(t, r, tool, withToken)
				if failed || posts.Load() != 2 {
					t.Fatalf("D119 %s/%s preserved token should authorize retry after list recovers, posts=%d: %s", tool, pageMode, posts.Load(), text)
				}
			})
		}
	}
}

func TestD119_ProjectlessHistoricalReceiptsProgressAcrossRestarts(t *testing.T) {
	for _, tc := range []struct {
		name      string
		ended     bool
		startedAt time.Duration
	}{
		{"ended_zero_timestamps", true, 0},
		{"crashed_old_started_at", false, -time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(config.EnvConfigDir, t.TempDir())
			now := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
			restore := clock.Now
			clock.Now = func() time.Time { return now }
			t.Cleanup(func() { clock.Now = restore })

			api := new(networkOperationAPI)
			policy := projectscope.New([]string{raProject})
			r1 := waitingRegistry(t, api)
			r1.SetProjectPolicy(policy)
			eng, err := r1.newEngine(nil)
			if err != nil {
				t.Fatal(err)
			}
			root, _ := r1.stateDir()
			args := map[string]any{"vpc_id": faultVPC, "subnet": "192.0.2.0/24", "next_hop_vip_id": resMine, "confirmed": true}
			old := intent.Intent{
				Tool:           "vpc_route_create",
				Name:           "",
				Target:         "vpc_id=" + strings.ToUpper(faultVPC),
				Key:            eng.Maker(),
				KeyFingerprint: makerFingerprint(eng),
				PID:            99999999,
				Sent:           true,
				Ended:          tc.ended,
				Surface:        "historical-private-surface",
				Canon:          r1.canonArgs("vpc_route_create", args),
			}
			if tc.startedAt != 0 {
				old.StartedAt = now.Add(tc.startedAt)
			}
			opened, err := intent.Open(intent.Dir(root), old)
			if err != nil {
				t.Fatal(err)
			}
			receiptPath := filepath.Join(opened.Dir, opened.ID+".json")
			before, err := os.ReadFile(receiptPath)
			if err != nil {
				t.Fatal(err)
			}

			// t=0: 60s wait, no token, 0 POSTs.
			out, text, failed := callNamed(t, r1, "vpc_route_create", args)
			cut, _ := out["interrupted"].(map[string]any)
			wait, _ := cut["wait_seconds"].(float64)
			if !failed || out["status"] != "confirmation_required" || int(wait) != 60 || stringArg(cut, "retry_confirmation") != "" || api.posts != 0 {
				t.Fatalf("D119 %s t=0 expected wait_seconds=60, posts=%d: %s", tc.name, api.posts, text)
			}

			// Restart at +30s: wait drops to 30s.
			now = now.Add(30 * time.Second)
			r2 := waitingRegistry(t, api)
			r2.SetStateDir(root)
			r2.SetProjectPolicy(policy)
			out, text, failed = callNamed(t, r2, "vpc_route_create", args)
			cut, _ = out["interrupted"].(map[string]any)
			wait, _ = cut["wait_seconds"].(float64)
			if !failed || out["status"] != "confirmation_required" || int(wait) != 30 || stringArg(cut, "retry_confirmation") != "" || api.posts != 0 {
				t.Fatalf("D119 %s +30s expected wait_seconds=30, posts=%d: %s", tc.name, api.posts, text)
			}

			// Restart at +61s: full empty list opens preview + token, and consenting executes 1 POST.
			now = now.Add(31 * time.Second)
			r3 := waitingRegistry(t, api)
			r3.SetStateDir(root)
			r3.SetProjectPolicy(policy)
			out, text, failed = callNamed(t, r3, "vpc_route_create", args)
			cut, _ = out["interrupted"].(map[string]any)
			token := stringArg(cut, "retry_confirmation")
			if !failed || out["status"] != "confirmation_required" || token == "" || out["preview"] == nil || api.posts != 0 {
				t.Fatalf("D119 %s +61s expected token+preview, posts=%d: %s", tc.name, api.posts, text)
			}
			withToken := maps.Clone(args)
			withToken["retry_confirmation"] = token
			_, text, failed = callNamed(t, r3, "vpc_route_create", withToken)
			if failed || api.posts != 1 {
				t.Fatalf("D119 %s retry with token expected 1 POST, posts=%d: %s", tc.name, api.posts, text)
			}

			// Original projectless historical receipt file must remain byte-for-byte identical.
			after, err := os.ReadFile(receiptPath)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatalf("D119 %s historical receipt bytes changed: err=%v", tc.name, err)
			}
		})
	}
}

func TestD119_SNATObservedFromListSaveFailureKeepsIntent(t *testing.T) {
	t.Setenv(config.EnvConfigDir, t.TempDir())
	now := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
	restore := clock.Now
	clock.Now = func() time.Time { return now }
	t.Cleanup(func() { clock.Now = restore })

	var posts atomic.Int32
	var listed atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/availability-zones", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"items":[{"id":%q,"name":"ru.AZ-1"}],"total":1}`, zoneAZ1)
	})
	mux.HandleFunc("GET /api/v1/nat-gateways", func(w http.ResponseWriter, _ *http.Request) {
		if listed.Load() {
			fmt.Fprintf(w, `{"items":[{"id":"00000000-0000-4000-8000-000000000088","name":"egress","nat_type":%q,"availability_zone_id":%q,"status":"CREATED"}],"total":1}`, provision.NATTypePublicSNAT, zoneAZ1)
			return
		}
		io.WriteString(w, `{"items":[],"total":0}`)
	})
	mux.HandleFunc("POST /api/v1/nat-gateways", func(w http.ResponseWriter, _ *http.Request) {
		posts.Add(1)
		http.Error(w, `{"message":"gateway timeout"}`, http.StatusGatewayTimeout)
	})
	s := httptest.NewServer(mux)
	t.Cleanup(s.Close)

	root := t.TempDir()
	r := gatewayRegistry(root, s.URL)
	args := map[string]any{"name": "egress", "availability_zone_id": zoneAZ1, "confirmed": true}
	if _, text, failed := callNamed(t, r, "snat_create", args); !failed || posts.Load() != 1 {
		t.Fatalf("D119 initial create: posts=%d %s", posts.Load(), text)
	}
	beforePending := intent.Pending(intent.Dir(root))
	if len(beforePending) != 1 {
		t.Fatalf("D119 expected 1 pending intent, got %+v", beforePending)
	}
	receiptPath := filepath.Join(beforePending[0].Dir, beforePending[0].ID+".json")
	beforeBytes, err := os.ReadFile(receiptPath)
	if err != nil {
		t.Fatal(err)
	}

	// Block observed/ with a regular file so saving the observed gateway fails.
	if err := os.WriteFile(readyGatewayDir(root), []byte("blocked"), 0o600); err != nil {
		t.Fatal(err)
	}
	listed.Store(true)
	out, text, failed := callNamed(t, r, "snat_create", args)
	if !failed || out["existing_id"] != "00000000-0000-4000-8000-000000000088" || posts.Load() != 1 {
		t.Fatalf("D119 observed SNAT with blocked observed/ must return existing_id and 0 extra POSTs: %s", text)
	}
	afterPending := intent.Pending(intent.Dir(root))
	if len(afterPending) != 1 || afterPending[0].ID != beforePending[0].ID {
		t.Fatalf("D119 original intent must remain untouched when observed/ save fails: before=%+v after=%+v", beforePending, afterPending)
	}
	afterBytes, err := os.ReadFile(receiptPath)
	if err != nil || !bytes.Equal(beforeBytes, afterBytes) {
		t.Fatalf("D119 original intent bytes changed when observed/ save failed: err=%v", err)
	}
}

func TestD119_DoctorObservedSNATPreservesPaidRetryProtection(t *testing.T) {
	t.Run("doctor_saves_observed_before_close_and_blocks_old_consent_after_restart", func(t *testing.T) {
		t.Setenv(config.EnvConfigDir, t.TempDir())
		now := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
		restore := clock.Now
		clock.Now = func() time.Time { return now }
		t.Cleanup(func() { clock.Now = restore })

		var posts atomic.Int32
		var listed atomic.Bool
		mux := http.NewServeMux()
		mux.HandleFunc("GET /api/v1/availability-zones", func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprintf(w, `{"items":[{"id":%q,"name":"ru.AZ-1"}],"total":1}`, zoneAZ1)
		})
		mux.HandleFunc("GET /api/v1/nat-gateways", func(w http.ResponseWriter, _ *http.Request) {
			if listed.Load() {
				fmt.Fprintf(w, `{"items":[{"id":"00000000-0000-4000-8000-000000000091","name":"egress","nat_type":%q,"availability_zone_id":%q,"state":"created","status":"RUNNING"}],"total":1}`, provision.NATTypePublicSNAT, zoneAZ1)
				return
			}
			io.WriteString(w, `{"items":[],"total":0}`)
		})
		mux.HandleFunc("POST /api/v1/nat-gateways", func(w http.ResponseWriter, _ *http.Request) {
			posts.Add(1)
			http.Error(w, `{"message":"gateway timeout"}`, http.StatusGatewayTimeout)
		})
		s := httptest.NewServer(mux)
		t.Cleanup(s.Close)

		root := t.TempDir()
		r := gatewayRegistry(root, s.URL)
		args := map[string]any{"name": "egress", "availability_zone_id": zoneAZ1, "confirmed": true}
		if _, text, failed := callNamed(t, r, "snat_create", args); !failed || posts.Load() != 1 {
			t.Fatalf("D119 initial create: posts=%d %s", posts.Load(), text)
		}
		beforePending := intent.Pending(intent.Dir(root))
		if len(beforePending) != 1 || beforePending[0].AcceptedID != "" {
			t.Fatalf("D119 expected 1 pending intent without AcceptedID, got %+v", beforePending)
		}

		// Doctor is the first caller to observe the created gateway.
		listed.Store(true)
		eng, err := r.newEngine(nil)
		if err != nil {
			t.Fatal(err)
		}
		checks, _ := r.doctorRecords(t.Context(), root, eng, eng.Config.ProjectID)
		var pendingCheck *DoctorCheck
		for i := range checks {
			if checks[i].Name == "pending operation" {
				pendingCheck = &checks[i]
				break
			}
		}
		if pendingCheck == nil || pendingCheck.Status != CheckOK {
			t.Fatalf("D119 doctor must settle observed SNAT with CheckOK, got %+v", checks)
		}
		if left := intent.Pending(intent.Dir(root)); len(left) != 0 {
			t.Fatalf("D119 doctor should close intent after saving observed/, got %+v", left)
		}
		obsEntries, err := os.ReadDir(readyGatewayDir(root))
		if err != nil || len(obsEntries) != 1 {
			t.Fatalf("D119 doctor must record gateway in observed/ before Close: err=%v entries=%v", err, obsEntries)
		}

		// Simulate process restart and subsequent empty list (e.g. out-of-band delete).
		// Even after the grace window, the old confirmed=true must NOT send a second POST.
		listed.Store(false)
		now = now.Add(madeListGrace + time.Minute)
		restarted := gatewayRegistry(root, s.URL)
		out, text, failed := callNamed(t, restarted, "snat_create", args)
		if !failed || posts.Load() != 1 || out["status"] != "confirmation_required" {
			t.Fatalf("D119 old consent after doctor + restart + empty list must not send second POST (posts=%d): %s", posts.Load(), text)
		}
	})

	t.Run("doctor_keeps_intent_when_observed_save_fails", func(t *testing.T) {
		t.Setenv(config.EnvConfigDir, t.TempDir())
		now := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
		restore := clock.Now
		clock.Now = func() time.Time { return now }
		t.Cleanup(func() { clock.Now = restore })

		var posts atomic.Int32
		var listed atomic.Bool
		mux := http.NewServeMux()
		mux.HandleFunc("GET /api/v1/availability-zones", func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprintf(w, `{"items":[{"id":%q,"name":"ru.AZ-1"}],"total":1}`, zoneAZ1)
		})
		mux.HandleFunc("GET /api/v1/nat-gateways", func(w http.ResponseWriter, _ *http.Request) {
			if listed.Load() {
				fmt.Fprintf(w, `{"items":[{"id":"00000000-0000-4000-8000-000000000092","name":"egress","nat_type":%q,"availability_zone_id":%q,"state":"created","status":"RUNNING"}],"total":1}`, provision.NATTypePublicSNAT, zoneAZ1)
				return
			}
			io.WriteString(w, `{"items":[],"total":0}`)
		})
		mux.HandleFunc("POST /api/v1/nat-gateways", func(w http.ResponseWriter, _ *http.Request) {
			posts.Add(1)
			http.Error(w, `{"message":"gateway timeout"}`, http.StatusGatewayTimeout)
		})
		s := httptest.NewServer(mux)
		t.Cleanup(s.Close)

		root := t.TempDir()
		r := gatewayRegistry(root, s.URL)
		args := map[string]any{"name": "egress", "availability_zone_id": zoneAZ1, "confirmed": true}
		if _, text, failed := callNamed(t, r, "snat_create", args); !failed || posts.Load() != 1 {
			t.Fatalf("D119 initial create: posts=%d %s", posts.Load(), text)
		}
		beforePending := intent.Pending(intent.Dir(root))
		if len(beforePending) != 1 {
			t.Fatalf("D119 expected 1 pending intent, got %+v", beforePending)
		}
		receiptPath := filepath.Join(beforePending[0].Dir, beforePending[0].ID+".json")
		beforeBytes, err := os.ReadFile(receiptPath)
		if err != nil {
			t.Fatal(err)
		}

		// Block observed/ so saving the observed gateway fails in doctor.
		if err := os.WriteFile(readyGatewayDir(root), []byte("blocked"), 0o600); err != nil {
			t.Fatal(err)
		}
		listed.Store(true)
		eng, err := r.newEngine(nil)
		if err != nil {
			t.Fatal(err)
		}
		checks, _ := r.doctorRecords(t.Context(), root, eng, eng.Config.ProjectID)
		var pendingCheck *DoctorCheck
		for i := range checks {
			if checks[i].Name == "pending operation" {
				pendingCheck = &checks[i]
				break
			}
		}
		if pendingCheck == nil || pendingCheck.Status != CheckWarn {
			t.Fatalf("D119 doctor must report CheckWarn when observed/ save fails, got %+v", checks)
		}
		afterPending := intent.Pending(intent.Dir(root))
		if len(afterPending) != 1 || afterPending[0].ID != beforePending[0].ID {
			t.Fatalf("D119 doctor must keep original intent untouched when observed/ save fails: before=%+v after=%+v", beforePending, afterPending)
		}
		afterBytes, err := os.ReadFile(receiptPath)
		if err != nil || !bytes.Equal(beforeBytes, afterBytes) {
			t.Fatalf("D119 original intent bytes changed in doctor on observed/ failure: err=%v", err)
		}
	})

	t.Run("doctor_reports_warn_and_keeps_intent_when_close_fails", func(t *testing.T) {
		t.Setenv(config.EnvConfigDir, t.TempDir())
		now := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
		restore := clock.Now
		clock.Now = func() time.Time { return now }
		t.Cleanup(func() { clock.Now = restore })

		var posts atomic.Int32
		var listed atomic.Bool
		mux := http.NewServeMux()
		mux.HandleFunc("GET /api/v1/availability-zones", func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprintf(w, `{"items":[{"id":%q,"name":"ru.AZ-1"}],"total":1}`, zoneAZ1)
		})
		mux.HandleFunc("GET /api/v1/nat-gateways", func(w http.ResponseWriter, _ *http.Request) {
			if listed.Load() {
				fmt.Fprintf(w, `{"items":[{"id":"00000000-0000-4000-8000-000000000093","name":"egress","nat_type":%q,"availability_zone_id":%q,"state":"created","status":"RUNNING"}],"total":1}`, provision.NATTypePublicSNAT, zoneAZ1)
				return
			}
			io.WriteString(w, `{"items":[],"total":0}`)
		})
		mux.HandleFunc("POST /api/v1/nat-gateways", func(w http.ResponseWriter, _ *http.Request) {
			posts.Add(1)
			http.Error(w, `{"message":"gateway timeout"}`, http.StatusGatewayTimeout)
		})
		s := httptest.NewServer(mux)
		t.Cleanup(s.Close)

		root := t.TempDir()
		r := gatewayRegistry(root, s.URL)
		args := map[string]any{"name": "egress", "availability_zone_id": zoneAZ1, "confirmed": true}
		if _, text, failed := callNamed(t, r, "snat_create", args); !failed || posts.Load() != 1 {
			t.Fatalf("D119 initial create: posts=%d %s", posts.Load(), text)
		}
		beforePending := intent.Pending(intent.Dir(root))
		if len(beforePending) != 1 {
			t.Fatalf("D119 expected 1 pending intent, got %+v", beforePending)
		}
		receiptPath := filepath.Join(beforePending[0].Dir, beforePending[0].ID+".json")
		beforeBytes, err := os.ReadFile(receiptPath)
		if err != nil {
			t.Fatal(err)
		}

		// Plant a directory at <id>.meta.lock so intent.Close fails with a storage error.
		metaLockDir := filepath.Join(beforePending[0].Dir, beforePending[0].ID+".meta.lock")
		if err := os.Mkdir(metaLockDir, 0o700); err != nil {
			t.Fatal(err)
		}
		listed.Store(true)
		eng, err := r.newEngine(nil)
		if err != nil {
			t.Fatal(err)
		}
		checks, _ := r.doctorRecords(t.Context(), root, eng, eng.Config.ProjectID)
		var pendingCheck *DoctorCheck
		for i := range checks {
			if checks[i].Name == "pending operation" {
				pendingCheck = &checks[i]
				break
			}
		}
		if pendingCheck == nil || pendingCheck.Status != CheckWarn {
			t.Fatalf("D119 doctor must report CheckWarn when Close fails, got %+v", checks)
		}
		afterPending := intent.Pending(intent.Dir(root))
		if len(afterPending) != 1 || afterPending[0].ID != beforePending[0].ID {
			t.Fatalf("D119 doctor must keep original intent when Close fails: before=%+v after=%+v", beforePending, afterPending)
		}
		afterBytes, err := os.ReadFile(receiptPath)
		if err != nil || !bytes.Equal(beforeBytes, afterBytes) {
			t.Fatalf("D119 original intent bytes changed when Close failed: err=%v", err)
		}
	})
}

func TestD119_SNATReadyStateAndStatusForms(t *testing.T) {
	for _, tc := range []struct {
		name        string
		fields      string
		expectReady bool
	}{
		{"state_created_only", `"state":"created"`, true},
		{"state_updating_only", `"state":"updating"`, true},
		{"status_running_only", `"status":"RUNNING"`, true},
		{"state_created_and_status_running", `"state":"created","status":"RUNNING"`, true},
		{"state_updating_and_status_running", `"state":"updating","status":"RUNNING"`, true},
		{"state_creating_and_status_running_not_ready", `"state":"creating","status":"RUNNING"`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(config.EnvConfigDir, t.TempDir())
			now := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
			restore := clock.Now
			clock.Now = func() time.Time { return now }
			t.Cleanup(func() { clock.Now = restore })

			var posts atomic.Int32
			var listed atomic.Bool
			const gwID = "00000000-0000-4000-8000-000000000095"
			mux := http.NewServeMux()
			mux.HandleFunc("GET /api/v1/availability-zones", func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprintf(w, `{"items":[{"id":%q,"name":"ru.AZ-1"}],"total":1}`, zoneAZ1)
			})
			mux.HandleFunc("GET /api/v1/nat-gateways", func(w http.ResponseWriter, _ *http.Request) {
				if listed.Load() {
					fmt.Fprintf(w, `{"items":[{"id":%q,"name":"egress","nat_type":%q,"availability_zone_id":%q,%s}],"total":1}`, gwID, provision.NATTypePublicSNAT, zoneAZ1, tc.fields)
					return
				}
				io.WriteString(w, `{"items":[],"total":0}`)
			})
			mux.HandleFunc("POST /api/v1/nat-gateways", func(w http.ResponseWriter, _ *http.Request) {
				posts.Add(1)
				http.Error(w, `{"message":"gateway timeout"}`, http.StatusGatewayTimeout)
			})
			s := httptest.NewServer(mux)
			t.Cleanup(s.Close)

			root := t.TempDir()
			r := gatewayRegistry(root, s.URL)
			args := map[string]any{"name": "egress", "availability_zone_id": zoneAZ1, "confirmed": true}
			if _, text, failed := callNamed(t, r, "snat_create", args); !failed || posts.Load() != 1 {
				t.Fatalf("D119 initial create: posts=%d %s", posts.Load(), text)
			}

			listed.Store(true)
			out, text, failed := callWithoutNewApproval(t, r, "snat_create", args)
			if !failed || out["existing_id"] != gwID || posts.Load() != 1 {
				t.Fatalf("D119 repeat with %s: posts=%d %s", tc.name, posts.Load(), text)
			}
			left := intent.Pending(intent.Dir(root))
			obsEntries, obsErr := os.ReadDir(readyGatewayDir(root))
			if tc.expectReady {
				if len(left) != 0 {
					t.Fatalf("D119 ready SNAT (%s) must close pending intent, left=%+v", tc.name, left)
				}
				if obsErr != nil || len(obsEntries) != 1 {
					t.Fatalf("D119 ready SNAT (%s) must record gateway in observed/: err=%v entries=%v", tc.name, obsErr, obsEntries)
				}
			} else {
				if len(left) != 1 {
					t.Fatalf("D119 non-ready SNAT (%s) must keep pending intent open, left=%+v", tc.name, left)
				}
				if obsErr == nil && len(obsEntries) != 0 {
					t.Fatalf("D119 non-ready SNAT (%s) must not write observed/: entries=%v", tc.name, obsEntries)
				}
			}
		})
	}
}

func TestD119_VisibilityStorageErrorAndRecovery(t *testing.T) {
	t.Run("legacy_visibility_unwritable", func(t *testing.T) {
		t.Setenv(config.EnvConfigDir, t.TempDir())
		now := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
		restore := clock.Now
		clock.Now = func() time.Time { return now }
		t.Cleanup(func() { clock.Now = restore })

		api := new(networkOperationAPI)
		policy := projectscope.New([]string{raProject})
		r := waitingRegistry(t, api)
		r.SetProjectPolicy(policy)
		eng, err := r.newEngine(nil)
		if err != nil {
			t.Fatal(err)
		}
		root, _ := r.stateDir()
		args := map[string]any{"vpc_id": faultVPC, "subnet": "192.0.2.0/24", "next_hop_vip_id": resMine, "confirmed": true}
		_, err = intent.Open(intent.Dir(root), intent.Intent{
			Tool:           "vpc_route_create",
			Target:         "vpc_id=" + strings.ToUpper(faultVPC),
			Key:            eng.Maker(),
			KeyFingerprint: makerFingerprint(eng),
			PID:            99999999,
			Sent:           true,
			Ended:          true,
			Surface:        "cli",
			Canon:          r.canonArgs("vpc_route_create", args),
		})
		if err != nil {
			t.Fatal(err)
		}

		// Block intents/visibility so the observation marker cannot be created/written.
		visPath := filepath.Join(intent.Dir(root), "visibility")
		if err := os.WriteFile(visPath, []byte("not-a-dir"), 0o600); err != nil {
			t.Fatal(err)
		}
		beforeIntentsInv := snapshotDirInventory(t, intent.Dir(root))

		// Two consecutive calls must report a diagnosable local state error (0 POSTs, 0 tokens, no wait_seconds, no create-*.lock).
		for i := range 2 {
			out, text, failed := callNamed(t, r, "vpc_route_create", args)
			if !failed || out["status"] != "error" || out["reason"] != clierrors.CodeConfigInvalid || out["interrupted"] != nil || api.posts != 0 {
				t.Fatalf("D119 call %d with unwritable visibility must return CONFIG_INVALID local error, posts=%d: %s", i+1, api.posts, text)
			}
			assertDirInventoryEqual(t, "D119 intents before create lock", beforeIntentsInv, snapshotDirInventory(t, intent.Dir(root)))
			now = now.Add(10 * time.Second)
		}

		// Restore write access: first successful call starts the full 60s window from now.
		if err := os.Remove(visPath); err != nil {
			t.Fatal(err)
		}
		out, text, failed := callNamed(t, r, "vpc_route_create", args)
		cut, _ := out["interrupted"].(map[string]any)
		wait, _ := cut["wait_seconds"].(float64)
		if !failed || out["status"] != "confirmation_required" || int(wait) != 60 || stringArg(cut, "retry_confirmation") != "" || api.posts != 0 {
			t.Fatalf("D119 first call after recovery must start full 60s window, posts=%d: %s", api.posts, text)
		}
		now = now.Add(30 * time.Second)
		out, text, failed = callNamed(t, r, "vpc_route_create", args)
		cut, _ = out["interrupted"].(map[string]any)
		wait, _ = cut["wait_seconds"].(float64)
		if !failed || out["status"] != "confirmation_required" || int(wait) != 30 || stringArg(cut, "retry_confirmation") != "" || api.posts != 0 {
			t.Fatalf("D119 +30s after recovery should drop to wait_seconds=30, posts=%d: %s", api.posts, text)
		}
		now = now.Add(31 * time.Second)
		out, text, failed = callNamed(t, r, "vpc_route_create", args)
		cut, _ = out["interrupted"].(map[string]any)
		if !failed || out["status"] != "confirmation_required" || stringArg(cut, "retry_confirmation") == "" || api.posts != 0 {
			t.Fatalf("D119 +61s after recovery should issue retry_confirmation, posts=%d: %s", api.posts, text)
		}
	})

	t.Run("mark_observed_storage_error", func(t *testing.T) {
		t.Setenv(config.EnvConfigDir, t.TempDir())
		now := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
		restore := clock.Now
		clock.Now = func() time.Time { return now }
		t.Cleanup(func() { clock.Now = restore })

		api := new(networkOperationAPI)
		r := waitingRegistry(t, api)
		eng, err := r.newEngine(nil)
		if err != nil {
			t.Fatal(err)
		}
		root, _ := r.stateDir()
		args := map[string]any{"vpc_id": faultVPC, "subnet": "192.0.2.0/24", "next_hop_vip_id": resMine, "confirmed": true}
		opened, err := intent.Open(intent.Dir(root), intent.Intent{
			Tool:           "vpc_route_create",
			Name:           "192.0.2.0/24",
			Target:         "vpc_id=" + faultVPC,
			ProjectID:      raProject,
			Key:            eng.Maker(),
			KeyFingerprint: makerFingerprint(eng),
			PID:            99999999,
			Sent:           true,
			Ended:          true,
			Surface:        "cli",
			Canon:          r.canonArgs("vpc_route_create", args),
		})
		if err != nil {
			t.Fatal(err)
		}

		// Plant a directory at <id>.meta.lock so OpenNoFollow in MarkObserved fails with a local storage error (not ErrLocked/ErrNotExist).
		lockPath := filepath.Join(opened.Dir, opened.ID+".meta.lock")
		if err := os.Mkdir(lockPath, 0o700); err != nil {
			t.Fatal(err)
		}
		for i := range 2 {
			out, text, failed := callNamed(t, r, "vpc_route_create", args)
			if !failed || out["status"] != "error" || out["reason"] != clierrors.CodeConfigInvalid || out["interrupted"] != nil || api.posts != 0 {
				t.Fatalf("D119 call %d with broken MarkObserved lock must return CONFIG_INVALID, posts=%d: %s", i+1, api.posts, text)
			}
			now = now.Add(10 * time.Second)
		}

		// Restore access and verify the window starts cleanly from recovery.
		if err := os.Remove(lockPath); err != nil {
			t.Fatal(err)
		}
		out, text, failed := callNamed(t, r, "vpc_route_create", args)
		cut, _ := out["interrupted"].(map[string]any)
		wait, _ := cut["wait_seconds"].(float64)
		if !failed || out["status"] != "confirmation_required" || int(wait) != 60 || stringArg(cut, "retry_confirmation") != "" || api.posts != 0 {
			t.Fatalf("D119 MarkObserved recovery must start full 60s window, posts=%d: %s", api.posts, text)
		}
		now = now.Add(61 * time.Second)
		out, text, failed = callNamed(t, r, "vpc_route_create", args)
		cut, _ = out["interrupted"].(map[string]any)
		if !failed || out["status"] != "confirmation_required" || stringArg(cut, "retry_confirmation") == "" || api.posts != 0 {
			t.Fatalf("D119 +61s after MarkObserved recovery should issue retry_confirmation, posts=%d: %s", api.posts, text)
		}
	})
}

func snapshotDirInventory(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	inv := map[string][]byte{}
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		rel = filepath.ToSlash(rel)
		info, lerr := os.Lstat(path)
		if lerr != nil {
			return lerr
		}
		if info.Mode().Type() == fs.ModeDir {
			inv[rel+"/"] = nil
			return nil
		}
		if !info.Mode().IsRegular() {
			if target, rerr := os.Readlink(path); rerr == nil {
				inv[rel] = []byte("link:" + target)
			} else {
				inv[rel] = []byte("mode:" + info.Mode().Type().String())
			}
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		inv[rel] = data
		return nil
	})
	if err != nil {
		t.Fatalf("snapshotDirInventory(%s): %v", dir, err)
	}
	return inv
}

func assertDirInventoryEqual(t *testing.T, label string, before, after map[string][]byte) {
	t.Helper()
	if len(before) != len(after) {
		t.Fatalf("%s directory inventory changed: before=%v after=%v", label, inventoryKeys(before), inventoryKeys(after))
	}
	for k, want := range before {
		got, ok := after[k]
		if !ok || !bytes.Equal(want, got) {
			t.Fatalf("%s entry %q changed: present=%v", label, k, ok)
		}
	}
}

func inventoryKeys(inv map[string][]byte) []string {
	keys := make([]string, 0, len(inv))
	for k := range inv {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// verifyStateBoundaryLinkRejected verifies that links/reparse points on dataDir,
// intents, or visibility are rejected before any file write or ACL mutation,
// leaving the full external directory inventory, original receipt bytes, and
// cloud POST count (0) completely untouched.
func verifyStateBoundaryLinkRejected(t *testing.T, makeLink func(t *testing.T, target, link string)) {
	t.Helper()

	t.Run("dataDir_link_outside_state", func(t *testing.T) {
		t.Setenv(config.EnvConfigDir, t.TempDir())
		now := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
		restore := clock.Now
		clock.Now = func() time.Time { return now }
		t.Cleanup(func() { clock.Now = restore })

		api := new(networkOperationAPI)
		policy := projectscope.New([]string{raProject})
		r := waitingRegistry(t, api)
		r.SetProjectPolicy(policy)
		eng, err := r.newEngine(nil)
		if err != nil {
			t.Fatal(err)
		}
		root, _ := r.stateDir()
		args := map[string]any{"vpc_id": faultVPC, "subnet": "192.0.2.0/24", "next_hop_vip_id": resMine, "confirmed": true}

		outsideData := t.TempDir()
		outsideIntents := filepath.Join(outsideData, "intents")
		opened, err := intent.Open(outsideIntents, intent.Intent{
			Tool:           "vpc_route_create",
			Target:         "vpc_id=" + strings.ToUpper(faultVPC),
			Key:            eng.Maker(),
			KeyFingerprint: makerFingerprint(eng),
			PID:            99999999,
			Sent:           true,
			Ended:          true,
			Surface:        "cli",
			Canon:          r.canonArgs("vpc_route_create", args),
		})
		if err != nil {
			t.Fatal(err)
		}
		receiptPath := filepath.Join(outsideIntents, opened.ID+".json")
		beforeReceipt, err := os.ReadFile(receiptPath)
		if err != nil {
			t.Fatal(err)
		}
		beforeInv := snapshotDirInventory(t, outsideData)

		dataDir := filepath.Dir(intent.Dir(root))
		makeLink(t, outsideData, dataDir)

		out, text, failed := callNamed(t, r, "vpc_route_create", args)
		if !failed || out["status"] != "error" || out["reason"] != clierrors.CodeConfigInvalid || out["interrupted"] != nil || api.posts != 0 {
			t.Fatalf("D119 link on dataDir must fail with CONFIG_INVALID and 0 POSTs, posts=%d: %s", api.posts, text)
		}
		assertDirInventoryEqual(t, "D119 outsideData", beforeInv, snapshotDirInventory(t, outsideData))
		afterReceipt, err := os.ReadFile(receiptPath)
		if err != nil || !bytes.Equal(beforeReceipt, afterReceipt) {
			t.Fatalf("D119 historical receipt must remain unchanged: err=%v", err)
		}
	})

	t.Run("intents_link_outside_state", func(t *testing.T) {
		t.Setenv(config.EnvConfigDir, t.TempDir())
		now := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
		restore := clock.Now
		clock.Now = func() time.Time { return now }
		t.Cleanup(func() { clock.Now = restore })

		api := new(networkOperationAPI)
		policy := projectscope.New([]string{raProject})
		r := waitingRegistry(t, api)
		r.SetProjectPolicy(policy)
		eng, err := r.newEngine(nil)
		if err != nil {
			t.Fatal(err)
		}
		root, _ := r.stateDir()
		args := map[string]any{"vpc_id": faultVPC, "subnet": "192.0.2.0/24", "next_hop_vip_id": resMine, "confirmed": true}

		outsideIntents := t.TempDir()
		opened, err := intent.Open(outsideIntents, intent.Intent{
			Tool:           "vpc_route_create",
			Target:         "vpc_id=" + strings.ToUpper(faultVPC),
			Key:            eng.Maker(),
			KeyFingerprint: makerFingerprint(eng),
			PID:            99999999,
			Sent:           true,
			Ended:          true,
			Surface:        "cli",
			Canon:          r.canonArgs("vpc_route_create", args),
		})
		if err != nil {
			t.Fatal(err)
		}
		receiptPath := filepath.Join(outsideIntents, opened.ID+".json")
		beforeReceipt, err := os.ReadFile(receiptPath)
		if err != nil {
			t.Fatal(err)
		}
		beforeInv := snapshotDirInventory(t, outsideIntents)

		dataDir := filepath.Dir(intent.Dir(root))
		if err := config.MkdirPrivate(dataDir); err != nil {
			t.Fatal(err)
		}
		makeLink(t, outsideIntents, intent.Dir(root))

		out, text, failed := callNamed(t, r, "vpc_route_create", args)
		if !failed || out["status"] != "error" || out["reason"] != clierrors.CodeConfigInvalid || out["interrupted"] != nil || api.posts != 0 {
			t.Fatalf("D119 link on intents must fail with CONFIG_INVALID and 0 POSTs, posts=%d: %s", api.posts, text)
		}
		assertDirInventoryEqual(t, "D119 outsideIntents", beforeInv, snapshotDirInventory(t, outsideIntents))
		afterReceipt, err := os.ReadFile(receiptPath)
		if err != nil || !bytes.Equal(beforeReceipt, afterReceipt) {
			t.Fatalf("D119 historical receipt must remain unchanged: err=%v", err)
		}
	})

	t.Run("visibility_link_outside_state", func(t *testing.T) {
		t.Setenv(config.EnvConfigDir, t.TempDir())
		now := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
		restore := clock.Now
		clock.Now = func() time.Time { return now }
		t.Cleanup(func() { clock.Now = restore })

		api := new(networkOperationAPI)
		policy := projectscope.New([]string{raProject})
		r := waitingRegistry(t, api)
		r.SetProjectPolicy(policy)
		eng, err := r.newEngine(nil)
		if err != nil {
			t.Fatal(err)
		}
		root, _ := r.stateDir()
		args := map[string]any{"vpc_id": faultVPC, "subnet": "192.0.2.0/24", "next_hop_vip_id": resMine, "confirmed": true}
		opened, err := intent.Open(intent.Dir(root), intent.Intent{
			Tool:           "vpc_route_create",
			Target:         "vpc_id=" + strings.ToUpper(faultVPC),
			Key:            eng.Maker(),
			KeyFingerprint: makerFingerprint(eng),
			PID:            99999999,
			Sent:           true,
			Ended:          true,
			Surface:        "cli",
			Canon:          r.canonArgs("vpc_route_create", args),
		})
		if err != nil {
			t.Fatal(err)
		}
		receiptPath := filepath.Join(opened.Dir, opened.ID+".json")
		beforeReceipt, err := os.ReadFile(receiptPath)
		if err != nil {
			t.Fatal(err)
		}

		outsideVis := t.TempDir()
		beforeInv := snapshotDirInventory(t, outsideVis)
		visLink := filepath.Join(intent.Dir(root), "visibility")
		makeLink(t, outsideVis, visLink)
		beforeIntentsInv := snapshotDirInventory(t, intent.Dir(root))

		out, text, failed := callNamed(t, r, "vpc_route_create", args)
		if !failed || out["status"] != "error" || out["reason"] != clierrors.CodeConfigInvalid || out["interrupted"] != nil || api.posts != 0 {
			t.Fatalf("D119 link on visibility must fail with CONFIG_INVALID and 0 POSTs, posts=%d: %s", api.posts, text)
		}
		assertDirInventoryEqual(t, "D119 intents", beforeIntentsInv, snapshotDirInventory(t, intent.Dir(root)))
		assertDirInventoryEqual(t, "D119 outsideVis", beforeInv, snapshotDirInventory(t, outsideVis))
		afterReceipt, err := os.ReadFile(receiptPath)
		if err != nil || !bytes.Equal(beforeReceipt, afterReceipt) {
			t.Fatalf("D119 historical receipt must remain unchanged: err=%v", err)
		}
	})
}

func TestD119_DoctorProjectlessSNATNotClosedByOtherProject(t *testing.T) {
	t.Setenv(config.EnvConfigDir, t.TempDir())
	now := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
	restore := clock.Now
	clock.Now = func() time.Time { return now }
	t.Cleanup(func() { clock.Now = restore })

	const (
		projectA = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
		projectB = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	)

	var posts atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/availability-zones", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"items":[{"id":%q,"name":"ru.AZ-1"}],"total":1}`, zoneAZ1)
	})
	mux.HandleFunc("GET /api/v1/nat-gateways", func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Query().Get("project_id") {
		case projectB:
			fmt.Fprintf(w, `{"items":[{"id":"00000000-0000-4000-8000-0000000000b1","name":"egress","nat_type":%q,"availability_zone_id":%q,"state":"created","status":"RUNNING"}],"total":1}`, provision.NATTypePublicSNAT, zoneAZ1)
		default:
			io.WriteString(w, `{"items":[],"total":0}`)
		}
	})
	mux.HandleFunc("POST /api/v1/nat-gateways", func(w http.ResponseWriter, req *http.Request) {
		posts.Add(1)
		http.Error(w, `{"message":"gateway timeout"}`, http.StatusGatewayTimeout)
	})
	s := httptest.NewServer(mux)
	t.Cleanup(s.Close)

	root := t.TempDir()
	newProjectRegistry := func(projectID string) *Registry {
		r := New(func(over map[string]any) (*engine.Engine, error) {
			pid := projectID
			if v, _ := over["ProjectID"].(string); v != "" {
				pid = v
			}
			return &engine.Engine{
				Config:   config.Config{ProjectID: pid, Region: "ru.AZ-1", KeyID: "org-shared-key", Secret: "org-shared-secret"},
				Auth:     staticToken{},
				Cloud:    provision.NewCloudRuAdapter(nil, s.URL),
				StateDir: root,
				Printer:  output.NewWithWriter(io.Discard, output.ModeText, false),
			}, nil
		})
		r.SetStateDir(root)
		return r
	}

	rA := newProjectRegistry(projectA)
	args := map[string]any{"name": "egress", "availability_zone_id": zoneAZ1, "confirmed": true}
	if _, text, failed := callNamed(t, rA, "snat_create", args); !failed || posts.Load() != 1 {
		t.Fatalf("D119 initial SNAT create in project A: posts=%d %s", posts.Load(), text)
	}

	// Simulate a historical receipt without project_id on disk.
	pending := intent.Pending(intent.Dir(root))
	if len(pending) != 1 {
		t.Fatalf("D119 expected 1 pending receipt, got %+v", pending)
	}
	receiptPath := filepath.Join(pending[0].Dir, pending[0].ID+".json")
	raw, err := os.ReadFile(receiptPath)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	delete(doc, "project_id")
	beforeBytes, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := config.WriteFileAtomic(receiptPath, beforeBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	// Running doctor in project B (where a gateway with matching name/type/zone exists)
	// must NOT close the projectless historical receipt or write observed/.
	rB := newProjectRegistry(projectB)
	engB, err := rB.newEngine(nil)
	if err != nil {
		t.Fatal(err)
	}
	checks, _ := rB.doctorRecords(t.Context(), root, engB, projectB)
	var pendingCheck *DoctorCheck
	for i := range checks {
		if checks[i].Name == "pending operation" {
			pendingCheck = &checks[i]
			break
		}
	}
	if pendingCheck == nil || pendingCheck.Status != CheckWarn {
		t.Fatalf("D119 doctor in project B must return CheckWarn for projectless SNAT receipt, got %+v", checks)
	}
	if entries, err := os.ReadDir(readyGatewayDir(root)); err == nil && len(entries) != 0 {
		t.Fatalf("D119 doctor in project B must not write observed/ for projectless SNAT receipt: %v", entries)
	}
	afterBytes, err := os.ReadFile(receiptPath)
	if err != nil || !bytes.Equal(beforeBytes, afterBytes) {
		t.Fatalf("D119 projectless SNAT receipt bytes changed after doctor in project B: err=%v", err)
	}

	// Retrying with confirmed=true in project A (empty snat_list) must keep POST count at 1.
	rA2 := newProjectRegistry(projectA)
	out, text, failed := callNamed(t, rA2, "snat_create", args)
	if !failed || out["status"] != "confirmation_required" || posts.Load() != 1 {
		t.Fatalf("D119 retry in project A immediately after doctor must keep posts=1: posts=%d %s", posts.Load(), text)
	}
	now = now.Add(networkVisibilityWindow + time.Second)
	out, text, failed = callNamed(t, rA2, "snat_create", args)
	if !failed || out["status"] != "confirmation_required" || posts.Load() != 1 {
		t.Fatalf("D119 retry in project A after visibility window must still keep posts=1 without retry_confirmation: posts=%d %s", posts.Load(), text)
	}
	afterRetryBytes, err := os.ReadFile(receiptPath)
	if err != nil || !bytes.Equal(beforeBytes, afterRetryBytes) {
		t.Fatalf("D119 projectless SNAT receipt bytes changed after retry in project A: err=%v", err)
	}
}

// verifyDoctorStateBoundaryLinkRejected verifies that doctor refuses redirected
// dataDir, intents, and observed links/junctions with CheckWarn while leaving
// the external directory inventory and original receipt byte-for-byte intact.
func verifyDoctorStateBoundaryLinkRejected(t *testing.T, makeLink func(t *testing.T, target, link string)) {
	t.Helper()

	newReadySNATServer := func(t *testing.T) *httptest.Server {
		t.Helper()
		mux := http.NewServeMux()
		mux.HandleFunc("GET /api/v1/availability-zones", func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprintf(w, `{"items":[{"id":%q,"name":"ru.AZ-1"}],"total":1}`, zoneAZ1)
		})
		mux.HandleFunc("GET /api/v1/nat-gateways", func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprintf(w, `{"items":[{"id":"00000000-0000-4000-8000-0000000000d1","name":"egress","nat_type":%q,"availability_zone_id":%q,"state":"created","status":"RUNNING"}],"total":1}`, provision.NATTypePublicSNAT, zoneAZ1)
		})
		s := httptest.NewServer(mux)
		t.Cleanup(s.Close)
		return s
	}

	writeSNATReceipt := func(t *testing.T, dir string, eng *engine.Engine) (intent.Intent, string, []byte) {
		t.Helper()
		opened, err := intent.Open(dir, intent.Intent{
			Tool:           "snat_create",
			Name:           "egress",
			Target:         "availability_zone_id=" + zoneAZ1,
			ProjectID:      dbaasProject,
			Key:            eng.Maker(),
			KeyFingerprint: makerFingerprint(eng),
			PID:            99999999,
			Sent:           true,
			Ended:          true,
			Surface:        "cli",
			StartedAt:      clock.Now(),
		})
		if err != nil {
			t.Fatal(err)
		}
		receiptPath := filepath.Join(dir, opened.ID+".json")
		before, err := os.ReadFile(receiptPath)
		if err != nil {
			t.Fatal(err)
		}
		return opened, receiptPath, before
	}

	assertDoctorWarn := func(t *testing.T, checks []DoctorCheck) {
		t.Helper()
		sawWarn := false
		for _, c := range checks {
			if c.Name == "pending operation" {
				if c.Status == CheckOK {
					t.Fatalf("doctor must not return CheckOK for redirected state directory, got %+v", checks)
				}
				if c.Status == CheckWarn {
					sawWarn = true
				}
			}
		}
		if !sawWarn {
			t.Fatalf("doctor must return CheckWarn for redirected state directory, got %+v", checks)
		}
	}

	t.Run("doctor_dataDir_link_outside_state", func(t *testing.T) {
		t.Setenv(config.EnvConfigDir, t.TempDir())
		now := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
		restore := clock.Now
		clock.Now = func() time.Time { return now }
		t.Cleanup(func() { clock.Now = restore })

		s := newReadySNATServer(t)
		root := t.TempDir()
		r := gatewayRegistry(root, s.URL)
		eng, err := r.newEngine(nil)
		if err != nil {
			t.Fatal(err)
		}

		outsideData := t.TempDir()
		outsideIntents := filepath.Join(outsideData, "intents")
		_, receiptPath, beforeReceipt := writeSNATReceipt(t, outsideIntents, eng)
		beforeInv := snapshotDirInventory(t, outsideData)

		dataDir := filepath.Dir(intent.Dir(root))
		makeLink(t, outsideData, dataDir)

		checks, _ := r.doctorRecords(t.Context(), root, eng, eng.Config.ProjectID)
		assertDoctorWarn(t, checks)
		assertDirInventoryEqual(t, "doctor outsideData", beforeInv, snapshotDirInventory(t, outsideData))
		afterReceipt, err := os.ReadFile(receiptPath)
		if err != nil || !bytes.Equal(beforeReceipt, afterReceipt) {
			t.Fatalf("doctor modified receipt behind redirected dataDir: err=%v", err)
		}
	})

	t.Run("doctor_intents_link_outside_state", func(t *testing.T) {
		t.Setenv(config.EnvConfigDir, t.TempDir())
		now := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
		restore := clock.Now
		clock.Now = func() time.Time { return now }
		t.Cleanup(func() { clock.Now = restore })

		s := newReadySNATServer(t)
		root := t.TempDir()
		r := gatewayRegistry(root, s.URL)
		eng, err := r.newEngine(nil)
		if err != nil {
			t.Fatal(err)
		}

		outsideIntents := t.TempDir()
		_, receiptPath, beforeReceipt := writeSNATReceipt(t, outsideIntents, eng)
		beforeInv := snapshotDirInventory(t, outsideIntents)

		dataDir := filepath.Dir(intent.Dir(root))
		if err := config.MkdirPrivate(dataDir); err != nil {
			t.Fatal(err)
		}
		makeLink(t, outsideIntents, intent.Dir(root))

		checks, _ := r.doctorRecords(t.Context(), root, eng, eng.Config.ProjectID)
		assertDoctorWarn(t, checks)
		assertDirInventoryEqual(t, "doctor outsideIntents", beforeInv, snapshotDirInventory(t, outsideIntents))
		afterReceipt, err := os.ReadFile(receiptPath)
		if err != nil || !bytes.Equal(beforeReceipt, afterReceipt) {
			t.Fatalf("doctor modified receipt behind redirected intents: err=%v", err)
		}
	})

	t.Run("doctor_observed_link_outside_state", func(t *testing.T) {
		t.Setenv(config.EnvConfigDir, t.TempDir())
		now := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
		restore := clock.Now
		clock.Now = func() time.Time { return now }
		t.Cleanup(func() { clock.Now = restore })

		s := newReadySNATServer(t)
		root := t.TempDir()
		r := gatewayRegistry(root, s.URL)
		eng, err := r.newEngine(nil)
		if err != nil {
			t.Fatal(err)
		}

		_, receiptPath, beforeReceipt := writeSNATReceipt(t, intent.Dir(root), eng)
		outsideObserved := t.TempDir()
		beforeOutside := snapshotDirInventory(t, outsideObserved)
		makeLink(t, outsideObserved, readyGatewayDir(root))

		checks, _ := r.doctorRecords(t.Context(), root, eng, eng.Config.ProjectID)
		assertDoctorWarn(t, checks)
		assertDirInventoryEqual(t, "doctor outsideObserved", beforeOutside, snapshotDirInventory(t, outsideObserved))
		afterReceipt, err := os.ReadFile(receiptPath)
		if err != nil || !bytes.Equal(beforeReceipt, afterReceipt) {
			t.Fatalf("doctor modified receipt when observed/ was redirected: err=%v", err)
		}
	})
}

// verifyDoctorJSONRemoveFailureReturnsWarnAndRetries tests doctor end-to-end
// when unlinking <id>.json fails permanently after acquiring <id>.meta.lock.
func verifyDoctorJSONRemoveFailureReturnsWarnAndRetries(t *testing.T, blockRemove func(t *testing.T, intentsDir, receiptID, receiptPath string) (unblock func())) {
	t.Helper()
	t.Setenv(config.EnvConfigDir, t.TempDir())
	now := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
	restore := clock.Now
	clock.Now = func() time.Time { return now }
	t.Cleanup(func() { clock.Now = restore })

	const gwID = "00000000-0000-4000-8000-0000000000e1"
	var posts atomic.Int32
	var listed atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/availability-zones", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"items":[{"id":%q,"name":"ru.AZ-1"}],"total":1}`, zoneAZ1)
	})
	mux.HandleFunc("GET /api/v1/nat-gateways", func(w http.ResponseWriter, _ *http.Request) {
		if listed.Load() {
			fmt.Fprintf(w, `{"items":[{"id":%q,"name":"egress","nat_type":%q,"availability_zone_id":%q,"state":"created","status":"RUNNING"}],"total":1}`, gwID, provision.NATTypePublicSNAT, zoneAZ1)
			return
		}
		io.WriteString(w, `{"items":[],"total":0}`)
	})
	mux.HandleFunc("POST /api/v1/nat-gateways", func(w http.ResponseWriter, _ *http.Request) {
		posts.Add(1)
		http.Error(w, `{"message":"gateway timeout"}`, http.StatusGatewayTimeout)
	})
	s := httptest.NewServer(mux)
	t.Cleanup(s.Close)

	root := t.TempDir()
	r := gatewayRegistry(root, s.URL)
	args := map[string]any{"name": "egress", "availability_zone_id": zoneAZ1, "confirmed": true}
	if _, text, failed := callNamed(t, r, "snat_create", args); !failed || posts.Load() != 1 {
		t.Fatalf("D119 initial create: posts=%d %s", posts.Load(), text)
	}
	pending := intent.Pending(intent.Dir(root))
	if len(pending) != 1 {
		t.Fatalf("D119 expected 1 pending intent, got %+v", pending)
	}
	receiptID := pending[0].ID
	receiptPath := filepath.Join(pending[0].Dir, receiptID+".json")
	beforeBytes, err := os.ReadFile(receiptPath)
	if err != nil {
		t.Fatal(err)
	}

	listed.Store(true)
	eng, err := r.newEngine(nil)
	if err != nil {
		t.Fatal(err)
	}

	unblock := blockRemove(t, intent.Dir(root), receiptID, receiptPath)
	unblocked := false
	t.Cleanup(func() {
		if !unblocked {
			unblock()
		}
	})

	checks, _ := r.doctorRecords(t.Context(), root, eng, eng.Config.ProjectID)
	var firstCheck *DoctorCheck
	for i := range checks {
		if checks[i].Name == "pending operation" {
			firstCheck = &checks[i]
			break
		}
	}
	if firstCheck == nil || firstCheck.Status != CheckWarn {
		t.Fatalf("doctor must return CheckWarn when JSON unlink fails, got %+v", checks)
	}
	afterFailBytes, err := os.ReadFile(receiptPath)
	if err != nil || !bytes.Equal(beforeBytes, afterFailBytes) {
		t.Fatalf("receipt must remain intact after JSON unlink failure: err=%v", err)
	}

	// Unblock removal and retry doctor: must settle cleanly with CheckOK and consistent journal.
	unblocked = true
	unblock()
	checks, _ = r.doctorRecords(t.Context(), root, eng, eng.Config.ProjectID)
	var secondCheck *DoctorCheck
	for i := range checks {
		if checks[i].Name == "pending operation" {
			secondCheck = &checks[i]
			break
		}
	}
	if secondCheck == nil || secondCheck.Status != CheckOK {
		t.Fatalf("doctor retry after unblocking JSON remove must return CheckOK, got %+v", checks)
	}
	if left := intent.Pending(intent.Dir(root)); len(left) != 0 {
		t.Fatalf("expected 0 pending intents after doctor retry, got %+v", left)
	}
	j, err := history.ReadAll(history.DirOf(intent.Dir(root)), nil)
	if err != nil {
		t.Fatalf("history.ReadAll failed: %v", err)
	}
	if j.Skipped != 0 || len(j.Lines) == 0 {
		t.Fatalf("unexpected journal state after doctor retry: %+v", j)
	}
	last := j.Lines[len(j.Lines)-1]
	if last.IntentID != receiptID || last.Outcome != history.Found || last.ResourceID != gwID {
		t.Fatalf("unexpected last journal line after doctor retry: %+v", last)
	}
}

func TestD119_AllowProjectHoldsProjectlessSNATReceipt(t *testing.T) {
	t.Setenv(config.EnvConfigDir, t.TempDir())
	now := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
	restore := clock.Now
	clock.Now = func() time.Time { return now }
	t.Cleanup(func() { clock.Now = restore })

	const (
		projectA   = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
		projectB   = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
		secretName = "other-project-secret-gw"
	)

	var posts atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/availability-zones", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"items":[{"id":%q,"name":"ru.AZ-1"}],"total":1}`, zoneAZ1)
	})
	mux.HandleFunc("GET /api/v1/nat-gateways", func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{"items":[],"total":0}`)
	})
	mux.HandleFunc("POST /api/v1/nat-gateways", func(w http.ResponseWriter, _ *http.Request) {
		posts.Add(1)
		fmt.Fprintf(w, `{"id":"00000000-0000-4000-8000-0000000000c1","status":"CREATED"}`)
	})
	s := httptest.NewServer(mux)
	t.Cleanup(s.Close)

	for _, tc := range []struct {
		name       string
		recName    string
		recTarget  string
		callName   string
		callTarget string
	}{
		{"same_name_and_zone", "egress", "availability_zone_id=" + zoneAZ1, "egress", zoneAZ1},
		{"other_name_same_zone", secretName, "availability_zone_id=" + zoneAZ1, "egress", zoneAZ1},
		{"same_name_empty_zone", "egress", "", "egress", zoneAZ1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			posts.Store(0)
			root := t.TempDir()
			newBoundRegistry := func() *Registry {
				r := New(func(over map[string]any) (*engine.Engine, error) {
					pid := projectA
					if v, _ := over["ProjectID"].(string); v != "" {
						pid = v
					}
					if pid != projectA {
						return nil, ErrProjectNotAllowed
					}
					return &engine.Engine{
						Config:   config.Config{ProjectID: pid, Region: "ru.AZ-1", KeyID: "org-shared-key", Secret: "org-shared-secret"},
						Auth:     staticToken{},
						Cloud:    provision.NewCloudRuAdapter(nil, s.URL),
						StateDir: root,
						Printer:  output.NewWithWriter(io.Discard, output.ModeText, false),
					}, nil
				})
				r.SetStateDir(root)
				r.SetProjectPolicy(projectscope.New([]string{projectA}))
				return r
			}

			r := newBoundRegistry()
			eng, err := r.newEngine(nil)
			if err != nil {
				t.Fatal(err)
			}
			// Plant an unrelated project-scoped receipt in an unallowed project to ensure zero leakage.
			if _, err := intent.Open(intent.Dir(root), intent.Intent{
				Tool:           "snat_create",
				Name:           secretName,
				Target:         "availability_zone_id=" + zoneAZ1,
				ProjectID:      projectB,
				Key:            eng.Maker(),
				KeyFingerprint: makerFingerprint(eng),
				PID:            99999999,
				Sent:           true,
				Ended:          true,
				StartedAt:      now.Add(-time.Hour),
				EndedAt:        now.Add(-time.Hour),
			}); err != nil {
				t.Fatal(err)
			}
			// Historical projectless SNAT receipt with undetermined outcome.
			legacy, err := intent.Open(intent.Dir(root), intent.Intent{
				Tool:           "snat_create",
				Name:           tc.recName,
				Target:         tc.recTarget,
				ProjectID:      "",
				Key:            eng.Maker(),
				KeyFingerprint: makerFingerprint(eng),
				PID:            99999999,
				Sent:           true,
				Ended:          true,
				StartedAt:      now.Add(-time.Hour),
				EndedAt:        now.Add(-time.Hour),
			})
			if err != nil {
				t.Fatal(err)
			}
			receiptPath := filepath.Join(legacy.Dir, legacy.ID+".json")
			beforeBytes, err := os.ReadFile(receiptPath)
			if err != nil {
				t.Fatal(err)
			}

			args := map[string]any{"name": tc.callName, "availability_zone_id": tc.callTarget, "confirmed": true}
			for _, step := range []struct {
				label string
				shift time.Duration
			}{
				{"immediate", 0},
				{"after_visibility_window", networkVisibilityWindow + time.Second},
			} {
				now = now.Add(step.shift)
				reg := newBoundRegistry()
				out, text, failed := callNamed(t, reg, "snat_create", args)
				if !failed || out["status"] != "confirmation_required" || posts.Load() != 0 {
					t.Fatalf("%s: expected safe hold with POST=0, posts=%d %s", step.label, posts.Load(), text)
				}
				if strings.Contains(text, projectB) || strings.Contains(text, secretName) {
					t.Fatalf("%s: response leaked another project's receipt details: %s", step.label, text)
				}
				token := stringArg(out, "retry_confirmation")
				if cut, ok := out["interrupted"].(map[string]any); ok {
					if nested := stringArg(cut, "retry_confirmation"); nested != "" {
						token = nested
					}
				}
				if token != "" {
					replayArgs := maps.Clone(args)
					replayArgs["confirmed"] = true
					replayArgs["retry_confirmation"] = token
					replayOut, replayText, replayFailed := callNamed(t, reg, "snat_create", replayArgs)
					if !replayFailed || replayOut["status"] == "created" || posts.Load() != 0 {
						t.Errorf("%s: replaying retry_confirmation must keep POST=0 and not create, posts=%d %s", step.label, posts.Load(), replayText)
					}
				}
				if token != "" || strings.Contains(text, "retry_confirmation") {
					t.Errorf("%s: safe hold must not issue retry_confirmation: %s", step.label, text)
				}
				if out["will_create"] != nil || out["preview"] != nil {
					t.Errorf("%s: safe hold must not include create preview: %s", step.label, text)
				}
				if interrupted, ok := out["interrupted"].(bool); !ok || !interrupted {
					t.Errorf("%s: expected interrupted=true safe hold, got %#v (%s)", step.label, out["interrupted"], text)
				}
			}

			afterBytes, err := os.ReadFile(receiptPath)
			if err != nil || !bytes.Equal(beforeBytes, afterBytes) {
				t.Fatalf("historical projectless SNAT receipt changed: err=%v", err)
			}
		})
	}
}

func verifyDoctorAbandonedUnsentRemoveFailureReturnsWarnAndRetries(t *testing.T, blockRemove func(t *testing.T, intentsDir, receiptID, receiptPath string) func()) {
	t.Helper()
	t.Setenv(config.EnvConfigDir, t.TempDir())

	const (
		projectA   = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
		secretName = "abandoned-secret-gw"
	)

	for _, bound := range []bool{false, true} {
		mode := "unrestricted"
		if bound {
			mode = "allow_project"
		}
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			r := New(func(over map[string]any) (*engine.Engine, error) {
				pid := projectA
				if v, _ := over["ProjectID"].(string); v != "" {
					pid = v
				}
				if bound && pid != projectA {
					return nil, ErrProjectNotAllowed
				}
				return &engine.Engine{
					Config:   config.Config{ProjectID: pid, Region: "ru.AZ-1", KeyID: "key-abandoned", Secret: "secret-abandoned"},
					Auth:     staticToken{},
					StateDir: root,
					Printer:  output.NewWithWriter(io.Discard, output.ModeText, false),
				}, nil
			})
			r.SetStateDir(root)
			if bound {
				r.SetProjectPolicy(projectscope.New([]string{projectA}))
			}

			eng, err := r.newEngine(nil)
			if err != nil {
				t.Fatal(err)
			}
			rec, err := intent.Open(intent.Dir(root), intent.Intent{
				Tool:           "snat_create",
				Name:           secretName,
				Target:         "availability_zone_id=" + zoneAZ1,
				ProjectID:      projectA,
				Key:            eng.Maker(),
				KeyFingerprint: makerFingerprint(eng),
				PID:            99999999,
				Counts:         true,
				Sent:           false,
				Ended:          false,
				Held:           false,
				StartedAt:      time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC),
			})
			if err != nil {
				t.Fatal(err)
			}
			receiptPath := filepath.Join(rec.Dir, rec.ID+".json")

			unblock := blockRemove(t, intent.Dir(root), rec.ID, receiptPath)
			unblocked := false
			t.Cleanup(func() {
				if !unblocked {
					unblock()
				}
			})

			checks, _ := r.doctorRecords(t.Context(), root, eng, projectA)
			var warnCheck *DoctorCheck
			for i := range checks {
				if checks[i].Name == "pending operation" {
					warnCheck = &checks[i]
					break
				}
			}
			if warnCheck == nil || warnCheck.Status != CheckWarn {
				t.Fatalf("doctor must return CheckWarn when abandoned unsent receipt cleanup fails, got %+v", checks)
			}
			if bound {
				for _, secret := range []string{secretName, projectA, rec.ID, root} {
					if strings.Contains(warnCheck.Detail, secret) {
						t.Fatalf("bound doctor CheckWarn leaked %q in detail %q", secret, warnCheck.Detail)
					}
				}
			}
			if _, statErr := os.Lstat(receiptPath); statErr != nil {
				t.Fatalf("abandoned receipt must still exist on disk while blocked: %v", statErr)
			}

			unblocked = true
			unblock()
			checks, _ = r.doctorRecords(t.Context(), root, eng, projectA)
			for _, c := range checks {
				if c.Name == "pending operation" {
					t.Fatalf("unexpected pending operation check after recovery: %+v", checks)
				}
			}
			if _, statErr := os.Lstat(receiptPath); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("abandoned receipt must be removed after recovery, stat err=%v", statErr)
			}
		})
	}
}

func TestNetworkRetryWaitSecondsReflectsSlowListRead(t *testing.T) {
	type scenario struct {
		tool     string
		readTool string
		setup    func(t *testing.T, onList func()) (r *Registry, args map[string]any, posts *atomic.Int32)
	}
	scenarios := []scenario{
		{
			tool:     "snat_create",
			readTool: "snat_list",
			setup: func(t *testing.T, onList func()) (*Registry, map[string]any, *atomic.Int32) {
				var posts atomic.Int32
				mux := http.NewServeMux()
				mux.HandleFunc("GET /api/v1/availability-zones", func(w http.ResponseWriter, _ *http.Request) {
					fmt.Fprintf(w, `{"items":[{"id":%q,"name":"ru.AZ-1"}],"total":1}`, zoneAZ1)
				})
				mux.HandleFunc("GET /api/v1/nat-gateways", func(w http.ResponseWriter, _ *http.Request) {
					if onList != nil {
						onList()
					}
					io.WriteString(w, `{"items":[],"total":0}`)
				})
				mux.HandleFunc("POST /api/v1/nat-gateways", func(w http.ResponseWriter, _ *http.Request) {
					posts.Add(1)
					http.Error(w, `{"message":"gateway timeout"}`, http.StatusGatewayTimeout)
				})
				s := httptest.NewServer(mux)
				t.Cleanup(s.Close)
				r := gatewayRegistry(t.TempDir(), s.URL)
				args := map[string]any{"name": "egress", "availability_zone_id": zoneAZ1, "confirmed": true}
				return r, args, &posts
			},
		},
		{
			tool:     "vpc_route_create",
			readTool: "vpc_routes",
			setup: func(t *testing.T, onList func()) (*Registry, map[string]any, *atomic.Int32) {
				var posts atomic.Int32
				f := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
					switch req.URL.Path {
					case "/v1/vpcs/" + faultVPC:
						fmt.Fprintf(w, `{"id":%q,"projectId":%q}`, faultVPC, raProject)
					case "/v1/vpcs/" + faultVPC + "/routes/static":
						if req.Method == http.MethodPost {
							posts.Add(1)
							http.Error(w, `{"message":"upstream timeout"}`, http.StatusGatewayTimeout)
							return true
						}
						if onList != nil {
							onList()
						}
						io.WriteString(w, `{"routes":[]}`)
					default:
						http.NotFound(w, req)
					}
					return true
				}}
				r := waitingRegistry(t, f)
				args := map[string]any{"vpc_id": faultVPC, "subnet": "192.0.2.0/24", "next_hop_vip_id": resMine, "confirmed": true}
				return r, args, &posts
			},
		},
		{
			tool:     "dns_record_create",
			readTool: "dns_records",
			setup: func(t *testing.T, onList func()) (*Registry, map[string]any, *atomic.Int32) {
				var posts atomic.Int32
				f := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
					switch req.URL.Path {
					case "/v1/publicZones":
						fmt.Fprintf(w, `{"zones":[{"id":%q,"domain":"east.example.","projectId":%q}]}`, receiptZone, raProject)
					case "/v1/privateZones":
						io.WriteString(w, `{"zones":[]}`)
					case "/v1/publicRecordsSole":
						if req.Method == http.MethodPost {
							posts.Add(1)
							http.Error(w, `{"message":"upstream timeout"}`, http.StatusGatewayTimeout)
							return true
						}
						if onList != nil {
							onList()
						}
						io.WriteString(w, `{"records":[]}`)
					default:
						http.NotFound(w, req)
					}
					return true
				}}
				r := waitingRegistry(t, f)
				args := map[string]any{"zone_id": receiptZone, "type": "public", "name": "www", "record_type": "A", "value": "192.0.2.1", "confirmed": true}
				return r, args, &posts
			},
		},
	}

	for _, sc := range scenarios {
		t.Run(sc.tool, func(t *testing.T) {
			t.Setenv(config.EnvConfigDir, t.TempDir())
			baseTime := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
			var mu sync.Mutex
			now := baseTime
			var listDelay time.Duration
			restoreNow := clock.Now
			clock.Now = func() time.Time {
				mu.Lock()
				defer mu.Unlock()
				return now
			}
			t.Cleanup(func() { clock.Now = restoreNow })
			origLang := i18n.Lang()
			t.Cleanup(func() { i18n.SetLang(origLang) })

			setNow := func(at time.Time) {
				mu.Lock()
				now = at
				mu.Unlock()
			}
			setListDelay := func(d time.Duration) {
				mu.Lock()
				listDelay = d
				mu.Unlock()
			}

			r, args, posts := sc.setup(t, func() {
				mu.Lock()
				now = now.Add(listDelay)
				mu.Unlock()
			})

			// Initial create fails with 504 at baseTime, opening the 60s visibility window.
			if _, text, failed := callNamed(t, r, sc.tool, args); !failed || posts.Load() != 1 {
				t.Fatalf("initial create: posts=%d text=%s", posts.Load(), text)
			}

			// 1. Slow list read taking 5s inside the window: wait_seconds must reflect post-read time (55s, not 60s).
			for _, lang := range []struct {
				code    string
				wantSub string
				forbid  string
			}{
				{i18n.EN, "wait 55 s", "wait 60 s"},
				{i18n.RU, "подождите 55 с", "подождите 60 с"},
			} {
				i18n.SetLang(lang.code)
				setNow(baseTime)
				setListDelay(5 * time.Second)
				out, text, failed := callWithoutNewApproval(t, r, sc.tool, args)
				cut, _ := out["interrupted"].(map[string]any)
				wait, _ := cut["wait_seconds"].(float64)
				msg := stringArg(out, "message")
				if !failed || out["status"] != "confirmation_required" || out["reason"] != "CONFIRMATION_REQUIRED" ||
					cut["read_tool"] != sc.readTool || int(wait) != 55 || out["preview"] != nil ||
					stringArg(cut, "retry_confirmation") != "" || posts.Load() != 1 {
					t.Fatalf("lang=%s slow 5s read inside window: want wait_seconds=55 without token, posts=%d: %s", lang.code, posts.Load(), text)
				}
				if !strings.Contains(msg, lang.wantSub) || strings.Contains(msg, lang.forbid) {
					t.Fatalf("lang=%s message=%q, want %q and no %q", lang.code, msg, lang.wantSub, lang.forbid)
				}
			}

			// 2. Slow list read starting at 58s and finishing at 61s: must still block retry_confirmation
			// (read started before window elapsed) and must NOT report a stale positive wait_seconds (e.g. 2).
			for _, lang := range []struct {
				code   string
				forbid []string
			}{
				{i18n.EN, []string{"wait 2 s", "wait 1 s", "wait 0 s"}},
				{i18n.RU, []string{"подождите 2 с", "подождите 1 с", "подождите 0 с"}},
			} {
				i18n.SetLang(lang.code)
				setNow(baseTime.Add(58 * time.Second))
				setListDelay(3 * time.Second)
				out, text, failed := callWithoutNewApproval(t, r, sc.tool, args)
				cut, _ := out["interrupted"].(map[string]any)
				msg := stringArg(out, "message")
				if !failed || out["status"] != "confirmation_required" || out["reason"] != "CONFIRMATION_REQUIRED" ||
					cut["read_tool"] != sc.readTool || cut["wait_seconds"] != nil || out["preview"] != nil ||
					stringArg(cut, "retry_confirmation") != "" || posts.Load() != 1 {
					t.Fatalf("lang=%s 58s->61s crossing read: must block retry without stale wait_seconds, posts=%d: %s", lang.code, posts.Load(), text)
				}
				for _, bad := range lang.forbid {
					if strings.Contains(msg, bad) {
						t.Fatalf("lang=%s 58s->61s crossing message=%q must not contain %q", lang.code, msg, bad)
					}
				}
				if !strings.Contains(msg, sc.readTool) {
					t.Fatalf("lang=%s 58s->61s crossing message=%q must name %s", lang.code, msg, sc.readTool)
				}
			}

			// 3. Follow-up check started at 61s (after window elapsed) now returns preview + retry_confirmation.
			i18n.SetLang(i18n.EN)
			setNow(baseTime.Add(61 * time.Second))
			setListDelay(0)
			out, text, failed := callNamed(t, r, sc.tool, args)
			cut, _ := out["interrupted"].(map[string]any)
			if !failed || out["status"] != "confirmation_required" || stringArg(cut, "retry_confirmation") == "" ||
				(out["preview"] == nil && out["will_create"] == nil) || posts.Load() != 1 {
				t.Fatalf("post-window follow-up at 61s expected preview + retry_confirmation, posts=%d: %s", posts.Load(), text)
			}
		})
	}
}

func snapshotDirBytes(t *testing.T, root string) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	if _, err := os.Stat(root); os.IsNotExist(err) {
		return out
	}
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == root {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if d.IsDir() {
			out[rel+"/"] = nil
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		out[rel] = data
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func assertSnapshotUnchanged(t *testing.T, label string, before, after map[string][]byte) {
	t.Helper()
	if len(before) != len(after) {
		t.Fatalf("%s: file set changed: before=%v after=%v", label, mapsKeys(before), mapsKeys(after))
	}
	for k, bv := range before {
		av, ok := after[k]
		if !ok || !bytes.Equal(bv, av) {
			t.Fatalf("%s: entry %q changed (exists=%v)", label, k, ok)
		}
	}
}

func mapsKeys(m map[string][]byte) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func callNamedDryRun(t *testing.T, r *Registry, name string, args map[string]any) (map[string]any, string, bool) {
	t.Helper()
	tl, ok := r.Lookup(name)
	if !ok {
		t.Fatalf("tool %q not found", name)
	}
	ctx := WithCaller(context.Background(), &Caller{DryRun: true})
	text, isErr := tl.Handler(ctx, args)
	var out map[string]any
	_ = json.Unmarshal([]byte(text), &out)
	return out, text, isErr
}

// In --dry-run, a corrupted/unreadable receipt in the same intents directory
// must never mask a valid network receipt that is still inside its D119
// visibility window, nor prove the absence of an earlier request when no valid
// matching receipt is present.
func TestD119_DryRunPreservesVisibilityStopAlongsideCorruptReceipt(t *testing.T) {
	t.Setenv(config.EnvConfigDir, t.TempDir())
	now := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
	restore := clock.Now
	clock.Now = func() time.Time { return now }
	t.Cleanup(func() { clock.Now = restore })

	t.Run("valid_d119_receipt_plus_corrupt_receipt", func(t *testing.T) {
		api := new(networkOperationAPI)
		r := waitingRegistry(t, api)
		eng, err := r.newEngine(nil)
		if err != nil {
			t.Fatal(err)
		}
		root, _ := r.stateDir()
		intentsDir := intent.Dir(root)
		args := map[string]any{"vpc_id": faultVPC, "subnet": "192.0.2.0/24", "next_hop_vip_id": resMine}

		// Valid interrupted VPC route receipt ended 20s ago -> 40s left in D119 window.
		if _, err := intent.Open(intentsDir, intent.Intent{
			Tool:           "vpc_route_create",
			Name:           "192.0.2.0/24",
			Target:         "vpc_id=" + faultVPC,
			ProjectID:      raProject,
			Key:            eng.Maker(),
			KeyFingerprint: makerFingerprint(eng),
			PID:            99999999,
			Counts:         true,
			Sent:           true,
			Ended:          true,
			StartedAt:      now.Add(-25 * time.Second),
			SentAt:         now.Add(-22 * time.Second),
			EndedAt:        now.Add(-20 * time.Second),
			Canon:          r.canonArgs("vpc_route_create", args),
		}); err != nil {
			t.Fatal(err)
		}
		// Second corrupted receipt with a valid 16-hex receipt ID in the same directory.
		if err := os.WriteFile(filepath.Join(intentsDir, "0123456789abcdef.json"), []byte("{corrupt"), 0o600); err != nil {
			t.Fatal(err)
		}
		before := snapshotDirBytes(t, intentsDir)

		out, text, failed := callNamedDryRun(t, r, "vpc_route_create", args)
		cut, _ := out["interrupted"].(map[string]any)
		wait, _ := cut["wait_seconds"].(float64)
		if !failed || out["status"] != "confirmation_required" || out["reason"] != clierrors.CodeConfirmationRequired ||
			int(wait) != 40 || stringArg(cut, "retry_confirmation") != "" || out["preview"] != nil || api.posts != 0 {
			t.Fatalf("dry-run with valid D119 + corrupt receipt: want wait_seconds=40 without token and 0 posts, posts=%d: %s", api.posts, text)
		}
		assertSnapshotUnchanged(t, "dry-run valid+corrupt", before, snapshotDirBytes(t, intentsDir))
	})

	t.Run("only_corrupt_receipt_does_not_prove_absence", func(t *testing.T) {
		api := new(networkOperationAPI)
		r := waitingRegistry(t, api)
		root, _ := r.stateDir()
		intentsDir := intent.Dir(root)
		if err := os.MkdirAll(intentsDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(intentsDir, "fedcba9876543210.json"), []byte("{corrupt"), 0o600); err != nil {
			t.Fatal(err)
		}
		before := snapshotDirBytes(t, intentsDir)

		args := map[string]any{"vpc_id": faultVPC, "subnet": "192.0.2.0/24", "next_hop_vip_id": resMine}
		out, text, failed := callNamedDryRun(t, r, "vpc_route_create", args)
		if !failed || out["reason"] != clierrors.CodeConfigInvalid || out["preview"] != nil || api.posts != 0 {
			t.Fatalf("dry-run with only corrupt receipt: want CONFIG_INVALID and 0 posts, posts=%d: %s", api.posts, text)
		}
		assertSnapshotUnchanged(t, "dry-run corrupt-only", before, snapshotDirBytes(t, intentsDir))
	})
}

// For a projectless historical receipt with a saved scoped observation in
// intents/visibility, --dry-run must report the exact same remaining
// wait_seconds as normal mode at +30s and +61s across process restarts,
// without creating or modifying any files on disk.
func TestD119_DryRunHistoricalVisibilityParityAcrossRestarts(t *testing.T) {
	t.Setenv(config.EnvConfigDir, t.TempDir())
	now := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
	restore := clock.Now
	clock.Now = func() time.Time { return now }
	t.Cleanup(func() { clock.Now = restore })

	api := new(networkOperationAPI)
	policy := projectscope.New([]string{raProject})
	newReg := func(root string) *Registry {
		r := waitingRegistry(t, api)
		if root != "" {
			r.SetStateDir(root)
		}
		r.SetProjectPolicy(policy)
		return r
	}

	r0 := newReg("")
	eng, err := r0.newEngine(nil)
	if err != nil {
		t.Fatal(err)
	}
	root, _ := r0.stateDir()
	intentsDir := intent.Dir(root)
	args := map[string]any{"vpc_id": faultVPC, "subnet": "192.0.2.0/24", "next_hop_vip_id": resMine}
	argsConfirmed := map[string]any{"vpc_id": faultVPC, "subnet": "192.0.2.0/24", "next_hop_vip_id": resMine, "confirmed": true}

	if _, err := intent.Open(intentsDir, intent.Intent{
		Tool:           "vpc_route_create",
		Name:           "",
		Target:         "vpc_id=" + strings.ToUpper(faultVPC),
		Key:            eng.Maker(),
		KeyFingerprint: makerFingerprint(eng),
		PID:            99999999,
		Sent:           true,
		Ended:          true,
		Surface:        "historical-private-surface",
		Canon:          r0.canonArgs("vpc_route_create", args),
	}); err != nil {
		t.Fatal(err)
	}

	// t=0 before any saved observation: --dry-run shows 60s and creates nothing (no intents/visibility).
	beforeInitial := snapshotDirBytes(t, intentsDir)
	out, text, failed := callNamedDryRun(t, newReg(root), "vpc_route_create", args)
	cut, _ := out["interrupted"].(map[string]any)
	wait, _ := cut["wait_seconds"].(float64)
	if !failed || out["status"] != "confirmation_required" || int(wait) != 60 || stringArg(cut, "retry_confirmation") != "" || api.posts != 0 {
		t.Fatalf("t=0 dry-run before observation: want wait_seconds=60 without token, posts=%d: %s", api.posts, text)
	}
	assertSnapshotUnchanged(t, "t=0 dry-run before observation", beforeInitial, snapshotDirBytes(t, intentsDir))

	// t=0 normal call persists scoped observation in intents/visibility.
	out, text, failed = callNamed(t, r0, "vpc_route_create", argsConfirmed)
	cut, _ = out["interrupted"].(map[string]any)
	wait, _ = cut["wait_seconds"].(float64)
	if !failed || out["status"] != "confirmation_required" || int(wait) != 60 || stringArg(cut, "retry_confirmation") != "" || api.posts != 0 {
		t.Fatalf("t=0 normal call: want wait_seconds=60 without token, posts=%d: %s", api.posts, text)
	}
	afterObserved := snapshotDirBytes(t, intentsDir)

	// Restart at +30s: --dry-run and normal mode must both report wait_seconds=30,
	// and --dry-run must leave intents/ (including intents/visibility) untouched.
	now = now.Add(30 * time.Second)
	dryOut30, dryText30, dryFailed30 := callNamedDryRun(t, newReg(root), "vpc_route_create", args)
	dryCut30, _ := dryOut30["interrupted"].(map[string]any)
	dryWait30, _ := dryCut30["wait_seconds"].(float64)
	if !dryFailed30 || dryOut30["status"] != "confirmation_required" || int(dryWait30) != 30 ||
		stringArg(dryCut30, "retry_confirmation") != "" || api.posts != 0 {
		t.Fatalf("+30s dry-run: want wait_seconds=30 without token, posts=%d: %s", api.posts, dryText30)
	}
	assertSnapshotUnchanged(t, "+30s dry-run", afterObserved, snapshotDirBytes(t, intentsDir))

	normOut30, normText30, normFailed30 := callNamed(t, newReg(root), "vpc_route_create", argsConfirmed)
	normCut30, _ := normOut30["interrupted"].(map[string]any)
	normWait30, _ := normCut30["wait_seconds"].(float64)
	if !normFailed30 || normOut30["status"] != "confirmation_required" || int(normWait30) != 30 ||
		stringArg(normCut30, "retry_confirmation") != "" || api.posts != 0 {
		t.Fatalf("+30s normal: want wait_seconds=30 without token, posts=%d: %s", api.posts, normText30)
	}
	if int(dryWait30) != int(normWait30) {
		t.Fatalf("+30s wait_seconds mismatch: dry-run=%d normal=%d", int(dryWait30), int(normWait30))
	}

	// Restart at +61s: visibility window elapsed in both --dry-run and normal mode;
	// --dry-run still leaves all files on disk untouched and sends 0 POSTs.
	now = now.Add(31 * time.Second)
	before61 := snapshotDirBytes(t, intentsDir)
	dryOut61, dryText61, dryFailed61 := callNamedDryRun(t, newReg(root), "vpc_route_create", args)
	dryCut61, _ := dryOut61["interrupted"].(map[string]any)
	if !dryFailed61 || dryOut61["status"] != "confirmation_required" || dryCut61["wait_seconds"] != nil ||
		dryOut61["preview"] == nil || api.posts != 0 {
		t.Fatalf("+61s dry-run: want preview without wait_seconds and 0 posts, posts=%d: %s", api.posts, dryText61)
	}
	assertSnapshotUnchanged(t, "+61s dry-run", before61, snapshotDirBytes(t, intentsDir))

	normOut61, normText61, normFailed61 := callNamed(t, newReg(root), "vpc_route_create", argsConfirmed)
	normCut61, _ := normOut61["interrupted"].(map[string]any)
	if !normFailed61 || normOut61["status"] != "confirmation_required" || normCut61["wait_seconds"] != nil ||
		stringArg(normCut61, "retry_confirmation") == "" || normOut61["preview"] == nil || api.posts != 0 {
		t.Fatalf("+61s normal: want preview + retry_confirmation without wait_seconds and 0 posts, posts=%d: %s", api.posts, normText61)
	}
}
