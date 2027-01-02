// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/images"
	"github.com/shatim-ops/evo-cli/internal/pager"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/stack"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// The resources a project-bound registry (SetProjectBound: evo mcp
// --allow-project, H9) acts on by id. The factory refuses an engine for a
// project outside --allow-project, and so every call that names its project
// (project_id) or works in the server's. A resource addressed by its id is
// another matter: GET /v1/clusters/{id} carries no project, and with a key
// of the organization it reads, changes or deletes the cluster of any
// project the key sees (release audit 1.2, REL12-3). So every argument that
// names a resource by id is declared here (Decl.IDArgs), and a bound registry
// checks, before the handler runs, that the resource is in an allowed
// project: its kind (ownerKind) finds the project, and the factory decides
// whether it is allowed. An argument that needs no check says why. Without
// SetProjectBound nothing here runs: no request, no answer changes.

// ownerKind is a kind of resource addressed by id, and how to tell the
// project that owns one.
type ownerKind struct {
	// what names the kind in messages ("PostgreSQL cluster").
	what string
	// byName: a value that is not a UUID is a name, which the handler
	// finds in the server's project (vm_get takes a VM's name in vm_id):
	// it addresses nothing by id, so the check passes it; a UUID must be
	// one of the project's (FB121-2).
	byName bool
	// listTool lists the resources of the project (the hint of a refusal).
	listTool string
	// check refuses id unless it names a resource of an allowed project.
	check func(ctx context.Context, c *ownerCall, k *ownerKind, id string) error
	// project is the project that owns id, read without a write; "" when
	// the kind cannot tell: its answer by id names none and the call's
	// project does not hold the resource. The preview of a change
	// addressed by id names it (namedProject).
	project func(ctx context.Context, c *ownerCall, id string) (string, error)
	// card reads one resource by ID for diagnostics. A disk on a
	// restricted server needs admission by its project list first.
	card func(ctx context.Context, c *ownerCall, id string) (map[string]any, error)
}

// idArg is an argument that names a resource by id: the kind whose owner a
// bound registry checks, or, with no kind, why it needs no check.
type idArg struct {
	vmSelector vmSelectorMode
	name       string
	kind       *ownerKind
	why        string
	// listTool names the list tool where ids for this argument come from when
	// kind is nil (for example, whyListed resolved directly by the handler).
	listTool string
	// target: the call changes this resource or creates inside it, and its
	// request names no project of its own, so the write lands in the
	// project of this resource (namedProject).
	target bool
	// ids reads the argument; nil reads it as one string.
	ids func(args map[string]any) []string
	// party resolves the argument the way the tool's handler does (a name
	// or an address to the id of the resource): the change acts on that
	// resource, and the record of the call names it (intent.Intent.Parties)
	// — the same arguments on another resource are another call (R-101).
	// nil for an argument that is an id already or names no participant.
	party func(ctx context.Context, r *Registry, ref string) (id string, err error)
}

// Reasons of the arguments that need no check.
const (
	whyProjectArg = "the project itself: the server's engine factory admits only the projects of --allow-project (checkAllowedProject); " +
		"org_quotas and iam_service_accounts are the documented reads of other projects"
	whyCatalogue = "an entry of a catalogue shared by every project (zone, specification, version), not a project's resource"
	whyLocal     = "a saved plan or stack job: the registry checks its stored project before using the object"
	whyListed    = "the handler resolves it through the project's own list (vm_list, list_floating_ips, list_security_groups, " +
		"list_subnets) and refuses one that is not there"
	whyFilter = "a filter of a list of the call's project (listSpecs): evo resolves it through the project's own list and only compares it with " +
		"the items that list read; it reaches no API as an id"
	whyInProject = "the request carries the project (projectId in the query), and the API looks the resource up in that project"
	whyInParent  = "a part of the resource the call's other id argument names (checked): the API addresses it inside that resource"
	// whyContinued: D102.
	whyContinued = "the VM the next step of a call goes on with (continuedVM): the call only reads it by id, to refuse when it is gone; " +
		"what the call writes lands in its own project, as without the argument"
	whyContainerImage = "a container image reference (registry/name:tag) the app pulls, not a Cloud.ru resource id"
	whyReference      = "a reference inside a request on a checked resource or a create in the call's project, which the service resolves within that project; " +
		"evo has no lookup of its project"
)

// targetIDs are the VM ids of tg_create's targets ([{id, interface_id}]).
func targetIDs(args map[string]any) []string {
	raw, _ := args["targets"].([]any)
	var out []string
	for _, t := range raw {
		if m, ok := t.(map[string]any); ok {
			if id, _ := m["id"].(string); id != "" {
				out = append(out, id)
			}
		}
	}
	return out
}

// targetArgs are the arguments of the tool that name the resource its
// write lands in (idArg.target).
func (d Decl) targetArgs() []idArg {
	var out []idArg
	for _, a := range d.IDArgs {
		if a.target {
			out = append(out, a)
		}
	}
	return out
}

// values reads the ids of the argument in args.
func (a idArg) values(args map[string]any) []string {
	if a.ids != nil {
		return a.ids(args)
	}
	if v := stringArg(args, a.name); strings.TrimSpace(v) != "" {
		return []string{v}
	}
	return nil
}

// checkedIDArgs are the arguments of the tool a bound registry checks.
func (d Decl) checkedIDArgs() []idArg {
	var out []idArg
	for _, a := range d.IDArgs {
		if a.kind != nil {
			out = append(out, a)
		}
	}
	return out
}

type callProjectKey struct{}
type admittedTargetKey struct{ tool string }

// admittedTarget identifies the primary argument independently of auxiliary IDs.
type admittedTarget struct{ argument, id, dnsZone string }

func (t admittedTarget) matches(record string) bool {
	arg, id, ok := strings.Cut(record, "=")
	return ok && t.argument == arg && t.id == id
}

func targetOfCall(ctx context.Context, tool string) (admittedTarget, bool) {
	t, ok := ctx.Value(admittedTargetKey{tool}).(admittedTarget)
	return t, ok
}

func withCallProject(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, callProjectKey{}, projectscope.Canonical(id))
}

func callProject(ctx context.Context) string {
	id, _ := ctx.Value(callProjectKey{}).(string)
	return id
}

func sameCallProject(ctx context.Context, a, b string) bool {
	if callProject(ctx) != "" {
		return projectscope.Canonical(a) == projectscope.Canonical(b)
	}
	return a == b
}

