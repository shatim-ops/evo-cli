// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/shatim-ops/evo-cli/internal/deployplan"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/pager"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

// resolveZone turns an optional zone name / explicit availability_zone_id
// into a concrete zone UUID, defaulting to the configured region (the AZ the
// deploy stack targets). Returns the zone id.
func (s *Registry) resolveZone(ctx context.Context, args map[string]any) (id, name string, err error) {
	eng, err := s.authedEngine(ctx, nil)
	if err != nil {
		return "", "", err
	}
	ref := firstNonEmptyStr(stringArg(args, "availability_zone_id"), stringArg(args, "zone"), eng.Config.Region)
	if ref == "" {
		return "", "", errors.New(i18n.T("no zone: pass 'zone' (name) or 'availability_zone_id', or set the region", "зона не задана: передайте 'zone' (имя) или 'availability_zone_id' либо задайте region"))
	}
	zones, listErr := onceACall(ctx, "availability-zones\x00"+eng.Config.ProjectID, func() ([]*provision.AvailabilityZone, error) {
		return eng.Cloud.ListAvailabilityZones(ctx)
	})
	ref = projectscope.Canonical(ref)
	zone, err := engine.ResolveZoneRef(zones, listErr, ref)
	if err != nil {
		return "", "", err
	}
	if zone == nil {
		return ref, "", nil // a UUID already identifies the zone when its display name is unavailable
	}
	if !projectscope.IsUUID(zone.ID) {
		return "", "", pager.Incomplete(i18n.T("the availability zone has no valid UUID", "у зоны доступности нет корректного UUID"))
	}
	return projectscope.Canonical(zone.ID), zone.Name, nil
}

func snatTarget(ctx context.Context, r *Registry, args map[string]any) (string, string, error) {
	name := stringArg(args, "name")
	id, _, err := r.snatZone(ctx, args)
	if err != nil {
		return "", "", err
	}
	return name, "availability_zone_id=" + id, nil
}

func (r *Registry) snatZone(ctx context.Context, args map[string]any) (string, string, error) {
	name := stringArg(args, "name")
	if name == "" {
		return "", "", usageErr("'name' is required", "нужен 'name'")
	}
	if err := provision.ValidName(i18n.T("SNAT gateway", "SNAT-шлюза"), name); err != nil {
		return "", "", err
	}
	return r.resolveZone(ctx, args)
}

// handleSnatList lists SNAT gateways (outbound-internet egress for private
// subnets, e.g. mk8s worker nodes).
func (s *Registry) handleSnatList(ctx context.Context, args map[string]any) (string, bool) {
	eng, err := s.authedEngine(ctx, nil)
	if err != nil {
		return errResult(err), true
	}
	gws, err := eng.Cloud.ListNATGateways(ctx, eng.Config.ProjectID)
	if err != nil {
		return errResult(err), true
	}
	out := make([]map[string]any, 0, len(gws))
	for _, g := range gws {
		out = append(out, map[string]any{
			"id":                   g["id"],
			"name":                 g["name"],
			"nat_type":             g["nat_type"],
			"status":               gatewayStatus(g),
			"availability_zone_id": gatewayZoneID(g),
			"availability_zone":    firstNonNil(g["availability_zone_name"], nested(g, "availability_zone", "name")),
		})
	}
	return toJSON(map[string]any{"nat_gateways": out}), false
}

