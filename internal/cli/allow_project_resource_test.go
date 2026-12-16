// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/intent"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
)

// Fictitious PostgreSQL clusters of the --allow-project tests: one in the
// allowed project, one in another, one in none (404).
const (
	clusterAllowed = "00000000-0000-4000-8000-0000000000c1"
	clusterOther   = "00000000-0000-4000-8000-0000000000c2"
	clusterGone    = "00000000-0000-4000-8000-0000000000c3"
	opDelete       = "00000000-0000-4000-8000-0000000000d1"
	opElsewhere    = "00000000-0000-4000-8000-0000000000d2"
)

// pgTrip is the Managed PostgreSQL API of the test: a cluster by id names
// its project (project_id, openapi-postgresql.yaml), a delete answers an
// operation. Any other Cloud.ru host is a 500; the rest goes to the
// transport installed before (setupCLI's fake IAM).
type pgTrip struct {
	base http.RoundTripper
	mu   sync.Mutex
	reqs []string
}

func (p *pgTrip) RoundTrip(r *http.Request) (*http.Response, error) {
	if !strings.HasSuffix(r.URL.Hostname(), ".cloud.ru") {
		return p.base.RoundTrip(r)
	}
	p.mu.Lock()
	p.reqs = append(p.reqs, r.Method+" "+r.URL.Path)
	p.mu.Unlock()
	rec := httptest.NewRecorder()
	rec.Header().Set("Content-Type", "application/json")
	project := map[string]string{clusterAllowed: allowedProject, clusterOther: otherProject}
	id := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
	switch {
	case r.URL.Host != "postgresql.api.cloud.ru":
		http.Error(rec, "unexpected "+r.URL.Host, http.StatusInternalServerError)
	case r.Method == http.MethodDelete:
		_ = json.NewEncoder(rec).Encode(map[string]any{"id": opDelete, "done": false})
	case strings.HasPrefix(r.URL.Path, "/v1/operations/"):
		_ = json.NewEncoder(rec).Encode(map[string]any{"id": id, "done": true})
	case project[id] != "":
		_ = json.NewEncoder(rec).Encode(map[string]any{"id": id, "name": "pg-" + id[len(id)-2:], "project_id": project[id]})
	default:
		http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
	}
	return rec.Result(), nil
}

func (p *pgTrip) take() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := p.reqs
	p.reqs = nil
	return out
}

func installPGTrip(t *testing.T) *pgTrip {
	t.Helper()
	trip := &pgTrip{base: httpretry.DefaultBase}
	prev := httpretry.DefaultBase
	httpretry.DefaultBase = trip
	t.Cleanup(func() { httpretry.DefaultBase = prev })
	return trip
}

