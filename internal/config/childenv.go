// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"os"
	"strings"
)

// ChildEnv gives subprocesses only the OS, desktop and network settings
// they need. Unknown variables (including new credential sources) stay
// private. An empty non-nil slice prevents exec.Cmd inheriting everything.
func ChildEnv() []string {
	out := []string{}
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		switch strings.ToUpper(name) {
		case "PATH", "PATHEXT", "SYSTEMROOT", "WINDIR", "HOME", "USER", "USERPROFILE",
			"HOMEDRIVE", "HOMEPATH", "APPDATA", "LOCALAPPDATA", "TMP", "TEMP", "TMPDIR",
			"LANG", "LC_ALL", "LC_CTYPE", "TERM", "TZ", "DISPLAY", "WAYLAND_DISPLAY",
			"XAUTHORITY", "DBUS_SESSION_BUS_ADDRESS", "XDG_CURRENT_DESKTOP", "XDG_RUNTIME_DIR",
			"XDG_CACHE_HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_DATA_DIRS",
			"HELM_REGISTRY_CONFIG", "HELM_REPOSITORY_CONFIG", "HELM_CACHE_HOME", "HELM_PLUGINS",
			"DOCKER_CONFIG", "ALL_PROXY", "BROWSER", "KDE_SESSION_VERSION",
			"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "SSL_CERT_FILE", "SSL_CERT_DIR":
			out = append(out, kv)
		}
	}
	return out
}
