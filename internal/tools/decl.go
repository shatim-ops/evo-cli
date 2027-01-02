// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"iter"
	"slices"

	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
)

// Decl is the declaration of a tool: what the registry, the server and the
// invariants need to know of it besides its name, description and schema.
// Every rule of a tool is read from it, not from a list keyed by the tool's
// name (modules of other domains, step 0: docs/internal/briefs/modules.md,
// §5). The tools of evo declare it in decls; New sets Tool.Decl.
type Decl struct {
	// Change describes a write whose blind repetition can change state again.
	// A create defaults to the list declared on Created.
	Change changeRule
	// StrictVMRef rejects ambiguous VM names and reports VM_NOT_FOUND.
	StrictVMRef bool
	// StrictPatchArgs requires explicit clears. Older tools keep their
	// existing treatment of null and empty arguments.
	StrictPatchArgs bool
	// BindCreatePreview pins the resolved placement, settings and price in a consent session.
	BindCreatePreview     bool
	BindTransitionPreview bool
	Concurrency           Concurrency
	// Admission selects the source of the project before resolving resources.
	Admission projectAdmission
	PlanArg   string
	// RememberPendingOp retains ownership after a cancelled delete wait.
	RememberPendingOp bool

	// External marks a module whose provider is outside evo. Neither a
	// built-in name prefix nor a declaration of read-only behavior grants
	// it access to cloud completions or to the HTTP transport.
	External bool
	// Embedded marks a module compiled into the binary and served by default over stdio.
	Embedded bool
	// Op is an instance-local copy of a verified external declaration.
	Op *ExternalOp
	// Group help comes from the same signed declaration as the descriptions.
	GroupHelpRU, GroupHelpEN string
	// Group is the tool's group when its name does not start with the
	// group (groupPrefixes assign the rest).
	Group string
	// Project: the tool calls a project-scoped API on every call: a list
	// or a create of the project (project_id in the query or the body, or
	// the project in the path: monitoring, audit), or resources addressed
	// by name or path inside the project (Container Apps, Secret Manager),
	// and the mk8s catalogues (projectId is required there). Without a
	// project it answers CONFIG_INVALID before any request (release audit,
	// R-06): the API said 422 "query.project_id: Field required", and that
	// was API_ERROR, exit 5. Tools addressing a resource by its id,
	// catalogues (zones, flavors, images, Marketplace, disk types), org_*,
	// billing_*, Object Storage and the local state work without one; a
	// name a tool resolves through a compute list hits the same check
	// there (provision). The check is engineFor's: the builders of the
	// handlers' engines and clients use it (requireProject).
	Project bool
	// RequiredOneOf are argument sets one argument of each the call must
	// have, which "required" cannot say: each set is the arguments one of
	// which the call must have (vm_get: vm_id or name). The handler
	// answers USAGE without one.
	//
	// The input schema does not carry this as a top-level anyOf (QA 20.10,
	// QA-4): the Anthropic API refuses a tool whose input_schema has
	// anyOf, oneOf or allOf at the top level (400 «input_schema does not
	// support oneOf, allOf, or anyOf at the top level»), and an MCP client
	// hands it the schema as it is — one such tool fails every request of
	// the session. The property descriptions say it instead; RequiredOneOf
	// carries it to docs/tools.md and the empty-arguments test.
	RequiredOneOf [][]string
	// TrimSelectors are selector arguments whose surrounding whitespace the
	// handler trims (for example via oneOfArgs) and whose intent names,
	// canonical arguments, and repeat checks normalize the same way.
	TrimSelectors []string
	// ExclusiveArgs are optional mutually exclusive string argument sets
	// (outside RequiredOneOf) where passing two non-empty strings is refused
	// as "not both" even when one is whitespace-only.
	ExclusiveArgs [][]string
	// ArgAliases are argument pairs in RequiredOneOf that alias the same
	// identifier (such as id and cluster_id) rather than mutually exclusive
	// alternatives: whitespace-only values are refused as empty first.
	ArgAliases [][]string
	// ExclusiveFlags are boolean flags of which at most one can be true.
	ExclusiveFlags []string
	// AlwaysListed: a server lists and serves the tool whatever its
	// --toolsets, for this reason.
	AlwaysListed string

	// Sensitive: the tool reveals a secret in plaintext (a decrypted
	// secret value, a private key). It takes confirmed, so the agent asks
	// the person first, but it changes nothing, so the rule "a tool is
	// mutating when it takes confirmed" does not apply: it is not Mutating
	// (no destructiveHint, no mutating label in the CLI). It is not marked
	// readOnlyHint either: a client may auto-approve read-only tools, and
	// the plaintext would then land in the agent's context (and its logs)
	// without the person seeing the call (security audit 19.10, SEC-4).
	Sensitive bool
	// SideEffects: the tool changes nothing the call asks to change, so it
	// takes no confirmed and is not Mutating, but it is not a read either
	// (A9, REL12-4): stack_status advances the stack it shows — its next
	// steps create resources. It is not marked readOnlyHint: a client that approves reads
	// by itself would run it unseen. The value is what the effect is: the
	// group card says it (cardDoes), and 'tools list/describe' mark the
	// tool side_effects — one decision point for MCP, the card and the
	// catalog (external review 11.11).
	SideEffects string
	// Destructive: a mutating tool, besides *_delete, that may delete or
	// overwrite data: it gets destructiveHint in MCP, so a client asks the
	// person every time. kubectl, apply and helm run whatever they are
	// given (delete, uninstall); s3_put overwrites an existing key;
	// k8s_add_addon with resolve_mode OVERWRITE replaces objects already in
	// the cluster.
	Destructive bool
	// Irreversible: a destructive mutating tool that changes a resource
	// irreversibly without deleting it (such as Kubernetes upgrades): it keeps
	// destructiveHint in MCP while catalogues label it as an irreversible
	// change rather than deletion.
	Irreversible bool
	// PartialConsent: the tool takes confirmed but needs it only for the
	// calls this rule of its handler's gate says: k8s_kubectl for a command
	// that is not a read (kubectlNeedsConsent), k8s_helm for install,
	// upgrade and uninstall (helmNeedsConsent). Every call of any other
	// tool that takes confirmed needs it.
	PartialConsent func(args map[string]any) bool
	// ValidateArgs optionally checks tool-specific argument syntax inside
	// checkArgs before project-ownership reads, locks or handlers run.
	ValidateArgs func(args map[string]any) error
	// NetworkCreate uses the network visibility window and scope checks
	// when reconciling an interrupted create.
	NetworkCreate bool

	// RetryReview optionally intercepts a call before execution to inspect
	// tool-owned receipts after an ambiguous or interrupted write and gate
	// retries on a fresh preview + one-use retry_confirmation.
	RetryReview func(ctx context.Context, r *Registry, t Tool, args map[string]any, token string, confirmed bool, preview Handler) string
	// ReserveTarget optionally acquires a per-target lock before retry
	// review and execution, returning a derived context and an idempotent
	// release function deferred by the gate.
	ReserveTarget func(ctx context.Context, r *Registry, t Tool, args map[string]any) (context.Context, func(), error)
	// ResolveIntentName resolves a non-empty name before retry review and
	// intent recording. A confirmed call may require the ID from the preview.
	ResolveIntentName func(r *Registry, ctx context.Context, args map[string]any, confirmed bool) (map[string]any, error)
	// IsolateNestedRecords keeps a nested step from updating the outer
	// job's receipt when the step runs without its own intent.
	IsolateNestedRecords bool
	// IntentZoneFromRegion uses the answer's non-empty region as the
	// receipt's zone only when the answer identifies the resource.
	IntentZoneFromRegion bool
	// PendingOutcome supplies localized text for an unresolved call.
	// A held operation or a different key takes precedence over followUp.
	PendingOutcome func() (outcome, followUp string)
	// IntentListTool names the list or status tool for pending records
	// when Created.list does not already name it.
	IntentListTool string
	// IntentScope optionally extracts extra scope identity attributes (such as
	// visibility and linked VPC ID) from call arguments when opening an intent.
	IntentScope func(args map[string]any) (visibility, linkedVPCID string)
	// MatchListedRow optionally checks whether a listed resource row belongs to
	// the open intent's scope. Returning valid=false fails closed on name-only
	// settlement so ambiguous or malformed scope metadata keeps the receipt open.
	MatchListedRow func(in intent.Intent, row map[string]any) (matches, valid bool)
	// MatchDeletedScope optionally verifies that a deleted resource's scope
	// metadata (visibility and linked VPC IDs) matches an open create intent
	// before name-only delete settlement may close it.
	MatchDeletedScope func(in intent.Intent, deletedVisibility string, deletedVPCIDs []string) bool
	// SettleRequiresProvenOwner requires a proven non-empty project and
	// positive owner identity (SameMaker) before settling earlier receipts of
	// this tool, leaving legacy records without proof for manual review.
	SettleRequiresProvenOwner bool
	// DurableTeardown marks teardown tools (such as stack_destroy) that manage
	// durable settlement of earlier receipts themselves after flushing state,
	// so failed no-mutation retries discard their temporary receipt without
	// overwriting an earlier terminal outcome and non-durable SettleRecords is
	// skipped.
	DurableTeardown bool

	// Created: the tool is a create, and this is what names what it makes
	// (created.go).
	Created created
	// RepeatCard keeps a completed create by ID and checks its card on repeat.
	RepeatCard *ownerKind
	// CreateName: the create names what it makes by these arguments, by
	// this rule (create_names.go, D30).
	CreateName createName
	// Nameless: the create makes a resource whose name the call does not
	// give, and why.
	Nameless string
	// Delete: the tool deletes a resource, this one
	// (TestAlreadyDeleted_EveryDeleteDeclared keeps the declarations
	// closed). stack_destroy deletes the resources of a job through these
	// tools and takes their already_deleted as gone; the job itself is
	// never deleted (it is marked destroyed), so a job that is not there is
	// a wrong id.
	Delete deleteTarget
	// Place are the arguments that name where the resource lives inside
	// the project: its subnet, VPC, security group, the type of its disk,
	// or the VM a disk is created in and attached to.
	// An empty value is refused USAGE before the call, as a scope argument
	// is (D100, scopeArgs): it was read as «not given», and the resource
	// was made in the default place (owner's decision of #1597, (а)).
	// TestPlaceArgs_EmptyRefusedAndDeclared keeps the list closed.
	Place []string
	// Source are the arguments that name whom a rule of a security group
	// lets in: a network (cidr) or another group (remote_group). An empty
	// value is refused USAGE before the call, as a place is: it was read
	// as «not given», and the rule opened the port to 0.0.0.0/0 («Риск»,
	// 408; owner's decision of #2560). TestSourceArgs_EmptyRefusedAndDeclared
	// keeps the list closed.
	Source []string
	// Choice are the arguments that pick a resource shape or encryption key:
	// flavor, specification_id, kms_key_id. An empty or blank value is refused
	// USAGE before preview, instead of falling back to the default (D100,
	// #2571). TestChoiceArgs_EmptyRefusedAndDeclared keeps the list closed.
	Choice []string
	// IDArgs are the arguments of the tool that name a resource by id
	// (TestProjectBound_IDArgsDeclared keeps the declarations closed: a new
	// tool with such an argument fails it until the argument is declared).
	IDArgs []idArg
	// RefArgs are the reference arguments a name may stand in for (D57):
	// the registry swaps the name for its id before the handler, so the
	// checks, the preview and the question see the id, and a name the
	// project lacks is refused before them.
	RefArgs []nameRef

	// Untrusted is what of the tool's answer evo did not write: the one
	// declaration of the rule «text from the cloud is untrusted». The note
	// in the description and the marker in the answer are both made from
	// it (release plan 1.7, «Недоверенный вывод без маркера»: two lists had
	// drifted apart).
	Untrusted untrustedAnswer
	// EchoedArgs are the optional arguments a create sends as the call
	// gives them and its preview names as they are (CLAUDE.md §6, axis 4:
	// the preview names everything evo sends; release plan 1.6, «Превью
	// называет заданные необязательные аргументы»). One point for them
	// all, as namedProject is for the project, not a line in each handler.
	// A secret never goes here: the preview shows the value as the call
	// gives it, or its summary.
	EchoedArgs []echoedArg
	// Completes are the arguments of the tool whose name means a different
	// list in each product (version_id: kafka_versions in Kafka,
	// redis_versions in Redis), or that name a list valueRefs has under
	// another name (nodes_subnet_id: the subnets): Tab completes them from
	// this list, never from the one valueRefs has for the name.
	Completes map[string]completion
	// NoCompletion are the arguments Tab does not complete — either named as
	// in valueRefs that name something else in the tool, or references with
	// no single parentless list — each with why.
	NoCompletion map[string]string

	// CLI: the command of the tool (cliSpecs, cli_spec.go) and RU: its
	// Russian description and the Russian descriptions of its arguments
	// (toolsRU, descriptions_ru.go). Their texts stay in their files — the
	// sessions that write the texts of a group edit them — and the
	// declaration carries them (declareTexts): the registry and every
	// reader take them from the declaration, not from the maps.
	CLI CLISpec
	RU  toolRU
}

