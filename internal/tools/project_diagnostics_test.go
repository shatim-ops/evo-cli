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
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/auth"
	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/state"
)

func writeDiagnosticIntent(t *testing.T, dir string, in intent.Intent) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	in.StartedAt = clock.Now().Add(-time.Hour)
	data, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, in.ID+".json")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestProjectHistoryInventory(t *testing.T) {
	checkAt(t)
	t.Setenv("CLOUDRU_CONFIG_DIR", t.TempDir())
	cloud := &ownerFake{}
	r := ownerRegistry(t, cloud, true, ownProject, ownOther)
	const unavailable = "unknown-project"
	factory := r.newEngine
	r.newEngine = func(o map[string]any) (*engine.Engine, error) {
		if o["ProjectID"] == unavailable {
			return nil, errors.New("profile unavailable")
		}
		return factory(o)
	}
	root, _ := r.stateDir()
	dirs := intent.Dirs(root)
	const now = "2026-11-17T09:00:00Z"
	const old = "2025-01-01T10:00:00Z"
	eng, err := r.newEngine(nil)
	if err != nil {
		t.Fatal(err)
	}
	add := func(dir, id, project, tool, result, at, resource string) {
		t.Helper()
		err := history.Append(history.DirOf(dir), history.Line{Time: at, IntentID: id, ProjectID: project, Tool: tool, Kind: resourceKind(tool), Outcome: result, ResourceID: resource, OperationID: "op", StateDir: root, Key: eng.Maker()})
		if err != nil {
			t.Fatal(err)
		}
	}
	const created = "0100000000000001"
	const orphan = "0100000000000002"
	const twice = "0100000000000003"
	add(dirs[0], created, ownProject, "redis_create", history.Created, now, resMine)
	writeDiagnosticIntent(t, dirs[1], intent.Intent{ID: orphan, ProjectID: ownOther, Tool: "disk_create", Name: "allowed-orphan", Ended: true})
	add(dirs[0], twice, ownProject, "disk_create", history.Unknown, now, "")
	add(dirs[1], twice, ownOther, "disk_create", history.Unknown, now, "")
	// A valid but inaccessible line must neither shadow the orphan nor change any totals.
	add(dirs[0], orphan, ownForeign, "disk_create", history.Unknown, now, "foreign-line")
	add(dirs[1], "0200000000000001", unavailable, "disk_create", history.Unknown, now, "unresolved-line")
	// A projectless delete collides with an admitted card. Its two copies count once.
	const deletion = "0300000000000001"
	for _, dir := range dirs {
		add(dir, deletion, "", "redis_delete", history.Deleted, "2026-11-17T09:05:00Z", resMine)
	}
	add(dirs[0], "0300000000000002", "", "disk_delete", history.Deleted, old, resGone)
	add(dirs[0], "0300000000000003", "", "disk_create", history.Unknown, old, "")
	writeDiagnosticIntent(t, dirs[1], intent.Intent{ID: deletion, Tool: "redis_delete", Ended: true})
	writeDiagnosticIntent(t, dirs[0], intent.Intent{ID: "0300000000000004", Tool: "pg_create", Name: "hidden-orphan", Ended: true})
	// A malformed row whose owner is known and the shared retention marker
	// cannot affect this project's inventory or its creation evidence.
	journal := history.DirOf(dirs[0])
	day, err := os.OpenFile(filepath.Join(journal, "2026-11-17.jsonl"), os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = fmt.Fprintf(day, "{\"project_id\":%q,\"invalid\":true}\n", ownForeign)
	if err != nil {
		t.Fatal(err)
	}
	if err = day.Close(); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(journal, "retired"), []byte("2025-01-01"), 0600); err != nil {
		t.Fatal(err)
	}
	a, raw := callHistory(t, r, nil)
	if strings.Contains(raw, "unresolved-line") || strings.Contains(raw, "foreign-line") {
		t.Fatalf("unadmitted journal row in inventory: %s", raw)
	}
	if a.Hidden != 3 || len(a.Lines) != 3 || len(a.Live) != 4 || !strings.Contains(raw, "allowed-orphan") || strings.Contains(raw, "hidden-orphan") {
		t.Fatalf("receipt collision or projectless count: %+v", a)
	}
	if strings.Contains(raw, `"skipped"`) || strings.Contains(raw, `"retired_through"`) {
		t.Fatalf("shared journal statistics: %s", raw)
	}
	if len(cloud.log()) != 0 {
		t.Fatal(cloud.log())
	}
	if p := r.journalProvenance("redis_delete", journalTarget{project: ownProject, id: resMine}); p.CreatedByEvo != engine.ProvenanceYes {
		t.Fatalf("lost creation evidence: %+v", p)
	}
	explicit, _ := callHistory(t, r, map[string]any{"project_id": ownProject})
	if explicit.Hidden != 0 || len(explicit.Lines) != 2 || len(explicit.Live) != 2 {
		t.Fatalf("explicit project: %+v", explicit)
	}
}

