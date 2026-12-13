// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package deployplan

import (
	"testing"
	"time"
)

func TestPlanMaterialDigest_AndFIPPreviewIntegrity(t *testing.T) {
	dir := t.TempDir()
	base := func(planID, projectID string, diskGB int) *Plan {
		return &Plan{
			PlanID:    planID,
			CreatedAt: time.Now().Add(-time.Minute),
			ExpiresAt: time.Now().Add(time.Hour),
			ProjectID: projectID,
			VM: VMSpec{
				Name:   "qa-vm",
				Flavor: FlavorSpec{ID: "flv-1", Name: "lowcost10-1-1", VCPUs: 1, RAMGB: 1},
				Image:  RefSpec{ID: "img-1", Name: "Ubuntu-24.04"},
				Zone:   RefSpec{ID: "zone-1", Name: "ru.AZ-1"},
				Disk:   DiskSpec{SizeGB: diskGB, Type: "SSD"},
			},
			Network: NetworkSpec{
				SubnetID:        "subnet-1",
				SecurityGroupID: "sg-1",
				FloatingIP:      true,
			},
			SSH: SSHSpec{Login: "user1"},
		}
	}

	planA := base("plan-111111111111", "00000000-0000-4000-8000-000000000001", 10)
	planB := base("plan-111111111111", "00000000-0000-4000-8000-000000000001", 50)
	planOtherID := base("plan-222222222222", "00000000-0000-4000-8000-000000000001", 10)
	planOtherProj := base("plan-111111111111", "00000000-0000-4000-8000-000000000002", 10)

	if planA.MaterialDigest() == "" {
		t.Fatal("MaterialDigest returned empty string")
	}
	if planA.MaterialDigest() == planB.MaterialDigest() {
		t.Fatalf("plans with different disk sizes produced identical MaterialDigest %q", planA.MaterialDigest())
	}
	if planA.MaterialDigest() == planOtherID.MaterialDigest() {
		t.Fatalf("plans with different PlanID produced identical MaterialDigest %q", planA.MaterialDigest())
	}
	if planA.MaterialDigest() == planOtherProj.MaterialDigest() {
		t.Fatalf("plans with different ProjectID produced identical MaterialDigest %q", planA.MaterialDigest())
	}

	if err := Save(dir, planA); err != nil {
		t.Fatal(err)
	}
	origDigest := planA.MaterialDigest()

	prev := FIPPreview{
		PlanID:     planA.PlanID,
		ProjectID:  planA.ProjectID,
		PlanDigest: origDigest,
		Sig:        `action=create|id=""|fip="qa-vm-fip-r1"`,
		Name:       "qa-vm-fip-r1",
		Token:      "pt-0123456789abcdef01234567",
		ExpiresAt:  time.Now().Add(10 * time.Minute),
	}
	if err := SaveFIPPreview(dir, prev); err != nil {
		t.Fatalf("SaveFIPPreview: %v", err)
	}
	loaded, ok := LoadFIPPreview(dir, planA.PlanID, planA.ProjectID)
	if !ok {
		t.Fatal("LoadFIPPreview returned ok=false for valid preview")
	}
	if loaded.PlanDigest != origDigest || loaded.Token != prev.Token {
		t.Fatalf("loaded preview = %+v, want PlanDigest=%q Token=%q", loaded, origDigest, prev.Token)
	}

	// Saving a preview with a stale PlanDigest must fail with an explicit error.
	badDigest := prev
	badDigest.PlanDigest = planB.MaterialDigest()
	if err := SaveFIPPreview(dir, badDigest); err == nil {
		t.Fatal("SaveFIPPreview accepted mismatched PlanDigest")
	}

	// Editing a material plan parameter (disk size 10 -> 50) invalidates the
	// embedded FIPPreview even when PlanID and ProjectID stay the same.
	edited, err := Load(dir, planA.PlanID)
	if err != nil {
		t.Fatal(err)
	}
	edited.VM.Disk.SizeGB = 50
	if err := Save(dir, edited); err != nil {
		t.Fatal(err)
	}
	if got, ok := LoadFIPPreview(dir, planA.PlanID, planA.ProjectID); ok {
		t.Fatalf("LoadFIPPreview accepted preview after material plan change: %+v", got)
	}

	// MaterialDigest must be invariant to slice ordering (Ports, MetaFields,
	// SSHKeyFields, SensitiveFields) so reversed cloud/schema lists never
	// produce a different digest or preview_token.
	p1 := base("plan-333333333333", "00000000-0000-4000-8000-000000000001", 20)
	p1.Ports = []int{443, 80, 22}
	p1.MetaFields = []string{"win_password", "linux_password"}
	p1.SSHKeyFields = []string{"ssh_key", "public_key"}
	p1.SensitiveFields = []string{"b_secret", "a_secret"}

	p2 := base("plan-333333333333", "00000000-0000-4000-8000-000000000001", 20)
	p2.Ports = []int{22, 80, 443}
	p2.MetaFields = []string{"linux_password", "win_password"}
	p2.SSHKeyFields = []string{"public_key", "ssh_key"}
	p2.SensitiveFields = []string{"a_secret", "b_secret"}

	if p1.MaterialDigest() != p2.MaterialDigest() {
		t.Fatalf("MaterialDigest depended on slice order: %q vs %q", p1.MaterialDigest(), p2.MaterialDigest())
	}
}
