// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

// Package floatingip is the one rule of the floating IP a deploy reserves
// for its VM — provision, deploy, deploy_apply and the re-run of a deploy
// that gives a VM its missing address: a create whose answer is lost is
// not sent again in the same call, and the call that follows looks for
// that address by its exact name before it asks to reserve another (D107;
// «Риск», conclusion 180, У1, У2 and У4).
//
// The address is billed from its create, and the list of addresses may
// not show it at once (a hypothesis: no run). A second create would
// reserve a second billed address while the first stays bound to nothing.
package floatingip

import (
	"context"
	"crypto/rand"
	stderrors "errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/pager"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// LostError is a create of a floating IP whose answer did not say whether
// the address was made, and that the list does not show by its name: the
// address may exist and be billed. Nothing more was sent.
type LostError struct {
	Attempt string // description sent in this create
	// Name is the exact name the create gave the address.
	Name string
	// Err is the error of the create.
	Err error
}

func (e *LostError) Error() string {
	return i18n.Tf("floating IP %s: the create got no answer: %s", "плавающий IP %s: запрос создания остался без ответа: %s", strconv.Quote(e.Name), strconv.Quote(e.Err.Error()))
}

func (e *LostError) Unwrap() error { return e.Err }

// AskError is a call that would reserve an address for a VM while the
// address an earlier call asked for is not found by its name: whether to
// reserve another is a person's to say (Mark.Answered). Nothing was sent.
type AskError struct {
	Mark state.LostFloatingIP
}

func (e *AskError) Error() string {
	return i18n.Tf("floating IP %s, requested %s, got no answer and its address could not be identified: a person decides whether to reserve another",
		"плавающий IP %s (запрошен %s) остался без ответа, и адрес не удалось определить: решение о резервировании другого принимает человек",
		e.Mark.Name, e.Mark.RequestedAt.UTC().Format(time.RFC3339))
}

// AsLost and AsAsk unwrap the errors of this package.
func AsLost(err error) (*LostError, bool) {
	var e *LostError
	return e, stderrors.As(err, &e)
}

// AsAsk: see AsLost.
func AsAsk(err error) (*AskError, bool) {
	var e *AskError
	return e, stderrors.As(err, &e)
}

// PersistStage distinguishes a local recovery-state write failure before
// POST /floating-ips (no address was requested) from one after POST succeeded
// (an address exists and may be billed).
type PersistStage int

const (
	PersistBeforeCreate PersistStage = iota + 1
	PersistAfterCreate
	PersistAfterRefusal
)

// PersistError reports that persisting a floating IP recovery receipt failed.
// When Stage is PersistBeforeCreate, no POST /floating-ips was sent. When
// Stage is PersistAfterCreate, FIP carries the created resource (including ID)
// so callers surface it for recovery instead of continuing or creating another.
type PersistError struct {
	Stage   PersistStage
	Name    string
	Attempt string
	FIP     *provision.FloatingIP
	Err     error
}

func (e *PersistError) Error() string {
	if e.Stage == PersistAfterCreate && e.FIP != nil && e.FIP.ID != "" {
		return i18n.Tf(
			"floating IP %q (%q): created, but local recovery state could not be saved: %v",
			"floating IP %q (%q): создан, но не удалось сохранить локальное состояние восстановления: %v",
			e.Name, e.FIP.ID, e.Err,
		)
	}
	if e.Stage == PersistAfterRefusal {
		return i18n.Tf(
			"floating IP %q: create was refused, but its local recovery receipt could not be cleared: %v",
			"floating IP %q: создание отклонено, но не удалось удалить локальную квитанцию восстановления: %v",
			e.Name, e.Err,
		)
	}
	return i18n.Tf(
		"floating IP %q: could not save local recovery state before create: %v",
		"floating IP %q: не удалось сохранить локальное состояние восстановления до создания: %v",
		e.Name, e.Err,
	)
}

func (e *PersistError) Unwrap() error { return e.Err }

// AsPersist unwraps a PersistError from err.
func AsPersist(err error) (*PersistError, bool) {
	var e *PersistError
	return e, stderrors.As(err, &e)
}

// Refused reports a create the API answered with a refusal: no address
// came of it, and another create is not a second address — a quota, or a
// status that says the request was not carried out
// (intent.DefiniteRefusal, the one rule of it).
func Refused(err error) bool {
	if _, ok := AsPersist(err); ok {
		return false
	}
	return err != nil && (provision.IsQuotaError(err) || intent.DefiniteRefusal(provision.HTTPStatus(err)))
}

// lookupAttempts and lookupWait bound the reads after a lost create: a
// create cut by the caller (its context done) may still be made a moment
// after the client hung up, so it is read three times.
const (
	lookupAttempts = 3
	lookupWait     = 30 * time.Second
)

// CreateDescriptionPrefix is the marker Reserve puts in Description of every
// floating IP it creates ("evo-fip-<random>"), distinguishing evo-created
// addresses from pre-existing user addresses in the project.
const CreateDescriptionPrefix = "evo-fip-"

// HasCreateMarker reports whether description carries the Reserve marker
// ("evo-fip-<non-empty>").
func HasCreateMarker(description string) bool {
	return strings.HasPrefix(description, CreateDescriptionPrefix) && len(description) > len(CreateDescriptionPrefix)
}

// ReserveHooks persist an in-flight floating IP create attempt before POST
// /floating-ips, clear it on definite refusal, and persist the created resource
// ID as soon as it is known — before any subsequent network call.
type ReserveHooks struct {
	BeforeCreate func(attempt string) error
	OnRefused    func(attempt string) error
	OnCreated    func(fip *provision.FloatingIP, attempt string) error
}

// Reserve sends the create of req once. An answer with the address is the
// address; a refusal (Refused) is its error — the caller may send another.
// Any other outcome — no answer, a 5xx, an answer without an id, a cut —
// sends nothing more: the address is looked for by its exact name among
// those matching both the request description and own. A LostError keeps
// the attempt for a later check. interval is
// the pause between the reads of a cut call; say, when not nil, shows what
// the call does while it reads. Optional hooks persist the attempt before
// POST and the created ID before any subsequent network call.
func Reserve(ctx context.Context, cloud provision.CloudAPI, req provision.CreateFloatingIPRequest,
	own func(provision.FloatingIP) bool, interval time.Duration, say func(string), optHooks ...ReserveHooks) (*provision.FloatingIP, error) {
	var hooks ReserveHooks
	if len(optHooks) > 0 {
		hooks = optHooks[0]
	}
	req.Description = CreateDescriptionPrefix + rand.Text()
	if hooks.BeforeCreate != nil {
		if err := hooks.BeforeCreate(req.Description); err != nil {
			return nil, &PersistError{
				Stage:   PersistBeforeCreate,
				Name:    req.Name,
				Attempt: req.Description,
				Err:     err,
			}
		}
	}
	fip, err := cloud.CreateFloatingIP(ctx, req)
	// A caller that sent secret VM metadata may need to reject an echo
	// before the reservation is reported or recorded.
	if checker, ok := cloud.(interface {
		CheckFloatingIPResult(*provision.FloatingIP, error) error
	}); ok {
		err = checker.CheckFloatingIPResult(fip, err)
	}
	// Return the created floating IP as soon as its resource ID is known so
	// callers record the ID and never send a second POST; callers that require
	// an assigned public IP and attachment must verify IPAddress and binding
	// before treating the network step as complete.
	if err == nil && fip != nil && fip.ID != "" {
		if fip.Name == "" {
			fip.Name = req.Name
		}
		if hooks.OnCreated != nil {
			if perr := hooks.OnCreated(fip, req.Description); perr != nil {
				return fip, &PersistError{
					Stage:   PersistAfterCreate,
					Name:    fip.Name,
					Attempt: req.Description,
					FIP:     fip,
					Err:     perr,
				}
			}
		}
		return fip, nil
	}
	if Refused(err) {
		if hooks.OnRefused != nil {
			if perr := hooks.OnRefused(req.Description); perr != nil {
				return nil, &PersistError{
					Stage:   PersistAfterRefusal,
					Name:    req.Name,
					Attempt: req.Description,
					Err:     perr,
				}
			}
		}
		return nil, err
	}
	if err == nil {
		err = stderrors.New(i18n.T("the create answered no floating IP id", "ответ на создание не содержит ID плавающего IP"))
	}
	match := func(f provision.FloatingIP) bool { return f.Description == req.Description && (own == nil || own(f)) }
	if f := Lookup(ctx, cloud, req.ProjectID, req.Name, match, interval, say); f != nil {
		if f.Name == "" {
			f.Name = req.Name
		}
		if hooks.OnCreated != nil {
			if perr := hooks.OnCreated(f, req.Description); perr != nil {
				return f, &PersistError{
					Stage:   PersistAfterCreate,
					Name:    f.Name,
					Attempt: req.Description,
					FIP:     f,
					Err:     perr,
				}
			}
		}
		return f, nil
	}
	return nil, &LostError{Name: req.Name, Attempt: req.Description, Err: err}
}

// Lookup reads the address a create with no answer may have made, by its
// exact name (Find). The read outlives a cut of the call (its context
// done), and then is made three times, interval apart: the server may make
// the address a moment after the client hung up (review Grok on #85). It
// says so before it reads again.
func Lookup(ctx context.Context, cloud provision.CloudAPI, projectID, name string,
	own func(provision.FloatingIP) bool, interval time.Duration, say func(string)) *provision.FloatingIP {
	attempts := 1
	if ctx.Err() != nil {
		attempts = lookupAttempts
		if say != nil {
			say(i18n.Tf("Looking for floating IP %s made before the interruption...",
				"Ищу floating IP %s, созданный до прерывания...", name))
		}
	}
	lctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), lookupWait)
	defer cancel()
	for i := 0; i < attempts; i++ {
		if i > 0 {
			select {
			case <-lctx.Done():
				return nil
			case <-time.After(interval):
			}
		}
		if f := Find(lctx, cloud, projectID, name, own); f != nil {
			return f
		}
	}
	return nil
}

