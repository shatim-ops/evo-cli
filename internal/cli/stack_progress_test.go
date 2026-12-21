// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/stack"
)

func TestStackStatusDryRunKeepsJobAndReceipts(t *testing.T) {
	for _, status := range []string{"planned", "running", "done"} {
		for _, tools := range []bool{false, true} {
			for _, yes := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/tools=%t/yes=%t", status, tools, yes), func(t *testing.T) {
					w, f := withJSONWorld(t)
					j := stack.Plan(stack.Manifest{Name: "app", Postgres: &stack.PGSpec{Name: "db", SpecID: parityPGSpec, StorageGB: 20}})
					j.Status, j.ProjectID = status, pvProject
					if status == "done" {
						j.Steps[0].Status = "done"
						j.Steps[0].ResourceID = parityVM
						j.Outputs["postgres"] = parityVM
					}
					if err := j.Save(); err != nil {
						t.Fatal(err)
					}
					path := filepath.Join(config.DataDir(w.dir), "stack-jobs", j.ID+".json")
					file, err := os.Stat(path)
					if err != nil {
						t.Fatal(err)
					}
					before := map[string]map[string][]byte{}
					for _, dir := range intent.Dirs(w.dir) {
						before[dir] = snapshotDirTreeBytes(t, dir)
					}
					args := []string{"stack", "status", j.ID, "--wait-seconds", "1"}
					if tools {
						args = []string{"tools", "call", "stack_status", "--arg", "job_id=" + j.ID, "--arg", "wait_seconds=1"}
					}
					args = append(args, "--json", "--dry-run")
					if yes {
						args = append(args, "--yes")
					}
					code, out, _ := runCLI(t, "", args...)
					var m map[string]any
					if code != 0 || json.Unmarshal([]byte(out), &m) != nil || m["status"] != status || m["job_id"] != j.ID || !strings.Contains(fmt.Sprint(m["note"]), "--dry-run") {
						t.Errorf("exit=%d status=%v note=%v, want %s snapshot with --dry-run note", code, m["status"], m["note"], status)
					}
					if n := len(f.takeWrites()); n != 0 {
						t.Errorf("cloud writes=%d, want zero", n)
					}
					if after, err := os.Stat(path); err != nil || !os.SameFile(file, after) || after.ModTime() != file.ModTime() {
						t.Error("dry run wrote the job")
					}
					for dir, snapshot := range before {
						assertTreeUnchanged(t, "dry run receipts", snapshot, snapshotDirTreeBytes(t, dir))
					}
				})
			}
		}
	}
	t.Run("confirmed job advances normally", func(t *testing.T) {
		_, f := withJSONWorld(t)
		j := stack.Plan(stack.Manifest{Name: "app", Postgres: &stack.PGSpec{Name: "db", SpecID: parityPGSpec, StorageGB: 20}})
		j.Status, j.ProjectID = "running", pvProject
		if err := j.Save(); err != nil {
			t.Fatal(err)
		}
		code, _, _ := runCLI(t, "", "stack", "status", j.ID, "--wait-seconds", "1", "--json")
		writes := f.takeWrites()
		if code != 0 || len(writes) != 1 || !strings.HasPrefix(writes[0], "POST postgresql.api.cloud.ru/v1/clusters?") {
			t.Fatalf("exit=%d writes=%d, want one database creation", code, len(writes))
		}
	})
}

func TestStackHTTPChecksVMAccessBeforeDatabaseCreation(t *testing.T) {
	for _, export := range []bool{false, true} {
		t.Run(fmt.Sprintf("export=%t", export), func(t *testing.T) {
			w, f := withJSONWorld(t)
			path := filepath.Join(config.DataDir(w.dir), "user_authorized_keys")
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(fb180UserKey+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			servers := parityServers(t)
			http := servers.http
			if export {
				http = servers.export
			}
			pg := map[string]any{"name": "db", "specification_id": parityPGSpec, "storage_gb": 20}
			vm := map[string]any{"name": "app-vm", "image": "Ubuntu 22.04", "zone": pvZone}
			m := httpDetails(t, http, "stack_plan", map[string]any{"manifest": map[string]any{"name": "app", "postgres": pg, "vm": vm}})
			id, _ := m["job_id"].(string)
			if id == "" || m["status"] != "planned" {
				t.Fatalf("plan status=%v reason=%v", m["status"], m["reason"])
			}
			if !strings.Contains(fmt.Sprint(m["warning"]), "HTTP") {
				t.Error("missing access warning in plan")
			}
			args := map[string]any{"job_id": id, "confirmed": true}
			m = httpDetails(t, http, "stack_apply", args)
			if m["reason"] != "CONFIG_INVALID" || len(f.takeWrites()) != 0 {
				t.Errorf("apply reason=%v writes=%d, want CONFIG_INVALID before any writes", m["reason"], len(f.takeWrites()))
			}
			j, err := stack.LoadJob(id)
			if err != nil {
				t.Fatal(err)
			}
			if !j.Planned() {
				t.Fatal("refusal changed the plan")
			}
			j.Status = "running"
			if err := j.Save(); err != nil {
				t.Fatal(err)
			}
			m = httpDetails(t, http, "stack_status", map[string]any{"job_id": id, "wait_seconds": 1})
			if m["status"] != "running" || !strings.Contains(fmt.Sprint(m["warning"]), "HTTP") || len(f.takeWrites()) != 0 {
				t.Errorf("poll status=%v warning=%v writes=%d", m["status"], m["warning"], len(f.takeWrites()))
			}
			m, _, failed := callStdioMCPTool(t, servers.stdio, "stack_apply", args)
			if failed || m["status"] != "running" {
				t.Fatalf("stdio status=%v reason=%v", m["status"], m["reason"])
			}
			j, err = stack.LoadJob(id)
			if err != nil {
				t.Fatal(err)
			}
			if j.Steps[1].Status != "done" || j.Outputs["vm"] == "" {
				t.Fatal("stdio did not finish VM")
			}
			f.reset()
			m = httpDetails(t, http, "stack_apply", args)
			if m["status"] != "running" || len(f.takeWrites()) != 0 {
				t.Fatalf("existing VM status=%v writes=%d", m["status"], len(f.takeWrites()))
			}
			m = httpDetails(t, http, "stack_plan", map[string]any{"manifest": map[string]any{"name": "data", "postgres": map[string]any{"name": "db2", "specification_id": parityPGSpec, "storage_gb": 20}}})
			m = httpDetails(t, http, "stack_apply", map[string]any{"job_id": m["job_id"], "confirmed": true})
			writes := f.takeWrites()
			if m["status"] != "running" || len(writes) != 1 || !strings.HasPrefix(writes[0], "POST postgresql.api.cloud.ru/v1/clusters?") {
				t.Fatalf("without VM status=%v reason=%v writes=%d", m["status"], m["reason"], len(writes))
			}
		})
	}
}
