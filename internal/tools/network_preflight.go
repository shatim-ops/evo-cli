// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"net/http"
	"strings"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
)

// If a catalogue is unavailable the exact target cannot be established.
// A matching local send still warrants a warning. Only a later successful
// resolution can establish the sources of a retry decision.
func (r *Registry) networkPreflightError(ctx context.Context, tool string, args map[string]any, cause error) string {
	reason, _, _ := errReason(cause, nil)
	switch reason {
	case clierrors.CodeAPIError, clierrors.CodeAPIUnreachable, clierrors.CodeAPIRateLimited:
	default:
		return errResult(cause)
	}
	if status := apiStatus(cause); intent.DefiniteRefusal(status) && status != http.StatusTooManyRequests {
		return errResult(cause)
	}
	root, ok := r.stateDir()
	if !ok || (r.projectBound && callProject(ctx) == "") {
		return errResult(cause)
	}
	eng, err := r.engineOfProjectCall(ctx, args)
	if err != nil || eng == nil || eng.Config.ProjectID == "" {
		return errResult(cause)
	}
	project := projectscope.Canonical(eng.Config.ProjectID)
	fingerprint := makerFingerprint(eng)
	for _, dir := range intent.Dirs(root) {
		if ctx.Err() != nil {
			return errResult(cause)
		}
		records, err := intent.ReadRecordsContext(ctx, dir, func(p string) bool { return projectscope.Canonical(p) == project })
		if err != nil && ctx.Err() != nil {
			return errResult(cause)
		}
		for _, in := range records {
			if in.Tool != tool || in.Counts && !in.Sent {
				continue
			}
			if (in.KeyFingerprint != "" && in.KeyFingerprint != fingerprint) || !in.SameMaker(eng.Maker(), fingerprint) {
				continue
			}
			if !possiblySameNetworkTarget(in, args, eng.Config.Region) {
				continue
			}
			read := everySendIsAChange[tool].read
			return toJSON(map[string]any{
				"status": "confirmation_required", "reason": clierrors.CodeConfirmationRequired, "cause_reason": reason,
				"interrupted": map[string]any{"read_tool": read},
				"message": i18n.Tf("An earlier create may have been accepted. The target could not be verified and nothing was sent. An empty list immediately after an interruption does not prove that the resource is absent. Check %s when it is available before asking the person about another send.",
					"Предыдущий запрос на создание мог быть принят. Не удалось проверить цель, запрос не отправлен. Пустой список сразу после обрыва не доказывает отсутствия ресурса. Дождитесь доступности %s и проверьте результат перед тем, как спрашивать человека о повторной отправке.", read),
			})
		}
	}
	return errResult(cause)
}

func possiblySameNetworkTarget(in intent.Intent, args map[string]any, region string) bool {
	switch in.Tool {
	case "dns_record_create":
		parent, ok := strings.CutPrefix(in.Target, "zone_id=")
		if !ok || projectscope.Canonical(parent) != projectscope.Canonical(stringArg(args, "zone_id")) {
			return false
		}
		oldName, oldType, typed := strings.Cut(in.Name, "\x00")
		if typed && oldType != asciiLower(stringArg(args, "record_type")) {
			return false
		}
		name := asciiLower(stringArg(args, "name"))
		// Dotted spellings and the zone apex need the missing domain.
		return oldName == "" || name == "@" || oldName == "@" || strings.Contains(name, ".") || strings.Contains(oldName, ".") || asciiLower(oldName) == name
	case "snat_create":
		if name := stringArg(args, "name"); name != "" && in.Name == name {
			return true
		}
		// Match networkTargetsOverlap: a legacy SNAT receipt without a zone
		// guards only its own name and never blocks unrelated gateways.
		if in.Target == "" {
			return false
		}
		zone := projectscope.Canonical(firstNonEmptyStr(stringArg(args, "availability_zone_id"), stringArg(args, "zone"), region))
		return !projectscope.IsUUID(zone) || canonicalNetworkTarget(in.Target) == "availability_zone_id="+zone
	}
	return false
}
