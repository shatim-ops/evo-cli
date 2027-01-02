// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package deployplan

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/config"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/floatingip"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/images"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/pager"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/sgrules"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// DefaultPollTimeout is how long Apply waits for the VM to run when the
// caller sets nothing: the wait of deploy and provision
// (config.DefaultTimeout).
const DefaultPollTimeout = config.DefaultTimeout * time.Second

// pollInterval is how often ApplyWithOptions asks for the VM state (a variable for tests).
var pollInterval = 10 * time.Second

// ApplyResult is the compact result returned to the agent after a deploy.
type ApplyResult struct {
	VMID     string `json:"vm_id"`
	Status   string `json:"status"`
	PublicIP string `json:"public_ip,omitempty"`
	// FloatingIPID tracks the address across retries. An external or
	// unconfirmed ID alone does not authorize release during destroy.
	FloatingIPID string `json:"floating_ip_id,omitempty"`
	// PendingFloatingIPID is a floating IP ID tracked only to resume an
	// unfinished attachment without granting default destroy release rights
	// (e.g. an older plan's attach_fip_id or an attaching external address).
	PendingFloatingIPID string `json:"-"`
	// FloatingIPExternal reports that PublicIP (or PendingFloatingIPID) came
	// from an already-attached or pre-selected floating IP whose evo provenance
	// was not confirmed, so destroy keeps it by default unless release_ip=true
	// is explicitly requested.
	FloatingIPExternal bool `json:"-"`
	// ExternalFloatingIPID carries the observed floating IP UUID when
	// FloatingIPExternal is true so state persistence can preserve an explicit
	// floating_ip_owned=false marker only when the attached FIP UUID matches.
	ExternalFloatingIPID string `json:"-"`
	// FloatingIPConflict reports that the recorded floating IP was observed
	// bound to another VM or NAT gateway (or remained in that conflict state
	// after a subsequent 404): no new floating IP was created.
	FloatingIPConflict bool `json:"-"`
	// FIPActionChanged reports that the confirmed floating IP reuse could no
	// longer be fulfilled without switching to a paid create: no POST was sent
	// and the caller must keep the plan and ask for fresh confirmation.
	FIPActionChanged bool `json:"-"`
	// LostFloatingIP is the name of the VM's floating IP whose create got
	// no answer: it may exist and be billed (floatingip.LostError). The
	// tool keeps its mark in the state.
	LostFloatingIP string               `json:"lost_floating_ip,omitempty"`
	FIPReceipt     state.LostFloatingIP `json:"-"` // the attempt that was lost or recovered
	SSH            string               `json:"ssh,omitempty"`
	// VMStatus is the VM's state when the apply stopped waiting for it
	// (Status "creating", D69).
	VMStatus   string `json:"vm_status,omitempty"`
	ElapsedSec int    `json:"elapsed_sec"`
	Note       string `json:"note,omitempty"`
	// FIPNote is the localized diagnostic of the floating IP step alone, kept
	// separate from English-only adopt/SSH/port notes so localized error
	// answers never interpolate English prose.
	FIPNote string `json:"-"`

	// Ports is what Apply recorded about the security group: the group, the
	// ports the VM needs and the rules Apply created (the caller keeps them
	// in state so destroy deletes them). Not part of the agent's answer.
	Ports state.DeploymentRecord `json:"-"`
	// Adopted reports that Apply reused an existing VM instead of sending a
	// new CreateVM request. Not part of the agent's answer.
	Adopted bool `json:"-"`
	// LostCreate reports that CreateVM failed with an unknown outcome and
	// FindCreatedVM identified the created VM by its attempt marker.
	LostCreate bool `json:"-"`
	// FIPConfirmed reports that the VM's floating IP attachment was strictly
	// confirmed in an active/in_use state with a public IP (or no FIP was requested).
	FIPConfirmed bool `json:"-"`
	// FIPRetryable keeps the running VM and its plan available when the
	// address request can be resumed safely without repeating VM creation.
	FIPRetryable bool `json:"-"`
}

// ApplyOptions supplies caller-managed access secrets and lifecycle hooks for
// ApplyWithOptions without returning any generated password in ApplyResult.
type ApplyOptions struct {
	// Password, when non-empty, is placed into dynamic password metadata fields
	// of a new VM create request.
	Password string
	// Description is the independent marker sent in CreateVMRequest.Description
	// and matched by FindCreatedVM on an unknown create outcome.
	Description string
	// SensitiveValues are extra values that must never be echoed in a VM ID.
	SensitiveValues []string
	// Adopted, when non-nil, skips lookup and creation and finishes this VM directly.
	Adopted *provision.VM
	// RequireAdoptVMID, when non-empty, forbids creating a new VM: Apply must
	// adopt this exact existing VM UUID or refuse without calling CreateVMChecked.
	RequireAdoptVMID string
	// RequireCreate forbids silently switching from an agreed create to adopting
	// a same-named VM found on a re-read.
	RequireCreate bool
	// AdoptNote overrides the note on an Adopted VM.
	AdoptNote string
	// ContinuedVMID, when non-empty, binds Apply to continuing that exact VM
	// UUID: Apply never sends a new CreateVM request and refuses if the target
	// VM is absent, mismatched, or not owned by this plan.
	ContinuedVMID string
	// AllowRenamedContinuedVM permits adopting ContinuedVMID even if the VM was
	// renamed in the cloud since this plan created it (set only when local state
	// proves ContinuedVMID was created by this plan).
	AllowRenamedContinuedVM bool
	// BeforeCreate runs only when Apply decides to create a new VM and before
	// CreateVMChecked. Returning an error stops before any cloud write.
	BeforeCreate func() (password, description string, err error)
	// WrapCloud wraps cloud after a generated password is chosen so network
	// responses echoing that password are rejected before reaching callers.
	WrapCloud func(password string) provision.CloudAPI
	// OnCreateSent runs right before CreateVMChecked is sent.
	OnCreateSent func()
	// OnCreateRejected runs when CreateVMChecked returned a definite refusal.
	OnCreateRejected func()
	// OnAccepted runs as soon as CreateVMChecked or FindCreatedVM returns a
	// verified VM ID, before any acceptance progress message or polling.
	OnAccepted func(vmID string) error
	// OnFIPReserveStart runs right before POST /floating-ips with the attempt
	// marker so a crash during or right after creation can recover the request.
	OnFIPReserveStart func(vmID, name, attempt string) error
	// OnFIPReserveRefused runs when POST /floating-ips returned a definite
	// refusal so the pre-create receipt can be cleared. Returning an error
	// stops subsequent cloud mutations (such as SG writes) and surfaces the
	// persistence failure.
	OnFIPReserveRefused func(vmID, name, attempt string) error
	// OnFIPCreated runs as soon as POST /floating-ips (or its lookup) yields a
	// floating IP ID, BEFORE any subsequent network call (GetVMDetail/GetFloatingIP/SSH/SG).
	OnFIPCreated func(vmID string, fip *provision.FloatingIP, attempt string) error
	// OnFIPConflict runs immediately when ensureFloatingIP observes a foreign
	// binding conflict for a floating IP ID, BEFORE any subsequent cloud
	// operations (such as security group writes). Returning an error stops
	// subsequent cloud calls and surfaces the persistence failure explicitly.
	OnFIPConflict func(vmID, fipID string, owned bool) error
	// PollInterval overrides the VM polling interval when positive (defaults to pollInterval).
	PollInterval time.Duration
	// RefreshAuth, when set, refreshes the cloud API token after a single
	// refused token (401) on a read after a write (for example, machine sleep).
	RefreshAuth func(context.Context) error
	// FreshLostFIPs, when set, returns the latest unresolved floating IP
	// receipts from local state right before reserving a new floating IP.
	// A non-nil error fails closed without sending POST /floating-ips.
	FreshLostFIPs func() ([]state.LostFloatingIP, error)
	// DisallowCreateFIP forbids reserving a new paid floating IP during
	// continuation when the approved preview declared creates: [] (relying on
	// an existing recorded or attached floating IP). If no existing floating IP
	// is found on the VM or in state, Apply stops with
	// *FloatingIPApprovalRequiredError before calling CreateFloatingIP.
	DisallowCreateFIP bool
	// CLI reports that the caller is the CLI (not MCP), so recovery messages
	// emit CLI commands (evo deploy apply, evo vm get, evo vm delete, evo vm list)
	// instead of MCP tool names.
	CLI bool
}

// PlanPasswordFields returns the dynamic access-password metadata fields that
// Apply fills when creating a new VM from plan.
func PlanPasswordFields(plan *Plan) []string {
	if plan == nil {
		return nil
	}
	var out []string
	for _, f := range plan.MetaFields {
		switch f {
		case "name", "hostname", "public_key":
		default:
			out = append(out, f)
		}
	}
	return out
}

// GeneratePassword returns a cryptographically random password of length n.
func GeneratePassword(n int) string { return generatePassword(n) }

// Progress shows an apply to the person who waits for it, as it goes (the
// CLI's stderr, the notifications/progress of an MCP client that asked):
// its stages on P, the wait for the VM on Wait, the ports opened in the
// words of deploy (Ports). A nil *Progress shows nothing.
type Progress struct {
	// OperatorSSH means the server operator holds the deployment key.
	OperatorSSH bool
	P           *output.Printer
	Wait        Waiter
	Ports       func(sgrules.OpenResult, *state.DeploymentRecord)
}

// Waiter is the wait for the VM as it is shown (engine.WaitLine): told each
// state polled, shown again when C ticks, done on every way out.
type Waiter interface {
	C() <-chan time.Time
	Show()
	State(string)
	Done()
}

// step and done show a stage and its result; nothing without a Progress.
func (p *Progress) step(msg string) {
	if p != nil {
		p.P.Step(0, 0, msg)
	}
}

func (p *Progress) done(msg string) {
	if p != nil {
		p.P.StepDone(msg)
	}
}

