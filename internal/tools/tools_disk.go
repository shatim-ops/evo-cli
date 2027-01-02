// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/shatim-ops/evo-cli/internal/deployplan"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/pager"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

// looksUUID is a cheap check to tell a UUID from a human name.
func looksUUID(s string) bool {
	return len(s) == 36 && strings.Count(s, "-") == 4
}

// resolveVM finds a VM by id or name, as the released tools do.
func (s *Registry) resolveVM(ctx context.Context, ref, projectID string) (*provision.VM, error) {
	return s.resolveVMFor(ctx, "", ref, projectID)
}

// resolveVMFor finds the VM tool names by id or name in the project's
// list: the one point a reference to a VM is resolved at (Decl.StrictVMRef).
func (s *Registry) resolveVMFor(ctx context.Context, tool, ref, projectID string) (*provision.VM, error) {
	// Once a call: the layer of intents resolves the VM a call names
	// before the plan of the tool does (changeRule.target).
	return onceACall(ctx, "vm\x00"+tool+"\x00"+ref+"\x00"+projectID, func() (*provision.VM, error) {
		return s.listedVM(ctx, tool, ref, projectID)
	})
}

// listedVM is resolveVMFor's read of the project's list.
func (s *Registry) listedVM(ctx context.Context, tool, ref, projectID string) (*provision.VM, error) {
	eng, err := s.authedEngine(ctx, nil)
	if err != nil {
		return nil, err
	}
	vms, err := eng.Cloud.ListVMsInProject(ctx, projectID)
	if err != nil {
		return nil, err
	}
	var found []*provision.VM
	for _, v := range vms {
		if v == nil || !v.MatchesProject(projectID) {
			continue
		}
		if v.ID == ref || v.Name == ref {
			found = append(found, v)
		}
	}
	strict := s.declOf(tool).StrictVMRef
	switch {
	case len(found) == 0 && strict:
		return nil, clierrors.New(clierrors.CodeVMNotFound,
			i18n.Tf("VM %q not found", "ВМ %q не найдена", ref),
			i18n.T("vm_list shows the VMs of the project.", "ВМ проекта показывает vm_list."))
	case len(found) == 0:
		return nil, fmt.Errorf(i18n.T("VM %q not found", "ВМ %q не найдена"), ref)
	case len(found) > 1 && strict:
		ids := make([]string, len(found))
		for i, v := range found {
			ids[i] = quoteCloud(v.ID)
		}
		return nil, clierrors.New(clierrors.CodeUsage,
			i18n.Tf("%d VMs of the project are named %q: %s", "в проекте %d ВМ с именем %q: %s", len(found), ref, strings.Join(ids, ", ")),
			i18n.T("Pass vm_id of the one you mean.", "Передайте vm_id нужной ВМ."))
	}
	return found[0], nil
}

// handleDiskList lists disks (block storage) with a compact projection.
func (s *Registry) handleDiskList(ctx context.Context, args map[string]any) (string, bool) {
	eng, err := s.authedEngine(ctx, nil)
	if err != nil {
		return errResult(err), true
	}
	disks, err := eng.Cloud.ListDisks(ctx, eng.Config.ProjectID)
	if err != nil {
		return errResult(err), true
	}
	out := make([]map[string]any, 0, len(disks))
	for _, d := range disks {
		row := map[string]any{
			"id": d["id"], "name": d["name"], "size_gb": d["size"],
			"bootable": d["bootable"],
		}
		for _, key := range []string{"state", "status"} {
			if st, ok := d[key]; ok {
				row[key] = st
			}
		}
		if dt, ok := d["disk_type"].(map[string]any); ok {
			row["disk_type"] = dt["name"]
		}
		if az, ok := d["availability_zone"].(map[string]any); ok {
			row["zone"] = az["name"]
		}
		vms, servers, vmsKnown, serversKnown := diskAttachmentInventory(d)
		// Filter only on confirmed attachment data. A server with a
		// missing display name still establishes an attachment by ID.
		if vmsKnown && serversKnown {
			row["attached"] = len(vms) > 0 || len(servers) > 0
		} else {
			row["attached"] = "unknown"
		}
		var missing []map[string]any
		if !vmsKnown {
			missing = append(missing, fieldNotReported("vms"))
		} else if len(vms) > 0 {
			names := make([]string, 0, len(vms))
			for _, vm := range vms {
				names = append(names, firstNonEmptyStr(stringArg(vm, "name"), stringArg(vm, "id")))
			}
			row["attached_to"] = names
		}
		projectDiskServers(row, servers, serversKnown, &missing)
		if len(missing) > 0 {
			row["not_checked"] = missing
		}
		out = append(out, row)
	}
	return toJSON(map[string]any{"disks": out}), false
}

