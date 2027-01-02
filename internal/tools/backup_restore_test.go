// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

const (
	brBackup = "00000000-0000-4000-8000-0000000000f1"
	brSource = "00000000-0000-4000-8000-0000000000f2"
	brZone   = "00000000-0000-4000-8000-0000000000f3"
)

// restoreWorld is the compute API of backup_restore: one backup of a kind
// (disk when ""), in state (created when ""), of project (raProject when
// ""); the project's disks; a restore answered by refuse (a 4xx code), lost
// (a 502 after the disk is made) or taken, making a disk in made (available
// when "") — or none, never; dup makes a second disk of the name.
type restoreWorld struct {
	mu                sync.Mutex
	kind, state, proj string
	backupType        string
	made              string
	refuse            string
	lost, never, dup  bool
	disks             []map[string]any
	restores          int
	sent              map[string]any
	// card replaces the backup's card the world answers, when set: a card
	// the platform may give unlike its specification.
	card string
	// list is the list of the project's backups the world answers; none
	// when empty.
	list string
	// failDisksAfter: the lists of disks after the first failDisksAfter
	// are answered 503; 0 for none.
	failDisksAfter, diskReads int
	// dir is the directory of the state of every call on the world: the
	// records of the calls (D92) live there, as evo\'s beside its state.
	dir string
}

func (w *restoreWorld) RoundTrip(r *http.Request) (*http.Response, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	rec := httptest.NewRecorder()
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/backups/"+brBackup:
		_, _ = rec.WriteString(w.backup())
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/backups":
		list := w.list
		if list == "" {
			// The live form (cloud-e2e 226): the list names the zone of the
			// backup's disk, flat.
			list = `{"items":[{"id":"` + brBackup + `","name":"before-change","resource":{"resource_id":"` + brSource + `","resource_type":"disk",` +
				`"resource_state":{"name":"data","size":10,"availability_zone_id":"` + brZone + `"}}}],"total":1}`
		}
		_, _ = rec.WriteString(list)
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/disks":
		if w.failDisksAfter > 0 && w.restores > 0 && w.diskReads >= w.failDisksAfter {
			rec.WriteHeader(http.StatusServiceUnavailable)
			break
		}
		if w.restores > 0 {
			w.diskReads++
		}
		items := append([]map[string]any{}, w.disks...)
		b, _ := json.Marshal(map[string]any{"items": items, "total": len(items)})
		_, _ = rec.Write(b)
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/disk-types":
		_, _ = rec.WriteString(`{"items":[{"id":"t-ssd","name":"SSD"},{"id":"t-hdd","name":"HDD"}],"total":2}`)
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/backups/"+brBackup+"/action":
		w.restores++
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &w.sent)
		if w.refuse != "" {
			rec.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = rec.WriteString(`[{"code":"` + w.refuse + `","message":"refused"}]`)
			break
		}
		if !w.never {
			name := w.sent["resource"].(map[string]any)["target_config"].(map[string]any)["name"]
			st := w.made
			if st == "" {
				st = "available"
			}
			for i := 0; i <= boolInt(w.dup); i++ {
				w.disks = append(w.disks, map[string]any{"id": "new-" + strconv.Itoa(len(w.disks)), "name": name, "state": st, "size": float64(10)})
			}
		}
		if w.lost {
			rec.WriteHeader(http.StatusBadGateway)
			break
		}
		rec.WriteHeader(http.StatusCreated)
		_, _ = rec.WriteString(w.backup())
	default:
		rec.WriteHeader(http.StatusNotFound)
	}
	return rec.Result(), nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (w *restoreWorld) backup() string {
	if w.card != "" {
		return w.card
	}
	kind, st, proj := w.kind, w.state, w.proj
	if kind == "" {
		kind = "disk"
	}
	if st == "" {
		st = "created"
	}
	if proj == "" {
		proj = raProject
	}
	typ := w.backupType
	if typ == "" {
		typ = "SSD"
	}
	// The card as the platform gives it (cloud-e2e 226, opsevo; the
	// catalogue of the answers of run 44094405740): the size of the disk,
	// and no zone — the list names it — and no resource_exists.
	return `{"id":"` + brBackup + `","project_id":"` + proj + `","name":"before-change","state":"` + st + `","type":"full","size":10240,"created_at":"2026-11-12T10:00:00Z",` +
		`"resource":{"resource_id":"` + brSource + `","resource_type":"` + kind + `","resource_state":{"name":"data","size":10,` +
		`"disk_type":{"name":"` + typ + `"}}}}`
}

