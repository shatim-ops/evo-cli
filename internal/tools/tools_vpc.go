// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strings"

	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/pager"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/vpc"
)

// vpcClient builds an authenticated VPC client (standalone → newEngine token is enough).
func (s *Registry) vpcClient(ctx context.Context) (*vpc.Client, error) {
	eng, err := s.engineFor(ctx, nil)
	if err != nil {
		return nil, err
	}
	tok, err := eng.Auth.Token(ctx)
	if err != nil {
		return nil, err
	}
	return vpc.New(tok.Value, eng.Config.ProjectID, ""), nil
}

// --- VPCs: read ---

func (s *Registry) handleVpcList(ctx context.Context, args map[string]any) (string, bool) {
	cli, err := s.vpcClient(ctx)
	if err != nil {
		return errResult(err), true
	}
	items, err := cli.ListVPCs(ctx)
	if err != nil {
		return errResult(err), true
	}
	out := make([]map[string]any, 0, len(items))
	for _, m := range items {
		row := map[string]any{"id": m["id"], "name": m["name"], "default": m["default"], "type": m["type"]}
		if st, ok := m["status"]; ok {
			row["status"] = st
		}
		if st, ok := m["state"]; ok {
			row["state"] = st
		}
		out = append(out, row)
	}
	return toJSON(map[string]any{"vpcs": out}), false
}

func (s *Registry) handleVpcGet(ctx context.Context, args map[string]any) (string, bool) {
	id := stringArg(args, "id")
	if id == "" {
		return usageT("'id' is required (from vpc_list)", "нужен 'id' (из vpc_list)"), true
	}
	cli, err := s.vpcClient(ctx)
	if err != nil {
		return errResult(err), true
	}
	m, err := cli.GetVPC(ctx, id)
	if err != nil {
		return errResult(err), true
	}
	return toJSON(m), false
}

// --- VPCs: mutations ---

func (s *Registry) planVpcCreate(ctx context.Context, args map[string]any) (*Plan, error) {
	name := stringArg(args, "name")
	if name == "" {
		return answered(usageT("'name' is required", "нужен 'name'"), true), nil
	}
	cli, err := s.vpcClient(ctx)
	if err != nil {
		return nil, err
	}
	// A second VPC of the same name: refused before the consent, as every
	// other create (fault matrix, process audit 1.2.1: a repeated vpc_create
	// made one more; the VPC spec documents no refusal of a taken name).
	list := func(ctx context.Context) ([]map[string]any, error) {
		return namedResources(cli.ListVPCs(ctx))
	}
	existing, err := list(ctx)
	if err != nil {
		return nil, fmt.Errorf(i18n.T("check the name is free: list VPCs: %w", "проверка, что имя свободно: список VPC: %w"), err)
	}
	if id, st, ok := takenName(existing, name); ok {
		return answered(nameTakenResult("VPC", name, id, st, "vpc_get id="+quoteCloud(id))), nil
	}
	preview := map[string]any{
		"message": i18n.Tf("vpc_create creates a new VPC %q (async).",
			"vpc_create создаёт новый VPC %q (асинхронно).", name),
		"preview": willPreview(engine.ResourceVPC, name, "", nil, nil),
	}
	return &Plan{Preview: preview, Execute: func(ctx context.Context) (string, bool) {
		body := map[string]any{"projectId": cli.ProjectID(), "name": name}
		if d := stringArg(args, "description"); d != "" {
			body["description"] = d
		}
		op, err := cli.CreateVPC(ctx, body)
		if err != nil || op.ID == "" {
			if err == nil {
				err = noID("operation")
			}
			return lostCreate(ctx, "vpc_create", list, "VPC", name, nil, "vpc_list", fmt.Errorf(i18n.T("create vpc: %w", "создание vpc: %w"), err))
		}
		if failure := markAccepted(ctx, op.ID, op.ResourceID); failure != "" {
			return failure, true
		}
		out := map[string]any{"status": "creating", "operation_id": op.ID, "note": i18n.T("Async — poll vpc_operation(operation_id); then vpc_get for the status.",
			"Асинхронно — опрашивайте evo vpc operation <operation_id>; затем статус покажет evo vpc get.")}
		// The VPC's id is in the create's answer: named at once (fault matrix,
		// process audit 1.2.1; as pg_create, N-07).
		if op.ResourceID != "" {
			out["vpc_id"] = op.ResourceID
		} else {
			out["note"] = i18n.T("Async — poll vpc_operation(operation_id); then vpc_list for the id.",
				"Асинхронно — опрашивайте evo vpc operation <operation_id>; затем id покажет evo vpc list.")
		}
		s.goingOn(ctx, out, "vpc_operation", op.ID, op.ResourceID, nil)
		return toJSON(out), false
	}}, nil
}