// planDiskCreate plans the create of a disk. If attach_to (a VM) is given, the disk is
// created in that VM's zone and (with confirmed) attached to it — the ergonomic
// "add a disk to my VM" path. Mutation: requires confirmed=true.
func (s *Registry) planDiskCreate(ctx context.Context, args map[string]any) (*Plan, error) {
	name := stringArg(args, "name")
	sizeGB := intArg(args, "size_gb", 0)
	// One message per argument: "'name' and 'size_gb' (>0) are required"
	// named the name that was given (QA 20.10, QA-13).
	if name == "" {
		return answered(usageT("'name' is required", "нужен 'name'"), true), nil
	}
	if _, ok := args["size_gb"]; !ok {
		return answered(usageT("'size_gb' is required", "нужен 'size_gb'"), true), nil
	}
	if sizeGB <= 0 {
		return answered(usageT("size_gb must be greater than 0", "size_gb должен быть больше 0"), true), nil
	}
	if err := provision.ValidName(i18n.T("disk", "диска"), name); err != nil {
		return nil, err
	}
	if sizeGB > provision.MaxDiskGB {
		return answered(usageT("size_gb is over the disk maximum of %d GB", "size_gb больше предельного размера диска %d ГБ", provision.MaxDiskGB), true), nil
	}
	eng, err := s.authedEngine(ctx, nil)
	if err != nil {
		return nil, err
	}
	pid := eng.Config.ProjectID

	// Resolve the zone: from the attach-target VM (zones must match), else an
	// explicit zone, else the configured region.
	attachTo := stringArg(args, "attach_to")
	var zoneID, vmID string
	if attachTo != "" {
		vm, err := s.resolveVM(ctx, attachTo, pid)
		if err != nil {
			return nil, err
		}
		vmID, zoneID = vm.ID, vm.ZoneID()
	} else if z := stringArg(args, "zone"); z != "" {
		if looksUUID(z) {
			zoneID = z
		} else if zs, e := eng.Cloud.ListAvailabilityZones(ctx); e == nil {
			for _, az := range zs {
				if az.Name == z {
					zoneID = az.ID
					break
				}
			}
		}
		if zoneID == "" {
			return nil, fmt.Errorf(i18n.T("zone %q not found", "зона %q не найдена"), z)
		}
	} else {
		// No zone anywhere is refused before the preview, as provision's
		// (D86, D15): the preview showed an empty zone, and the create went
		// out without one.
		if eng.Config.Region == "" {
			err := engine.NoZoneError("zone")
			return answered(errAnswer(err, deployFields(err, nil)), true), nil
		}
		// The configured zone, by its UUID or its name (resolveVMZone, as
		// a VM's): its name went out as availability_zone_id (P-Z1).
		if _, _, err := resolveVMZone(ctx, eng); err != nil {
			return nil, err
		}
		zoneID = eng.Config.Region
	}

	// Resolve disk type (name or id); default to the SSD type, as a VM's.
	req := provision.CreateDiskReq{Name: name, Size: sizeGB, AvailabilityZoneID: zoneID, ProjectID: pid}
	if dt := stringArg(args, "disk_type"); dt != "" {
		if looksUUID(dt) {
			req.DiskTypeID = dt
		} else {
			req.DiskTypeName = dt
		}
	} else if dts, e := eng.Cloud.ListDiskTypes(ctx, pid); e == nil {
		if t := provision.PickDiskType(dts, ""); t != nil {
			req.DiskTypeName = t.Name
		}
	}

	// A name taken before the call: refused before the question, so a lost
	// answer's disk found by the name is the call's own (D49).
	list := func(ctx context.Context) ([]map[string]any, error) {
		return namedResources(eng.Cloud.ListDisks(pager.InventoryRead(ctx), pid))
	}
	if ans, refused := nameFree(ctx, list, i18n.T("disk", "диск"), name, commandForCaller(ctx, "disk_list")); refused {
		return answered(ans, true), nil
	}
	// Resolve the price for the initial preview and its consent check.
	preview := func(ctx context.Context) (map[string]any, error) {
		preview, err := s.completePreview(ctx, eng, diskCreatePreview(eng, req, attachTo, vmID, stringArg(args, "zone")))
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"message": i18n.Tf("%s makes a billable disk.",
				"%s создаёт платный диск.", commandForCaller(ctx, "disk_create")),
			"will_create": map[string]any{
				"name": name, "size_gb": sizeGB, "disk_type": firstNonEmptyStr(req.DiskTypeName, req.DiskTypeID),
				"zone_id": zoneID, "attach_to": attachTo, "attach_to_vm_id": vmID,
			},
			"preview": preview,
		}, nil
	}
	return &Plan{createProject: req.ProjectID, PreviewOf: preview, Execute: func(ctx context.Context) (string, bool) {
		disk, err := eng.Cloud.CreateDisk(ctx, req)
		diskID, _ := disk["id"].(string)
		if err != nil || diskID == "" {
			if err == nil {
				err = noID("disk")
			}
			return lostCreate(ctx, "disk_create", list, i18n.T("disk", "диск"), name, nil, "disk_list", fmt.Errorf(i18n.T("create disk: %w", "создание диска: %w"), err))
		}
		if cleanID, valid := validCloudUUID(diskID); !valid || cleanID != diskID {
			// A successful POST may have created a billable disk. Never use
			// an unusable identifier for a follow-up mutation.
			fields := map[string]any{"status": "partial"}
			if _, ok := validCloudID(diskID); ok {
				fields["disk_id"] = diskID
			}
			nextStep(fields, "disk_list", map[string]any{"name": name})
			return errAnswer(clierrors.New(clierrors.CodeAPIError,
				i18n.Tf("Compute returned an invalid disk ID %s. The disk may have been created.", "Compute вернул некорректный ID диска %s. Диск мог быть создан.", quoteCloud(diskID)),
				i18n.T("Check the disk list before trying again.", "Перед повтором проверьте список дисков.")), fields), true
		}
		res := map[string]any{"status": "created", "disk": disk}
		if attachTo == "" || vmID == "" {
			return diskCreated(ctx, eng, res, disk, pid)
		}

		// Auto-attach. A disk just created is "creating": attached at once,
		// Cloud.ru answered 422 "Disk has no openstack_id" and the answer still
		// said created (release audit, L-24). It is attached once available; a
		// disk that does not get there or an attach that fails is a partial
		// answer with the disk's ID, an error, and disk_attach to finish.
		res["disk_id"] = diskID
		state, waitErr := waitDiskAvailable(ctx, eng, diskID, pid)
		// The POST is a receipt. Only a subsequent read of this ID can
		// tell the caller what state the disk reached.
		disk = maps.Clone(disk)
		if state == "" {
			delete(disk, "state")
			delete(disk, "status")
		} else {
			disk["state"] = state
			if _, ok := disk["status"]; ok {
				disk["status"] = state
			}
		}
		res["disk"] = disk
		partial := func(err error) (string, bool) {
			res["status"] = "partial"
			// A command names the id only in the form of an id; another is
			// said in quotes, with no command («Риск», 291-2, 314).
			hint := i18n.T("Attach it with disk_attach once disk_list shows it available; whether to delete it instead (disk_delete) — ask the person.",
				"Когда disk_list покажет состояние available, подключите диск через disk_attach. Об удалении через disk_delete спросите человека.")
			if isUUID(diskID) {
				hint = i18n.Tf("Attach it with disk_attach disk_id=%s vm=%s once disk_list shows it available; whether to delete it instead (disk_delete) — ask the person.",
					"Когда disk_list покажет состояние available, подключите диск через disk_attach disk_id=%s vm=%s. Об удалении через disk_delete спросите человека.", diskID, attachTo)
			}
			return errAnswer(clierrors.Wrap(clierrors.CodeAPIError,
				i18n.Tf("disk %s %s was created (it is billed), but not attached to VM %s: %v",
					"диск %s %s создан, за него начисляется оплата. Диск не подключён к ВМ %s: %v", name, quoteCloud(diskID), attachTo, err),
				hint, err), res), true
		}
		if waitErr != nil {
			var lim *diskAtLimit
			if errors.As(waitErr, &lim) {
				// The disk is the call's (D49): disk_attach finishes it, with
				// the consent this call was given.
				answer := diskAtLimitAnswer(lim, diskID, i18n.T("it is attached once available.", "диск подключится, когда станет available."), "disk_attach", diskAttachArgs(diskID, attachTo))
				answer["disk"] = disk
				return toJSON(answer), false
			}
			return partial(waitErr)
		}
		at, err := eng.Cloud.AttachDisk(ctx, diskID, vmID, pid)
		if err != nil {
			err = fmt.Errorf(i18n.T("attach: %w", "привязка: %w"), err)
			return partial(fmt.Errorf(i18n.T("%w (%s)", "%w (%s)"), err, i18n.Tf("last disk state read before attachment: %s",
				"последнее прочитанное состояние диска до привязки: %s", quoteCloud(state))))
		}
		res["attach"] = at
		// The disk as it is after the attach, not as the create answered it
		// (creating; C2, Ц-14).
		if d, err := eng.Cloud.GetDisk(ctx, diskID); err == nil {
			if err := validateDiskCard(d, diskID, callProject(ctx)); err != nil {
				return diskRecheckFailed(res, diskID, err)
			}
			res["disk"] = d
		} else {
			// Not the create's "creating" without a word (axis 2).
			delete(res, "disk")
			res["disk_note"] = i18n.Tf("The disk is attached; its state after the attach was not read (%v): disk_list shows it.",
				"Диск подключён; его состояние после подключения прочитать не удалось (%v): его показывает evo disk list.", err)
		}
		res["note"] = i18n.T("Disk created and attached. On the VM: partition/format the new device (e.g. mkfs.ext4 /dev/vdX) and mount it — attaching does NOT grow the existing filesystem.",
			"Диск создан и подключён. На ВМ разметьте и отформатируйте новое устройство (например, mkfs.ext4 /dev/vdX) и смонтируйте его — подключение НЕ увеличивает существующую файловую систему.")
		return toJSON(res), false
	}}, nil
}