// ApplyWithOptions executes a resolved plan, waiting at most pollTimeout for
// the VM to run (CLOUDRU_TIMEOUT through the engine's timings; zero means
// the default), and shows it on show. until, when set, ends every wait of
// the apply (the budget of an MCP call or wait=false, D69): a VM still
// being made then is Status "creating", with VMStatus, for a repeat of the
// same plan to finish. It is idempotent: if a VM with the plan's name
// already exists, it adopts that VM instead of creating a duplicate.
// opts supplies optional caller-managed access delivery and lifecycle hooks.
func ApplyWithOptions(ctx context.Context, cloud provision.CloudAPI, plan *Plan, pollTimeout time.Duration, until time.Time, show *Progress, opts ApplyOptions) (*ApplyResult, error) {
	if pollTimeout <= 0 {
		pollTimeout = DefaultPollTimeout
	}
	start := clock.Now()
	if show != nil && show.Wait != nil {
		defer show.Wait.Done()
	}

	if opts.DisallowCreateFIP && !plan.DisallowCreateFIP {
		cp := *plan
		cp.DisallowCreateFIP = true
		plan = &cp
	}

	adoptVM := func(existing *provision.VM, note string) (*ApplyResult, error) {
		if opts.RequireCreate {
			return nil, &UnexpectedExistingVMError{VM: existing}
		}
		if provision.VMFailed(existing.Status) {
			errNote := i18n.T("a VM with this name already exists in error state; whether to delete it (destroy) before a retry — ask the person", "ВМ с этим именем уже существует в состоянии ошибки; удалять ли её перед повтором — спросите человека")
			if opts.CLI {
				errNote = i18n.T("a VM with this name already exists in error state; whether to delete it before a retry — ask the person", "ВМ с этим именем уже существует в состоянии ошибки; удалять ли её перед повтором — спросите человека")
			}
			return &ApplyResult{
				VMID:    existing.ID,
				Status:  "error",
				Adopted: true,
				Note:    errNote,
			}, nil
		}
		// Adopt only the plan's own VM: one with the same name in another
		// zone is someone else's.
		if z := existing.ZoneID(); z != "" && plan.VM.Zone.ID != "" && z != plan.VM.Zone.ID {
			if opts.CLI {
				return nil, fmt.Errorf(i18n.T("a VM named %q already exists in another availability zone (%q); nothing was created — choose another name in evo deploy plan",
					"ВМ с именем %q уже есть в другой зоне доступности (%q); ничего не создано — выберите другое имя в evo deploy plan"), plan.VM.Name, z)
			}
			return nil, fmt.Errorf(i18n.T("a VM named %q already exists in another availability zone (%q); nothing was created — choose another name in deploy_plan",
				"ВМ с именем %q уже есть в другой зоне доступности (%q); ничего не создано — выберите другое имя в evo deploy plan"), plan.VM.Name, z)
		}
		// The adopted VM goes the way of a new one: waited for while it is
		// still being made, then its floating IP, SSH and the plan's ports.
		// Answering at once would leave a VM still creating without an IP and
		// open ports. A stopped VM does not start by itself: it is reported
		// as it is, with the address it already has — a new floating IP on it
		// would only be billed.
		switch existing.Status {
		case "", "running", "active", "creating", "building", "rebuilding", "starting", "pending":
			show.step(i18n.Tf("Adopting VM %s: it already exists…", "Беру ВМ %s: она уже есть…", plan.VM.Name))
			res, err := finishApply(ctx, cloud, plan, existing, start, pollTimeout, opts, until, show, note)
			if res != nil {
				res.Adopted = true
			}
			return res, err
		}
		var addr ensureFIPResult
		if plan.Network.FloatingIP {
			addr = attachedFloatingIP(ctx, cloud, plan, existing.ID, opts.RefreshAuth)
			if addr.fatalErr != nil {
				return nil, addr.fatalErr
			}
		}
		if addr.ip == "" {
			addr.fipID = planRecordedFIPIDForVM(plan, existing.ID)
			addr.external = addr.fipID != "" && (!plan.RecordedFIPOwned || planHasExplicitForeignFIP(plan, existing.ID, addr.fipID))
		}
		if plan.Network.FloatingIP && plan.Network.AttachFIPID != "" && addr.fipID == "" && planPendingFIPIDForVM(plan, existing.ID) == "" {
			addr.observedFIPID, addr.external = plan.Network.AttachFIPID, true
		}
		safeStatus := provision.SafeVMStatus(existing.Status)
		stoppedNote := i18n.Tf("%s; it is %s: start it in the Cloud.ru console, then call deploy_apply again; whether to delete it instead (destroy) — ask the person", "%s; её состояние — %s: запустите её в консоли Cloud.ru, затем повторите evo deploy apply; удалять ли её вместо этого — спросите человека", note, strconv.Quote(safeStatus))
		if opts.CLI {
			stoppedNote = i18n.Tf("%s; it is %s: start it in the Cloud.ru console, then re-run evo deploy apply; whether to delete it instead — ask the person", "%s; её состояние — %s: запустите её в консоли Cloud.ru, затем повторите evo deploy apply; удалять ли её вместо этого — спросите человека", note, strconv.Quote(safeStatus))
		}
		return &ApplyResult{
			VMID:                 existing.ID,
			Status:               safeStatus,
			FIPConfirmed:         addr.ip != "" && plan.Network.AttachFIPID == "",
			PublicIP:             addr.ip,
			FloatingIPID:         addr.fipID,
			FloatingIPExternal:   addr.external,
			ExternalFloatingIPID: addr.observedFIPID,
			SSH:                  sshString(plan.SSH.Login, addr.ip),
			ElapsedSec:           int(clock.Since(start).Seconds()),
			Adopted:              true,
			Note:                 stoppedNote,
		}, nil
	}

	if opts.ContinuedVMID != "" && opts.RequireAdoptVMID != "" && opts.ContinuedVMID != opts.RequireAdoptVMID {
		return nil, &ContinuedVMGoneError{ID: opts.ContinuedVMID}
	}
	if opts.Adopted != nil {
		if opts.RequireAdoptVMID != "" && opts.Adopted.ID != opts.RequireAdoptVMID {
			return nil, ContinuedVMMissingError(opts.RequireAdoptVMID)
		}
		if opts.ContinuedVMID != "" && opts.Adopted.ID != opts.ContinuedVMID {
			return nil, &ContinuedVMGoneError{ID: opts.ContinuedVMID}
		}
		note := firstNonEmpty(opts.AdoptNote, i18n.T("VM already existed — adopted (idempotent), nothing recreated", "ВМ уже существовала — подхвачена без повторного создания"))
		return adoptVM(opts.Adopted, note)
	}

	// A continuation must still resolve the exact ID in this project. A
	// matching preview pin cannot substitute a standalone VM card for that
	// lookup. finishApply checks the VM detail before any network changes.
	if opts.RequireAdoptVMID != "" && opts.ContinuedVMID == "" {
		v, err := cloud.GetVM(ctx, opts.RequireAdoptVMID)
		var ce *clierrors.CLIError
		if errors.As(err, &ce) && ce.Code == clierrors.CodeVMNotFound {
			return nil, ContinuedVMMissingError(opts.RequireAdoptVMID)
		}
		if err != nil {
			return nil, err
		}
		if v != nil {
			if err := floatingip.ValidateVMID(v.ID, opts.RequireAdoptVMID); err != nil {
				return nil, err
			}
		}
		if v == nil || v.ID != opts.RequireAdoptVMID {
			return nil, ContinuedVMMissingError(opts.RequireAdoptVMID)
		}
		if !opts.AllowRenamedContinuedVM && plan.VM.Name != "" && v.Name != "" && v.Name != plan.VM.Name {
			return nil, clierrors.New(clierrors.CodeUsage,
				i18n.Tf("vm_id %s is VM %q, and the call names %q: the step goes on with the VM it was given, under its name",
					"vm_id %s — это ВМ %q, а вызов называет %q: шаг продолжает ту ВМ, что ему дана, под её именем",
					quoteCloud(opts.RequireAdoptVMID), v.Name, plan.VM.Name),
				i18n.T("Call the step with next_args as the answer gave them.", "Вызовите шаг с next_args, как их дал ответ."))
		}
		if !ownVM(plan, v) {
			return nil, &ForeignVMError{ID: v.ID, Name: v.Name, Status: v.Status}
		}
		note := firstNonEmpty(opts.AdoptNote, i18n.T("VM already existed — adopted (idempotent), nothing recreated", "ВМ уже существовала — подхвачена без повторного создания"))
		return adoptVM(v, note)
	}

	if opts.ContinuedVMID != "" {
		existing, lookErr := findVMByID(ctx, cloud, plan.ProjectID, opts.ContinuedVMID)
		if lookErr != nil {
			if opts.CLI {
				return nil, fmt.Errorf(i18n.T("cannot check whether VM %q already exists (%w); nothing was created — retry evo deploy apply", "не удалось проверить, есть ли уже ВМ %q (%w); ничего не создано — повторите evo deploy apply"), plan.VM.Name, lookErr)
			}
			return nil, fmt.Errorf(i18n.T("cannot check whether VM %q already exists (%w); nothing was created — retry deploy_apply", "не удалось проверить, есть ли уже ВМ %q (%w); ничего не создано — повторите evo deploy apply"), plan.VM.Name, lookErr)
		}
		if existing == nil {
			return nil, &ContinuedVMGoneError{ID: opts.ContinuedVMID}
		}
		if !opts.AllowRenamedContinuedVM && plan.VM.Name != "" && existing.Name != "" && existing.Name != plan.VM.Name {
			return nil, &ContinuedVMNameMismatchError{ID: opts.ContinuedVMID, ActualName: existing.Name, WantName: plan.VM.Name}
		}
		if !ownVM(plan, existing) {
			return nil, &ForeignVMError{ID: existing.ID, Name: existing.Name, Status: existing.Status}
		}
		return adoptVM(existing, i18n.T("VM already existed — adopted (idempotent), nothing recreated", "ВМ уже существовала — подхвачена без повторного создания"))
	}

	// --- Idempotency: adopt an existing VM with the same name ---
	existing, lookErr := findVMByName(ctx, cloud, plan.ProjectID, plan.VM.Name)
	if lookErr != nil {
		// Unknown is not "absent": creating now could make a second
		// billed VM next to one a lost answer already created (QA H5).
		if opts.CLI {
			return nil, fmt.Errorf(i18n.T("cannot check whether VM %q already exists (%w); nothing was created — retry evo deploy apply", "не удалось проверить, есть ли уже ВМ %q (%w); ничего не создано — повторите evo deploy apply"), plan.VM.Name, lookErr)
		}
		return nil, fmt.Errorf(i18n.T("cannot check whether VM %q already exists (%w); nothing was created — retry deploy_apply", "не удалось проверить, есть ли уже ВМ %q (%w); ничего не создано — повторите evo deploy apply"), plan.VM.Name, lookErr)
	}
	if existing != nil && !ownVM(plan, existing) {
		// Someone else's VM with the plan's name: never adopted (D73) — it
		// would get a billed floating IP, the plan's ports and a record
		// that destroy deletes it by.
		return nil, &ForeignVMError{ID: existing.ID, Name: existing.Name, Status: existing.Status}
	}
	if existing != nil {
		return adoptVM(existing, i18n.T("VM already existed — adopted (idempotent), nothing recreated", "ВМ уже существовала — подхвачена без повторного создания"))
	}

	// --- Build image_metadata (password generated here or supplied by caller, never persisted) ---
	password := opts.Password
	reqDesc := opts.Description
	if opts.BeforeCreate != nil {
		var err error
		password, reqDesc, err = opts.BeforeCreate()
		if err != nil {
			return nil, err
		}
	}
	if opts.WrapCloud != nil && password != "" {
		cloud = opts.WrapCloud(password)
	}

	// Start from the image's required defaults (copied verbatim), then fill the
	// dynamic fields. Omitting the defaults yields image_metadata_fields_missing.
	meta := map[string]string{}
	for k, v := range plan.MetaStatic {
		meta[k] = v
	}
	// MetaFields are the access-password fields (linux_password, or the
	// plain_password of a Windows image). Plans saved before internal/images
	// also list name, hostname and public_key there: they are still filled.
	for _, f := range plan.MetaFields {
		switch f {
		case "name":
			meta["name"] = plan.SSH.Login
		case "hostname":
			meta["hostname"] = plan.VM.Name
		case "public_key":
			if plan.PublicKey != "" {
				meta["public_key"] = plan.PublicKey
			}
		default:
			// One password for every password field (see images.FillMetadata).
			if password == "" {
				password = generatePassword(16)
			}
			meta[f] = password
		}
	}

	// --- Build the create request (mirrors the proven v1.1 body) ---
	iface := provision.InterfaceReq{
		Type:                     "regular",
		SubnetID:                 plan.Network.SubnetID,
		InterfaceSecurityEnabled: true,
	}
	if plan.Network.SecurityGroupID != "" {
		iface.SecurityGroups = []string{plan.Network.SecurityGroupID}
	}
	if plan.Network.FloatingIP && plan.Network.AttachFIPID != "" {
		iface.AttachExternalIPID = plan.Network.AttachFIPID // variant A
	}

	req := provision.CreateVMRequest{
		ProjectID:          plan.ProjectID,
		Name:               plan.VM.Name,
		Description:        reqDesc,
		FlavorName:         plan.VM.Flavor.Name,
		ImageName:          plan.VM.Image.Name,
		AvailabilityZoneID: plan.VM.Zone.ID,
		Disks: []provision.DiskReq{{
			Name:         provision.FitName(plan.VM.Name, "-disk"),
			Size:         plan.VM.Disk.SizeGB,
			DiskTypeName: firstNonEmpty(plan.VM.Disk.Type, "SSD"),
		}},
		Interfaces: []provision.InterfaceReq{iface},
	}
	if len(meta) > 0 {
		req.ImageMetadata = meta
		// A password made here or a value the caller gave (images.SendsSecret).
		req.SecretMetadata = password != "" || len(plan.SensitiveFields) > 0 || images.AnyValue(plan.SourceParams.Meta)
	}

	sensitiveVals := collectSensitiveValues(password, opts.SensitiveValues, meta, plan)

	show.step(i18n.Tf("Creating VM %s…", "Создаю ВМ %s…", plan.VM.Name))
	createStart := clock.Now()
	if opts.OnCreateSent != nil {
		opts.OnCreateSent()
	}
	vm, err := provision.CreateVMChecked(ctx, cloud, req)
	if err == nil && !validCreatedVMID(vm.ID, sensitiveVals) {
		err = clierrors.New(clierrors.CodeAPIError,
			i18n.T("the create response has no usable VM id", "ответ на создание ВМ не содержит пригодного ID"), "")
	}
	if err != nil {
		// The VM can exist although the call failed (timeout, cancel, a
		// lost answer): match it only by this request's marker when present.
		// Not after a definite refusal (4xx except 408, including 409): then
		// the VM by that name is another one.
		if createDefinitelyRejected(err) {
			if opts.OnCreateRejected != nil {
				opts.OnCreateRejected()
			}
			return nil, safeCreateError(err, req.SecretMetadata)
		}
		if found := provision.FindCreatedVM(cloud, plan.ProjectID, plan.VM.Name, createStart, req.Description); found != nil && validCreatedVMID(found.ID, sensitiveVals) {
			if opts.OnAccepted != nil {
				if accErr := opts.OnAccepted(found.ID); accErr != nil {
					return &ApplyResult{
						VMID:       found.ID,
						Status:     "interrupted",
						LostCreate: true,
						ElapsedSec: int(clock.Since(start).Seconds()),
					}, accErr
				}
			}
			return &ApplyResult{
				VMID:       found.ID,
				Status:     "interrupted",
				LostCreate: true,
				ElapsedSec: int(clock.Since(start).Seconds()),
			}, lostCreateFoundError(found.ID, err, req.SecretMetadata, opts.CLI)
		}
		return nil, safeUnknownCreateError(err, req.SecretMetadata)
	}

	if opts.OnAccepted != nil {
		if accErr := opts.OnAccepted(vm.ID); accErr != nil {
			return &ApplyResult{
				VMID:       vm.ID,
				Status:     "creating",
				ElapsedSec: int(clock.Since(start).Seconds()),
			}, accErr
		}
	}

	show.done(i18n.Tf("Request accepted: VM %s, id %q", "Запрос принят: ВМ %s, id %q", plan.VM.Name, vm.ID))
	return finishApply(ctx, cloud, plan, vm, start, pollTimeout, opts, until, show, "")
}

// ContinuedVMMissingError returns the refusal error when a continued VM UUID
// is no longer present or does not match the expected adoption target.
func ContinuedVMMissingError(id string) error {
	safeID := quoteCloud(id)
	return clierrors.New(clierrors.CodeVMNotFound,
		i18n.Tf("the VM this call went on with (%s) is no longer there; no new VM was created",
			"ВМ, которую продолжал вызов (%s), больше нет; новая не создана", safeID),
		i18n.Tf("A new VM needs a new consent: ask the person; a call of deploy_apply without vm_id and without confirmed shows its preview. The call that was cut may have left a floating IP and the folder's record of that VM: whether to remove them (destroy vm_id=%s from the same folder) — ask the person.",
			"Новой ВМ нужно новое согласие: спросите человека; вызов deploy_apply без vm_id и без confirmed покажет превью. Оборванный вызов мог оставить floating IP и запись этой ВМ в папке: убирать ли их (destroy vm_id=%s из той же папки) — спросите человека.", safeID))
}

func collectSensitiveValues(password string, extra []string, meta map[string]string, plan *Plan) []string {
	var vals []string
	if password != "" {
		vals = append(vals, password)
	}
	for _, v := range extra {
		if v != "" {
			vals = append(vals, v)
		}
	}
	if plan != nil {
		for _, f := range plan.SensitiveFields {
			if v := meta[f]; v != "" {
				vals = append(vals, v)
			}
		}
		for _, v := range plan.SourceParams.Meta {
			if v != "" {
				vals = append(vals, v)
			}
		}
	}
	return vals
}

// ValidCreatedVMID reports whether id is a usable VM UUID that does not echo
// any sensitive value from plan or extra secrets.
func ValidCreatedVMID(id string, plan *Plan, extra ...string) bool {
	var meta map[string]string
	if plan != nil {
		meta = plan.MetaStatic
	}
	return validCreatedVMID(id, collectSensitiveValues("", extra, meta, plan))
}

func validCreatedVMID(id string, sensitive []string) bool {
	if !projectscope.IsUUID(id) {
		return false
	}
	for _, s := range sensitive {
		if s != "" && strings.Contains(id, s) {
			return false
		}
	}
	return true
}

func createDefinitelyRejected(err error) bool {
	if status := provision.HTTPStatus(err); status != 0 {
		return intent.DefiniteRefusal(status)
	}
	return provision.CreateRejected(err)
}

func safeCreateError(err error, secret bool) error {
	if !secret {
		return fmt.Errorf(i18n.T("create VM: %w", "создание ВМ: %w"), err)
	}
	code := clierrors.Reason(err)
	if code == "" || code == clierrors.ReasonGeneral {
		code = clierrors.CodeAPIError
	}
	msg := i18n.T("the VM creation request failed", "не удалось выполнить запрос на создание ВМ")
	if st := provision.HTTPStatus(err); st != 0 {
		return clierrors.Wrap(code, fmt.Sprintf("%s (HTTP %d)", msg, st), "", &provision.StatusError{Status: st, Quota: provision.QuotaCategory(err)})
	}
	return clierrors.New(code, msg, "")
}

func safeUnknownCreateError(err error, secret bool) error {
	if !secret {
		return fmt.Errorf(i18n.T("create VM: %w", "создание ВМ: %w"), err)
	}
	code := clierrors.Reason(err)
	if !intent.OutcomeUnknown(code, 0) {
		code = clierrors.CodeAPIError
	}
	if errors.Is(err, context.Canceled) {
		code = clierrors.ReasonInterrupted
	}
	st := provision.HTTPStatus(err)
	if st == http.StatusRequestTimeout {
		return clierrors.Wrap(
			code,
			i18n.T(
				"request timed out (HTTP 408): the VM creation outcome is unknown",
				"истёк таймаут запроса (HTTP 408): результат создания ВМ неизвестен",
			),
			i18n.T(
				"Request timed out (HTTP 408); the outcome is unknown. Check the VM list in Cloud.ru before retrying.",
				"Истёк таймаут запроса (HTTP 408); исход операции неизвестен. Проверьте список ВМ в Cloud.ru перед повторным вызовом.",
			),
			&provision.StatusError{Status: st},
		)
	}
	hint := i18n.T("Check the VM list before retrying.", "Проверьте список ВМ перед повторным вызовом.")
	if st != 0 {
		hint += fmt.Sprintf(" (HTTP %d)", st)
	}
	return clierrors.New(code, i18n.T("the VM creation outcome is unknown", "результат создания ВМ неизвестен"), hint)
}

