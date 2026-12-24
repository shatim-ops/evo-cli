// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/shatim-ops/evo-cli/internal/compose"
	"github.com/shatim-ops/evo-cli/internal/deployplan"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/floatingip"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/images"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/pricing"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/sgrules"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// errNoSize: the flavor is auto and the compose file cannot be read, so
// there is nothing to size the VM by (deploy itself stops on the file).
var errNoSize = i18n.Err("no compose file to size the VM by", "нет compose-файла для подбора размера ВМ")

// DeployPreview is the preview of the MCP deploy (spec REQ-7, owner's
// decision Q6): the VM deploy creates in a directory that has no deployment
// yet, as Deploy would make it — its name, the project, the zone, the image,
// the flavor given or sized for the compose file, the boot disk, the ports
// of the compose file — completed and priced with reads only, as
// CompletePreview does for provision (the network check aside: deploy
// resolves its network on its own). nil when the directory already has a
// deployment (or its state cannot be read): deploy then updates that VM and
// creates no new one, so there is nothing to price. The error is a refusal
// the reads found, an image the project cannot use, or a setting a new VM
// needs and none gives (DeployInputError).
func (e *Engine) DeployPreview(ctx context.Context, cidr string) (*CreatePreview, error) {
	return e.DeployPreviewWithCompose(ctx, cidr, nil)
}

