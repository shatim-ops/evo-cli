// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"os"
	"testing"
	"testing/synctest"
	"time"

	"github.com/shatim-ops/evo-cli/internal/compose"
	"github.com/shatim-ops/evo-cli/internal/deployplan"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// «Риск · 1.8», R-38 (D82): the step that goes on with a deploy carries
// confirmed — one consent — and the repeat opens the ports of the compose
// file as it is then: a port added after consent opened without a
// question. The step carries the hash of the compose file the consent was
// for (compose_hash); a confirmed deploy whose file has another hash now
// answers the preview again, and writes nothing.
func TestDeploy_ComposeChangedSinceConsentAsksAgain(t *testing.T) {
	cloud := &productCloud{}
	r, _ := cancelRegistry(t, cloud)
	m, text, _ := callNamed(t, r, "deploy", map[string]any{"confirmed": true, "compose_hash": "0000000000000000000000000000000000000000000000000000000000000000"})
	if m["status"] != "confirmation_required" {
		t.Errorf("a confirmed deploy of a compose file changed since consent went on: %s", text)
	}
	if len(cloud.mutations) != 0 {
		t.Errorf("written before the new question: %v", cloud.mutations)
	}
}

// Before SSH connects, the running record still describes the last upload.
// The next MCP call must carry consent for the file we are trying to upload.
func TestDeployMCP_ContinueRunningVMAfterSSHBudget(t *testing.T) {
	for _, tc := range []struct {
		name, previous string
		changeFile     bool
	}{
		{"deploy_apply", "", false},
		{"legacy", "old-hash", false},
		{"legacy_changed_between_calls", "old-hash", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				checkDeployContinuation(t, tc.previous, tc.changeFile)
			})
		})
	}
}

func checkDeployContinuation(t *testing.T, previous string, changeFile bool) {
	dep := &faultDeployer{}
	r := stageRegistry(t, nil, MCPCallBudget, func(e *engine.Engine) {
		e.Deployer = dep
		e.Timings.SSHRetryInterval = time.Hour
	})
	eng, err := r.newEngine(nil)
	if err != nil {
		t.Fatal(err)
	}
	project, err := compose.Parse(eng.Config.ComposeFile)
	if err != nil {
		t.Fatal(err)
	}
	plan := withOwnerSSHKey(faultPlan())
	if err := deployplan.Save(eng.StateDir, plan); err != nil {
		t.Fatal(err)
	}
	applied := mustCall(t, r, "deploy_apply", map[string]any{"plan_id": plan.PlanID, "confirmed": true})
	rec := stateHasVM(t, eng.StateDir, stringArg(decode(t, applied), "vm_id"))
	if rec.Source != state.SourceDeployApply || rec.Status != "running" || rec.DeployedHash != "" || rec.ComposeHash != "" {
		t.Fatal("deploy_apply did not leave a running VM without a compose file")
	}
	if previous != "" {
		rec.Source, rec.PlanID, rec.ComposeHash = "", "", previous
		writeRecords(t, eng.StateDir, *rec)
	}

	ctx := WithDeployScope(t.Context(), "stdio")
	deploy := r.handlers["deploy"]
	preview, isErr := deploy(ctx, map[string]any{})
	token := stringArg(decode(t, preview), "preview_token")
	if !isErr || token == "" {
		t.Fatal("no deploy preview token")
	}

	dep.failAt("connect", faultTransport)
	text, isErr := deploy(ctx, map[string]any{"confirmed": true, "preview_token": token})
	first := decode(t, text)
	if isErr || first["status"] != "deploying" || first["phase"] != "ssh" || first["next_tool"] != "deploy" {
		t.Fatalf("first deploy: status=%v phase=%v reason=%v", first["status"], first["phase"], first["reason"])
	}
	saved := stateHasVM(t, eng.StateDir, rec.VMID)
	if saved.Status != "running" || saved.ComposeHash != previous || saved.DeployedHash != "" || dep.uploads != 0 {
		t.Fatal("pre-SSH wait changed the running deployment's compose identity")
	}
	next, _ := first["next_args"].(map[string]any)
	if tok := stringArg(next, "preview_token"); tok == "" || tok == token || next["compose_hash"] != project.Hash || next["confirmed"] != true {
		t.Fatalf("want fresh token and consented hash, got token renewed=%v hash=%v", tok != "" && tok != token, next["compose_hash"])
	}

	if changeFile {
		if err := os.WriteFile(eng.Config.ComposeFile, []byte("services:\n  web:\n    image: nginx\n    ports: [\"81:80\"]\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	cloud := eng.Cloud.(*faultCloud)
	writes, connects := cloudWrites(cloud), dep.connects
	dep.disarm()
	text, isErr = deploy(ctx, next)
	second := decode(t, text)
	if changeFile {
		if !isErr || second["status"] != "confirmation_required" || second["compose_changed_since_consent"] != true ||
			cloudWrites(cloud) != writes || dep.connects != connects || dep.uploads != 0 {
			t.Fatal("changed compose file did not require fresh consent before cloud writes or SSH")
		}
		return
	}
	if isErr || second["status"] != "ok" || second["vm_id"] != rec.VMID || dep.uploads != 1 {
		t.Fatalf("continued deploy: status=%v reason=%v uploads=%d", second["status"], second["reason"], dep.uploads)
	}
	text, isErr = deploy(ctx, next)
	if !isErr || decode(t, text)["status"] != "confirmation_required" || dep.uploads != 1 {
		t.Fatal("continuation token could be used twice")
	}
}