// admitRecordProject checks only local membership. Older embedded servers
// delegate membership to their local factory and fail closed on every error.
func (r *Registry) admitRecordProject(id string) bool {
	if !r.projectBound {
		return true
	}
	id = projectscope.Canonical(id)
	if r.projects.Bound() {
		return r.projects.Allows(id)
	}
	if id == "" || r.newEngine == nil {
		return false
	}
	eng, err := r.newEngine(map[string]any{"ProjectID": id})
	return err == nil && eng != nil && projectscope.Canonical(eng.Config.ProjectID) == id
}

// admitStoredProject also verifies that the server can build a client for
// the recorded project. Building the engine is local and does not authenticate.
func (r *Registry) admitStoredProject(id string) bool {
	if !r.projectBound {
		return true
	}
	id = projectscope.Canonical(id)
	if id == "" || !r.projects.Allows(id) || r.newEngine == nil {
		return false
	}
	_, err := r.engineForRecord(id)
	return err == nil
}

type projectAdmission string

const (
	projectByHandler   projectAdmission = "handler"
	projectRequired    projectAdmission = "required"
	projectFromJob     projectAdmission = "job"
	projectFromParent  projectAdmission = "parent"
	projectDeployState projectAdmission = "deploy_state"
)

type vmSelectorMode string

const (
	vmUUID          vmSelectorMode = "uuid"
	vmOptionalUUID  vmSelectorMode = "optional_uuid"
	vmNameInProject vmSelectorMode = "project_name"
)

// ExternalTarget asks the engine factory for the project only. The gateway
// resolves the selected token source separately after catalog admission.
const ExternalTarget = "ExternalTarget"

func (r *Registry) admitCall(t Tool, next Handler) Handler {
	return func(ctx context.Context, args map[string]any) (string, bool) {
		id := stringArg(args, "project_id")
		if t.Decl.Admission == projectByHandler {
			return next(ctx, args)
		}
		if planID := stringArg(args, t.Decl.PlanArg); t.Decl.PlanArg != "" && planID != "" {
			plan, err := r.loadCallPlan(t.Name, planID, id, callerOf(ctx) != nil)
			if err != nil {
				return errResult(err), true
			}
			id = projectscope.Canonical(plan.ProjectID)
			ctx = context.WithValue(ctx, admittedPlanKey{}, plan)
		}
		if jobID := stringArg(args, "job_id"); jobID != "" && t.Decl.Admission == projectFromJob {
			job, err := r.loadJob(jobID)
			if err != nil {
				return errResult(err), true
			}
			id = projectscope.Canonical(job.ProjectID)
			ctx = context.WithValue(ctx, admittedJobKey{}, job)
		}
		if id != "" || t.Decl.Project || t.Mutating || t.Decl.Admission == projectRequired {
			if r.newEngine == nil {
				// A file or environment credential has no Cloud.ru engine.
				// Still require an explicit, admitted project before preflight.
				if op := t.Decl.Op; op != nil && op.Keyless() && projectscope.IsUUID(id) && r.admitRecordProject(id) {
					return next(withCallProject(ctx, id), args)
				}
				return errResult(clierrors.ProjectRequired()), true
			}
			var overrides map[string]any
			if id != "" {
				overrides = map[string]any{"ProjectID": id}
			} else if t.Decl.Admission == projectFromParent && callProject(ctx) == "" && r.projects.First() != "" {
				// The parent determines where the write lands. Use permitted
				// credentials for its ownership lookup even without a default.
				overrides = map[string]any{"ProjectID": r.projects.First()}
			}
			if t.Decl.External && !t.Decl.Embedded {
				if overrides == nil {
					overrides = map[string]any{}
				}
				overrides[ExternalTarget] = true
			}
			eng, err := r.resolveProject(ctx, overrides, t.Decl.External && t.Decl.Project)
			if err != nil {
				return errResult(err), true
			}
			if eng == nil || !r.admitRecordProject(eng.Config.ProjectID) || (id != "" && projectscope.Canonical(eng.Config.ProjectID) != projectscope.Canonical(id)) {
				return errResult(clierrors.ProjectRequired()), true
			}
			if !t.Decl.External || t.Decl.Embedded {
				callAuthPinOf(ctx).setEngineIfEmpty(eng)
			}
			ctx = withCallProject(ctx, eng.Config.ProjectID)
			if t.Decl.Admission == projectDeployState {
				// Check the local target before resolving image IDs or opening an intent.
				sf, err := state.Read(state.DefaultPath(eng.StateDir))
				if err != nil {
					return errResult(state.UnavailableError(err)), true
				}
				project := callProject(ctx)
				if err := engine.CheckDeployTarget(sf, project); err != nil {
					return errResult(err), true
				}
				view := sf.ProjectView(func(id string) bool { return projectscope.Canonical(id) == project })
				ctx = context.WithValue(ctx, deployViewKey{}, view)
			}
		}
		return next(ctx, args)
	}
}