func (s *Registry) planVpcDelete(ctx context.Context, args map[string]any) (*Plan, error) {
	id := stringArg(args, "id")
	if id == "" {
		return nil, usageErr("'id' is required (from vpc_list)", "нужен 'id' (из vpc_list)")
	}
	cli, err := s.vpcClient(ctx)
	if err != nil {
		return nil, err
	}
	var verified bool
	plan := s.deletePlan("vpc_delete", "vpc_delete deletes VPC %s (async). Its subnets/resources must be removed first.",
		"vpc_delete удаляет VPC %s (асинхронно). Сначала нужно удалить его подсети и ресурсы.",
		id, func() (map[string]any, error) {
			row, err := cli.GetVPC(ctx, id)
			if err != nil {
				return nil, err
			}
			// H9 admitted the target before planning. Check the fresh card
			// against that admission even when consent skips namedProject.
			project := projectField(row)
			alias := stringArg(row, "projectId")
			verified = projectscope.SameExactID(stringArg(row, "id"), id) &&
				(alias == "" || projectscope.SameExactID(alias, project))
			if target, bound := targetOfCall(ctx, "vpc_delete"); bound &&
				(!verified || target.id != id || !projectscope.SameExactID(project, callProject(ctx))) {
				return nil, notInProject(kindVPC, id)
			}
			if err := stackDeleteCheckOf(ctx).verifyCandidateCard(row, id, "vpc_delete"); err != nil {
				return nil, err
			}
			return row, nil
		},
		func(ctx context.Context) (string, bool) {
			op, err := cli.DeleteVPC(ctx, id)
			if err != nil {
				return s.deleteFailed("vpc_delete", id, fmt.Errorf(i18n.T("delete vpc: %w", "удаление vpc: %w"), err))
			}
			watch := opWatch("vpc_delete", id, map[string]any{"id": id}, op.ID, "vpc_operation", cli.GetOperation)
			return acceptedDeleteOutcome(ctx, args, watch, op)
		})
	// Only this plan's card can supply its preview. Leave incomplete
	// cards to namedProject's usual lookup and warning.
	if plan.Preview != nil && verified && projectscope.IsNonZeroUUID(plan.provenProject) && !confirmAttempted(ctx) {
		plan.Preview["project_id"] = plan.provenProject
		plan.Preview["project_from"] = engine.OriginResource
		if note := s.otherProjectNote(ctx, kindVPC, id, plan.provenProject, args); note != "" {
			plan.Preview["project_note"] = note
		}
	}
	return plan, nil
}

func (s *Registry) handleVpcOperation(ctx context.Context, args map[string]any) (string, bool) {
	id := stringArg(args, "operation_id")
	if id == "" {
		return usageT("'operation_id' is required", "нужен 'operation_id'"), true
	}
	cli, err := s.vpcClient(ctx)
	if err != nil {
		return errResult(err), true
	}
	return s.networkOperation(ctx, "vpc_route_create", args, func(ctx context.Context) (any, error) { return cli.GetOperation(ctx, id) })
}

// --- Static routes ---

func (s *Registry) handleVpcRoutes(ctx context.Context, args map[string]any) (string, bool) {
	vpcID := stringArg(args, "vpc_id")
	if vpcID == "" {
		return usageT("'vpc_id' is required (from vpc_list)", "нужен 'vpc_id' (из vpc_list)"), true
	}
	cli, err := s.vpcClient(ctx)
	if err != nil {
		return errResult(err), true
	}
	candidates := s.snapshotStandaloneRouteDeletes(ctx, vpcID)
	items, err := cli.ListRoutes(ctx, vpcID)
	if err != nil {
		return errResult(err), true
	}
	s.reconcileStandaloneRouteDeletes(ctx, vpcID, items, candidates)
	out := make([]map[string]any, 0, len(items))
	for _, m := range items {
		out = append(out, map[string]any{"id": m["id"], "subnet": m["subnet"], "next_hop_type": m["nextHopType"], "status": m["status"]})
	}
	return toJSON(map[string]any{"routes": out}), false
}

