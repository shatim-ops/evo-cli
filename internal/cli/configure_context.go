// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/shatim-ops/evo-cli/internal/config"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/output"
)

func newConfigureContextCmd() *cobra.Command {
	var zone, lang string
	cmd := &cobra.Command{
		Use: "context",
		Short: i18n.T("Show the effective profile, project and zone without reading credentials or contacting the cloud",
			"Показать профиль, проект и зону без чтения ключей и обращения к облаку"),
		Long: i18n.T(`Show the selected profile, project and availability zone (region).
Flags take precedence over environment variables, then the project file
and finally the profile in config.yaml. No files are changed and no
credentials or cloud resources are checked.`, `Показать выбранный профиль, проект и зону доступности (region).
Значения флагов имеют приоритет над переменными окружения, затем идут
настройки из файла проекта и профиля в config.yaml. Команда не меняет
файлы, не читает ключи и не обращается к облаку.`),
		Example: "  evo configure context\n  evo configure context --profile work --json",
		Args:    noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if lang != "" {
				if lang != i18n.EN && lang != i18n.RU {
					return usageError(cmd, i18n.Err("--lang takes ru or en", "--lang принимает ru или en"))
				}
				if !flagJSON {
					defer i18n.SetLang(i18n.Lang())
					i18n.SetLang(lang)
				}
			}
			flags := scopeOverrides()
			if zone != "" {
				if flagRegion != "" {
					return usageError(cmd, i18n.Err("Choose either --region or --zone", "Укажите только один из флагов --region и --zone"))
				}
				flags["Region"] = zone
			}
			return printConfigureContext(cmd.OutOrStdout(), flags)
		},
	}
	cmd.Flags().StringVar(&zone, "zone", "", i18n.T("Availability zone (alias for --region)", "Зона доступности (синоним --region)"))
	cmd.Flags().StringVar(&lang, "lang", "", i18n.T("Text output language (ru or en)", "Язык текстового вывода (ru или en)"))
	noEmptyValue(cmd.Flags(), "zone", "lang")
	_ = cmd.RegisterFlagCompletionFunc("zone", cobra.NoFileCompletions)
	_ = cmd.RegisterFlagCompletionFunc("lang", cobra.FixedCompletions([]string{"en", "ru"}, cobra.ShellCompDirectiveNoFileComp))
	return cmd
}

// Only the fields below are public. In particular, never serialize Config,
// its warnings, or the full list of sources.
type configureContext struct {
	Profile              string `json:"profile"`
	ProfileSource        string `json:"profile_source"`
	ProfileSettingsFound bool   `json:"profile_settings_found"`
	ProjectID            string `json:"project_id"`
	ProjectSource        string `json:"project_source"`
	Zone                 string `json:"zone"`
	ZoneSource           string `json:"zone_source"`
	Region               string `json:"region"`
	RegionSource         string `json:"region_source"`
	ConfigFile           string `json:"config_file"`
	ProjectFile          string `json:"project_file"`
	Notice               string `json:"notice,omitempty"`
}

func printConfigureContext(w io.Writer, flags map[string]any) error {
	path := projectConfigPath()
	cfg, sources, err := config.ResolveWithSources(config.Options{
		Profile:              flagProfile,
		ProjectFile:          path,
		Flags:                flags,
		SkipCredentials:      true,
		AllowMissingSettings: true,
	})
	if err != nil {
		// A YAML conversion error can contain a value from a private field.
		return clerrors.New(clerrors.CodeConfigInvalid,
			i18n.T("Cannot read the local settings", "Не удалось прочитать локальные настройки"),
			i18n.T("Check the profile name, configuration files and environment variables.", "Проверьте имя профиля, файлы настроек и переменные окружения."))
	}
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	c := configureContext{
		Profile:              output.SanitizeCell(cfg.Profile),
		ProfileSource:        config.OriginDefault,
		ProfileSettingsFound: cfg.ProfileSettingsFound,
		ProjectID:            output.SanitizeCell(cfg.ProjectID),
		Region:               output.SanitizeCell(cfg.Region),
		ConfigFile:           output.SanitizeCell(config.SettingsPath()),
		ProjectFile:          output.SanitizeCell(path),
	}
	if flagProfile != "" {
		c.ProfileSource = config.OriginFlag
	} else if _, explicit := config.ProfileName(""); explicit {
		c.ProfileSource = config.OriginEnv
	}
	for _, src := range sources {
		switch src.Key {
		case "ProjectID":
			c.ProjectSource = src.Origin
		case "Region":
			c.RegionSource = src.Origin
		}
	}
	// In evo the region setting holds the availability zone.
	c.Zone, c.ZoneSource = c.Region, c.RegionSource
	if !c.ProfileSettingsFound {
		c.Notice = i18n.T("profile settings not found, credentials were not checked", "настройки профиля не найдены, ключ не проверялся")
	}
	if flagJSON {
		return json.NewEncoder(w).Encode(c)
	}
	var text strings.Builder
	show := func(label, value, source string) {
		if value == "" {
			value = "—"
		}
		switch source {
		case config.OriginProject:
			source = filepath.Base(c.ProjectFile)
		case config.OriginDefault:
			source = i18n.T("default", "по умолчанию")
		case config.OriginProfile:
			source = i18n.T("profile", "профиль")
		case config.OriginEnv:
			source = i18n.T("environment", "переменная окружения")
		case config.OriginFlag:
			source = i18n.T("flag", "флаг")
		}
		fmt.Fprintf(&text, "%s: %s (%s)\n", label, value, source)
	}
	show(i18n.T("Profile", "Профиль"), c.Profile, c.ProfileSource)
	if c.Notice != "" {
		fmt.Fprintln(&text, c.Notice)
	}
	show(i18n.T("Project", "Проект"), c.ProjectID, c.ProjectSource)
	show(i18n.T("Availability zone (region)", "Зона доступности (region)"), c.Region, c.RegionSource)
	fmt.Fprintf(&text, "%s: %s\n%s: %s\n", i18n.T("Settings", "Настройки"), c.ConfigFile, i18n.T("Project file", "Файл проекта"), c.ProjectFile)
	_, err = io.WriteString(w, text.String())
	return err
}
