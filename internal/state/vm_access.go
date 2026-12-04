// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package state

import (
	"crypto/sha256"
	"encoding/hex"
	"sort"

	"github.com/shatim-ops/evo-cli/internal/config"
)

type vmAccessBinding struct {
	ID     string `json:"id"`
	Intent string `json:"intent,omitempty"`
}

// A lost response can leave the VM ID unknown. Never associate an attempt
// with a VM by name on retry.
type accessAttempt struct {
	ProjectID string `json:"project_id"`
	Owner     string `json:"owner"`
	VMName    string `json:"vm_name"`
	IntentID  string `json:"intent_id,omitempty"`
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

// ForgetVMAccess drops only this attempt's receipt after a definite refusal.
func (f *File) ForgetVMAccess(id string) { delete(f.pendingAccess, id) }

// VMAccessLocation describes the local attempt, without claiming a VM exists.
type VMAccessLocation struct{ Name, Path string }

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

// VMAccessID requires positive evidence for the active project and principal.
func (r *DeploymentRecord) VMAccessID(project string, maker *Maker) string {
	if project == "" || r.ProjectID != project || r.Source != SourceProvision || r.VMID == "" || r.VMID != r.ID {
		return ""
	}
	if same, known := r.CreatedBy.MatchRuleOwner(maker); !same || !known {
		return ""
	}
	return r.vmAccessID
}
