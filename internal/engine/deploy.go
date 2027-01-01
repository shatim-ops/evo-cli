// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"bytes"
	"context"
	crand "crypto/rand"
	stderrors "errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/shatim-ops/evo-cli/internal/bootstrap"
	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/compose"
	"github.com/shatim-ops/evo-cli/internal/confirm"
	"github.com/shatim-ops/evo-cli/internal/deploy"
	"github.com/shatim-ops/evo-cli/internal/deployplan"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/floatingip"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/images"
	"github.com/shatim-ops/evo-cli/internal/pager"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/sgrules"
	"github.com/shatim-ops/evo-cli/internal/sizer"
	"github.com/shatim-ops/evo-cli/internal/state"
	"github.com/shatim-ops/evo-cli/internal/verify"
)

const (
	totalSteps        = 5
	sshMaxRetries     = 60
	remoteComposeDir  = "/opt/app"
	remoteComposeFile = "/opt/app/docker-compose.yml"

	// defaultDiskTypeName is looked up in list_disk_types (case-insensitive);
	// its UUID is per tenant.
	defaultDiskTypeName = "ssd"
	// dockerReadyCmd succeeds once the compose plugin exists and the SSH user
	// may talk to the daemon (docker group).
	dockerReadyCmd = "docker compose version && docker info >/dev/null"
)

// SetMCP configures whether surface-aware engine error hints use MCP tool names
// instead of CLI commands (e.g. during read-only MCP preview lookups).
func (e *Engine) SetMCP(mcp bool) {
	if e != nil {
		e.mcp = mcp
	}
}

type deployTargetChangedErr struct{}

func (deployTargetChangedErr) Error() string {
	return i18n.T("deploy target changed since consent", "цель развёртывания изменилась после согласия")
}

// ErrDeployTargetChanged reports that under state.Lock the effective project,
// deploy action (create vs update), planned VM name, compose hash, or target
// VM/attempt identity no longer matches DeployOptions.ExpectedTarget approved
// at preview time.
var ErrDeployTargetChanged error = deployTargetChangedErr{}

type composeHashMismatchErr struct{}

func (composeHashMismatchErr) Error() string {
	return i18n.T("compose hash mismatch", "хеш compose-файла не совпадает")
}

// ErrComposeHashMismatch reports that the single Compose snapshot parsed for
// execution no longer matches DeployOptions.ExpectedComposeHash (R-38).
var ErrComposeHashMismatch error = composeHashMismatchErr{}

func composeChangedConsentError() error {
	return clerrors.Wrap(clerrors.CodeConfirmationRequired,
		i18n.T("the compose file changed since the consent this call carries (compose_hash): its services or ports may differ; nothing was deployed",
			"compose-файл изменился после согласия, с которым пришёл этот вызов (compose_hash): сервисы или порты могут отличаться; ничего не развёрнуто"),
		i18n.T("Run deploy without --compose-hash: it shows the preview of this file and asks.",
			"Запустите deploy без --compose-hash: он покажет превью этого файла и спросит."),
		ErrComposeHashMismatch)
}

// DeployErrorStateError reports that a deployment's VM is in an error state
// (e.g. error_creating). When fromPendingAttempt is true, the VM is not yet
// recorded as an active deployment, so the hint directs to targeted deletion
// by VM UUID instead of untargeted 'evo destroy'.
func DeployErrorStateError(rec *state.DeploymentRecord, fromPendingAttempt bool) error {
	vmID := ""
	if rec != nil {
		vmID = rec.VMID
	}
	if fromPendingAttempt {
		return clerrors.New(clerrors.CodeVMProvisionFailed,
			i18n.Tf("VM %q of this pending deploy attempt is in an error state", "ВМ %q из незавершённой попытки развёртывания находится в состоянии ошибки", vmID),
			i18n.Tf("Ask the person whether to delete VM %q ('evo vm delete %q'; MCP: destroy with vm_id %q) after reviewing its preview — it releases the held floating IP and clears the receipt — then deploy again (in another zone if it repeats).",
				"Спросите человека, удалить ли ВМ %q ('evo vm delete %q'; в MCP: destroy с vm_id %q) после просмотра превью — удаление освободит удерживаемый floating IP и закроет квитанцию — затем разверните заново (если повторится — в другой зоне).",
				vmID, vmID, vmID))
	}
	return clerrors.New(clerrors.CodeVMProvisionFailed,
		i18n.Tf("VM %q of this deployment is in an error state", "ВМ %q этого развёртывания в состоянии ошибки", vmID),
		i18n.T("Ask the person whether to delete it ('evo destroy'), then deploy again (in another zone if it repeats).",
			"Спросите человека, удалить ли её ('evo destroy'), и разверните заново (если повторится — в другой зоне)."))
}

// Deploy orchestrates the full deploy lifecycle.
func (e *Engine) Deploy(ctx context.Context, opts DeployOptions) (retErr error) {
	e.until, e.boundFrom, e.phase, e.decided, e.mcp = opts.Until, time.Now(), "", false, opts.MCP
	caller := ctx
	defer func() { retErr = e.atBound(caller, retErr) }()
	// Stage 1: Parse compose file.
	var project *compose.Project
	var err error
	if e.DeploymentView == nil {
		project, err = compose.Parse(opts.ComposeFile)
		if err != nil {
			return err
		}
		if opts.ExpectedComposeHash != "" && project.Hash != opts.ExpectedComposeHash {
			return composeChangedConsentError()
		}
	}

	statePath := state.DefaultPath(e.StateDir)

	// One deploy or destroy per directory at a time: the state read here is
	// written back minutes later.
	if !opts.DryRun {
		unlock, err := state.Lock(statePath)
		if err != nil {
			return e.deployStateError(err)
		}
		defer unlock()
	}

	// Stage 2: Size — check existing state.
	stateFile, err := state.Read(statePath)
	if err != nil {
		return e.deployStateError(err)
	}

	existing := stateFile.ActiveComposeDeployment()
	if view := e.DeploymentView; view != nil {
		if err := CheckDeployTarget(stateFile, e.Config.ProjectID); err != nil {
			return err
		}
		expected := view.ActiveComposeDeployment()
		if (existing == nil) != (expected == nil) || existing != nil && (existing.ID != expected.ID || existing.VMID != expected.VMID) {
			return unavailableDeployment()
		}
		project, err = e.parseCompose(opts.ComposeFile)
		if err != nil {
			return err
		}
		if opts.ExpectedComposeHash != "" && project.Hash != opts.ExpectedComposeHash {
			return composeChangedConsentError()
		}
		// Read-only calculations use the version under this lock. All
		// checkpoints below operate on stateFile, including its neighbors.
		e.DeploymentView = stateFile.ProjectView(func(id string) bool {
			return projectscope.Canonical(id) == projectscope.Canonical(e.Config.ProjectID)
		})
	}
	var reconciledMatch *pendingDeployMatch
	if existing == nil {
		var rerr error
		existing, reconciledMatch, rerr = e.resolvePendingDeployTarget(ctx, e.deployReadState(stateFile), project, opts)
		if rerr != nil {
			return rerr
		}
	}
	if want := opts.ExpectedTarget; want != nil {
		actualAction := "create"
		actualVMID := ""
		actualVMName := ""
		actualAttempt := ""
		actualAttemptFIPID := ""
		actualAttemptFIP := ""
		actualProject := projectscope.Canonical(e.Config.ProjectID)
		if existing != nil {
			actualAction = "update"
			actualVMID = existing.VMID
			actualProject = projectscope.Canonical(e.projectOf(existing))
			if reconciledMatch != nil {
				actualAttempt = reconciledMatch.attempt.Description
				actualAttemptFIPID = reconciledMatch.attempt.FloatingIPID
				actualAttemptFIP = reconciledMatch.attempt.FloatingIP
			}
		} else {
			actualVMName = e.deployVMName()
		}
		heldSigMismatch := false
		if want.Action == "update" && existing != nil && want.FIPSig != "" {
			wantHeld := strings.HasPrefix(want.FIPSig, "update|held|")
			actualNeedsFIP := needsFloatingIP(existing)
			if wantHeld {
				if actualNeedsFIP {
					heldSigMismatch = true
				} else if existing.FloatingIPID == "" {
					heldSigMismatch = UpdateHeldFIPSig("", existing.VMIP) != want.FIPSig
				}
			} else {
				heldSigMismatch = !actualNeedsFIP
			}
		}
		if want.Action != actualAction ||
			want.VMID != actualVMID ||
			want.Attempt != actualAttempt ||
			want.AttemptFloatingIPID != actualAttemptFIPID ||
			want.AttemptFloatingIP != actualAttemptFIP ||
			heldSigMismatch ||
			(want.ProjectID != "" && projectscope.Canonical(want.ProjectID) != actualProject) ||
			want.ComposeHash == "" || project == nil || project.Hash != want.ComposeHash ||
			(want.Cidr != "" && sgrules.Source(opts.Cidr) != want.Cidr) ||
			want.Force != opts.Force ||
			(want.Action == "create" && (want.VMName == "" || want.VMName != actualVMName || want.Flavor != opts.Flavor || want.Region != opts.Region || want.Image != e.Config.Image || want.ImageID != e.Config.ImageID || want.DiskSize != e.Config.DiskSize || want.SecurityGroup != e.Config.SecurityGroup)) {
			return ErrDeployTargetChanged
		}
	}
	if opts.Result == nil {
		opts.Result = &DeployResult{}
	}
	*opts.Result = DeployResult{ComposeHash: project.Hash}
	isNewDeploy := existing == nil
	// Another project's compose file is never sent to this VM (D62).
	w, err := e.composeCheckTarget(existing, opts.ComposeFile, reconciledMatch != nil)
	if err != nil {
		return err
	}
	if w != "" {
		e.Printer.Warning(w)
	}

	// Preserve the original refusal code without disclosing a foreign
	// deployment's identifiers in the CLI (including --dry-run).
	if e.DeploymentView == nil && !isNewDeploy && e.OutsideDeployProject(existing) {
		code := clerrors.CodeConfigInvalid
		if existing.Status == "destroying" || existing.Status == "error" {
			code = clerrors.CodeVMProvisionFailed
		}
		return clerrors.New(code,
			i18n.T("The deployment is outside the selected project.", "Развёртывание за пределами выбранного проекта."),
			i18n.T("Select the deployment's project with --project-id.", "Выберите проект развёртывания с помощью --project-id."))
	}

	// A destroy that stopped half-way (VM deleted, floating IP not yet
	// released) keeps the record for its retry; there is no VM to reuse.
	if !isNewDeploy && existing.Status == "destroying" {
		return clerrors.New(clerrors.CodeVMProvisionFailed,
			i18n.Tf("deployment %s is being destroyed", "развёртывание %s в процессе удаления", existing.ID),
			i18n.T("Ask the person whether to finish its delete ('evo destroy'), then deploy again.", "Спросите человека, завершить ли удаление ('evo destroy'), затем разверните заново."))
	}
	// A VM that went to error_creating is not reused: it never boots, and a
	// re-run would give it a billed floating IP and retry SSH in a loop
	// (release QA, B-lifecycle 4; register CMP-9: such a VM is deleted
	// through the API).
	if !isNewDeploy && existing.Status == "error" {
		return DeployErrorStateError(existing, reconciledMatch != nil)
	}
	// A stopped VM takes no upload and runs nothing: refused with the cause
	// before the question (axis 1), not asked and then timed out on SSH —
	// and before «nothing to deploy», which would say the service runs.
	if !isNewDeploy {
		if err := e.DeployVMStopped(ctx, existing); err != nil {
			return err
		}
	}
	// Skip only a deployment that finished with this file (UpToDate): after
	// an SSH or Docker failure, or a deploy cut before compose up, the hash
	// is already recorded, and a plain re-run must retry.
	if !isNewDeploy && existing.UpToDate(project.Hash) && !opts.Force {
		opts.Result.Record, opts.Result.Action = *existing, "unchanged"
		if e.Printer.IsJSON() {
			return e.Printer.JSON(map[string]any{"status": "unchanged", "vm_id": existing.VMID, "vm_ip": existing.VMIP})
		}
		e.Printer.Success(i18n.T("No changes detected in compose file (hash unchanged). Nothing to deploy.",
			"Compose-файл не изменился (хеш тот же), развёртывать нечего."))
		e.Printer.Hint(i18n.T("Use --force to redeploy anyway.", "Развернуть заново всё равно: --force."))
		return nil
	}
	// Updating the VM of an existing deployment needs consent as creating
	// one does: it replaces what runs there, maybe in production, and the
	// MCP deploy always asked for it (owner's decision Q1, spec REQ-12: one
	// gate for both surfaces). Before v1.2 only a VM without a public IP
	// was gated here, for the billed floating IP deploy makes for it
	// (release QA, B-lifecycle 1); the preview still says so.
	var approvedLostAsk string
	var wantHeldSig string
	var pendingReconcile *pendingDeployMatch
	var reloadUpdateState func(checkLostMarks bool) error
	if !isNewDeploy {
		if opts.DryRun {
			// --dry-run must not touch the VM. It stops before step 2,
			// which prints the compose warnings: print them here.
			for _, w := range project.Warnings {
				e.Printer.Warning(w)
			}
		}
		var shownRedeployFIP *FIPChoice
		var shownHeldSig string
		var shownLostAsk string
		previewRec := *existing
		// A pending create can show a refreshed address for consent. Its
		// provisional IP is never probed. A saved deployment keeps its
		// original address until verification succeeds.
		canUseHeldIP := existing.ExpectedPublicIP() == "" || (reconciledMatch != nil && existing.ExpectedVMIP == "")
		if opts.Gate == nil && (opts.DryRun || !opts.Yes) && !needsFloatingIP(existing) && existing.FloatingIPID != "" {
			snap := e.InspectHeldFIP(ctx, existing.FloatingIPID, existing.VMID, existing.VMIP)
			if err, fatal := AsAmbiguousFIPBinding(snap.Err); fatal {
				return err
			}
			shownHeldSig = snap.Sig()
			if canUseHeldIP && snap.Checked && snap.IPAddress != "" {
				previewRec.VMIP = snap.IPAddress
			}
		}
		var probed bool
		var reach error
		needPreview := opts.DryRun || !opts.Yes || opts.Gate != nil
		confirmedCall := !opts.DryRun && opts.Yes
		onVerificationError := func(err error) error {
			var going *InProgress
			if confirmedCall && reconciledMatch == nil && (existing.FloatingIPID != "" || existing.VMIP != "" || existing.ExpectedVMIP != "" || existing.FloatingIPUnconfirmed) {
				rec := *existing
				rec.FloatingIPUnconfirmed = true
				rec.UpdatedAt = clock.Now()
				if ctx.Err() == nil && !stderrors.As(err, &going) {
					if strings.TrimSpace(rec.ExpectedVMIP) == "" && strings.TrimSpace(rec.VMIP) != "" {
						rec.ExpectedVMIP = strings.TrimSpace(rec.VMIP)
					}
					rec.VMIP = ""
				}
				stateFile.UpsertDeployment(rec)
				opts.Result.Record, opts.Result.Action = rec, "updated"
				if ctx.Err() != nil || stderrors.As(err, &going) {
					_ = state.Write(statePath, stateFile)
					return err
				}
				return e.writeDecided(statePath, stateFile, err)
			}
			if ctx.Err() == nil && !stderrors.As(err, &going) {
				e.decided = true
			}
			return err
		}
		if existing.Status != "creating" {
			// Verify the VM's floating IP interface card before probing TCP 22
			// or asking to redeploy, so a conflicting or unexpected floating IP
			// stops before any SSH probe or connect.
			if needPreview || existing.FloatingIPID != "" || existing.FloatingIPUnconfirmed || existing.ExpectedVMIP != "" {
				if err := e.VerifyDeployFloatingIP(ctx, &previewRec); err != nil {
					return onVerificationError(err)
				}
			}
			if needPreview {
				// Port 22 from here, before the question (M2): the update uploads
				// over SSH and would wait for it after consent.
				probed, reach = e.ReachSSH(ctx, previewRec.VMIP)
			}
		}
		preview := redeployPreview(&previewRec, e.projectOf(existing), e.projectFrom(existing),
			existing.ComposeHash != project.Hash, opts.Force, probed, reach)
		if opts.Gate == nil && (opts.DryRun || !opts.Yes) {
			u := DeployUpdate{Deployment: previewRec, state: stateFile, compose: project}
			ports, err := e.UpdatePortPreview(ctx, &u, opts.Cidr, false)
			if err != nil {
				return err
			}
			addPortPreview(&preview, ports)
			if needsFloatingIP(existing) {
				receiptProject := e.projectOf(existing)
				if e.DeploymentView != nil {
					receiptProject = projectscope.Canonical(receiptProject)
				}
				fip := e.InspectVMFloatingIP(ctx, e.projectOf(existing), receiptProject, existing.VMID, existing.VMName, existing.FloatingIPID, stateFile)
				if err, fatal := AsAmbiguousFIPBinding(fip.Err); fatal {
					return err
				}
				addRedeployFloatingIPPreview(&preview, fip)
				shownLostAsk = LostFIPAskSig(fip.Ask)
				if fip.Name != "" || fip.ID != "" {
					ch := fip.Choice()
					shownRedeployFIP = &ch
				}
			}
		}
		proceed, err := e.redeployGate(ctx, opts, preview)
		if err != nil {
			return err
		}
		if !proceed {
			return nil // --dry-run
		}
		if opts.GateExpectedFIP != nil && (opts.GateExpectedFIP.Name != "" || opts.GateExpectedFIP.ID != "") {
			ctx = WithExpectedFIP(ctx, *opts.GateExpectedFIP)
		} else if shownRedeployFIP != nil {
			ctx = WithExpectedFIP(ctx, *shownRedeployFIP)
		}
		if opts.Gate != nil || !opts.Yes {
			freshState, rerr := state.Read(statePath)
			if rerr != nil {
				return e.deployStateError(rerr)
			}
			if e.DeploymentView != nil {
				if cerr := CheckDeployTarget(freshState, e.Config.ProjectID); cerr != nil {
					return cerr
				}
				e.DeploymentView = freshState.ProjectView(func(id string) bool {
					return projectscope.Canonical(id) == projectscope.Canonical(e.Config.ProjectID)
				})
			}
			freshActive := freshState.ActiveComposeDeployment()
			if reconciledMatch != nil {
				if freshActive != nil {
					return ErrDeployTargetChanged
				}
				var freshAttempt *state.EngineDeployAttempt
				for _, a := range freshState.PendingEngineDeployAttempts(e.Config.ProjectID, e.deployVMName()) {
					if a.Description == reconciledMatch.attempt.Description {
						cp := a
						freshAttempt = &cp
						break
					}
				}
				if freshAttempt == nil ||
					freshAttempt.FloatingIPID != reconciledMatch.attempt.FloatingIPID ||
					freshAttempt.FloatingIP != reconciledMatch.attempt.FloatingIP {
					return ErrDeployTargetChanged
				}
				if want := opts.GateExpectedTarget; want != nil && want.Action == "update" {
					if want.Attempt != freshAttempt.Description ||
						want.AttemptFloatingIPID != freshAttempt.FloatingIPID ||
						want.AttemptFloatingIP != freshAttempt.FloatingIP {
						return ErrDeployTargetChanged
					}
				}
			} else {
				if freshActive == nil ||
					freshActive.ID != existing.ID ||
					freshActive.VMID != existing.VMID ||
					freshActive.FloatingIPID != existing.FloatingIPID ||
					freshActive.VMIP != existing.VMIP {
					return ErrDeployTargetChanged
				}
			}
			if want := opts.GateExpectedTarget; want != nil && want.Action == "update" && want.FIPSig != "" {
				wantHeld := strings.HasPrefix(want.FIPSig, "update|held|")
				if wantHeld {
					if needsFloatingIP(existing) {
						return ErrDeployTargetChanged
					}
					if existing.FloatingIPID == "" && UpdateHeldFIPSig("", existing.VMIP) != want.FIPSig {
						return ErrDeployTargetChanged
					}
				} else if !needsFloatingIP(existing) {
					return ErrDeployTargetChanged
				}
			}
			stateFile = freshState
		}
		if reconciledMatch != nil {
			// Defer committing the reconciled deploy until the final
			// floating IP verification (confirmHeldFIP / verifyVMIPReadOnly /
			// giveFloatingIP) confirms the address and binding right before
			// any write.
			pendingReconcile = reconciledMatch
		}
		expectedActiveID := existing.ID
		expectedActiveVMID := existing.VMID
		expectedActiveFIPID := existing.FloatingIPID
		expectedActiveVMIP := existing.VMIP
		reloadUpdateState = func(checkLostMarks bool) error {
			if statePath == "" {
				return nil
			}
			freshState, rerr := state.Read(statePath)
			if rerr != nil {
				return e.deployStateError(rerr)
			}
			if e.DeploymentView != nil {
				if cerr := CheckDeployTarget(freshState, e.Config.ProjectID); cerr != nil {
					return cerr
				}
			}
			freshActive := freshState.ActiveComposeDeployment()
			if pendingReconcile != nil {
				if freshActive != nil {
					return ErrDeployTargetChanged
				}
				var freshAttempt *state.EngineDeployAttempt
				for _, a := range freshState.PendingEngineDeployAttempts(e.Config.ProjectID, e.deployVMName()) {
					if a.Description == pendingReconcile.attempt.Description {
						cp := a
						freshAttempt = &cp
						break
					}
				}
				if freshAttempt == nil ||
					freshAttempt.FloatingIPID != pendingReconcile.attempt.FloatingIPID ||
					freshAttempt.FloatingIP != pendingReconcile.attempt.FloatingIP {
					return ErrDeployTargetChanged
				}
			} else {
				if freshActive == nil ||
					freshActive.ID != expectedActiveID ||
					freshActive.VMID != expectedActiveVMID ||
					freshActive.FloatingIPID != expectedActiveFIPID ||
					freshActive.VMIP != expectedActiveVMIP {
					return ErrDeployTargetChanged
				}
			}
			if checkLostMarks && !sameProjectLostFIPMarks(stateFile, freshState, e.projectOf(existing)) {
				return ErrDeployTargetChanged
			}
			*stateFile = *freshState
			if e.DeploymentView != nil {
				freshView := stateFile.ProjectView(func(id string) bool {
					return projectscope.Canonical(id) == projectscope.Canonical(e.Config.ProjectID)
				})
				*e.DeploymentView = *freshView
			}
			return nil
		}
		wantHeldSig = ""
		if opts.ExpectedTarget != nil && opts.ExpectedTarget.Action == "update" && strings.HasPrefix(opts.ExpectedTarget.FIPSig, "update|held|") {
			wantHeldSig = opts.ExpectedTarget.FIPSig
		} else if opts.GateExpectedTarget != nil && opts.GateExpectedTarget.Action == "update" && strings.HasPrefix(opts.GateExpectedTarget.FIPSig, "update|held|") {
			wantHeldSig = opts.GateExpectedTarget.FIPSig
		} else if shownHeldSig != "" {
			wantHeldSig = shownHeldSig
		}
		if !needsFloatingIP(existing) && existing.FloatingIPID != "" && (wantHeldSig != "" || reconciledMatch != nil) {
			snap := e.InspectHeldFIP(ctx, existing.FloatingIPID, existing.VMID, existing.VMIP)
			if err, fatal := AsAmbiguousFIPBinding(snap.Err); fatal {
				return err
			}
			// A failed refresh gives no evidence that the confirmed choice
			// changed. Preserve the recorded IP for a verified retry.
			if reconciledMatch == nil && existing.Status != "creating" && clerrors.Reason(snap.Err) == clerrors.CodeAPIError {
				if rerr := reloadUpdateState(true); rerr != nil {
					return rerr
				}
				return onVerificationError(e.deployNoPublicIPError(existing.VMID, existing.FloatingIPID, snap.Err))
			}
			if wantHeldSig != "" && !snap.MatchesSig(wantHeldSig) {
				return ErrDeployTargetChanged
			}
			if canUseHeldIP && snap.Checked && snap.IPAddress != "" {
				existing.VMIP = snap.IPAddress
			}
			if rerr := reloadUpdateState(true); rerr != nil {
				return rerr
			}
		}
		approvedLostAsk = ""
		if opts.ExpectedTarget != nil {
			approvedLostAsk = opts.ExpectedTarget.LostFIPAsk
		} else if opts.GateExpectedTarget != nil {
			approvedLostAsk = opts.GateExpectedTarget.LostFIPAsk
		} else if shownLostAsk != "" {
			approvedLostAsk = shownLostAsk
		}
		if needsFloatingIP(existing) && (reconciledMatch != nil || opts.Gate != nil || !opts.Yes || approvedLostAsk != "") {
			receiptState := e.deployReadState(stateFile)
			receiptProject := e.projectOf(existing)
			if e.DeploymentView != nil {
				receiptProject = projectscope.Canonical(receiptProject)
			}
			fip := e.InspectVMFloatingIP(ctx, e.projectOf(existing), receiptProject, existing.VMID, existing.VMName, existing.FloatingIPID, receiptState)
			if err := checkDeployFIPConsent(ctx, fip, approvedLostAsk); err != nil {
				return err
			}
			if rerr := reloadUpdateState(true); rerr != nil {
				return rerr
			}
		}
		if opts.OnVMAccepted != nil && existing.VMID != "" {
			if err := opts.OnVMAccepted(ctx, existing.VMID); err != nil {
				return clerrors.Wrap(clerrors.CodeConfigInvalid,
					i18n.Tf("could not record accepted VM %q before redeploy", "не удалось записать ID ВМ %q перед повторным развёртыванием", existing.VMID),
					i18n.T("Check access to the state directory before retrying.", "Проверьте доступ к каталогу состояния перед повтором."),
					err)
			}
		}
	}

	// An existing VM needs the key for SSH from here on; a new one gets it
	// in provisionVM after consent, so --dry-run leaves no key behind.
	if !isNewDeploy {
		if err := e.EnsureSSHKey(); err != nil {
			return err
		}
	}

	// A dry run of a new VM without an access key shows the preview of what
	// is known, the missing settings named in it, as the tool's own dry run
	// does: the key is needed to create, not to look (D31, REL12-7; it was
	// AUTH_REQUIRED).
	if isNewDeploy && opts.DryRun && opts.Gate != nil && (e.Config.KeyID == "" || e.Config.Secret == "") {
		_, err := opts.Gate(ctx, nil)
		return err
	}

	// A new VM needs the project, and that is a setting to fix, not a cloud
	// answer: refuse before the key is exchanged for a token, as every
	// other project command does (tools engineFor) — behind a dead proxy
	// the exchange gave API_UNREACHABLE (exit 1) instead (release audit,
	// REL-8). With no key either, the key is named first (AUTH_REQUIRED):
	// the provider refuses it with no request.
	if isNewDeploy && e.Config.ProjectID == "" {
		if (e.Config.KeyID == "" || e.Config.Secret == "") && e.Auth != nil {
			if _, err := e.Auth.Token(ctx); err != nil {
				return err
			}
		}
		return clerrors.ProjectRequired()
	}
	// Nor without an image or a zone: settings too, refused before the
	// token as the project is (D48).
	if isNewDeploy {
		if err := e.DeployInputError(); err != nil {
			return err
		}
		if err := CheckUserAuthorizedKeys(e.StateDir); err != nil {
			return err
		}
	}

	// Step 1: Auth (must happen before any API calls).
	e.Printer.Step(1, totalSteps, i18n.T("Authenticating...", "Аутентификация..."))
	tok, err := e.Auth.Token(ctx)
	if err != nil {
		return err
	}
	if ts, ok := e.Cloud.(interface{ SetToken(string) }); ok {
		ts.SetToken(tok.Value)
	}
	e.Printer.StepDone(i18n.T("IAM token valid", "Токен IAM действителен"))

	// Step 2: Analyze.
	e.Printer.Step(2, totalSteps, i18n.T("Analyzing compose file...", "Разбор compose-файла..."))
	e.Printer.StepDone(i18n.Tf("%d service(s), %d exposed port(s), hash=%s", "сервисов: %d, открытых портов: %d, хеш=%s",
		len(project.Services), len(project.Ports)+len(project.UDPPorts), project.Hash[:12]))
	for _, w := range project.Warnings {
		e.Printer.Warning(w)
	}

	// Determine region.
	region := opts.Region
	if region == "" {
		region = e.Config.Region
	}

	var rec state.DeploymentRecord
	opts.Result.Action = "updated"
	if isNewDeploy {
		opts.Result.Action = "created"
	}
	defer func() { opts.Result.Record = rec }()
	if isNewDeploy {
		// Step 3: Provision.
		rec, err = e.provisionVM(ctx, opts, stateFile, statePath, project, region)
		if err == errDryRun {
			return nil
		}
		if vmID := rec.VMID; vmID != "" {
			defer func() { retErr = e.vmLeftRunning(caller, retErr, vmID) }()
		}
		if err != nil {
			return err
		}
	}
	// From here every step ends with the bound of the deploy (D69); the
	// create of the VM above does not: a create cut midway is a VM
	// without a record.
	ctx, cancel := e.bounded(ctx)
	defer cancel()
	if !isNewDeploy {
		e.Printer.Step(3, totalSteps, i18n.T("Reusing existing VM...", "Используется существующая ВМ..."))
		e.phase = "vm"
		// Records from before v1.0.1 have no names: they are looked up
		// once and saved with the record.
		rec, err = e.checkedNames(ctx, *existing, nil, true)
		if err != nil {
			return err
		}
		// Preserve the last deployed identity on legacy "running" records
		// without DeployedHash until SSH succeeds and status moves to
		// "deploying": otherwise a pre-SSH failure (such as FIP verification)
		// persists the new un-uploaded ComposeHash on a "running" record and
		// causes the next Deploy without --force to report UpToDate.
		if rec.Status != "running" || rec.DeployedHash != "" {
			rec.ComposeHash = project.Hash
		}
		rec.ComposePath = composePath(opts.ComposeFile)
		rec.ExposedPorts = project.Ports
		rec.UpdatedAt = clock.Now()
		// A deploy whose bound came while the VM was created left it
		// creating: wait for it before its floating IP and SSH.
		if existing.Status == "creating" {
			awaitStatePath := statePath
			if pendingReconcile != nil {
				awaitStatePath = ""
			}
			if err := e.awaitCreated(ctx, &rec, stateFile, awaitStatePath); err != nil {
				return err
			}
			// A boot FIP recorded before the VM became active is not
			// confirmed attached yet; verify or attach it below.
			if rec.FloatingIPID != "" {
				rec.VMIP = ""
				rec.FloatingIPUnconfirmed = true
			}
		}
		needStrictFIP := reconciledMatch != nil || rec.FloatingIPUnconfirmed || rec.SSHHostKeyFingerprint == ""

		var acceptedDown bool
		fipCtx := context.WithValue(ctx, acceptedDownKey{}, &acceptedDown)
		if rec.VMIP == "" && rec.VMID != "" {
			committed := pendingReconcile == nil
			fipVerified := false
			beforeWrite := func(commitView func(), answered bool) error {
				if commitView != nil {
					commitView()
				}
				fipVerified = true
				if pendingReconcile != nil {
					toCommit := rec
					if err := e.commitReconciledDeploy(stateFile, statePath, toCommit, pendingReconcile.attempt); err != nil {
						return &preWriteCommitError{err: err}
					}
					pendingReconcile = nil
					committed = true
					return nil
				}
				if answered && statePath != "" {
					if werr := state.Write(statePath, stateFile); werr != nil {
						return &preWriteCommitError{err: e.deployStateError(werr)}
					}
				}
				return nil
			}
			reloadState := func() error {
				if err := reloadUpdateState(true); err != nil {
					if stderrors.Is(err, ErrDeployTargetChanged) {
						return err
					}
					return &preWriteCommitError{err: err}
				}
				return nil
			}
			fipCtx = withFIPConsentHooks(fipCtx, approvedLostAsk, beforeWrite, reloadState)

			if rec.FloatingIPID != "" {
				pin := heldFIPPin{sig: wantHeldSig, beforeAttach: reloadState}
				if wantHeldSig != "" {
					pin.ip = existing.VMIP
				}
				fipCtx = context.WithValue(fipCtx, heldFIPPinKey{}, pin)
			}
			ferr := e.recoverFloatingIP(fipCtx, &rec, stateFile, statePath, existing.Status == "creating")
			if err, fatal := AsAmbiguousFIPBinding(ferr); fatal {
				return err
			}
			if _, changed := AsFIPChoiceChanged(ferr); changed {
				return ferr
			}
			if _, ask := floatingip.AsAsk(ferr); ask {
				return ferr
			}
			if cerr, ok := asPreWriteCommitError(ferr); ok {
				return cerr
			}
			if stderrors.Is(ferr, ErrDeployTargetChanged) {
				return ferr
			}
			if isFIPCheckError(ferr) || isAuthLookupErr(ferr) {
				return ferr
			}

			if ferr != nil || rec.VMIP == "" {
				rec.FloatingIPUnconfirmed = true
			} else if acceptedDown {
				rec.FloatingIPUnconfirmed = false
			} else if needStrictFIP || existing.Status == "creating" {
				rec.FloatingIPUnconfirmed = true
			}
			rec.UpdatedAt = clock.Now()
			if !committed {
				// A held address from a pending create stays resumable on
				// verification failure unless consent pins the last snapshot.
				if ferr != nil && (rec.FloatingIPID == "" || wantHeldSig != "" || ctx.Err() != nil) {
					return ferr
				}
				if !fipVerified {
					if rec.VMIP == "" && ferr == nil {
						return e.deployNoPublicIPError(rec.VMID, rec.FloatingIPID, nil)
					}
					if rerr := reloadState(); rerr != nil {
						return rerr
					}
				}
				if err := e.commitReconciledDeploy(stateFile, statePath, rec, pendingReconcile.attempt); err != nil {
					return err
				}
			}
			if rec.FloatingIPID != "" {
				rs, rp, cp, _ := e.deployAddressState(stateFile, e.projectOf(&rec))
				floatingip.ForgetByID(rs, rp, rec.FloatingIPID)
				cp()
			}
			stateFile.UpsertDeployment(rec)
			if ferr != nil {
				if ctx.Err() != nil {
					_ = state.Write(statePath, stateFile)
					return ferr
				}
				return e.writeDecided(statePath, stateFile, ferr)
			}
			_ = state.Write(statePath, stateFile)
		} else if rec.VMID != "" && rec.VMIP != "" {
			ferr := e.verifyExistingVMFloatingIP(fipCtx, &rec, false)
			if ferr != nil {
				if pendingReconcile != nil || isAuthLookupErr(ferr) {
					return ferr
				}
				var going *InProgress
				rec.FloatingIPUnconfirmed = true
				rec.UpdatedAt = clock.Now()
				if ctx.Err() != nil || stderrors.As(ferr, &going) {
					stateFile.UpsertDeployment(rec)
					_ = state.Write(statePath, stateFile)
					return ferr
				}
				if strings.TrimSpace(rec.ExpectedVMIP) == "" {
					rec.ExpectedVMIP = strings.TrimSpace(rec.VMIP)
				}
				rec.VMIP = ""
				stateFile.UpsertDeployment(rec)
				return e.writeDecided(statePath, stateFile, ferr)
			}
			if rerr := reloadUpdateState(true); rerr != nil {
				return rerr
			}
			rec.ExpectedVMIP = ""
			if acceptedDown || needStrictFIP {
				rec.FloatingIPUnconfirmed = !acceptedDown
				rec.UpdatedAt = clock.Now()
			}
			if pendingReconcile != nil {
				if err := e.commitReconciledDeploy(stateFile, statePath, rec, pendingReconcile.attempt); err != nil {
					return err
				}
			} else if acceptedDown || needStrictFIP {
				stateFile.UpsertDeployment(rec)
				_ = state.Write(statePath, stateFile)
			}
		}
		if rec.VMIP == "" {
			return e.deployNoPublicIPError(rec.VMID, rec.FloatingIPID, nil)
		}
		// An earlier run may have stopped before the ports were opened, or
		// the compose file publishes new ones: open what is missing. Records
		// from before security_group_id existed have no group to open in.
		if rec.SecurityGroupID != "" {
			e.openPorts(ctx, e.projectOf(&rec), rec.SecurityGroupID, project.Ports, project.UDPPorts, opts.Cidr, &rec)
			stateFile.UpsertDeployment(rec)
			_ = state.Write(statePath, stateFile)
		}
		if rec.VMIP != "" {
			e.Printer.StepDone(i18n.Tf("VM %s at %s", "ВМ %s, адрес %s", vmText(&rec), rec.VMIP))
		}
	}

	if rec.VMIP == "" {
		e.decided = true
		return e.deployNoPublicIPError(rec.VMID, rec.FloatingIPID, nil)
	}

	// Step 4: Deploy — SSH connect, upload, compose up.
	e.Printer.Step(4, totalSteps, i18n.T("Deploying application...", "Развёртывание приложения..."))

	maxRetries := sshMaxRetries
	switch {
	case isNewDeploy:
	case rec.SSHHostKeyFingerprint == "" && unfinishedStatuses[existing.Status]:
		// The VM this deploy created, which no run has reached over SSH
		// yet: a bound of an MCP call ended the earlier run while it was
		// created. It is a new VM, with the limit the CLI gives it in one
		// call (FB171-1, D80).
	case rec.SSHHostKeyFingerprint == "":
		// Never reached over SSH (an earlier run timed out, or a VM made by
		// vm create): it may be booting again after a reboot from the console.
		maxRetries = sshMaxRetries / 2
	default:
		maxRetries = 12 // existing VM should be ready quickly
	}

	sshUserForConnect, err := sshUserOf(&rec)
	if err != nil {
		return err
	}

	// A wait for SSH a bound ended goes on (D80): its attempts and its
	// start are the record's, not the call's, so the wait of deploy over
	// MCP ends and says why as one call of the CLI does.
	if rec.SSHWait == nil {
		rec.SSHWait = &state.SSHWait{Since: clock.Now(), Limit: maxRetries}
	}
	if err := e.waitForSSH(ctx, rec.VMIP, sshUserForConnect, rec.SSHHostKeyFingerprint, rec.SSHWait); err != nil {
		// An error at the bound — a connect cut by its deadline too — is
		// the deploy in progress, as its answer says (atBound).
		err = e.atBound(caller, err)
		var going *InProgress
		switch {
		case stderrors.As(err, &going):
			// Not a timeout: deploy goes on, and its record says so, as
			// the answer does — logs and verify answer DEPLOY_IN_PROGRESS
			// (D76). A running deployment stays running. Past the first
			// minutes of the wait the answer says why SSH may never answer,
			// as the CLI does (D80).
			keepUnfinished(&rec)
			if clock.Since(rec.SSHWait.Since) >= e.timings().SSHSlowNote {
				going.Note = sshSlowText(rec.VMIP, rec.SSHWait.Limit)
			}
		case caller.Err() != nil:
			// Cancelled (the MCP client, Ctrl-C): not the end of the wait
			// either. The record stays unfinished with its wait, and the
			// next deploy goes on counting (FB171-2).
			keepUnfinished(&rec)
		default:
			// The status says which: a refused key or a changed host key
			// is not a timeout, and a re-run will not fix it (QA r4 Q7).
			rec.SSHWait = nil
			rec.Status = "ssh_timeout"
			switch clerrors.Reason(err) {
			case clerrors.CodeSSHAuthFailed:
				rec.Status = "ssh_auth_failed"
			case clerrors.CodeSSHHostKeyChanged:
				rec.Status = "ssh_host_key_changed"
			case clerrors.CodeSSHHostKeyUnsupported:
				rec.Status = "ssh_host_key_unsupported"
			}
		}
		rec.UpdatedAt = clock.Now()
		stateFile.UpsertDeployment(rec)
		return e.writeDecided(statePath, stateFile, err)
	}
	rec.SSHWait = nil
	defer e.Deployer.Close()

	// Store host key fingerprint on first connect, and save it now: a
	// failure further on must not reopen trust-on-first-use. Until compose
	// up succeeds the record is "deploying", so a re-run with the same
	// compose file retries instead of answering "No changes".
	if rec.SSHHostKeyFingerprint == "" {
		rec.SSHHostKeyFingerprint = e.Deployer.HostKeyFingerprint()
	}
	rec.ComposeHash = project.Hash
	rec.FloatingIPUnconfirmed = false
	rec.Status = "deploying"
	rec.UpdatedAt = clock.Now()
	stateFile.UpsertDeployment(rec)
	if err := state.Write(statePath, stateFile); err != nil {
		e.decided = true
		return e.deployStateError(err)
	}

	// Install Docker if the image has none (Ubuntu/Debian chosen by init).
	if err := e.prepareDocker(ctx, rec.VMIP, sshUserForConnect, rec.SSHHostKeyFingerprint); err != nil {
		// One decision for the record and the answer, as for SSH: at the
		// bound the record stays deploying (unfinished, D76) and the answer
		// says so; a failure before it is docker_failed both ways (FB171-4).
		err = e.atBound(caller, err)
		var going *InProgress
		if !stderrors.As(err, &going) && ctx.Err() == nil {
			rec.Status = "docker_failed"
			rec.UpdatedAt = clock.Now()
			stateFile.UpsertDeployment(rec)
			return e.writeDecided(statePath, stateFile, err)
		}
		e.decided = true
		return err
	}
	e.Printer.StepDone(i18n.T("SSH connected, docker compose ready", "SSH подключён, docker compose готов"))

	// Upload the exact verified Compose snapshot read before waiting for
	// VM/SSH/Docker so disk edits during the wait cannot swap uploaded bytes
	// or desync DeployedHash.
	composeData := project.Raw

	files := []deploy.FileEntry{
		{RemotePath: remoteComposeFile, Content: composeData},
	}
	e.phase = "upload"
	if err := e.Deployer.Upload(ctx, files); err != nil {
		// One decision for the record and the answer, as for Docker: at the
		// bound or cancelled the record stays deploying (D76); a failure
		// before it is upload_failed both ways (D87, R-51).
		err = e.atBound(caller, err)
		var going *InProgress
		if stderrors.As(err, &going) || ctx.Err() != nil {
			e.decided = true
			return err
		}
		rec.Status = "upload_failed"
		rec.UpdatedAt = clock.Now()
		stateFile.UpsertDeployment(rec)
		return e.writeDecided(statePath, stateFile, clerrors.Wrap(clerrors.CodeUploadFailed,
			i18n.T("uploading the compose file to the VM failed", "не удалось загрузить compose-файл на ВМ"),
			i18n.T("Run 'evo deploy' again: it uploads the file again.", "Повторите 'evo deploy': он загрузит файл заново."),
			err))
	}

	// Run docker compose up: a stage on the VM, apart from this session
	// (vmstage, D69 variant C) — pulling images takes minutes, and the end
	// of the session (the budget of an MCP call, a lost connection) does
	// not cut it; the next deploy reads it. Its input is the compose file:
	// a stage done for this one is not run again. The last lines go with a
	// failure in every mode: with --json the output goes nowhere else
	// (#558). They are the workload's words: the tool marks the field
	// untrusted.
	composeUp := fmt.Sprintf("cd %s && docker compose -f docker-compose.yml up -d", remoteComposeDir)
	// --force (force) runs compose up again with the same compose file, as
	// it did before the stage: the stage done for this input is not taken
	// for it. Its repeat after the bound goes without force (the tool's
	// next_args) and takes the stage this one started.
	composeInput := stageInput(composeUp, string(composeData))
	st, err := e.runStage(ctx, "compose-up", composeInput, composeUp, time.Time{}, opts.Force)
	if err == nil && st.State == "failed" {
		err = fmt.Errorf(i18n.T("exit status %d", "код завершения %d"), st.Exit)
	}
	if err != nil {
		// At the bound or cancelled the record stays deploying (D76), as
		// for the upload and Docker: the next deploy takes the stage on.
		err = e.atBound(caller, err)
		var going *InProgress
		if stderrors.As(err, &going) || ctx.Err() != nil {
			e.decided = true
			return err
		}
		// Over, not in progress: compose_failed with its own reason, one
		// decision for the record and the answer (D87, R-51). logs reads
		// the services then; a re-run runs compose up again.
		ce := clerrors.Wrap(clerrors.CodeComposeFailed,
			i18n.T("docker compose up failed", "docker compose up завершился ошибкой"),
			i18n.T("Check your compose file; logs shows the services' logs (none if compose up started no container).",
				"Проверьте compose-файл; logs покажет журналы сервисов (их нет, если compose up не запустил ни одного контейнера)."),
			err)
		if out := lastLines(st.LogTail, composeTailLines); out != "" {
			ce.Details = map[string]any{"output": out}
			ce.Hint += i18n.T(" The last lines of docker compose up are in output.", " Последние строки docker compose up — в output.")
		}
		rec.Status = "compose_failed"
		rec.UpdatedAt = clock.Now()
		stateFile.UpsertDeployment(rec)
		return e.writeDecided(statePath, stateFile, ce)
	}
	e.Printer.StepDone(i18n.T("Application deployed", "Приложение развёрнуто"))

	// Update state to running: compose up finished with this file.
	rec.Status, rec.ComposeHash, rec.DeployedHash = "running", project.Hash, project.Hash
	rec.UpdatedAt = clock.Now()
	stateFile.UpsertDeployment(rec)
	if err := state.Write(statePath, stateFile); err != nil {
		return e.deployStateError(err)
	}

	// Step 5: Verify.
	var results []verify.ProbeResult
	e.Printer.Step(5, totalSteps, i18n.T("Verifying health...", "Проверка работоспособности..."))
	e.phase = "verify"
	if len(project.Ports) > 0 {
		// Give containers a moment to start.
		t := e.timings()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(t.SettleDelay):
		}
		probe := e.Probe
		if probe == nil {
			probe = verify.Check
		}
		results = probe(ctx, rec.VMIP, project.Ports, t.VerifyTimeout)
		e.printVerifyResults(results, rec.VMIP)
	} else {
		e.Printer.StepDone(i18n.T("No exposed ports to verify", "Открытых портов нет, проверять нечего"))
	}

	// --json: the result on stdout, as destroy and status give it (QA r4
	// Q1: "evo deploy --yes --json > deploy.json" in docs/exit-codes.md).
	if e.Printer.IsJSON() {
		out := map[string]any{
			"status": "deployed", "vm_id": rec.VMID, "vm_ip": rec.VMIP,
			"project_id": e.projectOf(&rec), "region": rec.Region, "flavor": rec.VMFlavor,
			"ports": rec.ExposedPorts, "verify": results,
		}
		if len(opts.Result.NetworkWarnings) > 0 {
			out["warnings"] = opts.Result.NetworkWarnings
			out["_untrusted"] = []string{"warnings"}
		}
		if len(e.portsOnlyFromGroups) > 0 {
			// Not open to the source of the deploy: said apart from ports.
			out["ports_open_only_to_groups"] = e.portsOnlyFromGroups
		}
		for k, v := range map[string]string{"vm_name": rec.VMName, "zone_name": rec.ZoneName, "flavor_name": rec.FlavorName} {
			if v != "" {
				out[k] = v
			}
		}
		return e.Printer.JSON(out)
	}
	e.Printer.Success("")
	e.Printer.Success(i18n.Tf("Deployment complete! VM IP: %s", "Готово! IP ВМ: %s", rec.VMIP))
	return nil
}

