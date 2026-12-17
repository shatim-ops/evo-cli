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
	"github.com/shatim-ops/evo-cli/internal/projectscope"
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
	PrimaryIfaceID    string
	IfaceIDs          []string
	IfaceListComplete bool
	Attached          *VMAttachedFIP
	Ambiguous         bool
	AmbiguousIDs      []string
	Conflict          bool
	Inconsistent      bool
	ContradictoryIDs  []string
}

func sameCanonicalID(a, b string) bool {
	ca := projectscope.Canonical(a)
	return ca != "" && ca == projectscope.Canonical(b)
}

func containsCanonicalID(ids []string, target string) bool {
	want := projectscope.Canonical(target)
	if want == "" {
		return false
	}
	for _, id := range ids {
		if projectscope.Canonical(id) == want {
			return true
		}
	}
	return false
}

// ValidateVMDetail verifies that a non-nil VMDetail with a non-empty ID
// canonically matches targetVMID. A mismatch returns a fatal AmbiguousBindingError
// with CodeAPIError so callers never consume interfaces belonging to another VM.
func ValidateVMDetail(detail *provision.VMDetail, targetVMID string) error {
	if detail == nil {
		return nil
	}
	return ValidateVMID(detail.ID, targetVMID)
}

// ValidateVMID checks the ID returned by either VM read before using the
// response for a status check, consent or floating IP assignment.
func ValidateVMID(id, targetVMID string) error {
	if id == "" || targetVMID == "" || sameCanonicalID(id, targetVMID) {
		return nil
	}
	return &AmbiguousBindingError{
		VMID:   targetVMID,
		Detail: id,
		err: clerrors.New(clerrors.CodeAPIError,
			i18n.Tf("VM detail response returned ID %q instead of requested %q",
				"ответ с данными ВМ вернул ID %q вместо запрошенного %q", id, targetVMID),
			i18n.T("Check the VM interfaces and floating IPs before retrying.",
				"Проверьте интерфейсы ВМ и список floating IP перед повтором.")),
	}
}

// AttachInterfaceID returns the validated interface ID to use when attaching
// or creating a new floating IP: the primary interface when marked, else the
// first validated interface of the target VM.
func (r VMBindingResult) AttachInterfaceID() string {
	if r.PrimaryIfaceID != "" {
		return r.PrimaryIfaceID
	}
	if len(r.IfaceIDs) > 0 {
		return r.IfaceIDs[0]
	}
	return ""
}

// CheckTrackedIDs marks r as ambiguous and inconsistent when any of the
// tracked floating IP IDs (recorded, attach, pending, or receipt IDs)
// appeared with contradictory duplicate entries in the project's FIP list.
func (r *VMBindingResult) CheckTrackedIDs(ids ...string) {
	if r == nil || len(r.ContradictoryIDs) == 0 {
		return
	}
	for _, id := range ids {
		if id == "" {
			continue
		}
		if containsCanonicalID(r.ContradictoryIDs, id) {
			r.Ambiguous = true
			r.Inconsistent = true
			if !containsCanonicalID(r.AmbiguousIDs, id) {
				r.AmbiguousIDs = append(r.AmbiguousIDs, id)
			}
		}
	}
}

// IsSingleTrackedConflict reports whether r reflects solely a non-inconsistent
// foreign-binding conflict on one of the caller's tracked floating IP IDs.
func (r VMBindingResult) IsSingleTrackedConflict(trackedIDs ...string) bool {
	if r.Inconsistent || !r.Conflict || len(r.AmbiguousIDs) != 1 {
		return false
	}
	id := r.AmbiguousIDs[0]
	return id != "" && containsCanonicalID(trackedIDs, id)
}

// CardSelfContradictsVM reports whether a single floating IP card has
// conflicting internal structural owner references (across vm, interface.vm,
// interface.vm_id, nat_gateway, interface.nat_gateway, or interface IDs),
// combines NAT gateway ownership with VM/interface ownership, or claims
// attachment to vmID (or one of its interfaces in ifaceIDs) while
// simultaneously naming a NAT gateway, an unidentified or different VM ID, or —
// when ifaceListComplete is true — an interface ID absent from ifaceIDs.
func CardSelfContradictsVM(f *provision.FloatingIP, vmID string, ifaceIDs []string, ifaceListComplete bool) bool {
	if f == nil {
		return false
	}
	refs := f.OwnerRefs()
	if refs.Conflicting {
		return true
	}
	if refs.NATGateway && (len(refs.VMIDs) > 0 || len(refs.IfaceIDs) > 0 || f.Bound()) {
		return true
	}
	matchesVM := vmID != "" && containsCanonicalID(refs.VMIDs, vmID)
	matchesIface := false
	for _, id := range refs.IfaceIDs {
		if containsCanonicalID(ifaceIDs, id) {
			matchesIface = true
			break
		}
	}
	if !matchesVM && !matchesIface {
		return false
	}
	if refs.NATGateway || refs.HasUnidentifiedVM {
		return true
	}
	if vmID != "" {
		for _, id := range refs.VMIDs {
			if !sameCanonicalID(id, vmID) {
				return true
			}
		}
	}
	if ifaceListComplete && matchesVM && len(refs.IfaceIDs) > 0 {
		for _, id := range refs.IfaceIDs {
			if !containsCanonicalID(ifaceIDs, id) {
				return true
			}
		}
	}
	return false
}