func routeNextHopNotBoth() error {
	return clierrors.New(clierrors.CodeUsage,
		i18n.T("pass one next hop: next_hop_vm_id, next_hop_vip_id or next_hop_magic_router_id",
			"укажите один следующий узел: next_hop_vm_id, next_hop_vip_id или next_hop_magic_router_id"), "")
}

// routeNextHop builds the nextHop object from vm_id+interface_id, vip_id, or magic_router_id.
// Two next hops given, or one of only spaces, is USAGE: the first of vm,
// vip and magic router was taken and the others dropped without a word
// (break r4, R4-11, as vm_get).
func routeNextHop(args map[string]any) (map[string]any, error) {
	ref, key, err := oneOfArgs(args, routeNextHopNotBoth(),
		"next_hop_vm_id", "next_hop_vip_id", "next_hop_magic_router_id")
	if err != nil {
		return nil, err
	}
	switch key {
	case "next_hop_vm_id":
		iface := stringArg(args, "next_hop_interface_id")
		if iface == "" {
			return nil, errors.New(i18n.T("next_hop_interface_id is required with next_hop_vm_id", "с next_hop_vm_id нужен next_hop_interface_id"))
		}
		return map[string]any{"virtualMachine": map[string]any{
			"virtualMachine": map[string]any{"id": ref},
			"interface":      map[string]any{"id": iface},
		}}, nil
	case "next_hop_vip_id":
		return map[string]any{"vip": map[string]any{"vips": []map[string]any{{"id": ref}}}}, nil
	case "next_hop_magic_router_id":
		return map[string]any{"magicRouter": map[string]any{
			"magicRouter": map[string]any{"id": ref},
			"azName":      stringArg(args, "next_hop_az"),
		}}, nil
	}
	return nil, errors.New(i18n.T("a next hop is required: next_hop_vm_id+next_hop_interface_id, or next_hop_vip_id, or next_hop_magic_router_id+next_hop_az", "нужен следующий узел: next_hop_vm_id+next_hop_interface_id, next_hop_vip_id или next_hop_magic_router_id+next_hop_az"))
}

func vpcRouteTarget(_ context.Context, _ *Registry, args map[string]any) (string, string, error) {
	vpcID := projectscope.Canonical(stringArg(args, "vpc_id"))
	prefix, err := netip.ParsePrefix(stringArg(args, "subnet"))
	if vpcID == "" || err != nil {
		return "", "", usageErr("'vpc_id' and 'subnet' (destination CIDR, e.g. 192.168.0.0/24) are required", "нужны 'vpc_id' и 'subnet' (CIDR назначения, например 192.168.0.0/24)")
	}
	return prefix.Masked().String(), "vpc_id=" + vpcID, nil
}

