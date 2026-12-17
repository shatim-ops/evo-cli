// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	stderrors "errors"
	"fmt"
	"maps"
	"reflect"
	"slices"

	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/floatingip"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// isAdoptableCreatingRecord reports whether deployment record d belongs to a
// creating provision VM that this call (project, owner, region, and optional
// name) is allowed to adopt and continue. Shared by creatingVM and
// defaultProvisionVMName so unnamed provision skips names held by creating VMs
// in other zones, projects, or profiles.
func isAdoptableCreatingRecord(ctx context.Context, eng *engine.Engine, d *state.DeploymentRecord, name string) bool {
	if d == nil || d.Source != state.SourceProvision || d.Status != "creating" {
		return false
	}
	if !sameCallProject(ctx, d.ProjectID, eng.Config.ProjectID) {
		return false
	}
	if same, known := d.CreatedBy.MatchRuleOwner(eng.Maker()); known && !same {
		return false
	}
	if d.Region != eng.Config.Region {
		return false
	}
	return name == "" || d.VMName == name
}

// creatingVM is the VM an earlier provision of name left creating in this
// folder — cut by the budget of its MCP call or by wait=false (D69) — with
// its record: the repeat of the call adopts it and finishes it instead of
// creating a second VM. The record is the evidence the VM is this folder's
// own: a VM of the name the state does not hold is not adopted (D73). A
// record whose VM the cloud no longer has is dropped only when drop is set
// and continuedID is empty. A targeted 404 never drops the local record.
// Both an explicit vm_id and a receipt bind the caller to the recorded VM.
// Neither lets the caller create another VM if the original vanishes.
func creatingVM(ctx context.Context, eng *engine.Engine, name, continuedID string, drop bool) (*state.DeploymentRecord, *provision.VM, error) {
	cli := callerOf(ctx) != nil
	// reviewProvisionRetry only binds a receipt when the caller supplied no
	// vm_id. Such a record may hold an opaque cloud ID, not a continuation UUID.
	fromReceipt := continuedID != "" && continuedID == provisionAdoptIDOf(ctx)
	if continuedID != "" && !isUUID(continuedID) {
		if _, valid := projectscope.ValidStrictResourceID(continuedID); !fromReceipt || !valid {
			return nil, nil, continuedVMInvalidIDError(continuedID, cli)
		}
	}
	if name == "" && continuedID == "" {
		return nil, nil, nil
	}
	path := state.DefaultPath(eng.StateDir)
	sf, err := state.Read(path)
	if err != nil {
		if continuedID != "" {
			return nil, nil, continuedVMStateReadError(ctx, continuedID, err)
		}
		return nil, nil, nil
	}
	var rec *state.DeploymentRecord
	for _, d := range sf.ActiveDeployments() {
		matchName := name
		if fromReceipt && d.VMName == "" {
			matchName = ""
		}
		if isAdoptableCreatingRecord(ctx, eng, d, matchName) && (continuedID == "" || sameResourceID(d.VMID, continuedID)) {
			rec = d
		}
	}
	if continuedID != "" && !fromReceipt {
		// Always verify the exact continued UUID against the cloud first so a
		// deleted VM reports the standard VM-gone refusal (and never falls
		// through to creating a second VM or dropping the record silently).
		vm, err := eng.Cloud.GetVM(ctx, continuedID)
		var ce *clierrors.CLIError
		switch {
		case stderrors.As(err, &ce) && ce.Code == clierrors.CodeVMNotFound:
			return nil, nil, continuedVMGoneError("provision", continuedID, cli)
		case err != nil:
			return nil, nil, provisionVMReadError(continuedID, err)
		case vm == nil || !sameResourceID(vm.ID, continuedID):
			return nil, nil, clierrors.New(clierrors.CodeAPIError, i18n.T("the VM response does not match the recorded ID",
				"ID в ответе облака не совпадает с сохранённым ID ВМ"), "")
		case name != "" && vm.Name != "" && vm.Name != name:
			return nil, nil, continuedVMNameMismatchError("provision", continuedID, vm.Name, name, cli)
		case rec == nil:
			return nil, nil, continuedVMRecordMissingError(continuedID, cli)
		}
		return rec, vm, nil
	}
	if rec == nil {
		return nil, nil, nil
	}
	vm, err := eng.Cloud.GetVM(ctx, rec.VMID)
	var ce *clierrors.CLIError
	switch {
	case stderrors.As(err, &ce) && ce.Code == clierrors.CodeVMNotFound:
		// A receipt-bound repeat lets the planner report a taken name before
		// refusing the missing VM. Keep its record even on a transient 404.
		if drop && continuedID == "" {
			err := state.Update(path, stateLockWait, func(sf *state.File) error {
				if callProject(ctx) == "" {
					sf.RemoveDeployment(rec.ID)
					return nil
				}
				i := slices.IndexFunc(sf.Deployments, func(d state.DeploymentRecord) bool {
					return reflect.DeepEqual(d, *rec)
				})
				if i < 0 {
					return stderrors.New(i18n.T("deployment changed during lookup", "развёртывание изменилось во время проверки"))
				}
				sf.Deployments = slices.Delete(sf.Deployments, i, i+1)
				return nil
			})
			if err != nil && callProject(ctx) != "" {
				return nil, nil, state.UnavailableError(err)
			}
		}
		return nil, nil, nil
	case err != nil:
		return nil, nil, provisionVMReadError(rec.VMID, err)
	case vm == nil || !sameResourceID(vm.ID, rec.VMID):
		return nil, nil, clierrors.New(clierrors.CodeAPIError, i18n.T("the VM response does not match the recorded ID",
			"ID в ответе облака не совпадает с сохранённым ID ВМ"), "")
	}
	return rec, vm, nil
}

