// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/confirm"
	"github.com/shatim-ops/evo-cli/internal/deployplan"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/floatingip"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/pricing"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/sgrules"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// costNote goes next to a rate-card price shown before an operation
// (internal/pricing): the price-calculation API of Cloud.ru was not asked
// or gave none.
const costNote = "evo rate-card estimate, not a bill"

// apiCostNote goes next to a price of the price-calculation API.
const apiCostNote = "Cloud.ru price-calculation API, not a bill; image license not included"

func costNoteText() string {
	return i18n.T(costNote, "оценка по тарифной карте evo, а не счёт")
}

// apiDiskCostNote goes next to a price of a disk alone from the
// price-calculation API: no image, so no license to leave out.
const apiDiskCostNote = "Cloud.ru price-calculation API, not a bill"

// costNoteFor is the note of a price, by its source.
func costNoteFor(cost pricing.Estimate) string {
	switch cost.Source {
	case pricing.SourceAPI:
		return i18n.T(apiCostNote, "по API расчёта цены Cloud.ru, а не счёт; без лицензии образа")
	case pricing.SourceAPIDisk:
		return i18n.T(apiDiskCostNote, "по API расчёта цены Cloud.ru, а не счёт")
	}
	return costNoteText()
}

// previewLabel is the name of a preview line, padded so the values line up;
// a longer name ("пространство имён") keeps one space before its value.
func previewLabel(en, ru string) string {
	label, width := ru+":", 12
	if i18n.Lang() == i18n.EN {
		label, width = en+":", 11
	}
	if utf8.RuneCountInString(label) >= width {
		return label + " "
	}
	return fmt.Sprintf("%-*s", width, label)
}

// errDryRun stops provisionVM before the VM is created; Deploy turns it into
// success.
var errDryRun = i18n.Err("dry run", "предпросмотр")

// confirmOptions wires confirm.Ask to the engine's printer: results to its
// writer, previews and prompts to its error writer.
func (e *Engine) confirmOptions(yes, dryRun, noPrompt bool) confirm.Options {
	return confirm.Options{
		Yes:      yes,
		DryRun:   dryRun,
		NoPrompt: noPrompt,
		JSON:     e.Printer.IsJSON(),
		Out:      e.Printer.Writer(),
		Err:      e.Printer.ErrWriter(),
	}
}

// deployPreview describes the VM about to be created, priced as the MCP
// deploy_plan prices it (deployplan.PriceVM: the price-calculation API, else
// the rate card). Lookups of names are best effort: the preview falls back
// to the IDs rather than failing the deploy.
func (e *Engine) deployPreview(ctx context.Context, req provision.CreateVMRequest, img *provision.ImageDetail, diskTypeID string, network vmNetwork, ports, udpPorts []int, cidr string) confirm.Preview {
	vm := deployplan.VMSpec{
		Name:   req.Name,
		Flavor: deployplan.FlavorSpec{Name: req.FlavorName},
		Image:  deployplan.RefSpec{Name: req.ImageName},
		Zone:   deployplan.RefSpec{ID: req.AvailabilityZoneID, Name: req.AvailabilityZoneID},
	}
	if img != nil {
		vm.Image.ID = img.ID
	}
	if flavors, err := e.Cloud.ListFlavors(ctx); err == nil {
		for _, f := range flavors {
			if f.Name == req.FlavorName || f.ID == req.FlavorName {
				vm.Flavor = deployplan.SpecOf(f)
				break
			}
		}
	}
	if zones, err := e.zoneList(ctx); err == nil {
		for _, z := range zones {
			if z.ID == req.AvailabilityZoneID {
				vm.Zone.Name = z.Name
				break
			}
		}
	}
	if img != nil && img.Name != "" {
		vm.Image.Name = img.Name
	}
	if len(req.Disks) > 0 {
		vm.Disk = deployplan.DiskSpec{SizeGB: req.Disks[0].Size, Type: req.Disks[0].DiskTypeName, TypeID: diskTypeID}
	}
	cost := deployplan.PriceVM(ctx, e.Cloud, deployplan.PriceInput{ProjectID: req.ProjectID, VM: vm, PublicIP: true,
		Marketplace: img != nil && img.Type == provision.ImageTypeMarketplace})

	lines := []string{
		previewLabel("project", "проект") + projectText(req.ProjectID, e.projectFrom(nil)),
		previewLabel("flavor", "flavor") + flavorText(vm.Flavor),
		previewLabel("zone", "зона") + refText(vm.Zone),
		previewLabel("image", "образ") + refText(vm.Image),
		bootDiskLine(vm.Disk.SizeGB),
		previewLabel("network", "сеть") + i18n.Tf("subnet %s, security group %s", "подсеть %s, группа безопасности %s",
			quotePreview(firstNonEmpty(network.SubnetName, network.SubnetID)), quotePreview(firstNonEmpty(network.SecurityGroup, network.SecurityGroupID))),
		publicIPLine(true, ""),
		previewLabel("upload", "загрузка") + SSHUpload(""),
	}
	var exposed CreatePreview
	exposed.SetMarketplace(img != nil && img.Type == provision.ImageTypeMarketplace)
	exposed.AddPorts(ports, udpPorts, cidr)
	exposed.PortsGroup(network.SecurityGroup)
	if len(exposed.Params) > 0 {
		lines = append(lines, portsLine(paramValue(exposed.Params[0].Value), sgrules.Source(cidr), PreviewText(network.SecurityGroup)))
	}
	lines = append(lines, vmCostLines(cost, vm.Flavor.VCPUs > 0)...)
	quota := e.quotaCheck(ctx, req.ProjectID)
	if l := quota.line(); l != "" {
		lines = append(lines, l)
	}
	for _, w := range exposed.Warnings {
		lines = append(lines, previewLabel("warning", "внимание")+w)
	}
	details := map[string]any{
		"project_id":     req.ProjectID,
		"project_from":   e.projectFrom(nil),
		"vm":             vm,
		"floating_ip":    true,
		"subnet_id":      network.SubnetID,
		"security_group": map[string]string{"id": network.SecurityGroupID, "name": network.SecurityGroup},
		"open_ports":     ports,
		"open_udp_ports": udpPorts,
		"cost":           cost,
		"cost_note":      costNoteFor(cost),
	}
	return confirm.Preview{
		Action:  "deploy",
		Summary: i18n.Tf("create VM %s (%s) in %s", "создать ВМ %s (%s) в зоне %s", vm.Name, vm.Flavor.Name, vm.Zone.Name),
		Lines:   lines,
		Details: details,
	}
}

