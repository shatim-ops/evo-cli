// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/shatim-ops/evo-cli/internal/confirm"
	"github.com/shatim-ops/evo-cli/internal/deployplan"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/images"
	"github.com/shatim-ops/evo-cli/internal/pricing"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/sgrules"
)

// Resources of a CreatePreview.
const (
	ResourceVM          = "vm"
	ResourceDisk        = "disk"
	ResourceDiskResize  = "disk_resize"
	ResourcePGCluster   = "pg_cluster"
	ResourceK8sCluster  = "k8s_cluster"
	ResourceK8sNodePool = "k8s_nodepool"
	ResourceK8sAddon    = "k8s_addon"
	ResourceS3Bucket    = "s3_bucket"
	ResourceARRegistry  = "ar_registry"
	ResourceCAApp       = "ca_app"
	ResourceKafka       = "kafka_cluster"
	ResourceLB          = "load_balancer"
	ResourceRedis       = "redis_cluster"
	ResourceSNAT        = "snat_gateway"
	ResourceDNSZone     = "dns_zone"
	ResourceImage       = "image"
	ResourceBackup      = "backup"
	ResourcePGBackup    = "pg_backup"
	ResourceS3Object    = "s3_object"
	ResourceSecret      = "secret"
	ResourceStack       = "stack"
	ResourceSubnet      = "subnet"
	ResourceTargetGroup = "target_group"
	ResourceVPC         = "vpc"
	ResourceVPCRoute    = "vpc_route"
)

// CreatePreview is what a tool that creates a billable resource is about to
// do, as resolved values. The tool completes it with lookups
// (CompletePreview) and puts it into its confirmation_required answer as
// "preview" (English, for agents as well): every surface — the command,
// 'evo tools call', MCP — gets the same preview, and the CLI only shows it
// (ShowCreatePreview) in the lines of the deploy preview (spec REQ-7).
// Values that are not known are left out rather than filled with a
// placeholder.
type CreatePreview struct {
	// BootImage is the catalogue entry already read for this preview.
	BootImage *provision.ImageDetail `json:"-"`
	// BootFIP is the floating IP preview resolved alongside this create preview.
	BootFIP BootFIPPreview `json:"-"`
	// AdoptContinuation marks a CLI continuation preview for an existing VM
	// so public IP rendering does not promise creating a new floating IP.
	AdoptContinuation bool   `json:"-"`
	AdoptFloatingIPID string `json:"-"`
	// PortRules is returned alongside the new-VM preview by compose deploy.
	PortRules *sgrules.PortPreview `json:"-"`
	// Resource is what is created: vm, disk, disk_resize, pg_cluster,
	// k8s_cluster, k8s_nodepool, k8s_addon, s3_bucket, ar_registry, ca_app,
	// kafka_cluster, load_balancer, redis_cluster, snat_gateway, dns_zone,
	// image, backup, pg_backup, s3_object, secret, stack, subnet, target_group, vpc
	// or vpc_route.
	Resource string `json:"resource"`
	Name     string `json:"name,omitempty"`
	// AdoptingVMID, when non-empty, marks that this preview continues an
	// already-existing VM (adopt / resume / late FIP reconfirmation) rather
	// than creating a new VM and boot disk.
	AdoptingVMID string `json:"adopting_vm_id,omitempty"`
	// ProjectFrom is where the project comes from: profile, project, env,
	// flag (the configuration's origins), argument (the call's own), record
	// (a deployment's state record), plan (the saved plan of deploy_apply)
	// or resource (OriginResource: the project of the resource the call
	// addresses by id). ProjectNote stands with a project that is not the
	// call's, or instead of one that could not be read (tools.namedProject).
	ProjectID   string              `json:"project_id,omitempty"`
	ProjectFrom string              `json:"project_from,omitempty"`
	ProjectNote string              `json:"project_note,omitempty"`
	Zone        *deployplan.RefSpec `json:"zone,omitempty"` // of a resource other than a VM
	VM          *deployplan.VMSpec  `json:"vm,omitempty"`
	PublicIP    *bool               `json:"public_ip,omitempty"`
	// FloatingIPAction distinguishes how the public IP is obtained when PublicIP
	// is true: ""/"create" creates a new floating IP, "reuse" reuses an existing
	// one, and "attached" keeps a floating IP already attached to the VM.
	FloatingIPAction string `json:"floating_ip_action,omitempty"`
	SubnetID         string `json:"subnet_id,omitempty"`
	// SubnetName and SecurityGroup: the network deploy plugs its new VM
	// into (DeployPreview), as the preview of evo deploy named it.
	SubnetName    string               `json:"subnet_name,omitempty"`
	SecurityGroup *NetworkRef          `json:"security_group,omitempty"`
	Disk          *deployplan.DiskSpec `json:"disk,omitempty"` // of disk and disk_resize
	// Params are the other key parameters, in the order they are shown.
	Params []PreviewParam `json:"params,omitempty"`
	// webAnywhere and marketplace: 80 or 443 open to anyone (AddPorts)
	// and a Marketplace image (SetMarketplace) — together, its
	// installation wizard is open (warnWizard).
	webAnywhere, marketplace, wizardSaid bool
	// Missing names the required values that are not set (project_id,
	// image_id, region): the call will fail without them.
	Missing []string          `json:"missing,omitempty"`
	Cost    *pricing.Estimate `json:"cost,omitempty"`
	// PriceClasses: the class of the price of every resource the preview
	// creates (price_class.go), one line per resource.
	PriceClasses []ResourcePrice `json:"price_classes,omitempty"`
	// CostNote says where Cost comes from (the price-calculation API, or
	// the rate card: an estimate), or why there is none.
	CostNote string `json:"cost_note,omitempty"`
	// TariffURL is the public Cloud.ru tariff of a resource evo has not
	// priced (tariffs): a billable resource never goes without a price
	// and without where to find one.
	TariffURL string `json:"tariff_url,omitempty"`
	// PG is the size of a PostgreSQL cluster Price prices by its tariff;
	// its values are in Params already.
	PG *pricing.PGSize `json:"-"`
	// Quota: the project's quotas were not checked, and why (D60).
	Quota *QuotaCheck `json:"quota,omitempty"`
	// NetworkCheck: what the preview found wrong with the VM's subnet and
	// security group (CompletePreview).
	NetworkCheck *NetworkCheck `json:"network_check,omitempty"`
	// Warnings are what the tool warns of before consent (a container run
	// as root, a single broker): the CLI shows the preview in place of the
	// tool's answer, so a warning goes here to be seen.
	Warnings []string `json:"warnings,omitempty"`
}

// NetworkRef is a security group of a preview, by id and name.
type NetworkRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// PreviewParam is one key parameter of a CreatePreview.
type PreviewParam struct {
	Key   string `json:"key"`
	Value any    `json:"value"`
}

// Add appends a parameter unless its value is empty.
func (p *CreatePreview) Add(key string, v any) {
	switch x := v.(type) {
	case nil:
		return
	case string:
		if x == "" {
			return
		}
	}
	p.Params = append(p.Params, PreviewParam{Key: key, Value: v})
}