// boundToProjects wraps the handler of t for a registry bound to its projects
// (SetProjectBound): before the handler, every id argument of the call
// must name a resource of an allowed project; after a mutating call, the
// operation it started is remembered for the group's *_operation tool. Not
// bound, the handler runs as it is. A tool with nothing to check or
// remember keeps its handler.
func (r *Registry) boundToProjects(t Tool, next Handler) Handler {
	checks := t.Decl.checkedIDArgs()
	if len(checks) == 0 && !t.Mutating {
		return next
	}
	return func(ctx context.Context, args map[string]any) (string, bool) {
		if !r.projectBound {
			return next(ctx, args)
		}
		c := &ownerCall{r: r, args: args, group: t.Group, pin: callAuthPinOf(ctx)}
		for _, a := range checks {
			ids := a.values(args)
			if a.target && a.kind == kindVM && len(ids) == 0 && stringArg(args, "name") != "" {
				ids = []string{stringArg(args, "name")}
			}
			for _, id := range ids {
				c.verified = ""
				if t.Decl.NetworkCreate && a.target {
					id = projectscope.Canonical(id)
				}
				if a.target && a.kind.byName && !looksUUID(id) {
					vm, err := r.resolveVMFor(ctx, t.Name, id, callProject(ctx))
					if err != nil {
						return errResult(err), true
					}
					if !projectscope.IsUUID(vm.ID) {
						return errResult(clierrors.New(clierrors.CodeConfigInvalid, i18n.T("The VM lookup returned an invalid ID.", "При поиске ВМ получен некорректный ID."), i18n.T("Ask the server operator to check the resource.", "Попросите оператора сервера проверить ресурс."))), true
					}
					id = vm.ID
				}
				if (a.vmSelector == vmUUID || a.vmSelector == vmOptionalUUID && strings.TrimSpace(id) != "") && !isUUID(id) {
					return errResult(notInProject(a.kind, id)), true
				}
				if err := c.checkArgument(ctx, t.Decl, a, id); err != nil {
					return errResult(err), true
				}
				if job, ok := ctx.Value(admittedJobKey{}).(*stack.Job); ok && c.verified != "" && !sameCallProject(ctx, job.ProjectID, c.verified) {
					return errResult(notInProject(a.kind, id)), true
				}
				if a.target && c.primary == "" {
					c.primary = projectscope.Canonical(c.verified)
					// Shared images pass the read check without an owner.
					// They cannot be the target of a write.
					if c.primary == "" && a.kind == kindImage {
						return errResult(notInProject(a.kind, id)), true
					}
					if c.primary == "" {
						return errResult(c.admit(a.kind, id, "")), true
					}
					ctx = context.WithValue(ctx, admittedTargetKey{t.Name}, admittedTarget{argument: a.name, id: id, dnsZone: c.dnsZone})
					if t.Decl.Admission == projectFromParent {
						ctx = withCallProject(ctx, c.primary)
						c.eng = nil // resolve the next hop in the VPC's project
					}
				}
			}
		}
		if c.primary != "" {
			ctx = withCallProject(ctx, c.primary)
		} else if !t.Mutating && len(checks) == 1 && c.eng != nil && c.verified != "" && c.verified == c.eng.Config.ProjectID {
			// Pin a read to the same project that established membership.
			ctx = withCallProject(ctx, c.verified)
		}
		if c.admittedOp != nil {
			ctx = withAdmittedK8sOperation(ctx, *c.admittedOp)
		}
		pending := &pendingOperation{tool: t.Name}
		if t.Mutating {
			ctx = context.WithValue(ctx, pendingOperationKey{}, pending)
		}
		text, isErr := next(ctx, args)
		if pending.sent && !isErr {
			if opID := startedOperationID(text); opID != "" {
				if c.primary != "" {
					if eng, err := r.pinnedEngineFor(withCallProject(ctx, c.primary)); err == nil && eng != nil && projectscope.Canonical(eng.Config.ProjectID) == c.primary {
						var saID string
						if m := pinnedMaker(ctx, eng); m != nil {
							saID = m.ServiceAccountID
						}
						if fp := makerFingerprint(eng); fp != "" || saID != "" {
							r.ops.rememberOwner(t.Group, opID, operationOwner{
								project:     c.primary,
								fingerprint: fp,
								saID:        saID,
							})
						} else {
							r.ops.remember(t.Group, opID)
						}
					} else {
						r.ops.remember(t.Group, opID)
					}
				} else {
					r.ops.remember(t.Group, opID)
				}
			}
		} else if pending.sent && isErr && t.Decl.RememberPendingOp {
			// A cancelled wait can return the accepted operation even when
			// the deleted resource was originally created outside evo.
			own, _ := ctx.Value(callRecordsKey{}).(*callRecords)
			if own != nil && own.hasOpen && own.open.Tool == t.Name && own.open.KeyFingerprint != "" && own.open.ProjectID == c.primary && c.primary != "" {
				var saID string
				if own.open.Key != nil {
					saID = own.open.Key.ServiceAccountID
				}
				r.ops.rememberOwner(t.Group, startedOperationID(text), operationOwner{project: c.primary, fingerprint: own.open.KeyFingerprint, saID: saID})
			}
		}
		if t.Mutating && strings.Contains(text, `_operation"`) {
			text = r.VerifyReadAnswer(ctx, t.Name, args, text)
		}
		return text, isErr
	}
}

// DNS has project-scoped zone lists. Check only allowed collections, and
// propagate an incomplete read rather than treating it as proof of absence.
func (c *ownerCall) checkArgument(ctx context.Context, d Decl, a idArg, id string) error {
	if a.vmSelector == vmNameInProject && !isUUID(id) {
		// vm_get validated the selector in checkVMGetArgs and resolves any
		// non-UUID as a VM name within the call's project (handleVMGet).
		return nil
	}
	if d.Admission != projectFromParent || a.kind != kindDNSZone || !c.r.projects.Bound() {
		return a.kind.check(ctx, c, a.kind, id)
	}
	for _, project := range c.r.projects.IDs() {
		projectCtx := withCallProject(ctx, project)
		_, err := c.r.dnsRecordZone(projectCtx, id, stringArg(c.args, "type"))
		if err == nil {
			return c.admit(a.kind, id, project)
		}
		if !stderrors.Is(err, errRecordZoneNotListed) {
			return err
		}
	}
	return notInProject(a.kind, id)
}

// ownerCall is one call being checked: the registry, the arguments and the
// engine of the call's project, built once.
type ownerCall struct {
	r          *Registry
	args       map[string]any
	group      string
	eng        *engine.Engine
	pin        *callAuthPin
	verified   string
	primary    string
	dnsZone    string // parent proved by the project's zone list for a DNS record
	admittedOp *admittedK8sOperation
}

// engine is the authenticated engine of the call's project: project_id of
// the call when it has one (deploy, provision), else the server's.
func (c *ownerCall) engine(ctx context.Context) (*engine.Engine, error) {
	if c.eng != nil {
		return c.eng, nil
	}
	var overrides map[string]any
	if p := stringArg(c.args, "project_id"); p != "" {
		overrides = map[string]any{"ProjectID": p}
	}
	eng, err := c.r.authedEngine(ctx, overrides)
	if err != nil {
		return nil, err
	}
	c.eng = eng
	return eng, nil
}

// project is the project of the call (engine).
func (c *ownerCall) project(ctx context.Context) (string, error) {
	eng, err := c.engine(ctx)
	if err != nil {
		return "", err
	}
	return eng.Config.ProjectID, nil
}

// ErrProjectNotAllowed marks the factory's refusal of a project outside
// the server's (evo mcp --allow-project, checkAllowedProject): admit
// answers it as notInProject, and any other error of the factory as it is.
var ErrProjectNotAllowed = i18n.Err("project not allowed on this server", "проект не разрешён на этом сервере")