// ProjectScopedIDs reports whether the tool scopes its resource lookup to the
// profile's project directly (Project is true and every declared ID argument
// relies on that project scope rather than an external owner lookup).
func (d Decl) ProjectScopedIDs() bool {
	if !d.Project || len(d.IDArgs) == 0 {
		return false
	}
	for _, a := range d.IDArgs {
		if a.kind != nil {
			return false
		}
	}
	return true
}

// BindsPreview requires approval of the resolved plan before execution.
func (d Decl) BindsPreview() bool { return d.BindCreatePreview || d.BindTransitionPreview }

// RequiresConfirmPreview excludes existing creates and disk_resize from
// the two-invocation requirement for unattended CLI updates.
func (d Decl) RequiresConfirmPreview() bool { return d.BindTransitionPreview }

// Derived fields must survive restoration of the original declaration in
// staticToolTemplates. Also apply them when binding instance declarations.
func (d Decl) withTransitionFields() Decl {
	if (d.RequiresConfirmPreview() || d.Concurrency != ConcurrencyNone) && !slices.Contains(d.Untrusted.fields, "diff") {
		d.Untrusted.fields = append(slices.Clone(d.Untrusted.fields), "diff")
	}
	return d
}

type Concurrency uint8

const (
	ConcurrencyNone Concurrency = iota
	ConcurrencyServerCAS
	ConcurrencySnapshotGuard
	ConcurrencyUnsafeReplacement
)

var decls map[string]Decl

// Some planners consult the registry at execution time. Build the table
// after package variables, then derive all indexes before the first call.
func init() {
	decls = builtinDecls()
	declareEmbedded(cliSpecs, toolsRU)
	declareTexts()
	for name, d := range decls {
		decls[name] = d.withTransitionFields()
	}
	everySendIsAChange = changeIndex(decls)
}

// declareTexts puts the command and the Russian description of each tool
// into its declaration. A tool with neither is not added.
func declareTexts() {
	for name, c := range cliSpecs {
		d := decls[name]
		// Consent fields are handled by the CLI, not generated flags.
		token := supportsPreviewToken(name)
		if (d.BindsPreview() || token) && c.Omit == nil {
			c.Omit = map[string]bool{}
		}
		if token {
			c.Omit["preview_token"] = true
		}
		if d.BindsPreview() && !d.RequiresConfirmPreview() {
			c.Omit["preview_id"] = true
			const why = "one-use consent token returned by confirmation_required, not a listable cloud resource"
			d.IDArgs = append(d.IDArgs, idArg{name: "preview_id", why: why})
			if d.NoCompletion == nil {
				d.NoCompletion = map[string]string{}
			}
			d.NoCompletion["preview_id"] = why
		}
		d.CLI = c
		decls[name] = d
	}
	for name, ru := range toolsRU {
		d := decls[name]
		d.RU = ru
		decls[name] = d
	}
}

// Built-in writes and their stored records can refer to another tool by
// name alone. Calls and cards use the declaration of their own instance.
func (r *Registry) declOf(name string) Decl {
	if i, ok := r.byName[name]; ok && i < len(r.tools) {
		return r.tools[i].Decl
	}
	return decls[name]
}

func groupOf(name string) string { return decls[name].group(name) }

func targetArgs(name string) []idArg { return decls[name].targetArgs() }

func cliCommand(name string) string { return (Tool{Name: name, Decl: decls[name]}).cliCommand() }

// commandOf is the command of tool, and whether it has one.
func commandOf(tool string) (CLISpec, bool) {
	c := decls[tool].CLI
	return c, c.Verb != "" || c.Group != ""
}

// deleteOf is what tool deletes, and whether it is a delete.
func deleteOf(tool string) (deleteTarget, bool) {
	d := decls[tool].Delete
	return d, d.arg != ""
}

// createdOf is the declaration of what tool creates, and whether it is a
// create.
func createdOf(tool string) (created, bool) {
	c := decls[tool].Created
	return c, c.declared()
}

// allCreated are the creates and what names what they make.
func allCreated() iter.Seq2[string, created] {
	return func(yield func(string, created) bool) {
		for name, d := range decls {
			if d.Created.declared() && !yield(name, d.Created) {
				return
			}
		}
	}
}

// createNameOf is the rule of the name of what tool makes, and whether it
// declares one.
func createNameOf(tool string) (createName, bool) {
	c := decls[tool].CreateName
	return c, len(c.args) > 0
}

// The DELETE may have answered before cancellation interrupted the poll.
func caDeletePendingOutcome() (outcome, followUp string) {
	return i18n.T("deletion has not been confirmed", "удаление не подтверждено"),
		i18n.T(" — check the app by name with ca_get (evo ca get in the CLI)",
			" — проверьте приложение по имени через ca_get (в CLI — evo ca get)")
}

const (
	vmListTool      = "vm_list"
	stackStatusTool = "stack_status"
)