// DeployPreviewWithCompose builds the create preview using a single pre-parsed
// Compose snapshot when provided so preview fields and consent hashes share
// one read of the Compose file.
func (e *Engine) DeployPreviewWithCompose(ctx context.Context, cidr string, project *compose.Project) (*CreatePreview, error) {
	sf, err := e.ReadDeploymentView()
	if err != nil {
		return nil, e.deployStateError(err)
	}
	if sf.ActiveComposeDeployment() != nil {
		return nil, nil
	}
	// What Deploy refuses before its question, the preview refuses in the
	// same order (D48): the compose file, then, with the key at hand, the
	// project and the image — a new VM without them fails whatever the
	// answer — and the zone with the network (previewNetwork). Without the
	// key the preview shows what is known and names what is missing (D31):
	// the key is needed to create, not to look.
	if project == nil {
		project, err = e.parseCompose(e.Config.ComposeFile)
		if err != nil {
			return nil, err
		}
	}
	if e.Config.KeyID != "" && e.Config.Secret != "" {
		if e.Config.ProjectID == "" {
			return nil, clerrors.ProjectRequired()
		}
		if err := e.DeployInputError(); err != nil {
			return nil, err
		}
	}
	if err := CheckUserAuthorizedKeys(e.StateDir); err != nil {
		return nil, err
	}
	cfg := e.Config
	projectName := cfg.ProjectName
	if projectName == "" {
		projectName = filepath.Base(e.StateDir)
	}
	public := true
	p := &CreatePreview{Resource: ResourceVM, Name: vmNameFor(projectName),
		ProjectID: cfg.ProjectID, ProjectFrom: cfg.ProjectOrigin, PublicIP: &public}
	// Check unfinished saved plans (by direct GetVMDetail) and VM name collisions
	// on the preview, as Deploy checks them before its question.
	// Without a key or a token nothing is read unless a saved plan records a VM.
	if cfg.KeyID != "" && cfg.Secret != "" && e.Auth != nil && e.Cloud != nil {
		lctx, cancel := context.WithTimeout(ctx, PreviewLookupTimeout)
		if len(sf.PendingEngineDeployAttempts(cfg.ProjectID, p.Name)) > 0 {
			match, rerr := e.resolvePendingDeployAttempt(lctx, sf, cfg.ProjectID, p.Name)
			if rerr != nil {
				cancel()
				return nil, rerr
			}
			if match != nil {
				cancel()
				return nil, nil
			}
			if perr := e.checkSavedPlanVMs(lctx, cfg.ProjectID); perr != nil {
				cancel()
				return nil, perr
			}
			cancel()
		} else {
			tok, terr := e.Auth.Token(lctx)
			if terr == nil {
				e.Cloud.SetToken(tok.Value)
				if perr := e.checkSavedPlanVMs(lctx, cfg.ProjectID); perr != nil {
					cancel()
					return nil, perr
				}
				terr = e.deployNameFree(lctx, cfg.ProjectID, p.Name, sf)
				if terr != nil && lctx.Err() == nil {
					cancel()
					return nil, terr
				}
			} else {
				plans, perr := e.savedContinuationPlans(cfg.ProjectID)
				if perr != nil {
					cancel()
					return nil, e.savedPlansReadError(perr)
				}
				if len(plans) > 0 {
					cancel()
					if ctx.Err() != nil {
						return nil, ctx.Err()
					}
					code := clerrors.Reason(terr)
					if code == "" || code == clerrors.ReasonGeneral {
						code = clerrors.CodeAPIError
					}
					vmID := plans[0].ContinuationVMID()
					uniqueVM := vmID != ""
					for _, pl := range plans[1:] {
						if pl.ContinuationVMID() != vmID {
							uniqueVM = false
							break
						}
					}
					ce := clerrors.Wrap(code,
						i18n.Tf("cannot verify whether VM %s from unfinished plan %q still exists; no new VM was created",
							"не удалось проверить, существует ли ещё ВМ %s из незавершённого плана %q; новая ВМ не создана",
							quoteCloud(vmID), plans[0].PlanID),
						i18n.T("Check authentication and inspect the existing VM before retrying deploy.",
							"Проверьте аутентификацию и состояние существующей ВМ перед повтором deploy."),
						terr)
					if uniqueVM {
						ce.Details = map[string]any{"vm_id": vmID}
					}
					return nil, ce
				}
			}
			cancel()
		}
	} else if pending := sf.PendingEngineDeployAttempts(cfg.ProjectID, p.Name); len(pending) > 0 {
		return nil, pendingDeployUnresolvedError(p.Name, pending[0])
	}
	vm := deployplan.VMSpec{Name: p.Name,
		Zone: deployplan.RefSpec{ID: cfg.Region},
		Disk: deployplan.DiskSpec{Type: "SSD"}}
	// The image as BootImage takes it: image_id first, else image (a name
	// or a UUID).
	switch {
	case cfg.ImageID != "":
		vm.Image.ID = cfg.ImageID
	case isUUID(cfg.Image):
		vm.Image.ID = cfg.Image
	default:
		vm.Image.Name = cfg.Image
	}
	if f := cfg.Flavor; f != "" && f != "auto" {
		if isUUID(f) {
			vm.Flavor.ID = f
		} else {
			vm.Flavor.Name = f
		}
	}
	vm.Disk.SizeGB, _ = provision.BootDiskGB(cfg.DiskSize, 0)
	// A zone named by its name, as deploy takes it (resolveNetwork): an
	// unknown name is refused on the preview, not after the consent.
	if ref := cfg.Region; ref != "" && !isUUID(ref) && e.Auth != nil && e.Cloud != nil {
		zone, err := e.zoneOfPreview(ctx, ref)
		if err != nil {
			return nil, err
		}
		if zone != nil {
			vm.Zone = deployplan.RefSpec{ID: zone.ID, Name: zone.Name}
		}
	}
	p.VM = &vm
	for _, m := range []struct{ name, val string }{
		{"project_id", p.ProjectID}, {"image_id", firstNonEmpty(vm.Image.ID, vm.Image.Name)}, {"region", cfg.Region},
	} {
		if m.val == "" {
			p.Missing = append(p.Missing, m.name)
		}
	}
	p.AddPorts(project.Ports, project.UDPPorts, cidr)
	if len(project.Ports)+len(project.UDPPorts) > 0 {
		var protos []any
		if len(project.Ports) > 0 {
			protos = append(protos, "tcp")
		}
		if len(project.UDPPorts) > 0 {
			protos = append(protos, "udp")
		}
		ranges := make([]any, 0, len(project.Ports)+len(project.UDPPorts))
		for _, port := range project.Ports {
			ranges = append(ranges, fmt.Sprintf("%d:%d", port, port))
		}
		for _, port := range project.UDPPorts {
			ranges = append(ranges, fmt.Sprintf("%d:%d", port, port))
		}
		p.Add("direction", "ingress")
		p.Add("ether_type", "IPv4")
		p.Add("ip_protocol", protos)
		p.Add("port_range", ranges)
	}
	p.Add("upload", SSHUpload(""))
	receiptProject := cfg.ProjectID
	if e.DeploymentView != nil {
		receiptProject = projectscope.Canonical(cfg.ProjectID)
	}
	fip := e.InspectBootFIP(ctx, cfg.ProjectID, receiptProject, p.Name, sf)
	p.BootFIP = fip
	p.SetFloatingIPAction(fip.PreviewAction())
	p.Add("floating_ip_name", fip.Name)
	if !fip.Checked && fip.Err != nil {
		p.Add("floating_ip_name_checked", false)
	}
	// The flavor deploy takes (resolveFlavor): the one given, else the
	// smallest that fits the compose file's services.
	pick := func(flavors []*provision.Flavor) (string, error) {
		if want := firstNonEmpty(vm.Flavor.ID, vm.Flavor.Name); want != "" {
			return PickVMFlavorIn(flavors, want, &vm.Zone)
		}
		match := sizeFlavor(project, flavors, &vm.Zone)
		if match == nil {
			return "", errNoSize
		}
		return match.ID, FlavorOutOfZone(match, &vm.Zone)
	}
	if err := e.completePreview(ctx, p, pick, false); err != nil {
		return nil, err
	}
	if p.BootImage != nil {
		if _, _, err := e.fillDeployMetadata(p.BootImage.MetadataFields, p.Name, nil); err != nil {
			return nil, err
		}
	} else {
		if err := images.RejectEmptyMetadataValues(e.Config.ImageMetadata); err != nil {
			return nil, inProjectFile(err)
		}
		if err := images.RejectUnsupportedDSAValues(e.Config.ImageMetadata); err != nil {
			return nil, err
		}
	}
	if err := e.previewNetwork(ctx, p, sf, project, cidr); err != nil {
		return nil, err
	}
	if p.SecurityGroup != nil {
		p.PortsGroup(firstNonEmpty(p.SecurityGroup.Name, p.SecurityGroup.ID))
	}
	return p, nil
}

