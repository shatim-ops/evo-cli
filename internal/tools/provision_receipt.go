// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"

	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/state"
)

func recordProvisionAccess(ctx context.Context, eng *engine.Engine, project, name, id string) error {
	var intentID string
	if c, ok := ctx.Value(callRecordsKey{}).(*callRecords); ok && c.hasOpen {
		intentID = c.open.ID
	}
	return state.Update(state.DefaultPath(eng.StateDir), stateLockWait, func(sf *state.File) error {
		sf.NoteVMAccess(id, project, name, intentID, eng.Maker())
		return nil
	})
}

func forgetProvisionAccess(root, id string) error {
	return state.Update(state.DefaultPath(root), stateLockWait, func(sf *state.File) error {
		sf.ForgetVMAccess(id)
		return nil
	})
}

func (r *Registry) provisionAccessNote(a state.VMAccessLocation) string {
	if r.projectBound {
		return i18n.Tf("The owner's VM password file is %s in the evo configuration directory",
			"Файл с паролем ВМ для владельца — %s в каталоге настроек evo", a.Path)
	}
	return i18n.Tf("VM request %s: the owner's password file is %s in the evo configuration directory",
		"Запрос на создание ВМ %s: файл с паролем для владельца — %s в каталоге настроек evo", quoteCloud(a.Name), a.Path)
}

// Find the receipt for this exact intent before resolving the active project.
func (r *Registry) pendingAccessHint(in intent.Intent, maker *state.Maker) string {
	if in.ID == "" || in.ProjectID == "" || maker == nil || in.Tool != "provision" || !r.admitRecordProject(in.ProjectID) {
		return ""
	}
	root, ok := r.stateDir()
	if !ok || r.newEngine == nil {
		return ""
	}
	sf, err := state.Read(state.DefaultPath(root))
	if err != nil {
		return ""
	}
	receipts := sf.PendingVMAccess(in.ProjectID, maker, in.ID)
	if len(receipts) == 0 {
		return ""
	}
	eng, err := r.newEngine(nil)
	if err != nil || eng == nil || eng.Config.ProjectID != in.ProjectID || eng.Maker().VMAccessOwner() != maker.VMAccessOwner() {
		return ""
	}
	var note string
	for _, a := range receipts {
		note += ". " + r.provisionAccessNote(a)
	}
	return note
}