func addPortPreview(p *confirm.Preview, ports *sgrules.PortPreview) {
	p.Details.(map[string]any)["port_rules"] = ports
	p.Lines = append(p.Lines, ports.HumanLines()...)
}

// flavorText is the flavor of a preview: its name and, when known, its
// size, the guaranteed share of a vCPU, the GPUs and spot — each only as
// the catalogue says it (С5: no field, no word).
func flavorText(f deployplan.FlavorSpec) string {
	s := f.Name
	if f.VCPUs > 0 {
		s += i18n.Tf(" (%d vCPU", " (%d vCPU", f.VCPUs)
		if f.Share != "" {
			s += i18n.Tf(", vCPU share %s", ", доля vCPU %s", f.Share)
		}
		s += i18n.Tf(", %d GB RAM", ", %d ГБ RAM", f.RAMGB)
		if f.GPU > 0 {
			s += i18n.Tf(", %d GPU", ", %d GPU", f.GPU)
		}
		s += ")"
	}
	if f.Spot {
		s += i18n.T(", spot: the VM may be stopped by the platform", ", spot: платформа может остановить ВМ")
	}
	return s
}

// bootDiskLine is the boot disk of a VM preview.
func bootDiskLine(sizeGB int) string {
	return previewLabel("disk", "диск") + i18n.Tf("%d GB boot disk (priced at the SSD rate)",
		"загрузочный, %d ГБ (цена по тарифу SSD)", sizeGB)
}

// publicIPLine says whether a VM preview gets a public address and how.
func publicIPLine(public bool, action string) string {
	if !public {
		return previewLabel("public IP", "внешний IP") + i18n.T("none (private VM, no floating IP)", "нет (ВМ без floating IP)")
	}
	switch action {
	case "attached":
		return previewLabel("public IP", "внешний IP") + i18n.T("existing floating IP already attached to the VM (no new floating IP will be created)", "используется уже привязанный к ВМ floating IP (новый floating IP не создаётся)")
	case "reuse":
		return previewLabel("public IP", "внешний IP") + i18n.T("existing floating IP will be reused and attached (no new floating IP will be created)", "будет использован и привязан существующий floating IP (новый floating IP не создаётся)")
	case "foreign":
		return previewLabel("public IP", "внешний IP") + i18n.T("recorded floating IP is attached to another resource (no new floating IP will be created; check attachment)", "сохранённый floating IP привязан к другому ресурсу (новый floating IP не создаётся; проверьте привязку)")
	default:
		return previewLabel("public IP", "внешний IP") + i18n.T("a floating IP will be created and attached", "будет создан и привязан floating IP")
	}
}

// continuationPublicIPLine describes the public IP step when continuing an
// existing VM, without promising to create a new floating IP.
func continuationPublicIPLine(public bool, recordedFIPID string) string {
	if !public {
		return previewLabel("public IP", "внешний IP") + i18n.T("none (private VM, no floating IP)", "нет (ВМ без floating IP)")
	}
	if id := strings.TrimSpace(recordedFIPID); id != "" {
		return previewLabel("public IP", "внешний IP") + i18n.Tf(
			"confirm or reuse recorded floating IP %s (no second address will be created)",
			"подтвердить или использовать сохранённый floating IP %s (второй адрес не создаётся)",
			PreviewText(id))
	}
	return previewLabel("public IP", "внешний IP") + i18n.T(
		"confirm existing floating IP or attach one if needed",
		"подтвердить существующий floating IP или привязать адрес при необходимости")
}

