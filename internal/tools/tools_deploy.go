// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"cmp"
	"context"
	crand "crypto/rand"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/deployplan"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/floatingip"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/images"
	"github.com/shatim-ops/evo-cli/internal/pager"
	"github.com/shatim-ops/evo-cli/internal/pricing"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/sgrules"
	"github.com/shatim-ops/evo-cli/internal/state"
	"golang.org/x/crypto/ssh"
)

// authedEngine builds an engine and sets a fresh bearer token on its cloud
// client, so any handler can make Cloud.ru API calls.
func (s *Registry) authedEngine(ctx context.Context, overrides map[string]any) (*engine.Engine, error) {
	eng, err := s.localEngine(ctx, overrides)
	if err != nil {
		return nil, err
	}
	if err := authorize(ctx, eng); err != nil {
		return nil, err
	}
	return eng, nil
}

// localEngine builds an engine for a handler that reads the local state
// before it talks to the cloud (deploy_apply's plan): no token yet.
func (s *Registry) localEngine(ctx context.Context, overrides map[string]any) (*engine.Engine, error) {
	eng, err := s.engineFor(ctx, overrides)
	if err != nil {
		return nil, err
	}
	if eng == nil {
		return nil, fmt.Errorf("%s", i18n.T("engine unavailable", "движок недоступен"))
	}
	return eng, nil
}

// authorize sets a fresh bearer token on the engine's cloud client.
func authorize(ctx context.Context, eng *engine.Engine) error {
	tok, err := eng.Auth.Token(ctx)
	if err != nil {
		return err
	}
	eng.Cloud.SetToken(tok.Value)
	return nil
}

type admittedPlanKey struct{}

// loadCallPlan establishes the project before argument resolution and intent
// handling. A project that cannot supply an engine cannot describe a plan.
func (s *Registry) loadCallPlan(tool, planID, explicitProject string, cliFlag ...bool) (*deployplan.Plan, error) {
	cli := len(cliFlag) > 0 && cliFlag[0]
	dir, declared := s.stateDir()
	if !declared {
		return nil, errNoStateDir()
	}
	explicitProject = projectscope.Canonical(explicitProject)
	admit := func(project string) bool {
		return (explicitProject == "" || projectscope.Canonical(project) == explicitProject) && s.admitStoredProject(project)
	}
	plan, err := deployplan.LoadFor(dir, planID, admit, cli)
	if err != nil && tool == "deploy_apply" && deployplan.Gone(dir, planID) {
		if applied := s.appliedPlan(dir, planID, admit, nil, cli); applied != nil {
			return nil, applied
		}
	}
	return plan, err
}

func (s *Registry) savedPlan(ctx context.Context, dir, planID string) (*deployplan.Plan, error) {
	if s.projectBound {
		if plan, ok := ctx.Value(admittedPlanKey{}).(*deployplan.Plan); ok && plan.PlanID == planID {
			return plan, nil
		}
		return nil, clierrors.ProjectRequired()
	}
	return deployplan.Load(dir, planID, callerOf(ctx) != nil)
}

// handleDeployPlan resolves a plan (read-only) and returns it with a cost
// estimate and a plan_id. Creates nothing. If base_plan_id is given, it starts
// from that plan's parameters and overlays only the provided fields (a patch),
// so the user can tweak one value without restating everything.
func (s *Registry) handleDeployPlan(ctx context.Context, args map[string]any) (string, bool) {
	// The ports first, before the cloud: the rule of open_ports (QA-3).
	ports, err := portsArg("ports", args["ports"])
	if err != nil {
		return errResult(err), true
	}
	// A negative disk_gb is the caller's, not the cloud's: USAGE before the
	// token, not an IAM or network error first (release audit, REL-9).
	if _, ok := args["disk_gb"]; ok {
		if err := provision.CheckBootDiskGB(intArg(args, "disk_gb", 0)); err != nil {
			return errResult(clierrors.Prefix("disk_gb: ", err)), true
		}
	}
	// Resolve local engine first (0 HTTP): enforces D48 ProjectRequired before
	// ssh_key validation and lets base_plan_id + ssh_key be checked locally
	// before acquiring an IAM token (D134).
	eng, err := s.localEngine(ctx, nil)
	if err != nil {
		return errResult(err), true
	}

	// Base parameters: a fresh request, or a patch on an existing plan.
	var params deployplan.Params
	if base := stringArg(args, "base_plan_id"); base != "" {
		bp, lErr := s.savedPlan(ctx, eng.StateDir, base)
		if lErr != nil {
			return errResult(lErr), true
		}
		params = bp.SourceParams
		// Never inherit CallerSSHKey from an auto-populated local deploy key or
		// a plan written before explicit key provenance existed.
		if !bp.CallerSSHKey {
			params.CallerSSHKey = false
			params.SSHKey = ""
		} else {
			params.CallerSSHKey = true
			if params.SSHKey == "" {
				params.SSHKey = bp.PublicKey
			}
		}
	} else {
		params.ExternalIP = true // default for a fresh plan
	}

	// Overlay only the fields actually present in this call.
	overlayString(args, "name", &params.Name)
	overlayString(args, "product", &params.Product)
	overlayString(args, "mode", &params.Mode)
	overlayInt(args, "cpu", &params.CPU)
	overlayInt(args, "ram_gb", &params.RAMGB)
	overlayInt(args, "disk_gb", &params.DiskGB)
	overlayString(args, "compose_file", &params.ComposeFile)
	overlayString(args, "flavor", &params.Flavor)
	overlayString(args, "zone", &params.Zone)
	overlayString(args, "image", &params.Image)
	overlayString(args, "disk_type", &params.DiskType)
	overlayString(args, "login", &params.Login)
	if _, ok := args["ssh_key"]; ok {
		rawKey := stringArg(args, "ssh_key")
		if rawKey == "" {
			params.SSHKey = ""
			params.CallerSSHKey = false
		} else {
			validKey, err := deployplan.ParseOwnerPublicKey(rawKey)
			if err != nil {
				return errResult(err), true
			}
			params.SSHKey = validKey
			params.CallerSSHKey = true
		}
	} else if params.CallerSSHKey {
		validKey, err := deployplan.ParseOwnerPublicKey(params.SSHKey)
		if err != nil {
			return errResult(err), true
		}
		params.SSHKey = validKey
	}
	if v, ok := args["external_ip"].(bool); ok {
		params.ExternalIP = v
	}
	if _, ok := args["ports"]; ok {
		params.Ports = ports
	}
	overlayString(args, "cidr", &params.Cidr)
	if _, ok := args["image_metadata"]; ok {
		meta, err := metadataArg(args, "image_metadata")
		if err != nil {
			return usageResult(err), true
		}
		params.Meta = meta
	}

	if err := authorize(ctx, eng); err != nil {
		return errResult(err), true
	}

	// Keep the caller's own SourceParams separate from the server's local
	// deploy key so patching via base_plan_id never turns a local key into
	// an explicit caller key.
	sourceParams := params
	deployKey := !params.CallerSSHKey && params.SSHKey == ""
	resolvedParams := params
	switch {
	case deployKey && s.readOnly:
		resolvedParams.KeyLater = true
	case deployKey:
		if err := eng.EnsureSSHKey(); err != nil {
			return errResult(err), true
		}
		resolvedParams.SSHKey = eng.SSHPubKey
	}

	if resolvedParams.Image == "" {
		if err := s.checkConfiguredImage(ctx, eng, args); err != nil {
			return errResult(err), true
		}
	}
	resolved, err := planDefaults(ctx, eng, resolvedParams)
	if err != nil {
		return errResult(err), true
	}
	plan, err := deployplan.Resolve(ctx, eng.Cloud, eng.Config.ProjectID, resolved)
	if err != nil {
		return errResult(err), true
	}
	// A name another VM has is refused now, not at deploy_apply: only the
	// folder's own VM is planned again (D73).
	if ans, refused := vmNameFree(ctx, eng, plan.VM.Name, ownIn(folderVMs(planDeploymentView(ctx, eng)))); refused {
		return ans, true
	}
	// A patch (base_plan_id) starts from what the caller asked, not from
	// the defaults filled in: "cpu: 4" on top of a configured flavor must
	// size anew.
	plan.SourceParams = sourceParams

	var apply string
	if c := callerOf(ctx); c != nil && !c.JSON {
		apply = i18n.T("On explicit approval, run evo deploy apply <plan_id>.",
			"После явного согласия примените план: evo deploy apply <plan_id>.")
		if plan.ComposeRequired {
			// deploy_apply makes the VM and nothing on it (G13-7).
			apply += i18n.T(" evo deploy apply creates the VM without the application: to deploy the compose project, run evo deploy instead.",
				" evo deploy apply создаёт ВМ без приложения: чтобы развернуть проект compose, используйте evo deploy.")
		}
	} else {
		apply = i18n.T("On explicit approval, call deploy_apply with this plan_id.",
			"После явного согласия вызовите deploy_apply с этим plan_id.")
		if plan.ComposeRequired {
			// deploy_apply makes the VM and nothing on it (G13-7).
			apply += i18n.T(" deploy_apply creates the VM without the application: to deploy the compose project, call deploy instead.",
				" deploy_apply создаёт ВМ без приложения: чтобы развернуть проект compose, вызовите deploy.")
		}
	}
	// Compact, user-facing view (omit internal fields like meta_fields/public_key).
	view := map[string]any{
		"product":          plan.Product,
		"mode":             plan.Mode,
		"vm":               plan.VM,
		"network":          planNetworkView(plan),
		"ssh":              plan.SSH,
		"cost":             plan.Cost,
		"warnings":         plan.Warnings,
		"compose_required": plan.ComposeRequired,
		"next":             i18n.T("Show this plan and its monthly cost to the user. ", "Покажите пользователю план и его месячную стоимость. ") + apply,
	}
	// deploy_apply appends these to authorized_keys of the VM: the user
	// approves them with the plan.
	if deployKey {
		if keys, rejected, keysFile := loadUserKeyLines(eng.StateDir); len(keys)+len(rejected) > 0 {
			plan.UserKeysHash = userKeysHash(keys)
			view["user_ssh_keys"] = describeUserKeys(keys, rejected)
			view["user_ssh_keys_file"] = filepath.Join(filepath.Base(config.DataDir(eng.StateDir)), keysFile)
			view["next"] = i18n.T("Show this plan, its monthly cost and the user_ssh_keys to the user: those keys get an SSH login on the VM, and the file may have come with a repository someone else wrote. ",
				"Покажите пользователю план, месячную стоимость и user_ssh_keys: эти ключи получат вход на ВМ по SSH, а файл мог прийти с чужим репозиторием. ") + apply
		}
	}
	if s.readOnly {
		view["note"] = i18n.T("Not saved: this server runs with --read-only, so the plan has no plan_id and deploy_apply is refused here; "+
			"a server without --read-only makes the plan again with deploy_plan and applies it.",
			"План не сохранён: сервер работает с --read-only, поэтому у плана нет plan_id и deploy_apply здесь недоступен; "+
				"сервер без --read-only строит план заново (deploy_plan) и применяет его.")
		view["next"] = i18n.T("Show this plan and its monthly cost to the user; creating the VM needs a server without --read-only.",
			"Покажите пользователю план и его месячную стоимость; создать ВМ можно только на сервере без --read-only.")
		return toJSON(view), false
	}
	plan.PreviewPinned = true
	if err := deployplan.Save(eng.StateDir, plan); err != nil {
		if s.projectBound {
			err = clierrors.New(clierrors.CodeConfigInvalid, i18n.T("Could not save the deployment plan.", "Не удалось сохранить план развёртывания."), i18n.T("Ask the server operator to check the plan storage and retry.", "Попросите оператора сервера проверить хранилище планов и повторите вызов."))
		}
		return errResult(err), true
	}
	if digest, derr := deployplan.ExecutionDigest(plan); derr == nil && digest != "" {
		if serr := savePersistedPlanPreview(eng.StateDir, plan.PlanID, digest); serr != nil {
			if s.projectBound {
				serr = clierrors.New(clierrors.CodeConfigInvalid, i18n.T("Could not save the deployment plan.", "Не удалось сохранить план развёртывания."), i18n.T("Ask the server operator to check the plan storage and retry.", "Попросите оператора сервера проверить хранилище планов и повторите вызов."))
			}
			return errResult(serr), true
		}
	}
	view["plan_id"] = plan.PlanID
	view["expires_at"] = plan.ExpiresAt
	return toJSON(view), false
}

// planDefaults fills what the call left out from the configuration
// (profile, .evo.yaml, CLOUDRU_*), as deploy does: the zone from region,
// the flavor (unless the call sizes by cpu/ram), the image by image_id or
// image. deploy_plan ignored them and planned ru.AZ-2 while 'evo deploy'
// used the configured zone (release audit, A-002). Arguments of the call win.
func planDefaults(ctx context.Context, eng *engine.Engine, p deployplan.Params) (deployplan.Params, error) {
	cfg := eng.Config
	if p.Zone == "" {
		p.Zone = cfg.Region
	}
	if p.Flavor == "" && p.CPU == 0 && p.RAMGB == 0 && cfg.Flavor != "" && cfg.Flavor != "auto" {
		p.Flavor = cfg.Flavor
	}
	if p.Image == "" && eng.ImageRef() != "" {
		// By name, display name or UUID, as deploy resolves it.
		img, err := eng.BootImage(ctx, cfg.ProjectID)
		if err != nil {
			return p, err
		}
		p.Image = img.ID
	}
	return p, nil
}

// overlayString sets *dst from args[key] only if the key is present.
func overlayString(args map[string]any, key string, dst *string) {
	if _, ok := args[key]; ok {
		*dst = stringArg(args, key)
	}
}

// overlayInt sets *dst from args[key] only if the key is present.
func overlayInt(args map[string]any, key string, dst *int) {
	if _, ok := args[key]; ok {
		*dst = intArg(args, key, *dst)
	}
}

// recordDeploymentFor records the VM of a deploy_apply in the local state, so
// status, list and destroy work on it. Best effort, as before: the answer
// names the VM either way.
func recordDeploymentFor(admits func(string) bool, stateDir string, maker *state.Maker, plan *deployplan.Plan, res *deployplan.ApplyResult, status string, accessID ...string) error {
	var fileID string
	if len(accessID) > 0 {
		fileID = accessID[0]
	}
	return state.Update(state.DefaultPath(stateDir), stateLockWait, func(sf *state.File) error {
		now := clock.Now()
		vmIP := res.PublicIP
		expectedVMIP := ""
		if !res.FIPConfirmed {
			vmIP = ""
			expectedVMIP = strings.TrimSpace(plan.RecordedVMIP)
		}
		rec := state.DeploymentRecord{
			ID:                  res.VMID,
			VMID:                res.VMID,
			VMIP:                vmIP,
			ExpectedVMIP:        expectedVMIP,
			VMName:              plan.VM.Name,
			FloatingIPID:        res.FloatingIPID,
			FloatingIPOwned:     res.FloatingIPID != "" && !res.FloatingIPExternal,
			PendingFloatingIPID: res.PendingFloatingIPID,
			FloatingIPExternal:  res.FloatingIPExternal,
			FloatingIPConflict:  res.FloatingIPConflict,
			CreatedBy:           maker,
			ProjectID:           plan.ProjectID,
			VMFlavor:            plan.VM.Flavor.Name,
			Region:              plan.VM.Zone.ID,
			SSHUser:             plan.SSH.Login,
			Status:              status,
			// Its way on, when unfinished, is deploy_apply with its plan
			// (D82, R-35).
			Source:             state.SourceDeployApply,
			PlanID:             plan.PlanID,
			SecurityGroupID:    res.Ports.SecurityGroupID,
			SecurityGroupPorts: res.Ports.SecurityGroupPorts,
			OpenedRules:        res.Ports.OpenedRules,
			CreatedAt:          now,
			UpdatedAt:          now,
		}
		if rec.VMIP != "" {
			rec.PendingFloatingIPID = ""
			rec.FloatingIPConflict = false
		}
		if rec.FloatingIPExternal {
			rec.MarkFloatingIPNotOwned()
		}
		// The record is as old as the plan the VM was made by, not the end
		// of the wait for it: a VM slow to SSH would be older than its own
		// record, and D73 would refuse its destroy (FB170-1). The plan's
		// time is the one ownVM took the VM as the plan's by.
		if !plan.CreatedAt.IsZero() && plan.CreatedAt.Before(now) {
			rec.CreatedAt = plan.CreatedAt
		}
		// An adopted VM opens nothing now: the rules an earlier apply
		// created stay with it, so destroy still deletes them.
		var preserveRuleOwner bool
		var oldRuleOwner *state.Maker
		var oldRuleProject string
		old := sf.FindDeployment(res.VMID)
		if old != nil {
			if admits != nil && !admits(old.ProjectID) {
				return clierrors.New(clierrors.CodeConfigInvalid, i18n.T("Cannot update the saved deployment.", "Не удалось обновить сохранённое развёртывание."), "")
			}
			if len(old.OpenedRules) > 0 {
				if old.VMID != rec.VMID || old.ProjectID != "" && old.ProjectID != rec.ProjectID {
					return clierrors.New(clierrors.CodeConfigInvalid, i18n.T("The saved port rules belong to another VM or project.", "Сохранённые правила портов относятся к другой ВМ или проекту."), "")
				}
				// An apply retry does not change who opened the saved rules
				// or establish the missing project of a legacy receipt. Keep
				// the caller's CreatedBy until after UpsertDeployment so
				// PreserveVMAccessFrom can verify the caller principal and
				// keep any existing VM access binding and pending receipts.
				preserveRuleOwner = true
				oldRuleOwner, oldRuleProject = old.CreatedBy, old.ProjectID
			}
			rec.CreatedAt = old.CreatedAt
			// A new plan keeps IDs explicitly classified as owned or external.
			// Only the original plan can inherit an unclassified ID or reuse
			// its previous IP when the interface is unreadable.
			sameProject := old.ProjectID != "" && projectscope.Canonical(old.ProjectID) == projectscope.Canonical(rec.ProjectID)
			sameVM := old.VMID != "" && old.VMID == rec.VMID && (sameProject || old.ProjectID == "" || rec.ProjectID == "")
			samePlanVM := sameVM && old.PlanID == rec.PlanID
			if rec.FloatingIPExternal {
				rec.MarkFloatingIPNotOwned()
				matchesOldFIP := res.ExternalFloatingIPID == "" || res.ExternalFloatingIPID == old.FloatingIPID
				if sameVM && old.FloatingIPID != "" && old.ExplicitForeignFloatingIP() && !old.FloatingIPExternal && matchesOldFIP {
					rec.FloatingIPID = old.FloatingIPID
					rec.FloatingIPExternal = false
					rec.MarkFloatingIPNotOwned()
				}
			} else if samePlanVM && (rec.FloatingIPID == "" || (old.FloatingIPID != "" && !res.FIPConfirmed)) {
				rec.FloatingIPID = old.FloatingIPID
				rec.FloatingIPOwned = old.FloatingIPOwned
				if old.ExplicitForeignFloatingIP() && !old.FloatingIPOwned {
					rec.MarkFloatingIPNotOwned()
				}
				if rec.FloatingIPID == "" {
					rec.FloatingIPExternal = old.FloatingIPExternal
					if rec.FloatingIPExternal {
						rec.MarkFloatingIPNotOwned()
					}
				}
			} else if rec.FloatingIPID == "" && sameVM && old.FloatingIPID != "" && old.FloatingIPOwned && !old.ExplicitForeignFloatingIP() {
				rec.FloatingIPID = old.FloatingIPID
				rec.FloatingIPOwned = true
			} else if rec.FloatingIPID == "" && sameVM && old.FloatingIPID != "" && old.ExplicitForeignFloatingIP() && !old.FloatingIPOwned {
				rec.FloatingIPID = old.FloatingIPID
				rec.FloatingIPOwned = false
				rec.MarkFloatingIPNotOwned()
			} else if sameVM && rec.FloatingIPID != "" && rec.FloatingIPID == old.FloatingIPID && old.ExplicitForeignFloatingIP() {
				rec.FloatingIPOwned = false
				rec.MarkFloatingIPNotOwned()
			}
			// A pending ID follows the VM across plans until a new binding
			// is confirmed. It allows continuation, never automatic release.
			if sameVM && (sameProject || samePlanVM) && rec.VMIP == "" && rec.PendingFloatingIPID == "" && old.PendingFloatingIPID != "" {
				rec.PendingFloatingIPID = old.PendingFloatingIPID
				if rec.FloatingIPID == "" && old.FloatingIPExternal {
					rec.FloatingIPExternal = true
					rec.MarkFloatingIPNotOwned()
				}
			}
			if !rec.FloatingIPConflict && rec.VMIP == "" && sameVM && old.FloatingIPConflict {
				if (rec.FloatingIPID != "" && rec.FloatingIPID == old.FloatingIPID) ||
					(rec.PendingFloatingIPID != "" && rec.PendingFloatingIPID == old.PendingFloatingIPID) {
					rec.FloatingIPConflict = true
				}
			}
			// Keep FloatingIPUnconfirmed set across retries until the recorded
			// floating IP is actually confirmed for this VM.
			if sameVM && old.FloatingIPUnconfirmed && (!res.FIPConfirmed || (rec.FloatingIPID != "" && res.FloatingIPID == "")) {
				rec.FloatingIPUnconfirmed = true
			}
			if samePlanVM && rec.VMIP == "" && res.Status == "creating" && res.FloatingIPID == "" && !rec.FloatingIPUnconfirmed && !plan.Network.FloatingIP {
				rec.VMIP = old.VMIP
			}
			if !res.FIPConfirmed {
				if prevExpected := old.ExpectedPublicIP(); prevExpected != "" {
					rec.ExpectedVMIP = prevExpected
				}
			} else {
				rec.ExpectedVMIP = ""
			}
			if rec.SecurityGroupID == "" {
				rec.SecurityGroupID = old.SecurityGroupID
			}
			rec.SecurityGroupPorts = mergeStrings(old.SecurityGroupPorts, rec.SecurityGroupPorts)
			rec.OpenedRules = mergeRules(old.OpenedRules, rec.OpenedRules)
		}
		if rec.FloatingIPExternal && rec.FloatingIPID == "" && rec.PendingFloatingIPID == "" && plan.PendingFIPID == "" && res.ExternalFloatingIPID != "" {
			// A continuation may need the observed ID even when the plan has
			// no proof that evo created the address. It confers no release right.
			createdVM, _, _ := plan.ConfirmedCreatedVM()
			recoveringState := createdVM == rec.VMID && (old == nil || (old.PlanID == plan.PlanID && old.Status == "provisioned" && old.VMIP == ""))
			if recoveringState || provision.SameFloatingIPID(res.ExternalFloatingIPID, plan.Network.AttachFIPID) || provision.SameFloatingIPID(res.ExternalFloatingIPID, plan.RecordedFIPID) {
				rec.FloatingIPID = res.ExternalFloatingIPID
			}
		}
		if !res.FIPConfirmed && rec.FloatingIPID != "" {
			rec.FloatingIPUnconfirmed = true
		}
		if fileID == clearVMAccessSentinel {
			rec.ClearVMAccess()
		} else if fileID != "" {
			sameRuleOwner, knownRuleOwner := oldRuleOwner.MatchRuleOwner(rec.CreatedBy)
			if !preserveRuleOwner || (sameRuleOwner && knownRuleOwner && oldRuleProject == rec.ProjectID) {
				rec.SetDeployVMAccessID(fileID, plan.PlanID)
			}
		}
		sf.UpsertDeployment(rec)
		if preserveRuleOwner {
			if saved := sf.FindDeployment(res.VMID); saved != nil {
				saved.CreatedBy, saved.ProjectID = oldRuleOwner, oldRuleProject
			}
		}
		// A lost request stays open until this apply identifies the address of
		// that same attempt. An unrelated address on the VM closes no receipt.
		switch {
		case res.LostFloatingIP != "":
			floatingip.Note(sf, state.LostFloatingIP{Name: res.LostFloatingIP, Attempt: res.FIPReceipt.Attempt, ProjectID: plan.ProjectID, VMName: plan.VM.Name,
				VMID: res.VMID, RequestedAt: clock.Now(), CreatedBy: maker})
		case res.FIPReceipt.ID != "" && provision.SameFloatingIPID(res.FIPReceipt.ID, res.FloatingIPID):
			receipts := sf
			if admits != nil {
				receipts = sf.ProjectView(admits)
			}
			for _, m := range floatingip.Of(receipts, plan.ProjectID, plan.VM.Name, res.VMID) {
				if m.Name == res.FIPReceipt.Name && m.Attempt != "" && m.Attempt == res.FIPReceipt.Attempt {
					floatingip.Forget(sf, m.Stored())
				}
			}
		case res.FloatingIPID != "" && !res.FloatingIPExternal:
			floatingip.ForgetByID(sf, plan.ProjectID, res.FloatingIPID)
		}
		return nil
	})
}

// deployPlanDelivery decides how the owner can reach a VM created from plan
// using the actual engine, final image metadata and delivery audience.
func deployPlanDelivery(ctx context.Context, eng *engine.Engine, plan *deployplan.Plan) (passwordDelivery, images.Result, bool, error) {
	mode := vmAccessModeForConfig(ctx, eng.Config)
	passwordFields := deployplan.PlanPasswordFields(plan)
	filled := images.Result{
		PasswordFields: passwordFields,
		Sensitive:      append([]string(nil), plan.SensitiveFields...),
	}
	for _, f := range passwordFields {
		if !slices.Contains(filled.Sensitive, f) {
			filled.Sensitive = append(filled.Sensitive, f)
		}
	}

	// Reject a saved plan carrying an explicit legacy DSA (ssh-dss) key or an
	// invalid/non-canonical explicit public SSH key before selecting password
	// access or asking for consent, uniformly across CLI, stdio MCP, and HTTP MCP (D134).
	if err := validateSavedPlanKeys(eng, plan); err != nil {
		return noPassword, filled, false, err
	}

	// Verified owner SSH key: requires verified image schema, explicit origin,
	// concrete key field in final metadata, valid OpenSSH key and matching fingerprint.
	if plan.MetaSchemaVerified && (plan.CallerSSHKey || plan.CallerMetaKey) && len(plan.SSHKeyFields) > 0 && plan.SSHKeyFingerprint != "" {
		for _, kf := range plan.SSHKeyFields {
			val := plan.MetaStatic[kf]
			if val == "" {
				continue
			}
			if plan.CallerSSHKey && !plan.CallerMetaKey && (plan.PublicKey == "" || val != plan.PublicKey) {
				continue
			}
			if validKey, err := deployplan.ParseOwnerPublicKey(val); err == nil && deployplan.KeyFingerprint(validKey) == plan.SSHKeyFingerprint {
				filled.CallerKey = true
				break
			}
		}
	}
	if plan.MetaSchemaVerified && plan.CallerMetaPassword {
		filled.CallerPassword = true
	}

	if mode == VMAccessHTTP && !filled.CallerKey {
		return noPassword, filled, false, clierrors.New(clierrors.CodeConfigInvalid,
			i18n.T("the owner needs access to the VM from outside the HTTP server", "владельцу нужен доступ к ВМ за пределами HTTP-сервера"),
			i18n.T("Run deploy_plan with your public SSH key in ssh_key or an image_metadata public-key field, or run deploy_apply locally.",
				"Постройте план через deploy_plan со своим публичным SSH-ключом в ssh_key или ключевом поле image_metadata либо выполните deploy_apply локально."))
	}
	// Local server deploy key present in the final VM metadata.
	localKey := false
	if eng.SSHPubKey != "" && plan.PublicKey == eng.SSHPubKey {
		if plan.MetaSchemaVerified {
			for _, kf := range plan.SSHKeyFields {
				if plan.MetaStatic[kf] == eng.SSHPubKey {
					localKey = true
					break
				}
			}
		} else if plan.MetaStatic["public_key"] == eng.SSHPubKey || plan.MetaStatic["ssh_key"] == eng.SSHPubKey || plan.MetaStatic["ssh_public_key"] == eng.SSHPubKey || slices.Contains(plan.MetaFields, "public_key") {
			localKey = true
		}
	}

	// Legacy local plan with an explicit valid public key (never sufficient over HTTP).
	if mode != VMAccessHTTP && !plan.MetaSchemaVerified && !filled.CallerKey && plan.PublicKey != "" && plan.PublicKey != eng.SSHPubKey {
		if plan.MetaStatic["public_key"] == plan.PublicKey || slices.Contains(plan.MetaFields, "public_key") {
			if _, err := deployplan.ParseOwnerPublicKey(plan.PublicKey); err == nil {
				filled.CallerKey = true
			}
		}
	}

	delivery, err := deliveryFor(mode, filled, localKey, !plan.Network.FloatingIP)
	return delivery, filled, localKey, err
}

