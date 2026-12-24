// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// Release plan 1.7, P3: a delete preview says whether this folder's evo
// made what goes — provenance {created_by_evo: yes|no|unknown, note} — by
// the folder's state and the time the cloud made the resource. It is
// information, not a boundary (owner's decision 03.11): nothing else of
// the delete changes.

// provenanceOf reads the provenance of a preview answer.
func provenanceOf(t *testing.T, tool, text string) engine.Provenance {
	t.Helper()
	var m struct {
		Status     string             `json:"status"`
		Provenance *engine.Provenance `json:"provenance"`
	}
	if err := json.Unmarshal([]byte(text), &m); err != nil || m.Status != "confirmation_required" {
		t.Fatalf("%s: want a preview: %s", tool, text)
	}
	if m.Provenance == nil || m.Provenance.Note == "" {
		t.Fatalf("%s: the preview has no provenance with a note: %s", tool, text)
	}
	return *m.Provenance
}

// provenanceCloud is sgCloud whose VM is read by its id, with no floating
// IPs in the project.
type provenanceCloud struct{ sgCloud }

func (c *provenanceCloud) GetVM(_ context.Context, id string) (*provision.VM, error) {
	if c.vm != nil && c.vm.ID == id {
		return c.vm, nil
	}
	return nil, clerrors.New(clerrors.CodeVMNotFound, "resource not found", "")
}
func (*provenanceCloud) ListFloatingIPs(context.Context, string) ([]*provision.FloatingIP, error) {
	return nil, nil
}

func TestProvenance_DestroyPreviews(t *testing.T) {
	recorded := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	vm := &provision.VM{ID: "0000a1a1-0000-4000-8000-000000000001", Name: "web", Status: "running",
		CreatedAt: recorded.Add(-time.Minute)}
	own := state.DeploymentRecord{ID: "dep-1", VMID: vm.ID, VMName: vm.Name, ProjectID: "00000000-0000-0000-0000-000000000001",
		Status: "running", CreatedAt: recorded}

	t.Run("targeted, recorded own VM: yes", func(t *testing.T) {
		r, dir := provenanceRegistry(t, &provenanceCloud{sgCloud{vm: vm}})
		writeRecords(t, dir, own)
		text, _ := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vm.ID})
		if p := provenanceOf(t, "destroy vm_id", text); p.CreatedByEvo != engine.ProvenanceYes || !strings.Contains(p.Note, "dep-1") {
			t.Errorf("a recorded own VM: %+v", p)
		}
	})
	t.Run("no target, recorded own VM: yes", func(t *testing.T) {
		r, dir := provenanceRegistry(t, &provenanceCloud{sgCloud{vm: vm}})
		writeRecords(t, dir, own)
		text, _ := r.handlers["destroy"](context.Background(), map[string]any{})
		if p := provenanceOf(t, "destroy", text); p.CreatedByEvo != engine.ProvenanceYes {
			t.Errorf("the recorded deployment: %+v", p)
		}
	})
	t.Run("targeted, a VM this folder does not record: unknown", func(t *testing.T) {
		r, _ := provenanceRegistry(t, &provenanceCloud{sgCloud{vm: vm}})
		text, _ := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vm.ID})
		if p := provenanceOf(t, "destroy vm_id", text); p.CreatedByEvo != engine.ProvenanceUnknown || !strings.Contains(p.Note, "another folder") {
			t.Errorf("an unrecorded VM: %+v", p)
		}
	})
	t.Run("targeted, the state cannot be read: unknown with the class, the preview stays", func(t *testing.T) {
		cloud := &provenanceCloud{sgCloud{vm: vm}}
		r, dir := provenanceRegistry(t, cloud)
		if err := os.MkdirAll(filepath.Dir(state.DefaultPath(dir)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(state.DefaultPath(dir), []byte("{not json"), 0o600); err != nil {
			t.Fatal(err)
		}
		text, _ := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vm.ID})
		if p := provenanceOf(t, "destroy vm_id", text); p.CreatedByEvo != engine.ProvenanceUnknown || !strings.Contains(p.Note, clerrors.CodeStateCorrupted) {
			t.Errorf("an unread state: %+v", p)
		}

		text, isErr := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vm.ID, "confirmed": true})
		if !isErr || !strings.Contains(text, clerrors.CodeStateCorrupted) {
			t.Fatalf("confirmed call with unreadable state: %s", text)
		}
		r.SetProjectBound()
		text, isErr = r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vm.ID})
		if !isErr || !strings.Contains(text, clerrors.CodeNotFound) || strings.Contains(text, clerrors.CodeStateCorrupted) {
			t.Fatalf("bound call revealed the unreadable state: %s", text)
		}
		body, err := os.ReadFile(state.DefaultPath(dir))
		if err != nil || string(body) != "{not json" || cloud.vmDeletes != 0 || len(cloud.deleted) != 0 {
			t.Fatalf("state changed or cloud write: %q %v, vm deletes=%d, rules=%v", body, err, cloud.vmDeletes, cloud.deleted)
		}
	})
}

