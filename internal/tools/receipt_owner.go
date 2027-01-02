// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"strings"

	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/pager"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
)

// receiptOwner checks a receipt against an independently scoped call.
// An old secret cannot be used after rotation. effectiveMaker may fall
// back to profile data, so also require the subject of the pinned IAM token.
func (mc madeCall) receiptOwner(ctx context.Context, eng *engine.Engine, project string) bool {
	if eng == nil || mc.Key == nil {
		return false
	}
	want := projectscope.Canonical(mc.ProjectID)
	if want != "" && want != projectscope.Canonical(project) {
		return false
	}
	fp := makerFingerprint(eng)
	signed := mc.OperationID != "" || len(mc.OperationMAC) > 0
	deleting := mc.DeleteOperation != "" || mc.DeleteStartedAt != 0 || len(mc.DeleteMAC) > 0
	if signed && (mc.OperationID == "" || len(mc.OperationMAC) != sha256.Size) || deleting && len(mc.DeleteMAC) != sha256.Size {
		return false
	}
	if mc.KeyFingerprint == fp || mc.KeyFingerprint == "" {
		if (signed || deleting) && (fp == "" || mc.KeyFingerprint == "") {
			return false
		}
		identity := intent.Intent{Key: mc.Key, KeyFingerprint: mc.KeyFingerprint}
		return identity.SameMaker(pinnedMaker(ctx, eng), fp) &&
			(!signed || hmac.Equal(mc.OperationMAC, mc.operationMAC(eng))) &&
			(!deleting || mc.deleting(eng))
	}
	if fp == "" || want == "" || want != projectscope.Canonical(eng.Config.ProjectID) || mc.Key.ServiceAccountID == "" {
		return false
	}
	ctx = withCallAuthPin(ctx)
	_, sa := effectiveMaker(ctx, eng)
	sub, pinned := callAuthPinOf(ctx).pinnedSub()
	return pinned && sameServiceAccountID(sub, sa) && sameServiceAccountID(mc.Key.ServiceAccountID, sub)
}

func (mc madeCall) sameNetworkMaker(ctx context.Context, eng *engine.Engine) bool {
	return eng != nil && mc.receiptOwner(ctx, eng, eng.Config.ProjectID)
}

func (mc madeCall) ownsDelete(ctx context.Context, eng *engine.Engine) bool {
	// Standalone deletion may be scoped by a verified parent even when
	// the profile has no default project. The signed project is checked
	// against that parent by the loader.
	return len(mc.DeleteMAC) > 0 && mc.receiptOwner(ctx, eng, mc.ProjectID)
}

// A direct operation lookup can construct an engine from a receipt's own
// project. On rotation that is not proof: check the owning parent (or the
// created resource) through the service before registering an operation.
func (r *Registry) recoveredOwner(ctx context.Context, mc madeCall, eng *engine.Engine) (operationOwner, bool) {
	if !mc.receiptOwner(ctx, eng, mc.ProjectID) {
		return operationOwner{}, false
	}
	owner := mc.operationOwner()
	fp := makerFingerprint(eng)
	if owner.fingerprint == fp {
		return owner, true
	}
	var kind *ownerKind
	var id string
	switch mc.Tool {
	case "vpc_route_create":
		kind = kindVPC
		id, _ = strings.CutPrefix(mc.Target, "vpc_id=")
	case "dns_record_create":
		kind = kindDNSZone
		id, _ = strings.CutPrefix(mc.Target, "zone_id=")
	case "dns_zone_create":
		kind = kindDNSZone
		id = mc.ID
	case "cert_issue_le":
		kind = kindCert
		id = mc.ID
	default:
		return operationOwner{}, false
	}
	if !isUUID(id) {
		return operationOwner{}, false
	}
	row, err := kind.card(pager.InventoryRead(withCallProject(ctx, owner.project)), &ownerCall{r: r, eng: eng}, id)
	if err != nil || !sameResourceID(id, stringArg(row, "id")) || projectscope.Canonical(projectField(row)) != owner.project {
		return operationOwner{}, false
	}
	owner.fingerprint = fp
	return owner, true
}