func (s *Registry) planVpcRouteCreate(ctx context.Context, args map[string]any) (*Plan, error) {
	vpcID := projectscope.Canonical(stringArg(args, "vpc_id"))
	subnet, _, err := vpcRouteTarget(ctx, s, args)
	if err != nil {
		return nil, err
	}
	nextHop, err := routeNextHop(args)
	if err != nil {
		return nil, err
	}
	cli, err := s.vpcClient(ctx)
	if err != nil {
		return nil, err
	}
	// A route is known by its destination: a repeat after a lost answer
	// added a second route to it (fault matrix, process audit 1.2.1).
	list := func(ctx context.Context) ([]map[string]any, error) {
		routes, err := cli.ListRoutes(ctx, vpcID)
		if err != nil {
			return nil, err
		}
		routes, err = dedupeVpcRoutes(routes)
		if err != nil {
			return nil, err
		}
		listed := make([]map[string]any, 0, len(routes))
		for _, r := range routes {
			rawStatus, _, _ := vpc.RouteState(r)
			listed = append(listed, map[string]any{"id": r["id"], "name": r["subnet"], "status": rawStatus})
		}
		return namedResources(listed, nil)
	}
	existing, err := list(ctx)
	if err != nil {
		return nil, fmt.Errorf(i18n.T("check the destination is free: list routes: %w", "проверка, что назначение свободно: список маршрутов: %w"), err)
	}
	match, err := uniqueLiveName(existing, subnet)
	if err != nil {
		return nil, err
	}
	if match != nil {
		return answered(nameTakenResult(i18n.T("static route", "статический маршрут"), subnet, stringArg(match, "id"), madeState(match), "vpc_routes vpc_id="+vpcID)), nil
	}
	preview := map[string]any{
		"message": i18n.Tf("vpc_route_create adds a static route %s in VPC %s (async).",
			"vpc_route_create добавляет статический маршрут %s в VPC %s (асинхронно).", subnet, vpcID),
		"preview": willPreview(engine.ResourceVPCRoute, subnet, "", args, []string{"vpc_id",
			"next_hop_vm_id", "next_hop_interface_id", "next_hop_vip_id", "next_hop_magic_router_id", "next_hop_az"}),
	}
	return &Plan{Preview: preview, Execute: func(ctx context.Context) (string, bool) {
		body := map[string]any{"vpcId": vpcID, "projectId": cli.ProjectID(), "subnet": subnet, "nextHop": nextHop}
		if d := stringArg(args, "description"); d != "" {
			body["description"] = d
		}
		op, err := cli.CreateRoute(ctx, vpcID, body)
		var rawOpID, rawResID string
		if op != nil {
			rawOpID, rawResID = op.ID, op.ResourceID
		}
		if err != nil {
			return lostCreate(ctx, "vpc_route_create", list, i18n.T("static route", "статический маршрут"), subnet, nil, "vpc_routes vpc_id="+vpcID, fmt.Errorf(i18n.T("create route: %w", "создание маршрута: %w"), err))
		}
		if _, ok := nonPlaceholderCloudID(rawOpID); !ok {
			return lostCreate(ctx, "vpc_route_create", list, i18n.T("static route", "статический маршрут"), subnet, nil, "vpc_routes vpc_id="+vpcID, fmt.Errorf(i18n.T("create route: %w", "создание маршрута: %w"), noID("operation")))
		}
		if failure := markAccepted(ctx, rawOpID, rawResID); failure != "" {
			return failure, true
		}
		out := map[string]any{"status": "creating", "operation_id": rawOpID}
		if strings.TrimSpace(rawResID) != "" {
			out["route_id"] = rawResID
		}
		if opID, ok := validCloudUUID(rawOpID); ok {
			out["operation_id"] = opID
			out["note"] = i18n.T("Async — poll vpc_operation(operation_id).", "Асинхронно — опрашивайте evo vpc operation <operation_id>.")
			nextStep(out, "vpc_operation", map[string]any{"operation_id": opID, "wait_seconds": opWaitMaxSeconds})
		} else {
			out["note"] = i18n.Tf("Async — check static routes with %s.", "Асинхронно — проверяйте маршруты через %s.", networkReadHint(ctx, "vpc_routes", args))
			nextStep(out, "vpc_routes", map[string]any{"vpc_id": vpcID})
		}
		return toJSON(out), false
	}}, nil
}

type routeDeleteView struct {
	parent map[string]any
	routes []map[string]any
}

// dedupeVpcRoutes collapses equivalent paginated duplicates of the same route
// ID into one entry, while refusing any attribute conflict for the same ID and
// preserving distinct IDs (including distinct routes sharing a destination CIDR).
func dedupeVpcRoutes(rows []map[string]any) ([]map[string]any, error) {
	deduped := make([]map[string]any, 0, len(rows))
	seen := make(map[string]int, len(rows))
	for _, row := range rows {
		id := stringArg(row, "id")
		if strings.TrimSpace(id) == "" {
			return nil, pager.Incomplete(i18n.T("a static route has no ID", "у статического маршрута нет ID"))
		}
		if _, _, ok := vpc.RouteState(row); !ok {
			return nil, pager.Incomplete(i18n.Tf(
				"route %q has conflicting state fields",
				"маршрут %q содержит противоречивые поля состояния",
				id,
			))
		}
		if idx, dup := seen[id]; dup {
			if !vpc.RoutesEquivalent(deduped[idx], row) {
				return nil, pager.Incomplete(i18n.Tf(
					"route %q appeared on multiple list pages with conflicting attributes",
					"маршрут %q встретился на страницах списка с противоречивыми атрибутами",
					id,
				))
			}
			continue
		}
		seen[id] = len(deduped)
		deduped = append(deduped, row)
	}
	return deduped, nil
}

