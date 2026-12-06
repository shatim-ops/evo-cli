// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/state"
)

func TestDoctorPendingAccessInAdmittedProject(t *testing.T) {
	const receipt = "f0000000000000000000000000000001"
	for _, hasDefault := range []bool{true, false} {
		t.Run(fmt.Sprintf("default=%v", hasDefault), func(t *testing.T) {
			faultToolsIsolate(t)
			setDiagnosticProbe(t, reachableProbe())
			r := ownerRegistry(t, &ownerFake{}, true, ownProject, ownOther)
			r.SetProjectPolicy(projectscope.New([]string{ownProject, ownOther}))
			factory := r.newEngine
			r.newEngine = func(over map[string]any) (*engine.Engine, error) {
				if !hasDefault && over["ProjectID"] == nil {
					return nil, ErrProjectNotAllowed
				}
				eng, err := factory(over)
				if err == nil {
					eng.Config.KeyID = "key-" + eng.Config.ProjectID
				}
				return eng, err
			}
			root, _ := r.stateDir()
			eng, err := r.engineForRecord(ownOther)
			if err != nil {
				t.Fatal(err)
			}
			const operation = "0000000000000001"
			in := intent.Intent{ID: operation, Tool: "provision", ProjectID: strings.ToUpper(ownOther), Name: stringArg(ownerObject(resOther), "name"), Ended: true, Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng)}
			writeDiagnosticIntent(t, intent.Dir(root), in)
			sf := &state.File{}
			sf.NoteVMAccess(receipt, strings.ToUpper(ownOther), root+"/private-name", operation, eng.Maker())
			excluded := []string{root, "private-name"}
			for i, entry := range []struct {
				project, operation string
				maker              *state.Maker
			}{
				{ownOther, operation, state.NewMaker("", "different-key")},
				{ownOther, "0000000000000099", eng.Maker()},
				{ownProject, operation, eng.Maker()},
				{ownForeign, operation, eng.Maker()},
				{"", operation, eng.Maker()},
			} {
				id := fmt.Sprintf("%032x", i+2)
				sf.NoteVMAccess(id, entry.project, "private-name", entry.operation, entry.maker)
				excluded = append(excluded, id)
			}
			if err := state.Write(state.DefaultPath(root), sf); err != nil {
				t.Fatal(err)
			}
			raw, failed := r.handlers["doctor"](t.Context(), nil)
			var answer struct{ Checks []DoctorCheck }
			if err := json.Unmarshal([]byte(raw), &answer); err != nil || failed == hasDefault {
				t.Fatalf("doctor with default=%v: %s", hasDefault, raw)
			}
			var detail string
			for _, check := range answer.Checks {
				if check.Name == "pending operation" && check.Status == CheckOK {
					detail = check.Detail
				}
			}
			if !strings.Contains(detail, config.VMAccessPath(receipt)) {
				t.Fatalf("settled operation omitted its receipt: %s", raw)
			}
			for _, private := range excluded {
				if strings.Contains(raw, private) {
					t.Fatalf("doctor disclosed %q: %s", private, raw)
				}
			}
		})
	}
}