// FIPChoice is the floating IP selection confirmed by the caller before a
// write: whether an existing address is already attached, bound to another
// resource (foreign), reused, or a new one is created, its name, and (for
// existing addresses) its cloud ID.
type FIPChoice struct {
	Name     string
	ID       string
	Reused   bool
	Attached bool
	Foreign  bool
}

// Sig returns a stable comparison key for this floating IP selection.
func (c FIPChoice) Sig() string {
	action := "create"
	if c.Attached {
		action = "attached"
	} else if c.Foreign {
		action = "foreign"
	} else if c.Reused {
		action = "reuse"
	}
	return fmt.Sprintf("action=%s|id=%q|name=%q", action, c.ID, c.Name)
}

// UpdateHeldFIPSig returns the preview signature for an update target that
// already holds a floating IP ID or public IP (no new FIP selection required).
func UpdateHeldFIPSig(fipID, vmIP string) string {
	return fmt.Sprintf("update|held|id=%q|ip=%q", fipID, vmIP)
}

// HeldFIPSnapshot is the read-only cloud state of an update target's held
// floating IP (ID, actual IP address, and VM attachment status).
type HeldFIPSnapshot struct {
	ID        string
	IPAddress string
	Binding   string // "vm", "available", "foreign", "mismatch", "unconfirmed", or "" when fipID is empty
	Checked   bool
	Err       error
}

// Sig returns a stable comparison key for this held floating IP snapshot.
func (s HeldFIPSnapshot) Sig() string {
	if s.Binding == "" {
		return UpdateHeldFIPSig(s.ID, s.IPAddress)
	}
	return fmt.Sprintf("update|held|id=%q|ip=%q|bind=%q", s.ID, s.IPAddress, s.Binding)
}

// MatchesSig reports whether this snapshot matches a previously confirmed
// held floating IP signature.
func (s HeldFIPSnapshot) MatchesSig(want string) bool {
	if want == "" {
		return true
	}
	if strings.Contains(want, "|bind=") {
		return s.Sig() == want
	}
	if s.Binding == "foreign" || s.Binding == "mismatch" {
		return false
	}
	return UpdateHeldFIPSig(s.ID, s.IPAddress) == want
}

// FIP previews share the call's remaining time, including those repeated
// under the deployment lock. The preview also has its own read limit.
func (e *Engine) fipPreviewContext(ctx context.Context) (context.Context, context.CancelFunc) {
	until := time.Now().Add(PreviewLookupTimeout)
	if !e.until.IsZero() && e.until.Before(until) {
		until = e.until
	}
	return context.WithDeadline(ctx, until)
}

// InspectHeldFIP performs a read-only check of a deployment's held floating IP
// card (ID, actual IP address, and attachment to vmID) without mutating cloud
// or local state.
func (e *Engine) InspectHeldFIP(ctx context.Context, fipID, vmID, fallbackIP string) HeldFIPSnapshot {
	if fipID == "" {
		return HeldFIPSnapshot{IPAddress: fallbackIP}
	}
	if e.Cloud == nil {
		return HeldFIPSnapshot{ID: fipID, IPAddress: fallbackIP, Binding: "unconfirmed"}
	}
	lctx, cancel := e.fipPreviewContext(ctx)
	defer cancel()
	if e.Auth != nil {
		tok, err := e.Auth.Token(lctx)
		if err != nil {
			return HeldFIPSnapshot{ID: fipID, IPAddress: fallbackIP, Binding: "unconfirmed", Err: err}
		}
		if ts, ok := e.Cloud.(interface{ SetToken(string) }); ok {
			ts.SetToken(tok.Value)
		}
	}
	if err := lctx.Err(); err != nil {
		return HeldFIPSnapshot{ID: fipID, IPAddress: fallbackIP, Binding: "unconfirmed", Err: err}
	}
	f, err := e.Cloud.GetFloatingIP(lctx, fipID)
	if err != nil || f == nil {
		return HeldFIPSnapshot{ID: fipID, IPAddress: fallbackIP, Binding: "unconfirmed", Err: err}
	}
	if f.ID != "" && f.ID != fipID {
		return HeldFIPSnapshot{ID: f.ID, IPAddress: f.IPAddress, Binding: "mismatch", Checked: true}
	}
	ip := f.IPAddress
	if ip == "" && vmID != "" {
		resolved, rerr := e.confirmFIPAddressOnVM(lctx, vmID, fipID, fallbackIP, false)
		if err, fatal := AsAmbiguousFIPBinding(rerr); fatal {
			return HeldFIPSnapshot{ID: fipID, Err: err}
		}
		if rerr == nil && resolved != "" {
			ip = resolved
		}
	}
	if ip == "" {
		ip = fallbackIP
	}
	binding := "unconfirmed"
	var bindErr error
	switch {
	case f.OnNATGateway() || strings.HasPrefix(f.State, "error") || f.State == "deleting":
		binding = "foreign"
	case f.Available():
		binding = "available"
	case vmID != "":
		owned, foreign, derr := e.fipOwnedByVM(lctx, f, vmID, nil)
		bindErr = derr
		switch {
		case foreign:
			binding = "foreign"
		case derr != nil:
			binding = "unconfirmed"
		case owned && isConfirmedFIPState(f.State):
			binding = "vm"
		default:
			binding = "unconfirmed"
		}
	}
	return HeldFIPSnapshot{
		ID:        firstNonEmpty(f.ID, fipID),
		IPAddress: ip,
		Binding:   binding,
		Checked:   true,
		Err:       bindErr,
	}
}

