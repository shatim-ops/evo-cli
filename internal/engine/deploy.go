// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"bytes"
	"context"
	crand "crypto/rand"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"net"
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
	e.until, e.boundFrom, e.phase, e.decided = opts.Until, time.Now(), "", false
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
	isNewDeploy := existing == nil
	// Another project's compose file is never sent to this VM (D62).
	w, err := e.composeCheckTarget(existing, opts.ComposeFile, reconciledMatch != nil)
	if err != nil {
		return err
	}
	if w != "" {
		e.Printer.Warning(w)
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
	// One directory holds one deployment: never send this compose file to
	// a VM of another project, nor open its ports there.
	if e.DeploymentView == nil && !isNewDeploy && existing.ProjectID != "" && e.Config.ProjectID != "" && existing.ProjectID != e.Config.ProjectID {
		return clerrors.New(clerrors.CodeConfigInvalid,
			i18n.Tf("this directory already has deployment %s in project %s, not in %s",
				"в этом каталоге уже есть развёртывание %s в проекте %s, а не в %s", existing.ID, existing.ProjectID, e.Config.ProjectID),
			i18n.Tf("Update it with --project-id %s; to deploy to the new project instead, ask the person whether to delete it first ('evo destroy').",
				"Обновите его с --project-id %s; чтобы развернуть в новом проекте, спросите человека, удалить ли его сначала ('evo destroy').", existing.ProjectID))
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
		if opts.Result != nil {
			*opts.Result = DeployResult{Record: *existing, Action: "unchanged"}
		}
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
		// Port 22 from here, before the question (M2): the update uploads
		// over SSH and would wait for it after consent.
		var shownRedeployFIP *FIPChoice
		var shownHeldSig string
		var shownLostAsk string
		previewRec := *existing
		if opts.Gate == nil && (opts.DryRun || !opts.Yes) && !needsFloatingIP(existing) && existing.FloatingIPID != "" {
			snap := e.InspectHeldFIP(ctx, existing.FloatingIPID, existing.VMID, existing.VMIP)
			shownHeldSig = snap.Sig()
			if snap.Checked && snap.IPAddress != "" {
				previewRec.VMIP = snap.IPAddress
			}
		}
		probed, reach := e.ReachSSH(ctx, previewRec.VMIP)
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
			if wantHeldSig != "" && !snap.MatchesSig(wantHeldSig) {
				return ErrDeployTargetChanged
			}
			if snap.Checked && snap.IPAddress != "" {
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
	if opts.Result != nil {
		action := "updated"
		if isNewDeploy {
			action = "created"
		}
		defer func() { *opts.Result = DeployResult{Record: rec, Action: action} }()
	}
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
		rec = e.withNames(ctx, *existing, nil, true)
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
		rec.UpdatedAt = time.Now()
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
		}
		needStrictFIP := reconciledMatch != nil || rec.FloatingIPUnconfirmed || rec.SSHHostKeyFingerprint == ""
		if rec.FloatingIPID != "" && (needStrictFIP || existing.Status == "creating") {
			pin := heldFIPPin{
				sig: wantHeldSig,
				beforeAttach: func() error {
					return reloadUpdateState(true)
				},
			}
			if wantHeldSig != "" && rec.VMIP != "" {
				pin.ip = rec.VMIP
			}
			heldCtx := context.WithValue(ctx, heldFIPPinKey{}, pin)
			publicIP, fipID, ferr := e.confirmHeldFIP(heldCtx, &provision.FloatingIP{ID: rec.FloatingIPID, IPAddress: rec.VMIP}, rec.VMID, e.projectOf(&rec))
			if ferr == nil && publicIP != "" {
				rec.VMIP = publicIP
			} else if rec.VMIP == "" && publicIP != "" {
				rec.VMIP = publicIP
			}
			if fipID != "" {
				rec.FloatingIPID = fipID
			}
			// Keep FloatingIPUnconfirmed set until the first successful SSH
			// connection persists the host key fingerprint so an interruption
			// before SSH re-verifies floating IP ownership on retry.
			if needStrictFIP || ferr != nil {
				rec.FloatingIPUnconfirmed = true
			}
			rec.UpdatedAt = time.Now()
			if pendingReconcile != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if stderrors.Is(ferr, ErrDeployTargetChanged) || isAuthLookupErr(ferr) {
					return ferr
				}
				if wantHeldSig != "" {
					if ferr != nil {
						return ferr
					}
					if publicIP == "" {
						return heldFIPUnconfirmedErr(rec.FloatingIPID, rec.VMID,
							fmt.Sprintf("floating IP %q address for VM %q could not be confirmed before SSH", rec.FloatingIPID, rec.VMID),
							fmt.Sprintf("адрес floating IP %q для ВМ %q не подтверждён перед SSH", rec.FloatingIPID, rec.VMID), nil)
					}
				}
				if rerr := reloadUpdateState(true); rerr != nil {
					return rerr
				}
				if err := e.commitReconciledDeploy(stateFile, statePath, rec, pendingReconcile.attempt); err != nil {
					return err
				}
				pendingReconcile = nil
				if ferr != nil {
					return ferr
				}
				if publicIP == "" {
					return heldFIPUnconfirmedErr(rec.FloatingIPID, rec.VMID,
						fmt.Sprintf("floating IP %q address for VM %q could not be confirmed before SSH", rec.FloatingIPID, rec.VMID),
						fmt.Sprintf("адрес floating IP %q для ВМ %q не подтверждён перед SSH", rec.FloatingIPID, rec.VMID), nil)
				}
			} else {
				if stderrors.Is(ferr, ErrDeployTargetChanged) || isAuthLookupErr(ferr) {
					return ferr
				}
				if ferr == nil && ctx.Err() == nil && publicIP != "" {
					if rerr := reloadUpdateState(true); rerr != nil {
						return rerr
					}
				}
				stateFile.UpsertDeployment(rec)
				_ = state.Write(statePath, stateFile)
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if ferr != nil {
					return ferr
				}
				if publicIP == "" {
					return heldFIPUnconfirmedErr(rec.FloatingIPID, rec.VMID,
						fmt.Sprintf("floating IP %q address for VM %q could not be confirmed before SSH", rec.FloatingIPID, rec.VMID),
						fmt.Sprintf("адрес floating IP %q для ВМ %q не подтверждён перед SSH", rec.FloatingIPID, rec.VMID), nil)
				}
			}
		} else if needStrictFIP && rec.VMIP != "" {
			fipID, ferr := e.verifyVMIPReadOnly(ctx, rec.VMID, rec.VMIP)
			if ferr == nil && fipID != "" && rec.FloatingIPID == "" && !rec.FloatingIPExternal {
				rec.FloatingIPID = fipID
			}
			rec.FloatingIPUnconfirmed = true
			rec.UpdatedAt = time.Now()
			if pendingReconcile != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if ferr != nil {
					return ferr
				}
				if rerr := reloadUpdateState(true); rerr != nil {
					return rerr
				}
				if err := e.commitReconciledDeploy(stateFile, statePath, rec, pendingReconcile.attempt); err != nil {
					return err
				}
				pendingReconcile = nil
			} else {
				if isAuthLookupErr(ferr) {
					return ferr
				}
				if ferr == nil && ctx.Err() == nil {
					if rerr := reloadUpdateState(true); rerr != nil {
						return rerr
					}
				}
				stateFile.UpsertDeployment(rec)
				_ = state.Write(statePath, stateFile)
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if ferr != nil {
					return ferr
				}
			}
		}
		if rec.VMIP == "" && rec.VMID != "" {
			// The floating IP failed on an earlier run: try again instead
			// of failing on "no public IP" on every re-run.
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
			fipCtx := withFIPConsentHooks(ctx, approvedLostAsk, beforeWrite, reloadState)
			ferr := e.recoverFloatingIP(fipCtx, &rec, stateFile, statePath)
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
			if !committed {
				if ferr != nil {
					return ferr
				}
				if !fipVerified {
					return clerrors.New(clerrors.CodeVMProvisionFailed,
						i18n.T("VM has no public IP address", "у ВМ нет внешнего IP-адреса"),
						i18n.T("Floating IP assignment failed. Check Cloud.ru console and assign a floating IP manually.",
							"Не удалось привязать floating IP. Проверьте ВМ в консоли Cloud.ru и привяжите floating IP вручную."))
				}
				if pendingReconcile != nil {
					if err := e.commitReconciledDeploy(stateFile, statePath, rec, pendingReconcile.attempt); err != nil {
						return err
					}
					pendingReconcile = nil
				}
			}
			if rec.FloatingIPID != "" {
				rs, rp, cp, _ := e.deployAddressState(stateFile, e.projectOf(&rec))
				floatingip.ForgetByID(rs, rp, rec.FloatingIPID)
				cp()
			}
			stateFile.UpsertDeployment(rec)
			_ = state.Write(statePath, stateFile)
			if ferr != nil {
				return ferr
			}
			if rec.VMIP == "" {
				return clerrors.New(clerrors.CodeVMProvisionFailed,
					i18n.T("VM has no public IP address", "у ВМ нет внешнего IP-адреса"),
					i18n.T("Floating IP assignment failed. Check Cloud.ru console and assign a floating IP manually.",
						"Не удалось привязать floating IP. Проверьте ВМ в консоли Cloud.ru и привяжите floating IP вручную."))
			}
		}
		// An earlier run may have stopped before the ports were opened, or
		// the compose file publishes new ones: open what is missing. Records
		// from before security_group_id existed have no group to open in.
		if rec.SecurityGroupID != "" {
			e.openPorts(ctx, e.projectOf(&rec), rec.SecurityGroupID, project.Ports, project.UDPPorts, opts.Cidr, &rec)
			stateFile.UpsertDeployment(rec)
			_ = state.Write(statePath, stateFile)
		}
		e.Printer.StepDone(i18n.Tf("VM %s at %s", "ВМ %s, адрес %s", vmText(&rec), rec.VMIP))
	}

	// Step 4: Deploy — SSH connect, upload, compose up.
	e.Printer.Step(4, totalSteps, i18n.T("Deploying application...", "Развёртывание приложения..."))

	if rec.VMIP == "" {
		return clerrors.New(clerrors.CodeVMProvisionFailed,
			i18n.T("VM has no public IP address", "у ВМ нет внешнего IP-адреса"),
			i18n.T("Floating IP assignment failed. Check Cloud.ru console and assign a floating IP manually.",
				"Не удалось привязать floating IP. Проверьте ВМ в консоли Cloud.ru и привяжите floating IP вручную."))
	}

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
		rec.UpdatedAt = time.Now()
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
	rec.UpdatedAt = time.Now()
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
			rec.UpdatedAt = time.Now()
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
		rec.UpdatedAt = time.Now()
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
		err = fmt.Errorf("exit status %d", st.Exit)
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
		rec.UpdatedAt = time.Now()
		stateFile.UpsertDeployment(rec)
		return e.writeDecided(statePath, stateFile, ce)
	}
	e.Printer.StepDone(i18n.T("Application deployed", "Приложение развёрнуто"))

	// Update state to running: compose up finished with this file.
	rec.Status, rec.ComposeHash, rec.DeployedHash = "running", project.Hash, project.Hash
	rec.UpdatedAt = time.Now()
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
		otherProject := existing.ProjectID != "" && e.Config.ProjectID != "" && existing.ProjectID != e.Config.ProjectID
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
	vms, err := e.Cloud.ListVMsInProject(ctx, projectID)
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
			since = time.Now().Add(-24 * time.Hour)
		}
		found := provision.MatchCreatedVM(vms, vmName, since, a.Description)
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
		createdAt = time.Now()
	}
	creator := a.CreatedBy
	if creator == nil {
		creator = e.Maker()
	}
	status := "creating"
	if provision.VMFailed(vm.Status) {
		status = "error"
	}
	rec := state.DeploymentRecord{
		ID:                    vm.ID,
		VMID:                  vm.ID,
		VMIP:                  firstNonEmpty(vm.PublicIP, a.FloatingIP),
		FloatingIPID:          a.FloatingIPID,
		FloatingIPOwned:       a.FloatingIPID != "",
		FloatingIPUnconfirmed: a.FloatingIPID != "",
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
		UpdatedAt:             time.Now(),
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
		return state.DeploymentRecord{}, err
	}
	if want := opts.ExpectedTarget; want != nil && want.Action == "create" {
		if want.SubnetID != network.SubnetID || want.SecurityGroupID != network.SecurityGroupID {
			return state.DeploymentRecord{}, ErrDeployTargetChanged
		}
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
		proceed, err = opts.Gate(context.WithValue(ctx, deployNetworkKey{}, network), nil)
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

	createStart := time.Now()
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
		CreatedAt:         time.Now(),
		UpdatedAt:         time.Now(),
	}
	if vm.Name != "" {
		rec.VMName = vm.Name
	}
	if bootFIP != nil {
		// Recorded at once: destroy releases it even if deploy stops here.
		// Kept unconfirmed until first SSH succeeds and records the host key.
		rec.FloatingIPID = bootFIP.ID
		rec.FloatingIPOwned = true
		rec.VMIP = bootFIP.IPAddress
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
	if err := state.Write(statePath, stateFile); err != nil {
		// The VM exists and is billed; without its ID here nothing would
		// point to it.
		return rec, clerrors.Wrap(clerrors.CodeVMProvisionFailed,
			i18n.Tf("VM %s was created, but the state file could not be saved", "ВМ %s создана, но файл state не удалось сохранить", strconv.Quote(vm.ID)),
			i18n.Tf("VM %s is running and billed. Delete it in the Cloud.ru console, or fix the state file problem and record it there.",
				"ВМ %s работает и тарифицируется. Удалите её в консоли Cloud.ru или устраните проблему с файлом state и запишите ВМ туда.", strconv.Quote(vm.ID)),
			e.deployStateError(err))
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
	pollDeadline := time.After(t.VMPollTimeout)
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
			gone, _ := e.waitVMGone(rctx, vm.ID)
			ferr := e.releaseFloatingIP(rctx, &rec)
			if !gone && ferr == nil {
				// Deletion accepted but not confirmed: keep the record, or
				// a VM stuck in deleting would be billed without a trace.
				ferr = stderrors.New(i18n.Tf("deletion of VM %s is not confirmed yet; ask the person whether to finish it ('evo destroy')",
					"удаление ВМ %s ещё не подтверждено; спросите человека, завершить ли его ('evo destroy')", strconv.Quote(vm.ID)))
			}
			if ferr != nil {
				e.Printer.Warning(ferr.Error())
				rec.Status = "destroying"
				rec.UpdatedAt = time.Now()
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
	var bound <-chan time.Time
	if !e.until.IsZero() {
		bound = time.After(time.Until(e.until))
	}
	vmState := "creating"
	for {
		select {
		case sig := <-sigCh:
			return interrupted(sig.String())
		case <-bound:
			return rec, &InProgress{Phase: "vm", Detail: vmState}
		case <-pollDeadline:
			return rec, clerrors.New(clerrors.CodeVMProvisionFailed,
				i18n.Tf("VM %s did not become active within %s; it is still being created and is billed", "ВМ %s не стала активной за %s; она продолжает создаваться и оплачивается", strconv.Quote(vm.ID), t.VMPollTimeout),
				vmGetTimeoutHint(vm.ID))
		case <-wait.C():
			wait.Show()
		case <-pollTick:
			updated, err := e.Cloud.GetVM(ctx, vm.ID)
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
				if bootFIP != nil {
					publicIP, fipID, err = e.confirmHeldFIP(ctx, bootFIP, vm.ID, projectID)
				} else {
					var assigned AssignedFIP
					assigned, err = e.assignFloatingIP(context.WithValue(ctx, strictHeldFIPKey{}, true), vm.ID, rec.VMName, provision.DefaultBootFIPName(rec.VMName), projectID, region, stateFile, statePath)
					publicIP, fipID, fipExternal = assigned.IP, assigned.ID, assigned.External
				}
				if _, changed := AsFIPChoiceChanged(err); changed {
					rec.Status = "provisioned"
					rec.UpdatedAt = time.Now()
					stateFile.UpsertDeployment(rec)
					_ = state.Write(statePath, stateFile)
					return rec, err
				}
				if _, lost := floatingip.AsLost(err); lost {
					// The VM is recorded with the mark of its address, and
					// the call stops: no second address is reserved for it.
					rec.Status = "provisioned"
					rec.UpdatedAt = time.Now()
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
					rec.UpdatedAt = time.Now()
					stateFile.UpsertDeployment(rec)
					_ = state.Write(statePath, stateFile)
					return rec, err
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
					rec.FloatingIPID = fipID
					rec.FloatingIPOwned = fipID != ""
					rec.FloatingIPExternal = false
					if bootFIP != nil || err != nil {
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
				rec.UpdatedAt = time.Now()
				stateFile.UpsertDeployment(rec)
				_ = state.Write(statePath, stateFile)
				if ctx.Err() != nil {
					return rec, ctx.Err()
				}
				if err != nil {
					if isHeldFIPUnconfirmed(err) || isAuthLookupErr(err) || bootFIP != nil || publicIP != "" {
						return rec, err
					}
					e.Printer.Warning(i18n.Tf("floating IP: %v", "floating IP не назначен: %v", err))
					// Continue without confirmed public IP — user can assign manually.
				}
				if publicIP != "" {
					e.Printer.StepDone(i18n.Tf("Public IP: %s", "Внешний IP: %s", publicIP))
				}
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
				rec.UpdatedAt = time.Now()
				stateFile.UpsertDeployment(rec)
				// The record says the VM failed: so does the answer, whenever
				// the bound comes (FB171-4).
				return rec, e.writeDecided(statePath, stateFile, clerrors.New(clerrors.CodeVMProvisionFailed,
					i18n.Tf("VM %s entered state %s", "ВМ %s перешла в состояние %s", strconv.Quote(vm.ID), strconv.Quote(updated.Status)),
					i18n.T("Check Cloud.ru console for details.", "Подробности — в консоли Cloud.ru.")))
			}
		case <-ctx.Done():
			// The CLI cancels ctx on the same SIGINT/SIGTERM that sigCh
			// receives, and select picks a ready case at random. Both cases
			// must lead to the same handling, or the VM may be left running
			// without a word.
			return interrupted("interrupt")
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
	strict, _ := ctx.Value(strictHeldFIPKey{}).(bool)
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
		if isAuthLookupErr(listErr) {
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
		if d, derr := e.Cloud.GetVMDetail(ctx, vmID); derr == nil && d != nil && (d.ID == "" || d.ID == vmID) {
			detail = d
		}
	}
	binding := resolveVMBoundFIP(detail, vmID, fips)
	if vmID != "" && binding.Ambiguous {
		return AssignedFIP{}, binding.AmbiguousErr(vmID)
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
			actual = FIPChoice{Name: f.Name, ID: f.ID, Reused: true}
		} else if binding.Attached != nil {
			actual = FIPChoice{Name: binding.Attached.Name, ID: binding.Attached.ID, Reused: true}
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
		actual := FIPChoice{Name: f.Name, ID: f.ID, Reused: true}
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
			if strict {
				if f.Available() {
					ip, id, err := e.attachToPrimary(ctx, f, vmID, projectID)
					return AssignedFIP{IP: ip, ID: id}, err
				}
				owned, foreign, derr := e.fipOwnedByVM(ctx, f, vmID, true)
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
				if owned && (f.State == "in_use" || f.State == "active") {
					ip := f.IPAddress
					if ip == "" {
						resolved, rerr := e.confirmFIPAddressOnVM(ctx, vmID, f.ID, "", false)
						if rerr != nil {
							return AssignedFIP{ID: f.ID}, rerr
						}
						ip = resolved
					}
					return AssignedFIP{IP: ip, ID: f.ID}, nil
				}
				ip, id, err := e.confirmHeldFIP(ctx, f, vmID, projectID)
				return AssignedFIP{IP: ip, ID: id}, err
			}
			if f.BoundToAny(matchIDs...) {
				return AssignedFIP{IP: f.IPAddress, ID: f.ID}, nil
			}
			ip, id, err := e.attachToPrimary(ctx, f, vmID, projectID)
			return AssignedFIP{IP: ip, ID: id}, err
		}
	}
	if ask == nil && vmID != "" && binding.Attached != nil {
		att := binding.Attached
		actual := FIPChoice{Name: att.Name, ID: att.ID, Reused: true}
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

type vmAttachedFIP struct {
	ID        string
	Name      string
	IPAddress string
	Card      *provision.FloatingIP
}

type vmFIPBindingResult struct {
	PrimaryIfaceID string
	IfaceIDs       []string
	Attached       *vmAttachedFIP
	Ambiguous      bool
	AmbiguousIDs   []string
	Conflict       bool
}

func (r vmFIPBindingResult) MatchIDs(vmID string) []string {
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

// AmbiguousFIPBindingError reports conflicting or multiple floating IP bindings
// observed on a VM. Callers must stop without attaching/creating a floating IP
// or proceeding to security group / running transitions.
type AmbiguousFIPBindingError struct {
	VMID   string
	Detail string
	err    error
}

func (e *AmbiguousFIPBindingError) Error() string { return e.err.Error() }
func (e *AmbiguousFIPBindingError) Unwrap() error { return e.err }

// AsAmbiguousFIPBinding unwraps AmbiguousFIPBindingError from err.
func AsAmbiguousFIPBinding(err error) (*AmbiguousFIPBindingError, bool) {
	var target *AmbiguousFIPBindingError
	return target, stderrors.As(err, &target)
}

func (r vmFIPBindingResult) AmbiguousErr(vmID string) error {
	detail := strings.Join(r.AmbiguousIDs, ", ")
	if detail == "" {
		detail = i18n.T("conflicting or multiple addresses", "конфликтующие или несколько адресов")
	}
	return &AmbiguousFIPBindingError{
		VMID:   vmID,
		Detail: detail,
		err: clerrors.New(clerrors.CodeAPIError,
			i18n.Tf("floating IP binding for VM %q is ambiguous (%s); no new floating IP was created",
				"привязка floating IP для ВМ %q неоднозначна (%s); новый floating IP не создан", vmID, detail),
			i18n.T("Check the VM interfaces and floating IPs before retrying.",
				"Проверьте интерфейсы ВМ и список floating IP перед повтором.")),
	}
}

func fipStateUsableForVM(st string) bool {
	st = strings.ToLower(strings.TrimSpace(st))
	return !provision.DeletingState(st) && st != "detaching" && !strings.HasPrefix(st, "error")
}

// resolveVMBoundFIP unifies already-attached floating IP detection across
// preview (InspectVMFloatingIPWithBase) and execution (giveFloatingIP /
// assignFloatingIP) using three signals: VM UUID on FIP cards, primary and
// VM interface UUIDs on FIP cards, and FloatingIP on VMDetail interfaces.
// Multiple distinct addresses or conflicting VM/NAT bindings mark Ambiguous.
func resolveVMBoundFIP(detail *provision.VMDetail, vmID string, fips []*provision.FloatingIP) vmFIPBindingResult {
	var res vmFIPBindingResult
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
		if f.IPAddress != "" && !f.OnNATGateway() && fipStateUsableForVM(f.EffectiveState()) {
			byIP[f.IPAddress] = append(byIP[f.IPAddress], f)
		}
	}

	var candidates []vmAttachedFIP
	addCandidate := func(c vmAttachedFIP) {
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
		if f == nil || !fipStateUsableForVM(f.EffectiveState()) {
			continue
		}
		if !f.BoundToAny(matchIDs...) {
			continue
		}
		if f.OnNATGateway() || (f.BoundVMID() != "" && vmID != "" && f.BoundVMID() != vmID) {
			res.Conflict = true
			res.Ambiguous = true
			if label := firstNonEmpty(f.ID, f.IPAddress, f.Name); label != "" {
				res.AmbiguousIDs = append(res.AmbiguousIDs, label)
			}
			continue
		}
		addCandidate(vmAttachedFIP{
			ID:        f.ID,
			Name:      f.Name,
			IPAddress: f.IPAddress,
			Card:      f,
		})
	}

	if detail != nil && (detail.ID == "" || vmID == "" || detail.ID == vmID) {
		for _, in := range detail.Interfaces {
			if in.FloatingIP == nil || !fipStateUsableForVM(in.FloatingIP.EffectiveState()) {
				continue
			}
			if in.FloatingIP.ID == "" && in.FloatingIP.IPAddress == "" && in.FloatingIP.Name == "" {
				continue
			}
			cand := vmAttachedFIP{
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
					cand.Name = firstNonEmpty(cand.Name, card.Name)
					cand.IPAddress = firstNonEmpty(cand.IPAddress, card.IPAddress)
					cand.Card = card
				}
			} else if cand.IPAddress != "" {
				matched := byIP[cand.IPAddress]
				if len(matched) > 1 {
					res.Ambiguous = true
					for _, card := range matched {
						res.AmbiguousIDs = append(res.AmbiguousIDs, firstNonEmpty(card.ID, card.IPAddress))
					}
					continue
				}
				if len(matched) == 1 {
					card := matched[0]
					if card.BoundVMID() != "" && vmID != "" && card.BoundVMID() != vmID {
						res.Conflict = true
						res.Ambiguous = true
						res.AmbiguousIDs = append(res.AmbiguousIDs, firstNonEmpty(card.ID, card.IPAddress))
						continue
					}
					cand.ID = card.ID
					cand.Name = firstNonEmpty(cand.Name, card.Name)
					cand.Card = card
				}
			}
			addCandidate(cand)
		}
	}

	if res.Conflict || len(candidates) > 1 {
		res.Ambiguous = true
		for _, c := range candidates {
			if label := firstNonEmpty(c.ID, c.IPAddress, c.Name); label != "" && !slices.Contains(res.AmbiguousIDs, label) {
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
		if err != nil || vmDetail == nil || (vmDetail.ID != "" && vmDetail.ID != vmID) {
			select {
			case <-ctx.Done():
				return "", "", ctx.Err()
			case <-time.After(t.IfacePollInterval):
				continue
			}
		}

		for _, iface := range vmDetail.Interfaces {
			if iface.Primary && iface.State == "created" {
				ifaceID = iface.ID
				readyDetail = vmDetail
				break
			}
		}
		if ifaceID != "" {
			break
		}

		// Also accept primary interface without state check as fallback.
		if attempt >= ifaceFallbackAttempt {
			for _, iface := range vmDetail.Interfaces {
				if iface.Primary {
					ifaceID = iface.ID
					readyDetail = vmDetail
					break
				}
			}
			if ifaceID != "" {
				break
			}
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
	postBinding := resolveVMBoundFIP(readyDetail, vmID, fips)
	if postBinding.Ambiguous {
		return "", "", postBinding.AmbiguousErr(vmID)
	}
	if postBinding.Attached != nil {
		att := postBinding.Attached
		actual := FIPChoice{Name: att.Name, ID: att.ID, Reused: true}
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
	var err error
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

	// Poll until floating IP is active.
	strict, _ := ctx.Value(strictHeldFIPKey{}).(bool)
	fipID := fip.ID
	for attempt := 0; attempt < 12; attempt++ {
		if strict {
			if !fipOwnerRefsConsistentWithVM(fip, vmID) {
				return fip.IPAddress, fipID, heldFIPUnconfirmedErr(fipID, vmID,
					fmt.Sprintf("floating IP %q has conflicting or foreign owner references, not VM %q", fipID, vmID),
					fmt.Sprintf("у floating IP %q обнаружены противоречивые или чужие ссылки владельца, а не ВМ %q", fipID, vmID), nil)
			}
			if fIf := rawRefID(fip.Interface); fIf != "" && fIf != ifaceID {
				return fip.IPAddress, fipID, heldFIPUnconfirmedErr(fipID, vmID,
					fmt.Sprintf("floating IP %q is attached to another interface, not to VM %q", fipID, vmID),
					fmt.Sprintf("floating IP %q привязан к другому интерфейсу, а не к ВМ %q", fipID, vmID), nil)
			}
		}
		if fip.State == "in_use" || fip.State == "active" {
			if !strict || fipConfirmedAttached(fip, vmID, ifaceID) {
				if strict && fip.IPAddress == "" {
					return "", fipID, heldFIPUnconfirmedErr(fipID, vmID,
						fmt.Sprintf("floating IP %q address for VM %q could not be confirmed before SSH", fipID, vmID),
						fmt.Sprintf("адрес floating IP %q для ВМ %q не подтверждён перед SSH", fipID, vmID), nil)
				}
				return fip.IPAddress, fipID, nil
			}
		}
		if attempt == 0 {
			report(i18n.T("Waiting for floating IP %s to attach...", "Ожидание привязки floating IP %s..."), fip.IPAddress)
		} else if attempt%fipProgressEvery == 0 {
			report(i18n.T("Still waiting for floating IP %s (state %q, %s)", "Всё ещё ждём floating IP %s (состояние %q, %s)"),
				fip.IPAddress, fip.State, elapsed())
		}
		select {
		case <-ctx.Done():
			return fip.IPAddress, fipID, ctx.Err()
		case <-time.After(t.FIPPollInterval):
		}
		updated, err := cloud.GetFloatingIP(ctx, fipID)
		if err != nil || updated == nil {
			continue
		}
		fip = updated
	}

	if strict {
		return fip.IPAddress, fipID, heldFIPUnconfirmedErr(fipID, vmID,
			fmt.Sprintf("floating IP %q (state %q) is not confirmed attached to VM %q", fipID, fip.State, vmID),
			fmt.Sprintf("привязка floating IP %q (состояние %q) к ВМ %q не подтверждена", fipID, fip.State, vmID), nil)
	}
	// Return whatever IP we got even if state isn't confirmed.
	report(i18n.T("Floating IP %s not confirmed after %s; continuing", "Привязка floating IP %s не подтвердилась за %s; продолжаем"),
		fip.IPAddress, elapsed())
	return fip.IPAddress, fipID, nil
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
		if isAuthLookupErr(fipErr) {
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

// confirmHeldFIP positively verifies that a held/boot floating IP is attached
// to vmID (or one of vmID's interfaces) before SSH/upload. If it is free, it
// attaches it to vmID's primary interface. Any read failure, attach failure,
// transitional state, NAT binding, foreign binding, or unverified in_use state
// returns an error so deploy stops with 0 SSH connects and 0 uploads while
// keeping the deployment resumable.
func (e *Engine) confirmHeldFIP(ctx context.Context, fip *provision.FloatingIP, vmID, projectID string) (string, string, error) {
	return e.waitBootFIP(context.WithValue(ctx, strictHeldFIPKey{}, true), fip, vmID, projectID)
}

func rawRefID(raw json.RawMessage) string {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" || s == "{}" || s == "[]" || s == `""` {
		return ""
	}
	var str string
	if json.Unmarshal(raw, &str) == nil {
		return strings.TrimSpace(str)
	}
	var obj struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(raw, &obj) == nil {
		return strings.TrimSpace(obj.ID)
	}
	return ""
}

// fipOwnerRefsConsistentWithVM reports whether every structural owner reference
// on a floating IP card (nat_gateway, vm, interface.vm_id, interface.vm,
// interface.nat_gateway) is consistent with vmID and free of foreign or
// conflicting owners.
func fipOwnerRefsConsistentWithVM(f *provision.FloatingIP, vmID string) bool {
	if f == nil || vmID == "" {
		return false
	}
	if f.OnNATGateway() {
		return false
	}
	if !isEmptyRawMsg(f.VM) && rawRefID(f.VM) != vmID {
		return false
	}
	if !ifaceRefsConsistentWithVM(f.Interface, vmID) {
		return false
	}
	return true
}

// fipConfirmedAttached reports whether f is in a confirmed attached state
// ("in_use" or "active"), has consistent structural owner references for vmID,
// and positively names vmID or expectedIfaceID as its owner.
func fipConfirmedAttached(f *provision.FloatingIP, vmID, expectedIfaceID string) bool {
	if !fipOwnerRefsConsistentWithVM(f, vmID) {
		return false
	}
	if !isConfirmedFIPState(f.State) || f.State == "down" {
		return false
	}
	if rawRefID(f.VM) == vmID {
		return true
	}
	if expectedIfaceID != "" && rawRefID(f.Interface) == expectedIfaceID {
		return true
	}
	return false
}

// ifaceFIPConsistent reports whether a VM interface's embedded floating_ip
// object is in a confirmed attached state and agrees with f's ID and IP address
// when both sides supply them.
func ifaceFIPConsistent(ifaceFIP *provision.IfaceFloatingIP, f *provision.FloatingIP) bool {
	if ifaceFIP == nil {
		return true
	}
	if !isConfirmedFIPState(ifaceFIP.State) {
		return false
	}
	if f != nil && f.ID != "" && ifaceFIP.ID != "" && ifaceFIP.ID != f.ID {
		return false
	}
	if f != nil && f.IPAddress != "" && ifaceFIP.IPAddress != "" && ifaceFIP.IPAddress != f.IPAddress {
		return false
	}
	return true
}

func (e *Engine) fipOwnedByVM(ctx context.Context, f *provision.FloatingIP, vmID string, strict bool) (owned bool, foreign bool, detailErr error) {
	if f == nil || vmID == "" {
		return false, false, nil
	}
	if !fipOwnerRefsConsistentWithVM(f, vmID) {
		return false, true, nil
	}
	if fVMID := rawRefID(f.VM); fVMID != "" {
		return true, false, nil
	}
	fIfaceID := rawRefID(f.Interface)
	if fIfaceID == "" && !strict {
		if f.Bound() {
			return false, true, nil
		}
		return false, false, nil
	}
	detail, err := e.Cloud.GetVMDetail(ctx, vmID)
	if err != nil {
		return false, false, err
	}
	if detail != nil {
		if detail.ID != "" && detail.ID != vmID {
			return false, true, nil
		}
		if fIfaceID != "" {
			for _, iface := range detail.Interfaces {
				if iface.ID == fIfaceID {
					if iface.FloatingIP != nil && !ifaceFIPConsistent(iface.FloatingIP, f) {
						return false, false, nil
					}
					return true, false, nil
				}
			}
			return false, true, nil
		}
		for _, iface := range detail.Interfaces {
			if iface.FloatingIP != nil && iface.FloatingIP.ID != "" && iface.FloatingIP.ID == f.ID && ifaceFIPConsistent(iface.FloatingIP, f) {
				return true, false, nil
			}
		}
	}
	if f.Bound() {
		return false, true, nil
	}
	return false, false, nil
}

type heldFIPUnconfirmedError struct {
	err error
}

func (e *heldFIPUnconfirmedError) Error() string { return e.err.Error() }
func (e *heldFIPUnconfirmedError) Unwrap() error { return e.err }

func isHeldFIPUnconfirmed(err error) bool {
	var target *heldFIPUnconfirmedError
	return stderrors.As(err, &target)
}

func heldFIPUnconfirmedErr(fipID, vmID, msgEN, msgRU string, cause error) error {
	if isAuthLookupErr(cause) {
		return cause
	}
	hint := i18n.T("The deployment record was kept so you can resume 'evo deploy' once the floating IP binding is confirmed (or inspect with 'evo vpc fips').",
		"Запись развёртывания сохранена: повторите 'evo deploy', когда привязка floating IP подтвердится (или проверьте 'evo vpc fips').")
	if cause != nil {
		return &heldFIPUnconfirmedError{err: clerrors.Wrap(clerrors.CodeVMProvisionFailed, i18n.T(msgEN, msgRU), hint, cause)}
	}
	return &heldFIPUnconfirmedError{err: clerrors.New(clerrors.CodeVMProvisionFailed, i18n.T(msgEN, msgRU), hint)}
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
// fipID on vmID by inspecting vmID's current network interfaces. When
// requireExpected is true (read-only verification of a fixed target address),
// the confirmed interface address must equal expectedIP.
func (e *Engine) confirmFIPAddressOnVM(ctx context.Context, vmID, fipID, expectedIP string, requireExpected bool) (string, error) {
	if vmID == "" || (requireExpected && expectedIP == "") {
		return "", heldFIPUnconfirmedErr(fipID, vmID,
			fmt.Sprintf("floating IP %q address for VM %q could not be confirmed before SSH", fipID, vmID),
			fmt.Sprintf("адрес floating IP %q для ВМ %q не подтверждён перед SSH", fipID, vmID), nil)
	}
	detail, err := e.Cloud.GetVMDetail(ctx, vmID)
	if err != nil {
		return "", heldFIPUnconfirmedErr(fipID, vmID,
			fmt.Sprintf("could not confirm floating IP %q address on VM %q before SSH", fipID, vmID),
			fmt.Sprintf("не удалось подтвердить адрес floating IP %q на ВМ %q перед SSH", fipID, vmID), err)
	}
	if detail == nil || (detail.ID != "" && detail.ID != vmID) {
		return "", heldFIPUnconfirmedErr(fipID, vmID,
			fmt.Sprintf("floating IP %q address for VM %q could not be confirmed before SSH", fipID, vmID),
			fmt.Sprintf("адрес floating IP %q для ВМ %q не подтверждён перед SSH", fipID, vmID), nil)
	}
	var matched string
	for _, iface := range detail.Interfaces {
		if iface.FloatingIP == nil || iface.FloatingIP.IPAddress == "" {
			continue
		}
		if !isConfirmedFIPState(iface.FloatingIP.State) {
			continue
		}
		if fipID != "" && iface.FloatingIP.ID != "" && iface.FloatingIP.ID != fipID {
			continue
		}
		if requireExpected {
			if iface.FloatingIP.IPAddress == expectedIP {
				return expectedIP, nil
			}
			if pin, ok := ctx.Value(heldFIPPinKey{}).(heldFIPPin); ok && pin.ip != "" && (fipID == "" || iface.FloatingIP.ID == "" || iface.FloatingIP.ID == fipID) {
				return "", ErrDeployTargetChanged
			}
			continue
		}
		if iface.FloatingIP.ID != "" && iface.FloatingIP.ID == fipID {
			return iface.FloatingIP.IPAddress, nil
		}
		if expectedIP != "" && iface.FloatingIP.IPAddress == expectedIP {
			return expectedIP, nil
		}
		if matched != "" && matched != iface.FloatingIP.IPAddress {
			return "", heldFIPUnconfirmedErr(fipID, vmID,
				fmt.Sprintf("floating IP %q address for VM %q is ambiguous before SSH", fipID, vmID),
				fmt.Sprintf("адрес floating IP %q для ВМ %q неоднозначен перед SSH", fipID, vmID), nil)
		}
		matched = iface.FloatingIP.IPAddress
	}
	if matched != "" && !requireExpected && expectedIP == "" {
		return matched, nil
	}
	return "", heldFIPUnconfirmedErr(fipID, vmID,
		fmt.Sprintf("floating IP %q address for VM %q could not be confirmed before SSH", fipID, vmID),
		fmt.Sprintf("адрес floating IP %q для ВМ %q не подтверждён перед SSH", fipID, vmID), nil)
}

// verifyHeldFIPReadOnly confirms via read-only cloud calls that fipID is
// currently attached to vmID (by structural VM ID or one of vmID's interfaces)
// and resolves to expectedIP before starting a first SSH connection without a
// stored host key fingerprint.
func (e *Engine) verifyHeldFIPReadOnly(ctx context.Context, fipID, vmID, expectedIP string) error {
	if fipID == "" || vmID == "" || expectedIP == "" {
		return heldFIPUnconfirmedErr(fipID, vmID,
			fmt.Sprintf("floating IP %q attachment to VM %q could not be confirmed before SSH", fipID, vmID),
			fmt.Sprintf("привязка floating IP %q к ВМ %q не подтверждена перед SSH", fipID, vmID), nil)
	}
	f, err := e.Cloud.GetFloatingIP(ctx, fipID)
	if err != nil {
		return heldFIPUnconfirmedErr(fipID, vmID,
			fmt.Sprintf("could not verify floating IP %q attachment to VM %q before SSH", fipID, vmID),
			fmt.Sprintf("не удалось проверить привязку floating IP %q к ВМ %q перед SSH", fipID, vmID), err)
	}
	if f == nil || (f.ID != "" && f.ID != fipID) {
		return heldFIPUnconfirmedErr(fipID, vmID,
			fmt.Sprintf("floating IP %q attachment to VM %q could not be confirmed before SSH", fipID, vmID),
			fmt.Sprintf("привязка floating IP %q к ВМ %q не подтверждена перед SSH", fipID, vmID), nil)
	}
	if f.OnNATGateway() {
		return heldFIPUnconfirmedErr(f.ID, vmID,
			fmt.Sprintf("floating IP %q is attached to a NAT gateway, not to VM %q", f.ID, vmID),
			fmt.Sprintf("floating IP %q привязан к NAT-шлюзу, а не к ВМ %q", f.ID, vmID), nil)
	}
	if strings.HasPrefix(f.State, "error") || f.State == "deleting" || f.Available() {
		return heldFIPUnconfirmedErr(f.ID, vmID,
			fmt.Sprintf("floating IP %q (state %q) is not attached to VM %q", f.ID, f.State, vmID),
			fmt.Sprintf("floating IP %q (состояние %q) не привязан к ВМ %q", f.ID, f.State, vmID), nil)
	}
	if f.IPAddress != "" && f.IPAddress != expectedIP {
		return heldFIPUnconfirmedErr(f.ID, vmID,
			fmt.Sprintf("floating IP %q now has address %q, not %q for VM %q", f.ID, f.IPAddress, expectedIP, vmID),
			fmt.Sprintf("floating IP %q теперь имеет адрес %q, а не %q для ВМ %q", f.ID, f.IPAddress, expectedIP, vmID), nil)
	}
	owned, foreign, derr := e.fipOwnedByVM(ctx, f, vmID, true)
	if derr != nil {
		return heldFIPUnconfirmedErr(f.ID, vmID,
			fmt.Sprintf("could not verify floating IP %q attachment to VM %q before SSH", f.ID, vmID),
			fmt.Sprintf("не удалось проверить привязку floating IP %q к ВМ %q перед SSH", f.ID, vmID), derr)
	}
	if foreign || !owned {
		return heldFIPUnconfirmedErr(f.ID, vmID,
			fmt.Sprintf("floating IP %q is not confirmed attached to VM %q", f.ID, vmID),
			fmt.Sprintf("привязка floating IP %q к ВМ %q не подтверждена", f.ID, vmID), nil)
	}
	if !isConfirmedFIPState(f.State) {
		return heldFIPUnconfirmedErr(f.ID, vmID,
			fmt.Sprintf("floating IP %q (state %q) is not confirmed attached to VM %q", f.ID, f.State, vmID),
			fmt.Sprintf("привязка floating IP %q (состояние %q) к ВМ %q не подтверждена", f.ID, f.State, vmID), nil)
	}
	if f.IPAddress == "" {
		if _, err := e.confirmFIPAddressOnVM(ctx, vmID, fipID, expectedIP, true); err != nil {
			return err
		}
	}
	return nil
}

// verifyVMIPReadOnly confirms via read-only VM interface inspection that ip is
// currently bound on one of vmID's interfaces when a pre-first-SSH record lacks
// FloatingIPID. Returns the verified floating IP ID if present on the interface.
func (e *Engine) verifyVMIPReadOnly(ctx context.Context, vmID, ip string) (string, error) {
	if vmID == "" || ip == "" {
		return "", heldFIPUnconfirmedErr("", vmID,
			fmt.Sprintf("public IP %q is not confirmed attached to VM %q before SSH", ip, vmID),
			fmt.Sprintf("привязка внешнего IP %q к ВМ %q не подтверждена перед SSH", ip, vmID), nil)
	}
	detail, err := e.Cloud.GetVMDetail(ctx, vmID)
	if err != nil {
		return "", heldFIPUnconfirmedErr("", vmID,
			fmt.Sprintf("could not verify public IP %q on VM %q before SSH", ip, vmID),
			fmt.Sprintf("не удалось проверить внешний IP %q на ВМ %q перед SSH", ip, vmID), err)
	}
	if detail != nil && (detail.ID == "" || detail.ID == vmID) {
		for _, iface := range detail.Interfaces {
			if iface.FloatingIP != nil && iface.FloatingIP.IPAddress == ip {
				if !isConfirmedFIPState(iface.FloatingIP.State) {
					continue
				}
				if iface.FloatingIP.ID != "" {
					if err := e.verifyHeldFIPReadOnly(ctx, iface.FloatingIP.ID, vmID, ip); err != nil {
						return "", err
					}
					return iface.FloatingIP.ID, nil
				}
				return "", nil
			}
			if iface.Type == "direct_ip" && iface.IPAddress == ip {
				return "", nil
			}
		}
	}
	return "", heldFIPUnconfirmedErr("", vmID,
		fmt.Sprintf("public IP %q is not confirmed attached to VM %q before SSH", ip, vmID),
		fmt.Sprintf("привязка внешнего IP %q к ВМ %q не подтверждена перед SSH", ip, vmID), nil)
}

// waitBootFIP waits for the FIP attached at creation to be in use. If the
// platform did not attach it, it is attached to the primary interface now.
func (e *Engine) waitBootFIP(ctx context.Context, fip *provision.FloatingIP, vmID, projectID string) (string, string, error) {
	strict, _ := ctx.Value(strictHeldFIPKey{}).(bool)
	pin, hasPin := ctx.Value(heldFIPPinKey{}).(heldFIPPin)
	pinnedIP := pin.ip
	wantHeldSig := pin.sig
	expectedIP := ""
	wantFIPID := ""
	if fip != nil {
		expectedIP = fip.IPAddress
		wantFIPID = fip.ID
	}
	t := e.timings()
	last := ""
	var observed *provision.FloatingIP
	var observedOwned bool
	var lastGetErr, lastDetailErr error
	for attempt := 0; attempt < 12; attempt++ {
		f, err := e.Cloud.GetFloatingIP(ctx, fip.ID)
		if err != nil {
			if strict && isAuthLookupErr(err) {
				if hasPin || clerrors.Reason(err) != clerrors.CodeAuthExpired || attempt > 0 {
					return fip.IPAddress, fip.ID, err
				}
				e.refreshTokenForRetry(ctx)
			}
			lastGetErr = err
			observed = nil
			observedOwned = false
		} else if f != nil {
			if strict && wantFIPID != "" && f.ID != "" && f.ID != wantFIPID {
				if pinnedIP != "" || wantHeldSig != "" {
					return fip.IPAddress, wantFIPID, ErrDeployTargetChanged
				}
				return fip.IPAddress, wantFIPID, heldFIPUnconfirmedErr(wantFIPID, vmID,
					fmt.Sprintf("floating IP %q attachment to VM %q could not be confirmed before SSH", wantFIPID, vmID),
					fmt.Sprintf("привязка floating IP %q к ВМ %q не подтверждена перед SSH", wantFIPID, vmID), nil)
			}
			if strict && pinnedIP != "" && f.IPAddress != "" && f.IPAddress != pinnedIP {
				return pinnedIP, firstNonEmpty(f.ID, wantFIPID), ErrDeployTargetChanged
			}
			if f.Name == "" {
				f.Name = fip.Name
			}
			lastGetErr = nil
			observed = f
			observedOwned = false
			fip = f
			if f.OnNATGateway() {
				return f.IPAddress, f.ID, heldFIPUnconfirmedErr(f.ID, vmID,
					fmt.Sprintf("floating IP %q is attached to a NAT gateway, not to VM %q", f.ID, vmID),
					fmt.Sprintf("floating IP %q привязан к NAT-шлюзу, а не к ВМ %q", f.ID, vmID), nil)
			}
			if strings.HasPrefix(f.State, "error") || f.State == "deleting" {
				return f.IPAddress, f.ID, heldFIPUnconfirmedErr(f.ID, vmID,
					fmt.Sprintf("floating IP %q is in state %q and not attached to VM %q", f.ID, f.State, vmID),
					fmt.Sprintf("floating IP %q находится в состоянии %q и не привязан к ВМ %q", f.ID, f.State, vmID), nil)
			}
			owned, foreign, derr := e.fipOwnedByVM(ctx, f, vmID, strict)
			if derr != nil {
				if strict && isAuthLookupErr(derr) {
					if hasPin || clerrors.Reason(derr) != clerrors.CodeAuthExpired || attempt > 0 {
						return f.IPAddress, f.ID, derr
					}
					e.refreshTokenForRetry(ctx)
				}
				lastDetailErr = derr
			} else {
				lastDetailErr = nil
			}
			if foreign {
				return f.IPAddress, f.ID, heldFIPUnconfirmedErr(f.ID, vmID,
					fmt.Sprintf("floating IP %q is attached to another resource, not to VM %q", f.ID, vmID),
					fmt.Sprintf("floating IP %q привязан к другому ресурсу, а не к ВМ %q", f.ID, vmID), nil)
			}
			observedOwned = owned
			if f.State == "in_use" || f.State == "active" {
				if owned || !strict {
					ip := f.IPAddress
					if strict && ip == "" {
						resolved, rerr := e.confirmFIPAddressOnVM(ctx, vmID, f.ID, expectedIP, pinnedIP != "")
						if rerr != nil {
							return "", f.ID, rerr
						}
						ip = resolved
					}
					return ip, f.ID, nil
				}
			}
		} else {
			observed = nil
			observedOwned = false
		}
		if fip.State != last {
			last = fip.State
			e.Printer.Step(0, 0, i18n.Tf("Floating IP %s: %s, waiting until it is attached to the VM…", "Floating IP %s: %s, жду, пока он привяжется к ВМ…", fip.IPAddress, strconv.Quote(fip.State)))
		}
		select {
		case <-ctx.Done():
			return fip.IPAddress, fip.ID, ctx.Err()
		case <-time.After(t.FIPPollInterval):
		}
	}
	if observed == nil && strict {
		return fip.IPAddress, fip.ID, heldFIPUnconfirmedErr(fip.ID, vmID,
			fmt.Sprintf("could not verify floating IP %q attachment to VM %q", fip.ID, vmID),
			fmt.Sprintf("не удалось проверить привязку floating IP %q к ВМ %q", fip.ID, vmID), lastGetErr)
	}
	if strict && observed != nil && !observed.Available() {
		// An attached port on Cloud.ru can report state "down" while positively
		// bound to this exact VM; accept it only when the latest GET and
		// ownership check both succeeded without error.
		if lastGetErr == nil && lastDetailErr == nil && observed.State == "down" && observedOwned {
			ip := observed.IPAddress
			if ip == "" {
				resolved, rerr := e.confirmFIPAddressOnVM(ctx, vmID, observed.ID, expectedIP, pinnedIP != "")
				if rerr != nil {
					return "", observed.ID, rerr
				}
				ip = resolved
			}
			return ip, observed.ID, nil
		}
		cause := lastDetailErr
		if cause == nil {
			cause = lastGetErr
		}
		return observed.IPAddress, observed.ID, heldFIPUnconfirmedErr(observed.ID, vmID,
			fmt.Sprintf("floating IP %q (state %q) is not confirmed attached to VM %q", observed.ID, observed.State, vmID),
			fmt.Sprintf("привязка floating IP %q (состояние %q) к ВМ %q не подтверждена", observed.ID, observed.State, vmID), cause)
	}
	// Not attached at creation: bind it to the primary interface.
	if strict && wantHeldSig != "" && strings.Contains(wantHeldSig, `|bind="vm"`) {
		return fip.IPAddress, fip.ID, ErrDeployTargetChanged
	}
	if pin.beforeAttach != nil {
		if err := pin.beforeAttach(); err != nil {
			return fip.IPAddress, fip.ID, err
		}
	}
	return e.attachToPrimary(ctx, fip, vmID, projectID)
}

// attachToPrimary binds the floating IP fip to the VM's primary interface.
func (e *Engine) attachToPrimary(ctx context.Context, fip *provision.FloatingIP, vmID, projectID string) (string, string, error) {
	strict, _ := ctx.Value(strictHeldFIPKey{}).(bool)
	e.Printer.StepDone(i18n.Tf("Attaching floating IP %s...", "Привязка floating IP %s...", fip.IPAddress))
	detail, err := e.Cloud.GetVMDetail(ctx, vmID)
	if err != nil {
		if strict {
			return fip.IPAddress, fip.ID, heldFIPUnconfirmedErr(fip.ID, vmID,
				fmt.Sprintf("could not read interfaces of VM %q to attach floating IP %q", vmID, fip.ID),
				fmt.Sprintf("не удалось прочитать интерфейсы ВМ %q для привязки floating IP %q", vmID, fip.ID), err)
		}
		return fip.IPAddress, fip.ID, fmt.Errorf(i18n.T("attach floating IP %s: %w", "привязка floating IP %s: %w"), fip.IPAddress, err)
	}
	if detail == nil || (detail.ID != "" && detail.ID != vmID) {
		if strict {
			return fip.IPAddress, fip.ID, heldFIPUnconfirmedErr(fip.ID, vmID,
				fmt.Sprintf("could not verify interfaces of VM %q to attach floating IP %q", vmID, fip.ID),
				fmt.Sprintf("не удалось проверить интерфейсы ВМ %q для привязки floating IP %q", vmID, fip.ID), nil)
		}
		return fip.IPAddress, fip.ID, fmt.Errorf(i18n.T("attach floating IP %s: unexpected VM detail for %s",
			"привязка floating IP %s: неожиданная карточка ВМ %s"), fip.IPAddress, vmID)
	}
	for _, iface := range detail.Interfaces {
		if iface.Primary {
			// The API rejects an empty name (minLength 1): keep the FIP's own.
			name := fip.Name
			if name == "" {
				name = provision.FitName("fip-"+vmID, "")
			}
			attached, err := e.Cloud.AttachFloatingIP(ctx, fip.ID, projectID, iface.ID, name)
			if err != nil {
				if strict {
					return fip.IPAddress, fip.ID, heldFIPUnconfirmedErr(fip.ID, vmID,
						fmt.Sprintf("could not attach floating IP %q to VM %q", fip.ID, vmID),
						fmt.Sprintf("не удалось привязать floating IP %q к ВМ %q", fip.ID, vmID), err)
				}
				return fip.IPAddress, fip.ID, fmt.Errorf(i18n.T("attach floating IP %s: %w", "привязка floating IP %s: %w"), fip.IPAddress, err)
			}
			ip := fip.IPAddress
			id := fip.ID
			if attached != nil {
				if attached.ID != "" && id != "" && attached.ID != id {
					return ip, id, heldFIPUnconfirmedErr(id, vmID,
						fmt.Sprintf("floating IP %q attach returned unexpected floating IP %q for VM %q", id, attached.ID, vmID),
						fmt.Sprintf("привязка floating IP %q вернула неожиданный floating IP %q для ВМ %q", id, attached.ID, vmID), nil)
				}
				if attached.IPAddress != "" {
					ip = attached.IPAddress
				}
				if attached.ID != "" {
					id = attached.ID
				}
				if !fipOwnerRefsConsistentWithVM(attached, vmID) {
					return ip, id, heldFIPUnconfirmedErr(id, vmID,
						fmt.Sprintf("floating IP %q has conflicting or foreign owner references, not VM %q", id, vmID),
						fmt.Sprintf("у floating IP %q обнаружены противоречивые или чужие ссылки владельца, а не ВМ %q", id, vmID), nil)
				}
				if fIf := rawRefID(attached.Interface); fIf != "" && fIf != iface.ID {
					return ip, id, heldFIPUnconfirmedErr(id, vmID,
						fmt.Sprintf("floating IP %q is attached to another interface, not to VM %q", id, vmID),
						fmt.Sprintf("floating IP %q привязан к другому интерфейсу, а не к ВМ %q", id, vmID), nil)
				}
				switch {
				case strings.HasPrefix(attached.State, "error"), attached.State == "deleting",
					attached.State == "attaching", attached.State == "creating", attached.State == "updating", attached.State == "detaching":
					return ip, id, heldFIPUnconfirmedErr(id, vmID,
						fmt.Sprintf("floating IP %q (state %q) is not yet confirmed attached to VM %q", id, attached.State, vmID),
						fmt.Sprintf("привязка floating IP %q (состояние %q) к ВМ %q ещё не подтверждена", id, attached.State, vmID), nil)
				}
			}
			if strict && !fipConfirmedAttached(attached, vmID, iface.ID) {
				confirmed, gerr := e.Cloud.GetFloatingIP(ctx, id)
				if gerr != nil {
					return ip, id, heldFIPUnconfirmedErr(id, vmID,
						fmt.Sprintf("could not confirm floating IP %q attachment to VM %q", id, vmID),
						fmt.Sprintf("не удалось подтвердить привязку floating IP %q к ВМ %q", id, vmID), gerr)
				}
				if confirmed == nil {
					return ip, id, heldFIPUnconfirmedErr(id, vmID,
						fmt.Sprintf("floating IP %q attachment to VM %q could not be confirmed", id, vmID),
						fmt.Sprintf("привязка floating IP %q к ВМ %q не подтверждена", id, vmID), nil)
				}
				if confirmed.ID != "" && id != "" && confirmed.ID != id {
					return ip, id, heldFIPUnconfirmedErr(id, vmID,
						fmt.Sprintf("floating IP %q confirmation returned unexpected floating IP %q for VM %q", id, confirmed.ID, vmID),
						fmt.Sprintf("подтверждение floating IP %q вернуло неожиданный floating IP %q для ВМ %q", id, confirmed.ID, vmID), nil)
				}
				if confirmed.IPAddress != "" {
					ip = confirmed.IPAddress
				}
				if confirmed.ID != "" {
					id = confirmed.ID
				}
				if !fipOwnerRefsConsistentWithVM(confirmed, vmID) {
					return ip, id, heldFIPUnconfirmedErr(id, vmID,
						fmt.Sprintf("floating IP %q has conflicting or foreign owner references, not VM %q", id, vmID),
						fmt.Sprintf("у floating IP %q обнаружены противоречивые или чужие ссылки владельца, а не ВМ %q", id, vmID), nil)
				}
				if !isConfirmedFIPState(confirmed.State) || confirmed.State == "down" {
					return ip, id, heldFIPUnconfirmedErr(id, vmID,
						fmt.Sprintf("floating IP %q (state %q) is not confirmed attached to VM %q", id, confirmed.State, vmID),
						fmt.Sprintf("привязка floating IP %q (состояние %q) к ВМ %q не подтверждена", id, confirmed.State, vmID), nil)
				}
				if fIf := rawRefID(confirmed.Interface); fIf != "" && fIf != iface.ID {
					owned, foreign, derr := e.fipOwnedByVM(ctx, confirmed, vmID, true)
					if derr != nil {
						return ip, id, heldFIPUnconfirmedErr(id, vmID,
							fmt.Sprintf("could not confirm floating IP %q attachment to VM %q", id, vmID),
							fmt.Sprintf("не удалось подтвердить привязку floating IP %q к ВМ %q", id, vmID), derr)
					}
					if foreign || !owned {
						return ip, id, heldFIPUnconfirmedErr(id, vmID,
							fmt.Sprintf("floating IP %q is attached to another interface, not to VM %q", id, vmID),
							fmt.Sprintf("floating IP %q привязан к другому интерфейсу, а не к ВМ %q", id, vmID), nil)
					}
				} else if !fipConfirmedAttached(confirmed, vmID, iface.ID) {
					owned, foreign, derr := e.fipOwnedByVM(ctx, confirmed, vmID, true)
					if derr != nil {
						return ip, id, heldFIPUnconfirmedErr(id, vmID,
							fmt.Sprintf("could not confirm floating IP %q attachment to VM %q", id, vmID),
							fmt.Sprintf("не удалось подтвердить привязку floating IP %q к ВМ %q", id, vmID), derr)
					}
					if foreign || !owned {
						return ip, id, heldFIPUnconfirmedErr(id, vmID,
							fmt.Sprintf("floating IP %q is attached to another resource, not to VM %q", id, vmID),
							fmt.Sprintf("floating IP %q привязан к другому ресурсу, а не к ВМ %q", id, vmID), nil)
					}
				}
			}
			if strict && ip == "" {
				resolved, rerr := e.confirmFIPAddressOnVM(ctx, vmID, id, "", false)
				if rerr != nil {
					return "", id, rerr
				}
				ip = resolved
			}
			return ip, id, nil
		}
	}
	if strict {
		return fip.IPAddress, fip.ID, heldFIPUnconfirmedErr(fip.ID, vmID,
			fmt.Sprintf("no primary interface on VM %q to attach floating IP %q", vmID, fip.ID),
			fmt.Sprintf("у ВМ %q нет основного интерфейса для привязки floating IP %q", vmID, fip.ID), nil)
	}
	return fip.IPAddress, fip.ID, fmt.Errorf(i18n.T("attach floating IP %s: no primary interface on VM %s",
		"привязка floating IP %s: у ВМ %s нет основного интерфейса"), fip.IPAddress, vmID)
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

// recoverFloatingIP gives a recorded VM without a public address one: the
// recorded floating IP's address, else a new floating IP. Failures are
// warnings; the caller reports the missing address.
//
// A create of the address with no answer, or the question about one an
// earlier run asked for (floatingip), is the error: the run stops there.
func (e *Engine) recoverFloatingIP(ctx context.Context, rec *state.DeploymentRecord, sf *state.File, statePath string) error {
	if rec.FloatingIPID != "" {
		// Never a second one next to the recorded FIP, and confirm ownership
		// before SSH when the address was missing from state.
		heldCtx := context.WithValue(ctx, heldFIPPinKey{}, heldFIPPin{ip: rec.VMIP})
		ip, fipID, err := e.confirmHeldFIP(heldCtx, &provision.FloatingIP{ID: rec.FloatingIPID, IPAddress: rec.VMIP}, rec.VMID, e.projectOf(rec))
		if ip != "" {
			rec.VMIP = ip
		}
		if fipID != "" {
			rec.FloatingIPID = fipID
		}
		if err != nil {
			rec.FloatingIPUnconfirmed = true
			return err
		}
		return nil
	}
	assigned, err := e.assignFloatingIP(context.WithValue(ctx, strictHeldFIPKey{}, true), rec.VMID, rec.VMName, "", e.projectOf(rec), rec.Region, sf, statePath)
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
	rec.VMIP = assigned.IP
	if _, lost := floatingip.AsLost(err); lost {
		return err
	}
	if _, persist := floatingip.AsPersist(err); persist {
		return err
	}
	if _, ask := floatingip.AsAsk(err); ask {
		return err
	}
	if isHeldFIPUnconfirmed(err) {
		rec.FloatingIPUnconfirmed = true
		return err
	}
	if err != nil {
		e.Printer.Warning(i18n.Tf("floating IP: %v", "floating IP не назначен: %v", err))
	}
	return nil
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
			return clerrors.New(clerrors.CodeVMProvisionFailed,
				i18n.Tf("VM %s did not become active within %s; it is still being created and is billed", "ВМ %s не стала активной за %s; она продолжает создаваться и оплачивается", strconv.Quote(rec.VMID), t.VMPollTimeout),
				vmGetTimeoutHint(rec.VMID))
		case <-tick:
			vm, err := e.Cloud.GetVM(ctx, rec.VMID)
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
				rec.UpdatedAt = time.Now()
				if statePath != "" {
					stateFile.UpsertDeployment(*rec)
					_ = state.Write(statePath, stateFile)
				}
				e.Printer.StepDone(i18n.Tf("VM %s active", "ВМ %s активна", vmText(rec)))
				return nil
			case provision.VMFailed(vm.Status):
				rec.Status = "error"
				rec.UpdatedAt = time.Now()
				errFailed := clerrors.New(clerrors.CodeVMProvisionFailed,
					i18n.Tf("VM %s entered state %s", "ВМ %s перешла в состояние %s", strconv.Quote(rec.VMID), strconv.Quote(vm.Status)),
					i18n.T("Check Cloud.ru console for details.", "Подробности — в консоли Cloud.ru."))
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
	return fmt.Errorf("%w. %s", err, note)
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
			err = fmt.Errorf("exit status %d", st.Exit)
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
		cause = fmt.Errorf("%w: %w", context.Canceled, err)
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
	return e.waitBootFIP(ctx, fip, vmID, projectID)
}

// ReleaseBootFIP: see CreateBootFIP. The error says the FIP was NOT
// released and is billed: the MCP answer names it, where the warning would
// reach only the server's stderr (final audit; Qwen review of PR #89).
func (e *Engine) ReleaseBootFIP(fip *provision.FloatingIP, projectID string) error {
	return e.releaseBootFIP(fip, projectID)
}

// waitVMGone polls until the VM is not found, ctx ends or DestroyPollTimeout
// passes. It returns the last nonempty status observed during the wait.
func (e *Engine) waitVMGone(ctx context.Context, vmID string) (gone bool, lastStatus string) {
	t := e.timings()
	deadline := time.Now().Add(t.DestroyPollTimeout)
	for ctx.Err() == nil && time.Now().Before(deadline) {
		vm, err := e.Cloud.GetVM(ctx, vmID)
		if err != nil {
			var ce *clerrors.CLIError
			if stderrors.As(err, &ce) && ce.Code == clerrors.CodeVMNotFound {
				return true, lastStatus
			}
		} else if vm != nil && vm.Status != "" && vm.Status != lastStatus {
			// The wait says the VM's state when it changes (CLAUDE.md §6,
			// axis 2), not only that time passes.
			lastStatus = vm.Status
			e.Printer.Step(0, 0, i18n.Tf("VM %s: %s, waiting until it is deleted…", "ВМ %s: %s, жду, пока она удалится…", vmID, strconv.Quote(vm.Status)))
		}
		select {
		case <-ctx.Done():
			return false, lastStatus
		case <-time.After(t.DestroyPollInterval):
		}
	}
	return false, lastStatus
}

// WaitVMGone is waitVMGone for MCP destroy by vm_id.
func (e *Engine) WaitVMGone(ctx context.Context, vmID string) (gone bool, lastStatus string) {
	return e.waitVMGone(ctx, vmID)
}

// ReleaseFloatingIP releases the FIP with the ID stored in the receipt,
// retrying while the platform still
// reports it attached to a just-deleted VM. Nothing to release is nil.
func (e *Engine) ReleaseFloatingIP(ctx context.Context, rec *state.DeploymentRecord) error {
	return e.releaseFloatingIP(ctx, rec)
}

// IsNotDeletableYet reports a 409/422 from deleting a VM that is still
// being created or changing state.
func IsNotDeletableYet(err error) bool { return isNotDeletableYet(err) }