// Find is the address of the project with exactly that name that own
// takes; nil when the list does not show exactly one match, contains a row
// without a usable ID, or cannot be read.
func Find(ctx context.Context, cloud provision.CloudAPI, projectID, name string, own func(provision.FloatingIP) bool) *provision.FloatingIP {
	fips, err := listCompleteFloatingIPs(ctx, cloud, projectID)
	if err != nil {
		return nil
	}
	return uniqueAddress(fips, name, own)
}

func listCompleteFloatingIPs(ctx context.Context, cloud provision.CloudAPI, projectID string) ([]*provision.FloatingIP, error) {
	fips, err := cloud.ListFloatingIPs(pager.InventoryRead(ctx), projectID)
	if err != nil {
		return nil, err
	}
	for _, f := range fips {
		if f == nil || strings.TrimSpace(f.ID) == "" {
			return nil, stderrors.New(i18n.T("floating IP list contained an entry without a valid ID", "список floating IP содержит запись без корректного ID"))
		}
	}
	return fips, nil
}

// A single create cannot own two distinct IDs, and an unidentifiable row
// makes the inventory incomplete. Refuse an ambiguous or incomplete list.
func uniqueAddress(fips []*provision.FloatingIP, name string, own func(provision.FloatingIP) bool) *provision.FloatingIP {
	var found *provision.FloatingIP
	for _, f := range fips {
		if f == nil || strings.TrimSpace(f.ID) == "" {
			return nil
		}
		if f.Name != name || (own != nil && !own(*f)) {
			continue
		}
		if found != nil && !sameID(f.ID, found.ID) {
			return nil
		}
		found = f
	}
	return found
}

