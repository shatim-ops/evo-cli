// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"encoding/json"
	stderrors "errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// Fictitious projects and resources of the --allow-project tests (REL12-3):
// the server works in ownProject; ownOther is allowed too; ownForeign is
// not. Every service of the fake holds one resource of each, with the
// same id in every service.
const (
	ownProject = "00000000-0000-4000-8000-0000000000aa"
	ownOther   = "00000000-0000-4000-8000-0000000000ac"
	ownForeign = "00000000-0000-4000-8000-0000000000bb"
	resMine    = "00000000-0000-4000-8000-00000000f0a1"
	resOther   = "00000000-0000-4000-8000-00000000f0c1"
	resForeign = "00000000-0000-4000-8000-00000000f0b1"
	// resGone is in no project: GET by its id is a 404.
	resGone = "00000000-0000-4000-8000-00000000f0d1"
)

// idLike reports an argument that names a resource by id: *_id, *_ids,
// id, and the arguments that take a resource's id or name.
func idLike(arg string) bool {
	switch arg {
	case "id", "vm", "fip", "image", "security_group", "targets", "attach_to":
		return true
	}
	return strings.HasSuffix(arg, "_id") || strings.HasSuffix(arg, "_ids")
}

// Every argument that names a resource by id is declared in Decl.IDArgs: with
// the kind a project-bound registry checks, or with the reason it needs
// none. A new tool (or argument) without a declaration fails here, so the
// check of --allow-project cannot be forgotten (REL12-3).
func TestProjectBound_IDArgsDeclared(t *testing.T) {
	r := New(nil)
	for _, tl := range r.Tools() {
		props, _ := tl.InputSchema["properties"].(map[string]any)
		declared := map[string]bool{}
		for _, a := range tl.Decl.IDArgs {
			if declared[a.name] {
				t.Errorf("%s: %s declared twice", tl.Name, a.name)
			}
			declared[a.name] = true
			if _, ok := props[a.name]; !ok {
				t.Errorf("%s: declared argument %s is not in the schema", tl.Name, a.name)
			}
			if (a.kind == nil) == (a.why == "") {
				t.Errorf("%s.%s: needs exactly one of a kind to check or a reason", tl.Name, a.name)
			}
			if a.kind != nil && a.kind != kindOperation {
				if _, ok := r.Lookup(a.kind.listTool); !ok {
					t.Errorf("%s.%s: the list tool %q of %s is not a tool", tl.Name, a.name, a.kind.listTool, a.kind.what)
				}
			}
			if a.listTool != "" {
				if _, ok := r.Lookup(a.listTool); !ok {
					t.Errorf("%s.%s: the list tool %q is not a tool", tl.Name, a.name, a.listTool)
				}
			}
		}
		for p := range props {
			if idLike(p) && !declared[p] {
				t.Errorf("%s takes %s, which names a resource: declare it in Decl.IDArgs (a kind to check, or why none is needed)", tl.Name, p)
			}
		}
		if strings.HasSuffix(tl.Name, "_operation") {
			ok := false
			for _, a := range tl.Decl.IDArgs {
				ok = ok || a.name == "operation_id" && a.kind == kindOperation
			}
			if !ok {
				t.Errorf("%s: operation_id must be checked as an operation", tl.Name)
			}
		}
	}
	for name := range allIDArgs() {
		if _, ok := r.Lookup(name); !ok {
			t.Errorf("Decl.IDArgs names %s, which is not a tool", name)
		}
	}
}

// ownerFake is every Cloud.ru API the checks and the handlers read: a
// resource by id names its project (both spellings), a list of a project
// holds its resource, any other method answers an operation. It records
// "METHOD host/path" of every request.
type ownerFake struct {
	mu   sync.Mutex
	reqs []string
	// diskOn is the VM every disk of the fake is attached to; "" — none
	// (a detach needs a disk that is attached to reach its preview).
	diskOn  string
	zoneVPC string
	// goneStatus is the status of a read of resGone by id; 0 — 404.
	goneStatus    int
	clusterStatus string
	// refuseWrites answers every write with this body and 422; "" — the
	// write is taken.
	refuseWrites string
	forbidDelete bool
	// flavors serves a flavor of the catalogue (gen-2-4); false — the
	// catalogue is empty.
	flavors     bool
	clusterList func(http.ResponseWriter, *http.Request)
}

// ownerChild is the name of the database and of the user every cluster of
// the fake has, and ownerRoute the id of the static route every VPC has:
// a delete of a child reaches its preview only when the child is there.
const (
	ownerChild = "app"
	ownerRoute = "00000000-0000-4000-8000-00000000e0d1"
)

// ownerAddon is the addon of the catalogue of the fake.
const ownerAddon = "ingress-nginx"

func (f *ownerFake) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	f.reqs = append(f.reqs, r.Method+" "+r.URL.Host+r.URL.Path)
	f.mu.Unlock()
	rec := httptest.NewRecorder()
	rec.Header().Set("Content-Type", "application/json")
	f.serve(rec, r)
	return rec.Result(), nil
}

func (f *ownerFake) log() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.reqs...)
}

// projectOf is the project of a resource of the fake.
var projectOf = map[string]string{resMine: ownProject, resOther: ownOther, resForeign: ownForeign}

// zoneOf is the DNS zone of a record of the fake: the zone of the same
// project, another id than the record's.
var zoneOf = map[string]string{resMine: zoneMine, resOther: zoneOther, resForeign: zoneForeign}

const (
	zoneMine    = "00000000-0000-4000-8000-00000000e0a1"
	zoneOther   = "00000000-0000-4000-8000-00000000e0c1"
	zoneForeign = "00000000-0000-4000-8000-00000000e0b1"
	// zoneAZ is the availability zone of the shared catalogue.
	zoneAZ = "00000000-0000-4000-8000-00000000a201"
)