// CardSelfContradicts reports whether f contradicts the VM identity or
// confirmed interface set captured in r.
func (r VMBindingResult) CardSelfContradicts(f *provision.FloatingIP, vmID string) bool {
	return CardSelfContradictsVM(f, vmID, r.IfaceIDs, r.IfaceListComplete)
}

// CardBoundToTargetVM reports whether f is consistently bound to vmID or one
// of its validated interfaces in ifaceIDs (including secondary interfaces),
// without any self-contradiction or NAT gateway ownership.
func CardBoundToTargetVM(f *provision.FloatingIP, vmID string, ifaceIDs []string, ifaceListComplete bool) bool {
	if f == nil || f.OnNATGateway() || CardSelfContradictsVM(f, vmID, ifaceIDs, ifaceListComplete) {
		return false
	}
	refs := f.OwnerRefs()
	if refs.HasUnidentifiedVM {
		return false
	}
	if vmID != "" {
		for _, id := range refs.VMIDs {
			if !sameCanonicalID(id, vmID) {
				return false
			}
		}
	}
	if len(ifaceIDs) > 0 {
		for _, id := range refs.IfaceIDs {
			if !containsCanonicalID(ifaceIDs, id) {
				return false
			}
		}
	}
	if vmID != "" && containsCanonicalID(refs.VMIDs, vmID) {
		return true
	}
	for _, id := range refs.IfaceIDs {
		if containsCanonicalID(ifaceIDs, id) {
			return true
		}
	}
	return false
}

// CardBoundToTarget reports whether f is consistently bound to vmID or any
// validated interface captured in r.
func (r VMBindingResult) CardBoundToTarget(f *provision.FloatingIP, vmID string) bool {
	return CardBoundToTargetVM(f, vmID, r.IfaceIDs, r.IfaceListComplete)
}

// CardBoundToOtherVM reports whether f is attached to a NAT gateway or to a
// resource other than (vmID, ifaceIDs).
func CardBoundToOtherVM(f *provision.FloatingIP, vmID string, ifaceIDs []string, ifaceListComplete bool) bool {
	if f == nil {
		return false
	}
	if f.OnNATGateway() {
		return true
	}
	if !f.Bound() {
		return false
	}
	return !CardBoundToTargetVM(f, vmID, ifaceIDs, ifaceListComplete)
}

// CardBoundToOther reports whether f is attached to a NAT gateway or to a
// resource other than vmID and the validated interfaces captured in r.
func (r VMBindingResult) CardBoundToOther(f *provision.FloatingIP, vmID string) bool {
	return CardBoundToOtherVM(f, vmID, r.IfaceIDs, r.IfaceListComplete)
}

// ReadyState rejects floating IP states in which the binding cannot be used.
// A card without a state still needs independent evidence of attachment.
func ReadyState(st string) bool {
	norm := strings.ToLower(strings.TrimSpace(st))
	if provision.DeletingState(norm) || strings.HasPrefix(norm, "error") {
		return false
	}
	switch norm {
	case "creating", "attaching", "detaching", "available", "pending", "building", "updating", "provisioning", "deploying",
		"deleted", "erased", "failed", "terminated", "removed", "destroyed":
		return false
	}
	return true
}

// NestedCard resolves an interface's abbreviated floating IP by ID. If
// the card is absent, use the matching list entry. Without an ID both the
// IP address and the binding must match.
func (r VMBindingResult) NestedCard(in provision.VMInterface, vmID string,
	get func(string) (*provision.FloatingIP, error),
	list func() ([]*provision.FloatingIP, error)) (*provision.FloatingIP, error) {
	nested := in.FloatingIP
	if nested == nil {
		return nil, nil
	}
	check := func(card *provision.FloatingIP) (*provision.FloatingIP, error) {
		// Two different interfaces on this VM cannot both host the same IP.
		ifaceID := card.BoundInterfaceID()
		if (nested.ID != "" && !sameCanonicalID(card.ID, nested.ID)) || r.CardSelfContradicts(card, vmID) ||
			(in.ID != "" && ifaceID != "" && !sameCanonicalID(ifaceID, in.ID) && r.CardBoundToTarget(card, vmID)) {
			return nil, CardContradictionErr(card, vmID)
		}
		return card, nil
	}
	if nested.ID != "" && get != nil {
		card, err := get(nested.ID)
		if err != nil && !ServiceNotFound(err) {
			return nil, err
		}
		if err == nil && card != nil {
			return check(card)
		}
	}
	if list == nil {
		return nil, nil
	}
	cards, err := list()
	if err != nil {
		return nil, err
	}
	for _, card := range cards {
		if card == nil || card.ID == "" {
			continue
		}
		if sameCanonicalID(card.ID, nested.ID) || (nested.ID == "" && nested.IPAddress != "" &&
			card.IPAddress == nested.IPAddress && card.BoundToAny(vmID, in.ID)) {
			return check(card)
		}
	}
	return nil, nil
}