// Free takes an address bound to nothing: the one a create made for a VM
// not created yet (К1 of conclusion 180).
func Free(f provision.FloatingIP) bool { return !f.Bound() && !f.OnNATGateway() }

// sameID compares two identifiers with canonical UUID case-folding while
// preserving exact case-sensitive equality for non-UUID identifiers.
func sameID(a, b string) bool {
	return projectscope.SameResourceID(a, b)
}

// FreeOrOf takes an address bound to nothing or to the VM (or its
// interface) of these ids: the one a create for that VM made. A contradictory
// binding (vm naming another VM or an unrecognized shape) is rejected.
func FreeOrOf(ids ...string) func(provision.FloatingIP) bool {
	return func(f provision.FloatingIP) bool {
		if f.OnNATGateway() {
			return false
		}
		if Free(f) {
			return true
		}
		if vmID, st := f.BoundVM(); st == provision.RefUnknown {
			return false
		} else if st == provision.RefID && !containsCanonicalID(ids, vmID) {
			return false
		}
		return f.BoundToAny(ids...)
	}
}

// ReleasableOrOf takes an address card that is safe to release automatically
// for the VM (or interface) of ids: bound to one of ids, or unbound and not
// reported in_use/active via EffectiveState() (State or Status).
func ReleasableOrOf(ids ...string) func(provision.FloatingIP) bool {
	own := FreeOrOf(ids...)
	return func(f provision.FloatingIP) bool {
		if !own(f) {
			return false
		}
		if f.Bound() {
			return true
		}
		switch strings.ToLower(f.EffectiveState()) {
		case "in_use", "active":
			return false
		}
		return true
	}
}

// A name may be reused by another attempt, including by another process.
type requestKey struct {
	project, name, attempt         string
	legacyVM, legacyName, legacyID string
	legacyTime                     time.Time
	legacyMaker                    state.Maker
}

func receiptKey(m state.LostFloatingIP) requestKey {
	k := requestKey{project: projectscope.Canonical(m.ProjectID), name: m.Name, attempt: m.Attempt}
	if m.Attempt == "" {
		k.legacyVM, k.legacyName, k.legacyID, k.legacyTime = projectscope.Canonical(m.VMID), m.VMName, projectscope.Canonical(m.ID), m.RequestedAt.UTC()
		if m.CreatedBy != nil {
			k.legacyMaker = *m.CreatedBy
		}
	}
	return k
}

// Note records evidence for this attempt, preserving evidence already saved.
func Note(sf *state.File, m state.LostFloatingIP) {
	for i, prior := range sf.LostFloatingIPs {
		if receiptKey(prior) == receiptKey(m) {
			if prior.ID != "" {
				m.ID = prior.ID
			}
			m.Answered = m.Answered || prior.Answered
			m.Conflict = m.Conflict || prior.Conflict
			sf.LostFloatingIPs[i] = m
			return
		}
	}
	sf.LostFloatingIPs = append(sf.LostFloatingIPs, m)
}