// redeployGate asks for consent to update the existing VM (p): through
// opts.Gate, else confirm.Ask (--dry-run: the preview only).
func (e *Engine) redeployGate(ctx context.Context, opts DeployOptions, p confirm.Preview) (bool, error) {
	if opts.Gate != nil {
		return opts.Gate(ctx, &p)
	}
	return confirm.Ask(ctx, p, e.confirmOptions(opts.Yes, opts.DryRun, opts.NonInteractive))
}

// DeployUpdate is what deploy does in a directory that already has a
// deployment: it updates that deployment's VM, after consent (spec REQ-12),
// or does nothing when the same compose file runs there.
type DeployUpdate struct {
	state   *state.File
	compose *compose.Project
	// Deployment is the record deploy updates.
	Deployment state.DeploymentRecord
	// ProjectID is the project of its VM.
	ProjectID string
	// ComposeChanged: the compose file is not the one deployed; nil when
	// it cannot be read (deploy stops on it then).
	ComposeChanged *bool
	// Unchanged: the same compose file is running there and force is off —
	// deploy has nothing to do, and asks nothing.
	Unchanged bool
	// Creates are the billable resources the update makes: a floating IP
	// for a VM that has no public address.
	Creates []string
	// AttemptDescription is set when this update target came from a pending
	// Engine.Deploy attempt receipt rather than an already-recorded deployment.
	AttemptDescription  string
	AttemptFloatingIPID string
	AttemptFloatingIP   string
}

func (e *Engine) deployStateError(err error) error {
	if e.DeploymentView != nil {
		return state.UnavailableError(err)
	}
	return err
}

func (e *Engine) deployReadState(full *state.File) *state.File {
	if e.DeploymentView != nil {
		return e.DeploymentView
	}
	return full
}

// DeployUpdateOf is what deploy would do with the deployment of this
// directory (force: redeploy an unchanged compose file), nil when there is
// none — or the state cannot be read: deploy creates a VM or stops then.
// Reads the state and the compose file only; the deploy tool answers it
// without confirmed=true.
// DeployUpdateOf returns what deploy would update from local state only.
func (e *Engine) DeployUpdateOf(force bool) *DeployUpdate {
	sf, err := e.ReadDeploymentView()
	if err != nil || sf.ActiveComposeDeployment() == nil {
		return nil
	}
	return e.deployUpdateFrom(sf, force, nil)
}

func (e *Engine) deployUpdateFrom(sf *state.File, force bool, project *compose.Project) *DeployUpdate {
	existing := sf.ActiveComposeDeployment()
	if existing == nil {
		return nil
	}
	u := &DeployUpdate{state: sf, Deployment: *existing, ProjectID: e.projectOf(existing), Creates: redeployCreates(existing)}
	if project == nil {
		if parsed, err := e.parseCompose(e.Config.ComposeFile); err == nil {
			project = parsed
		}
	}
	if project != nil {
		u.compose = project
		changed := existing.ComposeHash != project.Hash
		u.ComposeChanged = &changed
		// As Deploy skips it: a record of another project is refused
		// before, so it is not "unchanged".
		otherProject := e.OutsideDeployProject(existing)
		u.Unchanged = existing.UpToDate(project.Hash) && !force && !otherProject
	}
	return u
}

// ParseComposeSnapshot parses the configured Compose file once using the
// engine's privacy rules so preview and consent bind to one verified snapshot.
func (e *Engine) ParseComposeSnapshot() (*compose.Project, error) {
	return e.parseCompose(e.Config.ComposeFile)
}

// PlannedVMName returns the VM name deploy would create for this directory.
func (e *Engine) PlannedVMName() string {
	return e.deployVMName()
}

// HasPendingDeployAttempts reports whether the folder's state holds an
// unresolved Engine.Deploy attempt for the active project and VM name.
func (e *Engine) HasPendingDeployAttempts() bool {
	sf, err := e.ReadDeploymentView()
	if err != nil || sf.ActiveComposeDeployment() != nil {
		return false
	}
	return len(sf.PendingEngineDeployAttempts(e.Config.ProjectID, e.deployVMName())) > 0
}

// ResolveDeployUpdate returns what deploy would update: either the existing
// active Compose deployment, or a VM from a pending Engine.Deploy attempt
// that has become visible in the cloud. Strictly read-only: never writes
// state or clears receipts. Local state read errors are returned so callers
// never fall through to a create preview when state cannot be read.
func (e *Engine) ResolveDeployUpdate(ctx context.Context, force bool) (*DeployUpdate, error) {
	return e.ResolveDeployUpdateWithCompose(ctx, force, nil)
}

// ResolveDeployUpdateWithCompose resolves the update target using a single
// pre-parsed Compose snapshot when provided so preview metadata and consent
// hashes always match one read.
func (e *Engine) ResolveDeployUpdateWithCompose(ctx context.Context, force bool, project *compose.Project) (*DeployUpdate, error) {
	sf, err := e.ReadDeploymentView()
	if err != nil {
		return nil, e.deployStateError(err)
	}
	if sf.ActiveComposeDeployment() != nil {
		return e.deployUpdateFrom(sf, force, project), nil
	}
	projectID := e.Config.ProjectID
	vmName := e.deployVMName()
	pending := sf.PendingEngineDeployAttempts(projectID, vmName)
	if len(pending) == 0 {
		return nil, nil
	}
	lctx, cancel := context.WithTimeout(ctx, PreviewLookupTimeout)
	defer cancel()
	match, err := e.resolvePendingDeployAttempt(lctx, sf, projectID, vmName)
	if err != nil {
		return nil, err
	}
	if project == nil {
		if p, perr := e.parseCompose(e.Config.ComposeFile); perr == nil {
			project = p
		}
	}
	rec := e.reconciledDeployRecord(match, project, e.Config.ComposeFile, e.Config.Region, e.Config.Flavor)
	changed := true
	if project != nil && match.attempt.ComposeHash != "" {
		changed = match.attempt.ComposeHash != project.Hash
	}
	return &DeployUpdate{
		state:               sf,
		compose:             project,
		Deployment:          rec,
		ProjectID:           e.projectOf(&rec),
		ComposeChanged:      &changed,
		Creates:             redeployCreates(&rec),
		AttemptDescription:  match.attempt.Description,
		AttemptFloatingIPID: match.attempt.FloatingIPID,
		AttemptFloatingIP:   match.attempt.FloatingIP,
	}, nil
}

type pendingDeployMatch struct {
	attempt state.EngineDeployAttempt
	vm      *provision.VM
}

func (e *Engine) resolvePendingDeployTarget(ctx context.Context, sf *state.File, project *compose.Project, opts DeployOptions) (*state.DeploymentRecord, *pendingDeployMatch, error) {
	projectID := e.Config.ProjectID
	vmName := e.deployVMName()
	if len(sf.PendingEngineDeployAttempts(projectID, vmName)) == 0 {
		return nil, nil, nil
	}
	match, err := e.resolvePendingDeployAttempt(ctx, sf, projectID, vmName)
	if err != nil {
		return nil, nil, err
	}
	rec := e.reconciledDeployRecord(match, project, opts.ComposeFile, firstNonEmpty(opts.Region, e.Config.Region), firstNonEmpty(opts.Flavor, e.Config.Flavor))
	return &rec, match, nil
}

