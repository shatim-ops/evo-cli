// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
)

func TestStackVMAccessSurvivesStepAndReload(t *testing.T) {
	const path = "vm-access/0123456789abcdef0123456789abcdef.txt"
	for _, outcome := range []string{"ok", "creating", "timeout", "interrupted"} {
		t.Run(outcome, func(t *testing.T) {
			stackHome(t)
			job := planJob(t, `{"name":"stack","vm":{"name":"web"}}`)
			job.ProjectID = "project-a"
			if err := job.Save(); err != nil {
				t.Fatal(err)
			}
			project, key := job.ProjectID, "owner"
			r := New(func(map[string]any) (*engine.Engine, error) {
				return &engine.Engine{Config: config.Config{ProjectID: project, KeyID: key}}, nil
			})
			r.SetStateDir(t.TempDir())
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			r.handlers["provision"] = func(ctx context.Context, args map[string]any) (string, bool) {
				if args["vm_id"] != nil {
					return toJSON(map[string]any{"vm_id": "vm-1", "status": "ok"}), false
				}
				eng, _ := r.newEngine(nil)
				noteStackVMAccess(ctx, eng, config.VMAccessID(path))
				if outcome == "interrupted" {
					cancel()
				}
				if outcome == "timeout" || outcome == "interrupted" {
					return toJSON(map[string]any{"access_file": path, "vm_id": "vm-1", "status": outcome, "error": "VM still creating"}), true
				}
				return toJSON(map[string]any{"access_file": path, "vm_id": "vm-1", "status": outcome}), false
			}
			check := func(text string) {
				t.Helper()
				m := decode(t, text)
				paths, _ := m["access_files"].(map[string]any)
				if paths["vm"] != path || m["passwords"] != nil {
					t.Errorf("missing or unsafe VM access in %s response", outcome)
				}
			}
			reply, failed := r.gated("stack_apply", r.planStackApply)(ctx, map[string]any{"job_id": job.ID, "confirmed": true})
			if failed != (outcome == "timeout") {
				t.Errorf("unexpected apply error flag %t", failed)
			}
			check(reply)
			if outcome == "creating" {
				stopped, stop := context.WithCancel(context.Background())
				stop()
				text, failed := r.handleStackStatus(stopped, map[string]any{"job_id": job.ID})
				if !failed {
					t.Fatal("canceled poll succeeded")
				}
				check(text)
			}
			status := func() (string, bool) {
				return r.handleStackStatus(context.Background(), map[string]any{"job_id": job.ID, "wait_seconds": float64(1)})
			}
			text, failed := status()
			if failed {
				t.Fatal("could not read job status")
			}
			check(text)
			key = "another-key"
			if text, _ := status(); strings.Contains(text, path) {
				t.Error("foreign key received the VM access file")
			}
			key = "owner"
			project = "project-b"
			r.SetProjectBound()
			r.SetReadOnly()
			if text, _ := status(); strings.Contains(text, path) {
				t.Error("foreign job returned the VM access file")
			}
		})
	}
}