type fipConsentHooksKey struct{}

type fipConsentHooks struct {
	approvedLostAsk string
	beforeWrite     func(commitView func(), answered bool) error
	reloadState     func() error
}

func withFIPConsentHooks(ctx context.Context, approvedLostAsk string, beforeWrite func(commitView func(), answered bool) error, reloadState func() error) context.Context {
	return context.WithValue(ctx, fipConsentHooksKey{}, fipConsentHooks{
		approvedLostAsk: approvedLostAsk,
		beforeWrite:     beforeWrite,
		reloadState:     reloadState,
	})
}

func fipConsentHooksFrom(ctx context.Context) fipConsentHooks {
	h, _ := ctx.Value(fipConsentHooksKey{}).(fipConsentHooks)
	return h
}

type preWriteCommitError struct {
	err error
}

func (e *preWriteCommitError) Error() string { return e.err.Error() }
func (e *preWriteCommitError) Unwrap() error { return e.err }

func asPreWriteCommitError(err error) (error, bool) {
	var target *preWriteCommitError
	if errors.As(err, &target) {
		return target.err, true
	}
	return nil, false
}

type fipCheckError struct {
	err error
}

func (e *fipCheckError) Error() string { return e.err.Error() }
func (e *fipCheckError) Unwrap() error { return e.err }

func isFIPCheckError(err error) bool {
	var target *fipCheckError
	return errors.As(err, &target)
}

func isAuthLookupErr(err error) bool {
	if err == nil {
		return false
	}
	r := clerrors.Reason(err)
	return r == clerrors.CodeAuthRequired || r == clerrors.CodeAuthFailed || r == clerrors.CodeAuthExpired
}

// A failed list cannot establish that the choice changed after consent.
func failedFIPLookup(err error) bool {
	return provision.IsIncompleteList(err) || isAuthLookupErr(err) || clerrors.Reason(err) == clerrors.CodeAPIError
}

// checkDeployFIPConsent symmetrically verifies that the current floating IP
// choice and unresolved-receipt prompt (LostFIPAsk) match the consent captured
// at preview time, refusing unchecked lists when a prior choice was pinned.
func checkDeployFIPConsent(ctx context.Context, fip BootFIPPreview, approvedLostAsk string) error {
	if err, fatal := AsAmbiguousFIPBinding(fip.Err); fatal {
		return err
	}
	if !fip.Checked && failedFIPLookup(fip.Err) {
		return fip.Err
	}
	actualAskSig := LostFIPAskSig(fip.Ask)
	if actualAskSig != approvedLostAsk {
		if fip.Ask != nil {
			return askAddress(fip.Ask)
		}
		expected, _ := ExpectedFIP(ctx)
		return &FIPChoiceChangedError{Expected: expected, Actual: fip.Choice()}
	}
	if expectedFIP, hasExpected := ExpectedFIP(ctx); hasExpected {
		if !fip.Checked {
			return &FIPChoiceChangedError{Expected: expectedFIP, Actual: fip.Choice()}
		}
		if actual := fip.Choice(); actual != expectedFIP {
			return &FIPChoiceChangedError{Expected: expectedFIP, Actual: actual}
		}
	}
	return nil
}

// LostFIPAskSig returns a stable comparison key for an unresolved
// lost_floating_ips prompt so deploy preview consent binds to the exact
// unanswered receipt shown to the caller.
func LostFIPAskSig(ask *floatingip.AskError) string {
	if ask == nil {
		return ""
	}
	m := ask.Mark.Stored()
	return fmt.Sprintf("project=%q|name=%q|id=%q|attempt=%q|vm_id=%q|vm_name=%q",
		projectscope.Canonical(m.ProjectID), m.Name, m.ID, m.Attempt, m.VMID, m.VMName)
}

func answerLostFIPMark(sf *state.File, target state.LostFloatingIP) {
	if sf == nil {
		return
	}
	want := LostFIPAskSig(&floatingip.AskError{Mark: target})
	for i := range sf.LostFloatingIPs {
		if !sf.LostFloatingIPs[i].Answered && LostFIPAskSig(&floatingip.AskError{Mark: sf.LostFloatingIPs[i]}) == want {
			sf.LostFloatingIPs[i].Answered = true
			return
		}
	}
}

type expectedFIPKey struct{}

// WithExpectedFIP binds ctx to the floating IP choice confirmed at the gate so
// createBootFIP / giveFloatingIP refuse to send POST if the cloud state drifted
// between consent and the write.
func WithExpectedFIP(ctx context.Context, choice FIPChoice) context.Context {
	return context.WithValue(ctx, expectedFIPKey{}, choice)
}

