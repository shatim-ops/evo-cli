// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	stderrors "errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/confirm"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/images"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

// InitOptions holds parameters for the init command.
type InitOptions struct {
	Path           string // config file to create
	NonInteractive bool   // pick the first zone and the preferred image without asking
	// Image is the boot image the person named (a name, a display name or
	// a UUID); "" — chosen from the Ubuntu and Debian images.
	Image string
	// DryRun: show the file with the zone and the image chosen, and stop
	// before the write (audit Fable 1.8, FB180-6).
	DryRun bool
}

// Init writes a project config with an availability zone and a boot image
// taken from the Cloud.ru API, not from a list baked into the binary: zone
// and image UUIDs differ between tenants and change over time. Without a
// terminal (or with NonInteractive) it takes the first zone of initZones
// (one with a subnet of the project, the default zone first) and the newest plain
// Ubuntu (else Debian) image and prints what it chose.
func (e *Engine) Init(ctx context.Context, opts InitOptions) error {
	// Lstat: a link in place of the file — dangling too — is a file that
	// is there, not a way to write its target (R-67).
	if _, err := os.Lstat(opts.Path); err == nil {
		if e.Printer.IsJSON() {
			return e.Printer.JSON(map[string]any{"status": "exists", "path": opts.Path})
		}
		e.Printer.Warning(opts.Path + i18n.T(" already exists. Skipping.", " уже существует, файл не изменён."))
		return nil
	}
	// deploy reads this compose file; without it the first deploy fails
	// after the setup is done, so say it now. A warning: the file may come
	// later.
	composeFile, err := e.Config.ResolveComposeFile()
	if err != nil {
		return err
	}
	if _, err := os.Stat(composeFile); os.IsNotExist(err) {
		e.Printer.Warning(i18n.Tf("%s not found: 'evo deploy' needs it (another file: compose_file in %s or 'evo deploy -f')",
			"%s не найден: он нужен 'evo deploy' (другой файл — compose_file в %s или 'evo deploy -f')", PreviewText(composeFile), opts.Path))
	}

	tok, err := e.Auth.Token(ctx)
	if err != nil {
		return err
	}
	e.Cloud.SetToken(tok.Value)

	zones, err := e.Cloud.ListAvailabilityZones(ctx)
	if err != nil {
		return clerrors.Prefix(i18n.T("list zones: ", "список зон: "), err)
	}
	if len(zones) == 0 {
		return clerrors.New(clerrors.CodeAPIError, i18n.T("the API returned no availability zones", "API не вернул ни одной зоны доступности"),
			i18n.T("Check the project in the Cloud.ru console.", "Проверьте проект в консоли Cloud.ru."))
	}
	var image *provision.Image
	imageLine := ""
	if opts.Image != "" {
		image, imageLine, err = e.initImage(ctx, opts.Image)
		if err != nil {
			return err
		}
	}
	var candidates []*provision.Image
	if image == nil {
		list, err := e.Cloud.ListImages(ctx)
		if err != nil {
			return clerrors.Prefix(i18n.T("list images: ", "список образов: "), err)
		}
		candidates = deployableImages(list)
		if len(candidates) == 0 {
			return clerrors.New(clerrors.CodeConfigInvalid,
				i18n.T("no Ubuntu or Debian image found in the image catalog", "в каталоге образов нет Ubuntu или Debian"),
				i18n.Tf("Pick an image with 'evo image list' and pass it: evo init --image <name>, or set image in %s by hand.",
					"Выберите образ ('evo image list') и передайте его: evo init --image <имя> — или впишите image в %s вручную.", opts.Path))
		}
	}

	interactive := !opts.NonInteractive && confirm.StdinIsTTY()

	zones = e.ZoneChoices(ctx, zones)
	zoneNames := make([]string, len(zones))
	for i, z := range zones {
		zoneNames[i] = z.Name
	}
	zi, err := e.choose(ctx, interactive, i18n.T("Availability zone", "Зона доступности"), zoneNames)
	if err != nil {
		return err
	}
	zone := zones[zi]

	if image == nil {
		imageNames := make([]string, len(candidates))
		for i, img := range candidates {
			imageNames[i] = img.Name
		}
		ii, err := e.choose(ctx, interactive, i18n.T("Boot image", "Загрузочный образ"), imageNames)
		if err != nil {
			return err
		}
		image = candidates[ii]
		imageLine = "image_id: " + yamlComment(image.ID) + "  # " + yamlComment(image.Name)
	}

	e.Printer.StepDone(i18n.Tf("Zone: %s (%s)", "Зона: %s (%s)", zone.Name, strconv.Quote(zone.ID)))
	e.Printer.StepDone(i18n.Tf("Image: %s (%s)", "Образ: %s (%s)", image.Name, strconv.Quote(image.ID)))

	projectLine := i18n.T("# project_id: <your-project-uuid>", "# project_id: <UUID вашего проекта>")
	if e.Config.ProjectID != "" {
		projectLine = "project_id: " + e.Config.ProjectID
	}
	// The name deploy takes without project_name (the directory's), so
	// the VM is the same with the line as without it; written, it is in
	// sight (agent run C2, Ц-6).
	content := fmt.Sprintf(i18n.T(initTemplateEN, initTemplateRU), yamlScalar(initProjectName(opts.Path)),
		yamlComment(zone.ID), yamlComment(zone.Name), imageLine, yamlPath(composeFile), projectLine)

	if opts.DryRun {
		project := i18n.T("not set", "не задан")
		if e.Config.ProjectID != "" {
			project = e.Config.ProjectID
		}
		_, err := confirm.Ask(ctx, confirm.Preview{Action: "init",
			Summary: i18n.Tf("create %s", "создать %s", opts.Path),
			Lines: []string{
				i18n.Tf("zone: %s (%s)", "зона: %s (%s)", PreviewText(zone.Name), strconv.Quote(zone.ID)),
				i18n.Tf("image: %s (%s)", "образ: %s (%s)", PreviewText(image.Name), strconv.Quote(image.ID)),
				i18n.Tf("project: %s", "проект: %s", PreviewText(project)),
			}}, e.confirmOptions(false, true, true))
		return err
	}
	if err := config.WriteFileAtomic(opts.Path, []byte(content), 0o644); err != nil {
		return fmt.Errorf(i18n.T("failed to create config: %w", "не удалось создать файл настроек: %w"), err)
	}

	// --json: what was written, one object (Ц-9 of the agent's audit of
	// rc.1: init succeeded with an empty stdout).
	if e.Printer.IsJSON() {
		out := map[string]any{"status": "created", "path": opts.Path,
			"zone": map[string]string{"id": zone.ID, "name": zone.Name}, "image": map[string]string{"id": image.ID, "name": image.Name}}
		if e.Config.ProjectID != "" {
			out["project_id"] = e.Config.ProjectID
		}
		return e.Printer.JSON(out)
	}
	e.Printer.Success(i18n.T("Created ", "Создан ") + opts.Path)
	if e.Config.ProjectID == "" {
		e.Printer.Hint(i18n.Tf("Set project_id in %s, then run 'evo deploy'.", "Впишите project_id в %s и выполните 'evo deploy'.", opts.Path))
	} else {
		e.Printer.Hint(i18n.T("Run 'evo deploy'.", "Дальше: 'evo deploy'."))
	}
	return nil
}

