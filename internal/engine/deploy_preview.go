// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"

	"github.com/shatim-ops/evo-cli/internal/compose"
	"github.com/shatim-ops/evo-cli/internal/deployplan"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/images"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/pricing"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/sgrules"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// errNoSize: the flavor is auto and the compose file cannot be read, so
// there is nothing to size the VM by (deploy itself stops on the file).
var errNoSize = i18n.Err("no compose file to size the VM by", "нет compose-файла для подбора размера ВМ")

// DeployPreview is the preview of the MCP deploy (spec REQ-7, owner's
// decision Q6): the VM deploy creates in a directory that has no deployment
// yet, as Deploy would make it — its name, the project, the zone, the image,
// the flavor given or sized for the compose file, the boot disk, the ports
// of the compose file — completed and priced with reads only, as
// CompletePreview does for provision (the network check aside: deploy
// resolves its network on its own). nil when the directory already has a
// deployment (or its state cannot be read): deploy then updates that VM and
// creates no new one, so there is nothing to price. The error is a refusal
// the reads found, an image the project cannot use, or a setting a new VM
// needs and none gives (DeployInputError).
func (e *Engine) DeployPreview(ctx context.Context, cidr string) (*CreatePreview, error) {
	return e.DeployPreviewWithCompose(ctx, cidr, nil)
}