// admit refuses a resource whose project is not allowed: the factory
// decides, as for project_id (checkAllowedProject). Its refusal is answered
// as notInProject — NOT_FOUND, naming no project — so that a resource of
// another project reads as one that is gone: a client probing ids learns
// neither that it exists nor whose it is, and an agent that takes
// NOT_FOUND for "already deleted" stays right. A resource whose answer
// names no project is refused too, as CONFIG_INVALID: unknown is not
// allowed, and not absent either.
func (c *ownerCall) admit(k *ownerKind, id, project string) error {
	project = projectscope.Canonical(project)
	if project == "" {
		return clierrors.New(clierrors.CodeConfigInvalid,
			i18n.Tf("the answer for %s %s names no project, so this --allow-project server cannot tell whose it is; nothing was done",
				"в ответе о ресурсе «%s» %s нет проекта: сервер с --allow-project не может определить, чей он; ничего не сделано", k.what, id),
			i18n.T("Ask the server's operator to check the resource in the Cloud.ru console.",
				"Попросите оператора сервера проверить ресурс в консоли Cloud.ru."))
	}
	if c.r.projects.Bound() && !c.r.projects.Allows(project) {
		return notInProject(k, id)
	}
	if c.pin != nil {
		if pinned := c.pin.pinnedEngine(); pinned != nil {
			if projectscope.Canonical(pinned.Config.ProjectID) == project || c.r.projects.Bound() {
				c.verified = project
				return nil
			}
		}
	}
	if eng, err := c.r.newEngine(map[string]any{"ProjectID": project}); err != nil {
		if stderrors.Is(err, ErrProjectNotAllowed) {
			return notInProject(k, id)
		}
		// A broken setup (a profile, no key) is that, not "no such
		// resource" (audit Fable 1.2.1, FB121-5).
		return err
	} else if eng == nil || projectscope.Canonical(eng.Config.ProjectID) != project {
		return clierrors.ProjectRequired()
	} else if c.pin != nil {
		c.pin.setEngineIfEmpty(eng)
	}
	c.verified = project
	return nil
}

// notInProject is the refusal of a resource outside the server's projects:
// of another project, or gone — one answer for both, NOT_FOUND as the API
// gives for one that is gone, naming no project.
func notInProject(k *ownerKind, id string) error {
	// One answer for both a resource of another project and one that is
	// gone (D26, H9 б): naming both reasons keeps an agent from hunting
	// for another server when the resource was deleted (G130-16).
	return clierrors.New(clierrors.CodeNotFound,
		i18n.Tf("%s %s is deleted or not in the projects of this server (--allow-project); nothing was done",
			"%s %s удалён или не в проектах этого сервера (--allow-project); ничего не сделано", k.what, id),
		i18n.Tf("Take the id from %s.", "id — в выводе %s.", k.listTool))
}

// gone is the error of a read by id in a check: a resource the API does
// not have is notInProject, the answer of one of another project, so the
// two read alike; any other error is as it is.
func gone(k *ownerKind, id string, err error) error {
	if notThere(err) {
		return notInProject(k, id)
	}
	return err
}

// notThere tells the error of a read by id that says the API has no such
// resource: its code, or a 404.
func notThere(err error) bool {
	if pager.IsIncomplete(err) {
		return false
	}
	var ce *clierrors.CLIError
	return stderrors.As(err, &ce) && (ce.Code == clierrors.CodeNotFound || ce.Code == clierrors.CodeVMNotFound) ||
		apiStatus(err) == http.StatusNotFound
}

// projectField is the project of a resource as the API gives it:
// project_id (the snake_case services) or projectId (grpc-gateway JSON).
func projectField(m map[string]any) string {
	for _, k := range []string{"project_id", "projectId"} {
		if v, _ := m[k].(string); v != "" {
			return v
		}
	}
	return ""
}

// byProjectField is a kind whose answer by id names its project.
func byProjectField(what, listTool string, get func(ctx context.Context, c *ownerCall, id string) (map[string]any, error)) *ownerKind {
	project := func(ctx context.Context, c *ownerCall, id string) (string, error) {
		m, err := get(ctx, c, id)
		return projectField(m), err
	}
	return &ownerKind{what: what, listTool: listTool, project: project, card: get, check: func(ctx context.Context, c *ownerCall, k *ownerKind, id string) error {
		p, err := project(ctx, c, id)
		if err != nil {
			return gone(k, id, err)
		}
		return c.admit(k, id, p)
	}}
}

// inProjectList is a kind whose answer by id names no project: the list of
// the call's project (admitted by the factory when its engine was built)
// must hold the id.
func inProjectList(what, listTool string, list func(ctx context.Context, c *ownerCall) ([]string, error)) *ownerKind {
	k := &ownerKind{what: what, listTool: listTool}
	// held: the call's project holds id (a name is the handler's to find
	// there, byName).
	held := func(ctx context.Context, c *ownerCall, id string) (bool, error) {
		if k.byName && !looksUUID(id) {
			return true, nil
		}
		ids, err := list(ctx, c)
		return slices.Contains(ids, id), err
	}
	k.check = func(ctx context.Context, c *ownerCall, k *ownerKind, id string) error {
		ok, err := held(ctx, c, id)
		if err != nil {
			return err
		}
		if !ok {
			return notInProject(k, id)
		}
		c.verified, err = c.project(ctx)
		return err
	}
	k.project = func(ctx context.Context, c *ownerCall, id string) (string, error) {
		if ok, err := held(ctx, c, id); err != nil || !ok {
			return "", err
		}
		return c.project(ctx)
	}
	return k
}

// byName marks k as taking a name where a UUID is not given (byName).
func byName(k *ownerKind) *ownerKind {
	k.byName = true
	return k
}

// computeList is the list of a Compute resource in the call's project:
// the Compute API's answer by id names no project the code reads
// (GET /vms/{id}, /floating-ips/{id}), and DELETE, PUT and POST by id take
// no project_id (the one evo sends is not in compute/openapi-v3.yaml).
func computeList(list func(ctx context.Context, eng *engine.Engine) ([]string, error)) func(context.Context, *ownerCall) ([]string, error) {
	return func(ctx context.Context, c *ownerCall) ([]string, error) {
		eng, err := c.engine(ctx)
		if err != nil {
			return nil, err
		}
		return list(ctx, eng)
	}
}

// mapIDs are the "id" fields of a raw list.
func mapIDs(items []map[string]any) []string {
	out := make([]string, 0, len(items))
	for _, m := range items {
		if id, _ := m["id"].(string); id != "" {
			out = append(out, id)
		}
	}
	return out
}

// A project list containing an unidentified cluster cannot establish either
// membership or absence for an operation restricted to that project.
func clusterIDs(items []map[string]any, err error) ([]string, error) {
	if err != nil {
		return nil, err
	}
	return identifiedIDs(items, i18n.T("a cluster has no ID to check", "у кластера нет ID для проверки"))
}

