// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/shatim-ops/evo-cli/internal/deployplan"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/images"
	"github.com/shatim-ops/evo-cli/internal/pager"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

// resolveZoneID turns a zone name or UUID into a zone UUID, falling back to the
// configured region when ref is empty.
func (s *Registry) resolveZoneID(ctx context.Context, ref, fallback string) (string, error) {
	if ref == "" {
		return fallback, nil
	}
	if looksUUID(ref) {
		return ref, nil
	}
	eng, err := s.authedEngine(ctx, nil)
	if err != nil {
		return "", err
	}
	zones, err := eng.Cloud.ListAvailabilityZones(ctx)
	if err != nil {
		return "", err
	}
	for _, z := range zones {
		if z.Name == ref {
			return z.ID, nil
		}
	}
	return "", fmt.Errorf(i18n.T("zone %q not found", "зона %q не найдена"), ref)
}

// zoneOfDisk returns the availability zone UUID the given disk lives in.
func (s *Registry) zoneOfDisk(ctx context.Context, eng *engine.Engine, diskID string) (string, error) {
	disks, err := eng.Cloud.ListDisks(ctx, eng.Config.ProjectID)
	if err != nil {
		return "", err
	}
	for _, d := range disks {
		if id, _ := d["id"].(string); id != diskID {
			continue
		}
		if az, ok := d["availability_zone"].(map[string]any); ok {
			if zid, _ := az["id"].(string); zid != "" {
				return zid, nil
			}
		}
		return "", fmt.Errorf(i18n.T("disk %s reports no availability zone; pass 'zone' explicitly", "у диска %s не указана зона доступности; передайте 'zone'"), diskID)
	}
	return "", fmt.Errorf(i18n.T("disk %s not found in project %s", "диск %s не найден в проекте %s"), diskID, eng.Config.ProjectID)
}