// stateLockWait is how long an MCP tool waits for a CLI deploy or destroy in
// the same directory to release the state before recording a VM it created.
const stateLockWait = 2 * time.Minute

// planDeployApply plans the execution of a previously-resolved plan: the
// plan from the local file only (no token, no request), the keys checked
// against it, the preview the user approves — the VM, the project, the SSH
// keys and the price deploy_plan quoted — not a pointer to an earlier
// answer (break 1.2, B12-8). A plan_id that is malformed, unknown or
// expired, and keys changed since the plan, are refused here, before the
// question: there is nothing to approve (D35; audit Fable 1.8, FB180-7).
func (s *Registry) planDeployApply(ctx context.Context, args map[string]any) (*Plan, error) {
	planID := stringArg(args, "plan_id")
	if planID == "" {
		return nil, usageErr("plan_id is required", "нужен plan_id")
	}
	eng, err := s.localEngine(ctx, nil)
	if err != nil {
		return nil, err
	}
	if s.projectBound {
		plan, err := s.savedPlan(ctx, eng.StateDir, planID)
		if err != nil {
			return nil, err
		}
		return s.previewDeployApply(ctx, args, planDeploymentView(ctx, eng), plan)
	}
	cli := callerOf(ctx) != nil
	plan, err := deployplan.Load(eng.StateDir, planID, cli)
	if err != nil {
		// Only a plan that is gone: one that is there and expired or
		// corrupt keeps Load's own words («Риск», conclusion 131, К1).
		if deployplan.Gone(eng.StateDir, planID) {
			if applied := s.appliedPlan(eng.StateDir, planID, nil, eng, cli); applied != nil {
				return nil, applied
			}
		}
		return nil, err
	}
	return s.previewDeployApply(ctx, args, eng, plan)
}

// checkDeployApplyState verifies that the local state.json is readable and
// valid before deploy_apply authenticates to IAM or queries Compute.
// A missing state.json is valid (first deploy or cleared state after plan
// creation) and returns an empty state file without error.
func checkDeployApplyState(stateDir string, projectBound bool) (*state.File, error) {
	path := state.DefaultPath(stateDir)
	sf, err := state.Read(path)
	if err == nil {
		return sf, nil
	}
	if st, lerr := os.Lstat(path); lerr == nil && st.IsDir() {
		if projectBound {
			return nil, state.UnavailableError(clierrors.Wrap(clierrors.CodeStateCorrupted, err.Error(), "", err))
		}
		var ce *clierrors.CLIError
		if stderrors.As(err, &ce) {
			return nil, clierrors.Wrap(clierrors.CodeStateCorrupted, ce.Message, ce.Hint, err)
		}
		return nil, clierrors.Wrap(clierrors.CodeStateCorrupted, err.Error(), "", err)
	}
	if projectBound {
		return nil, state.UnavailableError(err)
	}
	return nil, err
}

func (s *Registry) previewDeployApply(ctx context.Context, args map[string]any, eng *engine.Engine, plan *deployplan.Plan) (*Plan, error) {
	// A step that goes on with a VM that is gone makes no new one (D102).
	argVM := stringArg(args, continuedVMArg)
	cli := callerOf(ctx) != nil
	if argVM != "" && !isUUID(argVM) {
		return answered(s.deployApplyErr(continuedVMInvalidIDError(argVM, cli), argVM), true), nil
	}
	if _, err := checkDeployApplyState(eng.StateDir, s.projectBound); err != nil {
		earlyVMID := firstNonEmptyStr(argVM, planContinuationVMID(plan))
		return answered(s.deployApplyErr(err, earlyVMID), true), nil
	}
	rec := planRecordedDeployment(eng, plan)
	confirmedVMID, confirmedDesc, hasConfirmedVM := plan.ConfirmedCreatedVM()
	if !hasConfirmedVM && rec != nil && isUUID(rec.VMID) {
		confirmedVMID = rec.VMID
		hasConfirmedVM = true
	}
	if argVM != "" && hasConfirmedVM && argVM != confirmedVMID {
		return answered(s.deployApplyErr(planConfirmedVMConflictError(plan.PlanID, confirmedVMID, argVM, cli), confirmedVMID), true), nil
	}
	allowRenamed := argVM != "" && rec != nil && rec.VMID == argVM
	if err := s.continuedVM(ctx, "deploy_apply", args, plan.VM.Name, allowRenamed); err != nil {
		// For an already-confirmed VM created by this plan, a transient API
		// failure reading the VM card here (e.g. HTTP 500 on GET /vms/{id})
		// must not short-circuit into a bare status="error" without plan_id or
		// recorded floating_ip_id: defer to ApplyWithOptions so ensureFloatingIP
		// reports the canonical partial result (status=partial, plan_id, vm_id,
		// floating_ip_id, primaryUnconfirmedHint) while cancellations, 404s,
		// auth refusals, and name mismatches still fail immediately.
		reason := clierrors.Reason(err)
		deferCardReadErr := hasConfirmedVM && argVM == confirmedVMID && !floatingip.InvalidBinding(err) &&
			ctx.Err() == nil &&
			!stderrors.Is(err, context.Canceled) &&
			!stderrors.Is(err, context.DeadlineExceeded) &&
			(reason == clierrors.CodeAPIError || reason == clierrors.CodeAPIUnreachable)
		if !deferCardReadErr {
			return answered(s.deployApplyErr(err, argVM), true), nil
		}
	}
	continuedVMID := argVM
	if continuedVMID == "" && hasConfirmedVM {
		continuedVMID = confirmedVMID
	}
	if continuedVMID == "" && plan.Continuation != nil && isUUID(plan.Continuation.VMID) {
		continuedVMID = plan.Continuation.VMID
	}
	createdByPlan := hasConfirmedVM && confirmedVMID == continuedVMID
	createdDesc := ""
	if createdByPlan {
		createdDesc = confirmedDesc
	}
	if createdDesc == "" && plan.Continuation != nil && plan.Continuation.VMID == continuedVMID {
		createdDesc = plan.Continuation.Description
	}
	mode := vmAccessModeForConfig(ctx, eng.Config)
	// The keys deploy_apply appends are the ones the plan showed (R-68):
	// a key added since gets no SSH login nobody saw — refused before
	// anything is written, as deploy refuses a compose file changed since
	// its consent.
	if mode != VMAccessHTTP {
		if err := eng.EnsureSSHKey(); err != nil {
			return nil, err
		}
	}
	delivery, filled, localKey, err := deployPlanDelivery(ctx, eng, plan)
	if err != nil {
		return nil, err
	}
	if delivery == passwordFile || (delivery == personalPassword && needPersonalAccessFile(plan.Network.FloatingIP, callerOf(ctx) != nil, filled.CallerKey || localKey)) {
		if err := config.CheckVMAccess(); err != nil {
			return nil, err
		}
	}
	// The keys read here are the ones appended after the create: the file
	// is not read again, so a key written while the VM is made gets no
	// login either («Риск», conclusion 76).
	var approvedKeys []string
	approvedFile := ""
	if !plan.CallerSSHKey && eng.SSHPubKey != "" && plan.PublicKey == eng.SSHPubKey {
		approvedKeys, approvedFile = loadUserKeys(eng.StateDir)
		if userKeysHash(approvedKeys) != plan.UserKeysHash {
			return nil, errUserKeysChangedSincePlan(plan.PlanID, cli)
		}
	}
	preview := engine.PlanPreview(plan)
	var deployApplyAsk *floatingip.AskError
	var previewKey, previewSig, previewAnchorSig string
	var previewDeferCheck, previewRequireToken, previewChecked, savedApplied bool
	var curFIP deployApplyFIPPlan
	resumeVMID := continuedVMID
	if plan.Network.FloatingIP {
		fip := resolveDeployApplyFloatingIP(ctx, eng, plan, resumeVMID, false)
		if floatingip.InvalidBinding(fip.Err) {
			return nil, fip.Err
		}
		resumeVMID = firstNonEmptyStr(fip.TargetVMID, resumeVMID)
		previewKey = deployApplyFIPPreviewKey(eng, plan)
		previewToken := stringArg(args, "preview_token")
		var tokenTargetVMID string
		if c := callerOf(ctx); c != nil {
			if saved, ok := deployplan.LoadFIPPreview(eng.StateDir, plan.PlanID, plan.ProjectID); ok {
				savedVMID := firstNonEmptyStr(saved.TargetVMID, sigTargetVMID(saved.Sig))
				applySaved := func() {
					fip.Name = saved.Name
					fip.ID = saved.ID
					if savedVMID != "" && (stringArg(args, continuedVMArg) == "" || stringArg(args, continuedVMArg) == savedVMID) {
						fip.TargetVMID = savedVMID
						resumeVMID = savedVMID
					}
					fip.Reused = saved.Reused
					fip.Attached = saved.Attached || saved.FIPAction == "attached" || sigFIPAction(saved.Sig) == "attached"
					fip.Foreign = saved.Foreign || saved.FIPAction == "foreign" || sigFIPAction(saved.Sig) == "foreign"
					fip.OmitPreviewKey = saved.OmitPreviewKey || sigIsOmitPreviewKey(saved.Sig, saved.ID)
					fip.Checked = true
					savedApplied = true
				}
				if previewToken != "" && previewToken == saved.Token && validPreviewToken(saved.Token) &&
					saved.Nonce != "" && saved.Token == previewTokenFor(previewKey, saved.Sig, saved.Nonce) {
					tokenTargetVMID = savedVMID
					applySaved()
					s.rememberPreviewToken(ctx, previewKey, saved.Sig, saved.Token, saved.Nonce, saved.ExpiresAt)
				} else if previewToken == "" && !c.Yes && !fip.Checked && !fip.OmitPreviewKey && saved.Name != "" {
					applySaved()
				} else if previewToken == "" && c.Yes && fip.Checked {
					if saved.Sig != "" && saved.Sig != fip.sig() {
						previewAnchorSig = saved.Sig
					} else if saved.RequireToken {
						previewRequireToken = true
					}
				}
			}
		}
		if previewToken != "" && tokenTargetVMID == "" {
			if tokSig, tokStatus := s.checkPreviewSigWithToken(ctx, previewKey, previewToken); tokStatus == previewSigValid {
				tokenTargetVMID = sigTargetVMID(tokSig)
			}
		}
		if tokenTargetVMID != "" {
			explicitVMID := stringArg(args, continuedVMArg)
			if explicitVMID != "" && explicitVMID != tokenTargetVMID {
				return nil, clierrors.New(clierrors.CodeUsage,
					i18n.Tf("%s %s does not match the VM %s bound to preview_token; nothing was created",
						"%s %s не совпадает с ВМ %s, к которой привязан preview_token; ничего не создано",
						continuedVMArg, quoteCloud(explicitVMID), quoteCloud(tokenTargetVMID)),
					i18n.T("Request a fresh preview and confirm again.", "Запросите новое превью и подтвердите снова."))
			}
			if explicitVMID == "" {
				if err := s.continuedVMID(ctx, "deploy_apply", tokenTargetVMID, plan.VM.Name); err != nil {
					return nil, err
				}
			}
		}
		preview.SetFloatingIPAction(fip.previewAction())
		if !fip.OmitPreviewKey && fip.Name != "" {
			preview.Add("floating_ip_name", fip.Name)
		}
		if !fip.Checked && (!fip.OmitPreviewKey || fip.Err != nil) {
			preview.Add("floating_ip_name_checked", false)
		}
		if !fip.Checked && fip.Err != nil && fip.ID != "" {
			preview.Warnings = append(preview.Warnings, i18n.Tf(
				"could not verify recorded floating IP %s in the cloud; its current state will be checked again before applying",
				"не удалось проверить сохранённый floating IP %s в облаке; его текущее состояние будет проверено повторно перед применением",
				quoteCloud(fip.ID),
			))
		}
		deployApplyAsk = fip.Ask
		curFIP = fip
		previewChecked = fip.Checked
		previewSig = fip.sig()
		previewDeferCheck = !fip.Checked
	} else {
		targetVMID, checked := resolveDeployApplyTargetVM(ctx, eng, plan, resumeVMID, false)
		resumeVMID = firstNonEmptyStr(targetVMID, resumeVMID)
		previewKey = deployApplyFIPPreviewKey(eng, plan)
		previewToken := stringArg(args, "preview_token")
		var tokenTargetVMID string
		var savedPrivate deployplan.FIPPreview
		var hasSavedPrivate bool
		if c := callerOf(ctx); c != nil {
			savedPrivate, hasSavedPrivate = deployplan.LoadFIPPreview(eng.StateDir, plan.PlanID, plan.ProjectID)
			if hasSavedPrivate && previewToken != "" {
				if previewToken == savedPrivate.Token && validPreviewToken(savedPrivate.Token) &&
					savedPrivate.Nonce != "" && savedPrivate.Token == previewTokenFor(previewKey, savedPrivate.Sig, savedPrivate.Nonce) {
					savedVMID := firstNonEmptyStr(savedPrivate.TargetVMID, sigTargetVMID(savedPrivate.Sig))
					tokenTargetVMID = savedVMID
					if savedVMID != "" && (stringArg(args, continuedVMArg) == "" || stringArg(args, continuedVMArg) == savedVMID) {
						resumeVMID = savedVMID
					}
					checked = true
					savedApplied = true
					s.rememberPreviewToken(ctx, previewKey, savedPrivate.Sig, savedPrivate.Token, savedPrivate.Nonce, savedPrivate.ExpiresAt)
				}
			}
		}
		if previewToken != "" && tokenTargetVMID == "" {
			if tokSig, tokStatus := s.checkPreviewSigWithToken(ctx, previewKey, previewToken); tokStatus == previewSigValid {
				tokenTargetVMID = sigTargetVMID(tokSig)
			}
		}
		if tokenTargetVMID != "" {
			explicitVMID := stringArg(args, continuedVMArg)
			if explicitVMID != "" && explicitVMID != tokenTargetVMID {
				return nil, clierrors.New(clierrors.CodeUsage,
					i18n.Tf("%s %s does not match the VM %s bound to preview_token; nothing was created",
						"%s %s не совпадает с ВМ %s, к которой привязан preview_token; ничего не создано",
						continuedVMArg, quoteCloud(explicitVMID), quoteCloud(tokenTargetVMID)),
					i18n.T("Request a fresh preview and confirm again.", "Запросите новое превью и подтвердите снова."))
			}
			if explicitVMID == "" {
				if err := s.continuedVMID(ctx, "deploy_apply", tokenTargetVMID, plan.VM.Name); err != nil {
					return nil, err
				}
			}
			resumeVMID = firstNonEmptyStr(resumeVMID, tokenTargetVMID)
		}
		curFIP = deployApplyFIPPlan{TargetVMID: resumeVMID, OmitPreviewKey: true}
		previewChecked = checked
		previewSig = curFIP.sig()
		previewDeferCheck = !checked
		if c := callerOf(ctx); c != nil && hasSavedPrivate && previewToken == "" && c.Yes && checked {
			if savedPrivate.Sig != "" && savedPrivate.Sig != previewSig {
				previewAnchorSig = savedPrivate.Sig
			} else if savedPrivate.RequireToken {
				previewRequireToken = true
			}
		}
	}
	preview.Add("ssh_public_key", describeVMKey(plan.PublicKey, !plan.CallerSSHKey && eng.SSHPubKey != "" && plan.PublicKey == eng.SSHPubKey))
	if len(approvedKeys) > 0 {
		preview.Add("user_ssh_public_keys", userKeyNames(approvedKeys))
	}
	if resumeVMID != "" {
		preview.AdoptingVMID = resumeVMID
	}
	answer := map[string]any{
		"message":    deployApplyPreviewMessage(plan, resumeVMID),
		"plan_id":    plan.PlanID,
		"expires_at": plan.ExpiresAt,
		"preview":    preview,
	}
	planDigest, derr := deployplan.ExecutionDigest(plan)
	if derr != nil {
		return nil, derr
	}

	var target previewTarget
	preserveNoCreateFIP := false
	if continuedVMID != "" {
		recordedFIPID := strings.TrimSpace(firstNonEmptyStr(plan.RecordedFIPID, plan.Network.AttachFIPID))
		if rec != nil && rec.VMID == continuedVMID {
			if id := strings.TrimSpace(rec.FloatingIPID); id != "" {
				recordedFIPID = id
			}
		} else if rec == nil && plan.Continuation != nil && plan.Continuation.VMID == continuedVMID {
			if id := strings.TrimSpace(plan.Continuation.FloatingIPID); id != "" && recordedFIPID == "" {
				recordedFIPID = id
			}
		}
		var creates []string
		answer, creates = buildDeployApplyContinuationPreview(plan, continuedVMID, recordedFIPID, approvedKeys, cli, false)
		answer["preview"] = preview
		allowCreateFIP := len(creates) > 0
		if (callerYes(ctx) || rec == nil) && plan.Continuation != nil && plan.Continuation.VMID == continuedVMID &&
			plan.Continuation.AllowCreateFIP != nil && !*plan.Continuation.AllowCreateFIP {
			// A prior preview approved continuation with creates: [] (no new FIP).
			// Do not let CLI --yes or a re-preview after local state was cleared
			// silently upgrade the binding to allow creating a paid floating IP;
			// let step 2 verify under LockApply and stop with confirmation_required
			// if a new FIP would be reserved.
			preserveNoCreateFIP = true
			allowCreateFIP = false
			if recordedFIPID == "" {
				recordedFIPID = plan.Continuation.FloatingIPID
			}
		}
		target = previewTarget{
			VMID:           continuedVMID,
			FloatingIPID:   recordedFIPID,
			AllowCreateFIP: allowCreateFIPPtr(allowCreateFIP),
			PlanDigest:     planDigest,
			RequireDiskPin: !callerYes(ctx) && !s.readOnly,
		}
	} else {
		target = previewTarget{
			PlanDigest:     planDigest,
			RequireDiskPin: !callerYes(ctx) && !s.readOnly,
		}
	}
	previewSession, targetKey := deployApplyPreviewKey(ctx, eng, plan)
	persistPreview := func(shown previewTarget) (string, bool) {
		if shown.VMID == "" {
			if !callerYes(ctx) && !s.readOnly && shown.PlanDigest != "" {
				if serr := savePersistedPlanPreview(eng.StateDir, plan.PlanID, shown.PlanDigest); serr != nil {
					return s.deployApplyErr(s.planSaveError(plan.PlanID, serr), ""), true
				}
				if !plan.PreviewPinned {
					unlock, lerr := deployplan.LockApply(eng.StateDir, plan, cli)
					if lerr != nil {
						if s.projectBound {
							lerr = clierrors.New(clierrors.CodeConfigInvalid,
								i18n.T("Could not lock the deployment plan.", "Не удалось заблокировать план развёртывания."),
								i18n.T("Wait for any running deploy_apply to finish. If this persists, ask the server operator to check the plan storage.", "Дождитесь завершения активного deploy_apply. Если ошибка повторится, попросите оператора проверить хранилище планов."))
						}
						return s.deployApplyErr(lerr, ""), true
					}
					defer unlock()
					current, rerr := s.reloadPlanLocked(eng, plan.PlanID, cli)
					if rerr != nil {
						return s.deployApplyErr(rerr, ""), true
					}
					if !planExecutionParamsEqual(current, plan) {
						return s.deployApplyErr(planChangedAfterPreviewError(cli), ""), true
					}
					if !current.PreviewPinned {
						cp := *current
						cp.PreviewPinned = true
						if serr := deployplan.Save(eng.StateDir, &cp); serr != nil {
							return s.deployApplyErr(s.planSaveError(plan.PlanID, serr), ""), true
						}
					}
				}
			}
			return "", false
		}
		if hasConfirmedVM && shown.VMID != confirmedVMID {
			return s.deployApplyErr(planConfirmedVMConflictError(plan.PlanID, confirmedVMID, shown.VMID, cli), confirmedVMID), true
		}
		if s.readOnly {
			return "", false
		}
		unlock, lerr := deployplan.LockApply(eng.StateDir, plan, cli)
		if lerr != nil {
			if s.projectBound {
				lerr = clierrors.New(clierrors.CodeConfigInvalid,
					i18n.T("Could not lock the deployment plan.", "Не удалось заблокировать план развёртывания."),
					i18n.T("Wait for any running deploy_apply to finish. If this persists, ask the server operator to check the plan storage.", "Дождитесь завершения активного deploy_apply. Если ошибка повторится, попросите оператора проверить хранилище планов."))
			}
			return s.deployApplyErr(lerr, shown.VMID), true
		}
		defer unlock()
		current, rerr := s.reloadPlanLocked(eng, plan.PlanID, cli)
		if rerr != nil {
			return s.deployApplyErr(rerr, shown.VMID), true
		}
		if !planExecutionParamsEqual(current, plan) {
			return s.deployApplyErr(planChangedAfterPreviewError(cli), shown.VMID), true
		}
		if curConfirmedID, _, curHasConfirmed := current.ConfirmedCreatedVM(); curHasConfirmed && shown.VMID != curConfirmedID {
			return s.deployApplyErr(planConfirmedVMConflictError(plan.PlanID, curConfirmedID, shown.VMID, cli), curConfirmedID), true
		}
		markPinned := false
		if !callerYes(ctx) && shown.PlanDigest != "" {
			if serr := savePersistedPlanPreview(eng.StateDir, plan.PlanID, shown.PlanDigest); serr != nil {
				return s.deployApplyErr(s.planSaveError(plan.PlanID, serr), shown.VMID), true
			}
			markPinned = !current.PreviewPinned
		}
		if preserveNoCreateFIP {
			if markPinned {
				cp := *current
				cp.PreviewPinned = true
				if serr := deployplan.Save(eng.StateDir, &cp); serr != nil {
					return s.deployApplyErr(s.planSaveError(plan.PlanID, serr), shown.VMID), true
				}
			}
			return "", false
		}
		previewExpectedIP := ""
		if rec != nil && rec.VMID == continuedVMID {
			previewExpectedIP = rec.ExpectedPublicIP()
		} else if plan.Continuation != nil && plan.Continuation.VMID == continuedVMID {
			previewExpectedIP = strings.TrimSpace(plan.Continuation.ExpectedVMIP)
		}
		if _, serr := s.persistPlanContinuationLocked(eng.StateDir, current, &deployplan.ContinuationBinding{
			VMID:           shown.VMID,
			FloatingIPID:   shown.FloatingIPID,
			ExpectedVMIP:   previewExpectedIP,
			AllowCreateFIP: shown.AllowCreateFIP,
			CreatedByPlan:  createdByPlan,
			Description:    createdDesc,
		}, true); serr != nil {
			return s.deployApplyErr(s.planSaveError(plan.PlanID, serr), shown.VMID), true
		}
		if markPinned && !current.PreviewPinned {
			cp := *current
			cp.PreviewPinned = true
			if serr := deployplan.Save(eng.StateDir, &cp); serr != nil {
				return s.deployApplyErr(s.planSaveError(plan.PlanID, serr), shown.VMID), true
			}
		}
		return "", false
	}
	if resumeVMID != "" {
		answer["vm_id"] = resumeVMID
	}
	// The address an earlier apply asked for with no answer, not listed
	// now: the question, with or without consent (D107).
	if deployApplyAsk != nil {
		if cli && continuedVMID == "" {
			answer["message"] = i18n.Tf("evo deploy apply %s executes this plan: it creates VM %s (billable). preview has the VM, its SSH keys and the monthly cost evo deploy plan quoted for it.",
				"evo deploy apply %s выполнит этот план: создаст ВМ %s (платно). В preview — ВМ, её ключи SSH и цена в месяц, которую назвал evo deploy plan.", plan.PlanID, plan.VM.Name)
		}
		if errText, errFlag := persistPreview(target); errText != "" {
			return answered(errText, errFlag), nil
		}
		if target.hasBinding() {
			s.recordPreviewTarget(previewSession, targetKey, target)
		} else {
			s.clearPreviewTarget(targetKey)
		}
		return answered(s.addressQuestion(ctx, "deploy_apply", eng, deployApplyAsk, answer), false), nil
	}
	previewChangedWarning := i18n.T("The floating IP selection changed since the previous preview. Review the updated preview and confirm again.",
		"Выбор floating IP изменился после предыдущего превью. Проверьте обновлённое превью и подтвердите снова.")
	if !plan.Network.FloatingIP {
		previewChangedWarning = i18n.T("The target VM action changed since the previous preview. Review the updated preview and confirm again.",
			"Действие для целевой ВМ изменилось после предыдущего превью. Проверьте обновлённое превью и подтвердите снова.")
	}
	if resumeVMID != "" && previewAnchorSig != "" && sigVMAction(previewAnchorSig) == "create" {
		previewChangedWarning = vmActionChangeWarning(plan.Network.FloatingIP, plan.VM.Name, resumeVMID)
	}
	plannedContinuedVMID := continuedVMID
	return &Plan{
		Preview:               answer,
		PreviewTargetSession:  previewSession,
		PreviewTargetKey:      targetKey,
		PreviewTarget:         target,
		OnPreviewShown:        persistPreview,
		PreviewKey:            previewKey,
		PreviewSig:            previewSig,
		PreviewSigMatches:     curFIP.matchesPreview,
		PreviewAnchorSig:      previewAnchorSig,
		PreviewRequireToken:   previewRequireToken,
		PreviewDeferCheck:     previewDeferCheck,
		PreviewChangedWarning: previewChangedWarning,
		OnPreviewIssued: func(ctx context.Context, tok string, previewChanged bool, out map[string]any) (string, bool) {
			c := callerOf(ctx)
			if c == nil || !previewChecked {
				return "", false
			}
			if previewChanged {
				if err := s.persistDeployApplyFIPPreviewWithRequire(ctx, eng, plan, curFIP, tok, true); err != nil {
					return s.deployApplyFIPPreviewPersistError(plan, curFIP, resumeVMID, err), true
				}
				out["hint"] = deployApplyReconfirmCLIHint(plan.Network.FloatingIP, plan.PlanID, resumeVMID, curFIP.Name, tok)
				return "", false
			}
			if !c.Yes && !c.DryRun && !savedApplied {
				_ = s.persistDeployApplyFIPPreviewWithRequire(ctx, eng, plan, curFIP, tok, false)
			}
			return "", false
		},
		Execute: func(ctx context.Context) (string, bool) {
			return s.applyWithPlanLock(ctx, args, eng, plan, plannedContinuedVMID, approvedKeys, approvedFile, previewSig, previewDeferCheck)
		},
	}, nil
}