// vmCostLines is the price of a VM preview with its source: the
// price-calculation API, or the rate card — then marked as an estimate,
// with why the API gave no price when it was asked. Without the flavor size
// the compute part of an estimate may be missing from the total. A
// marketplace image gets a line that its license is not in the price.
func vmCostLines(cost pricing.Estimate, sizeKnown bool) []string {
	var lines []string
	if cost.Source == pricing.SourceAPI {
		lines = append(lines, apiCostLine(cost))
	} else {
		computePart := i18n.Tf("compute %.2f", "вычисления %.2f", cost.ComputeMonthlyRub)
		if cost.HourlyRub > 0 {
			computePart = i18n.Tf("compute %.2f, %g/hour", "вычисления %.2f, %g в час", cost.ComputeMonthlyRub, cost.HourlyRub)
		}
		parts := computePart + i18n.Tf(" + disk %.2f", " + диск %.2f", cost.DiskMonthlyRub)
		if cost.FloatingIPMonthlyRub > 0 {
			parts += i18n.Tf(" + floating IP %.2f", " + floating IP %.2f", cost.FloatingIPMonthlyRub)
		}
		line := previewLabel("cost", "цена") + i18n.Tf("~%.2f %s/month (%s), %s", "~%.2f %s в месяц (%s), %s",
			cost.TotalMonthlyRub, cost.Currency, parts, costNoteText())
		if !sizeKnown {
			line += i18n.T("; flavor size unknown, compute may be missing from the total",
				"; размер flavor неизвестен, вычисления могут не войти в итог")
		}
		lines = append(lines, line)
		if cost.PriceAPIError != "" {
			lines = append(lines, previewLabel("API price", "цена API")+i18n.Tf("none (%s), the estimate is shown",
				"не получена (%s), показана оценка", cost.PriceAPIError))
		}
	}
	if cost.LicenseNote != "" {
		lines = append(lines, previewLabel("license", "лицензия")+cost.LicenseNote)
	}
	return lines
}

// apiCostLine is a price of the price-calculation API: the totals and, when
// the components add up to one of them, what makes the month.
func apiCostLine(cost pricing.Estimate) string {
	line := previewLabel("cost", "цена") + i18n.Tf("~%.2f %s/month, %.2f/hour", "~%.2f %s в месяц, %.2f в час",
		cost.TotalMonthlyRub, cost.Currency, cost.TotalHourlyRub)
	if b := cost.Breakdown; b != nil && b.Period != "unknown" {
		vmPart := i18n.Tf("VM %.2f", "ВМ %.2f", cost.ComputeMonthlyRub)
		if cost.HourlyRub > 0 {
			vmPart = i18n.Tf("VM %.2f, %g/hour", "ВМ %.2f, %g в час", cost.ComputeMonthlyRub, cost.HourlyRub)
		}
		parts := []string{vmPart, i18n.Tf("disk %.2f", "диск %.2f", cost.DiskMonthlyRub)}
		if cost.FloatingIPMonthlyRub > 0 {
			parts = append(parts, i18n.Tf("floating IP %.2f", "floating IP %.2f", cost.FloatingIPMonthlyRub))
		}
		if rest := cost.TotalMonthlyRub - cost.ComputeMonthlyRub - cost.DiskMonthlyRub - cost.FloatingIPMonthlyRub; rest > 0.02 { // beyond rounding
			parts = append(parts, i18n.Tf("other %.2f", "прочее %.2f", rest))
		}
		line += " (" + strings.Join(parts, " + ") + ")"
	} else if cost.HourlyRub > 0 {
		line += i18n.Tf(", compute %g/hour", ", вычисления %g в час", cost.HourlyRub)
	}
	return line + ", " + costNoteFor(cost)
}

// redeployCreates are the billable resources an update of rec makes.
func redeployCreates(rec *state.DeploymentRecord) []string {
	if needsFloatingIP(rec) {
		return []string{"floating_ip"}
	}
	return []string{}
}

func redeployFloatingIPActionLine(action string) string {
	switch action {
	case "attached":
		return i18n.T("existing floating IP is already attached to the VM (no new floating IP will be created)",
			"к ВМ уже привязан существующий floating IP (новый floating IP не создаётся)")
	case "reuse":
		return i18n.T("the VM has no public IP: an existing floating IP will be reused and attached (no new floating IP will be created)",
			"у ВМ нет внешнего IP: будет использован и привязан существующий floating IP (новый floating IP не создаётся)")
	case "foreign":
		return i18n.T("recorded floating IP is attached to another resource (no new floating IP will be created; check attachment)",
			"сохранённый floating IP привязан к другому ресурсу (новый floating IP не создаётся; проверьте привязку)")
	default:
		return ""
	}
}

