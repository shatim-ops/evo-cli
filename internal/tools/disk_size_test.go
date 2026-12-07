// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

// Диск — не больше 16 ТБ (документация «Диски», maximum 16384 в
// спецификации compute): больший размер — USAGE до обращения к облаку и до
// превью с ценой, а граница maximum: 16384 согласована в схеме disk_create.
func TestDiskSize_OverMaximumIsUsage(t *testing.T) {
	r := New(func(map[string]any) (*engine.Engine, error) {
		t.Fatal("the engine is built for a size over the maximum")
		return nil, nil
	})
	r.SetStateDir(t.TempDir())

	dc, ok := r.Lookup("disk_create")
	if !ok {
		t.Fatal("disk_create missing from registry")
	}
	props, _ := dc.InputSchema["properties"].(map[string]any)
	sizeProp, _ := props["size_gb"].(map[string]any)
	if sizeProp["maximum"] != provision.MaxDiskGB || sizeProp["minimum"] != 1 {
		t.Fatalf("disk_create.size_gb schema bounds = (min=%v, max=%v), want (1, %d)",
			sizeProp["minimum"], sizeProp["maximum"], provision.MaxDiskGB)
	}
	if err := CheckArgs(dc, map[string]any{"name": "data", "size_gb": float64(provision.MaxDiskGB)}); err != nil {
		t.Errorf("disk_create size_gb=%d at maximum refused: %v", provision.MaxDiskGB, err)
	}

	for _, c := range []struct {
		tool string
		args map[string]any
	}{
		{"disk_create", map[string]any{"name": "data", "size_gb": 16385}},
		{"disk_create", map[string]any{"name": "data", "size_gb": 16385, "confirmed": true}},
		{"disk_resize", map[string]any{"disk_id": "00000000-0000-4000-8000-000000000001", "size_gb": 20000}},
	} {
		m, text, isErr := callNamed(t, r, c.tool, c.args)
		if !isErr || m["reason"] != "USAGE" || m["status"] == "confirmation_required" || !strings.Contains(text, "16384") {
			t.Errorf("%s %v: want USAGE naming 16384 before preview, got %s", c.tool, c.args, text)
		}
	}
}
