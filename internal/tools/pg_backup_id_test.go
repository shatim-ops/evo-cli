// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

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
	case req.URL.Host == "postgresql.api.cloud.ru" && req.URL.Path == "/v1/operations/"+w.operation:
		w.operationReads++
		_ = json.NewEncoder(rec).Encode(map[string]any{"id": w.operation, "done": true})
	case w.fallback != nil:
		return w.fallback.RoundTrip(req)
	default:
		rec.WriteHeader(http.StatusNotFound)
	}
	return rec.Result(), nil
}

func TestPgBackupCreateIdentity(t *testing.T) {
	const op = "operation-1"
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
}
