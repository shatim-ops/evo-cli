// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/shatim-ops/evo-cli/internal/dns"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/pager"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
)

// dnsClient builds an authenticated Evolution DNS client (standalone → newEngine token).
func (s *Registry) dnsClient(ctx context.Context) (*dns.Client, error) {
	eng, err := s.engineFor(ctx, nil)
	if err != nil {
		return nil, err
	}
	return dnsClientForEngine(ctx, eng)
}

func dnsClientForEngine(ctx context.Context, eng *engine.Engine) (*dns.Client, error) {
	tok, err := eng.Auth.Token(ctx)
	if err != nil {
		return nil, err
	}
	return dns.New(tok.Value, eng.Config.ProjectID, ""), nil
}

func dnsVisibility(args map[string]any) string {
	if v := stringArg(args, "type"); v == "private" {
		return "private"
	}
	return "public"
}

// dnsDelegationWarning is what the preview of a public zone warns of: the
// CLI shows the preview in place of the message that says it.
func dnsDelegationWarning(vis string) string {
	if vis != "public" {
		return ""
	}
	return i18n.T("a public zone serves queries only after the domain is delegated to it",
		"публичная зона обслуживает запросы только после делегирования домена")
}

// dnsZoneVisibility is the visibility of zone zoneID: type when given,
// otherwise the list (public, then private) that holds the zone, as
// dns_zones reads them. Without type the tools went to the public API,
// and a private zone answered 403 there (live run 18.10: dns_zone_delete
// left the zone). A zone in neither list is NOT_FOUND.
func dnsZoneVisibility(ctx context.Context, cli *dns.Client, args map[string]any, zoneID string) (string, error) {
	vis, _, err := dnsZoneLookup(ctx, cli, args, zoneID)
	return vis, err
}

func dnsZoneLookup(ctx context.Context, cli *dns.Client, args map[string]any, zoneID string) (string, map[string]any, error) {
	if stringArg(args, "type") != "" {
		return dnsVisibility(args), nil, nil
	}
	for _, vis := range []string{"public", "private"} {
		zones, err := cli.ListZones(ctx, vis)
		if err != nil {
			return "", nil, err
		}
		for _, z := range zones {
			if fmt.Sprint(z["id"]) == zoneID {
				return vis, z, nil
			}
		}
	}
	return "", nil, clierrors.New(clierrors.CodeNotFound,
		i18n.Tf("DNS zone %s is in neither the public nor the private zone list", "DNS-зоны %s нет ни среди публичных, ни среди приватных зон", zoneID),
		i18n.T("See dns_zones for the zone ids.", "ID зон — в выводе dns_zones."))
}

// dnsRecordGone reports the DNS API's answer to a record id it has no
// record for: 404, and the 400 «precondition» the live API gives on an id
// of the right form on GET and DELETE alike (register NET-15; G130-07,
// G13-31, D40). The id is a UUID by the schema (D36) and a request by id
// carries no body, so the 400 is not the call's.
func dnsRecordGone(err error) bool {
	var ae *dns.APIError
	return errors.As(err, &ae) && (ae.Status == http.StatusNotFound || ae.Status == http.StatusBadRequest)
}

// dnsRecordNotFound is the refusal of a record the API answered it has no
// record for (dnsRecordGone), in the terms of evo: NOT_FOUND, which the
// delete reads as already_deleted (D26).
func dnsRecordNotFound(ctx context.Context, vis, recordID string) error {
	return clierrors.New(clierrors.CodeNotFound,
		i18n.Tf("DNS record %s is not in the %s API", "DNS-записи %s нет в API %s зон", recordID, vis),
		dnsRecordListHint(ctx))
}

func dnsRecordListHint(ctx context.Context) string {
	if callerOf(ctx) != nil {
		return i18n.Tf("See evo dns %s <zone-id> for the record IDs.", "ID записей — в выводе evo dns %s <zone-id>.", dnsRecordsVerb)
	}
	return i18n.T("See dns_records (zone_id) for the record ids.", "ID записей — в выводе dns_records (zone_id).")
}

func readDNSRecord(ctx context.Context, cli *dns.Client, vis, id string) (map[string]any, error) {
	return onceACall(ctx, "dns-record\x00"+cli.ProjectID()+"\x00"+vis+"\x00"+id, func() (map[string]any, error) { return cli.GetRecord(ctx, vis, id) })
}

// dnsGetRecord reads record recordID in the API of vis; an answer that the
// API has no such record is NOT_FOUND (dnsRecordNotFound), any other error
// is as it is.
func dnsGetRecord(ctx context.Context, cli *dns.Client, vis, recordID string) (map[string]any, error) {
	m, err := readDNSRecord(ctx, cli, vis, recordID)
	if dnsRecordGone(err) {
		return nil, dnsRecordNotFound(ctx, vis, recordID)
	}
	return m, err
}

// dnsDeleteRecord deletes record recordID in the API of vis. A DELETE the
// API answers with «no such record» (dnsRecordGone) is checked by a read:
// the record gone — NOT_FOUND, the delete is done (already_deleted, D26);
// the record still there — the DELETE's error as it is: «deleted» means
// the record is not there (CLAUDE.md §6, axis 3).
func dnsDeleteRecord(ctx context.Context, cli *dns.Client, vis, recordID string) (*dns.Operation, error) {
	op, err := cli.DeleteRecord(ctx, vis, recordID)
	if !dnsRecordGone(err) {
		return op, err
	}
	if _, readErr := cli.GetRecord(ctx, vis, recordID); dnsRecordGone(readErr) {
		return nil, dnsRecordNotFound(ctx, vis, recordID)
	}
	return nil, err
}

// dnsRecordVisibility is the visibility of record recordID: type when
// given, otherwise the API (public, then private) that answers its GET.
// Only 403 and «no such record» (dnsRecordGone: 404, the live API's 400)
// mean "not in this API" (a foreign id gets 403, as AR-2, CRT-2); any
// other error (401, 5xx, no connection) is returned as is. Neither API has
// the record — NOT_FOUND.
func dnsRecordVisibility(ctx context.Context, cli *dns.Client, args map[string]any, recordID string) (string, error) {
	vis, _, err := dnsRecordLookup(ctx, cli, args, recordID)
	return vis, err
}