func TestProjectHistoryReadError(t *testing.T) {
	r, root := historyRegistry(t, true)
	dir := history.DirOf(intent.Dir(root))
	if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, []byte("not a directory"), 0600); err != nil {
		t.Fatal(err)
	}
	raw, failed := r.handlers["history"](t.Context(), nil)
	var answer struct{ Reason, Error, Hint string }
	if err := json.Unmarshal([]byte(raw), &answer); err != nil {
		t.Fatal(err)
	}
	detail := answer.Error + " " + answer.Hint
	if !failed || answer.Reason != "CONFIG_INVALID" || strings.Contains(detail, dir) || !strings.Contains(detail, "journal") {
		t.Fatalf("journal read error disclosed path or lost its cause: %s", raw)
	}
}

func TestProjectHistoryRedisReadsInBothProjects(t *testing.T) {
	checkAt(t)
	r := ownerRegistry(t, &ownerFake{}, true, ownProject, ownOther)
	r.SetProjectPolicy(projectscope.New([]string{ownProject, ownOther}))
	root, _ := r.stateDir()
	eng, _ := r.newEngine(nil)
	factory := r.newEngine
	r.newEngine = func(o map[string]any) (*engine.Engine, error) {
		if o["ProjectID"] == nil {
			return nil, ErrProjectNotAllowed
		}
		return factory(o)
	}
	for i, p := range []string{ownProject, ownOther, ownForeign, ""} {
		l := history.Line{Time: "2026-11-17T09:00:00Z", IntentID: fmt.Sprintf("%016x", i+1), ProjectID: p, Tool: "redis_create", Kind: resourceKind("redis_create"), Outcome: history.Created, ResourceID: []string{resMine, resOther, resForeign, resGone}[i], Key: eng.Maker()}
		if err := journalLine(root, l); err != nil {
			t.Fatal(err)
		}
	}
	var pages, cards []string
	httpretry.DefaultBase = &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
		if req.Method != "GET" {
			t.Fatal(req.Method)
		}
		if id, ok := strings.CutPrefix(req.URL.Path, "/v1/clusters/"); ok {
			cards = append(cards, id)
			fmt.Fprintf(w, `{"id":%q,"status":"RUNNING"}`, id)
			return true
		}
		if req.URL.Path != "/v1/clusters" {
			t.Fatal(req.URL)
		}
		p := req.URL.Query().Get("project_id")
		pages = append(pages, p)
		fmt.Fprintf(w, `{"clusters":[{"id":%q}]}`, resourceOf[p])
		return true
	}}
	a, raw := callHistory(t, r, map[string]any{"check": true})
	if len(a.Live) != 2 || a.Live[0].CheckResult != checkThere || a.Live[1].CheckResult != checkThere || !slices.Equal(pages, []string{ownProject, ownOther}) || !slices.Equal(cards, []string{resMine, resOther}) {
		t.Fatalf("project-scoped Redis reads: pages=%v cards=%v inventory=%s", pages, cards, raw)
	}
}

