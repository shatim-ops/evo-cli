// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package sgrules

import (
	"fmt"
	"strings"

	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

const (
	create    = "create"
	reuse     = "reuse"
	groupOnly = "group_only"
	unchecked = "not_checked"
	keep      = "keep"
	managed   = "managed"
)

// PortReason is a public code, never a cloud error or a resource reference.
type PortReason string

const (
	PortProjectBoundary   PortReason = "project_boundary"
	PortInvalidVMState    PortReason = "invalid_vm_state"
	PortComposeUnreadable PortReason = "compose_unreadable"
	PortMissingParameters PortReason = "missing_parameters"
	PortAuthOrPermission  PortReason = "auth_or_permission"
	PortCloudReadFailed   PortReason = "cloud_read_failed"
)

var portReasons = map[PortReason]struct{ en, ru string }{
	PortProjectBoundary:   {"The deployment is outside the selected project.", "Развёртывание за пределами выбранного проекта."},
	PortInvalidVMState:    {"The deployment is being destroyed or is in an error state.", "Развёртывание удаляется или находится в состоянии ошибки."},
	PortComposeUnreadable: {"Could not read the Compose file.", "Не удалось прочитать compose-файл."},
	PortMissingParameters: {"Required project or network settings are missing.", "Для проверки не хватает параметров сети или проекта."},
	PortAuthOrPermission:  {"Authentication failed or access was denied.", "Не удалось пройти аутентификацию или получить доступ."},
	PortCloudReadFailed:   {"Could not read the network configuration from the cloud.", "Не удалось прочитать настройки сети из облака."},
}

type PortRule struct {
	Port          string `json:"port"`
	Action        string `json:"action"`
	DestroyAction string `json:"destroy_action,omitempty"`
}

// PortPreview describes the compose port step before consent. Lines are always
// English on the wire. HumanLines renders the same decisions in the CLI locale.
type PortPreview struct {
	Status string     `json:"status"`
	Reason PortReason `json:"reason,omitempty"`
	Source string     `json:"source"`
	Rules  []PortRule `json:"rules"`
	Lines  []string   `json:"lines"`
}

func portPreview(status, cidr string, rules []PortRule, reason PortReason) *PortPreview {
	p := &PortPreview{Status: status, Source: Source(cidr), Rules: rules, Reason: reason}
	p.Lines = p.lines(func(en, _ string) string { return en })
	return p
}

func UncheckedPorts(cidr string, reason PortReason) *PortPreview {
	if _, ok := portReasons[reason]; !ok {
		reason = PortCloudReadFailed
	}
	return portPreview(unchecked, cidr, []PortRule{}, reason)
}

func NoPortChanges(cidr string) *PortPreview {
	return portPreview("not_applicable", cidr, []PortRule{}, "")
}

const noRecordedGroup = "The deployment has no recorded security group for port rules."

func NoRecordedGroup(cidr string) *PortPreview {
	p := NoPortChanges(cidr)
	p.Lines = []string{noRecordedGroup}
	return p
}

// PreviewPorts accepts a complete snapshot of the selected group.
func PreviewPorts(sf *state.File, rec *state.DeploymentRecord, sgID string, rules []*provision.SGRule, tcp, udp []int, cidr string) *PortPreview {
	ownership := cleanupOwnership(sf, rec, sgID)
	ports := make([]PortRule, 0, len(tcp)+len(udp))
	source := Source(cidr)
	for _, set := range []struct {
		proto string
		ports []int
	}{{"tcp", tcp}, {"udp", udp}} {
		for _, port := range set.ports {
			match := classifyPort(rules, set.proto, port, source)
			key := PortKey(set.proto, port)
			ports = append(ports, PortRule{Port: key, Action: match.action, DestroyAction: ownership.fate(key, match.covering)})
		}
	}
	return portPreview("checked", source, ports, "")
}

// Only records involved in this VM's cleanup can claim a rule. A label
// identifies an unrecorded rule, as in FindLabeled.
type ownership struct {
	held       map[string]bool // rule ID in this group -> held by a cleanup target
	activeVM   string
	pendingVMs map[string]bool
	incomplete map[string]bool // a legacy receipt cannot identify the rule
}

func cleanupOwnership(sf *state.File, rec *state.DeploymentRecord, sgID string) ownership {
	o := ownership{held: map[string]bool{}, pendingVMs: map[string]bool{}, incomplete: map[string]bool{}}
	pending := Pending(sf)
	targets := make(map[string]bool, len(pending)+1)
	for _, id := range pending {
		targets[id] = true
	}
	if rec != nil {
		targets[rec.ID] = true
		o.activeVM = rec.VMID
	}
	for _, d := range sf.Deployments {
		target := targets[d.ID]
		if d.Status == "destroyed" && d.PendingRuleScan != nil && d.VMID != "" {
			o.pendingVMs[d.VMID] = true
		}
		for _, r := range d.OpenedRules {
			if target && (r.ID == "" || r.SecurityGroupID == "") {
				o.incomplete[KeyOf(r.Port)] = true
			}
			if r.SecurityGroupID == sgID && r.ID != "" {
				o.held[r.ID] = target || o.held[r.ID]
			}
		}
	}
	return o
}

func (o ownership) fate(port string, covering []*provision.SGRule) string {
	var fate string
	for _, r := range covering {
		if r.ID == "" || o.incomplete[port] {
			return unchecked
		}
		owned, held := o.held[r.ID]
		current := keep
		vm := labelVM(r.Description)
		if owned || o.pendingVMs[vm] || !held && vm != "" && vm == o.activeVM {
			current = managed
		}
		if fate != "" && fate != current {
			return unchecked
		}
		fate = current
	}
	return fate
}

func (p *PortPreview) HumanLines() []string { return p.lines(i18n.T) }

func (p *PortPreview) lines(tr func(string, string) string) []string {
	switch p.Status {
	case unchecked:
		line := tr("Security group rules were not checked. Which rules deploy will add is unknown.", "Правила группы безопасности не проверены. Какие правила добавит deploy, неизвестно.")
		if why, ok := portReasons[p.Reason]; ok {
			line += " " + tr(why.en, why.ru) + " (" + string(p.Reason) + ")"
		}
		return []string{line}
	case "not_applicable":
		if len(p.Lines) == 1 && p.Lines[0] == noRecordedGroup {
			return []string{tr(noRecordedGroup, "У развёртывания не записана группа безопасности для правил портов.")}
		}
		return []string{tr("Compose has no published ports requiring security group rules.", "В compose нет опубликованных портов для правил группы безопасности.")}
	}
	var lines []string
	for _, action := range []string{create, reuse, groupOnly} {
		for _, fate := range []string{"", keep, managed, unchecked} {
			var ports []string
			for _, r := range p.Rules {
				if r.Action == action && r.DestroyAction == fate {
					ports = append(ports, r.Port)
				}
			}
			if len(ports) == 0 {
				continue
			}
			var format string
			switch action {
			case create:
				format = tr("Deploy will create ingress rules for %s.", "Deploy создаст входящие правила для %s.")
			case reuse:
				format = tr("Deploy will reuse existing rules for %s.", "Deploy использует существующие правила для %s.")
			case groupOnly:
				format = tr("Only other security groups can reach %s (group_only). Deploy will skip adding rules.", "Доступ к %s разрешён только из других групп безопасности. Deploy пропустит добавление правил.")
			}
			line := fmt.Sprintf(format, strings.Join(ports, ", "))
			switch fate {
			case keep:
				line += tr(" Destroy will keep them.", " Destroy сохранит их.")
			case managed:
				line += tr(" These rules are managed during deployment cleanup.", " Эти правила учитываются при уборке развёртывания.")
			case unchecked:
				line += tr(" The cleanup outcome is unknown (not_checked).", " Результат для правил при удалении развёртывания не проверен.")
			}
			lines = append(lines, line)
		}
	}
	return lines
}