// failingVMCloud is provenanceCloud whose GET of a VM fails with err.
type failingVMCloud struct {
	provenanceCloud
	err error
}

func (c *failingVMCloud) GetVM(context.Context, string) (*provision.VM, error) { return nil, c.err }

// The time of the recorded VM comes from the read D73 already makes before
// destroy's question (no read of its own). A read it lets pass — a key the
// cloud refuses — leaves the preview as it was, with unknown and the class
// in the note; a 503 stays D73's refusal before the question, unchanged.
func TestProvenance_DestroyWhenTheVMsTimeIsUnread(t *testing.T) {
	recorded := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	vm := &provision.VM{ID: "0000a1a1-0000-4000-8000-000000000001", Name: "web", Status: "running"}
	rec := state.DeploymentRecord{ID: "dep-1", VMID: vm.ID, VMName: vm.Name, ProjectID: "00000000-0000-0000-0000-000000000001",
		Status: "running", CreatedAt: recorded}

	r, dir := provenanceRegistry(t, &failingVMCloud{provenanceCloud{sgCloud{vm: vm}}, clerrors.New(clerrors.CodeAuthFailed, "key refused", "")})
	writeRecords(t, dir, rec)
	text, _ := r.handlers["destroy"](context.Background(), map[string]any{})
	if p := provenanceOf(t, "destroy", text); p.CreatedByEvo != engine.ProvenanceUnknown || !strings.Contains(p.Note, clerrors.CodeAuthFailed) {
		t.Errorf("the VM's time refused for the key: %+v", p)
	}
	var m map[string]any
	_ = json.Unmarshal([]byte(text), &m)
	if res, _ := m["resources"].([]any); len(res) == 0 {
		t.Errorf("the preview lost its resources: %s", text)
	}

	r, dir = provenanceRegistry(t, &failingVMCloud{provenanceCloud{sgCloud{vm: vm}}, clerrors.New(clerrors.CodeAPIError, "API 503", "")})
	writeRecords(t, dir, rec)
	text, isErr := r.handlers["destroy"](context.Background(), map[string]any{})
	if !isErr || strings.Contains(text, "confirmation_required") || strings.Contains(text, "provenance") {
		t.Errorf("a 503 on D73's read: want its refusal before the question, as before: %s", text)
	}
}

// provenanceRegistry is sgRegistry on any cloud.
func provenanceRegistry(t *testing.T, cloud provision.CloudAPI) (*Registry, string) {
	t.Helper()
	dir := t.TempDir()
	r := New(func(map[string]any) (*engine.Engine, error) {
		var buf bytes.Buffer
		return &engine.Engine{
			Config:   config.Config{ProjectID: "00000000-0000-0000-0000-000000000001", KeyID: "k", Secret: "s"},
			Auth:     staticToken{},
			Cloud:    cloud,
			Printer:  output.NewWithWriter(&buf, output.ModeText, false),
			StateDir: dir,
		}, nil
	})
	r.SetStateDir(dir)
	return r, dir
}

// fipCloud has one available floating IP of any id asked for.
type fipCloud struct{ provision.CloudAPI }

func (*fipCloud) SetToken(string) {}

