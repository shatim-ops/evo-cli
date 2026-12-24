// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"slices"
	"strings"
	"testing"
)

func TestChildEnvWorkspace(t *testing.T) {
	keep := strings.Fields("HELM_REGISTRY_CONFIG HELM_REPOSITORY_CONFIG HELM_CACHE_HOME HELM_PLUGINS DOCKER_CONFIG ALL_PROXY BROWSER KDE_SESSION_VERSION")
	drop := strings.Fields("CLOUDRU_OTHER cloudru_key EVO_MODULE_SAMPLE_TOKEN Evo_Module_Extra MCP_BEARER_TOKEN HELM_REGISTRY_PASSWORD")
	for _, k := range append(keep, drop...) {
		t.Setenv(k, "probe")
	}
	env := ChildEnv()
	for _, k := range keep {
		if !slices.Contains(env, k+"=probe") {
			t.Errorf("missing %s", k)
		}
	}
	for _, k := range drop {
		if slices.Contains(env, k+"=probe") {
			t.Errorf("leaked %s", k)
		}
	}
}
