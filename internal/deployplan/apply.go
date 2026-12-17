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
	// FloatingIPID is the VM's evo-owned floating IP, kept in the state so
	// destroy releases exactly it.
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
	// CLISurface formats recovery hints using CLI commands instead of MCP tool names.
	CLISurface bool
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

	adoptVM := func(existing *provision.VM, note string) (*ApplyResult, error) {
		if provision.VMFailed(existing.Status) {
			return &ApplyResult{
				VMID:    existing.ID,
				Status:  "error",
				Adopted: true,
				Note:    "a VM with this name already exists in error state; whether to delete it (destroy) before a retry — ask the person",
			}, nil
		}
		// Adopt only the plan's own VM: one with the same name in another
		// zone is someone else's.
		if z := existing.ZoneID(); z != "" && plan.VM.Zone.ID != "" && z != plan.VM.Zone.ID {
			return nil, fmt.Errorf(i18n.T("a VM named %q already exists in another availability zone (%q); nothing was created — choose another name in deploy_plan",
				"ВМ с именем %q уже есть в другой зоне доступности (%q); ничего не создано — выберите другое имя в deploy_plan"), plan.VM.Name, z)
		}
		// The adopted VM goes the way of a new one: waited for while it is
		// still being made, then its floating IP, SSH and the plan's ports.
		// Answering at once would leave a VM still creating without an IP and
		// open ports. A stopped VM does not start by itself: it is reported
		// as it is, with the address it already has — a new floating IP on it
		// would only be billed.
		switch existing.Status {
		case "", "running", "active", "creating", "building", "starting", "pending":
			show.step(i18n.Tf("Adopting VM %s: it already exists…", "Беру ВМ %s: она уже есть…", plan.VM.Name))
			res, err := finishApply(ctx, cloud, plan, existing, start, pollTimeout, opts, until, show, note)
			if res != nil {
				res.Adopted = true
			}
			return res, err
		}
		ip, fipID, obsFIPID, fipExternal := attachedFloatingIP(ctx, cloud, plan, existing.ID, opts.RefreshAuth)
		safeStatus := provision.SafeVMStatus(existing.Status)
		return &ApplyResult{
			VMID:                 existing.ID,
			Status:               safeStatus,
			PublicIP:             ip,
			FloatingIPID:         fipID,
			FloatingIPExternal:   fipExternal,
			ExternalFloatingIPID: obsFIPID,
			SSH:                  sshString(plan.SSH.Login, ip),
			ElapsedSec:           int(clock.Since(start).Seconds()),
			Adopted:              true,
			Note:                 note + "; it is " + strconv.Quote(safeStatus) + ": start it in the Cloud.ru console, then call deploy_apply again; whether to delete it instead (destroy) — ask the person",
		}, nil
	}

	if opts.Adopted != nil {
		if opts.RequireAdoptVMID != "" && opts.Adopted.ID != opts.RequireAdoptVMID {
			return nil, ContinuedVMMissingError(opts.RequireAdoptVMID)
		}
		if opts.RequireCreate && opts.RequireAdoptVMID == "" {
			return nil, &UnexpectedExistingVMError{VM: opts.Adopted}
		}
		note := firstNonEmpty(opts.AdoptNote, "VM already existed — adopted (idempotent), nothing recreated")
		return adoptVM(opts.Adopted, note)
	}

	if opts.RequireAdoptVMID != "" {
		v, err := cloud.GetVM(ctx, opts.RequireAdoptVMID)
		var ce *clierrors.CLIError
		if errors.As(err, &ce) && ce.Code == clierrors.CodeVMNotFound {
			return nil, ContinuedVMMissingError(opts.RequireAdoptVMID)
		}
		if err != nil {
			return nil, err
		}
		if v == nil || v.ID != opts.RequireAdoptVMID {
			return nil, ContinuedVMMissingError(opts.RequireAdoptVMID)
		}
		if plan.VM.Name != "" && v.Name != "" && v.Name != plan.VM.Name {
			return nil, clierrors.New(clierrors.CodeUsage,
				i18n.Tf("vm_id %s is VM %q, and the call names %q: the step goes on with the VM it was given, under its name",
					"vm_id %s — это ВМ %q, а вызов называет %q: шаг продолжает ту ВМ, что ему дана, под её именем",
					quoteCloud(opts.RequireAdoptVMID), v.Name, plan.VM.Name),
				i18n.T("Call the step with next_args as the answer gave them.", "Вызовите шаг с next_args, как их дал ответ."))
		}
		if !ownVM(plan, v) {
			return nil, &ForeignVMError{ID: v.ID, Name: v.Name, Status: v.Status}
		}
		note := firstNonEmpty(opts.AdoptNote, "VM already existed — adopted (idempotent), nothing recreated")
		return adoptVM(v, note)
	}

	// --- Idempotency: adopt an existing VM with the same name ---
	existing, lookErr := findVMByName(ctx, cloud, plan.ProjectID, plan.VM.Name)
	if lookErr != nil {
		// Unknown is not "absent": creating now could make a second
		// billed VM next to one a lost answer already created (QA H5).
		return nil, fmt.Errorf(i18n.T("cannot check whether VM %q already exists (%w); nothing was created — retry deploy_apply", "не удалось проверить, есть ли уже ВМ %q (%w); ничего не создано — повторите deploy_apply"), plan.VM.Name, lookErr)
	}
	if existing != nil && !ownVM(plan, existing) {
		// Someone else's VM with the plan's name: never adopted (D73) — it
		// would get a billed floating IP, the plan's ports and a record
		// that destroy deletes it by.
		return nil, &ForeignVMError{ID: existing.ID, Name: existing.Name, Status: existing.Status}
	}
	if existing != nil {
		if opts.RequireCreate {
			return nil, &UnexpectedExistingVMError{VM: existing}
		}
		return adoptVM(existing, "VM already existed — adopted (idempotent), nothing recreated")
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
	createStart := time.Now()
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
			}, lostCreateFoundError(found.ID, err, req.SecretMetadata)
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