func dnsRecordLookup(ctx context.Context, cli *dns.Client, args map[string]any, recordID string) (string, map[string]any, error) {
	if stringArg(args, "type") != "" {
		return dnsVisibility(args), nil, nil
	}
	for _, vis := range []string{"public", "private"} {
		rec, err := readDNSRecord(ctx, cli, vis, recordID)
		if err == nil {
			return vis, rec, nil
		}
		var ae *dns.APIError
		if !dnsRecordGone(err) && (!errors.As(err, &ae) || ae.Status != http.StatusForbidden) {
			return "", nil, err
		}
	}
	return "", nil, clierrors.New(clierrors.CodeNotFound,
		i18n.Tf("DNS record %s is found in neither the public nor the private API", "DNS-запись %s не найдена ни в публичном, ни в приватном API", recordID),
		dnsRecordListHint(ctx))
}

// --- Zones ---

func (s *Registry) handleDnsZones(ctx context.Context, args map[string]any) (string, bool) {
	cli, err := s.dnsClient(ctx)
	if err != nil {
		return errResult(err), true
	}
	out := make([]map[string]any, 0)
	for _, vis := range []string{"public", "private"} {
		zones, e := cli.ListZones(ctx, vis)
		if e != nil {
			return errResult(e), true
		}
		for _, z := range zones {
			row := map[string]any{
				"id": z["id"], "name": firstNonNil(z["name"], z["domain"]),
				"domain": z["domain"], "visibility": vis,
				"valid": z["valid"], "delegated": z["delegated"],
				// the zone's lifecycle state (dns/openapi.yaml: state; a public
				// zone also has confirmState): without it a zone being deleted
				// looked alive (live run 18.10: "Удаляется" in the console)
				"state": z["state"], "confirm_state": z["confirmState"],
			}
			if vpcs, ok := z["linkedVpcIds"]; ok && vpcs != nil {
				row["linked_vpc_ids"] = vpcs
			}
			out = append(out, row)
		}
	}
	return toJSON(map[string]any{"zones": out}), false
}

func (s *Registry) handleDnsZoneGet(ctx context.Context, args map[string]any) (string, bool) {
	id := stringArg(args, "id")
	if id == "" {
		return usageT("'id' is required (from dns_zones)", "нужен 'id' (из dns_zones)"), true
	}
	cli, err := s.dnsClient(ctx)
	if err != nil {
		return errResult(err), true
	}
	vis, err := dnsZoneVisibility(ctx, cli, args, id)
	if err != nil {
		return errResult(err), true
	}
	m, err := cli.GetZone(ctx, vis, id)
	if err != nil {
		return errResult(err), true
	}
	return toJSON(m), false
}

// validateDNSZoneDomain checks the domain of dns_zone_create before any cloud
// read or consent prompt: Evolution DNS requires an FQDN ending with a
// trailing dot (e.g. "example.com.").
func validateDNSZoneDomain(domain string) error {
	if domain == "" {
		return usageErr("'domain' is required (FQDN, e.g. 'example.com.')",
			"нужен 'domain' (FQDN, например 'example.com.')")
	}
	if !strings.HasSuffix(domain, ".") {
		return clierrors.New(clierrors.CodeUsage,
			i18n.T("DNS zone domain must be an FQDN ending with a trailing dot '.' (e.g. 'example.com.')",
				"имя DNS-зоны (domain) должно быть FQDN с завершающей точкой '.' (например, 'example.com.')"),
			i18n.T("Add a trailing dot to the domain name, e.g. 'example.com.'.",
				"Добавьте завершающую точку в конце домена, например 'example.com.'."))
	}
	bare := strings.TrimSuffix(domain, ".")
	if invalidDNSZoneBare(bare) {
		return clierrors.New(clierrors.CodeUsage,
			i18n.T("invalid DNS zone domain: expected an FQDN ending with a trailing dot '.' (e.g. 'example.com.')",
				"некорректное имя DNS-зоны (domain): нужен FQDN с завершающей точкой '.' (например, 'example.com.')"),
			i18n.T("Pass a valid domain name ending with '.', e.g. 'example.com.'.",
				"Укажите корректный домен с завершающей точкой '.', например 'example.com.'."))
	}
	return nil
}

// invalidDNSZoneBare rejects empty domains, control/space characters, empty
// labels (including a second trailing dot after stripping one '.'), labels
// outside 1..63 bytes, and names exceeding 253 bytes without the trailing dot.
func invalidDNSZoneBare(bare string) bool {
	if bare == "" || len(bare) > 253 || invalidDNSOwner(bare) {
		return true
	}
	for _, label := range strings.Split(bare, ".") {
		if len(label) < 1 || len(label) > 63 {
			return true
		}
	}
	return false
}