// The list of the project, which the preview reads for the project of the
// floating IP (namedProject): empty, the tests here read the provenance.
func (*fipCloud) ListFloatingIPs(context.Context, string) ([]*provision.FloatingIP, error) {
	return nil, nil
}
func (*fipCloud) GetFloatingIP(_ context.Context, id string) (*provision.FloatingIP, error) {
	return &provision.FloatingIP{ID: id, IPAddress: "203.0.113.5", State: "available"}, nil
}

// release_floating_ip of the floating IP the folder's record names: yes;
// of another: unknown (the cloud gives no time of a floating IP, so a
// recorded one is taken as own, as AdoptedVM takes a VM without a time).
func TestProvenance_ReleaseFloatingIP(t *testing.T) {
	fip := "0000f1f1-0000-4000-8000-000000000001"
	r, dir := provenanceRegistry(t, &fipCloud{})
	writeRecords(t, dir, state.DeploymentRecord{ID: "dep-1", VMID: "0000a1a1-0000-4000-8000-000000000001", FloatingIPID: fip,
		Status: "running", CreatedAt: time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)})
	_, text, _ := callNamed(t, r, "release_floating_ip", map[string]any{"id": fip})
	if p := provenanceOf(t, "release_floating_ip", text); p.CreatedByEvo != engine.ProvenanceYes {
		t.Errorf("the recorded floating IP: %+v", p)
	}
	_, text, _ = callNamed(t, r, "release_floating_ip", map[string]any{"id": "00000000-0000-4000-8000-0000000000f2"})
	if p := provenanceOf(t, "release_floating_ip", text); p.CreatedByEvo != engine.ProvenanceUnknown {
		t.Errorf("a floating IP no record names: %+v", p)
	}
}

// A card with no verified owner cannot establish creation.
func TestProvenance_DeletePlanIsUnknown(t *testing.T) {
	r := newTestServer(t)
	id := "00000000-0000-4000-8000-0000000000e1"
	p := r.deletePlan("pg_delete", "pg_delete deletes %s.", "pg_delete удаляет %s.", id,
		func() (map[string]any, error) {
			return map[string]any{"id": id, "name": "pg-1", "status": "RUNNING"}, nil
		},
		func(context.Context) (string, bool) { return "{}", false })
	if p.Execute == nil {
		t.Fatalf("a running cluster: want a question: %v", p.Preview)
	}
	b, _ := json.Marshal(p.Preview)
	var m struct {
		Provenance *engine.Provenance `json:"provenance"`
	}
	_ = json.Unmarshal(b, &m)
	if m.Provenance == nil || m.Provenance.CreatedByEvo != engine.ProvenanceUnknown || !strings.Contains(m.Provenance.Note, "this folder's journal") {
		t.Errorf("pg_delete: %s", b)
	}
}