// diskReadyTimeout bounds the wait for a new disk to become available
// before it is attached. A live disk took 149 s (Grok live run on 1.3.0,
// N3): 2 minutes failed the attach of a disk about to be ready.
const diskReadyTimeout = 5 * time.Minute

// waitDiskAvailable polls disk_list until the disk is "available", at the
// VM poll interval (Engine.Timings.VMPollInterval, 5 s by default), for at
// most diskReadyTimeout (or Timings.VMPollTimeout when shorter). A disk in
// an error state ends the wait at once. An empty state means no read
// identified this disk and its state.
func waitDiskAvailable(ctx context.Context, eng *engine.Engine, diskID, projectID string) (string, error) {
	last, timeout, err := waitDisk(ctx, eng, diskID, projectID, diskReadyTimeout,
		i18n.T("Disk %s: %s, waiting until it is available…", "Диск %s: %s, жду, пока он станет доступен…"),
		func(st string) (bool, error) {
			switch {
			case st == "available":
				return true, nil
			case strings.HasPrefix(st, "error"):
				return true, &diskFailed{state: st}
			}
			return false, nil
		})
	if timeout > 0 {
		if last == "" {
			return "", fmt.Errorf(i18n.T("the disk state could not be read within %s", "состояние диска прочитать не удалось за %s"), timeout)
		}
		return last, fmt.Errorf(i18n.T("the disk did not become available within %s (last state read: %s)", "диск не стал доступен за %s (последнее прочитанное состояние: %s)"), timeout, quoteCloud(last))
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		if last == "" {
			return "", fmt.Errorf(i18n.T("the disk state could not be read: %w", "состояние диска прочитать не удалось: %w"), err)
		}
		return last, fmt.Errorf(i18n.T("last disk state read: %s: %w", "последнее прочитанное состояние диска: %s: %w"), quoteCloud(last), err)
	}
	return last, err
}

// waitDisk polls disk_list until done says the disk's state ends the wait,
// at the VM poll interval (Engine.Timings.VMPollInterval, 5 s by default),
// for at most limit (or Timings.VMPollTimeout when shorter); it returns
// the last state read and, when the wait ran out, how long it waited. The wait says the disk's state when it changes, in
// the CLI and over MCP alike (waiting: a format of the disk and its state),
// so a wait is not silent (CLAUDE.md §6, axis 2).
func waitDisk(ctx context.Context, eng *engine.Engine, diskID, projectID string, limit time.Duration,
	waiting string, done func(state string) (bool, error)) (last string, timedOut time.Duration, err error) {
	last, timedOut, atLimit, reads, err := waitState(ctx, eng, limit,
		func(ctx context.Context) (string, bool, error) {
			disks, err := eng.Cloud.ListDisks(ctx, projectID)
			if err != nil {
				return "", false, nil
			}
			for _, d := range disks {
				if id, _ := d["id"].(string); id == diskID {
					st := diskState(d)
					return st, st != "", nil
				}
			}
			return "", false, nil
		},
		func(st string) string { return fmt.Sprintf(waiting, diskID, st) }, done)
	if atLimit {
		err = &diskAtLimit{state: last, reads: reads}
	}
	if reads.lastSeen.IsZero() {
		last = ""
	}
	return last, timedOut, err
}

// diskFailed ends a wait for a disk the platform put in an error state.
type diskFailed struct{ state string }

func (e *diskFailed) Error() string {
	return i18n.Tf("the disk is in state %s", "состояние диска %s", quoteCloud(e.state))
}

// diskAtLimit ends a wait for a disk at the limit of an MCP call (D69):
// the disk goes on in the cloud, the answer says its state and the step
// that goes on from there.
type diskAtLimit struct {
	state string
	reads waitReads
}

func (e *diskAtLimit) Error() string {
	return i18n.Tf("the disk is %s at the time limit of the call", "диск в состоянии %s на момент истечения лимита вызова", quoteCloud(e.state))
}

// diskAtLimitAnswer is the answer of tool whose wait for disk diskID the
// limit of an MCP call ended: not an error — the disk's state, and the call
// that goes on (next_tool with next_args).
func diskAtLimitAnswer(lim *diskAtLimit, diskID, why, tool string, nextArgs map[string]any) map[string]any {
	answer := map[string]any{"status": lim.state, "disk_id": diskID, "disk_state": lim.state,
		"next": i18n.Tf("Disk %s is %s at the time limit of an MCP call; %s Call %s to go on: it waits for the disk again.",
			"Диск %s — %s к пределу времени вызова; %s Чтобы продолжить, повторите %s: команда снова дождётся диска.", diskID, quoteCloud(lim.state), why, i18n.T(tool, cliCommand(tool)))}
	// The status is evo's word: a state of Compute's own, else waiting —
	// a state the list does not know is the cloud's text, and stays in
	// disk_state, which the marker names («Риск», conclusion 390).
	if !slices.Contains(diskStates, lim.state) {
		answer["status"] = "waiting"
	}
	lim.reads.put(answer)
	nextStep(answer, tool, nextArgs)
	return answer
}

// diskAttachArgs are the arguments of disk_attach that go on with the
// attach of disk diskID to VM vm, with the consent the call was given: the
// next step of disk_create attach_to and of disk_attach at the limit of an
// MCP call (D69).
func diskAttachArgs(diskID, vm string) map[string]any {
	return map[string]any{"disk_id": diskID, "vm": vm, "confirmed": true}
}

// settlingPlan is the plan of tool whose disk did not settle by the limit
// of an MCP call (D53, D69): no question yet — the disk's state and the same
// call again.
func settlingPlan(err error, diskID, tool string, args map[string]any) (*Plan, error) {
	var lim *diskAtLimit
	if !errors.As(err, &lim) {
		return nil, err
	}
	return answered(toJSON(diskAtLimitAnswer(lim, diskID, i18n.T("it cannot be changed until its state settles.", "менять его можно, когда состояние устоится."), tool, maps.Clone(args))), false), nil
}