func allowCreateFIPPtr(v bool) *bool { return &v }

func callerYes(ctx context.Context) bool {
	c := callerOf(ctx)
	return c != nil && c.Yes && !c.DryRun
}

func continuationEqual(a, b *deployplan.ContinuationBinding) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	if a.VMID != b.VMID || a.FloatingIPID != b.FloatingIPID || a.ExpectedVMIP != b.ExpectedVMIP || a.CreatedByPlan != b.CreatedByPlan || a.Description != b.Description {
		return false
	}
	if (a.AllowCreateFIP == nil) != (b.AllowCreateFIP == nil) {
		return false
	}
	return a.AllowCreateFIP == nil || *a.AllowCreateFIP == *b.AllowCreateFIP
}

func planChangedAfterPreviewError(cli bool) error {
	changedHint := i18n.T("Run deploy_plan again and review the new plan.", "Выполните deploy_plan заново и проверьте новый план.")
	if cli {
		changedHint = i18n.T("Run evo deploy plan again and review the new plan.", "Выполните evo deploy plan заново и проверьте новый план.")
	}
	return clierrors.New(clierrors.CodeConfigInvalid,
		i18n.T("The deployment plan changed after preview.", "План развёртывания изменился после предпросмотра."),
		changedHint)
}

// planExecutionParamsEqual reports whether two loaded plans agree on all
// immutable execution parameters (everything except continuation/created-VM
// provenance and runtime-only fields).
func planExecutionParamsEqual(a, b *deployplan.Plan) bool {
	if a == nil || b == nil {
		return a == b
	}
	ac := *a
	bc := *b
	ac.CreatedVM, bc.CreatedVM = nil, nil
	ac.Continuation, bc.Continuation = nil, nil
	ac.PreviewPinned, bc.PreviewPinned = false, false
	ac.FIPPreview, bc.FIPPreview = nil, nil
	ac.Owned, bc.Owned = nil, nil
	ac.FloatingIPName, bc.FloatingIPName = "", ""
	ac.LostFIPs, bc.LostFIPs = nil, nil
	ac.RecordedFIPID, bc.RecordedFIPID = "", ""
	ac.RecordedVMIP, bc.RecordedVMIP = "", ""
	ac.DisallowCreateFIP, bc.DisallowCreateFIP = false, false
	return reflect.DeepEqual(ac, bc)
}

func createdVMEqual(a, b *deployplan.CreatedVMBinding) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.VMID == b.VMID && a.Description == b.Description
}

func planConfirmedVMConflictError(planID, confirmedVMID, requestedVMID string, cli bool) error {
	msg := i18n.Tf("plan %q is already bound to VM %s created by this plan and cannot be switched to another VM %s; nothing was created",
		"план %q уже привязан к созданной им ВМ %s и не может быть переключён на другую ВМ %s; ничего не создано",
		planID, quoteCloud(confirmedVMID), quoteCloud(requestedVMID))
	if cli {
		return clierrors.New(clierrors.CodeUsage, msg,
			i18n.Tf("Continue the original VM with evo deploy apply %[1]s --vm-id %[2]s (or without --vm-id), or inspect it with evo vm get %[2]s.",
				"Продолжите исходную ВМ командой evo deploy apply %[1]s --vm-id %[2]s (или без --vm-id) либо проверьте её командой evo vm get %[2]s.",
				planID, confirmedVMID))
	}
	return clierrors.New(clierrors.CodeUsage, msg,
		i18n.Tf("Continue the original VM with deploy_apply (plan_id %[1]q, vm_id %[2]s) or without vm_id, or inspect it with vm_get (vm_id %[2]s).",
			"Продолжите исходную ВМ через deploy_apply (plan_id %[1]q, vm_id %[2]s) или без vm_id либо проверьте её через vm_get (vm_id %[2]s).",
			planID, confirmedVMID))
}

func (s *Registry) reloadPlanLocked(eng *engine.Engine, planID string, cli bool) (*deployplan.Plan, error) {
	if s.projectBound {
		admit := s.sameRecordProject(eng.Config.ProjectID)
		current, err := deployplan.LoadFor(eng.StateDir, planID, admit, cli)
		if err != nil {
			if deployplan.Gone(eng.StateDir, planID) {
				if applied := s.appliedPlan(eng.StateDir, planID, admit, eng, cli); applied != nil {
					return nil, applied
				}
			}
			return nil, err
		}
		return current, nil
	}
	current, err := deployplan.Load(eng.StateDir, planID, cli)
	if err != nil {
		if deployplan.Gone(eng.StateDir, planID) {
			if applied := s.appliedPlan(eng.StateDir, planID, nil, eng, cli); applied != nil {
				return nil, applied
			}
		}
		return nil, err
	}
	return current, nil
}

// persistPlanContinuationLocked writes continuation and immutable creation
// provenance to the plan file while the caller holds deployplan.LockApply.
// Callers must pass the latest plan reloaded from disk under the lock.
// If writing to disk fails, plan is left untouched in memory and the save error
// is returned.
func (s *Registry) persistPlanContinuationLocked(stateDir string, plan *deployplan.Plan, b *deployplan.ContinuationBinding, fromPreview bool) (bool, error) {
	if s.readOnly || plan == nil || stateDir == "" || b == nil || strings.TrimSpace(b.VMID) == "" {
		return false, nil
	}
	cb := *b
	if b.AllowCreateFIP != nil {
		v := *b.AllowCreateFIP
		cb.AllowCreateFIP = &v
	}
	nextCreated := plan.CreatedVM
	if confirmedID, confirmedDesc, ok := plan.ConfirmedCreatedVM(); ok {
		if cb.VMID != confirmedID {
			// Confirmed creation provenance is immutable and never replaced by
			// another VM UUID.
			return false, nil
		}
		cb.CreatedByPlan = true
		if cb.Description == "" {
			cb.Description = confirmedDesc
		}
		nextCreated = &deployplan.CreatedVMBinding{
			VMID:        confirmedID,
			Description: cb.Description,
		}
	} else if cb.CreatedByPlan && isUUID(cb.VMID) {
		nextCreated = &deployplan.CreatedVMBinding{
			VMID:        cb.VMID,
			Description: cb.Description,
		}
	}
	if plan.Continuation != nil && plan.Continuation.VMID == cb.VMID {
		if cb.ExpectedVMIP == "" {
			cb.ExpectedVMIP = plan.Continuation.ExpectedVMIP
		}
		if cb.Description == "" {
			cb.Description = plan.Continuation.Description
			if nextCreated != nil && nextCreated.VMID == cb.VMID && nextCreated.Description == "" {
				nextCreated.Description = cb.Description
			}
		}
		if fromPreview {
			if cb.FloatingIPID == "" {
				cb.FloatingIPID = plan.Continuation.FloatingIPID
			}
			if plan.Continuation.AllowCreateFIP != nil && !*plan.Continuation.AllowCreateFIP {
				v := false
				cb.AllowCreateFIP = &v
			}
		}
	}
	if continuationEqual(plan.Continuation, &cb) && createdVMEqual(plan.CreatedVM, nextCreated) {
		return true, nil
	}
	cp := *plan
	cp.Continuation = &cb
	cp.CreatedVM = nextCreated
	if err := deployplan.Save(stateDir, &cp); err != nil {
		return false, err
	}
	plan.Continuation = &cb
	plan.CreatedVM = nextCreated
	return true, nil
}

func (s *Registry) planSaveError(planID string, err error) error {
	if s.projectBound {
		return clierrors.New(clierrors.CodeConfigInvalid,
			i18n.T("Could not save the deployment plan.", "Не удалось сохранить план развёртывания."),
			i18n.T("Ask the server operator to check the plan storage and retry.", "Попросите оператора сервера проверить хранилище планов и повторите вызов."))
	}
	return clierrors.Wrap(clierrors.CodeStateCorrupted,
		i18n.Tf("could not save deployment plan %q: %v", "не удалось сохранить план развёртывания %q: %v", planID, err),
		i18n.T("Check write permissions and integrity of .evo/plans and retry.", "Проверьте права записи и целостность каталога .evo/plans и повторите вызов."),
		err)
}

func planContinuationVMID(plan *deployplan.Plan) string {
	return plan.ContinuationVMID()
}

func (s *Registry) deployApplyErr(err error, vmID string) string {
	reason := clierrors.Reason(err)
	if isUUID(vmID) && (!s.projectBound || (reason != clierrors.CodeNotFound && reason != clierrors.CodeConfigInvalid && reason != clierrors.CodeStateCorrupted)) {
		return errAnswer(err, map[string]any{"vm_id": vmID})
	}
	return errResult(err)
}

func deployApplyForeignVMResult(name, id, status, continuedID string) (string, bool) {
	fields := map[string]any{"existing_id": id}
	if vmID := firstNonEmptyStr(continuedID, id); isUUID(vmID) {
		fields["vm_id"] = vmID
	}
	return errAnswer(clierrors.New(clierrors.CodeUsage,
		i18n.Tf("a VM named %q already exists (%s), and this folder's evo did not create it (its state does not record it); nothing was created",
			"ВМ с именем %q уже есть (%s), и её создал не evo этой папки (в её state её нет); ничего не создано", name, provision.VMIDStatus(id, status)),
		i18n.T("Pick another name (name). Whether to delete that VM, ask the person: it may be someone else's.",
			"Выберите другое имя (name). Удалять ли ту ВМ, спросите человека: она может быть чужой.")),
		fields), true
}

func buildDeployApplyContinuationPreview(plan *deployplan.Plan, continuedVMID, recordedFIPID string, approvedKeys []string, cli, fipMissingReconfirm bool) (map[string]any, []string) {
	fipMonthly := pricing.FloatingIPMonthlyRub()
	creates := []string{}
	actions := []string{
		i18n.Tf("adopt existing VM %s (no new VM is created)", "подхватить существующую ВМ %s (новая ВМ не создаётся)", quoteCloud(continuedVMID)),
	}
	if plan.Network.FloatingIP {
		if recordedFIPID != "" {
			actions = append(actions, i18n.Tf("confirm attachment of floating IP %s without reserving a second address",
				"подтвердить привязку floating IP %s без резервирования второго адреса", quoteCloud(recordedFIPID)))
		} else {
			creates = append(creates, "floating_ip")
			actions = append(actions, i18n.Tf("verify or attach a floating IP if not yet attached (billed at about %.2f ₽/month if a new address is reserved)",
				"проверить или привязать floating IP, если ещё не привязан (около %.2f ₽/мес при резервировании нового адреса)", fipMonthly))
		}
		actions = append(actions, i18n.T("wait for SSH port 22 after the floating IP is confirmed",
			"дождаться SSH на порту 22 после подтверждения floating IP"))
	}
	if len(plan.Ports) > 0 {
		portStrs := make([]string, len(plan.Ports))
		for i, p := range plan.Ports {
			portStrs[i] = strconv.Itoa(p)
		}
		actions = append(actions, i18n.Tf("open planned security group ports (%s)",
			"открыть запланированные порты в группе безопасности (%s)", strings.Join(portStrs, ", ")))
	}
	if len(approvedKeys) > 0 {
		actions = append(actions, i18n.T("install approved user SSH keys", "установить одобренные ключи SSH пользователя"))
	}

	var previewMsg string
	if cli {
		cmdLabel := "evo deploy apply " + plan.PlanID
		if isUUID(continuedVMID) {
			cmdLabel += " --vm-id " + continuedVMID
		}
		switch {
		case fipMissingReconfirm:
			previewMsg = i18n.Tf("The previously recorded floating IP is no longer present for VM %s: %s would reserve a new floating IP (about %.2f ₽/month). Fresh confirmation is required; no floating IP was reserved.",
				"Ранее записанный floating IP больше не найден для ВМ %s: %s может зарезервировать новый floating IP (около %.2f ₽/мес). Требуется новое подтверждение; floating IP не резервировался.",
				quoteCloud(continuedVMID), cmdLabel, fipMonthly)
		case len(creates) > 0:
			previewMsg = i18n.Tf("%s continues existing VM %s (no new VM is created; a floating IP may be reserved if the VM has none, about %.2f ₽/month).",
				"%s продолжит настройку существующей ВМ %s (новая ВМ не создаётся; при отсутствии адреса может быть зарезервирован floating IP, около %.2f ₽/мес).",
				cmdLabel, quoteCloud(continuedVMID), fipMonthly)
		default:
			previewMsg = i18n.Tf("%s continues existing VM %s (no new VM is created; only the remaining steps of the plan are completed).",
				"%s продолжит настройку существующей ВМ %s (новая ВМ не создаётся; выполняются только оставшиеся шаги плана).",
				cmdLabel, quoteCloud(continuedVMID))
		}
	} else {
		switch {
		case fipMissingReconfirm:
			previewMsg = i18n.Tf("The previously recorded floating IP is no longer present for VM %s from plan %s: deploy_apply would reserve a new floating IP (about %.2f ₽/month). Fresh confirmation is required; no floating IP was reserved.",
				"Ранее записанный floating IP больше не найден для ВМ %s по плану %s: deploy_apply может зарезервировать новый floating IP (около %.2f ₽/мес). Требуется новое подтверждение; floating IP не резервировался.",
				quoteCloud(continuedVMID), plan.PlanID, fipMonthly)
		case len(creates) > 0:
			previewMsg = i18n.Tf("deploy_apply continues existing VM %s from plan %s (no new VM is created; a floating IP may be reserved if the VM has none, about %.2f ₽/month).",
				"deploy_apply продолжит настраивать существующую ВМ %s по плану %s. Новая ВМ не создаётся. Если адреса нет, может быть зарезервирован floating IP за %.2f ₽/мес.",
				quoteCloud(continuedVMID), plan.PlanID, fipMonthly)
		default:
			previewMsg = i18n.Tf("deploy_apply continues existing VM %s from plan %s (no new VM is created; only the remaining steps of the plan are completed).",
				"deploy_apply продолжит настраивать существующую ВМ %s по плану %s. Новая ВМ не создаётся. Выполняются только оставшиеся шаги плана.",
				quoteCloud(continuedVMID), plan.PlanID)
		}
	}
	answer := map[string]any{
		"message":              previewMsg,
		"continue_existing_vm": true,
		"vm_id":                continuedVMID,
		"project_id":           plan.ProjectID,
		"plan_id":              plan.PlanID,
		"expires_at":           plan.ExpiresAt,
		"actions":              actions,
		"creates":              creates,
	}
	if recordedFIPID != "" {
		answer["floating_ip_id"] = recordedFIPID
	}
	if len(creates) > 0 {
		answer["floating_ip_monthly_rub"] = fipMonthly
	}
	if len(approvedKeys) > 0 {
		answer["user_ssh_public_keys"] = userKeyNames(approvedKeys)
	}
	return answer, creates
}

func deployApplyPreviewKey(ctx context.Context, eng *engine.Engine, plan *deployplan.Plan) (session, key string) {
	session = consentSession(ctx)
	planID := ""
	if plan != nil {
		planID = plan.PlanID
	}
	stateDir := ""
	if eng != nil {
		stateDir = filepath.Clean(eng.StateDir)
	}
	return session, session + "\x00deploy_apply\x00" + stateDir + "\x00" + planID
}

func (s *Registry) planChangedUpdatedPreview(eng *engine.Engine, plan *deployplan.Plan, continuedVMID string, approvedKeys []string, cli bool) string {
	warning := i18n.T(
		"The saved deployment plan changed since the previous preview (parameters such as disk size, project, VM name, or network no longer match). No VM or floating IP was created. Review this updated preview and request a fresh preview before confirming.",
		"Сохранённый план развёртывания изменился после предыдущего превью (параметры вроде размера диска, проекта, имени ВМ или сети больше не совпадают). ВМ и floating IP не создавались. Проверьте обновлённое превью и запросите новое превью перед подтверждением.",
	)
	var updated map[string]any
	if continuedVMID != "" {
		recordedFIPID := strings.TrimSpace(firstNonEmptyStr(plan.RecordedFIPID, plan.Network.AttachFIPID))
		if rec := planRecordedDeployment(eng, plan); rec != nil && rec.VMID == continuedVMID && strings.TrimSpace(rec.FloatingIPID) != "" {
			recordedFIPID = strings.TrimSpace(rec.FloatingIPID)
		} else if plan.Continuation != nil && plan.Continuation.VMID == continuedVMID && strings.TrimSpace(plan.Continuation.FloatingIPID) != "" && recordedFIPID == "" {
			recordedFIPID = strings.TrimSpace(plan.Continuation.FloatingIPID)
		}
		updated, _ = buildDeployApplyContinuationPreview(plan, continuedVMID, recordedFIPID, approvedKeys, cli, false)
	} else {
		preview := engine.PlanPreview(plan)
		preview.Add("ssh_public_key", describeVMKey(plan.PublicKey, !plan.CallerSSHKey && eng.SSHPubKey != "" && plan.PublicKey == eng.SSHPubKey))
		if len(approvedKeys) > 0 {
			preview.Add("user_ssh_public_keys", userKeyNames(approvedKeys))
		}
		updated = map[string]any{
			"message":    warning,
			"plan_id":    plan.PlanID,
			"expires_at": plan.ExpiresAt,
			"preview":    preview,
		}
	}
	updated["status"] = "confirmation_required"
	updated["reason"] = clierrors.CodeConfirmationRequired
	updated["plan_changed_since_preview"] = true
	updated["warning"] = warning
	if continuedVMID != "" {
		updated["message"] = warning
	}
	return toJSON(updated)
}

// applyWithPlanLock creates the VM of plan, with consent; approvedKeys are
// the user's keys the plan showed and planDeployApply checked.
func (s *Registry) applyWithPlanLock(ctx context.Context, args map[string]any, eng *engine.Engine, plan *deployplan.Plan,
	plannedContinuedVMID string, approvedKeys []string, approvedFile, previewSig string, previewDeferCheck bool) (string, bool) {
	planID := plan.PlanID
	earlyVMID := firstNonEmptyStr(stringArg(args, continuedVMArg), plannedContinuedVMID, planContinuationVMID(plan))
	cli := callerOf(ctx) != nil
	unlock, err := deployplan.LockApply(eng.StateDir, plan, cli)
	if err != nil {
		if s.projectBound {
			err = clierrors.New(clierrors.CodeConfigInvalid, i18n.T("Could not lock the deployment plan.", "Не удалось заблокировать план развёртывания."), i18n.T("Wait for any running deploy_apply to finish. If this persists, ask the server operator to check the plan storage.", "Дождитесь завершения активного deploy_apply. Если ошибка повторится, попросите оператора проверить хранилище планов."))
		}
		return s.deployApplyErr(err, earlyVMID), true
	}
	defer unlock()
	if s.projectBound {
		current, err := deployplan.LoadFor(eng.StateDir, planID, s.sameRecordProject(eng.Config.ProjectID), cli)
		if err != nil {
			return s.deployApplyErr(err, earlyVMID), true
		}
		if reqVM := stringArg(args, continuedVMArg); reqVM != "" {
			if confirmedVMID, _, hasConfirmed := current.ConfirmedCreatedVM(); hasConfirmed && reqVM != confirmedVMID {
				return s.deployApplyErr(planConfirmedVMConflictError(planID, confirmedVMID, reqVM, cli), confirmedVMID), true
			}
		}
		if !reflect.DeepEqual(current, plan) {
			return s.deployApplyErr(planChangedAfterPreviewError(cli), earlyVMID), true
		}
		plan = current
		if _, err := checkDeployApplyState(eng.StateDir, true); err != nil {
			return s.deployApplyErr(err, earlyVMID), true
		}
		eng = planDeploymentView(ctx, eng)
	} else {
		current, rerr := s.reloadPlanLocked(eng, planID, cli)
		if rerr != nil {
			return s.deployApplyErr(rerr, earlyVMID), true
		}
		if reqVM := stringArg(args, continuedVMArg); reqVM != "" {
			if confirmedVMID, _, hasConfirmed := current.ConfirmedCreatedVM(); hasConfirmed && reqVM != confirmedVMID {
				return s.deployApplyErr(planConfirmedVMConflictError(planID, confirmedVMID, reqVM, cli), confirmedVMID), true
			}
		}
		if !planExecutionParamsEqual(current, plan) {
			return s.deployApplyErr(planChangedAfterPreviewError(cli), earlyVMID), true
		}
		plan = current
		if _, err := checkDeployApplyState(eng.StateDir, false); err != nil {
			return s.deployApplyErr(err, earlyVMID), true
		}
	}
	curDigest, derr := deployplan.ExecutionDigest(plan)
	if derr != nil {
		return s.deployApplyErr(derr, earlyVMID), true
	}
	memTarget, hasMemTarget := previewTargetFrom(ctx)
	diskDigest, diskStatus := loadPersistedPlanPreview(eng.StateDir, planID)
	needDiskPin := plan.PreviewPinned || (hasMemTarget && memTarget.RequireDiskPin)
	if (hasMemTarget && memTarget.PlanDigest != "" && memTarget.PlanDigest != curDigest) ||
		diskStatus == deployPinDiskCorrupt ||
		(diskStatus == deployPinDiskFound && diskDigest != curDigest) ||
		(needDiskPin && diskStatus != deployPinDiskFound) {
		return s.planChangedUpdatedPreview(eng, plan, earlyVMID, approvedKeys, cli), true
	}
	// Re-verify the actual plan and access delivery under the apply lock
	// before requesting an IAM token or querying Compute.
	delivery, filled, localKey, err := deployPlanDelivery(ctx, eng, plan)
	if err != nil {
		return s.deployApplyErr(err, earlyVMID), true
	}
	if delivery == passwordFile || (delivery == personalPassword && needPersonalAccessFile(plan.Network.FloatingIP, callerOf(ctx) != nil, filled.CallerKey || localKey)) {
		if err := config.CheckVMAccess(); err != nil {
			return s.deployApplyErr(err, earlyVMID), true
		}
	}
	if err := authorize(ctx, eng); err != nil {
		return s.deployApplyErr(err, earlyVMID), true
	}
	// The person at the CLI, and an MCP client that asked, see the stages
	// as they go, in the words of deploy (Caller.Progress, WithProgress).
	pp, _ := progressOf(ctx)
	show := &deployplan.Progress{OperatorSSH: s.projectBound && localKey, P: pp, Wait: eng.VMWaitLine(pp), Ports: func(r sgrules.OpenResult, rec *state.DeploymentRecord) {
		engine.ShowOpenedPorts(pp, r, rec, cmp.Or(rec.SecurityGroupName, rec.SecurityGroupID))
	}}
	// The wait of an MCP call ends with its budget, of wait=false at once
	// (D69); the CLI waits as before.
	var until time.Time
	if left, capped := s.waitLeft(ctx, args); capped {
		// wall-clock: the end of the call's wait, D69.
		until = time.Now().Add(left)
	}
	continuedID := stringArg(args, continuedVMArg)
	if confirmedVMID, _, hasConfirmed := plan.ConfirmedCreatedVM(); hasConfirmed && continuedID != "" && continuedID != confirmedVMID {
		return s.deployApplyErr(planConfirmedVMConflictError(planID, confirmedVMID, continuedID, cli), confirmedVMID), true
	}
	if continuedID == "" {
		continuedID = firstNonEmptyStr(memTarget.VMID, plannedContinuedVMID, planContinuationVMID(plan))
	}
	disallowCreateFIP := false
	if plan.Network.FloatingIP && continuedID != "" {
		if hasMemTarget && memTarget.VMID == continuedID && memTarget.AllowCreateFIP != nil {
			disallowCreateFIP = !*memTarget.AllowCreateFIP
		} else if plan.Continuation != nil && plan.Continuation.VMID == continuedID && plan.Continuation.AllowCreateFIP != nil {
			disallowCreateFIP = !*plan.Continuation.AllowCreateFIP
		}
	}
	expectedSig, hasExpectedSig := confirmedPreviewSig(ctx)
	tokenTargetVMID := sigTargetVMID(expectedSig)
	if continuedID != "" && tokenTargetVMID != "" && continuedID != tokenTargetVMID {
		return errResult(clierrors.New(clierrors.CodeUsage,
			i18n.Tf("%s %s does not match the VM %s bound to preview_token; nothing was created",
				"%s %s не совпадает с ВМ %s, к которой привязан preview_token; ничего не создано",
				continuedVMArg, quoteCloud(continuedID), quoteCloud(tokenTargetVMID)),
			i18n.T("Request a fresh preview and confirm again.", "Запросите новое превью и подтвердите снова."))), true
	}
	requiredVMID := firstNonEmptyStr(continuedID, tokenTargetVMID)
	if requiredVMID != "" && requiredVMID != plannedContinuedVMID {
		// Re-verify the continued VM under the plan lock so a VM deleted
		// between preview and confirmation never falls through to CreateVMChecked.
		if err := verifyContinuedVM(ctx, eng, "deploy_apply", requiredVMID, plan.VM.Name); err != nil {
			return errResult(err), true
		}
	}
	adoptOnlyVMID := requiredVMID
	requireCreate := false
	if plan.Network.FloatingIP {
		fip := resolveDeployApplyFloatingIP(ctx, eng, plan, requiredVMID, true)
		if fip.Ask != nil {
			return s.addressQuestion(ctx, "deploy_apply", eng, fip.Ask, nil), false
		}
		if !fip.Checked && fip.Err != nil {
			if hasExpectedSig {
				s.rememberPreviewSig(ctx, deployApplyFIPPreviewKey(eng, plan), expectedSig)
			}
			fields := map[string]any{"plan_id": plan.PlanID}
			if vmID := firstNonEmptyStr(fip.TargetVMID, requiredVMID); vmID != "" {
				fields["vm_id"] = vmID
			}
			if floatingip.InvalidBinding(fip.Err) {
				return errAnswer(fip.Err, fields), true
			}
			code := clierrors.Reason(fip.Err)
			if code == clierrors.CodeVMNotFound && requiredVMID != "" {
				return errAnswer(continuedVMGoneError("deploy_apply", requiredVMID, cli), fields), true
			}
			if code == "" || code == clierrors.ReasonGeneral {
				code = clierrors.CodeAPIError
			}
			return errAnswer(clierrors.Wrap(code,
				i18n.Tf("could not verify floating IP availability before creating VM %s (%s); nothing was created",
					"не удалось проверить доступность floating IP до создания ВМ %s (%s); ничего не создано",
					quoteCloud(plan.VM.Name), code),
				i18n.Tf("The plan %s was kept: retry deploy_apply with the same plan_id once the cloud API is reachable.",
					"План %s сохранён: повторите deploy_apply с тем же plan_id, когда API облака будет доступен.", plan.PlanID),
				fip.Err), fields), true
		}
		// When an MCP caller invokes deploy_apply(confirmed=true) directly on a
		// fresh plan without an in-memory preview signature, the offline plan
		// preview implied previewSig (the base "<vm>-fip" name). If cloud
		// occupancy forces a different created FIP name (e.g. "<vm>-fip-r1"),
		// stop before POST /vms and return the updated preview, matching CLI
		// deploy apply --yes. Do not block adopting an existing VM whose FIP is
		// already reused/attached or matches the offline FIP name.
		sigChanged := false
		if hasExpectedSig {
			sigChanged = !fip.matchesPreview(expectedSig, fip.sig())
		} else if previewDeferCheck && previewSig != "" && !fip.Reused && !fip.OmitPreviewKey {
			expectedSig = previewSig
			if fip.TargetVMID == "" {
				sigChanged = previewSig != fip.sig()
			} else {
				sigChanged = sigFIPName(previewSig) != fip.Name
			}
		}
		if sigChanged {
			resumeVMID := firstNonEmptyStr(fip.TargetVMID, requiredVMID)
			updated := engine.PlanPreview(plan)
			if resumeVMID != "" {
				updated.AdoptingVMID = resumeVMID
			}
			updated.SetFloatingIPAction(fip.previewAction())
			if !fip.OmitPreviewKey && fip.Name != "" {
				updated.Add("floating_ip_name", fip.Name)
			}
			if !fip.Checked && (!fip.OmitPreviewKey || fip.Err != nil) {
				updated.Add("floating_ip_name_checked", false)
			}
			updated.Add("ssh_public_key", describeVMKey(plan.PublicKey, !plan.CallerSSHKey && eng.SSHPubKey != "" && plan.PublicKey == eng.SSHPubKey))
			if len(approvedKeys) > 0 {
				updated.Add("user_ssh_public_keys", userKeyNames(approvedKeys))
			}
			warning := fipSelectionChangeWarning(sigFIPName(expectedSig), fip.Name)
			if sigVMAction(expectedSig) == "create" && resumeVMID != "" {
				warning = vmActionChangeWarning(plan.Network.FloatingIP, plan.VM.Name, resumeVMID)
			}
			out := map[string]any{
				"status":     "confirmation_required",
				"message":    deployApplyPreviewMessage(plan, resumeVMID),
				"warning":    warning,
				"plan_id":    plan.PlanID,
				"expires_at": plan.ExpiresAt,
				"preview":    updated,
			}
			if resumeVMID != "" {
				out["vm_id"] = resumeVMID
			}
			previewKey := deployApplyFIPPreviewKey(eng, plan)
			if tok := s.resetPreviewSig(ctx, previewKey, fip.sig()); tok != "" {
				if err := s.persistDeployApplyFIPPreview(ctx, eng, plan, fip, tok); err != nil {
					s.forgetPreviewToken(ctx, previewKey, tok)
					return s.deployApplyFIPPreviewPersistError(plan, fip, resumeVMID, err), true
				}
				out["preview_token"] = tok
				if callerOf(ctx) != nil {
					out["hint"] = deployApplyReconfirmCLIHint(plan.Network.FloatingIP, plan.PlanID, resumeVMID, fip.Name, tok)
				}
			}
			return toJSON(out), true
		}
		adoptOnlyVMID = firstNonEmptyStr(requiredVMID, fip.TargetVMID)
		requireCreate = adoptOnlyVMID == "" && ((hasExpectedSig && sigVMAction(expectedSig) == "create") || fip.VMListChecked)
		populatePlanStateWithFIP(eng, plan, fip, adoptOnlyVMID)
	} else {
		targetVMID, vmListChecked := resolveDeployApplyTargetVM(ctx, eng, plan, requiredVMID, true)
		curPlan := deployApplyFIPPlan{TargetVMID: targetVMID, OmitPreviewKey: true}
		if hasExpectedSig && expectedSig != curPlan.sig() {
			resumeVMID := firstNonEmptyStr(targetVMID, requiredVMID)
			updated := engine.PlanPreview(plan)
			if resumeVMID != "" {
				updated.AdoptingVMID = resumeVMID
			}
			updated.Add("ssh_public_key", describeVMKey(plan.PublicKey, !plan.CallerSSHKey && eng.SSHPubKey != "" && plan.PublicKey == eng.SSHPubKey))
			if len(approvedKeys) > 0 {
				updated.Add("user_ssh_public_keys", userKeyNames(approvedKeys))
			}
			out := map[string]any{
				"status":     "confirmation_required",
				"message":    deployApplyPreviewMessage(plan, resumeVMID),
				"warning":    vmActionChangeWarning(plan.Network.FloatingIP, plan.VM.Name, resumeVMID),
				"plan_id":    plan.PlanID,
				"expires_at": plan.ExpiresAt,
				"preview":    updated,
			}
			if resumeVMID != "" {
				out["vm_id"] = resumeVMID
			}
			previewKey := deployApplyFIPPreviewKey(eng, plan)
			if tok := s.resetPreviewSig(ctx, previewKey, curPlan.sig()); tok != "" {
				if err := s.persistDeployApplyFIPPreview(ctx, eng, plan, curPlan, tok); err != nil {
					s.forgetPreviewToken(ctx, previewKey, tok)
					return s.deployApplyFIPPreviewPersistError(plan, curPlan, resumeVMID, err), true
				}
				out["preview_token"] = tok
				if callerOf(ctx) != nil {
					out["hint"] = deployApplyReconfirmCLIHint(false, plan.PlanID, resumeVMID, "", tok)
				}
			}
			return toJSON(out), true
		}
		adoptOnlyVMID = requiredVMID
		requireCreate = adoptOnlyVMID == "" && targetVMID == "" && ((hasExpectedSig && sigVMAction(expectedSig) == "create") || vmListChecked)
		populatePlanState(eng, plan, firstNonEmptyStr(requiredVMID, targetVMID))
	}
	return s.applyDeployPlan(ctx, eng, plan, approvedKeys, approvedFile, until, show, localKey, adoptOnlyVMID, requireCreate, continuedID, disallowCreateFIP)
}