func setDiagnosticProbe(t *testing.T, rt http.RoundTripper) {
	t.Helper()
	prev := probeClient
	t.Cleanup(func() { probeClient = prev })
	probeClient = &http.Client{Transport: rt}
}

func reachableProbe() http.RoundTripper {
	return roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
	})
}

func TestProjectDoctorChecksAdmittedRecords(t *testing.T) {
	for _, active := range []bool{false, true} {
		t.Run(fmt.Sprintf("active=%v", active), func(t *testing.T) {
			t.Setenv("CLOUDRU_CONFIG_DIR", t.TempDir())
			setDiagnosticProbe(t, reachableProbe())
			var clusterPages []string
			cloud := &ownerFake{clusterList: func(w http.ResponseWriter, req *http.Request) {
				clusterPages = append(clusterPages, req.URL.Query().Get("project_id"))
				fmt.Fprint(w, `{"clusters":[]}`)
			}}
			r := ownerRegistry(t, cloud, true, ownProject, ownOther, ownForeign)
			r.SetProjectPolicy(projectscope.New([]string{ownProject, ownOther}))
			root, _ := r.stateDir()
			dirs := intent.Dirs(root)
			otherRoot := t.TempDir()
			factory := r.newEngine
			eng, _ := factory(nil)
			r.newEngine = func(o map[string]any) (*engine.Engine, error) {
				if !active && o["ProjectID"] == nil {
					return nil, ErrProjectNotAllowed
				}
				e, err := factory(o)
				if err == nil {
					e.StateDir = otherRoot
				}
				return e, err
			}
			writeDiagnosticIntent(t, intent.Dir(otherRoot), intent.Intent{ID: "ef00000000000001", ProjectID: ownOther, Tool: "disk_create", Name: "wrong-root"})
			sf := state.File{LostFloatingIPs: []state.LostFloatingIP{{Name: "allowed-address", ProjectID: ownOther}, {Name: "foreign-address", ProjectID: ownForeign}, {Name: "projectless-address"}}}
			if err := state.Write(state.DefaultPath(root), &sf); err != nil {
				t.Fatal(err)
			}
			keep := map[string][]byte{}
			const unknown = "missing-project"
			for i, p := range []string{ownProject, ownOther, ownProject, ownOther, ownProject, ownOther, ownForeign, "", unknown, ownForeign, ""} {
				in := intent.Intent{ID: fmt.Sprintf("%016x", i+1), ProjectID: p, Tool: "disk_create", Name: fmt.Sprintf("record-%d", i), Ended: true, Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng)}
				if i == 1 || i == 6 || i == 7 {
					in.Tool = "pg_delete"
					in.Target = "id=" + []string{1: resGone, 6: resForeign, 7: resMine}[i]
				}
				if i == 5 || i >= 9 {
					in.Tool = "pg_create"
				}
				path := writeDiagnosticIntent(t, dirs[i%2], in)
				if i >= 6 {
					data, err := os.ReadFile(path)
					if err != nil {
						t.Fatal(err)
					}
					keep[path] = data
				}
			}
			path := filepath.Join(dirs[0], "foreign-format-marker.json")
			if err := os.WriteFile(path, []byte("bad"), 0600); err != nil {
				t.Fatal(err)
			}
			raw, failed := r.handlers["doctor"](t.Context(), nil)
			if failed == active {
				t.Fatalf("active=%v error=%v: %s", active, failed, raw)
			}
			var ans struct{ Checks []DoctorCheck }
			if err := json.Unmarshal([]byte(raw), &ans); err != nil {
				t.Fatal(err)
			}
			pending, closed := 0, 0
			for _, c := range ans.Checks {
				if c.Name == "pending operation" {
					pending++
					if c.Status == CheckOK {
						closed++
					}
				}
			}
			reqs := strings.Join(cloud.log(), "\n")
			if strings.Count(reqs, "/v1/clusters/"+resGone) != 1 || strings.Contains(reqs, resForeign) || strings.Contains(reqs, "/v1/clusters/"+resMine) || strings.Contains(reqs, "/v3/projects") {
				t.Fatalf("doctor resource reads: %s", reqs)
			}
			if !slices.Equal(clusterPages, []string{ownOther}) {
				t.Fatalf("doctor project list reads: %v", clusterPages)
			}
			if pending != 6 || closed != 1 || !strings.Contains(raw, "record-5") || !strings.Contains(raw, "allowed-address") {
				t.Fatalf("doctor omitted admitted records: checks=%d closed=%d: %s", pending, closed, raw)
			}
			for _, secret := range []string{"foreign-address", "projectless-address", "wrong-root", "foreign-format-marker", "record-6", "record-7", "record-8", ownForeign, root, "key scope", "check it there"} {
				if strings.Contains(raw, secret) {
					t.Fatalf("doctor disclosed %q: %s", secret, raw)
				}
			}
			for path, before := range keep {
				after, err := os.ReadFile(path)
				if err != nil || !bytes.Equal(before, after) {
					t.Fatalf("doctor changed excluded receipt %s", path)
				}
			}
		})
	}
}

