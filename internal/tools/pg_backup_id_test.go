// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

type pgBackupWorld struct {
	cluster, operation, resource string
	before, after                []map[string]any
	postStatus, listStatus       int
	posts, operationReads        int
	fallback                     http.RoundTripper
}

func (w *pgBackupWorld) RoundTrip(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	switch {
	case req.URL.Host == "postgresql.api.cloud.ru" && req.URL.Path == "/v1/clusters/"+w.cluster+"/backups":
		if req.Method == http.MethodPost {
			w.posts++
			if w.postStatus != 0 {
				rec.WriteHeader(w.postStatus)
			}
			_ = json.NewEncoder(rec).Encode(map[string]any{"id": w.operation, "resource_id": w.resource})
		} else {
			items := w.before
			if w.posts > 0 {
				items = w.after
				if w.listStatus != 0 {
					rec.WriteHeader(w.listStatus)
				}
			}
			if items == nil {
				items = []map[string]any{}
			}
			_ = json.NewEncoder(rec).Encode(map[string]any{"backups": items})
		}
	case req.URL.Host == "postgresql.api.cloud.ru" && req.URL.Path == "/v1/clusters/"+w.cluster:
		_ = json.NewEncoder(rec).Encode(map[string]any{"id": w.cluster, "name": "pg-main", "project_id": raProject})
	case req.URL.Host == "postgresql.api.cloud.ru" && strings.HasPrefix(req.URL.Path, "/v1/operations/"):
		w.operationReads++
		if req.URL.Path != "/v1/operations/"+w.operation {
			rec.WriteHeader(http.StatusNotFound)
			break
		}
		_ = json.NewEncoder(rec).Encode(map[string]any{"id": w.operation, "done": true})
	case w.fallback != nil:
		return w.fallback.RoundTrip(req)
	default:
		rec.WriteHeader(http.StatusNotFound)
	}
	return rec.Result(), nil
}

func TestPgBackupCreateIdentity(t *testing.T) {
	const op = "00000000-0000-4000-8000-0000000000e1"
	const backup = "backup-1"
	row := func(id, name string) map[string]any {
		return map[string]any{"id": id, "name": name, "status": "BACKUP_STATUS_STARTED"}
	}
	target := row(backup, "nightly")
	for _, tc := range []struct {
		name, resource, wantID string
		before, after          []map[string]any
		postStatus, listStatus int
		refused, noReceipt     bool
	}{
		{name: "cluster receipt and visible copy", resource: faultPGCluster, after: []map[string]any{row("other", "automatic"), target}, wantID: backup},
		{name: "receipt without resource", after: []map[string]any{target}, wantID: backup},
		{name: "separate backup receipt", resource: backup, wantID: backup},
		{name: "operation is not a backup", resource: op},
		{name: "cluster receipt while list lags", resource: faultPGCluster},
		{name: "list refused after acceptance", resource: faultPGCluster, listStatus: http.StatusForbidden},
		{name: "two new copies of the same name", resource: faultPGCluster, after: []map[string]any{target, row("second", "nightly")}},
		{name: "ID was already listed", resource: faultPGCluster, before: []map[string]any{row(backup, "old")}, after: []map[string]any{target}},
		{name: "list repeats the parent ID", resource: faultPGCluster, after: []map[string]any{row(faultPGCluster, "nightly")}},
		{name: "list repeats the operation ID", resource: faultPGCluster, after: []map[string]any{row(op, "nightly")}},
		{name: "POST refused", postStatus: http.StatusForbidden, refused: true},
		{name: "no operation receipt and two matches", after: []map[string]any{target, row("second", "nightly")}, noReceipt: true, refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			faultToolsIsolate(t)
			w := &pgBackupWorld{cluster: faultPGCluster, operation: op, resource: tc.resource, before: tc.before, after: tc.after, postStatus: tc.postStatus, listStatus: tc.listStatus}
			if tc.noReceipt {
				w.operation = ""
			}
			r := raRegistry(t, w, provision.NewCloudRuAdapter(&http.Client{Transport: w}, ""), nil)
			args := map[string]any{"name": "nightly", "cluster_id": w.cluster, "confirmed": true}
			m, text, failed := callNamed(t, r, "pg_backup_create", args)
			id, hasID := m["backup_id"]
			if failed != tc.refused || w.posts != 1 || hasID != (tc.wantID != "") || hasID && id != tc.wantID {
				t.Fatalf("posts=%d, failed=%v, expected backup ID %q: %s", w.posts, failed, tc.wantID, text)
			}
			if tc.refused {
				return
			}
			next, _ := m["next_args"].(map[string]any)
			if m["status"] != "backing_up" || m["operation_id"] != op || m["next_tool"] != "pg_operation" || next["operation_id"] != op {
				t.Fatalf("missing accepted operation: %s", text)
			}
			if len(tc.after) > 0 && tc.wantID != "" && m["resource_status"] != target["status"] {
				t.Fatalf("missing state of the identified backup: %s", text)
			}
			line := historyOutcome("pg_backup_create", args, text)
			if line.OperationID != op || line.ResourceID != tc.wantID {
				t.Fatalf("operation and backup in history: %+v", line)
			}
		})
	}
}