// CardContradictionErr builds a fatal AmbiguousBindingError for a single
// self-contradictory floating IP card.
func CardContradictionErr(f *provision.FloatingIP, vmID string) error {
	var ids []string
	if f != nil {
		if label := firstNonEmptyStr(f.ID, f.IPAddress, f.Name); label != "" {
			ids = []string{label}
		}
	}
	return (&VMBindingResult{
		Conflict:     true,
		Inconsistent: true,
		Ambiguous:    true,
		AmbiguousIDs: ids,
	}).AmbiguousErr(vmID)
}

func canonicalIDSetEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for _, id := range a {
		if !containsCanonicalID(b, id) {
			return false
		}
	}
	return true
}

// cardsContradict checks order-independently whether duplicate floating IP
// cards sharing one ID disagree on effective state, availability/binding/NAT
// flags, structural owners, or non-empty IP addresses across all entries.
func cardsContradict(cards []*provision.FloatingIP) bool {
	if len(cards) < 2 {
		return false
	}
	var (
		hasBase      bool
		baseState    string
		baseAvail    bool
		baseBound    bool
		baseNAT      bool
		baseUnidVM   bool
		baseVMIDs    []string
		baseIfaceIDs []string
		nonEmptyIPs  []string
		allVMIDs     []string
		allIfaceIDs  []string
	)
	for _, c := range cards {
		if c == nil {
			continue
		}
		refs := c.OwnerRefs()
		if refs.Conflicting {
			return true
		}
		st := strings.ToLower(strings.TrimSpace(c.EffectiveState()))
		avail := c.Available()
		bound := c.Bound()
		nat := c.OnNATGateway()
		ip := strings.TrimSpace(c.IPAddress)
		if ip != "" && !slices.Contains(nonEmptyIPs, ip) {
			nonEmptyIPs = append(nonEmptyIPs, ip)
			if len(nonEmptyIPs) > 1 {
				return true
			}
		}
		for _, id := range refs.VMIDs {
			if !containsCanonicalID(allVMIDs, id) {
				allVMIDs = append(allVMIDs, id)
				if len(allVMIDs) > 1 {
					return true
				}
			}
		}
		for _, id := range refs.IfaceIDs {
			if !containsCanonicalID(allIfaceIDs, id) {
				allIfaceIDs = append(allIfaceIDs, id)
				if len(allIfaceIDs) > 1 {
					return true
				}
			}
		}
		if !hasBase {
			hasBase = true
			baseState = st
			baseAvail = avail
			baseBound = bound
			baseNAT = nat
			baseUnidVM = refs.HasUnidentifiedVM
			baseVMIDs = refs.VMIDs
			baseIfaceIDs = refs.IfaceIDs
			continue
		}
		if st != baseState || avail != baseAvail || bound != baseBound || nat != baseNAT || refs.HasUnidentifiedVM != baseUnidVM {
			return true
		}
		if !canonicalIDSetEqual(refs.VMIDs, baseVMIDs) || !canonicalIDSetEqual(refs.IfaceIDs, baseIfaceIDs) {
			return true
		}
	}
	return false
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

// InvalidBinding reports inconsistent cloud data that must stop both
// preview and execution, even when a previous choice was confirmed.
func InvalidBinding(err error) bool {
	_, ambiguous := AsAmbiguousBinding(err)
	return ambiguous || provision.IsIncompleteList(err)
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
	addAmbiguousID := func(label string) {
		if label != "" && !containsCanonicalID(res.AmbiguousIDs, label) {
			res.AmbiguousIDs = append(res.AmbiguousIDs, label)
		}
	}
	detailValid := false
	if detail != nil {
		if ValidateVMDetail(detail, vmID) != nil {
			res.Conflict = true
			res.Inconsistent = true
			res.Ambiguous = true
			addAmbiguousID(detail.ID)
		} else {
			detailValid = true
			res.PrimaryIfaceID = detail.PrimaryInterfaceID()
			if res.PrimaryIfaceID != "" {
				res.IfaceIDs = append(res.IfaceIDs, res.PrimaryIfaceID)
			}
			allHaveID := len(detail.Interfaces) > 0
			for _, in := range detail.Interfaces {
				if in.ID == "" {
					allHaveID = false
					continue
				}
				if !containsCanonicalID(res.IfaceIDs, in.ID) {
					res.IfaceIDs = append(res.IfaceIDs, in.ID)
				}
			}
			res.IfaceListComplete = allHaveID
		}
	}
	matchIDs := res.MatchIDs(vmID)

	byID := make(map[string]*provision.FloatingIP, len(fips))
	byIDAll := make(map[string][]*provision.FloatingIP, len(fips))
	byIP := make(map[string][]*provision.FloatingIP, len(fips))
	for _, f := range fips {
		if f == nil {
			continue
		}
		if f.ID != "" {
			canonID := projectscope.Canonical(f.ID)
			byIDAll[canonID] = append(byIDAll[canonID], f)
			byID[canonID] = f
		}
		if f.IPAddress != "" && !f.OnNATGateway() && stateUsableForVM(f.EffectiveState()) {
			byIP[f.IPAddress] = append(byIP[f.IPAddress], f)
		}
	}
	contradictory := make(map[string]bool)
	for canonID, cards := range byIDAll {
		if cardsContradict(cards) {
			contradictory[canonID] = true
			res.ContradictoryIDs = append(res.ContradictoryIDs, cards[0].ID)
		}
	}

	var candidates []VMAttachedFIP
	addCandidate := func(c VMAttachedFIP) {
		for i := range candidates {
			sameID := c.ID != "" && candidates[i].ID != "" && sameCanonicalID(c.ID, candidates[i].ID)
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
		if f == nil {
			continue
		}
		if f.ID != "" && contradictory[projectscope.Canonical(f.ID)] && f.BoundToAny(matchIDs...) {
			res.Inconsistent = true
			res.Ambiguous = true
			addAmbiguousID(f.ID)
			continue
		}
		if !stateUsableForVM(f.EffectiveState()) {
			continue
		}
		if !f.BoundToAny(matchIDs...) {
			continue
		}
		if res.CardSelfContradicts(f, vmID) {
			res.Conflict = true
			res.Inconsistent = true
			res.Ambiguous = true
			addAmbiguousID(firstNonEmptyStr(f.ID, f.IPAddress, f.Name))
			continue
		}
		addCandidate(VMAttachedFIP{
			ID:        f.ID,
			Name:      f.Name,
			IPAddress: f.IPAddress,
			Card:      f,
		})
	}

	if detailValid {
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
				canonCandID := projectscope.Canonical(cand.ID)
				if contradictory[canonCandID] {
					res.Inconsistent = true
					res.Ambiguous = true
					addAmbiguousID(cand.ID)
					continue
				}
				if card := byID[canonCandID]; card != nil {
					selfContra := res.CardSelfContradicts(card, vmID)
					if selfContra || card.OnNATGateway() || res.CardBoundToOther(card, vmID) {
						res.Conflict = true
						if selfContra {
							res.Inconsistent = true
						}
						res.Ambiguous = true
						addAmbiguousID(cand.ID)
						continue
					}
					cand.Name = firstNonEmptyStr(cand.Name, card.Name)
					cand.IPAddress = firstNonEmptyStr(cand.IPAddress, card.IPAddress)
					cand.Card = card
				}
			} else if cand.IPAddress != "" {
				matched := byIP[cand.IPAddress]
				if len(matched) > 1 {
					res.Inconsistent = true
					res.Ambiguous = true
					for _, card := range matched {
						addAmbiguousID(firstNonEmptyStr(card.ID, card.IPAddress))
					}
					continue
				}
				if len(matched) == 1 {
					card := matched[0]
					if card.ID != "" && contradictory[projectscope.Canonical(card.ID)] {
						res.Inconsistent = true
						res.Ambiguous = true
						addAmbiguousID(card.ID)
						continue
					}
					selfContra := res.CardSelfContradicts(card, vmID)
					if selfContra || res.CardBoundToOther(card, vmID) {
						res.Conflict = true
						if selfContra {
							res.Inconsistent = true
						}
						res.Ambiguous = true
						addAmbiguousID(firstNonEmptyStr(card.ID, card.IPAddress))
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

	if res.Conflict || res.Inconsistent || len(candidates) > 1 {
		res.Ambiguous = true
		if len(candidates) > 1 {
			res.Inconsistent = true
		}
		for _, c := range candidates {
			addAmbiguousID(firstNonEmptyStr(c.ID, c.IPAddress, c.Name))
		}
		return res
	}
	if len(candidates) == 1 {
		c := candidates[0]
		res.Attached = &c
	}
	return res
}