// DeployPreviewWithCompose builds the create preview using a single pre-parsed
// Compose snapshot when provided so preview fields and consent hashes share
// one read of the Compose file.
func (e *Engine) DeployPreviewWithCompose(ctx context.Context, cidr string, project *compose.Project) (*CreatePreview, error) {
	sf, err := e.ReadDeploymentView()
	if err != nil {
		return nil, e.deployStateError(err)
	}
	if sf.ActiveComposeDeployment() != nil {
		return nil, nil
	}
	// What Deploy refuses before its question, the preview refuses in the
	// same order (D48): the compose file, then, with the key at hand, the
	// project and the image — a new VM without them fails whatever the
	// answer — and the zone with the network (previewNetwork). Without the
	// key the preview shows what is known and names what is missing (D31):
	// the key is needed to create, not to look.
	if project == nil {
		project, err = e.parseCompose(e.Config.ComposeFile)
		if err != nil {
			return nil, err
		}
	}
	if e.Config.KeyID != "" && e.Config.Secret != "" {
		if e.Config.ProjectID == "" {
			return nil, clerrors.ProjectRequired()
		}
		if err := e.DeployInputError(); err != nil {
			return nil, err
		}
	}
	if err := CheckUserAuthorizedKeys(e.StateDir); err != nil {
		return nil, err
	}
	cfg := e.Config
	projectName := cfg.ProjectName
	if projectName == "" {
		projectName = filepath.Base(e.StateDir)
	}
	public := true
	p := &CreatePreview{Resource: ResourceVM, Name: vmNameFor(projectName),
		ProjectID: cfg.ProjectID, ProjectFrom: cfg.ProjectOrigin, PublicIP: &public}
	// Check unfinished saved plans (by direct GetVMDetail) and VM name collisions
	// on the preview, as Deploy checks them before its question.
	// Without a key or a token nothing is read unless a saved plan records a VM.
	if cfg.KeyID != "" && cfg.Secret != "" && e.Auth != nil && e.Cloud != nil {
		lctx, cancel := context.WithTimeout(ctx, PreviewLookupTimeout)
		if len(sf.PendingEngineDeployAttempts(cfg.ProjectID, p.Name)) > 0 {
			match, rerr := e.resolvePendingDeployAttempt(lctx, sf, cfg.ProjectID, p.Name)
			if rerr != nil {
				cancel()
				return nil, rerr
			}
			if match != nil {
				cancel()
				return nil, nil
			}
			if perr := e.checkSavedPlanVMs(lctx, cfg.ProjectID); perr != nil {
				cancel()
				return nil, perr
			}
			cancel()
		} else {
			tok, terr := e.Auth.Token(lctx)
			if terr == nil {
				e.Cloud.SetToken(tok.Value)
				if perr := e.checkSavedPlanVMs(lctx, cfg.ProjectID); perr != nil {
					cancel()
					return nil, perr
				}
				terr = e.deployNameFree(lctx, cfg.ProjectID, p.Name, sf)
				if terr != nil && lctx.Err() == nil {
					cancel()
					return nil, terr
				}
			} else {
				plans, perr := e.savedContinuationPlans(cfg.ProjectID)
				if perr != nil {
					cancel()
					return nil, e.savedPlansReadError(perr)
				}
				if len(plans) > 0 {
					cancel()
					if ctx.Err() != nil {
						return nil, ctx.Err()
					}
					code := clerrors.Reason(terr)
					if code == "" || code == clerrors.ReasonGeneral {
						code = clerrors.CodeAPIError
					}
					vmID := plans[0].ContinuationVMID()
					uniqueVM := vmID != ""
					for _, pl := range plans[1:] {
						if pl.ContinuationVMID() != vmID {
							uniqueVM = false
							break
						}
					}
					ce := clerrors.Wrap(code,
						i18n.Tf("cannot verify whether VM %s from unfinished plan %q still exists; no new VM was created",
							"не удалось проверить, существует ли ещё ВМ %s из незавершённого плана %q; новая ВМ не создана",
							quoteCloud(vmID), plans[0].PlanID),
						i18n.T("Check authentication and inspect the existing VM before retrying deploy.",
							"Проверьте аутентификацию и состояние существующей ВМ перед повтором deploy."),
						terr)
					if uniqueVM {
						ce.Details = map[string]any{"vm_id": vmID}
					}
					return nil, ce
				}
			}
			cancel()
		}
	} else if pending := sf.PendingEngineDeployAttempts(cfg.ProjectID, p.Name); len(pending) > 0 {
		return nil, pendingDeployUnresolvedError(p.Name, pending[0])
	}
	vm := deployplan.VMSpec{Name: p.Name,
		Zone: deployplan.RefSpec{ID: cfg.Region},
		Disk: deployplan.DiskSpec{Type: "SSD"}}
	// The image as BootImage takes it: image_id first, else image (a name
	// or a UUID).
	switch {
	case cfg.ImageID != "":
		vm.Image.ID = cfg.ImageID
	case isUUID(cfg.Image):
		vm.Image.ID = cfg.Image
	default:
		vm.Image.Name = cfg.Image
	}
	if f := cfg.Flavor; f != "" && f != "auto" {
		if isUUID(f) {
			vm.Flavor.ID = f
		} else {
			vm.Flavor.Name = f
		}
	}
	vm.Disk.SizeGB, _ = provision.BootDiskGB(cfg.DiskSize, 0)
	// A zone named by its name, as deploy takes it (resolveNetwork): an
	// unknown name is refused on the preview, not after the consent.
	if ref := cfg.Region; ref != "" && !isUUID(ref) && e.Auth != nil && e.Cloud != nil {
		zone, err := e.zoneOfPreview(ctx, ref)
		if err != nil {
			return nil, err
		}
		if zone != nil {
			vm.Zone = deployplan.RefSpec{ID: zone.ID, Name: zone.Name}
		}
	}
	p.VM = &vm
	for _, m := range []struct{ name, val string }{
		{"project_id", p.ProjectID}, {"image_id", firstNonEmpty(vm.Image.ID, vm.Image.Name)}, {"region", cfg.Region},
	} {
		if m.val == "" {
			p.Missing = append(p.Missing, m.name)
		}
	}
	p.AddPorts(project.Ports, project.UDPPorts, cidr)
	if len(project.Ports)+len(project.UDPPorts) > 0 {
		var protos []any
		if len(project.Ports) > 0 {
			protos = append(protos, "tcp")
		}
		if len(project.UDPPorts) > 0 {
			protos = append(protos, "udp")
		}
		ranges := make([]any, 0, len(project.Ports)+len(project.UDPPorts))
		for _, port := range project.Ports {
			ranges = append(ranges, fmt.Sprintf("%d:%d", port, port))
		}
		for _, port := range project.UDPPorts {
			ranges = append(ranges, fmt.Sprintf("%d:%d", port, port))
		}
		p.Add("direction", "ingress")
		p.Add("ether_type", "IPv4")
		p.Add("ip_protocol", protos)
		p.Add("port_range", ranges)
	}
	p.Add("upload", SSHUpload(""))
	// The flavor deploy takes (resolveFlavor): the one given, else the
	// smallest that fits the compose file's services.
	pick := func(flavors []*provision.Flavor) (string, error) {
		if want := firstNonEmpty(vm.Flavor.ID, vm.Flavor.Name); want != "" {
			return PickVMFlavorIn(flavors, want, &vm.Zone)
		}
		match := sizeFlavor(project, flavors, &vm.Zone)
		if match == nil {
			return "", errNoSize
		}
		return match.ID, FlavorOutOfZone(match, &vm.Zone)
	}
	if err := e.completePreview(ctx, p, pick, false); err != nil {
		return nil, err
	}
	if p.BootImage != nil {
		if _, _, err := e.fillDeployMetadata(p.BootImage.MetadataFields, p.Name, nil); err != nil {
			return nil, err
		}
	} else {
		if err := images.RejectEmptyMetadataValues(e.Config.ImageMetadata); err != nil {
			return nil, inProjectFile(err)
		}
		if err := images.RejectUnsupportedDSAValues(e.Config.ImageMetadata); err != nil {
			return nil, err
		}
	}
	p.PortRules = unavailablePortPreview(project, cidr)
	if err := e.previewNetwork(ctx, p, sf, project, cidr); err != nil {
		return nil, err
	}
	if p.SecurityGroup != nil {
		p.PortsGroup(firstNonEmpty(p.SecurityGroup.Name, p.SecurityGroup.ID))
	}
	return p, nil
}