// Scope and complete deduplicated route list for both the preview and its receipt.
func routeDeletionView(ctx context.Context, cli *vpc.Client, id string) (routeDeleteView, error) {
	return onceACall(ctx, "route-delete\x00"+cli.ProjectID()+"\x00"+projectscope.Canonical(id), func() (routeDeleteView, error) {
		parent, err := cli.GetVPC(ctx, id)
		if err != nil {
			return routeDeleteView{}, err
		}
		rows, err := cli.ListRoutes(ctx, id)
		if err != nil {
			return routeDeleteView{}, err
		}
		rows, err = dedupeVpcRoutes(rows)
		if err != nil {
			return routeDeleteView{}, err
		}
		return routeDeleteView{parent, rows}, nil
	})
}

func (s *Registry) planVpcRouteDelete(ctx context.Context, args map[string]any) (*Plan, error) {
	vpcID := stringArg(args, "vpc_id")
	routeID := stringArg(args, "route_id")
	if vpcID == "" || routeID == "" {
		return nil, usageErr("'vpc_id' and 'route_id' (from vpc_routes) are required", "нужны 'vpc_id' и 'route_id' (из vpc_routes)")
	}
	cli, err := s.vpcClient(ctx)
	if err != nil {
		return nil, err
	}
	// The VPC first: one that is not there is the call's error (NOT_FOUND),
	// not a repeat; a route that is not there is (D26).
	view, err := routeDeletionView(ctx, cli, vpcID)
	if err != nil {
		return nil, err
	}
	var route map[string]any
	for _, m := range view.routes {
		if stringArg(m, "id") == routeID {
			route = m
			break
		}
	}
	if route == nil {
		return answered(s.deleteFailed("vpc_route_delete", routeID, clierrors.New(clierrors.CodeNotFound,
			i18n.Tf("no route %s in VPC %s", "маршрута %s в VPC %s нет", routeID, vpcID), ""))), nil
	}
	status, state, ok := vpc.RouteState(route)
	if !ok {
		return nil, pager.Incomplete(i18n.Tf(
			"route %s has conflicting state fields",
			"маршрут %s содержит противоречивые поля состояния",
			routeID,
		))
	}
	if statusGone(state) {
		return answered(s.alreadyDeletedStatus("vpc_route_delete", "", routeID, status)), nil
	}
	target := map[string]any{"id": routeID, "vpc_id": vpcID, "status": status}
	if subnet := stringArg(route, "subnet"); subnet != "" {
		target["subnet"] = subnet
	}
	if deleting := alreadyDeleting(routeID, state, target); deleting != nil {
		return deleting, nil
	}
	preview := map[string]any{"message": i18n.Tf("vpc_route_delete removes static route %s from VPC %s (async).",
		"vpc_route_delete удаляет статический маршрут %s из VPC %s (асинхронно).", routeID, vpcID)}
	var provenNames []string
	if prefix, err := netip.ParsePrefix(stringArg(route, "subnet")); err == nil {
		provenNames = []string{prefix.Masked().String()}
	}
	p := &Plan{provenProject: projectField(view.parent), provenParent: parentRef("vpc_id", vpcID), provenNames: provenNames, Preview: preview}
	p.Execute = func(ctx context.Context) (string, bool) {
		op, err := cli.DeleteRoute(ctx, vpcID, routeID)
		if err != nil {
			err = fmt.Errorf(i18n.T("delete route: %w", "удаление маршрута: %w"), err)
			var unknown *clierrors.UnknownResponseError
			if errors.As(err, &unknown) && (unknown.Status == 200 || unknown.Status == 202) {
				// Keep the read-only next step and the duplicate DELETE guard even
				// when the reply does not identify an operation we can follow.
				out := map[string]any{apiStatusField: unknown.Status}
				nextStep(out, "vpc_routes", map[string]any{"vpc_id": vpcID})
				return errAnswer(err, out), true
			}
			return s.deleteFailed("vpc_route_delete", routeID, err)
		}
		opID, _ := validCloudUUID(op.ID)
		if msg, code, failed := opFailure(opToMap(op)["error"]); failed {
			diagOpID, _ := validCloudID(op.ID)
			watch := deleteWatch{tool: "vpc_route_delete", ref: routeID, opID: diagOpID}
			return deleteOperationRefused(ctx, watch, msg, code)
		}
		if failure := markAccepted(ctx, opID, routeID); failure != "" {
			return failure, true
		}
		p.deleteDone = opID != "" && op.Done && (op.ResourceID == "" || op.ResourceID == routeID)
		out := map[string]any{"status": "deleting", "route_id": routeID, "operation_id": opID}
		if opID != "" {
			nextStep(out, "vpc_operation", map[string]any{"operation_id": opID, "wait_seconds": opWaitMaxSeconds})
		} else {
			nextStep(out, "vpc_routes", map[string]any{"vpc_id": vpcID})
		}
		return toJSON(out), false
	}
	return p, nil
}