// The rule itself, at the one point: no — recorded, but older than the
// record (an adoption, D73; destroy refuses it before any preview, so the
// function answers it); yes when a time is missing, as AdoptedVM.
func TestProvenanceOf_TheRule(t *testing.T) {
	recorded := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	id := "0000a1a1-0000-4000-8000-000000000001"
	sf := &state.File{Deployments: []state.DeploymentRecord{{ID: "dep-1", VMID: id, FloatingIPID: "fip-1", CreatedAt: recorded}}}
	for _, c := range []struct {
		name, kind, id string
		made           time.Time
		madeErr        error
		sf             *state.File
		readErr        error
		want           string
	}{
		{"made with the record", engine.ProvenanceVM, id, recorded.Add(-time.Minute), nil, sf, nil, engine.ProvenanceYes},
		{"made a day before the record", engine.ProvenanceVM, id, recorded.Add(-24 * time.Hour), nil, sf, nil, engine.ProvenanceNo},
		{"no time from the cloud", engine.ProvenanceVM, id, time.Time{}, nil, sf, nil, engine.ProvenanceYes},
		{"no time on the record", engine.ProvenanceVM, id, recorded.Add(-24 * time.Hour), nil,
			&state.File{Deployments: []state.DeploymentRecord{{ID: "dep-1", VMID: id}}}, nil, engine.ProvenanceYes},
		{"the floating IP of the record", engine.ProvenanceFloatingIP, "fip-1", time.Time{}, nil, sf, nil, engine.ProvenanceYes},
		{"the VM's id is not a floating IP's", engine.ProvenanceFloatingIP, id, time.Time{}, nil, sf, nil, engine.ProvenanceUnknown},
		{"not recorded", engine.ProvenanceVM, "0000a1a1-0000-4000-8000-000000000002", time.Time{}, nil, sf, nil, engine.ProvenanceUnknown},
		{"no state", engine.ProvenanceVM, id, time.Time{}, nil, nil, nil, engine.ProvenanceUnknown},
		{"unread state", engine.ProvenanceVM, id, time.Time{}, nil, nil, clerrors.New(clerrors.CodeStateCorrupted, "bad", ""), engine.ProvenanceUnknown},
		{"a kind the state does not record", "PostgreSQL cluster", id, time.Time{}, nil, sf, nil, engine.ProvenanceUnknown},
		{"the cloud's time could not be read", engine.ProvenanceVM, id, time.Time{}, clerrors.New(clerrors.CodeAuthFailed, "no", ""), sf, nil, engine.ProvenanceUnknown},
		{"the cloud's time could not be read, not recorded", engine.ProvenanceVM, "0000a1a1-0000-4000-8000-000000000002", time.Time{}, clerrors.New(clerrors.CodeAuthFailed, "no", ""), sf, nil, engine.ProvenanceUnknown},
	} {
		if got := engine.ProvenanceOf(c.kind, c.id, c.made, c.madeErr, c.sf, c.readErr); got.CreatedByEvo != c.want || got.Note == "" {
			t.Errorf("%s: %+v, want %s", c.name, got, c.want)
		}
	}
}

func TestJournalProvenanceDeletePreview(t *testing.T) {
	for _, c := range []struct{ name, create, project, answer, want string }{
		{"PostgreSQL create receipt", "pg_create", ownProject, `{"status":"creating","operation_id":"op","cluster_id":"ID"}`, "yes"},
		{"Redis create receipt", "redis_create", ownProject, `{"status":"creating","operation_id":"op","cluster_id":"ID"}`, "yes"},
		{"subnet create receipt", "subnet_create", ownProject, `{"status":"created","subnet_id":"ID","subnet":{"id":"ID"}}`, "yes"},
		{"subnet found after lost response", "subnet_create", ownProject, `{"status":"creating","subnet_id":"ID","warning":"lost"}`, "unknown"},
		{"Redis found after lost response", "redis_create", ownProject, `{"status":"creating","cluster_id":"ID","warning":"lost"}`, "unknown"},
		{"another project", "redis_create", ownForeign, `{"status":"creating","operation_id":"op","cluster_id":"ID"}`, "unknown"},
		{"same name other id", "redis_create", ownProject, `{"status":"creating","operation_id":"op","cluster_id":"other-id"}`, "unknown"},
		{"found", "redis_create", ownProject, `{"status":"already_exists","cluster_id":"ID","operation_id":"op"}`, "unknown"},
		{"unknown", "redis_create", ownProject, `{"status":"error","reason":"API_ERROR","cluster_id":"ID","operation_id":"op"}`, "unknown"},
		{"old subnet line without receipt", "subnet_create", ownProject, `{"status":"created","subnet_id":"ID"}`, "unknown"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := &ownerFake{forbidDelete: true}
			r := ownerRegistry(t, f, false, ownProject)
			root, _ := r.stateDir()
			dir := intent.Dir(root)
			in, err := intent.Open(dir, intent.Intent{Tool: c.create, ProjectID: c.project, Surface: "cli", Name: "res-a1"})
			if err != nil {
				t.Fatal(err)
			}
			out := historyOutcome(c.create, nil, strings.ReplaceAll(c.answer, "ID", resMine))
			intent.Close(in, out)
			hdir := history.DirOf(dir)
			before, err := history.ReadAll(hdir, nil)
			if err != nil || len(before.Lines) != 1 {
				t.Fatalf("journal: %+v %v", before, err)
			}
			if c.create == "pg_create" {
				line := before.Lines[0]
				if line.Outcome != history.Created || line.OperationID != "op" || line.ResourceID != resMine || line.ProjectID != ownProject {
					t.Fatalf("missing PostgreSQL creation receipt: %+v", line)
				}
			}
			del := decls[c.create].Created.delete
			m, text, _ := callNamed(t, r, del, map[string]any{decls[del].Delete.arg: resMine})
			prov, _ := m["provenance"].(map[string]any)
			if m["status"] != "confirmation_required" || prov["created_by_evo"] != c.want {
				t.Fatalf("want %s: %s", c.want, text)
			}
			after, err := history.ReadAll(hdir, nil)
			if err != nil || !reflect.DeepEqual(before.Lines, after.Lines) {
				t.Fatalf("preview changed journal: %+v %v", after, err)
			}
			for _, req := range f.log() {
				if !strings.HasPrefix(req, "GET ") {
					t.Fatalf("preview sent %s", req)
				}
			}
			if c.want == "yes" {
				_, response, failed := callNamed(t, r, del, map[string]any{decls[del].Delete.arg: resMine, "confirmed": true})
				if !failed || !strings.Contains(response, "permission denied") {
					t.Fatalf("expected IAM refusal: %s", response)
				}
			}
		})
	}
}