// redeployPreview describes an update of an already running VM;
// composeChanged: the compose file is not the deployed one — else the
// update is --force, or (force false) the retry of a deploy that did not
// finish.
func redeployPreview(rec *state.DeploymentRecord, project, from string, composeChanged, force, probed bool, reach error) confirm.Preview {
	lines := []string{
		previewLabel("project", "проект") + projectText(project, from),
		i18n.T("upload the compose file to the existing VM and run 'docker compose up -d'",
			"загрузить compose-файл на существующую ВМ и выполнить 'docker compose up -d'"),
		previewLabel("upload", "загрузка") + SSHUpload(rec.VMIP),
	}
	switch {
	case composeChanged:
	case force:
		lines = append(lines, i18n.T("the compose file has not changed: redeployed because of --force",
			"compose-файл не изменился: развёртывание заново из-за --force"))
	default:
		lines = append(lines, i18n.Tf("the compose file has not changed: the last deploy did not finish (%s), this one retries it",
			"compose-файл не изменился: прошлый deploy не завершился (%s), этот повторяет его", rec.Status))
	}
	creates := redeployCreates(rec)
	if len(creates) > 0 {
		lines = append(lines, i18n.T("the VM has no public IP: a floating IP is created and attached to it (billed); destroy releases it",
			"у ВМ нет внешнего IP: будет создан и привязан floating IP (тарифицируется); destroy его освободит"))
	} else {
		lines = append(lines, i18n.T("no new resources are created", "новые ресурсы не создаются"))
	}
	if rec.SecurityGroupID != "" {
		lines = append(lines, i18n.Tf("ports of the compose file not yet open are opened in security group %s"+
			"; ports already open there are left as they are, destroy deletes only the rules deploy creates",
			"ещё не открытые порты compose-файла открываются в группе безопасности %s"+
				"; уже открытые остаются как есть, destroy удалит только правила, которые создаст deploy", groupText(rec)))
	}
	details := map[string]any{"project_id": project, "vm_id": rec.VMID, "vm_ip": rec.VMIP, "creates": creates,
		"update": true, "compose_changed": composeChanged, "upload": SSHUpload(rec.VMIP)}
	if probed {
		details["ssh_reachable"] = reach == nil
		if reach != nil {
			details["ssh_probe_error"] = SSHProbeClass(reach)
			lines = append(lines, previewLabel("ssh", "ssh")+i18n.Tf("port 22 does not answer from this host (ssh_reachable: false, %s)",
				"порт 22 не отвечает с этого хоста (ssh_reachable: false, %s)", SSHProbeClass(reach)),
				previewLabel("warning", "внимание")+SSHUnreachable(rec.VMIP, reach))
		} else {
			lines = append(lines, previewLabel("ssh", "ssh")+i18n.T("port 22 answers from this host (ssh_reachable: true)",
				"порт 22 отвечает с этого хоста (ssh_reachable: true)"))
		}
	}
	summary := i18n.Tf("update VM %s", "обновить ВМ %s", vmText(rec))
	if rec.VMIP != "" {
		summary += ", " + rec.VMIP
	}
	return confirm.Preview{
		Action:  "deploy",
		Summary: summary,
		Lines:   lines,
		Details: details,
	}
}

// RedeployFloatingIPLine renders the floating IP name line for a deploy update
// preview, passing the cloud/planned name through PreviewText so control
// characters and line breaks are escaped consistently across all surfaces.
func RedeployFloatingIPLine(name string) string {
	if name == "" {
		return ""
	}
	return previewLabel("floating IP name", "имя floating IP") + PreviewText(name)
}

func addRedeployFloatingIPPreview(preview *confirm.Preview, fip BootFIPPreview) {
	if preview == nil {
		return
	}
	action := fip.PreviewAction()
	if replacement := redeployFloatingIPActionLine(action); replacement != "" {
		createPrefix := i18n.T("the VM has no public IP: a floating IP is created", "у ВМ нет внешнего IP: будет создан и привязан floating IP")
		for i, line := range preview.Lines {
			if strings.HasPrefix(line, createPrefix) {
				preview.Lines[i] = replacement
				break
			}
		}
		if details, ok := preview.Details.(map[string]any); ok {
			details["creates"] = []string{}
			details["floating_ip_action"] = action
		}
	}
	if fip.Name == "" {
		return
	}
	preview.Lines = append(preview.Lines, RedeployFloatingIPLine(fip.Name))
	if details, ok := preview.Details.(map[string]any); ok {
		details["floating_ip_name"] = fip.Name
		if !fip.Checked && fip.Err != nil {
			details["floating_ip_name_checked"] = false
		}
	}
}