func deployApplyPreviewMessage(plan *deployplan.Plan, vmID string) string {
	if vmID != "" {
		if !plan.Network.FloatingIP {
			return i18n.Tf(
				"deploy_apply finishes existing VM %s (%s) for plan %s: no new VM is created; it completes the remaining setup steps. preview has the VM, its SSH keys and the monthly cost deploy_plan quoted for it.",
				"deploy_apply завершает существующую ВМ %s (%s) по плану %s: новая ВМ не создаётся; будут выполнены оставшиеся шаги настройки. В preview — ВМ, её ключи SSH и цена в месяц, которую назвал deploy_plan.",
				quoteCloud(vmID), quoteCloud(plan.VM.Name), plan.PlanID,
			)
		}
		return i18n.Tf(
			"deploy_apply finishes existing VM %s (%s) for plan %s: no new VM is created; it completes the remaining network and setup steps (floating IP, SSH, ports). preview has the VM, its SSH keys and the monthly cost deploy_plan quoted for it.",
			"deploy_apply завершает существующую ВМ %s (%s) по плану %s: новая ВМ не создаётся; будут выполнены оставшиеся сетевые и настроечные шаги (floating IP, SSH, порты). В preview — ВМ, её ключи SSH и цена в месяц, которую назвал deploy_plan.",
			quoteCloud(vmID), quoteCloud(plan.VM.Name), plan.PlanID,
		)
	}
	return i18n.Tf(
		"deploy_apply executes plan %s: it creates VM %s (billable). preview has the VM, its SSH keys and the monthly cost deploy_plan quoted for it.",
		"deploy_apply выполнит план %s: создаст ВМ %s (платно). В preview — ВМ, её ключи SSH и цена в месяц, которую назвал deploy_plan.",
		plan.PlanID, plan.VM.Name,
	)
}

// A retry may find the approved address already attached to the same VM.
// The reverse transition needs consent because it would perform an attach.
func (p deployApplyFIPPlan) matchesPreview(prior, current string) bool {
	if prior == current {
		return true
	}
	if !p.Attached || !p.Reused || p.TargetVMID == "" || p.ID == "" || current != p.sig() {
		return false
	}
	p.Attached = false
	return prior == p.sig()
}

func deployApplyFIPPreviewKey(eng *engine.Engine, plan *deployplan.Plan) string {
	proj := projectscope.Canonical(plan.ProjectID)
	if proj == "" && eng != nil {
		proj = projectscope.Canonical(eng.Config.ProjectID)
	}
	return fmt.Sprintf("deploy_apply|%s|%s|%s|%s", eng.StateDir, proj, plan.PlanID, plan.MaterialDigest())
}

func (s *Registry) persistDeployApplyFIPPreview(ctx context.Context, eng *engine.Engine, plan *deployplan.Plan, fip deployApplyFIPPlan, tok string) error {
	return s.persistDeployApplyFIPPreviewWithRequire(ctx, eng, plan, fip, tok, true)
}

func (s *Registry) persistDeployApplyFIPPreviewWithRequire(ctx context.Context, eng *engine.Engine, plan *deployplan.Plan, fip deployApplyFIPPlan, tok string, requireToken bool) error {
	if callerOf(ctx) == nil || tok == "" || eng == nil || plan == nil {
		return nil
	}
	exp := clock.Now().Add(s.previewSigTTL())
	if !plan.ExpiresAt.IsZero() && plan.ExpiresAt.Before(exp) {
		exp = plan.ExpiresAt
	}
	return deployplan.SaveFIPPreview(eng.StateDir, deployplan.FIPPreview{
		PlanID:         plan.PlanID,
		ProjectID:      projectscope.Canonical(plan.ProjectID),
		PlanDigest:     plan.MaterialDigest(),
		Sig:            fip.sig(),
		Name:           fip.Name,
		ID:             fip.ID,
		TargetVMID:     fip.TargetVMID,
		VMAction:       fip.vmAction(),
		FIPAction:      fip.fipAction(),
		Reused:         fip.Reused,
		Attached:       fip.Attached,
		Foreign:        fip.Foreign,
		RequireToken:   requireToken,
		OmitPreviewKey: fip.OmitPreviewKey,
		Token:          tok,
		Nonce:          s.previewTokenNonce(deployApplyFIPPreviewKey(eng, plan), tok),
		ExpiresAt:      exp,
	})
}

func (s *Registry) deployApplyFIPPreviewPersistError(plan *deployplan.Plan, fip deployApplyFIPPlan, vmID string, err error) string {
	fields := map[string]any{"plan_id": plan.PlanID}
	if vmID != "" {
		fields["vm_id"] = vmID
	}
	var msg, hint string
	if !plan.Network.FloatingIP {
		msg = i18n.Tf(
			"target VM action changed, but the updated preview for plan %s could not be saved",
			"действие для целевой ВМ изменилось, но обновлённое превью для плана %s не удалось сохранить",
			quoteCloud(plan.PlanID),
		)
	} else if fip.Name != "" {
		msg = i18n.Tf(
			"floating IP selection changed to %s, but the updated preview for plan %s could not be saved",
			"выбор floating IP изменился на %s, но обновлённое превью для плана %s не удалось сохранить",
			quoteCloud(fip.Name), quoteCloud(plan.PlanID),
		)
	} else {
		msg = i18n.Tf(
			"floating IP selection changed, but the updated preview for plan %s could not be saved",
			"выбор floating IP изменился, но обновлённое превью для плана %s не удалось сохранить",
			quoteCloud(plan.PlanID),
		)
	}
	if s.projectBound {
		if vmID != "" {
			if !plan.Network.FloatingIP {
				hint = i18n.Tf(
					"Plan %s was kept for VM %s and nothing was changed. Ask the server operator to restore write access to the plan storage, then call deploy_apply again to get a fresh preview.",
					"План %s для ВМ %s сохранён, ничего не изменено. Попросите оператора сервера восстановить права записи в хранилище планов, затем повторите deploy_apply, чтобы получить новое превью.",
					quoteCloud(plan.PlanID), quoteCloud(vmID),
				)
			} else {
				hint = i18n.Tf(
					"Plan %s was kept for VM %s and no new floating IP was created. Ask the server operator to restore write access to the plan storage, then call deploy_apply again to get a fresh preview.",
					"План %s для ВМ %s сохранён, новый floating IP не создан. Попросите оператора сервера восстановить права записи в хранилище планов, затем повторите deploy_apply, чтобы получить новое превью.",
					quoteCloud(plan.PlanID), quoteCloud(vmID),
				)
			}
		} else {
			hint = i18n.Tf(
				"Plan %s was kept and nothing was created. Ask the server operator to restore write access to the plan storage, then call deploy_apply again to get a fresh preview.",
				"План %s сохранён, ничего не создано. Попросите оператора сервера восстановить права записи в хранилище планов, затем повторите deploy_apply, чтобы получить новое превью.",
				quoteCloud(plan.PlanID),
			)
		}
		return errAnswer(clierrors.New(clierrors.CodeConfigInvalid, msg, hint), fields)
	}
	if vmID != "" {
		if !plan.Network.FloatingIP {
			hint = i18n.Tf(
				"Plan %s was kept for VM %s and nothing was changed. Restore write access to the plan directory, then run 'evo deploy apply %s' again to get a fresh preview.",
				"План %s для ВМ %s сохранён, ничего не изменено. Восстановите права записи в каталог планов, затем повторите 'evo deploy apply %s', чтобы получить новое превью.",
				quoteCloud(plan.PlanID), quoteCloud(vmID), plan.PlanID,
			)
		} else {
			hint = i18n.Tf(
				"Plan %s was kept for VM %s and no new floating IP was created. Restore write access to the plan directory, then run 'evo deploy apply %s' again to get a fresh preview.",
				"План %s для ВМ %s сохранён, новый floating IP не создан. Восстановите права записи в каталог планов, затем повторите 'evo deploy apply %s', чтобы получить новое превью.",
				quoteCloud(plan.PlanID), quoteCloud(vmID), plan.PlanID,
			)
		}
	} else {
		hint = i18n.Tf(
			"Plan %s was kept and nothing was created. Restore write access to the plan directory, then run 'evo deploy apply %s' again to get a fresh preview.",
			"План %s сохранён, ничего не создано. Восстановите права записи в каталог планов, затем повторите 'evo deploy apply %s', чтобы получить новое превью.",
			quoteCloud(plan.PlanID), plan.PlanID,
		)
	}
	return errAnswer(clierrors.Wrap(clierrors.CodeConfigInvalid, msg, hint, err), fields)
}

func deployApplyReconfirmCLIHint(hasFIP bool, planID, vmID, nextName, tok string) string {
	vmFlag := ""
	if vmID != "" {
		vmFlag = " --vm-id " + vmID
	}
	if !hasFIP {
		return i18n.Tf(
			"To confirm the updated VM action, run: evo deploy apply %s%s --confirm-preview %s --yes (or run 'evo deploy apply %s%s' interactively).",
			"Чтобы подтвердить обновлённое действие с ВМ, выполните: evo deploy apply %s%s --confirm-preview %s --yes (или запустите 'evo deploy apply %s%s' интерактивно).",
			planID, vmFlag, tok, planID, vmFlag,
		)
	}
	return fipSelectionChangeCLIHint(planID, vmID, nextName, tok)
}

func fipSelectionChangeCLIHint(planID, vmID, nextName, tok string) string {
	vmFlag := ""
	if vmID != "" {
		vmFlag = " --vm-id " + vmID
	}
	if nextName != "" {
		return i18n.Tf(
			"To confirm the updated floating IP %s, run: evo deploy apply %s%s --confirm-preview %s --yes (or run 'evo deploy apply %s%s' interactively).",
			"Чтобы подтвердить обновлённый floating IP %s, выполните: evo deploy apply %s%s --confirm-preview %s --yes (или запустите 'evo deploy apply %s%s' интерактивно).",
			quoteCloud(nextName), planID, vmFlag, tok, planID, vmFlag,
		)
	}
	return i18n.Tf(
		"To confirm the updated floating IP selection, run: evo deploy apply %s%s --confirm-preview %s --yes (or run 'evo deploy apply %s%s' interactively).",
		"Чтобы подтвердить обновлённый выбор floating IP, выполните: evo deploy apply %s%s --confirm-preview %s --yes (или запустите 'evo deploy apply %s%s' интерактивно).",
		planID, vmFlag, tok, planID, vmFlag,
	)
}

// populatePlanState binds adoption and floating IP recovery to the same snapshot.
func populatePlanState(eng *engine.Engine, plan *deployplan.Plan, vmID ...string) {
	id := ""
	if len(vmID) > 0 {
		id = vmID[0]
	}
	populatePlanStateWithFIP(eng, plan, deployApplyFIPPlan{}, id)
}

func fipSelectionChangeWarning(prevName, nextName string) string {
	if prevName != "" && nextName != "" && prevName != nextName {
		return i18n.Tf(
			"The floating IP selection changed since the previous preview (%s -> %s). Review the updated preview and confirm again.",
			"Выбор floating IP изменился после предыдущего превью (%s -> %s). Проверьте обновлённое превью и подтвердите снова.",
			quoteCloud(prevName), quoteCloud(nextName),
		)
	}
	return i18n.T(
		"The floating IP selection changed since the previous preview. Review the updated preview and confirm again.",
		"Выбор floating IP изменился после предыдущего превью. Проверьте обновлённое превью и подтвердите снова.",
	)
}

func vmActionChangeWarning(hasFIP bool, vmName, vmID string) string {
	if vmID != "" {
		if !hasFIP {
			return i18n.Tf(
				"An existing VM %s (%s) was found after the create preview; no VM or security group was modified. Review the updated preview and confirm again.",
				"После превью создания найдена существующая ВМ %s (%s); ВМ и группа безопасности не изменялись. Проверьте обновлённое превью и подтвердите снова.",
				quoteCloud(vmName), quoteCloud(vmID),
			)
		}
		return i18n.Tf(
			"An existing VM %s (%s) was found after the create preview; no VM, floating IP, or security group was modified. Review the updated preview and confirm again.",
			"После превью создания найдена существующая ВМ %s (%s); ВМ, floating IP и группа безопасности не изменялись. Проверьте обновлённое превью и подтвердите снова.",
			quoteCloud(vmName), quoteCloud(vmID),
		)
	}
	return i18n.T(
		"The target VM state changed since the previous preview. Review the updated preview and confirm again.",
		"Состояние целевой ВМ изменилось после предыдущего превью. Проверьте обновлённое превью и подтвердите снова.",
	)
}

func recordedPlanFIPState(sf *state.File, plan *deployplan.Plan, vmID string) (fipID, boundVMID string, owned, explicitForeign bool, pendingID, pendingVMID string, conflict bool) {
	if sf == nil || plan == nil || plan.PlanID == "" {
		return "", "", false, false, "", "", false
	}
	planProject := projectscope.Canonical(plan.ProjectID)
	wantVM := projectscope.Canonical(vmID)
	for _, d := range sf.ActiveDeployments() {
		if d.PlanID != plan.PlanID {
			continue
		}
		if projectscope.Canonical(d.ProjectID) != planProject {
			continue
		}
		if wantVM != "" && projectscope.Canonical(d.VMID) != wantVM {
			continue
		}
		if d.FloatingIPID != "" {
			return d.FloatingIPID, d.VMID, d.FloatingIPOwned, d.ExplicitForeignFloatingIP(), d.PendingFloatingIPID, d.VMID, d.FloatingIPConflict
		}
		if d.PendingFloatingIPID != "" {
			return "", "", false, d.ExplicitForeignFloatingIP(), d.PendingFloatingIPID, d.VMID, d.FloatingIPConflict
		}
	}
	// When adopting an existing VM under a new plan_id, recover its recorded
	// evo-owned floating IP (or pending continuation ID) by (project, vm_id)
	// so changing plan_id never drops the VM's billed FIP or skips consistency
	// checks on GetFloatingIP(oldID).
	if wantVM != "" {
		for _, d := range sf.ActiveDeployments() {
			if projectscope.Canonical(d.ProjectID) != planProject {
				continue
			}
			if projectscope.Canonical(d.VMID) != wantVM {
				continue
			}
			if d.FloatingIPID != "" && d.FloatingIPOwned && !d.ExplicitForeignFloatingIP() {
				return d.FloatingIPID, d.VMID, true, false, d.PendingFloatingIPID, d.VMID, d.FloatingIPConflict
			}
			if d.PendingFloatingIPID != "" {
				return "", "", false, d.ExplicitForeignFloatingIP(), d.PendingFloatingIPID, d.VMID, d.FloatingIPConflict
			}
		}
	}
	return "", "", false, false, "", "", false
}

func recordedExplicitForeignFIPs(sf *state.File, plan *deployplan.Plan, vmID string) []deployplan.ExplicitForeignFIP {
	if sf == nil || plan == nil {
		return nil
	}
	planProject := projectscope.Canonical(plan.ProjectID)
	var out []deployplan.ExplicitForeignFIP
	for _, d := range sf.ActiveDeployments() {
		if d.FloatingIPID == "" || !d.ExplicitForeignFloatingIP() {
			continue
		}
		if d.ProjectID != "" && planProject != "" && projectscope.Canonical(d.ProjectID) != planProject {
			continue
		}
		if vmID != "" && d.VMID != "" && d.VMID != vmID {
			continue
		}
		out = append(out, deployplan.ExplicitForeignFIP{VMID: d.VMID, FIPID: d.FloatingIPID})
	}
	return out
}

func recordedProvenOwnedFIPs(sf *state.File, plan *deployplan.Plan, vmID string) []string {
	if sf == nil || plan == nil {
		return nil
	}
	planProject := projectscope.Canonical(plan.ProjectID)
	var out []string
	for _, d := range sf.ActiveDeployments() {
		if d.FloatingIPID == "" || !d.FloatingIPOwned || d.ExplicitForeignFloatingIP() {
			continue
		}
		if d.ProjectID != "" && planProject != "" && projectscope.Canonical(d.ProjectID) != planProject {
			continue
		}
		if vmID != "" && d.VMID != "" && d.VMID != vmID {
			continue
		}
		if vmID == "" && d.VMName != "" && plan.VM.Name != "" && d.VMName != plan.VM.Name {
			continue
		}
		if !slices.Contains(out, d.FloatingIPID) {
			out = append(out, d.FloatingIPID)
		}
	}
	return out
}

func planRecordedDeployment(eng *engine.Engine, plan *deployplan.Plan) *state.DeploymentRecord {
	if eng == nil || plan == nil || plan.PlanID == "" {
		return nil
	}
	sf := eng.DeploymentView
	if sf == nil {
		var err error
		sf, err = state.Read(state.DefaultPath(eng.StateDir))
		if err != nil || sf == nil {
			return nil
		}
	}
	wantProject := projectscope.Canonical(plan.ProjectID)
	maker := eng.Maker()
	for i := len(sf.Deployments) - 1; i >= 0; i-- {
		d := &sf.Deployments[i]
		if d.Status == "destroyed" || d.Source != state.SourceDeployApply || d.PlanID != plan.PlanID || d.VMID == "" {
			continue
		}
		if wantProject != "" && d.ProjectID != "" && projectscope.Canonical(d.ProjectID) != wantProject {
			continue
		}
		if d.CreatedBy != nil && maker != nil && d.CreatedBy.Other(maker) {
			continue
		}
		cp := *d
		return &cp
	}
	return nil
}

// populatePlanState binds adoption and floating IP recovery to the same snapshot.
func populatePlanStateWithFIP(eng *engine.Engine, plan *deployplan.Plan, fip deployApplyFIPPlan, vmID string) {
	plan.RequireFIPCreationProof = true
	applyExpected := func() {
		if rec := planRecordedDeployment(eng, plan); rec != nil && (vmID == "" || rec.VMID == vmID) {
			if rec.FloatingIPID != "" {
				plan.RecordedFIPID = rec.FloatingIPID
			}
			if ip := rec.ExpectedPublicIP(); ip != "" {
				plan.RecordedVMIP = ip
			}
		}
		if plan.RecordedVMIP == "" && plan.Continuation != nil {
			if ip := strings.TrimSpace(plan.Continuation.ExpectedVMIP); ip != "" {
				plan.RecordedVMIP = ip

			}
		}

		if fip.Attached {
			plan.ExpectedFIPAction = "attached"
			plan.ExpectedFIPID = fip.ID
		} else if fip.Foreign {
			plan.ExpectedFIPAction = "foreign"
			plan.ExpectedFIPID = fip.ID
		} else if fip.Reused {
			plan.ExpectedFIPAction = "reuse"
			plan.ExpectedFIPID = fip.ID
		} else if fip.Checked {
			plan.ExpectedFIPAction = "create"
			plan.ExpectedFIPID = ""
		}
	}
	if sf := eng.DeploymentView; sf != nil {
		plan.Owned = folderVMs(eng)
		plan.LostFIPs = floatingip.Of(sf, plan.ProjectID, plan.VM.Name, "")
		plan.AllLostFIPs = slices.Clone(sf.LostFloatingIPs)
		plan.RecordedFIPID, plan.RecordedFIPVMID, plan.RecordedFIPOwned, plan.RecordedFIPExplicitForeign, plan.PendingFIPID, plan.PendingFIPVMID, plan.RecordedFIPConflict = recordedPlanFIPState(sf, plan, vmID)
		plan.ExplicitForeignFIPs = recordedExplicitForeignFIPs(sf, plan, vmID)
		plan.ProvenOwnedFIPs = recordedProvenOwnedFIPs(sf, plan, vmID)
		if fip.Name != "" {
			plan.FloatingIPName = fip.Name
		} else {
			plan.FloatingIPName = floatingip.NameFor(sf, plan.ProjectID, provision.FitName(plan.VM.Name, "-fip"))
		}
		applyExpected()
		return
	}
	// Only the folder's own VM is adopted (D73).
	plan.Owned = folderVMs(eng)
	// After a person's yes the address of a lost create may still come:
	// the new one bears another name.
	if sf, err := state.Read(state.DefaultPath(eng.StateDir)); err == nil {
		plan.LostFIPs = floatingip.Of(sf, plan.ProjectID, plan.VM.Name, "")
		plan.AllLostFIPs = slices.Clone(sf.LostFloatingIPs)
		plan.RecordedFIPID, plan.RecordedFIPVMID, plan.RecordedFIPOwned, plan.RecordedFIPExplicitForeign, plan.PendingFIPID, plan.PendingFIPVMID, plan.RecordedFIPConflict = recordedPlanFIPState(sf, plan, vmID)
		plan.ExplicitForeignFIPs = recordedExplicitForeignFIPs(sf, plan, vmID)
		plan.ProvenOwnedFIPs = recordedProvenOwnedFIPs(sf, plan, vmID)
		if fip.Name != "" {
			plan.FloatingIPName = fip.Name
		} else {
			plan.FloatingIPName = floatingip.NameFor(sf, plan.ProjectID, provision.FitName(plan.VM.Name, "-fip"))
		}
	} else if fip.Name != "" {
		plan.FloatingIPName = fip.Name
	}
	applyExpected()
}

const clearVMAccessSentinel = "-"

