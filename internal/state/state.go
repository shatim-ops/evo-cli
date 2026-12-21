// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package state

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/shatim-ops/evo-cli/internal/config"
	clierr "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
)

// CurrentVersion is the state file format this build reads and writes.
const CurrentVersion = 1

// DefaultPath returns ".evo/state.json" relative to the given project root,
// or the legacy ".cloudru-vm/state.json" of a project deployed before the
// rename (see config.DataDir).
func DefaultPath(root string) string {
	return filepath.Join(config.DataDir(root), "state.json")
}

// diskFile stores exact-key evidence only alongside its deployment in this
// directory. JSON answers expose File, DeploymentRecord or Maker directly.
type diskFile struct {
	*File
	VMAccessIDs          map[string]vmAccessBinding     `json:"vm_access_ids,omitempty"`
	PendingAccess        map[string]accessAttempt       `json:"vm_access_attempts,omitempty"`
	PendingDeploy        map[string]deployAttempt       `json:"deploy_attempts,omitempty"`
	DestroyLostApprovals map[string]destroyLostApproval `json:"destroy_lost_approvals,omitempty"`
	RuleOwnerKeys        map[string]string              `json:"rule_owner_keys,omitempty"`
	RuleScanKeys         map[string]string              `json:"rule_scan_keys,omitempty"`
}

type diskDeploymentRecord DeploymentRecord

func (d diskDeploymentRecord) MarshalJSON() ([]byte, error) {
	if (d.floatingIPOwnedExplicitFalse || d.FloatingIPExternal) && !d.FloatingIPOwned {
		type explicitNotOwned struct {
			DeploymentRecord
			FloatingIPOwned bool `json:"floating_ip_owned"`
		}
		return json.Marshal(explicitNotOwned{
			DeploymentRecord: DeploymentRecord(d),
			FloatingIPOwned:  false,
		})
	}
	return json.Marshal(DeploymentRecord(d))
}