// --- Network interfaces: read ---

func interfaceAttached(in *provision.Interface) bool {
	return in != nil && !in.VMUnknown && in.VM != nil && strings.TrimSpace(in.VM.ID) != ""
}

// interfaceFreeState reports whether an interface is known to be free or
// attached. When the API omitted the vm field (VMUnknown), ownership is
// unknown (known=false) and evo never treats the interface as free.
func interfaceFreeState(in *provision.Interface) (free bool, known bool) {
	if in == nil || in.VMUnknown {
		return false, false
	}
	if interfaceAttached(in) {
		return false, true
	}
	return true, true
}

func validIPOrCIDR(s string) bool {
	if addr, err := netip.ParseAddr(s); err == nil {
		return addr.Zone() == ""
	}
	if _, err := netip.ParsePrefix(s); err == nil {
		return true
	}
	return false
}

// validateInterface applies the unified semantic format checks for both
// list_interfaces and interface_get across both HTTP-decoded and typed
// CloudAPI responses.
func validateInterface(in *provision.Interface) error {
	if in == nil {
		return clierrors.New(clierrors.CodeAPIError,
			i18n.T("interface response contains empty item", "ответ об интерфейсах содержит пустой элемент"),
			i18n.T("Retry the read.", "Повторите чтение."))
	}
	if !isUUID(strings.TrimSpace(in.ID)) {
		return clierrors.New(clierrors.CodeAPIError,
			i18n.T("interface response has invalid id", "ответ об интерфейсе содержит некорректный id"),
			i18n.T("Retry the read; every project interface must have a valid UUID.",
				"Повторите чтение: у каждого интерфейса проекта должен быть корректный UUID."))
	}
	for _, req := range []struct {
		field string
		val   string
	}{
		{"name", in.Name},
		{"ip_address", in.IPAddress},
		{"state", in.State},
		{"type", in.Type},
	} {
		if strings.TrimSpace(req.val) == "" {
			return clierrors.New(clierrors.CodeAPIError,
				i18n.Tf("interface response missing %q", "в ответе об интерфейсе отсутствует обязательное поле %q", req.field),
				i18n.T("Retry the read; evo does not accept an incomplete interface record.",
					"Повторите чтение: evo не принимает неполную запись об интерфейсе."))
		}
	}
	if in.VMUnknown && in.VM != nil {
		return clierrors.New(clierrors.CodeAPIError,
			i18n.T("interface response has conflicting vm owner state", "ответ об интерфейсе содержит противоречивые сведения о владельце ВМ"),
			i18n.T("Retry the read.", "Повторите чтение."))
	}
	if in.VM != nil && !isUUID(strings.TrimSpace(in.VM.ID)) {
		return clierrors.New(clierrors.CodeAPIError,
			i18n.T("interface response has invalid vm id", "ответ об интерфейсе содержит некорректный id ВМ"),
			i18n.T("Retry the read; evo does not treat an interface with an incomplete or invalid owner as free.",
				"Повторите чтение: evo не считает интерфейс с неполными или некорректными сведениями о владельце свободным."))
	}
	if in.Subnet != nil && !isUUID(strings.TrimSpace(in.Subnet.ID)) {
		return clierrors.New(clierrors.CodeAPIError,
			i18n.T("interface response has invalid subnet id", "ответ об интерфейсе содержит некорректный id подсети"),
			i18n.T("Retry the read.", "Повторите чтение."))
	}
	if in.FloatingIP != nil && !isUUID(strings.TrimSpace(in.FloatingIP.ID)) {
		return clierrors.New(clierrors.CodeAPIError,
			i18n.T("interface response has invalid floating_ip id", "ответ об интерфейсе содержит некорректный id floating_ip"),
			i18n.T("Retry the read.", "Повторите чтение."))
	}
	if in.SecurityGroups == nil {
		return clierrors.New(clierrors.CodeAPIError,
			i18n.T("interface response is missing security_groups", "в ответе об интерфейсе отсутствует поле security_groups"),
			i18n.T("Retry the read; evo does not treat missing security_groups as an empty list.",
				"Повторите чтение: evo не считает отсутствующее поле security_groups пустым списком."))
	}
	for _, g := range in.SecurityGroups {
		if !isUUID(strings.TrimSpace(g.ID)) || strings.TrimSpace(g.Name) == "" || strings.TrimSpace(g.State) == "" {
			return clierrors.New(clierrors.CodeAPIError,
				i18n.T("interface response has incomplete security group entry", "ответ об интерфейсе содержит неполную запись группы безопасности"),
				i18n.T("Retry the read; evo does not hide incomplete security group bindings.",
					"Повторите чтение: evo не скрывает неполные привязки групп безопасности."))
		}
	}
	for _, p := range in.AllowedAddressPairs {
		if !validIPOrCIDR(strings.TrimSpace(p.IPAddress)) || strings.TrimSpace(p.MACAddress) == "" {
			return clierrors.New(clierrors.CodeAPIError,
				i18n.T("interface response has invalid or incomplete allowed_address_pairs entry", "ответ об интерфейсе содержит некорректную или неполную запись allowed_address_pairs"),
				i18n.T("Retry the read.", "Повторите чтение."))
		}
	}
	return nil
}