// Forget removes only the receipt that has been reconciled.
func Forget(sf *state.File, mark state.LostFloatingIP) {
	sf.LostFloatingIPs = slices.DeleteFunc(sf.LostFloatingIPs, func(m state.LostFloatingIP) bool {
		return receiptKey(m) == receiptKey(mark)
	})
	if len(sf.LostFloatingIPs) == 0 {
		sf.LostFloatingIPs = nil
	}
}

// ForgetByID removes any receipt in projectID whose confirmed ID matches id.
func ForgetByID(sf *state.File, projectID, id string) {
	if sf == nil || id == "" {
		return
	}
	want := projectscope.Canonical(projectID)
	sf.LostFloatingIPs = slices.DeleteFunc(sf.LostFloatingIPs, func(m state.LostFloatingIP) bool {
		return sameID(m.ID, id) && (want == "" || projectscope.Canonical(m.ProjectID) == want)
	})
	if len(sf.LostFloatingIPs) == 0 {
		sf.LostFloatingIPs = nil
	}
}

// Answer records that a person answered the question about the mark of
// name: the mark stays (the first address may still come), and asks no
// more.
func Answer(sf *state.File, projectID, name string) {
	wantProject := projectscope.Canonical(projectID)
	for i := range sf.LostFloatingIPs {
		if m := &sf.LostFloatingIPs[i]; projectscope.Canonical(m.ProjectID) == wantProject && m.Name == name && !m.Answered {
			m.Answered = true
			return
		}
	}
}

// Of are the marks of the VM in the project: by its id once it has one,
// else by its name — a mark made before the VM names only the name.
func Of(sf *state.File, projectID, vmName, vmID string) []state.LostFloatingIP {
	if sf == nil {
		return nil
	}
	wantProject := projectscope.Canonical(projectID)
	wantVMID := projectscope.Canonical(vmID)
	var out []state.LostFloatingIP
	for _, m := range sf.LostFloatingIPs {
		if projectscope.Canonical(m.ProjectID) != wantProject {
			continue
		}
		markVMID := projectscope.Canonical(m.VMID)
		// By the name alone when one side has no id: a mark made before the
		// VM, or a call that knows the VM by its name only (a plan).
		byName := vmName != "" && m.VMName == vmName && (markVMID == "" || wantVMID == "")
		if (wantVMID != "" && markVMID == wantVMID) || byName {
			out = append(out, m)
		}
	}
	return out
}

// ReceiptIDs lists each known address ID once, in receipt order.
func ReceiptIDs(marks []state.LostFloatingIP) []string {
	var ids []string
	for _, mark := range marks {
		if strings.TrimSpace(mark.ID) != "" && !containsCanonicalID(ids, mark.ID) {
			ids = append(ids, mark.ID)
		}
	}
	return ids
}

// Settle recovers one address whose description matches the local create
// receipt. Without this evidence the mark stays for a person to reconcile.
func Settle(ctx context.Context, cloud provision.CloudAPI, sf *state.File, projectID, vmName, vmID string,
	own func(provision.FloatingIP) bool) (*provision.FloatingIP, error) {
	if len(Of(sf, projectID, vmName, vmID)) == 0 {
		return nil, nil
	}
	fips, err := listCompleteFloatingIPs(ctx, cloud, projectID)
	if err != nil {
		fips = nil // not read or incomplete: an unanswered mark asks; answered marks fail closed
	}
	f, settleErr := SettleIn(fips, sf, projectID, vmName, vmID, own)
	if settleErr != nil {
		return nil, settleErr
	}
	return f, err
}

// SettleIn is Settle over an already-fetched floating IP list.
func SettleIn(fips []*provision.FloatingIP, sf *state.File, projectID, vmName, vmID string,
	own func(provision.FloatingIP) bool) (*provision.FloatingIP, error) {
	marks := Of(sf, projectID, vmName, vmID)
	if len(marks) == 0 {
		return nil, nil
	}
	var ask *state.LostFloatingIP
	for _, m := range marks {
		if f := addressOfMark(fips, m, own); f != nil {
			Forget(sf, m)
			return f, nil
		}
		if !m.Answered && ask == nil {
			m := m
			ask = &m
		}
	}
	if ask != nil {
		return nil, &AskError{Mark: *ask}
	}
	return nil, nil
}

// SettleKeepIn is like SettleIn, but records the confirmed ID on the matching
// receipt instead of forgetting it immediately: callers keep the receipt on
// disk until the floating IP is durably recorded on the VM's deployment record
// or deleted, so a crash before CreateVM finishes never loses the ID.
func SettleKeepIn(fips []*provision.FloatingIP, sf *state.File, projectID, vmName, vmID string,
	own func(provision.FloatingIP) bool) (*provision.FloatingIP, error) {
	marks := Of(sf, projectID, vmName, vmID)
	if len(marks) == 0 {
		return nil, nil
	}
	var ask *state.LostFloatingIP
	for _, m := range marks {
		if f := addressOfMark(fips, m, own); f != nil {
			if strings.TrimSpace(m.ID) == "" {
				m.ID = f.ID
				Note(sf, m)
			}
			return f, nil
		}
		if !m.Answered && ask == nil {
			m := m
			ask = &m
		}
	}
	if ask != nil {
		return nil, &AskError{Mark: *ask}
	}
	return nil, nil
}