// ExpectedFIP returns the floating IP choice confirmed at the gate, if any.
func ExpectedFIP(ctx context.Context) (FIPChoice, bool) {
	c, ok := ctx.Value(expectedFIPKey{}).(FIPChoice)
	return c, ok
}

// FIPChoiceChangedError reports that the resolved floating IP name, ID, or
// action (reuse vs create) changed between consent and the write, so no POST
// was sent and the caller should show an updated preview.
type FIPChoiceChangedError struct {
	Expected FIPChoice
	Actual   FIPChoice
}

func (e *FIPChoiceChangedError) Error() string {
	return i18n.Tf("floating IP selection changed after consent (%s -> %s)",
		"выбор floating IP изменился после согласия (%s -> %s)", e.Expected.Sig(), e.Actual.Sig())
}

// AsFIPChoiceChanged unwraps FIPChoiceChangedError from err.
func AsFIPChoiceChanged(err error) (*FIPChoiceChangedError, bool) {
	var e *FIPChoiceChangedError
	return e, errors.As(err, &e)
}

// BootFIPPreview is the read-only preview of the floating IP step for a VM:
// the floating IP name that execution will reuse or reserve, its cloud ID when
// reusing an existing address, whether the cloud floating IP list could be
// verified, whether an existing address is reused, and any unresolved-receipt
// AskError or lookup error.
type BootFIPPreview struct {
	Name     string
	ID       string
	Checked  bool
	Reused   bool
	Attached bool
	Foreign  bool
	Ask      *floatingip.AskError
	Err      error
}

// PreviewAction returns the CreatePreview FloatingIPAction for this preview:
// "attached" when a floating IP is already attached to this VM, "foreign" when
// the recorded floating IP is bound to another resource, "reuse" when an
// existing address will be reused, or "" for creating a new floating IP.
func (p BootFIPPreview) PreviewAction() string {
	if p.Attached {
		return "attached"
	}
	if p.Foreign {
		return "foreign"
	}
	if p.Reused {
		return "reuse"
	}
	return ""
}

// Choice returns the FIPChoice corresponding to this preview.
func (p BootFIPPreview) Choice() FIPChoice {
	return FIPChoice{Name: p.Name, ID: p.ID, Reused: p.Reused, Attached: p.Attached, Foreign: p.Foreign}
}

// Sig returns the comparison signature for this floating IP preview.
func (p BootFIPPreview) Sig() string {
	if !p.Checked && p.Err != nil {
		return fmt.Sprintf("action=unchecked|id=%q|name=%q", p.ID, p.Name)
	}
	return p.Choice().Sig()
}

// InspectBootFIP previews the boot floating IP step for vmName without
// mutating sf or the cloud: it returns the real name of an existing address
// that Settle or leftBootFIP will reuse, or the next free deterministic name
// (floatingip.FreeName), together with whether the cloud list was checked and
// any unresolved-receipt AskError.
func (e *Engine) InspectBootFIP(ctx context.Context, projectID, receiptProject, vmName string, sf *state.File) BootFIPPreview {
	base := provision.DefaultBootFIPName(vmName)
	var fips []*provision.FloatingIP
	checked := false
	var lookupErr error
	if projectID != "" && e.Cloud != nil {
		lctx, cancel := e.fipPreviewContext(ctx)
		authed := e.Auth == nil
		if e.Auth != nil {
			tok, err := e.Auth.Token(lctx)
			if err != nil {
				lookupErr = err
			} else {
				e.Cloud.SetToken(tok.Value)
				authed = true
			}
		}
		if authed {
			list, err := e.Cloud.ListFloatingIPs(lctx, projectID)
			if err != nil {
				lookupErr = err
			} else {
				fips = list
				checked = true
			}
		}
		cancel()
	}
	if f, ask := floatingip.PeekSettle(fips, sf, receiptProject, vmName, "", floatingip.Free); f != nil {
		return BootFIPPreview{Name: f.Name, ID: f.ID, Checked: checked, Reused: true}
	} else if ask != nil {
		return BootFIPPreview{Name: floatingip.FreeName(sf, fips, receiptProject, base), Checked: checked, Ask: ask, Err: lookupErr}
	}
	if checked {
		if f := leftBootFIPIn(fips, receiptProject, vmName, sf); f != nil {
			return BootFIPPreview{Name: f.Name, ID: f.ID, Checked: true, Reused: true}
		}
	}
	return BootFIPPreview{Name: floatingip.FreeName(sf, fips, receiptProject, base), Checked: checked, Err: lookupErr}
}

// InspectVMFloatingIP previews the post-boot floating IP step for an already
// recorded VM (continuing a creating VM in provision or updating a VM without
// a public IP in deploy): it checks the recorded FIP ID, any already-attached
// floating IP on the VM, local receipts, and the project's floating IP list
// using the same rule as giveFloatingIP.
func (e *Engine) InspectVMFloatingIP(ctx context.Context, projectID, receiptProject, vmID, vmName, recordedFIPID string, sf *state.File) BootFIPPreview {
	return e.InspectVMFloatingIPWithBase(ctx, projectID, receiptProject, vmID, vmName, recordedFIPID, "", sf)
}