// groupText is the security group of a deployment: its name and ID.
func groupText(rec *state.DeploymentRecord) string {
	return named(rec.SecurityGroupName, rec.SecurityGroupID)
}

// destroyResource is one entry of the destroy preview.
type destroyResource struct {
	Type    string `json:"type"`
	ID      string `json:"id,omitempty"`
	Name    string `json:"name,omitempty"`
	Address string `json:"address,omitempty"`
	Action  string `json:"action"`
	Note    string `json:"note,omitempty"`
}

// rulePreview lists the port rules destroy deletes or keeps for the given
// deployments, with a warning about the group being shared.
func rulePreview(sf *state.File, ids []string, labeled []sgrules.Planned) ([]destroyResource, []string) {
	var res []destroyResource
	var lines []string
	deleting := false
	for _, p := range append(sgrules.Plan(sf, ids...), labeled...) {
		label := sgrules.Label(p.Rule.Port)
		if p.ManualCheck != "" {
			res = append(res, destroyResource{Type: "security_group_rule", ID: p.Rule.ID, Address: p.Rule.Port, Action: "keep", Note: p.ManualCheck})
			lines = append(lines, label+": "+p.ManualCheck)
			continue
		}
		if p.KeptFor != "" {
			note := i18n.T("still needed by deployment ", "нужно развёртыванию ") + strconv.Quote(p.KeptFor)
			res = append(res, destroyResource{Type: "security_group_rule", ID: p.Rule.ID, Address: p.Rule.Port, Action: "keep", Note: note})
			lines = append(lines, i18n.Tf("keep the rule for port %s in security group %s (%s)",
				"оставить правило для порта %s в группе безопасности %s (%s)", label, strconv.Quote(p.Rule.SecurityGroupID), note))
			continue
		}
		deleting = true
		r := destroyResource{Type: "security_group_rule", ID: p.Rule.ID, Address: p.Rule.Port, Action: "delete"}
		line := i18n.Tf("delete the rule %s opening port %s in security group %s",
			"удалить правило %s, которое открывает порт %s в группе безопасности %s", strconv.Quote(p.Rule.ID), label, strconv.Quote(p.Rule.SecurityGroupID))
		if p.RecordID == "" {
			// Found by the VM's label (P6): opened for this VM from
			// another folder, or kept by none.
			r.Note = i18n.T("labelled for this VM, not recorded in this folder", "помечено для этой ВМ, в этой папке не записано")
			line += " (" + r.Note + ")"
		} else if rec := sf.FindDeployment(p.RecordID); rec != nil && rec.Status == "destroyed" {
			r.Note = i18n.T("left by an earlier destroy", "осталось от прошлого destroy")
			line += " (" + r.Note + ")"
		}
		res = append(res, r)
		lines = append(lines, line)
	}
	if deleting {
		// Other projects cannot be seen from this state: a VM deployed from
		// another directory may rely on a rule this deploy created.
		lines = append(lines, i18n.T("the security group is shared: other VMs in it that rely on these ports lose them too "+
			"(re-run 'evo deploy --force' in their directory to reopen)",
			"группа безопасности общая: другие ВМ в ней, которым нужны эти порты, тоже их потеряют "+
				"(чтобы открыть снова, выполните 'evo deploy --force' в их каталоге)"))
	}
	return res, lines
}

// pendingRulesPreview is the preview of a destroy that only finishes the
// rules an earlier destroy could not delete.
func pendingRulesPreview(sf *state.File, pending []string, unchecked error) confirm.Preview {
	res, lines := rulePreview(sf, pending, nil)
	if unchecked != nil {
		res = append(res, destroyResource{Type: "security_group_rule", Action: "unchecked", Note: clerrors.Reason(unchecked)})
		lines = append(lines, UncheckedRules(unchecked))
	}
	var targetArgs map[string]string
	if len(pending) == 1 {
		if rec := sf.FindDeployment(pending[0]); rec != nil {
			targetArgs = destroyTargetArgs(rec.VMID, RecordedCleanupProject(sf, rec))
		}
	}
	return confirm.Preview{
		TargetArgs: targetArgs,
		Action:     "destroy",
		Summary: i18n.T("delete security group rules left by an earlier destroy",
			"удалить правила группы безопасности, оставшиеся от прошлого destroy"),
		Lines:   lines,
		Details: map[string]any{"resources": res},
	}
}