// Read reads the state file. Returns empty File (version=1) if file doesn't exist.
// Returns CLIError(STATE_CORRUPTED) if JSON is invalid.
func Read(path string) (*File, error) {
	if err := checkPlace(path); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return &File{
				Version:     CurrentVersion,
				Deployments: []DeploymentRecord{},
			}, nil
		}
		return nil, clierr.Wrap(
			clierr.CodeStateCorrupted,
			i18n.T("failed to read state file", "не удалось прочитать файл состояния"),
			i18n.T("Check file permissions for ", "Проверьте права на файл ")+path,
			err,
		)
	}

	var f File
	disk := diskFile{File: &f}
	if err := json.Unmarshal(data, &disk); err != nil {
		// Deleting the file forgets VMs and floating IPs that keep being
		// billed: say so before suggesting it.
		return nil, clierr.Wrap(
			clierr.CodeStateCorrupted,
			i18n.T("state file contains invalid JSON", "в файле состояния ошибка JSON"),
			i18n.Tf("Fix the JSON in %s. Before deleting it, note the VMs and floating IPs it lists "+
				"(they keep running and are billed) or check them in the Cloud.ru console.",
				"Исправьте JSON в %s. Прежде чем удалять файл, выпишите ВМ и floating IP из него "+
					"(они продолжают работать и оплачиваются) или найдите их в консоли Cloud.ru.", path),
			err,
		)
	}
	var rawOwned struct {
		Deployments []struct {
			FloatingIPOwned *bool `json:"floating_ip_owned"`
		} `json:"deployments"`
	}
	if json.Unmarshal(data, &rawOwned) == nil {
		for i := 0; i < len(f.Deployments) && i < len(rawOwned.Deployments); i++ {
			if rawOwned.Deployments[i].FloatingIPOwned != nil && !*rawOwned.Deployments[i].FloatingIPOwned {
				f.Deployments[i].floatingIPOwnedExplicitFalse = true
			}
		}
	}

	switch {
	case f.Version == 0: // written before the field existed
		f.Version = CurrentVersion
	case f.Version > CurrentVersion:
		// Rewriting it would drop what this version does not know.
		return nil, clierr.New(
			clierr.CodeStateCorrupted,
			i18n.Tf("state file %s has version %d; this evo understands up to %d",
				"файл состояния %s версии %d, а этот evo понимает версии до %d", path, f.Version, CurrentVersion),
			i18n.T("Upgrade evo; the newer version wrote this state.", "Обновите evo: этот файл записала более новая версия."),
		)
	}

	f.pendingAccess = disk.PendingAccess
	f.pendingDeploy = disk.PendingDeploy
	f.destroyLostApprovals = disk.DestroyLostApprovals
	for k, d := range f.pendingDeploy {
		if d.CreatedBy != nil && d.CreatedBy.ServiceAccountID == "" {
			if digest, ok := strings.CutPrefix(d.Owner, "key:"); ok && digest != "" {
				cp := *d.CreatedBy
				cp.ruleKeyDigest = digest
				d.CreatedBy = &cp
				f.pendingDeploy[k] = d
			}
		}
	}
	for i := range f.Deployments {
		d := &f.Deployments[i]
		if d.ID == d.VMID {
			binding := disk.VMAccessIDs[d.VMID]
			if config.VMAccessPath(binding.ID) != "" {
				d.SetVMAccessID(binding.ID)
				d.vmAccessIntent = binding.Intent
				d.vmAccessPlanID = binding.PlanID
			}
		}
		if d.CreatedBy != nil && d.CreatedBy.ServiceAccountID == "" {
			d.CreatedBy.ruleKeyDigest = disk.RuleOwnerKeys[d.ID]
		}
		if r := d.PendingRuleScan; r != nil && r.StartedBy != nil && r.StartedBy.ServiceAccountID == "" {
			r.StartedBy.ruleKeyDigest = disk.RuleScanKeys[d.ID]
		}
	}
	if f.Deployments == nil {
		f.Deployments = []DeploymentRecord{}
	}

	return &f, nil
}

