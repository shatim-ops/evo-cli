// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// A rule added to the group of a VM by sg_rule_create, open_ports or the
// console is not the deployment's: destroy does not delete it. The
// preview of the delete says what stays open to the internet in the VM's
// group («Риск», conclusion 146, У4) — a fact, by the same threshold as
// D105, and never an advice to delete: other VMs of a shared group use
// those rules.

func leftWorld(rules []provision.SGRule) *mockCloudAPI {
	return &mockCloudAPI{
		listSecurityGroupsFn: func(context.Context, string) ([]*provision.SecurityGroup, error) {
			return []*provision.SecurityGroup{{ID: "sg-1", Name: "SSH-access_ru.AZ-1", Default: true, Rules: rules}}, nil
		},
		listInterfacesFn: func(context.Context, string) ([]*provision.Interface, error) {
			groups := []provision.InterfaceGroup{{ID: "sg-1"}}
			return []*provision.Interface{
				{ID: "if-1", VM: &provision.InterfaceVM{ID: "vm-1", Name: "web"}, SecurityGroups: groups},
				{ID: "if-2", VM: &provision.InterfaceVM{ID: "vm-2", Name: "db"}, SecurityGroups: groups},
			}, nil
		},
	}
}

func ingress(id, ports, source string) provision.SGRule {
	return provision.SGRule{ID: id, Direction: "ingress", IPProtocol: "tcp", PortRange: ports, RemoteIPPrefix: source, State: "created"}
}

func TestOpenLeft_NamesWhatStaysOpenToTheInternet(t *testing.T) {
	fromGroup := ingress("r-group", "5432:5432", "")
	fromGroup.RemoteSecurityGroup = &provision.SGRuleGroup{ID: "sg-2", Name: "db"}
	egress := ingress("r-egress", "443:443", "0.0.0.0/0")
	egress.Direction = "egress"
	going := ingress("r-going", "8443:8443", "0.0.0.0/0")
	going.State = "deleting"
	coming := ingress("r-coming", "9000:9000", "::/0")
	coming.State = "creating"
	cloud := leftWorld([]provision.SGRule{
		ingress("r-ssh", "22:22", "0.0.0.0/0"), ingress("r-half", "443:443", "128.0.0.0/1"), coming,
		ingress("r-own", "80:80", "0.0.0.0/0"), ingress("r-private", "8080:8080", "10.0.0.0/8"),
		ingress("r-nosource", "8081:8081", ""), fromGroup, egress, going,
	})
	eng, _ := newTestEngine(t, cloud, newMockDeployer())
	left := eng.OpenLeft(context.Background(), "p", "vm-1", []string{"sg-1"}, map[string]bool{"r-own": true})
	if left == nil || len(left.Groups) != 1 || left.Unread != "" {
		t.Fatalf("OpenLeft = %+v, want one group", left)
	}
	g := left.Groups[0]
	var ids []string
	for _, r := range g.Rules {
		ids = append(ids, r.ID)
	}
	if strings.Join(ids, ",") != "r-ssh,r-half,r-coming" {
		t.Errorf("rules that stay: %v, want the three open to the internet that this delete does not close", ids)
	}
	if !g.Shared || g.Interfaces == nil || *g.Interfaces != 2 || g.Name != "SSH-access_ru.AZ-1" {
		t.Errorf("the group: %+v, want shared with its 2 interfaces", g)
	}
	text := strings.Join(left.Lines(), "\n")
	for _, want := range []string{"SSH-access_ru.AZ-1", "tcp 22:22", "128.0.0.0/1", "shared"} {
		if !strings.Contains(text, want) {
			t.Errorf("the lines do not say %q: %s", want, text)
		}
	}
	// A fact, not an advice: no tool that deletes a rule is named.
	for _, bad := range []string{"sg_rule_delete", "close_ports", "close-ports", "sg-rule-delete"} {
		if strings.Contains(text, bad) {
			t.Errorf("the lines advise %s: %s", bad, text)
		}
	}
	// The groups of the VM's interfaces, when no record names one.
	if left := eng.OpenLeft(context.Background(), "p", "vm-1", nil, nil); left == nil || len(left.Groups) != 1 || len(left.Groups[0].Rules) != 4 {
		t.Errorf("by the VM's interfaces: %+v, want the group with four rules (the deployment's own is not closed here)", left)
	}
	// Nothing stays: nothing is said.
	if left := eng.OpenLeft(context.Background(), "p", "vm-1", []string{"sg-1"}, map[string]bool{"r-ssh": true, "r-half": true, "r-coming": true, "r-own": true}); left != nil {
		t.Errorf("nothing stays open, OpenLeft = %+v", left)
	}
}