// resolvePendingDeployAttempt reconciles pending Engine.Deploy attempts in
// read-only mode by reading the project's VM list once under ctx and checking
// for the recorded attempt marker. Cancellation and list errors are returned
// directly rather than swallowed.
func (e *Engine) resolvePendingDeployAttempt(ctx context.Context, sf *state.File, projectID, vmName string) (*pendingDeployMatch, error) {
	pendingAttempts := sf.PendingEngineDeployAttempts(projectID, vmName)
	if len(pendingAttempts) == 0 {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if e.Auth == nil || e.Cloud == nil {
		return nil, pendingDeployUnresolvedError(vmName, pendingAttempts[0])
	}
	tok, err := e.Auth.Token(ctx)
	if err != nil {
		return nil, err
	}
	if ts, ok := e.Cloud.(interface{ SetToken(string) }); ok {
		ts.SetToken(tok.Value)
	}
	vms, err := e.Cloud.ListVMsInProject(pager.InventoryRead(ctx), projectID)
	if err != nil {
		if ctx.Err() != nil {
			if stderrors.Is(err, ctx.Err()) {
				return nil, err
			}
			return nil, ctx.Err()
		}
		return nil, clerrors.Wrap(clerrors.Reason(err),
			i18n.Tf("could not read project VMs to check pending deploy attempt for %q: %v",
				"не удалось прочитать список ВМ проекта для проверки незавершённой попытки deploy %q: %v", vmName, err),
			i18n.T("Check network connectivity and credentials, then retry.",
				"Проверьте сеть и учётные данные, затем повторите."),
			err)
	}
	for _, a := range pendingAttempts {
		since := a.StartedAt
		if since.IsZero() {
			since = clock.Now().Add(-24 * time.Hour)
		}
		found := provision.MatchCreatedVM(vms, projectID, vmName, since, a.Description)
		if found != nil {
			// If the receipt has no full CreatedBy record to preserve, refuse a
			// different owner rather than overwriting the VM creator.
			if a.CreatedBy == nil && a.Owner != "" && a.Owner != e.Maker().VMAccessOwner() {
				return nil, clerrors.New(clerrors.CodeConfigInvalid,
					i18n.T("a pending VM creation attempt in this folder belongs to another profile; the receipt was kept",
						"незавершённая попытка создания ВМ в этой папке принадлежит другому профилю; квитанция сохранена"),
					i18n.T("Select the original profile that started the deploy and run 'evo deploy' again.",
						"Выберите исходный профиль, запустивший deploy, и повторите 'evo deploy'."))
			}
			return &pendingDeployMatch{attempt: a, vm: found}, nil
		}
	}
	return nil, pendingDeployUnresolvedError(vmName, pendingAttempts[0])
}

func pendingDeployUnresolvedError(vmName string, a state.EngineDeployAttempt) error {
	fipNoteEN, fipNoteRU := "", ""
	if a.FloatingIPID != "" {
		addr := firstNonEmpty(a.FloatingIP, a.FloatingIPID)
		fipNoteEN = fmt.Sprintf(" (held floating IP %q, id %q)", addr, a.FloatingIPID)
		fipNoteRU = fmt.Sprintf(" (удерживается floating IP %q, id %q)", addr, a.FloatingIPID)
	}
	return clerrors.New(clerrors.CodeVMProvisionFailed,
		i18n.Tf("previous VM creation attempt for %s%s still has an unknown outcome; no new VM was requested",
			"исход предыдущей попытки создания ВМ %s%s всё ещё неизвестен; новая ВМ не запрашивалась", vmName, i18n.T(fipNoteEN, fipNoteRU)),
		i18n.T("Check the VM list ('evo vm list') and 'evo doctor' before retrying 'evo deploy'. If the VM was never created, inspect with 'evo cleanup receipts' and close the receipt explicitly with 'evo cleanup resolve'.",
			"Проверьте список ВМ ('evo vm list') и 'evo doctor' перед повтором 'evo deploy'. Если ВМ так и не создалась, просмотрите квитанцию ('evo cleanup receipts') и закройте её явно через 'evo cleanup resolve'."))
}

func (e *Engine) reconciledDeployRecord(match *pendingDeployMatch, project *compose.Project, composeFile, region, flavor string) state.DeploymentRecord {
	a := match.attempt
	vm := match.vm
	createdAt := a.StartedAt
	if createdAt.IsZero() {
		createdAt = vm.CreatedAt
	}
	if createdAt.IsZero() {
		createdAt = clock.Now()
	}
	creator := a.CreatedBy
	if creator == nil {
		creator = e.Maker()
	}
	status := "creating"
	if provision.VMFailed(vm.Status) {
		status = "error"
	}
	vmIP := firstNonEmpty(vm.PublicIP, a.FloatingIP)
	rec := state.DeploymentRecord{
		ID:                    vm.ID,
		VMID:                  vm.ID,
		VMIP:                  vmIP,
		FloatingIPID:          a.FloatingIPID,
		FloatingIPOwned:       a.FloatingIPID != "",
		FloatingIPUnconfirmed: a.FloatingIPID != "" || vmIP != "",
		ProjectID:             a.ProjectID,
		CreatedBy:             creator,
		VMFlavor:              firstNonEmpty(a.VMFlavor, flavor),
		Region:                firstNonEmpty(a.Region, region),
		VMName:                firstNonEmpty(vm.Name, a.VMName),
		ZoneName:              a.ZoneName,
		FlavorName:            a.FlavorName,
		SSHUser:               a.SSHUser,
		SecurityGroupID:       a.SecurityGroupID,
		SecurityGroupName:     a.SecurityGroupName,
		Status:                status,
		ComposePath:           a.ComposePath,
		ComposeHash:           a.ComposeHash,
		CreatedAt:             createdAt,
		UpdatedAt:             clock.Now(),
	}
	if project != nil {
		rec.ExposedPorts = project.Ports
	}
	return rec
}

func (e *Engine) checkDeployRecordConflict(stateFile *state.File, rec state.DeploymentRecord, projectID string) error {
	prior := stateFile.FindDeployment(rec.ID)
	if prior == nil {
		return nil
	}
	otherProject := prior.ProjectID != "" && projectscope.Canonical(prior.ProjectID) != projectscope.Canonical(projectID)
	otherVM := prior.VMID != "" && prior.VMID != rec.VMID
	protectedBinding := prior.VMAccessID(prior.ProjectID, prior.CreatedBy) != "" &&
		(prior.ProjectID != rec.ProjectID || prior.Source != rec.Source || prior.VMID != rec.VMID)
	if otherProject || otherVM || protectedBinding {
		return e.deployRecordConflictError(rec.VMID)
	}
	return nil
}

func (e *Engine) deployRecordConflictError(vmID string) error {
	return clerrors.New(clerrors.CodeVMProvisionFailed,
		i18n.Tf("VM %q was created, but its deployment record could not be saved", "ВМ %q создана, но записать развёртывание не удалось", vmID),
		i18n.T("Ask the server operator to reconcile the billed VM in the deployment state.", "Попросите оператора сервера сверить оплачиваемую ВМ с записями состояния."))
}

func (e *Engine) commitReconciledDeploy(stateFile *state.File, statePath string, rec state.DeploymentRecord, attempt state.EngineDeployAttempt) error {
	if err := e.checkDeployRecordConflict(stateFile, rec, rec.ProjectID); err != nil {
		return err
	}
	if !stateFile.TryUpsertDeployment(rec) {
		return e.deployRecordConflictError(rec.VMID)
	}
	stateFile.ForgetDeployAttempt(attempt.Description)
	if rec.FloatingIPID != "" {
		floatingip.ForgetByID(stateFile, rec.ProjectID, rec.FloatingIPID)
	}
	if werr := state.Write(statePath, stateFile); werr != nil {
		return clerrors.Wrap(clerrors.CodeVMProvisionFailed,
			i18n.Tf("VM %q was created, but the state file could not be saved", "ВМ %q создана, но файл state не удалось сохранить", rec.VMID),
			i18n.Tf("VM %q is running and billed. Delete it in the Cloud.ru console, or fix the state file problem and record it there.",
				"ВМ %q работает и тарифицируется. Удалите её в консоли Cloud.ru или устраните проблему с файлом state и запишите ВМ туда.", rec.VMID),
			e.deployStateError(werr))
	}
	return nil
}

// DeployAddressAsked is the question a deploy of this directory asks
// before it reserves a floating IP: the address an earlier run asked for
// with no answer is not listed now (floatingip.Settle) — nil when there is
// none, or the deploy reserves no address. It reads only.
func (e *Engine) DeployAddressAsked(ctx context.Context) *floatingip.AskError {
	sf, err := e.ReadDeploymentView()
	if err != nil || len(sf.LostFloatingIPs) == 0 {
		return nil
	}
	projectID, vmName, vmID := e.Config.ProjectID, e.deployVMName(), ""
	own := floatingip.Free
	if rec := sf.ActiveComposeDeployment(); rec != nil {
		if !needsFloatingIP(rec) {
			return nil
		}
		projectID, vmName, vmID, own = e.projectOf(rec), rec.VMName, rec.VMID, floatingip.FreeOrOf(rec.VMID)
	}
	lctx, cancel := context.WithTimeout(ctx, PreviewLookupTimeout)
	defer cancel()
	_, err = floatingip.Settle(lctx, e.Cloud, sf, projectID, vmName, vmID, own)
	ask, _ := floatingip.AsAsk(err)
	return ask
}

// DeployVMName is the name deploy gives the VM of this directory.
func (e *Engine) DeployVMName() string { return e.deployVMName() }

// DeployTargetVMName returns the VM name deploy will create or update in this
// directory, or "" when neither ProjectName nor StateDir is configured.
func (e *Engine) DeployTargetVMName(force bool) string {
	if !force {
		if sf, err := e.ReadDeploymentView(); err == nil && sf != nil {
			if rec := sf.ActiveComposeDeployment(); rec != nil && rec.VMName != "" {
				return rec.VMName
			}
		}
	}
	if e.Config.ProjectName == "" && e.StateDir == "" {
		return ""
	}
	return e.deployVMName()
}

// deployVMName is the name deploy gives the VM of this directory.
func (e *Engine) deployVMName() string {
	projectName := e.Config.ProjectName
	if projectName == "" {
		projectName = filepath.Base(e.StateDir)
	}
	return vmNameFor(projectName)
}

// resolveFlavor determines the VM flavor via auto-sizing or explicit selection.
func (e *Engine) resolveFlavor(ctx context.Context, opts DeployOptions, project *compose.Project) (string, error) {
	flavor := opts.Flavor
	if flavor == "" {
		flavor = e.Config.Flavor
	}
	flavors, err := e.Cloud.ListFlavors(ctx)
	if err != nil {
		return "", fmt.Errorf(i18n.T("list flavors: %w", "список flavor: %w"), err)
	}
	// The zone of the VM resolved as the create resolves it (ResolveZone:
	// a UUID, or a name in any case), so the flavor is checked against the
	// zone the VM goes to, as the preview checks it (D67; Fable, FB160-15,
	// FB160-16): a flavor named or picked out of the zone stops here, before
	// anything is created.
	zone := e.deployZone(ctx, firstNonEmpty(opts.Region, e.Config.Region))

	if flavor != "" && flavor != "auto" {
		// A flavor the catalogue has not is refused first, as the preview
		// refuses it (#470): before the image and the network are read.
		for _, f := range flavors {
			if f.ID == flavor || f.Name == flavor {
				return flavor, FlavorOutOfZone(f, zone)
			}
		}
		return "", flavorNotFound(flavor, flavors)
	}

	// Auto-size: estimate resources, then match against the flavors of the
	// zone.
	match := sizeFlavor(project, flavors, zone)
	if match == nil {
		return "", clerrors.New(clerrors.CodeConfigInvalid,
			i18n.T("no suitable flavor found for the workload", "не найден flavor, подходящий под нагрузку"),
			i18n.T("Specify a flavor explicitly with --flavor.", "Задайте flavor явно: --flavor."))
	}
	if err := FlavorOutOfZone(match, zone); err != nil {
		return "", err
	}

	e.Printer.StepDone(i18n.Tf("Recommended flavor: %s (%d vCPU, %d GB RAM)", "Подобран flavor: %s (%d vCPU, %d ГБ RAM)",
		match.Name, match.VCPUs, match.RAMGB))

	return match.ID, nil
}

// sizeFlavor is the flavor deploy picks for the compose file's services
// among the flavors of zone (FlavorsInZone): the preview's pick and the
// create's are one. nil when none fits.
func sizeFlavor(project *compose.Project, flavors []*provision.Flavor, zone *deployplan.RefSpec) *provision.Flavor {
	flavors = FlavorsInZone(flavors, zone)
	list := make([]provision.Flavor, len(flavors))
	for i, f := range flavors {
		list[i] = *f
	}
	match := sizer.Match(sizer.EstimateFromServices(project.Services), list)
	if match == nil {
		return nil
	}
	for _, f := range flavors {
		if f.ID == match.Flavor.ID {
			return f
		}
	}
	return &match.Flavor
}

// deployZone is the zone of region (a UUID or a name) as the create
// resolves it; a zone the list does not name, or a list that cannot be
// read, is the region as given — compared by ID and, in any case, by name.
// The list is the one resolveNetwork reads next (zoneList).
func (e *Engine) deployZone(ctx context.Context, region string) *deployplan.RefSpec {
	zones, err := e.zoneList(ctx)
	if z, zerr := ResolveZoneRef(zones, err, region); zerr == nil && z != nil {
		return &deployplan.RefSpec{ID: z.ID, Name: z.Name}
	}
	return &deployplan.RefSpec{ID: region, Name: region}
}

// zoneList is the project's zone list, read once per call: the flavor's
// zone (deployZone) and the network's (resolveNetwork) resolve against
// the same list (FB160-21). A list that could not be read is not kept: the
// next reader asks again.
func (e *Engine) zoneList(ctx context.Context) ([]*provision.AvailabilityZone, error) {
	if e.zones != nil {
		return e.zones, nil
	}
	zones, err := e.Cloud.ListAvailabilityZones(ctx)
	if err == nil {
		e.zones = zones
	}
	return zones, err
}

// provisionVM creates a new VM and waits for it to become active.
func (e *Engine) provisionVM(ctx context.Context, opts DeployOptions, stateFile *state.File, statePath string, project *compose.Project, region string) (state.DeploymentRecord, error) {
	e.phase = "vm"
	e.Printer.Step(3, totalSteps, i18n.T("Provisioning VM...", "Создание ВМ..."))

	// The project before anything is asked of the cloud: the hint of every
	// other command (evo project use, --project-id), not only the variable.
	projectID := e.Config.ProjectID
	if projectID == "" {
		return state.DeploymentRecord{}, clerrors.ProjectRequired()
	}

	if err := e.checkSavedPlanVMs(ctx, projectID); err != nil {
		return state.DeploymentRecord{}, err
	}

	// The flavor: given, or picked for the workload (ListFlavors needs the
	// token of step 1). "Recommended flavor" belongs to this step.
	flavorName, err := e.resolveFlavor(ctx, opts, project)
	if err != nil {
		return state.DeploymentRecord{}, err
	}

	vmName := e.deployVMName()
	// A VM of the project with this name, one this folder did not make, is
	// refused here, before the question (FB170-2, D73): the create would
	// get a 409 after the consent.
	if err := e.deployNameFree(ctx, projectID, vmName, e.deployReadState(stateFile)); err != nil {
		return state.DeploymentRecord{}, err
	}

	// The image with its metadata fields: image_id by UUID, image by name
	// (images.Resolve). Not found or ambiguous stops here, before anything
	// is created.
	imgDetail, err := e.BootImage(ctx, projectID)
	if err != nil {
		return state.DeploymentRecord{}, err
	}
	imageID := imgDetail.ID
	// Docker publishes no packages for the domestic distributions (evo
	// installs it from Docker's repository): refuse before the VM is
	// billed, not after an SSH session fails on it.
	if family := images.NoDockerFamily(imgDetail.Name, imgDetail.DisplayName, imgDetail.OS); family != "" {
		return state.DeploymentRecord{}, images.NoDockerError(clerrors.CodeConfigInvalid, imgDetail.Name, family)
	}
	diskSize, diskNote := provision.BootDiskGB(e.Config.DiskSize, imgDetail.MinDisk)
	if diskNote != "" {
		e.Printer.Warning(diskNote)
	}

	// image_metadata by the image's declared fields (internal/images, the
	// same rules as MCP provision and deploy_apply). The key is made only
	// after consent, so its fields are filled again then (KeyLater). Values
	// the image needs and evo cannot make come from image_metadata: in
	// .evo.yaml. linux_password is set as well: without it the VM never
	// leaves "creating" (seen live 2026-10-14). Login is by SSH key: the
	// password is random and not kept.
	imgMeta, filled, err := e.fillDeployMetadata(imgDetail.MetadataFields, vmName, func() string { return randomPassword(16) })
	if err != nil {
		return state.DeploymentRecord{}, err
	}
	if len(filled.Missing) > 0 {
		return state.DeploymentRecord{}, images.MissingError(clerrors.CodeConfigInvalid, filled.Missing,
			i18n.T("image_metadata: {%s: <value>} in .evo.yaml", "image_metadata: {%s: <значение>} в .evo.yaml"))
	}
	keyFields := filled.KeyFields // filled with the SSH public key after consent

	// The SSH user is the login field the metadata filled (Cloud.ru images
	// default it to user1).
	sshUser := filled.Login
	if sshUser == "" {
		return state.DeploymentRecord{}, clerrors.New(clerrors.CodeConfigInvalid,
			i18n.Tf("image %s declares no login user", "в образе %s не задан пользователь для входа", strconv.Quote(imageID)),
			i18n.T("Choose a Linux image whose metadata has a 'name' field (evo image list), e.g. Ubuntu-24.04.",
				"Выберите образ Linux, в метаданных которого есть поле 'name' (evo image list), например Ubuntu-24.04."))
	}

	diskType, err := e.resolveDiskType(ctx, projectID, defaultDiskTypeName)
	if err != nil {
		return state.DeploymentRecord{}, err
	}

	parentErr := ctx.Err()
	network, err := e.selectNetwork(ctx, projectID, region)
	if parentErr == nil && ctx.Err() != nil {
		return state.DeploymentRecord{}, ctx.Err()
	}
	if err != nil {
		// A failed group list leaves the preview incomplete. Reuse this
		// read in the tool preview and stop even if the gate returns yes.
		// A successful list with no matching group is still a refusal.
		if opts.DryRun && opts.Gate != nil && network.groupListReason != "" {
			if _, gateErr := opts.Gate(context.WithValue(ctx, deployNetworkKey{}, &network), nil); gateErr != nil {
				return state.DeploymentRecord{}, gateErr
			}
			return state.DeploymentRecord{}, errDryRun
		}
		return state.DeploymentRecord{}, err
	}
	if want := opts.ExpectedTarget; want != nil && want.Action == "create" {
		if want.SubnetID != network.SubnetID || want.SecurityGroupID != network.SecurityGroupID {
			return state.DeploymentRecord{}, ErrDeployTargetChanged
		}
	}
	// With a gate, the group check happens during the preview. Keep the
	// same observations on partial results too, without another cloud read.
	if opts.Result != nil {
		defer func() { opts.Result.NetworkWarnings = network.check.lines() }()
	}
	if opts.Gate == nil {
		network.warnGroupRules(ctx, e)
	}
	region = network.ZoneID // a zone named by its name, as its UUID
	flavorAPIName, err := e.flavorAPIName(ctx, flavorName)
	if err != nil {
		return state.DeploymentRecord{}, err
	}

	// The create API takes names, not UUIDs, and an explicit interface:
	// UUIDs or a missing interface make it answer 500.
	req := provision.CreateVMRequest{
		ProjectID:          projectID,
		Name:               vmName,
		Description:        "evo-vm-" + crand.Text(),
		FlavorName:         flavorAPIName,
		AvailabilityZoneID: region,
		ImageName:          imgDetail.Name,
		ImageMetadata:      imgMeta,
		SecretMetadata:     images.SendsSecret(e.Config.ImageMetadata, filled),
		Disks: []provision.DiskReq{
			{
				Name:         provision.FitName(vmName, "-boot"),
				Size:         diskSize,
				DiskTypeName: diskType.Name,
			},
		},
		Interfaces: []provision.InterfaceReq{
			{
				Type:                     "regular",
				SubnetID:                 network.SubnetID,
				InterfaceSecurityEnabled: true,
				SecurityGroups:           []string{network.SecurityGroupID},
			},
		},
	}

	// The VM is billed from this call on: show what will be created and what
	// it costs, and get consent (or stop here on --dry-run).
	var proceed bool
	if opts.Gate != nil {
		proceed, err = opts.Gate(context.WithValue(ctx, deployNetworkKey{}, &network), nil)
	} else {
		var ports *sgrules.PortPreview
		if opts.DryRun || !opts.Yes {
			ports = network.portPreview(ctx, e.Cloud, e.deployReadState(stateFile), nil, project, opts.Cidr)
			if len(project.Ports)+len(project.UDPPorts) > 0 && ctx.Err() != nil {
				return state.DeploymentRecord{}, ctx.Err()
			}
		}
		preview := e.deployPreview(ctx, req, imgDetail, diskType.ID, network, project.Ports, project.UDPPorts, opts.Cidr)
		if ports != nil {
			addPortPreview(&preview, ports)
		}
		proceed, err = confirm.Ask(ctx, preview, e.confirmOptions(opts.Yes, opts.DryRun, opts.NonInteractive))
	}
	if err != nil {
		return state.DeploymentRecord{}, err
	}
	if !proceed {
		return state.DeploymentRecord{}, errDryRun
	}
	if opts.GateExpectedFIP != nil && (opts.GateExpectedFIP.Name != "" || opts.GateExpectedFIP.ID != "") {
		ctx = WithExpectedFIP(ctx, *opts.GateExpectedFIP)
	}
	if opts.Gate != nil || !opts.Yes {
		freshState, rerr := state.Read(statePath)
		if rerr != nil {
			return state.DeploymentRecord{}, e.deployStateError(rerr)
		}
		if freshState.ActiveComposeDeployment() != nil || len(freshState.PendingEngineDeployAttempts(projectID, vmName)) > 0 {
			return state.DeploymentRecord{}, ErrDeployTargetChanged
		}
		stateFile = freshState
		if e.DeploymentView != nil {
			if cerr := CheckDeployTarget(freshState, e.Config.ProjectID); cerr != nil {
				return state.DeploymentRecord{}, cerr
			}
			e.DeploymentView = freshState.ProjectView(func(id string) bool {
				return projectscope.Canonical(id) == projectscope.Canonical(e.Config.ProjectID)
			})
		}
	}
	if err := e.EnsureSSHKey(); err != nil {
		return state.DeploymentRecord{}, err
	}
	for _, name := range keyFields {
		imgMeta[name] = e.SSHPubKey
	}

	// The public IP goes on at creation: Cloud.ru images set up their apt
	// mirror at first boot and need the internet for it. Attached after
	// boot, the VM boots offline and cloud-init can spend 10+ minutes on
	// mirror timeouts before sshd starts. A FIP that cannot be made now is
	// attached after boot, as before.
	receiptState, receiptProject, checkpoint, flushState := e.deployAddressState(stateFile, projectID)
	approvedLostAsk := ""
	if opts.ExpectedTarget != nil {
		approvedLostAsk = opts.ExpectedTarget.LostFIPAsk
	} else if opts.GateExpectedTarget != nil {
		approvedLostAsk = opts.GateExpectedTarget.LostFIPAsk
	}
	flushMarks := func() error {
		return flushState(statePath)
	}
	reloadCreateState := func() error {
		if statePath == "" {
			return nil
		}
		freshState, rerr := state.Read(statePath)
		if rerr != nil {
			return e.deployStateError(rerr)
		}
		if freshState.ActiveComposeDeployment() != nil || len(freshState.PendingEngineDeployAttempts(projectID, vmName)) > 0 {
			return ErrDeployTargetChanged
		}
		if e.DeploymentView != nil {
			if cerr := CheckDeployTarget(freshState, e.Config.ProjectID); cerr != nil {
				return cerr
			}
		}
		if !sameProjectLostFIPMarks(stateFile, freshState, projectID) {
			return ErrDeployTargetChanged
		}
		*stateFile = *freshState
		if e.DeploymentView != nil {
			freshView := stateFile.ProjectView(func(id string) bool {
				return projectscope.Canonical(id) == projectscope.Canonical(e.Config.ProjectID)
			})
			*e.DeploymentView = *freshView
		}
		return nil
	}
	bootCtx := withFIPConsentHooks(ctx, approvedLostAsk, nil, reloadCreateState)
	bootFIP, bootFIPCreated, err := e.createBootFIP(bootCtx, receiptProject, region, vmName, receiptState, flushMarks)
	checkpoint()
	if _, lost := floatingip.AsLost(err); lost {
		// The mark of the address goes to the state before the answer:
		// destroy, doctor and the next deploy name it.
		if werr := state.Write(statePath, stateFile); werr != nil {
			e.Printer.Warning(i18n.Tf("the state file could not be saved (%v)", "файл state не удалось сохранить (%v)", e.deployStateError(werr)))
		}
	}
	if err != nil {
		return state.DeploymentRecord{}, err
	}
	req.Interfaces[0].AttachExternalIPID = BootFIPAttachID(bootFIP)

	createStart := clock.Now()
	vm, createErr := provision.CreateVMChecked(ctx, e.Cloud, req)
	if createErr != nil && provision.CreateRejected(createErr) {
		// The API refused the create: no VM came of it, and one found by
		// the name is another (a 409 for a name already taken). It is not
		// adopted or recorded over; a boot FIP created by this call is
		// released, whereas a pre-existing/reused FIP
		// is never deleted on rollback.
		var relErr error
		if bootFIPCreated {
			relErr = e.releaseBootFIP(bootFIP, projectID) // the warning is printed
			if relErr == nil && bootFIP != nil {
				floatingip.ForgetByID(receiptState, receiptProject, bootFIP.ID)
				_ = flushMarks()
			}
		}
		if provision.IsNameTaken(createErr) {
			created := i18n.T("nothing was created", "ничего не создано")
			if relErr != nil {
				// Not "nothing": the address stays billed (break r3a R3A-2).
				if q, ok := ShellQuoteCLI(bootFIP.ID); ok {
					created = i18n.Tf("the VM was not created, but floating IP %s (%s) is left and billed: release it with evo vpc fip-release %s; a later deploy of this directory reuses it",
						"ВМ не создана, но floating IP %s (%s) остался и тарифицируется: освободите его (evo vpc fip-release %s); следующий deploy этого каталога использует его", PreviewText(bootFIP.IPAddress), strconv.Quote(bootFIP.ID), q)
				} else {
					created = i18n.Tf("the VM was not created, but floating IP %s (%s) is left and billed: its ID contains characters unsafe for a shell command, so no copyable command is shown — find it in evo vpc fips or the Cloud.ru console and release it; a later deploy of this directory reuses it",
						"ВМ не создана, но floating IP %s (%s) остался и тарифицируется: ID содержит небезопасные для команды символы, поэтому готовая команда не подставлена — найдите адрес в evo vpc fips или консоли Cloud.ru и освободите его; следующий deploy этого каталога использует его", PreviewText(bootFIP.IPAddress), strconv.Quote(bootFIP.ID))
				}
			}
			return state.DeploymentRecord{}, clerrors.Wrap(clerrors.CodeConfigInvalid,
				i18n.Tf("a VM named %s already exists in the project (Cloud.ru answered 409); %s",
					"ВМ с именем %s в проекте уже есть (Cloud.ru ответил 409); %s", vmName, created),
				deployNameHint(), createErr)
		}
		return state.DeploymentRecord{}, createErr
	}
	if createErr != nil {
		// The VM can exist although the call failed (HTTP 408, 5xx, timeout,
		// Ctrl-C, a lost answer): an empty list does not prove the VM was not
		// created. Reconcile by this attempt's marker; if not yet visible or
		// unreadable, keep a recovery receipt and retain the boot FIP.
		vm, _ = provision.FindCreatedVMChecked(ctx, e.Cloud, projectID, vmName, createStart, req.Description)
		if vm == nil {
			var fipID, fipAddr string
			if bootFIP != nil {
				fipID, fipAddr = bootFIP.ID, bootFIP.IPAddress
			}
			stateFile.NoteEngineDeployAttempt(state.EngineDeployAttempt{
				ProjectID:         projectID,
				VMName:            vmName,
				Description:       req.Description,
				FloatingIPID:      fipID,
				FloatingIP:        fipAddr,
				SSHUser:           sshUser,
				Region:            region,
				VMFlavor:          flavorName,
				ZoneName:          network.ZoneName,
				FlavorName:        flavorAPIName,
				SecurityGroupID:   network.SecurityGroupID,
				SecurityGroupName: network.SecurityGroup,
				ComposePath:       composePath(opts.ComposeFile),
				ComposeHash:       project.Hash,
				StartedAt:         createStart,
			}, e.Maker())
			if werr := state.Write(statePath, stateFile); werr != nil {
				e.Printer.Warning(i18n.Tf("the state file could not be saved (%v)", "файл state не удалось сохранить (%v)", e.deployStateError(werr)))
			}
			return state.DeploymentRecord{}, createErr
		}
	}

	// Register signal handler after VM creation.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	// Write initial state immediately.
	rec := state.DeploymentRecord{
		ID:           vm.ID,
		VMID:         vm.ID,
		VMIP:         vm.PublicIP,
		ProjectID:    projectID,
		CreatedBy:    e.Maker(),
		VMFlavor:     flavorName,
		Region:       region,
		VMName:       vmName,
		ZoneName:     network.ZoneName,
		FlavorName:   flavorAPIName,
		SSHUser:      sshUser,
		Status:       "creating",
		ComposeHash:  project.Hash,
		ComposePath:  composePath(opts.ComposeFile),
		ExposedPorts: project.Ports,
		// Saved now: a re-run after an interruption opens the ports here.
		SecurityGroupID:   network.SecurityGroupID,
		SecurityGroupName: network.SecurityGroup,
		CreatedAt:         clock.Now(),
		UpdatedAt:         clock.Now(),
	}
	if vm.Name != "" {
		rec.VMName = vm.Name
	}
	if bootFIP != nil {
		// Recorded at once: destroy releases it even if deploy stops here.
		// VMIP stays empty and FloatingIPUnconfirmed stays true until attachment
		// and first SSH are confirmed.
		rec.FloatingIPID = bootFIP.ID
		rec.FloatingIPOwned = true
		rec.VMIP = ""
		rec.FloatingIPUnconfirmed = true
		// DeploymentRecord now durably owns bootFIP.ID; clear the in-flight
		// boot FIP receipt atomically in the same state write.
		floatingip.ForgetByID(receiptState, receiptProject, bootFIP.ID)
		checkpoint()
	}
	if err := e.checkDeployRecordConflict(stateFile, rec, projectID); err != nil {
		return rec, err
	}
	if !stateFile.TryUpsertDeployment(rec) {
		return rec, e.deployRecordConflictError(vm.ID)
	}
	var acceptedErr error
	if opts.OnVMAccepted != nil && vm.ID != "" {
		acceptedErr = opts.OnVMAccepted(ctx, vm.ID)
	}
	if err := state.Write(statePath, stateFile); err != nil {
		// The VM exists and is billed; without its ID here nothing would
		// point to it.
		return rec, clerrors.Wrap(clerrors.CodeVMProvisionFailed,
			i18n.Tf("VM %s was created, but the state file could not be saved", "ВМ %s создана, но файл state не удалось сохранить", strconv.Quote(vm.ID)),
			i18n.Tf("VM %s is running and billed. Delete it in the Cloud.ru console, or fix the state file problem and record it there.",
				"ВМ %s работает и тарифицируется. Удалите её в консоли Cloud.ru или устраните проблему с файлом state и запишите ВМ туда.", strconv.Quote(vm.ID)),
			e.deployStateError(err))
	}
	if acceptedErr != nil {
		return rec, clerrors.Wrap(clerrors.CodeVMProvisionFailed,
			i18n.Tf("VM %q was created, but its ID could not be saved for recovery", "ВМ %q создана, но сохранить её ID для восстановления не удалось", vm.ID),
			i18n.Tf("VM %q is billed and recorded in the state: check access to the state directory and verify the VM with 'evo vm get %q' before retrying.",
				"ВМ %q тарифицируется и записана в state: проверьте доступ к каталогу состояния и проверьте ВМ через 'evo vm get %q' перед повтором.", vm.ID, vm.ID),
			acceptedErr)
	}
	if createErr != nil {
		return rec, clerrors.Wrap(clerrors.CodeVMProvisionFailed,
			i18n.Tf("VM %s was created, but the create call failed", "ВМ %s создана, но запрос на создание завершился ошибкой", strconv.Quote(vm.ID)),
			i18n.Tf("VM %s is billed and recorded in the state: run 'evo deploy' again to finish it; whether to delete it instead ('evo destroy') — ask the person.",
				"ВМ %s тарифицируется и записана в state: повторите 'evo deploy', чтобы завершить развёртывание; удалять ли её ('evo destroy') — спросите человека.", strconv.Quote(vm.ID)),
			createErr)
	}

	// Poll until active.
	t := e.timings()
	pollEnd := time.Now().Add(t.VMPollTimeout)
	callEndsFirst := !e.until.IsZero() && !e.until.After(pollEnd)
	if callEndsFirst {
		pollEnd = e.until
	}
	pollCtx, cancelPoll := context.WithDeadline(ctx, pollEnd)
	defer cancelPoll()
	pollTick, stopPoll := newPollTicker(t.VMPollInterval)
	defer stopPoll()
	// A new VM takes minutes, sometimes more than ten (ru.AZ-1, 15.10.2026):
	// the wait shows its time and the VM's state, so a slow zone is told
	// apart from a stuck deploy. On a terminal one line is redrawn every
	// second; without one a line goes out on every change of the state and
	// every VMProgressInterval; --json prints nothing (WaitLine).
	wait := e.VMWaitLine(e.Printer)
	defer wait.Done()

	interrupted := func(sig string) (state.DeploymentRecord, error) {
		wait.Done() // the question goes to the same terminal
		deleted, err := e.handleInterrupt(sig, vm.ID, opts.NonInteractive)
		if deleted {
			// The VM goes asynchronously and its FIP stays attached until
			// it is gone: wait, then release with retries, like destroy.
			// Only then the record goes; if the FIP stays, the record keeps
			// its floating_ip_id so 'evo destroy' finishes the job (QA H2).
			rctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			gone, _, waitErr := e.waitVMGone(rctx, vm.ID)
			releaseRec := rec
			if bootFIP != nil {
				// This call itself just reserved bootFIP: release it directly
				// if the user chose to abort and delete the freshly created VM.
				releaseRec.FloatingIPUnconfirmed = false
			}
			ferr := waitErr
			if waitErr == nil {
				ferr = e.releaseFloatingIP(rctx, &releaseRec)
			} else {
				err = waitErr
			}
			if !gone && ferr == nil {
				// Deletion accepted but not confirmed: keep the record, or
				// a VM stuck in deleting would be billed without a trace.
				ferr = stderrors.New(i18n.Tf("deletion of VM %s is not confirmed yet; ask the person whether to finish it ('evo destroy')",
					"удаление ВМ %s ещё не подтверждено; спросите человека, завершить ли его ('evo destroy')", strconv.Quote(vm.ID)))
			}
			if ferr != nil {
				e.Printer.Warning(ferr.Error())
				rec.Status = "destroying"
				rec.UpdatedAt = clock.Now()
				stateFile.UpsertDeployment(rec)
				_ = state.Write(statePath, stateFile)
				return rec, err
			}
			// Gone in the cloud, gone from state: a kept record would be
			// "reused" by the next deploy.
			stateFile.RemoveDeployment(rec.ID)
			_ = state.Write(statePath, stateFile)
			return state.DeploymentRecord{}, err
		}
		return rec, err
	}

	var vmPollRefusals refusals
	// The bound of the deploy (D69): the VM is in the state as creating;
	// the next deploy takes it and goes on.
	vmState := "creating"
	for {
		select {
		case sig := <-sigCh:
			return interrupted(sig.String())
		case <-pollCtx.Done():
			// Both the signal above and cancellation of the caller must
			// reach the interrupt handler before considering the budget.
			if ctx.Err() != nil {
				return interrupted("interrupt")
			}
			if callEndsFirst {
				return rec, &InProgress{Phase: "vm", Detail: vmState}
			}
			return rec, e.deployVMTimeoutError(vm.ID, t.VMPollTimeout)
		case <-wait.C():
			wait.Show()
		case <-pollTick:
			if pollCtx.Err() != nil || time.Until(pollEnd) <= 0 {
				continue
			}
			updated, err := e.CheckedVM(pollCtx, vm.ID)
			if provision.IsVMIDMismatch(err) {
				return rec, err
			}
			if err != nil && pollCtx.Err() != nil {
				continue
			}
			keyRefused := vmPollRefusals.keyRefused(err)
			if err != nil {
				// An expired or refused key does not get better by waiting
				// out the timeout: stop now with its code (exit 2). The VM
				// is in the state already (break r3a R3A-4). One refused
				// token is the sleep's, not the key's: the next poll takes
				// a new one (refusals).
				if keyRefused {
					return rec, clerrors.Wrap(clerrors.Reason(err),
						i18n.Tf("VM %s was created, but checking it failed: the key was refused (%v)",
							"ВМ %s создана, но проверить её не удалось: ключ отклонён (%v)", strconv.Quote(vm.ID), err),
						i18n.Tf("VM %s is billed and recorded in the state. Check the key ('evo whoami'), then run 'evo deploy' again to finish; whether to delete it instead ('evo destroy') — ask the person.",
							"ВМ %s тарифицируется и записана в state. Проверьте ключ ('evo whoami') и повторите 'evo deploy', чтобы завершить; удалять ли её ('evo destroy') — спросите человека.", strconv.Quote(vm.ID)),
						err)
				}
				e.Printer.Warning(i18n.Tf("poll error: %v", "ошибка опроса: %v", err))
				continue
			}
			vmState = updated.Status
			if updated.Status != "active" && updated.Status != "running" {
				wait.State(updated.Status)
			}
			switch updated.Status {
			case "active", "running":
				e.Printer.StepDone(i18n.Tf("VM %s active (%s)", "ВМ %s активна (%s)", vmText(&rec), ElapsedText(wait.Elapsed())))

				// The floating (public) IP: attached at creation, or now —
				// within the bound of the deploy (D69).
				ctx, cancel := e.bounded(ctx)
				defer cancel()
				var publicIP, fipID string
				var fipExternal bool
				var acceptedDown bool
				fipCtx := context.WithValue(ctx, acceptedDownKey{}, &acceptedDown)
				if bootFIP != nil {
					publicIP, fipID, err = e.confirmHeldFIP(fipCtx, bootFIP, vm.ID, projectID)
				} else {
					var assigned AssignedFIP
					assigned, err = e.assignFloatingIP(fipCtx, vm.ID, rec.VMName, provision.DefaultBootFIPName(rec.VMName), projectID, region, stateFile, statePath)
					publicIP, fipID, fipExternal = assigned.IP, assigned.ID, assigned.External
				}
				if bindingErr, fatal := AsAmbiguousFIPBinding(err); fatal {
					return rec, bindingErr
				}
				if _, changed := AsFIPChoiceChanged(err); changed {
					rec.Status = "provisioned"
					rec.UpdatedAt = clock.Now()
					stateFile.UpsertDeployment(rec)
					_ = state.Write(statePath, stateFile)
					return rec, err
				}
				if _, lost := floatingip.AsLost(err); lost {
					// The VM is recorded with the mark of its address, and
					// the call stops: no second address is reserved for it.
					rec.Status = "provisioned"
					rec.UpdatedAt = clock.Now()
					stateFile.UpsertDeployment(rec)
					_ = state.Write(statePath, stateFile)
					return rec, err
				}
				if _, persist := floatingip.AsPersist(err); persist {
					rec.Status = "provisioned"
					if fipID != "" {
						rec.FloatingIPID = fipID
						rec.FloatingIPOwned = true
						rec.FloatingIPExternal = false
					}
					rec.VMIP = publicIP
					rec.UpdatedAt = clock.Now()
					stateFile.UpsertDeployment(rec)
					_ = state.Write(statePath, stateFile)
					return rec, err
				}

				if err != nil {
					publicIP = ""
				}
				// Record an evo-owned FIP ID so destroy releases it; mark an
				// external user-owned address so destroy keeps it by default.
				rec.VMIP = publicIP
				if fipExternal {
					rec.FloatingIPID = ""
					rec.FloatingIPOwned = false
					rec.FloatingIPExternal = true
					rec.FloatingIPUnconfirmed = false
				} else {
					rec.FloatingIPID = firstNonEmpty(fipID, rec.FloatingIPID)
					rec.FloatingIPOwned = rec.FloatingIPID != ""
					rec.FloatingIPExternal = false
					if (bootFIP != nil && !acceptedDown) || err != nil || publicIP == "" {
						// Stay unconfirmed until the first SSH connection succeeds
						// and stores the host key fingerprint.
						rec.FloatingIPUnconfirmed = true
					} else {
						rec.FloatingIPUnconfirmed = false
					}
					if fipID != "" {
						floatingip.ForgetByID(receiptState, receiptProject, fipID)
						checkpoint()
					}
				}
				rec.Status = "provisioned" // VM up; "running" once compose up succeeds
				rec.UpdatedAt = clock.Now()
				stateFile.UpsertDeployment(rec)
				if ctx.Err() != nil {
					_ = state.Write(statePath, stateFile)
					return rec, ctx.Err()
				}
				if err != nil || publicIP == "" {
					return rec, e.writeDecided(statePath, stateFile, e.deployNoPublicIPError(rec.VMID, rec.FloatingIPID, err))
				}
				_ = state.Write(statePath, stateFile)
				e.Printer.StepDone(i18n.Tf("Public IP: %s", "Внешний IP: %s", publicIP))
				// The rule IDs go to state at once: destroy deletes them.
				e.openPorts(ctx, projectID, network.SecurityGroupID, project.Ports, project.UDPPorts, opts.Cidr, &rec)
				stateFile.UpsertDeployment(rec)
				_ = state.Write(statePath, stateFile)
				return rec, nil
			}
			if provision.VMFailed(updated.Status) {
				// The record says so too: status showed "creating" for a
				// VM in error_creating (QA r4 Q6). destroy deletes it.
				rec.Status = "error"
				rec.UpdatedAt = clock.Now()
				stateFile.UpsertDeployment(rec)
				// The record says the VM failed: so does the answer, whenever
				// the bound comes (FB171-4).
				return rec, e.writeDecided(statePath, stateFile, e.deployVMFailedError(vm.ID, updated.Status))
			}
		}
	}
}

// ElapsedText is a wait in whole seconds: "1m20s", in Russian «1м20с».
func ElapsedText(d time.Duration) string {
	s := d.Round(time.Second).String()
	if i18n.Lang() == i18n.RU {
		s = strings.NewReplacer("h", "ч", "m", "м", "s", "с").Replace(s)
	}
	return s
}

// statusText shows an empty VM state as such, not as a blank.
func statusText(s string) string {
	if s == "" {
		return i18n.T("(not reported)", "(не сообщается)")
	}
	return s
}

// AssignedFIP is the result of assigning or discovering a floating IP for a VM.
// External is true when an already-attached floating IP on the VM was not
// proved to have been created by evo: callers keep IP for connectivity, leave
// FloatingIPID empty, and mark DeploymentRecord.FloatingIPExternal so destroy
// keeps the user's address by default unless release_ip=true is explicit.
type AssignedFIP struct {
	IP       string
	ID       string
	External bool
}

// AssignFloatingIP creates a floating IP and attaches it to the VM's primary interface.
// It polls until the floating IP is in_use or times out. The FIP ID is set
// as soon as the FIP exists, even with an error: the caller records it, so
// destroy releases it (release audit, R-02). The waits are the engine's
// Timings: a test world waits milliseconds, not the production 5 s polls.
//
// The marks of sf come first (floatingip.Settle): the address an earlier
// call asked for with no answer is taken when the list shows it free or on
// this VM; not shown, the call asks (an AskError) before it reserves
// another. A create of this call with no answer leaves its mark in sf and
// answers LostAddressError. sf is changed in memory; the caller writes it.
func (e *Engine) AssignFloatingIP(ctx context.Context, vmID, vmName, projectID, azID string, sf *state.File) (ip, fipID string, err error) {
	a, err := e.giveFloatingIP(ctx, nil, vmID, vmName, "", projectID, azID, sf, nil)
	return a.IP, a.ID, err
}

// AssignFloatingIPNamed is AssignFloatingIP using fipBase (when non-empty,
// e.g. the boot FIP base announced in preview) instead of fip-<vmID>, and
// returning ownership metadata so external user-owned addresses are never
// promoted to evo-owned FloatingIPIDs.
func (e *Engine) AssignFloatingIPNamed(ctx context.Context, vmID, vmName, fipBase, projectID, azID string, sf *state.File) (AssignedFIP, error) {
	return e.giveFloatingIP(ctx, nil, vmID, vmName, fipBase, projectID, azID, sf, nil)
}

// AssignFloatingIPNamedWithSave is AssignFloatingIPNamed with a persistence
// callback invoked before POST /floating-ips and as soon as the created ID is
// known (before any follow-up polling).
func (e *Engine) AssignFloatingIPNamedWithSave(ctx context.Context, vmID, vmName, fipBase, projectID, azID string, sf *state.File, save func() error) (AssignedFIP, error) {
	return e.giveFloatingIP(ctx, nil, vmID, vmName, fipBase, projectID, azID, sf, save)
}

// assignFloatingIP prints its progress: the waits add up to minutes.
func (e *Engine) assignFloatingIP(ctx context.Context, vmID, vmName, fipBase, projectID, azID string, sf *state.File, statePath string) (AssignedFIP, error) {
	view, receiptProject, checkpoint, flushState := e.deployAddressState(sf, projectID)
	defer checkpoint()
	var save func() error
	if statePath != "" {
		save = func() error {
			return flushState(statePath)
		}
	}
	if hooks := fipConsentHooksFrom(ctx); hooks.beforeWrite != nil || hooks.reloadState != nil {
		origBefore := hooks.beforeWrite
		var wrappedBefore func(func(), bool) error
		if origBefore != nil {
			wrappedBefore = func(_ func(), answered bool) error {
				return origBefore(checkpoint, answered)
			}
		}
		ctx = withFIPConsentHooks(ctx, hooks.approvedLostAsk, wrappedBefore, hooks.reloadState)
	}
	return e.giveFloatingIP(ctx, e.Printer.StepDone, vmID, vmName, fipBase, receiptProject, azID, view, save)
}

// deployAddressState reconciles receipts using the call's canonical project.
// The complete locked state keeps the original identities and other projects.
func (e *Engine) deployAddressState(full *state.File, project string) (*state.File, string, func(), func(string) error) {
	view := e.DeploymentView
	if view == nil {
		return full, project, func() {}, func(path string) error {
			if path == "" {
				return nil
			}
			return state.Write(path, full)
		}
	}
	before := view.StoredAddressMarks()
	checkpoint := func() {
		before = floatingip.ApplyCommitted(full, before, view.StoredAddressMarks())
	}
	flush := func(path string) error {
		after := view.StoredAddressMarks()
		prevFull := slices.Clone(full.LostFloatingIPs)
		nextBefore := floatingip.ApplyCommitted(full, before, after)
		if path != "" {
			if err := state.Write(path, full); err != nil {
				full.LostFloatingIPs = prevFull
				return err
			}
		}
		before = nextBefore
		return nil
	}
	return view, projectscope.Canonical(project), checkpoint, flush
}

// giveFloatingIP is AssignFloatingIP with its progress.
func (e *Engine) giveFloatingIP(ctx context.Context, progress func(string), vmID, vmName, fipBase, projectID, azID string, sf *state.File, save func() error) (AssignedFIP, error) {
	expected, hasExpected := ExpectedFIP(ctx)
	consentHooks := fipConsentHooksFrom(ctx)
	approvedLostAsk := consentHooks.approvedLostAsk
	runBeforeWrite := func(answeredMark *state.LostFloatingIP) error {
		if answeredMark != nil {
			answerLostFIPMark(sf, *answeredMark)
		}
		if consentHooks.beforeWrite != nil {
			return consentHooks.beforeWrite(nil, answeredMark != nil)
		}
		if answeredMark != nil && save != nil {
			if err := save(); err != nil {
				return &preWriteCommitError{err: err}
			}
		}
		return nil
	}
	fips, listErr := e.Cloud.ListFloatingIPs(ctx, projectID)
	if listErr != nil {
		if failedFIPLookup(listErr) {
			return AssignedFIP{}, &fipCheckError{err: listErr}
		}
		if _, ask := floatingip.PeekSettle(nil, sf, projectID, vmName, vmID, floatingip.FreeOrOf(vmID)); ask != nil {
			if approvedLostAsk == "" || LostFIPAskSig(ask) != approvedLostAsk {
				return AssignedFIP{}, askAddress(ask)
			}
		}
		if hasExpected || approvedLostAsk != "" {
			return AssignedFIP{}, &FIPChoiceChangedError{Expected: expected}
		}
		code := clerrors.Reason(listErr)
		if code == "" || code == clerrors.ReasonGeneral {
			code = clerrors.CodeAPIError
		}
		return AssignedFIP{}, &fipCheckError{err: clerrors.Wrap(code,
			i18n.Tf("could not verify floating IP availability for VM %s (%s); no floating IP was created",
				"не удалось проверить доступность floating IP для ВМ %s (%s); новый floating IP не создан",
				strconv.Quote(firstNonEmpty(vmName, vmID)), code),
			i18n.T("Retry once the cloud API is reachable.",
				"Повторите вызов, когда API облака будет доступен."),
			listErr)}
	}
	if consentHooks.reloadState != nil {
		if err := consentHooks.reloadState(); err != nil {
			return AssignedFIP{}, err
		}
	}
	var detail *provision.VMDetail
	if vmID != "" {
		d, derr := e.CheckedVMDetail(ctx, vmID)
		if provision.IsVMIDMismatch(derr) {
			return AssignedFIP{}, derr
		}
		if derr == nil {
			detail = d
		}
	}
	binding, err := resolveVMBoundFIP(ctx, e.Cloud, detail, vmID, fips, nil)
	if err != nil {
		return AssignedFIP{}, err
	}
	matchIDs := binding.MatchIDs(vmID)
	own := floatingip.FreeOrOf(matchIDs...)
	f, ask := floatingip.PeekSettle(fips, sf, projectID, vmName, vmID, own)
	actualAskSig := LostFIPAskSig(ask)
	if actualAskSig != approvedLostAsk {
		if ask != nil {
			return AssignedFIP{}, askAddress(ask)
		}
		actual := FIPChoice{}
		if f != nil {
			actual = FIPChoice{Name: f.Name, ID: f.ID, Reused: true, Attached: f.BoundToAny(matchIDs...)}
		} else if binding.Attached != nil {
			actual = FIPChoice{Name: binding.Attached.Name, ID: binding.Attached.ID, Reused: true, Attached: true}
		} else {
			base := fipBase
			if base == "" {
				base = fipName(vmID)
			}
			actual = FIPChoice{Name: floatingip.FreeName(sf, fips, projectID, base), Reused: false}
		}
		return AssignedFIP{}, &FIPChoiceChangedError{Expected: expected, Actual: actual}
	}
	if f != nil {
		actual := FIPChoice{Name: f.Name, ID: f.ID, Reused: true, Attached: f.BoundToAny(matchIDs...)}
		if hasExpected && actual != expected {
			return AssignedFIP{}, &FIPChoiceChangedError{Expected: expected, Actual: actual}
		}
		if err := runBeforeWrite(nil); err != nil {
			return AssignedFIP{}, err
		}
		var err error
		if save != nil {
			f, err = floatingip.SettleKeepIn(fips, sf, projectID, vmName, vmID, own)
			if err == nil && f != nil {
				_ = save()
			}
		} else {
			f, err = floatingip.SettleIn(fips, sf, projectID, vmName, vmID, own)
		}
		if err != nil {
			return AssignedFIP{}, askAddress(err)
		}
		if f != nil {
			if err := checkVMInterfacesFIP(detail, vmID, f.ID, false); err != nil {
				return AssignedFIP{ID: f.ID}, err
			}
			if detail != nil && len(detail.Interfaces) != 0 {
				primary := detail.ExplicitPrimaryInterface()
				if primary == nil || strings.TrimSpace(primary.ID) == "" {
					return AssignedFIP{ID: f.ID}, noPrimaryInterfaceError(vmID, f.ID)
				}
			}
			if f.Available() {
				ip, id, err := e.attachToPrimary(ctx, f, vmID, projectID)
				return AssignedFIP{IP: ip, ID: id}, err
			}
			owned, foreign, derr := e.fipOwnedByVM(ctx, f, vmID, detail)
			if derr != nil {
				return AssignedFIP{IP: f.IPAddress, ID: f.ID}, heldFIPUnconfirmedErr(f.ID, vmID,
					fmt.Sprintf("could not verify floating IP %q attachment to VM %q", f.ID, vmID),
					fmt.Sprintf("не удалось проверить привязку floating IP %q к ВМ %q", f.ID, vmID), derr)
			}
			if foreign {
				return AssignedFIP{IP: f.IPAddress, ID: f.ID}, heldFIPUnconfirmedErr(f.ID, vmID,
					fmt.Sprintf("floating IP %q is attached to another resource, not to VM %q", f.ID, vmID),
					fmt.Sprintf("floating IP %q привязан к другому ресурсу, а не к ВМ %q", f.ID, vmID), nil)
			}
			if owned && isActiveFIPState(f.EffectiveState()) && (detail == nil || !ifaceEmbeddedDown(detail.ExplicitPrimaryInterface())) {
				var ip string
				if f.IPAddress == "" {
					ip, err = e.confirmFIPAddressOnVM(ctx, vmID, f.ID, "", false)
				} else {
					ip, err = resolveConfirmedFIPAddress(f, detail, vmID, f.ID, "", false)
				}
				return AssignedFIP{IP: ip, ID: f.ID}, err
			}
			ip, id, err := e.confirmHeldFIP(ctx, f, vmID, projectID)
			return AssignedFIP{IP: ip, ID: id}, err
		}
	}
	if ask == nil && vmID != "" && binding.Attached != nil {
		att := binding.Attached
		actual := FIPChoice{Name: att.Name, ID: att.ID, Reused: true, Attached: true}
		if hasExpected && actual != expected {
			return AssignedFIP{}, &FIPChoiceChangedError{Expected: expected, Actual: actual}
		}
		if err := runBeforeWrite(nil); err != nil {
			return AssignedFIP{}, err
		}
		ip := att.IPAddress
		if ip == "" {
			if att.ID == "" {
				return AssignedFIP{}, clerrors.New(clerrors.CodeAPIError,
					i18n.Tf("floating IP binding on VM %q is incomplete; no new floating IP was created",
						"привязка floating IP на ВМ %q неполная; новый floating IP не создан", vmID),
					i18n.T("Check the VM interfaces and floating IPs before retrying.",
						"Проверьте интерфейсы ВМ и список floating IP перед повтором."))
			}
			resolved, rerr := e.confirmFIPAddressOnVM(ctx, vmID, att.ID, "", false)
			if rerr != nil {
				if provision.IsEvoFIPOf(att.Name, vmID, vmName) {
					return AssignedFIP{ID: att.ID}, rerr
				}
				return AssignedFIP{External: true}, rerr
			}
			ip = resolved
		}
		if att.ID != "" && provision.IsEvoFIPOf(att.Name, vmID, vmName) {
			return AssignedFIP{IP: ip, ID: att.ID}, nil
		}
		// User-owned floating IP already attached to the VM: use its IP
		// without promoting its ID to an evo-owned FloatingIPID.
		return AssignedFIP{IP: ip, External: true}, nil
	}
	// After a person's yes the address of the lost create may still come:
	// the new one bears another name (floatingip.FreeName). When a planned
	// base name was shown in preview (e.g. after a refused upfront boot FIP
	// reserve), keep it instead of switching to fip-<vmID> and avoid names
	// already occupied in the project.
	base := fipBase
	if base == "" {
		base = fipName(vmID)
	}
	name := floatingip.FreeName(sf, fips, projectID, base)
	actual := FIPChoice{Name: name, Reused: false}
	if hasExpected && actual != expected {
		return AssignedFIP{}, &FIPChoiceChangedError{Expected: expected, Actual: actual}
	}
	var approvedMark *state.LostFloatingIP
	if ask != nil {
		cp := ask.Mark
		approvedMark = &cp
	}
	if err := runBeforeWrite(approvedMark); err != nil {
		return AssignedFIP{}, err
	}
	var pendingMark state.LostFloatingIP
	hooks := floatingip.ReserveHooks{
		BeforeCreate: func(attempt string) error {
			pendingMark = state.LostFloatingIP{
				Name:        name,
				Attempt:     attempt,
				ProjectID:   projectID,
				VMName:      vmName,
				VMID:        vmID,
				RequestedAt: clock.Now(),
				CreatedBy:   e.Maker(),
			}
			if sf != nil {
				floatingip.Note(sf, pendingMark)
			}
			if save != nil {
				if err := save(); err != nil {
					if sf != nil {
						floatingip.Forget(sf, pendingMark)
					}
					return err
				}
			}
			return nil
		},
		OnRefused: func(attempt string) error {
			if sf != nil {
				floatingip.Forget(sf, pendingMark)
			}
			if save != nil {
				if err := save(); err != nil {
					if sf != nil {
						floatingip.Note(sf, pendingMark)
					}
					return err
				}
			}
			return nil
		},
		OnCreated: func(created *provision.FloatingIP, attempt string) error {
			if created != nil && created.ID != "" {
				pendingMark.ID = created.ID
				if sf != nil {
					floatingip.Note(sf, pendingMark)
				}
				if save != nil {
					return save()
				}
			}
			return nil
		},
	}
	assignCheck := &assignFIPCheck{
		vmName:         vmName,
		fips:           fips,
		recheckFIPList: binding.PrimaryIfaceID == "",
		expected:       expected,
		hasExpected:    hasExpected,
	}
	assignCtx := context.WithValue(ctx, assignFIPCheckKey{}, assignCheck)
	ip, id, err := assignFloatingIP(assignCtx, e.Cloud, e.timings(), progress, vmID, name, projectID, azID, hooks)
	if _, changed := AsFIPChoiceChanged(err); changed {
		return AssignedFIP{}, err
	}
	if persist, ok := floatingip.AsPersist(err); ok {
		return AssignedFIP{IP: ip, ID: id}, e.persistAddressError(persist, vmID)
	}
	if lost, ok := floatingip.AsLost(err); ok {
		floatingip.Note(sf, state.LostFloatingIP{Name: lost.Name, Attempt: lost.Attempt, ProjectID: projectID, VMName: vmName, VMID: vmID,
			RequestedAt: clock.Now(), CreatedBy: e.Maker()})
		if save != nil {
			_ = save()
		}
		return AssignedFIP{}, LostAddressError(lost, vmID, "")
	}
	if assignCheck.external {
		return AssignedFIP{IP: ip, External: true}, err
	}
	if id != "" && save == nil && sf != nil {
		// Direct in-memory callers without follow-up deployment state persistence
		// clear the transient receipt once id is returned to the caller.
		floatingip.ForgetByID(sf, projectID, id)
	}
	return AssignedFIP{IP: ip, ID: id}, err
}

// AmbiguousFIPBindingError reports conflicting or multiple floating IP bindings
// observed on a VM. Callers must stop without attaching/creating a floating IP
// or proceeding to security group / running transitions.
type AmbiguousFIPBindingError = floatingip.AmbiguousBindingError

// AsAmbiguousFIPBinding unwraps AmbiguousFIPBindingError from err.
func AsAmbiguousFIPBinding(err error) (*AmbiguousFIPBindingError, bool) {
	return floatingip.AsAmbiguousBinding(err)
}

// resolveVMBoundFIP checks the same snapshot at preview and before writes.
// A recorded card does not override contradictory list entries, and a
// nested address without state needs confirmation from its full card.
func resolveVMBoundFIP(ctx context.Context, cloud provision.CloudAPI, detail *provision.VMDetail, vmID string, fips []*provision.FloatingIP, recorded *provision.FloatingIP) (floatingip.VMBindingResult, error) {
	binding := floatingip.ResolveVMBound(detail, vmID, fips)
	if recorded != nil {
		binding.CheckTrackedIDs(recorded.ID)
		if binding.CardSelfContradicts(recorded, vmID) {
			return binding, floatingip.CardContradictionErr(recorded, vmID)
		}
	}
	if binding.Ambiguous {
		return binding, binding.AmbiguousErr(vmID)
	}
	if detail == nil {
		return binding, nil
	}
	get := func(id string) (*provision.FloatingIP, error) {
		if recorded != nil && recorded.ID == id {
			return recorded, nil
		}
		return cloud.GetFloatingIP(ctx, id)
	}
	list := func() ([]*provision.FloatingIP, error) { return fips, nil }
	for _, in := range detail.Interfaces {
		if in.FloatingIP == nil || in.FloatingIP.EffectiveState() != "" {
			continue
		}
		full, err := binding.NestedCard(in, vmID, get, list)
		if err != nil {
			return binding, err
		}
		if full == nil || (in.FloatingIP.IPAddress != "" && full.IPAddress != "" && full.IPAddress != in.FloatingIP.IPAddress) {
			return binding, floatingip.CardContradictionErr(full, vmID)
		}
		if (recorded == nil || full.ID != recorded.ID) &&
			(!binding.CardBoundToTarget(full, vmID) || !floatingip.ReadyState(full.EffectiveState())) {
			return binding, floatingip.CardContradictionErr(full, vmID)
		}
	}
	return binding, nil
}

type assignFIPCheckKey struct{}

type assignFIPCheck struct {
	vmName         string
	fips           []*provision.FloatingIP
	recheckFIPList bool
	expected       FIPChoice
	hasExpected    bool
	external       bool
}

// fipProgressEvery is how many polls pass between progress lines.
const fipProgressEvery = 6

// assignFloatingIP creates a floating IP and attaches it to the VM's primary
// interface. It returns the address and the FIP ID; the ID is set as soon as
// the FIP exists, even when the wait for it fails, so the caller can record
// it for destroy. progress (may be nil) receives human-readable status.
func assignFloatingIP(ctx context.Context, cloud provision.CloudAPI, t Timings, progress func(string), vmID, name, projectID, azID string, optHooks ...floatingip.ReserveHooks) (string, string, error) {
	check, _ := ctx.Value(assignFIPCheckKey{}).(*assignFIPCheck)
	start := clock.Now()
	report := func(format string, args ...any) {
		if progress != nil {
			progress(fmt.Sprintf(format, args...))
		}
	}
	elapsed := func() time.Duration { return clock.Since(start).Round(time.Second) }

	// Poll until the primary interface reaches "created" state.
	// Cloud.ru returns 422 "interface_can_not_be_changed_from_current_state"
	// if the interface is still being provisioned.
	report("%s", i18n.T("Waiting for the VM network interface...", "Ожидание сетевого интерфейса ВМ..."))
	var ifaceID string
	var readyDetail *provision.VMDetail
	for attempt := 0; attempt < ifaceMaxAttempts; attempt++ {
		if attempt > 0 && attempt%fipProgressEvery == 0 {
			report(i18n.T("Still waiting for the network interface (%s)", "Всё ещё ждём сетевой интерфейс (%s)"), elapsed())
		}
		vmDetail, err := cloud.GetVMDetail(ctx, vmID)
		if provision.IsVMIDMismatch(err) {
			return "", "", err
		}
		if err != nil || vmDetail == nil {
			select {
			case <-ctx.Done():
				return "", "", ctx.Err()
			case <-time.After(t.IfacePollInterval):
				continue
			}
		}

		if err := floatingip.ValidateVMDetail(vmDetail, vmID); err != nil {
			return "", "", err
		}

		if ierr := checkVMInterfacesFIP(vmDetail, vmID, "", false); ierr != nil {
			return "", "", ierr
		}
		if vmDetail.PrimaryInterfaceCount() > 1 {
			return "", "", noPrimaryInterfaceError(vmID, "")
		}
		if primary := vmDetail.ExplicitPrimaryInterface(); primary != nil && strings.TrimSpace(primary.ID) != "" {
			if resolvedID := primary.ResolvedFloatingIPID(); resolvedID != "" {
				// No reservation was made. A concurrently attached address
				// cannot become our receipt for automatic release.
				if check != nil {
					check.external = true
				}
				return "", resolvedID, fipAddressUnconfirmedErr(resolvedID, vmID,
					fmt.Sprintf("VM %q primary interface already reports floating IP %q; verify it before reserving another address", vmID, resolvedID),
					fmt.Sprintf("основной интерфейс ВМ %q уже сообщает floating IP %q; проверьте его перед резервированием другого адреса", vmID, resolvedID), nil)
			}
			if primary.FloatingIP != nil {
				return "", "", fipAddressUnconfirmedErr("", vmID,
					fmt.Sprintf("VM %q primary interface already reports an unidentified floating IP; verify it before reserving another address", vmID),
					fmt.Sprintf("основной интерфейс ВМ %q уже сообщает неидентифицированный floating IP; проверьте его перед резервированием другого адреса", vmID), nil)
			}
			if primary.State == "created" || attempt >= ifaceFallbackAttempt {
				readyDetail = vmDetail
				ifaceID = primary.ID
				break
			}
		} else if len(vmDetail.Interfaces) > 0 && !anyInterfacePending(vmDetail.Interfaces) {
			return "", "", noPrimaryInterfaceError(vmID, "")
		}

		select {
		case <-ctx.Done():
			return "", "", ctx.Err()
		case <-time.After(t.IfacePollInterval):
		}
	}
	if ifaceID == "" {
		return "", "", fmt.Errorf(i18n.T("no primary interface found on VM %s after %s (or interface not ready)",
			"у ВМ %s за %s не найден основной интерфейс (или он не готов)"), vmID, elapsed())
	}

	var fips []*provision.FloatingIP
	var vmName string
	var expected FIPChoice
	var hasExpected bool
	if check != nil {
		fips = check.fips
		vmName = check.vmName
		expected = check.expected
		hasExpected = check.hasExpected
		if check.recheckFIPList && projectID != "" {
			if freshList, lerr := cloud.ListFloatingIPs(ctx, projectID); lerr == nil {
				fips = freshList
			} else {
				code := clerrors.Reason(lerr)
				if code == "" || code == clerrors.ReasonGeneral {
					code = clerrors.CodeAPIError
				}
				return "", "", clerrors.Wrap(code,
					i18n.Tf("could not verify floating IP binding for VM %q (%s); no floating IP was created",
						"не удалось проверить привязку floating IP для ВМ %q (%s); новый floating IP не создан", vmID, code),
					i18n.T("Retry once the cloud API is reachable.", "Повторите вызов, когда API облака будет доступен."),
					lerr)
			}
		}
	}
	postBinding, err := resolveVMBoundFIP(ctx, cloud, readyDetail, vmID, fips, nil)
	if err != nil {
		return "", "", err
	}
	if postBinding.Attached != nil {
		att := postBinding.Attached
		actual := FIPChoice{Name: att.Name, ID: att.ID, Reused: true, Attached: true}
		if hasExpected && actual != expected {
			return "", "", &FIPChoiceChangedError{Expected: expected, Actual: actual}
		}
		if att.IPAddress == "" {
			if check != nil && (att.ID == "" || !provision.IsEvoFIPOf(att.Name, vmID, vmName)) {
				check.external = true
			}
			return "", att.ID, clerrors.New(clerrors.CodeAPIError,
				i18n.Tf("floating IP %q is already attached to VM %q without a confirmed IP address; no new floating IP was created",
					"floating IP %q уже привязан к ВМ %q без подтверждённого IP-адреса; новый floating IP не создан",
					firstNonEmpty(att.ID, att.Name), vmID),
				i18n.T("Check the VM interfaces and floating IPs before retrying.",
					"Проверьте интерфейсы ВМ и список floating IP перед повтором."))
		}
		if att.ID != "" && (vmName == "" || provision.IsEvoFIPOf(att.Name, vmID, vmName)) {
			return att.IPAddress, att.ID, nil
		}
		if check != nil {
			check.external = true
		}
		return att.IPAddress, "", nil
	}

	// Create floating IP with retry — only after a refusal, which made no
	// address. A create with no answer is sent once: the address is looked
	// for by its name, and one not found is a floatingip.LostError, not a
	// second create (D107; «Риск», conclusion 180, У1).
	report("%s", i18n.T("Creating floating IP...", "Создание floating IP..."))
	var fip *provision.FloatingIP
	for attempt := 0; attempt < 5; attempt++ {
		fip, err = floatingip.Reserve(ctx, cloud, provision.CreateFloatingIPRequest{
			Name:               name,
			ProjectID:          projectID,
			InterfaceID:        ifaceID,
			AvailabilityZoneID: azID,
		}, floatingip.FreeOrOf(vmID, ifaceID), t.FIPLookupInterval, func(line string) { report("%s", line) }, optHooks...)
		if err == nil || !floatingip.Refused(err) || provision.IsNameTaken(err) {
			break
		}
		report(i18n.T("Creating floating IP failed (%v), retrying", "Не удалось создать floating IP (%v), повтор"), err)
		select {
		case <-ctx.Done():
			return "", "", ctx.Err()
		case <-time.After(t.FIPRetryInterval):
		}
	}
	if err != nil {
		if _, lost := floatingip.AsLost(err); lost {
			return "", "", err
		}
		if persist, ok := floatingip.AsPersist(err); ok {
			if persist.FIP != nil {
				return persist.FIP.IPAddress, persist.FIP.ID, err
			}
			return "", "", err
		}
		return "", "", fmt.Errorf(i18n.T("create floating IP: %w", "создание floating IP: %w"), err)
	}

	// Poll until floating IP is confirmed bound to this VM or its primary
	// interface in an active/in_use state (or sustained confirmed "down" per D107).
	// Unconfirmed binding stops before SSH while keeping fipID so destroy
	// releases it and a retry does not reserve a second address.
	fipID := fip.ID
	knownIP := trustedFIPAddress(fip, fipID)
	var downTracker downConfirmTracker
	fipFresh := true
	for attempt := 0; attempt < 12; attempt++ {
		if fipFresh {
			if fipIDMismatch(fip, fipID) {
				return "", fipID, fipIDMismatchError(fip.ID, fipID, vmID)
			}
			if !fipOwnerRefsConsistentWithVM(fip, vmID) || fipBoundElsewhere(fip, vmID, ifaceID) {
				return "", fipID, fipBoundElsewhereError(fipDisplay(fip), vmID)
			}
			st := fip.EffectiveState()
			if strings.HasPrefix(st, "error") || st == "deleting" {
				return "", fipID, fipNotConfirmedError(fip, vmID)
			}
			if fipConfirmedOnVMAllowDown(fip, fipID, vmID, ifaceID) {
				var detail *provision.VMDetail
				var primary *provision.VMInterface
				detailOK := true
				d, derr := cloud.GetVMDetail(ctx, vmID)
				if provision.IsVMIDMismatch(derr) {
					return "", fipID, derr
				}
				if derr != nil {
					if ctx.Err() != nil {
						return knownIP, fipID, ctx.Err()
					}
					detailOK = false
				} else {
					detail = d
					if detail != nil {
						if err := floatingip.ValidateVMDetail(detail, vmID); err != nil {
							return "", fipID, err
						}
						if ierr := checkVMInterfacesFIP(detail, vmID, fipID, false); ierr != nil {
							return "", fipID, ierr
						}
						if len(detail.Interfaces) > 0 {
							if detail.PrimaryInterfaceCount() > 1 {
								return "", fipID, noPrimaryInterfaceError(vmID, fipID)
							}
							primary = detail.ExplicitPrimaryInterface()
							if primary == nil || strings.TrimSpace(primary.ID) == "" {
								return "", fipID, noPrimaryInterfaceError(vmID, fipID)
							}
							if fipBoundElsewhere(fip, vmID, primary.ID) {
								return "", fipID, fipBoundElsewhereError(fipDisplay(fip), vmID)
							}
							if primary.FloatingIP != nil && !ifaceFIPConsistent(primary.FloatingIP, fip) {
								detailOK = false
							}
						}
					}
				}
				ifaceDown := ifaceEmbeddedDown(primary)
				if detailOK {
					ip, rerr := resolveConfirmedFIPAddress(fip, detail, vmID, fipID, knownIP, false)
					if rerr == nil && ip != "" {
						if isActiveFIPState(st) && !ifaceDown {
							return ip, fipID, nil
						}
						primaryID := ""
						if primary != nil {
							primaryID = strings.TrimSpace(primary.ID)
						}
						if (st == "down" || ifaceDown) && primaryID != "" && primaryID == ifaceID {
							key := fipObservationKey{
								vmID:          vmID,
								primaryID:     primaryID,
								fipID:         canonicalFIPID(fipID),
								ip:            ip,
								fipState:      st,
								embeddedState: embeddedFIPState(primary),
							}
							if downTracker.observe(ctx, key, t.FIPPollInterval) {
								if flag, ok := ctx.Value(acceptedDownKey{}).(*bool); ok && flag != nil {
									*flag = true
								}
								return ip, fipID, nil
							}
						} else {
							downTracker.reset()
						}
					} else {
						downTracker.reset()
					}
				} else {
					downTracker.reset()
				}
			} else {
				downTracker.reset()
			}
		} else {
			downTracker.reset()
		}
		if attempt == 0 {
			report(i18n.T("Waiting for floating IP %s to attach...", "Ожидание привязки floating IP %s..."), fipDisplay(fip))
		} else if attempt%fipProgressEvery == 0 {
			report(i18n.T("Still waiting for floating IP %s (state %q, %s)", "Всё ещё ждём floating IP %s (состояние %q, %s)"),
				fipDisplay(fip), fip.State, elapsed())
		}
		if attempt == 11 {
			break
		}
		select {
		case <-ctx.Done():
			return knownIP, fipID, ctx.Err()
		case <-time.After(t.FIPPollInterval):
		}
		updated, err := cloud.GetFloatingIP(ctx, fipID)
		if err != nil || updated == nil {
			fipFresh = false
			downTracker.reset()
			continue
		}
		fipFresh = true
		fip = updated
		if ip := trustedFIPAddress(fip, fipID); ip != "" {
			knownIP = ip
		} else if rawIP := strings.TrimSpace(fip.IPAddress); rawIP != "" && knownIP != "" && rawIP != knownIP {
			knownIP = ""
		}
	}

	return "", fipID, clerrors.New(clerrors.CodeAPIError,
		i18n.Tf("floating IP %s attachment to VM %s was not confirmed after %s (state %s)",
			"привязка floating IP %s к ВМ %s не подтверждена за %s (состояние %s)",
			fipDisplay(fip), vmDisplay(vmID), elapsed(), strconv.Quote(fip.State)),
		"")
}

// createBootFIP makes a free floating IP to attach to the VM at creation.
// When that fails the VM still gets an IP after boot (nil, nil) — except on
// a quota rejection: the IP would fail after boot too, and the VM would be
// billed with no way in, so that is an error before anything is created.
//
// The address of an earlier call whose create got no answer is looked for
// first, by its exact name in sf (floatingip.Settle): found, it is taken;
// not found, the call asks before it reserves another (an AskError). A
// create of this call with no answer is not sent again: the call stops
// before the VM, with the mark of the address in sf (a LostError the
// caller writes), and no VM is billed beside an address nothing finds
// (D107; «Риск», conclusion 180, (а)). sf is changed in memory only.
func (e *Engine) createBootFIP(ctx context.Context, projectID, azID, vmName string, sf *state.File, save func() error) (*provision.FloatingIP, bool, error) {
	expected, hasExpected := ExpectedFIP(ctx)
	consentHooks := fipConsentHooksFrom(ctx)
	approvedLostAsk := consentHooks.approvedLostAsk
	fips, fipErr := e.Cloud.ListFloatingIPs(ctx, projectID)
	if fipErr != nil {
		if failedFIPLookup(fipErr) {
			return nil, false, fipErr
		}
		if _, ask := floatingip.PeekSettle(nil, sf, projectID, vmName, "", floatingip.Free); ask != nil {
			if approvedLostAsk == "" || LostFIPAskSig(ask) != approvedLostAsk {
				return nil, false, askAddress(ask)
			}
		}
		if hasExpected || approvedLostAsk != "" {
			return nil, false, &FIPChoiceChangedError{Expected: expected}
		}
		code := clerrors.Reason(fipErr)
		if code == "" || code == clerrors.ReasonGeneral {
			code = clerrors.CodeAPIError
		}
		return nil, false, clerrors.Wrap(code,
			i18n.Tf("could not verify floating IP availability before creating VM %s (%s); nothing was created",
				"не удалось проверить доступность floating IP до создания ВМ %s (%s); ничего не создано",
				strconv.Quote(vmName), code),
			i18n.T("Nothing was created. Retry once the cloud API is reachable.",
				"Ничего не создано. Повторите вызов, когда API облака будет доступен."),
			fipErr)
	}
	if consentHooks.reloadState != nil {
		if err := consentHooks.reloadState(); err != nil {
			return nil, false, err
		}
	}
	f, ask := floatingip.PeekSettle(fips, sf, projectID, vmName, "", floatingip.Free)
	actualAskSig := LostFIPAskSig(ask)
	if actualAskSig != approvedLostAsk {
		if ask != nil {
			return nil, false, askAddress(ask)
		}
		actual := FIPChoice{}
		if f != nil {
			actual = FIPChoice{Name: f.Name, ID: f.ID, Reused: true}
		} else if left := leftBootFIPIn(fips, projectID, vmName, sf); left != nil {
			actual = FIPChoice{Name: left.Name, ID: left.ID, Reused: true}
		} else {
			actual = FIPChoice{Name: floatingip.FreeName(sf, fips, projectID, provision.DefaultBootFIPName(vmName)), Reused: false}
		}
		return nil, false, &FIPChoiceChangedError{Expected: expected, Actual: actual}
	}
	if f != nil {
		actual := FIPChoice{Name: f.Name, ID: f.ID, Reused: true}
		if hasExpected && actual != expected {
			return nil, false, &FIPChoiceChangedError{Expected: expected, Actual: actual}
		}
		var err error
		if save != nil {
			f, err = floatingip.SettleKeepIn(fips, sf, projectID, vmName, "", floatingip.Free)
			if err == nil && f != nil {
				_ = save()
			}
		} else {
			f, err = floatingip.SettleIn(fips, sf, projectID, vmName, "", floatingip.Free)
		}
		if err != nil {
			return nil, false, askAddress(err)
		}
		if f != nil {
			e.Printer.StepDone(i18n.Tf("Taking floating IP %s, which an earlier call reserved with no answer",
				"Беру floating IP %s, который прошлый вызов зарезервировал без ответа облака", f.IPAddress))
			return e.settledBootFIP(ctx, f, projectID, false), false, nil
		}
	}
	// A free boot FIP of this VM name left by an earlier evo run (its release
	// failed after a 409, break r3a R3A-2) is taken instead of a second
	// billed address. An unresolved create is reconciled only by its receipt.
	if ask == nil {
		if f := leftBootFIPIn(fips, projectID, vmName, sf); f != nil {
			actual := FIPChoice{Name: f.Name, ID: f.ID, Reused: true}
			if hasExpected && actual != expected {
				return nil, false, &FIPChoiceChangedError{Expected: expected, Actual: actual}
			}
			e.Printer.StepDone(i18n.Tf("Reusing floating IP %s left by an earlier run",
				"Использую floating IP %s, оставшийся от прошлого запуска", f.IPAddress))
			return f, false, nil
		}
	}
	name := floatingip.FreeName(sf, fips, projectID, provision.DefaultBootFIPName(vmName))
	actual := FIPChoice{Name: name, Reused: false}
	if hasExpected && actual != expected {
		return nil, false, &FIPChoiceChangedError{Expected: expected, Actual: actual}
	}
	if ask != nil {
		answerLostFIPMark(sf, ask.Mark)
	}
	var pendingMark state.LostFloatingIP
	fip, err := floatingip.Reserve(ctx, e.Cloud, provision.CreateFloatingIPRequest{
		Name:               name,
		ProjectID:          projectID,
		AvailabilityZoneID: azID,
	}, floatingip.Free, e.timings().FIPLookupInterval, e.Printer.StepDone, floatingip.ReserveHooks{
		BeforeCreate: func(attempt string) error {
			pendingMark = state.LostFloatingIP{
				Name:        name,
				Attempt:     attempt,
				ProjectID:   projectID,
				VMName:      vmName,
				RequestedAt: clock.Now(),
				CreatedBy:   e.Maker(),
			}
			if sf != nil {
				floatingip.Note(sf, pendingMark)
			}
			if save != nil {
				if err := save(); err != nil {
					if sf != nil {
						floatingip.Forget(sf, pendingMark)
					}
					return err
				}
			}
			return nil
		},
		OnRefused: func(attempt string) error {
			if sf != nil {
				floatingip.Forget(sf, pendingMark)
			}
			if save != nil {
				if err := save(); err != nil {
					if sf != nil {
						floatingip.Note(sf, pendingMark)
					}
					return err
				}
			}
			return nil
		},
		OnCreated: func(created *provision.FloatingIP, attempt string) error {
			if created != nil && created.ID != "" {
				pendingMark.ID = created.ID
				if sf != nil {
					floatingip.Note(sf, pendingMark)
				}
				if save != nil {
					return save()
				}
			}
			return nil
		},
	})
	if persist, ok := floatingip.AsPersist(err); ok {
		return nil, false, e.persistAddressError(persist, "")
	}
	if lost, ok := floatingip.AsLost(err); ok {
		floatingip.Note(sf, state.LostFloatingIP{Name: lost.Name, Attempt: lost.Attempt, ProjectID: projectID, VMName: vmName,
			RequestedAt: clock.Now(), CreatedBy: e.Maker()})
		if save != nil {
			_ = save()
		}
		return nil, false, LostAddressError(lost, "", "")
	}
	if err != nil {
		if provision.IsQuotaError(err) {
			return nil, false, clerrors.Wrap(clerrors.CodeVMProvisionFailed,
				i18n.T("no public IP can be reserved: the floating IP quota is exhausted",
					"не удалось зарезервировать внешний IP: квота floating IP исчерпана"),
				i18n.T("Nothing was created. Raise the quota in the Cloud.ru console, or ask the person which floating IP may be released (list_floating_ips / release_floating_ip), then retry.",
					"Ничего не создано. Увеличьте квоту в консоли Cloud.ru или спросите человека, какой floating IP можно освободить ('evo vpc fips', 'evo vpc fip-release'), и повторите."),
				err)
		}
		if provision.IsNameTaken(err) {
			if provision.IsNameConflictBody(err) {
				return nil, false, clerrors.Wrap(clerrors.CodeVMProvisionFailed,
					i18n.Tf("floating IP name %s is already taken (Cloud.ru answered 409); no VM was created",
						"имя floating IP %s уже занято (Cloud.ru ответил 409); ВМ не создана", name),
					i18n.T("Nothing was created. Check existing floating IPs (list_floating_ips) and retry.",
						"Ничего не создано. Проверьте существующие floating IP ('evo vpc fips') и повторите."),
					err)
			}
			return nil, false, clerrors.Wrap(clerrors.CodeVMProvisionFailed,
				i18n.Tf("could not reserve floating IP %s due to an operation conflict (Cloud.ru answered 409); no VM was created",
					"не удалось зарезервировать floating IP %s из-за конфликта операции (Cloud.ru ответил 409); ВМ не создана", name),
				i18n.T("Nothing was created. Check existing floating IPs (list_floating_ips) and retry.",
					"Ничего не создано. Проверьте существующие floating IP ('evo vpc fips') и повторите."),
				err)
		}
		// Refused: no address came of it (floatingip.Refused).
		e.Printer.Warning(i18n.Tf("could not reserve a public IP before creating the VM (%v); it will be attached after boot, which can make the first boot slow",
			"не удалось зарезервировать внешний IP до создания ВМ (%v); он будет привязан после загрузки, из-за этого первая загрузка может затянуться", err))
		return nil, false, nil
	}
	if fip != nil && fip.Name == "" {
		fip.Name = name
	}
	settled := e.settledBootFIP(ctx, fip, projectID, false)
	if settled == nil && fip != nil {
		if e.releaseBootFIP(fip, projectID) == nil {
			if sf != nil {
				floatingip.ForgetByID(sf, projectID, fip.ID)
			}
			if save != nil {
				_ = save()
			}
		}
	}
	return settled, settled != nil, nil
}

func (e *Engine) persistAddressError(persist *floatingip.PersistError, vmID string) error {
	cause := e.deployStateError(persist.Err)
	if persist.Stage == floatingip.PersistAfterCreate && persist.FIP != nil && persist.FIP.ID != "" {
		addr := strconv.Quote(persist.FIP.ID)
		if persist.FIP.IPAddress != "" {
			addr = strconv.Quote(persist.FIP.IPAddress) + " (" + strconv.Quote(persist.FIP.ID) + ")"
		}
		if vmID != "" {
			return clerrors.Wrap(clerrors.CodeConfigInvalid,
				i18n.Tf("floating IP %q (%s) was created for VM %q and is billed, but its recovery state could not be saved (%v)",
					"floating IP %q (%s) создан для ВМ %q и оплачивается, но не удалось сохранить его состояние для восстановления (%v)",
					persist.Name, addr, vmID, cause),
				i18n.T("Restore write access to local state and retry; check the address before creating or releasing another.",
					"Восстановите права записи в локальное состояние и повторите; проверьте адрес перед созданием или освобождением другого."),
				persist)
		}
		return clerrors.Wrap(clerrors.CodeConfigInvalid,
			i18n.Tf("floating IP %q (%s) was created and is billed, but its recovery state could not be saved (%v); no VM was created",
				"floating IP %q (%s) создан и оплачивается, но не удалось сохранить его состояние для восстановления (%v); ВМ не создана",
				persist.Name, addr, cause),
			i18n.T("Restore write access to local state and retry; check the address before creating or releasing another.",
				"Восстановите права записи в локальное состояние и повторите; проверьте адрес перед созданием или освобождением другого."),
			persist)
	}
	if persist.Stage == floatingip.PersistAfterRefusal {
		return clerrors.Wrap(clerrors.CodeConfigInvalid,
			i18n.Tf("floating IP %q creation was refused, and its local recovery receipt could not be cleared (%v)",
				"создание floating IP %q отклонено, но не удалось удалить его локальную квитанцию восстановления (%v)",
				persist.Name, cause),
			i18n.T("Restore write access to local state and retry.",
				"Восстановите права записи в локальное состояние и повторите."),
			persist)
	}
	return clerrors.Wrap(clerrors.CodeConfigInvalid,
		i18n.Tf("could not save floating IP recovery state before reserving %q (%v); nothing was created",
			"не удалось сохранить состояние восстановления до резервирования floating IP %q (%v); ничего не создано",
			persist.Name, cause),
		i18n.T("Restore write access to local state and retry.",
			"Восстановите права записи в локальное состояние и повторите."),
		persist)
}

// askAddress is the refusal of a call that reached the reserve of an
// address without the question its preview asks (DeployAddressAsked):
// CONFIRMATION_REQUIRED, exit 3. A tool answers the question itself
// (floatingip.AsAsk finds it in the chain); nothing was sent.
func askAddress(err error) error {
	ask, ok := floatingip.AsAsk(err)
	if !ok {
		return err
	}
	return clerrors.Wrap(clerrors.CodeConfirmationRequired,
		i18n.Tf("floating IP %s, which an earlier run asked for, got no answer from the cloud, and its address could not be identified in the list: the request may have been accepted, and the address billed. No second address was requested",
			"floating IP %s, который запросил прошлый запуск, не получил ответа облака, и установить его адрес по списку не удалось: запрос мог быть принят, а адрес — тарифицироваться. Второй адрес не запрашивался", ask.Mark.Name),
		i18n.Tf("Check list_floating_ips for the name %s; whether to reserve another address is the person's to answer.",
			"Проверьте 'evo vpc fips' по имени %s, затем запустите команду в терминале и ответьте на вопрос: резервировать ли другой адрес, решает человек.", ask.Mark.Name),
		err)
}

// LostAddressError is the answer of a call stopped by the create of a
// floating IP that got no answer (floatingip.LostError): what may be
// billed, that nothing more was sent, and how to find it. vmID and vmState
// name the VM the address was for once it exists ("" before it). Its
// reason is that of the create — API_ERROR, API_UNREACHABLE, INTERRUPTED:
// the outcome is not known (intent.OutcomeUnknown).
func LostAddressError(lost *floatingip.LostError, vmID, vmState string) error {
	code := clerrors.Reason(lost.Err)
	if code == clerrors.ReasonGeneral || code == clerrors.ReasonInterrupted {
		code = clerrors.CodeAPIError
	}
	if vmID == "" {
		return clerrors.Wrap(code,
			i18n.Tf("reserving floating IP %s got no answer from the cloud (%v): the request may have been accepted, and the address billed. No VM was created, and no second address was requested",
				"резервирование floating IP %s не получило ответа облака (%v): запрос мог быть принят, а адрес — тарифицироваться. ВМ не создана, второй адрес не запрашивался", lost.Name, lost.Err),
			i18n.Tf("Check list_floating_ips for the name %s, then repeat the same call: it takes that address if the list confirms the create receipt and shows it bound to nothing; if the list does not show it, the call asks first — whether to reserve another address is the person's to answer.",
				"Проверьте 'evo vpc fips' по имени %s и повторите ту же команду: она возьмёт этот адрес, если список подтверждает метку запроса и показывает адрес ни к чему не привязанным; если списка с ним нет, команда сначала спросит — резервировать ли другой адрес, решает человек.", lost.Name),
			lost)
	}
	// The state is the cloud's word, in quotes; none reported is evo's
	// own words, not a value to quote (Астра #2199).
	state := i18n.T("its state not reported", "состояние не сообщается")
	if vmState != "" {
		state = i18n.Tf("state %s", "состояние %s", strconv.Quote(vmState))
	}
	return clerrors.Wrap(code,
		i18n.Tf("VM %s is created (%s) and billed, but reserving its floating IP %s got no answer from the cloud (%v): the request may have been accepted, and the address billed. No second address was requested",
			"ВМ %s создана (%s) и тарифицируется, но резервирование её floating IP %s не получило ответа облака (%v): запрос мог быть принят, а адрес — тарифицироваться. Второй адрес не запрашивался", vmID, state, lost.Name, lost.Err),
		i18n.Tf("Check list_floating_ips for the name %s and the VM with vm_get %s, then repeat the same call: it takes that address if the list confirms the create receipt and shows it free or on this VM; if the list does not show it, the call asks first — whether to reserve another address is the person's to answer.",
			"Проверьте 'evo vpc fips' по имени %s и ВМ — 'evo vm get %s', затем повторите ту же команду: она возьмёт этот адрес, если список подтверждает метку запроса и показывает адрес свободным или на этой ВМ; если списка с ним нет, команда сначала спросит — резервировать ли другой адрес, решает человек.", lost.Name, vmID),
		lost)
}

// settlePolls is how many polls a floating IP still being created is
// waited for: Timings.FIPSettleTimeout over FIPPollInterval (12 in
// production). A count, not a deadline on the wall clock: a slow API or a
// coarse timer (Windows, CI #283) makes the same polls, each no shorter.
func (t Timings) settlePolls() int {
	return max(1, int(t.FIPSettleTimeout/t.FIPPollInterval))
}

// settledBootFIP waits, up to Timings.settlePolls, for a boot FIP
// still being created to be free: handed to the VM create in "creating",
// it made the create fail with 422 «… from current state» (cloud-e2e
// #121). One not ready in time stays the VM's: created without it, the VM
// gets it after boot (waitBootFIP), so no second address is reserved. One
// that failed to create is released, and the VM gets an IP after boot as
// when none could be reserved (nil).
func (e *Engine) settledBootFIP(ctx context.Context, fip *provision.FloatingIP, projectID string, releaseOnError ...bool) *provision.FloatingIP {
	release := true
	if len(releaseOnError) > 0 {
		release = releaseOnError[0]
	}
	t := e.timings()
	last := ""
	for poll := 0; poll < t.settlePolls() && !fip.Available() && !strings.HasPrefix(fip.State, "error"); poll++ {
		if fip.State != last {
			last = fip.State
			e.Printer.Step(0, 0, i18n.Tf("Floating IP %s: %s, waiting until it is ready…", "Floating IP %s: %s, жду, пока он будет готов…", fip.IPAddress, strconv.Quote(fip.State)))
		}
		select {
		case <-ctx.Done():
			return fip
		case <-time.After(t.FIPPollInterval):
		}
		if f, err := e.Cloud.GetFloatingIP(ctx, fip.ID); err == nil && f != nil {
			if f.Name == "" {
				f.Name = fip.Name
			}
			fip = f
		}
	}
	switch {
	case fip.Available():
	case strings.HasPrefix(fip.State, "error"):
		e.Printer.Warning(i18n.Tf("floating IP %s could not be created (state %s); the VM gets a public IP after boot",
			"floating IP %s не создался (состояние %s); внешний IP ВМ получит после загрузки", fip.IPAddress, strconv.Quote(fip.State)))
		if release {
			_ = e.releaseBootFIP(fip, projectID) // the warning is printed
		}
		return nil
	default:
		e.Printer.Warning(i18n.Tf("floating IP %s is not ready yet (state %s); the VM is created without it and gets it after boot, which can make the first boot slow",
			"floating IP %s ещё не готов (состояние %s); ВМ создаётся без него и получит его после загрузки, из-за этого первая загрузка может затянуться", fip.IPAddress, strconv.Quote(fip.State)))
	}
	return fip
}

// BootFIPAttachID is the boot FIP the VM create attaches: one that is free
// (settledBootFIP); one still being created goes on after boot.
func BootFIPAttachID(fip *provision.FloatingIP) string {
	if fip == nil || !fip.Available() {
		return ""
	}
	return fip.ID
}

// leftBootFIPIn finds a unique free evo-created boot FIP of vmName in fips, or
// nil when open receipts exist, no evo create marker is present, or more than
// one candidate matches. Requiring the evo create marker prevents hijacking a
// pre-existing user floating IP that happens to bear the same name.
func leftBootFIPIn(fips []*provision.FloatingIP, projectID, vmName string, sf *state.File) *provision.FloatingIP {
	// An outstanding create requires its matching receipt, even after consent
	// to reserve another address. Reuse by prefix would bypass Settle.
	if len(floatingip.Of(sf, projectID, vmName, "")) > 0 {
		return nil
	}
	// Two of the VM name are not told apart: none is taken (К1 of
	// conclusion 180) — the address of a call cut with no answer is found
	// by its exact name (floatingip.Settle), not by its prefix.
	var left *provision.FloatingIP
	for _, f := range fips {
		if f != nil && f.ID != "" && provision.IsBootFIPOf(f.Name, vmName) && f.Available() && floatingip.HasCreateMarker(f.Description) {
			if left != nil {
				return nil
			}
			left = f
		}
	}
	return left
}

// releaseBootFIP deletes a boot FIP whose VM was not created or was deleted.
func (e *Engine) releaseBootFIP(fip *provision.FloatingIP, projectID string) error {
	if fip == nil {
		return nil
	}
	// One still being created cannot be deleted yet (422 «… from current
	// state»): only that refusal is retried, up to Timings.settlePolls more
	// tries, rather than left billed (cloud-e2e #121); any other error is
	// warned of at once. The whole release is bounded too — those polls
	// and 30 s for the last delete — so a slow API cannot hold the rollback
	// for minutes. An address still refused then is named in the warning
	// (and in the MCP answer) to delete by hand.
	t := e.timings()
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(t.settlePolls())*t.FIPPollInterval+30*time.Second)
	defer cancel()
	var refused refusals
	for try := 0; ; try++ {
		err := e.Cloud.DeleteFloatingIP(ctx, fip.ID, projectID)
		if err == nil {
			return nil
		}
		// One refused token after a sleep: the next try takes a new one.
		if refusedToken(err) && !refused.keyRefused(err) {
			continue
		}
		if provision.NotInCurrentState(err) && try < t.settlePolls() {
			if try == 0 {
				e.Printer.StepDone(i18n.Tf("Floating IP %s is still being created; waiting to release it...",
					"floating IP %s ещё создаётся; жду, чтобы освободить его...", fip.IPAddress))
			}
			select {
			case <-ctx.Done():
			case <-time.After(t.FIPPollInterval):
				continue
			}
		}
		e.Printer.Warning(i18n.Tf("floating IP %s (%s) was not released: %v; delete it in the Cloud.ru console",
			"floating IP %s (%s) не освобождён: %v; удалите его в консоли Cloud.ru", fip.IPAddress, strconv.Quote(fip.ID), err))
		return err
	}
}