// Write atomically writes the state file (write .tmp, rename).
// Creates parent directory if needed.
func Write(path string, f *File) error {
	dir := filepath.Dir(path)
	if err := checkPlace(path); err != nil {
		return err
	}
	if err := config.MkdirPrivate(dir); err != nil { // .evo/ also holds the SSH key
		return clierr.Wrap(
			clierr.CodeStateCorrupted,
			stateDirFailed(),
			checkWritable(dir),
			err,
		)
	}

	disk := diskFile{
		File:                 f,
		PendingAccess:        f.pendingAccess,
		PendingDeploy:        f.pendingDeploy,
		DestroyLostApprovals: f.destroyLostApprovals,
	}
	for _, d := range f.Deployments {
		if d.ID != "" && d.ID == d.VMID && d.vmAccessID != "" {
			if disk.VMAccessIDs == nil {
				disk.VMAccessIDs = map[string]vmAccessBinding{}
			}
			disk.VMAccessIDs[d.VMID] = vmAccessBinding{ID: d.vmAccessID, Intent: d.vmAccessIntent, PlanID: d.vmAccessPlanID}
		}
		if d.ID != "" && d.CreatedBy != nil && d.CreatedBy.ruleKeyDigest != "" {
			if disk.RuleOwnerKeys == nil {
				disk.RuleOwnerKeys = map[string]string{}
			}
			disk.RuleOwnerKeys[d.ID] = d.CreatedBy.ruleKeyDigest
		}
		if r := d.PendingRuleScan; d.ID != "" && r != nil && r.StartedBy != nil && r.StartedBy.ruleKeyDigest != "" {
			if disk.RuleScanKeys == nil {
				disk.RuleScanKeys = map[string]string{}
			}
			disk.RuleScanKeys[d.ID] = r.StartedBy.ruleKeyDigest
		}
	}
	writeDisk := struct {
		diskFile
		Deployments []diskDeploymentRecord `json:"deployments"`
	}{
		diskFile: disk,
	}
	if f.Deployments != nil {
		writeDisk.Deployments = make([]diskDeploymentRecord, len(f.Deployments))
		for i, d := range f.Deployments {
			writeDisk.Deployments[i] = diskDeploymentRecord(d)
		}
	}
	data, err := json.MarshalIndent(writeDisk, "", "  ")
	if err != nil {
		return clierr.Wrap(
			clierr.CodeStateCorrupted,
			i18n.T("failed to marshal state", "не удалось сериализовать состояние"),
			i18n.T("This is a bug; please report it", "Это ошибка evo, сообщите о ней"),
			err,
		)
	}

	// A temporary file of its own for every writer: with one fixed name two
	// concurrent writers renamed each other's file away. Synced before the
	// rename, so a crash leaves the old state or the new, never an empty file.
	tmpFile, err := os.CreateTemp(dir, filepath.Base(path)+".*.tmp")
	if err != nil {
		return clierr.Wrap(
			clierr.CodeStateCorrupted,
			tmpWriteFailed(),
			checkSpace(dir),
			err,
		)
	}
	tmp := tmpFile.Name()
	if config.PermissionsEnforced() {
		err = tmpFile.Chmod(0o600)
	}
	if err == nil {
		_, err = tmpFile.Write(data)
	}
	if err == nil {
		err = tmpFile.Sync()
	}
	if cerr := tmpFile.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(tmp)
		return clierr.Wrap(
			clierr.CodeStateCorrupted,
			tmpWriteFailed(),
			checkSpace(dir),
			err,
		)
	}

	if err := os.Rename(tmp, path); err != nil {
		// Clean up tmp file on rename failure.
		_ = os.Remove(tmp)
		return clierr.Wrap(
			clierr.CodeStateCorrupted,
			i18n.T("failed to atomically replace state file", "не удалось атомарно заменить файл состояния"),
			i18n.T("Check permissions for ", "Проверьте права на ")+path,
			err,
		)
	}

	return nil
}

// checkPlace refuses a state directory (.evo) that is a symlink or not a
// directory, and a state file that is not a regular file. Such a link may
// come with a cloned repository and point at another project's state:
// destroy would then delete the VM recorded there. The SSH key in the same
// directory is refused the same way (cli.ensureKeyDir). Nothing that does
// not exist yet is refused: the first deploy creates both.
func checkPlace(path string) error {
	dir := filepath.Dir(path)
	if st, err := os.Lstat(dir); err == nil && !st.IsDir() {
		return clierr.New(clierr.CodeConfigInvalid,
			i18n.Tf("%s is not a directory (a symlink?); refusing to keep the deployment state there",
				"%s — не каталог (символическая ссылка?); хранить в нём состояние развёртывания нельзя", filepath.Base(dir)),
			removeIt())
	}
	if st, err := os.Lstat(path); err == nil && !st.Mode().IsRegular() {
		return clierr.New(clierr.CodeConfigInvalid,
			i18n.Tf("%s is not a regular file (a symlink?); refusing to read the deployment state from it",
				"%s — не обычный файл (символическая ссылка?); читать из него состояние развёртывания нельзя", filepath.Join(filepath.Base(dir), filepath.Base(path))),
			removeIt())
	}
	return nil
}

func removeIt() string {
	return i18n.T("Remove it (it may have come with the repository) and run the command again",
		"Удалите его (он мог прийти вместе с репозиторием) и повторите команду")
}

func stateDirFailed() string {
	return i18n.T("failed to create state directory", "не удалось создать каталог состояния")
}

func checkWritable(dir string) string {
	return i18n.T("Check write permissions for ", "Проверьте права на запись в ") + dir
}