// destroyPreviewWithRetained lists what destroy deletes and what it leaves behind.
func destroyPreviewWithRetained(rec *state.DeploymentRecord, sf *state.File, pending []string, labeled []sgrules.Planned, unchecked error, left *OpenLeft, project, from string, made time.Time, madeErr error, fip DestroyFIPPreviewDecision, retained RetainedFloatingIPCheck, priorRetained PriorRetainedFIP) confirm.Preview {
	res := []destroyResource{
		{Type: "vm", ID: rec.VMID, Name: rec.VMName, Address: rec.VMIP, Action: "delete",
			Note: i18n.T("all data on its disks is lost", "все данные на её дисках будут потеряны")},
	}
	lines := []string{
		previewLabel("project", "проект") + projectText(project, from),
		i18n.Tf("delete VM %s and all data on its disks", "удалить ВМ %s и все данные на её дисках", vmText(rec)),
	}
	// Whether this folder's evo made the VM (P3): information, not a
	// boundary.
	prov := ProvenanceOf(ProvenanceVM, rec.VMID, made, madeErr, sf, nil)
	lines = append(lines, ProvenanceLine(prov))
	fipID := firstNonEmpty(fip.ID, rec.FloatingIPID)
	fipAddr := firstNonEmpty(fip.Address, rec.VMIP)
	if fip.RecheckBinding && rec.NeedsFIPReleaseCheck() {
		// Only the presentation is conditional. The original conflict
		// still blocks release until a fresh check succeeds.
		fip.Action = DestroyFIPRelease
	}
	switch fip.Action {
	case DestroyFIPKeep, DestroyFIPConflict:
		if fipAddr != "" || fipID != "" {
			res = append(res, destroyResource{Type: "floating_ip", ID: fipID, Address: fipAddr, Action: "keep", Note: fip.Reason})
			lines = append(lines, i18n.Tf("keep floating IP %s (%s)", "оставить floating IP %s (%s)", fipLabel(fipAddr, fipID), fip.Reason))
		}
	case DestroyFIPAlreadyGone:
		if fipAddr != "" || fipID != "" {
			res = append(res, destroyResource{Type: "floating_ip", ID: fipID, Address: fipAddr, Action: "already_gone", Note: fip.Reason})
			lines = append(lines, i18n.Tf("floating IP %s is already absent in the cloud (no release needed)", "floating IP %s уже отсутствует в облаке (освобождение не требуется)", fipLabel(fipAddr, fipID)))
		}
	case DestroyFIPRelease:
		if fipAddr != "" || fipID != "" {
			if rec.NeedsFIPReleaseCheck() {
				note := i18n.T(
					"binding unconfirmed — on delete, evo will re-verify ownership in the cloud: it will be released only if confirmed on this VM (or matching recorded IP), otherwise kept for manual review",
					"привязка не подтверждена — при удалении evo перепроверит принадлежность адреса этой ВМ в облаке: освободит только если облако подтвердит привязку к этой ВМ (или записанный адрес), иначе сохранит для ручной проверки")
				res = append(res, destroyResource{Type: "floating_ip", ID: fipID, Address: fipAddr, Action: "release_if_confirmed", Note: note})
				lines = append(lines, i18n.Tf("floating IP %s: %s", "floating IP %s: %s", fipLabel(fipAddr, fipID), note))
			} else {
				// The public address of a deployed VM is a floating IP; destroy
				// releases it after the VM (by floating_ip_id, else by address).
				res = append(res, destroyResource{Type: "floating_ip", ID: fipID, Address: fipAddr, Action: "release"})
				lines = append(lines, i18n.Tf("release floating IP %s", "освободить floating IP %s", fipLabel(fipAddr, fipID)))
			}
		}
	}
	// The addresses asked for this VM with no answer (floatingip): evaluate
	// with the same readiness, DeletingState(EffectiveState()), and conflict
	// rules as execution so preview matches what destroy will actually do.
	if len(fip.Lost) > 0 {
		for _, item := range fip.Lost {
			if fip.Action != "" && fipID != "" && item.ID == fipID {
				continue
			}
			label := lostFIPLabel(item)
			switch item.Action {
			case DestroyFIPKeep, DestroyFIPConflict:
				res = append(res, destroyResource{Type: "floating_ip", ID: item.ID, Name: item.Name, Address: item.Address, Action: "keep", Note: item.Reason})
				lines = append(lines, i18n.Tf("keep floating IP %s (%s)", "оставить floating IP %s (%s)", label, item.Reason))
			case DestroyFIPAlreadyGone:
				res = append(res, destroyResource{Type: "floating_ip", ID: item.ID, Name: item.Name, Address: item.Address, Action: "already_gone", Note: item.Reason})
				lines = append(lines, i18n.Tf("floating IP %s is already absent in the cloud (no release needed)", "floating IP %s уже отсутствует в облаке (освобождение не требуется)", label))
			case DestroyFIPRelease:
				res = append(res, destroyResource{Type: "floating_ip", ID: item.ID, Name: item.Name, Address: item.Address, Action: "release", Note: item.Reason})
				if item.Reason != "" {
					lines = append(lines, i18n.Tf("release floating IP %s (%s)", "освободить floating IP %s (%s)", label, item.Reason))
				} else {
					lines = append(lines, i18n.Tf("release floating IP %s", "освободить floating IP %s", label))
				}
			default:
				res = append(res, destroyResource{Type: "floating_ip", ID: item.ID, Name: item.Name, Address: item.Address, Action: "release_if_listed",
					Note: i18n.T("requested with no answer from the cloud", "запрошен без ответа облака")})
				lines = append(lines, i18n.Tf("release floating IP %s if the list shows it (requested %s with no answer from the cloud)",
					"освободить floating IP %s, если он есть в списке (запрошен %s без ответа облака)", strconv.Quote(item.Name), item.RequestedAt.Local().Format("02.01.2006 15:04")))
			}
		}
	} else {
		for _, m := range floatingip.Of(sf, project, rec.VMName, rec.VMID) {
			res = append(res, destroyResource{Type: "floating_ip", ID: m.ID, Name: m.Name, Action: "release_if_listed",
				Note: i18n.T("requested with no answer from the cloud", "запрошен без ответа облака")})
			lines = append(lines, i18n.Tf("release floating IP %s if the list shows it (requested %s with no answer from the cloud)",
				"освободить floating IP %s, если он есть в списке (запрошен %s без ответа облака)", strconv.Quote(m.Name), m.RequestedAt.Local().Format("02.01.2006 15:04")))
		}
	}
	bounds, cands := retained.Deduplicated()
	if len(bounds) > 0 {
		for _, b := range bounds {
			res = append(res, destroyResource{
				Type: "floating_ip", ID: b.ID, Address: b.IPAddress, Action: "keep",
				Note: i18n.T("not released automatically; may remain billed", "не освобождается автоматически; может оставаться платным"),
			})
		}
		lines = append(lines, previewLabel("warning", "внимание")+i18n.Tf(
			"floating IP %s will be kept (not released automatically; may remain billed)",
			"floating IP %s будет сохранён (не освобождается автоматически; может оставаться платным)",
			fipLabels(bounds)))
	}
	if len(cands) > 0 {
		for _, c := range cands {
			res = append(res, destroyResource{
				Type: "floating_ip", ID: c.ID, Address: c.IPAddress, Action: "keep",
				Note: i18n.T("VM binding unconfirmed; not released automatically", "привязка к ВМ не подтверждена; не освобождается автоматически"),
			})
		}
		lines = append(lines, previewLabel("warning", "внимание")+i18n.Tf(
			"floating IP %s may remain (VM binding unconfirmed; not released automatically)",
			"floating IP %s может остаться (привязка к ВМ не подтверждена; не освобождается автоматически)",
			fipLabels(cands)))
	}
	if retained.Err != nil {
		res = append(res, destroyResource{Type: "floating_ip", Action: "unchecked", Note: clerrors.Reason(retained.Err)})
		lines = append(lines, previewLabel("warning", "внимание")+i18n.Tf(
			"could not verify floating IP (%s); it will not be released automatically and may remain billed",
			"не удалось проверить floating IP (%s); адрес не будет освобождён автоматически и может оставаться платным",
			PreviewText(retained.Err.Error())))
	}
	if len(bounds) == 0 && len(cands) == 0 && retained.Err == nil && priorRetained.Retained {
		if len(priorRetained.IDs) > 0 {
			for _, id := range priorRetained.IDs {
				res = append(res, destroyResource{
					Type: "floating_ip", ID: id, Action: "keep",
					Note: i18n.T("observed on earlier delete attempt; not released automatically", "обнаружен на предыдущей попытке удаления; не освобождается автоматически"),
				})
			}
			lines = append(lines, previewLabel("warning", "внимание")+i18n.Tf(
				"floating IP %s observed on earlier delete attempt may remain billed (not released automatically)",
				"floating IP %s, обнаруженный на предыдущей попытке удаления, может оставаться платным (не освобождается автоматически)",
				fipIDLabels(priorRetained.IDs)))
		} else {
			res = append(res, destroyResource{
				Type: "floating_ip", Action: "keep",
				Note: i18n.T("observed on earlier delete attempt; not released automatically", "обнаружен на предыдущей попытке удаления; не освобождается автоматически"),
			})
			lines = append(lines, previewLabel("warning", "внимание")+i18n.T(
				"floating IP observed on earlier delete attempt may remain billed (not released automatically)",
				"floating IP, обнаруженный на предыдущей попытке удаления, может оставаться платным (не освобождается автоматически)"))
		}
	}
	ruleRes, ruleLines := rulePreview(sf, append([]string{rec.ID}, pending...), labeled)
	res = append(res, ruleRes...)
	lines = append(lines, ruleLines...)
	if unchecked != nil {
		res = append(res, destroyResource{Type: "security_group_rule", Action: "unchecked", Note: clerrors.Reason(unchecked)})
		lines = append(lines, previewLabel("warning", "внимание")+UncheckedRules(unchecked))
	}
	for _, key := range rec.PortsAlreadyOpen {
		note := i18n.T("not opened by this deploy", "открывался не этим deploy")
		res = append(res, destroyResource{Type: "security_group_rule", Address: key, Action: "keep", Note: note})
		lines = append(lines, i18n.Tf("keep port %s open in security group %s (%s)", "оставить порт %s открытым в группе безопасности %s (%s)",
			sgrules.Label(key), groupText(rec), note))
	}
	// What this destroy does not delete and stays open to the internet in
	// the VM's group (OpenLeft): a fact, not an advice.
	lines = append(lines, left.Lines()...)
	if fip.RetainState {
		note := firstNonEmpty(fip.RetainWhy, fip.Reason)
		res = append(res, destroyResource{Type: "state_record", ID: rec.ID, Action: "keep", Note: note})
		lines = append(lines, i18n.Tf("keep the deployment in local state for retry (%s)", "сохранить запись о развёртывании в локальном state для повтора (%s)", note))
	} else {
		res = append(res, destroyResource{Type: "state_record", ID: rec.ID, Action: "remove"})
		lines = append(lines, i18n.T("remove the deployment from local state", "удалить запись о развёртывании из локального state"))
	}

	summary := i18n.T("destroy VM ", "удалить ВМ ") + vmText(rec)
	if z := zoneText(rec.ZoneName, rec.Region); z != "" {
		summary += i18n.T(" in ", " в зоне ") + z
	}
	return confirm.Preview{
		TargetArgs:  destroyTargetArgs(rec.VMID, project),
		Action:      "destroy",
		Summary:     summary,
		JSONSummary: i18n.T("destroy VM", "удалить ВМ"),
		Lines:       lines,
		Details:     destroyDetails(project, from, res, prov, left),
	}
}

