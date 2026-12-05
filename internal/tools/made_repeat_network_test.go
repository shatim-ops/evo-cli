// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
)

const receiptZone = "00000000-0000-4000-8000-0000000000a1"
const receiptOperationID = "00000000-0000-4000-8000-0000000000c1"

type networkOperationAPI struct {
	posts, polls int
	onPost       func()
}

func (a *networkOperationAPI) RoundTrip(req *http.Request) (*http.Response, error) {
	out := httptest.NewRecorder()
	switch path := req.URL.Path; {
	case req.Method == http.MethodPost:
		a.posts++
		if a.onPost != nil {
			a.onPost()
		}
		_ = json.NewEncoder(out).Encode(map[string]any{"id": receiptOperationID, "done": false})
	case strings.HasPrefix(path, "/v1/operations/") || strings.HasPrefix(path, "/v1/vpcs/operations/"):
		a.polls++
		if !strings.HasSuffix(path, "/"+receiptOperationID) {
			http.NotFound(out, req)
			break
		}
		_ = json.NewEncoder(out).Encode(map[string]any{"id": receiptOperationID, "done": true})
	case path == "/v1/publicZones":
		_ = json.NewEncoder(out).Encode(map[string]any{"zones": []map[string]any{{"id": receiptZone, "domain": "east.example.", "projectId": raProject}}})
	case path == "/v1/privateZones":
		_, _ = io.WriteString(out, `{"zones":[]}`)
	case path == "/v1/vpcs/"+faultVPC:
		_ = json.NewEncoder(out).Encode(map[string]any{"id": faultVPC, "projectId": raProject})
	case path == "/v1/publicRecordsSole":
		_, _ = io.WriteString(out, `{"records":[]}`)
	case strings.HasSuffix(path, "/routes/static"):
		_, _ = io.WriteString(out, `{"routes":[]}`)
	default:
		http.NotFound(out, req)
	}
	return out.Result(), nil
}

func TestNetworkCreateOperationReceiptSurvivesRestart(t *testing.T) {
	for _, tc := range []struct {
		tool, op, idField, change string
		value                     any
		args                      map[string]any
	}{
		{"dns_record_create", "dns_operation", "record_id", "ttl", 600,
			map[string]any{"zone_id": receiptZone, "type": "public", "name": "www", "record_type": "A", "value": "192.0.2.1"}},
		{"vpc_route_create", "vpc_operation", "route_id", "next_hop_vip_id", "00000000-0000-4000-8000-000000000002",
			map[string]any{"vpc_id": faultVPC, "subnet": "192.0.2.3/24", "next_hop_vip_id": "00000000-0000-4000-8000-000000000001"}},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			api := new(networkOperationAPI)
			reg := waitingRegistry(t, api)
			first := maps.Clone(tc.args)
			first["confirmed"] = true
			m, answer, failed := callNamed(t, reg, tc.tool, first)
			if failed || api.posts != 1 || m[tc.idField] != nil || m["operation_id"] != receiptOperationID || m["next_tool"] != tc.op {
				t.Fatalf("first create: %d posts, %s", api.posts, answer)
			}
			root, _ := reg.stateDir()
			fresh := waitingRegistry(t, api)
			fresh.SetStateDir(root)
			later := clock.Now().Add(madeMaxAge + time.Hour)
			originalNow := clock.Now
			clock.Now = func() time.Time { return later }
			t.Cleanup(func() { clock.Now = originalNow })
			again := maps.Clone(first)
			again[tc.change] = tc.value
			for _, confirmed := range []bool{false, true} {
				again["confirmed"] = confirmed
				m, answer, failed = callNamed(t, fresh, tc.tool, again)
				ref, _ := m["repeat_of"].(map[string]any)
				next, _ := m["next_args"].(map[string]any)
				if failed || ref["operation_id"] != receiptOperationID || ref["id"] != nil || m["next_tool"] != tc.op ||
					next["operation_id"] != receiptOperationID || api.posts != 1 || madeFiles(t, fresh) != 1 || api.polls == 0 {
					t.Fatalf("confirmed=%v: %d posts, %d polls: %s", confirmed, api.posts, api.polls, answer)
				}
			}
		})
	}
}