// PeekSettle inspects an already-fetched floating IP list against the local
// receipts of (projectID, vmName, vmID) without mutating sf: it returns the
// address Settle would recover, or the AskError Settle would raise.
func PeekSettle(fips []*provision.FloatingIP, sf *state.File, projectID, vmName, vmID string,
	own func(provision.FloatingIP) bool) (*provision.FloatingIP, *AskError) {
	marks := Of(sf, projectID, vmName, vmID)
	if len(marks) == 0 {
		return nil, nil
	}
	var ask *state.LostFloatingIP
	for _, m := range marks {
		if f := addressOfMark(fips, m, own); f != nil {
			return f, nil
		}
		if !m.Answered && ask == nil {
			m := m
			ask = &m
		}
	}
	if ask != nil {
		return nil, &AskError{Mark: *ask}
	}
	return nil, nil
}

// A cloud name can belong to someone else, including for a legacy mark.
// When a receipt already records an ID, only that exact ID may match (never
// falling back to name+Description). When no ID is recorded, the create
// attempt marker must identify a single unique address of that name in fips
// before checking own.
func addressOfMark(fips []*provision.FloatingIP, m state.LostFloatingIP, own func(provision.FloatingIP) bool) *provision.FloatingIP {
	if m.Attempt == "" && strings.TrimSpace(m.ID) == "" {
		return nil
	}
	if strings.TrimSpace(m.ID) != "" {
		return uniqueAddress(fips, m.Name, func(f provision.FloatingIP) bool {
			return sameID(f.ID, m.ID) && (own == nil || own(f))
		})
	}
	found := uniqueAddress(fips, m.Name, func(f provision.FloatingIP) bool {
		return f.Description == m.Attempt
	})
	if found == nil || (own != nil && !own(*found)) {
		return nil
	}
	return found
}

// MatchMark returns the unique floating IP in fips that satisfies m and own
// using the same receipt-matching rule as Settle and Release.
func MatchMark(fips []*provision.FloatingIP, m state.LostFloatingIP, own func(provision.FloatingIP) bool) *provision.FloatingIP {
	return addressOfMark(fips, m, own)
}

// ReceiptConflict reports whether receipts for projectID contradict target or
// leave target's provenance ambiguous:
//   - a receipt with a known ID matching target's name or attempt marker names
//     a different address ID; or
//   - a receipt without a known ID matching target's name or attempt marker
//     cannot uniquely identify target (for example, its attempt marker matches
//     multiple addresses or no unique address confirms target).
//
// When ReceiptConflict returns true, automatic release must be blocked even if
// target bears a canonical evo floating IP name.
func ReceiptConflict(fips []*provision.FloatingIP, target *provision.FloatingIP, receipts []state.LostFloatingIP, projectID string) bool {
	if target == nil {
		return false
	}
	want := projectscope.Canonical(projectID)
	for _, m := range receipts {
		if want != "" && projectscope.Canonical(m.ProjectID) != want {
			continue
		}
		matchesName := m.Name != "" && target.Name == m.Name
		matchesAttempt := m.Attempt != "" && target.Description == m.Attempt
		if !matchesName && !matchesAttempt {
			continue
		}
		if strings.TrimSpace(m.ID) != "" {
			if target.ID != "" && !sameID(target.ID, m.ID) {
				return true
			}
			continue
		}
		if m.Attempt == "" {
			return true
		}
		matched := uniqueAddress(fips, m.Name, func(f provision.FloatingIP) bool {
			return f.Description == m.Attempt
		})
		if matched == nil || (target.ID != "" && !sameID(matched.ID, target.ID)) {
			return true
		}
	}
	return false
}

// ConfirmedByReceipt reports whether target is uniquely proved to have been
// created by evo by one of receipts in projectID using the same strict
// provenance rule as Settle and Release (addressOfMark):
//   - A receipt with a known ID matches only that exact ID (a conflicting ID
//     never falls back to name+Description).
//   - A receipt without an ID requires a non-empty Attempt and a unique match
//     in fips within projectID (an ambiguous marker confirms nothing).
func ConfirmedByReceipt(fips []*provision.FloatingIP, target *provision.FloatingIP, receipts []state.LostFloatingIP, projectID string, own func(provision.FloatingIP) bool) bool {
	if target == nil || target.ID == "" {
		return false
	}
	want := projectscope.Canonical(projectID)
	for _, m := range receipts {
		if want != "" && projectscope.Canonical(m.ProjectID) != want {
			continue
		}
		if matched := addressOfMark(fips, m, own); matched != nil && sameID(matched.ID, target.ID) {
			return true
		}
	}
	return false
}

