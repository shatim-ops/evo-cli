// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package state

import (
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
)

type vmAccessBinding struct {
	ID     string `json:"id"`
	Intent string `json:"intent,omitempty"`
	PlanID string `json:"plan_id,omitempty"`
}

// A lost response can leave the VM ID unknown. Never associate an attempt
// with a VM by name on retry.
type accessAttempt struct {
	ProjectID   string `json:"project_id"`
	Owner       string `json:"owner"`
	VMName      string `json:"vm_name"`
	IntentID    string `json:"intent_id,omitempty"`
	PlanID      string `json:"plan_id,omitempty"`
	Description string `json:"description,omitempty"`
}

// deployAttempt tracks a VM create request whose outcome is unknown
// even when no local password file was needed.
type deployAttempt struct {
	ProjectID         string    `json:"project_id"`
	Owner             string    `json:"owner,omitempty"`
	CreatedBy         *Maker    `json:"created_by,omitempty"`
	VMName            string    `json:"vm_name"`
	PlanID            string    `json:"plan_id,omitempty"`
	IntentID          string    `json:"intent_id,omitempty"`
	Description       string    `json:"description"`
	FloatingIPID      string    `json:"floating_ip_id,omitempty"`
	FloatingIP        string    `json:"floating_ip,omitempty"`
	SSHUser           string    `json:"ssh_user,omitempty"`
	Region            string    `json:"region,omitempty"`
	VMFlavor          string    `json:"vm_flavor,omitempty"`
	ZoneName          string    `json:"zone_name,omitempty"`
	FlavorName        string    `json:"flavor_name,omitempty"`
	SecurityGroupID   string    `json:"security_group_id,omitempty"`
	SecurityGroupName string    `json:"security_group_name,omitempty"`
	ComposePath       string    `json:"compose_path,omitempty"`
	ComposeHash       string    `json:"compose_hash,omitempty"`
	StartedAt         time.Time `json:"started_at,omitempty"`
	DestroyVMID       string    `json:"destroy_vm_id,omitempty"`
	DestroyReleaseIP  *bool     `json:"destroy_release_ip,omitempty"`
}

// EngineDeployAttempt describes an unresolved Engine.Deploy VM create attempt
// retained for reconciliation after an unknown outcome such as HTTP 408.
type EngineDeployAttempt struct {
	ProjectID         string
	Owner             string
	CreatedBy         *Maker
	VMName            string
	Description       string
	FloatingIPID      string
	FloatingIP        string
	SSHUser           string
	Region            string
	VMFlavor          string
	ZoneName          string
	FlavorName        string
	SecurityGroupID   string
	SecurityGroupName string
	ComposePath       string
	ComposeHash       string
	StartedAt         time.Time
	DestroyVMID       string
	DestroyReleaseIP  *bool
}

// DeployAccessAttempt describes an unresolved deploy_apply attempt for a plan.
type DeployAccessAttempt struct {
	ID          string
	PlanID      string
	VMName      string
	IntentID    string
	Description string
	Owner       string
	Path        string
}

// VMAccessOwner identifies the principal allowed to recover a local VM access file.
func (m *Maker) VMAccessOwner() string {
	if m != nil {
		if m.ServiceAccountID != "" {
			digest := sha256.Sum256([]byte(m.ServiceAccountID))
			return "account:" + hex.EncodeToString(digest[:])
		}
		if m.ruleKeyDigest != "" {
			return "key:" + m.ruleKeyDigest
		}
	}
	return ""
}

// NoteVMAccess records the attempt before the first billable request.
func (f *File) NoteVMAccess(id, project, name, intentID string, maker *Maker) {
	if config.VMAccessPath(id) == "" {
		return
	}
	if f.pendingAccess == nil {
		f.pendingAccess = map[string]accessAttempt{}
	}
	f.pendingAccess[id] = accessAttempt{ProjectID: project, Owner: maker.VMAccessOwner(), VMName: name, IntentID: intentID}
}

// NoteDeployVMAccess records a deploy_apply password-file attempt before the
// first billable request, binding project, owner, plan, intent and request marker.
func (f *File) NoteDeployVMAccess(id, project, name, planID, intentID, description string, maker *Maker) {
	if config.VMAccessPath(id) == "" || planID == "" {
		return
	}
	if f.pendingAccess == nil {
		f.pendingAccess = map[string]accessAttempt{}
	}
	f.pendingAccess[id] = accessAttempt{
		ProjectID:   project,
		Owner:       maker.VMAccessOwner(),
		VMName:      name,
		IntentID:    intentID,
		PlanID:      planID,
		Description: description,
	}
}