// handleSnatCreate creates a SNAT gateway so a private subnet's nodes can reach
// the internet (pull public images, apt, outbound calls). Gated on confirmed.
func (s *Registry) planSnatCreate(ctx context.Context, args map[string]any) (*Plan, error) {
	name := stringArg(args, "name")
	zoneID, zoneName, err := s.snatZone(ctx, args)
	if err != nil {
		return nil, err
	}
	eng, err := s.authedEngine(ctx, nil)
	if err != nil {
		return nil, err
	}
	// A second gateway of the same name is a second bill: refused before
	// the consent, as every other create (fault matrix, process audit
	// 1.2.1: a repeated snat_create made one more each time).
	list := func(ctx context.Context) ([]map[string]any, error) {
		return eng.Cloud.ListNATGateways(pager.InventoryRead(ctx), eng.Config.ProjectID)
	}
	existing, err := list(ctx)
	if err != nil {
		return nil, fmt.Errorf(i18n.T("check the name is free: list SNAT gateways: %w", "проверка, что имя свободно: список шлюзов SNAT: %w"), err)
	}
	match, err := uniqueLiveName(existing, name)
	if err != nil {
		return nil, err
	}
	if match != nil {
		return answered(nameTakenResult(i18n.T("SNAT gateway", "шлюз SNAT"), name, stringArg(match, "id"), madeState(match), "snat_list")), nil
	}
	id, err := gatewayInZone(existing, zoneID)
	if err != nil {
		return nil, err
	}
	if id != "" {
		// The id in a command only in the form of an id (291-2, 314).
		hint := i18n.T("Use it (snat_list shows it) — VMs of the zone go out through it — or delete it first.", "Используйте его (его показывает snat_list) — ВМ зоны выходят через него, — или сначала удалите.")
		if isUUID(id) {
			hint = i18n.Tf("Use it (snat_get id=%s) — VMs of the zone go out through it — or delete it first.", "Используйте его (snat_get id=%s) — ВМ зоны выходят через него, — или сначала удалите.", id)
		}
		return answered(errAnswer(clierrors.New(clierrors.CodeUsage,
			i18n.Tf("zone %s already has SNAT gateway %s: the zone's router takes one, and Cloud.ru refuses a second", "в зоне %s уже есть шлюз SNAT %s: у маршрутизатора зоны он один, второй Cloud.ru не создаст", quoteCloud(firstNonEmptyStr(zoneName, zoneID)), quoteCloud(id)),
			hint),
			map[string]any{"existing_id": id}), true), nil
	}

	will := map[string]any{
		"name":                 name,
		"nat_type":             provision.NATTypePublicSNAT,
		"availability_zone_id": zoneID,
	}
	card := willPreview(engine.ResourceSNAT, name, zoneName, will, []string{"nat_type", "availability_zone_id"})
	card.Zone = &deployplan.RefSpec{ID: zoneID, Name: zoneName}
	preview := map[string]any{
		"message": i18n.T("snat_create makes a billable SNAT gateway.",
			"snat_create создаёт платный шлюз SNAT."),
		"will_create": will,
		"preview":     card,
	}
	return &Plan{createProject: eng.Config.ProjectID, Preview: preview, Execute: func(ctx context.Context) (string, bool) {

		gw, err := eng.Cloud.CreateNATGateway(ctx, provision.CreateNATGatewayRequest{
			Name:               name,
			NATType:            provision.NATTypePublicSNAT,
			ProjectID:          eng.Config.ProjectID,
			AvailabilityZoneID: zoneID,
		})
		// During recovery only the complete resource key identifies this request.
		matching := func(ctx context.Context) ([]map[string]any, error) {
			items, err := list(ctx)
			if err != nil {
				return nil, err
			}
			return matchingSNAT(items, name, zoneID)
		}
		if id, _ := gw["id"].(string); err != nil || strings.TrimSpace(id) == "" {
			if err == nil {
				err = noID("gateway")
			}
			return lostCreate(ctx, "snat_create", matching, i18n.T("SNAT gateway", "шлюз SNAT"), name, nil, "snat_list", fmt.Errorf(i18n.T("create SNAT gateway: %w", "создание шлюза SNAT: %w"), err))
		}
		if failure := markAccepted(ctx, "", stringArg(gw, "id")); failure != "" {
			return failure, true
		}
		m := snatMadeNotes()
		m.read = matching
		return madeAnswer(ctx, eng, map[string]any{"nat_gateway": gw}, m)
	}}, nil
}