// A GET on a previous VM can echo metadata installed by the first call.
// Retain the error class and status without carrying the service's text.
func provisionVMReadError(id string, err error) error {
	reason, _, _ := errReason(err, nil)
	msg := i18n.Tf("could not read VM %s to continue its creation", "не удалось получить сведения о ВМ %s для продолжения создания", quoteCloud(id))
	if st := apiStatus(err); st != 0 {
		status := &provision.StatusError{Status: st}
		return clierrors.Wrap(reason, fmt.Sprintf("%s (HTTP %d)", msg, st), uncodedHint(status, clierrors.CodeAPIError), status)
	}
	return clierrors.New(reason, msg, "")
}

// provisionCreating is the answer of a provision whose VM is not running
// when the call's budget or wait=false ends the wait (D69): not an error —
// the VM, the state read last and the next step, the same call, which
// adopts the VM (creatingVM). next_args leave out wait (wait=false would
// answer this again), image_metadata (its values may be passwords; the
// repeat does not use them), and one-use preview tokens (already spent by
// the confirmed call that created the VM).
func provisionCreating(args map[string]any, vmID, vmName, vmStatus string, access provisionAccess, elapsedSec int, warning string, cliFlag ...bool) map[string]any {
	cli := len(cliFlag) > 0 && cliFlag[0]
	out := map[string]any{
		"status":      "creating",
		"vm_id":       vmID,
		"vm_status":   vmStatus,
		"name":        vmName,
		"elapsed_sec": elapsedSec,
	}
	if isUUID(vmID) {
		repeat := maps.Clone(args)
		delete(repeat, "wait")
		delete(repeat, "image_metadata")
		delete(repeat, "preview_token")
		delete(repeat, "preview_id")
		repeat["name"] = vmName
		repeat["confirmed"] = true
		// The consent goes on for this VM and no other (continuedVM, D102).
		repeat[continuedVMArg] = vmID
		if cli {
			out["next"] = i18n.Tf("The VM is still being created. Re-run evo vm create %s with --vm-id %[2]s from the same folder: it adopts this VM (no second one), waits and finishes it (public IP, ports); if the VM is gone by then, it refuses and creates nothing. Check its state with evo vm get %[2]s.%[3]s",
				"ВМ ещё создаётся. Повторите evo vm create %s с --vm-id %[2]s из той же папки: команда продолжит эту ВМ (вторую не создаст), дождётся её и доделает (публичный IP, порты); если ВМ к тому времени исчезнет — откажет и ничего не создаст. Состояние показывает evo vm get %[2]s.%[3]s",
				vmName, vmID, warning)
		} else {
			out["next"] = i18n.Tf("The VM is still being created. Call provision again with next_args (name %s, confirmed=true, vm_id) from the same folder: it adopts this VM (no second one), waits and finishes it (public IP, ports); if the VM is gone by then, it refuses and creates nothing. vm_get vm_id=%s shows its state.%s",
				"ВМ ещё создаётся. Повторите evo vm create %s с --vm-id %[2]s из той же папки: команда продолжит эту ВМ (вторую не создаст), дождётся её и доделает (публичный IP, порты); если ВМ к тому времени исчезнет — откажет и ничего не создаст. Состояние показывает evo vm get %[2]s.%[3]s",
				vmName, vmID, warning)
		}
		if noPublicIP, _ := args["no_public_ip"].(bool); noPublicIP {
			out["next"] = i18n.Tf("The VM is still being created. Call provision again with next_args (name %s, confirmed=true, no_public_ip=true, vm_id) from the same folder: it adopts this VM (no second one), waits and finishes it (ports); if the VM is gone by then, it refuses and creates nothing. vm_get vm_id=%s shows its state.%s",
				"ВМ ещё создаётся. Повторите evo vm create %s --no-public-ip --vm-id %[2]s из той же папки: команда продолжит эту ВМ (вторую не создаст), дождётся её и доделает (порты); если ВМ к тому времени исчезнет — откажет и ничего не создаст. Состояние показывает evo vm get %[2]s.%[3]s",
				vmName, vmID, warning)
		}
		nextStep(out, "provision", repeat)
	} else {
		if cli {
			out["next"] = i18n.Tf("The VM %s is still being created, but its ID is not a valid UUID, so automatic continuation with carried consent is unavailable. Check the VM list in this project with evo vm list and ask the person before creating or deleting a VM.%s",
				"ВМ %s ещё создаётся, но её ID не имеет формата UUID, поэтому продолжение с перенесённым согласием недоступно. Сверьте список ВМ в текущем проекте командой evo vm list и спросите человека перед созданием или удалением ВМ.%s",
				quoteCloud(vmID), warning)
		} else {
			out["next"] = i18n.Tf("The VM %s is still being created, but its ID is not a valid UUID, so automatic continuation with carried consent is unavailable. Check the VM list in this project with vm_list (or evo vm list) and ask the person before creating or deleting a VM.%s",
				"ВМ %s ещё создаётся, но её ID не имеет формата UUID, поэтому продолжение с перенесённым согласием недоступно. Сверьте список ВМ в текущем проекте командой evo vm list и спросите человека перед созданием или удалением ВМ.%s",
				quoteCloud(vmID), warning)
		}
	}
	out["next"] = out["next"].(string) + access.note()
	return access.fields(out)
}