// resourceOf is the resource of a project of the fake.
var resourceOf = map[string]string{ownProject: resMine, ownOther: resOther, ownForeign: resForeign}

func ownerObject(id string) map[string]any {
	p := projectOf[id]
	return map[string]any{
		"id": id, "name": "res-" + id[len(id)-2:], "status": "READY", "state": "available",
		"project_id": p, "projectId": p, "type": provision.ImageTypePrivate,
		"ip_address": "10.0.0.10", "security_groups": []any{},
		"publicZoneId": zoneOf[id], "privateZoneId": zoneOf[id],
		// A node pool names its cluster: the cluster of the same id, of
		// the same project.
		"clusterId": id,
		// A node pool has a scale policy: two nodes, fixed.
		"scalePolicy": map[string]any{"fixedScale": map[string]any{"count": 2}},
	}
}

func (f *ownerFake) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodDelete && f.forbidDelete {
		http.Error(w, `{"message":"permission denied"}`, http.StatusForbidden)
		return
	}
	if r.Method != http.MethodGet {
		if f.refuseWrites != "" {
			http.Error(w, f.refuseWrites, http.StatusUnprocessableEntity)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": opNew, "done": false, "resource_id": resMine})
		return
	}
	if f.clusterList != nil && r.URL.Path == "/v1/clusters" {
		f.clusterList(w, r)
		return
	}
	if strings.Contains(r.URL.Path, "operation") {
		seg := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		_ = json.NewEncoder(w).Encode(map[string]any{"id": seg, "done": true})
		return
	}
	// The children of a resource and the catalogue of addons: what a call
	// on a child reads before its question.
	switch {
	case strings.HasSuffix(r.URL.Path, "/databases"):
		_, _ = w.Write([]byte(`{"databases":[{"name":"` + ownerChild + `"}]}`))
		return
	case strings.HasSuffix(r.URL.Path, "/users"):
		_, _ = w.Write([]byte(`{"users":[{"name":"` + ownerChild + `"}]}`))
		return
	case strings.HasSuffix(r.URL.Path, "/routes/static"):
		_, _ = w.Write([]byte(`{"routes":[{"id":"` + ownerRoute + `","subnet":"198.51.100.0/24"}]}`))
		return
	case r.URL.Path == "/v3/addons/"+ownerAddon:
		_, _ = w.Write([]byte(`{"releases":[{"addonVersion":"1.0.0","appVersion":"1.0.0","mode":"ACTIVE"}]}`))
		return
	case r.URL.Path == "/v3/addons":
		_, _ = w.Write([]byte(`{"addons":[{"id":"` + resMine + `","name":"` + ownerAddon + `","isBillable":false}]}`))
		return
	}
	for id := range projectOf {
		if strings.Contains(r.URL.Path, id) {
			o := ownerObject(id)
			if f.zoneVPC != "" && strings.HasPrefix(r.URL.Path, "/v1/privateZones/") {
				o["state"], o["linkedVpcIds"] = "ok", []string{f.zoneVPC}
			}
			if f.clusterStatus != "" && (r.URL.Host == "postgresql.api.cloud.ru" || r.URL.Host == "redis.api.cloud.ru") {
				o["status"] = f.clusterStatus
			}
			if r.URL.Host == "mk8s.api.cloud.ru" && strings.HasPrefix(r.URL.Path, "/v3/clusters/") {
				o["status"] = poolRunning
				o["version"] = "v1.31.4"
				o["controlPlane"] = map[string]any{"version": "v1.31.4"}
				o["versionUpgrade"] = map[string]any{"upgradeAvailable": true, "availableVersions": []string{"v1.32.1"}}
			}
			if r.URL.Host == "mk8s.api.cloud.ru" && strings.HasPrefix(r.URL.Path, "/v3/nodePools/") {
				o["status"] = poolRunning
				o["version"] = "v1.31.2"
				o["versionUpgrade"] = map[string]any{"upgradeAvailable": true, "availableVersions": []string{"v1.31.4"}}
			}
			if strings.HasPrefix(r.URL.Path, "/api/v1/backups/") {
				// A backup is a disk's, created: what a restore reads
				// before its question.
				o["state"] = "created"
				o["resource"] = map[string]any{"resource_id": id, "resource_type": "disk", "resource_exists": true,
					"resource_state": map[string]any{"name": "data", "size": 10, "disk_type": map[string]any{"name": "SSD"},
						"availability_zone": map[string]any{"id": "00000000-0000-4000-8000-0000000000a1", "name": "ru.AZ-1"}}}
			}
			if strings.HasPrefix(r.URL.Path, "/api/v1/disks/") {
				o["size"] = 10
			}
			if f.diskOn != "" && strings.HasPrefix(r.URL.Path, "/api/v1/disks/") {
				o["state"] = "in_use"
				o["vms"] = []any{map[string]any{"id": f.diskOn, "name": "vm"}}
			}
			_ = json.NewEncoder(w).Encode(o)
			return
		}
	}
	if f.flavors && r.URL.Path == "/api/v1/flavors" {
		// The target vm_resize reads before its question (the card of
		// the fake's VM names no flavor).
		_, _ = w.Write([]byte(`{"items":[{"id":"00000000-0000-4000-8000-0000000000c2","name":"gen-2-4","cpu":2,"ram":4}]}`))
		return
	}
	// The catalogue every project shares: a zone and a node flavor, so the
	// calls of TestProjectBound_ListedForeignResourceRefused reach the lists.
	switch r.URL.Path {
	case "/api/v1/availability-zones":
		_, _ = w.Write([]byte(`{"items":[{"id":"` + zoneAZ + `","name":"ru.AZ-1"}]}`))
		return
	case "/api/v1/disk-types":
		// The type of the backups of the fake: a restore checks it before
		// its question.
		_, _ = w.Write([]byte(`{"items":[{"id":"` + zoneAZ + `","name":"SSD"}]}`))
		return
	case "/v3/productConfiguration":
		_, _ = w.Write([]byte(`{"defaultZone":"ru.AZ-1","zones":[{"zoneId":"mk-az1","name":"ru.AZ-1"}],` +
			`"flavors":[{"flavorId":"fl-1","name":"gen-2-4","cpu":2,"ram":4}],"channels":[{"channel":"STABLE","availableVersions":["v1.34.6"]}]}`))
		return
	}
	if strings.Contains(r.URL.Path, resGone) {
		status := http.StatusNotFound
		if f.goneStatus != 0 {
			status = f.goneStatus
		}
		http.Error(w, `{"message":"refused"}`, status)
		return
	}
	// A list: the resource of the project the query names.
	q := r.URL.Query()
	p := q.Get("project_id")
	if p == "" {
		p = q.Get("projectId")
	}
	items, zones := []any{}, []any{}
	if id := resourceOf[p]; id != "" {
		items = append(items, ownerObject(id))
		zone := ownerObject(id)
		zone["domain"] = "primary.example."
		zones = append(zones, zone, map[string]any{"id": zoneOf[id], "name": "zone", "domain": "secondary.example."})
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"items": items, "total": len(items), "clusters": items, "zones": zones, "vpcs": items,
		"balancers": items, "target_groups": items, "certificates": items, "records": items, "registries": items,
	})
}