type strictHeldFIPKey struct{}

type heldFIPPinKey struct{}

type heldFIPPin struct {
	ip           string
	sig          string
	beforeAttach func() error
}

func sameLostFIPMark(a, b state.LostFloatingIP) bool {
	a, b = a.Stored(), b.Stored()
	return a.Attempt == b.Attempt &&
		a.ID == b.ID &&
		a.Name == b.Name &&
		projectscope.Canonical(a.ProjectID) == projectscope.Canonical(b.ProjectID) &&
		a.VMName == b.VMName &&
		a.VMID == b.VMID &&
		a.Answered == b.Answered
}

func sameProjectLostFIPMarks(a, b *state.File, projectID string) bool {
	canon := projectscope.Canonical(projectID)
	collect := func(sf *state.File) []state.LostFloatingIP {
		if sf == nil {
			return nil
		}
		var out []state.LostFloatingIP
		for _, m := range sf.LostFloatingIPs {
			stored := m.Stored()
			if projectscope.Canonical(stored.ProjectID) == canon {
				out = append(out, stored)
			}
		}
		return out
	}
	ma, mb := collect(a), collect(b)
	if len(ma) != len(mb) {
		return false
	}
	for i := range ma {
		if !sameLostFIPMark(ma[i], mb[i]) {
			return false
		}
	}
	return true
}

type acceptedDownKey struct{}

// confirmHeldFIP positively verifies that a held/boot floating IP is attached
// to vmID (or its primary interface) before SSH/upload. If it is free, it
// attaches it to vmID's primary interface. Any read failure, attach failure,
// transitional state, NAT binding, foreign binding, or unverified in_use state
// returns an error so deploy stops with 0 SSH connects and 0 uploads while
// keeping the deployment resumable.
func (e *Engine) confirmHeldFIP(ctx context.Context, fip *provision.FloatingIP, vmID, projectID string) (string, string, error) {
	return e.waitBootFIP(context.WithValue(ctx, strictHeldFIPKey{}, true), fip, vmID, projectID)
}

// fipOwnerRefsConsistentWithVM reports whether every structural owner reference
// on a floating IP card (nat_gateway, vm, interface.vm_id, interface.vm,
// interface.nat_gateway) is consistent with vmID and free of foreign or
// conflicting owners.
func fipOwnerRefsConsistentWithVM(f *provision.FloatingIP, vmID string) bool {
	return f != nil && f.OwnerRefsConsistentWithVM(vmID)
}