func TestOpenLeft_ALongListIsCutAndAFailedReadIsSaid(t *testing.T) {
	var many []provision.SGRule
	for i := 0; i < MaxOpenLeftRules+3; i++ {
		many = append(many, ingress(fmt.Sprintf("r-%d", i), fmt.Sprintf("%d:%d", 8000+i, 8000+i), "0.0.0.0/0"))
	}
	eng, _ := newTestEngine(t, leftWorld(many), newMockDeployer())
	left := eng.OpenLeft(context.Background(), "p", "vm-1", []string{"sg-1"}, nil)
	if left == nil || len(left.Groups[0].Rules) != MaxOpenLeftRules || left.Groups[0].More != 3 {
		t.Fatalf("a long list: %+v", left)
	}
	if text := strings.Join(left.Lines(), "\n"); !strings.Contains(text, "3 more") {
		t.Errorf("the lines do not say how many more: %s", text)
	}
	// The groups cannot be read: said, not silence.
	cloud := leftWorld(nil)
	cloud.listSecurityGroupsFn = func(context.Context, string) ([]*provision.SecurityGroup, error) {
		return nil, clerrors.New(clerrors.CodeAPIUnreachable, "cannot reach Cloud.ru API", "")
	}
	eng, _ = newTestEngine(t, cloud, newMockDeployer())
	left = eng.OpenLeft(context.Background(), "p", "vm-1", []string{"sg-1"}, nil)
	if left == nil || left.Unread != clerrors.CodeAPIUnreachable || !strings.Contains(strings.Join(left.Lines(), "\n"), "could not read") {
		t.Errorf("an unread group: %+v", left)
	}
	// The interfaces cannot be read and no record names a group: said.
	cloud = leftWorld(nil)
	cloud.listInterfacesFn = func(context.Context, string) ([]*provision.Interface, error) {
		return nil, clerrors.New(clerrors.CodeAPIUnreachable, "cannot reach Cloud.ru API", "")
	}
	eng, _ = newTestEngine(t, cloud, newMockDeployer())
	if left := eng.OpenLeft(context.Background(), "p", "vm-1", nil, nil); left == nil || left.Unread == "" {
		t.Errorf("unread interfaces and no group known: %+v", left)
	}
	// Unread interfaces with the group known: the rules are named, the
	// count of interfaces is not.
	cloud.listSecurityGroupsFn = leftWorld([]provision.SGRule{ingress("r-ssh", "22:22", "0.0.0.0/0")}).listSecurityGroupsFn
	if left := eng.OpenLeft(context.Background(), "p", "vm-1", []string{"sg-1"}, nil); left == nil || len(left.Groups) != 1 || left.Groups[0].Interfaces != nil || !left.Groups[0].Shared {
		t.Errorf("unread interfaces with the group known: %+v", left)
	}
}

// destroy's preview carries it: the line and the field, less the rules
// the destroy itself deletes.
func TestDestroyPreview_SaysWhatStaysOpenToTheInternet(t *testing.T) {
	cloud := leftWorld([]provision.SGRule{ingress("r-ssh", "22:22", "0.0.0.0/0"), ingress("r-own", "80:80", "0.0.0.0/0")})
	eng, dir := newTestEngine(t, cloud, newMockDeployer())
	rec := verifyRecord
	rec.ProjectID = eng.Config.ProjectID
	rec.SecurityGroupID, rec.SecurityGroupName = "sg-1", "SSH-access_ru.AZ-1"
	rec.OpenedRules = []state.SGRule{
		{ID: "r-own", SecurityGroupID: "sg-1", Port: "80"},
		{ID: "r-ssh", Port: "22"}, // ID alone cannot authorize closing this public rule.
	}
	sf := &state.File{Version: 1}
	sf.UpsertDeployment(rec)
	if err := state.Write(state.DefaultPath(dir), sf); err != nil {
		t.Fatal(err)
	}
	p, asks, err := eng.DestroyPreview(context.Background())
	if err != nil || !asks {
		t.Fatalf("DestroyPreview: asks %v, %v", asks, err)
	}
	details, _ := p.Details.(map[string]any)
	raw, _ := json.Marshal(details["open_to_internet_left"])
	if !strings.Contains(string(raw), `"r-ssh"`) || strings.Contains(string(raw), `"r-own"`) {
		t.Errorf("open_to_internet_left = %s, want the SSH rule and not the deployment's own", raw)
	}
	if lines := strings.Join(p.Lines, "\n"); !strings.Contains(lines, "stay open to the internet") || !strings.Contains(lines, "tcp 22:22") {
		t.Errorf("the lines of the preview do not say it: %s", lines)
	}
}