// AddArgs appends the call's arguments not shown elsewhere, by name.
func (p *CreatePreview) AddArgs(args map[string]any, skip ...string) {
	skipped := map[string]bool{"confirmed": true, "project_id": true}
	for _, k := range skip {
		skipped[k] = true
	}
	keys := make([]string, 0, len(args))
	for k := range args {
		if !skipped[k] {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		p.Add(k, args[k])
	}
}

// tariffsBase is where the public Cloud.ru Evolution tariffs are.
const tariffsBase = "https://cloud.ru/documents/tariffs/evolution/"

// tariffs are the public tariffs of the resources a CreatePreview names
// (TestTariffs_EveryResource keeps the list whole). A preview evo cannot
// price links the tariff: «не оценивается: у evo нет тарифа» read as
// «free» before a paid cluster was created (dogfood 1.2.1).
var tariffs = map[string]string{
	ResourceVM:          tariffsBase + "evolution-compute",
	ResourceDisk:        tariffsBase + "evolution-compute",
	ResourceDiskResize:  tariffsBase + "evolution-compute",
	ResourcePGCluster:   tariffsBase + "managed-postgresql",
	ResourceK8sCluster:  tariffsBase + "managed-kubernetes",
	ResourceK8sNodePool: tariffsBase + "managed-kubernetes",
	ResourceK8sAddon:    tariffsBase + "managed-kubernetes",
	ResourceS3Bucket:    tariffsBase + "object-storage",
	ResourceARRegistry:  tariffsBase + "artifact-registry",
	ResourceCAApp:       tariffsBase + "container-apps",
	ResourceKafka:       tariffsBase + "managed-kafka",
	ResourceLB:          tariffsBase + "load-balancer",
	ResourceRedis:       tariffsBase + "managed-redis",
	// The public sNAT gateway is a line of the Compute tariff.
	ResourceSNAT:     tariffsBase + "evolution-compute",
	ResourceDNSZone:  tariffsBase + "evolution-dns",
	ResourceSubnet:   "https://cloud.ru/docs/subnets/ug/topics/pricing",
	ResourceVPC:      "https://cloud.ru/docs/evolution-vpc/ug/topics/pricing",
	ResourceS3Object: tariffsBase + "object-storage",
	// No line of these tariffs names a backup or a target group: the
	// product's tariff, with noTariffLine.
	ResourcePGBackup:    tariffsBase + "managed-postgresql",
	ResourceTargetGroup: tariffsBase + "load-balancer",
	// Evolution publishes no tariff of an image, a secret or a VPC route
	// (10.2026): the index of its tariffs, with noTariffLine; a
	// stack's resources each go by their own.
	ResourceImage: tariffsBase + "index",
	// The tariff line of a backup's storage is the probe Г-21's to find
	// (release plan 1.9, wave В5): the index until it does.
	ResourceBackup:   tariffsBase + "index",
	ResourceSecret:   tariffsBase + "index",
	ResourceVPCRoute: tariffsBase + "index",
	ResourceStack:    tariffsBase + "index",
}

// TariffURL is the public tariff of a resource kind (Resource*), "" for a
// kind not listed.
func TariffURL(resource string) string { return tariffs[resource] }

// tariffNotes are the notes of the resources tariff_url does not price as
// it does the others; the rest go with notPriced.
var tariffNotes = map[string]string{
	ResourceK8sAddon:    addonNotPriced,
	ResourceStack:       stackNotPriced,
	ResourceImage:       noTariffLine,
	ResourceBackup:      noTariffLine,
	ResourceSecret:      noTariffLine,
	ResourceSubnet:      priceClasses[ResourceSubnet].zero,
	ResourceVPC:         priceClasses[ResourceVPC].zero,
	ResourceVPCRoute:    noTariffLine,
	ResourcePGBackup:    noTariffLine,
	ResourceTargetGroup: noTariffLine,
}

// The notes of a preview without a price: «price unknown, billable»
// (paid_unpriced) or «nothing at creation, billed by use» (zero_at_create).
const (
	notPriced      = "price unknown, the resource is billable: its rates are at tariff_url"
	zeroAtCreate   = "nothing at creation; its use is billed by the tariff at tariff_url"
	addonNotPriced = "no price of its own: the addon runs on the cluster's nodes, billed by the rates at tariff_url"
	// A link to a page that does not price the resource must not read as
	// its price: the note says the line is not there.
	noTariffLine   = "price unknown, the resource is billable: no line of the tariffs at tariff_url names it"
	stackNotPriced = "not priced by evo: each resource of the stack is billed by its own tariff (stack_plan lists them; tariffs at tariff_url)"
	// pgCostNote: the estimate of a PostgreSQL cluster by its tariff.
	pgCostNote = "estimate by the tariff at tariff_url of " + pricing.PGTariffDate + ", with VAT; not a bill"
)

// Price sets the cost estimate where evo can make one: a VM of a known
// size (the estimator of deploy and deploy_plan) and a disk. Without one,
// the note says the resource is billable and TariffURL where its rates are.
func (p *CreatePreview) Price() {
	p.Cost, p.TariffURL = nil, ""
	defer p.setPriceClasses()
	switch {
	case p.Resource == ResourceVM && p.VM != nil && p.VM.Flavor.VCPUs > 0:
		cost := deployplan.EstimateVM(*p.VM, p.PublicIP == nil || *p.PublicIP)
		p.Cost, p.CostNote = &cost, costNote
		return
	case p.Resource == ResourceDisk && p.Disk != nil && p.Disk.SizeGB > 0 && p.Disk.Type != "":
		cost := pricing.EstimateDisk(p.Disk.SizeGB, p.Disk.Type)
		p.Cost, p.CostNote = &cost, diskCostNote(costNote, cost)
		return
	case p.Resource == ResourcePGCluster && p.PG != nil && p.PG.CPU > 0 && p.PG.RAMGB > 0:
		// By the public tariff, which may move: the note names its date and
		// the preview its page (Ц-10).
		cost := pricing.EstimatePG(*p.PG)
		p.Cost, p.CostNote, p.TariffURL = &cost, pgCostNote, tariffs[p.Resource]
		return
	case p.Resource == ResourceDNSZone:
		private := slices.Contains(p.Params, PreviewParam{Key: "visibility", Value: "private"})
		cost := pricing.EstimateDNSZone(private)
		p.Cost, p.CostNote, p.TariffURL = &cost, cost.Source, tariffs[p.Resource]
		return
	}
	p.CostNote, p.TariffURL = notPriced, tariffs[p.Resource]
	if n, ok := tariffNotes[p.Resource]; ok {
		p.CostNote = n
	} else if priceClasses[p.Resource].zero != "" {
		p.CostNote = zeroAtCreate
	}
	if p.Resource == ResourceVM && p.VM != nil {
		p.CostNote = "not estimated: flavor size unknown"
	}
	// A disk of no type the call or the source names: the platform picks
	// it, and a price for a type evo does not know is a guess (§6, axis 4;
	// A19-10, #2430).
	if p.Resource == ResourceDisk && p.Disk != nil && p.Disk.Type == "" {
		p.CostNote = "not estimated: the disk type is chosen by the platform"
	}
}

func diskCostNote(source string, cost pricing.Estimate) string {
	note := source + ". hourly_rub is the hourly compute cost. total_hourly_rub is the hourly total"
	if cost.TotalHourlyRub == 0 {
		note += ", which is unavailable for this estimate"
	}
	return note + "."
}

// priceFromAPI prices a VM or a disk preview that has talked to the cloud:
// the price-calculation API's price (deployplan.QuoteVM, QuoteDisk) in place
// of the rate-card estimate of Price, or, when the API gives none, the
// estimate with the reason (PriceAPIError).
func (p *CreatePreview) priceFromAPI(ctx context.Context, cloud provision.CloudAPI, marketplace bool) {
	p.Price()
	var cost pricing.Estimate
	var err error
	switch {
	case p.Resource == ResourceVM && p.VM != nil:
		cost, err = deployplan.QuoteVM(ctx, cloud, deployplan.PriceInput{ProjectID: p.ProjectID, VM: *p.VM,
			PublicIP: p.PublicIP == nil || *p.PublicIP})
	case p.Resource == ResourceDisk && p.Disk != nil && p.Disk.SizeGB > 0 && p.Disk.Type != "":
		cost, err = deployplan.QuoteDisk(ctx, cloud, p.ProjectID, *p.Disk)
	default:
		return
	}
	switch {
	case err == nil:
		note := apiCostNote
		if cost.Source == pricing.SourceAPIDisk {
			note = diskCostNote(apiDiskCostNote, cost)
		}
		p.Cost, p.CostNote, p.TariffURL = &cost, note, ""
	case p.Cost != nil:
		p.Cost.PriceAPIError = err.Error()
	}
	if marketplace && p.Cost != nil {
		p.Cost.LicenseNote = deployplan.LicenseNote(*p.Cost)
	}
	p.setPriceClasses()
}

// PreviewLookupTimeout bounds the lookups of a preview (CompletePreview,
// the zone of provision's preview): a slow API must not hold the question
// back for long.
const PreviewLookupTimeout = 20 * time.Second

// networkCheckTimeout bounds the network check of the preview on its own,
// after the price: a slow rules list must not leave the preview without a
// price (ревью Fable, A7).
const networkCheckTimeout = 5 * time.Second

// CompletePreview fills what a tool's preview cannot know from the call and
// the configuration alone, with reads only (the tool calls it before it
// answers confirmation_required, spec REQ-7): the configured project, zone
// names, the flavor auto picks with its size, the image name and the boot
// disk it needs, then the price — of a VM from the price-calculation API
// when it answers (within 5 s, as deploy_plan), else the rate card with
// the API's error (price_api_error). Lookups are
// best effort: what cannot be read stays as it is. The one error is a
// refusal: the VM's image is in the catalogue but the project cannot use it
// (images.NotInProjectError) — the call would be refused after consent.
func (e *Engine) CompletePreview(ctx context.Context, p *CreatePreview) error {
	return e.completePreview(ctx, p, nil, true)
}

// completePreview is CompletePreview with the flavor pick of the call:
// pick chooses the flavor from the catalogue (nil: PickVMFlavor with the
// flavor of the preview, as provision does); network adds the check of the
// subnet and the security group provision would take.
func (e *Engine) completePreview(ctx context.Context, p *CreatePreview, pick func([]*provision.Flavor) (string, error), network bool) error {
	if p.ProjectID == "" && p.Resource != ResourceS3Bucket && p.Resource != ResourceS3Object && !contains(p.Missing, "project_id") {
		p.ProjectID, p.ProjectFrom = e.Config.ProjectID, e.Config.ProjectOrigin
		if p.ProjectID == "" {
			p.Missing = append(p.Missing, "project_id")
		}
	}
	priced := false
	defer func() {
		if !priced {
			p.Price()
		}
	}()
	zone := p.Zone
	if p.VM != nil {
		zone = &p.VM.Zone
	}
	needZone := zone != nil && zone.ID != "" && (zone.Name == "" || zone.Name == zone.ID)
	disk := p.Resource == ResourceDisk && p.Disk != nil && p.Disk.SizeGB > 0
	if (!needZone && p.VM == nil && !disk) || e.Auth == nil || e.Cloud == nil {
		return nil
	}
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, PreviewLookupTimeout)
	defer cancel()
	tok, err := e.Auth.Token(ctx)
	if err != nil {
		return nil
	}
	e.Cloud.SetToken(tok.Value)
	if needZone {
		if zones, err := e.Cloud.ListAvailabilityZones(ctx); err == nil {
			for _, z := range zones {
				if z.ID == zone.ID {
					zone.Name = z.Name
					break
				}
			}
		}
	}
	if p.VM == nil {
		if disk {
			p.priceFromAPI(ctx, e.Cloud, false)
			priced = true
		}
		return nil
	}
	vm := p.VM
	if pick == nil {
		pick = func(flavors []*provision.Flavor) (string, error) {
			return PickVMFlavorIn(flavors, firstNonEmpty(vm.Flavor.ID, vm.Flavor.Name), &vm.Zone)
		}
	}
	var flavorErr error
	var picked *provision.Flavor
	if flavors, err := e.Cloud.ListFlavors(ctx); err == nil {
		id, err := pick(flavors)
		if ce := (*clerrors.CLIError)(nil); errors.As(err, &ce) && (ce.Code == clerrors.CodeNotFound || ce.Code == clerrors.CodeUsage) {
			flavorErr = err
		}
		if err == nil {
			for _, f := range flavors {
				if f.ID == id {
					vm.Flavor, picked = deployplan.SpecOf(f), f
					break
				}
			}
		}
	}
	// The refusals the reads find come together, in the order of the
	// checks — the flavor (the call picks it first), the image, then the
	// network — so the call names them all at once (clierrors.Refusals,
	// dogfood 28.10).
	cat := images.Catalog{Cloud: e.Cloud, ProjectID: p.ProjectID}
	marketplace := false
	var image *provision.ImageDetail
	imageErr := func() error {
		checked := false
		if vm.Image.ID == "" && vm.Image.Name != "" {
			// image by name: the call resolves it the same way. The
			// catalogue without the image, with several, or with an
			// unreadable project catalogue/visibility view refuses the
			// preview before consent.
			img, err := cat.Resolve(ctx, vm.Image.Name)
			if err != nil {
				return err
			}
			if img.NotInProject {
				return images.NotInProjectError(img.Name)
			}
			vm.Image.ID, vm.Image.Name, checked = img.ID, img.Name, true
			marketplace = img.Type == provision.ImageTypeMarketplace
		}
		if vm.Image.ID != "" {
			img, err := e.Cloud.GetImage(ctx, vm.Image.ID)
			if imageDecided(err) {
				return images.NotFoundError(vm.Image.ID)
			}
			if err != nil {
				if !checked {
					return clerrors.Prefix(i18n.T("get image details: ", "сведения об образе: "), err)
				}
				return nil
			}
			if img == nil || img.ID == "" {
				if !checked {
					return images.NotFoundError(vm.Image.ID)
				}
				return nil
			}
			if !checked {
				if err := cat.MarkInProject(ctx, img); err != nil {
					return err
				}
				if img.NotInProject {
					return images.NotInProjectError(firstNonEmpty(img.Name, img.ID))
				}
			}
			if img.Name != "" {
				vm.Image.Name = img.Name
			}
			if img.Type != "" {
				marketplace = img.Type == provision.ImageTypeMarketplace
			}
			// Raised to the image's minimum: said before the question,
			// as the create says it (agent run of 1.7.0, №15).
			var raised string
			vm.Disk.SizeGB, raised = provision.BootDiskGB(vm.Disk.SizeGB, img.MinDisk)
			if raised != "" {
				p.Warnings = append(p.Warnings, raised)
			}
			image = img
		}
		return nil
	}()
	p.BootImage = image
	p.addCatalogueLines(picked, image)
	p.SetMarketplace(marketplace)
	p.priceFromAPI(ctx, e.Cloud, marketplace)
	priced = true
	var networkErr error
	if network {
		nctx, ncancel := context.WithTimeout(parent, networkCheckTimeout)
		defer ncancel()
		var subnet *provision.Subnet
		var group *provision.SecurityGroup
		var check *NetworkCheck
		check, subnet, group, networkErr = e.checkNetwork(nctx, p.ProjectID, vm.Zone.ID, vm.Zone.Name, p.SubnetID)
		p.addNetworkCheck(check)
		p.pickedNetwork(subnet, group)
	}
	qctx, qcancel := context.WithTimeout(parent, PreviewLookupTimeout)
	defer qcancel()
	p.Quota = e.quotaCheck(qctx, p.ProjectID)
	return clerrors.Join(flavorErr, imageErr, networkErr)
}