func (s *Registry) planDnsZoneCreate(ctx context.Context, args map[string]any) (*Plan, error) {
	domain := stringArg(args, "domain")
	if err := validateDNSZoneDomain(domain); err != nil {
		return answered(errResult(err), true), nil
	}
	vis := dnsVisibility(args)
	cli, err := s.dnsClient(ctx)
	if err != nil {
		return nil, err
	}
	name := stringArg(args, "name")
	if name == "" {
		name = domain
	}
	// A name taken before the call is refused before the question (D49),
	// so a lost answer's zone found by the name is the call's own.
	list := func(ctx context.Context) ([]map[string]any, error) { return namedResources(cli.ListZones(ctx, vis)) }
	if ans, refused := nameFree(ctx, list, i18n.T("DNS zone", "зона DNS"), name, "dns_zones"); refused {
		return answered(ans, true), nil
	}
	// A private zone resolves only in the VPCs linked to it (release plan
	// 1.6, #597 п. 15; axis 4): evo links the VPC of vpc_id, else the
	// project's default one, and names it before the question.
	will := map[string]any{"name": stringArg(args, "name"), "visibility": vis}
	var vpcID string
	switch {
	case vis == "private":
		id, vname, err := s.projectVPC(ctx, stringArg(args, "vpc_id"))
		if err == nil {
			err = dnsServerIn(ctx, cli, id, vname)
		}
		if err != nil {
			return nil, err
		}
		vpcID, will["vpc_id"], will["vpc_name"] = id, id, vname
	case stringArg(args, "vpc_id") != "":
		return answered(usageT("vpc_id links a private zone (type=private); a public zone is served on the internet, not in a VPC",
			"vpc_id привязывает приватную зону (type=private); публичная зона обслуживается в интернете, а не в VPC"), true), nil
	}
	preview := map[string]any{
		"message": i18n.Tf("dns_zone_create creates a %s DNS zone for %q (async). A public zone needs domain-ownership delegation to serve traffic.",
			"dns_zone_create создаёт зону DNS (%s) для %q (асинхронно). Публичная зона обслуживает запросы только после делегирования домена.", vis, domain),
		"preview": willPreview(engine.ResourceDNSZone, domain, "", will,
			[]string{"name", "visibility", "vpc_id", "vpc_name"}, dnsDelegationWarning(vis)),
	}
	var provenVPCs []string
	if vpcID != "" {
		provenVPCs = []string{vpcID}
	}
	return &Plan{createProject: cli.ProjectID(), provenVisibility: vis, provenVPCIDs: provenVPCs, Preview: preview, Execute: func(ctx context.Context) (string, bool) {
		body := map[string]any{"project_id": cli.ProjectID(), "name": name, "domain": domain}
		if vpcID != "" {
			body["linkedVpcIds"] = []string{vpcID}
		}
		if d := stringArg(args, "description"); d != "" {
			body["description"] = d
		}
		op, err := cli.CreateZone(ctx, vis, body)
		if err != nil || op.ID == "" {
			if err == nil {
				err = noID("operation")
			}
			hint := "dns_zone_get zone_id"
			reconcileList := list
			if vis == "private" {
				hint = "dns_zone_get zone_id type=private"
				reconcileList = func(ctx context.Context) ([]map[string]any, error) {
					zones, zerr := cli.ListZones(ctx, vis)
					if zerr != nil {
						return nil, zerr
					}
					filtered, ferr := filterPrivateDNSZones(zones, name, vpcID)
					if ferr != nil {
						return nil, ferr
					}
					return namedResources(filtered, nil)
				}
			}
			return lostCreate(ctx, "dns_zone_create", reconcileList, i18n.T("DNS zone", "зона DNS"), name, nil, hint, fmt.Errorf(i18n.T("create zone: %w", "создание зоны: %w"), err))
		}
		if failure := markAccepted(ctx, op.ID, op.ResourceID); failure != "" {
			return failure, true
		}
		out := map[string]any{"status": "creating", "visibility": vis, "operation_id": op.ID, "note": i18n.T("Async — poll dns_operation(operation_id); then dns_zones for the id (public zones return a verification_token to delegate).",
			"Асинхронно — опрашивайте evo dns operation <operation_id>; затем id покажет evo dns zones (у публичной зоны есть verification_token для делегирования).")}
		// The zone's id is in the create's answer: named at once (fault matrix,
		// process audit 1.2.1; as pg_create, N-07).
		if op.ResourceID != "" {
			out["zone_id"] = op.ResourceID
		}
		// The machine's next step is the read of the operation (§6, axis
		// 2), as the deletes of DNS name it (#2025): a repeat of this call
		// reads it and sends no second create (D113).
		nextStep(out, "dns_operation", map[string]any{"operation_id": op.ID})
		return toJSON(out), false
	}}, nil
}

// dnsServerIn refuses a private zone's VPC without a DNS server of
// Evolution DNS: the zone is linked to a VPC through one — «предварительно
// создайте в этой сети хотя бы один DNS-сервер» (Evolution DNS, «Приватные
// зоны») — and the platform fails the create of a zone linked to a VPC
// without one (cloud-e2e run 150: code 13, no zone). evo does not create
// DNS servers: the hint names the console.
func dnsServerIn(ctx context.Context, cli *dns.Client, vpcID, vpcName string) error {
	servers, err := cli.ListServers(ctx)
	if err != nil {
		return fmt.Errorf(i18n.T("list DNS servers: %w", "список DNS-серверов: %w"), err)
	}
	for _, sv := range servers {
		if v, _ := sv["vpcId"].(string); projectscope.SameResourceID(v, vpcID) {
			return nil
		}
	}
	return clierrors.New(clierrors.CodeUsage,
		i18n.Tf("VPC %s (%s) has no DNS server of Evolution DNS: a private zone resolves in a VPC only through one",
			"в VPC %s (%s) нет DNS-сервера Evolution DNS: приватная зона разрешается в VPC только через него", quoteCloud(vpcName), vpcID),
		i18n.T("Create a DNS server in this VPC in the console (Evolution DNS → DNS servers), or pass vpc_id of a VPC that has one.",
			"Создайте DNS-сервер в этой VPC в личном кабинете (Evolution DNS → DNS-серверы) или передайте vpc_id VPC, где он есть."))
}

// NET-13: creating is deletable. A delete already in progress takes
// precedence over links still present on the private zone card.
func (s *Registry) dnsDeleteState(tool, read, vis, id string, card map[string]any) *Plan {
	for _, field := range []string{"state", "status"} {
		status := stringArg(card, field)
		if statusGone(status) {
			return answered(s.alreadyDeletedStatus(tool, "", id, status))
		}
		if engine.DeletingState(status) {
			out := alreadyDeletingFields(id, map[string]any{"id": id, "name": stringArg(card, "name"), "status": status})
			nextStep(out, read, map[string]any{decls[tool].Delete.arg: id, "type": vis})
			return answered(toJSON(out), false)
		}
	}
	return nil
}

func (s *Registry) planDnsZoneDelete(ctx context.Context, args map[string]any) (*Plan, error) {
	id := stringArg(args, "id")
	if id == "" {
		return nil, usageErr("'id' is required (from dns_zones)", "нужен 'id' (из dns_zones)")
	}
	cli, err := s.dnsClient(ctx)
	if err != nil {
		return nil, err
	}
	vis, zone, err := dnsZoneLookup(ctx, cli, args, id)
	if err != nil {
		return answered(s.deleteFailed("dns_zone_delete", id, err)), nil
	}
	check := func(zone map[string]any) *Plan {
		if s.projectBound && (!projectscope.SameExactID(stringArg(zone, "id"), id) || !deleteProjectMatches(ctx, zone, cli.ProjectID())) {
			return answered(errResult(notInProject(kindDNSZone, id)), true)
		}
		return s.dnsDeleteState("dns_zone_delete", "dns_zone_get", vis, id, zone)
	}
	if zone != nil {
		if early := check(zone); early != nil {
			return early, nil
		}
	}
	// With type the zone was not looked up: a zone that is not there
	// is already deleted (D26). A private zone is read for its links.
	if stringArg(args, "type") != "" || vis == "private" {
		zone, err = cli.GetZone(ctx, vis, id)
		if err != nil {
			return answered(s.deleteFailed("dns_zone_delete", id, err)), nil
		}
		if early := check(zone); early != nil {
			return early, nil
		}
		if err := s.dnsZoneLinked(ctx, zone); err != nil {
			return nil, err
		}
	}
	preview := map[string]any{"message": i18n.Tf("dns_zone_delete PERMANENTLY deletes %s zone %s and its records (async).",
		"dns_zone_delete БЕЗВОЗВРАТНО удаляет зону (%s) %s и её записи (асинхронно).", vis, id)}
	return &Plan{
		provenProject:    firstNonEmptyStr(stringArg(zone, "projectId"), stringArg(zone, "project_id")),
		provenNames:      nonEmptyStrings(stringArg(zone, "name"), stringArg(zone, "domain")),
		provenVisibility: vis,
		provenVPCIDs:     dnsZoneLinkedVPCIDs(zone),
		Preview:          preview,
		Execute: func(ctx context.Context) (string, bool) {
			op, err := cli.DeleteZone(ctx, vis, id)
			if err != nil {
				return s.deleteFailed("dns_zone_delete", id, fmt.Errorf(i18n.T("delete zone: %w", "удаление зоны: %w"), err))
			}
			return dnsZoneDeleted(ctx, args, cli, vis, id, op)
		}}, nil
}