func TestDoctorVMAccessReceipts(t *testing.T) {
	const ownerID = "00000000000000000000000000000001"
	const foreignID = "00000000000000000000000000000002"
	const otherKeyID = "00000000000000000000000000000003"
	const otherAllowedID = "00000000000000000000000000000004"
	const intentID = "0000000000000001"
	for _, mode := range []string{"unrestricted", "restricted", "unavailable default"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("CLOUDRU_CONFIG_DIR", t.TempDir())
			setDiagnosticProbe(t, reachableProbe())
			r := ownerRegistry(t, &ownerFake{}, false, ownProject, ownOther)
			if mode != "unrestricted" {
				r.SetProjectPolicy(projectscope.New([]string{ownProject, ownOther}))
			}
			eng, err := r.newEngine(nil)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "unavailable default" {
				factory := r.newEngine
				r.newEngine = func(over map[string]any) (*engine.Engine, error) {
					if over["ProjectID"] == nil {
						return nil, ErrProjectNotAllowed
					}
					return factory(over)
				}
			}
			root, _ := r.stateDir()
			in := intent.Intent{ID: intentID, Tool: "provision", ProjectID: ownProject, Name: stringArg(ownerObject(resMine), "name"), Ended: true, Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng)}
			writeDiagnosticIntent(t, intent.Dir(root), in)
			sf := &state.File{}
			sf.NoteVMAccess(ownerID, ownProject, filepath.Join(root, "private-receipt-name"), intentID, eng.Maker())
			sf.NoteVMAccess(foreignID, ownForeign, "foreign-name", intentID, eng.Maker())
			sf.NoteVMAccess(otherKeyID, ownProject, "different-key", intentID, state.NewMaker("", "other-key"))
			sf.NoteVMAccess(otherAllowedID, ownOther, "other-allowed-vm", intentID, eng.Maker())
			if err := state.Write(state.DefaultPath(root), sf); err != nil {
				t.Fatal(err)
			}
			if mode == "restricted" {
				other := in
				other.ProjectID = ownOther
				if hint := r.pendingAccessHint(other, eng); hint != "" {
					t.Fatalf("receipt for a second allowed project with the same owner and intent: %s", hint)
				}
			}

			// A resolved VM and a pending access file have separate checks.
			raw, failed := r.handlers["doctor"](t.Context(), nil)
			var ans struct{ Checks []DoctorCheck }
			if err := json.Unmarshal([]byte(raw), &ans); err != nil {
				t.Fatal(err)
			}
			wantAccess := mode != "unavailable default"
			var access, settled bool
			for _, c := range ans.Checks {
				ref := strings.Contains(c.Detail, "vm-access/"+ownerID+".txt")
				if c.Name == "VM access" {
					if access || c.Status != CheckWarn || !ref {
						t.Fatalf("unexpected VM access warning: %+v", c)
					}
					access = true
				}
				if c.Name == "pending operation" {
					settled = c.Status == CheckOK && ref != wantAccess
				}
			}
			if failed == wantAccess || access != wantAccess || !settled {
				t.Fatalf("unexpected VM access diagnostics: %s", raw)
			}
			if count := strings.Count(raw, "vm-access/"+ownerID+".txt"); count != 1 {
				t.Fatalf("expected VM access path once, got %d in %s", count, raw)
			}
			if strings.Contains(raw, foreignID) || strings.Contains(raw, otherKeyID) || strings.Contains(raw, otherAllowedID) ||
				!strings.Contains(raw, ownerID) || strings.Contains(raw, "private-receipt-name") != (mode == "unrestricted") {
				t.Fatalf("receipt details in %s diagnostics: %s", mode, raw)
			}
		})
	}
}