// Keep the flags for scripts and the same warning text for the CLI and MCP.
func (p *CreatePreview) addNetworkCheck(check *NetworkCheck) {
	if check != nil && *check != (NetworkCheck{}) {
		p.NetworkCheck = check
		p.Warnings = append(check.lines(), p.Warnings...)
	}
}

// pickedNetwork names in p the subnet and the security group the VM gets,
// as provision picks them (checkNetwork): what evo picks itself, the
// preview names before the question (axis 4; agent run of 1.7.0, №8) —
// deploy's preview named both, provision's neither. The group is also
// where the ports open (PortsGroup).
func (p *CreatePreview) pickedNetwork(subnet *provision.Subnet, group *provision.SecurityGroup) {
	if subnet != nil && (p.SubnetID == "" || p.SubnetID == subnet.ID) {
		p.SubnetID, p.SubnetName = subnet.ID, subnet.Name
	}
	if group == nil {
		return
	}
	p.PortsGroup(group.Name)
	if p.SecurityGroup == nil {
		p.SecurityGroup = &NetworkRef{ID: group.ID, Name: group.Name}
	}
}

// FlavorOutOfZone is provision.FlavorOutOfZone for the zone of a preview
// (D67): nil zone is no decision.
func FlavorOutOfZone(f *provision.Flavor, zone *deployplan.RefSpec) error {
	if zone == nil {
		return nil
	}
	return provision.FlavorOutOfZone(f, zone.ID, zone.Name)
}