// dnsZoneDeleted is the answer of the delete of zone id whose operation is
// op (D66, D74): deleteOutcome, with the zone's links named after a refusal.
func dnsZoneDeleted(ctx context.Context, args map[string]any, cli *dns.Client, vis, id string, op *dns.Operation) (string, bool) {
	w := opWatch("dns_zone_delete", id, map[string]any{"id": id, "visibility": vis}, op.ID, "dns_operation", cli.GetOperation)
	if w.next == "dns_zone_get" {
		w.nextArgs["type"] = vis
	}
	get, unlink := "dns_zone_get", "dns_zone_unlink"
	if callerOf(ctx) != nil {
		get, unlink = "evo dns zone-get", "evo dns zone-unlink"
	}
	w.hintEN = fmt.Sprintf("Check the zone with %s. Remove VPC links with %s. Other links are shown in the console under Evolution DNS → the zone → Links.", get, unlink)
	w.hintRU = fmt.Sprintf("Проверьте зону с помощью «%s». Для снятия связи с VPC используйте «%s». Остальные связи видны в личном кабинете в разделе Evolution DNS → зона → Связи.", get, unlink)
	if msg, code, failed := opFailure(opToMap(op)["error"]); failed {
		return deleteOperationRefused(ctx, w, msg, code)
	}
	if failure := markAccepted(ctx, op.ID, id); failure != "" {
		return failure, true
	}
	return deleteOutcome(ctx, args, w)
}

// dnsZoneLinked refuses the delete of a private zone linked to VPCs (D66):
// Cloud.ru does not delete a zone with links — the console asks to remove
// them first — yet its API takes the DELETE and the zone stays (cloud-e2e
// run 151). The refusal names the VPCs so the caller can unlink each one.
func (s *Registry) dnsZoneLinked(ctx context.Context, zone map[string]any) error {
	raw, _ := zone["linkedVpcIds"].([]any)
	if len(raw) == 0 {
		return nil
	}
	names := map[string]string{}
	if cli, err := s.vpcClient(ctx); err == nil {
		if vpcs, err := cli.ListVPCs(ctx); err == nil {
			for _, v := range vpcs {
				vid, _ := v["id"].(string)
				names[vid], _ = v["name"].(string)
			}
		}
	}
	linked := make([]string, 0, len(raw))
	for _, v := range raw {
		vid := fmt.Sprint(v)
		qvid := quoteCloud(vid)
		if n := names[vid]; n != "" {
			qvid = quoteCloud(n) + " (" + qvid + ")"
		}
		linked = append(linked, qvid)
	}
	hint := i18n.T("For each VPC, call dns_zone_unlink with its vpc_id and the zone_id, then retry deletion.",
		"Для каждой связи вызовите dns_zone_unlink с vpc_id и zone_id, затем повторите удаление зоны.")
	if callerOf(ctx) != nil {
		hint = i18n.T("Run evo dns zone-unlink <zone-id> --vpc-id <vpc-id> for each VPC, then retry deletion.",
			"Снимите каждую связь командой «evo dns zone-unlink <zone-id> --vpc-id <vpc-id>», затем повторите удаление зоны.")
	}
	return clierrors.New(clierrors.CodeUsage,
		i18n.Tf("DNS zone %v is linked to VPC %s: Cloud.ru does not delete a zone with links",
			"зона DNS %v связана с VPC %s: Cloud.ru не удаляет зону со связями", quoteCloud(fmt.Sprint(zone["id"])), strings.Join(linked, ", ")),
		hint)
}

func (s *Registry) planDnsZoneUnlink(ctx context.Context, args map[string]any) (*Plan, error) {
	zoneID, vpcID := stringArg(args, "zone_id"), stringArg(args, "vpc_id")
	if zoneID == "" || vpcID == "" {
		return nil, usageErr("zone_id and vpc_id are required", "нужны zone_id и vpc_id")
	}
	cli, err := s.dnsClient(ctx)
	if err != nil {
		return nil, err
	}
	zone, project, err := privateZoneForUnlink(ctx, cli, zoneID)
	if err != nil {
		return nil, err
	}
	remaining, found, err := otherZoneVPCs(zone, vpcID)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"zone_id": zoneID, "vpc_id": vpcID}
	if !found {
		out["status"] = "already_unlinked"
		out["message"] = i18n.T("VPC already unlinked", "Приватная зона DNS: связь уже отсутствует")
		return answered(toJSON(out), false), nil
	}
	if readOnly, ok := zone["readOnly"].(bool); !ok && zone["readOnly"] != nil {
		return nil, dnsZoneInvalid("readOnly")
	} else if readOnly {
		return nil, usageErr("The private DNS zone is read-only.", "Приватная зона DNS доступна только для чтения.")
	}
	target := map[string]any{"zone_id": zoneID, "vpc_id": vpcID, "remaining_vpc_ids": remaining}
	if name, _ := firstNonNil(zone["name"], zone["domain"]).(string); name != "" {
		target["name"] = name
	}
	preview := map[string]any{
		"message":      i18n.Tf("Private DNS zone %s will stop resolving in VPC %s.", "Приватная зона DNS %s перестанет разрешать имена в VPC %s.", zoneID, vpcID),
		"target":       target,
		"project_id":   project,
		"project_from": engine.OriginResource,
	}
	return &Plan{Preview: preview, Execute: func(ctx context.Context) (string, bool) {
		// A confirmed call builds its own plan from the current zone. Never
		// reuse the list another call saw before the person gave consent.
		op, err := cli.SetPrivateZoneVPCs(ctx, zoneID, remaining)
		if err != nil {
			return errAnswer(err, out), true
		}
		if op.ID, _ = nonPlaceholderCloudID(op.ID); op.ID == "" {
			return errAnswer(noID("operation"), out), true
		}
		out["operation_id"] = op.ID
		if op.Error != nil {
			return errAnswer(clierrors.New(clierrors.CodeAPIError, i18n.Tf("Cloud.ru could not unlink the VPC: %s (code %d)",
				"Cloud.ru не смог снять связь с VPC: %s (код %d)", quoteCloud(op.Error.Message), op.Error.Code), ""), out), true
		}
		if op.Done {
			out["status"] = "unlinked"
			out["message"] = i18n.T("VPC unlinked", "Приватная зона DNS: связь снята")
		} else {
			out["status"] = "unlinking"
			read := "dns_operation"
			if callerOf(ctx) != nil {
				read = "evo dns operation"
			}
			out["message"] = i18n.Tf("Unlinking the VPC. Check progress with %s.",
				"Идёт снятие связи с VPC. Ход операции покажет «%s».", read)
			nextStep(out, "dns_operation", map[string]any{"operation_id": op.ID})
		}
		return toJSON(out), false
	}}, nil
}