func interfaceListGroups(in *provision.Interface) []map[string]any {
	out := make([]map[string]any, 0, len(in.SecurityGroups))
	for _, g := range in.SecurityGroups {
		entry := map[string]any{}
		if gid := strings.TrimSpace(g.ID); gid != "" {
			entry["id"] = gid
		}
		if g.Name != "" {
			entry["name"] = g.Name
		}
		if len(entry) > 0 {
			out = append(out, entry)
		}
	}
	return out
}

func interfaceCardSubnet(in *provision.Interface) map[string]any {
	if in == nil || in.Subnet == nil {
		return nil
	}
	sub := map[string]any{}
	if in.Subnet.ID != "" {
		sub["id"] = in.Subnet.ID
	}
	if in.Subnet.Name != "" {
		sub["name"] = in.Subnet.Name
	}
	if in.Subnet.Address != "" {
		sub["cidr"] = in.Subnet.Address
	}
	if in.Subnet.State != "" {
		sub["state"] = in.Subnet.State
	}
	if in.Subnet.RoutedNetwork != nil {
		sub["routed_network"] = *in.Subnet.RoutedNetwork
	}
	if len(sub) == 0 {
		return nil
	}
	return sub
}

func interfaceCardFloatingIP(in *provision.Interface) map[string]any {
	if in == nil || in.FloatingIP == nil {
		return nil
	}
	fip := map[string]any{}
	if in.FloatingIP.ID != "" {
		fip["id"] = in.FloatingIP.ID
	}
	if in.FloatingIP.Name != "" {
		fip["name"] = in.FloatingIP.Name
	}
	if in.FloatingIP.IPAddress != "" {
		fip["ip_address"] = in.FloatingIP.IPAddress
	}
	if in.FloatingIP.State != "" {
		fip["state"] = in.FloatingIP.State
	}
	if len(fip) == 0 {
		return nil
	}
	return fip
}

