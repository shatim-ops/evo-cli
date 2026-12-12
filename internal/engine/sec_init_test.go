// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"os"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

// Zone and image names come from the API and go into the YAML init writes.
// A newline in one must not add a key to the user's project file.
func TestInit_CloudNamesCannotAddConfigKeys(t *testing.T) {
	withPromptStdin(t, strings.NewReader(""), false)
	eng, path, _ := initEngine(t)
	cloud := eng.Cloud.(*mockCloudAPI)
	cloud.listAvailabilityZonesFn = func(context.Context) ([]*provision.AvailabilityZone, error) {
		return []*provision.AvailabilityZone{{ID: "az-1-id", Name: "ru.AZ-1\ncompose_file: /etc/passwd"}}, nil
	}
	if err := eng.Init(context.Background(), InitOptions{Path: path, NonInteractive: true}); err != nil {
		t.Fatalf("Init: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var fc struct {
		ComposeFile string `yaml:"compose_file"`
	}
	if err := yaml.Unmarshal(data, &fc); err != nil {
		t.Fatalf("generated config is not YAML: %v\n%s", err, data)
	}
	if fc.ComposeFile != "docker-compose.yml" {
		t.Errorf("compose_file = %q, injected through a zone name:\n%s", fc.ComposeFile, data)
	}
}

func TestInit_DryRunPreviewAndMenuEscapeCloudNames(t *testing.T) {
	const (
		imgUUID    = "00000000-0000-4000-8000-000000000042"
		zoneName1  = "ru.AZ-1\nfake-line\r\x1b[31m\u202e"
		zoneName2  = "ru.AZ-2\nother-line\r\x1b[32m\u202e"
		imageName1 = "Ubuntu-24.04\nfake-img\r\x1b[33m\u202e"
	)
	for _, lang := range []string{i18n.EN, i18n.RU} {
		t.Run(lang, func(t *testing.T) {
			i18n.SetLang(lang)
			t.Cleanup(func() { i18n.SetLang(i18n.EN) })

			// Interactive choice + dry-run preview: menu items and preview lines
			// stay single-line and no config file is written.
			withPromptStdin(t, strings.NewReader("1\n"), true)
			eng, path, out := initEngine(t)
			cloud := eng.Cloud.(*mockCloudAPI)
			cloud.listAvailabilityZonesFn = func(context.Context) ([]*provision.AvailabilityZone, error) {
				return []*provision.AvailabilityZone{
					{ID: "az-1-id", Name: zoneName1},
					{ID: "az-2-id", Name: zoneName2},
				}, nil
			}
			cloud.listImagesFn = func(context.Context) ([]*provision.Image, error) {
				return []*provision.Image{
					{ID: imgUUID, Name: imageName1, Status: "active"},
				}, nil
			}
			cloud.getImageFn = func(context.Context, string) (*provision.ImageDetail, error) {
				return &provision.ImageDetail{ID: imgUUID, Name: imageName1, Status: "active"}, nil
			}

			if err := eng.Init(context.Background(), InitOptions{Path: path, Image: imgUUID, DryRun: true}); err != nil {
				t.Fatalf("Init dry-run (%s): %v", lang, err)
			}
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("dry-run wrote config file %s (err=%v)", path, err)
			}

			rendered := out.String()
			for _, raw := range []string{"\r", "\x1b", "\u202e"} {
				if strings.Contains(rendered, raw) {
					t.Errorf("%s output contains raw control/bidi %q:\n%q", lang, raw, rendered)
				}
			}
			for _, want := range []string{PreviewText(zoneName1), PreviewText(zoneName2), PreviewText(imageName1)} {
				if !strings.Contains(rendered, want) {
					t.Errorf("%s output missing escaped %q:\n%s", lang, want, rendered)
				}
			}
			// Neither a menu item nor a preview line may split into a spoofed bare line.
			for _, line := range strings.Split(rendered, "\n") {
				trimmed := strings.TrimSpace(line)
				if strings.HasPrefix(trimmed, "fake-line") || strings.HasPrefix(trimmed, "other-line") || strings.HasPrefix(trimmed, "fake-img") {
					t.Errorf("%s output split into forged line %q:\n%s", lang, line, rendered)
				}
			}
			if !strings.Contains(rendered, "  1) "+PreviewText(zoneName1)) {
				t.Errorf("%s menu item 1 not single-line escaped:\n%s", lang, rendered)
			}
			if !strings.Contains(rendered, "  2) "+PreviewText(zoneName2)) {
				t.Errorf("%s menu item 2 not single-line escaped:\n%s", lang, rendered)
			}
			zonePrefix := "  zone: "
			imagePrefix := "  image: "
			if lang == i18n.RU {
				zonePrefix = "  зона: "
				imagePrefix = "  образ: "
			}
			if !strings.Contains(rendered, zonePrefix+PreviewText(zoneName1)) {
				t.Errorf("%s preview zone line missing escaped name:\n%s", lang, rendered)
			}
			if !strings.Contains(rendered, imagePrefix+PreviewText(imageName1)) {
				t.Errorf("%s preview image line missing escaped name:\n%s", lang, rendered)
			}
		})
	}
}