// ifaceEmbeddedDown reports whether a VM's primary interface carries an
// embedded floating_ip object whose state is "down". Even when the top-level
// GetFloatingIP card reports "active"/"in_use", an embedded "down" must go
// through the sustained "down" confirmation path.
func ifaceEmbeddedDown(primary *provision.VMInterface) bool {
	return primary != nil && primary.FloatingIP != nil && strings.TrimSpace(primary.FloatingIP.State) == "down"
}

func embeddedFIPState(primary *provision.VMInterface) string {
	if primary == nil || primary.FloatingIP == nil {
		return ""
	}
	return strings.TrimSpace(primary.FloatingIP.State)
}

func canonicalFIPID(id string) string {
	return strings.ToLower(strings.TrimSpace(id))
}

// fipObservationKey identifies a complete, valid floating IP binding observed
// on a single poll iteration. Consecutive "down" confirmations only accumulate
// while the full tuple (VM, primary interface, canonical FIP ID, valid IP,
// top-level FIP state, and embedded interface FIP state) remains unchanged.
type fipObservationKey struct {
	vmID          string
	primaryID     string
	fipID         string
	ip            string
	fipState      string
	embeddedState string
}

type downConfirmTracker struct {
	last  fipObservationKey
	count int
}

func (d *downConfirmTracker) reset() {
	d.last = fipObservationKey{}
	d.count = 0
}

func (d *downConfirmTracker) observe(ctx context.Context, key fipObservationKey, interval time.Duration) bool {
	if key.vmID == "" || key.primaryID == "" || key.fipID == "" || key.ip == "" {
		d.reset()
		return false
	}
	if d.last == key {
		d.count++
	} else {
		d.last = key
		d.count = 1
	}
	return downConfirmedSufficient(ctx, d.count, interval)
}

// resolveConfirmedFIPAddress validates and resolves the public IP address from
// the floating IP card f (and, when f.IPAddress is empty, from the VM's
// unambiguous primary interface in detail) using provision.ConfirmedIPAddress.
// Non-empty invalid IP values are rejected fail-closed without falling back.
func resolveConfirmedFIPAddress(f *provision.FloatingIP, detail *provision.VMDetail, vmID, fipID, expectedIP string, requireExpected bool) (string, error) {
	wantIP := strings.TrimSpace(expectedIP)
	if requireExpected {
		validWant, ok := provision.ConfirmedIPAddress(wantIP)
		if !ok {
			return "", fipAddressUnconfirmedErr(fipID, vmID,
				fmt.Sprintf("floating IP %q address for VM %q could not be confirmed before SSH", fipID, vmID),
				fmt.Sprintf("адрес floating IP %q для ВМ %q не подтверждён перед SSH", fipID, vmID), nil)
		}
		wantIP = validWant
	} else if wantIP != "" {
		if validWant, ok := provision.ConfirmedIPAddress(wantIP); ok {
			wantIP = validWant
		} else {
			wantIP = ""
		}
	}

	rawIP := ""
	if f != nil {
		rawIP = strings.TrimSpace(f.IPAddress)
	}
	if rawIP != "" {
		validIP, ok := provision.ConfirmedIPAddress(rawIP)
		if !ok {
			return "", fipAddressUnconfirmedErr(fipID, vmID,
				fmt.Sprintf("floating IP %q returned invalid IP address %q for VM %q", fipID, rawIP, vmID),
				fmt.Sprintf("floating IP %q вернул некорректный IP-адрес %q для ВМ %q", fipID, rawIP, vmID), nil)
		}
		if detail != nil {
			if primary := detail.ExplicitPrimaryInterface(); primary != nil && primary.FloatingIP != nil {
				if rawIfaceIP := strings.TrimSpace(primary.FloatingIP.IPAddress); rawIfaceIP != "" {
					ifaceIP, ok := provision.ConfirmedIPAddress(rawIfaceIP)
					if !ok || ifaceIP != validIP {
						return "", fipAddressUnconfirmedErr(fipID, vmID,
							fmt.Sprintf("floating IP %q address for VM %q could not be confirmed before SSH", fipID, vmID),
							fmt.Sprintf("адрес floating IP %q для ВМ %q не подтверждён перед SSH", fipID, vmID), nil)
					}
				}
			}
		}
		if requireExpected && validIP != wantIP {
			return "", fipAddressUnconfirmedErr(fipID, vmID,
				fmt.Sprintf("floating IP %q address for VM %q could not be confirmed before SSH", fipID, vmID),
				fmt.Sprintf("адрес floating IP %q для ВМ %q не подтверждён перед SSH", fipID, vmID), nil)
		}
		return validIP, nil
	}

	return confirmFIPAddressInDetailWithDown(detail, vmID, fipID, wantIP, requireExpected, true)
}

// ifaceFIPConsistent reports whether a VM interface's embedded floating_ip
// object agrees with f: any non-empty embedded state must be a confirmed
// attached state (an empty embedded state defers to the authoritative
// GetFloatingIP card), and ID and IP address must be valid and agree when present.
func ifaceFIPConsistent(ifaceFIP *provision.IfaceFloatingIP, f *provision.FloatingIP) bool {
	if ifaceFIP == nil {
		return true
	}
	if st := strings.TrimSpace(ifaceFIP.State); st != "" && !isConfirmedFIPState(st) {
		return false
	}
	if f != nil && f.ID != "" && ifaceFIP.ID != "" && !provision.SameFloatingIPID(ifaceFIP.ID, f.ID) {
		return false
	}
	rawIfaceIP := strings.TrimSpace(ifaceFIP.IPAddress)
	if rawIfaceIP != "" {
		ifaceIP, ok := provision.ConfirmedIPAddress(rawIfaceIP)
		if !ok {
			return false
		}
		if f != nil {
			if rawFIP := strings.TrimSpace(f.IPAddress); rawFIP != "" {
				fipIP, fok := provision.ConfirmedIPAddress(rawFIP)
				if !fok || ifaceIP != fipIP {
					return false
				}
			}
		}
	}
	return true
}

func (e *Engine) fipOwnedByVM(ctx context.Context, f *provision.FloatingIP, vmID string, detail *provision.VMDetail) (owned bool, foreign bool, detailErr error) {
	if f == nil || vmID == "" {
		return false, false, nil
	}
	if !fipOwnerRefsConsistentWithVM(f, vmID) {
		return false, true, nil
	}
	// Require a structured owner reference directly on GetFloatingIP; never
	// infer ownership for an ownerless GetFloatingIP card from GetVMDetail.
	if f.BoundVMID() == "" && f.BoundInterfaceID() == "" {
		if f.Bound() {
			return false, true, nil
		}
		return false, false, nil
	}
	if detail == nil {
		var err error
		detail, err = e.Cloud.GetVMDetail(ctx, vmID)
		if err != nil {
			return false, false, err
		}
	}
	primaryID := ""
	if detail != nil {
		if err := floatingip.ValidateVMDetail(detail, vmID); err != nil {
			return false, false, err
		}
		if len(detail.Interfaces) > 0 {
			if detail.PrimaryInterfaceCount() > 1 {
				return false, false, nil
			}
			primary := detail.ExplicitPrimaryInterface()
			if primary == nil || strings.TrimSpace(primary.ID) == "" {
				return false, false, nil
			}
			primaryID = primary.ID
			if primary.FloatingIP != nil && !ifaceFIPConsistent(primary.FloatingIP, f) {
				return false, false, nil
			}
		}
	}
	if f.BoundElsewhere(vmID, primaryID) {
		return false, true, nil
	}
	if !fipConfirmedOnVMAllowDown(f, f.ID, vmID, primaryID) {
		return false, false, nil
	}
	return true, false, nil
}

// ErrFIPBoundToOtherVM distinguishes a verified foreign attachment from
// an incomplete or inconsistent response about the expected binding.
var ErrFIPBoundToOtherVM = i18n.Err("floating IP is attached to another VM", "floating IP привязан к другой ВМ")

type heldFIPUnconfirmedError struct {
	err error
}

func (e *heldFIPUnconfirmedError) Error() string { return e.err.Error() }
func (e *heldFIPUnconfirmedError) Unwrap() error { return e.err }

func heldFIPUnconfirmedErr(fipID, vmID, msgEN, msgRU string, cause error) error {
	if isAuthLookupErr(cause) || provision.IsVMIDMismatch(cause) {
		return cause
	}
	hint := i18n.T("The deployment record was kept so you can resume 'evo deploy' once the floating IP binding is confirmed (or inspect with 'evo vpc fips').",
		"Запись развёртывания сохранена: повторите 'evo deploy', когда привязка floating IP подтвердится (или проверьте 'evo vpc fips').")
	if cause != nil {
		return &heldFIPUnconfirmedError{err: clerrors.Wrap(clerrors.CodeVMProvisionFailed, i18n.T(msgEN, msgRU), hint, cause)}
	}
	return &heldFIPUnconfirmedError{err: clerrors.New(clerrors.CodeVMProvisionFailed, i18n.T(msgEN, msgRU), hint)}
}

func fipAddressUnconfirmedErr(fipID, vmID, msgEN, msgRU string, cause error) error {
	if cause != nil {
		return clerrors.Wrap(clerrors.CodeAPIError, i18n.T(msgEN, msgRU), "", cause)
	}
	return clerrors.New(clerrors.CodeAPIError, i18n.T(msgEN, msgRU), "")
}

// isActiveFIPState reports whether state is an active attached floating IP
// state without requiring consecutive "down" confirmation reads.
func isActiveFIPState(state string) bool {
	return state == "in_use" || state == "active"
}

// isConfirmedFIPState reports whether state is an established attached floating
// IP state, rejecting transitional states (such as detaching, attaching,
// creating, updating), available, deleting, error*, and empty/unknown states.
func isConfirmedFIPState(state string) bool {
	switch state {
	case "in_use", "active", "down":
		return true
	default:
		return false
	}
}

// confirmFIPAddressOnVM independently confirms the destination IP address for
// fipID on vmID by inspecting vmID's unambiguous primary network interface.
// When requireExpected is true (read-only verification of a fixed target
// address), the confirmed primary interface address must equal expectedIP.
func (e *Engine) confirmFIPAddressOnVM(ctx context.Context, vmID, fipID, expectedIP string, requireExpected bool) (string, error) {
	if vmID == "" || (requireExpected && strings.TrimSpace(expectedIP) == "") {
		return "", fipAddressUnconfirmedErr(fipID, vmID,
			fmt.Sprintf("floating IP %q address for VM %q could not be confirmed before SSH", fipID, vmID),
			fmt.Sprintf("адрес floating IP %q для ВМ %q не подтверждён перед SSH", fipID, vmID), nil)
	}
	detail, err := e.Cloud.GetVMDetail(ctx, vmID)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fipAddressUnconfirmedErr(fipID, vmID,
			fmt.Sprintf("could not confirm floating IP %q address on VM %q before SSH", fipID, vmID),
			fmt.Sprintf("не удалось подтвердить адрес floating IP %q на ВМ %q перед SSH", fipID, vmID), err)
	}
	if err := floatingip.ValidateVMDetail(detail, vmID); err != nil {
		return "", err
	}
	return confirmFIPAddressInDetail(detail, vmID, fipID, expectedIP, requireExpected)
}

func confirmFIPAddressInDetail(detail *provision.VMDetail, vmID, fipID, expectedIP string, requireExpected bool) (string, error) {
	return confirmFIPAddressInDetailWithDown(detail, vmID, fipID, expectedIP, requireExpected, false)
}

func confirmFIPAddressInDetailWithDown(detail *provision.VMDetail, vmID, fipID, expectedIP string, requireExpected, allowDown bool) (string, error) {
	wantIP := strings.TrimSpace(expectedIP)
	wantFIPID := strings.TrimSpace(fipID)
	if vmID == "" || (requireExpected && wantIP == "") || detail == nil || (detail.ID != "" && detail.ID != vmID) {
		return "", fipAddressUnconfirmedErr(fipID, vmID,
			fmt.Sprintf("floating IP %q address for VM %q could not be confirmed before SSH", fipID, vmID),
			fmt.Sprintf("адрес floating IP %q для ВМ %q не подтверждён перед SSH", fipID, vmID), nil)
	}
	if ierr := checkVMInterfacesFIP(detail, vmID, wantFIPID, false); ierr != nil {
		return "", ierr
	}
	primary := detail.ExplicitPrimaryInterface()
	if primary == nil || strings.TrimSpace(primary.ID) == "" {
		return "", noPrimaryInterfaceError(vmID, wantFIPID)
	}
	if primary.HasConflictingFloatingIPIDs() || primary.FloatingIP == nil {
		return "", fipAddressUnconfirmedErr(fipID, vmID,
			fmt.Sprintf("floating IP %q address for VM %q could not be confirmed before SSH", fipID, vmID),
			fmt.Sprintf("адрес floating IP %q для ВМ %q не подтверждён перед SSH", fipID, vmID), nil)
	}
	ip, ok := provision.ConfirmedIPAddress(primary.FloatingIP.IPAddress)
	stateOK := isActiveFIPState(strings.TrimSpace(primary.FloatingIP.State))
	if allowDown {
		stateOK = isConfirmedFIPState(strings.TrimSpace(primary.FloatingIP.State))
	}
	if !ok || !stateOK {
		return "", fipAddressUnconfirmedErr(fipID, vmID,
			fmt.Sprintf("floating IP %q address for VM %q could not be confirmed before SSH", fipID, vmID),
			fmt.Sprintf("адрес floating IP %q для ВМ %q не подтверждён перед SSH", fipID, vmID), nil)
	}
	resolvedID := primary.ResolvedFloatingIPID()
	if wantFIPID != "" && (resolvedID == "" || !provision.SameFloatingIPID(resolvedID, wantFIPID)) {
		return "", fipAddressUnconfirmedErr(fipID, vmID,
			fmt.Sprintf("floating IP %q address for VM %q could not be confirmed before SSH", fipID, vmID),
			fmt.Sprintf("адрес floating IP %q для ВМ %q не подтверждён перед SSH", fipID, vmID), nil)
	}
	if requireExpected {
		if ip != wantIP {
			return "", fipAddressUnconfirmedErr(fipID, vmID,
				fmt.Sprintf("floating IP %q address for VM %q could not be confirmed before SSH", fipID, vmID),
				fmt.Sprintf("адрес floating IP %q для ВМ %q не подтверждён перед SSH", fipID, vmID), nil)
		}
		return ip, nil
	}
	if wantIP != "" && ip != wantIP {
		return "", fipAddressUnconfirmedErr(fipID, vmID,
			fmt.Sprintf("floating IP %q address for VM %q could not be confirmed before SSH", fipID, vmID),
			fmt.Sprintf("адрес floating IP %q для ВМ %q не подтверждён перед SSH", fipID, vmID), nil)
	}
	return ip, nil
}

// verifyHeldFIPReadOnly confirms via read-only cloud calls that fipID is
// currently attached to vmID (by consistent structural VM/interface ownership
// on GetFloatingIP matching vmID and its primary interface) and resolves to
// expectedIP before starting a first SSH connection without a stored host key
// fingerprint.
func (e *Engine) verifyHeldFIPReadOnly(ctx context.Context, fipID, vmID, expectedIP string) error {
	return e.verifyHeldFIPReadOnlyWithDetail(ctx, fipID, vmID, expectedIP, nil)
}

func (e *Engine) verifyHeldFIPReadOnlyWithDetail(ctx context.Context, fipID, vmID, expectedIP string, detail *provision.VMDetail) error {
	validExpectedIP, ipOK := provision.ConfirmedIPAddress(expectedIP)
	if fipID == "" || vmID == "" || !ipOK {
		return heldFIPUnconfirmedErr(fipID, vmID,
			fmt.Sprintf("floating IP %q attachment to VM %q could not be confirmed before SSH", fipID, vmID),
			fmt.Sprintf("привязка floating IP %q к ВМ %q не подтверждена перед SSH", fipID, vmID), nil)
	}
	expectedIP = validExpectedIP
	vctx, cancel := e.bounded(ctx)
	defer cancel()
	t := e.timings()
	maxPolls := t.settlePolls()
	var downTracker downConfirmTracker
	notifiedDown := false
	curDetail := detail
	var fipRefused, vmRefused refusals
	checkBound := func() error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if vctx.Err() != nil && e.past() {
			return &InProgress{Phase: "vm", Detail: "floating_ip"}
		}
		return nil
	}
	retryRefused := func(r *refusals, err error) (bool, error) {
		if !refusedToken(err) || r.keyRefused(err) {
			return false, nil
		}
		if cerr := checkBound(); cerr != nil {
			return false, cerr
		}
		if e.Auth != nil {
			tok, terr := e.Auth.Token(vctx)
			if terr != nil {
				if cerr := checkBound(); cerr != nil {
					return false, cerr
				}
				return false, heldFIPUnconfirmedErr(fipID, vmID,
					fmt.Sprintf("could not verify floating IP %q attachment to VM %q before SSH", fipID, vmID),
					fmt.Sprintf("не удалось проверить привязку floating IP %q к ВМ %q перед SSH", fipID, vmID), terr)
			}
			e.Cloud.SetToken(tok.Value)
		}
		return true, nil
	}

	for poll := 0; ; poll++ {
		if cerr := checkBound(); cerr != nil {
			return cerr
		}
		f, err := e.Cloud.GetFloatingIP(vctx, fipID)
		if err != nil {
			if cerr := checkBound(); cerr != nil {
				return cerr
			}
			retry, rerr := retryRefused(&fipRefused, err)
			if rerr != nil {
				return rerr
			}
			if retry {
				downTracker.reset()
				poll--
				continue
			}
			return heldFIPUnconfirmedErr(fipID, vmID,
				fmt.Sprintf("could not verify floating IP %q attachment to VM %q before SSH", fipID, vmID),
				fmt.Sprintf("не удалось проверить привязку floating IP %q к ВМ %q перед SSH", fipID, vmID), err)
		}
		fipRefused.keyRefused(nil)
		if f == nil || (f.ID != "" && !provision.SameFloatingIPID(f.ID, fipID)) {
			return heldFIPUnconfirmedErr(fipID, vmID,
				fmt.Sprintf("floating IP %q attachment to VM %q could not be confirmed before SSH", fipID, vmID),
				fmt.Sprintf("привязка floating IP %q к ВМ %q не подтверждена перед SSH", fipID, vmID), nil)
		}
		if f.OnNATGateway() {
			return heldFIPUnconfirmedErr(f.ID, vmID,
				fmt.Sprintf("floating IP %q is attached to a NAT gateway, not to VM %q", f.ID, vmID),
				fmt.Sprintf("floating IP %q привязан к NAT-шлюзу, а не к ВМ %q", f.ID, vmID), nil)
		}
		st := f.EffectiveState()
		if strings.HasPrefix(st, "error") || st == "deleting" || f.Available() {
			return heldFIPUnconfirmedErr(f.ID, vmID,
				fmt.Sprintf("floating IP %q (state %q) is not attached to VM %q", f.ID, st, vmID),
				fmt.Sprintf("floating IP %q (состояние %q) не привязан к ВМ %q", f.ID, st, vmID), nil)
		}
		gotIP := strings.TrimSpace(f.IPAddress)
		if gotIP != "" && gotIP != expectedIP {
			return heldFIPUnconfirmedErr(f.ID, vmID,
				fmt.Sprintf("floating IP %q now has address %q, not %q for VM %q", f.ID, gotIP, expectedIP, vmID),
				fmt.Sprintf("floating IP %q теперь имеет адрес %q, а не %q для ВМ %q", f.ID, gotIP, expectedIP, vmID), nil)
		}
		if poll > 0 || curDetail == nil {
			d, derr := e.Cloud.GetVMDetail(vctx, vmID)
			if derr != nil {
				if cerr := checkBound(); cerr != nil {
					return cerr
				}
				retry, rerr := retryRefused(&vmRefused, derr)
				if rerr != nil {
					return rerr
				}
				if retry {
					downTracker.reset()
					poll--
					continue
				}
				return heldFIPUnconfirmedErr(f.ID, vmID,
					fmt.Sprintf("could not verify floating IP %q attachment to VM %q before SSH", f.ID, vmID),
					fmt.Sprintf("не удалось проверить привязку floating IP %q к ВМ %q перед SSH", f.ID, vmID), derr)
			}
			vmRefused.keyRefused(nil)
			curDetail = d
		}
		if curDetail != nil && len(curDetail.Interfaces) > 0 {
			if ierr := checkVMInterfacesFIP(curDetail, vmID, fipID, true); ierr != nil {
				return heldFIPUnconfirmedErr(f.ID, vmID,
					fmt.Sprintf("floating IP %q is not confirmed attached to VM %q", f.ID, vmID),
					fmt.Sprintf("привязка floating IP %q к ВМ %q не подтверждена", f.ID, vmID), ierr)
			}
		}
		owned, foreign, derr := e.fipOwnedByVM(vctx, f, vmID, curDetail)
		if derr != nil {
			if cerr := checkBound(); cerr != nil {
				return cerr
			}
			return heldFIPUnconfirmedErr(f.ID, vmID,
				fmt.Sprintf("could not verify floating IP %q attachment to VM %q before SSH", f.ID, vmID),
				fmt.Sprintf("не удалось проверить привязку floating IP %q к ВМ %q перед SSH", f.ID, vmID), derr)
		}
		if foreign || !owned {
			return heldFIPUnconfirmedErr(f.ID, vmID,
				fmt.Sprintf("floating IP %q is not confirmed attached to VM %q", f.ID, vmID),
				fmt.Sprintf("привязка floating IP %q к ВМ %q не подтверждена", f.ID, vmID), nil)
		}
		if !isConfirmedFIPState(st) {
			return heldFIPUnconfirmedErr(f.ID, vmID,
				fmt.Sprintf("floating IP %q (state %q) is not confirmed attached to VM %q", f.ID, st, vmID),
				fmt.Sprintf("привязка floating IP %q (состояние %q) к ВМ %q не подтверждена", f.ID, st, vmID), nil)
		}
		var primary *provision.VMInterface
		if curDetail != nil && len(curDetail.Interfaces) > 0 && curDetail.PrimaryInterfaceCount() <= 1 {
			primary = curDetail.ExplicitPrimaryInterface()
		}
		ifaceDown := ifaceEmbeddedDown(primary)
		if st == "down" || ifaceDown {
			if primary == nil || strings.TrimSpace(primary.ID) == "" ||
				!fipConfirmedOnVMAllowDown(f, fipID, vmID, primary.ID) ||
				(primary.FloatingIP != nil && !ifaceFIPConsistent(primary.FloatingIP, f)) {
				return heldFIPUnconfirmedErr(f.ID, vmID,
					fmt.Sprintf("floating IP %q (state %q) is not confirmed attached to VM %q", f.ID, st, vmID),
					fmt.Sprintf("привязка floating IP %q (состояние %q) к ВМ %q не подтверждена", f.ID, st, vmID), nil)
			}
			resolvedIP, rerr := resolveConfirmedFIPAddress(f, curDetail, vmID, fipID, expectedIP, true)
			if rerr != nil {
				return heldFIPUnconfirmedErr(fipID, vmID,
					fmt.Sprintf("floating IP %q address for VM %q could not be confirmed before SSH", fipID, vmID),
					fmt.Sprintf("адрес floating IP %q для ВМ %q не подтверждён перед SSH", fipID, vmID), rerr)
			}
			key := fipObservationKey{
				vmID:          vmID,
				primaryID:     strings.TrimSpace(primary.ID),
				fipID:         canonicalFIPID(fipID),
				ip:            resolvedIP,
				fipState:      st,
				embeddedState: embeddedFIPState(primary),
			}
			if !downTracker.observe(vctx, key, t.FIPPollInterval) {
				if poll < maxPolls {
					if !notifiedDown && e.Printer != nil {
						notifiedDown = true
						e.Printer.Step(0, 0, i18n.Tf("Floating IP %s: %s, waiting until it is attached to the VM…",
							"Floating IP %s: %s, жду, пока он привяжется к ВМ…", fipDisplay(f), strconv.Quote(st)))
					}
					select {
					case <-vctx.Done():
						if cerr := checkBound(); cerr != nil {
							return cerr
						}
						return vctx.Err()
					case <-time.After(t.FIPPollInterval):
						continue
					}
				}
				return heldFIPUnconfirmedErr(f.ID, vmID,
					fmt.Sprintf("floating IP %q (state %q) is not confirmed attached to VM %q", f.ID, st, vmID),
					fmt.Sprintf("привязка floating IP %q (состояние %q) к ВМ %q не подтверждена", f.ID, st, vmID), nil)
			}
			if flag, ok := ctx.Value(acceptedDownKey{}).(*bool); ok && flag != nil {
				*flag = true
			}
			return nil
		}
		if _, rerr := resolveConfirmedFIPAddress(f, curDetail, vmID, fipID, expectedIP, true); rerr != nil {
			if gotIP == "" && curDetail == nil {
				if _, cerr := e.confirmFIPAddressOnVM(ctx, vmID, fipID, expectedIP, true); cerr == nil {
					return nil
				}
			}
			return heldFIPUnconfirmedErr(fipID, vmID,
				fmt.Sprintf("floating IP %q address for VM %q could not be confirmed before SSH", fipID, vmID),
				fmt.Sprintf("адрес floating IP %q для ВМ %q не подтверждён перед SSH", fipID, vmID), rerr)
		}
		return nil
	}
}

// verifyVMIPReadOnly confirms via read-only VM interface inspection that ip is
// currently bound on one of vmID's interfaces when a pre-first-SSH record lacks
// FloatingIPID. Returns the verified floating IP ID if present on the interface.
func (e *Engine) verifyVMIPReadOnly(ctx context.Context, vmID, ip string) (string, error) {
	validIP, ok := provision.ConfirmedIPAddress(ip)
	if vmID == "" || !ok {
		return "", fipAddressUnconfirmedErr("", vmID,
			fmt.Sprintf("public IP %q is not confirmed attached to VM %q before SSH", ip, vmID),
			fmt.Sprintf("привязка внешнего IP %q к ВМ %q не подтверждена перед SSH", ip, vmID), nil)
	}
	ip = validIP
	detail, err := e.Cloud.GetVMDetail(ctx, vmID)
	if err != nil {
		return "", heldFIPUnconfirmedErr("", vmID,
			fmt.Sprintf("could not verify public IP %q on VM %q before SSH", ip, vmID),
			fmt.Sprintf("не удалось проверить внешний IP %q на ВМ %q перед SSH", ip, vmID), err)
	}
	if err := floatingip.ValidateVMDetail(detail, vmID); err != nil {
		return "", err
	}
	return e.verifyVMIPOnDetail(ctx, detail, vmID, ip)
}

func (e *Engine) verifyVMIPOnDetail(ctx context.Context, detail *provision.VMDetail, vmID, ip string) (string, error) {
	validIP, ok := provision.ConfirmedIPAddress(ip)
	if !ok {
		return "", fipAddressUnconfirmedErr("", vmID,
			fmt.Sprintf("recorded public IP %q for VM %q is invalid", ip, vmID),
			fmt.Sprintf("записанный публичный IP %q для ВМ %q некорректен", ip, vmID), nil)
	}
	ip = validIP
	if detail == nil || (detail.ID != "" && detail.ID != vmID) || len(detail.Interfaces) == 0 {
		return "", heldFIPUnconfirmedErr("", vmID,
			fmt.Sprintf("public IP %q is not confirmed attached to VM %q before SSH", ip, vmID),
			fmt.Sprintf("привязка внешнего IP %q к ВМ %q не подтверждена перед SSH", ip, vmID), nil)
	}
	if ierr := checkVMInterfacesFIP(detail, vmID, "", true); ierr != nil {
		return "", ierr
	}
	if detail.PrimaryInterfaceCount() > 1 {
		return "", noPrimaryInterfaceError(vmID, "")
	}
	primary := detail.ExplicitPrimaryInterface()
	if primary != nil && primary.FloatingIP != nil {
		if ifaceIP := strings.TrimSpace(primary.FloatingIP.IPAddress); ifaceIP != "" && ifaceIP != ip {
			return primary.ResolvedFloatingIPID(), clerrors.New(clerrors.CodeAPIError,
				i18n.Tf("VM %[1]s interface %[2]s reports public IP %[3]s instead of recorded %[4]s",
					"интерфейс %[2]s ВМ %[1]s сообщает публичный IP %[3]s вместо записанного %[4]s",
					vmDisplay(vmID), quoteCloud(primary.ID), quoteCloud(ifaceIP), quoteCloud(ip)),
				"")
		}
	}
	for _, iface := range detail.Interfaces {
		if iface.Type == "direct_ip" && strings.TrimSpace(iface.IPAddress) == ip {
			st := strings.TrimSpace(iface.State)
			if st == "deleting" || strings.HasPrefix(st, "error") {
				continue
			}
			return "", nil
		}
	}
	if primary == nil || strings.TrimSpace(primary.ID) == "" {
		return "", noPrimaryInterfaceError(vmID, "")
	}
	if resolvedID := primary.ResolvedFloatingIPID(); resolvedID != "" {
		if primary.FloatingIP != nil && strings.TrimSpace(primary.FloatingIP.IPAddress) != "" && strings.TrimSpace(primary.FloatingIP.IPAddress) != ip {
			return resolvedID, heldFIPUnconfirmedErr(resolvedID, vmID,
				fmt.Sprintf("public IP %q is not confirmed attached to VM %q before SSH", ip, vmID),
				fmt.Sprintf("привязка внешнего IP %q к ВМ %q не подтверждена перед SSH", ip, vmID), nil)
		}
		if err := e.verifyHeldFIPReadOnlyWithDetail(ctx, resolvedID, vmID, ip, detail); err != nil {
			return resolvedID, err
		}
		return resolvedID, nil
	}
	if primary.FloatingIP != nil && strings.TrimSpace(primary.FloatingIP.IPAddress) == ip {
		// Without a floating IP ID we cannot query GetFloatingIP for structured
		// VM/interface ownership, so embedded "down" must never be accepted here.
		if isActiveFIPState(strings.TrimSpace(primary.FloatingIP.State)) {
			return "", nil
		}
	}
	return "", heldFIPUnconfirmedErr("", vmID,
		fmt.Sprintf("public IP %q is not confirmed attached to VM %q before SSH", ip, vmID),
		fmt.Sprintf("привязка внешнего IP %q к ВМ %q не подтверждена перед SSH", ip, vmID), nil)
}

func fipConfirmedOnVMAllowDown(f *provision.FloatingIP, expectedFIPID, vmID, ifaceID string) bool {
	if f == nil {
		return false
	}
	if f.EffectiveState() == "down" {
		cp := *f
		cp.State = "in_use"
		return cp.ConfirmedOnVM(expectedFIPID, vmID, ifaceID)
	}
	return f.ConfirmedOnVM(expectedFIPID, vmID, ifaceID)
}

func fipNotConfirmedError(f *provision.FloatingIP, vmID string) error {
	st := ""
	if f != nil {
		st = f.EffectiveState()
	}
	return clerrors.New(clerrors.CodeAPIError,
		i18n.Tf("floating IP %s attachment to VM %s was not confirmed (state %s)",
			"привязка floating IP %s к ВМ %s не подтверждена (состояние %s)",
			fipDisplay(f), vmDisplay(vmID), quoteCloud(st)),
		"")
}

const (
	// confirmedDownPolls is the number of consecutive clean confirmed "down"
	// reads (both GetFloatingIP and GetVMDetail succeeding and confirming
	// ownership + interface + IP) before accepting an attached "down" port.
	// 3 reads = 2 sleeps (10 s at 5 s interval), well within PreviewLookupTimeout
	// (20 s) and MCPCallBudget (45 s) while still rejecting down→error and
	// down→foreign-owner transitions on subsequent reads.
	confirmedDownPolls = 3
	// maxDetachingPolls bounds how many times waitBootFIP observes "detaching"
	// before returning a definitive API_ERROR/partial within a single MCP call.
	maxDetachingPolls = 3
	// maxUnownedActivePolls bounds how many times waitBootFIP observes an
	// "in_use"/"active" card without structured owner before exiting.
	maxUnownedActivePolls = 3
)

// hasBudgetForNextPoll reports whether ctx has enough remaining time before
// its deadline to sleep interval and still perform another read without
// hitting context deadline exceeded inside the polling loop.
func hasBudgetForNextPoll(ctx context.Context, interval time.Duration) bool {
	deadline, ok := ctx.Deadline()
	if !ok {
		return true
	}
	reserve := min(interval/2, 2*time.Second)
	return time.Until(deadline) > interval+reserve
}

// downConfirmedSufficient reports whether consecutive clean confirmed "down"
// observations are sufficient to accept an attached Cloud.ru port in state
// "down": either confirmedDownPolls (3) reads, or at least 2 reads when the
// call context lacks budget for another poll interval. A single "down" read
// is never sufficient, including on the final poll iteration.
func downConfirmedSufficient(ctx context.Context, count int, interval time.Duration) bool {
	return count >= confirmedDownPolls || (count >= 2 && !hasBudgetForNextPoll(ctx, interval))
}