// diskTransient are the states of a disk the platform changes on its own
// and refuses to attach, detach or resize it in (422
// disk_can_not_be_detached_from_current_state: cloud-e2e of the 1.5
// candidate, run 142, #521). Any other state — known or not — is left to
// the platform, as before D53.
var diskTransient = map[string]bool{
	"attaching": true, "detaching": true, "extending": true, "creating": true,
	"reimaging": true, "backing_up": true, "image_creating": true,
}

// diskSettleTimeout bounds the wait before the question for a disk in a
// transient state (D53, the owner's answer to #542: 30 s, under the call
// timeout of MCP clients).
const diskSettleTimeout = 30 * time.Second

// settledDisk reads the disk before the question of disk_attach,
// disk_detach and disk_resize (D53): a disk in a transient state is waited
// for, saying its state, for at most diskSettleTimeout; one that does not
// settle is refused before the question with its state and what to do,
// not by the platform after consent. It returns the disk as last read.
func settledDisk(ctx context.Context, eng *engine.Engine, diskID string) (map[string]any, error) {
	d, err := checkedDisk(ctx, eng.Cloud, diskID)
	if err != nil {
		return nil, err
	}
	if st, _ := d["state"].(string); !diskTransient[st] {
		// Some cards report only status. Prefer state when both are present.
		if st != "" || !diskTransient[stringArg(d, "status")] {
			return d, nil
		}
	}
	last, timedOut, err := waitDisk(ctx, eng, diskID, eng.Config.ProjectID, diskSettleTimeout,
		i18n.T("Disk %s: %s, waiting until it settles…", "Диск %s: %s, жду, пока состояние устоится…"),
		func(st string) (bool, error) { return !diskTransient[st], nil })
	switch {
	case err != nil:
		return nil, err
	case timedOut > 0:
		return nil, diskBusyError(diskID, last)
	}
	d, err = checkedDisk(ctx, eng.Cloud, diskID)
	if err != nil {
		return nil, err
	}
	// The card can still be busy even after the list reports a settled state.
	if st := diskState(d); diskTransient[st] {
		return nil, diskBusyError(diskID, st)
	}
	return d, nil
}

func diskBusyError(diskID, state string) error {
	return clierrors.New(clierrors.CodeUsage,
		i18n.Tf("disk %s is in state %s: it cannot be changed until the state settles", "диск %s в состоянии %s: менять его можно, когда состояние устоится", diskID, quoteCloud(firstNonEmptyStr(state, "unknown"))),
		i18n.T("Repeat the call when disk_list shows the disk available or in_use.", "Повторите вызов, когда disk_list покажет диск в available или in_use."))
}

// planDiskAttach plans the attach of an existing disk to a VM (gate.go):
// the VM and the disk's state are read before the question (D53).
func (s *Registry) planDiskAttach(ctx context.Context, args map[string]any) (*Plan, error) {
	diskID := stringArg(args, "disk_id")
	vmRef := stringArg(args, "vm")
	if diskID == "" || vmRef == "" {
		return nil, usageErr("'disk_id' and 'vm' are required", "нужны 'disk_id' и 'vm'")
	}
	eng, err := s.authedEngine(ctx, nil)
	if err != nil {
		return nil, err
	}
	vm, err := s.resolveVM(ctx, vmRef, eng.Config.ProjectID)
	if err != nil {
		return nil, err
	}
	vmID := vm.ID
	disk, err := settledDisk(ctx, eng, diskID)
	if err != nil {
		return settlingPlan(err, diskID, "disk_attach", args)
	}
	vms, err := diskVMsForChange(disk)
	if err != nil {
		return nil, err
	}
	// A repeat (D81, D26): the disk is attached to this VM already.
	for _, v := range vms {
		if v["id"] == vmID {
			return answered(toJSON(map[string]any{"status": "already_attached", "disk_id": diskID, "vm_id": vmID}), false), nil
		}
	}
	if ans, refused := anotherVMsDisk(true, diskID, vmID, vms); refused {
		return answered(ans, true), nil
	}
	return &Plan{Preview: map[string]any{
		"message":     i18n.T("disk_attach attaches the disk to the VM.", "disk_attach подключает диск к ВМ."),
		"will_attach": diskChangeTarget(diskID, disk, vm, vms),
	},
		Execute: func(ctx context.Context) (string, bool) {
			r, err := eng.Cloud.AttachDisk(ctx, diskID, vmID, eng.Config.ProjectID)
			if err != nil && diskNotReady(err) {
				// A disk just created is not attachable yet: 422 "Disk has no
				// openstack_id" (CMP-15; live run 18.10 — disk_attach right after
				// disk_create). Wait until it is available, as disk_create
				// attach_to does (L-24), and attach once more.
				if _, werr := waitDiskAvailable(ctx, eng, diskID, eng.Config.ProjectID); werr != nil {
					var lim *diskAtLimit
					if errors.As(werr, &lim) {
						return toJSON(diskAtLimitAnswer(lim, diskID, i18n.T("it is attached once available.", "диск подключится, когда станет available."), "disk_attach", diskAttachArgs(diskID, vmRef))), false
					}
					return errResult(fmt.Errorf(i18n.T("attach disk: %w (waited for the new disk: %v)", "привязка диска: %w (ожидание нового диска: %v)"), err, werr)), true
				}
				r, err = eng.Cloud.AttachDisk(ctx, diskID, vmID, eng.Config.ProjectID)
			}
			if err != nil {
				return errResult(fmt.Errorf(i18n.T("attach disk: %w", "привязка диска: %w"), err)), true
			}
			return toJSON(map[string]any{"status": "attached", "result": r}), false
		}}, nil
}

// diskChangeTarget is what disk_attach and disk_detach change, as the plan
// read it before the question (axis 4; agent run of 1.7.0: the preview
// named neither the disk nor the VM): the disk — its id, name and size —
// and the VM — its id and name. The names are the cloud's (Decl.Untrusted).
func diskChangeTarget(diskID string, disk map[string]any, vm *provision.VM, vms []map[string]any) map[string]any {
	out := map[string]any{"disk_id": diskID, "vm_id": vm.ID, "vm_name": vm.Name}
	if name, _ := disk["name"].(string); name != "" {
		out["disk_name"] = name
	}
	if size, ok := numberValue(disk["size"]); ok {
		out["size_gb"] = size
	}
	// The VM above is the argument; the VMs the disk is attached to are
	// the cloud's answer, which may name another («Риск · 1.8», R-34).
	if len(vms) > 0 {
		out["attached_vms"] = vms
	}
	return out
}

