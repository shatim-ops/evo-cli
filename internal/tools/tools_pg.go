// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/deployplan"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/postgresql"
	"github.com/shatim-ops/evo-cli/internal/pricing"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

// specMenuCap caps how many specifications the need_specification menu returns.
// The full list (17+ specs, each ~10 fields) overflows the agent trajectory
// (trajectory-array-size-limit). Cheapest-first + a truncated count is enough
// to pick from.
const specMenuCap = 12

// compactSpecs returns a compact, cheapest-first, capped view of PG specs:
// only the fields an agent needs to choose (id, display_name, cpu, memory,
// deployment_mode, min_storage_gb). Returns the menu and how many were dropped.
func compactSpecs(specs []map[string]any, cap int) ([]map[string]any, int) {
	sorted := make([]map[string]any, len(specs))
	copy(sorted, specs)
	sort.SliceStable(sorted, func(i, j int) bool {
		ci, cj := toF(sorted[i]["cpu"]), toF(sorted[j]["cpu"])
		if ci != cj {
			return ci < cj
		}
		return toF(sorted[i]["memory"]) < toF(sorted[j]["memory"])
	})
	trunc := 0
	if len(sorted) > cap {
		trunc = len(sorted) - cap
		sorted = sorted[:cap]
	}
	out := make([]map[string]any, 0, len(sorted))
	for _, s := range sorted {
		minStorage := specMinStorage(s)
		name := s["display_name"]
		if name == nil {
			name = s["name"] // Kafka/Redis specs use "name"
		}
		row := map[string]any{
			"id": s["id"], "display_name": name,
			"cpu": s["cpu"], "memory": s["memory"],
			"deployment_mode": s["deployment_mode"], "min_storage_gb": minStorage,
		}
		// The limits a create is checked against, when the service lists
		// them (PG max_hosts, Kafka min/max_brokers).
		for _, k := range []string{"max_hosts", "min_brokers", "max_brokers"} {
			if v, ok := s[k]; ok && v != nil {
				row[k] = v
			}
		}
		out = append(out, row)
	}
	return out, trunc
}

// pgClient builds an authenticated Managed PostgreSQL client.
func (s *Registry) pgClient(ctx context.Context) (*postgresql.Client, error) {
	cli, _, err := s.pgClientEng(ctx)
	return cli, err
}

