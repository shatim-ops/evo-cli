// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/stack"
)

func TestStackHTTPRechecksVMAccessAfterReload(t *testing.T) {
	stackHome(t)
	reg := newTestServer(t)
	ctx := WithVMAccessMode(withConfirmAttempted(t.Context()), VMAccessHTTP)
	j := planJob(t, `{"name":"app","postgres":{"name":"db"}}`)
	args := map[string]any{"job_id": j.ID, "confirmed": true}
	p, err := reg.planStackApply(ctx, args)
	if err != nil {
		t.Fatal(err)
	}
	vm := stack.Plan(stack.Manifest{Name: "app", VM: &stack.VMSpec{Name: "web"}}).Steps[0]
	j.Steps = append(j.Steps, vm)
	if err := j.Save(); err != nil {
		t.Fatal(err)
	}
	reg.handlers["pg_list"] = fakeOK(map[string]any{"clusters": []any{}})
	reg.handlers["pg_create"] = func(context.Context, map[string]any) (string, bool) {
		t.Fatal("database creation before VM access check")
		return "", true
	}
	text, failed := p.Execute(ctx)
	if !failed || decode(t, text)["reason"] != "CONFIG_INVALID" {
		t.Fatalf("expected refusal after reload, failed=%t", failed)
	}
	vm.ResourceID = "vm1"
	if err := j.Save(); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.planStackApply(ctx, args); err != nil {
		t.Fatalf("accepted VM cannot be resumed: %v", err)
	}
}
