// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

// Package config resolves the configuration of evo from, highest
// precedence first: CLI flags > environment > project file
// (./.evo.yaml) > profile ($CONFIG/evo) > defaults.
package config

import (
	stderrors "errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

// Config holds all configuration values for evo.
type Config struct {
	// Profile is the name of the profile the values were read from.
	Profile string `yaml:"-" json:"profile"`
	// ProfileSettingsFound distinguishes an empty section from a missing one.
	ProfileSettingsFound bool `yaml:"-" json:"-"`

	// Auth. Never read from the project file: secrets live in
	// credentials.yaml or the environment only.
	KeyID  string `yaml:"-" json:"key_id"`
	Secret string `yaml:"-" json:"-"`
	// KeyEnv names the variables the key came from when they are not
	// CLOUDRU_KEY_ID / CLOUDRU_SECRET (CLOUDRU_KEY_SECRET, EVOLUTION_*):
	// evo doctor shows them, so it is clear which key went to IAM.
	KeyEnv string `yaml:"-" json:"-"`
	// KeyOrigin is where the key came from: OriginProfile, OriginEnv with
	// KeyEnv in parentheses when it is set, OriginDefault without a key
	// (whoami and doctor name it).
	KeyOrigin string `yaml:"-" json:"-"`
	// KeyExpiresAt is the term (RFC 3339) of a key evo login made, from the
	// profile; "" for any other key (R-26).
	KeyExpiresAt string `yaml:"-" json:"-"`
	// ServiceAccountID is the account of a key evo login made, from the
	// profile; "" for any other key. A deployment record keeps it: a key
	// of the same account sees what the record names (L3, «Риск» 43).
	ServiceAccountID string `yaml:"-" json:"-"`
	// ServiceAccountName is the service account name recorded for a key
	// evo login made, loaded atomically with KeyID and ServiceAccountID
	// from the profile; "" for configure keys, env overrides, or older
	// profiles that did not record an account name or audience.
	ServiceAccountName string `yaml:"-" json:"-"`

	// Deploy
	ProjectID string `yaml:"project_id" json:"project_id"` // required UUID
	// ProjectOrigin is where ProjectID came from (OriginProfile, …): the
	// previews name it, since with a key that sees several projects the
	// project is a setting the user may not have chosen on purpose.
	ProjectOrigin string `yaml:"-" json:"-"`
	Region        string `yaml:"region" json:"region"` // availability_zone_id UUID
	Flavor        string `yaml:"flavor" json:"flavor"`
	ImageID       string `yaml:"image_id" json:"image_id"` // boot image UUID
	// Image is the boot image by catalogue reference: a name, a display
	// name or a UUID, resolved by images.Resolve (image: in .evo.yaml,
	// --image). With ImageID the one from the higher layer wins; both in
	// one layer is an error.
	Image string `yaml:"image" json:"image,omitempty"`
	// ImageMetadata are explicit values of the image's metadata fields
	// (image_metadata: in .evo.yaml): what the image needs and evo cannot
	// fill itself. Project file only.
	ImageMetadata map[string]string `yaml:"image_metadata" json:"-"`
	DiskSize      int               `yaml:"disk_size" json:"disk_size"`
	Timeout       int               `yaml:"timeout" json:"timeout"` // seconds deploy waits for the VM to become active
	// SecurityGroup is the group (name or UUID) deploy puts the VM in and
	// opens the compose ports in; empty — chosen by resolveNetwork.
	SecurityGroup string `yaml:"security_group" json:"security_group,omitempty"`

	// Output
	JSON    bool `yaml:"-" json:"-"` // --json flag only
	Verbose bool `yaml:"-" json:"-"` // --verbose flag only
	NoColor bool `yaml:"-" json:"-"` // --no-color flag only

	// Project
	ComposeFile string `yaml:"compose_file" json:"compose_file"`
	ProjectName string `yaml:"project_name" json:"project_name"`

	// S3 holds the Object Storage credentials (optional profile section).
	S3 S3Config `yaml:"-" json:"-"`

	// Warnings are non-fatal problems found while resolving (deprecated
	// variables, secrets in the project file, loose file permissions).
	// The caller prints them to stderr.
	Warnings []string `yaml:"-" json:"-"`

	personalLogin  string
	composeFileSet bool // an explicit path, even if it equals the default
}

// PersonalLoginBinding identifies the profile and credential pair of a personal
// browser login. An environment override always clears the binding.
func (c Config) PersonalLoginBinding() string { return c.personalLogin }

// S3Config holds Cloud.ru Object Storage settings.
type S3Config struct {
	Endpoint  string `yaml:"endpoint,omitempty"`
	AccessKey string `yaml:"access_key,omitempty"`
	SecretKey string `yaml:"secret_key,omitempty"`
	Region    string `yaml:"region,omitempty"`
}

// Origins of a value, as reported by ResolveWithSources.
const (
	OriginDefault = "default"
	OriginProfile = "profile"
	OriginProject = "project"
	OriginEnv     = "env"
	OriginFlag    = "flag"
)

// Source tracks where a config value came from.
// Secret values are masked.
type Source struct {
	Key    string
	Value  any
	Origin string
}

// DefaultProfile is used when neither --profile nor CLOUDRU_PROFILE is set.
const DefaultProfile = "default"

// Options select the inputs of Resolve.
type Options struct {
	// Profile is the --profile flag value; "" falls back to CLOUDRU_PROFILE,
	// then to DefaultProfile. A profile named explicitly must exist.
	Profile string
	// ProjectFile is the path of ./.evo.yaml; "" or a missing file
	// means no project overrides.
	ProjectFile string
	// Flags maps Config field names to values set via CLI flags.
	Flags map[string]any
	// SkipCredentials resolves local settings without opening
	// credentials.yaml or reading access keys from the environment.
	SkipCredentials bool
	// AllowMissingSettings lets a local inspection report a missing profile
	// and still resolve project, environment and flag overrides. Only used
	// with SkipCredentials. Module target selection remains strict.
	AllowMissingSettings bool
}

// DefaultTimeout is how many seconds deploy, evo vm create and MCP
// provision wait for a new VM to become active, unless CLOUDRU_TIMEOUT or
// timeout says otherwise: one value for every surface. A VM in ru.AZ-1
// stayed "creating" for about 20 minutes; the wait shows its progress, so a
// long one does not look like a hang.
const DefaultTimeout = 25 * 60

const defaultComposeFile = "docker-compose.yml"

// Defaults returns a Config with sensible default values.
func Defaults() Config {
	return Config{
		Flavor:      "auto",
		DiskSize:    10,
		Timeout:     DefaultTimeout,
		ComposeFile: defaultComposeFile,
	}
}

// ResolveComposeFile is called only by deploy and init. Other commands can
// load the same settings even in a directory with several Compose projects.
func (c Config) ResolveComposeFile() (string, error) {
	if c.composeFileSet || (c.ComposeFile != "" && c.ComposeFile != defaultComposeFile) {
		return c.ComposeFile, nil
	}
	var found []string
	for _, path := range []string{defaultComposeFile, "docker-compose.yaml", "compose.yml", "compose.yaml"} {
		// Only absence rules out a candidate. Never silently deploy another
		// file in place of a dangling link or an inaccessible path.
		if _, err := os.Lstat(path); !stderrors.Is(err, os.ErrNotExist) {
			found = append(found, path)
		}
	}
	switch len(found) {
	case 0:
		return defaultComposeFile, nil
	case 1:
		return found[0], nil
	default:
		return "", clerrors.New(clerrors.CodeUsage,
			i18n.Tf("multiple Compose files found: %s", "найдено несколько Compose-файлов: %s", strings.Join(found, ", ")),
			i18n.T("Choose one with 'evo deploy -f', compose_file or CLOUDRU_COMPOSE_FILE.",
				"Укажите файл явно через 'evo deploy -f', compose_file или CLOUDRU_COMPOSE_FILE."))
	}
}

// ResolveWithSources returns the config plus the origin of each value.
func ResolveWithSources(opts Options) (Config, []Source, error) {
	cfg, origins, err := resolve(opts)
	if err != nil {
		return Config{}, nil, err
	}
	// Set empty, the variable reads as unset: the default directory, with
	// the person's profiles, is used — said, with its path (findings
	// ledger 1.8, № 44). A refusal is 1.9, with a decision.
	// With no default directory either (no HOME) there is no path to name:
	// what needs one refuses with NoConfigDir.
	if d, set := os.LookupEnv(EnvConfigDir); set && d == "" && Dir() != "" {
		cfg.Warnings = append(cfg.Warnings, i18n.Tf("%s is set empty: the default configuration directory %s is used",
			"%s задан пустым: используется каталог настроек по умолчанию %s", EnvConfigDir, Dir()))
	}
	return cfg, buildSources(&cfg, origins), nil
}

// ProfileName returns the profile selected by flag, CLOUDRU_PROFILE or the
// default, and whether it was chosen explicitly.
func ProfileName(flag string) (name string, explicit bool) {
	if flag != "" {
		return flag, true
	}
	if env := os.Getenv("CLOUDRU_PROFILE"); env != "" {
		return env, true
	}
	return DefaultProfile, false
}

// envMapping maps env var names to config field names (non-credential).
var envMapping = []struct {
	envVar string
	field  string
}{
	// AI Agents passes the project as EVOLUTION_PROJECT_ID (docs «Переменные
	// MCP-сервера»); CLOUDRU_PROJECT_ID, applied later, wins.
	{"EVOLUTION_PROJECT_ID", "ProjectID"},
	{"CLOUDRU_PROJECT_ID", "ProjectID"},
	{"CLOUDRU_REGION", "Region"},
	{"CLOUDRU_FLAVOR", "Flavor"},
	{"CLOUDRU_IMAGE_ID", "ImageID"},
	{"CLOUDRU_DISK_SIZE", "DiskSize"},
	{"CLOUDRU_TIMEOUT", "Timeout"},
	{"CLOUDRU_COMPOSE_FILE", "ComposeFile"},
	{"CLOUDRU_PROJECT_NAME", "ProjectName"},
	{"CLOUDRU_S3_ENDPOINT", "S3Endpoint"},
	{"CLOUDRU_S3_ACCESS_KEY", "S3AccessKey"},
	{"CLOUDRU_S3_SECRET_KEY", "S3SecretKey"},
	{"CLOUDRU_S3_REGION", "S3Region"},
}

func resolve(opts Options) (Config, map[string]string, error) {
	cfg := Defaults()
	origins := map[string]string{}

	name, explicit := ProfileName(opts.Profile)
	if err := ValidateProfileName(name); err != nil {
		return Config{}, nil, err
	}
	cfg.Profile = name

	// Layer 1: profile from $CONFIG/evo.
	requireProfile := explicit && !(opts.SkipCredentials && opts.AllowMissingSettings)
	if err := applyProfile(&cfg, name, requireProfile, opts.SkipCredentials, origins); err != nil {
		return Config{}, nil, err
	}

	profileProject := ""
	if origins["ProjectID"] == OriginProfile {
		profileProject = cfg.ProjectID
	}

	// Layer 2: project file.
	if opts.ProjectFile != "" {
		if err := applyProjectFile(&cfg, opts.ProjectFile, origins); err != nil {
			return Config{}, nil, err
		}
	}

	// Layer 3: env vars. An empty variable counts as unset.
	for _, m := range envMapping {
		if opts.SkipCredentials && (m.field == "S3AccessKey" || m.field == "S3SecretKey") {
			continue
		}
		val := os.Getenv(m.envVar)
		if val == "" {
			continue
		}
		if err := setField(&cfg, m.field, val); err != nil {
			return Config{}, nil, clerrors.Wrap(clerrors.CodeConfigInvalid,
				i18n.Tf("env %s: %s", "переменная %s: %s", m.envVar, errText(err)),
				i18n.T("Fix or unset the variable", "Исправьте или удалите переменную"), err)
		}
		origins[m.field] = OriginEnv
	}
	if !opts.SkipCredentials {
		if err := applyEnvCredentials(&cfg, origins); err != nil {
			return Config{}, nil, err
		}
	}

	// .evo.yaml or CLOUDRU_PROJECT_ID silently taking over the profile's
	// project is how a command lands in the wrong project: say so. A flag
	// is explicit and needs no warning.
	if profileProject != "" && cfg.ProjectID != profileProject {
		from := ProjectFileName
		if origins["ProjectID"] == OriginEnv {
			from = "CLOUDRU_PROJECT_ID"
			if os.Getenv("CLOUDRU_PROJECT_ID") == "" {
				from = "EVOLUTION_PROJECT_ID"
			}
		}
		if _, flagged := opts.Flags["ProjectID"]; !flagged {
			cfg.Warnings = append(cfg.Warnings, i18n.Tf(
				"project %s from %s overrides project %s of profile %q",
				"проект %s из %s заменяет проект %s профиля %q",
				cfg.ProjectID, from, profileProject, name))
		}
	}

	// Layer 4: CLI flags (highest precedence).
	for key, val := range opts.Flags {
		if err := setFieldAny(&cfg, key, val); err != nil {
			// A refusal with its own code (USAGE: --disk-size -5) says
			// what is wrong in the flag's own terms.
			var ce *clerrors.CLIError
			if stderrors.As(err, &ce) {
				return Config{}, nil, err
			}
			return Config{}, nil, fmt.Errorf(i18n.T("flag %s: %w", "флаг %s: %w"), key, err)
		}
		origins[key] = OriginFlag
	}
	cfg.ProjectOrigin = origins["ProjectID"]
	cfg.composeFileSet = origins["ComposeFile"] != ""
	cfg.KeyOrigin = keyOrigin(origins["KeyID"], cfg.KeyEnv)
	warnAgentProject(&cfg, origins)
	if err := pickImage(&cfg, origins); err != nil {
		return Config{}, nil, err
	}
	clerrors.PinProcessSecret(cfg.Secret)
	clerrors.PinProcessSecret(cfg.S3.SecretKey)

	return cfg, origins, nil
}

// originRank orders the layers: a higher one overrides a lower one.
var originRank = map[string]int{OriginDefault: 0, OriginProfile: 1, OriginProject: 2, OriginEnv: 3, OriginFlag: 4}

// pickImage keeps one of image_id and image, the two ways to name the boot
// image: the one set in the higher layer (image: in .evo.yaml overrides the
// profile's image_id, --image-id overrides image:). Both in the same layer
// would leave the choice to evo, so that is an error.
func pickImage(cfg *Config, origins map[string]string) error {
	if cfg.ImageID == "" || cfg.Image == "" {
		return nil
	}
	idRank, refRank := originRank[origins["ImageID"]], originRank[origins["Image"]]
	switch {
	case idRank > refRank:
		cfg.Image = ""
		delete(origins, "Image")
	case refRank > idRank:
		cfg.ImageID = ""
		delete(origins, "ImageID")
	default:
		return clerrors.New(clerrors.CodeConfigInvalid,
			i18n.Tf("both image_id (%s) and image (%s) are set", "заданы и image_id (%s), и image (%s)", cfg.ImageID, cfg.Image),
			i18n.T("Keep one of them: image takes a name or a UUID, image_id a UUID.",
				"Оставьте одно: image — имя или UUID образа, image_id — только UUID."))
	}
	return nil
}

// envKey is the key pair the environment gives, with the names of its two
// variables: one point that reads them, for the configuration and for the
// error that names a half of the pair (findings ledger 1.8, № 130).
type envKey struct{ keyID, secret, idVar, secretVar string }

func envPair() envKey {
	// Values pasted from a .env file often carry "\r" or spaces; IAM would
	// reject the key with no hint why.
	p := envKey{keyID: strings.TrimSpace(os.Getenv("CLOUDRU_KEY_ID")), idVar: "CLOUDRU_KEY_ID", secretVar: "CLOUDRU_SECRET"}
	p.secret = strings.TrimSpace(os.Getenv("CLOUDRU_SECRET"))
	if p.secret == "" {
		if p.secret = strings.TrimSpace(os.Getenv("CLOUDRU_KEY_SECRET")); p.secret != "" {
			p.secretVar = "CLOUDRU_KEY_SECRET"
		}
	}
	if p.keyID == "" && p.secret == "" {
		if id, sec := strings.TrimSpace(os.Getenv("EVOLUTION_SERVICE_ACCOUNT_KEY_ID")), strings.TrimSpace(os.Getenv("EVOLUTION_SERVICE_ACCOUNT_KEY_SECRET")); id != "" || sec != "" {
			p = envKey{keyID: id, secret: sec, idVar: "EVOLUTION_SERVICE_ACCOUNT_KEY_ID", secretVar: "EVOLUTION_SERVICE_ACCOUNT_KEY_SECRET"}
		}
	}
	return p
}

// HalfEnvKey names a half of the key pair in the environment: the
// variable that is set and the one that is missing; "" when the
// environment gives the whole pair or nothing.
func HalfEnvKey() (set, missing string) {
	p := envPair()
	switch {
	case p.keyID != "" && p.secret == "":
		return p.idVar, p.secretVar
	case p.secret != "" && p.keyID == "":
		return p.secretVar, p.idVar
	}
	return "", ""
}

// applyEnvCredentials takes the key pair from the environment. The pair is
// taken as a whole: mixing an env key ID with a profile secret would only
// produce a confusing IAM rejection. The secret is CLOUDRU_SECRET, else
// CLOUDRU_KEY_SECRET — the name of the Cloud.ru MCP guide (Container Apps,
// guides__mcp-server), whose env block colleagues copy. Without either
// CLOUDRU_ variable the pair AI Agents passes to an MCP server is taken:
// EVOLUTION_SERVICE_ACCOUNT_KEY_ID and _SECRET.
func applyEnvCredentials(cfg *Config, origins map[string]string) error {
	p := envPair()
	keyID, secret := p.keyID, p.secret
	if p.idVar != "CLOUDRU_KEY_ID" || p.secretVar != "CLOUDRU_SECRET" {
		cfg.KeyEnv = p.idVar + ", " + p.secretVar
	}
	if keyID != "" || secret != "" {
		cfg.personalLogin = ""
		cfg.KeyID, cfg.Secret, cfg.KeyExpiresAt, cfg.ServiceAccountID, cfg.ServiceAccountName = keyID, secret, "", "", ""
		origins["KeyID"], origins["Secret"] = OriginEnv, OriginEnv
		return nil
	}
	legacy := strings.TrimSpace(os.Getenv("CLOUDRU_API_KEY"))
	if legacy == "" {
		return nil
	}
	id, sec, ok := splitLegacyKey(legacy)
	if !ok {
		return clerrors.New(clerrors.CodeAuthRequired,
			i18n.T("CLOUDRU_API_KEY must be in format 'keyId:secret'", "CLOUDRU_API_KEY должен иметь вид 'keyId:secret'"),
			i18n.T("Set CLOUDRU_KEY_ID and CLOUDRU_SECRET instead, or run 'evo configure'",
				"Вместо неё задайте CLOUDRU_KEY_ID и CLOUDRU_SECRET или выполните 'evo configure'"))
	}
	cfg.personalLogin = ""
	cfg.KeyID, cfg.Secret, cfg.KeyExpiresAt, cfg.ServiceAccountID, cfg.ServiceAccountName = id, sec, "", "", ""
	origins["KeyID"], origins["Secret"] = OriginEnv, OriginEnv
	cfg.Warnings = append(cfg.Warnings,
		i18n.T("CLOUDRU_API_KEY=keyId:secret is deprecated: set CLOUDRU_KEY_ID and CLOUDRU_SECRET, or run 'evo configure'",
			"CLOUDRU_API_KEY=keyId:secret устарел: задайте CLOUDRU_KEY_ID и CLOUDRU_SECRET или выполните 'evo configure'"))
	return nil
}

// warnAgentProject: the key of an AI Agents service account
// (EVOLUTION_SERVICE_ACCOUNT_KEY_*) with a project other than the one the
// platform passed (EVOLUTION_PROJECT_ID) — a flag, CLOUDRU_PROJECT_ID,
// .evo.yaml or the profile — lands resources in a project the agent did
// not expect, or answers 403. Say where the project came from.
func warnAgentProject(cfg *Config, origins map[string]string) {
	agentProject := strings.TrimSpace(os.Getenv("EVOLUTION_PROJECT_ID"))
	if !strings.HasPrefix(cfg.KeyEnv, "EVOLUTION_") || agentProject == "" || cfg.ProjectID == agentProject {
		return
	}
	from := origins["ProjectID"]
	switch from {
	case OriginEnv:
		from = "CLOUDRU_PROJECT_ID"
	case OriginProject:
		from = ProjectFileName
	case OriginFlag:
		from = "--project-id"
	}
	cfg.Warnings = append(cfg.Warnings, i18n.Tf(
		"the key is from EVOLUTION_SERVICE_ACCOUNT_KEY_*, the project %s from %s, not EVOLUTION_PROJECT_ID (%s)",
		"ключ — из EVOLUTION_SERVICE_ACCOUNT_KEY_*, а проект %s — из %s, не из EVOLUTION_PROJECT_ID (%s)",
		cfg.ProjectID, from, agentProject))
}

func splitLegacyKey(v string) (keyID, secret string, ok bool) {
	keyID, secret, found := strings.Cut(v, ":")
	keyID, secret = strings.TrimSpace(keyID), strings.TrimSpace(secret)
	return keyID, secret, found && keyID != "" && secret != ""
}

// ErrProfileSettings is safe to show even when local configuration paths
// and profile names must remain private.
var ErrProfileSettings = i18n.Err(
	"The selected profile needs a section in config.yaml. Create it with evo configure or evo login.",
	"Для выбранного профиля нужен раздел в config.yaml. Создайте его через evo configure или evo login.")

// applyProfile merges config.yaml and credentials.yaml entries of profile.
func applyProfile(cfg *Config, name string, required, skipCredentials bool, origins map[string]string) error {
	settings, err := readSettingsFile()
	if err != nil {
		return err
	}
	var creds credentialsFile
	if !skipCredentials {
		var credWarn []string
		creds, credWarn, err = readCredentialsFile()
		if err != nil {
			return err
		}
		cfg.Warnings = append(cfg.Warnings, credWarn...)
	}

	p, hasSettings := settings.Profiles[name]
	cfg.ProfileSettingsFound = hasSettings
	c, hasCreds := creds.Profiles[name]
	if !hasSettings && !hasCreds {
		if required {
			if Dir() == "" {
				return NoConfigDir()
			}
			if skipCredentials {
				return clerrors.Wrap(clerrors.CodeConfigInvalid, ErrProfileSettings.Error(), "", ErrProfileSettings)
			}
			return clerrors.New(clerrors.CodeConfigInvalid,
				i18n.Tf("profile %q not found in %s", "профиль %q не найден в %s", name, Dir()),
				i18n.Tf("Create it: evo login --profile %s (a key through the browser) or evo configure --profile %s; existing profiles: evo configure list",
					"Создайте его: evo login --profile %s (ключ через браузер) или evo configure --profile %s; список профилей — evo configure list", name, name))
		}
		return nil
	}

	set := func(field string, ok bool) {
		if ok {
			origins[field] = OriginProfile
		}
	}
	if p.ProjectID != "" {
		cfg.ProjectID = p.ProjectID
	}
	set("ProjectID", p.ProjectID != "")
	if p.Region != "" {
		cfg.Region = p.Region
	}
	set("Region", p.Region != "")
	if p.Flavor != "" {
		cfg.Flavor = p.Flavor
	}
	set("Flavor", p.Flavor != "")
	if p.ImageID != "" {
		cfg.ImageID = p.ImageID
	}
	set("ImageID", p.ImageID != "")
	if p.DiskSize != 0 {
		cfg.DiskSize = p.DiskSize
	}
	set("DiskSize", p.DiskSize != 0)
	if p.Timeout != 0 {
		cfg.Timeout = p.Timeout
	}
	set("Timeout", p.Timeout != 0)

	if c.KeyID != "" || c.Secret != "" {
		clerrors.PinProcessSecret(c.Secret)
		cfg.KeyID, cfg.Secret = c.KeyID, c.Secret
		origins["KeyID"], origins["Secret"] = OriginProfile, OriginProfile
		cfg.KeyExpiresAt, cfg.ServiceAccountID, cfg.ServiceAccountName = "", "", ""
		if c.Login != nil {
			cfg.KeyExpiresAt, cfg.ServiceAccountID = c.Login.KeyExpiresAt, c.Login.ServiceAccountID
			cfg.ServiceAccountName = c.Login.AccountName()
			if c.Login.Audience == "me" && c.Login.AudienceBinding != "" && c.Login.AudienceBinding == loginBinding(name, c.KeyID, c.Secret) {
				cfg.personalLogin = c.Login.AudienceBinding
			}
		}
	}
	if c.S3 != nil {
		clerrors.PinProcessSecret(c.S3.SecretKey)
		mergeS3(&cfg.S3, *c.S3, origins, OriginProfile)
	}
	return nil
}

func mergeS3(dst *S3Config, src S3Config, origins map[string]string, origin string) {
	if src.Endpoint != "" {
		dst.Endpoint = src.Endpoint
		origins["S3Endpoint"] = origin
	}
	if src.AccessKey != "" {
		dst.AccessKey = src.AccessKey
		origins["S3AccessKey"] = origin
	}
	if src.SecretKey != "" {
		dst.SecretKey = src.SecretKey
		origins["S3SecretKey"] = origin
	}
	if src.Region != "" {
		dst.Region = src.Region
		origins["S3Region"] = origin
	}
}

// secretKeys are keys that must not be in the project file: it is meant to
// be committed with the project.
var secretKeys = []string{"api_key", "key_id", "secret", "s3"}

// applyProjectFile merges ./.evo.yaml.
func applyProjectFile(cfg *Config, path string, origins map[string]string) error {
	// A project can bring a symlink to an unrelated file. Never let the
	// YAML decoder read its target, even to report a parse error.
	data, err := ReadFileNoFollow(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return clerrors.Wrap(clerrors.CodeConfigInvalid, i18n.T("reading config file: ", "чтение файла настроек: ")+err.Error(),
			i18n.Tf("Check that %s is a readable regular file", "Проверьте, что %s — обычный файл, доступный для чтения", path), err)
	}
	var fileCfg Config
	if err := yaml.Unmarshal(data, &fileCfg); err != nil {
		return clerrors.Wrap(clerrors.CodeConfigInvalid, i18n.Tf("parsing %s: %v", "разбор %s: %v", path, err),
			i18n.T("Fix the YAML syntax", "Исправьте синтаксис YAML"), err)
	}
	var raw map[string]any
	_ = yaml.Unmarshal(data, &raw)
	for _, k := range secretKeys {
		if _, ok := raw[k]; ok {
			cfg.Warnings = append(cfg.Warnings, i18n.Tf(
				"%s: %q is ignored, secrets are not read from the project file; run 'evo configure' and remove it",
				"%s: %q не учитывается — секреты из файла проекта не читаются; выполните 'evo configure' и удалите ключ из файла", path, k))
		}
	}

	mergeString := func(dst *string, v, field string) {
		if v != "" {
			*dst = v
			origins[field] = OriginProject
		}
	}
	mergeString(&cfg.ProjectID, fileCfg.ProjectID, "ProjectID")
	mergeString(&cfg.Region, fileCfg.Region, "Region")
	mergeString(&cfg.Flavor, fileCfg.Flavor, "Flavor")
	mergeString(&cfg.ImageID, fileCfg.ImageID, "ImageID")
	mergeString(&cfg.Image, strings.TrimSpace(fileCfg.Image), "Image")
	if len(fileCfg.ImageMetadata) > 0 {
		cfg.ImageMetadata = fileCfg.ImageMetadata
		origins["ImageMetadata"] = OriginProject
	}
	mergeString(&cfg.ComposeFile, fileCfg.ComposeFile, "ComposeFile")
	mergeString(&cfg.ProjectName, fileCfg.ProjectName, "ProjectName")
	// security_group: was parsed and never merged: deploy opened the
	// compose ports in the zone's default group (release audit, A-001).
	mergeString(&cfg.SecurityGroup, strings.TrimSpace(fileCfg.SecurityGroup), "SecurityGroup")
	if err := provision.CheckBootDiskGB(fileCfg.DiskSize); err != nil {
		return clerrors.Wrap(clerrors.CodeConfigInvalid,
			i18n.Tf("%s: disk_size must be a positive number of GB, not %d", "%s: disk_size — положительное число ГБ, а не %d", path, fileCfg.DiskSize),
			i18n.T("Set disk_size to the size in GB, or remove it for the default.", "Задайте в disk_size размер в ГБ или удалите ключ: будет размер по умолчанию."), err)
	}
	if fileCfg.DiskSize != 0 {
		cfg.DiskSize = fileCfg.DiskSize
		origins["DiskSize"] = OriginProject
	}
	if fileCfg.Timeout != 0 {
		cfg.Timeout = fileCfg.Timeout
		origins["Timeout"] = OriginProject
	}
	return nil
}

// errText is the message of err without the code prefix a CLIError
// carries ("USAGE: …").
func errText(err error) string {
	var ce *clerrors.CLIError
	if stderrors.As(err, &ce) {
		return ce.Message
	}
	return err.Error()
}

// setField sets a Config field from a string value (used for env vars).
func setField(cfg *Config, field, val string) error {
	switch field {
	case "DiskSize", "Timeout":
		n, err := parseIntValue(val)
		if err != nil {
			return err
		}
		return setFieldAny(cfg, field, n)
	}
	return setFieldAny(cfg, field, val)
}

// setFieldAny sets a Config field from an any value (used for flags).
func setFieldAny(cfg *Config, field string, val any) error {
	switch field {
	case "ProjectID":
		cfg.ProjectID = toString(val)
	case "Region":
		cfg.Region = toString(val)
	case "Flavor":
		cfg.Flavor = toString(val)
	case "ImageID":
		cfg.ImageID = toString(val)
	case "Image":
		cfg.Image = strings.TrimSpace(toString(val))
	case "DiskSize":
		n, err := toInt(val)
		if err != nil {
			return err
		}
		if err := provision.CheckBootDiskGB(n); err != nil {
			return err
		}
		cfg.DiskSize = n
	case "Timeout":
		n, err := toInt(val)
		if err != nil {
			return err
		}
		cfg.Timeout = n
	case "ComposeFile":
		cfg.ComposeFile = toString(val)
	case "ProjectName":
		cfg.ProjectName = toString(val)
	case "S3Endpoint":
		cfg.S3.Endpoint = toString(val)
	case "S3AccessKey":
		cfg.S3.AccessKey = toString(val)
	case "S3SecretKey":
		cfg.S3.SecretKey = toString(val)
	case "S3Region":
		cfg.S3.Region = toString(val)
	case "JSON":
		cfg.JSON = toBool(val)
	case "Verbose":
		cfg.Verbose = toBool(val)
	case "NoColor":
		cfg.NoColor = toBool(val)
	default:
		return fmt.Errorf(i18n.T("unknown field %q", "неизвестное поле %q"), field)
	}
	return nil
}

func toString(v any) string {
	switch s := v.(type) {
	case string:
		return s
	default:
		return fmt.Sprintf("%v", v)
	}
}

func parseIntValue(val string) (int, error) {
	n, err := strconv.Atoi(val)
	if err != nil {
		return 0, fmt.Errorf(i18n.T("expected an integer, got %q", "ожидается целое число, получено %q"), val)
	}
	return n, nil
}

func toInt(v any) (int, error) {
	switch n := v.(type) {
	case int:
		return n, nil
	case int64:
		return int(n), nil
	case float64:
		return int(n), nil
	case string:
		return parseIntValue(n)
	default:
		return 0, fmt.Errorf(i18n.T("cannot convert %T to int", "не удалось преобразовать %T в целое число"), v)
	}
}

func toBool(v any) bool {
	switch b := v.(type) {
	case bool:
		return b
	case string:
		return b == "true" || b == "1"
	default:
		return false
	}
}

// MaskKeyID hides the middle of a key ID: enough to recognise it, not
// enough to reuse it.
func MaskKeyID(s string) string {
	if s == "" {
		return ""
	}
	if len(s) <= 8 {
		return "****"
	}
	return s[:4] + "****" + s[len(s)-4:]
}

func maskSecret(s string) string {
	if s == "" {
		return ""
	}
	return "****"
}

// buildSources lists the resolved values with their origins.
func buildSources(cfg *Config, origins map[string]string) []Source {
	fields := []struct {
		key string
		val any
	}{
		{"KeyID", MaskKeyID(cfg.KeyID)},
		{"Secret", maskSecret(cfg.Secret)},
		{"ProjectID", cfg.ProjectID},
		{"Region", cfg.Region},
		{"Flavor", cfg.Flavor},
		{"ImageID", cfg.ImageID},
		{"Image", cfg.Image},
		{"DiskSize", cfg.DiskSize},
		{"Timeout", cfg.Timeout},
		{"ComposeFile", cfg.ComposeFile},
		{"ProjectName", cfg.ProjectName},
		{"SecurityGroup", cfg.SecurityGroup},
		{"S3Endpoint", cfg.S3.Endpoint},
		{"S3AccessKey", MaskKeyID(cfg.S3.AccessKey)},
		{"S3SecretKey", maskSecret(cfg.S3.SecretKey)},
		{"S3Region", cfg.S3.Region},
	}
	sources := make([]Source, 0, len(fields))
	for _, f := range fields {
		origin := origins[f.key]
		switch {
		case f.key == "KeyID" || f.key == "Secret":
			origin = cfg.KeyOrigin
		case origin == "":
			origin = OriginDefault
		}
		sources = append(sources, Source{Key: f.key, Value: f.val, Origin: origin})
	}
	return sources
}

// keyOrigin is Config.KeyOrigin for the origin of the key and KeyEnv.
func keyOrigin(origin, keyEnv string) string {
	switch {
	case origin == "":
		return OriginDefault
	case origin == OriginEnv && keyEnv != "":
		return origin + " (" + keyEnv + ")"
	}
	return origin
}
