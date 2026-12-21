// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

type pgBackupWorld struct {
	mu                           sync.Mutex
	cluster, operation, resource string
	before, after                []map[string]any
	afterSeq                     [][]map[string]any
	afterStatusSeq               []int
	afterErrSeq                  []error
	postStatus, listStatus       int
	posts, operationReads        int
	listReadsAfterPost           int
	onAfterList                  func(req *http.Request) (*http.Response, error)
	fallback                     http.RoundTripper
}

func (w *pgBackupWorld) RoundTrip(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	switch {
	case req.URL.Host == "postgresql.api.cloud.ru" && req.URL.Path == "/v1/clusters/"+w.cluster+"/backups":
		if req.Method == http.MethodPost {
			w.mu.Lock()
			w.posts++
			postStatus := w.postStatus
			op, res := w.operation, w.resource
			w.mu.Unlock()
			if postStatus != 0 {
				rec.WriteHeader(postStatus)
			}
			_ = json.NewEncoder(rec).Encode(map[string]any{"id": op, "resource_id": res})
		} else {
			w.mu.Lock()
			posted := w.posts > 0
			var onAfter func(*http.Request) (*http.Response, error)
			var items []map[string]any
			listStatus := 0
			var listErr error
			if posted {
				w.listReadsAfterPost++
				onAfter = w.onAfterList
				if len(w.afterSeq) > 0 {
					items = w.afterSeq[0]
					w.afterSeq = w.afterSeq[1:]
				} else {
					items = w.after
				}
				if len(w.afterStatusSeq) > 0 {
					listStatus = w.afterStatusSeq[0]
					w.afterStatusSeq = w.afterStatusSeq[1:]
				} else {
					listStatus = w.listStatus
				}
				if len(w.afterErrSeq) > 0 {
					listErr = w.afterErrSeq[0]
					w.afterErrSeq = w.afterErrSeq[1:]
				}
			} else {
				items = w.before
			}
			w.mu.Unlock()
			if onAfter != nil {
				return onAfter(req)
			}
			if listErr != nil {
				return nil, listErr
			}
			if listStatus != 0 {
				rec.WriteHeader(listStatus)
				if listStatus >= 400 {
					_ = json.NewEncoder(rec).Encode(map[string]any{"message": http.StatusText(listStatus)})
					break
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
		w.mu.Lock()
		w.operationReads++
		op := w.operation
		w.mu.Unlock()
		if req.URL.Path != "/v1/operations/"+op {
			rec.WriteHeader(http.StatusNotFound)
			break
		}
		_ = json.NewEncoder(rec).Encode(map[string]any{"id": op, "done": true})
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

func TestPgBackupCreateRepeatInconsistentListNoSecondPost(t *testing.T) {
	const nonUUIDOp = "op-inconsistent-1"
	const sampleBackupID = "backup-inconsistent-1"
	visible := []map[string]any{{"id": sampleBackupID, "name": "nightly", "status": "BACKUP_STATUS_STARTED"}}

	for _, bound := range []bool{false, true} {
		for _, resource := range []string{faultPGCluster, sampleBackupID} {
			for _, confirmed := range []bool{false, true} {
				mode := "unrestricted"
				if bound {
					mode = "project_bound"
				}
				idCase := "without_backup_id"
				if resource == sampleBackupID {
					idCase = "with_backup_id"
				}
				confCase := "confirmed_false"
				if confirmed {
					confCase = "confirmed_true"
				}
				t.Run(mode+"_"+idCase+"_"+confCase, func(t *testing.T) {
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
					first, firstText, firstErr := callNamed(t, r, "pg_backup_create", args)
					if firstErr || w.posts != 1 || w.operationReads != 0 || madeFiles(t, r) != 1 {
						t.Fatalf("first create: err=%v posts=%d opReads=%d made=%d text=%s",
							firstErr, w.posts, w.operationReads, madeFiles(t, r), firstText)
					}
					if first["next_tool"] != "pg_backups" {
						t.Fatalf("first create next_tool=%v, want pg_backups: %s", first["next_tool"], firstText)
					}

					// Restart registry. The first list read finds the backup; every
					// subsequent list read returns empty (eventual consistency).
					root, _ := r.stateDir()
					fresh := newReg(root)
					w.mu.Lock()
					w.after = nil
					w.afterSeq = [][]map[string]any{visible}
					w.listReadsAfterPost = 0
					w.mu.Unlock()

					repArgs := maps.Clone(args)
					repArgs["confirmed"] = confirmed
					m, repText, repErr := callNamed(t, fresh, "pg_backup_create", repArgs)
					if !repErr || m["reason"] != clierrors.CodeUsage || m["existing_id"] != sampleBackupID {
						t.Fatalf("first repeat (backup listed): err=%v reason=%v existing_id=%v text=%s",
							repErr, m["reason"], m["existing_id"], repText)
					}
					if hint, _ := m["hint"].(string); !strings.Contains(hint, "pg_backups cluster_id="+strconv.Quote(faultPGCluster)) {
						t.Fatalf("repeat hint did not quote cluster_id: %q", hint)
					}
					if w.posts != 1 || w.operationReads != 0 || w.listReadsAfterPost != 1 || madeFiles(t, fresh) != 1 {
						t.Fatalf("first repeat side effects: posts=%d opReads=%d listReads=%d made=%d text=%s",
							w.posts, w.operationReads, w.listReadsAfterPost, madeFiles(t, fresh), repText)
					}

					// A follow-up confirmed repeat when the list is now empty must
					// still keep the receipt and send no second POST.
					againArgs := maps.Clone(args)
					againArgs["confirmed"] = true
					m2, repText2, repErr2 := callNamed(t, fresh, "pg_backup_create", againArgs)
					if repErr2 || m2["status"] != "waiting" || m2["next_tool"] != "pg_backups" {
						t.Fatalf("second repeat (empty list): err=%v status=%v next_tool=%v text=%s",
							repErr2, m2["status"], m2["next_tool"], repText2)
					}
					if w.posts != 1 || w.operationReads != 0 || madeFiles(t, fresh) != 1 {
						t.Fatalf("second repeat sent duplicate write or lost receipt: posts=%d opReads=%d made=%d text=%s",
							w.posts, w.operationReads, madeFiles(t, fresh), repText2)
					}
				})
			}
		}
	}

	t.Run("listed_repeat_identity_and_quoting", func(t *testing.T) {
		const multilineCluster = "cluster-1\nsecond-line"
		rec := madeCall{
			Tool:   "pg_backup_create",
			Name:   "nightly",
			Target: "cluster_id=" + multilineCluster,
			ID:     sampleBackupID,
		}
		args := map[string]any{"cluster_id": faultPGCluster, "name": "nightly"}
		quotedText, quotedErr, handled := listedMadeRepeatAnswer("pg_backup_create", "nightly", args, rec, sampleBackupID, "BACKUP_STATUS_STARTED")
		if !handled || !quotedErr {
			t.Fatalf("listedMadeRepeatAnswer: handled=%v isErr=%v text=%s", handled, quotedErr, quotedText)
		}
		var quotedMap map[string]any
		if err := json.Unmarshal([]byte(quotedText), &quotedMap); err != nil {
			t.Fatalf("unmarshal: %v\n%s", err, quotedText)
		}
		hint, _ := quotedMap["hint"].(string)
		if strings.Contains(hint, "\n") || !strings.Contains(hint, "cluster_id="+strconv.Quote(multilineCluster)) {
			t.Fatalf("hint did not safely quote cluster_id: %q", hint)
		}
		// A row repeating the parent cluster ID or a different backup ID must not match.
		rec.Target = "cluster_id=" + faultPGCluster
		if _, _, matched := listedMadeRepeatAnswer("pg_backup_create", "nightly", args, rec, faultPGCluster, "BACKUP_STATUS_STARTED"); matched {
			t.Fatal("listedMadeRepeatAnswer matched parent cluster ID as backup ID")
		}
		if _, _, matched := listedMadeRepeatAnswer("pg_backup_create", "nightly", args, rec, "other-backup-id", "BACKUP_STATUS_STARTED"); matched {
			t.Fatal("listedMadeRepeatAnswer matched unrelated backup ID when receipt already carries a backup ID")
		}
	})
}

func TestPgBackupCreateRepeatCollectionNotFoundKeepsReceipt(t *testing.T) {
	const nonUUIDOp = "op-notfound-1"
	const sampleBackupID = "backup-notfound-1"
	const otherBackupID = "backup-other-1"
	matchedList := []map[string]any{{"id": sampleBackupID, "name": "nightly", "status": "BACKUP_STATUS_STARTED"}}
	mismatchList := []map[string]any{{"id": otherBackupID, "name": "nightly", "status": "BACKUP_STATUS_STARTED"}}

	readOnlyReceipt := func(t *testing.T, r *Registry) (string, []byte) {
		t.Helper()
		root, _ := r.stateDir()
		files, err := filepath.Glob(filepath.Join(MadeDir(root), "*.json"))
		if err != nil || len(files) != 1 {
			t.Fatalf("expected 1 made receipt, got %v (%v)", files, err)
		}
		data, err := os.ReadFile(files[0])
		if err != nil {
			t.Fatalf("read receipt %s: %v", files[0], err)
		}
		return files[0], data
	}

	assertSameReceipt := func(t *testing.T, r *Registry, wantPath string, wantData []byte) {
		t.Helper()
		gotPath, gotData := readOnlyReceipt(t, r)
		if gotPath != wantPath || !bytes.Equal(gotData, wantData) {
			t.Fatalf("receipt changed: got path=%q len=%d, want path=%q len=%d", gotPath, len(gotData), wantPath, len(wantData))
		}
	}

	verifyCallableBackupListStep := func(t *testing.T, r *Registry, m map[string]any, raw string, clusterID string) {
		t.Helper()
		if m["next_tool"] != "pg_backups" {
			t.Fatalf("next_tool=%v, want pg_backups: %s", m["next_tool"], raw)
		}
		nextArgs, _ := m["next_args"].(map[string]any)
		if nextArgs["cluster_id"] != clusterID {
			t.Fatalf("next_args=%v, want cluster_id=%q: %s", nextArgs, clusterID, raw)
		}
		if _, hasConfirmed := nextArgs["confirmed"]; hasConfirmed {
			t.Fatalf("next_args carried confirmed: %s", raw)
		}
		tl, ok := r.Lookup("pg_backups")
		if !ok {
			t.Fatal("missing pg_backups tool")
		}
		if err := CheckArgs(tl, maps.Clone(nextArgs)); err != nil {
			t.Fatalf("CheckArgs(pg_backups, %v) failed: %v", nextArgs, err)
		}
		if _, readText, readErr := callNamed(t, r, "pg_backups", maps.Clone(nextArgs)); readErr {
			t.Fatalf("pg_backups(%v) failed: %s", nextArgs, readText)
		}
	}

	// Sequence A: ID mismatch -> HTTP 404 on pg_backups -> empty list.
	for _, bound := range []bool{false, true} {
		for _, confirmed := range []bool{false, true} {
			mode := "unrestricted"
			if bound {
				mode = "project_bound"
			}
			confCase := "confirmed_false"
			if confirmed {
				confCase = "confirmed_true"
			}
			t.Run("seqA_mismatch_404_empty_"+mode+"_"+confCase, func(t *testing.T) {
				faultToolsIsolate(t)
				w := &pgBackupWorld{cluster: faultPGCluster, resource: sampleBackupID, operation: nonUUIDOp}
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
				first, firstText, firstErr := callNamed(t, r, "pg_backup_create", args)
				if firstErr || w.posts != 1 || w.operationReads != 0 || first["next_tool"] != "pg_backups" {
					t.Fatalf("first create: err=%v posts=%d opReads=%d text=%s", firstErr, w.posts, w.operationReads, firstText)
				}
				receiptPath, receiptData := readOnlyReceipt(t, r)

				root, _ := r.stateDir()
				fresh := newReg(root)
				w.mu.Lock()
				w.after = nil
				w.listStatus = 0
				// 1st GET (checkByListWithStatus): mismatched ID;
				// 2nd GET (pg_backups next step): HTTP 404;
				// subsequent GETs: HTTP 200 empty list.
				w.afterSeq = [][]map[string]any{mismatchList, nil}
				w.afterStatusSeq = []int{http.StatusOK, http.StatusNotFound}
				w.mu.Unlock()

				repArgs := maps.Clone(args)
				repArgs["confirmed"] = confirmed
				m1, text1, err1 := callNamed(t, fresh, "pg_backup_create", repArgs)
				if err1 || m1["status"] != "waiting" || m1["status"] == "confirmation_required" || m1["reason"] != nil {
					t.Fatalf("repeat after mismatch+404: err=%v status=%v reason=%v text=%s", err1, m1["status"], m1["reason"], text1)
				}
				if w.posts != 1 || w.operationReads != 0 || strings.Contains(text1, nonUUIDOp) {
					t.Fatalf("repeat side effects: posts=%d opReads=%d text=%s", w.posts, w.operationReads, text1)
				}
				note1, _ := m1["note"].(string)
				if note1 == "" || !strings.Contains(strings.ToLower(note1), "different id") && !strings.Contains(strings.ToLower(note1), "другим id") {
					t.Fatalf("expected uncertain ID mismatch diagnostic note, got %q: %s", note1, text1)
				}
				assertSameReceipt(t, fresh, receiptPath, receiptData)
				verifyCallableBackupListStep(t, fresh, m1, text1, w.cluster)

				// Follow-up confirmed repeat on empty list must still block a second POST.
				againArgs := maps.Clone(args)
				againArgs["confirmed"] = true
				m2, text2, err2 := callNamed(t, fresh, "pg_backup_create", againArgs)
				if err2 || m2["status"] != "waiting" || m2["status"] == "confirmation_required" || w.posts != 1 || w.operationReads != 0 {
					t.Fatalf("follow-up empty repeat: err=%v status=%v posts=%d opReads=%d text=%s",
						err2, m2["status"], w.posts, w.operationReads, text2)
				}
				assertSameReceipt(t, fresh, receiptPath, receiptData)
				verifyCallableBackupListStep(t, fresh, m2, text2, w.cluster)
			})
		}
	}

	// Sequence B: ID matches on 1st repeat -> empty list -> HTTP 404 on pg_backups -> empty list.
	for _, bound := range []bool{false, true} {
		for _, resource := range []string{faultPGCluster, sampleBackupID} {
			for _, confirmed := range []bool{false, true} {
				mode := "unrestricted"
				if bound {
					mode = "project_bound"
				}
				idCase := "without_backup_id"
				if resource == sampleBackupID {
					idCase = "with_backup_id"
				}
				confCase := "confirmed_false"
				if confirmed {
					confCase = "confirmed_true"
				}
				t.Run("seqB_match_empty_404_empty_"+mode+"_"+idCase+"_"+confCase, func(t *testing.T) {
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
					first, firstText, firstErr := callNamed(t, r, "pg_backup_create", args)
					if firstErr || w.posts != 1 || w.operationReads != 0 || first["next_tool"] != "pg_backups" {
						t.Fatalf("first create: err=%v posts=%d opReads=%d text=%s", firstErr, w.posts, w.operationReads, firstText)
					}
					receiptPath, receiptData := readOnlyReceipt(t, r)

					root, _ := r.stateDir()
					fresh := newReg(root)
					w.mu.Lock()
					w.after = nil
					w.listStatus = 0
					// 1st GET (1st repeat checkByListWithStatus): matching backup;
					// 2nd GET (2nd repeat checkByListWithStatus): empty list;
					// 3rd GET (2nd repeat pg_backups next step): HTTP 404;
					// subsequent GETs: HTTP 200 empty list.
					w.afterSeq = [][]map[string]any{matchedList, nil, nil}
					w.afterStatusSeq = []int{http.StatusOK, http.StatusOK, http.StatusNotFound}
					w.mu.Unlock()

					repArgs := maps.Clone(args)
					repArgs["confirmed"] = confirmed
					m1, text1, err1 := callNamed(t, fresh, "pg_backup_create", repArgs)
					if !err1 || m1["reason"] != clierrors.CodeUsage || m1["existing_id"] != sampleBackupID || w.posts != 1 {
						t.Fatalf("1st repeat (matched): err=%v reason=%v existing_id=%v posts=%d text=%s",
							err1, m1["reason"], m1["existing_id"], w.posts, text1)
					}
					assertSameReceipt(t, fresh, receiptPath, receiptData)

					// 2nd repeat sees empty list then HTTP 404 on pg_backups.
					m2, text2, err2 := callNamed(t, fresh, "pg_backup_create", repArgs)
					if err2 || m2["status"] != "waiting" || m2["status"] == "confirmation_required" || m2["reason"] != nil {
						t.Fatalf("2nd repeat (empty+404): err=%v status=%v reason=%v text=%s", err2, m2["status"], m2["reason"], text2)
					}
					if w.posts != 1 || w.operationReads != 0 || strings.Contains(text2, nonUUIDOp) {
						t.Fatalf("2nd repeat side effects: posts=%d opReads=%d text=%s", w.posts, w.operationReads, text2)
					}
					if note2, _ := m2["note"].(string); note2 == "" {
						t.Fatalf("2nd repeat missing uncertain-state note: %s", text2)
					}
					assertSameReceipt(t, fresh, receiptPath, receiptData)
					verifyCallableBackupListStep(t, fresh, m2, text2, w.cluster)

					// 3rd repeat with confirmed=true on empty list must still send no 2nd POST.
					againArgs := maps.Clone(args)
					againArgs["confirmed"] = true
					m3, text3, err3 := callNamed(t, fresh, "pg_backup_create", againArgs)
					if err3 || m3["status"] != "waiting" || m3["status"] == "confirmation_required" || w.posts != 1 || w.operationReads != 0 {
						t.Fatalf("3rd repeat (empty): err=%v status=%v posts=%d opReads=%d text=%s",
							err3, m3["status"], w.posts, w.operationReads, text3)
					}
					assertSameReceipt(t, fresh, receiptPath, receiptData)
					verifyCallableBackupListStep(t, fresh, m3, text3, w.cluster)
				})
			}
		}
	}
}

func TestPgBackupCreateRepeatCollectionErrorsKeepReceipt(t *testing.T) {
	const nonUUIDOp = "op-colerr-1"
	const sampleBackupID = "backup-colerr-1"
	const otherBackupID = "backup-other-colerr-1"
	matchedList := []map[string]any{{"id": sampleBackupID, "name": "nightly", "status": "BACKUP_STATUS_STARTED"}}
	mismatchList := []map[string]any{{"id": otherBackupID, "name": "nightly", "status": "BACKUP_STATUS_STARTED"}}

	readOnlyReceipt := func(t *testing.T, r *Registry) (string, []byte) {
		t.Helper()
		root, _ := r.stateDir()
		files, err := filepath.Glob(filepath.Join(MadeDir(root), "*.json"))
		if err != nil || len(files) != 1 {
			t.Fatalf("expected 1 made receipt, got %v (%v)", files, err)
		}
		data, err := os.ReadFile(files[0])
		if err != nil {
			t.Fatalf("read receipt %s: %v", files[0], err)
		}
		return files[0], data
	}

	assertSameReceipt := func(t *testing.T, r *Registry, wantPath string, wantData []byte) {
		t.Helper()
		gotPath, gotData := readOnlyReceipt(t, r)
		if gotPath != wantPath || !bytes.Equal(gotData, wantData) {
			t.Fatalf("receipt changed: got path=%q len=%d, want path=%q len=%d", gotPath, len(gotData), wantPath, len(wantData))
		}
	}

	verifyCallableBackupListStep := func(t *testing.T, r *Registry, m map[string]any, raw string, clusterID string) {
		t.Helper()
		if m["next_tool"] != "pg_backups" {
			t.Fatalf("next_tool=%v, want pg_backups: %s", m["next_tool"], raw)
		}
		nextArgs, _ := m["next_args"].(map[string]any)
		if nextArgs["cluster_id"] != clusterID {
			t.Fatalf("next_args=%v, want cluster_id=%q: %s", nextArgs, clusterID, raw)
		}
		if _, hasConfirmed := nextArgs["confirmed"]; hasConfirmed {
			t.Fatalf("next_args carried confirmed: %s", raw)
		}
		tl, ok := r.Lookup("pg_backups")
		if !ok {
			t.Fatal("missing pg_backups tool")
		}
		if err := CheckArgs(tl, maps.Clone(nextArgs)); err != nil {
			t.Fatalf("CheckArgs(pg_backups, %v) failed: %v", nextArgs, err)
		}
		if _, readText, readErr := callNamed(t, r, "pg_backups", maps.Clone(nextArgs)); readErr {
			t.Fatalf("pg_backups(%v) failed: %s", nextArgs, readText)
		}
	}

	callRepeat := func(t *testing.T, r *Registry, args map[string]any, once bool) (map[string]any, string, bool) {
		t.Helper()
		tl, ok := r.Lookup("pg_backup_create")
		if !ok {
			t.Fatal("missing pg_backup_create tool")
		}
		ctx := context.Background()
		if once {
			ctx = httpretry.Once(ctx)
		}
		text, isErr := tl.Handler(ctx, args)
		var m map[string]any
		if err := json.Unmarshal([]byte(text), &m); err != nil {
			t.Fatalf("pg_backup_create returned non-JSON: %v\n%s", err, text)
		}
		return m, text, isErr
	}

	errCases := []struct {
		name        string
		listStatus  int
		listErr     error
		once        bool
		wantErrCode string
	}{
		{
			name:        "http_403",
			listStatus:  http.StatusForbidden,
			wantErrCode: clierrors.CodeAPIError,
		},
		{
			name:        "http_500",
			listStatus:  http.StatusInternalServerError,
			wantErrCode: clierrors.CodeAPIError,
		},
		{
			name:        "transport_error",
			listErr:     errors.New("dial tcp: connection refused"),
			once:        true,
			wantErrCode: clierrors.CodeAPIUnreachable,
		},
	}

	for _, ec := range errCases {
		// Sequence A: ID mismatch -> collection error on pg_backups -> empty list.
		for _, bound := range []bool{false, true} {
			for _, confirmed := range []bool{false, true} {
				mode := "unrestricted"
				if bound {
					mode = "project_bound"
				}
				confCase := "confirmed_false"
				if confirmed {
					confCase = "confirmed_true"
				}
				t.Run("seqA_"+ec.name+"_"+mode+"_"+confCase, func(t *testing.T) {
					faultToolsIsolate(t)
					w := &pgBackupWorld{cluster: faultPGCluster, resource: sampleBackupID, operation: nonUUIDOp}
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
					first, firstText, firstErr := callNamed(t, r, "pg_backup_create", args)
					if firstErr || w.posts != 1 || w.operationReads != 0 || first["next_tool"] != "pg_backups" {
						t.Fatalf("first create: err=%v posts=%d opReads=%d text=%s", firstErr, w.posts, w.operationReads, firstText)
					}
					receiptPath, receiptData := readOnlyReceipt(t, r)

					root, _ := r.stateDir()
					fresh := newReg(root)
					w.mu.Lock()
					w.after = nil
					w.listStatus = 0
					w.afterSeq = [][]map[string]any{mismatchList, nil}
					w.afterStatusSeq = []int{http.StatusOK, ec.listStatus}
					w.afterErrSeq = []error{nil, ec.listErr}
					w.mu.Unlock()

					repArgs := maps.Clone(args)
					repArgs["confirmed"] = confirmed
					m1, text1, err1 := callRepeat(t, fresh, repArgs, ec.once)
					if err1 || m1["status"] != "waiting" || m1["reason"] != nil {
						t.Fatalf("repeat after mismatch+%s: err=%v status=%v reason=%v text=%s", ec.name, err1, m1["status"], m1["reason"], text1)
					}
					if m1["resource_status_error"] != ec.wantErrCode {
						t.Fatalf("repeat after mismatch+%s: resource_status_error=%v, want %q: %s",
							ec.name, m1["resource_status_error"], ec.wantErrCode, text1)
					}
					if w.posts != 1 || w.operationReads != 0 || strings.Contains(text1, nonUUIDOp) {
						t.Fatalf("repeat side effects: posts=%d opReads=%d text=%s", w.posts, w.operationReads, text1)
					}
					repeat1, _ := m1["repeat_of"].(map[string]any)
					if repeat1["tool"] != "pg_backup_create" || repeat1["id"] != sampleBackupID || repeat1["operation_id"] != nil {
						t.Fatalf("repeat_of=%v: %s", repeat1, text1)
					}
					note1, _ := m1["note"].(string)
					if note1 == "" || (!strings.Contains(strings.ToLower(note1), "different id") && !strings.Contains(strings.ToLower(note1), "другим id")) {
						t.Fatalf("expected uncertain ID mismatch diagnostic note, got %q: %s", note1, text1)
					}
					assertSameReceipt(t, fresh, receiptPath, receiptData)
					verifyCallableBackupListStep(t, fresh, m1, text1, w.cluster)

					// Follow-up confirmed repeat on empty list must still block a second POST.
					againArgs := maps.Clone(args)
					againArgs["confirmed"] = true
					m2, text2, err2 := callNamed(t, fresh, "pg_backup_create", againArgs)
					if err2 || m2["status"] != "waiting" || m2["reason"] != nil || w.posts != 1 || w.operationReads != 0 {
						t.Fatalf("follow-up empty repeat: err=%v status=%v reason=%v posts=%d opReads=%d text=%s",
							err2, m2["status"], m2["reason"], w.posts, w.operationReads, text2)
					}
					assertSameReceipt(t, fresh, receiptPath, receiptData)
					verifyCallableBackupListStep(t, fresh, m2, text2, w.cluster)
				})
			}
		}

		// Sequence B: ID matches on 1st repeat -> empty list -> collection error on pg_backups -> empty list.
		for _, bound := range []bool{false, true} {
			for _, resource := range []string{faultPGCluster, sampleBackupID} {
				for _, confirmed := range []bool{false, true} {
					mode := "unrestricted"
					if bound {
						mode = "project_bound"
					}
					idCase := "without_backup_id"
					if resource == sampleBackupID {
						idCase = "with_backup_id"
					}
					confCase := "confirmed_false"
					if confirmed {
						confCase = "confirmed_true"
					}
					t.Run("seqB_"+ec.name+"_"+mode+"_"+idCase+"_"+confCase, func(t *testing.T) {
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
						first, firstText, firstErr := callNamed(t, r, "pg_backup_create", args)
						if firstErr || w.posts != 1 || w.operationReads != 0 || first["next_tool"] != "pg_backups" {
							t.Fatalf("first create: err=%v posts=%d opReads=%d text=%s", firstErr, w.posts, w.operationReads, firstText)
						}
						receiptPath, receiptData := readOnlyReceipt(t, r)

						root, _ := r.stateDir()
						fresh := newReg(root)
						w.mu.Lock()
						w.after = nil
						w.listStatus = 0
						w.afterSeq = [][]map[string]any{matchedList, nil, nil}
						w.afterStatusSeq = []int{http.StatusOK, http.StatusOK, ec.listStatus}
						w.afterErrSeq = []error{nil, nil, ec.listErr}
						w.mu.Unlock()

						repArgs := maps.Clone(args)
						repArgs["confirmed"] = confirmed
						m1, text1, err1 := callNamed(t, fresh, "pg_backup_create", repArgs)
						if !err1 || m1["reason"] != clierrors.CodeUsage || m1["existing_id"] != sampleBackupID || w.posts != 1 {
							t.Fatalf("1st repeat (matched): err=%v reason=%v existing_id=%v posts=%d text=%s",
								err1, m1["reason"], m1["existing_id"], w.posts, text1)
						}
						assertSameReceipt(t, fresh, receiptPath, receiptData)

						// 2nd repeat sees empty list then collection error on pg_backups.
						m2, text2, err2 := callRepeat(t, fresh, repArgs, ec.once)
						if err2 || m2["status"] != "waiting" || m2["reason"] != nil {
							t.Fatalf("2nd repeat (empty+%s): err=%v status=%v reason=%v text=%s", ec.name, err2, m2["status"], m2["reason"], text2)
						}
						if m2["resource_status_error"] != ec.wantErrCode {
							t.Fatalf("2nd repeat (empty+%s): resource_status_error=%v, want %q: %s",
								ec.name, m2["resource_status_error"], ec.wantErrCode, text2)
						}
						if w.posts != 1 || w.operationReads != 0 || strings.Contains(text2, nonUUIDOp) {
							t.Fatalf("2nd repeat side effects: posts=%d opReads=%d text=%s", w.posts, w.operationReads, text2)
						}
						repeat2, _ := m2["repeat_of"].(map[string]any)
						if repeat2["tool"] != "pg_backup_create" || repeat2["operation_id"] != nil {
							t.Fatalf("2nd repeat repeat_of=%v: %s", repeat2, text2)
						}
						if resource == sampleBackupID {
							if repeat2["id"] != sampleBackupID {
								t.Fatalf("2nd repeat repeat_of.id=%v, want %q: %s", repeat2["id"], sampleBackupID, text2)
							}
						} else if repeat2["name"] != "nightly" || repeat2["id"] != nil {
							t.Fatalf("2nd repeat repeat_of=%v: %s", repeat2, text2)
						}
						if note2, _ := m2["note"].(string); note2 == "" {
							t.Fatalf("2nd repeat missing uncertain-state note: %s", text2)
						}
						assertSameReceipt(t, fresh, receiptPath, receiptData)
						verifyCallableBackupListStep(t, fresh, m2, text2, w.cluster)

						// 3rd repeat with confirmed=true on empty list must still send no 2nd POST.
						againArgs := maps.Clone(args)
						againArgs["confirmed"] = true
						m3, text3, err3 := callNamed(t, fresh, "pg_backup_create", againArgs)
						if err3 || m3["status"] != "waiting" || m3["reason"] != nil || w.posts != 1 || w.operationReads != 0 {
							t.Fatalf("3rd repeat (empty): err=%v status=%v reason=%v posts=%d opReads=%d text=%s",
								err3, m3["status"], m3["reason"], w.posts, w.operationReads, text3)
						}
						assertSameReceipt(t, fresh, receiptPath, receiptData)
						verifyCallableBackupListStep(t, fresh, m3, text3, w.cluster)
					})
				}
			}
		}
	}
}

func TestPgBackupCreateNonUUIDOperationResourceStatus(t *testing.T) {
	const nonUUIDOp = "op-123"
	const sampleBackupID = "backup-status-1"
	row := func(id, name, status string) map[string]any {
		m := map[string]any{"id": id, "name": name}
		if status != "" {
			m["status"] = status
		}
		return m
	}

	cases := []struct {
		name               string
		resource           string
		after              []map[string]any
		listStatus         int
		wantBackupID       string
		wantResourceStatus string
		wantStatusUntrust  bool
		wantStatusError    string
		wantStatusNote     bool
	}{
		{
			name:               "known_id_found_with_status",
			resource:           sampleBackupID,
			after:              []map[string]any{row(sampleBackupID, "nightly", "BACKUP_STATUS_STARTED")},
			wantBackupID:       sampleBackupID,
			wantResourceStatus: "BACKUP_STATUS_STARTED",
			wantStatusUntrust:  true,
		},
		{
			name:               "unknown_id_found_with_status",
			resource:           faultPGCluster,
			after:              []map[string]any{row("other-id", "automatic", "BACKUP_STATUS_COMPLETED"), row(sampleBackupID, "nightly", "BACKUP_STATUS_STARTED")},
			wantBackupID:       sampleBackupID,
			wantResourceStatus: "BACKUP_STATUS_STARTED",
			wantStatusUntrust:  true,
		},
		{
			name:               "known_id_empty_list",
			resource:           sampleBackupID,
			after:              nil,
			wantBackupID:       sampleBackupID,
			wantResourceStatus: "not_found",
			wantStatusNote:     true,
		},
		{
			name:               "unknown_id_empty_list",
			resource:           faultPGCluster,
			after:              nil,
			wantResourceStatus: "not_found",
			wantStatusNote:     true,
		},
		{
			name:            "known_id_list_error_403",
			resource:        sampleBackupID,
			listStatus:      http.StatusForbidden,
			wantBackupID:    sampleBackupID,
			wantStatusError: clierrors.ReasonGeneral,
		},
		{
			name:            "unknown_id_list_error_500",
			resource:        faultPGCluster,
			listStatus:      http.StatusInternalServerError,
			wantStatusError: clierrors.ReasonGeneral,
		},
		{
			name:            "unknown_id_ambiguous_match",
			resource:        faultPGCluster,
			after:           []map[string]any{row(sampleBackupID, "nightly", "BACKUP_STATUS_STARTED"), row("backup-status-2", "nightly", "BACKUP_STATUS_STARTED")},
			wantStatusError: clierrors.CodeAPIError,
		},
		{
			name:            "known_id_found_without_status",
			resource:        sampleBackupID,
			after:           []map[string]any{row(sampleBackupID, "nightly", "")},
			wantBackupID:    sampleBackupID,
			wantStatusError: clierrors.CodeAPIError,
			wantStatusNote:  true,
		},
	}

	t.Run("unknown_id_found_without_status", func(t *testing.T) {
		origLang := i18n.Lang()
		t.Cleanup(func() { i18n.SetLang(origLang) })
		for _, tc := range []struct {
			lang      string
			wantNote  string
			forbidSub string
			warnSub   string
		}{
			{
				lang:      i18n.EN,
				wantNote:  "the read finds the resource with no state; check the list again to follow its progress — do not create it again",
				forbidSub: "names no id",
				warnSub:   "do not create it again",
			},
			{
				lang:      i18n.RU,
				wantNote:  "чтение находит ресурс без состояния; проверьте список снова — не создавайте его повторно",
				forbidSub: "не назвал id",
				warnSub:   "не создавайте его повторно",
			},
		} {
			t.Run(tc.lang, func(t *testing.T) {
				faultToolsIsolate(t)
				i18n.SetLang(tc.lang)
				w := &pgBackupWorld{
					cluster:   faultPGCluster,
					operation: nonUUIDOp,
					resource:  faultPGCluster,
					after:     []map[string]any{row(sampleBackupID, "nightly", "")},
				}
				r := raRegistry(t, w, provision.NewCloudRuAdapter(&http.Client{Transport: w}, ""), nil)
				args := map[string]any{"name": "nightly", "cluster_id": w.cluster, "confirmed": true}
				m, text, failed := callNamed(t, r, "pg_backup_create", args)
				if failed || w.posts != 1 || w.operationReads != 0 || w.listReadsAfterPost != 1 {
					t.Fatalf("failed=%v posts=%d opReads=%d listReadsAfterPost=%d text=%s",
						failed, w.posts, w.operationReads, w.listReadsAfterPost, text)
				}
				if m["backup_id"] != sampleBackupID {
					t.Fatalf("backup_id=%v, want %q: %s", m["backup_id"], sampleBackupID, text)
				}
				if m["resource_status"] != nil || m["resource_status_error"] != clierrors.CodeAPIError {
					t.Fatalf("resource_status=%v resource_status_error=%v, want nil and %q: %s",
						m["resource_status"], m["resource_status_error"], clierrors.CodeAPIError, text)
				}
				note, _ := m["resource_status_note"].(string)
				if note != tc.wantNote {
					t.Fatalf("lang=%s resource_status_note=%q, want %q", tc.lang, note, tc.wantNote)
				}
				if strings.Contains(strings.ToLower(note), tc.forbidSub) || !strings.Contains(strings.ToLower(note), tc.warnSub) {
					t.Fatalf("lang=%s resource_status_note=%q failed forbid/warn checks", tc.lang, note)
				}
				if m["next_tool"] != "pg_backups" {
					t.Fatalf("next_tool=%v, want pg_backups: %s", m["next_tool"], text)
				}
				untrusted, _ := m["_untrusted"].([]any)
				if !slices.Contains(untrusted, any("backup_id")) {
					t.Fatalf("_untrusted=%v missing backup_id: %s", untrusted, text)
				}
			})
		}
	})

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			faultToolsIsolate(t)
			w := &pgBackupWorld{
				cluster:    faultPGCluster,
				operation:  nonUUIDOp,
				resource:   tc.resource,
				after:      tc.after,
				listStatus: tc.listStatus,
			}
			r := raRegistry(t, w, provision.NewCloudRuAdapter(&http.Client{Transport: w}, ""), nil)
			args := map[string]any{"name": "nightly", "cluster_id": w.cluster, "confirmed": true}
			m, text, failed := callNamed(t, r, "pg_backup_create", args)
			if failed || w.posts != 1 || w.operationReads != 0 || w.listReadsAfterPost != 1 {
				t.Fatalf("failed=%v posts=%d opReads=%d listReadsAfterPost=%d text=%s",
					failed, w.posts, w.operationReads, w.listReadsAfterPost, text)
			}
			if m["status"] != "backing_up" || m["operation_id"] != nil || strings.Contains(text, nonUUIDOp) {
				t.Fatalf("unexpected status or leaked op ID: %s", text)
			}
			if tc.wantBackupID != "" {
				if m["backup_id"] != tc.wantBackupID {
					t.Fatalf("backup_id=%v, want %q: %s", m["backup_id"], tc.wantBackupID, text)
				}
			} else if m["backup_id"] != nil {
				t.Fatalf("unexpected backup_id=%v: %s", m["backup_id"], text)
			}
			if m["next_tool"] != "pg_backups" {
				t.Fatalf("next_tool=%v, want pg_backups: %s", m["next_tool"], text)
			}
			nextArgs, _ := m["next_args"].(map[string]any)
			if nextArgs["cluster_id"] != w.cluster {
				t.Fatalf("next_args=%v, want cluster_id=%q: %s", nextArgs, w.cluster, text)
			}
			if _, hasConfirmed := nextArgs["confirmed"]; hasConfirmed {
				t.Fatalf("next_args carried confirmed: %s", text)
			}
			tl, ok := r.Lookup("pg_backups")
			if !ok {
				t.Fatal("missing pg_backups tool")
			}
			if err := CheckArgs(tl, maps.Clone(nextArgs)); err != nil {
				t.Fatalf("CheckArgs(pg_backups, %v) failed: %v", nextArgs, err)
			}
			if tc.wantResourceStatus != "" {
				if m["resource_status"] != tc.wantResourceStatus {
					t.Fatalf("resource_status=%v, want %q: %s", m["resource_status"], tc.wantResourceStatus, text)
				}
				if m["resource_status_error"] != nil {
					t.Fatalf("unexpected resource_status_error=%v: %s", m["resource_status_error"], text)
				}
			} else if m["resource_status"] != nil {
				t.Fatalf("unexpected resource_status=%v: %s", m["resource_status"], text)
			}
			if tc.wantStatusError != "" {
				if m["resource_status_error"] != tc.wantStatusError {
					t.Fatalf("resource_status_error=%v, want %q: %s", m["resource_status_error"], tc.wantStatusError, text)
				}
			}
			if tc.wantStatusNote {
				note, _ := m["resource_status_note"].(string)
				low := strings.ToLower(note)
				if note == "" || !(strings.Contains(low, "do not create it again") || strings.Contains(low, "не создавайте его повторно")) {
					t.Fatalf("resource_status_note=%q does not warn against duplicate create: %s", note, text)
				}
			}
			untrusted, _ := m["_untrusted"].([]any)
			hasResStatusMark := slices.Contains(untrusted, any("resource_status"))
			if hasResStatusMark != tc.wantStatusUntrust {
				t.Fatalf("_untrusted=%v has resource_status=%v, want %v: %s", untrusted, hasResStatusMark, tc.wantStatusUntrust, text)
			}
			if tc.wantBackupID != "" && !slices.Contains(untrusted, any("backup_id")) {
				t.Fatalf("_untrusted=%v missing backup_id: %s", untrusted, text)
			}
		})
	}

	t.Run("bounded_single_attempt_on_hanging_list", func(t *testing.T) {
		faultToolsIsolate(t)
		shortGoingOnLimit(t)
		var deadlineSet bool
		w := &pgBackupWorld{
			cluster:   faultPGCluster,
			operation: nonUUIDOp,
			resource:  sampleBackupID,
			onAfterList: func(req *http.Request) (*http.Response, error) {
				_, deadlineSet = req.Context().Deadline()
				select {
				case <-req.Context().Done():
					return nil, req.Context().Err()
				case <-time.After(time.Second):
					return nil, clierrors.New(clierrors.CodeAPIError, "list read did not time out", "")
				}
			},
		}
		r := raRegistry(t, w, provision.NewCloudRuAdapter(&http.Client{Transport: w}, ""), nil)
		args := map[string]any{"name": "nightly", "cluster_id": w.cluster, "confirmed": true}
		m, text, failed := callNamed(t, r, "pg_backup_create", args)
		if failed || w.posts != 1 || w.listReadsAfterPost != 1 || !deadlineSet {
			t.Fatalf("failed=%v posts=%d listReadsAfterPost=%d deadlineSet=%v text=%s",
				failed, w.posts, w.listReadsAfterPost, deadlineSet, text)
		}
		if m["status"] != "backing_up" || m["backup_id"] != sampleBackupID || m["next_tool"] != "pg_backups" {
			t.Fatalf("unexpected answer after hanging list read: %s", text)
		}
		if m["resource_status"] != nil || m["resource_status_error"] == nil {
			t.Fatalf("expected resource_status_error without resource_status: %s", text)
		}
	})
}

func TestPgBackupCreateControlCharOpWithValidResourceUUID(t *testing.T) {
	const controlOp = "op-42\nsecond line"
	const backupUUID = "33333333-3333-4333-8333-333333333333"
	leakedTokens := []string{controlOp, "op-42", "second line"}

	assertNoRawOpLeak := func(t *testing.T, label, s string) {
		t.Helper()
		for _, tok := range leakedTokens {
			if strings.Contains(s, tok) {
				t.Fatalf("%s leaked raw control-char operation_id %q: %s", label, tok, s)
			}
		}
	}

	readReceipt := func(t *testing.T, r *Registry) (string, []byte) {
		t.Helper()
		root, _ := r.stateDir()
		files, err := filepath.Glob(filepath.Join(MadeDir(root), "*.json"))
		if err != nil || len(files) != 1 {
			t.Fatalf("expected 1 made receipt, got %v (%v)", files, err)
		}
		data, err := os.ReadFile(files[0])
		if err != nil {
			t.Fatalf("read receipt %s: %v", files[0], err)
		}
		assertNoRawOpLeak(t, "made receipt", string(data))
		return files[0], data
	}

	verifyNextStep := func(t *testing.T, r *Registry, m map[string]any, raw string) {
		t.Helper()
		if m["next_tool"] != "pg_backups" {
			t.Fatalf("next_tool=%v, want pg_backups: %s", m["next_tool"], raw)
		}
		nextArgs, _ := m["next_args"].(map[string]any)
		if nextArgs["cluster_id"] != faultPGCluster {
			t.Fatalf("next_args=%v, want cluster_id=%q: %s", nextArgs, faultPGCluster, raw)
		}
		if _, hasConfirmed := nextArgs["confirmed"]; hasConfirmed {
			t.Fatalf("next_args carried confirmed: %s", raw)
		}
		tl, ok := r.Lookup("pg_backups")
		if !ok {
			t.Fatal("missing pg_backups tool")
		}
		if err := CheckArgs(tl, maps.Clone(nextArgs)); err != nil {
			t.Fatalf("CheckArgs(pg_backups, %v) failed: %v", nextArgs, err)
		}
	}

	cases := []struct {
		name               string
		after              []map[string]any
		listStatus         int
		wantResourceStatus string
		wantStatusError    string
		wantENNote         string
		wantRUNote         string
	}{
		{
			name:               "empty_list",
			after:              nil,
			wantResourceStatus: "not_found",
			wantENNote:         "the reads do not find it yet: it may still be on its way; check the list again to follow its progress — do not create it again",
			wantRUNote:         "чтение его ещё не находит: он может быть ещё в пути; проверьте список снова — не создавайте его повторно",
		},
		{
			name:            "http_404",
			listStatus:      http.StatusNotFound,
			wantStatusError: clierrors.ReasonGeneral,
			wantENNote:      "the create was accepted, but reading its current state failed; check the list again to follow its progress — do not create it again",
			wantRUNote:      "создание принято, но прочитать текущее состояние не удалось; проверьте список снова — не создавайте его повторно",
		},
		{
			name:            "http_403",
			listStatus:      http.StatusForbidden,
			wantStatusError: clierrors.ReasonGeneral,
			wantENNote:      "the create was accepted, but reading its current state failed; check the list again to follow its progress — do not create it again",
			wantRUNote:      "создание принято, но прочитать текущее состояние не удалось; проверьте список снова — не создавайте его повторно",
		},
		{
			name:            "http_500",
			listStatus:      http.StatusInternalServerError,
			wantStatusError: clierrors.ReasonGeneral,
			wantENNote:      "the create was accepted, but reading its current state failed; check the list again to follow its progress — do not create it again",
			wantRUNote:      "создание принято, но прочитать текущее состояние не удалось; проверьте список снова — не создавайте его повторно",
		},
		{
			name:            "found_without_status",
			after:           []map[string]any{{"id": backupUUID, "name": "nightly", "cluster_id": faultPGCluster}},
			wantStatusError: clierrors.CodeAPIError,
			wantENNote:      "the read finds the resource with no state; check the list again to follow its progress — do not create it again",
			wantRUNote:      "чтение находит ресурс без состояния; проверьте список снова — не создавайте его повторно",
		},
	}

	origLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(origLang) })

	for _, tc := range cases {
		for _, lang := range []string{i18n.EN, i18n.RU} {
			for _, bound := range []bool{false, true} {
				mode := "unrestricted"
				if bound {
					mode = "project_bound"
				}
				t.Run(tc.name+"_"+lang+"_"+mode, func(t *testing.T) {
					faultToolsIsolate(t)
					i18n.SetLang(lang)
					w := &pgBackupWorld{
						cluster:    faultPGCluster,
						operation:  controlOp,
						resource:   backupUUID,
						after:      tc.after,
						listStatus: tc.listStatus,
					}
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
					m, text, failed := callNamed(t, r, "pg_backup_create", args)
					if failed || w.posts != 1 || w.operationReads != 0 || w.listReadsAfterPost != 1 {
						t.Fatalf("first create: failed=%v posts=%d opReads=%d listReads=%d text=%s",
							failed, w.posts, w.operationReads, w.listReadsAfterPost, text)
					}
					assertNoRawOpLeak(t, "first create", text)
					if m["status"] != "backing_up" || m["backup_id"] != backupUUID || m["operation_id"] != nil {
						t.Fatalf("unexpected first create fields: %s", text)
					}
					verifyNextStep(t, r, m, text)
					if tc.wantResourceStatus != "" {
						if m["resource_status"] != tc.wantResourceStatus || m["resource_status_error"] != nil {
							t.Fatalf("resource_status=%v resource_status_error=%v, want %q/nil: %s",
								m["resource_status"], m["resource_status_error"], tc.wantResourceStatus, text)
						}
					} else {
						if _, hasStatus := m["resource_status"]; hasStatus {
							t.Fatalf("unexpected resource_status=%v (must not be empty string): %s", m["resource_status"], text)
						}
						if m["resource_status_error"] != tc.wantStatusError {
							t.Fatalf("resource_status_error=%v, want %q: %s", m["resource_status_error"], tc.wantStatusError, text)
						}
					}
					wantNote := tc.wantENNote
					if lang == i18n.RU {
						wantNote = tc.wantRUNote
					}
					if note, _ := m["resource_status_note"].(string); note != wantNote {
						t.Fatalf("lang=%s resource_status_note=%q, want %q: %s", lang, note, wantNote, text)
					}
					untrusted, _ := m["_untrusted"].([]any)
					for _, field := range []string{"backup_id", "next_args"} {
						if !slices.Contains(untrusted, any(field)) {
							t.Fatalf("_untrusted=%v missing %q: %s", untrusted, field, text)
						}
					}
					if slices.Contains(untrusted, any("resource_status")) {
						t.Fatalf("_untrusted=%v should not mark resource_status without cloud state: %s", untrusted, text)
					}

					line := historyOutcome("pg_backup_create", args, text)
					if line.ResourceID != backupUUID || line.OperationID != "" {
						t.Fatalf("unexpected history outcome: %+v", line)
					}
					assertNoRawOpLeak(t, "history line", line.OperationID+line.ResourceID)

					receiptPath, receiptData := readReceipt(t, r)

					// Restarted registry across collection failures (empty list, HTTP 404, 403, 500)
					// must return waiting for both confirmed=false and confirmed=true with 1 POST total.
					restartCases := []struct {
						name       string
						listStatus int
					}{
						{name: "empty_list", listStatus: 0},
						{name: "http_404", listStatus: http.StatusNotFound},
						{name: "http_403", listStatus: http.StatusForbidden},
						{name: "http_500", listStatus: http.StatusInternalServerError},
					}
					root, _ := r.stateDir()
					for _, rc := range restartCases {
						fresh := newReg(root)
						w.mu.Lock()
						w.after = nil
						w.afterSeq = nil
						w.afterStatusSeq = nil
						w.listStatus = rc.listStatus
						w.mu.Unlock()

						for _, confirmed := range []bool{false, true} {
							repArgs := maps.Clone(args)
							repArgs["confirmed"] = confirmed
							rm, repText, repErr := callNamed(t, fresh, "pg_backup_create", repArgs)
							if repErr || w.posts != 1 || w.operationReads != 0 {
								t.Fatalf("repeat %s confirmed=%v: err=%v posts=%d opReads=%d text=%s",
									rc.name, confirmed, repErr, w.posts, w.operationReads, repText)
							}
							assertNoRawOpLeak(t, "repeat "+rc.name, repText)
							if rm["status"] != "waiting" || rm["reason"] != nil {
								t.Fatalf("repeat %s confirmed=%v: status=%v reason=%v text=%s",
									rc.name, confirmed, rm["status"], rm["reason"], repText)
							}
							repeatOf, _ := rm["repeat_of"].(map[string]any)
							if repeatOf["id"] != backupUUID || repeatOf["operation_id"] != nil {
								t.Fatalf("repeat %s confirmed=%v repeat_of=%v: %s", rc.name, confirmed, repeatOf, repText)
							}
							verifyNextStep(t, fresh, rm, repText)
							gotPath, gotData := readReceipt(t, fresh)
							if gotPath != receiptPath || !bytes.Equal(gotData, receiptData) {
								t.Fatalf("repeat %s confirmed=%v mutated made receipt", rc.name, confirmed)
							}
						}
					}
				})
			}
		}
	}
}