// InspectVMFloatingIPWithBase is InspectVMFloatingIP with an optional planned
// base name (such as the boot FIP base name preserved from an earlier preview
// whose upfront reserve was refused before wait=false / call budget).
func (e *Engine) InspectVMFloatingIPWithBase(ctx context.Context, projectID, receiptProject, vmID, vmName, recordedFIPID, fipBase string, sf *state.File) BootFIPPreview {
	base := fipBase
	if base == "" {
		base = fipName(vmID)
	}
	var fips []*provision.FloatingIP
	var detail *provision.VMDetail
	var recorded *provision.FloatingIP
	var detailErr, lookupErr error
	lctx, cancel := e.fipPreviewContext(ctx)
	defer cancel()
	checked := false
	if projectID != "" && e.Cloud != nil {
		if e.Auth != nil {
			tok, err := e.Auth.Token(lctx)
			if err != nil {
				lookupErr = err
			} else {
				e.Cloud.SetToken(tok.Value)
			}
		}
		if lookupErr == nil {
			fips, lookupErr = e.Cloud.ListFloatingIPs(lctx, projectID)
			if provision.IsIncompleteList(lookupErr) || clerrors.Reason(lookupErr) == clerrors.CodeAPIError {
				// Bind consent to the unchecked choice without using partial
				// cloud data. A later successful read may pick another name.
				if recordedFIPID != "" {
					return BootFIPPreview{ID: recordedFIPID, Err: lookupErr}
				}
				return BootFIPPreview{Name: floatingip.FreeName(sf, nil, receiptProject, base), Err: lookupErr}
			}
			checked = lookupErr == nil
			if err := lctx.Err(); err != nil {
				return BootFIPPreview{ID: recordedFIPID, Err: err}
			}
			if vmID != "" {
				detail, detailErr = e.CheckedVMDetail(lctx, vmID)
				if provision.IsVMIDMismatch(detailErr) {
					return BootFIPPreview{Err: detailErr}
				}
			}
			if recordedFIPID != "" {
				if err := lctx.Err(); err != nil {
					return BootFIPPreview{ID: recordedFIPID, Err: err}
				}
				f, err := e.Cloud.GetFloatingIP(lctx, recordedFIPID)
				if err != nil {
					return BootFIPPreview{ID: recordedFIPID, Err: err}
				}
				if f == nil || f.ID != recordedFIPID {
					return BootFIPPreview{ID: recordedFIPID, Err: floatingip.CardContradictionErr(f, vmID)}
				}
				recorded = f
			}
		}
	}
	binding, err := resolveVMBoundFIP(lctx, e.Cloud, detail, vmID, fips, recorded)
	if err != nil {
		return BootFIPPreview{Name: floatingip.FreeName(sf, fips, receiptProject, base), Err: err}
	}
	if recordedFIPID != "" {
		if recorded == nil || detailErr != nil {
			return BootFIPPreview{ID: recordedFIPID, Err: errors.Join(lookupErr, detailErr)}
		}
		return BootFIPPreview{Name: recorded.Name, ID: recorded.ID, Checked: true, Reused: true,
			Attached: binding.CardBoundToTarget(recorded, vmID), Foreign: binding.CardBoundToOther(recorded, vmID)}
	}
	if vmID != "" && detailErr != nil {
		checked = false
		if lookupErr == nil {
			lookupErr = detailErr
		}
	}
	matchIDs := binding.MatchIDs(vmID)
	own := floatingip.FreeOrOf(matchIDs...)
	if f, ask := floatingip.PeekSettle(fips, sf, receiptProject, vmName, vmID, own); f != nil {
		if vmID != "" && detailErr != nil {
			return BootFIPPreview{Name: f.Name, ID: f.ID, Checked: false, Reused: false, Err: lookupErr}
		}
		return BootFIPPreview{Name: f.Name, ID: f.ID, Checked: checked, Reused: true, Attached: f.BoundToAny(matchIDs...)}
	} else if ask != nil {
		return BootFIPPreview{Name: floatingip.FreeName(sf, fips, receiptProject, base), Checked: checked, Ask: ask, Err: lookupErr}
	}
	if binding.Attached != nil {
		if vmID != "" && detailErr != nil {
			return BootFIPPreview{Name: binding.Attached.Name, ID: binding.Attached.ID, Checked: false, Reused: false, Err: lookupErr}
		}
		return BootFIPPreview{Name: binding.Attached.Name, ID: binding.Attached.ID, Checked: checked, Reused: true, Attached: true}
	}
	return BootFIPPreview{Name: floatingip.FreeName(sf, fips, receiptProject, base), Checked: checked, Err: lookupErr}
}

// zoneOfPreview is the zone ref names (ResolveZoneRef), read within the
// time of a preview's lookups.
func (e *Engine) zoneOfPreview(ctx context.Context, ref string) (*provision.AvailabilityZone, error) {
	ctx, cancel := context.WithTimeout(ctx, PreviewLookupTimeout)
	defer cancel()
	tok, err := e.Auth.Token(ctx)
	if err != nil {
		return ResolveZoneRef(nil, err, ref)
	}
	e.Cloud.SetToken(tok.Value)
	zones, err := e.Cloud.ListAvailabilityZones(ctx)
	return ResolveZoneRef(zones, err, ref)
}