// waitBootFIP waits for the FIP attached at creation to be confirmed bound to
// vmID (or its primary interface). If the platform left it available, it is
// attached to the primary interface and verified via bounded control reads.
func (e *Engine) waitBootFIP(ctx context.Context, fip *provision.FloatingIP, vmID, projectID string) (string, string, error) {
	strict, _ := ctx.Value(strictHeldFIPKey{}).(bool)
	pin, hasPin := ctx.Value(heldFIPPinKey{}).(heldFIPPin)
	pinnedIP := pin.ip
	wantHeldSig := pin.sig
	expectedIP := ""
	expectedFIPID := ""
	origName := ""
	knownIP := ""
	knownState := ""
	if fip != nil {
		expectedIP = fip.IPAddress
		expectedFIPID = fip.ID
		origName = fip.Name
		knownIP = trustedFIPAddress(fip, expectedFIPID)
		knownState = fip.State
	}
	t := e.timings()
	last := ""
	var observed *provision.FloatingIP
	var observedDetail *provision.VMDetail
	var observedOwned bool
	var observedPrimaryConfirmed bool
	var lastGetErr, lastDetailErr error
	var downTracker downConfirmTracker
	detachingCount := 0
	unownedActiveCount := 0
pollLoop:
	for attempt := 0; attempt < 12; attempt++ {
		f, err := e.Cloud.GetFloatingIP(ctx, expectedFIPID)
		if err != nil {
			if ctx.Err() != nil {
				return "", expectedFIPID, ctx.Err()
			}
			if strict && isAuthLookupErr(err) {
				if hasPin || clerrors.Reason(err) != clerrors.CodeAuthExpired || attempt > 0 {
					return "", expectedFIPID, err
				}
				e.refreshTokenForRetry(ctx)
			}
			lastGetErr = err
			observed = nil
			observedDetail = nil
			observedOwned = false
			observedPrimaryConfirmed = false
			downTracker.reset()
			detachingCount = 0
			unownedActiveCount = 0
		} else if f != nil {
			if !strict && expectedFIPID != "" && f.ID != expectedFIPID {
				return "", expectedFIPID, floatingip.CardContradictionErr(f, vmID)
			}
			if fipIDMismatch(f, expectedFIPID) {
				if pinnedIP != "" || wantHeldSig != "" {
					return "", expectedFIPID, ErrDeployTargetChanged
				}
				return "", expectedFIPID, fipIDMismatchError(f.ID, expectedFIPID, vmID)
			}
			if strict && pinnedIP != "" && f.IPAddress != "" && f.IPAddress != pinnedIP {
				return pinnedIP, firstNonEmpty(f.ID, expectedFIPID), ErrDeployTargetChanged
			}
			if f.Name == "" {
				f.Name = fip.Name
			}
			lastGetErr = nil
			observed = f
			observedDetail = nil
			observedOwned = false
			observedPrimaryConfirmed = false
			fip = f
			if fip.Name == "" {
				fip.Name = origName
			}
			if ip := trustedFIPAddress(f, expectedFIPID); ip != "" {
				knownIP = ip
				knownState = f.State
			} else if f.IPAddress != "" && knownIP != "" && f.IPAddress != knownIP {
				knownIP = ""
				knownState = ""
			}
			if f.OnNATGateway() || !fipOwnerRefsConsistentWithVM(f, vmID) {
				// A complete card naming a different VM and its own interface
				// can establish a foreign attachment. A reference back to an
				// interface of this VM instead contradicts that owner.
				if !f.OnNATGateway() && f.BoundVMID() != "" && f.BoundInterfaceID() != "" && isActiveFIPState(f.EffectiveState()) {
					detail, derr := e.CheckedVMDetail(ctx, vmID)
					if provision.IsVMIDMismatch(derr) {
						return "", expectedFIPID, derr
					}
					if derr == nil && detail != nil {
						binding, berr := resolveVMBoundFIP(ctx, e.Cloud, detail, vmID, nil, f)
						if berr != nil {
							return "", expectedFIPID, berr
						}
						if binding.IfaceListComplete && binding.CardBoundToOther(f, vmID) {
							return "", expectedFIPID, heldFIPUnconfirmedErr(f.ID, vmID,
								fmt.Sprintf("floating IP %q is attached to another resource, not to VM %q", f.ID, vmID),
								fmt.Sprintf("floating IP %q привязан к другому ресурсу, а не к ВМ %q", f.ID, vmID), ErrFIPBoundToOtherVM)
						}
					}
				}
				return "", expectedFIPID, fipBoundElsewhereError(fipDisplay(f), vmID)
			}
			st := f.EffectiveState()
			if strings.HasPrefix(st, "error") || st == "deleting" {
				return "", expectedFIPID, fipNotConfirmedError(f, vmID)
			}
			var primary *provision.VMInterface
			var primaryID string
			if f.Bound() || st == "in_use" || st == "active" || st == "down" {
				detail, derr := e.CheckedVMDetail(ctx, vmID)
				if provision.IsVMIDMismatch(derr) {
					return "", expectedFIPID, derr
				}
				if derr != nil {
					if ctx.Err() != nil {
						return "", expectedFIPID, ctx.Err()
					}
					if !strict {
						return "", expectedFIPID, derr
					}
					if isAuthLookupErr(derr) {
						if hasPin || clerrors.Reason(derr) != clerrors.CodeAuthExpired || attempt > 0 {
							return "", expectedFIPID, derr
						}
						e.refreshTokenForRetry(ctx)
					}
					lastDetailErr = derr
				} else {
					lastDetailErr = nil
					observedDetail = detail
					if detail != nil {
						if ierr := checkVMInterfacesFIP(detail, vmID, expectedFIPID, false); ierr != nil {
							return "", expectedFIPID, ierr
						}
						if len(detail.Interfaces) > 0 {
							primary = detail.ExplicitPrimaryInterface()
							if primary == nil || strings.TrimSpace(primary.ID) == "" {
								return "", expectedFIPID, noPrimaryInterfaceError(vmID, expectedFIPID)
							}
							primaryID = strings.TrimSpace(primary.ID)
							if fipBoundElsewhere(f, vmID, primaryID) {
								return "", expectedFIPID, fipBoundElsewhereError(fipDisplay(f), vmID)
							}
							if primary.FloatingIP != nil && !ifaceFIPConsistent(primary.FloatingIP, f) {
								observedOwned = false
							} else if fipConfirmedOnVMAllowDown(f, expectedFIPID, vmID, primaryID) {
								observedOwned = true
								observedPrimaryConfirmed = true
							}
						} else if st != "down" && f.BoundInterfaceID() == "" && fipConfirmedOnVMAllowDown(f, expectedFIPID, vmID, "") {
							observedOwned = true
						}
					} else if st != "down" && f.BoundInterfaceID() == "" && fipConfirmedOnVMAllowDown(f, expectedFIPID, vmID, "") {
						observedOwned = true
					}
				}
			}
			if fipBoundElsewhere(f, vmID, primaryID) {
				return "", expectedFIPID, fipBoundElsewhereError(fipDisplay(f), vmID)
			}
			ifaceDown := ifaceEmbeddedDown(primary)
			if lastGetErr == nil && lastDetailErr == nil && observedOwned && isActiveFIPState(st) && !ifaceDown {
				ip, rerr := resolveConfirmedFIPAddress(f, observedDetail, vmID, expectedFIPID, expectedIP, false)
				if rerr != nil {
					return "", expectedFIPID, rerr
				}
				return ip, expectedFIPID, nil
			}
			switch {
			case st == "detaching":
				detachingCount++
				downTracker.reset()
				unownedActiveCount = 0
				if detachingCount >= maxDetachingPolls || !hasBudgetForNextPoll(ctx, t.FIPPollInterval) {
					return "", expectedFIPID, fipNotConfirmedError(observed, vmID)
				}
			case lastGetErr == nil && lastDetailErr == nil && observedOwned && observedPrimaryConfirmed && (st == "down" || (isActiveFIPState(st) && ifaceDown)):
				detachingCount = 0
				unownedActiveCount = 0
				ip, rerr := resolveConfirmedFIPAddress(f, observedDetail, vmID, expectedFIPID, expectedIP, false)
				if rerr == nil && ip != "" {
					key := fipObservationKey{
						vmID:          vmID,
						primaryID:     primaryID,
						fipID:         canonicalFIPID(expectedFIPID),
						ip:            ip,
						fipState:      st,
						embeddedState: embeddedFIPState(primary),
					}
					if downTracker.observe(ctx, key, t.FIPPollInterval) {
						if flag, ok := ctx.Value(acceptedDownKey{}).(*bool); ok && flag != nil {
							*flag = true
						}
						return ip, expectedFIPID, nil
					}
				} else {
					downTracker.reset()
				}
			case lastGetErr == nil && lastDetailErr == nil && !observedOwned && (st == "in_use" || st == "active" || st == "down"):
				unownedActiveCount++
				downTracker.reset()
				detachingCount = 0
				if unownedActiveCount >= maxUnownedActivePolls || !hasBudgetForNextPoll(ctx, t.FIPPollInterval) {
					break pollLoop
				}
			default:
				downTracker.reset()
				detachingCount = 0
				unownedActiveCount = 0
			}
		} else {
			observed = nil
			observedDetail = nil
			observedOwned = false
			observedPrimaryConfirmed = false
			downTracker.reset()
			detachingCount = 0
			unownedActiveCount = 0
		}
		if fip != nil && fip.State != last {
			last = fip.State
			e.Printer.Step(0, 0, i18n.Tf("Floating IP %s: %s, waiting until it is attached to the VM…", "Floating IP %s: %s, жду, пока он привяжется к ВМ…", fip.IPAddress, strconv.Quote(fip.State)))
		}
		if attempt == 11 {
			break
		}
		select {
		case <-ctx.Done():
			return "", expectedFIPID, ctx.Err()
		case <-time.After(t.FIPPollInterval):
		}
	}
	if observed == nil && strict {
		if lastGetErr != nil {
			return "", expectedFIPID, clerrors.Wrap(clerrors.CodeAPIError,
				i18n.Tf("could not verify floating IP %s attachment to VM %s",
					"не удалось проверить привязку floating IP %s к ВМ %s", quoteCloud(expectedFIPID), vmDisplay(vmID)),
				"", lastGetErr)
		}
		return "", expectedFIPID, fipNotConfirmedError(fip, vmID)
	}
	if observed != nil && !observed.Available() {
		if strict {
			cause := lastDetailErr
			if cause == nil {
				cause = lastGetErr
			}
			if cause != nil {
				return "", expectedFIPID, clerrors.Wrap(clerrors.CodeAPIError,
					i18n.Tf("floating IP %s (state %s) is not confirmed attached to VM %s",
						"привязка floating IP %s (состояние %s) к ВМ %s не подтверждена",
						fipDisplay(observed), quoteCloud(observed.EffectiveState()), vmDisplay(vmID)),
					"", cause)
			}
			return "", expectedFIPID, fipNotConfirmedError(observed, vmID)
		}
	}
	// Not attached at creation: bind it to the primary interface.
	if strict && wantHeldSig != "" && strings.Contains(wantHeldSig, `|bind="vm"`) {
		return fip.IPAddress, fip.ID, ErrDeployTargetChanged
	}
	target := *fip
	target.ID = expectedFIPID
	if target.Name == "" {
		target.Name = origName
	}
	if target.IPAddress == "" && knownIP != "" {
		target.IPAddress = knownIP
		if target.State == "" {
			target.State = knownState
		}
	}
	return e.attachToPrimary(ctx, &target, vmID, projectID)
}

// fipConfirmedOnVM reports whether f is confirmed attached to vmID (or its
// interface ifaceID) in an explicit active/in_use state with matching FIP ID
// and mutually consistent structured VM and interface identifiers.
func fipConfirmedOnVM(f *provision.FloatingIP, expectedFIPID, vmID, ifaceID string) bool {
	if f == nil {
		return false
	}
	return f.ConfirmedOnVM(expectedFIPID, vmID, ifaceID)
}

func fipIDMismatch(f *provision.FloatingIP, expectedFIPID string) bool {
	return f != nil && strings.TrimSpace(expectedFIPID) != "" && strings.TrimSpace(f.ID) != "" && !provision.SameFloatingIPID(f.ID, expectedFIPID)
}

func fipIDMismatchError(gotID, wantID, vmID string) error {
	return clerrors.New(clerrors.CodeAPIError,
		i18n.Tf("floating IP response returned ID %s instead of %s for VM %s",
			"ответ облака по floating IP вернул ID %s вместо %s для ВМ %s",
			quoteCloud(gotID), quoteCloud(wantID), vmDisplay(vmID)),
		"")
}

func fipBoundElsewhere(f *provision.FloatingIP, vmID, ifaceID string) bool {
	if f == nil {
		return false
	}
	return f.BoundElsewhere(vmID, ifaceID)
}

// trustedFIPAddress returns f.IPAddress only when f has confirmed resource
// identity (non-empty ID matching expectedID and non-empty State) and a valid IP.
func trustedFIPAddress(f *provision.FloatingIP, expectedID string) string {
	if f == nil || !f.HasResourceIdentity(expectedID) {
		return ""
	}
	ip, ok := provision.ConfirmedIPAddress(f.IPAddress)
	if !ok {
		return ""
	}
	return ip
}

// trustedAttachExpectedIP returns the previously known IP to cross-check
// against the VM's primary interface when AttachFloatingIP or control GET
// omits IPAddress. It is never used as a standalone success fallback: it only
// constrains confirmFIPAddressOnVM, and clears the expectation when PUT
// returns an IP that disagrees with the previously known IP.
func trustedAttachExpectedIP(known, attached *provision.FloatingIP) string {
	if known == nil {
		return ""
	}
	knownIP := trustedFIPAddress(known, known.ID)
	attachedRawIP := ""
	if attached != nil {
		attachedRawIP = strings.TrimSpace(attached.IPAddress)
	}
	if attached != nil && attached.HasResourceIdentity(known.ID) {
		if attachedRawIP != "" && knownIP != "" && attachedRawIP != knownIP {
			return ""
		}
		return firstNonEmpty(attachedRawIP, knownIP)
	}
	if attachedRawIP != "" && knownIP != "" && attachedRawIP != knownIP {
		return ""
	}
	return knownIP
}

func vmDisplay(vmID string) string {
	if isUUID(vmID) {
		return vmID
	}
	return quoteCloud(vmID)
}

func fipBoundElsewhereError(label, vmID string) error {
	return clerrors.New(clerrors.CodeAPIError,
		i18n.Tf("floating IP %s is bound to another resource, not VM %s",
			"floating IP %s привязан к другому ресурсу, а не к ВМ %s", label, vmDisplay(vmID)),
		"")
}

func checkVMInterfacesFIP(detail *provision.VMDetail, vmID, expectedFIPID string, fallbackToFirst bool) error {
	if detail == nil || len(detail.Interfaces) == 0 {
		return nil
	}
	if conflict := detail.ConflictingFloatingIPInterface(); conflict != nil {
		return clerrors.New(clerrors.CodeAPIError,
			i18n.Tf("VM %[1]s interface %[2]s reports conflicting floating IP IDs %[3]s and %[4]s",
				"интерфейс %[2]s ВМ %[1]s содержит противоречивые ID floating IP %[3]s и %[4]s",
				vmDisplay(vmID), quoteCloud(conflict.InterfaceID), quoteCloud(conflict.FlatID), quoteCloud(conflict.NestedID)),
			"")
	}
	if strings.TrimSpace(expectedFIPID) != "" {
		if misIfaceID, gotID, missingID := detail.PrimaryFloatingIPMismatch(expectedFIPID, fallbackToFirst); missingID {
			return clerrors.New(clerrors.CodeAPIError,
				i18n.Tf("floating IP on VM %[1]s interface %[2]s has no ID",
					"у floating IP на интерфейсе %[2]s ВМ %[1]s отсутствует ID",
					vmDisplay(vmID), quoteCloud(misIfaceID)),
				"")
		} else if gotID != "" {
			return clerrors.New(clerrors.CodeAPIError,
				i18n.Tf("VM %[1]s interface %[2]s has floating IP %[3]s instead of expected %[4]s",
					"на интерфейсе %[2]s ВМ %[1]s обнаружен floating IP %[3]s вместо ожидаемого %[4]s",
					vmDisplay(vmID), quoteCloud(misIfaceID), quoteCloud(gotID), quoteCloud(expectedFIPID)),
				"")
		}
	}
	return nil
}

// VerifyDeployFloatingIP checks an existing deployment VM's interface card
// and recorded floating IP before TCP 22 probing or SSH connection when
// rec.VMIP is already recorded. When rec.FloatingIPID is set, it requires a
// confirmed active/in_use floating IP bound to the VM and present on its
// primary interface (waiting through creating/attaching within the settle poll
// budget, cancellation, and D69 bound). Otherwise it stops with API_ERROR and
// status=partial without reserving another address or mutating state.
func (e *Engine) VerifyDeployFloatingIP(ctx context.Context, rec *state.DeploymentRecord) error {
	return e.verifyExistingVMFloatingIP(ctx, rec, true)
}

var verifyFIPTimeout = PreviewLookupTimeout

func (e *Engine) verifyExistingVMFloatingIP(ctx context.Context, rec *state.DeploymentRecord, needAuth bool) error {
	if rec == nil || rec.VMID == "" {
		return nil
	}
	expectedFIPID := strings.TrimSpace(rec.FloatingIPID)
	wantIP := rec.ExpectedPublicIP()
	if wantIP != "" {
		validWant, ok := provision.ConfirmedIPAddress(wantIP)
		if !ok {
			return e.deployNoPublicIPError(rec.VMID, expectedFIPID, fipAddressUnconfirmedErr(expectedFIPID, rec.VMID,
				fmt.Sprintf("recorded public IP %q for VM %q is invalid", wantIP, rec.VMID),
				fmt.Sprintf("записанный публичный IP %q для ВМ %q некорректен", wantIP, rec.VMID), nil))
		}
		wantIP = validWant
	}
	if e.Cloud == nil {
		return nil
	}
	if wantIP == "" && expectedFIPID == "" && !rec.FloatingIPUnconfirmed {
		return nil
	}
	strictRecord := expectedFIPID != "" || rec.FloatingIPUnconfirmed || rec.SSHHostKeyFingerprint == ""
	vctx := ctx
	if needAuth {
		deadline := time.Now().Add(verifyFIPTimeout)
		if !e.until.IsZero() && e.until.Before(deadline) {
			deadline = e.until
		}
		var cancel context.CancelFunc
		vctx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
		if e.Auth != nil {
			tok, err := e.Auth.Token(vctx)
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if vctx.Err() != nil && e.past() {
					return &InProgress{Phase: "vm", Detail: "floating_ip"}
				}
				if strictRecord {
					return e.deployNoPublicIPError(rec.VMID, expectedFIPID, err)
				}
				return nil
			}
			e.Cloud.SetToken(tok.Value)
		}
	}
	if expectedFIPID == "" {
		detail, err := e.CheckedVMDetail(vctx, rec.VMID)
		if provision.IsVMIDMismatch(err) {
			return err
		}
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if vctx.Err() != nil && e.past() {
				return &InProgress{Phase: "vm", Detail: "floating_ip"}
			}
			if strictRecord {
				return e.deployNoPublicIPError(rec.VMID, "", err)
			}
			return nil
		}
		if wantIP == "" {
			if detail == nil {
				return e.deployNoPublicIPError(rec.VMID, "", fipAddressUnconfirmedErr("", rec.VMID,
					fmt.Sprintf("could not confirm VM %q network interfaces before floating IP recovery", rec.VMID),
					fmt.Sprintf("не удалось подтвердить сетевые интерфейсы ВМ %q перед восстановлением floating IP", rec.VMID), nil))
			}
			if len(detail.Interfaces) == 0 {
				return nil
			}
			if ierr := checkVMInterfacesFIP(detail, rec.VMID, "", false); ierr != nil {
				return e.deployNoPublicIPError(rec.VMID, "", ierr)
			}
			if detail.PrimaryInterfaceCount() > 1 {
				return e.deployNoPublicIPError(rec.VMID, "", noPrimaryInterfaceError(rec.VMID, ""))
			}
			primary := detail.ExplicitPrimaryInterface()
			if primary == nil || strings.TrimSpace(primary.ID) == "" {
				if anyInterfacePending(detail.Interfaces) {
					return nil
				}
				return e.deployNoPublicIPError(rec.VMID, "", noPrimaryInterfaceError(rec.VMID, ""))
			}
			if resolvedID := primary.ResolvedFloatingIPID(); resolvedID != "" {
				rec.FloatingIPID = resolvedID
				expectedFIPID = resolvedID
			} else if primary.FloatingIP != nil {
				if isActiveFIPState(strings.TrimSpace(primary.FloatingIP.State)) {
					if _, ok := provision.ConfirmedIPAddress(primary.FloatingIP.IPAddress); ok {
						return nil
					}
				}
				return e.deployNoPublicIPError(rec.VMID, "", fipAddressUnconfirmedErr("", rec.VMID,
					fmt.Sprintf("VM %q primary interface reports an unidentified floating IP", rec.VMID),
					fmt.Sprintf("основной интерфейс ВМ %q сообщает неидентифицированный floating IP", rec.VMID), nil))
			} else {
				return nil
			}
		} else {
			if !strictRecord {
				if detail == nil || len(detail.Interfaces) == 0 {
					return nil
				}
				if ierr := checkVMInterfacesFIP(detail, rec.VMID, "", true); ierr != nil {
					return e.deployNoPublicIPError(rec.VMID, "", ierr)
				}
				primary := detail.ExplicitPrimaryInterface()
				if primary == nil {
					return e.deployNoPublicIPError(rec.VMID, "", noPrimaryInterfaceError(rec.VMID, ""))
				}
				if primary.FloatingIP == nil && strings.TrimSpace(primary.FloatingIPID) == "" {
					return nil
				}
			}
			resolvedID, verr := e.verifyVMIPOnDetail(vctx, detail, rec.VMID, wantIP)
			if resolvedID != "" && rec.FloatingIPID == "" && !rec.FloatingIPExternal {
				rec.FloatingIPID = resolvedID
			}
			if verr != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if vctx.Err() != nil && e.past() {
					return &InProgress{Phase: "vm", Detail: "floating_ip"}
				}
				return e.deployNoPublicIPError(rec.VMID, firstNonEmpty(rec.FloatingIPID, resolvedID), verr)
			}
			return nil
		}
	}

	t := e.timings()
	maxPolls := t.settlePolls()
	lastPendingState := ""
	var downTracker downConfirmTracker
	var fipRefused, vmRefused refusals
	checkContext := func(pendingState string) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if vctx.Err() != nil && e.past() {
			return &InProgress{Phase: "vm", Detail: firstNonEmpty(pendingState, "floating_ip")}
		}
		return nil
	}
	retryRefused := func(r *refusals, err error, pendingState string) (bool, error) {
		if !refusedToken(err) || r.keyRefused(err) {
			return false, nil
		}
		if cerr := checkContext(pendingState); cerr != nil {
			return false, cerr
		}
		if vctx.Err() != nil {
			return false, e.deployNoPublicIPError(rec.VMID, expectedFIPID, vctx.Err())
		}
		if e.Auth != nil {
			tok, terr := e.Auth.Token(vctx)
			if terr != nil {
				if cerr := checkContext(pendingState); cerr != nil {
					return false, cerr
				}
				return false, e.deployNoPublicIPError(rec.VMID, expectedFIPID, terr)
			}
			e.Cloud.SetToken(tok.Value)
		}
		return true, nil
	}

	for poll := 0; ; poll++ {
		if cerr := checkContext(lastPendingState); cerr != nil {
			return cerr
		}
		if vctx.Err() != nil {
			return e.deployNoPublicIPError(rec.VMID, expectedFIPID, vctx.Err())
		}
		fip, ferr := e.Cloud.GetFloatingIP(vctx, expectedFIPID)
		if ferr != nil {
			if cerr := checkContext(lastPendingState); cerr != nil {
				return cerr
			}
			retry, rerr := retryRefused(&fipRefused, ferr, lastPendingState)
			if rerr != nil {
				return rerr
			}
			if retry {
				downTracker.reset()
				poll--
				continue
			}
			return e.deployNoPublicIPError(rec.VMID, expectedFIPID, ferr)
		}
		fipRefused.keyRefused(nil)
		if fip == nil {
			ierr := clerrors.New(clerrors.CodeAPIError,
				i18n.Tf("floating IP %s attachment to VM %s was not confirmed",
					"привязка floating IP %s к ВМ %s не подтверждена",
					quoteCloud(expectedFIPID), vmDisplay(rec.VMID)),
				"")
			return e.deployNoPublicIPError(rec.VMID, expectedFIPID, ierr)
		}
		if fipIDMismatch(fip, expectedFIPID) {
			return e.deployNoPublicIPError(rec.VMID, expectedFIPID, fipIDMismatchError(fip.ID, expectedFIPID, rec.VMID))
		}

		detail, derr := e.Cloud.GetVMDetail(vctx, rec.VMID)
		if derr != nil {
			if cerr := checkContext(firstNonEmpty(fip.State, lastPendingState)); cerr != nil {
				return cerr
			}
			retry, rerr := retryRefused(&vmRefused, derr, firstNonEmpty(fip.State, lastPendingState))
			if rerr != nil {
				return rerr
			}
			if retry {
				downTracker.reset()
				poll--
				continue
			}
			return e.deployNoPublicIPError(rec.VMID, expectedFIPID, derr)
		}
		vmRefused.keyRefused(nil)
		if err := floatingip.ValidateVMDetail(detail, rec.VMID); err != nil {
			return e.deployNoPublicIPError(rec.VMID, expectedFIPID, err)
		}
		var primary *provision.VMInterface
		var primaryID string
		if detail != nil && len(detail.Interfaces) > 0 {
			if ierr := checkVMInterfacesFIP(detail, rec.VMID, expectedFIPID, true); ierr != nil {
				return e.deployNoPublicIPError(rec.VMID, expectedFIPID, ierr)
			}
			primary = detail.ExplicitPrimaryInterface()
			if primary != nil {
				primaryID = primary.ID
				if primary.FloatingIP != nil && wantIP != "" {
					if ifaceIP := strings.TrimSpace(primary.FloatingIP.IPAddress); ifaceIP != "" && ifaceIP != wantIP {
						ierr := clerrors.New(clerrors.CodeAPIError,
							i18n.Tf("VM %[1]s interface %[2]s reports public IP %[3]s instead of recorded %[4]s",
								"интерфейс %[2]s ВМ %[1]s сообщает публичный IP %[3]s вместо записанного %[4]s",
								vmDisplay(rec.VMID), quoteCloud(primary.ID), quoteCloud(ifaceIP), quoteCloud(wantIP)),
							"")
						return e.deployNoPublicIPError(rec.VMID, expectedFIPID, ierr)
					}
				}
			}
		}
		if !fipOwnerRefsConsistentWithVM(fip, rec.VMID) || fipBoundElsewhere(fip, rec.VMID, primaryID) {
			return e.deployNoPublicIPError(rec.VMID, expectedFIPID, fipBoundElsewhereError(fipDisplay(fip), rec.VMID))
		}
		if wantIP == "" && fip.Available() && !fip.Bound() {
			// An available recorded FIP with no recorded VMIP and no interface
			// conflict will be attached by recoverFloatingIP after consent.
			if primary != nil && primary.FloatingIP != nil {
				ierr := clerrors.New(clerrors.CodeAPIError,
					i18n.Tf("floating IP %[1]s is available while VM %[2]s interface %[3]s still reports a floating IP",
						"floating IP %[1]s свободен, но интерфейс %[3]s ВМ %[2]s всё ещё сообщает floating IP",
						fipDisplay(fip), vmDisplay(rec.VMID), quoteCloud(primary.ID)),
					"")
				return e.deployNoPublicIPError(rec.VMID, expectedFIPID, ierr)
			}
			return nil
		}

		pendingState := ""
		fipState := fip.EffectiveState()
		ifaceDown := ifaceEmbeddedDown(primary)
		isDown := fipState == "down" || (isActiveFIPState(fipState) && ifaceDown)
		if fipState == "creating" || fipState == "attaching" {
			downTracker.reset()
			pendingState = fipState
		} else if primary != nil && primary.FloatingIP != nil && (primary.FloatingIP.State == "creating" || primary.FloatingIP.State == "attaching") {
			downTracker.reset()
			pendingState = primary.FloatingIP.State
		} else if isDown && primary != nil && strings.TrimSpace(primary.ID) != "" && fipConfirmedOnVMAllowDown(fip, expectedFIPID, rec.VMID, primary.ID) && (primary.FloatingIP == nil || ifaceFIPConsistent(primary.FloatingIP, fip)) {
			gotIP, rerr := resolveConfirmedFIPAddress(fip, detail, rec.VMID, expectedFIPID, wantIP, wantIP != "")
			if rerr == nil && gotIP != "" {
				key := fipObservationKey{
					vmID:          rec.VMID,
					primaryID:     strings.TrimSpace(primary.ID),
					fipID:         canonicalFIPID(expectedFIPID),
					ip:            gotIP,
					fipState:      fipState,
					embeddedState: embeddedFIPState(primary),
				}
				if !downTracker.observe(vctx, key, t.FIPPollInterval) {
					pendingState = "down"
				}
			} else {
				downTracker.reset()
				if rawFIP := strings.TrimSpace(fip.IPAddress); rawFIP != "" {
					if _, ok := provision.ConfirmedIPAddress(rawFIP); !ok {
						return e.deployNoPublicIPError(rec.VMID, expectedFIPID, rerr)
					}
					if wantIP != "" && rawFIP != wantIP {
						ierr := clerrors.New(clerrors.CodeAPIError,
							i18n.Tf("floating IP %[1]s reports public IP %[2]s instead of recorded %[3]s for VM %[4]s",
								"floating IP %[1]s сообщает публичный IP %[2]s вместо записанного %[3]s для ВМ %[4]s",
								quoteCloud(expectedFIPID), quoteCloud(rawFIP), quoteCloud(wantIP), vmDisplay(rec.VMID)),
							"")
						return e.deployNoPublicIPError(rec.VMID, expectedFIPID, ierr)
					}
				}
				pendingState = "down"
			}
		} else {
			downTracker.reset()
		}
		if pendingState != "" {
			if poll < maxPolls {
				if pendingState != lastPendingState {
					lastPendingState = pendingState
					e.Printer.Step(0, 0, i18n.Tf("Floating IP %s: %s, waiting until it is attached to the VM…",
						"Floating IP %s: %s, жду, пока он привяжется к ВМ…", fipDisplay(fip), strconv.Quote(pendingState)))
				}
				select {
				case <-vctx.Done():
					if cerr := checkContext(pendingState); cerr != nil {
						return cerr
					}
					ierr := clerrors.New(clerrors.CodeAPIError,
						i18n.Tf("floating IP %s is still %s and not confirmed attached to VM %s",
							"floating IP %s ещё в состоянии %s и привязка к ВМ %s не подтверждена",
							fipDisplay(fip), quoteCloud(pendingState), vmDisplay(rec.VMID)),
						"")
					return e.deployNoPublicIPError(rec.VMID, expectedFIPID, ierr)
				case <-time.After(t.FIPPollInterval):
					continue
				}
			}
			ierr := clerrors.New(clerrors.CodeAPIError,
				i18n.Tf("floating IP %s is still %s and not confirmed attached to VM %s",
					"floating IP %s ещё в состоянии %s и привязка к ВМ %s не подтверждена",
					fipDisplay(fip), quoteCloud(pendingState), vmDisplay(rec.VMID)),
				"")
			return e.deployNoPublicIPError(rec.VMID, expectedFIPID, ierr)
		}

		if detail == nil || len(detail.Interfaces) == 0 {
			ierr := clerrors.New(clerrors.CodeAPIError,
				i18n.Tf("VM %s has no network interfaces to confirm floating IP %s",
					"у ВМ %s отсутствуют сетевые интерфейсы для подтверждения floating IP %s",
					vmDisplay(rec.VMID), quoteCloud(expectedFIPID)),
				"")
			return e.deployNoPublicIPError(rec.VMID, expectedFIPID, ierr)
		}
		if primary == nil || strings.TrimSpace(primary.ID) == "" {
			ierr := clerrors.New(clerrors.CodeAPIError,
				i18n.Tf("VM %s has no confirmed primary interface to verify floating IP %s",
					"у ВМ %s нет подтверждённого основного интерфейса для проверки floating IP %s",
					vmDisplay(rec.VMID), quoteCloud(expectedFIPID)),
				"")
			return e.deployNoPublicIPError(rec.VMID, expectedFIPID, ierr)
		}
		if primary.FloatingIP != nil && strings.TrimSpace(primary.FloatingIP.State) != "" && !isConfirmedFIPState(primary.FloatingIP.State) {
			ierr := clerrors.New(clerrors.CodeAPIError,
				i18n.Tf("floating IP %[1]s on VM %[2]s interface %[3]s is in state %[4]s",
					"floating IP %[1]s на интерфейсе %[3]s ВМ %[2]s находится в состоянии %[4]s",
					quoteCloud(expectedFIPID), vmDisplay(rec.VMID), quoteCloud(primary.ID), quoteCloud(primary.FloatingIP.State)),
				"")
			return e.deployNoPublicIPError(rec.VMID, expectedFIPID, ierr)
		}
		if !fipConfirmedOnVMAllowDown(fip, expectedFIPID, rec.VMID, primary.ID) {
			ierr := clerrors.New(clerrors.CodeAPIError,
				i18n.Tf("floating IP %s attachment to VM %s was not confirmed (state %s)",
					"привязка floating IP %s к ВМ %s не подтверждена (состояние %s)",
					fipDisplay(fip), vmDisplay(rec.VMID), quoteCloud(fip.State)),
				"")
			return e.deployNoPublicIPError(rec.VMID, expectedFIPID, ierr)
		}
		rawFIP := strings.TrimSpace(fip.IPAddress)
		if wantIP != "" && rawFIP != "" && rawFIP != wantIP {
			ierr := clerrors.New(clerrors.CodeAPIError,
				i18n.Tf("floating IP %[1]s reports public IP %[2]s instead of recorded %[3]s for VM %[4]s",
					"floating IP %[1]s сообщает публичный IP %[2]s вместо записанного %[3]s для ВМ %[4]s",
					quoteCloud(expectedFIPID), quoteCloud(rawFIP), quoteCloud(wantIP), vmDisplay(rec.VMID)),
				"")
			return e.deployNoPublicIPError(rec.VMID, expectedFIPID, ierr)
		}
		gotIP, rerr := resolveConfirmedFIPAddress(fip, detail, rec.VMID, expectedFIPID, wantIP, wantIP != "")
		if rerr != nil {
			return e.deployNoPublicIPError(rec.VMID, expectedFIPID, rerr)
		}
		if primary.FloatingIP != nil {
			if ifaceIP := strings.TrimSpace(primary.FloatingIP.IPAddress); ifaceIP != "" && gotIP != "" && ifaceIP != gotIP {
				ierr := clerrors.New(clerrors.CodeAPIError,
					i18n.Tf("VM %[1]s interface %[2]s reports public IP %[3]s instead of floating IP %[4]s",
						"интерфейс %[2]s ВМ %[1]s сообщает публичный IP %[3]s вместо адреса floating IP %[4]s",
						vmDisplay(rec.VMID), quoteCloud(primary.ID), quoteCloud(ifaceIP), quoteCloud(gotIP)),
					"")
				return e.deployNoPublicIPError(rec.VMID, expectedFIPID, ierr)
			}
		}
		if cerr := checkContext(lastPendingState); cerr != nil {
			return cerr
		}
		if vctx.Err() != nil {
			return e.deployNoPublicIPError(rec.VMID, expectedFIPID, vctx.Err())
		}
		if isDown {
			if flag, ok := ctx.Value(acceptedDownKey{}).(*bool); ok && flag != nil {
				*flag = true
			}
		}
		return nil
	}
}

func noPrimaryInterfaceError(vmID, expectedFIPID string) error {
	if strings.TrimSpace(expectedFIPID) != "" {
		return clerrors.New(clerrors.CodeAPIError,
			i18n.Tf("VM %s has no confirmed primary interface to verify floating IP %s",
				"у ВМ %s нет подтверждённого основного интерфейса для проверки floating IP %s",
				vmDisplay(vmID), quoteCloud(expectedFIPID)),
			"")
	}
	return clerrors.New(clerrors.CodeAPIError,
		i18n.Tf("VM %s has no confirmed primary interface",
			"у ВМ %s нет подтверждённого основного интерфейса",
			vmDisplay(vmID)),
		"")
}

func anyInterfacePending(ifaces []provision.VMInterface) bool {
	for i := range ifaces {
		switch ifaces[i].State {
		case "creating", "updating", "attaching":
			return true
		}
	}
	return false
}

func fipDisplay(fip *provision.FloatingIP) string {
	if fip == nil {
		return ""
	}
	if fip.IPAddress != "" {
		return fip.IPAddress
	}
	return quoteCloud(fip.ID)
}

// confirmAttachedFIP performs a bounded number of control reads after a PUT
// response (or failed/empty PUT) to verify that the floating IP is actually
// bound to vmID (or its primary interface ifaceID) with a usable IP address,
// passing any top-level or embedded "down" observation through downConfirmTracker.
func (e *Engine) confirmAttachedFIP(ctx context.Context, fipID, label, vmID, ifaceID, expectedIP string, initial *provision.FloatingIP, stopOnAvailable bool) (string, string, error) {
	const maxConfirmReads = 3
	t := e.timings()
	var downTracker downConfirmTracker
	var lastErr error
	lastState := ""

	checkObs := func(cur *provision.FloatingIP) (ip string, done bool, err error) {
		if cur == nil {
			downTracker.reset()
			return "", false, nil
		}
		if fipIDMismatch(cur, fipID) {
			return "", true, fipIDMismatchError(cur.ID, fipID, vmID)
		}
		if !fipOwnerRefsConsistentWithVM(cur, vmID) || fipBoundElsewhere(cur, vmID, ifaceID) {
			return "", true, fipBoundElsewhereError(label, vmID)
		}
		st := cur.EffectiveState()
		if strings.HasPrefix(st, "error") || st == "deleting" {
			return "", true, fipNotConfirmedError(cur, vmID)
		}
		if stopOnAvailable && cur.Available() {
			return "", true, fipNotConfirmedError(cur, vmID)
		}
		if fipConfirmedOnVMAllowDown(cur, fipID, vmID, ifaceID) {
			detail, derr := e.CheckedVMDetail(ctx, vmID)
			if provision.IsVMIDMismatch(derr) {
				return "", true, derr
			}
			if derr != nil {
				if ctx.Err() != nil {
					return "", true, ctx.Err()
				}
				lastErr = derr
				downTracker.reset()
				return "", false, nil
			}
			var primary *provision.VMInterface
			detailOK := true
			if detail != nil {
				if ierr := checkVMInterfacesFIP(detail, vmID, fipID, false); ierr != nil {
					return "", true, ierr
				}
				if len(detail.Interfaces) > 0 {
					if detail.PrimaryInterfaceCount() > 1 {
						return "", true, noPrimaryInterfaceError(vmID, fipID)
					}
					primary = detail.ExplicitPrimaryInterface()
					if primary == nil || strings.TrimSpace(primary.ID) == "" {
						return "", true, noPrimaryInterfaceError(vmID, fipID)
					}
					if fipBoundElsewhere(cur, vmID, primary.ID) {
						return "", true, fipBoundElsewhereError(label, vmID)
					}
					if primary.FloatingIP != nil && !ifaceFIPConsistent(primary.FloatingIP, cur) {
						detailOK = false
					}
				}
			}
			ifaceDown := ifaceEmbeddedDown(primary)
			if detailOK {
				resolved, rerr := resolveConfirmedFIPAddress(cur, detail, vmID, fipID, expectedIP, false)
				if rerr == nil && resolved != "" {
					if isActiveFIPState(st) && !ifaceDown {
						return resolved, true, nil
					}
					primaryID := ""
					if primary != nil {
						primaryID = strings.TrimSpace(primary.ID)
					}
					if (st == "down" || ifaceDown) && primaryID != "" && primaryID == ifaceID {
						key := fipObservationKey{
							vmID:          vmID,
							primaryID:     primaryID,
							fipID:         canonicalFIPID(fipID),
							ip:            resolved,
							fipState:      st,
							embeddedState: embeddedFIPState(primary),
						}
						if downTracker.observe(ctx, key, t.FIPPollInterval) {
							if flag, ok := ctx.Value(acceptedDownKey{}).(*bool); ok && flag != nil {
								*flag = true
							}
							return resolved, true, nil
						}
						return "", false, nil
					}
				}
			}
			downTracker.reset()
		} else {
			downTracker.reset()
		}
		if cur.State != lastState {
			lastState = cur.State
			e.Printer.Step(0, 0, i18n.Tf("Checking floating IP %s attachment (state %s)…", "Проверяю привязку floating IP %s (состояние %s)…", label, strconv.Quote(cur.State)))
		}
		return "", false, nil
	}

	if initial != nil {
		if ip, done, err := checkObs(initial); done {
			return ip, fipID, err
		}
	}
	for attempt := 0; attempt < maxConfirmReads; attempt++ {
		if ctx.Err() != nil {
			return "", fipID, ctx.Err()
		}
		cur, gerr := e.Cloud.GetFloatingIP(ctx, fipID)
		if gerr != nil {
			if ctx.Err() != nil {
				return "", fipID, ctx.Err()
			}
			lastErr = gerr
			downTracker.reset()
			continue
		}
		if ip, done, err := checkObs(cur); done {
			return ip, fipID, err
		}
	}
	if ctx.Err() != nil {
		return "", fipID, ctx.Err()
	}
	if lastErr != nil {
		return "", fipID, clerrors.Wrap(clerrors.CodeAPIError,
			i18n.Tf("could not confirm floating IP %s attachment to VM %s",
				"не удалось подтвердить привязку floating IP %s к ВМ %s", label, vmDisplay(vmID)),
			"", lastErr)
	}
	return "", fipID, clerrors.New(clerrors.CodeAPIError,
		i18n.Tf("floating IP %s attachment to VM %s was not confirmed",
			"привязка floating IP %s к ВМ %s не подтверждена", label, vmDisplay(vmID)),
		"")
}