// zoneOfPreview is the zone ref names (ResolveZoneRef), read within the
// time of a preview's lookups.
func (e *Engine) zoneOfPreview(ctx context.Context, ref string) (*provision.AvailabilityZone, error) {
	ctx, cancel := context.WithTimeout(ctx, PreviewLookupTimeout)
	defer cancel()
	tok, err := e.Auth.Token(ctx)
	if err != nil {
		return ResolveZoneRef(nil, err, ref)
	}
	e.Cloud.SetToken(tok.Value)
	zones, err := e.Cloud.ListAvailabilityZones(ctx)
	return ResolveZoneRef(zones, err, ref)
}

// PlanPreview is the preview of deploy_apply: the VM of a saved plan as
// deploy_plan resolved and priced it — its name, the project, the zone,
// the flavor, the image, the boot disk, the subnet, the floating IP, the
// ports and the monthly price the plan was quoted. It is made from the plan
// alone, with no lookup and no new quote: the user approves the plan
// deploy_apply executes, at the price deploy_plan showed (break 1.2,
// B12-8). The ports name their group by the name the plan kept (by its id
// for a plan made before 1.7) and the source the plan was made with (P5).
func PlanPreview(plan *deployplan.Plan) *CreatePreview {
	vm := plan.VM
	public := plan.Network.FloatingIP
	cost := plan.Cost
	p := &CreatePreview{Resource: ResourceVM, Name: vm.Name,
		ProjectID: plan.ProjectID, ProjectFrom: originPlan, VM: &vm, PublicIP: &public,
		SubnetID: plan.Network.SubnetID, SubnetName: plan.Network.SubnetName, Cost: &cost, CostNote: costNote}
	if cost.Source == pricing.SourceAPI {
		p.CostNote = apiCostNote
	}
	p.AddPorts(plan.Ports, nil, plan.PortsSource)
	p.PortsGroup(firstNonEmpty(plan.Network.SecurityGroupName, plan.Network.SecurityGroupID))
	p.Add("product", plan.Product)
	p.setPriceClasses()
	return p
}

type deployNetworkKey struct{}

// previewNetwork adds to a deploy preview the subnet and the security group
// the new VM is plugged into, and the id of its disk type: what the preview
// of evo deploy named before the command called its tool (v1.1). Reads
// only, best effort and bounded: a choice that fails here fails deploy at
// its own step, with the warnings deploy prints there (not here: the
// preview has no output of its own).
func (e *Engine) previewNetwork(parent context.Context, p *CreatePreview, sf *state.File, project *compose.Project, cidr string) error {
	if err := parent.Err(); err != nil {
		return err
	}
	if p.VM == nil || p.ProjectID == "" || e.Auth == nil || e.Cloud == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(parent, networkCheckTimeout)
	defer cancel()
	tok, err := e.Auth.Token(ctx)
	if err == nil {
		e.Cloud.SetToken(tok.Value)
	}
	// The live deploy has already authenticated and selected the VM's
	// group. Its SSH warning still applies if the token refresh fails.
	n, selected := ctx.Value(deployNetworkKey{}).(vmNetwork)
	if selected {
		n.warnGroupRules(ctx, e)
	}
	if err != nil {
		return parent.Err()
	}
	quiet := *e
	quiet.Printer = output.NewWithWriter(io.Discard, output.ModeJSON, false)
	if !selected {
		n, err = quiet.selectNetwork(ctx, p.ProjectID, p.VM.Zone.ID)
	}
	if parent.Err() != nil {
		return parent.Err()
	}
	var ce *clerrors.CLIError
	switch {
	case err == nil:
		p.SubnetID, p.SubnetName = n.SubnetID, n.SubnetName
		p.SecurityGroup = &NetworkRef{ID: n.SecurityGroupID, Name: n.SecurityGroup}
		p.PortRules = n.portPreview(ctx, e.Cloud, sf, nil, project, cidr)
		if err := parent.Err(); err != nil {
			return err
		}
	case errors.As(err, &ce) && ce.Code == clerrors.CodeConfigInvalid:
		// A zone without a subnet or a group: deploy refuses it, so the
		// preview does, before the question (D35, G13-3). A list that
		// could not be read stays the call's to meet.
		return err
	}
	if dt, err := quiet.resolveDiskType(ctx, p.ProjectID, defaultDiskTypeName); err == nil {
		p.VM.Disk.TypeID = dt.ID
	}
	return parent.Err()
}