// decls are the declarations of the tools of evo, in the order of
// registerTools. A tool with nothing to declare has no entry.
func builtinDecls() map[string]Decl {
	return map[string]Decl{
		// deploy: the output of docker compose up — its log over MCP, the last
		// lines of a failure (#558).
		"deploy": {Admission: projectDeployState, IntentZoneFromRegion: true, IntentListTool: vmListTool, Source: []string{"cidr"}, Choice: []string{"flavor"}, Group: "deploy", ExclusiveArgs: [][]string{{"image", "image_id"}}, Created: created{id: "vm_id", delete: "destroy"}, Nameless: "the VM is named by the project (.evo.yaml, the directory), checked by provision.ValidName", IDArgs: []idArg{{name: "image", kind: kindImage}, {name: "image_id", kind: kindImage}, {name: "project_id", why: whyProjectArg}}, Untrusted: untrustedAnswer{fields: []string{"log", "output", "ports_open_only_to_groups", "phase_state", "vm_ip", "vm_name", "floating_ip_name", "upload", "vm", "security_group", "subnet_id", "existing_id", "vm_state"}, workload: true}},
		"provision": {BindCreatePreview: true, Source: []string{"cidr"}, Place: []string{"subnet_id"}, Choice: []string{"flavor"}, Group: "vm", Project: true, ExclusiveArgs: [][]string{{"image", "image_id"}}, ReserveTarget: provisionReserve, RetryReview: provisionRetryReview, Created: created{id: "vm_id", list: vmListTool, field: "vms", delete: "destroy"}, CreateName: createName{args: []string{"name"}, rule: "provision.ValidName: the compute name pattern"}, IDArgs: []idArg{{name: "vm_id", why: whyContinued}, {name: "image", kind: kindImage}, {name: "image_id", kind: kindImage}, {name: "subnet_id", why: whyListed},
			{name: "project_id", why: whyProjectArg}}, RefArgs: []nameRef{{"subnet_id", refSubnet}},
			// The VM the cloud made: its address, the ssh command with it,
			// the names of its flavor and zone (#2477), plus floating_ip_id,
			// floating_ip and message (which interpolates cloud VM/FIP IDs and IP).
			Untrusted: untrustedAnswer{fields: []string{"vm_ip", "ssh", "flavor_name", "region_name", "floating_ip_id", "floating_ip", "message"}}},
		"status": {Group: "deploy", Untrusted: untrustedAnswer{fields: []string{"id", "vm_ip", "vm_name", "floating_ip_id", "zone_name", "flavor_name", "vm_flavor", "region", "ssh_user", "ssh_host_key_fingerprint",
			"security_group_id", "security_group_name", "opened_rules", "cloud_state", "cloud_error", "other_active_vm_ids"}}},
		"list": {Group: "deploy"},
		// Compute.
		// The names of the VM, its interfaces, groups, subnets and the rules
		// of the groups, as the cloud names them («Риск», conclusion 209, У5).
		"vm_get": {Group: "vm", RequiredOneOf: [][]string{{"vm_id", "name"}}, ExclusiveFlags: []string{"light", "diagnose"}, IDArgs: []idArg{{name: "vm_id", kind: kindVM, vmSelector: vmNameInProject, ids: vmReadRefs}}, Untrusted: untrustedAnswer{fields: []string{"id", "name", "state", "private_ip", "public_ip", "interfaces", "security_groups", "checks", "not_checked", "exposure", "image", "flavor_id", "flavor_name"}}},
		// Compute Tasks history: project-scoped read by exact VM UUID, including
		// after VM deletion. Task names and states come from the platform and are
		// marked untrusted with the standard warning note in the tool description.
		"vm_history": {Group: "vm", Project: true, IDArgs: []idArg{{name: "vm_id", why: whyInProject}}, Untrusted: untrustedAnswer{fields: []string{"tasks"}, workload: true}},
		// A read: no consent, on --read-only too. The name of the VM is the
		// cloud's, and where and note quote it (brief vm-console.md, §4, У3).
		"vm_console": {StrictVMRef: true, Group: "vm", RequiredOneOf: [][]string{{"vm_id", "name"}}, IDArgs: []idArg{{name: "vm_id", kind: kindVM, ids: vmReadRefs}}, Untrusted: untrustedAnswer{fields: []string{"name", "where", "note"}}},
		// The VM a power tool names in its preview and its answer, as the
		// cloud names it.
		"vm_start": {StrictVMRef: true, Change: changeRule{read: "vm_get", target: vmTarget("vm_start"), settledBy: vmSettled("vm_start")}, Group: "vm", RequiredOneOf: [][]string{{"vm_id", "name"}}, IDArgs: []idArg{{name: "vm_id", kind: kindVM, target: true}}, Untrusted: untrustedAnswer{fields: []string{"preview", "name", "state", "details"}}},
		// vm_stop deletes nothing on a disk, but it takes the service down and
		// may lose what the VM held in memory: a client asks the person every
		// time (D99, §4.3).
		"vm_stop": {StrictVMRef: true, Change: changeRule{read: "vm_get", target: vmTarget("vm_stop"), settledBy: vmSettled("vm_stop")}, Group: "vm", RequiredOneOf: [][]string{{"vm_id", "name"}}, Destructive: true, IDArgs: []idArg{{name: "vm_id", kind: kindVM, target: true}}, Untrusted: untrustedAnswer{fields: []string{"preview", "name", "state", "details"}}},
		// vm_reboot takes the service down for the time of the reboot (§5.2).
		"vm_reboot": {StrictVMRef: true, Change: changeRule{read: "vm_get", target: vmTarget("vm_reboot")}, Group: "vm", RequiredOneOf: [][]string{{"vm_id", "name"}}, Destructive: true, IDArgs: []idArg{{name: "vm_id", kind: kindVM, target: true}}, Untrusted: untrustedAnswer{fields: []string{"preview", "name", "state", "details"}}},
		// vm_resize of a running VM: whether the guest OS restarts in it the
		// probe does not see (Г-10), so the client asks the person every time
		// (§6.5, В3: unknown is taken as a restart).
		"vm_resize":            {StrictVMRef: true, Choice: []string{"flavor"}, Group: "vm", RequiredOneOf: [][]string{{"vm_id", "name"}}, Destructive: true, IDArgs: []idArg{{name: "vm_id", kind: kindVM, target: true}}, Untrusted: untrustedAnswer{fields: []string{"preview", "name", "state", "details"}}},
		"vm_list":              {Project: true, Untrusted: untrustedAnswer{fields: []string{"vms"}}},
		"logs":                 {Group: "deploy", Untrusted: untrustedAnswer{fields: []string{"log"}, workload: true}},
		"destroy":              {IntentListTool: vmListTool, IsolateNestedRecords: true, Group: "deploy", ExclusiveArgs: [][]string{{"vm_id", "name"}}, Destructive: true, Delete: deleteTarget{arg: "vm_id", what: "VM", whRU: "ВМ"}, IDArgs: []idArg{{name: "vm_id", why: whyListed}}, Untrusted: untrustedAnswer{fields: []string{"name", "vm_status", "target", "deleted_vm", "floating_ip", "floating_ip_id", "released_floating_ip", "released_floating_ip_id", "port_rules", "resources", "open_to_internet_left", "candidates", "lost_floating_ips_released", "lost_floating_ips_not_found", "lost_floating_ip_ids_unconfirmed", "security_group_rules", "provenance"}}},
		"list_zones":           {Group: "vm", Untrusted: untrustedAnswer{fields: []string{"zones"}}},
		"marketplace_list":     {Group: "image", Untrusted: untrustedAnswer{fields: []string{"items"}}},
		"list_images":          {Group: "image", Untrusted: untrustedAnswer{fields: []string{"images"}}},
		"image_list":           {Group: "image", Untrusted: untrustedAnswer{fields: []string{"images"}}},
		"image_create":         {BindCreatePreview: true, Project: true, Created: created{id: "image.id", lost: "image_id", list: "image_list", field: "images", delete: "image_delete"}, CreateName: createName{args: []string{"name"}, rule: "provision.ValidName: the compute name pattern"}, IDArgs: []idArg{{name: "disk_id", kind: kindDisk}}, EchoedArgs: []echoedArg{{name: "description"}, {name: "display_name"}, {name: "user_data_template", summary: templateSummary}}, Untrusted: untrustedAnswer{fields: []string{"image", "will_create"}}},
		"fip_attach":           {Group: "vpc", IDArgs: []idArg{{name: "fip", why: whyListed, party: partyFloatingIP}, {name: "vm", why: whyListed, party: partyVM}}},
		"image_get":            {RequiredOneOf: [][]string{{"image", "image_id"}}, IDArgs: []idArg{{name: "image", kind: kindImage}, {name: "image_id", kind: kindImage}}, Untrusted: untrustedAnswer{fields: []string{"image", "create", "fields", "fields_required", "zone_states", "zones_ready"}}},
		"image_delete":         {Delete: deleteTarget{arg: "image_id", what: "image", whRU: "образ", creatingUnseen: "no refusal seen live while the image is being created"}, IDArgs: []idArg{{name: "image_id", kind: kindImage, target: true}}, Untrusted: untrustedAnswer{fields: []string{"resource_status", "target", "message"}}},
		"deploy_plan":          {PlanArg: "base_plan_id", Source: []string{"cidr"}, Choice: []string{"flavor"}, Group: "deploy", Project: true, IDArgs: []idArg{{name: "image", kind: kindImage}, {name: "base_plan_id", why: whyLocal}}, NoCompletion: map[string]string{"base_plan_id": noCompletePlan}, Untrusted: untrustedAnswer{fields: []string{"vm"}}},
		"deploy_apply":         {PlanArg: "plan_id", IntentListTool: vmListTool, Group: "deploy", Created: created{id: "vm_id", delete: "destroy"}, Nameless: "the VM is named by the saved plan, checked by deploy_plan", IDArgs: []idArg{{name: "plan_id", why: whyLocal}, {name: "vm_id", why: whyContinued}}, NoCompletion: map[string]string{"plan_id": noCompletePlan}, Untrusted: untrustedAnswer{fields: []string{"vm_status", "public_ip", "floating_ip_id", "ssh", "note", "existing_id"}}},
		"list_flavors":         {Group: "vm", Untrusted: untrustedAnswer{fields: []string{"flavors"}}},
		"list_disk_types":      {Group: "disk", Untrusted: untrustedAnswer{fields: []string{"disk_types"}}},
		"list_subnets":         {Group: "vpc", Project: true, IDArgs: []idArg{{name: "vpc_id", why: whyFilter}}, Untrusted: untrustedAnswer{fields: []string{"subnets"}}},
		"subnet_create":        {ExclusiveArgs: [][]string{{"zone", "availability_zone_id"}}, Place: []string{"vpc_id"}, Group: "vpc", Project: true, Created: created{id: "subnet_id", list: "list_subnets", field: "subnets", delete: "subnet_delete"}, CreateName: createName{args: []string{"name"}, rule: "provision.ValidName: the compute name pattern"}, IDArgs: []idArg{{name: "vpc_id", kind: kindVPC}, {name: "availability_zone_id", why: whyCatalogue}}},
		"subnet_delete":        {ResolveIntentName: (*Registry).subnetDeleteArgs, Group: "vpc", RequiredOneOf: [][]string{{"subnet_id", "name"}}, Delete: deleteTarget{arg: "subnet_id", what: "subnet", whRU: "подсеть"}, IDArgs: []idArg{{name: "subnet_id", kind: kindSubnet, target: true}}, Untrusted: untrustedAnswer{fields: []string{"resource_status", "target", "message"}}},
		"list_security_groups": {Group: "vpc", Project: true, Untrusted: untrustedAnswer{fields: []string{"security_groups"}}},
		"list_floating_ips":    {Group: "vpc", Project: true, Untrusted: untrustedAnswer{fields: []string{"floating_ips"}}},
		"list_interfaces":      {Group: "vpc", Project: true, IDArgs: []idArg{{name: "vm", why: whyFilter}, {name: "subnet", why: whyFilter}, {name: "security_group", why: whyFilter}}, Completes: map[string]completion{"vm": {list: "vm_list", field: "id", byName: true}, "subnet": {list: "list_subnets", field: "id", byName: true}, "security_group": {list: "list_security_groups", field: "id", byName: true}}, Untrusted: untrustedAnswer{fields: []string{"interfaces"}, workload: true}},
		"interface_get":        {Group: "vpc", Project: true, IDArgs: []idArg{{name: "interface_id", why: whyListed, listTool: "list_interfaces"}}, Completes: map[string]completion{"interface_id": {list: "list_interfaces", field: "id"}}, Untrusted: untrustedAnswer{fields: []string{"id", "name", "description", "state", "type", "ip_address", "vm", "subnet", "floating_ip", "security_groups", "allowed_address_pairs", "created_time", "modified_time"}, workload: true}},
		// The names of the source groups of a port only groups let in, and
		// the name of the group of the call: the caller names it by its id,
		// the answer by the name the cloud has (A19-4, #2425).
		"open_ports":  {Source: []string{"cidr"}, Group: "deploy", IDArgs: []idArg{{name: "security_group", why: whyListed, party: partyGroup}}, Untrusted: untrustedAnswer{fields: []string{"security_group", "security_group_id", "target", "message", "created_rules", "open_only_to_groups", "next_args", "vms"}}},
		"close_ports": {Source: []string{"cidr"}, Group: "deploy", Delete: deleteTarget{arg: "ports", parent: "security_group", what: "port rule", whRU: "правило порта"}, IDArgs: []idArg{{name: "security_group", why: whyListed}}, Untrusted: untrustedAnswer{fields: []string{"security_group", "security_group_id", "target", "message", "rules", "deleted_rules"}}},
		// The name of the group and the descriptions of its rules, in the
		// preview and in the answer: anyone with access to the project writes
		// them.
		"sg_rule_create": {Change: changeRule{read: "list_security_groups", target: groupTarget("sg_rule_create", "security_group", sgRuleArgsValid)}, Source: []string{"cidr", "remote_group"}, Group: "vpc", Created: created{id: "rule_id", delete: "sg_rule_delete", read: "list_security_groups"}, Nameless: "a rule has no name: it is known by its fields, and the same rule there answers already_exists", IDArgs: []idArg{{name: "security_group", why: whyListed}, {name: "remote_group", why: whyListed}}, Untrusted: untrustedAnswer{fields: []string{"security_group", "rule", "preview", "state"}}},
		"sg_rule_delete": {Group: "vpc", Delete: deleteTarget{arg: "rule_id", parent: "security_group", what: "security group rule", whRU: "правило группы безопасности"}, IDArgs: []idArg{{name: "security_group", why: whyListed}, {name: "rule_id", why: whyInParent}}, NoCompletion: map[string]string{"rule_id": "rules belong to a security group and are nested under list_security_groups (rules=true)"}, Untrusted: untrustedAnswer{fields: []string{"security_group", "target", "resource_status", "rule", "cuts_access", "still_allowed_by", "still_allowed_from_groups", "vms"}}},
		// The clusters of a list by their names: anyone with access to the
		// project names a cluster (release plan 1.9, «Просроченные убывающие
		// списки»).
		"k8s_list": {Project: true, Untrusted: untrustedAnswer{fields: []string{"clusters"}}},
		// Managed Kubernetes.
		// A cluster as its service answers it, whole: its name, and the names
		// of what it holds, are what members of the project wrote. access of
		// pg_get is evo's.
		"k8s_get": {IDArgs: []idArg{{name: "cluster_id", kind: kindK8s}}, Untrusted: untrustedAnswer{whole: true}},
		// mk8s catalogues take projectId too: GET /v3/addons without it is a
		// live 400, the spec requires it on /v3/addons and productConfiguration
		// (Cursor review of PR #89).
		// The zones and the flavors of a catalogue, as the platform names
		// them: text evo did not write.
		"k8s_options": {Project: true, Untrusted: untrustedAnswer{fields: []string{"flavors", "zones", "defaults"}}},
		"k8s_plan":    {ValidateArgs: checkK8sMasterCount, Choice: []string{"flavor"}, Project: true, IDArgs: []idArg{{name: "subnet_id", why: whyListed}, {name: "cluster_sa_id", why: whyReference}}, RefArgs: []nameRef{{"subnet_id", refSubnet}}, Completes: map[string]completion{"cluster_sa_id": {list: "iam_service_accounts", field: "id"}}, NoCompletion: map[string]string{"flavor": "a control-plane flavor of k8s_options, not a VM flavor"}, Untrusted: untrustedAnswer{fields: []string{"flavor"}}},
		"k8s_create":  {BindCreatePreview: true, Change: paidCreate("", k8sClusterNameArg), ValidateArgs: checkK8sMasterCount, Place: []string{"subnet_id"}, Choice: []string{"flavor"}, Project: true, Created: created{id: "cluster_id", list: "k8s_list", field: "clusters", op: "k8s_operation", delete: "k8s_delete"}, CreateName: createName{args: []string{"name"}, rule: "k8sNameRe: the mk8s specification"}, IDArgs: []idArg{{name: "subnet_id", why: whyListed}, {name: "cluster_sa_id", why: whyReference}}, RefArgs: []nameRef{{"subnet_id", refSubnet}}, Completes: map[string]completion{"cluster_sa_id": {list: "iam_service_accounts", field: "id"}}, NoCompletion: map[string]string{"flavor": "a control-plane flavor of k8s_options, not a VM flavor"}},
		// The kubeconfig is the service's text as it gives it, comments and
		// names included (Astra, #1803).
		"k8s_kubeconfig": {Sensitive: true, PartialConsent: kubeconfigNeedsConsent, IDArgs: []idArg{{name: "cluster_id", kind: kindK8s, target: true}}, Untrusted: untrustedAnswer{fields: []string{"kubeconfig", "target"}}},
		// The status of the resource as its service writes it, in the refusal
		// of a delete in a state no run has shown («Риск», 181, У2): a word
		// of the cloud, not of a closed set.
		// The cluster by its name, in the target of the preview of the delete.
		"k8s_delete": {Delete: deleteTarget{arg: "cluster_id", what: "Kubernetes cluster", whRU: "кластер Kubernetes",
			statePrefix: "OBJECT_STATUS_", creatingUnseen: unseenBeforeProbe, failedUnseen: unseenBeforeProbe}, IDArgs: []idArg{{name: "cluster_id", kind: kindK8s, target: true}}, Untrusted: untrustedAnswer{fields: []string{"resource_status", "target"}}},
		// Irreversible control-plane version upgrade; cloud names, versions,
		// statuses, phases and operation_id are untrusted data.
		"k8s_upgrade": {Destructive: true, Irreversible: true, ValidateArgs: validateK8sClusterUpgradeArgs, ReserveTarget: k8sUpgradeReserve, RetryReview: k8sUpgradeReview, IDArgs: []idArg{{name: "cluster_id", kind: kindK8s, target: true}, {name: "preview_id", why: "one-use consent token bound to the current session and transition preview, not a cloud resource"}}, NoCompletion: map[string]string{"preview_id": "one-use consent token returned by confirmation_required, not a listable cloud resource"}, Untrusted: untrustedAnswer{fields: []string{"preview", "name", "operation_id", "version", "from_version", "state", "phase", "details", "available_versions"}, workload: true}},
		// The error of an operation, as Managed Kubernetes words it: the
		// service's text, with the names of the project's resources in it.
		"k8s_operation": {IDArgs: []idArg{{name: "operation_id", kind: kindOperation}}, NoCompletion: map[string]string{"operation_id": noCompleteOperation}, Untrusted: opReadUntrusted},
		"k8s_nodepools": {IDArgs: []idArg{{name: "cluster_id", kind: kindK8s}}},
		// The name of a node pool and the labels and taints of its nodes:
		// anyone with access to the project writes them.
		"k8s_nodepool_get": {IDArgs: []idArg{{name: "nodepool_id", kind: kindK8sNodePool}}, NoCompletion: map[string]string{"nodepool_id": noCompleteK8sNodePool}, Untrusted: untrustedAnswer{fields: []string{"id", "cluster_id", "name", "cluster_name", "status", "labels", "taints", "flavor", "disk_type", "nodes_subnet_id", "security_group_id", "version", "upgrade_info", "upgrade_versions", "zone"}}},
		// A scale down deletes nodes with the data on their disks; the hint is
		// the tool's, not the call's, so a scale up asks too (D99; conclusion
		// 112 of «Риск»).
		// The name of the pool, in the preview and in the answer; the words
		// and the code of the platform in a failed operation (details).
		"k8s_nodepool_scale": {Destructive: true, IDArgs: []idArg{{name: "nodepool_id", kind: kindK8sNodePool, target: true}}, NoCompletion: map[string]string{"nodepool_id": noCompleteK8sNodePool}, Untrusted: untrustedAnswer{fields: []string{"preview", "name", "details"}}},
		// Irreversible node-pool version upgrade; cloud names, versions,
		// statuses, phases and operation_id are untrusted data.
		"k8s_nodepool_upgrade": {Destructive: true, Irreversible: true, ValidateArgs: validateK8sNodePoolUpgradeArgs, ReserveTarget: k8sUpgradeReserve, RetryReview: k8sUpgradeReview, IDArgs: []idArg{{name: "nodepool_id", kind: kindK8sNodePool, target: true}, {name: "preview_id", why: "one-use consent token bound to the current session and transition preview, not a cloud resource"}}, NoCompletion: map[string]string{"nodepool_id": "node pools are listed per cluster (cluster_id), not across the project", "preview_id": "one-use consent token returned by confirmation_required, not a listable cloud resource"}, Untrusted: untrustedAnswer{fields: []string{"preview", "name", "nodepool_id", "cluster_id", "cluster_name", "operation_id", "version", "from_version", "state", "phase", "details", "available_versions"}, workload: true}},
		// The cluster of the pool by its name, in the preview of the delete;
		// the name of the pool, in the target (FB19I-9); its status in a
		// refusal.
		"k8s_nodepool_delete": {Delete: deleteTarget{arg: "nodepool_id", what: "node pool", whRU: "группа узлов", statePrefix: "OBJECT_STATUS_",
			// Probe Г-12: question 16 of docs/internal/briefs/k8s-nodepools.md.
			creatingUnseen: "no run has deleted a node pool still being created: probe Г-12",
			// Probe Г-12 (docs/internal/briefs/k8s-nodepools.md).
			failedUnseen: "no run has deleted a node pool in error: probe Г-12 (FB19I-7)"}, IDArgs: []idArg{{name: "nodepool_id", kind: kindK8sNodePool, target: true}}, NoCompletion: map[string]string{"nodepool_id": noCompleteK8sNodePool}, Untrusted: untrustedAnswer{fields: []string{"preview", "target", "resource_status"}}},
		"k8s_add_nodepool":   {BindCreatePreview: true, Change: paidCreate("cluster_id", nodePoolName), Place: []string{"nodes_subnet_id", "security_group_id"}, Choice: []string{"flavor"}, Created: created{id: "nodepool_id", list: "k8s_nodepools", field: "node_pools", listArgs: []string{"cluster_id"}, op: "k8s_operation", delete: "k8s_nodepool_delete"}, CreateName: createName{args: []string{"name"}, what: "node pool", whRU: "группа узлов"}, IDArgs: []idArg{{name: "cluster_id", kind: kindK8s, target: true}, {name: "nodes_subnet_id", why: whyListed}, {name: "security_group_id", kind: kindSG}}, RefArgs: []nameRef{{"nodes_subnet_id", refSubnet}, {"security_group_id", refSecurityGroup}}, Completes: map[string]completion{"nodes_subnet_id": {list: "list_subnets", field: "id"}}, NoCompletion: map[string]string{"flavor": "a node flavor of k8s_options, not a VM flavor"}},
		"k8s_addons":         {Project: true, Untrusted: untrustedAnswer{fields: []string{"addons"}}},
		"k8s_addon_versions": {Project: true},
		"k8s_add_addon":      {Project: true, Destructive: true, Created: created{none: "an addon of a cluster, known by its name; it goes with the cluster", op: "k8s_operation"}, Nameless: "the addon is named by the catalogue (k8s_addons)", IDArgs: []idArg{{name: "cluster_id", kind: kindK8s, target: true}}},
		"k8s_kubectl":        {PartialConsent: kubectlNeedsConsent, Destructive: true, IDArgs: []idArg{{name: "cluster_id", kind: kindK8s, target: true}}, Untrusted: untrustedAnswer{fields: []string{"output"}, workload: true}},
		// kubectl apply prints what the cluster answers: admission webhooks
		// and warnings a workload of the cluster writes.
		"k8s_apply":   {Destructive: true, IDArgs: []idArg{{name: "cluster_id", kind: kindK8s, target: true}}, Untrusted: untrustedAnswer{fields: []string{"output"}, workload: true}},
		"k8s_helm":    {PartialConsent: helmNeedsConsent, Destructive: true, IDArgs: []idArg{{name: "cluster_id", kind: kindK8s, target: true}}, Untrusted: untrustedAnswer{fields: []string{"output"}, workload: true}},
		"backup_list": {Project: true, IDArgs: []idArg{{name: "resource_id", why: whyFilter}}, NoCompletion: map[string]string{"resource_id": "a VM or a disk: no single list holds both kinds"}, Untrusted: untrustedAnswer{fields: []string{"backups"}}},
		// A backup and its source, as anyone with access to the project names
		// them (docs/internal/briefs/backups.md).
		// The plan of a backup by its name too (FB19I-21).
		"backup_get": {IDArgs: []idArg{{name: "backup_id", kind: kindBackup}}, Untrusted: untrustedAnswer{fields: []string{"id", "name", "description", "state", "tags", "resource_id", "resource_type", "resource_name", "source", "protection_plan", "created_at", "last_restore_time", "type"}}},
		// The names of the backup and of its source, in the preview and the
		// answer (the audit of #1544, С1).
		"backup_create": {BindCreatePreview: true, Change: changeRule{read: "backup_list", checkList: checkBackupCreateList}, Project: true, RequiredOneOf: [][]string{{"vm_id", "disk_id"}}, Created: created{id: "backup_id", list: "backup_list", field: "backups", delete: "backup_delete", read: "backup_get"}, CreateName: createName{args: []string{"name"}, rule: "provision.ValidName: the compute name pattern"}, IDArgs: []idArg{{name: "vm_id", kind: kindVM, vmSelector: vmOptionalUUID}, {name: "disk_id", kind: kindDisk}}, Untrusted: untrustedAnswer{fields: []string{"preview", "will_create", "backup", "name"}}},
		// A backup's states are lower case (BackupState): the rule of a state
		// under way, of a state being created and of a final one is the same.
		// The names of the backup, its source and the backups that depend on
		// it, in the preview.
		"backup_delete": {Delete: deleteTarget{arg: "backup_id", what: "backup", whRU: "резервная копия",
			// Probe Г-16: docs/internal/briefs/backups.md.
			creatingUnseen: "no run has deleted a backup still being created: the third run of probe Г-16",
			failedUnseen:   "no run has deleted a backup in error: the third run of probe Г-16"}, IDArgs: []idArg{{name: "backup_id", kind: kindBackup, target: true}}, Untrusted: untrustedAnswer{fields: []string{"will_delete", "target", "resource_status", "details"}}},
		// The names of the backup, its disk and the new disk, in the preview
		// and the answer.
		"backup_restore": {BindCreatePreview: true, Change: changeRule{read: "disk_list"}, Place: []string{"disk_type"}, Created: created{id: "disk_id", list: "disk_list", field: "disks", delete: "disk_delete"}, CreateName: createName{args: []string{"name"}, rule: "provision.ValidName: the compute name pattern"}, IDArgs: []idArg{{name: "backup_id", kind: kindBackup, target: true}}, Untrusted: untrustedAnswer{fields: []string{"preview", "will_create", "disk", "name", "state"}}},
		"disk_get":       {IDArgs: []idArg{{name: "disk_id", kind: kindDisk}}, Untrusted: untrustedAnswer{fields: []string{"id", "name", "state", "disk_type", "zone", "serial_id", "vms", "servers"}}},
		"disk_list":      {Project: true, Completes: map[string]completion{"type": {list: "list_disk_types", field: "name"}}, Untrusted: untrustedAnswer{fields: []string{"disks"}}},
		"disk_create":    {BindCreatePreview: true, Change: paidCreate("", nameArg), Place: []string{"disk_type", "attach_to"}, Project: true, ReserveTarget: diskReserve, RetryReview: diskRetryReview, RepeatCard: kindDisk, Created: created{requireStatus: true, id: "disk.id", lost: "disk_id", list: "disk_list", field: "disks", delete: "disk_delete"}, CreateName: createName{args: []string{"name"}, rule: "provision.ValidName: the compute name pattern"}, IDArgs: []idArg{{name: "attach_to", why: whyListed}}, Untrusted: untrustedAnswer{fields: []string{"disk", "attach", "disk_state", "next_args"}}},
		// The disk and the VM the preview of disk_attach and disk_detach names,
		// as the cloud names them.
		"disk_attach": {IDArgs: []idArg{{name: "disk_id", kind: kindDisk, target: true}, {name: "vm", why: whyListed, party: partyVM}}, Untrusted: untrustedAnswer{fields: []string{"will_attach", "attached_vms", "result", "disk_state"}}},
		"disk_detach": {Destructive: true, IDArgs: []idArg{{name: "disk_id", kind: kindDisk, target: true}, {name: "vm", why: whyListed}}, Untrusted: untrustedAnswer{fields: []string{"will_detach", "attached_vms", "result"}}},
		"disk_resize": {Concurrency: ConcurrencySnapshotGuard, IDArgs: []idArg{{name: "disk_id", kind: kindDisk, target: true}}, Untrusted: untrustedAnswer{fields: []string{"disk"}}},
		// The VMs a disk is attached to, as the cloud names them: the refusal
		// of disk_delete (D59) names them for the way out. Names, not the
		// output of a workload: no note.
		"disk_delete": {Delete: deleteTarget{arg: "disk_id", what: "disk", whRU: "диск"}, IDArgs: []idArg{{name: "disk_id", kind: kindDisk, target: true}}, Untrusted: untrustedAnswer{fields: []string{"attached_vms", "resource_status", "target", "message"}}},
		"ca_list":     {Project: true, Untrusted: untrustedAnswer{fields: []string{"containers"}}},
		"ca_get":      {Project: true, Untrusted: untrustedAnswer{whole: true}},
		// Container Apps: an app is addressed by name with projectId in the
		// query (containers/openapi.yaml); its image is a container image.
		"ca_deploy": {Project: true, Created: created{arg: "name", lost: "id", list: "ca_list", field: "containers", delete: "ca_delete"}, CreateName: createName{args: []string{"name"}, rule: "caNameRe: an RFC 1123 label"}, IDArgs: []idArg{{name: "image", why: whyContainerImage}}, NoCompletion: map[string]string{"image": "a container image of Artifact Registry, not a VM image of image_list (FB150-1)"}},
		"ca_delete": {PendingOutcome: caDeletePendingOutcome, Project: true, Delete: deleteTarget{arg: "name", what: "container app", whRU: "приложение Container Apps", creatingUnseen: "CAP-4 showed a repeat during deletion, no refusal during creation"}, Untrusted: untrustedAnswer{fields: []string{"resource_status", "target", "message"}}},
		"ca_logs":   {Project: true, Untrusted: untrustedAnswer{fields: []string{"logs"}, workload: true}},
		// The status of the app the question of ca_start and ca_stop names, as
		// the API gives it («Риск», conclusion 142).
		"ca_start":             {Project: true, Untrusted: untrustedAnswer{fields: []string{"app_status"}}},
		"ca_stop":              {Destructive: true, Project: true, Untrusted: untrustedAnswer{fields: []string{"app_status"}}},
		"iam_service_accounts": {Admission: projectByHandler, Group: "iam", Project: true, IDArgs: []idArg{{name: "project_id", why: whyProjectArg}}},
		"org_projects":         {Group: "org"},
		"org_quotas":           {Admission: projectByHandler, Group: "org", IDArgs: []idArg{{name: "project_id", why: whyProjectArg}}},
		"agent_skill":          {Group: "auth", AlwaysListed: "the card of a group is read by the agent that works with that group, whichever groups the server serves"},
		// The roles of the key, as IAM names them: anyone who may create a
		// custom role in the organization names it (A0-2).
		"whoami":              {Group: "auth", Untrusted: untrustedAnswer{fields: []string{"roles", "roles_note", "key_term_note", "key_expires_at"}}},
		"doctor":              {Group: "auth", Untrusted: untrustedAnswer{fields: []string{"checks"}}},
		"history":             {Group: "auth", AlwaysListed: "what evo changed is the inventory of every group: the cleanup of any group reads it, whichever groups the server serves", IDArgs: []idArg{{name: "project_id", why: whyProjectArg}}, Untrusted: untrustedAnswer{fields: []string{"lines", "live", "would_close"}, workload: true}},
		"release_floating_ip": {Group: "vpc", RequiredOneOf: [][]string{{"id", "ip_address"}}, TrimSelectors: []string{"id", "ip_address"}, Destructive: true, Delete: deleteTarget{arg: "id", what: "floating IP", whRU: "floating IP"}, IDArgs: []idArg{{name: "id", kind: kindFIP, target: true}}, Untrusted: untrustedAnswer{fields: []string{"resource_status", "id", "ip_address", "released", "target", "message"}}},
		"snat_list":           {Project: true, Untrusted: untrustedAnswer{fields: []string{"nat_gateways"}}},
		"snat_create":         {NetworkCreate: true, BindCreatePreview: true, Change: changeRule{read: "snat_list", made: true, projectScopedObserve: true, target: snatTarget, observe: observedGateway}, Project: true, Created: created{id: "nat_gateway.id", lost: "nat_gateway_id", list: "snat_list", field: "nat_gateways", delete: "snat_delete"}, CreateName: createName{args: []string{"name"}, rule: "provision.ValidName: the compute name pattern"}, IDArgs: []idArg{{name: "availability_zone_id", why: whyCatalogue}}, Untrusted: untrustedAnswer{fields: []string{"nat_gateway"}}},
		"snat_delete":         {Delete: deleteTarget{arg: "id", what: "SNAT gateway", whRU: "SNAT-шлюз"}, IDArgs: []idArg{{name: "id", kind: kindNAT, target: true}}, Untrusted: untrustedAnswer{fields: []string{"resource_status", "target", "message"}}},
		"pg_list":             {Project: true, Untrusted: untrustedAnswer{fields: []string{"clusters"}}},
		// Managed PostgreSQL, Kafka, Redis.
		"pg_get":           {RequiredOneOf: [][]string{{"id", "cluster_id"}}, ArgAliases: [][]string{{"id", "cluster_id"}}, IDArgs: []idArg{{name: "id", kind: kindPG}, {name: "cluster_id", kind: kindPG}}, Untrusted: untrustedAnswer{whole: true, own: []string{"access"}}},
		"pg_create":        {BindCreatePreview: true, Change: paidCreate("", nameArg), Place: []string{"subnet_id"}, Choice: []string{"specification_id"}, Project: true, Created: created{id: "cluster_id", list: "pg_list", field: "clusters", op: "pg_operation", delete: "pg_delete"}, CreateName: createName{args: []string{"name"}, what: "PostgreSQL cluster", whRU: "кластер PostgreSQL"}, IDArgs: []idArg{{name: "specification_id", why: whyCatalogue}, {name: "subnet_id", kind: kindSubnet}}, RefArgs: []nameRef{{"subnet_id", refSubnet}}, EchoedArgs: []echoedArg{{name: "description"}}, Untrusted: untrustedAnswer{fields: []string{"will_create", "created", "cluster_id"}}, Completes: map[string]completion{"specification_id": {list: "pg_specs", field: "id"}}},
		"pg_delete":        {RequiredOneOf: [][]string{{"id", "cluster_id"}}, ArgAliases: [][]string{{"id", "cluster_id"}}, Delete: deleteTarget{arg: "id", what: "PostgreSQL cluster", whRU: "кластер PostgreSQL"}, IDArgs: []idArg{{name: "id", kind: kindPG, target: true}, {name: "cluster_id", kind: kindPG, target: true}}, Untrusted: untrustedAnswer{fields: []string{"resource_status", "target", "message"}}},
		"pg_operation":     {IDArgs: []idArg{{name: "operation_id", kind: kindOperation}}, NoCompletion: map[string]string{"operation_id": noCompleteOperation}, Untrusted: opReadUntrusted},
		"kafka_list":       {Project: true, Untrusted: untrustedAnswer{fields: []string{"clusters"}}},
		"kafka_get":        {IDArgs: []idArg{{name: "cluster_id", kind: kindKafka}}, Untrusted: untrustedAnswer{whole: true}},
		"kafka_specs":      {IDArgs: []idArg{{name: "version_id", why: whyCatalogue}}, Untrusted: untrustedAnswer{fields: []string{"availability_zone", "resolved_version_name", "specifications"}}, Completes: map[string]completion{"version_id": {list: "kafka_versions", field: "id"}}},
		"kafka_create":     {BindCreatePreview: true, Change: paidCreate("", nameArg), Place: []string{"subnet_id"}, Choice: []string{"specification_id"}, Project: true, Created: created{id: "cluster_id", list: "kafka_list", field: "clusters", op: "kafka_operation", delete: "kafka_delete"}, CreateName: createName{args: []string{"name"}, what: "Kafka cluster", whRU: "кластер Kafka"}, IDArgs: []idArg{{name: "specification_id", why: whyCatalogue}, {name: "version_id", why: whyCatalogue}, {name: "subnet_id", kind: kindSubnet}}, RefArgs: []nameRef{{"subnet_id", refSubnet}}, EchoedArgs: []echoedArg{{name: "description"}}, Untrusted: untrustedAnswer{fields: []string{"will_create", "created", "cluster_id"}}, Completes: map[string]completion{"version_id": {list: "kafka_versions", field: "id"}, "specification_id": {list: "kafka_specs", field: "id"}}},
		"kafka_delete":     {Delete: deleteTarget{arg: "cluster_id", what: "Kafka cluster", whRU: "кластер Kafka"}, IDArgs: []idArg{{name: "cluster_id", kind: kindKafka, target: true}}, Untrusted: untrustedAnswer{fields: []string{"resource_status", "target"}}},
		"kafka_operation":  {IDArgs: []idArg{{name: "operation_id", kind: kindOperation}}, NoCompletion: map[string]string{"operation_id": noCompleteOperation}, Untrusted: opReadUntrusted},
		"redis_list":       {Project: true, Untrusted: untrustedAnswer{fields: []string{"clusters"}}},
		"redis_get":        {IDArgs: []idArg{{name: "cluster_id", kind: kindRedis}}, Untrusted: untrustedAnswer{whole: true}},
		"redis_specs":      {IDArgs: []idArg{{name: "version_id", why: whyCatalogue}}, Untrusted: untrustedAnswer{fields: []string{"availability_zone", "resolved_version_name", "specifications"}}, Completes: map[string]completion{"version_id": {list: "redis_versions", field: "id"}}},
		"redis_create":     {BindCreatePreview: true, Change: paidCreate("", nameArg), Place: []string{"subnet_id"}, Choice: []string{"specification_id"}, Project: true, ValidateArgs: validateRedisCreateArgs, Created: created{id: "cluster_id", list: "redis_list", field: "clusters", op: "redis_operation", delete: "redis_delete"}, CreateName: createName{args: []string{"name"}, what: "Redis cluster", whRU: "кластер Redis"}, IDArgs: []idArg{{name: "specification_id", why: whyCatalogue}, {name: "version_id", why: whyCatalogue}, {name: "subnet_id", kind: kindSubnet}}, RefArgs: []nameRef{{"subnet_id", refSubnet}}, EchoedArgs: []echoedArg{{name: "description"}}, Untrusted: untrustedAnswer{fields: []string{"will_create", "created", "cluster_id", "existing_id", "resolved_version_id", "availability_zone", "available_specifications", "details", "http_status"}}, Completes: map[string]completion{"version_id": {list: "redis_versions", field: "id"}, "specification_id": {list: "redis_specs", field: "id"}}},
		"redis_delete":     {Delete: deleteTarget{arg: "cluster_id", what: "Redis cluster", whRU: "кластер Redis"}, IDArgs: []idArg{{name: "cluster_id", kind: kindRedis, target: true}}, Untrusted: untrustedAnswer{fields: []string{"resource_status", "target"}}},
		"redis_operation":  {IDArgs: []idArg{{name: "operation_id", kind: kindOperation}}, NoCompletion: map[string]string{"operation_id": noCompleteOperation}, Untrusted: untrustedAnswer{fields: slices.Concat(opReadUntrusted.fields, []string{"done", "http_status"})}},
		"pg_databases":     {IDArgs: []idArg{{name: "cluster_id", kind: kindPG}}, Untrusted: untrustedAnswer{fields: []string{"databases"}}},
		"pg_db_create":     {Change: unbilledCreate("cluster_id", nameArg), Created: created{arg: "name", list: "pg_databases", field: "databases", listArgs: []string{"cluster_id"}, delete: "pg_db_delete"}, CreateName: createName{args: []string{"name"}, what: "database", whRU: "база данных"}, IDArgs: []idArg{{name: "cluster_id", kind: kindPG, target: true}}, EchoedArgs: []echoedArg{{name: "lc_collate"}, {name: "lc_ctype"}}},
		"pg_db_delete":     {Delete: deleteTarget{arg: "name", parent: "cluster_id", what: "database", whRU: "база данных"}, IDArgs: []idArg{{name: "cluster_id", kind: kindPG, target: true}}, Untrusted: untrustedAnswer{fields: []string{"resource_status", "target", "message"}}},
		"pg_users":         {IDArgs: []idArg{{name: "cluster_id", kind: kindPG}}, Untrusted: untrustedAnswer{fields: []string{"users"}}},
		"pg_specs":         {Untrusted: untrustedAnswer{fields: []string{"specifications"}}},
		"pg_versions":      {Untrusted: untrustedAnswer{fields: []string{"versions"}}},
		"kafka_versions":   {Untrusted: untrustedAnswer{fields: []string{"versions"}}},
		"redis_versions":   {Untrusted: untrustedAnswer{fields: []string{"versions"}}},
		"pg_user_create":   {Change: unbilledCreate("cluster_id", nameArg), Created: created{arg: "name", list: "pg_users", field: "users", listArgs: []string{"cluster_id"}, delete: "pg_user_delete"}, CreateName: createName{args: []string{"name"}, what: "database user", whRU: "пользователь базы данных"}, IDArgs: []idArg{{name: "cluster_id", kind: kindPG, target: true}}},
		"pg_user_delete":   {Delete: deleteTarget{arg: "name", parent: "cluster_id", what: "database user", whRU: "пользователь базы данных"}, IDArgs: []idArg{{name: "cluster_id", kind: kindPG, target: true}}, Untrusted: untrustedAnswer{fields: []string{"resource_status", "target", "message"}}},
		"pg_backups":       {IDArgs: []idArg{{name: "cluster_id", kind: kindPG}}},
		"pg_backup_create": {Change: paidCreate("cluster_id", nameArg), Created: created{id: "backup_id", list: "pg_backups", field: "backups", listArgs: []string{"cluster_id"}, op: "pg_operation"}, CreateName: createName{args: []string{"name"}, what: "backup", whRU: "резервная копия"}, IDArgs: []idArg{{name: "cluster_id", kind: kindPG, target: true}}},
		"lb_list":          {Project: true, IDArgs: []idArg{{name: "vpc_id", why: whyFilter}}},
		// Network Load Balancer.
		"lb_get":       {IDArgs: []idArg{{name: "id", kind: kindNLB}}, Untrusted: untrustedAnswer{whole: true}},
		"lb_operation": {IDArgs: []idArg{{name: "operation_id", kind: kindOperation}}, NoCompletion: map[string]string{"operation_id": noCompleteOperation}, Untrusted: opReadUntrusted},
		"tg_list":      {Project: true, IDArgs: []idArg{{name: "vpc_id", why: whyFilter}}},
		"tg_get":       {IDArgs: []idArg{{name: "id", kind: kindTG}}, Untrusted: untrustedAnswer{whole: true}},
		"tg_create":    {BindCreatePreview: true, Change: paidCreate("", nameArg), Project: true, RequiredOneOf: [][]string{{"vm_id", "targets"}}, Created: created{id: "tg_id", list: "tg_list", field: "target_groups", op: "lb_operation", delete: "tg_delete"}, CreateName: createName{args: []string{"name"}, what: "target group", whRU: "целевая группа"}, IDArgs: []idArg{{name: "vm_id", kind: kindVM, vmSelector: vmOptionalUUID}, {name: "targets", kind: kindVM, vmSelector: vmOptionalUUID, ids: targetIDs}, {name: "interface_id", why: whyInParent}}, NoCompletion: map[string]string{"interface_id": "an interface of the target VM (vm_id), not any interface of the project"}, Untrusted: untrustedAnswer{fields: []string{"targets"}}},
		"tg_delete": {Delete: deleteTarget{arg: "id", what: "target group", whRU: "группа целей",
			statePrefix: "TARGET_GROUP_STATUS_", creatingUnseen: unseenBeforeProbe, failedUnseen: unseenBeforeProbe}, IDArgs: []idArg{{name: "id", kind: kindTG, target: true}}, Untrusted: untrustedAnswer{fields: []string{"resource_status", "target", "message"}}},
		"lb_create": {BindCreatePreview: true, Change: paidCreate("", nameArg), Place: []string{"subnet_id", "vpc_id"}, Project: true, Created: created{id: "lb_id", list: "lb_list", field: "load_balancers", op: "lb_operation", delete: "lb_delete"}, CreateName: createName{args: []string{"name"}, what: "load balancer", whRU: "балансировщик"}, IDArgs: []idArg{{name: "target_group_id", kind: kindTG}, {name: "vpc_id", kind: kindVPC}, {name: "subnet_id", why: whyListed}}, RefArgs: []nameRef{{"subnet_id", refSubnet}}, EchoedArgs: []echoedArg{{name: "target_port"}}},
		"lb_delete": {Delete: deleteTarget{arg: "id", what: "load balancer", whRU: "балансировщик",
			statePrefix: "NLB_STATUS_", creatingUnseen: unseenBeforeProbe, failedUnseen: unseenBeforeProbe}, IDArgs: []idArg{{name: "id", kind: kindNLB, target: true}}, Untrusted: untrustedAnswer{fields: []string{"resource_status", "target", "message"}}},
		"vpc_list": {Project: true, Untrusted: untrustedAnswer{fields: []string{"vpcs"}}},
		// VPC.
		"vpc_get":       {IDArgs: []idArg{{name: "id", kind: kindVPC}}, Untrusted: untrustedAnswer{whole: true}},
		"vpc_create":    {Change: paidCreate("", nameArg), Project: true, Created: created{requireStatus: true, id: "vpc_id", list: "vpc_list", field: "vpcs", op: "vpc_operation", delete: "vpc_delete"}, CreateName: createName{args: []string{"name"}, what: "VPC", whRU: "VPC"}, EchoedArgs: []echoedArg{{name: "description"}}},
		"vpc_delete":    {Delete: deleteTarget{arg: "id", what: "VPC", whRU: "VPC"}, IDArgs: []idArg{{name: "id", kind: kindVPC, target: true}}, Untrusted: untrustedAnswer{fields: []string{"resource_status", "target", "message"}}},
		"vpc_operation": {IDArgs: []idArg{{name: "operation_id", kind: kindOperation}}, NoCompletion: map[string]string{"operation_id": noCompleteOperation}, Untrusted: opReadUntrusted},
		"vpc_routes":    {IDArgs: []idArg{{name: "vpc_id", kind: kindVPC}}},
		"vpc_route_create": {NetworkCreate: true, Admission: projectFromParent, Change: changeRule{read: "vpc_routes", made: true, target: vpcRouteTarget, observe: observedVPCRoute}, Place: []string{"vpc_id"}, Project: true, RequiredOneOf: [][]string{{"next_hop_vip_id", "next_hop_vm_id", "next_hop_magic_router_id"}}, Created: created{id: "route_id", list: "vpc_routes", field: "routes", listArgs: []string{"vpc_id"}, op: "vpc_operation", delete: "vpc_route_delete"}, Nameless: "a route is known by its destination, named by no argument", IDArgs: []idArg{{name: "vpc_id", kind: kindVPC, target: true}, {name: "next_hop_vm_id", kind: kindVM, vmSelector: vmUUID}, {name: "next_hop_interface_id", why: whyInParent},
			{name: "next_hop_vip_id", why: whyReference}, {name: "next_hop_magic_router_id", why: whyReference}}, NoCompletion: map[string]string{"next_hop_interface_id": "an interface of the selected next-hop VM (next_hop_vm_id), not any interface of the project", "next_hop_magic_router_id": noCompleteNoList, "next_hop_vip_id": noCompleteNoList}, EchoedArgs: []echoedArg{{name: "description"}}},
		"vpc_route_delete": {RememberPendingOp: true, Place: []string{"vpc_id"}, Delete: deleteTarget{arg: "route_id", parent: "vpc_id", what: "route", whRU: "маршрут", statePrefix: "ROUTE_STATUS_"}, IDArgs: []idArg{{name: "vpc_id", kind: kindVPC, target: true}, {name: "route_id", why: whyInParent}}, NoCompletion: map[string]string{"route_id": "vpc_routes requires vpc_id, which Tab has no value for"}},
		"dns_zones":        {Project: true, Untrusted: untrustedAnswer{fields: []string{"zones"}}},
		"dns_zone_get":     {IDArgs: []idArg{{name: "id", kind: kindDNSZone}}, Untrusted: untrustedAnswer{whole: true}},
		// DNS.
		"dns_zone_create":   {BindCreatePreview: true, Place: []string{"vpc_id"}, Project: true, Created: created{id: "zone_id", list: "dns_zones", field: "zones", op: "dns_operation", delete: "dns_zone_delete"}, CreateName: createName{args: []string{"name", "domain"}, what: "DNS zone", whRU: "DNS-зона"}, IntentScope: dnsZoneIntentScope, MatchListedRow: dnsZoneMatchListedRow, MatchDeletedScope: dnsZoneMatchDeletedScope, IDArgs: []idArg{{name: "vpc_id", kind: kindVPC}}, EchoedArgs: []echoedArg{{name: "description"}}},
		"dns_zone_delete":   {Delete: deleteTarget{arg: "id", what: "DNS zone", whRU: "DNS-зона"}, IDArgs: []idArg{{name: "id", kind: kindDNSZone, target: true}}, Untrusted: untrustedAnswer{fields: []string{"resource_status", "target", "message"}}},
		"dns_zone_unlink":   {Destructive: true, IDArgs: []idArg{{name: "zone_id", kind: kindDNSZone, target: true}, {name: "vpc_id", why: whyInParent}}},
		"dns_operation":     {IDArgs: []idArg{{name: "operation_id", kind: kindOperation}}, NoCompletion: map[string]string{"operation_id": noCompleteOperation}, Untrusted: opReadUntrusted},
		"dns_records":       {IDArgs: []idArg{{name: "zone_id", kind: kindDNSZone}}, Untrusted: untrustedAnswer{fields: []string{"records"}}},
		"dns_record_get":    {IDArgs: []idArg{{name: "record_id", kind: kindDNSRecord}}, NoCompletion: map[string]string{"record_id": noCompleteDNSRecord}, Untrusted: untrustedAnswer{whole: true}},
		"dns_record_create": {NetworkCreate: true, Admission: projectFromParent, Change: changeRule{read: "dns_records", made: true, notBilled: true, target: dnsRecordTarget, nameSeparator: "\x00", observe: observedDNSRecord}, RequiredOneOf: [][]string{{"value", "values"}}, Created: created{id: "record_id", list: "dns_records", field: "records", listArgs: []string{"zone_id"}, op: "dns_operation", delete: "dns_record_delete"}, CreateName: createName{args: []string{"name"}, what: "DNS record", whRU: "DNS-запись"}, IDArgs: []idArg{{name: "zone_id", kind: kindDNSZone, target: true}}},
		"dns_record_delete": {RememberPendingOp: true, Delete: deleteTarget{arg: "record_id", what: "DNS record", whRU: "DNS-запись"}, IDArgs: []idArg{{name: "record_id", kind: kindDNSRecord, target: true}}, NoCompletion: map[string]string{"record_id": noCompleteDNSRecord}, Untrusted: untrustedAnswer{fields: []string{"resource_status", "target", "message"}}},
		"secret_list":       {Project: true, Untrusted: untrustedAnswer{fields: []string{"secrets"}}},
		"secret_get":        {Project: true, Untrusted: untrustedAnswer{whole: true}},
		"secret_value":      {Project: true, Sensitive: true},
		// Secret Manager: the create carries projectId.
		// An existing path is refused: D49.
		"secret_create": {Untrusted: untrustedAnswer{fields: []string{"secret"}}, Choice: []string{"kms_key_id"}, Project: true, Created: created{arg: "path", lost: "secret_id", list: "secret_list", field: "secrets", delete: "secret_delete"}, CreateName: createName{args: []string{"path"}, what: "secret", whRU: "секрет"}, IDArgs: []idArg{{name: "kms_key_id", why: whyReference}}, NoCompletion: map[string]string{"path": "the path of a new secret: an existing one is refused", "kms_key_id": noCompleteNoList}},
		"secret_add_version": {Change: changeRule{read: "secret_get", target: func(_ context.Context, _ *Registry, args map[string]any) (string, string, error) {
			if path := stringArg(args, "path"); path != "" {
				return "", "path=" + path, nil
			}
			return "", "", nil
		}}, Project: true, Created: created{none: "a version of a secret that is already there; it goes with the secret"}, Nameless: "a version of a secret that is there", Untrusted: untrustedAnswer{fields: []string{"version"}}},
		"secret_delete": {Project: true, Delete: deleteTarget{arg: "path", what: "secret", whRU: "секрет", creatingUnseen: "Secret Manager specifies no creating state and no refusal was observed"}, Untrusted: untrustedAnswer{fields: []string{"resource_status", "target", "message"}}},
		"ar_list":       {Project: true, Untrusted: untrustedAnswer{fields: []string{"registries"}}},
		// Artifact Registry: GET and DELETE /v1/registries/{id} take projectId
		// (required by ar/openapi.yaml); the operations do not.
		"ar_get":    {Project: true, IDArgs: []idArg{{name: "id", why: whyInProject}}, Untrusted: untrustedAnswer{whole: true}},
		"ar_create": {Change: paidCreate("", nameArg), Project: true, Created: created{id: "registry_id", list: "ar_list", field: "registries", op: "ar_operation", delete: "ar_delete"}, CreateName: createName{args: []string{"name"}, what: "registry", whRU: "реестр"}},
		"ar_delete": {Project: true, Delete: deleteTarget{arg: "id", what: "artifact registry", whRU: "реестр артефактов"}, IDArgs: []idArg{{name: "id", why: whyInProject}}, Untrusted: untrustedAnswer{fields: []string{"resource_status", "target", "message"}}},
		// The error of an operation is the service's text, with the names of
		// the project's resources in it (R-83): every *_operation marks it.
		"ar_operation": {IDArgs: []idArg{{name: "operation_id", kind: kindOperation}}, NoCompletion: map[string]string{"operation_id": noCompleteOperation}, Untrusted: opReadUntrusted},
		// The project itself.
		// The agreement object as the billing service has it (#2463).
		"billing_balance":     {Untrusted: untrustedAnswer{whole: true}},
		"billing_consumption": {IDArgs: []idArg{{name: "project_id", why: whyProjectArg}}},
		"billing_finops":      {IDArgs: []idArg{{name: "project_id", why: whyProjectArg}}},
		"metrics_history":     {Project: true, Untrusted: untrustedAnswer{fields: []string{"series"}}},
		"metrics_scrape":      {Project: true, Untrusted: untrustedAnswer{fields: []string{"exposition"}}},
		"audit_events":        {Project: true, Untrusted: untrustedAnswer{fields: []string{"next_page_token"}}},
		"cert_list":           {Project: true, Untrusted: untrustedAnswer{fields: []string{"certificates"}}},
		// Certificate Manager.
		"cert_get":      {IDArgs: []idArg{{name: "id", kind: kindCert}}, Untrusted: untrustedAnswer{whole: true}},
		"cert_issue_le": {Project: true, Created: created{id: "certificate_id", list: "cert_list", field: "certificates", op: "cert_operation", delete: "cert_delete"}, CreateName: createName{args: []string{"name"}, what: "certificate", whRU: "сертификат"}, EchoedArgs: []echoedArg{{name: "description"}}},
		"cert_import":   {Change: paidCreate("", nameArg), Project: true, Created: created{id: "certificate.id", lost: "certificate_id", list: "cert_list", field: "certificates", delete: "cert_delete"}, CreateName: createName{args: []string{"name"}, what: "certificate", whRU: "сертификат"}, EchoedArgs: []echoedArg{{name: "description"}, {name: "intermediate_certificate", summary: certChainSummary}}},
		"cert_renew":    {ValidateArgs: validateCertRenewArgs, IDArgs: []idArg{{name: "certificate_id", kind: kindCert, target: true}}},
		"cert_delete":   {Delete: deleteTarget{arg: "id", what: "certificate", whRU: "сертификат", statePrefix: "CERTIFICATE_STATE_", creatingUnseen: "CRT-2 did not show a refusal during creation", failedUnseen: "CRT-2 did not show a refusal in a failed state"}, IDArgs: []idArg{{name: "id", kind: kindCert, target: true}}, Untrusted: untrustedAnswer{fields: []string{"resource_status", "target", "message"}}},
		"cert_usage":    {IDArgs: []idArg{{name: "id", kind: kindCert}}, Untrusted: untrustedAnswer{whole: true}},
		"cert_versions": {IDArgs: []idArg{{name: "certificate_id", kind: kindCert}}},
		// The body of the service as it has it; key_format is evo's (#2378).
		"cert_private_key": {Sensitive: true, IDArgs: []idArg{{name: "certificate_id", kind: kindCert, target: true}, {name: "version_id", why: whyInParent}}, NoCompletion: map[string]string{"version_id": "cert_versions requires certificate_id, which Tab has no value for"}, Untrusted: untrustedAnswer{whole: true, own: []string{"key_format"}}},
		"cert_operation":   {IDArgs: []idArg{{name: "operation_id", kind: kindOperation}}, NoCompletion: map[string]string{"operation_id": noCompleteOperation}, Untrusted: untrustedAnswer{fields: []string{"error"}, whole: true, own: opOwnFields}},
		"s3_buckets":       {Untrusted: untrustedAnswer{fields: []string{"buckets"}}},
		// The keys of a bucket: whoever wrote an object named it (Astra, #1804).
		"s3_ls": {Untrusted: untrustedAnswer{fields: []string{"objects"}}},
		// An object of S3: anyone with write access to the bucket wrote it, and
		// named it: the key a call took from a list is that name (#1763).
		"s3_get":           {NoCompletion: map[string]string{"key": noCompleteS3Key}, Untrusted: untrustedAnswer{fields: []string{"content", "content_base64", "key"}, workload: true}},
		"s3_put":           {ExclusiveArgs: [][]string{{"content", "content_base64"}}, Destructive: true, Created: created{arg: "key", delete: "s3_rm"}, Nameless: "an object key may hold spaces anywhere: S3 takes any UTF-8", NoCompletion: map[string]string{"key": noCompleteS3Key}},
		"s3_rm":            {Destructive: true, Delete: deleteTarget{arg: "key", parent: "bucket", what: "object", whRU: "объект"}, NoCompletion: map[string]string{"key": noCompleteS3Key}},
		"s3_bucket_create": {Created: created{arg: "bucket", delete: "s3_bucket_delete"}, CreateName: createName{args: []string{"bucket"}, rule: "bucketNameRe and the S3 client's rule"}},
		"s3_bucket_delete": {Delete: deleteTarget{arg: "bucket", what: "bucket", whRU: "бакет"}},
		// Stack jobs.
		// The names of the fields a manifest of stack_plan has and its type
		// does not: the caller's text, which a manifest a cloned repository
		// brings may write (D108; «Риск», 186, У8).
		"stack_plan": {Admission: projectRequired, Untrusted: untrustedAnswer{fields: []string{"unknown_fields", "error", "vm", "s3", "existing_jobs"}}},
		// The steps of the job in the question of stack_apply: the names and
		// the values of a manifest, the caller's text a cloned repository may
		// bring, as stack_plan's. The job's error and the details of its steps
		// carry what a step's tool and operation answered: the service's text
		// (Astra, #1762).
		"stack_apply": {Admission: projectFromJob, IntentListTool: stackStatusTool, IDArgs: []idArg{{name: "job_id", why: whyLocal}}, NoCompletion: map[string]string{"job_id": noCompleteJob}, Untrusted: untrustedAnswer{fields: []string{"preview", "error", "details", "outputs"}}},
		// The job's error and the details of its steps, as in stack_apply.
		"stack_status":  {Admission: projectFromJob, Untrusted: untrustedAnswer{fields: []string{"error", "details", "outputs"}}, SideEffects: "advances the running stack: its next steps create the resources approved in stack_apply; on a --read-only server only shows it", IDArgs: []idArg{{name: "job_id", why: whyLocal}}, NoCompletion: map[string]string{"job_id": noCompleteJob}},
		"stack_destroy": {Admission: projectFromJob, IntentListTool: stackStatusTool, Destructive: true, SettleRequiresProvenOwner: true, DurableTeardown: true, IDArgs: []idArg{{name: "job_id", why: whyLocal}}, NoCompletion: map[string]string{"job_id": noCompleteJob}, Untrusted: untrustedAnswer{fields: []string{"resources"}}},
	}
}