func TestPgBackupCreateRepeatWhileListLags(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(map[bool]string{false: "operation only", true: "older cluster receipt"}[legacy], func(t *testing.T) {
			faultToolsIsolate(t)
			w := &pgBackupWorld{cluster: faultPGCluster, resource: faultPGCluster, operation: "00000000-0000-4000-8000-0000000000e1"}
			r := raRegistry(t, w, provision.NewCloudRuAdapter(&http.Client{Transport: w}, ""), nil)
			args := map[string]any{"name": "nightly", "cluster_id": w.cluster, "confirmed": true}
			first, text, failed := callNamed(t, r, "pg_backup_create", args)
			if failed || first["operation_id"] != w.operation || first["backup_id"] != nil {
				t.Fatalf("first create: %s", text)
			}
			if legacy {
				root, _ := r.stateDir()
				files, err := filepath.Glob(filepath.Join(MadeDir(root), "*.json"))
				if err != nil || len(files) != 1 {
					t.Fatalf("expected one receipt, got %v (%v)", files, err)
				}
				data, err := os.ReadFile(files[0])
				if err != nil {
					t.Fatal(err)
				}
				var record madeCall
				if err := json.Unmarshal(data, &record); err != nil {
					t.Fatal(err)
				}
				record.ID = w.cluster
				data, err = json.Marshal(record)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(files[0], data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			m, text, failed := callNamed(t, r, "pg_backup_create", args)
			repeat, _ := m["repeat_of"].(map[string]any)
			if failed || w.posts != 1 || w.operationReads != 1 || repeat["operation_id"] != w.operation || repeat["id"] != nil {
				t.Fatalf("repeat: posts=%d, operation reads=%d: %s", w.posts, w.operationReads, text)
			}
		})
	}

	const nonUUIDOp = "op-123"
	const sampleBackupID = "backup-nonuuid-1"
	for _, bound := range []bool{false, true} {
		for _, resource := range []string{faultPGCluster, sampleBackupID} {
			mode := "unrestricted"
			if bound {
				mode = "project_bound"
			}
			idCase := "without_backup_id"
			if resource == sampleBackupID {
				idCase = "with_backup_id"
			}
			t.Run("non_uuid_op_"+mode+"_"+idCase, func(t *testing.T) {
				faultToolsIsolate(t)
				w := &pgBackupWorld{cluster: faultPGCluster, resource: resource, operation: nonUUIDOp}
				newReg := func(stateDir string) *Registry {
					r := raRegistry(t, w, provision.NewCloudRuAdapter(&http.Client{Transport: w}, ""), nil)
					if stateDir != "" {
						r.SetStateDir(stateDir)
					}
					if bound {
						r.SetProjectPolicy(projectscope.New([]string{raProject}))
					}
					return r
				}
				r := newReg("")
				args := map[string]any{"name": "nightly", "cluster_id": w.cluster, "confirmed": true}
				first, text, failed := callNamed(t, r, "pg_backup_create", args)
				if failed || w.posts != 1 || w.operationReads != 0 {
					t.Fatalf("first create: failed=%v posts=%d opReads=%d text=%s", failed, w.posts, w.operationReads, text)
				}
				if first["operation_id"] != nil || strings.Contains(text, nonUUIDOp) {
					t.Fatalf("first create leaked non-UUID operation_id: %s", text)
				}
				if resource == sampleBackupID {
					if first["backup_id"] != sampleBackupID {
						t.Fatalf("first create backup_id=%v, want %q: %s", first["backup_id"], sampleBackupID, text)
					}
				} else if first["backup_id"] != nil {
					t.Fatalf("first create unexpected backup_id=%v: %s", first["backup_id"], text)
				}
				verifyBackupStep := func(stepReg *Registry, stepMap map[string]any, stepText string) {
					t.Helper()
					if stepMap["next_tool"] != "pg_backups" {
						t.Fatalf("next_tool=%v, want pg_backups: %s", stepMap["next_tool"], stepText)
					}
					nextArgs, _ := stepMap["next_args"].(map[string]any)
					if nextArgs["cluster_id"] != w.cluster {
						t.Fatalf("next_args=%v, want cluster_id=%q: %s", nextArgs, w.cluster, stepText)
					}
					if _, hasConfirmed := nextArgs["confirmed"]; hasConfirmed {
						t.Fatalf("next_args contains confirmed: %s", stepText)
					}
					tl, ok := stepReg.Lookup("pg_backups")
					if !ok {
						t.Fatal("missing pg_backups tool")
					}
					if err := CheckArgs(tl, maps.Clone(nextArgs)); err != nil {
						t.Fatalf("CheckArgs(pg_backups, %v) failed: %v", nextArgs, err)
					}
					if _, readText, readErr := callNamed(t, stepReg, "pg_backups", maps.Clone(nextArgs)); readErr {
						t.Fatalf("pg_backups(%v) failed: %s", nextArgs, readText)
					}
				}
				verifyBackupStep(r, first, text)
				if madeFiles(t, r) != 1 {
					t.Fatalf("expected 1 made receipt, got %d", madeFiles(t, r))
				}

				// Restarted registry must block duplicate POST for both confirmed=false and confirmed=true.
				root, _ := r.stateDir()
				fresh := newReg(root)
				for _, confirmed := range []bool{false, true} {
					again := maps.Clone(args)
					again["confirmed"] = confirmed
					m, repText, repErr := callNamed(t, fresh, "pg_backup_create", again)
					if repErr || w.posts != 1 || w.operationReads != 0 || madeFiles(t, fresh) != 1 {
						t.Fatalf("repeat confirmed=%v: err=%v posts=%d opReads=%d made=%d text=%s",
							confirmed, repErr, w.posts, w.operationReads, madeFiles(t, fresh), repText)
					}
					if m["status"] != "waiting" || strings.Contains(repText, nonUUIDOp) {
						t.Fatalf("repeat confirmed=%v unexpected answer: %s", confirmed, repText)
					}
					repeat, _ := m["repeat_of"].(map[string]any)
					if repeat["operation_id"] != nil {
						t.Fatalf("repeat confirmed=%v leaked operation_id in repeat_of: %s", confirmed, repText)
					}
					if resource == sampleBackupID {
						if repeat["id"] != sampleBackupID {
							t.Fatalf("repeat confirmed=%v repeat_of.id=%v, want %q: %s", confirmed, repeat["id"], sampleBackupID, repText)
						}
					} else if repeat["name"] != "nightly" || repeat["id"] != nil {
						t.Fatalf("repeat confirmed=%v repeat_of=%v: %s", confirmed, repeat, repText)
					}
					verifyBackupStep(fresh, m, repText)
				}
			})
		}
	}
}