// ownerStateDirs is the state directory of each test: the registries of
// one test share it, as the preview of deploy names its VM after it.
var ownerStateDirs sync.Map

// ownerRegistry is a registry on the fake whose factory admits the
// projects in allowed, as evo mcp --allow-project's does
// (checkAllowedProject); bound calls SetProjectBound.
func ownerRegistry(t *testing.T, f *ownerFake, bound bool, allowed ...string) *Registry {
	t.Helper()
	dir, loaded := ownerStateDirs.LoadOrStore(t, t.TempDir())
	if !loaded {
		t.Cleanup(func() { ownerStateDirs.Delete(t) })
	}
	old := httpretry.DefaultBase
	httpretry.DefaultBase = f
	t.Cleanup(func() { httpretry.DefaultBase = old })
	r := New(func(over map[string]any) (*engine.Engine, error) {
		p := ownProject
		if v, _ := over["ProjectID"].(string); v != "" {
			p = v
		}
		if !slices.Contains(allowed, p) {
			return nil, clierrors.Wrap(clierrors.CodeConfigInvalid, "project "+p+" is not allowed on this server",
				"The server runs with --allow-project; ask its operator to add the project.", ErrProjectNotAllowed)
		}
		var buf bytes.Buffer
		cfg := config.Config{ProjectID: p, KeyID: "k", Secret: "fixture-bound-secret"}
		cfg.ImageID, _ = over["ImageID"].(string)
		cfg.Region, _ = over["Region"].(string)
		return &engine.Engine{
			Config:   cfg,
			Auth:     staticToken{},
			Cloud:    provision.NewCloudRuAdapter(&http.Client{Transport: f}, ""),
			Printer:  output.NewWithWriter(&buf, output.ModeText, false),
			StateDir: dir.(string),
		}, nil
	})
	r.SetStateDir(dir.(string))
	if bound {
		r.SetProjectBound()
	}
	return r
}

// ownerCase is one checked argument of a tool, with the value that names
// the resource of project p.
type ownerCase struct {
	tool string
	arg  idArg
}

func (c ownerCase) args(id string) map[string]any {
	if c.arg.name == "targets" {
		return map[string]any{"targets": []any{map[string]any{"id": id}}}
	}
	if c.tool == "k8s_upgrade" || c.tool == "k8s_nodepool_upgrade" {
		return map[string]any{c.arg.name: id, "version": "v1.33.0"}
	}
	return map[string]any{c.arg.name: id}
}

func ownerCases(t *testing.T) []ownerCase {
	t.Helper()
	var out []ownerCase
	for _, tool := range New(nil).Tools() {
		for _, a := range tool.Decl.checkedIDArgs() {
			out = append(out, ownerCase{tool.Name, a})
		}
	}
	slices.SortFunc(out, func(a, b ownerCase) int { return strings.Compare(a.tool+"."+a.arg.name, b.tool+"."+b.arg.name) })
	if len(out) < 60 {
		t.Fatalf("only %d checked arguments", len(out))
	}
	return out
}

// The id of an operation another server (or the console) started, and of
// one this server started.
const (
	opForeign = "00000000-0000-4000-8000-000000000f01"
	opMine    = "00000000-0000-4000-8000-000000000f02"
	opNew     = "00000000-0000-4000-8000-000000000f03"
	opStack   = "00000000-0000-4000-8000-000000000f04"
)

// callOwned runs a tool of r with args, confirmed when it takes consent.
func callOwned(t *testing.T, r *Registry, name string, args map[string]any, confirmed bool) (map[string]any, string, bool) {
	t.Helper()
	tl, _ := r.Lookup(name)
	if confirmed && takesConsent(tl) {
		args["confirmed"] = true
	}
	return callNamed(t, r, name, args)
}