// defaultZone reports the zone the zone list marks default, while it takes
// new resources: a closed zone is no default for a new VM (ru.AZ-1 on
// 29.10, OPS-19).
func defaultZone(z *provision.AvailabilityZone) bool { return z.Default && !z.Closed() }

// ZoneUse is what a new resource is, for the zone it takes by default.
type ZoneUse int

const (
	// ZoneVM: a VM, and what evo init and evo configure offer.
	ZoneVM ZoneUse = iota
	// ZoneDBaaS: a cluster of PostgreSQL, Kafka or Redis.
	ZoneDBaaS
)

// declaredZones are the zones a use takes first in place of the zone
// list's default, declared beside the rule so the default zone has one
// place (release plan 1.9, «Зона по умолчанию у Kafka и Redis…»; «Риск»,
// conclusion 254). The DBaaS creates keep ru.AZ-2, the zone they took
// before the rule had one place: where a paid cluster goes by default is
// the owner's to change (#2008).
var declaredZones = map[ZoneUse]string{ZoneDBaaS: "ru.AZ-2"}

// DefaultZoneFirst orders zones for a new resource of use, the default
// first, keeping the order of the rest; the input is not changed. The
// default is the zone use declares (declaredZones), when the list has it;
// else the zone the zone list marks default (defaultZone) — the idea of
// «the default zone» of evo vm zones (agent run C2, Ц-7); a list with
// neither stays in the API's order.
func DefaultZoneFirst(zones []*provision.AvailabilityZone, use ZoneUse) []*provision.AvailabilityZone {
	out := append([]*provision.AvailabilityZone(nil), zones...)
	if name, ok := declaredZones[use]; ok {
		for i, z := range out {
			if z.Name == name {
				return append(append([]*provision.AvailabilityZone{z}, out[:i]...), out[i+1:]...)
			}
		}
		return out
	}
	sort.SliceStable(out, func(i, j int) bool { return defaultZone(out[i]) && !defaultZone(out[j]) })
	return out
}