func destroyTargetArgs(vmID, project string) map[string]string {
	if vmID == "" || project == "" {
		return nil
	}
	return map[string]string{"vm_id": vmID, "project_id": project}
}

func lostFIPLabel(item DestroyLostFIPPreview) string {
	base := fipLabel(item.Address, item.ID)
	if item.Name != "" {
		quoted := strconv.Quote(item.Name)
		if base == "" {
			return quoted
		}
		return base + " / " + quoted
	}
	return base
}

// destroyDetails are the details of destroy's preview; what stays open to
// the internet is there only when something does, or was not read.
func destroyDetails(project, from string, res []destroyResource, prov Provenance, left *OpenLeft) map[string]any {
	d := map[string]any{"project_id": project, "project_from": from, "resources": res, "provenance": prov}
	if left != nil {
		d["open_to_internet_left"] = left
	}
	return d
}

// madeAt is the time the cloud made vm; zero when it was not read.
func madeAt(vm *provision.VM) time.Time {
	if vm == nil {
		return time.Time{}
	}
	return vm.CreatedAt
}

// projectText names the project in a preview and where it comes from: with
// a key that sees several projects, the person approving must see which one
// is changed and why that one (QA P6; like 'aws configure list').
func projectText(id, from string) string {
	if id == "" {
		return i18n.T("(not set)", "(не задан)")
	}
	if label := originLabel(from); label != "" {
		return id + " (" + label + ")"
	}
	return id
}