// planImageCreate plans a VM image built from a bootable disk — the last step of
// producing a distributable image (e.g. a Marketplace product). The source disk
// must be bootable AND detached: power the VM off, disk_detach, wait for state
// "available". A stopped-but-attached disk is refused with
// invalid_disk_state_to_create_image.
// Mutation + storage cost: requires confirmed=true.
func (s *Registry) planImageCreate(ctx context.Context, args map[string]any) (*Plan, error) {
	name := stringArg(args, "name")
	diskID := stringArg(args, "disk_id")
	if name == "" || diskID == "" {
		return answered(usageT("'name' and 'disk_id' are required", "нужны 'name' и 'disk_id'"), true), nil
	}
	if err := provision.ValidName(i18n.T("image", "образа"), name); err != nil {
		return nil, err
	}
	req := provision.CreateImageReq{
		Name:             name,
		DisplayName:      stringArg(args, "display_name"),
		Description:      stringArg(args, "description"),
		DiskID:           diskID,
		MinCPU:           intArg(args, "min_cpu", 0),
		MinRAM:           intArg(args, "min_ram", 0),
		MinDisk:          intArg(args, "min_disk", 0),
		UserDataTemplate: stringArg(args, "user_data_template"),
	}

	// image_metadata declares the fields a buyer fills in when creating a VM;
	// accepted as a JSON array so the caller can pass the full field spec.
	if raw, ok := args["image_metadata"]; ok && raw != nil {
		// A malformed argument is the caller's (USAGE), not the API's
		// (release audit, A-003).
		blob, err := json.Marshal(raw)
		if err != nil {
			return answered(usageResult(fmt.Errorf(i18n.T("image_metadata: %w", "image_metadata: %w"), err)), true), nil
		}
		if err := json.Unmarshal(blob, &req.ImageMetadata); err != nil {
			return answered(usageResult(fmt.Errorf(i18n.T("image_metadata must be an array of field objects: %w", "image_metadata должен быть массивом объектов полей: %w"), err)), true), nil
		}
	}

	// The zone is resolved below, before the question: will_create and the
	// preview name the zone the image goes to — the one asked for, the
	// configured one or the source disk's — not a rule ("configured
	// region" was wrong whenever no region is configured, and this preview
	// is what an operator approves a paid action on).
	zoneRef := stringArg(args, "zone")
	eng, err := s.authedEngine(ctx, nil)
	if err != nil {
		return nil, err
	}
	req.ProjectID = eng.Config.ProjectID
	// The project's own images (private): a name taken before the call is
	// refused before the question (D49), so a lost answer's image found by
	// the name is the call's own. A catalogue image of the same name is not
	// the project's and takes no name of it.
	list := func(ctx context.Context) ([]map[string]any, error) {
		imgs, err := eng.Cloud.ListImagesInProject(provision.WithCompleteList(ctx), req.ProjectID)
		listed := make([]map[string]any, 0, len(imgs))
		for _, im := range imgs {
			if im == nil {
				return nil, pager.Incomplete(i18n.T("an image in the list is null", "элемент списка образов пуст"))
			}
			if images.IsProjectPrivate(im) {
				listed = append(listed, map[string]any{"id": im.ID, "name": im.Name, "status": im.Status})
			}
		}
		return namedResources(listed, err)
	}
	if ans, refused := nameFree(ctx, list, i18n.T("image", "образ"), name, "image_list type=private"); refused {
		return answered(ans, true), nil
	}
	// The zone, resolved before the question so that a zone that is not
	// there is refused before it (class D15, P-Z1): the one asked for, else
	// the configured one by its UUID or its name (resolveVMZone, as a
	// VM's), else the source disk's — an image belongs in the zone of the
	// disk it is made from; without that the request went out with an
	// empty availability_zone_id and the platform answered 422.
	zoneName := zoneRef
	if zoneRef == "" {
		zone, _, err := resolveVMZone(ctx, eng)
		if err != nil {
			return nil, err
		}
		if zone != nil {
			zoneName = zone.Name
		}
	}
	fallback := eng.Config.Region
	if zoneRef == "" && fallback == "" {
		fallback, err = s.zoneOfDisk(ctx, eng, diskID)
		if err != nil {
			return nil, err
		}
	}
	zoneID, err := s.resolveZoneID(ctx, zoneRef, fallback)
	if err != nil {
		return nil, err
	}
	req.AvailZones = []provision.ImageAZTarget{{AvailabilityZoneID: zoneID}}
	imgPreview := willPreview(engine.ResourceImage, name, firstNonEmptyStr(zoneName, zoneID), withCloudInit(args, req.UserDataTemplate != ""), []string{"disk_id", "min_cpu", "min_ram", "min_disk", "has_user_data_template"})
	imgPreview.Zone = &deployplan.RefSpec{ID: zoneID, Name: firstNonEmptyStr(zoneName, zoneID)}
	preview := map[string]any{
		"message": i18n.T("image_create makes a billable image from a disk.",
			"image_create создаёт платный образ из диска."),
		"preview": imgPreview,
		"will_create": map[string]any{
			"name": name, "from_disk": diskID,
			"zone":    firstNonEmptyStr(zoneRef, zoneName, zoneID),
			"min_cpu": req.MinCPU, "min_ram": req.MinRAM, "min_disk": req.MinDisk,
			"has_user_data_template": req.UserDataTemplate != "",
			"metadata_fields":        len(req.ImageMetadata),
		},
	}
	return &Plan{createProject: eng.Config.ProjectID, Preview: preview, Execute: func(ctx context.Context) (string, bool) {

		img, err := eng.Cloud.CreateImage(ctx, req)
		// Cloud-init and metadata defaults can carry credentials. Also mask
		// credentials echoed in arbitrary nested fields of the receipt.
		delete(img, "user_data_template")
		delete(img, "userDataTemplate")
		for _, field := range []string{"image_metadata", "imageMetadata"} {
			rows, _ := img[field].([]any)
			for _, row := range rows {
				item, _ := row.(map[string]any)
				delete(item, "default_value")
				delete(item, "defaultValue")
			}
		}
		// A public default can be part of a name, a UUID or even the JSON
		// syntax. Only declared secrets should mask echoes elsewhere.
		var extra []string
		for _, field := range req.ImageMetadata {
			if field.Sensitive && field.DefaultValue != "" {
				extra = append(extra, field.DefaultValue)
			}
		}
		extra = append(extra, httpretry.ActiveSecretsFromContext(ctx)...)
		img = clierrors.SanitizeCloudReceipt(img, extra...)
		id, ok := validCloudUUID(stringArg(img, "id"))
		if err != nil || !ok {
			if err == nil {
				err = noID("image")
			}
			return lostCreate(ctx, "image_create", list, i18n.T("image", "образ"), name, nil, "image_get id", fmt.Errorf(i18n.T("create image: %w", "создание образа: %w"), err))
		}
		img["id"] = id
		out := map[string]any{
			"status": "building",
			"image":  img,
			"note": i18n.T("Image build is queued, not finished: it runs at roughly 0.7 GB per minute. "+
				"Poll image_get until it reports ready=true before booting from it.",
				"Сборка образа поставлена в очередь и ещё не завершена: она идёт со скоростью примерно 0,7 ГБ в минуту. "+
					"Прежде чем создавать из образа ВМ, дождитесь ready=true в evo image get."),
		}
		nextStep(out, "image_get", map[string]any{"image_id": id})
		return toJSON(out), false
	}}, nil
}