// DefaultZone is the default zone for a new resource of use: the first of
// DefaultZoneFirst when it is declared for use or marked default by the
// zone list, and takes new resources; nil when the list names none — a
// refusal then names no zone rather than the first of the API's order.
func DefaultZone(zones []*provision.AvailabilityZone, use ZoneUse) *provision.AvailabilityZone {
	ordered := DefaultZoneFirst(zones, use)
	if len(ordered) == 0 || ordered[0].Closed() {
		return nil
	}
	z := ordered[0]
	if name, ok := declaredZones[use]; ok {
		if z.Name == name {
			return z
		}
		return nil
	}
	if defaultZone(z) {
		return z
	}
	return nil
}

// ZoneChoices are the zones offered for new VMs, best first — by evo init
// and by evo configure, which ask for the zone the same way: the zones that
// take new resources (a closed one is named in a warning), then in the
// order of initZones (the platform's default zone, then the zones with a
// subnet of the project).
func (e *Engine) ZoneChoices(ctx context.Context, zones []*provision.AvailabilityZone) []*provision.AvailabilityZone {
	if open := provision.OpenZones(zones); len(open) < len(zones) {
		for _, z := range zones {
			if z.Closed() {
				e.Printer.Warning(i18n.Tf("zone %s is closed for new resources (enabled=false in the zone list) and is not offered",
					"зона %s закрыта для новых ресурсов (в списке зон enabled=false) и не предлагается", z.Name))
			}
		}
		zones = open
	}
	return e.initZones(ctx, zones)
}