// A resource of a project outside --allow-project, named by id: every
// tool refuses before its handler — the confirmed delete, change or create
// sends nothing, the read returns nothing of the resource; only the
// check's own reads reach the cloud. The answer is NOT_FOUND and the same
// as for a resource that is gone (resGone): a client probing ids learns
// neither that it exists nor whose it is, and a repeated delete stays
// NOT_FOUND. An operation this server did not start is CONFIG_INVALID,
// before any request.
func TestProjectBound_ForeignResourceRefused(t *testing.T) {
	stackHome(t)
	for _, c := range ownerCases(t) {
		answers := map[string]string{}
		for _, id := range []string{resForeign, resGone} {
			f := &ownerFake{}
			r := ownerRegistry(t, f, true, ownProject, ownOther)
			want := clierrors.CodeNotFound
			if c.arg.kind == kindOperation {
				id, want = opForeign, clierrors.CodeConfigInvalid
			}
			m, text, isErr := callOwned(t, r, c.tool, c.args(id), true)
			if !isErr || m["reason"] != want || !strings.Contains(text, id) {
				t.Errorf("%s %s=%s: %s, want %s naming %s", c.tool, c.arg.name, id, text, want, id)
			}
			for _, leak := range []string{"res-b1", zoneForeign, ownForeign} {
				if strings.Contains(text, leak) {
					t.Errorf("%s %s=%s: the answer shows %s: %s", c.tool, c.arg.name, id, leak, text)
				}
			}
			for _, q := range f.log() {
				if !strings.HasPrefix(q, "GET ") {
					t.Errorf("%s %s=%s sent %s", c.tool, c.arg.name, id, q)
				}
			}
			answers[id] = strings.ReplaceAll(text, id, "<id>")
		}
		if c.arg.kind != kindOperation && answers[resForeign] != answers[resGone] {
			t.Errorf("%s %s: a foreign resource answers\n%s\na gone one\n%s", c.tool, c.arg.name, answers[resForeign], answers[resGone])
		}
	}
}