// FlavorsInZone is provision.FlavorsInZone for the zone of a preview.
func FlavorsInZone(flavors []*provision.Flavor, zone *deployplan.RefSpec) []*provision.Flavor {
	if zone == nil {
		return flavors
	}
	return provision.FlavorsInZone(flavors, zone.ID, zone.Name)
}

// PickVMFlavorIn is PickVMFlavor for a VM in zone: the automatic pick
// ("" or "auto") takes a flavor of the zone (FlavorsInZone); the flavor
// picked or named out of the zone is refused (FlavorOutOfZone) — the same in
// the preview and in the create.
func PickVMFlavorIn(flavors []*provision.Flavor, want string, zone *deployplan.RefSpec) (string, error) {
	pool := flavors
	if want == "" || want == "auto" {
		pool = FlavorsInZone(flavors, zone)
	}
	id, err := PickVMFlavor(pool, want)
	if err != nil {
		return "", err
	}
	for _, f := range flavors {
		if f.ID == id {
			return id, FlavorOutOfZone(f, zone)
		}
	}
	return id, nil
}

// addCatalogueLines says what the catalogue says of the VM's flavor and
// image that the call does not check yet (D54 before the probes P35, P36;
// FB15-2, FB15-5): the zones a VM of the flavor can be created in, and the
// image's minimum vCPU and RAM. Only from the catalogue's fields: a flavor
// that names no zones, an image without minimums add nothing.
func (p *CreatePreview) addCatalogueLines(f *provision.Flavor, img *provision.ImageDetail) {
	if f != nil {
		if z := f.ZoneNames(); z != nil {
			// As the answer decodes it ([]any), the same in-process and
			// after JSON.
			zones := make([]any, len(z))
			for i, n := range z {
				zones[i] = n
			}
			p.Add("flavor_zones", zones)
		}
	}
	if img != nil {
		if img.MinCPU > 0 {
			p.Add("image_min_cpu", img.MinCPU)
		}
		if img.MinRAM > 0 {
			p.Add("image_min_ram_gb", img.MinRAM)
		}
	}
}

// imageDecided reports an image lookup the catalogue answered: no such
// image (NOT_FOUND) or several of the name (USAGE). The call with the same
// image would fail after the question, so the preview refuses before it
// (D35). Any other error — the network, a 5xx, no right — decides nothing:
// the preview goes on without the image's details, and the call itself
// meets the error.
func imageDecided(err error) bool {
	var ce *clerrors.CLIError
	return errors.As(err, &ce) && (ce.Code == clerrors.CodeNotFound || ce.Code == clerrors.CodeVMNotFound || ce.Code == clerrors.CodeUsage)
}

// PickVMFlavor is the flavor provision creates a VM with: a name or UUID
// as given, or for "" and "auto" the smallest lowcost flavor (free tier is
// limited to one VM, usually in use, so it is skipped), else the smallest
// other one; ties by name and id. It returns the flavor's UUID.
func PickVMFlavor(flavors []*provision.Flavor, want string) (string, error) {
	if want != "" && want != "auto" {
		for _, f := range flavors {
			if f.Name == want || f.ID == want {
				return f.ID, nil
			}
		}
		if isUUID(want) {
			return want, nil
		}
		return "", flavorNotFound(want, flavors)
	}
	smallest := func(keep func(*provision.Flavor) bool) *provision.Flavor {
		var best *provision.Flavor
		for _, f := range flavors {
			if keep(f) && (best == nil || provision.CompareFlavorSize(f, best) < 0) {
				best = f
			}
		}
		return best
	}
	for _, keep := range []func(*provision.Flavor) bool{
		func(f *provision.Flavor) bool {
			name := strings.ToLower(f.Name)
			return !f.FreeTier && !strings.Contains(name, "free") && strings.Contains(name, "low")
		},
		func(f *provision.Flavor) bool { return !f.FreeTier },
		func(*provision.Flavor) bool { return true },
	} {
		if best := smallest(keep); best != nil {
			return best.ID, nil
		}
	}
	return "", nil
}

// flavorNotFound is the refusal of a flavor the catalogue has not, one for
// provision and deploy, before the question and after it: the catalogue
// answered, so the call fails, as for an image (#470, D39).
func flavorNotFound(ref string, flavors []*provision.Flavor) error {
	names := make([]string, len(flavors))
	for i, f := range flavors {
		names[i] = strconv.Quote(f.Name) + " (" + strconv.Quote(f.ID) + ")"
	}
	return clerrors.New(clerrors.CodeNotFound,
		i18n.Tf("flavor %q not found. Available: %s", "flavor %q не найден. Есть: %s", ref, strings.Join(names, ", ")),
		i18n.T("Pick one of 'evo vm flavors', or auto.", "Выберите один из 'evo vm flavors' или auto."))
}

func isUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, c := range s {
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !strings.ContainsRune("0123456789abcdefABCDEF", c) {
				return false
			}
		}
	}
	return true
}