// REL12-3: with --allow-project a tool that names a resource by id acted
// on the resource of any project the key sees — pg_get read and pg_delete
// deleted a cluster of another project, their requests carry no project.
// Now the cluster's project is checked first, over stdio and HTTP: a
// cluster of another project is answered as one that is gone — NOT_FOUND,
// the same text, no project named — and the delete is not sent; a cluster
// of the allowed project works as before.
func TestAllowProject_ResourceByIDOfAnotherProject(t *testing.T) {
	setupCLI(t)
	saveProfile(t, "default", allowedProject)
	trip := installPGTrip(t)
	allowed := []string{allowedProject}
	for transport, call := range mcpTransports(t, allowed) {
		for _, c := range []struct {
			tool, arg string
			args      map[string]any
		}{
			{"pg_get", "id", map[string]any{}},
			{"pg_delete", "id", map[string]any{"confirmed": true}},
			{"pg_databases", "cluster_id", map[string]any{}},
		} {
			answers := map[string]string{}
			for _, id := range []string{clusterOther, clusterGone} {
				args := map[string]any{c.arg: id}
				for k, v := range c.args {
					args[k] = v
				}
				trip.take()
				a := call(c.tool, args)
				obj := parseObject(a.text)
				msg, _ := obj["error"].(string)
				if !a.isErr || obj["reason"] != clerrors.CodeNotFound || obj["hint"] != "Take the id from pg_list." ||
					!strings.Contains(msg, id) || !strings.Contains(msg, "deleted or not in the projects of this server (--allow-project)") {
					t.Errorf("%s %s %s: %s, want NOT_FOUND «deleted or not in the projects of this server»", transport, c.tool, id, a.text)
				}
				if !strings.Contains(msg, "deleted") || !strings.Contains(msg, "not in the projects") {
					t.Errorf("%s %s %s: message must name both reasons: %s", transport, c.tool, id, msg)
				}
				if strings.Contains(a.text, "pg-c2") || strings.Contains(a.text, otherProject) {
					t.Errorf("%s %s: the answer shows the cluster or its project: %s", transport, c.tool, a.text)
				}
				if got := trip.take(); len(got) != 1 || got[0] != "GET /v1/clusters/"+id {
					t.Errorf("%s %s: requests %v, want only the check's GET", transport, c.tool, got)
				}
				answers[id] = strings.ReplaceAll(a.text, id, "<id>")
			}
			if answers[clusterOther] != answers[clusterGone] {
				t.Errorf("%s %s: another project's cluster answers %s, a gone one %s", transport, c.tool, answers[clusterOther], answers[clusterGone])
			}
		}
		// An operation this server did not start.
		a := call("pg_operation", map[string]any{"operation_id": opElsewhere})
		if obj := parseObject(a.text); !a.isErr || obj["reason"] != clerrors.CodeConfigInvalid {
			t.Errorf("%s pg_operation: %s, want CONFIG_INVALID", transport, a.text)
		}
		if got := trip.take(); len(got) != 0 {
			t.Errorf("%s pg_operation: requests %v, want none", transport, got)
		}

		a = call("pg_get", map[string]any{"id": clusterAllowed})
		if a.isErr || parseObject(a.text)["project_id"] != allowedProject {
			t.Errorf("%s pg_get of the allowed project: %s", transport, a.text)
		}
		a = call("pg_delete", map[string]any{"id": clusterAllowed, "confirmed": true})
		if a.isErr || parseObject(a.text)["operation_id"] != opDelete {
			t.Errorf("%s pg_delete of the allowed project: %s", transport, a.text)
		}
		// Started by this server: polled.
		if a = call("pg_operation", map[string]any{"operation_id": opDelete}); a.isErr {
			t.Errorf("%s pg_operation of its own delete: %s", transport, a.text)
		}
		trip.take()
	}
}

// Without --allow-project, MCP and the CLI ('evo tools call', the command
// trees) act on a cluster of any project as before, with no extra request.
func TestAllowProject_ResourceByIDNotBound(t *testing.T) {
	setupCLI(t)
	saveProfile(t, "default", allowedProject)
	trip := installPGTrip(t)
	for transport, call := range mcpTransports(t, nil) {
		trip.take()
		a := call("pg_get", map[string]any{"id": clusterOther})
		if a.isErr || parseObject(a.text)["project_id"] != otherProject {
			t.Errorf("%s pg_get: %s", transport, a.text)
		}
		if got := trip.take(); len(got) != 1 {
			t.Errorf("%s pg_get: requests %v, want one", transport, got)
		}
		if a := call("pg_operation", map[string]any{"operation_id": opElsewhere}); a.isErr {
			t.Errorf("%s pg_operation: %s", transport, a.text)
		}
	}
	reg := newRegistry()
	tl, _ := reg.Lookup("pg_delete")
	trip.take()
	text, isErr := tl.Handler(context.Background(), map[string]any{"id": clusterOther, "confirmed": true})
	if isErr {
		t.Fatalf("CLI pg_delete: %s", text)
	}
	// The plan reads the cluster (the gate, D35), then the DELETE and its
	// operation (D74): no lookup of its project.
	if got := trip.take(); len(got) != 3 || got[0] != "GET /v1/clusters/"+clusterOther || got[1] != "DELETE /v1/clusters/"+clusterOther ||
		!strings.HasPrefix(got[2], "GET /v1/operations/") {
		t.Errorf("CLI pg_delete: requests %v, want its plan's GET, the DELETE and the read of its operation", got)
	}
}