// continuedVMArg is the argument of provision and deploy_apply by which
// the next step of a call cut before its VM ran (D69) names that VM: the
// consent the step carries is for this VM, not for another of the name.
const continuedVMArg = "vm_id"

// continuedVMDesc is the description of continuedVMArg in a schema.
const continuedVMDesc = "next_args VM"

// continuedVM checks the VM a next step goes on with (D102; R-85, «Риск»,
// conclusion 125). The step of provision and deploy_apply carries the
// consent of the call it continues; the person consented to one VM. When
// that VM is gone by the time of the step — deleted in the console, by
// another agent — the step used to find nothing to adopt and make a
// second billed VM, with a floating IP, on the consent of the first. A
// call that names the VM it goes on with and does not find it makes
// nothing: the refusal says so and names no next call — whether to make a
// new VM is the person's decision, and a call without the argument asks.
// A read that fails otherwise refuses too: what is not known to be there
// is not gone on with. name is the name the call creates its VM under: a
// VM of another name is not the one the call would adopt, and is refused
// too. nil when the call names no VM (a call of its own, not a step) or
// the VM is there under that name.
func continuedVMStateReadError(ctx context.Context, id string, err error) error {
	if callProject(ctx) != "" {
		return state.UnavailableError(err)
	}
	var ce *clierrors.CLIError
	if stderrors.As(err, &ce) {
		msg := i18n.Tf("%s; cannot verify the local record for VM %s, so no new VM was created",
			"%s; не удалось проверить локальную запись для ВМ %s, поэтому новая ВМ не создана",
			ce.Message, id)
		return clierrors.Wrap(ce.Code, msg, ce.Hint, err)
	}
	return clierrors.Wrap(clierrors.CodeStateCorrupted,
		i18n.Tf("could not read local state to verify VM %s; no new VM was created",
			"не удалось прочитать локальное состояние для проверки ВМ %s; новая ВМ не создана", id),
		i18n.T("Restore or fix the local state file before retrying; do not create a duplicate VM.",
			"Восстановите или исправьте локальный файл состояния перед повтором; не создавайте дубликат ВМ."),
		err)
}