// A resource of an allowed project works as before: the bound call sends
// the check's reads (GET only), then exactly what the call sends without
// --allow-project, and answers the same; without --allow-project no check
// runs. Calls go without confirmed (previews), so nothing heavy runs; the
// tools that run kubectl or helm are left out.
func TestProjectBound_AllowedResourceAsBefore(t *testing.T) {
	stackHome(t)
	// Exercise deploy with a real project. A missing file intentionally
	// gets a different diagnostic on a server that hides its host paths.
	t.Chdir(t.TempDir())
	if err := os.WriteFile("compose.yml", []byte("services:\n  web:\n    image: nginx\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	execTools := map[string]bool{"k8s_kubectl": true, "k8s_apply": true, "k8s_helm": true}
	for _, c := range ownerCases(t) {
		if execTools[c.tool] {
			continue
		}
		ids := []string{resMine}
		if c.arg.kind == kindOperation {
			ids = []string{opMine}
		} else if isFieldKind(c.arg.kind) {
			// The answer names the project: another allowed project is
			// allowed too.
			ids = append(ids, resOther)
		}
		for _, id := range ids {
			plain, bound := &ownerFake{}, &ownerFake{}
			rp := ownerRegistry(t, plain, false, ownProject, ownOther)
			plainAnswer, want, _ := callOwned(t, rp, c.tool, c.args(id), false)
			rb := ownerRegistry(t, bound, true, ownProject, ownOther)
			rb.ops.remember(groupOf(c.tool), opMine)
			boundAnswer, got, _ := callOwned(t, rb, c.tool, c.args(id), false)
			if c.tool == "deploy" && plainAnswer["status"] == "confirmation_required" {
				// Each successful preview must mint its own one-use token.
				// Compare every other byte of the two answers as before.
				a, _ := plainAnswer["preview_token"].(string)
				b, _ := boundAnswer["preview_token"].(string)
				if !isHexDeployToken(a) || !isHexDeployToken(b) || a == b {
					t.Fatal("expected distinct deploy preview tokens")
				}
				got = strings.Replace(got, b, a, 1)
			}
			if got != want {
				t.Errorf("%s %s=%s bound answers\n%s\nwant (not bound)\n%s", c.tool, c.arg.name, id, got, want)
			}
			pl, bl := plain.log(), bound.log()
			if len(bl) < len(pl) || !slices.Equal(bl[len(bl)-len(pl):], pl) {
				t.Errorf("%s %s=%s: bound requests %v do not end with the unbound ones %v", c.tool, c.arg.name, id, bl, pl)
				continue
			}
			for _, q := range bl[:len(bl)-len(pl)] {
				if !strings.HasPrefix(q, "GET ") {
					t.Errorf("%s: the check sent %s", c.tool, q)
				}
			}
			if c.arg.kind != kindOperation && len(bl) == len(pl) {
				t.Errorf("%s %s: the bound call made no check: %v", c.tool, c.arg.name, bl)
			}
		}
	}
}

// isFieldKind reports a kind whose answer names its project (not a list).
func isFieldKind(k *ownerKind) bool {
	for _, f := range []*ownerKind{kindPG, kindNLB, kindTG, kindVPC, kindK8s, kindK8sNodePool, kindCert, kindImage, kindBackup} {
		if k == f {
			return true
		}
	}
	return false
}

// In an allowed project the confirmed delete reaches the cloud as before.
func TestProjectBound_AllowedDeleteSent(t *testing.T) {
	for _, c := range []struct{ tool, arg, want string }{
		{"pg_delete", "id", "DELETE postgresql.api.cloud.ru/v1/clusters/" + resMine},
		{"kafka_delete", "cluster_id", "DELETE kafka.api.cloud.ru/v1/clusters/" + resMine},
		{"vpc_delete", "id", "DELETE vpc.api.cloud.ru/v1/vpcs/" + resMine},
		{"disk_delete", "disk_id", "DELETE compute.api.cloud.ru/api/v1/disks/" + resMine},
		{"cert_delete", "id", "DELETE certificatemanager.api.cloud.ru/v1/certificate/" + resMine},
	} {
		f := &ownerFake{}
		r := ownerRegistry(t, f, true, ownProject)
		_, text, isErr := callOwned(t, r, c.tool, map[string]any{c.arg: resMine}, true)
		if isErr || !slices.Contains(f.log(), c.want) {
			t.Errorf("%s: %s (error %v), requests %v, want %s", c.tool, text, isErr, f.log(), c.want)
		}
	}
}

// Without --allow-project a resource of any project is read and deleted
// as before, with no extra request.
func TestProjectBound_NotBoundNoCheck(t *testing.T) {
	f := &ownerFake{}
	r := ownerRegistry(t, f, false, ownProject, ownForeign)
	_, text, isErr := callOwned(t, r, "pg_get", map[string]any{"id": resForeign}, false)
	if isErr || !strings.Contains(text, ownForeign) {
		t.Fatalf("pg_get: %s", text)
	}
	_, text, isErr = callOwned(t, r, "pg_operation", map[string]any{"operation_id": opForeign}, false)
	if isErr {
		t.Fatalf("pg_operation: %s", text)
	}
	if want := []string{"GET postgresql.api.cloud.ru/v1/clusters/" + resForeign, "GET postgresql.api.cloud.ru/v1/operations/" + opForeign}; !slices.Equal(f.log(), want) {
		t.Errorf("requests %v, want %v", f.log(), want)
	}
}

// An operation this server started is polled; one of another group or
// another server is refused, before any request.
func TestProjectBound_OperationsOfThisServer(t *testing.T) {
	f := &ownerFake{}
	r := ownerRegistry(t, f, true, ownProject)
	m, text, isErr := callOwned(t, r, "vpc_create", map[string]any{"name": "net"}, true)
	if isErr || m["operation_id"] != opNew {
		t.Fatalf("vpc_create: %s", text)
	}
	if _, text, isErr := callOwned(t, r, "vpc_operation", map[string]any{"operation_id": opNew}, false); isErr {
		t.Errorf("vpc_operation of this server: %s", text)
	}
	if !slices.Contains(f.log(), "GET vpc.api.cloud.ru/v1/vpcs/operations/"+opNew) {
		t.Errorf("the operation was not read: %v", f.log())
	}
	n := len(f.log())
	for _, c := range []struct{ tool, id string }{{"vpc_operation", opForeign}, {"pg_operation", opNew}} {
		m, text, isErr := callOwned(t, r, c.tool, map[string]any{"operation_id": c.id}, false)
		if !isErr || m["reason"] != clierrors.CodeConfigInvalid {
			t.Errorf("%s %s: %s, want CONFIG_INVALID", c.tool, c.id, text)
		}
	}
	if got := f.log()[n:]; len(got) != 0 {
		t.Errorf("refused operations sent %v", got)
	}
	// cert_issue_le names its operation as operation.id.
	if got := answerOperationID(`{"status":"issuing","operation":{"id":"op-cert"}}`); got != "op-cert" {
		t.Errorf("operation of cert_issue_le: %q", got)
	}
}

// A running stack job of the server's project polls its operations on a
// bound server, also after a restart: crankJob vouches for them.
func TestProjectBound_StackJobPollsItsOperations(t *testing.T) {
	stackHome(t)
	j := planJob(t, `{"name":"g","vpc":{"name":"net"}}`)
	j.ProjectID = ownProject
	j.Status = "running"
	for _, st := range j.Steps {
		if st.Key == "vpc" {
			st.Status, st.OpID = "waiting", opStack
		}
	}
	if err := j.Save(); err != nil {
		t.Fatal(err)
	}
	f := &ownerFake{}
	r := ownerRegistry(t, f, true, ownProject)
	if _, err := r.crankJob(context.Background(), j.ID); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(f.log(), "GET vpc.api.cloud.ru/v1/vpcs/operations/"+opStack) {
		t.Errorf("the job's operation was not polled: %v", f.log())
	}
}

// A resource whose answer names no project is refused: unknown is not
// allowed.
func TestProjectBound_NoProjectInAnswerRefused(t *testing.T) {
	f := &ownerFake{}
	r := ownerRegistry(t, f, true, ownProject)
	c := &ownerCall{r: r, args: map[string]any{}}
	err := c.admit(kindPG, resMine, "")
	if err == nil || !strings.Contains(err.Error(), "names no project") {
		t.Errorf("admit without a project: %v", err)
	}
	var ce *clierrors.CLIError
	if !stderrors.As(err, &ce) || ce.Code != clierrors.CodeConfigInvalid {
		t.Errorf("admit without a project: %v, want CONFIG_INVALID", err)
	}
}

// stack_destroy of a job whose resources are outside the server's projects
// (another project's or gone): each delete answers NOT_FOUND, which the
// teardown counts as already gone, and nothing is deleted.
func TestProjectBound_StackDestroyTakesItAsGone(t *testing.T) {
	stackHome(t)
	j := planJob(t, `{"name":"g","postgres":{"name":"p"},"kafka":{"name":"k"}}`)
	j.ProjectID = ownProject
	j.Outputs["postgres"] = resForeign
	j.Outputs["kafka"] = resGone
	if err := j.Save(); err != nil {
		t.Fatal(err)
	}
	f := &ownerFake{}
	r := ownerRegistry(t, f, true, ownProject)
	m, text, _ := callOwned(t, r, "stack_destroy", map[string]any{"job_id": j.ID}, true)
	deleted, _ := m["deleted"].([]any)
	if m["status"] != "destroyed" || !slices.Contains(deleted, any("postgres (already gone)")) ||
		!slices.Contains(deleted, any("kafka (already gone)")) {
		t.Errorf("stack_destroy: %s, want both steps already gone", text)
	}
	for _, q := range f.log() {
		if !strings.HasPrefix(q, "GET ") {
			t.Errorf("stack_destroy sent %s", q)
		}
	}
}

// listedCases are the arguments a handler resolves through the project's
// own list (whyListed), each with the other arguments its call needs: the
// checked ones name the resource of the server's project.
func listedCases(id string) map[string]map[string]any {
	return map[string]map[string]any{
		"destroy.vm_id":                    {"vm_id": id},
		"provision.subnet_id":              {"name": "web", "image_id": resMine, "region": "ru.AZ-1", "subnet_id": id},
		"fip_attach.fip":                   {"fip": id, "vm": resMine},
		"fip_attach.vm":                    {"fip": resMine, "vm": id},
		"open_ports.security_group":        {"security_group": id, "ports": []any{float64(80)}},
		"close_ports.security_group":       {"security_group": id, "ports": []any{float64(80)}},
		"sg_rule_delete.security_group":    {"security_group": id, "rule_id": resMine},
		"sg_rule_create.security_group":    {"security_group": id, "direction": "ingress", "protocol": "tcp", "ports": "8080", "cidr": "10.0.0.0/8"},
		"sg_rule_create.remote_group":      {"security_group": resMine, "direction": "ingress", "protocol": "tcp", "ports": "8080", "remote_group": id},
		"disk_create.attach_to":            {"name": "data", "size_gb": float64(20), "attach_to": id},
		"disk_attach.vm":                   {"disk_id": resMine, "vm": id},
		"disk_detach.vm":                   {"disk_id": resMine, "vm": id},
		"k8s_add_nodepool.nodes_subnet_id": {"cluster_id": resMine, "name": "np-1", "count": float64(1), "zone": "ru.AZ-1", "nodes_subnet_id": id},
		"k8s_plan.subnet_id":               {"name": "cl-1", "subnet_id": id},
		"k8s_create.subnet_id":             {"name": "cl-1", "subnet_id": id},
		"lb_create.subnet_id":              {"name": "lb", "target_group_id": resMine, "port": float64(80), "vpc_id": resMine, "subnet_id": id},
		"interface_get.interface_id":       {"interface_id": id},
	}
}

// An argument the handler resolves through the project's list (whyListed)
// has no check of its own: the list is the check. A resource of a project
// outside --allow-project is not in that list, so the confirmed call refuses
// naming it and sends nothing but reads; a handler that switched to a
// direct GET by id would find it (the fake answers it, with its project)
// and go on (review Qwen #168). Every whyListed argument has a case here.
func TestProjectBound_ListedForeignResourceRefused(t *testing.T) {
	stackHome(t)
	cases := listedCases(resForeign)
	for tool, args := range allIDArgs() {
		for _, a := range args {
			if a.why == whyListed {
				if _, ok := cases[tool+"."+a.name]; !ok {
					t.Errorf("%s.%s is resolved through the project's list (whyListed): add its case to listedCases", tool, a.name)
				}
			}
		}
	}
	gone := listedCases(resGone)
	for key, args := range cases {
		tool, arg, _ := strings.Cut(key, ".")
		if a := slices.IndexFunc(decls[tool].IDArgs, func(a idArg) bool { return a.name == arg && a.why == whyListed }); a < 0 {
			t.Errorf("listedCases %s: not a whyListed argument of Decl.IDArgs", key)
			continue
		}
		answers := map[string]string{}
		for id, args := range map[string]map[string]any{resForeign: args, resGone: gone[key]} {
			f := &ownerFake{}
			r := ownerRegistry(t, f, true, ownProject, ownOther)
			_, text, isErr := callOwned(t, r, tool, args, true)
			if !isErr || !strings.Contains(text, id) {
				t.Errorf("%s=%s: %s, want a refusal naming %s", key, id, text, id)
			}
			for _, leak := range []string{"res-b1", zoneForeign, ownForeign} {
				if strings.Contains(text, leak) {
					t.Errorf("%s=%s: the answer shows %s: %s", key, id, leak, text)
				}
			}
			for _, q := range f.log() {
				if !strings.HasPrefix(q, "GET ") {
					t.Errorf("%s=%s sent %s", key, id, q)
				}
			}
			answers[id] = strings.ReplaceAll(text, id, "<id>")
		}
		// A client probing ids learns neither that it exists nor whose it is.
		if answers[resForeign] != answers[resGone] {
			t.Errorf("%s: a foreign resource answers\n%s\na gone one\n%s", key, answers[resForeign], answers[resGone])
		}
	}
}

func TestProjectBound_DestroyKeepsUnlistedVMReceipt(t *testing.T) {
	for _, id := range []string{resForeign, resGone} {
		t.Run(id, func(t *testing.T) {
			f := &ownerFake{}
			r := ownerRegistry(t, f, true, ownProject)
			writeRecords(t, r.stateDirOf, state.DeploymentRecord{
				ID: id, VMID: id, Status: "destroying", CreatedBy: &state.Maker{KeyID: "previous-key"},
			})
			m, answer, failed := callOwned(t, r, "destroy", map[string]any{"vm_id": id}, true)
			if !failed || m["reason"] != clierrors.CodeNotFound {
				t.Fatalf("unlisted VM with a local receipt: %s", answer)
			}
			if got := f.log(); !slices.Equal(got, []string{"GET compute.api.cloud.ru/api/v1/vms"}) {
				t.Fatalf("expected only project membership to be read: %v", got)
			}
			if ok, rec := recordedVM(state.DefaultPath(r.stateDirOf), id); !ok || rec.Status != "destroying" {
				t.Fatalf("local receipt changed: %+v", rec)
			}
		})
	}
}

// Under --allow-project (H9 / whyListed), a checkpointed EngineDeployAttempt
// for an unlisted VM UUID (even with matching project and owner) must never
// perform a direct GET /api/v1/vms/{id}: it reads only the allowed project VM
// list, returns NOT_FOUND, and keeps the local attempt receipt untouched.
func TestProjectBound_DestroyDoesNotBypassListForCheckpointedDeployAttempt(t *testing.T) {
	for _, id := range []string{resForeign, resGone} {
		t.Run(id, func(t *testing.T) {
			f := &ownerFake{}
			r := ownerRegistry(t, f, true, ownProject)
			sf := &state.File{Version: state.CurrentVersion}
			rel := true
			sf.NoteEngineDeployAttempt(state.EngineDeployAttempt{
				ProjectID:        ownProject,
				VMName:           "evo-app",
				Description:      "evo-vm-checkpoint-h9",
				FloatingIPID:     "00000000-0000-4000-8000-00000000f999",
				FloatingIP:       "203.0.113.99",
				DestroyVMID:      id,
				DestroyReleaseIP: &rel,
				StartedAt:        time.Now().Add(-time.Minute),
			}, state.NewMaker("", "k"))
			if err := state.Write(state.DefaultPath(r.stateDirOf), sf); err != nil {
				t.Fatal(err)
			}
			m, answer, failed := callOwned(t, r, "destroy", map[string]any{"vm_id": id}, true)
			if !failed || m["reason"] != clierrors.CodeNotFound {
				t.Fatalf("unlisted VM with checkpointed deploy attempt: %s", answer)
			}
			if got := f.log(); !slices.Equal(got, []string{"GET compute.api.cloud.ru/api/v1/vms"}) {
				t.Fatalf("expected only project VM list read (no direct GET by UUID): %v", got)
			}
			sfAfter, err := state.Read(state.DefaultPath(r.stateDirOf))
			if err != nil {
				t.Fatal(err)
			}
			if attempts := sfAfter.AllPendingEngineDeployAttempts(); len(attempts) != 1 || attempts[0].DestroyVMID != id {
				t.Fatalf("local deploy attempt receipt changed: %+v", attempts)
			}
		})
	}
}

func TestProjectBound_IncompleteClusterListRefusesConfirmedDelete(t *testing.T) {
	for _, service := range []string{"redis", "kafka"} {
		for _, failure := range []string{"null row", "incomplete HTTP body", "missing ID"} {
			t.Run(service+"/"+failure, func(t *testing.T) {
				var tokens []string
				f := &ownerFake{clusterList: func(w http.ResponseWriter, req *http.Request) {
					if req.URL.Host != service+".api.cloud.ru" || req.URL.Query().Get("project_id") != ownProject {
						t.Errorf("unexpected cluster list %s", req.URL)
					}
					token := req.URL.Query().Get("page_token")
					tokens = append(tokens, token)
					if token == "" {
						_, _ = w.Write([]byte(`{"clusters":[{"id":"` + resMine + `"}],"next_page_token":"second"}`))
						return
					}
					if failure == "incomplete HTTP body" {
						w.Header().Set("Content-Length", "100")
						_, _ = w.Write([]byte(`{"clusters":[]}`))
						return
					}
					if failure == "missing ID" {
						_, _ = w.Write([]byte(`{"clusters":[{"name":"unnamed-id"}]}`))
						return
					}
					_, _ = w.Write([]byte(`{"clusters":[null]}`))
				}}
				r := ownerRegistry(t, f, true, ownProject)
				m, answer, failed := callOwned(t, r, service+"_delete", map[string]any{"cluster_id": resMine}, true)
				if !failed || m["reason"] != clierrors.CodeAPIError {
					t.Fatalf("confirmed delete with incomplete membership: %s", answer)
				}
				if !slices.Equal(tokens, []string{"", "second"}) {
					t.Fatalf("membership read tokens %q", tokens)
				}
				for _, req := range f.log() {
					if !strings.HasPrefix(req, "GET ") {
						t.Fatalf("confirmed delete sent %s", req)
					}
				}
			})
		}
	}
}

type sharedImgProjCloud struct {
	provision.CloudAPI
	detail *provision.ImageDetail
}

func (c sharedImgProjCloud) GetImage(_ context.Context, _ string) (*provision.ImageDetail, error) {
	return c.detail, nil
}

// A public or Marketplace image that also carries a publisher project_id is
// treated as shared (not owned by that project) by both kindImage.check and
// imageProject.
func TestProjectBound_SharedImageWithProjectIDIsShared(t *testing.T) {
	const imgID = "00000000-0000-4000-8000-000000000444"
	for _, tc := range []struct {
		name   string
		detail *provision.ImageDetail
	}{
		{"public_with_project_id", &provision.ImageDetail{ID: imgID, Name: "ubuntu", Type: provision.ImageTypePublic, Public: true, ProjectID: ownForeign}},
		{"marketplace_with_project_id", &provision.ImageDetail{ID: imgID, Name: "astra", Type: provision.ImageTypeMarketplace, ProjectID: ownForeign}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng := &engine.Engine{Config: config.Config{ProjectID: ownProject}, Cloud: sharedImgProjCloud{detail: tc.detail}}
			r := New(func(map[string]any) (*engine.Engine, error) { return eng, nil })
			r.SetProjectBound()
			oc := &ownerCall{r: r, eng: eng}
			if err := kindImage.check(context.Background(), oc, kindImage, imgID); err != nil {
				t.Errorf("kindImage.check refused shared image: %v", err)
			}
			if proj, err := imageProject(context.Background(), oc, imgID); err != nil || proj != "" {
				t.Errorf("imageProject = (%q, %v), want (\"\", nil)", proj, err)
			}
		})
	}
}

type boundImageAdapterCloud struct {
	provision.CloudAPI
	adapter *provision.CloudRuAdapter
}

func (c boundImageAdapterCloud) GetImage(ctx context.Context, id string) (*provision.ImageDetail, error) {
	return c.adapter.GetImage(ctx, id)
}

func (c boundImageAdapterCloud) ListImagesInProject(ctx context.Context, projectID string) ([]*provision.Image, error) {
	return c.adapter.ListImagesInProject(ctx, projectID)
}

func TestProjectBound_PrivateImageWithoutProjectIDStrictListAndMasked404(t *testing.T) {
	const imgID = "00000000-0000-4000-8000-000000000555"

	makeEnv := func(ownHandler func(r *http.Request) (int, string)) (*Registry, *engine.Engine) {
		client := &http.Client{Transport: httpretry.UserAgent(roundTripFunc(func(r *http.Request) (*http.Response, error) {
			status, body := http.StatusNotFound, `{"message":"not found"}`
			if r.URL.Path == "/api/v1/images/"+imgID {
				status, body = http.StatusOK, `{"id":"`+imgID+`","type":"private"}`
			} else if r.URL.Path == "/api/v1/images" && r.URL.Query().Get("project_id") == ownProject {
				status, body = ownHandler(r)
			}
			return &http.Response{
				StatusCode: status,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(body)),
				Request:    r,
			}, nil
		}))}
		adapter := provision.NewCloudRuAdapter(client, "https://compute.invalid")
		adapter.SetToken("fixture-test-token")
		eng := &engine.Engine{
			Config: config.Config{ProjectID: ownProject, ImageID: imgID},
			Cloud:  boundImageAdapterCloud{adapter: adapter},
		}
		r := New(func(map[string]any) (*engine.Engine, error) { return eng, nil })
		r.SetProjectBound()
		return r, eng
	}

	// 1. Incomplete own-images page (missing total, null total, or row without ID) -> API_ERROR, not NOT_FOUND.
	for _, tc := range []struct {
		name string
		body string
	}{
		{"missing_total", `{"items":[]}`},
		{"null_total", `{"items":[],"total":null}`},
		{"row_without_id", `{"items":[{"name":"mine"}],"total":1}`},
	} {
		t.Run("incomplete_"+tc.name, func(t *testing.T) {
			r, eng := makeEnv(func(*http.Request) (int, string) { return http.StatusOK, tc.body })
			err := r.checkConfiguredImage(context.Background(), eng, nil)
			if clierrors.Reason(err) != clierrors.CodeAPIError {
				t.Fatalf("checkConfiguredImage(%s) = %v (reason=%q), want API_ERROR", tc.name, err, clierrors.Reason(err))
			}
			oc := &ownerCall{r: r, eng: eng}
			if _, perr := imageProject(context.Background(), oc, imgID); clierrors.Reason(perr) != clierrors.CodeAPIError {
				t.Fatalf("imageProject(%s) = %v (reason=%q), want API_ERROR", tc.name, perr, clierrors.Reason(perr))
			}
		})
	}

	// 2. First-page service 404 matches complete empty (total:0) with identical neutral message and no leak.
	t.Run("masked_first_page_404_matches_empty_complete", func(t *testing.T) {
		run := func(status int, body string) (string, string) {
			r, eng := makeEnv(func(*http.Request) (int, string) { return status, body })
			err := r.checkConfiguredImage(context.Background(), eng, nil)
			if clierrors.Reason(err) != clierrors.CodeNotFound {
				t.Fatalf("checkConfiguredImage(%d) = %v (reason=%q), want NOT_FOUND", status, err, clierrors.Reason(err))
			}
			var ce *clierrors.CLIError
			if !stderrors.As(err, &ce) {
				t.Fatalf("expected *CLIError, got %T", err)
			}
			oc := &ownerCall{r: r, eng: eng}
			if proj, perr := imageProject(context.Background(), oc, imgID); perr != nil || proj != "" {
				t.Fatalf("imageProject(%d) = (%q, %v), want (\"\", nil)", status, proj, perr)
			}
			return ce.Message, ce.Hint
		}
		emptyMsg, emptyHint := run(http.StatusOK, `{"items":[],"total":0}`)
		maskMsg, maskHint := run(http.StatusNotFound, `{"message":"private-service-message"}`)
		if emptyMsg != maskMsg || emptyHint != maskHint {
			t.Fatalf("first-page 404 diverged from empty complete:\nempty:  %q / %q\nmasked: %q / %q", emptyMsg, emptyHint, maskMsg, maskHint)
		}
		for _, leak := range []string{ownProject, "/api/v1/images", "private-service-message", "404"} {
			if strings.Contains(maskMsg+maskHint, leak) {
				t.Errorf("masked 404 leaked %q in %q / %q", leak, maskMsg, maskHint)
			}
		}
	})

	// 3. Promised continuation 404 and gateway route 404 remain API_ERROR.
	t.Run("continuation_404_and_route_404_stay_api_error", func(t *testing.T) {
		const otherID = "00000000-0000-4000-8000-000000000599"
		rCont, engCont := makeEnv(func(r *http.Request) (int, string) {
			if r.URL.Query().Get("offset") == "" {
				return http.StatusOK, `{"items":[{"id":"` + otherID + `","name":"other"}],"total":2}`
			}
			return http.StatusNotFound, `{"message":"page gone"}`
		})
		if err := rCont.checkConfiguredImage(context.Background(), engCont, nil); clierrors.Reason(err) != clierrors.CodeAPIError {
			t.Fatalf("continuation 404 = %v (reason=%q), want API_ERROR", err, clierrors.Reason(err))
		}

		rRoute, engRoute := makeEnv(func(*http.Request) (int, string) {
			return http.StatusNotFound, `404 page not found`
		})
		if err := rRoute.checkConfiguredImage(context.Background(), engRoute, nil); clierrors.Reason(err) != clierrors.CodeAPIError {
			t.Fatalf("route 404 = %v (reason=%q), want API_ERROR", err, clierrors.Reason(err))
		}
	})
}