func lostCreateFoundError(vmID string, err error, secret bool) error {
	if !secret {
		return fmt.Errorf(i18n.T("VM %q was created, but the create call failed; it is billed — call deploy_apply again with the same plan_id to finish (the VM is adopted, not recreated), whether to delete it instead (destroy) — ask the person: %w",
			"ВМ %q создана, но запрос создания завершился ошибкой; она оплачивается — повторите deploy_apply с тем же plan_id, чтобы завершить (ВМ будет подхвачена, а не создана заново); удалять ли её (destroy) — спросите человека: %w"), vmID, err)
	}
	code := clierrors.CodeAPIError
	if errors.Is(err, context.Canceled) {
		code = clierrors.ReasonInterrupted
	}
	msg := i18n.Tf("VM %q was created, but the create response was lost; it is billed — call deploy_apply again with the same plan_id to finish (the VM is adopted, not recreated), whether to delete it instead (destroy) — ask the person",
		"ВМ %q создана, но ответ создания потерян; она оплачивается — повторите deploy_apply с тем же plan_id, чтобы завершить (ВМ будет подхвачена, а не создана заново); удалять ли её (destroy) — спросите человека", vmID)
	hint := ""
	if st := provision.HTTPStatus(err); st != 0 {
		hint = fmt.Sprintf("HTTP %d", st)
	}
	return clierrors.New(code, msg, hint)
}

