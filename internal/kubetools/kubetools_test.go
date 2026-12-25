// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package kubetools

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestChildEnvDropsServerSecrets(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test executable is a POSIX script")
	}
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	for _, key := range []string{"CLOUDRU_KEY_ID", "cloudru_key_id", "CLOUDRU_SECRET", "CLOUDRU_S3_SECRET_KEY", "EVO_MODULE_SAMPLE_TOKEN", "evo_module_sample_token", "EVOLUTION_SERVICE_ACCOUNT_KEY_ID", "EVOLUTION_SERVICE_ACCOUNT_KEY_SECRET", "MCP_BEARER_TOKEN", "mcp_bearer_token", "KUBERC", "KUBECONFIG"} {
		t.Setenv(key, "canary")
	}
	t.Setenv("HTTPS_PROXY", "http://proxy:3128")
	t.Setenv("ALL_PROXY", "http://user:canary@proxy.invalid")
	t.Setenv("http_proxy", "user:canary@proxy.invalid")
	t.Setenv("DISPLAY", "canary")
	t.Setenv("BROWSER", "canary")
	const probe = `#!/bin/sh
test -z "$CLOUDRU_KEY_ID$cloudru_key_id$CLOUDRU_SECRET$CLOUDRU_S3_SECRET_KEY" &&
test -z "$EVO_MODULE_SAMPLE_TOKEN$evo_module_sample_token" &&
test -z "$EVOLUTION_SERVICE_ACCOUNT_KEY_ID$EVOLUTION_SERVICE_ACCOUNT_KEY_SECRET" &&
test -z "$MCP_BEARER_TOKEN$mcp_bearer_token" &&
test -z "$ALL_PROXY$http_proxy$DISPLAY$BROWSER" &&
test "$HTTPS_PROXY" = http://proxy:3128 &&
test "$KUBERC" = off && test -f "$KUBECONFIG"
`
	for _, name := range []string{"kubectl", "helm"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(probe), 0700); err != nil {
			t.Fatal(err)
		}
		if _, err := run(t.Context(), "test", "", 10*time.Second, name); err != nil {
			t.Fatalf("%s child environment: %v", name, err)
		}
	}
}