// floatingIPFor is the floating IP of the project ref names by address or
// id, once a call: the layer of intents resolves it before the plan of
// fip_attach does (idArg.party).
func floatingIPFor(ctx context.Context, eng *engine.Engine, ref string) (*provision.FloatingIP, error) {
	return onceACall(ctx, "fip\x00"+ref+"\x00"+eng.Config.ProjectID, func() (*provision.FloatingIP, error) {
		fips, err := eng.Cloud.ListFloatingIPs(ctx, eng.Config.ProjectID)
		if err != nil {
			return nil, fmt.Errorf(i18n.T("list floating ips: %w", "список floating IP: %w"), err)
		}
		for _, f := range fips {
			if f.ID == ref || f.IPAddress == ref {
				return f, nil
			}
		}
		return nil, fmt.Errorf(i18n.T("floating IP %q not found", "floating IP %q не найден"), ref)
	})
}

// planFipAttach plans fip_attach, which binds an existing free floating IP
// to a VM's primary interface. Needed whenever a VM ends up without a
// public address — e.g. when provisioning from a large custom image takes
// longer than the provision wizard's wait and it returns before assigning
// one. The floating IP, the VM and its interface are found before the
// question (D35): one that is not there is refused then, not after consent
// (W6, G13-3).
func (s *Registry) planFipAttach(ctx context.Context, args map[string]any) (*Plan, error) {
	fipRef := stringArg(args, "fip")
	vmRef := stringArg(args, "vm")
	if fipRef == "" || vmRef == "" {
		return nil, usageErr("'fip' (address or UUID) and 'vm' (name or UUID) are required", "нужны 'fip' (адрес или UUID) и 'vm' (имя или UUID)")
	}
	eng, err := s.authedEngine(ctx, nil)
	if err != nil {
		return nil, err
	}
	pid := eng.Config.ProjectID

	// Resolve the floating IP by address or UUID, and refuse one already in use.
	fip, err := floatingIPFor(ctx, eng, fipRef)
	if err != nil {
		return nil, err
	}
	if fip.OnNATGateway() {
		return nil, fmt.Errorf(i18n.T("floating IP %q belongs to a SNAT gateway and cannot be attached to a VM", "floating IP %q принадлежит SNAT-шлюзу, к ВМ его не привязать"), fipRef)
	}
	fipID, fipName := fip.ID, fip.Name

	// Find the VM's primary interface — that is what the address binds to.
	vm, err := s.resolveVM(ctx, vmRef, pid)
	if err != nil {
		return nil, err
	}
	vmID := vm.ID
	detail, err := vmDetailForChange(ctx, eng, vmID)
	if err != nil {
		return nil, fmt.Errorf(i18n.T("get vm detail: %w", "данные ВМ: %w"), err)
	}
	ifaces := detail.Interfaces
	if detail.InterfacesUnknown {
		listed, err := eng.Cloud.ListInterfaces(ctx, pid)
		if err != nil {
			return nil, fmt.Errorf(i18n.T("list interfaces: %w", "список интерфейсов: %w"), err)
		}
		ifaces, err = vmInterfacesFromList(listed, vmID)
		if err != nil {
			return nil, err
		}
	}
	for _, itf := range ifaces {
		if strings.TrimSpace(itf.ID) == "" {
			return nil, clierrors.New(clierrors.CodeAPIError,
				i18n.T("VM interface entry is missing an id", "в описании интерфейса ВМ отсутствует id"),
				"")
		}
	}
	ifaceID, ifaceName := "", ""
	for _, itf := range ifaces {
		if itf.Primary {
			ifaceID, ifaceName = strings.TrimSpace(itf.ID), itf.Name
			break
		}
	}
	if ifaceID == "" && len(ifaces) > 0 {
		ifaceID, ifaceName = strings.TrimSpace(ifaces[0].ID), ifaces[0].Name
	}
	if ifaceID == "" {
		return nil, usageErr("VM %s has no interface to attach to", "у ВМ %s нет интерфейса для привязки", vmRef)
	}
	// The address and the VM as they are (FB130-1): the address already
	// this VM's is the answer of a repeat (D26); one that is not free, or a
	// VM with an address of its own, is refused before the question — the
	// attach after consent failed or moved the address off another VM.
	vmIP, vmFIPID := (&provision.VMDetail{Interfaces: ifaces}).AttachedFloatingIP()
	if vmFIPID == fipID || fip.BoundTo(vmID) {
		return answered(toJSON(map[string]any{"status": "already_attached", "floating_ip": fip.IPAddress,
			"floating_ip_id": fipID, "vm_id": vmID}), false), nil
	}
	if !fip.Available() {
		hint := i18n.T("Take a free address from list_floating_ips (available: true).",
			"Возьмите свободный адрес из list_floating_ips (available: true).")
		if fip.Bound() {
			return nil, clierrors.New(clierrors.CodeUsage,
				i18n.Tf("floating IP %s is bound to another VM; nothing was attached", "floating IP %s привязан к другой ВМ; ничего не привязано", fip.IPAddress),
				hint+" "+i18n.T("Or detach this one from its VM first.", "Или сначала отвяжите этот от его ВМ."))
		}
		return nil, clierrors.New(clierrors.CodeUsage,
			i18n.Tf("floating IP %s is not free (state %s); nothing was attached", "floating IP %s не свободен (состояние %s); ничего не привязано", fip.IPAddress, quoteCloud(fip.EffectiveState())),
			hint)
	}
	if vmIP != "" {
		return nil, clierrors.New(clierrors.CodeUsage,
			i18n.Tf("VM %s already has floating IP %s; nothing was attached", "у ВМ %s уже есть floating IP %s; ничего не привязано", vmRef, vmIP),
			i18n.T("A VM takes one floating IP: release or detach the one it has first.", "У ВМ один floating IP: сначала освободите или отвяжите тот, что есть."))
	}

	// The API rejects an empty name ("Value should have at least 1 item"), so
	// fall back to the address's existing name, then to the VM's.
	name := fipName
	if name == "" {
		name = provision.FitName("fip-"+detail.Name, "")
	}
	willAttach := map[string]any{"fip": fipRef, "vm": vmRef, "vm_id": vmID, "interface_id": ifaceID, "name": name}
	if ifaceName != "" {
		willAttach["interface_name"] = ifaceName
	}
	return &Plan{
		Preview: map[string]any{
			"message": i18n.T("fip_attach gives the VM a public address.",
				"fip_attach даёт ВМ публичный адрес."),
			// The VM by the id its name resolved to too: two VMs may share a
			// name (§6, axis 4).
			"will_attach": willAttach,
		},
		Execute: func(ctx context.Context) (string, bool) {
			verifyCard := func(card *provision.FloatingIP) error {
				if card == nil {
					return clierrors.New(clierrors.CodeAPIError,
						i18n.Tf("attach floating IP %s: attachment to VM %s could not be confirmed",
							"привязка floating IP %s: не удалось подтвердить привязку к ВМ %s",
							quoteCloud(fipID), quoteCloud(vmID)),
						"")
				}
				if strings.TrimSpace(card.ID) != "" && !provision.SameFloatingIPID(card.ID, fipID) {
					return clierrors.New(clierrors.CodeAPIError,
						i18n.Tf("attach floating IP %s: cloud returned unexpected floating IP %s",
							"привязка floating IP %s: облако вернуло неожиданный floating IP %s",
							quoteCloud(fipID), quoteCloud(card.ID)),
						"")
				}
				if card.OnNATGateway() || !card.OwnerRefsConsistentWithVM(vmID) || card.BoundElsewhere(vmID, ifaceID) {
					return clierrors.New(clierrors.CodeAPIError,
						i18n.Tf("attach floating IP %s: floating IP is bound to another resource, not VM %s",
							"привязка floating IP %s: floating IP привязан к другому ресурсу, а не к ВМ %s",
							quoteCloud(fipID), quoteCloud(vmID)),
						"")
				}
				if !card.ConfirmedOnVM(fipID, vmID, ifaceID) {
					return clierrors.New(clierrors.CodeAPIError,
						i18n.Tf("attach floating IP %s: attachment to VM %s was not confirmed (state %s)",
							"привязка floating IP %s: привязка к ВМ %s не подтверждена (состояние %s)",
							quoteCloud(fipID), quoteCloud(vmID), quoteCloud(card.EffectiveState())),
						"")
				}
				return nil
			}
			writeCtx := httpretry.NoStatusRetries(httpretry.Once(ctx))
			res, err := eng.Cloud.AttachFloatingIP(writeCtx, fipID, pid, ifaceID, name)
			if err != nil {
				return errResult(fmt.Errorf(i18n.T("attach floating ip: %w", "привязка floating IP: %w"), err)), true
			}
			// A PUT can return an incomplete card or an attachment in progress.
			// Contradictions are final even when the state is transitional.
			pending := func(card *provision.FloatingIP) bool {
				missingID := strings.TrimSpace(card.ID) == ""
				if (!missingID && !provision.SameFloatingIPID(card.ID, fipID)) || card.BoundElsewhere(vmID, ifaceID) {
					return false
				}
				switch strings.ToLower(card.EffectiveState()) {
				case "", "updating", "pending", "attaching", "creating", "in_progress":
					return true
				case "active", "in_use":
					return missingID || !card.Bound()
				}
				return false
			}
			if res == nil || pending(res) {
				pollCtx, cancel := callCtx(ctx)
				defer cancel()
				_, gerr := provision.PollRead(pollCtx, httpretry.DefaultBackoff, nil, func(readCtx context.Context) (bool, error) {
					cur, err := eng.Cloud.GetFloatingIP(readCtx, fipID)
					if err != nil {
						return false, err
					}
					res = cur
					return cur == nil || !pending(cur), nil
				})
				if gerr != nil {
					return errResult(clierrors.Wrap(clierrors.CodeAPIError,
						i18n.Tf("attach floating IP %s: attachment could not be confirmed by control read: %v",
							"привязка floating IP %s: не удалось подтвердить привязку контрольным чтением: %v",
							quoteCloud(fipID), gerr),
						"", gerr)), true
				}
			}
			if verr := verifyCard(res); verr != nil {
				return errResult(verr), true
			}
			out := map[string]any{"status": "attached", "floating_ip": res, "vm_id": vmID, "interface_id": ifaceID}
			// The interface's name, read with the VM (Линия CLI).
			if ifaceName != "" {
				out["interface_name"] = ifaceName
			}
			return toJSON(out), false
		},
	}, nil
}