func identifiedIDs(items []map[string]any, missing string) ([]string, error) {
	ids := make([]string, 0, len(items))
	for _, item := range items {
		id, _ := item["id"].(string)
		if strings.TrimSpace(id) == "" {
			return nil, pager.Incomplete(missing)
		}
		ids = append(ids, id)
	}
	return ids, nil
}

func diskOwnerKind() *ownerKind {
	k := inProjectList("disk", "disk_list", computeList(func(ctx context.Context, eng *engine.Engine) ([]string, error) {
		disks, err := eng.Cloud.ListDisks(ctx, eng.Config.ProjectID)
		if err != nil {
			if notThere(err) {
				return nil, pager.Incomplete(i18n.T("the project disk list was unavailable", "список дисков проекта недоступен"))
			}
			return nil, err
		}
		return identifiedIDs(disks, i18n.T("a disk has no ID to check", "у диска нет ID для проверки"))
	}))
	k.card = func(ctx context.Context, c *ownerCall, id string) (map[string]any, error) {
		eng, err := c.engine(ctx)
		if err != nil {
			return nil, err
		}
		return eng.Cloud.GetDisk(provision.WithExpectedProject(ctx, firstNonEmptyStr(callProject(ctx), eng.Config.ProjectID)), id)
	}
	return k
}

func vmOwnerKind() *ownerKind {
	k := byName(inProjectList("VM", "vm_list", computeList(func(ctx context.Context, eng *engine.Engine) ([]string, error) {
		vms, err := eng.Cloud.ListVMsInProject(ctx, eng.Config.ProjectID)
		ids := make([]string, 0, len(vms))
		for _, v := range vms {
			if v == nil || !v.MatchesProject(eng.Config.ProjectID) {
				continue
			}
			ids = append(ids, v.ID)
		}
		return ids, err
	})))
	k.card = func(ctx context.Context, c *ownerCall, id string) (map[string]any, error) {
		eng, err := c.engine(ctx)
		if err != nil {
			return nil, err
		}
		vm, err := eng.Cloud.GetVM(ctx, id)
		if err != nil {
			return nil, err
		}
		if vm == nil {
			return nil, nil
		}
		return map[string]any{"id": vm.ID, "name": vm.Name, "state": vm.Status}, nil
	}
	return k
}

func kafkaOwnerKind() *ownerKind {
	k := inProjectList("Kafka cluster", "kafka_list", func(ctx context.Context, c *ownerCall) ([]string, error) {
		cli, _, err := c.r.kafkaClientEng(ctx)
		if err != nil {
			return nil, err
		}
		return clusterIDs(cli.ListClusters(ctx, kafkaQuery()))
	})
	k.card = func(ctx context.Context, c *ownerCall, id string) (map[string]any, error) {
		eng, err := c.engine(ctx)
		if err != nil {
			return nil, err
		}
		cli, err := kafkaClientForEngine(ctx, eng)
		if err != nil {
			return nil, err
		}
		return cli.GetCluster(ctx, id)
	}
	return k
}

func redisOwnerKind() *ownerKind {
	k := inProjectList("Redis cluster", "redis_list", func(ctx context.Context, c *ownerCall) ([]string, error) {
		cli, _, err := c.r.redisClientEng(ctx)
		if err != nil {
			return nil, err
		}
		return clusterIDs(cli.ListClusters(ctx, url.Values{}))
	})
	k.card = func(ctx context.Context, c *ownerCall, id string) (map[string]any, error) {
		eng, err := c.engine(ctx)
		if err != nil {
			return nil, err
		}
		cli, err := redisClientForEngine(ctx, eng)
		if err != nil {
			return nil, err
		}
		return cli.GetCluster(ctx, id)
	}
	return k
}

func dnsZoneOwnerKind() *ownerKind {
	k := inProjectList("DNS zone", "dns_zones", dnsZoneIDs)
	k.card = func(ctx context.Context, c *ownerCall, id string) (map[string]any, error) {
		eng, err := c.engine(ctx)
		if err != nil {
			return nil, err
		}
		cli, err := dnsClientForEngine(ctx, eng)
		if err != nil {
			return nil, err
		}
		var forbidden error
		for _, vis := range []string{"public", "private"} {
			m, err := cli.GetZone(ctx, vis, id)
			if err == nil {
				return m, nil
			}
			if apiStatus(err) == http.StatusForbidden {
				if forbidden == nil {
					forbidden = err
				}
				continue
			}
			if !notThere(err) {
				return nil, err
			}
		}
		if forbidden != nil {
			return nil, forbidden
		}
		return nil, clierrors.New(clierrors.CodeNotFound,
			i18n.Tf("DNS zone %s is in neither the public nor the private API", "DNS-зоны %s нет ни в публичном, ни в приватном API", quoteCloud(id)),
			i18n.T("See dns_zones for the zone ids.", "ID зон — в выводе dns_zones."))
	}
	return k
}

