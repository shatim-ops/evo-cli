// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/pricing"
)

func TestPGQuotaComparesProjectLimitsToTheRequestedCluster(t *testing.T) {
	const pg = "Evolution Managed PostgreSQL"
	size := &pricing.PGSize{CPU: 2, RAMGB: 4, StorageGB: 10, Instances: 3}
	for _, tc := range []struct {
		name, reason, detail string
		change               func([]pgQuotaRow)
	}{
		{"three nodes need one cluster", "sufficient", "project", func([]pgQuotaRow) {}},
		{"large JSON number", "sufficient", "project", func(r []pgQuotaRow) { r[3].Limit = 1e6 }},
		{"fractional usage", engine.QuotaNotMapped, "storage", func(r []pgQuotaRow) { r[3].Usage = 0.5 }},
		{"no cluster slots", "insufficient", "clusters", func(r []pgQuotaRow) { r[0].Usage = "10" }},
		{"not enough vCPU for replicas", "insufficient", "vCPU", func(r []pgQuotaRow) { r[1].Limit = "7" }},
		{"not enough RAM for replicas", "insufficient", "RAM", func(r []pgQuotaRow) { r[2].Usage = "5" }},
		{"not enough disk for replicas", "insufficient", "storage", func(r []pgQuotaRow) { r[3].Usage = "11" }},
		{"only another product names this RAM", engine.QuotaNotMapped, "RAM", func(r []pgQuotaRow) { r[2].Product = "Evolution Compute" }},
		{"wrong units", engine.QuotaNotMapped, "storage", func(r []pgQuotaRow) { r[3].Unit = "TB" }},
		{"missing usage", engine.QuotaNotMapped, "clusters", func(r []pgQuotaRow) { r[0].Usage = nil }},
		{"ambiguous catalogue", engine.QuotaNotMapped, "clusters", func(r []pgQuotaRow) { r[4] = r[0] }},
		{"known shortage despite missing data", "insufficient", "vCPU", func(r []pgQuotaRow) { r[0].Limit, r[1].Limit = "-1", "3" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := []pgQuotaRow{
				{pg, "Инстансы", "шт.", "10", "9"},
				{pg, "vCPU", "pcs", "8", "2"},
				{pg, "RAM", "ГБ", "16", "4"},
				{pg, "Объём дисков", "GB", "40", "10"},
				{"Evolution Managed Kafka", "Инстансы", "шт.", "0", "0"},
			}
			tc.change(rows)
			q := pgQuotaResult(rows, size)
			checked := tc.reason == "sufficient" || tc.reason == "insufficient"
			if q.Checked != checked || q.Reason != tc.reason || !strings.Contains(q.Note, tc.detail) {
				t.Fatalf("quota = %+v, want checked=%v reason=%s and %q", q, checked, tc.reason, tc.detail)
			}
		})
	}
}