func TestJournalProvenanceAfterCLICreate(t *testing.T) {
	for _, c := range []struct {
		tool string
		args map[string]any
	}{
		{"pg_create", map[string]any{"name": "pg-test", "cpu": 2, "ram": 4, "confirmed": true}},
		{"kafka_create", map[string]any{"name": "kafka-test", "cpu": 2, "ram": 4, "confirmed": true}},
		{"k8s_create", map[string]any{"name": "k8s-test", "zone": "ru.AZ-1", "cluster_sa_id": faultClusterSA, "confirmed": true}},
		{"k8s_add_nodepool", map[string]any{"cluster_id": faultK8sCluster, "name": "test-pool", "confirmed": true}},
		{"ar_create", map[string]any{"name": "test-registry", "confirmed": true}},
		{"vpc_create", map[string]any{"name": "test-vpc", "confirmed": true}},
		{"lb_create", map[string]any{"name": "test-lb", "target_group_id": faultTG, "port": 80, "zone": "ru.AZ-1", "confirmed": true}},
		{"tg_create", map[string]any{"name": "test-tg", "targets": []any{map[string]any{"id": faultTargetVM, "interface_id": faultNIC}}, "confirmed": true}},
		{"redis_create", map[string]any{"name": "cache", "cpu": 2, "ram": 4, "confirmed": true}},
		{"subnet_create", map[string]any{"name": "web", "cidr": "10.10.0.0/24", "zone": "ru.AZ-1", "vpc_id": faultVPC, "confirmed": true}},
	} {
		t.Run(c.tool, func(t *testing.T) {
			world := &faultAPI{made: []faultResource{{host: "vpc.api.cloud.ru", path: "/v1/vpcs", ID: faultVPC, Name: "net", before: true}}}
			r := faultAPIRegistry(t, world)
			if c.tool == "k8s_add_nodepool" {
				// A pool inherits its project from the cluster at creation.
				httpretry.DefaultBase = roundTripFunc(func(req *http.Request) (*http.Response, error) {
					if req.Method == http.MethodGet && req.URL.Path == "/v3/clusters/"+faultK8sCluster {
						return (&contractRT{kind: "200", body: `{"id":"` + faultK8sCluster + `","projectId":"` + dbaasProject + `","controlPlane":{"zones":["mk-az1"]}}`}).RoundTrip(req)
					}
					return world.RoundTrip(req)
				})
			}
			create, _ := r.Lookup(c.tool)
			answer, failed := create.Handler(WithCaller(context.Background(), &Caller{Yes: true}), c.args)
			var result map[string]any
			if failed || json.Unmarshal([]byte(answer), &result) != nil {
				t.Fatal(answer)
			}
			id := createdID(c.tool, result)
			del := decls[c.tool].Created.delete
			args := map[string]any{decls[del].Delete.arg: id}
			// Supply the project and cluster omitted by the generic fixture.
			// Keep the original responses for project-scoped and list-scoped APIs.
			if targets := targetArgs(del); len(targets) != 0 && !targets[0].kind.projectFromList {
				httpretry.DefaultBase = &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
					if req.Method != http.MethodGet {
						t.Fatalf("preview sent %s", req.Method)
					}
					card := map[string]any{"id": id, "project_id": dbaasProject, "status": "READY"}
					switch req.URL.Path {
					case "/v3/nodePools/" + id:
						card = map[string]any{"id": id, "clusterId": faultK8sCluster, "status": poolRunning}
					case "/v3/clusters/" + faultK8sCluster:
						card["id"] = faultK8sCluster
					case "/v3/nodePools":
						card = map[string]any{"nodePools": []any{}}
					}
					return json.NewEncoder(w).Encode(card) == nil
				}}
			}
			before := len(world.callLog())
			m, text, _ := callNamed(t, r, del, args)
			prov, _ := m["provenance"].(map[string]any)
			if id == "" || m["status"] != "confirmation_required" || prov["created_by_evo"] != "yes" {
				t.Fatalf("create: %s; preview: %s", answer, text)
			}
			for _, request := range world.callLog()[before:] {
				if !strings.HasPrefix(request, "GET ") {
					t.Fatalf("preview sent %s", request)
				}
			}
		})
	}
}