func TestAllowProject_DeniedTargetLeavesSharedRecordsUntouched(t *testing.T) {
	for _, transport := range []string{"stdio", "http"} {
		t.Run(transport, func(t *testing.T) {
			setupCLI(t)
			saveProfile(t, "default", allowedProject)
			trip := installPGTrip(t)
			root, err := stateDir()
			if err != nil {
				t.Fatal(err)
			}
			firstRefusal := func() roAnswer {
				t.Helper()
				call := mcpTransports(t, []string{allowedProject})[transport]
				a := call("pg_delete", map[string]any{"id": clusterOther, "confirmed": true})
				if !a.isErr || a.rpcErr != "" || parseObject(a.text)["reason"] != "NOT_FOUND" {
					t.Fatalf("expected owner refusal: %+v", a)
				}
				if got := trip.take(); !slices.Equal(got, []string{"GET /v1/clusters/" + clusterOther}) {
					t.Fatalf("unexpected requests on denied target: %v", got)
				}
				return a
			}
			baseline := firstRefusal()
			files := map[string][]byte{}
			dirs := intent.Dirs(root)
			for i, p := range []string{"", otherProject} {
				in, err := intent.Open(dirs[i], intent.Intent{Tool: "pg_delete", Target: "id=" + clusterOther, ProjectID: p, Zone: "excluded-target-zone", Sent: true, Ended: true, StartedAt: time.Now()})
				if err != nil {
					t.Fatal(err)
				}
				file := filepath.Join(in.Dir, in.ID+".json")
				files[file], err = os.ReadFile(file)
				if err != nil {
					t.Fatal(err)
				}
			}
			historyAnswer := func() map[string]any {
				t.Helper()
				a := mcpTransports(t, []string{allowedProject})[transport]("history", nil)
				if a.isErr || a.rpcErr != "" {
					t.Fatalf("history failed: %+v", a)
				}
				return parseObject(a.text)
			}
			if h := historyAnswer(); h["hidden_without_project"] != float64(1) {
				t.Fatalf("expected one legacy operation before refusal: %v", h)
			}
			if a := firstRefusal(); a != baseline {
				t.Fatalf("mixed records changed refusal: %+v; baseline %+v", a, baseline)
			}
			if h := historyAnswer(); h["hidden_without_project"] != float64(1) {
				t.Fatalf("owner refusal changed legacy count: %v", h)
			}
			for _, dir := range dirs {
				j, err := history.ReadAll(history.DirOf(dir), nil)
				if err != nil || j.Skipped > 0 || len(j.Lines) != 0 {
					t.Fatalf("denied call changed journal: %v %v", j, err)
				}
				entries, err := os.ReadDir(dir)
				if err != nil || len(entries) != 1 {
					t.Fatalf("denied call changed intent directory: %v %v", entries, err)
				}
			}
			for file, want := range files {
				got, err := os.ReadFile(file)
				if err != nil || !bytes.Equal(got, want) {
					t.Fatalf("denied call changed recovery file: %v", err)
				}
			}
		})
	}
}