func TestPgBackupCreateEmptyOpIDWithValidResourceUUID(t *testing.T) {
	const backupUUID = "33333333-3333-4333-8333-333333333333"
	opCases := []struct {
		name string
		opID string
	}{
		{name: "empty", opID: ""},
		{name: "whitespace", opID: " \t\n "},
	}

	origLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(origLang) })

	for _, oc := range opCases {
		for _, lang := range []string{i18n.EN, i18n.RU} {
			for _, bound := range []bool{false, true} {
				mode := "unrestricted"
				if bound {
					mode = "project_bound"
				}
				t.Run(oc.name+"_"+lang+"_"+mode, func(t *testing.T) {
					faultToolsIsolate(t)
					i18n.SetLang(lang)
					w := &pgBackupWorld{
						cluster:   faultPGCluster,
						operation: oc.opID,
						resource:  backupUUID,
					}
					r := raRegistry(t, w, provision.NewCloudRuAdapter(&http.Client{Transport: w}, ""), nil)
					if bound {
						r.SetProjectPolicy(projectscope.New([]string{raProject}))
					}
					args := map[string]any{"name": "nightly", "cluster_id": w.cluster, "confirmed": true}
					m, text, failed := callNamed(t, r, "pg_backup_create", args)
					if !failed || w.posts != 1 || w.operationReads != 0 || w.listReadsAfterPost != 1 {
						t.Fatalf("expected API_ERROR failure: failed=%v posts=%d opReads=%d listReads=%d text=%s",
							failed, w.posts, w.operationReads, w.listReadsAfterPost, text)
					}
					if m["reason"] != clierrors.CodeAPIError || m["status"] == "backing_up" {
						t.Fatalf("unexpected result for empty operation_id: %s", text)
					}
					wantErr := "the API answered no operation id"
					if lang == i18n.RU {
						wantErr = "в ответе API нет идентификатора (тип «operation»)"
					}
					if errStr, _ := m["error"].(string); !strings.Contains(errStr, wantErr) {
						t.Fatalf("lang=%s error=%q, want substring %q: %s", lang, errStr, wantErr, text)
					}
					root, _ := r.stateDir()
					files, err := filepath.Glob(filepath.Join(MadeDir(root), "*.json"))
					if err != nil || len(files) != 0 {
						t.Fatalf("expected 0 made receipts on empty operation_id, got %v (%v)", files, err)
					}
				})
			}
		}
	}
}