// initZones orders the zones for init: first a zone where the project has
// a subnet — deploy cannot plug a VM in elsewhere, and a new project has
// one only in ru.AZ-1 (docs, «Подсети»: Default_ru.AZ-1 is created
// automatically). Among them the zone the zone list marks default (the one
// evo vm zones names, while it takes new resources: ZoneChoices drops a
// closed one), else the zone of the project's main subnet, else the first;
// then the other zones. One idea of «the default zone» with the platform,
// and no preference from one day's runs (agent run C2, Ц-7). It says why
// when the default zone is not first, and warns when no zone has a subnet.
// Without a project or the subnet list the default zone goes first.
func (e *Engine) initZones(ctx context.Context, zones []*provision.AvailabilityZone) []*provision.AvailabilityZone {
	marked := defaultZone
	zones = DefaultZoneFirst(zones, ZoneVM)
	if e.Config.ProjectID == "" {
		return zones
	}
	subnets, err := e.Cloud.ListSubnets(ctx, e.Config.ProjectID)
	if err != nil {
		return zones
	}
	rank := func(z *provision.AvailabilityZone) int {
		has, main := false, false
		for _, s := range subnets {
			if provision.SubnetInZone(s, z.ID, z.Name) {
				has, main = true, main || s.Default
			}
		}
		switch {
		case has && marked(z):
			return 0
		case has && main:
			return 1
		case has:
			return 2
		}
		return 3
	}
	sort.SliceStable(zones, func(i, j int) bool { return rank(zones[i]) < rank(zones[j]) })
	switch {
	case len(zones) == 0:
	case rank(zones[0]) == 3:
		e.Printer.Warning(i18n.T("the project has no subnet in any zone: a new VM cannot be plugged in. Create a subnet (evo vpc subnet-create), then choose the zone again",
			"в проекте нет подсети ни в одной зоне: новую ВМ не подключить к сети. Создайте подсеть (evo vpc subnet-create) и выберите зону снова"))
	case !marked(zones[0]):
		for _, z := range zones {
			if marked(z) {
				e.Printer.Hint(i18n.Tf("%s (the default zone of the zone list) is not offered first: the project has no subnet there; %s has one",
					"%s (зона по умолчанию в списке зон) не предлагается первой: в ней нет подсети проекта; подсеть есть в %s", z.Name, zones[0].Name))
				break
			}
		}
	}
	return zones
}

// initTemplateEN and initTemplateRU are the generated project file.
const initTemplateRU = `# Настройки evo
# Подробнее: https://github.com/shatim-ops/evo-cli

# Имя проекта: ВМ, которую создаёт deploy, называется evo-<project_name>
project_name: %s

# Зона доступности (evo list-zones)
region: %s  # %s

# Загрузочный образ: image — имя из 'evo image list' или UUID, image_id — UUID.
# Docker ставится при первом deploy (Ubuntu, Debian).
%s

# Flavor ВМ: auto подбирает наименьший, которого хватит сервисам compose-файла
flavor: auto

# Размер загрузочного диска, ГБ (если меньше минимума образа, берётся минимум)
disk_size: 10

# Compose-файл для развёртывания
compose_file: %s

# Сколько секунд deploy ждёт, пока новая ВМ станет активной
timeout: 600

# Группа безопасности (имя или UUID), в которой deploy откроет порты compose.
# Без неё берётся группа зоны по умолчанию (SSH-access_<зона>), иначе первая по имени — с предупреждением.
# security_group: <имя группы безопасности>

# UUID проекта Cloud.ru (обязателен; console.cloud.ru или CLOUDRU_PROJECT_ID)
%s
`

const initTemplateEN = `# evo configuration
# See: https://github.com/shatim-ops/evo-cli

# Project name: the VM deploy creates is named evo-<project_name>
project_name: %s

# Availability zone (evo list-zones)
region: %s  # %s

# Boot image: image is a name from 'evo image list' or a UUID, image_id a UUID.
# Docker is installed on first deploy (Ubuntu, Debian).
%s

# VM flavor: auto picks the smallest that fits your compose services
flavor: auto

# Boot disk size in GB (raised to the image minimum if smaller)
disk_size: 10

# Docker Compose file to deploy
compose_file: %s

# Seconds deploy waits for a new VM to become active
timeout: 600

# Security group (name or UUID) deploy opens the compose ports in. Without it:
# the zone's default group (SSH-access_<zone>), else the first by name, with a warning.
# security_group: <security group name>

# Cloud.ru project UUID (required; console.cloud.ru or CLOUDRU_PROJECT_ID)
%s
`

