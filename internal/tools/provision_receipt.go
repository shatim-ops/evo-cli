// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"

	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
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

func recordDeployAccess(ctx context.Context, eng *engine.Engine, project, name, planID, id, description string) error {
	var intentID string
	if c, ok := ctx.Value(callRecordsKey{}).(*callRecords); ok && c.hasOpen {
		intentID = c.open.ID
	}
	return state.Update(state.DefaultPath(eng.StateDir), stateLockWait, func(sf *state.File) error {
		sf.NoteDeployVMAccess(id, project, name, planID, intentID, description, eng.Maker())
		return nil
	})
}

func recordDeployAttempt(ctx context.Context, eng *engine.Engine, project, name, planID, description string) error {
	var intentID string
	if c, ok := ctx.Value(callRecordsKey{}).(*callRecords); ok && c.hasOpen {
		intentID = c.open.ID
	}
	return state.Update(state.DefaultPath(eng.StateDir), stateLockWait, func(sf *state.File) error {
		sf.NoteDeployAttempt(project, name, planID, intentID, description, eng.Maker())
		return nil
	})
}

func forgetDeployAttempt(root, description string) {
	if description == "" {
		return
	}
	_ = state.Update(state.DefaultPath(root), stateLockWait, func(sf *state.File) error {
		sf.ForgetDeployAttempt(description)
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

func doctorAccessFileNote() string {
	return i18n.T("For any VM password file reported in checks (relative to the evo configuration directory): give this path to the person and do not read the file contents.",
		"Для любого файла с паролем ВМ из checks (относительно каталога настроек evo): передайте этот путь человеку и не читайте содержимое файла.")
}

type pendingAccessSnap struct {
	sf    *state.File
	shown map[string]bool
	cli   bool
}

// Return only receipts for this intent and the principal checking its project.
func (r *Registry) pendingAccessHint(in intent.Intent, checked *engine.Engine) string {
	root, ok := r.stateDir()
	if !ok {
		return ""
	}
	sf, err := state.Read(state.DefaultPath(root))
	if err != nil {
		return ""
	}
	return r.pendingAccessHintFrom(sf, in, checked, nil)
}

func (r *Registry) pendingAccessHintFrom(sf *state.File, in intent.Intent, checked *engine.Engine, shown map[string]bool, skip ...map[string]bool) string {
	if sf == nil || in.ID == "" || in.ProjectID == "" || checked == nil || (in.Tool != "provision" && in.Tool != "deploy_apply") || !r.admitRecordProject(in.ProjectID) {
		return ""
	}
	if r.newEngine == nil {
		return ""
	}
	project := in.ProjectID
	if r.projectBound {
		project = projectscope.Canonical(project)
		if projectscope.Canonical(checked.Config.ProjectID) != project {
			return ""
		}
		sf = sf.ProjectView(func(id string) bool { return projectscope.Canonical(id) == project })
	}
	maker := checked.Maker()
	receipts := sf.PendingVMAccess(project, maker, in.ID)
	if len(receipts) == 0 {
		return ""
	}
	var eng *engine.Engine
	var err error
	if r.projectBound {
		eng, err = r.engineForRecord(project)
	} else {
		eng, err = r.newEngine(nil)
		if err == nil && eng != nil && eng.Config.ProjectID != project {
			return ""
		}
	}
	if err != nil || eng == nil || eng.Maker().VMAccessOwner() != maker.VMAccessOwner() {
		return ""
	}
	var skipSet map[string]bool
	if len(skip) > 0 {
		skipSet = skip[0]
	}
	var note string
	for _, a := range receipts {
		if skipSet != nil && skipSet[a.Path] {
			continue
		}
		note += ". " + r.provisionAccessNote(a)
		if shown != nil && a.Path != "" {
			shown[a.Path] = true
		}
	}
	return note
}
