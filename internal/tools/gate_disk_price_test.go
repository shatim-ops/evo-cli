// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"slices"
	"strings"
	"testing"
)

// A bound create rechecks the price once on confirmation. The write
// must see the same reads as the preview, including its lazy pricing.
func TestDiskCreate_RechecksPreviewReadsOnApproval(t *testing.T) {
	args := func(confirmed bool) map[string]any {
		// A type the call names: the preview prices it (a disk of no
		// known type has no price to read, #2430).
		a := map[string]any{"name": "data", "size_gb": 10, "zone": "ru.AZ-1", "disk_type": "SSD"}
		if confirmed {
			a["confirmed"] = true
		}
		return a
	}
	asked := &faultAPI{}
	r := budgetAPIRegistry(t, asked)
	text, isErr := r.handlers["disk_create"](context.Background(), args(false))
	if !isErr || !strings.Contains(text, "confirmation_required") {
		t.Fatalf("without consent: %s", text)
	}
	previewed := asked.callLog()

	made := &faultAPI{}
	r = budgetAPIRegistry(t, made)
	text, isErr = withTestApproval(r.handlers["disk_create"])(context.Background(), args(true))
	if isErr {
		t.Fatalf("with consent: %s", text)
	}
	var planned []string
	for _, op := range made.callLog() {
		if !strings.HasPrefix(op, "GET ") {
			break
		}
		planned = append(planned, op)
	}
	if len(previewed) == 0 || !slices.Equal(planned, append(slices.Clone(previewed), previewed...)) {
		t.Errorf("reads before write %v, want preview and recheck of %v", planned, previewed)
	}
}