func restoreRegistry(t *testing.T, w *restoreWorld) *Registry {
	t.Helper()
	cloud := provision.NewCloudRuAdapter(&http.Client{Transport: w}, "")
	cloud.SetToken("fixture-test-token")
	old := httpretry.DefaultBase
	httpretry.DefaultBase = w
	t.Cleanup(func() { httpretry.DefaultBase = old })
	wait := backupRestoreWait
	backupRestoreWait = 50 * time.Millisecond // wall-clock: a fraction of the production wait, the world answers at once
	t.Cleanup(func() { backupRestoreWait = wait })
	r := New(func(map[string]any) (*engine.Engine, error) {
		var buf bytes.Buffer
		return &engine.Engine{
			Config:   config.Config{ProjectID: raProject, KeyID: "k", Secret: "s"},
			Auth:     staticToken{},
			Cloud:    cloud,
			Printer:  output.NewWithWriter(&buf, output.ModeText, false),
			Timings:  engine.Timings{VMPollInterval: time.Millisecond},
			StateDir: w.dir,
		}, nil
	})
	dir := w.dir
	if dir == "" {
		dir = t.TempDir()
	}
	r.SetStateDir(dir)
	return r
}

// stateIn gives the calls on w one directory of the state, the current one:
// evo runs in the directory of its state.
func (w *restoreWorld) stateIn(t *testing.T) *restoreWorld {
	t.Helper()
	w.dir = t.TempDir()
	t.Chdir(w.dir)
	return w
}

func backupRestore(t *testing.T, w *restoreWorld, args map[string]any) (map[string]any, string, bool) {
	t.Helper()
	a := map[string]any{"backup_id": brBackup, "name": "restored"}
	for k, v := range args {
		a[k] = v
	}
	return callNamed(t, restoreRegistry(t, w), "backup_restore", a)
}

// The preview names the new disk — its size, type and zone from the backup
// — that the backup and its disk are not changed, and its price; nothing is
// sent before the consent (axes 1 and 4).
func TestBackupRestore_Preview(t *testing.T) {
	w := &restoreWorld{}
	m, text, _ := backupRestore(t, w, nil)
	will, _ := m["will_create"].(map[string]any)
	if m["status"] != "confirmation_required" || will["size_gb"] != float64(10) || will["disk_type"] != "SSD" ||
		will["disk_type_from"] != "backup" || will["zone_id"] != brZone || will["source_disk_id"] != brSource || will["unchanged"] == nil {
		t.Fatalf("want the question naming the new disk from the backup: %s", text)
	}
	if !strings.Contains(text, "not changed") || w.restores != 0 {
		t.Errorf("the preview does not say the backup and its disk stay, or sent the restore (%d): %s", w.restores, text)
	}
	// A type asked for: from the argument; one the project has not: USAGE.
	m, text, _ = backupRestore(t, &restoreWorld{}, map[string]any{"disk_type": "HDD"})
	if will, _ := m["will_create"].(map[string]any); will["disk_type"] != "HDD" || will["disk_type_from"] != "argument" {
		t.Errorf("want the type of the argument: %s", text)
	}
	if m, text, _ = backupRestore(t, &restoreWorld{}, map[string]any{"disk_type": "nvme"}); m["reason"] != "USAGE" {
		t.Errorf("a type the project has not: want USAGE: %s", text)
	}
	// The backup's own type, gone from the project's catalogue: refused
	// before the question too, naming disk_type as the way.
	w = &restoreWorld{backupType: "legacy"}
	if m, text, _ = backupRestore(t, w, map[string]any{"confirmed": true}); m["reason"] != "USAGE" || !strings.Contains(text, "disk_type") || w.restores != 0 {
		t.Errorf("the backup's type gone: want USAGE naming disk_type, nothing sent (sent %d): %s", w.restores, text)
	}
}