func TestNetworkCreateUnwritableReceiptKeepsSentIntent(t *testing.T) {
	api := new(networkOperationAPI)
	reg := waitingRegistry(t, api)
	policy := projectscope.New([]string{raProject})
	reg.SetProjectPolicy(policy)
	root, _ := reg.stateDir()
	api.onPost = func() {
		if err := os.WriteFile(MadeDir(root), []byte("blocked"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	args := map[string]any{"vpc_id": faultVPC, "subnet": "192.0.2.0/24", "next_hop_vip_id": "00000000-0000-4000-8000-000000000001", "confirmed": true}
	_, answer, failed := callNamed(t, reg, "vpc_route_create", args)
	if failed || api.posts != 1 {
		t.Fatalf("first create: %d posts, %s", api.posts, answer)
	}
	open := intent.Pending(intent.Dir(root))
	if len(open) != 1 || !open[0].Sent || !open[0].Ended || open[0].AcceptedOperation != receiptOperationID {
		t.Fatalf("accepted operation without a receipt lost its sent intent: %+v", open)
	}
	restarted := waitingRegistry(t, api)
	restarted.SetStateDir(root)
	restarted.SetProjectPolicy(policy)
	for _, repaired := range []bool{false, true} {
		if repaired {
			if err := os.Remove(MadeDir(root)); err != nil {
				t.Fatal(err)
			}
		}
		m, answer, failed := callNamed(t, restarted, "vpc_route_create", args)
		step, _ := m["next_args"].(map[string]any)
		if failed || api.posts != 1 || m["status"] != "waiting" || m["next_tool"] != "vpc_operation" || step["operation_id"] != receiptOperationID {
			t.Fatalf("replayed create after receipt failure: %d posts, %s", api.posts, answer)
		}
		if _, text, bad := callNamed(t, restarted, "vpc_operation", step); bad || api.polls == 0 {
			t.Fatalf("bound read of saved operation: %s", text)
		}
	}
}

func TestNetworkReceiptCleanupRequiresMatchingProjectAndParent(t *testing.T) {
	reg, root := noticeRegistry(t)
	dir := MadeDir(root)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	eng, err := reg.newEngine(map[string]any{"ProjectID": "a1"})
	if err != nil {
		t.Fatal(err)
	}
	target := "vpc_id=" + faultVPC
	const id = "shared-route"
	record := madeCall{Tool: "vpc_route_create", Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng), ProjectID: "a1",
		Target: target, Name: "192.0.2.0/24", ID: id, StartedAt: time.Unix(1, 0)}
	write := func(m madeCall) (string, []byte) {
		t.Helper()
		path := filepath.Join(dir, networkMadeKey(m))
		b, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, b, 0600); err != nil {
			t.Fatal(err)
		}
		return path, b
	}
	ours, _ := write(record)
	kept := map[string][]byte{}
	for _, change := range []func(*madeCall){
		func(m *madeCall) { m.ProjectID = "foreign" },
		func(m *madeCall) { m.ProjectID = "" },
		func(m *madeCall) { m.ProjectID = "a2" },
		func(m *madeCall) { m.Target = "vpc_id=another" },
		func(m *madeCall) { m.Tool = "pg_create" },
		func(m *madeCall) { m.Name = "10.0.0.0/8"; m.KeyFingerprint = "different-access-key" },
		func(m *madeCall) { m.Key = nil; m.Name = "198.51.100.0/24" },
	} {
		m := record
		change(&m)
		path, b := write(m)
		kept[path] = b
	}
	forgetMadeOf(root, "vpc_route_delete", map[string]any{"vpc_id": faultVPC, "route_id": id}, `{"status":"deleted"}`, reg.madeDeleteOwner(intent.Intent{Tool: "vpc_route_delete", ProjectID: "a1"}, eng))
	if _, err := os.Stat(ours); !os.IsNotExist(err) {
		t.Fatalf("own receipt after successful delete: %v", err)
	}
	for p, b := range kept {
		after, err := os.ReadFile(p)
		if err != nil || !bytes.Equal(b, after) {
			t.Fatalf("unrelated receipt changed: %s %v", p, err)
		}
	}
}

func TestAcceptedSNATReceiptGuardsItsNameAndZone(t *testing.T) {
	const id = "00000000-0000-4000-8000-0000000000e2"
	const other = "00000000-0000-4000-8000-0000000000a2"
	api := &natWaitAPI{readyOnPost: true}
	reg := waitingRegistry(t, api)
	first := map[string]any{"name": "evo-n", "availability_zone_id": receiptZone, "confirmed": true}
	m, answer, failed := callNamed(t, reg, "snat_create", first)
	if failed || api.posts != 1 || m["status"] != "created" {
		t.Fatalf("first create: %d posts, %s", api.posts, answer)
	}
	for _, tc := range []struct{ name, zone, listedID, listedZone string }{
		{"egress-two", receiptZone, "", ""},
		{"evo-n", other, "", ""},
		{"evo-n", receiptZone, other, receiptZone},
		{"evo-n", receiptZone, id, other},
	} {
		api.listed = tc.listedID != ""
		api.listedID, api.listedZone = tc.listedID, tc.listedZone
		args := map[string]any{"name": tc.name, "availability_zone_id": tc.zone, "confirmed": true}
		m, answer, failed = callNamed(t, reg, "snat_create", args)
		rep, _ := m["repeat_of"].(map[string]any)
		if failed || rep["id"] != id || m["existing_id"] != nil || madeFiles(t, reg) != 1 || api.posts != 1 {
			t.Fatalf("overlapping or unproved gateway %+v: %d posts, %s", tc, api.posts, answer)
		}
	}
	api.listedID, api.listedZone = id, receiptZone
	m, answer, failed = callNamed(t, reg, "snat_create", first)
	if !failed || m["existing_id"] != id || madeFiles(t, reg) != 0 || api.posts != 1 {
		t.Fatalf("listed: %d posts, %s", api.posts, answer)
	}
}

func TestBoundNetworkOperationReceiptAfterRestart(t *testing.T) {
	for _, changed := range []bool{false, true} {
		t.Run(map[bool]string{false: "saved operation", true: "modified operation"}[changed], func(t *testing.T) {
			api := new(networkOperationAPI)
			reg := waitingRegistry(t, api)
			policy := projectscope.New([]string{raProject})
			reg.SetProjectPolicy(policy)
			args := map[string]any{"vpc_id": faultVPC, "subnet": "192.0.2.0/24", "next_hop_vip_id": "00000000-0000-4000-8000-000000000001", "confirmed": true}
			m, answer, failed := callNamed(t, reg, "vpc_route_create", args)
			if failed || m["operation_id"] != receiptOperationID || api.posts != 1 {
				t.Fatalf("first create: %d posts, %s", api.posts, answer)
			}
			root, _ := reg.stateDir()
			fresh := waitingRegistry(t, api)
			fresh.SetStateDir(root)
			fresh.SetProjectPolicy(policy)
			const other = "another-operation"
			if changed {
				files, err := filepath.Glob(filepath.Join(MadeDir(root), "*.json"))
				if err != nil || len(files) != 1 {
					t.Fatal(files, err)
				}
				data, err := os.ReadFile(files[0])
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(files[0], bytes.ReplaceAll(data, []byte(receiptOperationID), []byte(other)), 0600); err != nil {
					t.Fatal(err)
				}
			}
			m, answer, failed = callNamed(t, fresh, "vpc_route_create", args)
			if api.posts != 1 {
				t.Fatalf("duplicate create: %s", answer)
			}
			if changed {
				if !failed || api.polls != 0 || strings.Contains(answer, other) || m["interrupted"] == nil {
					t.Fatalf("modified receipt used: %s", answer)
				}
			} else if failed || api.polls != 1 || m["next_tool"] != "vpc_operation" {
				t.Fatalf("accepted operation lost after restart: %d polls, %s", api.polls, answer)
			}
		})
	}
}

func TestNetworkReceiptsRequireTheOriginalAccessKey(t *testing.T) {
	api := &natWaitAPI{readyOnPost: true}
	root := t.TempDir()
	registry := func(key string) *Registry {
		r := waitingRegistry(t, api)
		r.SetStateDir(root)
		build := r.newEngine
		r.newEngine = func(over map[string]any) (*engine.Engine, error) {
			eng, err := build(over)
			if eng != nil {
				eng.Config.ServiceAccountID = "same-account"
				eng.Config.KeyID = key
			}
			return eng, err
		}
		return r
	}
	args := map[string]any{"name": "evo-n", "availability_zone_id": receiptZone, "confirmed": true}
	first := registry("first-key")
	if _, text, bad := callNamed(t, first, "snat_create", args); bad || api.posts != 1 {
		t.Fatalf("first create: %s", text)
	}
	files, err := filepath.Glob(filepath.Join(MadeDir(root), "*.json"))
	if err != nil || len(files) != 1 {
		t.Fatal(files, err)
	}
	before, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	other := registry("second-key")
	m, text, bad := callNamed(t, other, "snat_create", args)
	if !bad || m["interrupted"] == nil || m["repeat_of"] != nil || api.posts != 1 {
		t.Fatalf("another key read or repeated the create: %s", text)
	}
	eng, err := other.engineOfCall(args)
	if err != nil {
		t.Fatal(err)
	}
	rec := intent.Intent{Tool: "snat_create", Name: "evo-n", Target: "availability_zone_id=" + receiptZone, ProjectID: eng.Config.ProjectID, Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng)}
	if other.rememberMade(rec, `{"status":"created","nat_gateway":{"id":"other"}}`, eng) {
		t.Fatal("another key replaced the receipt")
	}
	after, err := os.ReadFile(files[0])
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("original receipt changed: %v", err)
	}
}