func unavailablePortPreview(project *compose.Project, cidr string) *sgrules.PortPreview {
	if project != nil && len(project.Ports)+len(project.UDPPorts) == 0 {
		return sgrules.NoPortChanges(cidr)
	}
	return sgrules.UncheckedPorts(cidr)
}

func (n *vmNetwork) portPreview(ctx context.Context, cloud provision.CloudAPI, sf *state.File, rec *state.DeploymentRecord, project *compose.Project, cidr string) *sgrules.PortPreview {
	if project == nil || len(project.Ports)+len(project.UDPPorts) == 0 || n.SecurityGroupID == "" {
		return unavailablePortPreview(project, cidr)
	}
	rules, err := n.fullRules(ctx, cloud)
	if err != nil {
		return sgrules.UncheckedPorts(cidr)
	}
	return sgrules.PreviewPorts(sf, rec, n.SecurityGroupID, rules, project.Ports, project.UDPPorts, cidr)
}

// UpdatePortPreview reads the recorded group only for a deployment this call
// may inspect. An unreadable compose file leaves the port step unknown.
func (e *Engine) UpdatePortPreview(parent context.Context, u *DeployUpdate, cidr string, projectBound bool) (*sgrules.PortPreview, error) {
	rec := &u.Deployment
	if err := parent.Err(); err != nil {
		return nil, err
	}
	if u.compose == nil || rec.Status == "destroying" || rec.Status == "error" ||
		(rec.ProjectID != "" && e.Config.ProjectID != "" && rec.ProjectID != e.Config.ProjectID) ||
		(projectBound && (rec.ProjectID == "" || rec.ProjectID != e.Config.ProjectID)) {
		return sgrules.UncheckedPorts(cidr), nil
	}
	if len(u.compose.Ports)+len(u.compose.UDPPorts) == 0 {
		return sgrules.NoPortChanges(cidr), nil
	}
	if rec.SecurityGroupID == "" {
		return sgrules.NoRecordedGroup(cidr), nil
	}
	if e.Auth == nil || e.Cloud == nil {
		return sgrules.UncheckedPorts(cidr), nil
	}
	ctx, cancel := context.WithTimeout(parent, networkCheckTimeout)
	defer cancel()
	tok, err := e.Auth.Token(ctx)
	if err != nil {
		return sgrules.UncheckedPorts(cidr), parent.Err()
	}
	e.Cloud.SetToken(tok.Value)
	n := vmNetwork{SecurityGroupID: rec.SecurityGroupID}
	p := n.portPreview(ctx, e.Cloud, u.state, rec, u.compose, cidr)
	return p, parent.Err()
}

// DeployDetailsV11 are the details 'evo deploy --dry-run --json' gave for a
// new VM in v1.1, made from the deploy tool's preview p: the deploy tool
// keeps them in its answer beside preview, so the command's details — the
// tool's answer — still have every key they had. Deprecated, removed in
// v2.0: use preview (preview.cost, preview.vm, …).
func (e *Engine) DeployDetailsV11(p *CreatePreview) map[string]any {
	project, _ := e.parseCompose(e.Config.ComposeFile)
	return e.DeployDetailsV11WithCompose(p, project)
}

// DeployDetailsV11WithCompose builds the deprecated v1.1 details from a single
// pre-parsed Compose snapshot.
func (e *Engine) DeployDetailsV11WithCompose(p *CreatePreview, project *compose.Project) map[string]any {
	var tcp, udp []int
	if project != nil {
		tcp, udp = project.Ports, project.UDPPorts
	}
	sg := map[string]string{"id": "", "name": ""}
	if p.SecurityGroup != nil {
		sg = map[string]string{"id": p.SecurityGroup.ID, "name": p.SecurityGroup.Name}
	}
	return map[string]any{
		"project_id":     p.ProjectID,
		"project_from":   p.ProjectFrom,
		"vm":             p.VM,
		"floating_ip":    true,
		"subnet_id":      p.SubnetID,
		"security_group": sg,
		"open_ports":     tcp,
		"open_udp_ports": udp,
		"cost":           p.Cost,
		"cost_note":      p.CostNote,
	}
}