func TestBackupRestore_SourceDiskPreviewNoDoubleEscape(t *testing.T) {
	for _, tc := range []struct {
		name     string
		diskName string
		diskID   string
		wantID   string
	}{
		{
			name:     "plain",
			diskName: "данные",
			diskID:   brSource,
			wantID:   `("` + brSource + `")`,
		},
		{
			name:     "newline_in_name",
			diskName: "данные\nline2",
			diskID:   brSource,
			wantID:   `("` + brSource + `")`,
		},
		{
			name:     "control_and_replacement_in_name_and_id",
			diskName: "данные\r\x1b[31m\u202e",
			diskID:   "disk-1\nfake\ufffd",
			wantID:   `("disk-1\nfake\ufffd")`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cardBytes, err := json.Marshal(map[string]any{
				"id":         brBackup,
				"project_id": raProject,
				"name":       "before-change",
				"state":      "created",
				"type":       "full",
				"size":       10240,
				"created_at": "2026-11-12T10:00:00Z",
				"resource": map[string]any{
					"resource_id":   tc.diskID,
					"resource_type": "disk",
					"resource_state": map[string]any{
						"name":      tc.diskName,
						"size":      10,
						"disk_type": map[string]any{"name": "SSD"},
					},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			w := &restoreWorld{card: string(cardBytes)}
			m, text, _ := backupRestore(t, w, nil)
			if m["status"] != "confirmation_required" {
				t.Fatalf("status = %v, want confirmation_required: %s", m["status"], text)
			}
			will, _ := m["will_create"].(map[string]any)
			if will["source_disk_name"] != tc.diskName || will["source_disk_id"] != tc.diskID {
				t.Fatalf("will_create did not preserve raw source disk values: name=%q id=%q", will["source_disk_name"], will["source_disk_id"])
			}
			rawPreview, err := json.Marshal(m["preview"])
			if err != nil {
				t.Fatal(err)
			}
			var cp engine.CreatePreview
			if err := json.Unmarshal(rawPreview, &cp); err != nil {
				t.Fatalf("unmarshal preview: %v", err)
			}
			shown := engine.ShowCreatePreview("backup_restore", cp)
			var srcLine string
			for _, line := range shown.Lines {
				if strings.HasPrefix(line, "source-disk:") {
					srcLine = line
					break
				}
			}
			if srcLine == "" {
				t.Fatalf("source-disk line not found in preview lines: %q", shown.Lines)
			}
			for _, raw := range []string{"\n", "\r", "\x1b", "\u202e", "\ufffd"} {
				if strings.Contains(srcLine, raw) {
					t.Errorf("source-disk line contains raw %q: %q", raw, srcLine)
				}
			}
			if strings.Contains(srcLine, `\"`) {
				t.Errorf("source-disk line double-escaped quotes: %q", srcLine)
			}
			want := "source-disk: " + engine.PreviewText(tc.diskName) + " " + tc.wantID
			if srcLine != want {
				t.Errorf("source-disk line = %q, want %q", srcLine, want)
			}
		})
	}
}

// With the consent: one restore, its body the new disk's name and the type,
// and the disk it made is found by its name and answered with its id.
func TestBackupRestore_RestoresAndNamesTheDisk(t *testing.T) {
	w := &restoreWorld{}
	m, text, isErr := backupRestore(t, w, map[string]any{"confirmed": true})
	if isErr || m["status"] != "created" || m["disk_id"] != "new-0" || w.restores != 1 {
		t.Fatalf("want the disk created and named after one restore (sent %d): %s", w.restores, text)
	}
	cfg := w.sent["resource"].(map[string]any)["target_config"].(map[string]any)
	if w.sent["action"] != "restore" || cfg["name"] != "restored" || cfg["disk_type_name"] != "SSD" {
		t.Errorf("the body of the restore: %v", w.sent)
	}
}

// Before the question, with nothing sent: a backup not created, of a VM, of
// another project; a name a disk of the project has.
func TestBackupRestore_RefusedBeforeTheQuestion(t *testing.T) {
	for _, c := range []struct {
		what string
		w    *restoreWorld
	}{
		{"a VM's backup", &restoreWorld{kind: "virtual_machine"}},
		{"another project's backup", &restoreWorld{proj: "00000000-0000-0000-0000-0000000000e9"}},
		{"a name taken", &restoreWorld{disks: []map[string]any{{"id": "d1", "name": "restored", "state": "available"}}}},
	} {
		for _, confirmed := range []bool{false, true} {
			m, text, isErr := backupRestore(t, c.w, map[string]any{"confirmed": confirmed})
			if !isErr || m["reason"] != "USAGE" || c.w.restores != 0 {
				t.Errorf("%s: want USAGE and nothing sent (sent %d): %s", c.what, c.w.restores, text)
			}
		}
	}
}

// A lost answer of the restore: the disk is found by its name, not asked
// for again; a refusal of the platform is its error; a restore taken whose
// disk is not listed yet is restoring with disk_list as the next step; two
// disks of the name are not chosen between (conclusion 164, У5).
func TestBackupRestore_TheAnswerByWhatTheDisksAre(t *testing.T) {
	w := &restoreWorld{lost: true}
	if m, text, isErr := backupRestore(t, w, map[string]any{"confirmed": true}); isErr || m["disk_id"] != "new-0" || w.restores != 1 {
		t.Errorf("a lost answer: want the disk found by name, one restore (sent %d): %s", w.restores, text)
	}
	w = &restoreWorld{refuse: "backup_restore_in_progress"}
	if m, text, isErr := backupRestore(t, w, map[string]any{"confirmed": true}); !isErr || m["reason"] == "USAGE" || len(w.disks) != 0 {
		t.Errorf("a refusal: want its error: %s", text)
	}
	w = &restoreWorld{never: true}
	if m, text, isErr := backupRestore(t, w, map[string]any{"confirmed": true}); isErr || m["status"] != "restoring" || m["next_tool"] != "backup_restore" {
		t.Errorf("no disk yet: want restoring and the same call next: %s", text)
	}
	w = &restoreWorld{dup: true}
	m, text, isErr := backupRestore(t, w, map[string]any{"confirmed": true})
	if ids, _ := m["disk_ids"].([]any); isErr || m["status"] != "restoring" || len(ids) != 2 || !strings.Contains(text, "Ask the person") || m["next_tool"] != nil {
		t.Errorf("two disks of the name: want both ids and the person's choice: %s", text)
	}
	w = &restoreWorld{made: "error"}
	if m, text, isErr := backupRestore(t, w, map[string]any{"confirmed": true}); !isErr || m["reason"] != "API_ERROR" || m["disk_id"] != "new-0" {
		t.Errorf("a disk in error: want API_ERROR with its id: %s", text)
	}
}

// backupRestoreStateRows is what backup_restore answers without the consent
// for a backup in each state of the specification (compute:BackupState):
// only a created backup is restored from — the question; any other state
// is a refusal before it, nothing sent. The world of the states.
var backupRestoreStateRows = map[string]string{
	"created": "confirmation_required", "creating": "USAGE", "updating": "USAGE", "error_creating": "USAGE",
	"error": "USAGE", "deleting": "USAGE", "error_deleting": "USAGE",
}

func init() {
	addStateRows(stateRowsOf, map[string]map[string]string{"backup_restore": backupRestoreStateRows})
}

func TestBackupRestore_EveryStateOfTheSpec(t *testing.T) {
	for st, want := range backupRestoreStateRows {
		w := &restoreWorld{state: st}
		m, text, _ := backupRestore(t, w, nil)
		got, _ := m["status"].(string)
		if want == "USAGE" {
			got, _ = m["reason"].(string)
		}
		if got != want || w.restores != 0 {
			t.Errorf("%s: want %s and nothing sent (sent %d): %s", st, want, w.restores, text)
		}
	}
}

// The platform took the restore and the disk is not listed yet (the probe
// of #1580, A): the calls after it send no second restore — with the
// consent or without, they answer where the restore stands, with no new
// question; the disk listed, its id; and the record then closes, so the
// name is taken as any disk's («Риск», conclusion 164, У5; У1, У2).
func TestBackupRestore_TakenAndNotListedSendsNoSecond(t *testing.T) {
	w := (&restoreWorld{never: true}).stateIn(t)
	if m, text, _ := backupRestore(t, w, map[string]any{"confirmed": true}); m["status"] != "restoring" || w.restores != 1 {
		t.Fatalf("want restoring after one restore: %s", text)
	}
	for _, confirmed := range []bool{false, true} {
		m, text, _ := backupRestore(t, w, map[string]any{"confirmed": confirmed})
		if m["status"] != "restoring" || w.restores != 1 {
			t.Errorf("confirmed=%v: want restoring and no second restore (sent %d): %s", confirmed, w.restores, text)
		}
	}
	w.mu.Lock()
	w.disks = append(w.disks, map[string]any{"id": "late", "name": "restored", "state": "available", "size": float64(10)})
	w.mu.Unlock()
	if m, text, _ := backupRestore(t, w, nil); m["status"] != "created" || m["disk_id"] != "late" || w.restores != 1 {
		t.Errorf("the disk listed: want it named, nothing sent (sent %d): %s", w.restores, text)
	}
	if m, text, _ := backupRestore(t, w, map[string]any{"confirmed": true}); m["reason"] != "USAGE" || m["existing_id"] != "late" || w.restores != 1 {
		t.Errorf("after: want the name taken by that disk: %s", text)
	}
}

// A restore taken whose disk is not listed within restoreHeldLimit: the
// call says so and leaves a second restore to the person; the record
// closes.
func TestBackupRestore_NotListedInTimeIsSaid(t *testing.T) {
	w := (&restoreWorld{never: true}).stateIn(t)
	backupRestore(t, w, map[string]any{"confirmed": true})
	old := clock.Now
	clock.Now = func() time.Time { return time.Now().Add(restoreHeldLimit + time.Minute) }
	t.Cleanup(func() { clock.Now = old })
	m, text, isErr := backupRestore(t, w, nil)
	if !isErr || m["reason"] != "NOT_FOUND" || !strings.Contains(text, "ask the person") || w.restores != 1 {
		t.Errorf("want the error that no disk came and the person's decision: %s", text)
	}
	if m, text, _ := backupRestore(t, w, nil); m["status"] != "confirmation_required" {
		t.Errorf("the record closed: want the question as for a new restore: %s", text)
	}
}

// The answer of the restore lost (the probe of #1580, B and C): the same
// call with the consent of the first sends no second restore — it asks
// the person again, in this process and in a new one (a new registry on
// the same state).
func TestBackupRestore_LostAnswerAsksAgain(t *testing.T) {
	w := (&restoreWorld{lost: true, never: true}).stateIn(t)
	if _, text, isErr := backupRestore(t, w, map[string]any{"confirmed": true}); !isErr || w.restores != 1 {
		t.Fatalf("want the lost answer's error after one restore: %s", text)
	}
	m, text, _ := callWithoutNewApproval(t, restoreRegistry(t, w), "backup_restore", map[string]any{"backup_id": brBackup, "name": "restored", "confirmed": true})
	if m["status"] != "confirmation_required" || m["interrupted"] == nil || w.restores != 1 {
		t.Errorf("the same call with its consent: want the question again, nothing sent (sent %d): %s", w.restores, text)
	}
	// The question was asked: the next consent is the person's, and is sent.
	w.never = false
	w.lost = false
	if m, text, _ := backupRestore(t, w, map[string]any{"confirmed": true}); m["status"] != "created" || w.restores != 2 {
		t.Errorf("after the question: want the restore sent: %s", text)
	}
}

// A disk of the name made before the restore was asked for is not the
// restore's (FB19I-18; «Риск», conclusion 164, У5: the name and made after
// the request). While evo waits for a restore the platform took, someone
// makes a disk of the same name: it is not answered as created — the
// answer names it as another's — and the restore's own disk, listed later
// with a time after the request, is.
func TestBackupRestore_ADiskOfTheNameMadeBeforeIsNotTheRestores(t *testing.T) {
	w := (&restoreWorld{never: true}).stateIn(t)
	if m, text, _ := backupRestore(t, w, map[string]any{"confirmed": true}); m["status"] != "restoring" {
		t.Fatalf("want restoring: %s", text)
	}
	w.mu.Lock()
	w.disks = append(w.disks, map[string]any{"id": "theirs", "name": "restored", "state": "available", "size": float64(100),
		"created_time": "2020-01-01T00:00:00Z"})
	w.mu.Unlock()
	m, text, _ := backupRestore(t, w, nil)
	if m["status"] == "created" || m["disk_id"] == "theirs" || !strings.Contains(text, "theirs") || w.restores != 1 {
		t.Errorf("a disk of the name made long before: want it not taken for the restore's, and named (sent %d): %s", w.restores, text)
	}
	w.mu.Lock()
	w.disks = append(w.disks, map[string]any{"id": "ours", "name": "restored", "state": "available", "size": float64(10),
		"created_time": time.Now().UTC().Format(time.RFC3339)})
	w.mu.Unlock()
	if m, text, _ := backupRestore(t, w, nil); m["status"] != "created" || m["disk_id"] != "ours" {
		t.Errorf("the restore's disk listed after the request: want it created: %s", text)
	}
}

// A disk named created whose time of making was not read says so: whether
// it is the restore's, evo did not check («Риск», the conclusion on
// FB19I-18, У1); one with the time read says nothing of it.
func TestBackupRestore_ADiskWithNoTimeIsSaidUnchecked(t *testing.T) {
	m, text, _ := backupRestore(t, &restoreWorld{}, map[string]any{"confirmed": true})
	if m["status"] != "created" || m["made_after_request"] != "unchecked" || !strings.Contains(text, "did not check") {
		t.Errorf("no created_time: want created, said unchecked: %s", text)
	}
	w := (&restoreWorld{never: true}).stateIn(t)
	backupRestore(t, w, map[string]any{"confirmed": true})
	w.mu.Lock()
	w.disks = append(w.disks, map[string]any{"id": "ours", "name": "restored", "state": "available", "size": float64(10),
		"created_time": time.Now().UTC().Format(time.RFC3339)})
	w.mu.Unlock()
	if m, text, _ := backupRestore(t, w, nil); m["status"] != "created" || m["made_after_request"] != nil {
		t.Errorf("the time read: want created with nothing said of it: %s", text)
	}
}

// The records of the calls are in the directory declared to the registry
// (#1578); the directory of the engine may be another, or none. A held
// restore read from the engine's was not found there: each repeat with the
// consent sent a restore of its own — a billable disk each («Риск», the
// probe on c0ccb37; release plan 1.9).
func TestBackupRestore_HeldIsReadWhereTheRecordsAre(t *testing.T) {
	for name, engDir := range map[string]func() string{
		"no directory of the engine": func() string { return "" },
		"another one":                func() string { return t.TempDir() },
	} {
		w := &restoreWorld{never: true}
		w.dir = engDir()
		r := restoreRegistry(t, w)
		r.SetStateDir(t.TempDir())
		for i := 0; i < 3; i++ {
			m, text, _ := callNamed(t, r, "backup_restore", map[string]any{"backup_id": brBackup, "name": "restored", "confirmed": true})
			if m["status"] != "restoring" {
				t.Errorf("%s, call %d: want restoring: %s", name, i+1, text)
			}
		}
		if w.restores != 1 {
			t.Errorf("%s: want one restore sent, sent %d", name, w.restores)
		}
	}
}

// A card of the backup without its disk's size or zone (no resource_state,
// or fields the specification does not have): the question named a disk
// of 0 GB in zone "" (FB19I-24 (а)). What evo cannot read it does not ask
// about: refused before the question, nothing sent. A disk type given as a
// string, not an object, is the type all the same.
func TestBackupRestore_ACardWithoutTheDisk(t *testing.T) {
	head := `{"id":"` + brBackup + `","project_id":"` + raProject + `","name":"b","state":"created","type":"full",` +
		`"resource":{"resource_id":"` + brSource + `","resource_type":"disk","resource_exists":true`
	zone := `"availability_zone":{"id":"` + brZone + `","name":"ru.AZ-1"}`
	for name, card := range map[string]string{
		"no resource_state": head + `}}`,
		"no size":           head + `,"resource_state":{"name":"data","disk_type":{"name":"SSD"},` + zone + `}}}`,
		"no zone":           head + `,"resource_state":{"name":"data","size":10,"disk_type":{"name":"SSD"}}}}`,
	} {
		w := &restoreWorld{card: card, list: `{"items":[],"total":0}`}
		m, text, isErr := backupRestore(t, w, nil)
		if !isErr || m["reason"] != "USAGE" || w.restores != 0 || strings.Contains(text, "confirmation_required") {
			t.Errorf("%s: want USAGE before the question, nothing sent: %s", name, text)
		}
		// No promise the console restores it («Риск», 188, У3).
		if hint, _ := m["hint"].(string); !strings.Contains(hint, "try the Cloud.ru console or ask Cloud.ru support") {
			t.Errorf("%s: want the hint to name the console and support as a try: %s", name, text)
		}
	}
	w := &restoreWorld{card: head + `,"resource_state":{"name":"data","size":10,"disk_type":"HDD",` + zone + `}}}`}
	m, text, _ := backupRestore(t, w, nil)
	will, _ := m["will_create"].(map[string]any)
	if m["status"] != "confirmation_required" || will["disk_type"] != "HDD" || will["disk_type_from"] != "backup" {
		t.Errorf("a disk type as a string: want it taken as the backup's type: %s", text)
	}
}

// The live form of a backup (cloud-e2e 226, opsevo, the catalogue of the
// answers of run 44094405740): the card GET /api/v1/backups/{id} names the
// size of its disk in resource.resource_state and no zone in any form; the
// list GET /api/v1/backups names it, flat, as
// resource.resource_state.availability_zone_id. The specification has an
// object availability_zone in the card, and the world was built by it:
// backup_restore refused every real backup with USAGE. The zone is read
// where the platform gives it — the card in either form, else the backup's
// item of the list — and a card in the spec's form keeps working.
func TestBackupRestore_TheZoneOfTheLiveForm(t *testing.T) {
	head := `{"id":"` + brBackup + `","project_id":"` + raProject + `","name":"b","state":"created","type":"full",` +
		`"resource":{"resource_id":"` + brSource + `","resource_type":"disk","resource_exists":true,`
	live := head + `"resource_state":{"name":"data","size":10,"disk_type":{"name":"SSD"}}}}`
	listed := `{"items":[{"id":"` + brBackup + `","name":"b","resource":{"resource_id":"` + brSource + `","resource_type":"disk",` +
		`"resource_state":{"name":"data","size":10,"availability_zone_id":"` + brZone + `"}}}],"total":1}`
	for name, w := range map[string]*restoreWorld{
		"the card without a zone, the list with it flat": {card: live, list: listed},
		"the card with the zone flat":                    {card: head + `"resource_state":{"name":"data","size":10,"disk_type":{"name":"SSD"},"availability_zone_id":"` + brZone + `"}}}`},
	} {
		m, text, _ := backupRestore(t, w, nil)
		will, _ := m["will_create"].(map[string]any)
		if m["status"] != "confirmation_required" || will["zone_id"] != brZone || will["size_gb"] != float64(10) || w.restores != 0 {
			t.Errorf("%s: want the question with the zone %s and 10 GB, nothing sent: %s", name, brZone, text)
		}
	}
	// Neither the card nor the list names the zone: refused before the
	// question, as before.
	w := &restoreWorld{card: live, list: `{"items":[{"id":"` + brBackup + `","resource":{"resource_state":{"size":10}}}],"total":1}`}
	if m, text, isErr := backupRestore(t, w, nil); !isErr || m["reason"] != "USAGE" || w.restores != 0 {
		t.Errorf("no zone anywhere: want USAGE before the question: %s", text)
	}
}

// A restored disk still being made at the limit of the wait names when evo
// last read it and how many reads failed after it (waitReads, #2216; #2338,
// as #2337).
func TestBackupRestore_AtTheLimitSaysTheReadsThatFailed(t *testing.T) {
	w := (&restoreWorld{made: "creating", failDisksAfter: 1}).stateIn(t)
	// The world fails every read after the first: the wait has to last for
	// a second read. 50 ms of restoreRegistry held one read on a loaded
	// macOS runner, and failed_reads was 0 (#2565, job 135033700195).
	// restoreRegistry sets 50 ms and gives the production wait back.
	r := restoreRegistry(t, w)
	backupRestoreWait = time.Second // wall-clock: a window for a few reads of a world that answers at once
	m, text, isErr := callNamed(t, r, "backup_restore", map[string]any{"backup_id": brBackup, "name": "restored", "confirmed": true})
	if isErr || m["status"] != "restoring" {
		t.Fatalf("want restoring at the limit: %s", text)
	}
	if m["last_read_at"] == nil || m["failed_reads"] == nil || m["failed_reads"].(float64) < 1 {
		t.Errorf("the answer at the limit does not say when evo read last and how many reads failed: %s", text)
	}
	// wait=false: evo did not wait, and the answer names no reads of a wait
	// (Qwen to #2339).
	w = (&restoreWorld{made: "creating", failDisksAfter: 1}).stateIn(t)
	m, text, _ = backupRestore(t, w, map[string]any{"confirmed": true, "wait": false})
	if _, has := m["last_read_at"]; has || m["failed_reads"] != nil {
		t.Errorf("wait=false: the answer names reads of a wait: %s", text)
	}
}

// The refusal of a VM's backup says why in words: a document of the
// development of evo is not the person's nor the agent's to read (#2348).
func TestBackupRestore_AVMBackupsRefusalNamesNoDocumentOfDevelopment(t *testing.T) {
	_, text, isErr := backupRestore(t, &restoreWorld{kind: "virtual_machine"}, map[string]any{"confirmed": true})
	if !isErr || strings.Contains(text, "docs/") {
		t.Errorf("a VM's backup: want a refusal naming no document: %s", text)
	}
}

// noTypeCard is a backup's card that names no type of its disk.
const noTypeCard = `{"id":"` + brBackup + `","project_id":"` + raProject + `","name":"before-change","state":"created","type":"full","size":10240,"created_at":"2026-11-12T10:00:00Z",` +
	`"resource":{"resource_id":"` + brSource + `","resource_type":"disk","resource_state":{"name":"data","size":10}}}`

// A backup whose card names no type of its disk, and no disk_type asked
// for: the platform picks the type, and the preview says so — it prices no
// type it does not know: billable, its price unknown (§6, axis 4; A19-10,
// #2430).
func TestBackupRestore_NoTypeIsThePlatformsAndNotPriced(t *testing.T) {
	w := &restoreWorld{card: noTypeCard}
	m, text, _ := backupRestore(t, w, nil)
	will, _ := m["will_create"].(map[string]any)
	p, _ := m["preview"].(map[string]any)
	if m["status"] != "confirmation_required" || will["disk_type_from"] != "platform" || w.restores != 0 {
		t.Fatalf("want the question saying the platform picks the type: %s", text)
	}
	if p["cost"] != nil || p["tariff_url"] == nil {
		t.Errorf("a price for a type evo does not know, or no tariff to read: %v, %v", p["cost"], p["tariff_url"])
	}
	classes, _ := p["price_classes"].([]any)
	if len(classes) != 1 {
		t.Fatalf("price classes: %v", classes)
	}
	c, _ := classes[0].(map[string]any)
	if c["class"] != "paid_unpriced" || !strings.Contains(fmt.Sprint(c["note"]), "platform") || !strings.Contains(fmt.Sprint(p["cost_note"]), "platform") {
		t.Errorf("want billable with no price, the note naming the platform's type: %v, %v", c, p["cost_note"])
	}
	// A type asked for prices the disk as before.
	m, text, _ = backupRestore(t, &restoreWorld{card: noTypeCard}, map[string]any{"disk_type": "SSD"})
	if p, _ := m["preview"].(map[string]any); p["cost"] == nil {
		t.Errorf("a type asked for: want its price: %s", text)
	}
}

// A backup not created yet is refused before the question with its state as
// the cloud gave it: "_untrusted" names it (#2458, #2463).
func TestBackupRestore_StateOfANotCreatedBackupUntrusted(t *testing.T) {
	for _, confirmed := range []bool{false, true} {
		w := &restoreWorld{state: "creating"}
		m, text, isErr := backupRestore(t, w, map[string]any{"confirmed": confirmed})
		if !isErr || m["state"] != "creating" || w.restores != 0 {
			t.Fatalf("want the refusal with the state and nothing sent: %s", text)
		}
		if !slices.Contains(stringList(m["_untrusted"]), "state") {
			t.Errorf("the state of the cloud is not in _untrusted: %s", text)
		}
	}
}
