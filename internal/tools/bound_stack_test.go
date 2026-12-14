// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"reflect"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/stack"
)

func TestStackPlanProjectArgument(t *testing.T) {
	const (
		first  = "11111111-1111-4111-8111-000000000001"
		second = "22222222-2222-4222-8222-000000000002"
	)
	r := New(nil)
	plan, _ := r.Lookup("stack_plan")
	args := map[string]any{"manifest": map[string]any{"name": "example"}, "project_id": second}
	if err := CheckArgs(plan, args); err == nil {
		t.Fatal("unrestricted stack_plan accepted a project override")
	}
	r.SetProjectPolicy(projectscope.New([]string{first, second}))
	plan, _ = r.Lookup("stack_plan")
	if err := CheckArgs(plan, args); err != nil {
		t.Fatalf("explicit project: %v", err)
	}
	args["project_id"] = " "
	if err := CheckArgs(plan, args); err == nil {
		t.Fatal("empty explicit project accepted")
	}
	args["project_id"] = "second"
	if err := CheckArgs(plan, args); err == nil {
		t.Fatal("non-UUID explicit project accepted")
	}
}

func TestStackExecutionReloadsJob(t *testing.T) {
	stackHome(t)
	r := New(func(over map[string]any) (*engine.Engine, error) {
		id, _ := over["ProjectID"].(string)
		if id == "" {
			id = "first"
		}
		return &engine.Engine{Config: config.Config{ProjectID: id}}, nil
	})
	r.SetStateDir(t.TempDir())
	r.SetProjectPolicy(projectscope.New([]string{"first", "second"}))
	for _, tool := range []string{"stack_apply", "stack_destroy"} {
		for _, project := range []string{"first", "second", "other", ""} {
			t.Run(tool+"/"+project, func(t *testing.T) {
				job := planJob(t, `{"name":"original"}`)
				job.ProjectID = "first"
				if err := job.Save(); err != nil {
					t.Fatal(err)
				}
				planner := r.planStackApply
				if tool == "stack_destroy" {
					planner = r.planStackDestroy
				}
				plan, err := planner(t.Context(), map[string]any{"job_id": job.ID})
				if err != nil {
					t.Fatal(err)
				}
				// A concurrent writer replaces the on-disk version after planning.
				job.Manifest.Name = "changed"
				job.ProjectID = project
				if err := job.Save(); err != nil {
					t.Fatal(err)
				}
				before, err := stack.LoadJob(job.ID)
				if err != nil {
					t.Fatal(err)
				}
				text, failed := plan.Execute(t.Context())
				if !failed || !strings.Contains(text, "NOT_FOUND") || strings.Contains(text, "changed") {
					t.Fatalf("changed job executed: %s", text)
				}
				after, err := stack.LoadJob(job.ID)
				if err != nil || !reflect.DeepEqual(before, after) {
					t.Fatalf("changed job was saved: %v, %v", after, err)
				}
			})
		}
	}
}
