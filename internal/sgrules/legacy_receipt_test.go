// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package sgrules

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// Count attempts, including DELETEs that would return 404 in fakeCloud.
type receiptCloud struct {
	groupsCloud
	attempts [][2]string
}

func (c *receiptCloud) DeleteSecurityGroupRule(ctx context.Context, group, id string) error {
	c.attempts = append(c.attempts, [2]string{group, id})
	return c.fakeCloud.DeleteSecurityGroupRule(ctx, group, id)
}

func TestClose_LegacyReceiptCannotBeReplacedByLabel(t *testing.T) {
	for _, legacy := range []state.SGRule{
		{SecurityGroupID: "sg", Port: "80/tcp"},
		{ID: "web", Port: "80/tcp"},
		{Port: "80/tcp"},
	} {
		t.Run(legacy.ID+"-"+legacy.SecurityGroupID, func(t *testing.T) {
			c := &receiptCloud{groupsCloud: groupsCloud{newFake()}}
			c.rules["sg"] = []provision.SGRule{
				{ID: "web", Direction: "ingress", IPProtocol: "tcp", PortRange: "80:80", RemoteIPPrefix: Anywhere, Description: RuleLabel("80", "vm")},
				{ID: "dns", Direction: "ingress", IPProtocol: "udp", PortRange: "53:53", Description: RuleLabel("53/udp", "vm")},
			}
			sf := &state.File{Deployments: []state.DeploymentRecord{{
				ID: "d", VMID: "vm", SecurityGroupID: "sg", OpenedRules: []state.SGRule{legacy},
			}}}
			found, err := FindLabeled(t.Context(), c, "p", "vm", "", "", sf)
			if err != nil || len(found) != 1 || found[0].Rule.ID != "dns" {
				t.Errorf("label scan = %+v, %v, want only dns", found, err)
			}
			// A preview made before the locked state was read can still
			// contain the ambiguous candidate. Check it again at adoption.
			stale := Planned{VMID: "vm", Rule: state.SGRule{ID: "web", SecurityGroupID: "sg", Port: "80/tcp"}}
			TrackLabeled(sf, sf.FindDeployment("d"), append(found, stale))
			got := Close(t.Context(), c, sf, "d", "p", nil)
			if !slices.Equal(c.attempts, [][2]string{{"sg", "dns"}}) || len(got.Closed) != 1 || len(got.Failed) != 1 {
				t.Fatalf("DELETE %v, result %+v", c.attempts, got)
			}
		})
	}
}

func TestClose_MixedLegacyReceipts(t *testing.T) {
	for _, tc := range []struct {
		name, project string
		shared        bool
		want          [][2]string
	}{
		{"same project", "p", false, [][2]string{{"sg", "a"}, {"sg", "b"}}},
		{"shared group", "p", true, [][2]string{{"sg", "b"}}},
		{"other project", "other", false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &receiptCloud{groupsCloud: groupsCloud{newFake()}}
			c.rules["sg"] = []provision.SGRule{{ID: "a"}, {ID: "b"}}
			a := state.SGRule{ID: "a", SecurityGroupID: "sg", Port: "443/tcp"}
			b := state.SGRule{ID: "b", SecurityGroupID: "sg", Port: "53/udp"}
			legacy := state.SGRule{SecurityGroupID: "sg", Port: "80/tcp", DeleteError: "stale diagnostic"}
			sf := &state.File{Deployments: []state.DeploymentRecord{{
				ID: "d", ProjectID: "p", OpenedRules: []state.SGRule{a, legacy, b},
			}}}
			if tc.shared {
				sf.Deployments = append(sf.Deployments, state.DeploymentRecord{ID: "peer", ProjectID: "p", Status: "running",
					SecurityGroupID: "sg", SecurityGroupPorts: []string{"443/tcp", "80/tcp"}})
			}
			path := state.DefaultPath(t.TempDir())
			for attempt := range 2 {
				got := Close(t.Context(), c, sf, "d", tc.project, nil)
				Retire(sf, "d")
				if err := state.Write(path, sf); err != nil {
					t.Fatal(err)
				}
				var err error
				sf, err = state.Read(path)
				if err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(c.attempts, tc.want) || !slices.Equal(Pending(sf), []string{"d"}) {
					t.Fatalf("attempt %d: DELETE %v, pending %v", attempt, c.attempts, Pending(sf))
				}
				if tc.shared && !slices.Equal(sf.FindDeployment("peer").OpenedRules, []state.SGRule{a}) {
					t.Fatal("only the complete shared receipt should move")
				}
				left := sf.FindDeployment("d").OpenedRules
				index, failures := 0, 1
				if tc.project != "p" {
					index, failures = 1, 3
				}
				if len(left) != failures || len(got.Failed) != failures || len(got.FailedDetails) != failures ||
					len(got.Closed) != (1-attempt)*len(tc.want) {
					t.Fatalf("attempt %d: %+v, retained %+v", attempt, got, left)
				}
				legacy.DeleteError = left[index].DeleteError
				if left[index] != legacy || !strings.Contains(legacy.DeleteError, "Cloud.ru console") ||
					got.Failed[index] != "80: "+legacy.DeleteError || got.FailedDetails[index].Reason != legacy.DeleteError {
					t.Fatalf("receipt %+v, result %+v", left[index], got)
				}
			}
		})
	}
}

func TestCleanupHint_LegacyReceipts(t *testing.T) {
	var result CloseResult
	result.addFailure("80", state.SGRule{ID: "web", Port: "80/tcp"})
	retry := RuleRetryHint()
	if got := result.CleanupHint(retry, false); got != manualRuleCheck() {
		t.Errorf("incomplete receipt alone: %q", got)
	}
	want := manualRuleCheck() + " A retry can only help with other cleanup. " + retry
	if got := result.CleanupHint(retry, true); got != want {
		t.Errorf("other cleanup pending: %q, want %q", got, want)
	}
	result.addFailure("443", state.SGRule{ID: "tls", SecurityGroupID: "sg", Port: "443/tcp"})
	if got := result.CleanupHint(retry, false); got != want {
		t.Errorf("complete and incomplete receipts: %q, want %q", got, want)
	}
}