// snatMadeNotes is the create of snat_create as madeAnswer reads it, with
// its notes by outcome; the caller sets its read.
func snatMadeNotes() made {
	return made{tool: "snat_create", list: "snat_list", field: "nat_gateway", idField: "nat_gateway_id",
		what: "SNAT gateway", whatRU: "Шлюз SNAT",
		note:      "SNAT gateway created — private-subnet nodes in this zone get outbound internet through it. It is billable; whether and when to delete it (snat_delete) — ask the person.",
		noteRU:    "Шлюз SNAT создан — через него узлы приватных подсетей этой зоны выходят в интернет. Шлюз платный; удалять ли его и когда ('evo snat delete') — спросите человека.",
		pending:   "The SNAT gateway is not made yet: private-subnet nodes in this zone have outbound internet only once it is. It is billable; whether and when to delete it (snat_delete) — ask the person.",
		pendingRU: "Шлюз SNAT ещё не сделан: узлы приватных подсетей этой зоны получат исходящий доступ в интернет, только когда он будет сделан. Шлюз платный; удалять ли его и когда ('evo snat delete') — спросите человека.",
		unknown:   "Whether the SNAT gateway is made, evo does not know: snat_list shows it. It is billable; whether and when to delete it (snat_delete) — ask the person.",
		unknownRU: "Сделан ли шлюз SNAT, evo не знает: его показывает 'evo snat list'. Шлюз платный; удалять ли его и когда ('evo snat delete') — спросите человека."}
}

func gatewaysForDelete(ctx context.Context, eng *engine.Engine) ([]map[string]any, error) {
	return onceACall(ctx, "snat-delete\x00"+eng.Config.ProjectID, func() ([]map[string]any, error) {
		return eng.Cloud.ListNATGateways(pager.InventoryRead(ctx), eng.Config.ProjectID)
	})
}

// planSnatDelete plans the delete of a SNAT gateway by id (gate.go).
func (s *Registry) planSnatDelete(ctx context.Context, args map[string]any) (*Plan, error) {
	id := stringArg(args, "id")
	if id == "" {
		return nil, usageErr("'id' is required (get it from snat_list)", "нужен 'id' (из snat_list)")
	}
	eng, err := s.authedEngine(ctx, nil)
	if err != nil {
		return nil, err
	}
	return s.deletePlan("snat_delete", "snat_delete removes SNAT gateway %s — nodes in that zone lose outbound internet.",
		"snat_delete удаляет шлюз SNAT %s — узлы в этой зоне потеряют исходящий доступ в интернет.",
		id, func() (map[string]any, error) {
			gws, err := gatewaysForDelete(ctx, eng)
			if err != nil {
				return nil, err
			}
			var match map[string]any
			check := stackDeleteCheckOf(ctx)
			for _, gw := range gws {
				gid := stringArg(gw, "id")
				if gid != id && (check == nil || !sameResourceID(gid, id)) {
					continue
				}
				if err := check.verifyGateway(gw, match != nil); err != nil {
					return nil, err
				}
				match = gw
			}
			if match != nil {
				return match, nil
			}
			return nil, clierrors.New(clierrors.CodeNotFound, i18n.Tf("SNAT gateway %s not found in the project", "SNAT-шлюз %s в проекте не найден", id), i18n.T("snat_list lists the project's gateways.", "Шлюзы проекта — в выводе snat_list."))
		},
		func(ctx context.Context) (string, bool) {
			if err := eng.Cloud.DeleteNATGateway(ctx, id, eng.Config.ProjectID); err != nil {
				return s.deleteFailed("snat_delete", id, fmt.Errorf(i18n.T("delete SNAT gateway: %w", "удаление шлюза SNAT: %w"), err))
			}
			out := map[string]any{"status": "deleted", "id": id}
			cloudText(out, "id")
			return toJSON(out), false
		}), nil
}

// firstNonNil returns the first non-nil value.
func firstNonNil(vals ...any) any {
	for _, v := range vals {
		if v != nil {
			return v
		}
	}
	return nil
}

