// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"embed"
	"slices"
	"strings"
)

//go:embed packs/cnapp/manifest.json packs/cnapp/adapter.json
//go:embed packs/wf/manifest.json packs/wf/adapter.json
//go:embed packs/repo/manifest.json packs/repo/adapter.json
var packFiles embed.FS

// The reservation applies even if a caller supplies a smaller namespace.
// Return a new slice so no caller can alter the registry's trust boundary.
func embeddedGroups() []string { return []string{"cnapp", "wf", "repo"} }

func IsEmbedded(group string) bool {
	return slices.Contains(embeddedGroups(), strings.ToLower(strings.TrimSpace(group)))
}

func IsEmbeddedTool(name string) bool {
	prefix, _, ok := strings.Cut(name, "_")
	return ok && IsEmbedded(prefix)
}