func lostCreateFoundError(vmID string, err error, secret bool, cliFlag ...bool) error {
	cli := len(cliFlag) > 0 && cliFlag[0]
	if !secret {
		if projectscope.IsUUID(vmID) {
			if cli {
				return fmt.Errorf(i18n.T(
					"VM %[1]s was created, but the create call failed; it is billed — re-run evo deploy apply with the same plan_id to finish (the VM is adopted, not recreated), check it with evo vm get %[1]s; whether to delete it instead (evo vm delete %[1]s) — ask the person: %[2]w",
					"ВМ %[1]s создана, но запрос создания завершился ошибкой; она оплачивается — повторите evo deploy apply с тем же plan_id, чтобы завершить (ВМ будет подхвачена, а не создана заново), проверьте её командой evo vm get %[1]s; удалять ли её (evo vm delete %[1]s) — спросите человека: %[2]w"),
					vmID, err)
			}
			return fmt.Errorf(i18n.T(
				"VM %q was created, but the create call failed; it is billed — call deploy_apply again with the same plan_id to finish (the VM is adopted, not recreated), check it with vm_get; whether to delete it instead (destroy vm_id %[1]s) — ask the person: %[2]w",
				"ВМ %[1]s создана, но запрос создания завершился ошибкой; она оплачивается — повторите evo deploy apply с тем же plan_id, чтобы завершить (ВМ будет подхвачена, а не создана заново), проверьте её командой evo vm get %[1]s; удалять ли её (evo vm delete %[1]s) — спросите человека: %[2]w"),
				vmID, err)
		}
		if cli {
			return fmt.Errorf(i18n.T(
				"VM %q was created, but the create call failed; it is billed, and its ID is not a valid UUID — check the VM list in this project with evo vm list and ask the person before creating or deleting a VM: %w",
				"ВМ %q создана, но запрос создания завершился ошибкой; она оплачивается, но её ID не имеет формата UUID — сверьте список ВМ в текущем проекте командой evo vm list и спросите человека перед созданием или удалением ВМ: %w"),
				vmID, err)
		}
		return fmt.Errorf(i18n.T(
			"VM %q was created, but the create call failed; it is billed, and its ID is not a valid UUID — check the VM list in this project with vm_list (or evo vm list) and ask the person before creating or deleting a VM: %w",
			"ВМ %q создана, но запрос создания завершился ошибкой; она оплачивается, но её ID не имеет формата UUID — сверьте список ВМ в текущем проекте командой evo vm list и спросите человека перед созданием или удалением ВМ: %w"),
			vmID, err)
	}
	code := clierrors.CodeAPIError
	if errors.Is(err, context.Canceled) {
		code = clierrors.ReasonInterrupted
	}
	var msg string
	if projectscope.IsUUID(vmID) {
		if cli {
			msg = i18n.Tf(
				"VM %[1]s was created, but the create response was lost; it is billed — re-run evo deploy apply with the same plan_id to finish (the VM is adopted, not recreated), check it with evo vm get %[1]s; whether to delete it instead (evo vm delete %[1]s) — ask the person",
				"ВМ %[1]s создана, но ответ создания потерян; она оплачивается — повторите evo deploy apply с тем же plan_id, чтобы завершить (ВМ будет подхвачена, а не создана заново), проверьте её командой evo vm get %[1]s; удалять ли её (evo vm delete %[1]s) — спросите человека",
				vmID)
		} else {
			msg = i18n.Tf(
				"VM %q was created, but the create response was lost; it is billed — call deploy_apply again with the same plan_id to finish (the VM is adopted, not recreated), check it with vm_get; whether to delete it instead (destroy vm_id %[1]s) — ask the person",
				"ВМ %[1]s создана, но ответ создания потерян; она оплачивается — повторите evo deploy apply с тем же plan_id, чтобы завершить (ВМ будет подхвачена, а не создана заново), проверьте её командой evo vm get %[1]s; удалять ли её (evo vm delete %[1]s) — спросите человека",
				vmID)
		}
	} else if cli {
		msg = i18n.Tf(
			"VM %q was created, but the create response was lost; it is billed, and its ID is not a valid UUID — check the VM list in this project with evo vm list and ask the person before creating or deleting a VM",
			"ВМ %q создана, но ответ создания потерян; она оплачивается, но её ID не имеет формата UUID — сверьте список ВМ в текущем проекте командой evo vm list и спросите человека перед созданием или удалением ВМ",
			vmID)
	} else {
		msg = i18n.Tf(
			"VM %q was created, but the create response was lost; it is billed, and its ID is not a valid UUID — check the VM list in this project with vm_list (or evo vm list) and ask the person before creating or deleting a VM",
			"ВМ %q создана, но ответ создания потерян; она оплачивается, но её ID не имеет формата UUID — сверьте список ВМ в текущем проекте командой evo vm list и спросите человека перед созданием или удалением ВМ",
			vmID)
	}
	hint := ""
	if st := provision.HTTPStatus(err); st != 0 {
		hint = fmt.Sprintf("HTTP %d", st)
	}
	return clierrors.New(code, msg, hint)
}

// isUUID reports whether s is a canonical UUID string.
func isUUID(s string) bool { return projectscope.IsUUID(s) }

// finishApply waits for the VM to run, then gives it its floating IP, waits
// for SSH and opens the plan's ports — for a VM just created and for one a
// retry adopts. note goes first in the answer's note.
func finishApply(ctx context.Context, cloud provision.CloudAPI, plan *Plan, vm *provision.VM, start time.Time, pollTimeout time.Duration, opts ApplyOptions, until time.Time, show *Progress, note string) (*ApplyResult, error) {
	interval := opts.PollInterval
	cli := opts.CLI
	// Cancelled from here on (the MCP client went away or cancelled the
	// call): the VM exists and is billed. The result names it, so the
	// caller can record it in the state, together with an error that says
	// what to do with it.
	interrupted := func(fipRes ensureFIPResult) (*ApplyResult, error) {
		res := &ApplyResult{
			VMID: vm.ID, Status: "interrupted", PublicIP: fipRes.ip, FloatingIPID: fipRes.fipID,
			PendingFloatingIPID: fipRes.pendingFIPID, FloatingIPExternal: fipRes.external,
			FloatingIPConflict: fipRes.conflict,
			ElapsedSec:         int(clock.Since(start).Seconds()),
			FIPConfirmed:       fipRes.verified,
		}
		vmID := vm.ID
		if isUUID(vmID) {
			if cli {
				return res, fmt.Errorf(i18n.T(
					"VM %[1]s was created, but evo deploy apply was interrupted; it is still running — re-run evo deploy apply with the same plan_id to finish (the VM is adopted, not recreated), check it with evo vm get %[1]s; whether to delete it instead (evo vm delete %[1]s) — ask the person: %[2]w",
					"ВМ %[1]s создана, но выполнение evo deploy apply было прервано; ВМ продолжает работать — повторите evo deploy apply с тем же plan_id для завершения (ВМ будет подхвачена, а не создана заново), проверьте её командой evo vm get %[1]s; удалять ли её (evo vm delete %[1]s) — спросите человека: %[2]w"),
					vmID, ctx.Err())
			}
			return res, fmt.Errorf(i18n.T(
				"VM %s was created, but deploy_apply was interrupted; it is still running — call deploy_apply again with the same plan_id to finish (the VM is adopted, not recreated), check it with vm_get; whether to delete it instead (destroy) — ask the person: %w",
				"ВМ %[1]s создана, но выполнение evo deploy apply было прервано; ВМ продолжает работать — повторите evo deploy apply с тем же plan_id для завершения (ВМ будет подхвачена, а не создана заново), проверьте её командой evo vm get %[1]s; удалять ли её (evo vm delete %[1]s) — спросите человека: %[2]w"),
				vmID, ctx.Err())
		}
		if cli {
			return res, fmt.Errorf(i18n.T(
				"VM %s was created, but evo deploy apply was interrupted; it is still billed, and its ID is not a valid UUID — check the VM list in this project with evo vm list and ask the person before creating or deleting a VM: %w",
				"ВМ %s создана, но выполнение evo deploy apply было прервано; ВМ оплачивается, но её ID не имеет формата UUID — сверьте список ВМ в текущем проекте командой evo vm list и спросите человека перед созданием или удалением ВМ: %w"),
				strconv.Quote(vmID), ctx.Err())
		}
		return res, fmt.Errorf(i18n.T(
			"VM %s was created, but deploy_apply was interrupted; it is still billed, and its ID is not a valid UUID — check the VM list in this project with vm_list (or evo vm list) and ask the person before creating or deleting a VM: %w",
			"ВМ %s создана, но выполнение evo deploy apply было прервано; ВМ оплачивается, но её ID не имеет формата UUID — сверьте список ВМ в текущем проекте командой evo vm list и спросите человека перед созданием или удалением ВМ: %w"),
			strconv.Quote(vmID), ctx.Err())
	}

	// --- Poll until running ---
	status := "building"
	if vm.Status == "running" || vm.Status == "active" {
		status = "running"
	}
	// One absolute deadline orders the VM timeout and the call budget even
	// when both have elapsed by the time the VM has been recorded.
	readUntil := time.Now().Add(pollTimeout)
	callEndsFirst := !until.IsZero() && !until.After(readUntil)
	if callEndsFirst {
		readUntil = until
	}
	readCtx, cancelRead := context.WithDeadline(ctx, readUntil)
	defer cancelRead()
	if interval <= 0 {
		interval = pollInterval
	}
	vmStatus := provision.SafeVMStatus(vm.Status)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	var shown <-chan time.Time // the wait's own ticks, when it is shown
	if show != nil && show.Wait != nil {
		shown = show.Wait.C()
		show.Wait.State(vmStatus)
	}
poll:
	for status != "running" {
		if ctx.Err() != nil {
			return interrupted(ensureFIPResult{})
		}
		if readCtx.Err() != nil || time.Until(readUntil) <= 0 {
			if callEndsFirst {
				// The VM is still being made: its filtered state so far.
				return &ApplyResult{
					VMID: vm.ID, Status: "creating", VMStatus: vmStatus,
					ElapsedSec: int(clock.Since(start).Seconds()),
				}, nil
			}
			timeoutNote := i18n.Tf("VM did not reach running within %s; check status later with the status tool", "ВМ не перешла в состояние running за %s; проверьте состояние позже командой evo status", pollTimeout)
			if cli {
				timeoutNote = i18n.Tf("VM did not reach running within %s; check status later with evo status", "ВМ не перешла в состояние running за %s; проверьте состояние позже командой evo status", pollTimeout)
			}
			return &ApplyResult{
				VMID: vm.ID, Status: "timeout",
				ElapsedSec: int(clock.Since(start).Seconds()),
				Note:       timeoutNote,
			}, nil
		}
		select {
		case <-shown:
			show.Wait.Show()
		case <-readCtx.Done():
			continue
		case <-ticker.C:
			// A tick and the deadline can become ready together.
			if readCtx.Err() != nil || !time.Now().Before(readUntil) {
				continue
			}
			cur, e := cloud.GetVM(readCtx, vm.ID)
			if provision.IsVMIDMismatch(e) {
				return &ApplyResult{VMID: vm.ID, Status: "creating"}, e
			}
			if e != nil {
				continue
			}
			if err := floatingip.ValidateVMID(cur.ID, vm.ID); err != nil {
				return &ApplyResult{VMID: vm.ID, Status: "creating"}, err
			}
			safeStatus := provision.SafeVMStatus(cur.Status)
			vmStatus = safeStatus
			if shown != nil {
				show.Wait.State(safeStatus)
			}
			switch cur.Status {
			case "running", "active":
				status = "running"
				break poll
			}
			if provision.VMFailed(cur.Status) {
				failNote := i18n.Tf("VM entered state %s; whether to delete it (destroy) and retry — ask the person", "ВМ перешла в состояние %s; удалять ли её и повторять ли попытку — спросите человека", strconv.Quote(safeStatus))
				if cli {
					failNote = i18n.Tf("VM entered state %s; whether to delete it and retry — ask the person", "ВМ перешла в состояние %s; удалять ли её и повторять ли попытку — спросите человека", strconv.Quote(safeStatus))
				}
				return &ApplyResult{
					VMID: vm.ID, Status: "error",
					ElapsedSec: int(clock.Since(start).Seconds()),
					Note:       failNote,
				}, nil
			}
		}
	}

	if show != nil && show.Wait != nil {
		show.Wait.Done()
	}
	show.done(i18n.Tf("VM %s is running", "ВМ %s запущена", plan.VM.Name))

	if ctx.Err() != nil {
		return interrupted(ensureFIPResult{})
	}

	// --- Floating IP ---
	var lostFIP state.LostFloatingIP
	fipRes := ensureFloatingIP(ctx, cloud, plan, vm.ID, &lostFIP, &fipWait{until: until, show: show}, opts)
	ip := fipRes.ip
	var lostName string
	if lostFIP.ID == "" {
		lostName = lostFIP.Name
	}
	if ip != "" {
		show.done(i18n.Tf("Public IP %s", "Публичный IP %s", ip))
	}
	if fipRes.persistErr != nil {
		code := clierrors.Reason(fipRes.persistErr)
		if code == "" {
			code = clierrors.CodeStateCorrupted
		}
		hint := i18n.T(
			"Restore write access to local state, check existing floating IPs (list_floating_ips), and retry deploy_apply with the same plan_id.",
			"Восстановите права записи в локальное состояние, проверьте существующие floating IP (list_floating_ips) и повторите deploy_apply с тем же plan_id.",
		)
		if opts.CLI {
			hint = i18n.Tf(
				"Restore write access to local state, check existing floating IPs ('evo vpc fips'), and run 'evo deploy apply %s' again.",
				"Восстановите права записи в локальное состояние, проверьте существующие floating IP ('evo vpc fips') и повторите 'evo deploy apply %s'.",
				plan.PlanID,
			)
		}
		return &ApplyResult{
			VMID:                vm.ID,
			Status:              status,
			FloatingIPID:        fipRes.fipID,
			PendingFloatingIPID: fipRes.pendingFIPID,
			FloatingIPExternal:  fipRes.external,
			FloatingIPConflict:  fipRes.conflict,
			LostFloatingIP:      lostName,
			FIPReceipt:          lostFIP,
			ElapsedSec:          int(clock.Since(start).Seconds()),
			Note:                joinNotes(note, fipRes.note),
			FIPNote:             fipRes.localizedErr,
		}, clierrors.Wrap(code, fipRes.localizedErr, hint, fipRes.persistErr)
	}
	if ctx.Err() != nil {
		// The steps below would only fail on the cancelled context and
		// report a half-done VM as "running".
		r, err := interrupted(fipRes)
		if r != nil {
			r.LostFloatingIP, r.FIPReceipt = lostName, lostFIP
		}
		return r, err
	}
	if fipRes.fatalErr != nil {
		var needApproval *FloatingIPApprovalRequiredError
		if errors.As(fipRes.fatalErr, &needApproval) {
			return nil, fipRes.fatalErr
		}
		return &ApplyResult{
			VMID:                 vm.ID,
			Status:               "partial",
			FloatingIPID:         fipRes.fipID,
			PendingFloatingIPID:  fipRes.pendingFIPID,
			FloatingIPExternal:   fipRes.external,
			ExternalFloatingIPID: fipRes.observedFIPID,
			FloatingIPConflict:   fipRes.conflict,
			LostFloatingIP:       lostName,
			FIPReceipt:           lostFIP,
			ElapsedSec:           int(clock.Since(start).Seconds()),
			Note:                 joinNotes(note, fipRes.note),
			FIPNote:              fipRes.localizedErr,
		}, fipRes.fatalErr
	}
	if fipRes.actionChanged {
		return &ApplyResult{
			VMID:                 vm.ID,
			Status:               status,
			FloatingIPID:         fipRes.fipID,
			PendingFloatingIPID:  fipRes.pendingFIPID,
			FloatingIPExternal:   fipRes.external,
			ExternalFloatingIPID: fipRes.observedFIPID,
			FIPActionChanged:     true,
			ElapsedSec:           int(clock.Since(start).Seconds()),
			Note:                 joinNotes(note, fipRes.note),
			FIPNote:              fipRes.localizedErr,
		}, nil
	}

	// The VM is running, but the call ran out of time while the address
	// was still attaching. Keep the same VM and address for the next call.
	vmStatus = ""
	if fipRes.pendingState != "" && !until.IsZero() && !fipRes.conflict {
		status, vmStatus = "creating", status
		fipRes.retryable = true
	}

	// --- Wait until SSH (port 22) is actually reachable, so the agent's very
	// first ssh attempt succeeds instead of hitting a boot-time timeout (which
	// has been misread as a "security group blocks 22" problem). Bounded so the
	// tool call stays well under the MCP timeout. ---
	sshNote := ""
	if fipRes.verified && ip != "" {
		show.done(i18n.Tf("Waiting for SSH on %s…", "Жду SSH на %s…", ip))
		sshWait := SSHPortWait
		if !until.IsZero() {
			sshWait = min(sshWait, time.Until(until))
		}
		if open, seen := waitForSSHPort(ctx, ip, sshWait, show); open {
			sshNote = i18n.T(
				"SSH port 22 is open — connect now with the ssh command above",
				"порт SSH 22 открыт — можно подключаться командой ssh выше",
			)
			if show != nil && show.OperatorSSH {
				sshNote = i18n.T("SSH port 22 is open", "порт SSH 22 открыт")
			}
		} else if show != nil && show.OperatorSSH {
			sshNote = i18n.T(
				"SSH port 22 was not confirmed reachable; ask the server operator to check access",
				"порт SSH 22 не подтверждён как доступный; попросите оператора сервера проверить доступ",
			)
		} else {
			sshNote = sshUnreachedNote(ip, sshWait, seen)
		}
	}

	// --- Open the product's ports in the security group (auto). Same code
	// as the CLI deploy: the rules created are recorded for destroy. ---
	var ports state.DeploymentRecord
	var opened sgrules.OpenResult
	if fipRes.verified {
		opened = sgrules.Open(ctx, cloud, plan.ProjectID, plan.Network.SecurityGroupID, plan.Ports, nil, plan.PortsSource, vm.ID, &ports)
		if show != nil && show.Ports != nil {
			show.Ports(opened, &ports)
		}
	}

	return &ApplyResult{
		FIPConfirmed:         fipRes.verified,
		FIPRetryable:         fipRes.retryable,
		VMStatus:             vmStatus,
		VMID:                 vm.ID,
		Status:               status,
		PublicIP:             ip,
		FloatingIPID:         fipRes.fipID,
		PendingFloatingIPID:  fipRes.pendingFIPID,
		FloatingIPExternal:   fipRes.external,
		ExternalFloatingIPID: fipRes.observedFIPID,
		FloatingIPConflict:   fipRes.conflict,
		LostFloatingIP:       lostName,
		FIPReceipt:           lostFIP,
		SSH:                  sshString(plan.SSH.Login, ip),
		ElapsedSec:           int(clock.Since(start).Seconds()),
		Note:                 joinNotes(note, fipRes.note, sshNote, opened.Note()),
		FIPNote:              fipRes.localizedErr,
		Ports:                ports,
	}, nil
}

