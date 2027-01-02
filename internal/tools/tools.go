// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	crand "crypto/rand"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"maps"
	"net/http"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/compose"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/confirm"
	"github.com/shatim-ops/evo-cli/internal/deployplan"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/floatingip"
	"github.com/shatim-ops/evo-cli/internal/gateway"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/images"
	"github.com/shatim-ops/evo-cli/internal/mk8s"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/pager"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/sgrules"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// untrustedOutputNote ends the description of every tool whose answer
// carries what a workload or a stored object wrote (container and app logs,
// kubectl output, helm notes, S3 objects): text there may be a prompt
// injection aimed at the agent (security audit 19.10, SEC-4).
const untrustedOutputNote = gateway.UntrustedOutputNote
const untrustedOutputNoteRU = gateway.UntrustedOutputNoteRU

// registerTools returns the static tool specifications (schemas and descriptions).
func registerTools() []Tool {
	return []Tool{
		{
			Name:        "deploy",
			Description: "Deploy the local compose project to a VM evo-<project_name> (billed) with public IP; uploads the compose files over SSH. Ports open from cidr in the zone's shared security group. Works in evo's directory (MCP: server's). Updates ask (compose_changed). Pass preview_token.",
			InputSchema: objSchema(map[string]any{
				"compose_file":  strProp("docker-compose.yml"),
				"flavor":        strProp("'auto'"),
				"region":        strProp("Zone UUID"),
				"project_id":    uuidProp("Project."),
				"image_id":      uuidProp("Image."),
				"image":         strProp("Ubuntu or Debian (no Astra/Alt/RED OS)"),
				"disk_size":     atLeast(0, intProp("GB (def 10/min_disk)")),
				"force":         boolProp("Redeploy"),
				"cidr":          cidrProp(portsCidrDesc),
				"compose_hash":  strProp("Hash"),
				"preview_token": strProp("Pass with confirmed=true"),
				"confirmed":     confirmedProp(),
			}),
		},
		{
			Name:        "provision",
			Description: "Provision a bare VM. Public floating IP/no_public_ip. name/UUID. access_file for the owner.",
			InputSchema: objSchema(map[string]any{
				"name":       strProp("Name"),
				"flavor":     strProp("smallest lowcost, not free-tier"),
				"region":     strProp("AZ"),
				"project_id": uuidProp("Project ID"),
				"image":      strProp("Image"),
				"image_id":   uuidProp("Image ID"),
				"image_metadata": map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"},
					"description": "Image metadata"},
				"ports": map[string]any{"type": "array", "items": map[string]any{"type": "string"},
					"description": "Ports"},
				"cidr":         cidrProp("0.0.0.0/0"),
				"disk_size":    atLeast(0, intProp("GB")),
				"subnet_id":    strProp("UUID or name"),
				"no_public_ip": boolProp("No public IP"),
				"confirmed":    confirmedProp(),
				"wait":         boolProp("false: async"),
				continuedVMArg: uuidProp(continuedVMDesc),
			}),
		},
		{
			Name:        "status",
			Description: "Current deployment from the local state: VM id, public IP, flavor, region, health, ports. Read-only. One GET (up to 8 s) adds cloud_checked, cloud_state, vm_name, zone_name and flavor_name. On 404, not_found_in_cloud=true and destroy cleans up the record. A missing or mismatched VM ID returns API_ERROR. Other refresh failures keep the local record with cloud_error and cloud_reason.",
			InputSchema: objSchema(map[string]any{
				"refresh": boolPropTrue("Ask the cloud for the VM's live state (default: true). false: local state only, no API call."),
			}),
		},
		{
			Name:        "list",
			Description: "List all recorded deployments for this project (VM IP, status, flavor, creation time). Reads local state; no API call.",
			InputSchema: objSchema(nil),
		},
		{
			Name:        "vm_get",
			Description: "Read a live VM by UUID or name: state, private and public IPs, interfaces, flavor_id and flavor_name. The full card adds security groups, allowed address pairs and subnets. With light=true, a UUID takes one VM GET after project admission. not_checked explains skipped network fields and missing flavor data. diagnose=true reads group rules and returns checks, internet exposure, sources of port 22 and a VM/network health result (ok, problem or incomplete). Missing flavor data does not affect that result.",
			InputSchema: objSchema(map[string]any{
				"vm_id":    strProp("VM UUID from vm_list; required unless name is given."),
				"name":     strProp("VM name (alternative to vm_id)."),
				"light":    boolProp("Read the VM card only. Incompatible with diagnose=true."),
				"diagnose": boolProp("Read group rules and report VM and network health."),
			}),
		},
		{
			Name:        "vm_history",
			Description: "Read the platform's Compute Tasks history for one VM UUID in the current project, including after deletion. Each task has an ID, action, state and creation time. A failed or inconsistent later page returns the verified rows with partial=true. Visibility depends on the key. Offset pagination can change while tasks arrive.",
			InputSchema: objSchema(map[string]any{"vm_id": uuidProp("VM UUID (from vm_list or the result of provision).")}, "vm_id"),
		},
		{
			Name:        "vm_console",
			Description: "Where a human opens the console of one VM, by vm_id or name: state, serial_ready and console_available (true only while the VM is running; a condition, not a promise that the console opens). The console opens in the Cloud.ru web console after the person signs in; evo does not open it, hand out a console link or connect to the VM, and an agent has no use for the page. A stopped VM is someone's decision: starting it is vm_start, charged, and the person's call.",
			InputSchema: objSchema(map[string]any{
				"vm_id": uuidProp("VM UUID (from vm_list). vm_id or name is required."),
				"name":  strProp("VM name (alternative to vm_id); two VMs of the name are refused with both ids."),
			}),
		},
		{
			Name:        "vm_start",
			Description: "Start a stopped VM (power_on) and wait until it is running. The preview names the VM and its state. Already running: already_running, no question. Starting: waited for, no second command. A repeat that must send the command asks again. At the time limit of an MCP call the answer is status starting with next_tool: call it to go on waiting. A running VM is charged for its flavor.",
			InputSchema: objSchema(map[string]any{
				"vm_id":     uuidProp("VM UUID (from vm_list). vm_id or name is required."),
				"name":      strProp("VM name (alternative to vm_id)."),
				"confirmed": confirmedProp(),
			}),
		},
		{
			Name:        "vm_stop",
			Description: "Stop a running VM (power_off) and wait until it is stopped: the VM and what runs on it stop answering until vm_start, and unsaved data in memory may be lost. The preview names the VM, its state and the downtime. Already stopped: already_stopped, no question. Stopping: waited for, no second command. A repeat that must send the command asks again. At the time limit of an MCP call the answer is status stopping with next_tool. Do not stop the VM this server runs on. A stopped VM may stay billable: tariff_url.",
			InputSchema: objSchema(map[string]any{
				"vm_id":     uuidProp("VM UUID (from vm_list). vm_id or name is required."),
				"name":      strProp("VM name (alternative to vm_id)."),
				"confirmed": confirmedProp(),
			}),
		},
		{
			Name:        "vm_reboot",
			Description: "Reboot a running VM (reboot) and wait until it runs again: the VM and what runs on it do not answer meanwhile, and unsaved data in memory may be lost. The preview names the VM, its state and the downtime. Every call reboots the VM again and asks first. A VM that is rebooting is waited for and no command is sent; a stopped one is refused with vm_start as the step. At the time limit of an MCP call the answer is status rebooting with next_tool vm_get; reboot_accepted means the platform took the command and evo did not see the state change. Do not reboot the VM this server runs on.",
			InputSchema: objSchema(map[string]any{
				"vm_id":     uuidProp("VM UUID (from vm_list). vm_id or name is required."),
				"name":      strProp("VM name (alternative to vm_id)."),
				"confirmed": confirmedProp(),
			}),
		},
		{
			Name:        "vm_resize",
			Description: "Change the flavor (configuration) of a VM and wait until it has it: a running VM stays running, a stopped one stopped; evo does not stop or start it. Before the question evo reads the VM and the project's flavors: an unknown flavor or one not given in the VM's zone is refused. The preview names both flavors (vCPU, RAM, CPU share, GPU, spot) and the price class with tariff_url. On the flavor already: already_resized, no question. Updating to it: waited for, no second change. At the time limit of an MCP call the answer is status resizing with next_tool.",
			InputSchema: objSchema(map[string]any{
				"vm_id":     uuidProp("VM UUID (from vm_list). vm_id or name is required."),
				"name":      strProp("VM name (alternative to vm_id)."),
				"flavor":    strProp("Flavor name or UUID to change to (from list_flavors)."),
				"confirmed": confirmedProp(),
			}, "flavor"),
		},
		{
			Name:        "vm_list",
			Description: "List the project's VMs from the LIVE API: id, name, state, availability zone and creation time. Read-only. For IPs and interfaces of one VM use vm_get. Unlike 'list' (local deployment records of this directory), this shows every VM in the project.",
			InputSchema: objSchema(nil),
		},
		{
			Name:        "logs",
			Description: "Retrieve container logs from the deployed VM via 'docker compose logs' over SSH.",
			InputSchema: objSchema(map[string]any{
				"service": strProp("Filter by a single compose service name (default: all services)."),
				"tail":    intProp("Number of recent log lines to return (default: 100, 0 = all)."),
			}),
		},
		{
			Name:        "destroy",
			Description: "Permanently delete a VM and all data on it. No arguments: the current local deployment; else vm_id or name (a name several VMs share is refused: pass vm_id). In MCP, confirm an existing VM by vm_id from the preview (confirmed=true with name alone returns USAGE; a missing target returns already_deleted, or NOT_FOUND on a server with --allow-project, with no DELETE). The preview names the VM, its floating IP and the port rules evo opened for it (from any folder); they go too, unless a local deployment still needs the port: a VM of another folder relying on one loses it. A rule not deleted is reported and retried by the next destroy. Status partial or deleting: the IP, the rules and the record stay until destroy is called again.",
			InputSchema: objSchema(map[string]any{
				"vm_id":      uuidProp("VM UUID."),
				"name":       strProp("VM name (instead of vm_id)."),
				"confirmed":  confirmedProp(),
				"release_ip": boolPropTrue("Also release the VM's floating IP (default: true)."),
			}),
		},
		{
			Name:        "list_zones",
			Description: "List available Cloud.ru availability zones (UUID + name). Use a zone UUID as the 'region' argument for deploy or provision.",
			InputSchema: objSchema(nil),
		},
		{
			Name: "image_list",
			Description: "Search the VM image catalogue: OS images (type public), Marketplace products (marketplace), the project's own images (private). " +
				"Images ready in no zone or that the project cannot use are hidden unless all=true (then with available_in_project=false). " +
				"Rows {id, name, display_name, type, zones_ready, min_disk_gb}. Next: image_get for the fields a VM from the image needs.",
			InputSchema: imageListSchema(),
		},
		{
			Name:        "marketplace_list",
			Description: marketplaceListDescription,
			InputSchema: marketplaceListSchema(),
		},
		{
			Name:        "list_images",
			Description: "List available Cloud.ru VM boot images (UUID + name). Use an image UUID as the 'image_id' argument for deploy or provision. Prefer image_list: it searches by name and answers compact rows.",
			InputSchema: objSchema(nil),
		},
		{
			Name:        "image_create",
			Description: "Image from detached bootable disk. Marketplace needs user_data_template and image_metadata. Poll image_get for ready=true.",
			InputSchema: objSchema(map[string]any{
				"name":               strProp("Unique image name."),
				"disk_id":            uuidProp("Disk UUID."),
				"display_name":       strProp("Console name."),
				"description":        strProp("At most 255 chars."),
				"zone":               strProp("Disk's zone name or UUID."),
				"min_cpu":            atLeast(0, intProp("Minimum vCPUs.")),
				"min_ram":            atLeast(0, intProp("Minimum RAM, GB.")),
				"min_disk":           atLeast(0, intProp("Minimum boot disk, GB (>= image size).")),
				"user_data_template": strProp("cloud-init template (Jinja)."),
				"image_metadata": map[string]any{
					"type":  "array",
					"items": map[string]any{"type": "object"},
					"description": "Buyer fields for user_data_template, each {name, display_name, display_position, field_type, ...}: " +
						"display_name and display_position required, id and is_required rejected.",
				},
				"confirmed": confirmedProp(),
			}, "name", "disk_id"),
		},
		{
			Name:        "fip_attach",
			Description: "Bind an existing FREE floating IP to a VM's primary interface, giving it a public address. Use when a VM has no public_ip — e.g. provisioning from a large custom image outran the wizard's wait and it returned before assigning one. Pick a free address from list_floating_ips.",
			InputSchema: objSchema(map[string]any{
				"fip":       strProp("Floating IP address (e.g. '203.0.113.10') or its UUID, from list_floating_ips."),
				"vm":        strProp("VM name or UUID to attach it to."),
				"confirmed": confirmedProp(),
			}, "fip", "vm"),
		},
		{
			Name:        "image_get",
			Description: "Get one VM image by name, display name or UUID (exact name, exact display_name, then a unique substring; several matches: USAGE with candidates[]). Returns the image, ready and zones_ready, fields[] — each image_metadata field with filled_by: evo (SSH key, VM name, login, random password), default, user (mandatory, evo cannot fill it) or none — and create{cli, tool, args}. An image the project cannot use: available_in_project=false, a note, no create. The icon and the cloud-init user_data_template only with full=true. Read-only. Also polls an image build until ready=true.",
			InputSchema: objSchema(map[string]any{
				"image":    strProp("Image name, display name or UUID (from image_list). image or image_id is required."),
				"image_id": uuidProp("Image UUID (from image_list); 'image' takes a name as well."),
				"full":     boolProp("Also return the SVG icon and the cloud-init user_data_template (large)."),
			}),
		},
		{
			Name:        "image_delete",
			Description: "Delete a VM image. Running VMs keep working, but no new VM can be created from it.",
			InputSchema: objSchema(map[string]any{
				"image_id":  uuidProp("Image UUID (from image_list)."),
				"confirmed": confirmedProp(),
			}, "image_id"),
		},
		{
			Name:        "deploy_plan",
			Description: "Read-only VM plan: size, image, zone, disk, cost (no license), plan_id. Show the person, then deploy_apply.",
			InputSchema: objSchema(map[string]any{
				"base_plan_id": planIDProp("Patch plan_id."),
				"product":      strProp("Product."),
				"mode":         strProp("auto or manual."),
				"cpu":          intProp("vCPUs."),
				"ram_gb":       intProp("RAM GB."),
				"disk_gb":      intProp("Disk GB (10)."),
				"ports":        map[string]any{"type": "array", "items": map[string]any{"type": "integer"}, "description": "Ports."},
				"cidr":         cidrProp("Default 0.0.0.0/0 (internet, shared SG)."),
				"name":         strProp("VM name."),
				"compose_file": strProp("Compose (Ubuntu/Deb)."),
				"external_ip":  boolProp("Public IP."),
				"flavor":       strProp("Flavor (manual)."),
				"zone":         strProp("Zone."),
				"image":        strProp("Image."),
				"disk_type":    strProp("Disk type."),
				"login":        strProp("Login."),
				"ssh_key":      strProp("SSH public key."),
				"image_metadata": map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"},
					"description": "Image fields."},
			}),
		},
		{
			Name:        "deploy_apply",
			Description: "Creates only the VM from a deploy_plan plan_id (STEP 2): a compose project goes through deploy. Own VM is adopted; another with the same name is refused (existing_id). While the plan is valid, if floating IP choice changes or preview expires (15m TTL), returns confirmation_required with updated preview and preview_token (+ vm_id if VM already created): get new approval and retry with preview_token. If the plan expired, run deploy_plan again. Returns vm_id, public_ip, ssh or access_file; if still creating after ~45s (MCP), repeat with next_args.",
			InputSchema: objSchema(map[string]any{
				"plan_id":      planIDProp("plan_id from deploy_plan."),
				"confirmed":    confirmedProp(),
				"wait":         boolProp(waitDesc),
				continuedVMArg: uuidProp(continuedVMDesc),
			}, "plan_id"),
		},
		{
			Name:        "list_flavors",
			Description: "VM flavors (name, vCPU, RAM, free-tier flag) with a monthly cost estimate each, and what the catalogue says beyond the size: cpu_share (the guaranteed share of a vCPU: 1:1 — 100%, 1:3 — 30%, 1:10 — 10%), gpu, spot (interruptible), zones (where a VM can be created; empty when the catalogue names zones and none is open). A key the catalogue does not send is left out. The filters keep only the flavors whose catalogue entry says so. A flavor's name is the 'flavor' argument of deploy_plan.",
			InputSchema: objSchema(map[string]any{
				"cpu":   atLeast(1, intProp("Only flavors with this many vCPUs.")),
				"ram":   atLeast(1, intProp("Only flavors with this RAM, GB.")),
				"share": strProp("Only flavors with this guaranteed share of a vCPU, as the catalogue writes it: 1:1, 1:3, 1:10."),
				"zone":  strProp("Only flavors a VM can be created with in this zone (a name of list_zones)."),
				"gpu":   boolProp("true: only flavors with a GPU; false: only flavors without one."),
				"spot":  boolProp("true: only spot (interruptible) flavors; false: only the others."),
			}),
		},
		{
			Name:        "list_disk_types",
			Description: "List available Cloud.ru disk types (UUID + name, e.g. SSD/HDD) and, when the catalogue names them, min/max_size_gb, free_tier, zones, speed_limits. Use a name as the 'disk_type' argument for deploy_plan in manual mode.",
			InputSchema: objSchema(nil),
		},
		{
			Name:        "list_subnets",
			Description: "List Cloud.ru subnets with their UUID, name, zone and, when available, CIDR and DNS servers.",
			InputSchema: objSchema(nil),
		},
		{
			Name:        "subnet_create",
			Description: "Create a free subnet: a private IPv4 network in one zone of a VPC. Refused before the question: a name or a network the VPC already has, a VPC not in the project.",
			InputSchema: objSchema(map[string]any{
				"name":                 strProp("Subnet name: a Latin letter first, then letters, digits, '.', '-', '_'."),
				"cidr":                 cidrProp("Network with a mask /8../29, e.g. 10.10.0.0/24."),
				"vpc_id":               uuidProp("VPC UUID (default: the project's default VPC)."),
				"zone":                 strProp("Zone name, e.g. 'ru.AZ-1' (default: the configured region)."),
				"availability_zone_id": uuidProp("Zone UUID, instead of zone."),
				"routed_network":       boolPropTrue("Routed (default true); false: isolated."),
				"dns_servers":          map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "DNS server IPv4 addresses; none: names do not resolve on its VMs."},
				"description":          strProp("Description."),
				"confirmed":            confirmedProp(),
			}, "name", "cidr"),
		},
		{
			Name:        "subnet_delete",
			Description: "Delete a subnet. Preview by name or UUID, then confirm with the UUID shown in target.id. A subnet still in use is refused before consent.",
			InputSchema: objSchema(map[string]any{
				"subnet_id": withMinLength(uuidProp("Subnet UUID (from list_subnets). Pass subnet_id or name.")),
				"name":      withMinLength(strProp("Unique name for preview. For hexadecimal or UUID-like names, use subnet_id.")),
				"confirmed": confirmedProp(),
			}),
		},
		{
			Name:        "list_security_groups",
			Description: "List Cloud.ru security groups (UUID, name, availability zone). Read-only. With rules=true each group carries its rules (id, direction, protocol, port range, source, description, state).",
			InputSchema: objSchema(map[string]any{
				"rules": boolProp("Also list each group's rules (one more API call per group)."),
			}),
		},
		{
			Name:        "list_floating_ips",
			Description: "List Cloud.ru floating IPs (address, state, whether available to attach, zone when the API names it). Read-only.",
			InputSchema: objSchema(nil),
		},
		{
			Name:        "list_interfaces",
			Description: "List project interfaces: IP (private for regular, public for direct_ip), floating IP, state, type, primary, vm, subnet, security groups. free is true/false/\"unknown\" (not_checked if vm omitted); check free==true in JSON. Read-only.",
			InputSchema: objSchema(nil),
		},
		{
			Name:        "interface_get",
			Description: "Read one project network interface by UUID: owner VM, free (true/false/\"unknown\"; not_checked when vm is omitted; check free==true in JSON for confirmed free), subnet, IP (private for regular, public for direct_ip), floating IP, type, primary, state, security groups, allowed address pairs. Read-only.",
			InputSchema: objSchema(map[string]any{"interface_id": withMinLength(uuidProp("Interface UUID (from list_interfaces)."))}, "interface_id"),
		},
		{
			Name:        "open_ports",
			Description: "Open inbound ports on a Cloud.ru security group (add ingress rules, tcp, from 0.0.0.0/0 by default). For web access, use e.g. 80,443. Pass the group name or UUID in 'security_group'. Skips ports already open. NOTE: security groups are shared per availability zone — opening a port affects every VM in that group; the preview says how many. A source that is the whole internet (shorter than /8) on a shared group is refused without allow_internet_on_shared_group. Each rule added is billable, price unknown.",
			InputSchema: objSchema(map[string]any{
				"security_group": strProp("Security group name (e.g. 'SSH-access_ru.AZ-2') or UUID (see list_security_groups)."),
				"ports":          map[string]any{"type": "array", "items": map[string]any{"type": "integer"}, "description": "Ports to open, e.g. [80,443]."},
				"protocol":       enumProp("Protocol: tcp (default) or udp.", "tcp", "udp"),
				"cidr":           cidrProp("Source CIDR (default 0.0.0.0/0 = anywhere): ask the person which source."),
				allowInternetArg: boolProp(allowInternetDesc),
				"confirmed":      confirmedProp(),
			}, "security_group", "ports"),
		},
		{
			Name:        "close_ports",
			Description: "Delete ingress rules for the given ports in a Cloud.ru security group (defaults: tcp, 0.0.0.0/0). Only rules of exactly that port, protocol and source go — one from before the task too: not an undo of open_ports. To close what an open_ports call added, pass only the ports of its opened, with its protocol and cidr. Ports with no such rule are already closed (already_deleted when none is open; NOT_FOUND on a server with --allow-project). A zone's group is shared: every VM in it is affected. The last rule letting TCP 22 in to a group with a deployment of this folder is refused, the call whole, without allow_cut_ssh.",
			InputSchema: objSchema(map[string]any{
				"security_group": strProp("Security group: name or UUID (list_security_groups)."),
				"ports":          map[string]any{"type": "array", "items": map[string]any{"type": "integer"}, "description": "Ports to close."},
				"protocol":       enumProp("Protocol: tcp (default) or udp.", "tcp", "udp"),
				"cidr":           cidrProp(portsCidrDesc),
				"allow_cut_ssh":  boolProp("true to delete the last rule letting SSH in: the person decides, not the model."),
				"confirmed":      confirmedProp(),
			}, "security_group", "ports"),
		},
		{
			Name:        "sg_rule_create",
			Description: "Add one rule to a Cloud.ru security group: direction, protocol, ports and source (CIDR or another group; no default — ask the person). Preview: rule, group and affected VMs. Ingress from the whole internet on a shared group is refused without allow_internet_on_shared_group. Duplicate rule: already_exists. Billable, price unknown.",
			InputSchema: objSchema(map[string]any{
				"security_group": strProp("Name or UUID (list_security_groups)."),
				"direction":      enumProp("ingress or egress", "ingress", "egress"),
				"protocol":       enumProp("tcp or udp; icmp, any later", "tcp", "udp"),
				"ports":          strProp("Port or range: 443, 8000:8100."),
				"cidr":           cidrProp("Source CIDR (egress: destination)."),
				"remote_group":   strProp("Source group, name or UUID, instead of cidr."),
				"description":    strProp("Up to 255 chars"),
				allowInternetArg: boolProp(allowInternetDesc),
				"confirmed":      confirmedProp(),
			}, "security_group", "direction", "protocol", "ports"),
		},
		{
			Name:        "sg_rule_delete",
			Description: "Delete one rule of a Cloud.ru security group by its id (from list_security_groups with rules=true). The preview names the rule whole, the group and what stops getting through, and the other rules that still let that port in, with their source. A rule that is not there answers already_deleted with no question (NOT_FOUND on a server with --allow-project); a rule of another group is refused with the group it is in. The last rule that lets TCP 22 in to a group with a deployment of this folder is refused without allow_cut_ssh: evo and the person would lose SSH. evo does not know which rule this server itself is reached through: do not delete that one.",
			InputSchema: objSchema(map[string]any{
				"security_group": strProp("Security group name or UUID (see list_security_groups)."),
				"rule_id":        uuidProp("Rule UUID (list_security_groups with rules=true)."),
				"allow_cut_ssh":  boolProp("true to delete the last rule that lets SSH (TCP 22) in: the person decides, not the model."),
				"confirmed":      confirmedProp(),
			}, "security_group", "rule_id"),
		},
		{
			Name:        "k8s_list",
			Description: "List Managed Kubernetes (mk8s) clusters in the project (id, name, status). Read-only.",
			InputSchema: objSchema(nil),
		},
		{
			Name:        "k8s_get",
			Description: "Get a Managed Kubernetes cluster by id (full details incl. status). Read-only.",
			InputSchema: objSchema(map[string]any{"cluster_id": withMinLength(uuidProp("Cluster UUID (from k8s_list)."))}, "cluster_id"),
		},
		{
			Name:        "k8s_options",
			Description: "List available Kubernetes versions (by release channel), node flavors and zones for mk8s; a flavor's purpose (CONTROLPLANE/DATAPLANE) when named. Read-only. Use before k8s_plan in manual mode.",
			InputSchema: objSchema(nil),
		},
		{
			Name:        "k8s_plan",
			Description: "Preview Managed Kubernetes version, control-plane flavor, master count, subnet and service account. Show the plan to the person, then call k8s_create with the same args.",
			InputSchema: objSchema(map[string]any{
				"product":           strProp("What the cluster is for (names it)."),
				"name":              strProp("Cluster name, 3-60 (default k8s-<product>)."),
				"version":           strProp("Kubernetes version, e.g. v1.34.6 (default: newest STABLE)."),
				"flavor":            strProp("Control-plane flavor (k8s_options); overrides cpu/ram_gb."),
				"cpu":               atLeast(1, intProp("Control-plane vCPUs (default 2).")),
				"ram_gb":            atLeast(1, intProp("Control-plane RAM GB (default 4).")),
				"master_count":      intProp("Control-plane nodes: 1, 3 or 5 (default 1)."),
				"zone":              strProp("Zone name/UUID (default: subnet's, else platform's)."),
				"subnet_id":         strProp("Control-plane VIP subnet in zone: UUID or name (default: main)."),
				"cluster_sa_id":     uuidProp("Service-account UUID (default: agent's own)."),
				"kube_api_internet": boolPropTrue("Public kube-apiserver (default true)."),
			}),
		},
		{
			Name:        "k8s_create",
			Description: "STEP 2 for Managed Kubernetes: create the cluster resolved by k8s_plan, with the same args. Async: returns cluster_id and operation_id; the cluster takes about 10 min (poll k8s_get).",
			InputSchema: objSchema(map[string]any{
				"product": strProp("What the cluster is for."), "name": strProp("Cluster name."),
				"version": strProp("Kubernetes version."), "flavor": strProp("Control-plane flavor name."),
				"cpu": atLeast(1, intProp("Control-plane vCPUs.")), "ram_gb": atLeast(1, intProp("Control-plane RAM GB.")),
				"master_count": intProp("1, 3 or 5 (default 1)."), "zone": strProp("Zone name or UUID."),
				"subnet_id": strProp("Control-plane VIP subnet UUID or name, of the cluster's zone."), "cluster_sa_id": uuidProp("Cluster service-account UUID."),
				"kube_api_internet": boolPropTrue("Public kube-apiserver (default true)."),
				"confirmed":         confirmedProp(),
			}),
		},
		{
			Name:        "k8s_kubeconfig",
			Description: "Get the kubeconfig of a Managed Kubernetes cluster. With confirmed=true after the user approves, it obtains and embeds a service account OIDC bearer token (TTL ~1h): the raw Cloud.ru kubeconfig needs the 'cloudlogin' exec plugin. The answer holds that token: a secret — do not print it or pass it on. embed_token=false gives the raw one.",
			InputSchema: objSchema(map[string]any{
				"cluster_id":  uuidProp("Cluster UUID."),
				"network":     enumProp("NETWORK_TYPE_PUBLIC or NETWORK_TYPE_PRIVATE (default: cluster default).", "NETWORK_TYPE_PUBLIC", "NETWORK_TYPE_PRIVATE"),
				"confirmed":   confirmedProp(),
				"embed_token": boolPropTrue("Embed a static bearer token (default true)."),
			}, "cluster_id"),
		},
		{
			Name:        "k8s_delete",
			Description: "Permanently delete a Managed Kubernetes cluster. Async.",
			InputSchema: objSchema(map[string]any{
				"cluster_id": uuidProp("Cluster UUID."),
				"confirmed":  confirmedProp(),
				"wait":       boolProp(deleteWaitDesc),
			}, "cluster_id"),
		},
		{
			Name:        "k8s_upgrade",
			Description: "Irreversibly upgrade a billable Managed Kubernetes cluster control plane to an explicit version from versionUpgrade.availableVersions ('latest' is refused). Already on version answers already_upgraded; upgrading to same version returns progress. Async — returns operation_id: wait with k8s_operation.",
			InputSchema: objSchema(map[string]any{
				"cluster_id": uuidProp("Cluster UUID (from k8s_list)."),
				"version":    withMinLength(strProp("Explicit target Kubernetes version (from k8s_get versionUpgrade.availableVersions; 'latest' is refused).")),
				"confirmed":  confirmedProp(),
			}, "cluster_id", "version"),
		},
		{
			Name:        "k8s_operation",
			Description: "Poll a Managed Kubernetes async operation by id (from k8s_create, k8s_delete and the node pool changes). Returns {done, error, elapsed_sec, resource_status}. Read-only.",
			InputSchema: objSchema(map[string]any{
				"operation_id": uuidProp("Operation id, as the call that started it returned. Required."),
				"wait_seconds": opWaitProp(),
			}, "operation_id"),
		},
		{
			Name:        "k8s_nodepools",
			Description: "List node pools of one Managed Kubernetes cluster (name, state, desired/ready nodes). Read-only. The API has no list across clusters: get cluster_id from k8s_list.",
			InputSchema: objSchema(map[string]any{"cluster_id": uuidProp("Cluster UUID (from k8s_list). Required.")}, "cluster_id"),
		},
		{
			Name:        "k8s_nodepool_get",
			Description: "Read one node pool of Managed Kubernetes by its id: cluster (id and name), status, version, zone, scale (fixed: desired; auto: min_count, max_count), flavor, disk, subnet, security group, labels, taints, versions it can upgrade to. Read-only. Ids: k8s_nodepools.",
			InputSchema: objSchema(map[string]any{"nodepool_id": withMinLength(uuidProp("Node pool UUID (from k8s_nodepools or k8s_add_nodepool)."))}, "nodepool_id"),
		},
		{
			Name:        "k8s_nodepool_scale",
			Description: "Set the number of nodes of a Managed Kubernetes node pool with a fixed count. More nodes are billed; fewer nodes are deleted with the data on their disks, and their pods are evicted. A pool that has the count already answers already_scaled with no question; an autoscaled pool is refused. Async — returns operation_id: wait with k8s_operation.",
			InputSchema: objSchema(map[string]any{
				"nodepool_id": uuidProp("Node pool UUID (from k8s_nodepools)."),
				"count":       inRange(0, maxPoolCount, intProp("The number of nodes the pool is to have.")),
				"confirmed":   confirmedProp(),
			}, "nodepool_id", "count"),
		},
		{
			Name:        "k8s_nodepool_upgrade",
			Description: "Irreversibly upgrade a billable Managed Kubernetes node pool to an explicit version from upgrade_versions ('latest' is refused). Nodes may be recreated or restarted. Already on version answers already_upgraded; upgrading to same version returns progress. Async — returns operation_id: wait with k8s_operation.",
			InputSchema: objSchema(map[string]any{
				"nodepool_id": uuidProp("Node pool UUID (from k8s_nodepools)."),
				"version":     withMinLength(strProp("Explicit target Kubernetes version (from k8s_nodepool_get upgrade_versions; 'latest' is refused).")),
				"confirmed":   confirmedProp(),
			}, "nodepool_id", "version"),
		},
		{
			Name:        "k8s_nodepool_delete",
			Description: "Permanently delete a node pool of a Managed Kubernetes cluster: its nodes are deleted with the data on their disks, and their pods are evicted. The preview names the cluster, the nodes and whether the cluster is left with no pool. The cluster itself stays. Async — returns operation_id: wait with k8s_operation.",
			InputSchema: objSchema(map[string]any{
				"nodepool_id": uuidProp("Node pool UUID (from k8s_nodepools)."),
				"confirmed":   confirmedProp(),
				"wait":        boolProp(deleteWaitDesc),
			}, "nodepool_id"),
		},
		{
			Name:        "k8s_add_nodepool",
			Description: "Add a worker pool asynchronously. A fresh cluster has none.",
			InputSchema: objSchema(map[string]any{
				"cluster_id":        uuidProp("Cluster UUID."),
				"name":              strProp("4-60 chars, default nodepool-1."),
				"count":             atLeast(1, intProp("Fixed, default 2.")),
				"flavor":            strProp("Flavor (k8s_options) overrides cpu/ram_gb."),
				"cpu":               atLeast(1, intProp("vCPUs (default 2).")),
				"ram_gb":            atLeast(1, intProp("RAM GB (default 4).")),
				"disk_gb":           atLeast(10, intProp("Disk GB (default 20).")),
				"zone":              strProp("Control plane zone, else required."),
				"nodes_subnet_id":   strProp("UUID or name, default in zone."),
				"security_group_id": strProp("UUID or name (default: zone's SSH-access)."),
				"confirmed":         confirmedProp(),
			}, "cluster_id"),
		},
		{
			Name:        "k8s_addons",
			Description: "Search the Managed Kubernetes addon catalogue (ingress, cert-manager, monitoring, CSI drivers, …). Read-only. Rows {name, display_name, categories, billable, deploy_with}; categories are the console's Russian words (e.g. 'Сети', 'Безопасность'), the answer lists them all. Next: k8s_addon_versions for versions and requirements, k8s_add_addon to install.",
			InputSchema: objSchema(map[string]any{
				"query":    strProp("Part of the name, display name or description, any case (e.g. 'cert'). Default: the whole catalogue."),
				"category": strProp("Only this category, exact, any case (see 'categories' in the answer)."),
				"billable": boolProp("true: only billable addons; false: only free ones. Default: both."),
			}),
		},
		{
			Name:        "k8s_addon_versions",
			Description: "Releases of one Managed Kubernetes addon, newest first: version (appVersion, what k8s_add_addon takes), addon_version, mode (ACTIVE, EXPERIMENTAL, END_OF_SUPPORT, END_OF_LIFE, INACTIVE), kube_versions (semver range the cluster must satisfy), ready_workers (ready worker nodes needed), namespace, has_schema and schema_bytes of the configuration JSON Schema, latest (what k8s_add_addon picks by default: newest ACTIVE). Read-only. The schema itself (up to ~94 KB) only with full=true.",
			InputSchema: objSchema(map[string]any{
				"name": strProp("Addon name from k8s_addons, e.g. 'cert-manager'."),
				"full": boolProp("Include configuration_schema of every release (large; default false)."),
			}, "name"),
		},
		{
			Name:        "k8s_add_addon",
			Description: "Install a Managed Kubernetes addon. Read-only preview: chosen version, namespace, release requirements and cluster checks (Kubernetes version, ready workers); what cannot be checked is in not_checked, a certain mismatch is refused. Async: status installing with operation_id; ready when the addon's pods run (k8s_kubectl get pods -n <namespace>). Pods in ImagePullBackOff may mean the cluster has no internet egress (snat_create).",
			InputSchema: objSchema(map[string]any{
				"cluster_id":   uuidProp("Cluster UUID."),
				"name":         strProp("Addon name (k8s_addons)."),
				"version":      strProp("App version from k8s_addon_versions; an addon_version only if the newest of its app version. Default: newest ACTIVE."),
				"config":       map[string]any{"type": "object", "description": "Configuration per the release's schema (k8s_addon_versions full=true), JSON object or string. Default: the addon's last configuration in the cluster, else its defaults."},
				"resolve_mode": enumProp("Addon objects in the cluster: NONE (default) keeps them, install may fail; OVERWRITE replaces them.", mk8s.ResolveModes...),
				"confirmed":    confirmedProp(),
			}, "cluster_id", "name"),
		},
		{
			Name:        "k8s_kubectl",
			Description: "Run a known kubectl command on a cluster (token embedded; unknown verbs refused). Read verbs (get/describe/logs/top/events/'rollout status'/explain/…) run freely. Mutating verbs (create/delete/patch/scale/label/'rollout restart'/exec/cordon/…) require confirmed=true after the user approves, as do -f/--filename, -k/--kustomize, --output-directory, --cache-dir or file -o (go-template-file=…, jsonpath-file=…, custom-columns-file=…). Every call runs the command again: a repeated mutating verb is a new change. Output masks --from-literal/env/--set credential keys, --docker-password and URL passwords, not other args; stopped_at_limit omits secret next_args (re-supply them). Prefer k8s_apply/k8s_helm.",
			InputSchema: objSchema(map[string]any{
				"cluster_id": uuidProp("Cluster UUID."),
				"args":       strProp("kubectl arguments as a single string, e.g. \"get pods -A -o wide\"."),
				"confirmed":  confirmedPropNote("Only for mutating verbs; read verbs need none."),
			}, "cluster_id", "args"),
		},
		{
			Name:        "k8s_apply",
			Description: "Apply a Kubernetes manifest (YAML/JSON, may be multi-document) to a cluster, like `kubectl apply -f -`. Every call applies the manifest again; what changes is the cluster's to decide. A fresh cluster needs egress (snat_create) to pull public images, and CRDs (e.g. ServiceMonitor) must exist before objects that use them.",
			InputSchema: objSchema(map[string]any{
				"cluster_id": uuidProp("Cluster UUID."),
				"manifest":   strProp("The manifest YAML/JSON to apply (multi-doc allowed)."),
				"namespace":  strProp("Namespace to apply into (optional; manifests may set their own)."),
				"confirmed":  confirmedProp(),
			}, "cluster_id", "manifest"),
		},
		{
			Name:        "k8s_helm",
			Description: "Helm: install/upgrade/uninstall require confirmed=true after the user approves. Every call runs helm again; repeated install/upgrade updates the same release; MCP: deploying, then status. Needs egress (snat_create). Output masks set/values credential keys and URL passwords, not other keys; stopped_at_limit drops secret next_args and consent.",
			InputSchema: objSchema(map[string]any{
				"cluster_id": uuidProp("Cluster UUID."),
				"action":     strProp("install | upgrade | uninstall | list | status."),
				"release":    strProp("Release name (except list)."),
				"chart":      strProp("Chart ref, e.g. 'bitnami/nginx'."),
				"repo_url":   strProp("Repo URL for chart prefix."),
				"namespace":  strProp("Namespace (created on install/upgrade)."),
				"version":    strProp("Chart version (default latest: a repeat may change it)."),
				"values":     strProp("Inline values.yaml."),
				"set":        map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "key=value --set list."},
				"confirmed":  confirmedPropNote("For install/upgrade/uninstall."),
			}, "cluster_id", "action"),
		},
		{
			Name:        "backup_list",
			Description: "List the backups of VMs and disks in the project: id, name, state, type (full or incremental), size_mb, created_at, last_restore_time, and the source (resource_type, resource_id, resource_name). Read-only.",
			InputSchema: objSchema(map[string]any{}),
		},
		{
			Name:        "backup_get",
			Description: "A backup by id (from backup_list): the fields of its row, its description and plan, whether its source still exists, and the source as the backup holds it (a disk: size, type, zone; a VM: flavor, disks, interfaces). Read-only.",
			InputSchema: objSchema(map[string]any{"backup_id": withMinLength(uuidProp("Backup UUID (from backup_list)."))}, "backup_id"),
		},
		{
			Name:        "backup_create",
			Description: "Back up a VM or a disk (vm_id or disk_id). The backup is kept, and billed, until it is deleted, also after its source is gone; the preview names the backups of the source kept already. A backup of the source with the same name answers already_exists with its age: no new backup is made. A disk's backup takes about a minute, a VM's about ten: over MCP status creating and backup_get as the next step.",
			InputSchema: objSchema(map[string]any{
				"vm_id":       uuidProp("VM to back up (from vm_list). vm_id or disk_id."),
				"disk_id":     uuidProp("Disk to back up (from disk_list). vm_id or disk_id."),
				"name":        strProp("Backup name."),
				"description": strProp("Description."),
				"wait":        boolPropTrue("false: answer once the cloud took the request. Default: wait (MCP: up to ~45 s)."),
				"confirmed":   confirmedProp(),
			}, "name"),
		},
		{
			Name:        "backup_delete",
			Description: "Permanently delete a backup: what it holds cannot be restored after; resources restored from it stay. The preview warns when its source no longer exists (the last copy of that data) and names the backups that depend on it. While a restore from it runs, the platform refuses the delete: an error with details.cause restore_in_progress and the same call as the next step.",
			InputSchema: objSchema(map[string]any{
				"backup_id": uuidProp("Backup UUID (from backup_list)."),
				"confirmed": confirmedProp(),
				"wait":      boolProp(deleteWaitDesc),
			}, "backup_id"),
		},
		{
			Name:        "backup_restore",
			Description: "Restore a disk backup to a new billable disk. Source unchanged. Preview shows size, zone, type and price. Without a saved type, the platform chooses one and the price is unknown. Set disk_type for a quote. Use a unique disk name. VM backups are unsupported.",
			InputSchema: objSchema(map[string]any{
				"backup_id":   uuidProp("Backup UUID (from backup_list); a disk's, created."),
				"name":        strProp("Name of the new disk."),
				"disk_type":   strProp("Disk type of the new disk (name or id, from list_disk_types). Default: the backup's; when it names none, the platform's."),
				"description": strProp("Description of the new disk."),
				"wait":        boolPropTrue("false: answer once the platform took the restore. Default: wait until the disk is available (MCP: up to ~45 s)."),
				"confirmed":   confirmedProp(),
			}, "backup_id", "name"),
		},
		{
			Name:        "disk_list",
			Description: "List block-storage disks (id, name, size_gb, state, disk_type, zone, attached VMs and Bare Metal servers). attached is true, false or \"unknown\" (see not_checked). Read-only.",
			InputSchema: objSchema(map[string]any{}),
		},
		{
			Name:        "disk_get",
			Description: "Read a block-storage disk by UUID in one disk GET. With --allow-project the server first checks the project's disk list. Returns size, type, zone, the reported bootable, encrypted, readonly and shared flags, serial_id, attached VMs and Bare Metal servers. Fields the card could not establish are in not_checked.",
			InputSchema: objSchema(map[string]any{"disk_id": withMinLength(uuidProp("Disk UUID (from disk_list)."))}, "disk_id"),
		},
		{
			Name:        "disk_create",
			Description: "Create a disk. Pass attach_to=<VM name/uuid> to create it in that VM's zone and (with confirmed) attach it in one step — disks must be in the SAME zone as the VM. NB: attaching adds a NEW block device; it does NOT grow the VM's existing filesystem (you then partition/format/mount it on the VM). Resizing the boot disk in place is NOT available via this API (console-only).",
			InputSchema: objSchema(map[string]any{
				"name":      strProp("Disk name."),
				"size_gb":   inRange(1, provision.MaxDiskGB, intProp("Disk size in GB (required; max 16384).")),
				"disk_type": strProp("Disk type name (e.g. from list_disk_types) or UUID. Default: an SSD type."),
				"attach_to": strProp("VM name or UUID for placement and attachment."),
				"zone":      strProp("Availability zone name or UUID (alternative to attach_to; default: configured region)."),
				"confirmed": confirmedProp(),
			}, "name", "size_gb"),
		},
		{
			Name:        "disk_attach",
			Description: "Attach an existing disk to a VM (POST /disks/{id}/attach). Disk and VM must be in the same zone.",
			InputSchema: objSchema(map[string]any{
				"disk_id":   uuidProp("Disk UUID (from disk_list)."),
				"vm":        strProp("VM name or UUID."),
				"confirmed": confirmedProp(),
			}, "disk_id", "vm"),
		},
		{
			Name:        "disk_detach",
			Description: "Detach a disk from a VM (POST /disks/{id}/detach). Do NOT detach a bootable/in-use disk carelessly.",
			InputSchema: objSchema(map[string]any{
				"disk_id":   uuidProp("Disk UUID (from disk_list)."),
				"vm":        strProp("VM name or UUID the disk is attached to."),
				"confirmed": confirmedProp(),
			}, "disk_id", "vm"),
		},
		{
			Name:        "disk_resize",
			Description: "Grow a disk in place (up to 16384 GB). Grow only: the API rejects a shrink and free-tier disks (free_tier_disk_resize_is_prohibited). Then grow the partition and the filesystem on the VM (growpart, resize2fs). A free-tier boot disk cannot be resized: recreate the VM with a paid disk.",
			InputSchema: objSchema(map[string]any{
				"disk_id":   uuidProp("Disk UUID (from disk_list)."),
				"size_gb":   intProp("New size in GB (must be larger than current; max 16384)."),
				"confirmed": confirmedProp(),
			}, "disk_id", "size_gb"),
		},
		{
			Name:        "disk_delete",
			Description: "Permanently delete a disk and all its data (irreversible). Detach it first if attached. If deleting, returns status: deleting (already_deleting: true, 0 DELETE, no prompt); if deleted or absent, returns already_deleted (0 DELETE, no prompt; NOT_FOUND with --allow-project).",
			InputSchema: objSchema(map[string]any{
				"disk_id":   uuidProp("Disk UUID (from disk_list)."),
				"confirmed": confirmedProp(),
			}, "disk_id"),
		},
		{
			Name:        "ca_list",
			Description: "List Container Apps (serverless containers) in the project (name, status). Read-only.",
			InputSchema: objSchema(nil),
		},
		{
			Name:        "ca_get",
			Description: "Get a Container App by name — full details incl. status and public URL. Read-only.",
			InputSchema: objSchema(map[string]any{"name": withMinLength(strProp("Container app name."))}, "name"),
		},
		{
			Name:        "ca_deploy",
			Description: "Deploy a serverless Container App from an image. Preview: all settings, including root. Async: ca_get shows status and URL.",
			InputSchema: objSchema(map[string]any{
				"name":          strProp("Unique RFC 1123 label."),
				"image":         strProp("Image URI (this project's Artifact Registry or public), linux/amd64, listening on 0.0.0.0:$PORT."),
				"cpu":           strProp("CPU, e.g. '1' (default 0.1)."),
				"memory":        strProp("Memory, e.g. '1Gi' (default 256Mi)."),
				"port":          intProp("Container port (default 8080). Refused: 1-1024, 8008, 8012, 8013, 8022, 8112, 9090-9092."),
				"privileged":    boolProp("Run as root, privileged (default false)."),
				"public":        boolPropTrue("Public URL (default true)."),
				"min_instances": intProp("Minimum instances (default 0: scale to zero). Above 0: billed all the time."),
				"max_instances": intProp("Max instances (default 1)."),
				"env":           map[string]any{"type": "object", "description": "Env variables by name.", "additionalProperties": map[string]any{"type": "string"}},
				"description":   strProp("Description."),
				"confirmed":     confirmedProp(),
			}, "name", "image"),
		},
		{
			Name:        "ca_delete",
			Description: "Delete a Container App by name. Async.",
			InputSchema: objSchema(map[string]any{"name": strProp("Container app name."), "confirmed": confirmedProp(), "wait": boolProp("Default: 45 s. true: up to 45 s in MCP or 2 min in the CLI. false skips the wait. On deleting, use ca_get with next_args or evo ca get <name> until NOT_FOUND.")}, "name"),
		},
		{
			Name:        "ca_logs",
			Description: "Get recent logs of a Container App: the last 100 lines by time, oldest first (app logs are the container's stdout/stderr). Set system=true for platform/system events. Read-only.",
			InputSchema: objSchema(map[string]any{"name": strProp("Container app name."), "system": boolProp("System logs instead of app logs.")}, "name"),
		},
		{
			Name:        "ca_start",
			Description: "Start a stopped Container App (billed while running).",
			InputSchema: objSchema(map[string]any{"name": strProp("Container app name."), "confirmed": confirmedProp()}, "name"),
		},
		{
			Name:        "ca_stop",
			Description: "Stop a running Container App (it stops serving requests).",
			InputSchema: objSchema(map[string]any{"name": strProp("Container app name."), "confirmed": confirmedProp()}, "name"),
		},
		{
			Name:        "iam_service_accounts",
			Description: "List IAM service accounts for a project (id, name, email, type, enabled). Read-only. Use this to find a cluster_sa_id for k8s_create, or to audit service accounts.",
			InputSchema: objSchema(map[string]any{"project_id": uuidProp("Project UUID (default: current project).")}),
		},
		{
			Name:        "org_projects",
			Description: "List projects visible to the key (id, name, status, org unit) and the active project. With --allow-project, list all permitted projects the key can see. An unavailable list returns projects: null and a note. active is empty when there is no permitted default.",
			InputSchema: objSchema(nil),
		},
		{
			Name:        "org_quotas",
			Description: "List quota usages (resource code, its name, unit and product where the quota-type catalogue names them, limit, current usage) — for capacity planning. Read-only. Optionally scope to a project_id. (May be permission-limited depending on the service account's rights.)",
			InputSchema: objSchema(map[string]any{"project_id": uuidProp("Project UUID to scope quotas to (optional).")}),
		},
		{
			Name:        "agent_skill",
			Description: "Read the card of a tool group: its tools, where their ids come from, what deletes what a create made, what to wait with, and the group's notes. Without group: the groups. Read-only and local: asks the cloud nothing. For when a tool's description leaves a question; a card is not a preview.",
			InputSchema: objSchema(map[string]any{
				// An empty group is not «no group» (D100; FB19I-26 (б)).
				"group": withMinLength(strProp("Tool group; none: the list of groups.")),
			}),
		},
		{
			Name:        "whoami",
			Description: "Show the profile, masked access key ID, credential and project sources, project_id, IAM token expiry and cache status. Read-only. service_account names the service account when the active key comes from an evo login profile. roles and key_expires_at describe project access and key expiry (roles_note or key_term_note when unknown). key_expires_soon warns within 5 days. With --allow-project, skip the organization inventory and omit visible_projects. With no permitted default, roles_project_id identifies the project checked. Otherwise visible_projects is available when the organization lists projects. Fails with AUTH_REQUIRED, AUTH_FAILED or CONFIG_INVALID. Call it first when calls fail with an authentication error or land in an unexpected project.",
			InputSchema: objSchema(nil),
		},
		{
			Name:        "doctor",
			Description: "Check the setup the tools use, including configuration, IAM and Compute reachability, key roles and expiry, and pending operations. Returns ok and checks with name, status, detail and HTTP status where available. Any response from an API root shows reachability. With --allow-project, check records in their permitted projects and skip the organization inventory. Read-only for the cloud. A verified outcome can close a local intent even with --read-only. A failed check returns checks and an error (CONFIG_INVALID or API_UNREACHABLE). Over HTTP, use whoami or ask the operator to run evo doctor.",
			InputSchema: objSchema(nil),
		},
		{
			Name:        "history",
			Description: "Read this folder's cloud change journal. lines covers the last 30 days or since (up to 500). live includes older resources and operations with unknown outcomes. Verify a resource before acting on it. journal_of is the folder's base name. No API calls unless check=true, which reads up to 50 cards and reports checked, would_close and check_result without writing changes. With --allow-project, records and checks cover permitted projects. Without an explicit project_id, hidden_without_project counts distinct projectless operations in the window or still live. The auth card explains check_result.",

			InputSchema: objSchema(map[string]any{
				"since":      withMinLength(strProp("Lines from this date (2026-11-01) or time (2026-11-01T10:00:00Z); default: 30 days back.")),
				"project_id": uuidProp("Project UUID: only the lines of this project."),
				"check":      boolProp("Read the live lines by id with this key (default false)."),
			}),
		},
		{
			Name:        "release_floating_ip",
			Description: "Release (delete) a floating IP, freeing it from the project. Identify by 'id' or 'ip_address'. REFUSES if in use by a VM (detach/destroy first) or SNAT gateway (snat_delete). If state=deleting, returns status: deleting and already_deleting: true (exit 0, 0 DELETE, no prompt; still in progress); if deleted or absent, returns already_deleted (0 DELETE, no prompt; NOT_FOUND with --allow-project).",
			InputSchema: objSchema(map[string]any{
				"id":         uuidProp("Floating IP UUID (from list_floating_ips). Either id or ip_address is required, not both."),
				"ip_address": strProp("Floating IP address, e.g. '203.0.113.11' (alternative to id; not with it)."),
				"confirmed":  confirmedProp(),
			}),
		},
		{
			Name:        "snat_list",
			Description: "List SNAT gateways of the project. A SNAT gateway gives the nodes of private subnets (e.g. mk8s workers) outbound internet: public container images, apt, external APIs. It is not a cluster's kubeApiInternet, which is inbound access to the API server. Read-only.",
			InputSchema: objSchema(map[string]any{}),
		},
		{
			Name:        "snat_create",
			Description: "Create a public SNAT gateway: outbound internet for every routed subnet of its zone (an isolated subnet is not served; a VM with its own public IP goes out directly). One gateway per zone; its public IP counts against the public-IP quota and is released only with the gateway. Defaults to the configured zone; another: 'zone' (name) or 'availability_zone_id'. Not part of k8s_create: a cluster comes up without egress — create a gateway in its node zone if workloads pull public images.",
			InputSchema: objSchema(map[string]any{
				"name":                 strProp("Name for the SNAT gateway (required)."),
				"zone":                 strProp("Availability-zone NAME (e.g. 'ru.AZ-2'). Optional; resolved to a UUID. Defaults to the configured region."),
				"availability_zone_id": uuidProp("Availability-zone UUID (alternative to 'zone')."),
				"confirmed":            confirmedProp(),
			}, "name"),
		},
		{
			Name:        "snat_delete",
			Description: "Delete a SNAT gateway by id (from snat_list). Nodes in that zone lose outbound internet.",
			InputSchema: objSchema(map[string]any{
				"id":        uuidProp("SNAT gateway UUID (from snat_list). Required."),
				"confirmed": confirmedProp(),
			}, "id"),
		},
		{
			Name:        "pg_list",
			Description: "List Managed PostgreSQL clusters in the project (id, name, status, version, health). Read-only.",
			InputSchema: objSchema(map[string]any{}),
		},
		{
			Name:        "pg_get",
			Description: "Get full details of one Managed PostgreSQL cluster by id (from pg_list): version, instances, storage, connection_string, subnets, status, access (placed in its subnets; no public-access parameter). Read-only.",
			InputSchema: objSchema(map[string]any{
				"id":         uuidProp("PostgreSQL cluster UUID (from pg_list). Required (alias: cluster_id)."),
				"cluster_id": uuidProp("Alias for id."),
			}),
		},
		{
			Name:        "pg_versions",
			Description: "List available Managed PostgreSQL versions (e.g. 15/16/17). Read-only. Use before pg_create.",
			InputSchema: objSchema(map[string]any{}),
		},
		{
			Name:        "pg_specs",
			Description: "List Managed PostgreSQL specifications (id, cpu, memory_gb, deployment_mode standard|business, min_storage_gb) for a version. Read-only. Use to choose specification_id for pg_create.",
			InputSchema: objSchema(map[string]any{
				"version": strProp("Product version (e.g. '17'); optional — filters specs to that version."),
			}),
		},
		{
			Name:        "pg_create",
			Description: "Create a Managed PostgreSQL cluster. Refuses a taken name. Private. No subnet_id: prefer the main subnet of the profile's zone or, if unset, of an open zone with a project subnet (ru.AZ-2 first).",
			InputSchema: objSchema(map[string]any{
				"name":                  strProp("Name"),
				"version":               strProp("Version"),
				"specification_id":      uuidProp("Spec UUID (or cpu+ram)."),
				"cpu":                   atLeast(1, intProp("CPU")),
				"ram":                   atLeast(1, intProp("RAM GB.")),
				"storage_gb":            atLeast(1, intProp("Disk GB.")),
				"instances":             atLeast(1, intProp("Nodes: 1-2 std, 1-3 bus.")),
				"subnet_id":             strProp("Subnet UUID or name."),
				"initial_database":      strProp("DB (owned: pg_db_create)."),
				"description":           strProp("Description"),
				"no_backup":             boolProp("No backups; CANNOT be changed after creation."),
				"backup_schedule":       strProp("CRON (>=6h)."),
				"backup_retention_days": inRange(1, 30, intProp("Days (14).")),
				"confirmed":             confirmedProp(),
			}, "name"),
		},
		{
			Name:        "pg_delete",
			Description: "Delete a Managed PostgreSQL cluster by id (from pg_list) AND its data, including all its backups (they cannot be restored).",
			InputSchema: objSchema(map[string]any{
				"id":         uuidProp("Cluster UUID (from pg_list). Required (alias: cluster_id)."),
				"cluster_id": uuidProp("Alias for id."),
				"confirmed":  confirmedProp(),
				"wait":       boolProp(deleteWaitDesc),
			}),
		},
		{
			Name:        "pg_operation",
			Description: "Poll a Managed PostgreSQL async operation by id (returned by pg_create/pg_delete/pg_backup_create). Returns {done, error, elapsed_sec, resource_status}. Read-only.",
			InputSchema: objSchema(map[string]any{
				"operation_id": uuidProp("Operation UUID. Required."),
				"wait_seconds": opWaitProp(),
			}, "operation_id"),
		},
		{
			Name:        "kafka_list",
			Description: "List Managed Kafka clusters (id, name, status, brokers, version). Read-only.",
			InputSchema: objSchema(map[string]any{}),
		},
		{
			Name:        "kafka_get",
			Description: "Get a Managed Kafka cluster by id (status, kafka_hosts, brokers, version). Read-only.",
			InputSchema: objSchema(map[string]any{"cluster_id": withMinLength(uuidProp("Cluster UUID (from kafka_list). Required."))}, "cluster_id"),
		},
		{
			Name:        "kafka_versions",
			Description: "List available Managed Kafka versions (id + name). Read-only. Use before kafka_create.",
			InputSchema: objSchema(map[string]any{}),
		},
		{
			Name:        "kafka_specs",
			Description: "List Managed Kafka flavor specifications (id, cpu, memory_gb, min_storage_gb, min/max_brokers) for a version. Read-only. Use to choose specification_id for kafka_create.",
			InputSchema: objSchema(map[string]any{
				"version_id": uuidProp("Version UUID (from kafka_versions); optional — defaults to latest."),
				"zone":       strProp("Zone name (ru.AZ-2) or UUID. Default: the configured region's, else ru.AZ-2."),
			}),
		},
		{
			Name:        "kafka_create",
			Description: "Managed Kafka. Unique name. Main subnet in configured zone or first available (ru.AZ-2 first). Default brokers: min_brokers or 1 (no replication). Combined controllers. Dedicated (controller_spec) only in console.",
			InputSchema: objSchema(map[string]any{
				"name":             strProp("Cluster name, 2-63 chars."),
				"version_id":       uuidProp("Kafka version UUID. Default: latest."),
				"specification_id": uuidProp("Spec UUID, or cpu+ram."),
				"cpu":              atLeast(1, intProp("vCPU (with ram).")),
				"ram":              atLeast(1, intProp("RAM GB.")),
				"storage_gib":      atLeast(1, intProp("Disk GiB (default: spec min).")),
				"brokers":          atLeast(1, intProp("Brokers (3 for replicated; within spec min/max_brokers).")),
				"ui_enabled":       boolProp("Kafka UI (default false)."),
				"subnet_id":        strProp("Subnet UUID or name."),
				"description":      strProp("Description."),
				"confirmed":        confirmedProp(),
			}, "name"),
		},
		{
			Name:        "kafka_delete",
			Description: "Delete a Managed Kafka cluster by id AND its data.",
			InputSchema: objSchema(map[string]any{
				"cluster_id": uuidProp("Cluster UUID (from kafka_list). Required."),
				"confirmed":  confirmedProp(),
				"wait":       boolProp(deleteWaitDesc),
			}, "cluster_id"),
		},
		{
			Name:        "kafka_operation",
			Description: "Poll a Managed Kafka async operation by id (from kafka_create/kafka_delete). Returns {done, error, elapsed_sec, resource_status}. Read-only.",
			InputSchema: objSchema(map[string]any{"operation_id": uuidProp("Operation UUID. Required."), "wait_seconds": opWaitProp()}, "operation_id"),
		},
		{
			Name:        "redis_list",
			Description: "List Managed Redis clusters (id, name, status, type, shards, replicas). Read-only.",
			InputSchema: objSchema(map[string]any{}),
		},
		{
			Name:        "redis_get",
			Description: "Get a Managed Redis cluster by id (status, redis_hosts, type, shards, replicas). Read-only.",
			InputSchema: objSchema(map[string]any{"cluster_id": withMinLength(uuidProp("Cluster UUID (from redis_list). Required."))}, "cluster_id"),
		},
		{
			Name:        "redis_versions",
			Description: "List available Managed Redis versions (id + name). Read-only. Use before redis_create.",
			InputSchema: objSchema(map[string]any{}),
		},
		{
			Name:        "redis_specs",
			Description: "List Managed Redis flavor specifications (id, cpu, memory_gb, deployment_mode, min_storage_gb) for a version. Read-only. Use to choose specification_id for redis_create.",
			InputSchema: objSchema(map[string]any{
				"version_id": uuidProp("Version UUID (from redis_versions); optional — defaults to latest."),
				"zone":       strProp("Zone name (ru.AZ-2) or UUID. Default: the configured region's, else ru.AZ-2."),
			}),
		},
		{
			Name:        "redis_create",
			Description: "Redis. Unique name. Subnet's zone. MASTER_REPLICA: three billed hosts per shard. STANDALONE: 1. paid_unpriced: billable. Rates: " + engine.TariffURL(engine.ResourceRedis),
			InputSchema: objSchema(map[string]any{
				"name":             strProp("Name."),
				"version_id":       uuidProp("Version UUID. Def: latest."),
				"specification_id": uuidProp("UUID or cpu+ram."),
				"cpu":              atLeast(1, intProp("vCPU (with ram).")),
				"ram":              atLeast(1, intProp("RAM GB.")),
				"storage_gb":       atLeast(1, intProp("Disk GB (def spec min).")),
				"shards":           inRange(1, 8, intProp("Shards (def 1).")),
				"replicas":         atLeast(0, intProp("Ex-master (def 2, 0 STANDALONE; redis_get counts master).")),
				"type":             enumProp("Def MASTER_REPLICA.", "MASTER_REPLICA", "STANDALONE"),
				"subnet_id":        strProp("UUID or name."),
				"description":      strProp("Desc."),
				"confirmed":        confirmedProp(),
			}, "name"),
		},
		{
			Name:        "redis_delete",
			Description: "Delete a Managed Redis cluster by id AND its data.",
			InputSchema: objSchema(map[string]any{
				"cluster_id": uuidProp("Cluster UUID (from redis_list). Required."),
				"confirmed":  confirmedProp(),
				"wait":       boolProp(deleteWaitDesc),
			}, "cluster_id"),
		},
		{
			Name:        "redis_operation",
			Description: "Poll a Managed Redis async operation by id (from redis_create/redis_delete). Returns {done, error, elapsed_sec, resource_status}. wait_seconds includes API reads. At the limit, returns the last observed state or an error if no poll succeeded. Read-only.",
			InputSchema: objSchema(map[string]any{"operation_id": uuidProp("Operation UUID. Required."), "wait_seconds": opWaitProp()}, "operation_id"),
		},
		{
			Name:        "pg_databases",
			Description: "List databases in a PostgreSQL cluster (name, owner, size). Read-only.",
			InputSchema: objSchema(map[string]any{
				"cluster_id": uuidProp("Cluster UUID (from pg_list). Required."),
			}, "cluster_id"),
		},
		{
			Name:        "pg_db_create",
			Description: "Create a database in a PostgreSQL cluster. The preview does not check the name is free (pg_databases).",
			InputSchema: objSchema(map[string]any{
				"cluster_id": uuidProp("Cluster UUID. Required."),
				"name":       strProp("Database name. Required."),
				"owner":      strProp("Owning user (from pg_users). Required."),
				"lc_collate": strProp("Collation locale (optional, default C)."),
				"lc_ctype":   strProp("Character-set locale (optional, default C)."),
				"confirmed":  confirmedProp(),
			}, "cluster_id", "name", "owner"),
		},
		{
			Name:        "pg_db_delete",
			Description: "Drop a database in a PostgreSQL cluster.",
			InputSchema: objSchema(map[string]any{
				"cluster_id": uuidProp("Cluster UUID. Required."),
				"name":       strProp("Database name. Required."),
				"confirmed":  confirmedProp(),
			}, "cluster_id", "name"),
		},
		{
			Name:        "pg_users",
			Description: "List users of a PostgreSQL cluster (name, granted roles). Read-only.",
			InputSchema: objSchema(map[string]any{
				"cluster_id": uuidProp("Cluster UUID (from pg_list). Required."),
			}, "cluster_id"),
		},
		{
			Name:        "pg_user_create",
			Description: "Create a user in a PostgreSQL cluster. The preview does not check the name is free (pg_users). The password is never echoed back.",
			InputSchema: objSchema(map[string]any{
				"cluster_id": uuidProp("Cluster UUID. Required."),
				"name":       strProp("User name. Required."),
				"password":   strProp("User password. Required."),
				"confirmed":  confirmedProp(),
			}, "cluster_id", "name", "password"),
		},
		{
			Name:        "pg_user_delete",
			Description: "Delete a user in a PostgreSQL cluster.",
			InputSchema: objSchema(map[string]any{
				"cluster_id": uuidProp("Cluster UUID. Required."),
				"name":       strProp("User name. Required."),
				"confirmed":  confirmedProp(),
			}, "cluster_id", "name"),
		},
		{
			Name:        "pg_backups",
			Description: "List backups of a PostgreSQL cluster (name, status, size, timestamps). Read-only.",
			InputSchema: objSchema(map[string]any{
				"cluster_id": uuidProp("Cluster UUID (from pg_list). Required."),
			}, "cluster_id"),
		},
		{
			Name:        "pg_backup_create",
			Description: "Start a manual backup of a PostgreSQL cluster (async).",
			InputSchema: objSchema(map[string]any{
				"cluster_id": uuidProp("Cluster UUID. Required."),
				"name":       strProp("Backup name (letters/digits/hyphens/dots; not starting/ending with - or .). Required."),
				"confirmed":  confirmedProp(),
			}, "cluster_id", "name"),
		},
		{
			Name:        "lb_list",
			Description: "List L4 load balancers in the project (id, name, status, vpc, external_ip). Read-only.",
			InputSchema: objSchema(map[string]any{}),
		},
		{
			Name:        "lb_get",
			Description: "Get full details of one load balancer by id (from lb_list): rules, listeners, addresses, AZs, status. Read-only.",
			InputSchema: objSchema(map[string]any{"id": withMinLength(uuidProp("Load balancer UUID (from lb_list). Required."))}, "id"),
		},
		{
			Name:        "lb_operation",
			Description: "Poll a Load Balancer async operation by id (from lb_create/lb_delete/tg_create/tg_delete). Returns {done, error, elapsed_sec, resource_status}. Read-only.",
			InputSchema: objSchema(map[string]any{"operation_id": uuidProp("Operation UUID. Required."), "wait_seconds": opWaitProp()}, "operation_id"),
		},
		{
			Name:        "tg_list",
			Description: "List Load Balancer target groups in the project (id, name, status, vpc). Read-only.",
			InputSchema: objSchema(map[string]any{}),
		},
		{
			Name:        "tg_get",
			Description: "Get details of one target group by id (from tg_list): member VMs, vpc, status. Read-only.",
			InputSchema: objSchema(map[string]any{"id": withMinLength(uuidProp("Target group UUID (from tg_list). Required."))}, "id"),
		},
		{
			Name:        "tg_create",
			Description: "Create a target group (the set of VMs a load balancer distributes traffic to). Provide targets as just vm_id (single) or a 'targets' array of {id}. evo finds the VM's network interface itself; interface_id only overrides it. Targets must be private VPC-subnet VMs (provision with no_public_ip).",
			InputSchema: objSchema(map[string]any{
				"name":         strProp("Target group name (unique in project). Required."),
				"vm_id":        uuidProp("VM UUID for a single target. The interface is auto-resolved. vm_id or targets is required, not both."),
				"interface_id": uuidProp("Optional: network interface UUID (auto-resolved from the VM if omitted)."),
				"targets":      map[string]any{"type": "array", "description": "Multiple targets: array of {id} (interface_id optional, auto-resolved).", "items": map[string]any{"type": "object"}},
				"confirmed":    confirmedProp(),
			}, "name"),
		},
		{
			Name:        "tg_delete",
			Description: "Delete a target group by id (from tg_list).",
			InputSchema: objSchema(map[string]any{"id": uuidProp("Target group UUID. Required."), "confirmed": confirmedProp(), "wait": boolProp(deleteWaitDesc)}, "id"),
		},
		{
			Name:        "lb_create",
			Description: "Billable L4 TCP load balancer. TLS ends on the VM. TCP health check. Zone required via zone, subnet_id, target VMs or configured region, in that order.",
			InputSchema: objSchema(map[string]any{
				"name":            strProp("Name."),
				"target_group_id": uuidProp("Target group UUID."),
				"port":            inRange(1, 65535, intProp("Listener port.")),
				"target_port":     inRange(1, 65535, intProp("Default: port.")),
				"hc_port":         inRange(1, 65535, intProp("Health check (default: target_port).")),
				"external":        boolPropTrue("Allocate a public IP (default true); false: internal only."),
				"vpc_id":          uuidProp("VPC UUID (default: target group's)."),
				"zone":            strProp("Zone name or UUID."),
				"subnet_id":       strProp("Subnet UUID or name (default: the zone's main subnet of the VPC)."),
				"confirmed":       confirmedProp(),
			}, "name", "target_group_id", "port"),
		},
		{
			Name:        "lb_delete",
			Description: "Delete a load balancer by id (from lb_list).",
			InputSchema: objSchema(map[string]any{"id": uuidProp("Load balancer UUID. Required."), "confirmed": confirmedProp(), "wait": boolProp(deleteWaitDesc)}, "id"),
		},
		{
			Name:        "vpc_list",
			Description: "List VPCs in the project (id, name, default, type). Read-only.",
			InputSchema: objSchema(map[string]any{}),
		},
		{
			Name:        "vpc_get",
			Description: "Get full details of one VPC by id (from vpc_list). Read-only.",
			InputSchema: objSchema(map[string]any{"id": withMinLength(uuidProp("VPC UUID (from vpc_list). Required."))}, "id"),
		},
		{
			Name:        "vpc_create",
			Description: "Create a VPC (async). The VPC only: add a subnet with subnet_create — lb_create refuses a VPC without one.",
			InputSchema: objSchema(map[string]any{
				"name":        strProp("VPC name. Required."),
				"description": strProp("Optional description."),
				"confirmed":   confirmedProp(),
			}, "name"),
		},
		{
			Name:        "vpc_delete",
			Description: "Delete a VPC by id (from vpc_list) (async). Remove its subnets and resources first.",
			InputSchema: objSchema(map[string]any{
				"id":        uuidProp("VPC UUID (from vpc_list). Required."),
				"confirmed": confirmedProp(),
				"wait":      boolProp(deleteWaitDesc),
			}, "id"),
		},
		{
			Name:        "vpc_operation",
			Description: "Poll a VPC async operation by id (from vpc_create/delete, vpc_route_create/delete). Returns {done, error, elapsed_sec, resource_status}. Read-only.",
			InputSchema: objSchema(map[string]any{"operation_id": uuidProp("Operation UUID. Required."), "wait_seconds": opWaitProp()}, "operation_id"),
		},
		{
			Name:        "vpc_routes",
			Description: "List static routes of a VPC (id, subnet, next_hop_type, status). Read-only.",
			InputSchema: objSchema(map[string]any{"vpc_id": uuidProp("VPC UUID (from vpc_list). Required.")}, "vpc_id"),
		},
		{
			Name:        "vpc_route_create",
			Description: "Add a static route to a VPC (async). Destination is a CIDR; the next hop is a VM interface (next_hop_vm_id+next_hop_interface_id), a VIP (next_hop_vip_id), or a Magic Router (next_hop_magic_router_id+next_hop_az).",
			InputSchema: objSchema(map[string]any{
				"vpc_id":                   uuidProp("VPC UUID."),
				"subnet":                   cidrProp("Destination CIDR, e.g. 192.168.0.0/24."),
				"next_hop_vm_id":           uuidProp("VM UUID in the VPC's project."),
				"next_hop_interface_id":    uuidProp("VM interface UUID."),
				"next_hop_vip_id":          uuidProp("Virtual IP UUID."),
				"next_hop_magic_router_id": uuidProp("Magic Router UUID."),
				"next_hop_az":              strProp("Magic Router zone name, e.g. ru.AZ-1."),
				"description":              strProp("Route description."),
				"confirmed":                confirmedProp(),
			}, "vpc_id", "subnet"),
		},
		{
			Name:        "vpc_route_delete",
			Description: "Delete a static route from a VPC by id (from vpc_routes) (async). If deleting, returns status: deleting (already_deleting: true, 0 DELETE, no prompt); if deleted or absent, returns already_deleted (0 DELETE, no prompt; NOT_FOUND with --allow-project).",
			InputSchema: objSchema(map[string]any{
				"vpc_id":    uuidProp("VPC UUID. Required."),
				"route_id":  uuidProp("Static route UUID (from vpc_routes). Required."),
				"confirmed": confirmedProp(),
			}, "vpc_id", "route_id"),
		},
		{
			Name:        "dns_zones",
			Description: "List DNS zones in the project, public and private (id, name, domain, visibility, state, confirm_state of a public zone, valid, delegated). Read-only.",
			InputSchema: objSchema(map[string]any{}),
		},
		{
			Name:        "dns_zone_get",
			Description: "Get full details of one DNS zone by id (from dns_zones). Read-only.",
			InputSchema: objSchema(map[string]any{
				"id":   withMinLength(uuidProp("Zone UUID (from dns_zones). Required.")),
				"type": enumProp("Zone visibility. Optional: evo finds it by the id.", "public", "private"),
			}, "id"),
		},
		{
			Name:        "dns_zone_create",
			Description: "Create a DNS zone, public or private. A public zone serves traffic only once the domain is delegated (the answer holds the validation record); a private zone resolves only in the VPC it is linked to: vpc_id, else the project's default VPC (named in the preview).",
			InputSchema: objSchema(map[string]any{
				"domain":      strProp("Zone FQDN, e.g. 'example.com.' (required)."),
				"name":        strProp("Zone display name. Optional; default = domain."),
				"type":        enumProp("Zone visibility (default public).", "public", "private"),
				"description": strProp("Optional zone description."),
				"vpc_id":      uuidProp("Private zone: the VPC it resolves in. Default: the project's default VPC."),
				"confirmed":   confirmedProp(),
			}, "domain"),
		},
		{
			Name:        "dns_zone_delete",
			Description: "Delete a DNS zone by id (from dns_zones) AND its records. First remove each private zone VPC link with dns_zone_unlink. Waits up to 45 s: deleted, or deleting with operation_id (dns_operation).",
			InputSchema: objSchema(map[string]any{
				"id":        uuidProp("Zone UUID (from dns_zones). Required."),
				"type":      enumProp("Zone visibility. Optional: evo finds it by the id.", "public", "private"),
				"confirmed": confirmedProp(),
				"wait":      boolProp(deleteWaitDesc),
			}, "id"),
		},
		{
			Name:        "dns_zone_unlink",
			Description: "Unlink one VPC from a private DNS zone. The zone stops resolving in that VPC. See linkedVpcIds in dns_zone_get.",
			InputSchema: objSchema(map[string]any{
				"zone_id":   uuidProp("Private zone UUID (from dns_zones). Required."),
				"vpc_id":    uuidProp("VPC UUID from the zone's linkedVpcIds. Required."),
				"confirmed": confirmedProp(),
			}, "zone_id", "vpc_id"),
		},
		{
			Name:        "dns_operation",
			Description: "Poll a DNS async operation by id (from dns_zone_create/delete/unlink, dns_record_create/delete). Returns {done, error, elapsed_sec, resource_status}. Read-only.",
			InputSchema: objSchema(map[string]any{"operation_id": uuidProp("Operation UUID. Required."), "wait_seconds": opWaitProp()}, "operation_id"),
		},
		{
			Name:        "dns_records",
			Description: "List resource records of a DNS zone (id, name, type, values, ttl). Read-only.",
			InputSchema: objSchema(map[string]any{
				"zone_id": uuidProp("Zone UUID (from dns_zones). Required."),
				"type":    enumProp("Zone visibility. Optional: evo finds it by the id.", "public", "private"),
			}, "zone_id"),
		},
		{
			Name:        "dns_record_get",
			Description: "Get one DNS record by id (from dns_records). Read-only.",
			InputSchema: objSchema(map[string]any{
				"record_id": withMinLength(uuidProp("Record UUID (from dns_records). Required.")),
				"type":      enumProp("Zone visibility. Optional: evo finds it by the id.", "public", "private"),
			}, "record_id"),
		},
		{
			Name:        "dns_record_create",
			Description: "Add a DNS record to a zone (async).",
			InputSchema: objSchema(map[string]any{
				"zone_id":     uuidProp("Zone UUID (from dns_zones). Required."),
				"name":        strProp("Record name/host (e.g. 'www' or '@'). Required."),
				"record_type": enumProp("a, aaaa, cname, mx, ns, spf, txt, caa, srv (any case). Required.", dnsRecordTypes...),
				"value":       strProp("Single record value (e.g. an IP for A). Use this or 'values', not both."),
				"values":      map[string]any{"type": "array", "description": "Multiple record values.", "items": map[string]any{"type": "string"}},
				"ttl":         atLeast(0, intProp("TTL seconds (default 300).")),
				"type":        enumProp("Zone visibility. Optional: evo finds it by the id.", "public", "private"),
				"confirmed":   confirmedProp(),
			}, "zone_id", "name", "record_type"),
		},
		{
			Name:        "dns_record_delete",
			Description: "Delete a DNS record by id (from dns_records) (async).",
			InputSchema: objSchema(map[string]any{
				"record_id": uuidProp("Record UUID (from dns_records). Required."),
				"type":      enumProp("Zone visibility. Optional: evo finds it by the id.", "public", "private"),
				"confirmed": confirmedProp(),
				"wait":      boolProp(deleteWaitDesc),
			}, "record_id"),
		},
		{
			Name:        "secret_list",
			Description: "List secrets in the project (id, name, path, description) from Cloud.ru Secret Management. Read-only — does NOT return values. secretmanager.api.cloud.ru (v2).",
			InputSchema: objSchema(map[string]any{}),
		},
		{
			Name:        "secret_get",
			Description: "Get one secret's metadata by path (from secret_list): folder, labels, versions, KMS key. Read-only — does NOT return the value.",
			InputSchema: objSchema(map[string]any{"path": withMinLength(strProp("Secret path (folder/name, from secret_list). Required."))}, "path"),
		},
		{
			Name:        "secret_value",
			Description: "Retrieve the DECRYPTED value of a secret by path. Sensitive — returns the plaintext value; never store it in logs or files. Changes nothing.",
			InputSchema: objSchema(map[string]any{
				"path":      strProp("Secret path (folder/name). Required."),
				"version":   intProp("Specific version number (default: latest)."),
				"confirmed": confirmedPropNote("The answer holds the decrypted secret value."),
			}, "path"),
		},
		{
			Name:        "secret_create",
			Description: "Store a new secret at a path (value is Base64-encoded internally; never echoed back). Path 'folder/name' places it in a folder.",
			InputSchema: objSchema(map[string]any{
				"path":        strProp("Secret path: 'name' at root, or 'folder/name'. Required."),
				"value":       strProp("Secret value (plaintext; stored encrypted). Required."),
				"description": strProp("Optional description."),
				"kms_key_id":  uuidProp("Optional KMS key id for encryption."),
				"confirmed":   confirmedProp(),
			}, "path", "value"),
		},
		{
			Name:        "secret_add_version",
			Description: "Add a new value version to an existing secret (rotation). Every call adds a version: a repeat adds one more.",
			InputSchema: objSchema(map[string]any{
				"path":      strProp("Secret path (from secret_list). Required."),
				"value":     strProp("New secret value (plaintext). Required."),
				"confirmed": confirmedProp(),
			}, "path", "value"),
		},
		{
			Name:        "secret_delete",
			Description: "Delete a secret by path AND all its versions. force defaults to true: a secret with active versions or one other resources use is deleted too (Secret Manager specification); force=false lets the API refuse such a secret. The preview names the force the delete goes with.",
			InputSchema: objSchema(map[string]any{
				"path":      strProp("Secret path (from secret_list). Required."),
				"force":     boolPropTrue("Delete the secret even if it has active versions or other resources use it (default true)."),
				"confirmed": confirmedProp(),
			}, "path"),
		},
		{
			Name:        "ar_list",
			Description: "List Artifact Registry registries in the project (id, name, type, status, public, tariff). Read-only. A registry holds Docker images and Helm charts: the image source for Container Apps and Kubernetes.",
			InputSchema: objSchema(map[string]any{}),
		},
		{
			Name:        "ar_get",
			Description: "Get full details of one Artifact Registry registry by id (from ar_list). Read-only.",
			InputSchema: objSchema(map[string]any{"id": withMinLength(uuidProp("Registry UUID (from ar_list). Required."))}, "id"),
		},
		{
			Name:        "ar_create",
			Description: "Create an Artifact Registry registry (async); refuses a name an existing registry has (ar_list). registry_type=DOCKER (default), DEBIAN, RPM, GENERIC, PYPI or NPM. Poll ar_operation; then push images via docker login to <registry>.cr.cloud.ru.",
			InputSchema: objSchema(map[string]any{
				"name":          strProp("Registry name. Required."),
				"registry_type": enumProp("Registry type: DOCKER (default), DEBIAN, RPM, GENERIC, PYPI, NPM.", "DOCKER", "DEBIAN", "RPM", "GENERIC", "PYPI", "NPM"),
				"public":        boolProp("Make the registry public (default false)."),
				"tariff":        enumProp("Tariff: BASIC (default) or PREMIUM.", "BASIC", "PREMIUM"),
				"confirmed":     confirmedProp(),
			}, "name"),
		},
		{
			Name:        "ar_delete",
			Description: "Delete an Artifact Registry registry by id (from ar_list) AND its artifacts (async).",
			InputSchema: objSchema(map[string]any{
				"id":        uuidProp("Registry UUID (from ar_list). Required."),
				"confirmed": confirmedProp(),
				"wait":      boolProp(deleteWaitDesc),
			}, "id"),
		},
		{
			Name:        "ar_operation",
			Description: "Poll an Artifact Registry async operation by id (from ar_create/ar_delete). Returns {done, error, elapsed_sec, resource_status}. Read-only.",
			InputSchema: objSchema(map[string]any{"operation_id": uuidProp("Operation UUID. Required."), "wait_seconds": opWaitProp()}, "operation_id"),
		},
		{
			Name:        "billing_balance",
			Description: "Balance of the billing agreement (RUB, active flag, raw agreement object). Read-only. Needs CLOUDRU_AGREEMENT_ID: no API gives the balance by project, and only organization and cost administrators see the agreement id. A server bound to its project (evo mcp --allow-project) refuses it: CONFIG_INVALID. The endpoint is not in Cloud.ru's published API specs: best effort, may change without notice. " + readOnlyTaskNote,
			InputSchema: objSchema(map[string]any{}),
		},
		{
			Name:        "billing_consumption",
			Description: "Consumption cost for a date range, by the agreement (CLOUDRU_AGREEMENT_ID) or, without it, by the project; scope in the answer says which. By service: total and by_service (sorted by cost) exclude VAT, total_with_nds and cost_with_nds include it; records. Read-only. Roles: the agreement — organization or cost administrator; the project — project administrator (platform.project.admin). " + readOnlyTaskNote,
			InputSchema: objSchema(map[string]any{
				"start":      strProp("Start date YYYY-MM-DD. Required."),
				"end":        strProp("End date YYYY-MM-DD (default = start)."),
				"project_id": uuidProp("Project UUID to read the consumption of (default: the current project when CLOUDRU_AGREEMENT_ID is not set; with it, the whole agreement)."),
			}, "start"),
		},
		{
			Name:        "billing_finops",
			Description: "FinOps report (read-only): cost by service, anomalies vs the previous same-length period, daily burn-rate, balance runway in days, projected zero date, optional budget check. Costs exclude VAT; total_cost_with_nds, daily_burn_with_nds, cost_with_nds of by_service and prev_with_nds/now_with_nds of anomalies include it; runway and budget use the costs excluding VAT. Same filter as billing_consumption; without CLOUDRU_AGREEMENT_ID the balance and runway are unknown. " + readOnlyTaskNote,
			InputSchema: objSchema(map[string]any{
				"start":      strProp("Start date YYYY-MM-DD. Optional; default = end - days + 1."),
				"end":        strProp("End date YYYY-MM-DD. Optional; default = today."),
				"days":       inRange(1, maxFinopsDays, intProp("Window length in days if start omitted: 1-366 (default 30).")),
				"budget":     intProp("Monthly budget in RUB → projected-monthly threshold check (optional)."),
				"project_id": uuidProp("Project UUID (default: the current project when CLOUDRU_AGREEMENT_ID is not set; with it, the whole agreement)."),
			}),
		},
		{
			Name:        "metrics_history",
			Description: "Read a metric's history over a recent window: time series {metric labels, values, timestamps}. Prefer it over polling vm_get/k8s_get for 'is the service healthy, how is the CPU'. Read-only. Data comes only if the project has a monitoring tenant; otherwise the API says 'tenant not found'.",
			InputSchema: objSchema(map[string]any{
				"match": strProp("Metric name / PromQL name selector (e.g. cpu_usage, node_load1). Required."),
				"since": strProp("Look-back window: 30m, 1h, 6h, 1d or a number of minutes as a string, e.g. \"90\" (default 1h; at most 24h — the API's limit, longer is refused)."),
			}, "match"),
		},
		{
			Name:        "metrics_scrape",
			Description: "Service Monitoring — current metric values in Prometheus text exposition (read-only snapshot of all/matched metrics right now). Use match to filter; omit for everything.",
			InputSchema: objSchema(map[string]any{
				"match": strProp("PromQL selector, e.g. {__name__=~\"cpu.*\"} (optional; default = all metrics)."),
			}),
		},
		{
			Name:        "audit_events",
			Description: "Who did what in the project: control-plane events (create, delete, modify of VMs, DBs, k8s, S3, IAM, …) with actor, action, resource, time — for 'who deleted X, what changed'. Read-only. Paginated via next_page_token. Cloud.ru support enables access to audit logs; until then the API answers 401 and the tool says audit is not enabled for the project.",
			InputSchema: objSchema(map[string]any{
				"since":      strProp("Look-back window: 30m, 1h, 3h, 1d or a number of minutes as a string, e.g. \"90\" (default 1h; keep short — API recommends ≤30min for chatty projects)."),
				"page_size":  intProp("Max events per page (default 100, at most 500)."),
				"page_token": strProp("Continuation token from a previous call's next_page_token (optional)."),
			}),
		},
		{
			Name:        "cert_list",
			Description: "List TLS certificates in the project; filter by name, dns_name, common_name, type, state. TLS ends on the VM or app that serves the site — the load balancer is L4 TCP without TLS. Read-only.",
			InputSchema: objSchema(map[string]any{
				"name":        strProp("Name or part of the certificate name (optional)."),
				"dns_name":    strProp("One of the certificate's DNS names, e.g. example.com (optional)."),
				"common_name": strProp("Partial common-name (CN) filter (optional)."),
				"type":        strProp("CERTIFICATE_TYPE_IMPORTED | CERTIFICATE_TYPE_SELF_SIGNED | CERTIFICATE_TYPE_LETS_ENCRYPT (optional)."),
				"state":       strProp("CERTIFICATE_STATE_ACTIVE | CERTIFICATE_STATE_EXPIRED (optional)."),
			}),
		},
		{
			Name:        "cert_get",
			Description: "Get one certificate by id (metadata, primary version, expiry, status). Read-only.",
			InputSchema: objSchema(map[string]any{"id": withMinLength(uuidProp("Certificate id. Required."))}, "id"),
		},
		{
			Name:        "cert_issue_le",
			Description: "Issue a FREE Let's Encrypt TLS certificate for one or more domains (async). App-side TLS: lb_create is L4 TCP, so HTTPS ends on the VM (web server holds or issues it). Domains must have delegated Evolution DNS zones (else ERROR_CODE_NOT_DELEGATED). Follow next_tool/next_args: cert_operation (UUID id), else cert_get/cert_list.",
			InputSchema: objSchema(map[string]any{
				"name":        strProp("Display name for the certificate. Required."),
				"dns_names":   map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Domains for CN/SAN, e.g. [\"example.com\",\"www.example.com\"]. Required."},
				"description": strProp("Optional description."),
				"confirmed":   confirmedProp(),
			}, "name", "dns_names"),
		},
		{
			Name:        "cert_import",
			Description: "Import your own certificate. server_certificate and private_key are PEM, as it is or Base64-encoded.",
			InputSchema: objSchema(map[string]any{
				"name":                     strProp("Display name. Required."),
				"server_certificate":       strProp("Public cert: PEM, as it is or Base64-encoded. Required."),
				"private_key":              strProp("Private key: PEM, as it is or Base64-encoded. Required."),
				"intermediate_certificate": strProp("Intermediate chain: PEM, as it is or Base64-encoded (optional)."),
				"description":              strProp("Optional description."),
				"confirmed":                confirmedProp(),
			}, "name", "server_certificate", "private_key"),
		},
		{
			Name:        "cert_renew",
			Description: "Ask Let's Encrypt to renew a certificate (async). Follow next_tool/next_args: poll cert_operation (UUID id), else cert_get. Every call sends a renewal request: a repeat sends another.",
			InputSchema: objSchema(map[string]any{"certificate_id": uuidProp("Certificate id. Required."), "confirmed": confirmedProp()}, "certificate_id"),
		},
		{
			Name:        "cert_delete",
			Description: "Permanently delete a certificate. If a service uses it, deleting it can break HTTPS (force=true deletes it anyway).",
			InputSchema: objSchema(map[string]any{
				"id":        uuidProp("Certificate id. Required."),
				"confirmed": confirmedProp(),
				"force":     boolProp("Delete even if the certificate is in use by other services (default false)."),
			}, "id"),
		},
		{
			Name:        "cert_usage",
			Description: "List the resources that USE a certificate. Check before deleting it. Read-only.",
			InputSchema: objSchema(map[string]any{"id": uuidProp("Certificate id. Required.")}, "id"),
		},
		{
			Name:        "cert_versions",
			Description: "List a certificate's versions (id, CN, DNS names, status, expiry), all pages. Read-only.",
			InputSchema: objSchema(map[string]any{"certificate_id": uuidProp("Certificate id. Required.")}, "certificate_id"),
		},
		{
			Name:        "cert_private_key",
			Description: "Return the SECRET private key of a certificate version: privateKey is PEM text, decoded from the API's Base64 (key_format: pem; base64 if the API's value is not a Base64 PEM). cert_import takes PEM or Base64.",
			InputSchema: objSchema(map[string]any{
				"certificate_id": uuidProp("Certificate id. Required."),
				"version_id":     intProp("Version number; 0 or omitted = latest version."),
				"confirmed":      confirmedPropNote("The answer holds the plaintext private key."),
			}, "certificate_id"),
		},
		{
			Name:        "cert_operation",
			Description: "Poll a certificate operation (issue/renew) by id until done=true. Returns {done, error, elapsed_sec, resource_status}. Read-only.",
			InputSchema: objSchema(map[string]any{"operation_id": uuidProp("Operation id from cert_issue_le/cert_renew. Required."), "wait_seconds": opWaitProp()}, "operation_id"),
		},
		{
			Name:        "s3_buckets",
			Description: "List Object Storage (S3) buckets. Read-only. s3.cloud.ru (S3-compatible).",
			InputSchema: objSchema(map[string]any{}),
		},
		{
			Name:        "s3_ls",
			Description: "List objects in an S3 bucket (key, size, last_modified). Read-only.",
			InputSchema: objSchema(map[string]any{
				"bucket":   strProp("Bucket name. Required."),
				"prefix":   strProp("Key prefix filter (optional)."),
				"max_keys": intProp("Max objects to return (default 1000)."),
			}, "bucket"),
		},
		{
			Name:        "s3_get",
			Description: "Download an S3 object up to 10 MiB (a larger one is refused with USAGE: use an S3 client or the console). Returns text inline (utf-8) when small & valid, else base64. Read-only.",
			InputSchema: objSchema(map[string]any{
				"bucket": strProp("Bucket name. Required."),
				"key":    strProp("Object key. Required."),
			}, "bucket", "key"),
		},
		{
			Name:        "s3_put",
			Description: "Upload an S3 object from inline content (content) or base64 (content_base64); stored objects are billed. Every call writes the object again.",
			InputSchema: objSchema(map[string]any{
				"bucket":         strProp("Bucket name. Required."),
				"key":            strProp("Object key. Required."),
				"content":        strProp("Inline text content to upload."),
				"content_base64": strProp("Base64-encoded binary content (alternative to content)."),
				"content_type":   strProp("MIME type (default application/octet-stream)."),
				"confirmed":      confirmedProp(),
			}, "bucket", "key"),
		},
		{
			Name:        "s3_rm",
			Description: "Delete an S3 object.",
			InputSchema: objSchema(map[string]any{
				"bucket":    strProp("Bucket name. Required."),
				"key":       strProp("Object key. Required."),
				"confirmed": confirmedProp(),
			}, "bucket", "key"),
		},
		{
			Name:        "s3_bucket_create",
			Description: "Create an Object Storage (S3) bucket. Use this when a bucket doesn't exist yet (s3_put needs an existing bucket). A bucket you already own answers already_exists with no question: this call did not create it.",
			InputSchema: objSchema(map[string]any{
				"bucket":    strProp("New bucket name: 3-63 lowercase letters, digits, dots and hyphens, unique within the tenant. Required."),
				"s3_region": strProp("S3 region: only ru-central-1 is accepted (the API answers 'unexpected region' otherwise). Optional; default: the configured S3 region."),
				"confirmed": confirmedProp(),
			}, "bucket"),
		},
		{
			Name:        "s3_bucket_delete",
			Description: "Delete an EMPTY S3 bucket.",
			InputSchema: objSchema(map[string]any{
				"bucket":    strProp("Bucket name. Required."),
				"confirmed": confirmedProp(),
			}, "bucket"),
		},
		{
			Name:        "stack_plan",
			Description: "Plan a multi-resource stack from one declarative manifest. Read-only: returns a job_id and a rate-card cost estimate — show it to the user, get explicit approval, then stack_apply. Use it for any multi-service deploy instead of calling pg_create, provision, … yourself: the engine runs the chain. manifest = {name, vpc?{name}, postgres?{name,cpu,ram,storage_gb,no_backup}, kafka?{name,cpu,ram,storage_gib,brokers}, redis?{name,cpu,ram,storage_gb,shards,replicas,type}, k8s?{name,version,cpu,ram_gb,master_count,kube_api_internet}, registry?{name,registry_type,public}, snat?{name,zone}, vm?{name,private,flavor,image,zone}, nlb?{name,port,target_port,external,target(default 'vm')}, dns?{zone_id,name,record_type,target(default 'lb'→LB public IP)}, secrets?[{path,value}], s3?[{bucket,key,content}]} (a taken path or key is refused). vm.image and vm.zone (name or UUID) default to the server's CLOUDRU_IMAGE_ID and CLOUDRU_REGION; a VM stack is refused when either is missing or unknown.",
			InputSchema: objSchema(map[string]any{
				"manifest": map[string]any{"type": "object", "description": "Declarative stack spec (see description)."},
			}, "manifest"),
		},
		{
			Name:        "stack_apply",
			Description: "Apply a planned stack (from stack_plan). Starts the steps that are ready and returns a compact status: over MCP within ~45 s — a VM still coming up stays pending (details: creating) and stack_status finishes it; the CLI waits for the VM. Postgres, Kafka, Redis, k8s and NLB only start. access_files maps VM steps to their owner's password files. Then poll stack_status(job_id) until status=done; do not orchestrate the resources yourself.",
			InputSchema: objSchema(map[string]any{
				"job_id":    jobIDProp("Job id from stack_plan. Required."),
				"confirmed": confirmedProp(),
			}, "job_id"),
		},
		{
			Name:        "stack_status",
			Description: "Poll a stack: compact progress {status, done[], running[], pending[], details{step: reason} of a step not done, error_reasons{step: reason code, e.g. USAGE, NOT_FOUND, API_ERROR} of a step in error, attempts{step: n}, outputs{postgres,vm,tg,lb,…; lb_external_ip once the balancer has a public address}, access_files{step} for the owner}. For a job started by stack_apply each call advances the deploy and waits (up to wait_seconds): a few calls cover a long deploy. A planned job (stack_plan without stack_apply) is reported, never started. Keep polling until status=done (then read outputs) or status=error. status=deleting (with deleting[]): a teardown not finished, which stack_status does not move — call stack_destroy again (next_tool) until destroyed. The job lives on disk: after a lost context poll the job_id again.",
			InputSchema: objSchema(map[string]any{
				"job_id":       jobIDProp("Job id. Required."),
				"wait_seconds": inRange(1, stackStatusMaxWait, intProp("How long this call may block while advancing, in seconds (default and at most 20). Fewer calls for a long deploy.")),
			}, "job_id"),
		},
		{
			Name:        "stack_destroy",
			Description: "Tear down every resource of a stack, in reverse order. status=destroyed: everything is gone. status=deleting (exit 0): the VM, secrets and S3 objects are gone, the resources in 'deleting' (Postgres, Kafka, Redis, k8s, NLB, …) are still being deleted by the cloud for minutes — call stack_destroy with confirmed=true again (next_tool) until it answers destroyed. A destroyed job answers already_destroyed without the question; a deleting one is asked about again and re-checked.",
			InputSchema: objSchema(map[string]any{
				"job_id":    jobIDProp("Job id. Required."),
				"confirmed": confirmedProp(),
			}, "job_id"),
		},
	}
}

// registerHandlers wires the handler functions for this registry instance.
func (s *Registry) registerHandlers() {
	s.handlers = map[string]toolHandler{
		"deploy":               s.handleDeploy,
		"provision":            s.gated("provision", s.planProvision),
		"status":               s.handleStatus,
		"list":                 s.handleList,
		"vm_get":               s.handleVMGet,
		"vm_history":           s.handleVMHistory,
		"vm_console":           s.handleVMConsole,
		"vm_start":             s.gated("vm_start", s.planVMPower("vm_start")),
		"vm_stop":              s.gated("vm_stop", s.planVMPower("vm_stop")),
		"vm_reboot":            s.gated("vm_reboot", s.planVMPower("vm_reboot")),
		"vm_resize":            s.gated("vm_resize", s.planVMResize()),
		"vm_list":              s.handleVMList,
		"logs":                 s.handleLogs,
		"destroy":              s.handleDestroy,
		"list_zones":           s.handleListZones,
		"image_list":           s.handleImageList,
		"list_images":          s.handleListImages,
		"marketplace_list":     s.handleMarketplaceList,
		"image_create":         s.gated("image_create", s.planImageCreate),
		"image_get":            s.handleImageGet,
		"fip_attach":           s.gated("fip_attach", s.planFipAttach),
		"image_delete":         s.gated("image_delete", s.planImageDelete),
		"deploy_plan":          s.handleDeployPlan,
		"deploy_apply":         s.gated("deploy_apply", s.planDeployApply),
		"list_flavors":         s.handleListFlavors,
		"list_disk_types":      s.handleListDiskTypes,
		"list_subnets":         s.handleListSubnets,
		"list_security_groups": s.handleListSecurityGroups,
		"list_floating_ips":    s.handleListFloatingIPs,
		"list_interfaces":      s.handleListInterfaces,
		"interface_get":        s.handleInterfaceGet,
		"release_floating_ip":  s.gated("release_floating_ip", s.planReleaseFloatingIP),
		"open_ports":           s.gated("open_ports", s.planOpenPorts),
		"close_ports":          s.gated("close_ports", s.planClosePorts),
		"sg_rule_create":       s.gated("sg_rule_create", s.planSGRuleCreate),
		"sg_rule_delete":       s.gated("sg_rule_delete", s.planSGRuleDelete),
		"snat_list":            s.handleSnatList,
		"snat_create":          s.gated("snat_create", s.planSnatCreate),
		"snat_delete":          s.gated("snat_delete", s.networkDeletePlan("snat_create", s.planSnatDelete)),
		"subnet_create":        s.gated("subnet_create", s.planSubnetCreate),
		"subnet_delete":        s.gated("subnet_delete", s.planSubnetDelete),
		"k8s_list":             s.handleK8sList,
		"k8s_get":              s.handleK8sGet,
		"k8s_options":          s.handleK8sOptions,
		"k8s_plan":             s.handleK8sPlan,
		"k8s_create":           s.gated("k8s_create", s.planK8sCreate),
		"k8s_kubeconfig":       s.gated("k8s_kubeconfig", s.planK8sKubeconfig),
		"k8s_delete":           s.gated("k8s_delete", s.planK8sDelete),
		"k8s_upgrade":          s.gated("k8s_upgrade", s.planK8sUpgrade),
		"k8s_operation":        s.handleK8sOperation,
		"k8s_add_nodepool":     s.gated("k8s_add_nodepool", s.planK8sAddNodePool),
		"k8s_nodepools":        s.handleK8sNodePools,
		"k8s_nodepool_get":     s.handleK8sNodePoolGet,
		"k8s_nodepool_scale":   s.gated("k8s_nodepool_scale", s.planK8sNodePoolScale),
		"k8s_nodepool_upgrade": s.gated("k8s_nodepool_upgrade", s.planK8sNodePoolUpgrade),
		"k8s_nodepool_delete":  s.gated("k8s_nodepool_delete", s.planK8sNodePoolDelete),
		"k8s_addons":           s.handleK8sAddons,
		"k8s_addon_versions":   s.handleK8sAddonVersions,
		"k8s_add_addon":        s.gated("k8s_add_addon", s.planK8sAddAddon),
		"k8s_kubectl":          s.gated("k8s_kubectl", s.planK8sKubectl),
		"k8s_apply":            s.gated("k8s_apply", s.planK8sApply),
		"k8s_helm":             s.gated("k8s_helm", s.planK8sHelm),
		"backup_list":          s.handleBackupList,
		"backup_get":           s.handleBackupGet,
		"backup_create":        s.gated("backup_create", s.planBackupCreate),
		"backup_restore":       s.gated("backup_restore", s.planBackupRestore),
		"backup_delete":        s.gated("backup_delete", s.planBackupDelete),
		"disk_list":            s.handleDiskList,
		"disk_get":             s.handleDiskGet,
		"disk_create":          s.gated("disk_create", s.planDiskCreate),
		"disk_attach":          s.gated("disk_attach", s.planDiskAttach),
		"disk_detach":          s.gated("disk_detach", s.planDiskDetach),
		"disk_resize":          s.gated("disk_resize", s.planDiskResize),
		"disk_delete":          s.gated("disk_delete", s.planDiskDelete),
		"ca_list":              s.handleCaList,
		"ca_get":               s.handleCaGet,
		"ca_deploy":            s.gated("ca_deploy", s.planCaDeploy),
		"ca_delete":            s.gated("ca_delete", s.planCaDelete),
		"ca_logs":              s.handleCaLogs,
		"ca_start":             s.gated("ca_start", s.planCaStartStop("start")),
		"ca_stop":              s.gated("ca_stop", s.planCaStartStop("stop")),
		"iam_service_accounts": s.handleIamServiceAccounts,
		"org_projects":         s.handleOrgProjects,
		"org_quotas":           s.handleOrgQuotas,
		"whoami":               s.handleWhoami,
		"agent_skill":          s.handleAgentSkill,
		"doctor":               s.handleDoctor,
		"history":              s.handleHistory,
		"pg_list":              s.handlePgList,
		"pg_get":               s.handlePgGet,
		"pg_versions":          s.handlePgVersions,
		"pg_specs":             s.handlePgSpecs,
		"pg_create":            s.gated("pg_create", s.planPgCreate),
		"pg_delete":            s.gated("pg_delete", s.planPgDelete),
		"pg_operation":         s.handlePgOperation,
		"kafka_list":           s.handleKafkaList,
		"kafka_get":            s.handleKafkaGet,
		"kafka_versions":       s.handleKafkaVersions,
		"kafka_specs":          s.handleKafkaSpecs,
		"kafka_create":         s.gated("kafka_create", s.planKafkaCreate),
		"kafka_delete":         s.gated("kafka_delete", s.planKafkaDelete),
		"kafka_operation":      s.handleKafkaOperation,
		"redis_list":           s.handleRedisList,
		"redis_get":            s.handleRedisGet,
		"redis_versions":       s.handleRedisVersions,
		"redis_specs":          s.handleRedisSpecs,
		"redis_create":         s.gated("redis_create", s.planRedisCreate),
		"redis_delete":         s.gated("redis_delete", s.planRedisDelete),
		"redis_operation":      s.handleRedisOperation,
		"pg_databases":         s.handlePgDatabases,
		"pg_db_create":         s.gated("pg_db_create", s.planPgDbCreate),
		"pg_db_delete":         s.gated("pg_db_delete", s.planPgDbDelete),
		"pg_users":             s.handlePgUsers,
		"pg_user_create":       s.gated("pg_user_create", s.planPgUserCreate),
		"pg_user_delete":       s.gated("pg_user_delete", s.planPgUserDelete),
		"pg_backups":           s.handlePgBackups,
		"pg_backup_create":     s.gated("pg_backup_create", s.planPgBackupCreate),
		"lb_list":              s.handleLbList,
		"lb_get":               s.handleLbGet,
		"lb_operation":         s.handleLbOperation,
		"lb_create":            s.gated("lb_create", s.planLbCreate),
		"lb_delete":            s.gated("lb_delete", s.planLbDelete),
		"tg_list":              s.handleTgList,
		"tg_get":               s.handleTgGet,
		"tg_create":            s.gated("tg_create", s.planTgCreate),
		"tg_delete":            s.gated("tg_delete", s.planTgDelete),
		"vpc_list":             s.handleVpcList,
		"vpc_get":              s.handleVpcGet,
		"vpc_create":           s.gated("vpc_create", s.planVpcCreate),
		"vpc_delete":           s.gated("vpc_delete", s.planVpcDelete),
		"vpc_operation":        s.handleVpcOperation,
		"vpc_routes":           s.handleVpcRoutes,
		"vpc_route_create":     s.gated("vpc_route_create", s.planVpcRouteCreate),
		"vpc_route_delete":     s.gated("vpc_route_delete", s.networkDeletePlan("vpc_route_create", s.planVpcRouteDelete)),
		"dns_zones":            s.handleDnsZones,
		"dns_zone_get":         s.handleDnsZoneGet,
		"dns_zone_create":      s.gated("dns_zone_create", s.planDnsZoneCreate),
		"dns_zone_delete":      s.gated("dns_zone_delete", s.planDnsZoneDelete),
		"dns_zone_unlink":      s.gated("dns_zone_unlink", s.planDnsZoneUnlink),
		"dns_operation":        s.handleDnsOperation,
		"dns_records":          s.handleDnsRecords,
		"dns_record_get":       s.handleDnsRecordGet,
		"dns_record_create":    s.gated("dns_record_create", s.planDnsRecordCreate),
		"dns_record_delete":    s.gated("dns_record_delete", s.networkDeletePlan("dns_record_create", s.planDnsRecordDelete)),
		"secret_list":          s.handleSecretList,
		"secret_get":           s.handleSecretGet,
		"secret_value":         s.gated("secret_value", s.planSecretValue),
		"secret_create":        s.gated("secret_create", s.planSecretCreate),
		"secret_add_version":   s.gated("secret_add_version", s.planSecretAddVersion),
		"secret_delete":        s.gated("secret_delete", s.planSecretDelete),
		"ar_list":              s.handleArList,
		"ar_get":               s.handleArGet,
		"ar_create":            s.gated("ar_create", s.planArCreate),
		"ar_delete":            s.gated("ar_delete", s.planArDelete),
		"ar_operation":         s.handleArOperation,
		"billing_balance":      s.handleBillingBalance,
		"billing_consumption":  s.handleBillingConsumption,
		"billing_finops":       s.handleBillingFinops,
		"metrics_history":      s.handleMetricsHistory,
		"metrics_scrape":       s.handleMetricsScrape,
		"audit_events":         s.handleAuditEvents,
		"cert_list":            s.handleCertList,
		"cert_get":             s.handleCertGet,
		"cert_issue_le":        s.gated("cert_issue_le", s.planCertIssueLE),
		"cert_import":          s.gated("cert_import", s.planCertImport),
		"cert_renew":           s.gated("cert_renew", s.planCertRenew),
		"cert_delete":          s.gated("cert_delete", s.planCertDelete),
		"cert_usage":           s.handleCertUsage,
		"cert_versions":        s.handleCertVersions,
		"cert_private_key":     s.gated("cert_private_key", s.planCertPrivateKey),
		"cert_operation":       s.handleCertOperation,
		"s3_buckets":           s.handleS3Buckets,
		"s3_ls":                s.handleS3Ls,
		"s3_get":               s.handleS3Get,
		"s3_put":               s.gated("s3_put", s.planS3Put),
		"s3_rm":                s.gated("s3_rm", s.planS3Rm),
		"s3_bucket_create":     s.gated("s3_bucket_create", s.planS3BucketCreate),
		"s3_bucket_delete":     s.gated("s3_bucket_delete", s.planS3BucketDelete),
		"stack_plan":           s.handleStackPlan,
		"stack_apply":          s.gated("stack_apply", s.planStackApply),
		"stack_status":         s.handleStackStatus,
		"stack_destroy":        s.gated("stack_destroy", s.planStackDestroy),
	}
}

// --- handlers ---

type deployViewKey struct{}
type composeFileCheckKey struct{}

// WithComposeFileCheck lets a transport confine a file selected by the
// server when the caller supplied no compose_file argument.
func WithComposeFileCheck(ctx context.Context, check func(string) error) context.Context {
	return context.WithValue(ctx, composeFileCheckKey{}, check)
}

// Resolve the file once per call, before the preview, pin lookup or upload.
// Keep it on a per-call engine so a later call can discover a different file.
func (s *Registry) deployEngine(ctx context.Context, overrides map[string]any) (*engine.Engine, error) {
	var eng *engine.Engine
	var err error
	if liveCaller(ctx) != nil {
		// The interactive command can preview locally without a project.
		eng, err = s.newEngine(overrides)
	} else {
		eng, err = s.engineFor(ctx, overrides)
	}
	if err != nil {
		return nil, err
	}
	if eng == nil {
		return nil, clierrors.ProjectRequired()
	}
	scoped := *eng
	if s.projectBound {
		view, ok := ctx.Value(deployViewKey{}).(*state.File)
		if !ok || !sameCallProject(ctx, eng.Config.ProjectID, callProject(ctx)) {
			return nil, clierrors.ProjectRequired()
		}
		scoped.DeploymentView = view
	}
	scoped.Config.ComposeFile, err = eng.Config.ResolveComposeFile()
	if err != nil {
		return nil, err
	}
	if check, ok := ctx.Value(composeFileCheckKey{}).(func(string) error); ok {
		if err := check(scoped.Config.ComposeFile); err != nil {
			return nil, err
		}
	}
	return &scoped, nil
}

func (s *Registry) handleDeploy(ctx context.Context, args map[string]any) (string, bool) {
	// image and image_id, or one of only spaces: refused before the
	// preview (break r4, R4-11).
	if _, _, err := oneOfArgs(args, imageRefNotBoth(), "image", "image_id"); err != nil {
		return failed(ctx, err, nil), true
	}
	overrides := map[string]any{}
	for arg, field := range map[string]string{
		"compose_file": "ComposeFile",
		"flavor":       "Flavor",
		"region":       "Region",
		"project_id":   "ProjectID",
		"image_id":     "ImageID",
		"image":        "Image",
		"disk_size":    "DiskSize",
	} {
		if v, ok := args[arg]; ok && v != nil && v != "" {
			overrides[field] = v
		}
	}
	eng, err := s.deployEngine(ctx, overrides)
	if err != nil {
		return failed(ctx, err, nil), true
	}
	return s.engineGated(ctx, "deploy", args,
		func(ctx context.Context, c *Caller) (string, bool) { return s.deployLive(ctx, args, eng, c) },
		func() (string, bool) {
			answer, err := s.deployAnswer(ctx, args, eng)
			if err != nil {
				return s.deployRefusal(eng, err, nil), true
			}
			return answer, true
		},
		func() (string, bool) {
			// The consent of the step that goes on with a deploy (D82) was
			// for the compose file of its hash: another file — a port
			// added since — is asked again, not deployed («Риск», R-38).
			if answer, changed := s.composeChangedSinceConsent(ctx, args, eng); changed {
				return answer, true
			}
			var buf bytes.Buffer
			eng.Printer = logAndProgress(ctx, &buf)

			force, _ := args["force"].(bool)
			pinKey := s.deployPinKey(ctx, args, eng)
			expectedTarget, needFresh, fsErr := s.redeemDeployPreview(pinKey, stringArg(args, "preview_token"), stringArg(args, "compose_hash") != "")
			if fsErr != nil {
				return s.deployRefusal(eng, clierrors.Wrap(clierrors.CodeConfigInvalid,
					i18n.T("could not update the deploy preview cache", "не удалось обновить кэш превью deploy"),
					i18n.T("Check permissions on the temporary directory and request a new deploy preview.", "Проверьте права на временный каталог и запросите новое превью deploy."),
					fsErr), nil), true
			}
			if needFresh {
				return s.deployTargetChangedPreview(ctx, args, eng)
			}
			if (expectedTarget == nil || expectedTarget.Action == "create") && eng.DeployUpdateOf(force) == nil && !eng.HasPendingDeployAttempts() {
				if s.projectBound {
					if err := engine.CheckUserAuthorizedKeys(eng.StateDir); err != nil {
						return s.deployRefusal(eng, err, nil), true
					}
				}
				if err := s.checkConfiguredImage(ctx, eng, args); err != nil {
					return s.deployRefusal(eng, err, nil), true
				}
			}
			expectedFIP, answer, changed := s.deployFloatingIPChangedSincePreview(ctx, args, eng, force, expectedTarget)
			if changed {
				return answer, true
			}
			deployCtx := ctx
			if expectedFIP != nil {
				deployCtx = engine.WithExpectedFIP(deployCtx, *expectedFIP)
			}
			var deployment engine.DeployResult
			opts := engine.DeployOptions{
				Result:              &deployment,
				ExpectedTarget:      expectedTarget,
				ExpectedComposeHash: stringArg(args, "compose_hash"),
				ComposeFile:         eng.Config.ComposeFile,
				Flavor:              eng.Config.Flavor,
				Region:              eng.Config.Region,
				Force:               force,
				NonInteractive:      true,
				Yes:                 true, // confirmed above
				Cidr:                stringArg(args, "cidr"),
				OnVMAccepted:        s.recordAcceptedDeployVM,
				MCP:                 callerOf(ctx) == nil,
			}
			// The budget of an MCP call (D69): what goes on past it is
			// answered as it is, the stages on the VM go on (vmstage).
			if left, capped := budgetLeft(ctx); capped {
				opts.Until = time.Now().Add(left)
			}

			deployErr := eng.Deploy(deployCtx, opts)
			if changedErr, changed := engine.AsFIPChoiceChanged(deployErr); changed {
				return s.deployFloatingIPChangedAnswerWithNames(ctx, args, eng, false, changedErr.Expected.Name, changedErr.Actual.Name)
			}
			if stderrors.Is(deployErr, engine.ErrComposeHashMismatch) {
				return s.composeChangedSinceConsentPreview(ctx, args, eng)
			}
			if stderrors.Is(deployErr, engine.ErrDeployTargetChanged) {
				return s.deployTargetChangedPreview(ctx, args, eng)
			}
			if ask, ok := floatingip.AsAsk(deployErr); ok {
				return s.deployAddressAskAnswer(ctx, args, eng, ask, buf.String()), true
			}

			result := deployResultFields(deployment)
			result["log"] = buf.String()
			if record := &deployment.Record; record.VMID != "" {
				if s.projectBound {
					record.ComposePath = ""
				}
				result["deployment"] = record
			}
			deployPortsOnlyFromGroups(result, eng.PortsOnlyFromGroups())
			var going *engine.InProgress
			if stderrors.As(deployErr, &going) {
				composeHash := firstNonEmptyStr(deployment.ComposeHash, deployment.Record.ComposeHash)
				var nextToken string
				if deployment.Record.VMID != "" && composeHash != "" {
					nextForce := force
					if going.Phase == "compose-up" || going.Phase == "verify" {
						nextForce = false
					}
					if tok, perr := s.issueDeployPreview(pinKey, engine.DeployTarget{
						ProjectID:   projectscope.Canonical(firstNonEmptyStr(deployment.Record.ProjectID, eng.Config.ProjectID)),
						Action:      "update",
						VMID:        deployment.Record.VMID,
						ComposeHash: composeHash,
						Cidr:        sgrules.Source(stringArg(args, "cidr")),
						Force:       nextForce,
					}, false); perr == nil {
						nextToken = tok
					}
				}
				return toJSON(deployInProgress(result, going, args, s.projectBound, nextToken, composeHash)), false
			}
			if deployErr != nil {
				return s.deployRefusal(eng, deployErr, result), true
			}
			result["status"] = "ok"
			return toJSON(result), false
		})
}

// A refusal before the engine returns a VM can still describe the existing
// Compose deployment. Only the engine result identifies work done by this call.
func (s *Registry) deployRefusal(eng *engine.Engine, err error, fields map[string]any) string {
	if fields == nil {
		fields = map[string]any{}
	}
	reason := clierrors.Reason(err)
	hideOtherProject := s.projectBound && (reason == clierrors.CodeNotFound || reason == clierrors.CodeConfigInvalid)
	if fields["deployment"] == nil && !hideOtherProject {
		if sf, readErr := eng.ReadDeploymentView(); readErr == nil {
			rec := sf.ActiveComposeDeployment()
			if rec != nil && (!s.projectBound && !eng.OutsideDeployProject(rec) ||
				s.projectBound && rec.ProjectID != "" && projectscope.Canonical(rec.ProjectID) == projectscope.Canonical(eng.Config.ProjectID)) {
				shown := *rec
				if s.projectBound {
					shown.ComposePath = ""
				}
				fields["deployment"] = &shown
			}
		}
	}
	out := deployFields(err, fields)
	if !hideOtherProject {
		if existing, _ := out["vm_id"].(string); existing == "" {
			if rec, ok := out["deployment"].(*state.DeploymentRecord); ok && rec != nil && rec.VMID != "" {
				out["vm_id"] = rec.VMID
			} else if reason != clierrors.CodeStateCorrupted {
				if vmID := s.uniqueSavedPlanVMID(eng); vmID != "" {
					out["vm_id"] = vmID
				}
			}
		}
	}
	if hideOtherProject {
		delete(out, "vm_id")
	}
	return errAnswer(err, out)
}

func (s *Registry) uniqueSavedPlanVMID(eng *engine.Engine) string {
	if eng == nil || eng.StateDir == "" || eng.Config.ProjectID == "" {
		return ""
	}
	if sf, readErr := eng.ReadDeploymentView(); readErr != nil || (sf != nil && len(sf.ActiveDeployments()) > 0) {
		return ""
	}
	wantProject := projectscope.Canonical(eng.Config.ProjectID)
	if wantProject == "" {
		return ""
	}
	if s.projectBound && !s.admitStoredProject(wantProject) {
		return ""
	}
	admits := func(p string) bool {
		if p == "" || projectscope.Canonical(p) != wantProject {
			return false
		}
		return !s.projectBound || s.admitStoredProject(p)
	}
	plans, err := deployplan.ListContinuationPlans(eng.StateDir, admits)
	if err != nil {
		return ""
	}
	now := clock.Now()
	var vmID string
	count := 0
	for _, p := range plans {
		if p == nil || p.ExpiresAt.IsZero() || now.After(p.ExpiresAt) {
			continue
		}
		id, _, ok := p.ConfirmedCreatedVM()
		if !ok || !isUUID(id) {
			continue
		}
		count++
		if count > 1 {
			return ""
		}
		vmID = id
	}
	if count != 1 {
		return ""
	}
	return vmID
}

// deployPortsOnlyFromGroups puts into the answer of deploy the ports the
// deploy found let in only from other security groups — not open to its
// source — as evo deploy --json names them, apart from the line of the
// log (the interim delta audit of 1.9, FB19I-16). The names of the groups
// are text of the cloud: the field is declared in Decl.Untrusted.
func deployPortsOnlyFromGroups(result map[string]any, only []sgrules.GroupOnlyPort) {
	if len(only) > 0 {
		result["ports_open_only_to_groups"] = only
	}
}

// composeChanged reports whether the compose_hash of a deploy call — the
// file its consent was for (D82) — is not the hash of the compose file
// now: the one decision of R-38 for both surfaces. A file that cannot be
// read is the deploy's to refuse, as before.
func composeChanged(args map[string]any, eng *engine.Engine) bool {
	want := stringArg(args, "compose_hash")
	if want == "" {
		return false
	}
	project, err := compose.Parse(eng.Config.ComposeFile)
	return err == nil && project.Hash != want
}

// composeChangedSinceConsent is the answer of a confirmed deploy whose
// compose_hash — the file the consent was for, from the step that goes on
// with a deploy (D69, D76, D82) — is not the hash of the compose file now:
// the preview again, which says so, and changed true. A file that cannot
// be read is the deploy's to refuse, as before.
func (s *Registry) composeChangedSinceConsent(ctx context.Context, args map[string]any, eng *engine.Engine) (string, bool) {
	if !composeChanged(args, eng) {
		return "", false
	}
	return s.composeChangedSinceConsentPreview(ctx, args, eng)
}

func (s *Registry) composeChangedSinceConsentPreview(ctx context.Context, args map[string]any, eng *engine.Engine) (string, bool) {
	answer, err := s.deployAnswerWithOptions(ctx, args, eng, true)
	if err != nil {
		return s.deployRefusal(eng, err, nil), true
	}
	var m map[string]any
	if json.Unmarshal([]byte(answer), &m) != nil {
		return answer, true
	}
	m["compose_changed_since_consent"] = true
	m["warning"] = i18n.T("The compose file changed since the consent this call carries (compose_hash): its services or ports may differ. Show the person this preview and ask again; on explicit approval, call deploy again with the new preview_token and without compose_hash.",
		"Compose-файл изменился после согласия, с которым пришёл этот вызов (compose_hash): сервисы или порты могут отличаться. Покажите человеку это превью и спросите снова; после явного согласия вызовите deploy снова с новым preview_token и без compose_hash.")
	return toJSON(m), true
}

// deployTargetChangedPreview returns a fresh confirmation_required preview when
// the approved project, deploy action (create vs update), planned VM name,
// compose hash, preview_token, or target VM/attempt changed between preview
// and confirmed execution under state.Lock.
func (s *Registry) deployTargetChangedPreview(ctx context.Context, args map[string]any, eng *engine.Engine) (string, bool) {
	answer, err := s.deployAnswerWithOptions(ctx, args, eng, true)
	if err != nil {
		return s.deployRefusal(eng, err, nil), true
	}
	var m map[string]any
	if json.Unmarshal([]byte(answer), &m) != nil {
		return answer, true
	}
	m["target_changed_since_consent"] = true
	note := i18n.T("The deployment target or preview consent changed (different VM, action, project, compose file, parameters, or expired/spent preview_token). Show the person this updated preview and ask again before calling deploy with the new preview_token.",
		"Цель развёртывания или согласие превью изменились (другая ВМ, действие, проект, compose-файл, параметры или недействительный preview_token). Покажите человеку обновлённое превью и спросите снова перед вызовом deploy с новым preview_token.")
	if prev, _ := m["warning"].(string); prev != "" {
		m["warning"] = note + " " + prev
	} else {
		m["warning"] = note
	}
	return toJSON(m), true
}

// deployInProgress is the answer of deploy whose budget of an MCP call
// ended while the cloud or the VM still worked (D69, variant C): not an
// error — status deploying, the phase (the VM being created, SSH not up
// yet, or a stage on the VM, which goes on without the call), and the same
// call as the next step, which goes on from there. The last line of a
// stage's log is the workload's: in output, marked untrusted, not in next.
func deployInProgress(result map[string]any, going *engine.InProgress, args map[string]any, projectBound bool, nextPreviewToken, composeHash string) map[string]any {
	result["status"] = "deploying"
	result["phase"] = going.Phase
	result["phase_state"] = going.Detail
	if going.Output != "" {
		result["output"] = going.Output
	}
	privateComposeFile := projectBound && filepath.IsAbs(stringArg(args, "compose_file"))
	if privateComposeFile {
		going.Note = strings.TrimSpace(going.Note + " " + i18n.T("Repeat with the same compose_file argument.", "При повторном вызове передайте прежний compose_file."))
	}
	if going.Note != "" {
		result["warning"] = going.Note
	}
	repeat := maps.Clone(args)
	repeat["confirmed"] = true
	delete(repeat, "preview_token")
	if nextPreviewToken != "" {
		repeat["preview_token"] = nextPreviewToken
	}
	// Repeat only for the consented file, even before its first upload (R-38).
	if composeHash != "" {
		repeat["compose_hash"] = composeHash
	}
	if going.Phase == "compose-up" || going.Phase == "verify" {
		// The forced compose up has started (or is over): the repeat
		// takes it, and with force it would start another (#769).
		delete(repeat, "force")
	}
	result["next"] = i18n.Tf("Deploy is still in progress (%s). Call deploy again with the same arguments: it takes the VM in the state and goes on from there; a stage on the VM goes on without the call and is not run twice.",
		"Развёртывание ещё идёт (%s). Повторите evo deploy с теми же аргументами: команда возьмёт ВМ из состояния и продолжит; этап на ВМ идёт и без вызова и не запускается дважды.", going.Phase)
	if going.Note != "" {
		// Why the phase may never end comes first: the person may have to
		// act — open outbound 22, reboot the VM (D80).
		result["next"] = i18n.T("Read warning first: it says why the phase may never end. ", "Сначала прочитайте warning: там сказано, почему этап может не закончиться. ") + result["next"].(string)
	}
	if privateComposeFile {
		delete(repeat, "compose_file")
	}
	nextStep(result, "deploy", repeat)
	return result
}

// deployAnswer is the answer of deploy without confirmed=true: what it is
// asked to do and either the VM it would create with its monthly cost
// (preview, update: false), or the VM of the directory's deployment it
// would update (update: true, vm_id, vm_ip, compose_changed, creates; no
// price: nothing new is billed but the floating IP of a VM without one).
// Both need consent (owner's decision Q1, spec REQ-12).
// The same compose file running there asks for consent as in v1.1, and
// says it (unchanged: true): the confirmed call changes nothing. evo
// deploy asks nothing then; bringing the two together would change an
// exit code, which waits for v2.0. eng is the engine of the call. An error
// is a refusal the reads found, or a setting a new VM lacks
// (engine.DeployInputError, D48).
func (s *Registry) deployAnswer(ctx context.Context, args map[string]any, eng *engine.Engine) (string, error) {
	return s.deployAnswerWithOptions(ctx, args, eng, false)
}

func (s *Registry) deployAnswerWithOptions(ctx context.Context, args map[string]any, eng *engine.Engine, requireToken bool) (string, error) {
	answer, _, _, err := s.deployAnswerChoiceWithOptions(ctx, args, eng, requireToken)
	return answer, err
}

func (s *Registry) deployAnswerChoiceWithOptions(ctx context.Context, args map[string]any, eng *engine.Engine, requireToken bool) (string, *engine.FIPChoice, *engine.DeployTarget, error) {
	shouldIssueToken := func() bool {
		c := callerOf(ctx)
		if liveCaller(ctx) == nil {
			return c == nil || !c.DryRun
		}
		return requireToken || (c != nil && !c.DryRun && !c.Yes)
	}
	c := liveCaller(ctx)
	confirmingToken := c != nil && c.Yes && !c.DryRun && stringArg(args, "preview_token") != ""
	eng.SetMCP(callerOf(ctx) == nil)
	will := withProject(previewArgs(args, "compose_file", "flavor", "region", "image_id", "disk_size", "force"),
		firstNonEmptyStr(stringArg(args, "project_id"), s.projectID(ctx)))
	if s.projectBound && filepath.IsAbs(stringArg(args, "compose_file")) {
		delete(will, "compose_file")
	}
	if v := stringArg(args, "image"); v != "" {
		will["image"] = v
	}
	answer := map[string]any{
		"status": "confirmation_required",
		"message": i18n.T("deploy creates a billable VM with a public floating IP when there is no deployment yet (otherwise it updates the existing VM). preview has the new VM and its monthly cost.",
			"deploy создаёт платную ВМ с публичным floating IP, если развёртывания ещё нет (иначе обновляет существующую ВМ). В preview — новая ВМ и её цена в месяц."),
		"will_deploy": will,
	}
	// Another project's compose file is refused before the question; a
	// record that names none is warned of (D62).
	warning, err := eng.DeployComposeCheck()
	if err != nil {
		return "", nil, nil, err
	}
	if warning != "" {
		answer["warning"] = warning
	}
	// Build the entire preview and consent target from one verified Compose
	// snapshot so an unreadable file never produces an empty-hash preview.
	previewProject, err := eng.ParseComposeSnapshot()
	if err != nil {
		return "", nil, nil, err
	}
	previewComposeHash := previewProject.Hash
	force, _ := args["force"].(bool)
	u, err := eng.ResolveDeployUpdateWithCompose(ctx, force, previewProject)
	if err != nil {
		return "", nil, nil, err
	}
	pin := func(target engine.DeployTarget) error {
		if shouldIssueToken() {
			token, perr := s.issueDeployPreview(s.deployPinKey(ctx, args, eng), target, requireToken)
			if perr != nil {
				return clierrors.Wrap(clierrors.CodeConfigInvalid,
					i18n.T("could not save the deploy preview cache", "не удалось сохранить кэш превью deploy"),
					i18n.T("Check permissions on the temporary directory and retry.", "Проверьте права на временный каталог и повторите."),
					perr)
			}
			answer["preview_token"] = token
		}
		return nil
	}
	if u != nil {
		rec := u.Deployment
		target := engine.DeployTarget{
			ProjectID:           projectscope.Canonical(u.ProjectID),
			Action:              "update",
			VMID:                rec.VMID,
			Attempt:             u.AttemptDescription,
			AttemptFloatingIPID: u.AttemptFloatingIPID,
			AttemptFloatingIP:   u.AttemptFloatingIP,
			ComposeHash:         previewComposeHash,
			Cidr:                sgrules.Source(stringArg(args, "cidr")),
			Force:               force,
		}
		// Keep the target pinned privately. Do not copy a foreign record
		// into the response or look up its VM, floating IP or group.
		if !s.projectBound && eng.OutsideDeployProject(&rec) {
			ports, err := eng.UpdatePortPreview(ctx, u, stringArg(args, "cidr"), s.projectBound)
			if err != nil {
				return "", nil, nil, err
			}
			answer["update"] = true
			answer["message"] = i18n.T("Select the deployment's project to preview the update.", "Для просмотра обновления выберите проект развёртывания.")
			answer["vm_id"], answer["vm_ip"], answer["project_id"] = "", "", ""
			if rec.VMName != "" {
				answer["vm_name"] = ""
			}
			answer["creates"] = []string{}
			answer["upload"] = engine.SSHUpload("")
			answer["port_rules"] = ports
			if err := pin(target); err != nil {
				return "", nil, nil, err
			}
			return toJSON(answer), nil, &target, nil
		}
		if u.AttemptDescription != "" {
			w, cerr := eng.ComposeCheckFor(&rec, true)
			if cerr != nil {
				return "", nil, nil, cerr
			}
			if w != "" {
				answer["warning"] = w
			}
			// A late-discovered error_creating VM from a pending deploy attempt
			// is not recorded as an active deployment yet; refuse on preview
			// with addressed cleanup guidance instead of offering an update.
			if rec.Status == "error" {
				return "", nil, nil, engine.DeployErrorStateError(&rec, true)
			}
		}
		answer["message"] = i18n.Tf("deploy updates VM %s of this directory's deployment: it uploads the compose file and runs 'docker compose up -d' there (no new VM; a floating IP only for a VM without a public IP, see creates).",
			"deploy обновляет ВМ %s развёртывания этого каталога: загружает на неё compose-файл и выполняет 'docker compose up -d' (новой ВМ нет; floating IP — только для ВМ без внешнего IP, см. creates).",
			quoteCloud(firstNonEmptyStr(rec.VMName, rec.VMID)))
		answer["update"] = true
		answer["vm_id"] = rec.VMID
		answer["vm_ip"] = rec.VMIP
		if rec.VMName != "" {
			answer["vm_name"] = rec.VMName
		}
		answer["project_id"] = u.ProjectID
		answer["creates"] = u.Creates
		var updateFIPAsk *floatingip.AskError
		var shownChoice *engine.FIPChoice
		var fipSig string
		var lostFIPAsk string
		if slices.Contains(u.Creates, "floating_ip") {
			fip := plannedAdoptedFloatingIP(ctx, eng, u.ProjectID, rec.VMID, rec.VMName, rec.FloatingIPID)
			if confirmingToken && clierrors.Reason(fip.Err) == clierrors.CodeAPIError {
				return "", nil, nil, fip.Err
			}
			if err, fatal := engine.AsAmbiguousFIPBinding(fip.Err); fatal {
				return "", nil, nil, err
			}
			if fip.Name != "" {
				answer["floating_ip_name"] = fip.Name
			}
			if !fip.Checked && fip.Err != nil {
				answer["floating_ip_name_checked"] = false
			}
			updateFIPAsk = fip.Ask
			lostFIPAsk = engine.LostFIPAskSig(updateFIPAsk)
			if fip.Name != "" || fip.ID != "" {
				fipSig = "update|" + fip.Sig()
				ch := fip.Choice()
				shownChoice = &ch
			}
		} else {
			if rec.FloatingIPID != "" {
				snap := inspectHeldFIP(ctx, eng, &rec)
				if err, fatal := engine.AsAmbiguousFIPBinding(snap.Err); fatal {
					return "", nil, nil, err
				}
				if snap.Checked && snap.IPAddress != "" && (rec.ExpectedPublicIP() == "" || (u.AttemptDescription != "" && rec.ExpectedVMIP == "")) {
					rec.VMIP = snap.IPAddress
					answer["vm_ip"] = rec.VMIP
				}
				fipSig = snap.Sig()
			} else {
				fipSig = engine.UpdateHeldFIPSig(rec.FloatingIPID, rec.VMIP)
			}
		}
		// What the update needs of this host's network, and port 22 of
		// the VM probed from here before the question (M2). A warning,
		// not a refusal: the VM may be booting, the person decides.
		answer["upload"] = engine.SSHUpload(rec.VMIP)
		// A stopped VM takes no upload and runs nothing: refused before
		// the question, as Deploy refuses it — and before «the same file
		// is already running», which is not true of a VM that is stopped.
		if err := eng.DeployVMStopped(ctx, &rec); err != nil {
			return "", nil, nil, err
		}
		if !u.Unchanged {
			if rec.Status != "creating" {
				if err := eng.VerifyDeployFloatingIP(ctx, &rec); err != nil {
					return "", nil, nil, err
				}
				if rec.FloatingIPID != "" {
					answer["creates"] = []string{}
				}
			}
			ports, err := eng.UpdatePortPreview(ctx, u, stringArg(args, "cidr"), s.projectBound)
			if err != nil {
				return "", nil, nil, err
			}
			answer["port_rules"] = ports
			if rec.Status != "creating" {
				if probed, reach := eng.ReachSSH(ctx, rec.VMIP); probed {
					answer["ssh_reachable"] = reach == nil
					if reach != nil {
						answer["ssh_probe_error"] = engine.SSHProbeClass(reach)
						answer["warnings"] = []string{engine.SSHUnreachable(rec.VMIP, reach)}
					}
				}
			}
		}
		if u.ComposeChanged != nil {
			answer["compose_changed"] = *u.ComposeChanged
		}
		if u.Unchanged {
			answer["unchanged"] = true
			answer["message"] = i18n.Tf("The same compose file is already running on VM %s: deploy has nothing to do and applying it changes nothing. force=true redeploys anyway.",
				"На ВМ %s уже работает тот же compose-файл: deploy делать нечего, повторное применение ничего не изменит. force=true — развернуть заново.",
				quoteCloud(firstNonEmptyStr(rec.VMName, rec.VMID)))
		}
		target.FIPSig, target.LostFIPAsk = fipSig, lostFIPAsk
		if err := pin(target); err != nil {
			return "", nil, nil, err
		}
		if updateFIPAsk != nil {
			return addressQuestionReadOnly(ctx, "deploy", updateFIPAsk, answer), shownChoice, &target, nil
		}
		if slices.Contains(u.Creates, "floating_ip") {
			return toJSON(answer), shownChoice, &target, nil
		}
		return s.deployAddressAnswer(ctx, eng, answer), shownChoice, &target, nil
	}
	// The VM deploy would create, with the reads of provision's preview
	// (spec REQ-7).
	if s.projectBound {
		if err := engine.CheckUserAuthorizedKeys(eng.StateDir); err != nil {
			return "", nil, nil, err
		}
	}
	if err := s.checkConfiguredImage(ctx, eng, args); err != nil {
		return "", nil, nil, err
	}
	answer["update"] = false
	p, err := eng.DeployPreviewWithCompose(ctx, stringArg(args, "cidr"), previewProject)
	if err != nil {
		return "", nil, nil, err
	}
	var shownChoice *engine.FIPChoice
	var fipSig string
	if p != nil {
		if confirmingToken && clierrors.Reason(p.BootFIP.Err) == clierrors.CodeAPIError {
			return "", nil, nil, p.BootFIP.Err
		}
		answer["port_rules"] = p.PortRules
		answer["preview"] = p
		if p.BootFIP.Name != "" || p.BootFIP.ID != "" {
			fipSig = "create|" + p.BootFIP.Sig()
			ch := p.BootFIP.Choice()
			shownChoice = &ch
		}
		// The keys the details of 'evo deploy --dry-run --json' had in
		// v1.1 (cost, vm, subnet_id, security_group, open_ports, …): kept
		// beside preview, so the command still finds them (its details
		// are this answer). Deprecated, removed in v2.0: use preview.
		for k, v := range eng.DeployDetailsV11WithCompose(p, previewProject) {
			answer[k] = v
		}
	} else {
		answer["port_rules"] = sgrules.UncheckedPorts(stringArg(args, "cidr"), sgrules.PortMissingParameters)
	}
	createProject := firstNonEmptyStr(eng.Config.ProjectID, s.projectID(ctx))
	plannedVMName := eng.PlannedVMName()
	if p != nil {
		if p.ProjectID != "" {
			createProject = p.ProjectID
		}
		if p.Name != "" {
			plannedVMName = p.Name
		}
	}
	var subnetID, sgID string
	if p != nil {
		subnetID = p.SubnetID
		if p.SecurityGroup != nil {
			sgID = p.SecurityGroup.ID
		}
	}
	var createAsk *floatingip.AskError
	if p != nil && p.BootFIP.Ask != nil {
		createAsk = p.BootFIP.Ask
	} else {
		createAsk = eng.DeployAddressAsked(ctx)
	}
	target := engine.DeployTarget{
		ProjectID:       projectscope.Canonical(createProject),
		Action:          "create",
		VMName:          plannedVMName,
		ComposeHash:     previewComposeHash,
		Cidr:            sgrules.Source(stringArg(args, "cidr")),
		Flavor:          eng.Config.Flavor,
		Region:          eng.Config.Region,
		Image:           eng.Config.Image,
		ImageID:         eng.Config.ImageID,
		DiskSize:        eng.Config.DiskSize,
		SecurityGroup:   eng.Config.SecurityGroup,
		SubnetID:        subnetID,
		SecurityGroupID: sgID,
		Force:           force,
		FIPSig:          fipSig,
		LostFIPAsk:      engine.LostFIPAskSig(createAsk),
	}
	if err := pin(target); err != nil {
		return "", nil, nil, err
	}
	if createAsk != nil {
		return addressQuestionReadOnly(ctx, "deploy", createAsk, answer), shownChoice, &target, nil
	}
	return toJSON(answer), shownChoice, &target, nil
}

// deployAddressAnswer is the answer of deploy's question: with the address
// an earlier run asked for with no answer named in it when the list does
// not show it (addressQuestionReadOnly; D107).
func (s *Registry) deployAddressAnswer(ctx context.Context, eng *engine.Engine, answer map[string]any) string {
	if ask := eng.DeployAddressAsked(ctx); ask != nil {
		return addressQuestionReadOnly(ctx, "deploy", ask, answer)
	}
	return toJSON(answer)
}

func (s *Registry) deployAddressAskAnswer(ctx context.Context, args map[string]any, eng *engine.Engine, ask *floatingip.AskError, logText string) string {
	fresh, err := s.deployAnswerWithOptions(ctx, args, eng, true)
	if bindingErr, fatal := engine.AsAmbiguousFIPBinding(err); fatal {
		return s.deployRefusal(eng, bindingErr, nil)
	}
	if err == nil {
		var m map[string]any
		if json.Unmarshal([]byte(fresh), &m) == nil && m != nil {
			if logText != "" {
				m["log"] = logText
			}
			if _, hasInterrupted := m["interrupted"]; !hasInterrupted && ask != nil {
				return addressQuestionReadOnly(ctx, "deploy", ask, m)
			}
			return toJSON(m)
		}
	}
	base := map[string]any{}
	if logText != "" {
		base["log"] = logText
	}
	return addressQuestionReadOnly(ctx, "deploy", ask, base)
}

func deployChoiceSigFIPName(sig string) string {
	_, after, ok := strings.Cut(sig, "|name=")
	if !ok {
		return ""
	}
	name, err := strconv.Unquote(after)
	if err != nil {
		return ""
	}
	return name
}

func deployFIPChangedCLIHint(nextName string) string {
	if nextName != "" {
		return i18n.Tf(
			"Review the updated preview (floating IP %s) and confirm again by re-running 'evo deploy'.",
			"Проверьте обновлённое превью (floating IP %s) и подтвердите ещё раз, повторив 'evo deploy'.",
			quoteCloud(nextName),
		)
	}
	return i18n.T(
		"Review the updated preview and confirm again by re-running 'evo deploy'.",
		"Проверьте обновлённое превью и подтвердите ещё раз, повторив 'evo deploy'.",
	)
}

func (s *Registry) deployFloatingIPChangedAnswerWithNames(ctx context.Context, args map[string]any, eng *engine.Engine, expired bool, prevName, nextName string) (string, bool) {
	answer, shownChoice, _, err := s.deployAnswerChoiceWithOptions(ctx, args, eng, true)
	if err != nil {
		return s.deployRefusal(eng, err, nil), true
	}
	var m map[string]any
	if json.Unmarshal([]byte(answer), &m) != nil {
		return answer, true
	}
	if nextName == "" && shownChoice != nil {
		nextName = shownChoice.Name
	}
	if expired {
		m["warning"] = i18n.T("The previous preview expired or is no longer available. Review the updated preview and confirm again.",
			"Предыдущее превью устарело или больше недоступно. Проверьте обновлённое превью и подтвердите снова.")
	} else {
		m["warning"] = fipSelectionChangeWarning(prevName, nextName)
	}
	if callerOf(ctx) != nil {
		m["hint"] = deployFIPChangedCLIHint(nextName)
	}
	return toJSON(m), true
}

func parseDeployFIPSig(sig string) (engine.FIPChoice, bool) {
	_, body, ok := strings.Cut(sig, "|")
	if !ok {
		return engine.FIPChoice{}, false
	}
	actionPart, rest, ok := strings.Cut(body, "|id=")
	if !ok {
		return engine.FIPChoice{}, false
	}
	var reused, attached bool
	switch actionPart {
	case "action=create":
		reused = false
	case "action=reuse":
		reused = true
	case "action=attached":
		reused = true
		attached = true
	default:
		return engine.FIPChoice{}, false
	}
	idQuoted, err := strconv.QuotedPrefix(rest)
	if err != nil {
		return engine.FIPChoice{}, false
	}
	id, err := strconv.Unquote(idQuoted)
	if err != nil {
		return engine.FIPChoice{}, false
	}
	afterID, ok := strings.CutPrefix(rest[len(idQuoted):], "|name=")
	if !ok {
		return engine.FIPChoice{}, false
	}
	name, err := strconv.Unquote(afterID)
	if err != nil {
		return engine.FIPChoice{}, false
	}
	if name == "" && id == "" {
		return engine.FIPChoice{}, false
	}
	return engine.FIPChoice{Name: name, ID: id, Reused: reused, Attached: attached}, true
}

// deployTargetMismatchBeforeFIP reports whether the confirmed deploy target
// already differs from expectedTarget (action, VM ID/name, pending attempt,
// project, compose hash, or create/update parameters). When true,
// deployFloatingIPChangedSincePreview defers to eng.Deploy so
// ErrDeployTargetChanged produces the canonical target_changed_since_consent=true
// preview even if the floating IP also changed.
func deployTargetMismatchBeforeFIP(args map[string]any, eng *engine.Engine, force bool, want *engine.DeployTarget, u *engine.DeployUpdate, previewProject *compose.Project) bool {
	if want == nil {
		return false
	}
	actualAction := "create"
	actualVMID := ""
	actualVMName := ""
	actualAttempt := ""
	actualAttemptFIPID := ""
	actualAttemptFIP := ""
	actualProject := projectscope.Canonical(eng.Config.ProjectID)
	if u != nil {
		actualAction = "update"
		actualVMID = u.Deployment.VMID
		actualAttempt = u.AttemptDescription
		actualAttemptFIPID = u.AttemptFloatingIPID
		actualAttemptFIP = u.AttemptFloatingIP
		actualProject = projectscope.Canonical(u.ProjectID)
	} else {
		if eng.HasPendingDeployAttempts() {
			return true
		}
		actualVMName = eng.DeployVMName()
	}
	if want.Action != actualAction ||
		want.VMID != actualVMID ||
		want.Attempt != actualAttempt ||
		want.AttemptFloatingIPID != actualAttemptFIPID ||
		want.AttemptFloatingIP != actualAttemptFIP ||
		(want.ProjectID != "" && projectscope.Canonical(want.ProjectID) != actualProject) ||
		(want.Cidr != "" && sgrules.Source(stringArg(args, "cidr")) != want.Cidr) ||
		want.Force != force {
		return true
	}
	if want.Action == "create" {
		if want.VMName == "" || want.VMName != actualVMName ||
			want.Flavor != eng.Config.Flavor ||
			want.Region != eng.Config.Region ||
			want.Image != eng.Config.Image ||
			want.ImageID != eng.Config.ImageID ||
			want.DiskSize != eng.Config.DiskSize ||
			want.SecurityGroup != eng.Config.SecurityGroup {
			return true
		}
	}
	if want.ComposeHash != "" {
		proj := previewProject
		if proj == nil {
			var err error
			proj, err = eng.ParseComposeSnapshot()
			if err != nil {
				return true
			}
		}
		if proj == nil || proj.Hash != want.ComposeHash {
			return true
		}
	}
	return false
}

// deployFloatingIPChangedSincePreview checks whether the floating IP choice
// for a confirmed deploy drifted from the preview approved by expectedTarget
// (for example, when the preview's ListFloatingIPs timed out and the confirmed
// call now sees an occupied base name or a reusable address). On drift it
// returns an updated confirmation_required preview without creating anything.
// When unchanged and a prior FIP choice was pinned, it returns the confirmed
// FIPChoice so createBootFIP / giveFloatingIP also verify it right before POST.
func (s *Registry) deployFloatingIPChangedSincePreview(ctx context.Context, args map[string]any, eng *engine.Engine, force bool, expectedTarget *engine.DeployTarget) (*engine.FIPChoice, string, bool) {
	if expectedTarget == nil || (expectedTarget.FIPSig == "" && expectedTarget.LostFIPAsk == "") {
		return nil, "", false
	}
	fallbackChoice := func() *engine.FIPChoice {
		if ch, ok := parseDeployFIPSig(expectedTarget.FIPSig); ok {
			return &ch
		}
		return nil
	}
	previewProject, parseErr := eng.ParseComposeSnapshot()
	if parseErr != nil {
		return fallbackChoice(), "", false
	}
	u, resolveErr := eng.ResolveDeployUpdateWithCompose(ctx, force, previewProject)
	if resolveErr != nil {
		return fallbackChoice(), "", false
	}
	if deployTargetMismatchBeforeFIP(args, eng, force, expectedTarget, u, previewProject) {
		return nil, "", false
	}
	priorSig := expectedTarget.FIPSig
	var currentSig string
	var currentAskSig string
	var currentChoice engine.FIPChoice
	var hasChoice bool
	fipChecked := true
	var fipErr error
	if u != nil {
		if slices.Contains(u.Creates, "floating_ip") {
			fip := plannedAdoptedFloatingIP(ctx, eng, u.ProjectID, u.Deployment.VMID, u.Deployment.VMName, u.Deployment.FloatingIPID)
			currentAskSig = engine.LostFIPAskSig(fip.Ask)
			currentChoice = fip.Choice()
			currentSig = "update|" + fip.Sig()
			fipChecked = fip.Checked
			fipErr = fip.Err
			hasChoice = true
		} else {
			if u.Deployment.FloatingIPID != "" {
				snap := inspectHeldFIP(ctx, eng, &u.Deployment)
				fipErr = snap.Err
				if want := u.Deployment.ExpectedPublicIP(); want != "" && snap.Checked && snap.ID == u.Deployment.FloatingIPID && snap.IPAddress != "" && snap.IPAddress != want && expectedTarget.Attempt == "" {
					// The engine must verify the recorded address under lock and
					// retain it for recovery if the cloud reports a different IP.
					return nil, "", false
				}
				if !snap.Checked {
					reason := clierrors.Reason(snap.Err)
					// The engine rechecks the saved binding under lock and records
					// unconfirmed addresses before returning a partial result.
					if reason == clierrors.CodeAPIError && expectedTarget.Attempt == "" && !floatingip.InvalidBinding(snap.Err) {
						return nil, "", false
					}
					if reason == clierrors.CodeAuthRequired || reason == clierrors.CodeAuthFailed || reason == clierrors.CodeAuthExpired {
						return nil, failed(ctx, snap.Err, nil), true
					}
				}
				currentSig = snap.Sig()
			} else {
				currentSig = engine.UpdateHeldFIPSig(u.Deployment.FloatingIPID, u.Deployment.VMIP)
			}
		}
	} else {
		// Without a project there was no list to compare. Deploy reports
		// missing credentials or project settings before any cloud write.
		if eng.Config.ProjectID == "" {
			return fallbackChoice(), "", false
		}
		fip := plannedBootFloatingIP(ctx, eng, eng.Config.ProjectID, eng.DeployVMName())
		currentAskSig = engine.LostFIPAskSig(fip.Ask)
		currentChoice = fip.Choice()
		currentSig = "create|" + fip.Sig()
		fipChecked = fip.Checked
		fipErr = fip.Err
		hasChoice = true
	}
	if hasChoice && clierrors.Reason(fipErr) == clierrors.CodeAPIError {
		return nil, failed(ctx, fipErr, nil), true
	}
	if err, fatal := engine.AsAmbiguousFIPBinding(fipErr); fatal {
		return nil, failed(ctx, err, nil), true
	}
	if currentSig == "" && currentAskSig == "" {
		return nil, "", false
	}
	if hasChoice && !fipChecked {
		reason := clierrors.Reason(fipErr)
		if reason != clierrors.CodeAuthRequired && reason != clierrors.CodeAuthFailed && reason != clierrors.CodeAuthExpired {
			ans, _ := s.deployFloatingIPChangedAnswerWithNames(ctx, args, eng, false, deployChoiceSigFIPName(priorSig), currentChoice.Name)
			return nil, ans, true
		}
		return fallbackChoice(), "", false
	}
	if currentSig != priorSig || currentAskSig != expectedTarget.LostFIPAsk {
		ans, _ := s.deployFloatingIPChangedAnswerWithNames(ctx, args, eng, false, deployChoiceSigFIPName(priorSig), currentChoice.Name)
		return nil, ans, true
	}
	if !hasChoice {
		return nil, "", false
	}
	return &currentChoice, "", false
}

type deployPreviewMismatchError struct {
	answer string
}

func (e *deployPreviewMismatchError) Error() string {
	return i18n.T(
		"The previous preview expired or is no longer available.",
		"Предыдущее превью устарело или больше недоступно.",
	)
}

// deployLive is 'evo deploy': the engine shows its steps, its prompts and
// its result, and asks at its gate — after the checks it makes before
// asking — with deployAnswer as the preview (Caller).
func (s *Registry) deployLive(ctx context.Context, args map[string]any, eng *engine.Engine, c *Caller) (string, bool) {
	eng.Printer = c.Printer
	// --yes was given for the file of compose_hash (R-38): pass it directly
	// to eng.Deploy so it is checked against the exact single Compose snapshot
	// parsed for upload (no TOCTOU double-read).
	var expectedComposeHash string
	if c.Yes {
		expectedComposeHash = stringArg(args, "compose_hash")
	}
	force, _ := args["force"].(bool)
	var deployment engine.DeployResult
	var shownFIP engine.FIPChoice
	var shownTarget engine.DeployTarget
	err := eng.Deploy(ctx, engine.DeployOptions{Result: &deployment,
		ExpectedComposeHash: expectedComposeHash,
		ComposeFile:         eng.Config.ComposeFile,
		Flavor:              eng.Config.Flavor,
		Region:              eng.Config.Region,
		Force:               force,
		NonInteractive:      c.NonInteractive,
		Yes:                 c.Yes,
		DryRun:              c.DryRun,
		Cidr:                stringArg(args, "cidr"),
		GateExpectedFIP:     &shownFIP,
		GateExpectedTarget:  &shownTarget,
		OnVMAccepted:        s.recordAcceptedDeployVM,
		Gate: func(ctx context.Context, redeploy *confirm.Preview) (bool, error) {
			answer, fipChoice, currentTarget, err := s.deployAnswerChoiceWithOptions(ctx, args, eng, false)
			if err != nil {
				return false, err
			}
			if !c.DryRun {
				if suppliedTok := stringArg(args, "preview_token"); suppliedTok != "" {
					redeemed, needFresh, fsErr := s.redeemDeployPreview(s.deployPinKey(ctx, args, eng), suppliedTok, stringArg(args, "compose_hash") != "")
					if fsErr != nil {
						return false, clierrors.Wrap(clierrors.CodeConfigInvalid,
							i18n.T("could not update the deploy preview cache", "не удалось обновить кэш превью deploy"),
							i18n.T("Check permissions on the temporary directory and request a new deploy preview.", "Проверьте права на временный каталог и запросите новое превью deploy."),
							fsErr)
					}
					if needFresh || redeemed == nil || currentTarget == nil || *redeemed != *currentTarget {
						freshAns, freshChoice, _, ferr := s.deployAnswerChoiceWithOptions(ctx, args, eng, true)
						if ferr != nil {
							return false, ferr
						}
						var m map[string]any
						if json.Unmarshal([]byte(freshAns), &m) == nil && m != nil {
							nextName := ""
							if freshChoice != nil {
								nextName = freshChoice.Name
							}
							m["warning"] = i18n.T(
								"The previous preview expired or is no longer available. Review the updated preview and confirm again.",
								"Предыдущее превью устарело или больше недоступно. Проверьте обновлённое превью и подтвердите снова.",
							)
							m["hint"] = deployFIPChangedCLIHint(nextName)
							freshAns = toJSON(m)
						}
						return false, &deployPreviewMismatchError{answer: freshAns}
					}
				}
			}
			ok, err := c.ask(ctx, answer, redeploy)
			if ok && err == nil {
				if fipChoice != nil {
					shownFIP = *fipChoice
				}
				if currentTarget != nil {
					shownTarget = *currentTarget
				}
			}
			return ok, err
		},
	})
	fields := deployResultFields(deployment)
	if err != nil {
		var mismatch *deployPreviewMismatchError
		if stderrors.As(err, &mismatch) {
			return mismatch.answer, true
		}
		if changedErr, changed := engine.AsFIPChoiceChanged(err); changed {
			return s.deployFloatingIPChangedAnswerWithNames(ctx, args, eng, false, changedErr.Expected.Name, changedErr.Actual.Name)
		}
		if stderrors.Is(err, engine.ErrDeployTargetChanged) {
			ans, isErr := s.deployTargetChangedPreview(ctx, args, eng)
			if isErr {
				var m map[string]any
				if json.Unmarshal([]byte(ans), &m) == nil && m != nil && m["status"] == "confirmation_required" {
					if m["hint"] == nil {
						nextName, _ := m["floating_ip_name"].(string)
						m["hint"] = deployFIPChangedCLIHint(nextName)
						ans = toJSON(m)
					}
				}
			}
			return ans, isErr
		}
		if ask, ok := floatingip.AsAsk(err); ok {
			return s.deployAddressAskAnswer(ctx, args, eng, ask, ""), true
		}
		return failed(ctx, err, deployFields(err, fields)), true
	}
	fields["status"] = "ok"
	return toJSON(fields), false
}

// Use the result captured under the state lock, including on partial failure.
func deployResultFields(result engine.DeployResult) map[string]any {
	fields := map[string]any{}
	if len(result.NetworkWarnings) > 0 {
		fields["warnings"] = result.NetworkWarnings
	}
	if result.Record.VMID != "" {
		fields["vm_id"] = result.Record.VMID
		fields["region"] = result.Record.Region
		fields["deploy_action"] = result.Action
	}
	return fields
}

// deployFields adds to fields of a deploy error answer the argument of a
// setting a new VM lacks (engine.MissingSetting): "missing", as provision
// names it (D15, D48), so the CLI words the hint with its flag; and the
// last lines of a failed docker compose up (output, #558).
func deployFields(err error, fields map[string]any) map[string]any {
	fields = engineStep(err, fields)
	add := func(k string, v any) {
		if fields == nil {
			fields = map[string]any{}
		}
		fields[k] = v
	}
	if arg := engine.MissingSetting(err); arg != "" {
		add("missing", []string{arg})
	}
	if lost, ok := floatingip.AsLost(err); ok {
		add("floating_ip_name", lost.Name)
	}
	var ce *clierrors.CLIError
	if stderrors.As(err, &ce) {
		if status, _ := ce.Details["status"].(string); status == "partial" {
			add("status", status)
		}
		if id, _ := ce.Details["vm_id"].(string); isUUID(id) {
			if existing, _ := fields["vm_id"].(string); existing == "" {
				add("vm_id", id)
			}
		}
		if out, _ := ce.Details["output"].(string); out != "" {
			add("output", out)
		}
		// The VM whose name deploy's VM would take (FB170-2, D73).
		if id, _ := ce.Details["existing_id"].(string); id != "" {
			add("existing_id", id)
		}
	}
	return fields
}

// planProvision plans a provision (D35): the call's own mistakes, the
// configuration, the zone and what the preview reads (the flavor, the
// image, the subnet and the group of the zone) refuse it before the
// question, with confirmed or without.
func (s *Registry) planProvision(ctx context.Context, args map[string]any) (*Plan, error) {
	// A name given — empty too — is checked; no name keeps the default
	// (N16, D88: "" showed the preview with the price).
	if _, given := args["name"]; given {
		if err := provision.ValidName(i18n.T("VM", "ВМ"), stringArg(args, "name")); err != nil {
			return nil, err
		}
	}
	overrides := map[string]any{}
	for arg, field := range map[string]string{
		"flavor":     "Flavor",
		"region":     "Region",
		"project_id": "ProjectID",
		"image_id":   "ImageID",
		"image":      "Image",
		"disk_size":  "DiskSize",
	} {
		if v, ok := args[arg]; ok && v != nil && v != "" {
			overrides[field] = v
		}
	}
	// The call's own mistakes are refused before anything, the preview
	// included: image and image_id, or one of only spaces (break r4,
	// R4-11).
	if _, _, err := oneOfArgs(args, imageRefNotBoth(), "image", "image_id"); err != nil {
		return nil, err
	}
	metaValues, err := metadataArg(args, "image_metadata")
	if err != nil {
		return nil, clierrors.Wrap(clierrors.CodeUsage, err.Error(), "", err)
	}
	tcpPorts, udpPorts, err := sgrules.ParsePorts(portSpecs(args["ports"]))
	if err != nil {
		return nil, err
	}
	// The engine of the preview and of the call alike: a configuration
	// that cannot be built, or that names no project (engineFor), no image
	// or no zone (provisionInputError), fails the call whatever the person
	// answers, so the plan refuses it before the question (dogfood 1.2.0).
	eng, err := s.engineFor(ctx, overrides)
	if err == nil && eng == nil {
		err = stderrors.New(i18n.T("engine unavailable", "движок недоступен"))
	}
	if err != nil {
		return nil, err
	}
	if err := engine.CheckUserAuthorizedKeys(eng.StateDir); err != nil {
		return nil, err
	}
	// A step that goes on with a VM that is gone makes no new one (D102).
	if err := s.continuedVM(ctx, "provision", args, stringArg(args, "name")); err != nil {
		return nil, err
	}
	if missing, fields, err := provisionInputError(ctx, eng); err != nil {
		fields["missing"] = missing
		return answered(errAnswer(err, fields), true), nil
	}
	if err := s.checkConfiguredImage(ctx, eng, args); err != nil {
		return nil, err
	}
	noPublicIP, _ := args["no_public_ip"].(bool)
	// The configuration names the project, the zone and the image; the
	// reads of the preview (flavor, zone and image names, the subnet and
	// the group of the zone, the price) complete it, and create nothing
	// (spec REQ-7).
	zctx, cancel := context.WithTimeout(ctx, engine.PreviewLookupTimeout)
	zone, _, err := resolveVMZone(zctx, eng)
	cancel()
	if err != nil {
		return nil, err
	}
	vmName := stringArg(args, "name")
	if vmName == "" {
		project := firstNonEmptyStr(stringArg(args, "project_id"), eng.Config.ProjectID)
		vmName = defaultProvisionVMName(ctx, eng, project)
	}
	// The repeat of a call its budget cut (D69) finishes that VM: the
	// question names it, as the call adopts it (creatingVM). When the call is
	// bound to a specific VM UUID (from next_args or an open receipt), it must
	// adopt that exact VM or refuse without creating another.
	boundID := firstNonEmptyStr(stringArg(args, continuedVMArg), provisionAdoptIDOf(ctx))
	actx, cancel := context.WithTimeout(ctx, engine.PreviewLookupTimeout)
	adoptName := vmName
	if boundID != "" {
		adoptName = stringArg(args, "name")
	}
	rec, vm, err := creatingVM(actx, eng, adoptName, boundID, false)
	cancel()
	if err != nil {
		return nil, err
	}
	if vm != nil && vm.Name != "" && stringArg(args, "name") == "" {
		vmName = vm.Name
	}
	// Any other VM with the name is refused before building the preview and
	// calling price-calculation (D73): before, the create went out after
	// consent and Cloud.ru answered 409.
	if vm == nil {
		lctx, cancel := context.WithTimeout(ctx, engine.PreviewLookupTimeout)
		ans, refused := vmNameFree(lctx, eng, vmName, func(string) bool { return false })
		cancel()
		if refused {
			return answered(ans, true), nil
		}
		if boundID != "" {
			return nil, continuedVMGoneError("provision", boundID, callerOf(ctx) != nil)
		}
	}
	preview := provisionPreview(eng.Config, zone, args, vmName)
	if preview, err = s.completePreview(ctx, eng, preview); err != nil {
		if engine.IsNoSubnet(err) {
			return answered(errAnswer(err, map[string]any{"missing": []string{"subnet_id"}}), true), nil
		}
		return nil, err
	}
	will := withProject(previewArgs(args, "name", "flavor", "region", "image_id", "disk_size", "subnet_id"),
		firstNonEmptyStr(stringArg(args, "project_id"), preview.ProjectID))
	if will["name"] == nil {
		will["name"] = vmName
	}
	if v := stringArg(args, "image"); v != "" {
		will["image"] = v
	}
	if len(tcpPorts)+len(udpPorts) > 0 {
		will["ports"] = portLabels(tcpPorts, udpPorts)
	}
	if len(metaValues) > 0 {
		// Names only: a value may be a password.
		will["image_metadata_fields"] = sortedMetaKeys(metaValues)
	}
	will["public_ip"] = !noPublicIP
	answer := map[string]any{
		"message": i18n.T("provision creates a billable VM (and a public floating IP unless no_public_ip=true). preview has the VM and its monthly cost.",
			"provision создаёт платную ВМ (и публичный floating IP, если не задано no_public_ip=true). В preview — ВМ и её цена в месяц."),
		"will_create": will,
	}
	if vm != nil {
		status := provisionStatus(vm.Status)
		preview.AdoptingVMID = rec.VMID
		answer["vm_id"] = rec.VMID
		adopts := map[string]any{"vm_id": rec.VMID, "vm_status": status}
		if fipID := strings.TrimSpace(rec.FloatingIPID); fipID != "" {
			adopts["floating_ip_id"] = fipID
		}
		answer["adopts"] = adopts
		if noPublicIP {
			answer["message"] = i18n.Tf("provision finishes VM %s (%s), which an earlier call of this name left creating in this folder: no second VM is created; it waits for the VM and opens its ports (no public IP). preview has the VM and its monthly cost.",
				"provision доделывает ВМ %s (%s), которую прошлый вызов с этим именем оставил создаваться в этом каталоге: второй ВМ не будет; он дождётся ВМ и откроет её порты (без внешнего IP). В preview — ВМ и её цена в месяц.", quoteCloud(rec.VMID), status)
		} else {
			answer["message"] = i18n.Tf("provision finishes VM %s (%s), which an earlier call of this name left creating in this folder: no second VM is created; it waits for the VM, then gives it its public IP and ports. preview has the VM and its monthly cost.",
				"provision доделывает ВМ %s (%s), которую прошлый вызов с этим именем оставил создаваться в этом каталоге: второй ВМ не будет; он дождётся ВМ и даст ей внешний IP и порты. В preview — ВМ и её цена в месяц.", quoteCloud(rec.VMID), status)
		}
	}
	answer["preview"] = preview
	mode := vmAccessModeForConfig(ctx, eng.Config)
	if vm == nil {
		if img := preview.BootImage; img != nil {
			_, filled, err := images.FillMetadata(img.MetadataFields, images.Inputs{KeyLater: true, ValidateOwnerKey: true, Hostname: "vm", Login: "user1", Values: metaValues})
			if err != nil {
				return nil, err
			}
			if err := requiredVMMetadata(filled); err != nil {
				return nil, err
			}
			delivery, err := deliveryFor(mode, filled, len(filled.KeyFields) > 0, noPublicIP)
			if err != nil {
				return nil, err
			}
			hasSSHKey := filled.CallerKey || len(filled.KeyFields) > 0
			if delivery == passwordFile || (delivery == personalPassword && needPersonalAccessFile(!noPublicIP, callerOf(ctx) != nil, hasSSHKey)) {
				if err := config.CheckVMAccess(); err != nil {
					return nil, err
				}
			}
		} else {
			if err := images.RejectEmptyMetadataValues(metaValues); err != nil {
				return nil, err
			}
			if err := images.RejectUnsupportedDSAValues(metaValues); err != nil {
				return nil, err
			}
		}
	}
	// The address an earlier call of this name asked for with no answer,
	// not listed now: the question, with or without consent — a person
	// says whether to reserve another (D107).
	project := firstNonEmptyStr(stringArg(args, "project_id"), preview.ProjectID, eng.Config.ProjectID)
	var plannedFIP engine.BootFIPPreview
	var previewAnchorSig string
	if !noPublicIP {
		if vm == nil {
			plannedFIP = plannedBootFloatingIP(ctx, eng, project, vmName)
		} else {
			fipBase := ""
			if rec.PlannedFloatingIP != nil {
				fipBase = rec.PlannedFloatingIP.Base
				if fipBase == "" && !rec.PlannedFloatingIP.Reused {
					fipBase = rec.PlannedFloatingIP.Name
				}
			}
			plannedFIP = plannedAdoptedFloatingIPWithBase(ctx, eng, project, rec.VMID, vmName, rec.FloatingIPID, fipBase)
			if rec.FloatingIPID == "" && rec.PlannedFloatingIP != nil {
				savedChoice := engine.FIPChoice{
					Name:   rec.PlannedFloatingIP.Name,
					ID:     rec.PlannedFloatingIP.ID,
					Reused: rec.PlannedFloatingIP.Reused,
				}
				previewAnchorSig = fmt.Sprintf("vm=%s|action=adopt|adopt=%q|fip=%s|no_ip=%t", vmName, rec.VMID, savedChoice.Sig(), noPublicIP)
			}
		}
		if floatingip.InvalidBinding(plannedFIP.Err) || (confirmAttempted(ctx) && clierrors.Reason(plannedFIP.Err) == clierrors.CodeAPIError) {
			return nil, plannedFIP.Err
		}
		preview.SetFloatingIPAction(plannedFIP.PreviewAction())
		if plannedFIP.Name != "" {
			preview.Add("floating_ip_name", plannedFIP.Name)
		}
		if !plannedFIP.Checked && plannedFIP.Err != nil {
			preview.Add("floating_ip_name_checked", false)
		}
		answer["preview"] = preview
		if plannedFIP.Ask != nil {
			return answered(s.addressQuestion(ctx, "provision", eng, plannedFIP.Ask, answer), false), nil
		}
	}
	answer["preview"] = preview
	expectedAdoptVMID := stringArg(args, continuedVMArg)
	if vm != nil && rec != nil && rec.VMID != "" {
		expectedAdoptVMID = rec.VMID
	}
	nameScope := "unnamed"
	if explicit := stringArg(args, "name"); explicit != "" {
		nameScope = "name=" + explicit
	}
	previewKey := fmt.Sprintf("provision|%s|%s|%s|%s", eng.StateDir, projectscope.Canonical(project), eng.Config.Region, nameScope)
	vmAction := "create"
	if expectedAdoptVMID != "" {
		vmAction = "adopt"
	}
	previewSig := fmt.Sprintf("vm=%s|action=%s|adopt=%q|fip=%s|no_ip=%t", vmName, vmAction, expectedAdoptVMID, plannedFIP.Sig(), noPublicIP)
	return &Plan{createProject: project,
		resumingVM:       vm != nil && rec != nil && rec.VMID != "",
		Preview:          answer,
		PreviewKey:       previewKey,
		PreviewSig:       previewSig,
		PreviewAnchorSig: previewAnchorSig,
		PreviewChangedWarning: i18n.T("The chosen VM or floating IP name changed since the previous preview. Review the updated preview and confirm again.",
			"Выбранное имя ВМ или floating IP изменилось после предыдущего превью. Проверьте обновлённое превью и подтвердите снова."),
		Execute: func(ctx context.Context) (string, bool) {
			return s.provisionVM(ctx, eng, args, preview, expectedAdoptVMID, plannedFIP, metaValues, tcpPorts, udpPorts, mode)
		},
	}, nil
}

// defaultProvisionVMName picks a deterministic default VM name when provision
// is called without a name argument, skipping names already taken by other VMs
// in the project so preview and confirmed create agree across clock ticks.
func defaultProvisionVMName(ctx context.Context, eng *engine.Engine, projectID string) string {
	const base = "evo-vm"
	if projectID == "" || eng == nil || eng.Cloud == nil {
		return base
	}
	lctx, cancel := context.WithTimeout(ctx, engine.PreviewLookupTimeout)
	defer cancel()
	if eng.Auth != nil {
		tok, err := eng.Auth.Token(lctx)
		if err != nil {
			return base
		}
		eng.Cloud.SetToken(tok.Value)
	}
	vms, err := eng.Cloud.ListVMsInProject(lctx, projectID)
	if err != nil {
		return base
	}
	sf, _ := eng.ReadDeploymentView()
	type vmIDName struct{ id, name string }
	var creating map[vmIDName]struct{}
	if sf != nil {
		active := sf.ActiveDeployments()
		creating = make(map[vmIDName]struct{}, len(active))
		for _, d := range active {
			if d.VMID != "" && isAdoptableCreatingRecord(ctx, eng, d, "") {
				creating[vmIDName{id: d.VMID, name: d.VMName}] = struct{}{}
			}
		}
	}
	used := make(map[string]bool, len(vms))
	for _, v := range vms {
		if v != nil && v.Name != "" {
			if _, ok := creating[vmIDName{id: v.ID, name: v.Name}]; ok {
				continue
			}
			used[v.Name] = true
		}
	}
	if !used[base] {
		return base
	}
	for n := 2; ; n++ {
		cand := fmt.Sprintf("%s-%d", base, n)
		if !used[cand] {
			return cand
		}
	}
}

// matchesProvisionPreview checks the resolved fields used by the VM API.
// Some older catalogues omit a name or ID. Compare every value they supplied.
func matchesProvisionPreview(p engine.CreatePreview, req provision.CreateVMRequest, flavorID, imageID string) bool {
	vm := p.VM
	if vm == nil || len(req.Interfaces) != 1 || len(req.Disks) != 1 {
		return false
	}
	network := req.Interfaces[0]
	if p.SecurityGroup != nil && (len(network.SecurityGroups) != 1 || !sameResourceID(p.SecurityGroup.ID, network.SecurityGroups[0])) {
		return false
	}
	return (p.ProjectID == "" || sameResourceID(p.ProjectID, req.ProjectID)) &&
		(p.SubnetID == "" || sameResourceID(p.SubnetID, network.SubnetID)) &&
		(vm.Zone.ID == "" || sameResourceID(vm.Zone.ID, req.AvailabilityZoneID)) &&
		(vm.Flavor.ID == "" || sameResourceID(vm.Flavor.ID, flavorID)) &&
		(vm.Flavor.Name == "" || vm.Flavor.Name == req.FlavorName) &&
		(vm.Image.ID == "" || sameResourceID(vm.Image.ID, imageID)) &&
		(vm.Image.Name == "" || vm.Image.Name == req.ImageName) &&
		vm.Disk.SizeGB == req.Disks[0].Size
}

// provisionVM is the execution of a provision planned by planProvision.
func (s *Registry) provisionVM(ctx context.Context, eng *engine.Engine, args map[string]any, approved engine.CreatePreview, expectedAdoptVMID string, plannedFIP engine.BootFIPPreview,
	metaValues map[string]string, tcpPorts, udpPorts []int, mode VMAccessMode) (answer string, failed bool) {
	vmName := approved.Name
	// The person at the CLI sees the stages as they go (Caller.Progress),
	// the engine's own lines among them, on stderr: a VM takes minutes.
	// MCP has the answer only, as before.
	pp, watched := progressOf(ctx)
	if watched {
		eng.Printer = pp
	}
	started := clock.Now()
	pp.Step(0, 0, i18n.Tf("Creating VM %s…", "Создаю ВМ %s…", vmName))

	// Auth
	tok, err := eng.Auth.Token(ctx)
	if err != nil {
		return errResult(err), true
	}
	eng.Cloud.SetToken(tok.Value)

	projectID := firstNonEmptyStr(callProject(ctx), eng.Config.ProjectID)
	// The zone by its UUID, a name resolved (resolveVMZone), before
	// anything else is read; the list also names the zone for the network
	// below.
	zone, zones, err := resolveVMZone(ctx, eng)
	if err != nil {
		return errResult(err), true
	}
	region := eng.Config.Region

	// Resolve flavor: name -> UUID, "auto" -> smallest lowcost, UUID passthrough.
	// Free-tier is limited to 1 VM (usually already in use), so auto skips it.
	flavorID := eng.Config.Flavor
	flavors, err := eng.Cloud.ListFlavors(ctx)
	if err != nil {
		return errResult(fmt.Errorf(i18n.T("list flavors: %w", "список flavor: %w"), err)), true
	}
	var zoneOf *deployplan.RefSpec
	if zone != nil {
		zoneOf = &deployplan.RefSpec{ID: zone.ID, Name: zone.Name}
	}
	if picked, err := engine.PickVMFlavorIn(flavors, flavorID, zoneOf); err != nil {
		return errResult(err), true
	} else if picked != "" {
		flavorID = picked
	}

	// The image with its metadata fields: image_id by UUID, image by name
	// (images.Resolve: ambiguous is USAGE with the candidates, none is
	// NOT_FOUND).
	if err := s.checkConfiguredImage(ctx, eng, args); err != nil {
		return errResult(err), true
	}
	imgDetail, err := eng.BootImage(ctx, projectID)
	if err != nil {
		return errResult(err), true
	}
	diskSize, diskNote := provision.BootDiskGB(eng.Config.DiskSize, imgDetail.MinDisk)

	// Continue the recorded VM with the access methods installed at its creation.
	// A call bound to a specific VM UUID must adopt that exact VM or refuse
	// without falling back to CreateVM.
	boundID := firstNonEmptyStr(stringArg(args, continuedVMArg), provisionAdoptIDOf(ctx))
	adoptRec, adopted, err := creatingVM(ctx, eng, vmName, boundID, boundID == "" && expectedAdoptVMID == "")
	if err != nil {
		return errResult(err), true
	}
	if boundID != "" && (adopted == nil || adoptRec == nil || !sameResourceID(adopted.ID, boundID)) {
		return errResult(continuedVMGoneError("provision", boundID, callerOf(ctx) != nil)), true
	}
	if expectedAdoptVMID != "" && (adopted == nil || !sameResourceID(adopted.ID, expectedAdoptVMID)) {
		return errResult(continuedVMGoneError("provision", expectedAdoptVMID, callerOf(ctx) != nil)), true
	}
	if adopted != nil && adopted.Name != "" && stringArg(args, "name") == "" {
		vmName = adopted.Name
	}
	// image_metadata by the image's declared fields (internal/images, the
	// same rules as the CLI deploy and deploy_apply). An EMPTY public_key
	// triggers a 500, and so does a trailing newline (the keygen appends
	// one): the key goes in trimmed. linux_password is mandatory for most
	// images — without it the VM boots to error_creating. The read-only
	// status flags vmm_enabled / guest_agent_ready are never sent.
	// Explicit values (image_metadata, --meta) win; a mandatory field nobody
	// filled refuses the call here, before the boot FIP and the VM.
	in := images.Inputs{Hostname: vmName, Login: "user1", Values: metaValues, ValidateOwnerKey: adopted == nil}
	_, planned, err := images.FillMetadata(imgDetail.MetadataFields, in)
	if err != nil {
		return errResult(err), true
	}
	var password string
	var localKeyFingerprint string
	if adopted != nil {
		localKeyFingerprint = adoptRec.SSHKeyFingerprint
	} else {
		in.GenPassword = func() string {
			password = genPassword(16)
			return password
		}
	}
	// A caller's key or a password-only image does not need a local SSH
	// identity. Over HTTP the owner's key must work from outside the server.
	if mode != VMAccessHTTP && (adopted != nil && localKeyFingerprint != "" || adopted == nil && !planned.CallerKey && len(planned.KeyFields) > 0) {
		if err := eng.EnsureSSHKey(); err != nil {
			return errResult(err), true
		}
		in.PublicKey = strings.TrimSpace(eng.SSHPubKey)
	}
	imgMeta, filled, err := images.FillMetadata(imgDetail.MetadataFields, in)
	if err != nil {
		return errResult(err), true
	}
	localKey := filled.KeyUsed
	sshUser := firstNonEmptyStr(filled.Login, "user1")
	createdAt := clock.Now()
	if adopted != nil {
		sshUser, createdAt = firstNonEmptyStr(adoptRec.SSHUser, sshUser), adoptRec.CreatedAt
		localKey = localKeyFingerprint != "" && localKeyFingerprint == provisionKeyFingerprint(in.PublicKey)
	} else {
		if err := requiredVMMetadata(filled); err != nil {
			return errResult(err), true
		}
		if localKey {
			localKeyFingerprint = provisionKeyFingerprint(in.PublicKey)
		}
	}

	// Resolve a subnet + security group for the network interface. Omitting the
	// interfaces section makes the create API 500 — the request MUST carry an
	// explicit interface (subnet + SG). The subnet and the group are the
	// zone's (by the nested availability_zone id, else by a name containing
	// the zone name), as deploy picks them. A subnet or a group of another
	// zone keeps the VM from booting (error_creating) while the boot FIP and
	// the VM are billed, so a zone without them is refused here, before
	// anything is created — CONFIG_INVALID, as deploy.
	zoneName := ""
	if zone != nil {
		zoneName = zone.Name
	}
	if err := provision.ClosedZoneError(zones, region); err != nil {
		return errResult(err), true
	}
	subnets, err := eng.Cloud.ListSubnets(ctx, projectID)
	if err != nil {
		return errResult(fmt.Errorf(i18n.T("list subnets: %w", "список подсетей: %w"), err)), true
	}
	if len(subnets) == 0 {
		return errResult(fmt.Errorf("%s", i18n.T("no subnets in project — cannot attach a network interface", "в проекте нет подсетей — невозможно подключить сетевой интерфейс"))), true
	}
	// subnet_id as given; else the zone's main subnet, then a routed one
	// (provision.PickSubnet, as deploy). A subnet the project does not
	// have, or one of another zone, keeps the VM from booting while it and
	// its boot FIP are billed: the one rule of the preview and the call
	// (engine.SubnetForVM).
	subnetID := stringArg(args, "subnet_id")
	subnet, err := engine.SubnetForVM(subnets, zones, region, zoneName, subnetID)
	if err != nil {
		return errResult(err), true
	}
	if subnet == nil {
		return errAnswer(engine.NoSubnetError(zoneName, region), map[string]any{"missing": []string{"subnet_id"}}), true
	}
	subnetID = subnet.ID
	var netWarnings []string
	gateway := ""
	if subnet != nil {
		gateway = subnet.DefaultGateway
		if subnet.NoDNS() {
			netWarnings = append(netWarnings, provision.SubnetNoDNSWarning(subnet.Name))
		}
	}
	// The zone's default group (provision.PickSecurityGroup, as deploy).
	// Groups only in other zones, none at all or an unreadable list:
	// refused, as deploy — a VM without a group is billed and unreachable.
	var sgIDs []string
	sgName := ""
	sgs, sgErr := eng.Cloud.ListSecurityGroups(ctx, projectID)
	if sgErr != nil {
		return errResult(fmt.Errorf(i18n.T("list security groups: %w", "список групп безопасности: %w"), sgErr)), true
	}
	{
		i := provision.PickSecurityGroup(sgs, region, zoneName)
		if i < 0 {
			return errResult(engine.NoSecurityGroupError(zoneName, region)), true
		}
		chosen := sgs[i]
		sgIDs, sgName = []string{chosen.ID}, chosen.Name
		// What a new VM needs from its group (ingress TCP 22, system
		// egress): in the answer, the VM is created either way.
		if rules, re := provision.GroupRules(ctx, eng.Cloud, chosen); re == nil {
			netWarnings = append(netWarnings, provision.CheckVMGroupRules(rules, gateway).Warnings(chosen.Name)...)
		}
	}

	// no_public_ip → a private VM: interface type "regular", no floating IP.
	// This is the valid target type for a load balancer (a direct-public-IP VM
	// has a "direct_ip" interface, which NLB rejects). Skipping the FIP also
	// avoids the FIP path entirely.
	noPublicIP, _ := args["no_public_ip"].(bool)

	// The v1.1 create API expects NAME-based fields (flavor_name/image_name/
	// disk_type_name) — sending UUIDs 500s. Mirror deploy_apply (the proven path):
	// resolve the flavor UUID back to its name, use the image's name.
	flavorName := flavorID
	for _, fl := range flavors {
		if fl.ID == flavorID {
			flavorName = fl.Name
			break
		}
	}

	// Create VM
	req := provision.CreateVMRequest{
		ProjectID:          projectID,
		Name:               vmName,
		FlavorName:         flavorName,
		AvailabilityZoneID: region,
		ImageName:          imgDetail.Name,
		ImageMetadata:      imgMeta,
		SecretMetadata:     images.SendsSecret(metaValues, filled),
		Disks: []provision.DiskReq{
			{
				Name:         provision.FitName(vmName, "-boot"),
				Size:         diskSize,
				DiskTypeName: "SSD",
			},
		},
		Interfaces: []provision.InterfaceReq{
			{
				Type:                     "regular",
				SubnetID:                 subnetID,
				InterfaceSecurityEnabled: true,
				SecurityGroups:           sgIDs,
			},
		},
	}

	// Execution repeats the catalog and network reads. Do not send a
	// different request if a default changed after the gate compared previews.
	if !matchesProvisionPreview(approved, req, flavorID, imgDetail.ID) {
		return s.gated("provision", s.planProvision)(ctx, withoutConsent(args))
	}

	// The public IP goes on at creation, as in deploy: Cloud.ru images set
	// up their apt mirror at first boot and need the internet for it; a VM
	// that boots offline can spend 10+ minutes on mirror timeouts before
	// sshd starts. A FIP that cannot be reserved now is attached after boot.
	if password != "" {
		local := *eng
		local.Cloud = provisionNetwork{CloudAPI: eng.Cloud, password: password}
		eng = &local
	}
	statePath := state.DefaultPath(eng.StateDir)
	var access provisionAccess
	removeFile := true
	if adopted != nil {
		access.fileID = adoptRec.VMAccessID(adoptRec.ProjectID, eng.Maker())
	} else {
		delivery, err := deliveryFor(mode, filled, filled.KeyUsed, noPublicIP)
		if err != nil {
			return errResult(err), true
		}
		switch delivery {
		case personalPassword:
			access.password = password
			if password != "" && needPersonalAccessFile(!noPublicIP, callerOf(ctx) != nil, filled.CallerKey || filled.KeyUsed) {
				file, ferr := config.CreateVMAccess(password)
				if ferr != nil {
					return errResult(ferr), true
				}
				access.fileID = file.ID
				defer func() {
					err := file.Finish(removeFile)
					if err == nil && removeFile {
						err = forgetProvisionAccess(eng.StateDir, file.ID)
					}
					if err != nil {
						answer = withAccessCleanupWarning(answer)
					}
				}()
				if err := recordProvisionAccess(ctx, eng, projectID, vmName, file.ID); err != nil {
					if s.projectBound {
						err = state.UnavailableError(err)
					}
					return errResult(err), true
				}
			}
		case passwordFile:
			file, err := config.CreateVMAccess(password)
			if err != nil {
				return errResult(err), true
			}
			access.fileID = file.ID
			defer func() {
				err := file.Finish(removeFile)
				if err == nil && removeFile {
					err = forgetProvisionAccess(eng.StateDir, file.ID)
				}
				if err != nil {
					answer = withAccessCleanupWarning(answer)
				}
			}()
			if err := recordProvisionAccess(ctx, eng, projectID, vmName, file.ID); err != nil {
				if s.projectBound {
					err = state.UnavailableError(err)
				}
				return errResult(err), true
			}
		}
	}
	noteStackVMAccess(ctx, eng, access.fileID)
	if adopted == nil {
		// The receipt and password stay local. The cloud sees an independent
		// marker to distinguish concurrent requests for the same VM name.
		req.Description = "evo-vm-" + crand.Text()
		if err := bindStackVMRequest(ctx, req.Description); err != nil {
			return errResult(err), true
		}
	}
	_, hasConfirmedPreview := confirmedPreviewSig(ctx)
	fipChangedAnswer := func(existingVMID string) (string, bool) {
		p, perr := s.planProvision(ctx, args)
		if perr != nil {
			return errResult(perr), true
		}
		if p.Execute == nil {
			return p.answer, p.answerErr
		}
		out := map[string]any{"status": "confirmation_required"}
		for k, v := range p.Preview {
			out[k] = v
		}
		if existingVMID != "" && out["vm_id"] == nil {
			out["vm_id"] = existingVMID
		}
		if existingVMID != "" {
			access.fileFields(out)
		}
		if p.PreviewChangedWarning != "" {
			out["warning"] = p.PreviewChangedWarning
		}
		if p.PreviewKey != "" && p.PreviewSig != "" {
			if tok := s.resetPreviewSig(ctx, p.PreviewKey, p.PreviewSig); tok != "" {
				out["preview_token"] = tok
			}
		}
		return toJSON(out), true
	}
	var bootFIP *provision.FloatingIP
	var bootFIPCreated bool
	if adopted != nil && adoptRec.FloatingIPID != "" {
		// The boot FIP the first call made: waited for below, not made again.
		bootFIP = &provision.FloatingIP{ID: adoptRec.FloatingIPID}
	} else if !noPublicIP && adopted == nil {
		// The marks of addresses lost by earlier calls are read first and
		// this call's own is left (floatingip): no VM is created beside an
		// address nothing finds.
		fipCtx := ctx
		if hasConfirmedPreview {
			fipCtx = engine.WithExpectedFIP(ctx, plannedFIP.Choice())
		}
		err, werr := withProvisionAddressMarksFlush(ctx, statePath, func(sf *state.File, flush func() error) (err error) {
			bootFIP, bootFIPCreated, err = eng.CreateBootFIPWithSave(fipCtx, projectID, region, vmName, sf, flush)
			return err
		})
		if _, changed := engine.AsFIPChoiceChanged(err); changed {
			return fipChangedAnswer("")
		}
		if ask, ok := floatingip.AsAsk(err); ok {
			return s.addressQuestion(ctx, "provision", eng, ask, nil), false
		}
		if err != nil {
			return errAnswer(err, s.addressFields(err, werr)), true
		}
		req.Interfaces[0].AttachExternalIPID = engine.BootFIPAttachID(bootFIP)
		if bootFIP != nil {
			pp.StepDone(i18n.Tf("Floating IP %s reserved", "Зарезервирован floating IP %s", bootFIP.IPAddress))
		}
	}
	fipID := ""
	fipOwned := adoptRec != nil && adoptRec.FloatingIPOwned
	fipExternal := adoptRec != nil && adoptRec.FloatingIPExternal
	if bootFIP != nil {
		fipID = bootFIP.ID
		fipExternal = false
		if adopted == nil {
			fipOwned = true
		}
	}

	// Preserve the agreed floating IP choice across wait=false / call-budget
	// pauses when upfront boot FIP reservation did not produce a FloatingIPID
	// (e.g. refused with HTTP 400). Cleared once the VM finishes or owns a FIP.
	var plannedFIPState *state.PlannedFloatingIP
	if !noPublicIP && fipID == "" && !fipExternal {
		switch {
		case adopted == nil:
			c := plannedFIP.Choice()
			if c.Name != "" || c.ID != "" {
				plannedFIPState = &state.PlannedFloatingIP{
					Name:   c.Name,
					ID:     c.ID,
					Reused: c.Reused,
					Base:   provision.DefaultBootFIPName(vmName),
				}
			}
		case hasConfirmedPreview:
			c := plannedFIP.Choice()
			base := ""
			if adoptRec != nil && adoptRec.PlannedFloatingIP != nil {
				base = adoptRec.PlannedFloatingIP.Base
			}
			if c.Name != "" || c.ID != "" {
				plannedFIPState = &state.PlannedFloatingIP{
					Name:   c.Name,
					ID:     c.ID,
					Reused: c.Reused,
					Base:   base,
				}
			}
		case adoptRec != nil && adoptRec.PlannedFloatingIP != nil:
			cp := *adoptRec.PlannedFloatingIP
			plannedFIPState = &cp
		}
	}

	// saveState records the VM in the local state, so status and destroy
	// see it (and release its FIP). Its error goes into the answer: a VM
	// missing from the state is billed and destroy cannot find it.
	// ports holds what sgrules.Open recorded (the group, the ports, the
	// rules it created): destroy deletes those rules.
	expectedVMIP := ""
	if adoptRec != nil {
		expectedVMIP = adoptRec.ExpectedPublicIP()
	}
	var ports state.DeploymentRecord
	clearPersonalAccess := false
	saveState := func(vmID, status, publicIP string, fipUnconfirmed bool) error {
		return state.Update(statePath, stateLockWait, func(sf *state.File) error {
			recordProject := projectID
			var prevUnconfirmed bool
			var prevExpectedIP string
			var prevFIPID string
			if old := sf.FindDeployment(vmID); old != nil {
				if s.projectBound {
					if !sameCallProject(ctx, old.ProjectID, projectID) {
						return clierrors.New(clierrors.CodeConfigInvalid, i18n.T("Cannot update the saved deployment.", "Не удалось обновить сохранённое развёртывание."), "")
					}
					recordProject = old.ProjectID
				}
				prevUnconfirmed = old.FloatingIPUnconfirmed
				prevExpectedIP = old.ExpectedPublicIP()
				prevFIPID = old.FloatingIPID
			}
			if prevExpectedIP == "" {
				prevExpectedIP = expectedVMIP
			}
			effectiveFIPID := firstNonEmptyStr(fipID, prevFIPID)
			// Keep FloatingIPUnconfirmed=true from the moment a FloatingIPID or
			// expected IP is recorded through cutShort, timeout, cancellation, and
			// adoption, clearing it only after positive binding confirmation.
			unconfirmed := (effectiveFIPID != "" || prevExpectedIP != "") && (fipUnconfirmed || (prevUnconfirmed && publicIP == ""))
			savedExpectedIP := ""
			if unconfirmed || publicIP == "" {
				savedExpectedIP = prevExpectedIP
			}
			var savePlannedFIP *state.PlannedFloatingIP
			if status == "creating" && fipID == "" && !fipExternal && plannedFIPState != nil {
				cp := *plannedFIPState
				savePlannedFIP = &cp
			}
			rec := state.DeploymentRecord{
				ID:                    vmID,
				VMID:                  vmID,
				VMIP:                  publicIP,
				ExpectedVMIP:          savedExpectedIP,
				VMName:                vmName,
				CreatedBy:             eng.Maker(),
				Source:                state.SourceProvision,
				ProjectID:             recordProject,
				VMFlavor:              flavorID,
				Region:                region,
				SSHUser:               sshUser,
				SSHKeyFingerprint:     localKeyFingerprint,
				Status:                status,
				FloatingIPID:          effectiveFIPID,
				FloatingIPUnconfirmed: unconfirmed,
				FloatingIPOwned:       fipID != "" && !fipExternal && fipOwned,
				FloatingIPExternal:    fipExternal,
				PlannedFloatingIP:     savePlannedFIP,
				SecurityGroupID:       ports.SecurityGroupID,
				SecurityGroupPorts:    ports.SecurityGroupPorts,
				OpenedRules:           ports.OpenedRules,
				CreatedAt:             createdAt,
				UpdatedAt:             clock.Now(),
			}
			if clearPersonalAccess {
				rec.ClearVMAccess()
			} else {
				rec.SetVMAccessID(access.fileID)
			}
			sf.UpsertDeployment(rec)
			if fipID != "" && !fipExternal {
				floatingip.ForgetByID(sf, recordProject, fipID)
			}
			return nil
		})
	}
	cli := callerOf(ctx) != nil
	// notInState is the sentence an answer gets when saveState failed.
	notInState := func(vmID string, err error) string {
		if err == nil {
			return ""
		}
		if s.projectBound {
			if isUUID(vmID) {
				return i18n.Tf(" The state file could not be saved. Check VM %s by ID with vm_get and ask the operator to recover its state before retrying.",
					" Не удалось сохранить состояние. Проверьте ВМ %[1]s командой evo vm get %[1]s и попросите оператора восстановить запись перед повтором.", vmID)
			}
			return i18n.Tf(" The state file could not be saved. Find VM %s with vm_list (or evo vm list) and ask the operator to recover its state before retrying.",
				" Не удалось сохранить состояние. Найдите ВМ %s через evo vm list и попросите оператора восстановить запись перед повтором.", quoteCloud(vmID))
		}
		if recorded, _ := recordedVM(statePath, vmID); recorded {
			return i18n.Tf(" WARNING: the state file could not be updated (%v); an earlier record for VM %s remains in the state and may lack its final status, IP or opened ports; whether and when to delete it (by its id, or in the Cloud.ru console) — ask the person.",
				" Не удалось обновить файл состояния (%v). В файле состояния осталась прежняя запись о ВМ %s без итогового статуса, IP или открытых портов. Спросите человека, нужно ли удалить ВМ по ID или в консоли Cloud.ru.", err, quoteCloud(vmID))
		}
		if cli {
			return i18n.Tf(" WARNING: the state file could not be saved (%v), so VM %s is NOT in the state and evo destroy will not find it by this folder; whether and when to delete it (by its id, or in the Cloud.ru console) — ask the person.",
				" Не удалось сохранить файл состояния (%v). Запись о ВМ %s отсутствует, поэтому evo destroy из этой папки её не найдёт. Спросите человека, нужно ли удалить ВМ по ID или в консоли Cloud.ru.", err, quoteCloud(vmID))
		}
		return i18n.Tf(" WARNING: the state file could not be saved (%v), so VM %s is NOT in the state and destroy will not find it by this folder; whether and when to delete it (by its id, or in the Cloud.ru console) — ask the person.",
			" Не удалось сохранить файл состояния (%v). Запись о ВМ %s отсутствует, поэтому evo destroy из этой папки её не найдёт. Спросите человека, нужно ли удалить ВМ по ID или в консоли Cloud.ru.", err, quoteCloud(vmID))
	}

	vm := adopted
	if vm != nil {
		pp.StepDone(i18n.Tf("VM %s (id %s), which an earlier call left creating, is adopted: no second VM", "ВМ %s (id %s), которую оставил создаваться прошлый вызов, подхвачена: второй ВМ не будет", vmName, quoteCloud(vm.ID)))
	} else if boundID != "" {
		return errResult(continuedVMGoneError("provision", boundID, callerOf(ctx) != nil)), true
	} else {
		createStart := clock.Now()
		removeFile = false
		created, err := provision.CreateVMChecked(ctx, eng.Cloud, req)
		if err == nil && echoesVMPassword(created.ID, imgMeta, filled) {
			err = clierrors.New(clierrors.CodeAPIError, i18n.T("the create response has no usable VM id", "ответ на создание ВМ не содержит пригодного ID"), "")
		}
		if err != nil && provisionCreateRejected(err) {
			removeFile = true
			// The API refused the create: this call made no VM. A VM found by
			// the name now is another one (a 409 for a name already taken) —
			// it is not adopted and its record is not touched; a boot FIP
			// created by this call is released, while a
			// pre-existing/reused FIP is never deleted on rollback.
			var fipErr error
			if bootFIPCreated {
				fipErr = eng.ReleaseBootFIP(bootFIP, projectID)
				if fipErr == nil && bootFIP != nil {
					forgetProvisionAddressMark(ctx, statePath, projectID, bootFIP.ID)
				}
			}
			if provision.IsNameTaken(err) {
				hint := i18n.Tf("Check that VM with vm_get %s (or vm_list); pass another name.",
					"Проверьте её: evo vm get %s — если это ВМ прерванного запуска, она ещё создаётся; иначе укажите другое имя.", vmName)
				if cli {
					hint = i18n.Tf("Check that VM with evo vm get %s (or evo vm list); pass another name.",
						"Проверьте её: evo vm get %s — если это ВМ прерванного запуска, она ещё создаётся; иначе укажите другое имя.", vmName)
				}
				return fipLeftAnswer(clierrors.Wrap(clierrors.CodeUsage,
					i18n.Tf("a VM named %s already exists in this project (Cloud.ru answered 409); no VM was created", "ВМ с именем %s в проекте уже есть (Cloud.ru ответил 409); ВМ не создана", vmName),
					hint, err), bootFIP, fipErr, "", cli), true
			}
			return fipLeftAnswer(vmCreateError(err, req.SecretMetadata), bootFIP, fipErr, "", cli), true
		}
		if err != nil {
			// The VM can exist although the call failed (HTTP 408, 5xx, timeout,
			// cancel, a lost answer): then it is billed and holds the FIP — record it.
			// An empty or unreadable list does not prove the VM was not created,
			// so never release the boot FIP while the outcome is unknown.
			if found, _ := provision.FindCreatedVMChecked(ctx, eng.Cloud, projectID, vmName, createStart, req.Description); found != nil && !echoesVMPassword(found.ID, imgMeta, filled) {
				serr := saveState(found.ID, "creating", "", true)
				pp.Hint(vmLeftNote(found.ID, ""))
				msg := provisionLostOrInterruptedMsg(cli, found.ID, notInState(found.ID, serr), true)
				reason := clierrors.CodeAPIError
				if stderrors.Is(err, context.Canceled) {
					reason = clierrors.ReasonInterrupted
				}
				return errAnswer(clierrors.New(reason, msg, ""), access.fields(map[string]any{"vm_id": found.ID})), true
			}
			noteUnknownStackVM(ctx)
			createErr := vmCreateError(err, req.SecretMetadata)
			if access.fileID != "" {
				createErr = unknownVMCreateError(err)
			}
			return fipRetainedAnswer(createErr, bootFIP, access.fileID, cli), true
		}
		// Recorded at once, as the CLI deploy does: a hard stop during the wait
		// below (kill, OOM) must not leave the VM and its boot FIP billed with no
		// record (QA r3 R5). The later saves update it.
		vm = created
		recordErr := s.recordAcceptedVM(ctx, vm.ID)
		_ = saveState(vm.ID, "creating", "", true)
		if recordErr != nil {
			msg := i18n.Tf("VM %s was created, but its ID could not be saved for recovery. Check the VM by ID before retrying.",
				"ВМ %s создана, но сохранить её ID для восстановления не удалось. Проверьте ВМ по ID перед повторным вызовом.", quoteCloud(vm.ID))
			return errAnswer(stderrors.New(msg), access.fields(map[string]any{"vm_id": vm.ID})), true
		}
		pp.StepDone(i18n.Tf("Request accepted: VM %s, id %s", "Запрос принят: ВМ %s, id %s", vmName, quoteCloud(vm.ID)))
	}

	leftFields := func(fields map[string]any) map[string]any {
		fields["vm_id"] = vm.ID
		return access.fields(fields)
	}

	// interrupted answers a cancelled call (client gone, notifications/
	// cancelled, server stopping): the VM exists and is billed, so the
	// answer names it, and the state has it.
	interrupted := func(publicIP string, fipUnconfirmed bool) (string, bool) {
		serr := saveState(vm.ID, "creating", publicIP, fipUnconfirmed)
		pp.Hint(vmLeftNote(vm.ID, ""))
		msg := provisionLostOrInterruptedMsg(cli, vm.ID, notInState(vm.ID, serr), false)
		return errAnswer(clierrors.Wrap(clierrors.ReasonInterrupted, msg, "", context.Canceled),
			leftFields(map[string]any{})), true
	}

	// Poll until active, as long as deploy waits (CLOUDRU_TIMEOUT).
	pollTimeout := eng.VMPollTimeout()
	deadline := time.After(pollTimeout)
	pollEvery := 5 * time.Second
	if eng.Timings.VMPollInterval > 0 {
		pollEvery = eng.Timings.VMPollInterval // tests
	}
	ticker := time.NewTicker(pollEvery)
	defer ticker.Stop()
	// The wait in deploy's words; closed on every way out.
	wait := eng.VMWaitLine(pp)
	defer wait.Done()
	// The budget of an MCP call, or wait=false (D69): the VM is answered
	// as it is then, and the repeat of the call finishes it.
	var budget <-chan time.Time
	// readCtx is ctx ended by the budget too, which leaves the call time
	// to answer (callBound): the reads of the VM and the wait for its
	// floating IP are part of the call (agent run of 1.7.0: a read past
	// the budget had no bound). endCtx ends with the budget itself: the
	// last read of the VM, in that time to answer.
	readCtx, endCtx := ctx, ctx
	if left, capped := s.waitLeft(ctx, args); capped {
		left, _ = callBound(ctx, left)
		cut := time.NewTimer(left)
		defer cut.Stop()
		budget = cut.C
		var cancel, endCancel context.CancelFunc
		readCtx, cancel = context.WithTimeout(ctx, left)
		defer cancel()
		endCtx, endCancel = callEndCtx(ctx)
		defer endCancel()
	}
	vmStatus := "creating"
	// cutShort is the answer of a call the budget ended: the VM as it is.
	cutShort := func() (string, bool) {
		serr := saveState(vm.ID, "creating", "", true)
		return toJSON(provisionCreating(args, vm.ID, vmName, vmStatus, access, int(clock.Since(started).Seconds()), notInState(vm.ID, serr), cli)), false
	}

	for {
		select {
		case <-budget:
			// The state now, not the one of the last tick (axis 2).
			updated, err := eng.CheckedVM(endCtx, vm.ID)
			if provision.IsVMIDMismatch(err) {
				return errAnswer(err, leftFields(map[string]any{})), true
			}
			if err == nil && updated != nil && updated.Status != "" {
				vmStatus = provisionStatus(updated.Status)
			}
			return cutShort()
		case <-deadline:
			// Billed whatever its state: keep it where destroy finds it.
			serr := saveState(vm.ID, "creating", "", true)
			pp.Hint(vmLeftNote(vm.ID, "") + i18n.T("; to wait longer next time: CLOUDRU_TIMEOUT (seconds)", "; ждать дольше: CLOUDRU_TIMEOUT (в секундах)"))
			saved := ""
			if serr == nil {
				saved = i18n.T(", and it is recorded in the state", ". Запись о ВМ сохранена в файле состояния")
			}
			msg := provisionTimeoutMsg(cli, vm.ID, pollTimeout, saved, notInState(vm.ID, serr))
			return errAnswer(stderrors.New(msg), leftFields(map[string]any{"status": "timeout"})), true
		case <-wait.C():
			wait.Show()
		case <-ticker.C:
			updated, err := eng.CheckedVM(readCtx, vm.ID)
			if provision.IsVMIDMismatch(err) {
				return errAnswer(err, leftFields(map[string]any{})), true
			}
			if err != nil || updated == nil {
				continue
			}
			if updated.Status == "active" || updated.Status == "running" {
				vmStatus = provisionStatus(updated.Status)
				pp.StepDone(i18n.Tf("VM %s active (%s)", "ВМ %s активна (%s)", vmName, engine.ElapsedText(wait.Elapsed())))
				// Assign a floating (public) IP unless a private VM was requested.
				publicIP := ""
				// fipErr: the public IP is not on the VM. The answer is then
				// partial, without an SSH line: an address that is not
				// attached was reported as the VM's (release audit, R-02).
				var fipErr error
				switch {
				case bootFIP != nil:
					ip, id, err := eng.WaitBootFIP(readCtx, bootFIP, vm.ID, projectID)
					if floatingip.InvalidBinding(err) {
						return errAnswer(err, leftFields(map[string]any{"floating_ip_id": fipID})), true
					}
					publicIP, fipID, fipErr = ip, firstNonEmptyStr(id, fipID), err
				case !noPublicIP:
					// The FIP made after boot is recorded too, so destroy
					// releases it even when attaching it failed; an already-
					// attached user-owned FIP is marked external instead.
					var assigned engine.AssignedFIP
					fipBase := ""
					assignCtx := readCtx
					if adopted == nil {
						fipBase = provision.DefaultBootFIPName(vmName)
					} else if adoptRec != nil && adoptRec.PlannedFloatingIP != nil {
						fipBase = adoptRec.PlannedFloatingIP.Base
						if fipBase == "" && !adoptRec.PlannedFloatingIP.Reused {
							fipBase = adoptRec.PlannedFloatingIP.Name
						}
					}
					if hasConfirmedPreview {
						assignCtx = engine.WithExpectedFIP(readCtx, plannedFIP.Choice())
					} else if adoptRec != nil && adoptRec.PlannedFloatingIP != nil {
						assignCtx = engine.WithExpectedFIP(readCtx, engine.FIPChoice{
							Name:   adoptRec.PlannedFloatingIP.Name,
							ID:     adoptRec.PlannedFloatingIP.ID,
							Reused: adoptRec.PlannedFloatingIP.Reused,
						})
					}
					err, werr := withProvisionAddressMarksFlush(readCtx, statePath, func(sf *state.File, flush func() error) (err error) {
						assigned, err = eng.AssignFloatingIPNamedWithSave(assignCtx, vm.ID, vmName, fipBase, projectID, region, sf, flush)
						return err
					})
					if _, changed := engine.AsFIPChoiceChanged(err); changed {
						return fipChangedAnswer(vm.ID)
					}
					if floatingip.InvalidBinding(err) {
						serr := saveState(vm.ID, "provisioned", "", true)
						fields := leftFields(s.addressFields(err, werr))
						msg := err.Error() + notInState(vm.ID, serr)
						reason, _, hint := errReason(err, fields)
						return errAnswer(clierrors.New(reason, msg, hint), fields), true
					}
					if persist, ok := floatingip.AsPersist(err); ok {
						if persist.FIP != nil && persist.FIP.ID != "" {
							fipID = persist.FIP.ID
							fipOwned = true
							fipExternal = false
						}
						serr := saveState(vm.ID, "provisioned", assigned.IP, assigned.IP == "")
						fields := leftFields(s.addressFields(err, werr))
						msg := err.Error() + notInState(vm.ID, serr)
						return errAnswer(clierrors.New(clierrors.CodeConfigInvalid, msg, ""), fields), true
					}
					if _, lost := floatingip.AsLost(err); lost {
						// No second address: the VM is recorded, the call
						// stops with what may be billed (D107).
						serr := saveState(vm.ID, "provisioned", "", true)
						fields := leftFields(s.addressFields(err, werr))
						msg := i18n.Tf("VM %s is active and billed. The floating IP create did not return an address. Check the VM and its addresses.%s",
							"ВМ %s работает и оплачивается. Запрос создания плавающего IP не вернул адрес. Проверьте ВМ и её адреса.%s", quoteCloud(vm.ID), notInState(vm.ID, serr))
						reason, _, _ := errReason(err, fields)
						return errAnswer(clierrors.New(reason, msg, ""), fields), true
					}
					if assigned.External {
						publicIP, fipID, fipOwned, fipExternal, fipErr = assigned.IP, "", false, true, err
					} else {
						publicIP, fipID, fipOwned, fipExternal, fipErr = assigned.IP, assigned.ID, assigned.ID != "", false, err
					}
				}
				if fipErr == nil && !noPublicIP && expectedVMIP != "" {
					validWant, ok := provision.ConfirmedIPAddress(expectedVMIP)
					if !ok {
						fipErr = clierrors.New(clierrors.CodeAPIError,
							i18n.Tf("recorded public IP %q for VM %s is invalid",
								"записанный публичный IP %q для ВМ %s некорректен", expectedVMIP, quoteCloud(vm.ID)),
							"")
						publicIP = ""
					} else if publicIP != "" && strings.TrimSpace(publicIP) != validWant {
						fipErr = clierrors.New(clierrors.CodeAPIError,
							i18n.Tf("floating IP %[1]s reports public IP %[2]s instead of recorded %[3]s for VM %[4]s",
								"floating IP %[1]s сообщает публичный IP %[2]s вместо записанного %[3]s для ВМ %[4]s",
								quoteCloud(fipID), quoteCloud(publicIP), quoteCloud(validWant), quoteCloud(vm.ID)),
							"")
						publicIP = ""
					}
				}
				if ctx.Err() != nil {
					if fipErr != nil {
						publicIP = ""
					}
					return interrupted(publicIP, fipErr != nil || publicIP == "")
				}
				if readCtx.Err() != nil {
					// The budget ended the wait for the address: the
					// repeat adopts the VM and waits for it again (its
					// floating IP is recorded, fipID).
					return cutShort()
				}
				if fipErr != nil {
					publicIP = ""
				}
				if publicIP != "" {
					pp.StepDone(i18n.Tf("Public IP: %s", "Внешний IP: %s", publicIP))
				}
				// The ports asked for, in the VM's group: the same code as
				// deploy, the rules recorded for destroy.
				var opened *sgrules.OpenResult
				portsNote := ""
				// sgIDs always holds the zone's group: provision refuses without one.
				if len(tcpPorts)+len(udpPorts) > 0 && fipErr == nil && (noPublicIP || publicIP != "") {
					res := sgrules.Open(ctx, eng.Cloud, projectID, sgIDs[0], tcpPorts, udpPorts, stringArg(args, "cidr"), vm.ID, &ports)
					opened = &res
					portsNote = res.Note()
					engine.ShowOpenedPorts(pp, res, &ports, firstNonEmptyStr(sgName, sgIDs[0]))
				}
				savedPersonalFileID := ""
				if access.password != "" && access.fileID != "" {
					savedPersonalFileID = access.fileID
					access.fileID = ""
					clearPersonalAccess = true
				}
				if serr := saveState(vm.ID, "running", publicIP, fipErr != nil || (fipID != "" && publicIP == "")); serr != nil {
					clearPersonalAccess = false
					if savedPersonalFileID != "" {
						access.fileID = savedPersonalFileID
					}
					return errAnswer(stderrors.New(i18n.Tf("VM %s is active and billed.%s", "ВМ %s работает и оплачивается.%s", quoteCloud(vm.ID), notInState(vm.ID, serr))),
						leftFields(map[string]any{"vm_ip": publicIP})), true
				}
				clearPersonalAccess = false
				if savedPersonalFileID != "" {
					removeFile = true
				}

				// The VM got the agent's deploy key: the ssh command
				// uses it and the project's known_hosts, as deploy_apply's
				// (deployKeySSH). With a key of the caller's, or none,
				// plain ssh is theirs to make work.
				deployKey := publicIP != "" && localKey
				sshCmd := fmt.Sprintf("ssh %s@%s", sshUser, publicIP)
				sshWarning := ""
				if deployKey {
					sshCmd, sshWarning = s.deploymentSSH(eng.StateDir, sshUser, publicIP, "")
				}
				loginInfo := sshCmd
				if deployKey && s.projectBound {
					loginInfo = operatorDeployKeyHint()
				}
				msg := i18n.Tf("VM %s is active at %s. SSH: %s%s", "ВМ %s работает по адресу %s. SSH: %s%s", quoteCloud(vm.ID), quoteCloud(publicIP), loginInfo, sshWarning)
				if noPublicIP {
					msg = i18n.Tf("VM %s is active (private — no public IP, interface type 'regular'). Usable as a load-balancer target; reach it only from inside the VPC.",
						"ВМ %s работает в приватной сети: публичного IP нет, тип интерфейса regular. Её можно сделать целью балансировщика; доступ — только из VPC.", quoteCloud(vm.ID))
				}
				res := map[string]any{
					"status":   "ok",
					"vm_id":    vm.ID,
					"vm_ip":    publicIP,
					"private":  noPublicIP,
					"ssh_user": sshUser,
					"flavor":   flavorID,
					"region":   region,
					"disk_gb":  diskSize,
				}
				if !s.projectBound {
					res["state_dir"] = config.DataDir(eng.StateDir)
				}
				// Names read with the catalogue and the zones (Линия CLI):
				// a person sees «name (id)».
				if n := flavorNameOf(flavors, flavorID); n != "" {
					res["flavor_name"] = n
				}
				if zoneName != "" {
					res["region_name"] = zoneName
				}
				if deployKey && sshCmd != "" {
					res["ssh"] = sshCmd
				}
				if len(netWarnings) > 0 {
					res["warnings"] = netWarnings
				}
				if opened != nil {
					res["ports"] = opened
				}
				if portsNote != "" {
					msg += i18n.T(" Ports: ", " Порты: ") + portsNote + "."
				}
				access.fields(res)
				res["message"] = msg + access.note()
				warning := diskNote
				if warning != "" {
					res["warning"] = warning
				}
				if fipErr != nil {
					if len(filled.Sensitive) > 0 {
						fipErr = clierrors.New(clierrors.CodeAPIError, i18n.T("address attachment failed", "не удалось привязать адрес"), "")
					}
					return provisionNoPublicIP(cli, res, vm.ID, fipID, fipErr), true
				}
				// Only when it was: an attach that failed is the answer above.
				if !noPublicIP && bootFIP == nil {
					note := i18n.T("the public IP could not be reserved before the VM was created; it was attached after boot, so the first boot can be slow",
						"публичный IP не удалось зарезервировать до создания ВМ; он подключён после запуска, поэтому первый запуск может быть медленнее")
					if warning != "" {
						note = warning + "; " + note
					}
					res["warning"] = note
				}
				pp.Success(vmReadyText(vmName, firstNonEmptyStr(zoneName, region), publicIP, loginInfo, clock.Since(started)))
				return toJSON(res), false
			}
			vmStatus = provisionStatus(updated.Status)
			wait.State(vmStatus)
			if provision.VMFailed(updated.Status) {
				// Billed with its boot FIP: record both so destroy finds
				// them, and say so (QA H3).
				ip := ""
				if bootFIP != nil {
					ip = bootFIP.IPAddress
				}
				serr := saveState(vm.ID, "error", ip, true)
				pp.Hint(vmLeftNote(vm.ID, vmStatus))
				fipNote := ""
				if fipID != "" {
					fipDisplay := addrLabel(ip, fipID)
					fipNote = i18n.Tf(" Floating IP %s was reserved and may also be billed, but its binding to the VM is unconfirmed; when deleting the VM, evo will re-verify ownership in the cloud before releasing it (otherwise inspect it manually) — ask the person before deleting.",
						" Floating IP %s был зарезервирован и может тарифицироваться, но его привязка к ВМ не подтверждена; при удалении ВМ evo перепроверит принадлежность адреса в облаке перед освобождением (иначе его нужно проверить вручную). Подтвердите удаление у пользователя.", fipDisplay)
				}
				return errAnswer(stderrors.New(provisionFailedMsg(cli, vm.ID, vmStatus, fipNote, notInState(vm.ID, serr))),
					leftFields(map[string]any{"floating_ip_id": fipID})), true
			}
		case <-ctx.Done():
			return interrupted("", true)
		}
	}
}

// safeVMID keeps a UUID bare for display and quotes any non-UUID cloud value.
func safeVMID(vmID string) string {
	if isUUID(vmID) {
		return vmID
	}
	return quoteCloud(vmID)
}

// provisionLostOrInterruptedMsg formats the billed-VM error when create's
// response was lost or waiting was cancelled. A non-UUID cloud ID is quoted
// and never placed into a copyable command.
func provisionLostOrInterruptedMsg(cli bool, vmID, notInState string, lostCreate bool) string {
	if lostCreate {
		if isUUID(vmID) {
			if cli {
				return i18n.Tf(
					"VM %[1]s was found after the create response was lost. It is billed. Check it with evo vm get %[1]s and ask the person whether to delete it (evo vm delete %[1]s).%[2]s",
					"После потери ответа на создание найдена ВМ %[1]s. Она оплачивается. Проверьте её командой evo vm get %[1]s и спросите человека, нужно ли удалить ВМ (evo vm delete %[1]s).%[2]s",
					vmID, notInState,
				)
			}
			return i18n.Tf(
				"VM %[1]s was found after the create response was lost. It is billed. Check it with vm_get and ask the person whether to delete it (destroy vm_id %[1]s).%[2]s",
				"После потери ответа на создание найдена ВМ %[1]s. Она оплачивается. Проверьте её командой evo vm get %[1]s и спросите человека, нужно ли удалить ВМ (evo vm delete %[1]s).%[2]s",
				vmID, notInState,
			)
		}
		if cli {
			return i18n.Tf(
				"VM %[1]s was found after the create response was lost. It is billed. Check the VM list in this project with evo vm list and ask the person whether to delete it.%[2]s",
				"После потери ответа на создание найдена ВМ %[1]s. Она оплачивается. Сверьте список ВМ в текущем проекте командой evo vm list и спросите человека, нужно ли удалить ВМ.%[2]s",
				quoteCloud(vmID), notInState,
			)
		}
		return i18n.Tf(
			"VM %[1]s was found after the create response was lost. It is billed. Check the VM list in this project with vm_list (or evo vm list) and ask the person whether to delete it.%[2]s",
			"После потери ответа на создание найдена ВМ %[1]s. Она оплачивается. Сверьте список ВМ в текущем проекте командой evo vm list и спросите человека, нужно ли удалить ВМ.%[2]s",
			quoteCloud(vmID), notInState,
		)
	}
	if isUUID(vmID) {
		if cli {
			return i18n.Tf(
				"VM %[1]s was created, but VM creation was interrupted. It is billed. Check it with evo vm get %[1]s and ask the person whether to delete it (evo vm delete %[1]s).%[2]s",
				"Создание ВМ %[1]s прервано после отправки запроса. ВМ оплачивается. Проверьте её командой evo vm get %[1]s и спросите человека, нужно ли удалить ВМ (evo vm delete %[1]s).%[2]s",
				vmID, notInState,
			)
		}
		return i18n.Tf(
			"VM %[1]s was created, but provision was interrupted. It is billed. Check it with vm_get and ask the person whether to delete it (destroy vm_id %[1]s).%[2]s",
			"Создание ВМ %[1]s прервано после отправки запроса. ВМ оплачивается. Проверьте её командой evo vm get %[1]s и спросите человека, нужно ли удалить ВМ (evo vm delete %[1]s).%[2]s",
			vmID, notInState,
		)
	}
	if cli {
		return i18n.Tf(
			"VM %[1]s was created, but VM creation was interrupted. It is billed. Check the VM list in this project with evo vm list and ask the person whether to delete it.%[2]s",
			"Создание ВМ %[1]s прервано после отправки запроса. ВМ оплачивается. Сверьте список ВМ в текущем проекте командой evo vm list и спросите человека, нужно ли удалить ВМ.%[2]s",
			quoteCloud(vmID), notInState,
		)
	}
	return i18n.Tf(
		"VM %[1]s was created, but provision was interrupted. It is billed. Check the VM list in this project with vm_list (or evo vm list) and ask the person whether to delete it.%[2]s",
		"Создание ВМ %[1]s прервано после отправки запроса. ВМ оплачивается. Сверьте список ВМ в текущем проекте командой evo vm list и спросите человека, нужно ли удалить ВМ.%[2]s",
		quoteCloud(vmID), notInState,
	)
}

// provisionTimeoutMsg formats the billed-VM timeout error. Commands include
// vmID only when it has UUID form (or single-quoted CLI hint in Russian).
func provisionTimeoutMsg(cli bool, vmID string, pollTimeout time.Duration, saved, notInState string) string {
	if cli {
		if isUUID(vmID) {
			return i18n.Tf(
				"VM %[1]s created but did not become active within %[2]s; it is still being created and is billed%[3]s — check it with evo vm get %[1]s; whether to delete it (evo vm delete %[1]s) — ask the person; to wait longer, set CLOUDRU_TIMEOUT (seconds).%[4]s",
				"ВМ %[1]s не стала активной за %[2]s. Создание продолжается, ВМ оплачивается%[3]s. Проверьте её командой evo vm get %[1]s. Спросите человека, нужно ли удалить ВМ (evo vm delete '%[1]s'). Чтобы ждать дольше, задайте CLOUDRU_TIMEOUT в секундах.%[4]s",
				vmID, pollTimeout, saved, notInState,
			)
		}
		return i18n.Tf(
			"VM %[1]s created but did not become active within %[2]s; it is still being created and is billed%[3]s — find it with evo vm list; whether to delete it — ask the person; to wait longer, set CLOUDRU_TIMEOUT (seconds).%[4]s",
			"ВМ %[1]s не стала активной за %[2]s. Создание продолжается, ВМ оплачивается%[3]s. Найдите её через evo vm list. Спросите человека, нужно ли удалить ВМ. Чтобы ждать дольше, задайте CLOUDRU_TIMEOUT в секундах.%[4]s",
			quoteCloud(vmID), pollTimeout, saved, notInState,
		)
	}
	ru := fmt.Sprintf("ВМ %s не стала активной за %s. Создание продолжается, ВМ оплачивается%s. Проверьте её через evo vm get. Спросите человека, нужно ли %s. Чтобы ждать дольше, задайте CLOUDRU_TIMEOUT в секундах.%s",
		quoteCloud(vmID), pollTimeout, saved, vmDeleteHintRU(vmID), notInState)
	if isUUID(vmID) {
		return i18n.T(
			fmt.Sprintf("VM %[1]s created but did not become active within %[2]s; it is still being created and is billed%[3]s — check it with vm_get; whether to delete it (destroy vm_id %[1]s) — ask the person; to wait longer, set CLOUDRU_TIMEOUT (seconds).%[4]s",
				vmID, pollTimeout, saved, notInState),
			ru,
		)
	}
	return i18n.T(
		fmt.Sprintf("VM %[1]s created but did not become active within %[2]s; it is still being created and is billed%[3]s — find it with vm_list (or evo vm list); whether to delete it (destroy) — ask the person; to wait longer, set CLOUDRU_TIMEOUT (seconds).%[4]s",
			quoteCloud(vmID), pollTimeout, saved, notInState),
		ru,
	)
}

// provisionFailedMsg formats the billed-VM failure error. Commands include
// vmID only when it has UUID form (or single-quoted CLI hint in Russian).
func provisionFailedMsg(cli bool, vmID, vmStatus, fipNote, notInState string) string {
	if cli {
		if isUUID(vmID) {
			return i18n.Tf(
				"VM %[1]s entered state %[2]s and is billed. Check it with evo vm get %[1]s and ask the person whether to delete it (evo vm delete %[1]s).%[3]s%[4]s",
				"ВМ %[1]s перешла в состояние %[2]s и оплачивается. Проверьте её командой evo vm get %[1]s и спросите человека, удалять ли ВМ (evo vm delete %[1]s).%[3]s%[4]s",
				vmID, quoteCloud(vmStatus), fipNote, notInState,
			)
		}
		return i18n.Tf(
			"VM %[1]s entered state %[2]s and is billed. Find it with evo vm list and ask the person whether to delete it.%[3]s%[4]s",
			"ВМ %[1]s перешла в состояние %[2]s и оплачивается. Найдите её через evo vm list и спросите человека, удалять ли ВМ.%[3]s%[4]s",
			quoteCloud(vmID), quoteCloud(vmStatus), fipNote, notInState,
		)
	}
	ru := fmt.Sprintf("ВМ %s перешла в состояние %s и оплачивается. Проверьте её и спросите человека, нужно ли %s.%s%s",
		quoteCloud(vmID), quoteCloud(vmStatus), vmDeleteHintRU(vmID), fipNote, notInState)
	if isUUID(vmID) {
		return i18n.T(
			fmt.Sprintf("VM %[1]s entered state %[2]s and is billed. Check it and ask the person whether to delete it (destroy vm_id %[1]s).%[3]s%[4]s",
				vmID, quoteCloud(vmStatus), fipNote, notInState),
			ru,
		)
	}
	return i18n.T(
		fmt.Sprintf("VM %[1]s entered state %[2]s and is billed. Find it with vm_list (or evo vm list) and ask the person whether to delete it (destroy).%[3]s%[4]s",
			quoteCloud(vmID), quoteCloud(vmStatus), fipNote, notInState),
		ru,
	)
}

// vmDeleteHintRU returns a copyable Russian CLI delete hint when id can be
// passed verbatim in single quotes, or a safe discovery hint otherwise.
func vmDeleteHintRU(id string) string {
	if q, ok := shellQuoteCLI(id); ok {
		return "удалить ВМ (evo vm delete " + q + ")"
	}
	return "удалить ВМ (ID содержит небезопасные для команды символы — найдите ВМ через evo vm list или в консоли Cloud.ru)"
}

// vmLeftNote is the next step for the person at the CLI (Caller.Progress)
// after a create that stopped with its VM in the cloud — Ctrl-C, the wait
// ran out, a failed state: the VM stays, billed, until it is deleted.
// failed is the state of a VM that failed, "" for one still being created.
//
// The commands are copied as they are: the id goes into them only when it
// has the form of an id (isUUID), and the state the cloud sent is quoted
// (quoteCloud), never a part of a command («Риск», conclusion 291-2).
func vmLeftNote(vmID, failed string) string {
	if !isUUID(vmID) {
		return i18n.Tf("VM %s is billed; its id is not of the form of an id, so no command is named with it; find the VM: evo vm list; ask the person before deleting it",
			"ВМ %s оплачивается; её id не той формы, поэтому команда с ним не названа; найти ВМ: evo vm list; удалять ли её — спросите человека", quoteCloud(vmID))
	}
	if failed != "" {
		return i18n.Tf("VM %[1]s is in state %[2]s and is billed; check it: evo vm get %[1]s; whether to delete it (evo vm delete %[1]s) — ask the person",
			"ВМ %[1]s в состоянии %[2]s и оплачивается; проверить: evo vm get %[1]s; удалять ли её (evo vm delete %[1]s) — спросите человека", vmID, quoteCloud(failed))
	}
	return i18n.Tf("VM %[1]s is still being created and is billed; check it: evo vm get %[1]s; whether to delete it (evo vm delete %[1]s) — ask the person",
		"ВМ %[1]s продолжает создаваться и оплачивается; проверить: evo vm get %[1]s; удалять ли её (evo vm delete %[1]s) — спросите человека", vmID)
}

// vmReadyText is the last line of evo vm create: the VM, its zone, its
// address, how long it took and how to log in (ssh, the answer's command).
func vmReadyText(name, zone, ip, ssh string, took time.Duration) string {
	if ip == "" {
		return i18n.Tf("VM %s is ready: zone %s, no public IP, %s.", "ВМ %s готова: зона %s, без внешнего IP, %s.",
			name, zone, engine.ElapsedText(took))
	}
	return i18n.Tf("VM %s is ready: zone %s, IP %s, %s. SSH: %s", "ВМ %s готова: зона %s, IP %s, %s. SSH: %s",
		name, zone, ip, engine.ElapsedText(took), ssh)
}

// engineStep adds to fields the way on that an engine's refusal names in
// its details, in the answer as in the CLI's: deploy for a deployment that
// deploy has not finished (D76), vm_start for one whose VM is stopped
// («Риск», conclusion 132, У2), vm_get for one whose VM was on its way up
// (FB19I-5). Other errors keep their details to the CLI.
func engineStep(err error, fields map[string]any) map[string]any {
	var unfinished *engine.DeployUnfinishedError
	var stopped *engine.VMStoppedError
	var transit *engine.VMInTransitError
	if !stderrors.As(err, &unfinished) && !stderrors.As(err, &stopped) && !stderrors.As(err, &transit) {
		return fields
	}
	var ce *clierrors.CLIError
	if stderrors.As(err, &ce) {
		if fields == nil {
			fields = map[string]any{}
		}
		maps.Copy(fields, ce.Details)
	}
	return fields
}

// Select the admitted records before choosing a VM or creating its cloud client.
func (s *Registry) deploymentReader() (*engine.Engine, error) {
	if !s.projectBound {
		return s.newEngine(nil)
	}
	dir, ok := s.stateDir()
	if !ok {
		return nil, errNoStateDir()
	}
	sf, err := state.Read(state.DefaultPath(dir))
	if err != nil {
		return nil, state.UnavailableError(err)
	}
	view := sf.ProjectView(s.admitStoredProject)
	eng := &engine.Engine{StateDir: dir}
	if active := view.PrimaryDeployment(); active != nil {
		eng, err = s.engineForRecord(active.ProjectID)
		if err != nil {
			return nil, err
		}
	}
	scoped := *eng
	scoped.DeploymentView = view
	return &scoped, nil
}

// handleStatus is the answer of 'evo status --json', which it prints: the
// local record, what the cloud said about its VM and, when the cloud
// answered, the names of the VM, its zone and its flavor (spec REQ-4: the
// command adds nothing of its own).
func (s *Registry) handleStatus(ctx context.Context, args map[string]any) (string, bool) {
	eng, err := s.deploymentReader()
	if err != nil {
		return failed(ctx, err, nil), true
	}
	var buf bytes.Buffer
	eng.Printer = output.NewWithWriter(&buf, output.ModeJSON, false)
	if err := eng.Status(ctx, engine.StatusOptions{NoRefresh: !boolArg(args, "refresh", true)}); err != nil {
		if ce, ok := stderrors.AsType[*clierrors.CLIError](err); ok && provision.IsVMIDMismatch(err) {
			return failed(ctx, err, ce.Details), true
		}
		return failed(ctx, err, nil), true
	}
	return strings.TrimSuffix(buf.String(), "\n"), false
}

func (s *Registry) handleList(ctx context.Context, args map[string]any) (string, bool) {
	eng, err := s.deploymentReader()
	if err != nil {
		return errResult(err), true
	}
	sf, err := eng.ReadDeploymentView()
	if err != nil {
		return errResult(err), true
	}
	if s.projectBound {
		for i := range sf.Deployments {
			sf.Deployments[i].ComposePath = ""
		}
	}
	return toJSON(map[string]any{"deployments": sf.Deployments}), false
}

func (s *Registry) handleLogs(ctx context.Context, args map[string]any) (string, bool) {
	eng, err := s.deploymentReader()
	if err != nil {
		return failed(ctx, err, nil), true
	}
	var buf bytes.Buffer
	eng.Printer = bufferPrinter(&buf)

	opts := engine.LogsOptions{
		Service: stringArg(args, "service"),
		Tail:    intArg(args, "tail", 100),
		Follow:  false,
	}
	// evo logs: the log goes to the terminal as it comes, and -f follows
	// it (CLI only: MCP has no stream).
	if c := callerOf(ctx); c != nil && c.Printer != nil {
		eng.Printer = c.Printer
		opts.Follow = c.Follow
	}
	if callerOf(ctx) == nil && s.callBudget > 0 {
		opts.Until = time.Now().Add(s.callBudget)
	}
	if err := eng.Logs(ctx, opts); err != nil {
		var going *engine.InProgress
		if callerOf(ctx) == nil && stderrors.As(err, &going) {
			nextArgs := map[string]any{"tail": opts.Tail}
			if opts.Service != "" {
				nextArgs["service"] = opts.Service
			}
			return toJSON(map[string]any{
				"status":    "waiting",
				"note":      i18n.T("floating IP verification is still in progress within this call's time budget; call logs again to retry.", "проверка floating IP ещё не завершилась в пределах бюджета вызова; повторите вызов logs."),
				"next":      i18n.T("Call logs again to retry once the floating IP binding settles.", "Повторите вызов logs после подтверждения привязки floating IP."),
				"next_tool": "logs",
				"next_args": nextArgs,
			}), false
		}
		fields := logField(buf.String())
		return failed(ctx, err, engineStep(err, fields)), true
	}
	return buf.String(), false
}

func (s *Registry) handleDestroy(ctx context.Context, args map[string]any) (string, bool) {
	// Targeted delete: a specific VM by id or name (e.g. an orphan). Both,
	// or one of only spaces, is USAGE before the cloud: vm_id was taken
	// and the name dropped without a word, as vm_get did (break r4, R4-11).
	ref, key, err := oneOfArgs(args, vmRefNotBoth(), "vm_id", "name")
	if err != nil {
		return errResult(err), true
	}
	if key != "" {
		vmID, name := ref, ""
		if key == "name" {
			vmID, name = "", ref
		}
		return s.gated("destroy", func(ctx context.Context, args map[string]any) (*Plan, error) {
			return s.planDestroyTargeted(ctx, args, vmID, name)
		})(ctx, args)
	}

	if s.projectBound {
		ctx = engine.WithBoundDestroy(ctx)
	}
	// Default: delete the current local deployment. Destructive and previously
	// ungated — now requires the same explicit confirmation as targeted deletes.
	// Nothing to destroy is the answer 'evo destroy' gives, status none and
	// no question (W5): there is nothing to consent to.
	if !s.projectBound && liveCaller(ctx) == nil {
		if eng, err := s.engineFor(ctx, nil); err == nil && eng != nil {
			if none, ok := eng.NothingToDestroy(); ok {
				return toJSON(none), false
			}
		}
	}
	return s.engineGated(ctx, "destroy", args,
		func(ctx context.Context, c *Caller) (string, bool) { return s.destroyLive(ctx, c) },
		func() (string, bool) {
			// What 'evo destroy' lists before it asks (spec REQ-4): the VM by
			// name, its floating IP, the port rules and the record.
			if eng, err := s.engineFor(ctx, nil); err == nil && eng != nil {
				eng.SetMCP(callerOf(ctx) == nil)
				p, ok, err := eng.DestroyPreview(ctx)
				if err != nil {
					return errResult(err), true
				}
				if ok {
					return destroyAnswer(p, s.deploymentProject(ctx)), true
				}
			}
			return destroyAnswer(confirm.Preview{}, s.deploymentProject(ctx)), true
		},
		func() (string, bool) {
			eng, err := s.engineFor(ctx, nil)
			if err != nil {
				return errResult(err), true
			}
			eng.SetMCP(callerOf(ctx) == nil)
			// Confirmed with no terminal (MCP, 'evo tools call destroy
			// --yes'): the call names its target. confirmed alone deleted
			// whatever the server's folder recorded, which the caller may
			// never have seen (P2, Grok G2-3 on 1.6.0).
			var vmID string
			if s.projectBound {
				vmID, err = eng.BoundDestroyTarget(ctx)
				if err != nil {
					return errResult(err), true
				}
			} else {
				vmID = recordedTarget(eng.StateDir)
			}
			if vmID != "" {
				return errResult(clierrors.New(clierrors.CodeUsage,
					i18n.T("destroy without vm_id or name deletes nothing when confirmed without a terminal: name the target from the preview",
						"destroy без vm_id или name с подтверждением без терминала ничего не удаляет: назовите цель из превью"),
					destroyRetry(ctx, vmID, nil, false))), true
			}
			var buf bytes.Buffer
			eng.Printer = bufferPrinter(&buf)

			var result engine.DestroyResult
			if err := eng.Destroy(ctx, engine.DestroyOptions{Force: true, PendingRulesOnly: true, Result: &result}); err != nil {
				var activeErr *engine.UntargetedDestroyActiveError
				if stderrors.As(err, &activeErr) {
					return errResult(clierrors.New(clierrors.CodeUsage,
						i18n.T("destroy without vm_id or name deletes nothing when confirmed without a terminal: name the target from the preview",
							"destroy без vm_id или name с подтверждением без терминала ничего не удаляет: назовите цель из превью"),
						destroyRetry(ctx, activeErr.VMID, nil, false))), true
				}
				fields := destroyErrorFields(err, result)
				if buf.Len() != 0 {
					fields["log"] = buf.String()
				}
				return errAnswer(err, fields), true
			}
			out := destroyResultFields(result)
			out["log"] = buf.String()
			if result.VMName != "" && !result.VMAlreadyDeleted && !result.RulesOnly {
				noteDeletedTarget(ctx, result.ProjectID, []string{result.VMName}, "")
			}
			if result.CleanupPending {
				if pending, _ := eng.PendingFloatingIPReceipts(""); len(pending) > 0 {
					out["hint"] = receiptHint(ctx)
				}
			}
			if result.RuleCleanupPending {
				appendCleanupHint(out, result.SecurityGroupRules.CleanupHint(destroyRetry(ctx, result.VMID, nil, s.projectBound), result.OtherCleanupPending))
			}
			return toJSON(out), false
		})
}

// recordedTarget is the VM of the one deployment the folder dir records,
// the target destroy without vm_id or name would delete; empty when there
// is none (only port rules an earlier destroy left) or several (the engine
// refuses those itself).
func recordedTarget(dir string) string {
	sf, err := state.Read(state.DefaultPath(dir))
	if err != nil || len(sf.ActiveDeployments()) != 1 {
		return ""
	}
	return sf.ActiveDeployment().VMID
}

// destroyAnswer is the answer of destroy without confirmed=true for the
// current deployment: what it deletes and keeps, as the preview p of
// 'evo destroy' lists it (its details: the project and where it comes
// from, and the resources — the VM, its floating IP, the port rules, the
// record); a zero p when there is nothing to list.
func destroyAnswer(p confirm.Preview, project string) string {
	answer := map[string]any{
		"status": "confirmation_required",
		"message": i18n.T("destroy permanently deletes the current deployment VM and all its data (irreversible).",
			"destroy безвозвратно удаляет ВМ текущего развёртывания и все её данные."),
		"project_id": project,
	}
	details, _ := p.Details.(map[string]any)
	if _, vm := details["project_id"]; details != nil && !vm {
		// Only the rules an earlier destroy left: no VM.
		answer["message"] = i18n.T("destroy deletes the security group rules an earlier destroy left.",
			"destroy удаляет правила группы безопасности, оставшиеся от прошлого destroy.")
	}
	for k, v := range details {
		answer[k] = v
	}
	return toJSON(answer)
}

// destroyLive is 'evo destroy': the engine shows its steps and asks at its
// gate, with destroyAnswer as the preview (Caller).
func (s *Registry) destroyLive(ctx context.Context, c *Caller) (string, bool) {
	if err := s.checkDestroyIntentsDir(ctx); err != nil {
		return failed(ctx, err, map[string]any{stateReadErrorField: true}), true
	}
	eng, err := s.engineFor(ctx, nil)
	if err != nil {
		return failed(ctx, err, nil), true
	}
	eng.Printer = c.Printer
	var result engine.DestroyResult
	err = eng.Destroy(ctx, engine.DestroyOptions{
		Result: &result,
		DryRun: c.DryRun,
		Force:  c.Yes,
		Gate: func(ctx context.Context, p confirm.Preview) (bool, error) {
			return c.ask(ctx, destroyAnswer(p, s.deploymentProject(ctx)), &p)
		},
		HasPriorRetainedFIP: func(projectID, vmID, vmName string) engine.PriorRetainedFIP {
			return s.hasRetainedFIPDestroyIntent(ctx, projectID, vmID, vmName, eng)
		},
		BeforeDeleteVM: func(ctx context.Context, retained engine.PriorRetainedFIP) error {
			if retained.Retained {
				return s.persistRetainedFloatingIP(ctx, retained)
			}
			return nil
		},
	})
	if err != nil {
		return failed(ctx, err, destroyErrorFields(err, result)), true
	}
	out := destroyResultFields(result)
	if result.VMName != "" && !result.VMAlreadyDeleted && !result.RulesOnly {
		noteDeletedTarget(ctx, result.ProjectID, []string{result.VMName}, "")
	}
	if result.RuleCleanupPending {
		appendCleanupHint(out, result.SecurityGroupRules.CleanupHint(sgrules.RuleRetryHint(), result.OtherCleanupPending))
	}
	return toJSON(out), false
}

func destroyResultFields(result engine.DestroyResult) map[string]any {
	out := map[string]any{"status": "ok", "deleted_vm": result.VMID, "cleanup_pending": result.CleanupPending}
	if result.CleanupPending {
		out["status"] = result.Status
		if result.VMAlreadyDeleted {
			out[vmAlreadyDeletedField] = true
		}
	} else if result.VMAlreadyDeleted {
		out["status"] = "already_deleted"
	}
	if result.RulesOnly {
		out[rulesOnlyDestroyField] = true
	}
	if !result.SecurityGroupRules.Empty() {
		out["security_group_rules"] = result.SecurityGroupRules
	}
	if result.CleanupPending && result.VMID != "" {
		out["vm_id"] = result.VMID
	}
	if len(result.UnconfirmedFloatingIPIDs) > 0 {
		out["lost_floating_ip_ids_unconfirmed"] = result.UnconfirmedFloatingIPIDs
	}
	if result.FloatingIPRetained {
		out[floatingIPRetainedField] = true
		if len(result.RetainedFloatingIPIDs) > 0 {
			out[retainedFloatingIPIDsField] = result.RetainedFloatingIPIDs
		}
		if result.RetainedFloatingIPUnknown {
			out[retainedFloatingIPUnknownField] = true
		}
	}
	if result.RetainedFloatingIPUnknownCleared {
		out[unknownRetainedFIPClearedField] = true
	}
	if len(result.ReleasedFloatingIPIDs) > 0 {
		out[releasedFloatingIPIDsField] = result.ReleasedFloatingIPIDs
	}
	if result.RetainedFIPOnlyCleanup {
		out[retainedFIPOnlyCleanupField] = true
	}
	return out
}

// Populate errors from the operation under the state lock, after consent.
func destroyErrorFields(err error, result engine.DestroyResult) map[string]any {
	fields := map[string]any{}
	if len(result.SecurityGroupRules.Failed) > 0 {
		fields["security_group_rules"] = result.SecurityGroupRules
	}
	if result.VMID != "" {
		fields["vm_id"] = result.VMID
	}
	if result.CleanupPending {
		fields["cleanup_pending"] = true
	}
	if result.FloatingIPID != "" {
		fields["floating_ip_id"] = result.FloatingIPID
	}
	if result.FloatingIPRetained {
		fields[floatingIPRetainedField] = true
		if len(result.RetainedFloatingIPIDs) > 0 {
			fields[retainedFloatingIPIDsField] = result.RetainedFloatingIPIDs
		}
		if result.RetainedFloatingIPUnknown {
			fields[retainedFloatingIPUnknownField] = true
		}
	}
	if len(result.UnconfirmedFloatingIPIDs) > 0 {
		fields["lost_floating_ip_ids_unconfirmed"] = result.UnconfirmedFloatingIPIDs
	}
	if stderrors.Is(err, engine.ErrDeletionUnconfirmed) {
		fields["status"] = "partial"
	}
	if stderrors.Is(err, engine.ErrVMListUnconfirmed) {
		fields[stateReadErrorField] = true
	}
	return fields
}

func receiptHint(ctx context.Context) string {
	if callerOf(ctx) != nil {
		return engine.FloatingIPReceiptHint()
	}
	return i18n.T("Ask the person to run 'evo cleanup receipts' in a terminal on the MCP host in the same state directory and project. Only the person can verify independent evidence and use 'evo cleanup resolve'.",
		"Попросите человека выполнить 'evo cleanup receipts' в терминале на машине MCP, в том же каталоге состояния и проекте. Человек сверяет независимое свидетельство и при подтверждении закрывает квитанцию через 'evo cleanup resolve'.")
}

func (s *Registry) checkVMHint(ctx context.Context, vmID string) string {
	if callerOf(ctx) != nil {
		return i18n.Tf("Check the VM with evo vm get %s.", "Проверьте ВМ командой evo vm get %s.", shellQuoteMCP(vmID))
	}
	if s.served != nil && !s.served("vm_get") {
		return i18n.Tf("Ask the person to review the VM in a destroy preview with vm_id=%q.", "Спросите человека, соответствует ли ВМ в предпросмотре destroy с vm_id=%q выбранной цели.", vmID)
	}
	return i18n.Tf("Check vm_get with vm_id %q.", "Проверьте ВМ инструментом vm_get с vm_id %q.", vmID)
}

// Preserve an explicit keep or release across the next preview. Authorizing
// release explicitly differs from the default for an address evo did not make.
func destroyRetry(ctx context.Context, vmID string, args map[string]any, boundGone bool) string {
	if vmID == "" {
		return i18n.T("Preview destroy again in the same state directory and ask the person before continuing.", "Повторите предпросмотр destroy в том же каталоге состояния и запросите согласие человека.")
	}
	if boundGone || callerOf(ctx) != nil {
		cmd := "evo vm delete " + shellQuoteMCP(vmID)
		if release, ok := args["release_ip"].(bool); ok {
			cmd += fmt.Sprintf(" --release-ip=%t", release)
		}
		if boundGone && callerOf(ctx) == nil {
			return i18n.Tf("The VM is gone from this server's allowed project list. Ask the person to review the preview in a terminal on the MCP host, in the same state directory and project, using %s.",
				"ВМ больше нет в списке разрешённого проекта. Попросите человека открыть терминал на машине MCP в том же каталоге состояния и проекте и посмотреть предпросмотр командой %s.", cmd)
		}
		return i18n.Tf("Review the preview again in the same directory using %s.", "Повторите предпросмотр в том же каталоге командой %s.", cmd)
	}
	target := "vm_id=" + quoteCloud(vmID)
	if release, ok := args["release_ip"].(bool); ok {
		target += fmt.Sprintf(", release_ip=%t", release)
	}
	return i18n.Tf("Call destroy with %s again for a new preview. Get the person's approval before confirming it.", "Вызовите инструмент destroy с %s для нового предпросмотра. Запросите согласие человека перед подтверждением.", target)
}

// logField is the "log" of an error answer: none when nothing was logged —
// an empty "log": "" only looked like a lost log (release audit, A-032).
func logField(log string) map[string]any {
	if log == "" {
		return map[string]any{}
	}
	return map[string]any{"log": log}
}

type stackDestroyCleanupKey struct{}

type stackDestroyCleanup struct {
	prior        engine.PriorRetainedFIP
	final        engine.PriorRetainedFIP
	hasFinal     bool
	persistPrior func(engine.PriorRetainedFIP) error
}

func withStackDestroyCleanup(ctx context.Context, prior engine.PriorRetainedFIP, persistPrior func(engine.PriorRetainedFIP) error) (context.Context, *stackDestroyCleanup) {
	st := &stackDestroyCleanup{prior: prior, persistPrior: persistPrior}
	return context.WithValue(ctx, stackDestroyCleanupKey{}, st), st
}

func stackDestroyCleanupOf(ctx context.Context) *stackDestroyCleanup {
	st, _ := ctx.Value(stackDestroyCleanupKey{}).(*stackDestroyCleanup)
	return st
}

// planDestroyTargeted plans the delete of a specific VM by id or name
// (D35), optionally releasing its floating IP and removing it from local
// state. The VM is looked up before the gate: the preview names the
// target, the floating IP and the port rules that go with it; a VM that is
// not there is already deleted (D26), and a name several VMs share is
// USAGE with the candidates, both without a question (release audit, R-03,
// R-04, A-004).
func (s *Registry) planDestroyTargeted(ctx context.Context, args map[string]any, vmID, name string) (*Plan, error) {
	if err := s.checkDestroyIntentsDir(ctx); err != nil {
		return answered(errAnswer(err, map[string]any{stateReadErrorField: true}), true), nil
	}
	eng, err := s.engineFor(ctx, nil)
	if err != nil {
		return nil, err
	}
	if eng == nil {
		return nil, fmt.Errorf("%s", i18n.T("engine unavailable", "движок недоступен"))
	}
	projectID := eng.Config.ProjectID
	if projectID == "" {
		return nil, clierrors.New(clierrors.CodeConfigInvalid,
			i18n.T("no project is set, so the VM to delete cannot be looked up; nothing was deleted",
				"не задан проект: удаляемую ВМ не найти, ничего не удалено"),
			i18n.T("Set the project: 'evo project use <id>', CLOUDRU_PROJECT_ID or project_id in .evo.yaml (the projects: list_projects).",
				"Задайте проект: 'evo project use <id>', CLOUDRU_PROJECT_ID или project_id в .evo.yaml (проекты — list_projects)."))
	}
	tok, err := eng.Auth.Token(ctx)
	if err != nil {
		return answered(errAnswer(err, map[string]any{stateReadErrorField: true}), true), nil
	}
	eng.Cloud.SetToken(tok.Value)
	vms, err := eng.Cloud.ListVMsInProject(pager.InventoryRead(ctx), projectID)
	if err != nil {
		return answered(errAnswer(err, map[string]any{stateReadErrorField: true}), true), nil
	}
	// vm_id wins; a name is taken only when one VM has it. Of several
	// VMs with the name, the first the list gave used to be deleted (R-03).
	var target *provision.VM
	var matchedTargets []*provision.VM
	var byName []*provision.VM
	idScan := newListIDScan(vmID, len(vms))
	for _, v := range vms {
		if v == nil {
			idScan.markInvalid()
			continue
		}
		if !v.MatchesProject(projectID) {
			continue
		}
		if vmID != "" {
			if idScan.observe(v.ID, true) {
				matchedTargets = append(matchedTargets, v)
				continue
			}
		}
		if name != "" && v.Name == name {
			byName = append(byName, v)
		}
	}
	if len(matchedTargets) > 1 {
		return answered(errAnswer(clierrors.New(clierrors.CodeAPIError,
			i18n.Tf("ambiguous VM list: %d VMs match ID %s; nothing was deleted", "неоднозначный список ВМ: %d ВМ совпадают с ID %s; ничего не удалено", len(matchedTargets), quoteCloud(vmID)),
			i18n.T("List the project's VMs with vm_list and try again.", "Проверьте список ВМ проекта через vm_list и повторите попытку.")),
			map[string]any{stateReadErrorField: true}), true), nil
	}
	if len(matchedTargets) == 1 {
		target = matchedTargets[0]
	}
	if target == nil && len(byName) > 1 {
		cands := make([]map[string]any, 0, len(byName))
		ids := make([]string, 0, len(byName))
		for _, v := range byName {
			cands = append(cands, map[string]any{"id": v.ID, "zone": vmZone(v), "status": v.Status})
			zone := "unknown"
			if z := vmZone(v); z != "" {
				zone = quoteCloud(z)
			}
			ids = append(ids, fmt.Sprintf("%s (zone %s)", quoteCloud(v.ID), zone))
		}
		return answered(errAnswer(clierrors.New(clierrors.CodeUsage,
			i18n.Tf("%d VMs in this project are named %s: %s; nothing was deleted", "в проекте %d ВМ с именем %s: %s; ничего не удалено", len(byName), quoteCloud(name), strings.Join(ids, ", ")),
			i18n.T("Pass the VM to delete by vm_id (evo vm delete <vm_id>).", "Укажите удаляемую ВМ по vm_id (evo vm delete <vm_id>).")),
			map[string]any{"candidates": cands}), true), nil
	}
	if target == nil && len(byName) == 1 {
		target = byName[0]
	}
	// A complete local receipt can otherwise make the first VM read happen
	// after DELETE. Check the listed target before offering or using consent.
	// A 404 alone does not override the project list or prove deletion.
	alreadyGone := target != nil && statusGone(target.Status)
	stopping := target != nil && strings.EqualFold(target.Status, "stopping")
	if target != nil && !strings.EqualFold(target.Status, "deleting") {
		card, err := vmForChange(ctx, eng, target.ID)
		if err == nil {
			if err := engine.CheckVMDelete(card); err != nil {
				return nil, err
			}
			stopping = stopping || strings.EqualFold(card.Status, "stopping")
		}
		if err == nil && alreadyGone && (!statusGone(card.Status) || !card.MatchesProject(projectID)) {
			return nil, clierrors.New(clierrors.CodeAPIError,
				i18n.T("The VM card does not confirm the deleted state in the project list.", "Карточка ВМ не подтверждает удаление, указанное в списке проекта."),
				i18n.T("Check the VM again before cleanup.", "Перед уборкой ещё раз проверьте состояние ВМ."))
		}
		if err != nil {
			if reason := clierrors.Reason(err); reason != clierrors.CodeVMNotFound && reason != clierrors.CodeNotFound {
				return nil, err
			}
		}
	}
	statePath := state.DefaultPath(eng.StateDir)
	matchesProject := func(recorded string) bool {
		// A stack delegates cleanup against its saved project binding. A
		// different spelling still requires a separate absence check there.
		if stackDestroyCleanupOf(ctx) != nil {
			return recorded == projectID
		}
		return projectscope.SameExactID(recorded, projectID)
	}
	// A VM another key recorded: its 404 is no proof it is gone, and the
	// refusal comes before the question. A record of another project is
	// checked below, where the refusal names the project.
	if vmID != "" && (target != nil || !s.projectBound) {
		if recorded, rec := recordedVM(statePath, vmID); recorded && (rec.ProjectID == "" || matchesProject(rec.ProjectID)) {
			if err := eng.VisibleToThisKey(ctx, rec); err != nil {
				if s.projectBound && clierrors.Reason(err) != clierrors.CodeAPIError {
					return nil, boundDeleteNotFound("destroy", firstNonEmptyStr(vmID, name))
				}
				return nil, err
			}
		}
	}
	// alreadyGone: the VM was deleted outside evo (console, another tool)
	// but this directory still records it. The cloud confirms it is gone
	// (404), so the record, its FIP and port rules are cleaned up as after
	// a delete; "no VM matching" left the record for status to show forever.
	// When the target VM is absent from the project list, require both a
	// complete list envelope (enforced above via InventoryRead) and valid
	// unique row IDs before treating the target as absent.
	if target == nil && !s.projectBound {
		if vmID != "" && !idScan.canConfirmAbsence() {
			return answered(errAnswer(clierrors.New(clierrors.CodeAPIError,
				i18n.T("The project's VM list is incomplete or contains invalid VM IDs; nothing was deleted.",
					"Список ВМ проекта неполон или содержит некорректные ID ВМ; ничего не удалено."),
				i18n.T("List the project's VMs with vm_list and try again.",
					"Проверьте список ВМ проекта через vm_list и повторите попытку.")),
				map[string]any{stateReadErrorField: true}), true), nil
		}
		recorded, rec := false, state.DeploymentRecord{}
		if vmID != "" {
			recorded, rec = recordedVM(statePath, vmID)
		}
		recProject := rec.ProjectID
		// A record of another project: GET /vms/{id} carries no project, so
		// its 404 does not prove the VM is gone (ревью Fable на #81).
		if recorded && recProject != "" && !matchesProject(recProject) {
			return nil, clierrors.New(clierrors.CodeConfigInvalid,
				i18n.Tf("VM %s is recorded for another project than the active one; nothing was deleted and its record is kept", "ВМ %s записана для другого проекта, не для активного; ничего не удалено, запись сохранена", vmID),
				i18n.T("Switch to the record's project ('evo project use <id>' or CLOUDRU_PROJECT_ID) and call destroy again.", "Переключитесь на проект записи ('evo project use <id>' или CLOUDRU_PROJECT_ID) и повторите destroy."))
		}
		if recorded {
			_, gerr := eng.CheckedVM(ctx, vmID)
			var ce *clierrors.CLIError
			switch {
			case stderrors.As(gerr, &ce) && (ce.Code == clierrors.CodeVMNotFound || ce.Code == clierrors.CodeNotFound):
				sf, err := state.Read(statePath)
				if err != nil {
					return answered(errAnswer(err, map[string]any{stateReadErrorField: true}), true), nil
				}
				if !matchesProject(engine.RecordedCleanupProject(sf, &rec)) {
					return nil, clierrors.New(clierrors.CodeConfigInvalid,
						i18n.T("The VM is not visible and its project cannot be verified from the saved record.", "ВМ не видна, и по сохранённой записи нельзя проверить её проект."),
						i18n.T("Ask the person to check the original project and profile. The cleanup receipt is kept.", "Попросите пользователя сверить исходные проект и профиль. Квитанция уборки сохранена."))
				}
				target, alreadyGone = &provision.VM{ID: vmID}, true
			case gerr != nil:
				// Not "no VM matching": the cloud did not say the VM is gone.
				retry := destroyRetry(ctx, vmID, args, false)
				reason, _, _ := errReason(gerr, nil)
				return answered(errAnswer(clierrors.Wrap(reason,
					i18n.Tf(
						"VM %s is not in this project's VM list, and asking for it by ID failed (%v); nothing was deleted and its local record is kept",
						"ВМ %s нет в списке ВМ этого проекта, а запрос по ID завершился ошибкой (%v); ничего не удалено, локальная запись сохранена",
						vmID, gerr),
					retry, gerr), map[string]any{stateReadErrorField: true}), true), nil
			default:
				// Contradictory read: GET returned a live VM even though the project list omitted it.
				return answered(errAnswer(clierrors.New(clierrors.CodeAPIError,
					i18n.Tf("VM %s is not in this project's VM list, but reading it by ID still returned a live VM; nothing was deleted and its local record is kept",
						"ВМ %s нет в списке ВМ проекта, но чтение по ID всё ещё возвращает активную ВМ; ничего не удалено, локальная запись сохранена", vmID),
					i18n.T("Wait a moment and repeat destroy once the cloud state converges.",
						"Подождите немного и повторите destroy, когда состояние облака стабилизируется.")),
					map[string]any{stateReadErrorField: true}), true), nil
			}
		}
		if target == nil && vmID != "" {
			// The VM is gone, and rules labelled for it may be left (P6):
			// opened for it from another folder. Its delete closes them,
			// or says they could not be checked.
			sf, err := state.Read(statePath)
			if err != nil {
				return answered(errAnswer(err, map[string]any{stateReadErrorField: true}), true), nil
			}
			if found, ferr := eng.LabeledRules(ctx, sf, projectID, vmID, "", ""); len(found) > 0 || ferr != nil {
				target, alreadyGone = &provision.VM{ID: vmID}, true
			}
		}
		if target == nil && vmID != "" {
			// An earlier delete recorded a retained floating IP for this VM:
			// keep surfacing it on subsequent previews and retries until
			// verified released, even after local deployment state is retired.
			if sc := stackDestroyCleanupOf(ctx); sc != nil && sc.prior.Retained {
				target, alreadyGone = &provision.VM{ID: vmID, Name: name}, true
			} else if prior := s.hasRetainedFIPDestroyIntent(ctx, projectID, vmID, name, eng); prior.Retained {
				target, alreadyGone = &provision.VM{ID: vmID, Name: name}, true
			}
		}
	}
	// Under --allow-project, unknown or foreign IDs always answer NOT_FOUND (H9).
	// When this server already has its own open delete receipt AND a verified
	// local deployment record for vmID in the allowed project, and the complete
	// project VM list plus GET 404 confirm the VM is now gone, continue deferred
	// cleanup of the allowed project's own recorded resources (e.g. evo FIP A
	// and state.json) instead of closing history while leaving FIP A unreleased.
	boundCleanupPending := false
	if target == nil && s.projectBound && vmID != "" && idScan.canConfirmAbsence() {
		if sc := stackDestroyCleanupOf(ctx); sc != nil && sc.prior.Retained {
			target, alreadyGone = &provision.VM{ID: vmID, Name: name}, true
		} else if s.hasOpenDeleteForTarget(ctx, projectID, vmID, "", eng) {
			unlockBound, lockErr := state.Lock(statePath)
			if lockErr != nil {
				return answered(errAnswer(boundDeleteNotFound("destroy", firstNonEmptyStr(vmID, name)), map[string]any{stateReadErrorField: true}), true), nil
			}
			sfBound, sfErr := state.Read(statePath)
			unlockBound()
			if sfErr != nil {
				return answered(errAnswer(boundDeleteNotFound("destroy", firstNonEmptyStr(vmID, name)), map[string]any{stateReadErrorField: true}), true), nil
			}
			var rec state.DeploymentRecord
			recorded := false
			for _, d := range sfBound.Deployments {
				if sameResourceID(d.VMID, vmID) {
					recorded, rec = true, d
					break
				}
			}
			if stateHasUnresolvedDestroyAddressReceipts(sfBound, projectID, vmID, eng) {
				boundCleanupPending = true
			} else if recorded {
				if projectscope.Canonical(engine.RecordedCleanupProject(sfBound, &rec)) != projectscope.Canonical(projectID) ||
					eng.CheckDestroyReceipt(sfBound, &rec, projectID) != nil {
					return answered(errAnswer(boundDeleteNotFound("destroy", firstNonEmptyStr(vmID, name)), map[string]any{stateReadErrorField: true}), true), nil
				}
				if err := eng.VisibleToThisKey(ctx, rec); err != nil {
					if clierrors.Reason(err) == clierrors.CodeAPIError {
						return nil, err
					}
					return answered(errAnswer(boundDeleteNotFound("destroy", firstNonEmptyStr(vmID, name)), map[string]any{stateReadErrorField: true}), true), nil
				}
				vmCard, gerr := eng.CheckedVM(ctx, vmID)
				var ce *clierrors.CLIError
				switch {
				case stderrors.As(gerr, &ce) && (ce.Code == clierrors.CodeVMNotFound || ce.Code == clierrors.CodeNotFound):
					target, alreadyGone = &provision.VM{ID: vmID, Name: rec.VMName}, true
				case gerr != nil:
					return answered(errAnswer(gerr, map[string]any{stateReadErrorField: true}), true), nil
				case vmCard != nil && !vmCard.MatchesProject(projectID):
					// Do not disclose that a VM ID exists in another project
					// under --allow-project, and do not mark the Held receipt
					// as absence-confirmed.
					return answered(errAnswer(boundDeleteNotFound("destroy", firstNonEmptyStr(vmID, name)), map[string]any{stateReadErrorField: true}), true), nil
				default:
					return answered(errAnswer(clierrors.New(clierrors.CodeAPIError,
						i18n.Tf("VM %s is not in this project's VM list, but reading it by ID still returned a live VM; nothing was deleted and its local record is kept",
							"ВМ %s нет в списке ВМ проекта, но чтение по ID всё ещё возвращает активную ВМ; ничего не удалено, локальная запись сохранена", vmID),
						i18n.T("Wait a moment and repeat destroy once the cloud state converges.",
							"Подождите немного и повторите destroy, когда состояние облака стабилизируется.")),
						map[string]any{stateReadErrorField: true}), true), nil
				}
			}
		}
	}
	// A pending Engine.Deploy attempt whose VM deletion was checkpointed
	// before DELETE can finish closing its receipt and held FIP even after the
	// VM disappears from the cloud in a new process. Under --allow-project
	// (H9 / whyListed), never bypass the project VM list with a direct GET by UUID.
	if target == nil && vmID != "" && !s.projectBound {
		if sf, err := state.Read(statePath); err == nil {
			if a, ok := sf.PendingEngineDeployAttemptByDestroyVM(vmID); ok {
				if a.ProjectID != "" && a.ProjectID != projectID {
					return nil, clierrors.New(clierrors.CodeConfigInvalid,
						i18n.Tf("VM %q is recorded for another project than the active one; nothing was deleted and its record is kept", "ВМ %q записана для другого проекта, не для активного; ничего не удалено, запись сохранена", vmID),
						i18n.T("Switch to the record's project ('evo project use <id>' or CLOUDRU_PROJECT_ID) and call destroy again.", "Переключитесь на проект записи ('evo project use <id>' или CLOUDRU_PROJECT_ID) и повторите destroy."))
				}
				if err := eng.CheckDeployAttemptOwner(a); err != nil {
					return nil, err
				}
				liveVM, gerr := vmForChange(ctx, eng, vmID)
				var ce *clierrors.CLIError
				switch {
				case stderrors.As(gerr, &ce) && ce.Code == clierrors.CodeVMNotFound:
					target = &provision.VM{ID: vmID, Name: a.VMName, CreationDescription: a.Description}
					alreadyGone = true
				case gerr != nil:
					return nil, fmt.Errorf(i18n.T(
						"VM %s is not in this project's VM list, and asking for it by ID failed (%w); nothing was deleted and its local record is kept — call destroy again",
						"ВМ %s нет в списке ВМ проекта, а запрос по ID завершился ошибкой (%w); ничего не удалено, локальная запись сохранена — повторите destroy"), quoteCloud(vmID), gerr)
				default:
					target = liveVM
					if target.CreationDescription == "" {
						target.CreationDescription = a.Description
					}
				}
			}
		}
	}
	if target == nil {
		// D26: an unrestricted repeat answers already_deleted. With
		// --allow-project, a missing member always answers NOT_FOUND.
		key, ref := "vm_id", vmID
		if vmID == "" {
			key, ref = "name", name
		}
		if s.projectBound {
			// ListVMsInProject succeeded completely and did not contain vmID;
			// mark the internal absence proof separately from public H9
			// NOT_FOUND so settleHeld never confuses local errors (e.g.
			// unreadable state.json) or rows without valid unique IDs with
			// confirmed deletion. Keep cleanup completion separate from VM
			// absence when unresolved local address records remain.
			fields := map[string]any{}
			if vmID != "" && idScan.canConfirmAbsence() {
				fields[boundAbsentConfirmedField] = true
				if boundCleanupPending {
					fields[boundCleanupPendingField] = true
				}
			}
			return answered(errAnswer(boundDeleteNotFound("destroy", ref), fields), true), nil
		}
		notFoundHint := i18n.T("List the project's VMs with vm_list (evo vm list).", "ВМ проекта — в выводе vm_list (evo vm list).")
		if callerOf(ctx) != nil {
			notFoundHint = i18n.T("List the project's VMs with evo vm list.", "ВМ проекта — в выводе evo vm list.")
		}
		return answered(s.deleteFailedAs("destroy", key, ref, clierrors.New(clierrors.CodeVMNotFound,
			i18n.Tf("no VM %s in project %s; nothing was deleted", "ВМ %s в проекте %s нет; ничего не удалено", ref, projectID),
			notFoundHint))), nil
	}

	if err := engine.CheckVMDelete(target); err != nil {
		return nil, err
	}

	// The VM's floating IP, found before the VM goes: the record deploy or
	// provision wrote (floating_ip_id), else an address on the VM, else the
	// one boot FIP named for it. The list's flat floating_ip field is often
	// empty (BACKLOG [04]), which used to leave the FIP billed (QA H4).
	releaseIP := true
	if v, ok := args["release_ip"].(bool); ok {
		releaseIP = v
	}
	fipRec := state.DeploymentRecord{VMID: target.ID, VMName: target.Name, ProjectID: projectID}
	recordedHere := false
	var matchedRecords int
	var original state.DeploymentRecord
	var trackedRequests []state.LostFloatingIP
	var rulesPlanned []sgrules.Planned
	sf, readErr := state.Read(statePath)
	if readErr != nil {
		if s.projectBound {
			return answered(errAnswer(boundDeleteNotFound("destroy", firstNonEmptyStr(vmID, name)), map[string]any{stateReadErrorField: true}), true), nil
		}
		if vmID != "" && sameResourceID(target.ID, vmID) && !alreadyGone {
			// The exact VM was listed in this project. Its card can be shown
			// without assuming anything about the unreadable local receipts.
			preview := destroyTargetPreview(target, false, projectID, releaseIP, false, &fipRec, engine.DestroyFIPPreviewDecision{}, nil)
			preview["floating_ip"] = i18n.T("unknown until the directory's state can be read", "неизвестно до чтения состояния каталога")
			preview["message"] = i18n.T("The VM is visible in the project. Ask the person to restore this directory's state before deleting it so its address and port rules can be checked.",
				"ВМ видна в проекте. Попросите пользователя восстановить состояние этого каталога перед удалением, чтобы проверить адрес и правила портов.")
			preview["provenance"] = engine.ProvenanceOf(engine.ProvenanceVM, target.ID, target.CreatedAt, nil, nil, readErr)
			return &Plan{Preview: preview, Execute: func(context.Context) (string, bool) {
				return errAnswer(readErr, map[string]any{stateReadErrorField: true}), true
			}}, nil
		}
		return answered(errAnswer(readErr, map[string]any{stateReadErrorField: true}), true), nil
	}
	allDeployApply := true
	{
		var ids []string
		hasResolution, otherMaker := false, false
		for _, d := range sf.Deployments {
			if sameResourceID(d.VMID, target.ID) {
				if d.ProjectID != "" && !matchesProject(d.ProjectID) {
					if s.projectBound {
						return nil, boundDeleteNotFound("destroy", firstNonEmptyStr(vmID, name))
					}
					return nil, clierrors.New(clierrors.CodeConfigInvalid,
						i18n.T("The active project does not own this deployment record.", "Выбранный проект не соответствует записи развёртывания."),
						i18n.T("Select the deployment's original project.", "Выберите исходный проект развёртывания."))
				}
				if err := eng.CheckDestroyReceipt(sf, &d, projectID); err != nil {
					if s.projectBound {
						return nil, boundDeleteNotFound("destroy", firstNonEmptyStr(vmID, name))
					}
					return nil, err
				}
				otherMaker = otherMaker || d.CreatedBy.Other(eng.Maker())
				// A record of a VM evo did not make is not destroy's (D73).
				if err := engine.AdoptedVM(d, target); err != nil {
					var refusal *clierrors.CLIError
					if callerOf(ctx) != nil && stderrors.As(err, &refusal) {
						id, ok := engine.ShellQuoteCLI(d.VMID)
						if !ok {
							id = "<id>"
						}
						hint := i18n.Tf("Ask the owner to check the VM in evo vm list. If the owner no longer needs it, they can remove it with evo vm delete %s.",
							"Попросите владельца проверить ВМ через evo vm list. Если ВМ больше не нужна, владелец может удалить её командой evo vm delete %s.", id)
						return nil, clierrors.New(refusal.Code, refusal.Message, hint)
					}
					return nil, err
				}
				recordedHere = true
				allDeployApply = allDeployApply && d.Source == state.SourceDeployApply
				original = d
				hasResolution = hasResolution || d.LegacyFloatingIPPending || len(d.FloatingIPResolutions) > 0
				ids = append(ids, d.ID)
				if d.FloatingIPID != "" {
					fipRec.FloatingIPID = d.FloatingIPID
					fipRec.FloatingIPOwned = d.FloatingIPOwned
					fipRec.FloatingIPUnconfirmed = d.FloatingIPUnconfirmed
					fipRec.FloatingIPExternal = false
					if d.ExplicitForeignFloatingIP() {
						fipRec.MarkFloatingIPNotOwned()
					}
				} else if d.ExplicitForeignFloatingIP() && fipRec.FloatingIPID == "" {
					fipRec.FloatingIPExternal = fipRec.FloatingIPExternal || d.FloatingIPExternal
					fipRec.MarkFloatingIPNotOwned()
				}
				if d.FloatingIPConflict {
					fipRec.FloatingIPConflict = true
				}
				if d.PendingFloatingIPID != "" && fipRec.PendingFloatingIPID == "" {
					fipRec.PendingFloatingIPID = d.PendingFloatingIPID
				}
				if d.FloatingIPUnconfirmed {
					fipRec.FloatingIPUnconfirmed = true
				}
				fipRec.ProjectID = d.ProjectID
				if d.VMIP != "" {
					fipRec.VMIP = d.VMIP
				}
				if d.ExpectedVMIP != "" {
					fipRec.ExpectedVMIP = d.ExpectedVMIP
				}
			}
		}
		matchedRecords = len(ids)
		if matchedRecords == 1 {
			// A reconciliation applies only to this exact deployment, including
			// its saved name and creation time when the VM no longer exists.
			fipRec = original
		}
		trackedRequests = floatingip.Of(sf, projectID, firstNonEmptyStr(fipRec.VMName, target.Name), target.ID)
		if otherMaker && (alreadyGone || hasResolution || len(trackedRequests) > 0 || fipRec.Status == "destroying" && eng.HasUnresolvedLegacyFloatingIP(&fipRec)) {
			return nil, cleanupProfileMismatch()
		}
		if matchedRecords > 1 && (hasResolution || len(trackedRequests) > 0) {
			return nil, ambiguousCleanupTarget()
		}
		rulesPlanned = sgrules.Plan(sf, ids...)
	}
	_, releaseAsked := args["release_ip"]
	var matchedAttempt *state.EngineDeployAttempt
	var attemptReleaseConflict bool
	for _, a := range sf.AllPendingEngineDeployAttempts() {
		matchesMarker := target.CreationDescription != "" && a.Description == target.CreationDescription
		matchesCheckpoint := target.ID != "" && a.DestroyVMID == target.ID
		if a.ProjectID == projectID && (matchesMarker || matchesCheckpoint) {
			if err := eng.CheckDeployAttemptOwner(a); err != nil {
				if s.projectBound {
					return nil, boundDeleteNotFound("destroy", firstNonEmptyStr(vmID, name))
				}
				return nil, err
			}
			cp := a
			matchedAttempt = &cp
			recordedHere = true
			if a.DestroyReleaseIP != nil {
				if !releaseAsked {
					// Preserve the release_ip decision checkpointed before the
					// initial DELETE across retries when the caller omits it.
					releaseIP = *a.DestroyReleaseIP
				} else if releaseIP != *a.DestroyReleaseIP {
					// Explicit caller release_ip contradicts the checkpointed
					// decision: keep the caller's value so locked execution
					// stops before DELETE and returns an updated preview.
					attemptReleaseConflict = true
				}
			}
			if a.FloatingIPID != "" && (fipRec.FloatingIPID == "" || fipRec.FloatingIPID == a.FloatingIPID) {
				fipRec.FloatingIPID = a.FloatingIPID
				fipRec.FloatingIPOwned = true
				fipRec.FloatingIPUnconfirmed = true
			}
			if fipRec.VMIP == "" && a.FloatingIP != "" {
				fipRec.VMIP = a.FloatingIP
			}
			if fipRec.VMName == "" && a.VMName != "" {
				fipRec.VMName = a.VMName
			}
			if fipRec.CreatedBy == nil && a.CreatedBy != nil {
				fipRec.CreatedBy = a.CreatedBy
			}
			if fipRec.Status == "" {
				fipRec.Status = "destroying"
			}
			break
		}
	}
	if err := eng.CheckDestroyReceipt(sf, &fipRec, projectID); err != nil {
		if s.projectBound {
			return nil, boundDeleteNotFound("destroy", firstNonEmptyStr(vmID, name))
		}
		return nil, err
	}
	// A destroyed VM with only rule receipts carries no authority to
	// start a new floating-IP lookup by a generated name on a later retry.
	onlyRuleReceipts := alreadyGone && matchedRecords == 1 && fipRec.Status == "destroyed" && (len(fipRec.OpenedRules) > 0 || fipRec.PendingRuleScan != nil) &&
		!fipRec.LegacyFloatingIPPending && len(trackedRequests) == 0
	// The rules labelled for the VM that no record here holds (P6): this
	// delete closes them too, once the VM is gone. A VM still there has
	// only its zone's groups read; a gone one, every group.
	var labeled []sgrules.Planned
	var uncheckedErr error
	// A completed search cannot repair a missing ID on a manual-only retry.
	manualOnly := onlyRuleReceipts && fipRec.PendingRuleScan == nil && !sgrules.HasCompleteRule(fipRec.OpenedRules)
	if !manualOnly {
		zoneID, zoneName := "", ""
		if !alreadyGone && target.AvailabilityZone != nil {
			zoneID, zoneName = target.AvailabilityZone.ID, target.AvailabilityZone.Name
		}
		labeled, uncheckedErr = eng.LabeledRules(ctx, sf, projectID, target.ID, zoneID, zoneName)
		rulesPlanned = append(rulesPlanned, labeled...)
	}
	explicitRelease := releaseAsked && releaseIP
	keptFIP, keptWhy := "", i18n.T("evo did not make it", "его создал не evo")
	keptFIPUnconfirmed := false
	keptNoAutoRelease := false
	hasPriorIPDecision := eng.HasLegacyFloatingIPResolution(&fipRec)
	// An external (user-owned) or explicitly unowned floating IP is kept by
	// default on destroy unless release_ip=true was explicitly passed.
	if fipRec.ExplicitForeignFloatingIP() && fipRec.FloatingIPID == "" && !hasPriorIPDecision {
		_, addr, err := eng.ObservedVMFloatingIP(ctx, &fipRec, target)
		if err != nil {
			return nil, err
		}
		if explicitRelease {
			fipRec.FloatingIPExternal = false
			fipRec.ClearExplicitForeignFloatingIP()
			if fipRec.VMIP == "" {
				fipRec.VMIP = addr
			}
		} else if releaseIP && addr != "" {
			keptFIP = addr
			fipRec.VMIP = ""
		}
	}
	// The saved address, including its absence, is part of the receipt ID.
	deployApplyWithoutFIP := recordedHere && allDeployApply && fipRec.PendingFloatingIPID == "" && !fipRec.ExplicitForeignFloatingIP() &&
		fipRec.FloatingIPID == "" && fipRec.ExpectedPublicIP() == "" &&
		!hasPriorIPDecision && !fipRec.LegacyFloatingIPPending && len(trackedRequests) == 0
	var cachedFIPs []*provision.FloatingIP
	var cachedFIPErr error
	fipsLoaded := false
	listFIPs := func() ([]*provision.FloatingIP, error) {
		if !fipsLoaded {
			cachedFIPs, cachedFIPErr = eng.Cloud.ListFloatingIPs(pager.InventoryRead(ctx), projectID)
			fipsLoaded = true
		}
		return cachedFIPs, cachedFIPErr
	}
	// The saved address, including its absence, is part of the receipt ID.
	missingAddressID := fipRec.FloatingIPID == ""
	targetAddrs := target.ExternalAddresses()
	keptFIPID := ""
	// A live address cannot confirm ownership of an unconfirmed FIP or
	// become a release target of a plan created without an address.
	if keptFIP == "" && deployApplyWithoutFIP {
		if addr := targetAddrs.FirstExternalIP(); addr != "" {
			keptFIP = addr
			keptWhy = i18n.T("not created by this deployment plan", "не создан этим планом развёртывания")
			keptNoAutoRelease = true
		}
	} else if keptFIP == "" && fipRec.ExpectedPublicIP() == "" && !hasPriorIPDecision && !fipRec.FloatingIPUnconfirmed {
		addr := targetAddrs.FirstExternalIP()
		// An address found only on a VM this directory did not record is
		// released only when a single bound floating IP UUID is proven evo's
		// with no conflicting UUID on the same external IP; any user address
		// or conflicting UUID pair stays kept.
		if addr != "" && missingAddressID && !explicitRelease && releaseIP {
			fips, e := listFIPs()
			if e != nil {
				keptFIPUnconfirmed = true
				// The error carries what the cloud answered: quoted, one line.
				keptWhy = i18n.Tf("could not check who made it (%s)", "не удалось проверить, кто его создал (%s)", quoteCloud(e.Error()))
				keptFIP, addr = addr, ""
			} else {
				conflictingIPs := engine.ConflictingExternalIPs(fips, targetAddrs.IfaceFIPs...)
				var boundEvoFIPs []*provision.FloatingIP
				hasEvoNamedOnAddr := false
				for _, f := range fips {
					if f == nil || f.OnNATGateway() || f.BoundToOtherVM(target.ID) {
						continue
					}
					evoMade := !floatingip.ReceiptConflict(fips, f, trackedRequests, projectID) &&
						(provision.IsEvoFIPOf(f.Name, target.ID, target.Name) ||
							(fipRec.VMName != "" && fipRec.VMName != target.Name && provision.IsEvoFIPOf(f.Name, target.ID, fipRec.VMName)) ||
							floatingip.ConfirmedByReceipt(fips, f, trackedRequests, projectID, floatingip.FreeOrOf(target.ID)))
					if provision.SameExternalIP(f.IPAddress, addr) && evoMade {
						hasEvoNamedOnAddr = true
					}
					if strings.TrimSpace(f.ID) == "" || !evoMade || !engine.FIPBoundToVM(f, target) {
						continue
					}
					for _, candidateIP := range targetAddrs.ExternalIPs {
						if provision.SameExternalIP(f.IPAddress, candidateIP) {
							boundEvoFIPs = append(boundEvoFIPs, f)
							break
						}
					}
				}
				_, addrCanon, _ := provision.ClassifyIP(addr)
				evoConfirmed := false
				if len(boundEvoFIPs) == 1 {
					_, evoCanon, _ := provision.ClassifyIP(boundEvoFIPs[0].IPAddress)
					if !conflictingIPs[evoCanon] {
						fipRec.FloatingIPID = strings.TrimSpace(boundEvoFIPs[0].ID)
						addr = strings.TrimSpace(boundEvoFIPs[0].IPAddress)
						evoConfirmed = true
					}
				}
				if !evoConfirmed {
					if conflictingIPs[addrCanon] || hasEvoNamedOnAddr || len(boundEvoFIPs) > 1 {
						// Fail closed on UUID conflicts or unverified evo-named
						// candidates: never transfer evo ownership across UUIDs
						// sharing the same IP, and let retainedCheck surface
						// every UUID with its status.
						addr = ""
					} else {
						for _, f := range fips {
							if f == nil || f.OnNATGateway() || f.BoundToOtherVM(target.ID) {
								continue
							}
							if provision.SameExternalIP(f.IPAddress, addr) && strings.TrimSpace(f.ID) != "" && engine.FIPBoundToVM(f, target) {
								keptFIPID = strings.TrimSpace(f.ID)
								break
							}
						}
						if keptFIPID == "" {
							for _, f := range fips {
								if f == nil || f.OnNATGateway() || f.BoundToOtherVM(target.ID) {
									continue
								}
								if provision.SameExternalIP(f.IPAddress, addr) && strings.TrimSpace(f.ID) != "" {
									keptFIPID = strings.TrimSpace(f.ID)
									break
								}
							}
						}
						keptFIP, addr = addr, ""
					}
				}
			}
		} else if addr == "" && len(targetAddrs.UnknownIPs) > 0 && !recordedHere && !explicitRelease && releaseIP {
			// An unparseable non-empty IP on the VM card is kept conservatively
			// (never auto-deleted) and still marks cleanup as unconfirmed.
			if _, e := listFIPs(); e != nil {
				keptWhy = i18n.Tf("could not check who made it (%s)", "не удалось проверить, кто его создал (%s)", quoteCloud(e.Error()))
			}
			keptFIPUnconfirmed = true
			keptFIP = targetAddrs.UnknownIPs[0]
		}
		fipRec.VMIP = addr
	}
	var identifyErr error
	// Keeping an IP can still contradict a recorded release. Read the
	// binding before the VM detaches it, without authorizing an IP DELETE.
	if (releaseIP || hasPriorIPDecision) && keptFIP == "" && !onlyRuleReceipts && !deployApplyWithoutFIP {
		// The preview must not modify the snapshot used for the locked check.
		fipRec.FloatingIPResolutions = slices.Clone(fipRec.FloatingIPResolutions)
		if fipRec.FloatingIPID == "" {
			fips, lerr := listFIPs()
			identifyErr = eng.RecordLegacyFloatingIPFromList(&fipRec, target, fips, lerr, trackedRequests...)
		} else if alreadyGone {
			identifyErr = eng.RecordLegacyFloatingIP(ctx, &fipRec, target, trackedRequests...)
		} else {
			preparedFIP, perr := eng.PrepareDestroyFIPRecord(ctx, &fipRec, target, trackedRequests...)
			if engine.IsDestroyVMReadError(perr) {
				return nil, perr
			}
			identifyErr = perr
			fipRec.FloatingIPID = preparedFIP.FloatingIPID
			fipRec.FloatingIPOwned = preparedFIP.FloatingIPOwned
			fipRec.LegacyFloatingIPPending = preparedFIP.LegacyFloatingIPPending
			fipRec.FloatingIPResolutions = preparedFIP.FloatingIPResolutions
			if preparedFIP.VMIP != "" && preparedFIP.VMIP != fipRec.VMIP && fipRec.FloatingIPID != "" && !hasPriorIPDecision && !eng.HasLegacyFloatingIPResolution(&fipRec) {
				fipRec.VMIP = preparedFIP.VMIP
			}
		}
		if matchedRecords > 1 && (fipRec.LegacyFloatingIPPending || missingAddressID && fipRec.FloatingIPID != "") {
			return nil, ambiguousCleanupTarget()
		}
	}
	hasFIP := !onlyRuleReceipts && (fipRec.FloatingIPID != "" || (fipRec.PendingFloatingIPID != "" && fipRec.FloatingIPConflict) || (!releaseIP && engine.RecordedExternalIP(fipRec.ExpectedPublicIP())) || identifyErr != nil)
	var priorRetainedFIP engine.PriorRetainedFIP
	if !onlyRuleReceipts {
		priorRetainedFIP = s.hasRetainedFIPDestroyIntent(ctx, projectID, target.ID, target.Name, eng)
		if sc := stackDestroyCleanupOf(ctx); sc != nil && sc.prior.Retained {
			priorRetainedFIP = priorRetainedFIP.Merge(sc.prior)
		}
	}
	var plannedReleaseIDs, plannedReleaseIPs []string
	if releaseIP && identifyErr == nil && keptFIP == "" && fipRec.FloatingIPID != "" {
		plannedReleaseIDs = []string{fipRec.FloatingIPID}
		if provision.IsExternalIP(fipRec.VMIP) {
			plannedReleaseIPs = []string{fipRec.VMIP}
		}
	}
	var retainedCheck engine.RetainedFloatingIPCheck
	if !onlyRuleReceipts && !alreadyGone && cachedFIPErr == nil && !(identifyErr != nil && hasPriorIPDecision) && !keptFIPUnconfirmed {
		opts := engine.RetainedFloatingIPOptions{
			ReleaseIDs: plannedReleaseIDs,
			ReleaseIPs: plannedReleaseIPs,
			IgnoreUnbound: func(name string) bool {
				return eng.ReconciledUnboundFloatingIP(&fipRec, trackedRequests, name)
			},
		}
		// When release_ip=false already accounts for the primary recorded FIP
		// (or keptFIP already accounts for a user address), exclude that primary
		// entry from the additional scan so we still detect any second FIP or
		// list failure without duplicating the primary entry.
		if !releaseIP && fipRec.FloatingIPID != "" {
			opts.ReleaseIDs = append(opts.ReleaseIDs, fipRec.FloatingIPID)
			if provision.IsExternalIP(fipRec.VMIP) {
				opts.ReleaseIPs = append(opts.ReleaseIPs, fipRec.VMIP)
			}
		}
		if keptFIP != "" {
			opts.ExcludeIPs = append(opts.ExcludeIPs, keptFIP)
			if keptFIPID != "" {
				opts.ReleaseIDs = append(opts.ReleaseIDs, keptFIPID)
			}
		}
		retainedCheck = engine.FindRetainedFloatingIPWithOptions(ctx, eng.Cloud, projectID, target, listFIPs, opts)
	}
	priorUnresolved := priorRetainedFIP.UnresolvedExcluding(plannedReleaseIDs...)
	if alreadyGone && !onlyRuleReceipts && releaseIP && keptFIP == "" && identifyErr == nil && !keptFIPUnconfirmed &&
		priorUnresolved.Unknown && len(priorUnresolved.IDs) == 0 {
		unresolvedPreviewReceipts := fipRec.LegacyFloatingIPPending || len(trackedRequests) > 0 || readErr != nil ||
			stateHasUnresolvedDestroyAddressReceipts(sf, projectID, target.ID, eng)
		if !unresolvedPreviewReceipts {
			fips, lerr := listFIPs()
			canClear := engine.PriorUnknownClearedByList(target.ID, fips, lerr, plannedReleaseIDs...)
			priorUnresolved, _ = priorUnresolved.ClearUnknown(canClear)
		}
	}

	previewReleaseIP := releaseIP
	if attemptReleaseConflict && matchedAttempt != nil && matchedAttempt.DestroyReleaseIP != nil {
		previewReleaseIP = *matchedAttempt.DestroyReleaseIP
	}
	computePrimaryDecision := func(pctx context.Context) engine.DestroyFIPPreviewDecision {
		switch {
		case keptFIP != "":
			return engine.DestroyFIPPreviewDecision{
				Action:  engine.DestroyFIPKeep,
				Address: keptFIP,
				Reason:  keptWhy,
			}
		case !hasFIP:
			return engine.DestroyFIPPreviewDecision{}
		case !previewReleaseIP:
			return engine.DestroyFIPPreviewDecision{
				Action:      engine.DestroyFIPKeep,
				ID:          fipRec.FloatingIPID,
				Address:     fipRec.VMIP,
				RetainState: fipRec.LegacyFloatingIPPending && identifyErr != nil,
			}
		case identifyErr != nil:
			return engine.DestroyFIPPreviewDecision{
				Action:      engine.DestroyFIPConflict,
				ID:          firstNonEmptyStr(fipRec.FloatingIPID, fipRec.PendingFloatingIPID),
				Address:     fipRec.VMIP,
				Reason:      i18n.T("floating IP binding could not be verified — automatic release is blocked", "не удалось подтвердить привязку floating IP — автоматическое освобождение заблокировано"),
				RetainState: true,
				RetainWhy:   i18n.T("floating IP binding could not be verified; the record is kept for retry", "привязку floating IP не удалось подтвердить; запись сохраняется для повтора"),
			}
		default:
			return eng.PreviewDestroyFIP(pctx, sf, &fipRec, target, explicitRelease, trackedRequests...)
		}
	}

	lostPreviewKey := destroyTargetLostPreviewKey(statePath, projectID, target.ID, previewReleaseIP, explicitRelease)
	lostOnlySig := destroyTargetLostPreviewSig(trackedRequests)
	savedLostSig, _ := sf.DestroyLostApproval(projectID, target.ID, previewReleaseIP)

	confirmedCall := deleteReceiptModeOf(ctx) == deleteReceiptWritable
	needPrimaryCheck := !confirmedCall
	var primaryDecision engine.DestroyFIPPreviewDecision
	primaryDecisionComputed := false
	if !needPrimaryCheck && lostPreviewKey != "" {
		if priorSig, st := s.checkPreviewSigWithToken(ctx, lostPreviewKey, ""); st != previewSigAbsent {
			priorAct, priorID, priorLost := parseDestroyTargetPreviewSig(priorSig)
			if st != previewSigValid || priorLost != lostOnlySig || priorAct != engine.DestroyFIPRelease || (priorID != "" && fipRec.FloatingIPID != "" && priorID != fipRec.FloatingIPID) {
				needPrimaryCheck = true
			} else {
				primaryDecision = engine.DestroyFIPPreviewDecision{Action: priorAct, ID: firstNonEmptyStr(fipRec.FloatingIPID, priorID)}
			}
		} else if savedLostSig != "" {
			priorAct, priorID, priorLost := parseDestroyTargetPreviewSig(savedLostSig)
			if priorLost != lostOnlySig || priorAct != engine.DestroyFIPRelease || (priorID != "" && fipRec.FloatingIPID != "" && priorID != fipRec.FloatingIPID) {
				needPrimaryCheck = true
			} else {
				primaryDecision = engine.DestroyFIPPreviewDecision{Action: priorAct, ID: firstNonEmptyStr(fipRec.FloatingIPID, priorID)}
			}
		} else if hasFIP && previewReleaseIP && keptFIP == "" && identifyErr == nil {
			primaryDecision = engine.DestroyFIPPreviewDecision{Action: engine.DestroyFIPRelease, ID: fipRec.FloatingIPID}
		} else {
			primaryDecision = computePrimaryDecision(ctx)
			primaryDecisionComputed = true
		}
	}
	if needPrimaryCheck {
		primaryDecision = computePrimaryDecision(ctx)
		primaryDecisionComputed = true
	}
	if primaryDecision.VMError != nil {
		return nil, primaryDecision.VMError
	}

	lostPreviewSig := destroyTargetPreviewSig(trackedRequests, primaryDecision)
	var plan *Plan
	buildPreview := func(pctx context.Context) (map[string]any, error) {
		if !primaryDecisionComputed {
			primaryDecision = computePrimaryDecision(pctx)
			if primaryDecision.VMError != nil {
				return nil, primaryDecision.VMError
			}
			primaryDecisionComputed = true
		}
		lostPreviewSig = destroyTargetPreviewSig(trackedRequests, primaryDecision)
		if plan != nil {
			plan.PreviewSig = lostPreviewSig
		}
		fipDecision := primaryDecision
		if len(fipDecision.Lost) == 0 && len(trackedRequests) > 0 {
			scoped := fipRec
			scoped.VMName = firstNonEmptyStr(fipRec.VMName, target.Name)
			if scoped.FloatingIPID == "" && scoped.FloatingIPConflict {
				scoped.FloatingIPID = scoped.PendingFloatingIPID
			}
			primaryKept := fipDecision.Action == engine.DestroyFIPKeep || fipDecision.Action == engine.DestroyFIPConflict
			lostItems, lostRetain, lostWhy := eng.PreviewDestroyLostFIPs(pctx, &scoped, previewReleaseIP, primaryKept, trackedRequests)
			fipDecision.Lost = lostItems
			if lostRetain {
				fipDecision.RetainState = true
				if fipDecision.RetainWhy == "" {
					fipDecision.RetainWhy = lostWhy
				}
			}
		}
		identifyPreviewErr := identifyErr
		if identifyErr != nil && cachedFIPErr != nil {
			identifyPreviewErr = cachedFIPErr
		}
		// When release_ip=false has no recorded primary FloatingIPID yet, avoid
		// repeating the same external IP once from fipRec.VMIP and again in the
		// retained floating IP preview — only suppress the primary line when
		// applyRetainedFIPPreview will actually render that address.
		previewHasFIP := hasFIP
		if !onlyRuleReceipts && !previewReleaseIP && fipRec.FloatingIPID == "" && identifyErr == nil && keptFIP == "" &&
			engine.RecordedExternalIP(fipRec.VMIP) && retainedPreviewHasExternalIP(retainedCheck, fipRec.VMIP) {
			previewHasFIP = false
		}
		preview := destroyTargetPreview(target, alreadyGone, projectID, previewReleaseIP, previewHasFIP, &fipRec, fipDecision, rulesPlanned, keptNoAutoRelease)
		if identifyPreviewErr != nil {
			preview["floating_ip"] = unverifiedDestroyFIP(previewReleaseIP, identifyPreviewErr)
		}
		if !onlyRuleReceipts && (identifyErr == nil || (cachedFIPErr == nil && !hasPriorIPDecision)) {
			applyRetainedFIPPreview(preview, previewReleaseIP, retainedCheck, priorUnresolved, previewHasFIP || keptFIP != "", identifyErr != nil, fipDecision.Lost)
		}
		previewMsg := destroyTargetMessage(alreadyGone)
		var previewFacts []string
		if fipDecision.RetainState && (recordedHere || len(fipDecision.Lost) > 0) {
			previewFacts = append(previewFacts, i18n.T(
				"The local deployment record will be kept for retry because floating IP cleanup is blocked or unverified",
				"Локальная запись развёртывания будет сохранена для повтора, так как уборка floating IP заблокирована или не подтверждена"))
		}
		// What this delete leaves open to the internet in the VM's groups
		// (engine.OpenLeft): the groups its records here name, else those of
		// its interfaces.
		var groupIDs []string
		seenGroups := map[string]bool{}
		if readErr == nil {
			for _, d := range sf.Deployments {
				if sameResourceID(d.VMID, target.ID) {
					if gid := strings.TrimSpace(d.SecurityGroupID); gid != "" {
						key := strings.ToLower(gid)
						if !seenGroups[key] {
							seenGroups[key] = true
							groupIDs = append(groupIDs, gid)
						}
					}
				}
			}
		}
		if left := eng.OpenLeft(pctx, projectID, target.ID, groupIDs, engine.ClosingRules(rulesPlanned)); left != nil {
			preview["open_to_internet_left"] = left
			// Before the call for approval: a neutral warning from evo;
			// cloud security group names and rule details stay in open_to_internet_left under "_untrusted".
			if len(left.Groups) > 0 {
				previewFacts = append(previewFacts, i18n.T("Security group rules in open_to_internet_left stay open to the internet after the delete",
					"После удаления в интернет останутся открыты правила групп безопасности из поля open_to_internet_left"))
			}
			if left.Unread != "" {
				previewFacts = append(previewFacts, i18n.Tf("Evo could not read what stays open to the internet in the VM's security group (%s; see open_to_internet_left)",
					"Что останется открытым в интернет в группе безопасности ВМ, evo не узнал (%s; см. open_to_internet_left)", left.Unread))
			}
		}
		if len(previewFacts) > 0 {
			fact := strings.Join(previewFacts, "; ") + "."
			previewMsg = destroyTargetMessage(alreadyGone, fact)
			preview["message"] = previewMsg
		}
		preview["provenance"] = engine.ProvenanceOf(engine.ProvenanceVM, target.ID, target.CreatedAt, nil, sf, readErr)
		if uncheckedErr != nil {
			preview["labelled_rules_unchecked"] = clierrors.Reason(uncheckedErr)
			previewMsg = previewMsg + "; " + engine.UncheckedRules(uncheckedErr)
			preview["message"] = previewMsg
		}
		if attemptReleaseConflict {
			markDestroyReleaseConflict(preview)
		}
		if vmID == "" && name != "" {
			// Pin the target UUID on preview so confirming a name-previewed destroy
			// must pass vm_id (protecting against rename/recreate swaps).
			s.pinDestroyPreview(projectID, name, target.ID)
		}
		if lostPreviewKey != "" && lostOnlySig != "" {
			var blocked []state.LostFloatingIP
			if len(fipDecision.Lost) == len(trackedRequests) {
				for i, item := range fipDecision.Lost {
					if (item.Action == engine.DestroyFIPConflict && item.ID != "") || item.Action == engine.DestroyFIPKeep {
						blocked = append(blocked, trackedRequests[i])
					}
				}
			}
			s.rememberDestroyLostBlocked(pctx, lostPreviewKey, lostOnlySig, blocked)
		}
		return preview, nil
	}
	var provenNames []string
	if !alreadyGone && target.Name != "" {
		sameName := 0
		for _, v := range vms {
			if v != nil && v.MatchesProject(projectID) && v.Name == target.Name {
				sameName++
			}
		}
		if sameName == 1 {
			provenNames = []string{target.Name}
		}
	}
	plan = &Plan{
		provenProject:     projectID,
		provenNames:       provenNames,
		PreviewOf:         buildPreview,
		PreviewKey:        lostPreviewKey,
		PreviewSig:        lostPreviewSig,
		PreviewAnchorSig:  savedLostSig,
		PreviewSigMatches: destroyTargetPreviewSigMatches,
		PreviewChangedWarning: i18n.T(
			"The floating IP cleanup decision or create receipts for this VM changed after the previous preview. Review the updated preview and confirm again.",
			"Решение по уборке floating IP или квитанции создания для этой ВМ изменились после предыдущего превью. Проверьте обновлённое превью и подтвердите снова.",
		),
	}
	plan.Execute = func(ctx context.Context) (string, bool) {
		if vmID == "" && name != "" {
			pinnedID, pinned := s.pinnedDestroyPreview(projectID, name)
			if pinned && pinnedID != target.ID {
				pinnedGone := s.projectBound
				if pinnedGone {
					for _, v := range vms {
						if v != nil && v.MatchesProject(projectID) && v.ID == pinnedID {
							pinnedGone = false
							break
						}
					}
				}
				return errResult(clierrors.New(clierrors.CodeUsage,
					i18n.Tf("VM name %s now resolves to a different ID (%s) than shown in the preview (%s); nothing was deleted",
						"имя ВМ %s теперь указывает на другой ID (%s), чем в превью (%s); ничего не удалено", quoteCloud(name), quoteCloud(target.ID), quoteCloud(pinnedID)),
					destroyRetry(ctx, pinnedID, args, pinnedGone))), true
			}
			if pinned || requireDestroyUUID(ctx) {
				return errResult(clierrors.New(clierrors.CodeUsage,
					i18n.T("confirm the VM shown in the preview by vm_id (target.id), not by name; nothing was deleted",
						"подтвердите ВМ из превью по vm_id (target.id), а не по name; ничего не удалено"),
					destroyRetry(ctx, firstNonEmptyStr(pinnedID, target.ID), args, false))), true
			}
		}
		// The wait for the VM to be gone (WaitVMGone) says the VM's state
		// to whoever watches the call, as provision's wait does.
		if pp, watched := progressOf(ctx); watched {
			eng.Printer = pp
		}

		var preDeleteFIPConflictErr error
		approvedVMName := firstNonEmptyStr(fipRec.VMName, target.Name)
		approvedRequests := slices.Clone(trackedRequests)
		approvedPrimary := primaryDecision
		approvedLostSig := lostPreviewSig
		previewBlocked := s.takeDestroyLostBlocked(ctx, lostPreviewKey, lostOnlySig)
		priorSig, hasPriorSig := confirmedPreviewSig(ctx)
		priorPrimaryAct, priorPrimaryID, _ := parseDestroyTargetPreviewSig(priorSig)
		primaryReleaseApproved := true
		if hasPriorSig && (priorPrimaryAct != engine.DestroyFIPRelease || (priorPrimaryID != "" && fipRec.FloatingIPID != "" && priorPrimaryID != fipRec.FloatingIPID)) {
			primaryReleaseApproved = false
		}
		if primaryDecision.Action == engine.DestroyFIPKeep || primaryDecision.Action == engine.DestroyFIPConflict {
			primaryReleaseApproved = false
		}
		// Record whether this delete leaves a floating IP behind (non-evo
		// address kept by default, interface-bound user address, unconfirmed
		// binding/check, or release_ip=false on a VM with an external floating
		// IP) before DeleteVM detaches it, so open create receipts are not
		// settled as fully cleaned up. Reuse the single reconciliation performed
		// before the preview and any retained-FIP info from earlier incomplete
		// deletes of this VM.
		baseRetained := retainedCheck.ToPrior()
		if keptFIP != "" {
			var ids []string
			if keptFIPID != "" {
				ids = []string{keptFIPID}
			}
			baseRetained = baseRetained.Merge(engine.PriorRetainedFIP{
				Retained: true,
				IDs:      ids,
				Unknown:  keptFIPUnconfirmed || keptFIPID == "",
			})
		}
		if !onlyRuleReceipts {
			if !releaseIP {
				if fipRec.FloatingIPID != "" {
					baseRetained = baseRetained.Merge(engine.PriorRetainedFIP{
						Retained: true,
						IDs:      []string{fipRec.FloatingIPID},
					})
				} else if !(recordedHere && fipRec.LegacyFloatingIPPending) {
					bounds := retainedCheck.AllBounds()
					unconfirmedAddr := identifyErr != nil || len(targetAddrs.UnknownIPs) > 0
					if !unconfirmedAddr && engine.RecordedExternalIP(fipRec.VMIP) && !boundHasExternalIP(bounds, fipRec.VMIP) {
						unconfirmedAddr = true
					}
					if !unconfirmedAddr {
						for _, ip := range targetAddrs.ExternalIPs {
							if !boundHasExternalIP(bounds, ip) {
								unconfirmedAddr = true
								break
							}
						}
					}
					if unconfirmedAddr {
						baseRetained = baseRetained.Merge(engine.PriorRetainedFIP{
							Retained: true,
							Unknown:  true,
						})
					}
				}
			} else if identifyErr != nil && !(recordedHere && fipRec.LegacyFloatingIPPending) {
				baseRetained = baseRetained.Merge(engine.PriorRetainedFIP{
					Retained: true,
					Unknown:  true,
				})
			}
		}
		beforeDeleteRetained := baseRetained.Merge(priorRetainedFIP)

		deleteVM := func() error {
			// This binding is available only while the VM still exists. Keep
			// the state lock from its checkpoint through the initial DELETE.
			unlock, err := state.Lock(statePath)
			if err != nil {
				return err
			}
			defer unlock()
			current, err := state.Read(statePath)
			if err != nil {
				return err
			}
			if err := checkTargetDestroySnapshot(eng, sf, current, projectID, approvedVMName, &fipRec, matchedAttempt, releaseIP); err != nil {
				if stderrors.Is(err, errDestroyAttemptReleaseConflict) {
					return err
				}
				if s.projectBound {
					return boundDeleteNotFound("destroy", firstNonEmptyStr(vmID, name))
				}
				return err
			}
			if !alreadyGone && releaseIP && hasFIP && keptFIP == "" && !onlyRuleReceipts && identifyErr == nil {
				_, preDeleteFIPConflictErr = eng.CheckFIPCardConflictBeforeDelete(ctx, &fipRec)
			}
			if !alreadyGone && releaseIP && !onlyRuleReceipts && len(approvedRequests) > 0 {
				keepID := fipRec.FloatingIPID
				if keepID == "" && fipRec.FloatingIPConflict {
					keepID = fipRec.PendingFloatingIPID
				}
				if eng.CheckLostFIPsBeforeDelete(ctx, current, projectID, target.ID, keepID, approvedRequests) {
					updated := floatingip.Of(current, projectID, approvedVMName, target.ID)
					for i := range approvedRequests {
						for _, u := range updated {
							if sameApprovedReceipt(approvedRequests[i], u) && u.Conflict {
								approvedRequests[i].Conflict = true
								break
							}
						}
					}
					if err := state.Write(statePath, current); err != nil {
						return err
					}
				}
			}
			conflictChanged := !slices.Equal(original.FloatingIPResolutions, fipRec.FloatingIPResolutions)
			fipConflictChanged := recordedHere && matchedRecords == 1 && fipRec.FloatingIPConflict && !original.FloatingIPConflict
			vmIPCaptured := recordedHere && matchedRecords == 1 && fipRec.FloatingIPID != "" && fipRec.VMIP != "" && original.VMIP == "" && !eng.HasLegacyFloatingIPResolution(&fipRec)
			if conflictChanged || (missingAddressID && fipRec.FloatingIPID != "") || fipConflictChanged || vmIPCaptured {
				if err := checkpointTargetAddress(eng, statePath, sf.FindDeployment(fipRec.ID), fipRec); err != nil {
					return err
				}
			}
			if !alreadyGone && recordedHere {
				// Only the exact ID in the project list authorizes recording
				// the scope before this VM disappears. A matching name alone cannot.
				if err := pinLegacyDestroyProject(statePath, target.ID, projectID); err != nil {
					return err
				}
			}
			if matchedAttempt != nil {
				// Checkpoint owner, project, attempt, VM UUID, FIP and the
				// operator's release_ip choice before sending DELETE so a
				// retry in a new process after the VM disappears finishes
				// closing this exact attempt and honors release_ip.
				var liveAttempt *state.EngineDeployAttempt
				for _, a := range current.AllPendingEngineDeployAttempts() {
					if a.Description == matchedAttempt.Description && a.ProjectID == projectID {
						cp := a
						liveAttempt = &cp
						break
					}
				}
				if liveAttempt == nil {
					return clierrors.New(clierrors.CodeConfigInvalid,
						i18n.T("The recorded cleanup target changed after the preview.", "После предпросмотра изменилась запись цели уборки."),
						i18n.T("Ask the person to review the new destroy preview.", "Покажите пользователю новый предпросмотр удаления."))
				}
				if err := eng.CheckDeployAttemptOwner(*liveAttempt); err != nil {
					if s.projectBound {
						return boundDeleteNotFound("destroy", firstNonEmptyStr(vmID, name))
					}
					return err
				}
				if !current.CheckpointEngineDeployAttemptDestroy(liveAttempt.Description, target.ID, releaseIP) {
					return errDestroyAttemptReleaseConflict
				}
				if err := state.Write(statePath, current); err != nil {
					return err
				}
			}
			if preDeleteFIPConflictErr != nil {
				approvedPrimary.Action = engine.DestroyFIPConflict
			}
			approvedLostSig = destroyTargetPreviewSig(approvedRequests, approvedPrimary)
			if lostPreviewKey != "" && approvedLostSig != "" {
				if err := checkpointDestroyLostApproval(statePath, projectID, target.ID, releaseIP, approvedLostSig); err != nil {
					return err
				}
			}
			if alreadyGone {
				return nil
			}
			if beforeDeleteRetained.Retained {
				if err := s.persistRetainedFloatingIP(ctx, beforeDeleteRetained); err != nil {
					return err
				}
			}
			// A VM can be stopping for reasons unrelated to this delete.
			// Resume only a matching earlier operation, never this call's
			// newly opened receipt.
			if strings.EqualFold(target.Status, "deleting") || stopping &&
				(original.Status == "destroying" || s.hasOpenDeleteForTarget(ctx, projectID, target.ID, "", eng)) {
				return nil
			}
			return eng.Cloud.DeleteVMInProject(ctx, target.ID, projectID)
		}
		var primaryIfaceID string
		if !alreadyGone && releaseIP && hasFIP && fipRec.NeedsFIPReleaseCheck() {
			var err error
			primaryIfaceID, err = eng.PrimaryInterfaceIDForCleanup(ctx, target.ID)
			if err != nil {
				return errResult(err), true
			}
		}
		if err := deleteVM(); err != nil {
			if stderrors.Is(err, errDestroyAttemptReleaseConflict) {
				refreshedArgs := map[string]any{"vm_id": target.ID}
				if p := stringArg(args, "project_id"); p != "" {
					refreshedArgs["project_id"] = p
				}
				refreshed, rerr := s.planDestroyTargeted(ctx, refreshedArgs, target.ID, "")
				if rerr != nil {
					return errResult(rerr), true
				}
				if refreshed.Execute == nil {
					return refreshed.answer, refreshed.answerErr
				}
				preview := refreshed.Preview
				if refreshed.PreviewOf != nil {
					if preview, rerr = refreshed.PreviewOf(ctx); rerr != nil {
						return errResult(rerr), true
					}
				}
				out := map[string]any{"status": "confirmation_required"}
				for k, v := range preview {
					out[k] = v
				}
				markDestroyReleaseConflict(out)
				return toJSON(out), true
			}
			fields := map[string]any{"vm_id": target.ID, "cleanup_pending": true}
			if fipRec.FloatingIPID != "" {
				fields["floating_ip_id"] = fipRec.FloatingIPID
			}
			setRetainedFIPFields(fields, beforeDeleteRetained)
			var gone *clierrors.CLIError
			if stderrors.As(err, &gone) && gone.Code == clierrors.CodeVMNotFound {
				// Never treat DELETE 404 alone as confirmed deletion when the
				// project is known: require confirmation from the complete
				// project VM list before proceeding to floating IP release.
				if projectID == "" {
					alreadyGone = true
				} else if _, confirmedAbsent := eng.ListedVMInProject(ctx, projectID, target.ID); confirmedAbsent {
					alreadyGone = true
				} else {
					return s.destroyDelete404Unconfirmed(ctx, statePath, projectID, target, &fipRec, releaseIP && hasFIP, releaseIP, approvedLostSig, beforeDeleteRetained, args), true
				}
			} else if engine.IsNotDeletableYet(err) {
				if priorSig, ok := confirmedPreviewSig(ctx); ok && lostPreviewKey != "" {
					s.rememberPreviewSig(ctx, lostPreviewKey, priorSig)
				} else if lostPreviewKey != "" && approvedLostSig != "" {
					s.rememberPreviewSig(ctx, lostPreviewKey, approvedLostSig)
				}
				if len(previewBlocked) > 0 && lostPreviewKey != "" && lostOnlySig != "" {
					s.rememberDestroyLostBlocked(ctx, lostPreviewKey, lostOnlySig, previewBlocked)
				}
				// Cloud.ru refused the delete in the VM's state: the state it
				// reads in and the way out, as the CLI destroy (QA H1/H4,
				// #558), API_ERROR as docs/exit-codes.md has it (QA-6).
				releaseTool := "release_floating_ip"
				if !releaseIP {
					releaseTool = "" // the caller explicitly chose to keep the address
				} else if callerOf(ctx) != nil {
					releaseTool = "evo vpc fip-release"
				} else if s.served != nil && !s.served(releaseTool) {
					releaseTool = i18n.T("the Cloud.ru console", "консоль Cloud.ru")
				}
				refused := eng.RefusedVMDelete(ctx, &fipRec, err,
					i18n.T(" Nothing was deleted.", " Ничего не удалено."), s.checkVMHint(ctx, target.ID)+" "+destroyRetry(ctx, target.ID, args, false), releaseTool)
				fields["status"], fields["message"] = "not_deletable_yet", refused.Error()
				cloudText(fields, "message")
				return errAnswer(refused, fields), true
			} else {
				if priorSig, ok := confirmedPreviewSig(ctx); ok && lostPreviewKey != "" {
					s.rememberPreviewSig(ctx, lostPreviewKey, priorSig)
				} else if lostPreviewKey != "" && approvedLostSig != "" {
					s.rememberPreviewSig(ctx, lostPreviewKey, approvedLostSig)
				}
				if len(previewBlocked) > 0 && lostPreviewKey != "" && lostOnlySig != "" {
					s.rememberDestroyLostBlocked(ctx, lostPreviewKey, lostOnlySig, previewBlocked)
				}
				return errAnswer(fmt.Errorf(i18n.T("delete VM: %w", "удаление ВМ: %w"), err), fields), true
			}
		}
		approvedOnDisk := slices.Clone(approvedRequests)
		if len(previewBlocked) > 0 {
			for i := range approvedRequests {
				for _, b := range previewBlocked {
					if sameApprovedReceipt(approvedRequests[i], b) {
						approvedRequests[i].Conflict = true
						break
					}
				}
			}
		}
		if !alreadyGone {
			// The wait ends with the budget of an MCP call too (D69).
			waitCtx := ctx
			if left, capped := budgetLeft(ctx); capped {
				var cancel context.CancelFunc
				waitCtx, cancel = context.WithTimeout(ctx, left)
				defer cancel()
			}
			if gone, lastStatus, waitErr := eng.WaitVMGoneInProject(waitCtx, projectID, target.ID); !gone {
				if lostPreviewKey != "" && approvedLostSig != "" {
					s.rememberPreviewSig(ctx, lostPreviewKey, approvedLostSig)
					if len(previewBlocked) > 0 && lostOnlySig != "" {
						s.rememberDestroyLostBlocked(ctx, lostPreviewKey, lostOnlySig, previewBlocked)
					}
				}
				if waitErr != nil {
					return s.destroyUnconfirmedWithMessage(ctx, statePath, projectID, target, &fipRec, releaseIP && hasFIP, releaseIP, approvedLostSig, beforeDeleteRetained, args, waitErr.Error(), lastStatus), true
				}
				if callerErr(ctx) == nil && waitCtx.Err() != nil {
					// The budget ended the wait, not the cloud: the VM is
					// being deleted, the repeat waits for it again.
					return destroyDeleting(ctx, eng, statePath, projectID, target, lastStatus, &fipRec, releaseIP && hasFIP, releaseIP, approvedLostSig, beforeDeleteRetained, args)
				}
				// The delete was accepted, but the VM is still listed: its
				// floating IP stays attached and its ports may still serve.
				// The record stays (destroying, with the FIP) and nothing
				// else is released until a re-run sees the VM gone; the
				// answer is partial, not ok (release audit, A-005, L-11).
				return s.destroyUnconfirmed(ctx, statePath, projectID, target, lastStatus, &fipRec, releaseIP && hasFIP, releaseIP, approvedLostSig, beforeDeleteRetained, args), true
			}
		}

		// The VM is confirmed gone in the cloud: now any preview-by-name pin
		// for this VM ID can be released. Failed, unconfirmed or in-progress
		// deletes keep the pin intact.
		if vmID != "" {
			s.clearDestroyPinByID(projectID, target.ID)
		}
		// The floating IP first, as the CLI destroy does: it stays attached until
		// the VM is gone. Only then the record goes — dropping it before a failed
		// release left the FIP billed with no trace (QA r3 R1).
		msg := i18n.T("VM deleted", "ВМ удалена")
		if alreadyGone {
			msg = i18n.T("VM already deleted (not found in the cloud)",
				"ВМ уже удалена (в облаке не найдена)")
		}
		var keptFIPDetail string
		var keptParts []string
		execBounds, execCands := retainedCheck.Deduplicated()
		if keptFIP != "" {
			keptParts = append(keptParts, i18n.Tf("kept: %s — %s", "сохранён: %s — %s", addrLabel(keptFIP, keptFIPID), keptWhy))
		}
		if !releaseIP && !onlyRuleReceipts && keptFIP == "" && identifyErr == nil {
			var keptList []*provision.FloatingIP
			if fipRec.FloatingIPID != "" {
				keptList = append(keptList, &provision.FloatingIP{
					ID:        fipRec.FloatingIPID,
					IPAddress: fipRec.VMIP,
				})
			} else if engine.RecordedExternalIP(fipRec.VMIP) && !retainedPreviewHasExternalIP(retainedCheck, fipRec.VMIP) {
				keptList = append(keptList, &provision.FloatingIP{IPAddress: fipRec.VMIP})
			}
			keptList = append(keptList, execBounds...)
			keptList = engine.DedupFloatingIPs(keptList)
			if len(keptList) > 0 {
				keptParts = append(keptParts, i18n.T("kept (release_ip=false): ",
					"сохранён (release_ip=false, в команде — --release-ip=false): ")+addrLabels(keptList))
			}
		} else if len(execBounds) > 0 {
			keptParts = append(keptParts, i18n.Tf("kept: %s — %s", "сохранён: %s — %s", addrLabels(execBounds), keptWhy))
		}
		hasConfirmedKept := len(keptParts) > 0
		if len(execCands) > 0 {
			keptParts = append(keptParts, i18n.T("may remain (VM binding unconfirmed): ", "возможно, остался (привязка к ВМ не подтверждена): ")+
				addrLabels(execCands))
		}
		if retainedCheck.Err != nil {
			keptParts = append(keptParts, i18n.Tf("unconfirmed: could not check floating IPs (%s)",
				"не подтверждено: не удалось проверить floating IP (%s)", quoteCloud(retainedCheck.Err.Error())))
		}
		if len(keptParts) > 0 {
			keptFIPDetail = strings.Join(keptParts, "; ")
		}
		if hasConfirmedKept {
			if releaseIP {
				msg += i18n.T("; floating IP kept (see floating_ip) — ask the person whether to release it",
					"; floating IP сохранён (см. floating_ip). Спросите человека, освобождать ли его")
			} else {
				msg += i18n.T("; floating IP kept (release_ip=false; see floating_ip)",
					"; floating IP сохранён (release_ip=false; см. floating_ip)")
			}
		}
		fipLeft := false
		fipDeleting := false
		var warnings []string
		if len(retainedCheck.AllCandidates()) > 0 {
			warnings = append(warnings, i18n.T("a floating IP in this project has an unconfirmed VM binding and may remain billed (see floating_ip)",
				"у floating IP в этом проекте не подтверждена привязка к ВМ; он может остаться платным (см. floating_ip)"))
			msg += i18n.T("; WARNING: floating IP binding could not be confirmed (see floating_ip and warning)",
				"; ВНИМАНИЕ: привязку floating IP не удалось подтвердить (см. floating_ip и warning)")
		} else if retainedCheck.Err != nil {
			warnings = append(warnings, i18n.T("could not check floating IPs before VM deletion; an address may remain billed (see floating_ip)",
				"не удалось проверить floating IP до удаления ВМ; адрес может остаться платным (см. floating_ip)"))
			msg += i18n.T("; WARNING: could not check floating IPs (see floating_ip and warning)",
				"; ВНИМАНИЕ: не удалось проверить floating IP (см. floating_ip и warning)")
		}
		if !releaseIP && fipRec.LegacyFloatingIPPending && identifyErr != nil {
			// Keeping an address does not settle a contradicted local decision.
			warnings = append(warnings, identifyErr.Error())
			msg += i18n.T("; floating IP cleanup decision is unresolved (see warning)",
				"; решение об уборке floating IP не урегулировано (см. warning)")
		}
		var releasedFIP, releasedFIPID string
		var releasedIDs []string
		var postListFIPS []*provision.FloatingIP
		var postListErr error
		var postListChecked bool
		var fipListPending bool
		if releaseIP && hasFIP {
			ferr := identifyErr
			if ferr == nil && preDeleteFIPConflictErr != nil {
				ferr = preDeleteFIPConflictErr
			}
			alreadyReleasedInBound := false
			if ferr == nil && s.projectBound && alreadyGone && fipRec.FloatingIPID != "" {
				// Under --allow-project, verify the recorded floating IP belongs
				// to the allowed project before issuing DELETE /floating-ips/{id}.
				fips, lerr := eng.Cloud.ListFloatingIPs(pager.InventoryRead(ctx), projectID)
				postListFIPS, postListErr, postListChecked = fips, lerr, true
				if lerr != nil {
					ferr = lerr
				} else {
					inProject := false
					for _, f := range fips {
						if f != nil && sameResourceID(f.ID, fipRec.FloatingIPID) {
							inProject = true
							break
						}
					}
					if !inProject {
						if _, gerr := provision.ReadFloatingIPForCleanup(ctx, eng.Cloud, fipRec.FloatingIPID); floatingip.ServiceNotFound(gerr) {
							alreadyReleasedInBound = true
						} else {
							ferr = clierrors.New(clierrors.CodeAPIError,
								i18n.T("could not verify that the recorded floating IP belongs to the allowed project; nothing was released",
									"не удалось подтвердить принадлежность сохранённого floating IP разрешённому проекту; адрес не освобождён"),
								i18n.T("Check the floating IP in the allowed project and retry destroy.",
									"Проверьте floating IP в разрешённом проекте и повторите destroy."))
						}
					}
				}
			}
			keepExternal := false
			var provWhy string
			if ferr == nil && !primaryReleaseApproved && (primaryDecision.Action == engine.DestroyFIPKeep || priorPrimaryAct == engine.DestroyFIPKeep) {
				keepExternal = true
				provWhy = firstNonEmptyStr(primaryDecision.Reason, i18n.T("preview kept the floating IP", "превью сохранило floating IP"))
			}
			if ferr == nil && !alreadyReleasedInBound && !keepExternal && (fipRec.FloatingIPID != "" || fipRec.FloatingIPConflict) {
				keepExternal, provWhy, ferr = eng.CheckRecordedFIPProvenance(ctx, &fipRec, explicitRelease, trackedRequests...)
			}
			if ferr == nil && keepExternal {
				if provWhy != "" {
					keptFIP = firstNonEmptyStr(fipRec.VMIP, fipRec.FloatingIPID)
					keptWhy = provWhy
					keptParts = append(keptParts, i18n.Tf("kept: %s — %s", "сохранён: %s — %s", keptFIP, keptWhy))
					keptFIPDetail = strings.Join(keptParts, "; ")
					baseRetained = baseRetained.Merge(engine.PriorRetainedFIP{Retained: true, IDs: []string{fipRec.FloatingIPID}})
					msg += i18n.T("; floating IP kept (see floating_ip) — ask the person whether to release it",
						"; floating IP сохранён (см. floating_ip). Спросите человека, освобождать ли его")
				}
			} else if ferr == nil && !alreadyReleasedInBound {
				if alreadyGone && fipRec.Status != "destroying" {
					fipRec.Status = "destroying"
				}
				releaseCtx := ctx
				if !primaryReleaseApproved {
					releaseCtx = engine.WithBlockFIPDelete(ctx)
				}
				ferr = eng.ReleaseFloatingIP(releaseCtx, &fipRec, primaryIfaceID)
			}
			if ferr != nil {
				fipLeft = true
				fipDeleting = engine.IsFloatingIPDeleting(ferr)
				warnings = append(warnings, i18n.Tf("release of floating IP %q is unconfirmed; if it was NOT released, charges may continue (%v)",
					"освобождение floating IP %q не подтверждено, начисления могут продолжаться (%v)", firstNonEmptyStr(fipRec.VMIP, fipRec.FloatingIPID, targetAddrs.FirstExternalIP()), ferr))
				msg += i18n.T("; WARNING: floating IP release is unconfirmed; if it was NOT released, charges may continue (see warning)",
					"; ВНИМАНИЕ: освобождение floating IP не подтверждено, начисления могут продолжаться (см. warning)")
			} else if !keepExternal && fipRec.FloatingIPID != "" {
				releasedFIP = firstNonEmptyStr(fipRec.VMIP, fipRec.FloatingIPID)
				releasedFIPID = fipRec.FloatingIPID
				releasedIDs = append(releasedIDs, fipRec.FloatingIPID)
				msg += i18n.T("; released floating IP (see released_floating_ip)",
					"; освобождён floating IP (см. released_floating_ip)")
			}
		}
		if alreadyGone && !onlyRuleReceipts && releaseIP && !postListChecked && (fipRec.FloatingIPID != "" || priorRetainedFIP.Unknown) {
			postListFIPS, postListErr = listFIPs()
			postListChecked = true
			if postListErr != nil {
				fipListPending = true
				warnings = append(warnings, i18n.Tf("could not check floating IPs (%v); an address may remain billed",
					"не удалось проверить floating IP (%v); адрес может оставаться платным", postListErr))
				msg += i18n.T("; WARNING: could not check floating IPs (see warning)",
					"; ВНИМАНИЕ: не удалось проверить floating IP (см. warning)")
			}
		}
		// An unresolved create stays on the deployment until its own address is gone.
		var lostReleased, lostMissing, unconfirmedIDs []string
		var extraPending, extraDeleting, extraBlocked, extraUnapproved bool
		approvedAfterRelease := slices.Clone(approvedOnDisk)
		if releaseIP {
			scoped := fipRec
			scoped.VMName = firstNonEmptyStr(fipRec.VMName, target.Name)
			if scoped.FloatingIPID == "" && scoped.FloatingIPConflict {
				scoped.FloatingIPID = scoped.PendingFloatingIPID
			}
			rel, miss, afterApproved, ids, unapproved, lerr := releaseTargetAddresses(ctx, eng, scoped, projectID, approvedRequests, approvedOnDisk)
			approvedAfterRelease = afterApproved
			unconfirmedIDs = ids
			extraUnapproved = unapproved
			for _, m := range rel {
				lostReleased = append(lostReleased, m.Name)
				if m.ID != "" {
					releasedIDs = append(releasedIDs, m.ID)
				}
			}
			if len(lostReleased) == 1 {
				msg += i18n.T("; released floating IP requested with no answer from the cloud (see lost_floating_ips_released)",
					"; освобождён floating IP, запрошенный ранее без ответа облака (см. lost_floating_ips_released)")
			} else if len(lostReleased) > 1 {
				msg += i18n.T("; released floating IPs requested with no answer from the cloud (see lost_floating_ips_released)",
					"; освобождены floating IP, запрошенные ранее без ответа облака (см. lost_floating_ips_released)")
			}
			for _, m := range miss {
				lostMissing = append(lostMissing, m.Name)
				msg += i18n.Tf("; floating IP requested %s with no answer is not listed (see lost_floating_ips_not_found). The receipt was kept. Check the request and address ID in the cloud before deciding whether to release it",
					"; floating IP, запрошенный %s без ответа облака, в списке не найден (см. lost_floating_ips_not_found). Квитанция сохранена. Перед решением об освобождении сверьте запрос и ID адреса в облаке",
					m.RequestedAt.UTC().Format(time.RFC3339))
			}
			if lerr != nil {
				extraPending = true
				extraDeleting = floatingip.IsDeleting(lerr)
				extraBlocked = floatingip.IsConflict(lerr)
				warnings = append(warnings, i18n.Tf("cleanup of the floating IPs requested with no answer is unconfirmed (%v)",
					"уборка floating IP, запрошенных без ответа облака, не подтверждена (%v)", lerr))
				msg += i18n.T("; cleanup of the floating IPs requested with no answer is unconfirmed (see warning)",
					"; уборка floating IP, запрошенных без ответа облака, не подтверждена (см. warning)")
			}
		}

		if alreadyGone && !onlyRuleReceipts && releaseIP && postListChecked && postListErr == nil {
			postCheck := engine.PostDeleteRetainedFloatingIPs(target.ID, firstNonEmptyStr(fipRec.VMName, target.Name), postListFIPS, releasedIDs, func(name string) bool {
				return eng.ReconciledUnboundFloatingIP(&fipRec, trackedRequests, name)
			})
			if postCheck.Retained {
				retainedCheck.Candidates = append(retainedCheck.Candidates, postCheck.Candidates...)
				retainedCheck.Unknown = retainedCheck.Unknown || postCheck.Unknown
				retainedCheck.Retained = true
				if retainedCheck.Candidate == nil && len(retainedCheck.Candidates) > 0 {
					retainedCheck.Candidate = retainedCheck.Candidates[0]
				}
				baseRetained = baseRetained.Merge(postCheck.ToPrior())
				postCandDetail := i18n.T("may remain (VM binding unconfirmed): ", "возможно, остался (привязка к ВМ не подтверждена): ") + addrLabels(postCheck.Candidates)
				if keptFIPDetail != "" {
					keptFIPDetail += "; " + postCandDetail
				} else {
					keptFIPDetail = postCandDetail
				}
				warnings = append(warnings, i18n.T("a floating IP in this project has an unconfirmed VM binding and may remain billed (see floating_ip)",
					"у floating IP в этом проекте не подтверждена привязка к ВМ; он может остаться платным (см. floating_ip)"))
				msg += i18n.T("; WARNING: floating IP binding could not be confirmed (see floating_ip and warning)",
					"; ВНИМАНИЕ: привязку floating IP не удалось подтвердить (см. floating_ip и warning)")
			}
		}

		// Local state: delete the port rules the deployment created (the same
		// code as the CLI destroy) and drop the record — unless its FIP is still
		// billed or floating IP inventory could not be confirmed: then it stays
		// "destroying" with the FIP, for the next destroy.
		var confirmedGonePriorIDs []string
		if !onlyRuleReceipts && releaseIP && priorRetainedFIP.Retained && len(priorRetainedFIP.IDs) > 0 {
			for _, fipID := range priorRetainedFIP.UnresolvedExcluding(releasedIDs...).IDs {
				gone, gerr := floatingip.Gone(ctx, eng.Cloud, fipID)
				if gerr == nil && gone {
					confirmedGonePriorIDs = append(confirmedGonePriorIDs, fipID)
				}
			}
		}
		excludedPriorIDs := releasedIDs
		if len(confirmedGonePriorIDs) > 0 {
			excludedPriorIDs = append(slices.Clone(releasedIDs), confirmedGonePriorIDs...)
		}
		var rules sgrules.CloseResult
		var receiptPending bool
		var nextLostSig string
		var lockedUnapproved bool
		var lockedUnconfirmedIDs []string
		var unknownCleared bool
		priorLeft := priorRetainedFIP.UnresolvedExcluding(excludedPriorIDs...)
		finalRetained := baseRetained.Merge(priorLeft)
		computeFinalRetained := func(hasReceiptPending bool) (engine.PriorRetainedFIP, engine.PriorRetainedFIP, bool) {
			left := priorRetainedFIP.UnresolvedExcluding(excludedPriorIDs...)
			canClear := alreadyGone && !onlyRuleReceipts && releaseIP && !fipLeft && !extraPending && !hasReceiptPending && !fipListPending && !keptFIPUnconfirmed && identifyErr == nil && postListChecked &&
				!baseRetained.Retained &&
				engine.PriorUnknownClearedByList(target.ID, postListFIPS, postListErr, excludedPriorIDs...)
			left, cleared := left.ClearUnknown(canClear)
			return left, baseRetained.Merge(left), cleared
		}
		stateErr := state.Update(statePath, stateLockWait, func(sf *state.File) error {
			nextLostSig = ""
			lockedUnapproved = false
			lockedUnconfirmedIDs = nil
			// release_ip=false cannot settle a previous create or its receipt.
			// Re-read under the lock before retiring the deployment.
			legacyPending := fipRec.LegacyFloatingIPPending
			var ids []string
			for _, d := range sf.Deployments {
				if sameResourceID(d.VMID, target.ID) {
					if err := eng.CheckDestroyReceipt(sf, &d, projectID); err != nil {
						return err
					}
					ids = append(ids, d.ID)
					if d.LegacyFloatingIPPending {
						legacyPending = true
					}
					if fipRec.ID == d.ID && (legacyPending || !releaseIP && d.Status == "destroying") {
						d.LegacyFloatingIPPending = d.LegacyFloatingIPPending || legacyPending
						legacyPending = d.LegacyFloatingIPPending || eng.HasUnresolvedLegacyFloatingIP(&d)
					}
				}
			}
			if len(labeled) > 0 || uncheckedErr != nil {
				// A VM deleted from another directory can have labelled rules
				// without any local record. Store their IDs before the first
				// rule DELETE, so even an interrupted readback is retryable.
				if len(ids) == 0 {
					if sf.FindDeployment(target.ID) != nil {
						return ambiguousCleanupTarget()
					}
					sf.UpsertDeployment(state.DeploymentRecord{ID: target.ID, VMID: target.ID, VMName: target.Name, ProjectID: projectID, CreatedBy: eng.Maker(), Status: "destroyed", CreatedAt: clock.Now()})
					ids = append(ids, target.ID)
				}
				sgrules.TrackLabeled(sf, sf.FindDeployment(ids[0]), labeled)
			}
			if uncheckedErr != nil {
				for _, id := range ids {
					sf.FindDeployment(id).NoteRuleScan(projectID, eng.Maker())
				}
			}
			if len(labeled) > 0 || uncheckedErr != nil {
				if err := state.Write(statePath, sf); err != nil {
					return err
				}
			}
			diskMarks := floatingip.Of(sf, projectID, firstNonEmptyStr(fipRec.VMName, target.Name), target.ID)
			receiptPending = legacyPending || stateHasUnresolvedDestroyAddressReceipts(sf, projectID, target.ID, eng) || len(diskMarks) > 0
			priorLeft, finalRetained, unknownCleared = computeFinalRetained(receiptPending)
			for _, id := range ids {
				rules.Add(sgrules.Close(ctx, eng.Cloud, sf, id, projectID, eng.Maker()))
			}
			if matchedAttempt != nil {
				sf.ForgetDeployAttempt(matchedAttempt.Description)
			}
			if fipLeft || extraPending || receiptPending || (len(ids) > 0 && (fipListPending || (alreadyGone && finalRetained.Unknown))) {
				rec := state.DeploymentRecord{ID: target.ID, VMID: target.ID, VMName: target.Name, ProjectID: projectID, CreatedAt: clock.Now()}
				if matchedAttempt != nil && matchedAttempt.CreatedBy != nil {
					rec.CreatedBy = matchedAttempt.CreatedBy
				}
				for _, d := range sf.Deployments {
					if sameResourceID(d.VMID, target.ID) {
						rec = d
						break
					}
				}
				rec.Status = "destroying"
				rec.LegacyFloatingIPPending = legacyPending || rec.LegacyFloatingIPPending
				rec.FloatingIPID = firstNonEmptyStr(fipRec.FloatingIPID, rec.FloatingIPID)
				rec.PendingFloatingIPID = firstNonEmptyStr(fipRec.PendingFloatingIPID, rec.PendingFloatingIPID)
				rec.FloatingIPConflict = rec.FloatingIPConflict || fipRec.FloatingIPConflict
				rec.FloatingIPUnconfirmed = rec.FloatingIPUnconfirmed || fipRec.FloatingIPUnconfirmed
				rec.VMIP = firstNonEmptyStr(fipRec.VMIP, rec.VMIP)
				rec.UpdatedAt = clock.Now()
				sf.UpsertDeployment(rec)
				// Re-verify disk receipts under the state lock against only the
				// preview-approved set (adjusted for this call's own confirmed
				// changes) so a receipt added or modified after releaseTargetAddresses
				// is never folded into the next approved signature.
				diskApproved, diskUnapproved := partitionExactApprovedMarks(approvedAfterRelease, diskMarks)
				if len(diskUnapproved) > 0 && eng.CheckDestroyReceipt(sf, &rec, projectID) == nil {
					lockedUnapproved = true
					if releaseIP {
						lockedUnconfirmedIDs = floatingip.ReceiptIDs(diskMarks)
					}
				}
				nextPrimary := approvedPrimary
				if rec.FloatingIPConflict || !primaryReleaseApproved {
					if nextPrimary.Action != engine.DestroyFIPKeep {
						nextPrimary.Action = engine.DestroyFIPConflict
					}
					nextPrimary.ID = firstNonEmptyStr(rec.FloatingIPID, rec.PendingFloatingIPID, nextPrimary.ID)
				}
				nextLostSig = destroyTargetPreviewSig(diskApproved, nextPrimary)
				if nextLostSig != "" {
					sf.SetDestroyLostApproval(projectID, target.ID, releaseIP, nextLostSig)
				}
				return nil
			}
			for _, id := range ids {
				if !manualOnly && uncheckedErr == nil {
					sgrules.FinishRuleScan(sf.FindDeployment(id))
				}
				sgrules.Retire(sf, id)
			}
			sf.ClearDestroyLostApproval(projectID, target.ID)
			return nil
		})
		if stateErr == nil && releaseIP && lockedUnapproved {
			if !extraUnapproved {
				extraUnapproved = true
				extraPending = true
				unapprovedErr := unapprovedDestroyReceiptsError()
				warnings = append(warnings, i18n.Tf("cleanup of the floating IPs requested with no answer is unconfirmed (%v)",
					"уборка floating IP, запрошенных без ответа облака, не подтверждена (%v)", unapprovedErr))
				msg += i18n.T("; cleanup of the floating IPs requested with no answer is unconfirmed (see warning)",
					"; уборка floating IP, запрошенных без ответа облака, не подтверждена (см. warning)")
			}
			for _, id := range lockedUnconfirmedIDs {
				if !slices.Contains(unconfirmedIDs, id) {
					unconfirmedIDs = append(unconfirmedIDs, id)
				}
			}
		}
		if (fipLeft || extraPending || receiptPending) && nextLostSig == "" {
			nextLostSig = approvedLostSig
		}
		if nextLostSig != "" && lostPreviewKey != "" {
			// Re-anchor the approved receipt snapshot across partial retries so
			// newly arrived or modified receipts require a fresh preview.
			s.rememberPreviewSig(ctx, lostPreviewKey, nextLostSig)
		}

		if stateErr != nil {
			unknownCleared = false
			priorLeft = priorRetainedFIP.UnresolvedExcluding(excludedPriorIDs...)
			finalRetained = baseRetained.Merge(priorLeft)
		}
		if keptFIPDetail == "" && priorLeft.Retained {
			if releaseIP {
				if len(priorLeft.IDs) > 0 {
					keptFIPDetail = i18n.Tf("may remain (observed on earlier delete attempt): %s",
						"возможно, остался (обнаружен на предыдущей попытке удаления): %s", quoteIDList(priorLeft.IDs))
				} else {
					keptFIPDetail = i18n.T("may remain: floating IP observed on earlier delete attempt (not released automatically)",
						"возможно, остался: floating IP обнаружен на предыдущей попытке удаления (не освобождается автоматически)")
				}
				msg += i18n.T("; floating IP observed earlier may remain billed (see floating_ip)",
					"; ранее обнаруженный floating IP может оставаться платным (см. floating_ip)")
			} else {
				if len(priorLeft.IDs) > 0 {
					keptFIPDetail = i18n.Tf("kept (release_ip=false; observed on earlier delete attempt): %s",
						"сохранён (release_ip=false; обнаружен на предыдущей попытке удаления): %s", quoteIDList(priorLeft.IDs))
				} else {
					keptFIPDetail = i18n.T("kept (release_ip=false; observed on earlier delete attempt)",
						"сохранён (release_ip=false; обнаружен на предыдущей попытке удаления)")
				}
				msg += i18n.T("; floating IP kept (release_ip=false; see floating_ip)",
					"; floating IP сохранён (release_ip=false; см. floating_ip)")
			}
		}
		out := map[string]any{
			"status":     "ok",
			"deleted_vm": target.ID,
			"name":       target.Name,
		}
		if keptFIPDetail != "" {
			out["floating_ip"] = keptFIPDetail
		}
		if releasedFIP != "" {
			out["released_floating_ip"] = releasedFIP
		}
		if releasedFIPID != "" {
			out["released_floating_ip_id"] = releasedFIPID
		}
		if len(excludedPriorIDs) > 0 {
			out[releasedFloatingIPIDsField] = excludedPriorIDs
		}
		if len(warnings) > 0 {
			out["warning"] = strings.Join(warnings, "; ")
		}
		appendSentence := func(s string) {
			if s == "" {
				return
			}
			msg = strings.TrimRight(msg, ".") + ". " + s
		}
		if receiptPending {
			hint := receiptHint(ctx)
			out["hint"] = hint
			appendSentence(hint)
		}
		if fipLeft {
			if id := firstNonEmptyStr(fipRec.FloatingIPID, fipRec.PendingFloatingIPID); id != "" {
				out["floating_ip_id"] = id
				if stateErr == nil {
					appendSentence(i18n.T("The deployment record keeps this address ID for the next cleanup attempt",
						"ID этого адреса сохранён в записи развёртывания для следующей попытки уборки"))
				}
			}
		}
		setRetainedFIPFields(out, finalRetained)
		if sc := stackDestroyCleanupOf(ctx); sc != nil {
			sc.final = finalRetained
			sc.hasFinal = true
		}
		if unknownCleared {
			out[unknownRetainedFIPClearedField] = true
		}
		// Align cleanup_pending with Engine.Destroy: any unconfirmed or
		// non-deliberate residual floating IP sets cleanup_pending=true, while
		// an explicit release_ip=false keep with confirmed ownership and no
		// unconfirmed/ambiguous remainder does not mark cleanup_pending.
		deliberateKeepOnly := !releaseIP &&
			!keptFIPUnconfirmed &&
			identifyErr == nil &&
			len(retainedCheck.AllCandidates()) == 0 &&
			retainedCheck.Err == nil &&
			!retainedCheck.Unknown &&
			!priorLeft.Unknown &&
			!finalRetained.Unknown
		residualFIPPending := finalRetained.Retained && !deliberateKeepOnly
		otherPending := fipLeft || extraPending || receiptPending || fipListPending || (alreadyGone && finalRetained.Unknown) || stateErr != nil || uncheckedErr != nil || len(lostMissing) > 0
		cleanupPending := otherPending || len(rules.Failed) > 0
		if cleanupPending || keptFIPUnconfirmed || residualFIPPending {
			out["cleanup_pending"] = true
			out["vm_id"] = target.ID
			if !cleanupPending && finalRetained.Retained {
				out[retainedFIPOnlyCleanupField] = true
			}
		} else {
			out["cleanup_pending"] = false
		}
		if rules.NeedsManualCheck() || (fipLeft && (fipRec.FloatingIPConflict || fipDeleting)) || (extraPending && (extraDeleting || extraBlocked || extraUnapproved)) {
			out["status"] = "partial"
		} else if alreadyGone {
			out["status"] = "already_deleted"
		}
		if len(lostReleased) > 0 {
			out["lost_floating_ips_released"] = lostReleased
		}
		if len(lostMissing) > 0 {
			out["lost_floating_ips_not_found"] = lostMissing
		}
		if len(unconfirmedIDs) > 0 {
			out["lost_floating_ip_ids_unconfirmed"] = unconfirmedIDs
		}
		if len(rules.Closed) > 0 {
			msg += closedPortsMessage(rules.Closed)
		}
		if len(rules.Failed) > 0 {
			msg += i18n.T("; WARNING: could not delete some port rules (see security_group_rules)",
				"; ВНИМАНИЕ: не удалось удалить часть правил портов (см. security_group_rules)")
		}
		if len(rules.Failed) > 0 || uncheckedErr != nil || fipLeft || extraPending || fipListPending {
			retry := destroyRetry(ctx, target.ID, args, s.projectBound)
			appendCleanupHint(out, rules.CleanupHint(retry, otherPending))
			appendSentence(i18n.T("See hint for the next step.", "Следующий шаг — в поле hint."))
		}
		if !rules.Empty() {
			out["security_group_rules"] = rules
		}
		if uncheckedErr != nil {
			msg += i18n.Tf("; the rules labelled for this VM were not all checked (%s)", "; не удалось проверить все правила с меткой этой ВМ (%s)", clierrors.Reason(uncheckedErr))
			out["labelled_rules_unchecked"] = clierrors.Reason(uncheckedErr)
		}
		if stateErr != nil {
			// The VM is gone; only the local bookkeeping is stale. Say so rather
			// than leave port rules open without a word.
			msg += i18n.Tf("; WARNING: the local state was not updated (%v); ask the person to check the original state directory and verify which port rules still belong to this deployment before any further removal",
				"; ВНИМАНИЕ: локальное состояние не обновлено (%v). Попросите человека проверить исходный каталог состояния и принадлежность оставшихся правил портов этому развёртыванию перед их удалением", stateErr)
		}
		out["message"] = msg
		return toJSON(out), false
	}
	return plan, nil
}

func unverifiedDestroyFIP(releaseIP bool, err error) string {
	if releaseIP {
		return i18n.Tf("unknown: could not verify floating IP (%s); it will not be released automatically and may remain billed",
			"неизвестно: не удалось проверить floating IP (%s); адрес не будет освобождён автоматически и может остаться платным", quoteCloud(err.Error()))
	}
	return i18n.Tf("unknown: could not verify floating IP (%s); if this VM has one, it will be kept (release_ip=false) and may remain billed",
		"неизвестно: не удалось проверить floating IP (%s); если у ВМ есть адрес, он будет сохранён (release_ip=false, в команде — --release-ip=false) и может остаться платным", quoteCloud(err.Error()))
}

func boundHasExternalIP(bounds []*provision.FloatingIP, ip string) bool {
	for _, b := range bounds {
		if b != nil && strings.TrimSpace(b.ID) != "" && provision.SameExternalIP(b.IPAddress, ip) {
			return true
		}
	}
	return false
}

func retainedPreviewHasExternalIP(check engine.RetainedFloatingIPCheck, ip string) bool {
	bounds, cands := check.Deduplicated()
	for _, f := range bounds {
		if provision.SameExternalIP(f.IPAddress, ip) {
			return true
		}
	}
	for _, f := range cands {
		if provision.SameExternalIP(f.IPAddress, ip) {
			return true
		}
	}
	return false
}

func applyRetainedFIPPreview(preview map[string]any, releaseIP bool, check engine.RetainedFloatingIPCheck, priorRetained engine.PriorRetainedFIP, hasPrimaryFIP, afterIdentifyErr bool, lost []engine.DestroyLostFIPPreview) {
	bounds, cands := check.Deduplicated()
	// A receipt can be the only named address in the preview. Keep its
	// decision and append only other addresses found on the VM.
	if !afterIdentifyErr && len(lost) > 0 {
		shown := func(f *provision.FloatingIP) bool {
			return f.ID != "" && slices.ContainsFunc(lost, func(item engine.DestroyLostFIPPreview) bool {
				return sameResourceID(item.ID, f.ID)
			})
		}
		bounds = slices.DeleteFunc(bounds, shown)
		cands = slices.DeleteFunc(cands, shown)
	}
	var parts []string
	if len(bounds) > 0 {
		if releaseIP {
			parts = append(parts, i18n.T("will be kept (not released automatically): ",
				"будет сохранён (не освобождается автоматически): ")+addrLabels(bounds))
		} else {
			parts = append(parts, i18n.T("will be kept (release_ip=false): ",
				"будет сохранён (release_ip=false, в команде — --release-ip=false): ")+addrLabels(bounds))
		}
		if tgt, _ := preview["target"].(map[string]any); tgt != nil && bounds[0].IPAddress != "" {
			if curIP, _ := tgt["public_ip"].(string); curIP == "" || !engine.RecordedExternalIP(curIP) {
				tgt["public_ip"] = bounds[0].IPAddress
			}
		}
	}
	if len(cands) > 0 {
		if releaseIP {
			parts = append(parts, i18n.T("may remain (VM binding unconfirmed; not released automatically): ",
				"возможно, останется (привязка к ВМ не подтверждена; не освобождается автоматически): ")+addrLabels(cands))
		} else {
			parts = append(parts, i18n.T("may be kept (release_ip=false, VM binding unconfirmed): ",
				"возможно, будет сохранён (release_ip=false, в команде — --release-ip=false; привязка к ВМ не подтверждена): ")+addrLabels(cands))
		}
	}
	if check.Err != nil {
		if releaseIP {
			parts = append(parts, i18n.Tf("unknown: could not check floating IPs (%s); if this VM has one, it will not be released automatically and may remain billed",
				"неизвестно: не удалось проверить floating IP (%s); если у ВМ есть адрес, он не будет освобождён автоматически и может остаться платным", quoteCloud(check.Err.Error())))
		} else {
			parts = append(parts, i18n.Tf("unknown: could not check floating IPs (%s); if this VM has one, it will be kept (release_ip=false)",
				"неизвестно: не удалось проверить floating IP (%s); если у ВМ есть адрес, он будет сохранён (release_ip=false, в команде — --release-ip=false)", quoteCloud(check.Err.Error())))
		}
	}
	if len(parts) == 0 && priorRetained.Retained {
		if releaseIP {
			if len(priorRetained.IDs) > 0 {
				parts = append(parts, i18n.Tf("may remain: floating IP %s observed on earlier delete attempt (not released automatically)",
					"возможно, останется: floating IP %s обнаружен на предыдущей попытке удаления (не освобождается автоматически)", quoteIDList(priorRetained.IDs)))
			} else {
				parts = append(parts, i18n.T("may remain: floating IP observed on earlier delete attempt (not released automatically)",
					"возможно, останется: floating IP обнаружен на предыдущей попытке удаления (не освобождается автоматически)"))
			}
		} else if !hasPrimaryFIP {
			if len(priorRetained.IDs) > 0 {
				parts = append(parts, i18n.Tf("will be kept (release_ip=false): %s observed on earlier delete attempt",
					"будет сохранён (release_ip=false, в команде — --release-ip=false): %s обнаружен на предыдущей попытке удаления", quoteIDList(priorRetained.IDs)))
			} else {
				parts = append(parts, i18n.T("will be kept (release_ip=false): observed on earlier delete attempt",
					"будет сохранён (release_ip=false, в команде — --release-ip=false): обнаружен на предыдущей попытке удаления"))
			}
		}
	}
	extra := strings.Join(parts, "; ")
	if extra == "" {
		return
	}
	if hasPrimaryFIP || len(lost) > 0 {
		if existing, _ := preview["floating_ip"].(string); existing != "" {
			if afterIdentifyErr {
				preview["floating_ip"] = existing + "; " + extra
			} else {
				preview["floating_ip"] = existing + "; " + i18n.T("additional floating IP ", "дополнительный floating IP ") + extra
			}
			return
		}
	}
	preview["floating_ip"] = extra
}

func setRetainedFIPFields(fields map[string]any, retained engine.PriorRetainedFIP) {
	if !retained.Retained {
		return
	}
	fields[floatingIPRetainedField] = true
	if len(retained.IDs) > 0 {
		fields[retainedFloatingIPIDsField] = retained.IDs
	}
	if retained.Unknown || len(retained.IDs) == 0 {
		fields[retainedFloatingIPUnknownField] = true
	}
}

func addrLabels(fips []*provision.FloatingIP) string {
	dedup := engine.DedupFloatingIPs(fips)
	parts := make([]string, 0, len(dedup))
	for _, f := range dedup {
		if lbl := addrLabel(f.IPAddress, f.ID); lbl != "" {
			parts = append(parts, lbl)
		}
	}
	return strings.Join(parts, ", ")
}

func quoteIDList(ids []string) string {
	parts := make([]string, 0, len(ids))
	for _, id := range ids {
		if id = strings.TrimSpace(id); id != "" {
			parts = append(parts, quoteCloud(id))
		}
	}
	return strings.Join(parts, ", ")
}

// closedPortsMessage formats closed port labels for an unmarked destroy
// message without embedding raw VM IDs from labelled rules ("80 (vm <uuid>)"):
// the VM ID stays in deleted_vm and security_group_rules under _untrusted.
func closedPortsMessage(closed []string) string {
	ports := make([]string, 0, len(closed))
	hasVM := false
	for _, entry := range closed {
		if port, _, cut := strings.Cut(entry, " (vm "); cut {
			ports = append(ports, port)
			hasVM = true
		} else {
			ports = append(ports, entry)
		}
	}
	msg := i18n.T("; closed ports ", "; закрыты порты ") + strings.Join(ports, ",")
	if hasVM {
		msg += i18n.T(" (see deleted_vm)", " (см. deleted_vm)")
	}
	return msg
}

// Called under the state lock after membership and approval. Read again
// because checkpointTargetAddress may just have saved a new address ID.
func pinLegacyDestroyProject(path, vmID, project string) error {
	sf, err := state.Read(path)
	if err != nil {
		return err
	}
	changed := false
	for i := range sf.Deployments {
		d := &sf.Deployments[i]
		if sameResourceID(d.VMID, vmID) && d.ProjectID == "" && d.CleanupProjectID == "" {
			d.CleanupProjectID = project
			changed = true
		}
	}
	if changed {
		return state.Write(path, sf)
	}
	return nil
}

type destroyAttemptReleaseConflictErr struct{}

func (destroyAttemptReleaseConflictErr) Error() string {
	return i18n.T("deploy attempt floating IP decision changed after preview", "решение по floating IP в квитанции deploy изменилось после превью")
}

var errDestroyAttemptReleaseConflict error = destroyAttemptReleaseConflictErr{}

func markDestroyReleaseConflict(out map[string]any) {
	out["target_changed_since_consent"] = true
	note := i18n.T("Another destroy already checkpointed a different floating IP decision for this VM. Review this updated preview before confirming.",
		"Другое удаление уже зафиксировало иное решение по floating IP для этой ВМ. Проверьте обновлённое превью перед подтверждением.")
	if prev, _ := out["message"].(string); prev != "" {
		out["message"] = note + " " + prev
	} else {
		out["message"] = note
	}
}

// Check the records, address requests, and pending deploy attempt of this VM
// only. An approval for one project, owner, or release_ip decision cannot be
// applied to a replacement record or conflicting checkpoint.
func checkTargetDestroySnapshot(eng *engine.Engine, before, now *state.File, project, vmName string, target *state.DeploymentRecord, matchedAttempt *state.EngineDeployAttempt, releaseIP bool) error {
	records := func(sf *state.File) []state.DeploymentRecord {
		var matches []state.DeploymentRecord
		for _, d := range sf.Deployments {
			if sameResourceID(d.VMID, target.VMID) {
				matches = append(matches, d)
			}
		}
		return matches
	}
	if !reflect.DeepEqual(records(before), records(now)) ||
		!reflect.DeepEqual(floatingip.Of(before, project, vmName, target.VMID), floatingip.Of(now, project, vmName, target.VMID)) {
		return clierrors.New(clierrors.CodeConfigInvalid,
			i18n.T("The recorded cleanup target changed after the preview.", "После предпросмотра изменилась запись цели уборки."),
			i18n.T("Ask the person to review the new destroy preview.", "Покажите пользователю новый предпросмотр удаления."))
	}
	if matchedAttempt != nil {
		var live *state.EngineDeployAttempt
		for _, a := range now.AllPendingEngineDeployAttempts() {
			if a.Description == matchedAttempt.Description && a.ProjectID == project {
				cp := a
				live = &cp
				break
			}
		}
		if live == nil {
			return clierrors.New(clierrors.CodeConfigInvalid,
				i18n.T("The recorded cleanup target changed after the preview.", "После предпросмотра изменилась запись цели уборки."),
				i18n.T("Ask the person to review the new destroy preview.", "Покажите пользователю новый предпросмотр удаления."))
		}
		if live.DestroyReleaseIP != nil && *live.DestroyReleaseIP != releaseIP {
			return errDestroyAttemptReleaseConflict
		}
		if !reflect.DeepEqual(*matchedAttempt, *live) {
			return clierrors.New(clierrors.CodeConfigInvalid,
				i18n.T("The recorded cleanup target changed after the preview.", "После предпросмотра изменилась запись цели уборки."),
				i18n.T("Ask the person to review the new destroy preview.", "Покажите пользователю новый предпросмотр удаления."))
		}
	}
	return eng.CheckDestroyReceipt(now, target, project)
}

// checkpointTargetAddress runs under the state lock after consent. Only the
// deployment seen in the preview may receive the newly proved address ID.
func checkpointTargetAddress(eng *engine.Engine, path string, expected *state.DeploymentRecord, proved state.DeploymentRecord) error {
	sf, err := state.Read(path)
	if err != nil {
		return err
	}
	changed := func() error {
		return clierrors.New(clierrors.CodeConfigInvalid,
			i18n.T("The deployment record changed before its floating IP could be saved.", "Запись развёртывания изменилась до сохранения его floating IP."),
			i18n.T("Ask the person to check the target and review a new destroy preview.", "Покажите новый предпросмотр destroy и спросите человека, удалять ли указанную ВМ."))
	}
	var current *state.DeploymentRecord
	for i := range sf.Deployments {
		if projectscope.Canonical(sf.Deployments[i].VMID) == projectscope.Canonical(proved.VMID) {
			if current != nil {
				return ambiguousCleanupTarget()
			}
			current = &sf.Deployments[i]
		}
	}
	if !reflect.DeepEqual(current, expected) {
		return changed()
	}
	if err := eng.CheckFloatingIPReceiptProject(sf, &proved); err != nil {
		return err
	}
	if current != nil && !slices.Equal(current.FloatingIPResolutions, proved.FloatingIPResolutions) {
		// Save the contradicted decision before DELETE can detach the address.
		// Its digest includes the original project field, including an empty one.
		current.FloatingIPResolutions = proved.FloatingIPResolutions
		current.FloatingIPConflict = current.FloatingIPConflict || proved.FloatingIPConflict
		current.LegacyFloatingIPPending = true
		current.Status = "destroying"
		return state.Write(path, sf)
	}
	now := clock.Now()
	if current != nil && current.FloatingIPID != "" && current.FloatingIPID == proved.FloatingIPID {
		current.FloatingIPConflict = current.FloatingIPConflict || proved.FloatingIPConflict
		if current.VMIP == "" && proved.VMIP != "" && !eng.HasLegacyFloatingIPResolution(current) {
			current.VMIP = proved.VMIP
		}
		current.Status = "destroying"
		current.UpdatedAt = now
		return state.Write(path, sf)
	}
	if current == nil {
		// A targeted delete may also release an explicitly selected address
		// of an unrecorded VM. Do not overwrite another deployment's ID.
		if sf.FindDeployment(proved.VMID) != nil {
			return changed()
		}
		proved.ID, proved.CreatedAt = proved.VMID, now
		proved.Status, proved.CreatedBy = "destroying", eng.Maker()
	}
	proved.ProjectID, proved.UpdatedAt = eng.Config.ProjectID, now
	sf.UpsertDeployment(proved)
	return state.Write(path, sf)
}

func appendCleanupHint(out map[string]any, retry string) {
	if hint, ok := out["hint"].(string); ok && hint != "" {
		out["hint"] = hint + " " + retry
		return
	}
	out["hint"] = retry
}

func cleanupProfileMismatch() error {
	return clierrors.New(clierrors.CodeConfigInvalid,
		i18n.T("The current profile cannot confirm the original deployment's cleanup.", "Текущий профиль не может подтвердить уборку исходного развёртывания."),
		i18n.T("Select the deployment's original profile.", "Выберите исходный профиль развёртывания."))
}

func ambiguousCleanupTarget() error {
	return clierrors.New(clierrors.CodeConfigInvalid,
		i18n.T("Several local deployments record this VM. The floating IP receipt cannot be attributed to one deployment.",
			"Эта ВМ записана у нескольких развёртываний. Квитанцию плавающего IP нельзя однозначно отнести к одному из них."),
		i18n.T("Ask the owner to inspect each deployment in a terminal in the same state directory with evo cleanup receipts --deployment-id <id>.",
			"Попросите владельца проверить квитанции каждого развёртывания в терминале в том же каталоге состояния через evo cleanup receipts --deployment-id <id>."))
}

// vmZone is the VM's zone for an answer: its name when the list gave it,
// else its ID.
func vmZone(v *provision.VM) string {
	if v.AvailabilityZone != nil && v.AvailabilityZone.Name != "" {
		return v.AvailabilityZone.Name
	}
	return v.ZoneID()
}

// addrLabel is "203.0.113.5 ("fip-id")", or whichever of the two is known,
// escaping untrusted cloud values in human-readable text.
func addrLabel(ip, id string) string {
	if ip != "" {
		ip = engine.PreviewText(ip)
	}
	if id != "" {
		id = quoteCloud(id)
	}
	if ip == "" || id == "" {
		return ip + id
	}
	return ip + " (" + id + ")"
}

func lostTargetFIPLabel(item engine.DestroyLostFIPPreview) string {
	base := addrLabel(item.Address, item.ID)
	if item.Name != "" {
		quoted := quoteCloud(item.Name)
		if base == "" {
			return quoted
		}
		return base + " / " + quoted
	}
	return base
}

func formatLostFIPPreview(item engine.DestroyLostFIPPreview, releaseIP bool) string {
	label := lostTargetFIPLabel(item)
	switch item.Action {
	case engine.DestroyFIPAlreadyGone:
		return i18n.T("already absent in the cloud (no release needed): ", "уже отсутствует в облаке (освобождение не требуется): ") + label
	case engine.DestroyFIPConflict:
		return i18n.Tf("will be kept (automatic release blocked): %s — %s",
			"будет сохранён (автоматическое освобождение заблокировано): %s — %s",
			label, item.Reason)
	case engine.DestroyFIPKeep:
		if !releaseIP {
			return i18n.T("will be kept (release_ip=false): ", "будет сохранён (release_ip=false, в команде — --release-ip=false): ") + label
		}
		return i18n.Tf("will be kept: %s — %s", "будет сохранён: %s — %s", label, item.Reason)
	case engine.DestroyFIPRelease:
		if item.Reason != "" {
			return i18n.Tf("will be released: %s — %s", "будет освобождён: %s — %s", label, item.Reason)
		}
		return i18n.T("will be released: ", "будет освобождён: ") + label
	default:
		return i18n.Tf("will be released if listed: %s — %s",
			"будет освобождён, если есть в списке: %s — %s",
			label, i18n.T("requested with no answer from the cloud", "запрошен без ответа облака"))
	}
}

// destroyTargetSummary describes the VM destroy targets without the approval
// prompt, so warnings such as open_to_internet_left can be placed between the
// target summary and the approval prompt cleanly.
// Variant V: prose names the data field (target), while the cloud's VM
// id, name and zone stay in target under "_untrusted". No confirmed=true
// in preview prose.
func destroyTargetSummary(alreadyGone bool) string {
	if alreadyGone {
		return i18n.T("The VM in target is recorded here but is no longer in the cloud: destroy cleans up its local record and releases what is listed below.",
			"ВМ из поля target записана здесь, но в облаке её уже нет: destroy удаляет её локальную запись и освобождает перечисленное ниже.")
	}
	return i18n.T("destroy permanently deletes the VM in target and all data on its disks (irreversible).",
		"destroy безвозвратно удаляет ВМ из поля target и все данные на её дисках.")
}

func destroyApprovalPrompt() string {
	return i18n.T("Get the user's approval before proceeding.",
		"Получите согласие пользователя перед продолжением.")
}

// destroyTargetMessage assembles the target summary, any extra warnings (such
// as open_to_internet_left), and the approval prompt as distinct parts.
func destroyTargetMessage(alreadyGone bool, extra ...string) string {
	parts := make([]string, 0, len(extra)+2)
	parts = append(parts, destroyTargetSummary(alreadyGone))
	for _, e := range extra {
		if e != "" {
			parts = append(parts, e)
		}
	}
	parts = append(parts, destroyApprovalPrompt())
	return strings.Join(parts, " ")
}

// destroyTargetPreview is the preview of destroy vm_id=/name=:
// the VM it deletes, the floating IP it releases or keeps and the port
// rules evo opened for it (release audit, R-04). The person approving sees
// which VM goes, not only an instruction.
func destroyTargetPreview(target *provision.VM, alreadyGone bool, projectID string, releaseIP, hasFIP bool,
	fipRec *state.DeploymentRecord, fipDecision engine.DestroyFIPPreviewDecision, rules []sgrules.Planned, noAutoRelease ...bool) map[string]any {
	keptNoAutoRelease := len(noAutoRelease) > 0 && noAutoRelease[0]
	tgt := map[string]any{"id": target.ID, "name": target.Name, "zone": vmZone(target), "status": target.Status,
		"public_ip": firstNonEmptyStr(target.FirstExternalIP(), firstNonEmptyStr(target.FloatingIP, target.PublicIP), fipRec.VMIP)}
	if !target.CreatedAt.IsZero() {
		tgt["created_at"] = target.CreatedAt
	}
	msg := destroyTargetMessage(alreadyGone)
	fip := i18n.T("none: no floating IP of this VM is known", "нет: floating IP этой ВМ не известен")
	fipAddr := firstNonEmptyStr(fipDecision.Address, fipRec.VMIP)
	fipID := firstNonEmptyStr(fipDecision.ID, fipRec.FloatingIPID)
	fipRule := i18n.T("evo releases a floating IP it made for this VM (recorded here, or named fip-<id>, fip-<name>-…, <name>-fip); "+
		"any other address on the VM is kept unless release_ip=true",
		"evo освобождает floating IP, который сам создал для этой ВМ (записан здесь или назван fip-<id>, fip-<name>-…, <name>-fip); "+
			"любой другой адрес ВМ сохраняется, если не указан release_ip=true (в команде — --release-ip)")
	switch {
	case keptNoAutoRelease:
		fip = i18n.Tf("will be kept: %s — %s",
			"будет сохранён: %s — %s", engine.PreviewText(fipAddr), fipDecision.Reason)
		fipRule = i18n.T("this deployment plan was created without a floating IP: evo keeps the floating IP found on the VM and does not release it automatically (even when release_ip=true is passed); release it separately if needed",
			"этот план развёртывания создан без floating IP: evo сохраняет найденный на ВМ floating IP и не освобождает его автоматически (даже при указании release_ip=true / --release-ip); при необходимости освободите его отдельно")
	case hasFIP && !releaseIP && fipDecision.Reason == "":
		fip = i18n.T("will be kept (release_ip=false): ", "будет сохранён (release_ip=false, в команде — --release-ip=false): ") + addrLabel(fipRec.VMIP, fipRec.FloatingIPID)
		fipRule = i18n.T("release_ip=false was specified: evo keeps the VM's floating IP and does not release it on delete (even if evo created it or its binding is unconfirmed)",
			"указан release_ip=false (в команде — --release-ip=false): evo сохраняет floating IP этой ВМ и не освобождает его при удалении (даже если адрес создан evo или его привязка не подтверждена)")
	case hasFIP && releaseIP && fipRec.NeedsFIPReleaseCheck() && (fipDecision.Action == "" || fipDecision.Action == engine.DestroyFIPRelease || fipDecision.RecheckBinding):
		fip = i18n.Tf("%s: binding unconfirmed — on delete, evo will re-verify ownership in the cloud: it will be released only if confirmed on this VM (or matching recorded IP), otherwise kept for manual review",
			"%s: привязка не подтверждена — при удалении evo перепроверит принадлежность адреса этой ВМ в облаке: освободит только если облако подтвердит привязку к этой ВМ (или записанный адрес), иначе сохранит для ручной проверки",
			addrLabel(fipRec.VMIP, fipRec.FloatingIPID))
		fipRule = i18n.T("when floating IP binding is unconfirmed, evo does not release the recorded address unconditionally: "+
			"on delete, evo will re-verify ownership in the cloud and release it only if confirmed on this VM (or matching recorded IP), otherwise keep it for manual review; "+
			"any other address on the VM is kept unless release_ip=true",
			"если привязка floating IP не подтверждена, evo не освобождает записанный адрес безусловно: "+
				"при удалении evo перепроверит принадлежность адреса этой ВМ в облаке и освободит его только если облако подтвердит привязку к этой ВМ (или записанный адрес), иначе сохранит для ручной проверки; "+
				"любой другой адрес ВМ сохраняется, если не указан release_ip=true (в команде — --release-ip)")
	default:
		switch fipDecision.Action {
		case engine.DestroyFIPAlreadyGone:
			fip = i18n.T("already absent in the cloud (no release needed): ", "уже отсутствует в облаке (освобождение не требуется): ") +
				addrLabel(fipAddr, fipID)
		case engine.DestroyFIPConflict:
			fip = i18n.Tf("will be kept (automatic release blocked): %s — %s",
				"будет сохранён (автоматическое освобождение заблокировано): %s — %s",
				addrLabel(fipAddr, firstNonEmptyStr(fipID, fipRec.PendingFloatingIPID)), fipDecision.Reason)
		case engine.DestroyFIPKeep:
			if !releaseIP && fipDecision.Reason == "" {
				fip = i18n.T("will be kept (release_ip=false): ", "будет сохранён (release_ip=false, в команде — --release-ip=false): ") +
					addrLabel(fipAddr, fipID)
			} else {
				keptAddr := firstNonEmptyStr(fipAddr, fipID)
				fip = i18n.Tf("will be kept: %s — %s (call with release_ip=true to release it)",
					"будет сохранён: %s — %s (чтобы освободить, вызовите с release_ip=true, в команде — --release-ip)",
					engine.PreviewText(keptAddr), fipDecision.Reason)
			}
		case engine.DestroyFIPRelease:
			// Future tense: the preview is before consent; "released:" read as
			// already done (G130-36). The answer after confirmed=true still says
			// "released floating IP …".
			fip = i18n.T("will be released: ", "будет освобождён: ") + addrLabel(fipAddr, fipID)
		default:
			if hasFIP && !releaseIP {
				fip = i18n.T("will be kept (release_ip=false): ", "будет сохранён (release_ip=false, в команде — --release-ip=false): ") +
					addrLabel(fipRec.VMIP, fipRec.FloatingIPID)
			}
		}
	}
	hasPrimaryPreview := fipDecision.Action != "" || (hasFIP && !releaseIP)
	if len(fipDecision.Lost) > 0 {
		lostParts := make([]string, 0, len(fipDecision.Lost))
		for _, item := range fipDecision.Lost {
			if hasPrimaryPreview && fipID != "" && item.ID == fipID {
				continue
			}
			lostParts = append(lostParts, formatLostFIPPreview(item, releaseIP))
		}
		if len(lostParts) > 0 {
			if hasPrimaryPreview {
				fip += "; " + strings.Join(lostParts, "; ")
			} else {
				fip = strings.Join(lostParts, "; ")
			}
		}
	}
	out := map[string]any{
		"message":          msg,
		"project_id":       projectID,
		"target":           tgt,
		"floating_ip":      fip,
		"floating_ip_rule": fipRule,
	}
	var ports []string
	for _, p := range rules {
		if p.ManualCheck != "" {
			ports = append(ports, sgrules.Label(p.Rule.Port)+": "+p.ManualCheck)
			continue
		}
		if p.KeptFor != "" {
			ports = append(ports, i18n.Tf("keep port %s in security group %s (still needed by deployment %s)",
				"сохранить порт %s в группе безопасности %s (он ещё нужен развёртыванию %s)", sgrules.Label(p.Rule.Port), quoteCloud(p.Rule.SecurityGroupID), quoteCloud(p.KeptFor)))
			continue
		}
		line := i18n.Tf("delete rule %s (port %s) in security group %s", "удалить правило %s (порт %s) в группе безопасности %s", quoteCloud(p.Rule.ID), sgrules.Label(p.Rule.Port), quoteCloud(p.Rule.SecurityGroupID))
		if p.RecordID == "" {
			line += i18n.T(" (labelled for this VM, not recorded in this folder)", " (помечено для этой ВМ, в этой папке не записано)")
		}
		ports = append(ports, line)
	}
	if len(ports) > 0 {
		out["port_rules"] = ports
	}
	return out
}

// addressFields are the fields of an answer stopped by a floating IP
// whose create got no answer: its name, to look it up by, and a state that
// could not keep its mark.
func (s *Registry) addressFields(err, werr error) map[string]any {
	fields := map[string]any{}
	if lost, ok := floatingip.AsLost(err); ok {
		fields["floating_ip_name"] = lost.Name
		if werr != nil {
			if s.projectBound {
				werr = state.UnavailableError(werr)
			}
			fields["state_error"] = werr.Error()
		}
	}
	if persist, ok := floatingip.AsPersist(err); ok {
		if persist.Name != "" {
			fields["floating_ip_name"] = persist.Name
		}
		if persist.FIP != nil && persist.FIP.ID != "" {
			fields["floating_ip_id"] = persist.FIP.ID
			if persist.FIP.IPAddress != "" {
				fields["floating_ip"] = persist.FIP.IPAddress
			}
		}
		if werr != nil {
			if s.projectBound {
				werr = state.UnavailableError(werr)
			}
			fields["state_error"] = werr.Error()
		}
	}
	return fields
}

// fipLeftAnswer reports a boot floating IP whose release DELETE was attempted
// after a definite VM create rejection and failed or remained unconfirmed.
func fipLeftAnswer(err error, fip *provision.FloatingIP, fipErr error, fileID string, cliFlag ...bool) string {
	cli := len(cliFlag) > 0 && cliFlag[0]
	fields := map[string]any{}
	if path := config.VMAccessPath(fileID); path != "" {
		fields["access_file"] = path
		fields["access_file_note"] = accessFileNote()
	}
	if fipErr != nil && fip != nil {
		fields["floating_ip_release_unconfirmed"] = true
		fields["floating_ip_status"] = "release_unconfirmed"
		if safeFIPID(fip.ID) {
			fields["floating_ip_id"] = fip.ID
		}
		if safeFIPAddr(fip.IPAddress) {
			fields["floating_ip"] = fip.IPAddress
		}
		if cli {
			fields["warning"] = i18n.T(
				"The floating IP created for this VM could not be released and may still be billed; check floating_ip_id / floating_ip and ask the person whether to release it ('evo vpc fip-release').",
				"Floating IP, созданный для этой ВМ, не удалось освободить, и он может тарифицироваться; проверьте floating_ip_id / floating_ip и спросите человека, освободить ли его ('evo vpc fip-release').")
		} else {
			fields["warning"] = i18n.T(
				"The floating IP created for this VM could not be released and may still be billed; check floating_ip_id / floating_ip and ask the person whether to release it (release_floating_ip).",
				"Floating IP, созданный для этой ВМ, не удалось освободить, и он может тарифицироваться; проверьте floating_ip_id / floating_ip и спросите человека, освободить ли его (release_floating_ip).")
		}
	}
	return errAnswer(err, fields)
}

// fipRetainedAnswer reports a boot floating IP that was intentionally kept
// (no DELETE was sent) because the VM creation outcome is unknown (e.g. HTTP
// 500, 408, or dropped connection with an empty or unreadable VM list).
func fipRetainedAnswer(err error, fip *provision.FloatingIP, fileID string, cliFlag ...bool) string {
	cli := len(cliFlag) > 0 && cliFlag[0]
	fields := map[string]any{}
	if path := config.VMAccessPath(fileID); path != "" {
		fields["access_file"] = path
		fields["access_file_note"] = accessFileNote()
	}
	if fip != nil {
		fields["floating_ip_retained"] = true
		fields["floating_ip_status"] = "retained"
		if safeFIPID(fip.ID) {
			fields["floating_ip_id"] = fip.ID
		}
		if safeFIPAddr(fip.IPAddress) {
			fields["floating_ip"] = fip.IPAddress
		}
		if cli {
			fields["warning"] = i18n.T(
				"The floating IP was kept (not released) because the VM creation outcome is unknown and the VM may still be created with this address; it may still be billed. Check 'evo vm list' and 'evo vpc fips' and ask the person whether to delete the VM or release the address ('evo vpc fip-release').",
				"Floating IP намеренно удержан (удаление не вызывалось), так как исход создания ВМ неизвестен и ВМ может создаться с этим адресом; адрес может тарифицироваться. Проверьте 'evo vm list' и 'evo vpc fips' и спросите человека, удалять ли ВМ или освобождать адрес ('evo vpc fip-release').")
			var ce *clierrors.CLIError
			if !stderrors.As(err, &ce) || ce.Hint == "" {
				fields["hint"] = i18n.T(
					"Check 'evo vm list' and 'evo vpc fips' to verify whether the VM was created before retrying or releasing floating_ip_id.",
					"Проверьте 'evo vm list' и 'evo vpc fips', чтобы выяснить, создалась ли ВМ, прежде чем повторять вызов или освобождать floating_ip_id.")
			}
		} else {
			fields["warning"] = i18n.T(
				"The floating IP was kept (not released) because the VM creation outcome is unknown and the VM may still be created with this address; it may still be billed. Check vm_list and list_floating_ips and ask the person whether to delete the VM or release the address (release_floating_ip).",
				"Floating IP намеренно удержан (удаление не вызывалось), так как исход создания ВМ неизвестен и ВМ может создаться с этим адресом; адрес может тарифицироваться. Проверьте vm_list и list_floating_ips и спросите человека, удалять ли ВМ или освобождать адрес (release_floating_ip).")
			var ce *clierrors.CLIError
			if !stderrors.As(err, &ce) || ce.Hint == "" {
				fields["hint"] = i18n.T(
					"Check vm_list and list_floating_ips to verify whether the VM was created before retrying or releasing floating_ip_id.",
					"Проверьте vm_list и list_floating_ips, чтобы выяснить, создалась ли ВМ, прежде чем повторять вызов или освобождать floating_ip_id.")
			}
		}
	}
	return errAnswer(err, fields)
}

// destroyUnconfirmed answers destroy vm_id=/name= whose delete Cloud.ru
// accepted while the VM is still listed after the wait: status partial, an
// error (API_ERROR, exit 5: the outcome is Cloud.ru's, as the CLI destroy's
// "cannot be deleted in its current state"). The record stays, marked
// destroying, with the floating IP to release: neither the FIP nor the
// port rules are touched while the VM may still exist, and the re-run
// finishes (release audit, A-005, L-11).
// An explicit release_ip choice follows the retry: its default
// release_ip=true would release the address the user kept (Cursor review of
// PR #89).
func (s *Registry) destroyUnconfirmed(ctx context.Context, statePath, projectID string, target *provision.VM, vmStatus string, fipRec *state.DeploymentRecord, keepFIP, releaseIP bool, approvedLostSig string, retained engine.PriorRetainedFIP, args map[string]any) string {
	msg := i18n.Tf("Cloud.ru accepted deletion of VM %q but it is still listed. Its floating IP and port rules have been kept.",
		"Cloud.ru принял запрос на удаление ВМ %q, но ВМ по-прежнему в списке. Её floating IP и правила портов сохранены.", target.ID)
	return s.destroyUnconfirmedWithMessage(ctx, statePath, projectID, target, fipRec, keepFIP, releaseIP, approvedLostSig, retained, args, msg, firstNonEmptyStr(vmStatus, "deleting"))
}

func (s *Registry) destroyDelete404Unconfirmed(ctx context.Context, statePath, projectID string, target *provision.VM, fipRec *state.DeploymentRecord, keepFIP, releaseIP bool, approvedLostSig string, retained engine.PriorRetainedFIP, args map[string]any) string {
	msg := i18n.Tf("Cloud.ru returned 404 (not found) on DELETE for VM %q, but the project VM list could not confirm that the VM is gone. Its floating IP, port rules, and local records have been kept.",
		"Cloud.ru вернул 404 (не найдена) на DELETE ВМ %q, но по списку ВМ проекта не удалось подтвердить её отсутствие. Её floating IP, правила портов и локальные записи сохранены.", target.ID)
	return s.destroyUnconfirmedWithMessage(ctx, statePath, projectID, target, fipRec, keepFIP, releaseIP, approvedLostSig, retained, args, msg, "")
}

func (s *Registry) destroyUnconfirmedWithMessage(ctx context.Context, statePath, projectID string, target *provision.VM, fipRec *state.DeploymentRecord, keepFIP, releaseIP bool, approvedLostSig string, retained engine.PriorRetainedFIP, args map[string]any, msg, vmStatus string) string {
	recorded, stateErr := markDestroying(statePath, projectID, target, fipRec, keepFIP, releaseIP, approvedLostSig)
	check := s.checkVMHint(ctx, target.ID)
	hint := check + " " + destroyRetry(ctx, target.ID, args, false)
	switch {
	case stateErr != nil:
		msg += i18n.Tf(" The local state was not updated (%v).", " Не удалось обновить локальную запись (%v).", stateErr)
	case recorded:
		msg += i18n.T(" The local record stays in status destroying.", " Локальная запись сохранена со статусом destroying.")
	default:
		hint = check + i18n.T(" No local cleanup was recorded for this VM.", " Для этой ВМ нет локальной записи об уборке.")
	}
	msg += i18n.T(" Charges may continue until deletion is confirmed.", " До подтверждения удаления начисления могут продолжаться.")
	fields := map[string]any{"status": "partial", "vm_id": target.ID, "name": target.Name, "cleanup_pending": true}
	if vmStatus != "" {
		fields["vm_status"] = provision.SafeVMStatus(vmStatus)
	}
	if fipRec.FloatingIPID != "" {
		fields["floating_ip_id"] = fipRec.FloatingIPID
	}
	if keepFIP {
		fields["floating_ip"] = i18n.T("kept until the VM is gone: ", "сохранён до удаления ВМ: ") + addrLabel(fipRec.VMIP, fipRec.FloatingIPID)
	}
	setRetainedFIPFields(fields, retained)
	return errAnswer(clierrors.New(clierrors.CodeAPIError, msg, hint), fields)
}

// destroyDeleting is the answer of destroy whose wait for the VM to go the
// budget of an MCP call ended (D69): not an error and not deleted — the VM
// is being deleted, its floating IP and record stay (markDestroying), and
// the next step is the same call, which waits for it and then releases the
// rest.
func destroyDeleting(ctx context.Context, eng *engine.Engine, statePath, projectID string, target *provision.VM, vmStatus string, fipRec *state.DeploymentRecord, keepFIP, releaseIP bool, approvedLostSig string, retained engine.PriorRetainedFIP, args map[string]any) (string, bool) {
	_, stateErr := markDestroying(statePath, projectID, target, fipRec, keepFIP, releaseIP, approvedLostSig)
	out := map[string]any{"vm_id": target.ID, "name": target.Name, "cleanup_pending": true}
	if fipRec.FloatingIPID != "" {
		out["floating_ip_id"] = fipRec.FloatingIPID
	}
	if keepFIP {
		out["floating_ip"] = i18n.T("kept until the VM is gone: ", "сохранён до удаления ВМ: ") + addrLabel(fipRec.VMIP, fipRec.FloatingIPID)
	}
	setRetainedFIPFields(out, retained)
	if stateErr != nil {
		out["warning"] = i18n.Tf("the local state was not updated: %v", "локальное состояние не обновлено: %v", stateErr)
	}
	// The preview predates DELETE. Prefer a state observed since acceptance.
	if vmStatus == "" && ctx.Err() == nil {
		readCtx, cancel := callCtx(ctx)
		defer cancel()
		if readCtx.Err() == nil {
			if vm, err := eng.CheckedVM(readCtx, target.ID); provision.IsVMIDMismatch(err) {
				out["status"] = "partial"
				return errAnswer(err, out), true
			} else if err == nil && vm != nil {
				vmStatus = vm.Status
			}
		}
	}
	if vmStatus != "" {
		vmStatus = provision.SafeVMStatus(vmStatus)
	}
	next := i18n.Tf("Cloud.ru is deleting VM %q. The VM is billed until it is gone.", "Cloud.ru удаляет ВМ %q. Пока ВМ существует, она оплачивается.", target.ID) + " " + i18n.T("Use the same destroy call in next_args to continue waiting.", "Продолжите ожидание тем же вызовом destroy с параметрами из next_args.")
	out["status"], out["vm_status"], out["next"] = "deleting", firstNonEmptyStr(vmStatus, "deleting"), next
	// The call found the VM deleting already: a repeat. A VM can stay in
	// DELETING (OPS-18), and repeating would go on for ever while it is
	// billed: the way out of DeleteWayOut, the one for every delete.
	if _, way := engine.DeleteWayOut(target.Status, target.ID); way != "" && strings.EqualFold(target.Status, "deleting") {
		out["way_out"] = way
		out["next"] = next + " " + way
	}
	repeat := map[string]any{"vm_id": target.ID, "confirmed": true}
	if v, ok := args["release_ip"]; ok {
		repeat["release_ip"] = v
	}
	nextStep(out, "destroy", repeat)
	return toJSON(out), false
}

func checkpointDestroyLostApproval(path, projectID, vmID string, releaseIP bool, sig string) error {
	if path == "" || vmID == "" || sig == "" {
		return nil
	}
	sf, err := state.Read(path)
	if err != nil {
		return err
	}
	sf.SetDestroyLostApproval(projectID, vmID, releaseIP, sig)
	return state.Write(path, sf)
}

// markDestroying marks the record of target destroying, with its floating
// IP when keepFIP, or records it so when only its floating IP was found:
// a re-run after the VM is gone releases what it held. recorded: a record
// holds it now.
func markDestroying(statePath, projectID string, target *provision.VM, fipRec *state.DeploymentRecord, keepFIP, releaseIP bool, approvedLostSig string) (recorded bool, _ error) {
	now := clock.Now()
	stateErr := state.Update(statePath, stateLockWait, func(sf *state.File) error {
		marked := false
		for _, d := range sf.Deployments {
			if !sameResourceID(d.VMID, target.ID) {
				continue
			}
			d.Status, d.UpdatedAt = "destroying", now
			if keepFIP {
				d.LegacyFloatingIPPending = fipRec.LegacyFloatingIPPending
				d.FloatingIPID = firstNonEmptyStr(fipRec.FloatingIPID, d.FloatingIPID)
				d.FloatingIPOwned = d.FloatingIPOwned || fipRec.FloatingIPOwned
				d.FloatingIPUnconfirmed = d.FloatingIPUnconfirmed || fipRec.FloatingIPUnconfirmed
				d.FloatingIPExternal = d.FloatingIPExternal || fipRec.FloatingIPExternal
				d.FloatingIPConflict = d.FloatingIPConflict || fipRec.FloatingIPConflict
				d.VMIP = firstNonEmptyStr(fipRec.VMIP, d.VMIP)
			}
			sf.UpsertDeployment(d)
			marked = true
		}
		if !marked && keepFIP {
			// Not recorded here, but its FIP was found: recorded now, so a
			// re-run releases it even once the VM is out of the list.
			sf.UpsertDeployment(state.DeploymentRecord{ID: target.ID, VMID: target.ID, Status: "destroying",
				FloatingIPID: fipRec.FloatingIPID, FloatingIPOwned: fipRec.FloatingIPOwned,
				FloatingIPUnconfirmed: fipRec.FloatingIPUnconfirmed, FloatingIPExternal: fipRec.FloatingIPExternal,
				FloatingIPConflict: fipRec.FloatingIPConflict,
				VMIP:               fipRec.VMIP, ProjectID: projectID, CreatedBy: fipRec.CreatedBy, CreatedAt: now, UpdatedAt: now,
				LegacyFloatingIPPending: fipRec.LegacyFloatingIPPending})
		}
		if approvedLostSig != "" {
			sf.SetDestroyLostApproval(projectID, target.ID, releaseIP, approvedLostSig)
		}
		recorded = marked || keepFIP
		return nil
	})
	return recorded, stateErr
}

// provisionNoPublicIP is the answer of a provision whose VM is active but
// whose public IP could not be attached: status partial, an error, no
// "SSH: ssh user@IP" with an address that is not on the VM (release audit,
// R-02). res is the ok answer; the VM and its FIP are in the state.
func provisionNoPublicIP(cli bool, res map[string]any, vmID, fipID string, fipErr error) string {
	code := clierrors.CodeAPIError
	if stderrors.Is(fipErr, engine.ErrFIPBoundToOtherVM) {
		code = clierrors.CodeVMProvisionFailed
	}
	fipID = strings.TrimSpace(fipID)
	fipNote := ""
	if fipID != "" {
		if cli {
			fipNote = i18n.Tf(" Its floating IP %s is recorded in the state: binding is unconfirmed, so when deleting the VM evo will re-verify ownership in the cloud before releasing it (otherwise it is kept for manual review) — ask the person before deleting.",
				" Floating IP %s записан в состоянии развёртывания: его привязка не подтверждена, поэтому при удалении ВМ evo перепроверит принадлежность адреса в облаке перед освобождением (иначе адрес останется для ручной проверки). Сначала подтвердите удаление у пользователя.", quoteCloud(fipID))
		} else {
			fipNote = i18n.Tf(" Its floating IP %s is recorded in the state: binding is unconfirmed, so a destroy of the VM will re-verify ownership in the cloud before releasing it (otherwise it is kept for manual review) — ask the person before deleting.",
				" Floating IP %s записан в состоянии развёртывания: его привязка не подтверждена, поэтому при удалении ВМ evo перепроверит принадлежность адреса в облаке перед освобождением (иначе адрес останется для ручной проверки). Сначала подтвердите удаление у пользователя.", quoteCloud(fipID))
		}
	}
	id := safeVMID(vmID)
	res["status"] = "partial"
	res["vm_ip"] = ""
	if fipID != "" {
		res["floating_ip_id"] = fipID
	} else {
		delete(res, "floating_ip_id")
	}
	res["message"] = i18n.Tf("VM %s is active and billed, but its public IP attachment could not be confirmed, so evo did not establish an external SSH address.%s",
		"ВМ %s работает и тарифицируется, но привязку публичного IP к ней не удалось подтвердить, поэтому внешний адрес для подключения по SSH не установлен.%s", id, fipNote)
	if pw, _ := res["password"].(string); pw != "" {
		res["note"] = strings.TrimSpace((provisionAccess{password: pw}).note())
	} else if af, _ := res["access_file"].(string); af != "" {
		res["access_file_note"] = accessFileNote()
	}
	var hint string
	switch {
	case cli && isUUID(vmID):
		hint = i18n.Tf(
			"List free addresses with evo vpc fips. To attach one, run evo vpc fip-attach <address> --vm %[1]s. Whether to delete the VM instead (evo vm delete %[1]s) — ask the person.",
			"Посмотрите свободные адреса командой evo vpc fips. Чтобы привязать выбранный адрес, выполните evo vpc fip-attach <адрес> --vm %[1]s. Если хотите удалить ВМ, спросите человека и выполните evo vm delete %[1]s.", vmID)
	case cli:
		hint = i18n.Tf(
			"List free addresses with evo vpc fips and find VM %s with evo vm list, then attach one with evo vpc fip-attach <address> --vm <id>. Whether to delete the VM instead — ask the person.",
			"Посмотрите свободные адреса командой evo vpc fips и найдите ВМ %s через evo vm list, затем привяжите выбранный адрес командой evo vpc fip-attach <адрес> --vm <id>. Если хотите удалить ВМ, спросите человека.", quoteCloud(vmID))
	case isUUID(vmID):
		hint = i18n.Tf("Attach a free address with fip_attach (vm %[1]s; addresses from list_floating_ips); whether to delete the VM instead (destroy vm_id=%[1]s) — ask the person.",
			"Посмотрите свободные адреса командой evo vpc fips. Чтобы привязать выбранный адрес, выполните evo vpc fip-attach <адрес> --vm %[1]s. Если хотите удалить ВМ, спросите человека и выполните evo vm delete %[1]s.", vmID)
	default:
		hint = i18n.Tf("Attach a free address with fip_attach (addresses from list_floating_ips; find VM %s with vm_list or evo vm list); whether to delete the VM instead (destroy) — ask the person.",
			"Посмотрите свободные адреса командой evo vpc fips и найдите ВМ %s через evo vm list, затем привяжите выбранный адрес командой evo vpc fip-attach <адрес> --vm <id>. Если хотите удалить ВМ, спросите человека.", quoteCloud(vmID))
	}
	return errAnswer(clierrors.Wrap(code,
		i18n.Tf("VM %s is active and billed, but its public IP is not attached or attachment is unconfirmed (%v)",
			"ВМ %s работает и оплачивается, но публичный IP не привязан или привязка не подтверждена: %v", id, fipErr),
		hint,
		fipErr), res)
}

// recordedVM reports whether the local state has a deployment of vmID.
// recordedVM reports whether the state records the VM, and the project of
// its record ("" when the record has none).
func recordedVM(statePath, vmID string) (bool, state.DeploymentRecord) {
	sf, err := state.Read(statePath)
	if err != nil {
		return false, state.DeploymentRecord{}
	}
	for _, d := range sf.Deployments {
		if sameResourceID(d.VMID, vmID) {
			return true, d
		}
	}
	return false, state.DeploymentRecord{}
}

func (s *Registry) handleListZones(ctx context.Context, args map[string]any) (string, bool) {
	eng, err := s.newEngine(nil)
	if err != nil {
		return failed(ctx, err, nil), true
	}
	tok, err := eng.Auth.Token(ctx)
	if err != nil {
		return failed(ctx, err, nil), true
	}
	eng.Cloud.SetToken(tok.Value)

	zones, err := eng.Cloud.ListAvailabilityZones(ctx)
	if err != nil {
		return failed(ctx, err, nil), true
	}
	return toJSON(map[string]any{"zones": zones}), false
}

// --- helpers ---

// objSchema builds a JSON Schema object with the given properties and required
// keys. Pass nil props for a no-argument tool.
// genPassword returns a random n-char password guaranteed to contain at least
// one lower, upper, digit, non-hyphen special char and non-hex letter
// (Cloud.ru rejects weaker ones, and characters outside [0-9a-fA-F-] ensure a
// generated password can never match or appear inside a valid UUID).
func genPassword(n int) string {
	if n < 8 {
		n = 16
	}
	const lower = "abcdefghijkmnpqrstuvwxyz"
	const nonHexLower = "ghijkmnpqrstuvwxyz"
	const upper = "ABCDEFGHJKLMNPQRSTUVWXYZ"
	const digit = "23456789"
	const specialNonHyphen = "!@#$%_"
	const special = specialNonHyphen + "-"
	all := lower + upper + digit + special
	rb := make([]byte, n)
	_, _ = crand.Read(rb)
	out := make([]byte, n)
	out[0] = lower[int(rb[0])%len(lower)]
	out[1] = upper[int(rb[1])%len(upper)]
	out[2] = digit[int(rb[2])%len(digit)]
	out[3] = specialNonHyphen[int(rb[3])%len(specialNonHyphen)]
	out[4] = nonHexLower[int(rb[4])%len(nonHexLower)]
	for i := 5; i < n; i++ {
		out[i] = all[int(rb[i])%len(all)]
	}
	return string(out)
}

func objSchema(props map[string]any, required ...string) map[string]any {
	if props == nil {
		props = map[string]any{}
	}
	schema := map[string]any{
		"type":       "object",
		"properties": props,
	}
	if len(required) > 0 {
		schema["required"] = required
	}
	return schema
}

// enumProp is a string property with a closed list of values; checkedArgs
// matches them case-insensitively and refuses others.
func enumProp(desc string, values ...string) map[string]any {
	p := strProp(desc)
	p["enum"] = enumValues(values)
	return p
}

func enumValues(values []string) []any {
	enum := make([]any, len(values))
	for i, v := range values {
		enum[i] = v
	}
	return enum
}

func strProp(desc string) map[string]any {
	return map[string]any{"type": "string", "description": desc}
}

func intProp(desc string) map[string]any {
	return map[string]any{"type": "integer", "description": desc}
}

// atLeast and inRange bound an integer argument, uuidProp is an id the API
// takes only as a UUID, cidrProp a CIDR: static rules of the schema, which
// CheckArgs checks before the handler (D36).
func atLeast(min int, p map[string]any) map[string]any {
	p["minimum"] = min
	return p
}

// opWaitProp is the wait_seconds of every *_operation tool: within D69's
// budget of an MCP call, a static rule of the schema (D36).
func opWaitProp() map[string]any {
	return inRange(0, opWaitMaxSeconds, intProp(fmt.Sprintf("Wait up to N seconds (%d at most) and answer the final state in one call. Omit for one instant check.", opWaitMaxSeconds)))
}

func inRange(min, max int, p map[string]any) map[string]any {
	p["minimum"], p["maximum"] = min, max
	return p
}

func uuidProp(desc string) map[string]any {
	p := strProp(desc)
	p["format"] = "uuid"
	return p
}

func planIDProp(desc string) map[string]any {
	p := strProp(desc)
	p["format"] = "plan-id"
	return p
}

func jobIDProp(desc string) map[string]any {
	p := strProp(desc)
	p["format"] = "stack-job-id"
	return p
}

// portsCidrDesc is the cidr of the tools that open the ports of a VM
// (provision, deploy, deploy_plan; P5).
const portsCidrDesc = "Rules' source (default 0.0.0.0/0)."

func cidrProp(desc string) map[string]any {
	p := strProp(desc)
	p["format"] = "cidr"
	return p
}

// consentNote ends the description of every tool that asks for consent:
// one wording for all of them («Риск», conclusion 152; there were 15, a
// dozen of them without the person). What is approved — the preview — is
// named by the argument (confirmedDesc), at the same tool. The registry
// adds the note (New), with the word of the tool's class before it
// (consentWords); a description does not write it by hand. A tool that
// asks for a part of its calls only (Decl.PartialConsent) says which in its own
// sentence instead: the note of all would be false of the rest.
const consentNote = gateway.ConsentNote

// The words of a class of consent: a closed list.
const (
	consentBillable   = "Billable."
	consentDeletes    = "Deletes data."
	consentInterrupts = "Interrupts the service."
	consentReveals    = "Returns a plaintext secret."
	consentOverwrites = "Overwrites an existing key."
)

// consentWords are the tools whose consent note names the class of what
// the person approves, by the word of the closed list. The word is true of
// the tool: «Deletes data» only where data is lost with the resource.
var consentWords = map[string]string{
	"provision":           consentBillable,
	"deploy_apply":        consentBillable,
	"stack_apply":         consentBillable,
	"vm_start":            consentBillable,
	"vm_resize":           consentBillable,
	"k8s_create":          consentBillable,
	"disk_create":         consentBillable,
	"snat_create":         consentBillable,
	"ar_create":           consentBillable,
	"image_create":        consentBillable,
	"pg_create":           consentBillable,
	"kafka_create":        consentBillable,
	"redis_create":        consentBillable,
	"k8s_add_nodepool":    consentBillable,
	"ca_deploy":           consentBillable,
	"ca_start":            consentBillable,
	"dns_zone_create":     consentBillable,
	"k8s_add_addon":       consentBillable,
	"pg_backup_create":    consentBillable,
	"backup_create":       consentBillable,
	"backup_restore":      consentBillable,
	"secret_create":       consentBillable,
	"tg_create":           consentBillable,
	"vpc_create":          consentBillable,
	"vpc_route_create":    consentBillable,
	"destroy":             consentDeletes,
	"stack_destroy":       consentDeletes,
	"s3_rm":               consentDeletes,
	"s3_bucket_delete":    consentDeletes,
	"pg_delete":           consentDeletes,
	"kafka_delete":        consentDeletes,
	"redis_delete":        consentDeletes,
	"k8s_nodepool_delete": consentDeletes,
	"backup_delete":       consentDeletes,
	"k8s_delete":          consentDeletes,
	// What is lost with these is data, not a setting the caller names
	// again (FB19I-29).
	"disk_delete":          consentDeletes,
	"image_delete":         consentDeletes,
	"ar_delete":            consentDeletes,
	"pg_db_delete":         consentDeletes,
	"secret_delete":        consentDeletes,
	"cert_delete":          consentDeletes,
	"dns_zone_delete":      consentDeletes,
	"dns_zone_unlink":      consentInterrupts,
	"ca_stop":              consentInterrupts,
	"vm_stop":              consentInterrupts,
	"vm_reboot":            consentInterrupts,
	"k8s_upgrade":          consentInterrupts,
	"k8s_nodepool_upgrade": consentInterrupts,
	"secret_value":         consentReveals,
	"cert_private_key":     consentReveals,
	"s3_put":               consentOverwrites,
}

// consentWordless are the deletes (Decl.Delete) whose consent note has
// no word of its class, each with why: what goes is a setting or an
// access the caller makes again, not data — «Deletes data» would be false
// of it (FB19I-29). A delete is in consentWords or here
// (TestConsentWord_EveryDeleteNamesItsClassOrWhyNot).
var consentWordless = map[string]string{
	"close_ports":         "a rule of a security group: a setting",
	"sg_rule_delete":      "a rule of a security group: a setting",
	"snat_delete":         "a gateway of a network: a setting",
	"subnet_delete":       "a subnet: a setting; the platform refuses it while resources use it",
	"vpc_delete":          "a network: a setting; the platform refuses it while resources use it",
	"vpc_route_delete":    "a route: a setting",
	"lb_delete":           "a load balancer: a setting; its targets stay",
	"tg_delete":           "a target group: a setting; its targets stay",
	"release_floating_ip": "an address returned to the platform: not data, though the same address may not come back",
	"dns_record_delete":   "one record the caller names: a setting",
	"pg_user_delete":      "a user of a cluster: an access; its databases and their data stay",
	"ca_delete":           "a container app: a setting; its image stays in the registry",
}

func (t Tool) consentText() string {
	if op := t.Decl.Op; op != nil && !t.Decl.Embedded {
		return "External " + op.MutationKind + ". " + consentNote
	}
	return consentText(t.Name)
}

// consentText is the consent note of tool name, with the word of its class.
func consentText(name string) string {
	if w := consentWords[name]; w != "" {
		return w + " " + consentNote
	}
	return consentNote
}

// confirmedDesc describes the confirmed argument of every gated tool. One
// text for all of them (there were 15 wordings of the same rule), so the
// schema says the same thing everywhere; the gate itself is in each handler.
// readOnlyTaskNote ends the description of a read a task may need and
// nothing else: a FinOps task of the LLM run on 1.6.0 went on to delete
// (G2-17). The server's --read-only is the person's to set.
const readOnlyTaskNote = "For a task that only reads, the person can run the server with evo mcp --read-only: it makes no change in the cloud."

// readOnlyTaskNoteRU is readOnlyTaskNote in the CLI's Russian.
const readOnlyTaskNoteRU = "Для задачи только на чтение человек может запустить сервер с evo mcp --read-only: такой сервер ничего не меняет в облаке."

// deleteWaitDesc is the wait argument of a delete that reads its outcome
// (D74).
const deleteWaitDesc = "false: answer deleting at once. Default: wait up to ~45 s."

// waitDesc is the wait argument of a tool that waits for what it creates
// (D69): over MCP the call answers within MCPCallBudget, in the CLI it
// waits until the work ends.
const waitDesc = "false: no wait. true: wait. MCP default ~45s."

const confirmedDesc = gateway.ConfirmedDesc

// confirmedProp is the confirmed argument of a gated tool.
func confirmedProp() map[string]any { return boolProp(confirmedDesc) }

// confirmedPropNote is confirmedProp with a sentence on when or why the
// tool asks: for some verbs only, or because the answer holds a secret.
func confirmedPropNote(note string) map[string]any { return boolProp(note + " " + confirmedDesc) }

func boolProp(desc string) map[string]any {
	return map[string]any{"type": "boolean", "description": desc}
}

// boolPropTrue is a boolean argument whose handler treats an absent value
// as true. The schema says so with "default": true, so the CLI flag of the
// command trees defaults to true too (TestBoolDefaultsTrue keeps the two in
// step).
func boolPropTrue(desc string) map[string]any {
	return map[string]any{"type": "boolean", "description": desc, "default": true}
}

func stringArg(args map[string]any, key string) string {
	if v, ok := args[key].(string); ok {
		return v
	}
	return ""
}

// stringSliceArg reads a string-array argument. Accepts a JSON array of strings
// or a single comma-separated string (tolerant of both MCP client styles).
func stringSliceArg(args map[string]any, key string) []string {
	var out []string
	switch v := args[key].(type) {
	case []any:
		for _, x := range v {
			if s, ok := x.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
	case []string:
		for _, s := range v {
			if strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
	case string:
		for _, s := range strings.Split(v, ",") {
			if strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
	}
	return out
}

// metadataArg reads image_metadata: an object of field name → value. A
// number or a boolean is taken as its text (an MCP client may send
// {"port": 8080}); anything nested is refused.
func metadataArg(args map[string]any, key string) (map[string]string, error) {
	raw, ok := args[key]
	if !ok || raw == nil {
		return nil, nil
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return nil, stderrors.New(i18n.Tf("%s must be an object of field name → value", "%s — должен быть объект «имя поля → значение»", key))
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		switch x := v.(type) {
		case string:
			out[k] = x
		case float64, bool, json.Number:
			out[k] = fmt.Sprint(x)
		default:
			return nil, stderrors.New(i18n.Tf("%s.%s must be a string", "%s.%s должен быть строкой", key, k))
		}
	}
	return out, nil
}

func sortedMetaKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// portSpecs reads a ports argument: an array of "80", "8080/tcp", "53/udp"
// or plain numbers, or one comma-separated string.
func portSpecs(v any) []string {
	switch x := v.(type) {
	case []any:
		out := make([]string, 0, len(x))
		for _, e := range x {
			switch p := e.(type) {
			case string:
				out = append(out, p)
			case float64:
				out = append(out, strconv.FormatFloat(p, 'f', -1, 64))
			default:
				out = append(out, fmt.Sprint(p))
			}
		}
		return out
	case nil:
		return nil
	}
	return stringSliceArg(map[string]any{"v": v}, "v")
}

// portLabels names ports as the security group rules do: "80", "53/udp".
func portLabels(tcp, udp []int) []string {
	var out []string
	for _, p := range tcp {
		out = append(out, sgrules.Label(sgrules.PortKey("tcp", p)))
	}
	for _, p := range udp {
		out = append(out, sgrules.Label(sgrules.PortKey("udp", p)))
	}
	return out
}

// intArg reads an integer argument. JSON numbers decode as float64.
func intArg(args map[string]any, key string, def int) int {
	switch v := args[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return int(n)
		}
	}
	return def
}

// withProject names the project in a preview, resolved as the call will
// resolve it: with a key that sees several projects the user must see where
// the VM is created (QA P6).
func withProject(will map[string]any, project string) map[string]any {
	if project == "" {
		project = "(not set: the call will fail)"
	}
	will["project_id"] = project
	return will
}

// deploymentProject is the project of the local deployment destroy would
// delete: the one in its state record, else the configured one.
func (s *Registry) deploymentProject(ctx context.Context) string {
	if s.projectBound {
		return callProject(ctx)
	}
	eng, err := s.engineFor(ctx, nil)
	if err != nil || eng == nil {
		return ""
	}
	if sf, e := state.Read(state.DefaultPath(eng.StateDir)); e == nil {
		if a := sf.ActiveDeployment(); a != nil && a.ProjectID != "" {
			return a.ProjectID
		}
	}
	return eng.Config.ProjectID
}

// previewArgs echoes the arguments of keys the call was given, for a
// confirmation preview. An argument not given is left out: what evo takes
// for it the preview names (preview.vm), and a placeholder beside it only
// said the same less exactly (agent run C2, Ф-3).
func previewArgs(args map[string]any, keys ...string) map[string]any {
	out := make(map[string]any, len(keys))
	for _, k := range keys {
		if v, ok := args[k]; ok && v != nil && v != "" {
			out[k] = v
		}
	}
	return out
}

// toJSON marshals v to an indented JSON string for tool output.
func toJSON(v any) string {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return `{"error":"failed to encode result"}`
	}
	return string(b)
}

// usageResult is errResult for a call the tool refuses before touching the
// cloud: a missing or malformed argument. The USAGE reason lets the CLI exit
// with 1 (bad input) instead of 5 (API error), and tells an agent the call
// itself is wrong, not the cloud.
func usageResult(err error) string {
	return errResult(clierrors.Wrap(clierrors.CodeUsage, err.Error(), "", err))
}

// usageT is usageResult of a message in the CLI's language: i18n.Tf of en
// and ru with args.
func usageT(en, ru string, args ...any) string {
	return errResult(usageErr(en, ru, args...))
}

// usageErr is the error of usageT, for a planner's refusal (gate.go).
func usageErr(en, ru string, args ...any) error {
	return clierrors.New(clierrors.CodeUsage, i18n.Tf(en, ru, args...), "")
}

// errResult formats an error as a JSON tool result (see errAnswer).
func errResult(err error) string { return errAnswer(err, nil) }

// quotaRefusal is the platform's code of a refusal for a quota, "" for
// any other error: the compute API answers 422 with a code that ends in
// quota_exceeded (organization_quota_exceeded: the register of
// discrepancies, the runs of 29.10). The answer of a tool then names the
// cause in one field, details.cause "quota", beside the reason it has —
// API_ERROR today; the reason of its own is one decision for every tool,
// later (release plan 1.9, Вп-8). A service whose refusal for a quota has
// another form is not told apart here until a run shows the form.
func quotaRefusal(err error) string {
	if apiStatus(err) == http.StatusRequestTimeout {
		return ""
	}
	if code := platformCode(err); quotaCode.MatchString(code) {
		return code
	}
	return ""
}

// quotaHint is the hint of a refusal for a quota, of a call (errAnswer) and
// of an operation that ended in it (quotaFailure): one text, whose subject
// is what fails again — the call, or the request the operation is of (a
// call of *_operation again only reads it: «Риск», #1522, Р2).
func quotaHintEN(ofOperation bool) string {
	if ofOperation {
		return "The quota is used up, so the request of this operation (the create) again will fail the same way. org_quotas shows the limits and the use, with a key that may read them; the quota is raised through Cloud.ru support; what to free instead is the person's decision — ask them."
	}
	return "The quota is used up, so the same call again will fail the same way. org_quotas shows the limits and the use, with a key that may read them; the quota is raised through Cloud.ru support; what to free instead is the person's decision — ask them."
}

func quotaHintRU(ofOperation bool) string {
	if ofOperation {
		return "Квота исчерпана, поэтому запрос этой операции (создание) ещё раз откажет так же. Лимиты и использование показывает org_quotas — ключом, которому их можно читать; квоту увеличивает поддержка Cloud.ru; что освободить вместо этого — решает человек, спросите его."
	}
	return "Квота исчерпана, поэтому тот же вызов ещё раз откажет так же. Лимиты и использование показывает org_quotas — ключом, которому их можно читать; квоту увеличивает поддержка Cloud.ru; что освободить вместо этого — решает человек, спросите его."
}

func quotaHint(ofOperation bool) string {
	return i18n.T(quotaHintEN(ofOperation), quotaHintRU(ofOperation))
}

// quotaCode is the form of a code of the platform that goes into the
// answer as a machine field: a token — lowercase letters, digits and
// underscores, 64 at most — that ends in quota_exceeded. A body whose
// «code» is a sentence, or is long, is not told apart as a quota refusal:
// the field would carry whatever the body says («Риск», conclusion 147).
var quotaCode = regexp.MustCompile(`^[a-z0-9_]{0,50}quota_exceeded$`)

// errAnswer is the error answer of a tool: fields (vm_id, output, …) plus
// "status": "error" (unless fields set another status), "reason", "error"
// and, when one is known, "hint". Every error answer has a reason, a code
// from internal/errors:
//   - the code of the CLIError in the chain (its hint goes to "hint");
//   - else the "CODE: " prefix of the message ("USAGE: …");
//   - else the reason uncodedReason finds: API_ERROR only for an answer of
//     an API, USAGE for a local refusal (release audit, A-003).
//
// "error" is the message without the leading "CODE: ": the code is in
// "reason". Context added before the code stays as it is ("create VM:
// API_ERROR: …"), as in the CLI's own messages. This is the rule the CLI
// applies to a tool's answer (toolError in internal/cli), so the CLI keeps
// the exit code, the message and the hint, and an agent learns what to do
// next.
func errAnswer(err error, fields map[string]any) string {
	res := make(map[string]any, len(fields)+4)
	for k, v := range fields {
		res[k] = v
	}
	// Schema-rule refusals name the argument (and format) explicitly so
	// the CLI can word the hint without parsing the text (G130-35). Other
	// answer fields come only from the fields argument — CLIError.Details
	// are not copied.
	var re *ruleError
	if stderrors.As(err, &re) {
		if _, ok := res["argument"]; !ok {
			res["argument"] = re.Arg
		}
		if re.Format != "" {
			if _, ok := res["format"]; !ok {
				res["format"] = re.Format
			}
		}
	}
	var afe *accessFileError
	if stderrors.As(err, &afe) && afe.path != "" {
		if _, ok := res["access_file"]; !ok {
			res["access_file"] = afe.path
		}
	}
	if af, _ := res["access_file"].(string); af != "" {
		if _, ok := res["access_file_note"]; !ok {
			res["access_file_note"] = accessFileNote()
		}
	}
	if _, ok := res["status"]; !ok {
		res["status"] = "error"
	}
	// Several refusals of one call: the first is the answer's error, each
	// is in refusals (clierrors.Refusals). error and refusals are marked
	// untrusted each by its own text: a first refusal of evo leaves error
	// unmarked while a later one of a service marks refusals.
	var untrusted []string
	if all := clierrors.All(err); len(all) > 1 {
		refusals := make([]map[string]any, len(all))
		for i, e := range all {
			r, m, h := errReason(e, res)
			refusals[i] = map[string]any{"reason": r, "error": m}
			if h != "" {
				refusals[i]["hint"] = h
			}
		}
		res["refusals"] = refusals
		for _, e := range all {
			if serviceText(e) {
				untrusted = append(untrusted, "refusals")
				break
			}
		}
		err = all[0]
	}
	// Classify HTTP status and quota strictly from the primary refusal
	// (after all[0] selection) so a secondary refusal never leaks
	// http_status, access_denied, or details.cause onto the top-level error.
	// HTTP 408 (unknown outcome) takes unconditional priority over quota
	// classification so we never claim the request definitely failed.
	st := apiStatus(err)
	isQuota := false
	if st != http.StatusRequestTimeout {
		if code := quotaRefusal(err); code != "" {
			details := map[string]any{}
			if was, _ := res["details"].(map[string]any); was != nil {
				details = maps.Clone(was)
			}
			details["cause"], details["platform_code"] = "quota", code
			res["details"] = details
			isQuota = true
		} else if provision.QuotaCategory(err) {
			details := map[string]any{}
			if was, _ := res["details"].(map[string]any); was != nil {
				details = maps.Clone(was)
			}
			details["cause"] = "quota"
			res["details"] = details
			isQuota = true
		}
	}
	reason, msg, hint := errReason(err, res)
	if httpretry.RouteNotFound(err) {
		// Whatever the client says of a 5xx: the address, not the
		// service's state (D63).
		hint = clierrors.RouteNotFoundHint()
	}
	if isQuota {
		// The same call again fails the same way: say what to read, and
		// what changes the answer. What to free is the person's to decide:
		// the hint does not tell the model to choose what is not needed
		// and delete it.
		hint = quotaHint(false)
	}
	if hint != "" {
		res["hint"] = hint
	}
	res["error"] = msg
	res["reason"] = reason
	if serviceText(err) {
		untrusted = append([]string{"error"}, untrusted...)
	}
	if len(untrusted) > 0 {
		cloudText(res, untrusted...)
	}
	// A refusal of rights reads as such in fields of its own, whatever the
	// service and its reason (decision 21.10): "no role" told apart from
	// the other errors not by the text only.
	if st == 403 {
		res["access_denied"] = true
		res["http_status"] = st
	}
	// The status of the API's answer, when an API answered, for the record
	// of the call (D92) only: a refusal of the platform (4xx) is an outcome
	// known, an error of the server (5xx) is not (intent.OutcomeUnknown;
	// «Риск», conclusion 170, У1). The answer does not carry it: outer
	// takes it out, so 409 and 422 answer alike (CMP-7).
	if st >= 400 && st < 600 {
		res[apiStatusField] = st
	} else if st == 0 && isTypedLocalTimeout(err) {
		res[apiLocalTimeoutField] = true
	}
	if provision.IsIncompleteList(err) || stderrors.Is(err, engine.ErrVMListUnconfirmed) {
		res[stateReadErrorField] = true
	}
	if _, ok := res["hint"]; !ok {
		if h := uncodedHint(err, reason); h != "" {
			res["hint"] = h
		}
	}
	// An image name several images match names them, whichever tool
	// resolved it (image_get, provision, deploy): one answer, not one per
	// handler (Qwen review of #345).
	var amb *images.AmbiguousError
	if stderrors.As(err, &amb) {
		res["candidates"] = imageCandidates(amb)
	}
	return toJSON(res)
}

// errReason is the reason of err as its error answer gives it, the message
// without a leading "CODE: ", and the hint of its CLIError: the one
// classification of an error (errAnswer, isGone). fields are the answer's
// other fields, which uncodedReason reads too.
func errReason(err error, fields map[string]any) (reason, msg, hint string) {
	msg = err.Error()
	// A call the caller cancelled (Ctrl-C, the MCP client's cancel, the
	// server stopping) is INTERRUPTED on both surfaces, whatever request
	// it broke off: not the network, and no hint to check it (D69).
	if stderrors.Is(err, context.Canceled) {
		return clierrors.ReasonInterrupted, msg, ""
	}
	var ce *clierrors.CLIError
	if stderrors.As(err, &ce) {
		if clierrors.IsCode(ce.Code) {
			reason = ce.Code
		}
		hint = ce.Hint
	}
	if code, rest, ok := strings.Cut(msg, ": "); ok && clierrors.IsCode(code) && (reason == "" || reason == code) {
		reason, msg = code, rest
	}
	if reason == "" {
		f := make(map[string]any, len(fields)+1)
		for k, v := range fields {
			f[k] = v
		}
		f["error"] = msg
		reason = uncodedReason(err, f)
	}
	if bareServiceStatus.MatchString(msg) {
		msg = i18n.Tf("%s", "Сервис вернул ошибку: %s", msg)
	}
	return reason, msg, hint
}

// isUUID checks if a string looks like a UUID (xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx).
func isUUID(s string) bool {
	return uuidRe.MatchString(s)
}

func isPlanID(s string) bool {
	return planIDRe.MatchString(s)
}

func isStackJobID(s string) bool {
	return stackJobIDRe.MatchString(s)
}

var (
	uuidRe       = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	planIDRe     = regexp.MustCompile(`^plan-[0-9a-fA-F]{12}$`)
	stackJobIDRe = regexp.MustCompile(`^stk-[0-9a-f]{10}$`)
)

// flavorNameOf is the name of flavor id in the catalogue, "" when not in it.
func flavorNameOf(flavors []*provision.Flavor, id string) string {
	for _, f := range flavors {
		if f.ID == id {
			return f.Name
		}
	}
	return ""
}

// provisionPreview is what provision would create, from the call and the
// configuration only: the zone (zone: the listed zone of cfg.Region, nil
// when not listed), image and flavor as configured (the image name, the
// flavor auto picks and the price need the cloud: completePreview adds
// them).
func provisionPreview(cfg config.Config, zone *provision.AvailabilityZone, args map[string]any, vmName string) engine.CreatePreview {
	noPublicIP, _ := args["no_public_ip"].(bool)
	public := !noPublicIP
	p := engine.CreatePreview{Resource: engine.ResourceVM, Name: vmName,
		PublicIP: &public, SubnetID: stringArg(args, "subnet_id")}
	p.ProjectID, p.ProjectFrom = cfg.ProjectID, cfg.ProjectOrigin
	if v := stringArg(args, "project_id"); v != "" {
		p.ProjectID, p.ProjectFrom = v, "argument"
	}
	vm := deployplan.VMSpec{Name: p.Name,
		Zone:  deployplan.RefSpec{ID: cfg.Region},
		Image: deployplan.RefSpec{ID: cfg.ImageID},
		Disk:  deployplan.DiskSpec{Type: "SSD"}}
	if zone != nil {
		vm.Zone.Name = zone.Name
	}
	if ref := stringArg(args, "image"); ref != "" || (cfg.ImageID == "" && cfg.Image != "") {
		// By name: the CLI resolves it for the preview, the call when it runs.
		ref = firstNonEmptyStr(ref, cfg.Image)
		if images.IsUUID(ref) {
			vm.Image = deployplan.RefSpec{ID: ref}
		} else {
			vm.Image = deployplan.RefSpec{Name: ref}
		}
	}
	if f := cfg.Flavor; f != "" && f != "auto" {
		if isUUID(f) {
			vm.Flavor.ID = f
		} else {
			vm.Flavor.Name = f
		}
	}
	// The image may need a larger disk: the CLI raises it once it has read
	// the image, as provision itself does.
	vm.Disk.SizeGB, _ = provision.BootDiskGB(cfg.DiskSize, 0)
	p.VM = &vm
	if tcp, udp, err := sgrules.ParsePorts(portSpecs(args["ports"])); err == nil {
		p.AddPorts(tcp, udp, stringArg(args, "cidr"))
	}
	if meta, err := metadataArg(args, "image_metadata"); err == nil && len(meta) > 0 {
		p.Add("image_metadata", strings.Join(sortedMetaKeys(meta), ","))
	}
	p.Price()
	return p
}

// completePreview completes the preview of a tool before it answers
// confirmation_required (spec REQ-7, owner's decision Q6): with reads only
// (engine.CompletePreview), the configured project, zone names and, for a
// VM, the flavor, the image, the boot disk it needs, the price (the
// price-calculation API, else the rate card with price_api_error) and the
// network check. The CLI did this itself before it showed the preview, so
// an agent saw less than the command did; now the command only shows what
// the tool answers. eng is the engine the tool has already built, nil for
// the one of the configuration (the CLI's was). Best effort: without an
// engine the preview stays as it is, and without credentials or a cloud
// nothing is read. The error is a refusal the reads found (a VM image the
// project cannot use): the call would be refused after consent.
func (s *Registry) completePreview(ctx context.Context, eng *engine.Engine, p engine.CreatePreview) (engine.CreatePreview, error) {
	if eng == nil {
		var err error
		if eng, err = s.newEngine(nil); err != nil || eng == nil {
			p.Price()
			return p, nil
		}
	}
	if err := eng.CompletePreview(ctx, &p); err != nil {
		return engine.CreatePreview{}, err
	}
	return p, nil
}

// willPreview is the preview of a billable create evo does not price: the
// resource with the key values of its will_create in the order of keys,
// the tool's warnings, and the tariff where its rates are (Price).
func willPreview(resource, name, zone string, will map[string]any, keys []string, warnings ...string) engine.CreatePreview {
	p := engine.CreatePreview{Resource: resource, Name: name}
	if zone != "" {
		p.Zone = &deployplan.RefSpec{Name: zone}
	}
	for _, k := range keys {
		p.Add(k, will[k])
	}
	for _, w := range warnings {
		if w != "" {
			p.Warnings = append(p.Warnings, w)
		}
	}
	p.Price()
	return p
}

// provisionInputError is the refusal of a provision that names no image or
// no zone — both when both are missing, in one answer (Refusals: the image
// first, as before) — with the arguments the call lacks; nil when both
// are set. The
// VM cannot be created whatever the person answers, so the preview refuses
// it before it asks for consent, as the call with confirmed=true does — the
// one check of both (dogfood 1.2.0: the preview said «не задано: зона»,
// asked «Продолжить?», and the call failed after «y»). The project is
// checked before, by engineFor (ProjectRequired). The zone, like the
// project, is configuration (CONFIG_INVALID): the profile keeps it (evo
// configure --region); the image is the call's own (USAGE, as it was). The
// hint names the arguments and the server's settings, for an agent; the
// CLI names its own flags instead, from the argument (toolError). A zone
// that is not set is named by the default zone of the zone list, when it
// has one (engine.DefaultZone, evo vm zones): the hint says the exact
// argument, and fields carry it as default_zone for the CLI's hint (plan
// 1.9, decisions of the owner 17.11, (2)). The list is a read: it is read
// only for that refusal, and a list that cannot be read names no zone.
func provisionInputError(ctx context.Context, eng *engine.Engine) (args []string, fields map[string]any, err error) {
	fields = map[string]any{}
	var errs []error
	if eng.ImageRef() == "" {
		args = append(args, "image")
		errs = append(errs, clierrors.New(clierrors.CodeUsage,
			i18n.T("no image is set (image or image_id)", "не задан образ (image или image_id)"),
			i18n.T("Pass image: a name such as Ubuntu-24.04 or a UUID (image_list), or image_id; the server has no CLOUDRU_IMAGE_ID to default to.",
				"Передайте image — имя (например, Ubuntu-24.04) или UUID (image_list) — или image_id: у сервера не задан CLOUDRU_IMAGE_ID.")))
	}
	if eng.Config.Region == "" {
		args = append(args, "region")
		hint := i18n.T("Pass region: a zone name such as ru.AZ-2 or its UUID (list_zones); the server has no CLOUDRU_REGION to default to.",
			"Передайте region — имя зоны (например, ru.AZ-2) или её UUID (list_zones): у сервера не задан CLOUDRU_REGION.")
		if zones, lerr := listZones(ctx, eng); lerr == nil {
			if z := engine.DefaultZone(zones, engine.ZoneVM); z != nil {
				// The name is the cloud's text: quoted in evo's hint, and
				// the field is declared untrusted («Риск» 286).
				fields["default_zone"] = z.Name
				cloudText(fields, "default_zone")
				hint = i18n.Tf("The default zone is %[1]s (list_zones): pass region: %[1]s; the server has no CLOUDRU_REGION to default to.",
					"Зона по умолчанию — %[1]s (list_zones): передайте region: %[1]s — у сервера не задан CLOUDRU_REGION.", quoteCloud(z.Name))
			}
		}
		errs = append(errs, clierrors.New(clierrors.CodeConfigInvalid,
			i18n.T("no availability zone is set (region)", "не задана зона доступности (region)"), hint))
	}
	return args, fields, clierrors.Join(errs...)
}

// resolveVMZone resolves the zone of a new VM — eng.Config.Region: the region
// argument, else CLOUDRU_REGION or the profile — to the UUID of the listed
// zone by engine.ResolveZoneRef, the rule of evo deploy, in place, and
// returns that zone and the list. The zone is nil, with no error, for a
// UUID the list lacks or could not be read for: the create call answers
// for it.
func resolveVMZone(ctx context.Context, eng *engine.Engine) (*provision.AvailabilityZone, []*provision.AvailabilityZone, error) {
	zones, err := listZones(ctx, eng)
	zone, err := engine.ResolveZoneRef(zones, err, eng.Config.Region)
	if err != nil {
		return nil, zones, err
	}
	if zone != nil {
		eng.Config.Region = zone.ID
	}
	return zone, zones, nil
}

// listZones reads the zone list with the engine's token; an engine without
// credentials or a cloud reads nothing.
func listZones(ctx context.Context, eng *engine.Engine) ([]*provision.AvailabilityZone, error) {
	if eng.Auth == nil || eng.Cloud == nil {
		return nil, stderrors.New(i18n.T("no cloud to read the zones from", "нет облака, чтобы прочитать зоны"))
	}
	tok, err := eng.Auth.Token(ctx)
	if err != nil {
		return nil, err
	}
	eng.Cloud.SetToken(tok.Value)
	return eng.Cloud.ListAvailabilityZones(ctx)
}