// Apply makes in f the change of the marks from before to after: a mark
// gone is forgotten, a mark new or changed is noted. A call that read the
// state, changed its marks in memory and writes them back under the lock
// keeps the marks another process wrote in between.
func Apply(f *state.File, before, after []state.LostFloatingIP) {
	_ = ApplyCommitted(f, before, after)
}

// ApplyCommitted applies the delta from before to after onto f while keeping
// duplicate, foreign, and concurrently modified receipts intact, and returns
// the updated baseline snapshot reflecting only changes committed to f.
func ApplyCommitted(f *state.File, before, after []state.LostFloatingIP) []state.LostFloatingIP {
	// Changes from an old snapshot apply only while the same receipt is
	// still on disk. A concurrent manual resolution must not be undone, nor
	// may an old close erase a newer legacy request with the same name.
	disk := make(map[requestKey]state.LostFloatingIP)
	duplicates := make(map[requestKey]bool)
	for _, m := range f.LostFloatingIPs {
		k := receiptKey(m)
		_, duplicates[k] = disk[k]
		disk[k] = m
	}
	was := make(map[requestKey]state.LostFloatingIP)
	for _, m := range before {
		was[receiptKey(m)] = m
	}
	now := make(map[requestKey]bool)
	committed := make([]state.LostFloatingIP, 0, len(after))
	for _, m := range after {
		k := receiptKey(m)
		now[k] = true
		old, existed := was[k]
		current, present := disk[k]
		if duplicates[k] || existed && (!present || !sameMark(old, current)) {
			if existed {
				committed = append(committed, old)
			}
			continue
		}
		if !existed && present {
			continue
		}
		if !existed && !present || existed && !sameMark(old, m) {
			Note(f, m)
		}
		committed = append(committed, m)
	}
	for _, m := range before {
		k := receiptKey(m)
		if now[k] {
			continue
		}
		if current, present := disk[k]; !duplicates[k] && present && sameMark(m, current) {
			Forget(f, m)
		} else {
			committed = append(committed, m)
		}
	}
	return committed
}

// SameReceiptIdentity reports whether two LostFloatingIP receipts match in
// every persisted field except the monotonic Conflict prohibition flag.
func SameReceiptIdentity(a, b state.LostFloatingIP) bool {
	return a.Name == b.Name &&
		projectscope.Canonical(a.ProjectID) == projectscope.Canonical(b.ProjectID) &&
		a.VMName == b.VMName &&
		projectscope.Canonical(a.VMID) == projectscope.Canonical(b.VMID) &&
		a.RequestedAt.Equal(b.RequestedAt) &&
		a.Answered == b.Answered &&
		a.Attempt == b.Attempt &&
		projectscope.Canonical(a.ID) == projectscope.Canonical(b.ID) &&
		sameMaker(a.CreatedBy, b.CreatedBy)
}

func sameMark(a, b state.LostFloatingIP) bool {
	return SameReceiptIdentity(a, b) && a.Conflict == b.Conflict
}

func sameMaker(a, b *state.Maker) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.ServiceAccountID == b.ServiceAccountID && a.KeyID == b.KeyID
}

// Release cleans up addresses identified by the create attempt. Once an ID is
// established, further attempts and the final GET always use that same ID.
func Release(ctx context.Context, cloud provision.CloudAPI, sf *state.File, projectID, vmName, vmID, keep string) (released, missing []state.LostFloatingIP, err error) {
	return ReleaseMarks(ctx, cloud, sf, projectID, vmName, vmID, keep, Of(sf, projectID, vmName, vmID))
}