func TestJournalProvenanceRejectsUnrelatedReceipts(t *testing.T) {
	for _, tc := range []struct {
		name  string
		alter func(*history.Line)
	}{
		{"another folder", func(l *history.Line) { l.StateDir += "-other" }},
		{"folder not recorded", func(l *history.Line) { l.StateDir = "" }},
		{"different kind", func(l *history.Line) { l.Kind = resourceKind("redis_create") }},
		{"different create", func(l *history.Line) { l.Tool = "redis_create" }},
		{"found", func(l *history.Line) { l.Outcome = history.Found }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := ownerRegistry(t, &ownerFake{}, false, ownProject)
			root, _ := r.stateDir()
			line := history.Line{Time: "2026-11-17T10:00:00Z", Tool: "subnet_create", Kind: resourceKind("subnet_create"), IntentID: "a000000000000001", StateDir: root, ProjectID: ownProject, ResourceID: resMine, Outcome: history.Created, CreateReceipt: true}
			tc.alter(&line)
			if err := history.Append(history.DirOf(intent.Dir(root)), line); err != nil {
				t.Fatal(err)
			}
			if p := r.journalProvenance("subnet_delete", journalTarget{project: ownProject, id: resMine}); p.CreatedByEvo != "unknown" {
				t.Fatalf("unexpected provenance: %+v", p)
			}
		})
	}
}