// ShellQuoteCLI returns s wrapped in single quotes for safe copy-paste into
// POSIX shells and PowerShell when s is a non-empty, valid UTF-8, single-line
// printable value containing no ASCII or typographic single quotes (since POSIX
// and PowerShell escape single quotes differently). Otherwise it returns ("", false),
// signaling callers to show a diagnostic representation and a safe target
// selection path instead of an unsafe or shell-specific command.
func ShellQuoteCLI(s string) (string, bool) {
	if s == "" || !utf8.ValidString(s) {
		return "", false
	}
	for _, r := range s {
		if r == utf8.RuneError || !strconv.IsPrint(r) || unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp) {
			return "", false
		}
		// Reject ASCII and PowerShell smart single-quote delimiters so the
		// single-quoted argument stays verbatim in both POSIX sh/zsh and PowerShell.
		if r == '\'' || r == '\u2018' || r == '\u2019' || r == '\u201a' || r == '\u201b' {
			return "", false
		}
	}
	return "'" + s + "'", true
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// ShowCreatePreview is the human form of a CreatePreview, in the lines of
// the deploy preview: what is created, the project and where it comes from,
// the zone by name, the key parameters and the price marked as an estimate
// (or a note that there is none). action names the operation in the
// refusal message.
func ShowCreatePreview(action string, p CreatePreview) confirm.Preview {
	zone := p.Zone
	if p.VM != nil {
		zone = &p.VM.Zone
	}
	zoneName := ""
	if zone != nil {
		zoneName = firstNonEmpty(zone.Name, zone.ID)
	}

	var lines []string
	lines = append(lines, createdLine(p))
	switch {
	case p.ProjectID != "":
		lines = append(lines, previewLabel("project", "проект")+projectText(p.ProjectID, p.ProjectFrom))
		if p.ProjectNote != "" {
			lines = append(lines, previewLabel("warning", "внимание")+p.ProjectNote)
		}
	case p.ProjectNote != "":
		lines = append(lines, previewLabel("project", "проект")+p.ProjectNote)
	}
	if vm := p.VM; vm != nil {
		if vm.Flavor.Name != "" || vm.Flavor.ID != "" {
			f := vm.Flavor
			f.Name = firstNonEmpty(f.Name, f.ID)
			lines = append(lines, previewLabel("flavor", "flavor")+flavorText(f))
		}
		if zoneName != "" {
			lines = append(lines, previewLabel("zone", "зона")+refText(*zone))
		}
		if vm.Image.ID != "" || vm.Image.Name != "" {
			lines = append(lines, previewLabel("image", "образ")+refText(vm.Image))
		}
		if vm.Disk.SizeGB > 0 {
			lines = append(lines, bootDiskLine(vm.Disk.SizeGB))
		}
		switch {
		case p.SecurityGroup != nil:
			// deploy: the network it resolved, as its preview said it.
			lines = append(lines, previewLabel("network", "сеть")+i18n.Tf("subnet %s, security group %s", "подсеть %s, группа безопасности %s",
				quotePreview(firstNonEmpty(p.SubnetName, p.SubnetID)), quotePreview(firstNonEmpty(p.SecurityGroup.Name, p.SecurityGroup.ID))))
		case p.SubnetID != "":
			// deploy_apply: the subnet of the plan, by name when the plan
			// kept it (Линия CLI).
			subnet := strconv.Quote(p.SubnetID)
			if p.SubnetName != "" && p.SubnetName != p.SubnetID {
				subnet = PreviewText(p.SubnetName) + " (" + strconv.Quote(p.SubnetID) + ")"
			}
			lines = append(lines, previewLabel("network", "сеть")+i18n.Tf("subnet %s", "подсеть %s", subnet))
		}
		if p.PublicIP != nil {
			if p.AdoptContinuation && p.FloatingIPAction == "" {
				lines = append(lines, continuationPublicIPLine(*p.PublicIP, p.AdoptFloatingIPID))
			} else {
				lines = append(lines, publicIPLine(*p.PublicIP, p.FloatingIPAction))
			}
		}
		source, group := sgrules.Anywhere, ""
		for _, prm := range namedParams(p.Params) {
			switch prm.Key {
			case "ports_source":
				source = paramValue(prm.Value)
			case "ports_group":
				group = paramValue(prm.Value)
			}
		}
		for _, prm := range namedParams(p.Params) {
			v := paramValue(prm.Value)
			switch {
			case v == "", prm.Key == "ports_source", prm.Key == "ports_group":
				// The source and the group are said on the line of the ports.
			case prm.Key == "ports":
				lines = append(lines, portsLine(v, source, group))
			case prm.Key == "image_metadata":
				lines = append(lines, previewLabel("fields", "поля")+i18n.Tf("%s of the image, as given", "%s — поля образа с заданными значениями", v))
			default:
				lines = append(lines, paramLine(prm))
			}
		}
	} else {
		if zoneName != "" {
			shown := refText(*zone)
			if p.Resource == ResourceRedis {
				shown = PreviewText(shown)
			}
			lines = append(lines, previewLabel("zone", "зона")+shown)
		}
		if d := p.Disk; d != nil && p.Resource == ResourceDisk {
			size := i18n.Tf("%d GB", "%d ГБ", d.SizeGB)
			if d.Type != "" {
				size += i18n.Tf(", type %s", ", тип %s", d.Type)
			}
			lines = append(lines, previewLabel("disk", "диск")+size)
		}
		for _, prm := range namedParams(p.Params) {
			label := ParamLabel(prm.Key)
			if names, ok := redisParamLabels[prm.Key]; p.Resource == ResourceRedis && ok {
				label = i18n.T(names.en, names.ru)
			}
			if l := labelledParamLine(prm, label); l != "" {
				lines = append(lines, l)
			}
		}
		if p.Resource == ResourceDiskResize {
			lines = append(lines, i18n.T("then grow the partition and the file system on the VM (growpart, resize2fs)",
				"после этого расширьте раздел и файловую систему на ВМ (growpart, resize2fs)"))
		}
	}
	if len(p.Missing) > 0 {
		names := make([]string, len(p.Missing))
		for i, m := range p.Missing {
			names[i] = missingText(m)
		}
		lines = append(lines, previewLabel("not set", "не задано")+strings.Join(names, ", ")+
			i18n.T(": the call will fail without it", ": без этого команда завершится ошибкой"))
	}
	// On a deploy_apply continuation the CLI shows the incremental
	// floating IP cost from the consent fields. The VM already exists.
	if action != "deploy_apply" || !p.AdoptContinuation {
		lines = append(lines, createCostLines(p)...)
	}
	if l := p.Quota.line(); l != "" {
		lines = append(lines, l)
	}
	for _, w := range p.Warnings {
		lines = append(lines, previewLabel("warning", "внимание")+w)
	}

	return confirm.Preview{Action: action, Summary: createSummary(p, zoneName), Lines: lines}
}

// createSummary is the heading of the preview, phrased as for deploy.
// The names in it — of the resource, its zone, its flavor — go through
// PreviewText, as the lines of the preview do: the heading is printed as it
// is, in the question and in «Confirmed: …» of --yes, and the zone and the
// flavor are the cloud's words (#2035; the invariant
// TestHumanOutput_CloudTextIsClean).
func createSummary(p CreatePreview, zone string) string {
	p.Name = PreviewText(p.Name)
	inZone := ""
	if zone != "" {
		inZone = i18n.Tf(" in %s", " в зоне %s", PreviewText(zone))
	}
	switch p.Resource {
	case ResourceVM:
		if p.AdoptingVMID != "" {
			s := i18n.Tf("continue existing VM %s (%s)", "продолжить существующую ВМ %s (%s)", p.Name, PreviewText(p.AdoptingVMID))
			if p.VM != nil && p.VM.Flavor.Name != "" {
				s += " (" + PreviewText(p.VM.Flavor.Name) + ")"
			}
			return s + inZone
		}
		s := i18n.Tf("create VM %s", "создать ВМ %s", p.Name)
		if p.VM != nil && p.VM.Flavor.Name != "" {
			s += " (" + PreviewText(p.VM.Flavor.Name) + ")"
		}
		return s + inZone
	case ResourceDisk:
		s := i18n.Tf("create disk %s", "создать диск %s", p.Name)
		if p.Disk != nil {
			s += i18n.Tf(" (%d GB)", " (%d ГБ)", p.Disk.SizeGB)
		}
		return s + inZone
	case ResourceDiskResize:
		size := 0
		if p.Disk != nil {
			size = p.Disk.SizeGB
		}
		return i18n.Tf("grow disk %s to %d GB", "увеличить диск %s до %d ГБ", p.Name, size)
	case ResourcePGCluster:
		return i18n.Tf("create PostgreSQL cluster %s", "создать кластер PostgreSQL %s", p.Name) + inZone
	case ResourceK8sCluster:
		return i18n.Tf("create Kubernetes cluster %s", "создать кластер Kubernetes %s", p.Name) + inZone
	case ResourceK8sNodePool:
		return i18n.Tf("add node pool %s to a Kubernetes cluster", "добавить группу узлов %s в кластер Kubernetes", p.Name) + inZone
	case ResourceK8sAddon:
		return i18n.Tf("install addon %s into a Kubernetes cluster", "установить плагин %s в кластер Kubernetes", p.Name)
	case ResourceS3Bucket:
		return i18n.Tf("create bucket %s", "создать бакет %s", p.Name)
	case ResourceARRegistry:
		return i18n.Tf("create registry %s", "создать реестр %s", p.Name)
	case ResourceCAApp:
		return i18n.Tf("create and run container app %s", "создать и запустить приложение %s", p.Name)
	case ResourceKafka:
		return i18n.Tf("create Kafka cluster %s", "создать кластер Kafka %s", p.Name) + inZone
	case ResourceLB:
		return i18n.Tf("create load balancer %s", "создать балансировщик %s", p.Name) + inZone
	case ResourceRedis:
		return i18n.Tf("create Redis cluster %s", "создать кластер Redis %s", p.Name) + inZone
	case ResourceSNAT:
		return i18n.Tf("create SNAT gateway %s", "создать шлюз SNAT %s", p.Name) + inZone
	case ResourceDNSZone:
		return i18n.Tf("create DNS zone %s", "создать зону DNS %s", p.Name)
	case ResourceImage:
		return i18n.Tf("create image %s", "создать образ %s", p.Name) + inZone
	case ResourceBackup:
		return i18n.Tf("back up as %s", "создать резервную копию %s", p.Name) + inZone
	case ResourcePGBackup:
		return i18n.Tf("back up a PostgreSQL cluster as %s", "создать резервную копию %s кластера PostgreSQL", p.Name)
	case ResourceS3Object:
		return i18n.Tf("upload object %s", "загрузить объект %s", p.Name)
	case ResourceSecret:
		return i18n.Tf("create secret %s", "создать секрет %s", p.Name)
	case ResourceStack:
		return i18n.Tf("create the resources of stack job %s", "создать ресурсы задания стека %s", p.Name)
	case ResourceTargetGroup:
		return i18n.Tf("create target group %s", "создать группу целей %s", p.Name)
	case ResourceSubnet:
		return i18n.Tf("create subnet %s", "создать подсеть %s", p.Name) + inZone
	case ResourceVPC:
		return i18n.Tf("create VPC %s", "создать VPC %s", p.Name)
	case ResourceVPCRoute:
		return i18n.Tf("add static route %s to a VPC", "добавить статический маршрут %s в VPC", p.Name)
	}
	return i18n.Tf("create %s %s", "создать %s %s", p.Resource, p.Name)
}