func (s *Registry) applyDeployPlan(ctx context.Context, eng *engine.Engine, plan *deployplan.Plan, approvedKeys []string, approvedFile string, until time.Time, show *deployplan.Progress, localKey bool, adoptOnlyVMID string, requireCreate bool, continuedID string, disallowCreateFIP bool) (answer string, failed bool) {
	planID := plan.PlanID
	cli := callerOf(ctx) != nil
	allowRenamed := false
	if rec := planRecordedDeployment(eng, plan); rec != nil && isUUID(rec.VMID) {
		if continuedID == "" {
			continuedID = rec.VMID
		}
		if continuedID == rec.VMID {
			allowRenamed = true
			if plan.RecordedFIPID == "" && rec.FloatingIPID != "" {
				plan.RecordedFIPID = rec.FloatingIPID
			}
			if plan.RecordedVMIP == "" {
				if ip := rec.ExpectedPublicIP(); ip != "" {
					plan.RecordedVMIP = ip
				}
			}
		} else {
			// Do not borrow a recorded FIP or VMIP from a different VM record.
			plan.RecordedFIPID = ""
			plan.RecordedVMIP = ""
		}
	} else if continuedID != "" && plan.Continuation != nil && plan.Continuation.VMID == continuedID {
		if plan.RecordedFIPID == "" {
			if id := strings.TrimSpace(plan.Continuation.FloatingIPID); id != "" {
				plan.RecordedFIPID = id
			}
		}
		if plan.RecordedVMIP == "" {
			if ip := strings.TrimSpace(plan.Continuation.ExpectedVMIP); ip != "" {
				plan.RecordedVMIP = ip
			}
		}
	}
	var access provisionAccess
	var accessFile *config.VMAccess
	removeFile := true
	var recordedAttempt string
	var createdDesc string
	earlySaveFailed := false

	persistUnfinishedContinuation := func(vmID, fipID string) error {
		if !isUUID(vmID) {
			return nil
		}
		nextBinding := &deployplan.ContinuationBinding{
			VMID:          vmID,
			FloatingIPID:  strings.TrimSpace(fipID),
			ExpectedVMIP:  strings.TrimSpace(plan.RecordedVMIP),
			CreatedByPlan: true,
			Description:   firstNonEmptyStr(createdDesc, recordedAttempt),
		}
		if plan.Continuation != nil && plan.Continuation.VMID == vmID {
			if nextBinding.FloatingIPID == "" {
				nextBinding.FloatingIPID = plan.Continuation.FloatingIPID
			}
			if nextBinding.ExpectedVMIP == "" {
				nextBinding.ExpectedVMIP = plan.Continuation.ExpectedVMIP
			}
			nextBinding.AllowCreateFIP = plan.Continuation.AllowCreateFIP
			if nextBinding.Description == "" {
				nextBinding.Description = plan.Continuation.Description
			}
		}
		_, err := s.persistPlanContinuationLocked(eng.StateDir, plan, nextBinding, false)
		return err
	}

	defer func() {
		if accessFile == nil {
			return
		}
		err := accessFile.Finish(removeFile)
		if err == nil && removeFile {
			err = forgetProvisionAccess(eng.StateDir, accessFile.ID)
		}
		if err != nil {
			answer = withAccessCleanupWarning(answer)
		}
	}()

	onAccepted := func(vmID string) error {
		recErr := s.recordAcceptedVM(ctx, vmID)
		stateErr := recordDeploymentFor(s.sameRecordProject(plan.ProjectID), eng.StateDir, eng.Maker(), plan, &deployplan.ApplyResult{VMID: vmID, Status: "creating"}, "creating", access.fileID)
		planErr := persistUnfinishedContinuation(vmID, "")
		if stateErr == nil && recordedAttempt != "" {
			forgetDeployAttempt(eng.StateDir, recordedAttempt)
			recordedAttempt = ""
		}
		if recErr != nil || stateErr != nil || planErr != nil {
			earlySaveFailed = true
			if s.projectBound {
				return clierrors.New(clierrors.CodeConfigInvalid,
					i18n.T("The VM was created and is billed, but its deployment record could not be saved.", "ВМ создана и оплачивается. Не удалось сохранить запись о развёртывании."),
					i18n.T("Ask the server operator to restore write access and retry deploy_apply with the same plan_id.", "Попросите оператора сервера восстановить права записи и повторите evo deploy apply с тем же plan_id."))
			}
			cause := stateErr
			if cause == nil {
				cause = recErr
			}
			if cause == nil {
				cause = s.planSaveError(planID, planErr)
			}
			return deployApplyEarlySaveErr(vmID, cause, cli)
		}
		return nil
	}

	// Reconcile any unresolved earlier deploy_apply attempt for this plan first:
	// never send a new POST or bind a namesake while its outcome is still unknown.
	var res *deployplan.ApplyResult
	var err error
	var pendingAttempts []state.DeployAccessAttempt
	if sf := eng.DeploymentView; sf != nil {
		pendingAttempts = sf.PendingDeployAttempts(plan.ProjectID, planID)
	} else if sf, rerr := state.Read(state.DefaultPath(eng.StateDir)); rerr == nil {
		pendingAttempts = sf.PendingDeployAttempts(plan.ProjectID, planID)
	}
	refreshAuth := func(rctx context.Context) error {
		return authorize(rctx, eng)
	}
	onFIPReserveStart := func(vmID, name, attempt string) error {
		return state.Update(state.DefaultPath(eng.StateDir), stateLockWait, func(sf *state.File) error {
			floatingip.Note(sf, state.LostFloatingIP{
				Name:        name,
				Attempt:     attempt,
				ProjectID:   plan.ProjectID,
				VMName:      plan.VM.Name,
				VMID:        vmID,
				RequestedAt: clock.Now(),
				CreatedBy:   eng.Maker(),
			})
			return nil
		})
	}
	onFIPReserveRefused := func(vmID, name, attempt string) error {
		return state.Update(state.DefaultPath(eng.StateDir), stateLockWait, func(sf *state.File) error {
			floatingip.Forget(sf, state.LostFloatingIP{
				Name:      name,
				Attempt:   attempt,
				ProjectID: plan.ProjectID,
				VMName:    plan.VM.Name,
				VMID:      vmID,
			})
			return nil
		})
	}
	onFIPCreated := func(vmID string, fip *provision.FloatingIP, attempt string) error {
		if fip == nil || fip.ID == "" {
			return nil
		}
		return state.Update(state.DefaultPath(eng.StateDir), stateLockWait, func(sf *state.File) error {
			updatedRec := false
			if old := sf.FindDeployment(vmID); old != nil {
				if admits := s.sameRecordProject(plan.ProjectID); admits == nil || admits(old.ProjectID) {
					old.FloatingIPID = fip.ID
					old.FloatingIPOwned = true
					old.FloatingIPExternal = false
					old.FloatingIPConflict = false
					old.PendingFloatingIPID = ""
					old.UpdatedAt = clock.Now()
					updatedRec = true
				}
			}
			if updatedRec {
				floatingip.Forget(sf, state.LostFloatingIP{
					Name:      fip.Name,
					Attempt:   attempt,
					ProjectID: plan.ProjectID,
					VMName:    plan.VM.Name,
					VMID:      vmID,
				})
				floatingip.ForgetByID(sf, plan.ProjectID, fip.ID)
			} else {
				floatingip.Note(sf, state.LostFloatingIP{
					Name:        fip.Name,
					Attempt:     attempt,
					ID:          fip.ID,
					ProjectID:   plan.ProjectID,
					VMName:      plan.VM.Name,
					VMID:        vmID,
					RequestedAt: clock.Now(),
					CreatedBy:   eng.Maker(),
				})
			}
			return nil
		})
	}
	onFIPConflict := func(vmID, fipID string, owned bool) error {
		if fipID == "" {
			return nil
		}
		uerr := state.Update(state.DefaultPath(eng.StateDir), stateLockWait, func(sf *state.File) error {
			updated := false
			if old := sf.FindDeployment(vmID); old != nil {
				if admits := s.sameRecordProject(plan.ProjectID); admits == nil || admits(old.ProjectID) {
					if owned {
						old.FloatingIPID = fipID
						old.FloatingIPOwned = true
						old.FloatingIPExternal = false
						old.PendingFloatingIPID = ""
					} else if old.FloatingIPID == "" {
						old.PendingFloatingIPID = fipID
						old.FloatingIPExternal = true
						old.MarkFloatingIPNotOwned()
					}
					old.FloatingIPConflict = true
					old.UpdatedAt = clock.Now()
					updated = true
				}
			}
			if !updated {
				for i := range sf.LostFloatingIPs {
					if sf.LostFloatingIPs[i].ID == fipID && projectscope.Canonical(sf.LostFloatingIPs[i].ProjectID) == projectscope.Canonical(plan.ProjectID) {
						sf.LostFloatingIPs[i].Conflict = true
						updated = true
					}
				}
			}
			if !updated {
				return clierrors.New(clierrors.CodeStateCorrupted,
					i18n.Tf("could not persist floating IP conflict for %s: no matching deployment record or receipt found in local state",
						"не удалось сохранить конфликт floating IP %s: в локальном состоянии не найдена подходящая запись развёртывания или квитанция",
						quoteCloud(fipID)),
					i18n.T("Check local state and reconcile the floating IP before retrying deploy_apply with the same plan_id.",
						"Проверьте локальное состояние и сверьте floating IP перед повтором deploy_apply с тем же plan_id."))
			}
			return nil
		})
		if uerr != nil && s.projectBound {
			return state.UnavailableError(uerr)
		}
		return uerr
	}
	freshLostFIPs := func() ([]state.LostFloatingIP, error) {
		path := state.DefaultPath(eng.StateDir)
		unlock, err := state.LockWait(path, stateLockWait)
		if err != nil {
			if s.projectBound {
				return nil, state.UnavailableError(err)
			}
			return nil, err
		}
		defer unlock()
		sf, err := state.Read(path)
		if err != nil {
			if s.projectBound {
				return nil, state.UnavailableError(err)
			}
			return nil, err
		}
		if project := callProject(ctx); project != "" {
			sf = addressProjectView(sf, project)
		} else if admits := s.sameRecordProject(plan.ProjectID); admits != nil {
			sf = sf.ProjectView(admits)
		}
		return slices.Clone(sf.LostFloatingIPs), nil
	}
	if len(pendingAttempts) > 0 {
		makerOwner := eng.Maker().VMAccessOwner()
		var matched *provision.VM
		var matchedAttempt state.DeployAccessAttempt
		if vms, verr := eng.Cloud.ListVMsInProject(pager.InventoryRead(ctx), plan.ProjectID); verr == nil {
			for _, a := range pendingAttempts {
				found := provision.MatchCreatedVM(vms, plan.ProjectID, plan.VM.Name, plan.CreatedAt, a.Description)
				if found != nil && deployplan.ValidCreatedVMID(found.ID, plan) {
					matched = found
					matchedAttempt = a
					break
				}
			}
		}
		if matched == nil {
			for _, a := range pendingAttempts {
				if a.ID != "" && a.Owner != "" && a.Owner == makerOwner {
					access.fileID = a.ID
					break
				}
			}
			unkHint := i18n.T("Check the VM list before retrying deploy_apply with this plan_id. No new VM was requested.", "Проверьте список ВМ через evo vm list перед повторным evo deploy apply с этим plan_id. Новый запрос создания не отправлялся.")
			if cli {
				unkHint = i18n.T("Check the VM list with evo vm list before retrying evo deploy apply with this plan_id. No new VM was requested.", "Проверьте список ВМ через evo vm list перед повторным evo deploy apply с этим plan_id. Новый запрос создания не отправлялся.")
			}
			unk := clierrors.New(clierrors.CodeAPIError,
				i18n.T("the previous VM creation attempt for this plan still has an unknown outcome", "результат предыдущей попытки создания ВМ по этому плану всё ещё неизвестен"),
				unkHint)
			unkFields := map[string]any{"plan_id": planID}
			if isUUID(continuedID) {
				unkFields["vm_id"] = continuedID
			}
			return errAnswer(unk, access.fields(unkFields)), true
		}
		if continuedID != "" && matched.ID != continuedID {
			return s.deployApplyErr(continuedVMGoneError("deploy_apply", continuedID, cli), continuedID), true
		}
		if adoptOnlyVMID != "" && matched.ID != adoptOnlyVMID {
			return errAnswer(deployplan.ContinuedVMMissingError(adoptOnlyVMID), access.fields(map[string]any{"plan_id": planID})), true
		}
		if requireCreate && adoptOnlyVMID == "" {
			err = &deployplan.UnexpectedExistingVMError{VM: matched}
		} else {
			if matchedAttempt.ID != "" && matchedAttempt.Owner != "" && matchedAttempt.Owner == makerOwner {
				access.fileID = matchedAttempt.ID
			}
			recordedAttempt = matchedAttempt.Description
			createdDesc = matchedAttempt.Description
			if accErr := onAccepted(matched.ID); accErr != nil {
				return errAnswer(accErr, access.fields(map[string]any{"vm_id": matched.ID, "plan_id": planID})), true
			}
			res, err = deployplan.ApplyWithOptions(ctx, eng.Cloud, plan, eng.VMPollTimeout(), until, show, deployplan.ApplyOptions{
				Adopted:                 matched,
				ContinuedVMID:           continuedID,
				AllowRenamedContinuedVM: allowRenamed,
				DisallowCreateFIP:       disallowCreateFIP,
				RequireAdoptVMID:        adoptOnlyVMID,
				RequireCreate:           requireCreate && adoptOnlyVMID == "",
				AdoptNote:               i18n.T("VM of the earlier apply attempt was found — finishing it (idempotent), nothing recreated", "Найдена ВМ от предыдущей попытки применения — завершаем её настройку без повторного создания"),
				OnFIPReserveStart:       onFIPReserveStart,
				OnFIPReserveRefused:     onFIPReserveRefused,
				OnFIPCreated:            onFIPCreated,
				OnFIPConflict:           onFIPConflict,
				PollInterval:            eng.Timings.VMPollInterval,
				RefreshAuth:             refreshAuth,
				FreshLostFIPs:           freshLostFIPs,
				CLI:                     cli,
			})
		}
	} else {
		res, err = deployplan.ApplyWithOptions(ctx, eng.Cloud, plan, eng.VMPollTimeout(), until, show, deployplan.ApplyOptions{
			ContinuedVMID:           continuedID,
			AllowRenamedContinuedVM: allowRenamed,
			DisallowCreateFIP:       disallowCreateFIP,
			RequireAdoptVMID:        adoptOnlyVMID,
			RequireCreate:           requireCreate && adoptOnlyVMID == "",
			BeforeCreate: func() (string, string, error) {
				delivery, filled, localKeyCreate, derr := deployPlanDelivery(ctx, eng, plan)
				if derr != nil {
					return "", "", derr
				}
				password := ""
				if len(filled.PasswordFields) > 0 {
					password = deployplan.GeneratePassword(16)
				}
				reqDesc := "evo-vm-" + crand.Text()
				createdDesc = reqDesc
				switch delivery {
				case personalPassword:
					access.password = password
					if password != "" && needPersonalAccessFile(plan.Network.FloatingIP, callerOf(ctx) != nil, filled.CallerKey || localKeyCreate) {
						file, ferr := config.CreateVMAccess(password)
						if ferr != nil {
							access.password = ""
							return "", "", ferr
						}
						accessFile = file
						access.fileID = file.ID
						removeFile = true
						if rerr := recordDeployAccess(ctx, eng, plan.ProjectID, plan.VM.Name, planID, file.ID, reqDesc); rerr != nil {
							access.password = ""
							if s.projectBound {
								rerr = state.UnavailableError(rerr)
							}
							return "", "", rerr
						}
					}
				case passwordFile:
					file, ferr := config.CreateVMAccess(password)
					if ferr != nil {
						return "", "", ferr
					}
					accessFile = file
					access.fileID = file.ID
					removeFile = true
					if rerr := recordDeployAccess(ctx, eng, plan.ProjectID, plan.VM.Name, planID, file.ID, reqDesc); rerr != nil {
						if s.projectBound {
							rerr = state.UnavailableError(rerr)
						}
						return "", "", rerr
					}
				}
				if accessFile == nil {
					if rerr := recordDeployAttempt(ctx, eng, plan.ProjectID, plan.VM.Name, planID, reqDesc); rerr != nil {
						access.password = ""
						if s.projectBound {
							rerr = state.UnavailableError(rerr)
						}
						return "", "", rerr
					}
					recordedAttempt = reqDesc
				}
				return password, reqDesc, nil
			},
			WrapCloud: func(pw string) provision.CloudAPI {
				return provisionNetwork{CloudAPI: eng.Cloud, password: pw}
			},
			OnCreateSent: func() { removeFile = false },
			OnCreateRejected: func() {
				removeFile = true
				forgetDeployAttempt(eng.StateDir, recordedAttempt)
				recordedAttempt = ""
				createdDesc = ""
			},
			OnAccepted:          onAccepted,
			OnFIPReserveStart:   onFIPReserveStart,
			OnFIPReserveRefused: onFIPReserveRefused,
			OnFIPCreated:        onFIPCreated,
			OnFIPConflict:       onFIPConflict,
			PollInterval:        eng.Timings.VMPollInterval,
			RefreshAuth:         refreshAuth,
			FreshLostFIPs:       freshLostFIPs,
			CLI:                 cli,
		})
	}

	var foreign *deployplan.ForeignVMError
	if stderrors.As(err, &foreign) {
		return deployApplyForeignVMResult(foreign.Name, foreign.ID, foreign.Status, continuedID)
	}
	var gone *deployplan.ContinuedVMGoneError
	if stderrors.As(err, &gone) {
		return s.deployApplyErr(continuedVMGoneError("deploy_apply", gone.ID, cli), firstNonEmptyStr(gone.ID, continuedID)), true
	}
	var mismatch *deployplan.ContinuedVMNameMismatchError
	if stderrors.As(err, &mismatch) {
		return s.deployApplyErr(continuedVMNameMismatchError("deploy_apply", mismatch.ID, mismatch.ActualName, mismatch.WantName, cli), firstNonEmptyStr(mismatch.ID, continuedID)), true
	}
	var fipApproval *deployplan.FloatingIPApprovalRequiredError
	if stderrors.As(err, &fipApproval) {
		targetVM := firstNonEmptyStr(fipApproval.VMID, continuedID)
		updated, _ := buildDeployApplyContinuationPreview(plan, targetVM, "", approvedKeys, cli, true)
		updated["status"] = "confirmation_required"
		updated["reason"] = clierrors.CodeConfirmationRequired
		updatedDigest, _ := deployplan.ExecutionDigest(plan)
		updatedTarget := previewTarget{
			VMID:           targetVM,
			AllowCreateFIP: allowCreateFIPPtr(true),
			PlanDigest:     updatedDigest,
			RequireDiskPin: !s.readOnly,
		}
		nextCont := &deployplan.ContinuationBinding{
			VMID:           targetVM,
			AllowCreateFIP: allowCreateFIPPtr(true),
		}
		if plan.Continuation != nil && plan.Continuation.VMID == targetVM {
			nextCont.CreatedByPlan = plan.Continuation.CreatedByPlan
			nextCont.Description = plan.Continuation.Description
			nextCont.ExpectedVMIP = plan.Continuation.ExpectedVMIP
		}
		if rec := planRecordedDeployment(eng, plan); rec != nil && rec.VMID == targetVM {
			nextCont.CreatedByPlan = true
		}
		if !s.readOnly && updatedDigest != "" {
			if serr := savePersistedPlanPreview(eng.StateDir, planID, updatedDigest); serr != nil {
				return s.deployApplyErr(s.planSaveError(planID, serr), targetVM), true
			}
		}
		if _, serr := s.persistPlanContinuationLocked(eng.StateDir, plan, nextCont, false); serr != nil {
			return s.deployApplyErr(s.planSaveError(planID, serr), targetVM), true
		}
		if !s.readOnly && !plan.PreviewPinned {
			cp := *plan
			cp.PreviewPinned = true
			if serr := deployplan.Save(eng.StateDir, &cp); serr != nil {
				return s.deployApplyErr(s.planSaveError(planID, serr), targetVM), true
			}
			plan.PreviewPinned = true
		}
		previewSession, previewKey := deployApplyPreviewKey(ctx, eng, plan)
		s.recordPreviewTarget(previewSession, previewKey, updatedTarget)
		return toJSON(updated), true
	}
	var unexpectedExisting *deployplan.UnexpectedExistingVMError
	if stderrors.As(err, &unexpectedExisting) {
		resumeVMID := ""
		if unexpectedExisting.VM != nil {
			resumeVMID = unexpectedExisting.VM.ID
			if unexpectedExisting.VM.Status == "creating" && !isUUID(resumeVMID) && !until.IsZero() && !until.After(time.Now()) {
				// Report the in-flight VM without adopting it, saving a binding
				// or transferring consent to an invalid ID.
				return toJSON(map[string]any{
					"status": "creating", "vm_id": resumeVMID, "vm_status": "creating",
					"plan_id": planID, "next": deployApplyCreatingNext(planID, resumeVMID, cli),
				}), false
			}
		}
		if s.projectBound {
			eng = planDeploymentView(ctx, eng)
		}
		updated := engine.PlanPreview(plan)
		if resumeVMID != "" {
			updated.AdoptingVMID = resumeVMID
		}
		var updatedFIP deployApplyFIPPlan
		if plan.Network.FloatingIP {
			updatedFIP = resolveDeployApplyFloatingIP(ctx, eng, plan, resumeVMID, true)
			updated.SetFloatingIPAction(updatedFIP.previewAction())
			if !updatedFIP.OmitPreviewKey && updatedFIP.Name != "" {
				updated.Add("floating_ip_name", updatedFIP.Name)
			}
			if !updatedFIP.Checked && !updatedFIP.OmitPreviewKey {
				updated.Add("floating_ip_name_checked", false)
			}
		} else {
			updatedFIP = deployApplyFIPPlan{TargetVMID: resumeVMID, OmitPreviewKey: true}
		}
		updated.Add("ssh_public_key", describeVMKey(plan.PublicKey, !plan.CallerSSHKey && eng.SSHPubKey != "" && plan.PublicKey == eng.SSHPubKey))
		if len(approvedKeys) > 0 {
			updated.Add("user_ssh_public_keys", userKeyNames(approvedKeys))
		}
		out := map[string]any{
			"status":     "confirmation_required",
			"message":    deployApplyPreviewMessage(plan, resumeVMID),
			"warning":    vmActionChangeWarning(plan.Network.FloatingIP, plan.VM.Name, resumeVMID),
			"plan_id":    plan.PlanID,
			"expires_at": plan.ExpiresAt,
			"preview":    updated,
		}
		if resumeVMID != "" {
			out["vm_id"] = resumeVMID
		}
		previewKey := deployApplyFIPPreviewKey(eng, plan)
		if tok := s.resetPreviewSig(ctx, previewKey, updatedFIP.sig()); tok != "" {
			if perr := s.persistDeployApplyFIPPreview(ctx, eng, plan, updatedFIP, tok); perr != nil {
				s.forgetPreviewToken(ctx, previewKey, tok)
				return s.deployApplyFIPPreviewPersistError(plan, updatedFIP, resumeVMID, perr), true
			}
			out["preview_token"] = tok
			if callerOf(ctx) != nil {
				out["hint"] = deployApplyReconfirmCLIHint(plan.Network.FloatingIP, plan.PlanID, resumeVMID, updatedFIP.Name, tok)
			}
		}
		return toJSON(out), true
	}

	// On adopt (no new password generated), recover the proven access_file link
	// without reading the file's bytes or restoring any personal password.
	if res != nil && res.Adopted && access.fileID == "" && res.VMID != "" {
		var sf *state.File
		if eng.DeploymentView != nil {
			sf = eng.DeploymentView
		} else {
			sf, _ = state.Read(state.DefaultPath(eng.StateDir))
		}
		if sf != nil {
			if old := sf.FindDeployment(res.VMID); old != nil {
				access.fileID = old.VMAccessID(plan.ProjectID, eng.Maker())
			}
		}
	}

	if err != nil {
		// Interrupted or failed after the VM was created: record it, so status and
		// destroy see it; the plan stays for a retry, which adopts the VM.
		var fields map[string]any
		if res != nil && res.VMID != "" {
			saveStatus := "creating"
			if res.Status == "partial" {
				saveStatus = "provisioned"
			}
			if !earlySaveFailed && !res.LostCreate {
				recStatus := saveStatus
				if res.Status == "running" && res.FloatingIPConflict {
					recStatus = "running"
				}
				if rerr := recordDeploymentFor(s.sameRecordProject(plan.ProjectID), eng.StateDir, eng.Maker(), plan, res, recStatus, access.fileID); rerr != nil {
					if s.projectBound {
						rerr = stderrors.New(i18n.T("ask the server operator to restore write access and retry with the same plan_id", "попросите оператора восстановить права записи и повторите вызов с тем же plan_id"))
						err = fmt.Errorf(i18n.T("%w (could not save local state update for VM %s: %v)", "%w (не удалось сохранить обновление локального состояния для ВМ %s: %v)"), err, quoteCloud(res.VMID), rerr)
					} else {
						confirmedAbsent := false
						if sf, readErr := state.Read(state.DefaultPath(eng.StateDir)); readErr == nil {
							found := false
							for _, d := range sf.Deployments {
								if d.VMID == res.VMID {
									found = true
									break
								}
							}
							confirmedAbsent = !found
						}
						if confirmedAbsent {
							err = fmt.Errorf(i18n.T("%w (VM %s is not in the state either: %v)", "%w (ВМ %s тоже нет в state: %v)"), err, quoteCloud(res.VMID), rerr)
						} else {
							err = fmt.Errorf(i18n.T("%w (could not save local state update for VM %s: %v)", "%w (не удалось сохранить обновление локального состояния для ВМ %s: %v)"), err, quoteCloud(res.VMID), rerr)
						}
					}
				}
			}
			if perr := persistUnfinishedContinuation(res.VMID, res.FloatingIPID); perr != nil && !earlySaveFailed {
				if s.projectBound {
					perr = stderrors.New(i18n.T("ask the server operator to restore write access and retry with the same plan_id", "попросите оператора восстановить права записи и повторите вызов с тем же plan_id"))
				}
				err = fmt.Errorf(i18n.T("%w (plan continuation could not be saved: %v)", "%w (не удалось сохранить продолжение плана: %v)"), err, perr)
			}
			fields = access.fields(map[string]any{"vm_id": res.VMID, "plan_id": planID})
			if res.Status == "partial" {
				fields["status"] = "partial"
			}
			if res.FloatingIPID != "" {
				fields["floating_ip_id"] = res.FloatingIPID
			} else if res.PendingFloatingIPID != "" && res.FloatingIPConflict {
				fields["floating_ip_id"] = res.PendingFloatingIPID
			}
			if note := strings.TrimSpace(access.note()); note != "" {
				fields["note"] = note
			}
		} else {
			if (access.fileID != "" || access.password != "") && !removeFile {
				fields = access.fields(map[string]any{"plan_id": planID})
				if note := strings.TrimSpace(access.note()); note != "" {
					fields["note"] = note
				}
			}
			if isUUID(continuedID) && (!s.projectBound || (clierrors.Reason(err) != clierrors.CodeNotFound && clierrors.Reason(err) != clierrors.CodeConfigInvalid)) {
				if fields == nil {
					fields = map[string]any{}
				}
				fields["vm_id"] = continuedID
			}
		}
		return errAnswer(err, fields), true
	}

	// Record the VM in local state so status/list/destroy work on it. The
	// plan goes only after that: if the state cannot be written, a retry
	// of the same plan adopts the VM instead of losing it.
	directPersonalSuccess := res.Status == "running" && access.password != "" && accessFile != nil &&
		!(plan.Network.FloatingIP && (res.FIPActionChanged || res.LostFloatingIP != "" || res.PublicIP == ""))
	recordAccessID := access.fileID
	savedPersonalFileID := ""
	if directPersonalSuccess {
		savedPersonalFileID = access.fileID
		access.fileID = ""
		recordAccessID = clearVMAccessSentinel
	}
	if res.VMID != "" {
		if err := recordDeploymentFor(s.sameRecordProject(plan.ProjectID), eng.StateDir, eng.Maker(), plan, res, res.Status, recordAccessID); err != nil {
			if savedPersonalFileID != "" {
				access.fileID = savedPersonalFileID
			}
			fields := access.fields(map[string]any{"vm_id": res.VMID, "plan_id": planID})
			if res.FloatingIPID != "" {
				fields["floating_ip_id"] = res.FloatingIPID
			}
			if note := strings.TrimSpace(access.note()); note != "" {
				fields["note"] = note
			}
			if s.projectBound {
				return errAnswer(clierrors.New(clierrors.CodeConfigInvalid, i18n.T("The VM was created and is billed, but its deployment record could not be saved.", "ВМ создана и оплачивается. Не удалось сохранить запись о развёртывании."),
					i18n.T("Ask the server operator to restore write access and retry deploy_apply with the same plan_id.", "Попросите оператора сервера восстановить права записи и повторите evo deploy apply с тем же plan_id.")),
					fields), true
			}
			return errAnswer(deployApplyStateSaveErr(res.VMID, err, cli), fields), true
		}
	}
	if directPersonalSuccess {
		removeFile = true
	}
	// The plan stays until the VM runs AND any requested floating IP outcome
	// is resolved: a timeout, a VM still creating, or an unresolved/failed
	// floating IP is finished by repeating the same plan_id (the VM is adopted,
	// its IP and ports set then); deleting the plan before FIP resolution broke
	// the retry recommended in the note. A VM in error does not get better: its
	// plan goes after state is saved, while the access file and its binding
	// remain as long as the failed VM exists in the cloud.
	expectedFIP := firstNonEmptyStr(plan.RecordedFIPID, plan.Network.AttachFIPID)
	fipMatches := expectedFIP == "" || provision.SameFloatingIPID(firstNonEmptyStr(res.FloatingIPID, res.ExternalFloatingIPID), expectedFIP)
	fipResolved := (!plan.Network.FloatingIP && res.FIPConfirmed) || (res.FIPConfirmed && strings.TrimSpace(res.PublicIP) != "" && res.LostFloatingIP == "" && fipMatches)
	switch res.Status {
	case "running":
		if plan.Network.FloatingIP && res.FIPActionChanged {
			if s.projectBound {
				eng = planDeploymentView(ctx, eng)
			}
			updatedFIP := resolveDeployApplyFloatingIP(ctx, eng, plan, res.VMID, true)
			updated := engine.PlanPreview(plan)
			if res.VMID != "" {
				updated.AdoptingVMID = res.VMID
			}
			updated.SetFloatingIPAction(updatedFIP.previewAction())
			if !updatedFIP.OmitPreviewKey && updatedFIP.Name != "" {
				updated.Add("floating_ip_name", updatedFIP.Name)
			}
			if !updatedFIP.Checked && !updatedFIP.OmitPreviewKey {
				updated.Add("floating_ip_name_checked", false)
			}
			updated.Add("ssh_public_key", describeVMKey(plan.PublicKey, !plan.CallerSSHKey && eng.SSHPubKey != "" && plan.PublicKey == eng.SSHPubKey))
			if len(approvedKeys) > 0 {
				updated.Add("user_ssh_public_keys", userKeyNames(approvedKeys))
			}
			out := map[string]any{
				"status":     "confirmation_required",
				"message":    deployApplyPreviewMessage(plan, res.VMID),
				"warning":    fipSelectionChangeWarning(plan.FloatingIPName, updatedFIP.Name),
				"plan_id":    plan.PlanID,
				"expires_at": plan.ExpiresAt,
				"preview":    updated,
			}
			if res.VMID != "" {
				out["vm_id"] = res.VMID
			}
			access.fileFields(out)
			previewKey := deployApplyFIPPreviewKey(eng, plan)
			if tok := s.resetPreviewSig(ctx, previewKey, updatedFIP.sig()); tok != "" {
				if err := s.persistDeployApplyFIPPreview(ctx, eng, plan, updatedFIP, tok); err != nil {
					s.forgetPreviewToken(ctx, previewKey, tok)
					return s.deployApplyFIPPreviewPersistError(plan, updatedFIP, res.VMID, err), true
				}
				out["preview_token"] = tok
				if callerOf(ctx) != nil {
					out["hint"] = deployApplyReconfirmCLIHint(plan.Network.FloatingIP, plan.PlanID, res.VMID, updatedFIP.Name, tok)
				}
			}
			return toJSON(out), true
		}
		if plan.Network.FloatingIP && !res.FIPRetryable && (res.LostFloatingIP != "" || res.PublicIP == "") {
			fields := access.fields(map[string]any{"vm_id": res.VMID, "vm_status": res.Status, "plan_id": planID})
			if res.FloatingIPID != "" {
				fields["floating_ip_id"] = res.FloatingIPID
			} else if res.PendingFloatingIPID != "" && res.FloatingIPConflict {
				fields["floating_ip_id"] = res.PendingFloatingIPID
			}
			if res.LostFloatingIP != "" {
				fields["lost_floating_ip"] = res.LostFloatingIP
			}
			detail := res.FIPNote
			if detail == "" {
				detail = i18n.T("no public IP address was confirmed on the VM", "публичный IP-адрес ВМ не подтверждён")
			}
			fields["note"] = detail
			hint := i18n.Tf("The plan %s was kept: check existing floating IPs (list_floating_ips) and call deploy_apply again with the same plan_id to finish the network step.",
				"План %s сохранён: проверьте существующие floating IP (list_floating_ips) и повторите deploy_apply с тем же plan_id, чтобы завершить сетевой шаг.", planID)
			if callerOf(ctx) != nil {
				hint = i18n.Tf("The plan %[1]s was kept: check existing floating IPs ('evo vpc fips') and run 'evo deploy apply %[1]s' again to finish the network step.",
					"План %[1]s сохранён: проверьте существующие floating IP ('evo vpc fips') и повторите 'evo deploy apply %[1]s', чтобы завершить сетевой шаг.", planID)
			}
			return errAnswer(clierrors.New(clierrors.CodeVMProvisionFailed,
				i18n.Tf("VM %s is running, but its public floating IP could not be attached: %s",
					"ВМ %s запущена, но публичный floating IP не удалось привязать: %s", quoteCloud(res.VMID), detail),
				hint),
				fields), true
		}
		if fipResolved {
			deployplan.Delete(eng.StateDir, planID)
			_ = deletePersistedPlanPreview(eng.StateDir, planID)
			_, previewKey := deployApplyPreviewKey(ctx, eng, plan)
			s.clearPreviewTarget(previewKey)
		} else if perr := persistUnfinishedContinuation(res.VMID, res.FloatingIPID); perr != nil {
			fields := access.fields(map[string]any{"vm_id": res.VMID, "plan_id": planID})
			if note := strings.TrimSpace(access.note()); note != "" {
				fields["note"] = note
			}
			return errAnswer(s.planSaveError(planID, perr), fields), true
		}
	case "creating":
		if perr := persistUnfinishedContinuation(res.VMID, res.FloatingIPID); perr != nil {
			fields := access.fields(map[string]any{"vm_id": res.VMID, "vm_status": res.VMStatus, "plan_id": planID})
			if note := strings.TrimSpace(access.note()); note != "" {
				fields["note"] = note
			}
			return errAnswer(s.planSaveError(planID, perr), fields), true
		}
		deployplan.ClearFIPPreview(eng.StateDir, planID)
		// Cut by the call's budget or wait=false: not an error, the state
		// so far and the plan to repeat, which finishes the VM (D69).
		nextText := deployApplyCreatingNext(planID, res.VMID, cli)
		if res.VMStatus == "running" && res.FIPNote != "" && isUUID(res.VMID) {
			nextText = res.FIPNote
		} else if !plan.Network.FloatingIP && isUUID(res.VMID) {
			nextText = i18n.Tf("The VM is still being created. Call deploy_apply again with next_args (plan_id %s, confirmed=true, vm_id): it adopts this VM (no second one), waits and finishes it (ports); if the VM is gone by then, it refuses and creates nothing. vm_get vm_id=%s shows its state.",
				"ВМ ещё создаётся. Повторите evo deploy apply %s с --vm-id %[2]s: команда продолжит эту ВМ (вторую не создаст), дождётся её и доделает (порты); если ВМ к тому времени исчезнет — откажет и ничего не создаст. Состояние показывает evo vm get %[2]s.", planID, quoteCloud(res.VMID))
		}
		out := access.fields(map[string]any{"status": "creating", "vm_id": res.VMID, "vm_status": res.VMStatus, "plan_id": planID,
			"elapsed_sec": res.ElapsedSec,
			"next":        nextText})
		if res.FloatingIPID != "" {
			out["floating_ip_id"] = res.FloatingIPID
		}
		// The consent goes on for this VM and no other (continuedVM, D102).
		if isUUID(res.VMID) {
			nextStep(out, "deploy_apply", map[string]any{"plan_id": planID, "confirmed": true, continuedVMArg: res.VMID})
		}
		out["next"] = out["next"].(string) + access.note()
		return toJSON(out), false
	case "error":
		deployplan.Delete(eng.StateDir, planID)
		_ = deletePersistedPlanPreview(eng.StateDir, planID)
		_, previewKey := deployApplyPreviewKey(ctx, eng, plan)
		s.clearPreviewTarget(previewKey)
		return errAnswer(clierrors.New(clierrors.CodeVMProvisionFailed,
			i18n.Tf("VM %s is in an error state — %s", "ВМ %s в состоянии ошибки — %s", safeVMID(res.VMID), res.Note),
			deployApplyErrorHint(res.VMID, cli)),
			access.fields(map[string]any{"vm_id": res.VMID})), true
	case "timeout":
		perr := persistUnfinishedContinuation(res.VMID, res.FloatingIPID)
		fields := access.fields(map[string]any{"vm_id": res.VMID, "vm_status": res.Status, "plan_id": planID})
		hint := deployApplyTimeoutHint(planID, res.VMID, cli)
		hint += access.note()
		msg := i18n.Tf("VM %s is not running yet: %s", "ВМ %s ещё не запущена: %s", safeVMID(res.VMID), res.Note)
		if perr != nil {
			if s.projectBound {
				return errAnswer(s.planSaveError(planID, perr), fields), true
			}
			return errAnswer(clierrors.Wrap(clierrors.CodeStateCorrupted, msg, hint, perr), fields), true
		}
		return errAnswer(clierrors.New(clierrors.CodeVMProvisionFailed, msg, hint), fields), true
	default:
		perr := persistUnfinishedContinuation(res.VMID, res.FloatingIPID)
		fields := access.fields(map[string]any{"vm_id": res.VMID, "vm_status": res.Status, "plan_id": planID})
		msg := i18n.Tf("VM %s is %s: %s", "ВМ %s в состоянии %s: %s", safeVMID(res.VMID), quoteCloud(res.Status), res.Note)
		hint := deployApplyStoppedHint(planID, res.VMID, cli)
		if perr != nil {
			if s.projectBound {
				return errAnswer(s.planSaveError(planID, perr), fields), true
			}
			return errAnswer(clierrors.Wrap(clierrors.CodeStateCorrupted, msg, hint, perr), fields), true
		}
		// An adopted VM that is stopped (or stopping, shut off, …) does not
		// start by itself: retrying the plan would answer the same.
		return errAnswer(clierrors.New(clierrors.CodeVMProvisionFailed, msg, hint), fields), true
	}

	// If we injected the agent's own deploy key (EnsureSSHKey above), hand back an ssh command that
	// uses it (deployKeySSH, as provision does). The host key is checked
	// against the project's known_hosts:
	// pinned from the first connection when we make one (user keys), else
	// recorded by the first ssh (accept-new). The entry of an earlier VM on
	// the same reused IP is dropped first, so the new VM is not refused.
	if res.PublicIP != "" && localKey {
		dataDir := config.DataDir(eng.StateDir)
		note := i18n.T("Connect with the ssh command above (agent deploy key).", "Подключайтесь командой ssh выше (ключ развёртывания агента).")
		if s.projectBound {
			note = operatorDeployKeyHint()
		}
		hostKey := ""
		if keys, keysFile := approvedKeys, approvedFile; len(keys) > 0 {
			hk, kErr := appendKeys(ctx, res.PublicIP, plan.SSH.Login, eng.SSHKeyPEM, keys)
			switch {
			case kErr != nil && s.projectBound:
				note += i18n.T(" The user's SSH keys could not be installed. Ask the server operator to check access.", "Не удалось установить ключи SSH пользователя. Попросите оператора сервера проверить доступ.")
			case kErr != nil:
				note += i18n.Tf(" WARNING: user key auto-append failed (%v) — append the public key to ~/.ssh/authorized_keys on the VM manually.",
					" ВНИМАНИЕ: не удалось добавить ключ пользователя (%v) — добавьте открытый ключ в ~/.ssh/authorized_keys на ВМ вручную.", kErr)
			default:
				hostKey = hk
				if s.projectBound {
					note += i18n.Tf(" Installed %d approved SSH key(s).", " Установлено одобренных ключей SSH: %d.", len(keys))
				} else {
					note += i18n.Tf(" User SSH access configured automatically (%d key(s) from %s/%s).",
						" Вход пользователя по SSH настроен автоматически (ключей: %d, из %s/%s).", len(keys), filepath.Base(dataDir), keysFile)
				}
			}
		} else if !s.projectBound {
			note += i18n.Tf(" No %s/%s configured — to give the user SSH access, append their public key to ~/.ssh/authorized_keys on the VM after install.",
				" Файла %s/%s нет — чтобы дать пользователю вход по SSH, добавьте его открытый ключ в ~/.ssh/authorized_keys на ВМ после установки.", filepath.Base(dataDir), userKeysFile)
		}
		ssh, warning := s.deploymentSSH(eng.StateDir, plan.SSH.Login, res.PublicIP, hostKey)
		res.SSH = ssh
		note += warning
		if res.Note == "" {
			res.Note = note
		} else {
			res.Note = res.Note + "; " + note
		}
	}
	if pwNote := strings.TrimSpace(access.note()); pwNote != "" {
		if res.Note == "" {
			res.Note = pwNote
		} else {
			res.Note = res.Note + " " + pwNote
		}
	}
	out := map[string]any{}
	if b, merr := json.Marshal(res); merr == nil {
		_ = json.Unmarshal(b, &out)
	}
	if res.FIPConfirmed && res.ExternalFloatingIPID != "" && provision.SameFloatingIPID(res.ExternalFloatingIPID, expectedFIP) {
		out["floating_ip_id"] = res.ExternalFloatingIPID
	}
	if !fipResolved {
		out["plan_id"] = planID
	}
	access.fields(out)
	return toJSON(out), false
}