func continuedVMInvalidIDError(id string, cliFlag ...bool) error {
	cli := len(cliFlag) > 0 && cliFlag[0]
	if cli {
		return clierrors.New(clierrors.CodeUsage,
			i18n.Tf("--vm-id %s is not a valid UUID; no new VM was created", "--vm-id %s не имеет формата UUID; новая ВМ не создана", quoteCloud(id)),
			i18n.T("Check the VM list in this project with evo vm list and ask the person before creating or deleting a VM.",
				"Сверьте список ВМ в текущем проекте командой evo vm list и спросите человека перед созданием или удалением ВМ."))
	}
	return clierrors.New(clierrors.CodeUsage,
		i18n.Tf("%s %s is not a valid UUID; no new VM was created", "%s %s не имеет формата UUID; новая ВМ не создана", continuedVMArg, quoteCloud(id)),
		i18n.T("Check the VM list in this project with vm_list (or evo vm list) and ask the person before creating or deleting a VM.",
			"Сверьте список ВМ в текущем проекте командой evo vm list и спросите человека перед созданием или удалением ВМ."))
}

func continuedVMGoneError(tool, id string, cliFlag ...bool) error {
	// The hint never bypasses fresh consent: omitting the VM ID while keeping
	// confirmation would create a new VM without asking. Any leftover
	// resources (floating IP, local folder record) are reported with their
	// cleanup command so the person can decide.
	cli := len(cliFlag) > 0 && cliFlag[0]
	msg := i18n.Tf("the VM this call went on with (%s) is no longer there; no new VM was created", "ВМ, которую продолжал вызов (%s), больше нет; новая не создана", id)
	if cli {
		switch tool {
		case "provision":
			return clierrors.New(clierrors.CodeVMNotFound, msg,
				i18n.Tf("A new VM needs a new consent: ask the person; running evo vm create without --vm-id and without --yes shows its preview. The call that was cut may have left a floating IP and the folder's record of that VM: whether to remove them (evo vm delete %s from the same folder) — ask the person.",
					"Новой ВМ нужно новое согласие: спросите человека; запуск evo vm create без --vm-id и без --yes покажет превью. Прерванный запуск мог оставить floating IP и запись этой ВМ в папке: убирать ли их (evo vm delete %s из той же папки) — спросите человека.",
					id))
		case "deploy_apply":
			return clierrors.New(clierrors.CodeVMNotFound, msg,
				i18n.Tf("A new VM needs a new consent: ask the person; running evo deploy apply without --vm-id and without --yes shows its preview. The call that was cut may have left a floating IP and the folder's record of that VM: whether to remove them (evo vm delete %s from the same folder) — ask the person.",
					"Новой ВМ нужно новое согласие: спросите человека; запуск evo deploy apply без --vm-id и без --yes покажет превью. Прерванный запуск мог оставить floating IP и запись этой ВМ в папке: убирать ли их (evo vm delete %s из той же папки) — спросите человека.",
					id))
		default:
			return clierrors.New(clierrors.CodeVMNotFound, msg,
				i18n.Tf("A new VM needs a new consent: ask the person; running %[1]s without --vm-id and without --yes shows its preview. The call that was cut may have left a floating IP and the folder's record of that VM: whether to remove them (evo vm delete %[2]s from the same folder) — ask the person.",
					"Новой ВМ нужно новое согласие: спросите человека; запуск %[1]s без --vm-id и без --yes покажет превью. Прерванный запуск мог оставить floating IP и запись этой ВМ в папке: убирать ли их (evo vm delete %[2]s из той же папки) — спросите человека.",
					tool, id))
		}
	}
	return clierrors.New(clierrors.CodeVMNotFound, msg,
		i18n.Tf("A new VM needs a new consent: ask the person; a call of %[1]s without %[2]s and without confirmed shows its preview. The call that was cut may have left a floating IP and the folder's record of that VM: whether to remove them (destroy vm_id=%[3]s from the same folder) — ask the person.",
			"Новой ВМ нужно новое согласие: спросите человека; вызов %[1]s без %[2]s и без confirmed покажет превью. Оборванный вызов мог оставить floating IP и запись этой ВМ в папке: убирать ли их (destroy vm_id=%[3]s из той же папки) — спросите человека.",
			tool, continuedVMArg, id))
}

