// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"sort"
	"strings"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

// vmTarget is the target of a call that names a VM by vm_id or by name
// (changeRule.target): the VM's id, read as the plan of a power tool
// reads it — an id as it is, a name through the one point names are
// resolved at (resolveVMFor). The record names no name: the call makes
// nothing.
func vmTarget(tool string) func(ctx context.Context, r *Registry, args map[string]any) (name, target string, err error) {
	return func(ctx context.Context, r *Registry, args map[string]any) (string, string, error) {
		ref, _, err := oneOfArgs(args, vmRefNotBoth(), "vm_id", "name")
		if err != nil || ref == "" {
			// The plan of the tool refuses these arguments in its own words.
			return "", "", nil
		}
		if looksUUID(ref) {
			return "", "vm_id=" + ref, nil
		}
		eng, err := r.authedEngine(ctx, nil)
		if err != nil {
			return "", "", err
		}
		vm, err := r.resolveVMFor(ctx, tool, ref, eng.Config.ProjectID)
		if err != nil {
			return "", "", err
		}
		_, target := r.intentResource(tool, map[string]any{"vm_id": vm.ID})
		return "", target, nil
	}
}

// vmSettled is what the state of the VM a call of the power tool names
// says of a cut call of it (changeRule.settledBy): where the action leads —
// made; in a transition — goes on; where it started, in an error, being
// deleted — asked about. A VM that cannot be read is asked about too.
func vmSettled(tool string) func(ctx context.Context, r *Registry, args map[string]any) (outcome, error) {
	act, resolve := vmPowerActions[tool], vmTarget(tool)
	return func(ctx context.Context, r *Registry, args map[string]any) (outcome, error) {
		_, target, err := resolve(ctx, r, args)
		_, id, found := strings.Cut(target, "=")
		if err != nil || !found {
			return outcomeAsk, err
		}
		eng, err := r.authedEngine(ctx, nil)
		if err != nil {
			return outcomeAsk, err
		}
		vm, err := vmDetailForChange(ctx, eng, id)
		switch {
		case err != nil:
			return outcomeAsk, err
		case vm.State == act.to:
			return outcomeMade, nil
		case vmSettling[vm.State]:
			return outcomeGoesOn, nil
		}
		return outcomeAsk, nil
	}
}

// groupTarget is the target of a call that names a security group in arg
// by its id or its name (changeRule.target): the group's id, read as the
// plan of the tool reads it (securityGroupFor), so a cut call is found
// however the repeat spells the group (release plan 1.9, #1608). Nothing
// is read for a call its arguments refuse (valid): it is left as it spells
// the group, and the plan refuses it in its own words and order, before
// anything is sent. A name that is no group, or two, refuses the call
// here with the error the plan would give, as vmTarget does: no record is
// opened for it, so a refusal that sent nothing does not settle the record
// of a cut call of the same arguments (R-101; «Риск · 1.9 (2)», check of
// #1726).
func groupTarget(tool, arg string, valid func(args map[string]any) error) func(ctx context.Context, r *Registry, args map[string]any) (name, target string, err error) {
	return func(ctx context.Context, r *Registry, args map[string]any) (string, string, error) {
		ref := stringArg(args, arg)
		if ref == "" {
			return "", "", nil
		}
		if valid(args) != nil {
			return "", arg + "=" + ref, nil
		}
		eng, err := r.authedEngine(ctx, nil)
		if err != nil {
			return "", "", err
		}
		group, err := securityGroupFor(ctx, eng, ref)
		if err != nil {
			return "", "", err
		}
		_, target := r.intentResource(tool, map[string]any{arg: group.ID})
		return "", target, nil
	}
}

// securityGroupFor is securityGroupByRef once a call: the layer of intents
// resolves the group a call names before the plan of the tool does
// (changeRule.target).
func securityGroupFor(ctx context.Context, eng *engine.Engine, ref string) (*provision.SecurityGroup, error) {
	return onceACall(ctx, "sg\x00"+ref+"\x00"+eng.Config.ProjectID, func() (*provision.SecurityGroup, error) {
		return securityGroupByRef(ctx, eng, ref)
	})
}