// NoteDeployAttempt records a deploy_apply attempt marker for reconciliation on retry.
func (f *File) NoteDeployAttempt(project, name, planID, intentID, description string, maker *Maker) {
	if planID == "" || description == "" {
		return
	}
	if f.pendingDeploy == nil {
		f.pendingDeploy = map[string]deployAttempt{}
	}
	f.pendingDeploy[description] = deployAttempt{
		ProjectID:   project,
		Owner:       maker.VMAccessOwner(),
		VMName:      name,
		PlanID:      planID,
		IntentID:    intentID,
		Description: description,
	}
}

// ForgetDeployAttempt removes a deploy_apply attempt marker once its outcome is established.
func (f *File) ForgetDeployAttempt(description string) { delete(f.pendingDeploy, description) }

func cloneMaker(m *Maker) *Maker {
	if m == nil {
		return nil
	}
	cp := *m
	return &cp
}

func cloneBoolPtr(b *bool) *bool {
	if b == nil {
		return nil
	}
	v := *b
	return &v
}

// NoteEngineDeployAttempt records an unresolved Engine.Deploy VM create attempt
// together with any reserved boot floating IP so a later deploy reconciles by
// attempt marker instead of creating a duplicate VM or releasing an attached IP.
func (f *File) NoteEngineDeployAttempt(a EngineDeployAttempt, maker *Maker) {
	if a.ProjectID == "" || a.VMName == "" || a.Description == "" {
		return
	}
	if f.pendingDeploy == nil {
		f.pendingDeploy = map[string]deployAttempt{}
	}
	if maker == nil {
		maker = a.CreatedBy
	}
	owner := a.Owner
	if owner == "" {
		owner = maker.VMAccessOwner()
	}
	f.pendingDeploy[a.Description] = deployAttempt{
		ProjectID:         a.ProjectID,
		Owner:             owner,
		CreatedBy:         cloneMaker(maker),
		VMName:            a.VMName,
		Description:       a.Description,
		FloatingIPID:      a.FloatingIPID,
		FloatingIP:        a.FloatingIP,
		SSHUser:           a.SSHUser,
		Region:            a.Region,
		VMFlavor:          a.VMFlavor,
		ZoneName:          a.ZoneName,
		FlavorName:        a.FlavorName,
		SecurityGroupID:   a.SecurityGroupID,
		SecurityGroupName: a.SecurityGroupName,
		ComposePath:       a.ComposePath,
		ComposeHash:       a.ComposeHash,
		StartedAt:         a.StartedAt,
		DestroyVMID:       a.DestroyVMID,
		DestroyReleaseIP:  cloneBoolPtr(a.DestroyReleaseIP),
	}
}

// CheckpointEngineDeployAttemptDestroy binds a pending Engine.Deploy attempt
// to the VM UUID being deleted and the operator's release_ip decision before
// sending DELETE, so a retry in a new process after the VM disappears closes
// this exact attempt and honors the original release_ip choice.
func (f *File) CheckpointEngineDeployAttemptDestroy(description, vmID string, releaseIP bool) bool {
	if f == nil || description == "" || vmID == "" {
		return false
	}
	d, ok := f.pendingDeploy[description]
	if !ok || d.PlanID != "" {
		return false
	}
	if d.DestroyVMID != "" && d.DestroyVMID != vmID {
		return false
	}
	if d.DestroyReleaseIP != nil && *d.DestroyReleaseIP != releaseIP {
		return false
	}
	if d.DestroyVMID == "" {
		d.DestroyVMID = vmID
	}
	if d.DestroyReleaseIP == nil {
		v := releaseIP
		d.DestroyReleaseIP = &v
	}
	f.pendingDeploy[description] = d
	return true
}