// anotherVMsDisk refuses, before the question, disk_attach or disk_detach
// of a disk that VMs other than vmID have (D81, the second half): Cloud.ru
// attaches a disk to one VM at a time — the attach to a second VM, a
// shared disk too, answered 422 after consent (the probe of shared disks,
// 2 of 2, CMP-27) — and a detach from a VM the disk is not on fails too.
// One decision for both («Риск», conclusion 9): USAGE with the VMs' ids
// (attached_vms, the cloud's names marked untrusted) and the way: the VM
// the disk is on, which the person chooses to take it from («Риск», R-41).
// The answer and true when refused.
func anotherVMsDisk(attaching bool, diskID, vmID string, vms []map[string]any) (string, bool) {
	if len(vms) == 0 {
		return "", false
	}
	var ids, labels []string
	for _, v := range vms {
		if v["id"] == vmID {
			return "", false
		}
		id := v["id"].(string)
		ids = append(ids, id)
		labels = append(labels, quoteCloud(id))
	}
	// The ids of the card are the cloud's: in quotes in the text, and a
	// command only with an id of the form of an id («Риск», 291-2, 314;
	// Астра #2323).
	on, other := strings.Join(labels, ", "), ids[0]
	var err error
	switch {
	case attaching && isUUID(other):
		err = clierrors.New(clierrors.CodeUsage,
			i18n.Tf("disk %s is attached to VM %s: Cloud.ru attaches a disk to one VM at a time; nothing was attached", "диск %s подключён к ВМ %s: Cloud.ru подключает диск только к одной ВМ; ничего не подключено", diskID, on),
			i18n.Tf("To move it, detach it from that VM first (disk_detach disk_id=%s vm=%s) — whether that VM can lose it, ask the person.",
				"Чтобы перенести диск, сначала отключите его от той ВМ (disk_detach disk_id=%s vm=%s) — может ли та ВМ остаться без него, спросите человека.", diskID, other))
	case attaching:
		err = clierrors.New(clierrors.CodeUsage,
			i18n.Tf("disk %s is attached to VM %s: Cloud.ru attaches a disk to one VM at a time; nothing was attached", "диск %s подключён к ВМ %s: Cloud.ru подключает диск только к одной ВМ; ничего не подключено", diskID, on),
			i18n.T("To move it, detach it from that VM first; evo vm list shows the VM — whether that VM can lose it, ask the person.",
				"Чтобы перенести диск, сначала отключите его от той ВМ; ВМ показывает evo vm list — может ли та ВМ остаться без него, спросите человека."))
	case isUUID(other):
		err = clierrors.New(clierrors.CodeUsage,
			i18n.Tf("disk %s is attached to VM %s, not to %s; nothing was detached", "диск %s подключён к ВМ %s, а не к %s; ничего не отключено", diskID, on, quoteCloud(vmID)),
			i18n.Tf("The disk is on another VM (disk_detach disk_id=%s vm=%s detaches it there) — whether that VM can lose it, ask the person.",
				"Диск стоит на другой ВМ (отключить его там — disk_detach disk_id=%s vm=%s) — может ли та ВМ остаться без него, спросите человека.", diskID, other))
	default:
		err = clierrors.New(clierrors.CodeUsage,
			i18n.Tf("disk %s is attached to VM %s, not to %s; nothing was detached", "диск %s подключён к ВМ %s, а не к %s; ничего не отключено", diskID, on, quoteCloud(vmID)),
			i18n.T("The disk is on another VM; evo vm list shows it — whether that VM can lose it, ask the person.",
				"Диск стоит на другой ВМ; её показывает evo vm list — может ли та ВМ остаться без него, спросите человека."))
	}
	return errAnswer(err, map[string]any{"attached_vms": vms}), true
}

// Only VM attachments may enter VM-specific hints or repeat handling.
func diskVMsForChange(disk map[string]any) ([]map[string]any, error) {
	list, servers, err := diskAttachments(disk)
	if len(servers) > 0 {
		var names []string
		for _, server := range servers {
			names = append(names, quoteCloud(firstNonEmptyStr(stringArg(server, "name"), stringArg(server, "id"))))
		}
		return nil, clierrors.New(clierrors.CodeUsage,
			i18n.Tf("Disk attached to Bare Metal: %s.", "Диск подключён к Bare Metal: %s.", strings.Join(names, ", ")),
			i18n.T("Detach the disk from Bare Metal before deleting it or changing VM attachments.",
				"Отключите диск от Bare Metal перед удалением или изменением подключения к ВМ."))
	}
	if err != nil {
		return nil, err
	}
	var vms []map[string]any
	for _, vm := range list {
		id, _ := vm["id"].(string)
		name, _ := vm["name"].(string)
		primary, _ := vm["primary"].(bool)
		vms = append(vms, map[string]any{"id": id, "name": name, "primary": primary})
	}
	return vms, nil
}

// diskNotReady: the attach was refused because the disk is not ready yet
// (422 "Disk has no openstack_id", CMP-15).
func diskNotReady(err error) bool {
	var se *provision.StatusError
	return errors.As(err, &se) && se.Status == http.StatusUnprocessableEntity && strings.Contains(strings.ToLower(se.Body), "openstack_id")
}

// planDiskDetach plans the detach of a disk from a VM (gate.go): the VM
// and the disk's state are read before the question (D53).
func (s *Registry) planDiskDetach(ctx context.Context, args map[string]any) (*Plan, error) {
	diskID := stringArg(args, "disk_id")
	vmRef := stringArg(args, "vm")
	if diskID == "" || vmRef == "" {
		return nil, usageErr("'disk_id' and 'vm' are required", "нужны 'disk_id' и 'vm'")
	}
	eng, err := s.authedEngine(ctx, nil)
	if err != nil {
		return nil, err
	}
	vm, err := s.resolveVM(ctx, vmRef, eng.Config.ProjectID)
	if err != nil {
		return nil, err
	}
	vmID := vm.ID
	disk, err := settledDisk(ctx, eng, diskID)
	if err != nil {
		return settlingPlan(err, diskID, "disk_detach", args)
	}
	vms, err := diskVMsForChange(disk)
	if err != nil {
		return nil, err
	}
	// A repeat (D81, D26): no VM has the disk.
	if st, _ := disk["state"].(string); st == "available" && len(vms) == 0 {
		return answered(toJSON(map[string]any{"status": "already_detached", "disk_id": diskID, "vm_id": vmID}), false), nil
	}
	if ans, refused := anotherVMsDisk(false, diskID, vmID, vms); refused {
		return answered(ans, true), nil
	}
	return &Plan{Preview: map[string]any{
		"message":     i18n.T("disk_detach detaches the disk from the VM.", "disk_detach отключает диск от ВМ."),
		"will_detach": diskChangeTarget(diskID, disk, vm, vms),
	},
		Execute: func(ctx context.Context) (string, bool) {
			r, err := eng.Cloud.DetachDisk(ctx, diskID, vmID, eng.Config.ProjectID)
			if err != nil {
				return errResult(fmt.Errorf(i18n.T("detach disk: %w", "отвязка диска: %w"), err)), true
			}
			return toJSON(map[string]any{"status": "detached", "result": r}), false
		}}, nil
}

