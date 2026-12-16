// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/state"
)

func TestProvisionAccessRecoveryScope(t *testing.T) {
	const id = "0123456789abcdef0123456789abcdef"
	dir := t.TempDir()
	project, key := ownProject, "same-display-aaaa"
	reg := New(func(map[string]any) (*engine.Engine, error) {
		return &engine.Engine{StateDir: dir, Config: config.Config{ProjectID: project, KeyID: key}}, nil
	})
	reg.SetStateDir(dir)
	reg.SetProjectBound()
	eng, _ := reg.newEngine(nil)
	in := intent.Intent{ID: "0123456789abcdef", Tool: "provision", ProjectID: project}
	ctx := context.WithValue(context.Background(), callRecordsKey{}, &callRecords{open: in, hasOpen: true})
	if err := recordProvisionAccess(ctx, eng, project, "first", id); err != nil {
		t.Fatal(err)
	}
	path := state.DefaultPath(dir)
	sf, err := state.Read(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := sf.PendingVMAccess(project, eng.Maker(), ""); len(got) != 1 || got[0].Path != config.VMAccessPath(id) {
		t.Fatal("pending file unavailable to owner")
	}
	if got := sf.PendingVMAccess("other", eng.Maker(), ""); len(got) != 0 {
		t.Fatal("pending file exposed in another project")
	}
	if got := sf.PendingVMAccess(project, state.NewMaker("", "same-display-bbbb"), ""); len(got) != 0 {
		t.Fatal("pending file exposed to another credential")
	}
	rec := state.DeploymentRecord{ID: resMine, VMID: resMine, ProjectID: project, Source: state.SourceProvision, Status: "creating", CreatedBy: eng.Maker()}
	rec.SetVMAccessID(id)
	sf.UpsertDeployment(rec)
	if err := state.Write(path, sf); err != nil {
		t.Fatal(err)
	}
	sf, err = state.Read(path)
	if err != nil || len(sf.PendingVMAccess(project, eng.Maker(), "")) != 0 {
		t.Fatal("attempt did not transfer to exact VM")
	}
	for _, test := range []struct {
		name, project, key string
		visible            bool
	}{
		{"owner", ownProject, key, true}, {"foreign project", "other", key, false}, {"foreign key", ownProject, "same-display-bbbb", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			project, key = test.project, test.key
			cur, _ := reg.newEngine(nil)
			note, _ := reg.pendingNote(in, cur)
			if strings.Contains(note, id) != test.visible {
				t.Fatal("wrong file visibility in pending note")
			}
			status, _ := reg.Lookup("status")
			list, _ := reg.Lookup("list")
			text, isErr := status.Handler(ctx, map[string]any{"refresh": false})
			var out map[string]any
			if isErr || json.Unmarshal([]byte(text), &out) != nil || (out["vm_id"] == resMine) != (project == ownProject) {
				t.Fatal("missing status")
			}
			if project != ownProject && out["status"] != "none" {
				t.Fatalf("foreign deployment in status: %s", text)
			}
			if strings.Contains(text, id) != test.visible {
				t.Fatal("wrong file visibility in status")
			}
			text, isErr = list.Handler(ctx, nil)
			if isErr || strings.Contains(text, resMine) != (project == ownProject) || strings.Contains(text, id) {
				t.Fatal("list must retain deployment without exposing its receipt")
			}
		})
	}
}