// PendingEngineDeployAttemptByDestroyVM returns the pending Engine.Deploy
// attempt previously checkpointed for deletion of vmID.
func (f *File) PendingEngineDeployAttemptByDestroyVM(vmID string) (EngineDeployAttempt, bool) {
	if f == nil || vmID == "" {
		return EngineDeployAttempt{}, false
	}
	for _, d := range f.pendingDeploy {
		if d.PlanID == "" && d.Description != "" && d.DestroyVMID == vmID {
			return engineDeployAttemptFrom(d), true
		}
	}
	return EngineDeployAttempt{}, false
}

func engineDeployAttemptFrom(d deployAttempt) EngineDeployAttempt {
	return EngineDeployAttempt{
		ProjectID:         d.ProjectID,
		Owner:             d.Owner,
		CreatedBy:         cloneMaker(d.CreatedBy),
		VMName:            d.VMName,
		Description:       d.Description,
		FloatingIPID:      d.FloatingIPID,
		FloatingIP:        d.FloatingIP,
		SSHUser:           d.SSHUser,
		Region:            d.Region,
		VMFlavor:          d.VMFlavor,
		ZoneName:          d.ZoneName,
		FlavorName:        d.FlavorName,
		SecurityGroupID:   d.SecurityGroupID,
		SecurityGroupName: d.SecurityGroupName,
		ComposePath:       d.ComposePath,
		ComposeHash:       d.ComposeHash,
		StartedAt:         d.StartedAt,
		DestroyVMID:       d.DestroyVMID,
		DestroyReleaseIP:  cloneBoolPtr(d.DestroyReleaseIP),
	}
}

// PendingEngineDeployAttempts returns unresolved Engine.Deploy attempts for
// project and vmName (those without a deploy_apply plan_id).
func (f *File) PendingEngineDeployAttempts(project, vmName string) []EngineDeployAttempt {
	if f == nil || project == "" || vmName == "" {
		return nil
	}
	var out []EngineDeployAttempt
	for _, d := range f.pendingDeploy {
		if d.PlanID != "" || d.Description == "" || d.ProjectID != project || d.VMName != vmName {
			continue
		}
		out = append(out, engineDeployAttemptFrom(d))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Description < out[j].Description })
	return out
}

// AllPendingEngineDeployAttempts returns all unresolved Engine.Deploy attempts
// recorded in this state file (those without a deploy_apply plan_id).
func (f *File) AllPendingEngineDeployAttempts() []EngineDeployAttempt {
	if f == nil {
		return nil
	}
	var out []EngineDeployAttempt
	for _, d := range f.pendingDeploy {
		if d.PlanID != "" || d.Description == "" {
			continue
		}
		out = append(out, engineDeployAttemptFrom(d))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ProjectID != out[j].ProjectID {
			return out[i].ProjectID < out[j].ProjectID
		}
		if out[i].VMName != out[j].VMName {
			return out[i].VMName < out[j].VMName
		}
		return out[i].Description < out[j].Description
	})
	return out
}

// ForgetVMAccess drops only this attempt's receipt after a definite refusal.
func (f *File) ForgetVMAccess(id string) { delete(f.pendingAccess, id) }

// VMAccessLocation describes the local attempt, without claiming a VM exists.
type VMAccessLocation struct{ Name, Path string }