// partiesOf are the parties of a call of tool (idArg.party) its handler
// has resolved: each argument the call gives, as «argument=id», resolved
// by the resolver of the handler without a read (resolvedOnly) — the
// mark of the first write names what that write goes to, and asks the
// cloud nothing the handler did not. An argument the handler has not
// resolved is no party.
func (r *Registry) partiesOf(ctx context.Context, tool string, args map[string]any) []string {
	var out []string
	ctx = resolvedOnly(ctx)
	for _, a := range r.declOf(tool).IDArgs {
		ref := stringArg(args, a.name)
		if a.party == nil || ref == "" {
			continue
		}
		if id, err := a.party(ctx, r, ref); err == nil && id != "" {
			out = append(out, a.name+"="+id)
		}
	}
	sort.Strings(out)
	return out
}

// partyVM is the VM a call names by name or id (idArg.party), as the one
// point a reference to a VM is resolved at (resolveVM) resolved it.
func partyVM(ctx context.Context, r *Registry, ref string) (string, error) {
	eng, err := r.localEngine(ctx, nil)
	if err != nil {
		return "", err
	}
	vm, err := r.resolveVM(ctx, ref, eng.Config.ProjectID)
	if err != nil {
		return "", err
	}
	return vm.ID, nil
}

// partyGroup is the security group a call names by name or id
// (idArg.party), as securityGroupFor resolved it.
func partyGroup(ctx context.Context, r *Registry, ref string) (string, error) {
	eng, err := r.localEngine(ctx, nil)
	if err != nil {
		return "", err
	}
	group, err := securityGroupFor(ctx, eng, ref)
	if err != nil {
		return "", err
	}
	return group.ID, nil
}

// partyFloatingIP is the floating IP a call names by address or id
// (idArg.party), as floatingIPFor resolved it.
func partyFloatingIP(ctx context.Context, r *Registry, ref string) (string, error) {
	eng, err := r.localEngine(ctx, nil)
	if err != nil {
		return "", err
	}
	fip, err := floatingIPFor(ctx, eng, ref)
	if err != nil {
		return "", err
	}
	return fip.ID, nil
}

// Offline review has no module catalog. Require the recorded target and
// project to agree with the arguments saved before the write. Eligible
// independently checks the profile owner and the receipt lifecycle.
func validExternalReview(in intent.Intent, project string) bool {
	if in.TokenSource != "profile" || in.Module == "" || in.Version == "" || in.Operation != in.Tool ||
		!projectscope.IsNonZeroUUID(in.ProjectID) || !projectscope.SameExactID(in.ProjectID, project) {
		return false
	}
	var args map[string]any
	if CheckExternalJSON(in.ExternalCanon) != nil || json.Unmarshal(in.ExternalCanon, &args) != nil ||
		args["project_id"] != in.ProjectID {
		return false
	}
	group, _, _ := strings.Cut(in.Tool, "_")
	arg, id, ok := strings.Cut(in.Target, "=")
	if d, known := decls[in.Tool]; known {
		op := d.Op
		if !d.Embedded || op == nil || op.Kind != "mutation" || op.Module != in.Module || op.Version != in.Version {
			return false
		}
		if op.MutationKind == "create" {
			// A create has no object ID before the send. Its name is stored
			// separately. The only other evidence is the admitted project
			// and, if repeated in the proof, the exact same name.
			_, invalid := provision.NameDefect(in.Name, maxPlainNameLen)
			return op.TargetArg == "" && in.Target == "" && in.TargetID == "" && !invalid &&
				(len(args) == 1 || len(args) == 2 && args["name"] == in.Name)
		}
		if op.TargetArg != arg || !projectscope.IsNonZeroUUID(id) {
			return false
		}
	} else if !validOfflineExternalTool(group, in.Tool) {
		return false
	}
	if in.Name != "" || !ok || arg == "project_id" || !historyIdent.MatchString(arg) ||
		in.TargetID != canonicalExternalTarget(id) {
		return false
	}
	// External IDs can be namespaced. Validate each component without
	// cleaning or rewriting the provider's opaque identifier.
	for part := range strings.SplitSeq(id, "/") {
		if _, valid := projectscope.ValidStrictResourceID(part); !valid || part == "." || part == ".." {
			return false
		}
	}
	return args[arg] == id
}