// The private API also answers 403 for an ID owned by the public API.
// Only a matching public card identifies that case. Preserve the refusal
// of the private API if the public card cannot be read.
func privateZoneForUnlink(ctx context.Context, cli *dns.Client, zoneID string) (map[string]any, string, error) {
	zone, err := cli.GetZone(ctx, "private", zoneID)
	var ae *dns.APIError
	public := errors.As(err, &ae) && ae.Status == http.StatusForbidden
	if public {
		card, readErr := cli.GetZone(ctx, "public", zoneID)
		if readErr != nil {
			return nil, "", err
		}
		zone = card
	} else if err != nil {
		return nil, "", err
	}
	if id, _ := zone["id"].(string); !strings.EqualFold(id, zoneID) {
		return nil, "", dnsZoneInvalid("id")
	}
	project, _ := zone["projectId"].(string)
	if !isUUID(project) {
		return nil, "", dnsZoneInvalid("projectId")
	}
	if alias, exists := zone["project_id"]; exists {
		id, _ := alias.(string)
		if !strings.EqualFold(id, project) {
			return nil, "", dnsZoneInvalid("project_id")
		}
	}
	if cli.ProjectID() != "" && !strings.EqualFold(cli.ProjectID(), project) {
		return nil, "", clierrors.New(clierrors.CodeNotFound,
			i18n.Tf("DNS zone %s is not in the selected project.", "Зона DNS %s отсутствует в выбранном проекте.", zoneID),
			i18n.T("Use the ID of a private zone from dns_zones.", "Возьмите ID приватной зоны из вывода «evo dns zones»."))
	}
	if public {
		return nil, "", usageErr("This DNS zone is public. Only private DNS zones have VPC links.",
			"Эта зона DNS публичная. Связи с VPC есть только у приватных зон DNS.")
	}
	return zone, project, nil
}

// The API replaces the whole list. Keep other links exactly as returned and
// refuse a malformed response before it could turn into a partial replacement.
func otherZoneVPCs(zone map[string]any, vpcID string) ([]string, bool, error) {
	if state, ok := zone["state"].(string); !ok && zone["state"] != nil {
		return nil, false, dnsZoneInvalid("state")
	} else if state != "" && state != "ok" {
		return nil, false, clierrors.New(clierrors.CodeUsage, i18n.Tf("The private zone is in state %s.", "Состояние приватной зоны — %s.", quoteCloud(state)),
			i18n.T("Check the zone with dns_zone_get and retry when it is ready.", "Проверьте зону командой «evo dns zone-get» и повторите отвязку, когда она будет готова."))
	}
	raw, ok := zone["linkedVpcIds"].([]any)
	if zone["linkedVpcIds"] != nil && !ok {
		return nil, false, dnsZoneInvalid("linkedVpcIds")
	}
	remaining := make([]string, 0, len(raw))
	found := false
	for _, v := range raw {
		id, _ := v.(string)
		if !isUUID(id) {
			return nil, false, dnsZoneInvalid("linkedVpcIds")
		}
		if strings.EqualFold(id, vpcID) {
			found = true
		} else {
			remaining = append(remaining, id)
		}
	}
	return remaining, found, nil
}

func dnsZoneInvalid(field string) error {
	return clierrors.New(clierrors.CodeAPIError, i18n.Tf("The DNS zone has an invalid %s field.", "Ответ о зоне DNS содержит некорректное поле %s.", field), "")
}

// --- Operations ---

func (s *Registry) handleDnsOperation(ctx context.Context, args map[string]any) (string, bool) {
	id := stringArg(args, "operation_id")
	if id == "" {
		return usageT("'operation_id' is required", "нужен 'operation_id'"), true
	}
	cli, err := s.dnsClient(ctx)
	if err != nil {
		return errResult(err), true
	}
	return s.networkOperation(ctx, "dns_record_create", args, func(ctx context.Context) (any, error) { return cli.GetOperation(ctx, id) })
}

// --- Records ---

// recordValues collects values from a `values` array and/or a single `value`.
// recordValueArgs checks the values of dns_record_create before the
// preview: value or values, not both (the description offers one or the
// other; both were merged without a word), and no value of only spaces —
// " " went to the API as the record's value (release audit, REL-11).
func recordValueArgs(args map[string]any) error {
	if err := blankArgs(args, "value"); err != nil {
		return err
	}
	raw, _ := args["values"].([]any)
	if len(raw) > 0 && stringArg(args, "value") != "" {
		return clierrors.New(clierrors.CodeUsage,
			i18n.T("pass value or values, not both", "укажите value или values, не оба"),
			i18n.T("value is one record value; values is an array for several.",
				"value — одно значение записи; values — массив для нескольких."))
	}
	for i, v := range raw {
		if s, _ := v.(string); s != "" && strings.TrimSpace(s) == "" {
			return clierrors.New(clierrors.CodeUsage,
				i18n.Tf("empty value of values[%d]: it is only spaces", "пустое значение values[%d]: в нём только пробелы", i),
				i18n.T("Pass the record values, or leave out the empty ones.", "Передайте значения записи или уберите пустые."))
		}
	}
	return nil
}