// gatewayStatus reads a gateway's state consistently with madeState (preferring
// state over status) while preserving the public snat_list status field.
func gatewayStatus(g map[string]any) any {
	if st := madeState(g); st != "" {
		return st
	}
	return firstNonNil(g["state"], g["status"])
}

// nested is m[key][field] of an API answer kept as a map (the compute
// spec nests availability_zone {id, name}; snat_list read flat fields the
// answer does not have — release QA, API inventory).
func nested(m map[string]any, key, field string) any {
	if o, ok := m[key].(map[string]any); ok {
		return o[field]
	}
	return nil
}

// gatewayInZone is the SNAT gateway of the list in zone zoneID: a zone's
// router takes one, and a second was refused after consent (422 «Router
// already …», D54, FB15-17). Only a gateway whose answer names its zone
// counts; one that does not decides nothing.
func gatewayInZone(gateways []map[string]any, zoneID string) (string, error) {
	var match string
	for _, row := range gateways {
		if statusGone(madeState(row)) || gatewayZoneID(row) != zoneID {
			continue
		}
		if kind := stringArg(row, "nat_type"); kind != "" && kind != provision.NATTypePublicSNAT {
			continue
		}
		id := stringArg(row, "id")
		if strings.TrimSpace(id) == "" || match != "" {
			return "", pager.Incomplete(i18n.T("the occupied gateway zone has no unique gateway ID", "в занятой зоне шлюз нельзя однозначно определить по ID"))
		}
		match = id
	}
	return match, nil
}

// matchingSNAT returns the live gateways identified by the requested name and
// zone. A partial competing row makes attribution unsafe.
func matchingSNAT(items []map[string]any, name, zoneID string) ([]map[string]any, error) {
	var matches []map[string]any
	for _, row := range items {
		if statusGone(madeState(row)) {
			continue
		}
		if n := stringArg(row, "name"); n != name && n != "" {
			continue
		}
		if id := gatewayZoneID(row); id != "" && id != zoneID {
			continue
		}
		if kind := stringArg(row, "nat_type"); kind != "" && kind != provision.NATTypePublicSNAT {
			continue
		}
		if !snatMatches(row, name, zoneID) {
			return nil, pager.Incomplete(i18n.T("a gateway is missing fields needed to identify the creation", "в данных шлюза не хватает полей для сверки создания"))
		}
		matches = append(matches, row)
	}
	return matches, nil
}

func snatMatches(row map[string]any, name, zoneID string) bool {
	return name != "" && zoneID != "" && strings.TrimSpace(stringArg(row, "id")) != "" && !statusGone(madeState(row)) &&
		stringArg(row, "name") == name && stringArg(row, "nat_type") == provision.NATTypePublicSNAT && gatewayZoneID(row) == zoneID
}

// gatewayZoneID is the zone of a gateway as an answer names it: flat
// (availability_zone_id) or nested (availability_zone.id); one reading for
// snat_list and gatewayInZone.
func gatewayZoneID(g map[string]any) string {
	id, present := g["availability_zone_id"]
	if !present {
		id = nested(g, "availability_zone", "id")
	}
	raw, _ := id.(string)
	if _, ok := projectscope.ValidStrictResourceID(raw); !ok {
		return ""
	}
	return projectscope.Canonical(raw)
}

// Check both parts of the scope before treating a gateway as unrelated.
func checkedGatewayZone(row map[string]any) (string, error) {
	zone := gatewayZoneID(row)
	if zone == "" {
		return "", pager.Incomplete(i18n.T("snat_list returned a gateway without a valid availability_zone_id", "snat_list вернул шлюз без корректного availability_zone_id"))
	}
	if stringArg(row, "nat_type") != provision.NATTypePublicSNAT {
		return "", pager.Incomplete(i18n.T("snat_list returned a gateway without a valid nat_type", "snat_list вернул шлюз без корректного nat_type"))
	}
	return zone, nil
}