// vmInterfacesFromList extracts a VM's interfaces from a complete project
// interface list. If any listed interface omitted its vm field (VMUnknown),
// ownership is incomplete and the lookup fails closed with API_ERROR.
func vmInterfacesFromList(listed []*provision.Interface, vmID string) ([]provision.VMInterface, error) {
	target := strings.TrimSpace(vmID)
	var out []provision.VMInterface
	for _, in := range listed {
		if in == nil {
			continue
		}
		if in.VMUnknown {
			return nil, clierrors.New(clierrors.CodeAPIError,
				i18n.T("interface list omitted VM ownership; cannot determine VM interfaces", "в списке интерфейсов отсутствует привязка к ВМ; не удалось определить интерфейсы ВМ"),
				"")
		}
		if in.VM == nil || !strings.EqualFold(strings.TrimSpace(in.VM.ID), target) {
			continue
		}
		out = append(out, provision.VMInterface{
			ID:         strings.TrimSpace(in.ID),
			Name:       in.Name,
			IPAddress:  in.IPAddress,
			Type:       in.Type,
			Primary:    in.Primary != nil && *in.Primary,
			State:      in.State,
			FloatingIP: in.FloatingIP,
		})
	}
	return out, nil
}

// zoneStates maps each zone name to the image's build state there.
func zoneStates(img *provision.ImageDetail) map[string]string {
	states := make(map[string]string, len(img.AvailZones))
	for _, az := range img.AvailZones {
		name := az.AvailabilityZoneName
		if name == "" {
			name = az.AvailabilityZoneID
		}
		states[name] = az.State
	}
	return states
}