// pgClientEng also returns the engine (for subnet resolution in pg_create).
// Uses authedEngine (not newEngine) so eng.Cloud (the compute adapter) carries a
// valid bearer — otherwise eng.Cloud.ListSubnets 403s with "RBAC: access denied".
func (s *Registry) pgClientEng(ctx context.Context) (*postgresql.Client, *engine.Engine, error) {
	eng, err := s.authedEngine(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	cli, err := pgClientForEngine(ctx, eng)
	if err != nil {
		return nil, nil, err
	}
	return cli, eng, nil
}

func pgClientForEngine(ctx context.Context, eng *engine.Engine) (*postgresql.Client, error) {
	tok, err := eng.Auth.Token(ctx)
	if err != nil {
		return nil, err
	}
	return postgresql.New(tok.Value, eng.Config.ProjectID, ""), nil
}

func pgInt(args map[string]any, key string, def int) int {
	switch v := args[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case string:
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

// checkPositiveIntArgs refuses explicitly passed integer arguments whose value
// is below 1 before any cloud call, while allowing omitted keys (or nil) to
// keep their defaults. Never echoes the caller's number.
func checkPositiveIntArgs(args map[string]any, keys ...string) error {
	return checkPositiveIntArgsAt("", args, keys...)
}

// checkPositiveIntArgsAt is the shared positive-integer validator used by both
// direct create tools and stack_plan manifest validation (with section prefix).
func checkPositiveIntArgsAt(prefix string, args map[string]any, keys ...string) error {
	for _, k := range keys {
		v, ok := args[k]
		if !ok || v == nil {
			continue
		}
		if n, ok := numberValue(v); ok && n < 1 {
			name := k
			if prefix != "" {
				name = prefix + "." + k
			}
			return usageErr("%s is below the minimum 1", "%s меньше минимума 1", name)
		}
	}
	return nil
}

func toF(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case int:
		return float64(n)
	case string:
		f, _ := strconv.ParseFloat(n, 64)
		return f
	}
	return 0
}

// --- Clusters: read ---

func (s *Registry) handlePgList(ctx context.Context, args map[string]any) (string, bool) {
	cli, err := s.pgClient(ctx)
	if err != nil {
		return errResult(err), true
	}
	items, err := cli.ListClusters(ctx)
	if err != nil {
		return errResult(err), true
	}
	out := make([]map[string]any, 0, len(items))
	for _, m := range items {
		out = append(out, map[string]any{
			"id":      m["id"],
			"name":    m["name"],
			"status":  firstNonNil(m["status"], m["state"]),
			"version": m["version"],
			"health":  m["health"],
		})
	}
	return toJSON(map[string]any{"clusters": out}), false
}

func (s *Registry) handlePgGet(ctx context.Context, args map[string]any) (string, bool) {
	// id or its alias cluster_id, as the pg_* sub-resource tools name it;
	// both and different is USAGE (QA-1).
	id, err := aliasArg(args, "id", "cluster_id")
	if err != nil {
		return errResult(err), true
	}
	if id == "" {
		return usageT("'id' is required (get it from pg_list)", "нужен 'id' (из pg_list)"), true
	}
	cli, err := s.pgClient(ctx)
	if err != nil {
		return errResult(err), true
	}
	m, err := cli.GetCluster(ctx, id)
	if err != nil {
		return errResult(err), true
	}
	m["access"] = pgAccess()
	return toJSON(m), false
}

// pgAccess is what evo knows of the access to a PostgreSQL cluster (Ц-21,
// Ц-24; CLAUDE.md §6, axis 4): CreateClusterRequest of the specification
// takes subnet_ids and no parameter of access. Facts of the call only:
// where the cluster is reachable from is the platform's behaviour, a probe
// of cloud-e2e (DB-5), not the specification's.
func pgAccess() string {
	return i18n.T("placed in the subnets of subnet_ids; the PostgreSQL API takes no public-access parameter; evo sets up none",
		"размещён в подсетях subnet_ids; API PostgreSQL не принимает параметра публичного доступа; evo его не настраивает")
}

// --- Reference ---

func (s *Registry) handlePgVersions(ctx context.Context, args map[string]any) (string, bool) {
	cli, err := s.pgClient(ctx)
	if err != nil {
		return errResult(err), true
	}
	items, err := cli.ListVersions(ctx)
	if err != nil {
		return errResult(err), true
	}
	return toJSON(map[string]any{"versions": items}), false
}

func (s *Registry) handlePgSpecs(ctx context.Context, args map[string]any) (string, bool) {
	cli, err := s.pgClient(ctx)
	if err != nil {
		return errResult(err), true
	}
	// /v1/specifications requires a version_name (404 without it) → default to latest.
	version := stringArg(args, "version")
	if version == "" {
		if vers, e := cli.ListVersions(ctx); e == nil {
			version = pickLatestVersion(vers)
		}
	}
	items, err := cli.ListSpecifications(ctx, version)
	if err != nil {
		return errResult(err), true
	}
	// Cheapest-first + cap so the 17-element array can't overflow the agent
	// trajectory (trajectory-array-size-limit → non-deliverable turn).
	sort.SliceStable(items, func(i, j int) bool {
		ci, cj := toF(items[i]["cpu"]), toF(items[j]["cpu"])
		if ci != cj {
			return ci < cj
		}
		return toF(items[i]["memory"]) < toF(items[j]["memory"])
	})
	trunc := 0
	if len(items) > specMenuCap {
		trunc = len(items) - specMenuCap
		items = items[:specMenuCap]
	}
	out := make([]map[string]any, 0, len(items))
	for _, m := range items {
		out = append(out, map[string]any{
			"id":              m["id"],
			"display_name":    m["display_name"],
			"cpu":             m["cpu"],
			"memory_gb":       m["memory"],
			"deployment_mode": m["deployment_mode"],
			"flavor_type":     m["flavor_type"],
			"min_storage_gb":  m["min_storage_gb"],
			"max_hosts":       m["max_hosts"],
		})
	}
	res := map[string]any{"specifications": out}
	if trunc > 0 {
		res["specifications_truncated"] = trunc
	}
	return toJSON(res), false
}

func (s *Registry) handlePgOperation(ctx context.Context, args map[string]any) (string, bool) {
	id := stringArg(args, "operation_id")
	if id == "" {
		return usageT("'operation_id' is required", "нужен 'operation_id'"), true
	}
	cli, err := s.pgClient(ctx)
	if err != nil {
		return errResult(err), true
	}
	return s.operation(ctx, "pg_operation", args, func(ctx context.Context) (any, error) { return cli.GetOperation(ctx, id) })
}

// --- Cluster lifecycle (mutations) ---

func pickLatestVersion(versions []map[string]any) string {
	best, bestN := "", -1
	for _, v := range versions {
		name, _ := v["name"].(string)
		if name == "" {
			continue
		}
		if n, err := strconv.Atoi(name); err == nil {
			if n > bestN {
				bestN, best = n, name
			}
		} else if best == "" {
			best = name
		}
	}
	return best
}

func findSpec(specs []map[string]any, specID string, cpu, ram int) map[string]any {
	if specID != "" {
		for _, sp := range specs {
			if id, _ := sp["id"].(string); id == specID {
				return sp
			}
		}
		return nil
	}
	if cpu > 0 && ram > 0 {
		for _, sp := range specs {
			if int(toF(sp["cpu"])) == cpu && int(toF(sp["memory"])) == ram {
				return sp
			}
		}
	}
	return nil
}

// pgMaxHosts is the most nodes a cluster of this specification takes: its
// max_hosts, else by deployment_mode as the API documents instances
// (openapi postgresql: "1-2 узла для standard, 1-3 узла для business").
// pg_create instances=5 on a standard spec went through to the preview
// (release audit, L-31). 0: not known, not checked.
func pgMaxHosts(spec map[string]any) int {
	if n := int(toF(spec["max_hosts"])); n > 0 {
		return n
	}
	switch mode, _ := spec["deployment_mode"].(string); strings.ToLower(mode) {
	case "standard":
		return 2
	case "business":
		return 3
	}
	return 0
}

// The selector and the preview use the same project subnet and zone lists.
// In particular, a fallback zone chosen by the DBaaS selector is not evidence
// of the location of an explicit subnet whose metadata could not be read.
type pgNetwork struct {
	provision.CloudAPI
	subnets func() ([]*provision.Subnet, error)
	zones   func() ([]*provision.AvailabilityZone, error)
}

func pgProjectNetwork(ctx context.Context, cloud provision.CloudAPI, project string) pgNetwork {
	return pgNetwork{CloudAPI: cloud,
		subnets: sync.OnceValues(func() ([]*provision.Subnet, error) { return cloud.ListSubnets(ctx, project) }),
		zones:   sync.OnceValues(func() ([]*provision.AvailabilityZone, error) { return cloud.ListAvailabilityZones(ctx) }),
	}
}

func (n pgNetwork) ListSubnets(context.Context, string) ([]*provision.Subnet, error) {
	return n.subnets()
}

func (n pgNetwork) ListAvailabilityZones(context.Context) ([]*provision.AvailabilityZone, error) {
	return n.zones()
}

type pgSubnetPlacement struct {
	ID   string              `json:"id"`
	Name string              `json:"name,omitempty"`
	Zone *deployplan.RefSpec `json:"zone,omitempty"`
	Note string              `json:"note,omitempty"`
}

func (n pgNetwork) placement(id string) pgSubnetPlacement {
	p := pgSubnetPlacement{ID: id}
	subnets, err := n.subnets()
	if err != nil {
		p.Note = i18n.T("Could not read the project's subnets to identify the subnet name and zone.",
			"Не удалось прочитать подсети проекта, чтобы определить имя подсети и зону.")
		return p
	}
	for _, subnet := range subnets {
		if subnet.ID != id {
			continue
		}
		p.Name = subnet.Name
		z := deployplan.RefSpec{ID: subnet.AvailabilityZoneID, Name: subnet.AvailabilityZoneName}
		if (z.ID == "") != (z.Name == "") {
			zones, _ := n.zones()
			for _, az := range zones {
				if z.ID != "" && z.ID == az.ID || z.ID == "" && z.Name == az.Name {
					z = deployplan.RefSpec{ID: az.ID, Name: az.Name}
					break
				}
			}
		}
		if z.ID != "" || z.Name != "" {
			p.Zone = &z
		}
		if p.Name == "" || z.ID == "" || z.Name == "" {
			p.Note = i18n.T("The network catalogue returned incomplete names or IDs for this subnet and its zone.",
				"Сетевой каталог вернул неполные имена или ID для этой подсети и её зоны.")
		}
		return p
	}
	p.Note = i18n.T("The project subnet list did not include this subnet, so its name and zone are unknown.",
		"В списке подсетей проекта нет этой подсети, поэтому её имя и зона неизвестны.")
	return p
}

func (s *Registry) planPgCreate(ctx context.Context, args map[string]any) (*Plan, error) {
	name := stringArg(args, "name")
	if name == "" {
		return nil, usageErr("'name' is required", "нужен 'name'")
	}
	if err := checkPositiveIntArgs(args, "cpu", "ram", "instances", "storage_gb"); err != nil {
		return nil, err
	}
	instances := pgInt(args, "instances", 1)
	cli, eng, err := s.pgClientEng(ctx)
	if err != nil {
		return nil, err
	}
	existing, err := cli.ListClusters(ctx)
	if err != nil {
		return nil, fmt.Errorf(i18n.T("check the name is free: list clusters: %w", "проверка, что имя свободно: список кластеров: %w"), err)
	}
	if id, st, ok := takenName(existing, name); ok {
		return answered(nameTakenResult(i18n.T("PostgreSQL cluster", "кластер PostgreSQL"), name, id, st, "pg_get id="+quoteCloud(id))), nil
	}

	// Resolve version (default: latest available).
	versions, err := cli.ListVersions(ctx)
	if err != nil {
		return nil, fmt.Errorf(i18n.T("list versions: %w", "список версий: %w"), err)
	}
	version := stringArg(args, "version")
	if err := notInCatalogue(i18n.T("PostgreSQL version", "версии PostgreSQL"), version, listed(versions, "name"), "pg_versions"); err != nil {
		return nil, err
	}
	if version == "" {
		version = pickLatestVersion(versions)
	}

	// Resolve specification (by id, or by cpu+ram).
	specs, err := cli.ListSpecifications(ctx, version)
	if err != nil {
		return nil, fmt.Errorf(i18n.T("list specifications: %w", "список спецификаций: %w"), err)
	}
	specArg, cpu, ram := stringArg(args, "specification_id"), pgInt(args, "cpu", 0), pgInt(args, "ram", 0)
	spec := findSpec(specs, specArg, cpu, ram)
	if spec == nil {
		// Not enough info to pick a spec — hand the agent a COMPACT, capped menu.
		// Returning all 17 full spec objects overflows the agent trajectory
		// (trajectory-array-size-limit → non-deliverable turn). Keep the key
		// fields, cheapest-first, capped.
		menu, trunc := compactSpecs(specs, specMenuCap)
		out := map[string]any{
			"resolved_version":         version,
			"available_specifications": menu,
		}
		if trunc > 0 {
			out["specifications_truncated"] = trunc
		}
		return answered(needSpecResult("pg_specs", specArg, cpu, ram, out)), nil
	}
	specID, _ := spec["id"].(string)
	if maxHosts := pgMaxHosts(spec); maxHosts > 0 && instances > maxHosts {
		return answered(usageResult(fmt.Errorf(i18n.T("instances: specification %s (%s) takes 1-%d nodes", "instances: спецификация %s (%s) принимает 1–%d узл."), quoteCloud(specID), quoteCloud(fmt.Sprint(firstNonNil(spec["deployment_mode"], spec["display_name"]))), maxHosts)), true), nil
	}

	storageGB, err := specStorage(args, "storage_gb", spec, 50)
	if err != nil {
		return nil, err
	}
	initialDB := stringArg(args, "initial_database")
	if initialDB == "" {
		initialDB = "defaultdb"
	}

	// Backup config. Backups CANNOT be enabled/disabled after creation (API rule),
	// and without a backup spec the cluster reports "backup disabled" (manual
	// pg_backup_create + pg_backups both 400). So enable automatic backups BY
	// DEFAULT with the documented defaults (weekly Sun 03:00, 14-day retention);
	// allow overrides, or no_backup:true to opt out.
	backupEnabled := true
	if nb, _ := args["no_backup"].(bool); nb {
		backupEnabled = false
	}
	var backupSpec map[string]any
	if backupEnabled {
		schedule := stringArg(args, "backup_schedule")
		if schedule == "" {
			schedule = "0 3 * * 0"
		}
		retention := pgInt(args, "backup_retention_days", 14)
		backupSpec = map[string]any{"schedule": schedule, "retention_policy_days": retention}
	}

	// The subnet defines the zone: explicit subnet_id, else the configured
	// region's, else a subnet of an open zone (ru.AZ-2 first) — as Kafka
	// and Redis. It was the project's first subnet of any zone, a closed
	// one included (final audit, N-06).
	network := pgProjectNetwork(ctx, eng.Cloud, eng.Config.ProjectID)
	subnetID, _, _, _, err := dbaasSubnet(ctx, &engine.Engine{Config: eng.Config, Cloud: network}, stringArg(args, "subnet_id"))
	if err != nil {
		return dbaasSubnetErr(err)
	}
	placement := network.placement(subnetID)

	willCreate := map[string]any{
		"name":             name,
		"version":          version,
		"specification_id": specID,
		"cpu":              spec["cpu"],
		"memory_gb":        spec["memory"],
		"deployment_mode":  spec["deployment_mode"],
		"storage_gb":       storageGB,
		"instances":        instances,
		"subnet_id":        subnetID,
		"initial_database": initialDB,
		"backup_enabled":   backupEnabled,
	}
	if placement.Name != "" {
		willCreate["subnet_name"] = placement.Name
	}
	if z := placement.Zone; z != nil {
		willCreate["zone"] = firstNonEmptyStr(z.Name, z.ID)
	}
	// What is kept and how long is billed (FB15-32): the schedule and the
	// retention evo sends, defaults included.
	if backupSpec != nil {
		willCreate["backup_schedule"] = backupSpec["schedule"]
		willCreate["backup_retention_days"] = backupSpec["retention_policy_days"]
	}
	priced := pgCreatePreview(eng.Config, willCreate)
	priced.Zone = placement.Zone
	if placement.Note != "" {
		priced.Warnings = append(priced.Warnings, placement.Note)
	}
	preview := map[string]any{"message": i18n.T("pg_create provisions a BILLABLE Managed PostgreSQL cluster (~minutes).",
		"pg_create создаёт ПЛАТНЫЙ кластер Managed PostgreSQL (несколько минут)."),
		"will_create": willCreate,
		"preview":     priced,
	}
	// Stack estimates use the priced preview directly. Only the consent
	// question also needs the project's current quota usage.
	previewOf := func(ctx context.Context) (map[string]any, error) {
		p := priced
		p.Quota = s.pgQuota(ctx, p.ProjectID, p.PG)
		preview["preview"] = p
		return preview, nil
	}
	return &Plan{createProject: cli.ProjectID(), Preview: preview, PreviewOf: previewOf, Execute: func(ctx context.Context) (string, bool) {
		body := map[string]any{
			"name":             name,
			"project_id":       cli.ProjectID(),
			"version":          version,
			"specification_id": specID,
			"storage":          map[string]any{"pg_data_gb": storageGB},
			"initial_database": initialDB,
			"instances":        instances,
			"subnet_ids":       []string{subnetID},
		}
		if backupSpec != nil {
			body["backup"] = backupSpec
		}
		if d := stringArg(args, "description"); d != "" {
			body["description"] = d
		}
		op, err := cli.CreateCluster(ctx, body)
		if err != nil || op.ID == "" {
			if err == nil {
				err = noID("operation")
			}
			return lostCreate(ctx, "pg_create", cli.ListClusters, i18n.T("PostgreSQL cluster", "кластер PostgreSQL"), name, willCreate, "pg_get id", fmt.Errorf(i18n.T("create cluster: %w", "создание кластера: %w"), err))
		}
		out := map[string]any{
			"status":       "creating",
			"operation_id": op.ID,
			"created":      willCreate,
			"note": i18n.T("Cluster creation is async (~minutes). Poll pg_operation(operation_id) until done=true; then pg_list/pg_get for status READY.",
				fmt.Sprintf("Кластер создаётся асинхронно (несколько минут). %s — до done=true; затем evo pg list или evo pg get — до статуса READY.", cliOpHintRU("pg", op.ID))),
		}
		if op.ResourceID != "" {
			out["cluster_id"] = op.ResourceID // release audit re-run, N-07
		} else {
			out["note"] = i18n.T("Cluster creation is async (~minutes). Poll pg_operation(operation_id) until done=true; pg_list shows the cluster's id by its name, then pg_get for status READY.",
				fmt.Sprintf("Кластер создаётся асинхронно (несколько минут). %s — до done=true; id кластера по имени покажет evo pg list, затем evo pg get <id> — до статуса READY.", cliOpHintRU("pg", op.ID)))
		}
		s.goingOn(ctx, out, "pg_operation", op.ID, op.ResourceID, nil)
		return toJSON(out), false
	}}, nil
}

func (s *Registry) planPgDelete(ctx context.Context, args map[string]any) (*Plan, error) {
	// Both and different deleted the cluster of id (QA-1).
	id, err := aliasArg(args, "id", "cluster_id")
	if err != nil {
		return nil, err
	}
	if id == "" {
		return nil, usageErr("'id' is required (from pg_list)", "нужен 'id' (из pg_list)")
	}
	cli, eng, err := s.pgClientEng(ctx)
	if err != nil {
		return nil, err
	}
	cluster, readErr := cli.GetCluster(ctx, id)
	plan := s.deletePlan("pg_delete", "pg_delete PERMANENTLY deletes PostgreSQL cluster %s, its databases and all its backups.",
		"pg_delete БЕЗВОЗВРАТНО удаляет кластер PostgreSQL %s, его базы данных и все резервные копии.",
		id, func() (map[string]any, error) { return cluster, readErr },
		func(ctx context.Context) (string, bool) {
			op, err := cli.DeleteCluster(ctx, id)
			if err != nil {
				msg := i18n.Tf("delete cluster: %v", "удаление кластера: %v", err)
				switch {
				case errors.Is(err, postgresql.ErrDeleteRequiresForce):
					return errAnswer(clierrors.New(clierrors.CodeAPIError,
						i18n.T("Cloud.ru refused to delete the FAILED PostgreSQL cluster (HTTP 500).", "Cloud.ru отказал в удалении кластера PostgreSQL в состоянии FAILED (HTTP 500)."),
						i18n.T("Delete it in the Cloud.ru console or contact support.", "Удалите кластер в консоли Cloud.ru или обратитесь в поддержку.")),
						map[string]any{apiStatusField: http.StatusInternalServerError, apiRefusedField: true}), true
				case strings.Contains(msg, "FailedPrecondition"):
					return errResult(clierrors.New(clierrors.CodeAPIError, msg,
						i18n.T("The cluster is still being created (DEPLOYING): Cloud.ru deletes it through the API once it is READY. Check it with pg_get, then call pg_delete again; a cluster that ends FAILED is deleted only in the Cloud.ru console.", "Кластер ещё создаётся (DEPLOYING): через API Cloud.ru удалит его, когда он станет READY. Проверьте его через pg_get и повторите pg_delete; кластер, оказавшийся в FAILED, удаляется только в консоли Cloud.ru."))), true
				}
				return s.deleteFailed("pg_delete", id, fmt.Errorf(i18n.T("delete cluster: %w", "удаление кластера: %w"), err))
			}
			return deleteOutcome(ctx, args, opWatch("pg_delete", id, map[string]any{"id": id}, op.ID, "pg_operation", cli.GetOperation))
		})
	if plan.Execute != nil {
		plan.PreviewOf = func(ctx context.Context) (map[string]any, error) {
			target := plan.Preview["target"].(map[string]any)
			ids := stringSliceArg(cluster, "subnet_ids")
			if len(ids) == 0 {
				ids = stringSliceArg(cluster, "subnet_id")
			}
			if len(ids) == 0 {
				target["placement_note"] = i18n.T("The cluster did not report a subnet ID, so its subnet and zone could not be identified.",
					"Кластер не вернул ID подсети, поэтому определить подсеть и зону не удалось.")
			} else {
				ctx, cancel := context.WithTimeout(ctx, engine.PreviewLookupTimeout)
				defer cancel()
				project := firstNonEmptyStr(stringArg(cluster, "project_id"), eng.Config.ProjectID)
				network := pgProjectNetwork(ctx, eng.Cloud, project)
				subnets := make([]pgSubnetPlacement, 0, len(ids))
				for _, subnetID := range ids {
					subnets = append(subnets, network.placement(subnetID))
				}
				target["subnets"] = subnets
			}
			return plan.Preview, nil
		}
	}
	return plan, nil
}

// --- Databases ---

func (s *Registry) handlePgDatabases(ctx context.Context, args map[string]any) (string, bool) {
	cid := stringArg(args, "cluster_id")
	if cid == "" {
		return usageT("'cluster_id' is required", "нужен 'cluster_id'"), true
	}
	cli, err := s.pgClient(ctx)
	if err != nil {
		return errResult(err), true
	}
	items, err := cli.ListDatabases(ctx, cid)
	if err != nil {
		return errResult(err), true
	}
	return toJSON(map[string]any{"databases": items}), false
}

// planPgDbCreate plans pg_db_create. A name the cluster has is refused
// before the question (D109, pgTakenBeforeQuestion); a call without a key
// still asks first, as it did — its client is built in the execution.
func (s *Registry) planPgDbCreate(ctx context.Context, args map[string]any) (*Plan, error) {
	cid := stringArg(args, "cluster_id")
	name := stringArg(args, "name")
	owner := stringArg(args, "owner")
	if cid == "" || name == "" || owner == "" {
		return answered(usageT("'cluster_id', 'name' and 'owner' are required", "нужны 'cluster_id', 'name' и 'owner'"), true), nil
	}
	if p := s.pgTakenBeforeQuestion(ctx, pgDatabase, name, cid, func(cli pgLister) func(context.Context) ([]map[string]any, error) {
		return func(ctx context.Context) ([]map[string]any, error) { return cli.ListDatabases(ctx, cid) }
	}); p != nil {
		return p, nil
	}
	preview := map[string]any{"message": i18n.Tf("pg_db_create creates database %q (owner %q) in cluster %s.",
		"pg_db_create создаёт базу данных %q (владелец %q) в кластере %s.", name, owner, cid),
		"name": name, "owner": owner, "cluster_id": cid}
	return &Plan{Preview: preview, Execute: func(ctx context.Context) (string, bool) {
		cli, err := s.pgClient(ctx)
		if err != nil {
			return errResult(err), true
		}
		body := map[string]any{"cluster_id": cid, "name": name, "owner": owner}
		if v := stringArg(args, "lc_collate"); v != "" {
			body["lc_collate"] = v
		}
		if v := stringArg(args, "lc_ctype"); v != "" {
			body["lc_ctype"] = v
		}
		databases := func(ctx context.Context) ([]map[string]any, error) { return cli.ListDatabases(ctx, cid) }
		if err := pgNameTaken(ctx, pgDatabase, name, cid, databases); err != nil {
			return errResult(err), true
		}
		db, err := cli.CreateDatabase(ctx, cid, body)
		if err != nil {
			err = noReceipt(err, i18n.Tf("The database may have been made: pg_databases cluster_id=%s shows it — read it before any repeat.",
				"База могла быть создана: её покажет evo pg databases %s — прочитайте до любого повтора.", cid))
			err = fmt.Errorf(i18n.T("create database: %w", "создание базы: %w"), err)
			return errResult(pgCreateOfExisting(ctx, pgDatabase, name, databases, err)), true
		}
		return toJSON(map[string]any{"status": "created", "database": db}), false
	}}, nil
}

// A missing parent is NOT_FOUND, but a readable ERASED cluster proves the
// child is gone (D26). Decide on the parent before listing any children.
func (s *Registry) pgChildDeleteCheck(ctx context.Context, cli *postgresql.Client, tool, cid, name string) (string, *Plan, error) {
	cluster, err := cli.GetCluster(ctx, cid)
	if err != nil {
		return "", nil, err
	}
	if s.projectBound && (!projectscope.SameExactID(stringArg(cluster, "id"), cid) || !deleteProjectMatches(ctx, cluster, cli.ProjectID())) {
		return "", nil, notInProject(kindPG, cid)
	}
	status := stringArg(cluster, "status")
	if statusGone(status) {
		return "", answered(s.alreadyDeletedStatus(tool, "", name, status)), nil
	}
	target := map[string]any{"id": cid, "name": stringArg(cluster, "name"), "status": status}
	if refused := passingRefusal(cid, cid, status, target); refused != nil {
		return "", refused, nil
	}
	return projectField(cluster), alreadyDeleting(cid, status, target), nil
}

func (s *Registry) planPgDbDelete(ctx context.Context, args map[string]any) (*Plan, error) {
	cid := stringArg(args, "cluster_id")
	name := stringArg(args, "name")
	if cid == "" || name == "" {
		return nil, usageErr("'cluster_id' and 'name' are required", "нужны 'cluster_id' и 'name'")
	}
	cli, err := s.pgClient(ctx)
	if err != nil {
		return nil, err
	}
	project, early, err := s.pgChildDeleteCheck(ctx, cli, "pg_db_delete", cid, name)
	if err != nil || early != nil {
		return early, err
	}
	items, err := cli.ListDatabases(ctx, cid)
	if err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(items, func(m map[string]any) bool { return m["name"] == name }) {
		return answered(s.deleteFailed("pg_db_delete", name, clierrors.New(clierrors.CodeNotFound,
			i18n.Tf("no database %q in cluster %s", "базы данных %q в кластере %s нет", name, cid), ""))), nil
	}
	preview := map[string]any{"message": i18n.Tf("pg_db_delete PERMANENTLY drops database %q in cluster %s.",
		"pg_db_delete БЕЗВОЗВРАТНО удаляет базу данных %q в кластере %s.", name, cid)}
	return &Plan{provenProject: project, Preview: preview, Execute: func(ctx context.Context) (string, bool) {
		if err := cli.DeleteDatabase(ctx, cid, name); err != nil {
			return s.deleteFailed("pg_db_delete", name, fmt.Errorf(i18n.T("delete database: %w", "удаление базы: %w"), err))
		}
		return toJSON(map[string]any{"status": "deleted", "database": name}), false
	}}, nil
}

// --- Users ---

func (s *Registry) handlePgUsers(ctx context.Context, args map[string]any) (string, bool) {
	cid := stringArg(args, "cluster_id")
	if cid == "" {
		return usageT("'cluster_id' is required", "нужен 'cluster_id'"), true
	}
	cli, err := s.pgClient(ctx)
	if err != nil {
		return errResult(err), true
	}
	items, err := cli.ListUsers(ctx, cid)
	if err != nil {
		return errResult(err), true
	}
	return toJSON(map[string]any{"users": items}), false
}

func (s *Registry) planPgUserCreate(ctx context.Context, args map[string]any) (*Plan, error) {
	cid := stringArg(args, "cluster_id")
	name := stringArg(args, "name")
	password := stringArg(args, "password")
	if cid == "" || name == "" || password == "" {
		return nil, usageErr("'cluster_id', 'name' and 'password' are required", "нужны 'cluster_id', 'name' и 'password'")
	}
	if err := pgPasswordRule(password); err != nil {
		return nil, err
	}
	if p := s.pgTakenBeforeQuestion(ctx, pgUser, name, cid, func(cli pgLister) func(context.Context) ([]map[string]any, error) {
		return func(ctx context.Context) ([]map[string]any, error) { return cli.ListUsers(ctx, cid) }
	}); p != nil {
		return p, nil
	}
	preview := map[string]any{"message": i18n.Tf("pg_user_create creates user %q in cluster %s.",
		"pg_user_create создаёт пользователя %q в кластере %s.", name, cid),
		"name": name, "cluster_id": cid}
	return &Plan{Preview: preview, Execute: func(ctx context.Context) (string, bool) {
		cli, err := s.pgClient(ctx)
		if err != nil {
			return errResult(err), true
		}
		users := func(ctx context.Context) ([]map[string]any, error) { return cli.ListUsers(ctx, cid) }
		if err := pgNameTaken(ctx, pgUser, name, cid, users); err != nil {
			return errResult(err), true
		}
		body := map[string]any{"cluster_id": cid, "name": name, "password": password}
		u, err := cli.CreateUser(ctx, cid, body)
		if err != nil {
			err = noReceipt(err, i18n.Tf("The user may have been made: pg_users cluster_id=%s shows it — read it before any repeat.",
				"Пользователь мог быть создан: его покажет evo pg users %s — прочитайте до любого повтора.", cid))
			err = fmt.Errorf(i18n.T("create user: %w", "создание пользователя: %w"), err)
			// A user confirmed by the list below takes precedence over this hint.
			var refusal *clierrors.CloudError
			if errors.As(err, &refusal) && refusal.Status == http.StatusBadRequest {
				hint := i18n.T(
					"Do not repeat the same call unchanged. Check the username and make sure the cluster is READY. Verify that the password is encoded in UTF-8 and meets the platform requirements.",
					"Не повторяйте тот же вызов без изменений. Проверьте имя пользователя и убедитесь, что кластер в статусе READY. Проверьте, что пароль в кодировке UTF-8 и соответствует требованиям платформы.")
				err = clierrors.Wrap(clierrors.CodeAPIError, err.Error(), hint, err)
			}
			return errResult(pgCreateOfExisting(ctx, pgUser, name, users, err)), true
		}
		// Never echo the password back.
		return toJSON(map[string]any{"status": "created", "user": u}), false
	}}, nil
}

// pgNamed is a thing of a PostgreSQL cluster known by its name — a user, a
// database — for the answer of a create that failed while the cluster has
// one of the name (pgCreateOfExisting): what it is called, and the
// sentence that says why deleting it and creating it anew is not the way.
type pgNamed struct {
	what, whatRU string
	// itRU is the Russian pronoun of the thing, in the accusative.
	itRU string
	// keep, keepRU: "Do not delete it and create it again: …", with no
	// punctuation at the end.
	keep, keepRU string
}

// pgUser is a user of a cluster: a delete and a new create change its
// password under the applications that use it.
var pgUser = pgNamed{
	what: "User", whatRU: "Пользователь", itRU: "его",
	keep:   "Do not delete it and create it again: that changes its password, and the applications that use it stop connecting",
	keepRU: "Не удаляйте его и не создавайте заново: это сменит пароль, и приложения, которые им пользуются, перестанут подключаться",
}

// pgDatabase: a database deleted and created anew is an empty one — the
// way on an agent finds by itself after «already exists» destroys the
// data (release plan 1.9, «Повтор у выпущенных инструментов»).
var pgDatabase = pgNamed{
	what: "Database", whatRU: "База данных", itRU: "её",
	keep:   "Do not delete it and create it again: a delete destroys its data",
	keepRU: "Не удаляйте её и не создавайте заново: удаление уничтожит её данные",
}

// pgCreateOfExisting is the failure err of a create of the thing named
// name, said in full when the cluster has it: the platform's text alone
// leaves an agent to find the way on by itself, and the one it finds —
// delete and create anew — breaks what uses the thing (release plan 1.9,
// «Повтор у выпущенных инструментов»; conclusions 120 and 121 of «Риск»).
// list reads the things of the cluster. The reason and the exit code are
// those of err.
//
// What the answer says of this call depends on what err is. A refusal of
// the platform (4xx) made nothing: the thing was there before. A lost
// answer, a timeout — a 408 is one, the request may have reached the
// service — or a 5xx is an outcome evo does not know: the create may have
// reached the cluster, and the thing in the list may be this call's own;
// the answer says so and does not claim nothing was created.
//
// A cluster whose things are not read, or that has none of the name,
// leaves err as it is: evo says «exists» only of what it read. How the
// platform refuses a taken name is in no specification, so the rule reads
// the list, not the refusal.
func pgCreateOfExisting(ctx context.Context, k pgNamed, name string, list func(context.Context) ([]map[string]any, error), err error) error {
	items, lerr := list(ctx)
	if lerr != nil {
		return err
	}
	for _, it := range items {
		if n, _ := it["name"].(string); n != name {
			continue
		}
		reason, msg, _ := errReason(err, nil)
		q := quoteCloud(name)
		hint := i18n.T(
			fmt.Sprintf("%s %s is in the cluster, and this call may have created it: evo got no answer to the create. %s — ask the person what to do.", k.what, q, k.keep),
			fmt.Sprintf("%s %s есть в кластере, и %s мог создать этот вызов: ответа на создание evo не получил. %s, — спросите человека, что делать.", k.whatRU, q, k.itRU, k.keepRU))
		if definiteRefusal(err) {
			hint = k.existsHint(q)
		}
		return clierrors.Wrap(reason, msg, hint, err)
	}
	return err
}

// existsHint is the hint of a create of a thing that was in the cluster
// before the call: the call made nothing, and the way on is the person's.
func (k pgNamed) existsHint(q string) string {
	return i18n.T(
		fmt.Sprintf("%s %s already exists in the cluster; nothing was created or changed. %s — ask the person what to do.", k.what, q, k.keep),
		fmt.Sprintf("%s %s уже существует в кластере; ничего не создано и не изменено. %s, — спросите человека, что делать.", k.whatRU, q, k.keepRU))
}

// pgLister reads the databases and the users of a cluster.
type pgLister interface {
	ListDatabases(ctx context.Context, clusterID string) ([]map[string]any, error)
	ListUsers(ctx context.Context, clusterID string) ([]map[string]any, error)
}

// pgTakenBeforeQuestion is the refusal, before the question, of a create of
// a name the cluster has (D109; «Риск», 191, У1): the call would be refused
// after the consent all the same (pgNameTaken in the execution, which
// stays for a name made between the question and the consent). A client
// not built, or a list not read, leaves the question as it was: nil.
func (s *Registry) pgTakenBeforeQuestion(ctx context.Context, k pgNamed, name, cluster string, list func(pgLister) func(context.Context) ([]map[string]any, error)) *Plan {
	cli, err := s.pgClient(ctx)
	if err != nil {
		return nil
	}
	if err := pgNameTaken(ctx, k, name, cluster, list(cli)); err != nil {
		return answered(errResult(err), true)
	}
	return nil
}

// pgNameTaken refuses a create of the thing named name when the cluster
// has it before the request is sent. The answer of these creates names
// nothing (no id), so a call repeated after a lost answer cannot be told
// from another by what it gets back: a platform that took a second create
// of the name would make a second one — for a user, with the password sent
// again — on one consent (release plan 1.9, «Повтор pg_db_create и
// pg_user_create после потерянного ответа»). The answer is the one a
// refusal of the platform gets from pgCreateOfExisting — API_ERROR, the
// same hint — so a repeat answers as it did. A list that is not read
// leaves the create to the platform, as before.
func pgNameTaken(ctx context.Context, k pgNamed, name, cluster string, list func(context.Context) ([]map[string]any, error)) error {
	items, err := list(ctx)
	if err != nil || !slices.ContainsFunc(items, func(m map[string]any) bool { return m["name"] == name }) {
		return nil
	}
	q := quoteCloud(name)
	return clierrors.New(clierrors.CodeAPIError,
		i18n.Tf("%s %s already exists in cluster %s; evo sent no create", "%s %s уже есть в кластере %s; запрос создания evo не отправил", k.what, q, cluster),
		k.existsHint(q))
}

// pgPasswordSpecials is the one rule of the password of a PostgreSQL user
// evo checks (D84): at least one special character of this set. Source:
// the 400 of Managed PostgreSQL to pg_user_create, «validate password: at
// least one special character from !$%&()*+-,./:;<>=?@[\]^_{|}# is
// required», agent run of 1.7.0, 2 of 2 (04–05.11.2026); the rule is in no
// specification — discrepancy DB-9 of the registry. Only what was observed — no length, no other rule
// («Риск», R-9); the backslash of «[\]» counts too, so evo refuses no
// password the platform takes. A rule evo does not check stays the
// platform's 400, API_ERROR, as before.
const pgPasswordSpecials = `!$%&()*+-,./:;<>=?@[\]^_{|}#`

// pgPasswordRule checks the encoding and special character before the
// preview and the question, without echoing the password.
func pgPasswordRule(password string) error {
	if !utf8.ValidString(password) || strings.IndexByte(password, 0) >= 0 {
		return clierrors.New(clierrors.CodeUsage,
			i18n.T("password must be UTF-8 without NUL bytes", "Пароль должен быть в кодировке UTF-8 без нулевых байтов"),
			i18n.T("Check the password encoding and remove any NUL bytes.", "Проверьте кодировку пароля и удалите нулевые байты."))
	}
	if strings.ContainsAny(password, pgPasswordSpecials) {
		return nil
	}
	return clierrors.New(clierrors.CodeUsage,
		i18n.Tf("password has no special character: Managed PostgreSQL requires at least one of %s; nothing was sent",
			"в password нет спецсимвола: Managed PostgreSQL требует хотя бы один из %s; ничего не отправлено", pgPasswordSpecials),
		i18n.T("Add one of these characters to password. The rule is the platform's answer to pg_user_create (400), which evo checks before the question; other rules of the platform it does not know.",
			"Добавьте в password один из этих символов. Правило — ответ платформы на pg_user_create (400), его evo проверяет до вопроса; других правил платформы evo не знает."))
}

func (s *Registry) planPgUserDelete(ctx context.Context, args map[string]any) (*Plan, error) {
	cid := stringArg(args, "cluster_id")
	name := stringArg(args, "name")
	if cid == "" || name == "" {
		return nil, usageErr("'cluster_id' and 'name' are required", "нужны 'cluster_id' и 'name'")
	}
	cli, err := s.pgClient(ctx)
	if err != nil {
		return nil, err
	}
	project, early, err := s.pgChildDeleteCheck(ctx, cli, "pg_user_delete", cid, name)
	if err != nil || early != nil {
		return early, err
	}
	items, err := cli.ListUsers(ctx, cid)
	if err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(items, func(m map[string]any) bool { return m["name"] == name }) {
		return answered(s.deleteFailed("pg_user_delete", name, clierrors.New(clierrors.CodeNotFound,
			i18n.Tf("no user %q in cluster %s", "пользователя %q в кластере %s нет", name, cid), ""))), nil
	}
	preview := map[string]any{"message": i18n.Tf("pg_user_delete PERMANENTLY deletes user %q in cluster %s.",
		"pg_user_delete БЕЗВОЗВРАТНО удаляет пользователя %q в кластере %s.", name, cid)}
	return &Plan{provenProject: project, Preview: preview, Execute: func(ctx context.Context) (string, bool) {
		if err := cli.DeleteUser(ctx, cid, name); err != nil {
			return s.deleteFailed("pg_user_delete", name, fmt.Errorf(i18n.T("delete user: %w", "удаление пользователя: %w"), err))
		}
		return toJSON(map[string]any{"status": "deleted", "user": name}), false
	}}, nil
}

// --- Backups ---

func (s *Registry) handlePgBackups(ctx context.Context, args map[string]any) (string, bool) {
	cid := stringArg(args, "cluster_id")
	if cid == "" {
		return usageT("'cluster_id' is required", "нужен 'cluster_id'"), true
	}
	cli, err := s.pgClient(ctx)
	if err != nil {
		return errResult(err), true
	}
	items, err := cli.ListBackups(ctx, cid)
	if err != nil {
		return errResult(err), true
	}
	return toJSON(map[string]any{"backups": items}), false
}

func (s *Registry) planPgBackupCreate(ctx context.Context, args map[string]any) (*Plan, error) {
	cid := stringArg(args, "cluster_id")
	name := stringArg(args, "name")
	if cid == "" || name == "" {
		return answered(usageT("'cluster_id' and 'name' are required", "нужны 'cluster_id' и 'name'"), true), nil
	}
	cli, err := s.pgClient(ctx)
	if err != nil {
		return nil, err
	}
	// A backup of the name in the cluster: a repeat after a lost answer
	// made a second one (fault matrix, process audit 1.2.1).
	list := func(ctx context.Context) ([]map[string]any, error) { return namedResources(cli.ListBackups(ctx, cid)) }
	existing, err := list(ctx)
	if err != nil {
		return nil, fmt.Errorf(i18n.T("check the name is free: list backups: %w", "проверка, что имя свободно: список резервных копий: %w"), err)
	}
	if id, st, ok := takenName(existing, name); ok {
		return answered(nameTakenResult(i18n.T("backup", "резервная копия"), name, id, st, "pg_backups cluster_id="+cid)), nil
	}
	// ListBackups reads every page. An ID that was already present before
	// the POST cannot identify the new copy, even if its name changes.
	previous := make(map[string]bool, len(existing))
	for _, item := range existing {
		previous[strings.ToLower(stringArg(item, "id"))] = true
	}
	preview := map[string]any{"message": i18n.Tf("pg_backup_create starts a manual backup %q of cluster %s.",
		"pg_backup_create запускает ручное резервное копирование %q кластера %s.", name, cid),
		"preview": willPreview(engine.ResourcePGBackup, name, "", map[string]any{"cluster_id": cid}, []string{"cluster_id"})}
	return &Plan{Preview: preview, Execute: func(ctx context.Context) (string, bool) {
		op, err := cli.CreateBackup(ctx, cid, name)
		var rawOpID, rawResID string
		if op != nil {
			rawOpID, rawResID = op.ID, op.ResourceID
		}
		validOpID, hasOpID := validCloudID(rawOpID)
		_, hasCloudOpID := nonPlaceholderCloudID(rawOpID)
		resID, _ := validCloudID(rawResID)
		// Backup IDs are opaque. An unusable operation ID does not invalidate
		// a fresh backup ID, but it does rule out polling the operation.
		hasAcceptedBackupID := pgBackupID(resID, cid, validOpID) && !previous[strings.ToLower(resID)]
		var readBackupFailed bool
		readBackup := func(ctx context.Context) ([]map[string]any, error) {
			items, err := list(ctx)
			if err != nil {
				readBackupFailed = true
				return nil, err
			}
			var match []map[string]any
			for _, item := range items {
				id := stringArg(item, "id")
				if item["name"] != name || previous[strings.ToLower(id)] || statusGone(stringArg(item, "status")) {
					continue
				}
				if len(match) != 0 || !pgBackupID(id, cid, validOpID) {
					readBackupFailed = true
					return nil, clierrors.New(clierrors.CodeAPIError, i18n.T("the backup list does not identify a unique new backup", "по списку нельзя однозначно определить новую копию"), "")
				}
				match = append(match, item)
			}
			return match, nil
		}
		if err != nil || !hasCloudOpID {
			if err == nil {
				err = noID("operation")
			}
			return lostCreate(ctx, "pg_backup_create", readBackup, i18n.T("backup", "резервная копия"), name, nil, "pg_backups cluster_id="+cid, fmt.Errorf(i18n.T("create backup: %w", "создание резервной копии: %w"), err))
		}
		if !hasOpID && !hasAcceptedBackupID {
			lostText, lostErr := lostCreate(ctx, "pg_backup_create", readBackup, i18n.T("backup", "резервная копия"), name, nil, "pg_backups cluster_id="+cid, fmt.Errorf(i18n.T("create backup: %w", "создание резервной копии: %w"), noID("operation")))
			if !lostErr || readBackupFailed {
				return lostText, lostErr
			}
			out := map[string]any{
				"status":       "backing_up",
				"operation_id": rawOpID,
				"note": i18n.T(fmt.Sprintf("Async — check backups with pg_backups cluster_id=%s.", cid),
					fmt.Sprintf("Асинхронно — копию и её состояние покажет evo pg backups %s.", cid)),
			}
			nextStep(out, "pg_backups", map[string]any{"cluster_id": cid})
			return toJSON(out), false
		}
		if opID, ok := validCloudUUID(validOpID); ok {
			// The read of the operation knows only its id and reads no backup:
			// the note names the read after it ends (#1816; a convention of the
			// step after an operation — the backlog of 1.10).
			out := map[string]any{"status": "backing_up", "operation_id": opID,
				"note": i18n.T(fmt.Sprintf("Async — poll pg_operation(operation_id). The read of the operation does not read a backup: once it is done, pg_backups cluster_id=%s names the backup and its state.", cid),
					fmt.Sprintf("Асинхронно — ход: evo pg operation %s. Чтение операции резервную копию не читает: когда операция кончится, копию и её состояние покажет evo pg backups %s.", quoteCloud(opID), cid))}
			// The operation can identify the cluster. In that case only the
			// cluster's backup list can supply the ID of the new backup.
			if hasAcceptedBackupID {
				out["backup_id"] = resID
				s.goingOn(ctx, out, "pg_operation", opID, resID, listedBy(list, resID, name))
			} else {
				s.goingOn(ctx, out, "pg_operation", opID, "", func(ctx context.Context) (map[string]any, error) {
					items, err := readBackup(ctx)
					if len(items) == 0 {
						return nil, err
					}
					out["backup_id"] = items[0]["id"]
					return items[0], nil
				})
			}
			return toJSON(out), false
		}
		out := map[string]any{"status": "backing_up",
			"note": i18n.T(fmt.Sprintf("Async — check backups with pg_backups cluster_id=%s.", cid),
				fmt.Sprintf("Асинхронно — копию и её состояние покажет evo pg backups %s.", cid))}
		nextStep(out, "pg_backups", map[string]any{"cluster_id": cid})
		if hasAcceptedBackupID {
			out["backup_id"] = resID
			s.goingOnResourceStatus(ctx, out, "", resID, listedBy(list, resID, name))
		} else {
			s.goingOnResourceStatus(ctx, out, "", "", func(ctx context.Context) (map[string]any, error) {
				items, err := readBackup(ctx)
				if len(items) == 0 {
					return nil, err
				}
				if id := stringArg(items[0], "id"); pgBackupID(id, cid, validOpID) {
					if _, ok := nonPlaceholderCloudID(id); ok {
						out["backup_id"] = id
					}
				}
				return items[0], nil
			})
		}
		return toJSON(out), false
	}}, nil
}

func pgBackupID(id, clusterID, operationID string) bool {
	id = strings.TrimSpace(id)
	return id != "" && !projectscope.SameResourceID(id, clusterID) && !projectscope.SameResourceID(id, operationID)
}

// pgCreatePreview is the preview of pg_create: the cluster as resolved,
// priced by the tariff of Managed PostgreSQL (Price) when its size is known.
func pgCreatePreview(cfg config.Config, will map[string]any) engine.CreatePreview {
	name, _ := will["name"].(string)
	p := engine.CreatePreview{Resource: engine.ResourcePGCluster, Name: name,
		ProjectID: cfg.ProjectID, ProjectFrom: cfg.ProjectOrigin}
	for _, k := range []string{"version", "specification_id", "cpu", "memory_gb", "storage_gb", "instances", "deployment_mode",
		"subnet_id", "subnet_name", "initial_database", "backup_enabled", "backup_schedule", "backup_retention_days"} {
		p.Add(k, will[k])
	}
	p.Add("access", pgAccess())
	if cpu, ram := pgInt(will, "cpu", 0), pgInt(will, "memory_gb", 0); cpu > 0 && ram > 0 {
		p.PG = &pricing.PGSize{CPU: cpu, RAMGB: ram, StorageGB: pgInt(will, "storage_gb", 0), Instances: pgInt(will, "instances", 1)}
	}
	p.Price()
	return p
}

// pgQuota uses the same paginated project usages and resource catalogue as org_quotas.
func (s *Registry) pgQuota(ctx context.Context, project string, size *pricing.PGSize) *engine.QuotaCheck {
	if project == "" {
		return &engine.QuotaCheck{Reason: engine.QuotaNotRead, Note: i18n.T("Quota not checked: the project is unknown.", "Квота не проверена: проект неизвестен.")}
	}
	ctx, cancel := context.WithTimeout(ctx, engine.PreviewLookupTimeout)
	defer cancel()
	usages, err := s.readOrgQuotas(ctx, project)
	if errors.Is(err, engine.ErrQuotasForbidden) {
		return &engine.QuotaCheck{Reason: engine.QuotaProjectKey, Note: i18n.T("Quota not checked: this key cannot read project quotas.", "Квота не проверена: у ключа нет доступа к квотам проекта.")}
	}
	if err != nil {
		return &engine.QuotaCheck{Reason: engine.QuotaNotRead, Note: i18n.T("Quota not checked: could not read project quotas.", "Квота не проверена: не удалось прочитать квоты проекта.")}
	}
	rows := make([]pgQuotaRow, 0, len(usages))
	for _, u := range usages {
		rows = append(rows, pgQuotaRow{
			Product: stringArg(u, "product"), Name: stringArg(u, "name"), Unit: stringArg(u, "unit"),
			Limit: u["limit"], Usage: u["usage"],
		})
	}
	return pgQuotaResult(rows, size)
}

type pgQuotaRow struct {
	Product, Name, Unit string
	Limit, Usage        any
}

// Quota amounts may be decimal strings or JSON numbers. Keep large integers
// in decimal notation and reject fractional amounts without rounding.
func pgQuotaAmount(value any) (int64, error) {
	text, _ := value.(string)
	if n, ok := value.(float64); ok {
		text = strconv.FormatFloat(n, 'f', -1, 64)
	}
	return strconv.ParseInt(text, 10, 64)
}

// The catalogue supplies the display names and units for the opaque resource codes.
func (r pgQuotaRow) dimension() string {
	product := strings.TrimSuffix(strings.TrimSpace(r.Product), "®")
	if !strings.EqualFold(product, "Evolution Managed PostgreSQL") && !strings.EqualFold(product, "Managed PostgreSQL") {
		return ""
	}
	switch strings.ReplaceAll(strings.ToLower(strings.TrimSpace(r.Name)), "ё", "е") {
	case "инстансы", "instances", "clusters":
		return "clusters"
	case "vcpu":
		return "vCPU"
	case "ram", "объем ram":
		return "RAM"
	case "объем дисков", "disk capacity", "disk storage":
		return "storage"
	}
	return ""
}

func pgQuotaResult(rows []pgQuotaRow, size *pricing.PGSize) *engine.QuotaCheck {
	byDimension := make(map[string][]pgQuotaRow)
	for _, row := range rows {
		key := row.dimension()
		if key != "" {
			byDimension[key] = append(byDimension[key], row)
		}
	}
	if size == nil {
		size = &pricing.PGSize{}
	}
	count := []string{"шт", "ед", "pcs", "units"}
	gb := []string{"гб", "gb"}
	var missing, short []string
	// One cluster consumes one instance quota. Estimate disk use on every node, as for its price.
	for _, need := range []struct {
		key, label     string
		units          []string
		perNode, nodes int
	}{
		{"clusters", i18n.T("clusters", "кластеры"), count, 1, 1},
		{"vCPU", "vCPU", count, size.CPU, size.Instances},
		{"RAM", "RAM", gb, size.RAMGB, size.Instances},
		{"storage", i18n.T("storage", "диски"), gb, size.StorageGB, size.Instances},
	} {
		match := byDimension[need.key]
		if len(match) != 1 || need.perNode <= 0 || need.nodes <= 0 {
			missing = append(missing, need.label)
			continue
		}
		row := match[0]
		limit, le := pgQuotaAmount(row.Limit)
		usage, ue := pgQuotaAmount(row.Usage)
		unit := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(row.Unit)), ".")
		if le != nil || ue != nil || limit < 0 || usage < 0 || !slices.Contains(need.units, unit) {
			missing = append(missing, need.label)
			continue
		}
		if (limit-usage)/int64(need.nodes) < int64(need.perNode) {
			short = append(short, fmt.Sprintf("%s (%d/%d)", need.label, usage, limit))
		}
	}
	q := &engine.QuotaCheck{Checked: true, Reason: "sufficient", Note: i18n.T(
		"The project quotas for clusters, vCPU, RAM and storage are sufficient for this estimate (storage counted per node).",
		"Квот проекта на кластеры, vCPU, RAM и диски хватает для расчётной потребности (диски учтены на каждом узле).")}
	if len(short) > 0 {
		q.Reason = "insufficient"
		q.Note = i18n.Tf("Insufficient project quota for the estimated demand (storage per node), used/limit: %s.",
			"Квоты проекта недостаточно для расчётной потребности (диски на каждом узле), занято/лимит: %s.", strings.Join(short, ", "))
	}
	if len(missing) > 0 {
		note := i18n.Tf("Quota not checked for %s: missing or ambiguous project limits, units, usage or cluster size.",
			"Квота не проверена для %s: неполные или неоднозначные данные о лимите проекта, единицах, использовании или размере кластера.", strings.Join(missing, ", "))
		if len(short) == 0 {
			return &engine.QuotaCheck{Reason: engine.QuotaNotMapped, Note: note}
		}
		q.Note += " " + note
	}
	return q
}
