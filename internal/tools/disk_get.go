// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"fmt"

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
	raw, err := eng.Cloud.GetDisk(provision.WithExpectedProject(ctx, firstNonEmptyStr(expectedProject, eng.Config.ProjectID)), id)
	if err != nil {
		return errResult(err), true
	}
	if err := validateDiskCard(raw, id, expectedProject, true); err != nil {
		return errResult(err), true
	}
	return toJSON(projectDiskCard(raw, id)), false
}

func diskCardMatches(card map[string]any, id, expectedProject string) bool {
	return validateDiskCard(card, id, expectedProject, true) == nil
}

// Older mutation endpoints can omit id. A reported ID must always agree,
// and a read used as proof of identity must include it.
func validateDiskCard(card map[string]any, id, expectedProject string, requireID bool) error {
	if !diskProjectMatches(card, expectedProject) {
		return notInProject(kindDisk, id)
	}
	if !requireID && (card["id"] == nil || card["id"] == "") {
		return nil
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
	if vms, ok := diskVMObjects(raw["vms"]); ok {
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
	if len(missing) != 0 {
		out["not_checked"] = missing
	}
	return out
}

// A malformed attachment list cannot establish that the disk is detached.
func diskVMObjects(value any) ([]map[string]any, bool) {
	items, ok := value.([]any)
	if !ok {
		return nil, false
	}
	vms := make([]map[string]any, 0, len(items))
	for _, item := range items {
		vm, ok := item.(map[string]any)
		if !ok {
			return nil, false
		}
		vms = append(vms, vm)
	}
	return vms, true
}

// checkedDisk validates each read, including the one after a transient state.
func checkedDisk(ctx context.Context, cloud provision.CloudAPI, id string) (map[string]any, error) {
	card, err := cloud.GetDisk(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := validateDiskCard(card, id, callProject(ctx), false); err != nil {
		return nil, err
	}
	return card, nil
}