// FIPLookupInterval spaces reads during reservation recovery and while
// waiting for the attachment to finish. Tests (here and in the
// packages that drive deploy_apply) shorten it: a literal second made a
// case of the fault matrix wait two of them («Процесс · 1.9 (3)», #1759).
var FIPLookupInterval = time.Second

// SSHPortWait bounds the wait for port 22 after the VM runs. Tests (here and
// in the packages that drive deploy_apply) shorten it.
var SSHPortWait = 120 * time.Second

// DialSSH is the one check of port 22 the wait makes: a TCP connect from
// the machine evo runs on to addr within timeout, closed at once. A test replaces it,
// so that no test connects to a network outside its own process: a
// documentation address that a proxy or a VPN answers made a test of the
// branch «no answer» fail (#1707).
var DialSSH = func(_ context.Context, addr string, timeout time.Duration) error {
	conn, err := net.DialTimeout("tcp", addr, timeout)
	if err != nil {
		return err
	}
	return conn.Close()
}

// portState is what the check of port 22 saw last.
type portState int

const (
	portUnchecked portState = iota
	// portRefused: something at the address answered and refused the
	// connection — no sshd listens yet.
	portRefused
	// portSilent: no answer within the check: the VM may still boot, or
	// a rule on the way (a security group) drops the packets — one check
	// from here does not tell which.
	portSilent
)

// waitForSSHPort polls TCP port 22 on ip until it accepts a connection or the
// timeout elapses. Returns true if the port became reachable, else what the
// last check saw. It says the port's state on show when it changes, as seen
// from the machine evo runs on (CLAUDE.md §6, axis 2).
func waitForSSHPort(ctx context.Context, ip string, timeout time.Duration, show *Progress) (bool, portState) {
	deadline := time.Now().Add(timeout)
	last := portUnchecked
	report := func(err error) {
		state, word := portRefused, i18n.T("connection refused", "отказ в соединении")
		if ne := net.Error(nil); errors.As(err, &ne) && ne.Timeout() {
			state, word = portSilent, i18n.T("no answer", "нет ответа")
		}
		if state != last {
			last = state
			show.step(i18n.Tf("SSH on %s, checked from the machine evo runs on: %s; waiting…", "SSH на %s, проверка с машины, где работает evo: %s; жду…", ip, word))
		}
	}
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return false, last
		default:
		}
		step := min(5*time.Second, time.Until(deadline))
		err := DialSSH(ctx, net.JoinHostPort(ip, "22"), step)
		if err == nil {
			return true, last
		}
		report(err)
		select {
		case <-ctx.Done():
			return false, last
		case <-time.After(min(5*time.Second, max(time.Until(deadline), 0))):
		}
	}
	return false, last
}

// sshUnreachedNote is the note of an apply whose wait ended with port 22
// not open: the fact the check saw and where from, not a cause it did not
// see — no answer comes from a VM still booting and from a rule that drops
// the packets alike (#1707).
func sshUnreachedNote(ip string, waited time.Duration, state portState) string {
	switch state {
	case portUnchecked:
		return i18n.Tf("SSH port 22 of %s was not checked: the call had no time left for it. Retry the same ssh command in about a minute; do NOT recreate the VM.",
			"Порт SSH 22 адреса %s не проверен: у вызова не осталось времени. Повторите ту же команду ssh примерно через минуту; ВМ НЕ пересоздавайте.", ip)
	case portRefused:
		return i18n.Tf("SSH port 22 of %s refused the connection when evo checked it from the machine evo runs on: the address answers, and nothing listens on port 22 yet — sshd may still be starting. Retry the same ssh command in about a minute; if it is still refused, the image may run no sshd on port 22. Do NOT recreate the VM.",
			"Порт SSH 22 адреса %s отказал в соединении при проверке с машины, где работает evo: адрес отвечает, но порт 22 пока никто не слушает — возможно, sshd ещё запускается. Повторите ту же команду ssh примерно через минуту; если отказ повторится, возможно, образ не запускает sshd на порту 22. ВМ НЕ пересоздавайте.", ip)
	}
	return i18n.Tf("SSH port 22 of %s did not answer evo's TCP check from the machine evo runs on within %s"+
		": the VM may still be booting, or a security group or a network on the way may drop the packets — this check does not tell which. Retry the same ssh command in about a minute; if it still gets no answer, check the rules for port 22 of the VM's security group (list_security_groups) against the address you connect from. Do NOT recreate the VM.",
		"Порт SSH 22 адреса %s не ответил на TCP-проверку evo с машины, где работает evo, за %s"+
			": ВМ может ещё загружаться, либо пакеты отбрасывает группа безопасности или сеть по пути — эта проверка не различает причины. Повторите ту же команду ssh примерно через минуту; если ответа нет и тогда, сверьте правила порта 22 группы безопасности ВМ (evo vpc security-groups) с адресом, с которого подключаетесь. ВМ НЕ пересоздавайте.",
		ip, waited.Round(time.Second).String())
}

func quoteCloud(s string) string { return strconv.Quote(s) }

func planRecordedFIPIDForVM(plan *Plan, vmID string) string {
	if plan == nil || plan.RecordedFIPID == "" {
		return ""
	}
	if plan.RecordedFIPVMID != "" && vmID != "" && plan.RecordedFIPVMID != vmID {
		return ""
	}
	return plan.RecordedFIPID
}

func planPendingFIPIDForVM(plan *Plan, vmID string) string {
	if plan == nil || plan.PendingFIPID == "" {
		return ""
	}
	if plan.PendingFIPVMID != "" && vmID != "" && plan.PendingFIPVMID != vmID {
		return ""
	}
	return plan.PendingFIPID
}

func planHasExplicitForeignFIP(plan *Plan, vmID, fipID string) bool {
	if plan == nil || fipID == "" {
		return false
	}
	recorded := planRecordedFIPIDForVM(plan, vmID)
	if recorded == "" {
		recorded = planPendingFIPIDForVM(plan, vmID)
	}
	if plan.RecordedFIPExplicitForeign && fipID == recorded {
		return true
	}
	for _, e := range plan.ExplicitForeignFIPs {
		if e.FIPID == fipID && (vmID == "" || e.VMID == "" || e.VMID == vmID) {
			return true
		}
	}
	return false
}

// attachedFloatingIPOwnership classifies an already-attached floating IP on
// vmID: it returns (fipID, false) only when evo provenance is positively
// confirmed (matching this plan's proven evo-owned recorded FIP ID, a proven
// owned FIP UUID recorded for this VM in the same project, or confirmed by a
// receipt without receipt contradiction). Name similarity alone is never
// sufficient: otherwise it returns ("", true) so the address stays external
// and destroy keeps it by default.
func attachedFloatingIPOwnership(plan *Plan, vmID, ifaceID, ip, id string,
	getFIP func(string) (*provision.FloatingIP, error),
	listFIPs func() ([]*provision.FloatingIP, error)) (ownedID string, external bool) {
	recorded := planRecordedFIPIDForVM(plan, vmID)
	if planHasExplicitForeignFIP(plan, vmID, id) {
		return "", true
	}
	matchesRecorded := plan != nil && id != "" &&
		((plan.RecordedFIPOwned && recorded != "" && id == recorded) || slices.Contains(plan.ProvenOwnedFIPs, id))
	if matchesRecorded && len(plan.LostFIPs) == 0 {
		return id, false
	}
	var f *provision.FloatingIP
	if id != "" && getFIP != nil {
		if card, err := getFIP(id); err == nil && card != nil && (card.ID == "" || card.ID == id) {
			f = card
		}
	}
	var fips []*provision.FloatingIP
	var listErr error
	if listFIPs != nil && (len(plan.LostFIPs) > 0 || f == nil) {
		var list []*provision.FloatingIP
		list, listErr = listFIPs()
		if listErr == nil {
			fips = list
		}
	}
	if f == nil {
		for _, cand := range fips {
			if cand == nil || cand.ID == "" || cand.OnNATGateway() {
				continue
			}
			if id != "" {
				if cand.ID == id {
					f = cand
					break
				}
				continue
			}
			if ip != "" && cand.IPAddress == ip && (cand.BoundTo(vmID) || cand.BoundTo(ifaceID)) {
				f = cand
				break
			}
		}
	}
	if len(plan.LostFIPs) > 0 {
		if listErr != nil || f == nil {
			return "", true
		}
		if floatingip.ReceiptConflict(fips, f, plan.LostFIPs, plan.ProjectID) {
			return "", true
		}
	}
	if f != nil && planHasExplicitForeignFIP(plan, vmID, f.ID) {
		return "", true
	}
	if matchesRecorded {
		return id, false
	}
	if f != nil && f.ID != "" && plan != nil &&
		((plan.RecordedFIPOwned && recorded != "" && f.ID == recorded) || slices.Contains(plan.ProvenOwnedFIPs, f.ID)) {
		return f.ID, false
	}
	if f == nil || f.ID == "" || f.OnNATGateway() {
		return "", true
	}
	if floatingip.ConfirmedByReceipt(fips, f, plan.LostFIPs, plan.ProjectID, FloatingIPMatch(vmID, ifaceID)) {
		return f.ID, false
	}
	if plan != nil && !plan.RequireFIPCreationProof && plan.PlanID == "" && provision.IsEvoFIPOf(f.Name, vmID, plan.VM.Name) {
		return f.ID, false
	}
	return "", true
}

// pendingFIPOwnership classifies a pending (not yet ready) floating IP so its
// continuation ID is kept without promoting an unproved/external address into
// an evo-owned FloatingIPID.
func pendingFIPOwnership(plan *Plan, vmID, ifaceID, id string,
	getFIP func(string) (*provision.FloatingIP, error),
	listFIPs func() ([]*provision.FloatingIP, error)) (ownedID, pendingID string, external bool) {
	if id == "" {
		return "", "", false
	}
	owned, ext := attachedFloatingIPOwnership(plan, vmID, ifaceID, "", id, getFIP, listFIPs)
	if owned != "" && !ext {
		return owned, "", false
	}
	return "", id, true
}

// attachedFloatingIP reads any ready floating IP already on a stopped VM and
// classifies whether evo owns it. A failed lookup can leave the address
// unknown, but a VM identity mismatch must stop adoption.
func attachedFloatingIP(ctx context.Context, cloud provision.CloudAPI, plan *Plan, vmID string, refreshAuth func(context.Context) error) ensureFIPResult {
	recorded := ensureFIPResult{fipID: planRecordedFIPIDForVM(plan, vmID)}
	retryAuthRead := func(err error) bool {
		if clierrors.Reason(err) != clierrors.CodeAuthExpired || ctx.Err() != nil {
			return false
		}
		if refreshAuth != nil {
			_ = refreshAuth(ctx)
		}
		return true
	}
	detail, err := cloud.GetVMDetail(ctx, vmID)
	if err != nil && retryAuthRead(err) {
		detail, err = cloud.GetVMDetail(ctx, vmID)
	}
	if provision.IsVMIDMismatch(err) {
		return ensureFIPResult{fatalErr: err}
	}
	if err != nil || detail == nil {
		return recorded
	}
	if err := floatingip.ValidateVMDetail(detail, vmID); err != nil {
		return ensureFIPResult{fatalErr: err}
	}
	getFIP := func(id string) (*provision.FloatingIP, error) {
		f, gerr := cloud.GetFloatingIP(ctx, id)
		if gerr != nil && retryAuthRead(gerr) {
			f, gerr = cloud.GetFloatingIP(ctx, id)
		}
		return f, gerr
	}
	listFIPs := func() ([]*provision.FloatingIP, error) {
		list, lerr := cloud.ListFloatingIPs(ctx, plan.ProjectID)
		if lerr != nil && retryAuthRead(lerr) {
			list, lerr = cloud.ListFloatingIPs(ctx, plan.ProjectID)
		}
		return list, lerr
	}
	primary := detail.ExplicitPrimaryInterface()
	if primary == nil || strings.TrimSpace(primary.ID) == "" || primary.FloatingIP == nil || detail.ConflictingFloatingIPInterface() != nil {
		return recorded
	}
	attachedID, ifaceID := primary.ResolvedFloatingIPID(), primary.ID
	wantID := firstNonEmpty(recorded.fipID, planPendingFIPIDForVM(plan, vmID), plan.Network.AttachFIPID)
	if attachedID == "" || wantID != "" && !provision.SameFloatingIPID(attachedID, wantID) {
		return recorded
	}
	attachedIP, ok := confirmedFIPAddress(primary.FloatingIP.IPAddress)
	if !ok || (plan.RecordedVMIP != "" && attachedIP != plan.RecordedVMIP) || interfaceFIPError(primary, vmID, plan.PlanID, false) != nil {
		return recorded
	}
	f, err := getFIP(attachedID)
	if err != nil || !verifyFIPCard(f, attachedID, plan.RecordedVMIP, vmID, ifaceID, attachedIP, primary.FloatingIP.EffectiveState(), plan.PlanID, false, false, "").verified {
		return recorded
	}
	ownedID, ext := attachedFloatingIPOwnership(plan, vmID, ifaceID, attachedIP, attachedID, func(string) (*provision.FloatingIP, error) { return f, nil }, listFIPs)
	return ensureFIPResult{ip: attachedIP, fipID: ownedID, observedFIPID: externalObsID(attachedID, ext), external: ext}
}

func nonEmptyIDs(ids []string) []string {
	var out []string
	for _, id := range ids {
		if id != "" {
			out = append(out, id)
		}
	}
	return out
}

