// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"os"
	"path/filepath"

	"github.com/shatim-ops/evo-cli/internal/compose"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// composePath is the absolute path of a compose file, as a deployment
// records it (state.DeploymentRecord.ComposePath).
func composePath(file string) string {
	if abs, err := filepath.Abs(file); err == nil {
		return abs
	}
	return filepath.Clean(file)
}

// sameComposeFile reports whether the recorded path and the path of this
// call name one file: as written, or as the files they name (os.SameFile:
// through symbolic links, and in another case on a file system that does
// not tell cases apart, as macOS and Windows by default) — the same file
// under another name was refused as another project's (FB160-8).
func sameComposeFile(recorded, path string) bool {
	if recorded == path {
		return true
	}
	a, errA := os.Stat(recorded)
	b, errB := os.Stat(path)
	return errA == nil && errB == nil && os.SameFile(a, b)
}

// composeRefusal refuses, before the question, a deploy of compose file
// file to the VM of rec when rec runs another one (D62): an MCP server
// started in one directory, an agent working on another project, and the
// compose file of one sent to the VM of the other. nil when rec runs file,
// or records no path (a record from before 1.6: composeUnknown warns).
func composeRefusal(rec *state.DeploymentRecord, file string) error {
	if rec == nil || rec.ComposePath == "" || sameComposeFile(rec.ComposePath, composePath(file)) {
		return nil
	}
	return clerrors.New(clerrors.CodeUsage,
		i18n.Tf("deployment %s runs %s, not %s: deploy would send another project's compose file to its VM; nothing was done",
			"развёртывание %s работает с %s, а не с %s: deploy отправил бы на его ВМ compose-файл другого проекта; ничего не сделано",
			rec.ID, rec.ComposePath, composePath(file)),
		i18n.Tf("Deploy from the directory of %s (for evo mcp: start the server there), or pass that file as compose_file.",
			"Запустите deploy из каталога %s (для evo mcp — запустите сервер там) или передайте этот файл в compose_file.", rec.ComposePath))
}

// composeUnknown is the warning of a deploy that updates the VM of rec
// whose record names no compose file (from before 1.6): which project it
// runs is not known, and this deploy sends file to it.
func composeUnknown(rec *state.DeploymentRecord, file string) string {
	if rec == nil || rec.ComposePath != "" {
		return ""
	}
	return i18n.Tf("deployment %s does not record its compose file (made before evo 1.6): this deploy sends %s to its VM and records it",
		"развёртывание %s не записало свой compose-файл (создано до evo 1.6): этот deploy отправит на его ВМ %s и запишет его",
		rec.ID, composePath(file))
}

// OutsideDeployProject identifies an explicit project mismatch. A restricted
// server also verifies membership before admitting a record (CheckDeployTarget).
func (e *Engine) OutsideDeployProject(rec *state.DeploymentRecord) bool {
	return rec != nil && rec.ProjectID != "" && e.Config.ProjectID != "" && rec.ProjectID != e.Config.ProjectID
}

func (e *Engine) composeCheck(rec *state.DeploymentRecord, file string) (string, error) {
	return e.composeCheckTarget(rec, file, false)
}

func (e *Engine) composeCheckTarget(rec *state.DeploymentRecord, file string, fromPendingAttempt bool) (string, error) {
	foreign := e.DeploymentView == nil && e.OutsideDeployProject(rec)
	if err := composeRefusal(rec, file); err != nil {
		if e.DeploymentView != nil || foreign {
			return "", clerrors.New(clerrors.CodeUsage,
				i18n.T("the deployment runs a different Compose file", "развёртывание использует другой Compose-файл"),
				i18n.T("Ask the server operator to select the original Compose file.", "Попросите оператора сервера выбрать исходный Compose-файл."))
		}
		return "", err
	}
	if rec != nil && rec.ComposePath == "" && !foreign {
		if fromPendingAttempt {
			if e.DeploymentView != nil {
				return i18n.T("The pending deploy receipt does not record its original Compose file. Confirm that the selected file is the intended project before deploying to this VM.",
					"В квитанции незавершённого deploy не записан исходный Compose-файл. Убедитесь, что выбран нужный проект, прежде чем разворачивать его на этой ВМ."), nil
			}
			return i18n.Tf("pending deploy receipt for VM %q does not record its original compose file: verify that %s is the intended project before confirming",
				"квитанция незавершённого deploy для ВМ %q не записала исходный compose-файл: убедитесь перед подтверждением, что %s — нужный проект",
				rec.ID, composePath(file)), nil
		}
		if e.DeploymentView != nil {
			return i18n.T("The deployment does not record its Compose file. This deploy will send the selected file to its VM.",
				"У развёртывания не записан Compose-файл. Deploy отправит выбранный файл на его ВМ."), nil
		}
		return composeUnknown(rec, file), nil
	}
	return "", nil
}

// ComposeCheckFor runs the D62 compose-file check against a specific deployment
// record (including one reconstructed from a pending deploy attempt receipt).
func (e *Engine) ComposeCheckFor(rec *state.DeploymentRecord, fromPendingAttempt bool) (string, error) {
	return e.composeCheckTarget(rec, e.Config.ComposeFile, fromPendingAttempt)
}

func (e *Engine) parseCompose(file string) (*compose.Project, error) {
	if e.DeploymentView != nil {
		return compose.ParsePrivate(file)
	}
	return compose.Parse(file)
}

// ReadDeploymentView returns the snapshot selected for this call, or the
// complete state for an unrestricted reader.
func (e *Engine) ReadDeploymentView() (*state.File, error) {
	if e.DeploymentView != nil {
		return e.DeploymentView, nil
	}
	return state.Read(state.DefaultPath(e.StateDir))
}

// CheckDeployTarget checks the effective write target before any preview
// lookup. Filtering first could turn a forbidden update into a VM creation.
func CheckDeployTarget(f *state.File, project string) error {
	rec := f.ActiveComposeDeployment()
	if project == "" || rec != nil && (projectscope.Canonical(rec.ProjectID) != projectscope.Canonical(project) || f.FindDeployment(rec.ID) != rec) {
		return unavailableDeployment()
	}
	return nil
}

func unavailableDeployment() error {
	return clerrors.New(clerrors.CodeNotFound,
		i18n.T("Deployment unavailable.", "Развёртывание недоступно."),
		i18n.T("Ask the server operator to check the deployment.", "Попросите оператора сервера проверить развёртывание."))
}

// DeployComposeCheck is composeRefusal and composeUnknown of the deployment
// this directory's deploy would update, for the deploy tool's answer
// before the question: the refusal, else the warning ("" without one).
func (e *Engine) DeployComposeCheck() (warning string, err error) {
	sf, rerr := e.ReadDeploymentView()
	if rerr != nil {
		return "", nil
	}
	return e.composeCheck(sf.ActiveComposeDeployment(), e.Config.ComposeFile)
}