// CheckManualIntentScope uses the project and repeat rules of the exact tool.
// In particular, a manual review cannot change the evidence for a network retry
// or accept a receipt whose target form does not match the tool's rules.
func CheckManualIntentScope(in intent.Intent, cfg config.Config) error {
	if everySendIsAChange[in.Tool].observe != nil {
		return errors.New(i18n.T("This receipt protects a network create from being repeated. Verify its target with the original key.", "Эта квитанция защищает от повторного создания сетевого ресурса. Проверьте цель исходным ключом."))
	}
	d, ok := decls[in.Tool]
	if in.External {
		if validExternalReview(in, cfg.ProjectID) {
			return nil
		}
		return errors.New(i18n.T("Cannot verify the project and target of the external operation.", "Не удалось подтвердить проект и цель внешней операции."))
	}
	if d.Embedded {
		return errors.New(i18n.T("Missing module receipt.", "Нет квитанции модуля."))
	}
	// VM deletion can retain an address after the call has ended. Its
	// receipt carries the exact project, VM and retained addresses. Never
	// suppress an ongoing operation or a still unidentified address.
	if ok && d.Delete.arg == continuedVMArg && in.FloatingIPRetained && in.Ended && !in.Held &&
		in.Sent && in.Counts && !in.RetainedFloatingIPUnknown && len(in.RetainedFloatingIPIDs) != 0 &&
		projectscope.IsNonZeroUUID(in.ProjectID) && projectscope.SameExactID(in.ProjectID, cfg.ProjectID) &&
		validManualIntentTarget(in) && projectscope.IsNonZeroUUID(strings.TrimPrefix(in.Target, d.Delete.arg+"=")) {
		valid := true
		for _, id := range in.RetainedFloatingIPIDs {
			if !projectscope.IsNonZeroUUID(id) {
				valid = false
				break
			}
		}
		if valid {
			return nil
		}
	}
	eng := &engine.Engine{Config: cfg}
	if !ok || !d.Project || cfg.ProjectID == "" || len(targetArgs(in.Tool)) != 0 || projectOfCall(eng, in, nil) != cfg.ProjectID || !validManualIntentTarget(in) {
		return errors.New(i18n.T("Cannot establish the project's scope and exact target of this operation.", "Не удалось установить область проекта и точную цель этой операции."))
	}
	return nil
}

func validManualIntentTarget(in intent.Intent) bool {
	args := spelledArgs(in)
	var wantName, wantTarget string
	if rule := everySendIsAChange[in.Tool]; rule.target != nil {
		var err error
		wantName, wantTarget, err = rule.target(nil, nil, args)
		if err != nil {
			return false
		}
	} else {
		wantName, wantTarget = decls[in.Tool].intentResource(args)
	}
	if wantName != in.Name || wantTarget != in.Target {
		return false
	}
	hasName := strings.TrimSpace(in.Name) != ""
	hasTarget := false
	if in.Target != "" {
		arg, val, ok := strings.Cut(in.Target, "=")
		if !ok || arg == "" || strings.TrimSpace(val) == "" {
			return false
		}
		hasTarget = true
	}
	if _, ok := createNameOf(in.Tool); ok {
		if !hasName {
			return false
		}
		for _, set := range decls[in.Tool].RequiredOneOf {
			if !requiredOneOfInIntent(in.Tool, set) {
				continue
			}
			matched := false
			for _, arg := range set {
				if strings.TrimSpace(stringArg(args, arg)) != "" {
					matched = true
					break
				}
			}
			if !matched {
				return false
			}
		}
		return true
	}
	if del, ok := deleteOf(in.Tool); ok {
		for _, a := range decls[in.Tool].IDArgs {
			if a.name == del.arg && a.why != whyProjectArg {
				arg, _, _ := strings.Cut(in.Target, "=")
				return !hasName && hasTarget && arg == del.arg
			}
		}
		return del.arg == "name" && hasName && !hasTarget
	}
	if everySendIsAChange[in.Tool].target != nil {
		return hasName || hasTarget
	}
	cli := decls[in.Tool].CLI
	return hasName && !hasTarget && len(cli.Args) == 1 && cli.Args[0] == "name" && (cli.Verb == "start" || cli.Verb == "stop")
}