// A global disk GET can omit the owner entirely. An explicit but invalid
// owner is not an omission. Every supplied spelling must agree.
func diskResizeProject(card map[string]any, diskID, expected string) (string, error) {
	var project string
	for _, key := range []string{"project_id", "projectId", "project"} {
		v, present := card[key]
		if !present {
			continue
		}
		if key == "project" {
			nested, _ := v.(map[string]any)
			v = nested["id"]
		}
		raw, _ := v.(string)
		id, valid := projectscope.ValidResourceID(raw)
		if !valid || raw != id || (project != "" && !projectscope.SameExactID(project, id)) {
			return "", clierrors.New(clierrors.CodeAPIError, i18n.T("The disk card has an invalid or conflicting project.", "В карточке диска указан некорректный проект или проекты не совпадают."), "")
		}
		project = projectscope.Canonical(id)
	}
	if !diskProjectMatches(card, expected) || project != "" && expected != "" && !projectscope.SameExactID(project, expected) {
		return "", notInProject(kindDisk, diskID)
	}
	return project, nil
}

// planDiskResize plans the growth of a disk in place (PUT {size}, gate.go).
// Only grows: a smaller or the same size is refused before the question;
// free-tier disks are rejected by the API.
func (s *Registry) planDiskResize(ctx context.Context, args map[string]any) (*Plan, error) {
	diskID := stringArg(args, "disk_id")
	sizeGB := intArg(args, "size_gb", 0)
	if diskID == "" {
		return nil, usageErr("'disk_id' is required", "нужен 'disk_id'")
	}
	if _, ok := args["size_gb"]; !ok {
		return nil, usageErr("'size_gb' is required (the new size, larger than the current one)", "нужен 'size_gb' — новый размер, больше текущего")
	}
	if sizeGB <= 0 {
		return nil, usageErr("size_gb must be greater than 0", "size_gb должен быть больше 0")
	}
	if sizeGB > provision.MaxDiskGB {
		return nil, usageErr("size_gb is over the disk maximum of %d GB", "size_gb больше предельного размера диска %d ГБ", provision.MaxDiskGB)
	}
	eng, err := s.authedEngine(ctx, nil)
	if err != nil {
		return nil, err
	}
	// The disk before the question: a shrink the API refuses, the same
	// size changes nothing — both failed after consent (G13-3, W5); a
	// transient state is waited for or refused (D53).
	expectedProj := firstNonEmptyStr(callProject(ctx), eng.Config.ProjectID)
	d, err := settledDisk(provision.WithExpectedProject(ctx, expectedProj), eng, diskID)
	if err != nil {
		return settlingPlan(err, diskID, "disk_resize", args)
	}
	proven, err := diskResizeProject(d, diskID, expectedProj)
	if err != nil {
		return nil, err
	}
	if proven == "" && s.projectBound {
		// admitCall has verified membership through diskOwnerKind's ListDisks.
		proven = callProject(ctx)
	}
	targetProj := firstNonEmptyStr(proven, expectedProj)
	cur, err := diskGrowth(d, diskID, sizeGB)
	if err != nil {
		return nil, err
	}
	vms, servers, vmsKnown, serversKnown := parseDiskAttachments(d)
	_, reported := d["vms"]
	if !serversKnown || (reported && !vmsKnown) {
		return nil, incompleteAttachments()
	}
	host := i18n.T("the host", "хосте")
	if len(vms) > 0 {
		host = i18n.T("the VM", "ВМ")
	} else if len(servers) > 0 {
		host = i18n.T("the Bare Metal server", "сервере Bare Metal")
	}
	note := resizedNote(d, host, len(vms) > 0)
	spec := engine.CreatePreview{Resource: engine.ResourceDiskResize, Name: diskID, Disk: &deployplan.DiskSpec{SizeGB: sizeGB}}
	if proven != "" {
		spec.ProjectID, spec.ProjectFrom = proven, engine.OriginResource
	}
	preview, err := s.completePreview(ctx, eng, spec)
	if err != nil {
		return nil, err
	}
	patch := map[string]int{"size": sizeGB}
	body, err := json.Marshal(patch)
	if err != nil {
		return nil, err
	}
	return &Plan{provenProject: proven, Preview: map[string]any{
		"message": i18n.Tf("disk_resize grows disk %s to %d GB (grow only; billable). NB: after resize you must grow the partition+filesystem on %s (e.g. growpart + resize2fs). Free-tier disks are rejected by the API.",
			"disk_resize увеличит диск %s до %d ГБ (только увеличение; платно). После этого раздел и файловую систему на %s нужно расширить (например, growpart и resize2fs). Диски бесплатного тарифа API не увеличивает.", diskID, sizeGB, host),
		"preview": preview,
	}, Transition: &TransitionBinding{
		Engine: eng, TargetProject: targetProj, Kind: "disk", CanonicalID: diskID, Snapshot: d, Patch: patch, Body: body,
		Diff:         DiffPreview{Fields: []DiffField{{i18n.T("Size (GB)", "Размер (ГБ)"), strconv.Itoa(cur), strconv.Itoa(sizeGB)}}},
		SnapshotHint: i18n.T("Check the disk with evo disk get and request a new preview before retrying.", "Проверьте диск через evo disk get и запросите новое превью перед повтором."),
		ReadSnapshot: func(ctx context.Context) (map[string]any, error) {
			fresh, err := checkedDisk(provision.WithExpectedProject(ctx, targetProj), eng.Cloud, diskID)
			if err != nil {
				return nil, err
			}
			if _, err := diskResizeProject(fresh, diskID, targetProj); err != nil {
				return nil, err
			}
			if _, err := diskGrowth(fresh, diskID, sizeGB); err != nil {
				return nil, err
			}
			return fresh, nil
		},
		Send: func(ctx context.Context, body []byte) (string, bool) {
			var d map[string]any
			var err error
			if sender, ok := eng.Cloud.(interface {
				ResizeDiskBody(context.Context, string, []byte, string) (map[string]any, error)
			}); ok {
				d, err = sender.ResizeDiskBody(ctx, diskID, body, targetProj)
			} else {
				// CloudAPI implementations without a wire transport take the typed size.
				d, err = eng.Cloud.ResizeDisk(ctx, diskID, sizeGB, targetProj)
			}
			if err != nil {
				return errResult(fmt.Errorf(i18n.T("resize disk: %w", "изменение размера диска: %w"), err)), true
			}
			return toJSON(map[string]any{"status": "resized", "disk": d, "note": note}), false
		}}}, nil
}

