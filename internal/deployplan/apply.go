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
	// FloatingIPID is the VM's floating IP, kept in the state so destroy
	// releases exactly it (QA r3 R2).
	FloatingIPID string `json:"floating_ip_id,omitempty"`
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
	// PollInterval overrides the VM polling interval when positive (defaults to pollInterval).
	PollInterval time.Duration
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
		// zone is someone else's (QA r3 R8).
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
		// Answering at once left a VM still creating without an IP and
		// open ports (release QA, B-lifecycle 3). A stopped VM does not
		// start by itself: it is reported as it is, with the address it
		// already has — a new floating IP on it would only be billed.
		switch existing.Status {
		case "", "running", "active", "creating", "building", "starting", "pending":
			show.step(i18n.Tf("Adopting VM %s: it already exists…", "Беру ВМ %s: она уже есть…", plan.VM.Name))
			res, err := finishApply(ctx, cloud, plan, existing, start, pollTimeout, opts.PollInterval, until, show, note, opts.CLI)
			if res != nil {
				res.Adopted = true
			}
			return res, err
		}
		var ip, fipID string
		if plan.Network.FloatingIP {
			expectedFIPID := firstNonEmpty(plan.RecordedFIPID, plan.Network.AttachFIPID)
			ip, fipID = attachedFloatingIP(ctx, cloud, existing.ID, expectedFIPID)
		} else if plan.RecordedFIPID != "" {
			fipID = plan.RecordedFIPID
		}
		safeStatus := provision.SafeVMStatus(existing.Status)
		stoppedNote := i18n.Tf("%s; it is %s: start it in the Cloud.ru console, then call deploy_apply again; whether to delete it instead (destroy) — ask the person", "%s; её состояние — %s: запустите её в консоли Cloud.ru, затем повторите evo deploy apply; удалять ли её вместо этого — спросите человека", note, strconv.Quote(safeStatus))
		if opts.CLI {
			stoppedNote = i18n.Tf("%s; it is %s: start it in the Cloud.ru console, then re-run evo deploy apply; whether to delete it instead — ask the person", "%s; её состояние — %s: запустите её в консоли Cloud.ru, затем повторите evo deploy apply; удалять ли её вместо этого — спросите человека", note, strconv.Quote(safeStatus))
		}
		return &ApplyResult{
			VMID:         existing.ID,
			Status:       safeStatus,
			PublicIP:     ip,
			FloatingIPID: fipID,
			SSH:          sshString(plan.SSH.Login, ip),
			ElapsedSec:   int(clock.Since(start).Seconds()),
			Adopted:      true,
			Note:         stoppedNote,
		}, nil
	}

	if opts.Adopted != nil {
		if opts.ContinuedVMID != "" && opts.Adopted.ID != opts.ContinuedVMID {
			return nil, &ContinuedVMGoneError{ID: opts.ContinuedVMID}
		}
		note := firstNonEmpty(opts.AdoptNote, i18n.T("VM already existed — adopted (idempotent), nothing recreated", "ВМ уже существовала — подхвачена без повторного создания"))
		return adoptVM(opts.Adopted, note)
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
		// the VM by that name is another one (release audit, L-01).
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
	return finishApply(ctx, cloud, plan, vm, start, pollTimeout, opts.PollInterval, until, show, "", opts.CLI)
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
func finishApply(ctx context.Context, cloud provision.CloudAPI, plan *Plan, vm *provision.VM, start time.Time, pollTimeout, interval time.Duration, until time.Time, show *Progress, note string, cliFlag ...bool) (*ApplyResult, error) {
	cli := len(cliFlag) > 0 && cliFlag[0]
	// Cancelled from here on (the MCP client went away or cancelled the
	// call): the VM exists and is billed. The result names it, so the
	// caller can record it in the state, together with an error that says
	// what to do with it.
	interrupted := func(ip, fipID string, fipConfirmed bool) (*ApplyResult, error) {
		res := &ApplyResult{
			VMID: vm.ID, Status: "interrupted", PublicIP: ip, FloatingIPID: fipID,
			FIPConfirmed: fipConfirmed,
			ElapsedSec:   int(clock.Since(start).Seconds()),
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
			return interrupted("", "", false)
		case <-budget:
			// The VM is still being made: its filtered state so far.
			return &ApplyResult{
				VMID: vm.ID, Status: "creating", VMStatus: vmStatus,
				ElapsedSec: int(clock.Since(start).Seconds()),
			}, nil
		case <-deadline:
			timeoutNote := i18n.Tf("VM did not reach running within %s; check status later with the status tool", "ВМ не перешла в состояние running за %s; проверьте состояние позже командой evo status", pollTimeout)
			if cli {
				timeoutNote = i18n.Tf("VM did not reach running within %s; check status later with evo status", "ВМ не перешла в состояние running за %s; проверьте состояние позже командой evo status", pollTimeout)
			}
			return &ApplyResult{
				VMID: vm.ID, Status: "timeout",
				ElapsedSec: int(clock.Since(start).Seconds()),
				Note:       timeoutNote,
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
		return interrupted("", "", false)
	}

	// --- Floating IP ---
	var lostFIP state.LostFloatingIP
	fip := ensureFloatingIP(ctx, cloud, plan, vm.ID, &lostFIP, cli)
	ip, fipID, fipNote := fip.ip, fip.id, fip.note
	var lostName string
	if lostFIP.ID == "" {
		lostName = lostFIP.Name
	}
	if ctx.Err() != nil {
		// The steps below would only fail on the cancelled context and
		// report a half-done VM as "running".
		pubIP := ""
		if fip.verified {
			pubIP = ip
		}
		r, err := interrupted(pubIP, fipID, fip.verified)
		if r != nil {
			r.LostFloatingIP, r.FIPReceipt = lostName, lostFIP
		}
		return r, err
	}
	if fip.err != nil {
		var needApproval *FloatingIPApprovalRequiredError
		if errors.As(fip.err, &needApproval) {
			return nil, fip.err
		}
		return &ApplyResult{
			VMID:           vm.ID,
			Status:         "partial",
			FloatingIPID:   fipID,
			LostFloatingIP: lostName,
			FIPReceipt:     lostFIP,
			ElapsedSec:     int(clock.Since(start).Seconds()),
			Note:           joinNotes(note, fipNote),
		}, fip.err
	}
	if fip.verified && ip != "" {
		if normIP, ok := confirmedFIPAddress(ip); ok {
			ip = normIP
			show.done(i18n.Tf("Public IP %s", "Публичный IP %s", ip))
		} else {
			fip.verified = false
			ip = ""
		}
	}

	// --- Wait until SSH (port 22) is actually reachable, so the agent's very
	// first ssh attempt succeeds instead of hitting a boot-time timeout (which
	// has been misread as a "security group blocks 22" problem). Bounded so the
	// tool call stays well under the MCP timeout. ---
	sshNote := ""
	if fip.verified && ip != "" {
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
	opened := sgrules.Open(ctx, cloud, plan.ProjectID, plan.Network.SecurityGroupID, plan.Ports, nil, plan.PortsSource, vm.ID, &ports)
	if show != nil && show.Ports != nil {
		show.Ports(opened, &ports)
	}

	publicIP := ""
	if fip.verified {
		publicIP = ip
	}
	return &ApplyResult{
		VMID:           vm.ID,
		Status:         status,
		PublicIP:       publicIP,
		FloatingIPID:   fipID,
		LostFloatingIP: lostName,
		FIPReceipt:     lostFIP,
		FIPConfirmed:   fip.verified,
		SSH:            sshString(plan.SSH.Login, publicIP),
		ElapsedSec:     int(clock.Since(start).Seconds()),
		Note:           joinNotes(note, fipNote, sshNote, opened.Note()),
		Ports:          ports,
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
// the VM (a retried deploy_apply adopts the VM with it — a second FIP used
// to be created, QA r3 R2), the one a plan of an older version named, or a
// new one. A free FIP of the user is never taken over: destroy releases the
// deployment's FIP, and it used to release the user's reserved address with
// it (QA r3 R9).
// attachedFloatingIP returns the floating IP already on a stopped VM's primary
// interface, checked against any expectedFIPID and interface consistency rules.
// On conflict or mismatch with expectedFIPID, it preserves expectedFIPID and
// returns no public IP so state is never overwritten with an unverified address.
func attachedFloatingIP(ctx context.Context, cloud provision.CloudAPI, vmID, expectedFIPID string) (ip, id string) {
	detail, err := cloud.GetVMDetail(ctx, vmID)
	if err != nil || detail == nil {
		return "", expectedFIPID
	}
	if detail.ID != "" && detail.ID != vmID {
		return "", expectedFIPID
	}
	if detail.ConflictingFloatingIPInterface() != nil {
		return "", expectedFIPID
	}
	if detail.PrimaryInterfaceCount() > 1 {
		return "", expectedFIPID
	}
	primary := detail.ExplicitPrimaryInterface()
	if primary == nil || strings.TrimSpace(primary.ID) == "" {
		return "", expectedFIPID
	}
	if primary.FloatingIP == nil && strings.TrimSpace(primary.FloatingIPID) == "" {
		return "", expectedFIPID
	}
	gotID := primary.ResolvedFloatingIPID()
	if gotID == "" {
		return "", expectedFIPID
	}
	if expectedFIPID != "" && !provision.SameFloatingIPID(gotID, expectedFIPID) {
		return "", expectedFIPID
	}
	if primary.FloatingIP != nil {
		if st := strings.TrimSpace(primary.FloatingIP.State); st == "detaching" || st == "deleting" || st == "available" || strings.HasPrefix(st, "error") {
			return "", expectedFIPID
		}
		if ip, ok := confirmedFIPAddress(primary.FloatingIP.IPAddress); ok {
			return ip, firstNonEmpty(expectedFIPID, gotID)
		}
	}
	return "", firstNonEmpty(expectedFIPID, gotID)
}

type fipOutcome struct {
	ip       string
	id       string
	note     string
	verified bool
	err      error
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

func verifyFIPCard(f *provision.FloatingIP, expectedID, expectedIP, vmID, ifaceID, ifaceIP, ifaceState, planID string, cli bool, okNote string) fipOutcome {
	if f == nil {
		return fipOutcome{
			id: expectedID,
			err: clierrors.New(clierrors.CodeAPIError,
				i18n.Tf("floating IP %s attachment to VM %s was not confirmed",
					"привязка floating IP %s к ВМ %s не подтверждена", strconv.Quote(expectedID), strconv.Quote(vmID)),
				fipUnconfirmedHint(planID, vmID, cli)),
		}
	}
	if expectedID != "" && !provision.SameFloatingIPID(f.ID, expectedID) {
		return fipOutcome{
			id: expectedID,
			err: clierrors.New(clierrors.CodeAPIError,
				i18n.Tf("floating IP response returned ID %s instead of %s for VM %s",
					"ответ облака по floating IP вернул ID %s вместо %s для ВМ %s",
					strconv.Quote(f.ID), strconv.Quote(expectedID), strconv.Quote(vmID)),
				fipUnconfirmedHint(planID, vmID, cli)),
		}
	}
	fipID := firstNonEmpty(expectedID, f.ID)
	if f.BoundElsewhere(vmID, ifaceID) {
		return fipOutcome{
			id: fipID,
			err: clierrors.New(clierrors.CodeAPIError,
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
			return fipOutcome{
				id: fipID,
				err: clierrors.New(clierrors.CodeAPIError,
					i18n.Tf("floating IP %[1]s reports public IP %[2]s instead of recorded %[3]s for VM %[4]s",
						"floating IP %[1]s сообщает публичный IP %[2]s вместо записанного %[3]s для ВМ %[4]s",
						strconv.Quote(fipID), strconv.Quote(rawFIPAddr), strconv.Quote(expectedIPNorm), strconv.Quote(vmID)),
					fipUnconfirmedHint(planID, vmID, cli)),
			}
		}
		if ifaceIPNorm != "" && ifaceIPNorm != expectedIPNorm {
			return fipOutcome{
				id: fipID,
				err: clierrors.New(clierrors.CodeAPIError,
					i18n.Tf("VM %[1]s interface %[2]s reports public IP %[3]s instead of recorded %[4]s",
						"интерфейс %[2]s ВМ %[1]s сообщает публичный IP %[3]s вместо записанного %[4]s",
						strconv.Quote(vmID), strconv.Quote(ifaceID), strconv.Quote(ifaceIPNorm), strconv.Quote(expectedIPNorm)),
					fipUnconfirmedHint(planID, vmID, cli)),
			}
		}
	}
	if ifaceIPNorm != "" && rawFIPAddr != "" && rawFIPAddr != ifaceIPNorm {
		return fipOutcome{
			id: fipID,
			err: clierrors.New(clierrors.CodeAPIError,
				i18n.Tf("floating IP %s returned IP %s which disagrees with VM interface IP %s",
					"floating IP %s вернул адрес %s, который не совпадает с адресом интерфейса ВМ %s",
					strconv.Quote(fipID), strconv.Quote(rawFIPAddr), strconv.Quote(ifaceIPNorm)),
				fipUnconfirmedHint(planID, vmID, cli)),
		}
	}
	ifaceState = strings.TrimSpace(ifaceState)
	if ifaceState == "detaching" || ifaceState == "deleting" || ifaceState == "available" || ifaceState == "down" || strings.HasPrefix(ifaceState, "error") {
		return fipOutcome{
			id: fipID,
			err: clierrors.New(clierrors.CodeAPIError,
				i18n.Tf("floating IP %[1]s on VM %[2]s interface %[3]s is in state %[4]s",
					"floating IP %[1]s на интерфейсе %[3]s ВМ %[2]s находится в состоянии %[4]s",
					fipDisplayLabel(fipID, f.IPAddress), strconv.Quote(vmID), strconv.Quote(ifaceID), strconv.Quote(ifaceState)),
				fipUnconfirmedHint(planID, vmID, cli)),
		}
	}
	st := f.EffectiveState()
	if st == "detaching" || st == "deleting" || strings.HasPrefix(st, "error") {
		return fipOutcome{
			id: fipID,
			err: clierrors.New(clierrors.CodeAPIError,
				i18n.Tf("floating IP %s attachment to VM %s was not confirmed (state %s)",
					"привязка floating IP %s к ВМ %s не подтверждена (состояние %s)",
					fipDisplayLabel(fipID, f.IPAddress), strconv.Quote(vmID), strconv.Quote(st)),
				fipUnconfirmedHint(planID, vmID, cli)),
		}
	}
	if st == "creating" || st == "attaching" {
		return fipOutcome{
			id:       fipID,
			verified: false,
			note:     fipPendingNote(fipID, st, planID, vmID, cli),
		}
	}
	if ifaceState == "creating" || ifaceState == "attaching" {
		return fipOutcome{
			id:       fipID,
			verified: false,
			note:     fipPendingNote(fipID, ifaceState, planID, vmID, cli),
		}
	}
	if validIP, ok := confirmedFIPAddress(f.IPAddress); ok && f.ConfirmedOnVM(fipID, vmID, ifaceID) && (ifaceState == "" || ifaceState == "in_use" || ifaceState == "active") {
		if expectedIPNorm != "" && validIP != expectedIPNorm {
			return fipOutcome{
				id: fipID,
				err: clierrors.New(clierrors.CodeAPIError,
					i18n.Tf("floating IP %[1]s reports public IP %[2]s instead of recorded %[3]s for VM %[4]s",
						"floating IP %[1]s сообщает публичный IP %[2]s вместо записанного %[3]s для ВМ %[4]s",
						strconv.Quote(fipID), strconv.Quote(validIP), strconv.Quote(expectedIPNorm), strconv.Quote(vmID)),
					fipUnconfirmedHint(planID, vmID, cli)),
			}
		}
		return fipOutcome{
			ip:       validIP,
			id:       fipID,
			verified: true,
			note:     okNote,
		}
	}
	return fipOutcome{
		id: fipID,
		err: clierrors.New(clierrors.CodeAPIError,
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

// lostMark records the attempt when its create got no answer.
func ensureFloatingIP(ctx context.Context, cloud provision.CloudAPI, plan *Plan, vmID string, lostMark *state.LostFloatingIP, cliFlag ...bool) fipOutcome {
	cli := len(cliFlag) > 0 && cliFlag[0]
	retryCLI, retryMCP := fipRetryCommands(plan.PlanID, vmID)
	_, retryMCPRU := fipRetryCommandsRU(plan.PlanID, vmID)

	expectedFIPID := ""
	if plan.Network.FloatingIP {
		expectedFIPID = firstNonEmpty(plan.RecordedFIPID, plan.Network.AttachFIPID)
	}
	detail, err := cloud.GetVMDetail(ctx, vmID)
	if err != nil {
		return fipOutcome{
			id: expectedFIPID,
			err: clierrors.Wrap(clierrors.CodeAPIError,
				i18n.Tf("could not confirm primary interface of VM %s",
					"не удалось подтвердить основной интерфейс ВМ %s", strconv.Quote(vmID)),
				primaryUnconfirmedHint(plan.PlanID, vmID, cli), err),
		}
	}
	if detail != nil && strings.TrimSpace(detail.ID) != "" && strings.TrimSpace(detail.ID) != vmID {
		hint := primaryUnconfirmedHint(plan.PlanID, vmID, cli)
		if plan.Network.FloatingIP {
			hint = fipUnconfirmedHint(plan.PlanID, vmID, cli)
		}
		return fipOutcome{
			id: expectedFIPID,
			err: clierrors.New(clierrors.CodeAPIError,
				i18n.Tf("VM detail response returned ID %s instead of %s",
					"ответ карточки ВМ вернул ID %s вместо %s",
					strconv.Quote(detail.ID), strconv.Quote(vmID)),
				hint),
		}
	}
	if detail == nil || len(detail.Interfaces) == 0 {
		return fipOutcome{
			id:  expectedFIPID,
			err: noPrimaryInterfaceError(vmID, expectedFIPID, plan.PlanID, cli),
		}
	}
	if detail.PrimaryInterfaceCount() > 1 {
		return fipOutcome{
			id:  expectedFIPID,
			err: noPrimaryInterfaceError(vmID, expectedFIPID, plan.PlanID, cli),
		}
	}
	primaryIface := detail.ExplicitPrimaryInterface()
	if primaryIface == nil || strings.TrimSpace(primaryIface.ID) == "" {
		return fipOutcome{
			id:  expectedFIPID,
			err: noPrimaryInterfaceError(vmID, expectedFIPID, plan.PlanID, cli),
		}
	}
	ifaceID := primaryIface.ID

	if !plan.Network.FloatingIP {
		return fipOutcome{verified: true}
	}

	if conflict := detail.ConflictingFloatingIPInterface(); conflict != nil {
		return fipOutcome{
			id: expectedFIPID,
			err: clierrors.New(clierrors.CodeAPIError,
				i18n.Tf("VM %[1]s interface %[2]s reports conflicting floating IP IDs %[3]s and %[4]s",
					"интерфейс %[2]s ВМ %[1]s содержит противоречивые ID floating IP %[3]s и %[4]s",
					strconv.Quote(vmID), strconv.Quote(conflict.InterfaceID), strconv.Quote(conflict.FlatID), strconv.Quote(conflict.NestedID)),
				fipUnconfirmedHint(plan.PlanID, vmID, cli)),
		}
	}

	if misIfaceID, gotID, missingID := detail.PrimaryFloatingIPMismatch(expectedFIPID, false); missingID {
		return fipOutcome{
			id: expectedFIPID,
			err: clierrors.New(clierrors.CodeAPIError,
				i18n.Tf("floating IP on VM %[1]s interface %[2]s has no ID",
					"у floating IP на интерфейсе %[2]s ВМ %[1]s отсутствует ID",
					strconv.Quote(vmID), strconv.Quote(misIfaceID)),
				fipUnconfirmedHint(plan.PlanID, vmID, cli)),
		}
	} else if gotID != "" {
		return fipOutcome{
			id: expectedFIPID,
			err: clierrors.New(clierrors.CodeAPIError,
				i18n.Tf("VM %[1]s interface %[2]s has floating IP %[3]s instead of expected %[4]s",
					"на интерфейсе %[2]s ВМ %[1]s обнаружен floating IP %[3]s вместо ожидаемого %[4]s",
					strconv.Quote(vmID), strconv.Quote(misIfaceID), strconv.Quote(gotID), strconv.Quote(expectedFIPID)),
				fipUnconfirmedHint(plan.PlanID, vmID, cli)),
		}
	}

	if primaryIface.FloatingIP != nil || strings.TrimSpace(primaryIface.FloatingIPID) != "" {
		gotID := primaryIface.ResolvedFloatingIPID()
		ifaceIP := ""
		ifaceState := ""
		if primaryIface.FloatingIP != nil {
			ifaceIP = primaryIface.FloatingIP.IPAddress
			ifaceState = primaryIface.FloatingIP.State
		}
		card, gerr := cloud.GetFloatingIP(ctx, gotID)
		if gerr != nil {
			return fipOutcome{
				id: firstNonEmpty(expectedFIPID, gotID),
				err: clierrors.Wrap(clierrors.CodeAPIError,
					i18n.Tf("could not confirm floating IP %s attachment to VM %s",
						"не удалось подтвердить привязку floating IP %s к ВМ %s", strconv.Quote(gotID), strconv.Quote(vmID)),
					fipUnconfirmedHint(plan.PlanID, vmID, cli), gerr),
			}
		}
		return verifyFIPCard(card, firstNonEmpty(expectedFIPID, gotID), plan.RecordedVMIP, vmID, ifaceID, ifaceIP, ifaceState, plan.PlanID, cli,
			i18n.T("public IP attached", "публичный IP подключён"))
	}

	// Reuse a floating IP already recorded for this plan's VM (e.g. discovered
	// while attaching on an earlier retry) or named by an older plan.
	if expectedFIPID != "" {
		card, gerr := cloud.GetFloatingIP(ctx, expectedFIPID)
		if gerr != nil {
			return fipOutcome{
				id: expectedFIPID,
				err: clierrors.Wrap(clierrors.CodeAPIError,
					i18n.Tf("could not confirm floating IP %s attachment to VM %s",
						"не удалось подтвердить привязку floating IP %s к ВМ %s", strconv.Quote(expectedFIPID), strconv.Quote(vmID)),
					fipUnconfirmedHint(plan.PlanID, vmID, cli), gerr),
			}
		}
		return verifyFIPCard(card, expectedFIPID, plan.RecordedVMIP, vmID, ifaceID, "", "", plan.PlanID, cli,
			i18n.T("public IP attached (existing floating IP)", "публичный IP подключён (существующий floating IP)"))
	}

	name := FloatingIPName(plan)
	// This VM's address only: bound to it or to its interface (the list may
	// name only one), or still being created or attached — the create named
	// the interface. A free one of the name is an orphan of an earlier VM,
	// not this VM's public IP (Cursor 1.2.3, A3).
	own := func(x provision.FloatingIP) bool {
		return x.OwnerRefsConsistentWithVM(vmID) && (x.BoundTo(vmID) || x.BoundTo(ifaceID) || x.Pending())
	}
	// One an earlier apply asked for with no answer, listed now, is taken:
	// not a second create (D107; «Риск», conclusion 180, У2).
	var x *provision.FloatingIP
	if len(plan.LostFIPs) != 0 {
		sf := &state.File{LostFloatingIPs: append([]state.LostFloatingIP(nil), plan.LostFIPs...)}
		x, err = floatingip.Settle(ctx, cloud, sf, plan.ProjectID, plan.VM.Name, vmID, own)
		if err != nil {
			return fipOutcome{note: err.Error()}
		}
		if x != nil {
			*lostMark = state.LostFloatingIP{Name: x.Name, Attempt: x.Description, ID: x.ID}
		}
	} else {
		x = floatingip.Find(ctx, cloud, plan.ProjectID, provision.FitName(plan.VM.Name, "-fip"), func(f provision.FloatingIP) bool {
			return f.OwnerRefsConsistentWithVM(vmID) && (f.BoundTo(vmID) || f.BoundTo(ifaceID))
		})
	}
	if x != nil {
		return verifyFIPCard(x, x.ID, plan.RecordedVMIP, vmID, ifaceID, "", "", plan.PlanID, cli,
			i18n.T("public IP attached (matched the requested floating IP)",
				"публичный IP подключён (подтверждён запрошенный floating IP)"))
	}
	if plan.DisallowCreateFIP {
		return fipOutcome{err: &FloatingIPApprovalRequiredError{VMID: vmID}}
	}
	// One create: with no answer it is looked for by its name, and not
	// sent again (floatingip.Reserve; conclusion 180, У1).
	f, e := floatingip.Reserve(ctx, cloud, provision.CreateFloatingIPRequest{
		Name:               name,
		ProjectID:          plan.ProjectID,
		InterfaceID:        ifaceID,
		AvailabilityZoneID: plan.VM.Zone.ID,
	}, own, FIPLookupInterval, nil)
	if e == nil && f != nil && f.ID != "" {
		okNote := i18n.T("public IP attached (created a new floating IP)", "публичный IP подключён (создан новый floating IP)")
		if f.BoundElsewhere(vmID, ifaceID) {
			return verifyFIPCard(f, f.ID, plan.RecordedVMIP, vmID, ifaceID, "", "", plan.PlanID, cli, okNote)
		}
		if _, ok := confirmedFIPAddress(f.IPAddress); ok && f.ConfirmedOnVM(f.ID, vmID, ifaceID) {
			return verifyFIPCard(f, f.ID, plan.RecordedVMIP, vmID, ifaceID, "", "", plan.PlanID, cli, okNote)
		}
		if st := f.EffectiveState(); st == "creating" || st == "attaching" {
			return verifyFIPCard(f, f.ID, plan.RecordedVMIP, vmID, ifaceID, "", "", plan.PlanID, cli, okNote)
		}
		// Control read when CreateFloatingIP returned an incomplete/unconfirmed card.
		if cur, gerr := cloud.GetFloatingIP(ctx, f.ID); gerr == nil && cur != nil {
			return verifyFIPCard(cur, f.ID, plan.RecordedVMIP, vmID, ifaceID, "", "", plan.PlanID, cli, okNote)
		}
		return verifyFIPCard(f, f.ID, plan.RecordedVMIP, vmID, ifaceID, "", "", plan.PlanID, cli, okNote)
	}
	if provision.IsQuotaError(e) {
		if cli {
			return fipOutcome{note: i18n.Tf("⚠️ Floating-IP quota exhausted — the VM was created WITHOUT a public IP. Increase the floating-IP quota in the Cloud.ru console, then re-run %s or attach an IP to this VM manually.",
				"⚠️ Исчерпана квота floating IP — ВМ создана БЕЗ внешнего IP. Увеличьте квоту floating IP в консоли Cloud.ru, затем повторите %s или привяжите IP к этой ВМ вручную.", retryCLI)}
		}
		return fipOutcome{note: i18n.Tf("⚠️ Floating-IP quota exhausted — the VM was created WITHOUT a public IP. Increase the floating-IP quota in the Cloud.ru console, then run %s or attach an IP to this VM manually.",
			"⚠️ Исчерпана квота floating IP — ВМ создана БЕЗ внешнего IP. Увеличьте квоту floating IP в консоли Cloud.ru, затем повторите %s или привяжите IP к этой ВМ вручную.", i18n.T(retryMCP, retryMCPRU))}
	}
	if lost, ok := floatingip.AsLost(e); ok {
		lostMark.Name, lostMark.Attempt = lost.Name, lost.Attempt
		return fipOutcome{note: lostFIPNote(lost.Name, plan.PlanID, vmID, lost.Err, cli)}
	}
	// A refusal: no address came of it. Re-running with the same plan adopts
	// the VM with the address it has, or attaches a new one.
	if cli {
		return fipOutcome{note: i18n.Tf("could not attach a floating IP (%s) — the VM has no public IP evo could confirm; re-run %s: it adopts the VM and the floating IP already on it, or attaches a new one",
			"не удалось привязать floating IP (%s) — у ВМ нет подтверждённого внешнего IP; повторите %s: команда подхватит ВМ и уже привязанный к ней floating IP либо привяжет новый", e.Error(), retryCLI)}
	}
	return fipOutcome{note: i18n.Tf("could not attach a floating IP (%s) — the VM has no public IP evo could confirm; run %s: it adopts the VM and the floating IP already on it, or attaches a new one",
		"не удалось привязать floating IP (%s) — у ВМ нет подтверждённого внешнего IP; повторите %s: инструмент подхватит ВМ и уже привязанный к ней floating IP либо привяжет новый", e.Error(), i18n.T(retryMCP, retryMCPRU))}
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
			name, err.Error(), retryCLI)
	}
	return i18n.Tf(
		"the create of floating IP %[1]s got no answer from the cloud (%[2]s): the request may have been accepted, and the address billed. No second address was requested. Check list_floating_ips for the name %[1]s; run %[3]s to take that address if the list identifies this request and its address on the VM; otherwise it asks first — whether to reserve another address is the person's to answer",
		"запрос на создание floating IP %[1]s остался без ответа облака (%[2]s): запрос мог быть принят, а адрес — оплачиваться. Второй адрес не запрашивался. Проверьте list_floating_ips по имени %[1]s; повторите %[3]s — инструмент возьмёт этот адрес, если список подтвердит этот запрос и его привязку к ВМ; иначе сначала спросит человека, резервировать ли другой адрес",
		name, err.Error(), i18n.T(retryMCP, retryMCPRU))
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
		if v.ID == vmID {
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
	vms, err := cloud.ListVMsInProject(provision.WithCompleteList(ctx), projectID)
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