func tmpWriteFailed() string {
	return i18n.T("failed to write temporary state file", "не удалось записать временный файл состояния")
}

func checkSpace(dir string) string {
	return i18n.T("Check disk space and permissions for ", "Проверьте свободное место и права на ") + dir
}

// UnavailableError retains the state error category without exposing its host path.
func UnavailableError(err error) error {
	return clierr.New(clierr.Reason(err),
		i18n.T("Deployment state is unavailable.", "Состояние развёртывания недоступно."),
		i18n.T("Ask the server operator to check the deployment state.", "Попросите оператора сервера проверить состояние развёртывания."))
}

// ProjectView returns a snapshot for reads in the admitted projects. Writers
// must read the complete file under the state lock.
func (f *File) ProjectView(admit func(string) bool) *File {
	view := &File{Version: f.Version, Deployments: []DeploymentRecord{}}
	for _, rec := range f.Deployments {
		if admit(rec.ProjectID) {
			rec.ProjectID = projectscope.Canonical(rec.ProjectID)
			view.Deployments = append(view.Deployments, rec)
		}
	}
	for _, mark := range f.LostFloatingIPs {
		if admit(mark.ProjectID) {
			if project := projectscope.Canonical(mark.ProjectID); mark.ProjectID != project {
				mark.storedProject, mark.ProjectID = mark.ProjectID, project
			}
			view.LostFloatingIPs = append(view.LostFloatingIPs, mark)
		}
	}
	for id, attempt := range f.pendingAccess {
		if admit(attempt.ProjectID) {
			if view.pendingAccess == nil {
				view.pendingAccess = map[string]accessAttempt{}
			}
			attempt.ProjectID = projectscope.Canonical(attempt.ProjectID)
			view.pendingAccess[id] = attempt
		}
	}
	for desc, attempt := range f.pendingDeploy {
		if admit(attempt.ProjectID) {
			if view.pendingDeploy == nil {
				view.pendingDeploy = map[string]deployAttempt{}
			}
			attempt.ProjectID = projectscope.Canonical(attempt.ProjectID)
			view.pendingDeploy[desc] = attempt
		}
	}
	for k, approval := range f.destroyLostApprovals {
		if admit(approval.ProjectID) {
			if view.destroyLostApprovals == nil {
				view.destroyLostApprovals = map[string]destroyLostApproval{}
			}
			approval.ProjectID = projectscope.Canonical(approval.ProjectID)
			view.destroyLostApprovals[k] = approval
		}
	}
	return view
}

func destroyLostApprovalKey(projectID, vmID string, releaseIP bool) string {
	return fmt.Sprintf("%s\x00%s\x00%t", projectscope.Canonical(projectID), vmID, releaseIP)
}

// SetDestroyLostApproval records the approved LostFloatingIPs signature for an
// ongoing destroy tied to (projectID, vmID, releaseIP) so async continuations
// detect newly added or modified receipts across calls and restarts.
func (f *File) SetDestroyLostApproval(projectID, vmID string, releaseIP bool, sig string) {
	if f == nil || vmID == "" || sig == "" {
		return
	}
	if f.destroyLostApprovals == nil {
		f.destroyLostApprovals = map[string]destroyLostApproval{}
	}
	proj := projectscope.Canonical(projectID)
	f.destroyLostApprovals[destroyLostApprovalKey(proj, vmID, releaseIP)] = destroyLostApproval{
		ProjectID: proj,
		VMID:      vmID,
		ReleaseIP: releaseIP,
		Sig:       sig,
	}
}

// DestroyLostApproval returns the approved LostFloatingIPs signature persisted
// for an ongoing destroy of (projectID, vmID, releaseIP), if any.
func (f *File) DestroyLostApproval(projectID, vmID string, releaseIP bool) (string, bool) {
	if f == nil || vmID == "" || len(f.destroyLostApprovals) == 0 {
		return "", false
	}
	a, ok := f.destroyLostApprovals[destroyLostApprovalKey(projectID, vmID, releaseIP)]
	if !ok || a.Sig == "" {
		return "", false
	}
	return a.Sig, true
}