// A single zone being removed does not mean the whole image is going away.
func unanimousImageState(zones []provision.ImageAvailZone) string {
	if len(zones) == 0 {
		return ""
	}
	state := strings.TrimSpace(zones[0].State)
	for _, zone := range zones[1:] {
		if !strings.EqualFold(state, strings.TrimSpace(zone.State)) {
			return ""
		}
	}
	return state
}

// planImageDelete plans the removal of an image (gate.go).
func (s *Registry) planImageDelete(ctx context.Context, args map[string]any) (*Plan, error) {
	imageID := stringArg(args, "image_id")
	if imageID == "" {
		return nil, usageErr("'image_id' is required", "нужен 'image_id'")
	}
	eng, err := s.authedEngine(ctx, nil)
	if err != nil {
		return nil, err
	}
	// An image that is not there is already deleted (D26).
	img, err := eng.Cloud.GetImage(ctx, imageID)
	if err != nil {
		return answered(s.deleteFailed("image_delete", imageID, err)), nil
	}
	if img == nil {
		return nil, pager.Incomplete(i18n.T("the image card is missing", "нет карточки образа"))
	}
	// A shared catalogue entry can carry its publisher's project_id.
	// Recheck the fresh card even on a confirmed call (H9).
	if s.projectBound && (!images.IsProjectPrivate(images.FromDetail(img)) ||
		!projectscope.SameExactID(img.ID, imageID) || !projectscope.SameExactID(img.ProjectID, eng.Config.ProjectID) ||
		!projectscope.SameExactID(img.ProjectID, callProject(ctx))) {
		return nil, notInProject(kindImage, imageID)
	}
	preview := map[string]any{"message": i18n.T("image_delete permanently removes the image. VMs already running keep working, but no new VM can be created from it.",
		"image_delete безвозвратно удаляет образ. Уже работающие ВМ продолжат работать, но новую ВМ из него не создать."),
		"will_delete": map[string]any{"image_id": imageID},
	}
	p := &Plan{provenProject: img.ProjectID, provenNames: nonEmptyStrings(img.Name), Preview: preview, Execute: func(ctx context.Context) (string, bool) {
		if err := eng.Cloud.DeleteImage(ctx, imageID, eng.Config.ProjectID); err != nil {
			return s.deleteFailed("image_delete", imageID, fmt.Errorf(i18n.T("delete image: %w", "удаление образа: %w"), err))
		}
		out := map[string]any{"status": "deleted", "image_id": imageID}
		cloudText(out, "image_id")
		return toJSON(out), false
	}}
	return s.deleteWithState("image_delete", imageID, p, img.State, img.Status, unanimousImageState(img.AvailZones)), nil
}

// withCloudInit is args with has_user_data_template: whether the image
// carries a cloud-init template, which a VM booted from it runs. The
// preview names it, as the answer's will_create does (§6, axis 4).
func withCloudInit(args map[string]any, has bool) map[string]any {
	out := make(map[string]any, len(args)+1)
	for k, v := range args {
		out[k] = v
	}
	out["has_user_data_template"] = has
	return out
}