func continuedVMRecordMissingError(id string, cliFlag ...bool) error {
	cli := len(cliFlag) > 0 && cliFlag[0]
	msg := i18n.Tf("the local creating record for VM %s is no longer present in this folder; no new VM was created",
		"локальная запись о создании ВМ %s больше не найдена в этой папке; новая ВМ не создана", id)
	if cli {
		return clierrors.New(clierrors.CodeVMNotFound, msg,
			i18n.Tf("Check VM %[1]s with evo vm get %[1]s and ask the person before creating or deleting a VM.",
				"Проверьте ВМ %[1]s командой evo vm get %[1]s и спросите человека перед созданием или удалением ВМ.", id))
	}
	return clierrors.New(clierrors.CodeVMNotFound, msg,
		i18n.Tf("Check VM %[1]s with vm_get (or evo vm get %[1]s) and ask the person before creating or deleting a VM.",
			"Проверьте ВМ %[1]s через vm_get (или evo vm get %[1]s) и спросите человека перед созданием или удалением ВМ.", id))
}

func continuedVMNameMismatchError(tool, id, actualName, wantName string, cliFlag ...bool) error {
	cli := len(cliFlag) > 0 && cliFlag[0]
	if cli {
		hint := i18n.T("Re-run the command with the same VM name and --vm-id from the previous output.",
			"Повторите команду с тем же именем ВМ и --vm-id из предыдущего вывода.")
		if tool == "provision" {
			return clierrors.New(clierrors.CodeUsage, i18n.Tf("VM %s does not match the requested name", "имя ВМ %s не совпадает с запрошенным", quoteCloud(id)), hint)
		}
		return clierrors.New(clierrors.CodeUsage,
			i18n.Tf("--vm-id %s is VM %q, and the call names %q: the step goes on with the VM it was given, under its name", "--vm-id %s — это ВМ %q, а вызов называет %q: шаг продолжает ту ВМ, что ему дана, под её именем", id, actualName, wantName),
			hint)
	}
	if tool == "provision" {
		return clierrors.New(clierrors.CodeUsage, i18n.Tf("VM %s does not match the requested name", "имя ВМ %s не совпадает с запрошенным", quoteCloud(id)),
			i18n.T("Call the step with next_args as the answer gave them.", "Вызовите шаг с next_args, как их дал ответ."))
	}
	return clierrors.New(clierrors.CodeUsage,
		i18n.Tf("%s %s is VM %q, and the call names %q: the step goes on with the VM it was given, under its name", "%s %s — это ВМ %q, а вызов называет %q: шаг продолжает ту ВМ, что ему дана, под её именем", continuedVMArg, id, actualName, wantName),
		i18n.T("Call the step with next_args as the answer gave them.", "Вызовите шаг с next_args, как их дал ответ."))
}

func (s *Registry) continuedVM(ctx context.Context, tool string, args map[string]any, name string, allowRenamedFlag ...bool) error {
	return s.continuedVMID(ctx, tool, stringArg(args, continuedVMArg), name, allowRenamedFlag...)
}

func (s *Registry) continuedVMID(ctx context.Context, tool, id, name string, allowRenamedFlag ...bool) error {
	cli := callerOf(ctx) != nil
	if id == "" {
		return nil
	}
	if !isUUID(id) {
		return continuedVMInvalidIDError(id, cli)
	}
	eng, err := s.authedEngine(ctx, nil)
	if err != nil {
		return err
	}
	return verifyContinuedVM(ctx, eng, tool, id, name, allowRenamedFlag...)
}

func verifyContinuedVM(ctx context.Context, eng *engine.Engine, tool, id, name string, allowRenamedFlag ...bool) error {
	cli := callerOf(ctx) != nil
	allowRenamed := len(allowRenamedFlag) > 0 && allowRenamedFlag[0]
	if id == "" {
		return nil
	}
	vm, err := eng.Cloud.GetVM(ctx, id)
	var ce *clierrors.CLIError
	if stderrors.As(err, &ce) && ce.Code == clierrors.CodeVMNotFound {
		return continuedVMGoneError(tool, id, cli)
	}
	if err != nil {
		if tool == "provision" {
			return provisionVMReadError(id, err)
		}
		return err
	}
	// The VM is there, but it is not the one the call names: the adoption
	// goes by the name, and under another name the call would make a new
	// VM on the consent of this one (the check of the shared files of
	// D102, «разработка B»).
	if vm != nil {
		if err := floatingip.ValidateVMID(vm.ID, id); err != nil {
			return err
		}
	}
	if vm == nil || vm.ID == "" {
		return clierrors.New(clierrors.CodeAPIError, i18n.T("the VM response does not match the requested ID", "ID в ответе облака не совпадает с запрошенным ID ВМ"), "")
	}
	if !allowRenamed && name != "" && vm.Name != "" && vm.Name != name {
		return continuedVMNameMismatchError(tool, id, vm.Name, name, cli)
	}
	return nil
}