// choose returns the index of the option picked by the user, or 0 when not
// interactive. An empty answer takes the first option.
func (e *Engine) choose(ctx context.Context, interactive bool, what string, options []string) (int, error) {
	if !interactive || len(options) == 1 {
		return 0, nil
	}
	w := e.Printer.ErrWriter()
	fmt.Fprintf(w, "%s:\n", what)
	for i, o := range options {
		fmt.Fprintf(w, "  %d) %s\n", i+1, PreviewText(o))
	}
	fmt.Fprint(w, i18n.T("Choose [1]: ", "Выберите [1]: "))
	answer, err := confirm.ReadLine(ctx)
	if err != nil {
		return 0, err
	}
	if answer == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(answer)
	if err != nil || n < 1 || n > len(options) {
		return 0, clerrors.New(clerrors.CodeUsage,
			i18n.Tf("invalid choice %q for %s", "недопустимый выбор %q: %s", answer, strings.ToLower(what)),
			i18n.Tf("Enter a number from 1 to %d, or re-run with --non-interactive.",
				"Введите число от 1 до %d или повторите с --non-interactive.", len(options)))
	}
	return n - 1, nil
}

// Plain distribution images ("Ubuntu-24.04", "ubuntu-22.04", "debian-12"):
// the Docker install script supports them. Marketplace builds, GPU and
// desktop variants carry suffixes and do not match.
var (
	ubuntuImageRe = regexp.MustCompile(`(?i)^ubuntu[-_ ]?(\d{2})\.(\d{2})$`)
	debianImageRe = regexp.MustCompile(`(?i)^debian[-_ ]?(\d{1,2})$`)
)

// deployableImages returns the images deploy can install Docker on, best
// first: Ubuntu by version descending, then Debian by version descending.
func deployableImages(images []*provision.Image) []*provision.Image {
	type ranked struct {
		img     *provision.Image
		family  int // 0 ubuntu, 1 debian
		version int
	}
	var out []ranked
	for _, img := range images {
		if !img.Usable() {
			continue
		}
		if m := ubuntuImageRe.FindStringSubmatch(img.Name); m != nil {
			major, _ := strconv.Atoi(m[1])
			minor, _ := strconv.Atoi(m[2])
			out = append(out, ranked{img, 0, major*100 + minor})
		} else if m := debianImageRe.FindStringSubmatch(img.Name); m != nil {
			v, _ := strconv.Atoi(m[1])
			out = append(out, ranked{img, 1, v})
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].family != out[j].family {
			return out[i].family < out[j].family
		}
		return out[i].version > out[j].version
	})
	res := make([]*provision.Image, len(out))
	for i, r := range out {
		res[i] = r.img
	}
	return res
}

// initProjectName is the project_name init writes: the name of the
// directory the configuration is in, as deploy takes it without one.
func initProjectName(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	return filepath.Base(filepath.Dir(path))
}

// yamlScalar is s as a YAML scalar on one line, quoted where YAML would
// read it as another type (a name like "001" or "yes") or another
// structure ("a: b"). A line break cannot be in a directory's name a
// person picks; it is a space here, so the value stays one line.
func yamlScalar(s string) string {
	b, err := yaml.Marshal(yamlComment(s))
	if err != nil {
		return strconv.Quote(s)
	}
	return strings.TrimSuffix(string(b), "\n")
}

// A file path must round-trip exactly. Escape control characters instead
// of replacing them with spaces as we do for display names.
func yamlPath(path string) string {
	for _, r := range path {
		if !strconv.IsPrint(r) {
			return strconv.Quote(path)
		}
	}
	return yamlScalar(path)
}

// yamlComment keeps a value from the cloud on its own line of the generated
// config: a zone or image name with a newline would otherwise add keys
// (compose_file, flavor, ...) to the user's project file.
func yamlComment(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, s)
}

