// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"os"
	"strings"
	"sync"

	"github.com/shatim-ops/evo-cli/internal/i18n"
)

// BrowserChildEnv allows desktop settings only for the browser opener.
func BrowserChildEnv() []string { return childEnv(true) }

// KubeChildEnv allows kubectl and Helm to find their configuration.
func KubeChildEnv() []string { return childEnv(false) }

var warnedProxies sync.Map

func childEnv(browser bool) []string {
	// A nil environment would silently inherit all parent credentials.
	out := []string{}
	for _, kv := range os.Environ() {
		name, value, _ := strings.Cut(kv, "=")
		upper := strings.ToUpper(name)
		switch upper {
		case "PATH", "PATHEXT", "SYSTEMROOT", "WINDIR", "HOME", "USER", "USERPROFILE",
			"HOMEDRIVE", "HOMEPATH", "APPDATA", "LOCALAPPDATA", "TMP", "TEMP", "TMPDIR",
			"LANG", "LC_ALL", "LC_CTYPE", "TERM", "TZ", "XDG_CACHE_HOME", "XDG_CONFIG_HOME",
			"XDG_DATA_HOME", "XDG_DATA_DIRS", "SSL_CERT_FILE", "SSL_CERT_DIR":
		case "DISPLAY", "WAYLAND_DISPLAY", "XAUTHORITY", "DBUS_SESSION_BUS_ADDRESS",
			"XDG_CURRENT_DESKTOP", "XDG_RUNTIME_DIR", "BROWSER", "KDE_SESSION_VERSION":
			if !browser {
				continue
			}
		case "HELM_REGISTRY_CONFIG", "HELM_REPOSITORY_CONFIG", "HELM_CACHE_HOME", "HELM_CONFIG_HOME", "HELM_DATA_HOME", "HELM_PLUGINS", "DOCKER_CONFIG":
			if browser {
				continue
			}
		case "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY":
			// A child may echo its proxy verbatim on failure. Reject the
			// userinfo delimiter even on malformed or scheme-less URLs.
			if strings.Contains(value, "@") {
				if _, warned := warnedProxies.LoadOrStore(upper, true); !warned {
					Warn(i18n.Tf("Skipped %s for child processes because it contains @.", "Переменная %s не передана дочерним процессам, так как содержит @.", upper))
				}
				continue
			}
		default:
			continue
		}
		out = append(out, kv)
	}
	return out
}