// Exercise every deletePlan preview through the public handler. A synthetic
// complete receipt also tests the rule for services whose synchronous create
// currently returns no operation ID.
func TestProvenance_DeleteJournal(t *testing.T) {
	for _, create := range []string{
		"pg_create", "kafka_create", "vpc_create", "k8s_create", "k8s_add_nodepool",
		"tg_create", "lb_create", "ar_create", "backup_create", "snat_create", "sg_rule_create", "redis_create",
	} {
		del := decls[create].Created.delete
		t.Run(del, func(t *testing.T) {
			for _, tc := range []struct {
				name  string
				alter func(*history.Line)
			}{
				{"complete", nil},
				{"lostCreate", func(l *history.Line) { l.OperationID = "" }},
				{"blank operation", func(l *history.Line) { l.OperationID = "  " }},
				{"found", func(l *history.Line) { l.Outcome = history.Found }},
				{"another project", func(l *history.Line) { l.ProjectID = ownForeign }},
				{"another resource", func(l *history.Line) { l.ResourceID = resOther }},
				{"another folder", func(l *history.Line) { l.StateDir += "-other" }},
				{"another kind", func(l *history.Line) { l.Kind = "disk" }},
				{"another create", func(l *history.Line) { l.Tool = "disk_create" }},
				{"another parent", func(l *history.Line) {
					if l.Target != "" {
						l.Target = "cluster_id=" + resOther
					} else {
						l.Parent = "security_group=" + sgOtherGroup
					}
				}},
				{"deleted", nil},
				{"corrupt line", nil},
				{"read error", nil},
			} {
				t.Run(tc.name, func(t *testing.T) {
					f := &ownerFake{forbidDelete: true}
					var r *Registry
					var sg *sgWorld
					id, project := resMine, ownProject
					args := map[string]any{"confirmed": false}
					if del == "sg_rule_delete" {
						sg = newSGWorld()
						r, _ = sgRuleRegistry(t, sg)
						id, project = sgRuleWeb, faultProject
						args["security_group"] = sgZoneGroup
					} else {
						r = ownerRegistry(t, f, false, project)
					}
					args[decls[del].Delete.arg] = id
					root := r.StateDir()
					dir := history.DirOf(intent.Dir(root))
					line := history.Line{
						Time: "2026-11-17T10:00:00Z", Tool: create, Kind: resourceKind(create),
						IntentID: "a000000000000001", StateDir: root, ProjectID: project,
						ResourceID: id, Outcome: history.Created, OperationID: "private-operation",
					}
					switch create {
					case "sg_rule_create":
						line.Parent = "security_group=" + sgZoneGroup
					case "k8s_add_nodepool":
						line.Target = "cluster_id=" + resMine
					}
					if tc.alter != nil {
						tc.alter(&line)
					}
					if tc.name == "read error" {
						if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
							t.Fatal(err)
						}
						if err := os.WriteFile(dir, []byte("unreadable"), 0600); err != nil {
							t.Fatal(err)
						}
					} else if err := history.Append(dir, line); err != nil {
						t.Fatal(err)
					}
					switch tc.name {
					case "deleted":
						line.Tool, line.IntentID, line.Outcome = del, "a000000000000002", history.Deleted
						if err := history.Append(dir, line); err != nil {
							t.Fatal(err)
						}
					case "corrupt line":
						if err := os.WriteFile(filepath.Join(dir, "2026-11-18.jsonl"), []byte("{broken\n"), 0600); err != nil {
							t.Fatal(err)
						}
					}
					before, err := history.ReadAll(dir, r.historyCheck)
					if (err != nil) != (tc.name == "read error") || (before.Skipped != 0) != (tc.name == "corrupt line") {
						t.Fatalf("unexpected journal: %+v %v", before, err)
					}
					_, text, _ := callNamed(t, r, del, args)
					want := engine.ProvenanceUnknown
					if tc.name == "complete" {
						want = engine.ProvenanceYes
					}
					if p := provenanceOf(t, del, text); p.CreatedByEvo != want || !strings.Contains(p.Note, "this folder's journal") {
						t.Fatalf("want %s: %s", want, text)
					}
					for _, private := range []string{root, ownForeign, "private-operation", "{broken"} {
						if strings.Contains(text, private) {
							t.Fatalf("journal data disclosed: %s", text)
						}
					}
					for _, req := range f.log() {
						if !strings.HasPrefix(req, "GET ") {
							t.Fatalf("preview sent %s", req)
						}
					}
					if sg != nil && sg.deleted() != 0 {
						t.Fatal("preview deleted a rule")
					}
					after, readErr := history.ReadAll(dir, r.historyCheck)
					if (err != nil) != (readErr != nil) || !reflect.DeepEqual(before, after) {
						t.Fatal("preview changed the journal")
					}
				})
			}
		})
	}
}

func TestProvenance_PreviewCard(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(map[string]any)
	}{
		{"missing ID", func(m map[string]any) { delete(m, "id") }},
		{"different ID", func(m map[string]any) { m["id"] = resOther }},
		{"conflicting project", func(m map[string]any) { m["projectId"] = ownForeign }},
		{"missing project", func(m map[string]any) { delete(m, "project_id"); delete(m, "projectId") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := ownerRegistry(t, &ownerFake{}, false, ownProject)
			line := history.Line{Time: "2026-11-17T10:00:00Z", Tool: "pg_create", Kind: resourceKind("pg_create"), IntentID: "a000000000000001", StateDir: r.StateDir(), ProjectID: ownProject, ResourceID: resMine, Outcome: history.Created, OperationID: "op"}
			if err := history.Append(history.DirOf(intent.Dir(r.StateDir())), line); err != nil {
				t.Fatal(err)
			}
			first := true
			httpretry.DefaultBase = &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
				if req.Method != http.MethodGet {
					t.Fatalf("preview sent %s", req.Method)
				}
				card := ownerObject(resMine)
				if first {
					tc.change(card)
					first = false
				}
				return json.NewEncoder(w).Encode(card) == nil
			}}
			_, text, _ := callNamed(t, r, "pg_delete", map[string]any{"cluster_id": resMine, "confirmed": false})
			if p := provenanceOf(t, "pg_delete", text); p.CreatedByEvo != engine.ProvenanceUnknown {
				t.Fatal(text)
			}
		})
	}
}

