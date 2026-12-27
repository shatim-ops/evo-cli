// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"fmt"
	"strings"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

// On a bound server the registry has already found the disk in the
// admitted project's list. Verify the identity again on the global GET.
func (s *Registry) handleDiskGet(ctx context.Context, args map[string]any) (string, bool) {
	id := stringArg(args, "disk_id")
	if id == "" {
		return usageT("disk_id is required", "нужен disk_id"), true
	}
	expectedProject := callProject(ctx)
	if s.projectBound && expectedProject == "" {
		return errResult(clierrors.ProjectRequired()), true
	}
	eng, err := s.authedEngine(ctx, nil)
	if err != nil {
		return errResult(err), true
	}
	raw, err := checkedDisk(provision.WithExpectedProject(ctx, firstNonEmptyStr(expectedProject, eng.Config.ProjectID)), eng.Cloud, id)
	if err != nil {
		return errResult(err), true
	}
	return toJSON(projectDiskCard(raw, id)), false
}

func diskCardMatches(card map[string]any, id, expectedProject string) bool {
	return validateDiskCard(card, id, expectedProject) == nil
}

// A successful GET alone cannot establish which disk the card describes.
func validateDiskCard(card map[string]any, id, expectedProject string) error {
	if !diskProjectMatches(card, expectedProject) {
		return notInProject(kindDisk, id)
	}
	if !projectscope.SameExactID(stringArg(card, "id"), id) {
		return clierrors.New(clierrors.CodeAPIError, i18n.T("The disk card did not identify the requested disk.", "В карточке диска нет запрошенного ID."), "")
	}
	return nil
}

func diskProjectMatches(card map[string]any, expectedProject string) bool {
	if expectedProject == "" {
		return true
	}
	if value := card["project_id"]; value != nil && value != "" && !projectscope.SameExactID(stringArg(card, "project_id"), expectedProject) {
		return false
	}
	if card["project"] == nil {
		return true
	}
	project, ok := card["project"].(map[string]any)
	if !ok {
		return false
	}
	if project["id"] == nil {
		return true
	}
	pid, ok := project["id"].(string)
	return ok && (pid == "" || projectscope.SameExactID(pid, expectedProject))
}

// fieldNotReported explains an unknown fact without including the cloud value.
func fieldNotReported(check string) map[string]any {
	return map[string]any{"check": check, "reason": "not_reported", "why": i18n.T(
		"The resource card omitted this field or returned it in an unexpected format.",
		"В карточке ресурса это поле отсутствует или передано в неожиданном формате.")}
}

func projectDiskCard(raw map[string]any, id string) map[string]any {
	out := map[string]any{"id": id}
	var missing []map[string]any
	unknown := func(path string) { missing = append(missing, fieldNotReported(path)) }
	putString := func(dst map[string]any, key, prefix string, value any) {
		if v, ok := value.(string); ok {
			dst[key] = v
		} else {
			unknown(prefix + key)
		}
	}
	putFlag := func(dst, src map[string]any, key, prefix string) {
		if v, ok := src[key].(bool); ok {
			dst[key] = v
		} else {
			unknown(prefix + key)
		}
	}
	for _, k := range []string{"name", "state", "serial_id"} {
		putString(out, k, "", raw[k])
	}
	putString(out, "disk_type", "", nested(raw, "disk_type", "name"))
	putString(out, "zone", "", nested(raw, "availability_zone", "name"))
	if size, ok := numberValue(raw["size"]); ok {
		out["size_gb"] = size
	} else {
		unknown("size_gb")
	}
	for _, k := range []string{"bootable", "encrypted", "readonly", "shared"} {
		putFlag(out, raw, k, "")
	}
	vms, servers, vmsKnown, serversKnown := diskAttachmentInventory(raw)
	if vmsKnown {
		rows := make([]map[string]any, 0, len(vms))
		for i, vm := range vms {
			row := map[string]any{}
			prefix := fmt.Sprintf("vms[%d].", i)
			for _, k := range []string{"id", "name", "state"} {
				putString(row, k, prefix, vm[k])
			}
			putFlag(row, vm, "primary", prefix)
			rows = append(rows, row)
		}
		out["vms"] = rows
	} else {
		unknown("vms")
	}
	projectDiskServers(out, servers, serversKnown, &missing)
	if len(missing) != 0 {
		out["not_checked"] = missing
	}
	return out
}

// Legacy responses omit servers (default []). An omitted VM list stays
// unknown even if the disk state permits a change.
func parseDiskAttachments(disk map[string]any) (vms, servers []map[string]any, vmsKnown, serversKnown bool) {
	parse := func(value any) ([]map[string]any, bool) {
		items, ok := value.([]any)
		if !ok {
			return nil, false
		}
		rows := make([]map[string]any, 0, len(items))
		for _, item := range items {
			row, ok := item.(map[string]any)
			id, _ := row["id"].(string)
			if !ok || strings.TrimSpace(id) == "" {
				return nil, false
			}
			rows = append(rows, row)
		}
		return rows, true
	}
	serversKnown = true
	if value, ok := disk["servers"]; ok {
		servers, serversKnown = parse(value)
	}
	vms, vmsKnown = parse(disk["vms"])
	return
}

// A structurally valid pair of empty lists cannot account for an in-use
// disk. Reads, VM changes and backup pricing need a complete inventory.
// Growing the disk does not require identifying its host.
func diskAttachmentInventory(disk map[string]any) (vms, servers []map[string]any, vmsKnown, serversKnown bool) {
	vms, servers, vmsKnown, serversKnown = parseDiskAttachments(disk)
	if strings.TrimSpace(diskState(disk)) == "in_use" && len(vms) == 0 && len(servers) == 0 {
		vmsKnown = false
	}
	return
}

// diskAttachments verifies the inventory for both changes and backup pricing.
// Legacy free disks may omit vms. Keep proven server attachments even when
// the VM list is unknown so VM-only operations can explain the refusal.
func diskAttachments(disk map[string]any) (vms, servers []map[string]any, err error) {
	vms, servers, vmsKnown, serversKnown := diskAttachmentInventory(disk)
	if !serversKnown {
		return nil, nil, incompleteAttachments()
	}
	if !vmsKnown {
		if _, reported := disk["vms"]; reported || strings.TrimSpace(diskState(disk)) != "available" || len(servers) != 0 {
			return nil, servers, incompleteAttachments()
		}
	}
	return vms, servers, nil
}

func projectDiskServers(out map[string]any, servers []map[string]any, known bool, missing *[]map[string]any) {
	if !known {
		*missing = append(*missing, fieldNotReported("servers"))
		return
	}
	if servers == nil {
		return
	}
	rows := make([]map[string]any, 0, len(servers))
	for i, server := range servers {
		row := map[string]any{"id": server["id"]}
		if name, ok := server["name"].(string); ok {
			row["name"] = name
		} else {
			*missing = append(*missing, fieldNotReported(fmt.Sprintf("servers[%d].name", i)))
		}
		rows = append(rows, row)
	}
	out["servers"] = rows
}

func incompleteAttachments() error {
	return clierrors.New(clierrors.CodeAPIError, i18n.T("Cannot determine disk attachments from the disk card.", "По карточке диска невозможно определить его подключения."), "")
}

// checkedDisk validates each read, including the one after a transient state.
func checkedDisk(ctx context.Context, cloud provision.CloudAPI, id string) (map[string]any, error) {
	card, err := cloud.GetDisk(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := validateDiskCard(card, id, callProject(ctx)); err != nil {
		return nil, err
	}
	return card, nil
}