func recordValues(args map[string]any) []string {
	var vals []string
	if raw, ok := args["values"].([]any); ok {
		for _, v := range raw {
			if s, ok := v.(string); ok && s != "" {
				vals = append(vals, s)
			}
		}
	}
	if v := stringArg(args, "value"); v != "" {
		vals = append(vals, v)
	}
	return vals
}

func (s *Registry) handleDnsRecords(ctx context.Context, args map[string]any) (string, bool) {
	zoneID := stringArg(args, "zone_id")
	if zoneID == "" {
		return usageT("'zone_id' is required (from dns_zones)", "нужен 'zone_id' (из dns_zones)"), true
	}
	cli, err := s.dnsClient(ctx)
	if err != nil {
		return errResult(err), true
	}
	vis, err := dnsZoneVisibility(ctx, cli, args, zoneID)
	if err != nil {
		return errResult(err), true
	}
	items, err := cli.ListRecords(ctx, vis, zoneID)
	if err != nil {
		return errResult(err), true
	}
	out := make([]map[string]any, 0, len(items))
	for _, m := range items {
		record := map[string]any{"id": m["id"], "name": m["name"], "type": m["type"], "values": m["values"], "ttl": m["ttl"]}
		if state := madeState(m); state != "" {
			record["status"] = state
		}
		out = append(out, record)
	}
	return toJSON(map[string]any{"records": out}), false
}

func (s *Registry) handleDnsRecordGet(ctx context.Context, args map[string]any) (string, bool) {
	id := stringArg(args, "record_id")
	if id == "" {
		return usageT("'record_id' is required (from dns_records)", "нужен 'record_id' (из dns_records)"), true
	}
	cli, err := s.dnsClient(ctx)
	if err != nil {
		return errResult(err), true
	}
	vis, err := dnsRecordVisibility(ctx, cli, args, id)
	if err != nil {
		return errResult(err), true
	}
	m, err := dnsGetRecord(ctx, cli, vis, id)
	if err != nil {
		return errResult(err), true
	}
	return toJSON(m), false
}

// dnsRecordTypes are the record types dns_record_create takes, in the
// spelling the API takes: lower case (swagger: "a, aaaa, srv, cname, mx, ns,
// spf, txt, caa"). record_type=A was a 400 "invalid argument" (release
// audit, L-16); the schema's enum matches any case and passes it on lower.
var dnsRecordTypes = []string{"a", "aaaa", "cname", "mx", "ns", "spf", "txt", "caa", "srv"}

// A zone's domain establishes whether a dotted owner belongs to this zone.
// Cache the scoped catalogue lookup for the plan and the intent of the same call.
type recordZone struct {
	client                 *dns.Client
	id, visibility, domain string
}

var errRecordZoneNotListed = errors.New(i18n.T("DNS zone absent from the project catalogue", "в каталоге проекта нет зоны DNS"))

func (r *Registry) dnsRecordZone(ctx context.Context, zoneID, visibility string) (recordZone, error) {
	eng, err := r.engineFor(ctx, nil)
	if err != nil {
		return recordZone{}, err
	}
	zoneID = projectscope.Canonical(zoneID)
	mode := ""
	if pager.IsInventoryRead(ctx) {
		mode = "\x00inventory"
	}
	key := "dns-zone\x00" + projectscope.Canonical(eng.Config.ProjectID) + "\x00" + zoneID + "\x00"
	if visibility == "" {
		// An explicit visibility selects the API even after a cut (the
		// other API may be forbidden). Reuse only that choice across modes.
		for _, vis := range []string{"public", "private"} {
			if z, err := onceACall[recordZone](resolvedOnly(ctx), key+vis+mode, nil); err == nil {
				return z, nil
			}
			if mode != "" {
				if _, err := onceACall[recordZone](resolvedOnly(ctx), key+vis, nil); err == nil {
					visibility = vis
					break
				}
			}
		}
	}
	return onceACall(ctx, key+visibility+mode, func() (recordZone, error) {
		cli, err := dnsClientForEngine(ctx, eng)
		if err != nil {
			return recordZone{}, err
		}
		visibilities := []string{"public", "private"}
		if visibility != "" {
			visibilities = []string{visibility}
		}
		for _, vis := range visibilities {
			catalogueKey := "dns-zone-catalogue\x00" + cli.ProjectID() + "\x00" + vis + mode
			zones, err := onceACall(ctx, catalogueKey, func() ([]map[string]any, error) { return cli.ListZones(ctx, vis) })
			if err != nil {
				return recordZone{}, err
			}
			domain := ""
			for _, row := range zones {
				id := projectscope.Canonical(stringArg(row, "id"))
				if id == "" {
					return recordZone{}, pager.Incomplete(i18n.T("a DNS zone has no id", "у зоны DNS нет ID"))
				}
				if id != zoneID {
					continue
				}
				if domain != "" {
					return recordZone{}, pager.Incomplete(i18n.T("the DNS zone ID occurs more than once", "ID зоны DNS встречается в списке несколько раз"))
				}
				domain = strings.TrimSuffix(asciiLower(stringArg(row, "domain")), ".")
				if domain == "" || invalidDNSOwner(domain) {
					return recordZone{}, pager.Incomplete(i18n.T("the DNS zone has no usable domain", "у зоны DNS нет корректного домена"))
				}
			}
			if domain != "" {
				return recordZone{cli, zoneID, vis, domain}, nil
			}
		}
		return recordZone{}, clierrors.Wrap(clierrors.CodeNotFound,
			i18n.Tf("DNS zone %s is not listed in this project", "зона DNS %s отсутствует в списке этого проекта", zoneID),
			i18n.T("See dns_zones for the zone ids.", "ID зон — в выводе dns_zones."), errRecordZoneNotListed)
	})
}

// A live delete already resolved the record's visibility by ID. Once the
// record disappears, require its absence by ID and positive evidence for the
// receipt's zone in that same visibility. The other API may be forbidden.
func (r *Registry) dnsRecordZoneForDeletion(ctx context.Context, args map[string]any, id, zone string, gone bool) (recordZone, bool) {
	cli, err := r.dnsClient(ctx)
	if err != nil {
		return recordZone{}, false
	}
	visibility := stringArg(args, "type")
	if !gone {
		visibility, err = dnsRecordVisibility(ctx, cli, args, id)
		if err != nil {
			return recordZone{}, false
		}
	}
	for _, vis := range []string{"public", "private"} {
		if visibility != "" && visibility != vis {
			continue
		}
		if gone {
			if _, err := readDNSRecord(ctx, cli, vis, id); !dnsRecordGone(err) {
				continue
			}
		}
		if z, err := r.dnsRecordZone(ctx, zone, vis); err == nil {
			return z, true
		}
	}
	return recordZone{}, false
}