func TestPgBackupCreateHostileOpIDWithoutResourceUUIDKeepsNextArgsAndReceiptClean(t *testing.T) {
	for _, bound := range []bool{false, true} {
		mode := "unrestricted"
		if bound {
			mode = "project_bound"
		}
		t.Run(mode, func(t *testing.T) {
			faultToolsIsolate(t)
			w := &pgBackupWorld{
				cluster:   faultPGCluster,
				operation: hostileName,
				resource:  hostileName,
			}
			r := raRegistry(t, w, provision.NewCloudRuAdapter(&http.Client{Transport: w}, ""), nil)
			if bound {
				r.SetProjectPolicy(projectscope.New([]string{raProject}))
			}
			args := map[string]any{"name": "nightly", "cluster_id": w.cluster, "confirmed": true}
			m, text, failed := callNamed(t, r, "pg_backup_create", args)
			if failed || w.posts != 1 || w.operationReads != 0 {
				t.Fatalf("first create: failed=%v posts=%d opReads=%d text=%s", failed, w.posts, w.operationReads, text)
			}
			if m["status"] != "backing_up" || m["operation_id"] != hostileName || m["next_tool"] != "pg_backups" {
				t.Fatalf("unexpected first create response: %s", text)
			}
			if untrusted, _ := m["_untrusted"].([]any); !slices.Contains(untrusted, any("operation_id")) {
				t.Fatalf("operation_id missing from _untrusted: %s", text)
			}
			nextArgs, _ := m["next_args"].(map[string]any)
			if nextArgs["cluster_id"] != faultPGCluster {
				t.Fatalf("next_args=%v, want cluster_id=%q: %s", nextArgs, faultPGCluster, text)
			}
			if nextJSON, err := json.Marshal(nextArgs); err != nil || strings.Contains(string(nextJSON), hostileMarker) || strings.ContainsAny(string(nextJSON), "\n\r") {
				t.Fatalf("next_args leaked hostile operation id: %s", nextJSON)
			}
			tl, ok := r.Lookup("pg_backups")
			if !ok {
				t.Fatal("missing pg_backups tool")
			}
			if err := CheckArgs(tl, maps.Clone(nextArgs)); err != nil {
				t.Fatalf("CheckArgs(pg_backups, %v) failed: %v", nextArgs, err)
			}
			root, _ := r.stateDir()
			files, err := filepath.Glob(filepath.Join(MadeDir(root), "*.json"))
			if err != nil || len(files) != 1 {
				t.Fatalf("expected 1 made receipt, got %v (%v)", files, err)
			}
			data, err := os.ReadFile(files[0])
			if err != nil {
				t.Fatalf("read made receipt: %v", err)
			}
			if strings.Contains(string(data), hostileMarker) || strings.Contains(string(data), hostileName) {
				t.Fatalf("made receipt leaked hostile operation id: %s", data)
			}
		})
	}
}

