// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package deployplan

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/images"
	"github.com/shatim-ops/evo-cli/internal/pricing"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/sgrules"
	"golang.org/x/crypto/ssh"
)

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-`)

// Params is the input to Resolve. In auto mode, requirement fields (CPU/RAMGB/
// DiskGB) drive flavor/disk selection; in manual mode the explicit *Override
// fields are used. Empty fields fall back to documented defaults.
type Params struct {
	Name    string
	Product string
	Mode    string // "auto" | "manual"
	CPU     int    // requirement (auto-size)
	RAMGB   int    // requirement (auto-size)
	DiskGB  int
	Ports   []int // product ports to open in the security group (e.g. 80,443)
	// Cidr is the source the rules of Ports let in (sgrules.Source:
	// 0.0.0.0/0 when empty, P5).
	Cidr        string
	ComposeFile string
	ExternalIP  bool

	// Manual overrides (by name).
	Flavor   string
	Zone     string
	Image    string
	DiskType string
	Login    string
	SSHKey   string // explicit public key (full "ssh-ed25519 AAAA... comment")
	// CallerSSHKey records that SSHKey came explicitly from the caller in
	// deploy_plan, never from the server's local deploy key or user keys file.
	CallerSSHKey bool `json:"caller_ssh_key,omitempty"`
	// KeyLater: with no SSHKey, the plan is for the agent's deploy key all
	// the same, which is not made for it (a read-only server shows the plan
	// and neither makes the key nor saves the plan, B12-9): the key fields
	// count as filled, as images.Inputs.KeyLater has it. Never saved.
	KeyLater bool `json:"-"`
	// Meta are explicit values of the image's metadata fields
	// (image_metadata): the mandatory ones evo cannot fill. They are kept
	// in the plan file (0600, next to the deploy key) until apply.
	Meta map[string]string `json:"meta,omitempty"`
}

// Resolve performs all read-only discovery and returns a costed plan. It never
// mutates Cloud.ru. The caller is expected to Save() the returned plan.
func Resolve(ctx context.Context, cloud provision.CloudAPI, projectID string, p Params) (*Plan, error) {
	if projectID == "" {
		return nil, fmt.Errorf("project_id is required")
	}
	if err := provision.CheckBootDiskGB(p.DiskGB); err != nil {
		return nil, err
	}
	if p.CallerSSHKey {
		validKey, err := ParseOwnerPublicKey(p.SSHKey)
		if err != nil {
			return nil, err
		}
		p.SSHKey = validKey
	}
	var warnings []string
	// The SSH public key to inject (if any) is decided by the caller (the MCP
	// handler defaults it to the agent's deploy key). p.SSHKey == "" means no
	// key — fall back to a generated password.

	// --- Zone ---
	// The caller fills p.Zone from the call or the configured region; with
	// neither the plan says which zone it took (release audit, A-002).
	if p.Zone == "" {
		warnings = append(warnings, "no zone given and no region configured: planning in ru.AZ-2 (pass zone, or set region in the profile or .evo.yaml)")
	}
	zoneInput := firstNonEmpty(p.Zone, "ru.AZ-2")
	zone := provision.AvailabilityZone{ID: zoneInput, Name: zoneInput}
	// The zone by its UUID or its name in any case: the rule of deploy and
	// provision (provision.ResolveZone; Cursor review of 1.2.2, CUR122-3).
	zones, zErr := cloud.ListAvailabilityZones(ctx)
	if zErr == nil {
		if z, err := provision.ResolveZone(zones, zoneInput); err == nil {
			zone = *z
		}
	}
	if !uuidRe.MatchString(zone.ID) {
		return nil, fmt.Errorf("could not resolve availability zone %q to a UUID", zoneInput)
	}
	if err := provision.ClosedZoneError(zones, zone.ID); err != nil {
		return nil, err
	}

	// --- Flavor ---
	flavors, err := cloud.ListFlavors(ctx)
	if err != nil {
		return nil, fmt.Errorf(i18n.T("list flavors: %w", "список flavor: %w"), err)
	}
	// The flavor of the zone (D67; Fable, FB160-17): a flavor the call
	// names out of the zone is refused before the plan is written, the
	// automatic pick is among the zone's.
	flavor, fwarn, err := selectFlavor(provision.FlavorsInZone(flavors, zone.ID, zone.Name), p)
	if err != nil {
		if f := flavorNamed(flavors, p.Flavor); f != nil {
			flavor, err = *f, nil
		} else {
			return nil, err
		}
	}
	if err := provision.FlavorOutOfZone(&flavor, zone.ID, zone.Name); err != nil {
		return nil, err
	}
	warnings = append(warnings, fwarn...)

	// --- Image ---
	image, err := selectImage(ctx, cloud, projectID, p.Image)
	if err != nil {
		return nil, err
	}
	// Docker publishes no packages for the domestic distributions: a
	// compose deploy gets no plan, so deploy_apply does not bill a VM Docker
	// cannot go on (as for a missing metadata field).
	if p.ComposeFile != "" {
		if family := images.NoDockerFamily(image.Name, image.DisplayName, image.OS); family != "" {
			return nil, images.NoDockerError(clierrors.CodeUsage, image.Name, family)
		}
	}

	// --- Disk type ---
	minDisk := 0
	if d, e := cloud.GetImage(ctx, image.ID); e == nil {
		minDisk = d.MinDisk
	}
	diskGB, diskNote := provision.BootDiskGB(p.DiskGB, minDisk)
	if diskNote != "" {
		warnings = append(warnings, diskNote)
	}
	diskName, diskID := provision.DefaultDiskType, ""
	if dts, e := cloud.ListDiskTypes(ctx, projectID); e == nil && len(dts) > 0 {
		picked := provision.PickDiskType(dts, p.DiskType)
		diskName, diskID = picked.Name, picked.ID
	} else if p.DiskType != "" {
		diskName = p.DiskType
	}

	// --- Subnet (zone-matched) ---
	subnets, err := cloud.ListSubnets(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf(i18n.T("list subnets: %w", "список подсетей: %w"), err)
	}
	subnet := pickSubnet(subnets, zone.ID, zone.Name)
	if subnet == nil {
		return nil, fmt.Errorf("no subnet found for project/zone %s — create a network+subnet in the Cloud.ru console first", zone.Name)
	}
	subnetID := subnet.ID
	if subnet.NoDNS() {
		warnings = append(warnings, provision.SubnetNoDNSWarning(subnet.Name))
	}

	// --- Security group (the default group of the zone, then the first by name) ---
	// None in the zone or an unreadable list: no plan, as deploy and
	// provision — a VM without a group is billed and unreachable by SSH.
	sgs, err := cloud.ListSecurityGroups(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf(i18n.T("list security groups: %w", "список групп безопасности: %w"), err)
	}
	i := provision.PickSecurityGroup(sgs, zone.ID, zone.Name)
	if i < 0 {
		return nil, clierrors.New(clierrors.CodeConfigInvalid,
			fmt.Sprintf("no security group for zone %s in the project", zone.Name),
			"Create a security group whose name contains the zone name (e.g. 'web_"+zone.Name+"') in the Cloud.ru console, or plan in another zone.")
	}
	sgID := sgs[i].ID
	// The rules a new VM needs (ingress TCP 22, system egress): a warning
	// in the plan, before anything is billed.
	if rules, re := provision.GroupRules(ctx, cloud, sgs[i]); re == nil {
		warnings = append(warnings, provision.CheckVMGroupRules(rules, subnet.DefaultGateway).Warnings(sgs[i].Name)...)
	}
	// A port besides the web's open to anyone (P5, G2-2): the plan names
	// the group and the source, and warns of it.
	if w := sgrules.WideOpen(p.Ports, nil, p.Cidr); w != "" {
		warnings = append(warnings, w)
	}

	// --- Floating IP: evo's own, created at apply. A free FIP of the user
	// is not taken over — destroy releases the deployment's FIP (QA r3 R9).
	wantFIP := p.ExternalIP
	attachFIPID := ""

	name := p.Name
	if name == "" {
		base := firstNonEmpty(p.Product, "vm")
		name = sanitizeName(base) + "-" + clock.Now().Format("20060102-1504")
	}
	// A name the compute API rejects: no plan (release QA, B-lifecycle).
	if err := provision.ValidName(i18n.T("VM", "ВМ"), name); err != nil {
		return nil, err
	}

	// --- Access: image metadata fields + SSH model ---
	access, sErr, refuse := resolveAccess(ctx, cloud, image.ID, name, p)
	if refuse != nil {
		// A value the image does not take, or a mandatory field nobody
		// filled: no plan, so deploy_apply cannot create the VM.
		return nil, refuse
	}
	if sErr != nil {
		warnings = append(warnings, "could not read image metadata template: "+sErr.Error())
	}

	vm := VMSpec{
		Name:   name,
		Flavor: SpecOf(&flavor),
		Image:  RefSpec{ID: image.ID, Name: image.Name},
		Zone:   RefSpec{ID: zone.ID, Name: zone.Name},
		Disk:   DiskSpec{SizeGB: diskGB, Type: diskName, TypeID: diskID},
	}

	now := time.Now()
	plan := &Plan{
		PlanID:    newPlanID(),
		CreatedAt: now,
		ExpiresAt: now.Add(planTTL),
		Product:   p.Product,
		Mode:      firstNonEmpty(p.Mode, "auto"),
		ProjectID: projectID,
		VM:        vm,
		Network: NetworkSpec{
			SubnetID:          subnetID,
			SubnetName:        subnet.Name,
			SecurityGroupID:   sgID,
			SecurityGroupName: sgs[i].Name,
			FloatingIP:        wantFIP,
			AttachFIPID:       attachFIPID,
		},
		Ports:              p.Ports,
		PortsSource:        sgrules.Source(p.Cidr),
		SSH:                SSHSpec{Login: access.login, KeyName: access.keyName},
		Cost:               PriceVM(ctx, cloud, PriceInput{ProjectID: projectID, VM: vm, PublicIP: wantFIP, Marketplace: image.Type == provision.ImageTypeMarketplace}),
		Warnings:           warnings,
		ComposeRequired:    p.ComposeFile != "",
		ComposeFile:        p.ComposeFile,
		MetaFields:         access.fields,
		MetaStatic:         access.static,
		PublicKey:          p.SSHKey,
		CallerSSHKey:       p.CallerSSHKey,
		SSHKeyFingerprint:  access.keyFingerprint,
		SSHKeyFields:       access.keyFields,
		MetaSchemaVerified: access.schemaVerified,
		CallerMetaKey:      access.callerMetaKey,
		CallerMetaPassword: access.callerMetaPassword,
		SensitiveFields:    access.sensitiveFields,
		SourceParams:       p,
	}
	return plan, nil
}

// EstimateVM is the rate-card estimate for a resolved VM: the price of
// deploy_plan and of the CLI previews (PriceVM) when the price-calculation
// API gives none, so they never disagree about the price. publicIP adds the
// floating IP created with the VM, as the API's price has it.
func EstimateVM(vm VMSpec, publicIP bool) pricing.Estimate {
	e := pricing.EstimateFor(vm.Flavor.Name, vm.Flavor.Share, vm.Flavor.VCPUs, vm.Flavor.RAMGB, vm.Disk.SizeGB, vm.Disk.Type)
	if publicIP {
		e = e.WithFloatingIP()
	}
	return e
}

// selectFlavor validates an explicit flavor by name, or auto-sizes from CPU/RAM,
// or falls back to a sane default. Free-tier flavors are skipped for auto-size.
// flavorNamed is the flavor of the catalogue named name, nil for none or
// for no name.
func flavorNamed(flavors []*provision.Flavor, name string) *provision.Flavor {
	for _, f := range flavors {
		if name != "" && f.Name == name {
			return f
		}
	}
	return nil
}

func selectFlavor(flavors []*provision.Flavor, p Params) (provision.Flavor, []string, error) {
	var warnings []string
	byName := func(name string) *provision.Flavor {
		for _, f := range flavors {
			if f.Name == name {
				return f
			}
		}
		return nil
	}

	if p.Flavor != "" {
		if f := byName(p.Flavor); f != nil {
			return *f, warnings, nil
		}
		return provision.Flavor{}, warnings, fmt.Errorf(i18n.T("flavor %q not found (use the list_flavors tool to see options)", "конфигурация %q не найдена (варианты — в выводе инструмента list_flavors)"), p.Flavor)
	}

	// Auto-size from requirements.
	if p.CPU > 0 || p.RAMGB > 0 {
		var cands []*provision.Flavor
		for _, f := range flavors {
			if f.FreeTier || strings.Contains(strings.ToLower(f.Name), "free") {
				continue
			}
			if f.VCPUs >= p.CPU && f.RAMGB >= p.RAMGB {
				cands = append(cands, f)
			}
		}
		if len(cands) > 0 {
			return *slices.MinFunc(cands, provision.CompareFlavorSize), warnings, nil
		}
		warnings = append(warnings, fmt.Sprintf("no flavor satisfies %d vCPU / %d GB — falling back to default", p.CPU, p.RAMGB))
	}

	if f := byName("lowcost10-2-4"); f != nil {
		return *f, warnings, nil
	}
	// Last resort: smallest non-free flavor.
	var fallback *provision.Flavor
	for _, f := range flavors {
		if !f.FreeTier && (fallback == nil || provision.CompareFlavorSize(f, fallback) < 0) {
			fallback = f
		}
	}
	if fallback != nil {
		return *fallback, warnings, nil
	}
	return provision.Flavor{}, warnings, errors.New(i18n.T("no usable flavor available", "нет подходящей конфигурации ВМ"))
}

// selectImage resolves an image by name or UUID (or default Ubuntu 24.04 non-GPU).
//
// An explicit choice is looked up in TWO places. A bare /api/v1/images call
// returns only the shared catalogue: images built inside the project — exactly
// the ones image_create produces — are invisible there (see the comment on
// CloudRuAdapter.ListImages). Without the second lookup the engine cannot
// deploy what it has itself just built, and it says "not found" about an image
// that list_images plainly shows.
//
// The default branch deliberately stays on the shared catalogue: it guesses a
// base OS, and a project's own product images have no business being guessed.
func selectImage(ctx context.Context, cloud provision.CloudAPI, projectID, want string) (provision.Image, error) {
	img, own, err := pickImage(ctx, cloud, projectID, want)
	if err != nil {
		return img, err
	}
	// A shared image the project cannot use: the create call would answer
	// 422 wrong_image after the plan is approved — refuse the plan.
	// If reading the project-scoped catalogue fails, fail closed instead of
	// assuming the image is available to the project.
	if !own {
		missing, err := (images.Catalog{Cloud: cloud, ProjectID: projectID}).MissingFromProject(ctx, img.ID, img.Name)
		if err != nil {
			return provision.Image{}, err
		}
		if missing {
			label := img.Name
			if label == "" {
				label = img.ID
			}
			return provision.Image{}, images.NotInProjectError(label)
		}
	}
	return img, nil
}

func invalidImageListError() error {
	return clierrors.New(clierrors.CodeAPIError,
		i18n.T("incomplete or invalid list response for /api/v1/images", "неполный или некорректный список /api/v1/images"),
		i18n.T("Retry reading the catalogue.", "Повторите чтение каталога."))
}

// pickImage is the image of the plan: by exact name or UUID in the shared
// catalogue, then among the project's own (the bool is true for those); by
// default Ubuntu 24.04.
func pickImage(ctx context.Context, cloud provision.CloudAPI, projectID, want string) (provision.Image, bool, error) {
	list, err := cloud.ListImages(provision.WithImageSelection(ctx))
	if err != nil {
		return provision.Image{}, false, fmt.Errorf(i18n.T("list images: %w", "список образов: %w"), err)
	}
	if want != "" {
		for _, img := range list {
			if img == nil || strings.TrimSpace(img.ID) == "" {
				return provision.Image{}, false, invalidImageListError()
			}
		}
		for _, img := range list {
			if img.Name == want || img.ID == want {
				return *img, false, nil
			}
		}
		own, err := provision.ProjectImagesForSelection(ctx, cloud, projectID)
		if err != nil && !images.MaskedImageList(err) {
			return provision.Image{}, false, err
		}
		if err == nil {
			// deployplan matches project rows strictly by Name or ID (never
			// DisplayName), so every row in the project list must carry a
			// non-blank Name before a lookup can trust the list.
			for _, img := range own {
				if img == nil || strings.TrimSpace(img.Name) == "" {
					return provision.Image{}, false, invalidImageListError()
				}
			}
			for _, img := range own {
				if img.Name == want || img.ID == want {
					return *img, true, nil
				}
			}
		}
		// The project catalogue can be hidden on its first page. Use the same
		// answer as a completed search, without its URL, body or error chain.
		return provision.Image{}, false, clierrors.New(clierrors.CodeNotFound,
			i18n.T("Image not found.", "Образ не найден."),
			i18n.T("Check the image name or ID in the list of available images.", "Проверьте имя или ID в списке доступных образов."))
	}
	// Default: prefer ubuntu 24.04 non-gpu.
	for _, img := range list {
		n := strings.ToLower(img.Name)
		if strings.Contains(n, "ubuntu") && strings.Contains(n, "24.04") && !strings.Contains(n, "gpu") {
			return *img, false, nil
		}
	}
	if len(list) > 0 {
		return *list[0], false, nil
	}
	return provision.Image{}, false, fmt.Errorf("no images available")
}

// ParseOwnerPublicKey validates a caller-supplied OpenSSH public key without
// echoing its raw text on failure.
func ParseOwnerPublicKey(raw string) (string, error) {
	key := strings.TrimSpace(raw)
	pub, _, options, _, err := ssh.ParseAuthorizedKey([]byte(key))
	_, cert := pub.(*ssh.Certificate)
	if err != nil || len(options) != 0 || cert || strings.ContainsAny(key, "\r\n\x00") {
		if images.IsUnsupportedDSAKey(key, false) {
			return "", clierrors.New(clierrors.CodeConfigInvalid,
				i18n.T("ssh_key uses unsupported SSH key algorithm ssh-dss (DSA)", "аргумент ssh_key использует неподдерживаемый алгоритм SSH-ключа ssh-dss (DSA)"),
				i18n.T("DSA (ssh-dss) keys are no longer supported. Generate an Ed25519 key (ssh-keygen -t ed25519) or pass an RSA/ECDSA OpenSSH .pub key in ssh_key or image_metadata.",
					"Ключи DSA (ssh-dss) больше не поддерживаются. Создайте ключ Ed25519 (ssh-keygen -t ed25519) или передайте в ssh_key или image_metadata публичный ключ RSA или ECDSA из файла .pub."))
		}
		return "", clierrors.New(clierrors.CodeConfigInvalid,
			i18n.T("ssh_key requires a valid public SSH key", "аргументу ssh_key нужен корректный публичный SSH-ключ"),
			i18n.T("Pass one OpenSSH .pub key without authorized_keys options in ssh_key or image_metadata (Ed25519, RSA, or ECDSA; DSA/ssh-dss is not supported).",
				"Передайте в ssh_key или image_metadata один публичный ключ OpenSSH из файла .pub без опций authorized_keys (Ed25519, RSA или ECDSA; DSA/ssh-dss не поддерживается)."))
	}
	return key, nil
}

// KeyFingerprint returns the SHA256 fingerprint of an OpenSSH public key, or "".
func KeyFingerprint(publicKey string) string {
	pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(strings.TrimSpace(publicKey)))
	if err != nil {
		return ""
	}
	return ssh.FingerprintSHA256(pub)
}

type accessResolution struct {
	fields             []string
	static             map[string]string
	login              string
	keyName            string
	keyFields          []string
	keyFingerprint     string
	schemaVerified     bool
	callerMetaKey      bool
	callerMetaPassword bool
	sensitiveFields    []string
}

func isKeyMetadataField(f provision.ImageMetadataField) bool {
	if f.FieldType == images.TypePublicKey {
		return true
	}
	if f.FieldType != "" && f.FieldType != images.TypeText {
		return false
	}
	switch f.Name {
	case "ssh_key", "public_key", "ssh_public_key":
		return true
	}
	return false
}

// validateUnverifiedMetaKeys checks explicit image_metadata values when the
// image schema could not be read: well-known key fields and any key-like value
// (including legacy ssh-dss/DSA in non-standard field names) must be valid,
// supported OpenSSH public keys without echoing raw key text on failure.
func validateUnverifiedMetaKeys(meta map[string]string) error {
	if len(meta) == 0 {
		return nil
	}
	keys := make([]string, 0, len(meta))
	for k := range meta {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		v := meta[k]
		if v == "" {
			continue
		}
		isWellKnownKey := k == "public_key" || k == "ssh_key" || k == "ssh_public_key"
		if !isWellKnownKey && !images.ContainsUnsupportedDSAKey(v, true) && !images.LooksLikeSSHPublicKey(v) {
			continue
		}
		if images.ContainsUnsupportedDSAKey(v, true) {
			return images.ErrUnsupportedDSAMetadataField(k)
		}
		if _, err := ParseOwnerPublicKey(v); err != nil {
			return clierrors.New(clierrors.CodeConfigInvalid,
				i18n.Tf("image metadata field %q requires a public SSH key", "полю метаданных образа %q нужен публичный SSH-ключ", k),
				i18n.Tf("Set image_metadata.%[1]s (evo vm create: --meta %[1]s=…) to one OpenSSH .pub key without authorized_keys options (Ed25519, RSA, or ECDSA; DSA/ssh-dss is not supported).",
					"Передайте в image_metadata.%[1]s (evo vm create: --meta %[1]s=…) один публичный ключ OpenSSH из файла .pub без опций authorized_keys (Ed25519, RSA или ECDSA; DSA/ssh-dss не поддерживается).", k))
		}
	}
	return nil
}

// resolveAccess fills the image's metadata by its declared fields
// (internal/images, the same rules as the CLI deploy and MCP provision) and
// returns the resolved access fields, provenance and any read/refusal error.
func resolveAccess(ctx context.Context, cloud provision.CloudAPI, imageID, hostname string, p Params) (res accessResolution, readErr, refuse error) {
	res.login = firstNonEmpty(p.Login, "user1")
	withKey := p.SSHKey != "" || p.KeyLater

	detail, err := cloud.GetImage(ctx, imageID)
	if err != nil {
		// Fallback for Ubuntu-style images if the template can't be read.
		// MetaSchemaVerified remains false so HTTP refuses unverified key delivery.
		if keyErr := validateUnverifiedMetaKeys(p.Meta); keyErr != nil {
			return res, nil, keyErr
		}
		fields := []string{"name", "hostname", "linux_password"}
		key := "generated-password"
		if withKey {
			fields = append(fields, "public_key")
			key = "user-key"
		}
		static := map[string]string{}
		for k, v := range p.Meta {
			static[k] = v
		}
		res.fields, res.static, res.keyName = fields, static, key
		return res, err, nil
	}

	static, filled, err := images.FillMetadata(detail.MetadataFields, images.Inputs{
		PublicKey:        p.SSHKey, // empty: no key field is sent (an empty public_key triggers a 500)
		Hostname:         hostname,
		KeyLater:         p.KeyLater,
		ValidateOwnerKey: true,
		Login:            res.login,
		Values:           p.Meta,
	})
	if err != nil {
		return res, nil, err
	}
	if len(filled.Missing) > 0 {
		return res, nil, images.MissingError(clierrors.CodeUsage, filled.Missing,
			`image_metadata {"%s": "<value>"} in deploy_plan`)
	}

	res.fields = filled.PasswordFields
	res.static = static
	res.schemaVerified = true
	res.callerMetaKey = filled.CallerKey
	res.callerMetaPassword = filled.CallerPassword
	res.sensitiveFields = filled.Sensitive
	if filled.CallerKey {
		for _, f := range detail.MetadataFields {
			if isKeyMetadataField(f) {
				if val, ok := static[f.Name]; ok && val != "" {
					res.keyFields = append(res.keyFields, f.Name)
					if res.keyFingerprint == "" {
						res.keyFingerprint = KeyFingerprint(val)
					}
				}
			}
		}
	} else if filled.KeyUsed {
		res.keyFields = append([]string(nil), filled.KeyFields...)
		if p.CallerSSHKey {
			res.keyFingerprint = KeyFingerprint(p.SSHKey)
		}
	}

	res.keyName = "generated-password"
	switch {
	case filled.CallerKey || (p.CallerSSHKey && filled.KeyUsed):
		res.keyName = "user-key"
	case filled.KeyUsed || (withKey && len(filled.KeyFields) > 0):
		res.keyName = "ssh-key (deploy)"
	case len(filled.PasswordFields) == 0:
		res.keyName = "image-default"
	}
	return res, nil, nil
}

// pickSubnet is the subnet deploy takes (provision.PickSubnet: the zone's
// main subnet, then a routed one, then the API order); nil when none fits.
func pickSubnet(subnets []*provision.Subnet, zoneID, zoneName string) *provision.Subnet {
	if i := provision.PickSubnet(subnets, zoneID, zoneName); i >= 0 {
		return subnets[i]
	}
	return nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func sanitizeName(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '-' || r == '_' || r == ' ':
			b.WriteRune('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		out = "vm"
	}
	if len(out) > 32 {
		out = out[:32]
	}
	return out
}

// SpecOf is the FlavorSpec of a flavor of the catalogue: one place for
// every preview and plan that names it.
func SpecOf(f *provision.Flavor) FlavorSpec {
	s := FlavorSpec{ID: f.ID, Name: f.Name, VCPUs: f.VCPUs, RAMGB: f.RAMGB, FreeTier: f.FreeTier, Share: f.Share, Spot: f.Spot()}
	if f.GPU != nil {
		s.GPU = *f.GPU
	}
	return s
}