func projectInterfaceCard(in *provision.Interface) map[string]any {
	attached := interfaceAttached(in)
	free, freeKnown := interfaceFreeState(in)
	out := map[string]any{
		"id":                    strings.TrimSpace(in.ID),
		"name":                  in.Name,
		"state":                 in.State,
		"type":                  in.Type,
		"ip_address":            in.IPAddress,
		"security_groups":       interfaceGroups(in),
		"allowed_address_pairs": interfacePairs(in),
	}
	if freeKnown {
		out["free"] = free
	} else {
		out["free"] = "unknown"
		out["not_checked"] = []map[string]any{fieldNotReported("vm")}
	}
	if in.Primary != nil {
		out["primary"] = *in.Primary
	}
	if in.Description != "" {
		out["description"] = in.Description
	}
	if attached {
		vm := map[string]any{}
		if vmID := strings.TrimSpace(in.VM.ID); vmID != "" {
			vm["id"] = vmID
		}
		if in.VM.Name != "" {
			vm["name"] = in.VM.Name
		}
		if in.VM.State != "" {
			vm["state"] = in.VM.State
		}
		out["vm"] = vm
	}
	if sub := interfaceCardSubnet(in); sub != nil {
		out["subnet"] = sub
	}
	if fip := interfaceCardFloatingIP(in); fip != nil {
		out["floating_ip"] = fip
	}
	if in.CreatedTime != "" {
		out["created_time"] = in.CreatedTime
	}
	if in.ModifiedTime != "" {
		out["modified_time"] = in.ModifiedTime
	}
	return out
}

// handleListInterfaces lists project network interfaces, including free ones.
func (s *Registry) handleListInterfaces(ctx context.Context, args map[string]any) (string, bool) {
	eng, err := s.authedEngine(ctx, nil)
	if err != nil {
		return errResult(err), true
	}
	ifaces, err := eng.Cloud.ListInterfaces(ctx, eng.Config.ProjectID)
	if err != nil {
		return errResult(err), true
	}
	out := make([]map[string]any, 0, len(ifaces))
	for _, in := range ifaces {
		if err := validateInterface(in); err != nil {
			return errResult(err), true
		}
		attached := interfaceAttached(in)
		free, freeKnown := interfaceFreeState(in)
		row := map[string]any{
			"id":              strings.TrimSpace(in.ID),
			"name":            in.Name,
			"ip_address":      in.IPAddress,
			"state":           in.State,
			"type":            in.Type,
			"security_groups": interfaceListGroups(in),
		}
		if freeKnown {
			row["free"] = free
		} else {
			row["free"] = "unknown"
			row["not_checked"] = []map[string]any{fieldNotReported("vm")}
		}
		if in.Primary != nil {
			row["primary"] = *in.Primary
		}
		if in.FloatingIP != nil && in.FloatingIP.IPAddress != "" {
			row["floating_ip"] = in.FloatingIP.IPAddress
		}
		if attached {
			if vmID := strings.TrimSpace(in.VM.ID); vmID != "" {
				row["vm_id"] = vmID
			}
			if in.VM.Name != "" {
				row["vm_name"] = in.VM.Name
			}
		}
		if in.Subnet != nil {
			if in.Subnet.ID != "" {
				row["subnet_id"] = in.Subnet.ID
			}
			if in.Subnet.Name != "" {
				row["subnet_name"] = in.Subnet.Name
			}
		}
		out = append(out, row)
	}
	return toJSON(map[string]any{"interfaces": out}), false
}

// handleInterfaceGet reads one network interface by UUID from the project's
// full interface list so project scoping is always enforced without probing
// foreign projects.
func (s *Registry) handleInterfaceGet(ctx context.Context, args map[string]any) (string, bool) {
	id := strings.TrimSpace(stringArg(args, "interface_id"))
	if id == "" {
		return usageT("interface_id is required", "нужен interface_id"), true
	}
	eng, err := s.authedEngine(ctx, nil)
	if err != nil {
		return errResult(err), true
	}
	ifaces, err := eng.Cloud.ListInterfaces(ctx, eng.Config.ProjectID)
	if err != nil {
		return errResult(err), true
	}
	for _, in := range ifaces {
		if err := validateInterface(in); err != nil {
			return errResult(err), true
		}
	}
	for _, in := range ifaces {
		if strings.EqualFold(strings.TrimSpace(in.ID), id) {
			return toJSON(projectInterfaceCard(in)), false
		}
	}
	return errResult(clierrors.New(clierrors.CodeNotFound,
		i18n.Tf("interface %s not found", "интерфейс %s не найден", quoteCloud(id)),
		i18n.T("list_interfaces shows the network interfaces of the project.",
			"Сетевые интерфейсы проекта показывает list_interfaces."))), true
}
