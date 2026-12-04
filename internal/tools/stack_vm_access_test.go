// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/stack"
)

type concurrentStackVM struct {
	vmAccessCloud
	visible bool
	echoID  bool
}

func (c *concurrentStackVM) ListVMsInProject(context.Context, string) ([]*provision.VM, error) {
	if c.creates == 0 {
		return nil, nil
	}
	list := []*provision.VM{{ID: faultID(0x66), Name: "web", Status: "active", CreatedAt: time.Now(), CreationDescription: "another request"}}
	if c.visible {
		id := c.vmID()
		if c.echoID {
			id = c.createReq.ImageMetadata["linux_password"]
		}
		list = append(list, &provision.VM{ID: id, Name: c.createReq.Name, Status: "active", CreatedAt: time.Now(), CreationDescription: c.createReq.Description})
	}
	return list, nil
}

func TestStackVMAccessAfterLostReply(t *testing.T) {
	for _, mode := range []string{"file", "ssh"} {
		t.Run(mode, func(t *testing.T) {
			checkLostStackVM(t, mode == "file")
		})
	}
}

func checkLostStackVM(t *testing.T, wantFile bool) {
	if wantFile && runtime.GOOS == "windows" {
		t.Skip("local password files require Unix permissions")
	}
	stackHome(t)
	privateVMConfig(t)
	fields := keyImageFields
	if wantFile {
		fields = keyImageFields[2:3]
	}
	cloud := &concurrentStackVM{vmAccessCloud: vmAccessCloud{progressCloud: progressCloud{fields: fields, id: faultID(0x65)}, postStatus: 504}}
	r, _ := fastRegistry(t, cloud, provisionCfg)
	job := planJob(t, `{"name":"stack","vm":{"name":"web"}}`)
	ctx := context.Background()
	args := map[string]any{"job_id": job.ID, "confirmed": true}
	var receiptID string
	cloud.afterCreate = func() {
		saved, err := stack.LoadJob(job.ID)
		if err != nil || !saved.Running() || !saved.Steps[0].Interrupted || saved.Steps[0].VMRequest != cloud.createReq.Description || saved.Steps[0].VMRequest == "" || (saved.VMAccess["vm"].ID != "") != wantFile {
			t.Fatal("VM request and access receipt were not saved before POST")
		}
		receiptID = saved.VMAccess["vm"].ID
	}
	text, _ := r.handlers["stack_apply"](ctx, args)
	files, _ := decode(t, text)["access_files"].(map[string]any)
	path, _ := files["vm"].(string)
	wantPath := config.VMAccessPath(receiptID)
	if (wantPath != "") != wantFile || path != wantPath || cloud.creates != 1 {
		result := decode(t, text)
		t.Fatalf("lost response: VM requests=%d, file=%t, status=%v, error=%v", cloud.creates, path != "", result["status"], result["error"])
	}
	got, err := r.crankJob(ctx, job.ID)
	if err != nil || !got.Running() || got.Steps[0].ResourceID != "" || cloud.creates != 1 {
		t.Fatal("an unrelated VM was adopted or another create was sent")
	}
	text, failed := r.handlers["stack_destroy"](ctx, args)
	if !failed || !strings.Contains(text, path) {
		t.Fatal("destroy claimed an unknown VM had been removed")
	}
	cloud.visible = true
	cloud.echoID = true
	got, err = r.crankJob(ctx, job.ID)
	if err != nil || !got.Running() || got.Steps[0].ResourceID != "" || got.Outputs["vm"] != "" {
		t.Fatal("invalid VM id in a list response was retained as the step's output")
	}
	cloud.echoID = false
	got, err = r.crankJob(ctx, job.ID)
	if err != nil || !got.Done() || got.Outputs["vm"] != cloud.vmID() || cloud.creates != 1 || got.VMAccess["vm"].ID != receiptID {
		t.Fatal("the matching VM was not recovered with its original receipt")
	}
}

func TestStackVMAccessSurvivesStepAndReload(t *testing.T) {
	const receiptID = "0123456789abcdef0123456789abcdef"
	const path = "vm-access/" + receiptID + ".txt"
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
				noteStackVMAccess(ctx, eng, receiptID)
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