// describeVMKey names the key a VM of deploy_apply is created with: its
// type, SHA256 fingerprint and comment, and whose it is — the agent's
// deploy key of the folder or the ssh_key of the plan. A text that is no
// authorized_keys entry is named as it is: it is a public key, or nothing.
func describeVMKey(pub string, deployKey bool) string {
	if pub == "" {
		return ""
	}
	name := keyName(pub)
	if deployKey {
		return name + i18n.T(" (the agent's deploy key of evo)", " (ключ развёртывания evo для агента)")
	}
	return name + i18n.T(" (ssh_key of the plan)", " (ssh_key плана)")
}

// userKeyNames names the keys deploy_apply appends to authorized_keys of
// the VM, as describeUserKeys does for deploy_plan, one string each.
func userKeyNames(keys []string) []any {
	out := make([]any, 0, len(keys))
	for _, k := range keys {
		out = append(out, keyName(k))
	}
	return out
}

// keyName is an authorized_keys entry in words: type, SHA256 fingerprint,
// comment and options (command="…" runs instead of the login shell). The
// comment and the options are text of .evo/user_authorized_keys, which may
// have come with a repository someone else wrote: quoted as data, as text
// from the cloud is (quoteCloud; «Риск», conclusion 92). An entry that does
// not parse is never quoted raw, to avoid leaking unparsed key material or
// comments.
func keyName(entry string) string {
	if images.ContainsUnsupportedDSAKey(entry, true) {
		return i18n.T("unsupported ssh-dss (DSA) key", "неподдерживаемый ключ ssh-dss (DSA)")
	}
	pub, comment, options, _, err := ssh.ParseAuthorizedKey([]byte(entry))
	if err != nil {
		return i18n.T("unrecognized SSH public key", "нераспознанный публичный SSH-ключ")
	}
	parts := []string{pub.Type(), ssh.FingerprintSHA256(pub)}
	if comment != "" {
		parts = append(parts, quoteCloud(comment))
	}
	if len(options) > 0 {
		parts = append(parts, "options "+quoteCloud(strings.Join(options, ",")))
	}
	return strings.Join(parts, " ")
}