func asciiLower(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + 'a' - 'A'
		}
		return r
	}, s)
}

func invalidDNSOwner(s string) bool {
	return strings.IndexFunc(s, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }) >= 0 ||
		strings.HasPrefix(s, ".") || strings.Contains(s, "..")
}

func relativeDNSName(name, domain string) (string, error) {
	if name == "" || invalidDNSOwner(name) {
		return "", usageErr("invalid DNS record name", "недопустимое имя DNS-записи")
	}
	lower := asciiLower(name)
	bare := strings.TrimSuffix(lower, ".")
	switch {
	case bare == domain:
		return "@", nil
	case domain != "" && strings.HasSuffix(bare, "."+domain):
		return strings.TrimSuffix(bare, "."+domain), nil
	case !strings.Contains(lower, "."):
		return lower, nil
	default:
		return "", usageErr("a dotted record name must belong to the selected DNS zone", "имя записи с точкой должно принадлежать выбранной зоне DNS")
	}
}

func dnsCreateRecordArgs(args map[string]any) (zone, name, typ string, values []string, err error) {
	zone, name, typ = projectscope.Canonical(stringArg(args, "zone_id")), stringArg(args, "name"), strings.ToLower(stringArg(args, "record_type"))
	values = recordValues(args)
	if err = recordValueArgs(args); err != nil {
		return
	}
	if zone == "" || name == "" || typ == "" || len(values) == 0 {
		err = usageErr("'zone_id', 'name', 'record_type' (a/aaaa/cname/mx/ns/spf/txt/caa/srv) and 'value'/'values' are required", "нужны 'zone_id', 'name', 'record_type' (a/aaaa/cname/mx/ns/spf/txt/caa/srv) и 'value' или 'values'")
	} else if !slices.Contains(dnsRecordTypes, typ) {
		err = usageErr("record_type: the value is not one of %s", "record_type: значение не входит в список: %s", strings.Join(dnsRecordTypes, ", "))
	}
	return
}

func dnsRecordTarget(ctx context.Context, r *Registry, args map[string]any) (string, string, error) {
	id, name, typ, _, err := dnsCreateRecordArgs(args)
	if err != nil {
		return "", "", err
	}
	z, err := r.dnsRecordZone(ctx, id, stringArg(args, "type"))
	if err != nil {
		return "", "", err
	}
	relative, err := relativeDNSName(name, z.domain)
	if err != nil {
		return "", "", err
	}
	return relative + "\x00" + typ, "zone_id=" + id, nil
}

func (r *Registry) legacyDNSNameMatches(ctx context.Context, args map[string]any, oldName, key string) bool {
	z, err := r.dnsRecordZone(resolvedOnly(ctx), stringArg(args, "zone_id"), stringArg(args, "type"))
	if err != nil {
		return true
	}
	relative, err := relativeDNSName(oldName, z.domain)
	name, _, _ := strings.Cut(key, "\x00")
	return err != nil || relative == name
}

func (z recordZone) records(ctx context.Context) ([]map[string]any, error) {
	rows, err := z.client.ListRecords(ctx, z.visibility, z.id)
	if err != nil {
		return nil, err
	}
	return keyedDNSRecords(rows, z.domain)
}

// A scoped list can echo the relative owner sent to the API, including its
// interior dots. A terminating dot always denotes an absolute name.
var nestedDNSOwner = regexp.MustCompile(`^(?:\*|[A-Za-z0-9_-]{1,63})(?:\.[A-Za-z0-9_-]{1,63})+$`)

func listedDNSName(raw, domain string) (string, error) {
	name, err := relativeDNSName(raw, domain)
	if err != nil && domain != "" && len(raw)+1+len(domain) <= 253 && nestedDNSOwner.MatchString(raw) {
		return asciiLower(raw), nil
	}
	return name, err
}

func keyedDNSRecords(rows []map[string]any, domain string) ([]map[string]any, error) {
	for _, row := range rows {
		name, err := listedDNSName(stringArg(row, "name"), domain)
		typ := stringArg(row, "type")
		if err != nil || strings.TrimSpace(typ) == "" {
			return nil, pager.Incomplete(i18n.T("a DNS record has no usable name or type", "у DNS-записи нет корректного имени или типа"))
		}
		row["name"] = name + "\x00" + asciiLower(typ)
	}
	return rows, nil
}

func (r *Registry) listedDNSRecord(ctx context.Context, zoneID, key string) (map[string]any, error) {
	z, err := r.dnsRecordZone(ctx, zoneID, "")
	if err != nil {
		return nil, err
	}
	rows, err := z.records(ctx)
	if err != nil {
		return nil, err
	}
	return uniqueLiveName(rows, key)
}