func TestAllowProject_ForeignProjectVMRowInComputeList(t *testing.T) {
	const (
		foreignVMID   = "00000000-0000-4000-8000-0000000000f9"
		foreignVMName = "foreign-secret-vm"
		foreignFIP    = "198.51.100.77"
		allowedVMID   = "00000000-0000-4000-8000-0000000000a9"
		allowedVMName = "allowed-omitted-project-vm"
	)

	setupCLI(t)
	saveProfile(t, "default", allowedProject)

	var (
		mu             sync.Mutex
		deleteRequests []string
		vmDeleted      bool
	)
	base := httpretry.DefaultBase
	httpretry.DefaultBase = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if !strings.HasSuffix(r.URL.Hostname(), ".cloud.ru") {
			return base.RoundTrip(r)
		}
		mu.Lock()
		if r.Method == http.MethodDelete {
			deleteRequests = append(deleteRequests, r.Method+" "+r.URL.String())
		}
		deleted := vmDeleted
		mu.Unlock()

		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Host != "compute.api.cloud.ru":
			http.Error(rec, "unexpected host "+r.URL.Host, http.StatusInternalServerError)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms":
			items := []map[string]any{
				{
					"id":          foreignVMID,
					"name":        foreignVMName,
					"state":       "running",
					"project_id":  " " + otherProject + " ",
					"floating_ip": foreignFIP,
				},
			}
			if !deleted {
				items = append(items, map[string]any{
					"id":    allowedVMID,
					"name":  allowedVMName,
					"state": "running",
				})
			}
			_ = json.NewEncoder(rec).Encode(map[string]any{"items": items, "total": len(items)})
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/vms/"+allowedVMID:
			mu.Lock()
			vmDeleted = true
			mu.Unlock()
			rec.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+allowedVMID:
			if deleted {
				http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
			} else {
				_ = json.NewEncoder(rec).Encode(map[string]any{"id": allowedVMID, "name": allowedVMName, "state": "running"})
			}
		case r.Method == http.MethodGet && (r.URL.Path == "/api/v1/security-groups" || r.URL.Path == "/api/v1/interfaces" || r.URL.Path == "/api/v1/floating-ips"):
			_ = json.NewEncoder(rec).Encode(map[string]any{"items": []any{}, "total": 0})
		default:
			http.Error(rec, "unexpected "+r.Method+" "+r.URL.String(), http.StatusInternalServerError)
		}
		return rec.Result(), nil
	})
	t.Cleanup(func() { httpretry.DefaultBase = base })

	for transport, call := range mcpTransports(t, []string{allowedProject}) {
		for _, tc := range []struct {
			tool  string
			args  map[string]any
			leaks []string
		}{
			{
				tool:  "destroy",
				args:  map[string]any{"vm_id": foreignVMID, "confirmed": true},
				leaks: []string{foreignVMName, otherProject, foreignFIP},
			},
			{
				tool:  "destroy",
				args:  map[string]any{"vm_id": foreignVMID},
				leaks: []string{foreignVMName, otherProject, foreignFIP},
			},
			{
				tool:  "destroy",
				args:  map[string]any{"name": foreignVMName, "confirmed": true},
				leaks: []string{foreignVMID, otherProject, foreignFIP},
			},
			{
				tool:  "vm_get",
				args:  map[string]any{"vm_id": foreignVMID},
				leaks: []string{foreignVMName, otherProject, foreignFIP},
			},
			{
				tool:  "vm_stop",
				args:  map[string]any{"vm_id": foreignVMID, "confirmed": true},
				leaks: []string{foreignVMName, otherProject, foreignFIP},
			},
		} {
			a := call(tc.tool, tc.args)
			obj := parseObject(a.text)
			if !a.isErr || obj["reason"] != clerrors.CodeNotFound {
				t.Fatalf("%s %s %v: got isErr=%v text=%s, want NOT_FOUND", transport, tc.tool, tc.args, a.isErr, a.text)
			}
			for _, leak := range tc.leaks {
				if strings.Contains(a.text, leak) {
					t.Fatalf("%s %s leaked %q: %s", transport, tc.tool, leak, a.text)
				}
			}
		}

		listAns := call("vm_list", nil)
		if listAns.isErr || strings.Contains(listAns.text, foreignVMID) || strings.Contains(listAns.text, foreignVMName) || strings.Contains(listAns.text, otherProject) {
			t.Fatalf("%s vm_list leaked foreign VM: %+v", transport, listAns)
		}
		if !strings.Contains(listAns.text, allowedVMID) {
			t.Fatalf("%s vm_list must keep VM with omitted project_id: %s", transport, listAns.text)
		}
	}

	// CLI evo vm delete (unrestricted targeted destroy, D26) also ignores the
	// foreign VM row: answers already_deleted (existed=false), leaks nothing,
	// and sends 0 DELETEs.
	code, stdout, stderr := runCLI(t, "", "--json", "vm", "delete", foreignVMID, "--yes")
	combined := stdout + stderr
	cliObj := parseObject(stdout)
	if code != 0 || cliObj["status"] != "already_deleted" || cliObj["existed"] != false {
		t.Fatalf("evo vm delete foreign VM: exit=%d out=%s err=%s, want already_deleted existed=false", code, stdout, stderr)
	}
	for _, leak := range []string{foreignVMName, otherProject, foreignFIP} {
		if strings.Contains(combined, leak) {
			t.Fatalf("evo vm delete leaked %q: %s", leak, combined)
		}
	}

	mu.Lock()
	gotDeletes := slices.Clone(deleteRequests)
	mu.Unlock()
	if len(gotDeletes) != 0 {
		t.Fatalf("foreign VM row triggered %d DELETE requests (%v), want 0", len(gotDeletes), gotDeletes)
	}

	// Sanity check: an allowed VM whose Compute list row omits project_id still deletes cleanly.
	a := mcpTransports(t, []string{allowedProject})["stdio"]("destroy", map[string]any{"vm_id": allowedVMID, "confirmed": true})
	if a.isErr {
		t.Fatalf("destroy allowed VM with omitted project_id failed: %s", a.text)
	}
	mu.Lock()
	gotDeletesAfter := slices.Clone(deleteRequests)
	mu.Unlock()
	if len(gotDeletesAfter) != 1 || !strings.Contains(gotDeletesAfter[0], "/api/v1/vms/"+allowedVMID) {
		t.Fatalf("expected 1 DELETE for allowed VM %s, got %v", allowedVMID, gotDeletesAfter)
	}
}