var (
	kindVM = vmOwnerKind()
	// A backup's card names its project (project_id): the preview of its
	// change names the project of a backup of another one, and evo doctor
	// reads a cut delete by id (FB19I-20).
	kindBackup = byProjectField("backup", "backup_list", func(ctx context.Context, c *ownerCall, id string) (map[string]any, error) {
		eng, err := c.engine(ctx)
		if err != nil {
			return nil, err
		}
		api, err := backupAPI(eng)
		if err != nil {
			return nil, err
		}
		return api.GetBackup(ctx, id)
	})
	kindDisk = diskOwnerKind()
	kindFIP  = inProjectList("floating IP", "list_floating_ips", computeList(func(ctx context.Context, eng *engine.Engine) ([]string, error) {
		fips, err := eng.Cloud.ListFloatingIPs(ctx, eng.Config.ProjectID)
		if err != nil {
			return nil, err
		}
		wantProject := projectscope.Canonical(eng.Config.ProjectID)
		conflicting := map[string]bool{}
		candidates := make([]string, 0, len(fips))
		for _, f := range fips {
			if f == nil || strings.TrimSpace(f.ID) == "" {
				continue
			}
			if p := strings.TrimSpace(f.ProjectID); p != "" && wantProject != "" && projectscope.Canonical(p) != wantProject {
				conflicting[projectscope.Canonical(f.ID)] = true
				continue
			}
			candidates = append(candidates, f.ID)
		}
		ids := make([]string, 0, len(candidates))
		for _, id := range candidates {
			if !conflicting[projectscope.Canonical(id)] {
				ids = append(ids, id)
			}
		}
		return ids, nil
	}))
	kindNAT = inProjectList("SNAT gateway", "snat_list", computeList(func(ctx context.Context, eng *engine.Engine) ([]string, error) {
		gws, err := eng.Cloud.ListNATGateways(ctx, eng.Config.ProjectID)
		return mapIDs(gws), err
	}))
	kindSG = inProjectList("security group", "list_security_groups", computeList(func(ctx context.Context, eng *engine.Engine) ([]string, error) {
		sgs, err := eng.Cloud.ListSecurityGroups(ctx, eng.Config.ProjectID)
		ids := make([]string, 0, len(sgs))
		for _, sg := range sgs {
			ids = append(ids, sg.ID)
		}
		return ids, err
	}))
	kindSubnet = inProjectList("subnet", "list_subnets", computeList(func(ctx context.Context, eng *engine.Engine) ([]string, error) {
		subs, err := eng.Cloud.ListSubnets(ctx, eng.Config.ProjectID)
		ids := make([]string, 0, len(subs))
		for _, sn := range subs {
			ids = append(ids, sn.ID)
		}
		return ids, err
	}))

	// Kafka and Redis answer a cluster without its project
	// (openapi-kafka.yaml, openapi-redis.yaml): the list of the project.
	kindKafka = kafkaOwnerKind()
	kindRedis = redisOwnerKind()

	// A DNS zone: the project's public and private zones, as
	// dnsZoneVisibility looks a zone up.
	kindDNSZone = dnsZoneOwnerKind()
	// A DNS record names its zone (publicZoneId, privateZoneId in
	// dns/openapi.yaml), not its project: the zone must be the project's.
	// The refusal names the record, not the zone of another project.
	kindDNSRecord = &ownerKind{what: "DNS record", listTool: "dns_records",
		card: func(ctx context.Context, c *ownerCall, id string) (map[string]any, error) {
			eng, err := c.engine(ctx)
			if err != nil {
				return nil, err
			}
			cli, err := dnsClientForEngine(ctx, eng)
			if err != nil {
				return nil, err
			}
			var forbidden error
			for _, vis := range []string{"public", "private"} {
				m, err := dnsGetRecord(ctx, cli, vis, id)
				if err == nil {
					return m, nil
				}
				if apiStatus(err) == http.StatusForbidden {
					if forbidden == nil {
						forbidden = err
					}
					continue
				}
				if !notThere(err) {
					return nil, err
				}
			}
			if forbidden != nil {
				return nil, forbidden
			}
			return nil, clierrors.New(clierrors.CodeNotFound,
				i18n.Tf("DNS record %s is found in neither the public nor the private API", "DNS-запись %s не найдена ни в публичном, ни в приватном API", quoteCloud(id)),
				dnsRecordListHint(ctx))
		},
		check: func(ctx context.Context, c *ownerCall, k *ownerKind, id string) error {
			// Visibility and parent discovery can share their GET here.
			// The admitted get or delete must then read the current record.
			ctx = context.WithValue(ctx, callRecordsKey{}, &callRecords{})
			zone, vis, setup, err := dnsRecordZone(ctx, c, id)
			if err != nil {
				if setup {
					return err
				}
				return gone(k, id, err)
			}
			if zone == "" {
				return c.admit(k, id, "")
			}
			zones, err := dnsZoneIDsFor(ctx, c, vis)
			if err != nil {
				return err
			}
			if !slices.Contains(zones, zone) {
				return notInProject(k, id)
			}
			c.dnsZone = zone
			c.verified, err = c.project(ctx)
			return err
		},
		project: func(ctx context.Context, c *ownerCall, id string) (string, error) {
			zone, vis, _, err := dnsRecordZone(ctx, c, id)
			if err != nil || zone == "" {
				return "", err
			}
			zones, err := dnsZoneIDsFor(ctx, c, vis)
			if err != nil || !slices.Contains(zones, zone) {
				return "", err
			}
			return c.project(ctx)
		}}

	kindPG = byProjectField("PostgreSQL cluster", "pg_list", func(ctx context.Context, c *ownerCall, id string) (map[string]any, error) {
		cli, err := c.r.pgClient(ctx)
		if err != nil {
			return nil, err
		}
		return cli.GetCluster(ctx, id)
	})
	kindNLB = byProjectField("load balancer", "lb_list", func(ctx context.Context, c *ownerCall, id string) (map[string]any, error) {
		cli, err := c.r.nlbClient(ctx)
		if err != nil {
			return nil, err
		}
		return cli.GetNLB(ctx, id)
	})
	kindTG = byProjectField("target group", "tg_list", func(ctx context.Context, c *ownerCall, id string) (map[string]any, error) {
		cli, err := c.r.nlbClient(ctx)
		if err != nil {
			return nil, err
		}
		return cli.GetTargetGroup(ctx, id)
	})
	kindVPC = byProjectField("VPC", "vpc_list", func(ctx context.Context, c *ownerCall, id string) (map[string]any, error) {
		cli, err := c.r.vpcClient(ctx)
		if err != nil {
			return nil, err
		}
		return cli.GetVPC(ctx, id)
	})
	kindK8s = byProjectField("Kubernetes cluster", "k8s_list", func(ctx context.Context, c *ownerCall, id string) (map[string]any, error) {
		cli, _, _, err := c.r.k8sClient(ctx)
		if err != nil {
			return nil, err
		}
		return cli.GetCluster(ctx, id)
	})
	// A node pool names its cluster, not a project: it is of the project
	// of the cluster. A pool that names no cluster, or whose cluster is
	// not read, is refused — never passed unchecked.
	kindK8sNodePool = &ownerKind{what: "node pool", listTool: "k8s_nodepools", project: nodePoolProject,
		// The pool by id: evo doctor checks a cut k8s_nodepool_delete with
		// it (FB19I-20).
		card: func(ctx context.Context, c *ownerCall, id string) (map[string]any, error) {
			cli, _, _, err := c.r.k8sClient(ctx)
			if err != nil {
				return nil, err
			}
			return cli.GetNodePool(ctx, id)
		},
		check: func(ctx context.Context, c *ownerCall, k *ownerKind, id string) error {
			p, err := nodePoolProject(ctx, c, id)
			if err != nil {
				return gone(k, id, err)
			}
			return c.admit(k, id, p)
		}}
	kindCert = byProjectField("certificate", "cert_list", func(ctx context.Context, c *ownerCall, id string) (map[string]any, error) {
		cli, err := c.r.certClient(ctx)
		if err != nil {
			return nil, err
		}
		return cli.Get(ctx, id)
	})

	// An image by UUID: a public or Marketplace image is everyone's; another
	// names its project (project_id); one that says neither must be in the
	// catalogue as the call's project sees it. A name is resolved within
	// that catalogue and the project's own images, where another project's
	// image is not.
	kindImage = &ownerKind{what: "image", listTool: "image_list", project: imageProject, check: func(ctx context.Context, c *ownerCall, k *ownerKind, ref string) error {
		if !images.IsUUID(strings.TrimSpace(ref)) {
			return nil
		}
		eng, err := c.engine(ctx)
		if err != nil {
			return err
		}
		id := strings.TrimSpace(ref)
		d, err := eng.Cloud.GetImage(ctx, id)
		if err != nil {
			return gone(k, id, err)
		}
		switch {
		case d.Public || d.Type == provision.ImageTypePublic || d.Type == provision.ImageTypeMarketplace:
			return nil
		case d.ProjectID != "":
			return c.admit(k, id, d.ProjectID)
		}
		list, err := provision.ProjectImagesForSelection(ctx, eng.Cloud, eng.Config.ProjectID)
		if err != nil {
			if images.MaskedImageList(err) {
				return notInProject(k, id)
			}
			return err
		}
		for _, img := range list {
			if img.ID == id {
				c.verified = eng.Config.ProjectID
				return nil
			}
		}
		return notInProject(k, id)
	}}

	// An operation names no project, and once its resource is deleted
	// nothing does: a bound registry polls only the operations it started
	// (a mutating call in an allowed project), or a stack job of the
	// server's project did (crankJob).
	kindOperation = &ownerKind{what: "operation", check: func(ctx context.Context, c *ownerCall, _ *ownerKind, id string) error {
		id = strings.TrimSpace(id)
		owner, known := c.r.ops.lookup(c.group, id)
		incomplete := known && !owner.conflict && owner.project == ""
		if (!known || incomplete) && (c.group == "dns" || c.group == "vpc" || c.group == "cert") {
			if saved, ok := c.r.savedNetworkOperation(ctx, c.group, id); ok {
				owner, known, incomplete = saved, true, false
			}
		}
		if (!known || incomplete) && c.group == "k8s" {
			if saved, ok := c.r.savedK8sUpgradeOperation(ctx, id); ok {
				owner, known, incomplete = saved, true, false
			} else if incomplete && c.r.hasK8sUpgradeOperationReceipt(id) {
				known = false
			}
		}
		if known && !owner.conflict && owner.project == "" {
			return nil
		}
		if known && !owner.conflict && c.r.admitRecordProject(owner.project) {
			eng, err := c.r.pinnedEngineFor(withCallProject(ctx, owner.project))
			if err == nil && owner.matchesContext(ctx, eng, c.group == "k8s") {
				c.primary = owner.project
				if c.group == "k8s" && owner.resourceID != "" {
					c.admittedOp = &admittedK8sOperation{
						project:            owner.project,
						resourceID:         owner.resourceID,
						tool:               owner.tool,
						attemptStartedAt:   owner.attemptStartedAt,
						operationCreatedAt: owner.operationCreatedAt,
						rotatedKey:         owner.rotatedKey || (owner.fingerprint != "" && makerFingerprint(eng) != owner.fingerprint),
					}
				}
				return nil
			}
		}
		return clierrors.New(clierrors.CodeConfigInvalid,
			i18n.Tf("operation %s was not started by this server: with --allow-project an operation is read only when this server started it",
				"операцию %s запустил не этот сервер: с --allow-project операция читается, только если её запустил он", id),
			i18n.T("Read the resource itself (its *_get or *_list tool), or poll the operation where it was started.",
				"Прочитайте сам ресурс (инструмент *_get или *_list) или опрашивайте операцию там, где её запустили."))
	}}
)