// ClearDestroyLostApproval removes any persisted LostFloatingIPs destroy
// approval entries for (projectID, vmID) once cleanup finishes.
func (f *File) ClearDestroyLostApproval(projectID, vmID string) {
	if f == nil || vmID == "" || len(f.destroyLostApprovals) == 0 {
		return
	}
	delete(f.destroyLostApprovals, destroyLostApprovalKey(projectID, vmID, true))
	delete(f.destroyLostApprovals, destroyLostApprovalKey(projectID, vmID, false))
	if len(f.destroyLostApprovals) == 0 {
		f.destroyLostApprovals = nil
	}
}

// StoredAddressMarks copies receipts with their original on-disk project IDs.
func (f *File) StoredAddressMarks() []LostFloatingIP {
	marks := make([]LostFloatingIP, len(f.LostFloatingIPs))
	for i, m := range f.LostFloatingIPs {
		marks[i] = m.Stored()
	}
	return marks
}

// FindDeployment returns the first deployment with the given ID, or nil.
func (f *File) FindDeployment(id string) *DeploymentRecord {
	for i := range f.Deployments {
		if f.Deployments[i].ID == id {
			return &f.Deployments[i]
		}
	}
	return nil
}

// ActiveDeployment returns the first deployment with status != "destroyed", or nil.
func (f *File) ActiveDeployment() *DeploymentRecord {
	for i := range f.Deployments {
		if f.Deployments[i].Status != "destroyed" {
			return &f.Deployments[i]
		}
	}
	return nil
}

// SourceProvision is DeploymentRecord.Source of a VM of provision.
const SourceProvision = "provision"

// SourceDeployApply is DeploymentRecord.Source of a VM of deploy_apply
// (D82).
const SourceDeployApply = "deploy_apply"

// ActiveComposeDeployment returns the first deployment not destroyed that
// deploy works on — not the VM of provision (Source), which runs no
// compose file (D62) — or nil.
func (f *File) ActiveComposeDeployment() *DeploymentRecord {
	for i := range f.Deployments {
		if f.Deployments[i].Status != "destroyed" && f.Deployments[i].Source != SourceProvision {
			return &f.Deployments[i]
		}
	}
	return nil
}

// PrimaryDeployment is the deployment logs, verify and status work on
// without a target: deploy's (ActiveComposeDeployment) — provision's VM
// next to it runs no compose file (D62; agent run of 1.7.0, №3) — else the
// first not destroyed, provision's VM of a folder that has nothing else;
// nil when there is none.
func (f *File) PrimaryDeployment() *DeploymentRecord {
	if d := f.ActiveComposeDeployment(); d != nil {
		return d
	}
	return f.ActiveDeployment()
}

// ActiveDeployments returns every deployment not destroyed, in file order.
// A directory normally holds one; provision (evo vm create) adds a record of
// its own VM next to a deploy's.
func (f *File) ActiveDeployments() []*DeploymentRecord {
	var out []*DeploymentRecord
	for i := range f.Deployments {
		if f.Deployments[i].Status != "destroyed" {
			out = append(out, &f.Deployments[i])
		}
	}
	return out
}

// UpsertDeployment adds or updates a deployment record by ID.
func (f *File) UpsertDeployment(rec DeploymentRecord) {
	_ = f.TryUpsertDeployment(rec)
}