// Origins of the project in a preview, besides the config ones: the state
// record of a deployment, and the saved plan deploy_apply executes.
const (
	originRecord = "record"
	originPlan   = "plan"
	// OriginResource: the project of the resource the call addresses by
	// id, read before the question (tools.namedProject).
	OriginResource = "resource"
)

func originLabel(from string) string {
	switch from {
	case config.OriginProfile:
		return i18n.T("from the profile", "из профиля")
	case config.OriginProject:
		return i18n.T("from ", "из ") + config.ProjectFileName
	case config.OriginEnv:
		return i18n.T("from CLOUDRU_PROJECT_ID", "из CLOUDRU_PROJECT_ID")
	case config.OriginFlag:
		return i18n.T("from --project-id", "из --project-id")
	case originRecord:
		return i18n.T("where the deployment was created", "где создано развёртывание")
	case originPlan:
		return i18n.T("from the plan", "из плана")
	case OriginResource:
		return i18n.T("the project of the resource", "проект ресурса")
	}
	return ""
}

// projectFrom is the origin of the project a deployment works in: its
// state record, else the configuration.
func (e *Engine) projectFrom(rec *state.DeploymentRecord) string {
	if rec != nil && (rec.ProjectID != "" || rec.CleanupProjectID != "" || rec.PendingRuleScan != nil) {
		return originRecord
	}
	return e.Config.ProjectOrigin
}

func refText(r deployplan.RefSpec) string {
	if r.ID == "" {
		return PreviewText(r.Name)
	}
	if r.Name == "" || r.Name == r.ID {
		return PreviewText(r.ID)
	}
	return fmt.Sprintf("%s (%s)", PreviewText(r.Name), PreviewText(r.ID))
}