// ReleaseMarks cleans up only the supplied receipts (for example, the
// preview-approved subset of Of(sf, projectID, vmName, vmID)). Receipts already
// marked Conflict or failing a fresh cloud card check are kept with 0 DELETEs.
func ReleaseMarks(ctx context.Context, cloud provision.CloudAPI, sf *state.File, projectID, vmName, vmID, keep string, marks []state.LostFloatingIP) (released, missing []state.LostFloatingIP, err error) {
	if len(marks) == 0 {
		return nil, nil, nil
	}
	var fips []*provision.FloatingIP
	var listErr error
	listed := false
	ensureList := func() ([]*provision.FloatingIP, error) {
		if !listed {
			fips, listErr = listCompleteFloatingIPs(ctx, cloud, projectID)
			listed = true
		}
		return fips, listErr
	}
	if slices.ContainsFunc(marks, func(m state.LostFloatingIP) bool { return !m.Conflict && strings.TrimSpace(m.ID) == "" }) {
		ensureList()
	}
	var keepCard *provision.FloatingIP
	var keepErr error
	keepChecked := false
	ensureKeepCard := func() (*provision.FloatingIP, error) {
		if keep == "" || keepChecked {
			return keepCard, keepErr
		}
		keepChecked = true
		list, lerr := ensureList()
		if lerr != nil {
			keepErr = lerr
			return nil, keepErr
		}
		for _, f := range list {
			if f != nil && sameID(f.ID, keep) {
				keepCard = f
				return keepCard, nil
			}
		}
		card, gerr := cloud.GetFloatingIP(ctx, keep)
		if gerr != nil && !ServiceNotFound(gerr) {
			keepErr = gerr
			return nil, keepErr
		}
		if card != nil && sameID(card.ID, keep) {
			keepCard = card
		}
		return keepCard, nil
	}
	err = listErr
	for _, m := range marks {
		if m.Conflict {
			err = stderrors.Join(err, conflictError{msg: i18n.Tf(
				"floating IP %q: automatic release is blocked due to conflicting or unconfirmed ownership; its receipt was kept",
				"floating IP %q: автоматическое освобождение заблокировано из-за конфликта или неподтверждённой привязки; квитанция сохранена",
				m.Name,
			)})
			continue
		}
		if strings.TrimSpace(m.ID) == "" {
			if listErr != nil {
				continue
			}
			// Establish address identity first (name + unique attempt marker)
			// before checking automatic DELETE eligibility, so a deleting card
			// referencing only an Interface (without VM) is classified as
			// DeletingState without expanding automatic DELETE permission.
			f := addressOfMark(fips, m, nil)
			if f == nil {
				if !slices.ContainsFunc(fips, func(f *provision.FloatingIP) bool { return f != nil && f.Name == m.Name }) {
					missing = append(missing, m)
				}
				err = stderrors.Join(err, stderrors.New(i18n.Tf("floating IP %q: could not confirm which address this request created; check its ID in the cloud before releasing it", "floating IP %q: не удалось подтвердить, какой адрес создал этот запрос. Перед освобождением сверьте ID в облаке", m.Name)))
				continue
			}
			if !FreeOrOf(vmID)(*f) {
				card := f
				if fresh, gerr := provision.ReadFloatingIPForCleanup(ctx, cloud, f.ID); gerr == nil && fresh != nil && sameID(fresh.ID, f.ID) {
					card = fresh
				}
				if isDeletingWithoutForeignOwner(card, vmID) {
					err = stderrors.Join(err, deletingError{msg: i18n.Tf("floating IP %q is still deleting; retry destroy", "floating IP %q ещё удаляется. Повторите destroy", m.Name)})
					continue
				}
				err = stderrors.Join(err, conflictError{msg: i18n.Tf("could not confirm floating IP %q is free or belongs to this VM; its receipt was kept", "не удалось подтвердить, что floating IP %q свободен или принадлежит этой ВМ. Квитанция сохранена", m.Name)})
				continue
			}
			m.ID = f.ID
			Note(sf, m)
		} else {
			// If another address in the project carries this receipt's name
			// together with either its create attempt marker, binding to this
			// VM, or the deployment's recorded FIP ID under a conflicting ID,
			// keep both the address and the receipt without issuing DELETE.
			list, lerr := ensureList()
			if lerr != nil {
				err = stderrors.Join(err, lerr)
				continue
			}
			if keep != "" && !sameID(keep, m.ID) {
				kc, kerr := ensureKeepCard()
				if kerr != nil {
					err = stderrors.Join(err, kerr)
					continue
				}
				if kc != nil && ReceiptConflict(list, kc, []state.LostFloatingIP{m}, projectID) {
					err = stderrors.Join(err, conflictError{msg: i18n.Tf("floating IP %q: cloud address ID %q conflicts with receipt ID %q; address and receipt were kept", "floating IP %q: ID адреса %q в облаке расходится с ID %q в квитанции; адрес и квитанция сохранены", m.Name, keep, m.ID)})
					continue
				}
			}
			if slices.ContainsFunc(list, func(f *provision.FloatingIP) bool {
				if f == nil || f.ID == "" || sameID(f.ID, m.ID) {
					return false
				}
				if m.Attempt != "" && f.Description == m.Attempt {
					return true
				}
				return f.Name == m.Name && ((vmID != "" && f.BoundTo(vmID)) || (keep != "" && sameID(f.ID, keep)))
			}) {
				err = stderrors.Join(err, conflictError{msg: i18n.Tf("floating IP %q: cloud address ID conflicts with receipt ID %q; address and receipt were kept", "floating IP %q: ID адреса в облаке расходится с ID %q в квитанции; адрес и квитанция сохранены", m.Name, m.ID)})
				continue
			}
		}
		if releaseErr := releaseVerified(ctx, cloud, m, vmID, keep); releaseErr != nil {
			err = stderrors.Join(err, releaseErr)
			continue
		}
		released = append(released, m)
		Forget(sf, m)
	}
	return released, missing, err
}

// IsDeleting reports whether err indicates a floating IP receipt matched a
// cloud card that is already in a deleting state (such as deleting or ERASING)
// and was held without sending another DELETE.
func IsDeleting(err error) bool {
	return stderrors.Is(err, errFloatingIPDeleting)
}