// PlanPreview is the preview of deploy_apply: the VM of a saved plan as
// deploy_plan resolved and priced it — its name, the project, the zone,
// the flavor, the image, the boot disk, the subnet, the floating IP, the
// ports and the monthly price the plan was quoted. It is made from the plan
// alone, with no lookup and no new quote: the user approves the plan
// deploy_apply executes, at the price deploy_plan showed (break 1.2,
// B12-8). The ports name their group by the name the plan kept (by its id
// for a plan made before 1.7) and the source the plan was made with (P5).
func PlanPreview(plan *deployplan.Plan) *CreatePreview {
	vm := plan.VM
	public := plan.Network.FloatingIP
	cost := plan.Cost
	p := &CreatePreview{Resource: ResourceVM, Name: vm.Name,
		ProjectID: plan.ProjectID, ProjectFrom: originPlan, VM: &vm, PublicIP: &public,
		SubnetID: plan.Network.SubnetID, SubnetName: plan.Network.SubnetName, Cost: &cost, CostNote: costNote}
	if cost.Source == pricing.SourceAPI {
		p.CostNote = apiCostNote
	}
	p.AddPorts(plan.Ports, nil, plan.PortsSource)
	p.PortsGroup(firstNonEmpty(plan.Network.SecurityGroupName, plan.Network.SecurityGroupID))
	p.Add("product", plan.Product)
	p.setPriceClasses()
	return p
}

type deployNetworkKey struct{}

// previewNetwork adds to a deploy preview the subnet and the security group
// the new VM is plugged into, and the id of its disk type: what the preview
// of evo deploy named before the command called its tool (v1.1). Reads
// only, best effort and bounded. A live gate shares the selection with
// deploy so the preview and the final result describe the same checks.
func (e *Engine) previewNetwork(parent context.Context, p *CreatePreview, sf *state.File, project *compose.Project, cidr string) error {
	if err := parent.Err(); err != nil {
		return err
	}
	if p.VM == nil || p.ProjectID == "" || e.Cloud == nil {
		p.PortRules = unavailablePortPreview(project, cidr, sgrules.PortMissingParameters)
		return nil
	}
	if e.Auth == nil {
		p.PortRules = unavailablePortPreview(project, cidr, sgrules.PortAuthOrPermission)
		return nil
	}
	ctx, cancel := context.WithTimeout(parent, networkCheckTimeout)
	defer cancel()
	tok, err := e.Auth.Token(ctx)
	if err == nil {
		e.Cloud.SetToken(tok.Value)
	}
	// The CLI can also pass a failed group lookup on a dry run. Only
	// a selected group can produce SSH warnings, even after a failed refresh.
	n, fromGate := ctx.Value(deployNetworkKey{}).(*vmNetwork)
	if fromGate && n.groupListReason == "" {
		n.warnGroupRules(ctx, e)
		// In the live human CLI the printer already gave these warnings.
		if e.Printer.IsJSON() {
			p.addNetworkCheck(&n.check)
		}
	}
	if err != nil {
		p.PortRules = unavailablePortPreview(project, cidr, portReadReason(err))
		return parent.Err()
	}
	quiet := *e
	quiet.Printer = output.NewWithWriter(io.Discard, output.ModeJSON, false)
	if !fromGate {
		var picked vmNetwork
		picked, err = quiet.selectNetwork(ctx, p.ProjectID, p.VM.Zone.ID)
		n = &picked
	}
	if parent.Err() != nil {
		return parent.Err()
	}
	var ce *clerrors.CLIError
	switch {
	case n.groupListReason != "":
		p.PortRules = unavailablePortPreview(project, cidr, n.groupListReason)
	case err == nil:
		p.SubnetID, p.SubnetName = n.SubnetID, n.SubnetName
		p.SecurityGroup = &NetworkRef{ID: n.SecurityGroupID, Name: n.SecurityGroup}
		p.PortRules = n.portPreview(ctx, e.Cloud, sf, nil, project, cidr)
		if !fromGate {
			// A standalone preview only uses embedded rules or the list
			// already read for published ports. DNS is independent of both.
			if len(n.group.Rules) > 0 || n.listed {
				n.warnGroupRules(ctx, &quiet)
			}
			p.addNetworkCheck(&n.check)
		}
		if err := parent.Err(); err != nil {
			return err
		}
	case errors.As(err, &ce) && ce.Code == clerrors.CodeConfigInvalid:
		// A zone without a subnet or a group: deploy refuses it, so the
		// preview does, before the question (D35, G13-3). A list that
		// could not be read stays the call's to meet.
		return err
	default:
		p.PortRules = unavailablePortPreview(project, cidr, portReadReason(err))
	}
	if dt, err := quiet.resolveDiskType(ctx, p.ProjectID, defaultDiskTypeName); err == nil {
		p.VM.Disk.TypeID = dt.ID
	}
	return parent.Err()
}