// Shared reasons for Decl.NoCompletion on reference arguments that have no
// single parentless list tool to complete from.
const (
	noCompleteOperation   = "returned by the write that started the operation: no tool lists operations"
	noCompleteJob         = "returned by stack_plan: no tool lists stack jobs"
	noCompletePlan        = "returned by deploy_plan: no tool lists saved plans"
	noCompleteK8sNodePool = "k8s_nodepools requires cluster_id, which Tab has no value for"
	noCompleteDNSRecord   = "dns_records requires zone_id, which Tab has no value for"
	noCompleteS3Key       = "s3_ls requires bucket, which Tab has no value for"
	noCompleteNoList      = "no tool lists this resource"
)

// opOwnFields are the fields evo adds to an operation it passes on whole
// (cert_operation): its time, its hint and details for a quota, the step
// that waits on — evo's words, not the service's («Риск» 293-1).
// opReadUntrusted is what the read of an operation answers from the
// cloud: its error as the service words it, the id it names its resource
// by (resource_id or resourceId, as the service spells it) — «Риск»,
// conclusion 312, 312-2 — and the id of the operation itself, as the
// service sent it, not the operation_id of the call (Астра, #2336) — and
// its times, as the service spells them: the service's text too (release
// audit rc.1, A19-31).
var opReadUntrusted = untrustedAnswer{fields: []string{"error", "id", "resource_id", "resourceId",
	"createdAt", "created_at", "updatedAt", "updated_at"}}

var opOwnFields = []string{"details", "elapsed_note", "elapsed_sec", "hint", "next_args", "next_tool", "note", "still_running"}