// checkConfiguredImage enforces kindImage ownership on a UUID image from
// configuration (.evo.yaml / CLOUDRU_IMAGE_ID) when the registry is bound to
// --allow-project and the call did not supply an explicit image argument.
// Foreign private image UUIDs are cut off with a neutral NOT_FOUND before
// BootImage or Resolve runs.
func (r *Registry) checkConfiguredImage(ctx context.Context, eng *engine.Engine, args map[string]any) error {
	if !r.projectBound || eng == nil {
		return nil
	}
	if strings.TrimSpace(stringArg(args, "image")) != "" || strings.TrimSpace(stringArg(args, "image_id")) != "" {
		return nil
	}
	ref := strings.TrimSpace(eng.ImageRef())
	if !images.IsUUID(ref) {
		return nil
	}
	if eng.Auth != nil && eng.Cloud != nil {
		tok, err := eng.Auth.Token(ctx)
		if err != nil {
			return err
		}
		eng.Cloud.SetToken(tok.Value)
	}
	return kindImage.check(ctx, &ownerCall{r: r, args: args, eng: eng}, kindImage, ref)
}

// imageProject is the project of image ref (kindImage.project): the one
// its card names, else the call's when the call's project lists it. A
// name is resolved within the call's project; a public or Marketplace
// image is no project's.
func imageProject(ctx context.Context, c *ownerCall, ref string) (string, error) {
	id := strings.TrimSpace(ref)
	if !images.IsUUID(id) {
		return c.project(ctx)
	}
	eng, err := c.engine(ctx)
	if err != nil {
		return "", err
	}
	d, err := eng.Cloud.GetImage(ctx, id)
	if err != nil {
		return "", err
	}
	if d.Public || d.Type == provision.ImageTypePublic || d.Type == provision.ImageTypeMarketplace {
		return "", nil
	}
	if d.ProjectID != "" {
		return d.ProjectID, nil
	}
	list, err := provision.ProjectImagesForSelection(ctx, eng.Cloud, eng.Config.ProjectID)
	if err != nil {
		if images.MaskedImageList(err) {
			return "", nil
		}
		return "", err
	}
	for _, img := range list {
		if img.ID == id {
			return eng.Config.ProjectID, nil
		}
	}
	return "", nil
}

// dnsRecordZone returns the zone and visibility of the record read by ID.
// setup marks an error building the client.
func dnsRecordZone(ctx context.Context, c *ownerCall, id string) (zone, visibility string, setup bool, _ error) {
	cli, err := c.r.dnsClient(ctx)
	if err != nil {
		return "", "", true, err
	}
	vis, err := dnsRecordVisibility(ctx, cli, c.args, id)
	if err != nil {
		return "", "", false, err
	}
	m, err := dnsGetRecord(ctx, cli, vis, id)
	if err != nil {
		return "", "", false, err
	}
	return firstNonEmptyStr(stringArg(m, vis+"ZoneId"), stringArg(m, vis+"_zone_id")), vis, false, nil
}