// requiredOneOfInIntent reports whether every argument of a RequiredOneOf set
// is recorded in an intent record as a single string ID target (excluding
// project_id and multi-value slice arguments), so manual scope checks can
// enforce the tool's declared source requirement before prompting.
func requiredOneOfInIntent(tool string, set []string) bool {
	if len(set) == 0 {
		return false
	}
	idArgs := map[string]bool{}
	for _, a := range decls[tool].IDArgs {
		if a.why != whyProjectArg && a.ids == nil {
			idArgs[a.name] = true
		}
	}
	for _, arg := range set {
		if !idArgs[arg] {
			return false
		}
	}
	return true
}

// manualReviewClosed affects diagnostic output only. A failed read always
// leaves the receipt visible. Cloud operations and history use the original.
func manualReviewClosed(root string, in intent.Intent, eng *engine.Engine) bool {
	if eng == nil || !intent.HasManualDecisions() || CheckManualIntentScope(in, eng.Config) != nil {
		return false
	}
	owner := intent.ManualOwnerFromConfig(eng.Config)
	if owner.Key == nil {
		return false
	}
	snap, err := intent.PreviewManual(root, in.ID, eng.Config.Profile)
	if err != nil {
		return false
	}
	defer snap.Close()
	if snap.Record.Tool != in.Tool || CheckManualIntentScope(snap.Record, eng.Config) != nil ||
		!sameReceiptDirectory(in.Dir, snap.Record.Dir) || snap.Eligible(owner, eng.Config.ProjectID) != nil {
		return false
	}
	closed, err := snap.Marked()
	return err == nil && closed
}

// manualClosedSummary reports only the count of receipts dismissed via local
// manual review, without revealing receipt IDs, resource names, or targets.
func manualClosedSummary(n int, retained bool) string {
	summary := i18n.Tf("closed manually: %d (cloud outcome unknown)",
		"закрыто вручную: %d (облачный исход неизвестен)", n)
	if retained {
		summary += i18n.T(". A retained floating IP may still be billed.", ". Сохранённый плавающий IP может по-прежнему тарифицироваться.")
	}
	return summary
}

func sameReceiptDirectory(a, b string) bool {
	x, err := os.Stat(a)
	if err != nil {
		return false
	}
	y, err := os.Stat(b)
	return err == nil && os.SameFile(x, y)
}

// DestroyReviewHint gives the CLI a command only for a receipt that would
// pass the manual review checks with this owner and in this directory.
func DestroyReviewHint(root string, eng *engine.Engine, in intent.Intent) string {
	if eng == nil || decls[in.Tool].Delete.arg != continuedVMArg || !projectscope.SameExactID(in.ProjectID, eng.Config.ProjectID) ||
		!in.SameMaker(eng.Maker(), makerFingerprint(eng)) || !sameReceiptDirectory(in.Dir, intent.Dir(root)) {
		return ""
	}
	if in.Held {
		return i18n.Tf("The destroy operation is still pending. Check 'evo vpc fips' and resume 'evo destroy' in the original directory. %q cannot close a running operation.",
			"Операция с ВМ ещё выполняется. Проверьте «evo vpc fips» и продолжите «evo destroy» в исходном каталоге. Команда %q не закрывает выполняющуюся операцию.", manualReviewCommand("<id>"))
	}
	cfg := eng.Config
	if !in.FloatingIPRetained || CheckManualIntentScope(in, cfg) != nil {
		return ""
	}
	s, err := intent.PreviewManual(root, in.ID, cfg.Profile)
	if err != nil {
		return ""
	}
	defer s.Close()
	if s.Record.Tool != in.Tool || CheckManualIntentScope(s.Record, cfg) != nil ||
		!sameReceiptDirectory(in.Dir, s.Record.Dir) || s.Eligible(intent.ManualOwnerFromConfig(cfg), cfg.ProjectID) != nil {
		return ""
	}
	if marked, err := s.Marked(); err != nil || marked {
		return ""
	}
	// The receipt ID validated by PreviewManual is local hexadecimal text.
	command := manualReviewCommand(s.Record.ID)
	return i18n.Tf("Check the retained floating IP with 'evo vpc fips'. After verification, %q closes only the local review of destroy. The address may still be billed.",
		"Проверьте сохранённый плавающий IP через «evo vpc fips». После проверки команда %q закроет только локальную квитанцию операции destroy. Адрес может по-прежнему тарифицироваться.", command)
}

func manualReviewCommand(id string) string { return "evo intent close " + id }