func TestProjectDoctorErrors(t *testing.T) {
	const posix = "/private/proxy-operator/private.key"
	const windows = `C:\Users\proxy-operator\credentials.yaml`
	r := ownerRegistry(t, &ownerFake{}, true, ownProject)
	factory := r.newEngine
	r.newEngine = func(over map[string]any) (*engine.Engine, error) {
		e, err := factory(over)
		if err == nil {
			e.Config.Warnings = []string{posix, windows, ownForeign}
		}
		return e, err
	}
	setDiagnosticProbe(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("resolver details " + posix + " " + windows)
	}))
	raw, failed := r.handlers["doctor"](t.Context(), nil)
	var ans struct{ Checks []DoctorCheck }
	if !failed || json.Unmarshal([]byte(raw), &ans) != nil {
		t.Fatalf("doctor verdict: %s", raw)
	}
	found := map[string]bool{}
	for _, c := range ans.Checks {
		if strings.Contains(c.Detail, posix) || strings.Contains(c.Detail, windows) || strings.Contains(c.Detail, ownForeign) {
			t.Errorf("local detail in %s: %s", c.Name, c.Detail)
		}
		if c.Name == "config" && c.Status == CheckWarn || strings.HasSuffix(c.Name, "API") && c.Status == CheckFail {
			found[c.Name] = true
		}
	}
	if len(found) != 3 {
		t.Fatalf("missing config or probe diagnosis: %s", raw)
	}
	if c := r.probe(t.Context(), "IAM API", ":%"+posix, false); c.Status != CheckFail || strings.Contains(c.Detail, posix) {
		t.Fatalf("invalid probe URL: %+v", c)
	}
}

func TestProjectDiagnosticsIAM(t *testing.T) {
	for _, tool := range []string{"doctor", "whoami"} {
		for _, scenario := range []string{"valid", "401", "revoked"} {
			t.Run(tool+"/"+scenario, func(t *testing.T) {
				at(t, "2026-11-05T12:00:00Z")
				setDiagnosticProbe(t, reachableProbe())
				w := &rolesWorld{perms: `[{"role_name":"test-role","enabled":true}]`, keys: keysOf("2026-12-05T00:00:00Z")}
				tp := &forgetToken{subToken: subToken{"sa-1"}, revoked: scenario == "revoked"}
				switch scenario {
				case "401":
					w.status = http.StatusUnauthorized
				case "revoked":
					w.keys = `[{"id":"other","keyId":"OTHER"}]`
				}
				r := rolesRegistry(t, w, rolesProject, tp)
				r.SetProjectPolicy(projectscope.New([]string{rolesProject}))
				httpretry.DefaultBase = roundTripFunc(func(req *http.Request) (*http.Response, error) {
					if req.URL.Path == "/v3/projects" {
						t.Fatalf("unexpected organization inventory: %s", req.URL)
					}
					return w.RoundTrip(req)
				})
				raw, failed := r.handlers[tool](t.Context(), nil)
				if failed != (scenario != "valid") || strings.Contains(raw, "visible_projects") || strings.Contains(raw, "key scope") || len(w.asked) != 1 {
					t.Fatalf("IAM diagnostics: %s", raw)
				}
				if !failed && (!strings.Contains(raw, "test-role") || !strings.Contains(raw, "2026-12-05") || w.keyAsks != 1) {
					t.Fatalf("missing roles/term: %s", raw)
				}
				if failed && !strings.Contains(raw, "AUTH_FAILED") {
					t.Fatalf("IAM refusal: %s", raw)
				}
			})
		}
	}
}