// PendingDeployAttempts returns unresolved deploy_apply attempts for project and planID.
func (f *File) PendingDeployAttempts(project, planID string) []DeployAccessAttempt {
	if project == "" || planID == "" {
		return nil
	}
	var out []DeployAccessAttempt
	seenDesc := map[string]bool{}
	for id, a := range f.pendingAccess {
		path := config.VMAccessPath(id)
		if path != "" && a.ProjectID == project && a.PlanID == planID && a.Description != "" {
			seenDesc[a.Description] = true
			out = append(out, DeployAccessAttempt{
				ID:          id,
				PlanID:      a.PlanID,
				VMName:      a.VMName,
				IntentID:    a.IntentID,
				Description: a.Description,
				Owner:       a.Owner,
				Path:        path,
			})
		}
	}
	for desc, d := range f.pendingDeploy {
		if d.ProjectID == project && d.PlanID == planID && d.Description != "" && !seenDesc[desc] {
			out = append(out, DeployAccessAttempt{
				PlanID:      d.PlanID,
				VMName:      d.VMName,
				IntentID:    d.IntentID,
				Description: d.Description,
				Owner:       d.Owner,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Path != out[j].Path {
			return out[i].Path < out[j].Path
		}
		return out[i].Description < out[j].Description
	})
	return out
}

// PendingVMAccess returns receipts visible to the active principal and
// project. An empty intent ID selects all of their attempts for doctor.
func (f *File) PendingVMAccess(project string, maker *Maker, intentID string) []VMAccessLocation {
	owner := maker.VMAccessOwner()
	if project == "" || owner == "" {
		return nil
	}
	var result []VMAccessLocation
	for id, a := range f.pendingAccess {
		path := config.VMAccessPath(id)
		if path != "" && a.ProjectID == project && a.Owner == owner && (intentID == "" || intentID == a.IntentID) {
			result = append(result, VMAccessLocation{Name: a.VMName, Path: path})
		}
	}
	if intentID != "" {
		for _, d := range f.Deployments {
			if d.vmAccessIntent == intentID {
				if path := config.VMAccessPath(d.VMAccessID(project, maker)); path != "" {
					result = append(result, VMAccessLocation{Name: d.VMName, Path: path})
				}
			}
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Path < result[j].Path })
	return result
}

// SetVMAccessID binds the new VM's opaque file identifier to this record.
func (r *DeploymentRecord) SetVMAccessID(id string) {
	if config.VMAccessPath(id) != "" {
		r.vmAccessID = id
	}
}

// SetDeployVMAccessID binds a deploy_apply access file and its plan_id to this record.
func (r *DeploymentRecord) SetDeployVMAccessID(id, planID string) {
	if config.VMAccessPath(id) != "" && planID != "" {
		r.vmAccessID = id
		r.vmAccessPlanID = planID
		r.clearVMAccess = false
	}
}

// ClearVMAccess explicitly drops any previous VM access file binding once the
// generated password has been delivered directly to the owner and the local
// access file is being removed.
func (r *DeploymentRecord) ClearVMAccess() {
	r.vmAccessID = ""
	r.vmAccessIntent = ""
	r.vmAccessPlanID = ""
	r.clearVMAccess = true
}

// PreserveVMAccessFrom keeps the original owner and proven VM access binding
// across lifecycle updates (such as creating -> running or retry adoption),
// even when another principal writes the status update.
func (r *DeploymentRecord) PreserveVMAccessFrom(old *DeploymentRecord) {
	if old == nil || old.vmAccessID == "" {
		return
	}
	if old.ID == "" || old.ID != old.VMID || r.ID != r.VMID || old.ID != r.ID {
		return
	}
	if old.ProjectID == "" || old.ProjectID != r.ProjectID || old.Source != r.Source {
		return
	}
	switch old.Source {
	case SourceProvision:
	case SourceDeployApply:
		if old.PlanID == "" || old.PlanID != r.PlanID || old.vmAccessPlanID != old.PlanID {
			return
		}
	default:
		return
	}
	if old.CreatedBy == nil || old.CreatedBy.VMAccessOwner() == "" {
		return
	}
	same, known := old.CreatedBy.MatchRuleOwner(r.CreatedBy)
	if !same || !known {
		r.CreatedBy = old.CreatedBy
		r.vmAccessID = old.vmAccessID
		r.vmAccessIntent = old.vmAccessIntent
		r.vmAccessPlanID = old.vmAccessPlanID
		return
	}
	if r.vmAccessID == "" {
		r.vmAccessID = old.vmAccessID
		r.vmAccessIntent = old.vmAccessIntent
		r.vmAccessPlanID = old.vmAccessPlanID
		return
	}
	if r.vmAccessID == old.vmAccessID {
		if r.vmAccessIntent == "" {
			r.vmAccessIntent = old.vmAccessIntent
		}
		if r.vmAccessPlanID == "" {
			r.vmAccessPlanID = old.vmAccessPlanID
		}
	}
}

// VMAccessID requires positive evidence for the active project and principal.
func (r *DeploymentRecord) VMAccessID(project string, maker *Maker) string {
	if project == "" || r.ProjectID != project || r.VMID == "" || r.VMID != r.ID {
		return ""
	}
	switch r.Source {
	case SourceProvision:
	case SourceDeployApply:
		if r.PlanID == "" || r.vmAccessPlanID == "" || r.vmAccessPlanID != r.PlanID {
			return ""
		}
	default:
		return ""
	}
	if same, known := r.CreatedBy.MatchRuleOwner(maker); !same || !known {
		return ""
	}
	return r.vmAccessID
}