func TestProvenance_ARDeleteProjectQuery(t *testing.T) {
	for _, mode := range []string{"bound", "unbound"} {
		for _, tc := range []struct {
			name, journalProject string
			conflict             map[string]any
		}{
			{"complete receipt", ownProject, nil},
			{"no receipt", "", nil},
			{"foreign receipt", ownForeign, nil},
			{"foreign projectId", ownProject, map[string]any{"projectId": ownForeign}},
			{"foreign project_id", ownProject, map[string]any{"project_id": ownForeign}},
			{"conflicting projects", ownProject, map[string]any{"project_id": ownProject, "projectId": ownForeign}},
			{"different registry", ownProject, map[string]any{"id": resOther}},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				bound := mode == "bound"
				r := ownerRegistry(t, &ownerFake{}, bound, ownProject)
				if tc.journalProject != "" {
					err := journalLine(r.StateDir(), history.Line{
						Time: "2026-11-17T10:00:00Z", Tool: "ar_create", Kind: resourceKind("ar_create"),
						IntentID: "a000000000000001", StateDir: r.StateDir(), ProjectID: tc.journalProject,
						ResourceID: resMine, Outcome: history.Created, OperationID: "op",
					})
					if err != nil {
						t.Fatal(err)
					}
				}
				api := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
					if req.Method != http.MethodGet || req.URL.Path != "/v1/registries/"+resMine || req.URL.Query().Get("projectId") != ownProject {
						t.Fatalf("unexpected preview request: %s %s", req.Method, req.URL)
					}
					card := map[string]any{"id": resMine, "name": "registry-test", "status": "ACTIVE"}
					for key, value := range tc.conflict {
						card[key] = value
					}
					return json.NewEncoder(w).Encode(card) == nil
				}}
				httpretry.DefaultBase = api
				m, text, failed := callNamed(t, r, "ar_delete", map[string]any{"id": resMine, "confirmed": false})
				if api.count() != 1 || strings.Contains(text, ownForeign) || strings.Contains(text, resOther) {
					t.Fatalf("unexpected requests or disclosed identity: %d, %s", api.count(), text)
				}
				if bound && tc.conflict != nil {
					if !failed || m["reason"] != clerrors.CodeNotFound || m["provenance"] != nil || strings.Contains(text, "registry-test") {
						t.Fatalf("expected a masked refusal: %s", text)
					}
					return
				}
				want := engine.ProvenanceUnknown
				if tc.conflict == nil && tc.journalProject == ownProject {
					want = engine.ProvenanceYes
				}
				if p := provenanceOf(t, "ar_delete", text); p.CreatedByEvo != want {
					t.Fatalf("want %s: %s", want, text)
				}
			})
		}
	}
}

func TestProvenance_ProjectBound(t *testing.T) {
	for _, del := range []string{"pg_delete", "kafka_delete", "vpc_delete", "k8s_delete", "k8s_nodepool_delete", "tg_delete", "lb_delete", "ar_delete", "backup_delete", "snat_delete"} {
		t.Run(del, func(t *testing.T) {
			f := &ownerFake{}
			r := ownerRegistry(t, f, true, ownProject)
			m, text, failed := callNamed(t, r, del, map[string]any{decls[del].Delete.arg: resForeign, "confirmed": false})
			if !failed || m["reason"] != clerrors.CodeNotFound || m["provenance"] != nil || strings.Contains(text, ownForeign) || strings.Contains(text, "res-b1") {
				t.Fatalf("foreign target: %s", text)
			}
			for _, req := range f.log() {
				if !strings.HasPrefix(req, "GET ") {
					t.Fatalf("preview sent %s", req)
				}
			}
		})
	}
}