// createdLine is the first line: what will be created (and billed).
func createdLine(p CreatePreview) string {
	var what []string
	switch p.Resource {
	case ResourceVM:
		if p.AdoptingVMID != "" {
			if p.PublicIP == nil || *p.PublicIP {
				switch p.FloatingIPAction {
				case "attached":
					return i18n.Tf(
						"Will continue existing VM %s (%s): no new VM, boot disk, or floating IP will be created; completes remaining setup steps",
						"Будет продолжена существующая ВМ %s (%s): новая ВМ, загрузочный диск и floating IP не создаются; будут выполнены оставшиеся шаги настройки",
						p.Name, PreviewText(p.AdoptingVMID),
					)
				case "reuse":
					return i18n.Tf(
						"Will continue existing VM %s (%s): no new VM, boot disk, or floating IP will be created; completes remaining network and setup steps (existing floating IP, ports)",
						"Будет продолжена существующая ВМ %s (%s): новая ВМ, загрузочный диск и floating IP не создаются; будут выполнены оставшиеся сетевые и настроечные шаги (существующий floating IP, порты)",
						p.Name, PreviewText(p.AdoptingVMID),
					)
				case "foreign":
					return i18n.Tf(
						"Will continue existing VM %s (%s): no new VM, boot disk, or floating IP will be created; recorded floating IP is bound to another resource",
						"Будет продолжена существующая ВМ %s (%s): новая ВМ, загрузочный диск и floating IP не создаются; сохранённый floating IP привязан к другому ресурсу",
						p.Name, PreviewText(p.AdoptingVMID),
					)
				}
				return i18n.Tf(
					"Will continue existing VM %s (%s): no new VM or boot disk will be created; completes remaining network and setup steps (floating IP, ports)",
					"Будет продолжена существующая ВМ %s (%s): новая ВМ и загрузочный диск не создаются; будут выполнены оставшиеся сетевые и настроечные шаги (floating IP, порты)",
					p.Name, PreviewText(p.AdoptingVMID),
				)
			}
			return i18n.Tf(
				"Will continue existing VM %s (%s): no new VM or boot disk will be created; completes remaining setup steps",
				"Будет продолжена существующая ВМ %s (%s): новая ВМ и загрузочный диск не создаются; будут выполнены оставшиеся шаги настройки",
				p.Name, PreviewText(p.AdoptingVMID),
			)
		}
		// The same resources as its price_classes (createdResources).
		for _, r := range createdResources(p) {
			switch r {
			case ResourceVM:
				what = append(what, i18n.Tf("VM %s", "ВМ %s", p.Name))
			case ResourceDisk:
				what = append(what, i18n.Tf("a %d GB boot disk", "загрузочный диск %d ГБ", p.VM.Disk.SizeGB))
			case ResourceFloatingIP:
				what = append(what, i18n.T("a floating IP", "floating IP"))
			}
		}
	case ResourceDisk:
		what = append(what, i18n.Tf("disk %s", "диск %s", p.Name))
	case ResourceDiskResize:
		size := 0
		if p.Disk != nil {
			size = p.Disk.SizeGB
		}
		return i18n.Tf("Will change: disk %s grows to %d GB (it cannot shrink back)",
			"Будет изменено: диск %s увеличится до %d ГБ (уменьшить обратно нельзя)", p.Name, size)
	case ResourcePGCluster:
		what = append(what, i18n.Tf("Managed PostgreSQL cluster %s", "кластер Managed PostgreSQL %s", p.Name))
	case ResourceK8sCluster:
		what = append(what, i18n.Tf("Managed Kubernetes cluster %s", "кластер Managed Kubernetes %s", p.Name))
	case ResourceK8sNodePool:
		what = append(what, i18n.Tf("worker node pool %s", "группа рабочих узлов %s", p.Name))
	case ResourceK8sAddon:
		return i18n.Tf("Will install: addon %s into the cluster (the cluster's nodes run it)",
			"Будет установлено: плагин %s в кластер (работает на узлах кластера)", p.Name)
	case ResourceS3Bucket:
		what = append(what, i18n.Tf("Object Storage bucket %s", "бакет Object Storage %s", p.Name))
	case ResourceARRegistry:
		what = append(what, i18n.Tf("Artifact Registry registry %s", "реестр Artifact Registry %s", p.Name))
	case ResourceCAApp:
		what = append(what, i18n.Tf("container app %s", "приложение Container Apps %s", p.Name))
	case ResourceKafka:
		what = append(what, i18n.Tf("Managed Kafka cluster %s", "кластер Managed Kafka %s", p.Name))
	case ResourceLB:
		what = append(what, i18n.Tf("L4 load balancer %s", "балансировщик L4 %s", p.Name))
	case ResourceRedis:
		what = append(what, i18n.Tf("Managed Redis cluster %s", "кластер Managed Redis %s", PreviewText(p.Name)))
	case ResourceSNAT:
		what = append(what, i18n.Tf("public SNAT gateway %s", "публичный шлюз SNAT %s", p.Name))
	case ResourceDNSZone:
		what = append(what, i18n.Tf("Evolution DNS zone %s", "зона Evolution DNS %s", p.Name))
	case ResourceImage:
		what = append(what, i18n.Tf("image %s", "образ %s", p.Name))
	case ResourceBackup:
		what = append(what, i18n.Tf("backup %s, kept until it is deleted", "резервная копия %s, хранится, пока её не удалят", p.Name))
	case ResourcePGBackup:
		what = append(what, i18n.Tf("manual backup %s of the cluster", "ручная резервная копия %s кластера", p.Name))
	case ResourceS3Object:
		what = append(what, i18n.Tf("Object Storage object %s (an object of the key is overwritten)",
			"объект Object Storage %s (объект с этим ключом перезаписывается)", p.Name))
	case ResourceSecret:
		what = append(what, i18n.Tf("Secret Manager secret %s", "секрет Secret Manager %s", p.Name))
	case ResourceStack:
		what = append(what, i18n.Tf("the resources of stack job %s (stack_plan lists them)",
			"ресурсы задания стека %s (их перечисляет stack_plan)", p.Name))
	case ResourceTargetGroup:
		what = append(what, i18n.Tf("load balancer target group %s", "группа целей балансировщика %s", p.Name))
	case ResourceSubnet:
		what = append(what, i18n.Tf("subnet %s", "подсеть %s", p.Name))
	case ResourceVPC:
		what = append(what, i18n.Tf("VPC %s", "VPC %s", p.Name))
	case ResourceVPCRoute:
		what = append(what, i18n.Tf("static route %s", "статический маршрут %s", p.Name))
	default:
		what = append(what, p.Resource+" "+p.Name)
	}
	return i18n.T("Will create: ", "Будет создано: ") + strings.Join(what, ", ")
}