// planDnsRecordCreate plans dns_record_create (D35): the zone and its
// records are read before the question — a zone that is not there is
// NOT_FOUND and a record of the same name and type is the taken name, both
// before consent, not after it (W6, G13-3).
func (s *Registry) planDnsRecordCreate(ctx context.Context, args map[string]any) (*Plan, error) {
	zoneID, name, rtype, vals, err := dnsCreateRecordArgs(args)
	if err != nil {
		return nil, err
	}
	ttl := pgInt(args, "ttl", 300)
	z, err := s.dnsRecordZone(ctx, zoneID, stringArg(args, "type"))
	if err != nil {
		return nil, err
	}
	name, err = relativeDNSName(name, z.domain)
	if err != nil {
		return nil, err
	}
	key := name + "\x00" + rtype
	existing, err := z.records(ctx)
	if err != nil {
		return nil, fmt.Errorf(i18n.T("check the record is new: list records: %w", "проверка, что записи ещё нет: список записей: %w"), err)
	}
	row, err := uniqueLiveName(existing, key)
	if err != nil {
		return nil, err
	}
	if row != nil {
		return answered(errAnswer(clierrors.New(clierrors.CodeUsage,
			i18n.Tf("a %s record named %s already exists in this zone", "в этой зоне уже есть запись %s с именем %s", rtype, quoteCloud(name)),
			i18n.T("Use dns_records to inspect the existing record.", "Посмотрите существующую запись через dns_records.")), map[string]any{"existing_id": row["id"]}), true), nil
	}
	record := strings.ToUpper(rtype)
	article := "a"
	if strings.ContainsAny(record[:1], "AEFHILMNORSX") {
		article = "an"
	}
	vis := z.visibility
	provenProject := ""
	if z.client != nil {
		provenProject = z.client.ProjectID()
	}
	return &Plan{
		provenProject: provenProject,
		Preview: map[string]any{
			"project_id":   z.client.ProjectID(),
			"project_from": engine.OriginResource,
			"message": i18n.Tf("dns_record_create adds "+article+" %s record %q → %v (ttl %d) in %s zone %s (async).",
				"dns_record_create добавляет запись %s %q → %v (ttl %d) в зону (%s) %s (асинхронно).", record, name, vals, ttl, vis, zoneID),
			"will_create": map[string]any{"name": name, "type": rtype, "values": vals, "ttl": ttl},
		},
		Execute: func(ctx context.Context) (string, bool) {
			body := map[string]any{
				dns.ZoneIDParam(vis): zoneID,
				"name":               name,
				"type":               rtype,
				"values":             vals,
				"ttl":                ttl,
			}
			op, err := z.client.CreateRecord(httpretry.Once(ctx), vis, body)
			var rawOpID, rawResID string
			if op != nil {
				rawOpID, rawResID = op.ID, op.ResourceID
			}
			if err != nil {
				return lostCreate(ctx, "dns_record_create", z.records, i18n.T("DNS record", "запись DNS"), key, nil, "dns_records zone_id="+zoneID, fmt.Errorf(i18n.T("create record: %w", "создание записи: %w"), err))
			}
			if _, ok := nonPlaceholderCloudID(rawOpID); !ok {
				return lostCreate(ctx, "dns_record_create", z.records, i18n.T("DNS record", "запись DNS"), key, nil, "dns_records zone_id="+zoneID, fmt.Errorf(i18n.T("create record: %w", "создание записи: %w"), noID("operation")))
			}
			if failure := markAccepted(ctx, rawOpID, rawResID); failure != "" {
				return failure, true
			}
			out := map[string]any{"status": "creating", "operation_id": rawOpID}
			if strings.TrimSpace(rawResID) != "" {
				out["record_id"] = rawResID
			}
			if opID, ok := validCloudUUID(rawOpID); ok {
				out["operation_id"] = opID
				out["note"] = i18n.T("Async — poll dns_operation(operation_id).", "Асинхронно — опрашивайте evo dns operation <operation_id>.")
				nextStep(out, "dns_operation", map[string]any{"operation_id": opID})
			} else {
				out["note"] = i18n.Tf("Async — check DNS records with %s.", "Асинхронно — проверяйте записи через %s.", networkReadHint(ctx, "dns_records", args))
				nextStep(out, "dns_records", map[string]any{"zone_id": zoneID})
			}
			return toJSON(out), false
		},
	}, nil
}

func (s *Registry) planDnsRecordDelete(ctx context.Context, args map[string]any) (*Plan, error) {
	id := stringArg(args, "record_id")
	if id == "" {
		return nil, usageErr("'record_id' is required (from dns_records)", "нужен 'record_id' (из dns_records)")
	}
	cli, err := s.dnsClient(ctx)
	if err != nil {
		return nil, err
	}
	vis, rec, err := dnsRecordLookup(ctx, cli, args, id)
	if err != nil {
		return answered(s.deleteFailed("dns_record_delete", id, err)), nil
	}
	// With type the record was not looked up: one that is not there is
	// already deleted (D26).
	if stringArg(args, "type") != "" {
		rec, err = dnsGetRecord(ctx, cli, vis, id)
		if err != nil {
			return answered(s.deleteFailed("dns_record_delete", id, err)), nil
		}
	}
	if s.projectBound {
		// Record cards normally identify the project only through the zone.
		target, _ := targetOfCall(ctx, "dns_record_delete")
		zone := firstNonEmptyStr(stringArg(rec, vis+"ZoneId"), stringArg(rec, vis+"_zone_id"))
		if !projectscope.SameExactID(stringArg(rec, "id"), id) || !projectscope.SameExactID(zone, target.dnsZone) ||
			(projectField(rec) != "" && !deleteProjectMatches(ctx, rec, cli.ProjectID())) {
			return nil, notInProject(kindDNSRecord, id)
		}
	}
	if early := s.dnsDeleteState("dns_record_delete", "dns_record_get", vis, id, rec); early != nil {
		return early, nil
	}
	preview := map[string]any{"message": i18n.Tf("dns_record_delete deletes %s record %s (async).",
		"dns_record_delete удаляет запись (%s) %s (асинхронно).", vis, id)}
	var provenNames []string
	if rName, rType := stringArg(rec, "name"), strings.ToLower(firstNonEmptyStr(stringArg(rec, "type"), stringArg(rec, "record_type"))); rName != "" && rType != "" {
		provenNames = []string{strings.ToLower(rName) + "\x00" + rType}
	}
	provenParent := parentRef("zone_id", firstNonEmptyStr(stringArg(rec, vis+"ZoneId"), stringArg(rec, vis+"_zone_id"), stringArg(rec, "zoneId"), stringArg(rec, "zone_id")))
	return &Plan{
		provenProject:    firstNonEmptyStr(projectField(rec), cli.ProjectID()),
		provenVisibility: vis,
		provenNames:      provenNames,
		provenParent:     provenParent,
		Preview:          preview,
		Execute: func(ctx context.Context) (string, bool) {
			op, err := dnsDeleteRecord(ctx, cli, vis, id)
			if err != nil {
				return s.deleteFailed("dns_record_delete", id, fmt.Errorf(i18n.T("delete record: %w", "удаление записи: %w"), err))
			}
			read := func(ctx context.Context, operation string) (*dns.Operation, error) {
				result, err := cli.GetOperation(ctx, operation)
				if err == nil && (operation == "" || result.ID != operation || result.ResourceID != "" && result.ResourceID != id) {
					return nil, pager.Incomplete(i18n.T("the operation does not identify this DNS record deletion", "операция не подтверждает удаление этой DNS-записи"))
				}
				return result, err
			}
			watch := opWatch("dns_record_delete", id, map[string]any{"id": id}, op.ID, "dns_operation", read)
			if watch.next == "dns_record_get" {
				watch.nextArgs["type"] = vis
			}
			if msg, code, failed := opFailure(opToMap(op)["error"]); failed {
				return deleteOperationRefused(ctx, watch, msg, code)
			}
			if failure := markAccepted(ctx, op.ID, id); failure != "" {
				return failure, true
			}
			return deleteOutcome(ctx, args, watch)
		}}, nil
}