// TryUpsertDeployment adds or updates a deployment record by ID, returning
// false without modifying state if an existing incompatible record with a VM
// access binding forbids overwriting it.
func (f *File) TryUpsertDeployment(rec DeploymentRecord) bool {
	idx := -1
	for i := range f.Deployments {
		if f.Deployments[i].ID == rec.ID {
			idx = i
			break
		}
	}
	if idx >= 0 {
		old := &f.Deployments[idx]
		if old.VMAccessID(old.ProjectID, old.CreatedBy) != "" {
			// Reject incompatible cross-project or cross-source/plan overwrites
			// that would erase the existing owner's VM access binding.
			if (rec.VMID != "" && rec.VMID != old.VMID) ||
				(rec.ProjectID != "" && rec.ProjectID != old.ProjectID) ||
				(rec.Source != "" && rec.Source != old.Source) ||
				(old.Source == SourceDeployApply && rec.PlanID != "" && rec.PlanID != old.PlanID) {
				return false
			}
			if rec.VMID == "" {
				rec.VMID = old.VMID
			}
			if rec.ProjectID == "" {
				rec.ProjectID = old.ProjectID
			}
			if rec.Source == "" {
				rec.Source = old.Source
			}
			if rec.PlanID == "" {
				rec.PlanID = old.PlanID
			}
		}
	}

	pendingID := ""
	pendingOwner := ""
	if a, ok := f.pendingAccess[rec.vmAccessID]; ok && a.ProjectID == rec.ProjectID && a.Owner == rec.CreatedBy.VMAccessOwner() && rec.ID != "" && rec.ID == rec.VMID {
		validSource := (rec.Source == SourceProvision && a.PlanID == "") ||
			(rec.Source == SourceDeployApply && a.PlanID != "" && a.PlanID == rec.PlanID)
		if validSource {
			rec.vmAccessIntent = a.IntentID
			rec.vmAccessPlanID = a.PlanID
			pendingID = rec.vmAccessID
			pendingOwner = a.Owner
		}
	}

	if idx >= 0 {
		if rec.clearVMAccess {
			old := &f.Deployments[idx]
			if old.vmAccessID != "" && old.CreatedBy != nil {
				if same, known := old.CreatedBy.MatchRuleOwner(rec.CreatedBy); !same || !known {
					rec.PreserveVMAccessFrom(old)
				} else {
					delete(f.pendingAccess, old.vmAccessID)
				}
			}
		} else {
			rec.PreserveVMAccessFrom(&f.Deployments[idx])
		}
		rec.clearVMAccess = false
		if pendingID != "" && rec.vmAccessID == pendingID && rec.CreatedBy.VMAccessOwner() == pendingOwner {
			delete(f.pendingAccess, pendingID)
		}
		f.Deployments[idx] = rec
		return true
	}
	rec.clearVMAccess = false
	if pendingID != "" {
		delete(f.pendingAccess, pendingID)
	}
	f.Deployments = append(f.Deployments, rec)
	return true
}

// RemoveDeployment removes a deployment by ID.
func (f *File) RemoveDeployment(id string) {
	n := 0
	for _, d := range f.Deployments {
		if d.ID != id {
			f.Deployments[n] = d
			n++
		}
	}
	f.Deployments = f.Deployments[:n]
}

// UpToDate reports whether the deployment of rec finished with the compose
// file of hash: a repeat of deploy then has nothing to do (unchanged). A
// deploy cut before 'docker compose up' — at the wait for SSH, by the
// bound of the call (D69) — leaves the record running with the new
// ComposeHash and the old DeployedHash: not up to date, the repeat goes on.
// A record from before 1.8.1 has no DeployedHash: one of deploy keeps the
// old rule (its ComposeHash); one of deploy_apply, whose record is running
// before anything ran on the VM, is never up to date.
func (r *DeploymentRecord) UpToDate(hash string) bool {
	if r.Status != "running" {
		return false
	}
	if r.FloatingIPUnconfirmed || (r.FloatingIPID != "" && strings.TrimSpace(r.VMIP) == "") {
		return false
	}
	done := r.DeployedHash
	if done == "" && r.Source != SourceDeployApply {
		done = r.ComposeHash
	}
	return done != "" && done == hash
}