func TestProjectOrgPages(t *testing.T) {
	for _, status := range []int{200, 403} {
		for _, active := range []bool{false, true} {
			t.Run(fmt.Sprintf("status%d-active%v", status, active), func(t *testing.T) {
				r := ownerRegistry(t, &ownerFake{}, true, ownProject, ownOther)
				r.SetProjectPolicy(projectscope.New([]string{ownProject, ownOther}))
				factory := r.newEngine
				r.newEngine = func(o map[string]any) (*engine.Engine, error) {
					if !active && o["ProjectID"] == nil {
						return nil, ErrProjectNotAllowed
					}
					return factory(o)
				}
				pages := 0
				httpretry.DefaultBase = &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
					if req.URL.Path != "/v3/projects" {
						t.Fatal(req.URL)
					}
					pages++
					if status != 200 {
						w.WriteHeader(status)
						fmt.Fprint(w, `{"message":"forbidden"}`)
						return true
					}
					if req.URL.Query().Get("page_token") == "" {
						fmt.Fprintf(w, `{"projects":[{"id":%q},{"id":%q}],"next_page_token":"next"}`, ownForeign, ownProject)
					} else {
						fmt.Fprintf(w, `{"projects":[{"id":%q}]}`, ownOther)
					}
					return true
				}}
				m, raw, failed := callNamed(t, r, "org_projects", nil)
				expected := ""
				if active {
					expected = ownProject
				}
				if failed || m["active"] != expected || strings.Contains(raw, ownForeign) {
					t.Fatalf("organization project active/scope: %s", raw)
				}
				if status == 200 {
					if pages != 2 || !strings.Contains(raw, ownOther) || !strings.Contains(raw, ownProject) {
						t.Fatalf("missing authorized project on second page: %s", raw)
					}
				} else if projects, ok := m["projects"]; !ok || projects != nil || pages != 1 {
					t.Fatalf("unavailable organization inventory: %s", raw)
				}
			})
		}
	}
}

func TestProjectDiagnosticEngineRequiresTheSelectedProject(t *testing.T) {
	for _, fallback := range []string{"nil", "different", "admitted"} {
		t.Run(fallback, func(t *testing.T) {
			w := &rolesWorld{perms: twoPerms, keys: keysOf("2026-12-05T00:00:00Z")}
			r := rolesRegistry(t, w, rolesProject, subToken{"sa-1"})
			factory := r.newEngine
			r.SetProjectPolicy(projectscope.New([]string{rolesProject, ownOther}))
			r.newEngine = func(o map[string]any) (*engine.Engine, error) {
				if o["ProjectID"] == nil {
					return nil, ErrProjectNotAllowed
				}
				switch fallback {
				case "nil":
					return nil, nil
				case "different":
					eng, err := factory(o)
					eng.Config.ProjectID = ownForeign
					return eng, err
				}
				return factory(o)
			}
			m, raw, failed := callNamed(t, r, "whoami", nil)
			if fallback != "admitted" {
				if !failed || len(w.asked) > 0 || strings.Contains(raw, ownForeign) {
					t.Fatalf("invalid fallback engine: %s (%v)", raw, w.asked)
				}
				return
			}
			if failed || m["project_id"] != "" || m["roles_project_id"] != rolesProject || len(w.asked) != 1 {
				t.Fatalf("fallback IAM project: %s", raw)
			}
		})
	}
}