func fipReadyForApplyBinding(f *provision.FloatingIP, expectedID, vmID string, binding floatingip.VMBindingResult) bool {
	if f == nil || f.ID == "" || f.IPAddress == "" || f.OnNATGateway() || !floatingip.ReadyState(f.EffectiveState()) {
		return false
	}
	if expectedID != "" && projectscope.Canonical(f.ID) != projectscope.Canonical(expectedID) {
		return false
	}
	return binding.CardBoundToTarget(f, vmID)
}

type ensureFIPResult struct {
	pendingState  string // only a consistent, still-in-progress binding
	verified      bool
	retryable     bool
	ip            string
	fipID         string
	observedFIPID string
	pendingFIPID  string
	external      bool
	conflict      bool
	actionChanged bool
	fatalErr      error
	persistErr    error
	note          string
	localizedErr  string
}

func externalObsID(id string, ext bool) string {
	if ext {
		return id
	}
	return ""
}

func trackedFIPIDs(plan *Plan, recordedID, pendingID string) []string {
	var ids []string
	add := func(id string) {
		if id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	add(recordedID)
	add(pendingID)
	if plan != nil {
		add(plan.Network.AttachFIPID)
		for _, m := range plan.LostFIPs {
			add(m.ID)
		}
	}
	return ids
}

func expectsExistingFIP(action string) bool {
	return action == "reuse" || action == "attached" || action == "foreign"
}

func fipConflictResult(plan *Plan, vmID, recordedID string, gone bool, onConflict func(vmID, fipID string, owned bool) error) ensureFIPResult {
	owned := plan != nil && plan.RecordedFIPOwned
	if !gone && onConflict != nil {
		if perr := onConflict(vmID, recordedID, owned); perr != nil {
			msg := i18n.Tf(
				"recorded floating IP %s is attached to another resource and its conflict state could not be saved (%v); no new floating IP was created — restore write access to local state and reconcile the original address before retrying",
				"сохранённый floating IP %s привязан к другому ресурсу, но не удалось сохранить состояние конфликта (%v); новый floating IP не создавался — восстановите права записи в локальное состояние и сверьте исходный адрес перед повтором",
				quoteCloud(recordedID), perr,
			)
			if owned {
				return ensureFIPResult{fipID: recordedID, conflict: true, persistErr: perr, note: msg, localizedErr: msg}
			}
			return ensureFIPResult{pendingFIPID: recordedID, external: true, conflict: true, persistErr: perr, note: msg, localizedErr: msg}
		}
	}
	var msg string
	if gone {
		msg = i18n.Tf(
			"recorded floating IP %s was previously observed in use by another resource and is no longer returned by the cloud (404); no new floating IP was created — reconcile the original address before retrying",
			"сохранённый floating IP %s ранее был занят другим ресурсом и теперь не возвращается облаком (404); новый floating IP не создавался — сверьте исходный адрес перед повтором",
			quoteCloud(recordedID),
		)
	} else {
		msg = i18n.Tf(
			"recorded floating IP %s is attached to another resource; no new floating IP was created — reconcile the original address before retrying",
			"сохранённый floating IP %s привязан к другому ресурсу; новый floating IP не создавался — сверьте исходный адрес перед повтором",
			quoteCloud(recordedID),
		)
	}
	if owned {
		return ensureFIPResult{fipID: recordedID, conflict: true, note: msg, localizedErr: msg}
	}
	if provision.SameFloatingIPID(planRecordedFIPIDForVM(plan, vmID), recordedID) {
		return ensureFIPResult{fipID: recordedID, external: true, conflict: true, note: msg, localizedErr: msg}
	}
	return ensureFIPResult{pendingFIPID: recordedID, external: true, conflict: true, note: msg, localizedErr: msg}
}

func fipNameOccupied(name string, fips []*provision.FloatingIP, lost []state.LostFloatingIP, projectID string) bool {
	if name == "" {
		return false
	}
	for _, f := range fips {
		if f != nil && f.Name == name {
			return true
		}
	}
	for _, m := range lost {
		if projectscope.Canonical(m.ProjectID) == projectscope.Canonical(projectID) && m.Name == name {
			return true
		}
	}
	return false
}

func fipActionChangedResult() ensureFIPResult {
	msg := i18n.T(
		"the floating IP selected in the previous preview is no longer reusable; review the updated preview and confirm again",
		"floating IP, выбранный в предыдущем превью, больше нельзя переиспользовать; проверьте обновлённое превью и подтвердите снова",
	)
	return ensureFIPResult{actionChanged: true, note: msg, localizedErr: msg}
}

func fipNameChangedResult(prevName, nextName string) ensureFIPResult {
	if nextName == "" || nextName == prevName {
		msg := i18n.Tf(
			"floating IP name %s became occupied after VM creation — review the updated preview and confirm again",
			"имя floating IP %s оказалось занято после создания ВМ — проверьте обновлённое превью и подтвердите снова",
			quoteCloud(prevName),
		)
		return ensureFIPResult{actionChanged: true, note: msg, localizedErr: msg}
	}
	msg := i18n.Tf(
		"floating IP name %s became occupied after VM creation; next free name is %s — review the updated preview and confirm again",
		"имя floating IP %s оказалось занято после создания ВМ; следующее свободное имя — %s — проверьте обновлённое превью и подтвердите снова",
		quoteCloud(prevName), quoteCloud(nextName),
	)
	return ensureFIPResult{actionChanged: true, note: msg, localizedErr: msg}
}

func fipRetryCommands(planID, vmID string) (cliCmd, mcpCall string) {
	cliCmd = "evo deploy apply"
	if planID != "" {
		cliCmd = "evo deploy apply " + planID
		if isUUID(vmID) {
			cliCmd += " --vm-id " + vmID
		}
	}
	mcpCall = "deploy_apply again with the same plan"
	if planID != "" && isUUID(vmID) {
		mcpCall = fmt.Sprintf("deploy_apply again with plan_id %s and vm_id %s", planID, vmID)
	} else if planID != "" {
		mcpCall = fmt.Sprintf("deploy_apply again with plan_id %s", planID)
	}
	return cliCmd, mcpCall
}

func fipRetryCommandsRU(planID, vmID string) (cliCmd, mcpCall string) {
	cliCmd, _ = fipRetryCommands(planID, vmID)
	mcpCall = "deploy_apply с тем же планом"
	if planID != "" && isUUID(vmID) {
		mcpCall = fmt.Sprintf("deploy_apply с plan_id %s и vm_id %s", planID, vmID)
	} else if planID != "" {
		mcpCall = fmt.Sprintf("deploy_apply с plan_id %s", planID)
	}
	return cliCmd, mcpCall
}

func confirmedFIPAddress(raw string) (string, bool) {
	return provision.ConfirmedIPAddress(raw)
}

func fipDisplayLabel(id, ip string) string {
	if validIP, ok := confirmedFIPAddress(ip); ok {
		return validIP
	}
	return strconv.Quote(id)
}

func fipPendingNote(fipID, fipState, planID, vmID string, cli bool) string {
	retryCLI, retryMCP := fipRetryCommands(planID, vmID)
	_, retryMCPRU := fipRetryCommandsRU(planID, vmID)
	if cli {
		return i18n.Tf("floating IP %s is still %s and not confirmed attached yet — re-run %s to finish without reserving another address",
			"floating IP %s ещё в состоянии %s и привязка не подтверждена — повторите %s, чтобы завершить без резервирования второго адреса",
			strconv.Quote(fipID), strconv.Quote(fipState), retryCLI)
	}
	return i18n.Tf("floating IP %s is still %s and not confirmed attached yet — run %s to finish without reserving another address",
		"floating IP %s ещё в состоянии %s и привязка не подтверждена — повторите %s, чтобы завершить без резервирования второго адреса",
		strconv.Quote(fipID), strconv.Quote(fipState), i18n.T(retryMCP, retryMCPRU))
}

func fipUnconfirmedHint(planID, vmID string, cli bool) string {
	retryCLI, retryMCP := fipRetryCommands(planID, vmID)
	_, retryMCPRU := fipRetryCommandsRU(planID, vmID)
	if cli {
		return i18n.Tf("Check evo vpc fips and retry %s once the floating IP binding is confirmed, or ask the person before deleting the VM.",
			"Проверьте evo vpc fips и повторите %s, когда привязка floating IP подтвердится, либо спросите человека перед удалением ВМ.", retryCLI)
	}
	return i18n.Tf("Check list_floating_ips and run %s once the floating IP binding is confirmed, or ask the person before deleting the VM.",
		"Проверьте list_floating_ips и повторите %s, когда привязка floating IP подтвердится, либо спросите человека перед удалением ВМ.", i18n.T(retryMCP, retryMCPRU))
}

// A terminal state on the VM is sufficient to stop, even if the next
// floating IP card would take the remainder of the call to arrive.
func interfaceFIPError(in *provision.VMInterface, vmID, planID string, cli bool) error {
	if in.FloatingIP == nil {
		return nil
	}
	f := in.FloatingIP
	st := f.EffectiveState()
	if norm := strings.ToLower(st); norm == "detaching" || provision.DeletingState(norm) || norm == "available" || norm == "down" || strings.HasPrefix(norm, "error") {
		return clierrors.New(clierrors.CodeAPIError,
			i18n.Tf("floating IP %[1]s on VM %[2]s interface %[3]s is in state %[4]s",
				"floating IP %[1]s на интерфейсе %[3]s ВМ %[2]s находится в состоянии %[4]s",
				fipDisplayLabel(in.ResolvedFloatingIPID(), f.IPAddress), strconv.Quote(vmID), strconv.Quote(in.ID), strconv.Quote(st)),
			fipUnconfirmedHint(planID, vmID, cli))
	}
	return nil
}

func verifyFIPCard(f *provision.FloatingIP, expectedID, expectedIP, vmID, ifaceID, ifaceIP, ifaceState, planID string, cli, justReserved bool, okNote string) ensureFIPResult {
	if f == nil {
		return ensureFIPResult{
			fipID: expectedID,
			fatalErr: clierrors.New(clierrors.CodeAPIError,
				i18n.Tf("floating IP %s attachment to VM %s was not confirmed",
					"привязка floating IP %s к ВМ %s не подтверждена", strconv.Quote(expectedID), strconv.Quote(vmID)),
				fipUnconfirmedHint(planID, vmID, cli)),
		}
	}
	if expectedID != "" && !provision.SameFloatingIPID(f.ID, expectedID) {
		return ensureFIPResult{
			fipID: expectedID,
			fatalErr: clierrors.New(clierrors.CodeAPIError,
				i18n.Tf("floating IP response returned ID %s instead of %s for VM %s",
					"ответ облака по floating IP вернул ID %s вместо %s для ВМ %s",
					strconv.Quote(f.ID), strconv.Quote(expectedID), strconv.Quote(vmID)),
				fipUnconfirmedHint(planID, vmID, cli)),
		}
	}
	fipID := firstNonEmpty(expectedID, f.ID)
	if f.BoundElsewhere(vmID, ifaceID) {
		return ensureFIPResult{
			fipID: fipID,
			fatalErr: clierrors.New(clierrors.CodeAPIError,
				i18n.Tf("floating IP %s is bound to another resource, not VM %s",
					"floating IP %s привязан к другому ресурсу, а не к ВМ %s", fipDisplayLabel(fipID, f.IPAddress), strconv.Quote(vmID)),
				fipUnconfirmedHint(planID, vmID, cli)),
		}
	}
	ifaceIPNorm := strings.TrimSpace(ifaceIP)
	rawFIPAddr := strings.TrimSpace(f.IPAddress)
	expectedIPNorm := strings.TrimSpace(expectedIP)
	if expectedIPNorm != "" {
		if rawFIPAddr != "" && rawFIPAddr != expectedIPNorm {
			return ensureFIPResult{
				fipID: fipID,
				fatalErr: clierrors.New(clierrors.CodeAPIError,
					i18n.Tf("floating IP %[1]s reports public IP %[2]s instead of recorded %[3]s for VM %[4]s",
						"floating IP %[1]s сообщает публичный IP %[2]s вместо записанного %[3]s для ВМ %[4]s",
						strconv.Quote(fipID), strconv.Quote(rawFIPAddr), strconv.Quote(expectedIPNorm), strconv.Quote(vmID)),
					fipUnconfirmedHint(planID, vmID, cli)),
			}
		}
		if ifaceIPNorm != "" && ifaceIPNorm != expectedIPNorm {
			return ensureFIPResult{
				fipID: fipID,
				fatalErr: clierrors.New(clierrors.CodeAPIError,
					i18n.Tf("VM %[1]s interface %[2]s reports public IP %[3]s instead of recorded %[4]s",
						"интерфейс %[2]s ВМ %[1]s сообщает публичный IP %[3]s вместо записанного %[4]s",
						strconv.Quote(vmID), strconv.Quote(ifaceID), strconv.Quote(ifaceIPNorm), strconv.Quote(expectedIPNorm)),
					fipUnconfirmedHint(planID, vmID, cli)),
			}
		}
	}
	if ifaceIPNorm != "" && rawFIPAddr != "" && rawFIPAddr != ifaceIPNorm {
		return ensureFIPResult{
			fipID: fipID,
			fatalErr: clierrors.New(clierrors.CodeAPIError,
				i18n.Tf("floating IP %s returned IP %s which disagrees with VM interface IP %s",
					"floating IP %s вернул адрес %s, который не совпадает с адресом интерфейса ВМ %s",
					strconv.Quote(fipID), strconv.Quote(rawFIPAddr), strconv.Quote(ifaceIPNorm)),
				fipUnconfirmedHint(planID, vmID, cli)),
		}
	}
	ifaceState = strings.TrimSpace(ifaceState)
	st := strings.ToLower(f.EffectiveState())
	if st == "detaching" || provision.DeletingState(st) || strings.HasPrefix(st, "error") {
		return ensureFIPResult{
			fipID: fipID,
			fatalErr: clierrors.New(clierrors.CodeAPIError,
				i18n.Tf("floating IP %s attachment to VM %s was not confirmed (state %s)",
					"привязка floating IP %s к ВМ %s не подтверждена (состояние %s)",
					fipDisplayLabel(fipID, f.IPAddress), strconv.Quote(vmID), strconv.Quote(st)),
				fipUnconfirmedHint(planID, vmID, cli)),
		}
	}
	// A reservation names the interface, but its card can initially
	// contain only the ID or still show a free address. This is never
	// evidence that an existing, unrelated address is being attached.
	pending := ""
	switch {
	case st == "creating" || st == "attaching":
		pending = st
	case ifaceState == "creating" || ifaceState == "attaching":
		pending = ifaceState
	case justReserved && (st == "" || f.Available()):
		pending = firstNonEmpty(st, "creating")
	case justReserved && (st == "in_use" || st == "active") && (!f.Bound() || rawFIPAddr == ""):
		pending = "attaching"
	}
	if pending != "" {
		return ensureFIPResult{
			fipID: fipID, pendingState: pending,
			note: fipPendingNote(fipID, pending, planID, vmID, cli),
		}
	}
	if validIP, ok := confirmedFIPAddress(f.IPAddress); ok && f.ConfirmedOnVM(fipID, vmID, ifaceID) && (ifaceState == "" || ifaceState == "in_use" || ifaceState == "active") {
		if expectedIPNorm != "" && validIP != expectedIPNorm {
			return ensureFIPResult{
				fipID: fipID,
				fatalErr: clierrors.New(clierrors.CodeAPIError,
					i18n.Tf("floating IP %[1]s reports public IP %[2]s instead of recorded %[3]s for VM %[4]s",
						"floating IP %[1]s сообщает публичный IP %[2]s вместо записанного %[3]s для ВМ %[4]s",
						strconv.Quote(fipID), strconv.Quote(validIP), strconv.Quote(expectedIPNorm), strconv.Quote(vmID)),
					fipUnconfirmedHint(planID, vmID, cli)),
			}
		}
		return ensureFIPResult{
			ip:       validIP,
			fipID:    fipID,
			verified: true,
			note:     okNote,
		}
	}
	return ensureFIPResult{
		fipID: fipID,
		fatalErr: clierrors.New(clierrors.CodeAPIError,
			i18n.Tf("floating IP %s attachment to VM %s was not confirmed (state %s)",
				"привязка floating IP %s к ВМ %s не подтверждена (состояние %s)",
				fipDisplayLabel(fipID, f.IPAddress), strconv.Quote(vmID), strconv.Quote(st)),
			fipUnconfirmedHint(planID, vmID, cli)),
	}
}

func primaryUnconfirmedHint(planID, vmID string, cli bool) string {
	retryCLI, retryMCP := fipRetryCommands(planID, vmID)
	_, retryMCPRU := fipRetryCommandsRU(planID, vmID)
	if cli {
		return i18n.Tf("Check the VM interfaces and retry %s once a single primary interface is confirmed, or ask the person before deleting the VM.",
			"Проверьте интерфейсы ВМ и повторите %s, когда подтвердится единственный основной интерфейс, либо спросите человека перед удалением ВМ.", retryCLI)
	}
	return i18n.Tf("Check vm_get and run %s once a single primary interface is confirmed, or ask the person before deleting the VM.",
		"Проверьте vm_get и повторите %s, когда подтвердится единственный основной интерфейс, либо спросите человека перед удалением ВМ.", i18n.T(retryMCP, retryMCPRU))
}

func noPrimaryInterfaceError(vmID, expectedFIPID, planID string, cli bool) error {
	hint := primaryUnconfirmedHint(planID, vmID, cli)
	if strings.TrimSpace(expectedFIPID) != "" {
		return clierrors.New(clierrors.CodeAPIError,
			i18n.Tf("VM %s has no confirmed primary interface to verify floating IP %s",
				"у ВМ %s нет подтверждённого основного интерфейса для проверки floating IP %s",
				strconv.Quote(vmID), strconv.Quote(expectedFIPID)),
			hint)
	}
	return clierrors.New(clierrors.CodeAPIError,
		i18n.Tf("VM %s has no confirmed primary interface",
			"у ВМ %s нет подтверждённого основного интерфейса",
			strconv.Quote(vmID)),
		hint)
}

// Keep the original primary and target interfaces pinned across polls.
// The target may be a secondary interface for an existing address.
func refreshedFIPInterface(detail *provision.VMDetail, f *provision.FloatingIP, vmID, primaryID, targetID, planID string, cli bool) (*provision.VMInterface, error) {
	if err := floatingip.ValidateVMDetail(detail, vmID); err != nil {
		return nil, err
	}
	if primary := detail.ExplicitPrimaryInterface(); primary == nil || primary.ID != primaryID {
		return nil, noPrimaryInterfaceError(vmID, f.ID, planID, cli)
	}
	if _, gotID, missing := detail.PrimaryFloatingIPMismatch(f.ID, false); missing || gotID != "" || detail.ConflictingFloatingIPInterface() != nil {
		return nil, floatingip.CardContradictionErr(f, vmID)
	}
	var target *provision.VMInterface
	for i := range detail.Interfaces {
		in := &detail.Interfaces[i]
		matches := provision.SameFloatingIPID(in.ResolvedFloatingIPID(), f.ID)
		if in.ID == targetID {
			if target != nil || !matches && (in.FloatingIP != nil || in.FloatingIPID != "") {
				return nil, floatingip.CardContradictionErr(f, vmID)
			}
			target = in
		} else if matches {
			return nil, floatingip.CardContradictionErr(f, vmID)
		}
	}
	if target == nil {
		return nil, floatingip.CardContradictionErr(f, vmID)
	}
	return target, interfaceFIPError(target, vmID, planID, cli)
}

// A nil wait requests one observation. With no call deadline, allow at
// most 30 more checks and bound the reads themselves to 30 seconds.
type fipWait struct {
	until time.Time
	show  *Progress
}

func (w *fipWait) poll(ctx context.Context, pending ensureFIPResult, immediate bool, read func(context.Context) ensureFIPResult) ensureFIPResult {
	if w == nil || pending.pendingState == "" {
		return pending
	}
	until := w.until
	if until.IsZero() {
		until = time.Now().Add(30 * time.Second)
	}
	readCtx, cancel := context.WithDeadline(ctx, until)
	defer cancel()
	interval := max(FIPLookupInterval, time.Millisecond)
	delay := interval
	if immediate {
		delay = 0
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	var shown string
	for n := 0; !w.until.IsZero() || n < 30; n++ {
		if delay > 0 && shown != pending.pendingState {
			shown = pending.pendingState
			w.show.step(i18n.Tf("Waiting for the floating IP to attach (%s)…", "Жду привязки floating IP (%s)…", shown))
		}
		select {
		case <-readCtx.Done():
			return pending
		case <-timer.C:
		}
		if readCtx.Err() != nil || !time.Now().Before(until) {
			return pending
		}
		next := read(readCtx)
		if readCtx.Err() != nil && (errors.Is(next.fatalErr, context.DeadlineExceeded) || errors.Is(next.fatalErr, context.Canceled)) {
			return pending
		}
		if next.pendingState == "" {
			return next
		}
		pending = next
		delay = interval
		timer.Reset(interval)
	}
	return pending
}

// ensureFloatingIP verifies the chosen address before SSH or opening ports.
// lostMark records the attempt when a create received no answer.
func ensureFloatingIP(ctx context.Context, cloud provision.CloudAPI, plan *Plan, vmID string, lostMark *state.LostFloatingIP, wait *fipWait, applyOpts ...ApplyOptions) (result ensureFIPResult) {
	var opts ApplyOptions
	if len(applyOpts) > 0 {
		opts = applyOpts[0]
	}
	cli := opts.CLI
	retryCLI, retryMCP := fipRetryCommands(plan.PlanID, vmID)
	_, retryMCPRU := fipRetryCommandsRU(plan.PlanID, vmID)
	retryAuthRead := func(ctx context.Context, err error) bool {
		if clierrors.Reason(err) != clierrors.CodeAuthExpired || ctx.Err() != nil {
			return false
		}
		if opts.RefreshAuth != nil {
			_ = opts.RefreshAuth(ctx)
		}
		return true
	}
	getDetail := func(ctx context.Context) (*provision.VMDetail, error) {
		d, err := cloud.GetVMDetail(ctx, vmID)
		if err != nil && retryAuthRead(ctx, err) {
			d, err = cloud.GetVMDetail(ctx, vmID)
		}
		return d, err
	}
	getFIP := func(ctx context.Context, id string) (*provision.FloatingIP, error) {
		f, err := cloud.GetFloatingIP(ctx, id)
		if err != nil && retryAuthRead(ctx, err) {
			f, err = cloud.GetFloatingIP(ctx, id)
		}
		return f, err
	}
	listFIPs := func() ([]*provision.FloatingIP, error) {
		list, err := cloud.ListFloatingIPs(ctx, plan.ProjectID)
		if err != nil && retryAuthRead(ctx, err) {
			list, err = cloud.ListFloatingIPs(ctx, plan.ProjectID)
		}
		return list, err
	}

	recordedFIPID := planRecordedFIPIDForVM(plan, vmID)
	pendingFIPID := planPendingFIPIDForVM(plan, vmID)
	// On a continuation the first reads of the VM and its saved address
	// are already part of the wait. Keep a single observation for wait=false.
	if plan.Network.FloatingIP && (recordedFIPID != "" || pendingFIPID != "") && wait != nil && time.Now().Before(wait.until) {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, wait.until)
		defer cancel()
	}
	expectedReuseID := ""
	if expectsExistingFIP(plan.ExpectedFIPAction) {
		expectedReuseID = plan.ExpectedFIPID
	}

	// Memoize full FIP card and list lookups across ambiguity checks,
	// ownership checks, and post-detail resolution.
	type cachedCard struct {
		f   *provision.FloatingIP
		err error
	}
	cardCache := map[string]cachedCard{}
	cachedGetFIP := func(id string) (*provision.FloatingIP, error) {
		if c, ok := cardCache[id]; ok {
			return c.f, c.err
		}
		f, gerr := getFIP(ctx, id)
		cardCache[id] = cachedCard{f: f, err: gerr}
		return f, gerr
	}
	var detailList []*provision.FloatingIP
	var detailListErr error
	detailListLoaded := false
	cachedListFIPs := func() ([]*provision.FloatingIP, error) {
		if !detailListLoaded {
			detailList, detailListErr = listFIPs()
			detailListLoaded = true
		}
		return detailList, detailListErr
	}

	expectedFIPID := ""
	if plan.Network.FloatingIP {
		expectedFIPID = firstNonEmpty(recordedFIPID, pendingFIPID, plan.Network.AttachFIPID)
	}
	var observedID string
	// Preserve the expected ID on a partial response. This is diagnostic
	// evidence only: an unowned ID does not become eligible for release.
	defer func() {
		if result.fatalErr == nil || result.persistErr != nil || !plan.Network.FloatingIP {
			return
		}
		if recordedFIPID != "" {
			result.fipID = recordedFIPID
			result.external = !plan.RecordedFIPOwned || planHasExplicitForeignFIP(plan, vmID, recordedFIPID)
		} else if pendingFIPID != "" {
			result.fipID = ""
			result.pendingFIPID = expectedFIPID
			result.external = true
		} else if id := firstNonEmpty(plan.Network.AttachFIPID, observedID); id != "" {
			result.fipID = id
			result.pendingFIPID = ""
			result.external = true
		}
	}()
	detail, err := getDetail(ctx)
	if err != nil {
		return ensureFIPResult{
			fipID: expectedFIPID,
			fatalErr: clierrors.Wrap(clierrors.CodeAPIError,
				i18n.Tf("could not confirm primary interface of VM %s",
					"не удалось подтвердить основной интерфейс ВМ %s", strconv.Quote(vmID)),
				primaryUnconfirmedHint(plan.PlanID, vmID, cli), err),
		}
	}
	if verr := floatingip.ValidateVMDetail(detail, vmID); verr != nil {
		return ensureFIPResult{fipID: expectedFIPID, fatalErr: verr}
	}
	primaryIface := detail.ExplicitPrimaryInterface()
	if primaryIface == nil || strings.TrimSpace(primaryIface.ID) == "" {
		return ensureFIPResult{
			fipID:    expectedFIPID,
			fatalErr: noPrimaryInterfaceError(vmID, expectedFIPID, plan.PlanID, cli),
		}
	}
	if !plan.Network.FloatingIP {
		return ensureFIPResult{verified: true}
	}

	if conflict := detail.ConflictingFloatingIPInterface(); conflict != nil {
		return ensureFIPResult{
			fipID: expectedFIPID,
			fatalErr: clierrors.New(clierrors.CodeAPIError,
				i18n.Tf("VM %[1]s interface %[2]s reports conflicting floating IP IDs %[3]s and %[4]s",
					"интерфейс %[2]s ВМ %[1]s содержит противоречивые ID floating IP %[3]s и %[4]s",
					strconv.Quote(vmID), strconv.Quote(conflict.InterfaceID), strconv.Quote(conflict.FlatID), strconv.Quote(conflict.NestedID)),
				fipUnconfirmedHint(plan.PlanID, vmID, cli)),
		}
	}

	if misIfaceID, gotID, missingID := detail.PrimaryFloatingIPMismatch(expectedFIPID, false); missingID {
		return ensureFIPResult{
			fipID: expectedFIPID,
			fatalErr: clierrors.New(clierrors.CodeAPIError,
				i18n.Tf("floating IP on VM %[1]s interface %[2]s has no ID",
					"у floating IP на интерфейсе %[2]s ВМ %[1]s отсутствует ID",
					strconv.Quote(vmID), strconv.Quote(misIfaceID)),
				fipUnconfirmedHint(plan.PlanID, vmID, cli)),
		}
	} else if gotID != "" {
		return ensureFIPResult{
			fipID: expectedFIPID,
			fatalErr: clierrors.New(clierrors.CodeAPIError,
				i18n.Tf("VM %[1]s interface %[2]s has floating IP %[3]s instead of expected %[4]s",
					"на интерфейсе %[2]s ВМ %[1]s обнаружен floating IP %[3]s вместо ожидаемого %[4]s",
					strconv.Quote(vmID), strconv.Quote(misIfaceID), strconv.Quote(gotID), strconv.Quote(expectedFIPID)),
				fipUnconfirmedHint(plan.PlanID, vmID, cli)),
		}
	}

	trackedIDs := trackedFIPIDs(plan, recordedFIPID, pendingFIPID)
	var initialBinding floatingip.VMBindingResult
	{
		var boundList []*provision.FloatingIP
		needEarlyList := len(plan.LostFIPs) > 0 || opts.Adopted != nil || opts.RequireAdoptVMID != "" || opts.ContinuedVMID != "" ||
			recordedFIPID != "" || pendingFIPID != "" || plan.Network.AttachFIPID != "" || expectedReuseID != ""
		if needEarlyList {
			listSnap, listSnapErr := cachedListFIPs()
			if listSnapErr != nil && provision.IsIncompleteList(listSnapErr) {
				return ensureFIPResult{fatalErr: listSnapErr, note: listSnapErr.Error(), localizedErr: listSnapErr.Error()}
			}
			if listSnapErr == nil {
				boundList = listSnap
			}
		}
		// The primary interface chooses between otherwise unambiguous
		// nested addresses. A list containing contradictory cards still
		// fails the full binding check, including secondary interfaces.
		bindingDetail := detail
		if len(boundList) == 0 && len(detail.Interfaces) > 1 && primaryIface.ResolvedFloatingIPID() != "" {
			cp := *detail
			cp.Interfaces = slices.Clone(detail.Interfaces)
			for i := range cp.Interfaces {
				in := &cp.Interfaces[i]
				if !in.Primary && in.ID != primaryIface.ID {
					in.FloatingIP = nil
				}
			}
			bindingDetail = &cp
		}
		initialBinding = floatingip.ResolveVMBound(bindingDetail, vmID, boundList)
		initialBinding.CheckTrackedIDs(trackedIDs...)
		if initialBinding.Ambiguous && !initialBinding.IsSingleTrackedConflict(recordedFIPID, plan.Network.AttachFIPID, pendingFIPID) {
			ambErr := initialBinding.AmbiguousErr(vmID)
			return ensureFIPResult{fatalErr: ambErr, note: ambErr.Error(), localizedErr: ambErr.Error()}
		}
	}

	ifaceID := initialBinding.AttachInterfaceID()
	// Only reads are repeated. Pin the original VM, interface and address
	// throughout the wait, including after an ID-only create response.
	verifyBinding := func(f *provision.FloatingIP, id, targetID, nestedIP, nestedState, okNote string, afterReserve func(string) ensureFIPResult) ensureFIPResult {
		justReserved := afterReserve != nil && !fipReadyForApplyBinding(f, id, vmID, initialBinding)
		check := func(card *provision.FloatingIP, ip, state string) ensureFIPResult {
			if initialBinding.CardSelfContradicts(card, vmID) {
				return ensureFIPResult{fipID: id, fatalErr: floatingip.CardContradictionErr(card, vmID)}
			}
			if card != nil && provision.SameFloatingIPID(card.ID, id) && initialBinding.CardBoundToOther(card, vmID) {
				if afterReserve != nil {
					return afterReserve(id)
				}
				if recordedFIPID != "" || pendingFIPID != "" {
					return fipConflictResult(plan, vmID, id, false, opts.OnFIPConflict)
				}
			}
			return verifyFIPCard(card, id, plan.RecordedVMIP, vmID, targetID, ip, state, plan.PlanID, cli, justReserved, okNote)
		}
		first := check(f, nestedIP, nestedState)
		return wait.poll(ctx, first, justReserved, func(readCtx context.Context) ensureFIPResult {
			updated, err := getDetail(readCtx)
			if err != nil {
				return ensureFIPResult{fipID: id, fatalErr: err}
			}
			in, err := refreshedFIPInterface(updated, f, vmID, ifaceID, targetID, plan.PlanID, cli)
			if err != nil {
				return ensureFIPResult{fipID: id, fatalErr: err}
			}
			var ip, state string
			if in.FloatingIP != nil {
				ip, state = in.FloatingIP.IPAddress, in.FloatingIP.EffectiveState()
			}
			if readCtx.Err() != nil {
				return ensureFIPResult{fipID: id, fatalErr: readCtx.Err()}
			}
			card, err := getFIP(readCtx, id)
			if err != nil {
				return ensureFIPResult{fipID: id, fatalErr: err}
			}
			cardCache[id] = cachedCard{f: card}
			return check(card, ip, state)
		})
	}
	// Keep ownership independent of readiness. A verified external address
	// remains external, and an unverified one can only be used to continue.
	verifyExisting := func(f *provision.FloatingIP, id, boundIfaceID, nestedIP, nestedState string) ensureFIPResult {
		res := verifyBinding(f, id, boundIfaceID, nestedIP, nestedState, i18n.T("public IP attached", "публичный IP подключён"), nil)
		if res.conflict || res.fatalErr != nil {
			return res
		}
		if res.verified {
			res.fipID, res.external = attachedFloatingIPOwnership(plan, vmID, boundIfaceID, res.ip, id, cachedGetFIP, cachedListFIPs)
			res.observedFIPID = externalObsID(id, res.external)
		} else {
			res.fipID, res.pendingFIPID, res.external = pendingFIPOwnership(plan, vmID, boundIfaceID, id, cachedGetFIP, cachedListFIPs)
			res.conflict = plan.RecordedFIPConflict
			res.localizedErr = res.note
			res.retryable = len(plan.LostFIPs) > 0
			if recordedFIPID != "" && !plan.RecordedFIPOwned && !planHasExplicitForeignFIP(plan, vmID, recordedFIPID) {
				res.fipID, res.pendingFIPID, res.external, res.retryable = recordedFIPID, "", true, true
			}
		}
		return res
	}
	// A recorded or attached address always needs its own matching card.
	// The full set of VM interfaces remains relevant for conflict detection.
	target := primaryIface
	if primaryIface.ResolvedFloatingIPID() == "" {
		for i := range detail.Interfaces {
			in := &detail.Interfaces[i]
			if id := in.ResolvedFloatingIPID(); id != "" && (expectedFIPID == "" || provision.SameFloatingIPID(id, expectedFIPID)) {
				target = in
				break
			}
		}
	}
	attachedID := target.ResolvedFloatingIPID()
	if attachedID != "" && expectedFIPID == "" && expectedReuseID != "" && !provision.SameFloatingIPID(attachedID, expectedReuseID) {
		return fipActionChangedResult()
	}
	trackID := firstNonEmpty(expectedFIPID, attachedID)
	if trackID == "" && len(plan.LostFIPs) == 0 {
		trackID = expectedReuseID
	}
	if trackID != "" {
		observedID = trackID
		if err := interfaceFIPError(target, vmID, plan.PlanID, cli); err != nil {
			return ensureFIPResult{fipID: trackID, fatalErr: err}
		}
		f, gerr := cachedGetFIP(trackID)
		if gerr != nil {
			if floatingip.ServiceNotFound(gerr) && attachedID == "" {
				if plan.RecordedFIPConflict {
					return fipConflictResult(plan, vmID, trackID, true, opts.OnFIPConflict)
				}
				if expectsExistingFIP(plan.ExpectedFIPAction) {
					return fipActionChangedResult()
				}
			}
			return ensureFIPResult{
				fipID: trackID,
				fatalErr: clierrors.Wrap(clierrors.CodeAPIError,
					i18n.Tf("could not confirm floating IP %s attachment to VM %s",
						"не удалось подтвердить привязку floating IP %s к ВМ %s", strconv.Quote(trackID), strconv.Quote(vmID)),
					fipUnconfirmedHint(plan.PlanID, vmID, cli), gerr),
			}
		}
		if attachedID == "" && f != nil && provision.SameFloatingIPID(f.ID, trackID) && f.Available() {
			if plan.ExpectedFIPAction == "attached" || plan.ExpectedFIPAction == "foreign" {
				return fipActionChangedResult()
			}
			if plan.RecordedFIPOwned && recordedFIPID == trackID && !planHasExplicitForeignFIP(plan, vmID, trackID) && f.IPAddress != "" && (plan.RecordedVMIP == "" || plan.RecordedVMIP == f.IPAddress) {
				// A failed PUT can still have taken effect. Only the control
				// read may confirm the intended address and its attachment.
				_, _ = cloud.AttachFloatingIP(ctx, f.ID, plan.ProjectID, ifaceID, firstNonEmpty(f.Name, FloatingIPName(plan)))
				if ctx.Err() == nil {
					f, gerr = getFIP(ctx, trackID)
					cardCache[trackID] = cachedCard{f: f, err: gerr}
					if gerr != nil {
						f = nil
					}
				}
			}
		}
		var nestedIP, nestedState string
		if target.FloatingIP != nil {
			nestedIP, nestedState = target.FloatingIP.IPAddress, target.FloatingIP.EffectiveState()
		}
		targetID := target.ID
		if attachedID == "" && f != nil && f.BoundInterfaceID() != "" && initialBinding.CardBoundToTarget(f, vmID) {
			for _, in := range detail.Interfaces {
				if in.ID == f.BoundInterfaceID() {
					targetID = in.ID
					break
				}
			}
		}
		return verifyExisting(f, trackID, targetID, nestedIP, nestedState)
	}

	name := FloatingIPName(plan)
	// This VM's address only: bound to it or to its interface (the list may
	// name only one), or still being created or attached — the create named
	// the interface. A free one of the name is an orphan of an earlier VM,
	// not this VM's public IP.
	own := FloatingIPMatch(vmID, initialBinding.IfaceIDs...)
	// One an earlier apply asked for with no answer, listed now, is taken:
	// not a second create (D107).
	var x *provision.FloatingIP
	var fips []*provision.FloatingIP
	var listErr error
	if len(plan.LostFIPs) != 0 {
		sf := &state.File{LostFloatingIPs: append([]state.LostFloatingIP(nil), plan.LostFIPs...)}
		fips, listErr = cachedListFIPs()
		if listErr != nil && provision.IsIncompleteList(listErr) {
			return ensureFIPResult{fatalErr: listErr, note: listErr.Error(), localizedErr: listErr.Error()}
		}
		if listErr != nil {
			fips = nil
		}
		binding := floatingip.ResolveVMBound(detail, vmID, fips)
		binding.CheckTrackedIDs(trackedIDs...)
		if binding.Ambiguous && !binding.IsSingleTrackedConflict(recordedFIPID, plan.Network.AttachFIPID, pendingFIPID) {
			ambErr := binding.AmbiguousErr(vmID)
			return ensureFIPResult{fatalErr: ambErr, note: ambErr.Error(), localizedErr: ambErr.Error()}
		}
		x, err = floatingip.SettleIn(fips, sf, plan.ProjectID, plan.VM.Name, vmID, own)
		if err != nil {
			if ask, ok := floatingip.AsAsk(err); ok {
				msg := i18n.Tf(
					"floating IP %s, requested earlier with no answer, was not identified in the cloud list; confirm whether to reserve another address",
					"floating IP %s, запрошенный ранее без ответа облака, не найден в списке; требуется подтверждение на резервирование другого адреса",
					quoteCloud(ask.Mark.Name),
				)
				return ensureFIPResult{note: err.Error(), localizedErr: msg}
			}
			msg := i18n.Tf(
				"could not settle the earlier floating IP request (%s)",
				"не удалось сверить прошлый запрос floating IP (%s)",
				clierrors.Reason(err),
			)
			return ensureFIPResult{note: err.Error(), localizedErr: msg}
		}
		if x != nil {
			*lostMark = state.LostFloatingIP{Name: x.Name, Attempt: x.Description, ID: x.ID}
		} else if listErr != nil && plan.ExpectedFIPAction != "" {
			msg := i18n.T(
				"could not verify floating IP state before reserving an address — retry deploy_apply with the same plan_id",
				"не удалось проверить состояние floating IP до резервирования адреса — повторите deploy_apply с тем же plan_id",
			)
			return ensureFIPResult{note: msg, localizedErr: msg}
		}
	} else {
		fips, listErr = cachedListFIPs()
		if listErr != nil && provision.IsIncompleteList(listErr) {
			return ensureFIPResult{fatalErr: listErr, note: listErr.Error(), localizedErr: listErr.Error()}
		}
		if listErr != nil && plan.ExpectedFIPAction != "" {
			msg := i18n.T(
				"could not verify floating IP state before reserving an address — retry deploy_apply with the same plan_id",
				"не удалось проверить состояние floating IP до резервирования адреса — повторите deploy_apply с тем же plan_id",
			)
			return ensureFIPResult{note: msg, localizedErr: msg}
		}
		if listErr == nil {
			binding := floatingip.ResolveVMBound(detail, vmID, fips)
			binding.CheckTrackedIDs(trackedIDs...)
			if binding.Ambiguous && !binding.IsSingleTrackedConflict(recordedFIPID, plan.Network.AttachFIPID, pendingFIPID) {
				ambErr := binding.AmbiguousErr(vmID)
				return ensureFIPResult{fatalErr: ambErr, note: ambErr.Error(), localizedErr: ambErr.Error()}
			}
			var anyBound *provision.FloatingIP
			if binding.Attached != nil && binding.Attached.Card != nil {
				anyBound = binding.Attached.Card
			} else {
				for _, f := range fips {
					if f == nil || f.ID == "" || f.OnNATGateway() {
						continue
					}
					if !binding.CardBoundToTarget(f, vmID) {
						continue
					}
					if anyBound == nil {
						anyBound = f
					}
				}
			}

			if anyBound != nil {
				observedID = anyBound.ID
				return verifyExisting(anyBound, anyBound.ID, firstNonEmpty(anyBound.BoundInterfaceID(), ifaceID), "", "")
			}
		}
	}
	if x != nil {
		res := verifyBinding(x, x.ID, ifaceID, "", "",
			i18n.T("public IP attached (matched the requested floating IP)",
				"публичный IP подключён (подтверждён запрошенный floating IP)"), nil)
		res.retryable = !res.verified && res.fatalErr == nil
		res.localizedErr = res.note
		return res
	}
	if plan.DisallowCreateFIP {
		return ensureFIPResult{fatalErr: &FloatingIPApprovalRequiredError{VMID: vmID}}
	}
	// Never escalate a preview-confirmed reuse or attached FIP into a paid POST /floating-ips.
	if expectsExistingFIP(plan.ExpectedFIPAction) {
		return fipActionChangedResult()
	}
	// Re-check whether the confirmed floating IP name became occupied after
	// CreateVM (for example, taken by another VM or a concurrent receipt).
	// Stop before POST /floating-ips and request fresh confirmation instead.
	if listErr == nil && plan.ExpectedFIPAction == "create" {
		receipts := plan.AllLostFIPs
		if opts.FreshLostFIPs != nil {
			fresh, ferr := opts.FreshLostFIPs()
			if ferr != nil {
				msg := i18n.T(
					"could not read local floating IP receipts before reserving an address",
					"не удалось прочитать локальные квитанции floating IP до резервирования адреса",
				)
				return ensureFIPResult{persistErr: ferr, note: msg, localizedErr: msg}
			}
			receipts = fresh
		}
		if len(receipts) == 0 {
			receipts = plan.LostFIPs
		}
		if fipNameOccupied(name, fips, receipts, plan.ProjectID) {
			base := provision.FitName(plan.VM.Name, "-fip")
			freshName := floatingip.FreeName(&state.File{LostFloatingIPs: receipts}, fips, plan.ProjectID, base)
			return fipNameChangedResult(name, freshName)
		}
	}
	// One create: with no answer it is looked for by its name, and not
	// sent again (floatingip.Reserve). Hooks persist the in-flight attempt
	// before POST and the created ID before any follow-up read.
	f, e := floatingip.Reserve(ctx, cloud, provision.CreateFloatingIPRequest{
		Name:               name,
		ProjectID:          plan.ProjectID,
		InterfaceID:        ifaceID,
		AvailabilityZoneID: plan.VM.Zone.ID,
	}, own, FIPLookupInterval, nil, floatingip.ReserveHooks{
		BeforeCreate: func(attempt string) error {
			if opts.OnFIPReserveStart != nil {
				return opts.OnFIPReserveStart(vmID, name, attempt)
			}
			return nil
		},
		OnRefused: func(attempt string) error {
			if opts.OnFIPReserveRefused != nil {
				return opts.OnFIPReserveRefused(vmID, name, attempt)
			}
			return nil
		},
		OnCreated: func(created *provision.FloatingIP, attempt string) error {
			if opts.OnFIPCreated != nil {
				return opts.OnFIPCreated(vmID, created, attempt)
			}
			return nil
		},
	})
	if persist, ok := floatingip.AsPersist(e); ok {
		if persist.Stage == floatingip.PersistAfterCreate && persist.FIP != nil && persist.FIP.ID != "" {
			msg := i18n.Tf(
				"floating IP %s (%s) was created and is billed, but its recovery state could not be saved; ask the person before creating or releasing another address",
				"floating IP %s (%s) создан и оплачивается, но не удалось сохранить его состояние для восстановления; перед созданием или освобождением другого адреса спросите человека",
				quoteCloud(persist.Name), quoteCloud(persist.FIP.ID),
			)
			return ensureFIPResult{fipID: persist.FIP.ID, persistErr: e, note: msg, localizedErr: msg}
		}
		if persist.Stage == floatingip.PersistAfterRefusal {
			msg := i18n.Tf(
				"floating IP %s creation was refused, and its local recovery receipt could not be cleared",
				"создание floating IP %s отклонено, но не удалось удалить его локальную квитанцию восстановления",
				quoteCloud(persist.Name),
			)
			return ensureFIPResult{persistErr: e, note: msg, localizedErr: msg}
		}
		msg := i18n.Tf(
			"could not save floating IP recovery state before creating %s — no floating IP was created",
			"не удалось сохранить состояние восстановления до создания floating IP %s — новый floating IP не создан",
			quoteCloud(persist.Name),
		)
		return ensureFIPResult{persistErr: e, note: msg, localizedErr: msg}
	}
	if e == nil && f != nil && f.ID != "" {
		postReserveConflict := func(id string) ensureFIPResult {
			if opts.OnFIPConflict != nil {
				if perr := opts.OnFIPConflict(vmID, id, true); perr != nil {
					msg := i18n.Tf(
						"floating IP %s was created and may incur charges, but its attachment to this VM is not confirmed and its conflict state could not be saved (%v). Restore write access to local state and check the address state before retrying.",
						"floating IP %s создан и может оплачиваться, но его привязка к этой ВМ не подтверждена и не удалось сохранить состояние конфликта (%v). Восстановите права записи в локальное состояние и проверьте состояние адреса перед повтором.",
						quoteCloud(id), perr,
					)
					return ensureFIPResult{fipID: id, conflict: true, persistErr: perr, note: msg, localizedErr: msg}
				}
			}
			msg := i18n.Tf(
				"floating IP %s was created, but its attachment to this VM is not confirmed. It may incur charges; its ID is saved. Check the address state before retrying.",
				"floating IP %s создан, но его привязка к этой ВМ не подтверждена. Адрес может оплачиваться; его ID сохранён. Перед повтором проверьте состояние адреса.",
				quoteCloud(id),
			)
			return ensureFIPResult{fipID: id, conflict: true, note: msg, localizedErr: msg}
		}

		res := verifyBinding(f, f.ID, ifaceID, "", "",
			i18n.T("public IP attached (created a new floating IP)", "публичный IP подключён (создан новый floating IP)"), postReserveConflict)
		if !res.verified {
			res.localizedErr = res.note
		}
		// Once the local wait is exhausted, a still-free address is a
		// failed attachment. Only a call deadline allows continuation.
		if res.pendingState == "available" && (wait == nil || wait.until.IsZero()) {
			res.fatalErr = clierrors.New(clierrors.CodeAPIError, res.note, fipUnconfirmedHint(plan.PlanID, vmID, cli))
		}
		return res
	}
	if provision.IsQuotaError(e) {
		if cli {
			return ensureFIPResult{note: i18n.Tf("⚠️ Floating-IP quota exhausted — the VM was created WITHOUT a public IP. Increase the floating-IP quota in the Cloud.ru console, then re-run %s or attach an IP to this VM manually.",
				"⚠️ Исчерпана квота floating IP — ВМ создана БЕЗ внешнего IP. Увеличьте квоту floating IP в консоли Cloud.ru, затем повторите %s или привяжите IP к этой ВМ вручную.", retryCLI)}
		}
		return ensureFIPResult{note: i18n.Tf("⚠️ Floating-IP quota exhausted — the VM was created WITHOUT a public IP. Increase the floating-IP quota in the Cloud.ru console, then run %s or attach an IP to this VM manually.",
			"⚠️ Исчерпана квота floating IP — ВМ создана БЕЗ внешнего IP. Увеличьте квоту floating IP в консоли Cloud.ru, затем повторите %s или привяжите IP к этой ВМ вручную.", i18n.T(retryMCP, retryMCPRU))}
	}

	if lost, ok := floatingip.AsLost(e); ok {
		lostMark.Name, lostMark.Attempt = lost.Name, lost.Attempt
		msg := lostFIPNote(lost.Name, plan.PlanID, vmID, lost.Err, cli)
		return ensureFIPResult{retryable: true, note: msg, localizedErr: msg}
	}
	if provision.IsNameTaken(e) {
		safeName := quoteCloud(name)
		if provision.IsNameConflictBody(e) {
			msg := i18n.Tf(
				"floating IP name %s is already taken (HTTP 409) — run deploy_apply again with the same plan_id to pick a free name",
				"имя floating IP %s уже занято (HTTP 409) — повторите deploy_apply с тем же plan_id, чтобы выбрать свободное имя",
				safeName,
			)
			return ensureFIPResult{note: msg, localizedErr: msg}
		}
		msg := i18n.Tf(
			"could not attach floating IP %s due to an operation conflict (HTTP 409) — run deploy_apply again with the same plan_id",
			"не удалось привязать floating IP %s из-за конфликта операции (HTTP 409) — повторите deploy_apply с тем же plan_id",
			safeName,
		)
		return ensureFIPResult{note: msg, localizedErr: msg}
	}
	// A refusal: no address came of it. Re-running with the same plan adopts
	// the VM with the address it has, or attaches a new one.
	if cli {
		return ensureFIPResult{retryable: true, note: i18n.Tf("could not attach a floating IP (%s) — the VM has no public IP evo could confirm; re-run %s: it adopts the VM and the floating IP already on it, or attaches a new one",
			"не удалось привязать floating IP (%s) — у ВМ нет подтверждённого внешнего IP; повторите %s: команда подхватит ВМ и уже привязанный к ней floating IP либо привяжет новый", clierrors.Reason(e), retryCLI)}
	}
	return ensureFIPResult{retryable: true, note: i18n.Tf("could not attach a floating IP (%s) — the VM has no public IP evo could confirm; run %s: it adopts the VM and the floating IP already on it, or attaches a new one",
		"не удалось привязать floating IP (%s) — у ВМ нет подтверждённого внешнего IP; повторите %s: инструмент подхватит ВМ и уже привязанный к ней floating IP либо привяжет новый", clierrors.Reason(e), i18n.T(retryMCP, retryMCPRU))}
}

// lostFIPNote is the note of an apply whose create of the VM's floating IP
// got no answer: the address may exist and be billed, and no second one
// was requested (ApplyResult.LostFloatingIP names it).
func lostFIPNote(name, planID, vmID string, err error, cli bool) string {
	retryCLI, retryMCP := fipRetryCommands(planID, vmID)
	_, retryMCPRU := fipRetryCommandsRU(planID, vmID)
	if cli {
		return i18n.Tf(
			"the create of floating IP %[1]s got no answer from the cloud (%[2]s): the request may have been accepted, and the address billed. No second address was requested. Check evo vpc fips for the name %[1]s; re-run %[3]s to take that address if the list identifies this request and its address on the VM; otherwise it asks first — whether to reserve another address is the person's to answer",
			"запрос на создание floating IP %[1]s остался без ответа облака (%[2]s): запрос мог быть принят, а адрес — оплачиваться. Второй адрес не запрашивался. Проверьте evo vpc fips по имени %[1]s; повторите %[3]s — команда возьмёт этот адрес, если список подтвердит этот запрос и его привязку к ВМ; иначе сначала спросит человека, резервировать ли другой адрес",
			quoteCloud(name), clierrors.Reason(err), retryCLI)
	}
	return i18n.Tf(
		"the create of floating IP %[1]s got no answer from the cloud (%[2]s): the request may have been accepted, and the address billed. No second address was requested. Check list_floating_ips for the name %[1]s; run %[3]s to take that address if the list identifies this request and its address on the VM; otherwise it asks first — whether to reserve another address is the person's to answer",
		"запрос на создание floating IP %[1]s остался без ответа облака (%[2]s): запрос мог быть принят, а адрес — оплачиваться. Второй адрес не запрашивался. Проверьте list_floating_ips по имени %[1]s; повторите %[3]s — инструмент возьмёт этот адрес, если список подтвердит этот запрос и его привязку к ВМ; иначе сначала спросит человека, резервировать ли другой адрес",
		quoteCloud(name), clierrors.Reason(err), i18n.T(retryMCP, retryMCPRU))
}

// FloatingIPName is the name the plan's VM's floating IP is created by:
// plan.FloatingIPName when the tool set one, else the plan's own.
func FloatingIPName(plan *Plan) string {
	if plan.FloatingIPName != "" {
		return plan.FloatingIPName
	}
	return provision.FitName(plan.VM.Name, "-fip")
}

// joinNotes concatenates non-empty notes with "; ".
func joinNotes(notes ...string) string {
	var parts []string
	for _, n := range notes {
		if n != "" {
			parts = append(parts, n)
		}
	}
	return strings.Join(parts, "; ")
}

// FloatingIPMatch reports whether a floating IP can belong to the target VM
// of deploy_apply: not on a NAT gateway, not self-contradictory, and either
// bound to the target VM or any of its validated interfaces, or still pending
// creation/attachment. When vmID is empty (a new VM not yet created), only a
// pending address can match.
func FloatingIPMatch(vmID string, ifaceIDs ...string) func(provision.FloatingIP) bool {
	validIfaces := nonEmptyIDs(ifaceIDs)
	return func(x provision.FloatingIP) bool {
		if x.OnNATGateway() {
			return false
		}
		if x.Pending() {
			return true
		}
		return floatingip.CardBoundToTargetVM(&x, vmID, validIfaces, false)
	}
}

// AdoptableVM reports whether vm is the plan's own VM to adopt (same rule as
// ApplyWithOptions).
func AdoptableVM(plan *Plan, vm *provision.VM) bool {
	return ownVM(plan, vm)
}

// ownVM reports whether vm, which has the plan's name, is the plan's to
// adopt (D73): the folder's state records it, it was made after the plan
// (a lost answer of its create), or the plan's persisted continuation binding
// proves this folder's evo created that exact VM UUID for this plan.
func ownVM(plan *Plan, vm *provision.VM) bool {
	if plan == nil || vm == nil {
		return false
	}
	if slices.Contains(plan.Owned, vm.ID) || provision.MadeSince(vm, plan.CreatedAt) {
		return true
	}
	return planConfirmsVM(plan, vm)
}

// planConfirmsVM reports whether plan's persisted creation provenance proves
// that this folder's evo created vm for this plan even if local state.json was
// removed. It never matches by name alone: the plan must carry an authoritative
// creation binding for the exact VM UUID and available cloud attributes
// (name, zone, and evo creation description marker) must agree.
func planConfirmsVM(plan *Plan, vm *provision.VM) bool {
	if plan == nil || vm == nil {
		return false
	}
	confirmedVMID, confirmedDesc, ok := plan.ConfirmedCreatedVM()
	if !ok || vm.ID != confirmedVMID {
		return false
	}
	if plan.VM.Name != "" && vm.Name != "" && vm.Name != plan.VM.Name {
		return false
	}
	if z := vm.ZoneID(); z != "" && plan.VM.Zone.ID != "" && z != plan.VM.Zone.ID {
		return false
	}
	wantDesc := strings.TrimSpace(confirmedDesc)
	gotDesc := strings.TrimSpace(vm.CreationDescription)
	if wantDesc != "" {
		if gotDesc != "" && gotDesc != wantDesc {
			return false
		}
	} else if gotDesc != "" && !strings.HasPrefix(gotDesc, "evo-vm-") {
		return false
	}
	return true
}

// ForeignVMError refuses a plan whose VM name another VM has, one the
// folder did not make (D73): its id goes into the answer (existing_id).
type ForeignVMError struct {
	ID, Name, Status string
}

func (e *ForeignVMError) Error() string {
	return i18n.Tf("a VM named %q already exists (%s), and this folder's evo did not create it (its state does not record it); nothing was created",
		"ВМ с именем %q уже есть (%s), и её создал не evo этой папки (в её state её нет); ничего не создано", e.Name, provision.VMIDStatus(e.ID, e.Status))
}

// UnexpectedExistingVMError reports that the caller agreed to create a new VM
// (RequireCreate=true), but a re-read found an adoptable VM with the same name.
// No VM, floating IP, or security group changes were made.
type UnexpectedExistingVMError struct {
	VM *provision.VM
}

func (e *UnexpectedExistingVMError) Error() string {
	id, name := "", ""
	if e != nil && e.VM != nil {
		id, name = e.VM.ID, e.VM.Name
	}
	return i18n.Tf("an existing VM %q (%s) appeared after the create preview; review the updated preview and confirm again",
		"существующая ВМ %q (%s) появилась после превью создания; проверьте обновлённое превью и подтвердите снова", name, quoteCloud(id))
}

// ContinuedVMGoneError refuses a targeted continuation whose expected VM UUID
// is no longer present in the plan's project: nothing new is created.
type ContinuedVMGoneError struct {
	ID string
}

func (e *ContinuedVMGoneError) Error() string {
	return i18n.Tf("the VM this call went on with (%q) is no longer there; no new VM was created",
		"ВМ, которую продолжал вызов (%q), больше нет; новая не создана", e.ID)
}

// ContinuedVMNameMismatchError refuses a targeted continuation when the VM
// under the expected UUID no longer matches the plan's VM name.
type ContinuedVMNameMismatchError struct {
	ID, ActualName, WantName string
}

func (e *ContinuedVMNameMismatchError) Error() string {
	return i18n.Tf("vm_id %q is VM %q, and the call names %q: the step goes on with the VM it was given, under its name",
		"vm_id %q — это ВМ %q, а вызов называет %q: шаг продолжает ту ВМ, что ему дана, под её именем", e.ID, e.ActualName, e.WantName)
}

// FloatingIPApprovalRequiredError stops continuation before calling
// CreateFloatingIP when the approved preview declared creates: [] (relying on
// an existing floating IP), no existing floating IP is attached or recorded
// anymore, and reserving a new billed floating IP requires fresh confirmation.
type FloatingIPApprovalRequiredError struct {
	VMID string
}

func (e *FloatingIPApprovalRequiredError) Error() string {
	return i18n.Tf("reserving a new floating IP for VM %q requires fresh confirmation because the approved preview did not include floating_ip in creates",
		"резервирование нового floating IP для ВМ %q требует нового подтверждения, так как одобренное превью не включало floating_ip в creates", e.VMID)
}

// findVMByID looks up the exact VM UUID in the plan's project.
func findVMByID(ctx context.Context, cloud provision.CloudAPI, projectID, vmID string) (*provision.VM, error) {
	vms, err := cloud.ListVMsInProject(ctx, projectID)
	if err != nil {
		return nil, err
	}
	for _, v := range vms {
		if v != nil && v.ID == vmID {
			return v, nil
		}
	}
	return nil, nil
}

// findVMByName looks the plan's VM up in its project using a strict complete
// list. Malformed live rows (missing ID or name) or multiple live VMs sharing
// the same name return an error so deploy_apply never picks an arbitrary first
// match or creates a duplicate.
func findVMByName(ctx context.Context, cloud provision.CloudAPI, projectID, name string) (*provision.VM, error) {
	vms, err := cloud.ListVMsInProject(pager.InventoryRead(ctx), projectID)
	if err != nil {
		return nil, err
	}
	var match *provision.VM
	seenIDs := make(map[string]bool, len(vms))
	for _, v := range vms {
		if v == nil {
			return nil, errors.New(i18n.T("incomplete VM list: nil entry", "неполный список ВМ: пустая запись"))
		}
		if !v.MatchesProject(projectID) {
			continue
		}
		switch strings.ToUpper(strings.TrimSpace(v.Status)) {
		case "DELETED", "ERASED":
			continue
		}
		cleanID, idOK := projectscope.ValidResourceID(v.ID)
		_, nameOK := projectscope.ValidResourceID(v.Name)
		if !idOK || !nameOK {
			return nil, errors.New(i18n.T("incomplete VM list: a VM row is missing id or name", "неполный список ВМ: у строки ВМ отсутствует id или name"))
		}
		idKey := projectscope.CanonicalResourceIDKey(cleanID)
		if seenIDs[idKey] {
			return nil, errors.New(i18n.Tf("incomplete VM list: duplicate VM id %q in project %s", "неполный список ВМ: дублирующийся id ВМ %q в проекте %s", cleanID, projectID))
		}
		seenIDs[idKey] = true
		if v.Name == name {
			if match != nil {
				return nil, errors.New(i18n.Tf("multiple VMs named %q exist in project %s; cannot uniquely identify the target", "найдено несколько ВМ с именем %q в проекте %s; невозможно однозначно определить цель", name, projectID))
			}
			match = v
		}
	}
	return match, nil
}

func sshString(login, ip string) string {
	if ip == "" {
		return ""
	}
	return fmt.Sprintf("ssh %s@%s", firstNonEmpty(login, "user1"), ip)
}

// generatePassword returns a random password of n chars that is GUARANTEED to
// contain at least one lowercase, one uppercase, one digit, one non-hyphen
// special character and one non-hex lowercase letter. Cloud.ru rejects
// passwords without a digit ("the password must contain at least one number"),
// so a purely random draw is not safe — we seed one char from each class, then
// fill and shuffle. Guaranteeing characters outside [0-9a-fA-F-] also ensures
// no generated password can ever match or be embedded inside a valid UUID.
// Ambiguous characters (0/O/1/l/I) are avoided.
func generatePassword(n int) string {
	if n < 8 {
		n = 8
	}
	const (
		lower            = "abcdefghijkmnpqrstuvwxyz"
		nonHexLower      = "ghijkmnpqrstuvwxyz"
		upper            = "ABCDEFGHJKLMNPQRSTUVWXYZ"
		digits           = "23456789"
		specialNonHyphen = "!@#%_+="
		special          = specialNonHyphen + "-"
	)
	all := lower + upper + digits + special

	pw := make([]byte, 0, n)
	pw = append(pw, pickChar(lower), pickChar(upper), pickChar(digits), pickChar(specialNonHyphen), pickChar(nonHexLower))
	for len(pw) < n {
		pw = append(pw, pickChar(all))
	}
	// Fisher-Yates shuffle so the seeded classes aren't in fixed positions.
	for i := len(pw) - 1; i > 0; i-- {
		j := randIntn(i + 1)
		pw[i], pw[j] = pw[j], pw[i]
	}
	return string(pw)
}

func pickChar(set string) byte {
	return set[randIntn(len(set))]
}

func randIntn(n int) int {
	if n <= 0 {
		return 0
	}
	v, err := rand.Int(rand.Reader, big.NewInt(int64(n)))
	if err != nil {
		return 0
	}
	return int(v.Int64())
}