func diskGrowth(d map[string]any, diskID string, sizeGB int) (int, error) {
	cur, ok := numberValue(d["size"])
	if !ok || cur <= 0 || cur > provision.MaxDiskGB || cur != float64(int(cur)) {
		return 0, clierrors.New(clierrors.CodeAPIError, i18n.T("The disk card has no valid size.", "В карточке диска нет корректного размера."), i18n.T("Check the disk with evo disk get.", "Проверьте диск через evo disk get."))
	}
	switch {
	case float64(sizeGB) < cur:
		return 0, clierrors.New(clierrors.CodeUsage,
			i18n.Tf("disk %s has %v GB: disk_resize only grows it, size_gb must be larger", "у диска %s %v ГБ: disk_resize только увеличивает, size_gb должен быть больше", diskID, cur),
			i18n.T("Pass a size larger than the current one.", "Укажите размер больше текущего."))
	case float64(sizeGB) == cur:
		return 0, clierrors.New(clierrors.CodeUsage,
			i18n.Tf("disk %s already has the requested size: size_gb must be larger than the current size",
				"диск %s уже имеет запрошенный размер: size_gb должен быть больше текущего", diskID),
			i18n.T("Pass a size larger than the current one.", "Укажите размер больше текущего."))
	}
	return int(cur), nil
}

// resizedNote is the next step after disk_resize of disk (as the plan read
// it): the boot disk's device and partition are the image's; a data disk
// is another device, often with no partition (agent run of 1.7.0, c0, m1:
// the note named /dev/vda for a data disk).
func resizedNote(disk map[string]any, host string, onVM bool) string {
	if !onVM {
		return i18n.Tf("Disk grown. On %s, identify the disk and extend its partition (if present) and filesystem.",
			"Диск увеличен. На %s найдите этот диск и расширьте раздел, если он есть, и файловую систему.", host)
	}
	if boot, _ := disk["bootable"].(bool); boot {
		return i18n.T("Disk grown. On the VM grow the partition + filesystem to use it: e.g. `growpart /dev/vda 2 && resize2fs /dev/vda2`.",
			"Диск увеличен. Чтобы место стало доступно, на ВМ расширьте раздел и файловую систему: например, `growpart /dev/vda 2 && resize2fs /dev/vda2`.")
	}
	return i18n.T("Disk grown. On the VM find its device with `lsblk`, grow its partition if it has one (`growpart <device> <n>`), then its filesystem (`resize2fs` for ext4, `xfs_growfs` for XFS).",
		"Диск увеличен. На ВМ найдите его устройство через `lsblk`, расширьте раздел, если он есть (`growpart <device> <n>`), затем файловую систему (`resize2fs` для ext4, `xfs_growfs` для XFS).")
}

// planDiskDelete plans the delete of a disk by id (gate.go).
func (s *Registry) planDiskDelete(ctx context.Context, args map[string]any) (*Plan, error) {
	diskID := stringArg(args, "disk_id")
	if diskID == "" {
		return nil, usageErr("'disk_id' is required", "нужен 'disk_id'")
	}
	eng, err := s.authedEngine(ctx, nil)
	if err != nil {
		return nil, err
	}
	// A disk that is not in the project is already deleted (D26): the
	// preview asked consent for any id.
	projectID := firstNonEmptyStr(callProject(ctx), stringArg(args, "project_id"), eng.Config.ProjectID)
	disk, err := checkedDisk(provision.WithExpectedProject(ctx, projectID), eng.Cloud, diskID)
	if err != nil {
		return answered(s.deleteFailed("disk_delete", diskID, err)), nil
	}
	state := firstNonEmptyStr(strings.TrimSpace(stringArg(disk, "state")), strings.TrimSpace(stringArg(disk, "status")))
	name := stringArg(disk, "name")
	label := diskID
	if name != "" {
		label = fmt.Sprintf("%s (%s)", quoteCloud(name), diskID)
	}
	if statusGone(state) {
		return answered(s.alreadyDeletedStatus("disk_delete", "", diskID, state)), nil
	}
	if deleting := alreadyDeleting(label, state, map[string]any{"id": diskID, "name": name, "status": state}); deleting != nil {
		return deleting, nil
	}
	// Refuse deletion immediately during image and backup operations.
	switch state {
	case "reimaging", "backing_up", "image_creating":
		return nil, diskBusyError(diskID, state)
	}
	if vms, err := diskAttachedError(diskID, disk); err != nil {
		if len(vms) == 0 {
			return nil, err
		}
		return answered(errAnswer(err, map[string]any{"disk_id": diskID, "attached_vms": vms}), true), nil
	}
	preview := map[string]any{"message": i18n.Tf("disk_delete permanently destroys disk %s and its data.",
		"disk_delete безвозвратно удаляет диск %s и его данные.", diskID)}
	return &Plan{
		provenProject: stringArg(disk, "project_id"),
		provenNames:   nonEmptyStrings(stringArg(disk, "name")),
		Preview:       preview,
		Execute: func(ctx context.Context) (string, bool) {
			if err := eng.Cloud.DeleteDisk(ctx, diskID, eng.Config.ProjectID); err != nil {
				return s.deleteFailed("disk_delete", diskID, fmt.Errorf(i18n.T("delete disk: %w", "удаление диска: %w"), err))
			}
			return toJSON(map[string]any{"status": "deleted", "disk_id": diskID}), false
		}}, nil
}

// diskAttachedError refuses the delete of a disk a VM still has (D59):
// Cloud.ru answers it with 422 after consent («Primary disk can not be
// deleted without vm»), and the disk's VMs are in the GetDisk answer the
// plan reads anyway. The hint names the way out per VM: a boot disk goes
// with its VM (destroy), a data disk is detached first (disk_detach); vms
// are the VMs, for the answer's attached_vms (Decl.Untrusted). nil for a
// disk no VM has.
func diskAttachedError(diskID string, disk map[string]any) ([]map[string]any, error) {
	vms, err := diskVMsForChange(disk)
	if err != nil {
		return nil, err
	}
	var names, ways []string
	for _, vm := range vms {
		id, name, primary := vm["id"].(string), vm["name"].(string), vm["primary"].(bool)
		label := quoteCloud(firstNonEmptyStr(name, id))
		names = append(names, label)
		// A command names the VM's id only in the form of an id; another
		// VM is named in quotes, with no command («Риск», 291-2, 314).
		switch {
		case !isUUID(id) && primary:
			ways = append(ways, i18n.Tf("It is the boot disk of VM %s: it goes with the VM — whether to delete the VM, ask the person; evo vm list shows it.",
				"Это загрузочный диск ВМ %s: он уходит вместе с ВМ — удалять ли ВМ, спросите человека; ВМ показывает evo vm list.", label))
		case !isUUID(id):
			ways = append(ways, i18n.Tf("Detach it from VM %s, then delete it; evo vm list shows the VM.",
				"Отключите его от ВМ %s, затем удалите; ВМ показывает evo vm list.", label))
		case primary:
			ways = append(ways, i18n.Tf("It is the boot disk of VM %s: it goes with the VM (destroy vm_id=%s, 'evo vm delete %s') — whether to delete the VM, ask the person.",
				"Это загрузочный диск ВМ %s: он уходит вместе с ВМ (destroy vm_id=%s, 'evo vm delete %s') — удалять ли ВМ, спросите человека.", label, id, id))
		default:
			ways = append(ways, i18n.Tf("Detach it from VM %s with disk_detach disk_id=%s vm=%s ('evo disk detach %s --vm %s'), then delete it.",
				"Отключите его от ВМ %s — disk_detach disk_id=%s vm=%s ('evo disk detach %s --vm %s'), затем удалите.", label, diskID, id, diskID, id))
		}
	}
	if len(names) == 0 {
		return nil, nil
	}
	return vms, clierrors.New(clierrors.CodeUsage,
		i18n.Tf("disk %s is attached to VM %s: Cloud.ru does not delete an attached disk; nothing was deleted",
			"диск %s подключён к ВМ %s: Cloud.ru не удаляет подключённый диск; ничего не удалено", diskID, strings.Join(names, ", ")),
		strings.Join(ways, " "))
}