func TestDamagedGatewayReceiptStillGuardsBothSlots(t *testing.T) {
	api := &natWaitAPI{readyOnPost: true}
	reg := waitingRegistry(t, api)
	root, _ := reg.stateDir()
	create := func(name, zone string) (map[string]any, string, bool) {
		return callNamed(t, reg, "snat_create", map[string]any{"name": name, "availability_zone_id": zone, "confirmed": true})
	}
	if _, text, bad := create("evo-n", receiptZone); bad || api.posts != 1 {
		t.Fatalf("first create: %s", text)
	}
	files, err := filepath.Glob(filepath.Join(MadeDir(root), "*.json"))
	if err != nil || len(files) != 1 {
		t.Fatal(files, err)
	}
	const otherZone = "00000000-0000-4000-8000-0000000000a2"
	for _, data := range []string{"{", "{}"} {
		if err := os.WriteFile(files[0], []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		for _, c := range []struct{ name, zone string }{{"valid-other-name", receiptZone}, {"evo-n", otherZone}} {
			m, text, bad := create(c.name, c.zone)
			if !bad || m["interrupted"] == nil || api.posts != 1 {
				t.Fatalf("damaged receipt, overlapping gateway: %d posts, %s", api.posts, text)
			}
		}
	}
	if _, text, bad := create("independent", otherZone); bad || api.posts != 2 {
		t.Fatalf("independent create: %d posts, %s", api.posts, text)
	}
}