// nodePoolProject is the project of a node pool: of its cluster (the pool
// names the cluster, the cluster the project). "" for a pool that names no
// cluster; an error when the pool or its cluster is not read. The one read
// the check of --allow-project and the preview's project stand on.
func nodePoolProject(ctx context.Context, c *ownerCall, id string) (string, error) {
	cli, _, _, err := c.r.k8sClient(ctx)
	if err != nil {
		return "", err
	}
	np, err := cli.GetNodePool(ctx, id)
	if err != nil {
		return "", err
	}
	cluster, _ := np["clusterId"].(string)
	if cluster == "" {
		return "", nil
	}
	m, err := cli.GetCluster(ctx, cluster)
	if err != nil {
		return "", err
	}
	return projectField(m), nil
}

// dnsZoneIDs are the project's public and private DNS zones, as
// dnsZoneVisibility looks a zone up.
func dnsZoneIDs(ctx context.Context, c *ownerCall) ([]string, error) {
	return dnsZoneIDsFor(ctx, c, "public", "private")
}

func dnsZoneIDsFor(ctx context.Context, c *ownerCall, visibilities ...string) ([]string, error) {
	cli, err := c.r.dnsClient(ctx)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, vis := range visibilities {
		zones, err := cli.ListZones(ctx, vis)
		if err != nil {
			return nil, err
		}
		for _, z := range zones {
			id := stringArg(z, "id")
			if strings.TrimSpace(id) == "" {
				return nil, pager.Incomplete(i18n.T("a DNS zone has no ID to check", "у зоны DNS нет ID для проверки"))
			}
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// operationSet is the operations a bound registry started, by group.
type operationSet struct {
	mu  sync.Mutex
	ids map[string]operationOwner
}

type operationOwner struct {
	project, fingerprint, saID string
	resourceID, tool           string
	receiptID, targetVersion   string
	verifiedTarget             bool
	attemptStartedAt           time.Time
	operationCreatedAt         string
	rotatedKey                 bool
	conflict                   bool
}

func (o operationOwner) matchesContext(ctx context.Context, eng *engine.Engine, resolveIAM bool) bool {
	if eng == nil || o.project == "" || projectscope.Canonical(eng.Config.ProjectID) != o.project {
		return false
	}
	cur := pinnedMaker(ctx, eng)
	if resolveIAM && o.saID != "" {
		if _, err := resolveIAMSubjectChecked(ctx, eng); stderrors.Is(err, errProfileSubjectMismatch) {
			return false
		}
		cur, _ = effectiveMaker(ctx, eng)
	}
	if o.saID != "" && cur != nil && cur.ServiceAccountID != "" {
		return sameServiceAccountID(o.saID, cur.ServiceAccountID)
	}
	return o.fingerprint != "" && makerFingerprint(eng) == o.fingerprint
}

func (o operationOwner) samePrincipal(other operationOwner) bool {
	if o.project != other.project {
		return false
	}
	if o.resourceID != "" && other.resourceID != "" && o.resourceID != other.resourceID {
		return false
	}
	if o.tool != "" && other.tool != "" && o.tool != other.tool {
		return false
	}
	if o.saID != "" && other.saID != "" {
		return sameServiceAccountID(o.saID, other.saID)
	}
	return o.fingerprint != "" && o.fingerprint == other.fingerprint
}

func (o *operationSet) remember(group, id string) {
	o.rememberOwner(group, id, operationOwner{})
}

func (o *operationSet) rememberOwner(group, id string, owner operationOwner) {
	id = strings.TrimSpace(id)
	if id == "" {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.ids == nil {
		o.ids = map[string]operationOwner{}
	}
	key := group + "/" + id
	previous := o.ids[key]
	if previous.conflict || previous.project != "" && owner.project == "" {
		return
	}
	if previous.project != "" && !previous.samePrincipal(owner) {
		owner.conflict = true
	}
	if !owner.conflict && previous.saID != "" && owner.saID == "" {
		owner.saID = previous.saID
	}
	if !owner.conflict && previous.resourceID != "" && owner.resourceID == "" {
		owner.resourceID = previous.resourceID
	}
	if !owner.conflict && previous.tool != "" && owner.tool == "" {
		owner.tool = previous.tool
	}
	if !owner.conflict && !previous.attemptStartedAt.IsZero() && owner.attemptStartedAt.IsZero() {
		owner.attemptStartedAt = previous.attemptStartedAt
	}
	if !owner.conflict && previous.operationCreatedAt != "" && owner.operationCreatedAt == "" {
		owner.operationCreatedAt = previous.operationCreatedAt
	}
	if !owner.conflict && previous.verifiedTarget {
		if !owner.verifiedTarget {
			owner.receiptID = previous.receiptID
			owner.targetVersion = previous.targetVersion
			owner.verifiedTarget = true
		} else if previous.receiptID != owner.receiptID || previous.targetVersion != owner.targetVersion {
			owner.conflict = true
		}
	}
	o.ids[key] = owner
}

func (o *operationSet) lookup(group, id string) (operationOwner, bool) {
	id = strings.TrimSpace(id)
	o.mu.Lock()
	defer o.mu.Unlock()
	owner, ok := o.ids[group+"/"+id]
	return owner, ok
}

// A replay reports an earlier operation. Merely returning its diagnostic
// ID must not establish ownership for a later poll.
func startedOperationID(text string) string {
	var m map[string]any
	if json.Unmarshal([]byte(text), &m) != nil || m["repeat_of"] != nil || m["already_deleting"] == true || m["status"] == "waiting" {
		return ""
	}
	return operationIDFromAnswer(m)
}

// answerOperationID is the operation a tool's answer names: operation_id,
// or the id of operation (cert_issue_le, cert_renew).
func answerOperationID(text string) string {
	var m map[string]any
	if json.Unmarshal([]byte(text), &m) != nil {
		return ""
	}
	return operationIDFromAnswer(m)
}

func operationIDFromAnswer(m map[string]any) string {
	if id, ok := validCloudID(stringArg(m, "operation_id")); ok {
		return id
	}
	op, _ := m["operation"].(map[string]any)
	if id, ok := validCloudID(stringArg(op, "id")); ok {
		return id
	}
	return ""
}