func TestProjectHistoryLimits(t *testing.T) {
	checkAt(t)
	r, root := historyRegistry(t, true)
	dir := history.DirOf(intent.Dir(root))
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	appendRows := func(project string, start, count int) {
		t.Helper()
		f, err := os.OpenFile(filepath.Join(dir, "2026-11-17.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		enc := json.NewEncoder(f)
		for n := start; n < start+count; n++ {
			id := fmt.Sprintf("%016x", n)
			err = enc.Encode(history.Line{Format: history.Format, Time: "2026-11-17T10:00:00Z", IntentID: id, ProjectID: project, Tool: "disk_create", ResourceID: id, Outcome: history.Created})
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	appendRows("p", 0, historyMax)
	_, before := callHistory(t, r, nil)
	appendRows("other", 2000, historyMax+5)
	_, after := callHistory(t, r, nil)
	if before != after || strings.Contains(after, "truncated") {
		t.Fatal("unadmitted rows affected the journal window")
	}
	appendRows("p", historyMax, 2)
	a, raw := callHistory(t, r, nil)
	for _, lines := range [][]historyLine{a.Lines, a.Live} {
		if len(lines) != historyMax || lines[0].IntentID != "0000000000000002" || lines[historyMax-1].IntentID != fmt.Sprintf("%016x", historyMax+1) {
			t.Fatalf("incorrect admitted inventory window of %d rows", len(lines))
		}
	}
	if !a.Truncated || !strings.Contains(raw, `"live_truncated": true`) {
		t.Fatal("missing truncation of admitted rows")
	}
}

func TestProjectDoctorSharedFileDiagnostics(t *testing.T) {
	t.Setenv("CLOUDRU_CONFIG_DIR", t.TempDir())
	root := t.TempDir()
	r := ownerRegistry(t, &ownerFake{}, true, ownProject)
	r.SetStateDir(root)
	eng, err := r.newEngine(nil)
	if err != nil {
		t.Fatal(err)
	}
	before, _ := r.doctorRecords(t.Context(), root, eng, ownProject)
	if len(before) != 1 || before[0].Detail == "" {
		t.Fatalf("expected operator guidance about local files, got %+v", before)
	}
	for _, dir := range intent.Dirs(root) {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"foreign-1.json", "foreign-2.json"} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte("unknown record"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		l := history.Line{Time: clock.Now().UTC().Format(time.RFC3339), IntentID: "a000000000000001", ProjectID: ownForeign, Tool: "disk_create", Outcome: history.Unknown}
		if err := history.Append(history.DirOf(dir), l); err != nil {
			t.Fatal(err)
		}
	}
	after, _ := r.doctorRecords(t.Context(), root, eng, ownProject)
	if toJSON(before) != toJSON(after) {
		t.Fatalf("unattributed files changed doctor checks: %+v", after)
	}
}

func TestProjectDiagnosticFailureDetails(t *testing.T) {
	const privatePath = `C:\Users\operator\credentials.yaml`
	for _, step := range []string{"configuration", "token"} {
		t.Run(step, func(t *testing.T) {
			setDiagnosticProbe(t, reachableProbe())
			r := ownerRegistry(t, &ownerFake{}, true, ownProject)
			r.SetProjectPolicy(projectscope.New([]string{ownProject}))
			factory := r.newEngine
			r.newEngine = func(o map[string]any) (*engine.Engine, error) {
				if step == "configuration" {
					return nil, &os.PathError{Op: "open", Path: privatePath, Err: os.ErrPermission}
				}
				eng, err := factory(o)
				if err == nil {
					eng.Auth = diagnosticTokenError{path: privatePath}
				}
				return eng, err
			}
			for _, name := range []string{"doctor", "whoami"} {
				m, raw, failed := callNamed(t, r, name, nil)
				if !failed || !strings.Contains(raw, "hint") || m["reason"] == "" || strings.Contains(raw, "credentials.yaml") {
					t.Errorf("local %s failure in %s: %s", step, name, raw)
				}
			}
		})
	}
}

type diagnosticTokenError struct{ path string }

func (e diagnosticTokenError) Token(context.Context) (auth.Token, error) {
	return auth.Token{}, &os.PathError{Op: "open", Path: e.path, Err: os.ErrPermission}
}