func TestPgBackupCreateHostileBackupIDReceiptAndRepeat(t *testing.T) {
	const opUUID = "00000000-0000-4000-8000-0000000000e5"
	const ansiBackupID = "backup-ansi-\x1b[31mred"

	cases := []struct {
		name              string
		operation         string
		resource          string
		after             []map[string]any
		expectFirstBackup string
		expectNextTool    string
		expectOpUUID      bool
		forbidden         string
	}{
		{
			name:           "direct_response_non_uuid_op_hostile_backup_id",
			operation:      "op-1",
			resource:       hostileName,
			expectNextTool: "pg_backups",
			forbidden:      hostileMarker,
		},
		{
			name:           "direct_response_hostile_op_hostile_backup_id",
			operation:      hostileName,
			resource:       hostileName,
			expectNextTool: "pg_backups",
			forbidden:      hostileMarker,
		},
		{
			name:           "direct_response_uuid_op_ansi_backup_id",
			operation:      opUUID,
			resource:       ansiBackupID,
			expectNextTool: "pg_operation",
			expectOpUUID:   true,
			forbidden:      "backup-ansi-",
		},
		{
			name:              "list_reread_risk357_non_uuid_op_hostile_backup_id",
			operation:         "op-1",
			resource:          faultPGCluster,
			after:             []map[string]any{{"id": hostileName, "name": "nightly", "status": "BACKUP_STATUS_STARTED"}},
			expectFirstBackup: hostileName,
			expectNextTool:    "pg_backups",
			forbidden:         hostileMarker,
		},
		{
			name:              "list_reread_uuid_op_hostile_backup_id",
			operation:         opUUID,
			resource:          faultPGCluster,
			after:             []map[string]any{{"id": hostileName, "name": "nightly", "status": "BACKUP_STATUS_STARTED"}},
			expectFirstBackup: hostileName,
			expectNextTool:    "pg_operation",
			expectOpUUID:      true,
			forbidden:         hostileMarker,
		},
	}

	for _, tc := range cases {
		for _, bound := range []bool{false, true} {
			mode := "unrestricted"
			if bound {
				mode = "project_bound"
			}
			t.Run(tc.name+"_"+mode, func(t *testing.T) {
				faultToolsIsolate(t)
				w := &pgBackupWorld{
					cluster:   faultPGCluster,
					operation: tc.operation,
					resource:  tc.resource,
					after:     slices.Clone(tc.after),
				}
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
				args := map[string]any{"name": "nightly", "cluster_id": faultPGCluster, "confirmed": true}
				first, text, failed := callNamed(t, r, "pg_backup_create", args)
				if failed || w.posts != 1 {
					t.Fatalf("first create: failed=%v posts=%d text=%s", failed, w.posts, text)
				}
				if first["status"] != "backing_up" || first["next_tool"] != tc.expectNextTool {
					t.Fatalf("first create unexpected response: %s", text)
				}
				if tc.expectFirstBackup != "" {
					if first["backup_id"] != tc.expectFirstBackup {
						t.Fatalf("first create backup_id=%v, want %q: %s", first["backup_id"], tc.expectFirstBackup, text)
					}
					if untrusted, _ := first["_untrusted"].([]any); !slices.Contains(untrusted, any("backup_id")) {
						t.Fatalf("first create missing backup_id in _untrusted: %s", text)
					}
				}
				firstNextArgs, _ := first["next_args"].(map[string]any)
				assertDecodedCleanStrings(t, "first.next_args", firstNextArgs, hostileMarker, hostileName, tc.forbidden)
				tl, ok := r.Lookup(tc.expectNextTool)
				if !ok {
					t.Fatalf("missing tool %q", tc.expectNextTool)
				}
				if err := CheckArgs(tl, maps.Clone(firstNextArgs)); err != nil {
					t.Fatalf("CheckArgs(%s, %v) failed: %v", tc.expectNextTool, firstNextArgs, err)
				}

				// Inspect the DECODED made/*.json receipt on disk.
				root, _ := r.stateDir()
				mc := readSingleMadeCall(t, root)
				if mc.ID != "" {
					t.Fatalf("decoded madeCall.ID=%q, want empty", mc.ID)
				}
				if mc.OperationID != "" {
					t.Fatalf("decoded madeCall.OperationID=%q, want empty", mc.OperationID)
				}
				if mc.Next != tc.expectNextTool {
					t.Fatalf("decoded madeCall.Next=%q, want %q", mc.Next, tc.expectNextTool)
				}
				assertDecodedCleanStrings(t, "made.ID", mc.ID, hostileMarker, hostileName, tc.forbidden)
				assertDecodedCleanStrings(t, "made.OperationID", mc.OperationID, hostileMarker, hostileName, tc.forbidden)
				assertDecodedCleanStrings(t, "made.NextArgs", mc.NextArgs, hostileMarker, hostileName, tc.forbidden)
				if tc.expectOpUUID {
					if mc.NextArgs["operation_id"] != opUUID {
						t.Fatalf("decoded made.NextArgs=%v, want operation_id=%q", mc.NextArgs, opUUID)
					}
				} else if mc.NextArgs["cluster_id"] != faultPGCluster {
					t.Fatalf("decoded made.NextArgs=%v, want cluster_id=%q", mc.NextArgs, faultPGCluster)
				}

				// Simulate list lag after restart so repeat reads the saved receipt and builds repeat_of.
				w.after = nil
				fresh := newReg(root)
				for _, confirmed := range []bool{false, true} {
					again := maps.Clone(args)
					again["confirmed"] = confirmed
					m, repText, repErr := callNamed(t, fresh, "pg_backup_create", again)
					if w.posts != 1 || madeFiles(t, fresh) != 1 {
						t.Fatalf("repeat confirmed=%v: err=%v posts=%d made=%d text=%s",
							confirmed, repErr, w.posts, madeFiles(t, fresh), repText)
					}
					if bound && tc.expectOpUUID {
						// The operation remains forbidden after restart. The repeat
						// must offer a read the current server can actually run.
						denied, detail, refused := callNamed(t, fresh, tc.expectNextTool, maps.Clone(firstNextArgs))
						if !refused || denied["reason"] != clierrors.CodeConfigInvalid || w.operationReads != 0 {
							t.Fatalf("operation after restart: refused=%v reads=%d text=%s", refused, w.operationReads, detail)
						}
						step, _ := m["next_args"].(map[string]any)
						if repErr || m["status"] != "waiting" || m["next_tool"] != "pg_backups" || len(step) != 1 || step["cluster_id"] != faultPGCluster {
							t.Fatalf("repeat confirmed=%v project-bound uuid op unexpected answer: err=%v text=%s", confirmed, repErr, repText)
						}
						if _, detail, failed := callNamed(t, fresh, "pg_backups", step); failed {
							t.Fatalf("follow-up backup read: %s", detail)
						}
					} else {
						if repErr || m["status"] != "waiting" || m["next_tool"] != tc.expectNextTool {
							t.Fatalf("repeat confirmed=%v unexpected answer: err=%v text=%s", confirmed, repErr, repText)
						}
					}
					repeat, _ := m["repeat_of"].(map[string]any)
					if repeat["id"] != nil {
						t.Fatalf("repeat confirmed=%v leaked repeat_of.id=%v: %s", confirmed, repeat["id"], repText)
					}
					if tc.expectOpUUID {
						if repeat["operation_id"] != opUUID {
							t.Fatalf("repeat confirmed=%v repeat_of=%v, want operation_id=%q: %s", confirmed, repeat, opUUID, repText)
						}
					} else if repeat["name"] != "nightly" || repeat["operation_id"] != nil {
						t.Fatalf("repeat confirmed=%v repeat_of=%v: %s", confirmed, repeat, repText)
					}
					assertDecodedCleanStrings(t, "repeat.repeat_of", repeat, hostileMarker, hostileName, tc.forbidden)
					assertDecodedCleanStrings(t, "repeat.next_args", m["next_args"], hostileMarker, hostileName, tc.forbidden)
				}

				// When the backup list still reports the hostile row after restart,
				// repeat must still refuse without sending a second POST.
				if len(tc.after) > 0 {
					w.after = slices.Clone(tc.after)
					m, repText, repErr := callNamed(t, fresh, "pg_backup_create", args)
					if !repErr || w.posts != 1 || m["reason"] != clierrors.CodeUsage {
						t.Fatalf("listed repeat expected USAGE refusal with 1 POST: err=%v posts=%d text=%s", repErr, w.posts, repText)
					}
				}
			})
		}
	}
}
