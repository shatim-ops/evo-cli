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
	common := strings.Fields("LANG ALL_PROXY HTTP_PROXY HTTPS_PROXY NO_PROXY")
	kube := strings.Fields("HELM_REGISTRY_CONFIG HELM_REPOSITORY_CONFIG HELM_CACHE_HOME HELM_PLUGINS DOCKER_CONFIG")
	browser := strings.Fields("BROWSER KDE_SESSION_VERSION DISPLAY WAYLAND_DISPLAY XAUTHORITY DBUS_SESSION_BUS_ADDRESS XDG_CURRENT_DESKTOP XDG_RUNTIME_DIR")
	secrets := strings.Fields("CLOUDRU_OTHER cloudru_key EVO_MODULE_SAMPLE_TOKEN Evo_Module_Extra MCP_BEARER_TOKEN HELM_REGISTRY_PASSWORD")
	for _, k := range slices.Concat(common, kube, browser, secrets) {
		t.Setenv(k, "probe")
	}
	for _, tc := range []struct {
		class           string
		env, keep, drop []string
	}{
		{"kube", KubeChildEnv(), kube, browser},
		{"browser", BrowserChildEnv(), browser, kube},
	} {
		for _, k := range slices.Concat(common, tc.keep) {
			if !slices.Contains(tc.env, k+"=probe") {
				t.Errorf("%s missing %s", tc.class, k)
			}
		}
		for _, k := range slices.Concat(secrets, tc.drop) {
			if slices.Contains(tc.env, k+"=probe") {
				t.Errorf("%s leaked %s", tc.class, k)
			}
		}
	}
}

func TestChildEnvProxyCredentials(t *testing.T) {
	for _, k := range []string{"HTTP_PROXY", "https_proxy", "All_Proxy", "NO_PROXY"} {
		for _, proxy := range []string{"https://user:p%40ss@proxy.invalid", "user:probe@proxy.invalid:80", "socks5://user@proxy.invalid"} {
			t.Setenv(k, proxy)
			for _, env := range [][]string{KubeChildEnv(), BrowserChildEnv()} {
				if slices.Contains(env, k+"="+proxy) {
					t.Errorf("proxy userinfo in %s", k)
				}
			}
		}
	}
}