// createCostLines is the price: in the words of deploy (the API's price or
// the estimate, with its source), or why there is none.
func createCostLines(p CreatePreview) []string {
	if p.Cost != nil {
		if p.Resource == ResourceVM {
			return vmCostLines(*p.Cost, true)
		}
		if p.Resource == ResourcePGCluster {
			c := p.Cost
			return []string{previewLabel("cost", "цена") + i18n.Tf("~%.2f %s/month: nodes %.2f (%g/hour), storage %.2f (~%.4f %s/hour); estimate by the tariff of %s, not a bill: %s",
				"~%.2f %s в месяц: узлы %.2f (%g в час), хранилище %.2f (~%.4f %s в час); оценка по тарифу от %s, не счёт: %s",
				c.TotalMonthlyRub, c.Currency, c.ComputeMonthlyRub, c.HourlyRub, c.DiskMonthlyRub, c.TotalHourlyRub, c.Currency, pricing.PGTariffDate, p.TariffURL)}
		}
		if p.Resource == ResourceDNSZone {
			c := p.Cost
			ru, _ := pricing.SourceRU(c.Source)
			return []string{previewLabel("cost", "цена") + i18n.Tf("%.3f %s/day (~%.2f %s per 730-hour month), %s: %s",
				"%.3f %s в день (~%.2f %s за 730 ч), %s: %s", c.DailyRub, c.Currency, c.TotalMonthlyRub, c.Currency, i18n.T(c.Source, ru), p.TariffURL)}
		}
		c := p.Cost
		total := i18n.T("Hourly total (total_hourly_rub) unavailable", "Общая цена в час (total_hourly_rub) недоступна")
		if c.TotalHourlyRub != 0 {
			total = i18n.Tf("Hourly total (total_hourly_rub) %g %s", "Общая цена в час (total_hourly_rub) %g %s", c.TotalHourlyRub, c.Currency)
		}
		lines := []string{previewLabel("cost", "цена") + i18n.Tf(
			"~%.2f %s/month (disk), %s. %s, hourly compute (hourly_rub) %g %s.",
			"~%.2f %s в месяц (диск), %s. %s, вычисления в час (hourly_rub) %g %s.",
			c.TotalMonthlyRub, c.Currency, costNoteFor(*c), total, c.HourlyRub, c.Currency)}
		if p.Cost.PriceAPIError != "" {
			lines = append(lines, previewLabel("API price", "цена API")+i18n.Tf("none (%s), the estimate is shown",
				"не получена (%s), показана оценка", p.Cost.PriceAPIError))
		}
		return lines
	}
	if p.Resource == ResourceVM {
		return []string{previewLabel("cost", "цена") + i18n.T("not estimated: the flavor size is unknown (see 'evo vm flavors')",
			"не оценена: размер flavor неизвестен (см. 'evo vm flavors')")}
	}
	if c := classOf(p.Resource, p); c.Class == PriceZeroAtCreate {
		if p.Resource == ResourceSubnet {
			return []string{previewLabel("cost", "цена") + i18n.Tf("0 RUB — %s: %s", "0 ₽ — %s: %s", c.Note, p.TariffURL)}
		}
		if p.Resource == ResourceVPC {
			return []string{previewLabel("cost", "цена") + i18n.Tf("0 RUB (%s): %s", "0 ₽ (%s): %s", c.Note, p.TariffURL)}
		}
		return []string{previewLabel("cost", "цена") + i18n.Tf("0 at creation; billed by use — %s: tariff %s",
			"при создании 0 ₽; оплата по использованию — %s: тариф %s", c.Note, p.TariffURL)}
	} else if c.Note != "" {
		return []string{previewLabel("cost", "цена") + i18n.Tf("price unknown, the resource is billable: %s; tariff %s",
			"цена неизвестна, ресурс платный: %s; тариф %s", c.Note, p.TariffURL)}
	}
	return []string{previewLabel("cost", "цена") + i18n.Tf("price unknown, the resource is billable: tariff %s",
		"цена неизвестна, ресурс платный: тариф %s", p.TariffURL)}
}

func missingText(m string) string {
	switch m {
	case "project_id":
		return i18n.T("project (--project-id or CLOUDRU_PROJECT_ID)", "проект (--project-id или CLOUDRU_PROJECT_ID)")
	case "image_id":
		return i18n.T("image (--image, --image-id or CLOUDRU_IMAGE_ID)", "образ (--image, --image-id или CLOUDRU_IMAGE_ID)")
	case "region":
		return i18n.T("zone (--region or CLOUDRU_REGION)", "зона (--region или CLOUDRU_REGION)")
	}
	return m
}

var redisParamLabels = map[string]struct{ en, ru string }{
	"specification_id": {"specification", "конфигурация"},
	"cpu":              {"vCPU", "виртуальных ядер"}, "memory_gb": {"RAM", "память"},
	"version_id": {"version ID", "версия Redis"}, "type": {"type", "тип кластера"},
	"shards": {"shards", "шардов"}, "hosts_per_shard": {"hosts per shard", "узлов на шард"},
}

// paramLabels name the key parameters in both languages; gb marks a size
// in gigabytes.
var paramLabels = map[string]struct {
	en, ru string
	gb     bool
}{
	"name":              {"name", "имя", false},
	"action":            {"action", "действие", false},
	"direction":         {"direction", "направление", false},
	"ether_type":        {"ether type", "тип сети", false},
	"flavor_id":         {"flavor", "flavor", false},
	"ip_protocol":       {"protocol", "протокол", false},
	"listener_name":     {"listener name", "имя слушателя", false},
	"port_range":        {"port range", "диапазон портов", false},
	"rule_name":         {"rule name", "имя правила", false},
	"specification_id":  {"specification", "конфигурация", false},
	"update":            {"update", "обновление", false},
	"visibility":        {"visibility", "видимость", false},
	"version":           {"version", "версия", false},
	"access":            {"access", "доступ", false},
	"cpu":               {"vCPU", "vCPU", false},
	"memory_gb":         {"RAM", "RAM", true},
	"size_bytes":        {"size, bytes", "размер, байт", false},
	"ram":               {"RAM", "RAM", true},
	"ram_gb":            {"RAM", "RAM", true},
	"storage_gb":        {"storage", "хранилище", true},
	"disk_gb":           {"node disk", "диск узла", true},
	"instances":         {"nodes", "узлов", false},
	"count":             {"nodes", "узлов", false},
	"master_count":      {"masters", "мастеров", false},
	"deployment_mode":   {"mode", "режим", false},
	"subnet_id":         {"subnet", "подсеть", false},
	"nodes_subnet_id":   {"subnet", "подсеть", false},
	"security_group_id": {"SG", "группа SG", false},
	"initial_database":  {"database", "база", false},
	"backup_enabled":    {"backups", "бэкапы", false},
	"flavor":            {"flavor", "flavor", false},
	"kube_api_internet": {"public API", "API извне", false},
	"public":            {"public access", "доступ из интернета", false},
	"external":          {"public address", "публичный адрес", false},
	"ui_enabled":        {"Kafka UI", "Kafka UI", false},

	"cruise_control_enabled":                {"Cruise Control", "Cruise Control", false},
	"cruise_control_rebalance_auto_enabled": {"auto-rebalance", "авторебаланс", false},
	// Kafka (spec of 10.11): «combined» — every host is a broker and a
	// controller; the mode cannot be changed after the creation.
	"controllers": {"controllers (combined: on the brokers; the mode is fixed at creation; dedicated controllers only in the Cloud.ru console)",
		"контроллеры (combined — на брокерах; режим не меняется после создания; выделенные — только в консоли Cloud.ru)", false},
	"backup_schedule":          {"backup schedule (cron)", "расписание бэкапов (cron)", false},
	"backup_retention_days":    {"backups kept, days", "бэкапы хранятся, дней", false},
	"health_check":             {"health check", "проверка здоровья", false},
	"protocol":                 {"protocol", "протокол", false},
	"kms_key_id":               {"KMS key", "ключ KMS", false},
	"cluster_sa_id":            {"account", "аккаунт", false},
	"cluster_id":               {"cluster", "кластер", false},
	"product":                  {"product", "продукт", false},
	"ssh_public_key":           {"SSH key", "ключ SSH", false},
	"user_ssh_public_keys":     {"user SSH keys", "ключи SSH пользователя", false},
	"region":                   {"region", "регион", false},
	"attach_to":                {"attach to", "к ВМ", false},
	"disk_id":                  {"disk", "диск", false},
	"has_user_data_template":   {"cloud-init template", "шаблон cloud-init", false},
	"description":              {"about", "описание", false},
	"display_name":             {"display name", "отображаемое имя", false},
	"intermediate_certificate": {"intermediate chain", "промежуточная цепочка", false},
	"user_data_template":       {"cloud-init template", "шаблон cloud-init", false},
	"lc_collate":               {"collation (LC_COLLATE)", "сортировка (LC_COLLATE)", false},
	"lc_ctype":                 {"character classes (LC_CTYPE)", "классы символов (LC_CTYPE)", false},
	"target_port":              {"target port", "порт целей", false},
	"cluster_name":             {"cluster name", "имя кластера", false},
	"addon_version":            {"addon version", "версия плагина", false},
	"support":                  {"support", "поддержка", false},
	"namespace":                {"namespace", "пространство имён", false},
	"requires_kube":            {"needs Kubernetes", "нужен Kubernetes", false},
	"cluster_version":          {"cluster Kubernetes", "Kubernetes кластера", false},
	"requires_workers":         {"needs ready nodes", "нужно готовых узлов", false},
	"worker_nodes":             {"nodes in pools", "узлов в группах", false},
	"installed":                {"already installed", "уже установлен", false},
	"billable":                 {"billable addon", "платный плагин", false},
	"resolve_mode":             {"on conflict", "при конфликте", false},
	"config_keys":              {"settings", "настройки", false},
	"target_group_id":          {"target group", "группа целей", false},
	"target_group_name":        {"target group name", "имя группы целей", false},
	"targets":                  {"targets", "цели", false},
	"vpc_id":                   {"VPC", "VPC", false},
	"vpc_name":                 {"VPC name", "имя VPC", false},
	"cidr":                     {"CIDR", "CIDR", false},
	"routed_network":           {"routed", "маршрутизируемая", false},
	"dns_servers":              {"DNS servers", "DNS-серверы", false},
	"flavor_zones":             {"flavor zones", "зоны flavor", false},
	"image_min_cpu":            {"image minimum, vCPU", "минимум образа, vCPU", false},
	"image_min_ram_gb":         {"image minimum, RAM", "минимум образа, RAM", true},
	"floating_ip_name":         {"floating IP name", "имя floating IP", false},
	"floating_ip_name_checked": {"floating IP list checked", "список floating IP проверен", false},
	"interface_types":          {"target interface types", "типы интерфейсов целей", false},
}