func TestOpenLeft_UppercaseVMUUIDAndCorruptGroupBinding(t *testing.T) {
	const (
		vmLower = "00000000-0000-4000-8000-00000000aa11"
		sgLower = "00000000-0000-4000-8000-00000000bb22"
	)

	t.Run("uppercase VM and group UUIDs in interface still read rules", func(t *testing.T) {
		cloud := &mockCloudAPI{
			listSecurityGroupsFn: func(context.Context, string) ([]*provision.SecurityGroup, error) {
				return []*provision.SecurityGroup{{ID: sgLower, Name: "web-sg", Rules: []provision.SGRule{ingress("r-ssh", "22:22", "0.0.0.0/0")}}}, nil
			},
			listInterfacesFn: func(context.Context, string) ([]*provision.Interface, error) {
				return []*provision.Interface{{
					ID:             "00000000-0000-4000-8000-00000000cc33",
					VM:             &provision.InterfaceVM{ID: strings.ToUpper(vmLower), Name: "web"},
					SecurityGroups: []provision.InterfaceGroup{{ID: strings.ToUpper(sgLower), Name: "web-sg"}},
				}}, nil
			},
		}
		eng, _ := newTestEngine(t, cloud, newMockDeployer())
		left := eng.OpenLeft(context.Background(), "p", vmLower, nil, nil)
		if left == nil || left.Unread != "" || len(left.Groups) != 1 || left.Groups[0].ID != sgLower || len(left.Groups[0].Rules) != 1 {
			t.Fatalf("OpenLeft uppercase VM/SG UUID = %+v, want 1 rule on canonical group %s", left, sgLower)
		}
	})

	for _, tc := range []struct {
		name   string
		groups []provision.InterfaceGroup
	}{
		{name: "empty group object", groups: []provision.InterfaceGroup{{}}},
		{name: "name-only group without id", groups: []provision.InterfaceGroup{{Name: "web"}}},
	} {
		t.Run("corrupt group binding warns instead of silent nil: "+tc.name, func(t *testing.T) {
			cloud := leftWorld([]provision.SGRule{ingress("r-ssh", "22:22", "0.0.0.0/0")})
			cloud.listInterfacesFn = func(context.Context, string) ([]*provision.Interface, error) {
				return []*provision.Interface{{
					ID:             "00000000-0000-4000-8000-00000000cc33",
					VM:             &provision.InterfaceVM{ID: vmLower, Name: "web"},
					SecurityGroups: tc.groups,
				}}, nil
			}
			eng, _ := newTestEngine(t, cloud, newMockDeployer())
			left := eng.OpenLeft(context.Background(), "p", vmLower, nil, nil)
			if left == nil || left.Unread != clerrors.CodeAPIError {
				t.Fatalf("OpenLeft (%s) = %+v, want Unread=%s", tc.name, left, clerrors.CodeAPIError)
			}
		})
	}

	t.Run("recorded group A merges with live group B on uppercase VM UUID", func(t *testing.T) {
		const (
			sgALower = "00000000-0000-4000-8000-00000000aa01"
			sgBLower = "00000000-0000-4000-8000-00000000bb02"
		)
		cloud := &countingRulesCloud{
			mockCloudAPI: &mockCloudAPI{
				listSecurityGroupsFn: func(context.Context, string) ([]*provision.SecurityGroup, error) {
					return []*provision.SecurityGroup{
						{ID: sgALower, Name: "sg-a"},
						{ID: sgBLower, Name: "sg-b", Rules: []provision.SGRule{ingress("r-ssh-b", "22:22", "0.0.0.0/0")}},
					}, nil
				},
				listInterfacesFn: func(context.Context, string) ([]*provision.Interface, error) {
					return []*provision.Interface{{
						ID: "00000000-0000-4000-8000-00000000cc33",
						VM: &provision.InterfaceVM{ID: strings.ToUpper(vmLower), Name: "web"},
						SecurityGroups: []provision.InterfaceGroup{
							{ID: strings.ToUpper(sgALower), Name: "sg-a", State: "created"},
							{ID: sgBLower, Name: "sg-b", State: "created"},
						},
					}}, nil
				},
			},
			calls: map[string]int{},
		}
		eng, _ := newTestEngine(t, cloud.mockCloudAPI, newMockDeployer())
		eng.Cloud = cloud
		left := eng.OpenLeft(context.Background(), "p", vmLower, []string{sgALower}, nil)
		if left == nil || left.Unread != "" || len(left.Groups) != 1 || left.Groups[0].ID != sgBLower || len(left.Groups[0].Rules) != 1 || left.Groups[0].Rules[0].PortRange != "22:22" {
			t.Fatalf("OpenLeft merged recorded+live = %+v, want group B (%s) with TCP/22 rule", left, sgBLower)
		}
		if cloud.calls[sgALower] != 1 || cloud.calls[sgBLower] != 1 {
			t.Fatalf("rule calls = %v, want exactly 1 call per deduplicated group", cloud.calls)
		}
	})

	t.Run("deduplicates same group UUID across cases into one rule query", func(t *testing.T) {
		cloud := &countingRulesCloud{
			mockCloudAPI: &mockCloudAPI{
				listSecurityGroupsFn: func(context.Context, string) ([]*provision.SecurityGroup, error) {
					return []*provision.SecurityGroup{{ID: sgLower, Name: "web-sg", Rules: []provision.SGRule{ingress("r-ssh", "22:22", "0.0.0.0/0")}}}, nil
				},
				listInterfacesFn: func(context.Context, string) ([]*provision.Interface, error) {
					return []*provision.Interface{
						{
							ID:             "00000000-0000-4000-8000-00000000cc33",
							VM:             &provision.InterfaceVM{ID: vmLower, Name: "web"},
							SecurityGroups: []provision.InterfaceGroup{{ID: sgLower, Name: "web-sg", State: "created"}},
						},
						{
							ID:             "00000000-0000-4000-8000-00000000cc34",
							VM:             &provision.InterfaceVM{ID: strings.ToUpper(vmLower), Name: "web"},
							SecurityGroups: []provision.InterfaceGroup{{ID: strings.ToUpper(sgLower), Name: "web-sg", State: "created"}},
						},
					}, nil
				},
			},
			calls: map[string]int{},
		}
		eng, _ := newTestEngine(t, cloud.mockCloudAPI, newMockDeployer())
		eng.Cloud = cloud
		left := eng.OpenLeft(context.Background(), "p", vmLower, nil, nil)
		if left == nil || left.Unread != "" || len(left.Groups) != 1 || left.Groups[0].ID != sgLower || len(left.Groups[0].Rules) != 1 {
			t.Fatalf("OpenLeft case-dedup = %+v, want 1 group with 1 rule", left)
		}
		if cloud.total != 1 {
			t.Fatalf("ruleCalls = %d, want 1 (case-insensitive group deduplication)", cloud.total)
		}
	})

	t.Run("malformed non-empty vm.id warns API_ERROR", func(t *testing.T) {
		cloud := &countingRulesCloud{
			mockCloudAPI: &mockCloudAPI{
				listSecurityGroupsFn: func(context.Context, string) ([]*provision.SecurityGroup, error) {
					return []*provision.SecurityGroup{{ID: sgLower, Name: "web-sg", Rules: []provision.SGRule{ingress("r-ssh", "22:22", "0.0.0.0/0")}}}, nil
				},
				listInterfacesFn: func(context.Context, string) ([]*provision.Interface, error) {
					return []*provision.Interface{{
						ID:             "00000000-0000-4000-8000-00000000cc33",
						VM:             &provision.InterfaceVM{ID: "malformed-id", Name: "web"},
						SecurityGroups: []provision.InterfaceGroup{{ID: sgLower, Name: "web-sg", State: "created"}},
					}}, nil
				},
			},
			calls: map[string]int{},
		}
		eng, _ := newTestEngine(t, cloud.mockCloudAPI, newMockDeployer())
		eng.Cloud = cloud
		left := eng.OpenLeft(context.Background(), "p", vmLower, nil, nil)
		if left == nil || left.Unread != clerrors.CodeAPIError || cloud.total != 0 {
			t.Fatalf("OpenLeft malformed vm.id = %+v (ruleCalls=%d), want Unread=%s and 0 ruleCalls", left, cloud.total, clerrors.CodeAPIError)
		}
	})

	t.Run("malformed non-empty security_groups[0].id warns API_ERROR", func(t *testing.T) {
		cloud := &countingRulesCloud{
			mockCloudAPI: &mockCloudAPI{
				listSecurityGroupsFn: func(context.Context, string) ([]*provision.SecurityGroup, error) {
					return []*provision.SecurityGroup{{ID: sgLower, Name: "web-sg", Rules: []provision.SGRule{ingress("r-ssh", "22:22", "0.0.0.0/0")}}}, nil
				},
				listInterfacesFn: func(context.Context, string) ([]*provision.Interface, error) {
					return []*provision.Interface{{
						ID:             "00000000-0000-4000-8000-00000000cc33",
						VM:             &provision.InterfaceVM{ID: vmLower, Name: "web"},
						SecurityGroups: []provision.InterfaceGroup{{ID: "malformed-id", Name: "web-sg", State: "created"}},
					}}, nil
				},
			},
			calls: map[string]int{},
		}
		eng, _ := newTestEngine(t, cloud.mockCloudAPI, newMockDeployer())
		eng.Cloud = cloud
		left := eng.OpenLeft(context.Background(), "p", vmLower, nil, nil)
		if left == nil || left.Unread != clerrors.CodeAPIError || cloud.total != 0 {
			t.Fatalf("OpenLeft malformed security_groups[0].id = %+v (ruleCalls=%d), want Unread=%s and 0 ruleCalls", left, cloud.total, clerrors.CodeAPIError)
		}
	})

	t.Run("malformed security_groups[0].id matching catalog still warns API_ERROR", func(t *testing.T) {
		cloud := &countingRulesCloud{
			mockCloudAPI: &mockCloudAPI{
				listSecurityGroupsFn: func(context.Context, string) ([]*provision.SecurityGroup, error) {
					return []*provision.SecurityGroup{{ID: "malformed-id", Name: "web-sg"}}, nil
				},
				listInterfacesFn: func(context.Context, string) ([]*provision.Interface, error) {
					return []*provision.Interface{{
						ID:             "00000000-0000-4000-8000-00000000cc33",
						VM:             &provision.InterfaceVM{ID: vmLower, Name: "web"},
						SecurityGroups: []provision.InterfaceGroup{{ID: "malformed-id", Name: "web-sg", State: "created"}},
					}}, nil
				},
			},
			calls: map[string]int{},
		}
		eng, _ := newTestEngine(t, cloud.mockCloudAPI, newMockDeployer())
		eng.Cloud = cloud
		left := eng.OpenLeft(context.Background(), "p", vmLower, nil, nil)
		if left == nil || left.Unread != clerrors.CodeAPIError || cloud.total != 0 {
			t.Fatalf("OpenLeft malformed security_groups[0].id matching catalog = %+v (ruleCalls=%d), want Unread=%s and 0 ruleCalls", left, cloud.total, clerrors.CodeAPIError)
		}
	})

	t.Run("malformed security_groups[0].id warns API_ERROR when catalog is unreachable", func(t *testing.T) {
		cloud := &countingRulesCloud{
			mockCloudAPI: &mockCloudAPI{
				listSecurityGroupsFn: func(context.Context, string) ([]*provision.SecurityGroup, error) {
					return nil, clerrors.New(clerrors.CodeAPIUnreachable, "cannot reach Cloud.ru API", "")
				},
				listInterfacesFn: func(context.Context, string) ([]*provision.Interface, error) {
					return []*provision.Interface{{
						ID:             "00000000-0000-4000-8000-00000000cc33",
						VM:             &provision.InterfaceVM{ID: vmLower, Name: "web"},
						SecurityGroups: []provision.InterfaceGroup{{ID: "malformed-id", Name: "web-sg", State: "created"}},
					}}, nil
				},
			},
			calls: map[string]int{},
		}
		eng, _ := newTestEngine(t, cloud.mockCloudAPI, newMockDeployer())
		eng.Cloud = cloud
		left := eng.OpenLeft(context.Background(), "p", vmLower, nil, nil)
		if left == nil || left.Unread != clerrors.CodeAPIError || cloud.total != 0 {
			t.Fatalf("OpenLeft malformed security_groups[0].id with unreachable catalog = %+v (ruleCalls=%d), want Unread=%s and 0 ruleCalls", left, cloud.total, clerrors.CodeAPIError)
		}
	})
}