// IsConflict reports whether err indicates a floating IP receipt was blocked
// due to conflicting or unconfirmed cloud ownership and was held without DELETE.
func IsConflict(err error) bool {
	return stderrors.Is(err, errFloatingIPConflict)
}

type floatingIPDeletingErr struct{}

func (floatingIPDeletingErr) Error() string {
	return i18n.T("floating IP is deleting", "floating IP удаляется")
}

var errFloatingIPDeleting error = floatingIPDeletingErr{}

type deletingError struct {
	msg string
}

func (e deletingError) Error() string { return e.msg }
func (deletingError) Unwrap() error   { return errFloatingIPDeleting }

type floatingIPConflictErr struct{}

func (floatingIPConflictErr) Error() string {
	return i18n.T("floating IP conflict blocks automatic release", "конфликт floating IP блокирует автоматическое освобождение")
}

var errFloatingIPConflict error = floatingIPConflictErr{}

type conflictError struct {
	msg string
}

func (e conflictError) Error() string { return e.msg }
func (conflictError) Unwrap() error   { return errFloatingIPConflict }

func isDeletingWithoutForeignOwner(f *provision.FloatingIP, vmID string) bool {
	if f == nil || f.OnNATGateway() || !provision.DeletingState(f.EffectiveState()) {
		return false
	}
	if boundVM := f.BoundVMID(); boundVM != "" && !sameID(boundVM, vmID) {
		return false
	}
	return true
}

func releaseVerified(ctx context.Context, cloud provision.CloudAPI, m state.LostFloatingIP, vmID, keep string) error {
	// A retry still owns the ID in its receipt, but it may now be in use
	// by another VM or gateway. Check the card before sending the DELETE.
	f, err := provision.ReadFloatingIPForCleanup(ctx, cloud, m.ID)
	if ServiceNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if f == nil || !sameID(f.ID, m.ID) {
		return stderrors.New(i18n.Tf("could not confirm floating IP %q is free or belongs to this VM; its receipt was kept", "не удалось подтвердить, что floating IP %q свободен или принадлежит этой ВМ. Квитанция сохранена", m.Name))
	}
	if isDeletingWithoutForeignOwner(f, vmID) {
		return deletingError{msg: i18n.Tf("floating IP %q is still deleting; retry destroy", "floating IP %q ещё удаляется. Повторите destroy", m.Name)}
	}
	if f.OnNATGateway() || !ReleasableOrOf(vmID)(*f) {
		return conflictError{msg: i18n.Tf("could not confirm floating IP %q is free or belongs to this VM; its receipt was kept", "не удалось подтвердить, что floating IP %q свободен или принадлежит этой ВМ. Квитанция сохранена", m.Name)}
	}
	var gone bool
	if sameID(m.ID, keep) {
		gone, err = Gone(ctx, cloud, m.ID)
	} else {
		// If the reply is lost, the next destroy checks this receipt's ID first.
		if err := cloud.DeleteFloatingIP(httpretry.Once(ctx), m.ID, m.ProjectID); err != nil && !NotFound(err) {
			return err
		}
		gone, err = WaitGone(ctx, cloud, m.ID, httpretry.DefaultBackoff, nil)
	}
	if err != nil {
		return err
	}
	if !gone {
		return stderrors.New(i18n.Tf("floating IP %q is still present; retry destroy", "floating IP %q ещё существует. Повторите destroy", m.Name))
	}
	return nil
}

// NameFor is the deterministic name a create of an address for a VM gives
// it: base, or — when a mark of the project already holds base (a person
// said yes to one more while the first may still come) — the first free
// numbered variant of base (provision.NextFIPName), so two addresses never
// bear one name, each mark finds only its own, and preview and confirmed
// create agree across clock ticks.
func NameFor(sf *state.File, projectID, base string) string {
	return FreeName(sf, nil, projectID, base)
}

// FreeName is NameFor that also skips names already used by existing floating
// IPs in fips, so preview and confirmed create agree on the next free
// numbered variant when base is occupied by an address that cannot be reused.
func FreeName(sf *state.File, fips []*provision.FloatingIP, projectID, base string) string {
	nMarks := 0
	if sf != nil {
		nMarks = len(sf.LostFloatingIPs)
	}
	wantProject := projectscope.Canonical(projectID)
	used := make(map[string]struct{}, nMarks+len(fips))
	if sf != nil {
		for _, m := range sf.LostFloatingIPs {
			if projectscope.Canonical(m.ProjectID) == wantProject && m.Name != "" {
				used[m.Name] = struct{}{}
			}
		}
	}
	for _, f := range fips {
		if f != nil && f.Name != "" {
			used[f.Name] = struct{}{}
		}
	}
	name := base
	for n := 1; ; n++ {
		if _, taken := used[name]; !taken {
			return name
		}
		name = provision.NextFIPName(base, n)
	}
}