// notCheckedLabels name what a k8s_addon preview could not check (its
// not_checked parameter).
var notCheckedLabels = map[string]struct{ en, ru string }{
	"kube_version":  {"the cluster's Kubernetes version (not in the API answer)", "версия Kubernetes кластера (нет в ответе API)"},
	"ready_workers": {"ready nodes (node pools unreadable or autoscaled)", "готовые узлы (группы узлов не прочитались или с автомасштабированием)"},
	"installed":     {"whether the addon is already installed", "установлен ли плагин уже"},
}

// paramLine is one parameter as "label: value"; "" for an empty value.
// RefName is the name a thing referenced as "<base>_id" has in m:
// "<base>_name", else "<base>" when it is a name, not the same id (release
// plan 1.6, «Линия CLI»). One rule for an answer (cli.refValue) and a
// preview (namedParams).
func RefName(m map[string]any, base string) string {
	if name, _ := m[base+"_name"].(string); name != "" {
		return name
	}
	name, _ := m[base].(string)
	return name
}

// namedParams are params as a person reads them: a reference "<x>_id"
// whose thing the preview names (RefName) is one parameter «name (id)»,
// as the CLI shows an answer (cli.refValue); the JSON preview keeps both.
func namedParams(params []PreviewParam) []PreviewParam {
	m := map[string]any{}
	for _, prm := range params {
		m[prm.Key] = prm.Value
	}
	merged := map[string]bool{} // the keys of the names shown with their id
	for _, prm := range params {
		base, ok := strings.CutSuffix(prm.Key, "_id")
		id, _ := prm.Value.(string)
		if name := RefName(m, base); ok && id != "" && name != "" && name != id {
			if _, has := m[base+"_name"].(string); has {
				merged[base+"_name"] = true
			} else {
				merged[base] = true
			}
		}
	}
	out := make([]PreviewParam, 0, len(params))
	for _, prm := range params {
		if merged[prm.Key] {
			continue
		}
		if base, ok := strings.CutSuffix(prm.Key, "_id"); ok {
			id, _ := prm.Value.(string)
			if name := RefName(m, base); id != "" && name != "" && name != id {
				prm.Value = name + " (" + id + ")"
			}
		}
		out = append(out, prm)
	}
	return out
}

// PreviewText is a text value as a person reads it in a preview — a
// dry run and the question of consent alike: as it is, unless it holds a
// control or format character (a line break, a carriage return, a
// terminal's escape, a bidi override), then quoted with them escaped. A
// value the caller gave (a description, Decl.EchoedArgs) or the cloud
// gave then cannot start a line that reads as evo's or move the terminal
// (Astra, #1848). A line or paragraph separator breaks a line as a line
// break does, and bytes that are no UTF-8 are not what the person reads:
// they are escaped as well («Риск», conclusion 234). Such bytes reach a
// preview mostly as U+FFFD already — the answer of a tool is JSON, and so
// is the request — and the replacement character reads as text: it is
// escaped too, so the person sees that the value is not the one typed
// (Astra, #1848 after #1882). The one point for every value a human preview prints:
// the parameters of a preview (paramValue) and the fields of an answer
// beside its message (the CLI). The data of the answer and the request
// keep the value as given.
func PreviewText(s string) string {
	if !utf8.ValidString(s) {
		return quotePreview(s)
	}
	for _, r := range s {
		if r == utf8.RuneError || unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp) {
			return quotePreview(s)
		}
	}
	return s
}

// quotePreview is s quoted as Go quotes it, U+FFFD escaped as well:
// strconv.Quote keeps it, a printable character, as it is.
func quotePreview(s string) string {
	return strings.ReplaceAll(strconv.Quote(s), string(utf8.RuneError), `\ufffd`)
}

func paramLine(prm PreviewParam) string {
	return labelledParamLine(prm, ParamLabel(prm.Key))
}

func labelledParamLine(prm PreviewParam, label string) string {
	if prm.Key == "not_checked" {
		return notCheckedLine(prm.Value)
	}
	v := paramValue(prm.Value)
	if v == "" {
		return ""
	}
	if prm.Key == "visibility" {
		switch v {
		case "private":
			v = i18n.T(v, "приватная")
		case "public":
			v = i18n.T(v, "публичная")
		}
	}
	if paramLabels[prm.Key].gb {
		v += i18n.T(" GB", " ГБ")
	}
	return previewLabel(label, label) + v
}

// ParamLabel is the label a person sees for the preview parameter key, in
// the language of the output: its paramLabels entry, else the key itself.
func ParamLabel(key string) string {
	if l, ok := paramLabels[key]; ok {
		return i18n.T(l.en, l.ru)
	}
	return strings.ReplaceAll(key, "_", "-")
}

// notCheckedLine is the not_checked parameter in words.
func notCheckedLine(v any) string {
	var items []string
	switch x := v.(type) {
	case []string:
		items = x
	case []any:
		for _, e := range x {
			items = append(items, paramValue(e))
		}
	}
	if len(items) == 0 {
		return ""
	}
	words := make([]string, len(items))
	for i, it := range items {
		words[i] = it
		if l, ok := notCheckedLabels[it]; ok {
			words[i] = i18n.T(l.en, l.ru)
		}
	}
	return previewLabel("not checked", "не проверено") + strings.Join(words, "; ")
}

// paramValue is a value of a preview as a person reads it: the whole of
// it — a string, a key of a map, a list — through PreviewText («Риск»,
// conclusion 234).
func paramValue(v any) string { return PreviewText(paramText(v)) }

// paramText is a value of a preview in words, as it is.
func paramText(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case bool:
		if x {
			return i18n.T("yes", "да")
		}
		return i18n.T("no", "нет")
	case float64:
		if x == math.Trunc(x) && math.Abs(x) < 1e15 {
			return fmt.Sprintf("%d", int64(x))
		}
		return fmt.Sprintf("%g", x)
	case []any:
		parts := make([]string, 0, len(x))
		for _, e := range x {
			parts = append(parts, paramText(e))
		}
		return strings.Join(parts, ",")
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, strings.ReplaceAll(k, "_", "-")+" "+paramText(x[k]))
		}
		return strings.Join(parts, ", ")
	}
	return fmt.Sprint(v)
}