func validateSavedPlanKeys(eng *engine.Engine, plan *deployplan.Plan) error {
	if plan == nil {
		return nil
	}
	isEngineDeployKey := func(val string) bool {
		return eng != nil && eng.SSHPubKey != "" && val == eng.SSHPubKey && !plan.CallerSSHKey && !plan.CallerMetaKey
	}
	checkKey := func(val string) error {
		if val == "" {
			return nil
		}
		if images.ContainsUnsupportedDSAKey(val, true) {
			return errPlanUnsupportedDSAKey(plan.PlanID)
		}
		if isEngineDeployKey(val) {
			return nil
		}
		if _, err := deployplan.ParseOwnerPublicKey(val); err != nil {
			return errPlanInvalidSSHKey(plan.PlanID)
		}
		return nil
	}

	if err := checkKey(plan.PublicKey); err != nil {
		return err
	}

	if plan.MetaSchemaVerified {
		checked := make(map[string]bool, len(plan.SSHKeyFields))
		for _, kf := range plan.SSHKeyFields {
			checked[kf] = true
			if err := checkKey(plan.MetaStatic[kf]); err != nil {
				return err
			}
		}
		if plan.SSHKeyFieldsComplete {
			return nil
		}
		// Earlier planner versions could set MetaSchemaVerified and CallerMetaKey
		// while leaving SSHKeyFields empty or incomplete for key-named fields
		// declared with non-"text" field types (such as "string" or "email").
		// When SSHKeyFieldsComplete is false, also check well-known key field
		// names (never plain text fields like description).
		keyNames := make([]string, 0, len(plan.MetaStatic))
		for k := range plan.MetaStatic {
			if !checked[k] && images.IsKeyMetadataFieldName(k) {
				keyNames = append(keyNames, k)
			}
		}
		slices.Sort(keyNames)
		for _, k := range keyNames {
			v := plan.MetaStatic[k]
			if v == "" {
				continue
			}
			if images.ContainsUnsupportedDSAKey(v, true) {
				return errPlanUnsupportedDSAKey(plan.PlanID)
			}
			if plan.CallerMetaKey {
				if err := checkKey(v); err != nil {
					return err
				}
			}
		}
		return nil
	}

	checked := make(map[string]bool, len(plan.SSHKeyFields)+3)
	for _, kf := range plan.SSHKeyFields {
		checked[kf] = true
		if err := checkKey(plan.MetaStatic[kf]); err != nil {
			return err
		}
	}

	keys := make([]string, 0, len(plan.MetaStatic))
	for k := range plan.MetaStatic {
		if !checked[k] {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	for _, k := range keys {
		if !images.IsKeyMetadataFieldName(k) {
			continue
		}
		checked[k] = true
		if err := checkKey(plan.MetaStatic[k]); err != nil {
			return err
		}
	}
	for _, k := range keys {
		if checked[k] {
			continue
		}
		v := plan.MetaStatic[k]
		if v == "" {
			continue
		}
		if images.ContainsUnsupportedDSAKey(v, true) {
			return errPlanUnsupportedDSAKey(plan.PlanID)
		}
		if images.LooksLikeSSHPublicKey(v) {
			if err := checkKey(v); err != nil {
				return err
			}
		}
	}
	return nil
}

func errPlanUnsupportedDSAKey(planID string) error {
	return clierrors.New(clierrors.CodeConfigInvalid,
		i18n.Tf("plan %s uses unsupported SSH key algorithm ssh-dss (DSA)",
			"план %s использует неподдерживаемый алгоритм SSH-ключа ssh-dss (DSA)", planID),
		i18n.T("DSA (ssh-dss) keys are no longer supported. Generate an Ed25519 key (ssh-keygen -t ed25519) or use an RSA/ECDSA OpenSSH .pub key, then run deploy_plan (evo deploy plan) again and apply the new plan.",
			"Ключи DSA (ssh-dss) больше не поддерживаются. Создайте ключ Ed25519 (ssh-keygen -t ed25519) или используйте публичный ключ RSA или ECDSA из файла .pub, затем заново выполните deploy_plan (evo deploy plan) и примените новый план."))
}

func errPlanInvalidSSHKey(planID string) error {
	return clierrors.New(clierrors.CodeConfigInvalid,
		i18n.Tf("plan %s contains an invalid or unsupported public SSH key",
			"план %s содержит некорректный или неподдерживаемый публичный SSH-ключ", planID),
		i18n.T("Supply a valid Ed25519, RSA, or ECDSA OpenSSH .pub key (DSA/ssh-dss is not supported), then run deploy_plan (evo deploy plan) again and apply the new plan.",
			"Укажите корректный публичный SSH-ключ OpenSSH формата Ed25519, RSA или ECDSA из файла .pub (DSA/ssh-dss не поддерживается), затем заново выполните deploy_plan (evo deploy plan) и примените новый план."))
}

func mergeStrings(a, b []string) []string {
	out := append([]string(nil), a...)
	for _, s := range b {
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

func mergeRules(a, b []state.SGRule) []state.SGRule {
	out := append([]state.SGRule(nil), a...)
	for _, r := range b {
		if !slices.ContainsFunc(out, func(o state.SGRule) bool { return o.ID == r.ID }) {
			out = append(out, r)
		}
	}
	return out
}

// FlavorsNote is the note of list_flavors; the CLI translates it by this
// text (cli.listNoteRU).
const FlavorsNote = "est_monthly_rub is a rate-card estimate incl. 10GB SSD, not a billed price; cpu_share is the guaranteed share of a vCPU: 1:1 — 100%, 1:3 — 30%, 1:10 — 10% (the Cloud.ru specification); est_note marks an estimate that does not count the share"

// handleListFlavors lists flavors with a monthly cost estimate each.
func (s *Registry) handleListFlavors(ctx context.Context, args map[string]any) (string, bool) {
	eng, err := s.authedEngine(ctx, nil)
	if err != nil {
		return errResult(err), true
	}
	flavors, err := eng.Cloud.ListFlavors(ctx)
	if err != nil {
		return errResult(err), true
	}
	// Small ones first, GPU last: the CLI table and an agent both pick
	// from the top. A copy: the client may hand out a cached slice.
	flavors = slices.Clone(flavors)
	provision.SortFlavors(flavors)
	out := make([]map[string]any, 0, len(flavors))
	for _, f := range flavors {
		if !flavorMatches(f, args) {
			continue
		}
		est := pricing.EstimateFor(f.Name, f.Share, f.VCPUs, f.RAMGB, 10, "SSD")
		row := map[string]any{
			"name":            f.Name,
			"vcpus":           f.VCPUs,
			"ram_gb":          f.RAMGB,
			"free_tier":       f.FreeTier,
			"est_monthly_rub": est.TotalMonthlyRub,
		}
		// Only what the catalogue sent (С5): no field, no key.
		if f.Share != "" {
			row["cpu_share"] = f.Share
		}
		// The card prices a vCPU at one rate: a share below a core is
		// priced as a whole one (Ц-5, FB15-10).
		if f.Share != "" && f.Share != "1:1" && est.Source == pricing.SourceVCPURAM {
			row["est_note"] = "estimate without the vCPU share: the tariff prices a shared vCPU lower (tariff_url)"
		}
		if f.GPU != nil {
			row["gpu"] = *f.GPU
		}
		if f.Type != nil {
			row["spot"] = f.Spot()
		}
		if z := f.ZoneNames(); z != nil {
			row["zones"] = z
		}
		out = append(out, row)
	}
	return toJSON(map[string]any{
		"flavors": out,
		"note":    FlavorsNote,
		// The rates of a shared vCPU, which the estimate does not know.
		"tariff_url": engine.TariffURL(engine.ResourceVM),
	}), false
}

// flavorMatches reports whether f passes the filters of list_flavors: each
// one set keeps only the flavors whose catalogue entry says so — a flavor
// the catalogue says nothing of on the point does not pass it.
func flavorMatches(f *provision.Flavor, args map[string]any) bool {
	if n := intArg(args, "cpu", 0); n > 0 && f.VCPUs != n {
		return false
	}
	if n := intArg(args, "ram", 0); n > 0 && f.RAMGB != n {
		return false
	}
	if s := stringArg(args, "share"); s != "" && f.Share != s {
		return false
	}
	// The zone by its name in any case or its id, as D67 matches it.
	if z := stringArg(args, "zone"); z != "" && !provision.AvailableIn(f, z, z) {
		return false
	}
	if g, ok := args["gpu"].(bool); ok && (f.GPU == nil || (*f.GPU > 0) != g) {
		return false
	}
	if s, ok := args["spot"].(bool); ok && (f.Type == nil || f.Spot() != s) {
		return false
	}
	return true
}

// handleListDiskTypes lists disk types (id + name).
func (s *Registry) handleListDiskTypes(ctx context.Context, args map[string]any) (string, bool) {
	eng, err := s.authedEngine(ctx, nil)
	if err != nil {
		return errResult(err), true
	}
	dts, err := eng.Cloud.ListDiskTypes(ctx, eng.Config.ProjectID)
	if err != nil {
		return errResult(err), true
	}
	out := make([]map[string]any, 0, len(dts))
	for _, d := range dts {
		row := map[string]any{"id": d.ID, "name": d.Name}
		// Only what the catalogue sent (С5): no field, no key (D54,
		// FB15-6: what a disk of the type may be, before it is asked for).
		if d.MinSize != nil {
			row["min_size_gb"] = *d.MinSize
		}
		if d.MaxSize != nil {
			row["max_size_gb"] = *d.MaxSize
		}
		if d.FreeTier != nil {
			row["free_tier"] = *d.FreeTier
		}
		if z := d.ZoneNames(); z != nil {
			row["zones"] = z
		}
		if d.SpeedLimits != nil {
			row["speed_limits"] = d.SpeedLimits
		}
		out = append(out, row)
	}
	return toJSON(map[string]any{"disk_types": out}), false
}

// handleListSubnets lists the project's subnets and the network settings the API supplied.
func (s *Registry) handleListSubnets(ctx context.Context, args map[string]any) (string, bool) {
	eng, err := s.authedEngine(ctx, nil)
	if err != nil {
		return errResult(err), true
	}
	subnets, err := eng.Cloud.ListSubnets(ctx, eng.Config.ProjectID)
	if err != nil {
		return errResult(err), true
	}
	out := make([]map[string]any, 0, len(subnets))
	for _, s := range subnets {
		item := map[string]any{"id": s.ID, "name": s.Name, "availability_zone_id": s.AvailabilityZoneID}
		// The name of the zone, read with the subnet (Линия CLI).
		if s.AvailabilityZoneName != "" {
			item["availability_zone_name"] = s.AvailabilityZoneName
		}
		// Only what the list sent: no field, no key.
		if s.State != "" {
			item["state"] = s.State
		}
		if s.VPCID != "" {
			item["vpc_id"] = s.VPCID
		}
		if _, err := netip.ParsePrefix(s.SubnetAddress); err == nil {
			item["cidr"] = s.SubnetAddress
		}
		if s.DNSServers != nil {
			item["dns_servers"] = *s.DNSServers
		}
		out = append(out, item)
	}
	return toJSON(map[string]any{"subnets": out}), false
}

// handleListSecurityGroups lists security groups (id, name, zone), with
// each group's rules when rules=true (one more API call per group).
func (s *Registry) handleListSecurityGroups(ctx context.Context, args map[string]any) (string, bool) {
	eng, err := s.authedEngine(ctx, nil)
	if err != nil {
		return errResult(err), true
	}
	sgs, err := eng.Cloud.ListSecurityGroups(ctx, eng.Config.ProjectID)
	if err != nil {
		return errResult(err), true
	}
	withRules, _ := args["rules"].(bool)
	out := make([]map[string]any, 0, len(sgs))
	for _, g := range sgs {
		item := map[string]any{"id": g.ID, "name": g.Name, "availability_zone_id": g.AvailabilityZoneID}
		if g.AvailabilityZoneName != "" {
			item["availability_zone_name"] = g.AvailabilityZoneName
		}
		if withRules {
			rules, err := provision.ReadSecurityGroupRulesComplete(ctx, eng.Cloud, g.ID)
			if err != nil {
				return errResult(fmt.Errorf(i18n.T("rules of security group %s: %w", "правила группы безопасности %s: %w"), quoteCloud(g.Name), err)), true
			}
			if rules == nil {
				rules = []*provision.SGRule{}
			}
			item["rules"] = rules
		}
		out = append(out, item)
	}
	return toJSON(map[string]any{"security_groups": out}), false
}

// handleOpenPorts adds ingress rules for the given ports to a security group.
// planOpenPorts plans open_ports (gate.go): the group and its rules are read
// before the question, a group that is not there is refused, and the
// preview says the protocol and the source the rules open the ports to
// (0.0.0.0/0 by default) and what is open already (G13-23, D35).
func (s *Registry) planOpenPorts(ctx context.Context, args map[string]any) (*Plan, error) {
	sgRef := stringArg(args, "security_group")
	ports, err := portsArg("ports", args["ports"])
	if err != nil {
		return nil, err
	}
	if sgRef == "" || len(ports) == 0 {
		return nil, usageErr("security_group and ports are required", "нужны security_group и ports")
	}
	proto := firstNonEmptyStr(stringArg(args, "protocol"), "tcp")
	cidr := firstNonEmptyStr(stringArg(args, "cidr"), "0.0.0.0/0")
	eng, err := s.authedEngine(ctx, nil)
	if err != nil {
		return nil, err
	}
	target, err := securityGroupFor(ctx, eng, sgRef)
	if err != nil {
		return nil, err
	}
	// The group list carries no rules: read them completely before planning,
	// so overlapping or partial pages cannot hide existing rules (such as a
	// group-only restriction) and trigger unintended CIDR writes.
	rules, err := provision.ReadSecurityGroupRulesComplete(ctx, eng.Cloud, target.ID)
	if err != nil {
		return nil, err
	}
	willOpen, alreadyOpen, wider := []string{}, []string{}, []string{}
	// Ports a rule lets in only from another security group: not open to
	// cidr, and no rule is added for them (sgrules.GroupsOnly) — named
	// apart, never as «already open».
	var groupOnly []sgrules.GroupOnlyPort
	for _, p := range ports {
		groups := sgrules.GroupsOnly(rules, proto, p, cidr)
		switch covered, w := sgrules.Coverage(rules, proto, p, cidr); {
		case !covered:
			willOpen = append(willOpen, strconv.Itoa(p))
		case len(groups) > 0:
			groupOnly = append(groupOnly, sgrules.GroupOnlyPort{Port: strconv.Itoa(p), Groups: groups})
		case w:
			wider = append(wider, strconv.Itoa(p))
			fallthrough
		default:
			alreadyOpen = append(alreadyOpen, strconv.Itoa(p))
		}
	}
	// Who the rules act on, and the rule of D105: the whole internet on a
	// shared group needs the person's word — refused before the question,
	// with or without the consent. Only when a rule would be added.
	use, err := sgGroupUse(ctx, eng, target)
	if err != nil {
		return nil, err
	}
	if len(willOpen) > 0 {
		if err := internetOnSharedGroup(target, use, portsWords(willOpen, proto), cidr, boolArg(args, allowInternetArg, false)); err != nil {
			return nil, err
		}
	}
	message := i18n.Tf("open_ports would open %s/%s from %s on security group %q (shared per zone — affects every VM in it).",
		"open_ports откроет %s/%s из %s в группе безопасности %q (она общая для зоны — затронет каждую ВМ в ней).",
		strings.Join(willOpen, ","), proto, cidr, target.Name)
	if len(willOpen) == 0 && len(groupOnly) > 0 {
		// No «every port is open» next to a port that is not: the open
		// ones and the others are named apart.
		var only []string
		for _, g := range groupOnly {
			only = append(only, g.Port)
		}
		open := i18n.T("none", "ни одного")
		if len(alreadyOpen) > 0 {
			open = strings.Join(alreadyOpen, ",")
		}
		message = i18n.Tf("On security group %q (%s from %s) already open: %s. NOT open, and open_ports adds no rule for them: %s — a rule lets them in only from another security group (open_only_to_groups). The consent changes nothing.",
			"В группе безопасности %q (%s из %s) уже открыты: %s. НЕ открыты, и open_ports правило для них не добавит: %s — правило пускает их только из другой группы безопасности (open_only_to_groups). Подтверждение ничего не изменит.",
			target.Name, proto, cidr, open, strings.Join(only, ","))
	} else if len(willOpen) == 0 {
		// Nothing to open: the question stays until major (owner's decision
		// 06.11, variant Г; a repeat without it is the class of D81), and
		// the preview says the consent changes nothing.
		message = i18n.Tf("Every port asked for is already open on security group %q (%s/%s from %s): the consent changes nothing, no rule is added.",
			"Все запрошенные порты уже открыты в группе безопасности %q (%s/%s из %s): подтверждение ничего не изменит, правила не добавятся.",
			target.Name, strings.Join(alreadyOpen, ","), proto, cidr)
	}
	preview := portGroupPreview(message, eng.Config.ProjectID, target)
	preview["protocol"], preview["cidr"] = proto, cidr
	preview["will_open"], preview["already_open"] = willOpen, alreadyOpen
	openOnlyToGroups(preview, groupOnly, target, proto, cidr, false)
	sgUseFields(preview, use)
	if len(willOpen) > 0 {
		ranges := make([]string, len(willOpen))
		for i, p := range willOpen {
			ranges[i] = p + ":" + p
		}
		preview["direction"] = "ingress"
		preview["ether_type"] = "IPv4"
		preview["port_range"] = ranges
		preview["description"] = "opened via open_ports"
		sgRulePrice(preview)
		if sgrules.Internet(cidr) {
			preview["open_to_internet"] = true
		}
	}
	if len(wider) > 0 {
		// Open by a rule wider than asked (a range, any protocol, a wider
		// source): said, and no second rule made.
		preview["already_open_wider"] = wider
	}
	return &Plan{Preview: preview, Execute: func(ctx context.Context) (string, bool) {

		var opened, pendingPorts, skipped, skippedWider, failed []string
		created := []portRuleChange{}
		var pending []portRuleChange
		var missingID, unconfirmedState, idConflict bool
		seenIDCount := map[string]int{}
		// Why each port failed: the answer said status ok with failed ports and
		// no reason, exit 0, when every rule was refused (QA 20.10, QA-3).
		failures := map[string]string{}
		var firstErr error
		openedHere := map[int]bool{}
		for _, p := range ports {
			pr := fmt.Sprintf("%d:%d", p, p)
			if covered, wider := sgrules.Coverage(rules, proto, p, cidr); covered || openedHere[p] {
				if !openedHere[p] && len(sgrules.GroupsOnly(rules, proto, p, cidr)) > 0 {
					// Not open to cidr and no rule added: not «already open».
					continue
				}
				skipped = append(skipped, strconv.Itoa(p))
				if wider {
					skippedWider = append(skippedWider, strconv.Itoa(p))
				}
				continue
			}
			rule := provision.SGRule{
				Direction:      "ingress",
				EtherType:      "IPv4",
				IPProtocol:     proto,
				PortRange:      pr,
				RemoteIPPrefix: cidr,
				Description:    "opened via open_ports",
			}
			made, e := eng.Cloud.AddSecurityGroupRule(ctx, target.ID, eng.Config.ProjectID, rule)
			if e != nil {
				failed = append(failed, strconv.Itoa(p))
				failures[strconv.Itoa(p)] = e.Error()
				if firstErr == nil {
					firstErr = fmt.Errorf(i18n.T("open port %d: %w", "открытие порта %d: %w"), p, e)
				}
				continue
			}
			state, id := "", ""
			if made != nil {
				state = strings.TrimSpace(made.State)
				if made.ID != "" && strings.TrimSpace(made.ID) == made.ID {
					id = made.ID
				}
			}
			switch {
			case sgRuleFailed(state) || engine.DeletingState(state):
				e := sgRuleStateError(target.Name, state)
				failed = append(failed, strconv.Itoa(p))
				failures[strconv.Itoa(p)] = e.Error()
				if firstErr == nil {
					firstErr = fmt.Errorf(i18n.T("open port %d: %w", "открытие порта %d: %w"), p, e)
				}
			case state == "created":
				// Open now: the port is not opened a second time (R4-19).
				openedHere[p] = true
				opened = append(opened, strconv.Itoa(p))
				if id != "" {
					seenIDCount[strings.ToLower(id)]++
					created = append(created, portRuleChange{ID: id, Port: p})
				} else {
					missingID = true
				}
			case state == "" && id == "":
				openedHere[p] = true
				opened = append(opened, strconv.Itoa(p))
				missingID = true
			default:
				// Non-terminal state (e.g. "creating") or usable ID with empty state:
				// confirm by reading the group before reporting the rule as created.
				openedHere[p] = true
				if id != "" {
					seenIDCount[strings.ToLower(id)]++
					pending = append(pending, portRuleChange{ID: id, Port: p})
				} else {
					pendingPorts = append(pendingPorts, strconv.Itoa(p))
					unconfirmedState = true
				}
			}
		}
		if len(created) > 0 {
			keptCreated := make([]portRuleChange, 0, len(created))
			conflictedPorts := map[string]bool{}
			for _, c := range created {
				if seenIDCount[strings.ToLower(c.ID)] > 1 {
					idConflict = true
					portStr := strconv.Itoa(c.Port)
					conflictedPorts[portStr] = true
					pendingPorts = append(pendingPorts, portStr)
					continue
				}
				keptCreated = append(keptCreated, c)
			}
			if len(conflictedPorts) > 0 {
				created = keptCreated
				keptOpened := make([]string, 0, len(opened))
				for _, portStr := range opened {
					if !conflictedPorts[portStr] {
						keptOpened = append(keptOpened, portStr)
					}
				}
				opened = keptOpened
			}
		}
		if len(pending) > 0 {
			toConfirm := make([]portRuleChange, 0, len(pending))
			for _, p := range pending {
				if seenIDCount[strings.ToLower(p.ID)] > 1 {
					idConflict = true
					pendingPorts = append(pendingPorts, strconv.Itoa(p.Port))
					continue
				}
				toConfirm = append(toConfirm, p)
			}
			confirmedPending, failedPending, unresolvedPending, confirmConflict := s.confirmCreatedPortRules(ctx, eng, target, proto, cidr, toConfirm)
			if confirmConflict {
				idConflict = true
			}
			for _, c := range confirmedPending {
				opened = append(opened, strconv.Itoa(c.Port))
				created = append(created, c)
			}
			for _, p := range toConfirm {
				if e, ok := failedPending[p.Port]; ok {
					portStr := strconv.Itoa(p.Port)
					failed = append(failed, portStr)
					failures[portStr] = e.Error()
					if firstErr == nil {
						firstErr = fmt.Errorf(i18n.T("open port %d: %w", "открытие порта %d: %w"), p.Port, e)
					}
				}
			}
			for _, u := range unresolvedPending {
				pendingPorts = append(pendingPorts, strconv.Itoa(u.Port))
				unconfirmedState = true
			}
		}
		res := map[string]any{
			"status":            "ok",
			"security_group":    target.Name,
			"security_group_id": target.ID,
			"created_rules":     created,
			"protocol":          proto,
			"cidr":              cidr,
			"opened":            opened,
			"already_open":      skipped,
			"failed":            failed,
		}
		if len(pendingPorts) > 0 {
			res["pending"] = pendingPorts
		}
		openOnlyToGroups(res, groupOnly, target, proto, cidr, true)
		if idConflict {
			res["warning"] = i18n.T("Cloud.ru returned conflicting or mismatched rule IDs for created rules. Ambiguous rules were excluded from created_rules. list_security_groups with rules=true shows the current rules.",
				"Cloud.ru вернул конфликтующие или несовпадающие ID созданных правил. Неоднозначные правила исключены из created_rules. Текущие правила показывает list_security_groups с rules=true.")
		} else if unconfirmedState {
			res["warning"] = i18n.T("Some rule creations are still unconfirmed. created_rules lists only confirmed rules. list_security_groups with rules=true shows the current rules.",
				"Создание части правил ещё не подтверждено. В created_rules перечислены только подтверждённые правила. Текущие правила показывает list_security_groups с rules=true.")
		} else if missingID || len(created) < len(opened) {
			res["warning"] = i18n.T("Cloud.ru accepted a rule without returning its ID. created_rules lists only confirmed rules with a returned ID.",
				"Cloud.ru принял правило без ID в ответе. В created_rules перечислены только подтверждённые правила с полученным ID.")
		}
		if len(skippedWider) > 0 {
			// As the preview said it (already_open_wider).
			res["already_open_wider"] = skippedWider
		}
		if firstErr == nil {
			if len(pendingPorts) > 0 {
				res["status"] = "creating"
				nextStep(res, "list_security_groups", map[string]any{"rules": true})
			}
			return toJSON(res), false
		}
		res["failures"] = failures
		if len(opened) == 0 && len(pendingPorts) == 0 {
			// Nothing opened: an error, its reason from the first refusal (an
			// API status: API_ERROR, AUTH_FAILED, ...).
			res["status"] = "error"
			return errAnswer(firstErr, res), true
		}
		// Some opened or pending, some not: partial, as disk_create and destroy say it;
		// the reason is the first refusal's.
		res["status"] = "partial"
		if len(opened) == 0 {
			return errAnswer(fmt.Errorf(i18n.T("pending %s, not opened %s: %w", "ожидают подтверждения %s, не открыты %s: %w"), strings.Join(pendingPorts, ","), strings.Join(failed, ","), firstErr), res), true
		}
		return errAnswer(fmt.Errorf(i18n.T("opened %s, not opened %s: %w", "открыты %s, не открыты %s: %w"), strings.Join(opened, ","), strings.Join(failed, ","), firstErr), res), true
	}}, nil
}

// securityGroupByRef is the project's security group named or numbered
// ref; one that is not there is NOT_FOUND, and a name several groups share
// is USAGE naming their ids.
func securityGroupByRef(ctx context.Context, eng *engine.Engine, ref string) (*provision.SecurityGroup, error) {
	sgs, err := eng.Cloud.ListSecurityGroups(ctx, eng.Config.ProjectID)
	if err != nil {
		return nil, err
	}
	var named []*provision.SecurityGroup
	for _, g := range sgs {
		if g.ID == ref {
			return g, nil
		}
		if g.Name == ref {
			named = append(named, g)
		}
	}
	switch len(named) {
	case 1:
		return named[0], nil
	case 0:
	default:
		// The first the list gave was taken, and its rules were the ones
		// changed (review of #315).
		ids := make([]string, 0, len(named))
		for _, g := range named {
			ids = append(ids, g.ID)
		}
		return nil, clierrors.New(clierrors.CodeUsage,
			i18n.Tf("%d security groups are named %q: %s", "%d групп безопасности с именем %q: %s", len(named), ref, strings.Join(ids, ", ")),
			i18n.T("Name the group by its id (list_security_groups).", "Укажите группу по id (list_security_groups)."))
	}
	return nil, clierrors.New(clierrors.CodeNotFound,
		i18n.Tf("security group %q not found", "группа безопасности %q не найдена", ref),
		i18n.T("list_security_groups lists the project's groups.", "Группы проекта — в выводе list_security_groups."))
}

// planClosePorts plans close_ports (gate.go), the delete of the ingress
// rules open_ports adds — not its undo: a rule of the port that was there
// before goes too (G13-9, D37; #1743): the ingress rules of exactly the ports, protocol and source
// given, read before the question. A group that is not there is the call's
// error; no rule to close is already deleted (D26), with no question. The
// group is shared per zone: the preview says so, as open_ports' does.
func (s *Registry) planClosePorts(ctx context.Context, args map[string]any) (*Plan, error) {
	sgRef := stringArg(args, "security_group")
	ports, err := portsArg("ports", args["ports"])
	if err != nil {
		return nil, err
	}
	if sgRef == "" || len(ports) == 0 {
		return nil, usageErr("security_group and ports are required", "нужны security_group и ports")
	}
	proto := firstNonEmptyStr(stringArg(args, "protocol"), "tcp")
	cidr := firstNonEmptyStr(stringArg(args, "cidr"), "0.0.0.0/0")
	eng, err := s.authedEngine(ctx, nil)
	if err != nil {
		return nil, err
	}
	target, err := securityGroupByRef(ctx, eng, sgRef)
	if err != nil {
		return nil, err
	}
	rules, err := provision.ReadSecurityGroupRulesComplete(ctx, eng.Cloud, target.ID)
	if err != nil {
		return nil, err
	}
	type closing struct {
		portRuleChange
		deleting bool
	}
	var toClose []closing
	var closedAlready []string
	going := map[string]bool{}
	for _, p := range ports {
		found := false
		for _, r := range rules {
			if r.Direction == "ingress" && r.IPProtocol == proto && r.PortRange == fmt.Sprintf("%d:%d", p, p) && r.RemoteIPPrefix == cidr {
				found = true
				if !going[r.ID] {
					toClose = append(toClose, closing{portRuleChange{ID: r.ID, Port: p}, engine.DeletingState(r.State)})
					going[r.ID] = true
				}
			}
		}
		if !found {
			closedAlready = append(closedAlready, strconv.Itoa(p))
		}
	}
	if len(toClose) == 0 {
		ref := i18n.Tf("%s/%s from %s", "%s/%s из %s", strings.Join(closedAlready, ","), proto, cidr)
		out, isErr := s.deleteFailedAs("close_ports", "ports", ref, clierrors.New(clierrors.CodeNotFound,
			i18n.Tf("no rule %s in security group %q", "правила %s в группе безопасности %q нет", ref, target.Name), ""))
		if !isErr {
			res := map[string]any{"security_group": target.Name, "security_group_id": target.ID, "deleted_rules": []portRuleChange{}}
			if err := json.Unmarshal([]byte(out), &res); err != nil {
				return nil, err
			}
			out = toJSON(res)
		}
		return answered(out, isErr), nil
	}
	// The last rule that lets SSH in to a deployment of this folder: the
	// decision of sg_rule_delete, for the call whole — the other ports of
	// it are not closed either.
	cutsSSH := sgCutsSSH(eng.StateDir, target, rules, going)
	listed := make([]map[string]any, 0, len(toClose))
	alreadyDeleting := 0
	for _, c := range toClose {
		if cutsSSH && c.Port == 22 && !boolArg(args, allowCutSSHArg, false) {
			return nil, cutSSHRefusal(c.ID, target)
		}
		listed = append(listed, map[string]any{"id": c.ID, "port": c.Port, "protocol": proto, "cidr": cidr})
		if c.deleting {
			alreadyDeleting++
		}
	}
	message := i18n.Tf("close_ports would delete %d rule(s) of security group %q (shared per zone — affects every VM in it).",
		"close_ports удалит правила (%d) группы безопасности %q (она общая для зоны — затронет каждую ВМ в ней).", len(toClose)-alreadyDeleting, target.Name)
	if alreadyDeleting > 0 {
		message += i18n.Tf(" Already being deleted: %d.", " Уже удаляются: %d.", alreadyDeleting)
	}
	preview := portGroupPreview(message, eng.Config.ProjectID, target)
	preview["rules"], preview["already_closed"] = listed, closedAlready
	if cutsSSH {
		preview["cuts_ssh"] = true
	}
	return &Plan{Preview: preview, Execute: func(ctx context.Context) (string, bool) {
		var closed, failed []string
		var accepted []portRuleChange
		failures := map[string]string{}
		var firstErr error
		writeCtx := httpretry.NoStatusRetries(httpretry.Once(ctx))
		for _, c := range toClose {
			port := strconv.Itoa(c.Port)
			if c.deleting {
				closed = append(closed, port)
				continue
			}
			// A rule gone meanwhile is closed (D26).
			if e := eng.Cloud.DeleteSecurityGroupRule(writeCtx, target.ID, c.ID); e == nil {
				accepted = append(accepted, c.portRuleChange)
			} else if !isGone(e) {
				failed = append(failed, port)
				failures[port] = e.Error()
				if firstErr == nil {
					firstErr = fmt.Errorf(i18n.T("close port %d: %w", "закрытие порта %d: %w"), c.Port, e)
				}
				continue
			}
			closed = append(closed, port)
		}
		deleted := deletedPortRules(ctx, eng, target.ID, accepted)
		res := map[string]any{
			"status":            "ok",
			"security_group":    target.Name,
			"security_group_id": target.ID,
			"deleted_rules":     deleted,
			"protocol":          proto,
			"cidr":              cidr,
			"closed":            closed,
			"already_closed":    closedAlready,
			"failed":            failed,
		}
		if alreadyDeleting > 0 || len(deleted) < len(accepted) {
			res["warning"] = i18n.T("Some deletions are still unconfirmed. list_security_groups with rules=true shows the current rules.",
				"Удаление части правил ещё не подтверждено. Текущие правила показывает list_security_groups с rules=true.")
		}
		if firstErr == nil {
			return toJSON(res), false
		}
		res["failures"] = failures
		res["status"] = "partial"
		if len(closed) == 0 {
			res["status"] = "error"
			return errAnswer(firstErr, res), true
		}
		return errAnswer(fmt.Errorf(i18n.T("closed %s, not closed %s: %w", "закрыты %s, не закрыты %s: %w"), strings.Join(closed, ","), strings.Join(failed, ","), firstErr), res), true
	}}, nil
}

func fipRefNotBoth() error {
	return clierrors.New(clierrors.CodeUsage,
		i18n.T("pass id or ip_address, not both", "укажите id или ip_address, не оба"),
		i18n.T("The id comes from list_floating_ips; ip_address finds the floating IP by its address.",
			"id — из list_floating_ips; по ip_address floating IP ищется по адресу."))
}

// planReleaseFloatingIP plans the release of a floating IP (gate.go), refusing one in use.
func (s *Registry) planReleaseFloatingIP(ctx context.Context, args map[string]any) (*Plan, error) {
	// Both: the id was taken and the address dropped without a word —
	// `evo vpc fip-release <id> --ip-address X` released the id's address
	// (QA 20.10, QA-8). One of only spaces is USAGE too, as in vm_get
	// (break r4, R4-11): id=" " alone went on to the lookup.
	ref, key, err := oneOfArgs(args, fipRefNotBoth(), "id", "ip_address")
	if err != nil {
		return nil, err
	}
	var id, ip string
	switch key {
	case "id":
		id = ref
	case "ip_address":
		ip = ref
	default:
		return nil, usageErr("provide either 'id' or 'ip_address'", "укажите 'id' или 'ip_address'")
	}
	eng, err := s.authedEngine(ctx, nil)
	if err != nil {
		return nil, err
	}
	projectID := firstNonEmptyStr(callProject(ctx), stringArg(args, "project_id"), eng.Config.ProjectID)

	// Resolve to a concrete FIP (id, address, state), before the question:
	// one that is not there is already released (D26).
	var fipID, fipIP, state string
	onNAT := false
	if id != "" {
		f, e := eng.Cloud.GetFloatingIP(provision.WithExpectedProject(ctx, projectID), id)
		if e != nil {
			return answered(s.deleteFailed("release_floating_ip", id, fmt.Errorf(i18n.T("floating IP %q: %w", "адрес floating IP %q: %w"), id, e))), nil
		}
		if p := strings.TrimSpace(f.ProjectID); p != "" && projectID != "" && projectscope.Canonical(p) != projectscope.Canonical(projectID) {
			if s.projectBound {
				return nil, notInProject(kindFIP, id)
			}
			return nil, clierrors.New(clierrors.CodeAPIError,
				i18n.Tf("floating IP %q belongs to project %s, not %s; nothing was released",
					"адрес floating IP %q принадлежит проекту %s, а не %s; ничего не освобождено", id, quoteCloud(p), projectID),
				i18n.T("Check the active project and list_floating_ips before retrying.",
					"Проверьте активный проект и list_floating_ips перед повтором."))
		}
		fipID, fipIP, state, onNAT = id, f.IPAddress, f.EffectiveState(), f.OnNATGateway()
	} else {
		fips, e := eng.Cloud.ListFloatingIPs(ctx, projectID)
		if e != nil {
			return nil, e
		}
		for _, f := range fips {
			if f.IPAddress != ip {
				continue
			}
			if p := strings.TrimSpace(f.ProjectID); p != "" && projectID != "" && projectscope.Canonical(p) != projectscope.Canonical(projectID) {
				if s.projectBound {
					return nil, clierrors.New(clierrors.CodeAPIError,
						i18n.Tf("floating IP %q in the list does not belong to the allowed project; nothing was released",
							"адрес floating IP %q в списке не принадлежит разрешённому проекту; ничего не освобождено", ip),
						i18n.T("Check list_floating_ips before retrying.",
							"Проверьте list_floating_ips перед повтором."))
				}
				return nil, clierrors.New(clierrors.CodeAPIError,
					i18n.Tf("floating IP %q in the list belongs to project %s, not %s; nothing was released",
						"адрес floating IP %q в списке принадлежит проекту %s, а не %s; ничего не освобождено", ip, quoteCloud(p), projectID),
					i18n.T("Check the active project and list_floating_ips before retrying.",
						"Проверьте активный проект и list_floating_ips перед повтором."))
			}
			if f.ID == "" {
				return nil, clierrors.New(clierrors.CodeAPIError,
					i18n.Tf("floating IP %q in the list has no ID; nothing was released",
						"у floating IP %q в списке отсутствует ID; ничего не освобождено", ip),
					i18n.T("Check list_floating_ips before retrying.",
						"Проверьте list_floating_ips перед повтором."))
			}
			if fipID != "" && fipID != f.ID {
				return nil, clierrors.New(clierrors.CodeAPIError,
					i18n.Tf("multiple floating IPs share address %q; pass id explicitly",
						"несколько floating IP имеют адрес %q; укажите id явно", ip),
					i18n.T("Check list_floating_ips and select the target floating IP by its id.",
						"Проверьте list_floating_ips и выберите нужный floating IP по его id."))
			}
			fipID, fipIP, state, onNAT = f.ID, f.IPAddress, f.EffectiveState(), f.OnNATGateway()
		}
		if fipID == "" {
			return answered(s.deleteFailedAs("release_floating_ip", "ip_address", ip, clierrors.New(clierrors.CodeNotFound,
				i18n.Tf("no floating IP with address %q in this project", "в проекте нет floating IP с адресом %q", ip), ""))), nil
		}
	}

	recordResolvedTarget(ctx, "id", fipID)

	if ip != "" {
		if priorID, ok := s.priorDeleteTargetMismatch(ctx, eng, "release_floating_ip", projectID, ip, "id", fipID); ok {
			readCmd := "list_floating_ips"
			releaseCmd := "release_floating_ip"
			if callerOf(ctx) != nil {
				readCmd = cliCommand("list_floating_ips")
				releaseCmd = cliCommand("release_floating_ip")
			}
			msg := i18n.Tf(
				"floating IP %s now resolves to a different ID (%s) than the earlier pending release (%s); automatic repeat stopped, nothing was released",
				"floating IP %s теперь соответствует другому ID (%s), чем в предыдущем незавершённом освобождении (%s); автоматический повтор остановлен, ничего не освобождено",
				quoteCloud(fipIP), quoteCloud(fipID), quoteCloud(priorID),
			)
			hint := i18n.Tf(
				"Check %s to verify the current floating IP owner. To release the new resource explicitly, run %s with its explicit ID after asking the person.",
				"Проверьте %s, чтобы убедиться в текущем владельце адреса. Чтобы освободить новый ресурс явно, выполните %s с явным ID после подтверждения человека.",
				readCmd, releaseCmd,
			)
			fields := map[string]any{
				"status":      "refused",
				"message":     msg,
				"id":          fipID,
				"previous_id": priorID,
				"ip_address":  fipIP,
			}
			cloudText(fields, "id", "previous_id", "ip_address")
			return answered(errAnswer(clierrors.New(clierrors.CodeUsage, msg, hint), fields), true), nil
		}
	}

	state = strings.TrimSpace(state)
	if statusGone(state) {
		if id != "" {
			return answered(s.alreadyDeletedStatus("release_floating_ip", "", id, state)), nil
		}
		return answered(s.alreadyDeletedStatusWith("release_floating_ip", "ip_address", ip, state, map[string]any{"id": fipID})), nil
	}
	target := map[string]any{"id": fipID, "ip_address": fipIP, "status": state}
	if deleting := alreadyDeleting(firstNonEmptyStr(fipIP, fipID), state, target); deleting != nil {
		return deleting, nil
	}

	// A SNAT gateway's address goes with the gateway: the API refuses to
	// release it alone (422 floating_ip_address_is_used_by_nat_gateway).
	// A refusal is local, nothing was released: USAGE (exit 1) with the
	// reason; it had no reason and the CLI exited 5, API_ERROR (QA-6).
	// Both refusals come before the consent: the call cannot go through
	// whatever the person answers (A6, D31).
	if onNAT {
		msg := i18n.Tf("floating IP %s (%s) belongs to a SNAT gateway and is released with it (snat_delete) — whether to delete the gateway, ask the person; not released",
			"плавающий IP %s (%s) принадлежит SNAT-шлюзу и освобождается вместе с ним (evo snat delete <id>) — удалять ли шлюз, спросите человека; адрес не освобождён", quoteCloud(fipIP), quoteCloud(fipID))
		return answered(errAnswer(clierrors.New(clierrors.CodeUsage, msg,
			i18n.T("It goes with its SNAT gateway: whether to delete the gateway (snat_delete) — ask the person.", "Он освободится вместе с SNAT-шлюзом: удалять ли шлюз (evo snat delete <id>) — спросите человека.")),
			map[string]any{"status": "refused", "message": msg, "id": fipID, "ip_address": fipIP}), true), nil
	}

	// Safety: never release an IP that is attached to a VM.
	if strings.EqualFold(state, "in_use") {
		msg := i18n.Tf("floating IP %s (%s) is in use by a VM — detach it from the VM first; not released",
			"плавающий IP %s (%s) используется ВМ — сначала отвяжите его от ВМ; адрес не освобождён", fipIP, quoteCloud(fipID))
		return answered(errAnswer(clierrors.New(clierrors.CodeUsage, msg,
			i18n.T("Detach it from the VM, then release it.", "Отвяжите его от ВМ, затем освободите.")),
			map[string]any{"status": "refused", "message": msg, "id": fipID, "ip_address": fipIP}), true), nil
	}

	if refused := passingRefusal(fipIP, fipID, state, target); refused != nil {
		return refused, nil
	}
	preview := map[string]any{"message": i18n.Tf("release_floating_ip releases floating IP %s: the address leaves the project.",
		"release_floating_ip освободит floating IP %s: адрес уйдёт из проекта.", ref),
	}
	if warning, _ := engine.DeleteWayOut(state, fipID); warning != "" {
		preview["warning"] = warning
	}
	// The cloud gives no time a floating IP was made: a recorded one is
	// the folder's, as AdoptedVM takes a VM without a time (P3).
	preview["provenance"] = folderProvenance(eng.StateDir, engine.ProvenanceFloatingIP, fipID, time.Time{})
	return &Plan{Preview: preview, Execute: withWayOut(func(ctx context.Context) (string, bool) {
		if err := eng.Cloud.DeleteFloatingIP(ctx, fipID, projectID); err != nil {
			return s.deleteFailed("release_floating_ip", fipID, fmt.Errorf(i18n.T("release floating IP: %w", "освобождение floating IP: %w"), err))
		}
		return toJSON(map[string]any{
			"status":   "ok",
			"released": fipIP,
			"id":       fipID,
			"message":  i18n.Tf("floating IP %s released", "floating IP %s освобождён", fipIP),
		}), false
	}, state, state, fipID)}, nil
}

// folderProvenance is engine.ProvenanceOf by the state of the folder dir,
// as it reads: an unread state is said in the answer, not failed on.
func folderProvenance(dir, kind, id string, made time.Time) engine.Provenance {
	sf, err := state.Read(state.DefaultPath(dir))
	return engine.ProvenanceOf(kind, id, made, nil, sf, err)
}

// handleListFloatingIPs lists floating IPs (address, state, availability).
func (s *Registry) handleListFloatingIPs(ctx context.Context, args map[string]any) (string, bool) {
	eng, err := s.authedEngine(ctx, nil)
	if err != nil {
		return errResult(err), true
	}
	fips, err := eng.Cloud.ListFloatingIPs(ctx, eng.Config.ProjectID)
	if err != nil {
		return errResult(err), true
	}
	out := make([]map[string]any, 0, len(fips))
	for _, f := range fips {
		row := map[string]any{
			"id":          f.ID,
			"name":        f.Name,
			"ip_address":  f.IPAddress,
			"state":       f.EffectiveState(),
			"available":   f.Available(),
			"nat_gateway": f.OnNATGateway(),
		}
		// The zone only as the answer names it (D54, FB15-18): an address
		// binds to a VM of its own zone.
		if f.Zone != nil && f.Zone.Name != "" {
			row["zone"] = f.Zone.Name
		}
		out = append(out, row)
	}
	return toJSON(map[string]any{"floating_ips": out}), false
}

// planNetworkView is the network of deploy_plan's answer: the floating IP
// and, with ports, the ones it opens, the source and the zone's shared
// group they open in (P5).
func planNetworkView(plan *deployplan.Plan) map[string]any {
	view := map[string]any{"floating_ip": plan.Network.FloatingIP, "open_ports": plan.Ports}
	if len(plan.Ports) > 0 {
		view["ports_source"] = sgrules.Source(plan.PortsSource)
		view["security_group"] = firstNonEmptyStr(plan.Network.SecurityGroupName, plan.Network.SecurityGroupID)
		view["security_group_shared"] = true
	}
	return view
}

// appliedPlan is the refusal of a deploy_apply whose plan file is gone and
// whose VM the folder's state records: the record of the deployment names
// the plan that made it (D82). «Not found, it may have expired; run
// deploy_plan again» named the state wrongly and led the agent to plan a
// second VM (release plan 1.9, «Повтор у выпущенных инструментов», п. 3).
// The words follow what the record says («Риск», conclusion 131, К2): the
// plan was applied only when its VM came to run — the status the plan is
// deleted on as done; a VM in error has its plan deleted too, and is not
// «applied, nothing to apply» — it is a VM to decide about; any other
// status is a VM that was not finished. The error is of the kind of a plan
// that is not there — NOT_FOUND, the same exit code — with the words of
// what happened. nil when no record of the folder names the plan.
func (s *Registry) appliedPlan(stateDir, planID string, admits func(string) bool, callerEng *engine.Engine, cliFlag ...bool) error {
	cli := len(cliFlag) > 0 && cliFlag[0]
	sf, err := state.Read(state.DefaultPath(stateDir))
	if err != nil {
		return nil
	}
	if admits != nil {
		sf = sf.ProjectView(admits)
	}
	for i := range sf.Deployments {
		d := &sf.Deployments[i]
		if d.Source != state.SourceDeployApply || d.PlanID != planID {
			continue
		}
		// Only disclose access_file when the active principal and project match
		// the proven binding of this deployment record.
		var accessPath string
		if d.Status != "destroyed" {
			eng := callerEng
			if s.projectBound {
				eng, _ = s.engineForRecord(d.ProjectID)
			}
			if eng != nil {
				project := eng.Config.ProjectID
				if s.projectBound {
					project = projectscope.Canonical(project)
				}
				accessPath = config.VMAccessPath(d.VMAccessID(project, eng.Maker()))
			}
		}
		withAccess := func(ce *clierrors.CLIError) error {
			if accessPath != "" {
				ce.Details = map[string]any{"access_file": accessPath}
				return &accessFileError{err: ce, path: accessPath}
			}
			return ce
		}
		// The VM's id and name are the cloud's: quoted in evo's text.
		vm := quoteCloud(d.VMID)
		if d.VMName != "" {
			vm += " (" + quoteCloud(d.VMName) + ")"
		}
		switch d.Status {
		case "running":
			return withAccess(clierrors.New(clierrors.CodeNotFound,
				i18n.Tf("plan %q has been applied already: it made VM %s; there is nothing to apply",
					"план %q уже применён: он создал ВМ %s; применять нечего", planID, vm),
				appliedPlanRunningHint(d.VMID, cli)))
		case "destroyed":
			return clierrors.New(clierrors.CodeNotFound,
				i18n.Tf("plan %q has been applied already: it made VM %s, which has been destroyed since; there is nothing to apply",
					"план %q уже применён: он создал ВМ %s, с тех пор она удалена; применять нечего", planID, vm),
				i18n.T("The plan is done with. Whether to make another VM is the person's decision.", "План исчерпан. Создавать ли другую ВМ — решает человек."))
		case "error":
			return withAccess(clierrors.New(clierrors.CodeNotFound,
				i18n.Tf("plan %q is gone: the VM it made, %s, is in an error state and the plan went with it",
					"плана %q больше нет: ВМ, которую он создал, %s, в состоянии ошибки, и план снят вместе с ней", planID, vm),
				appliedPlanErrorHint(d.VMID, cli)))
		}
		return withAccess(clierrors.New(clierrors.CodeNotFound,
			i18n.Tf("plan %q is gone, and the VM it made, %s, was not finished (the record says %s)",
				"плана %q больше нет, а ВМ, которую он создал, %s, не доведена (в записи — %s)", planID, vm, quoteCloud(d.Status)),
			appliedPlanUnfinishedHint(d.VMID, cli)))
	}
	return nil
}

func deployApplyEarlySaveErr(vmID string, cause error, cliFlag ...bool) error {
	cli := len(cliFlag) > 0 && cliFlag[0]
	if isUUID(vmID) {
		if cli {
			return fmt.Errorf(i18n.T(
				"VM %s was created, but its recovery state could not be saved (%w); it is billed — re-run evo deploy apply with the same plan_id once the state is writable; check it with evo vm get %[3]s; whether to delete it instead (evo vm delete %[3]s or in the Cloud.ru console) — ask the person",
				"ВМ %s создана, но не удалось сохранить её состояние для восстановления (%w); она оплачивается — повторите evo deploy apply с тем же plan_id, когда каталог состояния станет доступен на запись; проверить: evo vm get %[3]s; удалять ли её (evo vm delete %[3]s или в консоли Cloud.ru) — спросите человека"),
				quoteCloud(vmID), cause, vmID)
		}
		return fmt.Errorf(i18n.T(
			"VM %s was created, but its recovery state could not be saved (%w); it is billed — call deploy_apply again with the same plan_id once the state is writable, whether to delete it instead (destroy vm_id %s, or the Cloud.ru console) — ask the person",
			"ВМ %s создана, но не удалось сохранить её состояние для восстановления (%w); она оплачивается — повторите evo deploy apply с тем же plan_id, когда каталог состояния станет доступен на запись; проверить: evo vm get %[3]s; удалять ли её (evo vm delete %[3]s или в консоли Cloud.ru) — спросите человека"),
			quoteCloud(vmID), cause, vmID)
	}
	if cli {
		return fmt.Errorf(i18n.T(
			"VM %s was created, but its recovery state could not be saved (%w); it is billed — re-run evo deploy apply with the same plan_id once the state is writable, or find it with evo vm list; whether to delete it instead (in the Cloud.ru console) — ask the person",
			"ВМ %s создана, но не удалось сохранить её состояние для восстановления (%w); она оплачивается — повторите evo deploy apply с тем же plan_id, когда каталог состояния станет доступен на запись, или найдите её через evo vm list; удалять ли её (в консоли Cloud.ru) — спросите человека"),
			quoteCloud(vmID), cause)
	}
	return fmt.Errorf(i18n.T(
		"VM %s was created, but its recovery state could not be saved (%w); it is billed — call deploy_apply again with the same plan_id once the state is writable, or find it with vm_list (evo vm list); whether to delete it instead (destroy, or the Cloud.ru console) — ask the person",
		"ВМ %s создана, но не удалось сохранить её состояние для восстановления (%w); она оплачивается — повторите evo deploy apply с тем же plan_id, когда каталог состояния станет доступен на запись, или найдите её через evo vm list; удалять ли её (в консоли Cloud.ru) — спросите человека"),
		quoteCloud(vmID), cause)
}

func deployApplyStateSaveErr(vmID string, cause error, cliFlag ...bool) error {
	cli := len(cliFlag) > 0 && cliFlag[0]
	if isUUID(vmID) {
		if cli {
			return fmt.Errorf(i18n.T(
				"VM %s was created, but the state file could not be saved (%w); it is running and billed — re-run evo deploy apply with the same plan_id once the state is writable; check it with evo vm get %[3]s; whether to delete it instead (evo vm delete %[3]s or in the Cloud.ru console) — ask the person",
				"ВМ %s создана, но не удалось сохранить файл состояния (%w); она работает и оплачивается — повторите evo deploy apply с тем же plan_id, когда каталог состояния станет доступен на запись; проверить: evo vm get %[3]s; удалять ли её (evo vm delete %[3]s или в консоли Cloud.ru) — спросите человека"),
				vmID, cause, vmID)
		}
		return fmt.Errorf(i18n.T(
			"VM %s was created, but the state file could not be saved (%w); it is running and billed — call deploy_apply again with the same plan_id once the state is writable, whether to delete it instead (destroy vm_id %s, or the Cloud.ru console) — ask the person",
			"ВМ %s создана, но не удалось сохранить файл состояния (%w); она работает и оплачивается — повторите evo deploy apply с тем же plan_id, когда каталог состояния станет доступен на запись; проверить: evo vm get %[3]s; удалять ли её (evo vm delete %[3]s или в консоли Cloud.ru) — спросите человека"),
			vmID, cause, vmID)
	}
	if cli {
		return fmt.Errorf(i18n.T(
			"VM %s was created, but the state file could not be saved (%w); it is running and billed — re-run evo deploy apply with the same plan_id once the state is writable, or find it with evo vm list; whether to delete it instead (in the Cloud.ru console) — ask the person",
			"ВМ %s создана, но не удалось сохранить файл состояния (%w); она работает и оплачивается — повторите evo deploy apply с тем же plan_id, когда каталог состояния станет доступен на запись, или найдите её через evo vm list; удалять ли её (в консоли Cloud.ru) — спросите человека"),
			quoteCloud(vmID), cause)
	}
	return fmt.Errorf(i18n.T(
		"VM %s was created, but the state file could not be saved (%w); it is running and billed — call deploy_apply again with the same plan_id once the state is writable, or find it with vm_list (evo vm list); whether to delete it instead (destroy, or the Cloud.ru console) — ask the person",
		"ВМ %s создана, но не удалось сохранить файл состояния (%w); она работает и оплачивается — повторите evo deploy apply с тем же plan_id, когда каталог состояния станет доступен на запись, или найдите её через evo vm list; удалять ли её (в консоли Cloud.ru) — спросите человека"),
		quoteCloud(vmID), cause)
}

func deployApplyCreatingNext(planID, vmID string, cliFlag ...bool) string {
	cli := len(cliFlag) > 0 && cliFlag[0]
	if isUUID(vmID) {
		if cli {
			return i18n.Tf(
				"The VM is still being created. Re-run evo deploy apply %s with --vm-id %[2]s: it adopts this VM (no second one), waits and finishes it (public IP, SSH, ports); if the VM is gone by then, it refuses and creates nothing. Check its state with evo vm get %[2]s.",
				"ВМ ещё создаётся. Повторите evo deploy apply %s с --vm-id %[2]s: команда продолжит эту ВМ (вторую не создаст), дождётся её и доделает (публичный IP, SSH, порты); если ВМ к тому времени исчезнет — откажет и ничего не создаст. Состояние показывает evo vm get %[2]s.",
				planID, vmID)
		}
		return i18n.Tf(
			"The VM is still being created. Call deploy_apply again with next_args (plan_id %s, confirmed=true, vm_id): it adopts this VM (no second one), waits and finishes it (public IP, SSH, ports); if the VM is gone by then, it refuses and creates nothing. vm_get vm_id=%s shows its state.",
			"ВМ ещё создаётся. Повторите evo deploy apply %s с --vm-id %[2]s: команда продолжит эту ВМ (вторую не создаст), дождётся её и доделает (публичный IP, SSH, порты); если ВМ к тому времени исчезнет — откажет и ничего не создаст. Состояние показывает evo vm get %[2]s.",
			planID, vmID)
	}
	if cli {
		return i18n.Tf(
			"The VM %s is still being created, but its ID is not a valid UUID, so automatic continuation with carried consent is unavailable. Check the VM list in this project with evo vm list and ask the person before creating or deleting a VM.",
			"ВМ %s ещё создаётся, но её ID не имеет формата UUID, поэтому продолжение с перенесённым согласием недоступно. Сверьте список ВМ в текущем проекте командой evo vm list и спросите человека перед созданием или удалением ВМ.",
			quoteCloud(vmID))
	}
	return i18n.Tf(
		"The VM %s is still being created, but its ID is not a valid UUID, so automatic continuation with carried consent is unavailable. Check the VM list in this project with vm_list (or evo vm list) and ask the person before creating or deleting a VM.",
		"ВМ %s ещё создаётся, но её ID не имеет формата UUID, поэтому продолжение с перенесённым согласием недоступно. Сверьте список ВМ в текущем проекте командой evo vm list и спросите человека перед созданием или удалением ВМ.",
		quoteCloud(vmID))
}

func deployApplyErrorHint(vmID string, cliFlag ...bool) string {
	cli := len(cliFlag) > 0 && cliFlag[0]
	if isUUID(vmID) {
		if cli {
			return i18n.Tf(
				"Check it with evo vm get %[1]s; whether to delete it (evo vm delete %[1]s) — ask the person; then run evo deploy plan again (in another zone if it repeats).",
				"Проверьте её командой evo vm get %[1]s; удалять ли её (evo vm delete %[1]s) — спросите человека; затем снова выполните evo deploy plan (при повторе — в другой зоне).",
				vmID)
		}
		return i18n.Tf(
			"Whether to delete it (destroy vm_id %s) — ask the person; then run deploy_plan again (in another zone if it repeats).",
			"Проверьте её командой evo vm get %[1]s; удалять ли её (evo vm delete %[1]s) — спросите человека; затем снова выполните evo deploy plan (при повторе — в другой зоне).",
			vmID)
	}
	if cli {
		return i18n.Tf(
			"Find VM %s with evo vm list; whether to delete it — ask the person; then run evo deploy plan again (in another zone if it repeats).",
			"Найдите ВМ %s через evo vm list; удалять ли её — спросите человека; затем снова выполните evo deploy plan (при повторе — в другой зоне).",
			quoteCloud(vmID))
	}
	return i18n.Tf(
		"Find VM %s with vm_list (or evo vm list); whether to delete it (destroy) — ask the person; then run deploy_plan again (in another zone if it repeats).",
		"Найдите ВМ %s через evo vm list; удалять ли её — спросите человека; затем снова выполните evo deploy plan (при повторе — в другой зоне).",
		quoteCloud(vmID))
}

func deployApplyTimeoutHint(planID, vmID string, cliFlag ...bool) string {
	cli := len(cliFlag) > 0 && cliFlag[0]
	if isUUID(vmID) {
		if cli {
			return i18n.Tf(
				"Re-run evo deploy apply %s in a few minutes: it adopts the VM and finishes it (IP, SSH, ports); it is billed meanwhile; check it with evo vm get %[2]s; whether to delete it instead (evo vm delete %[2]s) — ask the person.",
				"Повторите evo deploy apply %s через несколько минут: команда подхватит ВМ и завершит настройку (IP, SSH, порты); пока она оплачивается; проверить: evo vm get %[2]s; удалять ли её (evo vm delete %[2]s) — спросите человека.",
				planID, vmID)
		}
		return i18n.Tf(
			"Call deploy_apply again with the same plan_id %s in a few minutes: it adopts the VM and finishes it (IP, SSH, ports); it is billed meanwhile; whether to delete it instead (destroy vm_id %s) — ask the person.",
			"Повторите evo deploy apply %s через несколько минут: команда подхватит ВМ и завершит настройку (IP, SSH, порты); пока она оплачивается; проверить: evo vm get %[2]s; удалять ли её (evo vm delete %[2]s) — спросите человека.",
			planID, vmID)
	}
	if cli {
		return i18n.Tf(
			"VM %s is billed, but its ID is not a valid UUID, so automatic continuation is unavailable. Check the VM list in this project with evo vm list and ask the person before creating or deleting a VM.",
			"ВМ %s оплачивается, но её ID не имеет формата UUID, поэтому автоматическое продолжение недоступно. Сверьте список ВМ в текущем проекте командой evo vm list и спросите человека перед созданием или удалением ВМ.",
			quoteCloud(vmID))
	}
	return i18n.Tf(
		"VM %s is billed, but its ID is not a valid UUID, so automatic continuation is unavailable. Check the VM list in this project with vm_list (or evo vm list) and ask the person before creating or deleting a VM.",
		"ВМ %s оплачивается, но её ID не имеет формата UUID, поэтому автоматическое продолжение недоступно. Сверьте список ВМ в текущем проекте командой evo vm list и спросите человека перед созданием или удалением ВМ.",
		quoteCloud(vmID))
}

func deployApplyStoppedHint(planID, vmID string, cliFlag ...bool) string {
	cli := len(cliFlag) > 0 && cliFlag[0]
	if isUUID(vmID) {
		if cli {
			return i18n.Tf(
				"Ask the user to start it in the Cloud.ru console, then re-run evo deploy apply %s; check it with evo vm get %[2]s; whether to delete it instead (evo vm delete %[2]s) — ask the person. Retrying before it runs answers the same.",
				"Попросите человека запустить ВМ в консоли Cloud.ru, затем повторите evo deploy apply %s; проверить: evo vm get %[2]s; удалять ли её (evo vm delete %[2]s) — спросите человека. Повтор до запуска вернёт тот же ответ.",
				planID, vmID)
		}
		return i18n.Tf(
			"Ask the user to start it in the Cloud.ru console, then call deploy_apply again with the same plan_id %s; whether to delete it instead (destroy vm_id %s) — ask the person. Retrying before it runs answers the same.",
			"Попросите человека запустить ВМ в консоли Cloud.ru, затем повторите evo deploy apply %s; проверить: evo vm get %[2]s; удалять ли её (evo vm delete %[2]s) — спросите человека. Повтор до запуска вернёт тот же ответ.",
			planID, vmID)
	}
	if cli {
		return i18n.Tf(
			"VM %s is stopped, but its ID is not a valid UUID, so automatic continuation is unavailable. Check the VM list in this project with evo vm list and ask the person whether to start or delete it in the Cloud.ru console.",
			"ВМ %s остановлена, но её ID не имеет формата UUID, поэтому автоматическое продолжение недоступно. Сверьте список ВМ в текущем проекте командой evo vm list и спросите человека, запускать ли её или удалять в консоли Cloud.ru.",
			quoteCloud(vmID))
	}
	return i18n.Tf(
		"VM %s is stopped, but its ID is not a valid UUID, so automatic continuation is unavailable. Check the VM list in this project with vm_list (or evo vm list) and ask the person whether to start or delete it in the Cloud.ru console.",
		"ВМ %s остановлена, но её ID не имеет формата UUID, поэтому автоматическое продолжение недоступно. Сверьте список ВМ в текущем проекте командой evo vm list и спросите человека, запускать ли её или удалять в консоли Cloud.ru.",
		quoteCloud(vmID))
}

func appliedPlanRunningHint(vmID string, cliFlag ...bool) string {
	cli := len(cliFlag) > 0 && cliFlag[0]
	if isUUID(vmID) {
		if cli {
			return i18n.Tf("evo status and evo vm get %s show the VM.", "ВМ показывают evo status и evo vm get %s.", vmID)
		}
		return i18n.T("status and vm_get show the VM.", fmt.Sprintf("ВМ показывают evo status и evo vm get %s.", vmID))
	}
	if cli {
		return i18n.T("evo status and evo vm list show the VM.", "ВМ показывают evo status и evo vm list.")
	}
	return i18n.T("status and vm_get show the VM.", "ВМ показывают evo status и evo vm list.")
}

func appliedPlanErrorHint(vmID string, cliFlag ...bool) string {
	cli := len(cliFlag) > 0 && cliFlag[0]
	if isUUID(vmID) {
		if cli {
			return i18n.Tf(
				"The VM may still be there and billed. Check it with evo vm get %[1]s; whether to delete it (evo vm delete %[1]s) — ask the person; a new VM is a new evo deploy plan.",
				"ВМ, возможно, осталась и оплачивается. Проверить: evo vm get %[1]s; удалять ли её (evo vm delete %[1]s) — спросите человека; новая ВМ — новый evo deploy plan.",
				vmID)
		}
		return i18n.Tf(
			"The VM may still be there and billed. Whether to delete it (destroy vm_id %s) — ask the person; a new VM is a new deploy_plan.",
			"ВМ, возможно, осталась и оплачивается. Проверить: evo vm get %[1]s; удалять ли её (evo vm delete %[1]s) — спросите человека; новая ВМ — новый evo deploy plan.",
			vmID)
	}
	if cli {
		return i18n.Tf(
			"The VM %s may still be there and billed. Find it with evo vm list; whether to delete it — ask the person; a new VM is a new evo deploy plan.",
			"ВМ %s, возможно, осталась и оплачивается. Найти: evo vm list; удалять ли её — спросите человека; новая ВМ — новый evo deploy plan.",
			quoteCloud(vmID))
	}
	return i18n.Tf(
		"The VM %s may still be there and billed. Find it with vm_list (or evo vm list); whether to delete it (destroy) — ask the person; a new VM is a new deploy_plan.",
		"ВМ %s, возможно, осталась и оплачивается. Найти: evo vm list; удалять ли её — спросите человека; новая ВМ — новый evo deploy plan.",
		quoteCloud(vmID))
}

func appliedPlanUnfinishedHint(vmID string, cliFlag ...bool) string {
	cli := len(cliFlag) > 0 && cliFlag[0]
	if isUUID(vmID) {
		if cli {
			return i18n.Tf(
				"evo status and evo vm get %[1]s show the VM. It may still be there and billed: whether to delete it (evo vm delete %[1]s) — ask the person.",
				"ВМ показывают evo status и evo vm get %[1]s. Она, возможно, ещё есть и оплачивается: удалять ли её (evo vm delete %[1]s) — спросите человека.",
				vmID)
		}
		return i18n.Tf(
			"status and vm_get show the VM. It may still be there and billed: whether to delete it (destroy vm_id %s) — ask the person.",
			"ВМ показывают evo status и evo vm get %[1]s. Она, возможно, ещё есть и оплачивается: удалять ли её (evo vm delete %[1]s) — спросите человека.",
			vmID)
	}
	if cli {
		return i18n.Tf(
			"evo status and evo vm list show VM %s. It may still be there and billed: whether to delete it — ask the person.",
			"ВМ %s показывают evo status и evo vm list. Она, возможно, ещё есть и оплачивается: удалять ли её — спросите человека.",
			quoteCloud(vmID))
	}
	return i18n.Tf(
		"status and vm_list (or evo vm list) show VM %s. It may still be there and billed: whether to delete it (destroy) — ask the person.",
		"ВМ %s показывают evo status и evo vm list. Она, возможно, ещё есть и оплачивается: удалять ли её — спросите человека.",
		quoteCloud(vmID))
}