// diskCreatePreview is the preview of disk_create: the disk as resolved,
// the zone (by name when the call gave one), the VM it is attached to — as
// the call named it and by the id the name resolved to: two VMs may share
// a name (§6, axis 4) — and its price.
func diskCreatePreview(eng *engine.Engine, req provision.CreateDiskReq, attachTo, attachToVMID, zoneArg string) engine.CreatePreview {
	zone := &deployplan.RefSpec{ID: req.AvailabilityZoneID}
	if zoneArg != "" && !looksUUID(zoneArg) {
		zone.Name = zoneArg
	}
	p := engine.CreatePreview{Resource: engine.ResourceDisk, Name: req.Name,
		ProjectID: req.ProjectID, ProjectFrom: eng.Config.ProjectOrigin, Zone: zone,
		Disk: &deployplan.DiskSpec{SizeGB: req.Size, Type: firstNonEmptyStr(req.DiskTypeName, req.DiskTypeID), TypeID: req.DiskTypeID}}
	p.Add("attach_to", attachTo)
	p.Add("attach_to_vm_id", attachToVMID)
	p.Price()
	return p
}

// diskCreated is the answer of disk_create without attach_to: created for
// a disk the platform made available, as before — the disk is waited for
// as the attach waits for it, within the limit of the call; one still
// being made at the limit is creating, with its state and disk_list of
// that disk as the next step; one the platform failed to make is its
// refusal, with the disk's id (CLAUDE.md §6, axis 2; Астра #1814: the
// answer said created, its disk creating; «Риск» conclusion 227). The
// outcome is the wait's: a read after it that names the disk otherwise —
// not available, or no disk — does not make created say creating (Астра
// #1854). A wait the caller cancelled is INTERRUPTED (D69), with the disk's
// id and the same next step. A state of the cloud in a text of evo is
// quoted (quoteCloud).
func diskCreated(ctx context.Context, eng *engine.Engine, res, disk map[string]any, projectID string) (string, bool) {
	id, _ := disk["id"].(string)
	st := diskState(disk)
	cancelled := false
	if !strings.EqualFold(st, "available") {
		_, err := waitDiskAvailable(ctx, eng, id, projectID)
		var lim *diskAtLimit
		var failed *diskFailed
		switch {
		case errors.As(err, &lim):
			st = lim.state
			lim.reads.put(res)
		case errors.As(err, &failed):
			res["status"] = "failed"
			res["disk_id"] = id
			// The id in a command only in the form of an id (291-2, 314).
			hint := i18n.T("disk_list shows it; whether to delete it (disk_delete) — ask the person.",
				"Диск показывает disk_list; удалять ли его (disk_delete) — спросите человека.")
			if isUUID(id) {
				hint = i18n.Tf("disk_list ids=[%s] shows it; whether to delete it (disk_delete) — ask the person.",
					"Диск показывает disk_list ids=[%s]; удалять ли его (disk_delete) — спросите человека.", id)
			}
			return errAnswer(clierrors.Wrap(clierrors.CodeAPIError,
				i18n.Tf("Cloud.ru did not make disk %s: %v", "Cloud.ru не создал диск %s: %v", quoteCloud(id), err),
				hint, err), res), true
		case err != nil:
			// Not available by the end of the wait: still being made.
			cancelled = errors.Is(err, context.Canceled)
		default:
			// The disk as it is now, when the read names it available;
			// else the create's answer, with its id (axis 3) and the
			// state the wait saw.
			d, e := eng.Cloud.GetDisk(ctx, id)
			// An empty optional read adds nothing to the confirmed list
			// result. Never use a non-empty card without proving its ID.
			if e == nil && len(d) != 0 {
				if err := validateDiskCard(d, id, callProject(ctx)); err != nil {
					return diskRecheckFailed(res, id, err)
				}
			}
			if e == nil && strings.EqualFold(diskState(d), "available") {
				res["disk"] = d
			} else {
				was := maps.Clone(disk)
				delete(was, "status")
				was["state"] = "available"
				res["disk"] = was
			}
			return toJSON(res), false
		}
	}
	if !strings.EqualFold(st, "available") {
		known := st != ""
		if !known {
			st = "unknown"
		}
		res["status"] = "creating"
		if st == "unknown" {
			res["status"] = "waiting"
		}
		res["disk_id"] = id
		res["disk_state"] = st
		// The cloud's state is quoted, "unknown" too; none is evo's own
		// word, not in quotes, so the two read apart (Астра #2176).
		word := quoteCloud(st)
		if !known {
			word = i18n.T("in an unknown state", "в неизвестном состоянии")
		}
		// The id in a command only in the form of an id (291-2, 314).
		res["next"] = i18n.Tf("Disk %s is %s: the platform has not made it available yet. disk_list shows its state.",
			"Диск %s — %s: платформа ещё не сделала его доступным. Состояние показывает disk_list.", quoteCloud(id), word)
		if isUUID(id) {
			res["next"] = i18n.Tf("Disk %s is %s: the platform has not made it available yet. disk_list ids=[%s] shows its state.",
				"Диск %s — %s: платформа ещё не сделала его доступным. Состояние показывает disk_list ids=[%s].", quoteCloud(id), word, id)
		}
		nextStep(res, "disk_list", listByIDArgs(id))
	}
	if cancelled {
		return errAnswer(fmt.Errorf(i18n.T("%s: %w", "%s: %w"), i18n.Tf("disk %s: the wait was cancelled, the platform goes on making it",
			"диск %s: ожидание прервано, платформа продолжает создание", quoteCloud(id)), context.Canceled), res), true
	}
	return toJSON(res), false
}

// diskState is the state of a disk as its card names it: state, else
// status.
func diskState(d map[string]any) string {
	if st, _ := d["state"].(string); st != "" {
		return st
	}
	st, _ := d["status"].(string)
	return st
}

func diskRecheckFailed(res map[string]any, id string, err error) (string, bool) {
	delete(res, "disk")
	res["status"] = "partial"
	res["disk_id"] = id
	nextStep(res, "disk_list", listByIDArgs(id))
	return errAnswer(err, res), true
}