// initImage resolves the image given to init (images.Resolve) and makes its
// line of the project file: a name as the catalogue spells it (image:), a
// UUID as given (image_id:). A name that would not resolve back to the same
// image at deploy (a copy with the same name elsewhere in the catalogue) is
// written as its UUID. An image deploy cannot put Docker on, or one the
// project cannot use, is refused here, not at the first deploy.
func (e *Engine) initImage(ctx context.Context, ref string) (*provision.Image, string, error) {
	cat := images.Catalog{Cloud: e.Cloud, ProjectID: e.Config.ProjectID}
	img, err := cat.Resolve(ctx, ref)
	if err != nil {
		return nil, "", err
	}
	if img.NotInProject {
		return nil, "", images.NotInProjectError(firstNonEmpty(img.Name, img.ID))
	}
	if family := images.NoDockerFamily(img.Name, img.DisplayName, img.OS); family != "" {
		return nil, "", images.NoDockerError(clerrors.CodeUsage, firstNonEmpty(img.Name, img.DisplayName, img.ID), family)
	}
	if !img.Usable() && img.Type != provision.ImageTypePrivate {
		e.Printer.Warning(i18n.Tf("image %s is not ready in any zone yet: deploy may fail on it", "образ %s ещё не готов ни в одной зоне: deploy на нём может не пройти", firstNonEmpty(img.Name, img.DisplayName, img.ID)))
	}
	idLine := "image_id: " + yamlComment(img.ID) + "  # " + yamlComment(firstNonEmpty(img.Name, img.DisplayName))
	if images.IsUUID(strings.TrimSpace(ref)) {
		return img, idLine, nil
	}
	if strings.TrimSpace(img.Name) == "" {
		if !images.IsUUID(strings.TrimSpace(img.ID)) {
			return nil, "", clerrors.New(clerrors.CodeAPIError,
				i18n.T("image response has no valid ID", "ответ с данными образа не содержит корректный ID"),
				i18n.T("Retry reading the image.", "Повторите чтение образа."))
		}
		return img, idLine, nil
	}
	verifyByID := func() (*provision.Image, string, error) {
		if !images.IsUUID(strings.TrimSpace(img.ID)) {
			return nil, "", clerrors.New(clerrors.CodeAPIError,
				i18n.T("image response has no valid ID", "ответ с данными образа не содержит корректный ID"),
				i18n.T("Retry reading the image.", "Повторите чтение образа."))
		}
		checked, err := cat.Resolve(ctx, img.ID)
		if err != nil {
			return nil, "", err
		}
		if checked.NotInProject {
			return nil, "", images.NotInProjectError(firstNonEmpty(checked.Name, img.Name, img.ID))
		}
		return checked, idLine, nil
	}
	if back, err := cat.Resolve(ctx, img.Name); err != nil {
		var amb *images.AmbiguousError
		if stderrors.As(err, &amb) {
			cand, ok := amb.Candidate(img.ID)
			if !ok {
				if strings.TrimSpace(img.Name) != img.Name {
					return verifyByID()
				}
				return nil, "", images.NotFoundError(img.ID)
			}
			if cand.NotInProject {
				return nil, "", images.NotInProjectError(firstNonEmpty(img.Name, img.ID))
			}
			return img, idLine, nil
		}
		return nil, "", err
	} else if back.ID == img.ID {
		if back.NotInProject {
			return nil, "", images.NotInProjectError(firstNonEmpty(img.Name, img.ID))
		}
	} else {
		if strings.TrimSpace(img.Name) != img.Name {
			return verifyByID()
		}
		return nil, "", images.NotFoundError(img.ID)
	}
	return img, "image: " + yamlName(img.Name) + "  # " + yamlComment(img.ID), nil
}

// yamlName is an image name as a YAML scalar: quoted when YAML would read
// it otherwise (a colon, a leading symbol, "yes").
func yamlName(s string) string {
	s = yamlComment(s)
	b, err := yaml.Marshal(s)
	if err != nil {
		return strconv.Quote(s)
	}
	return strings.TrimSuffix(string(b), "\n")
}