// attachToPrimary binds the floating IP fip to the VM's primary interface.
func (e *Engine) attachToPrimary(ctx context.Context, fip *provision.FloatingIP, vmID, projectID string) (string, string, error) {
	label := fipDisplay(fip)
	e.Printer.StepDone(i18n.Tf("Attaching floating IP %s...", "Привязка floating IP %s...", label))
	detail, err := e.Cloud.GetVMDetail(ctx, vmID)
	if err != nil {
		if ctx.Err() != nil {
			return "", fip.ID, ctx.Err()
		}
		return "", fip.ID, clerrors.Wrap(clerrors.CodeAPIError,
			i18n.Tf("attach floating IP %s: %v", "привязка floating IP %s: %v", label, err),
			"", err)
	}
	if err := floatingip.ValidateVMDetail(detail, vmID); err != nil {
		return fip.IPAddress, fip.ID, err
	}
	if detail == nil {
		return "", fip.ID, clerrors.New(clerrors.CodeAPIError,
			i18n.Tf("attach floating IP %s: unexpected VM detail for %s",
				"привязка floating IP %s: неожиданная карточка ВМ %s", label, vmDisplay(vmID)),
			"")
	}
	if ierr := checkVMInterfacesFIP(detail, vmID, fip.ID, false); ierr != nil {
		return "", fip.ID, ierr
	}
	if iface := detail.ExplicitPrimaryInterface(); iface != nil && strings.TrimSpace(iface.ID) != "" {
		// The API rejects an empty name (minLength 1): keep the FIP's own.
		name := fip.Name
		if name == "" {
			name = provision.FitName("fip-"+vmID, "")
		}
		if pin, ok := ctx.Value(heldFIPPinKey{}).(heldFIPPin); ok {
			if strings.Contains(pin.sig, `|bind="vm"`) || (pin.ip != "" && fip.IPAddress != "" && pin.ip != fip.IPAddress) {
				return "", fip.ID, ErrDeployTargetChanged
			}
			if pin.beforeAttach != nil {
				if err := pin.beforeAttach(); err != nil {
					return "", fip.ID, err
				}
			}
		}
		attached, err := e.Cloud.AttachFloatingIP(ctx, fip.ID, projectID, iface.ID, name)
		if err != nil {
			// After a failed PUT (e.g. 500 or timeout), verify whether the
			// cloud actually bound this address to the target VM.
			if ctx.Err() == nil {
				if ip, id, cerr := e.confirmAttachedFIP(ctx, fip.ID, label, vmID, iface.ID, trustedFIPAddress(fip, fip.ID), nil, true); cerr == nil && ip != "" {
					return ip, id, nil
				}
			}
			if ctx.Err() != nil {
				return "", fip.ID, ctx.Err()
			}
			return "", fip.ID, clerrors.Wrap(clerrors.CodeAPIError,
				i18n.Tf("attach floating IP %s: %v", "привязка floating IP %s: %v", label, err),
				"", err)
		}
		if fipIDMismatch(attached, fip.ID) {
			return "", fip.ID, fipIDMismatchError(attached.ID, fip.ID, vmID)
		}
		if attached != nil && (!fipOwnerRefsConsistentWithVM(attached, vmID) || fipBoundElsewhere(attached, vmID, iface.ID)) {
			return "", fip.ID, fipBoundElsewhereError(label, vmID)
		}
		expectedIP := trustedAttachExpectedIP(fip, attached)
		return e.confirmAttachedFIP(ctx, fip.ID, label, vmID, iface.ID, expectedIP, attached, false)
	}
	return "", fip.ID, noPrimaryInterfaceError(vmID, fip.ID)
}

// vmNameFor turns the project (directory) name into the VM name, which is
// also its hostname: RFC 1123 allows lowercase letters, digits and inner
// hyphens, up to 63 characters. "My App (копия)" → "evo-my-app".
func vmNameFor(project string) string {
	const prefix = "evo-"
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(project) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			if dash && b.Len() > 0 {
				b.WriteByte('-')
			}
			b.WriteRune(r)
			dash = false
		} else {
			dash = true
		}
	}
	name := b.String()
	if name == "" {
		name = "app"
	}
	if max := 63 - len(prefix); len(name) > max {
		name = strings.TrimRight(name[:max], "-")
	}
	return prefix + name
}

// fipName is the name deploy gives the VM's floating IP; destroy and the
// recovery of a lost create response look it up by it.
func fipName(vmID string) string { return "fip-" + vmID }

