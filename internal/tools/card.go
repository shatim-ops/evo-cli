// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)

// GroupCard is the card of a tool group for an agent (#515, option A,
// layer B): every tool of the group with its command, what it does, where
// its ids come from, what a create makes and what deletes it, and what to
// wait with — all from the registry's declarations (Decl.Created,
// Decl.Delete, Decl.IDArgs, the group's operation tool), so it cannot drift
// from the code — and the group's notes (cardNotes). English, as the rules
// of the evo skill it goes with; the form of consent is said there, once.
// false for a group that is not.
func GroupCard(group string) (string, bool) {
	return New(nil).GroupCard(group)
}

// GroupCard includes tools mounted in this registry only.
func (r *Registry) GroupCard(group string) (string, bool) {
	return r.groupCard(group, true, r.served, false)
}

// cardLimit is the bytes a card may take: it is read into the context of
// an agent, and the notes of a group are a line each, not a manual.
const cardLimit = 6000

// groupCard is the card of group for a terminal (the command, docs) or for
// a client of the MCP server, which has none: the same rows of the
// registry, without the commands and the pointers to `evo …` — the answer
// of a server does not name the way around that server's limits («Риск»,
// conclusion 160). served, when the server serves a part of the tools
// (--toolsets, --read-only), marks each tool it does not serve.
// bound, a server bound to its projects (--allow-project), answers a
// repeat of a delete NOT_FOUND (H9): the card says so.
func (r *Registry) groupCard(group string, terminal bool, served func(string) bool, bound bool) (string, bool) {
	var rows, filters []string
	var groupHelp string
	missing := false
	for _, t := range r.Tools() {
		if t.Group != group {
			continue
		}
		if t.Decl.External {
			if served != nil && !served(t.Name) {
				continue
			}
			groupHelp = t.Decl.GroupHelpEN
		}
		if terminal {
			rows = append(rows, fmt.Sprintf("| `%s` | `%s` | %s | %s |", t.Name, t.cliCommand(), cardDoes(t, bound), cardIDs(t)))
		} else {
			name := "`" + t.Name + "`"
			if served != nil && !served(t.Name) {
				name += " (not on this server)"
				missing = true
			}
			rows = append(rows, fmt.Sprintf("| %s | %s | %s |", name, cardDoes(t, bound), cardIDs(t)))
		}
		if f := ListFilters(t); f != nil {
			filters = append(filters, "`"+t.Name+"` — "+strings.Join(f, ", "))
		}
	}
	if len(rows) == 0 {
		return "", false
	}
	if served != nil && !missing {
		// The other columns, the filters and the notes name tools of other
		// groups (deleted with destroy, ids from image_list): a server of
		// this group alone may lack them (FB19I-25).
		missing = namesUnserved(r, served, append(append(rows, filters...), cardNotesFor(group, terminal)...))
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# evo: the `%s` group\n\n", group)
	if groupHelp != "" {
		b.WriteString(groupHelp + "\n\n")
	}
	if terminal {
		fmt.Fprintf(&b, "<!-- Generated from the tool registry of evo: 'evo agent skill --group %s' prints it. -->\n\n", group)
		fmt.Fprintf(&b, "%d tools. Consent, exit codes and untrusted answers: the rules of the `evo` skill. "+
			"The arguments of a tool: `evo tools describe <tool> --json`.\n\n", len(rows))
		b.WriteString("| Tool | Command | Does | Ids from |\n|---|---|---|---|\n")
	} else {
		fmt.Fprintf(&b, "%d tools. Consent and untrusted answers: the description of each tool; its arguments: tools/list. "+
			"A card is not a preview and no ground for confirmed=true.\n\n", len(rows))
		if missing {
			b.WriteString("What this server serves is the person's choice: a tool that is not on this server is not to be reached another way. " +
				"Tools named in the other columns may be absent too: tools/list is what this server has.\n\n")
		}
		b.WriteString("| Tool | Does | Ids from |\n|---|---|---|\n")
	}
	b.WriteString(strings.Join(rows, "\n") + "\n")
	if _, ok := r.Lookup(group + "_operation"); ok {
		fmt.Fprintf(&b, "\nA change of this group that answers an `operation_id` runs on: wait for it with `%s_operation` "+
			"and its `wait_seconds`, not by polling a list.\n", group)
	}
	if len(filters) > 0 {
		// One line: the vocabulary is the skill's (listSpecs).
		rule := " (the rule of the `evo` skill)"
		if !terminal {
			rule = ""
		}
		fmt.Fprintf(&b, "\nFilters of the lists%s: %s.\n", rule, strings.Join(filters, "; "))
	}
	if notes := cardNotesFor(group, terminal); len(notes) > 0 {
		b.WriteString("\n## Notes\n\n- " + strings.Join(notes, "\n- ") + "\n")
	}
	return b.String(), true
}

// toolName is a name in backquotes, as a card writes a tool's.
var toolName = regexp.MustCompile("`([a-z0-9_]+)`")

// namesUnserved reports a tool of the registry named in lines that the
// server does not serve.
func namesUnserved(r *Registry, served func(string) bool, lines []string) bool {
	for _, line := range lines {
		for _, m := range toolName.FindAllStringSubmatch(line, -1) {
			if _, ok := r.Lookup(m[1]); ok && !served(m[1]) {
				return true
			}
		}
	}
	return false
}

const networkRetryCard = "An empty list immediately after an interruption does not prove that creation failed. " +
	"Send `retry_confirmation` only after the person explicitly approves one additional send."

// cardNotes are what the declarations of a group cannot say: the limits of
// the platform its calls meet and the order of its calls, a short line
// each (D68: the facts of the scenario skills, which leave the product). A
// fact without which a call is wrong or dangerous is the tool's description
// instead; a recipe of a task is neither.
var cardNotes = map[string][]string{
	"dns": {"After an interrupted `dns_record_create`, check `dns_records` with the original `zone_id`, name and record type. " + networkRetryCard},
	"vpc": {
		"After an interrupted `vpc_route_create`, check the destination CIDR in `vpc_routes` for the original `vpc_id`. " + networkRetryCard,
		"`release_floating_ip` and `vpc_route_delete`: live resource asks for consent (1 DELETE); `deleting` returns `status=deleting` (`already_deleting=true`, 0 DELETE, no prompt); `deleted` or absent returns `already_deleted` (0 DELETE, no prompt).",
	},
	"snat": {"After an interrupted `snat_create`, check the gateway name, Public sNAT type and zone ID with `snat_list`. " + networkRetryCard},
	"vm": {
		"`provision` creates a bare VM. For docker-compose: use 'deploy'.",
		"Keep the same working directory across calls. Preserve state_dir (key, state) for this VM.",
		"Give the owner the relative `access_file` path when present and do not read the password file. Over HTTP, supply the owner’s public SSH key in the image’s key field.",
		"`provision` fills SSH key, VM name, login and password, refuses missing image/region or undeclared `image_metadata`, and opens `ports` in the zone's shared security group (omitted `cidr` opens to the whole internet; `destroy` deletes evo's rules).",
		"`provision` `wait`: omitted returns `creating` after ~45 s over MCP and waits in CLI; `wait=false` returns `creating` at once; `wait=true` waits for VM start (may exceed the client's tool timeout).",
		"`vm_get` returns the VM’s reported flavor ID and name. By UUID, light=true takes one VM read on an unrestricted server. Consult not_checked for skipped network details.",
	},
	"disk": {
		"`disk_get` takes a disk_id UUID. It reads one disk card, after checking project membership on a restricted server. Missing facts appear in not_checked. A reported false flag and an empty vms list are known values.",
		"`disk_delete`: live disk asks for consent (1 DELETE); `deleting` returns `status=deleting` (`already_deleting=true`, 0 DELETE, no prompt); `deleted` or absent returns `already_deleted` (0 DELETE, no prompt).",
	},
	"stack": {"`access_files` lists local VM access files by step. Give these paths to the owner and do not read the password files. Poll `stack_status` with the same job ID to recover them."},
	"auth": {
		"`history` outcomes: created, deleted, already_deleted, changed, error, unknown, found, not_found. `retired_through`, when set, is the last day pruned (90 days, 64 MB): of it and before only what is live is kept.",
		"`history` with `check` writes nothing. `would_close`: a read by id with the call's key answers «not found» — removed, or this key no longer sees it. For PostgreSQL and Redis, a matching cluster in ERASED or DELETED is omitted from `live`; `checked.gone` counts the reads that found that state. `check_result: cleanup_unconfirmed` keeps a partial destroy in `live`: a floating IP may still be billed or a port rule may still be open. Check the floating IP and rules listed in the destroy result for that VM. Follow its cleanup hint with the person's approval. If a local receipt is required, ask the person to check it in the original state directory. Other values: `there`, `read_failed` (403, 429, 5xx: not checked), `other_key` (check with that key), `no_key`, `no_read_by_id` (read it with the tool of `check`), `not_by_id` (an outcome not known: read by the name), `no_project`, `in_parent`, `too_new` (made under 10 minutes ago), `later_line`, `over_budget` (call again).",
	},
	"ca": {
		"`ca_start` resumes billing while the app runs.",
		"A Container App's `name` is an RFC 1123 label: lowercase letters, digits and '-', 1-63 characters.",
	},
	"deploy": {
		"In a `deploy` preview, `port_rules` is an object with `status`, `source`, `rules` and `lines`. A checked rule names its action and cleanup outcome when reused. Only `status: not_checked` adds `reason`. Check in order for `project_boundary`, `invalid_vm_state` (destroying or error) and `compose_unreadable`. No published ports or an accessible update without a recorded group gives `not_applicable`. Otherwise check for `missing_parameters`, then `auth_or_permission` or `cloud_read_failed`. Never infer open ports from an unchecked preview. In a `destroy` preview by `vm_id` or `name`, `port_rules` remains an array of strings describing rules to delete or keep.",
		"`deploy` reaches the VM over SSH: outbound port 22 must be open from the machine evo runs on.",
		"`deploy` refuses the compose file of another deployment of its directory; the VM is `evo-<project_name>`: the project name of evo's configuration, else the directory's name.",
		"One `deploy` at a time in a directory: another answers `STATE_LOCKED`; wait for the first.",
		"The defaults of `deploy_plan` (flavor, zone, image) come from evo's configuration; the plan names what it picked (`auto` sizes by `cpu`/`ram_gb`/`disk_gb`, `manual` takes `flavor`/`zone`/`image`/`disk_type`). With `compose_file`, Astra, Alt and RED OS are refused; required `image_metadata` from `image_get` must be supplied. Opening `ports` without `cidr` opens them to the whole internet in the zone's shared security group.",
		"For `deploy_apply`, give the owner the relative `access_file` path when present and do not read the password file. Over HTTP, supply the owner’s public SSH key in `deploy_plan` (`ssh_key` or an image public-key metadata field). `wait=false` returns `creating` at once; `wait=true` waits for VM start (may exceed the client's tool timeout).",
		"`destroy` answers status `partial` (an error) when Cloud.ru accepted the deletion but did not confirm it, and over MCP `deleting` with `next_tool` when it still runs at ~45 s.",
	},
	"image": {
		"`image_create` takes a detached disk: one still attached to a stopped VM answers `invalid_disk_state_to_create_image`.",
		"An image builds at about 0.7 GB a minute.",
		"An entry of `image_create`'s `image_metadata` (the write schema, not `image_get`'s): `field_type` is public_key, linux_password, linux_login, hostname or flag; public_key and linux_password in one `mandatory_group` (`authentication`) let either give access.",
		"Keep an image's `description` to the product, its pinned version and digest: legal text belongs in the Marketplace listing.",
	},
	"k8s": {
		"A new cluster has no workers. Add a pool with `k8s_add_nodepool` before scheduling pods. A 503 'no healthy upstream' from the node pool service can be transient. Check `k8s_nodepools` before retrying.",
		"A cluster reaches the internet only through a public SNAT gateway in the nodes' zone (`snat_create`): without one images and charts are not pulled, pods stay in ImagePullBackOff.",
		"A chart needs nodes of its size: monitoring stacks want nodes of 8 GB or more.",
		"An addon is ready when its pods are Running and Ready; the pods of a Job (e.g. cert-manager-startupapicheck) end Completed.",
		"Cloud.ru substitutes {{clusterID}}, {{clusterName}}, {{productInstanceID}}, {{nodeCIDR}} and {{serviceCIDR}} in the `config` of `k8s_add_addon`; the API installs an addon by app version and picks the addon_version itself.",
	},
	"kafka": {
		"evo has no tools for topics and users: the console makes them.",
	},
	"pg": {
		"A cluster made with `no_backup` refuses `pg_backup_create` and `pg_backups` with 'backup disabled'.",
		"The cost in the preview of `pg_create` is an estimate by the tariff of its date (`cost_note`), not a bill; the rates are on `tariff_url`.",
		"A zone with no capacity refuses `pg_create` with `API_RATE_LIMITED` (`ResourceExhausted`): later or another zone (`subnet_id`), not the same call in a loop.",
		"A cluster in FAILED cannot be deleted through the API: the answer is an error with `resource_status` and a hint (the console, Cloud.ru support), not a success; a repeat changes nothing.",
		"`pg_backups` of a deleted cluster answers an error.",
	},
}

// Surface-specific notes avoid pointing MCP clients to terminal commands
// while keeping CLI cards explicit about local-only verification commands.
var terminalCardNotes = map[string][]string{
	"deploy": {
		"`status` reports only the local deployment record and live VM state, not whether the deployed Compose app answers HTTP requests. To verify HTTP/TCP responses, run the local-only `evo verify` command or probe the VM's public IP and exposed ports from the operator's machine.",
	},
}

var mcpCardNotes = map[string][]string{
	"deploy": {
		"`status` reports only the local deployment record and live VM state, not whether the deployed Compose app answers HTTP requests. MCP has no HTTP probe tool (unlike the local verify command in the CLI): ask the person to verify HTTP responses from their machine against the VM's public IP and exposed ports.",
	},
}

func cardNotesFor(group string, terminal bool) []string {
	notes := append([]string(nil), cardNotes[group]...)
	if terminal {
		notes = append(notes, terminalCardNotes[group]...)
	} else {
		notes = append(notes, mcpCardNotes[group]...)
	}
	return notes
}

// cardDoes is what a tool does, as the declarations say it.
func cardDoes(t Tool, bound bool) string {
	if t.Decl.Embedded {
		op := t.Decl.Op
		if !t.Mutating {
			return "reads"
		}
		text := op.DescriptionEN
		if op.DeleteOperation != "" {
			text += " Delete with `" + op.DeleteOperation + "`."
		}
		if op.MutationKind != "" {
			text += " " + op.EffectsEN
		}
		return strings.ReplaceAll(text, "|", `\|`)
	}
	if t.Decl.External && t.Description != "" {
		return strings.ReplaceAll(t.Description, "|", `\|`)
	}
	if c := t.Decl.Created; c.declared() {
		var parts []string
		switch {
		case c.id != "":
			parts = append(parts, "id in `"+c.id+"`")
		case c.arg != "":
			parts = append(parts, "known by its `"+c.arg+"`")
		case c.none != "":
			parts = append(parts, c.none)
		}
		if c.list != "" {
			parts = append(parts, "found with `"+c.list+"`")
		}
		if c.delete != "" {
			parts = append(parts, "deleted with `"+c.delete+"`")
		}
		return "creates: " + strings.Join(parts, "; ")
	}
	if t.Decl.Delete.arg != "" {
		if bound {
			// alreadyDeleted on a server bound to its projects (H9).
			return "deletes; a repeat answers `NOT_FOUND`"
		}
		return "deletes; a repeat answers `already_deleted`"
	}
	switch {
	case IsSensitive(t):
		return "reveals a secret"
	case HasSideEffects(t):
		return t.Decl.SideEffects
	case t.Mutating:
		if t.Decl.Irreversible {
			return "changes (irreversible)"
		}
		return "changes"
	}
	return "reads"
}

// cardIDs are where the id arguments of a tool come from: "`arg` ← `list`".
func cardIDs(t Tool) string {
	var out []string
	for _, a := range t.Decl.IDArgs {
		listTool := a.listTool
		if listTool == "" && a.kind != nil {
			listTool = a.kind.listTool
		}
		if listTool != "" {
			out = append(out, "`"+a.name+"` ← `"+listTool+"`")
		}
	}
	return strings.Join(out, ", ")
}

// handleAgentSkill answers the card of a tool group, or the groups: the
// registry's own declarations, read with no engine and no request.
func (r *Registry) handleAgentSkill(ctx context.Context, args map[string]any) (string, bool) {
	group := strings.TrimSpace(stringArg(args, "group"))
	if group == "" {
		type row struct {
			Name     string `json:"name"`
			Tools    int    `json:"tools"`
			OnServer *int   `json:"on_server,omitempty"`
		}
		groups := r.Groups()
		rows := make([]row, 0, len(groups))
		for _, g := range groups {
			x := row{Name: g}
			on := 0
			for _, t := range r.tools {
				if t.Group != g {
					continue
				}
				x.Tools++
				if r.served == nil || r.served(t.Name) {
					on++
				}
			}
			if r.served != nil {
				x.OnServer = &on
			}
			rows = append(rows, x)
		}
		return toJSON(map[string]any{"groups": rows}), false
	}
	// The command prints the card of a terminal; the server answers the
	// one without it.
	card, ok := r.groupCard(group, callerOf(ctx) != nil, r.served, r.projectBound)
	if !ok {
		return errResult(clierrors.New(clierrors.CodeUsage,
			i18n.T("unknown group", "неизвестная группа"),
			i18n.Tf("Groups: %s.", "Группы: %s.", strings.Join(r.Groups(), ", ")))), true
	}
	return toJSON(map[string]any{"group": group, "skill": card}), false
}