// Use only typed errors (including wrapped IAM and 401/403 refusals).
// Untrusted API messages cannot select a reason or reach preview text.
func portReadReason(err error) sgrules.PortReason {
	if isAuthLookupErr(err) {
		return sgrules.PortAuthOrPermission
	}
	return sgrules.PortCloudReadFailed
}

// A readable Compose snapshot with no published ports needs no rule check,
// even if an independent network lookup for the new VM failed.
func unavailablePortPreview(project *compose.Project, cidr string, reason sgrules.PortReason) *sgrules.PortPreview {
	if project == nil {
		return sgrules.UncheckedPorts(cidr, sgrules.PortComposeUnreadable)
	}
	if len(project.Ports)+len(project.UDPPorts) == 0 {
		return sgrules.NoPortChanges(cidr)
	}
	return sgrules.UncheckedPorts(cidr, reason)
}

func (n *vmNetwork) portPreview(ctx context.Context, cloud provision.CloudAPI, sf *state.File, rec *state.DeploymentRecord, project *compose.Project, cidr string) *sgrules.PortPreview {
	if project == nil || len(project.Ports)+len(project.UDPPorts) == 0 || n.SecurityGroupID == "" {
		return unavailablePortPreview(project, cidr, sgrules.PortMissingParameters)
	}
	rules, err := n.fullRules(ctx, cloud)
	if err != nil {
		return sgrules.UncheckedPorts(cidr, portReadReason(err))
	}
	return sgrules.PreviewPorts(sf, rec, n.SecurityGroupID, rules, project.Ports, project.UDPPorts, cidr)
}

// UpdatePortPreview checks scope before revealing state, then state before
// Compose, then applicability before prerequisites and cloud reads. The first
// match wins. In particular a missing group on an accessible update is normal.
func (e *Engine) UpdatePortPreview(parent context.Context, u *DeployUpdate, cidr string, projectBound bool) (*sgrules.PortPreview, error) {
	rec := &u.Deployment
	if err := parent.Err(); err != nil {
		return nil, err
	}
	switch {
	case e.OutsideDeployProject(rec) || projectBound && (rec.ProjectID == "" || rec.ProjectID != e.Config.ProjectID):
		return sgrules.UncheckedPorts(cidr, sgrules.PortProjectBoundary), nil
	case rec.Status == "destroying" || rec.Status == "error":
		return sgrules.UncheckedPorts(cidr, sgrules.PortInvalidVMState), nil
	case u.compose == nil:
		return sgrules.UncheckedPorts(cidr, sgrules.PortComposeUnreadable), nil
	case len(u.compose.Ports)+len(u.compose.UDPPorts) == 0:
		return sgrules.NoPortChanges(cidr), nil
	case rec.SecurityGroupID == "":
		return sgrules.NoRecordedGroup(cidr), nil
	case e.Cloud == nil:
		return sgrules.UncheckedPorts(cidr, sgrules.PortMissingParameters), nil
	case e.Auth == nil:
		return sgrules.UncheckedPorts(cidr, sgrules.PortAuthOrPermission), nil
	}
	ctx, cancel := context.WithTimeout(parent, networkCheckTimeout)
	defer cancel()
	tok, err := e.Auth.Token(ctx)
	if err != nil {
		return sgrules.UncheckedPorts(cidr, portReadReason(err)), parent.Err()
	}
	e.Cloud.SetToken(tok.Value)
	n := vmNetwork{SecurityGroupID: rec.SecurityGroupID}
	p := n.portPreview(ctx, e.Cloud, u.state, rec, u.compose, cidr)
	return p, parent.Err()
}

// DeployDetailsV11 are the details 'evo deploy --dry-run --json' gave for a
// new VM in v1.1, made from the deploy tool's preview p: the deploy tool
// keeps them in its answer beside preview, so the command's details — the
// tool's answer — still have every key they had. Deprecated, removed in
// v2.0: use preview (preview.cost, preview.vm, …).
func (e *Engine) DeployDetailsV11(p *CreatePreview) map[string]any {
	project, _ := e.parseCompose(e.Config.ComposeFile)
	return e.DeployDetailsV11WithCompose(p, project)
}

// DeployDetailsV11WithCompose builds the deprecated v1.1 details from a single
// pre-parsed Compose snapshot.
func (e *Engine) DeployDetailsV11WithCompose(p *CreatePreview, project *compose.Project) map[string]any {
	var tcp, udp []int
	if project != nil {
		tcp, udp = project.Ports, project.UDPPorts
	}
	sg := map[string]string{"id": "", "name": ""}
	if p.SecurityGroup != nil {
		sg = map[string]string{"id": p.SecurityGroup.ID, "name": p.SecurityGroup.Name}
	}
	return map[string]any{
		"project_id":     p.ProjectID,
		"project_from":   p.ProjectFrom,
		"vm":             p.VM,
		"floating_ip":    true,
		"subnet_id":      p.SubnetID,
		"security_group": sg,
		"open_ports":     tcp,
		"open_udp_ports": udp,
		"cost":           p.Cost,
		"cost_note":      p.CostNote,
	}
}
