// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"slices"
	"strings"
	"testing"
)

func TestOpenBrowserChildEnv(t *testing.T) {
	for _, key := range []string{"HELM_REGISTRY_CONFIG", "HELM_PLUGINS", "DOCKER_CONFIG", "EVO_MODULE_SAMPLE_TOKEN", "evo_module_sample_token", "cloudru_key_id", "CLOUDRU_SECRET", "Mcp_bearer_token", "EVOLUTION_SERVICE_ACCOUNT_KEY_SECRET", "OTHER_SECRET"} {
		t.Setenv(key, "browser-test-canary")
	}
	t.Setenv("LANG", "C")
	cmd := browserCommand("https://example.invalid/")
	if !slices.Contains(cmd.Env, "LANG=C") {
		t.Fatal("browser missing explicit environment")
	}
	for _, kv := range cmd.Env {
		if strings.HasSuffix(kv, "=browser-test-canary") {
			t.Fatal("browser inherited a credential")
		}
	}
}
