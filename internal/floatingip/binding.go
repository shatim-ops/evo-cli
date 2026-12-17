// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package floatingip

import (
	stderrors "errors"
	"slices"
	"strings"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

// VMAttachedFIP describes a single floating IP observed attached to a VM or
// one of its interfaces.
type VMAttachedFIP struct {
	ID        string
	Name      string
	IPAddress string
	Card      *provision.FloatingIP
}

// VMBindingResult summarizes floating IP bindings observed for a VM across
// both VMDetail interfaces and the project's floating IP list.
type VMBindingResult struct {
	PrimaryIfaceID string
	IfaceIDs       []string
	Attached       *VMAttachedFIP
	Ambiguous      bool
	AmbiguousIDs   []string
	Conflict       bool
}

// MatchIDs returns the VM UUID and all interface UUIDs belonging to the VM.
func (r VMBindingResult) MatchIDs(vmID string) []string {
	var ids []string
	add := func(id string) {
		if id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	add(vmID)
	add(r.PrimaryIfaceID)
	for _, id := range r.IfaceIDs {
		add(id)
	}
	return ids
}

// AmbiguousBindingError reports conflicting or multiple floating IP bindings
// observed on a VM. Callers must stop without attaching/creating a floating IP
// or proceeding to security group / running transitions.
type AmbiguousBindingError struct {
	VMID   string
	Detail string
	err    error
}

func (e *AmbiguousBindingError) Error() string { return e.err.Error() }
func (e *AmbiguousBindingError) Unwrap() error { return e.err }

// AsAmbiguousBinding unwraps AmbiguousBindingError from err.
func AsAmbiguousBinding(err error) (*AmbiguousBindingError, bool) {
	var target *AmbiguousBindingError
	return target, stderrors.As(err, &target)
}

// AmbiguousErr builds an AmbiguousBindingError for vmID using the conflicting
// or multiple floating IP identifiers recorded in r.
func (r VMBindingResult) AmbiguousErr(vmID string) error {
	detail := strings.Join(r.AmbiguousIDs, ", ")
	if detail == "" {
		detail = i18n.T("conflicting or multiple addresses", "конфликтующие или несколько адресов")
	}
	return &AmbiguousBindingError{
		VMID:   vmID,
		Detail: detail,
		err: clerrors.New(clerrors.CodeAPIError,
			i18n.Tf("floating IP binding for VM %q is ambiguous (%s); no new floating IP was created",
				"привязка floating IP для ВМ %q неоднозначна (%s); новый floating IP не создан", vmID, detail),
			i18n.T("Check the VM interfaces and floating IPs before retrying.",
				"Проверьте интерфейсы ВМ и список floating IP перед повтором.")),
	}
}

func stateUsableForVM(st string) bool {
	st = strings.ToLower(strings.TrimSpace(st))
	return !provision.DeletingState(st) && st != "detaching" && !strings.HasPrefix(st, "error")
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// ResolveVMBound unifies already-attached floating IP detection across
// provision, deploy, and deploy_apply using three signals: VM UUID on FIP
// cards, primary and VM interface UUIDs on FIP cards, and FloatingIP on
// VMDetail interfaces. Multiple distinct addresses or conflicting VM/NAT
// bindings mark Ambiguous.
func ResolveVMBound(detail *provision.VMDetail, vmID string, fips []*provision.FloatingIP) VMBindingResult {
	var res VMBindingResult
	if detail != nil && (detail.ID == "" || vmID == "" || detail.ID == vmID) {
		res.PrimaryIfaceID = detail.PrimaryInterfaceID()
		if res.PrimaryIfaceID != "" {
			res.IfaceIDs = append(res.IfaceIDs, res.PrimaryIfaceID)
		}
		for _, in := range detail.Interfaces {
			if in.ID != "" && !slices.Contains(res.IfaceIDs, in.ID) {
				res.IfaceIDs = append(res.IfaceIDs, in.ID)
			}
		}
	}
	matchIDs := res.MatchIDs(vmID)

	byID := make(map[string]*provision.FloatingIP, len(fips))
	byIP := make(map[string][]*provision.FloatingIP, len(fips))
	for _, f := range fips {
		if f == nil {
			continue
		}
		if f.ID != "" {
			byID[f.ID] = f
		}
		if f.IPAddress != "" && !f.OnNATGateway() && stateUsableForVM(f.EffectiveState()) {
			byIP[f.IPAddress] = append(byIP[f.IPAddress], f)
		}
	}

	var candidates []VMAttachedFIP
	addCandidate := func(c VMAttachedFIP) {
		for i := range candidates {
			sameID := c.ID != "" && candidates[i].ID != "" && c.ID == candidates[i].ID
			sameIP := (c.ID == "" || candidates[i].ID == "") && c.IPAddress != "" && candidates[i].IPAddress != "" && c.IPAddress == candidates[i].IPAddress
			if sameID || sameIP {
				if candidates[i].ID == "" {
					candidates[i].ID = c.ID
				}
				if candidates[i].Name == "" {
					candidates[i].Name = c.Name
				}
				if candidates[i].IPAddress == "" {
					candidates[i].IPAddress = c.IPAddress
				}
				if candidates[i].Card == nil {
					candidates[i].Card = c.Card
				}
				return
			}
		}
		candidates = append(candidates, c)
	}

	for _, f := range fips {
		if f == nil || !stateUsableForVM(f.EffectiveState()) {
			continue
		}
		if !f.BoundToAny(matchIDs...) {
			continue
		}
		if f.OnNATGateway() || (f.BoundVMID() != "" && vmID != "" && f.BoundVMID() != vmID) {
			res.Conflict = true
			res.Ambiguous = true
			if label := firstNonEmptyStr(f.ID, f.IPAddress, f.Name); label != "" {
				res.AmbiguousIDs = append(res.AmbiguousIDs, label)
			}
			continue
		}
		addCandidate(VMAttachedFIP{
			ID:        f.ID,
			Name:      f.Name,
			IPAddress: f.IPAddress,
			Card:      f,
		})
	}

	if detail != nil && (detail.ID == "" || vmID == "" || detail.ID == vmID) {
		for _, in := range detail.Interfaces {
			if in.FloatingIP == nil || !stateUsableForVM(in.FloatingIP.EffectiveState()) {
				continue
			}
			if in.FloatingIP.ID == "" && in.FloatingIP.IPAddress == "" && in.FloatingIP.Name == "" {
				continue
			}
			cand := VMAttachedFIP{
				ID:        in.FloatingIP.ID,
				Name:      in.FloatingIP.Name,
				IPAddress: in.FloatingIP.IPAddress,
			}
			if cand.ID != "" {
				if card := byID[cand.ID]; card != nil {
					if card.OnNATGateway() || (card.BoundVMID() != "" && vmID != "" && card.BoundVMID() != vmID) {
						res.Conflict = true
						res.Ambiguous = true
						res.AmbiguousIDs = append(res.AmbiguousIDs, cand.ID)
						continue
					}
					cand.Name = firstNonEmptyStr(cand.Name, card.Name)
					cand.IPAddress = firstNonEmptyStr(cand.IPAddress, card.IPAddress)
					cand.Card = card
				}
			} else if cand.IPAddress != "" {
				matched := byIP[cand.IPAddress]
				if len(matched) > 1 {
					res.Ambiguous = true
					for _, card := range matched {
						res.AmbiguousIDs = append(res.AmbiguousIDs, firstNonEmptyStr(card.ID, card.IPAddress))
					}
					continue
				}
				if len(matched) == 1 {
					card := matched[0]
					if card.BoundVMID() != "" && vmID != "" && card.BoundVMID() != vmID {
						res.Conflict = true
						res.Ambiguous = true
						res.AmbiguousIDs = append(res.AmbiguousIDs, firstNonEmptyStr(card.ID, card.IPAddress))
						continue
					}
					cand.ID = card.ID
					cand.Name = firstNonEmptyStr(cand.Name, card.Name)
					cand.Card = card
				}
			}
			addCandidate(cand)
		}
	}

	if res.Conflict || len(candidates) > 1 {
		res.Ambiguous = true
		for _, c := range candidates {
			if label := firstNonEmptyStr(c.ID, c.IPAddress, c.Name); label != "" && !slices.Contains(res.AmbiguousIDs, label) {
				res.AmbiguousIDs = append(res.AmbiguousIDs, label)
			}
		}
		return res
	}
	if len(candidates) == 1 {
		c := candidates[0]
		res.Attached = &c
	}
	return res
}