// finishApply waits for the VM to run, then gives it its floating IP, waits
// for SSH and opens the plan's ports — for a VM just created and for one a
// retry adopts. note goes first in the answer's note.
func finishApply(ctx context.Context, cloud provision.CloudAPI, plan *Plan, vm *provision.VM, start time.Time, pollTimeout time.Duration, opts ApplyOptions, until time.Time, show *Progress, note string) (*ApplyResult, error) {
	interval := opts.PollInterval
	refreshAuth := opts.RefreshAuth
	// Cancelled from here on (the MCP client went away or cancelled the
	// call): the VM exists and is billed. The result names it, so the
	// caller can record it in the state, together with an error that says
	// what to do with it.
	interrupted := func(fipRes ensureFIPResult) (*ApplyResult, error) {
		return &ApplyResult{
				VMID: vm.ID, Status: "interrupted", PublicIP: fipRes.ip, FloatingIPID: fipRes.fipID,
				PendingFloatingIPID: fipRes.pendingFIPID, FloatingIPExternal: fipRes.external,
				FloatingIPConflict: fipRes.conflict,
				ElapsedSec:         int(clock.Since(start).Seconds()),
			}, fmt.Errorf("VM %s was created, but deploy_apply was interrupted; it is still running — "+
				"call deploy_apply again with the same plan_id to finish (the VM is adopted, not recreated), "+
				"check it with vm_get; whether to delete it instead (destroy) — ask the person: %w", strconv.Quote(vm.ID), ctx.Err())
	}

	// --- Poll until running ---
	status := "building"
	if vm.Status == "running" || vm.Status == "active" {
		status = "running"
	}
	deadline := time.After(pollTimeout)
	// The budget of the call (D69), when it ends before pollTimeout.
	var budget <-chan time.Time
	if !until.IsZero() {
		budget = time.After(time.Until(until))
	}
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
		select {
		case <-shown:
			show.Wait.Show()
		case <-ctx.Done():
			// The VM exists: say which, or nobody will find it.
			return interrupted(ensureFIPResult{})
		case <-budget:
			// The VM is still being made: its filtered state so far.
			return &ApplyResult{
				VMID: vm.ID, Status: "creating", VMStatus: vmStatus,
				ElapsedSec: int(clock.Since(start).Seconds()),
			}, nil
		case <-deadline:
			return &ApplyResult{
				VMID: vm.ID, Status: "timeout",
				ElapsedSec: int(clock.Since(start).Seconds()),
				Note:       fmt.Sprintf("VM did not reach running within %s; check status later with the status tool", pollTimeout),
			}, nil
		case <-ticker.C:
			cur, e := cloud.GetVM(ctx, vm.ID)
			if e != nil {
				continue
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
				return &ApplyResult{
					VMID: vm.ID, Status: "error",
					ElapsedSec: int(clock.Since(start).Seconds()),
					Note:       "VM entered state " + strconv.Quote(safeStatus) + "; whether to delete it (destroy) and retry — ask the person",
				}, nil
			}
		}
	}

	if show != nil && show.Wait != nil {
		show.Wait.Done()
	}
	show.done(i18n.Tf("VM %s is running", "ВМ %s запущена", plan.VM.Name))

	// --- Floating IP ---
	var lostFIP state.LostFloatingIP
	fipRes := ensureFloatingIP(ctx, cloud, plan, vm.ID, &lostFIP, refreshAuth, opts)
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
		if opts.CLISurface {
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
	if fipRes.fatalErr != nil {
		return &ApplyResult{
			VMID:                 vm.ID,
			Status:               status,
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
	if ctx.Err() != nil {
		// The steps below would only fail on the cancelled context and
		// report a half-done VM as "running".
		r, err := interrupted(fipRes)
		if r != nil {
			r.LostFloatingIP, r.FIPReceipt = lostName, lostFIP
		}
		return r, err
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

	// --- Wait until SSH (port 22) is actually reachable, so the agent's very
	// first ssh attempt succeeds instead of hitting a boot-time timeout (which
	// has been misread as a "security group blocks 22" problem). Bounded so the
	// tool call stays well under the MCP timeout. ---
	sshNote := ""
	if ip != "" {
		show.done(i18n.Tf("Waiting for SSH on %s…", "Жду SSH на %s…", ip))
		sshWait := SSHPortWait
		if !until.IsZero() {
			sshWait = min(sshWait, time.Until(until))
		}
		if open, seen := waitForSSHPort(ctx, ip, sshWait, show); open {
			sshNote = "SSH port 22 is open — connect now with the ssh command above."
			if show != nil && show.OperatorSSH {
				sshNote = "SSH port 22 is open."
			}
		} else if show != nil && show.OperatorSSH {
			sshNote = "SSH port 22 was not confirmed reachable. Ask the server operator to check access."
		} else {
			sshNote = sshUnreachedNote(ip, sshWait, seen)
		}
	}

	// --- Open the product's ports in the security group (auto). Same code
	// as the CLI deploy: the rules created are recorded for destroy. ---
	var ports state.DeploymentRecord
	opened := sgrules.Open(ctx, cloud, plan.ProjectID, plan.Network.SecurityGroupID, plan.Ports, nil, plan.PortsSource, vm.ID, &ports)
	if show != nil && show.Ports != nil {
		show.Ports(opened, &ports)
	}

	return &ApplyResult{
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

// FIPLookupInterval is the pause between the looks for the floating IP a
// cut create may have made (floatingip.Reserve). Tests (here and in the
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

// ensureFloatingIP returns the VM's public IP, its floating IP id and a
// note. The floating IP is evo's own, as in the CLI deploy: one already on
// the VM (a retried deploy_apply adopts the VM with it instead of creating a
// second FIP), the one a plan of an older version named, or a new one. A free
// FIP of the user is never taken over, so destroy never releases the user's
// reserved address.
func quoteCloud(s string) string { return strconv.Quote(s) }

func fipStateReady(st string) bool {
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

func fipStateInProgress(st string) bool {
	switch strings.ToLower(strings.TrimSpace(st)) {
	case "creating", "attaching", "pending", "building", "updating", "provisioning", "deploying":
		return true
	}
	return false
}

// detailFullFIPCard resolves the full cloud floating IP card corresponding to
// an interface's nested floating IP via getFIP (when ID is present) or
// listFIPs.
func detailFullFIPCard(
	in provision.VMInterface,
	vmID string,
	getFIP func(string) (*provision.FloatingIP, error),
	listFIPs func() ([]*provision.FloatingIP, error),
) *provision.FloatingIP {
	if in.FloatingIP == nil {
		return nil
	}
	var full *provision.FloatingIP
	if in.FloatingIP.ID != "" && getFIP != nil {
		if card, err := getFIP(in.FloatingIP.ID); err == nil && card != nil && card.ID == in.FloatingIP.ID {
			full = card
		}
	}
	if full == nil && listFIPs != nil {
		if list, err := listFIPs(); err == nil {
			for _, cand := range list {
				if cand == nil || cand.ID == "" {
					continue
				}
				if in.FloatingIP.ID != "" {
					if cand.ID == in.FloatingIP.ID {
						full = cand
						break
					}
					continue
				}
				if in.FloatingIP.IPAddress != "" && cand.IPAddress == in.FloatingIP.IPAddress && (cand.BoundTo(vmID) || cand.BoundTo(in.ID)) {
					full = cand
					break
				}
			}
		}
	}
	return full
}

// detailCheckNestedFIPs validates that detail matches vmID and verifies every
// nested interface floating IP card whose effective state is omitted against
// its full cloud card via the unified floatingip consistency check before any
// ready/pending/foreign classification or SG mutation.
func detailCheckNestedFIPs(
	detail *provision.VMDetail,
	binding floatingip.VMBindingResult,
	vmID string,
	getFIP func(string) (*provision.FloatingIP, error),
	listFIPs func() ([]*provision.FloatingIP, error),
) error {
	if err := floatingip.ValidateVMDetail(detail, vmID); err != nil {
		return err
	}
	if detail == nil {
		return nil
	}
	for _, in := range detail.Interfaces {
		if in.FloatingIP == nil || in.FloatingIP.EffectiveState() != "" {
			continue
		}
		if full := detailFullFIPCard(in, vmID, getFIP, listFIPs); full != nil && binding.CardSelfContradicts(full, vmID) {
			return floatingip.CardContradictionErr(full, vmID)
		}
	}
	return nil
}

// detailFIPCardReady reports whether an interface's nested floating IP object
// is in a ready attached state. When the nested card omits both state and
// status (EffectiveState() == ""), it requires positive confirmation from the
// full floating IP card via getFIP / listFIPs (matching ID, IP address, VM or
// interface binding, and ready state via fipReadyForApplyBinding) so a
// missing/404, self-contradictory, foreign-bound, mismatched-IP, deleting,
// attaching, or error full card cannot slip through as ready.
func detailFIPCardReady(
	in provision.VMInterface,
	binding floatingip.VMBindingResult,
	vmID string,
	getFIP func(string) (*provision.FloatingIP, error),
	listFIPs func() ([]*provision.FloatingIP, error),
) bool {
	if in.FloatingIP == nil || in.FloatingIP.IPAddress == "" {
		return false
	}
	if st := in.FloatingIP.EffectiveState(); st != "" {
		return fipStateReady(st)
	}
	full := detailFullFIPCard(in, vmID, getFIP, listFIPs)
	if full == nil || full.IPAddress != in.FloatingIP.IPAddress {
		return false
	}
	if binding.CardSelfContradicts(full, vmID) {
		return false
	}
	return fipReadyForApplyBinding(full, in.FloatingIP.ID, vmID, binding)
}

// detailAttachedFIP returns the ready floating IP on detail (matching
// expectedID when non-empty), together with its ID and interface ID.
func detailAttachedFIP(
	detail *provision.VMDetail,
	binding floatingip.VMBindingResult,
	expectedID, vmID string,
	getFIP func(string) (*provision.FloatingIP, error),
	listFIPs func() ([]*provision.FloatingIP, error),
) (ip, id, ifaceID string) {
	if detail == nil || floatingip.ValidateVMDetail(detail, vmID) != nil {
		return "", "", ""
	}
	for _, in := range detail.Interfaces {
		if in.FloatingIP == nil || in.FloatingIP.IPAddress == "" {
			continue
		}
		if expectedID != "" && in.FloatingIP.ID != expectedID {
			continue
		}
		if !detailFIPCardReady(in, binding, vmID, getFIP, listFIPs) {
			continue
		}
		return in.FloatingIP.IPAddress, in.FloatingIP.ID, in.ID
	}
	return "", "", ""
}

// detailPendingFIP returns a non-ready floating IP already listed on detail
// (such as attaching, creating, pending, deleting/ERASING, error_deleting,
// deleted, ERASED, or FAILED), matching expectedID when non-empty, so apply
// keeps its ID and plan instead of issuing a duplicate paid POST. When the
// nested card omits both state and status (EffectiveState() == "") and the full
// floating IP card self-contradicts the VM/interface set, fatalErr is returned
// so callers fail closed with API_ERROR before any SG mutation; when cleanly
// bound to another resource, conflict is true so callers persist
// floating_ip_conflict=true across subsequent 404 reads.
func detailPendingFIP(
	detail *provision.VMDetail,
	binding floatingip.VMBindingResult,
	expectedID, vmID string,
	getFIP func(string) (*provision.FloatingIP, error),
	listFIPs func() ([]*provision.FloatingIP, error),
) (id, ifaceID string, conflict bool, fatalErr error) {
	if err := floatingip.ValidateVMDetail(detail, vmID); err != nil {
		return "", "", false, err
	}
	if detail == nil {
		return "", "", false, nil
	}
	for _, in := range detail.Interfaces {
		if in.FloatingIP == nil || in.FloatingIP.ID == "" {
			continue
		}
		st := in.FloatingIP.EffectiveState()
		if strings.EqualFold(st, "detaching") {
			continue
		}
		if expectedID != "" && in.FloatingIP.ID != expectedID {
			continue
		}
		if st == "" {
			if full := detailFullFIPCard(in, vmID, getFIP, listFIPs); full != nil && binding.CardSelfContradicts(full, vmID) {
				return "", "", false, floatingip.CardContradictionErr(full, vmID)
			}
		}
		if detailFIPCardReady(in, binding, vmID, getFIP, listFIPs) {
			continue
		}
		var conflicted bool
		if st == "" {
			if full := detailFullFIPCard(in, vmID, getFIP, listFIPs); full != nil && fipBoundToOtherBinding(full, vmID, binding) {
				conflicted = true
			}
		}
		return in.FloatingIP.ID, in.ID, conflicted, nil
	}
	return "", "", false, nil
}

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
	if plan.RecordedFIPExplicitForeign && recorded != "" && fipID == recorded {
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
// classifies whether evo owns it.
func attachedFloatingIP(ctx context.Context, cloud provision.CloudAPI, plan *Plan, vmID string, refreshAuth func(context.Context) error) (ip, fipID, observedID string, external bool) {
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
	if err != nil || detail == nil {
		return "", "", "", false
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
	if floatingip.ValidateVMDetail(detail, vmID) != nil {
		return "", "", "", false
	}
	detailBinding := floatingip.ResolveVMBound(detail, vmID, nil)
	if detailCheckNestedFIPs(detail, detailBinding, vmID, getFIP, listFIPs) != nil {
		return "", "", "", false
	}
	attachedIP, attachedID, ifaceID := detailAttachedFIP(detail, detailBinding, "", vmID, getFIP, listFIPs)
	if attachedIP == "" {
		return "", "", "", false
	}
	ownedID, ext := attachedFloatingIPOwnership(plan, vmID, ifaceID, attachedIP, attachedID, getFIP, listFIPs)
	obsID := ""
	if ext {
		obsID = attachedID
	}
	return attachedIP, ownedID, obsID, ext
}

func fipPendingNote() string {
	return i18n.T(
		"floating IP is created, but its public IP address and attachment to the VM are not confirmed yet",
		"floating IP создан, но его публичный адрес и привязка к ВМ ещё не подтверждены",
	)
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
	if f == nil || f.ID == "" || f.IPAddress == "" || f.OnNATGateway() || !fipStateReady(f.EffectiveState()) {
		return false
	}
	if expectedID != "" && projectscope.Canonical(f.ID) != projectscope.Canonical(expectedID) {
		return false
	}
	return binding.CardBoundToTarget(f, vmID)
}

func fipReadyForApply(f *provision.FloatingIP, expectedID, vmID string, ifaceIDs ...string) bool {
	validIfaces := nonEmptyIDs(ifaceIDs)
	return fipReadyForApplyBinding(f, expectedID, vmID, floatingip.VMBindingResult{
		IfaceIDs:          validIfaces,
		IfaceListComplete: len(validIfaces) > 0,
	})
}

type ensureFIPResult struct {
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

// fipBoundToOtherBinding reports whether f is attached to a NAT gateway or to
// a VM / interface other than vmID and the validated interfaces in binding.
func fipBoundToOtherBinding(f *provision.FloatingIP, vmID string, binding floatingip.VMBindingResult) bool {
	return binding.CardBoundToOther(f, vmID)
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

// lostMark records the attempt when its create got no answer.
func ensureFloatingIP(ctx context.Context, cloud provision.CloudAPI, plan *Plan, vmID string, lostMark *state.LostFloatingIP, refreshAuth func(context.Context) error, applyOpts ...ApplyOptions) ensureFIPResult {
	var opts ApplyOptions
	if len(applyOpts) > 0 {
		opts = applyOpts[0]
	}
	if !plan.Network.FloatingIP {
		return ensureFIPResult{}
	}
	retryAuthRead := func(err error) bool {
		if clierrors.Reason(err) != clierrors.CodeAuthExpired || ctx.Err() != nil {
			return false
		}
		if refreshAuth != nil {
			_ = refreshAuth(ctx)
		}
		return true
	}
	getDetail := func() (*provision.VMDetail, error) {
		d, err := cloud.GetVMDetail(ctx, vmID)
		if err != nil && retryAuthRead(err) {
			d, err = cloud.GetVMDetail(ctx, vmID)
		}
		return d, err
	}
	getFIP := func(id string) (*provision.FloatingIP, error) {
		f, err := cloud.GetFloatingIP(ctx, id)
		if err != nil && retryAuthRead(err) {
			f, err = cloud.GetFloatingIP(ctx, id)
		}
		return f, err
	}
	listFIPs := func() ([]*provision.FloatingIP, error) {
		list, err := cloud.ListFloatingIPs(ctx, plan.ProjectID)
		if err != nil && retryAuthRead(err) {
			list, err = cloud.ListFloatingIPs(ctx, plan.ProjectID)
		}
		return list, err
	}

	recordedFIPID := planRecordedFIPIDForVM(plan, vmID)
	pendingFIPID := planPendingFIPIDForVM(plan, vmID)
	expectedReuseID := ""
	if expectsExistingFIP(plan.ExpectedFIPAction) {
		expectedReuseID = plan.ExpectedFIPID
	}

	// Memoize full FIP card and list lookups across ambiguity checks,
	// detailAttachedFIP, detailPendingFIP, and post-detail resolution.
	type cachedCard struct {
		f   *provision.FloatingIP
		err error
	}
	cardCache := map[string]cachedCard{}
	cachedGetFIP := func(id string) (*provision.FloatingIP, error) {
		if c, ok := cardCache[id]; ok {
			return c.f, c.err
		}
		f, gerr := getFIP(id)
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

	detail, err := getDetail()
	if err == nil {
		if verr := floatingip.ValidateVMDetail(detail, vmID); verr != nil {
			return ensureFIPResult{fatalErr: verr, note: verr.Error(), localizedErr: verr.Error()}
		}
	}
	trackedIDs := trackedFIPIDs(plan, recordedFIPID, pendingFIPID)
	var initialBinding floatingip.VMBindingResult
	{
		var boundList []*provision.FloatingIP
		needEarlyList := len(plan.LostFIPs) > 0 || opts.Adopted != nil || opts.RequireAdoptVMID != "" ||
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
		initialBinding = floatingip.ResolveVMBound(detail, vmID, boundList)
		initialBinding.CheckTrackedIDs(trackedIDs...)
		if initialBinding.Ambiguous && !initialBinding.IsSingleTrackedConflict(recordedFIPID, plan.Network.AttachFIPID, pendingFIPID) {
			ambErr := initialBinding.AmbiguousErr(vmID)
			return ensureFIPResult{fatalErr: ambErr, note: ambErr.Error(), localizedErr: ambErr.Error()}
		}
	}
	if err == nil && detail != nil {
		if cerr := detailCheckNestedFIPs(detail, initialBinding, vmID, cachedGetFIP, cachedListFIPs); cerr != nil {
			return ensureFIPResult{fatalErr: cerr, note: cerr.Error(), localizedErr: cerr.Error()}
		}
		switch {
		case recordedFIPID != "":
			if dip, did, ifaceID := detailAttachedFIP(detail, initialBinding, recordedFIPID, vmID, cachedGetFIP, cachedListFIPs); dip != "" {
				ownedID, ext := attachedFloatingIPOwnership(plan, vmID, ifaceID, dip, did, cachedGetFIP, cachedListFIPs)
				return ensureFIPResult{ip: dip, fipID: ownedID, observedFIPID: externalObsID(did, ext), external: ext, note: i18n.T("public IP attached", "публичный IP подключён")}
			}
		case plan.Network.AttachFIPID != "":
			if dip, did, ifaceID := detailAttachedFIP(detail, initialBinding, plan.Network.AttachFIPID, vmID, cachedGetFIP, cachedListFIPs); dip != "" {
				ownedID, ext := attachedFloatingIPOwnership(plan, vmID, ifaceID, dip, did, cachedGetFIP, cachedListFIPs)
				return ensureFIPResult{ip: dip, fipID: ownedID, observedFIPID: externalObsID(did, ext), external: ext, note: i18n.T("public IP attached (existing floating IP)", "публичный IP подключён (существующий floating IP)")}
			}
		case pendingFIPID != "":
			if dip, did, ifaceID := detailAttachedFIP(detail, initialBinding, pendingFIPID, vmID, cachedGetFIP, cachedListFIPs); dip != "" {
				ownedID, ext := attachedFloatingIPOwnership(plan, vmID, ifaceID, dip, did, cachedGetFIP, cachedListFIPs)
				return ensureFIPResult{ip: dip, fipID: ownedID, observedFIPID: externalObsID(did, ext), external: ext, note: i18n.T("public IP attached (existing floating IP)", "публичный IP подключён (существующий floating IP)")}
			}
		case expectedReuseID != "":
			if dip, did, ifaceID := detailAttachedFIP(detail, initialBinding, expectedReuseID, vmID, cachedGetFIP, cachedListFIPs); dip != "" {
				ownedID, ext := attachedFloatingIPOwnership(plan, vmID, ifaceID, dip, did, cachedGetFIP, cachedListFIPs)
				return ensureFIPResult{ip: dip, fipID: ownedID, observedFIPID: externalObsID(did, ext), external: ext, note: i18n.T("public IP attached (existing floating IP)", "публичный IP подключён (существующий floating IP)")}
			}
		default:
			if dip, did, ifaceID := detailAttachedFIP(detail, initialBinding, "", vmID, cachedGetFIP, cachedListFIPs); dip != "" {
				ownedID, ext := attachedFloatingIPOwnership(plan, vmID, ifaceID, dip, did, cachedGetFIP, cachedListFIPs)
				return ensureFIPResult{ip: dip, fipID: ownedID, observedFIPID: externalObsID(did, ext), external: ext, note: i18n.T("public IP attached", "публичный IP подключён")}
			}
		}
		// Keep a floating IP already attaching/creating on this VM pending
		// instead of issuing a second paid POST /floating-ips.
		wantPending := recordedFIPID
		if wantPending == "" {
			wantPending = plan.Network.AttachFIPID
		}
		if wantPending == "" {
			wantPending = pendingFIPID
		}
		if wantPending == "" {
			wantPending = expectedReuseID
		}
		pid, pIface, conflicted, fatalDetailErr := detailPendingFIP(detail, initialBinding, wantPending, vmID, cachedGetFIP, cachedListFIPs)
		if fatalDetailErr != nil {
			return ensureFIPResult{fatalErr: fatalDetailErr, note: fatalDetailErr.Error(), localizedErr: fatalDetailErr.Error()}
		}
		if pid != "" {
			if conflicted {
				return fipConflictResult(plan, vmID, pid, false, opts.OnFIPConflict)
			}
			ownedID, contID, ext := pendingFIPOwnership(plan, vmID, pIface, pid, cachedGetFIP, cachedListFIPs)
			msg := fipPendingNote()
			return ensureFIPResult{fipID: ownedID, pendingFIPID: contID, external: ext, conflict: plan.RecordedFIPConflict, note: msg, localizedErr: msg}
		}
	}
	// Primary validated interface ID used ONLY when attaching or reserving a new
	// floating IP; existing binding checks use the full validated interface set
	// in initialBinding.
	ifaceID := initialBinding.AttachInterfaceID()
	// Plans written by older versions may name a FIP attached at creation.
	// Require confirmed IP and confirmed binding to this VM or its interface,
	// and never promote an unproved attach_fip_id to an evo-owned FloatingIPID.
	if plan.Network.AttachFIPID != "" {
		if f, gerr := cachedGetFIP(plan.Network.AttachFIPID); gerr == nil && f != nil && f.ID == plan.Network.AttachFIPID && initialBinding.CardSelfContradicts(f, vmID) {
			ambErr := floatingip.CardContradictionErr(f, vmID)
			return ensureFIPResult{fatalErr: ambErr, note: ambErr.Error(), localizedErr: ambErr.Error()}
		} else if gerr == nil && fipReadyForApplyBinding(f, plan.Network.AttachFIPID, vmID, initialBinding) {
			ownedID, ext := attachedFloatingIPOwnership(plan, vmID, firstNonEmpty(f.BoundInterfaceID(), ifaceID), f.IPAddress, f.ID, cachedGetFIP, cachedListFIPs)
			return ensureFIPResult{ip: f.IPAddress, fipID: ownedID, observedFIPID: externalObsID(f.ID, ext), external: ext, note: i18n.T("public IP attached (existing floating IP)", "публичный IP подключён (существующий floating IP)")}
		} else if gerr == nil && f != nil && f.ID == plan.Network.AttachFIPID && !f.OnNATGateway() {
			if (plan.ExpectedFIPAction == "attached" || plan.ExpectedFIPAction == "foreign") && f.Available() {
				return fipActionChangedResult()
			}
			ownedID, contID, ext := pendingFIPOwnership(plan, vmID, firstNonEmpty(f.BoundInterfaceID(), ifaceID), f.ID, cachedGetFIP, cachedListFIPs)
			msg := fipPendingNote()
			return ensureFIPResult{fipID: ownedID, pendingFIPID: contID, external: ext, note: msg, localizedErr: msg}
		} else if gerr != nil && !floatingip.ServiceNotFound(gerr) {
			msg := i18n.T(
				"could not confirm the existing floating IP yet — retry deploy_apply with the same plan_id",
				"пока не удалось подтвердить существующий floating IP — повторите deploy_apply с тем же plan_id",
			)
			return ensureFIPResult{pendingFIPID: plan.Network.AttachFIPID, external: true, note: msg, localizedErr: msg}
		} else if expectsExistingFIP(plan.ExpectedFIPAction) {
			return fipActionChangedResult()
		}
	}
	if err != nil || detail == nil || len(detail.Interfaces) == 0 {
		msg := i18n.T(
			"could not read the VM interface yet — retry deploy_apply with the same plan_id once the VM interface is ready",
			"пока не удалось прочитать сетевой интерфейс ВМ — повторите deploy_apply с тем же plan_id, когда интерфейс будет готов",
		)
		if recordedFIPID != "" && plan.RecordedFIPOwned {
			return ensureFIPResult{fipID: recordedFIPID, conflict: plan.RecordedFIPConflict, note: msg, localizedErr: msg}
		}
		if pendingFIPID != "" {
			return ensureFIPResult{pendingFIPID: pendingFIPID, external: true, conflict: plan.RecordedFIPConflict, note: msg, localizedErr: msg}
		}
		if recordedFIPID != "" {
			return ensureFIPResult{pendingFIPID: recordedFIPID, external: true, conflict: plan.RecordedFIPConflict, note: msg, localizedErr: msg}
		}
		return ensureFIPResult{note: msg, localizedErr: msg}
	}

	// Continue an already-recorded FIP resource ID from an earlier attempt
	// whose IP address or attachment was still pending: never issue a second
	// POST /floating-ips while that resource exists, and retain any observed
	// foreign-binding conflict across subsequent 404 reads until explicit
	// reconciliation.
	if recordedFIPID != "" {
		f, gerr := cachedGetFIP(recordedFIPID)
		if gerr == nil && f != nil && f.ID == recordedFIPID {
			if initialBinding.CardSelfContradicts(f, vmID) {
				ambErr := floatingip.CardContradictionErr(f, vmID)
				return ensureFIPResult{fatalErr: ambErr, note: ambErr.Error(), localizedErr: ambErr.Error()}
			}
			if fipReadyForApplyBinding(f, recordedFIPID, vmID, initialBinding) {
				ownedID, ext := attachedFloatingIPOwnership(plan, vmID, firstNonEmpty(f.BoundInterfaceID(), ifaceID), f.IPAddress, f.ID, cachedGetFIP, cachedListFIPs)
				return ensureFIPResult{ip: f.IPAddress, fipID: ownedID, observedFIPID: externalObsID(f.ID, ext), external: ext, note: i18n.T("public IP attached (confirmed existing floating IP)", "публичный IP подключён (подтверждён существующий floating IP)")}
			}
			if fipBoundToOtherBinding(f, vmID, initialBinding) {
				return fipConflictResult(plan, vmID, recordedFIPID, false, opts.OnFIPConflict)
			}
			if (plan.ExpectedFIPAction == "attached" || plan.ExpectedFIPAction == "foreign") && f.Available() {
				return fipActionChangedResult()
			}
			if plan.RecordedFIPOwned && f.IPAddress != "" && f.Available() && ifaceID != "" {
				attachName := f.Name
				if attachName == "" {
					attachName = FloatingIPName(plan)
				}
				if _, aerr := cloud.AttachFloatingIP(ctx, f.ID, plan.ProjectID, ifaceID, attachName); aerr == nil {
					if updated, uerr := getFIP(f.ID); uerr == nil && updated != nil && updated.ID == f.ID {
						if initialBinding.CardSelfContradicts(updated, vmID) {
							ambErr := floatingip.CardContradictionErr(updated, vmID)
							return ensureFIPResult{fatalErr: ambErr, note: ambErr.Error(), localizedErr: ambErr.Error()}
						}
						if fipReadyForApplyBinding(updated, f.ID, vmID, initialBinding) {
							return ensureFIPResult{ip: updated.IPAddress, fipID: updated.ID, note: i18n.T("public IP attached (attached existing floating IP)", "публичный IP подключён (привязан существующий floating IP)")}
						}
					}
					if updatedDetail, derr := getDetail(); derr == nil && updatedDetail != nil {
						if verr := floatingip.ValidateVMDetail(updatedDetail, vmID); verr != nil {
							return ensureFIPResult{fatalErr: verr, note: verr.Error(), localizedErr: verr.Error()}
						}
						updatedBinding := floatingip.ResolveVMBound(updatedDetail, vmID, nil)
						if cerr := detailCheckNestedFIPs(updatedDetail, updatedBinding, vmID, getFIP, listFIPs); cerr != nil {
							return ensureFIPResult{fatalErr: cerr, note: cerr.Error(), localizedErr: cerr.Error()}
						}
						if dip, did, _ := detailAttachedFIP(updatedDetail, updatedBinding, f.ID, vmID, getFIP, listFIPs); dip != "" {
							return ensureFIPResult{ip: dip, fipID: did, note: i18n.T("public IP attached (attached existing floating IP)", "публичный IP подключён (привязан существующий floating IP)")}
						}
					}
				}
			}
			ownedID, contID, ext := pendingFIPOwnership(plan, vmID, firstNonEmpty(f.BoundInterfaceID(), ifaceID), f.ID, getFIP, listFIPs)
			msg := fipPendingNote()
			return ensureFIPResult{fipID: ownedID, pendingFIPID: contID, external: ext, conflict: plan.RecordedFIPConflict, note: msg, localizedErr: msg}
		}
		if !floatingip.ServiceNotFound(gerr) {
			msg := i18n.T(
				"could not confirm the existing floating IP yet — retry deploy_apply with the same plan_id",
				"пока не удалось подтвердить существующий floating IP — повторите deploy_apply с тем же plan_id",
			)
			if plan.RecordedFIPOwned {
				return ensureFIPResult{fipID: recordedFIPID, conflict: plan.RecordedFIPConflict, note: msg, localizedErr: msg}
			}
			return ensureFIPResult{pendingFIPID: recordedFIPID, external: true, conflict: plan.RecordedFIPConflict, note: msg, localizedErr: msg}
		}
		if plan.RecordedFIPConflict {
			return fipConflictResult(plan, vmID, recordedFIPID, true, opts.OnFIPConflict)
		}
		if expectsExistingFIP(plan.ExpectedFIPAction) {
			return fipActionChangedResult()
		}
	}

	// Continue a pending continuation ID (without automatic release rights)
	// or an expected reuse ID chosen at preview (when no lost-FIP receipt is
	// being settled by SettleIn below).
	trackID := pendingFIPID
	if trackID == "" && len(plan.LostFIPs) == 0 {
		trackID = expectedReuseID
	}
	if trackID != "" && trackID != plan.Network.AttachFIPID && trackID != recordedFIPID {
		f, gerr := cachedGetFIP(trackID)
		if gerr == nil && f != nil && f.ID == trackID {
			if initialBinding.CardSelfContradicts(f, vmID) {
				ambErr := floatingip.CardContradictionErr(f, vmID)
				return ensureFIPResult{fatalErr: ambErr, note: ambErr.Error(), localizedErr: ambErr.Error()}
			}
			if fipReadyForApplyBinding(f, trackID, vmID, initialBinding) {
				ownedID, ext := attachedFloatingIPOwnership(plan, vmID, firstNonEmpty(f.BoundInterfaceID(), ifaceID), f.IPAddress, f.ID, cachedGetFIP, cachedListFIPs)
				return ensureFIPResult{ip: f.IPAddress, fipID: ownedID, observedFIPID: externalObsID(f.ID, ext), external: ext, note: i18n.T("public IP attached (confirmed existing floating IP)", "публичный IP подключён (подтверждён существующий floating IP)")}
			}
			if trackID == pendingFIPID && fipBoundToOtherBinding(f, vmID, initialBinding) {
				return fipConflictResult(plan, vmID, pendingFIPID, false, opts.OnFIPConflict)
			}
			if (plan.ExpectedFIPAction == "attached" || plan.ExpectedFIPAction == "foreign") && f.Available() {
				return fipActionChangedResult()
			}
			st := strings.ToLower(f.EffectiveState())
			if !f.OnNATGateway() && (initialBinding.CardBoundToTarget(f, vmID) || fipStateInProgress(st) ||
				(trackID == pendingFIPID && (provision.DeletingState(st) || strings.HasPrefix(st, "error") || st == "deleted" || st == "erased" || st == "failed"))) {
				ownedID, contID, ext := pendingFIPOwnership(plan, vmID, firstNonEmpty(f.BoundInterfaceID(), ifaceID), f.ID, getFIP, listFIPs)
				msg := fipPendingNote()
				return ensureFIPResult{fipID: ownedID, pendingFIPID: contID, external: ext, conflict: plan.RecordedFIPConflict, note: msg, localizedErr: msg}
			}
			if expectsExistingFIP(plan.ExpectedFIPAction) {
				return fipActionChangedResult()
			}
		} else if gerr != nil && !floatingip.ServiceNotFound(gerr) {
			msg := i18n.T(
				"could not confirm the existing floating IP yet — retry deploy_apply with the same plan_id",
				"пока не удалось подтвердить существующий floating IP — повторите deploy_apply с тем же plan_id",
			)
			return ensureFIPResult{pendingFIPID: trackID, external: true, conflict: plan.RecordedFIPConflict, note: msg, localizedErr: msg}
		} else if trackID == pendingFIPID && plan.RecordedFIPConflict {
			return fipConflictResult(plan, vmID, pendingFIPID, true, opts.OnFIPConflict)
		} else if expectsExistingFIP(plan.ExpectedFIPAction) {
			return fipActionChangedResult()
		}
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
				if binding.CardSelfContradicts(anyBound, vmID) {
					ambErr := floatingip.CardContradictionErr(anyBound, vmID)
					return ensureFIPResult{fatalErr: ambErr, note: ambErr.Error(), localizedErr: ambErr.Error()}
				}
				if fipReadyForApplyBinding(anyBound, anyBound.ID, vmID, binding) {
					ownedID, ext := attachedFloatingIPOwnership(plan, vmID, firstNonEmpty(anyBound.BoundInterfaceID(), ifaceID), anyBound.IPAddress, anyBound.ID, cachedGetFIP, cachedListFIPs)
					return ensureFIPResult{ip: anyBound.IPAddress, fipID: ownedID, observedFIPID: externalObsID(anyBound.ID, ext), external: ext, note: i18n.T("public IP attached", "публичный IP подключён")}
				}
				if !strings.EqualFold(anyBound.EffectiveState(), "detaching") {
					ownedID, contID, ext := pendingFIPOwnership(plan, vmID, firstNonEmpty(anyBound.BoundInterfaceID(), ifaceID), anyBound.ID, cachedGetFIP, cachedListFIPs)
					msg := fipPendingNote()
					return ensureFIPResult{fipID: ownedID, pendingFIPID: contID, external: ext, note: msg, localizedErr: msg}
				}
			}
		}
	}
	if x != nil {
		if initialBinding.CardSelfContradicts(x, vmID) {
			ambErr := floatingip.CardContradictionErr(x, vmID)
			return ensureFIPResult{fatalErr: ambErr, note: ambErr.Error(), localizedErr: ambErr.Error()}
		}
		if fipReadyForApplyBinding(x, x.ID, vmID, initialBinding) {
			return ensureFIPResult{ip: x.IPAddress, fipID: x.ID, note: i18n.T("public IP attached (matched the requested floating IP)",
				"публичный IP подключён (подтверждён запрошенный floating IP)")}
		}
		msg := fipPendingNote()
		return ensureFIPResult{fipID: x.ID, note: msg, localizedErr: msg}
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
		if initialBinding.CardSelfContradicts(f, vmID) {
			ambErr := floatingip.CardContradictionErr(f, vmID)
			return ensureFIPResult{fipID: f.ID, fatalErr: ambErr, note: ambErr.Error(), localizedErr: ambErr.Error()}
		}
		if fipReadyForApplyBinding(f, f.ID, vmID, initialBinding) {
			return ensureFIPResult{ip: f.IPAddress, fipID: f.ID, note: i18n.T("public IP attached (created a new floating IP)", "публичный IP подключён (создан новый floating IP)")}
		}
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
		if fipBoundToOtherBinding(f, vmID, initialBinding) {
			return postReserveConflict(f.ID)
		}
		// Some API responses return the created FIP ID before ip_address or
		// attachment is populated on the create response: confirm via a single
		// read of the VM detail or FIP card for this exact FIP ID before
		// keeping the plan for retry.
		if updatedDetail, derr := getDetail(); derr == nil && updatedDetail != nil {
			if verr := floatingip.ValidateVMDetail(updatedDetail, vmID); verr != nil {
				return ensureFIPResult{fipID: f.ID, fatalErr: verr, note: verr.Error(), localizedErr: verr.Error()}
			}
			type cachedCard struct {
				f   *provision.FloatingIP
				err error
			}
			cardCache := map[string]cachedCard{}
			cachedGetFIP := func(id string) (*provision.FloatingIP, error) {
				if c, ok := cardCache[id]; ok {
					return c.f, c.err
				}
				card, gerr := getFIP(id)
				cardCache[id] = cachedCard{f: card, err: gerr}
				return card, gerr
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
			updatedBinding := floatingip.ResolveVMBound(updatedDetail, vmID, nil)
			if cerr := detailCheckNestedFIPs(updatedDetail, updatedBinding, vmID, cachedGetFIP, cachedListFIPs); cerr != nil {
				return ensureFIPResult{fipID: f.ID, fatalErr: cerr, note: cerr.Error(), localizedErr: cerr.Error()}
			}
			if dip, did, _ := detailAttachedFIP(updatedDetail, updatedBinding, f.ID, vmID, cachedGetFIP, cachedListFIPs); dip != "" {
				return ensureFIPResult{ip: dip, fipID: did, note: i18n.T("public IP attached (created a new floating IP)", "публичный IP подключён (создан новый floating IP)")}
			}
			pid, _, conflicted, fatalDetailErr := detailPendingFIP(updatedDetail, updatedBinding, f.ID, vmID, cachedGetFIP, cachedListFIPs)
			if fatalDetailErr != nil {
				return ensureFIPResult{fipID: f.ID, fatalErr: fatalDetailErr, note: fatalDetailErr.Error(), localizedErr: fatalDetailErr.Error()}
			}
			if pid != "" && conflicted {
				return postReserveConflict(f.ID)
			}
		}
		if updated, uerr := getFIP(f.ID); uerr == nil && updated != nil && updated.ID == f.ID {
			if initialBinding.CardSelfContradicts(updated, vmID) {
				ambErr := floatingip.CardContradictionErr(updated, vmID)
				return ensureFIPResult{fipID: f.ID, fatalErr: ambErr, note: ambErr.Error(), localizedErr: ambErr.Error()}
			}
			if fipReadyForApplyBinding(updated, f.ID, vmID, initialBinding) {
				return ensureFIPResult{ip: updated.IPAddress, fipID: updated.ID, note: i18n.T("public IP attached (created a new floating IP)", "публичный IP подключён (создан новый floating IP)")}
			}
			if fipBoundToOtherBinding(updated, vmID, initialBinding) {
				return postReserveConflict(f.ID)
			}
		}
		msg := fipPendingNote()
		return ensureFIPResult{fipID: f.ID, note: msg, localizedErr: msg}
	}
	if provision.IsQuotaError(e) {
		msg := i18n.T(
			"⚠️ Floating-IP quota exhausted — the VM was created WITHOUT a public IP. Increase the floating-IP quota in the Cloud.ru console, then attach an IP to this VM manually.",
			"квота floating IP исчерпана — ВМ создана без публичного IP. Увеличьте квоту floating IP в консоли Cloud.ru, затем повторите deploy_apply с тем же plan_id.",
		)
		return ensureFIPResult{note: msg, localizedErr: msg}
	}
	if lost, ok := floatingip.AsLost(e); ok {
		lostMark.Name, lostMark.Attempt = lost.Name, lost.Attempt
		return ensureFIPResult{note: lostFIPNote(lost.Name, lost.Err), localizedErr: lostFIPNoteLocalized(lost.Name, lost.Err)}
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
	// A refusal: no address came of it. deploy_apply again adopts the VM
	// with the address it has, or attaches a new one.
	msg := i18n.Tf(
		"could not attach a floating IP (%s) — the VM has no public IP evo could confirm; run deploy_apply again with the same plan: it adopts the VM and the floating IP already on it, or attaches a new one",
		"не удалось привязать floating IP (%s) — публичный IP ВМ не подтверждён; повторите deploy_apply с тем же plan_id: команда продолжит эту ВМ и подхватит её адрес или создаст новый",
		clierrors.Reason(e),
	)
	return ensureFIPResult{note: msg, localizedErr: msg}
}

// lostFIPNote is the note of an apply whose create of the VM's floating IP
// got no answer: the address may exist and be billed, and no second one
// was requested (ApplyResult.LostFloatingIP names it).
func lostFIPNote(name string, err error) string {
	safeName := quoteCloud(name)
	return "the create of floating IP " + safeName + " got no answer from the cloud (" + quoteCloud(err.Error()) + "): the request may have been accepted, and the address billed. No second address was requested. Check list_floating_ips for the name " + safeName +
		"; deploy_apply again with the same plan takes that address if the list identifies this request and its address on the VM; otherwise it asks first — whether to reserve another address is the person's to answer"
}

func lostFIPNoteLocalized(name string, err error) string {
	safeName := quoteCloud(name)
	return i18n.Tf(
		"the create of floating IP %s got no answer from the cloud (%s): the request may have been accepted, and the address billed. No second address was requested. Check list_floating_ips for the name %[1]s; deploy_apply again with the same plan takes that address if the list identifies this request and its address on the VM; otherwise it asks first — whether to reserve another address is the person's to answer",
		"создание floating IP %s не получило ответа облака (%s): запрос мог быть принят, а адрес — тарифицироваться. Второй адрес не запрашивался. Проверьте список floating IP по имени %[1]s; повтор deploy_apply с тем же plan_id подхватит этот адрес, если список подтвердит запрос и привязку к ВМ, иначе сначала запросит подтверждение",
		safeName, clierrors.Reason(err),
	)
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
// adopt (D73): the folder's state records it, or it was made after the
// plan — the VM of a create of this plan whose answer was lost.
func ownVM(plan *Plan, vm *provision.VM) bool {
	return slices.Contains(plan.Owned, vm.ID) || provision.MadeSince(vm, plan.CreatedAt)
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

// findVMByName looks the plan's VM up in its project. GET /vms without a
// project_id returns no VMs (.github/review-context/cloudru-api.md), so the
// adoption that a retry of deploy_apply promises never happened and the
// retry created a second VM (QA H5).
func findVMByName(ctx context.Context, cloud provision.CloudAPI, projectID, name string) (*provision.VM, error) {
	vms, err := cloud.ListVMsInProject(ctx, projectID)
	if err != nil {
		return nil, err
	}
	for _, v := range vms {
		if v.Name == name {
			return v, nil
		}
	}
	return nil, nil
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