func TestOpenLeft_VMUnknownContinuesAcrossPermutations(t *testing.T) {
	const (
		vmLower      = "00000000-0000-4000-8000-00000000aa11"
		sgTarget     = "00000000-0000-4000-8000-00000000bb22"
		sgUnknownNIC = "00000000-0000-4000-8000-00000000bb99"
	)
	unknownNIC := &provision.Interface{
		ID:             "00000000-0000-4000-8000-00000000cc01",
		Name:           "unknown-owner-nic",
		VMUnknown:      true,
		SecurityGroups: []provision.InterfaceGroup{{ID: sgUnknownNIC, Name: "other-sg", State: "created"}},
	}
	targetNIC := &provision.Interface{
		ID:             "00000000-0000-4000-8000-00000000cc02",
		Name:           "target-nic",
		VM:             &provision.InterfaceVM{ID: vmLower, Name: "web"},
		SecurityGroups: []provision.InterfaceGroup{{ID: sgTarget, Name: "web-sg", State: "created"}},
	}

	perms := []struct {
		name  string
		items []*provision.Interface
	}{
		{name: "VMUnknown_then_targetNIC", items: []*provision.Interface{unknownNIC, targetNIC}},
		{name: "targetNIC_then_VMUnknown", items: []*provision.Interface{targetNIC, unknownNIC}},
	}

	results := make([]*OpenLeft, len(perms))
	for i, tc := range perms {
		t.Run(tc.name, func(t *testing.T) {
			cloud := &countingRulesCloud{
				mockCloudAPI: &mockCloudAPI{
					listSecurityGroupsFn: func(context.Context, string) ([]*provision.SecurityGroup, error) {
						return []*provision.SecurityGroup{
							{ID: sgTarget, Name: "web-sg", Rules: []provision.SGRule{ingress("r-ssh", "22:22", "0.0.0.0/0")}},
							{ID: sgUnknownNIC, Name: "other-sg", Rules: []provision.SGRule{ingress("r-other", "443:443", "0.0.0.0/0")}},
						}, nil
					},
					listInterfacesFn: func(context.Context, string) ([]*provision.Interface, error) {
						return tc.items, nil
					},
				},
				calls: map[string]int{},
			}
			eng, _ := newTestEngine(t, cloud.mockCloudAPI, newMockDeployer())
			eng.Cloud = cloud
			left := eng.OpenLeft(context.Background(), "p", vmLower, nil, nil)
			results[i] = left

			if left == nil || left.Unread != clerrors.CodeAPIError {
				t.Fatalf("OpenLeft (%s) = %+v, want Unread=%s", tc.name, left, clerrors.CodeAPIError)
			}
			if len(left.Groups) != 1 || left.Groups[0].ID != sgTarget || left.Groups[0].Name != "web-sg" {
				t.Fatalf("OpenLeft (%s) groups = %+v, want single confirmed group %s", tc.name, left.Groups, sgTarget)
			}
			if len(left.Groups[0].Rules) != 1 {
				t.Fatalf("OpenLeft (%s) rules = %+v, want 1 rule", tc.name, left.Groups[0].Rules)
			}
			r := left.Groups[0].Rules[0]
			if r.ID != "r-ssh" || r.Protocol != "tcp" || r.PortRange != "22:22" || r.Source != "0.0.0.0/0" {
				t.Fatalf("OpenLeft (%s) rule = %+v, want r-ssh tcp 22:22 0.0.0.0/0", tc.name, r)
			}
			if cloud.total != 1 || cloud.calls[sgTarget] != 1 || cloud.calls[sgUnknownNIC] != 0 {
				t.Fatalf("OpenLeft (%s) rule calls total=%d map=%v, want total=1 and only %s=1", tc.name, cloud.total, cloud.calls, sgTarget)
			}
		})
	}
	if !reflect.DeepEqual(results[0], results[1]) {
		t.Fatalf("OpenLeft differs across interface orderings:\n[VMUnknown, targetNIC] = %+v\n[targetNIC, VMUnknown] = %+v", results[0], results[1])
	}
}

type countingRulesCloud struct {
	*mockCloudAPI
	calls map[string]int
	total int
}

func (c *countingRulesCloud) ListSecurityGroupRules(ctx context.Context, sgID string) ([]*provision.SGRule, error) {
	c.total++
	c.calls[sgID]++
	return c.mockCloudAPI.ListSecurityGroupRules(ctx, sgID)
}