// recoverFloatingIP gives a recorded VM without a confirmed public address one:
// it checks/attaches the recorded floating IP, else reserves a new floating IP.
// If attachment fails and cannot be confirmed, it returns an explicit partial
// error before SSH so deploy never uses an unconfirmed address.
//
// A create of the address with no answer, or the question about one an
// earlier run asked for (floatingip), is the error: the run stops there.
func (e *Engine) recoverFloatingIP(ctx context.Context, rec *state.DeploymentRecord, sf *state.File, statePath string, waitFirst bool) error {
	wantIP := rec.ExpectedPublicIP()
	if wantIP != "" {
		validWant, ok := provision.ConfirmedIPAddress(wantIP)
		if !ok {
			rec.VMIP = ""
			rec.FloatingIPUnconfirmed = true
			return e.deployNoPublicIPError(rec.VMID, rec.FloatingIPID, fipAddressUnconfirmedErr(rec.FloatingIPID, rec.VMID,
				fmt.Sprintf("recorded public IP %q for VM %q is invalid", wantIP, rec.VMID),
				fmt.Sprintf("записанный публичный IP %q для ВМ %q некорректен", wantIP, rec.VMID), nil))
		}
		wantIP = validWant
	}
	acceptIP := func(ip string) error {
		if pin, ok := ctx.Value(heldFIPPinKey{}).(heldFIPPin); ok && pin.ip != "" && ip != pin.ip {
			return ErrDeployTargetChanged
		}
		if wantIP != "" && ip != wantIP {
			rec.VMIP = ""
			rec.FloatingIPUnconfirmed = true
			ierr := clerrors.New(clerrors.CodeAPIError,
				i18n.Tf("floating IP %[1]s reports public IP %[2]s instead of recorded %[3]s for VM %[4]s",
					"floating IP %[1]s сообщает публичный IP %[2]s вместо записанного %[3]s для ВМ %[4]s",
					quoteCloud(rec.FloatingIPID), quoteCloud(ip), quoteCloud(wantIP), vmDisplay(rec.VMID)),
				"")
			return e.deployNoPublicIPError(rec.VMID, rec.FloatingIPID, ierr)
		}
		rec.VMIP = ip
		rec.ExpectedVMIP = ""
		return nil
	}
	addrSF, addrProject, _, _ := e.deployAddressState(sf, e.projectOf(rec))
	if rec.FloatingIPID == "" && (rec.FloatingIPUnconfirmed || wantIP != "") && len(floatingip.Of(addrSF, addrProject, rec.VMName, rec.VMID)) == 0 {
		// Before reserving a new billed floating IP, inspect the VM's primary
		// interface so an existing or previously unconfirmed address is adopted
		// instead of reserving a second paid address.
		detail, derr := e.Cloud.GetVMDetail(ctx, rec.VMID)
		if derr != nil {
			rec.VMIP = ""
			rec.FloatingIPUnconfirmed = true
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return e.deployNoPublicIPError(rec.VMID, "", derr)
		}
		if detail != nil {
			if err := floatingip.ValidateVMDetail(detail, rec.VMID); err != nil {
				return err
			}
			if ierr := checkVMInterfacesFIP(detail, rec.VMID, "", false); ierr != nil {
				rec.VMIP = ""
				rec.FloatingIPUnconfirmed = true
				return e.deployNoPublicIPError(rec.VMID, "", ierr)
			}
			if detail.PrimaryInterfaceCount() > 1 {
				rec.VMIP = ""
				rec.FloatingIPUnconfirmed = true
				return e.deployNoPublicIPError(rec.VMID, "", noPrimaryInterfaceError(rec.VMID, ""))
			}
			if primary := detail.ExplicitPrimaryInterface(); primary != nil {
				if resolvedID := primary.ResolvedFloatingIPID(); resolvedID != "" {
					rec.FloatingIPID = resolvedID
				} else if primary.FloatingIP != nil {
					if isActiveFIPState(strings.TrimSpace(primary.FloatingIP.State)) {
						if ip, ok := provision.ConfirmedIPAddress(primary.FloatingIP.IPAddress); ok {
							return acceptIP(ip)
						}
					}
					rec.VMIP = ""
					rec.FloatingIPUnconfirmed = true
					return e.deployNoPublicIPError(rec.VMID, "", fipAddressUnconfirmedErr("", rec.VMID,
						fmt.Sprintf("VM %q primary interface reports an unidentified floating IP", rec.VMID),
						fmt.Sprintf("основной интерфейс ВМ %q сообщает неидентифицированный floating IP", rec.VMID), nil))
				}
			} else if rec.FloatingIPUnconfirmed && len(detail.Interfaces) > 0 && !anyInterfacePending(detail.Interfaces) {
				rec.VMIP = ""
				rec.FloatingIPUnconfirmed = true
				return e.deployNoPublicIPError(rec.VMID, "", noPrimaryInterfaceError(rec.VMID, ""))
			}
		}
	}
	if rec.FloatingIPID != "" {
		// Never a second one next to the recorded FIP.
		f, err := e.Cloud.GetFloatingIP(ctx, rec.FloatingIPID)
		if err != nil {
			if stderrors.Is(err, ErrDeployTargetChanged) || isAuthLookupErr(err) {
				return err
			}
			rec.VMIP = ""
			rec.FloatingIPUnconfirmed = true
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return e.deployNoPublicIPError(rec.VMID, rec.FloatingIPID, err)
		}
		if fipIDMismatch(f, rec.FloatingIPID) {
			rec.VMIP = ""
			rec.FloatingIPUnconfirmed = true
			return e.deployNoPublicIPError(rec.VMID, rec.FloatingIPID, fipIDMismatchError(f.ID, rec.FloatingIPID, rec.VMID))
		}
		if f != nil && (f.OnNATGateway() || !fipOwnerRefsConsistentWithVM(f, rec.VMID)) {
			rec.VMIP = ""
			rec.FloatingIPUnconfirmed = true
			return e.deployNoPublicIPError(rec.VMID, rec.FloatingIPID, fipBoundElsewhereError(fipDisplay(f), rec.VMID))
		}
		var detail *provision.VMDetail
		var ifaceID string
		if f != nil && f.Bound() {
			var derr error
			detail, derr = e.Cloud.GetVMDetail(ctx, rec.VMID)
			if derr != nil {
				rec.VMIP = ""
				rec.FloatingIPUnconfirmed = true
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return e.deployNoPublicIPError(rec.VMID, rec.FloatingIPID, derr)
			}
			if detail != nil {
				if err := floatingip.ValidateVMDetail(detail, rec.VMID); err != nil {
					return err
				}
				if ierr := checkVMInterfacesFIP(detail, rec.VMID, rec.FloatingIPID, false); ierr != nil {
					rec.VMIP = ""
					rec.FloatingIPUnconfirmed = true
					return e.deployNoPublicIPError(rec.VMID, rec.FloatingIPID, ierr)
				}
				if len(detail.Interfaces) > 0 {
					primary := detail.ExplicitPrimaryInterface()
					if primary == nil || strings.TrimSpace(primary.ID) == "" {
						rec.VMIP = ""
						rec.FloatingIPUnconfirmed = true
						return e.deployNoPublicIPError(rec.VMID, rec.FloatingIPID, noPrimaryInterfaceError(rec.VMID, rec.FloatingIPID))
					}
					ifaceID = primary.ID
				}
			}
		}
		if fipBoundElsewhere(f, rec.VMID, ifaceID) {
			rec.VMIP = ""
			rec.FloatingIPUnconfirmed = true
			return e.deployNoPublicIPError(rec.VMID, rec.FloatingIPID, fipBoundElsewhereError(fipDisplay(f), rec.VMID))
		}
		if fipConfirmedOnVM(f, rec.FloatingIPID, rec.VMID, ifaceID) {
			var primary *provision.VMInterface
			if detail != nil {
				primary = detail.ExplicitPrimaryInterface()
				if primary != nil && primary.FloatingIP != nil && !ifaceFIPConsistent(primary.FloatingIP, f) {
					rec.VMIP = ""
					rec.FloatingIPUnconfirmed = true
					return e.deployNoPublicIPError(rec.VMID, rec.FloatingIPID, fipNotConfirmedError(f, rec.VMID))
				}
			}
			if !ifaceEmbeddedDown(primary) {
				var ip string
				var rerr error
				if strings.TrimSpace(f.IPAddress) != "" {
					ip, rerr = resolveConfirmedFIPAddress(f, detail, rec.VMID, rec.FloatingIPID, wantIP, wantIP != "")
				} else {
					// An owner reference proves the binding but supplies no
					// address. Re-read the primary interface before using it.
					ip, rerr = e.confirmFIPAddressOnVM(ctx, rec.VMID, rec.FloatingIPID, wantIP, wantIP != "")
				}
				if rerr != nil {
					rec.VMIP = ""
					rec.FloatingIPUnconfirmed = true
					return e.deployNoPublicIPError(rec.VMID, rec.FloatingIPID, rerr)
				}
				return acceptIP(ip)
			}
		}
		target := provision.FloatingIP{ID: rec.FloatingIPID}
		if f != nil {
			target = *f
			target.ID = rec.FloatingIPID
		}
		var ip, fipID string
		if !waitFirst && target.Available() {
			ip, fipID, err = e.attachToPrimary(ctx, &target, rec.VMID, e.projectOf(rec))
		} else {
			ip, fipID, err = e.confirmHeldFIP(ctx, &target, rec.VMID, e.projectOf(rec))
		}
		if fipID != "" {
			rec.FloatingIPID = fipID
		}
		if err != nil {
			if stderrors.Is(err, ErrDeployTargetChanged) || isAuthLookupErr(err) {
				return err
			}
			rec.VMIP = ""
			rec.FloatingIPUnconfirmed = true
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return e.deployNoPublicIPError(rec.VMID, rec.FloatingIPID, err)
		}
		if ip == "" {
			rec.VMIP = ""
			rec.FloatingIPUnconfirmed = true
			return e.deployNoPublicIPError(rec.VMID, rec.FloatingIPID, fipNotConfirmedError(&target, rec.VMID))
		}
		return acceptIP(ip)
	}
	assigned, err := e.assignFloatingIP(ctx, rec.VMID, rec.VMName, "", e.projectOf(rec), rec.Region, sf, statePath)
	if bindingErr, fatal := AsAmbiguousFIPBinding(err); fatal {
		return bindingErr
	}
	if _, changed := AsFIPChoiceChanged(err); changed {
		return err
	}
	if _, ok := asPreWriteCommitError(err); ok {
		return err
	}
	if stderrors.Is(err, ErrDeployTargetChanged) {
		return err
	}
	if isFIPCheckError(err) || isAuthLookupErr(err) {
		return err
	}
	if assigned.External {
		rec.FloatingIPID = ""
		rec.FloatingIPOwned = false
		rec.FloatingIPExternal = true
	} else if assigned.ID != "" {
		rec.FloatingIPID = assigned.ID
		rec.FloatingIPOwned = true
		rec.FloatingIPExternal = false
	}

	if _, persist := floatingip.AsPersist(err); persist {
		rec.FloatingIPUnconfirmed = true
		return err
	}
	ip := assigned.IP
	if err != nil {
		rec.VMIP = ""
		rec.FloatingIPUnconfirmed = true
		if _, lost := floatingip.AsLost(err); lost {
			return err
		}
		if _, ask := floatingip.AsAsk(err); ask {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return e.deployNoPublicIPError(rec.VMID, rec.FloatingIPID, err)
	}
	return acceptIP(ip)
}

// awaitCreated waits for the VM of a record left creating — a deploy whose
// bound came while the cloud created it (D69) — to be active, as
// provisionVM does, before the reuse path gives it a floating IP and SSH:
// the cloud refuses to attach an address to a VM still being created
// («1.7 — релиз» on #769). The bound ends the wait as InProgress vm; a VM
// that failed is recorded as error, as provisionVM records it.
func (e *Engine) awaitCreated(ctx context.Context, rec *state.DeploymentRecord, stateFile *state.File, statePath string) error {
	t := e.timings()
	timeout := time.After(t.VMPollTimeout)
	tick, stop := newPollTicker(t.VMPollInterval)
	defer stop()
	vmState := "creating"
	var refused refusals
	for {
		select {
		case <-ctx.Done():
			if stderrors.Is(ctx.Err(), context.DeadlineExceeded) && e.past() {
				return &InProgress{Phase: "vm", Detail: vmState}
			}
			return ctx.Err()
		case <-timeout:
			return e.deployVMTimeoutError(rec.VMID, t.VMPollTimeout)
		case <-tick:
			vm, err := e.CheckedVM(ctx, rec.VMID)
			if provision.IsVMIDMismatch(err) {
				return err
			}
			// One refused token is the sleep's; two, the key's (refusals).
			if refused.keyRefused(err) {
				return clerrors.Wrap(clerrors.Reason(err),
					i18n.Tf("checking VM %s failed: the key was refused (%v)", "проверить ВМ %s не удалось: ключ отклонён (%v)", strconv.Quote(rec.VMID), err),
					i18n.Tf("VM %s is billed and recorded in the state. Check the key ('evo whoami'), then run 'evo deploy' again to finish.",
						"ВМ %s тарифицируется и записана в state. Проверьте ключ ('evo whoami') и повторите 'evo deploy', чтобы завершить.", strconv.Quote(rec.VMID)),
					err)
			}
			if err != nil {
				if ctx.Err() != nil {
					continue // the case above answers it
				}
				e.Printer.Warning(i18n.Tf("poll error: %v", "ошибка опроса: %v", err))
				continue
			}
			vmState = vm.Status
			switch {
			case vm.Status == "active" || vm.Status == "running":
				rec.Status = "provisioned"
				rec.UpdatedAt = clock.Now()
				if statePath != "" {
					stateFile.UpsertDeployment(*rec)
					_ = state.Write(statePath, stateFile)
				}
				e.Printer.StepDone(i18n.Tf("VM %s active", "ВМ %s активна", vmText(rec)))
				return nil
			case provision.VMFailed(vm.Status):
				rec.Status = "error"
				rec.UpdatedAt = clock.Now()
				errFailed := e.deployVMFailedError(rec.VMID, vm.Status)
				if statePath == "" {
					return errFailed
				}
				stateFile.UpsertDeployment(*rec)
				// As in provisionVM (FB171-4).
				return e.writeDecided(statePath, stateFile, errFailed)
			}
		}
	}
}

// needsFloatingIP: the record has neither an address nor a recorded floating
// IP, so a re-run creates one (recoverFloatingIP).
func needsFloatingIP(rec *state.DeploymentRecord) bool {
	return rec.VMIP == "" && rec.FloatingIPID == "" && rec.VMID != ""
}

// writeDecided writes sf, whose record a decision of deploy changed, and
// returns err, the answer of that decision (FB171-4: the deferred atBound
// keeps it). A write that failed is said in the answer (FB172-6): the
// state still says the step before, and status and the next deploy go by
// it — as deploy_apply says «the local state was not updated».
func (e *Engine) writeDecided(statePath string, sf *state.File, err error) error {
	e.decided = true
	werr := state.Write(statePath, sf)
	if werr == nil {
		return err
	}
	note := i18n.Tf("The local state was not updated (%s): status and the next deploy still go by the step before this one.",
		"Локальный state не обновлён (%s): status и следующий deploy пока исходят из прежнего шага.", errLine(e.deployStateError(werr)))
	var going *InProgress
	if stderrors.As(err, &going) {
		going.Note = strings.TrimSpace(going.Note + " " + note)
		return err
	}
	if ce, ok := err.(*clerrors.CLIError); ok {
		c := *ce
		c.Hint = strings.TrimSpace(c.Hint + " " + note)
		return &c
	}
	return fmt.Errorf(i18n.T("%w. %s", "%w. %s"), err, note)
}

// keepUnfinished leaves rec, whose wait for SSH has not ended, among the
// unfinished deployments (D76): provisioned, unless it is unfinished
// already or running — a running deployment stays running.
func keepUnfinished(rec *state.DeploymentRecord) {
	if !unfinishedStatuses[rec.Status] && rec.Status != "running" {
		rec.Status = "provisioned"
	}
}

// waitForSSH retries SSH connection until the VM is reachable, for the
// attempts of w left; w counts them (D80).
func (e *Engine) waitForSSH(ctx context.Context, ip, user, knownHostKey string, w *state.SSHWait) error {
	e.phase = "ssh"
	var lastErr error
	t := e.timings()
	// lastReport times the reports; the duration they print and the note
	// are of the whole wait, from w.Since: a wait a bound ended goes on.
	lastReport := time.Now()
	noted := false
	for w.Attempts < w.Limit {
		err := e.Deployer.Connect(ctx, ip, 22, user, e.SSHKeyPEM, knownHostKey)
		if err == nil {
			return nil
		}
		lastErr = err
		w.Attempts++
		// A fresh VM's sshd can take minutes: say so once a minute, as the
		// wait for an active VM does, so it does not look hung (QA r4 Q13).
		if time.Since(lastReport) >= time.Minute {
			e.Printer.StepDone(i18n.Tf("waiting for SSH on %s (%s elapsed: %s)", "ожидание SSH на %s (прошло %s: %s)",
				ip, clock.Since(w.Since).Round(time.Second), errLine(err)))
			lastReport = time.Now()
		}
		// Past the usual few minutes, say once why deploy still waits and
		// what that may mean (cloud-e2e 16-18.10.2026, register OPS-1).
		if !noted && clock.Since(w.Since) >= t.SSHSlowNote {
			e.Printer.Warning(sshSlowText(ip, w.Limit))
			noted = true
		}

		// Don't retry on auth failures, host key mismatches, or unsupported host key algorithms.
		if isFatalSSHError(err) {
			return err
		}
		// The bound of the deploy (D69): the next deploy waits on.
		if e.past() {
			return &InProgress{Phase: "ssh", Detail: errLine(err)}
		}

		wait := t.SSHRetryInterval
		if !e.until.IsZero() {
			wait = min(wait, time.Until(e.until))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
	// evo does not reboot or recreate the VM by itself, and what next is
	// the person's (D80; «Риск · 1.8», R-1, R-23): the VM may be fine and
	// the network evo runs in let no SSH out, and a repeat of deploy waits
	// anew. The hint says so and how to tell the two apart.
	hint := i18n.Tf("What next — the person decides: an agent should ask them and not repeat deploy on its own. "+
		"The VM stays running and is billed until the person deletes it. "+
		"First check that SSH gets out of the network evo runs in: nc -vz %s 22 (outbound port 22 is often closed by a corporate firewall, a VPN or an agent's sandbox; then the VM is fine). "+
		"If it does, the VM may have booted without network (on Cloud.ru this happens: no DNS inside the VM, the image's apt mirror unreachable): "+
		"reboot the VM in the Cloud.ru console (Virtual machines, the VM's menu, Reboot; evo has no reboot command) or look at its boot log in the serial console, then run 'evo deploy' again — it reuses this VM and waits anew. "+
		"If it repeats in one zone, check the subnet's DNS in the Cloud.ru console.",
		"Что дальше — решает человек: агенту — спросить его и не повторять deploy самому. "+
			"ВМ остаётся запущенной и оплачивается, пока её не удалит человек. "+
			"Сначала проверьте, что SSH выходит из сети, где запущен evo: nc -vz %s 22 (исходящий порт 22 часто закрыт корпоративным межсетевым экраном, VPN или песочницей агента; тогда ВМ исправна). "+
			"Если выходит, ВМ могла загрузиться без сети (на Cloud.ru так бывает: нет DNS внутри ВМ, недоступно apt-зеркало образа): "+
			"перезагрузите ВМ в консоли Cloud.ru (Виртуальные машины, меню ВМ, «Перезагрузить»; своей команды перезагрузки в evo нет) или посмотрите журнал загрузки в серийной консоли, затем снова выполните 'evo deploy' — он возьмёт эту же ВМ и будет ждать заново. "+
			"Если повторяется в одной зоне, проверьте DNS подсети в консоли Cloud.ru.", ip)
	if d := sshDiagnosis(lastErr, ip); d != "" {
		hint = d + "\n" + hint
	}
	return clerrors.Wrap(clerrors.CodeSSHTimeout,
		i18n.Tf("SSH connection failed after %d attempts", "не удалось подключиться по SSH за %d попыток", w.Limit),
		hint, lastErr)
}

// sshSlowText is why deploy still waits for SSH on ip past the usual few
// minutes, and what that may mean. Two ends: the VM's first boot, and the
// network evo runs in — outbound port 22 closed there looks the same
// (agent run C2, Ц-8: the agent's sandbox let no SSH out).
func sshSlowText(ip string, attempts int) string {
	return i18n.Tf("SSH on %s does not answer yet. A new VM usually answers within 2-5 minutes; on Cloud.ru its first boot "+
		"sometimes does not bring the network up, and then SSH never answers. The network evo runs in may also let no SSH out "+
		"(outbound port 22 closed by a corporate firewall, a VPN or an agent's sandbox): check with nc -vz %s 22. evo keeps trying (%d attempts in all).",
		"SSH на %s пока не отвечает. Новая ВМ обычно отвечает за 2–5 минут; на Cloud.ru первая загрузка иногда "+
			"не поднимает сеть, и тогда SSH не ответит вовсе. Не выпускать SSH может и сеть, где запущен evo "+
			"(исходящий порт 22 закрыт корпоративным межсетевым экраном, VPN или песочницей агента): проверка — nc -vz %s 22. evo продолжает попытки (всего %d).", ip, ip, attempts)
}

// sshDiagnosis names what the last failed connection says about port 22
// of the VM, or "" when it says nothing definite.
func sshDiagnosis(err error, ip string) string {
	if err == nil {
		return ""
	}
	if stderrors.Is(err, deploy.ErrHandshakeTimeout) {
		return i18n.Tf("Diagnosis: port 22 of %s accepted TCP, but the SSH handshake did not finish in time.", "Диагноз: порт 22 адреса %s принял TCP-соединение, но согласование SSH не завершилось в срок.", ip)
	}
	var netErr net.Error
	if stderrors.As(err, &netErr) && netErr.Timeout() {
		return i18n.Tf("Diagnosis: port 22 of %s does not answer at all (the connection times out): the VM's network did not come up on boot, "+
			"or the packets are dropped on the way, by a firewall or VPN on your side (check: nc -vz %s 22, from another network too) or by the VM's security group.",
			"Диагноз: порт 22 адреса %s не отвечает совсем (подключение — по таймауту): сеть ВМ не поднялась при загрузке "+
				"или пакеты отбрасываются по пути — межсетевым экраном или VPN на вашей стороне (проверка: nc -vz %s 22, в том числе из другой сети) или группой безопасности ВМ.",
			ip, ip)
	}
	// The cause is in the wrapped errors: CLIError.Error() is only the
	// code and message.
	var msgs []string
	for e := err; e != nil; e = stderrors.Unwrap(e) {
		msgs = append(msgs, strings.ToLower(e.Error()))
	}
	all := strings.Join(msgs, "\n")
	switch {
	case strings.Contains(all, "connection refused") || strings.Contains(all, "actively refused"): // Windows: "…actively refused it"
		return i18n.Tf("Diagnosis: %s answers, but nothing listens on port 22 (connection refused): the VM is up and sshd has not started; "+
			"its first boot (cloud-init) is stuck or still running.",
			"Диагноз: %s отвечает, но порт 22 никто не слушает (connection refused): ВМ работает, а sshd не запущен — "+
				"первая загрузка (cloud-init) зависла или ещё идёт.", ip)
	case strings.Contains(all, "eof") || strings.Contains(all, "connection reset") || strings.Contains(all, "handshake"):
		return i18n.Tf("Diagnosis: sshd on %s accepts connections and drops them before login (EOF, connection reset): it is still starting, or the first boot is stuck.",
			"Диагноз: sshd на %s принимает подключение и обрывает его до входа (EOF, connection reset): он ещё запускается или первая загрузка зависла.", ip)
	}
	return ""
}

// installNotes are the lines the install script says about itself ("evo:
// …"), at most five, in order.
func installNotes(out string) []string {
	var notes []string
	for _, l := range strings.Split(out, "\n") {
		if l = strings.TrimSpace(l); strings.HasPrefix(l, "evo: ") && len(notes) < 5 {
			notes = append(notes, l)
		}
	}
	return notes
}

// prepareDocker makes Docker with the compose plugin usable by user on the
// VM. Cloud.ru renders cloud-init only from the image's own template, so the
// install runs over SSH (internal/bootstrap); on a VM that already has
// Docker it only checks the docker group and /opt/app. Retries until
// Timings.DockerWaitTimeout: first-boot cloud-init may still hold the apt lock.
func (e *Engine) prepareDocker(ctx context.Context, ip, user, hostKey string) error {
	e.phase = "docker"
	t := e.timings()
	// deadline bounds the wait; start times the duration the retry line prints.
	deadline := time.Now().Add(t.DockerWaitTimeout)
	start := clock.Now()
	installCmd := bootstrap.InstallCommand(user)

	e.Printer.StepDone(i18n.T("Preparing Docker on the VM (a fresh VM takes a few minutes)...",
		"Подготовка Docker на ВМ (на новой ВМ — несколько минут)..."))
	var lastErr error
	// lastOut is the last attempt's output; failOut that of the last one
	// that failed on its own, before the deadline. The last attempt is
	// usually cut by the deadline with a line or two printed, and an
	// earlier one holds the apt or DNS error (cloud-e2e 16.10.2026).
	var lastOut, failOut string
	// permanent: the install refused in a way another attempt repeats
	// (an unsupported OS, no keyring for the official mirror): no retries
	// until the deadline (break r4, R4-15, R4-17).
	permanent := false
	for attempt := 1; ; attempt++ {
		// The install is a stage on the VM (vmstage, D69 variant C): the
		// end of this session does not cut apt midway, and a later deploy
		// reads it; one done for this install is not run again — but by
		// the next attempt of this call, after Docker was not ready.
		st, err := e.runStage(ctx, "docker", stageInput(installCmd), installCmd, deadline, attempt > 1)
		var going *InProgress
		if stderrors.As(err, &going) {
			return err
		}
		if err == nil && st.State == "failed" {
			err = fmt.Errorf(i18n.T("exit status %d", "код завершения %d"), st.Exit)
		}
		out := bytes.NewBufferString(st.LogTail)
		if err == nil {
			// Group membership is fixed at login: reconnect so the docker
			// group the script may have just added applies.
			err = e.reconnect(ctx, ip, user, hostKey)
			if err == nil {
				_, err = e.Deployer.Exec(ctx, dockerReadyCmd)
			}
			if err == nil {
				// What the install did on the way ("evo: switching apt to
				// the official mirror…"): a successful install printed
				// nothing, and a run could not tell the image's mirror from
				// the fallback (cloud-e2e 20.10, register v2 IMG-6).
				for _, l := range installNotes(out.String()) {
					e.Printer.StepDone(l)
				}
				return nil
			}
		}
		// A refused key or a changed host key first: it is the answer
		// even when the bound cut the call at the same time.
		if isFatalSSHError(err) {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		lastErr, lastOut = err, out.String()
		if bootstrap.Permanent(lastOut) {
			permanent = true
			break
		}
		if !time.Now().Before(deadline) {
			break
		}
		if strings.TrimSpace(lastOut) != "" {
			failOut = lastOut
		}
		msg := i18n.Tf("Docker not ready yet (attempt %d, %s elapsed: %s), retrying...",
			"Docker ещё не готов (попытка %d, прошло %s: %s), повтор...",
			attempt, clock.Since(start).Round(time.Second), errLine(err))
		if l := lastLines(lastOut, 1); l != "" {
			msg += i18n.Tf(" Last line of the install: %s", " Последняя строка установки: %s", clipLine(l))
		}
		e.Printer.Warning(msg)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(t.DockerPollInterval):
		}
		// A failed attempt may have lost the connection.
		if err := e.reconnect(ctx, ip, user, hostKey); err != nil {
			if isFatalSSHError(err) {
				return err
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
		}
	}

	if permanent {
		hint := installDiagnosis(lastOut)
		if tail := lastLines(lastOut, 15); tail != "" {
			hint = i18n.T("Last output of the Docker install:\n", "Последние строки установки Docker:\n") + tail + "\n" + hint
		}
		// The image, not the network: another attempt answers the same, and
		// the way out is another image, as for the domestic distributions
		// refused before the VM is made (CONFIG_INVALID). SSH worked.
		return clerrors.Wrap(clerrors.CodeConfigInvalid,
			i18n.Tf("Docker cannot be installed on VM %s", "Docker на ВМ %s не установить", ip),
			hint, lastErr)
	}

	hint := i18n.T("Check that the VM resolves names (the subnet's DNS) and reaches its apt mirror (or the official mirror of the distribution) and download.docker.com, "+
		"then re-run 'evo deploy'. \"Temporary failure in name resolution\" in the install output means no DNS inside the VM: a network problem of the zone or subnet, not of the compose project; if it repeats, deploy in another zone — whether to delete this VM first (evo destroy), ask the person.",
		"Проверьте, что ВМ разрешает имена (DNS подсети) и достаёт до своего apt-зеркала (или официального зеркала дистрибутива) и download.docker.com, "+
			"затем повторите 'evo deploy'. \"Temporary failure in name resolution\" в выводе установки означает, что внутри ВМ нет DNS: "+
			"это проблема сети зоны или подсети, а не compose-проекта; если повторится, разверните в другой зоне — удалять ли сначала эту ВМ (evo destroy), спросите человека.")
	// What the output says outright comes first: an apt mirror that does
	// not answer is the cloud's, not the project's ("W: Failed to fetch"
	// of the image's mirror).
	if d := installDiagnosis(failOut + "\n" + lastOut); d != "" {
		hint = d + "\n" + hint
	}
	// The install's own output, and always how the last attempt ended: with
	// an empty output (a dropped session, sudo refused, a timeout) the
	// reason is all there is to tell "no DNS" from the rest (QA r4 Q14).
	reason := i18n.Tf("Last attempt ended with: %s", "Последняя попытка завершилась так: %s", errLine(lastErr))
	if tail := lastLines(lastOut, 15); tail != "" {
		hint = i18n.T("Last output of the Docker install:\n", "Последние строки установки Docker:\n") + tail + "\n" + reason + "\n" + hint
	} else {
		hint = reason + i18n.T(" (the install printed nothing)\n", " (установка ничего не вывела)\n") + hint
	}
	if failOut != "" && failOut != lastOut {
		hint = i18n.T("Output of the last attempt that failed on its own:\n", "Вывод последней попытки, завершившейся ошибкой:\n") +
			lastLines(failOut, 15) + "\n" + hint
	}
	return clerrors.Wrap(clerrors.CodeSSHTimeout,
		i18n.Tf("Docker is not ready on VM %s after %s", "Docker на ВМ %s не готов за %s", ip, t.DockerWaitTimeout),
		hint, lastErr)
}

// errLine is an error on one short line for progress and hints.
func errLine(err error) string {
	if err == nil {
		return i18n.T("no error reported", "ошибка не сообщается")
	}
	return clipLine(err.Error())
}

// installDiagnosis names the cause the Docker install output shows
// outright, or "".
func installDiagnosis(out string) string {
	switch {
	case strings.Contains(out, bootstrap.UnsupportedOSLine):
		return i18n.T("Diagnosis: the VM's OS is neither Ubuntu nor Debian nor an RPM-based distribution (CentOS, RHEL, Fedora, Rocky Linux, AlmaLinux): "+
			"evo installs Docker only there, and another attempt would not help. Deploy from an Ubuntu or Debian image (--image); whether to delete this VM (evo destroy), ask the person.",
			"Диагноз: на ВМ не Ubuntu, не Debian и не RPM-дистрибутив (CentOS, RHEL, Fedora, Rocky Linux, AlmaLinux): "+
				"evo ставит Docker только на них, и повтор не поможет. Разверните из образа Ubuntu или Debian (--image); удалять ли эту ВМ (evo destroy), спросите человека.")
	case strings.Contains(out, bootstrap.NoCodenameLine):
		return i18n.T("Diagnosis: /etc/os-release of the image names no release (VERSION_CODENAME), so evo cannot pick Docker's repository for it, "+
			"and another attempt would not help. Deploy from a standard Ubuntu or Debian image (--image); whether to delete this VM (evo destroy), ask the person.",
			"Диагноз: в /etc/os-release образа не указан выпуск (VERSION_CODENAME), и evo не может выбрать для него репозиторий Docker; "+
				"повтор не поможет. Разверните из стандартного образа Ubuntu или Debian (--image); удалять ли эту ВМ (evo destroy), спросите человека.")
	case strings.Contains(out, bootstrap.CurlMissingLine):
		return i18n.T("Diagnosis: the image has no curl, and evo installs Docker on RPM-based distributions with get.docker.com; another attempt would not help. "+
			"Deploy from an image with curl, or from Ubuntu or Debian (--image).",
			"Диагноз: в образе нет curl, а на RPM-дистрибутивах evo ставит Docker через get.docker.com; повтор не поможет. "+
				"Разверните из образа с curl или из Ubuntu либо Debian (--image).")
	case strings.Contains(out, bootstrap.DockerNoReleaseLine):
		return i18n.T("Diagnosis: Docker publishes no packages for this release of the distribution (download.docker.com has no Release file for its codename), "+
			"and another attempt would not help. Deploy from a release Docker supports, such as a current Ubuntu LTS or Debian stable (--image); whether to delete this VM (evo destroy), ask the person.",
			"Диагноз: Docker не выпускает пакетов для этого выпуска дистрибутива (у download.docker.com нет файла Release для его кодового имени), "+
				"и повтор не поможет. Разверните из выпуска, который Docker поддерживает, например текущей Ubuntu LTS или Debian stable (--image); удалять ли эту ВМ (evo destroy), спросите человека.")
	case strings.Contains(out, "Temporary failure in name resolution") || strings.Contains(out, "Could not resolve"):
		return i18n.T("Diagnosis: the VM does not resolve names (no DNS inside the VM) — a network problem of the zone or subnet.",
			"Диагноз: ВМ не разрешает имена (внутри ВМ нет DNS) — проблема сети зоны или подсети.")
	case strings.Contains(out, bootstrap.NoKeyringLine):
		return i18n.T("Diagnosis: the image's apt mirror does not work, and the VM has no keyring of the distribution "+
			"(/usr/share/keyrings/ubuntu-archive-keyring.gpg or debian-archive-keyring.gpg) to verify the official mirror with: "+
			"evo does not install from a mirror it cannot verify. Deploy from a standard Ubuntu or Debian image (it has the keyring), "+
			"or restore the package ubuntu-keyring / debian-archive-keyring on the VM and re-run 'evo deploy'. Not a problem of the compose project.",
			"Диагноз: apt-зеркало образа не работает, а на ВМ нет keyring дистрибутива "+
				"(/usr/share/keyrings/ubuntu-archive-keyring.gpg или debian-archive-keyring.gpg), чтобы проверить официальное зеркало: "+
				"с зеркала, которое нечем проверить, evo не ставит. Разверните из стандартного образа Ubuntu или Debian (в нём keyring есть) "+
				"или верните на ВМ пакет ubuntu-keyring / debian-archive-keyring и повторите 'evo deploy'. Дело не в compose-проекте.")
	case strings.Contains(out, bootstrap.FallbackFailedLine):
		return i18n.T("Diagnosis: apt failed both with the image's mirror and with the official mirror of the distribution (archive.ubuntu.com, deb.debian.org) — "+
			"most likely the VM does not reach the internet: check the outbound rules of its security group and the subnet in the Cloud.ru console, "+
			"or deploy in another zone — whether to delete this VM first (evo destroy), ask the person. Not a problem of the compose project.",
			"Диагноз: apt не справился ни с зеркалом образа, ни с официальным зеркалом дистрибутива (archive.ubuntu.com, deb.debian.org) — "+
				"скорее всего, у ВМ нет выхода в интернет: проверьте исходящие правила её группы безопасности и подсеть в консоли Cloud.ru "+
				"или разверните в другой зоне — удалять ли сначала эту ВМ (evo destroy), спросите человека. Дело не в compose-проекте.")
	case strings.Contains(out, bootstrap.DockerRepoFailedLine):
		return i18n.T("Diagnosis: apt failed on Docker's repository download.docker.com while the distribution's packages download: "+
			"it does not answer from the VM, or its signature does not verify (apt's lines above say which) — re-run 'evo deploy' later. Not a problem of the compose project.",
			"Диагноз: apt не справился с репозиторием Docker download.docker.com, хотя пакеты дистрибутива скачиваются: "+
				"он не отвечает с ВМ или его подпись не сходится (что именно — в строках apt выше) — повторите 'evo deploy' позже. Дело не в compose-проекте.")
	case strings.Contains(out, "Failed to fetch"):
		return i18n.T("Diagnosis: apt cannot download packages from the image's mirror (\"Failed to fetch\") — the mirror or the way to it is down, not the compose project. "+
			"evo then installs from the official mirror of the distribution, and a re-run goes there at once: re-run 'evo deploy', or deploy in another zone.",
			"Диагноз: apt не скачивает пакеты с зеркала образа («Failed to fetch») — недоступно зеркало или путь к нему, а не compose-проект. "+
				"Тогда evo ставит пакеты с официального зеркала дистрибутива, и повтор сразу идёт туда: повторите 'evo deploy' или разверните в другой зоне.")
	}
	return ""
}

// clipLine is s on one line, at most 200 characters.
func clipLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > 200 {
		s = string(r[:200]) + "…"
	}
	return s
}

// reconnect opens a fresh SSH connection to the VM.
func (e *Engine) reconnect(ctx context.Context, ip, user, hostKey string) error {
	_ = e.Deployer.Close()
	return e.Deployer.Connect(ctx, ip, 22, user, e.SSHKeyPEM, hostKey)
}

// isFatalSSHError reports errors that retrying cannot fix.
func isFatalSSHError(err error) bool {
	return clerrors.IsFatalSSHError(err)
}

// lastLines returns up to n trailing lines of s.
func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

// resolveDiskType finds a disk type by name (case-insensitive) in
// list_disk_types: its UUID is per tenant and must not be hardcoded.
func (e *Engine) resolveDiskType(ctx context.Context, projectID, name string) (*provision.DiskType, error) {
	types, err := e.Cloud.ListDiskTypes(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf(i18n.T("list disk types: %w", "список типов дисков: %w"), err)
	}
	names := make([]string, 0, len(types))
	for _, dt := range types {
		if strings.EqualFold(dt.Name, name) {
			return dt, nil
		}
		names = append(names, dt.Name)
	}
	return nil, clerrors.New(clerrors.CodeConfigInvalid,
		i18n.Tf("disk type %q not found in project", "тип диска %q в проекте не найден", name),
		i18n.Tf("Available disk types: %s.", "Доступные типы дисков: %s.", strings.Join(names, ", ")))
}

// sshUserOf returns the login user recorded for the deployment.
func sshUserOf(rec *state.DeploymentRecord) (string, error) {
	if rec.SSHUser == "" {
		return "", clerrors.New(clerrors.CodeStateCorrupted,
			i18n.Tf("deployment %s has no ssh_user in state", "у развёртывания %s в state нет ssh_user", rec.ID),
			i18n.T("Set \"ssh_user\" in state.json (.evo/, or the legacy .cloudru-vm/) to the image's login user (Cloud.ru images: user1).",
				"Задайте \"ssh_user\" в state.json (.evo/ или старый .cloudru-vm/) — пользователя для входа из образа (у образов Cloud.ru — user1)."))
	}
	return rec.SSHUser, nil
}

// vmLeftRunning turns an interruption after the VM became active (floating
// IP, SSH, Docker, upload, compose up) into the same exit-130 error with a
// hint that handleInterrupt gives while waiting for the VM: without it
// Ctrl-C would leave a paid VM running without a word.
func (e *Engine) vmLeftRunning(ctx context.Context, err error, vmID string) error {
	if err == nil {
		return nil
	}
	if !stderrors.Is(ctx.Err(), context.Canceled) && !stderrors.Is(err, context.Canceled) {
		return err
	}
	// A cut create of the VM's floating IP is named with the VM: the
	// address may be billed too (D107; «Риск», conclusion 180, У1).
	lost, isLost := floatingip.AsLost(err)
	var cliErr *clerrors.CLIError
	if !isLost && stderrors.As(err, &cliErr) && strings.Contains(cliErr.Hint, vmID) {
		return err // handleInterrupt already said what happened to the VM
	}
	e.Printer.Warning(i18n.Tf("Interrupted. VM %s left running.", "Прервано. ВМ %s продолжает работать.", vmID))
	cause := err
	if !stderrors.Is(err, context.Canceled) {
		cause = fmt.Errorf(i18n.T("%w: %w", "%w: %w"), context.Canceled, err)
	}
	hint := vmStillRunningHint(vmID)
	if isLost {
		hint += " " + i18n.Tf("Its floating IP %s was requested with no answer and may be billed: check list_floating_ips for the name; the next deploy takes it if it is listed, or asks first.",
			"Её floating IP %s запрошен без ответа облака и может тарифицироваться: проверьте 'evo vpc fips' по имени; следующий deploy возьмёт его, если он в списке, или сначала спросит.", lost.Name)
	}
	return clerrors.Wrap(clerrors.CodeVMProvisionFailed,
		deployInterrupted(),
		hint,
		cause)
}

func quoteCloud(s string) string { return strconv.Quote(s) }

// deployNoPublicIPError formats a partial deploy result when the VM was created
// (and is billed) but its public floating IP could not be confirmed attached or
// has no IP address. Stops deploy before SSH with surface-matched recovery
// commands, billing warning, and a requirement to ask the person before deleting.
func (e *Engine) deployNoPublicIPError(vmID, fipID string, cause error) error {
	code := clerrors.CodeVMProvisionFailed
	if cause != nil {
		code = clerrors.CodeAPIError
	}
	fipID = strings.TrimSpace(fipID)
	fipRef := ""
	if fipID != "" {
		fipRef = quoteCloud(fipID)
	}

	var msg, hint string
	switch {
	case isUUID(vmID):
		if cause != nil {
			msg = i18n.Tf("VM %s is active and billed, but its public IP attachment could not be confirmed (%v)",
				"ВМ %s работает и оплачивается, но не удалось подтвердить привязку внешнего IP (%v)", vmID, cause)
			switch {
			case e.mcp && fipRef != "":
				hint = i18n.Tf(
					"VM %[1]s was left in the cloud and is billed. First check it with vm_get (vm_id %[1]s) and inspect the recorded floating IP %[2]s via list_floating_ips; only if no suitable public IP is actually attached, attach a free address with fip_attach (vm %[1]s), then re-run deploy. Whether to delete the VM instead (destroy vm_id %[1]s or destroy) — ask the person.",
					"ВМ %[1]s осталась в облаке и оплачивается. Сначала проверьте её через vm_get (vm_id %[1]s) и проверьте записанный floating IP %[2]s через list_floating_ips; только если подходящего внешнего адреса действительно нет, привяжите свободный адрес через fip_attach (vm %[1]s), затем повторите deploy. Если хотите удалить ВМ (destroy vm_id %[1]s или destroy), сначала спросите человека.",
					vmID, fipRef,
				)
			case e.mcp:
				hint = i18n.Tf(
					"VM %[1]s was left in the cloud and is billed. First check it with vm_get (vm_id %[1]s) and inspect floating IPs with list_floating_ips; only if no suitable public IP is actually attached, attach a free address with fip_attach (vm %[1]s), then re-run deploy. Whether to delete the VM instead (destroy vm_id %[1]s or destroy) — ask the person.",
					"ВМ %[1]s осталась в облаке и оплачивается. Сначала проверьте её через vm_get (vm_id %[1]s) и посмотрите адреса через list_floating_ips; только если подходящего внешнего адреса действительно нет, привяжите свободный адрес через fip_attach (vm %[1]s), затем повторите deploy. Если хотите удалить ВМ (destroy vm_id %[1]s или destroy), сначала спросите человека.",
					vmID,
				)
			case fipRef != "":
				hint = i18n.Tf(
					"VM %[1]s was left in the cloud and is billed. First check it with evo vm get %[1]s and inspect the recorded floating IP %[2]s with evo vpc fips; only if no suitable public IP is actually attached, attach a free address with evo vpc fip-attach <address> --vm %[1]s, then re-run 'evo deploy'. Whether to delete the VM instead (evo vm delete %[1]s or evo destroy) — ask the person.",
					"ВМ %[1]s осталась в облаке и оплачивается. Сначала проверьте её командой evo vm get %[1]s и проверьте записанный floating IP %[2]s командой evo vpc fips; только если подходящего внешнего адреса действительно нет, привяжите выбранный адрес командой evo vpc fip-attach <адрес> --vm %[1]s, затем повторите 'evo deploy'. Если хотите удалить ВМ (evo vm delete %[1]s или evo destroy), сначала спросите человека.",
					vmID, fipRef,
				)
			default:
				hint = i18n.Tf(
					"VM %[1]s was left in the cloud and is billed. First check it with evo vm get %[1]s and inspect floating IPs with evo vpc fips; only if no suitable public IP is actually attached, attach a free address with evo vpc fip-attach <address> --vm %[1]s, then re-run 'evo deploy'. Whether to delete the VM instead (evo vm delete %[1]s or evo destroy) — ask the person.",
					"ВМ %[1]s осталась в облаке и оплачивается. Сначала проверьте её командой evo vm get %[1]s и посмотрите адреса командой evo vpc fips; только если подходящего внешнего адреса действительно нет, привяжите выбранный адрес командой evo vpc fip-attach <адрес> --vm %[1]s, затем повторите 'evo deploy'. Если хотите удалить ВМ (evo vm delete %[1]s или evo destroy), сначала спросите человека.",
					vmID,
				)
			}
		} else {
			msg = i18n.Tf("VM %s is active and billed, but has no public IP address",
				"ВМ %s работает и оплачивается, но у неё нет внешнего IP-адреса", vmID)
			if e.mcp {
				hint = i18n.Tf(
					"VM %[1]s was left in the cloud and is billed. Check it with vm_get (vm_id %[1]s), list floating IPs with list_floating_ips, and attach a free address with fip_attach (vm %[1]s), then re-run deploy. Whether to delete the VM instead (destroy vm_id %[1]s or destroy) — ask the person.",
					"ВМ %[1]s осталась в облаке и оплачивается. Проверьте её через vm_get (vm_id %[1]s), посмотрите адреса через list_floating_ips и привяжите свободный адрес через fip_attach (vm %[1]s), затем повторите deploy. Если хотите удалить ВМ (destroy vm_id %[1]s или destroy), сначала спросите человека.",
					vmID,
				)
			} else {
				hint = i18n.Tf(
					"VM %[1]s was left in the cloud and is billed. Check it with evo vm get %[1]s, list free addresses with evo vpc fips, and attach one with evo vpc fip-attach <address> --vm %[1]s, then re-run 'evo deploy'. Whether to delete the VM instead (evo vm delete %[1]s or evo destroy) — ask the person.",
					"ВМ %[1]s осталась в облаке и оплачивается. Проверьте её командой evo vm get %[1]s, посмотрите свободные адреса командой evo vpc fips и привяжите выбранный адрес командой evo vpc fip-attach <адрес> --vm %[1]s, затем повторите 'evo deploy'. Если хотите удалить ВМ (evo vm delete %[1]s или evo destroy), сначала спросите человека.",
					vmID,
				)
			}
		}
	case vmID != "":
		quoted := quoteCloud(vmID)
		if cause != nil {
			msg = i18n.Tf("VM %s is active and billed, but its public IP attachment could not be confirmed (%v)",
				"ВМ %s работает и оплачивается, но не удалось подтвердить привязку внешнего IP (%v)", quoted, cause)
			switch {
			case e.mcp && fipRef != "":
				hint = i18n.Tf(
					"VM %[1]s was left in the cloud and is billed, and its ID is not a valid UUID. First find it with vm_list and inspect the recorded floating IP %[2]s via list_floating_ips; only if no suitable public IP is actually attached, attach a free address with fip_attach, then re-run deploy. Whether to delete the VM instead (destroy) — ask the person.",
					"ВМ %[1]s осталась в облаке и оплачивается, но её ID не имеет формата UUID. Сначала найдите её через vm_list и проверьте записанный floating IP %[2]s через list_floating_ips; только если подходящего внешнего адреса действительно нет, привяжите свободный адрес через fip_attach, затем повторите deploy. Если хотите удалить ВМ (destroy), сначала спросите человека.",
					quoted, fipRef,
				)
			case e.mcp:
				hint = i18n.Tf(
					"VM %s was left in the cloud and is billed, and its ID is not a valid UUID. First find it with vm_list and inspect floating IPs with list_floating_ips; only if no suitable public IP is actually attached, attach a free address with fip_attach, then re-run deploy. Whether to delete the VM instead (destroy) — ask the person.",
					"ВМ %s осталась в облаке и оплачивается, но её ID не имеет формата UUID. Сначала найдите её через vm_list и посмотрите адреса через list_floating_ips; только если подходящего внешнего адреса действительно нет, привяжите свободный адрес через fip_attach, затем повторите deploy. Если хотите удалить ВМ (destroy), сначала спросите человека.",
					quoted,
				)
			case fipRef != "":
				hint = i18n.Tf(
					"VM %[1]s was left in the cloud and is billed, and its ID is not a valid UUID. First find it with evo vm list and inspect the recorded floating IP %[2]s with evo vpc fips; only if no suitable public IP is actually attached, attach a free address with evo vpc fip-attach <address> --vm <id>, then re-run 'evo deploy'. Whether to delete the VM instead (evo destroy) — ask the person.",
					"ВМ %[1]s осталась в облаке и оплачивается, но её ID не имеет формата UUID. Сначала найдите её командой evo vm list и проверьте записанный floating IP %[2]s командой evo vpc fips; только если подходящего внешнего адреса действительно нет, привяжите выбранный адрес командой evo vpc fip-attach <адрес> --vm <id>, затем повторите 'evo deploy'. Если хотите удалить ВМ (evo destroy), сначала спросите человека.",
					quoted, fipRef,
				)
			default:
				hint = i18n.Tf(
					"VM %s was left in the cloud and is billed, and its ID is not a valid UUID. First find it with evo vm list and inspect floating IPs with evo vpc fips; only if no suitable public IP is actually attached, attach a free address with evo vpc fip-attach <address> --vm <id>, then re-run 'evo deploy'. Whether to delete the VM instead (evo destroy) — ask the person.",
					"ВМ %s осталась в облаке и оплачивается, но её ID не имеет формата UUID. Сначала найдите её командой evo vm list и посмотрите адреса командой evo vpc fips; только если подходящего внешнего адреса действительно нет, привяжите выбранный адрес командой evo vpc fip-attach <адрес> --vm <id>, затем повторите 'evo deploy'. Если хотите удалить ВМ (evo destroy), сначала спросите человека.",
					quoted,
				)
			}
		} else {
			msg = i18n.Tf("VM %s is active and billed, but has no public IP address",
				"ВМ %s работает и оплачивается, но у неё нет внешнего IP-адреса", quoted)
			if e.mcp {
				hint = i18n.Tf(
					"VM %s was left in the cloud and is billed, and its ID is not a valid UUID. Find it with vm_list, list floating IPs with list_floating_ips, and attach a free address with fip_attach, then re-run deploy. Whether to delete the VM instead (destroy) — ask the person.",
					"ВМ %s осталась в облаке и оплачивается, но её ID не имеет формата UUID. Найдите её через vm_list, посмотрите адреса через list_floating_ips и привяжите свободный адрес через fip_attach, затем повторите deploy. Если хотите удалить ВМ (destroy), сначала спросите человека.",
					quoted,
				)
			} else {
				hint = i18n.Tf(
					"VM %s was left in the cloud and is billed, and its ID is not a valid UUID. Find it with evo vm list, list free addresses with evo vpc fips, and attach one with evo vpc fip-attach <address> --vm <id>, then re-run 'evo deploy'. Whether to delete the VM instead (evo destroy) — ask the person.",
					"ВМ %s осталась в облаке и оплачивается, но её ID не имеет формата UUID. Найдите её командой evo vm list, посмотрите свободные адреса командой evo vpc fips и привяжите выбранный адрес командой evo vpc fip-attach <адрес> --vm <id>, затем повторите 'evo deploy'. Если хотите удалить ВМ (evo destroy), сначала спросите человека.",
					quoted,
				)
			}
		}
	default:
		if cause != nil {
			msg = i18n.Tf("VM is active and billed, but its public IP attachment could not be confirmed (%v)",
				"ВМ работает и оплачивается, но не удалось подтвердить привязку внешнего IP (%v)", cause)
			switch {
			case e.mcp && fipRef != "":
				hint = i18n.Tf(
					"The VM was left in the cloud and is billed. First find it with vm_list and inspect the recorded floating IP %s via list_floating_ips; only if no suitable public IP is actually attached, attach a free address with fip_attach, then re-run deploy. Whether to delete the VM instead (destroy) — ask the person.",
					"ВМ осталась в облаке и оплачивается. Сначала найдите её через vm_list и проверьте записанный floating IP %s через list_floating_ips; только если подходящего внешнего адреса действительно нет, привяжите свободный адрес через fip_attach, затем повторите deploy. Если хотите удалить ВМ (destroy), сначала спросите человека.",
					fipRef,
				)
			case e.mcp:
				hint = i18n.T(
					"The VM was left in the cloud and is billed. First find it with vm_list and inspect floating IPs with list_floating_ips; only if no suitable public IP is actually attached, attach a free address with fip_attach, then re-run deploy. Whether to delete the VM instead (destroy) — ask the person.",
					"ВМ осталась в облаке и оплачивается. Сначала найдите её через vm_list и посмотрите адреса через list_floating_ips; только если подходящего внешнего адреса действительно нет, привяжите свободный адрес через fip_attach, затем повторите deploy. Если хотите удалить ВМ (destroy), сначала спросите человека.",
				)
			case fipRef != "":
				hint = i18n.Tf(
					"The VM was left in the cloud and is billed. First find it with evo vm list and inspect the recorded floating IP %s with evo vpc fips; only if no suitable public IP is actually attached, attach a free address with evo vpc fip-attach <address> --vm <id>, then re-run 'evo deploy'. Whether to delete the VM instead (evo destroy) — ask the person.",
					"ВМ осталась в облаке и оплачивается. Сначала найдите её командой evo vm list и проверьте записанный floating IP %s командой evo vpc fips; только если подходящего внешнего адреса действительно нет, привяжите выбранный адрес командой evo vpc fip-attach <адрес> --vm <id>, затем повторите 'evo deploy'. Если хотите удалить ВМ (evo destroy), сначала спросите человека.",
					fipRef,
				)
			default:
				hint = i18n.T(
					"The VM was left in the cloud and is billed. First find it with evo vm list and inspect floating IPs with evo vpc fips; only if no suitable public IP is actually attached, attach a free address with evo vpc fip-attach <address> --vm <id>, then re-run 'evo deploy'. Whether to delete the VM instead (evo destroy) — ask the person.",
					"ВМ осталась в облаке и оплачивается. Сначала найдите её командой evo vm list и посмотрите адреса командой evo vpc fips; только если подходящего внешнего адреса действительно нет, привяжите выбранный адрес командой evo vpc fip-attach <адрес> --vm <id>, затем повторите 'evo deploy'. Если хотите удалить ВМ (evo destroy), сначала спросите человека.",
				)
			}
		} else {
			msg = i18n.T("VM is active and billed, but has no public IP address",
				"ВМ работает и оплачивается, но у неё нет внешнего IP-адреса")
			if e.mcp {
				hint = i18n.T(
					"The VM was left in the cloud and is billed. Find it with vm_list, list floating IPs with list_floating_ips, and attach a free address with fip_attach, then re-run deploy. Whether to delete the VM instead (destroy) — ask the person.",
					"ВМ осталась в облаке и оплачивается. Найдите её через vm_list, посмотрите адреса через list_floating_ips и привяжите свободный адрес через fip_attach, затем повторите deploy. Если хотите удалить ВМ (destroy), сначала спросите человека.",
				)
			} else {
				hint = i18n.T(
					"The VM was left in the cloud and is billed. Find it with evo vm list, list free addresses with evo vpc fips, and attach one with evo vpc fip-attach <address> --vm <id>, then re-run 'evo deploy'. Whether to delete the VM instead (evo destroy) — ask the person.",
					"ВМ осталась в облаке и оплачивается. Найдите её командой evo vm list, посмотрите свободные адреса командой evo vpc fips и привяжите выбранный адрес командой evo vpc fip-attach <адрес> --vm <id>, затем повторите 'evo deploy'. Если хотите удалить ВМ (evo destroy), сначала спросите человека.",
				)
			}
		}
	}

	var ce *clerrors.CLIError
	if cause != nil {
		ce = clerrors.Wrap(code, msg, hint, cause)
	} else {
		ce = clerrors.New(code, msg, hint)
	}
	ce.Details = map[string]any{"status": "partial"}
	if vmID != "" {
		ce.Details["vm_id"] = vmID
	}
	if fipID != "" {
		ce.Details["floating_ip_id"] = fipID
	}
	return ce
}

// deployVMFailedError formats a post-creation VM failure (e.g. error_creating)
// with a safe cloud ID, billing warning, surface-matched recovery commands, and
// a requirement to ask the person before deleting.
func (e *Engine) deployVMFailedError(vmID, status string) error {
	if isUUID(vmID) {
		msg := i18n.Tf("VM %s entered state %s and is billed", "ВМ %s перешла в состояние %s и оплачивается", vmID, quoteCloud(status))
		if e.mcp {
			return clerrors.New(clerrors.CodeVMProvisionFailed, msg,
				i18n.Tf("VM %[1]s was left in the cloud and is billed. Check it with vm_get (vm_id %[1]s) or in the Cloud.ru console; ask the person whether to delete it (destroy vm_id %[1]s or destroy).",
					"ВМ %[1]s осталась в облаке и оплачивается. Проверьте её через vm_get (vm_id %[1]s) или в консоли Cloud.ru; спросите человека, нужно ли удалить ВМ (destroy vm_id %[1]s или destroy).", vmID))
		}
		return clerrors.New(clerrors.CodeVMProvisionFailed, msg,
			i18n.Tf("VM %[1]s was left in the cloud and is billed. Check it with evo vm get %[1]s (or in the Cloud.ru console); ask the person whether to delete it (evo vm delete %[1]s or evo destroy).",
				"ВМ %[1]s осталась в облаке и оплачивается. Проверьте её командой evo vm get %[1]s (или в консоли Cloud.ru); спросите человека, нужно ли удалить ВМ (evo vm delete %[1]s или evo destroy).", vmID))
	}
	msg := i18n.Tf("VM %s entered state %s and is billed", "ВМ %s перешла в состояние %s и оплачивается", quoteCloud(vmID), quoteCloud(status))
	if e.mcp {
		return clerrors.New(clerrors.CodeVMProvisionFailed, msg,
			i18n.Tf("VM %s was left in the cloud and is billed, and its ID is not a valid UUID. Find it with vm_list (or in the Cloud.ru console) and ask the person whether to delete it (destroy).",
				"ВМ %s осталась в облаке и оплачивается, но её ID не имеет формата UUID. Найдите её через vm_list (или в консоли Cloud.ru) и спросите человека, нужно ли удалить ВМ (destroy).", quoteCloud(vmID)))
	}
	return clerrors.New(clerrors.CodeVMProvisionFailed, msg,
		i18n.Tf("VM %s was left in the cloud and is billed, and its ID is not a valid UUID. Find it with evo vm list (or in the Cloud.ru console) and ask the person whether to delete it (evo destroy).",
			"ВМ %s осталась в облаке и оплачивается, но её ID не имеет формата UUID. Найдите её через evo vm list (или в консоли Cloud.ru) и спросите человека, нужно ли удалить ВМ (evo destroy).", quoteCloud(vmID)))
}

// deployVMTimeoutError formats a post-creation VM polling timeout with a safe
// cloud ID, billing warning, surface-matched recovery commands, and a
// requirement to ask the person before deleting.
func (e *Engine) deployVMTimeoutError(vmID string, timeout time.Duration) error {
	msg := i18n.Tf("VM %s did not become active within %s; it is still being created and is billed",
		"ВМ %s не стала активной за %s; она продолжает создаваться и оплачивается", strconv.Quote(vmID), timeout)
	if e.mcp {
		if isUUID(vmID) {
			return clerrors.New(clerrors.CodeVMProvisionFailed, msg,
				i18n.Tf("Check the VM with vm_get (vm_id %[1]s) or in the Cloud.ru console; ask the person whether to delete it (destroy vm_id %[1]s or destroy); to wait longer, set CLOUDRU_TIMEOUT (seconds).",
					"Проверьте ВМ через vm_get (vm_id %[1]s) или в консоли Cloud.ru; спросите человека, нужно ли удалить ВМ (destroy vm_id %[1]s или destroy); чтобы ждать дольше, задайте CLOUDRU_TIMEOUT (в секундах).", vmID))
		}
		return clerrors.New(clerrors.CodeVMProvisionFailed, msg,
			i18n.Tf("VM %s is billed, and its ID is not a valid UUID. Find it with vm_list (or in the Cloud.ru console) and ask the person whether to delete it (destroy); to wait longer, set CLOUDRU_TIMEOUT (seconds).",
				"ВМ %s оплачивается, но её ID не имеет формата UUID. Найдите её через vm_list (или в консоли Cloud.ru) и спросите человека, нужно ли удалить ВМ (destroy); чтобы ждать дольше, задайте CLOUDRU_TIMEOUT (в секундах).", quoteCloud(vmID)))
	}
	if isUUID(vmID) {
		q, _ := ShellQuoteCLI(vmID)
		return clerrors.New(clerrors.CodeVMProvisionFailed, msg,
			i18n.Tf("Check the VM with evo vm get %[1]s (or in the Cloud.ru console); ask the person whether to delete it (evo vm delete %[1]s or evo destroy); to wait longer, set CLOUDRU_TIMEOUT (seconds).",
				"Проверьте ВМ командой evo vm get %[1]s (или в консоли Cloud.ru); спросите человека, нужно ли удалить ВМ (evo vm delete %[1]s или evo destroy); чтобы ждать дольше, задайте CLOUDRU_TIMEOUT (в секундах).", q))
	}
	return clerrors.New(clerrors.CodeVMProvisionFailed, msg,
		i18n.Tf("VM %s is billed, and its ID is not a valid UUID, so no copyable command with this ID is shown. Find it with evo vm list (or in the Cloud.ru console) and ask the person whether to delete it (evo destroy); to wait longer, set CLOUDRU_TIMEOUT (seconds).",
			"ВМ %s оплачивается, но её ID не имеет формата UUID, поэтому готовая команда с этим ID не подставлена. Найдите её через evo vm list (или в консоли Cloud.ru) и спросите человека, нужно ли удалить ВМ (evo destroy); чтобы ждать дольше, задайте CLOUDRU_TIMEOUT (в секундах).", quoteCloud(vmID)))
}

func deployInterrupted() string {
	return i18n.T("deployment interrupted", "развёртывание прервано")
}

func vmStillRunningHint(vmID string) string {
	return i18n.Tf("VM %s was created and is still running (billed); whether to delete it ('evo destroy --yes') — ask the person.",
		"ВМ %s создана и работает (тарифицируется); удалять ли её ('evo destroy --yes') — спросите человека.", vmID)
}

// handleInterrupt handles SIGINT/SIGTERM (or a cancelled context) after VM
// creation and reports whether the VM was deleted. The returned error wraps
// context.Canceled, so the CLI exits 130.
func (e *Engine) handleInterrupt(sig string, vmID string, nonInteractive bool) (deleted bool, _ error) {
	if nonInteractive || !confirm.StdinIsTTY() {
		e.Printer.Warning(i18n.Tf("Received %s. VM %s left running (non-interactive mode).",
			"Получен %s. ВМ %s продолжает работать (режим без вопросов).", sig, vmID))
		return false, clerrors.Wrap(clerrors.CodeVMProvisionFailed,
			deployInterrupted(),
			vmStillRunningHint(vmID),
			context.Canceled)
	}

	fmt.Fprintf(e.Printer.ErrWriter(), i18n.T("\nReceived %s. Delete the VM %s? [y/N] ",
		"\nПолучен %s. Удалить ВМ %s? (y/д — да, Enter — нет) "), sig, vmID)
	var answer string
	fmt.Fscanln(confirm.Stdin, &answer)

	if confirm.IsYes(answer) {
		e.Printer.StepDone(i18n.T("Deleting VM...", "Удаление ВМ..."))
		// A VM still being created cannot be deleted yet: wait as destroy
		// does instead of leaving it behind (QA H2).
		deleteCtx, cancel := context.WithTimeout(context.Background(), e.timings().DeletableWaitTimeout+time.Minute)
		defer cancel()
		if err := e.deleteVMWhenDeletable(deleteCtx, vmID, ""); err != nil {
			e.Printer.Warning(i18n.Tf("Failed to delete VM: %v", "Не удалось удалить ВМ: %v", err))
		} else {
			e.Printer.StepDone(i18n.T("VM deleted", "ВМ удалена"))
			deleted = true
		}
	} else {
		e.Printer.Warning(i18n.Tf("VM %s left running.", "ВМ %s продолжает работать.", vmID))
	}

	return deleted, clerrors.Wrap(clerrors.CodeVMProvisionFailed,
		i18n.T("deployment interrupted by signal", "развёртывание прервано сигналом"),
		i18n.Tf("VM %s was created and may be billed; whether to delete it ('evo destroy') — ask the person.",
			"ВМ %s была создана и может тарифицироваться; удалять ли её ('evo destroy') — спросите человека.", vmID),
		context.Canceled)
}

// printVerifyResults outputs health check results.
func (e *Engine) printVerifyResults(results []verify.ProbeResult, ip string) {
	allHealthy := true
	for _, r := range results {
		if r.Healthy {
			e.Printer.StepDone(fmt.Sprintf(":%d -> %d (%s)", r.Port, r.StatusCode, r.Latency.Round(time.Millisecond)))
		} else {
			allHealthy = false
			msg := fmt.Sprintf(":%d -> %s", r.Port, i18n.T("UNHEALTHY", "НЕ ОТВЕЧАЕТ"))
			if r.Error != "" {
				msg += fmt.Sprintf(" (%s)", r.Error)
			}
			e.Printer.Warning(msg)
		}
	}
	if !allHealthy {
		e.Printer.Hint(i18n.T("Some health checks failed. Services may still be starting. Re-check with: curl http://",
			"Часть проверок не прошла. Возможно, сервисы ещё запускаются. Проверьте ещё раз: curl http://") + ip + i18n.T(":<port>/", ":<порт>/"))
	}
}

// CreateBootFIP, WaitBootFIP and ReleaseBootFIP give the MCP provision tool
// the same public-IP-at-create path as deploy. The bool reports whether this
// call itself created the returned floating IP (true only after POST); callers
// must only roll back a floating IP when created is true.
func (e *Engine) CreateBootFIP(ctx context.Context, projectID, azID, vmName string, sf *state.File) (*provision.FloatingIP, bool, error) {
	return e.createBootFIP(ctx, projectID, azID, vmName, sf, nil)
}

// CreateBootFIPWithSave is CreateBootFIP with a persistence callback invoked
// before POST /floating-ips and immediately after the created ID is known.
func (e *Engine) CreateBootFIPWithSave(ctx context.Context, projectID, azID, vmName string, sf *state.File, save func() error) (*provision.FloatingIP, bool, error) {
	return e.createBootFIP(ctx, projectID, azID, vmName, sf, save)
}

// WaitBootFIP: see CreateBootFIP.
func (e *Engine) WaitBootFIP(ctx context.Context, fip *provision.FloatingIP, vmID, projectID string) (ip, fipID string, err error) {
	return e.confirmHeldFIP(ctx, fip, vmID, projectID)
}

// ReleaseBootFIP: see CreateBootFIP. The error says the FIP was NOT
// released and is billed: the MCP answer names it, where the warning would
// reach only the server's stderr (final audit; Qwen review of PR #89).
func (e *Engine) ReleaseBootFIP(fip *provision.FloatingIP, projectID string) error {
	return e.releaseBootFIP(fip, projectID)
}

func sameVMID(a, b string) bool {
	return projectscope.SameResourceID(a, b)
}

func isVMStatusGone(status string) bool {
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "DELETED", "ERASED":
		return true
	}
	return false
}

// listedVMInProject checks the complete project VM list for vmID using
// case-insensitive ID matching. It returns the matching live/deleting VM when
// present, confirmedAbsent=true only when the full list succeeded and every
// row carried a valid unique ID without matching vmID, or a non-nil listErr
// when the state could not be verified.
func (e *Engine) listedVMInProject(ctx context.Context, projectID, vmID string) (listed *provision.VM, confirmedAbsent bool, listErr error) {
	if projectID == "" || e.Cloud == nil {
		return nil, false, nil
	}
	targetID := strings.TrimSpace(vmID)
	if targetID == "" {
		return nil, false, nil
	}
	vms, err := e.Cloud.ListVMsInProject(pager.InventoryRead(ctx), projectID)
	if err != nil {
		return nil, false, err
	}
	targetIsUUID := projectscope.IsUUID(targetID)
	valid := true
	seen := make(map[string]bool, len(vms))
	for _, v := range vms {
		if v == nil {
			valid = false
			continue
		}
		if !v.MatchesProject(projectID) {
			continue
		}
		rawID := strings.TrimSpace(v.ID)
		if rawID == "" || (targetIsUUID && !projectscope.IsUUID(rawID)) {
			valid = false
		} else {
			canon := projectscope.CanonicalResourceIDKey(rawID)
			if seen[canon] {
				valid = false
			} else {
				seen[canon] = true
			}
		}
		if sameVMID(rawID, targetID) && !isVMStatusGone(v.Status) {
			return v, false, nil
		}
	}
	if !valid {
		return nil, false, clerrors.New(clerrors.CodeAPIError, i18n.T("The project's VM list is incomplete.", "Список ВМ проекта неполон."), "")
	}
	return nil, true, nil
}

// ListedVMInProject checks the complete project VM list for vmID using
// case-insensitive ID matching. It returns the matching live/deleting VM when
// present, or confirmedAbsent=true only when the full list succeeded and every
// row carried a valid unique ID without matching vmID.
func (e *Engine) ListedVMInProject(ctx context.Context, projectID, vmID string) (listed *provision.VM, confirmedAbsent bool) {
	listed, confirmedAbsent, _ = e.listedVMInProject(ctx, projectID, vmID)
	return listed, confirmedAbsent
}

type verifyVMGoneProjectKey struct{}

// waitVMGone polls until the VM is not found, ctx ends or DestroyPollTimeout
// passes. When ctx carries a project ID from WaitVMGoneInProject, a 404 from
// GetVM is accepted only after the complete project VM list also omits vmID.
// A conflicting VM identity stops the wait and any further cleanup.
func (e *Engine) waitVMGone(ctx context.Context, vmID string) (gone bool, lastStatus string, err error) {
	verifyProject, _ := ctx.Value(verifyVMGoneProjectKey{}).(string)
	t := e.timings()
	deadline := time.Now().Add(t.DestroyPollTimeout)
	for ctx.Err() == nil && time.Now().Before(deadline) {
		vm, err := e.CheckedVM(ctx, vmID)
		// A rejected read says nothing about whether DELETE succeeded.
		// A bad request will not recover by polling the same URL.
		if provision.IsVMIDMismatch(err) || provision.HTTPStatus(err) == http.StatusBadRequest {
			return false, lastStatus, err
		}
		if err != nil {
			var ce *clerrors.CLIError
			if stderrors.As(err, &ce) && ce.Code == clerrors.CodeVMNotFound {
				if verifyProject == "" {
					return true, lastStatus, nil
				}
				listed, confirmedAbsent := e.ListedVMInProject(ctx, verifyProject, vmID)
				if confirmedAbsent {
					return true, lastStatus, nil
				}
				if listed != nil && listed.Status != "" && listed.Status != lastStatus {
					lastStatus = listed.Status
					e.Printer.Step(0, 0, i18n.Tf("VM %s: %s, waiting until it is deleted…", "ВМ %s: %s, жду, пока она удалится…", vmID, strconv.Quote(listed.Status)))
				}
			}
		} else if vm != nil && vm.Status != "" && vm.Status != lastStatus {
			// The wait says the VM's state when it changes (CLAUDE.md §6,
			// axis 2), not only that time passes.
			lastStatus = vm.Status
			e.Printer.Step(0, 0, i18n.Tf("VM %s: %s, waiting until it is deleted…", "ВМ %s: %s, жду, пока она удалится…", vmID, strconv.Quote(vm.Status)))
		}
		select {
		case <-ctx.Done():
			return false, lastStatus, nil
		case <-time.After(t.DestroyPollInterval):
		}
	}
	return false, lastStatus, nil
}

// WaitVMGoneInProject polls until GetVM confirms the VM is not found and, when
// projectID is non-empty, the complete project VM list also confirms the VM is
// absent. When the project list still reports the VM or cannot be verified
// completely while GetVM returns 404, deletion remains unconfirmed.
func (e *Engine) WaitVMGoneInProject(ctx context.Context, projectID, vmID string) (gone bool, lastStatus string, err error) {
	if projectID != "" {
		ctx = context.WithValue(ctx, verifyVMGoneProjectKey{}, projectID)
	}
	return e.waitVMGone(ctx, vmID)
}

// ReleaseFloatingIP releases the FIP with the ID stored in the receipt,
// retrying while the platform still
// reports it attached to a just-deleted VM. Nothing to release is nil.
func (e *Engine) ReleaseFloatingIP(ctx context.Context, rec *state.DeploymentRecord, primaryIfaceID ...string) error {
	return e.releaseFloatingIP(ctx, rec, primaryIfaceID...)
}

// IsNotDeletableYet reports a 409/422 from deleting a VM that is still
// being created or changing state.
func IsNotDeletableYet(err error) bool { return isNotDeletableYet(err) }
